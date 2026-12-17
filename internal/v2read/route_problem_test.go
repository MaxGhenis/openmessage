package v2read

import (
	"strings"
	"testing"

	"github.com/maxghenis/openmessage/internal/storage/sqlite"
	"github.com/maxghenis/openmessage/internal/v2keys"
)

func TestConversationRouteProblemFlagsThreadsNoOneCanVouchFor(t *testing.T) {
	store, _, source := openSourceTestStore(t)
	seedSourceAccount(t, store, "google-primary", "google_messages")
	seedSourceAccount(t, store, "whatsapp-primary", "whatsmeow")

	identity := func(accountID, value string, kind sqlite.IdentityKind, self bool) string {
		t.Helper()
		identityID := v2keys.DeriveID("identity", accountID, "route-problem:"+value)
		if err := store.UpsertIdentity(sqlite.Identity{
			IdentityID: identityID, AccountID: accountID, Kind: kind,
			CanonicalValue: value, RawValue: value, IsSelf: self,
			MetadataJSON: `{}`, CreatedAtMS: sourceTestTimeMS, UpdatedAtMS: sourceTestTimeMS,
		}); err != nil {
			t.Fatalf("UpsertIdentity(%q): %v", value, err)
		}
		return identityID
	}
	thread := func(accountID, remoteID string, members ...string) string {
		t.Helper()
		conversationID := v2keys.DeriveID("conversation", accountID, "route-problem:"+remoteID)
		seedSourceConversation(t, store, sqlite.Conversation{
			ConversationID: conversationID, AccountID: accountID, RemoteConversationID: remoteID,
			Kind: sqlite.ConversationKindDirect, NotificationMode: sqlite.NotificationModeAll,
		})
		participants := make([]sqlite.ConversationParticipant, 0, len(members))
		for _, identityID := range members {
			participants = append(participants, sqlite.ConversationParticipant{
				AccountID: accountID, ConversationID: conversationID, IdentityID: identityID,
				Role: sqlite.ParticipantRoleMember, IsActive: true,
			})
		}
		if err := store.ReplaceConversationParticipants(conversationID, participants); err != nil {
			t.Fatalf("ReplaceConversationParticipants(%q): %v", remoteID, err)
		}
		return conversationID
	}

	owner := identity("google-primary", "+15550009999", sqlite.IdentityKind("e164"), true)
	alice := identity("google-primary", "+15555550123", sqlite.IdentityKind("e164"), false)
	nameless := identity("google-primary", "legacy-participant:conv-1:0", sqlite.IdentityKind("legacy_participant"), false)

	for _, tc := range []struct {
		name        string
		id          string
		wantProblem string
	}{
		{"a stored peer vouches for the thread", thread("google-primary", "100", owner, alice), ""},
		{"no one but the owner", thread("google-primary", "101", owner), "no one is on record"},
		{"no participants at all", thread("google-primary", "102"), "no one is on record"},
		{"a padded ID, as the outbox trims it", " " + thread("google-primary", "105", owner) + "\n", "no one is on record"},
		{"only a nameless legacy participant", thread("google-primary", "103", owner, nameless), "no one is on record"},
		{"another conversation took the thread", thread("google-primary", sqlite.DisplacedRemoteIDPrefix+"104:x", owner, alice), "belongs to another conversation"},
		{"WhatsApp threads keep their own checks", thread("whatsapp-primary", "15555550123@s.whatsapp.net"), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			problem, err := source.ConversationRouteProblem(tc.id)
			if err != nil {
				t.Fatalf("ConversationRouteProblem: %v", err)
			}
			if tc.wantProblem == "" && problem != "" {
				t.Fatalf("problem = %q, want none", problem)
			}
			if tc.wantProblem != "" && !strings.Contains(problem, tc.wantProblem) {
				t.Fatalf("problem = %q, want one that says %q", problem, tc.wantProblem)
			}
		})
	}

	if _, err := source.ConversationRouteProblem("no-such-conversation"); err == nil {
		t.Fatal("ConversationRouteProblem on an unknown ID returned no error")
	}
}
