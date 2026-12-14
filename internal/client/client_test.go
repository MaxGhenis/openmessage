package client

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/exhttp"
)

// httpSettings must configure a whole-request GlobalTimeout (so stalled HTTP
// response bodies cannot strand workers or media readers) and install a real
// dialer via WithDialTimeout (exhttp.ClientSettings.Configure ignores a bare
// DialTimeout field unless Dial is populated).
func TestHTTPSettingsConfigureTimeoutsAndDialer(t *testing.T) {
	if httpSettings.GlobalTimeout != 2*time.Minute {
		t.Fatalf("GlobalTimeout = %s, want 2m", httpSettings.GlobalTimeout)
	}
	if httpSettings.DialTimeout != 10*time.Second {
		t.Fatalf("DialTimeout = %s, want 10s", httpSettings.DialTimeout)
	}
	if httpSettings.Dial == nil {
		t.Fatal("Dial is nil; WithDialTimeout must be called so exhttp.Configure installs DialContext")
	}
	if httpSettings.TLSHandshakeTimeout != 10*time.Second {
		t.Fatalf("TLSHandshakeTimeout = %s, want 10s", httpSettings.TLSHandshakeTimeout)
	}
	if httpSettings.ResponseHeaderTimeout != 20*time.Second {
		t.Fatalf("ResponseHeaderTimeout = %s, want 20s", httpSettings.ResponseHeaderTimeout)
	}
	if httpSettings.IdleConnTimeout != 90*time.Second {
		t.Fatalf("IdleConnTimeout = %s, want 90s", httpSettings.IdleConnTimeout)
	}

	compiled := httpSettings.Compile()
	if compiled.Timeout != 2*time.Minute {
		t.Fatalf("compiled http.Client.Timeout = %s, want 2m", compiled.Timeout)
	}
	transport, ok := compiled.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("compiled Transport = %T, want *http.Transport", compiled.Transport)
	}
	if transport.DialContext == nil {
		t.Fatal("compiled http.Transport.DialContext is nil")
	}
	if transport.ResponseHeaderTimeout != 20*time.Second {
		t.Fatalf("compiled ResponseHeaderTimeout = %s, want 20s", transport.ResponseHeaderTimeout)
	}
	if transport.TLSHandshakeTimeout != 10*time.Second {
		t.Fatalf("compiled TLSHandshakeTimeout = %s, want 10s", transport.TLSHandshakeTimeout)
	}
	if transport.IdleConnTimeout != 90*time.Second {
		t.Fatalf("compiled IdleConnTimeout = %s, want 90s", transport.IdleConnTimeout)
	}

	cli := NewForPairing(zerolog.Nop())
	if got := cli.GM.ResponseHardTimeout(); got != RequestTimeout {
		t.Fatalf("NewForPairing ResponseHardTimeout = %s, want %s", got, RequestTimeout)
	}
}

// A server that sends headers and stalls the body must be aborted when
// GlobalTimeout expires or the request context is canceled, rather than
// blocking io.ReadAll indefinitely.
func TestHTTPSettingsAbortStalledBody(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(func() {
		close(release)
		srv.Close()
	})

	t.Run("global_timeout", func(t *testing.T) {
		hc := httpSettings.WithGlobalTimeout(80 * time.Millisecond).Compile()
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := hc.Do(req)
		if err != nil {
			t.Fatalf("Do() error = %v, expected headers to succeed before body stall", err)
		}
		defer resp.Body.Close()
		start := time.Now()
		_, err = io.ReadAll(resp.Body)
		if err == nil {
			t.Fatal("ReadAll unexpectedly succeeded on stalled body")
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("stalled body read took %s, expected GlobalTimeout abort", elapsed)
		}
	})

	t.Run("context_cancel", func(t *testing.T) {
		hc := httpSettings.Compile()
		ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := hc.Do(req)
		if err != nil {
			t.Fatalf("Do() error = %v", err)
		}
		defer resp.Body.Close()
		_, err = io.ReadAll(resp.Body)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("ReadAll err = %v, want context.DeadlineExceeded", err)
		}
	})
}

