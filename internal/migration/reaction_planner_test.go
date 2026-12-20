package migration

import (
	"testing"

	"github.com/maxghenis/openmessage/internal/v2keys"
)

func TestPlanLegacyReactionsNormalizesPlatformActorsAndSelf(t *testing.T) {
	wa := platformAccounts["whatsapp"]
	signal := platformAccounts["signal"]
	state := reactionPlannerState(map[string]accountSpec{"wa": wa, "signal": signal})
	dataset := legacyDataset{messages: []legacyMessage{
		{ID: "own-wa", ConversationID: "wa", Platform: "whatsapp", SenderNumber: "+16506303657", IsFromMe: true, TimestampMS: 100},
		{ID: "wa-contact", ConversationID: "wa", Platform: "whatsapp", Reactions: `[{"emoji":"👍","count":1,"actors":["14155550200@s.whatsapp.net"]}]`, TimestampMS: 200},
		{ID: "wa-self", ConversationID: "wa", Platform: "whatsapp", Reactions: `[{"emoji":"🔥","count":1,"actors":["16506303657@s.whatsapp.net"]}]`, TimestampMS: 300},
		{ID: "signal-aci", ConversationID: "signal", Platform: "signal", Reactions: `[{"emoji":"❤️","count":1,"actors":["AAAAAAAA-BBBB-CCCC-DDDD-EEEEEEEEEEEE"]}]`, TimestampMS: 400},
		{ID: "signal-e164", ConversationID: "signal", Platform: "signal", Reactions: `[{"emoji":"😂","count":1,"actors":["+15551234567"]}]`, TimestampMS: 500},
	}}
	report := &Report{}
	planLegacyReactions(dataset, state, nil, report)
	if len(state.reactions) != 4 {
		t.Fatalf("rows = %d, want 4", len(state.reactions))
	}
	waID := v2keys.DeriveID("identity", wa.AccountID, "e164\x1f+14155550200")
	aciID := v2keys.DeriveID("identity", signal.AccountID, "signal_aci\x1faaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee")
	signalID := v2keys.DeriveID("identity", signal.AccountID, "e164\x1f+15551234567")
	want := []struct {
		key, label string
		self       bool
	}{{waID, "", false}, {"self", "me", true}, {aciID, "", false}, {signalID, "", false}}
	for index, expected := range want {
		row := state.reactions[index].Row
		if row.ReactorKey != expected.key || row.ReactorLabel != expected.label || row.ReactorIsSelf != expected.self {
			t.Errorf("row %d = key %q label %q self %v, want %+v", index, row.ReactorKey, row.ReactorLabel, row.ReactorIsSelf, expected)
		}
	}
}

func TestPlanLegacyReactionDegradationsAndOrdering(t *testing.T) {
	state := reactionPlannerState(map[string]accountSpec{"sms": platformAccounts["sms"]})
	dataset := legacyDataset{messages: []legacyMessage{{ID: "m", ConversationID: "sms", Platform: "sms", TimestampMS: 100,
		Reactions: `[{"emoji":"🔥","count":3},{"emoji":"👍","count":3,"actors":["+1","+2"]},{"emoji":"❤️","count":1,"actors":["+3"]}]`}}}
	report := &Report{}
	planLegacyReactions(dataset, state, nil, report)
	if report.Reactions.ActorlessCountCollapsed != 2 || report.Reactions.ActorCountSurplusDropped != 1 || report.Reactions.RowsPlannable != 4 {
		t.Fatalf("reaction accounting = %+v", report.Reactions)
	}
	if len(state.reactions) != 4 {
		t.Fatalf("rows = %d, want 4", len(state.reactions))
	}
	wantTimes := []int64{100, 101, 101, 102}
	for i, want := range wantTimes {
		if state.reactions[i].Row.OccurredAtMS != want {
			t.Errorf("row %d time = %d, want %d", i, state.reactions[i].Row.OccurredAtMS, want)
		}
	}
}

func TestPlanLegacyReactionMalformedAndUnmappableBranches(t *testing.T) {
	state := reactionPlannerState(map[string]accountSpec{"sms": platformAccounts["sms"]})
	dataset := legacyDataset{messages: []legacyMessage{
		{ID: "empty", ConversationID: "sms", Platform: "sms", TimestampMS: 100, Reactions: `[{"emoji":" ","count":1}]`},
		{ID: "bad-identity", ConversationID: "sms", Platform: "sms", TimestampMS: 101, Reactions: `[{"emoji":"🔥","count":1,"actors":["+"]}]`},
	}}
	report := &Report{}
	planLegacyReactions(dataset, state, nil, report)
	if report.Dropped.MalformedReactions != 1 || report.Dropped.UnmappableReactions != 1 || len(state.reactions) != 0 {
		t.Fatalf("report/state = %+v / %d rows", report.Dropped, len(state.reactions))
	}
}

