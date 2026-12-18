package db

import (
	"path/filepath"
	"testing"
	"time"
)

func TestOutgoingSendKeyClaimCompleteRelease(t *testing.T) {
	store, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	claimed, item, err := store.ClaimOutgoingSendKey("tmp_key_1", "conv1")
	if err != nil {
		t.Fatal(err)
	}
	if !claimed {
		t.Fatal("first claim was not granted")
	}
	if item == nil || item.Status != OutgoingSendStatusSending || item.ConversationID != "conv1" {
		t.Fatalf("unexpected first claim: %#v", item)
	}

	claimed, item, err = store.ClaimOutgoingSendKey("tmp_key_1", "conv1")
	if err != nil {
		t.Fatal(err)
	}
	if claimed {
		t.Fatal("duplicate claim was granted")
	}
	if item == nil || item.Status != OutgoingSendStatusSending {
		t.Fatalf("unexpected duplicate item: %#v", item)
	}

	if err := store.CompleteOutgoingSendKey("tmp_key_1", "msg1", OutgoingSendStatusSent); err != nil {
		t.Fatal(err)
	}
	item, err = store.GetOutgoingSendKey("tmp_key_1")
	if err != nil {
		t.Fatal(err)
	}
	if item == nil || item.MessageID != "msg1" || item.Status != OutgoingSendStatusSent {
		t.Fatalf("unexpected completed item: %#v", item)
	}

	if err := store.ReleaseOutgoingSendKey("tmp_key_1"); err != nil {
		t.Fatal(err)
	}
	item, err = store.GetOutgoingSendKey("tmp_key_1")
	if err != nil {
		t.Fatal(err)
	}
	if item != nil {
		t.Fatalf("released key still exists: %#v", item)
	}
}

// TestOutgoingSendKeyFailedClaimBlocksResend locks in the invariant the Google
// ambiguous-send handling relies on: when a send errors ambiguously (the request
// may have reached the platform), the claim is COMPLETED as failed — and a
// retry with the same key must still be deduped, never re-granted, or it would
// re-dispatch and deliver a duplicate. A key that was RELEASED (the send
// provably did not dispatch, e.g. auth rejection) can be claimed again.
func TestOutgoingSendKeyFailedClaimBlocksResend(t *testing.T) {
	store, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	if claimed, _, err := store.ClaimOutgoingSendKey("tmp_ambig", "conv1"); err != nil || !claimed {
		t.Fatalf("first claim: claimed=%v err=%v", claimed, err)
	}
	// Ambiguous send error → keep the claim as failed.
	if err := store.CompleteOutgoingSendKey("tmp_ambig", "", OutgoingSendStatusFailed); err != nil {
		t.Fatal(err)
	}
	claimed, item, err := store.ClaimOutgoingSendKey("tmp_ambig", "conv1")
	if err != nil {
		t.Fatal(err)
	}
	if claimed {
		t.Fatal("a retained (failed) claim must dedup a retry, not re-grant the claim")
	}
	if item == nil || item.Status != OutgoingSendStatusFailed {
		t.Fatalf("expected retained failed claim, got %#v", item)
	}

	// A released key (provably-not-dispatched path) can be claimed again so a
	// post-re-pair retry sends the message exactly once.
	if err := store.ReleaseOutgoingSendKey("tmp_ambig"); err != nil {
		t.Fatal(err)
	}
	if claimed, _, err := store.ClaimOutgoingSendKey("tmp_ambig", "conv1"); err != nil || !claimed {
		t.Fatalf("post-release re-claim: claimed=%v err=%v", claimed, err)
	}
}

