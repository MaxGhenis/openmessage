package whatsapplive

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/whatsmeow"
	wastore "go.mau.fi/whatsmeow/store"
	watypes "go.mau.fi/whatsmeow/types"
	waevents "go.mau.fi/whatsmeow/types/events"

	"github.com/maxghenis/openmessage/internal/db"
)

func TestHandleChatPresenceSkipsSelfAndCapturesAudioMedia(t *testing.T) {
	store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer store.Close()

	type typingCall struct {
		conversationID string
		senderName     string
		senderNumber   string
		typing         bool
		media          string
	}
	var calls []typingCall

	ownJID := watypes.NewJID("15550001111", watypes.DefaultUserServer)
	peerJID := watypes.NewJID("15551234567", watypes.DefaultUserServer)

	bridge := &Bridge{
		store:  store,
		logger: zerolog.Nop(),
		client: &whatsmeow.Client{
			Store: &wastore.Device{ID: &ownJID},
		},
		callbacks: Callbacks{
			OnTypingState: func(conversationID, senderName, senderNumber string, typing bool, media string) {
				calls = append(calls, typingCall{conversationID, senderName, senderNumber, typing, media})
			},
		},
	}

	// Self-originated events (IsFromMe or own JID) must be suppressed.
	bridge.handleChatPresence(&waevents.ChatPresence{
		MessageSource: watypes.MessageSource{Chat: peerJID, Sender: ownJID, IsFromMe: true},
		State:         watypes.ChatPresenceComposing,
	})
	bridge.handleChatPresence(&waevents.ChatPresence{
		MessageSource: watypes.MessageSource{Chat: peerJID, Sender: ownJID},
		State:         watypes.ChatPresenceComposing,
	})
	if len(calls) != 0 {
		t.Fatalf("expected self chat presence to be ignored, got %+v", calls)
	}

	// Peer recording audio should forward media="audio".
	bridge.handleChatPresence(&waevents.ChatPresence{
		MessageSource: watypes.MessageSource{Chat: peerJID, Sender: peerJID},
		State:         watypes.ChatPresenceComposing,
		Media:         watypes.ChatPresenceMediaAudio,
	})
	// Peer paused should clear typing with empty media.
	bridge.handleChatPresence(&waevents.ChatPresence{
		MessageSource: watypes.MessageSource{Chat: peerJID, Sender: peerJID},
		State:         watypes.ChatPresencePaused,
		Media:         watypes.ChatPresenceMediaAudio,
	})

	if len(calls) != 2 {
		t.Fatalf("len(calls) = %d, want 2", len(calls))
	}
	if calls[0].conversationID != "whatsapp:15551234567@s.whatsapp.net" || !calls[0].typing || calls[0].media != "audio" || calls[0].senderName != "" || calls[0].senderNumber != "+15551234567" {
		t.Fatalf("calls[0] = %+v, want audio composing with empty unresolved senderName and E.164 senderNumber", calls[0])
	}
	if calls[1].typing || calls[1].media != "" {
		t.Fatalf("calls[1] = %+v, want paused with empty media", calls[1])
	}
}

func TestEnsurePresenceAvailableRetriesOncePushNameArrives(t *testing.T) {
	origSendPresence := sendPresence
	t.Cleanup(func() { sendPresence = origSendPresence })

	var presences []watypes.Presence
	sendPresence = func(_ *whatsmeow.Client, _ context.Context, state watypes.Presence) error {
		presences = append(presences, state)
		return nil
	}

	ownJID := watypes.NewJID("15550001111", watypes.DefaultUserServer)
	cli := &whatsmeow.Client{
		Store: &wastore.Device{ID: &ownJID, PushName: ""},
	}
	bridge := &Bridge{
		logger: zerolog.Nop(),
		client: cli,
	}

	bridge.handleConnected()
	if len(presences) != 0 {
		t.Fatalf("expected no SendPresence while PushName is empty, got %v", presences)
	}

	cli.Store.PushName = "Jonathan"
	bridge.applyEvent(&waevents.PushNameSetting{})
	if len(presences) != 1 || presences[0] != watypes.PresenceAvailable {
		t.Fatalf("presences after PushNameSetting = %v, want [available]", presences)
	}

	// Subsequent events on same connection should not spam SendPresence.
	bridge.applyEvent(&waevents.OfflineSyncCompleted{})
	if len(presences) != 1 {
		t.Fatalf("presences count after duplicate event = %d, want 1", len(presences))
	}

	// Disconnect resets flag for next reconnect.
	bridge.handleDisconnected("test")
	bridge.handleConnected()
	if len(presences) != 2 {
		t.Fatalf("presences count after reconnect = %d, want 2", len(presences))
	}
}

