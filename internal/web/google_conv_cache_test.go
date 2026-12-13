package web

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime/multipart"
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

	"github.com/maxghenis/openmessage/internal/app"
	"github.com/maxghenis/openmessage/internal/client"
	"github.com/maxghenis/openmessage/internal/db"
)

type mockWebCacheHooks struct {
	onGetConv func(req *http.Request) (sendReply bool)
	onSendMsg func(req *http.Request) (sendReply bool)
}

func newMockGoogleWebCacheClient(
	t *testing.T,
	currentSIM *atomic.Int32,
	getConvCalls *atomic.Int32,
	sendCalls *atomic.Int32,
	reactionCalls *atomic.Int32,
	beforeGetConv ...func(),
) *client.Client {
	return newMockGoogleWebCacheClientWithHooks(t, currentSIM, getConvCalls, sendCalls, reactionCalls, mockWebCacheHooks{
		onGetConv: func(req *http.Request) bool {
			for _, hook := range beforeGetConv {
				if hook != nil {
					hook()
				}
			}
			return req.Context().Err() == nil
		},
	})
}

func newMockGoogleWebCacheClientWithHooks(
	t *testing.T,
	currentSIM *atomic.Int32,
	getConvCalls *atomic.Int32,
	sendCalls *atomic.Int32,
	reactionCalls *atomic.Int32,
	hooks mockWebCacheHooks,
) *client.Client {
	t.Helper()

	auth := libgm.NewAuthData()
	auth.TachyonAuthToken = []byte("test-token")
	auth.Browser = &gmproto.Device{SourceID: "browser"}
	auth.Mobile = &gmproto.Device{SourceID: "mobile"}

	var (
		mu    sync.Mutex
		gmCli *libgm.Client
	)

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
				mu.Lock()
				c := gmCli
				mu.Unlock()

				switch rpcData.GetAction() {
				case gmproto.ActionType_GET_CONVERSATION:
					getConvCalls.Add(1)
					sendReply := true
					if hooks.onGetConv != nil {
						sendReply = hooks.onGetConv(req)
					}
					if !sendReply {
						break
					}
					plain, err := c.AuthData.RequestCrypto.Decrypt(rpcData.GetEncryptedProtoData())
					if err != nil {
						t.Fatalf("decrypt GetConversationRequest: %v", err)
					}
					var getReq gmproto.GetConversationRequest
					if err := proto.Unmarshal(plain, &getReq); err != nil {
						t.Fatalf("unmarshal GetConversationRequest: %v", err)
					}
					simNum := currentSIM.Load()
					go c.HandleRPCMsg(encodeReply(c, reqID, gmproto.ActionType_GET_CONVERSATION, &gmproto.GetConversationResponse{
						Conversation: &gmproto.Conversation{
							ConversationID: getReq.GetConversationID(),
							Participants: []*gmproto.Participant{{
								ID:         &gmproto.SmallInfo{Number: "+15550100100"},
								IsMe:       true,
								SimPayload: &gmproto.SIMPayload{Two: 1, SIMNumber: simNum},
							}},
						},
					}))
				case gmproto.ActionType_GET_OR_CREATE_CONVERSATION:
					simNum := currentSIM.Load()
					go c.HandleRPCMsg(encodeReply(c, reqID, gmproto.ActionType_GET_OR_CREATE_CONVERSATION, &gmproto.GetOrCreateConversationResponse{
						Status: gmproto.GetOrCreateConversationResponse_SUCCESS,
						Conversation: &gmproto.Conversation{
							ConversationID: "conv-new-created",
							Participants: []*gmproto.Participant{
								{
									ID:         &gmproto.SmallInfo{Number: "+15550100100"},
									IsMe:       true,
									SimPayload: &gmproto.SIMPayload{Two: 1, SIMNumber: simNum},
								},
								{
									ID:              &gmproto.SmallInfo{Number: "+15550100222"},
									FormattedNumber: "+1 555-010-0222",
									FullName:        "New Contact",
								},
							},
						},
					}))
				case gmproto.ActionType_SEND_MESSAGE:
					sendCalls.Add(1)
					if hooks.onSendMsg != nil && !hooks.onSendMsg(req) {
						break
					}
					plain, err := c.AuthData.RequestCrypto.Decrypt(rpcData.GetEncryptedProtoData())
					if err != nil {
						t.Fatalf("decrypt SendMessageRequest: %v", err)
					}
					var sendReq gmproto.SendMessageRequest
					if err := proto.Unmarshal(plain, &sendReq); err != nil {
						t.Fatalf("unmarshal SendMessageRequest: %v", err)
					}
					status := gmproto.SendMessageResponse_SUCCESS
					if sendReq.GetSIMPayload().GetSIMNumber() != currentSIM.Load() {
						status = gmproto.SendMessageResponse_FAILURE_2
					}
					go c.HandleRPCMsg(encodeReply(c, reqID, gmproto.ActionType_SEND_MESSAGE, &gmproto.SendMessageResponse{
						Status: status,
					}))
				case gmproto.ActionType_SEND_REACTION:
					reactionCalls.Add(1)
					plain, err := c.AuthData.RequestCrypto.Decrypt(rpcData.GetEncryptedProtoData())
					if err != nil {
						t.Fatalf("decrypt SendReactionRequest: %v", err)
					}
					var reactReq gmproto.SendReactionRequest
					if err := proto.Unmarshal(plain, &reactReq); err != nil {
						t.Fatalf("unmarshal SendReactionRequest: %v", err)
					}
					ok := reactReq.GetSIMPayload().GetSIMNumber() == currentSIM.Load()
					go c.HandleRPCMsg(encodeReply(c, reqID, gmproto.ActionType_SEND_REACTION, &gmproto.SendReactionResponse{
						Success: ok,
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
	return &client.Client{GM: gmCli, Logger: zerolog.Nop()}
}

func TestWebSendPathsShareCacheAndFallbackOnStaleSIM(t *testing.T) {
	store, err := db.New(":memory:")
	if err != nil {
		t.Fatalf("db.New: %v", err)
	}
	t.Cleanup(func() { store.Close() })

	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: "conv-web-cache",
		Name:           "Bob",
		SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertDraft(&db.Draft{
		DraftID:        "draft-web-cache",
		ConversationID: "conv-web-cache",
		Body:           "draft body",
	}); err != nil {
		t.Fatal(err)
	}

	var currentSIM, getConvCalls, sendCalls, reactionCalls atomic.Int32
	currentSIM.Store(1)
	cli := newMockGoogleWebCacheClient(t, &currentSIM, &getConvCalls, &sendCalls, &reactionCalls)
	sharedCache := app.NewGoogleConversationCache()

	handler := APIHandlerWithOptions(store, cli, zerolog.Nop(), nil, APIOptions{
		GoogleConvCache: sharedCache,
	})

	postJSON := func(path, payload string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7007"+path, strings.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		req.RemoteAddr = "127.0.0.1:12345"
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	// 1. Cold /api/send performs 1 GET_CONVERSATION.
	if rec := postJSON("/api/send", `{"conversation_id":"conv-web-cache","message":"hello 1"}`); rec.Code != http.StatusOK {
		t.Fatalf("first /api/send: %d %s", rec.Code, rec.Body.String())
	}
	if getConvCalls.Load() != 1 || sendCalls.Load() != 1 {
		t.Fatalf("after cold send: getConv=%d send=%d, want 1 and 1", getConvCalls.Load(), sendCalls.Load())
	}

	// 2. Warm /api/send and /api/react skip GET_CONVERSATION; /api/drafts/send always looks up before claiming.
	if rec := postJSON("/api/send", `{"conversation_id":"conv-web-cache","message":"hello 2"}`); rec.Code != http.StatusOK {
		t.Fatalf("warm /api/send: %d %s", rec.Code, rec.Body.String())
	}
	if rec := postJSON("/api/react", `{"conversation_id":"conv-web-cache","message_id":"msg-1","emoji":"👍","action":"add"}`); rec.Code != http.StatusOK {
		t.Fatalf("warm /api/react: %d %s", rec.Code, rec.Body.String())
	}
	if getConvCalls.Load() != 1 || sendCalls.Load() != 2 || reactionCalls.Load() != 1 {
		t.Fatalf("after warm sends: getConv=%d send=%d react=%d, want 1, 2, 1", getConvCalls.Load(), sendCalls.Load(), reactionCalls.Load())
	}
	if rec := postJSON("/api/drafts/send", `{"draft_id":"draft-web-cache","body":"draft body"}`); rec.Code != http.StatusOK {
		t.Fatalf("/api/drafts/send: %d %s", rec.Code, rec.Body.String())
	}
	if getConvCalls.Load() != 2 || sendCalls.Load() != 3 {
		t.Fatalf("after /api/drafts/send: getConv=%d send=%d, want 2 and 3", getConvCalls.Load(), sendCalls.Load())
	}

	// 3. Stale SIM on /api/send triggers 1 refresh + 1 retry and succeeds.
	currentSIM.Store(2)
	if rec := postJSON("/api/send", `{"conversation_id":"conv-web-cache","message":"after sim switch"}`); rec.Code != http.StatusOK {
		t.Fatalf("stale-SIM /api/send: %d %s", rec.Code, rec.Body.String())
	}
	if getConvCalls.Load() != 3 || sendCalls.Load() != 5 {
		t.Fatalf("after stale-SIM fallback: getConv=%d send=%d, want 3 and 5", getConvCalls.Load(), sendCalls.Load())
	}

	// 4. /api/new-conversation seeds cache so immediate /api/send skips GET_CONVERSATION.
	recNew := postJSON("/api/new-conversation", `{"phone_number":"+15550100222"}`)
	if recNew.Code != http.StatusOK {
		t.Fatalf("/api/new-conversation: %d %s", recNew.Code, recNew.Body.String())
	}
	var newResp struct {
		ConversationID string `json:"conversation_id"`
	}
	if err := json.Unmarshal(recNew.Body.Bytes(), &newResp); err != nil {
		t.Fatal(err)
	}
	if rec := postJSON("/api/send", `{"conversation_id":"`+newResp.ConversationID+`","message":"immediate"}`); rec.Code != http.StatusOK {
		t.Fatalf("send after new conversation: %d %s", rec.Code, rec.Body.String())
	}
	if getConvCalls.Load() != 3 {
		t.Fatalf("getConv=%d after new-conversation send, want 3 (seeded from GetOrCreateConversation)", getConvCalls.Load())
	}
}

func TestWebSendMediaUsesWarmCache(t *testing.T) {
	store, err := db.New(":memory:")
	if err != nil {
		t.Fatalf("db.New: %v", err)
	}
	t.Cleanup(func() { store.Close() })

	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: "conv-media-cache",
		Name:           "Bob",
		SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}

	origUpload := uploadGoogleMediaWeb
	uploadGoogleMediaWeb = func(_ context.Context, _ *client.Client, _ []byte, filename, mimeType string) (*gmproto.MediaContent, error) {
		return &gmproto.MediaContent{
			MediaID:       "media-web-1",
			MediaName:     filename,
			MimeType:      mimeType,
			DecryptionKey: []byte{1, 2, 3, 4},
		}, nil
	}
	t.Cleanup(func() { uploadGoogleMediaWeb = origUpload })

	var currentSIM, getConvCalls, sendCalls, reactionCalls atomic.Int32
	currentSIM.Store(1)
	cli := newMockGoogleWebCacheClient(t, &currentSIM, &getConvCalls, &sendCalls, &reactionCalls)
	sharedCache := app.NewGoogleConversationCache()
	sharedCache.Seed(&gmproto.Conversation{
		ConversationID: "conv-media-cache",
		Participants: []*gmproto.Participant{{
			ID:         &gmproto.SmallInfo{Number: "+15550100100"},
			IsMe:       true,
			SimPayload: &gmproto.SIMPayload{Two: 1, SIMNumber: 1},
		}},
	})

	handler := APIHandlerWithOptions(store, cli, zerolog.Nop(), nil, APIOptions{
		GoogleConvCache: sharedCache,
	})

	postMedia := func() *httptest.ResponseRecorder {
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		_ = mw.WriteField("conversation_id", "conv-media-cache")
		fw, _ := mw.CreateFormFile("file", "note.txt")
		_, _ = fw.Write([]byte("hi"))
		_ = mw.Close()

		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7007/api/send-media", &body)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		req.RemoteAddr = "127.0.0.1:12345"
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	// 1. Warm /api/send-media reaches SendMessage with 0 GET_CONVERSATION calls.
	rec := postMedia()
	if rec.Code != http.StatusOK {
		t.Fatalf("warm /api/send-media: status=%d body=%s, want 200", rec.Code, rec.Body.String())
	}
	if getConvCalls.Load() != 0 || sendCalls.Load() != 1 {
		t.Fatalf("warm /api/send-media: getConv=%d send=%d, want 0 and 1", getConvCalls.Load(), sendCalls.Load())
	}

	// 2. Stale SIM on /api/send-media refreshes once and retries send.
	currentSIM.Store(2)
	rec2 := postMedia()
	if rec2.Code != http.StatusOK {
		t.Fatalf("stale-SIM /api/send-media: status=%d body=%s, want 200", rec2.Code, rec2.Body.String())
	}
	if getConvCalls.Load() != 1 || sendCalls.Load() != 3 {
		t.Fatalf("stale-SIM /api/send-media: getConv=%d send=%d, want 1 and 3", getConvCalls.Load(), sendCalls.Load())
	}
}

func TestWebDraftSendLooksUpBeforeClaimAcrossSilentPhoneAndRestart(t *testing.T) {
	store, err := db.New(":memory:")
	if err != nil {
		t.Fatalf("db.New: %v", err)
	}
	t.Cleanup(func() { store.Close() })

	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: "conv-draft-guard",
		Name:           "Bob",
		SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}

	postDraft := func(handler http.Handler, ctx context.Context, draftID string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7007/api/drafts/send", strings.NewReader(`{"draft_id":"`+draftID+`","body":"draft body"}`)).WithContext(ctx)
		req.Header.Set("Content-Type", "application/json")
		req.RemoteAddr = "127.0.0.1:12345"
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	// Case 1: Phone never answers GetConversation even with warm cache -> no claim taken, retry succeeds (not 409).
	if err := store.UpsertDraft(&db.Draft{
		DraftID:        "draft-silent-1",
		ConversationID: "conv-draft-guard",
		Body:           "draft body",
	}); err != nil {
		t.Fatal(err)
	}
	var currentSIM, getConvCalls, sendCalls, reactionCalls atomic.Int32
	currentSIM.Store(2)
	sharedCache := app.NewGoogleConversationCache()
	sharedCache.Seed(&gmproto.Conversation{
		ConversationID: "conv-draft-guard",
		Participants: []*gmproto.Participant{{
			ID:         &gmproto.SmallInfo{Number: "+15550100100"},
			IsMe:       true,
			SimPayload: &gmproto.SIMPayload{Two: 1, SIMNumber: 1},
		}},
	})

	var dropFirstLookup atomic.Bool
	dropFirstLookup.Store(true)
	lookup1Started := make(chan struct{})
	ctx1, cancel1 := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel1()
	cli := newMockGoogleWebCacheClientWithHooks(t, &currentSIM, &getConvCalls, &sendCalls, &reactionCalls, mockWebCacheHooks{
		onGetConv: func(*http.Request) bool {
			if dropFirstLookup.Swap(false) {
				close(lookup1Started)
				return false
			}
			return true
		},
	})
	handler := APIHandlerWithOptions(store, cli, zerolog.Nop(), nil, APIOptions{
		GoogleConvCache: sharedCache,
	})
	rec1Ch := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		rec1Ch <- postDraft(handler, ctx1, "draft-silent-1")
	}()
	<-lookup1Started
	if key, kerr := store.GetOutgoingSendKey("internal/draft/draft-silent-1"); kerr != nil || key != nil {
		t.Fatalf("draft claim taken while silent lookup was in flight: (%+v, %v)", key, kerr)
	}
	rec1 := <-rec1Ch
	if rec1.Code != http.StatusBadGateway {
		t.Fatalf("silent-phone /api/drafts/send: status=%d body=%s, want 502", rec1.Code, rec1.Body.String())
	}
	if sendCalls.Load() != 0 {
		t.Fatalf("SendMessage called %d times while phone ignored GetConversation", sendCalls.Load())
	}
	recRetry := postDraft(handler, context.Background(), "draft-silent-1")
	if recRetry.Code != http.StatusOK {
		t.Fatalf("retried /api/drafts/send after silent phone: status=%d body=%s, want 200 (not 409)", recRetry.Code, recRetry.Body.String())
	}

	// Case 2: App "restarts" while lookup is in flight even with warm stale cache ->
	// fresh handler over same SQLite store sees no stranded claim and succeeds (not 409).
	if err := store.UpsertDraft(&db.Draft{
		DraftID:        "draft-restart-1",
		ConversationID: "conv-draft-guard",
		Body:           "draft body",
	}); err != nil {
		t.Fatal(err)
	}
	sharedCache.Seed(&gmproto.Conversation{
		ConversationID: "conv-draft-guard",
		Participants: []*gmproto.Participant{{
			ID:         &gmproto.SmallInfo{Number: "+15550100100"},
			IsMe:       true,
			SimPayload: &gmproto.SIMPayload{Two: 1, SIMNumber: 1},
		}},
	})
	ctx2, cancel2 := context.WithCancel(context.Background())
	lookup2Started := make(chan struct{})
	cliBeforeRestart := newMockGoogleWebCacheClientWithHooks(t, &currentSIM, &getConvCalls, &sendCalls, &reactionCalls, mockWebCacheHooks{
		onGetConv: func(*http.Request) bool {
			close(lookup2Started)
			return false
		},
	})
	handlerBeforeRestart := APIHandlerWithOptions(store, cliBeforeRestart, zerolog.Nop(), nil, APIOptions{
		GoogleConvCache: sharedCache,
	})
	recAbortCh := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		recAbortCh <- postDraft(handlerBeforeRestart, ctx2, "draft-restart-1")
	}()
	<-lookup2Started
	if key, kerr := store.GetOutgoingSendKey("internal/draft/draft-restart-1"); kerr != nil || key != nil {
		t.Fatalf("draft claim taken while canceled lookup was in flight: (%+v, %v)", key, kerr)
	}
	cancel2()
	recAbort := <-recAbortCh
	if recAbort.Code != http.StatusBadGateway {
		t.Fatalf("aborted lookup /api/drafts/send: status=%d body=%s, want 502", recAbort.Code, recAbort.Body.String())
	}
	cliAfterRestart := newMockGoogleWebCacheClient(t, &currentSIM, &getConvCalls, &sendCalls, &reactionCalls)
	handlerAfterRestart := APIHandlerWithOptions(store, cliAfterRestart, zerolog.Nop(), nil, APIOptions{
		GoogleConvCache: app.NewGoogleConversationCache(),
	})
	recAfterRestart := postDraft(handlerAfterRestart, context.Background(), "draft-restart-1")
	if recAfterRestart.Code == http.StatusConflict {
		t.Fatalf("retried /api/drafts/send after restart returned 409 Conflict; draft claim was stranded")
	}
	if recAfterRestart.Code != http.StatusOK {
		t.Fatalf("retried /api/drafts/send after restart: status=%d body=%s, want 200", recAfterRestart.Code, recAfterRestart.Body.String())
	}
}

func TestWebSendReleasesClaimOnRefreshDeadlineAbort(t *testing.T) {
	store, err := db.New(":memory:")
	if err != nil {
		t.Fatalf("db.New: %v", err)
	}
	t.Cleanup(func() { store.Close() })

	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: "conv-send-abort",
		Name:           "Bob",
		SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}

	var currentSIM, getConvCalls, sendCalls, reactionCalls atomic.Int32
	currentSIM.Store(2) // Cache holds stale SIM 1 so initial attempt fails and triggers refresh.
	sharedCache := app.NewGoogleConversationCache()
	sharedCache.Seed(&gmproto.Conversation{
		ConversationID: "conv-send-abort",
		Participants: []*gmproto.Participant{{
			ID:         &gmproto.SmallInfo{Number: "+15550100100"},
			IsMe:       true,
			SimPayload: &gmproto.SIMPayload{Two: 1, SIMNumber: 1},
		}},
	})

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()

	cli := newMockGoogleWebCacheClient(t, &currentSIM, &getConvCalls, &sendCalls, &reactionCalls, func() {
		<-ctx.Done()
	})
	handler := APIHandlerWithOptions(store, cli, zerolog.Nop(), nil, APIOptions{
		GoogleConvCache: sharedCache,
	})

	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7007/api/send", strings.NewReader(`{"conversation_id":"conv-send-abort","message":"hello","idempotency_key":"key-abort-1"}`)).WithContext(ctx)
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = "127.0.0.1:12345"
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), "Google Messages is offline") {
		t.Fatalf("aborted /api/send: status=%d body=%s, want 502 offline error", rec.Code, rec.Body.String())
	}

	// Retry with same idempotency key must NOT return 409 Conflict — the claim must have been released.
	req2 := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7007/api/send", strings.NewReader(`{"conversation_id":"conv-send-abort","message":"hello","idempotency_key":"key-abort-1"}`))
	req2.Header.Set("Content-Type", "application/json")
	req2.RemoteAddr = "127.0.0.1:12345"
	rec2 := httptest.NewRecorder()
	handler.ServeHTTP(rec2, req2)
	if rec2.Code == http.StatusConflict {
		t.Fatalf("retried /api/send returned 409 Conflict; idempotency claim was permanently stranded")
	}
	if rec2.Code != http.StatusOK {
		t.Fatalf("retried /api/send: status=%d body=%s, want 200", rec2.Code, rec2.Body.String())
	}
}