// A refused claim must come with the send that holds the key: the HTTP handlers
// answer SUCCESS when there is none. Here another process keeps taking the key
// and releasing it. It retries without waiting, so its release lands as soon as
// a refused claim lets go of the database.
func TestRefusedClaimReturnsTheSendThatHoldsTheKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "messages.db")
	store, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	other, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if _, err := other.db.Exec("PRAGMA busy_timeout = 0"); err != nil {
		t.Fatal(err)
	}
	// SQLite doesn't queue its callers, so the other connection can hold the
	// store off for longer than its usual 5 seconds. That isn't a failure here.
	if _, err := store.db.Exec("PRAGMA busy_timeout = 60000"); err != nil {
		t.Fatal(err)
	}

	stop, stopped := make(chan struct{}), make(chan struct{})
	defer func() {
		close(stop)
		<-stopped
	}()
	go func() {
		defer close(stopped)
		for {
			for claimed := false; !claimed; {
				select {
				case <-stop:
					return
				default:
				}
				var holder *OutgoingSendKey
				claimed, holder, _ = other.ClaimOutgoingSendKey("tmp_shared", "conv1")
				if !claimed && holder != nil {
					// The store has the key and needs the lock to release it.
					time.Sleep(time.Millisecond)
				}
			}
			for other.ReleaseOutgoingSendKey("tmp_shared") != nil {
			}
		}
	}()

	refused := 0
	for deadline := time.Now().Add(10 * time.Second); refused < 300 && time.Now().Before(deadline); {
		claimed, holder, err := store.ClaimOutgoingSendKey("tmp_shared", "conv2")
		if err != nil {
			t.Fatalf("claim: %v", err)
		}
		want := "conv1"
		if claimed {
			want = "conv2"
			if err := store.ReleaseOutgoingSendKey("tmp_shared"); err != nil {
				t.Fatalf("release: %v", err)
			}
		} else {
			refused++
		}
		if holder == nil || holder.Key != "tmp_shared" || holder.ConversationID != want ||
			holder.Status != OutgoingSendStatusSending || holder.MessageID != "" {
			t.Fatalf("claimed = %v after %d refusals, with send %+v; want the one for %s", claimed, refused, holder, want)
		}
	}
	if refused == 0 {
		t.Fatal("no claim was refused")
	}
}

// Two tabs can ask to repeat the same send at once, and only one may. Its time
// must also move on when the clock was set back, or the same request would work
// again later.
func TestReclaimOutgoingSendKeyWorksOnce(t *testing.T) {
	store, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, _, err := store.ClaimOutgoingSendKey("tmp_key", "conv1"); err != nil {
		t.Fatal(err)
	}
	ahead := time.Now().Add(time.Hour).UnixMilli()
	if _, err := store.db.Exec(`UPDATE outgoing_send_keys SET updated_at = ?`, ahead); err != nil {
		t.Fatal(err)
	}
	won := make(chan bool)
	for range 8 {
		go func() {
			ok, err := store.ReclaimOutgoingSendKey("tmp_key", ahead)
			if err != nil {
				t.Error(err)
			}
			won <- ok
		}()
	}
	wins := 0
	for range 8 {
		if <-won {
			wins++
		}
	}
	item, err := store.GetOutgoingSendKey("tmp_key")
	if err != nil {
		t.Fatal(err)
	}
	if wins != 1 || item.UpdatedAtMS <= ahead {
		t.Fatalf("%d of 8 took it over, and its time went from %d to %d", wins, ahead, item.UpdatedAtMS)
	}
}

