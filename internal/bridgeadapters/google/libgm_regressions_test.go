package google

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/mautrix-gmessages/pkg/libgm"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/events"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"
	"go.mau.fi/util/exhttp"
	"go.mau.fi/util/pblite"
	"google.golang.org/protobuf/proto"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/client"
	"github.com/maxghenis/openmessage/internal/messaging"
	"github.com/maxghenis/openmessage/internal/storage/blob"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func newRealTestGMClient(t *testing.T, rt http.RoundTripper) *libgm.Client {
	t.Helper()
	auth := libgm.NewAuthData()
	auth.TachyonAuthToken = []byte("test-token")
	auth.Browser = &gmproto.Device{SourceID: "browser"}
	auth.Mobile = &gmproto.Device{SourceID: "mobile"}
	cli := libgm.NewClient(auth, nil, zerolog.Nop(), exhttp.ClientSettings{
		TransportOverride: func(exhttp.ClientSettings) http.RoundTripper {
			return rt
		},
	})
	cli.SetEventHandler(func(any) {})
	return cli
}

func decodeOutgoingRPC(t *testing.T, req *http.Request) (string, gmproto.ActionType) {
	t.Helper()
	body, err := io.ReadAll(req.Body)
	if err != nil {
		t.Fatalf("read request body: %v", err)
	}
	var out gmproto.OutgoingRPCMessage
	if err := pblite.Unmarshal(body, &out); err != nil {
		t.Fatalf("unmarshal OutgoingRPCMessage: %v", err)
	}
	var rpcData gmproto.OutgoingRPCData
	if err := proto.Unmarshal(out.GetData().GetMessageData(), &rpcData); err != nil {
		t.Fatalf("unmarshal OutgoingRPCData: %v", err)
	}
	return out.GetData().GetRequestID(), rpcData.GetAction()
}

func okOutgoingRPCResponse(req *http.Request) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{libgm.ContentTypePBLite}},
		Body:       io.NopCloser(bytes.NewReader([]byte("[]"))),
		Request:    req,
	}
}

func encodeIncomingRPCFrame(t *testing.T, cli *libgm.Client, reqID string, action gmproto.ActionType, payload proto.Message) *gmproto.IncomingRPCMessage {
	t.Helper()
	data := &gmproto.RPCMessageData{
		SessionID: reqID,
		Action:    action,
	}
	if payload != nil {
		plaintext, err := proto.Marshal(payload)
		if err != nil {
			t.Fatalf("marshal payload: %v", err)
		}
		enc, err := cli.AuthData.RequestCrypto.Encrypt(plaintext)
		if err != nil {
			t.Fatalf("encrypt payload: %v", err)
		}
		data.EncryptedData = enc
	}
	raw, err := proto.Marshal(data)
	if err != nil {
		t.Fatalf("marshal RPCMessageData: %v", err)
	}
	return &gmproto.IncomingRPCMessage{
		ResponseID:  "resp-" + reqID,
		BugleRoute:  gmproto.BugleRoute_DataEvent,
		MessageType: gmproto.MessageType_BUGLE_MESSAGE,
		MessageData: raw,
	}
}

// scaledDispatcherClock scales the dispatcher's 60 s transport timer down to a
// fast test bound so removing the adapter's lookup deadline immediately fails
// as DispatchUncertain rather than waiting 60 s.
type scaledDispatcherClock struct {
	reactionDispatchClock
	transportBound time.Duration
}

func (c *scaledDispatcherClock) NewTimer(d time.Duration) messaging.Timer {
	if d >= 30*time.Second && c.transportBound > 0 {
		d = c.transportBound
	}
	return messaging.SystemClock{}.NewTimer(d)
}

