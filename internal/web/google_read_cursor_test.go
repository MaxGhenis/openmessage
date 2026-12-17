package web

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"testing"

	"github.com/rs/zerolog"
	"go.mau.fi/mautrix-gmessages/pkg/libgm"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/events"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"

	"github.com/maxghenis/openmessage/internal/app"
	"github.com/maxghenis/openmessage/internal/bridge"
	googleadapter "github.com/maxghenis/openmessage/internal/bridgeadapters/google"
	"github.com/maxghenis/openmessage/internal/client"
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
		GapSeq:               cursor.GapSeq(),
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

	staleGapSeq := cursor.GapSeq()
	cursor.ObserveRealtimeGap(gmClient, "phone_not_responding")

	// Catch-up snapshot captured before the realtime gap must NOT clear it.
	cursor.ObserveConversationSnapshot(bridge.GoogleConversationBoundary{
		Client:               gmClient,
		RemoteConversationID: convID,
		Unread:               false,
		LatestMessageID:      "m0",
		LastMessageTS:        1000,
		GapSeq:               staleGapSeq,
	})
	cursor.ObserveLiveMessage(bridge.GoogleLiveMessageCandidate{
		Client: gmClient, RemoteConversationID: convID, RemoteMessageID: "m1-dropped", TimestampMS: 1050,
	})
	if plan := cursor.PlanCursor(convID, []googleCursorClaim{{ClaimID: "m1-dropped", RemoteMsgID: "m1-dropped", TimestampMS: 1050}}); plan.ShouldSend {
		t.Fatalf("stale pre-gap snapshot should not clear gap: %+v", plan)
	}

	// Post-gap catch-up snapshot (matching current GapSeq) clears the gap when no newer incoming message arrived.
	cursor.ObserveConversationSnapshot(bridge.GoogleConversationBoundary{
		Client:               gmClient,
		RemoteConversationID: convID,
		Unread:               false,
		LatestMessageID:      "m1-dropped",
		LastMessageTS:        1050,
		GapSeq:               cursor.GapSeq(),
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

func TestGoogleReadCursorAdvancesAcrossSecondGenerationWithoutClientReady(t *testing.T) {
	cursor := NewGoogleReadCursorTracker()
	type receiptCall struct {
		client any
		convID string
		msgID  string
	}
	var calls []receiptCall
	store, err := db.New(filepath.Join(t.TempDir(), "legacy.db"))
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer func() { _ = store.Close() }()

	a := &app.App{
		Store:                    store,
		Logger:                   zerolog.Nop(),
		GoogleReadCursorObserver: cursor,
	}
	handler := APIHandlerWithOptions(store, nil, zerolog.Nop(), nil, APIOptions{
		GoogleReadCursorTracker: cursor,
		SendGoogleReadReceipt: func(_ context.Context, cli any, convID, msgID string) error {
			calls = append(calls, receiptCall{client: cli, convID: convID, msgID: msgID})
			return nil
		},
		IsConnected: func() bool { return true },
	})

	const convID = "gm-conv-gen2"
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: convID, SourcePlatform: "sms", LastMessageTS: 1000, Participants: "[]",
	}); err != nil {
		t.Fatalf("UpsertConversation(): %v", err)
	}

	incomingText := func(id string, ts int64, body string) *libgm.WrappedMessage {
		return &libgm.WrappedMessage{
			IsOld: false,
			Message: &gmproto.Message{
				MessageID:      id,
				ConversationID: convID,
				Timestamp:      ts * 1000,
				MessageStatus:  &gmproto.MessageStatus{Status: gmproto.MessageStatusType_INCOMING_COMPLETE},
				MessageInfo:    []*gmproto.MessageInfo{{Data: &gmproto.MessageInfo_MessageContent{MessageContent: &gmproto.MessageContent{Content: body}}}},
			},
		}
	}

	// Generation 1 starts without any events.ClientReady from libgm.
	cli1 := &client.Client{GM: &libgm.Client{}}
	gen1 := a.BeginGoogleGenerationWithHistory(cli1, nil)
	defer gen1.Release()

	// Live message arriving before the first snapshot records latestIncomingTS so an older snapshot is refused.
	gen1.Handler.Handle(incomingText("m-pre", 950, "before first snapshot"))
	gen1.Handler.Handle(&gmproto.Conversation{
		ConversationID:       convID,
		Unread:               false,
		LatestMessageID:      "m-stale",
		LastMessageTimestamp: 900 * 1000,
	})
	gen1.Handler.Handle(incomingText("m0-unconfirmed", 980, "after refused snapshot"))
	postJSON(t, handler, "/api/read-receipts", map[string]any{
		"conversation_id": convID,
		"messages":        []map[string]any{{"message_id": "m0-unconfirmed", "timestamp_ms": 980}},
	})
	if len(calls) != 0 {
		t.Fatalf("calls after refused pre-message snapshot = %+v, want 0", calls)
	}

	// Confirm boundary on generation 1, receive m1, and get a receipt out.
	gen1.Handler.Handle(&gmproto.Conversation{
		ConversationID:       convID,
		Unread:               false,
		LatestMessageID:      "m0",
		LastMessageTimestamp: 1000 * 1000,
	})
	gen1.Handler.Handle(incomingText("m1", 1100, "gen1 live"))
	rec := postJSON(t, handler, "/api/read-receipts", map[string]any{
		"conversation_id": convID,
		"messages":        []map[string]any{{"message_id": "m1", "timestamp_ms": 1100}},
	})
	if rec.Code != http.StatusOK || len(calls) != 1 || calls[0].client != cli1.GM || calls[0].msgID != "m1" {
		t.Fatalf("gen1 receipt: code=%d calls=%+v, want 1 call on cli1 for m1", rec.Code, calls)
	}

	// Start generation 2 (reconnect) without any ClientReady event, confirm boundary, and get a receipt out on cli2.
	cli2 := &client.Client{GM: &libgm.Client{}}
	gen2 := a.BeginGoogleGenerationWithHistory(cli2, nil)
	defer gen2.Release()

	// Stale snapshot from generation 1 must be ignored.
	gen2Before := len(calls)
	gen1.Handler.Handle(&gmproto.Conversation{
		ConversationID:       convID,
		Unread:               false,
		LatestMessageID:      "m1",
		LastMessageTimestamp: 1100 * 1000,
	})
	gen1.Handler.Handle(incomingText("m-old-gen", 1150, "stale gen1"))
	postJSON(t, handler, "/api/read-receipts", map[string]any{
		"conversation_id": convID,
		"messages":        []map[string]any{{"message_id": "m-old-gen", "timestamp_ms": 1150}},
	})
	if len(calls) != gen2Before {
		t.Fatalf("stale gen1 events produced receipt calls = %+v", calls)
	}

	// Confirm boundary on generation 2, receive m2, and verify receipt sends through cli2.GM.
	gen2.Handler.Handle(&gmproto.Conversation{
		ConversationID:       convID,
		Unread:               false,
		LatestMessageID:      "m1",
		LastMessageTimestamp: 1100 * 1000,
	})
	gen2.Handler.Handle(incomingText("m2", 1200, "gen2 live"))
	rec = postJSON(t, handler, "/api/read-receipts", map[string]any{
		"conversation_id": convID,
		"messages":        []map[string]any{{"message_id": "m2", "timestamp_ms": 1200}},
	})
	if rec.Code != http.StatusOK || len(calls) != 2 || calls[1].client != cli2.GM || calls[1].msgID != "m2" {
		t.Fatalf("gen2 receipt: code=%d calls=%+v, want 2nd call on cli2 for m2", rec.Code, calls)
	}

	// Incoming live message (PhoneResponding(true)) during a catch-up must not bump GapSeq,
	// while ListenRecovered (ObserveRealtimeGap) must bump it so stale catch-up snapshots keep the gap.
	preGapSeq := cursor.GapSeq()
	gen2.Handler.Handle(&events.ListenRecovered{})
	postGapSeq := cursor.GapSeq()
	if postGapSeq <= preGapSeq {
		t.Fatalf("GapSeq after ListenRecovered = %d, want > %d", postGapSeq, preGapSeq)
	}
	gen2.PhoneResponding(true)
	if got := cursor.GapSeq(); got != postGapSeq {
		t.Fatalf("GapSeq after PhoneResponding(true) = %d, want %d", got, postGapSeq)
	}
	// Pre-gap catch-up snapshot must not clear the gap.
	cursor.ObserveConversationSnapshot(bridge.GoogleConversationBoundary{
		Client:               cli2.GM,
		RemoteConversationID: convID,
		Unread:               false,
		LatestMessageID:      "m2",
		LastMessageTS:        1200,
		GapSeq:               preGapSeq,
	})
	if plan := cursor.PlanCursor(convID, nil); plan.ShouldSend {
		t.Fatalf("unexpected plan before post-gap snapshot: %+v", plan)
	}
	// Post-gap catch-up snapshot matching postGapSeq clears the gap.
	cursor.ObserveConversationSnapshot(bridge.GoogleConversationBoundary{
		Client:               cli2.GM,
		RemoteConversationID: convID,
		Unread:               false,
		LatestMessageID:      "m2",
		LastMessageTS:        1200,
		GapSeq:               postGapSeq,
	})
	gen2.Handler.Handle(incomingText("m3", 1300, "gen2 after gap cleared"))
	rec = postJSON(t, handler, "/api/read-receipts", map[string]any{
		"conversation_id": convID,
		"messages":        []map[string]any{{"message_id": "m3", "timestamp_ms": 1300}},
	})
	if rec.Code != http.StatusOK || len(calls) != 3 || calls[2].client != cli2.GM || calls[2].msgID != "m3" {
		t.Fatalf("gen2 post-gap receipt: code=%d calls=%+v, want 3rd call on cli2 for m3", rec.Code, calls)
	}
}
