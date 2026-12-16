package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/signallive"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
	"github.com/maxghenis/openmessage/internal/v2keys"
	"github.com/maxghenis/openmessage/internal/whatsapplive"
)

type testReceiptClient struct {
	name string
}

func newTestReadReceiptHandler(
	t *testing.T,
	tracker *ReadReceiptTracker,
	sendWA func(context.Context, any, string, []string, string, time.Time) error,
	sendSig func(context.Context, any, string, []signallive.ReadReceiptTarget) error,
) (*db.Store, http.Handler) {
	t.Helper()
	store, err := db.New(filepath.Join(t.TempDir(), "legacy.db"))
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	handler := APIHandlerWithOptions(store, nil, zerolog.Nop(), nil, APIOptions{
		ReadReceiptTracker:      tracker,
		SendWhatsAppReadReceipt: sendWA,
		SendSignalReadReceipt:   sendSig,
		IsConnected:             func() bool { return true },
	})
	return store, handler
}

func postJSON(t *testing.T, handler http.Handler, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("json.Marshal(): %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1"+path, bytes.NewReader(raw))
	req.Host = "127.0.0.1"
	req.Header.Set("Origin", "http://127.0.0.1")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func TestReadReceiptsSkipsGoogleAndNonTrackedMessages(t *testing.T) {
	tracker := NewReadReceiptTracker()
	waClient := &testReceiptClient{name: "wa-1"}
	var waCalls [][]string
	store, handler := newTestReadReceiptHandler(
		t,
		tracker,
		func(_ context.Context, client any, _ string, ids []string, _ string, _ time.Time) error {
			if client != waClient {
				t.Fatalf("client = %v, want %v", client, waClient)
			}
			waCalls = append(waCalls, append([]string(nil), ids...))
			return nil
		},
		nil,
	)

	const (
		googleConv = "google-conv-1"
		waConv     = "whatsapp:15551110001@s.whatsapp.net"
	)
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: googleConv, SourcePlatform: "sms", LastMessageTS: 1000, Participants: "[]",
	}); err != nil {
		t.Fatalf("UpsertConversation(google): %v", err)
	}
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: waConv, SourcePlatform: "whatsapp", LastMessageTS: 2000, Participants: "[]",
	}); err != nil {
		t.Fatalf("UpsertConversation(wa): %v", err)
	}

	// Google SMS is skipped in Stage 1.
	rec := postJSON(t, handler, "/api/read-receipts", map[string]any{
		"conversation_id": googleConv,
		"messages": []map[string]any{{
			"message_id": "g-1", "source_id": "g-src-1", "timestamp_ms": 1000,
		}},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if len(waCalls) != 0 {
		t.Fatalf("waCalls = %+v, want 0", waCalls)
	}

	// Only live-tracked wa-live-1 is sent; history/pre-restart wa-hist-1 is not.
	tracker.Add(bridge.ReadReceiptCandidate{
		Platform:             "whatsapp",
		RemoteConversationID: waConv,
		RemoteMessageID:      "wa-live-1",
		SenderID:             "+15551110001",
		TimestampMS:          2001,
		Client:               waClient,
	})

	// Missing source_id must not trigger a receipt.
	rec = postJSON(t, handler, "/api/read-receipts", map[string]any{
		"conversation_id": waConv,
		"messages": []map[string]any{
			{"message_id": "msg-live", "source_id": "", "timestamp_ms": 2001},
		},
	})
	if rec.Code != http.StatusOK || len(waCalls) != 0 {
		t.Fatalf("empty source_id unexpectedly dispatched: code=%d calls=%+v", rec.Code, waCalls)
	}

	// Mismatched timestamp must not take the entry.
	rec = postJSON(t, handler, "/api/read-receipts", map[string]any{
		"conversation_id": waConv,
		"messages": []map[string]any{
			{"message_id": "msg-live", "source_id": "wa-live-1", "timestamp_ms": 9999},
		},
	})
	if rec.Code != http.StatusOK || len(waCalls) != 0 {
		t.Fatalf("mismatched timestamp unexpectedly dispatched: code=%d calls=%+v", rec.Code, waCalls)
	}

	// Matching source_id + timestamp sends live message, ignores history message.
	rec = postJSON(t, handler, "/api/read-receipts", map[string]any{
		"conversation_id": waConv,
		"messages": []map[string]any{
			{"message_id": "msg-hist", "source_id": "wa-hist-1", "timestamp_ms": 1500},
			{"message_id": "msg-live", "source_id": "wa-live-1", "timestamp_ms": 2001},
		},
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
	if resp.Sent != 1 || len(waCalls) != 1 || len(waCalls[0]) != 1 || waCalls[0][0] != "wa-live-1" {
		t.Fatalf("resp=%+v waCalls=%+v, want sent=1 for wa-live-1", resp, waCalls)
	}
	if len(resp.DoneIDs) != 2 {
		t.Fatalf("done_ids = %v, want 2", resp.DoneIDs)
	}
}

func TestReadReceiptsTakePutBackAndConcurrentDeduplication(t *testing.T) {
	tracker := NewReadReceiptTracker()
	sigClient := &testReceiptClient{name: "sig-1"}
	const (
		sigConv = "signal:+15551110002"
		sender  = "+15551110002"
	)
	sigSourceID := v2keys.SignalIncomingSourceID(sigConv, sender, 3001)

	var (
		mu       sync.Mutex
		calls    int
		failMode = "not_dispatched"
		started  = make(chan struct{})
		release  = make(chan struct{})
	)
	store, handler := newTestReadReceiptHandler(
		t,
		tracker,
		nil,
		func(_ context.Context, client any, convID string, targets []signallive.ReadReceiptTarget) error {
			if client != sigClient {
				return signallive.ErrReadReceiptClientChanged
			}
			mu.Lock()
			calls++
			mode := failMode
			mu.Unlock()
			switch mode {
			case "not_dispatched":
				return whatsapplive.ErrSendNotDispatched
			case "block_then_ok":
				close(started)
				<-release
				return nil
			case "post_dispatch_err":
				return errors.New("network timeout after write")
			default:
				if convID != sigConv || len(targets) != 1 || targets[0].RemoteID != sigSourceID {
					t.Fatalf("unexpected Signal target: conv=%q targets=%+v", convID, targets)
				}
				return nil
			}
		},
	)
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: sigConv, SourcePlatform: "signal", LastMessageTS: 3001, Participants: "[]",
	}); err != nil {
		t.Fatalf("UpsertConversation(signal): %v", err)
	}
	tracker.Add(bridge.ReadReceiptCandidate{
		Platform:             "signal",
		RemoteConversationID: sigConv,
		RemoteMessageID:      sigSourceID,
		SenderID:             sender,
		TimestampMS:          3001,
		Client:               sigClient,
	})

	// 1. Pre-dispatch failure ("nothing went out") puts entry back on list & omits from done_ids.
	rec := postJSON(t, handler, "/api/read-receipts", map[string]any{
		"conversation_id": sigConv,
		"messages": []map[string]any{{
			"message_id": "sig-1", "source_id": sigSourceID, "timestamp_ms": 3001,
		}},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	var resp struct {
		Sent    int      `json:"sent"`
		DoneIDs []string `json:"done_ids"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if resp.Sent != 0 || len(resp.DoneIDs) != 0 {
		t.Fatalf("resp = %+v, want sent=0 and empty done_ids after pre-dispatch failure", resp)
	}

	// 2. Concurrent tabs requesting the same restored entry send only once.
	mu.Lock()
	failMode = "block_then_ok"
	calls = 0
	mu.Unlock()

	var wg sync.WaitGroup
	wg.Add(1)
	var recA *httptest.ResponseRecorder
	go func() {
		defer wg.Done()
		recA = postJSON(t, handler, "/api/read-receipts", map[string]any{
			"conversation_id": sigConv,
			"messages": []map[string]any{{
				"message_id": "sig-1", "source_id": sigSourceID, "timestamp_ms": 3001,
			}},
		})
	}()
	<-started
	recB := postJSON(t, handler, "/api/read-receipts", map[string]any{
		"conversation_id": sigConv,
		"messages": []map[string]any{{
			"message_id": "sig-1", "source_id": sigSourceID, "timestamp_ms": 3001,
		}},
	})
	close(release)
	wg.Wait()

	mu.Lock()
	gotCalls := calls
	mu.Unlock()
	if gotCalls != 1 {
		t.Fatalf("concurrent calls = %d, want 1", gotCalls)
	}
	if recA.Code != http.StatusOK || recB.Code != http.StatusOK {
		t.Fatalf("codes = (%d, %d)", recA.Code, recB.Code)
	}

	// 3. Post-dispatch error does NOT put the entry back on the list.
	sigSourceID2 := v2keys.SignalIncomingSourceID(sigConv, sender, 3002)
	tracker.Add(bridge.ReadReceiptCandidate{
		Platform:             "signal",
		RemoteConversationID: sigConv,
		RemoteMessageID:      sigSourceID2,
		SenderID:             sender,
		TimestampMS:          3002,
		Client:               sigClient,
	})
	mu.Lock()
	failMode = "post_dispatch_err"
	calls = 0
	mu.Unlock()
	rec = postJSON(t, handler, "/api/read-receipts", map[string]any{
		"conversation_id": sigConv,
		"messages": []map[string]any{{
			"message_id": "sig-2", "source_id": sigSourceID2, "timestamp_ms": 3002,
		}},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	// Retrying now must not dispatch again because it was not put back.
	mu.Lock()
	failMode = "ok"
	mu.Unlock()
	_ = postJSON(t, handler, "/api/read-receipts", map[string]any{
		"conversation_id": sigConv,
		"messages": []map[string]any{{
			"message_id": "sig-2", "source_id": sigSourceID2, "timestamp_ms": 3002,
		}},
	})
	mu.Lock()
	gotCalls = calls
	mu.Unlock()
	if gotCalls != 1 {
		t.Fatalf("post-dispatch error was retried: calls = %d, want 1", gotCalls)
	}
}

func TestReadReceiptsRejectsStaleClientAndDropsEntry(t *testing.T) {
	tracker := NewReadReceiptTracker()
	oldClient := &testReceiptClient{name: "wa-old"}
	newClient := &testReceiptClient{name: "wa-new"}
	var activeClient atomic.Pointer[testReceiptClient]
	activeClient.Store(oldClient)

	var dispatchedTo []string
	store, handler := newTestReadReceiptHandler(
		t,
		tracker,
		func(_ context.Context, client any, _ string, ids []string, _ string, _ time.Time) error {
			if client != activeClient.Load() {
				return whatsapplive.ErrReadReceiptClientChanged
			}
			dispatchedTo = append(dispatchedTo, fmt.Sprintf("%s:%v", client.(*testReceiptClient).name, ids))
			return nil
		},
		nil,
	)

	const waConv = "whatsapp:15551110003@s.whatsapp.net"
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: waConv, SourcePlatform: "whatsapp", LastMessageTS: 4000, Participants: "[]",
	}); err != nil {
		t.Fatalf("UpsertConversation: %v", err)
	}

	tracker.Add(bridge.ReadReceiptCandidate{
		Platform:             "whatsapp",
		RemoteConversationID: waConv,
		RemoteMessageID:      "old-msg",
		SenderID:             "+15551110003",
		TimestampMS:          4001,
		Client:               oldClient,
	})
	// Client changes before user views the thread; new message arrives on newClient.
	activeClient.Store(newClient)
	tracker.Add(bridge.ReadReceiptCandidate{
		Platform:             "whatsapp",
		RemoteConversationID: waConv,
		RemoteMessageID:      "new-msg",
		SenderID:             "+15551110003",
		TimestampMS:          4002,
		Client:               newClient,
	})

	rec := postJSON(t, handler, "/api/read-receipts", map[string]any{
		"conversation_id": waConv,
		"messages": []map[string]any{
			{"message_id": "m-old", "source_id": "old-msg", "timestamp_ms": 4001},
			{"message_id": "m-new", "source_id": "new-msg", "timestamp_ms": 4002},
		},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if len(dispatchedTo) != 1 || dispatchedTo[0] != "wa-new:[new-msg]" {
		t.Fatalf("dispatchedTo = %v, want [wa-new:[new-msg]]", dispatchedTo)
	}
	// Switching back to oldClient must not resurrect old-msg because it was dropped.
	activeClient.Store(oldClient)
	_ = postJSON(t, handler, "/api/read-receipts", map[string]any{
		"conversation_id": waConv,
		"messages": []map[string]any{
			{"message_id": "m-old", "source_id": "old-msg", "timestamp_ms": 4001},
		},
	})
	if len(dispatchedTo) != 1 {
		t.Fatalf("stale entry resurrected: dispatchedTo = %v", dispatchedTo)
	}
}

func TestReadReceiptsV2PrimaryPathAndBoundedTracker(t *testing.T) {
	v2Store, err := sqlite.Open(filepath.Join(t.TempDir(), "v2.sqlite3"))
	if err != nil {
		t.Fatalf("sqlite.Open(): %v", err)
	}
	defer v2Store.Close()

	nowMS := time.Now().UnixMilli()
	if err := v2Store.UpsertAccount(sqlite.Account{
		AccountID:   "wa-acct",
		BridgeKey:   "whatsmeow",
		DisplayName: "WhatsApp",
		Mode:        sqlite.AccountModeLive,
		Enabled:     true,
		ConfigJSON:  "{}",
		CreatedAtMS: nowMS,
		UpdatedAtMS: nowMS,
	}); err != nil {
		t.Fatalf("UpsertAccount: %v", err)
	}
	const remoteConv = "whatsapp:15551110004@s.whatsapp.net"
	const v2ConvID = "v2-conv-wa"
	if err := v2Store.UpsertConversation(sqlite.Conversation{
		ConversationID:       v2ConvID,
		AccountID:            "wa-acct",
		RemoteConversationID: remoteConv,
		Kind:                 sqlite.ConversationKindDirect,
		Title:                "Peer",
		NotificationMode:     sqlite.NotificationModeAll,
		MetadataJSON:         "{}",
		LastMessageAtMS:      5001,
		CreatedAtMS:          nowMS,
		UpdatedAtMS:          nowMS,
	}); err != nil {
		t.Fatalf("UpsertConversation: %v", err)
	}

	tracker := NewReadReceiptTracker()
	waClient := &testReceiptClient{name: "wa-v2"}
	tracker.Add(bridge.ReadReceiptCandidate{
		Platform:             "whatsapp",
		RemoteConversationID: remoteConv,
		RemoteMessageID:      "v2-msg-1",
		SenderID:             "+15551110004",
		TimestampMS:          5001,
		Client:               waClient,
	})

	var sentConv string
	var sentIDs []string
	handler := APIHandlerWithOptions(nil, nil, zerolog.Nop(), nil, APIOptions{
		V2Primary:          true,
		V2:                 &V2Options{V2Store: v2Store},
		ReadReceiptTracker: tracker,
		SendWhatsAppReadReceipt: func(_ context.Context, client any, convID string, ids []string, _ string, _ time.Time) error {
			if client != waClient {
				return whatsapplive.ErrReadReceiptClientChanged
			}
			sentConv = convID
			sentIDs = append(sentIDs, ids...)
			return nil
		},
		IsConnected: func() bool { return true },
	})

	rec := postJSON(t, handler, "/api/read-receipts", map[string]any{
		"conversation_id": v2ConvID,
		"messages": []map[string]any{
			{"message_id": "opaque-v2-id", "source_id": "v2-msg-1", "timestamp_ms": 5001},
		},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if sentConv != remoteConv || len(sentIDs) != 1 || sentIDs[0] != "v2-msg-1" {
		t.Fatalf("sent = (%q, %v), want (%q, [v2-msg-1])", sentConv, sentIDs, remoteConv)
	}

	// Verify tracker evicts oldest entries beyond maxPendingReadReceipts.
	bounded := NewReadReceiptTracker()
	for i := 0; i < maxPendingReadReceipts+5; i++ {
		bounded.Add(bridge.ReadReceiptCandidate{
			Platform:             "whatsapp",
			RemoteConversationID: remoteConv,
			RemoteMessageID:      fmt.Sprintf("m-%d", i),
			SenderID:             "+15551110004",
			TimestampMS:          int64(6000 + i),
			Client:               waClient,
		})
	}
	if _, found, _ := bounded.Take("whatsapp", remoteConv, "m-0", 6000); found {
		t.Fatal("oldest entry m-0 was not evicted at capacity")
	}
	if _, found, _ := bounded.Take("whatsapp", remoteConv, fmt.Sprintf("m-%d", maxPendingReadReceipts+4), int64(6000+maxPendingReadReceipts+4)); !found {
		t.Fatal("newest entry missing after eviction")
	}

	// Verify repeated Take + FinishSend(putBack=true) keeps one slot per key.
	requeued := NewReadReceiptTracker()
	requeued.Add(bridge.ReadReceiptCandidate{
		Platform:             "whatsapp",
		RemoteConversationID: remoteConv,
		RemoteMessageID:      "retry-msg",
		SenderID:             "+15551110004",
		TimestampMS:          7000,
		Client:               waClient,
	})
	for range 25 {
		entry, found, _ := requeued.Take("whatsapp", remoteConv, "retry-msg", 7000)
		if !found {
			t.Fatal("retry-msg missing on Take")
		}
		requeued.FinishSend(entry, true)
	}
	if gotOrder, gotIdx, gotEntries := requeued.order.Len(), len(requeued.orderIdx), len(requeued.entries); gotOrder != 1 || gotIdx != 1 || gotEntries != 1 {
		t.Fatalf("tracker sizes after repeated putBack = (order=%d, idx=%d, entries=%d), want (1, 1, 1)", gotOrder, gotIdx, gotEntries)
	}
}
