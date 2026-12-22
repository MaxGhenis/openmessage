package sqlite

import (
	"errors"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"
)

const repositoryTestTimeMS int64 = 1_800_000_000_000

func TestRepositoriesRoundTripRows(t *testing.T) {
	store := openRepositoryTestStore(t)

	remoteAccountID := "remote-account"
	account := Account{
		AccountID:       "account-a",
		BridgeKey:       "signal",
		RemoteAccountID: &remoteAccountID,
		DisplayName:     "Signal archive",
		Mode:            AccountModeArchive,
		Enabled:         false,
		ConfigJSON:      `{"region":"us"}`,
		CreatedAtMS:     repositoryTestTimeMS,
		UpdatedAtMS:     repositoryTestTimeMS + 1,
	}
	mustRepositoryWrite(t, "UpsertAccount", store.UpsertAccount(account))
	gotAccount, err := store.GetAccount(account.AccountID)
	mustRepositoryRead(t, "GetAccount", err)
	assertRepositoryEqual(t, "account", gotAccount, account)
	accounts, err := store.ListAccounts()
	mustRepositoryRead(t, "ListAccounts", err)
	assertRepositoryEqual(t, "accounts", accounts, []Account{account})

	remoteDeviceID := "remote-device"
	lastSeenAtMS := repositoryTestTimeMS + 2
	device := Device{
		DeviceID:       "device-a",
		AccountID:      account.AccountID,
		RemoteDeviceID: &remoteDeviceID,
		Kind:           DeviceKindRemoteEndpoint,
		DisplayName:    "Phone",
		State:          DeviceStateUnknown,
		IsCurrent:      true,
		LastSeenAtMS:   &lastSeenAtMS,
		CreatedAtMS:    repositoryTestTimeMS + 2,
		UpdatedAtMS:    repositoryTestTimeMS + 3,
	}
	mustRepositoryWrite(t, "UpsertDevice", store.UpsertDevice(device))
	gotDevice, err := store.GetDevice(device.DeviceID)
	mustRepositoryRead(t, "GetDevice", err)
	assertRepositoryEqual(t, "device", gotDevice, device)
	devices, err := store.ListDevices(account.AccountID)
	mustRepositoryRead(t, "ListDevices", err)
	assertRepositoryEqual(t, "devices", devices, []Device{device})

	identity := Identity{
		IdentityID:     "identity-a",
		AccountID:      account.AccountID,
		Kind:           IdentityKind("email"),
		CanonicalValue: "alice@example.com",
		RawValue:       "Alice <alice@example.com>",
		DisplayName:    "Alice",
		IsSelf:         true,
		MetadataJSON:   `{"verified":true}`,
		CreatedAtMS:    repositoryTestTimeMS + 4,
		UpdatedAtMS:    repositoryTestTimeMS + 5,
	}
	mustRepositoryWrite(t, "UpsertIdentity", store.UpsertIdentity(identity))
	gotIdentity, err := store.GetIdentity(identity.IdentityID)
	mustRepositoryRead(t, "GetIdentity", err)
	assertRepositoryEqual(t, "identity", gotIdentity, identity)
	canonicalIdentity, err := store.GetIdentityByCanonical(
		account.AccountID,
		identity.Kind,
		identity.CanonicalValue,
	)
	mustRepositoryRead(t, "GetIdentityByCanonical", err)
	assertRepositoryEqual(t, "canonical identity", canonicalIdentity, identity)
	identities, err := store.ListIdentities(account.AccountID)
	mustRepositoryRead(t, "ListIdentities", err)
	assertRepositoryEqual(t, "identities", identities, []Identity{identity})

	parent := Person{
		PersonID:    "person-parent",
		DisplayName: "Parent",
		SortName:    "Parent",
		CreatedAtMS: repositoryTestTimeMS + 6,
		UpdatedAtMS: repositoryTestTimeMS + 6,
	}
	mustRepositoryWrite(t, "CreatePerson parent", store.CreatePerson(parent))
	person := Person{
		PersonID:           "person-a",
		DisplayName:        "Alice",
		SortName:           "Example, Alice",
		MergedIntoPersonID: stringPointer(parent.PersonID),
		CreatedAtMS:        repositoryTestTimeMS + 7,
		UpdatedAtMS:        repositoryTestTimeMS + 8,
	}
	mustRepositoryWrite(t, "CreatePerson", store.CreatePerson(person))
	gotPerson, err := store.GetPerson(person.PersonID)
	mustRepositoryRead(t, "GetPerson", err)
	assertRepositoryEqual(t, "person", gotPerson, person)
	people, err := store.ListPeople()
	mustRepositoryRead(t, "ListPeople", err)
	assertRepositoryContains(t, "people", people, person)

	personIdentity := PersonIdentity{
		IdentityID: identity.IdentityID,
		PersonID:   person.PersonID,
		Provenance: IdentityProvenanceAddressBook,
		Confidence: 0.875,
		IsPrimary:  true,
		LinkedAtMS: repositoryTestTimeMS + 9,
	}
	mustRepositoryWrite(
		t,
		"LinkIdentityToPerson",
		store.LinkIdentityToPerson(personIdentity),
	)
	gotPersonIdentity, err := store.GetPersonIdentity(identity.IdentityID)
	mustRepositoryRead(t, "GetPersonIdentity", err)
	assertRepositoryEqual(t, "person identity", gotPersonIdentity, personIdentity)
	personIdentities, err := store.ListPersonIdentities(person.PersonID)
	mustRepositoryRead(t, "ListPersonIdentities", err)
	assertRepositoryEqual(
		t,
		"person identities",
		personIdentities,
		[]PersonIdentity{personIdentity},
	)
	identityPerson, err := store.GetPersonForIdentity(identity.IdentityID)
	mustRepositoryRead(t, "GetPersonForIdentity", err)
	assertRepositoryEqual(t, "person for identity", identityPerson, person)

	remoteRevision := "revision-7"
	archivedAtMS := repositoryTestTimeMS + 10
	conversation := Conversation{
		ConversationID:       "conversation-a",
		AccountID:            account.AccountID,
		RemoteConversationID: "remote-conversation-a",
		Kind:                 ConversationKindBroadcast,
		Title:                "Announcements",
		RemoteRevision:       &remoteRevision,
		NotificationMode:     NotificationModeMuted,
		IsFavorite:           true,
		ArchivedAtMS:         &archivedAtMS,
		LastMessageAtMS:      repositoryTestTimeMS + 11,
		MetadataJSON:         `{"color":"blue"}`,
		CreatedAtMS:          repositoryTestTimeMS + 10,
		UpdatedAtMS:          repositoryTestTimeMS + 12,
	}
	mustRepositoryWrite(t, "UpsertConversation", store.UpsertConversation(conversation))
	gotConversation, err := store.GetConversation(conversation.ConversationID)
	mustRepositoryRead(t, "GetConversation", err)
	assertRepositoryEqual(t, "conversation", gotConversation, conversation)
	conversations, err := store.ListConversationsByRecency(account.AccountID)
	mustRepositoryRead(t, "ListConversationsByRecency", err)
	assertRepositoryEqual(t, "conversations", conversations, []Conversation{conversation})

	joinedAtMS := repositoryTestTimeMS + 13
	leftAtMS := repositoryTestTimeMS + 14
	participant := ConversationParticipant{
		AccountID:      account.AccountID,
		ConversationID: conversation.ConversationID,
		IdentityID:     identity.IdentityID,
		Role:           ParticipantRoleOwner,
		DisplayName:    "Alice in announcements",
		IsActive:       false,
		JoinedAtMS:     &joinedAtMS,
		LeftAtMS:       &leftAtMS,
	}
	mustRepositoryWrite(
		t,
		"ReplaceConversationParticipants",
		store.ReplaceConversationParticipants(conversation.ConversationID, []ConversationParticipant{participant}),
	)
	participants, err := store.ListParticipants(conversation.ConversationID)
	mustRepositoryRead(t, "ListParticipants", err)
	assertRepositoryEqual(
		t,
		"conversation participants",
		participants,
		[]ConversationParticipant{participant},
	)
}

