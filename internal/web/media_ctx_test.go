package web

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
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

// Regression for Sol round-3 P1 (internal/web/api.go:2555): while a detached
// draft send is awaiting the phone after client disconnect, a retry of the same
// draft must hit 409 Conflict instead of starting a second SendMessage RPC, and
// an ambiguous timeout must retain the claim so a subsequent retry also gets 409.
func TestAPIDraftSendRetryWhileBlockedReturns409AndRetainsClaimOnAmbiguousTimeout(t *testing.T) {
	store, err := db.New(":memory:")
	if err != nil {
		t.Fatalf("db.New: %v", err)
	}
	t.Cleanup(func() { store.Close() })

	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: "conv-draft-dup",
		Name:           "Alice",
		SourcePlatform: "sms",
	}); err != nil {
		t.Fatalf("UpsertConversation: %v", err)
	}
	for _, id := range []string{"draft-inflight", "draft-timeout"} {
		if err := store.UpsertDraft(&db.Draft{
			DraftID:        id,
			ConversationID: "conv-draft-dup",
			Body:           "body-" + id,
			CreatedAt:      time.Now().UnixMilli(),
		}); err != nil {
			t.Fatalf("UpsertDraft(%s): %v", id, err)
		}
	}

	var sendCount atomic.Int32
	sendEntered := make(chan struct{})
	releaseReply := make(chan struct{})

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
							ConversationID: "conv-draft-dup",
							Participants:   []*gmproto.Participant{{ID: &gmproto.SmallInfo{Number: "+15550100100"}, IsMe: true}},
						},
					}))
				case gmproto.ActionType_SEND_MESSAGE:
					n := sendCount.Add(1)
					if n == 1 {
						close(sendEntered)
						go func() {
							<-releaseReply
							c.HandleRPCMsg(encodeReply(c, reqID, gmproto.ActionType_SEND_MESSAGE, &gmproto.SendMessageResponse{
								Status: gmproto.SendMessageResponse_SUCCESS,
							}))
						}()
					}
					// n == 2 (draft-timeout) gets no phone reply and hits ResponseHardTimeout.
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

	// 1. Start first send and disconnect client while awaiting phone reply.
	ctx1, cancel1 := context.WithCancel(context.Background())
	req1 := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7007/api/drafts/send", strings.NewReader(`{"draft_id":"draft-inflight","body":"body-draft-inflight"}`)).WithContext(ctx1)
	req1.Header.Set("Content-Type", "application/json")
	req1.RemoteAddr = "127.0.0.1:12345"
	rec1 := httptest.NewRecorder()
	done1 := make(chan struct{})
	go func() {
		defer close(done1)
		handler.ServeHTTP(rec1, req1)
	}()

	<-sendEntered
	cancel1()

	// Retry while the first send's phone reply is still blocked: must get 409 Conflict!
	reqRetry := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7007/api/drafts/send", strings.NewReader(`{"draft_id":"draft-inflight","body":"body-draft-inflight"}`))
	reqRetry.Header.Set("Content-Type", "application/json")
	reqRetry.RemoteAddr = "127.0.0.1:12345"
	recRetry := httptest.NewRecorder()
	handler.ServeHTTP(recRetry, reqRetry)
	if recRetry.Code != http.StatusConflict {
		t.Fatalf("retry while first send blocked: status = %d (%s), want 409 Conflict", recRetry.Code, recRetry.Body.String())
	}
	if got := sendCount.Load(); got != 1 {
		t.Fatalf("SEND_MESSAGE RPC count = %d, want 1 (retry must not dispatch second send)", got)
	}
	close(releaseReply)
	<-done1

	// 2. Ambiguous phone timeout on draft-timeout must retain the claim so a retry gets 409.
	gmCli.SetResponseHardTimeout(40 * time.Millisecond)
	reqTimeout := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7007/api/drafts/send", strings.NewReader(`{"draft_id":"draft-timeout","body":"body-draft-timeout"}`))
	reqTimeout.Header.Set("Content-Type", "application/json")
	reqTimeout.RemoteAddr = "127.0.0.1:12345"
	recTimeout := httptest.NewRecorder()
	handler.ServeHTTP(recTimeout, reqTimeout)
	if recTimeout.Code != http.StatusBadGateway {
		t.Fatalf("ambiguous timeout status = %d, want 502", recTimeout.Code)
	}
	reqTimeoutRetry := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7007/api/drafts/send", strings.NewReader(`{"draft_id":"draft-timeout","body":"body-draft-timeout"}`))
	reqTimeoutRetry.Header.Set("Content-Type", "application/json")
	reqTimeoutRetry.RemoteAddr = "127.0.0.1:12345"
	recTimeoutRetry := httptest.NewRecorder()
	handler.ServeHTTP(recTimeoutRetry, reqTimeoutRetry)
	if recTimeoutRetry.Code != http.StatusConflict {
		t.Fatalf("retry after ambiguous timeout status = %d (%s), want 409 Conflict", recTimeoutRetry.Code, recTimeoutRetry.Body.String())
	}
	if got := sendCount.Load(); got != 2 {
		t.Fatalf("SEND_MESSAGE RPC count after timeout retry = %d, want 2", got)
	}
}

