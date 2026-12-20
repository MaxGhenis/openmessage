package sqlite

import (
	"context"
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