func TestUpsertsPreserveIDsAndCreationTimes(t *testing.T) {
	store := openRepositoryTestStore(t)

	account := Account{
		AccountID:   "account-a",
		BridgeKey:   "signal",
		DisplayName: "Before",
		Mode:        AccountModeLive,
		Enabled:     true,
		ConfigJSON:  `{}`,
		CreatedAtMS: repositoryTestTimeMS,
		UpdatedAtMS: repositoryTestTimeMS,
	}
	mustRepositoryWrite(t, "initial UpsertAccount", store.UpsertAccount(account))
	updatedAccount := account
	updatedAccount.DisplayName = "After"
	updatedAccount.Mode = AccountModeArchive
	updatedAccount.CreatedAtMS += 50
	updatedAccount.UpdatedAtMS += 100
	mustRepositoryWrite(t, "updated UpsertAccount", store.UpsertAccount(updatedAccount))
	updatedAccount.CreatedAtMS = account.CreatedAtMS
	gotAccount, err := store.GetAccount(account.AccountID)
	mustRepositoryRead(t, "GetAccount", err)
	assertRepositoryEqual(t, "updated account", gotAccount, updatedAccount)

	device := Device{
		DeviceID:    "device-a",
		AccountID:   account.AccountID,
		Kind:        DeviceKindLocalInstallation,
		DisplayName: "Before",
		State:       DeviceStateActive,
		IsCurrent:   true,
		CreatedAtMS: repositoryTestTimeMS + 1,
		UpdatedAtMS: repositoryTestTimeMS + 1,
	}
	mustRepositoryWrite(t, "initial UpsertDevice", store.UpsertDevice(device))
	updatedDevice := device
	updatedDevice.DisplayName = "After"
	updatedDevice.State = DeviceStateRevoked
	updatedDevice.CreatedAtMS += 50
	updatedDevice.UpdatedAtMS += 100
	mustRepositoryWrite(t, "updated UpsertDevice", store.UpsertDevice(updatedDevice))
	updatedDevice.CreatedAtMS = device.CreatedAtMS
	gotDevice, err := store.GetDevice(device.DeviceID)
	mustRepositoryRead(t, "GetDevice", err)
	assertRepositoryEqual(t, "updated device", gotDevice, updatedDevice)

	identity := Identity{
		IdentityID:     "identity-original",
		AccountID:      account.AccountID,
		Kind:           IdentityKind("e164"),
		CanonicalValue: "+15550000001",
		RawValue:       "+1 (555) 000-0001",
		DisplayName:    "Before",
		MetadataJSON:   `{}`,
		CreatedAtMS:    repositoryTestTimeMS + 2,
		UpdatedAtMS:    repositoryTestTimeMS + 2,
	}
	mustRepositoryWrite(t, "initial UpsertIdentity", store.UpsertIdentity(identity))
	updatedIdentity := identity
	updatedIdentity.IdentityID = "identity-discarded"
	updatedIdentity.RawValue = "+1 555 000 0001"
	updatedIdentity.DisplayName = "After"
	updatedIdentity.MetadataJSON = `{"source":"sync"}`
	updatedIdentity.CreatedAtMS += 50
	updatedIdentity.UpdatedAtMS += 100
	mustRepositoryWrite(t, "deduplicating UpsertIdentity", store.UpsertIdentity(updatedIdentity))
	updatedIdentity.IdentityID = identity.IdentityID
	updatedIdentity.CreatedAtMS = identity.CreatedAtMS
	gotIdentity, err := store.GetIdentityByCanonical(
		account.AccountID,
		identity.Kind,
		identity.CanonicalValue,
	)
	mustRepositoryRead(t, "GetIdentityByCanonical", err)
	assertRepositoryEqual(t, "deduplicated identity", gotIdentity, updatedIdentity)
	assertRepositoryNotFound(t, "discarded identity ID", func() error {
		_, err := store.GetIdentity("identity-discarded")
		return err
	})
	identities, err := store.ListIdentities(account.AccountID)
	mustRepositoryRead(t, "ListIdentities", err)
	if len(identities) != 1 {
		t.Fatalf("identities after natural-key upsert = %d, want 1", len(identities))
	}

	conversation := Conversation{
		ConversationID:       "conversation-original",
		AccountID:            account.AccountID,
		RemoteConversationID: "remote-conversation",
		Kind:                 ConversationKindDirect,
		Title:                "Before",
		NotificationMode:     NotificationModeAll,
		MetadataJSON:         `{}`,
		CreatedAtMS:          repositoryTestTimeMS + 3,
		UpdatedAtMS:          repositoryTestTimeMS + 3,
	}
	mustRepositoryWrite(t, "initial UpsertConversation", store.UpsertConversation(conversation))
	updatedConversation := conversation
	updatedConversation.ConversationID = "conversation-discarded"
	updatedConversation.Title = "After"
	updatedConversation.NotificationMode = NotificationModeMentions
	updatedConversation.IsFavorite = true
	updatedConversation.ArchivedAtMS = &updatedConversation.UpdatedAtMS
	updatedConversation.TabID = "tab-work"
	updatedConversation.LastMessageAtMS = repositoryTestTimeMS + 200
	updatedConversation.CreatedAtMS += 50
	updatedConversation.UpdatedAtMS += 100
	mustRepositoryWrite(
		t,
		"deduplicating UpsertConversation",
		store.UpsertConversation(updatedConversation),
	)
	updatedConversation.ConversationID = conversation.ConversationID
	updatedConversation.CreatedAtMS = conversation.CreatedAtMS
	// Only the setters change what the person chose for the conversation.
	updatedConversation.NotificationMode = conversation.NotificationMode
	updatedConversation.IsFavorite = false
	updatedConversation.ArchivedAtMS = nil
	updatedConversation.TabID = ""
	gotConversation, err := store.GetConversation(conversation.ConversationID)
	mustRepositoryRead(t, "GetConversation", err)
	assertRepositoryEqual(t, "deduplicated conversation", gotConversation, updatedConversation)
	remoteConversation, err := store.GetConversationByRemote(
		conversation.AccountID,
		conversation.RemoteConversationID,
	)
	mustRepositoryRead(t, "GetConversationByRemote", err)
	assertRepositoryEqual(t, "remote conversation", remoteConversation, updatedConversation)
	assertRepositoryNotFound(t, "discarded conversation ID", func() error {
		_, err := store.GetConversation("conversation-discarded")
		return err
	})
	conversations, err := store.ListConversationsByRecency(account.AccountID)
	mustRepositoryRead(t, "ListConversationsByRecency", err)
	if len(conversations) != 1 {
		t.Fatalf("conversations after natural-key upsert = %d, want 1", len(conversations))
	}
}

