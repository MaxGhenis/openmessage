package web

import (
	"bytes"
	"context"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/mautrix-gmessages/pkg/libgm"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"
	"go.mau.fi/util/exhttp"

	"github.com/maxghenis/openmessage/internal/client"
	"github.com/maxghenis/openmessage/internal/db"
)

type webRoundTripFunc func(*http.Request) (*http.Response, error)

func (f webRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type stalledWebMediaBody struct {
	ctx    context.Context
	closed atomic.Bool
}

func (b *stalledWebMediaBody) Read([]byte) (int, error) {
	<-b.ctx.Done()
	return 0, b.ctx.Err()
}

func (b *stalledWebMediaBody) Close() error {
	b.closed.Store(true)
	return nil
}

// Regression for P1 (internal/web/api.go:2114): /api/media/{id} must forward
// r.Context() to cli.GM.DownloadMedia so a canceled HTTP client request aborts
// a stalled Google media response body and closes the reader promptly.
func TestAPIMediaDownloadForwardsRequestContextAndClosesStalledBody(t *testing.T) {
	store, err := db.New(":memory:")
	if err != nil {
		t.Fatalf("db.New: %v", err)
	}
	t.Cleanup(func() { store.Close() })

	if err := store.UpsertMessage(&db.Message{
		MessageID:      "msg-stalled-media",
		ConversationID: "conv-1",
		MediaID:        "media-stalled-web",
		DecryptionKey:  hex.EncodeToString(bytes.Repeat([]byte{0x11}, 32)),
		MimeType:       "image/png",
		TimestampMS:    time.Now().UnixMilli(),
		SourcePlatform: "sms",
	}); err != nil {
		t.Fatalf("UpsertMessage: %v", err)
	}

	var body *stalledWebMediaBody
	var mu sync.Mutex
	auth := libgm.NewAuthData()
	auth.TachyonAuthToken = []byte("test-token")
	auth.Browser = &gmproto.Device{SourceID: "browser"}
	auth.Mobile = &gmproto.Device{SourceID: "mobile"}
	gmCli := libgm.NewClient(auth, nil, zerolog.Nop(), exhttp.ClientSettings{
		TransportOverride: func(exhttp.ClientSettings) http.RoundTripper {
			return webRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				b := &stalledWebMediaBody{ctx: req.Context()}
				mu.Lock()
				body = b
				mu.Unlock()
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/octet-stream"}},
					Body:       b,
					Request:    req,
				}, nil
			})
		},
	})
	t.Cleanup(gmCli.Disconnect)

	cli := &client.Client{GM: gmCli, Logger: zerolog.Nop()}
	handler := APIHandlerWithOptions(store, cli, zerolog.Nop(), nil, APIOptions{})

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7007/api/media/msg-stalled-media", nil).WithContext(ctx)
	req.RemoteAddr = "127.0.0.1:12345"
	rec := httptest.NewRecorder()

	start := time.Now()
	handler.ServeHTTP(rec, req)
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("handler took %s on stalled body, expected prompt cancel via r.Context()", elapsed)
	}
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502 on canceled media download", rec.Code)
	}
	mu.Lock()
	b := body
	mu.Unlock()
	if b == nil || !b.closed.Load() {
		t.Fatal("stalled upstream media reader was not closed when request context ended")
	}
}
