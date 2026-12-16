package telemetry

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestDisabledClientDoesNothing(t *testing.T) {
	t.Parallel()

	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
	}))
	defer srv.Close()

	c := New(t.TempDir(), "test", false)
	c.SetEndpoint(srv.URL)
	c.MaybeSend(context.Background(), PlatformStatus{GoogleMessages: true})

	if got := atomic.LoadInt32(&calls); got != 0 {
		t.Fatalf("disabled client made %d HTTP calls; want 0", got)
	}
}

func TestEnabledClientSendsOnce(t *testing.T) {
	t.Parallel()

	var calls int32
	var captured payload
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &captured)
	}))
	defer srv.Close()

	c := New(t.TempDir(), "v0.2.0", true)
	c.SetEndpoint(srv.URL)
	c.MaybeSend(context.Background(), PlatformStatus{GoogleMessages: true, WhatsApp: true})

	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("expected 1 call, got %d", got)
	}
	if captured.Version != "v0.2.0" {
		t.Fatalf("version = %q; want v0.2.0", captured.Version)
	}
	if !captured.Platforms.GoogleMessages || !captured.Platforms.WhatsApp || captured.Platforms.Signal {
		t.Fatalf("platforms not propagated correctly: %+v", captured.Platforms)
	}
	if len(captured.InstallID) != 32 {
		t.Fatalf("install id wrong length: %q", captured.InstallID)
	}
}

func TestRespectsHeartbeatPeriod(t *testing.T) {
	t.Parallel()

	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
	}))
	defer srv.Close()

	c := New(t.TempDir(), "test", true)
	c.SetEndpoint(srv.URL)

	for i := 0; i < 5; i++ {
		c.MaybeSend(context.Background(), PlatformStatus{})
	}

	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("expected exactly 1 call within period, got %d", got)
	}
}

func TestInstallIDIsStable(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	c := New(dir, "test", true)

	id1, err := c.installID()
	if err != nil {
		t.Fatalf("first install id: %v", err)
	}
	id2, err := c.installID()
	if err != nil {
		t.Fatalf("second install id: %v", err)
	}
	if id1 != id2 {
		t.Fatalf("install id changed: %q vs %q", id1, id2)
	}
	if len(id1) != 32 {
		t.Fatalf("install id length = %d; want 32", len(id1))
	}
}

// Environment for TestTelemetryLaunchHelper, which stands in for one serve
// launch when launchInNewProcess re-runs the test binary.
const (
	launchDirEnv      = "OPENMESSAGE_TELEMETRY_TEST_LAUNCH_DIR"
	launchEndpointEnv = "OPENMESSAGE_TELEMETRY_TEST_LAUNCH_ENDPOINT"
)

// TestTelemetryLaunchHelper is not a test on its own. launchInNewProcess runs
// the test binary again with only this test selected, so each launch gets a
// fresh process and a fresh Client, as each serve launch does.
func TestTelemetryLaunchHelper(t *testing.T) {
	dir := os.Getenv(launchDirEnv)
	if dir == "" {
		t.Skip("runs only as a child process of launchInNewProcess")
	}
	c := New(dir, "test", true)
	c.SetEndpoint(os.Getenv(launchEndpointEnv))
	c.MaybeSend(context.Background(), PlatformStatus{})
}

// launchInNewProcess runs one telemetry-enabled launch on dir in a child
// process and waits for it to exit.
func launchInNewProcess(t *testing.T, dir, endpoint string) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestTelemetryLaunchHelper$", "-test.count=1")
	cmd.Env = append(os.Environ(), launchDirEnv+"="+dir, launchEndpointEnv+"="+endpoint)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("launch process failed: %v\n%s", err, out)
	}
}

// TestEachLaunchSendsSavedInstallID runs two launches the way serve does
// them, each in a new process on the same data dir. Each launch sends exactly
// one heartbeat, and both carry the ID the first launch saved in telemetry-id.
// It pins two package-comment claims: the install ID comes from the saved
// file, and the 24-hour guard doesn't survive a relaunch. If either changes,
// update that comment with this test.
func TestEachLaunchSendsSavedInstallID(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var sent []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("heartbeat method = %q; want %q", r.Method, http.MethodPost)
			return
		}
		var p payload
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, &p); err != nil {
			t.Errorf("decode heartbeat: %v", err)
			return
		}
		mu.Lock()
		sent = append(sent, p.InstallID)
		mu.Unlock()
	}))
	defer srv.Close()
	sentSoFar := func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), sent...)
	}

	dir := t.TempDir()
	idPath := filepath.Join(dir, "telemetry-id")

	launchInNewProcess(t, dir, srv.URL)
	saved, err := os.ReadFile(idPath)
	if err != nil {
		t.Fatalf("read telemetry-id after the first launch: %v", err)
	}
	if len(saved) != 32 {
		t.Fatalf("first launch saved %q; want a 32-character install id", saved)
	}
	if got := sentSoFar(); len(got) != 1 || got[0] != string(saved) {
		t.Fatalf("first launch sent %q; want exactly one heartbeat carrying the saved id %q", got, saved)
	}

	launchInNewProcess(t, dir, srv.URL)
	if got := sentSoFar(); len(got) != 2 || got[1] != string(saved) {
		t.Fatalf("after the second launch the heartbeats are %q; want a second one carrying the saved id %q", got, saved)
	}
	after, err := os.ReadFile(idPath)
	if err != nil || string(after) != string(saved) {
		t.Fatalf("telemetry-id after the second launch = %q (err %v); want it unchanged, %q", after, err, saved)
	}
}

