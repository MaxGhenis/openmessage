package sqlite

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/maxghenis/openmessage/internal/bridge"
)

func TestReconcileActiveSignalSelfMigratesReactionsAndAliases(t *testing.T) {
	clock := newMessageTestClock(reactionTestTimeMS)
	store, repository := openReactionTestRepository(t, clock.Now)
	seedReactionGraph(t, store, "signal-msg-1")

	const acctA = "+15551110000"
	const aciA = "11111111-2222-3333-4444-555555555555"
	const acctB = "+15552220000"

	for _, ident := range []Identity{
		{
			IdentityID:     "ident-a-phone",
			AccountID:      "account-a",
			Kind:           IdentityKind("e164"),
			CanonicalValue: acctA,
			RawValue:       acctA,
			DisplayName:    "Account A",
			IsSelf:         false,
			MetadataJSON:   `{"signal_aliases":["` + aciA + `"]}`,
			CreatedAtMS:    reactionTestTimeMS,
			UpdatedAtMS:    reactionTestTimeMS,
		},
		{
			IdentityID:     "ident-a-aci",
			AccountID:      "account-a",
			Kind:           IdentityKind("signal_aci"),
			CanonicalValue: aciA,
			RawValue:       aciA,
			DisplayName:    "Account A ACI",
			IsSelf:         false,
			MetadataJSON:   `{"signal_aliases":["` + acctA + `"]}`,
			CreatedAtMS:    reactionTestTimeMS,
			UpdatedAtMS:    reactionTestTimeMS,
		},
		{
			IdentityID:     "ident-b-phone",
			AccountID:      "account-a",
			Kind:           IdentityKind("e164"),
			CanonicalValue: acctB,
			RawValue:       acctB,
			DisplayName:    "Account B",
			IsSelf:         true,
			MetadataJSON:   `{}`,
			CreatedAtMS:    reactionTestTimeMS,
			UpdatedAtMS:    reactionTestTimeMS,
		},
	} {
		if err := store.UpsertIdentity(ident); err != nil {
			t.Fatalf("UpsertIdentity(%s): %v", ident.IdentityID, err)
		}
	}

	// Seed displaced A's migrated reaction under ident-a-phone (reactor_is_self=0)
	// and active B's reaction under SelfReactorKey ('self', reactor_is_self=1).
	identAID := "ident-a-phone"
	if _, err := repository.ApplyReaction(context.Background(), ReactionApply{
		AccountID:         "account-a",
		ConversationID:    "conversation-a",
		MessageID:         "signal-msg-1",
		ReactorKey:        identAID,
		ReactorIdentityID: &identAID,
		ReactorIsSelf:     false,
		ReactorLabel:      "Account A",
		Emoji:             "👍",
		Action:            bridge.ReactionAdd,
		OccurredAtMS:      reactionTestTimeMS + 100,
		SourceSeqMS:       reactionTestTimeMS + 100,
	}); err != nil {
		t.Fatalf("ApplyReaction(displaced A): %v", err)
	}
	if _, err := repository.ApplyReaction(context.Background(), ReactionApply{
		AccountID:      "account-a",
		ConversationID: "conversation-a",
		MessageID:      "signal-msg-1",
		ReactorKey:     SelfReactorKey,
		ReactorIsSelf:  true,
		ReactorLabel:   SelfReactorLabel,
		Emoji:          "🔥",
		Action:         bridge.ReactionAdd,
		OccurredAtMS:   reactionTestTimeMS + 200,
		SourceSeqMS:    reactionTestTimeMS + 200,
	}); err != nil {
		t.Fatalf("ApplyReaction(active B): %v", err)
	}

	// Reconnect A: must demote B (moving B's 🔥 to ident-b-phone) and promote A
	// + its verified ACI alias (moving A's 👍 to 'self').
	if err := store.ReconcileActiveSignalSelf("account-a", acctA); err != nil {
		t.Fatalf("ReconcileActiveSignalSelf(A): %v", err)
	}
	for _, check := range []struct {
		id       string
		wantSelf bool
	}{
		{"ident-a-phone", true},
		{"ident-a-aci", true},
		{"ident-b-phone", false},
	} {
		got, err := store.GetIdentity(check.id)
		if err != nil {
			t.Fatalf("GetIdentity(%s): %v", check.id, err)
		}
		if got.IsSelf != check.wantSelf {
			t.Fatalf("identity %s IsSelf = %v, want %v", check.id, got.IsSelf, check.wantSelf)
		}
	}

	// A now removes its reaction via SelfReactorKey ('self'). It must remove A's
	// 👍 cleanly while leaving B's 🔥 intact under ident-b-phone!
	if _, err := repository.ApplyReaction(context.Background(), ReactionApply{
		AccountID:      "account-a",
		ConversationID: "conversation-a",
		MessageID:      "signal-msg-1",
		ReactorKey:     SelfReactorKey,
		ReactorIsSelf:  true,
		ReactorLabel:   SelfReactorLabel,
		Emoji:          "👍",
		Action:         bridge.ReactionRemove,
		OccurredAtMS:   reactionTestTimeMS + 300,
		SourceSeqMS:    reactionTestTimeMS + 300,
	}); err != nil {
		t.Fatalf("ApplyReaction(A remove): %v", err)
	}

	byMsg, err := repository.ReactionsForMessages(context.Background(), []string{"signal-msg-1"})
	if err != nil {
		t.Fatalf("ReactionsForMessages(): %v", err)
	}
	active := byMsg["signal-msg-1"]
	if len(active) != 1 || active[0].Emoji != "🔥" || active[0].ReactorIsSelf || active[0].ReactorCanonical != acctB {
		t.Fatalf("active reactions after A reconnect + remove = %+v, want only B's 🔥 (non-self)", active)
	}

	// Brand-new account C connects WITHOUT any pre-existing identity row,
	// reacts via SelfReactorKey with NULL reactor_identity_id, and then A
	// reconnects: C's materialized identity must preserve C's reaction when A
	// returns and A's reaction must NOT be lost!
	seedReactionGraph(t, store, "signal-msg-2")
	const acctC = "+15553330000"
	if _, err := repository.ApplyReaction(context.Background(), ReactionApply{
		AccountID:         "account-a",
		ConversationID:    "conversation-a",
		MessageID:         "signal-msg-2",
		ReactorKey:        SelfReactorKey,
		ReactorIdentityID: &identAID,
		ReactorIsSelf:     true,
		ReactorLabel:      SelfReactorLabel,
		Emoji:             "🎉",
		Action:            bridge.ReactionAdd,
		OccurredAtMS:      reactionTestTimeMS + 400,
		SourceSeqMS:       reactionTestTimeMS + 400,
	}); err != nil {
		t.Fatalf("ApplyReaction(A on msg-2): %v", err)
	}
	if err := store.ReconcileActiveSignalSelf("account-a", acctC); err != nil {
		t.Fatalf("ReconcileActiveSignalSelf(new C): %v", err)
	}
	if _, err := repository.ApplyReaction(context.Background(), ReactionApply{
		AccountID:      "account-a",
		ConversationID: "conversation-a",
		MessageID:      "signal-msg-2",
		ReactorKey:     SelfReactorKey,
		ReactorIsSelf:  true,
		ReactorLabel:   SelfReactorLabel,
		Emoji:          "🚀",
		Action:         bridge.ReactionAdd,
		OccurredAtMS:   reactionTestTimeMS + 500,
		SourceSeqMS:    reactionTestTimeMS + 500,
	}); err != nil {
		t.Fatalf("ApplyReaction(new C on msg-2): %v", err)
	}
	if err := store.ReconcileActiveSignalSelf("account-a", acctA); err != nil {
		t.Fatalf("ReconcileActiveSignalSelf(back to A): %v", err)
	}
	byMsg2, err := repository.ReactionsForMessages(context.Background(), []string{"signal-msg-2"})
	if err != nil {
		t.Fatalf("ReactionsForMessages(msg-2): %v", err)
	}
	if len(byMsg2["signal-msg-2"]) != 2 {
		t.Fatalf("reactions on msg-2 after A -> new C -> A = %+v, want both A (🎉) and C (🚀)", byMsg2["signal-msg-2"])
	}
}

