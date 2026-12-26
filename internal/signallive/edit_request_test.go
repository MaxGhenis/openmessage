package signallive

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/maxghenis/openmessage/internal/db"
)

func TestSendEditRequestRunsSignalCLIWithEditTimestamp(t *testing.T) {
	store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer store.Close()

	if err := store.UpsertMessage(&db.Message{
		MessageID:      "signal:1700000000100",
		ConversationID: "signal:+15551234567",
		SenderNumber:   "+15551234567",
		Body:           "quoted text",
		TimestampMS:    1700000000100,
		SourcePlatform: "signal",
	}); err != nil {
		t.Fatalf("seed reply target: %v", err)
	}

	bridge := &Bridge{
		account:   "+15551230000",
		connected: true,
		configDir: t.TempDir(),
		store:     store,
		logger:    zerolog.Nop(),
	}

	var capturedMethod string
	var capturedParams map[string]any
	installDaemonCallForTest(bridge, func(_ context.Context, method string, params map[string]any) (json.RawMessage, error) {
		capturedMethod = method
		capturedParams = maps.Clone(params)
		return json.RawMessage(`{"timestamp":1700000009999,"results":[{"recipientAddress":{"number":"+15551234567"},"type":"SUCCESS"}]}`), nil
	})

	ts, err := bridge.SendEditRequest(
		"signal:+15551234567",
		"1700000000222",
		"  edited signal body  ",
		ReplyTarget{RemoteID: "signal:1700000000100"},
	)
	if err != nil {
		t.Fatalf("SendEditRequest() error = %v", err)
	}
	if ts != 1700000009999 {
		t.Fatalf("timestamp = %d, want 1700000009999", ts)
	}
	wantParams := map[string]any{
		"account":        "+15551230000",
		"message":        "edited signal body",
		"editTimestamp":  int64(1700000000222),
		"quoteTimestamp": int64(1700000000100),
		"quoteAuthor":    "+15551234567",
		"quoteMessage":   "quoted text",
		"recipients":     []string{"+15551234567"},
	}
	if capturedMethod != "send" || !reflect.DeepEqual(capturedParams, wantParams) {
		t.Fatalf("daemon RPC = (%q, %#v), want (send, %#v)", capturedMethod, capturedParams, wantParams)
	}

	// Non-timestamp IDs must be rejected before invoking signal-cli.
	called := false
	installDaemonCallForTest(bridge, func(context.Context, string, map[string]any) (json.RawMessage, error) {
		called = true
		return nil, nil
	})
	for _, badID := range []string{"", "local:abc", "signal:local:abc", "missing-edit:abc", "received:abc"} {
		if _, err := bridge.SendEditRequest("signal:+15551234567", badID, "new", ReplyTarget{}); !errors.Is(err, ErrEditNotEditable) {
			t.Fatalf("SendEditRequest(%q) err = %v, want ErrEditNotEditable", badID, err)
		}
	}
	if called {
		t.Fatal("signal-cli was called for non-timestamp edit target")
	}

	// Missing quote target must fail instead of silently dropping quote flags.
	if _, err := bridge.SendEditRequest("signal:+15551234567", "1700000000222", "new", ReplyTarget{RemoteID: "signal:999999"}); err == nil {
		t.Fatal("SendEditRequest(missing quote target) succeeded, want error")
	}
	if called {
		t.Fatal("signal-cli was called when quote resolution failed")
	}
}