// Regression for Sol round-3 P1 (internal/web/api.go:2211): canceling /api/react
// during SIM lookup must NOT detach and start a fresh SEND_REACTION POST.
func TestAPIReactCanceledDuringLookupSendsZeroReactions(t *testing.T) {
	store, err := db.New(":memory:")
	if err != nil {
		t.Fatalf("db.New: %v", err)
	}
	t.Cleanup(func() { store.Close() })

	var reactionCalls atomic.Int32
	lookupStarted := make(chan struct{})

	auth := libgm.NewAuthData()
	auth.TachyonAuthToken = []byte("test-token")
	auth.Browser = &gmproto.Device{SourceID: "browser"}
	auth.Mobile = &gmproto.Device{SourceID: "mobile"}
	gmCli := libgm.NewClient(auth, nil, zerolog.Nop(), exhttp.ClientSettings{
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
				switch rpcData.GetAction() {
				case gmproto.ActionType_GET_CONVERSATION:
					close(lookupStarted)
					<-req.Context().Done()
					return nil, req.Context().Err()
				case gmproto.ActionType_SEND_REACTION:
					reactionCalls.Add(1)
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
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7007/api/react", strings.NewReader(`{"conversation_id":"conv-1","message_id":"msg-1","emoji":"👍","action":"add"}`)).WithContext(ctx)
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = "127.0.0.1:12345"
	rec := httptest.NewRecorder()

	done := make(chan struct{})
	go func() {
		defer close(done)
		handler.ServeHTTP(rec, req)
	}()

	<-lookupStarted
	cancel()
	<-done

	if got := reactionCalls.Load(); got != 0 {
		t.Fatalf("SEND_REACTION RPC count = %d, want 0 when request canceled during SIM lookup", got)
	}
}

// Regressions for Sol round-4 P2s on /api/drafts/send (internal/web/api.go:2550-2616):
//  1. Caller-supplied /api/send idempotency key "draft:<id>" cannot hijack
//     /api/drafts/send (and "internal/draft/<id>" is rejected by /api/send).
//  2. A SIM-lookup failure leaves zero durable "sending" claim behind.
//  3. Successful draft sends record a stable "tmp_"-prefixed MessageID so
//     incremental polling prunes the placeholder once the canonical echo arrives.
//  4. An explicit phone rejection (!SUCCESS) releases the draft claim so the
//     user can retry after fixing the rejection.
func TestAPIDraftSendNamespaceLookupRejectionAndTmpID(t *testing.T) {
	store, err := db.New(":memory:")
	if err != nil {
		t.Fatalf("db.New: %v", err)
	}
	t.Cleanup(func() { store.Close() })

	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: "conv-draft-r4",
		Name:           "Draft R4 Test",
		SourcePlatform: "sms",
	}); err != nil {
		t.Fatalf("UpsertConversation: %v", err)
	}
	for _, id := range []string{"draft-isolated", "draft-lookup-fail", "draft-rejected"} {
		if err := store.UpsertDraft(&db.Draft{
			DraftID:        id,
			ConversationID: "conv-draft-r4",
			Body:           "body-" + id,
		}); err != nil {
			t.Fatalf("UpsertDraft(%s): %v", id, err)
		}
	}

	var (
		failNextLookup atomic.Bool
		rejectNextSend atomic.Bool
		sendCount      atomic.Int32
		clientMu       sync.Mutex
		gmCli          *libgm.Client
	)
	auth := libgm.NewAuthData()
	auth.TachyonAuthToken = []byte("test-token")
	auth.Browser = &gmproto.Device{SourceID: "browser"}
	auth.Mobile = &gmproto.Device{SourceID: "mobile"}

	encodeReply := func(c *libgm.Client, reqID string, action gmproto.ActionType, msg proto.Message) *gmproto.IncomingRPCMessage {
		raw, err := proto.Marshal(msg)
		if err != nil {
			t.Fatalf("marshal reply: %v", err)
		}
		encrypted, err := c.AuthData.RequestCrypto.Encrypt(raw)
		if err != nil {
			t.Fatalf("encrypt reply: %v", err)
		}
		respData, err := proto.Marshal(&gmproto.RPCMessageData{
			SessionID:     reqID,
			Action:        action,
			EncryptedData: encrypted,
		})
		if err != nil {
			t.Fatalf("marshal RPCMessageData: %v", err)
		}
		return &gmproto.IncomingRPCMessage{
			ResponseID:  "resp-" + reqID,
			BugleRoute:  gmproto.BugleRoute_DataEvent,
			MessageType: gmproto.MessageType_BUGLE_MESSAGE,
			MessageData: respData,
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
				reqID := rpcData.GetRequestID()
				clientMu.Lock()
				c := gmCli
				clientMu.Unlock()
				switch rpcData.GetAction() {
				case gmproto.ActionType_GET_CONVERSATION:
					if failNextLookup.Swap(false) {
						return nil, errors.New("simulated lookup failure")
					}
					go c.HandleRPCMsg(encodeReply(c, reqID, gmproto.ActionType_GET_CONVERSATION, &gmproto.GetConversationResponse{
						Conversation: &gmproto.Conversation{
							ConversationID: "conv-draft-r4",
							Participants:   []*gmproto.Participant{{ID: &gmproto.SmallInfo{Number: "+15550100100"}, IsMe: true}},
						},
					}))
				case gmproto.ActionType_SEND_MESSAGE:
					sendCount.Add(1)
					status := gmproto.SendMessageResponse_SUCCESS
					if rejectNextSend.Swap(false) {
						status = gmproto.SendMessageResponse_FAILURE_2
					}
					go c.HandleRPCMsg(encodeReply(c, reqID, gmproto.ActionType_SEND_MESSAGE, &gmproto.SendMessageResponse{
						Status: status,
					}))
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

	post := func(path, payload string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7007"+path, strings.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		req.RemoteAddr = "127.0.0.1:12345"
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	// 1a. Caller cannot forge the internal draft namespace via /api/send.
	if rec := post("/api/send", `{"conversation_id":"conv-draft-r4","message":"forged","idempotency_key":"internal/draft/draft-isolated"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("/api/send with internal/draft/ key: status = %d (%s), want 400", rec.Code, rec.Body.String())
	}

	// 1b. Caller using "draft:<id>" on /api/send does not collide with /api/drafts/send.
	if rec := post("/api/send", `{"conversation_id":"conv-draft-r4","message":"unrelated","idempotency_key":"draft:draft-isolated"}`); rec.Code != http.StatusOK {
		t.Fatalf("/api/send with draft:<id> key: status = %d (%s), want 200", rec.Code, rec.Body.String())
	}
	recDraft := post("/api/drafts/send", `{"draft_id":"draft-isolated","body":"body-draft-isolated"}`)
	if recDraft.Code != http.StatusOK {
		t.Fatalf("/api/drafts/send after /api/send(draft:<id>): status = %d (%s), want 200", recDraft.Code, recDraft.Body.String())
	}
	if got := sendCount.Load(); got != 2 {
		t.Fatalf("SEND_MESSAGE count after isolated draft send = %d, want 2", got)
	}
	if d, err := store.GetDraft("draft-isolated"); err != nil || d != nil {
		t.Fatalf("draft-isolated still exists after send: draft=%v err=%v", d, err)
	}

	// 3. Recorded outgoing message ID starts with "tmp_" so incremental polling prunes it.
	msgs, err := store.GetMessagesByConversation("conv-draft-r4", 20)
	if err != nil {
		t.Fatalf("GetMessagesByConversation: %v", err)
	}
	foundTmp := false
	for _, m := range msgs {
		if m.Body == "body-draft-isolated" {
			if !strings.HasPrefix(m.MessageID, "tmp_") {
				t.Fatalf("draft outgoing MessageID = %q, want tmp_-prefixed ID", m.MessageID)
			}
			foundTmp = true
		}
	}
	if !foundTmp {
		t.Fatal("missing recorded outgoing message for draft-isolated")
	}

	// 2. Failure during SIM lookup leaves zero durable claim so retry succeeds.
	failNextLookup.Store(true)
	if rec := post("/api/drafts/send", `{"draft_id":"draft-lookup-fail","body":"body-draft-lookup-fail"}`); rec.Code != http.StatusBadGateway {
		t.Fatalf("lookup-fail draft send: status = %d, want 502", rec.Code)
	}
	if rec := post("/api/drafts/send", `{"draft_id":"draft-lookup-fail","body":"body-draft-lookup-fail"}`); rec.Code != http.StatusOK {
		t.Fatalf("retry after lookup failure: status = %d (%s), want 200", rec.Code, rec.Body.String())
	}

	// 4. Confirmed phone rejection releases the draft claim so retry succeeds.
	rejectNextSend.Store(true)
	if rec := post("/api/drafts/send", `{"draft_id":"draft-rejected","body":"body-draft-rejected"}`); rec.Code != http.StatusBadGateway {
		t.Fatalf("rejected draft send: status = %d, want 502", rec.Code)
	}
	if rec := post("/api/drafts/send", `{"draft_id":"draft-rejected","body":"body-draft-rejected"}`); rec.Code != http.StatusOK {
		t.Fatalf("retry after confirmed phone rejection: status = %d (%s), want 200 (claim must be released)", rec.Code, rec.Body.String())
	}

	// 5. A failed /api/send goes out again only when asked, as a new message to Google.
	send := func(sendAgain int64, wantCode int, wantSends int32) int64 {
		t.Helper()
		rec := post("/api/send", fmt.Sprintf(`{"conversation_id":"conv-draft-r4","message":"again","idempotency_key":"tmp_again","send_again":%d}`, sendAgain))
		if got := sendCount.Load(); rec.Code != wantCode || got != wantSends {
			t.Fatalf("send_again=%d: status = %d (%s) after %d sends, want %d after %d", sendAgain, rec.Code, rec.Body.String(), got, wantCode, wantSends)
		}
		var answer struct {
			InterruptedAt int64 `json:"interrupted_at"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &answer)
		return answer.InterruptedAt
	}
	before := sendCount.Load()
	rejectNextSend.Store(true)
	send(0, http.StatusBadGateway, before+1)
	failedAt := send(0, http.StatusConflict, before+1)
	if failedAt == 0 {
		t.Fatal("a retry of a failed send doesn't say which send it can repeat")
	}
	send(failedAt, http.StatusOK, before+2)
	send(failedAt, http.StatusOK, before+2)
}
