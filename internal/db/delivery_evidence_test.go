package db

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

// Case 1 (+ Required Fix 2): Delivery evidence arriving before HTTP completion
// (both tagged-first and untagged-OUTGOING_DELIVERED-before-tagged-OUTGOING_SENDING,
// plus early WhatsApp receipt before message storage) survives a subsequent
// failed completion, blocks reclaim, and attaches IdempotencyKey on read.
func TestDeliveryEvidenceCase1DeliveryBeforeCompletionAndUntaggedFirst(t *testing.T) {
	store, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	if err := store.UpsertConversation(&Conversation{ConversationID: "c1", Name: "C1", SourcePlatform: "sms"}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertConversation(&Conversation{ConversationID: "wa1", Name: "WA1", SourcePlatform: "whatsapp"}); err != nil {
		t.Fatal(err)
	}

	// 1a. Tagged Google OUTGOING_DELIVERED arrives before failed HTTP completion.
	if claimed, _, err := store.ClaimOutgoingSendKey("tmp_c1_tagged", "c1"); err != nil || !claimed {
		t.Fatalf("claim tmp_c1_tagged: %v %v", claimed, err)
	}
	local1, err := store.ReserveGoogleTmpAliasForSendKey("wire-c1-tagged", "tmp_c1_tagged", "tmp_c1_tagged", "c1")
	if err != nil {
		t.Fatalf("ReserveGoogleTmpAliasForSendKey: %v", err)
	}
	if _, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-c1-1", ConversationID: "c1", Body: "early tagged", IsFromMe: true,
		Status: "OUTGOING_DELIVERED", TimestampMS: 1000, SourcePlatform: "sms",
	}, "wire-c1-tagged", true); err != nil {
		t.Fatal(err)
	}
	if err := store.CompleteOutgoingSendKeyForWire("tmp_c1_tagged", "wire-c1-tagged", local1, OutgoingSendStatusFailed); err != nil {
		t.Fatal(err)
	}
	got1, err := store.GetOutgoingSendKey("tmp_c1_tagged")
	if err != nil || got1 == nil || got1.DeliveryStatus != OutgoingSendDeliveryDelivered || got1.MessageID != "canon-c1-1" {
		t.Fatalf("tagged early delivery key = (%+v, %v), want delivered / canon-c1-1", got1, err)
	}
	if ok, err := store.ReclaimOutgoingSendKey("tmp_c1_tagged", got1.UpdatedAtMS); err != nil || ok {
		t.Fatalf("reclaim of delivered key = (%v, %v), want false", ok, err)
	}

	// 1a-case: Replace the Google alias with a conflicting exact alias for
	// localNoAlias before completion so SQL CASE preservation
	// (WHEN delivery_status='delivered' AND message_id != '' AND NOT tmp_*)
	// is tested independently of alias resolution and wins over conflicting aliases.
	if claimed, _, err := store.ClaimOutgoingSendKey("tmp_c1_noalias", "c1"); err != nil || !claimed {
		t.Fatalf("claim tmp_c1_noalias: %v %v", claimed, err)
	}
	localNoAlias, err := store.ReserveGoogleTmpAliasForSendKey("wire-c1-noalias", "tmp_c1_noalias", "tmp_c1_noalias", "c1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-c1-noalias", ConversationID: "c1", Body: "early noalias", IsFromMe: true,
		Status: "OUTGOING_DELIVERED", TimestampMS: 1100, SourcePlatform: "sms",
	}, "wire-c1-noalias", true); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`DELETE FROM outgoing_tmp_aliases WHERE wire_tmp_id = 'wire-c1-noalias'`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`
		INSERT INTO outgoing_tmp_aliases (wire_tmp_id, local_message_id, echoed_message_id, conversation_id, match_kind, after_seq, created_at, matched_at)
		VALUES ('wire-c1-conflict', ?, 'canon-c1-conflicting-alias', 'c1', 'exact', 0, 9999, 9999)
	`, localNoAlias); err != nil {
		t.Fatal(err)
	}
	if err := store.CompleteOutgoingSendKeyForWire("tmp_c1_noalias", "wire-c1-noalias", localNoAlias, OutgoingSendStatusFailed); err != nil {
		t.Fatal(err)
	}
	gotNoAlias, err := store.GetOutgoingSendKey("tmp_c1_noalias")
	if err != nil || gotNoAlias == nil || gotNoAlias.Status != OutgoingSendStatusFailed || gotNoAlias.WireID != "wire-c1-noalias" || gotNoAlias.DeliveryStatus != OutgoingSendDeliveryDelivered || gotNoAlias.MessageID != "canon-c1-noalias" {
		t.Fatalf("no-alias early delivery key = (%+v, %v), want status=failed wire=wire-c1-noalias delivered / canon-c1-noalias", gotNoAlias, err)
	}

	// 1b. Untagged OUTGOING_DELIVERED arrives first, then delayed tagged OUTGOING_SENDING,
	// then timed-out HTTP completion marks status='failed'.
	if claimed, _, err := store.ClaimOutgoingSendKey("tmp_c1_untagged_first", "c1"); err != nil || !claimed {
		t.Fatalf("claim tmp_c1_untagged_first: %v %v", claimed, err)
	}
	local2, err := store.ReserveGoogleTmpAliasForSendKey("wire-c1-untagged-first", "tmp_c1_untagged_first", "tmp_c1_untagged_first", "c1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-c1-2", ConversationID: "c1", Body: "untagged first", IsFromMe: true,
		Status: "OUTGOING_DELIVERED", TimestampMS: 2050, SourcePlatform: "sms",
	}, "", true); err != nil {
		t.Fatal(err)
	}
	// Provisional/unclaimed before tagged echo: must NOT mark delivered yet.
	mid2, err := store.GetOutgoingSendKey("tmp_c1_untagged_first")
	if err != nil || mid2.DeliveryStatus != "" {
		t.Fatalf("untagged pre-claim delivery_status = %+v, want empty", mid2)
	}
	// Delayed tagged OUTGOING_SENDING claims exact alias: must inherit stronger
	// OUTGOING_DELIVERED from beforeMsg and keep messages.status non-regressed.
	if _, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-c1-2", ConversationID: "c1", Body: "untagged first", IsFromMe: true,
		Status: "OUTGOING_SENDING", TimestampMS: 2000, SourcePlatform: "sms",
	}, "wire-c1-untagged-first", true); err != nil {
		t.Fatal(err)
	}
	if err := store.CompleteOutgoingSendKeyForWire("tmp_c1_untagged_first", "wire-c1-untagged-first", local2, OutgoingSendStatusFailed); err != nil {
		t.Fatal(err)
	}
	got2, err := store.GetOutgoingSendKey("tmp_c1_untagged_first")
	if err != nil || got2 == nil || got2.DeliveryStatus != OutgoingSendDeliveryDelivered || got2.MessageID != "canon-c1-2" {
		t.Fatalf("untagged-delivered-then-tagged-sending key = (%+v, %v), want delivered / canon-c1-2", got2, err)
	}
	storedMsg2, err := store.GetMessageByID("canon-c1-2")
	if err != nil || storedMsg2 == nil || storedMsg2.Status != "OUTGOING_DELIVERED" {
		t.Fatalf("storedMsg2 = (%+v, %v), want status OUTGOING_DELIVERED", storedMsg2, err)
	}
	if ok, err := store.ReclaimOutgoingSendKey("tmp_c1_untagged_first", got2.UpdatedAtMS); err != nil || ok {
		t.Fatalf("reclaim of untagged-then-tagged delivered key = (%v, %v), want false", ok, err)
	}

	// 1c. Early WhatsApp receipt arrives before message row exists and before HTTP timeout completion.
	if claimed, _, err := store.ClaimOutgoingSendKey("tmp_c1_wa", "wa1"); err != nil || !claimed {
		t.Fatalf("claim tmp_c1_wa: %v %v", claimed, err)
	}
	const waWire = "whatsapp:3EB0EARLYRECEIPT01"
	if err := store.BindOutgoingSendKeyWireID("tmp_c1_wa", waWire); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordOutgoingDeliveryEvidence(waWire, waWire, "delivered"); err != nil {
		t.Fatal(err)
	}
	// Pass a conflicting non-empty completion message_id so SQL CASE
	// preservation is tested directly rather than falling through to ELSE.
	if err := store.CompleteOutgoingSendKeyForWire("tmp_c1_wa", waWire, "whatsapp:CONFLICTING_COMPLETION", OutgoingSendStatusFailed); err != nil {
		t.Fatal(err)
	}
	gotWA, err := store.GetOutgoingSendKey("tmp_c1_wa")
	if err != nil || gotWA == nil || gotWA.Status != OutgoingSendStatusFailed || gotWA.WireID != waWire || gotWA.DeliveryStatus != OutgoingSendDeliveryDelivered || gotWA.MessageID != waWire {
		t.Fatalf("early WhatsApp delivery key = (%+v, %v), want status=failed wire=%s delivered / %s", gotWA, err, waWire, waWire)
	}
	if err := store.UpsertMessage(&Message{
		MessageID: waWire, ConversationID: "wa1", Body: "wa text", IsFromMe: true,
		Status: "delivered", TimestampMS: 3000, SourcePlatform: "whatsapp", SourceID: "3EB0EARLYRECEIPT01",
	}); err != nil {
		t.Fatal(err)
	}

	msgs := []*Message{
		{MessageID: "canon-c1-1", ConversationID: "c1", IsFromMe: true, Status: "OUTGOING_DELIVERED", SourcePlatform: "sms"},
		{MessageID: "canon-c1-2", ConversationID: "c1", IsFromMe: true, Status: "OUTGOING_DELIVERED", SourcePlatform: "sms"},
		{MessageID: waWire, ConversationID: "wa1", IsFromMe: true, Status: "delivered", SourcePlatform: "whatsapp"},
	}
	if err := store.AttachMessageIdempotencyKeys(msgs); err != nil {
		t.Fatal(err)
	}
	if msgs[0].IdempotencyKey != "tmp_c1_tagged" || msgs[1].IdempotencyKey != "tmp_c1_untagged_first" || msgs[2].IdempotencyKey != "tmp_c1_wa" {
		t.Fatalf("attached keys = [%q, %q, %q]", msgs[0].IdempotencyKey, msgs[1].IdempotencyKey, msgs[2].IdempotencyKey)
	}
}