// Two chats, so a setter that writes more than the chat it was given shows.
func TestConversationStateSettersChangeOnlyTheChatsNamed(t *testing.T) {
	store := openRepositoryTestStore(t)
	mustRepositoryWrite(t, "UpsertAccount", store.UpsertAccount(repositoryTestAccount("account-a")))
	const pastMS = int64(1_700_000_000_000) // the setters stamp the real clock
	const lastMessageMS = pastMS - 5
	chat := func(id string) Conversation {
		return Conversation{
			ConversationID: id, AccountID: "account-a", RemoteConversationID: "remote-" + id,
			Kind: ConversationKindDirect, Title: id, NotificationMode: NotificationModeAll, MetadataJSON: `{}`,
			LastMessageAtMS: lastMessageMS, CreatedAtMS: pastMS, UpdatedAtMS: pastMS,
		}
	}
	first, second := chat("first"), chat("second")
	second.LastMessageAtMS = 0 // no message yet
	mustRepositoryWrite(t, "UpsertConversation(first)", store.UpsertConversation(first))
	mustRepositoryWrite(t, "UpsertConversation(second)", store.UpsertConversation(second))
	// check compares both rows with want, taking updated_at_ms from the store
	// once it has seen that it moved as it should.
	check := func(step string) {
		t.Helper()
		for _, want := range []*Conversation{&first, &second} {
			got, err := store.GetConversation(want.ConversationID)
			mustRepositoryRead(t, step, err)
			if got.UpdatedAtMS < want.UpdatedAtMS {
				t.Fatalf("%s: updated_at_ms of %s went back from %d to %d", step, want.ConversationID, want.UpdatedAtMS, got.UpdatedAtMS)
			}
			want.UpdatedAtMS = got.UpdatedAtMS
			assertRepositoryEqual(t, step, got, *want)
		}
	}

	mustRepositoryWrite(t, "mute", store.SetConversationNotificationMode("first", NotificationModeMuted))
	first.NotificationMode = NotificationModeMuted
	check("mute first")
	if first.UpdatedAtMS == pastMS || second.UpdatedAtMS != pastMS {
		t.Fatalf("updated_at_ms = %d and %d, want only the muted chat's to move", first.UpdatedAtMS, second.UpdatedAtMS)
	}
	mustRepositoryWrite(t, "favorite", store.SetConversationFavorite("second", true))
	second.IsFavorite = true
	check("favorite second")
	// Archive keeps the time of the last message, so that a later message shows.
	archivedMS := lastMessageMS
	mustRepositoryWrite(t, "archive", store.SetConversationArchived("first", true))
	first.ArchivedAtMS = &archivedMS
	check("archive first")

	// One chat that doesn't exist leaves the others as they were.
	if err := store.SetConversationsArchived([]string{"second", "gone"}, true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("archive second and an unknown chat: error = %v, want ErrNotFound", err)
	}
	check("refused bulk archive")
	for name, err := range map[string]error{
		"mute":     store.SetConversationNotificationMode("gone", NotificationModeMuted),
		"favorite": store.SetConversationFavorite("gone", true),
		"archive":  store.SetConversationArchived("gone", true),
	} {
		if !errors.Is(err, ErrNotFound) {
			t.Fatalf("%s an unknown chat: error = %v, want ErrNotFound", name, err)
		}
	}

	beforeMS := time.Now().UnixMilli()
	mustRepositoryWrite(t, "bulk archive", store.SetConversationsArchived([]string{"first", "second"}, true))
	stored, err := store.GetConversation("second")
	mustRepositoryRead(t, "bulk archive", err)
	if stored.ArchivedAtMS == nil || *stored.ArchivedAtMS < beforeMS {
		t.Fatalf("archive time of a chat without messages is missing or before %d, the time of the call", beforeMS)
	}
	second.ArchivedAtMS = stored.ArchivedAtMS
	check("bulk archive")
	mustRepositoryWrite(t, "bulk restore", store.SetConversationsArchived([]string{"first", "second"}, false))
	first.ArchivedAtMS, second.ArchivedAtMS = nil, nil
	check("bulk restore")

	mustRepositoryWrite(t, "bulk file", store.SetConversationsTab([]string{"first", "second"}, "tab-work"))
	first.TabID, second.TabID = "tab-work", "tab-work"
	check("bulk file")
	mustRepositoryWrite(t, "archive a filed chat", store.SetConversationArchived("first", true))
	first.TabID, first.ArchivedAtMS = "", &archivedMS
	check("archive a filed chat")
	mustRepositoryWrite(t, "file an archived chat", store.SetConversationsTab([]string{"first"}, "tab-work"))
	first.TabID, first.ArchivedAtMS = "tab-work", nil
	check("file an archived chat")
	if err := store.SetConversationsTab([]string{"first", "gone"}, "tab-home"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("file first and an unknown chat: error = %v, want ErrNotFound", err)
	}
	check("refused bulk file")
	mustRepositoryWrite(t, "file second elsewhere", store.SetConversationsTab([]string{"second"}, "tab-home"))
	second.TabID = "tab-home"
	mustRepositoryWrite(t, "clear a tab", store.ClearConversationsTab("tab-work"))
	first.TabID = ""
	check("clear a tab")
	mustRepositoryWrite(t, "unmute", store.SetConversationNotificationMode("first", NotificationModeAll))
	mustRepositoryWrite(t, "unfavorite", store.SetConversationFavorite("second", false))
	first.NotificationMode, second.IsFavorite = NotificationModeAll, false
	check("unmute and unfavorite")
}

