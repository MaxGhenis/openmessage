package web

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/media"
	"github.com/maxghenis/openmessage/internal/messaging"
	"github.com/maxghenis/openmessage/internal/storage/blob"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
	"github.com/maxghenis/openmessage/internal/v2keys"
	"github.com/maxghenis/openmessage/internal/v2wire"
)

func TestV1OutboxA3ContractMatrix(t *testing.T) {
	t.Run("duplicate intent is one row and one dispatch", func(t *testing.T) {
		h := newA3Harness(t, true, a3SendStep{result: bridge.SendResult{
			RemoteMessageID: "remote-deduplicated",
		}})

		first := h.postText(t, "a3-duplicate-key", "send exactly once")
		assertA3Status(t, first, http.StatusOK)
		firstSubmission := decodeA3JSON[v1SubmissionResponse](t, first.body)
		if firstSubmission.State != messaging.OutboxQueued || firstSubmission.Deduplicated {
			t.Fatalf("first submission = %+v, want new queued intent", firstSubmission)
		}

		replay := h.postText(t, "a3-duplicate-key", "send exactly once")
		assertA3Status(t, replay, http.StatusOK)
		replaySubmission := decodeA3JSON[v1SubmissionResponse](t, replay.body)
		if replaySubmission.OutboxID != firstSubmission.OutboxID ||
			replaySubmission.LocalMessageID != firstSubmission.LocalMessageID ||
			!replaySubmission.Deduplicated {
			t.Fatalf("replay = %+v, want same durable identities with deduplicated=true", replaySubmission)
		}

		if processed, err := h.service.DispatchDue(context.Background(), 10); err != nil || processed != 1 {
			t.Fatalf("DispatchDue() = %d, %v; want 1, nil", processed, err)
		}
		if processed, err := h.service.DispatchDue(context.Background(), 10); err != nil || processed != 0 {
			t.Fatalf("DispatchDue(after confirmation) = %d, %v; want 0, nil", processed, err)
		}
		requests := h.sender.snapshotRequests()
		if len(requests) != 1 || requests[0].Body != "send exactly once" || requests[0].RequestID == "" {
			t.Fatalf("transport requests = %+v, want exactly one matching request", requests)
		}

		got := h.getDelivery(t, firstSubmission.OutboxID)
		if got.State != messaging.OutboxConfirmed || got.RemoteMessageID != "remote-deduplicated" {
			t.Fatalf("GET delivery = %+v, want confirmed remote delivery", got)
		}
	})

	t.Run("changed payload conflicts and list exposes original", func(t *testing.T) {
		h := newA3Harness(t, false)
		first := h.postText(t, "a3-conflict-key", "original body")
		assertA3Status(t, first, http.StatusOK)
		original := decodeA3JSON[v1SubmissionResponse](t, first.body)

		changed := h.postText(t, "a3-conflict-key", "changed body")
		assertA3Status(t, changed, http.StatusConflict)

		listed := h.request(t, http.MethodGet,
			"/api/v1/outbox?account_id=google-primary&conversation_id="+a3GoogleConversationID+"&limit=10",
			"", nil)
		assertA3Status(t, listed, http.StatusOK)
		pending := decodeA3JSON[[]v1PendingResponse](t, listed.body)
		if len(pending) != 1 || pending[0].OutboxID != original.OutboxID ||
			pending[0].State != messaging.OutboxQueued || pending[0].Summary != "original body" {
			t.Fatalf("GET pending = %+v, want only original queued intent", pending)
		}
		if got := h.sender.requestCount(); got != 0 {
			t.Fatalf("transport dispatch count = %d, want 0", got)
		}
	})

	t.Run("unavailable bridge remains queued then dispatches", func(t *testing.T) {
		h := newA3Harness(t, false, a3SendStep{result: bridge.SendResult{
			RemoteMessageID: "remote-after-connect",
		}})
		response := h.postText(t, "a3-offline-key", "wait for connection")
		assertA3Status(t, response, http.StatusOK)
		submission := decodeA3JSON[v1SubmissionResponse](t, response.body)

		if processed, err := h.service.DispatchDue(context.Background(), 10); err != nil || processed != 1 {
			t.Fatalf("DispatchDue(unavailable) = %d, %v; want 1, nil", processed, err)
		}
		queued := h.getDelivery(t, submission.OutboxID)
		if queued.State != messaging.OutboxQueued || h.sender.requestCount() != 0 {
			t.Fatalf("offline delivery = %+v, sends=%d; want queued with no send", queued, h.sender.requestCount())
		}
		row, err := h.outbox.FindByID(context.Background(), submission.OutboxID)
		if err != nil {
			t.Fatal(err)
		}
		if row.AttemptCount != 0 || row.NextAttemptAtMS != nil {
			t.Fatalf("offline outbox row = %+v, want zero attempts and no retry time", row)
		}

		h.registry.setOnline(true)
		if processed, err := h.service.DispatchDue(context.Background(), 10); err != nil || processed != 1 {
			t.Fatalf("DispatchDue(available) = %d, %v; want 1, nil", processed, err)
		}
		confirmed := h.getDelivery(t, submission.OutboxID)
		if confirmed.State != messaging.OutboxConfirmed ||
			confirmed.RemoteMessageID != "remote-after-connect" || h.sender.requestCount() != 1 {
			t.Fatalf("connected delivery = %+v, sends=%d; want one confirmed send", confirmed, h.sender.requestCount())
		}

		listed := h.request(t, http.MethodGet, "/api/v1/outbox", "", nil)
		assertA3Status(t, listed, http.StatusOK)
		if pending := decodeA3JSON[[]v1PendingResponse](t, listed.body); len(pending) != 0 {
			t.Fatalf("GET pending after confirmation = %+v, want empty", pending)
		}
	})

	t.Run("safe retry reuses transport request ID", func(t *testing.T) {
		h := newA3Harness(t, true,
			a3SendStep{err: bridge.OpError{
				Class:     bridge.FailureTransient,
				Operation: "prepare_send",
				Dispatch:  bridge.DispatchNotCalled,
				Cause:     errors.New("failed before remote call"),
			}},
			a3SendStep{result: bridge.SendResult{RemoteMessageID: "remote-after-retry"}},
		)
		response := h.postText(t, "a3-retry-key", "safe to retry")
		assertA3Status(t, response, http.StatusOK)
		submission := decodeA3JSON[v1SubmissionResponse](t, response.body)

		if processed, err := h.service.DispatchDue(context.Background(), 1); err != nil || processed != 1 {
			t.Fatalf("DispatchDue(first) = %d, %v; want 1, nil", processed, err)
		}
		failed := h.getDelivery(t, submission.OutboxID)
		if failed.State != messaging.OutboxNotDispatched ||
			failed.ErrorClass != string(bridge.FailureTransient) || failed.ErrorCode != "prepare_send" {
			t.Fatalf("pre-call failure = %+v, want transient not_dispatched", failed)
		}
		before, err := h.outbox.FindByID(context.Background(), submission.OutboxID)
		if err != nil {
			t.Fatal(err)
		}

		retried := h.request(t, http.MethodPost, "/api/v1/outbox/"+submission.OutboxID+"/retry", "", nil)
		assertA3Status(t, retried, http.StatusOK)
		if delivery := decodeA3JSON[v1DeliveryResponse](t, retried.body); delivery.State != messaging.OutboxNotDispatched {
			t.Fatalf("retry action response = %+v, want immediately due not_dispatched", delivery)
		}
		after, err := h.outbox.FindByID(context.Background(), submission.OutboxID)
		if err != nil {
			t.Fatal(err)
		}
		if before.TransportRequestID == "" || after.TransportRequestID != before.TransportRequestID {
			t.Fatalf("transport request ID changed across Retry: before=%q after=%q", before.TransportRequestID, after.TransportRequestID)
		}

		if processed, err := h.service.DispatchDue(context.Background(), 1); err != nil || processed != 1 {
			t.Fatalf("DispatchDue(retry) = %d, %v; want 1, nil", processed, err)
		}
		requests := h.sender.snapshotRequests()
		if len(requests) != 2 || requests[0].RequestID != requests[1].RequestID ||
			requests[0].RequestID != before.TransportRequestID {
			t.Fatalf("retry requests = %+v, want same stable request ID", requests)
		}
		if got := h.getDelivery(t, submission.OutboxID); got.State != messaging.OutboxConfirmed ||
			got.RemoteMessageID != "remote-after-retry" {
			t.Fatalf("delivery after Retry = %+v, want confirmed", got)
		}
	})

	t.Run("retry takes a refused send once, and never one for other people", func(t *testing.T) {
		refusal := func(class bridge.FailureClass) a3SendStep {
			return a3SendStep{err: bridge.OpError{
				Class: class, Operation: "send_text", Dispatch: bridge.DispatchNotCalled, Cause: errors.New("refused"),
			}}
		}
		h := newA3Harness(t, true, refusal(bridge.FailureReauthRequired), refusal(bridge.FailureRecipientMismatch))
		h.registry.accountID = "signal-primary"
		h.registry.platform = bridge.PlatformSignal
		const conversationID = "signal:+15550000001"
		if err := h.legacy.UpsertConversation(&db.Conversation{
			ConversationID: conversationID, Name: "Signal Friend",
			Participants:  `[{"name":"Signal Friend","number":"+15550000001"}]`,
			LastMessageTS: time.Now().UnixMilli(), SourcePlatform: "signal",
		}); err != nil {
			t.Fatal(err)
		}
		dispatch := func() {
			t.Helper()
			if processed, err := h.service.DispatchDue(context.Background(), 1); err != nil || processed != 1 {
				t.Fatalf("DispatchDue() = %d, %v; want 1, nil", processed, err)
			}
		}
		response := h.postTextToConversation(t, conversationID, "a3-refused-key", "refused first")
		assertA3Status(t, response, http.StatusOK)
		retryPath := "/api/v1/outbox/" + decodeA3JSON[v1SubmissionResponse](t, response.body).OutboxID + "/retry"
		dispatch()

		retried := h.request(t, http.MethodPost, retryPath, "", nil)
		assertA3Status(t, retried, http.StatusOK)
		if delivery := decodeA3JSON[v1DeliveryResponse](t, retried.body); delivery.State != messaging.OutboxQueued {
			t.Fatalf("retry of a refused send = %+v, want queued", delivery)
		}
		assertA3Status(t, h.request(t, http.MethodPost, retryPath, "", nil), http.StatusConflict)
		dispatch()
		assertA3Status(t, h.request(t, http.MethodPost, retryPath, "", nil), http.StatusConflict)
		requests := h.sender.snapshotRequests()
		if len(requests) != 2 || requests[0].RequestID != requests[1].RequestID {
			t.Fatalf("transport requests = %+v, want two with one request ID", requests)
		}
	})

	t.Run("uncertain replay never redispatches and send-again is linked", func(t *testing.T) {
		h := newA3Harness(t, true,
			a3SendStep{err: bridge.OpError{
				Class:     bridge.FailureTransient,
				Operation: "send_text",
				Dispatch:  bridge.DispatchUncertain,
				Cause:     context.DeadlineExceeded,
			}},
			a3SendStep{result: bridge.SendResult{RemoteMessageID: "remote-deliberate-resend"}},
		)
		response := h.postText(t, "a3-uncertain-key", "maybe delivered")
		assertA3Status(t, response, http.StatusOK)
		original := decodeA3JSON[v1SubmissionResponse](t, response.body)

		if processed, err := h.service.DispatchDue(context.Background(), 10); err != nil || processed != 1 {
			t.Fatalf("DispatchDue(timeout) = %d, %v; want 1, nil", processed, err)
		}
		ambiguous := h.getDelivery(t, original.OutboxID)
		if ambiguous.State != messaging.OutboxUncertain || ambiguous.Warning == "" {
			t.Fatalf("post-call timeout delivery = %+v, want uncertain warning", ambiguous)
		}
		listed := h.request(t, http.MethodGet, "/api/v1/outbox?limit=10", "", nil)
		assertA3Status(t, listed, http.StatusOK)
		pending := decodeA3JSON[[]v1PendingResponse](t, listed.body)
		if len(pending) != 1 || pending[0].OutboxID != original.OutboxID ||
			pending[0].State != messaging.OutboxUncertain || pending[0].Summary != "maybe delivered" ||
			pending[0].AttemptCount != 1 || pending[0].ErrorClass != string(bridge.FailureTransient) ||
			pending[0].ErrorCode != "send_text" {
			t.Fatalf("GET pending uncertain = %+v, want the reviewable original", pending)
		}

		replay := h.postText(t, "a3-uncertain-key", "maybe delivered")
		assertA3Status(t, replay, http.StatusOK)
		replayed := decodeA3JSON[v1SubmissionResponse](t, replay.body)
		if replayed.OutboxID != original.OutboxID || !replayed.Deduplicated ||
			replayed.State != messaging.OutboxUncertain {
			t.Fatalf("repeated HTTP submission = %+v, want same uncertain row", replayed)
		}
		if processed, err := h.service.DispatchDue(context.Background(), 10); err != nil || processed != 0 {
			t.Fatalf("DispatchDue(after replay) = %d, %v; want 0, nil", processed, err)
		}
		if got := h.sender.requestCount(); got != 1 {
			t.Fatalf("send count after repeated HTTP = %d, want 1", got)
		}

		sendAgain := h.request(t, http.MethodPost, "/api/v1/outbox/"+original.OutboxID+"/send-again",
			"application/json", []byte(`{"idempotency_key":"a3-send-again-key"}`))
		assertA3Status(t, sendAgain, http.StatusOK)
		resent := decodeA3JSON[v1SubmissionResponse](t, sendAgain.body)
		if resent.OutboxID == original.OutboxID || resent.State != messaging.OutboxQueued || resent.Deduplicated {
			t.Fatalf("send-again submission = %+v, want new queued intent", resent)
		}
		resentRow, err := h.outbox.FindByID(context.Background(), resent.OutboxID)
		if err != nil {
			t.Fatal(err)
		}
		if resentRow.SendAgainOfOutboxID == nil || *resentRow.SendAgainOfOutboxID != original.OutboxID {
			t.Fatalf("send-again row = %+v, want predecessor %q", resentRow, original.OutboxID)
		}

		sendAgainReplay := h.request(t, http.MethodPost, "/api/v1/outbox/"+original.OutboxID+"/send-again",
			"application/json", []byte(`{"idempotency_key":"a3-send-again-key"}`))
		assertA3Status(t, sendAgainReplay, http.StatusOK)
		replayedResend := decodeA3JSON[v1SubmissionResponse](t, sendAgainReplay.body)
		if replayedResend.OutboxID != resent.OutboxID || !replayedResend.Deduplicated {
			t.Fatalf("repeated send-again = %+v, want same linked row", replayedResend)
		}

		if processed, err := h.service.DispatchDue(context.Background(), 10); err != nil || processed != 1 {
			t.Fatalf("DispatchDue(send-again) = %d, %v; want 1, nil", processed, err)
		}
		requests := h.sender.snapshotRequests()
		if len(requests) != 2 || requests[0].RequestID == requests[1].RequestID {
			t.Fatalf("original/resend requests = %+v, want exactly two distinct intents", requests)
		}
		if got := h.getDelivery(t, original.OutboxID); got.State != messaging.OutboxUncertain {
			t.Fatalf("send-again mutated predecessor = %+v", got)
		}
		if got := h.getDelivery(t, resent.OutboxID); got.State != messaging.OutboxConfirmed ||
			got.RemoteMessageID != "remote-deliberate-resend" {
			t.Fatalf("send-again delivery = %+v, want confirmed", got)
		}
	})

	t.Run("multipart max plus one is rejected before outbox and blob allocation", func(t *testing.T) {
		h := newA3Harness(t, true)
		originalLimit := maxUploadBytes
		maxUploadBytes = 1024
		t.Cleanup(func() { maxUploadBytes = originalLimit })

		var body bytes.Buffer
		writer := multipart.NewWriter(&body)
		if err := writer.WriteField("conversation_id", a3GoogleConversationID); err != nil {
			t.Fatal(err)
		}
		if err := writer.WriteField("idempotency_key", "a3-oversized-media"); err != nil {
			t.Fatal(err)
		}
		part, err := writer.CreateFormFile("file", "too-large.bin")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := part.Write(bytes.Repeat([]byte{'x'}, int(maxUploadBytes+1))); err != nil {
			t.Fatal(err)
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}

		response := h.request(t, http.MethodPost, "/api/v1/outbox/media", writer.FormDataContentType(), body.Bytes())
		assertA3Status(t, response, http.StatusRequestEntityTooLarge)
		if got := h.ids.count(); got != 0 {
			t.Fatalf("ID allocations = %d, want 0 before outbox allocation", got)
		}
		pending, err := h.service.ListPending(context.Background(), messaging.ListPendingQuery{Limit: 10})
		if err != nil {
			t.Fatal(err)
		}
		if len(pending) != 0 {
			t.Fatalf("pending outbox after oversized upload = %+v, want empty", pending)
		}
		confirmed, err := h.outbox.ListConfirmedSince(context.Background(), 0, 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(confirmed) != 0 {
			t.Fatalf("confirmed outbox after oversized upload = %+v, want empty", confirmed)
		}
		if files := a3BlobFiles(t, h.blobRoot); len(files) != 0 {
			t.Fatalf("blob files after oversized upload = %v, want none", files)
		}
	})

	t.Run("archive platform is not sendable", func(t *testing.T) {
		h := newA3Harness(t, true)
		const conversationID = "archived-imessage-thread"
		if err := h.legacy.UpsertConversation(&db.Conversation{
			ConversationID: conversationID,
			Name:           "Old iMessage thread",
			Participants:   `[]`,
			SourcePlatform: "imessage",
		}); err != nil {
			t.Fatal(err)
		}

		response := h.postTextToConversation(t, conversationID, "a3-imessage-key", "must not enqueue")
		assertA3Status(t, response, http.StatusNotImplemented)
		if got := h.sender.requestCount(); got != 0 {
			t.Fatalf("archive-platform send count = %d, want 0", got)
		}
		pending, err := h.service.ListPending(context.Background(), messaging.ListPendingQuery{Limit: 10})
		if err != nil {
			t.Fatal(err)
		}
		if len(pending) != 0 {
			t.Fatalf("archive-platform pending rows = %+v, want none", pending)
		}
	})
}

const a3GoogleConversationID = "google-thread-a3"

type a3Harness struct {
	legacy   *db.Store
	v2       *sqlite.Store
	blobRoot string
	service  *messaging.MessageService
	outbox   *sqlite.OutboxRepository
	registry *a3Registry
	sender   *a3TextSender
	ids      *a3IDs
	handler  http.Handler
}

func newA3Harness(t *testing.T, online bool, steps ...a3SendStep) *a3Harness {
	t.Helper()
	legacy, err := db.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	if err := legacy.UpsertConversation(&db.Conversation{
		ConversationID: a3GoogleConversationID,
		Name:           "A3 Google conversation",
		Participants:   `[]`,
		SourcePlatform: "sms",
	}); err != nil {
		_ = legacy.Close()
		t.Fatal(err)
	}

	v2, err := sqlite.Open(filepath.Join(t.TempDir(), "v2.sqlite3"))
	if err != nil {
		_ = legacy.Close()
		t.Fatal(err)
	}
	blobRoot := filepath.Join(t.TempDir(), "blobs")
	blobs, err := blob.New(blobRoot)
	if err != nil {
		_ = v2.Close()
		_ = legacy.Close()
		t.Fatal(err)
	}

	sender := &a3TextSender{steps: append([]a3SendStep(nil), steps...)}
	mediaSender := &a3MediaSender{}
	registry := &a3Registry{
		accountID: "google-primary",
		platform:  bridge.PlatformGoogle,
		online:    online,
		text:      sender,
		media:     mediaSender,
	}
	clock := messaging.SystemClock{}
	ids := &a3IDs{}
	service, err := messaging.NewMessageService(v2, registry, blobs, clock, ids)
	if err != nil {
		_ = v2.Close()
		_ = legacy.Close()
		t.Fatal(err)
	}
	service.SetReplyAliasResolver(v2wire.NewLegacyReplyAliasResolver(legacy, v2))
	mediaService, err := media.NewService(v2, registry, blobs, clock)
	if err != nil {
		_ = v2.Close()
		_ = legacy.Close()
		t.Fatal(err)
	}
	outbox, err := sqlite.NewOutboxRepository(v2, clock.Now)
	if err != nil {
		_ = v2.Close()
		_ = legacy.Close()
		t.Fatal(err)
	}

	handler := APIHandlerWithOptions(legacy, nil, zerolog.Nop(), nil, APIOptions{V2: &V2Options{
		Service:  service,
		Media:    mediaService,
		V2Store:  v2,
		Blobs:    blobs,
		Registry: registry,
	}})
	t.Cleanup(func() {
		_ = v2.Close()
		_ = legacy.Close()
	})

	return &a3Harness{
		legacy:   legacy,
		v2:       v2,
		blobRoot: blobRoot,
		service:  service,
		outbox:   outbox,
		registry: registry,
		sender:   sender,
		ids:      ids,
		handler:  handler,
	}
}

func (h *a3Harness) postText(t *testing.T, key, body string) a3HTTPResponse {
	t.Helper()
	return h.postTextToConversation(t, a3GoogleConversationID, key, body)
}

func (h *a3Harness) postTextToConversation(
	t *testing.T,
	conversationID, key, body string,
) a3HTTPResponse {
	t.Helper()
	payload, err := json.Marshal(map[string]string{
		"conversation_id": conversationID,
		"body":            body,
		"idempotency_key": key,
	})
	if err != nil {
		t.Fatal(err)
	}
	return h.request(t, http.MethodPost, "/api/v1/outbox/messages", "application/json", payload)
}

func (h *a3Harness) getDelivery(t *testing.T, outboxID string) v1DeliveryResponse {
	t.Helper()
	response := h.request(t, http.MethodGet, "/api/v1/outbox/"+outboxID, "", nil)
	assertA3Status(t, response, http.StatusOK)
	return decodeA3JSON[v1DeliveryResponse](t, response.body)
}

func (h *a3Harness) request(
	t *testing.T,
	method, path, contentType string,
	body []byte,
) a3HTTPResponse {
	t.Helper()
	request := httptest.NewRequest(method, "http://127.0.0.1"+path, bytes.NewReader(body))
	if contentType != "" {
		request.Header.Set("Content-Type", contentType)
	}
	recorder := httptest.NewRecorder()
	h.handler.ServeHTTP(recorder, request)
	response := recorder.Result()
	defer response.Body.Close()
	raw, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return a3HTTPResponse{status: response.StatusCode, body: raw}
}

type a3HTTPResponse struct {
	status int
	body   []byte
}

func assertA3Status(t *testing.T, response a3HTTPResponse, want int) {
	t.Helper()
	if response.status != want {
		t.Fatalf("HTTP status = %d, want %d; body=%s", response.status, want, response.body)
	}
}

func decodeA3JSON[T any](t *testing.T, body []byte) T {
	t.Helper()
	var value T
	if err := json.Unmarshal(body, &value); err != nil {
		t.Fatalf("decode JSON %q: %v", body, err)
	}
	return value
}

type a3SendStep struct {
	result bridge.SendResult
	err    error
}

type a3TextSender struct {
	mu              sync.Mutex
	steps           []a3SendStep
	requests        []bridge.TextRequest
	returnRequestID bool
}

func (s *a3TextSender) SendText(
	_ context.Context,
	request bridge.TextRequest,
) (bridge.SendResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = append(s.requests, request)
	if len(s.steps) == 0 {
		if s.returnRequestID {
			return bridge.SendResult{RemoteMessageID: request.RequestID}, nil
		}
		return bridge.SendResult{RemoteMessageID: "remote-" + request.RequestID}, nil
	}
	step := s.steps[0]
	s.steps = s.steps[1:]
	return step.result, step.err
}

func (s *a3TextSender) requestCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.requests)
}

