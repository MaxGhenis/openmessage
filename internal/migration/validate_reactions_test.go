package migration

import "testing"

func TestCountsMatchRejectsStrayMigratedReaction(t *testing.T) {
	dataset := legacyDataset{}
	state := &transformState{
		accounts:                  map[string]accountSpec{},
		identities:                map[identityKey]*identityCandidate{},
		conversations:             map[string]*conversationPlan{},
		contactIdentityKeys:       map[identityKey]struct{}{},
		expectedHistoryByPlatform: map[string]map[string]struct{}{},
		scheduledMessages:         map[string]struct{}{},
	}
	report := &Report{Target: TargetReport{Counts: map[string]int64{"reactions": 1}}}
	if countsMatch(dataset, state, report, 0, 0, map[string]int64{}) {
		t.Fatal("countsMatch accepted a migrated store with one stray reactions row")
	}
}

func TestCountsMatchAcceptsExactlyReportedSeededReactions(t *testing.T) {
	dataset := legacyDataset{}
	state := &transformState{
		accounts: map[string]accountSpec{}, identities: map[identityKey]*identityCandidate{},
		conversations: map[string]*conversationPlan{}, contactIdentityKeys: map[identityKey]struct{}{},
		expectedHistoryByPlatform: map[string]map[string]struct{}{}, scheduledMessages: map[string]struct{}{},
	}
	report := &Report{
		Reactions: ReactionReport{RowsSeeded: 1},
		Target:    TargetReport{Counts: map[string]int64{"reactions": 1}},
	}
	if !countsMatch(dataset, state, report, 0, 0, map[string]int64{}) {
		t.Fatal("countsMatch rejected an exact seeded reaction reconciliation")
	}
}

// Every migrated legacy attachment is pending its remote copy, and every
// scheduled media send's attachment is downloaded. The table total cannot tell
// a pending scheduled row from a downloaded one, so the pending count must
// match the legacy attachments on its own.
func TestCountsMatchRequiresEveryLegacyAttachmentPending(t *testing.T) {
	dataset := legacyDataset{mediaRows: 1, scheduleByStatus: map[string]int64{"pending": 1}}
	state := &transformState{
		accounts: map[string]accountSpec{}, identities: map[identityKey]*identityCandidate{},
		conversations: map[string]*conversationPlan{}, contactIdentityKeys: map[identityKey]struct{}{},
		expectedHistoryByPlatform: map[string]map[string]struct{}{}, scheduledMessages: map[string]struct{}{},
		expectedPendingMedia: 1,
	}
	report := &Report{Target: TargetReport{Counts: map[string]int64{
		"messages": 1, "outbox": 1, "outbox_attachments": 1, "message_attachments": 2,
	}}}
	report.Media.PendingAttachments = 1
	if !countsMatch(dataset, state, report, 0, 1, map[string]int64{}) {
		t.Fatal("countsMatch rejected one pending legacy attachment and one downloaded scheduled one")
	}
	report.Media.PendingAttachments = 2
	if countsMatch(dataset, state, report, 0, 1, map[string]int64{}) {
		t.Fatal("countsMatch accepted a staged store whose scheduled media attachment is pending")
	}
}
