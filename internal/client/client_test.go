package client

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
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