func (s *a3TextSender) snapshotRequests() []bridge.TextRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]bridge.TextRequest(nil), s.requests...)
}

type a3MediaSender struct {
	mu              sync.Mutex
	requests        []bridge.MediaRequest
	returnRequestID bool
}

func (s *a3MediaSender) SendMedia(_ context.Context, request bridge.MediaRequest) (bridge.SendResult, error) {
	if _, err := io.Copy(io.Discard, request.Reader); err != nil {
		return bridge.SendResult{}, err
	}
	s.mu.Lock()
	s.requests = append(s.requests, request)
	useReqID := s.returnRequestID
	s.mu.Unlock()
	if useReqID {
		return bridge.SendResult{RemoteMessageID: request.RequestID}, nil
	}
	return bridge.SendResult{RemoteMessageID: "remote-" + request.RequestID}, nil
}

func (s *a3MediaSender) snapshotRequests() []bridge.MediaRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]bridge.MediaRequest(nil), s.requests...)
}

type a3Registry struct {
	mu        sync.Mutex
	accountID string
	platform  bridge.Platform
	online    bool
	text      bridge.TextSender
	media     bridge.MediaSender
}

func (r *a3Registry) setOnline(online bool) {
	r.mu.Lock()
	r.online = online
	r.mu.Unlock()
}

func (r *a3Registry) Snapshot(accountID string) (bridge.Snapshot, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if accountID != r.accountID {
		return bridge.Snapshot{}, false
	}
	return bridge.Snapshot{
		AccountID:  r.accountID,
		Platform:   r.platform,
		Generation: 1,
	}, true
}

func (r *a3Registry) Acquire(
	ctx context.Context,
	accountID string,
	capability bridge.Capability,
) (*bridge.DispatchLease, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if accountID != r.accountID || !r.online {
		return nil, fmt.Errorf("%w: %s", bridge.ErrAccountNotRegistered, accountID)
	}
	lease := &bridge.DispatchLease{
		AccountID:  r.accountID,
		Platform:   r.platform,
		Generation: 1,
		Ctx:        ctx,
	}
	switch capability {
	case bridge.CapabilityTextSend:
		lease.Text = r.text
	case bridge.CapabilityMediaSend:
		lease.Media = r.media
	default:
		return nil, bridge.ErrCapabilityUnavailable
	}
	return lease, nil
}

