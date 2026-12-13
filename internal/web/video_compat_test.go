package web

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/media"
	"github.com/maxghenis/openmessage/internal/messaging"
	"github.com/maxghenis/openmessage/internal/storage/blob"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
)

func generateTestWebVideo(t *testing.T, args ...string) []byte {
	t.Helper()
	ffmpegPath, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	encoders, err := exec.Command(ffmpegPath, "-v", "error", "-encoders").Output()
	if err != nil || !strings.Contains(string(encoders), "libx264") {
		t.Skip("libx264 not available")
	}
	for i := 0; i < len(args); i++ {
		if args[i] == "-c:v" && i+1 < len(args) {
			enc := args[i+1]
			if !strings.Contains(string(encoders), enc) {
				t.Skipf("%s not available", enc)
			}
		}
	}
	outPath := filepath.Join(t.TempDir(), "clip.mp4")
	full := append([]string{"-y", "-v", "error"}, args...)
	full = append(full, outPath)
	out, err := exec.Command(ffmpegPath, full...).CombinedOutput()
	if err != nil {
		t.Fatalf("ffmpeg failed: %v\n%s", err, string(out))
	}
	data, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestLegacyMediaVideoCompatTranscodeAndCache(t *testing.T) {
	hevcMP4 := generateTestWebVideo(t,
		"-f", "lavfi", "-i", "testsrc=size=128x96:rate=15:duration=0.4",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=0.4",
		"-c:v", "libx265", "-pix_fmt", "yuv420p", "-tag:v", "hvc1",
		"-c:a", "aac", "-b:a", "64k",
		"-f", "mp4",
	)

	var downloads atomic.Int32
	ts := newTestServerWithOptions(t, APIOptions{
		MediaCompatCacheDir: filepath.Join(t.TempDir(), "video-compat"),
		DownloadWhatsAppMedia: func(msg *db.Message) ([]byte, string, error) {
			downloads.Add(1)
			return hevcMP4, "video/mp4", nil
		},
	})
	if err := ts.store.UpsertConversation(&db.Conversation{ConversationID: "c1", Name: "Oliver", LastMessageTS: 1}); err != nil {
		t.Fatal(err)
	}
	if err := ts.store.UpsertMessage(&db.Message{
		MessageID: "m-hevc", ConversationID: "c1", MediaID: "wa:hevc",
		SourcePlatform: "whatsapp", MimeType: "video/mp4", TimestampMS: 1,
	}); err != nil {
		t.Fatal(err)
	}

	// Default route without ?compat serves original un-transcoded bytes.
	raw := serveMediaRequest(ts.server.Config.Handler, http.MethodGet, "/api/media/m-hevc", nil, nil)
	if raw.Code != http.StatusOK || !bytes.Equal(raw.Body.Bytes(), hevcMP4) {
		t.Fatalf("raw GET = %d len=%d (want %d)", raw.Code, raw.Body.Len(), len(hevcMP4))
	}
	downloads.Store(0)

	// ?compat=auto transcodes HEVC -> H.264 MP4 once and caches for Range + HEAD.
	compatFull := serveMediaRequest(ts.server.Config.Handler, http.MethodGet, "/api/media/m-hevc?compat=auto", nil, nil)
	if compatFull.Code != http.StatusOK {
		t.Fatalf("compat GET status = %d, body=%s", compatFull.Code, compatFull.Body.String())
	}
	assertMediaSecurityHeaders(t, compatFull.Header(), "private, max-age=86400", "video/mp4", "inline;")
	if bytes.Equal(compatFull.Body.Bytes(), hevcMP4) {
		t.Fatal("expected transcoded H.264 bytes, got raw HEVC bytes")
	}
	if downloads.Load() != 1 {
		t.Fatalf("downloads after first compat GET = %d, want 1", downloads.Load())
	}

	// Subsequent Range and HEAD requests must hit the compat cache without re-downloading.
	compatRange := serveMediaRequest(ts.server.Config.Handler, http.MethodGet, "/api/media/m-hevc?compat=auto", nil, http.Header{"Range": {"bytes=0-31"}})
	if compatRange.Code != http.StatusPartialContent {
		t.Fatalf("compat Range status = %d, want 206", compatRange.Code)
	}
	if !bytes.Equal(compatRange.Body.Bytes(), compatFull.Body.Bytes()[:32]) {
		t.Fatal("compat Range prefix mismatch")
	}
	compatHead := serveMediaRequest(ts.server.Config.Handler, http.MethodHead, "/api/media/m-hevc?compat=auto", nil, nil)
	if compatHead.Code != http.StatusOK || compatHead.Body.Len() != 0 {
		t.Fatalf("compat HEAD = %d len=%d, want 200 empty", compatHead.Code, compatHead.Body.Len())
	}
	if downloads.Load() != 1 {
		t.Fatalf("expected cached compat requests not to re-download source; downloads=%d", downloads.Load())
	}
}

func TestMediaCompatDoesNotBypassSecuritySniffing(t *testing.T) {
	htmlSpoof := []byte("<!DOCTYPE html><html><script>alert(1)</script></html>")
	ts := newTestServerWithOptions(t, APIOptions{
		MediaCompatCacheDir: filepath.Join(t.TempDir(), "video-compat"),
		DownloadWhatsAppMedia: func(msg *db.Message) ([]byte, string, error) {
			return htmlSpoof, "video/mp4", nil
		},
	})
	if err := ts.store.UpsertConversation(&db.Conversation{ConversationID: "c1", Name: "Mallory", LastMessageTS: 1}); err != nil {
		t.Fatal(err)
	}
	if err := ts.store.UpsertMessage(&db.Message{
		MessageID: "m-spoof", ConversationID: "c1", MediaID: "wa:spoof",
		SourcePlatform: "whatsapp", MimeType: "video/mp4", TimestampMS: 1,
	}); err != nil {
		t.Fatal(err)
	}

	rec := serveMediaRequest(ts.server.Config.Handler, http.MethodGet, "/api/media/m-spoof?compat=h264", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("spoof status = %d, want 200 forced download", rec.Code)
	}
	assertMediaSecurityHeaders(t, rec.Header(), "private, max-age=86400", "application/octet-stream", "attachment;")
	if !bytes.Equal(rec.Body.Bytes(), htmlSpoof) {
		t.Fatal("spoof payload altered")
	}
}

func TestMediaCompatMissingFFmpegAndNoVideoStream(t *testing.T) {
	audioMP4 := generateTestWebVideo(t,
		"-f", "lavfi", "-i", "sine=frequency=440:duration=0.3",
		"-c:a", "aac", "-b:a", "64k",
		"-f", "mp4",
	)

	ts := newTestServerWithOptions(t, APIOptions{
		MediaCompatCacheDir: filepath.Join(t.TempDir(), "video-compat"),
		DownloadWhatsAppMedia: func(msg *db.Message) ([]byte, string, error) {
			return audioMP4, "video/mp4", nil
		},
	})
	if err := ts.store.UpsertConversation(&db.Conversation{ConversationID: "c1", Name: "Audio", LastMessageTS: 1}); err != nil {
		t.Fatal(err)
	}
	if err := ts.store.UpsertMessage(&db.Message{
		MessageID: "m-audio-mp4", ConversationID: "c1", MediaID: "wa:aud",
		SourcePlatform: "whatsapp", MimeType: "video/mp4", TimestampMS: 1,
	}); err != nil {
		t.Fatal(err)
	}

	// Audio-only MP4 in strict h264 mode returns 422 + X-OpenMessage-Video-Error.
	noVid := serveMediaRequest(ts.server.Config.Handler, http.MethodHead, "/api/media/m-audio-mp4?compat=h264", nil, nil)
	if noVid.Code != http.StatusUnprocessableEntity {
		t.Fatalf("audio-only compat=h264 status = %d, want 422", noVid.Code)
	}
	if got := noVid.Header().Get("X-OpenMessage-Video-Error"); got != "no-video-stream" {
		t.Fatalf("X-OpenMessage-Video-Error = %q, want no-video-stream", got)
	}

	// Without ffmpeg: compat=h264 -> 501, compat=auto -> 200 passthrough.
	t.Setenv("OPENMESSAGE_FFMPEG_PATH", filepath.Join(t.TempDir(), "missing-ffmpeg"))
	noFFmpegStrict := serveMediaRequest(ts.server.Config.Handler, http.MethodHead, "/api/media/m-audio-mp4?compat=h264", nil, nil)
	if noFFmpegStrict.Code != http.StatusNotImplemented {
		t.Fatalf("missing ffmpeg compat=h264 status = %d, want 501", noFFmpegStrict.Code)
	}
	noFFmpegAuto := serveMediaRequest(ts.server.Config.Handler, http.MethodGet, "/api/media/m-audio-mp4?compat=auto", nil, nil)
	if noFFmpegAuto.Code != http.StatusOK || !bytes.Equal(noFFmpegAuto.Body.Bytes(), audioMP4) {
		t.Fatalf("missing ffmpeg compat=auto status = %d, want 200 original bytes", noFFmpegAuto.Code)
	}
}

func TestV2BlobMediaVideoCompat(t *testing.T) {
	hevcMP4 := generateTestWebVideo(t,
		"-f", "lavfi", "-i", "testsrc=size=128x96:rate=15:duration=0.4",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=0.4",
		"-c:v", "libx265", "-pix_fmt", "yuv420p", "-tag:v", "hvc1",
		"-c:a", "aac", "-b:a", "64k",
		"-f", "mp4",
	)

	root := t.TempDir()
	blobs, err := blob.New(filepath.Join(root, "blobs"))
	if err != nil {
		t.Fatal(err)
	}
	ref, err := blobs.Put(context.Background(), bytes.NewReader(hevcMP4), "video/mp4", int64(len(hevcMP4)))
	if err != nil {
		t.Fatal(err)
	}
	legacy, err := db.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { legacy.Close() })
	v2Store, err := sqlite.Open(filepath.Join(root, "v2.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { v2Store.Close() })

	if err := legacy.UpsertConversation(&db.Conversation{ConversationID: "c1", Name: "V2", LastMessageTS: 1}); err != nil {
		t.Fatal(err)
	}
	if err := legacy.UpsertMessage(&db.Message{
		MessageID: "m-v2blob", ConversationID: "c1", MediaID: "v2blob:" + ref.Hash,
		MimeType: "video/mp4", TimestampMS: time.Now().UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}

	handler := APIHandlerWithOptions(legacy, nil, zerolog.Nop(), nil, APIOptions{
		MediaCompatCacheDir: filepath.Join(root, "video-compat"),
		V2: &V2Options{
			Blobs:   blobs,
			V2Store: v2Store,
		},
	})

	rec := serveMediaRequest(handler, http.MethodGet, "/api/media/m-v2blob?compat=auto", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("v2blob compat GET = %d, body=%s", rec.Code, rec.Body.String())
	}
	assertMediaSecurityHeaders(t, rec.Header(), "private, max-age=86400", "video/mp4", "inline;")
	if bytes.Equal(rec.Body.Bytes(), hevcMP4) {
		t.Fatal("expected transcoded H.264 bytes for v2blob")
	}
	if got := rec.Header().Get("X-Content-SHA256"); got == "" || got == ref.Hash {
		t.Fatalf("X-Content-SHA256 = %q, want transcoded SHA-256 distinct from raw %q", got, ref.Hash)
	}
}

func TestV2PrimaryMediaAndAPIV1VideoCompat(t *testing.T) {
	hevcMP4 := generateTestWebVideo(t,
		"-f", "lavfi", "-i", "testsrc=size=128x96:rate=15:duration=0.4",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=0.4",
		"-c:v", "libx265", "-pix_fmt", "yuv420p", "-tag:v", "hvc1",
		"-c:a", "aac", "-b:a", "64k",
		"-f", "mp4",
	)

	ctx := context.Background()
	root := t.TempDir()
	v2, err := sqlite.Open(filepath.Join(root, "v2.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = v2.Close() })
	nowMS := time.Now().UnixMilli()
	if err := v2.UpsertAccount(sqlite.Account{
		AccountID: "signal-primary", BridgeKey: "signal_cli", DisplayName: "Signal",
		Mode: sqlite.AccountModeLive, Enabled: true, ConfigJSON: "{}", CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
	}); err != nil {
		t.Fatal(err)
	}
	if err := v2.UpsertConversation(sqlite.Conversation{
		ConversationID: "v2-conv", AccountID: "signal-primary",
		RemoteConversationID: "signal:0d6c1f9e-3b8a-4c2e-9f71-5a4e2b8c7d10", Kind: sqlite.ConversationKindDirect,
		Title: "Oliver", NotificationMode: sqlite.NotificationModeAll, MetadataJSON: "{}",
		CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
	}); err != nil {
		t.Fatal(err)
	}
	messages, err := sqlite.NewMessageRepository(v2, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	size := int64(len(hevcMP4))
	if err := messages.ImportMessage(ctx, sqlite.MessageProjection{
		Message: sqlite.Message{
			MessageID: "v2-hevc-msg", ConversationID: "v2-conv", AccountID: "signal-primary",
			RemoteMessageID: "remote-v2-hevc", Direction: sqlite.MessageDirectionIncoming,
			State: sqlite.MessageStateActive, OccurredAtMS: nowMS,
		},
		Attachments: []sqlite.MessageAttachment{{
			Ordinal: 0, RemoteID: "clip.mp4", Filename: "clip.mp4", MIME: "video/mp4", SizeBytes: &size,
		}},
	}); err != nil {
		t.Fatal(err)
	}
	blobs, err := blob.New(filepath.Join(root, "blobs"))
	if err != nil {
		t.Fatal(err)
	}
	mediaService, err := media.NewService(v2, &downloadOnlyRegistry{
		accountID: "signal-primary",
		download: mediaDownloaderFunc(func(context.Context, string, bridge.MediaRef) (bridge.MediaStream, error) {
			return bridge.MediaStream{
				ReadCloser: io.NopCloser(bytes.NewReader(hevcMP4)),
				MIME:       "video/mp4",
				Filename:   "clip.mp4",
			}, nil
		}),
	}, blobs, messaging.SystemClock{})
	if err != nil {
		t.Fatal(err)
	}
	legacy, err := db.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = legacy.Close() })
	handler := APIHandlerWithOptions(legacy, nil, zerolog.Nop(), nil, APIOptions{
		V2Primary:           true,
		MediaCompatCacheDir: filepath.Join(root, "video-compat"),
		V2:                  &V2Options{V2Store: v2, Media: mediaService, Blobs: blobs},
	})

	for _, path := range []string{"/api/media/v2-hevc-msg?compat=auto", "/api/v1/messages/v2-hevc-msg/attachments/0?compat=h264"} {
		rec := serveMediaRequest(handler, http.MethodGet, path, nil, http.Header{"Range": {"bytes=0-31"}})
		if rec.Code != http.StatusPartialContent {
			t.Fatalf("GET %s = %d, want 206 (%s)", path, rec.Code, rec.Body.String())
		}
		assertMediaSecurityHeaders(t, rec.Header(), "private, no-cache", "video/mp4", "inline;")
		if bytes.Equal(rec.Body.Bytes(), hevcMP4[:32]) {
			t.Fatalf("GET %s returned raw HEVC prefix instead of transcoded H.264", path)
		}
	}
}

func TestWebCompatRejectsPlaylistsCachesPassthroughAndBoundsOversize(t *testing.T) {
	h264MP4 := generateTestWebVideo(t,
		"-f", "lavfi", "-i", "testsrc=size=64x64:rate=15:duration=0.3",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=0.3",
		"-c:v", "libx264", "-pix_fmt", "yuv420p",
		"-c:a", "aac", "-b:a", "64k",
		"-movflags", "+faststart",
		"-f", "mp4",
	)
	playlist := []byte("#EXTM3U\n#EXTINF:5,\n/etc/passwd\n")

	var downloads atomic.Int32
	ts := newTestServerWithOptions(t, APIOptions{
		MediaCompatCacheDir: filepath.Join(t.TempDir(), "video-compat"),
		DownloadWhatsAppMedia: func(msg *db.Message) ([]byte, string, error) {
			downloads.Add(1)
			if msg.MessageID == "m-playlist" {
				return playlist, "video/mp4", nil
			}
			return h264MP4, "video/mp4", nil
		},
	})
	if err := ts.store.UpsertConversation(&db.Conversation{ConversationID: "c1", Name: "Compat", LastMessageTS: 1}); err != nil {
		t.Fatal(err)
	}
	for _, msg := range []*db.Message{
		{MessageID: "m-h264-pass", ConversationID: "c1", MediaID: "wa:h264", SourcePlatform: "whatsapp", MimeType: "video/mp4", TimestampMS: 1},
		{MessageID: "m-playlist", ConversationID: "c1", MediaID: "wa:m3u", SourcePlatform: "whatsapp", MimeType: "video/mp4", TimestampMS: 2},
	} {
		if err := ts.store.UpsertMessage(msg); err != nil {
			t.Fatal(err)
		}
	}

	// Sequential GET + HEAD + Range on compatible legacy H.264 video must only fetch once.
	g1 := serveMediaRequest(ts.server.Config.Handler, http.MethodGet, "/api/media/m-h264-pass?compat=auto", nil, nil)
	if g1.Code != http.StatusOK || !bytes.Equal(g1.Body.Bytes(), h264MP4) {
		t.Fatalf("passthrough GET = %d len=%d", g1.Code, g1.Body.Len())
	}
	h1 := serveMediaRequest(ts.server.Config.Handler, http.MethodHead, "/api/media/m-h264-pass?compat=auto", nil, nil)
	r1 := serveMediaRequest(ts.server.Config.Handler, http.MethodGet, "/api/media/m-h264-pass?compat=auto", nil, http.Header{"Range": {"bytes=0-15"}})
	if h1.Code != http.StatusOK || r1.Code != http.StatusPartialContent || !bytes.Equal(r1.Body.Bytes(), h264MP4[:16]) {
		t.Fatalf("cached passthrough HEAD/Range failed: %d / %d", h1.Code, r1.Code)
	}
	if downloads.Load() != 1 {
		t.Fatalf("passthrough downloads = %d, want 1", downloads.Load())
	}

	// Disguised playlist with video/mp4 MIME must fail 422 in strict compat=h264.
	pl := serveMediaRequest(ts.server.Config.Handler, http.MethodHead, "/api/media/m-playlist?compat=h264", nil, nil)
	if pl.Code != http.StatusUnprocessableEntity {
		t.Fatalf("playlist compat=h264 status = %d, want 422", pl.Code)
	}
	if got := pl.Header().Get("X-OpenMessage-Video-Error"); got != "no-video-stream" {
		t.Fatalf("playlist X-OpenMessage-Video-Error = %q, want no-video-stream", got)
	}
}

func TestWebCompatWhatsAppSignalContextCapsAndStoreLegacyStreamRange(t *testing.T) {
	hevcMP4 := generateTestWebVideo(t,
		"-f", "lavfi", "-i", "testsrc=size=128x96:rate=15:duration=0.4",
		"-c:v", "libx265", "-pix_fmt", "yuv420p", "-tag:v", "hvc1",
		"-f", "mp4",
	)

	var seenWAMaxBytes atomic.Int64
	var seenSigMaxBytes atomic.Int64
	ts := newTestServerWithOptions(t, APIOptions{
		MediaCompatCacheDir: filepath.Join(t.TempDir(), "video-compat"),
		DownloadWhatsAppMediaContext: func(ctx context.Context, msg *db.Message, maxBytes int64) ([]byte, string, error) {
			seenWAMaxBytes.Store(maxBytes)
			if err := ctx.Err(); err != nil {
				return nil, "", err
			}
			if msg.MessageID == "m-wa-big" {
				return nil, "", media.ErrTooLarge
			}
			return hevcMP4, "video/mp4", nil
		},
		DownloadSignalMediaContext: func(ctx context.Context, msg *db.Message, maxBytes int64) ([]byte, string, error) {
			seenSigMaxBytes.Store(maxBytes)
			if err := ctx.Err(); err != nil {
				return nil, "", err
			}
			if msg.MessageID == "m-sig-big" {
				return nil, "", media.ErrTooLarge
			}
			return hevcMP4, "video/mp4", nil
		},
	})
	if err := ts.store.UpsertConversation(&db.Conversation{ConversationID: "c1", Name: "LegacyCaps", LastMessageTS: 1}); err != nil {
		t.Fatal(err)
	}
	for _, m := range []*db.Message{
		{MessageID: "m-wa-ok", ConversationID: "c1", MediaID: "wa:ok", SourcePlatform: "whatsapp", MimeType: "video/mp4", TimestampMS: 1},
		{MessageID: "m-wa-big", ConversationID: "c1", MediaID: "wa:big", SourcePlatform: "whatsapp", MimeType: "video/mp4", TimestampMS: 2},
		{MessageID: "m-sig-big", ConversationID: "c1", MediaID: "signalatt:big", SourcePlatform: "signal", MimeType: "video/mp4", TimestampMS: 3},
	} {
		if err := ts.store.UpsertMessage(m); err != nil {
			t.Fatal(err)
		}
	}

	okResp := serveMediaRequest(ts.server.Config.Handler, http.MethodHead, "/api/media/m-wa-ok?compat=h264", nil, nil)
	if okResp.Code != http.StatusOK {
		t.Fatalf("wa compat=h264 = %d, want 200", okResp.Code)
	}
	if seenWAMaxBytes.Load() <= 0 {
		t.Fatalf("expected positive maxBytes passed to DownloadWhatsAppMediaContext, got %d", seenWAMaxBytes.Load())
	}
	waBig := serveMediaRequest(ts.server.Config.Handler, http.MethodHead, "/api/media/m-wa-big?compat=h264", nil, nil)
	if waBig.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("wa oversize compat=h264 = %d, want 413", waBig.Code)
	}
	sigBig := serveMediaRequest(ts.server.Config.Handler, http.MethodHead, "/api/media/m-sig-big?compat=h264", nil, nil)
	if sigBig.Code != http.StatusRequestEntityTooLarge || seenSigMaxBytes.Load() <= 0 {
		t.Fatalf("signal oversize compat=h264 = %d maxBytes=%d, want 413", sigBig.Code, seenSigMaxBytes.Load())
	}

	// Verify StoreLegacyRawStream preserves Range serving for oversize compat=auto payloads.
	cacheDir := filepath.Join(t.TempDir(), "stream-cache")
	streamCache := media.NewVideoCompatCache(cacheDir)
	prefix := append([]byte("\x00\x00\x00\x18ftypisom\x00\x00\x02\x00isom"), bytes.Repeat([]byte("A"), 200)...)
	tail := bytes.Repeat([]byte("B"), 512)
	hash, sz, err := streamCache.StoreLegacyRawStream(context.Background(), prefix, bytes.NewReader(tail))
	if err != nil || sz != int64(len(prefix)+len(tail)) {
		t.Fatalf("StoreLegacyRawStream = (%q, %d, %v)", hash, sz, err)
	}
	streamCache.StoreLegacyRef("ref-oversize", media.VideoCompatAuto, hash, "video/mp4", true)
	pinned, ok := streamCache.LookupLegacyRef("ref-oversize", media.VideoCompatAuto)
	if !ok || pinned.File == nil || pinned.Size != sz {
		t.Fatalf("LookupLegacyRef(oversize stream) = (%+v, %v)", pinned, ok)
	}
	_ = pinned.File.Close()
}

func TestWebCompatAutoOversizeLegacyAndSeekableRangeFallback(t *testing.T) {
	// 1. WhatsApp & Signal in compat=auto exceeding 128 MiB cap serve the original
	// payload cleanly with Range support rather than HTTP 500.
	rawClip := append([]byte("\x00\x00\x00\x18ftypisom\x00\x00\x02\x00isom"), bytes.Repeat([]byte("Z"), 64)...)
	ts := newTestServerWithOptions(t, APIOptions{
		MediaCompatCacheDir: filepath.Join(t.TempDir(), "compat-oversize"),
		DownloadWhatsAppMediaContext: func(ctx context.Context, msg *db.Message, maxBytes int64) ([]byte, string, error) {
			if maxBytes > 0 {
				return nil, "", media.ErrTooLarge
			}
			return rawClip, "video/mp4", nil
		},
		DownloadSignalMediaContext: func(ctx context.Context, msg *db.Message, maxBytes int64) ([]byte, string, error) {
			if maxBytes > 0 {
				return nil, "", media.ErrTooLarge
			}
			return rawClip, "video/mp4", nil
		},
	})
	if err := ts.store.UpsertConversation(&db.Conversation{ConversationID: "c2", Name: "AutoOversize", LastMessageTS: 1}); err != nil {
		t.Fatal(err)
	}
	for _, m := range []*db.Message{
		{MessageID: "m-wa-auto", ConversationID: "c2", MediaID: "wa:auto", SourcePlatform: "whatsapp", MimeType: "video/mp4", TimestampMS: 1},
		{MessageID: "m-sig-auto", ConversationID: "c2", MediaID: "signalatt:auto", SourcePlatform: "signal", MimeType: "video/mp4", TimestampMS: 2},
	} {
		if err := ts.store.UpsertMessage(m); err != nil {
			t.Fatal(err)
		}
	}

	for _, id := range []string{"m-wa-auto", "m-sig-auto"} {
		resp := serveMediaRequest(ts.server.Config.Handler, http.MethodGet, "/api/media/"+id+"?compat=auto", nil, nil)
		if resp.Code != http.StatusOK || !bytes.Equal(resp.Body.Bytes(), rawClip) {
			t.Fatalf("%s compat=auto = status %d len %d, want 200 len %d (body=%s)", id, resp.Code, resp.Body.Len(), len(rawClip), resp.Body.String())
		}
		rng := serveMediaRequest(ts.server.Config.Handler, http.MethodGet, "/api/media/"+id+"?compat=auto", nil, http.Header{"Range": []string{"bytes=4-7"}})
		if rng.Code != http.StatusPartialContent || rng.Header().Get("Accept-Ranges") != "bytes" || !bytes.Equal(rng.Body.Bytes(), rawClip[4:8]) {
			t.Fatalf("%s compat=auto range = status %d accept=%q body=%q", id, rng.Code, rng.Header().Get("Accept-Ranges"), rng.Body.Bytes())
		}
	}

	// 2. serveSeekableOversizeStream serves prefix+remainder with Accept-Ranges: bytes and 206.
	prefix := rawClip[:20]
	rest := rawClip[20:]
	req, err := http.NewRequest(http.MethodGet, "/api/media/m-gm-big?compat=auto", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Range", "bytes=16-23")
	rec := httptest.NewRecorder()
	serveSeekableOversizeStream(rec, req, prefix, bytes.NewReader(rest), "video/mp4", nil)
	if rec.Code != http.StatusPartialContent || rec.Header().Get("Accept-Ranges") != "bytes" || !bytes.Equal(rec.Body.Bytes(), rawClip[16:24]) {
		t.Fatalf("serveSeekableOversizeStream = status %d accept=%q body=%q", rec.Code, rec.Header().Get("Accept-Ranges"), rec.Body.Bytes())
	}
}

type blockingResponseWriter struct {
	header  http.Header
	code    int
	started chan struct{}
	release <-chan struct{}
	once    sync.Once
	body    bytes.Buffer
}

func (b *blockingResponseWriter) Header() http.Header {
	if b.header == nil {
		b.header = make(http.Header)
	}
	return b.header
}

func (b *blockingResponseWriter) WriteHeader(statusCode int) {
	b.code = statusCode
}

func (b *blockingResponseWriter) Write(p []byte) (int, error) {
	b.once.Do(func() { close(b.started) })
	<-b.release
	return b.body.Write(p)
}

type blockingReadCloser struct {
	data    []byte
	offset  int
	started chan struct{}
	release <-chan struct{}
	once    sync.Once
	closed  atomic.Bool
}

func (r *blockingReadCloser) Read(p []byte) (int, error) {
	r.once.Do(func() { close(r.started) })
	<-r.release
	if r.offset >= len(r.data) {
		return 0, io.EOF
	}
	n := copy(p, r.data[r.offset:])
	r.offset += n
	return n, nil
}

func (r *blockingReadCloser) Close() error {
	r.closed.Store(true)
	return nil
}

type deadlineTestResponseWriter struct {
	header             http.Header
	code               int
	mu                 sync.Mutex
	deadline           time.Time
	sawNonZeroDeadline bool
	clearedZero        bool
	writeCalls         int
	body               bytes.Buffer
}

func (d *deadlineTestResponseWriter) Header() http.Header {
	if d.header == nil {
		d.header = make(http.Header)
	}
	return d.header
}

func (d *deadlineTestResponseWriter) WriteHeader(statusCode int) {
	d.code = statusCode
}

func (d *deadlineTestResponseWriter) SetWriteDeadline(t time.Time) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.deadline = t
	if t.IsZero() {
		d.clearedZero = true
	} else {
		d.sawNonZeroDeadline = true
	}
	return nil
}

func (d *deadlineTestResponseWriter) Write(p []byte) (int, error) {
	d.mu.Lock()
	dl := d.deadline
	d.writeCalls++
	d.mu.Unlock()
	if !dl.IsZero() {
		if wait := time.Until(dl); wait > 0 {
			time.Sleep(wait + 5*time.Millisecond)
		}
		return 0, os.ErrDeadlineExceeded
	}
	return d.body.Write(p)
}

func TestWebCompatOversizeAndUncappedReleaseFetchPermitBeforeResponseWrite(t *testing.T) {
	cache := media.NewVideoCompatCache(filepath.Join(t.TempDir(), "permits"))
	rawClip := append([]byte("\x00\x00\x00\x18ftypisom\x00\x00\x02\x00isom"), bytes.Repeat([]byte("P"), 64)...)

	var heldReleases [3]func()
	for i := range heldReleases {
		rel, err := cache.AcquireLegacyFetch(context.Background())
		if err != nil {
			t.Fatalf("AcquireLegacyFetch(%d): %v", i, err)
		}
		heldReleases[i] = rel
	}
	defer func() {
		for _, rel := range heldReleases {
			if rel != nil {
				rel()
			}
		}
	}()

	// 1. serveLegacyOriginalUncapped holds fetch permit during fetchFn, then releases it
	// before writing the response (serving cached .orig from disk).
	fetchStarted := make(chan struct{})
	releaseFetchFn := make(chan struct{})
	writeStarted := make(chan struct{})
	releaseWrite := make(chan struct{})
	var closeFetchOnce, closeWriteOnce sync.Once
	t.Cleanup(func() {
		closeFetchOnce.Do(func() { close(releaseFetchFn) })
		closeWriteOnce.Do(func() { close(releaseWrite) })
	})

	doneUncapped := make(chan struct{})
	go func() {
		defer close(doneUncapped)
		req, _ := http.NewRequest(http.MethodGet, "/api/media/m-slow-uncapped?compat=auto", nil)
		bw := &blockingResponseWriter{started: writeStarted, release: releaseWrite}
		serveLegacyOriginalUncapped(bw, req, cache, &db.Message{MessageID: "m-slow-uncapped", MimeType: "video/mp4"},
			func(context.Context, int64, bool) (legacyMediaFetchResult, error) {
				close(fetchStarted)
				<-releaseFetchFn
				return legacyMediaFetchResult{data: rawClip, mimeType: "video/mp4"}, nil
			}, "ref-slow-uncapped", media.VideoCompatAuto, nil)
	}()

	<-fetchStarted
	busyCtx, cancelBusy := context.WithTimeout(context.Background(), 50*time.Millisecond)
	_, acqErr := cache.AcquireLegacyFetch(busyCtx)
	cancelBusy()
	if acqErr == nil {
		closeFetchOnce.Do(func() { close(releaseFetchFn) })
		closeWriteOnce.Do(func() { close(releaseWrite) })
		<-doneUncapped
		t.Fatal("expected 5th AcquireLegacyFetch to block while serveLegacyOriginalUncapped fetch is active")
	}
	closeFetchOnce.Do(func() { close(releaseFetchFn) })

	<-writeStarted
	rel4DuringWrite, err := cache.AcquireLegacyFetch(context.Background())
	if err != nil {
		closeWriteOnce.Do(func() { close(releaseWrite) })
		<-doneUncapped
		t.Fatalf("expected fetch permit released before response write on serveLegacyOriginalUncapped: %v", err)
	}
	rel4DuringWrite()
	closeWriteOnce.Do(func() { close(releaseWrite) })
	<-doneUncapped

	// 2. streamOversizeFn -> serveSeekableOversizeStream holds fetch permit while spooling
	// upstream stream to temp file, closes stream, and releases permit before ServeContent writes.
	spoolStarted := make(chan struct{})
	releaseSpool := make(chan struct{})
	streamWriteStarted := make(chan struct{})
	releaseStreamWrite := make(chan struct{})
	var closeSpoolOnce, closeStreamWriteOnce sync.Once
	t.Cleanup(func() {
		closeSpoolOnce.Do(func() { close(releaseSpool) })
		closeStreamWriteOnce.Do(func() { close(releaseStreamWrite) })
	})
	rc := &blockingReadCloser{data: rawClip, started: spoolStarted, release: releaseSpool}
	doneOversize := make(chan struct{})
	go func() {
		defer close(doneOversize)
		req, _ := http.NewRequest(http.MethodGet, "/api/media/m-gm-stream?compat=auto", nil)
		bw := &blockingResponseWriter{started: streamWriteStarted, release: releaseStreamWrite}
		serveLegacyMediaWithCompat(bw, req, cache, &db.Message{MessageID: "m-gm-stream", MimeType: "video/mp4"},
			func(context.Context, int64, bool) (legacyMediaFetchResult, error) {
				return legacyMediaFetchResult{}, media.ErrTooLarge
			},
			func(w http.ResponseWriter, r *http.Request, onSpoolDone func()) {
				serveSeekableOversizeStream(w, r, nil, rc, "video/mp4", onSpoolDone)
			})
	}()

	<-spoolStarted
	busyCtx2, cancelBusy2 := context.WithTimeout(context.Background(), 50*time.Millisecond)
	_, acqErr2 := cache.AcquireLegacyFetch(busyCtx2)
	cancelBusy2()
	if acqErr2 == nil {
		closeSpoolOnce.Do(func() { close(releaseSpool) })
		closeStreamWriteOnce.Do(func() { close(releaseStreamWrite) })
		<-doneOversize
		t.Fatal("expected 5th AcquireLegacyFetch to block while serveSeekableOversizeStream spool runs")
	}
	closeSpoolOnce.Do(func() { close(releaseSpool) })

	<-streamWriteStarted
	if !rc.closed.Load() {
		closeStreamWriteOnce.Do(func() { close(releaseStreamWrite) })
		<-doneOversize
		t.Fatal("expected upstream oversize stream closed once spooling finished")
	}
	rel4DuringStreamWrite, err := cache.AcquireLegacyFetch(context.Background())
	if err != nil {
		closeStreamWriteOnce.Do(func() { close(releaseStreamWrite) })
		<-doneOversize
		t.Fatalf("expected fetch permit released before response write on serveSeekableOversizeStream: %v", err)
	}
	rel4DuringStreamWrite()
	closeStreamWriteOnce.Do(func() { close(releaseStreamWrite) })
	<-doneOversize

	// 3. Uncached in-memory buffered responses use the separate AcquireBufferedResponse cap,
	// leaving fetch permits completely free while still bounding slow buffered writers.
	var heldResp [3]func()
	for i := range heldResp {
		rel, err := cache.AcquireBufferedResponse(context.Background())
		if err != nil {
			t.Fatalf("AcquireBufferedResponse(%d): %v", i, err)
		}
		heldResp[i] = rel
	}
	defer func() {
		for _, rel := range heldResp {
			if rel != nil {
				rel()
			}
		}
	}()

	bufWriteStarted := make(chan struct{})
	releaseBufWrite := make(chan struct{})
	var closeBufOnce sync.Once
	t.Cleanup(func() { closeBufOnce.Do(func() { close(releaseBufWrite) }) })
	doneBuf := make(chan struct{})
	go func() {
		defer close(doneBuf)
		req, _ := http.NewRequest(http.MethodGet, "/api/media/m-buf-uncached?compat=auto", nil)
		bw := &blockingResponseWriter{started: bufWriteStarted, release: releaseBufWrite}
		serveLegacyOriginalUncapped(bw, req, cache, &db.Message{MessageID: "m-buf-uncached", MimeType: "application/octet-stream"},
			func(context.Context, int64, bool) (legacyMediaFetchResult, error) {
				return legacyMediaFetchResult{data: []byte("non-video-uncached-payload"), mimeType: "application/octet-stream"}, nil
			}, "ref-buf-uncached", media.VideoCompatAuto, nil)
	}()

	<-bufWriteStarted
	relFetch, err := cache.AcquireLegacyFetch(context.Background())
	if err != nil {
		closeBufOnce.Do(func() { close(releaseBufWrite) })
		<-doneBuf
		t.Fatalf("expected fetch permit free during slow buffered response: %v", err)
	}
	relFetch()

	busyRespCtx, cancelBusyResp := context.WithTimeout(context.Background(), 50*time.Millisecond)
	_, respAcqErr := cache.AcquireBufferedResponse(busyRespCtx)
	cancelBusyResp()
	if respAcqErr == nil {
		closeBufOnce.Do(func() { close(releaseBufWrite) })
		<-doneBuf
		t.Fatal("expected 5th AcquireBufferedResponse to block while buffered write is active")
	}
	closeBufOnce.Do(func() { close(releaseBufWrite) })
	<-doneBuf

	// 4. writeCompatBufferedMediaResponse enforces idle write deadline and clears it on exit.
	prevTimeout := mediaWriteIdleTimeout
	mediaWriteIdleTimeout = 25 * time.Millisecond
	defer func() { mediaWriteIdleTimeout = prevTimeout }()
	dw := &deadlineTestResponseWriter{}
	reqDL, _ := http.NewRequest(http.MethodGet, "/api/media/m-deadline?compat=auto", nil)
	writeCompatBufferedMediaResponse(dw, reqDL, cache, bytes.Repeat([]byte("D"), 128), "", "application/octet-stream")
	if dw.writeCalls == 0 || !dw.sawNonZeroDeadline || !dw.clearedZero || !dw.deadline.IsZero() {
		t.Fatalf("expected nonzero write deadline applied and cleared, writeCalls=%d nonzero=%v clearedZero=%v final=%v",
			dw.writeCalls, dw.sawNonZeroDeadline, dw.clearedZero, dw.deadline)
	}
}

func TestWebCompatRound6DeadlineTempFailDownloadAndSingleSignalRPC(t *testing.T) {
	rawClip := append([]byte("\x00\x00\x00\x18ftypisom\x00\x00\x02\x00isom"), bytes.Repeat([]byte("V"), 64)...)

	// 1. serveSeekableOversizeStream applies a nonzero idle write deadline and clears it on exit.
	prevTimeout := mediaWriteIdleTimeout
	mediaWriteIdleTimeout = 25 * time.Millisecond
	defer func() { mediaWriteIdleTimeout = prevTimeout }()
	dw := &deadlineTestResponseWriter{}
	reqDL, _ := http.NewRequest(http.MethodGet, "/api/media/m-spool-dl?compat=auto", nil)
	serveSeekableOversizeStream(dw, reqDL, rawClip[:16], bytes.NewReader(rawClip[16:]), "video/mp4", nil)
	if dw.writeCalls == 0 || !dw.sawNonZeroDeadline || !dw.clearedZero || !dw.deadline.IsZero() {
		t.Fatalf("serveSeekableOversizeStream deadline: writeCalls=%d nonzero=%v clearedZero=%v final=%v",
			dw.writeCalls, dw.sawNonZeroDeadline, dw.clearedZero, dw.deadline)
	}

	// 2. serveSeekableOversizeStream honors download=1 on spooled responses.
	reqSpoolDL, _ := http.NewRequest(http.MethodGet, "/api/media/m-spool-dl?compat=auto&download=1", nil)
	recSpoolDL := httptest.NewRecorder()
	serveSeekableOversizeStream(recSpoolDL, reqSpoolDL, rawClip[:16], bytes.NewReader(rawClip[16:]), "video/mp4", nil)
	if recSpoolDL.Code != http.StatusOK {
		t.Fatalf("spool download=1 status = %d, want 200", recSpoolDL.Code)
	}
	if cd := recSpoolDL.Header().Get("Content-Disposition"); !strings.HasPrefix(cd, `attachment; filename="video.mp4"`) {
		t.Fatalf("spool download=1 Content-Disposition = %q, want attachment; filename=\"video.mp4\"", cd)
	}

	// 3. serveSeekableOversizeStream returns 503 and frees fetch permit immediately when CreateTemp fails.
	cache := media.NewVideoCompatCache(filepath.Join(t.TempDir(), "spool-fail"))
	relSpool, err := cache.AcquireLegacyFetch(context.Background())
	if err != nil {
		t.Fatalf("AcquireLegacyFetch: %v", err)
	}
	var held [3]func()
	for i := range held {
		h, err := cache.AcquireLegacyFetch(context.Background())
		if err != nil {
			t.Fatalf("AcquireLegacyFetch(%d): %v", i, err)
		}
		held[i] = h
	}
	defer func() {
		for _, h := range held {
			if h != nil {
				h()
			}
		}
	}()
	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "missing-tmp"))
	rcRelease := make(chan struct{})
	close(rcRelease)
	rc := &blockingReadCloser{data: rawClip, started: make(chan struct{}), release: rcRelease}
	reqFail, _ := http.NewRequest(http.MethodGet, "/api/media/m-temp-fail?compat=auto", nil)
	recFail := httptest.NewRecorder()
	serveSeekableOversizeStream(recFail, reqFail, nil, rc, "video/mp4", relSpool)
	if recFail.Code != http.StatusServiceUnavailable || recFail.Header().Get("Retry-After") != "2" {
		t.Fatalf("CreateTemp failure = status %d retry=%q, want 503 Retry-After=2", recFail.Code, recFail.Header().Get("Retry-After"))
	}
	if !rc.closed.Load() {
		t.Fatal("expected upstream stream closed immediately when CreateTemp fails")
	}
	relFree, err := cache.AcquireLegacyFetch(context.Background())
	if err != nil {
		t.Fatalf("expected fetch permit freed immediately on CreateTemp failure: %v", err)
	}
	relFree()

	// 4. writeCompatPinnedFile honors download=1 on cached compat responses and uncapped .orig responses.
	pinnedRec := httptest.NewRecorder()
	reqPinnedDL, _ := http.NewRequest(http.MethodGet, "/api/media/m-pinned?compat=auto&download=1", nil)
	serveLegacyOriginalUncapped(pinnedRec, reqPinnedDL, cache, &db.Message{MessageID: "m-pinned", MimeType: "video/mp4"},
		func(context.Context, int64, bool) (legacyMediaFetchResult, error) {
			return legacyMediaFetchResult{data: rawClip, mimeType: "video/mp4"}, nil
		}, "ref-pinned-dl", media.VideoCompatAuto, nil)
	if pinnedRec.Code != http.StatusOK {
		t.Fatalf("uncapped .orig download=1 status = %d, want 200", pinnedRec.Code)
	}
	if cd := pinnedRec.Header().Get("Content-Disposition"); !strings.HasPrefix(cd, `attachment; filename="video.mp4"`) {
		t.Fatalf("uncapped .orig download=1 Content-Disposition = %q, want attachment; filename=\"video.mp4\"", cd)
	}

	// 5. Signal compat=auto fetches once with maxBytes < 0 (no duplicate getAttachment RPC),
	// while compat=h264 still enforces positive maxBytes.
	var sigAutoCalls atomic.Int32
	var sigAutoMaxBytes atomic.Int64
	var sigStrictMaxBytes atomic.Int64
	ts := newTestServerWithOptions(t, APIOptions{
		MediaCompatCacheDir: filepath.Join(t.TempDir(), "sig-once"),
		DownloadSignalMediaContext: func(ctx context.Context, msg *db.Message, maxBytes int64) ([]byte, string, error) {
			if msg.MessageID == "m-sig-once" {
				sigAutoCalls.Add(1)
				sigAutoMaxBytes.Store(maxBytes)
				return rawClip, "video/mp4", nil
			}
			sigStrictMaxBytes.Store(maxBytes)
			return nil, "", media.ErrTooLarge
		},
	})
	if err := ts.store.UpsertConversation(&db.Conversation{ConversationID: "c-sig", Name: "Sig", LastMessageTS: 1}); err != nil {
		t.Fatal(err)
	}
	for _, m := range []*db.Message{
		{MessageID: "m-sig-once", ConversationID: "c-sig", MediaID: "signalatt:once", SourcePlatform: "signal", MimeType: "video/mp4", TimestampMS: 1},
		{MessageID: "m-sig-strict", ConversationID: "c-sig", MediaID: "signalatt:strict", SourcePlatform: "signal", MimeType: "video/mp4", TimestampMS: 2},
	} {
		if err := ts.store.UpsertMessage(m); err != nil {
			t.Fatal(err)
		}
	}
	sigAutoResp := serveMediaRequest(ts.server.Config.Handler, http.MethodGet, "/api/media/m-sig-once?compat=auto", nil, nil)
	if sigAutoResp.Code != http.StatusOK || !bytes.Equal(sigAutoResp.Body.Bytes(), rawClip) {
		t.Fatalf("signal compat=auto = status %d len=%d, want 200 len=%d", sigAutoResp.Code, sigAutoResp.Body.Len(), len(rawClip))
	}
	if sigAutoCalls.Load() != 1 || sigAutoMaxBytes.Load() >= 0 {
		t.Fatalf("signal compat=auto calls=%d maxBytes=%d, want 1 call with maxBytes < 0", sigAutoCalls.Load(), sigAutoMaxBytes.Load())
	}
	sigStrictResp := serveMediaRequest(ts.server.Config.Handler, http.MethodGet, "/api/media/m-sig-strict?compat=h264", nil, nil)
	if sigStrictResp.Code != http.StatusRequestEntityTooLarge || sigStrictMaxBytes.Load() <= 0 {
		t.Fatalf("signal compat=h264 = status %d maxBytes=%d, want 413 with positive maxBytes", sigStrictResp.Code, sigStrictMaxBytes.Load())
	}

	// 6. cacheLegacyOrigPassthrough caches oversize passthrough bytes to .orig so Range lookups avoid re-fetching.
	origHash, origMIME, origPin, ok := cacheLegacyOrigPassthrough(cache, "ref-oversize-orig", media.VideoCompatAuto, "video/mp4", rawClip)
	if origPin != nil {
		_ = origPin.Close()
	}
	if !ok || origHash == "" || origMIME != "video/mp4" {
		t.Fatalf("cacheLegacyOrigPassthrough = (%q, %q, %v)", origHash, origMIME, ok)
	}
	if pinned, hit := cache.LookupLegacyRef("ref-oversize-orig", media.VideoCompatAuto); !hit || pinned.File == nil {
		t.Fatalf("expected LookupLegacyRef hit after cacheLegacyOrigPassthrough, got (%+v, %v)", pinned, hit)
	} else {
		_ = pinned.File.Close()
	}
}

func TestRound7ReviewHardening(t *testing.T) {
	rawClip := append([]byte("\x00\x00\x00\x18ftypisom\x00\x00\x02\x00isom"), bytes.Repeat([]byte("M"), 64)...)

	// 1. P2: serveSeekableOversizeStream checks temp volume free space before and during spool,
	// returning 503 with Retry-After and closing/cleaning up below minSpoolFreeBytes.
	origAvailFn := spoolAvailableBytesFn
	origMinFree := minSpoolFreeBytes
	t.Cleanup(func() {
		spoolAvailableBytesFn = origAvailFn
		minSpoolFreeBytes = origMinFree
	})
	minSpoolFreeBytes = 100

	readyCh := make(chan struct{})
	close(readyCh)

	spoolAvailableBytesFn = func(string) (uint64, error) { return 80, nil }
	var lowSpaceReleased atomic.Bool
	lowRC := &blockingReadCloser{
		data:    rawClip,
		started: make(chan struct{}),
		release: readyCh,
	}
	recLow := httptest.NewRecorder()
	reqLow, _ := http.NewRequest(http.MethodHead, "/api/media/m-low?compat=auto", nil)
	serveSeekableOversizeStream(recLow, reqLow, nil, lowRC, "video/mp4", func() { lowSpaceReleased.Store(true) })
	if recLow.Code != http.StatusServiceUnavailable || recLow.Header().Get("Retry-After") != "2" {
		t.Fatalf("low-space spool = status %d Retry-After=%q, want 503 Retry-After=2", recLow.Code, recLow.Header().Get("Retry-After"))
	}
	if !lowRC.closed.Load() || !lowSpaceReleased.Load() {
		t.Fatalf("low-space spool closed=%v released=%v, want (true, true)", lowRC.closed.Load(), lowSpaceReleased.Load())
	}

	// Simulate volume dropping below safe margin mid-spool (between prefix and rest).
	var availCalls atomic.Int32
	spoolAvailableBytesFn = func(string) (uint64, error) {
		if availCalls.Add(1) <= 2 {
			return 200, nil
		}
		return 110, nil // 110 < minSpoolFreeBytes(100) + len(restChunk)(64)
	}
	var midLowReleased atomic.Bool
	midRC := &blockingReadCloser{
		data:    rawClip[20:],
		started: make(chan struct{}),
		release: readyCh,
	}
	recMid := httptest.NewRecorder()
	reqMid, _ := http.NewRequest(http.MethodGet, "/api/media/m-mid-low?compat=auto", nil)
	serveSeekableOversizeStream(recMid, reqMid, rawClip[:20], midRC, "video/mp4", func() { midLowReleased.Store(true) })
	if recMid.Code != http.StatusServiceUnavailable || recMid.Header().Get("Retry-After") != "2" {
		t.Fatalf("mid-spool low-space = status %d Retry-After=%q, want 503 Retry-After=2", recMid.Code, recMid.Header().Get("Retry-After"))
	}
	if !midRC.closed.Load() || !midLowReleased.Load() {
		t.Fatalf("mid-spool low-space closed=%v released=%v, want (true, true)", midRC.closed.Load(), midLowReleased.Load())
	}
	spoolAvailableBytesFn = origAvailFn
	minSpoolFreeBytes = origMinFree

	// 2. P2 + P3: Signal/legacy compat=auto above MaxInputBytes fetches once and serves .orig
	// by resolved.SourceHash even if refIndex resets before the handler opens the file.
	cache := media.NewVideoCompatCache(filepath.Join(t.TempDir(), "sig-above-cap"))
	cache.SetMaxInputBytesForTest(64) // len(rawClip) = 88 > 64
	var fetchCalls atomic.Int32
	t.Cleanup(func() { beforeLegacyRefServeHook = nil })
	beforeLegacyRefServeHook = func() {
		// Force refIndex reset (> defaultVideoCompatMaxRefs=512) between DoLegacyRef store and serve.
		for i := 0; i < 600; i++ {
			cache.StoreLegacyRef(fmt.Sprintf("evict-ref-%d", i), media.VideoCompatAuto, media.HashBytesSHA256(rawClip), "video/mp4", true)
		}
	}
	msg := &db.Message{
		MessageID:      "m-sig-above-cap",
		MediaID:        "signalatt:above-cap",
		SourcePlatform: "signal",
		MimeType:       "video/mp4",
	}
	recSig := httptest.NewRecorder()
	reqSig, _ := http.NewRequest(http.MethodGet, "/api/media/m-sig-above-cap?compat=auto", nil)
	serveLegacyMediaWithCompat(recSig, reqSig, cache, msg, func(ctx context.Context, maxBytes int64, allowOversize bool) (legacyMediaFetchResult, error) {
		n := fetchCalls.Add(1)
		if !allowOversize || maxBytes != 64 {
			return legacyMediaFetchResult{}, fmt.Errorf("unexpected fetch args: maxBytes=%d allowOversize=%v", maxBytes, allowOversize)
		}
		if n > 1 {
			return legacyMediaFetchResult{}, errors.New("signal daemon failed on second RPC")
		}
		return legacyMediaFetchResult{data: rawClip, mimeType: "video/mp4"}, nil
	}, nil)
	beforeLegacyRefServeHook = nil
	if recSig.Code != http.StatusOK || !bytes.Equal(recSig.Body.Bytes(), rawClip) {
		t.Fatalf("above-cap Signal serve after refIndex reset = status %d len=%d (body=%q), want 200 len=%d",
			recSig.Code, recSig.Body.Len(), recSig.Body.String(), len(rawClip))
	}
	if fetchCalls.Load() != 1 {
		t.Fatalf("above-cap Signal fetchCalls = %d, want 1", fetchCalls.Load())
	}

	// 2b. P2: HoldPin keeps .orig pinned from store to serve even under concurrent cache eviction pressure.
	evictCache := media.NewVideoCompatCache(filepath.Join(t.TempDir(), "sig-hold-pin"))
	evictCache.SetMaxInputBytesForTest(64)
	evictCache.SetMaxCacheBytesForTest(120) // fits rawClip (88B), cannot fit a second 88B entry while pinned
	otherClip := append([]byte("\x00\x00\x00\x18ftypisom\x00\x00\x02\x00isom"), bytes.Repeat([]byte("N"), 64)...)
	otherHash := media.HashBytesSHA256(otherClip)
	var holdFetchCalls atomic.Int32
	var secondStoreErr error
	beforeLegacyRefServeHook = func() {
		secondStoreErr = evictCache.StoreLegacyRaw(otherHash, otherClip)
	}
	recHold := httptest.NewRecorder()
	reqHold, _ := http.NewRequest(http.MethodGet, "/api/media/m-sig-hold?compat=auto", nil)
	serveLegacyMediaWithCompat(recHold, reqHold, evictCache, &db.Message{
		MessageID:      "m-sig-hold",
		MediaID:        "signalatt:hold",
		SourcePlatform: "signal",
		MimeType:       "video/mp4",
	}, func(ctx context.Context, maxBytes int64, allowOversize bool) (legacyMediaFetchResult, error) {
		if holdFetchCalls.Add(1) > 1 {
			return legacyMediaFetchResult{}, errors.New("signal daemon failed on second RPC")
		}
		return legacyMediaFetchResult{data: rawClip, mimeType: "video/mp4"}, nil
	}, nil)
	beforeLegacyRefServeHook = nil
	if !errors.Is(secondStoreErr, media.ErrVideoTranscodeBusy) {
		t.Fatalf("concurrent StoreLegacyRaw while HoldPin active err = %v, want ErrVideoTranscodeBusy", secondStoreErr)
	}
	if recHold.Code != http.StatusOK || !bytes.Equal(recHold.Body.Bytes(), rawClip) {
		t.Fatalf("HoldPin serve = status %d len=%d, want 200 len=%d", recHold.Code, recHold.Body.Len(), len(rawClip))
	}
	if holdFetchCalls.Load() != 1 {
		t.Fatalf("HoldPin fetchCalls = %d, want 1", holdFetchCalls.Load())
	}

	// 3. P2: On forced download, transcoded MP4 bytes use .mp4 extension while passthrough keeps original extension.
	transcodedTmp, err := os.CreateTemp(t.TempDir(), "transcoded-*.mp4")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := transcodedTmp.Write(rawClip); err != nil {
		_ = transcodedTmp.Close()
		t.Fatal(err)
	}
	_ = transcodedTmp.Close()

	fTrans, err := os.Open(transcodedTmp.Name())
	if err != nil {
		t.Fatal(err)
	}
	recTransDL := httptest.NewRecorder()
	reqTransDL, _ := http.NewRequest(http.MethodGet, "/api/v1/media/outbox-1?compat=h264&download=1", nil)
	writeCompatPinnedFile(recTransDL, reqTransDL, "private, no-cache", "screen.webm", media.VideoCompatResult{
		Passthrough: false,
		File:        &media.PinnedMediaFile{File: fTrans},
		ETag:        media.HashBytesSHA256(rawClip),
		Size:        int64(len(rawClip)),
		MIME:        "video/mp4",
	})
	if cd := recTransDL.Header().Get("Content-Disposition"); !strings.HasPrefix(cd, `attachment; filename="screen.mp4"`) {
		t.Fatalf("transcoded download=1 Content-Disposition = %q, want attachment; filename=\"screen.mp4\"", cd)
	}

	fPass, err := os.Open(transcodedTmp.Name())
	if err != nil {
		t.Fatal(err)
	}
	recPassDL := httptest.NewRecorder()
	reqPassDL, _ := http.NewRequest(http.MethodGet, "/api/v1/media/outbox-1?compat=auto&download=1", nil)
	writeCompatPinnedFile(recPassDL, reqPassDL, "private, no-cache", "screen.webm", media.VideoCompatResult{
		Passthrough: true,
		File:        &media.PinnedMediaFile{File: fPass},
		ETag:        media.HashBytesSHA256(rawClip),
		Size:        int64(len(rawClip)),
		MIME:        "video/webm",
	})
	if cd := recPassDL.Header().Get("Content-Disposition"); !strings.HasPrefix(cd, `attachment; filename="screen.webm"`) {
		t.Fatalf("passthrough download=1 Content-Disposition = %q, want attachment; filename=\"screen.webm\"", cd)
	}

	// End-to-end /api/v1/outbox/{id}/media route for outbox screen.webm with compat=h264&download=1.
	webmClip := generateTestWebVideo(t,
		"-f", "lavfi", "-i", "testsrc=size=160x90:rate=15:duration=1",
		"-c:v", "libvpx-vp9", "-pix_fmt", "yuv420p",
		"-f", "webm",
	)
	v2Root := t.TempDir()
	v2Store, err := sqlite.Open(filepath.Join(v2Root, "v2.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = v2Store.Close() })
	ctx := context.Background()
	nowMS := time.Now().UnixMilli()
	if err := v2Store.UpsertAccount(sqlite.Account{
		AccountID: "signal-primary", BridgeKey: "signal_cli", DisplayName: "Signal",
		Mode: sqlite.AccountModeLive, Enabled: true, ConfigJSON: "{}", CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
	}); err != nil {
		t.Fatal(err)
	}
	if err := v2Store.UpsertConversation(sqlite.Conversation{
		ConversationID: "v2-outbox-conv", AccountID: "signal-primary",
		RemoteConversationID: "signal:outbox-webm", Kind: sqlite.ConversationKindDirect,
		Title: "Outbox", NotificationMode: sqlite.NotificationModeAll, MetadataJSON: "{}",
		CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
	}); err != nil {
		t.Fatal(err)
	}
	v2Blobs, err := blob.New(filepath.Join(v2Root, "blobs"))
	if err != nil {
		t.Fatal(err)
	}
	webmRef, err := v2Blobs.Put(ctx, bytes.NewReader(webmClip), "video/webm", int64(len(webmClip)))
	if err != nil {
		t.Fatal(err)
	}
	outboxRepo, err := sqlite.NewOutboxRepository(v2Store, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := outboxRepo.EnqueueOutgoingMediaMessage(
		ctx,
		sqlite.NewOutboxItem{
			OutboxID:           "outbox-webm-1",
			AccountID:          "signal-primary",
			ConversationID:     "v2-outbox-conv",
			Kind:               sqlite.OutboxKindMedia,
			IdempotencyKey:     "idem-outbox-webm-1",
			PayloadHash:        webmRef.Hash,
			Operation:          "send_media",
			LocalMessageID:     "outbox-webm-msg",
			TransportRequestID: "req-outbox-webm-1",
			ScheduledForMS:     nowMS,
		},
		sqlite.Message{
			MessageID:       "outbox-webm-msg",
			ConversationID:  "v2-outbox-conv",
			AccountID:       "signal-primary",
			RemoteMessageID: "remote-outbox-webm",
			Direction:       sqlite.MessageDirectionOutgoing,
			State:           sqlite.MessageStateActive,
			OccurredAtMS:    nowMS,
		},
		sqlite.OutboxAttachment{
			BlobHash:  webmRef.Hash,
			SizeBytes: webmRef.Size,
			MIME:      "video/webm",
			Filename:  "screen.webm",
		},
	); err != nil {
		t.Fatal(err)
	}
	legacyDL, err := db.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = legacyDL.Close() })
	dlHandler := APIHandlerWithOptions(legacyDL, nil, zerolog.Nop(), nil, APIOptions{
		V2Primary:           true,
		MediaCompatCacheDir: filepath.Join(v2Root, "video-compat"),
		V2:                  &V2Options{V2Store: v2Store, Blobs: v2Blobs},
	})
	recV2 := serveMediaRequest(dlHandler, http.MethodGet, "/api/v1/outbox/outbox-webm-1/media?compat=h264&download=1", nil, nil)
	if recV2.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/outbox/outbox-webm-1/media status = %d, want 200 (body=%s)", recV2.Code, recV2.Body.String())
	}
	if ct := recV2.Header().Get("Content-Type"); ct != "video/mp4" {
		t.Fatalf("outbox route Content-Type = %q, want video/mp4", ct)
	}
	if cd := recV2.Header().Get("Content-Disposition"); !strings.HasPrefix(cd, `attachment; filename="screen.mp4"`) {
		t.Fatalf("outbox route Content-Disposition = %q, want attachment; filename=\"screen.mp4\"", cd)
	}
}

func TestRound8ReviewHardening(t *testing.T) {
	// 1. P2: StoreLegacyRawStreamPinned low-space failure surfaces HTTP 503 with Retry-After: 2.
	spaceDir := filepath.Join(t.TempDir(), "stream-space")
	spaceCache := media.NewVideoCompatCache(spaceDir)
	spaceCache.SetMaxInputBytesForTest(64)
	spaceCache.SetFreeSpaceCheckForTest(100, func(string) (uint64, error) { return 80, nil })
	rec503 := httptest.NewRecorder()
	req503, _ := http.NewRequest(http.MethodGet, "/api/media/m-space-503?compat=auto", nil)
	serveLegacyMediaWithCompat(rec503, req503, spaceCache, &db.Message{
		MessageID: "m-space-503",
		MediaID:   "gm-space-503",
		MimeType:  "video/mp4",
	}, func(ctx context.Context, maxBytes int64, allowOversize bool) (legacyMediaFetchResult, error) {
		return legacyMediaFetchResult{
			data:           []byte("\x00\x00\x00\x18ftypisom\x00\x00\x02\x00isom"),
			oversizeStream: io.NopCloser(bytes.NewReader(bytes.Repeat([]byte("S"), 128))),
			mimeType:       "video/mp4",
		}, nil
	}, nil)
	if rec503.Code != http.StatusServiceUnavailable || rec503.Header().Get("Retry-After") != "2" {
		t.Fatalf("low-space stream cache = status %d Retry-After=%q, want 503 Retry-After=2 (%s)",
			rec503.Code, rec503.Header().Get("Retry-After"), rec503.Body.String())
	}

	// 2. P2: Unlinking held .orig between publish and handler serve still serves from HoldPin clone without re-fetching.
	rawClip := append([]byte("\x00\x00\x00\x18ftypisom\x00\x00\x02\x00isom"), bytes.Repeat([]byte("M"), 64)...)
	rawHash := media.HashBytesSHA256(rawClip)
	unlinkDir := filepath.Join(t.TempDir(), "unlink-held")
	unlinkCache := media.NewVideoCompatCache(unlinkDir)
	unlinkCache.SetMaxInputBytesForTest(64) // > maxInput passthrough via StoreLegacyRawPinned
	if err := os.MkdirAll(unlinkDir, 0o700); err != nil {
		t.Fatal(err)
	}
	origPath := filepath.Join(unlinkDir, rawHash+".orig")
	if err := os.WriteFile(origPath, rawClip, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { beforeLegacyRefServeHook = nil })
	beforeLegacyRefServeHook = func() {
		if err := os.Remove(origPath); err != nil {
			t.Errorf("os.Remove(%s) = %v", origPath, err)
		}
	}
	var unlinkFetchCalls atomic.Int32
	recUnlink := httptest.NewRecorder()
	reqUnlink, _ := http.NewRequest(http.MethodGet, "/api/media/m-unlink-held?compat=auto", nil)
	serveLegacyMediaWithCompat(recUnlink, reqUnlink, unlinkCache, &db.Message{
		MessageID:      "m-unlink-held",
		MediaID:        "signalatt:unlink-held",
		SourcePlatform: "signal",
		MimeType:       "video/mp4",
	}, func(ctx context.Context, maxBytes int64, allowOversize bool) (legacyMediaFetchResult, error) {
		if unlinkFetchCalls.Add(1) > 1 {
			return legacyMediaFetchResult{}, errors.New("signal daemon failed on second RPC")
		}
		return legacyMediaFetchResult{data: rawClip, mimeType: "video/mp4"}, nil
	}, nil)
	beforeLegacyRefServeHook = nil
	if recUnlink.Code != http.StatusOK || !bytes.Equal(recUnlink.Body.Bytes(), rawClip) {
		t.Fatalf("unlinked HoldPin serve = status %d len=%d (body=%q), want 200 len=%d",
			recUnlink.Code, recUnlink.Body.Len(), recUnlink.Body.String(), len(rawClip))
	}
	if unlinkFetchCalls.Load() != 1 {
		t.Fatalf("unlinked HoldPin fetchCalls = %d, want 1", unlinkFetchCalls.Load())
	}

	// 3. P2: Transient fallback serves fresh RawData rather than same-size corrupt .orig and skips StoreLegacyRef.
	hevcMP4 := generateTestWebVideo(t,
		"-f", "lavfi", "-i", "testsrc=size=96x64:rate=15:duration=0.3",
		"-c:v", "libx265", "-pix_fmt", "yuv420p", "-tag:v", "hvc1",
		"-f", "mp4",
	)
	hevcHash := media.HashBytesSHA256(hevcMP4)
	tfDir := filepath.Join(t.TempDir(), "transient-corrupt")
	tfCache := media.NewVideoCompatCache(tfDir)
	if err := os.MkdirAll(tfDir, 0o700); err != nil {
		t.Fatal(err)
	}
	corruptBytes := bytes.Repeat([]byte("Z"), len(hevcMP4))
	if err := os.WriteFile(filepath.Join(tfDir, hevcHash+".orig"), corruptBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	tfMsg := &db.Message{
		MessageID:      "m-transient-corrupt",
		MediaID:        "wa:transient-corrupt",
		SourcePlatform: "whatsapp",
		MimeType:       "video/mp4",
	}
	tfRefKey := legacyCompatRefKey(tfMsg)

	// Force transient transcoder unavailability while serving compat=auto.
	origFFmpegPath, hadFFmpegPath := os.LookupEnv("OPENMESSAGE_FFMPEG_PATH")
	t.Setenv("OPENMESSAGE_FFMPEG_PATH", filepath.Join(t.TempDir(), "missing-ffmpeg"))
	recTF := httptest.NewRecorder()
	reqTF, _ := http.NewRequest(http.MethodGet, "/api/media/m-transient-corrupt?compat=auto", nil)
	serveLegacyMediaWithCompat(recTF, reqTF, tfCache, tfMsg, func(ctx context.Context, maxBytes int64, allowOversize bool) (legacyMediaFetchResult, error) {
		return legacyMediaFetchResult{data: hevcMP4, mimeType: "video/mp4"}, nil
	}, nil)
	if recTF.Code != http.StatusOK || !bytes.Equal(recTF.Body.Bytes(), hevcMP4) {
		t.Fatalf("transient fallback serve = status %d len=%d (corrupt=%v), want 200 fresh bytes",
			recTF.Code, recTF.Body.Len(), bytes.Equal(recTF.Body.Bytes(), corruptBytes))
	}
	if gotCC := recTF.Header().Get("Cache-Control"); gotCC != "no-store" {
		t.Fatalf("transient fallback Cache-Control = %q, want no-store", gotCC)
	}
	if _, hit := tfCache.LookupLegacyRef(tfRefKey, media.VideoCompatAuto); hit {
		t.Fatalf("expected StoreLegacyRef skipped after transient fallback")
	}

	// Restore OPENMESSAGE_FFMPEG_PATH: next request must transcode fresh bytes instead of serving corrupt .orig.
	if hadFFmpegPath {
		t.Setenv("OPENMESSAGE_FFMPEG_PATH", origFFmpegPath)
	} else {
		_ = os.Unsetenv("OPENMESSAGE_FFMPEG_PATH")
	}
	recRecovered := httptest.NewRecorder()
	reqRecovered, _ := http.NewRequest(http.MethodGet, "/api/media/m-transient-corrupt?compat=auto", nil)
	serveLegacyMediaWithCompat(recRecovered, reqRecovered, tfCache, tfMsg, func(ctx context.Context, maxBytes int64, allowOversize bool) (legacyMediaFetchResult, error) {
		return legacyMediaFetchResult{data: hevcMP4, mimeType: "video/mp4"}, nil
	}, nil)
	if recRecovered.Code != http.StatusOK || bytes.Equal(recRecovered.Body.Bytes(), corruptBytes) || bytes.Equal(recRecovered.Body.Bytes(), hevcMP4) {
		t.Fatalf("recovered request = status %d len=%d (corrupt=%v raw=%v), want transcoded H.264",
			recRecovered.Code, recRecovered.Body.Len(),
			bytes.Equal(recRecovered.Body.Bytes(), corruptBytes),
			bytes.Equal(recRecovered.Body.Bytes(), hevcMP4))
	}
}

func TestRound9ColdQuicktimeConversionHeaders(t *testing.T) {
	hevcMOV := generateTestWebVideo(t,
		"-f", "lavfi", "-i", "testsrc=size=96x64:rate=15:duration=0.3",
		"-c:v", "libx265", "-pix_fmt", "yuv420p", "-tag:v", "hvc1",
		"-f", "mov",
	)

	// 1. Cold compat=auto conversion of a video/quicktime source must serve Content-Type: video/mp4.
	coldCache := media.NewVideoCompatCache(filepath.Join(t.TempDir(), "qt-cold"))
	recCold := httptest.NewRecorder()
	reqCold, _ := http.NewRequest(http.MethodGet, "/api/media/m-qt-cold?compat=auto", nil)
	serveLegacyMediaWithCompat(recCold, reqCold, coldCache, &db.Message{
		MessageID:      "m-qt-cold",
		MediaID:        "wa:qt-cold",
		SourcePlatform: "whatsapp",
		MimeType:       "video/quicktime",
	}, func(ctx context.Context, maxBytes int64, allowOversize bool) (legacyMediaFetchResult, error) {
		return legacyMediaFetchResult{data: hevcMOV, mimeType: "video/quicktime"}, nil
	}, nil)
	if recCold.Code != http.StatusOK {
		t.Fatalf("cold quicktime status = %d body=%q, want 200", recCold.Code, recCold.Body.String())
	}
	if gotCT := recCold.Header().Get("Content-Type"); gotCT != "video/mp4" {
		t.Fatalf("cold quicktime Content-Type = %q, want video/mp4", gotCT)
	}
	if bytes.Equal(recCold.Body.Bytes(), hevcMOV) {
		t.Fatal("expected cold quicktime response body to be transcoded MP4, got raw MOV")
	}

	// 2. Cold compat=auto&download=1 conversion of a video/quicktime source must name the download video.mp4.
	dlCache := media.NewVideoCompatCache(filepath.Join(t.TempDir(), "qt-cold-dl"))
	recDL := httptest.NewRecorder()
	reqDL, _ := http.NewRequest(http.MethodGet, "/api/media/m-qt-dl?compat=auto&download=1", nil)
	serveLegacyMediaWithCompat(recDL, reqDL, dlCache, &db.Message{
		MessageID:      "m-qt-dl",
		MediaID:        "wa:qt-dl",
		SourcePlatform: "whatsapp",
		MimeType:       "video/quicktime",
	}, func(ctx context.Context, maxBytes int64, allowOversize bool) (legacyMediaFetchResult, error) {
		return legacyMediaFetchResult{data: hevcMOV, mimeType: "video/quicktime"}, nil
	}, nil)
	if recDL.Code != http.StatusOK {
		t.Fatalf("cold quicktime download status = %d body=%q, want 200", recDL.Code, recDL.Body.String())
	}
	if gotCT := recDL.Header().Get("Content-Type"); gotCT != "video/mp4" {
		t.Fatalf("cold quicktime download Content-Type = %q, want video/mp4", gotCT)
	}
	gotCD := recDL.Header().Get("Content-Disposition")
	if !strings.Contains(gotCD, "attachment") || !strings.Contains(gotCD, `filename="video.mp4"`) {
		t.Fatalf("cold quicktime download Content-Disposition = %q, want attachment with video.mp4", gotCD)
	}
}

func TestRound12TransientFallbackCacheControlNoStore(t *testing.T) {
	hevcMP4 := append([]byte("\x00\x00\x00\x18ftypisom\x00\x00\x02\x00isom"), bytes.Repeat([]byte("M"), 64)...)
	hevcHash := media.HashBytesSHA256(hevcMP4)

	t.Setenv("OPENMESSAGE_FFMPEG_PATH", filepath.Join(t.TempDir(), "missing-ffmpeg"))
	cache := media.NewVideoCompatCache(filepath.Join(t.TempDir(), "tf-no-store"))

	// 1. V2 descriptor auto-mode transient fallback sends Cache-Control: no-store.
	desc := media.Descriptor{
		Ref:         blob.BlobRef{Hash: hevcHash},
		MIME:        "video/mp4",
		Disposition: media.DispositionInline,
		Filename:    "clip.mp4",
		Size:        int64(len(hevcMP4)),
	}
	recDesc := httptest.NewRecorder()
	reqDesc, _ := http.NewRequest(http.MethodGet, "/api/v1/media/clip?compat=auto", nil)
	if err := serveV2DescriptorWithCompat(recDesc, reqDesc, cache, func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(hevcMP4)), nil
	}, desc); err != nil {
		t.Fatalf("serveV2DescriptorWithCompat: %v", err)
	}
	if recDesc.Code != http.StatusOK || !bytes.Equal(recDesc.Body.Bytes(), hevcMP4) {
		t.Fatalf("v2 descriptor transient fallback = status %d len=%d", recDesc.Code, recDesc.Body.Len())
	}
	if gotCC := recDesc.Header().Get("Cache-Control"); gotCC != "no-store" {
		t.Fatalf("v2 descriptor transient fallback Cache-Control = %q, want no-store", gotCC)
	}

	// 2. V2 blob auto-mode transient fallback sends Cache-Control: no-store.
	blobStore, err := blob.New(filepath.Join(t.TempDir(), "blobs"))
	if err != nil {
		t.Fatal(err)
	}
	ref, err := blobStore.Put(context.Background(), bytes.NewReader(hevcMP4), "video/mp4", int64(len(hevcMP4)))
	if err != nil {
		t.Fatal(err)
	}
	recBlob := httptest.NewRecorder()
	reqBlob, _ := http.NewRequest(http.MethodGet, "/api/media/v2blob:"+ref.Hash+"?compat=auto", nil)
	if err := serveBlobWithCompat(recBlob, reqBlob, cache, blobStore, ref.Hash, "clip.mp4", "video/mp4"); err != nil {
		t.Fatalf("serveBlobWithCompat: %v", err)
	}
	if recBlob.Code != http.StatusOK || !bytes.Equal(recBlob.Body.Bytes(), hevcMP4) {
		t.Fatalf("v2 blob transient fallback = status %d len=%d", recBlob.Code, recBlob.Body.Len())
	}
	if gotCC := recBlob.Header().Get("Cache-Control"); gotCC != "no-store" {
		t.Fatalf("v2 blob transient fallback Cache-Control = %q, want no-store", gotCC)
	}
}

