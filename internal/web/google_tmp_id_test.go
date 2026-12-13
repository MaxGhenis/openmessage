package web

import (
	"bytes"
	"database/sql"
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

	_ "modernc.org/sqlite"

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
	// local placeholder uses collision-free tmp_om_ prefix.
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
	for _, localID := range []string{"tmp_mx_web_1", "tmp_om_" + reqs[1].GetTmpID(), "tmp_om_" + reqs[2].GetTmpID()} {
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
	gmCli, snapshotReqs := newMockGoogleWebClientWithHook(t, convID, func(req *gmproto.SendMessageRequest) gmproto.SendMessageResponse_Status {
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

	// 1. Rejected attempt persists OUTGOING_FAILED under its own tmp_om_<wireTmpID> and releases draft claim.
	if rec := postDraft(); rec.Code != http.StatusBadGateway {
		t.Fatalf("first draft send status = %d (%s), want 502", rec.Code, rec.Body.String())
	}
	reqs1 := snapshotReqs()
	if len(reqs1) != 1 {
		t.Fatalf("captured %d requests after failed draft send, want 1", len(reqs1))
	}
	failedLocalID := db.GoogleGeneratedPlaceholderPrefix + reqs1[0].GetTmpID()
	if failedRow, err := store.GetMessageByID(failedLocalID); err != nil || failedRow == nil || !strings.HasPrefix(failedRow.Status, "OUTGOING_FAILED") {
		t.Fatalf("expected OUTGOING_FAILED row %q for failed draft send, got row=%+v err=%v", failedLocalID, failedRow, err)
	}

	// 2. Retry succeeds while untagged echo arrives out of order: first failed attempt
	// row stays intact and retry allocates its own placeholder which is reconciled away.
	if rec := postDraft(); rec.Code != http.StatusOK {
		t.Fatalf("retry draft send status = %d (%s), want 200", rec.Code, rec.Body.String())
	}
	reqs2 := snapshotReqs()
	if len(reqs2) != 2 {
		t.Fatalf("captured %d requests after retry draft send, want 2", len(reqs2))
	}
	retryLocalID := db.GoogleGeneratedPlaceholderPrefix + reqs2[1].GetTmpID()
	if stale, err := store.GetMessageByID(retryLocalID); err != nil || stale != nil {
		t.Fatalf("retry placeholder %q should not be inserted after out-of-order echo: %+v err=%v", retryLocalID, stale, err)
	}
	if failedRow, err := store.GetMessageByID(failedLocalID); err != nil || failedRow == nil {
		t.Fatalf("prior failed attempt %q should remain intact on retry: row=%+v err=%v", failedLocalID, failedRow, err)
	}
	msgs, err := store.GetMessagesByConversation(convID, 10)
	if err != nil {
		t.Fatal(err)
	}
	gotSet := map[string]bool{}
	for _, m := range msgs {
		gotSet[m.MessageID] = true
	}
	if len(msgs) != 2 || !gotSet[failedLocalID] || !gotSet["canon-draft-retry"] {
		t.Fatalf("thread messages = %+v, want [%s, canon-draft-retry]", msgs, failedLocalID)
	}
	if drafts, err := store.ListDrafts(convID); err != nil || len(drafts) != 0 {
		t.Fatalf("draft should be deleted after retry success: drafts=%+v err=%v", drafts, err)
	}
}

func TestGoogleSendCrossConversationExistingTmpDoesNotOverwrite(t *testing.T) {
	store, err := db.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	for _, cid := range []string{"conv-1", "conv-2"} {
		if err := store.UpsertConversation(&db.Conversation{
			ConversationID: cid, Name: cid, SourcePlatform: "sms",
		}); err != nil {
			t.Fatal(err)
		}
	}
	// Pre-PR failed send persisted under raw tmp_mx_shared in conv-1.
	if err := store.UpsertMessage(&db.Message{
		MessageID: "tmp_mx_shared", ConversationID: "conv-1", Body: "original failed",
		IsFromMe: true, Status: "OUTGOING_FAILED:FAILURE_2", TimestampMS: 1000, SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}

	gmCli, snapshotReqs := newMockGoogleWebClient(t, "conv-2")
	cli := &client.Client{GM: gmCli, Logger: zerolog.Nop()}
	handler := APIHandlerWithOptions(store, cli, zerolog.Nop(), nil, APIOptions{})

	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7007/api/send", strings.NewReader(`{"conversation_id":"conv-2","message":"new send","idempotency_key":"tmp_mx_shared"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("/api/send status = %d (%s), want 200", rec.Code, rec.Body.String())
	}

	orig, err := store.GetMessageByID("tmp_mx_shared")
	if err != nil || orig == nil || orig.ConversationID != "conv-1" || orig.Body != "original failed" {
		t.Fatalf("pre-existing conv-1 message was altered: orig=%+v err=%v", orig, err)
	}
	reqs := snapshotReqs()
	if len(reqs) != 1 {
		t.Fatalf("captured %d requests, want 1", len(reqs))
	}
	newRow, err := store.GetMessageByID(db.GoogleGeneratedPlaceholderPrefix + reqs[0].GetTmpID())
	if err != nil || newRow == nil || newRow.ConversationID != "conv-2" || newRow.Body != "new send" {
		t.Fatalf("expected isolated placeholder in conv-2, got newRow=%+v err=%v", newRow, err)
	}
}

func TestGoogleSendProvisionalOutOfOrderReturnsStableKeyAndPromotesOnExact(t *testing.T) {
	store, err := db.New(filepath.Join(t.TempDir(), "web-r2.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	const convID = "conv-r2-web-prov"
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: convID, Name: "Web Prov", SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}

	var sentOnce sync.Once
	gmCli, snapshotReqs := newMockGoogleWebClientWithHook(t, convID, func(req *gmproto.SendMessageRequest) gmproto.SendMessageResponse_Status {
		sentOnce.Do(func() {
			// Untagged canonical echo arrives mid-SendMessage before RecordOutgoingMessageForWireTmpID.
			if _, serr := store.StoreGoogleMessageAndReconcile(&db.Message{
				MessageID: "canon-r2-tentative", ConversationID: convID, Body: "stable id please",
				IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: time.Now().UnixMilli() + 50, SourcePlatform: "sms",
			}, "", false); serr != nil {
				t.Errorf("StoreGoogleMessageAndReconcile(untagged): %v", serr)
			}
		})
		return gmproto.SendMessageResponse_SUCCESS
	})
	cli := &client.Client{GM: gmCli, Logger: zerolog.Nop()}
	handler := APIHandlerWithOptions(store, cli, zerolog.Nop(), nil, APIOptions{})

	body := `{"conversation_id":"conv-r2-web-prov","message":"stable id please","idempotency_key":"tmp_mx_r2web1"}`
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7007/api/send", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("/api/send status = %d (%s), want 200", rec.Code, rec.Body.String())
	}
	var respPayload struct {
		Status  string `json:"status"`
		Success bool   `json:"success"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &respPayload); err != nil {
		t.Fatal(err)
	}
	if !respPayload.Success || respPayload.Status != "SUCCESS" {
		t.Fatalf("/api/send payload = %+v, want success=true status=SUCCESS", respPayload)
	}
	sendKey, err := store.GetOutgoingSendKey("tmp_mx_r2web1")
	if err != nil || sendKey == nil || sendKey.MessageID != "tmp_mx_r2web1" {
		t.Fatalf("outgoing_send_keys after provisional match = (%+v, %v), want MessageID=tmp_mx_r2web1", sendKey, err)
	}

	// Retry under the same idempotency_key replays without re-sending.
	reqRetry := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7007/api/send", strings.NewReader(body))
	reqRetry.Header.Set("Content-Type", "application/json")
	recRetry := httptest.NewRecorder()
	handler.ServeHTTP(recRetry, reqRetry)
	if recRetry.Code != http.StatusOK {
		t.Fatalf("retry /api/send status = %d (%s), want 200", recRetry.Code, recRetry.Body.String())
	}
	if reqs := snapshotReqs(); len(reqs) != 1 {
		t.Fatalf("captured %d Google sends after idempotent retry, want 1", len(reqs))
	}

	// Authoritative tagged echo arrives for the true send -> promotes outgoing_send_keys cleanly.
	wireTmpID := snapshotReqs()[0].GetTmpID()
	if _, err := store.StoreGoogleMessageAndReconcile(&db.Message{
		MessageID: "canon-r2-true-web", ConversationID: convID, Body: "stable id please",
		IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: time.Now().UnixMilli() + 200, SourcePlatform: "sms",
	}, wireTmpID, false); err != nil {
		t.Fatal(err)
	}
	sendKeyAfter, err := store.GetOutgoingSendKey("tmp_mx_r2web1")
	if err != nil || sendKeyAfter == nil || sendKeyAfter.MessageID != "canon-r2-true-web" {
		t.Fatalf("outgoing_send_keys after exact confirm = (%+v, %v), want MessageID=canon-r2-true-web", sendKeyAfter, err)
	}
	// Displaced tentative placeholder must have been restored or canonical kept cleanly without duplicate tmp_mx_r2web1.
	if m, _ := store.GetMessageByID("tmp_mx_r2web1"); m != nil {
		t.Fatalf("superseded placeholder tmp_mx_r2web1 should not linger in DB: %+v", m)
	}
}

func TestGoogleSendPreDispatchErrorReleasesClaimAndReturns500(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "predisp.db")
	store, err := db.New(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	const convID = "conv-r3-predisp"
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: convID, Name: "PreDispatch", SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertDraft(&db.Draft{
		DraftID: "draft-predisp-1", ConversationID: convID, Body: "draft predispatch", CreatedAt: 1000,
	}); err != nil {
		t.Fatal(err)
	}

	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.Exec(`DROP TABLE outgoing_tmp_aliases`); err != nil {
		rawDB.Close()
		t.Fatal(err)
	}
	rawDB.Close()

	gmCli, snapshotReqs := newMockGoogleWebClient(t, convID)
	cli := &client.Client{GM: gmCli, Logger: zerolog.Nop()}
	handler := APIHandlerWithOptions(store, cli, zerolog.Nop(), nil, APIOptions{})

	// 1. /api/send releases idempotency_key and returns HTTP 500 without calling Google.
	sendReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7007/api/send", strings.NewReader(
		`{"conversation_id":"conv-r3-predisp","message":"hello pre","idempotency_key":"tmp_mx_predisp"}`,
	))
	sendReq.Header.Set("Content-Type", "application/json")
	sendRec := httptest.NewRecorder()
	handler.ServeHTTP(sendRec, sendReq)
	if sendRec.Code != http.StatusInternalServerError {
		t.Fatalf("/api/send status = %d (%s), want 500", sendRec.Code, sendRec.Body.String())
	}
	if key, err := store.GetOutgoingSendKey("tmp_mx_predisp"); err != nil || key != nil {
		t.Fatalf("/api/send pre-dispatch should release idempotency key, got (%+v, %v)", key, err)
	}

	// 2. /api/drafts/send releases tmp_draft_ key and returns HTTP 500 without calling Google.
	draftReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7007/api/drafts/send", strings.NewReader(
		`{"draft_id":"draft-predisp-1","body":"draft predispatch"}`,
	))
	draftReq.Header.Set("Content-Type", "application/json")
	draftRec := httptest.NewRecorder()
	handler.ServeHTTP(draftRec, draftReq)
	if draftRec.Code != http.StatusInternalServerError {
		t.Fatalf("/api/drafts/send status = %d (%s), want 500", draftRec.Code, draftRec.Body.String())
	}
	if key, err := store.GetOutgoingSendKey("tmp_draft_draft-predisp-1"); err != nil || key != nil {
		t.Fatalf("/api/drafts/send pre-dispatch should release idempotency key, got (%+v, %v)", key, err)
	}
	if reqs := snapshotReqs(); len(reqs) != 0 {
		t.Fatalf("captured %d Google requests on pre-dispatch failure, want 0", len(reqs))
	}
}

func TestGoogleLegacySendRespectsArchiveAndFolderLockBeforeAnswer(t *testing.T) {
	for _, tc := range []struct {
		name         string
		mode         string // "local_archive", "phone_keep_archived", "phone_spam"
		storeEcho    bool
		echoAfterArc bool
		untaggedEcho bool
		echoStatus   string
		echoTS       int64
		wantKeepArch bool
	}{
		{name: "local_archive_no_echo", mode: "local_archive"},
		{name: "phone_keep_archived_no_echo", mode: "phone_keep_archived", wantKeepArch: true},
		{name: "phone_spam_no_echo", mode: "phone_spam", wantKeepArch: true},
		{name: "local_archive_with_stored_echo", mode: "local_archive", storeEcho: true, echoStatus: "OUTGOING_DELIVERED", echoTS: 2100},
		{name: "local_archive_untagged_echo_ahead_during_send", mode: "local_archive", storeEcho: true, echoAfterArc: true, untaggedEcho: true, echoStatus: "OUTGOING_DELIVERED", echoTS: 5000},
		{name: "phone_keep_archived_with_locked_echo", mode: "phone_keep_archived", storeEcho: true, echoStatus: "OUTGOING_DELIVERED", echoTS: 2000, wantKeepArch: true},
		{name: "phone_keep_archived_with_failed_echo", mode: "phone_keep_archived", storeEcho: true, echoStatus: "OUTGOING_FAILED_GENERIC", echoTS: 2600, wantKeepArch: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, err := db.New(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()

			var clockMS int64 = 2000
			store.SetNow(func() time.Time { return time.UnixMilli(clockMS) })

			const convID = "conv-send-lock"
			if err := store.UpsertConversation(&db.Conversation{
				ConversationID: convID,
				Name:           "SendLock",
				LastMessageTS:  1000,
				LastMessageUS:  1_000_000,
				SourcePlatform: "sms",
				Tab:            db.TabInbox,
			}); err != nil {
				t.Fatal(err)
			}

			gmCli, _ := newMockGoogleWebClientWithHook(t, convID, func(req *gmproto.SendMessageRequest) gmproto.SendMessageResponse_Status {
				wireTmpID := req.GetTmpID()
				storeEcho := func() {
					echoWireID := wireTmpID
					if tc.untaggedEcho {
						echoWireID = ""
					}
					if _, err := store.StoreGoogleMessageAndReconcileWithOptions(&db.Message{
						MessageID:      "canon-echo-" + tc.name,
						ConversationID: convID,
						Body:           "in flight",
						IsFromMe:       true,
						Status:         tc.echoStatus,
						TimestampMS:    tc.echoTS,
						TimestampUS:    tc.echoTS * 1000,
						SourcePlatform: "sms",
					}, echoWireID, db.MessageStoreOptions{
						AdvanceRecency: true,
						AllowUnarchive: true,
					}); err != nil {
						t.Errorf("StoreGoogleMessageAndReconcileWithOptions: %v", err)
					}
				}
				if tc.storeEcho && !tc.echoAfterArc {
					storeEcho()
				}
				// Advance store clock before archiving/locking while Google is in flight.
				clockMS = 2500
				switch tc.mode {
				case "local_archive":
					if err := store.SetConversationTab(convID, db.TabArchive); err != nil {
						t.Errorf("SetConversationTab: %v", err)
					}
				case "phone_keep_archived":
					snapTS := int64(2000)
					if tc.echoTS > snapTS {
						snapTS = tc.echoTS
					}
					if err := store.ApplyConversationSnapshot(&db.Conversation{
						ConversationID:    convID,
						Name:              "SendLock",
						LastMessageTS:     snapTS,
						LastMessageUS:     snapTS * 1000,
						Tab:               db.TabArchive,
						KeepArchived:      true,
						FolderStatusKnown: true,
					}); err != nil {
						t.Errorf("ApplyConversationSnapshot(KEEP_ARCHIVED): %v", err)
					}
				case "phone_spam":
					if err := store.ApplyConversationSnapshot(&db.Conversation{
						ConversationID:    convID,
						Name:              "SendLock",
						LastMessageTS:     2000,
						LastMessageUS:     2_000_000,
						Tab:               db.TabArchive,
						KeepArchived:      true,
						RestrictedFolder:  true,
						FolderStatusKnown: true,
					}); err != nil {
						t.Errorf("ApplyConversationSnapshot(SPAM): %v", err)
					}
				}
				if tc.storeEcho && tc.echoAfterArc {
					clockMS = 2600
					storeEcho()
					if got, err := store.GetConversation(convID); err != nil || got.Tab != db.TabArchive {
						t.Errorf("after echo during in-flight send tab = %q (err=%v), want %q", got.Tab, err, db.TabArchive)
					}
				}
				clockMS = 5000
				return gmproto.SendMessageResponse_SUCCESS
			})

			cli := &client.Client{GM: gmCli, Logger: zerolog.Nop()}
			handler := APIHandlerWithOptions(store, cli, zerolog.Nop(), nil, APIOptions{V2Primary: false})

			sendReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7007/api/send", strings.NewReader(
				`{"conversation_id":"conv-send-lock","message":"in flight"}`,
			))
			sendReq.Header.Set("Content-Type", "application/json")
			sendRec := httptest.NewRecorder()
			handler.ServeHTTP(sendRec, sendReq)
			if sendRec.Code != http.StatusOK {
				t.Fatalf("/api/send status = %d (%s), want 200", sendRec.Code, sendRec.Body.String())
			}

			got, err := store.GetConversation(convID)
			if err != nil {
				t.Fatal(err)
			}
			if got.Tab != db.TabArchive {
				t.Fatalf("after /api/send tab = %q, want %q (conv=%+v)", got.Tab, db.TabArchive, got)
			}
			if got.KeepArchived != tc.wantKeepArch {
				t.Fatalf("after /api/send KeepArchived = %v, want %v (conv=%+v)", got.KeepArchived, tc.wantKeepArch, got)
			}
		})
	}
}