func TestLegacySignalEditMessageEnforcesEligibilityAndWindow(t *testing.T) {
	store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer store.Close()

	convoID := "signal-group:group-123"
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: convoID,
		Name:           "Crew",
		IsGroup:        true,
		SourcePlatform: "signal",
		LastMessageTS:  1700000000000,
	}); err != nil {
		t.Fatalf("seed conversation: %v", err)
	}

	fixedNow := time.UnixMilli(1700100000000)
	originalNow := now
	defer func() {
		now = originalNow
	}()
	now = func() time.Time { return fixedNow }

	bridge := &Bridge{
		account:   "+15551230000",
		connected: true,
		configDir: t.TempDir(),
		store:     store,
		logger:    zerolog.Nop(),
	}

	var capturedMethod string
	var capturedParams map[string]any
	installDaemonCallForTest(bridge, func(_ context.Context, method string, params map[string]any) (json.RawMessage, error) {
		capturedMethod = method
		capturedParams = maps.Clone(params)
		return json.RawMessage(`{"timestamp":1700100000111,"results":[{"recipientAddress":{"number":"+15551234567"},"type":"SUCCESS"}]}`), nil
	})

	recentTS := fixedNow.Add(-2 * time.Hour).UnixMilli()
	expiredTS := fixedNow.Add(-25 * time.Hour).UnixMilli()
	for _, m := range []*db.Message{
		{
			MessageID: "signal:1700092800000", ConversationID: convoID, Body: "before",
			TimestampMS: recentTS, Status: "sent", IsFromMe: true,
			SourcePlatform: "signal", SourceID: "1700092800000",
		},
		{
			MessageID: "signal:1700010000000", ConversationID: convoID, Body: "old",
			TimestampMS: expiredTS, Status: "sent", IsFromMe: true,
			SourcePlatform: "signal", SourceID: "1700010000000",
		},
		{
			MessageID: "signal:local:deadbeef", ConversationID: convoID, Body: "local only",
			TimestampMS: recentTS, Status: "sent", IsFromMe: true,
			SourcePlatform: "signal", SourceID: "local:deadbeef",
		},
		{
			MessageID: "signal:1700092800001", ConversationID: convoID, Body: "incoming",
			TimestampMS: recentTS, Status: "delivered", IsFromMe: false,
			SourcePlatform: "signal", SourceID: "1700092800001",
		},
	} {
		if err := store.UpsertMessage(m); err != nil {
			t.Fatalf("seed %s: %v", m.MessageID, err)
		}
	}

	updated, err := bridge.EditMessage(convoID, "signal:1700092800000", "after")
	if err != nil {
		t.Fatalf("EditMessage(recent) error = %v", err)
	}
	if updated.Body != "after" || !updated.Edited {
		t.Fatalf("updated message = %+v", updated)
	}
	wantParams := map[string]any{
		"account":       "+15551230000",
		"message":       "after",
		"editTimestamp": int64(1700092800000),
		"groupId":       "group-123",
	}
	if capturedMethod != "send" || !reflect.DeepEqual(capturedParams, wantParams) {
		t.Fatalf("group edit daemon RPC = (%q, %#v), want (send, %#v)", capturedMethod, capturedParams, wantParams)
	}

	if _, err := bridge.EditMessage(convoID, "signal:1700010000000", "nope"); !errors.Is(err, ErrEditWindowExpired) {
		t.Fatalf("expired err = %v, want ErrEditWindowExpired", err)
	}
	if _, err := bridge.EditMessage(convoID, "signal:local:deadbeef", "nope"); !errors.Is(err, ErrEditNotEditable) {
		t.Fatalf("local err = %v, want ErrEditNotEditable", err)
	}
	if _, err := bridge.EditMessage(convoID, "signal:1700092800001", "nope"); !errors.Is(err, ErrEditNotEditable) {
		t.Fatalf("incoming err = %v, want ErrEditNotEditable", err)
	}
	if _, err := bridge.EditMessage(convoID, "signal:999", "nope"); !errors.Is(err, ErrEditTargetNotFound) {
		t.Fatalf("missing err = %v, want ErrEditTargetNotFound", err)
	}
}

// An edit can arrive before the message it edits. The edited text stays, so
// the mention flag must be the edit's too, and the alert shows that text.
func TestSignalEarlyEditDecidesTheMentionFlag(t *testing.T) {
	const account = "+15551230000"
	mentions := map[bool][]signalMention{true: {{Number: account}}}
	for _, edited := range []bool{true, false} {
		store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		b := &Bridge{account: account, connected: true, store: store, logger: zerolog.Nop()}
		var alert string
		b.callbacks.OnIncomingMessage = func(m *db.Message) { alert = m.Body }
		if err := b.handleEditMessage(account, &signalEnvelope{
			Source: "+15551234567", Timestamp: 1700090001000,
			EditMessage: &signalEditMessage{
				TargetSentTimestamp: 1700090000000,
				DataMessage:         &signalDataMessage{Timestamp: 1700090001000, Message: "edited", Mentions: mentions[edited]},
			},
		}); err != nil {
			t.Fatal(err)
		}
		if err := b.handleDataMessage(account, &signalEnvelope{
			Source: "+15551234567", Timestamp: 1700090000000,
			DataMessage: &signalDataMessage{Timestamp: 1700090000000, Message: "original", Mentions: mentions[!edited]},
		}); err != nil {
			t.Fatal(err)
		}
		messages, err := store.GetMessagesByConversation("signal:+15551234567", 10)
		if err != nil || len(messages) != 1 || messages[0].Body != "edited" || messages[0].MentionsMe != edited {
			t.Errorf("messages = %+v, %v; want only the edit, with mentions_me = %v", messages, err, edited)
		}
		if alert != "edited" {
			t.Errorf("the alert shows %q, want the edit", alert)
		}
	}
}

