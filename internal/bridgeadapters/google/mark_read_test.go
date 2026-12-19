package google

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/mautrix-gmessages/pkg/libgm"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/client"
	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/web"
)

var _ bridge.ReadReceiptSender = (*Adapter)(nil)

func TestMarkReadNotConnectedDoesNotReachClientOrTransport(t *testing.T) {
	host := newTestApp(t)
	legacy := newLegacyClient(t)
	generation := host.BeginGoogleGeneration(legacy)
	t.Cleanup(generation.Release)
	fake := &fakeReadSendClient{}
	seam := installReadSendClient(t, legacy, fake)
	a := New("google-primary", host, func() bool { return true })
	a.newClient = func() (*client.Client, transportClient, error) {
		t.Fatal("MarkRead must not construct a Google transport")
		return nil, nil, nil
	}

	err := a.MarkRead(context.Background(), bridge.ReadReceiptRequest{
		AccountID: "google-primary",
		Conversation: bridge.ConversationRef{
			RemoteID: "conversation-id",
		},
		Messages: []bridge.MessageRef{{RemoteID: "message-id"}},
	})
	failure := requireMarkReadOpError(t, err)
	if failure.Class != bridge.FailureTransient ||
		failure.Dispatch != bridge.DispatchNotCalled ||
		failure.Operation != "mark_read" ||
		failure.Fingerprint != "google_not_connected" {
		t.Fatalf("failure = %+v, want transient pre-call google_not_connected", failure)
	}
	if seam.calls != 0 || fake.calls != 0 {
		t.Fatalf("seam/transport calls = (%d, %d), want (0, 0)", seam.calls, fake.calls)
	}
}

func TestMarkReadContextGuardsDoNotReachTransport(t *testing.T) {
	doneCtx, cancel := context.WithCancel(context.Background())
	cancel()
	tests := []struct {
		name string
		ctx  context.Context
	}{
		{name: "nil", ctx: nil},
		{name: "done", ctx: doneCtx},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fake := &fakeReadSendClient{}
			a := newReadSendTestAdapter(t, fake)

			err := a.MarkRead(test.ctx, bridge.ReadReceiptRequest{
				Conversation: bridge.ConversationRef{RemoteID: "conversation-id"},
				Messages:     []bridge.MessageRef{{RemoteID: "message-id"}},
			})
			failure := requireMarkReadOpError(t, err)
			if failure.Class != bridge.FailureTransient ||
				failure.Dispatch != bridge.DispatchNotCalled ||
				failure.Operation != "mark_read" {
				t.Fatalf("failure = %+v, want transient pre-call mark_read", failure)
			}
			if fake.calls != 0 {
				t.Fatalf("MarkRead transport calls = %d, want 0", fake.calls)
			}
		})
	}
}

func TestMarkReadEmptyMessagesIsClassifiedPreCall(t *testing.T) {
	fake := &fakeReadSendClient{}
	a := newReadSendTestAdapter(t, fake)

	err := a.MarkRead(context.Background(), bridge.ReadReceiptRequest{
		Conversation: bridge.ConversationRef{RemoteID: "conversation-id"},
	})
	failure := requireMarkReadOpError(t, err)
	if failure.Class != bridge.FailureTransient ||
		failure.Dispatch != bridge.DispatchNotCalled ||
		failure.Operation != "mark_read" {
		t.Fatalf("failure = %+v, want transient pre-call mark_read", failure)
	}
	if fake.calls != 0 {
		t.Fatalf("MarkRead transport calls = %d, want 0", fake.calls)
	}
}

