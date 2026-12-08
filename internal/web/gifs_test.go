package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
	"github.com/maxghenis/openmessage/internal/whatsapplive"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestGIFSearchEndpointReturnsProxiedKlipyResults(t *testing.T) {
	t.Setenv("OPENMESSAGES_KLIPY_API_KEY", "test-klipy-key")
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("q"); got != "thumbs up" {
			t.Fatalf("query = %q, want thumbs up", got)
		}
		if got := r.URL.Query().Get("key"); got != "test-klipy-key" {
			t.Fatalf("provider API key = %q, want test-klipy-key", got)
		}
		if got := r.URL.Query().Get("page"); got != "2" {
			t.Fatalf("provider page = %q, want 2", got)
		}
		if got := r.URL.Query().Get("per_page"); got != "5" {
			t.Fatalf("provider per_page = %q, want 5", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"results": [{
				"id": "gif-1",
				"title": "Thumbs up",
				"media_formats": {
					"tinygif": {"url": "https://media.klipy.com/preview.gif", "size": 12000, "dims": [120, 90]},
					"gif": {"url": "https://media.klipy.com/full.gif", "size": 4000000, "dims": [640, 480]},
					"mediumgif": {"url": "https://media.klipy.com/medium.gif", "size": 2200000, "dims": [320, 240]},
					"webp": {"url": "https://media.klipy.com/full.webp", "size": 900000, "dims": [640, 480]}
				}
			}]
		}`))
	}))
	defer provider.Close()

	oldEndpoint := klipySearchEndpoint
	oldClient := gifHTTPClient
	klipySearchEndpoint = provider.URL
	gifHTTPClient = provider.Client()
	t.Cleanup(func() {
		klipySearchEndpoint = oldEndpoint
		gifHTTPClient = oldClient
	})

	ts := newTestServer(t)
	resp, err := http.Get(ts.server.URL + "/api/gifs?q=thumbs%20up&limit=5&page=2")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d, want 200: %s", resp.StatusCode, string(raw))
	}

	var payload struct {
		Results []gifSearchResult `json:"results"`
		Page    int               `json:"page"`
		HasMore bool              `json:"has_more"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Results) != 1 {
		t.Fatalf("got %d results, want 1", len(payload.Results))
	}
	if payload.Page != 2 {
		t.Fatalf("page = %d, want 2", payload.Page)
	}
	if payload.HasMore {
		t.Fatal("has_more should be false when fewer results than limit are returned")
	}
	result := payload.Results[0]
	if result.URL != "https://media.klipy.com/full.webp" {
		t.Fatalf("selected URL = %q, want smaller webp", result.URL)
	}
	if result.GIFURL != "https://media.klipy.com/medium.gif" {
		t.Fatalf("fallback GIF URL = %q, want medium.gif", result.GIFURL)
	}
	if result.MimeType != "image/webp" {
		t.Fatalf("mime = %q, want image/webp", result.MimeType)
	}
	if !strings.HasPrefix(result.PreviewURL, "/api/gifs/preview?url=") {
		t.Fatalf("preview URL = %q, want local proxy path", result.PreviewURL)
	}
}

func TestGIFSearchEndpointRequiresKlipyAPIKey(t *testing.T) {
	t.Setenv("OPENMESSAGES_KLIPY_API_KEY", "")
	t.Setenv("KLIPY_API_KEY", "")

	ts := newTestServer(t)
	resp, err := http.Get(ts.server.URL + "/api/gifs?q=thumbs%20up&limit=5")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotImplemented {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d, want 501: %s", resp.StatusCode, string(raw))
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "OPENMESSAGES_KLIPY_API_KEY") {
		t.Fatalf("body = %q, want setup hint", string(raw))
	}
}

func TestDownloadGIFMediaRejectsNonKlipyURL(t *testing.T) {
	if _, _, _, err := downloadGIFMedia(context.Background(), "https://example.com/not-allowed.gif", maxGIFSendBytes); err == nil {
		t.Fatal("expected non-Klipy GIF URL to be rejected")
	}
}

