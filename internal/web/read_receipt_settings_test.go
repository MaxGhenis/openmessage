package web

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/whatsapplive"
)

type testGooglePhone struct {
	list   []bridge.GoogleReadMessage
	lists  int
	marks  []string
	onList func()
}

func (p *testGooglePhone) ListReadMessagesWithClient(ctx context.Context, _ any, _ string) ([]bridge.GoogleReadMessage, error) {
	p.lists++
	if p.onList != nil {
		p.onList()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return p.list, nil
}

func (p *testGooglePhone) MarkReadWithClient(ctx context.Context, _ any, _ string, target string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	p.marks = append(p.marks, target)
	return nil
}

func boolPtr(v bool) *bool { return &v }

func TestReadReceiptSettingsStorePersistenceAndPermissions(t *testing.T) {
	dataDir := t.TempDir()
	store, err := OpenReadReceiptSettingsStore(dataDir)
	if err != nil {
		t.Fatalf("OpenReadReceiptSettingsStore(): %v", err)
	}

	if store.GlobalEnabled() {
		t.Fatal("expected default GlobalEnabled() == false")
	}
	snap := store.Snapshot()
	if snap.GlobalDefault || snap.Revision != 1 {
		t.Fatalf("initial snapshot = %+v, want {GlobalDefault:false Revision:1}", snap)
	}

	// Optimistic concurrency mismatch returns ErrGlobalDefaultMismatch without mutating.
	if _, err := store.SetGlobalDefault(true, boolPtr(true)); !errors.Is(err, ErrGlobalDefaultMismatch) {
		t.Fatalf("expected mismatch error = %v, want ErrGlobalDefaultMismatch", err)
	}
	if store.GlobalEnabled() || store.Snapshot().Revision != 1 {
		t.Fatalf("mismatch mutated store: %+v", store.Snapshot())
	}

	snap, err = store.SetGlobalDefault(true, boolPtr(false))
	if err != nil {
		t.Fatalf("SetGlobalDefault(true): %v", err)
	}
	if !snap.GlobalDefault || snap.Revision != 2 || !store.GlobalEnabled() {
		t.Fatalf("after enable: snap=%+v enabled=%v", snap, store.GlobalEnabled())
	}

	info, err := os.Stat(filepath.Join(dataDir, readReceiptSettingsFilename))
	if err != nil {
		t.Fatalf("stat db: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("db permissions = %o, want 0600", perm)
	}

	if err := store.Close(); err != nil {
		t.Fatalf("Close(): %v", err)
	}

	reopened, err := OpenReadReceiptSettingsStore(dataDir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = reopened.Close() }()
	if !reopened.GlobalEnabled() || !reopened.Snapshot().GlobalDefault {
		t.Fatalf("reopened store lost persisted true state: %+v", reopened.Snapshot())
	}
}

func TestReadReceiptSettingsStoreEphemeralAndFailClosedOptOut(t *testing.T) {
	// Empty dataDir uses in-memory SQLite without writing files in cwd.
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	store, err := OpenReadReceiptSettingsStore("")
	if err != nil {
		t.Fatalf("OpenReadReceiptSettingsStore(\"\"): %v", err)
	}
	defer func() { _ = store.Close() }()
	if _, err := os.Stat(filepath.Join(wd, readReceiptSettingsFilename)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ephemeral store wrote file in cwd: err=%v", err)
	}

	if _, err := store.SetGlobalDefault(true, nil); err != nil {
		t.Fatalf("enable: %v", err)
	}
	sendCtx, stopSend := store.ContextForSend(context.Background())
	defer stopSend()
	if sendCtx.Err() != nil {
		t.Fatalf("sendCtx canceled while enabled: %v", sendCtx.Err())
	}

	// Simulate SQLite persistence failure during opt-out by dropping the table.
	if _, err := store.db.Exec(`DROP TABLE read_receipt_global`); err != nil {
		t.Fatalf("drop table: %v", err)
	}
	revBefore := store.Snapshot().Revision
	snap, err := store.SetGlobalDefault(false, boolPtr(true))
	if err == nil {
		t.Fatal("expected SQLite persistence error on dropped table")
	}
	if store.GlobalEnabled() || snap.GlobalDefault || !snap.TemporaryPause || snap.Revision <= revBefore {
		t.Fatalf("opt-out did not fail closed: snap=%+v enabled=%v revBefore=%d", snap, store.GlobalEnabled(), revBefore)
	}
	if sendCtx.Err() == nil {
		t.Fatal("expected active sendCtx to be canceled on fail-closed opt-out")
	}

	// ContextForSend while paused returns an already-canceled context.
	blockedCtx, stopBlocked := store.ContextForSend(context.Background())
	defer stopBlocked()
	if blockedCtx.Err() == nil {
		t.Fatal("expected ContextForSend while paused to return canceled context")
	}

	// Re-creating the table and writing succeeds, clearing pausedUntilPersist.
	if _, err := store.db.Exec(`CREATE TABLE read_receipt_global (id INTEGER PRIMARY KEY CHECK (id = 1), enabled INTEGER NOT NULL DEFAULT 0, updated_at INTEGER NOT NULL)`); err != nil {
		t.Fatalf("recreate table: %v", err)
	}
	snap, err = store.SetGlobalDefault(true, boolPtr(false))
	if err != nil {
		t.Fatalf("recover write: %v", err)
	}
	if !snap.GlobalDefault || snap.TemporaryPause || !store.GlobalEnabled() {
		t.Fatalf("expected recovery after successful write: snap=%+v enabled=%v", snap, store.GlobalEnabled())
	}
}

func TestReadReceiptSettingsStoreCancelsBeforeSQLiteLockRelease(t *testing.T) {
	dataDir := t.TempDir()
	store, err := OpenReadReceiptSettingsStore(dataDir)
	if err != nil {
		t.Fatalf("OpenReadReceiptSettingsStore(): %v", err)
	}
	defer func() { _ = store.Close() }()

	if _, err := store.SetGlobalDefault(true, nil); err != nil {
		t.Fatalf("enable: %v", err)
	}
	sendCtx, stopSend := store.ContextForSend(context.Background())
	defer stopSend()

	// Hold an external SQLite writer lock so store persistence blocks on busy_timeout.
	dbPath := filepath.Join(dataDir, readReceiptSettingsFilename)
	locker, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open locker db: %v", err)
	}
	defer func() { _ = locker.Close() }()
	tx, err := locker.Begin()
	if err != nil {
		t.Fatalf("begin locker tx: %v", err)
	}
	if _, err := tx.Exec(`INSERT OR REPLACE INTO read_receipt_global (id, enabled, updated_at) VALUES (1, 1, 0)`); err != nil {
		_ = tx.Rollback()
		t.Fatalf("acquire writer lock: %v", err)
	}

	initialSnap := store.Snapshot()
	type result struct {
		snap ReadReceiptSettingsSnapshot
		err  error
	}
	done := make(chan result, 1)
	go func() {
		snap, err := store.SetGlobalDefaultWithOptions(false, ReadReceiptMutationOptions{
			ExpectedGlobalDefault: boolPtr(true),
			MutationID:            "mut-pause-lock",
		})
		done <- result{snap: snap, err: err}
	}()

	select {
	case <-sendCtx.Done():
	case <-time.After(500 * time.Millisecond):
		_ = tx.Rollback()
		t.Fatal("active send context was not canceled before SQLite writer lock release")
	}

	if store.GlobalEnabled() {
		_ = tx.Rollback()
		t.Fatal("expected GlobalEnabled() == false while persistence waits on writer lock")
	}
	if blockedCtx, cancelBlocked := store.ContextForSend(context.Background()); blockedCtx.Err() == nil {
		cancelBlocked()
		_ = tx.Rollback()
		t.Fatal("expected new ContextForSend() to be canceled while pause is latched")
	} else {
		cancelBlocked()
	}
	snapWhileLocked := store.Snapshot()
	if !snapWhileLocked.GlobalDefault || snapWhileLocked.TemporaryPause || snapWhileLocked.Revision != initialSnap.Revision || snapWhileLocked.LastMutationID != initialSnap.LastMutationID {
		_ = tx.Rollback()
		t.Fatalf("expected published snapshot to stay at committed pre-write state while waiting on lock, got %+v (initial %+v)", snapWhileLocked, initialSnap)
	}

	if err := tx.Rollback(); err != nil {
		t.Fatalf("rollback locker tx: %v", err)
	}
	res := <-done
	if res.err != nil {
		t.Fatalf("SetGlobalDefault(false) after lock release: %v", res.err)
	}
	if res.snap.GlobalDefault || res.snap.TemporaryPause || res.snap.Revision != initialSnap.Revision+1 || res.snap.LastMutationID != "mut-pause-lock" {
		t.Fatalf("unexpected snapshot after lock release: %+v", res.snap)
	}
	if afterSnap := store.Snapshot(); afterSnap != res.snap {
		t.Fatalf("expected store.Snapshot() == %+v after commit, got %+v", res.snap, afterSnap)
	}
}

func TestSettingsAPIStatusSSEAndDispatchGate(t *testing.T) {
	store, err := db.New(filepath.Join(t.TempDir(), "legacy.db"))
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer func() { _ = store.Close() }()

	settings, err := OpenReadReceiptSettingsStore(t.TempDir())
	if err != nil {
		t.Fatalf("OpenReadReceiptSettingsStore(): %v", err)
	}
	defer func() { _ = settings.Close() }()

	events := NewEventBroker()
	tracker := NewReadReceiptTracker()
	googleReceipts := NewGoogleReadReceipts()
	waClient := &testReceiptClient{name: "wa"}
	const waConv = "whatsapp:15551119999@s.whatsapp.net"
	const smsConv = "sms-conv-1"
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: waConv, SourcePlatform: "whatsapp", LastMessageTS: 1000, Participants: "[]",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: smsConv, SourcePlatform: "sms", LastMessageTS: 1000, Participants: "[]",
	}); err != nil {
		t.Fatal(err)
	}

	var waSent int
	inDispatch := make(chan struct{})
	releaseDispatch := make(chan struct{})
	blockNext := false
	gPhone := &testGooglePhone{list: googleMessages("0", "1", "2", "3")}
	googleReceipts.Observe(gPhone, &gmproto.Conversation{
		ConversationID: smsConv, LatestMessageID: "1", LastMessageTimestamp: 2000,
	})

	handler := APIHandlerWithOptions(store, nil, zerolog.Nop(), nil, APIOptions{
		Events:              events,
		ReadReceiptSettings: settings,
		ReadReceiptTracker:  tracker,
		GoogleReadReceipts:  googleReceipts,
		GooglePhone:         gPhone,
		IsConnected:         func() bool { return true },
		SendWhatsAppReadReceipt: func(ctx context.Context, _ any, _ string, _ []string, _ string, _ time.Time) error {
			if blockNext {
				close(inDispatch)
				<-releaseDispatch
				if ctx.Err() != nil {
					return whatsapplive.ErrSendNotDispatched
				}
			}
			waSent++
			return nil
		},
	})
	srv := httptest.NewServer(handler)
	defer srv.Close()

	// Subscribe to SSE before mutating settings.
	sseResp, err := http.Get(srv.URL + "/api/events")
	if err != nil {
		t.Fatal(err)
	}
	defer sseResp.Body.Close()
	reader := bufio.NewReader(sseResp.Body)
	_ = readSSEEvent(t, reader) // initial status

	// /api/status and GET /api/settings report default false.
	resp, err := http.Get(srv.URL + "/api/status")
	if err != nil {
		t.Fatal(err)
	}
	var statusBody struct {
		ReadReceipts ReadReceiptSettingsSnapshot `json:"read_receipts"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&statusBody)
	_ = resp.Body.Close()
	if statusBody.ReadReceipts.GlobalDefault || statusBody.ReadReceipts.Revision != 1 {
		t.Fatalf("/api/status read_receipts = %+v, want {false, 1}", statusBody.ReadReceipts)
	}

	// Disabled by default: /api/read-receipts returns disabled=true and does not consume tracker entry.
	tracker.Add(bridge.ReadReceiptCandidate{
		Platform: "whatsapp", RemoteConversationID: waConv, RemoteMessageID: "m1",
		SenderID: "+15551119999", TimestampMS: 1001, Client: waClient,
	})
	rec := postJSON(t, handler, "/api/read-receipts", map[string]any{
		"conversation_id": waConv,
		"messages":        []map[string]any{{"message_id": "id1", "source_id": "m1", "timestamp_ms": 1001}},
	})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"disabled":true`) || waSent != 0 {
		t.Fatalf("disabled read receipts = code %d body %s waSent=%d", rec.Code, rec.Body.String(), waSent)
	}

	// Google is also gated when disabled.
	rec = postJSON(t, handler, "/api/read-receipts", map[string]any{
		"conversation_id": smsConv,
		"messages":        []map[string]any{{"message_id": "v2-2", "source_id": "2", "timestamp_ms": 3}},
	})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"disabled":true`) || len(gPhone.marks) != 0 {
		t.Fatalf("disabled Google read receipts = code %d body %s marks=%v", rec.Code, rec.Body.String(), gPhone.marks)
	}

	// POST /api/settings with mismatched expected_global_default -> 409 Conflict.
	rec = postJSON(t, handler, "/api/settings", map[string]any{
		"read_receipts": map[string]any{"global_default": true, "expected_global_default": true},
	})
	if rec.Code != http.StatusConflict {
		t.Fatalf("conflict code = %d, want 409", rec.Code)
	}

	// POST /api/settings -> 200 OK and emits SSE settings event.
	rec = postJSON(t, handler, "/api/settings", map[string]any{
		"read_receipts": map[string]any{"global_default": true, "expected_global_default": false},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("enable code = %d body = %s", rec.Code, rec.Body.String())
	}
	sseEvt := readSSEEvent(t, reader)
	if sseEvt.Event != EventTypeSettings {
		t.Fatalf("SSE event = %q, want %q", sseEvt.Event, EventTypeSettings)
	}
	var evt StreamEvent
	if err := json.Unmarshal([]byte(sseEvt.Data), &evt); err != nil {
		t.Fatal(err)
	}
	if evt.ReadReceipts == nil || !evt.ReadReceipts.GlobalDefault || evt.ReadReceipts.Revision != 2 {
		t.Fatalf("SSE settings payload = %+v", evt.ReadReceipts)
	}

	// Mid-flight revocation cancels dispatchCtx and restores unsent tracker entry.
	blockNext = true
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		raw, _ := json.Marshal(map[string]any{
			"conversation_id": waConv,
			"messages":        []map[string]any{{"message_id": "id1", "source_id": "m1", "timestamp_ms": 1001}},
		})
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/api/read-receipts", bytes.NewReader(raw))
		req.Host = "127.0.0.1"
		req.Header.Set("Origin", "http://127.0.0.1")
		req.Header.Set("Content-Type", "application/json")
		r := httptest.NewRecorder()
		handler.ServeHTTP(r, req)
		done <- r
	}()
	<-inDispatch
	rec = postJSON(t, handler, "/api/settings", map[string]any{
		"read_receipts": map[string]any{"global_default": false, "expected_global_default": true},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("disable code = %d body = %s", rec.Code, rec.Body.String())
	}
	close(releaseDispatch)
	inflightRec := <-done
	if inflightRec.Code != http.StatusOK || waSent != 0 || strings.Contains(inflightRec.Body.String(), `"id1"`) {
		t.Fatalf("aborted dispatch = code %d body %s waSent=%d", inflightRec.Code, inflightRec.Body.String(), waSent)
	}

	// Re-enable and verify restored entry m1 now dispatches.
	blockNext = false
	rec = postJSON(t, handler, "/api/settings", map[string]any{
		"read_receipts": map[string]any{"global_default": true, "expected_global_default": false},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("re-enable code = %d", rec.Code)
	}
	rec = postJSON(t, handler, "/api/read-receipts", map[string]any{
		"conversation_id": waConv,
		"messages":        []map[string]any{{"message_id": "id1", "source_id": "m1", "timestamp_ms": 1001}},
	})
	if rec.Code != http.StatusOK || waSent != 1 {
		t.Fatalf("restored dispatch = code %d body %s waSent=%d", rec.Code, rec.Body.String(), waSent)
	}

	// Google MarkRead succeeds when enabled, and revoking mid-ListReadMessages aborts before MarkRead.
	gPhone.onList = func() {
		_, _ = settings.SetGlobalDefault(false, nil)
	}
	rec = postJSON(t, handler, "/api/read-receipts", map[string]any{
		"conversation_id": smsConv,
		"messages":        []map[string]any{{"message_id": "v2-2", "source_id": "2", "timestamp_ms": 3}},
	})
	if gPhone.lists != 1 || len(gPhone.marks) != 0 {
		t.Fatalf("Google MarkRead ran after mid-flight opt-out: lists=%d marks=%v", gPhone.lists, gPhone.marks)
	}
	gPhone.onList = nil
	_, _ = settings.SetGlobalDefault(true, nil)
	rec = postJSON(t, handler, "/api/read-receipts", map[string]any{
		"conversation_id": smsConv,
		"messages":        []map[string]any{{"message_id": "v2-2", "source_id": "2", "timestamp_ms": 3}},
	})
	if rec.Code != http.StatusOK || len(gPhone.marks) != 1 || gPhone.marks[0] != "2" {
		t.Fatalf("enabled Google dispatch = code %d body %s marks=%v", rec.Code, rec.Body.String(), gPhone.marks)
	}
}

func TestReadReceiptSettingsStoreDistinctTrailingWhitespaceDirs(t *testing.T) {
	base := t.TempDir()
	dirA := filepath.Join(base, "account")
	dirB := filepath.Join(base, "account ")

	storeA, err := OpenReadReceiptSettingsStore(dirA)
	if err != nil {
		t.Fatalf("OpenReadReceiptSettingsStore(dirA): %v", err)
	}
	defer func() { _ = storeA.Close() }()

	storeB, err := OpenReadReceiptSettingsStore(dirB)
	if err != nil {
		t.Fatalf("OpenReadReceiptSettingsStore(dirB): %v", err)
	}
	defer func() { _ = storeB.Close() }()

	if snapA, snapB := storeA.Snapshot(), storeB.Snapshot(); snapA.InstanceID == "" || snapB.InstanceID == "" || snapA.InstanceID == snapB.InstanceID {
		t.Fatalf("expected distinct non-empty instance IDs: A=%+v B=%+v", snapA, snapB)
	}

	if _, err := storeA.SetGlobalDefault(true, nil); err != nil {
		t.Fatalf("storeA.SetGlobalDefault(true): %v", err)
	}
	if storeB.GlobalEnabled() {
		t.Fatal("distinct trailing-whitespace data dir shared read-receipt consent")
	}

	reopenedB, err := OpenReadReceiptSettingsStore(dirB)
	if err != nil {
		t.Fatalf("reopen dirB: %v", err)
	}
	defer func() { _ = reopenedB.Close() }()
	if reopenedB.GlobalEnabled() {
		t.Fatal("reopened trailing-whitespace data dir observed storeA consent")
	}
}

func TestEventBrokerSettingsKeepsHighestRevision(t *testing.T) {
	// Test coalescing and overflow collapse deterministically on an unstarted subscriber.
	sub := &eventSubscriber{
		out:     make(chan StreamEvent, subscriberChannelBuffer),
		notify:  make(chan struct{}, 1),
		done:    make(chan struct{}),
		pending: make(map[string]StreamEvent),
	}

	sub.enqueue(StreamEvent{
		Type: EventTypeSettings,
		ReadReceipts: &ReadReceiptSettingsSnapshot{
			GlobalDefault: true,
			Revision:      3,
			InstanceID:    "inst-1",
		},
	})
	sub.enqueue(StreamEvent{
		Type: EventTypeSettings,
		ReadReceipts: &ReadReceiptSettingsSnapshot{
			GlobalDefault: false,
			Revision:      2,
			InstanceID:    "inst-1",
		},
	})

	evt, ok := sub.next()
	if !ok || evt.Type != EventTypeSettings || evt.ReadReceipts == nil || evt.ReadReceipts.Revision != 3 || !evt.ReadReceipts.GlobalDefault {
		t.Fatalf("pending settings overwritten by older rev: ok=%v snap=%+v", ok, evt.ReadReceipts)
	}

	// Even after revision 3 was drained, publishing a stale revision 2 must be dropped.
	sub.enqueue(StreamEvent{
		Type: EventTypeSettings,
		ReadReceipts: &ReadReceiptSettingsSnapshot{
			GlobalDefault: false,
			Revision:      2,
			InstanceID:    "inst-1",
		},
	})
	if staleEvt, ok := sub.next(); ok {
		t.Fatalf("expected stale rev 2 to be dropped after rev 3 was drained, got %+v", staleEvt)
	}

	// Overflow collapse must also preserve the higher-revision settings event.
	sub.enqueue(StreamEvent{
		Type: EventTypeSettings,
		ReadReceipts: &ReadReceiptSettingsSnapshot{
			GlobalDefault: true,
			Revision:      5,
			InstanceID:    "inst-1",
		},
	})
	sub.mu.Lock()
	sub.collapseLocked(StreamEvent{
		Type: EventTypeSettings,
		ReadReceipts: &ReadReceiptSettingsSnapshot{
			GlobalDefault: false,
			Revision:      4,
			InstanceID:    "inst-1",
		},
	})
	collapsed := sub.pending[EventTypeSettings]
	sub.mu.Unlock()
	if collapsed.ReadReceipts == nil || collapsed.ReadReceipts.Revision != 5 || !collapsed.ReadReceipts.GlobalDefault {
		t.Fatalf("collapseLocked overwrote rev 5 with rev 4: %+v", collapsed.ReadReceipts)
	}

	// Also verify end-to-end through EventBroker.PublishSettings.
	broker := NewEventBroker()
	subID, ch := broker.Subscribe()
	defer broker.Unsubscribe(subID)

	broker.PublishSettings(ReadReceiptSettingsSnapshot{GlobalDefault: true, Revision: 3, InstanceID: "inst-1"})
	first := <-ch
	if first.Type != EventTypeSettings || first.ReadReceipts == nil || first.ReadReceipts.Revision != 3 {
		t.Fatalf("unexpected first broker event: %+v", first)
	}
	broker.PublishSettings(ReadReceiptSettingsSnapshot{GlobalDefault: false, Revision: 2, InstanceID: "inst-1"})
	broker.PublishConversations()
	second := <-ch
	if second.Type != EventTypeConversations {
		t.Fatalf("expected conversations after dropped stale rev 2, got %+v", second)
	}
}

func TestReadReceiptSettingsStoreExpectedRevisionInstanceAndMutationID(t *testing.T) {
	store, err := OpenReadReceiptSettingsStore(t.TempDir())
	if err != nil {
		t.Fatalf("OpenReadReceiptSettingsStore: %v", err)
	}
	defer func() { _ = store.Close() }()

	initSnap := store.Snapshot()
	rev1 := initSnap.Revision
	// Intervening Enable (rev 2) -> Pause (rev 3) returns global_default to false.
	if _, err := store.SetGlobalDefaultWithOptions(true, ReadReceiptMutationOptions{
		ExpectedGlobalDefault: boolPtr(false),
		ExpectedRevision:      &rev1,
		ExpectedInstanceID:    initSnap.InstanceID,
		MutationID:            "tabB-1",
	}); err != nil {
		t.Fatalf("tabB enable: %v", err)
	}
	rev2 := rev1 + 1
	snap3, err := store.SetGlobalDefaultWithOptions(false, ReadReceiptMutationOptions{
		ExpectedGlobalDefault: boolPtr(true),
		ExpectedRevision:      &rev2,
		ExpectedInstanceID:    initSnap.InstanceID,
		MutationID:            "tabB-2",
	})
	if err != nil {
		t.Fatalf("tabB pause: %v", err)
	}
	if snap3.LastMutationID != "tabB-2" {
		t.Fatalf("LastMutationID = %q, want tabB-2", snap3.LastMutationID)
	}

	// Delayed Tab A Enable from rev1 must be rejected even though global_default is false again.
	if _, err := store.SetGlobalDefaultWithOptions(true, ReadReceiptMutationOptions{
		ExpectedGlobalDefault: boolPtr(false),
		ExpectedRevision:      &rev1,
		ExpectedInstanceID:    initSnap.InstanceID,
		MutationID:            "tabA-stale",
	}); !errors.Is(err, ErrGlobalDefaultMismatch) {
		t.Fatalf("expected ErrGlobalDefaultMismatch for stale revision, got %v", err)
	}
	if store.GlobalEnabled() {
		t.Fatal("stale revision Enable overwrote newer Pause")
	}

	// Wrong instance_id must also be rejected.
	rev3 := snap3.Revision
	if _, err := store.SetGlobalDefaultWithOptions(true, ReadReceiptMutationOptions{
		ExpectedGlobalDefault: boolPtr(false),
		ExpectedRevision:      &rev3,
		ExpectedInstanceID:    "wrong-instance",
		MutationID:            "tabA-wrong-inst",
	}); !errors.Is(err, ErrGlobalDefaultMismatch) {
		t.Fatalf("expected ErrGlobalDefaultMismatch for wrong instance, got %v", err)
	}
}

func TestWhatsAppPostDispatchCancelDoesNotRestoreTracker(t *testing.T) {
	store, err := db.New(filepath.Join(t.TempDir(), "legacy.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()

	settings, err := OpenReadReceiptSettingsStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = settings.Close() }()
	if _, err := settings.SetGlobalDefault(true, nil); err != nil {
		t.Fatal(err)
	}

	tracker := NewReadReceiptTracker()
	waClient := &testReceiptClient{name: "wa"}
	const waConv = "whatsapp:15551118888@s.whatsapp.net"
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: waConv, SourcePlatform: "whatsapp", LastMessageTS: 1000, Participants: "[]",
	}); err != nil {
		t.Fatal(err)
	}

	inDispatch := make(chan struct{})
	releaseDispatch := make(chan struct{})
	var waCalls int
	handler := APIHandlerWithOptions(store, nil, zerolog.Nop(), nil, APIOptions{
		ReadReceiptSettings: settings,
		ReadReceiptTracker:  tracker,
		IsConnected:         func() bool { return true },
		SendWhatsAppReadReceipt: func(ctx context.Context, _ any, _ string, _ []string, _ string, _ time.Time) error {
			waCalls++
			if waCalls == 1 {
				close(inDispatch)
				<-releaseDispatch
				// Simulate whatsmeow cancelling after socket write has started (no ErrSendNotDispatched).
				return fmt.Errorf("mark WhatsApp messages read: %w", ctx.Err())
			}
			return nil
		},
	})

	tracker.Add(bridge.ReadReceiptCandidate{
		Platform: "whatsapp", RemoteConversationID: waConv, RemoteMessageID: "m-post-cancel",
		SenderID: "+15551118888", TimestampMS: 1001, Client: waClient,
	})

	done := make(chan int, 1)
	go func() {
		rec := postJSON(t, handler, "/api/read-receipts", map[string]any{
			"conversation_id": waConv,
			"messages":        []map[string]any{{"message_id": "id1", "source_id": "m-post-cancel", "timestamp_ms": 1001}},
		})
		done <- rec.Code
	}()

	<-inDispatch
	if _, err := settings.SetGlobalDefault(false, nil); err != nil {
		t.Fatal(err)
	}
	close(releaseDispatch)
	if code := <-done; code != http.StatusOK {
		t.Fatalf("/api/read-receipts code = %d, want 200", code)
	}

	// Re-enabling and retrying must NOT re-send the already-dispatched receipt.
	if _, err := settings.SetGlobalDefault(true, nil); err != nil {
		t.Fatal(err)
	}
	rec := postJSON(t, handler, "/api/read-receipts", map[string]any{
		"conversation_id": waConv,
		"messages":        []map[string]any{{"message_id": "id1", "source_id": "m-post-cancel", "timestamp_ms": 1001}},
	})
	if rec.Code != http.StatusOK || waCalls != 1 {
		t.Fatalf("after post-dispatch cancel: code=%d waCalls=%d, want 200 and 1 call (not restored)", rec.Code, waCalls)
	}
}

func TestPreDispatchCancelRestoresTracker(t *testing.T) {
	store, err := db.New(filepath.Join(t.TempDir(), "legacy.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()

	settings, err := OpenReadReceiptSettingsStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = settings.Close() }()
	if _, err := settings.SetGlobalDefault(true, nil); err != nil {
		t.Fatal(err)
	}

	tracker := NewReadReceiptTracker()
	waClient := &testReceiptClient{name: "wa"}
	const waConv = "whatsapp:15551119999@s.whatsapp.net"
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: waConv, SourcePlatform: "whatsapp", LastMessageTS: 1000, Participants: "[]",
	}); err != nil {
		t.Fatal(err)
	}

	var waCalls int
	handler := APIHandlerWithOptions(store, nil, zerolog.Nop(), nil, APIOptions{
		ReadReceiptSettings: settings,
		ReadReceiptTracker:  tracker,
		IsConnected:         func() bool { return true },
		SendWhatsAppReadReceipt: func(ctx context.Context, _ any, _ string, _ []string, _ string, _ time.Time) error {
			waCalls++
			if waCalls == 1 {
				// Simulate App.SendWhatsAppReadReceiptWithClient pre-entry ctx.Err() check.
				return fmt.Errorf("%w: %w", whatsapplive.ErrSendNotDispatched, context.Canceled)
			}
			return nil
		},
	})

	tracker.Add(bridge.ReadReceiptCandidate{
		Platform: "whatsapp", RemoteConversationID: waConv, RemoteMessageID: "m-pre-cancel",
		SenderID: "+15551119999", TimestampMS: 1001, Client: waClient,
	})

	rec := postJSON(t, handler, "/api/read-receipts", map[string]any{
		"conversation_id": waConv,
		"messages":        []map[string]any{{"message_id": "id1", "source_id": "m-pre-cancel", "timestamp_ms": 1001}},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("/api/read-receipts code = %d, want 200", rec.Code)
	}

	// Because nothing went out, the receipt must be restored and sent on retry.
	rec = postJSON(t, handler, "/api/read-receipts", map[string]any{
		"conversation_id": waConv,
		"messages":        []map[string]any{{"message_id": "id1", "source_id": "m-pre-cancel", "timestamp_ms": 1001}},
	})
	if rec.Code != http.StatusOK || waCalls != 2 {
		t.Fatalf("after pre-dispatch cancel: code=%d waCalls=%d, want 200 and 2 calls (restored)", rec.Code, waCalls)
	}
}