func TestConfirmReactionPreservesNewAccountSelfAfterSignalSwitch(t *testing.T) {
	f := newConfirmReactionFixture(t)
	const acctA = "+15551110000"
	const acctB = "+15552220000"
	for _, ident := range []Identity{
		{
			IdentityID:     "ident-a-outbox",
			AccountID:      "account-a",
			Kind:           IdentityKind("e164"),
			CanonicalValue: acctA,
			RawValue:       acctA,
			DisplayName:    "Account A",
			IsSelf:         true,
			MetadataJSON:   `{}`,
			CreatedAtMS:    confirmReactionTimeMS,
			UpdatedAtMS:    confirmReactionTimeMS,
		},
		{
			IdentityID:     "ident-b-outbox",
			AccountID:      "account-a",
			Kind:           IdentityKind("e164"),
			CanonicalValue: acctB,
			RawValue:       acctB,
			DisplayName:    "Account B",
			IsSelf:         false,
			MetadataJSON:   `{}`,
			CreatedAtMS:    confirmReactionTimeMS,
			UpdatedAtMS:    confirmReactionTimeMS,
		},
	} {
		if err := f.store.UpsertIdentity(ident); err != nil {
			t.Fatalf("UpsertIdentity(%s): %v", ident.IdentityID, err)
		}
	}
	identBID := "ident-b-outbox"
	if _, err := f.reactions.ApplyReaction(context.Background(), ReactionApply{
		AccountID:         "account-a",
		ConversationID:    "conversation-a",
		MessageID:         f.targetID,
		ReactorKey:        identBID,
		ReactorIdentityID: &identBID,
		ReactorIsSelf:     false,
		ReactorLabel:      "Account B",
		Emoji:             "🔥",
		Action:            bridge.ReactionAdd,
		OccurredAtMS:      confirmReactionTimeMS + 100,
		SourceSeqMS:       confirmReactionTimeMS + 100,
	}); err != nil {
		t.Fatalf("ApplyReaction(B): %v", err)
	}
	// Account A dispatches a reaction removal before switching to B.
	outboxID, leaseToken := f.called("👍", bridge.ReactionRemove)
	// Account B connects and reconciliation promotes B's reaction to 'self'.
	if err := f.store.ReconcileActiveSignalSelf("account-a", acctB); err != nil {
		t.Fatalf("ReconcileActiveSignalSelf(B): %v", err)
	}
	// A's delayed confirmation arrives with A's ActorIdentityID and a newer
	// timestamp; it must write under A's demoted reactor key and NEVER erase
	// B's promoted 'self' reaction.
	f.clock.Set(confirmReactionTimeMS + 500)
	if _, err := f.outbox.ConfirmReaction(context.Background(), ReactionConfirmation{
		OutboxID:        outboxID,
		LeaseToken:      leaseToken,
		OccurredAt:      time.UnixMilli(confirmReactionTimeMS + 400),
		ActorIdentityID: "ident-a-outbox",
	}); err != nil {
		t.Fatalf("ConfirmReaction(delayed A): %v", err)
	}
	byMsg, err := f.reactions.ReactionsForMessages(context.Background(), []string{f.targetID})
	if err != nil {
		t.Fatalf("ReactionsForMessages(): %v", err)
	}
	active := byMsg[f.targetID]
	if len(active) != 1 || active[0].Emoji != "🔥" || !active[0].ReactorIsSelf {
		t.Fatalf("active reactions after delayed A confirmation = %+v, want B's 🔥 still active as self", active)
	}
	demotedA := readStoredReaction(t, f.store, f.targetID, "ident-a-outbox")
	if demotedA.State != "removed" || demotedA.ReactorIsSelf {
		t.Fatalf("demoted A reaction row = %+v, want removed non-self row", demotedA)
	}

	// EnforceActorOwnership with empty ActorIdentityID (e.g. dispatch ran
	// before any self identity materialized) must also refuse to overwrite B's
	// active 'self' reaction once B has materialized is_self=1.
	outboxID2, leaseToken2 := f.called("🔥", bridge.ReactionRemove)
	f.clock.Set(confirmReactionTimeMS + 700)
	if _, err := f.outbox.ConfirmReaction(context.Background(), ReactionConfirmation{
		OutboxID:              outboxID2,
		LeaseToken:            leaseToken2,
		OccurredAt:            time.UnixMilli(confirmReactionTimeMS + 650),
		EnforceActorOwnership: true,
	}); err != nil {
		t.Fatalf("ConfirmReaction(empty actor with EnforceActorOwnership): %v", err)
	}
	byMsgAfter, err := f.reactions.ReactionsForMessages(context.Background(), []string{f.targetID})
	if err != nil {
		t.Fatalf("ReactionsForMessages() after empty-actor confirm: %v", err)
	}
	activeAfter := byMsgAfter[f.targetID]
	if len(activeAfter) != 1 || activeAfter[0].Emoji != "🔥" || !activeAfter[0].ReactorIsSelf {
		t.Fatalf("active reactions after empty-actor confirm = %+v, want B's 🔥 still active as self", activeAfter)
	}
}

