package web

import (
	"bytes"
	"context"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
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

	// Verify CRLF / malformed sender MIME is sanitized before reaching single
	// or multipart/byteranges sub-headers.
	mp4 := []byte("\x00\x00\x00\x18ftypmp42\x00\x00\x00\x00mp42isom-video-payload-bytes")
	tsInject := newTestServerWithOptions(t, APIOptions{
		DownloadWhatsAppMedia: func(msg *db.Message) ([]byte, string, error) {
			return mp4, "video/mp4\r\nX-Evil: injected", nil
		},
	})
	if err := tsInject.store.UpsertConversation(&db.Conversation{ConversationID: "c1", Name: "A", LastMessageTS: 1}); err != nil {
		t.Fatal(err)
	}
	if err := tsInject.store.UpsertMessage(&db.Message{
		MessageID: "m-crlf", ConversationID: "c1", MediaID: "wa:crlf",
		SourcePlatform: "whatsapp", MimeType: "video/mp4\r\nX-Evil: injected", TimestampMS: 1,
	}); err != nil {
		t.Fatal(err)
	}
	multi := serveMediaRequest(tsInject.server.Config.Handler, http.MethodGet, "/api/media/m-crlf", nil, http.Header{"Range": {"bytes=0-3, 8-11"}})
	if multi.Code != http.StatusPartialContent {
		t.Fatalf("CRLF multi-range status = %d body=%s, want 206", multi.Code, multi.Body.String())
	}
	if got := multi.Header().Get("X-Evil"); got != "" {
		t.Fatalf("injected outer header X-Evil = %q, want empty", got)
	}
	mediaType, params, err := mime.ParseMediaType(multi.Header().Get("Content-Type"))
	if err != nil || mediaType != "multipart/byteranges" || params["boundary"] == "" {
		t.Fatalf("Content-Type = %q (err=%v), want multipart/byteranges with boundary", multi.Header().Get("Content-Type"), err)
	}
	mr := multipart.NewReader(bytes.NewReader(multi.Body.Bytes()), params["boundary"])
	var gotSlices [][]byte
	for {
		part, partErr := mr.NextPart()
		if partErr == io.EOF {
			break
		}
		if partErr != nil {
			t.Fatalf("NextPart error: %v", partErr)
		}
		if got := part.Header.Get("X-Evil"); got != "" {
			t.Fatalf("injected multipart part header X-Evil = %q, want empty", got)
		}
		if got := part.Header.Get("Content-Type"); got != "application/octet-stream" {
			t.Fatalf("multipart part Content-Type = %q, want application/octet-stream", got)
		}
		partBody, readErr := io.ReadAll(part)
		_ = part.Close()
		if readErr != nil {
			t.Fatalf("read multipart part: %v", readErr)
		}
		gotSlices = append(gotSlices, partBody)
	}
	if len(gotSlices) != 2 || !bytes.Equal(gotSlices[0], mp4[0:4]) || !bytes.Equal(gotSlices[1], mp4[8:12]) {
		t.Fatalf("multipart parts = %q, want [%q, %q]", gotSlices, mp4[0:4], mp4[8:12])
	}

	// Verify shared setMediaSecurityHeaders boundary sanitizes even an unvalidated Descriptor.MIME.
	descRec := httptest.NewRecorder()
	descReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/api/media/crafted", nil)
	descReq.Header.Set("Range", "bytes=0-3, 8-11")
	writeDescriptorMediaResponse(descRec, descReq, bytes.NewReader(mp4), media.Descriptor{
		MIME:        "video/mp4\r\nEvil: 1",
		Filename:    "clip.mp4",
		Disposition: media.DispositionInline,
		Size:        int64(len(mp4)),
	})
	if descRec.Code != http.StatusPartialContent {
		t.Fatalf("crafted descriptor multi-range status = %d, want 206", descRec.Code)
	}
	_, descParams, err := mime.ParseMediaType(descRec.Header().Get("Content-Type"))
	if err != nil || descParams["boundary"] == "" {
		t.Fatalf("crafted descriptor Content-Type = %q, err=%v", descRec.Header().Get("Content-Type"), err)
	}
	descReader := multipart.NewReader(bytes.NewReader(descRec.Body.Bytes()), descParams["boundary"])
	for {
		part, partErr := descReader.NextPart()
		if partErr == io.EOF {
			break
		}
		if partErr != nil {
			t.Fatalf("crafted descriptor NextPart: %v", partErr)
		}
		if got := part.Header.Get("Evil"); got != "" {
			t.Fatalf("crafted descriptor injected header Evil = %q", got)
		}
		if got := part.Header.Get("Content-Type"); got != "application/octet-stream" {
			t.Fatalf("crafted descriptor part Content-Type = %q, want application/octet-stream", got)
		}
		_ = part.Close()
	}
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

		head := serveMediaRequest(handler, http.MethodHead, path, nil, nil)
		if head.Code != http.StatusOK || head.Body.Len() != 0 {
			t.Fatalf("HEAD %s = %d len=%d, want 200 empty", path, head.Code, head.Body.Len())
		}
		if got := head.Header().Get("Accept-Ranges"); got != "bytes" {
			t.Fatalf("HEAD %s Accept-Ranges = %q, want bytes", path, got)
		}
		if got := head.Header().Get("Content-Length"); got != "44" {
			t.Fatalf("HEAD %s Content-Length = %q, want 44", path, got)
		}
		assertMediaSecurityHeaders(t, head.Header(), "private, no-cache", "video/mp4", "inline;")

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
		if got := notModified.Header().Get("Content-Type"); got != "" {
			t.Fatalf("304 Content-Type %s = %q, want empty", path, got)
		}

		precondFailed := serveMediaRequest(handler, http.MethodGet, path, nil, http.Header{
			"If-Match":      {`"wrong"`},
			"If-None-Match": {etag},
		})
		if precondFailed.Code != http.StatusPreconditionFailed {
			t.Fatalf("If-Match mismatch + If-None-Match %s = %d, want 412", path, precondFailed.Code)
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
	wantBlobETag := `"` + ref.Hash + `"`
	if got := blobRange.Header().Get("ETag"); got != wantBlobETag {
		t.Fatalf("v2blob ETag = %q, want %q", got, wantBlobETag)
	}
	if got := blobRange.Header().Get(importSHA256Header); got != ref.Hash {
		t.Fatalf("v2blob %s = %q, want %q", importSHA256Header, got, ref.Hash)
	}
	blob304 := serveMediaRequest(legacyHandler, http.MethodGet, "/api/media/m-v2blob", nil, http.Header{"If-None-Match": {wantBlobETag}})
	if blob304.Code != http.StatusNotModified {
		t.Fatalf("v2blob If-None-Match = %d, want 304", blob304.Code)
	}
	blobIfRangeHit := serveMediaRequest(legacyHandler, http.MethodGet, "/api/media/m-v2blob", nil, http.Header{
		"Range":    {"bytes=4-15"},
		"If-Range": {wantBlobETag},
	})
	if blobIfRangeHit.Code != http.StatusPartialContent || !bytes.Equal(blobIfRangeHit.Body.Bytes(), payload[4:16]) {
		t.Fatalf("v2blob matching If-Range = %d len=%d, want 206", blobIfRangeHit.Code, blobIfRangeHit.Body.Len())
	}
	blobIfRangeMiss := serveMediaRequest(legacyHandler, http.MethodGet, "/api/media/m-v2blob", nil, http.Header{
		"Range":    {"bytes=4-15"},
		"If-Range": {`"stale"`},
	})
	if blobIfRangeMiss.Code != http.StatusOK || !bytes.Equal(blobIfRangeMiss.Body.Bytes(), payload) {
		t.Fatalf("v2blob stale If-Range = %d len=%d, want 200 full body", blobIfRangeMiss.Code, blobIfRangeMiss.Body.Len())
	}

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
	if got := rec.Header().Get("Accept-Ranges"); got != "none" {
		t.Fatalf("non-seekable fallback Accept-Ranges = %q, want none", got)
	}
	assertMediaSecurityHeaders(t, rec.Header(), "private, no-cache", "video/mp4", "inline;")

	rec304 := httptest.NewRecorder()
	req304 := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/api/media/v2-video-msg", nil)
	req304.Header.Set("If-None-Match", `"abc123"`)
	writeDescriptorMediaResponse(rec304, req304, io.NopCloser(bytes.NewReader(payload)), media.Descriptor{
		MIME:        "video/mp4",
		Filename:    "clip.mp4",
		Disposition: media.DispositionInline,
		Size:        int64(len(payload)),
		Ref:         blob.BlobRef{Hash: "abc123"},
	})
	if rec304.Code != http.StatusNotModified || rec304.Header().Get("Content-Type") != "" {
		t.Fatalf("non-seekable 304 = %d ct=%q, want 304 and empty Content-Type", rec304.Code, rec304.Header().Get("Content-Type"))
	}
}

func TestV2MediaSingleflightCallerCancelDoesNotFailPeer(t *testing.T) {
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
			MessageID: "v2-video-sf", ConversationID: "v2-conv", AccountID: "signal-primary",
			RemoteMessageID: "remote-v2-video-sf", Direction: sqlite.MessageDirectionIncoming,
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
	entered := make(chan struct{})
	release := make(chan struct{})
	var downloadCalls atomic.Int32
	mediaService, err := media.NewService(v2, &downloadOnlyRegistry{
		accountID: "signal-primary",
		download: mediaDownloaderFunc(func(dlCtx context.Context, _ string, _ bridge.MediaRef) (bridge.MediaStream, error) {
			downloadCalls.Add(1)
			close(entered)
			select {
			case <-dlCtx.Done():
				return bridge.MediaStream{}, dlCtx.Err()
			case <-release:
				return bridge.MediaStream{
					ReadCloser: io.NopCloser(bytes.NewReader(payload)),
					MIME:       "video/mp4",
					Filename:   "clip.mp4",
				}, nil
			}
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

	req1Ctx, cancel1 := context.WithCancel(context.Background())
	req1 := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/api/media/v2-video-sf", nil).WithContext(req1Ctx)
	req1.Header.Set("Range", "bytes=0-")
	res1Ch := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req1)
		res1Ch <- rec
	}()

	<-entered
	req2 := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/api/media/v2-video-sf", nil)
	req2.Header.Set("Range", "bytes=4-15")
	res2Ch := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req2)
		res2Ch <- rec
	}()

	// Deterministically wait until both callers have entered DoChan's select
	// inside Service.Resolve before canceling req1 while the download is still blocked.
	deadline := time.Now().Add(5 * time.Second)
	stackBuf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(stackBuf, true)
		waiting := 0
		for _, block := range strings.Split(string(stackBuf[:n]), "\n\n") {
			lines := strings.SplitN(block, "\n", 3)
			if len(lines) >= 2 && strings.Contains(lines[0], "[select]") && strings.Contains(lines[1], "(*Service).Resolve(") {
				waiting++
			}
		}
		if waiting >= 2 {
			break
		}
		if time.Now().After(deadline) {
			close(release)
			t.Fatalf("timed out waiting for callers in Service.Resolve select; stacks:\n%s", string(stackBuf[:n]))
		}
		runtime.Gosched()
	}
	cancel1()
	var res1 *httptest.ResponseRecorder
	select {
	case res1 = <-res1Ch:
	case <-time.After(2 * time.Second):
		close(release)
		t.Fatal("canceled request 1 stayed blocked on singleflight download")
	}
	close(release)

	res2 := <-res2Ch
	if res1.Code != 499 {
		t.Fatalf("canceled request 1 status = %d, want 499; body=%s", res1.Code, res1.Body.String())
	}
	if res2.Code != http.StatusPartialContent || !bytes.Equal(res2.Body.Bytes(), payload[4:16]) {
		t.Fatalf("peer request 2 after request 1 cancel: status=%d body=%q; req1 status=%d", res2.Code, res2.Body.String(), res1.Code)
	}
	if got := downloadCalls.Load(); got != 1 {
		t.Fatalf("DownloadMedia calls = %d, want 1 (singleflight coalesced)", got)
	}
	attachments, err := sqlite.NewMessageAttachmentRepository(v2, time.Now)
	if err != nil {
		t.Fatalf("NewMessageAttachmentRepository: %v", err)
	}
	row, err := attachments.GetForDownload(ctx, "v2-video-sf", 0)
	if err != nil {
		t.Fatalf("GetForDownload: %v", err)
	}
	if row.LastError != nil {
		t.Fatalf("unexpected last_error after peer succeeded: %q", *row.LastError)
	}
}

