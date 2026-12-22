package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/ingest"
	"github.com/maxghenis/openmessage/internal/media"
	"github.com/maxghenis/openmessage/internal/messaging"
	"github.com/maxghenis/openmessage/internal/storage/blob"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
	"github.com/maxghenis/openmessage/internal/v2keys"
	"github.com/maxghenis/openmessage/internal/v2wire"
)

func TestV1RoutesReturnServiceUnavailableWhenDisabled(t *testing.T) {
	ts := newV1RecorderHarness(t, APIOptions{})

	tests := []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/api/v1/outbox/messages"},
		{http.MethodPost, "/api/v1/outbox/media"},
		{http.MethodPost, "/api/v1/outbox/reactions"},
		{http.MethodGet, "/api/v1/outbox"},
		{http.MethodGet, "/api/v1/outbox/outbox-1"},
		{http.MethodPost, "/api/v1/outbox/outbox-1/cancel"},
		{http.MethodPost, "/api/v1/outbox/outbox-1/retry"},
		{http.MethodPost, "/api/v1/outbox/outbox-1/send-again"},
		{http.MethodPost, "/api/v1/outbox/outbox-1/repair"},
		{http.MethodGet, "/api/v1/outbox/outbox-1/media"},
		{http.MethodGet, "/api/v1/messages/message-1/attachments/0"},
		{http.MethodGet, "/api/v1/not-a-route"},
	}

	for _, test := range tests {
		t.Run(test.method+" "+test.path, func(t *testing.T) {
			req := httptest.NewRequest(test.method, "http://127.0.0.1"+test.path, bytes.NewReader(nil))
			resp := ts.do(t, req)
			defer resp.Body.Close()

			if resp.StatusCode != http.StatusServiceUnavailable {
				body, _ := io.ReadAll(resp.Body)
				t.Fatalf("status = %d, want 503; body=%s", resp.StatusCode, body)
			}
			var payload map[string]string
			if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
				t.Fatal(err)
			}
			if payload["error"] != "v2_send_disabled" {
				t.Fatalf("error = %q, want v2_send_disabled", payload["error"])
			}
		})
	}
}

func TestStatusReportsV2SendAvailability(t *testing.T) {
	tests := []struct {
		name string
		v2   *V2Options
		want bool
	}{
		{name: "disabled", want: false},
		{name: "enabled", v2: &V2Options{}, want: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ts := newV1RecorderHarness(t, APIOptions{V2: test.v2})
			resp := ts.do(t, httptest.NewRequest(http.MethodGet, "http://127.0.0.1/api/status", nil))
			defer resp.Body.Close()

			var payload map[string]any
			if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
				t.Fatal(err)
			}
			if got, ok := payload["v2_send"].(bool); !ok || got != test.want {
				t.Fatalf("v2_send = %#v, want %t", payload["v2_send"], test.want)
			}
		})
	}
}

func TestStatusReportsV2IngestCounters(t *testing.T) {
	tests := []struct {
		name           string
		provider       func() map[string]ingest.CounterSnapshot
		wantEnabled    bool
		wantPerAccount map[string]ingest.CounterSnapshot
	}{
		{
			name:           "disabled",
			wantPerAccount: map[string]ingest.CounterSnapshot{},
		},
		{
			name: "enabled",
			provider: func() map[string]ingest.CounterSnapshot {
				return map[string]ingest.CounterSnapshot{
					"google:primary": {
						Appended:          7,
						DecodedEvents:     6,
						Projected:         5,
						ReactionsApplied:  4,
						ReactionsRemoved:  3,
						ReactionsOrphaned: 2,
						Quarantined:       1,
					},
				}
			},
			wantEnabled: true,
			wantPerAccount: map[string]ingest.CounterSnapshot{
				"google:primary": {
					Appended:          7,
					DecodedEvents:     6,
					Projected:         5,
					ReactionsApplied:  4,
					ReactionsRemoved:  3,
					ReactionsOrphaned: 2,
					Quarantined:       1,
				},
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ts := newV1RecorderHarness(t, APIOptions{V2IngestCounters: test.provider})
			resp := ts.do(t, httptest.NewRequest(http.MethodGet, "http://127.0.0.1/api/status", nil))
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}

			var payload struct {
				V2Ingest struct {
					Enabled    bool                              `json:"enabled"`
					PerAccount map[string]ingest.CounterSnapshot `json:"per_account"`
				} `json:"v2_ingest"`
			}
			if err := json.Unmarshal(body, &payload); err != nil {
				t.Fatal(err)
			}
			if payload.V2Ingest.Enabled != test.wantEnabled {
				t.Fatalf("v2_ingest.enabled = %t, want %t", payload.V2Ingest.Enabled, test.wantEnabled)
			}
			if !reflect.DeepEqual(payload.V2Ingest.PerAccount, test.wantPerAccount) {
				t.Fatalf("v2_ingest.per_account = %#v, want %#v", payload.V2Ingest.PerAccount, test.wantPerAccount)
			}
			if test.wantEnabled {
				assertReactionCounterJSONNames(t, body, "google:primary")
			}
		})
	}
}