func TestMarkReadSuccessUsesConversationAndLastMessageAsCursor(t *testing.T) {
	fake := &fakeReadSendClient{}
	a := newReadSendTestAdapter(t, fake)

	err := a.MarkRead(context.Background(), bridge.ReadReceiptRequest{
		AccountID: "google-primary",
		Conversation: bridge.ConversationRef{
			RemoteID: "remote-conversation-id",
		},
		Messages: []bridge.MessageRef{
			{RemoteID: "older-message-id", AuthorID: "older-author"},
			{RemoteID: "read-cursor-message-id", AuthorID: "cursor-author"},
		},
		ReadAt: time.Date(2026, time.July, 15, 13, 14, 15, 0, time.UTC),
	})
	if err != nil {
		t.Fatalf("MarkRead() error = %v", err)
	}
	if fake.calls != 1 {
		t.Fatalf("MarkRead transport calls = %d, want 1", fake.calls)
	}
	if fake.conversationID != "remote-conversation-id" ||
		fake.messageID != "read-cursor-message-id" {
		t.Fatalf(
			"MarkRead transport args = (%q, %q), want (remote-conversation-id, read-cursor-message-id)",
			fake.conversationID,
			fake.messageID,
		)
	}
}

func TestMarkReadTransientTransportFailureIsRetryableNotUncertain(t *testing.T) {
	fake := &fakeReadSendClient{err: errors.New("transport timeout")}
	a := newReadSendTestAdapter(t, fake)

	err := a.MarkRead(context.Background(), bridge.ReadReceiptRequest{
		Conversation: bridge.ConversationRef{RemoteID: "conversation-id"},
		Messages:     []bridge.MessageRef{{RemoteID: "message-id"}},
	})
	failure := requireMarkReadOpError(t, err)
	if failure.Class != bridge.FailureTransient ||
		failure.Operation != "mark_read" ||
		failure.Fingerprint != "google_mark_read_failed" ||
		failure.Dispatch != bridge.DispatchNotCalled {
		t.Fatalf(
			"failure = %+v, want transient google_mark_read_failed with DispatchNotCalled (never uncertain)",
			failure,
		)
	}
	if failure.Dispatch == bridge.DispatchUncertain {
		t.Fatalf("failure dispatch = %q, idempotent read receipt must never be uncertain", failure.Dispatch)
	}
	if fake.calls != 1 {
		t.Fatalf("MarkRead transport calls = %d, want 1", fake.calls)
	}
}

func TestMarkReadTransientFailureDoesNotRetireGeneration(t *testing.T) {
	host := newTestApp(t)
	lifecycleTransport := &fakeTransport{}
	a := newTestAdapter(t, host, lifecycleTransport)
	run, err := a.Start(context.Background(), bridge.StartRequest{
		AccountID:  "google-primary",
		Generation: 1,
	}, nil)
	if err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	t.Cleanup(func() { stopRun(t, run) })
	lifecycleTransport.emit(&gmproto.Conversation{ConversationID: "ready"})
	<-run.Ready()

	fake := &fakeReadSendClient{err: errors.New("transport timeout")}
	installReadSendClient(t, host.GetClient(), fake)
	err = a.MarkRead(context.Background(), bridge.ReadReceiptRequest{
		Conversation: bridge.ConversationRef{RemoteID: "conversation-id"},
		Messages:     []bridge.MessageRef{{RemoteID: "message-id"}},
	})
	failure := requireMarkReadOpError(t, err)
	if failure.Class != bridge.FailureTransient ||
		failure.Operation != "mark_read" ||
		failure.Fingerprint != "google_mark_read_failed" ||
		failure.Dispatch != bridge.DispatchNotCalled {
		t.Fatalf("failure = %+v, want retryable google_mark_read_failed", failure)
	}
	if !host.Connected.Load() {
		t.Fatal("transient read failure marked the connected receive generation lost")
	}
	select {
	case terminal := <-run.Done():
		t.Fatalf("transient read failure retired the receive generation with %v", terminal)
	default:
	}
	if host.GoogleStatus().NeedsRepair {
		t.Fatal("transient read failure parked the Google lifecycle")
	}
}