func TestSendGIFUsesSignalMediaSender(t *testing.T) {
	oldClient := gifHTTPClient
	gifHTTPClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != "https://media.klipy.com/fake/openmessage.gif" {
			t.Fatalf("download URL = %s", r.URL.String())
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"image/gif"}},
			Body:       io.NopCloser(strings.NewReader("GIF89a")),
			Request:    r,
		}, nil
	})}
	t.Cleanup(func() {
		gifHTTPClient = oldClient
	})

	var gotConversationID, gotFilename, gotMIME, gotCaption, gotReplyToID string
	var gotData []byte
	ts := newTestServerWithOptions(t, APIOptions{
		SendSignalMedia: func(conversationID string, data []byte, filename, mime, caption, replyToID string) (*db.Message, error) {
			gotConversationID = conversationID
			gotFilename = filename
			gotMIME = mime
			gotCaption = caption
			gotReplyToID = replyToID
			gotData = append([]byte(nil), data...)
			return &db.Message{
				MessageID:      "signal:local:gif-1",
				ConversationID: conversationID,
				Body:           caption,
				IsFromMe:       true,
				TimestampMS:    1234,
				Status:         "sent",
				MediaID:        "signallocal:gif",
				MimeType:       mime,
				ReplyToID:      replyToID,
				SourcePlatform: "signal",
			}, nil
		},
	})
	if err := ts.store.UpsertConversation(&db.Conversation{
		ConversationID: "signal:+15551234567",
		Name:           "Taylor Price",
		SourcePlatform: "signal",
	}); err != nil {
		t.Fatal(err)
	}

	resp, err := http.Post(ts.server.URL+"/api/send-gif", "application/json", strings.NewReader(`{
		"conversation_id": "signal:+15551234567",
		"url": "https://media.klipy.com/fake/openmessage.gif",
		"caption": "gif caption",
		"reply_to_id": "signal:reply-1"
	}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d, want 200: %s", resp.StatusCode, string(raw))
	}
	if gotConversationID != "signal:+15551234567" {
		t.Fatalf("conversation_id = %q", gotConversationID)
	}
	if gotFilename != "openmessage.gif" {
		t.Fatalf("filename = %q, want openmessage.gif", gotFilename)
	}
	if gotMIME != "image/gif" {
		t.Fatalf("mime = %q, want image/gif", gotMIME)
	}
	if gotCaption != "gif caption" {
		t.Fatalf("caption = %q, want gif caption", gotCaption)
	}
	if gotReplyToID != "signal:reply-1" {
		t.Fatalf("reply_to_id = %q, want signal:reply-1", gotReplyToID)
	}
	if string(gotData) != "GIF89a" {
		t.Fatalf("data = %q, want GIF89a", string(gotData))
	}
}

func TestSendGIFToWhatsAppPrefersFallbackGIFOverWebP(t *testing.T) {
	oldClient := gifHTTPClient
	var requestedURLs []string
	gifHTTPClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		requestedURLs = append(requestedURLs, r.URL.String())
		switch r.URL.String() {
		case "https://media.klipy.com/fake/openmessage.gif":
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"image/gif"}},
				Body:       io.NopCloser(strings.NewReader("GIF89a-fallback")),
				Request:    r,
			}, nil
		case "https://media.klipy.com/fake/opaque-webp":
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"image/webp"}},
				Body:       io.NopCloser(strings.NewReader("RIFF\x00\x00\x00\x00WEBP")),
				Request:    r,
			}, nil
		default:
			t.Fatalf("unexpected download URL = %s", r.URL.String())
			return nil, nil
		}
	})}
	t.Cleanup(func() {
		gifHTTPClient = oldClient
	})

	var gotMIME string
	var gotData []byte
	ts := newTestServerWithOptions(t, APIOptions{
		SendWhatsAppMedia: func(conversationID string, data []byte, filename, mime, caption, replyToID string) (*db.Message, error) {
			gotMIME = mime
			gotData = append([]byte(nil), data...)
			return &db.Message{
				MessageID:      "whatsapp:gif-1",
				ConversationID: conversationID,
				Body:           caption,
				IsFromMe:       true,
				TimestampMS:    1234,
				Status:         "sent",
				MediaID:        "wa:gif",
				MimeType:       "video/mp4",
				ReplyToID:      replyToID,
				SourcePlatform: "whatsapp",
			}, nil
		},
	})
	if err := ts.store.UpsertConversation(&db.Conversation{
		ConversationID: "whatsapp:120363421977423583@g.us",
		Name:           "Family",
		SourcePlatform: "whatsapp",
	}); err != nil {
		t.Fatal(err)
	}

	// Case 1: .webp URL skips directly to fallback_gif_url.
	resp, err := http.Post(ts.server.URL+"/api/send-gif", "application/json", strings.NewReader(`{
		"conversation_id": "whatsapp:120363421977423583@g.us",
		"url": "https://media.klipy.com/fake/openmessage.webp",
		"fallback_gif_url": "https://media.klipy.com/fake/openmessage.gif",
		"caption": "gif caption"
	}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if gotMIME != "image/gif" || string(gotData) != "GIF89a-fallback" {
		t.Fatalf("got mime=%q data=%q, want image/gif GIF89a-fallback", gotMIME, gotData)
	}
	if len(requestedURLs) != 1 || requestedURLs[0] != "https://media.klipy.com/fake/openmessage.gif" {
		t.Fatalf("requested URLs = %v, want only fallback GIF URL", requestedURLs)
	}

	// Case 2: extensionless URL returning image/webp falls back to fallback_gif_url.
	requestedURLs = nil
	gotMIME = ""
	gotData = nil
	resp2, err := http.Post(ts.server.URL+"/api/send-gif", "application/json", strings.NewReader(`{
		"conversation_id": "whatsapp:120363421977423583@g.us",
		"url": "https://media.klipy.com/fake/opaque-webp",
		"fallback_gif_url": "https://media.klipy.com/fake/openmessage.gif"
	}`))
	if err != nil {
		t.Fatal(err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp2.StatusCode)
	}
	if gotMIME != "image/gif" || string(gotData) != "GIF89a-fallback" {
		t.Fatalf("got mime=%q data=%q, want image/gif GIF89a-fallback", gotMIME, gotData)
	}
}

func TestParseKlipyGIFResultExtensionlessWebPFallsBackToTinyGIF(t *testing.T) {
	result, ok := parseKlipyGIFResult(klipyResult{
		ID:    "extless-1",
		Title: "Extensionless",
		MediaFormats: map[string]klipyMediaFormat{
			"tinygif": {URL: "https://media.klipy.com/media/tiny", Size: 12000, Dims: []int{120, 90}},
			"webp":    {URL: "https://media.klipy.com/media/123", Size: 90000, Dims: []int{320, 240}},
		},
	})
	if !ok {
		t.Fatal("parseKlipyGIFResult returned false")
	}
	if result.URL != "https://media.klipy.com/media/123" {
		t.Fatalf("URL = %q, want extensionless webp URL", result.URL)
	}
	if result.MimeType != "image/webp" {
		t.Fatalf("MimeType = %q, want image/webp", result.MimeType)
	}
	if result.GIFURL != "https://media.klipy.com/media/tiny" {
		t.Fatalf("GIFURL = %q, want tinygif fallback URL", result.GIFURL)
	}
}

func TestSendGIFToWhatsAppSniffsOctetStreamWebPAndMapsRejectionStatus(t *testing.T) {
	oldClient := gifHTTPClient
	gifHTTPClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.String() {
		case "https://media.klipy.com/fake/octet-webp":
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/octet-stream"}},
				Body:       io.NopCloser(strings.NewReader("RIFF\x00\x00\x00\x00WEBPVP8 ")),
				Request:    r,
			}, nil
		case "https://media.klipy.com/fake/fallback.gif":
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/octet-stream"}},
				Body:       io.NopCloser(strings.NewReader("GIF89a")),
				Request:    r,
			}, nil
		default:
			t.Fatalf("unexpected download URL = %s", r.URL.String())
			return nil, nil
		}
	})}
	t.Cleanup(func() {
		gifHTTPClient = oldClient
	})

	var nextErr error
	var gotMIME string
	ts := newTestServerWithOptions(t, APIOptions{
		SendWhatsAppMedia: func(conversationID string, data []byte, filename, mime, caption, replyToID string) (*db.Message, error) {
			gotMIME = mime
			if nextErr != nil {
				return nil, nextErr
			}
			return &db.Message{
				MessageID:      "whatsapp:gif-2",
				ConversationID: conversationID,
				IsFromMe:       true,
				TimestampMS:    1234,
				Status:         "sent",
				MediaID:        "wa:gif2",
				MimeType:       "video/mp4",
				SourcePlatform: "whatsapp",
			}, nil
		},
	})
	if err := ts.store.UpsertConversation(&db.Conversation{
		ConversationID: "whatsapp:120363421977423583@g.us",
		Name:           "Family",
		SourcePlatform: "whatsapp",
	}); err != nil {
		t.Fatal(err)
	}

	resp, err := http.Post(ts.server.URL+"/api/send-gif", "application/json", strings.NewReader(`{
		"conversation_id": "whatsapp:120363421977423583@g.us",
		"url": "https://media.klipy.com/fake/octet-webp",
		"fallback_gif_url": "https://media.klipy.com/fake/fallback.gif"
	}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if gotMIME != "image/gif" {
		t.Fatalf("gotMIME = %q, want image/gif after sniffing octet-stream WebP and falling back", gotMIME)
	}

	nextErr = fmt.Errorf("%w: bad gif", whatsapplive.ErrMediaUnsupported)
	resp422, err := http.Post(ts.server.URL+"/api/send-gif", "application/json", strings.NewReader(`{
		"conversation_id": "whatsapp:120363421977423583@g.us",
		"url": "https://media.klipy.com/fake/fallback.gif"
	}`))
	if err != nil {
		t.Fatal(err)
	}
	resp422.Body.Close()
	if resp422.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("ErrMediaUnsupported status = %d, want 422", resp422.StatusCode)
	}

	nextErr = errors.Join(whatsapplive.ErrMediaTranscoderUnavailable, errors.New("not in PATH"))
	resp501, err := http.Post(ts.server.URL+"/api/send-gif", "application/json", strings.NewReader(`{
		"conversation_id": "whatsapp:120363421977423583@g.us",
		"url": "https://media.klipy.com/fake/fallback.gif"
	}`))
	if err != nil {
		t.Fatal(err)
	}
	resp501.Body.Close()
	if resp501.StatusCode != http.StatusNotImplemented {
		t.Fatalf("ErrMediaTranscoderUnavailable status = %d, want 501", resp501.StatusCode)
	}
}

func TestSelectKlipyGIFFormatAvoidsOversizeGIF(t *testing.T) {
	t.Run("prefers mediumgif when gif exceeds preferred size", func(t *testing.T) {
		got, ok := selectKlipyGIFFormat(map[string]klipyMediaFormat{
			"gif":       {URL: "https://media.klipy.com/big.gif", Size: klipyPreferredSizeLimit + 100},
			"mediumgif": {URL: "https://media.klipy.com/med.gif", Size: 2_000_000},
			"tinygif":   {URL: "https://media.klipy.com/tiny.gif", Size: 500_000},
		})
		if !ok || got.URL != "https://media.klipy.com/med.gif" {
			t.Fatalf("got = (%+v, %v), want mediumgif", got, ok)
		}
	})

	t.Run("picks tinygif when both gif and mediumgif exceed maxGIFSendBytes", func(t *testing.T) {
		got, ok := selectKlipyGIFFormat(map[string]klipyMediaFormat{
			"gif":       {URL: "https://media.klipy.com/huge.gif", Size: maxGIFSendBytes + 10},
			"mediumgif": {URL: "https://media.klipy.com/huge-med.gif", Size: maxGIFSendBytes + 5},
			"tinygif":   {URL: "https://media.klipy.com/tiny.gif", Size: 1_500_000},
		})
		if !ok || got.URL != "https://media.klipy.com/tiny.gif" {
			t.Fatalf("got = (%+v, %v), want tinygif", got, ok)
		}
	})

	t.Run("avoids oversize mediumgif when gif is still under maxGIFSendBytes", func(t *testing.T) {
		got, ok := selectKlipyGIFFormat(map[string]klipyMediaFormat{
			"gif":       {URL: "https://media.klipy.com/ok.gif", Size: klipyPreferredSizeLimit + 500_000},
			"mediumgif": {URL: "https://media.klipy.com/too-big-med.gif", Size: maxGIFSendBytes + 1},
		})
		if !ok || got.URL != "https://media.klipy.com/ok.gif" {
			t.Fatalf("got = (%+v, %v), want gif under maxGIFSendBytes", got, ok)
		}
	})
}

func TestParseKlipyGIFResultEnforcesMaxGIFSendBytesOnPrimaryAndFallback(t *testing.T) {
	t.Run("uses tinygif for both URL and avoids oversize gif/mediumgif/webp", func(t *testing.T) {
		result, ok := parseKlipyGIFResult(klipyResult{
			ID:    "oversize-1",
			Title: "Too Big",
			MediaFormats: map[string]klipyMediaFormat{
				"gif":       {URL: "https://media.klipy.com/huge.gif", Size: maxGIFSendBytes + 10_000_000},
				"mediumgif": {URL: "https://media.klipy.com/huge-med.gif", Size: maxGIFSendBytes + 5_000_000},
				"webp":      {URL: "https://media.klipy.com/huge.webp", Size: maxGIFSendBytes + 6_000_000},
				"tinygif":   {URL: "https://media.klipy.com/tiny.gif", Size: 1_500_000, Dims: []int{220, 180}},
			},
		})
		if !ok {
			t.Fatal("parseKlipyGIFResult returned false")
		}
		if result.URL != "https://media.klipy.com/tiny.gif" {
			t.Fatalf("URL = %q, want tinygif within maxGIFSendBytes", result.URL)
		}
		if result.MimeType != "image/gif" {
			t.Fatalf("MimeType = %q, want image/gif", result.MimeType)
		}
		if result.GIFURL != "" {
			t.Fatalf("GIFURL = %q, want empty when URL is already tinygif", result.GIFURL)
		}
	})

	t.Run("prefers in-limit webp and sets in-limit tinygif as GIFURL fallback", func(t *testing.T) {
		result, ok := parseKlipyGIFResult(klipyResult{
			ID:    "oversize-2",
			Title: "Big GIF small WebP",
			MediaFormats: map[string]klipyMediaFormat{
				"gif":       {URL: "https://media.klipy.com/huge.gif", Size: maxGIFSendBytes + 10_000_000},
				"mediumgif": {URL: "https://media.klipy.com/huge-med.gif", Size: maxGIFSendBytes + 5_000_000},
				"webp":      {URL: "https://media.klipy.com/good.webp", Size: 900_000, Dims: []int{480, 360}},
				"tinygif":   {URL: "https://media.klipy.com/tiny.gif", Size: 1_500_000, Dims: []int{220, 180}},
			},
		})
		if !ok {
			t.Fatal("parseKlipyGIFResult returned false")
		}
		if result.URL != "https://media.klipy.com/good.webp" || result.MimeType != "image/webp" {
			t.Fatalf("URL/MIME = (%q, %q), want good.webp image/webp", result.URL, result.MimeType)
		}
		if result.GIFURL != "https://media.klipy.com/tiny.gif" {
			t.Fatalf("GIFURL = %q, want tinygif within maxGIFSendBytes", result.GIFURL)
		}
	})

	t.Run("omits oversize GIFURL fallback when only webp is within maxGIFSendBytes", func(t *testing.T) {
		result, ok := parseKlipyGIFResult(klipyResult{
			ID:    "oversize-3",
			Title: "Only WebP under limit",
			MediaFormats: map[string]klipyMediaFormat{
				"gif":  {URL: "https://media.klipy.com/huge.gif", Size: maxGIFSendBytes + 6_000_000},
				"webp": {URL: "https://media.klipy.com/good.webp", Size: 900_000, Dims: []int{480, 360}},
			},
		})
		if !ok {
			t.Fatal("parseKlipyGIFResult returned false")
		}
		if result.URL != "https://media.klipy.com/good.webp" || result.MimeType != "image/webp" {
			t.Fatalf("URL/MIME = (%q, %q), want good.webp image/webp", result.URL, result.MimeType)
		}
		if result.GIFURL != "" {
			t.Fatalf("GIFURL = %q, want empty rather than oversize gif", result.GIFURL)
		}
	})

	t.Run("rejects item when all downloadable formats exceed maxGIFSendBytes", func(t *testing.T) {
		_, ok := parseKlipyGIFResult(klipyResult{
			ID:    "oversize-4",
			Title: "All formats oversize",
			MediaFormats: map[string]klipyMediaFormat{
				"gif":  {URL: "https://media.klipy.com/huge.gif", Size: maxGIFSendBytes + 6_000_000},
				"webp": {URL: "https://media.klipy.com/huge.webp", Size: maxGIFSendBytes + 1_000_000},
			},
		})
		if ok {
			t.Fatal("parseKlipyGIFResult() = true, want false when all formats exceed maxGIFSendBytes")
		}
	})

	t.Run("skips webp URL inside gif key so genuine mediumgif becomes GIFURL fallback", func(t *testing.T) {
		result, ok := parseKlipyGIFResult(klipyResult{
			ID:    "mislabelled-webp-1",
			Title: "WebP under gif key",
			MediaFormats: map[string]klipyMediaFormat{
				"gif":       {URL: "https://media.klipy.com/highres.webp", Size: 800_000, Dims: []int{480, 360}},
				"mediumgif": {URL: "https://media.klipy.com/medium.gif", Size: 1_200_000, Dims: []int{320, 240}},
			},
		})
		if !ok {
			t.Fatal("parseKlipyGIFResult returned false")
		}
		if result.URL != "https://media.klipy.com/highres.webp" || result.MimeType != "image/webp" {
			t.Fatalf("URL/MIME = (%q, %q), want highres.webp image/webp", result.URL, result.MimeType)
		}
		if result.GIFURL != "https://media.klipy.com/medium.gif" {
			t.Fatalf("GIFURL = %q, want genuine mediumgif URL", result.GIFURL)
		}
	})
}

func TestDownloadGIFMediaRejectsEmptyDisallowedAndMaskedPayloadsAndPreviewSetsSecurityHeaders(t *testing.T) {
	oldClient := gifHTTPClient
	gifHTTPClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.String() {
		case "https://media.klipy.com/empty.gif":
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"image/gif"}},
				Body:       io.NopCloser(strings.NewReader("")),
				Request:    r,
			}, nil
		case "https://media.klipy.com/masked-html.gif":
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/octet-stream"}},
				Body:       io.NopCloser(strings.NewReader("<!doctype html><html><script>alert(1)</script></html>")),
				Request:    r,
			}, nil
		case "https://media.klipy.com/masked-mp4.gif":
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/octet-stream"}},
				Body:       io.NopCloser(strings.NewReader("\x00\x00\x00\x18ftypisom\x00\x00\x02\x00isomiso2")),
				Request:    r,
			}, nil
		case "https://media.klipy.com/spoofed-html.gif":
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"image/gif"}},
				Body:       io.NopCloser(strings.NewReader("<!doctype html><html><script>alert(1)</script></html>")),
				Request:    r,
			}, nil
		case "https://media.klipy.com/vector.svg":
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"image/svg+xml"}},
				Body:       io.NopCloser(strings.NewReader(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`)),
				Request:    r,
			}, nil
		case "https://media.klipy.com/valid.gif":
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"image/gif"}},
				Body:       io.NopCloser(strings.NewReader("GIF89a\x01\x00\x01\x00")),
				Request:    r,
			}, nil
		default:
			return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader("nope")), Request: r}, nil
		}
	})}
	t.Cleanup(func() {
		gifHTTPClient = oldClient
	})

	for _, rawURL := range []string{
		"https://media.klipy.com/empty.gif",
		"https://media.klipy.com/masked-html.gif",
		"https://media.klipy.com/masked-mp4.gif",
		"https://media.klipy.com/spoofed-html.gif",
		"https://media.klipy.com/vector.svg",
	} {
		if _, _, _, err := downloadGIFMedia(context.Background(), rawURL, maxGIFSendBytes); err == nil {
			t.Fatalf("downloadGIFMedia(%s) = nil error, want rejection", rawURL)
		}
	}

	ts := newTestServerWithOptions(t, APIOptions{})
	resp, err := http.Get(ts.server.URL + "/api/gifs/preview?url=https://media.klipy.com/valid.gif")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("preview status = %d, want 200", resp.StatusCode)
	}
	if got := resp.Header.Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("X-Content-Type-Options = %q, want nosniff", got)
	}
	if got := resp.Header.Get("Content-Security-Policy"); got != "sandbox; default-src 'none'" {
		t.Fatalf("Content-Security-Policy = %q, want sandbox; default-src 'none'", got)
	}
	if got := resp.Header.Get("Cross-Origin-Resource-Policy"); got != "same-origin" {
		t.Fatalf("Cross-Origin-Resource-Policy = %q, want same-origin", got)
	}
}

