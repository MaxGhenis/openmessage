package web

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/media"
	"github.com/maxghenis/openmessage/internal/messaging"
	"github.com/maxghenis/openmessage/internal/storage/blob"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
	"github.com/maxghenis/openmessage/internal/v2wire"
)

// V2Options contains the opt-in Wave-3 send stack. A nil value means the v2
// routes remain mounted but disabled, which preserves a stable local API shape
// while OPENMESSAGES_V2_SEND is off.
type V2Options struct {
	Service  *messaging.MessageService
	Media    *media.Service
	V2Store  *sqlite.Store
	Blobs    *blob.BlobStore
	Registry bridge.Registry

	// ReactSettleTimeout bounds how long POST /api/react waits for a reaction
	// to settle on a v2-primary daemon. Zero means reactSettleTimeout.
	ReactSettleTimeout time.Duration
}

type v1API struct {
	legacy  *db.Store
	logger  zerolog.Logger
	v2      *V2Options
	primary bool
	// reactSettle bounds how long POST /api/react waits for a reaction to
	// settle on a v2-primary daemon.
	reactSettle time.Duration
}

// reactSettleTimeout is the default reactSettle. It stays under the 10s
// request timeout of localapi clients, which report a slower answer as the
// app not running.
const reactSettleTimeout = 8 * time.Second

// transport_called / transport_called_at_ms on the outbox responses below:
// transport_called is true once the current dispatch attempt has started its
// transport call (the message may already have reached the recipient; it can
// no longer be canceled). It is false outside that window, including for a
// dispatching row that was leased but not yet handed over. It is always
// present (no omitempty), so its presence tells a client that this app
// reports the call; daemons that predate it omit the field, and clients must
// then treat a dispatching row as possibly in flight.
// transport_called_at_ms is when the call started, present only while
// transport_called is true.

type v1SubmissionResponse struct {
	OutboxID            string                `json:"outbox_id"`
	LocalMessageID      string                `json:"local_message_id"`
	State               messaging.OutboxState `json:"state"`
	ScheduledForMS      int64                 `json:"scheduled_for_ms"`
	ExpiresAtMS         int64                 `json:"expires_at_ms,omitempty"`
	TransportCalled     bool                  `json:"transport_called"`
	TransportCalledAtMS int64                 `json:"transport_called_at_ms,omitempty"`
	Deduplicated        bool                  `json:"deduplicated"`
}

type v1DeliveryResponse struct {
	OutboxID        string                `json:"outbox_id"`
	AccountID       string                `json:"account_id,omitempty"`
	ConversationID  string                `json:"conversation_id,omitempty"`
	Platform        string                `json:"platform,omitempty"`
	State           messaging.OutboxState `json:"state"`
	LocalMessageID  string                `json:"local_message_id,omitempty"`
	RemoteMessageID string                `json:"remote_message_id,omitempty"`
	ErrorClass      string                `json:"error_class,omitempty"`
	ErrorCode       string                `json:"error_code,omitempty"`
	Warning         string                `json:"warning,omitempty"`
	ExpiresAtMS     int64                 `json:"expires_at_ms,omitempty"`
	Expired         bool                  `json:"expired,omitempty"`
	// TransportCalled and TransportCalledAtMS: see the note above
	// v1SubmissionResponse.
	TransportCalled     bool  `json:"transport_called"`
	TransportCalledAtMS int64 `json:"transport_called_at_ms,omitempty"`
}

type v1PendingResponse struct {
	OutboxID       string                `json:"outbox_id"`
	AccountID      string                `json:"account_id"`
	ConversationID string                `json:"conversation_id"`
	Kind           sqlite.OutboxKind     `json:"kind"`
	State          messaging.OutboxState `json:"state"`
	ScheduledForMS int64                 `json:"scheduled_for_ms"`
	NextAttemptMS  *int64                `json:"next_attempt_at_ms,omitempty"`
	ExpiresAtMS    int64                 `json:"expires_at_ms,omitempty"`
	// TransportCalled and TransportCalledAtMS: see the note above
	// v1SubmissionResponse.
	TransportCalled     bool   `json:"transport_called"`
	TransportCalledAtMS int64  `json:"transport_called_at_ms,omitempty"`
	AttemptCount        int64  `json:"attempt_count"`
	CreatedAtMS         int64  `json:"created_at_ms"`
	Summary             string `json:"summary"`
	ErrorClass          string `json:"error_class,omitempty"`
	ErrorCode           string `json:"error_code,omitempty"`
}

func registerV1Routes(mux *http.ServeMux, legacy *db.Store, logger zerolog.Logger, v2 *V2Options, primary bool) *v1API {
	api := &v1API{legacy: legacy, logger: logger, v2: v2, primary: primary, reactSettle: reactSettleTimeout}
	if v2 != nil && v2.ReactSettleTimeout > 0 {
		api.reactSettle = v2.ReactSettleTimeout
	}

	mux.HandleFunc("POST /api/v1/outbox/messages", api.submitText)
	mux.HandleFunc("POST /api/v1/outbox/media", api.submitMedia)
	mux.HandleFunc("POST /api/v1/outbox/reactions", api.submitReaction)
	mux.HandleFunc("GET /api/v1/outbox", api.listPending)
	mux.HandleFunc("GET /api/v1/outbox/{id}", api.getDelivery)
	mux.HandleFunc("POST /api/v1/outbox/{id}/cancel", api.cancel)
	mux.HandleFunc("POST /api/v1/outbox/{id}/retry", api.retry)
	mux.HandleFunc("POST /api/v1/outbox/{id}/send-again", api.sendAgain)
	mux.HandleFunc("POST /api/v1/outbox/{id}/repair", api.repair)
	mux.HandleFunc("GET /api/v1/outbox/{id}/media", api.outboxMedia)
	mux.HandleFunc("GET /api/v1/messages/{id}/attachments/{ordinal}", api.messageAttachment)
	mux.HandleFunc("PUT /api/v1/messages/{id}/attachments/{ordinal}", api.importMessageAttachment)

	// Keep the whole versioned namespace deterministic while the flag is off,
	// including paths introduced by a newer client than this daemon knows.
	mux.HandleFunc("/api/v1", api.v1Fallback)
	mux.HandleFunc("/api/v1/", api.v1Fallback)
	return api
}

