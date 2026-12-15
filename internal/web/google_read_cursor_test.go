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

	// Re-confirm boundary after m1 (1100), receive m2 (1200), then test transient pre-dispatch failure keeps m2 retryable.
	cursor.ObserveConversationSnapshot(bridge.GoogleConversationBoundary{
		Client:               client1,
		RemoteConversationID: convID,
		Unread:               false,
		LatestMessageID:      "m1",
		LastMessageTS:        1100,
	})
	cursor.ObserveLiveMessage(bridge.GoogleLiveMessageCandidate{
		Client: client1, RemoteConversationID: convID, RemoteMessageID: "m2", TimestampMS: 1200,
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
		"messages":        []map[string]any{{"message_id": "m2", "timestamp_ms": 1200}},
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
		"messages":        []map[string]any{{"message_id": "m2", "timestamp_ms": 1200}},
	})
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	if resp.Sent != 1 || len(resp.DoneIDs) != 1 || resp.DoneIDs[0] != "m2" {
		t.Fatalf("retry resp = %+v, want sent=1 done_ids=[m2]", resp)
	}

	// Client change resets previous client's state.
	cursor.ObserveLiveMessage(bridge.GoogleLiveMessageCandidate{
		Client: client1, RemoteConversationID: convID, RemoteMessageID: "m3", TimestampMS: 1300,
	})
	cursor.ObserveClientReady(client2, nil)
	prevCalls := calls
	postJSON(t, handler, "/api/read-receipts", map[string]any{
		"conversation_id": convID,
		"messages":        []map[string]any{{"message_id": "m3", "timestamp_ms": 1300}},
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

func TestGoogleReadCursorConversationGapOldMessageBlocksLaterReceipts(t *testing.T) {
	cursor := NewGoogleReadCursorTracker()
	gmClient := &testReceiptClient{name: "gm-gap"}
	var markReadCalls []string
	store, handler := newTestGoogleReadReceiptHandler(t, cursor, func(_ context.Context, _ any, convID, msgID string) error {
		markReadCalls = append(markReadCalls, convID+":"+msgID)
		return nil
	})
	const convID = "gm-conv-gap"
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: convID, SourcePlatform: "sms", LastMessageTS: 1000, Participants: "[]",
	}); err != nil {
		t.Fatalf("UpsertConversation(): %v", err)
	}

	cursor.ObserveClientReady(gmClient, []bridge.GoogleConversationBoundary{{
		Client:               gmClient,
		RemoteConversationID: convID,
		Unread:               false,
		LatestMessageID:      "m0",
		LastMessageTS:        1000,
	}})

	// Replaying the boundary message or an older message does not break the chain.
	cursor.ObserveConversationGap(bridge.GoogleConversationGap{
		Client: gmClient, RemoteConversationID: convID, RemoteMessageID: "m0", TimestampMS: 1000, Reason: "old_message",
	})
	cursor.ObserveConversationGap(bridge.GoogleConversationGap{
		Client: gmClient, RemoteConversationID: convID, RemoteMessageID: "m-prev", TimestampMS: 900, Reason: "old_message",
	})

	// An unchained IsOld message after the boundary (m1 at 1100) opens a gap so m2 (1200) must not advance MarkRead.
	cursor.ObserveConversationGap(bridge.GoogleConversationGap{
		Client: gmClient, RemoteConversationID: convID, RemoteMessageID: "m1", TimestampMS: 1100, Reason: "old_message",
	})
	cursor.ObserveLiveMessage(bridge.GoogleLiveMessageCandidate{
		Client: gmClient, RemoteConversationID: convID, RemoteMessageID: "m2", TimestampMS: 1200,
	})
	rec := postJSON(t, handler, "/api/read-receipts", map[string]any{
		"conversation_id": convID,
		"messages":        []map[string]any{{"message_id": "m2", "timestamp_ms": 1200}},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if len(markReadCalls) != 0 {
		t.Fatalf("markReadCalls after unchained m1 = %v, want 0", markReadCalls)
	}
}

func TestGoogleReadCursorRefusesBackfillSnapshotOlderThanIncomingMessage(t *testing.T) {
	cursor := NewGoogleReadCursorTracker()
	gmClient := &testReceiptClient{name: "gm-backfill"}
	var markReadCalls []string
	store, handler := newTestGoogleReadReceiptHandler(t, cursor, func(_ context.Context, _ any, convID, msgID string) error {
		markReadCalls = append(markReadCalls, convID+":"+msgID)
		return nil
	})
	const convID = "gm-conv-backfill"
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: convID, SourcePlatform: "sms", LastMessageTS: 1000, Participants: "[]",
	}); err != nil {
		t.Fatalf("UpsertConversation(): %v", err)
	}

	cursor.ObserveClientReady(gmClient, nil)
	// m1 arrives live before any boundary exists for convID.
	cursor.ObserveLiveMessage(bridge.GoogleLiveMessageCandidate{
		Client: gmClient, RemoteConversationID: convID, RemoteMessageID: "m1", TimestampMS: 1100,
	})
	// A stale backfill snapshot from before m1 arrives (m0 at 1000, Unread: false) must be refused.
	cursor.ObserveConversationSnapshot(bridge.GoogleConversationBoundary{
		Client:               gmClient,
		RemoteConversationID: convID,
		Unread:               false,
		LatestMessageID:      "m0",
		LastMessageTS:        1000,
		FromBackfill:         true,
	})
	cursor.ObserveLiveMessage(bridge.GoogleLiveMessageCandidate{
		Client: gmClient, RemoteConversationID: convID, RemoteMessageID: "m2", TimestampMS: 1200,
	})
	postJSON(t, handler, "/api/read-receipts", map[string]any{
		"conversation_id": convID,
		"messages":        []map[string]any{{"message_id": "m2", "timestamp_ms": 1200}},
	})
	if len(markReadCalls) != 0 {
		t.Fatalf("markReadCalls after stale backfill snapshot = %v, want 0", markReadCalls)
	}
}

