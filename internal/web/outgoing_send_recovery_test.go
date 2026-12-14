package web

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"
	_ "modernc.org/sqlite"

	"github.com/maxghenis/openmessage/internal/client"
	"github.com/maxghenis/openmessage/internal/db"
)

func TestWebSendConcurrentInFlightReturns409AndDoesNotDoubleSend(t *testing.T) {
	store, err := db.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	const convID = "whatsapp:15550001111@s.whatsapp.net"
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: convID,
		Name:           "Concurrent",
		SourcePlatform: "whatsapp",
	}); err != nil {
		t.Fatal(err)
	}

	inSend := make(chan struct{})
	releaseSend := make(chan struct{})
	var calls atomic.Int32
	handler := APIHandlerWithOptions(store, nil, zerolog.Nop(), nil, APIOptions{
		SendWhatsAppText: func(conversationID, body, replyToID string) (*db.Message, error) {
			if calls.Add(1) == 1 {
				close(inSend)
				<-releaseSend
			}
			return &db.Message{
				MessageID:      "whatsapp:conc-1",
				ConversationID: conversationID,
				Body:           body,
				IsFromMe:       true,
				TimestampMS:    time.Now().UnixMilli(),
				Status:         "OUTGOING_SENDING",
				SourcePlatform: "whatsapp",
			}, nil
		},
	})

	const reqBody = `{"conversation_id":"whatsapp:15550001111@s.whatsapp.net","message":"hello once","idempotency_key":"conc-key-1"}`
	firstDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7007/api/send", strings.NewReader(reqBody))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		firstDone <- rec
	}()

	<-inSend

	// Duplicate request while the first is genuinely in flight gets 409 SENDING.
	dupReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7007/api/send", strings.NewReader(reqBody))
	dupReq.Header.Set("Content-Type", "application/json")
	dupRec := httptest.NewRecorder()
	handler.ServeHTTP(dupRec, dupReq)
	if dupRec.Code != http.StatusConflict {
		t.Fatalf("duplicate in-flight status = %d (%s), want 409", dupRec.Code, dupRec.Body.String())
	}
	var dupPayload map[string]any
	if err := json.Unmarshal(dupRec.Body.Bytes(), &dupPayload); err != nil {
		t.Fatal(err)
	}
	if dupPayload["status"] != "SENDING" {
		t.Fatalf("duplicate in-flight payload = %+v, want status=SENDING", dupPayload)
	}

	close(releaseSend)
	firstRec := <-firstDone
	if firstRec.Code != http.StatusOK {
		t.Fatalf("first send status = %d (%s), want 200", firstRec.Code, firstRec.Body.String())
	}
	if calls.Load() != 1 {
		t.Fatalf("SendWhatsAppText calls = %d, want 1", calls.Load())
	}
}