// Regression for P1 (internal/bridgeadapters/google/libgm_compat.go:17):
// upstream libgm waits 60 s for the phone after the relay POST returns, which
// would exceed the dispatcher's 60 s bound after even a short relay delay and
// mark an untouched send DispatchUncertain. Bounding the lookup context inside
// the adapter finishes inside the dispatcher bound, preserves DispatchNotCalled
// (keeping safe automatic retry), and never calls SendMessage/SendReaction.
func TestSendLookupDeadlinePreservesDispatchNotCalledAndSafeRetry(t *testing.T) {
	var actionsMu sync.Mutex
	var actions []gmproto.ActionType
	recordAction := func(action gmproto.ActionType) {
		actionsMu.Lock()
		actions = append(actions, action)
		actionsMu.Unlock()
	}

	gmCli := newRealTestGMClient(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		_, action := decodeOutgoingRPC(t, req)
		recordAction(action)
		// Simulate relay POST latency before the silent phone wait starts.
		select {
		case <-time.After(20 * time.Millisecond):
		case <-req.Context().Done():
			return nil, req.Context().Err()
		}
		return okOutgoingRPCResponse(req), nil
	}))
	t.Cleanup(gmCli.Disconnect)

	// 1) Direct adapter check across SendText, SendReaction, and SendMedia.
	for _, kind := range []string{"text", "reaction", "media"} {
		t.Run(kind, func(t *testing.T) {
			actionsMu.Lock()
			actions = nil
			actionsMu.Unlock()

			host := newTestApp(t)
			legacy := &client.Client{GM: gmCli, Logger: zerolog.Nop()}
			gen := host.BeginGoogleGeneration(legacy)
			t.Cleanup(gen.Release)
			host.Connected.Store(true)

			adapter := New("google-primary", host, func() bool { return true })
			adapter.lookupTimeoutOverride = 70 * time.Millisecond

			ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
			defer cancel()

			start := time.Now()
			var err error
			switch kind {
			case "text":
				_, err = adapter.SendText(ctx, bridge.TextRequest{
					Conversation: bridge.ConversationRef{RemoteID: "conv-1"},
					Body:         "hello",
					RequestID:    "req-" + kind,
				})
			case "reaction":
				_, err = adapter.SendReaction(ctx, bridge.ReactionRequest{
					Conversation: bridge.ConversationRef{RemoteID: "conv-1"},
					Target:       bridge.MessageRef{RemoteID: "msg-1"},
					Emoji:        "👍",
					Action:       bridge.ReactionAdd,
					RequestID:    "req-" + kind,
				})
			case "media":
				_, err = adapter.SendMedia(ctx, bridge.MediaRequest{
					Conversation: bridge.ConversationRef{RemoteID: "conv-1"},
					Reader:       strings.NewReader("bytes"),
					Size:         5,
					Filename:     "a.txt",
					MIME:         "text/plain",
					RequestID:    "req-" + kind,
				})
			}
			elapsed := time.Since(start)
			if elapsed >= 250*time.Millisecond {
				t.Fatalf("elapsed = %s, lookup did not abort inside dispatcher bound", elapsed)
			}
			failure, ok := asOpError(err)
			if !ok {
				t.Fatalf("err = %v, want bridge.OpError", err)
			}
			if failure.Class != bridge.FailureTransient || failure.Dispatch != bridge.DispatchNotCalled {
				t.Fatalf("failure = %+v, want transient + DispatchNotCalled", failure)
			}
			if !errors.Is(failure.Cause, libgm.ErrPhoneNotResponding) {
				t.Fatalf("failure cause = %v, want ErrPhoneNotResponding", failure.Cause)
			}
			if failure.RetryAt.IsZero() {
				t.Fatalf("failure RetryAt is zero; expected silence backoff retry time")
			}
			actionsMu.Lock()
			gotActions := append([]gmproto.ActionType(nil), actions...)
			actionsMu.Unlock()
			if len(gotActions) != 1 || gotActions[0] != gmproto.ActionType_GET_CONVERSATION {
				t.Fatalf("RPC actions = %v, want only GET_CONVERSATION (no send/upload)", gotActions)
			}
		})
	}

	// 2) End-to-end through the real MessageService dispatcher: the outbox
	// must record not_dispatched (status queued, retryable), NOT uncertain.
	t.Run("dispatcher_keeps_outbox_retryable", func(t *testing.T) {
		f := newReactionDispatchFixture(t)
		scaledClock := &scaledDispatcherClock{
			reactionDispatchClock: reactionDispatchClock{now: f.clock.Now()},
			transportBound:        250 * time.Millisecond,
		}
		legacy := &client.Client{GM: gmCli, Logger: zerolog.Nop()}
		gen := f.adapter.host.BeginGoogleGeneration(legacy)
		t.Cleanup(gen.Release)
		f.adapter.host.Connected.Store(true)
		f.adapter.lookupTimeoutOverride = 70 * time.Millisecond
		// Install the real *libgm.Client directly (clearing the fixture's fake seam).
		installTextSendClient(t, legacy, gmCli)

		service, err := messaging.NewMessageService(
			f.store,
			reactionDispatchRegistry{accountID: reactionDispatchAccountID, adapter: f.adapter},
			nil,
			scaledClock,
			messaging.CryptoIDSource{},
		)
		if err != nil {
			t.Fatalf("messaging.NewMessageService: %v", err)
		}
		sub, err := service.SendText(f.ctx, messaging.SendTextCommand{
			CommonCommand: f.common(),
			Body:          "must stay retryable",
		})
		if err != nil {
			t.Fatalf("SendText: %v", err)
		}
		if _, err := service.DispatchDue(f.ctx, 1); err != nil {
			t.Fatalf("DispatchDue: %v", err)
		}
		delivery, err := service.Get(f.ctx, sub.OutboxID)
		if err != nil {
			t.Fatalf("service.Get: %v", err)
		}
		if delivery.State != messaging.OutboxNotDispatched {
			t.Fatalf("delivery state = %q (error_class=%q error_code=%q), want not_dispatched (safe retry, not uncertain)",
				delivery.State, delivery.ErrorClass, delivery.ErrorCode)
		}
	})
}

// Regression for P1 (internal/bridgeadapters/google/libgm_compat.go:40):
// an HTTP 401 on the IsBugleDefault probe POST must preserve the underlying
// auth error so classifyTransportError returns FailureCredentialsExpired and
// triggers credential repair, both normally and while phone_not_responding.
func TestProbeSurfacesHTTP401ForCredentialRepair(t *testing.T) {
	for _, phoneOff := range []bool{false, true} {
		name := "online"
		if phoneOff {
			name = "phone_not_responding"
		}
		t.Run(name, func(t *testing.T) {
			gmCli := newRealTestGMClient(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusUnauthorized,
					Status:     "401 Unauthorized",
					Header:     http.Header{"Content-Type": []string{"text/plain"}},
					Body:       io.NopCloser(strings.NewReader("SESSION_COOKIE_INVALID")),
					Request:    req,
				}, nil
			}))
			t.Cleanup(gmCli.Disconnect)

			host := newTestApp(t)
			adapter := New("google-primary", host, func() bool { return true })
			adapter.newClient = func() (*client.Client, transportClient, error) {
				return &client.Client{GM: gmCli, Logger: zerolog.Nop()}, gmTransport{gmCli}, nil
			}
			// Bypass real long-polling by starting run directly with gmTransport
			// as Probe transport while keeping Disconnect safe.
			r := &run{
				adapter:   adapter,
				request:   bridge.StartRequest{AccountID: "google-primary", Generation: 1},
				transport: gmTransport{gmCli},
				ready:     make(chan struct{}),
				done:      make(chan error, 1),
				stopped:   make(chan struct{}),
				finish:    make(chan error, 1),
				activity:  make(chan struct{}),
				admitting: true,
			}
			if phoneOff {
				r.phoneNotResponding = true
			}

			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			_, err := r.Probe(ctx)
			failure, ok := asOpError(err)
			if !ok {
				t.Fatalf("Probe() err = %v, want bridge.OpError", err)
			}
			if failure.Class != bridge.FailureCredentialsExpired {
				t.Fatalf("Probe() failure class = %q (fingerprint=%q, cause=%v), want credentials_expired",
					failure.Class, failure.Fingerprint, failure.Cause)
			}
			if failure.Fingerprint != "google_auth_expired" {
				t.Fatalf("Probe() fingerprint = %q, want google_auth_expired", failure.Fingerprint)
			}
		})
	}
}

// Regression for P1 (internal/bridgeadapters/google/libgm_compat.go:40):
// IsBugleDefault returning Success == false still proves relay + phone
// reachability, and the probe must succeed even when libgm.Client.IsConnected()
// is false (the transient nil window while long polling reopens).
func TestProbeAcceptsFalseAndSucceedsWhileLongPollReopens(t *testing.T) {
	var gmCli *libgm.Client
	var mu sync.Mutex
	gmCli = newRealTestGMClient(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		reqID, action := decodeOutgoingRPC(t, req)
		if action != gmproto.ActionType_IS_BUGLE_DEFAULT {
			t.Errorf("unexpected action %v", action)
		}
		go func() {
			// Simulate the long poll reopening 20ms after the probe POST and
			// delivering an IsBugleDefault response with Success == false.
			time.Sleep(20 * time.Millisecond)
			mu.Lock()
			c := gmCli
			mu.Unlock()
			c.HandleRPCMsg(encodeIncomingRPCFrame(t, c, reqID, gmproto.ActionType_IS_BUGLE_DEFAULT, &gmproto.IsBugleDefaultResponse{
				Success: false,
			}))
		}()
		return okOutgoingRPCResponse(req), nil
	}))
	t.Cleanup(gmCli.Disconnect)

	if gmCli.IsConnected() {
		t.Fatal("precondition: expected IsConnected() == false to model reopening long poll")
	}

	host := newTestApp(t)
	adapter := New("google-primary", host, func() bool { return true })
	r := &run{
		adapter:   adapter,
		request:   bridge.StartRequest{AccountID: "google-primary", Generation: 1},
		transport: gmTransport{gmCli},
		ready:     make(chan struct{}),
		done:      make(chan error, 1),
		stopped:   make(chan struct{}),
		finish:    make(chan error, 1),
		activity:  make(chan struct{}),
		admitting: true,
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	liveness, err := r.Probe(ctx)
	if err != nil {
		t.Fatalf("Probe() error = %v, want nil (Success=false proves reachability even while poll reopens)", err)
	}
	if liveness.AliveAt.IsZero() {
		t.Fatal("Probe() returned zero AliveAt")
	}
}