// Case 2 (+ Required Fix 3): Confirmed delivery is terminal against stale
// failure frames, while an unconfirmed send transitions to 'failed' on a
// failure frame and clears back to ” if Google auto-resends (OUTGOING_AWAITING_RETRY /
// OUTGOING_RESENDING).
func TestDeliveryEvidenceCase2StaleFailureAndGoogleResend(t *testing.T) {
	store, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	if err := store.UpsertConversation(&Conversation{ConversationID: "c2", Name: "C2", SourcePlatform: "sms"}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertConversation(&Conversation{ConversationID: "wa2", Name: "WA2", SourcePlatform: "whatsapp"}); err != nil {
		t.Fatal(err)
	}

	// 2a. Google delivered -> stale tagged & untagged failure frames.
	if _, _, err := store.ClaimOutgoingSendKey("tmp_c2_deliv", "c2"); err != nil {
		t.Fatal(err)
	}
	localID, err := store.ReserveGoogleTmpAliasForSendKey("wire-c2-deliv", "tmp_c2_deliv", "tmp_c2_deliv", "c2")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CompleteOutgoingSendKeyForWire("tmp_c2_deliv", "wire-c2-deliv", localID, OutgoingSendStatusSent); err != nil {
		t.Fatal(err)
	}
	if _, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-c2-1", ConversationID: "c2", Body: "delivered body", IsFromMe: true,
		Status: "OUTGOING_DELIVERED", TimestampMS: 1000, SourcePlatform: "sms",
	}, "wire-c2-deliv", true); err != nil {
		t.Fatal(err)
	}
	for _, wire := range []string{"wire-c2-deliv", ""} {
		if _, err := store.StoreGoogleMessageAndReconcile(&Message{
			MessageID: "canon-c2-1", ConversationID: "c2", Body: "delivered body", IsFromMe: true,
			Status: "OUTGOING_FAILED_GENERIC", TimestampMS: 1050, SourcePlatform: "sms",
		}, wire, true); err != nil {
			t.Fatal(err)
		}
	}
	got, err := store.GetOutgoingSendKey("tmp_c2_deliv")
	if err != nil || got.DeliveryStatus != OutgoingSendDeliveryDelivered {
		t.Fatalf("after stale failure got = (%+v, %v), want delivered", got, err)
	}
	msg, err := store.GetMessageByID("canon-c2-1")
	if err != nil || msg == nil || msg.Status != "OUTGOING_DELIVERED" {
		t.Fatalf("message status regressed: (%+v, %v)", msg, err)
	}
	if ok, err := store.ReclaimOutgoingSendKey("tmp_c2_deliv", got.UpdatedAtMS); err != nil || ok {
		t.Fatalf("reclaim after stale failure = (%v, %v), want false", ok, err)
	}

	// 2b. WhatsApp delivered -> late UpsertMessage("sent") and stale failure evidence.
	if _, _, err := store.ClaimOutgoingSendKey("tmp_c2_wa", "wa2"); err != nil {
		t.Fatal(err)
	}
	const waID = "whatsapp:3EB0STALEFAIL00001"
	if err := store.BindOutgoingSendKeyWireID("tmp_c2_wa", waID); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertMessage(&Message{
		MessageID: waID, ConversationID: "wa2", Body: "wa msg", IsFromMe: true,
		Status: "delivered", TimestampMS: 2000, SourcePlatform: "whatsapp",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordOutgoingDeliveryEvidence(waID, waID, "delivered"); err != nil {
		t.Fatal(err)
	}
	// Late HTTP completion calls RecordOutgoingMessage(Status="sent") and stale ServerError arrives.
	if err := store.RecordOutgoingMessage(&Message{
		MessageID: waID, ConversationID: "wa2", Body: "wa msg", IsFromMe: true,
		Status: "sent", TimestampMS: 2000, SourcePlatform: "whatsapp",
	}, ""); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordOutgoingDeliveryEvidence(waID, waID, "failed"); err != nil {
		t.Fatal(err)
	}
	waMsg, err := store.GetMessageByID(waID)
	if err != nil || waMsg == nil || waMsg.Status != "delivered" {
		t.Fatalf("waMsg status regressed: (%+v, %v), want delivered", waMsg, err)
	}
	waKey, err := store.GetOutgoingSendKey("tmp_c2_wa")
	if err != nil || waKey.DeliveryStatus != OutgoingSendDeliveryDelivered {
		t.Fatalf("waKey = (%+v, %v), want delivered", waKey, err)
	}

	// 2c. Google OUTGOING_SENDING -> OUTGOING_FAILED -> OUTGOING_AWAITING_RETRY -> OUTGOING_COMPLETE.
	if _, _, err := store.ClaimOutgoingSendKey("tmp_c2_resend", "c2"); err != nil {
		t.Fatal(err)
	}
	localResend, err := store.ReserveGoogleTmpAliasForSendKey("wire-c2-resend", "tmp_c2_resend", "tmp_c2_resend", "c2")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CompleteOutgoingSendKeyForWire("tmp_c2_resend", "wire-c2-resend", localResend, OutgoingSendStatusSent); err != nil {
		t.Fatal(err)
	}
	afterComplete, _ := store.GetOutgoingSendKey("tmp_c2_resend")
	if _, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-c2-resend", ConversationID: "c2", Body: "rcs fallback", IsFromMe: true,
		Status: "OUTGOING_FAILED_RECIPIENT_LOST_RCS", TimestampMS: 3000, SourcePlatform: "sms",
	}, "wire-c2-resend", true); err != nil {
		t.Fatal(err)
	}
	failedKey, err := store.GetOutgoingSendKey("tmp_c2_resend")
	if err != nil || failedKey.DeliveryStatus != OutgoingSendDeliveryFailed || failedKey.UpdatedAtMS != afterComplete.UpdatedAtMS {
		t.Fatalf("failedKey = (%+v, %v), want delivery_status=failed with unchanged updated_at=%d", failedKey, err, afterComplete.UpdatedAtMS)
	}
	// Phone auto-retries / awaits SMS fallback: sets delivery_status='retrying' and blocks reclaim.
	if _, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-c2-resend", ConversationID: "c2", Body: "rcs fallback", IsFromMe: true,
		Status: "OUTGOING_AWAITING_RETRY", TimestampMS: 3100, SourcePlatform: "sms",
	}, "wire-c2-resend", true); err != nil {
		t.Fatal(err)
	}
	resendingKey, err := store.GetOutgoingSendKey("tmp_c2_resend")
	if err != nil || resendingKey.DeliveryStatus != OutgoingSendDeliveryRetrying {
		t.Fatalf("resendingKey = (%+v, %v), want delivery_status='retrying'", resendingKey, err)
	}
	if ok, err := store.ReclaimOutgoingSendKey("tmp_c2_resend", resendingKey.UpdatedAtMS); err != nil || ok {
		t.Fatalf("reclaim while phone is AWAITING_RETRY = (%v, %v), want false", ok, err)
	}
	if _, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-c2-resend", ConversationID: "c2", Body: "rcs fallback", IsFromMe: true,
		Status: "OUTGOING_COMPLETE", TimestampMS: 3200, SourcePlatform: "sms",
	}, "wire-c2-resend", true); err != nil {
		t.Fatal(err)
	}
	finalKey, err := store.GetOutgoingSendKey("tmp_c2_resend")
	if err != nil || finalKey.DeliveryStatus != OutgoingSendDeliveryDelivered {
		t.Fatalf("finalKey = (%+v, %v), want delivered", finalKey, err)
	}

	// 2d (P1 #2): Timed-out HTTP send (status='failed') -> OUTGOING_FAILED -> OUTGOING_AWAITING_RETRY
	// must set delivery_status='retrying' and refuse reclaim, then transition back to 'failed' if retry fails.
	if _, _, err := store.ClaimOutgoingSendKey("tmp_c2_timeout_retry", "c2"); err != nil {
		t.Fatal(err)
	}
	localTimeoutRetry, err := store.ReserveGoogleTmpAliasForSendKey("wire-c2-to-retry", "tmp_c2_timeout_retry", "tmp_c2_timeout_retry", "c2")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CompleteOutgoingSendKeyForWire("tmp_c2_timeout_retry", "wire-c2-to-retry", localTimeoutRetry, OutgoingSendStatusFailed); err != nil {
		t.Fatal(err)
	}
	if _, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-c2-to-retry", ConversationID: "c2", Body: "timeout then retry", IsFromMe: true,
		Status: "OUTGOING_FAILED_RECIPIENT_LOST_RCS", TimestampMS: 4000, SourcePlatform: "sms",
	}, "wire-c2-to-retry", true); err != nil {
		t.Fatal(err)
	}
	if _, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-c2-to-retry", ConversationID: "c2", Body: "timeout then retry", IsFromMe: true,
		Status: "OUTGOING_AWAITING_RETRY", TimestampMS: 4100, SourcePlatform: "sms",
	}, "wire-c2-to-retry", true); err != nil {
		t.Fatal(err)
	}
	toRetryKey, err := store.GetOutgoingSendKey("tmp_c2_timeout_retry")
	if err != nil || toRetryKey.Status != OutgoingSendStatusFailed || toRetryKey.DeliveryStatus != OutgoingSendDeliveryRetrying {
		t.Fatalf("timed-out retry key = (%+v, %v), want status=failed, delivery_status=retrying", toRetryKey, err)
	}
	if ok, err := store.ReclaimOutgoingSendKey("tmp_c2_timeout_retry", toRetryKey.UpdatedAtMS); err != nil || ok {
		t.Fatalf("reclaim of timed-out retrying send = (%v, %v), want false", ok, err)
	}
	// If the phone's retry ultimately fails, delivery_status transitions from 'retrying' -> 'failed' and allows reclaim.
	if _, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-c2-to-retry", ConversationID: "c2", Body: "timeout then retry", IsFromMe: true,
		Status: "OUTGOING_FAILED_NO_RETRY_NO_FALLBACK", TimestampMS: 4200, SourcePlatform: "sms",
	}, "wire-c2-to-retry", true); err != nil {
		t.Fatal(err)
	}
	failedAgainKey, err := store.GetOutgoingSendKey("tmp_c2_timeout_retry")
	if err != nil || failedAgainKey.DeliveryStatus != OutgoingSendDeliveryFailed {
		t.Fatalf("failedAfterRetry = (%+v, %v), want delivery_status=failed", failedAgainKey, err)
	}
	if ok, err := store.ReclaimOutgoingSendKey("tmp_c2_timeout_retry", failedAgainKey.UpdatedAtMS); err != nil || !ok {
		t.Fatalf("reclaim after terminal retry failure = (%v, %v), want true", ok, err)
	}

	// 2e (P1 #4): Delayed initial OUTGOING_SENDING or older-timestamp retry snapshot must NOT clear 'failed'.
	if _, _, err := store.ClaimOutgoingSendKey("tmp_c2_stale_sending", "c2"); err != nil {
		t.Fatal(err)
	}
	localStale, err := store.ReserveGoogleTmpAliasForSendKey("wire-c2-stale-sending", "tmp_c2_stale_sending", "tmp_c2_stale_sending", "c2")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CompleteOutgoingSendKeyForWire("tmp_c2_stale_sending", "wire-c2-stale-sending", localStale, OutgoingSendStatusSent); err != nil {
		t.Fatal(err)
	}
	if _, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-c2-stale", ConversationID: "c2", Body: "delayed sending", IsFromMe: true,
		Status: "OUTGOING_FAILED_GENERIC", TimestampMS: 5100, SourcePlatform: "sms",
	}, "wire-c2-stale-sending", true); err != nil {
		t.Fatal(err)
	}
	for _, stale := range []struct {
		status string
		ts     int64
	}{
		{"OUTGOING_SENDING", 5000},
		{"OUTGOING_SENDING", 5200},
		{"OUTGOING_AWAITING_RETRY", 5050},
	} {
		if _, err := store.StoreGoogleMessageAndReconcile(&Message{
			MessageID: "canon-c2-stale", ConversationID: "c2", Body: "delayed sending", IsFromMe: true,
			Status: stale.status, TimestampMS: stale.ts, SourcePlatform: "sms",
		}, "wire-c2-stale-sending", true); err != nil {
			t.Fatal(err)
		}
		k, err := store.GetOutgoingSendKey("tmp_c2_stale_sending")
		if err != nil || k.DeliveryStatus != OutgoingSendDeliveryFailed {
			t.Fatalf("after stale %s@%d: key = (%+v, %v), want delivery_status=failed", stale.status, stale.ts, k, err)
		}
		m, err := store.GetMessageByID("canon-c2-stale")
		if err != nil || m == nil || m.Status != "OUTGOING_FAILED_GENERIC" {
			t.Fatalf("after stale %s@%d: msg = (%+v, %v), want OUTGOING_FAILED_GENERIC", stale.status, stale.ts, m, err)
		}
	}
}