func TestWebSendCrashRestartRecoveryCompletesOnce(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "crash_restart.db")
	store1, err := db.New(dbPath)
	if err != nil {
		t.Fatal(err)
	}

	const convID = "conv-crash-restart"
	if err := store1.UpsertConversation(&db.Conversation{
		ConversationID: convID, Name: "Restart", SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}

	// Simulate an in-flight claim left behind when daemon 1 crashed mid-send
	// before completing or releasing.
	if claimed, _, err := store1.ClaimOutgoingSendKey("tmp_crash_recover_1", convID); err != nil || !claimed {
		t.Fatalf("store1 claim: claimed=%v err=%v", claimed, err)
	}
	store1.Close()

	// Daemon 2 starts up on the same DB -> startup recovery recovers prior-instance claims.
	store2, err := db.New(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer store2.Close()
	if _, err := store2.RecoverPriorInstanceOutgoingSendKeys(); err != nil {
		t.Fatal(err)
	}

	gmCli, snapshotReqs := newMockGoogleWebClient(t, convID)
	cli := &client.Client{GM: gmCli, Logger: zerolog.Nop()}
	handler2 := APIHandlerWithOptions(store2, cli, zerolog.Nop(), nil, APIOptions{})

	body := `{"conversation_id":"conv-crash-restart","message":"after crash","idempotency_key":"tmp_crash_recover_1"}`
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7007/api/send", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler2.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("post-restart retry status = %d (%s), want 200", rec.Code, rec.Body.String())
	}
	if reqs := snapshotReqs(); len(reqs) != 1 {
		t.Fatalf("captured %d Google sends on recovery retry, want 1", len(reqs))
	}

	// Subsequent retry after completion stays idempotent across restarts.
	rec2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7007/api/send", strings.NewReader(body))
	req2.Header.Set("Content-Type", "application/json")
	handler2.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("second retry status = %d (%s), want 200", rec2.Code, rec2.Body.String())
	}
	if reqs := snapshotReqs(); len(reqs) != 1 {
		t.Fatalf("captured %d Google sends after second retry, want 1", len(reqs))
	}

	// Even across another daemon restart, the completed send stays idempotent.
	store2.Close()
	store3, err := db.New(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer store3.Close()
	gmCli3, snapshotReqs3 := newMockGoogleWebClient(t, convID)
	handler3 := APIHandlerWithOptions(store3, &client.Client{GM: gmCli3, Logger: zerolog.Nop()}, zerolog.Nop(), nil, APIOptions{})
	rec3 := httptest.NewRecorder()
	req3 := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7007/api/send", strings.NewReader(body))
	req3.Header.Set("Content-Type", "application/json")
	handler3.ServeHTTP(rec3, req3)
	if rec3.Code != http.StatusOK {
		t.Fatalf("post-completion restart retry status = %d (%s), want 200", rec3.Code, rec3.Body.String())
	}
	var payload3 map[string]any
	if err := json.Unmarshal(rec3.Body.Bytes(), &payload3); err != nil {
		t.Fatal(err)
	}
	if payload3["deduplicated"] != true {
		t.Fatalf("post-completion restart payload = %+v, want deduplicated=true", payload3)
	}
	if reqs := snapshotReqs3(); len(reqs) != 0 {
		t.Fatalf("captured %d Google sends on third daemon after completion, want 0", len(reqs))
	}
}

func TestWebSendCrashAfterEchoOrPersistNeverDoubleSendsOnRestart(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "crash_echoed.db")
	store1, err := db.New(dbPath)
	if err != nil {
		t.Fatal(err)
	}

	const convID = "conv-crash-echo"
	if err := store1.UpsertConversation(&db.Conversation{
		ConversationID: convID, Name: "Echoed", SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store1.UpsertDraft(&db.Draft{
		DraftID: "draft-crash-1", ConversationID: convID, Body: "draft text", CreatedAt: 1000,
	}); err != nil {
		t.Fatal(err)
	}

	// Case A: Non-tmp UUID key on /api/send whose SendMessage succeeded and Google
	// echo arrived before crash, before CompleteOutgoingSendKey ran.
	if claimed, _, err := store1.ClaimOutgoingSendKey("uuid-crash-sent", convID); err != nil || !claimed {
		t.Fatal("failed to claim uuid-crash-sent")
	}
	const wireA = "cccccccc-3333-4333-8333-333333333333"
	localA, err := store1.ReserveGoogleTmpAlias(wireA, "uuid-crash-sent", convID)
	if err != nil {
		t.Fatal(err)
	}
	if err := store1.BindOutgoingSendMessageID("uuid-crash-sent", "", localA); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store1.ResolveAndDeleteTmpPlaceholder(wireA, "canon-crash-a"); err != nil {
		t.Fatal(err)
	}

	// Case B: /api/drafts/send crashed right after Google echo arrived, before
	// RecordOutgoingMessageForWireTmpIDAndKey deleted the draft or completed the claim.
	draftKey := "internal/draft/draft-crash-1"
	if claimed, _, err := store1.ClaimOutgoingSendKey(draftKey, convID); err != nil || !claimed {
		t.Fatal("failed to claim draftKey")
	}
	const wireB = "dddddddd-4444-4444-8444-444444444444"
	localB, err := store1.ReserveGoogleTmpAlias(wireB, draftKey, convID)
	if err != nil {
		t.Fatal(err)
	}
	if err := store1.BindOutgoingSendMessageID(draftKey, "", localB); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store1.ResolveAndDeleteTmpPlaceholder(wireB, "canon-draft-b"); err != nil {
		t.Fatal(err)
	}
	store1.Close()

	// Daemon 2 starts up, recovers prior-instance claims, and receives retries for both.
	store2, err := db.New(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer store2.Close()
	if _, err := store2.RecoverPriorInstanceOutgoingSendKeys(); err != nil {
		t.Fatal(err)
	}

	// Promoting an echoed draft claim must delete the stale draft row so it is
	// never left stranded in drafts, while /api/drafts/send retries still
	// return 200 deduplicated.
	if remainingDraft, err := store2.GetDraft("draft-crash-1"); err != nil || remainingDraft != nil {
		t.Fatalf("draft-crash-1 still present after recovery: %+v err=%v", remainingDraft, err)
	}

	gmCli, snapshotReqs := newMockGoogleWebClient(t, convID)
	handler2 := APIHandlerWithOptions(store2, &client.Client{GM: gmCli, Logger: zerolog.Nop()}, zerolog.Nop(), nil, APIOptions{})

	recA := httptest.NewRecorder()
	reqA := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7007/api/send", strings.NewReader(
		`{"conversation_id":"conv-crash-echo","message":"already echoed","idempotency_key":"uuid-crash-sent"}`,
	))
	reqA.Header.Set("Content-Type", "application/json")
	handler2.ServeHTTP(recA, reqA)
	if recA.Code != http.StatusOK {
		t.Fatalf("/api/send retry status = %d (%s), want 200", recA.Code, recA.Body.String())
	}
	var payloadA map[string]any
	if err := json.Unmarshal(recA.Body.Bytes(), &payloadA); err != nil {
		t.Fatal(err)
	}
	if payloadA["deduplicated"] != true || payloadA["message_id"] != "canon-crash-a" {
		t.Fatalf("/api/send retry payload = %+v, want deduplicated=true message_id=canon-crash-a", payloadA)
	}

	recB := httptest.NewRecorder()
	reqB := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7007/api/drafts/send", strings.NewReader(
		`{"draft_id":"draft-crash-1","body":"draft text"}`,
	))
	reqB.Header.Set("Content-Type", "application/json")
	handler2.ServeHTTP(recB, reqB)
	if recB.Code != http.StatusOK {
		t.Fatalf("/api/drafts/send retry status = %d (%s), want 200", recB.Code, recB.Body.String())
	}
	var payloadB map[string]any
	if err := json.Unmarshal(recB.Body.Bytes(), &payloadB); err != nil {
		t.Fatal(err)
	}
	if payloadB["deduplicated"] != true || payloadB["message_id"] != "canon-draft-b" {
		t.Fatalf("/api/drafts/send retry payload = %+v, want deduplicated=true message_id=canon-draft-b", payloadB)
	}

	if reqs := snapshotReqs(); len(reqs) != 0 {
		t.Fatalf("captured %d Google sends on already-sent crash retries, want 0", len(reqs))
	}
}

