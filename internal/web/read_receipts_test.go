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
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/bridgeadapters/scripted"
	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/readreceipts"
	"github.com/maxghenis/openmessage/internal/signallive"
	"github.com/maxghenis/openmessage/internal/storage/blob"
	"github.com/maxghenis/openmessage/internal/storage/dataversion"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
	"github.com/maxghenis/openmessage/internal/v2keys"
	"github.com/maxghenis/openmessage/internal/v2read"
	"github.com/maxghenis/openmessage/internal/whatsapplive"
)

type testReceiptCall struct {
	AccountID      string
	Platform       string
	ConversationID string
	Messages       []bridge.MessageRef
}

type testReadReceiptAdapter struct {
	*scripted.Adapter
	mu     sync.Mutex
	calls  []testReceiptCall
	onCall func(ctx context.Context) error
}

func (a *testReadReceiptAdapter) DeclaredCapabilities() bridge.CapabilitySet {
	return bridge.CapabilitySet{ReadReceipts: true}
}

func (a *testReadReceiptAdapter) MarkRead(ctx context.Context, req bridge.ReadReceiptRequest) error {
	if a.onCall != nil {
		if err := a.onCall(ctx); err != nil {
			return err
		}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.calls = append(a.calls, testReceiptCall{
		AccountID:      req.AccountID,
		Platform:       string(a.Platform()),
		ConversationID: req.Conversation.RemoteID,
		Messages:       append([]bridge.MessageRef(nil), req.Messages...),
	})
	return nil
}

func (a *testReadReceiptAdapter) snapshotCalls() []testReceiptCall {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]testReceiptCall(nil), a.calls...)
}

type readReceiptWebHarness struct {
	handler       http.Handler
	v2Store       *sqlite.Store
	legacyStore   *db.Store
	receipts      *readreceipts.Store
	events        *EventBroker
	v2Probe       *dataversion.Probe
	legacyProbe   *dataversion.Probe
	googleAdapter *testReadReceiptAdapter
	waAdapter     *testReadReceiptAdapter
	signalAdapter *testReadReceiptAdapter
	activeWA      string
	activeSignal  string
	mu            sync.RWMutex
	receiptsPath  string
}

func newReadReceiptWebHarness(t *testing.T) *readReceiptWebHarness {
	t.Helper()
	dir := t.TempDir()
	v2Path := filepath.Join(dir, "store.sqlite3")
	legacyPath := filepath.Join(dir, "messages.db")
	receiptsPath := filepath.Join(dir, "read_receipts.sqlite3")

	v2Store, err := sqlite.Open(v2Path)
	if err != nil {
		t.Fatalf("sqlite.Open(): %v", err)
	}
	t.Cleanup(func() { _ = v2Store.Close() })

	legacyStore, err := db.New(legacyPath)
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	t.Cleanup(func() { _ = legacyStore.Close() })

	receiptStore, err := readreceipts.Open(receiptsPath)
	if err != nil {
		t.Fatalf("readreceipts.Open(): %v", err)
	}
	t.Cleanup(func() { _ = receiptStore.Close() })

	blobs, err := blob.New(filepath.Join(dir, "blobs"))
	if err != nil {
		t.Fatalf("blob.New(): %v", err)
	}

	for _, acct := range []sqlite.Account{
		{AccountID: "google-primary", BridgeKey: "google_messages", DisplayName: "Google", Mode: sqlite.AccountModeLive, Enabled: true, ConfigJSON: "{}", CreatedAtMS: 1, UpdatedAtMS: 1},
		{AccountID: "whatsapp-primary", BridgeKey: "whatsmeow", DisplayName: "WhatsApp", Mode: sqlite.AccountModeLive, Enabled: true, ConfigJSON: "{}", CreatedAtMS: 1, UpdatedAtMS: 1},
		{AccountID: "signal-primary", BridgeKey: "signal_cli", DisplayName: "Signal", Mode: sqlite.AccountModeLive, Enabled: true, ConfigJSON: "{}", CreatedAtMS: 1, UpdatedAtMS: 1},
	} {
		if err := v2Store.UpsertAccount(acct); err != nil {
			t.Fatalf("UpsertAccount(%s): %v", acct.AccountID, err)
		}
	}

	googleAdapter := &testReadReceiptAdapter{Adapter: scripted.New("google-primary", bridge.PlatformGoogle)}
	waAdapter := &testReadReceiptAdapter{Adapter: scripted.New("whatsapp-primary", bridge.PlatformWhatsApp)}
	signalAdapter := &testReadReceiptAdapter{Adapter: scripted.New("signal-primary", bridge.PlatformSignal)}

	registry := bridge.NewRegistry()
	for _, a := range []bridge.Adapter{googleAdapter, waAdapter, signalAdapter} {
		if err := registry.Register(a); err != nil {
			t.Fatalf("Register(%s): %v", a.AccountID(), err)
		}
	}

	events := NewEventBroker()
	h := &readReceiptWebHarness{
		v2Store:       v2Store,
		legacyStore:   legacyStore,
		receipts:      receiptStore,
		events:        events,
		v2Probe:       dataversion.New(v2Path),
		legacyProbe:   dataversion.New(legacyPath),
		googleAdapter: googleAdapter,
		waAdapter:     waAdapter,
		signalAdapter: signalAdapter,
		activeWA:      "15550000001@s.whatsapp.net",
		activeSignal:  "+15551230000",
		receiptsPath:  receiptsPath,
	}
	t.Cleanup(func() {
		_ = h.v2Probe.Close()
		_ = h.legacyProbe.Close()
	})

	h.handler = APIHandlerWithOptions(legacyStore, nil, zerolog.Nop(), nil, APIOptions{
		Reads:                    v2read.New(v2Store),
		V2Primary:                true,
		V2:                       &V2Options{V2Store: v2Store, Blobs: blobs, Registry: registry},
		Events:                   events,
		ReadReceiptsStore:        receiptStore,
		WhatsAppReceivingAccount: func() string { h.mu.RLock(); defer h.mu.RUnlock(); return h.activeWA },
		SignalReceivingAccount:   func() string { h.mu.RLock(); defer h.mu.RUnlock(); return h.activeSignal },
	})
	return h
}

