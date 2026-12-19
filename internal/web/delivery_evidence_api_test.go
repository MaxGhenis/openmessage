package web

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/rs/zerolog"
	"go.mau.fi/mautrix-gmessages/pkg/libgm"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"

	"github.com/maxghenis/openmessage/internal/client"
	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/signallive"
	"github.com/maxghenis/openmessage/internal/whatsapplive"
)

func TestHTTPDeliveryEvidenceLifecycleAndV2Boundary(t *testing.T) {
	const (
		waConv     = "whatsapp:15551234567@s.whatsapp.net"
		signalConv = "signal:+15551234567"
	)

	t.Run("Case 1 HTTP: early WhatsApp delivery before send timeout returns 200 SUCCESS on retry and refuses send_again", func(t *testing.T) {
		var ts *testServer
		sends := 0
		var boundReqID string
		ts = newTestServerWithOptions(t, APIOptions{
			SendWhatsAppTextWithID: func(conversationID, body, replyToID, requestID string) (*db.Message, error) {
				sends++
				boundReqID = requestID
				wireID := "whatsapp:" + requestID
				// Transport delivers before HTTP call times out.
				if err := ts.store.RecordOutgoingDeliveryEvidence(wireID, wireID, "delivered"); err != nil {
					t.Fatalf("RecordOutgoingDeliveryEvidence: %v", err)
				}
				if err := ts.store.UpsertMessage(&db.Message{
					MessageID:      wireID,
					ConversationID: conversationID,
					Body:           body,
					TimestampMS:    1000,
					Status:         "delivered",
					IsFromMe:       true,
					SourcePlatform: "whatsapp",
					SourceID:       requestID,
				}); err != nil {
					t.Fatalf("UpsertMessage: %v", err)
				}
				return nil, whatsapplive.MarkSendDispatched(requestID, context.DeadlineExceeded)
			},
		})
		if err := ts.store.UpsertConversation(&db.Conversation{ConversationID: waConv, Name: "Jordan", SourcePlatform: "whatsapp"}); err != nil {
			t.Fatal(err)
		}

		postSend := func(sendAgain int64) (int, map[string]any) {
			t.Helper()
			var body bytes.Buffer
			payload := map[string]any{
				"conversation_id": waConv,
				"message":         "hello",
				"idempotency_key": "tmp_wa_early_1",
			}
			if sendAgain != 0 {
				payload["send_again"] = sendAgain
			}
			_ = json.NewEncoder(&body).Encode(payload)
			resp, err := http.Post(ts.server.URL+"/api/send", "application/json", &body)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			var out map[string]any
			if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
				t.Fatal(err)
			}
			return resp.StatusCode, out
		}

		// Initial HTTP send times out -> 502.
		code, _ := postSend(0)
		if code != http.StatusBadGateway || sends != 1 || boundReqID == "" {
			t.Fatalf("initial send = (%d, sends=%d, reqID=%q), want 502 / 1 / non-empty", code, sends, boundReqID)
		}
		claim, err := ts.store.GetOutgoingSendKey("tmp_wa_early_1")
		if err != nil || claim == nil {
			t.Fatalf("GetOutgoingSendKey: %+v, %v", claim, err)
		}

		// Plain retry and send_again retry must BOTH return 200 SUCCESS without re-sending!
		for _, again := range []int64{0, claim.UpdatedAtMS} {
			code, out := postSend(again)
			if code != http.StatusOK || out["status"] != "SUCCESS" || out["message_id"] != "whatsapp:"+boundReqID || sends != 1 {
				t.Fatalf("retry(send_again=%d) = (%d, %+v, sends=%d), want 200 SUCCESS whatsapp:%s sends=1", again, code, out, sends, boundReqID)
			}
		}

		// Message read endpoint attaches idempotency_key in legacy mode.
		resp, err := http.Get(ts.server.URL + "/api/conversations/" + waConv + "/messages")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var msgs []db.Message
		if err := json.NewDecoder(resp.Body).Decode(&msgs); err != nil {
			t.Fatal(err)
		}
		if len(msgs) != 1 || msgs[0].IdempotencyKey != "tmp_wa_early_1" {
			t.Fatalf("GET messages = %+v, want 1 row with idempotency_key=tmp_wa_early_1", msgs)
		}
	})

	t.Run("Case 2 & 3 HTTP: async failure after 200 allows same-process reclaim and isolates superseded wire_id", func(t *testing.T) {
		var reqIDs []string
		ts := newTestServerWithOptions(t, APIOptions{
			SendWhatsAppTextWithID: func(conversationID, body, replyToID, requestID string) (*db.Message, error) {
				reqIDs = append(reqIDs, requestID)
				return &db.Message{
					MessageID:      "whatsapp:" + requestID,
					ConversationID: conversationID,
					Body:           body,
					TimestampMS:    int64(1000 * len(reqIDs)),
					Status:         "sent",
					IsFromMe:       true,
					SourcePlatform: "whatsapp",
					SourceID:       requestID,
				}, nil
			},
		})
		if err := ts.store.UpsertConversation(&db.Conversation{ConversationID: waConv, Name: "Jordan", SourcePlatform: "whatsapp"}); err != nil {
			t.Fatal(err)
		}

		postSend := func(sendAgain int64) (int, map[string]any) {
			t.Helper()
			var body bytes.Buffer
			payload := map[string]any{
				"conversation_id": waConv,
				"message":         "retryable",
				"idempotency_key": "tmp_wa_async_fail",
			}
			if sendAgain != 0 {
				payload["send_again"] = sendAgain
			}
			_ = json.NewEncoder(&body).Encode(payload)
			resp, err := http.Post(ts.server.URL+"/api/send", "application/json", &body)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			var out map[string]any
			if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
				t.Fatal(err)
			}
			return resp.StatusCode, out
		}

		// Attempt 1 returns HTTP 200 ("sent").
		code, _ := postSend(0)
		if code != http.StatusOK || len(reqIDs) != 1 {
			t.Fatalf("attempt 1 = (%d, %v), want 200 with 1 send", code, reqIDs)
		}
		firstWire := "whatsapp:" + reqIDs[0]

		// Async ServerError receipt arrives for Attempt 1.
		if err := ts.store.RecordOutgoingDeliveryEvidence(firstWire, firstWire, "failed"); err != nil {
			t.Fatal(err)
		}

		// Retry without send_again must now return 409 FAILED (not 200 SUCCESS!).
		code, conflictOut := postSend(0)
		if code != http.StatusConflict || conflictOut["status"] != "FAILED" {
			t.Fatalf("retry after async failure = (%d, %+v), want 409 FAILED", code, conflictOut)
		}
		interruptedAt := int64(conflictOut["interrupted_at"].(float64))
		if interruptedAt == 0 {
			t.Fatalf("missing interrupted_at in 409 FAILED response: %+v", conflictOut)
		}

		// Retry WITH send_again in the SAME process reclaims, dispatches Attempt 2 with a fresh wire_id, and succeeds.
		code, okOut := postSend(interruptedAt)
		if code != http.StatusOK || okOut["status"] != "SUCCESS" || len(reqIDs) != 2 || reqIDs[0] == reqIDs[1] {
			t.Fatalf("reclaim send = (%d, %+v, reqIDs=%v), want 200 with 2 distinct reqIDs", code, okOut, reqIDs)
		}
		// Late failure frame for Attempt 1's superseded wire_id must not affect Attempt 2.
		if err := ts.store.RecordOutgoingDeliveryEvidence(firstWire, firstWire, "failed"); err != nil {
			t.Fatal(err)
		}
		code, dedupOut := postSend(0)
		if code != http.StatusOK || dedupOut["status"] != "SUCCESS" || dedupOut["message_id"] != "whatsapp:"+reqIDs[1] {
			t.Fatalf("post-superseded dedup = (%d, %+v), want 200 SUCCESS for attempt 2", code, dedupOut)
		}
	})

	t.Run("Signal scope: wire_id remains empty and existing Signal retry/attach behavior is preserved", func(t *testing.T) {
		sends := 0
		failNext := true
		ts := newTestServerWithOptions(t, APIOptions{
			SendSignalText: func(conversationID, body, replyToID string) (*db.Message, error) {
				sends++
				if failNext {
					return nil, signallive.NewCommandError("send Signal message: timed out")
				}
				return &db.Message{
					MessageID:      fmt.Sprintf("signal:%d", sends),
					ConversationID: conversationID,
					Body:           body,
					TimestampMS:    3000,
					Status:         "sent",
					IsFromMe:       true,
					SourcePlatform: "signal",
				}, nil
			},
		})
		if err := ts.store.UpsertConversation(&db.Conversation{ConversationID: signalConv, Name: "Priya", SourcePlatform: "signal"}); err != nil {
			t.Fatal(err)
		}

		post := func(sendAgain int64) (int, map[string]any) {
			var body bytes.Buffer
			payload := map[string]any{
				"conversation_id": signalConv,
				"message":         "signal hi",
				"idempotency_key": "tmp_sig_pin",
			}
			if sendAgain != 0 {
				payload["send_again"] = sendAgain
			}
			_ = json.NewEncoder(&body).Encode(payload)
			resp, err := http.Post(ts.server.URL+"/api/send", "application/json", &body)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			var out map[string]any
			_ = json.NewDecoder(resp.Body).Decode(&out)
			return resp.StatusCode, out
		}

		if code, _ := post(0); code != http.StatusBadGateway {
			t.Fatalf("first Signal timeout code = %d, want 502", code)
		}
		code, conflict := post(0)
		if code != http.StatusConflict || conflict["status"] != "FAILED" {
			t.Fatalf("Signal retry after timeout = (%d, %+v), want 409 FAILED", code, conflict)
		}
		failNext = false
		againTS := int64(conflict["interrupted_at"].(float64))
		if code, out := post(againTS); code != http.StatusOK || out["status"] != "SUCCESS" {
			t.Fatalf("Signal send_again = (%d, %+v), want 200 SUCCESS", code, out)
		}
		sigKey, err := ts.store.GetOutgoingSendKey("tmp_sig_pin")
		if err != nil || sigKey == nil || sigKey.WireID != "" || sigKey.DeliveryStatus != "" || sigKey.Status != db.OutgoingSendStatusSent {
			t.Fatalf("Signal send key = (%+v, %v), want empty wire_id/delivery_status and status=sent", sigKey, err)
		}
		resp, err := http.Get(ts.server.URL + "/api/conversations/" + signalConv + "/messages")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var msgs []db.Message
		if err := json.NewDecoder(resp.Body).Decode(&msgs); err != nil {
			t.Fatal(err)
		}
		if len(msgs) != 1 || msgs[0].IdempotencyKey != "tmp_sig_pin" {
			t.Fatalf("Signal GET messages = %+v, want idempotency_key=tmp_sig_pin", msgs)
		}
	})

	t.Run("V2Primary skips AttachMessageIdempotencyKeys on message read endpoints", func(t *testing.T) {
		ts := newTestServerWithOptions(t, APIOptions{
			V2Primary: true,
		})
		if err := ts.store.UpsertConversation(&db.Conversation{ConversationID: waConv, Name: "Jordan", SourcePlatform: "whatsapp"}); err != nil {
			t.Fatal(err)
		}
		if _, _, err := ts.store.ClaimOutgoingSendKey("tmp_v2_skip", waConv); err != nil {
			t.Fatal(err)
		}
		if err := ts.store.BindOutgoingSendKeyWireID("tmp_v2_skip", "whatsapp:V2SKIP1"); err != nil {
			t.Fatal(err)
		}
		if err := ts.store.RecordOutgoingDeliveryEvidence("whatsapp:V2SKIP1", "whatsapp:V2SKIP1", "delivered"); err != nil {
			t.Fatal(err)
		}
		if err := ts.store.UpsertMessage(&db.Message{
			MessageID:      "whatsapp:V2SKIP1",
			ConversationID: waConv,
			Body:           "v2 skip check",
			TimestampMS:    1000,
			Status:         "delivered",
			IsFromMe:       true,
			SourcePlatform: "whatsapp",
		}); err != nil {
			t.Fatal(err)
		}

		resp, err := http.Get(ts.server.URL + "/api/conversations/" + waConv + "/messages")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var msgs []db.Message
		if err := json.NewDecoder(resp.Body).Decode(&msgs); err != nil {
			t.Fatal(err)
		}
		if len(msgs) != 1 || msgs[0].IdempotencyKey != "" {
			t.Fatalf("V2Primary GET messages attached idempotency_key unexpectedly: %+v", msgs)
		}
	})

	t.Run("P1 #2 & #4 Google HTTP: auto-retry returns 409 SENDING and blocks reclaim; delayed SENDING never clears FAILED", func(t *testing.T) {
		store, err := db.New(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()

		const convID = "conv-google-p1"
		if err := store.UpsertConversation(&db.Conversation{ConversationID: convID, Name: "Google P1", SourcePlatform: "sms"}); err != nil {
			t.Fatal(err)
		}

		gmCli, snapshotReqs := newMockGoogleWebClient(t, convID)
		cli := &client.Client{GM: gmCli, Logger: zerolog.Nop()}
		handler := APIHandlerWithOptions(store, cli, zerolog.Nop(), nil, APIOptions{})

		postSend := func(key, body string, sendAgain int64) (int, map[string]any) {
			t.Helper()
			payload := map[string]any{"conversation_id": convID, "message": body, "idempotency_key": key}
			if sendAgain != 0 {
				payload["send_again"] = sendAgain
			}
			raw, _ := json.Marshal(payload)
			req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7007/api/send", bytes.NewReader(raw))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			var out map[string]any
			_ = json.NewDecoder(rec.Body).Decode(&out)
			return rec.Code, out
		}

		// P1 #2: HTTP timed out (status='failed'), receives FAILED, then OUTGOING_AWAITING_RETRY.
		if claimed, _, err := store.ClaimOutgoingSendKey("tmp_p1_retry", convID); err != nil || !claimed {
			t.Fatal(err)
		}
		localRetry, err := store.ReserveGoogleTmpAliasForSendKey("wire-p1-retry", "tmp_p1_retry", "tmp_p1_retry", convID)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.CompleteOutgoingSendKeyForWire("tmp_p1_retry", "wire-p1-retry", localRetry, db.OutgoingSendStatusFailed); err != nil {
			t.Fatal(err)
		}
		if _, err := store.StoreGoogleMessageAndReconcile(&db.Message{
			MessageID: "canon-p1-retry", ConversationID: convID, Body: "auto retry", IsFromMe: true,
			Status: "OUTGOING_FAILED_RECIPIENT_LOST_RCS", TimestampMS: 1000, SourcePlatform: "sms",
		}, "wire-p1-retry", true); err != nil {
			t.Fatal(err)
		}
		if _, err := store.StoreGoogleMessageAndReconcile(&db.Message{
			MessageID: "canon-p1-retry", ConversationID: convID, Body: "auto retry", IsFromMe: true,
			Status: "OUTGOING_AWAITING_RETRY", TimestampMS: 1100, SourcePlatform: "sms",
		}, "wire-p1-retry", true); err != nil {
			t.Fatal(err)
		}
		kRetry, _ := store.GetOutgoingSendKey("tmp_p1_retry")
		for _, again := range []int64{0, kRetry.UpdatedAtMS} {
			code, out := postSend("tmp_p1_retry", "auto retry", again)
			if code != http.StatusConflict || out["status"] != "SENDING" {
				t.Fatalf("retrying send (send_again=%d) = (%d, %+v), want 409 SENDING", again, code, out)
			}
		}
		if len(snapshotReqs()) != 0 {
			t.Fatalf("retrying send dispatched duplicate Google send: %d", len(snapshotReqs()))
		}

		// P1 #4: HTTP 200 -> OUTGOING_FAILED_GENERIC (ts 2100) -> delayed OUTGOING_SENDING (ts 2000) -> Retry MUST still return 409 FAILED!
		code, out := postSend("tmp_p1_stale", "stale sending", 0)
		if code != http.StatusOK || out["status"] != string(gmproto.SendMessageResponse_SUCCESS.String()) {
			t.Fatalf("initial send = (%d, %+v), want 200 SUCCESS", code, out)
		}
		reqs := snapshotReqs()
		if len(reqs) != 1 {
			t.Fatalf("expected 1 Google send, got %d", len(reqs))
		}
		wireStale := reqs[0].GetTmpID()
		if _, err := store.StoreGoogleMessageAndReconcile(&db.Message{
			MessageID: "canon-p1-stale", ConversationID: convID, Body: "stale sending", IsFromMe: true,
			Status: "OUTGOING_FAILED_GENERIC", TimestampMS: 2100, SourcePlatform: "sms",
		}, wireStale, true); err != nil {
			t.Fatal(err)
		}
		if _, err := store.StoreGoogleMessageAndReconcile(&db.Message{
			MessageID: "canon-p1-stale", ConversationID: convID, Body: "stale sending", IsFromMe: true,
			Status: "OUTGOING_SENDING", TimestampMS: 2000, SourcePlatform: "sms",
		}, wireStale, true); err != nil {
			t.Fatal(err)
		}
		code, out = postSend("tmp_p1_stale", "stale sending", 0)
		if code != http.StatusConflict || out["status"] != "FAILED" {
			t.Fatalf("retry after delayed OUTGOING_SENDING = (%d, %+v), want 409 FAILED", code, out)
		}
	})

	t.Run("P2 #5 & #8c: live/backfill contentless FAILED -> 409 FAILED -> reclaim + legacy Reads:store snapshot", func(t *testing.T) {
		store, err := db.New(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()

		const convID = "conv-live-stub-http"
		if err := store.UpsertConversation(&db.Conversation{ConversationID: convID, Name: "Live Stub HTTP", SourcePlatform: "sms"}); err != nil {
			t.Fatal(err)
		}

		gmCli, snapshotReqs := newMockGoogleWebClient(t, convID)
		cli := &client.Client{GM: gmCli, Logger: zerolog.Nop()}
		// Pass Reads: store (matching cmd/serve.go) to exercise the legacy snapshot path.
		handler := APIHandlerWithOptions(store, cli, zerolog.Nop(), nil, APIOptions{Reads: store})

		postSend := func(key, body string, sendAgain int64) (int, map[string]any) {
			t.Helper()
			payload := map[string]any{"conversation_id": convID, "message": body, "idempotency_key": key}
			if sendAgain != 0 {
				payload["send_again"] = sendAgain
			}
			raw, _ := json.Marshal(payload)
			req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7007/api/send", bytes.NewReader(raw))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			var out map[string]any
			_ = json.NewDecoder(rec.Body).Decode(&out)
			return rec.Code, out
		}

		// Dispatch initial send (200 SUCCESS), then ingest live EventHandler body + contentless FAILED.
		code, out := postSend("tmp_live_fail", "hello stub fail", 0)
		if code != http.StatusOK || out["status"] != gmproto.SendMessageResponse_SUCCESS.String() {
			t.Fatalf("initial send = (%d, %+v), want 200 SUCCESS", code, out)
		}
		reqs := snapshotReqs()
		if len(reqs) != 1 {
			t.Fatalf("expected 1 Google send, got %d", len(reqs))
		}
		wireID := reqs[0].GetTmpID()

		ev := &client.EventHandler{Store: store, Logger: zerolog.Nop()}
		ev.Handle(&libgm.WrappedMessage{
			Message: &gmproto.Message{
				MessageID: "canon-live-fail-1", ConversationID: convID, Timestamp: 1000 * 1000, TmpID: wireID,
				SenderParticipant: &gmproto.Participant{IsMe: true, FullName: "Me", ID: &gmproto.SmallInfo{Number: "+15550000"}},
				MessageStatus:     &gmproto.MessageStatus{Status: gmproto.MessageStatusType_OUTGOING_SENDING},
				MessageInfo:       []*gmproto.MessageInfo{{Data: &gmproto.MessageInfo_MessageContent{MessageContent: &gmproto.MessageContent{Content: "hello stub fail"}}}},
			},
		})
		// Live contentless FAILED stub (whitespace-only body).
		ev.Handle(&libgm.WrappedMessage{
			Message: &gmproto.Message{
				MessageID: "canon-live-fail-1", ConversationID: convID, Timestamp: 1100 * 1000,
				SenderParticipant: &gmproto.Participant{IsMe: true, FullName: "Me", ID: &gmproto.SmallInfo{Number: "+15550000"}},
				MessageStatus:     &gmproto.MessageStatus{Status: gmproto.MessageStatusType_OUTGOING_FAILED_GENERIC},
				MessageInfo:       []*gmproto.MessageInfo{{Data: &gmproto.MessageInfo_MessageContent{MessageContent: &gmproto.MessageContent{Content: "  "}}}},
			},
		})

		// GET messages via Reads: store must still work cleanly and NOT attach failed idempotency_key.
		getReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7007/api/conversations/"+convID+"/messages", nil)
		getRec := httptest.NewRecorder()
		handler.ServeHTTP(getRec, getReq)
		if getRec.Code != http.StatusOK {
			t.Fatalf("GET messages = %d %s", getRec.Code, getRec.Body.String())
		}
		var gotMsgs []db.Message
		if err := json.NewDecoder(getRec.Body).Decode(&gotMsgs); err != nil {
			t.Fatal(err)
		}
		if len(gotMsgs) != 1 || gotMsgs[0].Body != "hello stub fail" || gotMsgs[0].Status != "OUTGOING_FAILED_GENERIC" || gotMsgs[0].IdempotencyKey != "" {
			t.Fatalf("GET messages after contentless FAILED = %+v", gotMsgs)
		}

		// POST /api/send without send_again must return 409 FAILED; with send_again it reclaims & dispatches.
		code, out = postSend("tmp_live_fail", "hello stub fail", 0)
		if code != http.StatusConflict || out["status"] != "FAILED" {
			t.Fatalf("retry without send_again = (%d, %+v), want 409 FAILED", code, out)
		}
		again := int64(out["interrupted_at"].(float64))
		code, out = postSend("tmp_live_fail", "hello stub fail", again)
		if code != http.StatusOK || out["status"] != gmproto.SendMessageResponse_SUCCESS.String() {
			t.Fatalf("retry with send_again = (%d, %+v), want 200 SUCCESS", code, out)
		}
		if len(snapshotReqs()) != 2 {
			t.Fatalf("expected 2 Google sends after reclaim, got %d", len(snapshotReqs()))
		}
	})
}
