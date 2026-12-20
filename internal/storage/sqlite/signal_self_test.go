package sqlite

import (
	"context"
	"testing"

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