// Regression for P1 (internal/bridgeadapters/google/libgm_compat.go:40):
// when run.Probe exits early (activity event, generation stop, or context
// cancellation), the underlying IsBugleDefault RPC context must be canceled
// immediately so neither the HTTP call nor the waiter leaks.
func TestProbeCancelsUnderlyingRPCOnExit(t *testing.T) {
	for _, exitBy := range []string{"activity", "ctx_cancel", "stopped"} {
		t.Run(exitBy, func(t *testing.T) {
			rpcStarted := make(chan struct{})
			rpcCanceled := make(chan struct{})
			gmCli := newRealTestGMClient(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if exitBy == "activity" {
					// Relay accepts POST so activity may safely shortcut phone wait.
					close(rpcStarted)
					return okOutgoingRPCResponse(req), nil
				}
				close(rpcStarted)
				<-req.Context().Done()
				close(rpcCanceled)
				return nil, req.Context().Err()
			}))
			t.Cleanup(gmCli.Disconnect)

			host := newTestApp(t)
			adapter := New("google-primary", host, func() bool { return true })
			r := &run{
				adapter:   adapter,
				request:   bridge.StartRequest{AccountID: "google-primary", Generation: 1},
				transport: gmTransport{gmCli},
				ready:     make(chan struct{}),
				done:      make(chan error, 1),
				stopped:   make(chan struct{}),
				finish:    make(chan error, 1),
				activity:  make(chan struct{}),
				admitting: true,
			}

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			probeDone := make(chan error, 1)
			go func() {
				_, err := r.Probe(ctx)
				probeDone <- err
			}()

			<-rpcStarted
			switch exitBy {
			case "activity":
				// Give WithRelayAcceptedHook a brief moment to close relayAcceptedCh.
				time.Sleep(15 * time.Millisecond)
				r.recordActivity(&gmproto.Conversation{ConversationID: "c1"}, time.Now(), "event:conv")
			case "ctx_cancel":
				cancel()
			case "stopped":
				close(r.stopped)
			}

			if exitBy != "activity" {
				select {
				case <-rpcCanceled:
				case <-time.After(time.Second):
					t.Fatalf("underlying IsBugleDefault RPC was not canceled on %s exit", exitBy)
				}
			}
			select {
			case <-probeDone:
			case <-time.After(time.Second):
				t.Fatalf("Probe did not return on %s exit", exitBy)
			}
		})
	}
}

type stallCloseBody struct {
	ctx    context.Context
	closed atomic.Bool
}

func (b *stallCloseBody) Read([]byte) (int, error) {
	<-b.ctx.Done()
	return 0, b.ctx.Err()
}

func (b *stallCloseBody) Close() error {
	b.closed.Store(true)
	return nil
}

// Regression for P1 (internal/client/client.go:37 & internal/bridgeadapters/google/send.go:67):
// Adapter.DownloadMedia must forward the operation context into
// libgm.Client.DownloadMedia so a stalled HTTP media body aborts on context
// cancellation and closes the response reader instead of stranding the worker.
func TestDownloadMediaForwardsContextAndClosesStalledReader(t *testing.T) {
	var body *stallCloseBody
	var mu sync.Mutex
	gmCli := newRealTestGMClient(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		b := &stallCloseBody{ctx: req.Context()}
		mu.Lock()
		body = b
		mu.Unlock()
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/octet-stream"}},
			Body:       b,
			Request:    req,
		}, nil
	}))
	t.Cleanup(gmCli.Disconnect)

	host := newTestApp(t)
	legacy := &client.Client{GM: gmCli, Logger: zerolog.Nop()}
	gen := host.BeginGoogleGeneration(legacy)
	t.Cleanup(gen.Release)
	host.Connected.Store(true)
	adapter := New("google-primary", host, func() bool { return true })

	opaque, err := json.Marshal(googleDownloadOpaqueV1{
		V:             1,
		MediaID:       "media-stalled-1",
		DecryptionKey: hex.EncodeToString(bytes.Repeat([]byte{0x42}, 32)),
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err = adapter.DownloadMedia(ctx, "google-primary", bridge.MediaRef{
		Opaque: opaque,
		MIME:   "image/jpeg",
	})
	if err == nil {
		t.Fatal("DownloadMedia unexpectedly succeeded on stalled HTTP body")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("DownloadMedia took %s on stalled body, expected prompt ctx abort", elapsed)
	}
	failure, ok := asOpError(err)
	if !ok || !errors.Is(failure.Cause, context.DeadlineExceeded) {
		t.Fatalf("DownloadMedia err = %v, want bridge.OpError wrapping context.DeadlineExceeded", err)
	}
	mu.Lock()
	b := body
	mu.Unlock()
	if b == nil || !b.closed.Load() {
		t.Fatal("stalled media HTTP response body was not closed")
	}
}

// Regression for Carbon P1 #1: if the phone goes silent before libgm's 4-minute
// pinger emits PhoneNotResponding, IsBugleDefault returns libgm.ErrPhoneNotResponding
// at ResponseHardTimeout (35 s) after Google's relay accepted the probe POST.
// run.Probe must treat that as phone-unreachable liveness rather than retiring
// a healthy Google relay generation.
func TestProbeReturnsPhoneNotRespondingBeforePingerEvent(t *testing.T) {
	gmCli := newRealTestGMClient(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return okOutgoingRPCResponse(req), nil
	}))
	gmCli.SetResponseHardTimeout(40 * time.Millisecond)
	t.Cleanup(gmCli.Disconnect)

	host := newTestApp(t)
	adapter := New("google-primary", host, func() bool { return true })
	r := &run{
		adapter:            adapter,
		request:            bridge.StartRequest{AccountID: "google-primary", Generation: 1},
		transport:          gmTransport{gmCli},
		ready:              make(chan struct{}),
		done:               make(chan error, 1),
		stopped:            make(chan struct{}),
		finish:             make(chan error, 1),
		activity:           make(chan struct{}),
		admitting:          true,
		phoneNotResponding: false, // pinger has NOT emitted PhoneNotResponding yet
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	liveness, err := r.Probe(ctx)
	if err != nil {
		t.Fatalf("Probe() error = %v, want phone_not_responding liveness without retiring generation", err)
	}
	if liveness.Detail != "phone_not_responding" || liveness.AliveAt.IsZero() {
		t.Fatalf("Probe() liveness = %+v, want non-zero AliveAt with detail=phone_not_responding", liveness)
	}
}