func (h *readReceiptWebHarness) seedIncomingMessage(
	t *testing.T,
	accountID string,
	remoteConvID string,
	remoteMsgID string,
	senderAddr string,
	body string,
	receivingAccount string,
	occurredAtMS int64,
	hasMedia bool,
	mediaUnavailable bool,
) (convID, msgID string) {
	t.Helper()
	convID = v2keys.DeriveID("conversation", accountID, remoteConvID)
	if _, err := h.v2Store.GetConversation(convID); errors.Is(err, sqlite.ErrNotFound) {
		if err := h.v2Store.UpsertConversation(sqlite.Conversation{
			ConversationID:       convID,
			AccountID:            accountID,
			RemoteConversationID: remoteConvID,
			Kind:                 sqlite.ConversationKindDirect,
			Title:                senderAddr,
			NotificationMode:     sqlite.NotificationModeAll,
			MetadataJSON:         "{}",
			LastMessageAtMS:      occurredAtMS,
			CreatedAtMS:          occurredAtMS,
			UpdatedAtMS:          occurredAtMS,
		}); err != nil {
			t.Fatalf("UpsertConversation(): %v", err)
		}
	}
	platform := "whatsapp"
	if accountID == "google-primary" {
		platform = "sms"
	} else if accountID == "signal-primary" {
		platform = "signal"
	}
	senderIdentityID := v2keys.DeriveID("identity", accountID, platform+"\x1f"+senderAddr)
	if err := h.v2Store.UpsertIdentity(sqlite.Identity{
		IdentityID:     senderIdentityID,
		AccountID:      accountID,
		Kind:           "e164",
		CanonicalValue: senderAddr,
		RawValue:       senderAddr,
		DisplayName:    senderAddr,
		MetadataJSON:   "{}",
		CreatedAtMS:    occurredAtMS,
		UpdatedAtMS:    occurredAtMS,
	}); err != nil {
		t.Fatalf("UpsertIdentity(): %v", err)
	}
	msgID = v2keys.DeriveID("message", accountID, remoteConvID+"\x1f"+remoteMsgID)
	var recAcct *string
	if receivingAccount != "" {
		recAcct = &receivingAccount
	}
	var attachments []sqlite.MessageAttachment
	if hasMedia {
		att := sqlite.MessageAttachment{
			RemoteID: "att-" + remoteMsgID,
			Ordinal:  0,
			Filename: "media.bin",
			MIME:     "image/png",
			State:    "pending",
		}
		if mediaUnavailable {
			errMsg := sqlite.UnavailableAttachmentErrorPrefix + "gone"
			att.LastError = &errMsg
		} else {
			hash := "blobhash123"
			att.State = "downloaded"
			att.BlobHash = &hash
		}
		attachments = append(attachments, att)
	}
	repo, err := sqlite.NewMessageRepository(h.v2Store, time.Now)
	if err != nil {
		t.Fatalf("NewMessageRepository(): %v", err)
	}
	if err := repo.ImportMessage(context.Background(), sqlite.MessageProjection{
		Message: sqlite.Message{
			MessageID:        msgID,
			ConversationID:   convID,
			AccountID:        accountID,
			RemoteMessageID:  remoteMsgID,
			SenderIdentityID: &senderIdentityID,
			ReceivingAccount: recAcct,
			Direction:        sqlite.MessageDirectionIncoming,
			Body:             body,
			State:            sqlite.MessageStateActive,
			OccurredAtMS:     occurredAtMS,
		},
		Attachments: attachments,
	}); err != nil {
		t.Fatalf("ImportMessage(): %v", err)
	}
	if hasMedia && !mediaUnavailable {
		attRepo, err := sqlite.NewMessageAttachmentRepository(h.v2Store, time.Now)
		if err != nil {
			t.Fatalf("NewMessageAttachmentRepository(): %v", err)
		}
		if err := attRepo.MarkDownloaded(context.Background(), msgID, 0, strings.Repeat("a", 64), 123, "image/png"); err != nil {
			t.Fatalf("MarkDownloaded(): %v", err)
		}
	}
	return convID, msgID
}

