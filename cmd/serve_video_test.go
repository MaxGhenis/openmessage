//go:build unix

package cmd

import (
	"bufio"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/web"
)

func TestHTTPShutdownWaitsForVideoEncoder(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM} {
		t.Run(sig.String(), func(t *testing.T) { testHTTPShutdownWaitsForVideoEncoder(t, sig) })
	}
}

func testHTTPShutdownWaitsForVideoEncoder(t *testing.T, sig syscall.Signal) {
	bin, tmp := t.TempDir(), t.TempDir()
	t.Setenv("PATH", bin)
	t.Setenv("TMPDIR", tmp)
	const encoder = `#!/bin/sh
set -eu
while [ "$#" -gt 5 ]; do shift; done
[ "$1 $2 $3 $4" = "-fs 419430400 -f mp4" ] && [ -f "$5" ] || exit 1
printf '%d' $$ > "$PATH/pid"
exec /bin/sleep 10
`
	if err := os.WriteFile(filepath.Join(bin, "ffmpeg"), []byte(encoder), 0700); err != nil {
		t.Fatal(err)
	}
	store, err := db.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.UpsertConversation(&db.Conversation{ConversationID: "thread", Name: "Video", LastMessageTS: 1}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertMessage(&db.Message{
		MessageID: "clip", ConversationID: "thread", TimestampMS: 1, MediaID: "wa:clip", MimeType: "video/mp4",
	}); err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: web.APIHandlerWithOptions(store, nil, zerolog.Nop(), nil, web.APIOptions{
		DownloadWhatsAppMedia: func(*db.Message) ([]byte, string, error) {
			return []byte("original"), "video/mp4", nil
		},
	})}
	shutdown, stop := bindHTTPShutdown(srv)
	if srv.BaseContext == nil || srv.BaseContext(nil).Done() != shutdown {
		stop()
		t.Fatal("serve must wait on the HTTP base context")
	}
	// No socket: closing a connection cannot mask a missing base cancellation.
	ctx := srv.BaseContext(nil)
	req := httptest.NewRequestWithContext(ctx, "GET", "http://127.0.0.1/api/media/clip?compat=h264", nil)
	w := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		srv.Handler.ServeHTTP(w, req)
		close(done)
	}()
	var pid int
	timeout := time.After(5 * time.Second)
	for pid == 0 {
		select {
		case <-done:
			stop()
			t.Fatalf("request ended before encoder started: %d %s", w.Code, w.Body)
		case <-timeout:
			stop()
			t.Fatal("encoder never started")
		case <-time.After(10 * time.Millisecond):
			raw, _ := os.ReadFile(filepath.Join(bin, "pid"))
			pid, _ = strconv.Atoi(string(raw))
		}
	}

	if err := syscall.Kill(pid, 0); err != nil {
		stop()
		t.Fatalf("encoder PID %d not running before shutdown: %v", pid, err)
	}
	start := time.Now()
	// If serve stopped listening for sig, this would end the test run.
	if err := syscall.Kill(os.Getpid(), sig); err != nil {
		t.Fatal(err)
	}
	select {
	case <-shutdown:
	case <-time.After(5 * time.Second):
		t.Errorf("%v did not start the shutdown", sig)
	}
	stop()
	// Check before waiting for the handler, or the test itself would do the join.
	if err := syscall.Kill(pid, 0); err != syscall.ESRCH {
		t.Fatalf("encoder PID %d still present at shutdown: %v", pid, err)
	}
	if files, err := os.ReadDir(tmp); err != nil || len(files) != 0 {
		t.Fatalf("conversion cleanup unfinished at shutdown: %v, %v", files, err)
	}
	if ctx.Err() == nil || time.Since(start) >= 5*time.Second {
		t.Fatal("shutdown did not promptly cancel the running conversion")
	}
	<-done
}

func TestHTTPShutdownUnblocksStalledVideoStream(t *testing.T) {
	ddBin, err := exec.LookPath("dd")
	if err != nil {
		t.Fatal(err)
	}
	bin, tmp := t.TempDir(), t.TempDir()
	t.Setenv("PATH", bin)
	t.Setenv("TMPDIR", tmp)
	t.Setenv("DD_BIN", ddBin)
	const encoder = `#!/bin/sh
set -eu
while [ "$#" -gt 5 ]; do shift; done
[ "$1 $2 $3 $4" = "-fs 419430400 -f mp4" ] && [ -f "$5" ] || exit 1
"$DD_BIN" if=/dev/zero of="$5" bs=1048576 count=0 seek=64 2>/dev/null
`
	if err := os.WriteFile(filepath.Join(bin, "ffmpeg"), []byte(encoder), 0700); err != nil {
		t.Fatal(err)
	}
	store, err := db.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.UpsertConversation(&db.Conversation{ConversationID: "thread", Name: "Video", LastMessageTS: 1}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertMessage(&db.Message{
		MessageID: "clip", ConversationID: "thread", TimestampMS: 1, MediaID: "wa:clip", MimeType: "video/mp4",
	}); err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: web.APIHandlerWithOptions(store, nil, zerolog.Nop(), nil, web.APIOptions{
		DownloadWhatsAppMedia: func(*db.Message) ([]byte, string, error) {
			return []byte("original"), "video/mp4", nil
		},
	})}
	shutdown, stop := bindHTTPShutdown(srv)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		stop()
		t.Fatal(err)
	}
	serveErr := make(chan error, 1)
	go func() {
		serveErr <- srv.Serve(ln)
	}()

	conn, err := net.DialTimeout("tcp", ln.Addr().String(), 5*time.Second)
	if err != nil {
		stop()
		t.Fatal(err)
	}
	defer conn.Close()
	req, err := http.NewRequest("GET", "http://"+ln.Addr().String()+"/api/media/clip?compat=h264", nil)
	if err != nil {
		stop()
		t.Fatal(err)
	}
	if err := req.Write(conn); err != nil {
		stop()
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), req)
	if err != nil {
		stop()
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK || resp.Header.Get("X-Media-Converted") != "h264" || resp.ContentLength != 64<<20 {
		stop()
		t.Fatalf("unexpected streaming response: status=%d len=%d headers=%v", resp.StatusCode, resp.ContentLength, resp.Header)
	}
	// Client stops reading so ServeContent blocks on the full TCP socket buffer.
	time.Sleep(50 * time.Millisecond)
	if files, err := os.ReadDir(tmp); err != nil || len(files) == 0 {
		stop()
		t.Fatalf("expected active conversion temp dir while stream is stalled, got %v, %v", files, err)
	}

	start := time.Now()
	stopDone := make(chan struct{})
	go func() {
		stop()
		close(stopDone)
	}()
	select {
	case <-stopDone:
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown stalled while video stream write was blocked")
	}
	if time.Since(start) >= 5*time.Second {
		t.Fatalf("shutdown took %v while video stream write was blocked", time.Since(start))
	}
	select {
	case <-shutdown:
	default:
		t.Fatal("shutdown channel was not closed")
	}
	select {
	case err := <-serveErr:
		if !errors.Is(err, http.ErrServerClosed) {
			t.Fatalf("Serve() = %v, want %v", err, http.ErrServerClosed)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve() did not exit on shutdown")
	}
	if files, err := os.ReadDir(tmp); err != nil || len(files) != 0 {
		t.Fatalf("expected temp directory removed at shutdown, got %v, %v", files, err)
	}
}