// Regression for Carbon P1 #2: while phone_not_responding is true, a stalled
// Google relay HTTP POST (*url.Error) must NOT be masked as healthy liveness,
// and an HTTP 401 racing a context deadline must still route to credential
// repair.
func TestProbePhoneOffSurfacesDeadRelayURLErrorAndBoundary401(t *testing.T) {
	t.Run("dead_relay_url_error", func(t *testing.T) {
		gmCli := newRealTestGMClient(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return nil, &url.Error{Op: "Post", URL: req.URL.String(), Err: context.DeadlineExceeded}
		}))
		t.Cleanup(gmCli.Disconnect)

		host := newTestApp(t)
		adapter := New("google-primary", host, func() bool { return true })
		r := &run{
			adapter:            adapter,
			request:            bridge.StartRequest{AccountID: "google-primary", Generation: 1},
			transport:          gmTransport{gmCli},
			ready:              make(chan struct{}),
			done:               make(chan error, 1),
			stopped:            make(chan struct{}),
			finish:             make(chan error, 1),
			activity:           make(chan struct{}),
			admitting:          true,
			phoneNotResponding: true,
		}

		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_, err := r.Probe(ctx)
		failure, ok := asOpError(err)
		if !ok || failure.Class != bridge.FailureTransient {
			t.Fatalf("Probe() err = %v, want FailureTransient retiring dead relay link", err)
		}
	})

	t.Run("activity_before_relay_acceptance_does_not_suppress_401", func(t *testing.T) {
		postEntered := make(chan struct{})
		release401 := make(chan struct{})
		gmCli := newRealTestGMClient(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
			close(postEntered)
			<-release401
			return &http.Response{
				StatusCode: http.StatusUnauthorized,
				Status:     "401 Unauthorized",
				Header:     http.Header{"Content-Type": []string{"text/plain"}},
				Body:       io.NopCloser(strings.NewReader("SESSION_COOKIE_INVALID")),
				Request:    req,
			}, nil
		}))
		t.Cleanup(gmCli.Disconnect)

		host := newTestApp(t)
		adapter := New("google-primary", host, func() bool { return true })
		r := &run{
			adapter:            adapter,
			request:            bridge.StartRequest{AccountID: "google-primary", Generation: 1},
			transport:          gmTransport{gmCli},
			ready:              make(chan struct{}),
			done:               make(chan error, 1),
			stopped:            make(chan struct{}),
			finish:             make(chan error, 1),
			activity:           make(chan struct{}),
			admitting:          true,
			phoneNotResponding: true,
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		errCh := make(chan error, 1)
		go func() {
			_, err := r.Probe(ctx)
			errCh <- err
		}()

		// Wait until Probe has subscribed AND entered the relay HTTP POST
		// before emitting NoDataReceived.
		<-postEntered
		r.recordActivity(&events.NoDataReceived{}, time.Now(), "no_data_received")
		close(release401)

		err := <-errCh
		failure, ok := asOpError(err)
		if !ok || failure.Class != bridge.FailureCredentialsExpired {
			t.Fatalf("Probe() err = %v, want deterministic FailureCredentialsExpired", err)
		}
	})

	t.Run("buffered_401_with_canceled_ctx_preserves_credential_repair", func(t *testing.T) {
		authErr := events.HTTPError{
			Resp: &http.Response{StatusCode: http.StatusUnauthorized, Status: "401 Unauthorized"},
			Body: []byte("SESSION_COOKIE_INVALID"),
		}
		host := newTestApp(t)
		adapter := New("google-primary", host, func() bool { return true })
		r := &run{
			adapter:            adapter,
			request:            bridge.StartRequest{AccountID: "google-primary", Generation: 1},
			ready:              make(chan struct{}),
			done:               make(chan error, 1),
			stopped:            make(chan struct{}),
			finish:             make(chan error, 1),
			activity:           make(chan struct{}),
			admitting:          true,
			phoneNotResponding: true,
		}
		handleProbeResult := func(err error) (bridge.Liveness, error) {
			failure := r.adapter.classifyTransportError(err, "probe", "google_probe_send_failed")
			return bridge.Liveness{}, failure
		}

		// Prefill probeDone with HTTP 401 and cancel ctx BEFORE entering
		// awaitProbe so both select cases are simultaneously ready every time.
		for i := 0; i < 100; i++ {
			probeDone := make(chan error, 1)
			probeDone <- authErr
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			var relayAccepted atomic.Bool
			_, err := r.awaitProbe(ctx, probeDone, nil, nil, nil, &relayAccepted, handleProbeResult)
			failure, ok := asOpError(err)
			if !ok || failure.Class != bridge.FailureCredentialsExpired {
				t.Fatalf("iter %d: awaitProbe() err = %v, want FailureCredentialsExpired when 401 and ctx.Done() tie", i, err)
			}
		}
	})

	t.Run("stalled_401_body_blocking_until_cancel_triggers_credential_repair_immediately", func(t *testing.T) {
		var body *stallCloseBody
		var mu sync.Mutex
		gmCli := newRealTestGMClient(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
			b := &stallCloseBody{ctx: req.Context()}
			mu.Lock()
			body = b
			mu.Unlock()
			return &http.Response{
				StatusCode: http.StatusUnauthorized,
				Status:     "401 Unauthorized",
				Header:     http.Header{"Content-Type": []string{"text/plain"}},
				Body:       b,
				Request:    req,
			}, nil
		}))
		t.Cleanup(gmCli.Disconnect)

		host := newTestApp(t)
		adapter := New("google-primary", host, func() bool { return true })
		r := &run{
			adapter:            adapter,
			request:            bridge.StartRequest{AccountID: "google-primary", Generation: 1},
			transport:          gmTransport{gmCli},
			ready:              make(chan struct{}),
			done:               make(chan error, 1),
			stopped:            make(chan struct{}),
			finish:             make(chan error, 1),
			activity:           make(chan struct{}),
			admitting:          true,
			phoneNotResponding: true,
		}

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		start := time.Now()
		_, err := r.Probe(ctx)
		if elapsed := time.Since(start); elapsed >= 500*time.Millisecond {
			t.Fatalf("Probe() blocked for %v on 401 with body blocking until cancel", elapsed)
		}
		failure, ok := asOpError(err)
		if !ok || failure.Class != bridge.FailureCredentialsExpired {
			t.Fatalf("Probe() err = %v, want FailureCredentialsExpired for 401 with blocking body", err)
		}
		mu.Lock()
		b := body
		mu.Unlock()
		if b == nil || !b.closed.Load() {
			t.Fatal("stalled 401 response body was not closed")
		}
	})
}