func (h *readReceiptWebHarness) postReadReceipts(t *testing.T, convID string, claims ...readReceiptClaim) (int, map[string]any) {
	t.Helper()
	body, _ := json.Marshal(readReceiptRequestPayload{ConversationID: convID, Messages: claims})
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/api/read-receipts", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func TestReadReceiptsSkipsGoogleInStage1AndZeroDataVersionBump(t *testing.T) {
	h := newReadReceiptWebHarness(t)
	ctx := context.Background()

	googleConv, googleMsg := h.seedIncomingMessage(t, "google-primary", "gm-conv-1", "gm-msg-1", "+15559990001", "Hello via SMS", "", 1738960001000, false, false)
	waConv, waMsg := h.seedIncomingMessage(t, "whatsapp-primary", "whatsapp:15559990002@s.whatsapp.net", "wa-msg-1", "+15559990002", "Hello via WA", "15550000001@s.whatsapp.net", 1738960002000, false, false)
	sigConv, sigMsg := h.seedIncomingMessage(t, "signal-primary", "signal:+15559990003", v2keys.SignalIncomingSourceID("signal:+15559990003", "+15559990003", 1738960003000), "+15559990003", "Hello via Signal", "+15551230000", 1738960003000, false, false)

	v2Before, _ := h.v2Probe.Read(ctx)
	legacyBefore, _ := h.legacyProbe.Read(ctx)

	code, payload := h.postReadReceipts(t, googleConv, readReceiptClaim{MessageID: googleMsg, SourceID: "gm-msg-1", TimestampMS: 1738960001000})
	if code != 200 || payload["skipped_platform"] != "sms" || payload["sent"] != float64(0) {
		t.Fatalf("Google POST /api/read-receipts = (%d, %v), want skipped sms", code, payload)
	}
	if len(h.googleAdapter.snapshotCalls()) != 0 {
		t.Fatalf("googleAdapter received %d MarkRead calls, want 0", len(h.googleAdapter.snapshotCalls()))
	}

	code, payload = h.postReadReceipts(t, waConv, readReceiptClaim{MessageID: waMsg, SourceID: "wa-msg-1", TimestampMS: 1738960002000})
	if code != 200 || payload["sent"] != float64(1) {
		t.Fatalf("WhatsApp POST /api/read-receipts = (%d, %v), want sent=1", code, payload)
	}
	code, payload = h.postReadReceipts(t, sigConv, readReceiptClaim{MessageID: sigMsg, TimestampMS: 1738960003000})
	if code != 200 || payload["sent"] != float64(1) {
		t.Fatalf("Signal POST /api/read-receipts = (%d, %v), want sent=1", code, payload)
	}

	// Repeating the same receipt is deduplicated in sidecar store without touching main DBs.
	code, payload = h.postReadReceipts(t, waConv, readReceiptClaim{MessageID: waMsg, SourceID: "wa-msg-1", TimestampMS: 1738960002000})
	if code != 200 || payload["sent"] != float64(0) {
		t.Fatalf("WhatsApp duplicate POST /api/read-receipts = (%d, %v), want sent=0", code, payload)
	}
	if len(h.waAdapter.snapshotCalls()) != 1 || len(h.signalAdapter.snapshotCalls()) != 1 {
		t.Fatalf("calls wa=%d signal=%d, want 1 each", len(h.waAdapter.snapshotCalls()), len(h.signalAdapter.snapshotCalls()))
	}

	v2After, _ := h.v2Probe.Read(ctx)
	legacyAfter, _ := h.legacyProbe.Read(ctx)
	if v2After != v2Before || legacyAfter != legacyBefore {
		t.Fatalf("data_version bumped: v2 %d->%d, legacy %d->%d", v2Before, v2After, legacyBefore, legacyAfter)
	}
}

