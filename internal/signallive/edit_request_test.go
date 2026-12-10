package signallive

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"path/filepath"
	"reflect"
	"strings"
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

	// Cross-conversation quote target (e.g. same-millisecond send in chat A when editing chat B) must not match.
	if _, err := bridge.SendEditRequest("signal:+15559998888", "1700000000222", "new", ReplyTarget{RemoteID: "1700000000100"}); !errors.Is(err, ErrReplyTargetNotFound) {
		t.Fatalf("SendEditRequest(cross-conversation quote) err = %v, want ErrReplyTargetNotFound", err)
	}
	if called {
		t.Fatal("signal-cli was called for cross-conversation quote target")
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

	// Second synced message in the same millisecond stored under signal:synced:... resolves via signal_synced_messages.
	syncedID := "signal:" + signalSyncedSourceID(convoID, recentTS)
	if err := store.InTx(func(tx *db.StoreTx) error {
		if err := tx.UpsertMessage(&db.Message{
			MessageID:      syncedID,
			ConversationID: convoID,
			Body:           "synced collision",
			TimestampMS:    recentTS,
			Status:         "sent",
			IsFromMe:       true,
			SourcePlatform: "signal",
			SourceID:       strings.TrimPrefix(syncedID, "signal:"),
		}); err != nil {
			return err
		}
		return tx.RecordSignalSyncedMessage(convoID, recentTS, syncedID)
	}); err != nil {
		t.Fatalf("seed synced collision message: %v", err)
	}
	capturedMethod = ""
	capturedParams = nil
	updatedSynced, err := bridge.EditMessage(convoID, syncedID, "after synced")
	if err != nil {
		t.Fatalf("EditMessage(synced fallback) error = %v", err)
	}
	if updatedSynced.Body != "after synced" || !updatedSynced.Edited {
		t.Fatalf("updated synced message = %+v", updatedSynced)
	}
	wantSyncedParams := map[string]any{
		"account":       "+15551230000",
		"message":       "after synced",
		"editTimestamp": recentTS,
		"groupId":       "group-123",
	}
	if capturedMethod != "send" || !reflect.DeepEqual(capturedParams, wantSyncedParams) {
		t.Fatalf("synced fallback edit daemon RPC = (%q, %#v), want (send, %#v)", capturedMethod, capturedParams, wantSyncedParams)
	}

	// Legacy Signal reply whose ReplyToID matches no stored message falls back to editing without quote.
	missingQuoteReplyID := "signal:1700092800099"
	if err := store.UpsertMessage(&db.Message{
		MessageID:      missingQuoteReplyID,
		ConversationID: convoID,
		SenderNumber:   "+15551230000",
		Body:           "reply with unresolvable quote",
		TimestampMS:    recentTS,
		Status:         "sent",
		IsFromMe:       true,
		ReplyToID:      "signal:missing-parent-aci-hash",
		SourcePlatform: "signal",
		SourceID:       "1700092800099",
	}); err != nil {
		t.Fatalf("seed reply with missing quote target: %v", err)
	}
	capturedMethod = ""
	capturedParams = nil
	updatedMissingQuote, err := bridge.EditMessage(convoID, missingQuoteReplyID, "after unresolvable quote")
	if err != nil {
		t.Fatalf("EditMessage(missing quote fallback) error = %v", err)
	}
	if updatedMissingQuote.Body != "after unresolvable quote" || !updatedMissingQuote.Edited {
		t.Fatalf("updated missing-quote message = %+v", updatedMissingQuote)
	}
	wantMissingQuoteParams := map[string]any{
		"account":       "+15551230000",
		"message":       "after unresolvable quote",
		"editTimestamp": int64(1700092800099),
		"groupId":       "group-123",
	}
	if capturedMethod != "send" || !reflect.DeepEqual(capturedParams, wantMissingQuoteParams) {
		t.Fatalf("missing-quote fallback daemon RPC = (%q, %#v), want (send, %#v)", capturedMethod, capturedParams, wantMissingQuoteParams)
	}

	// Cross-conversation quote target (chat A owns signal:T, chat B edits a reply whose ReplyToID is signal:T)
	// must also fall back to editing without quote rather than quoting chat A's message.
	if err := store.UpsertMessage(&db.Message{
		MessageID:      "signal:1700092800050",
		ConversationID: "signal:+15559998888",
		SenderNumber:   "+15551230000",
		Body:           "chat A secret message",
		TimestampMS:    1700092800050,
		Status:         "sent",
		IsFromMe:       true,
		SourcePlatform: "signal",
		SourceID:       "1700092800050",
	}); err != nil {
		t.Fatalf("seed chat A message: %v", err)
	}
	crossChatReplyID := "signal:1700092800150"
	if err := store.UpsertMessage(&db.Message{
		MessageID:      crossChatReplyID,
		ConversationID: convoID,
		SenderNumber:   "+15551230000",
		Body:           "chat B reply with colliding timestamp",
		TimestampMS:    recentTS,
		Status:         "sent",
		IsFromMe:       true,
		ReplyToID:      "signal:1700092800050",
		SourcePlatform: "signal",
		SourceID:       "1700092800150",
	}); err != nil {
		t.Fatalf("seed chat B reply: %v", err)
	}
	capturedMethod = ""
	capturedParams = nil
	updatedCrossChat, err := bridge.EditMessage(convoID, crossChatReplyID, "after cross-chat fallback")
	if err != nil {
		t.Fatalf("EditMessage(cross-chat quote fallback) error = %v", err)
	}
	if updatedCrossChat.Body != "after cross-chat fallback" || !updatedCrossChat.Edited {
		t.Fatalf("updated cross-chat message = %+v", updatedCrossChat)
	}
	wantCrossChatParams := map[string]any{
		"account":       "+15551230000",
		"message":       "after cross-chat fallback",
		"editTimestamp": int64(1700092800150),
		"groupId":       "group-123",
	}
	if capturedMethod != "send" || !reflect.DeepEqual(capturedParams, wantCrossChatParams) {
		t.Fatalf("cross-chat fallback daemon RPC = (%q, %#v), want (send, %#v)", capturedMethod, capturedParams, wantCrossChatParams)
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
	}, true); err != nil {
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
	}, true); err != nil {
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
	}, true); err != nil {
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
	}, true); err != nil {
		t.Fatalf("handleSentMessage(late base): %v", err)
	}
	selfMerged, err := store.GetMessageByID("signal:1700092000000")
	if err != nil || selfMerged == nil || selfMerged.Body != "self edited early" || !selfMerged.Edited {
		t.Fatalf("self merged msg = %+v, err=%v; want self edited early / Edited=true", selfMerged, err)
	}
}