// Regression for Carbon P1 #3: MarkRead must time out strictly inside the
// dispatcher bound (via libgm ResponseHardTimeout or outer WholeCallTimeout),
// mark the result DispatchUncertain, and close phoneSilence.
func TestMarkReadTimeoutSetsUncertainAndClosesPhoneSilence(t *testing.T) {
	for _, mode := range []string{"libgm_hard_timeout", "slow_relay_outer_bound"} {
		t.Run(mode, func(t *testing.T) {
			gmCli := newRealTestGMClient(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if mode == "slow_relay_outer_bound" {
					time.Sleep(25 * time.Millisecond)
				}
				return okOutgoingRPCResponse(req), nil
			}))
			if mode == "libgm_hard_timeout" {
				gmCli.SetResponseHardTimeout(40 * time.Millisecond)
			} else {
				gmCli.SetResponseHardTimeout(5 * time.Second)
			}
			t.Cleanup(gmCli.Disconnect)

			host := newTestApp(t)
			legacy := &client.Client{GM: gmCli, Logger: zerolog.Nop()}
			gen := host.BeginGoogleGeneration(legacy)
			t.Cleanup(gen.Release)
			host.Connected.Store(true)

			adapter := New("google-primary", host, func() bool { return true })
			if mode == "slow_relay_outer_bound" {
				adapter.lookupTimeoutOverride = 60 * time.Millisecond
			}

			ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
			defer cancel()
			err := adapter.MarkRead(ctx, bridge.ReadReceiptRequest{
				Conversation: bridge.ConversationRef{RemoteID: "conv-1"},
				Messages:     []bridge.MessageRef{{RemoteID: "msg-1"}},
			})
			failure, ok := asOpError(err)
			if !ok {
				t.Fatalf("MarkRead() err = %v, want bridge.OpError", err)
			}
			if failure.Dispatch != bridge.DispatchUncertain {
				t.Fatalf("MarkRead() Dispatch = %q, want DispatchUncertain", failure.Dispatch)
			}
			if !errors.Is(failure.Cause, libgm.ErrPhoneNotResponding) {
				t.Fatalf("MarkRead() Cause = %v, want ErrPhoneNotResponding", failure.Cause)
			}
			// Subsequent intent must be held by phoneSilence.
			if held := adapter.holdIfPhoneSilent("send_text"); held == nil {
				t.Fatal("phoneSilence gate did not close after unanswered MarkRead")
			}
		})
	}
}

// Regression for Sol round-3 P1 (send.go:524): if Google's relay accepts
// MarkRead and the parent context is canceled or expires before the phone
// answers, MarkRead receives *libgm.PhoneWaitCanceledError and must set
// DispatchUncertain and close phoneSilence.
func TestMarkReadParentCancelAfterRelayAcceptanceMarksUncertainAndClosesSilence(t *testing.T) {
	gmCli := newRealTestGMClient(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return okOutgoingRPCResponse(req), nil
	}))
	gmCli.SetResponseHardTimeout(5 * time.Second)
	t.Cleanup(gmCli.Disconnect)

	host := newTestApp(t)
	legacy := &client.Client{GM: gmCli, Logger: zerolog.Nop()}
	gen := host.BeginGoogleGeneration(legacy)
	t.Cleanup(gen.Release)
	host.Connected.Store(true)

	adapter := New("google-primary", host, func() bool { return true })
	adapter.lookupTimeoutOverride = 5 * time.Second

	relayAccepted := make(chan struct{})
	var closeOnce sync.Once
	baseCtx, cancel := context.WithCancel(context.Background())
	ctx := libgm.WithRelayAcceptedHook(baseCtx, func() {
		closeOnce.Do(func() { close(relayAccepted) })
	})
	errCh := make(chan error, 1)
	go func() {
		errCh <- adapter.MarkRead(ctx, bridge.ReadReceiptRequest{
			Conversation: bridge.ConversationRef{RemoteID: "conv-1"},
			Messages:     []bridge.MessageRef{{RemoteID: "msg-1"}},
		})
	}()

	<-relayAccepted
	cancel()

	err := <-errCh
	failure, ok := asOpError(err)
	if !ok {
		t.Fatalf("MarkRead() err = %v, want bridge.OpError", err)
	}
	if failure.Dispatch != bridge.DispatchUncertain {
		t.Fatalf("MarkRead() Dispatch = %q, want DispatchUncertain after post-relay parent cancel", failure.Dispatch)
	}
	if held := adapter.holdIfPhoneSilent("send_text"); held == nil {
		t.Fatal("phoneSilence gate did not close on post-relay MarkRead parent cancel")
	}
}

func TestMarkReadPauseCancelDoesNotClosePhoneSilence(t *testing.T) {
	gmCli := newRealTestGMClient(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return okOutgoingRPCResponse(req), nil
	}))
	gmCli.SetResponseHardTimeout(5 * time.Second)
	t.Cleanup(gmCli.Disconnect)

	host := newTestApp(t)
	legacy := &client.Client{GM: gmCli, Logger: zerolog.Nop()}
	gen := host.BeginGoogleGeneration(legacy)
	t.Cleanup(gen.Release)
	host.Connected.Store(true)

	adapter := New("google-primary", host, func() bool { return true })
	adapter.lookupTimeoutOverride = 5 * time.Second

	relayAccepted := make(chan struct{})
	var closeOnce sync.Once
	baseCtx, cancel := context.WithCancelCause(context.Background())
	ctx := libgm.WithRelayAcceptedHook(baseCtx, func() {
		closeOnce.Do(func() { close(relayAccepted) })
	})
	errCh := make(chan error, 1)
	go func() {
		errCh <- adapter.MarkRead(ctx, bridge.ReadReceiptRequest{
			Conversation: bridge.ConversationRef{RemoteID: "conv-1"},
			Messages:     []bridge.MessageRef{{RemoteID: "msg-1"}},
		})
	}()

	<-relayAccepted
	cancel(bridge.ErrReadReceiptPausedCancel)

	err := <-errCh
	failure, ok := asOpError(err)
	if !ok {
		t.Fatalf("MarkRead() err = %v, want bridge.OpError", err)
	}
	if failure.Dispatch != bridge.DispatchUncertain {
		t.Fatalf("MarkRead() Dispatch = %q, want DispatchUncertain", failure.Dispatch)
	}
	if held := adapter.holdIfPhoneSilent("send_text"); held != nil {
		t.Fatalf("phoneSilence gate closed on pause cancel (%+v), want open", *held)
	}
}

