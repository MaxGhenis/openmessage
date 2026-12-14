package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/mautrix-gmessages/pkg/libgm"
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

type statusRoundTripper int

func (s statusRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return &http.Response{
		Request:    req,
		StatusCode: int(s),
		Status:     http.StatusText(int(s)),
		Header:     http.Header{},
		Body:       http.NoBody,
	}, nil
}

// A 401 on any of libgm's relay RPCs, on either relay host, asks for a probe;
// nothing else does.
func TestObserveRPCsRequestsAProbeOnlyForRelay401(t *testing.T) {
	const prefix = "/$rpc/google.internal.communications.instantmessaging.v1."
	hosts := []string{"instantmessaging-pa.googleapis.com", "instantmessaging-pa.clients6.google.com"}
	rpcs := []string{"Messaging/AckMessages", "Messaging/SendMessage", "Registration/RegisterRefresh", "Pairing/RefreshPhoneRelay"}
	for _, host := range hosts {
		for _, rpc := range rpcs {
			for _, method := range []string{http.MethodPost, http.MethodGet} {
				c := &Client{probeRequests: make(chan struct{}, 1)}
				url := "https://" + host + prefix + rpc
				req, err := http.NewRequest(method, url, nil)
				if err != nil {
					t.Fatal(err)
				}
				if resp, err := c.ObserveRPCs(statusRoundTripper(http.StatusUnauthorized)).RoundTrip(req); err != nil || resp.StatusCode != http.StatusUnauthorized {
					t.Fatalf("%s %s: response %v, error %v", method, url, resp, err)
				}
				if got := len(c.ProbeRequests()); got != 1 {
					t.Fatalf("%s %s: pending probe requests = %d, want 1", method, url, got)
				}
			}
		}
	}

	ignored := []struct {
		status      int
		method, url string
	}{
		{401, http.MethodPost, "https://instantmessaging-pa.googleapis.com" + prefix + "Messaging/ReceiveMessages"},
		{401, http.MethodPost, "https://instantmessaging-pa.clients6.google.com" + prefix + "Messaging/ReceiveMessages"},
		{401, http.MethodGet, "https://lh3.googleusercontent.com/avatar"},
		{401, http.MethodGet, "https://attacker.example" + prefix + "Messaging/AckMessages"},
		{401, http.MethodPost, "https://instantmessaging-pa.googleapis.com.attacker.example" + prefix + "Messaging/AckMessages"},
		{401, http.MethodPost, "http://instantmessaging-pa.googleapis.com" + prefix + "Messaging/AckMessages"},
		{401, http.MethodPost, "https://instantmessaging-pa.googleapis.com/upload"},
		{403, http.MethodPost, "https://instantmessaging-pa.googleapis.com" + prefix + "Messaging/AckMessages"},
		{500, http.MethodPost, "https://instantmessaging-pa.googleapis.com" + prefix + "Messaging/SendMessage"},
	}
	for _, tc := range ignored {
		c := &Client{probeRequests: make(chan struct{}, 1)}
		req, err := http.NewRequest(tc.method, tc.url, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := c.ObserveRPCs(statusRoundTripper(tc.status)).RoundTrip(req)
		if err != nil || resp.StatusCode != tc.status {
			t.Fatalf("%s: response %v, error %v", tc.url, resp, err)
		}
		if len(c.ProbeRequests()) != 0 {
			t.Fatalf("%d %s %s requested a probe", tc.status, tc.method, tc.url)
		}
	}
}

// Requests coalesce into one until the supervisor takes it.
func TestObserveRPCsCoalescesProbeRequests(t *testing.T) {
	c := &Client{probeRequests: make(chan struct{}, 1)}
	rt := c.ObserveRPCs(statusRoundTripper(http.StatusUnauthorized))
	send := func() {
		req, _ := http.NewRequest(http.MethodPost, "https://instantmessaging-pa.googleapis.com/$rpc/google.internal.communications.instantmessaging.v1.Messaging/AckMessages", nil)
		rt.RoundTrip(req)
	}
	send()
	send()
	send()
	if got := len(c.ProbeRequests()); got != 1 {
		t.Fatalf("pending probe requests after a burst = %d, want 1", got)
	}
	<-c.ProbeRequests()
	send()
	if got := len(c.ProbeRequests()); got != 1 {
		t.Fatalf("a 401 after the supervisor took the request queued %d, want 1", got)
	}
}

// With no override configured (production), the default transport is the one
// observed.
func TestObservedSettingsWrapsTheDefaultTransport(t *testing.T) {
	if httpSettings.TransportOverride != nil {
		t.Fatal("precondition: production settings have no transport override")
	}
	c := &Client{probeRequests: make(chan struct{}, 1)}
	settings := c.observedSettings(httpSettings)
	observer, ok := settings.TransportOverride(httpSettings).(rpcObserver)
	if !ok || observer.client != c || observer.base == nil {
		t.Fatalf("default transport = %#v, want this client's observer around a real transport", observer)
	}
	if _, nested := observer.base.(rpcObserver); nested {
		t.Fatal("the observer wraps another observer")
	}
}

// NewFromSession observes the production default transport, which has no
// override, through a one-slot request channel that coalesces bursts.
func TestNewFromSessionObservesTheDefaultTransport(t *testing.T) {
	if httpSettings.TransportOverride != nil {
		t.Fatal("precondition: production settings have no transport override")
	}
	saved := newGMClient
	t.Cleanup(func() { newGMClient = saved })
	var built exhttp.ClientSettings
	newGMClient = func(authData *libgm.AuthData, pushKeys *libgm.PushKeys, logger zerolog.Logger, settings exhttp.ClientSettings) *libgm.Client {
		built = settings
		return saved(authData, pushKeys, logger, settings)
	}
	cli, err := NewFromSession(&SessionData{
		AuthDataJSON: []byte(`{"browser":{"source_id":"b"},"mobile":{"source_id":"m"},"tachyon_token":"dG9r"}`),
	}, zerolog.Nop())
	if err != nil {
		t.Fatalf("NewFromSession() error = %v", err)
	}
	if built.TransportOverride == nil {
		t.Fatal("NewFromSession left the default transport unobserved")
	}
	if observer, ok := built.TransportOverride(httpSettings).(rpcObserver); !ok || observer.client != cli {
		t.Fatalf("default transport = %#v, want this client's observer", observer)
	}
	if got := cap(cli.probeRequests); got != 1 {
		t.Fatalf("probe request capacity = %d, want 1", got)
	}
}

// A restored session's real libgm client sends its RPCs through the observer,
// and libgm's error still names that client; a pairing client has nothing to
// observe.
func TestNewFromSessionObservesLibgmRelay401(t *testing.T) {
	saved := httpSettings
	t.Cleanup(func() { httpSettings = saved })
	httpSettings.TransportOverride = func(exhttp.ClientSettings) http.RoundTripper {
		return statusRoundTripper(http.StatusUnauthorized)
	}
	cli, err := NewFromSession(&SessionData{
		AuthDataJSON: []byte(`{"browser":{"source_id":"b"},"mobile":{"source_id":"m"},"tachyon_token":"dG9r"}`),
	}, zerolog.Nop())
	if err != nil {
		t.Fatalf("NewFromSession() error = %v", err)
	}
	err = cli.GM.SetActiveSession(context.Background())
	if err == nil {
		t.Fatal("SetActiveSession() succeeded against HTTP 401")
	}
	if got := len(cli.ProbeRequests()); got != 1 {
		t.Fatalf("pending probe requests after libgm's 401 = %d, want 1", got)
	}
	if got := ResponseClient(fmt.Errorf("send: %w", err)); got != cli {
		t.Fatalf("ResponseClient(libgm's 401 %v) = %p, want the client that sent it %p", err, got, cli)
	}
	if ResponseClient(errors.New("HTTP 401: no response attached")) != nil || ResponseClient(nil) != nil {
		t.Fatal("ResponseClient named a client for an error without a response")
	}

	if pairing := NewForPairing(zerolog.Nop()); pairing.ProbeRequests() != nil {
		t.Fatal("a pairing client has a probe request channel")
	}
}
