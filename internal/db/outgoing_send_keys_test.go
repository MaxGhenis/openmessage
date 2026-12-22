package db

import (
	"context"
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

	if err := store.ReleaseOutgoingSendKey("tmp_key_1", 0); err != nil {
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
	if err := store.ReleaseOutgoingSendKey("tmp_ambig", 0); err != nil {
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
			for other.ReleaseOutgoingSendKey("tmp_shared", 0) != nil {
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
			if err := store.ReleaseOutgoingSendKey("tmp_shared", 0); err != nil {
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

// A repeat that sent nothing gives the key back to the send it took over, which
// may have gone out. That send's time then allows one more repeat.
func TestReleasedRepeatGivesTheKeyBackToTheFirstSend(t *testing.T) {
	store, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	const key, firstWire, secondWire, thirdWire = "tmp_key", "whatsapp:one", "whatsapp:two", "whatsapp:three"
	check := func(step string, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", step, err)
		}
	}
	get := func() OutgoingSendKey {
		t.Helper()
		item, err := store.GetOutgoingSendKey(key)
		if err != nil || item == nil {
			t.Fatalf("get key = %+v, %v", item, err)
		}
		return *item
	}

	_, _, err = store.ClaimOutgoingSendKey(key, "whatsapp:chat")
	check("claim", err)
	check("bind", store.BindOutgoingSendKeyWireID(key, firstWire))
	check("fail", store.CompleteOutgoingSendKeyForWire(key, firstWire, firstWire, OutgoingSendStatusFailed))
	first := get()
	repeat := func(want bool) {
		t.Helper()
		if ok, err := store.ReclaimOutgoingSendKey(key, first.UpdatedAtMS); err != nil || ok != want {
			t.Fatalf("repeat the first send = %v, %v; want %v", ok, err, want)
		}
	}
	givenBack := OutgoingSendKey{
		Key: key, ConversationID: "whatsapp:chat", Status: OutgoingSendStatusFailed,
		CreatedAtMS: first.CreatedAtMS, UpdatedAtMS: first.UpdatedAtMS,
	}
	wantGivenBack := func(step string) {
		t.Helper()
		if got := get(); got != givenBack {
			t.Fatalf("%s: key = %+v, want %+v", step, got, givenBack)
		}
	}

	repeat(true)
	check("release unbound", store.ReleaseUnboundOutgoingSendKey(key, first.UpdatedAtMS))
	wantGivenBack("a repeat that was never bound")

	repeat(true)
	check("bind again", store.BindOutgoingSendKeyWireID(key, secondWire))
	bound := get()
	check("release unbound", store.ReleaseUnboundOutgoingSendKey(key, first.UpdatedAtMS))
	if got := get(); got != bound {
		t.Fatalf("a bound repeat was released as unbound: %+v, want %+v", got, bound)
	}
	check("failure report", recordSendKeyDeliveryTx(store.db, secondWire, secondWire, "failed", 5000))
	check("release", store.ReleaseOutgoingSendKey(key, first.UpdatedAtMS))
	wantGivenBack("a bound repeat")
	for _, wire := range []string{firstWire, secondWire} {
		check("late report", store.RecordOutgoingDeliveryEvidence(wire, wire, "delivered"))
		wantGivenBack("a late report for " + wire)
	}

	repeat(true)
	repeat(false)
	check("bind a third time", store.BindOutgoingSendKeyWireID(key, thirdWire))
	check("delivery report", store.RecordOutgoingDeliveryEvidence(thirdWire, thirdWire, "delivered"))
	delivered := get()
	check("release", store.ReleaseOutgoingSendKey(key, first.UpdatedAtMS))
	if got := get(); got != delivered || got.DeliveryStatus != OutgoingSendDeliveryDelivered {
		t.Fatalf("a delivered repeat was given back: %+v, want %+v", got, delivered)
	}
	repeat(false)
}

func TestCompleteOutgoingSendKeyIgnoresProvisionalAlias(t *testing.T) {
	store, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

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
}

func TestAttachMessageIdempotencyKeysTracksDirectAndReplacedGoogleIDs(t *testing.T) {
	store, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	if err := store.UpsertConversation(&Conversation{ConversationID: "conv-keys", Name: "Sarah", SourcePlatform: "sms"}); err != nil {
		t.Fatal(err)
	}

	// 1. Direct exact Google send promoted to canonical ID.
	if claimed, _, err := store.ClaimOutgoingSendKey("tmp_key_exact", "conv-keys"); err != nil || !claimed {
		t.Fatalf("claim exact: %v %v", claimed, err)
	}
	if _, err := store.ReserveGoogleTmpAliasForSendKey("wire-exact", "tmp_key_exact", "tmp_key_exact", "conv-keys"); err != nil {
		t.Fatalf("reserve exact: %v", err)
	}
	if _, err := store.RecordOutgoingMessageForWireTmpID(&Message{
		MessageID: "tmp_key_exact", ConversationID: "conv-keys", Body: "ok", IsFromMe: true, TimestampMS: 1000, Status: "OUTGOING_SENDING", SourcePlatform: "sms",
	}, "wire-exact", ""); err != nil {
		t.Fatal(err)
	}
	if err := store.CompleteOutgoingSendKeyForWire("tmp_key_exact", "wire-exact", "tmp_key_exact", OutgoingSendStatusSent); err != nil {
		t.Fatal(err)
	}
	if _, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-exact-1", ConversationID: "conv-keys", Body: "ok", IsFromMe: true, TimestampMS: 1001, Status: "OUTGOING_DELIVERED", SourcePlatform: "sms",
	}, "wire-exact", true); err != nil {
		t.Fatal(err)
	}

	// 2. Provisional (untagged) Google echo must NOT attach an IdempotencyKey
	// because provisional matches can pair one photo's echo with another's placeholder.
	if claimed, _, err := store.ClaimOutgoingSendKey("tmp_key_prov", "conv-keys"); err != nil || !claimed {
		t.Fatalf("claim prov: %v %v", claimed, err)
	}
	if _, err := store.RecordOutgoingMessageForWireTmpID(&Message{
		MessageID: "tmp_key_prov", ConversationID: "conv-keys", Body: "ok", IsFromMe: true, TimestampMS: 2000, Status: "OUTGOING_SENDING", SourcePlatform: "sms",
	}, "", ""); err != nil {
		t.Fatal(err)
	}
	if err := store.CompleteOutgoingSendKey("tmp_key_prov", "tmp_key_prov", OutgoingSendStatusSent); err != nil {
		t.Fatal(err)
	}
	if _, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-prov-2", ConversationID: "conv-keys", Body: "ok", IsFromMe: true, TimestampMS: 2005, Status: "OUTGOING_DELIVERED", SourcePlatform: "sms",
	}, "", true); err != nil {
		t.Fatal(err)
	}

	// 3. Internal draft claim must not be exposed even with an exact alias + delivered status.
	if claimed, _, err := store.ClaimOutgoingSendKey("internal/draft/d1", "conv-keys"); err != nil || !claimed {
		t.Fatalf("claim internal draft: %v %v", claimed, err)
	}
	if _, err := store.ReserveGoogleTmpAliasForSendKey("wire-draft-3", "tmp_draft_3", "internal/draft/d1", "conv-keys"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-draft-3", ConversationID: "conv-keys", Body: "draft", IsFromMe: true, TimestampMS: 3000, Status: "OUTGOING_DELIVERED", SourcePlatform: "sms",
	}, "wire-draft-3", true); err != nil {
		t.Fatal(err)
	}
	if err := store.CompleteOutgoingSendKeyForWire("internal/draft/d1", "wire-draft-3", "canon-draft-3", OutgoingSendStatusSent); err != nil {
		t.Fatal(err)
	}

	// 4. Still-sending (OUTGOING_SENDING) media send must not carry a confirming
	// IdempotencyKey before delivery completes, even with an exact alias.
	if claimed, _, err := store.ClaimOutgoingSendKey("tmp_key_sending", "conv-keys"); err != nil || !claimed {
		t.Fatalf("claim sending: %v %v", claimed, err)
	}
	if _, err := store.ReserveGoogleTmpAliasForSendKey("wire-sending-5", "tmp_key_sending", "tmp_key_sending", "conv-keys"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-sending-5", ConversationID: "conv-keys", Body: "", MediaID: "m-sending", MimeType: "image/png",
		IsFromMe: true, TimestampMS: 3500, Status: "OUTGOING_SENDING", SourcePlatform: "sms",
	}, "wire-sending-5", true); err != nil {
		t.Fatal(err)
	}
	if err := store.CompleteOutgoingSendKeyForWire("tmp_key_sending", "wire-sending-5", "canon-sending-5", OutgoingSendStatusSent); err != nil {
		t.Fatal(err)
	}

	// 5. Failed HTTP claims in outgoing_send_keys (timed-out Google send with
	// exact alias or errored WhatsApp send that kept its dispatched message ID)
	// DO attach IdempotencyKey once transport delivery evidence confirms delivery.
	if claimed, _, err := store.ClaimOutgoingSendKey("tmp_key_wa_fail_delivered", "conv-keys"); err != nil || !claimed {
		t.Fatalf("claim wa fail delivered: %v %v", claimed, err)
	}
	if err := store.BindOutgoingSendKeyWireID("tmp_key_wa_fail_delivered", "whatsapp:wa-dispatched-6"); err != nil {
		t.Fatal(err)
	}
	if err := store.CompleteOutgoingSendKeyForWire("tmp_key_wa_fail_delivered", "whatsapp:wa-dispatched-6", "whatsapp:wa-dispatched-6", OutgoingSendStatusFailed); err != nil {
		t.Fatal(err)
	}
	if err := store.StoreWhatsAppEchoAndDeliveryEvidence(&Message{
		MessageID: "whatsapp:wa-dispatched-6", ConversationID: "conv-keys", Body: "delivered after error",
		IsFromMe: true, TimestampMS: 3600, Status: "delivered", SourcePlatform: "whatsapp",
	}); err != nil {
		t.Fatal(err)
	}

	if claimed, _, err := store.ClaimOutgoingSendKey("tmp_key_g_fail_exact", "conv-keys"); err != nil || !claimed {
		t.Fatalf("claim google fail exact: %v %v", claimed, err)
	}
	if _, err := store.ReserveGoogleTmpAliasForSendKey("wire-g-fail-exact", "tmp_key_g_fail_exact", "tmp_key_g_fail_exact", "conv-keys"); err != nil {
		t.Fatalf("reserve google fail exact: %v", err)
	}
	if _, err := store.RecordOutgoingMessageForWireTmpID(&Message{
		MessageID: "tmp_key_g_fail_exact", ConversationID: "conv-keys", Body: "timed out then delivered",
		IsFromMe: true, TimestampMS: 3700, Status: "OUTGOING_SENDING", SourcePlatform: "sms",
	}, "wire-g-fail-exact", ""); err != nil {
		t.Fatal(err)
	}
	if err := store.CompleteOutgoingSendKeyForWire("tmp_key_g_fail_exact", "wire-g-fail-exact", "tmp_key_g_fail_exact", OutgoingSendStatusFailed); err != nil {
		t.Fatal(err)
	}
	if _, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-g-fail-exact-7", ConversationID: "conv-keys", Body: "timed out then delivered",
		IsFromMe: true, TimestampMS: 3705, Status: "OUTGOING_DELIVERED", SourcePlatform: "sms",
	}, "wire-g-fail-exact", true); err != nil {
		t.Fatal(err)
	}

	msgs, err := store.GetConversationMessagesWithIdempotencyKeys(context.Background(), "conv-keys", 0, "", 0, "", 20, true)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, m := range msgs {
		got[m.MessageID] = m.IdempotencyKey
	}
	if got["canon-exact-1"] != "tmp_key_exact" {
		t.Fatalf("canon-exact-1 IdempotencyKey = %q, want tmp_key_exact", got["canon-exact-1"])
	}
	if key, ok := got["canon-prov-2"]; !ok || key != "" {
		t.Fatalf("canon-prov-2 IdempotencyKey = (%q, present=%v), want empty/present for provisional alias", key, ok)
	}
	if key, ok := got["canon-draft-3"]; !ok || key != "" {
		t.Fatalf("canon-draft-3 IdempotencyKey = (%q, present=%v), want empty/present for internal draft claim", key, ok)
	}
	if key, ok := got["canon-sending-5"]; !ok || key != "" {
		t.Fatalf("canon-sending-5 IdempotencyKey = (%q, present=%v), want empty/present for OUTGOING_SENDING status", key, ok)
	}
	if got["whatsapp:wa-dispatched-6"] != "tmp_key_wa_fail_delivered" {
		t.Fatalf("whatsapp:wa-dispatched-6 IdempotencyKey = %q, want tmp_key_wa_fail_delivered", got["whatsapp:wa-dispatched-6"])
	}
	if got["canon-g-fail-exact-7"] != "tmp_key_g_fail_exact" {
		t.Fatalf("canon-g-fail-exact-7 IdempotencyKey = %q, want tmp_key_g_fail_exact", got["canon-g-fail-exact-7"])
	}

	// 6. A send that Google later reports as OUTGOING_FAILED* must never carry a
	// confirming IdempotencyKey (even with an exact alias and sent claim).
	if claimed, _, err := store.ClaimOutgoingSendKey("tmp_key_google_fail", "conv-keys"); err != nil || !claimed {
		t.Fatalf("claim google fail: %v %v", claimed, err)
	}
	if _, err := store.ReserveGoogleTmpAliasForSendKey("wire-google-fail-4", "tmp_key_google_fail", "tmp_key_google_fail", "conv-keys"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-google-fail-4", ConversationID: "conv-keys", Body: "", MediaID: "m-fail", MimeType: "image/png",
		IsFromMe: true, TimestampMS: 4000, Status: "OUTGOING_SENDING", SourcePlatform: "sms",
	}, "wire-google-fail-4", true); err != nil {
		t.Fatal(err)
	}
	if err := store.CompleteOutgoingSendKeyForWire("tmp_key_google_fail", "wire-google-fail-4", "canon-google-fail-4", OutgoingSendStatusSent); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertMessage(&Message{
		MessageID: "canon-google-fail-4", ConversationID: "conv-keys", Body: "", MediaID: "m-fail", MimeType: "image/png",
		IsFromMe: true, TimestampMS: 4000, Status: "OUTGOING_FAILED:FAILURE_2", SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}
	msgs, err = store.GetConversationMessagesWithIdempotencyKeys(context.Background(), "conv-keys", 0, "", 0, "", 20, true)
	if err != nil {
		t.Fatal(err)
	}
	foundGoogleFail := false
	for _, m := range msgs {
		if m.MessageID == "canon-google-fail-4" {
			foundGoogleFail = true
			if m.IdempotencyKey != "" {
				t.Fatalf("canon-google-fail-4 IdempotencyKey = %q, want empty for OUTGOING_FAILED* status", m.IdempotencyKey)
			}
		}
	}
	if !foundGoogleFail {
		t.Fatal("canon-google-fail-4 missing from GetConversationMessagesWithIdempotencyKeys")
	}
}