func TestSendGIFReleasesIdempotencyOn501AndAllowsRetry(t *testing.T) {
	oldClient := gifHTTPClient
	gifHTTPClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"image/gif"}},
			Body:       io.NopCloser(strings.NewReader("GIF89a\x01\x00\x01\x00")),
			Request:    r,
		}, nil
	})}
	t.Cleanup(func() {
		gifHTTPClient = oldClient
	})

	var (
		mu      sync.Mutex
		nextErr error = errors.Join(whatsapplive.ErrMediaTranscoderUnavailable, errors.New("ffmpeg missing"))
		calls   int
	)
	ts := newTestServerWithOptions(t, APIOptions{
		SendWhatsAppMedia: func(conversationID string, data []byte, filename, mime, caption, replyToID string) (*db.Message, error) {
			mu.Lock()
			calls++
			err := nextErr
			mu.Unlock()
			if err != nil {
				return nil, err
			}
			return &db.Message{
				MessageID:      "whatsapp:gif-retry-ok",
				ConversationID: conversationID,
				IsFromMe:       true,
				TimestampMS:    1234,
				Status:         "sent",
				MediaID:        "wa:retry",
				MimeType:       "video/mp4; gif=1",
				SourcePlatform: "whatsapp",
			}, nil
		},
	})

	setNextErr := func(err error) {
		mu.Lock()
		nextErr = err
		mu.Unlock()
	}
	getCalls := func() int {
		mu.Lock()
		defer mu.Unlock()
		return calls
	}

	doPost := func(key string) *http.Response {
		payload := fmt.Sprintf(`{
			"conversation_id": "whatsapp:120363421977423583@g.us",
			"url": "https://media.klipy.com/fake/retry.gif",
			"idempotency_key": %q
		}`, key)
		resp, err := http.Post(ts.server.URL+"/api/send-gif", "application/json", strings.NewReader(payload))
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	// 501 ErrMediaTranscoderUnavailable releases the idempotency key so the same
	// idempotency_key can be retried and succeed with 200 OK.
	resp1 := doPost("gif-idem-501-retry")
	resp1.Body.Close()
	if resp1.StatusCode != http.StatusNotImplemented {
		t.Fatalf("first send status = %d, want 501", resp1.StatusCode)
	}

	setNextErr(nil)
	resp2 := doPost("gif-idem-501-retry")
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("retry status after 501 = %d, want 200 (idempotency key should have been released)", resp2.StatusCode)
	}
	if getCalls() != 2 {
		t.Fatalf("SendWhatsAppMedia calls = %d, want 2", getCalls())
	}

	// 503 ErrMediaTranscodeTransient also releases the idempotency key for safe retry.
	setNextErr(fmt.Errorf("%w: disk full", whatsapplive.ErrMediaTranscodeTransient))
	resp503 := doPost("gif-idem-503-retry")
	resp503.Body.Close()
	if resp503.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("transient 503 send status = %d, want 503", resp503.StatusCode)
	}
	setNextErr(nil)
	resp503OK := doPost("gif-idem-503-retry")
	resp503OK.Body.Close()
	if resp503OK.StatusCode != http.StatusOK {
		t.Fatalf("retry status after 503 = %d, want 200", resp503OK.StatusCode)
	}
	if getCalls() != 4 {
		t.Fatalf("SendWhatsAppMedia calls = %d, want 4", getCalls())
	}

	// 422 ErrMediaUnsupported marks the idempotency key failed so replaying the
	// same idempotency_key returns 409 Conflict without invoking the sender again.
	setNextErr(fmt.Errorf("%w: invalid gif", whatsapplive.ErrMediaUnsupported))
	resp422 := doPost("gif-idem-422-lock")
	resp422.Body.Close()
	if resp422.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("422 send status = %d, want 422", resp422.StatusCode)
	}
	setNextErr(nil)
	resp409 := doPost("gif-idem-422-lock")
	resp409.Body.Close()
	if resp409.StatusCode != http.StatusConflict {
		t.Fatalf("replay status after 422 = %d, want 409 Conflict (failed idempotency key must remain locked)", resp409.StatusCode)
	}
	if getCalls() != 5 {
		t.Fatalf("SendWhatsAppMedia calls after 422 replay = %d, want 5", getCalls())
	}

	// Pre-dispatch cancel (ErrMediaCanceledPreDispatch) releases idempotency key for safe retry.
	setNextErr(fmt.Errorf("upload: %w", errors.Join(whatsapplive.ErrMediaCanceledPreDispatch, context.Canceled)))
	respPreCancel := doPost("gif-idem-pre-cancel")
	respPreCancel.Body.Close()
	if respPreCancel.StatusCode != http.StatusRequestTimeout {
		t.Fatalf("pre-dispatch cancel status = %d, want 408", respPreCancel.StatusCode)
	}
	setNextErr(nil)
	respPreCancelRetry := doPost("gif-idem-pre-cancel")
	respPreCancelRetry.Body.Close()
	if respPreCancelRetry.StatusCode != http.StatusOK {
		t.Fatalf("retry status after pre-dispatch cancel = %d, want 200", respPreCancelRetry.StatusCode)
	}
	if getCalls() != 7 {
		t.Fatalf("SendWhatsAppMedia calls after pre-dispatch cancel retry = %d, want 7", getCalls())
	}

	// Post-dispatch cancel (context.Canceled without ErrMediaCanceledPreDispatch) keeps the key locked!
	setNextErr(fmt.Errorf("send WhatsApp media: %w", context.Canceled))
	respPostCancel := doPost("gif-idem-post-cancel")
	respPostCancel.Body.Close()
	if respPostCancel.StatusCode != http.StatusBadGateway {
		t.Fatalf("post-dispatch cancel status = %d, want 502", respPostCancel.StatusCode)
	}
	setNextErr(nil)
	respPostReplay := doPost("gif-idem-post-cancel")
	respPostReplay.Body.Close()
	if respPostReplay.StatusCode != http.StatusConflict {
		t.Fatalf("replay status after post-dispatch cancel = %d, want 409 Conflict (must not duplicate send)", respPostReplay.StatusCode)
	}
	if getCalls() != 8 {
		t.Fatalf("SendWhatsAppMedia calls after post-dispatch cancel replay = %d, want 8", getCalls())
	}
}

