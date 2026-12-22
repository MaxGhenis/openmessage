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
	list           []bridge.GoogleReadMessage
	lists          int
	marks          []string
	onList, onMark func()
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
	if p.onMark != nil {
		p.onMark()
	}
	if err := ctx.Err(); err != nil {
		// As the Google adapter reports a call that was cancelled before it went out.
		return bridge.OpError{
			Class: bridge.FailureTransient, Dispatch: bridge.DispatchNotCalled,
			Operation: "mark_read", Fingerprint: "google_mark_read_context_done", Cause: err,
		}
	}
	p.marks = append(p.marks, target)
	return nil
}

func TestReadReceiptSettingsStorePersistenceAndPermissions(t *testing.T) {
	dataDir := t.TempDir()
	store, err := OpenReadReceiptSettingsStore(dataDir)
	if err != nil {
		t.Fatalf("OpenReadReceiptSettingsStore(): %v", err)
	}

	if store.GlobalEnabled() {
		t.Fatal("expected default GlobalEnabled() == false")
	}
	if err := store.SetGlobalDefault(context.Background(), true, nil); err != nil {
		t.Fatalf("SetGlobalDefault(true): %v", err)
	}
	if !store.GlobalEnabled() {
		t.Fatal("receipts are off after On was saved")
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
	if !reopened.GlobalEnabled() {
		t.Fatal("reopened store lost the saved On")
	}
}

func TestReadReceiptSettingsStoreEphemeralAndFailedSaves(t *testing.T) {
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

	if err := store.SetGlobalDefault(context.Background(), true, nil); err != nil {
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
	if err := store.SetGlobalDefault(context.Background(), false, nil); err == nil {
		t.Fatal("expected SQLite persistence error on dropped table")
	}
	if store.GlobalEnabled() {
		t.Fatal("opt-out did not fail closed")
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

	// On takes effect only once it is saved.
	if err := store.SetGlobalDefault(context.Background(), true, nil); err == nil || store.GlobalEnabled() {
		t.Fatalf("unsaved On: enabled=%v err=%v, want off and an error", store.GlobalEnabled(), err)
	}

	// Once a change is saved again, it holds.
	if _, err := store.db.Exec(`CREATE TABLE read_receipt_global (id INTEGER PRIMARY KEY CHECK (id = 1), enabled INTEGER NOT NULL DEFAULT 0, updated_at INTEGER NOT NULL)`); err != nil {
		t.Fatalf("recreate table: %v", err)
	}
	if err := store.SetGlobalDefault(context.Background(), true, nil); err != nil {
		t.Fatalf("recover write: %v", err)
	}
	if !store.GlobalEnabled() {
		t.Fatal("receipts are off after On was saved again")
	}
}

func TestReadReceiptSettingsStoreCancelsBeforeSQLiteLockRelease(t *testing.T) {
	dataDir := t.TempDir()
	store, err := OpenReadReceiptSettingsStore(dataDir)
	if err != nil {
		t.Fatalf("OpenReadReceiptSettingsStore(): %v", err)
	}
	defer func() { _ = store.Close() }()

	if err := store.SetGlobalDefault(context.Background(), true, nil); err != nil {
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

	done := make(chan error, 1)
	go func() { done <- store.SetGlobalDefault(context.Background(), false, nil) }()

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

	if err := tx.Rollback(); err != nil {
		t.Fatalf("rollback locker tx: %v", err)
	}
	if err := <-done; err != nil {
		t.Fatalf("SetGlobalDefault(false) after lock release: %v", err)
	}
}

func TestReadReceiptSettingsStoreRepeatedOnDoesNotHoldUpOff(t *testing.T) {
	store, err := OpenReadReceiptSettingsStore("")
	if err != nil {
		t.Fatalf("OpenReadReceiptSettingsStore(): %v", err)
	}
	defer func() { _ = store.Close() }()
	if err := store.SetGlobalDefault(context.Background(), true, nil); err != nil {
		t.Fatalf("enable: %v", err)
	}

	// Hold the store's only connection, so every save waits.
	conn, err := store.db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()

	repeated := make(chan error, 1)
	go func() { repeated <- store.SetGlobalDefault(context.Background(), true, nil) }()
	select {
	case err := <-repeated:
		if err != nil || !store.GlobalEnabled() {
			t.Fatalf("repeated On: enabled=%v err=%v", store.GlobalEnabled(), err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("repeated On waited for a save")
	}

	applied := make(chan bool, 1)
	saved := make(chan error, 1)
	go func() {
		saved <- store.SetGlobalDefault(context.Background(), false, func() { applied <- store.GlobalEnabled() })
	}()
	select {
	case enabled := <-applied:
		if enabled {
			t.Fatal("Off was announced before it took effect")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Off waited for a save")
	}
	_ = conn.Close()
	if err := <-saved; err != nil {
		t.Fatalf("save Off: %v", err)
	}
}

func TestSettingsAPIDropsAWaitingChangeWhoseRequestWasGivenUp(t *testing.T) {
	store, err := db.New(filepath.Join(t.TempDir(), "legacy.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	settings, err := OpenReadReceiptSettingsStore("")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = settings.Close() }()
	handler := APIHandlerWithOptions(store, nil, zerolog.Nop(), nil, APIOptions{ReadReceiptSettings: settings})

	// Hold the store's only connection, so an Off keeps its turn while it is saved.
	conn, err := settings.db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	hasTurn := make(chan struct{})
	off := make(chan error, 1)
	go func() {
		off <- settings.SetGlobalDefault(context.Background(), false, func() { close(hasTurn) })
	}()
	<-hasTurn

	// A page asks for On and gives up while the On waits for its turn.
	ctx, giveUp := context.WithCancel(context.Background())
	defer giveUp()
	on := make(chan int, 1)
	go func() {
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/api/settings", strings.NewReader(`{"read_receipts":{"global_default":true}}`))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req.WithContext(ctx))
		on <- rec.Code
	}()
	time.Sleep(100 * time.Millisecond) // Lets the On reach the wait.
	giveUp()

	_ = conn.Close()
	if err := <-off; err != nil {
		t.Fatalf("save Off: %v", err)
	}
	if code := <-on; code != http.StatusInternalServerError || settings.GlobalEnabled() {
		t.Fatalf("given-up On after an Off: code %d, enabled %v; want 500 and off", code, settings.GlobalEnabled())
	}
}

func TestGoogleOffStopsAMarkInProgress(t *testing.T) {
	settings, err := OpenReadReceiptSettingsStore("")
	if err != nil {
		t.Fatalf("OpenReadReceiptSettingsStore(): %v", err)
	}
	defer func() { _ = settings.Close() }()
	set := func(enabled bool) {
		if err := settings.SetGlobalDefault(context.Background(), enabled, nil); err != nil {
			t.Fatalf("SetGlobalDefault(%v): %v", enabled, err)
		}
	}
	set(true)

	g := NewGoogleReadReceipts()
	phone := &testGooglePhone{list: googleMessages("0", "1", "2")}
	g.Observe(phone, &gmproto.Conversation{ConversationID: "c", LatestMessageID: "1", LastMessageTimestamp: 2000})
	var done []string
	send := func() int {
		claims := []readReceiptClaim{{MessageID: "v2-2", SourceID: "2", TimestampMS: 3}}
		return g.sendWithSettings(context.Background(), phone, "c", claims, func(id string) { done = append(done, id) }, settings)
	}

	// Off lands once the phone call is under way, past the last check of the setting.
	marking := 0
	phone.onMark = func() {
		marking++
		set(false)
	}
	if sent := send(); marking != 1 || sent != 0 || len(phone.marks) != 0 || len(done) != 0 {
		t.Fatalf("Off during a mark: %d calls, sent %d, marks %v, done %v; want 1 call and nothing marked", marking, sent, phone.marks, done)
	}

	// Nothing went out, so the message is marked once receipts are on again.
	phone.onMark = nil
	set(true)
	if sent := send(); sent != 1 || len(phone.marks) != 1 || phone.marks[0] != "2" {
		t.Fatalf("after On: sent %d, marks %v, want message 2", sent, phone.marks)
	}
}

func TestSettingsAPISSEAndDispatchGate(t *testing.T) {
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

	// GET /api/settings reports off by default.
	get := httptest.NewRecorder()
	handler.ServeHTTP(get, httptest.NewRequest(http.MethodGet, "http://127.0.0.1/api/settings", nil))
	if body := strings.TrimSpace(get.Body.String()); body != `{"read_receipts":{"global_default":false}}` {
		t.Fatalf("GET /api/settings = %d %s, want off", get.Code, body)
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

	// POST /api/settings answers with the setting and tells every page to ask again.
	rec = postJSON(t, handler, "/api/settings", map[string]any{
		"read_receipts": map[string]any{"global_default": true},
	})
	if body := strings.TrimSpace(rec.Body.String()); rec.Code != http.StatusOK || body != `{"read_receipts":{"global_default":true}}` {
		t.Fatalf("enable code = %d body = %s", rec.Code, body)
	}
	if evt := readSSEEvent(t, reader); evt.Event != EventTypeSettings || evt.Data != `{"type":"settings"}` {
		t.Fatalf("SSE event = %+v, want a settings hint without content", evt)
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
		"read_receipts": map[string]any{"global_default": false},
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
		"read_receipts": map[string]any{"global_default": true},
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
		_ = settings.SetGlobalDefault(context.Background(), false, nil)
	}
	rec = postJSON(t, handler, "/api/read-receipts", map[string]any{
		"conversation_id": smsConv,
		"messages":        []map[string]any{{"message_id": "v2-2", "source_id": "2", "timestamp_ms": 3}},
	})
	if gPhone.lists != 1 || len(gPhone.marks) != 0 {
		t.Fatalf("Google MarkRead ran after mid-flight opt-out: lists=%d marks=%v", gPhone.lists, gPhone.marks)
	}
	gPhone.onList = nil
	_ = settings.SetGlobalDefault(context.Background(), true, nil)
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

	if err := storeA.SetGlobalDefault(context.Background(), true, nil); err != nil {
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

func TestSettingsAPIFailedOffHoldsAndIsAnnounced(t *testing.T) {
	store, err := db.New(filepath.Join(t.TempDir(), "legacy.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	settings, err := OpenReadReceiptSettingsStore("")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = settings.Close() }()
	if err := settings.SetGlobalDefault(context.Background(), true, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := settings.db.Exec(`DROP TABLE read_receipt_global`); err != nil {
		t.Fatal(err)
	}
	events := NewEventBroker()
	subID, ch := events.Subscribe()
	defer events.Unsubscribe(subID)
	var logged bytes.Buffer
	handler := APIHandlerWithOptions(store, nil, zerolog.New(&logged), nil, APIOptions{Events: events, ReadReceiptSettings: settings})

	rec := postJSON(t, handler, "/api/settings", map[string]any{
		"read_receipts": map[string]any{"global_default": false},
	})
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("unsaved Off = code %d body %s, want 500", rec.Code, rec.Body.String())
	}
	if !strings.Contains(logged.String(), "Failed to save the read receipt setting") {
		t.Fatalf("unsaved Off was not logged: %q", logged.String())
	}
	select {
	case evt := <-ch:
		if evt.Type != EventTypeSettings {
			t.Fatalf("event after unsaved Off = %+v, want settings", evt)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("unsaved Off was not announced")
	}

	get := httptest.NewRecorder()
	handler.ServeHTTP(get, httptest.NewRequest(http.MethodGet, "http://127.0.0.1/api/settings", nil))
	if get.Code != http.StatusOK || !strings.Contains(get.Body.String(), `"global_default":false`) {
		t.Fatalf("GET after unsaved Off = code %d body %s, want off", get.Code, get.Body.String())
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
	if err := settings.SetGlobalDefault(context.Background(), true, nil); err != nil {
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
				if ctx.Err() == nil {
					t.Error("turning receipts off did not cancel the send in progress")
				}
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
	if err := settings.SetGlobalDefault(context.Background(), false, nil); err != nil {
		t.Fatal(err)
	}
	close(releaseDispatch)
	if code := <-done; code != http.StatusOK {
		t.Fatalf("/api/read-receipts code = %d, want 200", code)
	}

	// Re-enabling and retrying must NOT re-send the already-dispatched receipt.
	if err := settings.SetGlobalDefault(context.Background(), true, nil); err != nil {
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
	if err := settings.SetGlobalDefault(context.Background(), true, nil); err != nil {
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