func TestMarkReadAuthExpiryReportsToLifecycleAndRemainsRetryable(t *testing.T) {
	host := newTestApp(t)
	lifecycleTransport := &fakeTransport{}
	a := newTestAdapter(t, host, lifecycleTransport)
	run, err := a.Start(context.Background(), bridge.StartRequest{
		AccountID:  "google-primary",
		Generation: 1,
	}, nil)
	if err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	lifecycleTransport.emit(&gmproto.Conversation{ConversationID: "ready"})
	<-run.Ready()

	fake := &fakeReadSendClient{err: errors.New("google returned HTTP 401 for MarkRead")}
	installReadSendClient(t, host.GetClient(), fake)
	err = a.MarkRead(context.Background(), bridge.ReadReceiptRequest{
		Conversation: bridge.ConversationRef{RemoteID: "conversation-id"},
		Messages:     []bridge.MessageRef{{RemoteID: "message-id"}},
	})
	failure := requireMarkReadOpError(t, err)
	if failure.Class != bridge.FailureCredentialsExpired ||
		failure.Fingerprint != "google_auth_expired" ||
		failure.Dispatch != bridge.DispatchNotCalled {
		t.Fatalf(
			"failure = %+v, want credentials-expired google_auth_expired retaining DispatchNotCalled",
			failure,
		)
	}

	select {
	case terminal := <-run.Done():
		terminalFailure, ok := asOpError(terminal)
		if !ok || (terminalFailure.Class != bridge.FailureCredentialsExpired &&
			terminalFailure.Class != bridge.FailureUpgradeRequired) {
			t.Fatalf("terminal = %v, want credentials_expired/upgrade_required", terminal)
		}
		if terminalFailure.Dispatch != bridge.DispatchNotCalled {
			t.Fatalf(
				"terminal dispatch = %q, want retained DispatchNotCalled",
				terminalFailure.Dispatch,
			)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("auth-expired read failure did not reach the lifecycle owner")
	}
}

func newReadSendTestAdapter(t *testing.T, fake *fakeReadSendClient) *Adapter {
	t.Helper()
	host := newTestApp(t)
	legacy := newLegacyClient(t)
	generation := host.BeginGoogleGeneration(legacy)
	t.Cleanup(generation.Release)
	host.Connected.Store(true)
	installReadSendClient(t, legacy, fake)
	return New("google-primary", host, func() bool { return true })
}

type readSendClientSeamProbe struct {
	calls int
}

func installReadSendClient(
	t *testing.T,
	want *client.Client,
	fake readSendClient,
) *readSendClientSeamProbe {
	t.Helper()
	probe := &readSendClientSeamProbe{}
	previous := readSendClientFor
	readSendClientFor = func(got *client.Client) readSendClient {
		probe.calls++
		if got != want {
			t.Fatalf("read client source = %p, want App.GetClient() %p", got, want)
		}
		return fake
	}
	t.Cleanup(func() { readSendClientFor = previous })
	return probe
}

func requireMarkReadOpError(t *testing.T, err error) bridge.OpError {
	t.Helper()
	if err == nil {
		t.Fatal("MarkRead() error = nil, want classified failure")
	}
	failure, ok := asOpError(err)
	if !ok {
		t.Fatalf("MarkRead() error = %T %v, want bridge.OpError", err, err)
	}
	return failure
}

type fakeReadSendClient struct {
	err      error
	onCall   func(context.Context, string) error
	messages []*gmproto.Message
	lists    int

	calls          int
	conversationID string
	messageID      string
}

func (f *fakeReadSendClient) FetchMessages(ctx context.Context, id string, count int64, cursor *gmproto.Cursor) (*gmproto.ListMessagesResponse, error) {
	f.lists++
	if id != "conv-1" || count != 50 || cursor != nil {
		return nil, errors.New("expected latest 50 messages for conv-1")
	}
	if f.onCall != nil {
		if err := f.onCall(ctx, "list"); err != nil {
			return nil, err
		}
	}
	return &gmproto.ListMessagesResponse{Messages: f.messages}, f.err
}

func (f *fakeReadSendClient) MarkRead(ctx context.Context, conversationID, messageID string) error {
	f.calls++
	f.conversationID = conversationID
	f.messageID = messageID
	if f.onCall != nil {
		return f.onCall(ctx, "mark")
	}
	return f.err
}

func TestMarkReadWithClientRejectsStaleClientAndDelegatesCurrent(t *testing.T) {
	fake := &fakeReadSendClient{}
	host := newTestApp(t)
	legacy := newLegacyClient(t)
	legacy.GM = &libgm.Client{}
	generation := host.BeginGoogleGeneration(legacy)
	t.Cleanup(generation.Release)
	host.Connected.Store(true)
	installReadSendClient(t, legacy, fake)
	adapter := New("google-primary", host, func() bool { return true })

	staleErr := adapter.MarkReadWithClient(context.Background(), &libgm.Client{}, "conv-1", "msg-1")
	failure := requireMarkReadOpError(t, staleErr)
	if failure.Class != bridge.FailureUnsupported || failure.Dispatch != bridge.DispatchNotCalled || !errors.Is(staleErr, ErrGoogleReadReceiptClientChanged) {
		t.Fatalf("stale MarkReadWithClient() failure = %+v, want FailureUnsupported/DispatchNotCalled/ErrGoogleReadReceiptClientChanged", failure)
	}
	if fake.calls != 0 {
		t.Fatalf("fake.calls = %d, want 0", fake.calls)
	}

	if err := adapter.MarkReadWithClient(context.Background(), legacy.GM, "conv-1", "msg-1"); err != nil {
		t.Fatalf("current MarkReadWithClient() error = %v", err)
	}
	if fake.calls != 1 || fake.conversationID != "conv-1" || fake.messageID != "msg-1" {
		t.Fatalf("fake = %+v, want 1 call for conv-1/msg-1", fake)
	}
}

func TestMarkReadWithClientSendsThroughCheckedClientEvenIfHostSwaps(t *testing.T) {
	fake1 := &fakeReadSendClient{}
	fake2 := &fakeReadSendClient{}
	host := newTestApp(t)
	legacy1 := newLegacyClient(t)
	legacy1.GM = &libgm.Client{}
	legacy2 := newLegacyClient(t)
	legacy2.GM = &libgm.Client{}
	gen1 := host.BeginGoogleGeneration(legacy1)
	t.Cleanup(gen1.Release)
	host.Connected.Store(true)

	previous := readSendClientFor
	readSendClientFor = func(got *client.Client) readSendClient {
		if got == legacy1 {
			// Simulate the host client swapping before send completes; MarkReadWithClient
			// must have kept the checked legacy1 rather than re-reading GetClient().
			gen2 := host.BeginGoogleGeneration(legacy2)
			t.Cleanup(gen2.Release)
			return fake1
		}
		return fake2
	}
	t.Cleanup(func() { readSendClientFor = previous })

	adapter := New("google-primary", host, func() bool { return true })
	if err := adapter.MarkReadWithClient(context.Background(), legacy1.GM, "conv-1", "msg-1"); err != nil {
		t.Fatalf("MarkReadWithClient() error = %v", err)
	}
	if fake1.calls != 1 || fake2.calls != 0 {
		t.Fatalf("fake calls = (legacy1:%d, legacy2:%d), want (1, 0)", fake1.calls, fake2.calls)
	}
}

func TestListReadMessagesWithClient(t *testing.T) {
	host := newTestApp(t)
	transport := &fakeTransport{}
	a := newTestAdapter(t, host, transport)
	run, err := a.Start(context.Background(), bridge.StartRequest{AccountID: "google-primary", Generation: 1}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stopRun(t, run) })
	transport.emit(&gmproto.Conversation{ConversationID: "ready"})
	<-run.Ready()
	cli := host.GetClient()
	fake := &fakeReadSendClient{messages: []*gmproto.Message{
		{MessageID: "m3", Timestamp: 1003, MessageStatus: &gmproto.MessageStatus{Status: gmproto.MessageStatusType_INCOMING_COMPLETE}},
		{MessageID: "m2", Timestamp: 1002, MessageStatus: &gmproto.MessageStatus{Status: gmproto.MessageStatusType_TOMBSTONE_PARTICIPANT_LEFT}},
		{MessageID: "m1", Timestamp: 1001, MessageStatus: &gmproto.MessageStatus{Status: gmproto.MessageStatusType_OUTGOING_COMPLETE}},
	}}
	installReadSendClient(t, cli, fake)
	list := func(c any) ([]bridge.GoogleReadMessage, error) {
		return a.ListReadMessagesWithClient(context.Background(), c, "conv-1")
	}
	if _, err := list(&libgm.Client{}); !errors.Is(err, ErrGoogleReadReceiptClientChanged) || fake.lists != 0 {
		t.Fatalf("stale client list = %v, requests = %d", err, fake.lists)
	}
	want := []bridge.GoogleReadMessage{
		{ID: "m3", TimestampUS: 1003},
		{ID: "m2", TimestampUS: 1002, System: true},
		{ID: "m1", TimestampUS: 1001, FromMe: true},
	}
	if got, err := list(cli.GM); err != nil || !slices.Equal(got, want) {
		t.Fatalf("phone list = %+v, %v, want %+v", got, err, want)
	}
	for _, cause := range []error{libgm.ErrPhoneNotResponding, errors.New("google returned HTTP 401 for FetchMessages")} {
		fake.err = cause
		if _, err := list(cli.GM); !errors.Is(err, cause) {
			t.Fatalf("list error = %v, want %v", err, cause)
		}
		if !host.Connected.Load() || a.holdIfPhoneSilent("send_text") != nil {
			t.Fatal("list error retired the connection or held text sends")
		}
	}
	a.phoneUnanswered("send_text", "")
	if _, err := list(cli.GM); err == nil || fake.lists != 3 {
		t.Fatalf("silent phone list = %v, requests = %d, want held without a fourth call", err, fake.lists)
	}
}