func TestIdentityLinksHaveOneOwnerAndPeopleNamesAreNotUnique(t *testing.T) {
	store := openRepositoryTestStore(t)
	account := repositoryTestAccount("account-a")
	mustRepositoryWrite(t, "UpsertAccount", store.UpsertAccount(account))
	identity := repositoryTestIdentity("identity-a", account.AccountID, "alice")
	mustRepositoryWrite(t, "UpsertIdentity", store.UpsertIdentity(identity))

	first := Person{
		PersonID:    "person-a",
		DisplayName: "Same Name",
		SortName:    "Name, Same",
		CreatedAtMS: repositoryTestTimeMS + 10,
		UpdatedAtMS: repositoryTestTimeMS + 10,
	}
	second := first
	second.PersonID = "person-b"
	second.CreatedAtMS++
	second.UpdatedAtMS++
	mustRepositoryWrite(t, "CreatePerson first", store.CreatePerson(first))
	mustRepositoryWrite(t, "CreatePerson second", store.CreatePerson(second))
	people, err := store.ListPeople()
	mustRepositoryRead(t, "ListPeople", err)
	if len(people) != 2 {
		t.Fatalf("same-name people = %d, want 2", len(people))
	}
	assertRepositoryContains(t, "same-name people", people, first)
	assertRepositoryContains(t, "same-name people", people, second)

	link := PersonIdentity{
		IdentityID: identity.IdentityID,
		PersonID:   first.PersonID,
		Provenance: IdentityProvenanceExplicit,
		Confidence: 1,
		IsPrimary:  true,
		LinkedAtMS: repositoryTestTimeMS + 20,
	}
	mustRepositoryWrite(t, "first LinkIdentityToPerson", store.LinkIdentityToPerson(link))
	secondLink := link
	secondLink.PersonID = second.PersonID
	secondLink.LinkedAtMS++
	err = store.LinkIdentityToPerson(secondLink)
	if !errors.Is(err, ErrDuplicateIdentityLink) {
		t.Fatalf("second LinkIdentityToPerson error = %v, want ErrDuplicateIdentityLink", err)
	}
	if !errors.Is(err, ErrConstraintViolation) {
		t.Fatalf("second LinkIdentityToPerson error = %v, want ErrConstraintViolation", err)
	}
	gotPerson, err := store.GetPersonForIdentity(identity.IdentityID)
	mustRepositoryRead(t, "GetPersonForIdentity", err)
	assertRepositoryEqual(t, "identity owner after rejected relink", gotPerson, first)
}