func assertReactionCounterJSONNames(t *testing.T, body []byte, accountID string) {
	t.Helper()
	var payload struct {
		V2Ingest struct {
			PerAccount map[string]map[string]json.RawMessage `json:"per_account"`
		} `json:"v2_ingest"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatal(err)
	}
	counters, ok := payload.V2Ingest.PerAccount[accountID]
	if !ok {
		t.Fatalf("v2_ingest.per_account missing %q", accountID)
	}
	for _, key := range []string{"reactions_applied", "reactions_removed", "reactions_orphaned"} {
		if _, ok := counters[key]; !ok {
			t.Errorf("v2_ingest.per_account[%q] missing JSON counter %q", accountID, key)
		}
	}
	if _, ok := counters["reactions_dropped"]; ok {
		t.Errorf("v2_ingest.per_account[%q] retained retired JSON counter %q", accountID, "reactions_dropped")
	}
}

func TestV1SubmitRejectsTooShortScheduleAtHandler(t *testing.T) {
	// The dependencies are deliberately otherwise empty: schedule validation must
	// happen before mirroring or submission and must therefore return 400 rather
	// than dereferencing a v2 dependency.
	ts := newV1RecorderHarness(t, APIOptions{V2: &V2Options{}})
	notBeforeMS := time.Now().Add(time.Second).UnixMilli()
	body := fmt.Sprintf(`{
		"conversation_id":"conversation-1",
		"body":"later",
		"idempotency_key":"schedule-too-soon",
		"not_before_ms":%d
	}`, notBeforeMS)
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/api/v1/outbox/messages", bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	resp := ts.do(t, req)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d, want 400; body=%s", resp.StatusCode, raw)
	}
}

func TestV1SubmitRequiresIdempotencyKeyBeforeMirroring(t *testing.T) {
	ts := newV1RecorderHarness(t, APIOptions{V2: &V2Options{}})
	req := httptest.NewRequest(
		http.MethodPost,
		"http://127.0.0.1/api/v1/outbox/messages",
		bytes.NewBufferString(`{"conversation_id":"conversation-1","body":"hello"}`),
	)
	req.Header.Set("Content-Type", "application/json")
	resp := ts.do(t, req)
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusBadRequest {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d, want 400; body=%s", resp.StatusCode, raw)
	}
	var payload map[string]string
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatal(err)
	}
	if payload["error"] != "idempotency_key is required" {
		t.Fatalf("error = %q, want required-key error", payload["error"])
	}
}

func TestV1SubmitRequiresConversationBeforeMirroring(t *testing.T) {
	ts := newV1RecorderHarness(t, APIOptions{V2: &V2Options{}})
	req := httptest.NewRequest(
		http.MethodPost,
		"http://127.0.0.1/api/v1/outbox/messages",
		bytes.NewBufferString(`{"body":"hello","idempotency_key":"missing-conversation"}`),
	)
	req.Header.Set("Content-Type", "application/json")
	resp := ts.do(t, req)
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusBadRequest {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d, want 400; body=%s", resp.StatusCode, raw)
	}
}

func TestV1ErrorStatusMapping(t *testing.T) {
	tests := []struct {
		name        string
		err         error
		wantStatus  int
		wantMessage string
	}{
		{name: "idempotency conflict", err: messaging.ErrIdempotencyConflict, wantStatus: http.StatusConflict},
		{name: "invalid command", err: messaging.ErrInvalidCommand, wantStatus: http.StatusBadRequest},
		{name: "invalid state", err: messaging.ErrInvalidState, wantStatus: http.StatusConflict},
		{name: "migrated conversation", err: fmt.Errorf("mirror conversation %q: %w", "thread", sqlite.ErrConversationIdentityConflict), wantStatus: http.StatusConflict},
		{name: "platform", err: v2wire.ErrPlatformNotSendable, wantStatus: http.StatusNotImplemented},
		{name: "reply", err: v2wire.ErrReplyTargetUnavailable, wantStatus: http.StatusUnprocessableEntity, wantMessage: "reply_target_unavailable"},
		{name: "reaction", err: fmt.Errorf("%w: no v2 message", v2wire.ErrReactionTargetUnavailable), wantStatus: http.StatusUnprocessableEntity, wantMessage: "reaction_target_unavailable"},
		{name: "media unavailable", err: media.ErrUnavailable, wantStatus: http.StatusServiceUnavailable},
		{name: "not found", err: sqlite.ErrNotFound, wantStatus: http.StatusNotFound, wantMessage: "not found"},
		{name: "too large", err: messaging.ErrTooLarge, wantStatus: http.StatusRequestEntityTooLarge},
		{name: "deadline exceeded", err: context.DeadlineExceeded, wantStatus: http.StatusGatewayTimeout, wantMessage: "request timed out"},
		{name: "canceled", err: context.Canceled, wantStatus: 499, wantMessage: "request canceled"},
		{name: "internal", err: fmt.Errorf("boom"), wantStatus: http.StatusInternalServerError, wantMessage: "internal server error"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			status, message := v1ErrorResponse(test.err)
			if status != test.wantStatus {
				t.Fatalf("status = %d, want %d", status, test.wantStatus)
			}
			if test.wantMessage != "" && message != test.wantMessage {
				t.Fatalf("message = %q, want %q", message, test.wantMessage)
			}
		})
	}
}

func TestLegacyMediaServesV2BlobBeforePlatformDownloader(t *testing.T) {
	blobs, err := blob.New(filepath.Join(t.TempDir(), "blobs"))
	if err != nil {
		t.Fatal(err)
	}
	content := []byte("v2 projected media")
	ref, err := blobs.Put(context.Background(), bytes.NewReader(content), "text/plain", int64(len(content)))
	if err != nil {
		t.Fatal(err)
	}

	downloaderCalled := false
	ts := newV1RecorderHarness(t, APIOptions{
		V2: &V2Options{Blobs: blobs},
		DownloadWhatsAppMedia: func(*db.Message) ([]byte, string, error) {
			downloaderCalled = true
			return nil, "", fmt.Errorf("platform downloader must not be called")
		},
	})
	if err := ts.store.UpsertConversation(&db.Conversation{
		ConversationID: "whatsapp:thread-1",
		SourcePlatform: "whatsapp",
	}); err != nil {
		t.Fatal(err)
	}
	if err := ts.store.UpsertMessage(&db.Message{
		MessageID:      "whatsapp:message-1",
		ConversationID: "whatsapp:thread-1",
		MediaID:        "v2blob:" + ref.Hash,
		MimeType:       "text/plain",
		SourcePlatform: "whatsapp",
		TimestampMS:    1,
	}); err != nil {
		t.Fatal(err)
	}

	resp := ts.do(t, httptest.NewRequest(http.MethodGet, "http://127.0.0.1/api/media/whatsapp:message-1", nil))
	defer resp.Body.Close()
	got, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", resp.StatusCode, got)
	}
	if !bytes.Equal(got, content) {
		t.Fatalf("body = %q, want %q", got, content)
	}
	if downloaderCalled {
		t.Fatal("WhatsApp downloader was called for v2blob media")
	}
}

func TestMarkReadBestEffortWritesV2Cursor(t *testing.T) {
	v2Store, err := sqlite.Open(filepath.Join(t.TempDir(), "v2.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = v2Store.Close() })

	ts := newV1RecorderHarness(t, APIOptions{V2: &V2Options{V2Store: v2Store}})
	if err := ts.store.UpsertConversation(&db.Conversation{
		ConversationID: "google-thread-1",
		Name:           "Alice",
		SourcePlatform: "sms",
		UnreadCount:    3,
	}); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/api/mark-read", bytes.NewBufferString(`{"conversation_id":"google-thread-1"}`))
	req.Header.Set("Content-Type", "application/json")
	resp := ts.do(t, req)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d, want 200; body=%s", resp.StatusCode, raw)
	}

	cursor, err := v2Store.GetReadCursor("local-primary:google-primary", "google-thread-1")
	if err != nil {
		t.Fatal(err)
	}
	if cursor.AccountID != "google-primary" || cursor.LastReadMessageID != nil {
		t.Fatalf("cursor = %+v, want google account with nil message ref", cursor)
	}
	if cursor.LastReadAtMS <= 0 || cursor.UpdatedAtMS <= 0 {
		t.Fatalf("cursor timestamps = %+v, want positive", cursor)
	}
}

// The older store and its v2 mirror follow the time the page has shown. The
// chat's newest message is at 1_700_000_002_000.
func TestMarkReadOnLegacyPrimaryStopsAtTheTimeShown(t *testing.T) {
	const newestMS = 1_700_000_002_000
	v2Store, err := sqlite.Open(filepath.Join(t.TempDir(), "v2.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = v2Store.Close() })
	ts := newV1RecorderHarness(t, APIOptions{V2: &V2Options{V2Store: v2Store}})
	if err := ts.store.UpsertConversation(&db.Conversation{
		ConversationID: "google-thread-1", Name: "Alice", SourcePlatform: "sms", UnreadCount: 3,
	}); err != nil {
		t.Fatal(err)
	}
	if err := ts.store.UpsertMessage(&db.Message{
		MessageID: "m-1", ConversationID: "google-thread-1", Body: "hello", TimestampMS: newestMS, SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}
	startMS := time.Now().UnixMilli()
	for _, step := range []struct {
		upToMS int64
		unread int
	}{{0, 3}, {newestMS - 1, 3}, {newestMS, 0}, {math.MaxInt64, 0}} {
		code, answer := postJSONTo(t, ts.handler, "/api/mark-read", fmt.Sprintf(`{"conversation_id":"google-thread-1","up_to_ms":%d}`, step.upToMS))
		if code != http.StatusOK {
			t.Fatalf("answer = %d %v, want 200", code, answer)
		}
		if conversation, err := ts.store.GetConversation("google-thread-1"); err != nil || conversation.UnreadCount != step.unread {
			t.Fatalf("read up to %d: %+v, %v; want %d unread", step.upToMS, conversation, err, step.unread)
		}
		cursor, err := v2Store.GetReadCursor("local-primary:google-primary", "google-thread-1")
		switch step.upToMS {
		case 0:
			if !errors.Is(err, sqlite.ErrNotFound) {
				t.Fatalf("cursor with no message shown = %+v, %v; want none", cursor, err)
			}
		case math.MaxInt64:
			if err != nil || cursor.LastReadAtMS < startMS || cursor.LastReadAtMS > time.Now().UnixMilli() {
				t.Fatalf("cursor for a time to come = %+v, %v; want the time of the request", cursor, err)
			}
		default:
			if err != nil || cursor.LastReadAtMS != step.upToMS {
				t.Fatalf("cursor = %+v, %v; want %d", cursor, err, step.upToMS)
			}
		}
	}
}

// TestMarkReadMirrorsOntoMigratedLocalDevice covers a legacy-primary daemon
// with v2 send on a migrated store: the account's current local device has a
// derived ID, and devices_current_local_uq rejected the mirror's attempt to
// add "local-primary:<account>" next to it, so no cursor was written.
func TestMarkReadMirrorsOntoMigratedLocalDevice(t *testing.T) {
	v2Store, err := sqlite.Open(filepath.Join(t.TempDir(), "v2.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = v2Store.Close() })
	const migratedDeviceID = "9bcc134365b6f21de496ec1693b68421"
	account := sqlite.Account{
		AccountID: "google-primary", BridgeKey: "google_messages", DisplayName: "Google Messages",
		Mode: sqlite.AccountModeLive, Enabled: true, ConfigJSON: "{}",
		CreatedAtMS: 1_700_000_000_000, UpdatedAtMS: 1_700_000_000_000,
	}
	if err := v2Store.UpsertAccount(account); err != nil {
		t.Fatal(err)
	}
	if err := v2Store.UpsertDevice(sqlite.Device{
		DeviceID: migratedDeviceID, AccountID: "google-primary",
		Kind: sqlite.DeviceKindLocalInstallation, DisplayName: "OpenMessage",
		State: sqlite.DeviceStateActive, IsCurrent: true,
		CreatedAtMS: 1_700_000_000_000, UpdatedAtMS: 1_700_000_000_000,
	}); err != nil {
		t.Fatal(err)
	}

	ts := newV1RecorderHarness(t, APIOptions{V2: &V2Options{V2Store: v2Store}})
	if err := ts.store.UpsertConversation(&db.Conversation{
		ConversationID: "google-thread-1",
		Name:           "Alice",
		SourcePlatform: "sms",
		UnreadCount:    3,
	}); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/api/mark-read", bytes.NewBufferString(`{"conversation_id":"google-thread-1"}`))
	req.Header.Set("Content-Type", "application/json")
	resp := ts.do(t, req)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d, want 200; body=%s", resp.StatusCode, raw)
	}

	cursor, err := v2Store.GetReadCursor(migratedDeviceID, "google-thread-1")
	if err != nil {
		t.Fatalf("GetReadCursor(migrated device): %v", err)
	}
	if cursor.AccountID != "google-primary" || cursor.LastReadAtMS <= 0 {
		t.Fatalf("cursor = %+v, want google account read cursor", cursor)
	}
	devices, err := v2Store.ListDevices("google-primary")
	if err != nil {
		t.Fatal(err)
	}
	if len(devices) != 1 || devices[0].DeviceID != migratedDeviceID {
		t.Fatalf("devices = %+v, want only the migrated device", devices)
	}
	if got, err := v2Store.GetAccount("google-primary"); err != nil || !reflect.DeepEqual(got, account) {
		t.Fatalf("account = %+v, %v; want unchanged %+v", got, err, account)
	}
}

func TestV1OutboxSendAdoptsMigratedThreadInsteadOfReturning409(t *testing.T) {
	h := newA3Harness(t, false)
	const migratedLegacyID = a3GoogleConversationID
	if err := h.legacy.UpsertConversation(&db.Conversation{
		ConversationID: migratedLegacyID,
		Name:           "Alice",
		Participants:   `[{"name":"Alice","number":"+15550001111"}]`,
		SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}
	migratedV2ID := v2keys.DeriveID("conversation", "google-primary", migratedLegacyID)
	if _, err := h.v2.EnsureAccount(sqlite.Account{
		AccountID: "google-primary", BridgeKey: "google_messages", DisplayName: "Google Messages",
		Mode: sqlite.AccountModeLive, Enabled: true, ConfigJSON: "{}",
		CreatedAtMS: 1_700_000_000_000, UpdatedAtMS: 1_700_000_000_000,
	}); err != nil {
		t.Fatal(err)
	}
	if err := h.v2.UpsertConversation(sqlite.Conversation{
		ConversationID: migratedV2ID, AccountID: "google-primary", RemoteConversationID: migratedLegacyID,
		Kind: sqlite.ConversationKindDirect, Title: "Migrated Google Thread",
		NotificationMode: sqlite.NotificationModeAll, MetadataJSON: "{}",
		CreatedAtMS: 1_700_000_000_000, UpdatedAtMS: 1_700_000_000_000,
	}); err != nil {
		t.Fatal(err)
	}
	// Before a peer roster is present, sending to an adopted Google thread returns 409.
	emptyRosterResp := h.postTextToConversation(t, migratedLegacyID, "migrated-http-empty-roster", "must refuse blind")
	assertA3Status(t, emptyRosterResp, http.StatusConflict)

	const peerID = "identity-migrated-google-peer"
	if err := h.v2.UpsertIdentity(sqlite.Identity{
		IdentityID: peerID, AccountID: "google-primary", Kind: sqlite.IdentityKind("phone"),
		CanonicalValue: "+15550001111", RawValue: "+15550001111", DisplayName: "Alice",
		MetadataJSON: "{}", CreatedAtMS: 1_700_000_000_000, UpdatedAtMS: 1_700_000_000_000,
	}); err != nil {
		t.Fatal(err)
	}
	if err := h.v2.ReplaceConversationParticipants(migratedV2ID, []sqlite.ConversationParticipant{{
		AccountID: "google-primary", ConversationID: migratedV2ID, IdentityID: peerID,
		Role: sqlite.ParticipantRoleMember, DisplayName: "Alice", IsActive: true,
	}}); err != nil {
		t.Fatal(err)
	}

	resp := h.postTextToConversation(t, migratedLegacyID, "migrated-http-send-1", "hello migrated")
	assertA3Status(t, resp, http.StatusOK)
	submission := decodeA3JSON[v1SubmissionResponse](t, resp.body)
	if submission.OutboxID == "" || submission.LocalMessageID == "" {
		t.Fatalf("submission = %+v, want non-empty outbox_id and local_message_id", submission)
	}
	repo, err := sqlite.NewMessageRepository(h.v2, time.Now)
	if err != nil {
		t.Fatalf("NewMessageRepository(): %v", err)
	}
	queued, err := repo.GetMessage(context.Background(), submission.LocalMessageID)
	if err != nil || queued.ConversationID != migratedV2ID {
		t.Fatalf("queued v2 message = %+v, %v; want adopted conversation_id %q", queued, err, migratedV2ID)
	}

	// Filtering pending sends by the original legacy conversation_id must find the adopted intent.
	pendingResp := h.request(t, http.MethodGet, "/api/v1/outbox?conversation_id="+migratedLegacyID, "", nil)
	assertA3Status(t, pendingResp, http.StatusOK)
	pending := decodeA3JSON[[]v1PendingResponse](t, pendingResp.body)
	if len(pending) != 1 || pending[0].OutboxID != submission.OutboxID {
		t.Fatalf("GET /api/v1/outbox?conversation_id=%s = %+v, want [%q]", migratedLegacyID, pending, submission.OutboxID)
	}

	// Temporary legacy roster loss (Participants: []) must NOT hide the already-queued
	// pending send from /api/v1/outbox, while still rejecting new sends (409).
	if err := h.legacy.UpsertConversation(&db.Conversation{
		ConversationID: migratedLegacyID, Name: "Migrated Alice", Participants: `[]`,
		LastMessageTS: 1_700_000_000_500, SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}
	pendingWhileEmptyResp := h.request(t, http.MethodGet, "/api/v1/outbox?conversation_id="+migratedLegacyID, "", nil)
	assertA3Status(t, pendingWhileEmptyResp, http.StatusOK)
	pendingWhileEmpty := decodeA3JSON[[]v1PendingResponse](t, pendingWhileEmptyResp.body)
	if len(pendingWhileEmpty) != 1 || pendingWhileEmpty[0].OutboxID != submission.OutboxID {
		t.Fatalf("GET /api/v1/outbox while roster empty = %+v, want [%q]", pendingWhileEmpty, submission.OutboxID)
	}
	assertA3Status(t, h.postTextToConversation(t, migratedLegacyID, "migrated-http-send-empty-after-enqueue", "must still refuse write"), http.StatusConflict)

	// Replacement recipient (Bob) must still reject read adoption so Alice's pending
	// send is never surfaced under Bob's reused legacy conversation_id — even when
	// Bob's roster also contains an unkeyable participant, a JSON type mismatch,
	// or malformed JSON.
	for _, participantsJSON := range []string{
		`[{"name":"Bob","number":"+15550009999"}]`,
		`[{"number":"+15550009999"},{"name":"Unknown"}]`,
		`[{"number":"+15550009999"},{"id":7}]`,
		`[{"number":"+15550009999","id":7}]`,
		`not-valid-json`,
	} {
		if err := h.legacy.UpsertConversation(&db.Conversation{
			ConversationID: migratedLegacyID, Name: "Migrated Bob",
			Participants:  participantsJSON,
			LastMessageTS: 1_700_000_001_000, SourcePlatform: "sms",
		}); err != nil {
			t.Fatal(err)
		}
		pendingMismatchResp := h.request(t, http.MethodGet, "/api/v1/outbox?conversation_id="+migratedLegacyID, "", nil)
		assertA3Status(t, pendingMismatchResp, http.StatusOK)
		pendingMismatch := decodeA3JSON[[]v1PendingResponse](t, pendingMismatchResp.body)
		if len(pendingMismatch) != 0 {
			t.Fatalf("GET /api/v1/outbox for participants %s = %+v, want empty", participantsJSON, pendingMismatch)
		}
	}

	// Restore Alice's roster, enqueue a second snapshot-bearing send, PLUS two
	// historical snapshot-free (pre-0014) sends (uncertain and store_failed),
	// PLUS 505 earlier uncertain Alice rows (>500 maxListPending) to prove:
	// (1) neither snapshot-bearing nor historical snapshot-free Alice uncertain /
	//     store_failed sends leak after BOTH legacy and v2 move to Bob, and
	// (2) keyset pagination past >500 filtered-out rows still surfaces Bob's
	//     newly queued send even with limit=1.
	if err := h.legacy.UpsertConversation(&db.Conversation{
		ConversationID: migratedLegacyID, Name: "Migrated Alice",
		Participants:  `[{"name":"Alice","number":"+15550001111"}]`,
		LastMessageTS: 1_700_000_001_500, SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}
	secondAliceResp := h.postTextToConversation(t, migratedLegacyID, "migrated-http-send-2", "second alice secret")
	assertA3Status(t, secondAliceResp, http.StatusOK)
	secondAliceSub := decodeA3JSON[v1SubmissionResponse](t, secondAliceResp.body)

	// Seed two historical snapshot-free (ExpectedTarget == nil) rows directly on migratedV2ID.
	histUncertainSub, err := h.service.SendText(context.Background(), messaging.SendTextCommand{
		CommonCommand: messaging.CommonCommand{
			AccountID:      "google-primary",
			ConversationID: migratedV2ID,
			IdempotencyKey: "migrated-hist-uncertain",
		},
		Body: "historical alice uncertain",
	})
	if err != nil {
		t.Fatalf("SendText(hist uncertain): %v", err)
	}
	histStoreFailedSub, err := h.service.SendText(context.Background(), messaging.SendTextCommand{
		CommonCommand: messaging.CommonCommand{
			AccountID:      "google-primary",
			ConversationID: migratedV2ID,
			IdempotencyKey: "migrated-hist-store-failed",
		},
		Body: "historical alice store_failed",
	})
	if err != nil {
		t.Fatalf("SendText(hist store_failed): %v", err)
	}

	// Seed 505 additional historical snapshot-free rows so >500 filtered-out rows
	// precede Bob's send in ListPending order.
	const extraFilteredRows = 505
	for i := range extraFilteredRows {
		if _, err := h.service.SendText(context.Background(), messaging.SendTextCommand{
			CommonCommand: messaging.CommonCommand{
				AccountID:      "google-primary",
				ConversationID: migratedV2ID,
				IdempotencyKey: fmt.Sprintf("migrated-hist-bulk-%04d", i),
			},
			Body: fmt.Sprintf("historical alice bulk %d", i),
		}); err != nil {
			t.Fatalf("SendText(hist bulk %d): %v", i, err)
		}
	}

	outboxRepo, err := sqlite.NewOutboxRepository(h.v2, time.Now)
	if err != nil {
		t.Fatalf("NewOutboxRepository(): %v", err)
	}
	leased, err := outboxRepo.LeaseDue(context.Background(), sqlite.LeaseRequest{
		Owner: "test-worker", Limit: extraFilteredRows + 10, Duration: time.Minute, Now: time.Now(),
	})
	if err != nil || len(leased) != extraFilteredRows+4 {
		t.Fatalf("LeaseDue(alice sends) = (%d leases, %v), want %d", len(leased), err, extraFilteredRows+4)
	}
	for i, lease := range leased {
		if err := outboxRepo.MarkTransportCalled(context.Background(), sqlite.Attempt{
			OutboxID:                     lease.OutboxID,
			LeaseToken:                   *lease.LeaseToken,
			AttemptToken:                 fmt.Sprintf("att-alice-%d", i),
			StartedAt:                    time.Now(),
			ExpectedRemoteConversationID: migratedLegacyID,
		}); err != nil {
			t.Fatalf("MarkTransportCalled(%s): %v", lease.OutboxID, err)
		}
		switch lease.OutboxID {
		case secondAliceSub.OutboxID:
			if err := outboxRepo.MarkStoreFailed(context.Background(), lease.OutboxID, *lease.LeaseToken, "gm-sf-alice", "store write error"); err != nil {
				t.Fatalf("MarkStoreFailed(%s): %v", lease.OutboxID, err)
			}
		case histStoreFailedSub.OutboxID:
			if err := outboxRepo.MarkStoreFailed(context.Background(), lease.OutboxID, *lease.LeaseToken, "gm-sf-hist", "store write error"); err != nil {
				t.Fatalf("MarkStoreFailed(hist %s): %v", lease.OutboxID, err)
			}
		default:
			_ = histUncertainSub
			if err := outboxRepo.MarkUncertain(context.Background(), lease.OutboxID, *lease.LeaseToken, "transient", "send_text", "network lost"); err != nil {
				t.Fatalf("MarkUncertain(%s): %v", lease.OutboxID, err)
			}
		}
	}

	// Move BOTH stores to Bob through an intermediate empty roster.
	if err := h.legacy.UpsertConversation(&db.Conversation{
		ConversationID: migratedLegacyID, Name: "Migrated Empty", Participants: `[]`,
		LastMessageTS: 1_700_000_002_000, SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}
	const bobPeerID = "identity-migrated-google-bob"
	if err := h.v2.UpsertIdentity(sqlite.Identity{
		IdentityID: bobPeerID, AccountID: "google-primary", Kind: sqlite.IdentityKind("phone"),
		CanonicalValue: "+15550009999", RawValue: "+15550009999", DisplayName: "Bob",
		MetadataJSON: "{}", CreatedAtMS: 1_700_000_002_000, UpdatedAtMS: 1_700_000_002_000,
	}); err != nil {
		t.Fatal(err)
	}
	if err := h.v2.ReplaceConversationParticipants(migratedV2ID, []sqlite.ConversationParticipant{{
		AccountID: "google-primary", ConversationID: migratedV2ID, IdentityID: bobPeerID,
		Role: sqlite.ParticipantRoleMember, DisplayName: "Bob", IsActive: true,
	}}); err != nil {
		t.Fatal(err)
	}
	if err := h.legacy.UpsertConversation(&db.Conversation{
		ConversationID: migratedLegacyID, Name: "Migrated Bob",
		Participants:  `[{"name":"Bob","number":"+15550009999"}]`,
		LastMessageTS: 1_700_000_002_500, SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}

	// None of Alice's snapshot-bearing or historical snapshot-free uncertain/store_failed
	// rows may appear for Bob.
	bobEmptyPendingResp := h.request(t, http.MethodGet, "/api/v1/outbox?conversation_id="+migratedLegacyID, "", nil)
	assertA3Status(t, bobEmptyPendingResp, http.StatusOK)
	if bobPending := decodeA3JSON[[]v1PendingResponse](t, bobEmptyPendingResp.body); len(bobPending) != 0 {
		t.Fatalf("GET /api/v1/outbox after both stores moved to Bob = %+v, want empty (Alice uncertain/store_failed/historical must not leak)", bobPending)
	}

	// Ensure Bob's send sorts strictly after all 505+ earlier Alice rows, then
	// verify limit=1 paginates past all >500 filtered-out rows and returns Bob's send.
	time.Sleep(2 * time.Millisecond)
	bobSendResp := h.postTextToConversation(t, migratedLegacyID, "migrated-http-send-bob-1", "hello bob")
	assertA3Status(t, bobSendResp, http.StatusOK)
	bobSub := decodeA3JSON[v1SubmissionResponse](t, bobSendResp.body)
	bobLimitedResp := h.request(t, http.MethodGet, "/api/v1/outbox?conversation_id="+migratedLegacyID+"&limit=1", "", nil)
	assertA3Status(t, bobLimitedResp, http.StatusOK)
	bobLimited := decodeA3JSON[[]v1PendingResponse](t, bobLimitedResp.body)
	if len(bobLimited) != 1 || bobLimited[0].OutboxID != bobSub.OutboxID {
		t.Fatalf("GET /api/v1/outbox?conversation_id=%s&limit=1 = %+v, want [%q]", migratedLegacyID, bobLimited, bobSub.OutboxID)
	}

	// Introducing a shadowing legacy conversation literally named migratedV2ID
	// (whether on sms or on an unsupported platform like imessage/gchat) must
	// return empty (conflict) rather than bypassing filtering to leak pending rows.
	for _, shadowPlatform := range []string{"sms", "imessage", "gchat"} {
		if err := h.legacy.UpsertConversation(&db.Conversation{
			ConversationID: migratedV2ID, Name: "Shadow Hash Thread",
			Participants:  `[{"name":"Shadow","number":"+15550008888"}]`,
			LastMessageTS: 1_700_000_003_000, SourcePlatform: shadowPlatform,
		}); err != nil {
			t.Fatal(err)
		}
		shadowResp := h.request(t, http.MethodGet, "/api/v1/outbox?conversation_id="+migratedV2ID, "", nil)
		assertA3Status(t, shadowResp, http.StatusOK)
		if shadowPending := decodeA3JSON[[]v1PendingResponse](t, shadowResp.body); len(shadowPending) != 0 {
			t.Fatalf("GET /api/v1/outbox?conversation_id=%s (shadowing %s hash) = %+v, want empty", migratedV2ID, shadowPlatform, shadowPending)
		}
	}
}

// TestMarkReadSkipsLegacyMirrorOnV2Primary pins that a v2-primary daemon does
// not run the legacy mirror: it would resolve the id against the legacy store
// and, for a thread the v2 store lacks, add a legacy-keyed conversation (and
// the account and device rows around it) to the primary store.
func TestMarkReadSkipsLegacyMirrorOnV2Primary(t *testing.T) {
	v2Store, err := sqlite.Open(filepath.Join(t.TempDir(), "v2.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = v2Store.Close() })

	ts := newV1RecorderHarness(t, APIOptions{V2Primary: true, V2: &V2Options{V2Store: v2Store}})
	if err := ts.store.UpsertConversation(&db.Conversation{
		ConversationID: "google-thread-1",
		Name:           "Alice",
		SourcePlatform: "sms",
		UnreadCount:    3,
	}); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/api/mark-read", bytes.NewBufferString(`{"conversation_id":"google-thread-1"}`))
	req.Header.Set("Content-Type", "application/json")
	resp := ts.do(t, req)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d, want 200; body=%s", resp.StatusCode, raw)
	}

	accounts, err := v2Store.ListAccounts()
	if err != nil {
		t.Fatal(err)
	}
	if len(accounts) != 0 {
		t.Fatalf("v2 accounts = %+v, want none: the legacy mirror ran on a v2-primary daemon", accounts)
	}
	if _, err := v2Store.GetConversation("google-thread-1"); !errors.Is(err, sqlite.ErrNotFound) {
		t.Fatalf("GetConversation(legacy id) error = %v, want ErrNotFound", err)
	}
}

func TestMarkReadV2FailureDoesNotFailLegacyResponse(t *testing.T) {
	// A nonnil V2 option with no store simulates a local v2 write failure. The
	// legacy unread-count mutation remains authoritative for this response.
	ts := newV1RecorderHarness(t, APIOptions{V2: &V2Options{}})
	if err := ts.store.UpsertConversation(&db.Conversation{
		ConversationID: "google-thread-v2-failure",
		SourcePlatform: "sms",
		UnreadCount:    2,
	}); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/api/mark-read", bytes.NewBufferString(`{"conversation_id":"google-thread-v2-failure"}`))
	req.Header.Set("Content-Type", "application/json")
	resp := ts.do(t, req)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d, want 200; body=%s", resp.StatusCode, raw)
	}
	conversation, err := ts.store.GetConversation("google-thread-v2-failure")
	if err != nil {
		t.Fatal(err)
	}
	if conversation.UnreadCount != 0 {
		t.Fatalf("legacy unread count = %d, want 0", conversation.UnreadCount)
	}
}

type v1RecorderHarness struct {
	store   *db.Store
	handler http.Handler
}

func newV1RecorderHarness(t *testing.T, opts APIOptions) *v1RecorderHarness {
	t.Helper()
	store, err := db.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return &v1RecorderHarness{
		store:   store,
		handler: APIHandlerWithOptions(store, nil, zerolog.Nop(), nil, opts),
	}
}

func (h *v1RecorderHarness) do(t *testing.T, request *http.Request) *http.Response {
	t.Helper()
	recorder := httptest.NewRecorder()
	h.handler.ServeHTTP(recorder, request)
	return recorder.Result()
}

func TestStatusReportsV2DispatchHealth(t *testing.T) {
	h := newA3Harness(t, true)
	response := h.request(t, http.MethodGet, "/api/status", "", nil)
	assertA3Status(t, response, http.StatusOK)

	var payload map[string]json.RawMessage
	if err := json.Unmarshal(response.body, &payload); err != nil {
		t.Fatal(err)
	}
	raw, ok := payload["v2_dispatch"]
	if !ok {
		t.Fatalf("status has no v2_dispatch: %s", response.body)
	}
	var health map[string]any
	if err := json.Unmarshal(raw, &health); err != nil {
		t.Fatal(err)
	}
	if health["abandoned_calls"] != float64(0) || health["abandoned_still_running"] != float64(0) {
		t.Fatalf("v2_dispatch = %s, want zero abandoned calls", raw)
	}
	if _, inFlight := health["in_flight"]; inFlight {
		t.Fatalf("v2_dispatch = %s, want no in-flight call while idle", raw)
	}
	if health["failed_passes"] != float64(0) || health["consecutive_failed_passes"] != float64(0) {
		t.Fatalf("v2_dispatch = %s, want zero failed passes", raw)
	}
	if _, failed := health["last_failed_pass"]; failed {
		t.Fatalf("v2_dispatch = %s, want no last failed pass", raw)
	}
	if health["failed_leases"] != float64(0) {
		t.Fatalf("v2_dispatch = %s, want zero failed leases", raw)
	}
	if _, failed := health["last_failed_lease"]; failed {
		t.Fatalf("v2_dispatch = %s, want no last failed lease", raw)
	}
	if health["failed_recoveries"] != float64(0) {
		t.Fatalf("v2_dispatch = %s, want zero failed recoveries", raw)
	}
	if _, failed := health["last_failed_recovery"]; failed {
		t.Fatalf("v2_dispatch = %s, want no last failed recovery", raw)
	}

	disabled := newV1RecorderHarness(t, APIOptions{})
	resp := disabled.do(t, httptest.NewRequest(http.MethodGet, "http://127.0.0.1/api/status", nil))
	defer resp.Body.Close()
	var legacyPayload map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&legacyPayload); err != nil {
		t.Fatal(err)
	}
	if _, present := legacyPayload["v2_dispatch"]; present {
		t.Fatalf("status without the v2 send stack reports v2_dispatch: %#v", legacyPayload["v2_dispatch"])
	}
}

func TestSubmitMediaRefusesSimultaneousGoogleRosterSwapAfterPreflight(t *testing.T) {
	h := newA3Harness(t, true)
	const legacyID = "google-http-media-swap-group"
	groupV2ID := v2keys.DeriveID("conversation", "google-primary", legacyID)
	const ts = int64(1_700_000_000_000)

	if err := h.v2.UpsertAccount(sqlite.Account{
		AccountID: "google-primary", BridgeKey: "google_messages", DisplayName: "Google Messages",
		Mode: sqlite.AccountModeLive, Enabled: true, ConfigJSON: "{}",
		CreatedAtMS: ts, UpdatedAtMS: ts,
	}); err != nil {
		t.Fatal(err)
	}
	if err := h.legacy.UpsertConversation(&db.Conversation{
		ConversationID: legacyID,
		Name:           "Alice and Carol",
		IsGroup:        true,
		Participants:   `[{"name":"Alice","number":"+15550001111"},{"name":"Carol","number":"+15550003333"}]`,
		LastMessageTS:  ts,
		SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}
	if err := h.v2.UpsertConversation(sqlite.Conversation{
		ConversationID:       groupV2ID,
		AccountID:            "google-primary",
		RemoteConversationID: legacyID,
		Kind:                 sqlite.ConversationKindGroup,
		Title:                "Alice and Carol",
		NotificationMode:     sqlite.NotificationModeAll,
		MetadataJSON:         "{}",
		CreatedAtMS:          ts,
		UpdatedAtMS:          ts,
	}); err != nil {
		t.Fatal(err)
	}
	aliceID := v2keys.DeriveID("identity", "google-primary", "e164\x1f+15550001111")
	bobID := v2keys.DeriveID("identity", "google-primary", "e164\x1f+15550002222")
	carolID := v2keys.DeriveID("identity", "google-primary", "e164\x1f+15550003333")
	for _, id := range []sqlite.Identity{
		{IdentityID: aliceID, AccountID: "google-primary", Kind: sqlite.IdentityKind("e164"), CanonicalValue: "+15550001111", RawValue: "+15550001111", DisplayName: "Alice", MetadataJSON: "{}", CreatedAtMS: ts, UpdatedAtMS: ts},
		{IdentityID: bobID, AccountID: "google-primary", Kind: sqlite.IdentityKind("e164"), CanonicalValue: "+15550002222", RawValue: "+15550002222", DisplayName: "Bob", MetadataJSON: "{}", CreatedAtMS: ts, UpdatedAtMS: ts},
		{IdentityID: carolID, AccountID: "google-primary", Kind: sqlite.IdentityKind("e164"), CanonicalValue: "+15550003333", RawValue: "+15550003333", DisplayName: "Carol", MetadataJSON: "{}", CreatedAtMS: ts, UpdatedAtMS: ts},
	} {
		if err := h.v2.UpsertIdentity(id); err != nil {
			t.Fatal(err)
		}
	}
	if err := h.v2.ReplaceConversationParticipants(groupV2ID, []sqlite.ConversationParticipant{
		{AccountID: "google-primary", ConversationID: groupV2ID, IdentityID: aliceID, Role: sqlite.ParticipantRoleMember, DisplayName: "Alice", IsActive: true},
		{AccountID: "google-primary", ConversationID: groupV2ID, IdentityID: carolID, Role: sqlite.ParticipantRoleMember, DisplayName: "Carol", IsActive: true},
	}); err != nil {
		t.Fatal(err)
	}

	swapped := false
	afterMediaPreflightHook = func(convID string) {
		if convID != legacyID || swapped {
			return
		}
		swapped = true
		if err := h.legacy.UpsertConversation(&db.Conversation{
			ConversationID: legacyID,
			Name:           "Alice and Bob",
			IsGroup:        true,
			Participants:   `[{"name":"Alice","number":"+15550001111"},{"name":"Bob","number":"+15550002222"}]`,
			LastMessageTS:  ts + 1_000,
			SourcePlatform: "sms",
		}); err != nil {
			t.Errorf("hook legacy.UpsertConversation(swap): %v", err)
		}
		if err := h.v2.ReplaceConversationParticipants(groupV2ID, []sqlite.ConversationParticipant{
			{AccountID: "google-primary", ConversationID: groupV2ID, IdentityID: aliceID, Role: sqlite.ParticipantRoleMember, DisplayName: "Alice", IsActive: true},
			{AccountID: "google-primary", ConversationID: groupV2ID, IdentityID: bobID, Role: sqlite.ParticipantRoleMember, DisplayName: "Bob", IsActive: true},
		}); err != nil {
			t.Errorf("hook v2.ReplaceConversationParticipants(swap): %v", err)
		}
	}
	t.Cleanup(func() { afterMediaPreflightHook = nil })

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	if err := mw.WriteField("conversation_id", legacyID); err != nil {
		t.Fatal(err)
	}
	if err := mw.WriteField("idempotency_key", "http-media-preflight-swap-key"); err != nil {
		t.Fatal(err)
	}
	part, err := mw.CreateFormFile("file", "photo.png")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write([]byte("\x89PNG\r\n\x1a\nfake")); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}

	resp := h.request(t, http.MethodPost, "/api/v1/outbox/media", mw.FormDataContentType(), body.Bytes())
	assertA3Status(t, resp, http.StatusConflict)
	if !bytes.Contains(resp.body, []byte(sqlite.ErrConversationIdentityConflict.Error())) {
		t.Fatalf("HTTP 409 body = %s, want identity conflict %q", resp.body, sqlite.ErrConversationIdentityConflict.Error())
	}
	if !swapped {
		t.Fatal("afterMediaPreflightHook did not fire")
	}
	outboxRepo, err := sqlite.NewOutboxRepository(h.v2, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := outboxRepo.FindByIdempotencyKey(context.Background(), "google-primary", "http-media-preflight-swap-key"); !errors.Is(err, sqlite.ErrNotFound) {
		t.Fatalf("FindByIdempotencyKey error = %v, want ErrNotFound", err)
	}
}

func TestPendingReadSurfacesAdoptedGoogleSendAfterUnflaggedOwnerRefresh(t *testing.T) {
	h := newA3Harness(t, true)
	const (
		legacyID = "google-pending-unflagged-owner"
		ts       = int64(1_700_000_000_000)
	)
	v2ID := v2keys.DeriveID("conversation", "google-primary", legacyID)

	if err := h.v2.UpsertAccount(sqlite.Account{
		AccountID: "google-primary", BridgeKey: "google_messages", DisplayName: "Google Messages",
		Mode: sqlite.AccountModeLive, Enabled: true, ConfigJSON: "{}",
		CreatedAtMS: ts, UpdatedAtMS: ts,
	}); err != nil {
		t.Fatal(err)
	}
	aliceID := v2keys.DeriveID("identity", "google-primary", "e164\x1f+15550001111")
	if err := h.v2.UpsertIdentity(sqlite.Identity{
		IdentityID: aliceID, AccountID: "google-primary", Kind: sqlite.IdentityKind("e164"),
		CanonicalValue: "+15550001111", RawValue: "+15550001111", DisplayName: "Alice",
		MetadataJSON: "{}", CreatedAtMS: ts, UpdatedAtMS: ts,
	}); err != nil {
		t.Fatal(err)
	}
	if err := h.v2.UpsertConversation(sqlite.Conversation{
		ConversationID: v2ID, AccountID: "google-primary", RemoteConversationID: legacyID,
		Kind: sqlite.ConversationKindDirect, Title: "Alice",
		NotificationMode: sqlite.NotificationModeAll, MetadataJSON: "{}",
		CreatedAtMS: ts, UpdatedAtMS: ts,
	}); err != nil {
		t.Fatal(err)
	}
	if err := h.v2.ReplaceConversationParticipants(v2ID, []sqlite.ConversationParticipant{{
		AccountID: "google-primary", ConversationID: v2ID, IdentityID: aliceID,
		Role: sqlite.ParticipantRoleMember, DisplayName: "Alice", IsActive: true,
	}}); err != nil {
		t.Fatal(err)
	}
	if err := h.legacy.UpsertConversation(&db.Conversation{
		ConversationID: legacyID, Name: "Alice",
		Participants:  `[{"name":"Alice","number":"+15550001111"},{"name":"Me","number":"+15550009090","is_me":true}]`,
		LastMessageTS: ts, SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}

	sendResp := h.postTextToConversation(t, legacyID, "pending-unflagged-owner-key", "hello alice")
	assertA3Status(t, sendResp, http.StatusOK)
	sub := decodeA3JSON[v1SubmissionResponse](t, sendResp.body)

	// Legacy refreshes with owner unflagged while v2 still has only Alice:
	// GET /api/v1/outbox must still surface the valid queued send via expected.SelfKeys.
	if err := h.legacy.UpsertConversation(&db.Conversation{
		ConversationID: legacyID, Name: "Alice",
		Participants:  `[{"name":"Alice","number":"+15550001111"},{"name":"Me","number":"+15550009090"}]`,
		LastMessageTS: ts + 1_000, SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}
	pendingResp := h.request(t, http.MethodGet, "/api/v1/outbox?conversation_id="+legacyID, "", nil)
	assertA3Status(t, pendingResp, http.StatusOK)
	pending := decodeA3JSON[[]v1PendingResponse](t, pendingResp.body)
	if len(pending) != 1 || pending[0].OutboxID != sub.OutboxID {
		t.Fatalf("GET /api/v1/outbox after unflagged owner refresh = %+v, want [%q]", pending, sub.OutboxID)
	}

	// Genuine recipient replacement (Bob) must still hide Alice's queued send.
	if err := h.legacy.UpsertConversation(&db.Conversation{
		ConversationID: legacyID, Name: "Bob",
		Participants:  `[{"name":"Bob","number":"+15550002222"}]`,
		LastMessageTS: ts + 2_000, SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}
	bobResp := h.request(t, http.MethodGet, "/api/v1/outbox?conversation_id="+legacyID, "", nil)
	assertA3Status(t, bobResp, http.StatusOK)
	if bobPending := decodeA3JSON[[]v1PendingResponse](t, bobResp.body); len(bobPending) != 0 {
		t.Fatalf("GET /api/v1/outbox after Bob replacement = %+v, want empty", bobPending)
	}
}