func TestSendGIFToWhatsAppFallsBackToWebPWhenFallbackGIFFails(t *testing.T) {
	oldClient := gifHTTPClient
	gifHTTPClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.String() {
		case "https://media.klipy.com/fake/anim.webp":
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"image/webp"}},
				Body:       io.NopCloser(strings.NewReader("RIFF\x00\x00\x00\x00WEBPVP8Xext")),
				Request:    r,
			}, nil
		case "https://media.klipy.com/fake/extensionless-webp":
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/octet-stream"}},
				Body:       io.NopCloser(strings.NewReader("RIFF\x00\x00\x00\x00WEBPVP8Xnoext")),
				Request:    r,
			}, nil
		case "https://media.klipy.com/fake/missing.gif":
			return &http.Response{
				StatusCode: http.StatusNotFound,
				Body:       io.NopCloser(strings.NewReader("not found")),
				Request:    r,
			}, nil
		default:
			return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader("unexpected")), Request: r}, nil
		}
	})}
	t.Cleanup(func() {
		gifHTTPClient = oldClient
	})

	var gotMIME string
	var gotData []byte
	ts := newTestServerWithOptions(t, APIOptions{
		SendWhatsAppMedia: func(conversationID string, data []byte, filename, mime, caption, replyToID string) (*db.Message, error) {
			gotMIME = mime
			gotData = append([]byte(nil), data...)
			return &db.Message{
				MessageID:      "whatsapp:gif-fb",
				ConversationID: conversationID,
				IsFromMe:       true,
				TimestampMS:    1234,
				Status:         "sent",
				MediaID:        "wa:fb",
				MimeType:       "video/mp4",
				SourcePlatform: "whatsapp",
			}, nil
		},
	})

	// Case A: .webp URL where fallback_gif_url 404s -> falls back to downloading .webp URL.
	respA, err := http.Post(ts.server.URL+"/api/send-gif", "application/json", strings.NewReader(`{
		"conversation_id": "whatsapp:120363421977423583@g.us",
		"url": "https://media.klipy.com/fake/anim.webp",
		"fallback_gif_url": "https://media.klipy.com/fake/missing.gif"
	}`))
	if err != nil {
		t.Fatal(err)
	}
	respA.Body.Close()
	if respA.StatusCode != http.StatusOK {
		t.Fatalf("case A status = %d, want 200", respA.StatusCode)
	}
	if gotMIME != "image/webp" || string(gotData) != "RIFF\x00\x00\x00\x00WEBPVP8Xext" {
		t.Fatalf("case A sent (%q, %q), want original WebP", gotMIME, gotData)
	}

	// Case B: extensionless WebP where fallback_gif_url 404s -> keeps already-downloaded WebP.
	respB, err := http.Post(ts.server.URL+"/api/send-gif", "application/json", strings.NewReader(`{
		"conversation_id": "whatsapp:120363421977423583@g.us",
		"url": "https://media.klipy.com/fake/extensionless-webp",
		"fallback_gif_url": "https://media.klipy.com/fake/missing.gif"
	}`))
	if err != nil {
		t.Fatal(err)
	}
	respB.Body.Close()
	if respB.StatusCode != http.StatusOK {
		t.Fatalf("case B status = %d, want 200", respB.StatusCode)
	}
	if gotMIME != "image/webp" || string(gotData) != "RIFF\x00\x00\x00\x00WEBPVP8Xnoext" {
		t.Fatalf("case B sent (%q, %q), want already-downloaded WebP", gotMIME, gotData)
	}
}