// Case 3 (+ Required Fixes 1 & 6): Superseded sends cannot overwrite or detach
// a newer send's exact alias (even after the older alias row was deleted on
// takeover or via ResolveAndDeleteTmpPlaceholder / EnsureOutgoingTmpAliasEchoed),
// reclaimed keys ignore late frames from prior attempts, and legitimate late
// echoes after 24h un-echoed alias expiry still succeed when unowned.
func TestDeliveryEvidenceCase3SupersededSendAndOwnedRefusal(t *testing.T) {
	store, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	for _, cid := range []string{"convA", "convB", "convLate"} {
		if err := store.UpsertConversation(&Conversation{ConversationID: cid, Name: cid, SourcePlatform: "sms"}); err != nil {
			t.Fatal(err)
		}
	}

	// 3a. WA claims canon-shared; WB supersedes canon-shared (deleting WA's alias row);
	// WA then replays via all 3 entry points.
	if _, _, err := store.ClaimOutgoingSendKey("key_A", "convA"); err != nil {
		t.Fatal(err)
	}
	localA, err := store.ReserveGoogleTmpAliasForSendKey("wire-A", "key_A", "key_A", "convA")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-shared", ConversationID: "convA", Body: "from A", IsFromMe: true,
		Status: "OUTGOING_COMPLETE", TimestampMS: 1000, SourcePlatform: "sms",
	}, "wire-A", true); err != nil {
		t.Fatal(err)
	}
	if err := store.CompleteOutgoingSendKeyForWire("key_A", "wire-A", localA, OutgoingSendStatusSent); err != nil {
		t.Fatal(err)
	}

	if _, _, err := store.ClaimOutgoingSendKey("key_B", "convB"); err != nil {
		t.Fatal(err)
	}
	localB, err := store.ReserveGoogleTmpAliasForSendKey("wire-B", "key_B", "key_B", "convB")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-shared", ConversationID: "convB", Body: "from B", IsFromMe: true,
		Status: "OUTGOING_DELIVERED", TimestampMS: 2000, SourcePlatform: "sms",
	}, "wire-B", true); err != nil {
		t.Fatal(err)
	}
	if err := store.CompleteOutgoingSendKeyForWire("key_B", "wire-B", localB, OutgoingSendStatusSent); err != nil {
		t.Fatal(err)
	}

	var waAliases int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM outgoing_tmp_aliases WHERE wire_tmp_id = 'wire-A'`).Scan(&waAliases); err != nil || waAliases != 0 {
		t.Fatalf("wire-A alias count after takeover = (%d, %v), want 0 (deleted)", waAliases, err)
	}

	// Replay 1: WA full frame with original timestamp 1000 <= 2000.
	if _, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-shared", ConversationID: "convA", Body: "from A", IsFromMe: true,
		Status: "OUTGOING_FAILED_GENERIC", TimestampMS: 1000, SourcePlatform: "sms",
	}, "wire-A", true); err != nil {
		t.Fatal(err)
	}
	// Replay 2: WA status-only frame with newer timestamp 2500 > 2000.
	if _, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-shared", ConversationID: "convA", Body: "", IsFromMe: true,
		Status: "OUTGOING_FAILED_GENERIC", TimestampMS: 2500, SourcePlatform: "sms",
	}, "wire-A", true); err != nil {
		t.Fatal(err)
	}
	// Replay 3: WA full frame with newer timestamp 2600 > 2000 (already resolved in outgoing_send_keys).
	if _, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-shared", ConversationID: "convA", Body: "from A", IsFromMe: true,
		Status: "OUTGOING_FAILED_GENERIC", TimestampMS: 2600, SourcePlatform: "sms",
	}, "wire-A", true); err != nil {
		t.Fatal(err)
	}
	// Replay 4 & 5: EnsureOutgoingTmpAliasEchoed and ResolveAndDeleteTmpPlaceholder without message context.
	if err := store.EnsureOutgoingTmpAliasEchoed("wire-A", "canon-shared"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.ResolveAndDeleteTmpPlaceholder("wire-A", "canon-shared"); err != nil {
		t.Fatal(err)
	}

	var ownerWire string
	if err := store.db.QueryRow(`SELECT wire_tmp_id FROM outgoing_tmp_aliases WHERE echoed_message_id = 'canon-shared'`).Scan(&ownerWire); err != nil || ownerWire != "wire-B" {
		t.Fatalf("canon-shared owner after WA replays = (%q, %v), want wire-B", ownerWire, err)
	}
	storedShared, err := store.GetMessageByID("canon-shared")
	if err != nil || storedShared == nil || storedShared.ConversationID != "convB" || storedShared.Body != "from B" || storedShared.Status != "OUTGOING_DELIVERED" {
		t.Fatalf("canon-shared mutated by superseded WA replay: (%+v, %v)", storedShared, err)
	}
	msgs := []*Message{storedShared}
	if err := store.AttachMessageIdempotencyKeys(msgs); err != nil {
		t.Fatal(err)
	}
	if msgs[0].IdempotencyKey != "key_B" {
		t.Fatalf("canon-shared IdempotencyKey = %q, want key_B", msgs[0].IdempotencyKey)
	}

	// 3b. Reclaimed key ignores delayed echo/failure/completion from Attempt 1.
	if _, _, err := store.ClaimOutgoingSendKey("key_reclaim", "convA"); err != nil {
		t.Fatal(err)
	}
	localR1, err := store.ReserveGoogleTmpAliasForSendKey("wire-R1", "key_reclaim", "key_reclaim", "convA")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CompleteOutgoingSendKeyForWire("key_reclaim", "wire-R1", localR1, OutgoingSendStatusFailed); err != nil {
		t.Fatal(err)
	}
	r1Key, _ := store.GetOutgoingSendKey("key_reclaim")
	if ok, err := store.ReclaimOutgoingSendKey("key_reclaim", r1Key.UpdatedAtMS); err != nil || !ok {
		t.Fatalf("reclaim key_reclaim = (%v, %v), want true", ok, err)
	}
	if _, err := store.ReserveGoogleTmpAliasForSendKey("wire-R2", "key_reclaim", "key_reclaim", "convA"); err != nil {
		t.Fatal(err)
	}
	// Stale completion and stale failure frame from Attempt 1 (wire-R1) must be no-ops.
	if err := store.CompleteOutgoingSendKeyForWire("key_reclaim", "wire-R1", localR1, OutgoingSendStatusFailed); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordOutgoingDeliveryEvidence("wire-R1", "canon-R1", "OUTGOING_FAILED_GENERIC"); err != nil {
		t.Fatal(err)
	}
	r2Key, err := store.GetOutgoingSendKey("key_reclaim")
	if err != nil || r2Key.Status != OutgoingSendStatusSending || r2Key.WireID != "wire-R2" || r2Key.DeliveryStatus != "" {
		t.Fatalf("Attempt 2 polluted by Attempt 1: (%+v, %v)", r2Key, err)
	}

	// 3c (Required Fix 6): Unowned canonical ID where reserved alias expired after 24h
	// (no outgoing_tmp_aliases row for wire-late) must NOT be refused by the pre-upsert guard.
	if _, _, err := store.ClaimOutgoingSendKey("key_late", "convLate"); err != nil {
		t.Fatal(err)
	}
	localLate, err := store.ReserveGoogleTmpAliasForSendKey("wire-late", "key_late", "key_late", "convLate")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CompleteOutgoingSendKeyForWire("key_late", "wire-late", localLate, OutgoingSendStatusFailed); err != nil {
		t.Fatal(err)
	}
	// Simulate 24h un-echoed alias expiry before late echo arrives on a recycled unaliased message row.
	if _, err := store.db.Exec(`DELETE FROM outgoing_tmp_aliases WHERE wire_tmp_id = 'wire-late'`); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertMessage(&Message{
		MessageID: "canon-unowned-old", ConversationID: "convA", Body: "ancient unaliased", IsFromMe: true,
		Status: "OUTGOING_DELIVERED", TimestampMS: 500, SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-unowned-old", ConversationID: "convLate", Body: "late echo after 24h", IsFromMe: true,
		Status: "OUTGOING_DELIVERED", TimestampMS: 90_000_000, SourcePlatform: "sms",
	}, "wire-late", true); err != nil {
		t.Fatal(err)
	}
	lateKey, err := store.GetOutgoingSendKey("key_late")
	if err != nil || lateKey.DeliveryStatus != OutgoingSendDeliveryDelivered || lateKey.MessageID != "canon-unowned-old" {
		t.Fatalf("late echo after alias expiry = (%+v, %v), want delivered / canon-unowned-old", lateKey, err)
	}
}

// Case 4: Reused Google message IDs (including after 30-day exact alias pruning
// and incoming !IsFromMe reuse) never mutate older claims and never re-attach
// pruned or failed keys on read, while preserving delivery_status='delivered'
// indefinitely for /api/send Retry.
func TestDeliveryEvidenceCase4ReusedGoogleIDAndPrunedAlias(t *testing.T) {
	store, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	for _, cid := range []string{"c4a", "c4b"} {
		if err := store.UpsertConversation(&Conversation{ConversationID: cid, Name: cid, SourcePlatform: "sms"}); err != nil {
			t.Fatal(err)
		}
	}

	// Failed claim K_fail that had echoed canon-reuse-1 with OUTGOING_FAILED_GENERIC.
	if _, _, err := store.ClaimOutgoingSendKey("K_fail", "c4a"); err != nil {
		t.Fatal(err)
	}
	localFail, err := store.ReserveGoogleTmpAliasForSendKey("wire-4-fail", "K_fail", "K_fail", "c4a")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-reuse-1", ConversationID: "c4a", Body: "failed msg", IsFromMe: true,
		Status: "OUTGOING_FAILED_GENERIC", TimestampMS: 1000, SourcePlatform: "sms",
	}, "wire-4-fail", true); err != nil {
		t.Fatal(err)
	}
	if err := store.CompleteOutgoingSendKeyForWire("K_fail", "wire-4-fail", localFail, OutgoingSendStatusFailed); err != nil {
		t.Fatal(err)
	}

	// Delivered claim K_old whose 30-day outgoing_tmp_aliases row was later pruned.
	if _, _, err := store.ClaimOutgoingSendKey("K_old", "c4a"); err != nil {
		t.Fatal(err)
	}
	localOld, err := store.ReserveGoogleTmpAliasForSendKey("wire-4-old", "K_old", "K_old", "c4a")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-reuse-2", ConversationID: "c4a", Body: "old delivered", IsFromMe: true,
		Status: "OUTGOING_DELIVERED", TimestampMS: 1100, SourcePlatform: "sms",
	}, "wire-4-old", true); err != nil {
		t.Fatal(err)
	}
	if err := store.CompleteOutgoingSendKeyForWire("K_old", "wire-4-old", localOld, OutgoingSendStatusSent); err != nil {
		t.Fatal(err)
	}
	// Simulate 30-day alias pruning of wire-4-old.
	if _, err := store.db.Exec(`DELETE FROM outgoing_tmp_aliases WHERE wire_tmp_id = 'wire-4-old'`); err != nil {
		t.Fatal(err)
	}

	// 1. New send K_new reuses canon-reuse-1 (initially OUTGOING_SENDING, then OUTGOING_DELIVERED).
	if _, _, err := store.ClaimOutgoingSendKey("K_new", "c4b"); err != nil {
		t.Fatal(err)
	}
	localNew, err := store.ReserveGoogleTmpAliasForSendKey("wire-4-new", "K_new", "K_new", "c4b")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-reuse-1", ConversationID: "c4b", Body: "new send on reused id", IsFromMe: true,
		Status: "OUTGOING_DELIVERED", TimestampMS: 500_000, SourcePlatform: "sms",
	}, "wire-4-new", true); err != nil {
		t.Fatal(err)
	}
	if err := store.CompleteOutgoingSendKeyForWire("K_new", "wire-4-new", localNew, OutgoingSendStatusSent); err != nil {
		t.Fatal(err)
	}

	// K_fail must still be failed (never falsely marked delivered by canon-reuse-1's reuse!).
	kFail, err := store.GetOutgoingSendKey("K_fail")
	if err != nil || kFail.DeliveryStatus != OutgoingSendDeliveryFailed || kFail.Status != OutgoingSendStatusFailed {
		t.Fatalf("K_fail mutated by reused ID: (%+v, %v)", kFail, err)
	}

	// 2. Untagged phone send reuses canon-reuse-2 in the SAME conversation c4a after 30d alias pruning and fails.
	if _, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-reuse-2", ConversationID: "c4a", Body: "phone send after 30d", IsFromMe: true,
		Status: "OUTGOING_FAILED_GENERIC", TimestampMS: 600_000, SourcePlatform: "sms",
	}, "", true); err != nil {
		t.Fatal(err)
	}
	// K_old must remain 'delivered' (non-reclaimable) even after 30d alias pruning!
	kOld, err := store.GetOutgoingSendKey("K_old")
	if err != nil || kOld.DeliveryStatus != OutgoingSendDeliveryDelivered {
		t.Fatalf("K_old mutated after 30d alias prune: (%+v, %v)", kOld, err)
	}
	if ok, err := store.ReclaimOutgoingSendKey("K_old", kOld.UpdatedAtMS); err != nil || ok {
		t.Fatalf("K_old became reclaimable: (%v, %v)", ok, err)
	}

	// AttachMessageIdempotencyKeys attaches K_new to canon-reuse-1, and attaches nothing to canon-reuse-2 (even in same conversation c4a).
	if _, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-reuse-2", ConversationID: "c4a", Body: "phone send after 30d", IsFromMe: true,
		Status: "OUTGOING_DELIVERED", TimestampMS: 600_100, SourcePlatform: "sms",
	}, "", true); err != nil {
		t.Fatal(err)
	}
	readMsgs := []*Message{
		{MessageID: "canon-reuse-1", ConversationID: "c4b", IsFromMe: true, Status: "OUTGOING_DELIVERED", SourcePlatform: "sms"},
		{MessageID: "canon-reuse-2", ConversationID: "c4a", IsFromMe: true, Status: "OUTGOING_DELIVERED", SourcePlatform: "sms"},
	}
	if err := store.AttachMessageIdempotencyKeys(readMsgs); err != nil {
		t.Fatal(err)
	}
	if readMsgs[0].IdempotencyKey != "K_new" || readMsgs[1].IdempotencyKey != "" {
		t.Fatalf("readMsgs keys = [%q, %q], want [K_new, \"\"]", readMsgs[0].IdempotencyKey, readMsgs[1].IdempotencyKey)
	}

	// 3. Incoming !IsFromMe message reusing canon-reuse-1 deletes K_new's stale exact alias without failing K_new.
	if _, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-reuse-1", ConversationID: "c4b", Body: "incoming peer msg", IsFromMe: false,
		Status: "INCOMING_COMPLETE", TimestampMS: 900_000, SourcePlatform: "sms",
	}, "", true); err != nil {
		t.Fatal(err)
	}
	var aliasCount int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM outgoing_tmp_aliases WHERE echoed_message_id = 'canon-reuse-1'`).Scan(&aliasCount); err != nil || aliasCount != 0 {
		t.Fatalf("stale exact alias survived incoming !IsFromMe message: count=%d err=%v", aliasCount, err)
	}
	kNew, err := store.GetOutgoingSendKey("K_new")
	if err != nil || kNew.DeliveryStatus != OutgoingSendDeliveryDelivered {
		t.Fatalf("K_new delivery_status after incoming reuse = (%+v, %v), want delivered", kNew, err)
	}
}

