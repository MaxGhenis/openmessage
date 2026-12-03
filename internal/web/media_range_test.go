package web

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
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

func assertMediaSecurityHeaders(t *testing.T, header http.Header, wantCacheControl, wantContentType, wantDispPrefix string) {
	t.Helper()
	if got := header.Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("X-Content-Type-Options = %q, want nosniff", got)
	}
	if got := header.Get("Content-Security-Policy"); got != "sandbox; default-src 'none'" {
		t.Errorf("Content-Security-Policy = %q, want sandbox; default-src 'none'", got)
	}
	if got := header.Get("Cross-Origin-Resource-Policy"); got != "same-origin" {
		t.Errorf("Cross-Origin-Resource-Policy = %q, want same-origin", got)
	}
	if wantCacheControl != "" {
		if got := header.Get("Cache-Control"); got != wantCacheControl {
			t.Errorf("Cache-Control = %q, want %q", got, wantCacheControl)
		}
	}
	if wantContentType != "" {
		if got := header.Get("Content-Type"); got != wantContentType {
			t.Errorf("Content-Type = %q, want %q", got, wantContentType)
		}
	}
	if wantDispPrefix != "" {
		if got := header.Get("Content-Disposition"); !strings.HasPrefix(got, wantDispPrefix) {
			t.Errorf("Content-Disposition = %q, want prefix %q", got, wantDispPrefix)
		}
	}
}

func TestLegacyMediaRangeRequests(t *testing.T) {
	payload := []byte("\x00\x00\x00\x18ftypmp42\x00\x00\x00\x00mp42isom0123456789abcdef")
	ts := newTestServerWithOptions(t, APIOptions{
		DownloadWhatsAppMedia: func(msg *db.Message) ([]byte, string, error) {
			return payload, "video/mp4", nil
		},
	})
	if err := ts.store.UpsertConversation(&db.Conversation{ConversationID: "c1", Name: "A", LastMessageTS: 1}); err != nil {
		t.Fatal(err)
	}
	if err := ts.store.UpsertMessage(&db.Message{
		MessageID: "m-video", ConversationID: "c1", MediaID: "wa:vid",
		SourcePlatform: "whatsapp", MimeType: "video/mp4", TimestampMS: 1,
	}); err != nil {
		t.Fatal(err)
	}

	full := serveMediaRequest(ts.server.Config.Handler, http.MethodGet, "/api/media/m-video", nil, nil)
	if full.Code != http.StatusOK {
		t.Fatalf("GET status = %d, want 200; body=%s", full.Code, full.Body.String())
	}
	if got := full.Header().Get("Accept-Ranges"); got != "bytes" {
		t.Fatalf("Accept-Ranges = %q, want bytes", got)
	}
	if !bytes.Equal(full.Body.Bytes(), payload) {
		t.Fatalf("full body mismatch")
	}
	assertMediaSecurityHeaders(t, full.Header(), "private, max-age=86400", "video/mp4", "inline;")

	head := serveMediaRequest(ts.server.Config.Handler, http.MethodHead, "/api/media/m-video", nil, nil)
	if head.Code != http.StatusOK || head.Body.Len() != 0 {
		t.Fatalf("HEAD = %d len=%d, want 200 and empty body", head.Code, head.Body.Len())
	}
	if got := head.Header().Get("Accept-Ranges"); got != "bytes" {
		t.Fatalf("HEAD Accept-Ranges = %q, want bytes", got)
	}
	assertMediaSecurityHeaders(t, head.Header(), "private, max-age=86400", "video/mp4", "inline;")

	cases := []struct {
		name           string
		rangeHeader    string
		wantCode       int
		wantRange      string
		wantBody       []byte
		wantType       string
		wantDispPrefix string
	}{
		{
			name:           "initial slice",
			rangeHeader:    "bytes=0-11",
			wantCode:       http.StatusPartialContent,
			wantRange:      "bytes 0-11/40",
			wantBody:       payload[0:12],
			wantType:       "video/mp4",
			wantDispPrefix: "inline;",
		},
		{
			name:           "middle slice",
			rangeHeader:    "bytes=12-23",
			wantCode:       http.StatusPartialContent,
			wantRange:      "bytes 12-23/40",
			wantBody:       payload[12:24],
			wantType:       "video/mp4",
			wantDispPrefix: "inline;",
		},
		{
			name:           "open ended",
			rangeHeader:    "bytes=24-",
			wantCode:       http.StatusPartialContent,
			wantRange:      "bytes 24-39/40",
			wantBody:       payload[24:],
			wantType:       "video/mp4",
			wantDispPrefix: "inline;",
		},
		{
			name:           "suffix",
			rangeHeader:    "bytes=-6",
			wantCode:       http.StatusPartialContent,
			wantRange:      "bytes 34-39/40",
			wantBody:       payload[34:],
			wantType:       "video/mp4",
			wantDispPrefix: "inline;",
		},
		{
			name:        "unsatisfiable",
			rangeHeader: "bytes=100-200",
			wantCode:    http.StatusRequestedRangeNotSatisfiable,
			wantRange:   "bytes */40",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := serveMediaRequest(ts.server.Config.Handler, http.MethodGet, "/api/media/m-video", nil, http.Header{"Range": {tc.rangeHeader}})
			if rec.Code != tc.wantCode {
				t.Fatalf("status = %d, want %d; body=%s", rec.Code, tc.wantCode, rec.Body.String())
			}
			if got := rec.Header().Get("Content-Range"); got != tc.wantRange {
				t.Fatalf("Content-Range = %q, want %q", got, tc.wantRange)
			}
			if tc.wantCode == http.StatusPartialContent {
				if !bytes.Equal(rec.Body.Bytes(), tc.wantBody) {
					t.Fatalf("body = %q, want %q", rec.Body.Bytes(), tc.wantBody)
				}
				if got := rec.Header().Get("Accept-Ranges"); got != "bytes" {
					t.Errorf("Accept-Ranges = %q, want bytes", got)
				}
				assertMediaSecurityHeaders(t, rec.Header(), "private, max-age=86400", tc.wantType, tc.wantDispPrefix)
			} else {
				assertMediaSecurityHeaders(t, rec.Header(), "", tc.wantType, tc.wantDispPrefix)
			}
		})
	}
}