func TestListConversationsByRecencyScopesOrdersAndBreaksTies(t *testing.T) {
	store := openRepositoryTestStore(t)
	accountA := repositoryTestAccount("account-a")
	accountB := repositoryTestAccount("account-b")
	accountB.BridgeKey = "whatsapp"
	mustRepositoryWrite(t, "UpsertAccount A", store.UpsertAccount(accountA))
	mustRepositoryWrite(t, "UpsertAccount B", store.UpsertAccount(accountB))

	conversation := func(id, accountID string, recency int64) Conversation {
		return Conversation{
			ConversationID:       id,
			AccountID:            accountID,
			RemoteConversationID: "remote-" + id,
			Kind:                 ConversationKindGroup,
			Title:                id,
			NotificationMode:     NotificationModeAll,
			LastMessageAtMS:      recency,
			MetadataJSON:         `{}`,
			CreatedAtMS:          repositoryTestTimeMS,
			UpdatedAtMS:          repositoryTestTimeMS,
		}
	}
	want := []Conversation{
		conversation("conversation-tie-a", accountA.AccountID, 300),
		conversation("conversation-tie-b", accountA.AccountID, 300),
		conversation("conversation-middle", accountA.AccountID, 200),
		conversation("conversation-old", accountA.AccountID, 100),
	}
	for _, item := range []Conversation{want[2], want[1], want[3], want[0]} {
		mustRepositoryWrite(t, "UpsertConversation", store.UpsertConversation(item))
	}
	mustRepositoryWrite(
		t,
		"UpsertConversation other account",
		store.UpsertConversation(conversation("conversation-other", accountB.AccountID, 1_000)),
	)

	got, err := store.ListConversationsByRecency(accountA.AccountID)
	mustRepositoryRead(t, "ListConversationsByRecency", err)
	assertRepositoryEqual(t, "recency ordered conversations", got, want)
}