func (a *v1API) v1Fallback(w http.ResponseWriter, _ *http.Request) {
	if !a.enabled(w) {
		return
	}
	httpError(w, "not found", http.StatusNotFound)
}

func (a *v1API) enabled(w http.ResponseWriter) bool {
	if a.v2 != nil {
		return true
	}
	httpError(w, "v2_send_disabled", http.StatusServiceUnavailable)
	return false
}

func (a *v1API) submitText(w http.ResponseWriter, r *http.Request) {
	if !a.enabled(w) {
		return
	}
	var request struct {
		ConversationID string `json:"conversation_id"`
		Body           string `json:"body"`
		ReplyToID      string `json:"reply_to_id,omitempty"`
		IdempotencyKey string `json:"idempotency_key"`
		NotBeforeMS    *int64 `json:"not_before_ms,omitempty"`
		TTLMS          *int64 `json:"ttl_ms,omitempty"`
		// GuardNearDuplicates is what agent clients (MCP daemon mode, the
		// CLI) send to ask for the near-duplicate guard. Every text
		// submission is guarded regardless (see httpDuplicateGuard), so it
		// changes nothing here. Clients keep sending it so that a daemon
		// that guards only on request (a Variant A build) still guards them.
		GuardNearDuplicates bool `json:"guard_near_duplicates,omitempty"`
		// Force overrides the guard for a deliberate repeat: the MCP force
		// argument, the CLI's --force, and the web UI's "Send anyway".
		Force bool `json:"force,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
		httpError(w, "invalid JSON: "+err.Error(), http.StatusBadRequest)
		return
	}
	conversationID := strings.TrimSpace(request.ConversationID)
	if conversationID == "" {
		httpError(w, "conversation_id is required", http.StatusBadRequest)
		return
	}
	idempotencyKey, err := normalizeRequiredV2IdempotencyKey(request.IdempotencyKey)
	if err != nil {
		httpError(w, err.Error(), http.StatusBadRequest)
		return
	}
	notBefore, err := validateOptionalSchedule(request.NotBeforeMS)
	if err != nil {
		httpError(w, err.Error(), http.StatusBadRequest)
		return
	}
	ttl, err := validateOptionalTTL(request.TTLMS)
	if err != nil {
		httpError(w, err.Error(), http.StatusBadRequest)
		return
	}
	if !a.submitDependenciesAvailable(w) {
		return
	}

	input := v2wire.TextInput{
		ConversationID:      conversationID,
		Body:                request.Body,
		ReplyToID:           strings.TrimSpace(request.ReplyToID),
		IdempotencyKey:      idempotencyKey,
		NotBefore:           notBefore,
		TTL:                 ttl,
		GuardNearDuplicates: httpDuplicateGuard(request.GuardNearDuplicates),
		Force:               request.Force,
	}
	var submission messaging.Submission
	if a.primary {
		submission, err = v2wire.SubmitTextV2(r.Context(), a.nativeDeps(), input)
	} else {
		submission, err = v2wire.SubmitText(r.Context(), a.v2Deps(), input)
	}
	if err != nil {
		a.writeError(w, err)
		return
	}
	writeJSON(w, submissionResponse(submission))
}

func (a *v1API) submitMedia(w http.ResponseWriter, r *http.Request) {
	if !a.enabled(w) {
		return
	}
	if !parseBoundedMultipartForm(w, r) {
		return
	}
	if r.MultipartForm != nil {
		defer r.MultipartForm.RemoveAll()
	}

	conversationID := strings.TrimSpace(r.FormValue("conversation_id"))
	if conversationID == "" {
		httpError(w, "conversation_id is required", http.StatusBadRequest)
		return
	}
	idempotencyKey, err := normalizeRequiredV2IdempotencyKey(r.FormValue("idempotency_key"))
	if err != nil {
		httpError(w, err.Error(), http.StatusBadRequest)
		return
	}
	notBefore, err := parseOptionalSchedule(r.FormValue("not_before_ms"))
	if err != nil {
		httpError(w, err.Error(), http.StatusBadRequest)
		return
	}
	ttl, err := parseOptionalTTL(r.FormValue("ttl_ms"))
	if err != nil {
		httpError(w, err.Error(), http.StatusBadRequest)
		return
	}
	if !a.submitDependenciesAvailable(w) {
		return
	}

	file, header, err := r.FormFile("file")
	if err != nil {
		httpError(w, "file is required: "+err.Error(), http.StatusBadRequest)
		return
	}
	defer file.Close()
	mimeType := strings.TrimSpace(header.Header.Get("Content-Type"))
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}

	input := v2wire.MediaInput{
		ConversationID: conversationID,
		Content:        file,
		Filename:       header.Filename,
		MIME:           mimeType,
		Caption:        strings.TrimSpace(r.FormValue("caption")),
		ReplyToID:      strings.TrimSpace(r.FormValue("reply_to_id")),
		IdempotencyKey: idempotencyKey,
		NotBefore:      notBefore,
		TTL:            ttl,
	}
	var submission messaging.Submission
	if a.primary {
		submission, err = v2wire.SubmitMediaV2(r.Context(), a.nativeDeps(), input)
	} else {
		submission, err = v2wire.SubmitMedia(r.Context(), a.v2Deps(), input)
	}
	if err != nil {
		a.writeError(w, err)
		return
	}
	writeJSON(w, submissionResponse(submission))
}

// reactionRequest is the body of POST /api/v1/outbox/reactions and of
// POST /api/react. conversation_id is optional: the target message decides
// the conversation.
type reactionRequest struct {
	ConversationID string `json:"conversation_id"`
	MessageID      string `json:"message_id"`
	Emoji          string `json:"emoji"`
	Action         string `json:"action"` // "add", "remove", "switch"; default "add"
	IdempotencyKey string `json:"idempotency_key"`
}

func (request reactionRequest) input(idempotencyKey string) v2wire.ReactionInput {
	return v2wire.ReactionInput{
		ConversationID: request.ConversationID,
		MessageID:      request.MessageID,
		Emoji:          request.Emoji,
		Action:         request.Action,
		IdempotencyKey: idempotencyKey,
	}
}

// submitReaction queues a reaction on the durable outbox and returns as soon
// as the intent is stored, like the other outbox submissions: the response
// says nothing about delivery, which GET /api/v1/outbox/{id} reports. It
// takes v2 IDs, so it serves a v2-primary daemon only; on a legacy-primary
// daemon reactions stay on /api/react.
func (a *v1API) submitReaction(w http.ResponseWriter, r *http.Request) {
	if !a.enabled(w) {
		return
	}
	if !a.primary {
		httpError(w, "legacy primary: use /api/react", http.StatusConflict)
		return
	}
	var request reactionRequest
	if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
		httpError(w, "invalid JSON: "+err.Error(), http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(request.MessageID) == "" || strings.TrimSpace(request.Emoji) == "" {
		httpError(w, "message_id and emoji are required", http.StatusBadRequest)
		return
	}
	idempotencyKey, err := normalizeRequiredV2IdempotencyKey(request.IdempotencyKey)
	if err != nil {
		httpError(w, err.Error(), http.StatusBadRequest)
		return
	}
	if !a.submitDependenciesAvailable(w) {
		return
	}
	submission, err := v2wire.SubmitReactionV2(r.Context(), a.nativeDeps(), request.input(idempotencyKey))
	if err != nil {
		a.writeError(w, err)
		return
	}
	writeJSON(w, submissionResponse(submission))
}

// react serves POST /api/react on a v2-primary daemon. The legacy handler
// answered only after the transport call; delivery is now the dispatcher's
// job, so this queues the reaction on the outbox and waits up to reactSettle
// for it to settle, and the status says how far it got (reactOutcome).
// A request without an idempotency_key is a new intent each time.
func (a *v1API) react(w http.ResponseWriter, r *http.Request, request reactionRequest) {
	if !a.enabled(w) || !a.submitDependenciesAvailable(w) {
		return
	}
	idempotencyKey, err := normalizeSendIdempotencyKey(request.IdempotencyKey)
	if err != nil {
		httpError(w, err.Error(), http.StatusBadRequest)
		return
	}
	if idempotencyKey == "" {
		if idempotencyKey, err = newReactionIdempotencyKey(); err != nil {
			a.writeError(w, err)
			return
		}
	}
	submission, err := v2wire.SubmitReactionV2(r.Context(), a.nativeDeps(), request.input(idempotencyKey))
	if err != nil {
		a.writeError(w, err)
		return
	}

	waitCtx, cancel := context.WithTimeout(r.Context(), a.reactSettle)
	defer cancel()
	delivery, err := a.v2.Service.Wait(waitCtx, submission.OutboxID)
	if err != nil && delivery.OutboxID == "" {
		// The intent is stored; only this read of it failed.
		delivery = messaging.Delivery{OutboxID: submission.OutboxID, State: submission.State}
	}
	status, body := reactOutcome(delivery)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// reactOutcome maps the delivery state POST /api/react reached within its
// wait to the HTTP answer:
//
//   - 200, success true: the transport accepted the reaction, and it is in
//     the read model as this account's own.
//   - 202, success true, queued true: the reaction is stored on the outbox
//     and has not been delivered yet. The app keeps working on it until it
//     goes out or is canceled, so the caller must not repeat it; with
//     transport_called true its transport call has already started.
//   - 409, 502, with error: the reaction will not be delivered by this
//     intent. It was canceled (409), the transport refused it (502, state
//     rejected), or the transport call ended without an answer and the
//     reaction may or may not have been applied (502, state uncertain).
//
// Every answer carries outbox_id and state, so a caller can follow the
// intent on GET /api/v1/outbox/{id}.
func reactOutcome(delivery messaging.Delivery) (int, map[string]any) {
	body := map[string]any{
		"outbox_id": delivery.OutboxID,
		"state":     delivery.State,
	}
	// As on the outbox routes, transport_called is always present so a
	// client can tell a reaction still waiting for the transport from one
	// whose transport call already started (see v1SubmissionResponse).
	called, calledAtMS := transportCalledFields(delivery.TransportCalledAt)
	body["transport_called"] = called
	if called {
		body["transport_called_at_ms"] = calledAtMS
	}
	if delivery.ErrorClass != "" {
		body["error_class"] = delivery.ErrorClass
	}
	if delivery.ErrorCode != "" {
		body["error_code"] = delivery.ErrorCode
	}
	fail := func(status int, message string) (int, map[string]any) {
		body["success"] = false
		body["error"] = "send reaction: " + message
		return status, body
	}
	switch delivery.State {
	case messaging.OutboxConfirmed, messaging.OutboxStoreFailed:
		body["success"] = true
		return http.StatusOK, body
	case messaging.OutboxUncertain:
		return fail(http.StatusBadGateway, "the transport gave no answer, so the reaction may or may not have been applied")
	case messaging.OutboxRejected:
		if delivery.ErrorCode == "reaction_target_never_sent" {
			// Rejected before any transport call: the target is this
			// account's own message, and its send was canceled or refused.
			return fail(http.StatusBadGateway, "the message it reacts to was never sent")
		}
		if delivery.ErrorClass == string(bridge.FailureRecipientMismatch) {
			// The adapter refused it before sending: the phone's thread for
			// this conversation now names other people.
			return fail(http.StatusBadGateway, "the phone's thread for this conversation now names other people, so the app sent nothing")
		}
		return fail(http.StatusBadGateway, "the transport refused the reaction")
	case messaging.OutboxCanceled:
		return fail(http.StatusConflict, "the reaction was canceled before it was sent")
	default:
		// queued, dispatching, not_dispatched, and any state added later:
		// stored, not delivered, still the app's to finish. A dispatching
		// reaction whose transport call started (transport_called) may
		// already be applied and can no longer be canceled.
		body["success"] = true
		body["queued"] = true
		return http.StatusAccepted, body
	}
}

func newReactionIdempotencyKey() (string, error) {
	var value [16]byte
	if _, err := rand.Read(value[:]); err != nil {
		return "", fmt.Errorf("generate reaction idempotency key: %w", err)
	}
	return "react-" + hex.EncodeToString(value[:]), nil
}

func (a *v1API) listPending(w http.ResponseWriter, r *http.Request) {
	if !a.enabled(w) || !a.serviceAvailable(w) {
		return
	}
	deliveries, err := a.v2.Service.ListPending(r.Context(), messaging.ListPendingQuery{
		AccountID:      strings.TrimSpace(r.URL.Query().Get("account_id")),
		ConversationID: strings.TrimSpace(r.URL.Query().Get("conversation_id")),
		Limit:          queryIntClamped(r, "limit", 100, 500),
	})
	if err != nil {
		a.writeError(w, err)
		return
	}
	response := make([]v1PendingResponse, 0, len(deliveries))
	for _, delivery := range deliveries {
		response = append(response, pendingResponse(delivery))
	}
	writeJSON(w, response)
}

func (a *v1API) getDelivery(w http.ResponseWriter, r *http.Request) {
	if !a.enabled(w) || !a.serviceAvailable(w) {
		return
	}
	delivery, err := a.v2.Service.Get(r.Context(), r.PathValue("id"))
	if err != nil {
		a.writeError(w, err)
		return
	}
	writeJSON(w, a.deliveryResponse(delivery))
}

func (a *v1API) cancel(w http.ResponseWriter, r *http.Request) {
	a.deliveryAction(w, r, a.v2Cancel)
}

func (a *v1API) retry(w http.ResponseWriter, r *http.Request) {
	a.deliveryAction(w, r, a.v2Retry)
}

func (a *v1API) repair(w http.ResponseWriter, r *http.Request) {
	a.deliveryAction(w, r, a.v2Repair)
}

func (a *v1API) deliveryAction(
	w http.ResponseWriter,
	r *http.Request,
	action func(context.Context, string) (messaging.Delivery, error),
) {
	if !a.enabled(w) || !a.serviceAvailable(w) {
		return
	}
	delivery, err := action(r.Context(), r.PathValue("id"))
	if err != nil {
		a.writeError(w, err)
		return
	}
	writeJSON(w, a.deliveryResponse(delivery))
}

func (a *v1API) v2Cancel(ctx context.Context, id string) (messaging.Delivery, error) {
	return a.v2.Service.Cancel(ctx, id)
}

func (a *v1API) v2Retry(ctx context.Context, id string) (messaging.Delivery, error) {
	return a.v2.Service.RetryNotDispatched(ctx, id)
}

func (a *v1API) v2Repair(ctx context.Context, id string) (messaging.Delivery, error) {
	return a.v2.Service.RepairStoreFailed(ctx, id)
}

func (a *v1API) sendAgain(w http.ResponseWriter, r *http.Request) {
	if !a.enabled(w) || !a.serviceAvailable(w) {
		return
	}
	var request struct {
		IdempotencyKey string `json:"idempotency_key"`
	}
	if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
		httpError(w, "invalid JSON: "+err.Error(), http.StatusBadRequest)
		return
	}
	idempotencyKey, err := normalizeRequiredV2IdempotencyKey(request.IdempotencyKey)
	if err != nil {
		httpError(w, err.Error(), http.StatusBadRequest)
		return
	}
	submission, err := a.v2.Service.SendAgain(r.Context(), r.PathValue("id"), idempotencyKey)
	if err != nil {
		a.writeError(w, err)
		return
	}
	writeJSON(w, submissionResponse(submission))
}

func (a *v1API) outboxMedia(w http.ResponseWriter, r *http.Request) {
	if !a.enabled(w) {
		return
	}
	if a.v2.V2Store == nil || a.v2.Blobs == nil {
		a.internalUnavailable(w, "outbox media dependencies are not configured")
		return
	}
	repository, err := sqlite.NewOutboxRepository(a.v2.V2Store, time.Now)
	if err != nil {
		a.writeError(w, err)
		return
	}
	attachment, err := repository.GetOutboxAttachment(r.Context(), r.PathValue("id"))
	if err != nil {
		a.writeError(w, err)
		return
	}
	reader, err := a.v2.Blobs.Open(blob.BlobRef{Hash: attachment.BlobHash})
	if err != nil {
		a.writeError(w, err)
		return
	}
	defer reader.Close()
	data, err := io.ReadAll(reader)
	if err != nil {
		a.writeError(w, err)
		return
	}
	writeMediaResponse(w, data, attachment.Filename, attachment.MIME)
}

func (a *v1API) messageAttachment(w http.ResponseWriter, r *http.Request) {
	if !a.enabled(w) {
		return
	}
	if a.v2.V2Store == nil || a.v2.Media == nil {
		a.internalUnavailable(w, "message media dependencies are not configured")
		return
	}
	ordinal, err := strconv.ParseInt(r.PathValue("ordinal"), 10, 64)
	if err != nil || ordinal < 0 {
		httpError(w, "attachment ordinal must be a non-negative integer", http.StatusBadRequest)
		return
	}
	messages, err := sqlite.NewMessageRepository(a.v2.V2Store, time.Now)
	if err != nil {
		a.writeError(w, err)
		return
	}
	message, err := messages.GetMessage(r.Context(), r.PathValue("id"))
	if err != nil {
		a.writeError(w, err)
		return
	}
	descriptor, err := a.v2.Media.Resolve(r.Context(), media.DownloadCommand{
		AccountID: message.AccountID,
		MessageID: message.MessageID,
		Ordinal:   ordinal,
	})
	if err != nil {
		a.writeMediaError(w, err)
		return
	}
	reader, err := a.v2.Media.Open(descriptor.Ref)
	if err != nil {
		a.writeError(w, err)
		return
	}
	defer reader.Close()
	writeDescriptorMediaResponse(w, r, reader, descriptor)
}

// importSHA256Header carries a hex SHA-256: on an attachment import, the
// digest the request body must have (optional); on an attachment download,
// the digest of the served bytes.
const importSHA256Header = "X-Content-SHA256"

type v1AttachmentImportResponse struct {
	MessageID string `json:"message_id"`
	Ordinal   int64  `json:"ordinal"`
	State     string `json:"state"`
	BlobHash  string `json:"blob_hash"`
	SizeBytes int64  `json:"size_bytes"`
	MIME      string `json:"mime"`
	Filename  string `json:"filename"`
	// Imported is false when the attachment already held these exact bytes.
	Imported bool `json:"imported"`
}

// importMessageAttachment fills a pending inbound attachment with the request
// body: the repair path for an attachment its transport can no longer
// download (for Signal, one signal-cli never stored). The body is the raw
// file; the stored MIME type and filename stay the transport's. ?replace=true
// swaps the bytes of an attachment that is already downloaded (to correct an
// import of the wrong file).
func (a *v1API) importMessageAttachment(w http.ResponseWriter, r *http.Request) {
	if !a.enabled(w) {
		return
	}
	if a.v2.V2Store == nil || a.v2.Media == nil {
		a.internalUnavailable(w, "message media dependencies are not configured")
		return
	}
	ordinal, err := strconv.ParseInt(r.PathValue("ordinal"), 10, 64)
	if err != nil || ordinal < 0 {
		httpError(w, "attachment ordinal must be a non-negative integer", http.StatusBadRequest)
		return
	}
	wantSHA := strings.ToLower(strings.TrimSpace(r.Header.Get(importSHA256Header)))
	if wantSHA != "" {
		if decoded, err := hex.DecodeString(wantSHA); err != nil || len(decoded) != 32 {
			httpError(w, importSHA256Header+" must be a hex SHA-256 digest", http.StatusBadRequest)
			return
		}
	}
	messages, err := sqlite.NewMessageRepository(a.v2.V2Store, time.Now)
	if err != nil {
		a.writeError(w, err)
		return
	}
	message, err := messages.GetMessage(r.Context(), r.PathValue("id"))
	if err != nil {
		a.writeError(w, err)
		return
	}
	body := http.MaxBytesReader(w, r.Body, maxUploadBytes+1)
	defer body.Close()
	replace := false
	if raw := strings.TrimSpace(r.URL.Query().Get("replace")); raw != "" {
		value, err := strconv.ParseBool(raw)
		if err != nil {
			httpError(w, "replace must be true or false", http.StatusBadRequest)
			return
		}
		replace = value
	}
	descriptor, imported, err := a.v2.Media.Import(r.Context(), media.ImportCommand{
		AccountID: message.AccountID,
		MessageID: message.MessageID,
		Ordinal:   ordinal,
		Content:   body,
		SHA256:    wantSHA,
		Replace:   replace,
	})
	if err != nil {
		a.writeError(w, err)
		return
	}
	writeJSON(w, v1AttachmentImportResponse{
		MessageID: message.MessageID,
		Ordinal:   ordinal,
		State:     "downloaded",
		BlobHash:  descriptor.Ref.Hash,
		SizeBytes: descriptor.Size,
		MIME:      descriptor.MIME,
		Filename:  descriptor.Filename,
		Imported:  imported,
	})
}

func (a *v1API) v2Deps() v2wire.Deps {
	return v2wire.Deps{
		Legacy:   a.legacy,
		V2:       a.v2.V2Store,
		Service:  a.v2.Service,
		Registry: a.v2.Registry,
	}
}

func (a *v1API) nativeDeps() v2wire.NativeDeps {
	return v2wire.NativeDeps{
		V2:       a.v2.V2Store,
		Service:  a.v2.Service,
		Registry: a.v2.Registry,
	}
}

func (a *v1API) submitDependenciesAvailable(w http.ResponseWriter) bool {
	legacyAvailable := a.primary || a.legacy != nil
	if legacyAvailable && a.v2.Service != nil && a.v2.V2Store != nil && a.v2.Registry != nil {
		return true
	}
	a.internalUnavailable(w, "v2 submission dependencies are not configured")
	return false
}

func (a *v1API) serviceAvailable(w http.ResponseWriter) bool {
	if a.v2.Service != nil {
		return true
	}
	a.internalUnavailable(w, "v2 message service is not configured")
	return false
}

func (a *v1API) internalUnavailable(w http.ResponseWriter, detail string) {
	a.logger.Error().Str("detail", detail).Msg("V2 API dependency unavailable")
	httpError(w, "v2_send_unavailable", http.StatusServiceUnavailable)
}

// httpDuplicateGuard is the single place that decides whether an HTTP text
// submission runs the near-duplicate guard. Scope (d472 Variant B): every
// text submission is guarded, whoever sends it, so a person's accidental
// repeat is caught as well as an agent's. Whether the request carried
// guard_near_duplicates makes no difference (guarding only requests that ask
// for it, Variant A, would return requested). force is the per-request
// override: the web UI answers the structured 409 with a "Send anyway" that
// resubmits the refused text with force under the same idempotency key,
// which the refusal left unused. SendAgain and media are never guarded.
func httpDuplicateGuard(requested bool) bool {
	return true
}

// NearDuplicateErrorKind is the error_kind of the HTTP 409 a guarded text
// submission receives when it is refused as a near-duplicate.
// localapi.NearDuplicateErrorKind mirrors it for clients.
const NearDuplicateErrorKind = "near_duplicate_blocked"

// v1DuplicateConflictResponse is the structured 409 body for a near-duplicate
// refusal. Error keeps the "near-duplicate" wording that clients predating
// error_kind match on.
type v1DuplicateConflictResponse struct {
	Error               string `json:"error"`
	ErrorKind           string `json:"error_kind"`
	DuplicateOfOutboxID string `json:"duplicate_of_outbox_id"`
	DuplicateState      string `json:"duplicate_state"`
	DuplicateAgeMS      int64  `json:"duplicate_age_ms"`
}

// mediaNotReadyRetryAfter is the Retry-After on a 503 for an attachment its
// transport has not located yet (media.ErrNotReady). Google often names the
// media in an update about a second after the message itself (live,
// 2026-10-24).
const mediaNotReadyRetryAfter = 2 * time.Second

// mediaErrorResponse maps a media download failure. The known media
// outcomes keep their codes (not ready 503 with Retry-After, unsupported 501,
// gone 410, too large 413, ...). A transport failure left over is the
// platform being unreachable or refusing right now (Signal not connected, a
// signal-cli error, an expired session), not a server fault: it answers 503,
// with Retry-After when the transport named a time.
func mediaErrorResponse(err error) (int, string, time.Time) {
	if errors.Is(err, media.ErrNotReady) {
		return http.StatusServiceUnavailable, err.Error(), time.Now().Add(mediaNotReadyRetryAfter)
	}
	code, message := v1ErrorResponse(err)
	if code != http.StatusInternalServerError {
		return code, message, time.Time{}
	}
	var failure *bridge.OpError
	if errors.As(err, &failure) && failure != nil {
		return http.StatusServiceUnavailable, "attachment download unavailable: " + err.Error(), failure.RetryAt
	}
	var value bridge.OpError
	if errors.As(err, &value) {
		return http.StatusServiceUnavailable, "attachment download unavailable: " + err.Error(), value.RetryAt
	}
	return code, message, time.Time{}
}

func writeMediaError(w http.ResponseWriter, err error) (int, string) {
	code, message, retryAt := mediaErrorResponse(err)
	if !retryAt.IsZero() {
		if wait := time.Until(retryAt); wait > 0 {
			seconds := int64((wait + time.Second - 1) / time.Second)
			w.Header().Set("Retry-After", strconv.FormatInt(seconds, 10))
		}
	}
	httpError(w, message, code)
	return code, message
}

func (a *v1API) writeMediaError(w http.ResponseWriter, err error) {
	if code, _ := writeMediaError(w, err); code == http.StatusInternalServerError {
		a.logger.Error().Err(err).Msg("V2 API media request failed")
	}
}

func (a *v1API) writeError(w http.ResponseWriter, err error) {
	var duplicate *messaging.DuplicateSendError
	if errors.As(err, &duplicate) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(v1DuplicateConflictResponse{
			Error:               duplicate.Error(),
			ErrorKind:           NearDuplicateErrorKind,
			DuplicateOfOutboxID: duplicate.PriorOutboxID,
			DuplicateState:      string(duplicate.PriorState),
			DuplicateAgeMS:      duplicate.PriorAgeMS,
		})
		return
	}
	code, message := v1ErrorResponse(err)
	if code == http.StatusInternalServerError {
		a.logger.Error().Err(err).Msg("V2 API request failed")
	}
	httpError(w, message, code)
}

func v1ErrorResponse(err error) (int, string) {
	switch {
	case errors.Is(err, v2wire.ErrReplyTargetUnavailable):
		return http.StatusUnprocessableEntity, "reply_target_unavailable"
	case errors.Is(err, messaging.ErrDuplicateSend):
		return http.StatusConflict, err.Error()
	case errors.Is(err, v2wire.ErrReactionTargetUnavailable):
		return http.StatusUnprocessableEntity, "reaction_target_unavailable"
	case errors.Is(err, messaging.ErrIdempotencyConflict):
		return http.StatusConflict, err.Error()
	case errors.Is(err, messaging.ErrInvalidState):
		return http.StatusConflict, err.Error()
	case errors.Is(err, v2wire.ErrPlatformNotSendable),
		errors.Is(err, messaging.ErrUnsupported),
		errors.Is(err, media.ErrUnsupported):
		return http.StatusNotImplemented, err.Error()
	case errors.Is(err, media.ErrUnavailable):
		return http.StatusServiceUnavailable, err.Error()
	case errors.Is(err, media.ErrGone):
		// The message and its attachment exist, but no download can produce
		// the bytes, and retrying will not help: 410, where 404 means an
		// unknown message or ordinal.
		return http.StatusGone, err.Error()
	case errors.Is(err, media.ErrImportConflict):
		return http.StatusConflict, err.Error()
	case errors.Is(err, media.ErrImportMismatch):
		return http.StatusUnprocessableEntity, err.Error()
	case errors.Is(err, sqlite.ErrNotFound),
		errors.Is(err, sql.ErrNoRows),
		errors.Is(err, media.ErrNotFound),
		errors.Is(err, fs.ErrNotExist):
		return http.StatusNotFound, "not found"
	case errors.Is(err, messaging.ErrInvalidCommand):
		return http.StatusBadRequest, err.Error()
	case errors.Is(err, messaging.ErrTooLarge), errors.Is(err, media.ErrTooLarge):
		return http.StatusRequestEntityTooLarge, err.Error()
	}
	var bodyTooLarge *http.MaxBytesError
	if errors.As(err, &bodyTooLarge) {
		return http.StatusRequestEntityTooLarge, err.Error()
	}
	var blobTooLarge *blob.ErrTooLarge
	if errors.As(err, &blobTooLarge) {
		return http.StatusRequestEntityTooLarge, err.Error()
	}
	return http.StatusInternalServerError, "internal server error"
}

func validateOptionalSchedule(notBeforeMS *int64) (time.Time, error) {
	if notBeforeMS == nil {
		return time.Time{}, nil
	}
	if err := db.ValidateScheduleTime(*notBeforeMS, time.Now().UnixMilli()); err != nil {
		return time.Time{}, err
	}
	return time.UnixMilli(*notBeforeMS), nil
}

func parseOptionalSchedule(raw string) (time.Time, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, nil
	}
	value, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return time.Time{}, fmt.Errorf("not_before_ms must be an integer")
	}
	return validateOptionalSchedule(&value)
}

// validateOptionalTTL maps an optional ttl_ms to a send window: absent or 0
// means no expiry, otherwise 1..86,400,000 ms (messaging.MaxTTL). The shared
// validator checks bounds before multiplying, so a huge value is rejected
// instead of wrapping into another window (2^58 ms would otherwise wrap to 0,
// i.e. "never expire").
func validateOptionalTTL(ttlMS *int64) (time.Duration, error) {
	if ttlMS == nil {
		return 0, nil
	}
	ttl, err := messaging.TTLFromMilliseconds(*ttlMS)
	if err != nil {
		return 0, fmt.Errorf(
			"ttl_ms must be between 0 (no expiry) and %d (24 hours)",
			int64(messaging.MaxTTL/time.Millisecond),
		)
	}
	return ttl, nil
}

func parseOptionalTTL(raw string) (time.Duration, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, nil
	}
	value, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("ttl_ms must be an integer")
	}
	return validateOptionalTTL(&value)
}

func normalizeRequiredV2IdempotencyKey(raw string) (string, error) {
	key, err := normalizeSendIdempotencyKey(raw)
	if err != nil {
		return "", err
	}
	if key == "" {
		return "", errors.New("idempotency_key is required")
	}
	return key, nil
}

func submissionResponse(submission messaging.Submission) v1SubmissionResponse {
	response := v1SubmissionResponse{
		OutboxID:       submission.OutboxID,
		LocalMessageID: submission.LocalMessageID,
		State:          submission.State,
		ScheduledForMS: submission.ScheduledFor.UnixMilli(),
		Deduplicated:   submission.Deduplicated,
	}
	if !submission.ExpiresAt.IsZero() {
		response.ExpiresAtMS = submission.ExpiresAt.UnixMilli()
	}
	response.TransportCalled, response.TransportCalledAtMS = transportCalledFields(submission.TransportCalledAt)
	return response
}

// transportCalledFields renders a transport-call marker as the wire's
// transport_called / transport_called_at_ms pair.
func transportCalledFields(calledAt time.Time) (bool, int64) {
	if calledAt.IsZero() {
		return false, 0
	}
	return true, calledAt.UnixMilli()
}

func (a *v1API) deliveryResponse(delivery messaging.Delivery) v1DeliveryResponse {
	response := v1DeliveryResponse{
		OutboxID:        delivery.OutboxID,
		AccountID:       delivery.AccountID,
		ConversationID:  delivery.ConversationID,
		Platform:        a.accountPlatform(delivery.AccountID),
		State:           delivery.State,
		LocalMessageID:  delivery.LocalMessageID,
		RemoteMessageID: delivery.RemoteMessageID,
		ErrorClass:      delivery.ErrorClass,
		ErrorCode:       delivery.ErrorCode,
		Warning:         delivery.Warning,
		Expired:         delivery.Expired(),
	}
	if !delivery.ExpiresAt.IsZero() {
		response.ExpiresAtMS = delivery.ExpiresAt.UnixMilli()
	}
	response.TransportCalled, response.TransportCalledAtMS = transportCalledFields(delivery.TransportCalledAt)
	return response
}

// accountPlatform maps a v2 account to the platform label agents use for
// sends. The account's bridge key is the transport family ("google",
// "whatsapp", "signal"); Google Messages carries SMS/RCS, reported here as
// "sms" to match conversation source_platform values. RCS-vs-SMS is not
// distinguishable at this layer and is deliberately not guessed.
func (a *v1API) accountPlatform(accountID string) string {
	if a.v2 == nil || a.v2.V2Store == nil || strings.TrimSpace(accountID) == "" {
		return ""
	}
	account, err := a.v2.V2Store.GetAccount(accountID)
	if err != nil {
		return ""
	}
	switch account.BridgeKey {
	case "google":
		return "sms"
	default:
		return account.BridgeKey
	}
}

func pendingResponse(delivery messaging.PendingDelivery) v1PendingResponse {
	response := v1PendingResponse{
		OutboxID:       delivery.OutboxID,
		AccountID:      delivery.AccountID,
		ConversationID: delivery.ConversationID,
		Kind:           delivery.Kind,
		State:          delivery.State,
		ScheduledForMS: delivery.ScheduledFor.UnixMilli(),
		AttemptCount:   delivery.AttemptCount,
		CreatedAtMS:    delivery.CreatedAt.UnixMilli(),
		Summary:        delivery.Summary,
		ErrorClass:     delivery.ErrorClass,
		ErrorCode:      delivery.ErrorCode,
	}
	if !delivery.NextAttemptAt.IsZero() {
		nextAttemptMS := delivery.NextAttemptAt.UnixMilli()
		response.NextAttemptMS = &nextAttemptMS
	}
	if !delivery.ExpiresAt.IsZero() {
		response.ExpiresAtMS = delivery.ExpiresAt.UnixMilli()
	}
	response.TransportCalled, response.TransportCalledAtMS = transportCalledFields(delivery.TransportCalledAt)
	return response
}

func writeV2BlobMediaResponse(w http.ResponseWriter, blobs *blob.BlobStore, message *db.Message) error {
	hash := strings.TrimPrefix(message.MediaID, "v2blob:")
	reader, err := blobs.Open(blob.BlobRef{Hash: hash})
	if err != nil {
		return err
	}
	defer reader.Close()
	data, err := io.ReadAll(reader)
	if err != nil {
		return err
	}
	writeMediaResponse(w, data, "", message.MimeType)
	return nil
}

func mirrorV2ReadCursor(
	ctx context.Context,
	legacy *db.Store,
	v2 *sqlite.Store,
	conversationID string,
	atMS int64,
) error {
	if v2 == nil {
		return fmt.Errorf("v2 store is not configured")
	}
	return v2wire.MirrorReadCursor(ctx, legacy, v2, conversationID, atMS)
}

func writeDescriptorMediaResponse(w http.ResponseWriter, r *http.Request, reader io.Reader, descriptor media.Descriptor) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "sandbox; default-src 'none'")
	w.Header().Set("Cross-Origin-Resource-Policy", "same-origin")
	// The URL names a message's attachment, not particular bytes (an import
	// with replace can change them), so caches revalidate against the blob
	// hash instead of keeping a copy for a day.
	w.Header().Set("Cache-Control", "private, no-cache")
	w.Header().Set("Content-Type", descriptor.MIME)
	w.Header().Set(
		"Content-Disposition",
		string(descriptor.Disposition)+`; filename="`+sanitizeMediaFilename(descriptor.Filename)+`"`,
	)
	if descriptor.Ref.Hash != "" {
		etag := `"` + descriptor.Ref.Hash + `"`
		w.Header().Set("ETag", etag)
		w.Header().Set(importSHA256Header, descriptor.Ref.Hash)
		if r != nil && etagMatches(r.Header.Get("If-None-Match"), etag) {
			w.WriteHeader(http.StatusNotModified)
			return
		}
	}
	if descriptor.Size >= 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(descriptor.Size, 10))
	}
	_, _ = io.Copy(w, reader)
}

// etagMatches reports whether an If-None-Match header names etag (weak
// comparison, as RFC 9110 specifies for If-None-Match).
func etagMatches(header, etag string) bool {
	for _, candidate := range strings.Split(header, ",") {
		candidate = strings.TrimPrefix(strings.TrimSpace(candidate), "W/")
		if candidate == "*" || candidate == etag {
			return true
		}
	}
	return false
}