type slowUploadMediaClient struct {
	conversation *gmproto.Conversation
	uploadFn     func(context.Context, []byte, string, string) (*gmproto.MediaContent, error)
	sendCalls    atomic.Int32
}

func (c *slowUploadMediaClient) GetConversation(context.Context, string) (*gmproto.Conversation, error) {
	return c.conversation, nil
}

func (c *slowUploadMediaClient) UploadMedia(ctx context.Context, data []byte, filename, mime string) (*gmproto.MediaContent, error) {
	return c.uploadFn(ctx, data, filename, mime)
}

func (c *slowUploadMediaClient) SendMessage(context.Context, *gmproto.SendMessageRequest) (*gmproto.SendMessageResponse, error) {
	c.sendCalls.Add(1)
	return &gmproto.SendMessageResponse{Status: gmproto.SendMessageResponse_SUCCESS}, nil
}

// Regression for Sol round-3 P1 (send.go:676): SendMedia must NOT cap
// UploadMedia to the 45 s phone-RPC WholeCallTimeout; an attachment upload
// longer than lookupTimeoutOverride must succeed inside the media dispatcher's
// upload budget while leaving a full bounded phone-RPC budget for SendMessage.
func TestSendMediaPreservesUploadBudgetBeyondLookupTimeout(t *testing.T) {
	host := newTestApp(t)
	legacy := &client.Client{GM: newRealTestGMClient(t, nil), Logger: zerolog.Nop()}
	t.Cleanup(legacy.GM.Disconnect)
	gen := host.BeginGoogleGeneration(legacy)
	t.Cleanup(gen.Release)
	host.Connected.Store(true)

	adapter := New("google-primary", host, func() bool { return true })
	adapter.lookupTimeoutOverride = 40 * time.Millisecond

	var uploadDeadlineRemaining time.Duration
	fake := &slowUploadMediaClient{
		conversation: &gmproto.Conversation{
			ConversationID: "conv-1",
			Participants:   []*gmproto.Participant{{ID: &gmproto.SmallInfo{Number: "+15550100100"}, IsMe: true}},
		},
		uploadFn: func(ctx context.Context, _ []byte, _, _ string) (*gmproto.MediaContent, error) {
			if d, ok := ctx.Deadline(); ok {
				uploadDeadlineRemaining = time.Until(d)
			}
			// Sleep strictly longer than lookupTimeoutOverride (40ms) to prove
			// UploadMedia is NOT cut off by the phone-RPC bound.
			select {
			case <-time.After(70 * time.Millisecond):
				return &gmproto.MediaContent{MediaID: "m1"}, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		},
	}
	installMediaSendClient(t, legacy, fake)

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()

	if _, err := adapter.SendMedia(ctx, bridge.MediaRequest{
		Conversation: bridge.ConversationRef{RemoteID: "conv-1"},
		Reader:       strings.NewReader("image-bytes"),
		Size:         int64(len("image-bytes")),
		Filename:     "photo.jpg",
		MIME:         "image/jpeg",
		RequestID:    "req-media-upload-budget",
	}); err != nil {
		t.Fatalf("SendMedia() failed when upload exceeded lookupTimeoutOverride: %v", err)
	}
	// With 300ms parent deadline and 40ms reserved for SendMessage, upload
	// should have received ~260ms (well over 40ms, and reserving ~40ms at tail).
	if uploadDeadlineRemaining < 150*time.Millisecond || uploadDeadlineRemaining > 280*time.Millisecond {
		t.Fatalf("upload deadline remaining = %v, want ~260ms (parent 300ms minus 40ms reserved phone-RPC budget)", uploadDeadlineRemaining)
	}

	// Regression for Sol round-4 P1 (send.go:680): the production media
	// dispatcher calls SendMedia with a cancellation-only context (no
	// ctx.Deadline()) and enforces its 5-minute budget via callTransport.
	// Verify through MessageService that SendMedia still sees the effective
	// deadline and reserves lookupTimeout at the tail for SendMessage.
	t.Run("dispatcher_default_5m_bound_sets_upload_reserve", func(t *testing.T) {
		f := newReactionDispatchFixture(t)
		blobs, err := blob.New(filepath.Join(t.TempDir(), "blobs"))
		if err != nil {
			t.Fatalf("blob.New: %v", err)
		}
		legacy := &client.Client{GM: newRealTestGMClient(t, nil), Logger: zerolog.Nop()}
		t.Cleanup(legacy.GM.Disconnect)
		gen := f.adapter.host.BeginGoogleGeneration(legacy)
		t.Cleanup(gen.Release)
		f.adapter.host.Connected.Store(true)

		var gotUploadRemaining time.Duration
		var hasDeadline bool
		mediaFake := &slowUploadMediaClient{
			conversation: &gmproto.Conversation{
				ConversationID: "conversation-id",
				Participants:   []*gmproto.Participant{{ID: &gmproto.SmallInfo{Number: "+15550100100"}, IsMe: true}},
			},
			uploadFn: func(ctx context.Context, _ []byte, _, _ string) (*gmproto.MediaContent, error) {
				if d, ok := ctx.Deadline(); ok {
					hasDeadline = true
					gotUploadRemaining = time.Until(d)
				}
				return &gmproto.MediaContent{MediaID: "m-prod-5m"}, nil
			},
		}
		installMediaSendClient(t, legacy, mediaFake)

		service, err := messaging.NewMessageService(
			f.store,
			reactionDispatchRegistry{accountID: reactionDispatchAccountID, adapter: f.adapter},
			blobs,
			messaging.SystemClock{},
			messaging.CryptoIDSource{},
		)
		if err != nil {
			t.Fatalf("messaging.NewMessageService: %v", err)
		}
		sub, err := service.SendMedia(context.Background(), messaging.SendMediaCommand{
			CommonCommand: f.common(),
			Content:       strings.NewReader("image-bytes"),
			Filename:      "photo.jpg",
			MIME:          "image/jpeg",
		})
		if err != nil {
			t.Fatalf("SendMedia submit: %v", err)
		}
		// Pass a deadline-less context.Background() just like production Run().
		if _, err := service.DispatchDue(context.Background(), 1); err != nil {
			t.Fatalf("DispatchDue: %v", err)
		}
		if !hasDeadline {
			t.Fatal("UploadMedia context had no deadline under production dispatcher")
		}
		wantReserve := 5*time.Minute - client.WholeCallTimeout
		if gotUploadRemaining < wantReserve-10*time.Second || gotUploadRemaining > wantReserve+5*time.Second {
			t.Fatalf("upload deadline remaining = %v, want ~%v (5m dispatcher bound minus %v reserve)",
				gotUploadRemaining, wantReserve, client.WholeCallTimeout)
		}
		delivery, err := service.Get(context.Background(), sub.OutboxID)
		if err != nil {
			t.Fatalf("service.Get: %v", err)
		}
		if delivery.State != messaging.OutboxConfirmed {
			t.Fatalf("delivery state = %q, want confirmed", delivery.State)
		}
	})

	t.Run("dispatcher_upload_reserve_cancels_slow_upload_as_retryable_not_uncertain", func(t *testing.T) {
		f := newReactionDispatchFixture(t)
		blobs, err := blob.New(filepath.Join(t.TempDir(), "blobs"))
		if err != nil {
			t.Fatalf("blob.New: %v", err)
		}
		legacy := &client.Client{GM: newRealTestGMClient(t, nil), Logger: zerolog.Nop()}
		t.Cleanup(legacy.GM.Disconnect)
		gen := f.adapter.host.BeginGoogleGeneration(legacy)
		t.Cleanup(gen.Release)
		f.adapter.host.Connected.Store(true)
		f.adapter.lookupTimeoutOverride = 80 * time.Millisecond

		mediaFake := &slowUploadMediaClient{
			conversation: &gmproto.Conversation{
				ConversationID: "conversation-id",
				Participants:   []*gmproto.Participant{{ID: &gmproto.SmallInfo{Number: "+15550100100"}, IsMe: true}},
			},
			uploadFn: func(ctx context.Context, _ []byte, _, _ string) (*gmproto.MediaContent, error) {
				// Simulate a slow upload that would consume > (200ms - 80ms) = 120ms,
				// leaving insufficient tail budget for SendMessage.
				select {
				case <-time.After(170 * time.Millisecond):
					return &gmproto.MediaContent{MediaID: "m-too-late"}, nil
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			},
		}
		installMediaSendClient(t, legacy, mediaFake)

		service, err := messaging.NewMessageService(
			f.store,
			reactionDispatchRegistry{accountID: reactionDispatchAccountID, adapter: f.adapter},
			blobs,
			messaging.SystemClock{},
			messaging.CryptoIDSource{},
		)
		if err != nil {
			t.Fatalf("messaging.NewMessageService: %v", err)
		}
		service.SetMediaTransportTimeout(200 * time.Millisecond)

		sub, err := service.SendMedia(context.Background(), messaging.SendMediaCommand{
			CommonCommand: f.common(),
			Content:       strings.NewReader("image-bytes"),
			Filename:      "photo.jpg",
			MIME:          "image/jpeg",
		})
		if err != nil {
			t.Fatalf("SendMedia submit: %v", err)
		}
		if _, err := service.DispatchDue(context.Background(), 1); err != nil {
			t.Fatalf("DispatchDue: %v", err)
		}
		if got := mediaFake.sendCalls.Load(); got != 0 {
			t.Fatalf("SendMessage calls = %d, want 0 when upload exceeds tail reserve", got)
		}
		if health := service.DispatchHealth(); health.AbandonedCalls != 0 {
			t.Fatalf("AbandonedCalls = %d, want 0 (upload reserve must end cleanly before dispatcher abandonment)", health.AbandonedCalls)
		}
		delivery, err := service.Get(context.Background(), sub.OutboxID)
		if err != nil {
			t.Fatalf("service.Get: %v", err)
		}
		if delivery.State != messaging.OutboxNotDispatched {
			t.Fatalf("delivery state = %q (error_code=%q), want not_dispatched (safe retry, not uncertain)",
				delivery.State, delivery.ErrorCode)
		}
	})
}

// Regression for Sol round-2 P1 (phone_silence.go:329): unanswered post-lookup
// SendMessage/SendReaction returning *libgm.PhoneWaitCanceledError (deadline
// or cancellation after relay acceptance) closes phoneSilence and marks
// DispatchUncertain, while an HTTP relay *url.Error or 5xx retry timeout does
// not falsely blame the phone.
func TestClassifyUnansweredSendDistinguishesPhoneDeadlineFromHTTPError(t *testing.T) {
	for _, cause := range []error{context.DeadlineExceeded, context.Canceled} {
		t.Run("phone_wait_"+cause.Error(), func(t *testing.T) {
			adapter := New("google-primary", newTestApp(t), func() bool { return true })
			waitErr := &libgm.PhoneWaitCanceledError{Err: cause}
			base := bridge.OpError{Class: bridge.FailureTransient, Operation: "send_text", Cause: waitErr}
			got := adapter.classifyUnansweredSend(base, waitErr)
			if got.Dispatch != bridge.DispatchUncertain {
				t.Fatalf("Dispatch = %q, want DispatchUncertain", got.Dispatch)
			}
			if held := adapter.holdIfPhoneSilent("send_text"); held == nil {
				t.Fatal("phoneSilence gate did not close on PhoneWaitCanceledError")
			}
		})
	}

	t.Run("http_url_error_does_not_close_silence", func(t *testing.T) {
		adapter := New("google-primary", newTestApp(t), func() bool { return true })
		urlErr := &url.Error{Op: "Post", URL: "https://example.invalid", Err: context.DeadlineExceeded}
		base := bridge.OpError{Class: bridge.FailureTransient, Operation: "send_text", Cause: urlErr}
		got := adapter.classifyUnansweredSend(base, urlErr)
		if got.Dispatch == bridge.DispatchNotCalled {
			t.Fatalf("Dispatch = %q, must not mark send DispatchNotCalled", got.Dispatch)
		}
		if held := adapter.holdIfPhoneSilent("send_text"); held != nil {
			t.Fatalf("phoneSilence gate falsely closed on HTTP relay *url.Error: %+v", held)
		}
	})
}

// Regression for Sol round-2 P1 (pkg/libgm/http.go:81): a relay HTTP 503
// expiring during retry backoff at WholeCallTimeout must NOT be classified as
// phone silence and must NOT mark MarkRead uncertain.
func TestRelay503RetryExpiryDoesNotClosePhoneSilence(t *testing.T) {
	gmCli := newRealTestGMClient(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusServiceUnavailable,
			Status:     "503 Service Unavailable",
			Header:     http.Header{"Content-Type": []string{"text/plain"}},
			Body:       io.NopCloser(strings.NewReader("unavailable")),
			Request:    req,
		}, nil
	}))
	t.Cleanup(gmCli.Disconnect)

	host := newTestApp(t)
	legacy := &client.Client{GM: gmCli, Logger: zerolog.Nop()}
	gen := host.BeginGoogleGeneration(legacy)
	t.Cleanup(gen.Release)
	host.Connected.Store(true)

	adapter := New("google-primary", host, func() bool { return true })
	adapter.lookupTimeoutOverride = 50 * time.Millisecond

	err := adapter.MarkRead(context.Background(), bridge.ReadReceiptRequest{
		Conversation: bridge.ConversationRef{RemoteID: "conv-1"},
		Messages:     []bridge.MessageRef{{RemoteID: "msg-1"}},
	})
	failure, ok := asOpError(err)
	if !ok {
		t.Fatalf("MarkRead() err = %v, want bridge.OpError", err)
	}
	if failure.Dispatch != bridge.DispatchNotCalled {
		t.Fatalf("MarkRead() Dispatch = %q, want DispatchNotCalled for relay 503 retry expiry", failure.Dispatch)
	}
	if held := adapter.holdIfPhoneSilent("send_text"); held != nil {
		t.Fatalf("phoneSilence falsely closed on relay 503 retry expiry: %+v", held)
	}
}

