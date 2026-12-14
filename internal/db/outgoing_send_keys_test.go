package db

import (
	"path/filepath"
	"sync"
	"sync/atomic"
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

func TestOutgoingSendKeyStartupRecoveryAndAlreadySentSafety(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "send_claims.db")
	store1, err := New(dbPath)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Crashed in-flight claim with no sent message or echo -> recovered and re-claimable.
	if claimed, _, err := store1.ClaimOutgoingSendKey("tmp_crash_unsent", "conv1"); err != nil || !claimed {
		t.Fatalf("claim unsent: claimed=%v err=%v", claimed, err)
	}
	if err := store1.BindOutgoingSendMessageID("tmp_crash_unsent", "", "tmp_crash_unsent"); err != nil {
		t.Fatal(err)
	}

	// 2. Crashed in-flight claim where Google's exact echo arrived before crash
	// (even with a non-tmp UUID key) -> must promote to sent, never re-send.
	if claimed, _, err := store1.ClaimOutgoingSendKey("uuid-crash-echoed", "conv1"); err != nil || !claimed {
		t.Fatalf("claim echoed: claimed=%v err=%v", claimed, err)
	}
	const wireEchoed = "aaaaaaaa-1111-4111-8111-111111111111"
	localEchoed, err := store1.ReserveGoogleTmpAlias(wireEchoed, "uuid-crash-echoed", "conv1")
	if err != nil {
		t.Fatal(err)
	}
	if err := store1.BindOutgoingSendMessageID("uuid-crash-echoed", "", localEchoed); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store1.ResolveAndDeleteTmpPlaceholder(wireEchoed, "canon-echoed-1"); err != nil {
		t.Fatal(err)
	}

	// 3. Crashed in-flight claim where the outgoing message was already persisted
	// in messages (non-failed) before CompleteOutgoingSendKey ran -> must promote to sent.
	if claimed, _, err := store1.ClaimOutgoingSendKey("tmp_crash_persisted", "conv1"); err != nil || !claimed {
		t.Fatalf("claim persisted: claimed=%v err=%v", claimed, err)
	}
	if err := store1.BindOutgoingSendMessageID("tmp_crash_persisted", "", "tmp_crash_persisted"); err != nil {
		t.Fatal(err)
	}
	if err := store1.UpsertMessage(&Message{
		MessageID:      "tmp_crash_persisted",
		ConversationID: "conv1",
		Body:           "persisted before crash",
		IsFromMe:       true,
		TimestampMS:    1000,
		Status:         "OUTGOING_SENDING",
		SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}

	// 4. Crashed in-flight claim with an OUTGOING_FAILED row in messages must NOT
	// be promoted to sent -> retry must be allowed to re-claim.
	if claimed, _, err := store1.ClaimOutgoingSendKey("tmp_crash_failed_row", "conv1"); err != nil || !claimed {
		t.Fatalf("claim failed row: claimed=%v err=%v", claimed, err)
	}
	if err := store1.BindOutgoingSendMessageID("tmp_crash_failed_row", "", "tmp_crash_failed_row"); err != nil {
		t.Fatal(err)
	}
	if err := store1.UpsertMessage(&Message{
		MessageID:      "tmp_crash_failed_row",
		ConversationID: "conv1",
		Body:           "rejected",
		IsFromMe:       true,
		TimestampMS:    1001,
		Status:         "OUTGOING_FAILED:FAILURE_2",
		SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}

	// 4b. Crashed in-flight claim whose exact Google echo in messages has
	// OUTGOING_FAILED_GENERIC status must NOT be promoted to sent either.
	if claimed, _, err := store1.ClaimOutgoingSendKey("uuid-crash-failed-echo", "conv1"); err != nil || !claimed {
		t.Fatalf("claim failed echo: claimed=%v err=%v", claimed, err)
	}
	const wireFailedEcho = "eeeeeeee-5555-4555-8555-555555555555"
	localFailedEcho, err := store1.ReserveGoogleTmpAlias(wireFailedEcho, "uuid-crash-failed-echo", "conv1")
	if err != nil {
		t.Fatal(err)
	}
	if err := store1.BindOutgoingSendMessageID("uuid-crash-failed-echo", "", localFailedEcho); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store1.ResolveAndDeleteTmpPlaceholder(wireFailedEcho, "canon-failed-echo-1"); err != nil {
		t.Fatal(err)
	}
	if err := store1.UpsertMessage(&Message{
		MessageID:      "canon-failed-echo-1",
		ConversationID: "conv1",
		Body:           "failed echo",
		IsFromMe:       true,
		TimestampMS:    1002,
		Status:         "OUTGOING_FAILED_GENERIC",
		SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}

	// 5. Legacy pre-migration stranded row (owner_id='', lease_expires_at=0).
	if _, err := store1.db.Exec(`
		INSERT INTO outgoing_send_keys (idempotency_key, conversation_id, message_id, status, owner_id, lease_expires_at, created_at, updated_at)
		VALUES ('legacy-stranded', 'conv1', '', 'sending', '', 0, 500, 500)
	`); err != nil {
		t.Fatal(err)
	}

	// Simulate daemon restart by opening a fresh Store on the same DB.
	// Note: store1 stays open briefly to test stale-owner protection below.
	store2, err := New(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer store2.Close()

	// Unexpired claim owned by another instance must NOT be clobbered by
	// RecoverStaleOutgoingSendKeys (only legacy empty-owner or expired leases).
	if recoveredStale, err := store2.RecoverStaleOutgoingSendKeys(); err != nil || recoveredStale != 0 {
		t.Fatalf("RecoverStaleOutgoingSendKeys = (%d, %v), want 0 (unexpired claims preserved)", recoveredStale, err)
	}

	// Startup recovery with exclusive daemon lock recovers all prior-instance claims.
	recovered, err := store2.RecoverPriorInstanceOutgoingSendKeys()
	if err != nil {
		t.Fatalf("RecoverPriorInstanceOutgoingSendKeys: %v", err)
	}
	if recovered < 5 {
		t.Fatalf("recovered = %d, want >= 5", recovered)
	}

	// Echoed claim promoted to sent immediately.
	claimed, item, err := store2.ClaimOutgoingSendKey("uuid-crash-echoed", "conv1")
	if err != nil {
		t.Fatal(err)
	}
	if claimed || item == nil || item.Status != OutgoingSendStatusSent || item.MessageID != "canon-echoed-1" {
		t.Fatalf("echoed claim retry = (claimed=%v, item=%+v), want sent canon-echoed-1", claimed, item)
	}

	// Unsent, OUTGOING_FAILED row, OUTGOING_FAILED_GENERIC echo, and legacy stranded claims are cleanly re-acquired.
	for _, key := range []string{"tmp_crash_unsent", "tmp_crash_failed_row", "uuid-crash-failed-echo", "legacy-stranded"} {
		claimed, item, err := store2.ClaimOutgoingSendKey(key, "conv1")
		if err != nil || !claimed || item == nil || item.OwnerID != store2.InstanceID() || item.ClaimToken == "" {
			t.Fatalf("reclaim %q = (claimed=%v, item=%+v, err=%v), want reclaimed by store2", key, claimed, item, err)
		}
	}

	// Persisted claim promoted to sent immediately.
	claimed, item, err = store2.ClaimOutgoingSendKey("tmp_crash_persisted", "conv1")
	if err != nil {
		t.Fatal(err)
	}
	if claimed || item == nil || item.Status != OutgoingSendStatusSent || item.MessageID != "tmp_crash_persisted" {
		t.Fatalf("persisted claim retry = (claimed=%v, item=%+v), want sent tmp_crash_persisted", claimed, item)
	}
	_ = store1

	// Stale previous instance cannot release or complete store2's reclaimed claim
	// (fenced by claimToken even if store2 completes it afterward).
	if err := store1.ReleaseOutgoingSendKeyForClaim("tmp_crash_unsent", "stale-token"); err != nil {
		t.Fatal(err)
	}
	if err := store1.CompleteOutgoingSendKeyForClaim("tmp_crash_unsent", "stale-token", "wrong", OutgoingSendStatusFailed); err != nil {
		t.Fatal(err)
	}
	stillOwned, err := store2.GetOutgoingSendKey("tmp_crash_unsent")
	if err != nil || stillOwned == nil || stillOwned.Status != OutgoingSendStatusSending || stillOwned.OwnerID != store2.InstanceID() {
		t.Fatalf("stale store1 clobbered reclaimed claim: %+v err=%v", stillOwned, err)
	}
	store1.Close()
}

func TestOutgoingSendKeyDelayedEchoAfterStartupRecoveryStillDeduplicates(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "delayed_echo.db")
	store1, err := New(dbPath)
	if err != nil {
		t.Fatal(err)
	}

	if claimed, _, err := store1.ClaimOutgoingSendKey("uuid-delayed-echo", "conv1"); err != nil || !claimed {
		t.Fatalf("claim: claimed=%v err=%v", claimed, err)
	}
	const wireID = "bbbbbbbb-2222-4222-8222-222222222222"
	localID, err := store1.ReserveGoogleTmpAlias(wireID, "uuid-delayed-echo", "conv1")
	if err != nil {
		t.Fatal(err)
	}
	if err := store1.BindOutgoingSendMessageID("uuid-delayed-echo", "", localID); err != nil {
		t.Fatal(err)
	}
	store1.Close()

	// Daemon restarts BEFORE Google's echo arrives.
	store2, err := New(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer store2.Close()
	if _, err := store2.RecoverPriorInstanceOutgoingSendKeys(); err != nil {
		t.Fatal(err)
	}

	// Google's echo arrives after restart, before the client retries.
	if _, _, err := store2.ResolveAndDeleteTmpPlaceholder(wireID, "canon-delayed-1"); err != nil {
		t.Fatal(err)
	}

	// Retry must recognize the arrived echo and return sent without re-dispatching.
	claimed, item, err := store2.ClaimOutgoingSendKey("uuid-delayed-echo", "conv1")
	if err != nil {
		t.Fatal(err)
	}
	if claimed || item == nil || item.Status != OutgoingSendStatusSent || item.MessageID != "canon-delayed-1" {
		t.Fatalf("post-echo retry = (claimed=%v, item=%+v), want sent canon-delayed-1", claimed, item)
	}
}

func TestOutgoingSendKeyLeaseExpiryHeartbeatAndConcurrency(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "lease.db")
	now := time.Unix(1_700_000_000, 0)
	var nowMu sync.Mutex
	clock := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		nowMu.Lock()
		now = now.Add(d)
		nowMu.Unlock()
	}

	store1, err := New(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer store1.Close()
	store1.SetOutgoingSendLeaseTTL(30 * time.Second)
	store1.SetOutgoingSendClock(clock)

	store2, err := New(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer store2.Close()
	store2.SetOutgoingSendLeaseTTL(30 * time.Second)
	store2.SetOutgoingSendClock(clock)

	claimed1, item1, err := store1.ClaimOutgoingSendKey("lease-key", "conv1")
	if err != nil || !claimed1 || item1 == nil {
		t.Fatalf("initial claim: claimed=%v err=%v", claimed1, err)
	}

	// Before lease expires, store2 cannot steal the claim.
	advance(20 * time.Second)
	if claimed, existing, err := store2.ClaimOutgoingSendKey("lease-key", "conv1"); err != nil || claimed || existing == nil || existing.Status != OutgoingSendStatusSending {
		t.Fatalf("unexpired claim stolen: claimed=%v existing=%+v err=%v", claimed, existing, err)
	}

	// Renewing lease extends protection well past the original 30s deadline.
	if renewed, err := store1.RenewOutgoingSendKeyLease("lease-key", item1.ClaimToken); err != nil || !renewed {
		t.Fatalf("RenewOutgoingSendKeyLease = (%v, %v), want true", renewed, err)
	}
	advance(20 * time.Second) // t = 40s (> initial 30s, < renewed 50s)
	if claimed, _, err := store2.ClaimOutgoingSendKey("lease-key", "conv1"); err != nil || claimed {
		t.Fatalf("renewed claim stolen at t=40s: claimed=%v err=%v", claimed, err)
	}

	// Once lease expires without renewal, concurrent callers race safely and at
	// most one caller wins the takeover.
	advance(35 * time.Second) // t = 75s (> renewed 50s)
	const workers = 6
	var winners atomic.Int32
	var wg sync.WaitGroup
	var winnerStore *Store
	var winnerItem *OutgoingSendKey
	var winMu sync.Mutex
	start := make(chan struct{})
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			target := store2
			if idx%2 == 0 {
				target = store1
			}
			if c, item, err := target.ClaimOutgoingSendKey("lease-key", "conv1"); err == nil && c {
				winners.Add(1)
				winMu.Lock()
				winnerStore = target
				winnerItem = item
				winMu.Unlock()
			}
		}(i)
	}
	close(start)
	wg.Wait()
	if got := winners.Load(); got != 1 {
		t.Fatalf("concurrent expired claim winners = %d, want 1", got)
	}

	// Fencing check: stale holder (item1.ClaimToken) cannot complete, release,
	// or reserve/bind even after winner completes the claim to 'sent'.
	if err := winnerStore.CompleteOutgoingSendKeyForClaim("lease-key", winnerItem.ClaimToken, "canon-winner", OutgoingSendStatusSent); err != nil {
		t.Fatal(err)
	}
	if err := store1.ReleaseOutgoingSendKeyForClaim("lease-key", item1.ClaimToken); err != nil {
		t.Fatal(err)
	}
	if err := store1.CompleteOutgoingSendKeyForClaim("lease-key", item1.ClaimToken, "wrong", OutgoingSendStatusFailed); err != nil {
		t.Fatal(err)
	}
	if _, err := store1.ReserveGoogleTmpAliasForClaim("ffffffff-6666-4666-8666-666666666666", "lease-key", "conv1", "lease-key", item1.ClaimToken); err == nil {
		t.Fatal("stale claim token unexpectedly bound alias")
	}
	after, err := store2.GetOutgoingSendKey("lease-key")
	if err != nil || after == nil || after.Status != OutgoingSendStatusSent || after.MessageID != "canon-winner" {
		t.Fatalf("stale claim token clobbered completed claim: %+v err=%v", after, err)
	}
}

func TestRecordOutgoingMessageForWireTmpIDAndKeyAtomic(t *testing.T) {
	store, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	if err := store.UpsertConversation(&Conversation{
		ConversationID: "conv-atomic", Name: "Atomic", SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}
	claimed, claimItem, err := store.ClaimOutgoingSendKey("atomic-key", "conv-atomic")
	if err != nil || !claimed {
		t.Fatalf("claim: claimed=%v err=%v", claimed, err)
	}

	resolvedID, err := store.RecordOutgoingMessageForWireTmpIDAndKey(&Message{
		MessageID:      "whatsapp:atomic-1",
		ConversationID: "conv-atomic",
		Body:           "hello atomic",
		IsFromMe:       true,
		TimestampMS:    12345,
		Status:         "OUTGOING_SENDING",
		SourcePlatform: "whatsapp",
	}, "", "", "atomic-key", claimItem.ClaimToken)
	if err != nil || resolvedID != "whatsapp:atomic-1" {
		t.Fatalf("RecordOutgoingMessageForWireTmpIDAndKey = (%q, %v)", resolvedID, err)
	}

	keyRow, err := store.GetOutgoingSendKey("atomic-key")
	if err != nil || keyRow == nil || keyRow.Status != OutgoingSendStatusSent || keyRow.MessageID != "whatsapp:atomic-1" || keyRow.OwnerID != "" {
		t.Fatalf("keyRow after atomic record = %+v err=%v", keyRow, err)
	}
}

func TestOutgoingSendKeyBoundaryTrimmingSubMsTTLAndCollisionSafety(t *testing.T) {
	var nilStore *Store
	if _, _, err := nilStore.ClaimOutgoingSendKey("k", "c"); err == nil {
		t.Fatal("nil Store.ClaimOutgoingSendKey succeeded, want error")
	}
	if _, err := nilStore.RecoverStaleOutgoingSendKeys(); err != nil {
		t.Fatalf("nil Store.RecoverStaleOutgoingSendKeys err = %v", err)
	}

	store, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	// Empty or whitespace-only keys must be rejected.
	for _, bad := range []string{"", "   ", "\t\n"} {
		if claimed, _, err := store.ClaimOutgoingSendKey(bad, "conv1"); err == nil || claimed {
			t.Fatalf("ClaimOutgoingSendKey(%q) = (%v, %v), want error", bad, claimed, err)
		}
	}

	// Sub-millisecond TTL must clamp to >=1ms so new leases don't expire immediately.
	fixedNow := time.Unix(1_700_000_000, 0)
	store.SetOutgoingSendClock(func() time.Time { return fixedNow })
	store.SetOutgoingSendLeaseTTL(500 * time.Microsecond)

	claimed, item, err := store.ClaimOutgoingSendKey("  trimmed-key  ", "conv1")
	if err != nil || !claimed || item == nil {
		t.Fatalf("trimmed ClaimOutgoingSendKey = (%v, %+v, %v)", claimed, item, err)
	}
	if item.Key != "trimmed-key" || item.LeaseExpiresAtMS <= fixedNow.UnixMilli() {
		t.Fatalf("trimmed/clamped item = %+v, want key=trimmed-key lease>%d", item, fixedNow.UnixMilli())
	}
	if renewed, err := store.RenewOutgoingSendKeyLease(" trimmed-key ", item.ClaimToken); err != nil || !renewed {
		t.Fatalf("RenewOutgoingSendKeyLease with padded key = (%v, %v), want true", renewed, err)
	}
	if err := store.ReleaseOutgoingSendKeyForClaim(" trimmed-key ", item.ClaimToken); err != nil {
		t.Fatal(err)
	}

	// Pre-existing messages row colliding with an unbound tmp_ key must NOT
	// falsely promote a never-dispatched claim to 'sent'.
	if err := store.UpsertConversation(&Conversation{
		ConversationID: "conv-coll", Name: "Collision", SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertMessage(&Message{
		MessageID:      "tmp_coll_1",
		ConversationID: "conv-coll",
		Body:           "older message",
		IsFromMe:       true,
		TimestampMS:    1000,
		Status:         "OUTGOING_SENDING",
		SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}
	if claimed, _, err := store.ClaimOutgoingSendKey("tmp_coll_1", "conv-coll"); err != nil || !claimed {
		t.Fatalf("claim tmp_coll_1 = (%v, %v)", claimed, err)
	}
	// Expire lease without binding a placeholder ID (simulating crash before dispatch).
	fixedNow = fixedNow.Add(5 * time.Second)
	reclaimed, item2, err := store.ClaimOutgoingSendKey("tmp_coll_1", "conv-coll")
	if err != nil || !reclaimed || item2 == nil || item2.Status != OutgoingSendStatusSending {
		t.Fatalf("reclaim unbound tmp_coll_1 = (reclaimed=%v, item=%+v, err=%v), want reclaimed sending", reclaimed, item2, err)
	}
}

func TestRecoverStaleOutgoingSendKeysRecoversExpiredLeases(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "expired_recovery.db")
	now := time.Unix(1_700_000_000, 0)
	clock := func() time.Time { return now }

	store1, err := New(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer store1.Close()
	store1.SetOutgoingSendClock(clock)
	store1.SetOutgoingSendLeaseTTL(30 * time.Second)

	store2, err := New(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer store2.Close()
	store2.SetOutgoingSendClock(clock)
	store2.SetOutgoingSendLeaseTTL(30 * time.Second)

	if err := store1.UpsertConversation(&Conversation{
		ConversationID: "conv-exp", Name: "Expired", SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}

	// Claim A: unsent expired lease.
	if c, _, err := store1.ClaimOutgoingSendKey("exp-unsent", "conv-exp"); err != nil || !c {
		t.Fatalf("claim exp-unsent: %v", err)
	}
	// Claim B: bound and echoed expired lease.
	c, itemB, err := store1.ClaimOutgoingSendKey("exp-echoed", "conv-exp")
	if err != nil || !c {
		t.Fatalf("claim exp-echoed: %v", err)
	}
	const wireB = "99999999-1111-4111-8111-111111111111"
	localB, err := store1.ReserveGoogleTmpAliasForClaim(wireB, "exp-echoed", "conv-exp", "exp-echoed", itemB.ClaimToken)
	if err != nil {
		t.Fatal(err)
	}
	if localB == "" {
		t.Fatal("empty localB")
	}
	if _, _, err := store1.ResolveAndDeleteTmpPlaceholder(wireB, "canon-exp-b"); err != nil {
		t.Fatal(err)
	}

	// Before expiry, RecoverStaleOutgoingSendKeys leaves both untouched.
	if rec, err := store2.RecoverStaleOutgoingSendKeys(); err != nil || rec != 0 {
		t.Fatalf("RecoverStaleOutgoingSendKeys before expiry = (%d, %v), want 0", rec, err)
	}

	// Advance past 30s TTL: RecoverStaleOutgoingSendKeys recovers both.
	now = now.Add(35 * time.Second)
	rec, err := store2.RecoverStaleOutgoingSendKeys()
	if err != nil || rec != 2 {
		t.Fatalf("RecoverStaleOutgoingSendKeys after expiry = (%d, %v), want 2", rec, err)
	}

	rowA, err := store2.GetOutgoingSendKey("exp-unsent")
	if err != nil || rowA == nil || rowA.Status != OutgoingSendStatusSending || rowA.OwnerID != "" || rowA.ClaimToken != "" {
		t.Fatalf("exp-unsent after recovery = %+v err=%v", rowA, err)
	}
	rowB, err := store2.GetOutgoingSendKey("exp-echoed")
	if err != nil || rowB == nil || rowB.Status != OutgoingSendStatusSent || rowB.MessageID != "canon-exp-b" {
		t.Fatalf("exp-echoed after recovery = %+v err=%v", rowB, err)
	}
}
