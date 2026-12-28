//go:build unix

package web

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/media"
	"github.com/maxghenis/openmessage/internal/storage/blob"
)

const videoPath = "/api/media/clip?compat=h264"
const encodeVideo = `printf '%s:h264' "$source" > "$out"`

// The script requires both allocated files, including a seekable copy of
// the actual source. exec sleep keeps the same PID for cancellation tests.
func fakeVideoEncoder(t *testing.T, script string) string {
	t.Helper()
	bin, dir := t.TempDir(), t.TempDir()
	t.Setenv("PATH", bin)
	t.Setenv("TMPDIR", dir)
	t.Setenv("VIDEO_LIMIT", strconv.FormatInt(maxConvertedVideoBytes, 10))
	if script != "" {
		const setup = `#!/bin/sh
set -eu
printf '%s\n' "$*" >> "$PATH/calls"
while [ "$#" -gt 5 ]; do
  if [ "$1" = -i ]; then input=$2; fi
  shift
done
[ "$1" = -fs ] && [ "$2" = "$VIDEO_LIMIT" ] && [ "$3" = -f ] && [ "$4" = mp4 ] || exit 1
out=$5
dir=${input%/*}
case "$dir" in "$TMPDIR"/openmessage-video-*) ;; *) exit 1 ;; esac
[ "${out%/*}" = "$dir" ] && [ -f "$input" ] && [ -f "$out" ] || exit 1
source=$(/bin/cat "$input")
`
		if err := os.WriteFile(filepath.Join(bin, "ffmpeg"), []byte(setup+script), 0700); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func legacyVideoHandler(t *testing.T, blobs *blob.BlobStore) *v1RecorderHarness {
	t.Helper()
	h := newV1RecorderHarness(t, APIOptions{
		V2: &V2Options{Blobs: blobs},
		DownloadWhatsAppMedia: func(msg *db.Message) ([]byte, string, error) {
			return []byte("original-" + msg.MessageID), msg.MimeType, nil
		},
		DownloadSignalMedia: func(msg *db.Message) ([]byte, string, error) {
			return []byte("signal-" + msg.MessageID), msg.MimeType, nil
		},
	})
	if err := h.store.UpsertConversation(&db.Conversation{ConversationID: "thread", Name: "Video", LastMessageTS: 1}); err != nil {
		t.Fatal(err)
	}
	for id, mime := range map[string]string{"clip": "video/quicktime", "clip2": "video/quicktime", "photo": "image/png"} {
		if err := h.store.UpsertMessage(&db.Message{
			MessageID: id, ConversationID: "thread", TimestampMS: 1, MediaID: "wa:" + id, MimeType: mime,
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := h.store.UpsertMessage(&db.Message{
		MessageID: "signalclip", ConversationID: "thread", TimestampMS: 1, MediaID: "signalatt:clip", MimeType: "video/mp4",
	}); err != nil {
		t.Fatal(err)
	}
	return h
}

func assertNoVideoTemps(t *testing.T, dir string) {
	t.Helper()
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 0 {
		t.Fatalf("expected empty video directory, got %v, %v", files, err)
	}
}

// assertNotKept checks a response the browser must not keep or take for a
// whole conversion.
func assertNotKept(t *testing.T, got *httptest.ResponseRecorder, status int) {
	t.Helper()
	sent := got.Result().Header
	if got.Code != status || sent.Get("Cache-Control") != "no-store" || sent.Get("ETag") != "" || sent.Get("X-Media-Converted") != "" {
		t.Fatalf("got %d %q %v, want an uncached %d", got.Code, got.Body, sent, status)
	}
}

type videoDeadlineWriter struct {
	*httptest.ResponseRecorder
	deadline time.Time
}

func (w *videoDeadlineWriter) SetWriteDeadline(d time.Time) error {
	if w.Body.Len() == 0 {
		w.deadline = d
	}
	return nil
}

func TestVideoCompatLocalAndWriteDeadline(t *testing.T) {
	dir := fakeVideoEncoder(t, encodeVideo)
	const src = "quicktime source"
	h := newMediaGoneHandler(t, int64(len(src)), func(context.Context, string, bridge.MediaRef) (bridge.MediaStream, error) {
		return bridge.MediaStream{ReadCloser: io.NopCloser(strings.NewReader(src)), MIME: "video/quicktime"}, nil
	})
	const path = "/api/media/" + mediaGoneMessageID + "?v=1"
	original := serveMediaRequest(h, "GET", path, nil, nil)
	originalTag := original.Header().Get("ETag")
	if original.Code != 200 || original.Body.String() != src || originalTag == "" || original.Header().Get("X-Media-Converted") != "" {
		t.Fatalf("original = %d %q %v", original.Code, original.Body, original.Header())
	}
	tag := strings.TrimSuffix(originalTag, `"`) + `-h264"`
	assertMediaSecurityHeaders(t, original.Header(), "private, no-cache", "video/quicktime", "inline;")
	w := &videoDeadlineWriter{ResponseRecorder: httptest.NewRecorder()}
	start := time.Now()
	h.ServeHTTP(w, httptest.NewRequest("GET", "http://127.0.0.1"+path+"&compat=h264", nil))
	sent := w.Result().Header // Header() also shows changes made too late to send.
	if w.Code != 200 || w.Body.String() != src+":h264" || sent.Get("ETag") != tag || sent.Get(importSHA256Header) != "" || sent.Get("X-Media-Converted") != "h264" {
		t.Fatalf("converted = %d %q %v", w.Code, w.Body, sent)
	}
	if w.deadline.Before(start.Add(2*time.Minute)) || w.deadline.After(time.Now().Add(2*time.Minute)) {
		t.Fatalf("write deadline = %v, expected conversion deadline", w.deadline)
	}
	assertMediaSecurityHeaders(t, sent, "private, no-cache", "video/mp4", "inline;")
	assertNoVideoTemps(t, dir)

	// While another video is converting, a browser that kept the result is told
	// to reuse it. One that didn't gets an error it must not keep.
	videoSlot.Lock()
	kept := serveMediaRequest(h, "GET", path+"&compat=h264", nil, http.Header{"If-None-Match": {tag}})
	busy := serveMediaRequest(h, "GET", path+"&compat=h264", nil, nil)
	videoSlot.Unlock()
	sent = kept.Result().Header
	// The browser copies these onto what it kept, so the type must still be MP4.
	if kept.Code != 304 || kept.Body.Len() != 0 || sent.Get("ETag") != tag || sent.Get("Cache-Control") != "private, no-cache" ||
		sent.Get("X-Media-Converted") != "h264" || sent.Get("Content-Type") != "" {
		t.Fatalf("kept = %d %q %v, want 304", kept.Code, kept.Body, sent)
	}
	assertNotKept(t, busy, 503)

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	req := httptest.NewRequestWithContext(ctx, "GET", "http://127.0.0.1"+path+"&compat=h264", nil)
	req.Header.Set("Range", "bytes=-5")
	part := &videoDeadlineWriter{ResponseRecorder: httptest.NewRecorder()}
	h.ServeHTTP(part, req)
	if deadline, _ := ctx.Deadline(); !part.deadline.Equal(deadline) {
		t.Fatalf("write deadline = %v, want earlier request deadline %v", part.deadline, deadline)
	}
	const size = len(src + ":h264")
	wantRange := fmt.Sprintf("bytes %d-%d/%d", size-5, size-1, size)
	if part.Body.String() != ":h264" || part.Header().Get("Content-Range") != wantRange {
		t.Fatalf("range = %d %q %v, want converted tail at %s", part.Code, part.Body, part.Header(), wantRange)
	}
	assertNotKept(t, part.ResponseRecorder, 206)
	badRangeReq := httptest.NewRequest("GET", "http://127.0.0.1"+path+"&compat=h264", nil)
	badRangeReq.Header.Set("Range", "bytes=9999-")
	badRange := serveMediaRequest(h, "GET", path+"&compat=h264", nil, badRangeReq.Header)
	if badRange.Code != 416 || badRange.Header().Get("X-Media-Converted") != "" {
		t.Fatalf("unsatisfiable range = %d %v, want 416 without X-Media-Converted", badRange.Code, badRange.Header())
	}
	// The original was replaced, so the browser asks with the old result's ETag.
	replaced := serveMediaRequest(h, "GET", path+"&compat=h264", nil, http.Header{"If-None-Match": {`"old-h264"`}})
	if replaced.Code != 200 || replaced.Body.String() != src+":h264" || replaced.Result().Header.Get("ETag") != tag {
		t.Fatalf("replaced = %d %q %v, want a new conversion", replaced.Code, replaced.Body, replaced.Result().Header)
	}
	assertNoVideoTemps(t, dir)
	calls, err := os.ReadFile(filepath.Join(os.Getenv("PATH"), "calls"))
	if err != nil || strings.Count(string(calls), "\n") != 4 {
		t.Fatalf("expected a conversion for each 200, 206 and 416, calls = %q, %v", calls, err)
	}
	const args = "-nostdin -y -v error -protocol_whitelist file" +
		" -format_whitelist mov,mp4,m4a,3gp,3g2,mj2,matroska,webm,avi,asf,mpeg,mpegts,flv,ogg,hevc,h264,aac,mp3,wav" +
		" -i INPUT -map 0:V:0 -map 0:a:0?" +
		" -vf scale=w='min(1920,iw)':h='min(1920,ih)':force_original_aspect_ratio=decrease:force_divisible_by=2" +
		" -c:v libx264 -preset veryfast -pix_fmt yuv420p -c:a aac -movflags +faststart -fs 419430400 -f mp4 OUTPUT\n"
	got := regexp.MustCompile(`\S*/input-\d+`).ReplaceAllString(string(calls), "INPUT")
	got = regexp.MustCompile(`\S*/output-\d+`).ReplaceAllString(got, "OUTPUT")
	if got != strings.Repeat(args, 4) {
		t.Errorf("ffmpeg ran with\n%swant four times\n%s", got, args)
	}
}

func TestVideoCompatLegacyAndOriginals(t *testing.T) {
	dir := fakeVideoEncoder(t, encodeVideo)
	h := legacyVideoHandler(t, nil).handler
	for _, tc := range []struct{ path, body, mime, disposition, converted string }{
		{"/api/media/clip", "original-clip", "video/quicktime", "inline;", ""},
		{videoPath + "&download=1", "original-clip", "video/quicktime", "attachment;", ""},
		{"/api/media/photo?compat=h264", "original-photo", "image/png", "inline;", ""},
		{videoPath, "original-clip:h264", "video/mp4", "inline;", "h264"},
		{"/api/media/signalclip?compat=h264", "signal-signalclip:h264", "video/mp4", "inline;", "h264"},
	} {
		got := serveMediaRequest(h, "GET", tc.path, nil, nil)
		if got.Code != 200 || got.Body.String() != tc.body {
			t.Fatalf("%s = %d %q", tc.path, got.Code, got.Body)
		}
		if converted := got.Header().Get("X-Media-Converted"); converted != tc.converted {
			t.Fatalf("%s X-Media-Converted = %q, want %q", tc.path, converted, tc.converted)
		}
		// These files have no ETag, and a correction can change the one a message
		// has, so the browser must not keep their conversions.
		cache := "private, max-age=86400"
		if tc.converted != "" {
			cache = "no-store"
		}
		assertMediaSecurityHeaders(t, got.Result().Header, cache, tc.mime, tc.disposition)
	}
	assertNoVideoTemps(t, dir)
}

func TestVideoCompatProjectedAndSizeLimit(t *testing.T) {
	dir := fakeVideoEncoder(t, encodeVideo)
	blobs, err := blob.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ref, err := blobs.Put(t.Context(), strings.NewReader("projected"), "video/mp4", 100)
	if err != nil {
		t.Fatal(err)
	}
	h := legacyVideoHandler(t, blobs)
	if err := h.store.UpsertMessage(&db.Message{
		MessageID: "sent", ConversationID: "thread", TimestampMS: 2, MediaID: "v2blob:" + ref.Hash, MimeType: "video/mp4",
	}); err != nil {
		t.Fatal(err)
	}
	const path = "/api/media/sent?compat=h264"
	got := serveMediaRequest(h.handler, "GET", path, nil, nil)
	sent := got.Result().Header
	if got.Code != 200 || got.Body.String() != "projected:h264" || sent.Get("ETag") != `"`+ref.Hash+`-h264"` ||
		sent.Get("Cache-Control") != "private, no-cache" || sent.Get("X-Media-Converted") != "h264" {
		t.Fatalf("projected = %d %q %v", got.Code, got.Body, sent)
	}
	assertNoVideoTemps(t, dir)

	// A sparse file exercises the actual limit without allocating 200 MiB.
	reader, err := blobs.Open(ref)
	if err != nil {
		t.Fatal(err)
	}
	name := reader.(*os.File).Name()
	reader.Close()
	if err := os.Truncate(name, (200<<20)+1); err != nil {
		t.Fatal(err)
	}
	assertNotKept(t, serveMediaRequest(h.handler, "GET", path, nil, nil), 413)
	assertNoVideoTemps(t, dir)
}

func TestVideoCompatOutputLimit(t *testing.T) {
	original := maxConvertedVideoBytes
	if original != 400<<20 {
		t.Fatalf("output limit = %d, want 400 MiB", original)
	}
	t.Cleanup(func() { maxConvertedVideoBytes = original })
	maxConvertedVideoBytes = 5
	fakeVideoEncoder(t, `printf 1234 > "$out"`)
	if got := serveMediaRequest(legacyVideoHandler(t, nil).handler, "GET", videoPath, nil, nil); got.Code != 200 || got.Body.String() != "1234" {
		t.Fatalf("conversion under the limit = %d %q, want 200", got.Code, got.Body)
	}
	for _, script := range []string{`printf 12345 > "$out"`, `printf 123456 > "$out"`} {
		dir := fakeVideoEncoder(t, script)
		got := serveMediaRequest(legacyVideoHandler(t, nil).handler, "GET", videoPath, nil, nil)
		if got.Code != 413 || errorBody(t, got) != "converted video too large" {
			t.Fatalf("oversized conversion = %d %q, want 413", got.Code, got.Body)
		}
		assertNoVideoTemps(t, dir)
	}
}

func TestVideoCompatFailures(t *testing.T) {
	for _, tc := range []struct {
		script string
		status int
	}{
		{"", 501},
		{`printf partial > "$out"; echo '0:V:0 matches no streams' >&2; exit 1`, 500},
	} {
		dir := fakeVideoEncoder(t, tc.script)
		got := serveMediaRequest(legacyVideoHandler(t, nil).handler, "GET", videoPath, nil, nil)
		if got.Code != tc.status || strings.Contains(got.Body.String(), "partial") ||
			got.Header().Get("X-Media-Converted") != "" || got.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("expected %d, got %d %q %v", tc.status, got.Code, got.Body, got.Header())
		}
		assertNoVideoTemps(t, dir)
	}
}

func TestVideoCompatTimeoutBudget(t *testing.T) {
	for size, want := range map[int64]time.Duration{
		1:              2 * time.Minute,
		(26 << 20) - 1: 125 * time.Second,
		200 << 20:      15 * time.Minute,
	} {
		if got := videoTimeout(size); got != want {
			t.Errorf("budget for %d bytes = %v, want %v", size, got, want)
		}
	}
}

func TestVideoCompatLifetime(t *testing.T) {
	for _, mode := range []string{"cancel", "deadline"} {
		t.Run(mode, func(t *testing.T) {
			dir := fakeVideoEncoder(t, `echo $$ > "$PATH/pid"; exec /bin/sleep 30`)
			h := legacyVideoHandler(t, nil).handler
			other := legacyVideoHandler(t, nil).handler
			if mode == "deadline" {
				original := videoTimeout
				t.Cleanup(func() { videoTimeout = original })
				videoTimeout = func(size int64) time.Duration {
					if size != int64(len("original-clip")) {
						t.Errorf("timeout for %d bytes, want the original's size", size)
					}
					return time.Second
				}
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			req := httptest.NewRequestWithContext(ctx, "GET", "http://127.0.0.1"+videoPath, nil)
			w := httptest.NewRecorder()
			done := make(chan struct{})
			go func() {
				h.ServeHTTP(w, req)
				close(done)
			}()
			var pid int
			timeout := time.After(5 * time.Second)
			for pid == 0 {
				select {
				case <-done:
					t.Fatalf("request ended before encoder started: %d %s", w.Code, w.Body)
				case <-timeout:
					t.Fatal("encoder never started")
				case <-time.After(10 * time.Millisecond):
					raw, _ := os.ReadFile(filepath.Join(os.Getenv("PATH"), "pid"))
					pid, _ = strconv.Atoi(strings.TrimSpace(string(raw)))
				}
			}
			if mode == "cancel" {
				// A separate handler must share the process-wide limit, for any video.
				for _, path := range []string{videoPath, "/api/media/clip2?compat=h264"} {
					result := make(chan int, 1)
					go func() { result <- serveMediaRequest(other, "GET", path, nil, nil).Code }()
					select {
					case status := <-result:
						if status != 503 {
							t.Fatalf("second status for %s = %d, want 503", path, status)
						}
					case <-time.After(time.Second):
						t.Fatal("second request queued")
					}
				}
				for _, path := range []string{"/api/media/clip", "/api/media/photo?compat=h264"} {
					if got := serveMediaRequest(other, "GET", path, nil, nil); got.Code != 200 {
						t.Fatalf("active conversion blocked %s: %d", path, got.Code)
					}
				}
				cancel()
			}
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("encoder did not stop")
			}
			if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
				t.Fatalf("encoder PID %d still present: %v", pid, err)
			}
			if w.Code != 500 {
				t.Fatalf("stopped conversion = %d, want 500", w.Code)
			}
			assertNoVideoTemps(t, dir)
		})
	}
}

func TestVideoCompatLeavesOtherRequestsAlone(t *testing.T) {
	dir := fakeVideoEncoder(t, encodeVideo)
	h := legacyVideoHandler(t, nil)
	for id, mime := range map[string]string{
		"malformed": "not-a-mime",
		"badparam":  "video/mp4 not-a-param",
	} {
		if err := h.store.UpsertMessage(&db.Message{
			MessageID: id, ConversationID: "thread", TimestampMS: 3, MediaID: "wa:" + id, MimeType: mime,
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		method        string
		path          string
		wantMIME      string
		wantConverted string
	}{
		{"HEAD", "/api/media/clip", "video/quicktime", ""},
		{"GET", "/api/media/clip", "video/quicktime", ""},
		{"HEAD", "/api/media/clip?download=1", "video/quicktime", ""},
		{"HEAD", "/api/media/clip?compat=h264", "video/quicktime", ""},
		{"GET", "/api/media/clip?compat=unknown", "video/quicktime", ""},
		{"HEAD", "/api/media/photo", "image/png", ""},
		{"HEAD", "/api/media/malformed", "application/octet-stream", ""},
		{"GET", "/api/media/malformed?compat=h264", "application/octet-stream", ""},
		{"HEAD", "/api/media/badparam", "application/octet-stream", ""},
		{"GET", "/api/media/badparam?compat=h264", "application/octet-stream", ""},
	} {
		got := serveMediaRequest(h.handler, tc.method, tc.path, nil, nil)
		if got.Code != 200 {
			t.Fatalf("%s %s = %d, want 200", tc.method, tc.path, got.Code)
		}
		if mime := got.Header().Get("Content-Type"); mime != tc.wantMIME {
			t.Fatalf("%s %s Content-Type = %q, want %q", tc.method, tc.path, mime, tc.wantMIME)
		}
		if converted := got.Header().Get("X-Media-Converted"); converted != tc.wantConverted {
			t.Fatalf("%s %s X-Media-Converted = %q, want %q", tc.method, tc.path, converted, tc.wantConverted)
		}
	}
	if _, err := os.Stat(filepath.Join(os.Getenv("PATH"), "calls")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected ffmpeg not to be called, stat err = %v", err)
	}

	v2Clip := newMediaGoneHandler(t, int64(len("v2-video")), func(context.Context, string, bridge.MediaRef) (bridge.MediaStream, error) {
		return bridge.MediaStream{ReadCloser: io.NopCloser(strings.NewReader("v2-video")), MIME: "video/quicktime"}, nil
	})
	v2BadParam := newMediaGoneHandler(t, int64(len("v2-badparam")), func(context.Context, string, bridge.MediaRef) (bridge.MediaStream, error) {
		return bridge.MediaStream{ReadCloser: io.NopCloser(strings.NewReader("v2-badparam")), MIME: "video/mp4 not-a-param"}, nil
	})
	const v2Path = "/api/media/" + mediaGoneMessageID + "?v=1"
	for _, tc := range []struct {
		handler       http.Handler
		method        string
		path          string
		wantMIME      string
		wantConverted string
	}{
		{v2Clip, "HEAD", v2Path, "video/quicktime", ""},
		{v2Clip, "GET", v2Path, "video/quicktime", ""},
		{v2Clip, "HEAD", v2Path + "&download=1", "video/quicktime", ""},
		{v2BadParam, "HEAD", v2Path, "application/octet-stream", ""},
		{v2BadParam, "GET", v2Path + "&compat=h264", "application/octet-stream", ""},
	} {
		got := serveMediaRequest(tc.handler, tc.method, tc.path, nil, nil)
		if got.Code != 200 {
			t.Fatalf("v2 %s %s = %d, want 200", tc.method, tc.path, got.Code)
		}
		if mime := got.Header().Get("Content-Type"); mime != tc.wantMIME {
			t.Fatalf("v2 %s %s Content-Type = %q, want %q", tc.method, tc.path, mime, tc.wantMIME)
		}
		if converted := got.Header().Get("X-Media-Converted"); converted != tc.wantConverted {
			t.Fatalf("v2 %s %s X-Media-Converted = %q, want %q", tc.method, tc.path, converted, tc.wantConverted)
		}
	}
	if _, err := os.Stat(filepath.Join(os.Getenv("PATH"), "calls")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected v2 probe checks not to call ffmpeg, stat err = %v", err)
	}
	assertNoVideoTemps(t, dir)
}

type blockingReadSeeker struct {
	size    int64
	reads   int
	started chan struct{}
	unblock chan struct{}
}

func (b *blockingReadSeeker) Seek(offset int64, whence int) (int64, error) {
	switch whence {
	case io.SeekEnd:
		return b.size, nil
	case io.SeekStart:
		return offset, nil
	default:
		return 0, nil
	}
}

func (b *blockingReadSeeker) Read(p []byte) (int, error) {
	b.reads++
	if b.reads == 1 {
		close(b.started)
		<-b.unblock
	}
	if len(p) == 0 {
		return 0, nil
	}
	p[0] = 'x'
	return 1, nil
}

func TestVideoCompatStagingCancellation(t *testing.T) {
	for _, mode := range []string{"cancel", "deadline"} {
		t.Run(mode, func(t *testing.T) {
			dir := fakeVideoEncoder(t, encodeVideo)
			if mode == "deadline" {
				original := videoTimeout
				t.Cleanup(func() { videoTimeout = original })
				videoTimeout = func(int64) time.Duration { return 50 * time.Millisecond }
			}
			rs := &blockingReadSeeker{
				size:    64,
				started: make(chan struct{}),
				unblock: make(chan struct{}),
			}
			t.Cleanup(func() {
				select {
				case <-rs.unblock:
				default:
					close(rs.unblock)
				}
			})
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			req := httptest.NewRequestWithContext(ctx, "GET", "http://127.0.0.1/api/media/clip?compat=h264", nil)
			req.Pattern = "/api/media/"
			w := httptest.NewRecorder()
			done := make(chan struct{})
			go func() {
				writeDescriptorMediaResponse(w, req, rs, media.Descriptor{
					MIME:        "video/quicktime",
					Disposition: media.DispositionInline,
					Filename:    "clip.mov",
					Size:        rs.size,
				})
				close(done)
			}()
			select {
			case <-rs.started:
			case <-time.After(5 * time.Second):
				t.Fatal("staging copy never started")
			}
			joined := make(chan struct{})
			go func() {
				WaitForVideoConversion()
				close(joined)
			}()
			select {
			case <-joined:
				t.Fatal("WaitForVideoConversion returned while staging was still blocked")
			case <-time.After(30 * time.Millisecond):
			}
			if mode == "cancel" {
				cancel()
			} else {
				// Let videoTimeout expire while the request's own context stays live.
				time.Sleep(100 * time.Millisecond)
			}
			close(rs.unblock)
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("staging copy did not stop on context cancellation")
			}
			if rs.reads != 1 {
				t.Fatalf("staging read %d chunks after %s, want 1", rs.reads, mode)
			}
			if mode == "deadline" && req.Context().Err() != nil {
				t.Fatalf("live request context unexpectedly cancelled: %v", req.Context().Err())
			}
			select {
			case <-joined:
			case <-time.After(5 * time.Second):
				t.Fatal("WaitForVideoConversion did not return after staging cancelled")
			}
			if w.Code != 500 {
				t.Fatalf("cancelled staging status = %d, want 500", w.Code)
			}
			if _, err := os.Stat(filepath.Join(os.Getenv("PATH"), "calls")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("expected ffmpeg not to run during cancelled staging, err = %v", err)
			}
			assertNoVideoTemps(t, dir)
		})
	}
}