func TestSpoofedMediaRangeStaysInert(t *testing.T) {
	html := []byte("<html><body><script>alert(1)</script></body></html>")
	ts := newTestServerWithOptions(t, APIOptions{
		DownloadWhatsAppMedia: func(msg *db.Message) ([]byte, string, error) {
			return html, "image/png", nil
		},
	})
	if err := ts.store.UpsertConversation(&db.Conversation{ConversationID: "c1", Name: "A", LastMessageTS: 1}); err != nil {
		t.Fatal(err)
	}
	if err := ts.store.UpsertMessage(&db.Message{
		MessageID: "m-spoof", ConversationID: "c1", MediaID: "wa:spoof",
		SourcePlatform: "whatsapp", MimeType: "image/png", TimestampMS: 1,
	}); err != nil {
		t.Fatal(err)
	}

	rec := serveMediaRequest(ts.server.Config.Handler, http.MethodGet, "/api/media/m-spoof", nil, http.Header{"Range": {"bytes=6-25"}})
	if rec.Code != http.StatusPartialContent {
		t.Fatalf("status = %d, want 206", rec.Code)
	}
	if !bytes.Equal(rec.Body.Bytes(), html[6:26]) {
		t.Fatalf("body = %q, want %q", rec.Body.Bytes(), html[6:26])
	}
	assertMediaSecurityHeaders(t, rec.Header(), "private, max-age=86400", "application/octet-stream", "attachment;")
}