func TestWebSlowMediaUploadHeartbeatPreventsLeaseSteal(t *testing.T) {
	store, err := db.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	// Short lease TTL (120ms -> 40ms heartbeat) while the media upload takes 350ms
	// (~2.9x the lease TTL). The heartbeat must keep the claim alive so a
	// concurrent duplicate at 220ms gets 409 SENDING and never double-uploads.
	store.SetOutgoingSendLeaseTTL(120 * time.Millisecond)

	const convID = "whatsapp:15559990000@s.whatsapp.net"
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: convID,
		Name:           "Slow Media",
		SourcePlatform: "whatsapp",
	}); err != nil {
		t.Fatal(err)
	}

	var sendCalls atomic.Int32
	uploadStarted := make(chan struct{})
	handler := APIHandlerWithOptions(store, nil, zerolog.Nop(), nil, APIOptions{
		SendWhatsAppMediaContext: func(ctx context.Context, conversationID string, data []byte, filename, mime, caption, replyToID string) (*db.Message, error) {
			if sendCalls.Add(1) == 1 {
				close(uploadStarted)
				time.Sleep(350 * time.Millisecond)
			}
			return &db.Message{
				MessageID:      "whatsapp:slow-media-1",
				ConversationID: conversationID,
				Body:           caption,
				IsFromMe:       true,
				TimestampMS:    time.Now().UnixMilli(),
				Status:         "OUTGOING_SENDING",
				SourcePlatform: "whatsapp",
			}, nil
		},
	})

	buildMediaReq := func() *http.Request {
		var body bytes.Buffer
		writer := multipart.NewWriter(&body)
		_ = writer.WriteField("conversation_id", convID)
		_ = writer.WriteField("idempotency_key", "slow-media-key")
		part, _ := writer.CreateFormFile("file", "photo.png")
		_, _ = part.Write([]byte("png-bytes"))
		_ = writer.Close()
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7007/api/send-media", &body)
		req.Header.Set("Content-Type", writer.FormDataContentType())
		return req
	}

	var wg sync.WaitGroup
	firstRec := httptest.NewRecorder()
	wg.Add(1)
	go func() {
		defer wg.Done()
		handler.ServeHTTP(firstRec, buildMediaReq())
	}()

	<-uploadStarted
	// Wait well past the 120ms initial lease TTL while upload is still active.
	time.Sleep(220 * time.Millisecond)

	dupRec := httptest.NewRecorder()
	handler.ServeHTTP(dupRec, buildMediaReq())
	if dupRec.Code != http.StatusConflict {
		t.Fatalf("duplicate during slow upload status = %d (%s), want 409 SENDING", dupRec.Code, dupRec.Body.String())
	}
	var dupPayload map[string]any
	if err := json.Unmarshal(dupRec.Body.Bytes(), &dupPayload); err != nil {
		t.Fatal(err)
	}
	if dupPayload["status"] != "SENDING" {
		t.Fatalf("duplicate payload = %+v, want status=SENDING", dupPayload)
	}

	wg.Wait()
	if firstRec.Code != http.StatusOK {
		t.Fatalf("slow upload status = %d (%s), want 200", firstRec.Code, firstRec.Body.String())
	}
	if got := sendCalls.Load(); got != 1 {
		t.Fatalf("SendWhatsAppMediaContext calls = %d, want 1", got)
	}

	// Retry after slow upload finished returns 200 deduplicated without re-sending.
	afterRec := httptest.NewRecorder()
	handler.ServeHTTP(afterRec, buildMediaReq())
	if afterRec.Code != http.StatusOK {
		t.Fatalf("post-upload retry status = %d (%s), want 200", afterRec.Code, afterRec.Body.String())
	}
	var afterPayload map[string]any
	if err := json.Unmarshal(afterRec.Body.Bytes(), &afterPayload); err != nil {
		t.Fatal(err)
	}
	if afterPayload["deduplicated"] != true || afterPayload["message_id"] != "whatsapp:slow-media-1" {
		t.Fatalf("post-upload retry payload = %+v, want deduplicated=true message_id=whatsapp:slow-media-1", afterPayload)
	}
	if got := sendCalls.Load(); got != 1 {
		t.Fatalf("SendWhatsAppMediaContext calls after retry = %d, want 1", got)
	}
}