func TestListConversationsByRecencyAllAccountsMergesOrdersAndLimits(t *testing.T) {
	store := openRepositoryTestStore(t)
	accountA := repositoryTestAccount("account-a")
	accountA.BridgeKey = "google_messages"
	accountB := repositoryTestAccount("account-b")
	accountB.BridgeKey = "whatsmeow"
	mustRepositoryWrite(t, "UpsertAccount A", store.UpsertAccount(accountA))
	mustRepositoryWrite(t, "UpsertAccount B", store.UpsertAccount(accountB))

	conversation := func(id, accountID string, recency int64) Conversation {
		return Conversation{
			ConversationID:       id,
			AccountID:            accountID,
			RemoteConversationID: "remote-" + id,
			Kind:                 ConversationKindDirect,
			Title:                id,
			NotificationMode:     NotificationModeAll,
			LastMessageAtMS:      recency,
			MetadataJSON:         `{}`,
			CreatedAtMS:          repositoryTestTimeMS,
			UpdatedAtMS:          repositoryTestTimeMS,
		}
	}
	for _, item := range []Conversation{
		conversation("conversation-old-a", accountA.AccountID, 100),
		conversation("conversation-new-b", accountB.AccountID, 400),
		conversation("conversation-tie-b", accountB.AccountID, 300),
		conversation("conversation-tie-a", accountA.AccountID, 300),
		conversation("conversation-middle-a", accountA.AccountID, 200),
	} {
		mustRepositoryWrite(t, "UpsertConversation", store.UpsertConversation(item))
	}

	got, err := store.ListConversationsByRecencyAllAccounts(4)
	mustRepositoryRead(t, "ListConversationsByRecencyAllAccounts", err)
	wantIDs := []string{
		"conversation-new-b",
		"conversation-tie-a",
		"conversation-tie-b",
		"conversation-middle-a",
	}
	if len(got) != len(wantIDs) {
		t.Fatalf("cross-account conversations = %d, want %d: %+v", len(got), len(wantIDs), got)
	}
	for i, wantID := range wantIDs {
		if got[i].ConversationID != wantID {
			t.Fatalf("cross-account conversation %d = %q, want %q", i, got[i].ConversationID, wantID)
		}
	}

	empty, err := store.ListConversationsByRecencyAllAccounts(0)
	mustRepositoryRead(t, "ListConversationsByRecencyAllAccounts zero limit", err)
	if len(empty) != 0 {
		t.Fatalf("zero-limit cross-account conversations = %+v, want empty", empty)
	}
}

