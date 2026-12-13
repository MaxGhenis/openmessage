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

func newMockGoogleWebCacheClient(
	t *testing.T,
	currentSIM *atomic.Int32,
	getConvCalls *atomic.Int32,
	sendCalls *atomic.Int32,
	reactionCalls *atomic.Int32,
	beforeGetConv ...func(),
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
					for _, hook := range beforeGetConv {
						if hook != nil {
							hook()
						}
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

	// 2. Warm /api/send, /api/drafts/send, and /api/react all skip GET_CONVERSATION.
	if rec := postJSON("/api/send", `{"conversation_id":"conv-web-cache","message":"hello 2"}`); rec.Code != http.StatusOK {
		t.Fatalf("warm /api/send: %d %s", rec.Code, rec.Body.String())
	}
	if rec := postJSON("/api/drafts/send", `{"draft_id":"draft-web-cache","body":"draft body"}`); rec.Code != http.StatusOK {
		t.Fatalf("warm /api/drafts/send: %d %s", rec.Code, rec.Body.String())
	}
	if rec := postJSON("/api/react", `{"conversation_id":"conv-web-cache","message_id":"msg-1","emoji":"👍","action":"add"}`); rec.Code != http.StatusOK {
		t.Fatalf("warm /api/react: %d %s", rec.Code, rec.Body.String())
	}
	if getConvCalls.Load() != 1 || sendCalls.Load() != 3 || reactionCalls.Load() != 1 {
		t.Fatalf("after warm sends: getConv=%d send=%d react=%d, want 1, 3, 1", getConvCalls.Load(), sendCalls.Load(), reactionCalls.Load())
	}

	// 3. Stale SIM on /api/send triggers 1 refresh + 1 retry and succeeds.
	currentSIM.Store(2)
	if rec := postJSON("/api/send", `{"conversation_id":"conv-web-cache","message":"after sim switch"}`); rec.Code != http.StatusOK {
		t.Fatalf("stale-SIM /api/send: %d %s", rec.Code, rec.Body.String())
	}
	if getConvCalls.Load() != 2 || sendCalls.Load() != 5 {
		t.Fatalf("after stale-SIM fallback: getConv=%d send=%d, want 2 and 5", getConvCalls.Load(), sendCalls.Load())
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
	if getConvCalls.Load() != 2 {
		t.Fatalf("getConv=%d after new-conversation send, want 2 (seeded from GetOrCreateConversation)", getConvCalls.Load())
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

func TestWebDraftSendReleasesClaimOnRefreshDeadlineAbort(t *testing.T) {
	store, err := db.New(":memory:")
	if err != nil {
		t.Fatalf("db.New: %v", err)
	}
	t.Cleanup(func() { store.Close() })

	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: "conv-draft-abort",
		Name:           "Bob",
		SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertDraft(&db.Draft{
		DraftID:        "draft-abort-1",
		ConversationID: "conv-draft-abort",
		Body:           "draft body",
	}); err != nil {
		t.Fatal(err)
	}

	var currentSIM, getConvCalls, sendCalls, reactionCalls atomic.Int32
	currentSIM.Store(2) // Cache holds stale SIM 1 so initial attempt fails and triggers refresh.
	sharedCache := app.NewGoogleConversationCache()
	sharedCache.Seed(&gmproto.Conversation{
		ConversationID: "conv-draft-abort",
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

	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7007/api/drafts/send", strings.NewReader(`{"draft_id":"draft-abort-1","body":"draft body"}`)).WithContext(ctx)
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = "127.0.0.1:12345"
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), "Google Messages is offline") {
		t.Fatalf("aborted /api/drafts/send: status=%d body=%s, want 502 offline error", rec.Code, rec.Body.String())
	}

	// Retry must NOT return 409 Conflict — the draft claim must have been released.
	req2 := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7007/api/drafts/send", strings.NewReader(`{"draft_id":"draft-abort-1","body":"draft body"}`))
	req2.Header.Set("Content-Type", "application/json")
	req2.RemoteAddr = "127.0.0.1:12345"
	rec2 := httptest.NewRecorder()
	handler.ServeHTTP(rec2, req2)
	if rec2.Code == http.StatusConflict {
		t.Fatalf("retried /api/drafts/send returned 409 Conflict; draft claim was permanently stranded")
	}
	if rec2.Code != http.StatusOK {
		t.Fatalf("retried /api/drafts/send: status=%d body=%s, want 200", rec2.Code, rec2.Body.String())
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