func TestReadReceiptsRejectsPlaceholdersAndUnrenderedMedia(t *testing.T) {
	h := newReadReceiptWebHarness(t)

	sigConv, sigSticker := h.seedIncomingMessage(t, "signal-primary", "signal:+15559990003", v2keys.SignalIncomingSourceID("signal:+15559990003", "+15559990003", 1738960010000), "+15559990003", "[Sticker]", "+15551230000", 1738960010000, false, false)
	waConv, waDeferredVideo := h.seedIncomingMessage(t, "whatsapp-primary", "whatsapp:15559990002@s.whatsapp.net", "wa-vid-1", "+15559990002", "[Video]", "15550000001@s.whatsapp.net", 1738960011000, true, false)
	_, waUnavailablePhoto := h.seedIncomingMessage(t, "whatsapp-primary", "whatsapp:15559990002@s.whatsapp.net", "wa-photo-gone", "+15559990002", "[Photo]", "15550000001@s.whatsapp.net", 1738960012000, true, true)
	_, waRenderedPhoto := h.seedIncomingMessage(t, "whatsapp-primary", "whatsapp:15559990002@s.whatsapp.net", "wa-photo-ok", "+15559990002", "[Photo]", "15550000001@s.whatsapp.net", 1738960013000, true, false)

	// [Sticker] without media -> 0 sent.
	_, payload := h.postReadReceipts(t, sigConv, readReceiptClaim{MessageID: sigSticker, TimestampMS: 1738960010000, RenderedMedia: true})
	if payload["sent"] != float64(0) {
		t.Fatalf("[Sticker] sent = %v, want 0", payload["sent"])
	}

	// Uncaptioned [Video] not yet loaded/rendered (rendered_media=false) -> 0 sent.
	_, payload = h.postReadReceipts(t, waConv, readReceiptClaim{MessageID: waDeferredVideo, SourceID: "wa-vid-1", TimestampMS: 1738960011000, RenderedMedia: false})
	if payload["sent"] != float64(0) {
		t.Fatalf("deferred [Video] sent = %v, want 0", payload["sent"])
	}

	// Unavailable [Photo] even if client claims rendered_media=true -> 0 sent.
	_, payload = h.postReadReceipts(t, waConv, readReceiptClaim{MessageID: waUnavailablePhoto, SourceID: "wa-photo-gone", TimestampMS: 1738960012000, RenderedMedia: true})
	if payload["sent"] != float64(0) {
		t.Fatalf("unavailable [Photo] sent = %v, want 0", payload["sent"])
	}

	// Rendered [Photo] with valid downloaded attachment -> 1 sent.
	_, payload = h.postReadReceipts(t, waConv, readReceiptClaim{MessageID: waRenderedPhoto, SourceID: "wa-photo-ok", TimestampMS: 1738960013000, RenderedMedia: true})
	if payload["sent"] != float64(1) {
		t.Fatalf("rendered [Photo] sent = %v, want 1", payload["sent"])
	}
}

func TestReadReceiptsEnforcesReceivingAccountAndNonReusableIdentity(t *testing.T) {
	h := newReadReceiptWebHarness(t)

	// Message received under account 1, plus an unattributed legacy message (empty receiving_account).
	waConv, oldAcctMsg := h.seedIncomingMessage(t, "whatsapp-primary", "whatsapp:15559990002@s.whatsapp.net", "wa-old-1", "+15559990002", "From account 1", "15550000001@s.whatsapp.net", 1738960020000, false, false)
	_, unattributedMsg := h.seedIncomingMessage(t, "whatsapp-primary", "whatsapp:15559990002@s.whatsapp.net", "wa-unattr-1", "+15559990002", "Unattributed retained", "", 1738960021000, false, false)

	// Unpair account 1 and re-pair with account 2.
	h.mu.Lock()
	h.activeWA = "15550009999@s.whatsapp.net"
	h.mu.Unlock()

	_, payload := h.postReadReceipts(t, waConv,
		readReceiptClaim{MessageID: oldAcctMsg, SourceID: "wa-old-1", TimestampMS: 1738960020000},
		readReceiptClaim{MessageID: unattributedMsg, SourceID: "wa-unattr-1", TimestampMS: 1738960021000},
	)
	if payload["sent"] != float64(0) || len(h.waAdapter.snapshotCalls()) != 0 {
		t.Fatalf("re-paired account acknowledged old-account messages: %v, calls=%d", payload, len(h.waAdapter.snapshotCalls()))
	}

	// New message received by account 2.
	_, newAcctMsg := h.seedIncomingMessage(t, "whatsapp-primary", "whatsapp:15559990002@s.whatsapp.net", "wa-new-2", "+15559990002", "From account 2", "15550009999@s.whatsapp.net", 1738960022000, false, false)
	// Mismatched timestamp claim (simulating reused message ID / stale client state) must be rejected.
	_, payload = h.postReadReceipts(t, waConv, readReceiptClaim{MessageID: newAcctMsg, SourceID: "wa-new-2", TimestampMS: 1738960022999})
	if payload["sent"] != float64(0) {
		t.Fatalf("mismatched timestamp sent = %v, want 0", payload["sent"])
	}
	// Exact timestamp claim succeeds.
	_, payload = h.postReadReceipts(t, waConv, readReceiptClaim{MessageID: newAcctMsg, SourceID: "wa-new-2", TimestampMS: 1738960022000})
	if payload["sent"] != float64(1) {
		t.Fatalf("matching account + identity sent = %v, want 1", payload["sent"])
	}
}