func TestV2MediaRangeAndConditionalRequests(t *testing.T) {
	payload := []byte("\x00\x00\x00\x18ftypmp42\x00\x00\x00\x00mp42isom-video-payload-bytes")
	ctx := context.Background()
	v2, err := sqlite.Open(filepath.Join(t.TempDir(), "v2.sqlite3"))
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
		Title: "Sam Example", NotificationMode: sqlite.NotificationModeAll, MetadataJSON: "{}",
		CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
	}); err != nil {
		t.Fatal(err)
	}
	messages, err := sqlite.NewMessageRepository(v2, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	size := int64(len(payload))
	if err := messages.ImportMessage(ctx, sqlite.MessageProjection{
		Message: sqlite.Message{
			MessageID: "v2-video-msg", ConversationID: "v2-conv", AccountID: "signal-primary",
			RemoteMessageID: "remote-v2-video", Direction: sqlite.MessageDirectionIncoming,
			State: sqlite.MessageStateActive, OccurredAtMS: nowMS,
		},
		Attachments: []sqlite.MessageAttachment{{
			Ordinal: 0, RemoteID: "clip.mp4", Filename: "clip.mp4", MIME: "video/mp4", SizeBytes: &size,
		}},
	}); err != nil {
		t.Fatal(err)
	}
	blobs, err := blob.New(filepath.Join(t.TempDir(), "blobs"))
	if err != nil {
		t.Fatal(err)
	}
	mediaService, err := media.NewService(v2, &downloadOnlyRegistry{
		accountID: "signal-primary",
		download: mediaDownloaderFunc(func(context.Context, string, bridge.MediaRef) (bridge.MediaStream, error) {
			return bridge.MediaStream{
				ReadCloser: io.NopCloser(bytes.NewReader(payload)),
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
		V2Primary: true,
		V2:        &V2Options{V2Store: v2, Media: mediaService, Blobs: blobs},
	})

	for _, path := range []string{"/api/media/v2-video-msg", "/api/media/v2msg:v2-video-msg:0", "/api/v1/messages/v2-video-msg/attachments/0"} {
		full := serveMediaRequest(handler, http.MethodGet, path, nil, nil)
		if full.Code != http.StatusOK {
			t.Fatalf("GET %s = %d %s", path, full.Code, full.Body.String())
		}
		if got := full.Header().Get("Accept-Ranges"); got != "bytes" {
			t.Fatalf("GET %s Accept-Ranges = %q, want bytes", path, got)
		}
		etag := full.Header().Get("ETag")
		if etag == "" || full.Header().Get(importSHA256Header) == "" {
			t.Fatalf("GET %s missing ETag/SHA256 headers", path)
		}
		assertMediaSecurityHeaders(t, full.Header(), "private, no-cache", "video/mp4", "inline;")

		partial := serveMediaRequest(handler, http.MethodGet, path, nil, http.Header{"Range": {"bytes=4-15"}})
		if partial.Code != http.StatusPartialContent {
			t.Fatalf("Range GET %s = %d, want 206; body=%s", path, partial.Code, partial.Body.String())
		}
		if got := partial.Header().Get("Content-Range"); got != "bytes 4-15/44" {
			t.Fatalf("Range GET %s Content-Range = %q, want bytes 4-15/44", path, got)
		}
		if !bytes.Equal(partial.Body.Bytes(), payload[4:16]) {
			t.Fatalf("Range GET %s body mismatch", path)
		}
		if partial.Header().Get("ETag") != etag {
			t.Fatalf("Range GET %s ETag = %q, want %q", path, partial.Header().Get("ETag"), etag)
		}
		assertMediaSecurityHeaders(t, partial.Header(), "private, no-cache", "video/mp4", "inline;")

		ifRangeMatch := serveMediaRequest(handler, http.MethodGet, path, nil, http.Header{
			"Range":    {"bytes=0-7"},
			"If-Range": {etag},
		})
		if ifRangeMatch.Code != http.StatusPartialContent || !bytes.Equal(ifRangeMatch.Body.Bytes(), payload[:8]) {
			t.Fatalf("If-Range matching %s = %d len=%d, want 206 len=8", path, ifRangeMatch.Code, ifRangeMatch.Body.Len())
		}

		ifRangeMismatch := serveMediaRequest(handler, http.MethodGet, path, nil, http.Header{
			"Range":    {"bytes=0-7"},
			"If-Range": {`"stale"`},
		})
		if ifRangeMismatch.Code != http.StatusOK || !bytes.Equal(ifRangeMismatch.Body.Bytes(), payload) {
			t.Fatalf("If-Range mismatch %s = %d len=%d, want 200 full body", path, ifRangeMismatch.Code, ifRangeMismatch.Body.Len())
		}

		notModified := serveMediaRequest(handler, http.MethodGet, path, nil, http.Header{
			"If-None-Match": {etag},
			"Range":         {"bytes=0-7"},
		})
		if notModified.Code != http.StatusNotModified || notModified.Body.Len() != 0 {
			t.Fatalf("If-None-Match + Range %s = %d len=%d, want 304 empty", path, notModified.Code, notModified.Body.Len())
		}

		invalidRange := serveMediaRequest(handler, http.MethodGet, path, nil, http.Header{"Range": {"bytes=500-600"}})
		if invalidRange.Code != http.StatusRequestedRangeNotSatisfiable {
			t.Fatalf("416 GET %s = %d, want 416", path, invalidRange.Code)
		}
		if got := invalidRange.Header().Get("Content-Range"); got != "bytes */44" {
			t.Fatalf("416 GET %s Content-Range = %q, want bytes */44", path, got)
		}
	}

	// Verify v2blob: path on legacy handler also supports Range via writeMediaReaderResponse.
	ref, err := blobs.Put(ctx, bytes.NewReader(payload), "video/mp4", int64(len(payload)))
	if err != nil {
		t.Fatal(err)
	}
	if err := legacy.UpsertConversation(&db.Conversation{ConversationID: "c-blob", Name: "Blob", LastMessageTS: 1}); err != nil {
		t.Fatal(err)
	}
	if err := legacy.UpsertMessage(&db.Message{
		MessageID: "m-v2blob", ConversationID: "c-blob", MediaID: "v2blob:" + ref.Hash,
		MimeType: "video/mp4", TimestampMS: 1,
	}); err != nil {
		t.Fatal(err)
	}
	legacyHandler := APIHandlerWithOptions(legacy, nil, zerolog.Nop(), nil, APIOptions{
		V2: &V2Options{Blobs: blobs},
	})
	blobRange := serveMediaRequest(legacyHandler, http.MethodGet, "/api/media/m-v2blob", nil, http.Header{"Range": {"bytes=4-15"}})
	if blobRange.Code != http.StatusPartialContent || !bytes.Equal(blobRange.Body.Bytes(), payload[4:16]) {
		t.Fatalf("v2blob Range GET = %d len=%d, want 206 matching slice", blobRange.Code, blobRange.Body.Len())
	}
	assertMediaSecurityHeaders(t, blobRange.Header(), "private, max-age=86400", "video/mp4", "inline;")

	// Verify non-seekable reader fallback in writeDescriptorMediaResponse still serves bytes cleanly.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/api/media/v2-video-msg", nil)
	writeDescriptorMediaResponse(rec, req, io.NopCloser(bytes.NewReader(payload)), media.Descriptor{
		MIME:        "video/mp4",
		Filename:    "clip.mp4",
		Disposition: media.DispositionInline,
		Size:        int64(len(payload)),
	})
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), payload) {
		t.Fatalf("non-seekable fallback = %d len=%d, want 200 full body", rec.Code, rec.Body.Len())
	}
	assertMediaSecurityHeaders(t, rec.Header(), "private, no-cache", "video/mp4", "inline;")
}
