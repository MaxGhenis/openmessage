package web

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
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

func newMockGoogleWebClient(t *testing.T, conversationID string) (*libgm.Client, func() []*gmproto.SendMessageRequest) {
	return newMockGoogleWebClientWithHook(t, conversationID, nil)
}

func newMockGoogleWebClientWithHook(
	t *testing.T,
	conversationID string,
	onSend func(*gmproto.SendMessageRequest) gmproto.SendMessageResponse_Status,
) (*libgm.Client, func() []*gmproto.SendMessageRequest) {
	t.Helper()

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
							ConversationID: conversationID,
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

					status := gmproto.SendMessageResponse_SUCCESS
					if onSend != nil {
						status = onSend(&sendReq)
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

	return gmCli, func() []*gmproto.SendMessageRequest {
		capturedMu.Lock()
		defer capturedMu.Unlock()
		return append([]*gmproto.SendMessageRequest(nil), capturedReq...)
	}
}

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

	gmCli, snapshotReqs := newMockGoogleWebClient(t, "conv-google-tmp")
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
	if rec := post("/api/send", `{"conversation_id":"conv-google-tmp","message":"web hello","idempotency_key":"tmp_mx_web_1"}`); rec.Code != http.StatusOK {
		t.Fatalf("/api/send status = %d (%s), want 200", rec.Code, rec.Body.String())
	}
	// 2. /api/drafts/send.
	if rec := post("/api/drafts/send", `{"draft_id":"draft-uuid-test","body":"draft hello"}`); rec.Code != http.StatusOK {
		t.Fatalf("/api/drafts/send status = %d (%s), want 200", rec.Code, rec.Body.String())
	}
	// 3. /api/send with uppercase canonical UUID idempotency_key: wire TmpID is a fresh UUID,
	// local placeholder uses collision-free tmp_key_ prefix.
	const upperUUID = "550E8400-E29B-41D4-A716-446655440000"
	if rec := post("/api/send", `{"conversation_id":"conv-google-tmp","message":"uuid key hello","idempotency_key":"`+upperUUID+`"}`); rec.Code != http.StatusOK {
		t.Fatalf("/api/send(uuid) status = %d (%s), want 200", rec.Code, rec.Body.String())
	}

	reqs := snapshotReqs()
	if len(reqs) != 3 {
		t.Fatalf("captured %d SendMessageRequests, want 3", len(reqs))
	}
	seenWire := map[string]bool{}
	for i, r := range reqs {
		wireID := r.GetTmpID()
		if !app.IsUUID(wireID) {
			t.Fatalf("req[%d].TmpID = %q, want canonical UUID on Google wire", i, wireID)
		}
		if seenWire[wireID] {
			t.Fatalf("req[%d].TmpID = %q collided with prior request", i, wireID)
		}
		seenWire[wireID] = true
		if r.GetMessagePayload().GetTmpID() != wireID || r.GetMessagePayload().GetTmpID2() != wireID {
			t.Fatalf("req[%d] MessagePayload TmpID mismatch: (%q, %q) != %q",
				i, r.GetMessagePayload().GetTmpID(), r.GetMessagePayload().GetTmpID2(), wireID)
		}
	}

	// All local placeholders exist with tmp_ prefix before echoes arrive.
	for _, localID := range []string{"tmp_mx_web_1", "tmp_draft_draft-uuid-test", "tmp_key_" + upperUUID} {
		if m, err := store.GetMessageByID(localID); err != nil || m == nil {
			t.Fatalf("expected placeholder %s in store before echo (m=%v err=%v)", localID, m, err)
		}
	}

	// Simulate Google echoing all three messages with the wire UUID TmpIDs.
	for idx, tc := range []struct {
		id   string
		body string
		tmp  string
	}{
		{id: "18001", body: "web hello", tmp: reqs[0].GetTmpID()},
		{id: "18002", body: "draft hello", tmp: reqs[1].GetTmpID()},
		{id: "18003", body: "uuid key hello", tmp: reqs[2].GetTmpID()},
	} {
		eventHandler.Handle(&libgm.WrappedMessage{
			Message: &gmproto.Message{
				MessageID:      tc.id,
				ConversationID: "conv-google-tmp",
				Timestamp:      time.Now().Add(time.Duration(idx) * time.Millisecond).UnixMicro(),
				TmpID:          tc.tmp,
				SenderParticipant: &gmproto.Participant{
					IsMe: true, FullName: "Me", ID: &gmproto.SmallInfo{Number: "+15550100100"},
				},
				MessageStatus: &gmproto.MessageStatus{Status: gmproto.MessageStatusType_OUTGOING_DELIVERED},
				MessageInfo: []*gmproto.MessageInfo{{
					Data: &gmproto.MessageInfo_MessageContent{MessageContent: &gmproto.MessageContent{Content: tc.body}},
				}},
			},
		})
	}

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
	if len(gotMsgs) != 3 {
		t.Fatalf("got %d messages in thread after echoes, want 3 (got %+v)", len(gotMsgs), gotMsgs)
	}
	for _, m := range gotMsgs {
		if strings.HasPrefix(m.MessageID, "tmp_") {
			t.Fatalf("unexpected tmp_ message left in thread: %+v", m)
		}
	}
}