func TestKlipyURLValidationRedirectsAndPrivateIPGuard(t *testing.T) {
	for _, badURL := range []string{
		"http://media.klipy.com/a.gif",
		"https://user:pass@media.klipy.com/a.gif",
		"https://media.klipy.com:8443/a.gif",
		"https://evil.example/a.gif",
	} {
		if _, err := validateKlipyMediaURL(badURL); err == nil {
			t.Fatalf("validateKlipyMediaURL(%q) succeeded, want rejection", badURL)
		}
	}

	client := newDefaultGIFHTTPClient()
	reqRedirectOffHost, _ := http.NewRequest(http.MethodGet, "https://evil.example/payload.gif", nil)
	prevReq, _ := http.NewRequest(http.MethodGet, "https://media.klipy.com/start.gif", nil)
	if err := client.CheckRedirect(reqRedirectOffHost, []*http.Request{prevReq}); err == nil {
		t.Fatal("CheckRedirect allowed redirect off klipy.com domain")
	}

	if _, _, _, err := downloadGIFMedia(context.Background(), "https://127.0.0.1.klipy.com/loop.gif", maxGIFSendBytes); err == nil {
		// Force dial via local loopback address directly through dialGuardedAddress.
	}
	if _, err := dialGuardedAddress(context.Background(), "tcp", "127.0.0.1:443", false, errBlockedGIFURL); !errors.Is(err, errBlockedGIFURL) {
		t.Fatalf("dialGuardedAddress(127.0.0.1) = %v, want errBlockedGIFURL", err)
	}
}

