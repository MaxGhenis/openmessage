package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/signallive"
	"github.com/maxghenis/openmessage/internal/whatsapplive"
)

func TestReadReceiptSettingsStorePersistsAcrossRestart(t *testing.T) {
	dir := t.TempDir()

	store, err := OpenReadReceiptSettingsStore(dir)
	if err != nil {
		t.Fatalf("OpenReadReceiptSettingsStore(): %v", err)
	}
	if store.GlobalEnabled() {
		t.Fatal("initial GlobalEnabled() = true, want false")
	}

	info, err := os.Stat(filepath.Join(dir, readReceiptSettingsFilename))
	if err != nil {
		t.Fatalf("Stat(%s): %v", readReceiptSettingsFilename, err)
	}
	// Windows keeps no Unix modes (a writable file reads back 0666).
	if mode := info.Mode().Perm(); runtime.GOOS != "windows" && mode != 0o600 {
		t.Fatalf("settings db mode = %04o, want 0600", mode)
	}

	snap, err := store.SetGlobalDefault(true)
	if err != nil {
		t.Fatalf("SetGlobalDefault(true): %v", err)
	}
	if !snap.GlobalDefault || !store.GlobalEnabled() {
		t.Fatalf("after enable: snap=%+v GlobalEnabled=%v, want true", snap, store.GlobalEnabled())
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close(): %v", err)
	}

	reopened, err := OpenReadReceiptSettingsStore(dir)
	if err != nil {
		t.Fatalf("reopen OpenReadReceiptSettingsStore(): %v", err)
	}
	defer func() { _ = reopened.Close() }()
	if !reopened.GlobalEnabled() {
		t.Fatal("reopened GlobalEnabled() = false, want persisted true")
	}

	snap, err = reopened.SetGlobalDefault(false)
	if err != nil {
		t.Fatalf("SetGlobalDefault(false): %v", err)
	}
	if snap.GlobalDefault || reopened.GlobalEnabled() {
		t.Fatalf("after disable: snap=%+v GlobalEnabled=%v, want false", snap, reopened.GlobalEnabled())
	}
}

func TestReadReceiptSettingsStoreCancelsActiveSendOnDisableAndClose(t *testing.T) {
	store, err := OpenReadReceiptSettingsStore("")
	if err != nil {
		t.Fatalf("OpenReadReceiptSettingsStore(): %v", err)
	}
	defer func() { _ = store.Close() }()

	// When disabled, ContextForSend returns an already-canceled context.
	disabledCtx, stopDisabled := store.ContextForSend(context.Background())
	defer stopDisabled()
	if disabledCtx.Err() == nil {
		t.Fatal("ContextForSend while disabled was not canceled")
	}

	if _, err := store.SetGlobalDefault(true); err != nil {
		t.Fatalf("SetGlobalDefault(true): %v", err)
	}
	activeCtx, stopActive := store.ContextForSend(context.Background())
	defer stopActive()
	if activeCtx.Err() != nil {
		t.Fatalf("ContextForSend while enabled err = %v, want nil", activeCtx.Err())
	}

	if _, err := store.SetGlobalDefault(false); err != nil {
		t.Fatalf("SetGlobalDefault(false): %v", err)
	}
	if activeCtx.Err() == nil {
		t.Fatal("active context was not canceled when SetGlobalDefault(false) ran")
	}

	// Re-enable and verify Close also cancels active send contexts.
	if _, err := store.SetGlobalDefault(true); err != nil {
		t.Fatalf("SetGlobalDefault(true): %v", err)
	}
	closingCtx, stopClosing := store.ContextForSend(context.Background())
	defer stopClosing()
	if err := store.Close(); err != nil {
		t.Fatalf("Close(): %v", err)
	}
	if closingCtx.Err() == nil {
		t.Fatal("active context was not canceled when Close() ran")
	}

	// Fail-closed if persisting false fails on a closed store.
	if _, err := store.SetGlobalDefault(false); err == nil {
		t.Fatal("SetGlobalDefault(false) on closed store = nil, want error")
	}
	if store.GlobalEnabled() {
		t.Fatal("closed store reports GlobalEnabled() = true, want false")
	}
}