func TestLateMarkReadAuthFailureCannotRetireReplacement(t *testing.T) {
	host := newTestApp(t)
	transport := &fakeTransport{}
	a := newTestAdapter(t, host, transport)
	start := func(generation bridge.Generation) bridge.Run {
		run, err := a.Start(context.Background(), bridge.StartRequest{AccountID: "google-primary", Generation: generation}, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { stopRun(t, run) })
		transport.emit(&gmproto.Conversation{ConversationID: "ready"})
		<-run.Ready()
		return run
	}
	first := start(1)
	cli := host.GetClient()
	fail := errors.New("google returned HTTP 401 for MarkRead")
	installReadSendClient(t, cli, &fakeReadSendClient{onCall: func(context.Context, string) error {
		stopRun(t, first)
		start(2)
		return fail
	}})
	err := a.MarkReadWithClient(context.Background(), cli.GM, "conv-1", "m1")
	if !errors.Is(err, fail) || !host.Connected.Load() || host.GoogleStatus().NeedsRepair {
		t.Fatalf("late error = %v, replacement status = %+v", err, host.GoogleStatus())
	}
}

func TestGoogleWebReceiptInFlight(t *testing.T) {
	for _, event := range []string{"cancel during list", "cancel during mark", "swap after list"} {
		t.Run(event, func(t *testing.T) {
			text := &fakeTextSendClient{}
			answerEverything(text)
			a := newTextSendTestAdapter(t, text)
			a.lookupTimeoutOverride = 2 * time.Minute
			cli := a.host.GetClient()
			if err := a.host.Store.UpsertConversation(&db.Conversation{
				ConversationID: "conv-1", SourcePlatform: "sms", LastMessageTS: 2, Participants: "[]",
			}); err != nil {
				t.Fatal(err)
			}
			tracker := web.NewGoogleReadReceipts()
			tracker.Observe(cli.GM, &gmproto.Conversation{ConversationID: "conv-1", LatestMessageID: "m1", LastMessageTimestamp: 1000})
			handler := web.APIHandlerWithOptions(a.host.Store, cli, zerolog.Nop(), nil, web.APIOptions{
				GoogleReadReceipts: tracker, GooglePhone: a,
			})
			browser, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			phone := &fakeReadSendClient{messages: []*gmproto.Message{{MessageID: "m2", Timestamp: 2000}, {MessageID: "m1", Timestamp: 1000}, {MessageID: "m0", Timestamp: 500}}}
			phone.onCall = func(ctx context.Context, operation string) error {
				if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) < time.Minute || time.Until(deadline) > a.lookupTimeoutOverride {
					t.Errorf("%s deadline = %v, want only the adapter timeout", operation, deadline)
				}
				if event == "swap after list" && operation == "list" {
					replacement := a.host.BeginGoogleGeneration(newLegacyClient(t))
					t.Cleanup(replacement.Release)
					a.host.Connected.Store(true)
				}
				if event == "cancel during "+operation {
					go cancel()
					<-browser.Done()
					if err := ctx.Err(); err != nil {
						return &libgm.PhoneWaitCanceledError{Err: err}
					}
				}
				return nil
			}
			installReadSendClient(t, cli, phone)
			body := `{"conversation_id":"conv-1","messages":[{"message_id":"local","source_id":"m2","timestamp_ms":2}]}`
			req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/api/read-receipts", strings.NewReader(body))
			req.Header.Set("Origin", "http://127.0.0.1")
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req.WithContext(browser))
			if rec.Code != http.StatusOK || phone.lists != 1 {
				t.Fatalf("status %d, lists %d, response %s", rec.Code, phone.lists, rec.Body)
			}
			if event == "swap after list" {
				if phone.calls != 0 || !strings.Contains(rec.Body.String(), `"sent":0`) {
					t.Fatalf("mark calls = %d on changed client, response %s", phone.calls, rec.Body)
				}
				return
			}
			if err := sendText(t, a, "immediate-reply"); err != nil || text.sendCalls != 1 {
				t.Fatalf("text after browser cancellation = %v, sends = %d", err, text.sendCalls)
			}
			if browser.Err() != context.Canceled || phone.calls != 1 || phone.messageID != "m2" || !strings.Contains(rec.Body.String(), `"sent":1`) {
				t.Fatalf("browser = %v, mark calls = %d for %q, response %s", browser.Err(), phone.calls, phone.messageID, rec.Body)
			}
		})
	}
}