// Regression for Sol round-2 P1 (phone_silence.go:329): a slow lookup followed
// by a silent-phone SendMessage hits the whole-call deadline inside the 60 s
// dispatcher bound, returning *libgm.PhoneWaitCanceledError, marking
// DispatchUncertain, and closing phoneSilence.
func TestWholeCallSendDeadlineAfterSlowLookupClosesPhoneSilence(t *testing.T) {
	var gmCli *libgm.Client
	var mu sync.Mutex
	gmCli = newRealTestGMClient(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		reqID, action := decodeOutgoingRPC(t, req)
		if action == gmproto.ActionType_GET_CONVERSATION {
			go func() {
				time.Sleep(35 * time.Millisecond)
				mu.Lock()
				c := gmCli
				mu.Unlock()
				c.HandleRPCMsg(encodeIncomingRPCFrame(t, c, reqID, gmproto.ActionType_GET_CONVERSATION, &gmproto.GetConversationResponse{
					Conversation: &gmproto.Conversation{
						ConversationID: "conv-1",
						Participants:   []*gmproto.Participant{{ID: &gmproto.SmallInfo{Number: "+15550100100"}, IsMe: true}},
					},
				}))
			}()
		}
		return okOutgoingRPCResponse(req), nil
	}))
	gmCli.SetResponseHardTimeout(5 * time.Second)
	t.Cleanup(gmCli.Disconnect)

	host := newTestApp(t)
	legacy := &client.Client{GM: gmCli, Logger: zerolog.Nop()}
	gen := host.BeginGoogleGeneration(legacy)
	t.Cleanup(gen.Release)
	host.Connected.Store(true)

	adapter := New("google-primary", host, func() bool { return true })
	adapter.lookupTimeoutOverride = 75 * time.Millisecond

	_, err := adapter.SendText(context.Background(), bridge.TextRequest{
		Conversation: bridge.ConversationRef{RemoteID: "conv-1"},
		Body:         "hello",
		RequestID:    "req-slow-lookup-send",
	})
	failure, ok := asOpError(err)
	if !ok {
		t.Fatalf("SendText() err = %v, want bridge.OpError", err)
	}
	if failure.Dispatch != bridge.DispatchUncertain {
		t.Fatalf("SendText() Dispatch = %q, want DispatchUncertain", failure.Dispatch)
	}
	if held := adapter.holdIfPhoneSilent("send_text"); held == nil {
		t.Fatal("phoneSilence gate did not close when post-lookup SendMessage hit whole-call deadline")
	}
}