func TestWebDraftSendWhatsAppConcurrentAndPostSendDedup(t *testing.T) {
	store, err := db.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	const convID = "whatsapp:15558880000@s.whatsapp.net"
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: convID, Name: "WA Draft", SourcePlatform: "whatsapp",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertDraft(&db.Draft{
		DraftID: "wa-draft-1", ConversationID: convID, Body: "hello wa draft", CreatedAt: 1000,
	}); err != nil {
		t.Fatal(err)
	}

	inSend := make(chan struct{})
	releaseSend := make(chan struct{})
	var calls atomic.Int32
	handler := APIHandlerWithOptions(store, nil, zerolog.Nop(), nil, APIOptions{
		SendWhatsAppText: func(conversationID, body, replyToID string) (*db.Message, error) {
			if calls.Add(1) == 1 {
				close(inSend)
				<-releaseSend
			}
			return &db.Message{
				MessageID:      "whatsapp:wa-draft-msg-1",
				ConversationID: conversationID,
				Body:           body,
				IsFromMe:       true,
				TimestampMS:    time.Now().UnixMilli(),
				Status:         "OUTGOING_SENDING",
				SourcePlatform: "whatsapp",
			}, nil
		},
	})

	const reqBody = `{"draft_id":"wa-draft-1","body":"hello wa draft"}`
	firstDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7007/api/drafts/send", strings.NewReader(reqBody))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		firstDone <- rec
	}()

	<-inSend

	dupReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7007/api/drafts/send", strings.NewReader(reqBody))
	dupReq.Header.Set("Content-Type", "application/json")
	dupRec := httptest.NewRecorder()
	handler.ServeHTTP(dupRec, dupReq)
	if dupRec.Code != http.StatusConflict {
		t.Fatalf("concurrent WA draft send status = %d (%s), want 409", dupRec.Code, dupRec.Body.String())
	}

	close(releaseSend)
	firstRec := <-firstDone
	if firstRec.Code != http.StatusOK {
		t.Fatalf("first WA draft send status = %d (%s), want 200", firstRec.Code, firstRec.Body.String())
	}

	// Retry after draft was deleted still returns 200 deduplicated.
	retryReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7007/api/drafts/send", strings.NewReader(reqBody))
	retryReq.Header.Set("Content-Type", "application/json")
	retryRec := httptest.NewRecorder()
	handler.ServeHTTP(retryRec, retryReq)
	if retryRec.Code != http.StatusOK {
		t.Fatalf("post-delete WA draft retry status = %d (%s), want 200", retryRec.Code, retryRec.Body.String())
	}
	var retryPayload map[string]any
	if err := json.Unmarshal(retryRec.Body.Bytes(), &retryPayload); err != nil {
		t.Fatal(err)
	}
	if retryPayload["deduplicated"] != true || retryPayload["message_id"] != "whatsapp:wa-draft-msg-1" {
		t.Fatalf("post-delete WA draft retry payload = %+v, want deduplicated=true message_id=whatsapp:wa-draft-msg-1", retryPayload)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("SendWhatsAppText calls = %d, want 1", got)
	}
}