func TestSignalReceivePathQueryPlanUsesInboxDedupeIndex(t *testing.T) {
	clock := newMessageTestClock(reactionTestTimeMS)
	store, _ := openReactionTestRepository(t, clock.Now)
	seedReactionGraph(t, store, "signal-qp-msg-1")
	rows, err := store.db.Query(`
		EXPLAIN QUERY PLAN
		SELECT inbox_id, payload
		FROM inbox
		WHERE account_id = ? AND dedupe_key = ? AND dedupe_key <> ''
	`, "account-a", "env:+15551234567:1700000000000")
	if err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN: %v", err)
	}
	defer rows.Close()
	var details []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatalf("scan query plan: %v", err)
		}
		details = append(details, detail)
	}
	joined := strings.Join(details, " | ")
	if !strings.Contains(joined, "inbox_dedupe_uq") || strings.Contains(joined, "SCAN inbox") {
		t.Fatalf("legacy signal dedupe query plan = %q, want SEARCH using inbox_dedupe_uq without SCAN inbox", joined)
	}

	// Verify unchanged ReconcileActiveSignalSelf is an immediate no-op.
	const activePhone = "+15554440000"
	if err := store.ReconcileActiveSignalSelf("account-a", activePhone); err != nil {
		t.Fatalf("first ReconcileActiveSignalSelf(): %v", err)
	}
	before, err := store.GetIdentityByCanonical("account-a", IdentityKind("e164"), activePhone)
	if err != nil {
		t.Fatalf("GetIdentityByCanonical(): %v", err)
	}
	if err := store.ReconcileActiveSignalSelf("account-a", activePhone); err != nil {
		t.Fatalf("repeat ReconcileActiveSignalSelf(): %v", err)
	}
	after, err := store.GetIdentityByCanonical("account-a", IdentityKind("e164"), activePhone)
	if err != nil {
		t.Fatalf("GetIdentityByCanonical() after repeat: %v", err)
	}
	if after.UpdatedAtMS != before.UpdatedAtMS || !after.IsSelf {
		t.Fatalf("unchanged ReconcileActiveSignalSelf mutated identity: before=%+v after=%+v", before, after)
	}
}