func TestReadReceiptsOptOutDurabilityCrossTabSSEAndFailClosed(t *testing.T) {
	h := newReadReceiptWebHarness(t)
	waConv, waMsg := h.seedIncomingMessage(t, "whatsapp-primary", "whatsapp:15559990002@s.whatsapp.net", "wa-optout-1", "+15559990002", "Opt out test", "15550000001@s.whatsapp.net", 1738960030000, false, false)

	subID, ch := h.events.Subscribe()
	defer h.events.Unsubscribe(subID)

	// Turning receipts off persists durably and publishes SSE settings event.
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/api/settings", strings.NewReader(`{"send_read_receipts":false}`))
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("POST /api/settings = %d, want 200", rec.Code)
	}
	select {
	case evt := <-ch:
		if evt.Type != EventTypeSettings || evt.SendReadReceipts == nil || *evt.SendReadReceipts {
			t.Fatalf("SSE event = %+v, want settings=false", evt)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for SSE settings event")
	}

	// Reopening the sidecar store confirms durability on disk.
	reopened, err := readreceipts.Open(h.receiptsPath)
	if err != nil {
		t.Fatalf("reopen sidecar: %v", err)
	}
	defer reopened.Close()
	if enabled, err := reopened.SendReadReceiptsEnabled(); err != nil || enabled {
		t.Fatalf("reopened SendReadReceiptsEnabled() = (%v, %v), want (false, nil)", enabled, err)
	}

	// Stale tab calling /api/read-receipts is blocked on the server.
	_, payload := h.postReadReceipts(t, waConv, readReceiptClaim{MessageID: waMsg, SourceID: "wa-optout-1", TimestampMS: 1738960030000})
	if payload["disabled"] != true || payload["sent"] != float64(0) || len(h.waAdapter.snapshotCalls()) != 0 {
		t.Fatalf("stale tab after opt-out: payload=%v calls=%d", payload, len(h.waAdapter.snapshotCalls()))
	}

	// Re-enable, then simulate a persistence failure when turning receipts OFF.
	req = httptest.NewRequest(http.MethodPost, "http://127.0.0.1/api/settings", strings.NewReader(`{"send_read_receipts":true}`))
	rec = httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("POST /api/settings(true) = %d", rec.Code)
	}

	h.receipts.SetBeforeSettingsWriteHookForTest(func(bool) error {
		return errors.New("simulated disk failure")
	})
	req = httptest.NewRequest(http.MethodPost, "http://127.0.0.1/api/settings", strings.NewReader(`{"send_read_receipts":false}`))
	rec = httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	if rec.Code != 500 {
		t.Fatalf("failed opt-out status = %d, want 500", rec.Code)
	}

	// Must fail closed on /api/status and /api/read-receipts!
	statusReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/api/status", nil)
	statusRec := httptest.NewRecorder()
	h.handler.ServeHTTP(statusRec, statusReq)
	var statusPayload map[string]any
	_ = json.Unmarshal(statusRec.Body.Bytes(), &statusPayload)
	if statusPayload["send_read_receipts"] != false {
		t.Fatalf("/api/status after failed opt-out = %v, want send_read_receipts=false", statusPayload["send_read_receipts"])
	}
	_, payload = h.postReadReceipts(t, waConv, readReceiptClaim{MessageID: waMsg, SourceID: "wa-optout-1", TimestampMS: 1738960030000})
	if payload["disabled"] != true || payload["sent"] != float64(0) || len(h.waAdapter.snapshotCalls()) != 0 {
		t.Fatalf("failed opt-out did not fail closed: payload=%v calls=%d", payload, len(h.waAdapter.snapshotCalls()))
	}
}

func TestReadReceiptsCancelsInFlightDispatchOnOptOut(t *testing.T) {
	h := newReadReceiptWebHarness(t)
	waConv, waMsg := h.seedIncomingMessage(t, "whatsapp-primary", "whatsapp:15559990002@s.whatsapp.net", "wa-inflight-1", "+15559990002", "In flight", "15550000001@s.whatsapp.net", 1738960040000, false, false)

	started := make(chan struct{})
	cancelled := make(chan error, 1)
	h.waAdapter.onCall = func(ctx context.Context) error {
		close(started)
		<-ctx.Done()
		cancelled <- ctx.Err()
		return ctx.Err()
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		h.postReadReceipts(t, waConv, readReceiptClaim{MessageID: waMsg, SourceID: "wa-inflight-1", TimestampMS: 1738960040000})
	}()

	<-started
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/api/settings", strings.NewReader(`{"send_read_receipts":false}`))
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("opt-out status = %d", rec.Code)
	}
	select {
	case err := <-cancelled:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("in-flight ctx.Err() = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight MarkRead context was not cancelled by opt-out")
	}
	<-done
}

