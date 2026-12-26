package web

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
)

const (
	v2DraftID       = "draft_7c0d6f0e-8a52-4b8e-9d37-2f6f0a4f5b11"
	v2DraftThread   = "v2-draft-thread"
	v2DraftOther    = "v2-other-thread"
	v2DraftOriginal = "as the agent wrote it"
)

// v2DraftHarness is a v2-primary handler with one AI draft waiting.
type v2DraftHarness struct {
	*a3Harness
	events *EventBroker
}

func newV2DraftHarness(t *testing.T) *v2DraftHarness {
	t.Helper()
	harness := &v2DraftHarness{a3Harness: newA3Harness(t, true), events: NewEventBroker()}
	// A file, so a test can reach the drafts table behind the store.
	legacy, err := db.New(filepath.Join(t.TempDir(), "legacy.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = legacy.Close() })
	harness.legacy = legacy

	nowMS := time.Now().UnixMilli()
	if err := harness.v2.UpsertAccount(sqlite.Account{
		AccountID:   "google-primary",
		BridgeKey:   "google_messages",
		DisplayName: "Google",
		Mode:        sqlite.AccountModeLive,
		Enabled:     true,
		ConfigJSON:  "{}",
		CreatedAtMS: nowMS,
		UpdatedAtMS: nowMS,
	}); err != nil {
		t.Fatal(err)
	}
	for _, conversationID := range []string{v2DraftThread, v2DraftOther} {
		if err := harness.v2.UpsertConversation(sqlite.Conversation{
			ConversationID:       conversationID,
			AccountID:            "google-primary",
			RemoteConversationID: "remote-" + conversationID,
			Kind:                 sqlite.ConversationKindDirect,
			Title:                conversationID,
			NotificationMode:     sqlite.NotificationModeAll,
			MetadataJSON:         "{}",
			CreatedAtMS:          nowMS,
			UpdatedAtMS:          nowMS,
		}); err != nil {
			t.Fatal(err)
		}
	}
	harness.putDraft(t, v2DraftThread)
	harness.serve(harness.registry)
	return harness
}

func (h *v2DraftHarness) serve(registry bridge.Registry) {
	h.handler = APIHandlerWithOptions(h.legacy, nil, zerolog.Nop(), nil, APIOptions{
		V2Primary: true,
		Events:    h.events,
		V2:        &V2Options{Service: h.service, V2Store: h.v2, Registry: registry},
	})
}

func (h *v2DraftHarness) putDraft(t *testing.T, conversationID string) {
	t.Helper()
	if err := h.legacy.UpsertDraft(&db.Draft{
		DraftID:        v2DraftID,
		ConversationID: conversationID,
		Body:           v2DraftOriginal,
		CreatedAt:      time.Now().UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
}

func (h *v2DraftHarness) sendDraft(t *testing.T, payload string) a3HTTPResponse {
	t.Helper()
	return h.request(t, http.MethodPost, "/api/drafts/send", "application/json", []byte(payload))
}

func (h *v2DraftHarness) assertDraft(t *testing.T, want bool) {
	t.Helper()
	draft, err := h.legacy.GetDraft(v2DraftID)
	if err != nil {
		t.Fatal(err)
	}
	if (draft != nil) != want {
		t.Fatalf("draft = %+v, want it kept: %t", draft, want)
	}
	if draft != nil && draft.Body != v2DraftOriginal {
		t.Fatalf("draft body = %q, want %q", draft.Body, v2DraftOriginal)
	}
}

// blockDraftDelete makes deleting a draft fail until the test calls unblock.
func (h *v2DraftHarness) blockDraftDelete(t *testing.T) (unblock func()) {
	t.Helper()
	raw, err := sql.Open("sqlite", h.legacy.Path())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	if _, err := raw.Exec(`
		CREATE TRIGGER keep_drafts BEFORE DELETE ON drafts
		BEGIN
			SELECT RAISE(ABORT, 'injected delete failure');
		END`); err != nil {
		t.Fatal(err)
	}
	return func() {
		t.Helper()
		if _, err := raw.Exec(`DROP TRIGGER keep_drafts`); err != nil {
			t.Fatal(err)
		}
	}
}

// assertQueued checks that the outbox holds these bodies, all for the draft's
// thread, and nothing else.
func (h *v2DraftHarness) assertQueued(t *testing.T, bodies ...string) []sqlite.PendingRow {
	t.Helper()
	rows, err := h.outbox.ListPending(context.Background(), sqlite.ListPendingParams{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != len(bodies) {
		t.Fatalf("outbox holds %d entries, want %d: %+v", len(rows), len(bodies), rows)
	}
	for i, row := range rows {
		if row.ConversationID != v2DraftThread || row.Body == nil || *row.Body != bodies[i] {
			t.Fatalf("outbox entry %d = %+v, want %q in %s", i, row, bodies[i], v2DraftThread)
		}
	}
	return rows
}

func assertDraftError(t *testing.T, response a3HTTPResponse, status int, message string) {
	t.Helper()
	assertA3Status(t, response, status)
	if got := decodeA3JSON[map[string]string](t, response.body)["error"]; got != message {
		t.Fatalf("error = %q, want %q", got, message)
	}
}

func TestV2PrimaryDraftSendQueuesEditedTextAndRemovesDraft(t *testing.T) {
	harness := newV2DraftHarness(t)
	id, stream := harness.events.Subscribe()
	defer harness.events.Unsubscribe(id)

	response := harness.sendDraft(t, `{"draft_id":"`+v2DraftID+`","body":"as I edited it","expected_recipients":"direct"}`)

	assertA3Status(t, response, http.StatusOK)
	rows := harness.assertQueued(t, "as I edited it")
	if got := decodeA3JSON[v1SubmissionResponse](t, response.body).OutboxID; got != rows[0].OutboxID {
		t.Fatalf("outbox_id = %q, want %q", got, rows[0].OutboxID)
	}
	if key, err := normalizeSendIdempotencyKey(rows[0].IdempotencyKey); err != nil || key != v2DraftID {
		t.Fatalf("idempotency key = %q (%v), want the draft's ID", rows[0].IdempotencyKey, err)
	}
	harness.assertDraft(t, false)

	published := make(map[string]string)
	for _, event := range collectBrokerEvents(stream, 100*time.Millisecond) {
		published[event.Type] = event.ConversationID
	}
	for _, eventType := range []string{EventTypeMessages, EventTypeDrafts} {
		if published[eventType] != v2DraftThread {
			t.Fatalf("events = %v, want %s for %s", published, eventType, v2DraftThread)
		}
	}
	if _, ok := published[EventTypeConversations]; !ok {
		t.Fatalf("events = %v, want conversations", published)
	}
}

func TestV2PrimaryDraftSendIgnoresConversationInRequest(t *testing.T) {
	harness := newV2DraftHarness(t)

	response := harness.sendDraft(t, `{"draft_id":"`+v2DraftID+`","body":"hello","conversation_id":"`+v2DraftOther+`","expected_recipients":"direct"}`)

	assertA3Status(t, response, http.StatusOK)
	harness.assertQueued(t, "hello")
}

// meetingRegistry holds each submission until two have arrived, so both have
// read the draft before either can delete it.
type meetingRegistry struct {
	*a3Registry
	arrived chan struct{}
}

func (r *meetingRegistry) Capabilities(accountID string) bridge.CapabilitySet {
	select {
	case r.arrived <- struct{}{}:
	case <-r.arrived:
	case <-time.After(10 * time.Second):
	}
	return r.a3Registry.Capabilities(accountID)
}

func TestV2PrimaryConcurrentDraftSendsQueueOneMessage(t *testing.T) {
	harness := newV2DraftHarness(t)
	harness.serve(&meetingRegistry{a3Registry: harness.registry, arrived: make(chan struct{})})

	var recorders [2]*httptest.ResponseRecorder
	var sends sync.WaitGroup
	for i := range recorders {
		recorders[i] = httptest.NewRecorder()
		sends.Go(func() {
			harness.handler.ServeHTTP(recorders[i], httptest.NewRequest(http.MethodPost,
				"http://127.0.0.1/api/drafts/send", strings.NewReader(`{"draft_id":"`+v2DraftID+`","body":"once","expected_recipients":"direct"}`)))
		})
	}
	sends.Wait()

	rows := harness.assertQueued(t, "once")
	for i, recorder := range recorders {
		var submission v1SubmissionResponse
		if err := json.Unmarshal(recorder.Body.Bytes(), &submission); err != nil || recorder.Code != http.StatusOK || submission.OutboxID != rows[0].OutboxID {
			t.Fatalf("send %d = %d %s, want 200 for %s", i, recorder.Code, recorder.Body, rows[0].OutboxID)
		}
	}
	harness.assertDraft(t, false)
}

func TestV2PrimaryFailedDraftSendKeepsDraft(t *testing.T) {
	harness := newV2DraftHarness(t)
	payload := `{"draft_id":"` + v2DraftID + `","body":"try twice","expected_recipients":"direct"}`
	harness.registry.text = nil

	assertDraftError(t, harness.sendDraft(t, payload), http.StatusNotImplemented, "This conversation can't send right now.")
	harness.assertQueued(t)
	harness.assertDraft(t, true)

	// The failure used nothing up: the same draft sends once the account can.
	harness.registry.text = harness.sender
	assertA3Status(t, harness.sendDraft(t, payload), http.StatusOK)
	harness.assertQueued(t, "try twice")
	harness.assertDraft(t, false)
}

func TestV2PrimaryDraftForUnknownConversationKeepsDraft(t *testing.T) {
	// The second ID is the one the old store had for a chat that v2 has too.
	for _, conversationID := range []string{"legacy-only-thread", "remote-" + v2DraftThread} {
		t.Run(conversationID, func(t *testing.T) {
			harness := newV2DraftHarness(t)
			harness.putDraft(t, conversationID)

			response := harness.sendDraft(t, `{"draft_id":"`+v2DraftID+`","body":"hello"}`)

			assertDraftError(t, response, http.StatusNotFound, "This draft's conversation is no longer here.")
			harness.assertQueued(t)
			harness.assertDraft(t, true)
		})
	}
}

func TestV2PrimaryUnknownDraftAnswers404(t *testing.T) {
	harness := newV2DraftHarness(t)

	response := harness.sendDraft(t, `{"draft_id":"draft_gone","body":"hello"}`)

	assertDraftError(t, response, http.StatusNotFound, "This draft is no longer here. It may already have been sent.")
	harness.assertQueued(t)
	harness.assertDraft(t, true)
}

func TestV2PrimaryDraftSendSucceedsWhenDeleteFails(t *testing.T) {
	harness := newV2DraftHarness(t)
	harness.blockDraftDelete(t)

	// The message is on its way, so the answer is success. The draft is still
	// there to press again, and its key keeps that to one message.
	for range 2 {
		assertA3Status(t, harness.sendDraft(t, `{"draft_id":"`+v2DraftID+`","body":"sent","expected_recipients":"direct"}`), http.StatusOK)
		harness.assertQueued(t, "sent")
		harness.assertDraft(t, true)
	}
	assertDraftError(t, harness.sendDraft(t, `{"draft_id":"`+v2DraftID+`","body":"sent, then edited","expected_recipients":"direct"}`),
		http.StatusConflict, "This draft's first send had different text. Check the chat before sending it again.")
	harness.assertQueued(t, "sent")
}

// The draft outlives its first send when the delete fails. If that send then
// ends without going out, pressing Send again must not look like success.
func TestV2PrimaryDraftStaysWhenItsFirstSendNeverWentOut(t *testing.T) {
	ends := map[string]func(*testing.T, *v2DraftHarness, string){
		"canceled": func(t *testing.T, harness *v2DraftHarness, outboxID string) {
			response := harness.request(t, http.MethodPost, "/api/v1/outbox/"+outboxID+"/cancel", "", nil)
			assertA3Status(t, response, http.StatusOK)
		},
		"rejected": func(t *testing.T, harness *v2DraftHarness, outboxID string) {
			leases, err := harness.outbox.LeaseDue(context.Background(), sqlite.LeaseRequest{
				Owner: "test-worker", Limit: 1, Duration: time.Minute, Now: time.Now(),
			})
			if err != nil || len(leases) != 1 || leases[0].OutboxID != outboxID {
				t.Fatalf("LeaseDue() = (%+v, %v), want %s", leases, err, outboxID)
			}
			if err := harness.outbox.Reject(context.Background(), outboxID, *leases[0].LeaseToken, "unsupported", "send_text", "refused"); err != nil {
				t.Fatal(err)
			}
		},
	}
	for state, end := range ends {
		t.Run(state, func(t *testing.T) {
			harness := newV2DraftHarness(t)
			payload := `{"draft_id":"` + v2DraftID + `","body":"never sent","expected_recipients":"direct"}`
			unblock := harness.blockDraftDelete(t)
			assertA3Status(t, harness.sendDraft(t, payload), http.StatusOK)
			outboxID := harness.assertQueued(t, "never sent")[0].OutboxID
			end(t, harness, outboxID)
			if got := harness.getDelivery(t, outboxID).State; string(got) != state {
				t.Fatalf("first send is %q, want %q", got, state)
			}
			// Nothing but the server's own choice keeps the draft from here on.
			unblock()

			assertDraftError(t, harness.sendDraft(t, payload), http.StatusConflict,
				"This draft's first send was canceled or failed. Copy its text into the message box to send it.")
			harness.assertQueued(t)
			harness.assertDraft(t, true)
		})
	}
}

func TestV2PrimaryDraftForDisplacedThreadSaysItCannotSend(t *testing.T) {
	harness := newV2DraftHarness(t)
	displaced, err := harness.v2.DisplaceConversationRemoteID("google-primary", "remote-"+v2DraftThread, time.Now().UnixMilli())
	if err != nil || !displaced {
		t.Fatalf("DisplaceConversationRemoteID() = (%t, %v), want true", displaced, err)
	}

	response := harness.sendDraft(t, `{"draft_id":"`+v2DraftID+`","body":"hello","expected_recipients":"direct"}`)

	assertDraftError(t, response, http.StatusConflict, "This conversation's thread now belongs to another chat, so it can't send.")
	harness.assertQueued(t)
	harness.assertDraft(t, true)
}

// A draft answers whoever the page's header named, so it can't follow a private
// chat that became a group (#380).
func TestV2PrimaryDraftIsRefusedOnceThePeopleChanged(t *testing.T) {
	harness := newV2DraftHarness(t)

	assertDraftError(t, harness.sendDraft(t, `{"draft_id":"`+v2DraftID+`","body":"hello","expected_recipients":"group"}`),
		http.StatusConflict, "recipients_changed")
	harness.assertQueued(t)
	harness.assertDraft(t, true)

	assertA3Status(t, harness.sendDraft(t, `{"draft_id":"`+v2DraftID+`","body":"hello","expected_recipients":"direct"}`), http.StatusOK)
	harness.assertQueued(t, "hello")
	harness.assertDraft(t, false)
}

// A page opened before an update names nobody, so it can't send a Google draft
// to people it may not show. WhatsApp and Signal chats have nobody to name.
func TestV2PrimaryDraftThatNamesNobodyIsRefusedOnlyForGoogle(t *testing.T) {
	for bridgeKey, refused := range map[string]bool{"google_messages": true, "whatsmeow": false, "signal_cli": false} {
		t.Run(bridgeKey, func(t *testing.T) {
			harness := newV2DraftHarness(t)
			account, err := harness.v2.GetAccount("google-primary")
			if err != nil {
				t.Fatal(err)
			}
			account.BridgeKey = bridgeKey // The chat's platform comes from this.
			if err := harness.v2.UpsertAccount(account); err != nil {
				t.Fatal(err)
			}

			response := harness.sendDraft(t, `{"draft_id":"`+v2DraftID+`","body":"hello"}`)

			if refused {
				assertDraftError(t, response, http.StatusConflict, "Reload this page to see who is in this chat, then send the draft.")
				harness.assertQueued(t)
			} else {
				assertA3Status(t, response, http.StatusOK)
				harness.assertQueued(t, "hello")
			}
			harness.assertDraft(t, refused)
		})
	}
}