func TestAttachMessageIdempotencyKeysRequiresGoogleDeliveryEvidence(t *testing.T) {
	store, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	if err := store.UpsertConversation(&Conversation{ConversationID: "conv-ev", Name: "Sarah", SourcePlatform: "sms"}); err != nil {
		t.Fatal(err)
	}
	if claimed, _, err := store.ClaimOutgoingSendKey("tmp_ev_sent", "conv-ev"); err != nil || !claimed {
		t.Fatalf("claim: %v %v", claimed, err)
	}
	if _, err := store.ReserveGoogleTmpAliasForSendKey("wire-ev-sent", "tmp_ev_sent", "tmp_ev_sent", "conv-ev"); err != nil {
		t.Fatalf("reserve: %v", err)
	}
	if err := store.CompleteOutgoingSendKeyForWire("tmp_ev_sent", "wire-ev-sent", "tmp_ev_sent", OutgoingSendStatusSent); err != nil {
		t.Fatalf("complete: %v", err)
	}
	if _, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-ev-sent", ConversationID: "conv-ev", Body: "unconfirmed", IsFromMe: true, TimestampMS: 1000, Status: "OUTGOING_SENT", SourcePlatform: "sms",
	}, "wire-ev-sent", true); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	// The send needs a delivery report, and the message must be stored as
	// delivered. Neither is enough alone.
	keyFor := func(status string) string {
		t.Helper()
		msgs := []*Message{
			{MessageID: "canon-ev-sent", ConversationID: "conv-ev", Body: "unconfirmed", IsFromMe: true, TimestampMS: 1000, Status: status, SourcePlatform: "sms"},
		}
		if err := store.AttachMessageIdempotencyKeys(msgs); err != nil {
			t.Fatal(err)
		}
		return msgs[0].IdempotencyKey
	}
	for _, status := range []string{"OUTGOING_SENT", "OUTGOING_DELIVERED"} {
		if got := keyFor(status); got != "" {
			t.Fatalf("%s message of a send without a delivery report has IdempotencyKey %q, want none", status, got)
		}
	}

	if _, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-ev-sent", ConversationID: "conv-ev", Body: "unconfirmed", IsFromMe: true, TimestampMS: 1000, Status: "OUTGOING_DELIVERED", SourcePlatform: "sms",
	}, "wire-ev-sent", true); err != nil {
		t.Fatalf("reconcile delivered: %v", err)
	}
	if got := keyFor("OUTGOING_SENT"); got != "" {
		t.Fatalf("OUTGOING_SENT message of a delivered send has IdempotencyKey %q, want none", got)
	}
	if got := keyFor("OUTGOING_DELIVERED"); got != "tmp_ev_sent" {
		t.Fatalf("OUTGOING_DELIVERED message of a delivered send has IdempotencyKey %q, want tmp_ev_sent", got)
	}
}