// Only a send that never finished or that failed can go out again. One that
// went out can't, and neither can one that was already repeated.
func TestReclaimOutgoingSendKeyByStatus(t *testing.T) {
	store, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	for status, want := range map[string]bool{
		OutgoingSendStatusSending:          true,
		OutgoingSendStatusFailed:           true,
		OutgoingSendStatusSent:             false,
		OutgoingSendStatusDelivered:        false,
		OutgoingSendStatusLocalStoreFailed: false,
	} {
		key := "tmp_" + status
		if _, _, err := store.ClaimOutgoingSendKey(key, "conv1"); err != nil {
			t.Fatal(err)
		}
		if status != OutgoingSendStatusSending {
			if err := store.CompleteOutgoingSendKey(key, "", status); err != nil {
				t.Fatal(err)
			}
		}
		// As if it changed a moment from now, so a time that stands still shows.
		ahead := time.Now().Add(time.Hour).UnixMilli()
		if _, err := store.db.Exec(`UPDATE outgoing_send_keys SET updated_at = ? WHERE idempotency_key = ?`, ahead, key); err != nil {
			t.Fatal(err)
		}
		if ok, err := store.ReclaimOutgoingSendKey(key, ahead); err != nil || ok != want {
			t.Fatalf("%s: reclaimed = %v, %v; want %v", status, ok, err, want)
		}
		if !want {
			continue
		}
		reclaimed, err := store.GetOutgoingSendKey(key)
		if err != nil || reclaimed.Status != OutgoingSendStatusSending || reclaimed.UpdatedAtMS <= ahead {
			t.Fatalf("%s: reclaimed key = %+v, %v; want sending, changed after %d", status, reclaimed, err, ahead)
		}
		if err := store.CompleteOutgoingSendKey(key, "", OutgoingSendStatusFailed); err != nil {
			t.Fatal(err)
		}
		if failed, err := store.GetOutgoingSendKey(key); err != nil || failed.UpdatedAtMS < reclaimed.UpdatedAtMS {
			t.Fatalf("%s: key after the second failure = %+v, %v; want a time no earlier than %d", status, failed, err, reclaimed.UpdatedAtMS)
		}
		if ok, err := store.ReclaimOutgoingSendKey(key, ahead); err != nil || ok {
			t.Fatalf("%s: one decision repeated two sends (%v, %v)", status, ok, err)
		}
	}
}