func newLocalAPIRequest(method, path string, body *strings.Reader) *http.Request {
	var req *http.Request
	if body != nil {
		req = httptest.NewRequest(method, "http://127.0.0.1"+path, body)
	} else {
		req = httptest.NewRequest(method, "http://127.0.0.1"+path, nil)
	}
	req.Host = "127.0.0.1"
	req.Header.Set("Origin", "http://127.0.0.1")
	return req
}

func TestSettingsAPIAndSSEBroadcastLastWriteWins(t *testing.T) {
	store, err := db.New(filepath.Join(t.TempDir(), "app.db"))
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
	subID, subCh := events.Subscribe()
	defer events.Unsubscribe(subID)

	handler := APIHandlerWithOptions(store, nil, zerolog.Nop(), nil, APIOptions{
		Events:              events,
		ReadReceiptSettings: settings,
	})

	// /api/status and GET /api/settings report default false.
	statusReq := newLocalAPIRequest(http.MethodGet, "/api/status", nil)
	statusRec := httptest.NewRecorder()
	handler.ServeHTTP(statusRec, statusReq)
	if statusRec.Code != http.StatusOK {
		t.Fatalf("GET /api/status = %d, want 200", statusRec.Code)
	}
	var statusBody struct {
		ReadReceipts ReadReceiptSettingsSnapshot `json:"read_receipts"`
	}
	if err := json.NewDecoder(statusRec.Body).Decode(&statusBody); err != nil {
		t.Fatalf("decode /api/status: %v", err)
	}
	if statusBody.ReadReceipts.GlobalDefault {
		t.Fatalf("/api/status read_receipts = %+v, want false", statusBody.ReadReceipts)
	}

	// Reject missing global_default.
	badReq := newLocalAPIRequest(http.MethodPost, "/api/settings", strings.NewReader(`{"read_receipts":{}}`))
	badRec := httptest.NewRecorder()
	handler.ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("POST /api/settings missing global_default = %d, want 400", badRec.Code)
	}

	// Enable via POST /api/settings -> persists and publishes SSE settings event.
	enableReq := newLocalAPIRequest(http.MethodPost, "/api/settings", strings.NewReader(`{"read_receipts":{"global_default":true}}`))
	enableRec := httptest.NewRecorder()
	handler.ServeHTTP(enableRec, enableReq)
	if enableRec.Code != http.StatusOK {
		t.Fatalf("POST /api/settings enable = %d (%s), want 200", enableRec.Code, enableRec.Body.String())
	}
	var enableBody struct {
		ReadReceipts ReadReceiptSettingsSnapshot `json:"read_receipts"`
	}
	if err := json.NewDecoder(enableRec.Body).Decode(&enableBody); err != nil {
		t.Fatalf("decode enable response: %v", err)
	}
	if !enableBody.ReadReceipts.GlobalDefault {
		t.Fatalf("enable response = %+v, want true", enableBody.ReadReceipts)
	}

	select {
	case evt := <-subCh:
		if evt.Type != EventTypeSettings || evt.ReadReceipts == nil || !evt.ReadReceipts.GlobalDefault {
			t.Fatalf("unexpected SSE event after enable: %+v", evt)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for SSE settings event on enable")
	}

	// Disable via POST /api/settings -> last write wins and publishes SSE settings event.
	disableReq := newLocalAPIRequest(http.MethodPost, "/api/settings", strings.NewReader(`{"read_receipts":{"global_default":false}}`))
	disableRec := httptest.NewRecorder()
	handler.ServeHTTP(disableRec, disableReq)
	if disableRec.Code != http.StatusOK {
		t.Fatalf("POST /api/settings disable = %d, want 200", disableRec.Code)
	}

	select {
	case evt := <-subCh:
		if evt.Type != EventTypeSettings || evt.ReadReceipts == nil || evt.ReadReceipts.GlobalDefault {
			t.Fatalf("unexpected SSE event after disable: %+v", evt)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for SSE settings event on disable")
	}

	// GET /api/settings reflects final state.
	getReq := newLocalAPIRequest(http.MethodGet, "/api/settings", nil)
	getRec := httptest.NewRecorder()
	handler.ServeHTTP(getRec, getReq)
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET /api/settings = %d, want 200", getRec.Code)
	}
	var getBody struct {
		ReadReceipts ReadReceiptSettingsSnapshot `json:"read_receipts"`
	}
	if err := json.NewDecoder(getRec.Body).Decode(&getBody); err != nil {
		t.Fatalf("decode GET /api/settings: %v", err)
	}
	if getBody.ReadReceipts.GlobalDefault {
		t.Fatalf("GET /api/settings = %+v, want false", getBody.ReadReceipts)
	}

	// Re-enable, break the underlying DB write, and verify disabling pauses in-memory with a restart warning.
	reEnableReq := newLocalAPIRequest(http.MethodPost, "/api/settings", strings.NewReader(`{"read_receipts":{"global_default":true}}`))
	reEnableRec := httptest.NewRecorder()
	handler.ServeHTTP(reEnableRec, reEnableReq)
	if reEnableRec.Code != http.StatusOK {
		t.Fatalf("POST /api/settings re-enable = %d, want 200", reEnableRec.Code)
	}
	select {
	case <-subCh:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for SSE settings event on re-enable")
	}
	if err := settings.db.Close(); err != nil {
		t.Fatalf("settings.db.Close(): %v", err)
	}
	failOffReq := newLocalAPIRequest(http.MethodPost, "/api/settings", strings.NewReader(`{"read_receipts":{"global_default":false}}`))
	failOffRec := httptest.NewRecorder()
	handler.ServeHTTP(failOffRec, failOffReq)
	if failOffRec.Code != http.StatusInternalServerError {
		t.Fatalf("POST /api/settings fail-off = %d, want 500", failOffRec.Code)
	}
	if !strings.Contains(failOffRec.Body.String(), "after restart") {
		t.Fatalf("fail-off body = %q, want restart caveat", failOffRec.Body.String())
	}
	if settings.GlobalEnabled() {
		t.Fatal("GlobalEnabled() = true after failed off, want fail-closed false")
	}
	select {
	case evt := <-subCh:
		if evt.Type != EventTypeSettings || evt.ReadReceipts == nil || evt.ReadReceipts.GlobalDefault {
			t.Fatalf("unexpected SSE event after fail-off: %+v", evt)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for SSE settings event on fail-off")
	}
}

func TestReadReceiptsEndpointEnforcesGlobalSettingAcrossTransports(t *testing.T) {
	store, err := db.New(filepath.Join(t.TempDir(), "app.db"))
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer func() { _ = store.Close() }()

	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: "whatsapp:15550001111@s.whatsapp.net",
		Name:           "WA Peer",
		SourcePlatform: "whatsapp",
		Participants:   "[]",
	}); err != nil {
		t.Fatalf("UpsertConversation(whatsapp): %v", err)
	}
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: "signal:+15550002222",
		Name:           "Signal Peer",
		SourcePlatform: "signal",
		Participants:   "[]",
	}); err != nil {
		t.Fatalf("UpsertConversation(signal): %v", err)
	}
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: "google-conv-1",
		Name:           "Google Peer",
		SourcePlatform: "sms",
		Participants:   "[]",
	}); err != nil {
		t.Fatalf("UpsertConversation(sms): %v", err)
	}

	settings, err := OpenReadReceiptSettingsStore("")
	if err != nil {
		t.Fatalf("OpenReadReceiptSettingsStore(): %v", err)
	}
	defer func() { _ = settings.Close() }()

	tracker := NewReadReceiptTracker()
	tracker.Add(bridge.ReadReceiptCandidate{
		Platform:             "whatsapp",
		RemoteConversationID: "whatsapp:15550001111@s.whatsapp.net",
		RemoteMessageID:      "wa-msg-1",
		SenderID:             "15550001111@s.whatsapp.net",
		TimestampMS:          1000,
		Client:               "wa-client",
	})
	tracker.Add(bridge.ReadReceiptCandidate{
		Platform:             "signal",
		RemoteConversationID: "signal:+15550002222",
		RemoteMessageID:      "signal:+15550002222:+15550002222:1700000001000",
		SenderID:             "+15550002222",
		TimestampMS:          1700000001000,
		Client:               "signal-client",
	})

	googleReceipts := NewGoogleReadReceipts()
	phone := &settingsTestGooglePhone{
		list: []bridge.GoogleReadMessage{
			{ID: "0", TimestampUS: 500, FromMe: true},
			{ID: "g-known", TimestampUS: 1000},
			{ID: "g-1", TimestampUS: 2000},
		},
	}
	googleReceipts.Observe(phone, &gmproto.Conversation{
		ConversationID:       "google-conv-1",
		Unread:               false,
		LatestMessageID:      "g-known",
		LastMessageTimestamp: 1000,
	})

	var mu sync.Mutex
	var waCalls, signalCalls int
	handler := APIHandlerWithOptions(store, nil, zerolog.Nop(), nil, APIOptions{
		ReadReceiptSettings: settings,
		ReadReceiptTracker:  tracker,
		GoogleReadReceipts:  googleReceipts,
		GooglePhone:         phone,
		SendWhatsAppReadReceipt: func(ctx context.Context, client any, convID string, ids []string, senderID string, readAt time.Time) error {
			mu.Lock()
			waCalls++
			mu.Unlock()
			return nil
		},
		SendSignalReadReceipt: func(ctx context.Context, client any, convID string, targets []signallive.ReadReceiptTarget) error {
			mu.Lock()
			signalCalls++
			mu.Unlock()
			return nil
		},
	})

	postReceipt := func(payload map[string]any) map[string]any {
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatalf("json.Marshal(): %v", err)
		}
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/api/read-receipts", bytes.NewReader(raw))
		req.Host = "127.0.0.1"
		req.Header.Set("Origin", "http://127.0.0.1")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("POST /api/read-receipts = %d (%s), want 200", rec.Code, rec.Body.String())
		}
		var out map[string]any
		if err := json.NewDecoder(rec.Body).Decode(&out); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		return out
	}

	// While global_default is false, direct POSTs from any browser must be blocked server-side.
	waResp := postReceipt(map[string]any{
		"conversation_id": "whatsapp:15550001111@s.whatsapp.net",
		"messages":        []map[string]any{{"message_id": "m1", "source_id": "wa-msg-1", "timestamp_ms": 1000}},
	})
	if waResp["disabled"] != true || waResp["sent"] != float64(0) {
		t.Fatalf("disabled WA response = %v, want disabled=true sent=0", waResp)
	}

	sigResp := postReceipt(map[string]any{
		"conversation_id": "signal:+15550002222",
		"messages":        []map[string]any{{"message_id": "m2", "source_id": "signal:+15550002222:+15550002222:1700000001000", "timestamp_ms": 1700000001000}},
	})
	if sigResp["disabled"] != true || sigResp["sent"] != float64(0) {
		t.Fatalf("disabled Signal response = %v, want disabled=true sent=0", sigResp)
	}

	gResp := postReceipt(map[string]any{
		"conversation_id": "google-conv-1",
		"messages":        []map[string]any{{"message_id": "gm1", "source_id": "g-1", "timestamp_ms": 2}},
	})
	if gResp["disabled"] != true || gResp["sent"] != float64(0) {
		t.Fatalf("disabled Google response = %v, want disabled=true sent=0", gResp)
	}

	mu.Lock()
	if waCalls != 0 || signalCalls != 0 || len(phone.marked) != 0 {
		t.Fatalf("calls while disabled: wa=%d signal=%d google=%v, want all 0", waCalls, signalCalls, phone.marked)
	}
	mu.Unlock()

	// Enable globally -> all three platforms send using the preserved candidates.
	if _, err := settings.SetGlobalDefault(true); err != nil {
		t.Fatalf("SetGlobalDefault(true): %v", err)
	}
	if resp := postReceipt(map[string]any{
		"conversation_id": "whatsapp:15550001111@s.whatsapp.net",
		"messages":        []map[string]any{{"message_id": "m1", "source_id": "wa-msg-1", "timestamp_ms": 1000}},
	}); resp["sent"] != float64(1) {
		t.Fatalf("enabled WA response = %v, want sent=1", resp)
	}
	if resp := postReceipt(map[string]any{
		"conversation_id": "signal:+15550002222",
		"messages":        []map[string]any{{"message_id": "m2", "source_id": "signal:+15550002222:+15550002222:1700000001000", "timestamp_ms": 1700000001000}},
	}); resp["sent"] != float64(1) {
		t.Fatalf("enabled Signal response = %v, want sent=1", resp)
	}
	if resp := postReceipt(map[string]any{
		"conversation_id": "google-conv-1",
		"messages":        []map[string]any{{"message_id": "gm1", "source_id": "g-1", "timestamp_ms": 2}},
	}); resp["sent"] != float64(1) {
		t.Fatalf("enabled Google response = %v, want sent=1", resp)
	}
}

