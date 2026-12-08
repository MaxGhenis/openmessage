package app

import (
	"context"
	"errors"
	"testing"
	"time"

	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"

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
	getGoogleConversationForTyping = func(_ context.Context, _ *App, conversationID string) (*gmproto.Conversation, error) {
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
	sendGoogleTyping = func(_ context.Context, _ *App, conversationID string, sim *gmproto.SIMPayload) error {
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
	// typing=false is a no-op for Google Messages (auto-expires server-side).
	if err := a.SendTypingPlatform(context.Background(), "sms", "rcs-conv", false); err != nil {
		t.Fatalf("SendTypingPlatform(rcs, false): %v", err)
	}
	if err := a.SendTypingPlatform(context.Background(), "sms", "sms-conv", true); err != nil {
		t.Fatalf("SendTypingPlatform(sms, true): %v", err)
	}
	if err := a.SendTypingPlatform(context.Background(), "sms", "sms-conv", true); err != nil {
		t.Fatalf("second SendTypingPlatform(sms, true): %v", err)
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

	getGoogleConversationForTyping = func(_ context.Context, _ *App, _ string) (*gmproto.Conversation, error) {
		t.Fatal("GetConversation should not be called when cache is warm")
		return nil, nil
	}
	var sent int
	sendGoogleTyping = func(_ context.Context, _ *App, conversationID string, sim *gmproto.SIMPayload) error {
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
