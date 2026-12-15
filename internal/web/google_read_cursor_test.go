package web

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"testing"

	"github.com/rs/zerolog"

	"github.com/maxghenis/openmessage/internal/bridge"
	googleadapter "github.com/maxghenis/openmessage/internal/bridgeadapters/google"
	"github.com/maxghenis/openmessage/internal/db"
)

func newTestGoogleReadReceiptHandler(
	t *testing.T,
	cursor *GoogleReadCursorTracker,
	sendGoogle func(context.Context, any, string, string) error,
) (*db.Store, http.Handler) {
	t.Helper()
	store, err := db.New(filepath.Join(t.TempDir(), "legacy.db"))
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	handler := APIHandlerWithOptions(store, nil, zerolog.Nop(), nil, APIOptions{
		GoogleReadCursorTracker: cursor,
		SendGoogleReadReceipt:   sendGoogle,
		IsConnected:             func() bool { return true },
	})
	return store, handler
}

func TestGoogleReadCursorRequiresPhoneConfirmedBoundaryAndContiguousSeenChain(t *testing.T) {
	cursor := NewGoogleReadCursorTracker()
	gmClient := &testReceiptClient{name: "gm-1"}
	var markReadCalls []string

	store, handler := newTestGoogleReadReceiptHandler(t, cursor, func(_ context.Context, client any, convID, msgID string) error {
		if client != gmClient {
			t.Fatalf("client = %v, want %v", client, gmClient)
		}
		markReadCalls = append(markReadCalls, convID+":"+msgID)
		return nil
	})

	const convID = "gm-conv-1"
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: convID, SourcePlatform: "sms", LastMessageTS: 1000, Participants: "[]",
	}); err != nil {
		t.Fatalf("UpsertConversation(): %v", err)
	}

	// 1. Unread=true initial snapshot establishes no boundary -> live msg skipped.
	cursor.ObserveClientReady(gmClient, []bridge.GoogleConversationBoundary{{
		Client:               gmClient,
		RemoteConversationID: convID,
		Unread:               true,
		LatestMessageID:      "m0",
		LastMessageTS:        1000,
	}})
	cursor.ObserveLiveMessage(bridge.GoogleLiveMessageCandidate{
		Client: gmClient, RemoteConversationID: convID, RemoteMessageID: "m1", TimestampMS: 1100,
	})
	rec := postJSON(t, handler, "/api/read-receipts", map[string]any{
		"conversation_id": convID,
		"messages":        []map[string]any{{"message_id": "m1", "timestamp_ms": 1100}},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if len(markReadCalls) != 0 {
		t.Fatalf("markReadCalls before boundary = %v, want 0", markReadCalls)
	}

	// 2. Phone confirms unread=false at m1 (1100), then m2 (1200) and m3 (1300) arrive live.
	cursor.ObserveConversationSnapshot(bridge.GoogleConversationBoundary{
		Client:               gmClient,
		RemoteConversationID: convID,
		Unread:               false,
		LatestMessageID:      "m1",
		LastMessageTS:        1100,
	})
	cursor.ObserveLiveMessage(bridge.GoogleLiveMessageCandidate{
		Client: gmClient, RemoteConversationID: convID, RemoteMessageID: "m2", TimestampMS: 1200,
	})
	cursor.ObserveLiveMessage(bridge.GoogleLiveMessageCandidate{
		Client: gmClient, RemoteConversationID: convID, RemoteMessageID: "m3", TimestampMS: 1300,
	})

	// Viewing m3 while m2 is unseen must NOT advance MarkRead past m2.
	rec = postJSON(t, handler, "/api/read-receipts", map[string]any{
		"conversation_id": convID,
		"messages":        []map[string]any{{"message_id": "m3", "timestamp_ms": 1300}},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if len(markReadCalls) != 0 {
		t.Fatalf("markReadCalls with unseen m2 = %v, want 0", markReadCalls)
	}

	// Now m2 is viewed (legacy empty source_id falls back to message_id); cursor advances to m3!
	rec = postJSON(t, handler, "/api/read-receipts", map[string]any{
		"conversation_id": convID,
		"messages":        []map[string]any{{"message_id": "m2", "timestamp_ms": 1200}},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Sent    int      `json:"sent"`
		DoneIDs []string `json:"done_ids"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("json.Unmarshal(): %v", err)
	}
	if resp.Sent != 2 || len(resp.DoneIDs) != 2 {
		t.Fatalf("resp = %+v, want sent=2 done_ids=[m2 m3]", resp)
	}
	if len(markReadCalls) != 1 || markReadCalls[0] != convID+":m3" {
		t.Fatalf("markReadCalls = %v, want [%s:m3]", markReadCalls, convID)
	}

	// 3. Realtime gap invalidates continuity until a fresh unread=false snapshot arrives.
	cursor.ObserveRealtimeGap(gmClient, "listen_recovered")
	cursor.ObserveLiveMessage(bridge.GoogleLiveMessageCandidate{
		Client: gmClient, RemoteConversationID: convID, RemoteMessageID: "m4", TimestampMS: 1400,
	})
	rec = postJSON(t, handler, "/api/read-receipts", map[string]any{
		"conversation_id": convID,
		"messages":        []map[string]any{{"message_id": "m4", "timestamp_ms": 1400}},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if len(markReadCalls) != 1 {
		t.Fatalf("markReadCalls during gap = %v, want still 1", markReadCalls)
	}
}

func TestGoogleReadCursorPhoneMarkUnreadAndClientChangeAndFailure(t *testing.T) {
	cursor := NewGoogleReadCursorTracker()
	client1 := &testReceiptClient{name: "gm-1"}
	client2 := &testReceiptClient{name: "gm-2"}

	var failErr error
	var calls int
	store, handler := newTestGoogleReadReceiptHandler(t, cursor, func(_ context.Context, client any, _, _ string) error {
		calls++
		if failErr != nil {
			return failErr
		}
		if client != client1 {
			return googleadapter.ErrGoogleReadReceiptClientChanged
		}
		return nil
	})
	const convID = "gm-conv-2"
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: convID, SourcePlatform: "sms", LastMessageTS: 1000, Participants: "[]",
	}); err != nil {
		t.Fatalf("UpsertConversation(): %v", err)
	}

	cursor.ObserveClientReady(client1, []bridge.GoogleConversationBoundary{{
		Client:               client1,
		RemoteConversationID: convID,
		Unread:               false,
		LatestMessageID:      "m0",
		LastMessageTS:        1000,
	}})

	// Marking conversation unread on the phone invalidates the confirmed boundary.
	cursor.ObserveConversationSnapshot(bridge.GoogleConversationBoundary{
		Client:               client1,
		RemoteConversationID: convID,
		Unread:               true,
		LatestMessageID:      "m0",
		LastMessageTS:        1000,
	})
	cursor.ObserveLiveMessage(bridge.GoogleLiveMessageCandidate{
		Client: client1, RemoteConversationID: convID, RemoteMessageID: "m1", TimestampMS: 1100,
	})
	postJSON(t, handler, "/api/read-receipts", map[string]any{
		"conversation_id": convID,
		"messages":        []map[string]any{{"message_id": "m1", "timestamp_ms": 1100}},
	})
	if calls != 0 {
		t.Fatalf("calls after phone mark-unread = %d, want 0", calls)
	}

	// Re-confirm boundary, receive m1, then test transient pre-dispatch failure keeps m1 retryable.
	cursor.ObserveConversationSnapshot(bridge.GoogleConversationBoundary{
		Client:               client1,
		RemoteConversationID: convID,
		Unread:               false,
		LatestMessageID:      "m0",
		LastMessageTS:        1000,
	})
	cursor.ObserveLiveMessage(bridge.GoogleLiveMessageCandidate{
		Client: client1, RemoteConversationID: convID, RemoteMessageID: "m1", TimestampMS: 1100,
	})
	failErr = bridge.OpError{
		Class:       bridge.FailureTransient,
		Operation:   "mark_read",
		Fingerprint: "transient",
		Dispatch:    bridge.DispatchNotCalled,
		Cause:       errors.New("not connected"),
	}
	rec := postJSON(t, handler, "/api/read-receipts", map[string]any{
		"conversation_id": convID,
		"messages":        []map[string]any{{"message_id": "m1", "timestamp_ms": 1100}},
	})
	var resp struct {
		Sent    int      `json:"sent"`
		DoneIDs []string `json:"done_ids"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	if resp.Sent != 0 || len(resp.DoneIDs) != 0 {
		t.Fatalf("transient failure resp = %+v, want sent=0 done_ids=[]", resp)
	}

	// Clearing failure allows retry to succeed.
	failErr = nil
	rec = postJSON(t, handler, "/api/read-receipts", map[string]any{
		"conversation_id": convID,
		"messages":        []map[string]any{{"message_id": "m1", "timestamp_ms": 1100}},
	})
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	if resp.Sent != 1 || len(resp.DoneIDs) != 1 || resp.DoneIDs[0] != "m1" {
		t.Fatalf("retry resp = %+v, want sent=1 done_ids=[m1]", resp)
	}

	// Client change resets previous client's state.
	cursor.ObserveLiveMessage(bridge.GoogleLiveMessageCandidate{
		Client: client1, RemoteConversationID: convID, RemoteMessageID: "m2", TimestampMS: 1200,
	})
	cursor.ObserveClientReady(client2, nil)
	prevCalls := calls
	postJSON(t, handler, "/api/read-receipts", map[string]any{
		"conversation_id": convID,
		"messages":        []map[string]any{{"message_id": "m2", "timestamp_ms": 1200}},
	})
	if calls != prevCalls {
		t.Fatalf("calls after client change = %d, want %d", calls, prevCalls)
	}
}

func TestGoogleReadCursorIgnoresStaleSnapshotAndDoesNotResurrectInvalidatedBoundary(t *testing.T) {
	cursor := NewGoogleReadCursorTracker()
	oldClient := &testReceiptClient{name: "gm-old"}
	newClient := &testReceiptClient{name: "gm-new"}
	const convID = "gm-conv-race"

	// Stale snapshot from oldClient after ObserveClientReady(newClient) must not revert t.client or wipe state.
	cursor.ObserveClientReady(newClient, []bridge.GoogleConversationBoundary{{
		Client:               newClient,
		RemoteConversationID: convID,
		Unread:               false,
		LatestMessageID:      "m0",
		LastMessageTS:        1000,
	}})
	cursor.ObserveConversationSnapshot(bridge.GoogleConversationBoundary{
		Client:               oldClient,
		RemoteConversationID: convID,
		Unread:               false,
		LatestMessageID:      "m-old",
		LastMessageTS:        500,
	})
	cursor.ObserveLiveMessage(bridge.GoogleLiveMessageCandidate{
		Client: newClient, RemoteConversationID: convID, RemoteMessageID: "m1", TimestampMS: 1100,
	})

	// While MarkRead for m1 is in-flight, phone reports Unread: true (marking unread on phone).
	// FinishCursor must NOT resurrect the invalidated boundary.
	inFlightEntered := make(chan struct{})
	releaseSend := make(chan struct{})
	store, handler := newTestGoogleReadReceiptHandler(t, cursor, func(_ context.Context, _ any, _, _ string) error {
		close(inFlightEntered)
		<-releaseSend
		return nil
	})
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: convID, SourcePlatform: "sms", LastMessageTS: 1100, Participants: "[]",
	}); err != nil {
		t.Fatalf("UpsertConversation(): %v", err)
	}

	doneCh := make(chan int, 1)
	go func() {
		rec := postJSON(t, handler, "/api/read-receipts", map[string]any{
			"conversation_id": convID,
			"messages":        []map[string]any{{"message_id": "m1", "timestamp_ms": 1100}},
		})
		doneCh <- rec.Code
	}()

	<-inFlightEntered
	cursor.ObserveConversationSnapshot(bridge.GoogleConversationBoundary{
		Client:               newClient,
		RemoteConversationID: convID,
		Unread:               true,
		LatestMessageID:      "m0",
		LastMessageTS:        1000,
	})
	close(releaseSend)
	if code := <-doneCh; code != http.StatusOK {
		t.Fatalf("in-flight status = %d, want 200", code)
	}

	// Next live message m2 must NOT have a boundary because m0 was invalidated while m1 was in-flight.
	cursor.ObserveLiveMessage(bridge.GoogleLiveMessageCandidate{
		Client: newClient, RemoteConversationID: convID, RemoteMessageID: "m2", TimestampMS: 1200,
	})
	plan := cursor.PlanCursor(convID, []googleCursorClaim{{ClaimID: "m2", RemoteMsgID: "m2", TimestampMS: 1200}})
	if plan.ShouldSend {
		t.Fatalf("PlanCursor() after in-flight invalidation = %+v, want ShouldSend=false", plan)
	}
}