func TestReadReceiptsRejectsPendingAndExpiredUnavailableV2Attachments(t *testing.T) {
	h := newReadReceiptWebHarness(t)
	ctx := context.Background()

	seedPending := func(remoteID, body, mime string, lastErr *string, updatedAt time.Time) (string, string) {
		convID, _ := h.seedIncomingMessage(t, "whatsapp-primary", "whatsapp:15559990002@s.whatsapp.net", "seed-conv-"+remoteID, "+15559990002", "seed", "15550000001@s.whatsapp.net", updatedAt.UnixMilli()-1000, false, false)
		msgID := v2keys.DeriveID("message", "whatsapp-primary", "whatsapp:15559990002@s.whatsapp.net\x1f"+remoteID)
		senderIdentityID := v2keys.DeriveID("identity", "whatsapp-primary", "whatsapp\x1f+15559990002")
		acct := "15550000001@s.whatsapp.net"
		repo, err := sqlite.NewMessageRepository(h.v2Store, func() time.Time { return updatedAt })
		if err != nil {
			t.Fatalf("NewMessageRepository(): %v", err)
		}
		if err := repo.ImportMessage(ctx, sqlite.MessageProjection{
			Message: sqlite.Message{
				MessageID:        msgID,
				ConversationID:   convID,
				AccountID:        "whatsapp-primary",
				RemoteMessageID:  remoteID,
				SenderIdentityID: &senderIdentityID,
				ReceivingAccount: &acct,
				Direction:        sqlite.MessageDirectionIncoming,
				Body:             body,
				State:            sqlite.MessageStateActive,
				OccurredAtMS:     updatedAt.UnixMilli(),
			},
			Attachments: []sqlite.MessageAttachment{{
				RemoteID:  "att-" + remoteID,
				Ordinal:   0,
				Filename:  "doc.pdf",
				MIME:      mime,
				State:     "pending",
				LastError: lastErr,
			}},
		}); err != nil {
			t.Fatalf("ImportMessage(): %v", err)
		}
		return convID, msgID
	}

	now := time.Now()
	convID, pendingPDF := seedPending("wa-pdf-pending", "[Document]", "application/pdf", nil, now)
	receiveErr := sqlite.ReceiveAttachmentErrorPrefix + "download skipped"
	_, receiveErrPhoto := seedPending("wa-img-rec-err", "[Photo]", "image/png", &receiveErr, now)
	expiredErr := sqlite.UnavailableAttachmentErrorPrefix + "gone"
	_, expiredUnavail := seedPending("wa-img-exp-unavail", "[Photo]", "image/png", &expiredErr, now.Add(-2*time.Hour))

	code, payload := h.postReadReceipts(t, convID,
		readReceiptClaim{MessageID: pendingPDF, SourceID: "wa-pdf-pending", TimestampMS: now.UnixMilli(), RenderedMedia: true},
		readReceiptClaim{MessageID: receiveErrPhoto, SourceID: "wa-img-rec-err", TimestampMS: now.UnixMilli(), RenderedMedia: true},
		readReceiptClaim{MessageID: expiredUnavail, SourceID: "wa-img-exp-unavail", TimestampMS: now.Add(-2 * time.Hour).UnixMilli(), RenderedMedia: true},
	)
	if code != 200 || payload["sent"] != float64(0) || len(h.waAdapter.snapshotCalls()) != 0 {
		t.Fatalf("pending/failed/expired attachments = (%d, %v), calls=%d; want 0 sent", code, payload, len(h.waAdapter.snapshotCalls()))
	}
	if done, _ := payload["done_ids"].([]any); len(done) != 0 {
		t.Fatalf("done_ids = %v, want empty so downloaded media later stays eligible", done)
	}
}

func TestReadReceiptsDoneIDsSkipTransientFailureAndIsolateMixedSignalUnsupported(t *testing.T) {
	h := newReadReceiptWebHarness(t)

	waConv, waMsg := h.seedIncomingMessage(t, "whatsapp-primary", "whatsapp:15559990002@s.whatsapp.net", "wa-transient-1", "+15559990002", "Retry me", "15550000001@s.whatsapp.net", 1738960050000, false, false)

	h.waAdapter.onCall = func(context.Context) error {
		return errors.New("temporary transport failure")
	}
	code, payload := h.postReadReceipts(t, waConv, readReceiptClaim{MessageID: waMsg, SourceID: "wa-transient-1", TimestampMS: 1738960050000})
	if code != 200 || payload["sent"] != float64(0) {
		t.Fatalf("transient failure = (%d, %v), want sent=0", code, payload)
	}
	if done, _ := payload["done_ids"].([]any); len(done) != 0 {
		t.Fatalf("transient failure done_ids = %v, want empty for retry", done)
	}

	h.waAdapter.onCall = nil
	code, payload = h.postReadReceipts(t, waConv, readReceiptClaim{MessageID: waMsg, SourceID: "wa-transient-1", TimestampMS: 1738960050000})
	if code != 200 || payload["sent"] != float64(1) {
		t.Fatalf("retry = (%d, %v), want sent=1", code, payload)
	}
	if done, _ := payload["done_ids"].([]any); len(done) != 1 || done[0] != waMsg {
		t.Fatalf("retry done_ids = %v, want [%q]", done, waMsg)
	}

	// Mixed Signal batch: unsupported missing-edit target alongside valid incoming target
	// from the same sender must still dispatch and record the valid target as sent.
	sigConv, sigUnsupported := h.seedIncomingMessage(t, "signal-primary", "signal:+15559990003", "missing-edit:1738960060000", "+15559990003", "Missing edit", "+15551230000", 1738960060000, false, false)
	validRemote := v2keys.SignalIncomingSourceID("signal:+15559990003", "+15559990003", 1738960061000)
	_, sigValid := h.seedIncomingMessage(t, "signal-primary", "signal:+15559990003", validRemote, "+15559990003", "Valid msg", "+15551230000", 1738960061000, false, false)

	code, payload = h.postReadReceipts(t, sigConv,
		readReceiptClaim{MessageID: sigUnsupported, TimestampMS: 1738960060000},
		readReceiptClaim{MessageID: sigValid, TimestampMS: 1738960061000},
	)
	if code != 200 || payload["sent"] != float64(1) {
		t.Fatalf("mixed Signal batch = (%d, %v), want sent=1", code, payload)
	}
	calls := h.signalAdapter.snapshotCalls()
	if len(calls) != 1 || len(calls[0].Messages) != 1 || calls[0].Messages[0].RemoteID != validRemote {
		t.Fatalf("signalAdapter calls = %+v, want single valid target %q", calls, validRemote)
	}
	if done, _ := payload["done_ids"].([]any); len(done) != 2 {
		t.Fatalf("mixed Signal done_ids = %v, want both IDs marked terminal", done)
	}
}