func TestPinnedMarkReadUncertainLeavesSendsUnheldWhileDispatcherMarkReadHolds(t *testing.T) {
	t.Run("pinned web receipt uncertain failure leaves sends unheld", func(t *testing.T) {
		fake := &fakeReadSendClient{err: libgm.ErrPhoneNotResponding}
		a := newReadSendTestAdapter(t, fake)
		cli := a.host.GetClient()

		err := a.MarkReadWithClient(context.Background(), cli.GM, "conversation-id", "message-id")
		failure := requireMarkReadOpError(t, err)
		if failure.Dispatch != bridge.DispatchUncertain {
			t.Fatalf("pinned failure.Dispatch = %q, want DispatchUncertain", failure.Dispatch)
		}
		if held := a.holdIfPhoneSilent("send_text"); held != nil {
			t.Fatalf("pinned MarkReadWithClient held outgoing sends: %+v", *held)
		}
	})

	t.Run("dispatcher MarkRead uncertain failure still holds sends", func(t *testing.T) {
		fake := &fakeReadSendClient{err: libgm.ErrPhoneNotResponding}
		a := newReadSendTestAdapter(t, fake)

		err := a.MarkRead(context.Background(), bridge.ReadReceiptRequest{
			Conversation: bridge.ConversationRef{RemoteID: "conversation-id"},
			Messages:     []bridge.MessageRef{{RemoteID: "message-id"}},
		})
		failure := requireMarkReadOpError(t, err)
		if failure.Dispatch != bridge.DispatchUncertain {
			t.Fatalf("dispatcher failure.Dispatch = %q, want DispatchUncertain", failure.Dispatch)
		}
		if held := a.holdIfPhoneSilent("send_text"); held == nil {
			t.Fatal("dispatcher MarkRead did not hold outgoing sends after ErrPhoneNotResponding")
		}
	})

	t.Run("pinned web receipt success does not clear a concurrent send hold", func(t *testing.T) {
		fake := &fakeReadSendClient{}
		a := newReadSendTestAdapter(t, fake)
		cli := a.host.GetClient()
		fake.onCall = func(_ context.Context, operation string) error {
			if operation == "mark" {
				// Simulate a send timeout establishing a silence hold while the
				// pinned web receipt is already in flight.
				a.phoneUnanswered("send_text", "")
			}
			return nil
		}

		if err := a.MarkReadWithClient(context.Background(), cli.GM, "conversation-id", "message-id"); err != nil {
			t.Fatalf("pinned MarkReadWithClient() error = %v", err)
		}
		if held := a.holdIfPhoneSilent("send_text"); held == nil {
			t.Fatal("pinned MarkReadWithClient cleared an existing send hold")
		}
	})
}
