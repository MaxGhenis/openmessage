package app

import (
	"context"
	"errors"
	"testing"
	"time"

	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/client"
	"github.com/maxghenis/openmessage/internal/db"
)

func TestEmitTypingStatePrefersMediaCallbackAndFallsBack(t *testing.T) {
	a := &App{}
	var gotLegacy bool
	a.OnTypingChange = func(conversationID, senderName, senderNumber string, typing bool) {
		gotLegacy = true
		if conversationID != "conv-1" || senderName != "Alice" || senderNumber != "+15551234567" || !typing {
			t.Fatalf("unexpected legacy args: %q %q %q %v", conversationID, senderName, senderNumber, typing)
		}
	}
	a.emitTypingState("conv-1", "Alice", "+15551234567", true, "audio")
	if !gotLegacy {
		t.Fatal("expected fallback to OnTypingChange")
	}

	gotLegacy = false
	var gotStateMedia string
	a.OnTypingState = func(conversationID, senderName, senderNumber string, typing bool, media string) {
		gotStateMedia = media
	}
	a.emitTypingState("whatsapp:123@s.whatsapp.net", "Bob", "+15550001111", true, "audio")
	if gotStateMedia != "audio" {
		t.Fatalf("OnTypingState media = %q, want audio", gotStateMedia)
	}
	if gotLegacy {
		t.Fatal("OnTypingChange should not fire when OnTypingState is set")
	}
}