// Case 5: Untagged heuristic provisional matches never mutate delivery_status
// or attach IdempotencyKey; untagged status updates on an active exact-aliased
// message update delivery_status only when the stored message matches, and
// delete the stale exact alias on any content/media/conversation/time mismatch.
func TestDeliveryEvidenceCase5UntaggedFramesAndReusedID(t *testing.T) {
	store, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	for _, cid := range []string{"c5", "c5_other"} {
		if err := store.UpsertConversation(&Conversation{ConversationID: cid, Name: cid, SourcePlatform: "sms"}); err != nil {
			t.Fatal(err)
		}
	}

	// 5a. Provisional heuristic match must NOT record delivery_status or attach IdempotencyKey.
	if _, _, err := store.ClaimOutgoingSendKey("tmp_c5_prov", "c5"); err != nil {
		t.Fatal(err)
	}
	localProv, err := store.ReserveGoogleTmpAliasForSendKey("wire-c5-prov", "tmp_c5_prov", "tmp_c5_prov", "c5")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.RecordOutgoingMessageForWireTmpID(&Message{
		MessageID: localProv, ConversationID: "c5", Body: "dup body", IsFromMe: true,
		Status: "OUTGOING_SENDING", TimestampMS: 1000, SourcePlatform: "sms",
	}, "wire-c5-prov", ""); err != nil {
		t.Fatal(err)
	}
	// Complete as 'sent' so match_kind = 'exact' is what excludes provisional matches from AttachMessageIdempotencyKeys.
	if err := store.CompleteOutgoingSendKeyForWire("tmp_c5_prov", "wire-c5-prov", localProv, OutgoingSendStatusSent); err != nil {
		t.Fatal(err)
	}
	resProv, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-c5-prov", ConversationID: "c5", Body: "dup body", IsFromMe: true,
		Status: "OUTGOING_DELIVERED", TimestampMS: 1500, SourcePlatform: "sms",
	}, "", true)
	if err != nil || !resProv.MatchedFallback {
		t.Fatalf("expected heuristic provisional fallback, got (%+v, %v)", resProv, err)
	}
	provKey, err := store.GetOutgoingSendKey("tmp_c5_prov")
	if err != nil || provKey.DeliveryStatus != "" {
		t.Fatalf("provisional match leaked into delivery_status: (%+v, %v)", provKey, err)
	}
	provMsgs := []*Message{{MessageID: "canon-c5-prov", ConversationID: "c5", IsFromMe: true, Status: "OUTGOING_DELIVERED", SourcePlatform: "sms"}}
	if err := store.AttachMessageIdempotencyKeys(provMsgs); err != nil {
		t.Fatal(err)
	}
	if provMsgs[0].IdempotencyKey != "" {
		t.Fatalf("provisional match leaked IdempotencyKey = %q, want empty", provMsgs[0].IdempotencyKey)
	}
	// Nor once the send is known to be delivered: which message it became is
	// still a guess, until an echo names the send.
	if err := store.RecordOutgoingDeliveryEvidence("wire-c5-prov", "", "OUTGOING_DELIVERED"); err != nil {
		t.Fatal(err)
	}
	if err := store.AttachMessageIdempotencyKeys(provMsgs); err != nil {
		t.Fatal(err)
	}
	if provMsgs[0].IdempotencyKey != "" {
		t.Fatalf("provisional match of a delivered send leaked IdempotencyKey = %q, want empty", provMsgs[0].IdempotencyKey)
	}
	if _, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-c5-prov", ConversationID: "c5", Body: "dup body", IsFromMe: true,
		Status: "OUTGOING_DELIVERED", TimestampMS: 1500, SourcePlatform: "sms",
	}, "wire-c5-prov", true); err != nil {
		t.Fatal(err)
	}
	if err := store.AttachMessageIdempotencyKeys(provMsgs); err != nil {
		t.Fatal(err)
	}
	if provMsgs[0].IdempotencyKey != "tmp_c5_prov" {
		t.Fatalf("IdempotencyKey after the exact echo = %q, want tmp_c5_prov", provMsgs[0].IdempotencyKey)
	}

	// 5b. Untagged status update on an active exact-aliased message updates delivery_status.
	if _, _, err := store.ClaimOutgoingSendKey("tmp_c5_exact", "c5"); err != nil {
		t.Fatal(err)
	}
	localExact, err := store.ReserveGoogleTmpAliasForSendKey("wire-c5-exact", "tmp_c5_exact", "tmp_c5_exact", "c5")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-c5-exact", ConversationID: "c5", Body: "exact text", IsFromMe: true,
		Status: "OUTGOING_SENDING", TimestampMS: 2000, SourcePlatform: "sms",
	}, "wire-c5-exact", true); err != nil {
		t.Fatal(err)
	}
	if err := store.CompleteOutgoingSendKeyForWire("tmp_c5_exact", "wire-c5-exact", localExact, OutgoingSendStatusSent); err != nil {
		t.Fatal(err)
	}
	// Untagged status-only failure frame for the same message marks delivery_status='failed'.
	if _, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-c5-exact", ConversationID: "c5", Body: "", IsFromMe: true,
		Status: "OUTGOING_FAILED_GENERIC", TimestampMS: 2100, SourcePlatform: "sms",
	}, "", true); err != nil {
		t.Fatal(err)
	}
	exactKey, err := store.GetOutgoingSendKey("tmp_c5_exact")
	if err != nil || exactKey.DeliveryStatus != OutgoingSendDeliveryFailed {
		t.Fatalf("untagged same-message failure = (%+v, %v), want failed", exactKey, err)
	}

	// 5c. Untagged reused ID (e.g. uncaptioned photo reusing a text message's ID)
	// deletes the stale exact alias without marking tmp_c5_exact delivered!
	if _, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-c5-exact", ConversationID: "c5", Body: "", MediaID: "media-new", MimeType: "image/jpeg",
		IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: 2200, SourcePlatform: "sms",
	}, "", true); err != nil {
		t.Fatal(err)
	}
	exactKeyAfterReuse, err := store.GetOutgoingSendKey("tmp_c5_exact")
	if err != nil || exactKeyAfterReuse.DeliveryStatus != OutgoingSendDeliveryFailed {
		t.Fatalf("reused untagged photo falsely delivered old text claim: (%+v, %v)", exactKeyAfterReuse, err)
	}
	var exactCount int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM outgoing_tmp_aliases WHERE wire_tmp_id = 'wire-c5-exact'`).Scan(&exactCount); err != nil || exactCount != 0 {
		t.Fatalf("stale exact alias count after untagged reuse = (%d, %v), want 0", exactCount, err)
	}
	reusedRead := []*Message{{MessageID: "canon-c5-exact", ConversationID: "c5", IsFromMe: true, Status: "OUTGOING_DELIVERED", SourcePlatform: "sms"}}
	if err := store.AttachMessageIdempotencyKeys(reusedRead); err != nil {
		t.Fatal(err)
	}
	if reusedRead[0].IdempotencyKey != "" {
		t.Fatalf("reused untagged photo inherited old key %q, want empty", reusedRead[0].IdempotencyKey)
	}
}

// Case 6 (+ Required Fixes 4 & 5 + Index Query Plan): Pre-upgrade claims
// (wire_id = ”) are never reopened by failure frames and never attach old
// Google keys on reused IDs; BindOutgoingSendKeyWireID fails closed and enforces
// UNIQUE non-empty wire_id; internal/ draft keys are excluded; >200 batching and
// MergeConversationIDs work; and SQLite uses indexes rather than full table scans.
func TestDeliveryEvidenceCase6PreUpgradeFailClosedAndQueryPlan(t *testing.T) {
	store, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	if err := store.UpsertConversation(&Conversation{ConversationID: "c6_src", Name: "Src", SourcePlatform: "sms"}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertConversation(&Conversation{ConversationID: "c6_dst", Name: "Dst", SourcePlatform: "sms"}); err != nil {
		t.Fatal(err)
	}

	// 6a. Pre-upgrade rows (wire_id = '', delivery_status = '').
	if _, err := store.db.Exec(`
		INSERT INTO outgoing_send_keys (idempotency_key, conversation_id, message_id, status, wire_id, delivery_status, created_at, updated_at)
		VALUES
			('pre_sent_google', 'c6_src', 'canon-pre-1', 'sent', '', '', 1000, 1000),
			('pre_failed_google', 'c6_src', 'canon-pre-2', 'failed', '', '', 1000, 1000),
			('pre_failed_wa', 'wa6', 'whatsapp:PRE_FAIL', 'failed', '', '', 1000, 1000)
	`); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordOutgoingDeliveryEvidence("", "canon-pre-1", "OUTGOING_FAILED_GENERIC"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-pre-1", ConversationID: "c6_src", Body: "reused phone send", IsFromMe: true,
		Status: "OUTGOING_FAILED_GENERIC", TimestampMS: 5000, SourcePlatform: "sms",
	}, "", true); err != nil {
		t.Fatal(err)
	}
	preSent, err := store.GetOutgoingSendKey("pre_sent_google")
	if err != nil || preSent.Status != OutgoingSendStatusSent || preSent.DeliveryStatus != "" {
		t.Fatalf("pre-upgrade sent row mutated: (%+v, %v)", preSent, err)
	}
	if ok, err := store.ReclaimOutgoingSendKey("pre_sent_google", 1000); err != nil || ok {
		t.Fatalf("pre-upgrade sent row became reclaimable: (%v, %v)", ok, err)
	}
	// Neither pre_sent_google (wire_id='') nor pre_failed_* may attach IdempotencyKey on reused/read rows.
	preRead := []*Message{
		{MessageID: "canon-pre-1", ConversationID: "c6_src", IsFromMe: true, Status: "OUTGOING_DELIVERED", SourcePlatform: "sms"},
		{MessageID: "canon-pre-2", ConversationID: "c6_src", IsFromMe: true, Status: "OUTGOING_DELIVERED", SourcePlatform: "sms"},
		{MessageID: "whatsapp:PRE_FAIL", ConversationID: "wa6", IsFromMe: true, Status: "delivered", SourcePlatform: "whatsapp"},
	}
	if err := store.AttachMessageIdempotencyKeys(preRead); err != nil {
		t.Fatal(err)
	}
	for i, m := range preRead {
		if m.IdempotencyKey != "" {
			t.Fatalf("preRead[%d] (%s) attached %q, want empty", i, m.MessageID, m.IdempotencyKey)
		}
	}

	// 6b. Fail-closed wire_id binding & UNIQUE partial index on non-empty wire_id.
	if err := store.BindOutgoingSendKeyWireID("nonexistent_key", "wire-missing"); err == nil {
		t.Fatal("expected error binding wire_id onto nonexistent key")
	}
	if err := store.BindOutgoingSendKeyWireID("pre_sent_google", "wire-not-sending"); err == nil {
		t.Fatal("expected error binding wire_id onto non-sending key")
	}
	if _, _, err := store.ClaimOutgoingSendKey("k_unique_1", "c6_src"); err != nil {
		t.Fatal(err)
	}
	if err := store.BindOutgoingSendKeyWireID("k_unique_1", "wire-dup"); err != nil {
		t.Fatal(err)
	}
	if err := store.BindOutgoingSendKeyWireID("k_unique_1", "wire-second"); err == nil {
		t.Fatal("expected error re-binding already-bound sending key")
	}
	if _, _, err := store.ClaimOutgoingSendKey("k_unique_2", "c6_src"); err != nil {
		t.Fatal(err)
	}
	if err := store.BindOutgoingSendKeyWireID("k_unique_2", "wire-dup"); err == nil {
		t.Fatal("expected UNIQUE constraint error binding duplicate wire_id onto second key")
	}

	// 6c. Exclude internal/draft/* keys, migrate conversation_id on MergeConversationIDs, and batch >200 rows.
	if _, _, err := store.ClaimOutgoingSendKey("internal/draft/d1", "c6_src"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ReserveGoogleTmpAliasForSendKey("wire-draft-1", "", "internal/draft/d1", "c6_src"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-draft-1", ConversationID: "c6_src", Body: "draft", IsFromMe: true,
		Status: "OUTGOING_DELIVERED", TimestampMS: 6000, SourcePlatform: "sms",
	}, "wire-draft-1", true); err != nil {
		t.Fatal(err)
	}
	draftRead := []*Message{{MessageID: "canon-draft-1", ConversationID: "c6_src", IsFromMe: true, Status: "OUTGOING_DELIVERED", SourcePlatform: "sms"}}
	if err := store.AttachMessageIdempotencyKeys(draftRead); err != nil {
		t.Fatal(err)
	}
	if draftRead[0].IdempotencyKey != "" {
		t.Fatalf("internal draft key leaked to client: %q", draftRead[0].IdempotencyKey)
	}

	var batchMsgs []*Message
	for i := 0; i < 240; i++ {
		key := fmt.Sprintf("tmp_batch_%03d", i)
		wire := fmt.Sprintf("wire-batch-%03d", i)
		canon := fmt.Sprintf("canon-batch-%03d", i)
		if _, _, err := store.ClaimOutgoingSendKey(key, "c6_src"); err != nil {
			t.Fatal(err)
		}
		if _, err := store.ReserveGoogleTmpAliasForSendKey(wire, key, key, "c6_src"); err != nil {
			t.Fatal(err)
		}
		if _, err := store.StoreGoogleMessageAndReconcile(&Message{
			MessageID: canon, ConversationID: "c6_src", Body: "batch", IsFromMe: true,
			Status: "OUTGOING_DELIVERED", TimestampMS: int64(10_000 + i), SourcePlatform: "sms",
		}, wire, false); err != nil {
			t.Fatal(err)
		}
		batchMsgs = append(batchMsgs, &Message{
			MessageID: canon, ConversationID: "c6_dst", IsFromMe: true, Status: "OUTGOING_DELIVERED", SourcePlatform: "sms",
		})
	}
	if err := store.MergeConversationIDs("c6_src", "c6_dst"); err != nil {
		t.Fatal(err)
	}
	if err := store.AttachMessageIdempotencyKeys(batchMsgs); err != nil {
		t.Fatal(err)
	}
	for i, m := range batchMsgs {
		want := fmt.Sprintf("tmp_batch_%03d", i)
		if m.IdempotencyKey != want {
			t.Fatalf("batchMsgs[%d].IdempotencyKey = %q, want %q", i, m.IdempotencyKey, want)
		}
	}

	// 6d. EXPLAIN QUERY PLAN must use idx_outgoing_send_keys_wire_id and idx_outgoing_send_keys_message_id
	// on the real production queries.
	assertUsesIndex := func(query string, wantIdx string, args ...any) {
		t.Helper()
		rows, err := store.db.Query("EXPLAIN QUERY PLAN "+query, args...)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var details []string
		for rows.Next() {
			var id, parent, notused int
			var detail string
			if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
				t.Fatal(err)
			}
			details = append(details, detail)
		}
		joined := strings.Join(details, " | ")
		if !strings.Contains(joined, wantIdx) || strings.Contains(joined, "SCAN outgoing_send_keys") {
			t.Fatalf("query plan %q = %q, want index %q with no full scan", query, joined, wantIdx)
		}
	}
	assertUsesIndex(
		attachGoogleIdempotencyKeysQuery("?"),
		"idx_outgoing_tmp_aliases_echoed",
		"canon-batch-001", tmpMatchExact, OutgoingSendDeliveryDelivered,
	)
	assertUsesIndex(
		attachOtherIdempotencyKeysQuery("?"),
		"idx_outgoing_send_keys_message_id",
		"whatsapp:1",
		OutgoingSendDeliveryDelivered, OutgoingSendStatusSent, OutgoingSendStatusLocalStoreFailed, OutgoingSendDeliveryFailed, OutgoingSendDeliveryRetrying,
	)
	// P2 #9: EXPLAIN QUERY PLAN on shared production SQL constants in tmp_aliases.go.
	assertAliasUsesIndex := func(query string, wantIdx string, args ...any) {
		t.Helper()
		rows, err := store.db.Query("EXPLAIN QUERY PLAN "+query, args...)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var details []string
		for rows.Next() {
			var id, parent, notused int
			var detail string
			if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
				t.Fatal(err)
			}
			details = append(details, detail)
		}
		joined := strings.Join(details, " | ")
		if !strings.Contains(joined, wantIdx) || strings.Contains(joined, "SCAN outgoing_tmp_aliases") {
			t.Fatalf("query plan %q = %q, want index %q with no full scan", query, joined, wantIdx)
		}
	}
	assertAliasUsesIndex(
		selectTmpAliasByEchoedIDSQL,
		"idx_outgoing_tmp_aliases_echoed",
		"canon-batch-001",
	)
	assertAliasUsesIndex(
		deleteExactTmpAliasByEchoedIDSQL,
		"idx_outgoing_tmp_aliases_echoed",
		"canon-batch-001", tmpMatchExact,
	)
	assertAliasUsesIndex(
		selectExpectedTmpAliasByRemoteIDSQL,
		"idx_outgoing_tmp_aliases_expected",
		"canon-batch-001",
	)
	assertUsesIndex(
		existsResolvedSendKeyForWireSQL,
		"idx_outgoing_send_keys_wire_id",
		"wire-batch-001",
	)
}

func TestDeliveryEvidenceReviewEdgeCases(t *testing.T) {
	store, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	for _, cid := range []string{"conv-edge", "wa-edge"} {
		if err := store.UpsertConversation(&Conversation{ConversationID: cid, Name: cid, SourcePlatform: "sms"}); err != nil {
			t.Fatal(err)
		}
	}

	// P2 #5: Pre-dispatch unaliased delivered message ("OK") must NOT leak 'delivered' onto a new tagged FAILED attempt reusing the same canonical ID.
	if _, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-ok-reuse", ConversationID: "conv-edge", Body: "OK", IsFromMe: true,
		Status: "OUTGOING_DELIVERED", TimestampMS: 1000, SourcePlatform: "sms",
	}, "", true); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.ClaimOutgoingSendKey("key_ok_fail", "conv-edge"); err != nil {
		t.Fatal(err)
	}
	localOK, err := store.ReserveGoogleTmpAliasForSendKey("wire-ok-fail", "key_ok_fail", "key_ok_fail", "conv-edge")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-ok-reuse", ConversationID: "conv-edge", Body: "OK", IsFromMe: true,
		Status: "OUTGOING_FAILED_GENERIC", TimestampMS: 2000, SourcePlatform: "sms",
	}, "wire-ok-fail", true); err != nil {
		t.Fatal(err)
	}
	if err := store.CompleteOutgoingSendKeyForWire("key_ok_fail", "wire-ok-fail", localOK, OutgoingSendStatusSent); err != nil {
		t.Fatal(err)
	}
	kOK, err := store.GetOutgoingSendKey("key_ok_fail")
	if err != nil || kOK.DeliveryStatus != OutgoingSendDeliveryFailed {
		t.Fatalf("pre-dispatch untagged leak: key = (%+v, %v), want delivery_status=failed", kOK, err)
	}

	// P2 #6a & #6c: Superseded Attempt A (after reclaim / takeover by Attempt B) cannot evict B even with newer timestamp,
	// and older conflicting untagged backfill copy of A cannot clobber B or delete B's alias.
	if _, _, err := store.ClaimOutgoingSendKey("key_sup_6", "conv-edge"); err != nil {
		t.Fatal(err)
	}
	local6A, err := store.ReserveGoogleTmpAliasForSendKey("wire-6A", "key_sup_6", "key_sup_6", "conv-edge")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-6-shared", ConversationID: "conv-edge", Body: "attempt A", IsFromMe: true,
		Status: "OUTGOING_FAILED_GENERIC", TimestampMS: 3000, SourcePlatform: "sms",
	}, "wire-6A", true); err != nil {
		t.Fatal(err)
	}
	if err := store.CompleteOutgoingSendKeyForWire("key_sup_6", "wire-6A", local6A, OutgoingSendStatusFailed); err != nil {
		t.Fatal(err)
	}
	k6A, _ := store.GetOutgoingSendKey("key_sup_6")
	if ok, err := store.ReclaimOutgoingSendKey("key_sup_6", k6A.UpdatedAtMS); err != nil || !ok {
		t.Fatalf("reclaim key_sup_6 = (%v, %v), want true", ok, err)
	}
	local6B, err := store.ReserveGoogleTmpAliasForSendKey("wire-6B", "key_sup_6", "key_sup_6", "conv-edge")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-6-shared", ConversationID: "conv-edge", Body: "attempt B", IsFromMe: true,
		Status: "OUTGOING_DELIVERED", TimestampMS: 4000, SourcePlatform: "sms",
	}, "wire-6B", true); err != nil {
		t.Fatal(err)
	}
	if err := store.CompleteOutgoingSendKeyForWire("key_sup_6", "wire-6B", local6B, OutgoingSendStatusSent); err != nil {
		t.Fatal(err)
	}
	// Replay of A with newer timestamp (6a) and older untagged backfill copy of A (6c).
	if _, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-6-shared", ConversationID: "conv-edge", Body: "attempt A", IsFromMe: true,
		Status: "OUTGOING_FAILED_GENERIC", TimestampMS: 5000, SourcePlatform: "sms",
	}, "wire-6A", true); err != nil {
		t.Fatal(err)
	}
	if _, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-6-shared", ConversationID: "conv-edge", Body: "attempt A", IsFromMe: true,
		Status: "OUTGOING_FAILED_GENERIC", TimestampMS: 3000, SourcePlatform: "sms",
	}, "", true); err != nil {
		t.Fatal(err)
	}
	var owner6 string
	if err := store.db.QueryRow(`SELECT wire_tmp_id FROM outgoing_tmp_aliases WHERE echoed_message_id = 'canon-6-shared'`).Scan(&owner6); err != nil || owner6 != "wire-6B" {
		t.Fatalf("canon-6-shared owner = (%q, %v), want wire-6B", owner6, err)
	}
	if m6, err := store.GetMessageByID("canon-6-shared"); err != nil || m6 == nil || m6.Body != "attempt B" {
		t.Fatalf("canon-6-shared body = (%+v, %v), want attempt B", m6, err)
	}

	// P2 #6b: Newer timed-out attempt whose unechoed alias expired at 24h can still retire an older exact owner on genuine delivery.
	if _, _, err := store.ClaimOutgoingSendKey("key_old_6b", "conv-edge"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ReserveGoogleTmpAliasForSendKey("wire-6b-old", "key_old_6b", "key_old_6b", "conv-edge"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-6b-reused", ConversationID: "conv-edge", Body: "older owned", IsFromMe: true,
		Status: "OUTGOING_DELIVERED", TimestampMS: 6000, SourcePlatform: "sms",
	}, "wire-6b-old", true); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.ClaimOutgoingSendKey("key_new_6b", "conv-edge"); err != nil {
		t.Fatal(err)
	}
	local6bNew, err := store.ReserveGoogleTmpAliasForSendKey("wire-6b-new", "key_new_6b", "key_new_6b", "conv-edge")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CompleteOutgoingSendKeyForWire("key_new_6b", "wire-6b-new", local6bNew, OutgoingSendStatusFailed); err != nil {
		t.Fatal(err)
	}
	// Simulate 24h alias pruning of wire-6b-new (removing outgoing_tmp_aliases row while keeping outgoing_wire_watermarks).
	if _, err := store.db.Exec(`DELETE FROM outgoing_tmp_aliases WHERE wire_tmp_id = 'wire-6b-new'`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-6b-reused", ConversationID: "conv-edge", Body: "late timed-out delivery", IsFromMe: true,
		Status: "OUTGOING_DELIVERED", TimestampMS: 90_006_000, SourcePlatform: "sms",
	}, "wire-6b-new", true); err != nil {
		t.Fatal(err)
	}
	k6bNew, err := store.GetOutgoingSendKey("key_new_6b")
	if err != nil || k6bNew.DeliveryStatus != OutgoingSendDeliveryDelivered || k6bNew.MessageID != "canon-6b-reused" {
		t.Fatalf("key_new_6b after 24h expiry = (%+v, %v), want delivered / canon-6b-reused", k6bNew, err)
	}

	// P2 #7a: Thumbnail-to-full-media upgrade keeps exact alias and records delivery_status.
	if _, _, err := store.ClaimOutgoingSendKey("key_thumb", "conv-edge"); err != nil {
		t.Fatal(err)
	}
	localThumb, err := store.ReserveGoogleTmpAliasForSendKey("wire-thumb", "key_thumb", "key_thumb", "conv-edge")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-thumb", ConversationID: "conv-edge", Body: "", MediaID: "thumb-1", ThumbnailMediaID: "thumb-1",
		MimeType: "image/jpeg", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: 7000, SourcePlatform: "sms",
	}, "wire-thumb", true); err != nil {
		t.Fatal(err)
	}
	if err := store.CompleteOutgoingSendKeyForWire("key_thumb", "wire-thumb", localThumb, OutgoingSendStatusSent); err != nil {
		t.Fatal(err)
	}
	if _, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-thumb", ConversationID: "conv-edge", Body: "", MediaID: "full-1",
		MimeType: "image/jpeg", IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: 7050, SourcePlatform: "sms",
	}, "", true); err != nil {
		t.Fatal(err)
	}
	kThumb, err := store.GetOutgoingSendKey("key_thumb")
	if err != nil || kThumb.DeliveryStatus != OutgoingSendDeliveryDelivered {
		t.Fatalf("thumbnail->full media upgrade failed: (%+v, %v)", kThumb, err)
	}

	// P2 #7b: Conflicting untagged reuse freeing canon_X must NOT let v2 expected_remote_id claim an unrelated phone message.
	if _, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-v2-conflict", ConversationID: "conv-edge", Body: "owned msg", IsFromMe: true,
		Status: "OUTGOING_DELIVERED", TimestampMS: 8000, SourcePlatform: "sms",
	}, "wire-v2-old", true); err != nil {
		t.Fatal(err)
	}
	v2PH := GoogleV2PlaceholderID("v2-req-conflict")
	if _, err := store.ProjectGoogleV2OutgoingMessage(&Message{
		MessageID: v2PH, ConversationID: "conv-edge", Body: "v2 intended msg", IsFromMe: true,
		Status: "OUTGOING_SENDING", TimestampMS: 8500, SourcePlatform: "sms",
	}, "v2-req-conflict", "canon-v2-conflict"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-v2-conflict", ConversationID: "conv-edge", Body: "unrelated phone msg", IsFromMe: true,
		Status: "OUTGOING_DELIVERED", TimestampMS: 9000, SourcePlatform: "sms",
	}, "", true); err != nil {
		t.Fatal(err)
	}
	if ph, err := store.GetMessageByID(v2PH); err != nil || ph == nil {
		t.Fatalf("v2 placeholder %s was wrongly deleted by unrelated phone reuse: (%+v, %v)", v2PH, ph, err)
	}

	// P2 #8c: Early WhatsApp delivery receipt before message insert upgrades messages.status to 'delivered'.
	if _, _, err := store.ClaimOutgoingSendKey("key_wa_early", "wa-edge"); err != nil {
		t.Fatal(err)
	}
	const waEarlyID = "whatsapp:EARLY_RECEIPT_8C"
	if err := store.BindOutgoingSendKeyWireID("key_wa_early", waEarlyID); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordOutgoingDeliveryEvidence(waEarlyID, waEarlyID, "delivered"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RecordOutgoingMessageForWireTmpID(&Message{
		MessageID: waEarlyID, ConversationID: "wa-edge", Body: "early wa", IsFromMe: true,
		Status: "sent", TimestampMS: 10_000, SourcePlatform: "whatsapp", SourceID: "EARLY_RECEIPT_8C",
	}, waEarlyID, ""); err != nil {
		t.Fatal(err)
	}
	if mWA, err := store.GetMessageByID(waEarlyID); err != nil || mWA == nil || mWA.Status != "delivered" {
		t.Fatalf("early WA receipt not applied on insert: (%+v, %v), want status=delivered", mWA, err)
	}

	// P2 #9a: AttachMessageIdempotencyKeys rejects stale snapshot whose TimestampMS/Body differs from current canon row.
	staleSnap := []*Message{
		{MessageID: "canon-6-shared", ConversationID: "conv-edge", Body: "attempt A", TimestampMS: 3000, IsFromMe: true, Status: "OUTGOING_DELIVERED", SourcePlatform: "sms"},
	}
	if err := store.AttachMessageIdempotencyKeys(staleSnap); err != nil {
		t.Fatal(err)
	}
	if staleSnap[0].IdempotencyKey != "" {
		t.Fatalf("stale snapshot attached newer key %q, want empty", staleSnap[0].IdempotencyKey)
	}
}

func TestDeliveryEvidenceRound3ReviewFixes(t *testing.T) {
	store, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	for _, cid := range []string{"c-r3", "c-r3-other", "wa-r3"} {
		plat := "sms"
		if cid == "wa-r3" {
			plat = "whatsapp"
		}
		if err := store.UpsertConversation(&Conversation{ConversationID: cid, Name: cid, SourcePlatform: plat}); err != nil {
			t.Fatal(err)
		}
	}

	// 1. P0: Whitespace-only & empty-conv status stub must NOT wipe body or move conversation,
	// and cross-conversation / status-only takeover must be rejected.
	if _, _, err := store.ClaimOutgoingSendKey("k_stub_keep", "c-r3"); err != nil {
		t.Fatal(err)
	}
	localKeep, err := store.ReserveGoogleTmpAliasForSendKey("wire-stub-keep", "k_stub_keep", "k_stub_keep", "c-r3")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-stub-keep", ConversationID: "c-r3", Body: "important text", IsFromMe: true,
		Status: "OUTGOING_SENDING", TimestampMS: 1000, SourcePlatform: "sms",
	}, "wire-stub-keep", true); err != nil {
		t.Fatal(err)
	}
	if err := store.CompleteOutgoingSendKeyForWire("k_stub_keep", "wire-stub-keep", localKeep, OutgoingSendStatusSent); err != nil {
		t.Fatal(err)
	}
	handled, err := store.ReconcileGoogleEmptyStubStatus(&Message{
		MessageID: "canon-stub-keep", ConversationID: "", Body: "   \n\t ", IsFromMe: true,
		Status: "OUTGOING_DELIVERED", TimestampMS: 1100, SourcePlatform: "sms",
	}, "wire-stub-keep", true)
	if err != nil || !handled {
		t.Fatalf("whitespace empty stub reconcile = (%v, %v), want (true, nil)", handled, err)
	}
	keptMsg, err := store.GetMessageByID("canon-stub-keep")
	if err != nil || keptMsg == nil || keptMsg.Body != "important text" || keptMsg.ConversationID != "c-r3" || keptMsg.Status != "OUTGOING_DELIVERED" || keptMsg.TimestampMS != 1100 {
		t.Fatalf("canon-stub-keep corrupted by whitespace stub: (%+v, %v)", keptMsg, err)
	}
	// Cross-conversation tagged stub must be rejected; status-only takeover by another key must NOT attach A's body to B.
	if _, _, err := store.ClaimOutgoingSendKey("k_stub_hijack", "c-r3-other"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ReserveGoogleTmpAliasForSendKey("wire-stub-hijack", "k_stub_hijack", "k_stub_hijack", "c-r3-other"); err != nil {
		t.Fatal(err)
	}
	if h, err := store.ReconcileGoogleEmptyStubStatus(&Message{
		MessageID: "canon-stub-keep", ConversationID: "c-r3", Body: "", IsFromMe: true,
		Status: "OUTGOING_FAILED_GENERIC", TimestampMS: 1200, SourcePlatform: "sms",
	}, "wire-stub-hijack", true); err != nil || h {
		t.Fatalf("cross-conv tagged stub = (%v, %v), want (false, nil)", h, err)
	}
	if _, _, err := store.ClaimOutgoingSendKey("k_stub_b_same", "c-r3"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ReserveGoogleTmpAliasForSendKey("wire-stub-b-same", "k_stub_b_same", "k_stub_b_same", "c-r3"); err != nil {
		t.Fatal(err)
	}
	_, _ = store.ReconcileGoogleEmptyStubStatus(&Message{
		MessageID: "canon-stub-keep", ConversationID: "c-r3", Body: "", IsFromMe: true,
		Status: "OUTGOING_FAILED_GENERIC", TimestampMS: 1200, SourcePlatform: "sms",
	}, "wire-stub-b-same", true)
	if m, _ := store.GetMessageByID("canon-stub-keep"); m == nil || m.Status != "OUTGOING_DELIVERED" {
		t.Fatalf("status-only takeover mutated canon-stub-keep: %+v", m)
	}
	var ownerKeep string
	_ = store.db.QueryRow(`SELECT wire_tmp_id FROM outgoing_tmp_aliases WHERE echoed_message_id = 'canon-stub-keep'`).Scan(&ownerKeep)
	if ownerKeep != "wire-stub-keep" {
		t.Fatalf("canon-stub-keep owner = %q, want wire-stub-keep", ownerKeep)
	}

	// 2. P1 #3: Early tagged FAILED stub before body binds canonical ownership on alias so
	// subsequent untagged AWAITING_RETRY / DELIVERED updates delivery_status and blocks reclaim.
	if _, _, err := store.ClaimOutgoingSendKey("k_early_stub", "c-r3"); err != nil {
		t.Fatal(err)
	}
	localEarly, err := store.ReserveGoogleTmpAliasForSendKey("wire-early-stub", "k_early_stub", "k_early_stub", "c-r3")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CompleteOutgoingSendKeyForWire("k_early_stub", "wire-early-stub", localEarly, OutgoingSendStatusFailed); err != nil {
		t.Fatal(err)
	}
	if h, err := store.ReconcileGoogleEmptyStubStatus(&Message{
		MessageID: "canon-early-stub", ConversationID: "c-r3", Body: "", IsFromMe: true,
		Status: "OUTGOING_FAILED_GENERIC", TimestampMS: 4000, SourcePlatform: "sms",
	}, "wire-early-stub", true); err != nil || !h {
		t.Fatalf("early tagged failed stub = (%v, %v), want (true, nil)", h, err)
	}
	if m, _ := store.GetMessageByID("canon-early-stub"); m != nil {
		t.Fatalf("early tagged stub inserted empty message row: %+v", m)
	}
	// Untagged AWAITING_RETRY arrives before body: must match bound alias and move key to 'retrying'.
	if h, err := store.ReconcileGoogleEmptyStubStatus(&Message{
		MessageID: "canon-early-stub", ConversationID: "c-r3", Body: "", IsFromMe: true,
		Status: "OUTGOING_AWAITING_RETRY", TimestampMS: 4100, SourcePlatform: "sms",
	}, "", true); err != nil || !h {
		t.Fatalf("untagged AWAITING_RETRY after early tagged stub = (%v, %v), want (true, nil)", h, err)
	}
	kEarly, _ := store.GetOutgoingSendKey("k_early_stub")
	if kEarly.DeliveryStatus != OutgoingSendDeliveryRetrying {
		t.Fatalf("k_early_stub delivery_status = %q, want retrying", kEarly.DeliveryStatus)
	}
	if ok, err := store.ReclaimOutgoingSendKey("k_early_stub", kEarly.UpdatedAtMS); err != nil || ok {
		t.Fatalf("reclaim during retrying = (%v, %v), want false", ok, err)
	}
	// Replayed older FAILED (ts 4000) must NOT restore 'failed' or reopen reclaim!
	if h, err := store.ReconcileGoogleEmptyStubStatus(&Message{
		MessageID: "canon-early-stub", ConversationID: "c-r3", Body: "", IsFromMe: true,
		Status: "OUTGOING_FAILED_GENERIC", TimestampMS: 4000, SourcePlatform: "sms",
	}, "", true); err != nil || !h {
		t.Fatalf("replayed older FAILED stub = (%v, %v), want (true, nil)", h, err)
	}
	kEarly, _ = store.GetOutgoingSendKey("k_early_stub")
	if kEarly.DeliveryStatus != OutgoingSendDeliveryRetrying {
		t.Fatalf("replayed older FAILED overwrote retrying: %+v", kEarly)
	}
	// Genuinely newer terminal FAILED (ts 4200) CAN overwrite 'retrying' -> 'failed' and allow reclaim.
	if h, err := store.ReconcileGoogleEmptyStubStatus(&Message{
		MessageID: "canon-early-stub", ConversationID: "c-r3", Body: "", IsFromMe: true,
		Status: "OUTGOING_FAILED_GENERIC", TimestampMS: 4200, SourcePlatform: "sms",
	}, "", true); err != nil || !h {
		t.Fatalf("newer FAILED stub = (%v, %v), want (true, nil)", h, err)
	}
	kEarly, _ = store.GetOutgoingSendKey("k_early_stub")
	if kEarly.DeliveryStatus != OutgoingSendDeliveryFailed {
		t.Fatalf("newer FAILED did not overwrite retrying: %+v", kEarly)
	}

	// 3. P1 #4: Rejected SENDING (ts 5000) after FAILED (ts 5100) must NOT rewind timestamp,
	// so stale AWAITING_RETRY (ts 5050) cannot clear FAILED.
	if _, _, err := store.ClaimOutgoingSendKey("k_ts_rewind", "c-r3"); err != nil {
		t.Fatal(err)
	}
	localTS, err := store.ReserveGoogleTmpAliasForSendKey("wire-ts-rewind", "k_ts_rewind", "k_ts_rewind", "c-r3")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CompleteOutgoingSendKeyForWire("k_ts_rewind", "wire-ts-rewind", localTS, OutgoingSendStatusSent); err != nil {
		t.Fatal(err)
	}
	for _, frame := range []struct {
		status string
		ts     int64
	}{
		{"OUTGOING_FAILED_GENERIC", 5100},
		{"OUTGOING_SENDING", 5000},
		{"OUTGOING_AWAITING_RETRY", 5050},
	} {
		if _, err := store.StoreGoogleMessageAndReconcile(&Message{
			MessageID: "canon-ts-rewind", ConversationID: "c-r3", Body: "ts test", IsFromMe: true,
			Status: frame.status, TimestampMS: frame.ts, SourcePlatform: "sms",
		}, "wire-ts-rewind", true); err != nil {
			t.Fatal(err)
		}
	}
	mTS, _ := store.GetMessageByID("canon-ts-rewind")
	if mTS == nil || mTS.Status != "OUTGOING_FAILED_GENERIC" || mTS.TimestampMS != 5100 {
		t.Fatalf("canon-ts-rewind = %+v, want FAILED at ts 5100", mTS)
	}
	kTS, _ := store.GetOutgoingSendKey("k_ts_rewind")
	if kTS.DeliveryStatus != OutgoingSendDeliveryFailed || kTS.EvidenceTSMS != 5100 {
		t.Fatalf("k_ts_rewind = %+v, want failed at evidence_ts_ms=5100", kTS)
	}

	// 4. P2 #6: Early WhatsApp ServerError ('failed') before message insert sets status='failed' on insert.
	if _, _, err := store.ClaimOutgoingSendKey("k_wa_early_fail", "wa-r3"); err != nil {
		t.Fatal(err)
	}
	const waFailID = "whatsapp:EARLY_FAIL_R3"
	if err := store.BindOutgoingSendKeyWireID("k_wa_early_fail", waFailID); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordOutgoingDeliveryEvidence(waFailID, waFailID, "failed"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RecordOutgoingMessageForWireTmpID(&Message{
		MessageID: waFailID, ConversationID: "wa-r3", Body: "wa fail", IsFromMe: true,
		Status: "sent", TimestampMS: 6000, SourcePlatform: "whatsapp", SourceID: "EARLY_FAIL_R3",
	}, waFailID, ""); err != nil {
		t.Fatal(err)
	}
	if mWAF, _ := store.GetMessageByID(waFailID); mWAF == nil || mWAF.Status != "failed" {
		t.Fatalf("early WA failure rendered as %+v, want status=failed", mWAF)
	}
	// WhatsApp reclaim must NOT insert into outgoing_wire_watermarks.
	if err := store.CompleteOutgoingSendKeyForWire("k_wa_early_fail", waFailID, waFailID, OutgoingSendStatusFailed); err != nil {
		t.Fatal(err)
	}
	kWAF, _ := store.GetOutgoingSendKey("k_wa_early_fail")
	if ok, err := store.ReclaimOutgoingSendKey("k_wa_early_fail", kWAF.UpdatedAtMS); err != nil || !ok {
		t.Fatalf("reclaim WA failed key = (%v, %v), want true", ok, err)
	}
	var waWMCount int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM outgoing_wire_watermarks WHERE wire_tmp_id = ?`, waFailID).Scan(&waWMCount); err != nil || waWMCount != 0 {
		t.Fatalf("WhatsApp wire entered outgoing_wire_watermarks: count=%d err=%v", waWMCount, err)
	}

	// 5. P2 #7: Retained retirement blocks conflicting tagged frame even with no active exact owner,
	// older !IsFromMe backfill frame does not clobber active exact owner,
	// late (>5 min) untagged contentless DELIVERED resolves active AWAITING_RETRY,
	// explicit thumbnail mismatch is rejected, and V2 expected_remote_id Frame 2 is blocked.
	if _, _, err := store.ClaimOutgoingSendKey("k_ret_noowner", "c-r3"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ReserveGoogleTmpAliasForSendKey("wire-ret-old", "k_ret_noowner", "k_ret_noowner", "c-r3"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-ret-noowner", ConversationID: "c-r3", Body: "old attempt", IsFromMe: true,
		Status: "OUTGOING_DELIVERED", TimestampMS: 7000, SourcePlatform: "sms",
	}, "wire-ret-old", true); err != nil {
		t.Fatal(err)
	}
	// Untagged phone reuse retires wire-ret-old and leaves canon-ret-noowner with no active exact owner.
	if _, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-ret-noowner", ConversationID: "c-r3", Body: "phone reuse msg", IsFromMe: true,
		Status: "OUTGOING_DELIVERED", TimestampMS: 500_000, SourcePlatform: "sms",
	}, "", true); err != nil {
		t.Fatal(err)
	}
	// Delayed tagged replay for wire-ret-old must NOT overwrite "phone reuse msg".
	if _, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-ret-noowner", ConversationID: "c-r3", Body: "old attempt", IsFromMe: true,
		Status: "OUTGOING_FAILED_GENERIC", TimestampMS: 600_000, SourcePlatform: "sms",
	}, "wire-ret-old", true); err != nil {
		t.Fatal(err)
	}
	if mRet, _ := store.GetMessageByID("canon-ret-noowner"); mRet == nil || mRet.Body != "phone reuse msg" || mRet.Status != "OUTGOING_DELIVERED" {
		t.Fatalf("retired wire overwrote unowned canon-ret-noowner: %+v", mRet)
	}

	// Older incoming (!IsFromMe) backfill frame reusing active exact-owned canon_X must be ignored.
	if _, _, err := store.ClaimOutgoingSendKey("k_in_backfill", "c-r3"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ReserveGoogleTmpAliasForSendKey("wire-in-bf", "k_in_backfill", "k_in_backfill", "c-r3"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-in-bf", ConversationID: "c-r3", Body: "my newer outgoing", IsFromMe: true,
		Status: "OUTGOING_DELIVERED", TimestampMS: 800_000, SourcePlatform: "sms",
	}, "wire-in-bf", true); err != nil {
		t.Fatal(err)
	}
	if _, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-in-bf", ConversationID: "c-r3", Body: "ancient incoming backfill", IsFromMe: false,
		Status: "INCOMING_COMPLETE", TimestampMS: 1000, SourcePlatform: "sms",
	}, "", false); err != nil {
		t.Fatal(err)
	}
	if mBF, _ := store.GetMessageByID("canon-in-bf"); mBF == nil || !mBF.IsFromMe || mBF.Body != "my newer outgoing" {
		t.Fatalf("older incoming backfill clobbered canon-in-bf: %+v", mBF)
	}
	var bfOwner string
	if err := store.db.QueryRow(selectTmpAliasByEchoedIDSQL, "canon-in-bf").Scan(&bfOwner, new(string), new(int64)); err != nil || bfOwner != "wire-in-bf" {
		t.Fatalf("older incoming backfill deleted exact alias: (%q, %v)", bfOwner, err)
	}

	// Late (>5 min) untagged contentless DELIVERED for active exact-owned AWAITING_RETRY.
	if _, _, err := store.ClaimOutgoingSendKey("k_late_retry", "c-r3"); err != nil {
		t.Fatal(err)
	}
	localLateRetry, err := store.ReserveGoogleTmpAliasForSendKey("wire-late-retry", "k_late_retry", "k_late_retry", "c-r3")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-late-retry", ConversationID: "c-r3", Body: "slow rcs", IsFromMe: true,
		Status: "OUTGOING_AWAITING_RETRY", TimestampMS: 10_000, SourcePlatform: "sms",
	}, "wire-late-retry", true); err != nil {
		t.Fatal(err)
	}
	if err := store.CompleteOutgoingSendKeyForWire("k_late_retry", "wire-late-retry", localLateRetry, OutgoingSendStatusFailed); err != nil {
		t.Fatal(err)
	}
	if h, err := store.ReconcileGoogleEmptyStubStatus(&Message{
		MessageID: "canon-late-retry", ConversationID: "c-r3", Body: "", IsFromMe: true,
		Status: "OUTGOING_DELIVERED", TimestampMS: 10_000 + 600_000, SourcePlatform: "sms",
	}, "", true); err != nil || !h {
		t.Fatalf("late (>5 min) untagged DELIVERED stub = (%v, %v), want (true, nil)", h, err)
	}
	kLateRetry, _ := store.GetOutgoingSendKey("k_late_retry")
	if kLateRetry.DeliveryStatus != OutgoingSendDeliveryDelivered {
		t.Fatalf("late (>5 min) untagged DELIVERED did not mark delivered: %+v", kLateRetry)
	}

	// Explicit thumbnail mismatch must NOT match thumbnail-to-full-media upgrade.
	if isSameGoogleMessageForStatusUpdate(
		&Message{ConversationID: "c-r3", IsFromMe: true, SourcePlatform: "sms", MediaID: "thumb-1", ThumbnailMediaID: "thumb-1", MimeType: "image/jpeg", TimestampMS: 1000},
		&Message{ConversationID: "c-r3", IsFromMe: true, SourcePlatform: "sms", MediaID: "full-2", ThumbnailMediaID: "thumb-2", MimeType: "image/jpeg", TimestampMS: 1050},
	) {
		t.Fatal("explicit thumbnail mismatch matched as same Google message")
	}

	// V2 expected_remote_id Frame 2 replay of unrelated phone message must NOT bypass corroboration.
	if _, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-v2-f2", ConversationID: "c-r3", Body: "owned v2 old", IsFromMe: true,
		Status: "OUTGOING_DELIVERED", TimestampMS: 20_000, SourcePlatform: "sms",
	}, "wire-v2-old2", true); err != nil {
		t.Fatal(err)
	}
	v2PH2 := GoogleV2PlaceholderID("v2-req-f2")
	if _, err := store.ProjectGoogleV2OutgoingMessage(&Message{
		MessageID: v2PH2, ConversationID: "c-r3", Body: "intended v2 msg", IsFromMe: true,
		Status: "OUTGOING_SENDING", TimestampMS: 20_500, SourcePlatform: "sms",
	}, "v2-req-f2", "canon-v2-f2"); err != nil {
		t.Fatal(err)
	}
	for _, ts := range []int64{21_000, 21_100} {
		if _, err := store.StoreGoogleMessageAndReconcile(&Message{
			MessageID: "canon-v2-f2", ConversationID: "c-r3", Body: "unrelated phone msg", IsFromMe: true,
			Status: "OUTGOING_DELIVERED", TimestampMS: ts, SourcePlatform: "sms",
		}, "", true); err != nil {
			t.Fatal(err)
		}
	}
	if ph, _ := store.GetMessageByID(v2PH2); ph == nil {
		t.Fatalf("v2 placeholder %s was wrongly deleted on Frame 2 replay", v2PH2)
	}

	// Read-only snapshot GetConversationMessagesWithIdempotencyKeys returns keys cleanly.
	msgs, err := store.GetConversationMessagesWithIdempotencyKeys(context.Background(), "c-r3", 0, "", 0, "", 50, true)
	if err != nil {
		t.Fatalf("GetConversationMessagesWithIdempotencyKeys: %v", err)
	}
	foundLateRetry := false
	for _, m := range msgs {
		if m.MessageID == "canon-late-retry" && m.IdempotencyKey == "k_late_retry" {
			foundLateRetry = true
		}
	}
	if !foundLateRetry {
		t.Fatalf("GetConversationMessagesWithIdempotencyKeys missing k_late_retry on canon-late-retry")
	}

	// Expired watermark pruning when alias is already gone and created_at < echoCutoff.
	oldCreated := time.Now().Add(-31 * 24 * time.Hour).UnixMilli()
	if _, err := store.db.Exec(`INSERT INTO outgoing_wire_watermarks (wire_tmp_id, after_seq, retired, created_at) VALUES ('wire-expired-wm', 1, 1, ?)`, oldCreated); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RepairOrphanTmpMessages(); err != nil {
		t.Fatal(err)
	}
	var wmRem int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM outgoing_wire_watermarks WHERE wire_tmp_id = 'wire-expired-wm'`).Scan(&wmRem); err != nil || wmRem != 0 {
		t.Fatalf("expired watermark was not pruned: count=%d err=%v", wmRem, err)
	}

	// Migration seeding: creating outgoing_wire_watermarks on an existing DB with outgoing_tmp_aliases
	// seeds non-synthetic wires and skips synthetic unpaired:/repair: rows.
	if _, err := store.db.Exec(`DROP TABLE outgoing_wire_watermarks`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`
		INSERT OR IGNORE INTO outgoing_tmp_aliases (wire_tmp_id, local_message_id, echoed_message_id, conversation_id, match_kind, after_seq, created_at)
		VALUES ('wire-mig-seed', 'tmp_mig', '', 'c-r3', '', 42, 12345),
		       ('unpaired:tmp_syn', 'tmp_syn', 'canon-syn', 'c-r3', 'provisional', -1, 12345)
	`); err != nil {
		t.Fatal(err)
	}
	if err := store.migrate(); err != nil {
		t.Fatalf("re-migrate to seed watermarks: %v", err)
	}
	var seededSeq int64
	if err := store.db.QueryRow(`SELECT after_seq FROM outgoing_wire_watermarks WHERE wire_tmp_id = 'wire-mig-seed'`).Scan(&seededSeq); err != nil || seededSeq != 42 {
		t.Fatalf("seeded watermark after_seq = (%d, %v), want 42", seededSeq, err)
	}
	var synCount int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM outgoing_wire_watermarks WHERE wire_tmp_id = 'unpaired:tmp_syn'`).Scan(&synCount); err != nil || synCount != 0 {
		t.Fatalf("synthetic wire seeded into watermarks: count=%d err=%v", synCount, err)
	}
}