func TestSendTypingDispatchesChatPresence(t *testing.T) {
	origConnected := clientIsConnected
	origSendChatPresence := sendChatPresence
	origSendPresence := sendPresence
	t.Cleanup(func() {
		clientIsConnected = origConnected
		sendChatPresence = origSendChatPresence
		sendPresence = origSendPresence
	})

	clientIsConnected = func(*whatsmeow.Client) bool { return true }
	sendPresence = func(*whatsmeow.Client, context.Context, watypes.Presence) error { return nil }

	type sentPresence struct {
		jid   watypes.JID
		state watypes.ChatPresence
		media watypes.ChatPresenceMedia
	}
	var sent []sentPresence
	sendChatPresence = func(_ *whatsmeow.Client, _ context.Context, jid watypes.JID, state watypes.ChatPresence, media watypes.ChatPresenceMedia) error {
		sent = append(sent, sentPresence{jid: jid, state: state, media: media})
		return nil
	}

	ownJID := watypes.NewJID("15550001111", watypes.DefaultUserServer)
	bridge := &Bridge{
		logger:    zerolog.Nop(),
		connected: true,
		client: &whatsmeow.Client{
			Store: &wastore.Device{ID: &ownJID, PushName: "Jonathan"},
		},
	}

	if err := bridge.SendTyping(context.Background(), "whatsapp:15551234567@s.whatsapp.net", true); err != nil {
		t.Fatalf("SendTyping(true): %v", err)
	}
	if err := bridge.SendTyping(context.Background(), "whatsapp:15551234567@s.whatsapp.net", false); err != nil {
		t.Fatalf("SendTyping(false): %v", err)
	}

	if len(sent) != 2 {
		t.Fatalf("len(sent) = %d, want 2", len(sent))
	}
	if sent[0].jid.String() != "15551234567@s.whatsapp.net" || sent[0].state != watypes.ChatPresenceComposing {
		t.Fatalf("sent[0] = %+v, want composing", sent[0])
	}
	if sent[1].state != watypes.ChatPresencePaused {
		t.Fatalf("sent[1] = %+v, want paused", sent[1])
	}
}

func TestSendTypingDoesNotRaceWithPushNameUpdate(t *testing.T) {
	origConnected := clientIsConnected
	origSendChatPresence := sendChatPresence
	origSendPresence := sendPresence
	t.Cleanup(func() {
		clientIsConnected = origConnected
		sendChatPresence = origSendChatPresence
		sendPresence = origSendPresence
	})

	clientIsConnected = func(*whatsmeow.Client) bool { return true }
	sendChatPresence = func(*whatsmeow.Client, context.Context, watypes.JID, watypes.ChatPresence, watypes.ChatPresenceMedia) error {
		return nil
	}
	sendPresence = func(*whatsmeow.Client, context.Context, watypes.Presence) error {
		return nil
	}

	ownJID := watypes.NewJID("15550001111", watypes.DefaultUserServer)
	cli := &whatsmeow.Client{
		Store: &wastore.Device{ID: &ownJID, PushName: "Initial"},
	}
	bridge := &Bridge{
		logger:    zerolog.Nop(),
		connected: true,
		client:    cli,
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 100; i++ {
			cli.Store.PushName = "Updated"
			bridge.applyEvent(&waevents.PushNameSetting{})
			time.Sleep(10 * time.Microsecond)
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 100; i++ {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			_ = bridge.SendTyping(ctx, "whatsapp:15551234567@s.whatsapp.net", true)
			time.Sleep(10 * time.Microsecond)
		}
	}()
	wg.Wait()
}

func TestSendTypingDisconnectedReportsNotConnectedSkip(t *testing.T) {
	bridge := &Bridge{logger: zerolog.Nop()}
	err := bridge.SendTyping(context.Background(), "whatsapp:15551234567@s.whatsapp.net", true)
	var skipper interface{ TypingSkipReason() string }
	if !errors.As(err, &skipper) || skipper.TypingSkipReason() != "not_connected" {
		t.Fatalf("disconnected SendTyping error = %v, want TypingSkipReason=not_connected", err)
	}
}

func TestAccountResetCallbackFiresOnLogoutAndPairSuccessOnly(t *testing.T) {
	var resets int
	bridge := &Bridge{
		logger: zerolog.Nop(),
		callbacks: Callbacks{
			OnAccountReset: func() { resets++ },
		},
	}

	bridge.applyEvent(&waevents.Disconnected{})
	if resets != 0 {
		t.Fatalf("resets after transient Disconnected = %d, want 0", resets)
	}
	bridge.applyEvent(&waevents.ConnectFailure{Reason: waevents.ConnectFailureGeneric})
	if resets != 0 {
		t.Fatalf("resets after non-logout ConnectFailure = %d, want 0", resets)
	}

	bridge.applyEvent(&waevents.LoggedOut{Reason: waevents.ConnectFailureLoggedOut})
	bridge.applyEvent(&waevents.ConnectFailure{Reason: waevents.ConnectFailureLoggedOut})
	bridge.applyEvent(&waevents.PairSuccess{})
	if resets != 3 {
		t.Fatalf("resets after LoggedOut + logout ConnectFailure + PairSuccess = %d, want 3", resets)
	}
}