func TestWebNewConversationDoesNotOverwriteNewerLiveSnapshot(t *testing.T) {
	store, err := db.New(":memory:")
	if err != nil {
		t.Fatalf("db.New: %v", err)
	}
	t.Cleanup(func() { store.Close() })

	sharedCache := app.NewGoogleConversationCache()
	origCreate := getOrCreateGoogleConversationWeb
	getOrCreateGoogleConversationWeb = func(_ context.Context, _ *client.Client, _ string) (*gmproto.GetOrCreateConversationResponse, error) {
		// Simulate live DataEvent delivering SIM 2 while GetOrCreateConversation is in flight.
		sharedCache.HandleSnapshot(&gmproto.Conversation{
			ConversationID: "conv-new-created",
			Participants: []*gmproto.Participant{{
				ID:         &gmproto.SmallInfo{Number: "+15550100100"},
				IsMe:       true,
				SimPayload: &gmproto.SIMPayload{Two: 1, SIMNumber: 2},
			}},
		})
		return &gmproto.GetOrCreateConversationResponse{
			Status: gmproto.GetOrCreateConversationResponse_SUCCESS,
			Conversation: &gmproto.Conversation{
				ConversationID: "conv-new-created",
				Participants: []*gmproto.Participant{{
					ID:         &gmproto.SmallInfo{Number: "+15550100100"},
					IsMe:       true,
					SimPayload: &gmproto.SIMPayload{Two: 1, SIMNumber: 1},
				}},
			},
		}, nil
	}
	t.Cleanup(func() { getOrCreateGoogleConversationWeb = origCreate })

	var currentSIM, getConvCalls, sendCalls, reactionCalls atomic.Int32
	currentSIM.Store(2)
	cli := newMockGoogleWebCacheClient(t, &currentSIM, &getConvCalls, &sendCalls, &reactionCalls)
	handler := APIHandlerWithOptions(store, cli, zerolog.Nop(), nil, APIOptions{
		GoogleConvCache: sharedCache,
	})

	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7007/api/new-conversation", strings.NewReader(`{"phone_number":"+15550100222"}`))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = "127.0.0.1:12345"
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("/api/new-conversation: %d %s", rec.Code, rec.Body.String())
	}
	if meta, ok := sharedCache.Lookup("conv-new-created"); !ok || meta.SIMPayload.GetSIMNumber() != 2 {
		t.Fatalf("/api/new-conversation overwrote newer live snapshot: ok=%v meta=%+v", ok, meta)
	}
}