func TestDeliveryEvidenceRound4ReviewFixes(t *testing.T) {
	store, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	for _, cid := range []string{"c-r4", "c-r4-other"} {
		if err := store.UpsertConversation(&Conversation{ConversationID: cid, Name: cid, SourcePlatform: "sms"}); err != nil {
			t.Fatal(err)
		}
	}

	// 1a. P1: Early tagged FAILED stub + subsequent untagged DELIVERED body frame
	// must NOT retire wire_1 or drop delivery evidence, and must delete placeholder.
	if _, _, err := store.ClaimOutgoingSendKey("k_r4_untagged_del", "c-r4"); err != nil {
		t.Fatal(err)
	}
	localUDel, err := store.ReserveGoogleTmpAliasForSendKey("wire-r4-u-del", "k_r4_untagged_del", "k_r4_untagged_del", "c-r4")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.RecordOutgoingMessageForWireTmpID(&Message{
		MessageID: localUDel, ConversationID: "c-r4", Body: "retry body", IsFromMe: true,
		Status: "OUTGOING_SENDING", TimestampMS: 10_000, SourcePlatform: "sms",
	}, "wire-r4-u-del", ""); err != nil {
		t.Fatal(err)
	}
	if err := store.CompleteOutgoingSendKeyForWire("k_r4_untagged_del", "wire-r4-u-del", localUDel, OutgoingSendStatusFailed); err != nil {
		t.Fatal(err)
	}
	if h, err := store.ReconcileGoogleEmptyStubStatus(&Message{
		MessageID: "canon-r4-u-del", ConversationID: "c-r4", Body: "", IsFromMe: true,
		Status: "OUTGOING_FAILED_GENERIC", TimestampMS: 10_100, SourcePlatform: "sms",
	}, "wire-r4-u-del", true); err != nil || !h {
		t.Fatalf("early tagged stub = (%v, %v), want (true, nil)", h, err)
	}
	resUDel, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-r4-u-del", ConversationID: "c-r4", Body: "retry body", IsFromMe: true,
		Status: "OUTGOING_DELIVERED", TimestampMS: 10_200, SourcePlatform: "sms",
	}, "", true)
	if err != nil {
		t.Fatal(err)
	}
	if !resUDel.MatchedAlias || len(resUDel.DeletedPlaceholderIDs) != 1 || resUDel.DeletedPlaceholderIDs[0] != localUDel {
		t.Fatalf("untagged body after early stub = %+v, want MatchedAlias=true and deleted %q", resUDel, localUDel)
	}
	if ph, _ := store.GetMessageByID(localUDel); ph != nil {
		t.Fatalf("placeholder %q survived untagged body reconcile: %+v", localUDel, ph)
	}
	if mUDel, _ := store.GetMessageByID("canon-r4-u-del"); mUDel == nil || mUDel.Status != "OUTGOING_DELIVERED" {
		t.Fatalf("canon-r4-u-del = %+v, want OUTGOING_DELIVERED", mUDel)
	}
	var retiredUDel int
	if err := store.db.QueryRow(`SELECT retired FROM outgoing_wire_watermarks WHERE wire_tmp_id = 'wire-r4-u-del'`).Scan(&retiredUDel); err != nil || retiredUDel != 0 {
		t.Fatalf("wire-r4-u-del watermark retired = (%d, %v), want 0", retiredUDel, err)
	}
	var ownerUDel string
	if err := store.db.QueryRow(selectTmpAliasByEchoedIDSQL, "canon-r4-u-del").Scan(&ownerUDel, new(string), new(int64)); err != nil || ownerUDel != "wire-r4-u-del" {
		t.Fatalf("canon-r4-u-del alias owner = (%q, %v), want wire-r4-u-del", ownerUDel, err)
	}
	kUDel, _ := store.GetOutgoingSendKey("k_r4_untagged_del")
	if kUDel.DeliveryStatus != OutgoingSendDeliveryDelivered || kUDel.MessageID != "canon-r4-u-del" {
		t.Fatalf("k_r4_untagged_del = %+v, want delivered/canon-r4-u-del", kUDel)
	}
	if ok, err := store.ReclaimOutgoingSendKey("k_r4_untagged_del", kUDel.UpdatedAtMS); err != nil || ok {
		t.Fatalf("reclaim delivered key = (%v, %v), want false", ok, err)
	}

	// 1b. P1: Early tagged FAILED stub + subsequent untagged AWAITING_RETRY body frame
	// moves key to 'retrying' and blocks reclaim.
	if _, _, err := store.ClaimOutgoingSendKey("k_r4_untagged_ret", "c-r4"); err != nil {
		t.Fatal(err)
	}
	localURet, err := store.ReserveGoogleTmpAliasForSendKey("wire-r4-u-ret", "k_r4_untagged_ret", "k_r4_untagged_ret", "c-r4")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.RecordOutgoingMessageForWireTmpID(&Message{
		MessageID: localURet, ConversationID: "c-r4", Body: "awaiting body", IsFromMe: true,
		Status: "OUTGOING_SENDING", TimestampMS: 11_000, SourcePlatform: "sms",
	}, "wire-r4-u-ret", ""); err != nil {
		t.Fatal(err)
	}
	if err := store.CompleteOutgoingSendKeyForWire("k_r4_untagged_ret", "wire-r4-u-ret", localURet, OutgoingSendStatusFailed); err != nil {
		t.Fatal(err)
	}
	if h, err := store.ReconcileGoogleEmptyStubStatus(&Message{
		MessageID: "canon-r4-u-ret", ConversationID: "c-r4", Body: "", IsFromMe: true,
		Status: "OUTGOING_FAILED_GENERIC", TimestampMS: 11_100, SourcePlatform: "sms",
	}, "wire-r4-u-ret", true); err != nil || !h {
		t.Fatalf("early tagged failed stub = (%v, %v), want (true, nil)", h, err)
	}
	resURet, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-r4-u-ret", ConversationID: "c-r4", Body: "awaiting body", IsFromMe: true,
		Status: "OUTGOING_AWAITING_RETRY", TimestampMS: 11_200, SourcePlatform: "sms",
	}, "", true)
	if err != nil || !resURet.MatchedAlias {
		t.Fatalf("untagged AWAITING_RETRY body = (%+v, %v), want MatchedAlias=true", resURet, err)
	}
	kURet, _ := store.GetOutgoingSendKey("k_r4_untagged_ret")
	if kURet.DeliveryStatus != OutgoingSendDeliveryRetrying || kURet.MessageID != "canon-r4-u-ret" {
		t.Fatalf("k_r4_untagged_ret = %+v, want retrying/canon-r4-u-ret", kURet)
	}
	if ok, err := store.ReclaimOutgoingSendKey("k_r4_untagged_ret", kURet.UpdatedAtMS); err != nil || ok {
		t.Fatalf("reclaim retrying key = (%v, %v), want false", ok, err)
	}

	// 1c. P1: Early tagged FAILED stub + delayed tagged OUTGOING_SENDING body frame
	// must NOT downgrade stored status to OUTGOING_SENDING.
	if _, _, err := store.ClaimOutgoingSendKey("k_r4_tagged_sending", "c-r4"); err != nil {
		t.Fatal(err)
	}
	localTSend, err := store.ReserveGoogleTmpAliasForSendKey("wire-r4-t-send", "k_r4_tagged_sending", "k_r4_tagged_sending", "c-r4")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.RecordOutgoingMessageForWireTmpID(&Message{
		MessageID: localTSend, ConversationID: "c-r4", Body: "delayed sending body", IsFromMe: true,
		Status: "OUTGOING_SENDING", TimestampMS: 12_000, SourcePlatform: "sms",
	}, "wire-r4-t-send", ""); err != nil {
		t.Fatal(err)
	}
	if err := store.CompleteOutgoingSendKeyForWire("k_r4_tagged_sending", "wire-r4-t-send", localTSend, OutgoingSendStatusFailed); err != nil {
		t.Fatal(err)
	}
	if h, err := store.ReconcileGoogleEmptyStubStatus(&Message{
		MessageID: "canon-r4-t-send", ConversationID: "c-r4", Body: "", IsFromMe: true,
		Status: "OUTGOING_FAILED_GENERIC", TimestampMS: 12_200, SourcePlatform: "sms",
	}, "wire-r4-t-send", true); err != nil || !h {
		t.Fatalf("early tagged stub = (%v, %v), want (true, nil)", h, err)
	}
	if _, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-r4-t-send", ConversationID: "c-r4", Body: "delayed sending body", IsFromMe: true,
		Status: "OUTGOING_SENDING", TimestampMS: 12_000, SourcePlatform: "sms",
	}, "wire-r4-t-send", true); err != nil {
		t.Fatal(err)
	}
	if mTSend, _ := store.GetMessageByID("canon-r4-t-send"); mTSend == nil || mTSend.Status != "OUTGOING_FAILED_GENERIC" || mTSend.TimestampMS != 12_200 {
		t.Fatalf("canon-r4-t-send = %+v, want OUTGOING_FAILED_GENERIC at ts 12200", mTSend)
	}
	if ph, _ := store.GetMessageByID(localTSend); ph != nil {
		t.Fatalf("placeholder %q survived tagged delayed sending body: %+v", localTSend, ph)
	}

	// 1d. P1: Incompatible untagged frame after early tagged stub retires alias & keeps placeholder.
	if _, _, err := store.ClaimOutgoingSendKey("k_r4_incompat", "c-r4"); err != nil {
		t.Fatal(err)
	}
	localIncompat, err := store.ReserveGoogleTmpAliasForSendKey("wire-r4-incompat", "k_r4_incompat", "k_r4_incompat", "c-r4")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.RecordOutgoingMessageForWireTmpID(&Message{
		MessageID: localIncompat, ConversationID: "c-r4", Body: "intended msg", IsFromMe: true,
		Status: "OUTGOING_SENDING", TimestampMS: 13_000, SourcePlatform: "sms",
	}, "wire-r4-incompat", ""); err != nil {
		t.Fatal(err)
	}
	if err := store.CompleteOutgoingSendKeyForWire("k_r4_incompat", "wire-r4-incompat", localIncompat, OutgoingSendStatusFailed); err != nil {
		t.Fatal(err)
	}
	if h, err := store.ReconcileGoogleEmptyStubStatus(&Message{
		MessageID: "canon-r4-incompat", ConversationID: "c-r4", Body: "", IsFromMe: true,
		Status: "OUTGOING_FAILED_GENERIC", TimestampMS: 13_100, SourcePlatform: "sms",
	}, "wire-r4-incompat", true); err != nil || !h {
		t.Fatalf("early tagged stub = (%v, %v), want (true, nil)", h, err)
	}
	resIncompat, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-r4-incompat", ConversationID: "c-r4", Body: "different phone msg", IsFromMe: true,
		Status: "OUTGOING_DELIVERED", TimestampMS: 13_200, SourcePlatform: "sms",
	}, "", true)
	if err != nil || resIncompat.MatchedAlias {
		t.Fatalf("incompatible untagged reuse = (%+v, %v), want MatchedAlias=false", resIncompat, err)
	}
	if ph, _ := store.GetMessageByID(localIncompat); ph == nil {
		t.Fatalf("placeholder %q should remain on incompatible untagged reuse", localIncompat)
	}
	kIncompat, _ := store.GetOutgoingSendKey("k_r4_incompat")
	if kIncompat.DeliveryStatus != OutgoingSendDeliveryFailed {
		t.Fatalf("k_r4_incompat delivery_status = %q, want failed", kIncompat.DeliveryStatus)
	}

	// 2. P2: recordSendKeyDeliveryTx failed->failed advances evidence_ts_ms and
	// failed->failed / delivered->delivered backfill empty/tmp message_id.
	if _, _, err := store.ClaimOutgoingSendKey("k_r4_ff", "c-r4"); err != nil {
		t.Fatal(err)
	}
	localFF, err := store.ReserveGoogleTmpAliasForSendKey("wire-r4-ff", "k_r4_ff", "k_r4_ff", "c-r4")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CompleteOutgoingSendKeyForWire("k_r4_ff", "wire-r4-ff", localFF, OutgoingSendStatusFailed); err != nil {
		t.Fatal(err)
	}
	if err := recordSendKeyDeliveryTx(store.db, "wire-r4-ff", "", "OUTGOING_FAILED_GENERIC", 4000); err != nil {
		t.Fatal(err)
	}
	if err := recordSendKeyDeliveryTx(store.db, "wire-r4-ff", "canon-r4-ff", "OUTGOING_FAILED_GENERIC", 5000); err != nil {
		t.Fatal(err)
	}
	// Stale AWAITING_RETRY at 4500 < 5000 must NOT overwrite failed!
	if err := recordSendKeyDeliveryTx(store.db, "wire-r4-ff", "canon-r4-ff", "OUTGOING_AWAITING_RETRY", 4500); err != nil {
		t.Fatal(err)
	}
	kFF, _ := store.GetOutgoingSendKey("k_r4_ff")
	if kFF.DeliveryStatus != OutgoingSendDeliveryFailed || kFF.EvidenceTSMS != 5000 || kFF.MessageID != "canon-r4-ff" {
		t.Fatalf("k_r4_ff = %+v, want failed / evidence_ts_ms=5000 / canon-r4-ff", kFF)
	}

	if _, _, err := store.ClaimOutgoingSendKey("k_r4_dd", "c-r4"); err != nil {
		t.Fatal(err)
	}
	localDD, err := store.ReserveGoogleTmpAliasForSendKey("wire-r4-dd", "k_r4_dd", "k_r4_dd", "c-r4")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CompleteOutgoingSendKeyForWire("k_r4_dd", "wire-r4-dd", localDD, OutgoingSendStatusSent); err != nil {
		t.Fatal(err)
	}
	if err := recordSendKeyDeliveryTx(store.db, "wire-r4-dd", "", "OUTGOING_DELIVERED", 6000); err != nil {
		t.Fatal(err)
	}
	if err := recordSendKeyDeliveryTx(store.db, "wire-r4-dd", "canon-r4-dd", "OUTGOING_DELIVERED", 6100); err != nil {
		t.Fatal(err)
	}
	kDD, _ := store.GetOutgoingSendKey("k_r4_dd")
	if kDD.DeliveryStatus != OutgoingSendDeliveryDelivered || kDD.MessageID != "canon-r4-dd" {
		t.Fatalf("k_r4_dd = %+v, want delivered / canon-r4-dd", kDD)
	}

	// 3. P2: Recreating an expired alias restores after_seq from nonretired outgoing_wire_watermarks.
	if _, _, err := store.ClaimOutgoingSendKey("k_r4_seq_earlier", "c-r4"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ReserveGoogleTmpAliasForSendKey("wire-r4-seq-1", "k_r4_seq_earlier", "k_r4_seq_earlier", "c-r4"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.ClaimOutgoingSendKey("k_r4_seq_later", "c-r4"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ReserveGoogleTmpAliasForSendKey("wire-r4-seq-2", "k_r4_seq_later", "k_r4_seq_later", "c-r4"); err != nil {
		t.Fatal(err)
	}
	// Bump ingest_seq via StoreGoogleMessageAndReconcile so wire-r4-seq-3's watermark > wire-r4-seq-1's watermark.
	if _, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-r4-seq-bump", ConversationID: "c-r4", Body: "bump", IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: 14_000, SourcePlatform: "sms",
	}, "", false); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.ClaimOutgoingSendKey("k_r4_seq_newest", "c-r4"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ReserveGoogleTmpAliasForSendKey("wire-r4-seq-3", "k_r4_seq_newest", "k_r4_seq_newest", "c-r4"); err != nil {
		t.Fatal(err)
	}
	// Simultaneous reservation (same after_seq as wire-r4-seq-3).
	if _, _, err := store.ClaimOutgoingSendKey("k_r4_seq_simul", "c-r4"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ReserveGoogleTmpAliasForSendKey("wire-r4-seq-4", "k_r4_seq_simul", "k_r4_seq_simul", "c-r4"); err != nil {
		t.Fatal(err)
	}
	var seq1WM, seq3WM int64
	if err := store.db.QueryRow(`SELECT after_seq FROM outgoing_wire_watermarks WHERE wire_tmp_id = 'wire-r4-seq-1'`).Scan(&seq1WM); err != nil {
		t.Fatal(err)
	}
	if err := store.db.QueryRow(`SELECT after_seq FROM outgoing_wire_watermarks WHERE wire_tmp_id = 'wire-r4-seq-3'`).Scan(&seq3WM); err != nil || seq3WM <= seq1WM {
		t.Fatalf("wire-r4-seq-3 watermark = (%d, %v), want > %d", seq3WM, err, seq1WM)
	}
	// Expire wire-r4-seq-3 alias before recreating it on StoreGoogleMessageAndReconcile.
	if _, err := store.db.Exec(`DELETE FROM outgoing_tmp_aliases WHERE wire_tmp_id = 'wire-r4-seq-3'`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-r4-seq", ConversationID: "c-r4", Body: "seq owner", IsFromMe: true,
		Status: "OUTGOING_DELIVERED", TimestampMS: 15_000, SourcePlatform: "sms",
	}, "wire-r4-seq-3", true); err != nil {
		t.Fatal(err)
	}
	var recreatedSeq int64
	if err := store.db.QueryRow(`SELECT after_seq FROM outgoing_tmp_aliases WHERE wire_tmp_id = 'wire-r4-seq-3'`).Scan(&recreatedSeq); err != nil || recreatedSeq != seq3WM {
		t.Fatalf("recreated alias after_seq = (%d, %v), want %d", recreatedSeq, err, seq3WM)
	}
	// Older wire-r4-seq-1 (< seq3WM) must NOT retire wire-r4-seq-3 or record stub evidence against canon-r4-seq.
	if h, err := store.ReconcileGoogleEmptyStubStatus(&Message{
		MessageID: "canon-r4-seq", ConversationID: "c-r4", Body: "", IsFromMe: true,
		Status: "OUTGOING_FAILED_GENERIC", TimestampMS: 16_000, SourcePlatform: "sms",
	}, "wire-r4-seq-1", true); err != nil || h {
		t.Fatalf("older wire-r4-seq-1 stub after alias recreation = (%v, %v), want (false, nil)", h, err)
	}
	// Simultaneous wire-r4-seq-4 (== seq3WM) records wire-only evidence without mutating canon-r4-seq or wire-r4-seq-3.
	if h, err := store.ReconcileGoogleEmptyStubStatus(&Message{
		MessageID: "canon-r4-seq", ConversationID: "c-r4", Body: "", IsFromMe: true,
		Status: "OUTGOING_FAILED_GENERIC", TimestampMS: 16_000, SourcePlatform: "sms",
	}, "wire-r4-seq-4", true); err != nil || !h {
		t.Fatalf("simultaneous wire-r4-seq-4 stub = (%v, %v), want (true, nil)", h, err)
	}
	if kSimul, _ := store.GetOutgoingSendKey("k_r4_seq_simul"); kSimul == nil || kSimul.DeliveryStatus != OutgoingSendDeliveryFailed || kSimul.MessageID != "" {
		t.Fatalf("k_r4_seq_simul = %+v, want wire-only failed", kSimul)
	}
	if _, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-r4-seq", ConversationID: "c-r4", Body: "seq owner", IsFromMe: true,
		Status: "OUTGOING_FAILED_GENERIC", TimestampMS: 16_000, SourcePlatform: "sms",
	}, "wire-r4-seq-1", true); err != nil {
		t.Fatal(err)
	}
	var seqOwner string
	if err := store.db.QueryRow(selectTmpAliasByEchoedIDSQL, "canon-r4-seq").Scan(&seqOwner, new(string), new(int64)); err != nil || seqOwner != "wire-r4-seq-3" {
		t.Fatalf("canon-r4-seq owner = (%q, %v), want wire-r4-seq-3", seqOwner, err)
	}

	// 4. P2: V2 expected_remote_id protection when canon_X already held an unowned/phone message
	// across projection, reprojection, contentless Frame 1, and startup repair.
	if err := store.UpsertMessage(&Message{
		MessageID: "canon-r4-v2-phone", ConversationID: "c-r4", Body: "phone originated", IsFromMe: true,
		Status: "OUTGOING_DELIVERED", TimestampMS: 20_000, SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}
	v2PhonePH := GoogleV2PlaceholderID("v2-req-phone")
	proj1, err := store.ProjectGoogleV2OutgoingMessage(&Message{
		MessageID: v2PhonePH, ConversationID: "c-r4", Body: "intended v2 msg", IsFromMe: true,
		Status: "OUTGOING_SENDING", TimestampMS: 20_500, SourcePlatform: "sms",
	}, "v2-req-phone", "canon-r4-v2-phone")
	if err != nil || proj1.ResolvedID != v2PhonePH {
		t.Fatalf("ProjectGoogleV2OutgoingMessage initial on uncorroborated canon = (%+v, %v), want ResolvedID=%q", proj1, err, v2PhonePH)
	}
	proj2, err := store.ProjectGoogleV2OutgoingMessage(&Message{
		MessageID: v2PhonePH, ConversationID: "c-r4", Body: "intended v2 msg", IsFromMe: true,
		Status: "OUTGOING_SENDING", TimestampMS: 20_500, SourcePlatform: "sms",
	}, "v2-req-phone", "canon-r4-v2-phone")
	if err != nil || proj2.ResolvedID != v2PhonePH {
		t.Fatalf("ProjectGoogleV2OutgoingMessage reprojection = (%+v, %v), want ResolvedID=%q", proj2, err, v2PhonePH)
	}
	// Simulate pre-existing expected_remote_id pointing at unrelated canon-r4-v2-phone.
	if _, err := store.db.Exec(`UPDATE outgoing_tmp_aliases SET expected_remote_id = 'canon-r4-v2-phone' WHERE wire_tmp_id = 'v2-req-phone'`); err != nil {
		t.Fatal(err)
	}
	planUncorrob, err := store.PlanTmpPlaceholderRepair(false)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range planUncorrob {
		if item.PlaceholderID == v2PhonePH {
			t.Fatalf("PlanTmpPlaceholderRepair planned uncorroborated V2 placeholder: %+v", item)
		}
	}
	if repaired, err := store.RepairOrphanTmpMessages(); err != nil || repaired != 0 {
		t.Fatalf("RepairOrphanTmpMessages deleted uncorroborated V2 placeholder: (%d, %v)", repaired, err)
	}
	if ph, _ := store.GetMessageByID(v2PhonePH); ph == nil {
		t.Fatalf("V2 placeholder %q was deleted by RepairOrphanTmpMessages", v2PhonePH)
	}
	// Contentless Frame 1 arriving on existing canon-r4-v2-phone must NOT match and MUST clear expected_remote_id.
	if _, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-r4-v2-phone", ConversationID: "c-r4", Body: "", IsFromMe: true,
		Status: "OUTGOING_DELIVERED", TimestampMS: 20_600, SourcePlatform: "sms",
	}, "", true); err != nil {
		t.Fatal(err)
	}
	var expRem string
	if err := store.db.QueryRow(`SELECT expected_remote_id FROM outgoing_tmp_aliases WHERE wire_tmp_id = 'v2-req-phone'`).Scan(&expRem); err != nil || expRem != "" {
		t.Fatalf("expected_remote_id after contentless Frame 1 = (%q, %v), want empty", expRem, err)
	}
	if ph, _ := store.GetMessageByID(v2PhonePH); ph == nil {
		t.Fatalf("V2 placeholder %q was deleted after contentless Frame 1", v2PhonePH)
	}
}