func TestSendTypingGoogleRCSCacheSkipsSMSAndAvoidsRepeatedLookups(t *testing.T) {
	a := testSendApp(t)
	if err := a.Store.UpsertConversation(&db.Conversation{
		ConversationID: "rcs-conv",
		Name:           "RCS Contact",
		SourcePlatform: "sms",
		LastMessageTS:  time.Now().UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := a.Store.UpsertConversation(&db.Conversation{
		ConversationID: "sms-conv",
		Name:           "SMS Contact",
		SourcePlatform: "sms",
		LastMessageTS:  time.Now().UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}

	origGet := getGoogleConversationForTyping
	origSend := sendGoogleTyping
	t.Cleanup(func() {
		getGoogleConversationForTyping = origGet
		sendGoogleTyping = origSend
	})

	var getCalls int
	var sendCalls []string
	var sentSIM *gmproto.SIMPayload
	getGoogleConversationForTyping = func(_ context.Context, _ *App, _ *client.Client, conversationID string) (*gmproto.Conversation, error) {
		getCalls++
		switch conversationID {
		case "rcs-conv":
			return &gmproto.Conversation{
				ConversationID: "rcs-conv",
				Type:           gmproto.ConversationType_RCS,
				Participants: []*gmproto.Participant{{
					IsMe:       true,
					SimPayload: &gmproto.SIMPayload{Two: 1, SIMNumber: 1},
				}},
			}, nil
		case "sms-conv":
			return &gmproto.Conversation{
				ConversationID: "sms-conv",
				Type:           gmproto.ConversationType_SMS,
			}, nil
		default:
			return nil, errors.New("unexpected lookup")
		}
	}
	sendGoogleTyping = func(_ context.Context, _ *App, _ *client.Client, conversationID string, sim *gmproto.SIMPayload) error {
		sendCalls = append(sendCalls, conversationID)
		sentSIM = sim
		return nil
	}

	if err := a.SendTypingPlatform(context.Background(), "sms", "rcs-conv", true); err != nil {
		t.Fatalf("SendTypingPlatform(rcs, true): %v", err)
	}
	if err := a.SendTypingPlatform(context.Background(), "rcs", "rcs-conv", true); err != nil {
		t.Fatalf("second SendTypingPlatform(rcs, true): %v", err)
	}
	// typing=false and plain SMS report explicit unsupported skips (no libgm stop / no SMS typing).
	var skipErr *TypingSkipError
	if err := a.SendTypingPlatform(context.Background(), "sms", "rcs-conv", false); !errors.As(err, &skipErr) || skipErr.Reason != "unsupported" {
		t.Fatalf("SendTypingPlatform(rcs, false) err = %v, want TypingSkipError(unsupported)", err)
	}
	if err := a.SendTypingPlatform(context.Background(), "sms", "sms-conv", true); !errors.As(err, &skipErr) || skipErr.Reason != "unsupported" {
		t.Fatalf("SendTypingPlatform(sms, true) err = %v, want TypingSkipError(unsupported)", err)
	}
	if err := a.SendTypingPlatform(context.Background(), "sms", "sms-conv", true); !errors.As(err, &skipErr) || skipErr.Reason != "unsupported" {
		t.Fatalf("second SendTypingPlatform(sms, true) err = %v, want TypingSkipError(unsupported)", err)
	}

	if getCalls != 2 {
		t.Fatalf("GetConversation lookup count = %d, want 2 (1 RCS + 1 SMS cached)", getCalls)
	}
	if len(sendCalls) != 2 || sendCalls[0] != "rcs-conv" || sendCalls[1] != "rcs-conv" {
		t.Fatalf("sendGoogleTyping calls = %v, want [rcs-conv rcs-conv]", sendCalls)
	}
	if sentSIM == nil || sentSIM.GetSIMNumber() != 1 || sentSIM.GetTwo() != 1 {
		t.Fatalf("sentSIM = %+v, want SIMNumber=1 Two=1", sentSIM)
	}
}

func TestSendTypingGooglePrepopulatedCacheSkipsLookup(t *testing.T) {
	a := testSendApp(t)
	if err := a.Store.UpsertConversation(&db.Conversation{
		ConversationID: "rcs-cached",
		Name:           "Cached RCS",
		SourcePlatform: "sms",
		LastMessageTS:  time.Now().UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}

	origGet := getGoogleConversationForTyping
	origSend := sendGoogleTyping
	t.Cleanup(func() {
		getGoogleConversationForTyping = origGet
		sendGoogleTyping = origSend
	})

	getGoogleConversationForTyping = func(_ context.Context, _ *App, _ *client.Client, _ string) (*gmproto.Conversation, error) {
		t.Fatal("GetConversation should not be called when cache is warm")
		return nil, nil
	}
	var sent int
	sendGoogleTyping = func(_ context.Context, _ *App, _ *client.Client, conversationID string, sim *gmproto.SIMPayload) error {
		sent++
		if conversationID != "rcs-cached" || sim == nil || sim.GetSIMNumber() != 2 {
			t.Fatalf("unexpected cached send: conv=%q sim=%+v", conversationID, sim)
		}
		return nil
	}

	a.SetGoogleConversationMeta("rcs-cached", true, &gmproto.SIMPayload{
		Two:       1,
		SIMNumber: 2,
	})
	if err := a.SendTypingPlatform(context.Background(), "sms", "rcs-cached", true); err != nil {
		t.Fatalf("SendTypingPlatform(): %v", err)
	}
	if sent != 1 {
		t.Fatalf("sent = %d, want 1", sent)
	}
}

func TestSendTypingRoutesWhatsAppAndSignal(t *testing.T) {
	a := testSendApp(t)
	if err := a.Store.UpsertConversation(&db.Conversation{
		ConversationID: "whatsapp:15551234567@s.whatsapp.net",
		Name:           "WA User",
		SourcePlatform: "whatsapp",
		LastMessageTS:  time.Now().UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := a.Store.UpsertConversation(&db.Conversation{
		ConversationID: "signal-group:grp123",
		Name:           "Signal Group",
		SourcePlatform: "signal",
		LastMessageTS:  time.Now().UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}

	origWA := sendWhatsAppTyping
	origSig := sendSignalTyping
	t.Cleanup(func() {
		sendWhatsAppTyping = origWA
		sendSignalTyping = origSig
	})

	type call struct {
		platform string
		convID   string
		typing   bool
	}
	var got []call
	sendWhatsAppTyping = func(_ context.Context, _ *App, conversationID string, typing bool) error {
		got = append(got, call{"whatsapp", conversationID, typing})
		return nil
	}
	sendSignalTyping = func(_ context.Context, _ *App, conversationID string, typing bool) error {
		got = append(got, call{"signal", conversationID, typing})
		return nil
	}

	if err := a.SendTypingPlatform(context.Background(), "whatsapp", "whatsapp:15551234567@s.whatsapp.net", true); err != nil {
		t.Fatal(err)
	}
	if err := a.SendTypingPlatform(context.Background(), "signal", "signal-group:grp123", false); err != nil {
		t.Fatal(err)
	}
	if err := a.SendTypingPlatform(context.Background(), "signal_cli", "signal:+15559998888", true); err != nil {
		t.Fatal(err)
	}

	if len(got) != 3 {
		t.Fatalf("calls = %+v, want 3 calls", got)
	}
	if got[0] != (call{"whatsapp", "whatsapp:15551234567@s.whatsapp.net", true}) ||
		got[1] != (call{"signal", "signal-group:grp123", false}) ||
		got[2] != (call{"signal", "signal:+15559998888", true}) {
		t.Fatalf("unexpected typing dispatch calls: %+v", got)
	}

	if err := a.SendTypingPlatform(context.Background(), "", "unknown-id", true); err == nil {
		t.Fatal("SendTypingPlatform with empty platform succeeded, want error")
	}
	if err := a.SendTypingPlatform(context.Background(), "imessage", "imessage:+15551234567", true); err == nil {
		t.Fatal("SendTypingPlatform with unsupported platform succeeded, want error")
	}
}

func TestSendTypingTargetVerifiesBindingInvalidatesClientGenerationAndHonorsOptOut(t *testing.T) {
	a := testSendApp(t)
	a.Connected.Store(true)

	origGet := getGoogleConversationForTyping
	origSend := sendGoogleTyping
	t.Cleanup(func() {
		getGoogleConversationForTyping = origGet
		sendGoogleTyping = origSend
	})

	var getCalls int
	var sendCalls int
	var sentClients []*client.Client
	var returnedParticipants []*gmproto.Participant
	getGoogleConversationForTyping = func(_ context.Context, _ *App, _ *client.Client, _ string) (*gmproto.Conversation, error) {
		getCalls++
		return &gmproto.Conversation{
			ConversationID: "42",
			Type:           gmproto.ConversationType_RCS,
			Participants:   returnedParticipants,
		}, nil
	}
	sendGoogleTyping = func(_ context.Context, _ *App, cli *client.Client, _ string, _ *gmproto.SIMPayload) error {
		sendCalls++
		sentClients = append(sentClients, cli)
		return nil
	}

	cli1 := &client.Client{}
	gen1 := a.BeginGoogleGeneration(cli1)
	defer gen1.Release()

	target := TypingTargetRequest{
		AccountID:      "google-primary",
		ConversationID: "v2-conv-42",
		Platform:       "google_messages",
		RemoteID:       "42",
		Typing:         true,
		Conversation: bridge.ConversationRef{
			RemoteID: "42",
			Kind:     "direct",
			Peers: []bridge.IdentityRef{{
				Kind:      "e164",
				Canonical: "+15551234567",
			}},
			Self: []bridge.IdentityRef{{
				Kind:      "e164",
				Canonical: "+15550001111",
				IsSelf:    true,
			}},
		},
	}

	// Prepopulating unverified legacy metadata does not bypass binding verification.
	a.SetGoogleConversationMeta("42", true, &gmproto.SIMPayload{SIMNumber: 1})

	// 1. Mismatched remote peer must be refused without caching or calling SetTyping.
	returnedParticipants = []*gmproto.Participant{
		{ID: &gmproto.SmallInfo{Number: "+15550001111"}, IsMe: true},
		{ID: &gmproto.SmallInfo{Number: "+15559990000"}, FormattedNumber: "+15559990000"},
	}
	if err := a.SendTypingTarget(context.Background(), target); err == nil {
		t.Fatal("SendTypingTarget() succeeded on mismatched roster, want refusal")
	}
	if sendCalls != 0 || getCalls != 1 {
		t.Fatalf("after mismatch: getCalls=%d sendCalls=%d, want 1/0", getCalls, sendCalls)
	}

	// 2. Matching peer verifies roster and re-fetches on every start so thread renumbering
	// within the same client generation is caught immediately.
	returnedParticipants = []*gmproto.Participant{
		{ID: &gmproto.SmallInfo{Number: "+15550001111"}, IsMe: true, SimPayload: &gmproto.SIMPayload{SIMNumber: 1}},
		{ID: &gmproto.SmallInfo{Number: "+15551234567"}, FormattedNumber: "+15551234567"},
	}
	if err := a.SendTypingTarget(context.Background(), target); err != nil {
		t.Fatalf("SendTypingTarget(matching): %v", err)
	}
	if err := a.SendTypingTarget(context.Background(), target); err != nil {
		t.Fatalf("second SendTypingTarget(matching): %v", err)
	}
	if getCalls != 3 || sendCalls != 2 {
		t.Fatalf("after repeated verified start: getCalls=%d sendCalls=%d, want 3/2", getCalls, sendCalls)
	}
	if len(sentClients) != 2 || sentClients[0] != cli1 || sentClients[1] != cli1 {
		t.Fatalf("sentClients = %v, want [cli1 cli1]", sentClients)
	}

	// Renumbering thread 42 to another peer within cli1 is refused on the very next start.
	returnedParticipants = []*gmproto.Participant{
		{ID: &gmproto.SmallInfo{Number: "+15550001111"}, IsMe: true},
		{ID: &gmproto.SmallInfo{Number: "+15558887777"}, FormattedNumber: "+15558887777"},
	}
	if err := a.SendTypingTarget(context.Background(), target); err == nil {
		t.Fatal("SendTypingTarget() succeeded after same-generation thread renumber, want refusal")
	}
	if getCalls != 4 || sendCalls != 2 {
		t.Fatalf("after same-gen renumber: getCalls=%d sendCalls=%d, want 4/2", getCalls, sendCalls)
	}

	// 3. Switching Google client generation restores verification cleanly on the new client.
	returnedParticipants = []*gmproto.Participant{
		{ID: &gmproto.SmallInfo{Number: "+15550001111"}, IsMe: true, SimPayload: &gmproto.SIMPayload{SIMNumber: 1}},
		{ID: &gmproto.SmallInfo{Number: "+15551234567"}, FormattedNumber: "+15551234567"},
	}
	cli2 := &client.Client{}
	gen2 := a.BeginGoogleGeneration(cli2)
	defer gen2.Release()
	if err := a.SendTypingTarget(context.Background(), target); err != nil {
		t.Fatalf("SendTypingTarget(gen2): %v", err)
	}
	if getCalls != 5 || sendCalls != 3 || sentClients[2] != cli2 {
		t.Fatalf("after generation change: getCalls=%d sendCalls=%d sentClients=%v, want 5/3/[cli1 cli1 cli2]", getCalls, sendCalls, sentClients)
	}

	// 4. Mid-lookup opt-out in store aborts before calling SetTyping.
	getCalls = 0
	sendCalls = 0
	cli3 := &client.Client{}
	gen3 := a.BeginGoogleGeneration(cli3)
	defer gen3.Release()
	getGoogleConversationForTyping = func(_ context.Context, _ *App, _ *client.Client, _ string) (*gmproto.Conversation, error) {
		getCalls++
		if err := a.Store.SetSendTypingIndicatorsEnabled(false); err != nil {
			t.Fatal(err)
		}
		return &gmproto.Conversation{
			ConversationID: "42",
			Type:           gmproto.ConversationType_RCS,
			Participants:   returnedParticipants,
		}, nil
	}
	var skipErr *TypingSkipError
	if err := a.SendTypingTarget(context.Background(), target); !errors.As(err, &skipErr) || skipErr.Reason != "disabled" {
		t.Fatalf("mid-lookup opt-out err = %v, want TypingSkipError(disabled)", err)
	}
	if sendCalls != 0 {
		t.Fatalf("sendCalls = %d after mid-lookup opt-out, want 0", sendCalls)
	}

	// 5. Re-enabling settings and releasing or swapping generation mid-lookup aborts with not_connected before SetTyping.
	if err := a.Store.SetSendTypingIndicatorsEnabled(true); err != nil {
		t.Fatal(err)
	}
	cli4 := &client.Client{}
	gen4 := a.BeginGoogleGeneration(cli4)
	getGoogleConversationForTyping = func(_ context.Context, _ *App, _ *client.Client, _ string) (*gmproto.Conversation, error) {
		gen4.Release()
		return &gmproto.Conversation{
			ConversationID: "42",
			Type:           gmproto.ConversationType_RCS,
			Participants:   returnedParticipants,
		}, nil
	}
	if err := a.SendTypingTarget(context.Background(), target); !errors.As(err, &skipErr) || skipErr.Reason != "not_connected" {
		t.Fatalf("mid-lookup generation release err = %v, want TypingSkipError(not_connected)", err)
	}
	if sendCalls != 0 {
		t.Fatalf("sendCalls = %d after generation release, want 0", sendCalls)
	}

	// Swapping directly from cli5 -> cli6 mid-lookup rejects pairing cli5 metadata with cli6.
	cli5 := &client.Client{}
	cli6 := &client.Client{}
	gen5 := a.BeginGoogleGeneration(cli5)
	defer gen5.Release()
	getGoogleConversationForTyping = func(_ context.Context, appRef *App, lookupCli *client.Client, _ string) (*gmproto.Conversation, error) {
		if lookupCli != cli5 {
			t.Fatalf("lookupCli = %v, want cli5", lookupCli)
		}
		_ = appRef.BeginGoogleGeneration(cli6)
		return &gmproto.Conversation{
			ConversationID: "42",
			Type:           gmproto.ConversationType_RCS,
			Participants:   returnedParticipants,
		}, nil
	}
	if err := a.SendTypingTarget(context.Background(), target); !errors.As(err, &skipErr) || skipErr.Reason != "not_connected" {
		t.Fatalf("mid-lookup client swap err = %v, want TypingSkipError(not_connected)", err)
	}
	if sendCalls != 0 {
		t.Fatalf("sendCalls = %d after client swap, want 0", sendCalls)
	}
}

func TestClearTypingTargetSendsStopWhileDisabled(t *testing.T) {
	a := testSendApp(t)
	if err := a.Store.SetSendTypingIndicatorsEnabled(false); err != nil {
		t.Fatal(err)
	}

	origWA := sendWhatsAppTyping
	origSig := sendSignalTyping
	t.Cleanup(func() {
		sendWhatsAppTyping = origWA
		sendSignalTyping = origSig
	})

	var got []string
	sendWhatsAppTyping = func(_ context.Context, _ *App, conversationID string, typing bool) error {
		if typing {
			t.Fatal("ClearTypingTarget sent typing=true to WhatsApp")
		}
		got = append(got, "wa:"+conversationID)
		return nil
	}
	sendSignalTyping = func(_ context.Context, _ *App, conversationID string, typing bool) error {
		if typing {
			t.Fatal("ClearTypingTarget sent typing=true to Signal")
		}
		got = append(got, "sig:"+conversationID)
		return nil
	}

	// Regular SendTypingTarget still refuses while disabled.
	var skipErr *TypingSkipError
	if err := a.SendTypingTarget(context.Background(), TypingTargetRequest{
		Platform: "whatsapp",
		RemoteID: "15551234567@s.whatsapp.net",
		Typing:   true,
	}); !errors.As(err, &skipErr) || skipErr.Reason != "disabled" {
		t.Fatalf("SendTypingTarget while disabled = %v, want disabled", err)
	}

	// ClearTypingTarget forces Typing=false and succeeds for WhatsApp and Signal.
	if err := a.ClearTypingTarget(context.Background(), TypingTargetRequest{
		Platform: "whatsapp",
		RemoteID: "15551234567@s.whatsapp.net",
		Typing:   true,
	}); err != nil {
		t.Fatalf("ClearTypingTarget(whatsapp): %v", err)
	}
	if err := a.ClearTypingTarget(context.Background(), TypingTargetRequest{
		Platform: "signal",
		RemoteID: "signal:+15559998888",
		Typing:   true,
	}); err != nil {
		t.Fatalf("ClearTypingTarget(signal): %v", err)
	}
	if len(got) != 2 || got[0] != "wa:15551234567@s.whatsapp.net" || got[1] != "sig:signal:+15559998888" {
		t.Fatalf("ClearTypingTarget calls = %v", got)
	}
	if gen := a.SignalTypingStartGeneration(); gen != 0 {
		t.Fatalf("SignalTypingStartGeneration() without bridge = %d, want 0", gen)
	}
}
