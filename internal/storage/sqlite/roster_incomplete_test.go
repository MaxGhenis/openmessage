package sqlite

import (
	"errors"
	"testing"
)

// metadata_json's column check (json_valid) accepts JSON null, and
// unmarshalling null into a map leaves the map nil.
func TestSetConversationRosterIncompleteTreatsJSONNullAsEmpty(t *testing.T) {
	if ConversationRosterIncomplete("null") {
		t.Fatal(`ConversationRosterIncomplete("null") = true, want false`)
	}
	marked := SetConversationRosterIncomplete("null", true)
	if marked != `{"roster_incomplete":true}` {
		t.Fatalf(`SetConversationRosterIncomplete("null", true) = %q, want {"roster_incomplete":true}`, marked)
	}
	if !ConversationRosterIncomplete(marked) {
		t.Fatalf("ConversationRosterIncomplete(%q) = false, want true", marked)
	}
	if got := SetConversationRosterIncomplete("null", false); got != "null" {
		t.Fatalf(`SetConversationRosterIncomplete("null", false) = %q, want "null" unchanged`, got)
	}
}

// The marker comes off in the same transaction as the complete roster: a
// rejected batch keeps both the old roster and the marker, an accepted one
// removes the marker and keeps the other metadata keys.
func TestReplaceCompleteConversationParticipantsClearsTheMarkerWithTheRoster(t *testing.T) {
	store := openRepositoryTestStore(t)
	account := repositoryTestAccount("account-a")
	mustRepositoryWrite(t, "UpsertAccount", store.UpsertAccount(account))
	priorIdentity := repositoryTestIdentity("identity-prior", account.AccountID, "prior")
	addedIdentity := repositoryTestIdentity("identity-added", account.AccountID, "added")
	for _, identity := range []Identity{priorIdentity, addedIdentity} {
		mustRepositoryWrite(t, "UpsertIdentity", store.UpsertIdentity(identity))
	}
	conversation := Conversation{
		ConversationID:       "conversation-a",
		AccountID:            account.AccountID,
		RemoteConversationID: "remote-a",
		Kind:                 ConversationKindGroup,
		NotificationMode:     NotificationModeAll,
		MetadataJSON:         `{"other":"kept","roster_incomplete":true}`,
		CreatedAtMS:          repositoryTestTimeMS,
		UpdatedAtMS:          repositoryTestTimeMS,
	}
	mustRepositoryWrite(t, "UpsertConversation", store.UpsertConversation(conversation))
	row := func(identityID string) ConversationParticipant {
		return ConversationParticipant{
			AccountID:      account.AccountID,
			ConversationID: conversation.ConversationID,
			IdentityID:     identityID,
			Role:           ParticipantRoleMember,
			IsActive:       true,
		}
	}
	prior := row(priorIdentity.IdentityID)
	added := row(addedIdentity.IdentityID)
	metadata := func(name string) string {
		t.Helper()
		stored, err := store.GetConversation(conversation.ConversationID)
		mustRepositoryRead(t, name, err)
		return stored.MetadataJSON
	}

	mustRepositoryWrite(
		t,
		"ReplaceConversationParticipants",
		store.ReplaceConversationParticipants(conversation.ConversationID, []ConversationParticipant{prior}),
	)
	if got := metadata("GetConversation after a plain replace"); !ConversationRosterIncomplete(got) {
		t.Fatalf("metadata after a plain replace = %q, want roster_incomplete kept", got)
	}

	err := store.ReplaceCompleteConversationParticipants(
		conversation.ConversationID,
		[]ConversationParticipant{prior, added, row("identity-missing")},
	)
	if !errors.Is(err, ErrOrphanParticipantIdentity) {
		t.Fatalf("ReplaceCompleteConversationParticipants error = %v, want ErrOrphanParticipantIdentity", err)
	}
	if got := metadata("GetConversation after a rejected batch"); !ConversationRosterIncomplete(got) {
		t.Fatalf("metadata after a rejected batch = %q, want roster_incomplete kept", got)
	}
	got, err := store.ListParticipants(conversation.ConversationID)
	mustRepositoryRead(t, "ListParticipants after a rejected batch", err)
	assertRepositoryEqual(t, "participants after a rejected batch", got, []ConversationParticipant{prior})

	mustRepositoryWrite(
		t,
		"ReplaceCompleteConversationParticipants",
		store.ReplaceCompleteConversationParticipants(
			conversation.ConversationID,
			[]ConversationParticipant{prior, added},
		),
	)
	if got := metadata("GetConversation after a complete roster"); got != `{"other":"kept"}` {
		t.Fatalf(`metadata after a complete roster = %q, want {"other":"kept"}`, got)
	}
	got, err = store.ListParticipants(conversation.ConversationID)
	mustRepositoryRead(t, "ListParticipants after a complete roster", err)
	assertRepositoryEqual(t, "participants after a complete roster", got, []ConversationParticipant{added, prior})
}