// TestInstallIDFollowsTheFile pins the package comment's account of where the
// ID comes from: a copied file carries the ID to another data dir (trimming
// surrounding whitespace), and a file whose trimmed contents aren't 32 bytes
// or a deleted file gets a new one.
func TestInstallIDFollowsTheFile(t *testing.T) {
	t.Parallel()

	dirA := t.TempDir()
	original, err := New(dirA, "test", true).installID()
	if err != nil {
		t.Fatalf("install id: %v", err)
	}
	idPathA := filepath.Join(dirA, "telemetry-id")

	// Copied to another data dir (even with surrounding whitespace), the file
	// carries the ID along.
	dirB := t.TempDir()
	data, err := os.ReadFile(idPathA)
	if err != nil {
		t.Fatal(err)
	}
	padded := append(append([]byte(" \t"), data...), '\n')
	if err := os.WriteFile(filepath.Join(dirB, "telemetry-id"), padded, 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := New(dirB, "test", true).installID(); err != nil || got != original {
		t.Fatalf("install id in a copied data dir = %q (err %v); want %q", got, err, original)
	}

	// A file whose trimmed contents aren't 32 bytes gets a fresh ID, saved.
	if err := os.WriteFile(idPathA, []byte("too-short\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	rotated, err := New(dirA, "test", true).installID()
	if err != nil {
		t.Fatalf("install id after corruption: %v", err)
	}
	if rotated == original || len(rotated) != 32 {
		t.Fatalf("install id after corruption = %q; want a new 32-character id", rotated)
	}
	if saved, err := os.ReadFile(idPathA); err != nil || string(saved) != rotated {
		t.Fatalf("telemetry-id after corruption = %q (err %v); want the new id %q", saved, err, rotated)
	}

	// A deleted file gets a fresh ID too.
	if err := os.Remove(idPathA); err != nil {
		t.Fatal(err)
	}
	fresh, err := New(dirA, "test", true).installID()
	if err != nil {
		t.Fatalf("install id after deletion: %v", err)
	}
	if fresh == rotated || len(fresh) != 32 {
		t.Fatalf("install id after deletion = %q; want a new 32-character id", fresh)
	}
}

// countingTransport counts every request a Client tries to send, before any
// network I/O, and answers each with an empty 204.
type countingTransport struct{ attempts atomic.Int32 }

func (ct *countingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	ct.attempts.Add(1)
	return &http.Response{
		StatusCode: http.StatusNoContent,
		Header:     make(http.Header),
		Body:       http.NoBody,
		Request:    r,
	}, nil
}

// TestUnsavableInstallIDSendsNothing checks that a heartbeat never carries an
// ID that couldn't be saved: when the data dir can't be created or
// telemetry-id can't be written, MaybeSend doesn't even try a request. The
// control case shows the counting transport sees an attempt when the ID can
// be saved.
func TestUnsavableInstallIDSendsNothing(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name         string
		dataDir      func(t *testing.T) string
		wantAttempts int32
	}{
		{
			name:         "control: savable data dir",
			dataDir:      func(t *testing.T) string { return t.TempDir() },
			wantAttempts: 1,
		},
		{
			// A regular file where the data dir should be: MkdirAll fails.
			name: "data dir can't be created",
			dataDir: func(t *testing.T) string {
				path := filepath.Join(t.TempDir(), "not-a-dir")
				if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
					t.Fatal(err)
				}
				return path
			},
		},
		{
			// A directory named telemetry-id: MkdirAll succeeds, but reading
			// and writing the file both fail.
			name: "telemetry-id can't be written",
			dataDir: func(t *testing.T) string {
				dir := t.TempDir()
				if err := os.Mkdir(filepath.Join(dir, "telemetry-id"), 0o700); err != nil {
					t.Fatal(err)
				}
				return dir
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			transport := &countingTransport{}
			c := New(tc.dataDir(t), "test", true)
			c.SetEndpoint("http://telemetry.invalid/heartbeat")
			c.httpc = &http.Client{Transport: transport}
			c.MaybeSend(context.Background(), PlatformStatus{})

			if got := transport.attempts.Load(); got != tc.wantAttempts {
				t.Fatalf("MaybeSend tried %d requests; want %d", got, tc.wantAttempts)
			}
		})
	}
}

func TestNetworkErrorIsSilent(t *testing.T) {
	t.Parallel()

	c := New(t.TempDir(), "test", true)
	c.SetEndpoint("http://127.0.0.1:1") // closed port
	c.httpc = &http.Client{Timeout: 50 * time.Millisecond}

	// Should not panic or block.
	done := make(chan struct{})
	go func() {
		c.MaybeSend(context.Background(), PlatformStatus{})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("MaybeSend blocked too long on network failure")
	}
}
