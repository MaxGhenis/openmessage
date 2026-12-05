package web

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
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

func TestGoogleSendUsesUUIDWireTmpIDAndCleansUpWebPlaceholderOnEcho(t *testing.T) {
	store, err := db.New(":memory:")
	if err != nil {
		t.Fatalf("db.New: %v", err)
	}
	t.Cleanup(func() { store.Close() })

	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: "conv-google-tmp",
		Name:           "Bob",
		SourcePlatform: "sms",
	}); err != nil {
		t.Fatalf("UpsertConversation: %v", err)
	}
	if err := store.UpsertDraft(&db.Draft{
		DraftID:        "draft-uuid-test",
		ConversationID: "conv-google-tmp",
		Body:           "draft hello",
		CreatedAt:      time.Now().UnixMilli(),
	}); err != nil {
		t.Fatalf("UpsertDraft: %v", err)
	}

	auth := libgm.NewAuthData()
	auth.TachyonAuthToken = []byte("test-token")
	auth.Browser = &gmproto.Device{SourceID: "browser"}
	auth.Mobile = &gmproto.Device{SourceID: "mobile"}

	var (
		clientMu    sync.Mutex
		gmCli       *libgm.Client
		capturedMu  sync.Mutex
		capturedReq []*gmproto.SendMessageRequest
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
				clientMu.Lock()
				c := gmCli
				clientMu.Unlock()

				switch rpcData.GetAction() {
				case gmproto.ActionType_GET_CONVERSATION:
					go c.HandleRPCMsg(encodeReply(c, reqID, gmproto.ActionType_GET_CONVERSATION, &gmproto.GetConversationResponse{
						Conversation: &gmproto.Conversation{
							ConversationID: "conv-google-tmp",
							Participants:   []*gmproto.Participant{{ID: &gmproto.SmallInfo{Number: "+15550100100"}, IsMe: true}},
						},
					}))
				case gmproto.ActionType_SEND_MESSAGE:
					plain, err := c.AuthData.RequestCrypto.Decrypt(rpcData.GetEncryptedProtoData())
					if err != nil {
						t.Fatalf("decrypt SendMessageRequest: %v", err)
					}
					var sendReq gmproto.SendMessageRequest
					if err := proto.Unmarshal(plain, &sendReq); err != nil {
						t.Fatalf("unmarshal SendMessageRequest: %v", err)
					}
					capturedMu.Lock()
					capturedReq = append(capturedReq, &sendReq)
					capturedMu.Unlock()

					go c.HandleRPCMsg(encodeReply(c, reqID, gmproto.ActionType_SEND_MESSAGE, &gmproto.SendMessageResponse{
						Status: gmproto.SendMessageResponse_SUCCESS,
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
	eventHandler := &client.EventHandler{Store: store, Logger: zerolog.Nop()}
	handler := APIHandlerWithOptions(store, cli, zerolog.Nop(), nil, APIOptions{})

	post := func(path, payload string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7007"+path, strings.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		req.RemoteAddr = "127.0.0.1:12345"
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	// 1. Web UI /api/send with tmp_mx... idempotency_key.
	rec := post("/api/send", `{"conversation_id":"conv-google-tmp","message":"web hello","idempotency_key":"tmp_mx_web_1"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("/api/send status = %d (%s), want 200", rec.Code, rec.Body.String())
	}
	// 2. /api/drafts/send.
	recDraft := post("/api/drafts/send", `{"draft_id":"draft-uuid-test","body":"draft hello"}`)
	if recDraft.Code != http.StatusOK {
		t.Fatalf("/api/drafts/send status = %d (%s), want 200", recDraft.Code, recDraft.Body.String())
	}

	capturedMu.Lock()
	reqs := append([]*gmproto.SendMessageRequest(nil), capturedReq...)
	capturedMu.Unlock()
	if len(reqs) != 2 {
		t.Fatalf("captured %d SendMessageRequests, want 2", len(reqs))
	}

	for i, r := range reqs {
		wireID := r.GetTmpID()
		if !app.IsUUID(wireID) {
			t.Fatalf("req[%d].TmpID = %q, want canonical UUID on Google wire", i, wireID)
		}
		if r.GetMessagePayload().GetTmpID() != wireID || r.GetMessagePayload().GetTmpID2() != wireID {
			t.Fatalf("req[%d] MessagePayload TmpID mismatch: (%q, %q) != %q",
				i, r.GetMessagePayload().GetTmpID(), r.GetMessagePayload().GetTmpID2(), wireID)
		}
	}

	// Both local tmp_ placeholders exist before echoes arrive.
	for _, localID := range []string{"tmp_mx_web_1", "tmp_draft_draft-uuid-test"} {
		if m, err := store.GetMessageByID(localID); err != nil || m == nil {
			t.Fatalf("expected placeholder %s in store before echo (m=%v err=%v)", localID, m, err)
		}
	}

	// Simulate Google echoing both messages with the wire UUID TmpIDs.
	eventHandler.Handle(&libgm.WrappedMessage{
		Message: &gmproto.Message{
			MessageID:      "18001",
			ConversationID: "conv-google-tmp",
			Timestamp:      time.Now().UnixMicro(),
			TmpID:          reqs[0].GetTmpID(),
			SenderParticipant: &gmproto.Participant{
				IsMe: true, FullName: "Me", ID: &gmproto.SmallInfo{Number: "+15550100100"},
			},
			MessageStatus: &gmproto.MessageStatus{Status: gmproto.MessageStatusType_OUTGOING_DELIVERED},
			MessageInfo: []*gmproto.MessageInfo{{
				Data: &gmproto.MessageInfo_MessageContent{MessageContent: &gmproto.MessageContent{Content: "web hello"}},
			}},
		},
	})
	eventHandler.Handle(&libgm.WrappedMessage{
		Message: &gmproto.Message{
			MessageID:      "18002",
			ConversationID: "conv-google-tmp",
			Timestamp:      time.Now().Add(time.Millisecond).UnixMicro(),
			TmpID:          reqs[1].GetTmpID(),
			SenderParticipant: &gmproto.Participant{
				IsMe: true, FullName: "Me", ID: &gmproto.SmallInfo{Number: "+15550100100"},
			},
			MessageStatus: &gmproto.MessageStatus{Status: gmproto.MessageStatusType_OUTGOING_DELIVERED},
			MessageInfo: []*gmproto.MessageInfo{{
				Data: &gmproto.MessageInfo_MessageContent{MessageContent: &gmproto.MessageContent{Content: "draft hello"}},
			}},
		},
	})

	// Check /api/conversations/conv-google-tmp/messages has only the 2 canonical rows (no tmp_ rows).
	getReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7007/api/conversations/conv-google-tmp/messages", nil)
	getRec := httptest.NewRecorder()
	handler.ServeHTTP(getRec, getReq)
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET messages status = %d", getRec.Code)
	}
	var gotMsgs []db.Message
	if err := json.Unmarshal(getRec.Body.Bytes(), &gotMsgs); err != nil {
		t.Fatalf("decode messages: %v", err)
	}
	if len(gotMsgs) != 2 {
		t.Fatalf("got %d messages in thread after echoes, want 2 (got %+v)", len(gotMsgs), gotMsgs)
	}
	for _, m := range gotMsgs {
		if strings.HasPrefix(m.MessageID, "tmp_") {
			t.Fatalf("unexpected tmp_ message left in thread: %+v", m)
		}
	}
}