func TestWebReactAccountSwitchClearsWholeCache(t *testing.T) {
	store, err := db.New(":memory:")
	if err != nil {
		t.Fatalf("db.New: %v", err)
	}
	t.Cleanup(func() { store.Close() })

	sharedCache := app.NewGoogleConversationCache()
	sharedCache.Seed(&gmproto.Conversation{
		ConversationID: "conv-other-warm",
		Participants: []*gmproto.Participant{{
			ID:         &gmproto.SmallInfo{Number: "+15550100100"},
			IsMe:       true,
			SimPayload: &gmproto.SIMPayload{Two: 1, SIMNumber: 1},
		}},
	})

	auth := libgm.NewAuthData()
	auth.TachyonAuthToken = []byte("test-token")
	auth.Browser = &gmproto.Device{SourceID: "browser"}
	auth.Mobile = &gmproto.Device{SourceID: "mobile"}

	var (
		mu    sync.Mutex
		gmCli *libgm.Client
	)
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
				mu.Lock()
				c := gmCli
				mu.Unlock()
				// Account-container-only GAIA_1 frame without EncryptedData triggers
				// libgm.ErrNoResponsePayload with AccountSwitch=true immediately.
				acctPlain, err := proto.Marshal(&gmproto.EncryptedData2Container{
					AccountChange: &gmproto.AccountChangeOrSomethingEvent{Account: "user@example.com"},
				})
				if err != nil {
					t.Fatalf("marshal account container: %v", err)
				}
				acctEnc, err := c.AuthData.RequestCrypto.Encrypt(acctPlain)
				if err != nil {
					t.Fatalf("encrypt account container: %v", err)
				}
				respData, _ := proto.Marshal(&gmproto.RPCMessageData{
					SessionID:      reqID,
					Action:         rpcData.GetAction(),
					EncryptedData2: acctEnc,
				})
				go c.HandleRPCMsg(&gmproto.IncomingRPCMessage{
					ResponseID:  "resp-" + reqID,
					BugleRoute:  gmproto.BugleRoute_DataEvent,
					MessageType: gmproto.MessageType_GAIA_1,
					MessageData: respData,
				})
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
	handler := APIHandlerWithOptions(store, cli, zerolog.Nop(), nil, APIOptions{
		GoogleConvCache: sharedCache,
	})

	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7007/api/react", strings.NewReader(`{"conversation_id":"conv-cold-switch","message_id":"msg-1","emoji":"👍","action":"add"}`))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = "127.0.0.1:12345"
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if _, ok := sharedCache.Lookup("conv-other-warm"); ok {
		t.Fatal("AccountSwitch during /api/react must clear whole cache")
	}
}

