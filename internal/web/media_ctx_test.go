package web

import (
	"bytes"
	"context"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/mautrix-gmessages/pkg/libgm"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"
	"go.mau.fi/util/exhttp"
	"go.mau.fi/util/pblite"
	"google.golang.org/protobuf/proto"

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

// Regression for Sol round-2 P1 (internal/web/api.go:2543): once /api/drafts/send
// commits SendMessage, a client disconnect must NOT cancel SendMessage before
// the handler removes the draft (which would allow a retry to send twice).
func TestAPIDraftSendCompletesAndDeletesDraftAfterClientDisconnect(t *testing.T) {
	store, err := db.New(":memory:")
	if err != nil {
		t.Fatalf("db.New: %v", err)
	}
	t.Cleanup(func() { store.Close() })

	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: "conv-draft-1",
		Name:           "Alice",
		SourcePlatform: "sms",
	}); err != nil {
		t.Fatalf("UpsertConversation: %v", err)
	}
	if err := store.UpsertDraft(&db.Draft{
		DraftID:        "draft-1",
		ConversationID: "conv-draft-1",
		Body:           "send me once",
		CreatedAt:      time.Now().UnixMilli(),
	}); err != nil {
		t.Fatalf("UpsertDraft: %v", err)
	}

	sendEntered := make(chan struct{})
	clientDisconnected := make(chan struct{})

	var gmCli *libgm.Client
	var mu sync.Mutex
	auth := libgm.NewAuthData()
	auth.TachyonAuthToken = []byte("test-token")
	auth.Browser = &gmproto.Device{SourceID: "browser"}
	auth.Mobile = &gmproto.Device{SourceID: "mobile"}

	encodeReply := func(c *libgm.Client, reqID string, action gmproto.ActionType, payload proto.Message) *gmproto.IncomingRPCMessage {
		plain, err := proto.Marshal(payload)
		if err != nil {
			t.Fatalf("marshal payload: %v", err)
		}
		enc, err := c.AuthData.RequestCrypto.Encrypt(plain)
		if err != nil {
			t.Fatalf("encrypt payload: %v", err)
		}
		raw, err := proto.Marshal(&gmproto.RPCMessageData{
			SessionID:     reqID,
			Action:        action,
			EncryptedData: enc,
		})
		if err != nil {
			t.Fatalf("marshal RPCMessageData: %v", err)
		}
		return &gmproto.IncomingRPCMessage{
			ResponseID:  "resp-" + reqID,
			BugleRoute:  gmproto.BugleRoute_DataEvent,
			MessageType: gmproto.MessageType_BUGLE_MESSAGE,
			MessageData: raw,
		}
	}

	gmCli = libgm.NewClient(auth, nil, zerolog.Nop(), exhttp.ClientSettings{
		TransportOverride: func(exhttp.ClientSettings) http.RoundTripper {
			return webRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				body, err := io.ReadAll(req.Body)
				if err != nil {
					return nil, err
				}
				var out gmproto.OutgoingRPCMessage
				if err := pblite.Unmarshal(body, &out); err != nil {
					return nil, err
				}
				var rpcData gmproto.OutgoingRPCData
				if err := proto.Unmarshal(out.GetData().GetMessageData(), &rpcData); err != nil {
					return nil, err
				}
				reqID := out.GetData().GetRequestID()
				mu.Lock()
				c := gmCli
				mu.Unlock()
				switch rpcData.GetAction() {
				case gmproto.ActionType_GET_CONVERSATION:
					go c.HandleRPCMsg(encodeReply(c, reqID, gmproto.ActionType_GET_CONVERSATION, &gmproto.GetConversationResponse{
						Conversation: &gmproto.Conversation{
							ConversationID: "conv-draft-1",
							Participants:   []*gmproto.Participant{{ID: &gmproto.SmallInfo{Number: "+15550100100"}, IsMe: true}},
						},
					}))
				case gmproto.ActionType_SEND_MESSAGE:
					close(sendEntered)
					go func() {
						<-clientDisconnected
						c.HandleRPCMsg(encodeReply(c, reqID, gmproto.ActionType_SEND_MESSAGE, &gmproto.SendMessageResponse{
							Status: gmproto.SendMessageResponse_SUCCESS,
						}))
					}()
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{libgm.ContentTypePBLite}},
					Body:       io.NopCloser(bytes.NewReader([]byte("[]"))),
					Request:    req,
				}, nil
			})
		},
	})
	t.Cleanup(gmCli.Disconnect)

	cli := &client.Client{GM: gmCli, Logger: zerolog.Nop()}
	handler := APIHandlerWithOptions(store, cli, zerolog.Nop(), nil, APIOptions{})

	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7007/api/drafts/send", strings.NewReader(`{"draft_id":"draft-1","body":"send me once"}`)).WithContext(ctx)
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = "127.0.0.1:12345"
	rec := httptest.NewRecorder()

	done := make(chan struct{})
	go func() {
		defer close(done)
		handler.ServeHTTP(rec, req)
	}()

	<-sendEntered
	// Simulate browser disconnect while SendMessage is waiting for phone echo.
	cancel()
	close(clientDisconnected)

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("/api/drafts/send did not finish after client disconnect")
	}

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d (%s), want 200 (send completed despite client disconnect)", rec.Code, rec.Body.String())
	}
	draft, err := store.GetDraft("draft-1")
	if err != nil {
		t.Fatalf("GetDraft: %v", err)
	}
	if draft != nil {
		t.Fatalf("draft-1 still present after committed send; a retry would send it twice")
	}
}