func TestMediaRangeEdgeCasesAndOutbox(t *testing.T) {
	payload := []byte("\x00\x00\x00\x18ftypmp42\x00\x00\x00\x00mp42isom0123456789abcdef")

	t.Run("zero-byte media and malformed/multi ranges", func(t *testing.T) {
		var body []byte
		ts := newTestServerWithOptions(t, APIOptions{
			DownloadWhatsAppMedia: func(msg *db.Message) ([]byte, string, error) {
				return body, "video/mp4", nil
			},
		})
		if err := ts.store.UpsertConversation(&db.Conversation{ConversationID: "c1", Name: "A", LastMessageTS: 1}); err != nil {
			t.Fatal(err)
		}
		if err := ts.store.UpsertMessage(&db.Message{
			MessageID: "m-edge", ConversationID: "c1", MediaID: "wa:edge",
			SourcePlatform: "whatsapp", MimeType: "video/mp4", TimestampMS: 1,
		}); err != nil {
			t.Fatal(err)
		}

		// 0-byte media
		body = []byte{}
		emptyFull := serveMediaRequest(ts.server.Config.Handler, http.MethodGet, "/api/media/m-edge", nil, nil)
		if emptyFull.Code != http.StatusOK || emptyFull.Body.Len() != 0 {
			t.Fatalf("0-byte GET = %d len=%d, want 200 empty", emptyFull.Code, emptyFull.Body.Len())
		}
		emptyRange := serveMediaRequest(ts.server.Config.Handler, http.MethodGet, "/api/media/m-edge", nil, http.Header{"Range": {"bytes=0-"}})
		if emptyRange.Code != http.StatusOK || emptyRange.Body.Len() != 0 {
			t.Fatalf("0-byte Range = %d len=%d, want 200 empty", emptyRange.Code, emptyRange.Body.Len())
		}
		assertMediaSecurityHeaders(t, emptyRange.Header(), "private, max-age=86400", "video/mp4", "inline;")

		// Non-empty media: multipart/byteranges & malformed ranges
		body = payload
		multi := serveMediaRequest(ts.server.Config.Handler, http.MethodGet, "/api/media/m-edge", nil, http.Header{"Range": {"bytes=0-1, 4-5"}})
		if multi.Code != http.StatusPartialContent || !strings.HasPrefix(multi.Header().Get("Content-Type"), "multipart/byteranges;") {
			t.Fatalf("multi-range = %d ct=%q, want 206 multipart/byteranges", multi.Code, multi.Header().Get("Content-Type"))
		}
		assertMediaSecurityHeaders(t, multi.Header(), "private, max-age=86400", "", "inline;")

		for _, badRange := range []string{"bytes=abc", "bytes=5-2"} {
			bad := serveMediaRequest(ts.server.Config.Handler, http.MethodGet, "/api/media/m-edge", nil, http.Header{"Range": {badRange}})
			if bad.Code != http.StatusRequestedRangeNotSatisfiable {
				t.Fatalf("malformed Range %q = %d, want 416", badRange, bad.Code)
			}
			assertMediaSecurityHeaders(t, bad.Header(), "", "", "")
		}
		for _, unsatisfiable := range []string{"bytes=-0", "bytes=-00", "bytes=100-"} {
			bad := serveMediaRequest(ts.server.Config.Handler, http.MethodGet, "/api/media/m-edge", nil, http.Header{"Range": {unsatisfiable}})
			if bad.Code != http.StatusRequestedRangeNotSatisfiable {
				t.Fatalf("unsatisfiable Range %q = %d, want 416", unsatisfiable, bad.Code)
			}
			if got := bad.Header().Get("Content-Range"); got != "bytes */"+strconv.Itoa(len(payload)) {
				t.Fatalf("Range %q Content-Range = %q, want bytes */%d", unsatisfiable, got, len(payload))
			}
			assertMediaSecurityHeaders(t, bad.Header(), "", "", "")
		}

		// Zero-suffix combined with a valid spec yields 206 for the satisfiable spec.
		mixed := serveMediaRequest(ts.server.Config.Handler, http.MethodGet, "/api/media/m-edge", nil, http.Header{"Range": {"bytes=-0, 0-3"}})
		if mixed.Code != http.StatusPartialContent || !bytes.Equal(mixed.Body.Bytes(), payload[0:4]) {
			t.Fatalf("mixed Range -0,0-3 = %d body=%q, want 206 payload[0:4]", mixed.Code, mixed.Body.Bytes())
		}
		firstByte := serveMediaRequest(ts.server.Config.Handler, http.MethodGet, "/api/media/m-edge", nil, http.Header{"Range": {"bytes=0-0"}})
		if firstByte.Code != http.StatusPartialContent || !bytes.Equal(firstByte.Body.Bytes(), payload[0:1]) {
			t.Fatalf("Range bytes=0-0 = %d body=%q, want 206 first byte", firstByte.Code, firstByte.Body.Bytes())
		}

		// HEAD must ignore Range headers per RFC 9110 §14.2 and return full Content-Length.
		for _, hdrRange := range []string{"bytes=0-5", "bytes=-0", "bytes=abc"} {
			head := serveMediaRequest(ts.server.Config.Handler, http.MethodHead, "/api/media/m-edge", nil, http.Header{"Range": {hdrRange}})
			if head.Code != http.StatusOK || head.Body.Len() != 0 {
				t.Fatalf("HEAD with Range %q = %d len=%d, want 200 empty", hdrRange, head.Code, head.Body.Len())
			}
			if got := head.Header().Get("Content-Length"); got != strconv.Itoa(len(payload)) {
				t.Fatalf("HEAD Content-Length with Range %q = %q, want %d", hdrRange, got, len(payload))
			}
			if got := head.Header().Get("Content-Range"); got != "" {
				t.Fatalf("HEAD Content-Range with Range %q = %q, want empty", hdrRange, got)
			}
		}
	})

	t.Run("outbox media Range and nil-reader guards", func(t *testing.T) {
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
		blobs, err := blob.New(filepath.Join(t.TempDir(), "blobs"))
		if err != nil {
			t.Fatal(err)
		}
		ref, err := blobs.Put(ctx, bytes.NewReader(payload), "video/mp4", int64(len(payload)))
		if err != nil {
			t.Fatal(err)
		}
		outboxRepo, err := sqlite.NewOutboxRepository(v2, time.Now)
		if err != nil {
			t.Fatal(err)
		}
		_, _, err = outboxRepo.EnqueueOutgoingMediaMessage(
			ctx,
			sqlite.NewOutboxItem{
				OutboxID:           "outbox-video-1",
				AccountID:          "signal-primary",
				ConversationID:     "v2-conv",
				Kind:               sqlite.OutboxKindMedia,
				IdempotencyKey:     "idem-video-1",
				PayloadHash:        ref.Hash,
				Operation:          "send_media",
				LocalMessageID:     "local-video-1",
				TransportRequestID: "req-video-1",
				ScheduledForMS:     nowMS,
			},
			sqlite.Message{
				MessageID:       "local-video-1",
				ConversationID:  "v2-conv",
				AccountID:       "signal-primary",
				RemoteMessageID: "remote-outbox-video-1",
				Direction:       sqlite.MessageDirectionOutgoing,
				State:           sqlite.MessageStateActive,
				OccurredAtMS:    nowMS,
			},
			sqlite.OutboxAttachment{
				BlobHash:  ref.Hash,
				SizeBytes: ref.Size,
				MIME:      "video/mp4",
				Filename:  "outbox.mp4",
			},
		)
		if err != nil {
			t.Fatal(err)
		}

		legacy, err := db.New(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = legacy.Close() })
		handler := APIHandlerWithOptions(legacy, nil, zerolog.Nop(), nil, APIOptions{
			V2: &V2Options{V2Store: v2, Blobs: blobs},
		})

		full := serveMediaRequest(handler, http.MethodGet, "/api/v1/outbox/outbox-video-1/media", nil, nil)
		if full.Code != http.StatusOK || !bytes.Equal(full.Body.Bytes(), payload) {
			t.Fatalf("outbox GET = %d len=%d, want 200 full body", full.Code, full.Body.Len())
		}
		wantETag := `"` + ref.Hash + `"`
		if got := full.Header().Get("ETag"); got != wantETag {
			t.Fatalf("outbox ETag = %q, want %q", got, wantETag)
		}
		if got := full.Header().Get(importSHA256Header); got != ref.Hash {
			t.Fatalf("outbox %s = %q, want %q", importSHA256Header, got, ref.Hash)
		}
		head := serveMediaRequest(handler, http.MethodHead, "/api/v1/outbox/outbox-video-1/media", nil, http.Header{"Range": {"bytes=0-3"}})
		if head.Code != http.StatusOK || head.Body.Len() != 0 || head.Header().Get("Accept-Ranges") != "bytes" ||
			head.Header().Get("Content-Length") != strconv.Itoa(len(payload)) || head.Header().Get("Content-Range") != "" {
			t.Fatalf("outbox HEAD = %d len=%d accept-ranges=%q cl=%q cr=%q", head.Code, head.Body.Len(), head.Header().Get("Accept-Ranges"), head.Header().Get("Content-Length"), head.Header().Get("Content-Range"))
		}
		partial := serveMediaRequest(handler, http.MethodGet, "/api/v1/outbox/outbox-video-1/media", nil, http.Header{"Range": {"bytes=4-15"}})
		if partial.Code != http.StatusPartialContent || !bytes.Equal(partial.Body.Bytes(), payload[4:16]) {
			t.Fatalf("outbox Range GET = %d len=%d, want 206 slice", partial.Code, partial.Body.Len())
		}
		assertMediaSecurityHeaders(t, partial.Header(), "private, max-age=86400", "video/mp4", "inline;")
		outbox304 := serveMediaRequest(handler, http.MethodGet, "/api/v1/outbox/outbox-video-1/media", nil, http.Header{
			"If-None-Match": {wantETag},
			"Range":         {"bytes=-0"},
		})
		if outbox304.Code != http.StatusNotModified {
			t.Fatalf("outbox If-None-Match + Range -0 = %d, want 304", outbox304.Code)
		}
		outboxIfRange := serveMediaRequest(handler, http.MethodGet, "/api/v1/outbox/outbox-video-1/media", nil, http.Header{
			"If-Range": {wantETag},
			"Range":    {"bytes=4-15"},
		})
		if outboxIfRange.Code != http.StatusPartialContent || !bytes.Equal(outboxIfRange.Body.Bytes(), payload[4:16]) {
			t.Fatalf("outbox matching If-Range = %d len=%d, want 206", outboxIfRange.Code, outboxIfRange.Body.Len())
		}
		outboxStaleIfRange := serveMediaRequest(handler, http.MethodGet, "/api/v1/outbox/outbox-video-1/media", nil, http.Header{
			"If-Range": {`"stale"`},
			"Range":    {"bytes=4-15"},
		})
		if outboxStaleIfRange.Code != http.StatusOK || !bytes.Equal(outboxStaleIfRange.Body.Bytes(), payload) {
			t.Fatalf("outbox stale If-Range = %d len=%d, want 200 full body", outboxStaleIfRange.Code, outboxStaleIfRange.Body.Len())
		}
		outboxZeroSuffix := serveMediaRequest(handler, http.MethodGet, "/api/v1/outbox/outbox-video-1/media", nil, http.Header{"Range": {"bytes=-0"}})
		if outboxZeroSuffix.Code != http.StatusRequestedRangeNotSatisfiable ||
			outboxZeroSuffix.Header().Get("Content-Range") != "bytes */"+strconv.Itoa(len(payload)) {
			t.Fatalf("outbox Range -0 = %d cr=%q, want 416 bytes */%d", outboxZeroSuffix.Code, outboxZeroSuffix.Header().Get("Content-Range"), len(payload))
		}

		// Verify non-seekable reader fallback, HEAD, and 412 paths
		recNonSeek := httptest.NewRecorder()
		reqNonSeek := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/api/v1/outbox/outbox-video-1/media", nil)
		if err := writeMediaReaderResponse(recNonSeek, reqNonSeek, io.NopCloser(bytes.NewReader(payload)), "clip.mp4", "video/mp4"); err != nil {
			t.Fatalf("writeMediaReaderResponse(non-seekable): %v", err)
		}
		if recNonSeek.Code != http.StatusOK || !bytes.Equal(recNonSeek.Body.Bytes(), payload) {
			t.Fatalf("writeMediaReaderResponse(non-seekable) = %d len=%d, want 200 full body", recNonSeek.Code, recNonSeek.Body.Len())
		}
		assertMediaSecurityHeaders(t, recNonSeek.Header(), "private, max-age=86400", "video/mp4", "inline;")

		recDescHead := httptest.NewRecorder()
		reqDescHead := httptest.NewRequest(http.MethodHead, "http://127.0.0.1/api/media/v2-video-msg", nil)
		writeDescriptorMediaResponse(recDescHead, reqDescHead, io.NopCloser(bytes.NewReader(payload)), media.Descriptor{
			MIME: "video/mp4", Filename: "clip.mp4", Disposition: media.DispositionInline, Size: int64(len(payload)),
		})
		if recDescHead.Code != http.StatusOK || recDescHead.Body.Len() != 0 || recDescHead.Header().Get("Accept-Ranges") != "none" {
			t.Fatalf("non-seekable HEAD = %d len=%d accept-ranges=%q", recDescHead.Code, recDescHead.Body.Len(), recDescHead.Header().Get("Accept-Ranges"))
		}

		recDesc412 := httptest.NewRecorder()
		reqDesc412 := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/api/media/v2-video-msg", nil)
		reqDesc412.Header.Set("If-None-Match", `"abc123"`)
		writeDescriptorMediaResponse(recDesc412, reqDesc412, io.NopCloser(bytes.NewReader(payload)), media.Descriptor{
			MIME: "video/mp4", Filename: "clip.mp4", Disposition: media.DispositionInline, Size: int64(len(payload)), Ref: blob.BlobRef{Hash: "abc123"},
		})
		if recDesc412.Code != http.StatusPreconditionFailed {
			t.Fatalf("non-seekable POST If-None-Match = %d, want 412", recDesc412.Code)
		}

		// Verify r == nil seekable + reader == nil guards
		recSeekNilReq := httptest.NewRecorder()
		if err := writeMediaReaderResponse(recSeekNilReq, nil, bytes.NewReader(payload), "clip.mp4", "video/mp4"); err != nil {
			t.Fatalf("writeMediaReaderResponse(nil req): %v", err)
		}
		if recSeekNilReq.Header().Get("Content-Length") != "40" || !bytes.Equal(recSeekNilReq.Body.Bytes(), payload) {
			t.Fatalf("writeMediaReaderResponse(nil req) cl=%q len=%d, want 40", recSeekNilReq.Header().Get("Content-Length"), recSeekNilReq.Body.Len())
		}
		if err := writeMediaReaderResponse(httptest.NewRecorder(), nil, nil, "clip.mp4", "video/mp4"); err == nil {
			t.Fatalf("expected error on nil reader")
		}
		recDescNilReq := httptest.NewRecorder()
		writeDescriptorMediaResponse(recDescNilReq, nil, bytes.NewReader(payload), media.Descriptor{
			MIME: "video/mp4", Filename: "clip.mp4", Disposition: media.DispositionInline, Size: int64(len(payload)),
		})
		if recDescNilReq.Header().Get("Accept-Ranges") != "bytes" || !bytes.Equal(recDescNilReq.Body.Bytes(), payload) {
			t.Fatalf("writeDescriptorMediaResponse(nil req, seekable) accept-ranges=%q len=%d", recDescNilReq.Header().Get("Accept-Ranges"), recDescNilReq.Body.Len())
		}
		writeDescriptorMediaResponse(httptest.NewRecorder(), nil, nil, media.Descriptor{
			MIME: "video/mp4", Filename: "clip.mp4", Disposition: media.DispositionInline,
		})
	})

	t.Run("deadline exceeded maps to 504 on v2 media", func(t *testing.T) {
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
		for _, tc := range []struct {
			id       string
			remoteID string
		}{
			{id: "v2-video-timeout", remoteID: "clip.mp4"},
			{id: "v2-video-operr-timeout", remoteID: "operr.mp4"},
		} {
			if err := messages.ImportMessage(ctx, sqlite.MessageProjection{
				Message: sqlite.Message{
					MessageID: tc.id, ConversationID: "v2-conv", AccountID: "signal-primary",
					RemoteMessageID: "remote-" + tc.id, Direction: sqlite.MessageDirectionIncoming,
					State: sqlite.MessageStateActive, OccurredAtMS: nowMS,
				},
				Attachments: []sqlite.MessageAttachment{{
					Ordinal: 0, RemoteID: tc.remoteID, Filename: tc.remoteID, MIME: "video/mp4", SizeBytes: &size,
				}},
			}); err != nil {
				t.Fatal(err)
			}
		}
		blobs, err := blob.New(filepath.Join(t.TempDir(), "blobs"))
		if err != nil {
			t.Fatal(err)
		}
		mediaService, err := media.NewService(v2, &downloadOnlyRegistry{
			accountID: "signal-primary",
			download: mediaDownloaderFunc(func(_ context.Context, _ string, ref bridge.MediaRef) (bridge.MediaStream, error) {
				if ref.RemoteID == "operr.mp4" {
					return bridge.MediaStream{}, bridge.OpError{
						Class:     bridge.FailureTransient,
						Operation: "download_media",
						Cause:     context.DeadlineExceeded,
					}
				}
				return bridge.MediaStream{}, context.DeadlineExceeded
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
		for _, id := range []string{"v2-video-timeout", "v2-video-operr-timeout"} {
			res := serveMediaRequest(handler, http.MethodGet, "/api/media/"+id, nil, nil)
			if res.Code != http.StatusGatewayTimeout {
				t.Fatalf("%s deadline exceeded GET = %d body=%s, want 504", id, res.Code, res.Body.String())
			}
		}
	})
}