func TestDownloadGIFMediaUsesSniffedMIMEAndRejectsSpoofedFallback(t *testing.T) {
	oldClient := gifHTTPClient
	gifHTTPClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.String() {
		case "https://media.klipy.com/extless-spoofed":
			// Server declares image/png even though bytes are RIFF/WEBP!
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"image/png"}},
				Body:       io.NopCloser(strings.NewReader("RIFF\x00\x00\x00\x00WEBPVP8 ")),
				Request:    r,
			}, nil
		case "https://media.klipy.com/jpeg-fallback.gif":
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"image/gif"}},
				Body:       io.NopCloser(strings.NewReader("\xff\xd8\xff\xe0\x00\x10JFIF")),
				Request:    r,
			}, nil
		case "https://media.klipy.com/real.gif":
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"image/png"}},
				Body:       io.NopCloser(strings.NewReader("GIF89a-real")),
				Request:    r,
			}, nil
		default:
			return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader("missing")), Request: r}, nil
		}
	})}
	t.Cleanup(func() {
		gifHTTPClient = oldClient
	})

	_, filename, mime, err := downloadGIFMedia(context.Background(), "https://media.klipy.com/extless-spoofed", maxGIFSendBytes)
	if err != nil {
		t.Fatalf("downloadGIFMedia(extless-spoofed): %v", err)
	}
	if mime != "image/webp" || filename != "extless-spoofed.webp" {
		t.Fatalf("sniffed (%q, %q), want (image/webp, extless-spoofed.webp)", mime, filename)
	}

	ts := newTestServerWithOptions(t, APIOptions{
		SendWhatsAppMedia: func(conversationID string, data []byte, filename, mime, caption, replyToID string) (*db.Message, error) {
			t.Fatal("SendWhatsAppMedia must not be called when fallback_gif_url returned JPEG")
			return nil, nil
		},
	})

	resp, err := http.Post(ts.server.URL+"/api/send-gif", "application/json", strings.NewReader(`{
		"conversation_id": "whatsapp:15551234567@s.whatsapp.net",
		"url": "https://media.klipy.com/extless-spoofed",
		"fallback_gif_url": "https://media.klipy.com/jpeg-fallback.gif"
	}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422 when fallback_gif_url returns JPEG", resp.StatusCode)
	}
}

func TestSendGIFToWhatsAppTransientFallbackAnimatedWebPAndCapabilities(t *testing.T) {
	oldClient := gifHTTPClient
	animWebP := "RIFF\x18\x00\x00\x00WEBPVP8X\x0a\x00\x00\x00\x02\x00\x00\x00\x00\x00\x00\x00\x00\x00ANIM\x06\x00\x00\x00\x00\x00\x00\x00\x00\x00"
	var fallbackStatus int
	gifHTTPClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.String() {
		case "https://media.klipy.com/fake/animated.webp":
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"image/webp"}},
				Body:       io.NopCloser(strings.NewReader(animWebP)),
				Request:    r,
			}, nil
		case "https://media.klipy.com/fake/flaky.gif":
			return &http.Response{
				StatusCode: fallbackStatus,
				Body:       io.NopCloser(strings.NewReader("error")),
				Request:    r,
			}, nil
		default:
			t.Fatalf("unexpected download request: %s", r.URL.String())
			return nil, nil
		}
	})}
	t.Cleanup(func() {
		gifHTTPClient = oldClient
	})

	transcoderReady := true
	animatedWebPReady := true
	var gotContext context.Context
	var gotSentMIME string
	var gotSentData []byte
	ts := newTestServerWithOptions(t, APIOptions{
		WhatsAppGIFTranscoderReady:          func() bool { return transcoderReady },
		WhatsAppAnimatedWebPTranscoderReady: func() bool { return transcoderReady && animatedWebPReady },
		SendWhatsAppMediaContext: func(ctx context.Context, conversationID string, data []byte, filename, mime, caption, replyToID string) (*db.Message, error) {
			gotContext = ctx
			gotSentMIME = mime
			gotSentData = append([]byte(nil), data...)
			return &db.Message{
				MessageID:      "whatsapp:ok",
				ConversationID: conversationID,
				IsFromMe:       true,
				TimestampMS:    1,
				Status:         "sent",
				MediaID:        "wa:1",
				MimeType:       "video/mp4; gif=1",
				SourcePlatform: "whatsapp",
			}, nil
		},
	})

	readWhatsAppCaps := func(t *testing.T) (sendGIF, animatedWebP bool) {
		t.Helper()
		statusResp, err := http.Get(ts.server.URL + "/api/status")
		if err != nil {
			t.Fatal(err)
		}
		defer statusResp.Body.Close()
		var statusPayload struct {
			Capabilities struct {
				WhatsApp struct {
					SendGIF      bool `json:"send_gif"`
					AnimatedWebP bool `json:"animated_webp"`
				} `json:"whatsapp"`
			} `json:"capabilities"`
		}
		if err := json.NewDecoder(statusResp.Body).Decode(&statusPayload); err != nil {
			t.Fatal(err)
		}
		return statusPayload.Capabilities.WhatsApp.SendGIF, statusPayload.Capabilities.WhatsApp.AnimatedWebP
	}

	// 0. Ready transcoder exposes both send_gif=true and animated_webp=true.
	if gotGIF, gotWebP := readWhatsAppCaps(t); !gotGIF || !gotWebP {
		t.Fatalf("ready capabilities = (send_gif=%v, animated_webp=%v), want (true, true)", gotGIF, gotWebP)
	}

	// 1. Transient 503 from fallback_gif_url returns 503 without falling back to animated WebP.
	fallbackStatus = http.StatusServiceUnavailable
	resp503, err := http.Post(ts.server.URL+"/api/send-gif", "application/json", strings.NewReader(`{
		"conversation_id": "whatsapp:15551234567@s.whatsapp.net",
		"url": "https://media.klipy.com/fake/animated.webp",
		"fallback_gif_url": "https://media.klipy.com/fake/flaky.gif"
	}`))
	if err != nil {
		t.Fatal(err)
	}
	resp503.Body.Close()
	if resp503.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("503 fallback error status = %d, want 503 (must not fall back to WebP)", resp503.StatusCode)
	}

	// 2. Permanent 404 from fallback_gif_url falls back to animated WebP primary and sends 200.
	fallbackStatus = http.StatusNotFound
	respFallbackOK, err := http.Post(ts.server.URL+"/api/send-gif", "application/json", strings.NewReader(`{
		"conversation_id": "whatsapp:15551234567@s.whatsapp.net",
		"url": "https://media.klipy.com/fake/animated.webp",
		"fallback_gif_url": "https://media.klipy.com/fake/flaky.gif"
	}`))
	if err != nil {
		t.Fatal(err)
	}
	respFallbackOK.Body.Close()
	if respFallbackOK.StatusCode != http.StatusOK {
		t.Fatalf("animated WebP fallback status = %d, want 200", respFallbackOK.StatusCode)
	}
	if gotSentMIME != "image/webp" || string(gotSentData) != animWebP {
		t.Fatalf("sent (%q, %d bytes), want animated WebP (%d bytes)", gotSentMIME, len(gotSentData), len(animWebP))
	}

	// 3. Direct animated WebP send without fallback_gif_url succeeds 200.
	gotSentMIME = ""
	gotSentData = nil
	respDirectOK, err := http.Post(ts.server.URL+"/api/send-gif", "application/json", strings.NewReader(`{
		"conversation_id": "whatsapp:15551234567@s.whatsapp.net",
		"url": "https://media.klipy.com/fake/animated.webp"
	}`))
	if err != nil {
		t.Fatal(err)
	}
	respDirectOK.Body.Close()
	if respDirectOK.StatusCode != http.StatusOK {
		t.Fatalf("direct animated WebP status = %d, want 200", respDirectOK.StatusCode)
	}
	if gotSentMIME != "image/webp" || string(gotSentData) != animWebP {
		t.Fatalf("direct sent (%q, %d bytes), want animated WebP", gotSentMIME, len(gotSentData))
	}
	_ = gotContext

	// 4. GIF-only FFmpeg (lacking WebP decoder) sets send_gif=true, animated_webp=false, and returns 501 for animated WebP.
	animatedWebPReady = false
	if gotGIF, gotWebP := readWhatsAppCaps(t); !gotGIF || gotWebP {
		t.Fatalf("partial capabilities = (send_gif=%v, animated_webp=%v), want (true, false)", gotGIF, gotWebP)
	}
	respWebP501, err := http.Post(ts.server.URL+"/api/send-gif", "application/json", strings.NewReader(`{
		"conversation_id": "whatsapp:15551234567@s.whatsapp.net",
		"url": "https://media.klipy.com/fake/animated.webp"
	}`))
	if err != nil {
		t.Fatal(err)
	}
	respWebP501.Body.Close()
	if respWebP501.StatusCode != http.StatusNotImplemented {
		t.Fatalf("animated WebP without WebP decoder status = %d, want 501", respWebP501.StatusCode)
	}

	var mpBody bytes.Buffer
	mpWriter := multipart.NewWriter(&mpBody)
	_ = mpWriter.WriteField("conversation_id", "whatsapp:15551234567@s.whatsapp.net")
	partHdr := make(textproto.MIMEHeader)
	partHdr.Set("Content-Disposition", `form-data; name="file"; filename="anim.webp"`)
	partHdr.Set("Content-Type", "image/webp")
	part, err := mpWriter.CreatePart(partHdr)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = part.Write([]byte(animWebP))
	_ = mpWriter.Close()
	respSendMedia501, err := http.Post(ts.server.URL+"/api/send-media", mpWriter.FormDataContentType(), &mpBody)
	if err != nil {
		t.Fatal(err)
	}
	respSendMedia501.Body.Close()
	if respSendMedia501.StatusCode != http.StatusNotImplemented {
		t.Fatalf("/api/send-media animated WebP without WebP decoder status = %d, want 501", respSendMedia501.StatusCode)
	}

	// 5. Missing ffmpeg exposes send_gif=false animated_webp=false and returns 501 pre-download.
	transcoderReady = false
	if gotGIF, gotWebP := readWhatsAppCaps(t); gotGIF || gotWebP {
		t.Fatalf("capabilities.whatsapp = (send_gif=%v, animated_webp=%v), want (false, false)", gotGIF, gotWebP)
	}

	resp501, err := http.Post(ts.server.URL+"/api/send-gif", "application/json", strings.NewReader(`{
		"conversation_id": "whatsapp:15551234567@s.whatsapp.net",
		"url": "https://media.klipy.com/fake/flaky.gif"
	}`))
	if err != nil {
		t.Fatal(err)
	}
	resp501.Body.Close()
	if resp501.StatusCode != http.StatusNotImplemented {
		t.Fatalf("missing transcoder preflight status = %d, want 501", resp501.StatusCode)
	}
}

func TestGIFSearchHasMorePreservedWhenProviderPagePartiallyFiltered(t *testing.T) {
	t.Setenv("OPENMESSAGES_KLIPY_API_KEY", "test-key")
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"results": [
				{"id": "ok-1", "title": "One", "media_formats": {"gif": {"url": "https://media.klipy.com/1.gif", "size": 1000, "dims": [100, 100]}}},
				{"id": "bad-empty", "title": "Drop", "media_formats": {}}
			]
		}`))
	}))
	defer provider.Close()

	oldEndpoint := klipySearchEndpoint
	oldClient := gifHTTPClient
	klipySearchEndpoint = provider.URL
	gifHTTPClient = provider.Client()
	t.Cleanup(func() {
		klipySearchEndpoint = oldEndpoint
		gifHTTPClient = oldClient
	})

	ts := newTestServer(t)
	resp, err := http.Get(ts.server.URL + "/api/gifs?q=cat&limit=2&page=1")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var payload struct {
		Results []gifSearchResult `json:"results"`
		HasMore bool              `json:"has_more"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Results) != 1 {
		t.Fatalf("len(results) = %d, want 1", len(payload.Results))
	}
	if !payload.HasMore {
		t.Fatal("has_more = false, want true because raw provider page had limit items before filtering")
	}
}

func TestV1OutboxMediaRejectsWhatsAppGIFWithoutFFmpegBeforeQueueing(t *testing.T) {
	t.Setenv("OPENMESSAGE_FFMPEG_PATH", filepath.Join(t.TempDir(), "missing-ffmpeg"))
	h := newA3Harness(t, true)
	if err := h.v2.UpsertAccount(sqlite.Account{
		AccountID:   "whatsapp-primary",
		BridgeKey:   "whatsmeow",
		DisplayName: "WhatsApp",
		Mode:        sqlite.AccountModeLive,
		Enabled:     true,
		ConfigJSON:  "{}",
		CreatedAtMS: 1,
		UpdatedAtMS: 1,
	}); err != nil {
		t.Fatal(err)
	}
	if err := h.v2.UpsertConversation(sqlite.Conversation{
		ConversationID:       "opaque-v2-wa-conv",
		AccountID:            "whatsapp-primary",
		RemoteConversationID: "15551234567@s.whatsapp.net",
		Kind:                 sqlite.ConversationKindDirect,
		Title:                "WhatsApp Opaque",
		NotificationMode:     sqlite.NotificationModeAll,
		MetadataJSON:         "{}",
		CreatedAtMS:          1,
		UpdatedAtMS:          1,
	}); err != nil {
		t.Fatal(err)
	}

	buildGIFUpload := func(conversationID, key string) (string, []byte) {
		var body bytes.Buffer
		writer := multipart.NewWriter(&body)
		_ = writer.WriteField("conversation_id", conversationID)
		_ = writer.WriteField("idempotency_key", key)
		partHeader := make(textproto.MIMEHeader)
		partHeader.Set("Content-Disposition", `form-data; name="file"; filename="anim.gif"`)
		partHeader.Set("Content-Type", "image/gif")
		part, err := writer.CreatePart(partHeader)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = part.Write([]byte("GIF89a\x02\x00\x02\x00\x80\x00\x00\x00\x00\x00\xff\xff\xff\x2c\x00\x00\x00\x00\x02\x00\x02\x00\x00\x02\x02\x84\x51\x00;"))
		_ = writer.Close()
		return writer.FormDataContentType(), body.Bytes()
	}

	ct1, body1 := buildGIFUpload("whatsapp:15551234567@s.whatsapp.net", "v2-gif-missing-ffmpeg")
	response := h.request(t, http.MethodPost, "/api/v1/outbox/media", ct1, body1)
	if response.status != http.StatusNotImplemented {
		t.Fatalf("POST /api/v1/outbox/media without ffmpeg status = %d, want 501: %s", response.status, string(response.body))
	}

	ct2, body2 := buildGIFUpload("opaque-v2-wa-conv", "v2-gif-opaque-wa-primary")
	responseOpaque := h.request(t, http.MethodPost, "/api/v1/outbox/media", ct2, body2)
	if responseOpaque.status != http.StatusNotImplemented {
		t.Fatalf("POST /api/v1/outbox/media for opaque whatsapp-primary conv without ffmpeg status = %d, want 501: %s", responseOpaque.status, string(responseOpaque.body))
	}

	noX264 := filepath.Join(t.TempDir(), "ffmpeg-no-x264")
	if err := os.WriteFile(noX264, []byte("#!/bin/sh\necho ' V....D libvpx VP8'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OPENMESSAGE_FFMPEG_PATH", noX264)
	ct3, body3 := buildGIFUpload("opaque-v2-wa-conv", "v2-gif-opaque-wa-no-x264")
	responseNoX264 := h.request(t, http.MethodPost, "/api/v1/outbox/media", ct3, body3)
	if responseNoX264.status != http.StatusNotImplemented {
		t.Fatalf("POST /api/v1/outbox/media without libx264 status = %d, want 501: %s", responseNoX264.status, string(responseNoX264.body))
	}

	// Animated WebP on opaque whatsapp-primary conv must also be rejected 501 when FFmpeg lacks WebP decoding.
	onlyX264 := filepath.Join(t.TempDir(), "ffmpeg-only-x264")
	if err := os.WriteFile(onlyX264, []byte("#!/bin/sh\nif [ \"$3\" = \"-encoders\" ]; then echo ' V....D libx264 H.264'; fi\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OPENMESSAGE_FFMPEG_PATH", onlyX264)
	var webpBody bytes.Buffer
	webpWriter := multipart.NewWriter(&webpBody)
	_ = webpWriter.WriteField("conversation_id", "opaque-v2-wa-conv")
	_ = webpWriter.WriteField("idempotency_key", "v2-webp-opaque-wa-no-webp-dec")
	webpPartHdr := make(textproto.MIMEHeader)
	webpPartHdr.Set("Content-Disposition", `form-data; name="file"; filename="anim.webp"`)
	webpPartHdr.Set("Content-Type", "image/webp")
	webpPart, err := webpWriter.CreatePart(webpPartHdr)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = webpPart.Write([]byte("RIFF\x18\x00\x00\x00WEBPVP8X\x0a\x00\x00\x00\x02\x00\x00\x00\x00\x00\x00\x00\x00\x00ANIM\x06\x00\x00\x00\x00\x00\x00\x00\x00\x00"))
	_ = webpWriter.Close()
	respWebPNoDec := h.request(t, http.MethodPost, "/api/v1/outbox/media", webpWriter.FormDataContentType(), webpBody.Bytes())
	if respWebPNoDec.status != http.StatusNotImplemented {
		t.Fatalf("POST /api/v1/outbox/media animated WebP without webp decoder status = %d, want 501: %s", respWebPNoDec.status, string(respWebPNoDec.body))
	}
}