func TestGoogleReadCursorPendingMediaRefusesClaimUntilResolvedAndHoldsLaterReceipts(t *testing.T) {
	cursor := NewGoogleReadCursorTracker()
	gmClient := &testReceiptClient{name: "gm-media"}
	var markReadCalls []string
	store, handler := newTestGoogleReadReceiptHandler(t, cursor, func(_ context.Context, _ any, convID, msgID string) error {
		markReadCalls = append(markReadCalls, convID+":"+msgID)
		return nil
	})
	const convID = "gm-conv-media"
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: convID, SourcePlatform: "sms", LastMessageTS: 1000, Participants: "[]",
	}); err != nil {
		t.Fatalf("UpsertConversation(): %v", err)
	}

	cursor.ObserveClientReady(gmClient, []bridge.GoogleConversationBoundary{{
		Client:               gmClient,
		RemoteConversationID: convID,
		Unread:               false,
		LatestMessageID:      "m0",
		LastMessageTS:        1000,
	}})
	cursor.ObserveLiveMessage(bridge.GoogleLiveMessageCandidate{
		Client: gmClient, RemoteConversationID: convID, RemoteMessageID: "m1", TimestampMS: 1100, PendingMedia: true,
	})
	cursor.ObserveLiveMessage(bridge.GoogleLiveMessageCandidate{
		Client: gmClient, RemoteConversationID: convID, RemoteMessageID: "m2", TimestampMS: 1200, PendingMedia: false,
	})

	// Claiming m1 (undownloaded MMS) + m2 must refuse m1, leave m1 out of done_ids, and hold back m2.
	rec := postJSON(t, handler, "/api/read-receipts", map[string]any{
		"conversation_id": convID,
		"messages": []map[string]any{
			{"message_id": "m1", "timestamp_ms": 1100},
			{"message_id": "m2", "timestamp_ms": 1200},
		},
	})
	var resp struct {
		Sent    int      `json:"sent"`
		DoneIDs []string `json:"done_ids"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("json.Unmarshal(): %v", err)
	}
	if resp.Sent != 0 || len(resp.DoneIDs) != 0 || len(markReadCalls) != 0 {
		t.Fatalf("while pending media: resp=%+v calls=%v, want sent=0 done_ids=[] calls=[]", resp, markReadCalls)
	}

	// Claiming m2 alone is also held back while m1 stays unseen.
	rec = postJSON(t, handler, "/api/read-receipts", map[string]any{
		"conversation_id": convID,
		"messages":        []map[string]any{{"message_id": "m2", "timestamp_ms": 1200}},
	})
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	if resp.Sent != 0 || len(markReadCalls) != 0 {
		t.Fatalf("m2 alone while m1 pending media: resp=%+v calls=%v, want 0", resp, markReadCalls)
	}

	// Once m1 downloads, claiming m1 advances the cursor through m1 and m2.
	cursor.ObservePendingMediaResolved(gmClient, convID, "m1")
	rec = postJSON(t, handler, "/api/read-receipts", map[string]any{
		"conversation_id": convID,
		"messages":        []map[string]any{{"message_id": "m1", "timestamp_ms": 1100}},
	})
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	if resp.Sent != 2 || len(resp.DoneIDs) != 2 || len(markReadCalls) != 1 || markReadCalls[0] != convID+":m2" {
		t.Fatalf("after pending media resolved: resp=%+v calls=%v, want sent=2 done=2 calls=[%s:m2]", resp, markReadCalls, convID)
	}
}

func TestGoogleReadCursorLiveSnapshotClearsGapAndRejectsWrongClaimTimestamp(t *testing.T) {
	cursor := NewGoogleReadCursorTracker()
	gmClient := &testReceiptClient{name: "gm-recover"}
	var markReadCalls []string
	store, handler := newTestGoogleReadReceiptHandler(t, cursor, func(_ context.Context, _ any, convID, msgID string) error {
		markReadCalls = append(markReadCalls, convID+":"+msgID)
		return nil
	})
	const convID = "gm-conv-recover"
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: convID, SourcePlatform: "sms", LastMessageTS: 1000, Participants: "[]",
	}); err != nil {
		t.Fatalf("UpsertConversation(): %v", err)
	}

	cursor.ObserveClientReady(gmClient, []bridge.GoogleConversationBoundary{{
		Client:               gmClient,
		RemoteConversationID: convID,
		Unread:               false,
		LatestMessageID:      "m0",
		LastMessageTS:        1000,
	}})

	cursor.ObserveRealtimeGap(gmClient, "phone_not_responding")

	// Backfill snapshot confirming same boundary must NOT clear realtime gap.
	cursor.ObserveConversationSnapshot(bridge.GoogleConversationBoundary{
		Client:               gmClient,
		RemoteConversationID: convID,
		Unread:               false,
		LatestMessageID:      "m0",
		LastMessageTS:        1000,
		FromBackfill:         true,
	})
	cursor.ObserveLiveMessage(bridge.GoogleLiveMessageCandidate{
		Client: gmClient, RemoteConversationID: convID, RemoteMessageID: "m1-dropped", TimestampMS: 1050,
	})
	if plan := cursor.PlanCursor(convID, []googleCursorClaim{{ClaimID: "m1-dropped", RemoteMsgID: "m1-dropped", TimestampMS: 1050}}); plan.ShouldSend {
		t.Fatalf("backfill snapshot should not clear gap: %+v", plan)
	}

	// Fresh live snapshot confirming the same boundary clears the gap when no newer incoming message arrived.
	cursor.ObserveConversationSnapshot(bridge.GoogleConversationBoundary{
		Client:               gmClient,
		RemoteConversationID: convID,
		Unread:               false,
		LatestMessageID:      "m0",
		LastMessageTS:        1000,
	})
	// Note: m1-dropped updated latestIncomingTS=1050, so m0@1000 cannot clear above; simulate fresh gap at 1050 or m0@1000 first:
	// Re-confirm boundary at m1-dropped (1050) then test live snapshot confirming same boundary clears gap.
	cursor.ObserveConversationSnapshot(bridge.GoogleConversationBoundary{
		Client:               gmClient,
		RemoteConversationID: convID,
		Unread:               false,
		LatestMessageID:      "m1-dropped",
		LastMessageTS:        1050,
	})
	cursor.ObserveRealtimeGap(gmClient, "listen_recovered")
	cursor.ObserveConversationSnapshot(bridge.GoogleConversationBoundary{
		Client:               gmClient,
		RemoteConversationID: convID,
		Unread:               false,
		LatestMessageID:      "m1-dropped",
		LastMessageTS:        1050,
	})

	cursor.ObserveLiveMessage(bridge.GoogleLiveMessageCandidate{
		Client: gmClient, RemoteConversationID: convID, RemoteMessageID: "m2", TimestampMS: 1100,
	})

	// Claiming m2 with the wrong timestamp must NOT advance MarkRead or mark m2 done.
	rec := postJSON(t, handler, "/api/read-receipts", map[string]any{
		"conversation_id": convID,
		"messages":        []map[string]any{{"message_id": "m2", "timestamp_ms": 1101}},
	})
	var resp struct {
		Sent    int      `json:"sent"`
		DoneIDs []string `json:"done_ids"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	if resp.Sent != 0 || len(resp.DoneIDs) != 0 || len(markReadCalls) != 0 {
		t.Fatalf("wrong timestamp claim: resp=%+v calls=%v, want 0", resp, markReadCalls)
	}

	// Claiming m2 with the exact timestamp now succeeds.
	rec = postJSON(t, handler, "/api/read-receipts", map[string]any{
		"conversation_id": convID,
		"messages":        []map[string]any{{"message_id": "m2", "timestamp_ms": 1100}},
	})
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	if resp.Sent != 1 || len(resp.DoneIDs) != 1 || len(markReadCalls) != 1 || markReadCalls[0] != convID+":m2" {
		t.Fatalf("after gap cleared + exact timestamp: resp=%+v calls=%v, want sent=1 calls=[%s:m2]", resp, markReadCalls, convID)
	}
}