func TestReconcileActiveSignalSelfCachesRoutineCallsAndInvalidatesOnChange(t *testing.T) {
	clock := newMessageTestClock(reactionTestTimeMS)
	store, _ := openReactionTestRepository(t, clock.Now)
	seedReactionGraph(t, store, "signal-cache-msg-1")

	const (
		activePhone = "+15554441111"
		activeACI   = "aaaaaaaa-1111-4111-8111-111111111111"
		otherPhone  = "+15554442222"
	)
	for i := 0; i < 200; i++ {
		num := fmt.Sprintf("+1555999%04d", i)
		if err := store.UpsertIdentity(Identity{
			IdentityID:     fmt.Sprintf("ident-peer-%04d", i),
			AccountID:      "account-a",
			Kind:           IdentityKind("e164"),
			CanonicalValue: num,
			RawValue:       num,
			DisplayName:    "Peer",
			IsSelf:         false,
			MetadataJSON:   "{}",
			CreatedAtMS:    reactionTestTimeMS,
			UpdatedAtMS:    reactionTestTimeMS,
		}); err != nil {
			t.Fatalf("UpsertIdentity(peer %d): %v", i, err)
		}
	}
	for _, ident := range []Identity{
		{
			IdentityID:     "ident-cache-phone",
			AccountID:      "account-a",
			Kind:           IdentityKind("e164"),
			CanonicalValue: activePhone,
			RawValue:       activePhone,
			DisplayName:    "Me",
			IsSelf:         true,
			MetadataJSON:   `{"signal_aliases":["` + activeACI + `"]}`,
			CreatedAtMS:    reactionTestTimeMS,
			UpdatedAtMS:    reactionTestTimeMS,
		},
		{
			IdentityID:     "ident-cache-aci",
			AccountID:      "account-a",
			Kind:           IdentityKind("signal_aci"),
			CanonicalValue: activeACI,
			RawValue:       activeACI,
			DisplayName:    "Me ACI",
			IsSelf:         false,
			MetadataJSON:   "{}",
			CreatedAtMS:    reactionTestTimeMS,
			UpdatedAtMS:    reactionTestTimeMS,
		},
	} {
		if err := store.UpsertIdentity(ident); err != nil {
			t.Fatalf("UpsertIdentity(%s): %v", ident.IdentityID, err)
		}
	}

	store.signalSelfFullScans.Store(0)
	if err := store.ReconcileActiveSignalSelf("account-a", activePhone); err != nil {
		t.Fatalf("first ReconcileActiveSignalSelf(): %v", err)
	}
	if scans := store.signalSelfFullScans.Load(); scans != 1 {
		t.Fatalf("scans after first reconcile = %d, want 1", scans)
	}
	aciRow, err := store.GetIdentity("ident-cache-aci")
	if err != nil || !aciRow.IsSelf {
		t.Fatalf("active ACI row after first reconcile = (%+v, %v), want is_self=true", aciRow, err)
	}

	// Routine calls interleaved with unrelated contact upserts (including
	// unrelated signal_aliases) and unchanged self upserts must stay cached.
	for i := 0; i < 25; i++ {
		if err := store.UpsertIdentity(Identity{
			IdentityID:     "ident-peer-0001",
			AccountID:      "account-a",
			Kind:           IdentityKind("e164"),
			CanonicalValue: "+15559990001",
			RawValue:       "+15559990001",
			DisplayName:    fmt.Sprintf("Peer Updated %d", i),
			IsSelf:         false,
			MetadataJSON:   `{"signal_aliases":["cccccccc-cccc-4ccc-8ccc-cccccccccccc"]}`,
			CreatedAtMS:    reactionTestTimeMS,
			UpdatedAtMS:    reactionTestTimeMS + int64(i+1),
		}); err != nil {
			t.Fatalf("UpsertIdentity(routine peer): %v", err)
		}
		if err := store.UpsertIdentity(Identity{
			IdentityID:     "ident-cache-phone",
			AccountID:      "account-a",
			Kind:           IdentityKind("e164"),
			CanonicalValue: activePhone,
			RawValue:       activePhone,
			DisplayName:    fmt.Sprintf("Me %d", i),
			IsSelf:         true,
			MetadataJSON:   `{"signal_aliases":["` + activeACI + `"]}`,
			CreatedAtMS:    reactionTestTimeMS,
			UpdatedAtMS:    reactionTestTimeMS + int64(i+1),
		}); err != nil {
			t.Fatalf("UpsertIdentity(routine self): %v", err)
		}
		if err := store.ReconcileActiveSignalSelf("account-a", activePhone); err != nil {
			t.Fatalf("routine ReconcileActiveSignalSelf(%d): %v", i, err)
		}
		// Round 81 P2-5: routine outgoing frames passing their active
		// identity IDs in keepIdentityIDs must also hit the cache.
		if err := store.ReconcileActiveSignalSelf("account-a", activePhone, "ident-cache-phone", "ident-cache-aci"); err != nil {
			t.Fatalf("routine ReconcileActiveSignalSelf(keepIDs %d): %v", i, err)
		}
	}
	if scans := store.signalSelfFullScans.Load(); scans != 1 {
		t.Fatalf("scans after 25 routine frames (with keepIDs) = %d, want 1 (cached)", scans)
	}

	// Verify ListSelfIdentities uses the partial index identities_account_self_idx.
	qpRows, err := store.db.Query(`
		EXPLAIN QUERY PLAN
		SELECT identity_id FROM identities WHERE account_id = ? AND is_self = 1 ORDER BY identity_id
	`, "account-a")
	if err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN(self lookup): %v", err)
	}
	var qpDetails []string
	for qpRows.Next() {
		var id, parent, notused int
		var detail string
		if err := qpRows.Scan(&id, &parent, &notused, &detail); err != nil {
			qpRows.Close()
			t.Fatalf("scan self lookup plan: %v", err)
		}
		qpDetails = append(qpDetails, detail)
	}
	qpRows.Close()
	if joined := strings.Join(qpDetails, " | "); !strings.Contains(joined, "identities_account_self_idx") {
		t.Fatalf("ListSelfIdentities query plan = %q, want identities_account_self_idx", joined)
	}

	// Adding a conflicting alias pointing at activeACI must invalidate the cache
	// and demote the now-ambiguous ACI on the next reconcile.
	if err := store.UpsertIdentity(Identity{
		IdentityID:     "ident-conflict-peer",
		AccountID:      "account-a",
		Kind:           IdentityKind("e164"),
		CanonicalValue: "+15559998888",
		RawValue:       "+15559998888",
		DisplayName:    "Conflict",
		IsSelf:         false,
		MetadataJSON:   `{"signal_aliases":["` + activeACI + `"]}`,
		CreatedAtMS:    reactionTestTimeMS,
		UpdatedAtMS:    reactionTestTimeMS + 100,
	}); err != nil {
		t.Fatalf("UpsertIdentity(conflict alias): %v", err)
	}
	if err := store.ReconcileActiveSignalSelf("account-a", activePhone); err != nil {
		t.Fatalf("ReconcileActiveSignalSelf(after conflict): %v", err)
	}
	if scans := store.signalSelfFullScans.Load(); scans != 2 {
		t.Fatalf("scans after alias invalidation = %d, want 2", scans)
	}
	aciRow, err = store.GetIdentity("ident-cache-aci")
	if err != nil || aciRow.IsSelf {
		t.Fatalf("active ACI row after alias conflict = (%+v, %v), want is_self=false", aciRow, err)
	}

	// Switching to a different active account must also bypass cache.
	if err := store.ReconcileActiveSignalSelf("account-a", otherPhone); err != nil {
		t.Fatalf("ReconcileActiveSignalSelf(otherPhone): %v", err)
	}
	if scans := store.signalSelfFullScans.Load(); scans != 3 {
		t.Fatalf("scans after account switch = %d, want 3", scans)
	}
}