func TestReadReceiptsConcurrentSettingsPublishMatchesFinalState(t *testing.T) {
	h := newReadReceiptWebHarness(t)
	subID, ch := h.events.Subscribe()
	defer h.events.Unsubscribe(subID)

	disp := newReadReceiptDispatcher(h.legacyStore, APIOptions{
		ReadReceiptsStore: h.receipts,
		Events:            h.events,
	}, zerolog.Nop())

	var wg sync.WaitGroup
	for g := 0; g < 6; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 10; i++ {
				_ = disp.setSendEnabled((id+i)%2 == 0)
			}
		}(g)
	}
	wg.Wait()

	deadline := time.After(2 * time.Second)
	var last *bool
	for {
		select {
		case evt := <-ch:
			if evt.Type == EventTypeSettings && evt.SendReadReceipts != nil {
				v := *evt.SendReadReceipts
				last = &v
			}
		case <-time.After(25 * time.Millisecond):
			if last != nil {
				goto drained
			}
		case <-deadline:
			t.Fatal("timed out waiting for SSE settings events")
		}
	}
drained:
	stored, err := h.receipts.SendReadReceiptsEnabled()
	if err != nil {
		t.Fatalf("SendReadReceiptsEnabled(): %v", err)
	}
	if *last != stored || disp.currentSendEnabled() != stored {
		t.Fatalf("final SSE=%v dispatcher=%v stored=%v; want all identical", *last, disp.currentSendEnabled(), stored)
	}
}

func TestReadReceiptPlaceholdersMatchFrontendJS(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("static", "index.html"))
	if err != nil {
		t.Fatalf("ReadFile(static/index.html): %v", err)
	}
	src := string(raw)

	extractQuoted := func(blockPattern string) []string {
		reBlock := regexp.MustCompile(blockPattern)
		m := reBlock.FindStringSubmatch(src)
		if len(m) < 2 {
			t.Fatalf("pattern %q not found in static/index.html", blockPattern)
		}
		reStr := regexp.MustCompile(`'([^']+)'`)
		matches := reStr.FindAllStringSubmatch(m[1], -1)
		out := make([]string, 0, len(matches))
		for _, item := range matches {
			out = append(out, item[1])
		}
		return out
	}

	jsBodies := extractQuoted(`(?s)const READ_RECEIPT_PLACEHOLDER_BODIES = new Set\(\[(.*?)\]\);`)
	if len(jsBodies) != len(readReceiptPlaceholderBodies) {
		t.Fatalf("JS placeholder bodies count = %d, Go = %d", len(jsBodies), len(readReceiptPlaceholderBodies))
	}
	for _, b := range jsBodies {
		if _, ok := readReceiptPlaceholderBodies[b]; !ok {
			t.Fatalf("JS placeholder body %q missing from Go readReceiptPlaceholderBodies", b)
		}
	}

	jsPrefixes := extractQuoted(`(?s)const READ_RECEIPT_PLACEHOLDER_PREFIXES = \[(.*?)\];`)
	if len(jsPrefixes) != len(readReceiptPlaceholderPrefixes) {
		t.Fatalf("JS placeholder prefixes count = %d, Go = %d", len(jsPrefixes), len(readReceiptPlaceholderPrefixes))
	}
	goPrefixes := make(map[string]struct{}, len(readReceiptPlaceholderPrefixes))
	for _, p := range readReceiptPlaceholderPrefixes {
		goPrefixes[p] = struct{}{}
	}
	for _, p := range jsPrefixes {
		if _, ok := goPrefixes[p]; !ok {
			t.Fatalf("JS placeholder prefix %q missing from Go readReceiptPlaceholderPrefixes", p)
		}
	}
}