// A favorite stays on the list however old it is, archived or not, and appears
// once. Any other conversation past the limit stays off.
func TestListConversationsByRecencyAllAccountsKeepsOldFavorites(t *testing.T) {
	store := openRepositoryTestStore(t)
	account := repositoryTestAccount("account-a")
	mustRepositoryWrite(t, "UpsertAccount", store.UpsertAccount(account))
	archivedAtMS := repositoryTestTimeMS
	for _, item := range []struct {
		id           string
		recency      int64
		isFavorite   bool
		archivedAtMS *int64
	}{
		{"old-archived", 100, false, &archivedAtMS},
		{"old-archived-favorite", 200, true, &archivedAtMS},
		{"old-favorite", 300, true, nil},
		{"old", 400, false, nil},
		{"new", 500, false, nil},
		{"new-favorite", 600, true, nil},
	} {
		mustRepositoryWrite(t, "UpsertConversation", store.UpsertConversation(Conversation{
			ConversationID:       item.id,
			AccountID:            account.AccountID,
			RemoteConversationID: "remote-" + item.id,
			Kind:                 ConversationKindDirect,
			NotificationMode:     NotificationModeAll,
			IsFavorite:           item.isFavorite,
			ArchivedAtMS:         item.archivedAtMS,
			LastMessageAtMS:      item.recency,
			MetadataJSON:         `{}`,
			CreatedAtMS:          repositoryTestTimeMS,
			UpdatedAtMS:          repositoryTestTimeMS,
		}))
	}

	for _, tc := range []struct {
		limit int
		want  []string
	}{
		{-1, nil},
		{0, nil},
		{2, []string{"new-favorite", "new", "old-favorite", "old-archived-favorite"}},
		{6, []string{"new-favorite", "new", "old", "old-favorite", "old-archived-favorite", "old-archived"}},
	} {
		got, err := store.ListConversationsByRecencyAllAccounts(tc.limit)
		mustRepositoryRead(t, "ListConversationsByRecencyAllAccounts", err)
		if ids := conversationIDs(got); !slices.Equal(ids, tc.want) {
			t.Errorf("limit %d returned %v, want %v", tc.limit, ids, tc.want)
		}
	}
}

func TestReplaceConversationParticipantsRejectsInvalidBatchesAtomically(t *testing.T) {
	store := openRepositoryTestStore(t)
	accountA := repositoryTestAccount("account-a")
	accountB := repositoryTestAccount("account-b")
	accountB.BridgeKey = "whatsapp"
	mustRepositoryWrite(t, "UpsertAccount A", store.UpsertAccount(accountA))
	mustRepositoryWrite(t, "UpsertAccount B", store.UpsertAccount(accountB))
	priorIdentity := repositoryTestIdentity("identity-prior", accountA.AccountID, "prior")
	validIdentity := repositoryTestIdentity("identity-valid", accountA.AccountID, "valid")
	crossAccountIdentity := repositoryTestIdentity("identity-cross", accountB.AccountID, "cross")
	for _, identity := range []Identity{priorIdentity, validIdentity, crossAccountIdentity} {
		mustRepositoryWrite(t, "UpsertIdentity", store.UpsertIdentity(identity))
	}
	conversation := Conversation{
		ConversationID:       "conversation-a",
		AccountID:            accountA.AccountID,
		RemoteConversationID: "remote-a",
		Kind:                 ConversationKindDirect,
		NotificationMode:     NotificationModeAll,
		MetadataJSON:         `{}`,
		CreatedAtMS:          repositoryTestTimeMS,
		UpdatedAtMS:          repositoryTestTimeMS,
	}
	mustRepositoryWrite(t, "UpsertConversation", store.UpsertConversation(conversation))
	prior := ConversationParticipant{
		AccountID:      accountA.AccountID,
		ConversationID: conversation.ConversationID,
		IdentityID:     priorIdentity.IdentityID,
		Role:           ParticipantRoleAdmin,
		DisplayName:    "Prior participant",
		IsActive:       true,
	}
	mustRepositoryWrite(
		t,
		"initial ReplaceConversationParticipants",
		store.ReplaceConversationParticipants(conversation.ConversationID, []ConversationParticipant{prior}),
	)
	valid := ConversationParticipant{
		AccountID:      accountA.AccountID,
		ConversationID: conversation.ConversationID,
		IdentityID:     validIdentity.IdentityID,
		Role:           ParticipantRoleMember,
		DisplayName:    "Valid participant",
		IsActive:       true,
	}

	tests := []struct {
		name string
		row  ConversationParticipant
		want error
	}{
		{
			name: "cross account identity",
			row: ConversationParticipant{
				AccountID:      accountA.AccountID,
				ConversationID: conversation.ConversationID,
				IdentityID:     crossAccountIdentity.IdentityID,
				Role:           ParticipantRoleMember,
				IsActive:       true,
			},
			want: ErrCrossAccountParticipant,
		},
		{
			name: "orphan identity",
			row: ConversationParticipant{
				AccountID:      accountA.AccountID,
				ConversationID: conversation.ConversationID,
				IdentityID:     "identity-missing",
				Role:           ParticipantRoleMember,
				IsActive:       true,
			},
			want: ErrOrphanParticipantIdentity,
		},
		{
			name: "mismatched conversation",
			row: ConversationParticipant{
				AccountID:      accountA.AccountID,
				ConversationID: "conversation-other",
				IdentityID:     validIdentity.IdentityID,
				Role:           ParticipantRoleMember,
				IsActive:       true,
			},
			want: ErrInvalidConversationParticipant,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := store.ReplaceConversationParticipants(
				conversation.ConversationID,
				[]ConversationParticipant{valid, test.row},
			)
			if !errors.Is(err, test.want) {
				t.Fatalf("ReplaceConversationParticipants error = %v, want %v", err, test.want)
			}
			if !errors.Is(err, ErrInvalidConversationParticipant) {
				t.Fatalf("ReplaceConversationParticipants error = %v, want ErrInvalidConversationParticipant", err)
			}
			if !errors.Is(err, ErrConstraintViolation) {
				t.Fatalf("ReplaceConversationParticipants error = %v, want ErrConstraintViolation", err)
			}
			got, err := store.ListParticipants(conversation.ConversationID)
			mustRepositoryRead(t, "ListParticipants after rejected batch", err)
			assertRepositoryEqual(
				t,
				"participants after rejected batch",
				got,
				[]ConversationParticipant{prior},
			)
		})
	}

	mustRepositoryWrite(
		t,
		"empty ReplaceConversationParticipants",
		store.ReplaceConversationParticipants(conversation.ConversationID, nil),
	)
	got, err := store.ListParticipants(conversation.ConversationID)
	mustRepositoryRead(t, "ListParticipants after clear", err)
	if len(got) != 0 {
		t.Fatalf("participants after empty replace = %d, want 0", len(got))
	}
}

