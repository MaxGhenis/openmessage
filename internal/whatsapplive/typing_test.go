package whatsapplive

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/whatsmeow"
	waCommon "go.mau.fi/whatsmeow/proto/waCommon"
	waE2E "go.mau.fi/whatsmeow/proto/waE2E"
	waHistorySync "go.mau.fi/whatsmeow/proto/waHistorySync"
	waWeb "go.mau.fi/whatsmeow/proto/waWeb"
	wastore "go.mau.fi/whatsmeow/store"
	watypes "go.mau.fi/whatsmeow/types"
	waevents "go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"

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

func TestHistorySyncAndStoredRowsSkipTypingClearButKeepImportAndNotifications(t *testing.T) {
	store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer store.Close()

	ownJID := watypes.NewJID("15550001111", watypes.DefaultUserServer)
	peerJID := watypes.NewJID("15551234567", watypes.DefaultUserServer)

	var typingStops []string
	var incomingNotifs []string
	var msgChanges []string
	var convChanges int

	bridge := &Bridge{
		store:  store,
		logger: zerolog.Nop(),
		client: &whatsmeow.Client{
			Store: &wastore.Device{ID: &ownJID},
		},
		callbacks: Callbacks{
			OnTypingState: func(conversationID, senderName, senderNumber string, typing bool, media string) {
				if !typing {
					typingStops = append(typingStops, conversationID)
				}
			},
			OnIncomingMessage: func(msg *db.Message) {
				if msg != nil {
					incomingNotifs = append(incomingNotifs, msg.MessageID)
				}
			},
			OnMessagesChange: func(conversationID string) {
				msgChanges = append(msgChanges, conversationID)
			},
			OnConversationsChange: func() {
				convChanges++
			},
		},
	}

	recentTS := time.Now().Add(-15 * time.Second)
	history := &waHistorySync.HistorySync{
		SyncType: waHistorySync.HistorySync_RECENT.Enum(),
		Conversations: []*waHistorySync.Conversation{{
			ID: proto.String(peerJID.String()),
			Messages: []*waHistorySync.HistorySyncMsg{{
				Message: &waWeb.WebMessageInfo{
					Key: &waCommon.MessageKey{
						RemoteJID: proto.String(peerJID.String()),
						FromMe:    proto.Bool(false),
						ID:        proto.String("wa-hist-recent"),
					},
					Message:          &waE2E.Message{Conversation: proto.String("recent history import")},
					MessageTimestamp: proto.Uint64(uint64(recentTS.Unix())),
					PushName:         proto.String("Alice"),
				},
			}},
		}},
	}

	bridge.handleEvent(&waevents.HistorySync{Data: history})

	if len(typingStops) != 0 {
		t.Fatalf("typingStops after history sync = %v, want 0", typingStops)
	}
	if _, err := store.GetMessageByID("whatsapp:wa-hist-recent"); err != nil {
		t.Fatalf("expected imported history message in store: %v", err)
	}
	if len(incomingNotifs) != 1 || incomingNotifs[0] != "whatsapp:wa-hist-recent" {
		t.Fatalf("incomingNotifs after history sync = %v, want [whatsapp:wa-hist-recent]", incomingNotifs)
	}
	if len(msgChanges) != 1 || convChanges != 1 {
		t.Fatalf("UI change callbacks = (msgs=%d, convs=%d), want (1, 1)", len(msgChanges), convChanges)
	}

	// Re-delivering an already-stored recent message on the live path must not clear typing either.
	bridge.handleMessage(&waevents.Message{
		Info: watypes.MessageInfo{
			MessageSource: watypes.MessageSource{Chat: peerJID, Sender: peerJID, IsFromMe: false},
			ID:            watypes.MessageID("wa-hist-recent"),
			Timestamp:     recentTS,
			PushName:      "Alice",
		},
		Message: &waE2E.Message{Conversation: proto.String("recent history import")},
	})
	if len(typingStops) != 0 {
		t.Fatalf("typingStops after already-stored live redelivery = %v, want 0", typingStops)
	}

	// A brand-new live recent incoming message does emit a typing stop.
	bridge.handleMessage(&waevents.Message{
		Info: watypes.MessageInfo{
			MessageSource: watypes.MessageSource{Chat: peerJID, Sender: peerJID, IsFromMe: false},
			ID:            watypes.MessageID("wa-live-new"),
			Timestamp:     time.Now().Add(-2 * time.Second),
			PushName:      "Alice",
		},
		Message: &waE2E.Message{Conversation: proto.String("brand new live message")},
	})
	if len(typingStops) != 1 || typingStops[0] != waConversationID(peerJID) {
		t.Fatalf("typingStops after brand-new live message = %v, want [%s]", typingStops, waConversationID(peerJID))
	}
}