func TestPlanLegacyReactionsMatchesMixedCaseSignalSelfACI(t *testing.T) {
	signal := platformAccounts["signal"]

	t.Run("verified alias mixed case", func(t *testing.T) {
		state := reactionPlannerState(map[string]accountSpec{"signal": signal})
		state.signalVerifiedAliases = map[string][]string{
			"11111111-2222-3333-4444-555555555555": {"+15551112222"},
			"+15551112222":                         {"11111111-2222-3333-4444-555555555555"},
		}
		dataset := legacyDataset{messages: []legacyMessage{
			{ID: "own-aci", ConversationID: "signal", Platform: "signal", SenderNumber: "11111111-2222-3333-4444-555555555555", IsFromMe: true, TimestampMS: 100},
			{ID: "rx-lower-aci", ConversationID: "signal", Platform: "signal", Reactions: `[{"emoji":"🔥","count":1,"actors":["11111111-2222-3333-4444-555555555555"]}]`, TimestampMS: 200},
			{ID: "rx-alias-phone", ConversationID: "signal", Platform: "signal", Reactions: `[{"emoji":"👍","count":1,"actors":["+15551112222"]}]`, TimestampMS: 250},
		}}
		report := &Report{}
		planLegacyReactions(dataset, state, nil, report)
		if len(state.reactions) != 2 {
			t.Fatalf("rows = %d, want 2", len(state.reactions))
		}
		for i, r := range state.reactions {
			if !r.Row.ReactorIsSelf || r.Row.ReactorKey != "self" {
				t.Errorf("row %d = %+v, want self reaction", i, r.Row)
			}
		}
	})

	t.Run("uppercase hex actor matches lowercase self ACI", func(t *testing.T) {
		state := reactionPlannerState(map[string]accountSpec{"signal": signal})
		dataset := legacyDataset{messages: []legacyMessage{
			{ID: "own-hex", ConversationID: "signal", Platform: "signal", SenderNumber: "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee", IsFromMe: true, TimestampMS: 280},
			{ID: "rx-upper-actor", ConversationID: "signal", Platform: "signal", Reactions: `[{"emoji":"🎉","count":1,"actors":["AAAAAAAA-BBBB-CCCC-DDDD-EEEEEEEEEEEE"]}]`, TimestampMS: 300},
		}}
		report := &Report{}
		planLegacyReactions(dataset, state, nil, report)
		if len(state.reactions) != 1 {
			t.Fatalf("rows = %d, want 1", len(state.reactions))
		}
		if !state.reactions[0].Row.ReactorIsSelf || state.reactions[0].Row.ReactorKey != "self" {
			t.Errorf("row 0 = %+v, want self reaction", state.reactions[0].Row)
		}
	})
}

func reactionPlannerState(conversations map[string]accountSpec) *transformState {
	plans := map[string]*conversationPlan{}
	for id, account := range conversations {
		plans[id] = &conversationPlan{Account: account, V2ID: "v2-" + id}
	}
	return &transformState{accounts: map[string]accountSpec{}, identities: map[identityKey]*identityCandidate{}, conversations: plans}
}

func TestVerifiedSignalAliasMapSuppressesConflictingObservationsWithoutPromoting(t *testing.T) {
	const (
		phone1 = "+15551112222"
		aciA   = "11111111-2222-3333-4444-555555555555"
		aciB   = "22222222-3333-4444-5555-666666666666"
		phone2 = "+15553334444"
		aciC   = "33333333-4444-5555-6666-777777777777"
		phone3 = "+15555556666"
		aciD   = "44444444-5555-6666-7777-888888888888"
	)
	got := verifiedSignalAliasMap(legacyDataset{
		signalAccountAliases: [][2]string{
			{phone1, aciA},
			{phone3, aciD},
		},
		signalObservedPhoneACIs: [][2]string{
			{phone1, aciB}, // conflicts with verified (phone1, aciA)
			{phone2, aciC}, // unverified observation only; must NOT promote
		},
	})
	if len(got[phone1]) != 0 || len(got[aciA]) != 0 || len(got[aciB]) != 0 {
		t.Fatalf("conflicting observation did not suppress verified alias for %s: %+v", phone1, got)
	}
	if len(got[phone2]) != 0 || len(got[aciC]) != 0 {
		t.Fatalf("standalone observation was wrongly promoted to verified alias: %+v", got)
	}
	if len(got[phone3]) != 1 || got[phone3][0] != aciD || len(got[aciD]) != 1 || got[aciD][0] != phone3 {
		t.Fatalf("unconflicted verified alias was lost: %+v", got)
	}
}