// No production code builds a libgm client except newGMClient, so none can skip
// httpSettings.
func TestLibgmClientsAreBuiltOnlyByNewGMClient(t *testing.T) {
	root := filepath.Join("..", "..")
	var found []string
	check := func(path string) {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for i := strings.Count(string(data), "libgm.NewClient("); i > 0; i-- {
			found = append(found, filepath.ToSlash(path))
		}
	}
	for _, dir := range []string{"cmd", "internal"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !d.IsDir() && strings.HasSuffix(path, ".go") && !strings.HasSuffix(path, "_test.go") {
				check(path)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	top, err := filepath.Glob(filepath.Join(root, "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range top {
		if !strings.HasSuffix(path, "_test.go") {
			check(path)
		}
	}
	if want := filepath.ToSlash(filepath.Join(root, "internal", "client", "client.go")); len(found) != 1 || found[0] != want {
		t.Fatalf("libgm.NewClient is called from %v; only newGMClient (%s) may build a libgm client", found, want)
	}
}

type closeTrackingRoundTripper struct {
	fn          func(*http.Request) (*http.Response, error)
	closedCount atomic.Int32
}

func (rt *closeTrackingRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return rt.fn(req)
}

func (rt *closeTrackingRoundTripper) CloseIdleConnections() {
	rt.closedCount.Add(1)
}

func TestAuthObservingRoundTripperTriggersOnceOnGoogleRPC401(t *testing.T) {
	var called atomic.Int32
	var gotErrMu sync.Mutex
	var gotErr error
	done := make(chan struct{})
	var closeOnce sync.Once

	newTestTransport := func() *closeTrackingRoundTripper {
		return &closeTrackingRoundTripper{
			fn: func(req *http.Request) (*http.Response, error) {
				status := http.StatusOK
				switch {
				case strings.Contains(req.URL.Path, "/AckMessages") ||
					strings.HasPrefix(req.Header.Get("Authorization"), "SAPISIDHASH "):
					status = http.StatusUnauthorized
				case strings.Contains(req.URL.Path, "/avatar.jpg"):
					status = http.StatusUnauthorized
				case strings.Contains(req.URL.Path, "/500"):
					status = http.StatusInternalServerError
				}
				return &http.Response{
					StatusCode: status,
					Status:     http.StatusText(status),
					Header:     http.Header{"Content-Type": []string{"application/json+protobuf"}},
					Body:       io.NopCloser(bytes.NewReader([]byte("[]"))),
					Request:    req,
				}, nil
			},
		}
	}

	// Non-RPC avatar 401 and 500 must not trigger auth expiry (kept isolated on
	// their own client and drained via SetOnAuthExpired(nil) before counting).
	t.Run("non-RPC 401 and 500 do not trigger", func(t *testing.T) {
		var negCalled atomic.Int32
		negBase := newTestTransport()
		negCli, err := NewFromSessionWithOptions(&SessionData{AuthDataJSON: []byte(`{}`)}, zerolog.Nop(), ClientOptions{
			TransportOverride: func(exhttp.ClientSettings) http.RoundTripper {
				return negBase
			},
			OnAuthExpired: func(error) {
				negCalled.Add(1)
			},
		})
		if err != nil {
			t.Fatalf("NewFromSessionWithOptions(negCli) error = %v", err)
		}
		if negCli.authObserver == nil {
			t.Fatal("expected authObserver to be installed on session client")
		}
		negWrapped := &authObservingRoundTripper{base: negBase, observer: negCli.authObserver}

		avatarReq, _ := http.NewRequest(http.MethodGet, "https://lh3.googleusercontent.com/avatar.jpg", nil)
		if resp, err := negWrapped.RoundTrip(avatarReq); err != nil {
			t.Fatalf("avatar RoundTrip() error = %v", err)
		} else {
			_ = resp.Body.Close()
		}
		err500Req, _ := http.NewRequest(http.MethodPost, "https://instantmessaging-pa.clients6.google.com/$rpc/google.internal.communications.instantmessaging.v1.Messaging/500", nil)
		if resp, err := negWrapped.RoundTrip(err500Req); err != nil {
			t.Fatalf("500 RoundTrip() error = %v", err)
		} else {
			_ = resp.Body.Close()
		}
		negCli.SetOnAuthExpired(nil)
		if got := negCalled.Load(); got != 0 {
			t.Fatalf("OnAuthExpired called %d times on non-auth 401/500, want 0", got)
		}
	})

	// Real Google Messages RPC 401 (e.g., background AckMessages) triggers once, even across concurrent calls.
	base := newTestTransport()
	cli, err := NewFromSessionWithOptions(&SessionData{AuthDataJSON: []byte(`{}`)}, zerolog.Nop(), ClientOptions{
		TransportOverride: func(exhttp.ClientSettings) http.RoundTripper {
			return base
		},
		OnAuthExpired: func(err error) {
			called.Add(1)
			gotErrMu.Lock()
			gotErr = err
			gotErrMu.Unlock()
			closeOnce.Do(func() { close(done) })
		},
	})
	if err != nil {
		t.Fatalf("NewFromSessionWithOptions() error = %v", err)
	}
	rt := cli.authObserver
	if rt == nil {
		t.Fatal("expected authObserver to be installed on session client")
	}
	wrapped := &authObservingRoundTripper{base: base, observer: rt}

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req, _ := http.NewRequest(http.MethodPost, "https://instantmessaging-pa.clients6.google.com/$rpc/google.internal.communications.instantmessaging.v1.Messaging/AckMessages", nil)
			resp, err := wrapped.RoundTrip(req)
			if err != nil {
				t.Errorf("AckMessages RoundTrip() error = %v", err)
				return
			}
			_ = resp.Body.Close()
		}()
	}
	wg.Wait()

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for OnAuthExpired callback")
	}
	cli.SetOnAuthExpired(nil)
	if got := called.Load(); got != 1 {
		t.Fatalf("OnAuthExpired called %d times across concurrent 401s, want 1", got)
	}
	gotErrMu.Lock()
	errText := ""
	if gotErr != nil {
		errText = gotErr.Error()
	}
	gotErrMu.Unlock()
	if !strings.Contains(strings.ToLower(errText), "http 401") || !strings.Contains(errText, "/AckMessages") {
		t.Fatalf("OnAuthExpired err = %q, want substrings 'http 401' and '/AckMessages'", errText)
	}

	wrapped.CloseIdleConnections()
	if got := base.closedCount.Load(); got != 1 {
		t.Fatalf("CloseIdleConnections() calls = %d, want 1", got)
	}
}