func TestWebReactAbortsOnRefreshDeadlineInsteadOfReturning200(t *testing.T) {
	store, err := db.New(":memory:")
	if err != nil {
		t.Fatalf("db.New: %v", err)
	}
	t.Cleanup(func() { store.Close() })

	sharedCache := app.NewGoogleConversationCache()
	sharedCache.Seed(&gmproto.Conversation{
		ConversationID: "conv-react-abort",
		Participants: []*gmproto.Participant{{
			ID:         &gmproto.SmallInfo{Number: "+15550100100"},
			IsMe:       true,
			SimPayload: &gmproto.SIMPayload{Two: 1, SIMNumber: 1},
		}},
	})

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()

	var currentSIM, getConvCalls, sendCalls, reactionCalls atomic.Int32
	currentSIM.Store(2)
	cli := newMockGoogleWebCacheClient(t, &currentSIM, &getConvCalls, &sendCalls, &reactionCalls, func() {
		<-ctx.Done()
	})
	handler := APIHandlerWithOptions(store, cli, zerolog.Nop(), nil, APIOptions{
		GoogleConvCache: sharedCache,
	})
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7007/api/react", strings.NewReader(`{"conversation_id":"conv-react-abort","message_id":"msg-1","emoji":"👍","action":"add"}`)).WithContext(ctx)
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = "127.0.0.1:12345"
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("aborted /api/react: status=%d body=%s, want 502", rec.Code, rec.Body.String())
	}
}