// Regression for Carbon P1 #4: getConversationBounded must never wrap boundary
// HTTP 401, ResponsePayloadError, or HTTP relay *url.Error timeouts as
// libgm.ErrPhoneNotResponding (which would clobber google_auth_expired and
// falsely close phoneSilence).
func TestGetConversationBoundedDoesNotMisclassifyBoundaryAuthOrHTTPError(t *testing.T) {
	cases := []struct {
		name string
		err  error
	}{
		{
			name: "http_401_at_deadline",
			err: events.HTTPError{
				Resp: &http.Response{StatusCode: http.StatusUnauthorized, Status: "401 Unauthorized"},
				Body: []byte("SESSION_COOKIE_INVALID"),
			},
		},
		{
			name: "payload_error_at_deadline",
			err:  &libgm.ResponsePayloadError{Action: gmproto.ActionType_GET_CONVERSATION, AccountSwitch: true},
		},
		{
			name: "relay_url_timeout_at_deadline",
			err:  &url.Error{Op: "Post", URL: "https://example.invalid", Err: context.DeadlineExceeded},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			adapter := New("google-primary", newTestApp(t), func() bool { return true })
			parentCtx := context.Background()
			callCtx, cancel := context.WithTimeout(parentCtx, 15*time.Millisecond)
			defer cancel()

			_, err := adapter.getConversationBounded(callCtx, parentCtx, func(ctx context.Context, _ string) (*gmproto.Conversation, error) {
				<-ctx.Done()
				return nil, tc.err
			}, "conv-1")
			if errors.Is(err, libgm.ErrPhoneNotResponding) {
				t.Fatalf("getConversationBounded wrapped %s as ErrPhoneNotResponding: %v", tc.name, err)
			}
			failure := adapter.classifyTextTransportError(err, "google_conversation_get_failed", bridge.DispatchNotCalled)
			failure = adapter.classifyLookup(failure, err, "intent-1")
			if tc.name == "http_401_at_deadline" {
				if failure.Class != bridge.FailureCredentialsExpired || failure.Fingerprint != "google_auth_expired" {
					t.Fatalf("failure = %+v, want FailureCredentialsExpired + google_auth_expired", failure)
				}
			}
			if failure.Dispatch != bridge.DispatchNotCalled {
				t.Fatalf("failure.Dispatch = %q, want DispatchNotCalled", failure.Dispatch)
			}
			if held := adapter.holdIfPhoneSilent("send_text"); held != nil {
				t.Fatalf("phoneSilence falsely closed for %s: %+v", tc.name, held)
			}
		})
	}
}