func TestRepositoryErrorsAreTyped(t *testing.T) {
	store := openRepositoryTestStore(t)
	assertRepositoryNotFound(t, "missing account", func() error {
		_, err := store.GetAccount("missing-account")
		return err
	})

	invalid := repositoryTestAccount("account-invalid")
	invalid.Mode = AccountMode("invalid")
	if err := store.UpsertAccount(invalid); !errors.Is(err, ErrConstraintViolation) {
		t.Fatalf("UpsertAccount invalid mode error = %v, want ErrConstraintViolation", err)
	}
}

func openRepositoryTestStore(t *testing.T) *Store {
	t.Helper()
	store, err := Open(filepath.Join(t.TempDir(), "store.sqlite3"))
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("Close(): %v", err)
		}
	})
	return store
}

func repositoryTestAccount(id string) Account {
	return Account{
		AccountID:   id,
		BridgeKey:   "signal",
		Mode:        AccountModeLive,
		Enabled:     true,
		ConfigJSON:  `{}`,
		CreatedAtMS: repositoryTestTimeMS,
		UpdatedAtMS: repositoryTestTimeMS,
	}
}

func repositoryTestIdentity(id, accountID, canonical string) Identity {
	return Identity{
		IdentityID:     id,
		AccountID:      accountID,
		Kind:           IdentityKind("test"),
		CanonicalValue: canonical,
		RawValue:       canonical,
		MetadataJSON:   `{}`,
		CreatedAtMS:    repositoryTestTimeMS,
		UpdatedAtMS:    repositoryTestTimeMS,
	}
}

func assertRepositoryNotFound(t *testing.T, name string, operation func() error) {
	t.Helper()
	if err := operation(); !errors.Is(err, ErrNotFound) {
		t.Fatalf("%s error = %v, want ErrNotFound", name, err)
	}
}

func mustRepositoryWrite(t *testing.T, name string, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
}

func mustRepositoryRead(t *testing.T, name string, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
}

func assertRepositoryEqual[T any](t *testing.T, name string, got, want T) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%s = %#v, want %#v", name, got, want)
	}
}

func assertRepositoryContains[T any](t *testing.T, name string, got []T, want T) {
	t.Helper()
	for _, item := range got {
		if reflect.DeepEqual(item, want) {
			return
		}
	}
	t.Fatalf("%s = %#v, does not contain %#v", name, got, want)
}

func stringPointer(value string) *string {
	return &value
}