func (r *a3Registry) Capabilities(accountID string) bridge.CapabilitySet {
	r.mu.Lock()
	defer r.mu.Unlock()
	if accountID != r.accountID {
		return bridge.CapabilitySet{}
	}
	return bridge.CapabilitySet{
		TextSend:  r.text != nil,
		MediaSend: r.media != nil,
	}
}

type a3IDs struct {
	mu   sync.Mutex
	next int
}

func (s *a3IDs) NewID() (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.next++
	return fmt.Sprintf("a3-id-%03d", s.next), nil
}

func (s *a3IDs) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.next
}

func a3BlobFiles(t *testing.T, root string) []string {
	t.Helper()
	files := make([]string, 0)
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if !info.IsDir() {
			files = append(files, path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func TestV1LegacySubmitReplayAfterDisplacementAndRosterReplacement(t *testing.T) {
	h := newA3Harness(t, true)
	const legacyID = "adopted-google-http-replay"
	v2ConvID := v2keys.DeriveID("conversation", "google-primary", legacyID)
	nowMS := time.Now().UnixMilli()

	if err := h.legacy.UpsertConversation(&db.Conversation{
		ConversationID: legacyID,
		Name:           "Alice",
		Participants:   `[{"name":"Alice","number":"+15550001111"}]`,
		LastMessageTS:  nowMS,
		SourcePlatform: "sms",
	}); err != nil {
		t.Fatalf("legacy.UpsertConversation(): %v", err)
	}
	if err := h.v2.UpsertAccount(sqlite.Account{
		AccountID: "google-primary", BridgeKey: "google_messages", DisplayName: "Google Messages",
		Mode: sqlite.AccountModeLive, Enabled: true, ConfigJSON: "{}",
		CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
	}); err != nil {
		t.Fatalf("v2.UpsertAccount(): %v", err)
	}
	if err := h.v2.UpsertDevice(sqlite.Device{
		DeviceID: "migrated-local-dev", AccountID: "google-primary",
		Kind: sqlite.DeviceKindLocalInstallation, DisplayName: "OpenMessage",
		State: sqlite.DeviceStateActive, IsCurrent: true,
		CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
	}); err != nil {
		t.Fatalf("v2.UpsertDevice(): %v", err)
	}
	if err := h.v2.UpsertConversation(sqlite.Conversation{
		ConversationID: v2ConvID, AccountID: "google-primary", RemoteConversationID: legacyID,
		Kind: sqlite.ConversationKindDirect, Title: "Alice",
		NotificationMode: sqlite.NotificationModeAll, MetadataJSON: "{}",
		CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
	}); err != nil {
		t.Fatalf("v2.UpsertConversation(): %v", err)
	}
	const aliceID = "http-replay-alice"
	if err := h.v2.UpsertIdentity(sqlite.Identity{
		IdentityID: aliceID, AccountID: "google-primary", Kind: sqlite.IdentityKind("e164"),
		CanonicalValue: "+15550001111", RawValue: "+15550001111", DisplayName: "Alice",
		MetadataJSON: "{}", CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
	}); err != nil {
		t.Fatalf("v2.UpsertIdentity(Alice): %v", err)
	}
	if err := h.v2.ReplaceConversationParticipants(v2ConvID, []sqlite.ConversationParticipant{{
		AccountID: "google-primary", ConversationID: v2ConvID, IdentityID: aliceID,
		Role: sqlite.ParticipantRoleMember, DisplayName: "Alice", IsActive: true,
	}}); err != nil {
		t.Fatalf("v2.ReplaceConversationParticipants(Alice): %v", err)
	}

	postMedia := func(t *testing.T, key, caption, replyToID string, payload []byte) a3HTTPResponse {
		t.Helper()
		var buf bytes.Buffer
		w := multipart.NewWriter(&buf)
		if err := w.WriteField("conversation_id", legacyID); err != nil {
			t.Fatal(err)
		}
		if err := w.WriteField("idempotency_key", key); err != nil {
			t.Fatal(err)
		}
		if caption != "" {
			if err := w.WriteField("caption", caption); err != nil {
				t.Fatal(err)
			}
		}
		if replyToID != "" {
			if err := w.WriteField("reply_to_id", replyToID); err != nil {
				t.Fatal(err)
			}
		}
		part, err := w.CreateFormFile("file", "photo.jpg")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := part.Write(payload); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		return h.request(t, http.MethodPost, "/api/v1/outbox/media", w.FormDataContentType(), buf.Bytes())
	}
	postTextWithReply := func(t *testing.T, convID, key, body, replyToID string) a3HTTPResponse {
		t.Helper()
		fields := map[string]string{
			"conversation_id": convID,
			"body":            body,
			"idempotency_key": key,
		}
		if replyToID != "" {
			fields["reply_to_id"] = replyToID
		}
		raw, err := json.Marshal(fields)
		if err != nil {
			t.Fatal(err)
		}
		return h.request(t, http.MethodPost, "/api/v1/outbox/messages", "application/json", raw)
	}

	// Seed a retained tmp_ alias and a deleted tmp_ alias (both backed by exact
	// canonical echoes) plus an alternate message to verify changed reply_to_id.
	if err := h.legacy.UpsertMessage(&db.Message{
		MessageID: "gm-canon-retained", ConversationID: legacyID, Body: "canon retained",
		TimestampMS: nowMS - 3000, Status: "delivered", IsFromMe: true, SourcePlatform: "sms",
	}); err != nil {
		t.Fatalf("seed canon retained: %v", err)
	}
	if err := h.legacy.UpsertMessage(&db.Message{
		MessageID: "tmp_mx_retained", ConversationID: legacyID, Body: "canon retained",
		TimestampMS: nowMS - 3000, Status: "OUTGOING_SENDING", IsFromMe: true, SourcePlatform: "sms",
	}); err != nil {
		t.Fatalf("seed tmp retained: %v", err)
	}
	if err := h.legacy.EnsureOutgoingTmpAliasEchoed("tmp_mx_retained", "gm-canon-retained"); err != nil {
		t.Fatalf("EnsureOutgoingTmpAliasEchoed(retained): %v", err)
	}
	if err := h.legacy.UpsertMessage(&db.Message{
		MessageID: "gm-canon-deleted", ConversationID: legacyID, Body: "canon deleted tmp",
		TimestampMS: nowMS - 2000, Status: "delivered", IsFromMe: true, SourcePlatform: "sms",
	}); err != nil {
		t.Fatalf("seed canon deleted: %v", err)
	}
	if err := h.legacy.EnsureOutgoingTmpAliasEchoed("tmp_mx_deleted", "gm-canon-deleted"); err != nil {
		t.Fatalf("EnsureOutgoingTmpAliasEchoed(deleted): %v", err)
	}
	if err := h.legacy.UpsertMessage(&db.Message{
		MessageID: "gm-canon-other", ConversationID: legacyID, Body: "other reply target",
		TimestampMS: nowMS - 1000, Status: "delivered", IsFromMe: true, SourcePlatform: "sms",
	}); err != nil {
		t.Fatalf("seed canon other: %v", err)
	}

	// Commit initial legacy-primary text, media, and tmp-alias reply submissions on the adopted Google thread.
	mediaPayload := []byte("committed-jpeg-bytes")
	firstTextResp := postTextWithReply(t, legacyID, "http-replay-text-key", "hello adopted", "tmp_mx_deleted")
	assertA3Status(t, firstTextResp, http.StatusOK)
	firstText := decodeA3JSON[v1SubmissionResponse](t, firstTextResp.body)
	if firstText.Deduplicated {
		t.Fatalf("firstText = %+v, want Deduplicated=false", firstText)
	}

	firstMediaResp := postMedia(t, "http-replay-media-key", "pic caption", "tmp_mx_retained", mediaPayload)
	assertA3Status(t, firstMediaResp, http.StatusOK)
	firstMedia := decodeA3JSON[v1SubmissionResponse](t, firstMediaResp.body)
	if firstMedia.Deduplicated {
		t.Fatalf("firstMedia = %+v, want Deduplicated=false", firstMedia)
	}

	verifyReplayAndConflicts := func(t *testing.T, label string) {
		t.Helper()
		// Identical text reply replay (deleted tmp_ alias) succeeds as deduplicated.
		rt := postTextWithReply(t, legacyID, "http-replay-text-key", "hello adopted", "tmp_mx_deleted")
		assertA3Status(t, rt, http.StatusOK)
		rtSub := decodeA3JSON[v1SubmissionResponse](t, rt.body)
		if !rtSub.Deduplicated || rtSub.OutboxID != firstText.OutboxID {
			t.Fatalf("%s text replay = %+v, want deduplicated %q", label, rtSub, firstText.OutboxID)
		}
		// Identical media reply replay (retained tmp_ alias) succeeds as deduplicated.
		rm := postMedia(t, "http-replay-media-key", "pic caption", "tmp_mx_retained", mediaPayload)
		assertA3Status(t, rm, http.StatusOK)
		rmSub := decodeA3JSON[v1SubmissionResponse](t, rm.body)
		if !rmSub.Deduplicated || rmSub.OutboxID != firstMedia.OutboxID {
			t.Fatalf("%s media replay = %+v, want deduplicated %q", label, rmSub, firstMedia.OutboxID)
		}
		// Changed payloads or changed reply targets with committed keys fail (409/422).
		assertA3Status(t, postTextWithReply(t, legacyID, "http-replay-text-key", "mutated body", "tmp_mx_deleted"), http.StatusConflict)
		assertA3Status(t, postTextWithReply(t, legacyID, "http-replay-text-key", "hello adopted", "gm-canon-retained"), http.StatusConflict)
		assertA3Status(t, postTextWithReply(t, legacyID, "http-replay-text-key", "hello adopted", "gm-canon-other"), http.StatusConflict)
		assertA3Status(t, postMedia(t, "http-replay-media-key", "mutated caption", "tmp_mx_retained", mediaPayload), http.StatusConflict)
		assertA3Status(t, postMedia(t, "http-replay-media-key", "pic caption", "gm-canon-deleted", mediaPayload), http.StatusConflict)
		assertA3Status(t, postMedia(t, "http-replay-media-key", "pic caption", "gm-canon-other", mediaPayload), http.StatusConflict)
		// Fresh keys on displaced/replaced conversation conflict (409).
		assertA3Status(t, postTextWithReply(t, legacyID, "fresh-text-"+label, "new blocked", ""), http.StatusConflict)
		assertA3Status(t, postMedia(t, "fresh-media-"+label, "new blocked", "", mediaPayload), http.StatusConflict)
	}

	// 1. Displace the adopted conversation and verify replay vs conflict behavior.
	if _, err := h.v2.DisplaceConversationRemoteID("google-primary", legacyID, nowMS+1000); err != nil {
		t.Fatalf("DisplaceConversationRemoteID(): %v", err)
	}
	verifyReplayAndConflicts(t, "displaced")

	// 2. Rebind back to legacyID and replace Alice with Bob in v2; verify replay vs conflict behavior.
	if err := h.v2.ReassignConversationRemoteID("google-primary", legacyID, v2ConvID, nowMS+2000); err != nil {
		t.Fatalf("ReassignConversationRemoteID(): %v", err)
	}
	const bobID = "http-replay-bob"
	if err := h.v2.UpsertIdentity(sqlite.Identity{
		IdentityID: bobID, AccountID: "google-primary", Kind: sqlite.IdentityKind("e164"),
		CanonicalValue: "+15559998888", RawValue: "+15559998888", DisplayName: "Bob",
		MetadataJSON: "{}", CreatedAtMS: nowMS + 2000, UpdatedAtMS: nowMS + 2000,
	}); err != nil {
		t.Fatalf("v2.UpsertIdentity(Bob): %v", err)
	}
	if err := h.v2.ReplaceConversationParticipants(v2ConvID, []sqlite.ConversationParticipant{{
		AccountID: "google-primary", ConversationID: v2ConvID, IdentityID: bobID,
		Role: sqlite.ParticipantRoleMember, DisplayName: "Bob", IsActive: true,
	}}); err != nil {
		t.Fatalf("v2.ReplaceConversationParticipants(Bob): %v", err)
	}
	verifyReplayAndConflicts(t, "replaced")
}

func TestV1LegacyReplayRejectsDifferentConversationForSpacedSignalAndReboundSnapshotFreeGoogle(t *testing.T) {
	// 1. Rebound snapshot-free Google row: a committed intent for google-alice
	// (no ExpectedTarget) must NOT deduplicate a same-key, same-body request for
	// google-bob after google-alice's v2 row is rebound onto google-bob.
	t.Run("rebound snapshot-free google returns 409", func(t *testing.T) {
		h := newA3Harness(t, true)
		nowMS := time.Now().UnixMilli()
		const aliceLegacyID = "google-alice-snapfree"
		const bobLegacyID = "google-bob-snapfree"
		aliceV2ID := v2keys.DeriveID("conversation", "google-primary", aliceLegacyID)

		for _, c := range []struct{ id, name, num string }{
			{aliceLegacyID, "Alice", "+15550001111"},
			{bobLegacyID, "Bob", "+15559998888"},
		} {
			if err := h.legacy.UpsertConversation(&db.Conversation{
				ConversationID: c.id, Name: c.name,
				Participants:  fmt.Sprintf(`[{"name":%q,"number":%q}]`, c.name, c.num),
				LastMessageTS: nowMS, SourcePlatform: "sms",
			}); err != nil {
				t.Fatalf("legacy.UpsertConversation(%s): %v", c.id, err)
			}
		}
		if err := h.v2.UpsertAccount(sqlite.Account{
			AccountID: "google-primary", BridgeKey: "google_messages", DisplayName: "Google Messages",
			Mode: sqlite.AccountModeLive, Enabled: true, ConfigJSON: "{}",
			CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
		}); err != nil {
			t.Fatalf("UpsertAccount(): %v", err)
		}
		if err := h.v2.UpsertConversation(sqlite.Conversation{
			ConversationID: aliceV2ID, AccountID: "google-primary", RemoteConversationID: aliceLegacyID,
			Kind: sqlite.ConversationKindDirect, Title: "Alice",
			NotificationMode: sqlite.NotificationModeAll, MetadataJSON: "{}",
			CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
		}); err != nil {
			t.Fatalf("UpsertConversation(): %v", err)
		}
		// Seed a snapshot-free (ExpectedTarget == nil) committed intent on aliceV2ID.
		if _, err := h.service.SendText(context.Background(), messaging.SendTextCommand{
			CommonCommand: messaging.CommonCommand{
				AccountID:      "google-primary",
				ConversationID: aliceV2ID,
				IdempotencyKey: "snapfree-rebound-key",
			},
			Body: "same body",
		}); err != nil {
			t.Fatalf("SendText(snapshot-free seed): %v", err)
		}
		// Rebind aliceV2ID onto bobLegacyID.
		if err := h.v2.ReassignConversationRemoteID("google-primary", bobLegacyID, aliceV2ID, nowMS+1000); err != nil {
			t.Fatalf("ReassignConversationRemoteID(): %v", err)
		}
		// Same key + same body sent to bobLegacyID must fail with 409 (not replay aliceV2ID!).
		resp := h.postTextToConversation(t, bobLegacyID, "snapfree-rebound-key", "same body")
		assertA3Status(t, resp, http.StatusConflict)
	})

	// 1b. Reverse-rebound snapshot-free Google row: a conversation originally derived
	// from google-alice that was rebound to google-bob BEFORE a pre-0014 snapshot-free
	// send was committed under google-bob must NOT deduplicate a same-key request for
	// google-alice.
	t.Run("reverse-rebound snapshot-free google returns 409", func(t *testing.T) {
		h := newA3Harness(t, true)
		nowMS := time.Now().UnixMilli()
		const aliceLegacyID = "google-alice-rev-snapfree"
		const bobLegacyID = "google-bob-rev-snapfree"
		aliceV2ID := v2keys.DeriveID("conversation", "google-primary", aliceLegacyID)

		for _, c := range []struct{ id, name, num string }{
			{aliceLegacyID, "Alice", "+15550001111"},
			{bobLegacyID, "Bob", "+15559998888"},
		} {
			if err := h.legacy.UpsertConversation(&db.Conversation{
				ConversationID: c.id, Name: c.name,
				Participants:  fmt.Sprintf(`[{"name":%q,"number":%q}]`, c.name, c.num),
				LastMessageTS: nowMS, SourcePlatform: "sms",
			}); err != nil {
				t.Fatalf("legacy.UpsertConversation(%s): %v", c.id, err)
			}
		}
		if err := h.v2.UpsertAccount(sqlite.Account{
			AccountID: "google-primary", BridgeKey: "google_messages", DisplayName: "Google Messages",
			Mode: sqlite.AccountModeLive, Enabled: true, ConfigJSON: "{}",
			CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
		}); err != nil {
			t.Fatalf("UpsertAccount(): %v", err)
		}
		if err := h.v2.UpsertConversation(sqlite.Conversation{
			ConversationID: aliceV2ID, AccountID: "google-primary", RemoteConversationID: aliceLegacyID,
			Kind: sqlite.ConversationKindDirect, Title: "Alice",
			NotificationMode: sqlite.NotificationModeAll, MetadataJSON: "{}",
			CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
		}); err != nil {
			t.Fatalf("UpsertConversation(): %v", err)
		}
		// Rebind aliceV2ID onto bobLegacyID BEFORE committing the snapshot-free send.
		if err := h.v2.ReassignConversationRemoteID("google-primary", bobLegacyID, aliceV2ID, nowMS+1000); err != nil {
			t.Fatalf("ReassignConversationRemoteID(): %v", err)
		}
		if _, err := h.service.SendText(context.Background(), messaging.SendTextCommand{
			CommonCommand: messaging.CommonCommand{
				AccountID:      "google-primary",
				ConversationID: aliceV2ID,
				IdempotencyKey: "snapfree-reverse-rebound-key",
			},
			Body: "same body",
		}); err != nil {
			t.Fatalf("SendText(reverse snapshot-free seed): %v", err)
		}
		// Same key + same body sent to aliceLegacyID must fail with 409 (not replay bob's intent!).
		resp := h.postTextToConversation(t, aliceLegacyID, "snapfree-reverse-rebound-key", "same body")
		assertA3Status(t, resp, http.StatusConflict)

		// Even after a second rebind back from bobLegacyID -> aliceLegacyID, the
		// snapshot-free derived Google row still lacks immutable submission-time
		// binding evidence and MUST continue returning 409.
		if err := h.v2.ReassignConversationRemoteID("google-primary", aliceLegacyID, aliceV2ID, nowMS+2000); err != nil {
			t.Fatalf("ReassignConversationRemoteID(second rebind): %v", err)
		}
		respAfterSecondRebind := h.postTextToConversation(t, aliceLegacyID, "snapfree-reverse-rebound-key", "same body")
		assertA3Status(t, respAfterSecondRebind, http.StatusConflict)
	})

	// 2. Spaced Signal ID: a committed intent for "signal:+16505550100" must NOT
	// deduplicate a same-key, same-body request for "signal:  +16505550100".
	t.Run("spaced signal ID returns 409", func(t *testing.T) {
		h := newA3Harness(t, true)
		h.registry.accountID = "signal-primary"
		h.registry.platform = bridge.PlatformSignal
		nowMS := time.Now().UnixMilli()
		const canonicalLegacyID = "signal:+16505550100"
		const spacedLegacyID = "signal:  +16505550100"
		canonicalV2ID := v2keys.DeriveID("conversation", "signal-primary", canonicalLegacyID)

		for _, id := range []string{canonicalLegacyID, spacedLegacyID} {
			if err := h.legacy.UpsertConversation(&db.Conversation{
				ConversationID: id, Name: "Signal Friend",
				Participants:  `[{"name":"Signal Friend","number":"+16505550100"}]`,
				LastMessageTS: nowMS, SourcePlatform: "signal",
			}); err != nil {
				t.Fatalf("legacy.UpsertConversation(%q): %v", id, err)
			}
		}
		if err := h.v2.UpsertAccount(sqlite.Account{
			AccountID: "signal-primary", BridgeKey: "signal", DisplayName: "Signal",
			Mode: sqlite.AccountModeLive, Enabled: true, ConfigJSON: "{}",
			CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
		}); err != nil {
			t.Fatalf("UpsertAccount(): %v", err)
		}
		if err := h.v2.UpsertConversation(sqlite.Conversation{
			ConversationID: canonicalV2ID, AccountID: "signal-primary", RemoteConversationID: canonicalLegacyID,
			Kind: sqlite.ConversationKindDirect, Title: "Signal Friend",
			NotificationMode: sqlite.NotificationModeAll, MetadataJSON: "{}",
			CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
		}); err != nil {
			t.Fatalf("UpsertConversation(): %v", err)
		}

		first := h.postTextToConversation(t, canonicalLegacyID, "signal-spaced-key", "hello signal")
		assertA3Status(t, first, http.StatusOK)
		firstSub := decodeA3JSON[v1SubmissionResponse](t, first.body)
		if firstSub.Deduplicated {
			t.Fatalf("firstSub = %+v, want Deduplicated=false", firstSub)
		}

		// Identical canonical replay succeeds as deduplicated.
		replay := h.postTextToConversation(t, canonicalLegacyID, "signal-spaced-key", "hello signal")
		assertA3Status(t, replay, http.StatusOK)
		replaySub := decodeA3JSON[v1SubmissionResponse](t, replay.body)
		if !replaySub.Deduplicated || replaySub.OutboxID != firstSub.OutboxID {
			t.Fatalf("canonical replay = %+v, want deduplicated %q", replaySub, firstSub.OutboxID)
		}

		// Replaying with the spaced Signal ID must fail with 409, not falsely deduplicate.
		spaced := h.postTextToConversation(t, spacedLegacyID, "signal-spaced-key", "hello signal")
		assertA3Status(t, spaced, http.StatusConflict)
	})

	// 3. Reverse spaced Signal migration ordering: spaced Signal migrated first
	// (primary key = DeriveID(signal-primary, "signal:  +16505550100"), remote ID =
	// "signal:+16505550100"), canonical legacy row created later while spaced legacy
	// row remains. Ambiguous adoption is refused (409) for both IDs, and a native
	// committed intent on the spaced v2 row never deduplicates canonical submissions.
	t.Run("reverse spaced signal migration rejects ambiguous adoption and cross-conversation replay", func(t *testing.T) {
		h := newA3Harness(t, true)
		h.registry.accountID = "signal-primary"
		h.registry.platform = bridge.PlatformSignal
		nowMS := time.Now().UnixMilli()
		const canonicalLegacyID = "signal:+16505550100"
		const spacedLegacyID = "signal:  +16505550100"
		spacedV2ID := v2keys.DeriveID("conversation", "signal-primary", spacedLegacyID)

		for _, id := range []string{spacedLegacyID, canonicalLegacyID} {
			if err := h.legacy.UpsertConversation(&db.Conversation{
				ConversationID: id, Name: "Signal Friend",
				Participants:  `[{"name":"Signal Friend","number":"+16505550100"}]`,
				LastMessageTS: nowMS, SourcePlatform: "signal",
			}); err != nil {
				t.Fatalf("legacy.UpsertConversation(%q): %v", id, err)
			}
		}
		if err := h.v2.UpsertAccount(sqlite.Account{
			AccountID: "signal-primary", BridgeKey: "signal", DisplayName: "Signal",
			Mode: sqlite.AccountModeLive, Enabled: true, ConfigJSON: "{}",
			CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
		}); err != nil {
			t.Fatalf("UpsertAccount(): %v", err)
		}
		if err := h.v2.UpsertConversation(sqlite.Conversation{
			ConversationID: spacedV2ID, AccountID: "signal-primary", RemoteConversationID: canonicalLegacyID,
			Kind: sqlite.ConversationKindDirect, Title: "Signal Friend",
			NotificationMode: sqlite.NotificationModeAll, MetadataJSON: "{}",
			CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
		}); err != nil {
			t.Fatalf("UpsertConversation(): %v", err)
		}

		// Neither canonical nor spaced legacy submission may adopt the mismatched migrated owner.
		assertA3Status(t, h.postTextToConversation(t, canonicalLegacyID, "signal-reverse-key", "hello reverse"), http.StatusConflict)
		assertA3Status(t, h.postTextToConversation(t, spacedLegacyID, "signal-reverse-key", "hello reverse"), http.StatusConflict)

		outboxRepo, err := sqlite.NewOutboxRepository(h.v2, time.Now)
		if err != nil {
			t.Fatalf("NewOutboxRepository(): %v", err)
		}
		if _, err := outboxRepo.FindByIdempotencyKey(context.Background(), "signal-primary", "signal-reverse-key"); !errors.Is(err, sqlite.ErrNotFound) {
			t.Fatalf("FindByIdempotencyKey(signal-reverse-key) error = %v, want ErrNotFound", err)
		}

		// Even if a native intent is already committed on spacedV2ID, canonical must get 409.
		if _, err := h.service.SendText(context.Background(), messaging.SendTextCommand{
			CommonCommand: messaging.CommonCommand{
				AccountID:      "signal-primary",
				ConversationID: spacedV2ID,
				IdempotencyKey: "signal-reverse-native-key",
			},
			Body: "hello reverse native",
		}); err != nil {
			t.Fatalf("SendText(spacedV2ID): %v", err)
		}
		assertA3Status(t, h.postTextToConversation(t, canonicalLegacyID, "signal-reverse-native-key", "hello reverse native"), http.StatusConflict)
	})

	// 4. Shadowing legacy conversation literally named after another thread's
	// derived v2 hash H: a snapshot-free intent committed on Alice's migrated
	// non-Google v2 conversation H must NEVER deduplicate a same-key text or
	// media request submitted to the shadowing legacy conversation H.
	t.Run("shadowing legacy conversation keyed by migrated v2 hash returns 409 for text and media", func(t *testing.T) {
		h := newA3Harness(t, true)
		h.registry.accountID = "whatsapp-primary"
		h.registry.platform = bridge.PlatformWhatsApp
		nowMS := time.Now().UnixMilli()
		const aliceLegacyID = "whatsapp:15550001111@s.whatsapp.net"
		aliceV2Hash := v2keys.DeriveID("conversation", "whatsapp-primary", aliceLegacyID)

		if err := h.legacy.UpsertConversation(&db.Conversation{
			ConversationID: aliceLegacyID, Name: "Alice",
			Participants:  `[{"name":"Alice","number":"+15550001111"}]`,
			LastMessageTS: nowMS, SourcePlatform: "whatsapp",
		}); err != nil {
			t.Fatalf("legacy.UpsertConversation(%s): %v", aliceLegacyID, err)
		}
		if err := h.v2.UpsertAccount(sqlite.Account{
			AccountID: "whatsapp-primary", BridgeKey: "whatsmeow", DisplayName: "WhatsApp",
			Mode: sqlite.AccountModeLive, Enabled: true, ConfigJSON: "{}",
			CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
		}); err != nil {
			t.Fatalf("UpsertAccount(): %v", err)
		}
		if err := h.v2.UpsertConversation(sqlite.Conversation{
			ConversationID: aliceV2Hash, AccountID: "whatsapp-primary", RemoteConversationID: aliceLegacyID,
			Kind: sqlite.ConversationKindDirect, Title: "Alice",
			NotificationMode: sqlite.NotificationModeAll, MetadataJSON: "{}",
			CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
		}); err != nil {
			t.Fatalf("UpsertConversation(): %v", err)
		}

		// Commit snapshot-free text and media intents directly on Alice's migrated v2 hash.
		textSeed, err := h.service.SendText(context.Background(), messaging.SendTextCommand{
			CommonCommand: messaging.CommonCommand{
				AccountID:      "whatsapp-primary",
				ConversationID: aliceV2Hash,
				IdempotencyKey: "shadow-hash-text-key",
			},
			Body: "alice secret text",
		})
		if err != nil {
			t.Fatalf("SendText(aliceV2Hash): %v", err)
		}
		mediaBytes := []byte("alice-secret-photo")
		mediaSeed, err := h.service.SendMedia(context.Background(), messaging.SendMediaCommand{
			CommonCommand: messaging.CommonCommand{
				AccountID:      "whatsapp-primary",
				ConversationID: aliceV2Hash,
				IdempotencyKey: "shadow-hash-media-key",
			},
			Content:  bytes.NewReader(mediaBytes),
			Filename: "photo.jpg",
			MIME:     "application/octet-stream",
			Caption:  "alice secret caption",
		})
		if err != nil {
			t.Fatalf("SendMedia(aliceV2Hash): %v", err)
		}

		postShadowMedia := func(t *testing.T, convID string) a3HTTPResponse {
			t.Helper()
			var buf bytes.Buffer
			w := multipart.NewWriter(&buf)
			if err := w.WriteField("conversation_id", convID); err != nil {
				t.Fatal(err)
			}
			if err := w.WriteField("idempotency_key", "shadow-hash-media-key"); err != nil {
				t.Fatal(err)
			}
			if err := w.WriteField("caption", "alice secret caption"); err != nil {
				t.Fatal(err)
			}
			part, err := w.CreateFormFile("file", "photo.jpg")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := part.Write(mediaBytes); err != nil {
				t.Fatal(err)
			}
			if err := w.Close(); err != nil {
				t.Fatal(err)
			}
			return h.request(t, http.MethodPost, "/api/v1/outbox/media", w.FormDataContentType(), buf.Bytes())
		}

		// Positive control before introducing the shadowing hash row: Alice's own
		// legacy ID deduplicates both text and media identically (proving the
		// payload hashes — including MIME — match the seeded intents).
		aliceTextReplay := h.postTextToConversation(t, aliceLegacyID, "shadow-hash-text-key", "alice secret text")
		assertA3Status(t, aliceTextReplay, http.StatusOK)
		if got := decodeA3JSON[v1SubmissionResponse](t, aliceTextReplay.body); !got.Deduplicated || got.OutboxID != textSeed.OutboxID {
			t.Fatalf("alice text control replay = %+v, want deduplicated %q", got, textSeed.OutboxID)
		}
		aliceMediaReplay := postShadowMedia(t, aliceLegacyID)
		assertA3Status(t, aliceMediaReplay, http.StatusOK)
		if got := decodeA3JSON[v1SubmissionResponse](t, aliceMediaReplay.body); !got.Deduplicated || got.OutboxID != mediaSeed.OutboxID {
			t.Fatalf("alice media control replay = %+v, want deduplicated %q", got, mediaSeed.OutboxID)
		}

		// Introduce the shadowing legacy conversation literally keyed by aliceV2Hash.
		if err := h.legacy.UpsertConversation(&db.Conversation{
			ConversationID: aliceV2Hash, Name: "Shadow Hash Thread",
			Participants:  `[{"name":"Shadow Hash Thread","number":"+15559998888"}]`,
			LastMessageTS: nowMS, SourcePlatform: "whatsapp",
		}); err != nil {
			t.Fatalf("legacy.UpsertConversation(%s): %v", aliceV2Hash, err)
		}

		// Querying /api/v1/outbox with the shadowing legacy conversation ID (literally
		// aliceV2Hash) must NOT bypass filtering or leak Alice's queued pending sends.
		shadowPendingResp := h.request(t, http.MethodGet, "/api/v1/outbox?conversation_id="+aliceV2Hash, "", nil)
		assertA3Status(t, shadowPendingResp, http.StatusOK)
		if shadowPending := decodeA3JSON[[]v1PendingResponse](t, shadowPendingResp.body); len(shadowPending) != 0 {
			t.Fatalf("GET /api/v1/outbox?conversation_id=%s (shadowing legacy hash) = %+v, want empty", aliceV2Hash, shadowPending)
		}

		// Replaying with the shadowing legacy conversation ID (literally aliceV2Hash)
		// must fail with 409 for BOTH text and media.
		assertA3Status(t, h.postTextToConversation(t, aliceV2Hash, "shadow-hash-text-key", "alice secret text"), http.StatusConflict)
		assertA3Status(t, postShadowMedia(t, aliceV2Hash), http.StatusConflict)
		// Even after displacing Alice's migrated row, shadowing legacy ID H still gets 409.
		if _, err := h.v2.DisplaceConversationRemoteID("whatsapp-primary", aliceLegacyID, nowMS+1000); err != nil {
			t.Fatalf("DisplaceConversationRemoteID(): %v", err)
		}
		assertA3Status(t, h.postTextToConversation(t, aliceV2Hash, "shadow-hash-text-key", "alice secret text"), http.StatusConflict)
		assertA3Status(t, postShadowMedia(t, aliceV2Hash), http.StatusConflict)
	})

	// 5. WhatsApp changed-target replay with colliding legacy/prefixed-source IDs:
	// Parent A (whatsapp:original, SourceID "whatsapp:remote-1") requires a synthetic
	// mirror copy while Parent B (whatsapp:remote-1, SourceID "remote-2") already
	// exists in v2. Replaying A's submission with the same key & body targeting B
	// must return 409 Conflict (never match A's synthetic legacy-reply ID).
	t.Run("whatsapp changed-target replay with colliding legacy and prefixed source IDs returns 409", func(t *testing.T) {
		h := newA3Harness(t, true)
		h.registry.accountID = "whatsapp-primary"
		h.registry.platform = bridge.PlatformWhatsApp
		nowMS := time.Now().UnixMilli()
		const waLegacyID = "whatsapp:15550007777@s.whatsapp.net"
		waV2ID := v2keys.DeriveID("conversation", "whatsapp-primary", waLegacyID)

		if err := h.legacy.UpsertConversation(&db.Conversation{
			ConversationID: waLegacyID, Name: "WA Peer",
			Participants:  `[{"name":"WA Peer","number":"+15550007777"}]`,
			LastMessageTS: nowMS, SourcePlatform: "whatsapp",
		}); err != nil {
			t.Fatalf("legacy.UpsertConversation(): %v", err)
		}
		if err := h.v2.UpsertAccount(sqlite.Account{
			AccountID: "whatsapp-primary", BridgeKey: "whatsmeow", DisplayName: "WhatsApp",
			Mode: sqlite.AccountModeLive, Enabled: true, ConfigJSON: "{}",
			CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
		}); err != nil {
			t.Fatalf("UpsertAccount(): %v", err)
		}
		if err := h.v2.UpsertConversation(sqlite.Conversation{
			ConversationID: waV2ID, AccountID: "whatsapp-primary", RemoteConversationID: waLegacyID,
			Kind: sqlite.ConversationKindDirect, Title: "WA Peer",
			NotificationMode: sqlite.NotificationModeAll, MetadataJSON: "{}",
			CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
		}); err != nil {
			t.Fatalf("UpsertConversation(): %v", err)
		}
		for _, m := range []*db.Message{
			{
				MessageID: "whatsapp:original", ConversationID: waLegacyID,
				Body: "parent A", TimestampMS: nowMS - 2000,
				Status: "delivered", SourcePlatform: "whatsapp", SourceID: "whatsapp:remote-1",
			},
			{
				MessageID: "whatsapp:remote-1", ConversationID: waLegacyID,
				Body: "parent B", TimestampMS: nowMS - 1000,
				Status: "delivered", SourcePlatform: "whatsapp", SourceID: "remote-2",
			},
		} {
			if err := h.legacy.UpsertMessage(m); err != nil {
				t.Fatalf("legacy.UpsertMessage(%s): %v", m.MessageID, err)
			}
		}
		// Seed Parent B directly in v2 under its SourceID "remote-2" (while Parent A
		// is absent from v2 so replying to A creates a synthetic legacy-reply copy).
		msgRepo, err := sqlite.NewMessageRepository(h.v2, time.Now)
		if err != nil {
			t.Fatalf("NewMessageRepository(): %v", err)
		}
		if err := msgRepo.ImportMessage(context.Background(), sqlite.MessageProjection{
			Message: sqlite.Message{
				MessageID: "v2-wa-parent-b", AccountID: "whatsapp-primary", ConversationID: waV2ID,
				RemoteMessageID: "remote-2", Direction: sqlite.MessageDirectionIncoming,
				State: sqlite.MessageStateActive, Body: "parent B",
				OccurredAtMS: nowMS - 1000, CreatedAtMS: nowMS - 1000, UpdatedAtMS: nowMS - 1000,
			},
		}); err != nil {
			t.Fatalf("ImportMessage(parent B): %v", err)
		}

		postWAReply := func(t *testing.T, replyToID string) a3HTTPResponse {
			t.Helper()
			payload, err := json.Marshal(map[string]any{
				"conversation_id": waLegacyID,
				"body":            "wa collision reply body",
				"reply_to_id":     replyToID,
				"idempotency_key": "wa-colliding-reply-target-key",
			})
			if err != nil {
				t.Fatal(err)
			}
			return h.request(t, http.MethodPost, "/api/v1/outbox/messages", "application/json", payload)
		}

		firstResp := postWAReply(t, "whatsapp:original")
		assertA3Status(t, firstResp, http.StatusOK)
		firstSub := decodeA3JSON[v1SubmissionResponse](t, firstResp.body)

		// Exact replay targeting Parent A deduplicates cleanly.
		replayA := postWAReply(t, "whatsapp:original")
		assertA3Status(t, replayA, http.StatusOK)
		if got := decodeA3JSON[v1SubmissionResponse](t, replayA.body); !got.Deduplicated || got.OutboxID != firstSub.OutboxID {
			t.Fatalf("replay targeting Parent A = %+v, want deduplicated %q", got, firstSub.OutboxID)
		}

		// Changed-target replay targeting Parent B (whatsapp:remote-1) MUST return 409 Conflict.
		assertA3Status(t, postWAReply(t, "whatsapp:remote-1"), http.StatusConflict)

		// Reverse cross-version upgrade collision: seed a historical base-scheme
		// synthetic mirror ("legacy-reply:<sha256(wa, conv, whatsapp:remote-1)>")
		// for Parent B (SourceID "remote-2"), commit a reply targeting B under that
		// base synthetic ID, and assert replaying B's key & body targeting Parent A
		// (SourceID "whatsapp:remote-1") returns 409 Conflict (because the new
		// remote-ID derivation uses the disjoint "legacy-reply-remote:" namespace).
		baseDigest := sha256.Sum256([]byte("whatsapp-primary\x00" + waV2ID + "\x00whatsapp:remote-1"))
		baseHistID := fmt.Sprintf("legacy-reply:%x", baseDigest[:])
		if err := msgRepo.ImportMessage(context.Background(), sqlite.MessageProjection{
			Message: sqlite.Message{
				MessageID: baseHistID, AccountID: "whatsapp-primary", ConversationID: waV2ID,
				RemoteMessageID: "remote-2-hist", Direction: sqlite.MessageDirectionIncoming,
				State: sqlite.MessageStateActive, Body: "parent B base hist",
				OccurredAtMS: nowMS - 1500, CreatedAtMS: nowMS - 1500, UpdatedAtMS: nowMS - 1500,
			},
		}); err != nil {
			t.Fatalf("ImportMessage(baseHistID): %v", err)
		}
		if _, err := h.service.SendText(context.Background(), messaging.SendTextCommand{
			CommonCommand: messaging.CommonCommand{
				AccountID:      "whatsapp-primary",
				ConversationID: waV2ID,
				IdempotencyKey: "wa-base-upgrade-collision-key",
			},
			Body:             "base upgrade reply body",
			ReplyToMessageID: baseHistID,
		}); err != nil {
			t.Fatalf("SendText(baseHistID): %v", err)
		}
		upgradeReplayA, err := json.Marshal(map[string]any{
			"conversation_id": waLegacyID,
			"body":            "base upgrade reply body",
			"reply_to_id":     "whatsapp:original",
			"idempotency_key": "wa-base-upgrade-collision-key",
		})
		if err != nil {
			t.Fatal(err)
		}
		assertA3Status(t, h.request(t, http.MethodPost, "/api/v1/outbox/messages", "application/json", upgradeReplayA), http.StatusConflict)
	})
}

func TestV1LegacyTmpV2ReplyReplayAcrossLegacyEchoBeforeV2Ingest(t *testing.T) {
	h := newA3Harness(t, true)
	nowMS := time.Now().UnixMilli()
	const legacyID = "google-tmp-v2-replay-thread"
	v2ConvID := v2keys.DeriveID("conversation", "google-primary", legacyID)

	if err := h.legacy.UpsertConversation(&db.Conversation{
		ConversationID: legacyID,
		Name:           "Alice",
		Participants:   `[{"name":"Alice","number":"+15550001111"}]`,
		LastMessageTS:  nowMS,
		SourcePlatform: "sms",
	}); err != nil {
		t.Fatalf("legacy.UpsertConversation(): %v", err)
	}
	if err := h.v2.UpsertAccount(sqlite.Account{
		AccountID: "google-primary", BridgeKey: "google_messages", DisplayName: "Google Messages",
		Mode: sqlite.AccountModeLive, Enabled: true, ConfigJSON: "{}",
		CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
	}); err != nil {
		t.Fatalf("UpsertAccount(): %v", err)
	}
	if err := h.v2.UpsertConversation(sqlite.Conversation{
		ConversationID: v2ConvID, AccountID: "google-primary", RemoteConversationID: legacyID,
		Kind: sqlite.ConversationKindDirect, Title: "Alice",
		NotificationMode: sqlite.NotificationModeAll, MetadataJSON: "{}",
		CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
	}); err != nil {
		t.Fatalf("v2.UpsertConversation(): %v", err)
	}
	const aliceID = "http-tmp-v2-alice"
	if err := h.v2.UpsertIdentity(sqlite.Identity{
		IdentityID: aliceID, AccountID: "google-primary", Kind: sqlite.IdentityKind("e164"),
		CanonicalValue: "+15550001111", RawValue: "+15550001111", DisplayName: "Alice",
		MetadataJSON: "{}", CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
	}); err != nil {
		t.Fatalf("v2.UpsertIdentity(Alice): %v", err)
	}
	if err := h.v2.ReplaceConversationParticipants(v2ConvID, []sqlite.ConversationParticipant{{
		AccountID: "google-primary", ConversationID: v2ConvID, IdentityID: aliceID,
		Role: sqlite.ParticipantRoleMember, DisplayName: "Alice", IsActive: true,
	}}); err != nil {
		t.Fatalf("v2.ReplaceConversationParticipants(Alice): %v", err)
	}

	postTextWithReply := func(t *testing.T, key, body, replyToID string) a3HTTPResponse {
		t.Helper()
		fields := map[string]string{
			"conversation_id": legacyID,
			"body":            body,
			"idempotency_key": key,
		}
		if replyToID != "" {
			fields["reply_to_id"] = replyToID
		}
		raw, err := json.Marshal(fields)
		if err != nil {
			t.Fatal(err)
		}
		return h.request(t, http.MethodPost, "/api/v1/outbox/messages", "application/json", raw)
	}
	postMediaWithReply := func(t *testing.T, key, caption, replyToID string, payload []byte) a3HTTPResponse {
		t.Helper()
		var buf bytes.Buffer
		w := multipart.NewWriter(&buf)
		if err := w.WriteField("conversation_id", legacyID); err != nil {
			t.Fatal(err)
		}
		if err := w.WriteField("idempotency_key", key); err != nil {
			t.Fatal(err)
		}
		if caption != "" {
			if err := w.WriteField("caption", caption); err != nil {
				t.Fatal(err)
			}
		}
		if replyToID != "" {
			if err := w.WriteField("reply_to_id", replyToID); err != nil {
				t.Fatal(err)
			}
		}
		part, err := w.CreateFormFile("file", "reply.jpg")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := part.Write(payload); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		return h.request(t, http.MethodPost, "/api/v1/outbox/media", w.FormDataContentType(), buf.Bytes())
	}

	// 1. Submit parent Google message in v2 (returning Google's provisional
	// request ID on dispatch, matching the real Google adapter), then project its
	// tmp_v2_<requestID> placeholder into legacy before any echo arrives.
	h.sender.mu.Lock()
	h.sender.returnRequestID = true
	h.sender.mu.Unlock()
	parentResp := postTextWithReply(t, "tmp-v2-parent-key", "parent message", "")
	assertA3Status(t, parentResp, http.StatusOK)
	parentSub := decodeA3JSON[v1SubmissionResponse](t, parentResp.body)

	outboxRepo, err := sqlite.NewOutboxRepository(h.v2, time.Now)
	if err != nil {
		t.Fatalf("NewOutboxRepository(): %v", err)
	}
	parentRow, err := outboxRepo.FindByID(context.Background(), parentSub.OutboxID)
	if err != nil {
		t.Fatalf("FindByID(parent): %v", err)
	}
	tmpV2ID := db.GoogleV2PlaceholderID(parentRow.TransportRequestID)
	if err := h.legacy.UpsertMessage(&db.Message{
		MessageID: tmpV2ID, ConversationID: legacyID, Body: "parent message",
		TimestampMS: nowMS, Status: "OUTGOING_SENDING", IsFromMe: true, SourcePlatform: "sms",
	}); err != nil {
		t.Fatalf("seed legacy tmp_v2_ placeholder: %v", err)
	}
	if err := h.legacy.UpsertMessage(&db.Message{
		MessageID: "gm-other-reply-target", ConversationID: legacyID, Body: "other target",
		TimestampMS: nowMS - 1000, Status: "delivered", IsFromMe: true, SourcePlatform: "sms",
	}); err != nil {
		t.Fatalf("seed other reply target: %v", err)
	}

	// 2. Commit text and media replies targeting tmp_v2_<requestID> BEFORE echo arrives.
	mediaPayload := []byte("tmp-v2-reply-jpeg-bytes")
	firstTextResp := postTextWithReply(t, "tmp-v2-reply-text-key", "replying to tmp_v2", tmpV2ID)
	assertA3Status(t, firstTextResp, http.StatusOK)
	firstText := decodeA3JSON[v1SubmissionResponse](t, firstTextResp.body)

	firstMediaResp := postMediaWithReply(t, "tmp-v2-reply-media-key", "media reply to tmp_v2", tmpV2ID, mediaPayload)
	assertA3Status(t, firstMediaResp, http.StatusOK)
	firstMedia := decodeA3JSON[v1SubmissionResponse](t, firstMediaResp.body)

	verifyTmpV2Replays := func(t *testing.T, phase string) {
		t.Helper()
		rt := postTextWithReply(t, "tmp-v2-reply-text-key", "replying to tmp_v2", tmpV2ID)
		assertA3Status(t, rt, http.StatusOK)
		rtSub := decodeA3JSON[v1SubmissionResponse](t, rt.body)
		if !rtSub.Deduplicated || rtSub.OutboxID != firstText.OutboxID {
			t.Fatalf("%s text replay = %+v, want deduplicated %q", phase, rtSub, firstText.OutboxID)
		}

		rm := postMediaWithReply(t, "tmp-v2-reply-media-key", "media reply to tmp_v2", tmpV2ID, mediaPayload)
		assertA3Status(t, rm, http.StatusOK)
		rmSub := decodeA3JSON[v1SubmissionResponse](t, rm.body)
		if !rmSub.Deduplicated || rmSub.OutboxID != firstMedia.OutboxID {
			t.Fatalf("%s media replay = %+v, want deduplicated %q", phase, rmSub, firstMedia.OutboxID)
		}

		// Mutated payload or different reply target must still conflict (409).
		assertA3Status(t, postTextWithReply(t, "tmp-v2-reply-text-key", "mutated reply", tmpV2ID), http.StatusConflict)
		assertA3Status(t, postTextWithReply(t, "tmp-v2-reply-text-key", "replying to tmp_v2", "gm-other-reply-target"), http.StatusConflict)
		assertA3Status(t, postMediaWithReply(t, "tmp-v2-reply-media-key", "mutated caption", tmpV2ID, mediaPayload), http.StatusConflict)
		assertA3Status(t, postMediaWithReply(t, "tmp-v2-reply-media-key", "media reply to tmp_v2", "gm-other-reply-target", mediaPayload), http.StatusConflict)
	}

	// Phase 1: Before legacy echo arrives.
	verifyTmpV2Replays(t, "before-legacy-echo")

	// Phase 2: Exact canonical echo arrives in legacy (retaining tmp_v2_ row + alias),
	// while v2 ingest has NOT processed the canonical echo yet.
	const canonicalEchoID = "gm-canon-parent-echo"
	if err := h.legacy.UpsertMessage(&db.Message{
		MessageID: canonicalEchoID, ConversationID: legacyID, Body: "parent message",
		TimestampMS: nowMS + 500, Status: "OUTGOING_DELIVERED", IsFromMe: true, SourcePlatform: "sms",
	}); err != nil {
		t.Fatalf("seed canonical echo in legacy: %v", err)
	}
	if err := h.legacy.EnsureOutgoingTmpAliasEchoed(tmpV2ID, canonicalEchoID); err != nil {
		t.Fatalf("EnsureOutgoingTmpAliasEchoed(): %v", err)
	}
	verifyTmpV2Replays(t, "after-legacy-echo-retained-tmp-v2-before-v2-ingest")

	// Phase 3: Legacy echo reconciliation deletes the tmp_v2_ row, leaving only the
	// alias -> canonicalEchoID while v2 ingest STILL has not processed the echo.
	if err := h.legacy.DeleteMessageByID(tmpV2ID); err != nil {
		t.Fatalf("DeleteMessageByID(tmp_v2_): %v", err)
	}
	verifyTmpV2Replays(t, "after-legacy-echo-deleted-tmp-v2-before-v2-ingest")

	// Phase 3b: Submit FRESH text and captioned-media replies referencing tmp_v2_
	// during the delayed v2-ingest interval. They must mirror and dispatch with
	// the canonical echo ID (never the temporary transport request ID), while
	// keeping BOTH pre-echo and canonical-copy replays working side by side.
	freshMediaPayload := []byte("fresh-delayed-ingest-jpeg")
	freshTextResp := postTextWithReply(t, "tmp-v2-fresh-text-delayed-key", "fresh text during delayed v2 ingest", tmpV2ID)
	assertA3Status(t, freshTextResp, http.StatusOK)
	freshText := decodeA3JSON[v1SubmissionResponse](t, freshTextResp.body)
	if freshText.Deduplicated {
		t.Fatalf("freshText = %+v, want Deduplicated=false", freshText)
	}

	freshMediaResp := postMediaWithReply(t, "tmp-v2-fresh-media-delayed-key", "fresh media during delayed v2 ingest", tmpV2ID, freshMediaPayload)
	assertA3Status(t, freshMediaResp, http.StatusOK)
	freshMedia := decodeA3JSON[v1SubmissionResponse](t, freshMediaResp.body)
	if freshMedia.Deduplicated {
		t.Fatalf("freshMedia = %+v, want Deduplicated=false", freshMedia)
	}

	// Dispatch all queued sends and verify BOTH the original pre-echo replies AND
	// the fresh delayed-ingest replies quote canonicalEchoID (never the temporary request ID).
	if _, err := h.service.DispatchDue(context.Background(), 20); err != nil {
		t.Fatalf("DispatchDue(delayed v2 ingest): %v", err)
	}
	var foundOrigTextQuote, foundFreshTextQuote, foundOrigMediaQuote, foundFreshMediaQuote bool
	for _, req := range h.sender.snapshotRequests() {
		switch req.Body {
		case "replying to tmp_v2":
			foundOrigTextQuote = true
			if req.ReplyTo == nil || req.ReplyTo.RemoteID != canonicalEchoID {
				t.Fatalf("original pre-echo text ReplyTo = %+v, want RemoteID=%q (not temporary request ID)", req.ReplyTo, canonicalEchoID)
			}
		case "fresh text during delayed v2 ingest":
			foundFreshTextQuote = true
			if req.ReplyTo == nil || req.ReplyTo.RemoteID != canonicalEchoID {
				t.Fatalf("fresh text ReplyTo = %+v, want RemoteID=%q (not temporary request ID)", req.ReplyTo, canonicalEchoID)
			}
		}
	}
	if !foundOrigTextQuote || !foundFreshTextQuote {
		t.Fatalf("text replies dispatched: orig=%v fresh=%v, want both true", foundOrigTextQuote, foundFreshTextQuote)
	}
	mediaSender, ok := h.registry.media.(*a3MediaSender)
	if !ok {
		t.Fatalf("h.registry.media = %T, want *a3MediaSender", h.registry.media)
	}
	for _, req := range mediaSender.snapshotRequests() {
		switch req.Caption {
		case "media reply to tmp_v2":
			foundOrigMediaQuote = true
			if req.ReplyTo == nil || req.ReplyTo.RemoteID != canonicalEchoID {
				t.Fatalf("original pre-echo media ReplyTo = %+v, want RemoteID=%q (not temporary request ID)", req.ReplyTo, canonicalEchoID)
			}
		case "fresh media during delayed v2 ingest":
			foundFreshMediaQuote = true
			if req.ReplyTo == nil || req.ReplyTo.RemoteID != canonicalEchoID {
				t.Fatalf("fresh media ReplyTo = %+v, want RemoteID=%q (not temporary request ID)", req.ReplyTo, canonicalEchoID)
			}
		}
	}
	if !foundOrigMediaQuote || !foundFreshMediaQuote {
		t.Fatalf("media replies dispatched: orig=%v fresh=%v, want both true", foundOrigMediaQuote, foundFreshMediaQuote)
	}

	verifyCanonicalCopyReplays := func(t *testing.T, phase string) {
		t.Helper()
		ft := postTextWithReply(t, "tmp-v2-fresh-text-delayed-key", "fresh text during delayed v2 ingest", tmpV2ID)
		assertA3Status(t, ft, http.StatusOK)
		ftSub := decodeA3JSON[v1SubmissionResponse](t, ft.body)
		if !ftSub.Deduplicated || ftSub.OutboxID != freshText.OutboxID {
			t.Fatalf("%s canonical-copy text replay = %+v, want deduplicated %q", phase, ftSub, freshText.OutboxID)
		}
		fm := postMediaWithReply(t, "tmp-v2-fresh-media-delayed-key", "fresh media during delayed v2 ingest", tmpV2ID, freshMediaPayload)
		assertA3Status(t, fm, http.StatusOK)
		fmSub := decodeA3JSON[v1SubmissionResponse](t, fm.body)
		if !fmSub.Deduplicated || fmSub.OutboxID != freshMedia.OutboxID {
			t.Fatalf("%s canonical-copy media replay = %+v, want deduplicated %q", phase, fmSub, freshMedia.OutboxID)
		}
		assertA3Status(t, postTextWithReply(t, "tmp-v2-fresh-text-delayed-key", "mutated fresh text", tmpV2ID), http.StatusConflict)
		assertA3Status(t, postTextWithReply(t, "tmp-v2-fresh-text-delayed-key", "fresh text during delayed v2 ingest", "gm-other-reply-target"), http.StatusConflict)
		assertA3Status(t, postMediaWithReply(t, "tmp-v2-fresh-media-delayed-key", "mutated fresh media", tmpV2ID, freshMediaPayload), http.StatusConflict)
		assertA3Status(t, postMediaWithReply(t, "tmp-v2-fresh-media-delayed-key", "fresh media during delayed v2 ingest", "gm-other-reply-target", freshMediaPayload), http.StatusConflict)
	}

	// Both pre-echo replies AND canonical-copy replies must replay cleanly while
	// both v2 target rows coexist.
	verifyTmpV2Replays(t, "coexisting-parent-and-canonical-copy")
	verifyCanonicalCopyReplays(t, "coexisting-parent-and-canonical-copy")

	// Phase 3c: V2 ingest finally processes the parent echo, enriching the parent
	// outbox row from its provisional request ID to canonicalEchoID and merging +
	// deleting the mirrored legacy-reply copy via repointLocalMessage.
	echoOutcome, err := h.service.ObserveTransportEcho(context.Background(), messaging.TransportEcho{
		AccountID:          "google-primary",
		TransportRequestID: parentRow.TransportRequestID,
		RemoteMessageID:    canonicalEchoID,
	})
	if err != nil || echoOutcome != messaging.EchoEnriched {
		t.Fatalf("ObserveTransportEcho(parent) = (%q, %v), want (enriched, nil)", echoOutcome, err)
	}
	msgRepo, err := sqlite.NewMessageRepository(h.v2, time.Now)
	if err != nil {
		t.Fatalf("NewMessageRepository(): %v", err)
	}
	canonicalMsg, err := msgRepo.GetMessageByRemote(context.Background(), "google-primary", v2ConvID, canonicalEchoID)
	if err != nil || canonicalMsg.MessageID != parentSub.LocalMessageID {
		t.Fatalf("GetMessageByRemote(%q) after parent echo = (%+v, %v), want surviving parent %q", canonicalEchoID, canonicalMsg, err, parentSub.LocalMessageID)
	}
	// Both pre-echo replies AND previously committed canonical-copy replies must
	// continue replaying cleanly after repointLocalMessage deleted the copy.
	verifyTmpV2Replays(t, "after-v2-parent-echo-repoint")
	verifyCanonicalCopyReplays(t, "after-v2-parent-echo-repoint")

	// Phase 4: Even after displacing the adopted conversation after parent echo
	// enrichment, read-only replay succeeds for both pre-echo and canonical-copy replies.
	if _, err := h.v2.DisplaceConversationRemoteID("google-primary", legacyID, nowMS+2000); err != nil {
		t.Fatalf("DisplaceConversationRemoteID(): %v", err)
	}
	verifyTmpV2Replays(t, "after-v2-parent-echo-repoint-and-displaced")
	verifyCanonicalCopyReplays(t, "after-v2-parent-echo-repoint-and-displaced")
}

func TestV1LegacyMixedAliasReplyReplayAcrossParentEchoRepoint(t *testing.T) {
	for _, tc := range []struct {
		name          string
		firstIsTmpV2  bool
		secondIsTmpV2 bool
	}{
		{name: "tmp_v2 creates mirror then canonical reuses it", firstIsTmpV2: true, secondIsTmpV2: false},
		{name: "canonical creates mirror then tmp_v2 reuses it", firstIsTmpV2: false, secondIsTmpV2: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newA3Harness(t, true)
			h.sender.mu.Lock()
			h.sender.returnRequestID = true
			h.sender.mu.Unlock()
			nowMS := time.Now().UnixMilli()
			const legacyID = "google-mixed-alias-thread"
			v2ConvID := v2keys.DeriveID("conversation", "google-primary", legacyID)

			if err := h.legacy.UpsertConversation(&db.Conversation{
				ConversationID: legacyID, Name: "Alice",
				Participants:  `[{"name":"Alice","number":"+15550001111"}]`,
				LastMessageTS: nowMS, SourcePlatform: "sms",
			}); err != nil {
				t.Fatalf("legacy.UpsertConversation(): %v", err)
			}
			if err := h.v2.UpsertAccount(sqlite.Account{
				AccountID: "google-primary", BridgeKey: "google_messages", DisplayName: "Google Messages",
				Mode: sqlite.AccountModeLive, Enabled: true, ConfigJSON: "{}",
				CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
			}); err != nil {
				t.Fatalf("UpsertAccount(): %v", err)
			}
			if err := h.v2.UpsertConversation(sqlite.Conversation{
				ConversationID: v2ConvID, AccountID: "google-primary", RemoteConversationID: legacyID,
				Kind: sqlite.ConversationKindDirect, Title: "Alice",
				NotificationMode: sqlite.NotificationModeAll, MetadataJSON: "{}",
				CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
			}); err != nil {
				t.Fatalf("v2.UpsertConversation(): %v", err)
			}
			const aliceID = "http-mixed-alias-alice"
			if err := h.v2.UpsertIdentity(sqlite.Identity{
				IdentityID: aliceID, AccountID: "google-primary", Kind: sqlite.IdentityKind("e164"),
				CanonicalValue: "+15550001111", RawValue: "+15550001111", DisplayName: "Alice",
				MetadataJSON: "{}", CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
			}); err != nil {
				t.Fatalf("v2.UpsertIdentity(Alice): %v", err)
			}
			if err := h.v2.ReplaceConversationParticipants(v2ConvID, []sqlite.ConversationParticipant{{
				AccountID: "google-primary", ConversationID: v2ConvID, IdentityID: aliceID,
				Role: sqlite.ParticipantRoleMember, DisplayName: "Alice", IsActive: true,
			}}); err != nil {
				t.Fatalf("v2.ReplaceConversationParticipants(Alice): %v", err)
			}

			postTextWithReply := func(t *testing.T, key, body, replyToID string) a3HTTPResponse {
				t.Helper()
				fields := map[string]string{
					"conversation_id": legacyID,
					"body":            body,
					"idempotency_key": key,
				}
				if replyToID != "" {
					fields["reply_to_id"] = replyToID
				}
				raw, err := json.Marshal(fields)
				if err != nil {
					t.Fatal(err)
				}
				return h.request(t, http.MethodPost, "/api/v1/outbox/messages", "application/json", raw)
			}
			postMediaWithReply := func(t *testing.T, key, caption, replyToID string, payload []byte) a3HTTPResponse {
				t.Helper()
				var buf bytes.Buffer
				w := multipart.NewWriter(&buf)
				if err := w.WriteField("conversation_id", legacyID); err != nil {
					t.Fatal(err)
				}
				if err := w.WriteField("idempotency_key", key); err != nil {
					t.Fatal(err)
				}
				if err := w.WriteField("caption", caption); err != nil {
					t.Fatal(err)
				}
				if replyToID != "" {
					if err := w.WriteField("reply_to_id", replyToID); err != nil {
						t.Fatal(err)
					}
				}
				part, err := w.CreateFormFile("file", "mixed.jpg")
				if err != nil {
					t.Fatal(err)
				}
				if _, err := part.Write(payload); err != nil {
					t.Fatal(err)
				}
				if err := w.Close(); err != nil {
					t.Fatal(err)
				}
				return h.request(t, http.MethodPost, "/api/v1/outbox/media", w.FormDataContentType(), buf.Bytes())
			}

			// 1. Commit & dispatch parent message (confirmed with provisional request ID).
			parentResp := postTextWithReply(t, "mixed-parent-key", "parent msg", "")
			assertA3Status(t, parentResp, http.StatusOK)
			parentSub := decodeA3JSON[v1SubmissionResponse](t, parentResp.body)
			if _, err := h.service.DispatchDue(context.Background(), 10); err != nil {
				t.Fatalf("DispatchDue(parent): %v", err)
			}
			outboxRepo, err := sqlite.NewOutboxRepository(h.v2, time.Now)
			if err != nil {
				t.Fatalf("NewOutboxRepository(): %v", err)
			}
			parentRow, err := outboxRepo.FindByID(context.Background(), parentSub.OutboxID)
			if err != nil {
				t.Fatalf("FindByID(parent): %v", err)
			}

			// 2. Legacy receives exact canonical echo while v2 ingest lags.
			tmpV2ID := db.GoogleV2PlaceholderID(parentRow.TransportRequestID)
			const canonicalEchoID = "gm-mixed-canon-echo"
			if err := h.legacy.UpsertMessage(&db.Message{
				MessageID: canonicalEchoID, ConversationID: legacyID, Body: "parent msg",
				TimestampMS: nowMS + 500, Status: "OUTGOING_DELIVERED", IsFromMe: true, SourcePlatform: "sms",
			}); err != nil {
				t.Fatalf("seed canonical echo: %v", err)
			}
			if err := h.legacy.EnsureOutgoingTmpAliasEchoed(tmpV2ID, canonicalEchoID); err != nil {
				t.Fatalf("EnsureOutgoingTmpAliasEchoed(): %v", err)
			}
			if err := h.legacy.UpsertMessage(&db.Message{
				MessageID: "gm-mixed-other", ConversationID: legacyID, Body: "other",
				TimestampMS: nowMS - 1000, Status: "delivered", IsFromMe: true, SourcePlatform: "sms",
			}); err != nil {
				t.Fatalf("seed other target: %v", err)
			}

			firstTarget := canonicalEchoID
			if tc.firstIsTmpV2 {
				firstTarget = tmpV2ID
			}
			secondTarget := canonicalEchoID
			if tc.secondIsTmpV2 {
				secondTarget = tmpV2ID
			}

			// 3. First reply creates the legacy-reply copy; second reply uses the other
			// alias and reuses the same copy via GetMessageByRemote.
			mediaPayload := []byte("mixed-alias-jpeg-bytes")
			firstTextResp := postTextWithReply(t, "mixed-text-key", "first mixed text", firstTarget)
			assertA3Status(t, firstTextResp, http.StatusOK)
			firstText := decodeA3JSON[v1SubmissionResponse](t, firstTextResp.body)

			secondMediaResp := postMediaWithReply(t, "mixed-media-key", "second mixed media", secondTarget, mediaPayload)
			assertA3Status(t, secondMediaResp, http.StatusOK)
			secondMedia := decodeA3JSON[v1SubmissionResponse](t, secondMediaResp.body)

			// 4. V2 ingest processes parent echo, deleting the legacy-reply copy via repointLocalMessage.
			echoOutcome, err := h.service.ObserveTransportEcho(context.Background(), messaging.TransportEcho{
				AccountID:          "google-primary",
				TransportRequestID: parentRow.TransportRequestID,
				RemoteMessageID:    canonicalEchoID,
			})
			if err != nil || echoOutcome != messaging.EchoEnriched {
				t.Fatalf("ObserveTransportEcho(parent) = (%q, %v), want (enriched, nil)", echoOutcome, err)
			}
			msgRepo, err := sqlite.NewMessageRepository(h.v2, time.Now)
			if err != nil {
				t.Fatalf("NewMessageRepository(): %v", err)
			}
			surviving, err := msgRepo.GetMessageByRemote(context.Background(), "google-primary", v2ConvID, canonicalEchoID)
			if err != nil || surviving.MessageID != parentSub.LocalMessageID {
				t.Fatalf("surviving message after repoint = (%+v, %v), want parent %q", surviving, err, parentSub.LocalMessageID)
			}

			verifyMixed := func(t *testing.T, phase string) {
				t.Helper()
				rt := postTextWithReply(t, "mixed-text-key", "first mixed text", firstTarget)
				assertA3Status(t, rt, http.StatusOK)
				rtSub := decodeA3JSON[v1SubmissionResponse](t, rt.body)
				if !rtSub.Deduplicated || rtSub.OutboxID != firstText.OutboxID {
					t.Fatalf("%s text replay (%q) = %+v, want deduplicated %q", phase, firstTarget, rtSub, firstText.OutboxID)
				}
				rm := postMediaWithReply(t, "mixed-media-key", "second mixed media", secondTarget, mediaPayload)
				assertA3Status(t, rm, http.StatusOK)
				rmSub := decodeA3JSON[v1SubmissionResponse](t, rm.body)
				if !rmSub.Deduplicated || rmSub.OutboxID != secondMedia.OutboxID {
					t.Fatalf("%s media replay (%q) = %+v, want deduplicated %q", phase, secondTarget, rmSub, secondMedia.OutboxID)
				}
				assertA3Status(t, postTextWithReply(t, "mixed-text-key", "mutated", firstTarget), http.StatusConflict)
				assertA3Status(t, postTextWithReply(t, "mixed-text-key", "first mixed text", "gm-mixed-other"), http.StatusConflict)
				assertA3Status(t, postMediaWithReply(t, "mixed-media-key", "mutated", secondTarget, mediaPayload), http.StatusConflict)
				assertA3Status(t, postMediaWithReply(t, "mixed-media-key", "second mixed media", "gm-mixed-other", mediaPayload), http.StatusConflict)
			}

			verifyMixed(t, "after-repoint")
			if _, err := h.v2.DisplaceConversationRemoteID("google-primary", legacyID, nowMS+2000); err != nil {
				t.Fatalf("DisplaceConversationRemoteID(): %v", err)
			}
			verifyMixed(t, "after-repoint-and-displaced")
		})
	}
}

func TestV1LegacyReplyToIngestedImageEchoReplayAfterFinalizationAndDisplacement(t *testing.T) {
	h := newA3Harness(t, true)
	nowMS := time.Now().UnixMilli()
	const legacyID = "google-ingest-image-echo-thread"
	v2ConvID := v2keys.DeriveID("conversation", "google-primary", legacyID)

	if err := h.legacy.UpsertConversation(&db.Conversation{
		ConversationID: legacyID,
		Name:           "Alice",
		Participants:   `[{"name":"Alice","number":"+15550001111"}]`,
		LastMessageTS:  nowMS,
		SourcePlatform: "sms",
	}); err != nil {
		t.Fatalf("legacy.UpsertConversation(): %v", err)
	}
	if err := h.v2.UpsertAccount(sqlite.Account{
		AccountID: "google-primary", BridgeKey: "google_messages", DisplayName: "Google Messages",
		Mode: sqlite.AccountModeLive, Enabled: true, ConfigJSON: "{}",
		CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
	}); err != nil {
		t.Fatalf("UpsertAccount(): %v", err)
	}
	if err := h.v2.UpsertConversation(sqlite.Conversation{
		ConversationID: v2ConvID, AccountID: "google-primary", RemoteConversationID: legacyID,
		Kind: sqlite.ConversationKindDirect, Title: "Alice",
		NotificationMode: sqlite.NotificationModeAll, MetadataJSON: "{}",
		CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
	}); err != nil {
		t.Fatalf("v2.UpsertConversation(): %v", err)
	}
	const aliceID = "http-ingest-img-alice"
	if err := h.v2.UpsertIdentity(sqlite.Identity{
		IdentityID: aliceID, AccountID: "google-primary", Kind: sqlite.IdentityKind("e164"),
		CanonicalValue: "+15550001111", RawValue: "+15550001111", DisplayName: "Alice",
		MetadataJSON: "{}", CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
	}); err != nil {
		t.Fatalf("v2.UpsertIdentity(Alice): %v", err)
	}
	if err := h.v2.ReplaceConversationParticipants(v2ConvID, []sqlite.ConversationParticipant{{
		AccountID: "google-primary", ConversationID: v2ConvID, IdentityID: aliceID,
		Role: sqlite.ParticipantRoleMember, DisplayName: "Alice", IsActive: true,
	}}); err != nil {
		t.Fatalf("v2.ReplaceConversationParticipants(Alice): %v", err)
	}

	postTextWithReply := func(t *testing.T, key, body, replyToID string) a3HTTPResponse {
		t.Helper()
		fields := map[string]string{
			"conversation_id": legacyID,
			"body":            body,
			"idempotency_key": key,
		}
		if replyToID != "" {
			fields["reply_to_id"] = replyToID
		}
		raw, err := json.Marshal(fields)
		if err != nil {
			t.Fatal(err)
		}
		return h.request(t, http.MethodPost, "/api/v1/outbox/messages", "application/json", raw)
	}
	postMediaWithReply := func(t *testing.T, key, caption, replyToID string, payload []byte) a3HTTPResponse {
		t.Helper()
		var buf bytes.Buffer
		w := multipart.NewWriter(&buf)
		if err := w.WriteField("conversation_id", legacyID); err != nil {
			t.Fatal(err)
		}
		if err := w.WriteField("idempotency_key", key); err != nil {
			t.Fatal(err)
		}
		if caption != "" {
			if err := w.WriteField("caption", caption); err != nil {
				t.Fatal(err)
			}
		}
		if replyToID != "" {
			if err := w.WriteField("reply_to_id", replyToID); err != nil {
				t.Fatal(err)
			}
		}
		part, err := w.CreateFormFile("file", "reply.jpg")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := part.Write(payload); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		return h.request(t, http.MethodPost, "/api/v1/outbox/media", w.FormDataContentType(), buf.Bytes())
	}

	// 1. Submit a captioned Google media send on the adopted thread and dispatch
	// it returning Google's provisional transport_request_id.
	mediaSender, ok := h.registry.media.(*a3MediaSender)
	if !ok {
		t.Fatalf("h.registry.media = %T, want *a3MediaSender", h.registry.media)
	}
	mediaSender.mu.Lock()
	mediaSender.returnRequestID = true
	mediaSender.mu.Unlock()
	parentResp := postMediaWithReply(t, "ingest-parent-media-key", "parent photo caption", "", []byte("parent-photo-bytes"))
	assertA3Status(t, parentResp, http.StatusOK)
	parentSub := decodeA3JSON[v1SubmissionResponse](t, parentResp.body)
	if _, err := h.service.DispatchDue(context.Background(), 10); err != nil {
		t.Fatalf("DispatchDue(parent media): %v", err)
	}

	outboxRepo, err := sqlite.NewOutboxRepository(h.v2, time.Now)
	if err != nil {
		t.Fatalf("NewOutboxRepository(): %v", err)
	}
	parentRow, err := outboxRepo.FindByID(context.Background(), parentSub.OutboxID)
	if err != nil {
		t.Fatalf("FindByID(parent): %v", err)
	}

	// 2. Live ingest projects the image echo separately under its derived v2
	// message ID (matching internal/ingest/worker.go:2216) before reconciliation
	// pairs it into the optimistic parent row.
	const imageEchoID = "gm-ingested-image-echo-1"
	ingestedEchoV2ID := v2keys.DeriveID("message", "google-primary", legacyID+"\x1f"+imageEchoID)
	msgRepo, err := sqlite.NewMessageRepository(h.v2, time.Now)
	if err != nil {
		t.Fatalf("NewMessageRepository(): %v", err)
	}
	if _, err := msgRepo.AppendInbox(context.Background(), sqlite.InboxRecord{
		InboxID: "inbox-ingested-image-echo", AccountID: "google-primary", Generation: 1,
		DedupeKey: "ingested-image-echo-1", Codec: "test", CodecVersion: 1, Payload: []byte("{}"),
	}); err != nil {
		t.Fatalf("AppendInbox(): %v", err)
	}
	if err := msgRepo.ProjectMessage(context.Background(), sqlite.MessageProjection{
		InboxID: "inbox-ingested-image-echo",
		Message: sqlite.Message{
			MessageID: ingestedEchoV2ID, ConversationID: v2ConvID, AccountID: "google-primary",
			RemoteMessageID: imageEchoID, Direction: sqlite.MessageDirectionOutgoing, Body: "",
			State: sqlite.MessageStateActive, OccurredAtMS: nowMS + 500,
		},
	}); err != nil {
		t.Fatalf("ProjectMessage(ingested image echo): %v", err)
	}
	if err := h.legacy.UpsertMessage(&db.Message{
		MessageID: imageEchoID, ConversationID: legacyID, Body: "",
		TimestampMS: nowMS + 500, Status: "OUTGOING_DELIVERED", IsFromMe: true, SourcePlatform: "sms",
	}); err != nil {
		t.Fatalf("legacy.UpsertMessage(image echo): %v", err)
	}
	if err := h.legacy.UpsertMessage(&db.Message{
		MessageID: "gm-ingest-other", ConversationID: legacyID, Body: "other",
		TimestampMS: nowMS - 1000, Status: "delivered", IsFromMe: true, SourcePlatform: "sms",
	}); err != nil {
		t.Fatalf("legacy.UpsertMessage(other): %v", err)
	}

	// 3. Submit text & media replies referencing imageEchoID while the separate
	// ingested row exists; their payload hashes incorporate ingestedEchoV2ID.
	replyMediaBytes := []byte("reply-to-ingested-image-bytes")
	textReplyResp := postTextWithReply(t, "reply-ingested-img-text-key", "nice photo!", imageEchoID)
	assertA3Status(t, textReplyResp, http.StatusOK)
	textReply := decodeA3JSON[v1SubmissionResponse](t, textReplyResp.body)

	mediaReplyResp := postMediaWithReply(t, "reply-ingested-img-media-key", "reply pic!", imageEchoID, replyMediaBytes)
	assertA3Status(t, mediaReplyResp, http.StatusOK)
	mediaReply := decodeA3JSON[v1SubmissionResponse](t, mediaReplyResp.body)

	// 4. Finalization reconciles the parent media send with imageEchoID, deleting
	// ingestedEchoV2ID via repointLocalMessage while keeping parentSub.LocalMessageID.
	outcome, err := h.service.ObserveTransportEcho(context.Background(), messaging.TransportEcho{
		AccountID:          "google-primary",
		TransportRequestID: parentRow.TransportRequestID,
		RemoteMessageID:    imageEchoID,
	})
	if err != nil || outcome != messaging.EchoEnriched {
		t.Fatalf("ObserveTransportEcho(image echo) = (%q, %v), want (enriched, nil)", outcome, err)
	}
	surviving, err := msgRepo.GetMessageByRemote(context.Background(), "google-primary", v2ConvID, imageEchoID)
	if err != nil || surviving.MessageID != parentSub.LocalMessageID {
		t.Fatalf("surviving message after repoint = (%+v, %v), want parent %q", surviving, err, parentSub.LocalMessageID)
	}
	if _, err := msgRepo.GetMessage(context.Background(), ingestedEchoV2ID); !errors.Is(err, sqlite.ErrNotFound) {
		t.Fatalf("GetMessage(ingestedEchoV2ID) error = %v, want ErrNotFound after repoint", err)
	}

	verifyReplies := func(t *testing.T, phase string) {
		t.Helper()
		rt := postTextWithReply(t, "reply-ingested-img-text-key", "nice photo!", imageEchoID)
		assertA3Status(t, rt, http.StatusOK)
		rtSub := decodeA3JSON[v1SubmissionResponse](t, rt.body)
		if !rtSub.Deduplicated || rtSub.OutboxID != textReply.OutboxID {
			t.Fatalf("%s text replay = %+v, want deduplicated %q", phase, rtSub, textReply.OutboxID)
		}
		rm := postMediaWithReply(t, "reply-ingested-img-media-key", "reply pic!", imageEchoID, replyMediaBytes)
		assertA3Status(t, rm, http.StatusOK)
		rmSub := decodeA3JSON[v1SubmissionResponse](t, rm.body)
		if !rmSub.Deduplicated || rmSub.OutboxID != mediaReply.OutboxID {
			t.Fatalf("%s media replay = %+v, want deduplicated %q", phase, rmSub, mediaReply.OutboxID)
		}
		assertA3Status(t, postTextWithReply(t, "reply-ingested-img-text-key", "mutated", imageEchoID), http.StatusConflict)
		assertA3Status(t, postTextWithReply(t, "reply-ingested-img-text-key", "nice photo!", "gm-ingest-other"), http.StatusConflict)
		assertA3Status(t, postMediaWithReply(t, "reply-ingested-img-media-key", "mutated", imageEchoID, replyMediaBytes), http.StatusConflict)
		assertA3Status(t, postMediaWithReply(t, "reply-ingested-img-media-key", "reply pic!", "gm-ingest-other", replyMediaBytes), http.StatusConflict)
	}

	verifyReplies(t, "after-finalization-repoint")
	if _, err := h.v2.DisplaceConversationRemoteID("google-primary", legacyID, nowMS+2000); err != nil {
		t.Fatalf("DisplaceConversationRemoteID(): %v", err)
	}
	verifyReplies(t, "after-finalization-repoint-and-displaced")
}