func TestSignalEditPreservationAcrossOutOfOrderAndLateEcho(t *testing.T) {
	store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer store.Close()

	b := &Bridge{
		account:   "+15551230000",
		connected: true,
		store:     store,
		logger:    zerolog.Nop(),
	}

	// 1. Out-of-order incoming edit arrives before original DataMessage.
	if err := b.handleEditMessage("+15551230000", &signalEnvelope{
		Source:    "+15551234567",
		Timestamp: 1700090001000,
		EditMessage: &signalEditMessage{
			TargetSentTimestamp: 1700090000000,
			DataMessage: &signalDataMessage{
				Timestamp: 1700090001000,
				Message:   "edited early",
			},
		},
	}); err != nil {
		t.Fatalf("handleEditMessage(early): %v", err)
	}
	if err := b.handleDataMessage("+15551230000", &signalEnvelope{
		Source:    "+15551234567",
		Timestamp: 1700090000000,
		DataMessage: &signalDataMessage{
			Timestamp: 1700090000000,
			Message:   "original early",
		},
	}); err != nil {
		t.Fatalf("handleDataMessage(): %v", err)
	}
	incomingMsgs, err := store.GetMessagesByConversation("signal:+15551234567", 10)
	if err != nil {
		t.Fatalf("GetMessagesByConversation(incoming): %v", err)
	}
	if len(incomingMsgs) != 1 || incomingMsgs[0].Body != "edited early" || !incomingMsgs[0].Edited {
		t.Fatalf("merged incoming msgs = %+v, want 1 message with edited body and Edited=true", incomingMsgs)
	}

	// 2. Late SentMessage echo after message is already edited must not revert Body.
	if err := store.UpsertMessage(&db.Message{
		MessageID:      "signal:1700091000000",
		ConversationID: "signal:+15551234567",
		SenderName:     "Me",
		SenderNumber:   "+15551230000",
		Body:           "edited sync",
		TimestampMS:    1700091000000,
		Status:         "sent",
		IsFromMe:       true,
		Edited:         true,
		SourcePlatform: "signal",
		SourceID:       "1700091000000",
	}); err != nil {
		t.Fatalf("seed edited outgoing msg: %v", err)
	}
	if err := b.handleSentMessage("+15551230000", &signalEnvelope{
		Source:    "+15551230000",
		Timestamp: 1700091000000,
		SyncMessage: &signalSyncMessage{
			SentMessage: &signalSentMessage{
				Timestamp:   1700091000000,
				Destination: "+15551234567",
				Message:     "original unedited",
			},
		},
	}); err != nil {
		t.Fatalf("handleSentMessage(late echo): %v", err)
	}
	lateEchoGot, err := store.GetMessageByID("signal:1700091000000")
	if err != nil || lateEchoGot == nil || lateEchoGot.Body != "edited sync" || !lateEchoGot.Edited {
		t.Fatalf("after late SentMessage echo = %+v, err=%v; want edited sync / Edited=true", lateEchoGot, err)
	}

	// 3. Out-of-order SentMessage edit arrives before original SentMessage.
	if err := b.handleSentEditMessage("+15551230000", &signalEnvelope{
		Source:    "+15551230000",
		Timestamp: 1700092001000,
		SyncMessage: &signalSyncMessage{
			SentMessage: &signalSentMessage{
				Timestamp:   1700092001000,
				Destination: "+15551234567",
				EditMessage: &signalEditMessage{
					TargetSentTimestamp: 1700092000000,
					DataMessage: &signalDataMessage{
						Timestamp: 1700092001000,
						Message:   "self edited early",
					},
				},
			},
		},
	}); err != nil {
		t.Fatalf("handleSentEditMessage(early): %v", err)
	}
	if err := b.handleSentMessage("+15551230000", &signalEnvelope{
		Source:    "+15551230000",
		Timestamp: 1700092000000,
		SyncMessage: &signalSyncMessage{
			SentMessage: &signalSentMessage{
				Timestamp:   1700092000000,
				Destination: "+15551234567",
				Message:     "self original",
			},
		},
	}); err != nil {
		t.Fatalf("handleSentMessage(late base): %v", err)
	}
	selfMerged, err := store.GetMessageByID("signal:1700092000000")
	if err != nil || selfMerged == nil || selfMerged.Body != "self edited early" || !selfMerged.Edited {
		t.Fatalf("self merged msg = %+v, err=%v; want self edited early / Edited=true", selfMerged, err)
	}
}