func TestOutgoingSendKeysDeliveryAndFailureLifecycle(t *testing.T) {
	store, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	// 1. Google send accepted as OUTGOING_SENDING stays "sent" (not delivered),
	//    then transitions to "delivered" on OUTGOING_DELIVERED or "failed" on OUTGOING_FAILED_GENERIC.
	if _, _, err := store.ClaimOutgoingSendKey("tmp_g_ok", "c1"); err != nil {
		t.Fatal(err)
	}
	if err := store.RegisterOutgoingTmpAlias("wire-g-ok", "tmp_g_ok"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RecordOutgoingMessageForWireTmpID(&Message{
		MessageID: "tmp_g_ok", ConversationID: "c1", Body: "hello", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: 1000,
	}, "wire-g-ok", ""); err != nil {
		t.Fatal(err)
	}
	if err := store.CompleteOutgoingSendKey("tmp_g_ok", "tmp_g_ok", OutgoingSendStatusSent); err != nil {
		t.Fatal(err)
	}
	if got, err := store.GetOutgoingSendKey("tmp_g_ok"); err != nil || got.Status != OutgoingSendStatusSent {
		t.Fatalf("after OUTGOING_SENDING: %+v, %v; want sent", got, err)
	}
	if _, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "g-canon-ok", ConversationID: "c1", Body: "hello", IsFromMe: true, Status: "OUTGOING_SENT", TimestampMS: 1050,
	}, "wire-g-ok", false); err != nil {
		t.Fatal(err)
	}
	if got, err := store.GetOutgoingSendKey("tmp_g_ok"); err != nil || got.MessageID != "g-canon-ok" || got.Status != OutgoingSendStatusSent {
		t.Fatalf("after OUTGOING_SENT: %+v, %v; want g-canon-ok / sent", got, err)
	}
	if _, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "g-canon-ok", ConversationID: "c1", Body: "hello", IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: 1100,
	}, "wire-g-ok", false); err != nil {
		t.Fatal(err)
	}
	if got, err := store.GetOutgoingSendKey("tmp_g_ok"); err != nil || got.MessageID != "g-canon-ok" || got.Status != OutgoingSendStatusDelivered {
		t.Fatalf("after OUTGOING_DELIVERED: %+v, %v; want g-canon-ok / delivered", got, err)
	}
	// Delivery is final: a stale OUTGOING_FAILED_GENERIC must NOT override delivered.
	if _, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "g-canon-ok", ConversationID: "c1", Body: "hello", IsFromMe: true, Status: "OUTGOING_FAILED_GENERIC", TimestampMS: 1150,
	}, "", false); err != nil {
		t.Fatal(err)
	}
	if got, err := store.GetOutgoingSendKey("tmp_g_ok"); err != nil || got.Status != OutgoingSendStatusDelivered {
		t.Fatalf("stale OUTGOING_FAILED_GENERIC overrode delivered: %+v, %v; want delivered", got, err)
	}

	// 2. Google accepted photo that later reports OUTGOING_FAILED_GENERIC transitions to failed.
	if _, _, err := store.ClaimOutgoingSendKey("tmp_g_photo", "c1"); err != nil {
		t.Fatal(err)
	}
	if err := store.RegisterOutgoingTmpAlias("wire-g-photo", "tmp_g_photo"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RecordOutgoingMessageForWireTmpID(&Message{
		MessageID: "tmp_g_photo", ConversationID: "c1", MediaID: "m1", MimeType: "image/jpeg", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: 2000,
	}, "wire-g-photo", ""); err != nil {
		t.Fatal(err)
	}
	if err := store.CompleteOutgoingSendKey("tmp_g_photo", "tmp_g_photo", OutgoingSendStatusSent); err != nil {
		t.Fatal(err)
	}
	if _, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "g-canon-photo", ConversationID: "c1", MediaID: "m1", MimeType: "image/jpeg", IsFromMe: true, Status: "OUTGOING_FAILED_GENERIC", TimestampMS: 2100,
	}, "wire-g-photo", false); err != nil {
		t.Fatal(err)
	}
	if got, err := store.GetOutgoingSendKey("tmp_g_photo"); err != nil || got.MessageID != "g-canon-photo" || got.Status != OutgoingSendStatusFailed {
		t.Fatalf("after OUTGOING_FAILED_GENERIC: %+v, %v; want g-canon-photo / failed", got, err)
	}
	// Stale OUTGOING_SENT must NOT clear a real failure.
	if _, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "g-canon-photo", ConversationID: "c1", MediaID: "m1", MimeType: "image/jpeg", IsFromMe: true, Status: "OUTGOING_SENT", TimestampMS: 2150,
	}, "", false); err != nil {
		t.Fatal(err)
	}
	if got, err := store.GetOutgoingSendKey("tmp_g_photo"); err != nil || got.Status != OutgoingSendStatusFailed {
		t.Fatalf("stale OUTGOING_SENT cleared failure: %+v, %v; want failed", got, err)
	}

	// 3. Timed-out Google send stored as failed resolves when exact echo delivers later.
	if _, _, err := store.ClaimOutgoingSendKey("tmp_g_timeout", "c1"); err != nil {
		t.Fatal(err)
	}
	if err := store.RegisterOutgoingTmpAlias("wire-g-timeout", "tmp_g_timeout"); err != nil {
		t.Fatal(err)
	}
	if err := store.CompleteOutgoingSendKey("tmp_g_timeout", "tmp_g_timeout", OutgoingSendStatusFailed); err != nil {
		t.Fatal(err)
	}
	if _, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "g-canon-timeout", ConversationID: "c1", Body: "timed out but delivered", IsFromMe: true, Status: "OUTGOING_COMPLETE", TimestampMS: 3100,
	}, "wire-g-timeout", false); err != nil {
		t.Fatal(err)
	}
	if got, err := store.GetOutgoingSendKey("tmp_g_timeout"); err != nil || got.MessageID != "g-canon-timeout" || got.Status != OutgoingSendStatusDelivered {
		t.Fatalf("after late OUTGOING_COMPLETE: %+v, %v; want g-canon-timeout / delivered", got, err)
	}

	// 4. Provisional alias must NOT be resolved by CompleteOutgoingSendKey (exact only).
	if _, _, err := store.ClaimOutgoingSendKey("tmp_g_prov", "c1"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`
		INSERT INTO outgoing_tmp_aliases (wire_tmp_id, local_message_id, echoed_message_id, conversation_id, match_kind, created_at, matched_at)
		VALUES ('wire-g-prov', 'tmp_g_prov', 'g-canon-prov', 'c1', 'provisional', 1000, 1001)
	`); err != nil {
		t.Fatal(err)
	}
	if err := store.CompleteOutgoingSendKey("tmp_g_prov", "tmp_g_prov", OutgoingSendStatusFailed); err != nil {
		t.Fatal(err)
	}
	if got, err := store.GetOutgoingSendKey("tmp_g_prov"); err != nil || got.MessageID != "tmp_g_prov" || got.Status != OutgoingSendStatusFailed {
		t.Fatalf("provisional alias leaked into send key: %+v, %v; want tmp_g_prov / failed", got, err)
	}

	// 5. WhatsApp failed claim with preserved transport ID promotes on echo/receipt.
	if _, _, err := store.ClaimOutgoingSendKey("tmp_wa_err", "whatsapp:123@s.whatsapp.net"); err != nil {
		t.Fatal(err)
	}
	if err := store.CompleteOutgoingSendKey("tmp_wa_err", "whatsapp:WA_ID_1", OutgoingSendStatusFailed); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertMessage(&Message{
		MessageID: "whatsapp:WA_ID_1", ConversationID: "whatsapp:123@s.whatsapp.net", Body: "hi", IsFromMe: true, Status: "sent", TimestampMS: 4000, SourcePlatform: "whatsapp",
	}); err != nil {
		t.Fatal(err)
	}
	if got, err := store.GetOutgoingSendKey("tmp_wa_err"); err != nil || got.Status != OutgoingSendStatusFailed {
		t.Fatalf("after WhatsApp sent echo: %+v, %v; want failed (sent never overrides failure)", got, err)
	}
	if err := store.UpsertMessage(&Message{
		MessageID: "whatsapp:WA_ID_1", ConversationID: "whatsapp:123@s.whatsapp.net", Body: "hi", IsFromMe: true, Status: "delivered", TimestampMS: 4000, SourcePlatform: "whatsapp",
	}); err != nil {
		t.Fatal(err)
	}
	if got, err := store.GetOutgoingSendKey("tmp_wa_err"); err != nil || got.Status != OutgoingSendStatusDelivered {
		t.Fatalf("after WhatsApp delivered receipt: %+v, %v; want delivered", got, err)
	}

	// 6. Reclaim clears message_id so a replayed failure for the old attempt cannot fail the new live send.
	if _, _, err := store.ClaimOutgoingSendKey("tmp_reclaim_clear", "c1"); err != nil {
		t.Fatal(err)
	}
	if err := store.CompleteOutgoingSendKey("tmp_reclaim_clear", "old-msg-id", OutgoingSendStatusFailed); err != nil {
		t.Fatal(err)
	}
	prev, err := store.GetOutgoingSendKey("tmp_reclaim_clear")
	if err != nil {
		t.Fatal(err)
	}
	ok, err := store.ReclaimOutgoingSendKey("tmp_reclaim_clear", prev.UpdatedAtMS)
	if err != nil || !ok {
		t.Fatalf("ReclaimOutgoingSendKey = %v, %v; want true", ok, err)
	}
	reclaimed, err := store.GetOutgoingSendKey("tmp_reclaim_clear")
	if err != nil || reclaimed.MessageID != "" || reclaimed.Status != OutgoingSendStatusSending {
		t.Fatalf("after reclaim = %+v, %v; want empty message_id / sending", reclaimed, err)
	}
	if err := store.UpsertMessage(&Message{
		MessageID: "old-msg-id", ConversationID: "c1", Body: "old", IsFromMe: true, Status: "OUTGOING_FAILED_GENERIC", TimestampMS: 5000,
	}); err != nil {
		t.Fatal(err)
	}
	if got, err := store.GetOutgoingSendKey("tmp_reclaim_clear"); err != nil || got.Status != OutgoingSendStatusSending {
		t.Fatalf("replayed failure for old-msg-id failed live send: %+v, %v; want sending", got, err)
	}
}