func TestGoogleSendKeyNamespacesPreventCollisions(t *testing.T) {
	store, err := db.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	const convID = "conv-collision-check"
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: convID,
		Name:           "Collision Check",
		SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertDraft(&db.Draft{
		DraftID:        "same-id",
		ConversationID: convID,
		Body:           "draft text",
		CreatedAt:      time.Now().UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}

	gmCli, snapshotReqs := newMockGoogleWebClient(t, convID)
	cli := &client.Client{GM: gmCli, Logger: zerolog.Nop()}

	handler := APIHandlerWithOptions(store, cli, zerolog.Nop(), nil, APIOptions{})
	post := func(path, payload string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7007"+path, strings.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	// Send "foo", "tmp_foo", "tmp_draft_same-id", /api/drafts/send "same-id", and lower vs upper UUID.
	const lowerUUID = "660e8400-e29b-41d4-a716-446655440000"
	const upperUUID = "660E8400-E29B-41D4-A716-446655440000"
	for _, tc := range []struct {
		path, body string
	}{
		{"/api/send", `{"conversation_id":"` + convID + `","message":"m1","idempotency_key":"foo"}`},
		{"/api/send", `{"conversation_id":"` + convID + `","message":"m2","idempotency_key":"tmp_foo"}`},
		{"/api/send", `{"conversation_id":"` + convID + `","message":"m3","idempotency_key":"tmp_draft_same-id"}`},
		{"/api/drafts/send", `{"draft_id":"same-id","body":"m4"}`},
		{"/api/send", `{"conversation_id":"` + convID + `","message":"m5","idempotency_key":"` + lowerUUID + `"}`},
		{"/api/send", `{"conversation_id":"` + convID + `","message":"m6","idempotency_key":"` + upperUUID + `"}`},
	} {
		if rec := post(tc.path, tc.body); rec.Code != http.StatusOK {
			t.Fatalf("%s failed: %d %s", tc.path, rec.Code, rec.Body.String())
		}
	}

	msgs, err := store.GetMessagesByConversation(convID, 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 6 {
		t.Fatalf("got %d distinct local placeholders, want 6 (%+v)", len(msgs), msgs)
	}
	reqs := snapshotReqs()
	if len(reqs) != 6 {
		t.Fatalf("captured %d SendMessageRequests, want 6", len(reqs))
	}
	seenWire := map[string]bool{}
	for _, req := range reqs {
		wid := req.GetTmpID()
		if !app.IsUUID(wid) || seenWire[wid] {
			t.Fatalf("invalid or duplicate wireTmpID %q", wid)
		}
		seenWire[wid] = true
	}
}

func TestDraftSendRetryAfterRejectionAndUntaggedOutOfOrderEcho(t *testing.T) {
	store, err := db.New(filepath.Join(t.TempDir(), "draft-retry.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	const convID = "conv-draft-retry"
	const draftID = "draft-retry-1"
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: convID, Name: "Draft Retry", SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertDraft(&db.Draft{
		DraftID: draftID, ConversationID: convID, Body: "draft retry body", CreatedAt: time.Now().UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}

	eventHandler := &client.EventHandler{Store: store, Logger: zerolog.Nop()}
	attempt := 0
	nowMS := time.Now().UnixMilli()
	gmCli, _ := newMockGoogleWebClientWithHook(t, convID, func(req *gmproto.SendMessageRequest) gmproto.SendMessageResponse_Status {
		attempt++
		if attempt == 1 {
			return gmproto.SendMessageResponse_FAILURE_2
		}
		// Retry attempt: untagged canonical echo arrives mid-SendMessage before RecordOutgoingMessageForWireTmpID.
		eventHandler.Handle(&libgm.WrappedMessage{
			Message: &gmproto.Message{
				MessageID:      "canon-draft-retry",
				ConversationID: convID,
				Timestamp:      (nowMS + 200) * 1000,
				TmpID:          "",
				SenderParticipant: &gmproto.Participant{
					IsMe: true, FullName: "Me", ID: &gmproto.SmallInfo{Number: "+15550100100"},
				},
				MessageStatus: &gmproto.MessageStatus{Status: gmproto.MessageStatusType_OUTGOING_DELIVERED},
				MessageInfo: []*gmproto.MessageInfo{{
					Data: &gmproto.MessageInfo_MessageContent{MessageContent: &gmproto.MessageContent{Content: "draft retry body"}},
				}},
			},
		})
		return gmproto.SendMessageResponse_SUCCESS
	})
	cli := &client.Client{GM: gmCli, Logger: zerolog.Nop()}
	handler := APIHandlerWithOptions(store, cli, zerolog.Nop(), nil, APIOptions{})

	postDraft := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7007/api/drafts/send", strings.NewReader(`{"draft_id":"`+draftID+`","body":"draft retry body"}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	// 1. Rejected attempt persists OUTGOING_FAILED under tmp_draft_<draftID> and releases draft claim.
	if rec := postDraft(); rec.Code != http.StatusBadGateway {
		t.Fatalf("first draft send status = %d (%s), want 502", rec.Code, rec.Body.String())
	}
	if failedRow, err := store.GetMessageByID("tmp_draft_" + draftID); err != nil || failedRow == nil || !strings.HasPrefix(failedRow.Status, "OUTGOING_FAILED") {
		t.Fatalf("expected OUTGOING_FAILED row for failed draft send, got row=%+v err=%v", failedRow, err)
	}

	// 2. Retry succeeds while untagged echo arrives out of order: stale OUTGOING_FAILED row must be deleted.
	if rec := postDraft(); rec.Code != http.StatusOK {
		t.Fatalf("retry draft send status = %d (%s), want 200", rec.Code, rec.Body.String())
	}
	if stale, err := store.GetMessageByID("tmp_draft_" + draftID); err != nil || stale != nil {
		t.Fatalf("stale failed draft placeholder survived retry: stale=%+v err=%v", stale, err)
	}
	msgs, err := store.GetMessagesByConversation(convID, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 1 || msgs[0].MessageID != "canon-draft-retry" {
		t.Fatalf("thread messages = %+v, want only canon-draft-retry", msgs)
	}
	if drafts, err := store.ListDrafts(convID); err != nil || len(drafts) != 0 {
		t.Fatalf("draft should be deleted after retry success: drafts=%+v err=%v", drafts, err)
	}
}