func TestWebKeyedSendsLookUpFirstAndKeepClaimAfterUnansweredSend(t *testing.T) {
	seedWarm := func(cache *app.GoogleConversationCache, convID string) {
		cache.Seed(&gmproto.Conversation{
			ConversationID: convID,
			Participants: []*gmproto.Participant{{
				ID:         &gmproto.SmallInfo{Number: "+15550100100"},
				IsMe:       true,
				SimPayload: &gmproto.SIMPayload{Two: 1, SIMNumber: 1},
			}},
		})
	}

	t.Run("Text", func(t *testing.T) {
		store, err := db.New(":memory:")
		if err != nil {
			t.Fatalf("db.New: %v", err)
		}
		t.Cleanup(func() { store.Close() })
		if err := store.UpsertConversation(&db.Conversation{
			ConversationID: "conv-keyed-text",
			Name:           "Bob",
			SourcePlatform: "sms",
		}); err != nil {
			t.Fatal(err)
		}

		var currentSIM, getConvCalls, sendCalls, reactionCalls atomic.Int32
		currentSIM.Store(1)
		var dropLookup, dropSend atomic.Bool
		dropLookup.Store(true)
		cli := newMockGoogleWebCacheClientWithHooks(t, &currentSIM, &getConvCalls, &sendCalls, &reactionCalls, mockWebCacheHooks{
			onGetConv: func(*http.Request) bool {
				return !dropLookup.Load()
			},
			onSendMsg: func(*http.Request) bool {
				return !dropSend.Load()
			},
		})
		cli.GM.SetResponseHardTimeout(40 * time.Millisecond)

		sharedCache := app.NewGoogleConversationCache()
		seedWarm(sharedCache, "conv-keyed-text")
		handler := APIHandlerWithOptions(store, cli, zerolog.Nop(), nil, APIOptions{
			GoogleConvCache: sharedCache,
		})

		postSend := func(ctx context.Context, key string) *httptest.ResponseRecorder {
			req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7007/api/send",
				strings.NewReader(`{"conversation_id":"conv-keyed-text","message":"hello","idempotency_key":"`+key+`"}`)).WithContext(ctx)
			req.Header.Set("Content-Type", "application/json")
			req.RemoteAddr = "127.0.0.1:12345"
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			return rec
		}

		// 1. Offline phone during lookup with warm cache -> lookup fails first, key is released, retry succeeds (not 409).
		ctxOffline, cancelOffline := context.WithTimeout(context.Background(), 60*time.Millisecond)
		defer cancelOffline()
		recOffline := postSend(ctxOffline, "key-text-offline-1")
		if recOffline.Code != http.StatusBadGateway {
			t.Fatalf("offline lookup /api/send: status=%d body=%s, want 502", recOffline.Code, recOffline.Body.String())
		}
		if getConvCalls.Load() != 1 || sendCalls.Load() != 0 {
			t.Fatalf("offline lookup counts: getConv=%d send=%d, want 1 and 0", getConvCalls.Load(), sendCalls.Load())
		}
		if key, kerr := store.GetOutgoingSendKey("key-text-offline-1"); kerr != nil || key != nil {
			t.Fatalf("expected released key after offline lookup, got (%+v, %v)", key, kerr)
		}

		dropLookup.Store(false)
		recRecovered := postSend(context.Background(), "key-text-offline-1")
		if recRecovered.Code != http.StatusOK {
			t.Fatalf("retried /api/send after offline lookup: status=%d body=%s, want 200 (not 409)", recRecovered.Code, recRecovered.Body.String())
		}

		// 2. Lookup answers, SendMessage goes unanswered -> key stays claimed as failed so retry returns 409.
		dropSend.Store(true)
		recUnanswered := postSend(context.Background(), "key-text-unanswered-1")
		if recUnanswered.Code != http.StatusBadGateway {
			t.Fatalf("unanswered SendMessage /api/send: status=%d body=%s, want 502", recUnanswered.Code, recUnanswered.Body.String())
		}
		sendsBeforeRetry := sendCalls.Load()
		recDup := postSend(context.Background(), "key-text-unanswered-1")
		if recDup.Code != http.StatusConflict {
			t.Fatalf("retry after unanswered SendMessage: status=%d body=%s, want 409 Conflict", recDup.Code, recDup.Body.String())
		}
		if sendCalls.Load() != sendsBeforeRetry {
			t.Fatalf("SendMessage called again on 409 retry: %d -> %d", sendsBeforeRetry, sendCalls.Load())
		}
	})

	t.Run("Media", func(t *testing.T) {
		store, err := db.New(":memory:")
		if err != nil {
			t.Fatalf("db.New: %v", err)
		}
		t.Cleanup(func() { store.Close() })
		if err := store.UpsertConversation(&db.Conversation{
			ConversationID: "conv-keyed-media",
			Name:           "Bob",
			SourcePlatform: "sms",
		}); err != nil {
			t.Fatal(err)
		}

		var uploadCalls atomic.Int32
		origUpload := uploadGoogleMediaWeb
		uploadGoogleMediaWeb = func(_ context.Context, _ *client.Client, _ []byte, filename, mimeType string) (*gmproto.MediaContent, error) {
			uploadCalls.Add(1)
			return &gmproto.MediaContent{
				MediaID:       "media-keyed-1",
				MediaName:     filename,
				MimeType:      mimeType,
				DecryptionKey: []byte{1, 2, 3, 4},
			}, nil
		}
		t.Cleanup(func() { uploadGoogleMediaWeb = origUpload })

		var currentSIM, getConvCalls, sendCalls, reactionCalls atomic.Int32
		currentSIM.Store(1)
		var dropLookup, dropSend atomic.Bool
		dropLookup.Store(true)
		cli := newMockGoogleWebCacheClientWithHooks(t, &currentSIM, &getConvCalls, &sendCalls, &reactionCalls, mockWebCacheHooks{
			onGetConv: func(*http.Request) bool {
				return !dropLookup.Load()
			},
			onSendMsg: func(*http.Request) bool {
				return !dropSend.Load()
			},
		})
		cli.GM.SetResponseHardTimeout(40 * time.Millisecond)

		sharedCache := app.NewGoogleConversationCache()
		seedWarm(sharedCache, "conv-keyed-media")
		handler := APIHandlerWithOptions(store, cli, zerolog.Nop(), nil, APIOptions{
			GoogleConvCache: sharedCache,
		})

		postMedia := func(ctx context.Context, key string) *httptest.ResponseRecorder {
			var body bytes.Buffer
			mw := multipart.NewWriter(&body)
			_ = mw.WriteField("conversation_id", "conv-keyed-media")
			_ = mw.WriteField("idempotency_key", key)
			fw, _ := mw.CreateFormFile("file", "note.txt")
			_, _ = fw.Write([]byte("hi"))
			_ = mw.Close()

			req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7007/api/send-media", &body).WithContext(ctx)
			req.Header.Set("Content-Type", mw.FormDataContentType())
			req.RemoteAddr = "127.0.0.1:12345"
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			return rec
		}

		// 1. Offline phone during lookup with warm cache -> lookup fails before upload/send, key released, retry succeeds.
		ctxOffline, cancelOffline := context.WithTimeout(context.Background(), 60*time.Millisecond)
		defer cancelOffline()
		recOffline := postMedia(ctxOffline, "key-media-offline-1")
		if recOffline.Code != http.StatusBadGateway {
			t.Fatalf("offline lookup /api/send-media: status=%d body=%s, want 502", recOffline.Code, recOffline.Body.String())
		}
		if getConvCalls.Load() != 1 || uploadCalls.Load() != 0 || sendCalls.Load() != 0 {
			t.Fatalf("offline lookup counts: getConv=%d uploads=%d send=%d, want 1, 0, 0",
				getConvCalls.Load(), uploadCalls.Load(), sendCalls.Load())
		}
		if key, kerr := store.GetOutgoingSendKey("key-media-offline-1"); kerr != nil || key != nil {
			t.Fatalf("expected released key after offline media lookup, got (%+v, %v)", key, kerr)
		}

		dropLookup.Store(false)
		recRecovered := postMedia(context.Background(), "key-media-offline-1")
		if recRecovered.Code != http.StatusOK {
			t.Fatalf("retried /api/send-media after offline lookup: status=%d body=%s, want 200 (not 409)", recRecovered.Code, recRecovered.Body.String())
		}

		// 2. Lookup answers, SendMessage goes unanswered -> key stays claimed so retry returns 409.
		dropSend.Store(true)
		recUnanswered := postMedia(context.Background(), "key-media-unanswered-1")
		if recUnanswered.Code != http.StatusBadGateway {
			t.Fatalf("unanswered SendMessage /api/send-media: status=%d body=%s, want 502", recUnanswered.Code, recUnanswered.Body.String())
		}
		sendsBeforeRetry := sendCalls.Load()
		recDup := postMedia(context.Background(), "key-media-unanswered-1")
		if recDup.Code != http.StatusConflict {
			t.Fatalf("retry after unanswered SendMessage /api/send-media: status=%d body=%s, want 409 Conflict", recDup.Code, recDup.Body.String())
		}
		if sendCalls.Load() != sendsBeforeRetry {
			t.Fatalf("SendMessage called again on 409 media retry: %d -> %d", sendsBeforeRetry, sendCalls.Load())
		}
	})
}