func TestCompatAndOrigPinnedMediaOverRealTCP(t *testing.T) {
	hevcMP4 := generateTestWebVideo(t,
		"-f", "lavfi", "-i", "testsrc2=size=384x288:rate=15:duration=3.0",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=3.0",
		"-c:v", "libx265", "-pix_fmt", "yuv420p", "-tag:v", "hvc1",
		"-c:a", "aac", "-b:a", "64k",
		"-f", "mp4",
	)
	h264MP4 := generateTestWebVideo(t,
		"-f", "lavfi", "-i", "testsrc2=size=384x288:rate=15:duration=3.0",
		"-f", "lavfi", "-i", "sine=frequency=523:duration=3.0",
		"-c:v", "libx264", "-profile:v", "high", "-level:v", "4.0", "-pix_fmt", "yuv420p",
		"-c:a", "aac", "-b:a", "64k",
		"-movflags", "+faststart",
		"-f", "mp4",
	)

	cacheDir := filepath.Join(t.TempDir(), "video-compat")
	var (
		compatDownloads atomic.Int32
		origDownloads   atomic.Int32
		cloneDownloads  atomic.Int32
	)
	ts := newTestServerWithOptions(t, APIOptions{
		MediaCompatCacheDir: cacheDir,
		DownloadWhatsAppMedia: func(msg *db.Message) ([]byte, string, error) {
			switch msg.MessageID {
			case "m-tcp-compat":
				compatDownloads.Add(1)
				return hevcMP4, "video/mp4", nil
			case "m-tcp-orig":
				origDownloads.Add(1)
				return h264MP4, "video/mp4", nil
			case "m-tcp-clone":
				cloneDownloads.Add(1)
				return hevcMP4, "video/mp4", nil
			default:
				return nil, "", fmt.Errorf("unexpected message %s", msg.MessageID)
			}
		},
	})
	if err := ts.store.UpsertConversation(&db.Conversation{
		ConversationID: "c-tcp",
		Name:           "TCP Video",
		LastMessageTS:  1,
	}); err != nil {
		t.Fatal(err)
	}
	for _, msg := range []*db.Message{
		{
			MessageID: "m-tcp-compat", ConversationID: "c-tcp", MediaID: "wa:tcp-compat",
			SourcePlatform: "whatsapp", MimeType: "video/mp4", TimestampMS: 1,
		},
		{
			MessageID: "m-tcp-orig", ConversationID: "c-tcp", MediaID: "wa:tcp-orig",
			SourcePlatform: "whatsapp", MimeType: "video/mp4", TimestampMS: 2,
		},
	} {
		if err := ts.store.UpsertMessage(msg); err != nil {
			t.Fatal(err)
		}
	}

	tcpSrv := httptest.NewServer(ts.server.Config.Handler)
	defer tcpSrv.Close()
	client := tcpSrv.Client()

	doTCPGet := func(path string, headers http.Header) (int, http.Header, []byte) {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, tcpSrv.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		for k, vals := range headers {
			for _, v := range vals {
				req.Header.Add(k, v)
			}
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("read body %s: %v", path, err)
		}
		return resp.StatusCode, resp.Header, body
	}
	sha256Hex := func(b []byte) string {
		sum := sha256.Sum256(b)
		return hex.EncodeToString(sum[:])
	}

	// Warm both cached entries (.mp4 compat transcode and .orig passthrough).
	warmCompatStatus, _, warmCompatBody := doTCPGet("/api/media/m-tcp-compat?compat=auto", nil)
	if warmCompatStatus != http.StatusOK {
		t.Fatalf("warm compat status = %d, want 200", warmCompatStatus)
	}
	warmOrigStatus, _, warmOrigBody := doTCPGet("/api/media/m-tcp-orig?compat=auto", nil)
	if warmOrigStatus != http.StatusOK {
		t.Fatalf("warm orig status = %d, want 200", warmOrigStatus)
	}

	compatHash := media.HashBytesSHA256(hevcMP4)
	compatVariantPrefix := media.VariantCacheKey(compatHash, media.VideoCompatAuto, "video/mp4") + "-"
	var compatDiskPath string
	entries, err := os.ReadDir(cacheDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), compatVariantPrefix) && strings.HasSuffix(entry.Name(), ".mp4") {
			compatDiskPath = filepath.Join(cacheDir, entry.Name())
			break
		}
	}
	if compatDiskPath == "" {
		t.Fatalf("expected cached compat MP4 with prefix %q in %s", compatVariantPrefix, cacheDir)
	}
	compatDisk, err := os.ReadFile(compatDiskPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(compatDisk) <= 64<<10 {
		t.Fatalf("cached compat MP4 len = %d, want > 64 KiB so sendfile path is exercised", len(compatDisk))
	}
	if !bytes.Equal(warmCompatBody, compatDisk) {
		t.Fatalf("warm compat body len=%d sha=%s != disk len=%d sha=%s",
			len(warmCompatBody), sha256Hex(warmCompatBody), len(compatDisk), sha256Hex(compatDisk))
	}

	origDiskPath := filepath.Join(cacheDir, media.HashBytesSHA256(h264MP4)+".orig")
	origDisk, err := os.ReadFile(origDiskPath)
	if err != nil {
		t.Fatalf("expected cached .orig file at %s: %v", origDiskPath, err)
	}
	if len(origDisk) <= 64<<10 {
		t.Fatalf("cached .orig MP4 len = %d, want > 64 KiB so sendfile path is exercised", len(origDisk))
	}
	if !bytes.Equal(warmOrigBody, origDisk) {
		t.Fatalf("warm orig body len=%d sha=%s != disk len=%d sha=%s",
			len(warmOrigBody), sha256Hex(warmOrigBody), len(origDisk), sha256Hex(origDisk))
	}

	verifyCachedTCP := func(label, urlPath string, wantDisk []byte) {
		t.Helper()
		wantSHA := sha256Hex(wantDisk)

		// 1. Full 200 GET from warm PinnedMediaFile cache over real TCP.
		code, _, body := doTCPGet(urlPath, nil)
		if code != http.StatusOK {
			t.Fatalf("%s full GET status = %d, want 200", label, code)
		}
		if sha256Hex(body) != wantSHA || !bytes.Equal(body, wantDisk) {
			t.Fatalf("%s full GET mismatch: len=%d sha=%s, want len=%d sha=%s",
				label, len(body), sha256Hex(body), len(wantDisk), wantSHA)
		}

		// 2. Range: bytes=0- (full file 206 over TCP).
		code, hdr, body := doTCPGet(urlPath, http.Header{"Range": {"bytes=0-"}})
		if code != http.StatusPartialContent {
			t.Fatalf("%s bytes=0- status = %d, want 206", label, code)
		}
		wantCR := fmt.Sprintf("bytes 0-%d/%d", len(wantDisk)-1, len(wantDisk))
		if gotCR := hdr.Get("Content-Range"); gotCR != wantCR {
			t.Fatalf("%s bytes=0- Content-Range = %q, want %q", label, gotCR, wantCR)
		}
		if sha256Hex(body) != wantSHA || !bytes.Equal(body, wantDisk) {
			t.Fatalf("%s bytes=0- mismatch: len=%d sha=%s, want len=%d sha=%s",
				label, len(body), sha256Hex(body), len(wantDisk), wantSHA)
		}

		// 3. Non-zero offset Range >512 bytes (exercises sniffLen=512 + remaining body).
		rangeCases := []struct {
			header string
			start  int
			end    int // inclusive
		}{
			{header: "bytes=1024-4095", start: 1024, end: 4095},
			{header: "bytes=32768-65535", start: 32768, end: 65535},
			{header: "bytes=1024-", start: 1024, end: len(wantDisk) - 1},
		}
		for _, rc := range rangeCases {
			code, hdr, body := doTCPGet(urlPath, http.Header{"Range": {rc.header}})
			if code != http.StatusPartialContent {
				t.Fatalf("%s Range %s status = %d, want 206", label, rc.header, code)
			}
			wantCR := fmt.Sprintf("bytes %d-%d/%d", rc.start, rc.end, len(wantDisk))
			if gotCR := hdr.Get("Content-Range"); gotCR != wantCR {
				t.Fatalf("%s Range %s Content-Range = %q, want %q", label, rc.header, gotCR, wantCR)
			}
			wantSlice := wantDisk[rc.start : rc.end+1]
			if sha256Hex(body) != sha256Hex(wantSlice) || !bytes.Equal(body, wantSlice) {
				t.Fatalf("%s Range %s mismatch: len=%d sha=%s, want len=%d sha=%s (restarted_at_0=%v)",
					label, rc.header, len(body), sha256Hex(body), len(wantSlice), sha256Hex(wantSlice),
					len(body) > 512 && bytes.HasPrefix(body[512:], wantDisk[:64]))
			}
		}

		// 4. Concurrent TCP requests hitting cached PinnedMediaFile handles.
		const workers = 8
		var wg sync.WaitGroup
		errs := make(chan error, workers)
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				if idx%2 == 0 {
					c, _, b := doTCPGet(urlPath, nil)
					if c != http.StatusOK || sha256Hex(b) != wantSHA || !bytes.Equal(b, wantDisk) {
						errs <- fmt.Errorf("%s concurrent full[%d]: status=%d len=%d sha=%s want=%s",
							label, idx, c, len(b), sha256Hex(b), wantSHA)
					}
					return
				}
				start := 1024 + idx*512
				end := start + 4095
				rng := fmt.Sprintf("bytes=%d-%d", start, end)
				c, _, b := doTCPGet(urlPath, http.Header{"Range": {rng}})
				wantSlice := wantDisk[start : end+1]
				if c != http.StatusPartialContent || !bytes.Equal(b, wantSlice) {
					errs <- fmt.Errorf("%s concurrent range[%d] (%s): status=%d len=%d want=%d",
						label, idx, rng, c, len(b), len(wantSlice))
				}
			}(i)
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatal(err)
		}
	}

	verifyCachedTCP("compat-mp4", "/api/media/m-tcp-compat?compat=auto", compatDisk)
	verifyCachedTCP("orig-mp4", "/api/media/m-tcp-orig?compat=auto", origDisk)

	if compatDownloads.Load() != 1 {
		t.Fatalf("compatDownloads = %d, want 1", compatDownloads.Load())
	}
	if origDownloads.Load() != 1 {
		t.Fatalf("origDownloads = %d, want 1", origDownloads.Load())
	}

	// Verify concurrent coalesced CloneHoldPin() handles over real TCP while
	// HoldPin is active across DoLegacyRef callers.
	if err := ts.store.UpsertMessage(&db.Message{
		MessageID: "m-tcp-clone", ConversationID: "c-tcp", MediaID: "wa:tcp-clone",
		SourcePlatform: "whatsapp", MimeType: "video/mp4", TimestampMS: 3,
	}); err != nil {
		t.Fatal(err)
	}
	const cloneWorkers = 6
	var cloneReady atomic.Int32
	cloneGate := make(chan struct{})
	t.Cleanup(func() { beforeLegacyRefServeHook = nil })
	beforeLegacyRefServeHook = func() {
		if cloneReady.Add(1) == cloneWorkers {
			close(cloneGate)
		}
		select {
		case <-cloneGate:
		case <-time.After(10 * time.Second):
		}
	}
	var cloneWG sync.WaitGroup
	cloneErrs := make(chan error, cloneWorkers)
	wantCompatSHA := sha256Hex(compatDisk)
	for i := 0; i < cloneWorkers; i++ {
		cloneWG.Add(1)
		go func(idx int) {
			defer cloneWG.Done()
			if idx%2 == 0 {
				c, _, b := doTCPGet("/api/media/m-tcp-clone?compat=auto", nil)
				if c != http.StatusOK || sha256Hex(b) != wantCompatSHA || !bytes.Equal(b, compatDisk) {
					cloneErrs <- fmt.Errorf("clone full[%d]: status=%d len=%d sha=%s want=%s",
						idx, c, len(b), sha256Hex(b), wantCompatSHA)
				}
				return
			}
			c, _, b := doTCPGet("/api/media/m-tcp-clone?compat=auto", http.Header{"Range": {"bytes=1024-4095"}})
			wantSlice := compatDisk[1024:4096]
			if c != http.StatusPartialContent || !bytes.Equal(b, wantSlice) {
				cloneErrs <- fmt.Errorf("clone range[%d]: status=%d len=%d want=%d",
					idx, c, len(b), len(wantSlice))
			}
		}(i)
	}
	cloneWG.Wait()
	beforeLegacyRefServeHook = nil
	close(cloneErrs)
	for err := range cloneErrs {
		t.Fatal(err)
	}
	if cloneDownloads.Load() != 1 {
		t.Fatalf("cloneDownloads = %d, want 1", cloneDownloads.Load())
	}
}

var _ = media.VideoCompatAuto