func TestWebDraftSendLocalStoreFailedReturns202DeletesDraftAndReplays(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "local_store_fail.db")
	store, err := db.New(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	const convID = "signal:+15557770000"
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: convID, Name: "Signal Draft", SourcePlatform: "signal",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertDraft(&db.Draft{
		DraftID: "sig-draft-lsf", ConversationID: convID, Body: "hello signal draft", CreatedAt: 1000,
	}); err != nil {
		t.Fatal(err)
	}

	// Inject a SQLite trigger to fail message persistence after the remote send succeeds.
	sqlDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer sqlDB.Close()
	if _, err := sqlDB.Exec(`
		CREATE TRIGGER fail_signal_insert BEFORE INSERT ON messages
		WHEN NEW.message_id = 'signal:sent-lsf-1'
		BEGIN
			SELECT RAISE(ABORT, 'injected local store failure');
		END;
	`); err != nil {
		t.Fatal(err)
	}

	var calls atomic.Int32
	handler := APIHandlerWithOptions(store, nil, zerolog.Nop(), nil, APIOptions{
		SendSignalText: func(conversationID, body, replyToID string) (*db.Message, error) {
			calls.Add(1)
			return &db.Message{
				MessageID:      "signal:sent-lsf-1",
				ConversationID: conversationID,
				Body:           body,
				IsFromMe:       true,
				TimestampMS:    time.Now().UnixMilli(),
				Status:         "sent",
				SourcePlatform: "signal",
			}, nil
		},
	})

	const reqBody = `{"draft_id":"sig-draft-lsf","body":"hello signal draft"}`
	rec1 := httptest.NewRecorder()
	req1 := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7007/api/drafts/send", strings.NewReader(reqBody))
	req1.Header.Set("Content-Type", "application/json")
	handler.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusAccepted {
		t.Fatalf("local store failure status = %d (%s), want 202", rec1.Code, rec1.Body.String())
	}
	var payload1 map[string]any
	if err := json.Unmarshal(rec1.Body.Bytes(), &payload1); err != nil {
		t.Fatal(err)
	}
	if payload1["status"] != "SENT_LOCAL_STORE_FAILED" || payload1["message_id"] != "signal:sent-lsf-1" {
		t.Fatalf("local store failure payload = %+v", payload1)
	}

	if draft, err := store.GetDraft("sig-draft-lsf"); err != nil || draft != nil {
		t.Fatalf("draft not deleted after local store failure: %+v err=%v", draft, err)
	}

	// Retry replays 202 SENT_LOCAL_STORE_FAILED without re-sending remotely.
	rec2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7007/api/drafts/send", strings.NewReader(reqBody))
	req2.Header.Set("Content-Type", "application/json")
	handler.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusAccepted {
		t.Fatalf("replay status = %d (%s), want 202", rec2.Code, rec2.Body.String())
	}
	var payload2 map[string]any
	if err := json.Unmarshal(rec2.Body.Bytes(), &payload2); err != nil {
		t.Fatal(err)
	}
	if payload2["deduplicated"] != true || payload2["status"] != "SENT_LOCAL_STORE_FAILED" || payload2["message_id"] != "signal:sent-lsf-1" {
		t.Fatalf("replay payload = %+v", payload2)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("SendSignalText calls = %d, want 1", got)
	}
}