func TestReadReceiptDispatchStopsRemainingBatchesWhenDisabledMidFlight(t *testing.T) {
	store, err := db.New(filepath.Join(t.TempDir(), "app.db"))
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer func() { _ = store.Close() }()

	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: "whatsapp:15550003333@s.whatsapp.net",
		Name:           "WA Multi",
		SourcePlatform: "whatsapp",
		Participants:   "[]",
	}); err != nil {
		t.Fatalf("UpsertConversation(): %v", err)
	}

	settings, err := OpenReadReceiptSettingsStore("")
	if err != nil {
		t.Fatalf("OpenReadReceiptSettingsStore(): %v", err)
	}
	defer func() { _ = settings.Close() }()
	if _, err := settings.SetGlobalDefault(true); err != nil {
		t.Fatalf("SetGlobalDefault(true): %v", err)
	}

	tracker := NewReadReceiptTracker()
	tracker.Add(bridge.ReadReceiptCandidate{
		Platform:             "whatsapp",
		RemoteConversationID: "whatsapp:15550003333@s.whatsapp.net",
		RemoteMessageID:      "wa-b1",
		SenderID:             "sender-1",
		TimestampMS:          1000,
		Client:               "wa-client",
	})
	tracker.Add(bridge.ReadReceiptCandidate{
		Platform:             "whatsapp",
		RemoteConversationID: "whatsapp:15550003333@s.whatsapp.net",
		RemoteMessageID:      "wa-b2",
		SenderID:             "sender-2",
		TimestampMS:          1001,
		Client:               "wa-client",
	})

	var sentBatches int
	handler := APIHandlerWithOptions(store, nil, zerolog.Nop(), nil, APIOptions{
		ReadReceiptSettings: settings,
		ReadReceiptTracker:  tracker,
		SendWhatsAppReadReceipt: func(ctx context.Context, client any, convID string, ids []string, senderID string, readAt time.Time) error {
			sentBatches++
			if sentBatches == 1 {
				if _, err := settings.SetGlobalDefault(false); err != nil {
					return err
				}
				return errors.Join(whatsapplive.ErrSendNotDispatched, context.Canceled)
			}
			return nil
		},
	})

	req := newLocalAPIRequest(http.MethodPost, "/api/read-receipts", strings.NewReader(`{
		"conversation_id": "whatsapp:15550003333@s.whatsapp.net",
		"messages": [
			{"message_id": "m1", "source_id": "wa-b1", "timestamp_ms": 1000},
			{"message_id": "m2", "source_id": "wa-b2", "timestamp_ms": 1001}
		]
	}`))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/read-receipts = %d, want 200", rec.Code)
	}
	if sentBatches != 1 {
		t.Fatalf("sentBatches = %d, want 1 (second batch skipped after disable)", sentBatches)
	}
	// Both candidates should be put back into tracker for a future re-enable.
	if _, ok, _ := tracker.Take("whatsapp", "whatsapp:15550003333@s.whatsapp.net", "wa-b1", 1000); !ok {
		t.Fatal("wa-b1 was not restored to tracker after pre-dispatch cancel")
	}
	if _, ok, _ := tracker.Take("whatsapp", "whatsapp:15550003333@s.whatsapp.net", "wa-b2", 1001); !ok {
		t.Fatal("wa-b2 was not restored to tracker after mid-flight disable")
	}
}

type settingsTestGooglePhone struct {
	mu     sync.Mutex
	list   []bridge.GoogleReadMessage
	marked []string
}

func (p *settingsTestGooglePhone) ListReadMessagesWithClient(ctx context.Context, client any, conversationID string) ([]bridge.GoogleReadMessage, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]bridge.GoogleReadMessage(nil), p.list...), nil
}

func (p *settingsTestGooglePhone) MarkReadWithClient(ctx context.Context, client any, conversationID, messageID string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.marked = append(p.marked, messageID)
	return nil
}
