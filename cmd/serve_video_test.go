package cmd

import (
	"net/http"
	"net/http/httptest"
	"os"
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