func TestReadReceiptsLegacyModeFallbackDispatchAndWhatsAppUnknownSender(t *testing.T) {
	dir := t.TempDir()
	legacyStore, err := db.New(filepath.Join(dir, "messages.db"))
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer legacyStore.Close()

	receiptStore, err := readreceipts.Open(filepath.Join(dir, "read_receipts.sqlite3"))
	if err != nil {
		t.Fatalf("readreceipts.Open(): %v", err)
	}
	defer receiptStore.Close()

	if err := legacyStore.UpsertConversation(&db.Conversation{
		ConversationID: "whatsapp:15559990002@s.whatsapp.net",
		Name:           "WA Peer",
		SourcePlatform: "whatsapp",
	}); err != nil {
		t.Fatalf("UpsertConversation(wa): %v", err)
	}
	if err := legacyStore.UpsertConversation(&db.Conversation{
		ConversationID: "signal:+15559990003",
		Name:           "Signal Peer",
		SourcePlatform: "signal",
	}); err != nil {
		t.Fatalf("UpsertConversation(signal): %v", err)
	}

	if err := legacyStore.UpsertMessage(&db.Message{
		MessageID:        "whatsapp:wa-legacy-1",
		ConversationID:   "whatsapp:15559990002@s.whatsapp.net",
		SenderName:       "WA Peer",
		SenderNumber:     "+15559990002",
		Body:             "Legacy WA",
		TimestampMS:      1738960100000,
		Status:           "delivered",
		SourcePlatform:   "whatsapp",
		SourceID:         "wa-legacy-1",
		ReceivingAccount: "15550000001@s.whatsapp.net",
	}); err != nil {
		t.Fatalf("UpsertMessage(wa-legacy-1): %v", err)
	}
	if err := legacyStore.UpsertMessage(&db.Message{
		MessageID:        "whatsapp:wa-unknown-sender",
		ConversationID:   "whatsapp:15559990002@s.whatsapp.net",
		SenderName:       "WA Peer",
		SenderNumber:     "Me",
		Body:             "Unknown sender",
		TimestampMS:      1738960101000,
		Status:           "delivered",
		SourcePlatform:   "whatsapp",
		SourceID:         "wa-unknown-sender",
		ReceivingAccount: "15550000001@s.whatsapp.net",
	}); err != nil {
		t.Fatalf("UpsertMessage(wa-unknown-sender): %v", err)
	}
	sigSource := v2keys.SignalIncomingSourceID("signal:+15559990003", "+15559990003", 1738960102000)
	if err := legacyStore.UpsertMessage(&db.Message{
		MessageID:        "signal:" + sigSource,
		ConversationID:   "signal:+15559990003",
		SenderName:       "Signal Peer",
		SenderNumber:     "+15559990003",
		Body:             "Legacy Signal",
		TimestampMS:      1738960102000,
		Status:           "delivered",
		SourcePlatform:   "signal",
		SourceID:         sigSource,
		ReceivingAccount: "+15551230000",
	}); err != nil {
		t.Fatalf("UpsertMessage(signal): %v", err)
	}

	var waCalls, sigCalls int
	handler := APIHandlerWithOptions(legacyStore, nil, zerolog.Nop(), nil, APIOptions{
		V2Primary:                false,
		ReadReceiptsStore:        receiptStore,
		WhatsAppReceivingAccount: func() string { return "15550000001@s.whatsapp.net" },
		SignalReceivingAccount:   func() string { return "+15551230000" },
		MarkWhatsAppReadContext: func(_ context.Context, convID string, ids []string, senderID string, _ time.Time) error {
			if senderID == "Me" {
				return whatsapplive.ErrReadReceiptSenderUnknown
			}
			waCalls++
			if convID != "whatsapp:15559990002@s.whatsapp.net" || len(ids) != 1 || ids[0] != "wa-legacy-1" {
				t.Fatalf("MarkWhatsAppReadContext got (%q, %v, %q)", convID, ids, senderID)
			}
			return nil
		},
		MarkSignalReadContext: func(_ context.Context, convID string, targets []signallive.ReadReceiptTarget) error {
			sigCalls++
			if convID != "signal:+15559990003" || len(targets) != 1 || targets[0].RemoteID != sigSource {
				t.Fatalf("MarkSignalReadContext got (%q, %+v)", convID, targets)
			}
			return nil
		},
	})

	post := func(convID string, claims ...readReceiptClaim) (int, map[string]any) {
		body, _ := json.Marshal(readReceiptRequestPayload{ConversationID: convID, Messages: claims})
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/api/read-receipts", bytes.NewReader(body))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}

	code, payload := post("whatsapp:15559990002@s.whatsapp.net",
		readReceiptClaim{MessageID: "whatsapp:wa-legacy-1", SourceID: "wa-legacy-1", TimestampMS: 1738960100000},
		readReceiptClaim{MessageID: "whatsapp:wa-unknown-sender", SourceID: "wa-unknown-sender", TimestampMS: 1738960101000},
	)
	if code != 200 || payload["sent"] != float64(1) || waCalls != 1 {
		t.Fatalf("legacy WA = (%d, %v), waCalls=%d", code, payload, waCalls)
	}
	if done, _ := payload["done_ids"].([]any); len(done) != 2 {
		t.Fatalf("legacy WA done_ids = %v, want 2 (sent + unsupported)", done)
	}
	recorded, err := receiptStore.HasRecorded(readreceipts.Identity{
		Platform:             "whatsapp",
		ReceivingAccount:     "15550000001@s.whatsapp.net",
		RemoteConversationID: "whatsapp:15559990002@s.whatsapp.net",
		RemoteMessageID:      "wa-unknown-sender",
		SenderID:             "Me",
		OccurredAtMS:         1738960101000,
	})
	if err != nil || !recorded {
		t.Fatalf("ErrReadReceiptSenderUnknown recorded = (%v, %v), want (true, nil)", recorded, err)
	}

	code, payload = post("signal:+15559990003",
		readReceiptClaim{MessageID: "signal:" + sigSource, SourceID: sigSource, TimestampMS: 1738960102000},
	)
	if code != 200 || payload["sent"] != float64(1) || sigCalls != 1 {
		t.Fatalf("legacy Signal = (%d, %v), sigCalls=%d", code, payload, sigCalls)
	}
}