func TestLibgmRequest401NotifiesSessionAuthObserver(t *testing.T) {
	notified := make(chan error, 1)
	cli, err := NewFromSessionWithOptions(
		&SessionData{AuthDataJSON: []byte(`{"browser":{"source_id":"b"},"mobile":{"source_id":"m"},"tachyon_token":"dG9r"}`)},
		zerolog.Nop(),
		ClientOptions{
			TransportOverride: func(exhttp.ClientSettings) http.RoundTripper {
				return &closeTrackingRoundTripper{
					fn: func(req *http.Request) (*http.Response, error) {
						return &http.Response{
							StatusCode: http.StatusUnauthorized,
							Status:     "401 Unauthorized",
							Header:     http.Header{},
							Body:       io.NopCloser(strings.NewReader("")),
							Request:    req,
						}, nil
					},
				}
			},
			OnAuthExpired: func(err error) {
				select {
				case notified <- err:
				default:
				}
			},
		},
	)
	if err != nil {
		t.Fatalf("NewFromSessionWithOptions() error = %v", err)
	}

	// SetActiveSession exercises libgm's sendMessageNoResponse path (the same HTTP
	// relay path used by SetTyping/ackBrowserPresence/GET_UPDATES) against a 401.
	if err := cli.GM.SetActiveSession(context.Background()); err == nil {
		t.Fatal("expected SetActiveSession() to fail with HTTP 401")
	}

	select {
	case got := <-notified:
		if got == nil || !strings.Contains(strings.ToLower(got.Error()), "http 401") {
			t.Fatalf("OnAuthExpired err = %v, want HTTP 401", got)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for libgm 401 auth observer notification")
	}

	pairingCli := NewForPairing(zerolog.Nop())
	if pairingCli.authObserver != nil {
		t.Fatal("NewForPairing should not install an authObserver")
	}
}

func TestSetOnAuthExpiredNilWaitsForInFlightCallback(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	cli, err := NewFromSessionWithOptions(
		&SessionData{AuthDataJSON: []byte(`{"browser":{"source_id":"b"},"mobile":{"source_id":"m"},"tachyon_token":"dG9r"}`)},
		zerolog.Nop(),
		ClientOptions{
			TransportOverride: func(exhttp.ClientSettings) http.RoundTripper {
				return &closeTrackingRoundTripper{
					fn: func(req *http.Request) (*http.Response, error) {
						return &http.Response{
							StatusCode: http.StatusUnauthorized,
							Status:     "401 Unauthorized",
							Header:     http.Header{},
							Body:       io.NopCloser(strings.NewReader("")),
							Request:    req,
						}, nil
					},
				}
			},
			OnAuthExpired: func(error) {
				close(started)
				<-release
			},
		},
	)
	if err != nil {
		t.Fatalf("NewFromSessionWithOptions() error = %v", err)
	}

	if err := cli.GM.SetActiveSession(context.Background()); err == nil {
		t.Fatal("expected SetActiveSession() to fail with HTTP 401")
	}
	<-started

	drainWaiting := make(chan struct{})
	var drainOnce sync.Once
	cli.SetOnAuthExpiredDrainHook(func() {
		drainOnce.Do(func() { close(drainWaiting) })
	})

	cleared := make(chan struct{})
	go func() {
		cli.SetOnAuthExpired(nil)
		close(cleared)
	}()

	select {
	case <-drainWaiting:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for SetOnAuthExpired(nil) to reach drain wait")
	}
	select {
	case <-cleared:
		t.Fatal("SetOnAuthExpired(nil) returned while callback was still running")
	default:
	}

	close(release)
	select {
	case <-cleared:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for SetOnAuthExpired(nil) after callback finished")
	}
}

func TestNewFromSessionWithOptionsNilTransportOverrideDoesNotPanic(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	// 1) Real Transport built by newGMClientWithSettings when TransportOverride returns nil.
	notifiedRPC := make(chan error, 1)
	rpcCli, err := NewFromSessionWithOptions(
		&SessionData{AuthDataJSON: []byte(`{"browser":{"source_id":"b"},"mobile":{"source_id":"m"},"tachyon_token":"dG9r"}`)},
		zerolog.Nop(),
		ClientOptions{
			TransportOverride: func(exhttp.ClientSettings) http.RoundTripper {
				return nil
			},
			OnAuthExpired: func(err error) {
				select {
				case notifiedRPC <- err:
				default:
				}
			},
		},
	)
	if err != nil {
		t.Fatalf("NewFromSessionWithOptions(rpc) error = %v", err)
	}
	if _, err := rpcCli.GM.DownloadAvatar(context.Background(), srv.URL+"/$rpc/google.internal.communications.instantmessaging.v1.Messaging/AckMessages"); err == nil {
		t.Fatal("expected HTTP 401 error from test server")
	}
	select {
	case got := <-notifiedRPC:
		if got == nil || !strings.Contains(strings.ToLower(got.Error()), "http 401") {
			t.Fatalf("rpc OnAuthExpired err = %v, want HTTP 401", got)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for nil-override RPC OnAuthExpired notification")
	}

	// 2) SAPISIDHASH-authorized non-/$rpc/ request with a nil base RoundTripper.
	notifiedSAPISID := make(chan error, 1)
	sapisidReq, err := http.NewRequest(http.MethodGet, srv.URL+"/config", nil)
	if err != nil {
		t.Fatalf("NewRequest() error = %v", err)
	}
	sapisidReq.Header.Set("Authorization", "SAPISIDHASH 123_abc")
	sapisidObserver := &authObserver{onAuthExpired: func(err error) {
		select {
		case notifiedSAPISID <- err:
		default:
		}
	}}
	sapisidRT := &authObservingRoundTripper{observer: sapisidObserver}
	sapisidResp, err := sapisidRT.RoundTrip(sapisidReq)
	if err != nil {
		t.Fatalf("SAPISIDHASH RoundTrip() error = %v", err)
	}
	_ = sapisidResp.Body.Close()
	sapisidRT.CloseIdleConnections()

	select {
	case got := <-notifiedSAPISID:
		if got == nil || !strings.Contains(strings.ToLower(got.Error()), "http 401") {
			t.Fatalf("SAPISIDHASH OnAuthExpired err = %v, want HTTP 401", got)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for SAPISIDHASH OnAuthExpired notification")
	}

	// 3) authObservingRoundTripper with a nil base RoundTripper and its own observer.
	notifiedNilBase := make(chan error, 1)
	nilBaseObserver := &authObserver{onAuthExpired: func(err error) {
		select {
		case notifiedNilBase <- err:
		default:
		}
	}}
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/$rpc/google.internal.communications.instantmessaging.v1.Messaging/AckMessages", nil)
	if err != nil {
		t.Fatalf("NewRequest() error = %v", err)
	}
	resp, err := (&authObservingRoundTripper{observer: nilBaseObserver}).RoundTrip(req)
	if err != nil {
		t.Fatalf("authObservingRoundTripper(base=nil).RoundTrip() error = %v", err)
	}
	_ = resp.Body.Close()

	select {
	case got := <-notifiedNilBase:
		if got == nil || !strings.Contains(strings.ToLower(got.Error()), "http 401") {
			t.Fatalf("OnAuthExpired err = %v, want HTTP 401", got)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for nil-base OnAuthExpired notification")
	}

	// 4) Non-RPC avatar 401 on its own nil-override client must never trigger OnAuthExpired.
	var avatarCalls atomic.Int32
	avatarCli, err := NewFromSessionWithOptions(
		&SessionData{AuthDataJSON: []byte(`{"browser":{"source_id":"b"},"mobile":{"source_id":"m"},"tachyon_token":"dG9r"}`)},
		zerolog.Nop(),
		ClientOptions{
			TransportOverride: func(exhttp.ClientSettings) http.RoundTripper {
				return nil
			},
			OnAuthExpired: func(error) {
				avatarCalls.Add(1)
			},
		},
	)
	if err != nil {
		t.Fatalf("NewFromSessionWithOptions(avatar) error = %v", err)
	}
	if _, err := avatarCli.GM.DownloadAvatar(context.Background(), srv.URL+"/avatar.png"); err == nil {
		t.Fatal("expected HTTP 401 error from avatar endpoint")
	}
	avatarCli.SetOnAuthExpired(nil)
	if got := avatarCalls.Load(); got != 0 {
		t.Fatalf("avatar non-RPC 401 triggered OnAuthExpired %d times, want 0", got)
	}
}
