package v2wire

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/messaging"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
	"github.com/maxghenis/openmessage/internal/v2keys"
)

func openTestV2Store(t *testing.T) *sqlite.Store {
	t.Helper()
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "store.sqlite3"))
	if err != nil {
		t.Fatalf("sqlite.Open(): %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func TestEnsureConversationCreatesAndPreservesExistingMetadata(t *testing.T) {
	store := openTestV2Store(t)

	created, err := EnsureConversation(store, ConversationSeed{
		Platform:             "sms",
		RemoteConversationID: "3105",
		Title:                "Alex Rivera",
		Participants: []ParticipantSeed{{
			Raw:  "+15555550101",
			Name: "Alex Rivera",
		}},
	})
	if err != nil {
		t.Fatalf("EnsureConversation(create): %v", err)
	}
	wantID := v2keys.DeriveID("conversation", googleAccountID, "3105")
	if created.ConversationID != wantID {
		t.Fatalf("conversation_id = %q, want %q", created.ConversationID, wantID)
	}
	if created.AccountID != googleAccountID || created.RemoteConversationID != "3105" {
		t.Fatalf("unexpected created conversation: %+v", created)
	}
	if created.Title != "Alex Rivera" || created.Kind != sqlite.ConversationKindDirect {
		t.Fatalf("unexpected title/kind: %+v", created)
	}

	peers, err := store.ListConversationPeerIdentities(googleAccountID, created.ConversationID)
	if err != nil {
		t.Fatalf("ListConversationPeerIdentities(): %v", err)
	}
	if len(peers) != 1 || peers[0].CanonicalValue != "+15555550101" {
		t.Fatalf("peers = %+v, want [+15555550101]", peers)
	}

	created.Title = "Custom Name"
	created.LastMessageAtMS = 999999
	if err := store.UpsertConversation(created); err != nil {
		t.Fatalf("UpsertConversation(update): %v", err)
	}
	if err := store.SetConversationFavorite(created.ConversationID, true); err != nil {
		t.Fatalf("SetConversationFavorite(): %v", err)
	}

	reused, err := EnsureConversation(store, ConversationSeed{
		Platform:             "sms",
		RemoteConversationID: "3105",
		Title:                "+15555550101",
		Participants: []ParticipantSeed{{
			Raw:  "+15555550101",
			Name: "+15555550101",
		}},
	})
	if err != nil {
		t.Fatalf("EnsureConversation(reuse): %v", err)
	}
	if reused.ConversationID != created.ConversationID {
		t.Fatalf("reused conversation_id = %q, want %q", reused.ConversationID, created.ConversationID)
	}
	if reused.Title != "Custom Name" || !reused.IsFavorite || reused.LastMessageAtMS != 999999 {
		t.Fatalf("existing conversation metadata was overwritten: %+v", reused)
	}
}

func TestEnsureConversationReusesMigratedCurrentLocalDevice(t *testing.T) {
	store := openTestV2Store(t)

	if err := store.UpsertAccount(sqlite.Account{
		AccountID:   googleAccountID,
		BridgeKey:   "google_messages",
		DisplayName: "Google Messages",
		Mode:        sqlite.AccountModeLive,
		Enabled:     true,
		ConfigJSON:  "{}",
		CreatedAtMS: 1000,
		UpdatedAtMS: 1000,
	}); err != nil {
		t.Fatalf("UpsertAccount(): %v", err)
	}
	migratedDeviceID := v2keys.DeriveID("device", googleAccountID, "migrated-local")
	if err := store.UpsertDevice(sqlite.Device{
		DeviceID:    migratedDeviceID,
		AccountID:   googleAccountID,
		Kind:        sqlite.DeviceKindLocalInstallation,
		DisplayName: "Migrated OpenMessage",
		State:       sqlite.DeviceStateActive,
		IsCurrent:   true,
		CreatedAtMS: 1000,
		UpdatedAtMS: 1000,
	}); err != nil {
		t.Fatalf("UpsertDevice(): %v", err)
	}

	ensured, err := EnsureConversation(store, ConversationSeed{
		Platform:             "sms",
		RemoteConversationID: "4201",
		Title:                "Jordan Lee",
		Participants:         []ParticipantSeed{{Raw: "+15555550102", Name: "Jordan Lee"}},
	})
	if err != nil {
		t.Fatalf("EnsureConversation() on migrated account: %v", err)
	}
	if ensured.RemoteConversationID != "4201" {
		t.Fatalf("remote_conversation_id = %q, want 4201", ensured.RemoteConversationID)
	}
	devices, err := store.ListDevices(googleAccountID)
	if err != nil {
		t.Fatalf("ListDevices(): %v", err)
	}
	if len(devices) != 1 || devices[0].DeviceID != migratedDeviceID {
		t.Fatalf("devices = %+v, want only migrated device %q", devices, migratedDeviceID)
	}
}

func TestEnsureConversationGoogleContradictionRejectsWithoutMutatingOrDisplacing(t *testing.T) {
	store := openTestV2Store(t)

	oldGroup, err := EnsureConversation(store, ConversationSeed{
		Platform:             "sms",
		RemoteConversationID: "77",
		Title:                "Original Group",
		IsGroup:              true,
		Participants: []ParticipantSeed{
			{Raw: "+15555550111", Name: "Alex Rivera"},
			{Raw: "+15555550112", Name: "Jordan Lee"},
		},
	})
	if err != nil {
		t.Fatalf("EnsureConversation(oldGroup): %v", err)
	}

	// Disjoint group sharing remote ID "77" must be rejected with
	// ErrConversationBindingConflict without mutating oldGroup's roster or
	// displacing its active binding out from under live ingest.
	_, err = EnsureConversation(store, ConversationSeed{
		Platform:             "sms",
		RemoteConversationID: "77",
		Title:                "Restored Group",
		IsGroup:              true,
		Participants: []ParticipantSeed{
			{Raw: "+15555550113", Name: "Casey Morgan"},
			{Raw: "+15555550114", Name: "Riley Quinn"},
		},
	})
	if !errors.Is(err, sqlite.ErrConversationBindingConflict) {
		t.Fatalf("EnsureConversation(disjoint group) err = %v, want ErrConversationBindingConflict", err)
	}

	reloadedOld, err := store.GetConversation(oldGroup.ConversationID)
	if err != nil {
		t.Fatalf("GetConversation(oldGroup): %v", err)
	}
	if reloadedOld.RemoteConversationID != "77" {
		t.Fatalf("oldGroup.RemoteConversationID = %q, want untouched 77", reloadedOld.RemoteConversationID)
	}
	oldPeers, err := store.ListConversationPeerIdentities(googleAccountID, oldGroup.ConversationID)
	if err != nil {
		t.Fatalf("ListConversationPeerIdentities(oldGroup): %v", err)
	}
	if len(oldPeers) != 2 {
		t.Fatalf("oldGroup peer count = %d, want 2 (roster polluted: %+v)", len(oldPeers), oldPeers)
	}
	for _, peer := range oldPeers {
		if peer.CanonicalValue != "+15555550111" && peer.CanonicalValue != "+15555550112" {
			t.Fatalf("oldGroup roster polluted with %q", peer.CanonicalValue)
		}
	}
}

func TestEnsureConversationGoogleEmptyExistingRosterRejectsNewPeerWrite(t *testing.T) {
	store := openTestV2Store(t)

	if err := store.UpsertAccount(sqlite.Account{
		AccountID:   googleAccountID,
		BridgeKey:   "google_messages",
		DisplayName: googleAccountID,
		Mode:        sqlite.AccountModeLive,
		Enabled:     true,
		ConfigJSON:  "{}",
		CreatedAtMS: 1000,
		UpdatedAtMS: 1000,
	}); err != nil {
		t.Fatalf("UpsertAccount(): %v", err)
	}
	emptyID := v2keys.DeriveID("conversation", googleAccountID, "88")
	if err := store.UpsertConversation(sqlite.Conversation{
		ConversationID:       emptyID,
		AccountID:            googleAccountID,
		RemoteConversationID: "88",
		Kind:                 sqlite.ConversationKindDirect,
		Title:                "Unknown Prior Thread",
		NotificationMode:     sqlite.NotificationModeAll,
		MetadataJSON:         "{}",
		CreatedAtMS:          1000,
		UpdatedAtMS:          1000,
	}); err != nil {
		t.Fatalf("UpsertConversation(): %v", err)
	}

	_, err := EnsureConversation(store, ConversationSeed{
		Platform:             "sms",
		RemoteConversationID: "88",
		Title:                "Replacement Peer",
		Participants:         []ParticipantSeed{{Raw: "+15555550118", Name: "Replacement Peer"}},
	})
	if !errors.Is(err, sqlite.ErrConversationBindingConflict) {
		t.Fatalf("err = %v, want ErrConversationBindingConflict on empty-roster existing binding", err)
	}
	peers, err := store.ListConversationPeerIdentities(googleAccountID, emptyID)
	if err != nil {
		t.Fatalf("ListConversationPeerIdentities(): %v", err)
	}
	if len(peers) != 0 {
		t.Fatalf("expected 0 peers written to empty-roster existing binding, got %+v", peers)
	}
}

const (
	emptyChatSelf  = "+15550009999"
	emptyChatAlice = "+15550001111"
	emptyChatBob   = "+15550002222"
)

// askForAlice is what starting a chat with Alice does once the phone answers.
func (f *googleChatFixture) askForAlice(change func(*ConversationSeed)) (sqlite.Conversation, error) {
	seed := ConversationSeed{
		Platform: "sms", RemoteConversationID: f.remoteID("chat"), Title: "Alice",
		Participants: []ParticipantSeed{{Raw: emptyChatSelf, IsSelf: true}, {Raw: emptyChatAlice, Name: "Alice"}},
	}
	if change != nil {
		change(&seed)
	}
	return EnsureConversation(f.store, seed)
}

func (f *googleChatFixture) receiveFrom(messageID, address string) {
	f.t.Helper()
	sender := "identity-" + address
	projectV2TestMessage(f.t, f.store, sqlite.Message{
		MessageID: messageID, ConversationID: "chat", AccountID: googleAccountID, SenderIdentityID: &sender,
		RemoteMessageID: "remote-" + messageID, Direction: sqlite.MessageDirectionIncoming,
		Body: "hello", State: sqlite.MessageStateActive, OccurredAtMS: 1_900_000_000_000,
	})
}

func (f *googleChatFixture) people() []string {
	f.t.Helper()
	peers, err := f.store.ListConversationPeerIdentities(googleAccountID, "chat")
	if err != nil {
		f.t.Fatalf("ListConversationPeerIdentities(): %v", err)
	}
	var people []string
	for _, peer := range peers {
		people = append(people, peer.CanonicalValue)
	}
	return people
}

// Google's own line can be the first message of a new chat. It names no sender,
// so the chat is stored with nobody. Once the phone names the chat's one person
// they are added, and nothing else changes.
func TestEnsureConversationGoogleAddsTheFirstPersonToAChatStoredWithNobody(t *testing.T) {
	for name, prepare := range map[string]func(*googleChatFixture){
		"no title":               func(f *googleChatFixture) { f.save(googleChat{id: "chat"}) },
		"already named for them": func(f *googleChatFixture) { f.save(googleChat{id: "chat", title: "Alice"}) },
		"an earlier text of theirs": func(f *googleChatFixture) {
			f.save(googleChat{id: "chat", people: []string{emptyChatAlice}})
			f.receiveFrom("theirs", emptyChatAlice)
			f.save(googleChat{id: "chat"})
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newGoogleChatFixture(t)
			prepare(f)
			f.receive("chat", "message-chat")
			if people := f.people(); len(people) != 0 {
				t.Fatalf("people before = %v, want nobody", people)
			}
			before, err := f.store.GetConversation("chat")
			if err != nil {
				t.Fatalf("GetConversation(): %v", err)
			}
			stored := f.stored("chat")

			got, err := f.askForAlice(nil)
			if err != nil {
				t.Fatalf("EnsureConversation(): %v", err)
			}
			if !reflect.DeepEqual(got, before) {
				t.Errorf("returned chat = %+v, want the stored one %+v", got, before)
			}
			if people := f.people(); !reflect.DeepEqual(people, []string{emptyChatAlice}) {
				t.Errorf("people = %v, want only Alice", people)
			}
			if after, err := f.store.GetConversation("chat"); err != nil || !reflect.DeepEqual(after, before) {
				t.Errorf("chat after = %+v, %v; want it unchanged from %+v", after, err, before)
			}
			if after := f.stored("chat"); after != stored {
				t.Errorf("rows, messages, files = %v, want %v", after, stored)
			}
			if _, err := f.submit("text", "chat", "key", f.recipients("chat")); err != nil {
				t.Fatalf("submit to the chat: %v", err)
			}
			if err := f.lastChecks(1)[0]; err != nil {
				t.Errorf("the last check before the send = %v, want it to pass", err)
			}
		})
	}
}

// Anything that leaves a doubt about whose chat it is stays a conflict, and
// nobody is added.
func TestEnsureConversationGoogleKeepsTheConflictWhenTheChatMayBeSomebodyElses(t *testing.T) {
	stored := func(chat googleChat) func(*googleChatFixture) {
		chat.id = "chat"
		return func(f *googleChatFixture) { f.save(chat) }
	}
	type testCase struct {
		prepare func(*googleChatFixture)
		change  func(*ConversationSeed)
	}
	cases := map[string]testCase{
		"another title":                  {prepare: stored(googleChat{title: "Bob"})},
		"a group here":                   {prepare: stored(googleChat{group: true})},
		"a group on the phone":           {prepare: stored(googleChat{}), change: func(s *ConversationSeed) { s.IsGroup = true }},
		"a person the phone didn't name": {prepare: stored(googleChat{}), change: func(s *ConversationSeed) { s.RosterIncomplete = true }},
		"somebody the app can't read":    {prepare: stored(googleChat{}), change: func(s *ConversationSeed) { s.Participants = append(s.Participants, ParticipantSeed{Raw: " "}) }},
		"somebody without an address":    {prepare: stored(googleChat{}), change: func(s *ConversationSeed) { s.PeerWithoutAddress = true }},
		"somebody who left": {prepare: func(f *googleChatFixture) {
			f.save(googleChat{id: "chat", people: []string{emptyChatAlice}})
			if err := f.store.ReplaceConversationParticipants("chat", []sqlite.ConversationParticipant{
				{IdentityID: "identity-" + emptyChatSelf, Role: sqlite.ParticipantRoleMember, IsActive: true},
				{IdentityID: "identity-" + emptyChatAlice, Role: sqlite.ParticipantRoleMember, IsActive: false},
			}); err != nil {
				f.t.Fatalf("ReplaceConversationParticipants(): %v", err)
			}
		}},
		"two people": {prepare: stored(googleChat{}), change: func(s *ConversationSeed) { s.Participants = append(s.Participants, ParticipantSeed{Raw: emptyChatBob}) }},
		"an earlier text of somebody else's": {prepare: func(f *googleChatFixture) {
			f.save(googleChat{id: "chat", people: []string{emptyChatBob}})
			f.receiveFrom("theirs", emptyChatBob)
			f.save(googleChat{id: "chat"})
		}},
	}
	for _, kind := range submissionKinds {
		cases["a waiting "+kind+" for nobody in particular"] = testCase{prepare: func(f *googleChatFixture) {
			f.save(googleChat{id: "chat"})
			f.receive("chat", "message-chat")
			if _, err := f.submit(kind, "chat", "key", ""); err != nil {
				f.t.Fatalf("submit: %v", err)
			}
		}}
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := newGoogleChatFixture(t)
			tc.prepare(f)
			if _, err := f.askForAlice(tc.change); !errors.Is(err, sqlite.ErrConversationBindingConflict) {
				t.Errorf("EnsureConversation() = %v, want ErrConversationBindingConflict", err)
			}
			if people := f.people(); len(people) != 0 {
				t.Errorf("people = %v, want nobody", people)
			}
		})
	}
}

// However a send that doesn't say who it is for ended up, adding the chat's first
// person never lets it go out, by itself or by hand. Either nobody is added, or
// the send can only be written again.
func TestEnsureConversationGoogleSendsNothingWrittenBeforeTheFirstPerson(t *testing.T) {
	ctx := context.Background()
	type outcome struct {
		name  string
		added bool
		end   func(*googleChatFixture, messaging.Submission) error
	}
	token := func(f *googleChatFixture, s messaging.Submission) string { return *f.row(s).LeaseToken }
	outcomes := []outcome{
		{"about to go out", false, func(*googleChatFixture, messaging.Submission) error { return nil }},
		{"to be tried again", false, func(f *googleChatFixture, s messaging.Submission) error {
			return f.outbox.MarkCalledNotDispatched(ctx, s.OutboxID, token(f, s), "transient", "send_text", "no answer", time.Now().Add(time.Hour))
		}},
		{"may have gone out", false, func(f *googleChatFixture, s messaging.Submission) error {
			return f.outbox.MarkUncertain(ctx, s.OutboxID, token(f, s), "transient", "send_text", "no answer")
		}},
		{"sent", true, func(f *googleChatFixture, s messaging.Submission) error {
			return f.outbox.ConfirmWithoutResult(ctx, s.OutboxID, token(f, s))
		}},
		{"sent, not stored", true, func(f *googleChatFixture, s messaging.Submission) error {
			return f.outbox.MarkStoreFailed(ctx, s.OutboxID, token(f, s), "remote-result", "disk full")
		}},
		{"canceled", true, func(f *googleChatFixture, s messaging.Submission) error {
			if err := f.outbox.MarkCalledNotDispatched(ctx, s.OutboxID, token(f, s), "transient", "send_text", "no answer", time.Now().Add(time.Hour)); err != nil {
				return err
			}
			return f.outbox.Cancel(ctx, s.OutboxID)
		}},
	}
	for _, class := range []bridge.FailureClass{
		bridge.FailureTransient, bridge.FailureRateLimited, bridge.FailureCredentialsExpired, bridge.FailureUnpaired,
		bridge.FailureReauthRequired, bridge.FailureUpgradeRequired, bridge.FailureMisconfigured, bridge.FailureUnsupported,
		bridge.FailureRecipientMismatch,
	} {
		codes := []string{"send_text"}
		if class == bridge.FailureRecipientMismatch {
			codes = []string{"google_roster_changed", "google_missing_peer_roster", "send_text", "send_media", "another_code"}
		}
		for _, code := range codes {
			added := class == bridge.FailureRecipientMismatch && code != "another_code"
			outcomes = append(outcomes, outcome{fmt.Sprintf("refused, %s, %s", class, code), added, func(f *googleChatFixture, s messaging.Submission) error {
				return f.outbox.Reject(ctx, s.OutboxID, token(f, s), string(class), code, "refused")
			}})
		}
	}
	for _, kind := range submissionKinds {
		for _, tc := range outcomes {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				f := newGoogleChatFixture(t)
				f.save(googleChat{id: "chat"})
				f.receive("chat", "message-chat")
				submission, err := f.submit(kind, "chat", "key", "")
				if err != nil {
					t.Fatalf("submit: %v", err)
				}
				if f.row(submission).ExpectedTargetJSON != nil {
					t.Fatal("the send says who it is for, want one that doesn't")
				}
				if err := f.lastChecks(1)[0]; err != nil {
					t.Fatalf("the last check before the send: %v", err)
				}
				if err := tc.end(f, submission); err != nil {
					t.Fatalf("end the send: %v", err)
				}
				ended := f.row(submission).State
				_, err = f.askForAlice(nil)
				if !tc.added {
					if !errors.Is(err, sqlite.ErrConversationBindingConflict) {
						t.Errorf("EnsureConversation() = %v, want ErrConversationBindingConflict", err)
					}
					if people := f.people(); len(people) != 0 {
						t.Errorf("people = %v, want nobody", people)
					}
					return
				}
				if err != nil {
					t.Fatalf("EnsureConversation(): %v", err)
				}
				if people := f.people(); !reflect.DeepEqual(people, []string{emptyChatAlice}) {
					t.Fatalf("people = %v, want only Alice", people)
				}
				stored := f.stored("chat")
				if _, err := f.deps.Service.Retry(ctx, submission.OutboxID); err == nil {
					t.Error("Retry() = nil, want it refused")
				}
				if _, err := f.deps.Service.SendAgain(ctx, submission.OutboxID, "again"); !errors.Is(err, messaging.ErrInvalidState) {
					t.Errorf("SendAgain() = %v, want ErrInvalidState", err)
				}
				if state := f.row(submission).State; state != ended {
					t.Errorf("the send is %s, want it still %s", state, ended)
				}
				if after := f.stored("chat"); after != stored {
					t.Errorf("rows, messages, files = %v, want %v", after, stored)
				}
			})
		}
	}
	mismatch, signedOut := string(bridge.FailureRecipientMismatch), string(bridge.FailureCredentialsExpired)
	for _, classes := range [][]string{{mismatch, signedOut}, {signedOut, mismatch}} {
		t.Run("two refused, "+strings.Join(classes, " then "), func(t *testing.T) {
			f := newGoogleChatFixture(t)
			f.save(googleChat{id: "chat"})
			for _, class := range classes {
				submission, err := f.submit("text", "chat", class, "")
				if err != nil {
					t.Fatalf("submit: %v", err)
				}
				if err := f.lastChecks(1)[0]; err != nil {
					t.Fatalf("the last check before the send: %v", err)
				}
				if err := f.outbox.Reject(ctx, submission.OutboxID, token(f, submission), class, "send_text", "refused"); err != nil {
					t.Fatalf("Reject(): %v", err)
				}
			}
			if _, err := f.askForAlice(nil); !errors.Is(err, sqlite.ErrConversationBindingConflict) {
				t.Errorf("EnsureConversation() = %v, want ErrConversationBindingConflict", err)
			}
			if people := f.people(); len(people) != 0 {
				t.Errorf("people = %v, want nobody", people)
			}
		})
	}
	for _, kind := range submissionKinds {
		t.Run("a waiting "+kind+" for nobody", func(t *testing.T) {
			f := newGoogleChatFixture(t)
			f.save(googleChat{id: "chat"})
			f.receive("chat", "message-chat")
			if _, err := f.submit(kind, "chat", "key", f.recipients("chat")); err != nil {
				t.Fatalf("submit: %v", err)
			}
			if _, err := f.askForAlice(nil); err != nil {
				t.Fatalf("EnsureConversation(): %v", err)
			}
			if err := f.lastChecks(1)[0]; !errors.Is(err, sqlite.ErrExpectedTargetChanged) {
				t.Errorf("the last check before the send = %v, want ErrExpectedTargetChanged", err)
			}
		})
	}
}

func TestEnsureConversationGooglePreservesActiveSameRosterAndOnlyRebindsDisplaced(t *testing.T) {
	store := openTestV2Store(t)

	// Active thread 2655 for +15555550101 (e.g. SMS).
	activeSMS, err := EnsureConversation(store, ConversationSeed{
		Platform:             "sms",
		RemoteConversationID: "2655",
		Title:                "Alex Rivera SMS",
		Participants:         []ParticipantSeed{{Raw: "+15555550101", Name: "Alex Rivera"}},
	})
	if err != nil {
		t.Fatalf("EnsureConversation(activeSMS): %v", err)
	}

	// Ensuring a distinct active wire ID 2656 for the same peer (e.g. RCS) must
	// NOT steal activeSMS's binding.
	activeRCS, err := EnsureConversation(store, ConversationSeed{
		Platform:             "sms",
		RemoteConversationID: "2656",
		Title:                "Alex Rivera RCS",
		Participants:         []ParticipantSeed{{Raw: "+15555550101", Name: "Alex Rivera"}},
	})
	if err != nil {
		t.Fatalf("EnsureConversation(activeRCS): %v", err)
	}
	if activeRCS.ConversationID == activeSMS.ConversationID {
		t.Fatalf("second active wire ID stole existing active thread %q", activeSMS.ConversationID)
	}
	reloadedSMS, err := store.GetConversation(activeSMS.ConversationID)
	if err != nil {
		t.Fatalf("GetConversation(activeSMS): %v", err)
	}
	if reloadedSMS.RemoteConversationID != "2655" {
		t.Fatalf("activeSMS binding changed to %q, want 2655", reloadedSMS.RemoteConversationID)
	}

	// Displacing a thread explicitly makes it eligible for roster rebind.
	if _, err := store.DisplaceConversationRemoteID(googleAccountID, "2655", 2000); err != nil {
		t.Fatalf("DisplaceConversationRemoteID(): %v", err)
	}
	rebound, err := EnsureConversation(store, ConversationSeed{
		Platform:             "sms",
		RemoteConversationID: "2657",
		Title:                "+15555550101",
		Participants:         []ParticipantSeed{{Raw: "+15555550101", Name: "+15555550101"}},
	})
	if err != nil {
		t.Fatalf("EnsureConversation(rebind displaced): %v", err)
	}
	if rebound.ConversationID != activeSMS.ConversationID || rebound.RemoteConversationID != "2657" {
		t.Fatalf("rebound = (%q, %q), want (%q, 2657)", rebound.ConversationID, rebound.RemoteConversationID, activeSMS.ConversationID)
	}
}

func TestEnsureConversationStepsPastPrimaryKeyCollisionDeterministicID(t *testing.T) {
	store := openTestV2Store(t)

	collidingID := v2keys.DeriveID("conversation", googleAccountID, "42")
	if err := store.UpsertAccount(sqlite.Account{
		AccountID:   googleAccountID,
		BridgeKey:   "google_messages",
		DisplayName: googleAccountID,
		Mode:        sqlite.AccountModeLive,
		Enabled:     true,
		ConfigJSON:  "{}",
		CreatedAtMS: 1000,
		UpdatedAtMS: 1000,
	}); err != nil {
		t.Fatalf("UpsertAccount(): %v", err)
	}
	if err := store.UpsertConversation(sqlite.Conversation{
		ConversationID:       collidingID,
		AccountID:            googleAccountID,
		RemoteConversationID: sqlite.DisplacedRemoteIDPrefix + "42:" + collidingID,
		Kind:                 sqlite.ConversationKindDirect,
		Title:                "Former Holder",
		NotificationMode:     sqlite.NotificationModeAll,
		MetadataJSON:         "{}",
		CreatedAtMS:          1000,
		UpdatedAtMS:          1000,
	}); err != nil {
		t.Fatalf("seed displaced conversation: %v", err)
	}

	ensured, err := EnsureConversation(store, ConversationSeed{
		Platform:             "sms",
		RemoteConversationID: "42",
		Title:                "New Holder",
		Participants:         []ParticipantSeed{{Raw: "+15555550115", Name: "New Holder"}},
	})
	if err != nil {
		t.Fatalf("EnsureConversation(): %v", err)
	}
	wantDeterministic := v2keys.DeriveID("conversation", googleAccountID, "42\x1frebind\x1f1")
	if ensured.ConversationID != wantDeterministic {
		t.Fatalf("conversation_id = %q, want deterministic collision ID %q", ensured.ConversationID, wantDeterministic)
	}
	if len(ensured.ConversationID) != 32 {
		t.Fatalf("conversation_id length = %d, want 32-hex", len(ensured.ConversationID))
	}
	if ensured.RemoteConversationID != "42" {
		t.Fatalf("remote_conversation_id = %q, want 42", ensured.RemoteConversationID)
	}
}

func TestEnsureConversationConcurrentCreationIsAtomic(t *testing.T) {
	store := openTestV2Store(t)

	const workers = 8
	var wg sync.WaitGroup
	ids := make([]string, workers)
	errs := make([]error, workers)
	start := make(chan struct{})
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			conv, err := EnsureConversation(store, ConversationSeed{
				Platform:             "whatsapp",
				RemoteConversationID: "whatsapp:15555550109@s.whatsapp.net",
				Title:                "Concurrent Peer",
				Participants:         []ParticipantSeed{{Raw: "15555550109@s.whatsapp.net", Name: "Concurrent Peer"}},
			})
			ids[idx] = conv.ConversationID
			errs[idx] = err
		}(i)
	}
	close(start)
	wg.Wait()

	wantID := v2keys.DeriveID("conversation", whatsappAccountID, "whatsapp:15555550109@s.whatsapp.net")
	for i := 0; i < workers; i++ {
		if errs[i] != nil {
			t.Fatalf("worker %d err = %v", i, errs[i])
		}
		if ids[i] != wantID {
			t.Fatalf("worker %d id = %q, want %q", i, ids[i], wantID)
		}
	}
}

func TestEnsureConversationWhatsAppNormalizesPhoneAndAgentJIDToE164AndPreservesLID(t *testing.T) {
	store := openTestV2Store(t)

	phoneConv, err := EnsureConversation(store, ConversationSeed{
		Platform:             "whatsapp",
		RemoteConversationID: "whatsapp:15555550105@s.whatsapp.net",
		Title:                "Alex Rivera",
		Participants:         []ParticipantSeed{{Raw: "15555550105.0:2@s.whatsapp.net", Name: "Alex Rivera"}},
	})
	if err != nil {
		t.Fatalf("EnsureConversation(whatsapp phone): %v", err)
	}
	phonePeers, err := store.ListConversationPeerIdentities(whatsappAccountID, phoneConv.ConversationID)
	if err != nil {
		t.Fatalf("ListConversationPeerIdentities(phone): %v", err)
	}
	if len(phonePeers) != 1 || phonePeers[0].Kind != sqlite.IdentityKind("e164") || phonePeers[0].CanonicalValue != "+15555550105" {
		t.Fatalf("whatsapp phone peers = %+v, want e164 +15555550105", phonePeers)
	}

	lidConv, err := EnsureConversation(store, ConversationSeed{
		Platform:             "whatsapp",
		RemoteConversationID: "whatsapp:999000111@lid",
		Title:                "LID Contact",
		Participants:         []ParticipantSeed{{Raw: "999000111.0:4@lid", Name: "LID Contact"}},
	})
	if err != nil {
		t.Fatalf("EnsureConversation(whatsapp lid): %v", err)
	}
	lidPeers, err := store.ListConversationPeerIdentities(whatsappAccountID, lidConv.ConversationID)
	if err != nil {
		t.Fatalf("ListConversationPeerIdentities(lid): %v", err)
	}
	if len(lidPeers) != 1 || lidPeers[0].Kind != sqlite.IdentityKind("jid") || lidPeers[0].CanonicalValue != "999000111@lid" {
		t.Fatalf("whatsapp lid peers = %+v, want jid 999000111@lid", lidPeers)
	}
	if got := NormalizeWhatsAppSeedPeer("15555550105@S.WHATSAPP.NET"); got != "+15555550105" {
		t.Fatalf("NormalizeWhatsAppSeedPeer(uppercase) = %q, want +15555550105", got)
	}
}

func TestEnsureConversationIncompleteGroupRosterNeverReusesDisplacedGroup(t *testing.T) {
	store := openTestV2Store(t)

	// Seed a 2-member group [A, B], then displace its wire ID.
	orig, err := EnsureConversation(store, ConversationSeed{
		Platform:             "sms",
		RemoteConversationID: "grp-ab",
		Title:                "AB Group",
		IsGroup:              true,
		Participants: []ParticipantSeed{
			{Raw: "+15555550101", Name: "Alice"},
			{Raw: "+15555550102", Name: "Bob"},
		},
	})
	if err != nil {
		t.Fatalf("EnsureConversation(orig): %v", err)
	}
	if _, err := store.DisplaceConversationRemoteID(googleAccountID, "grp-ab", 2000); err != nil {
		t.Fatalf("DisplaceConversationRemoteID(): %v", err)
	}

	// Now ensure a new 3-member group [A, B, C] whose 3rd member C was dropped
	// as local-format, leaving partial verified roster [A, B] + RosterIncomplete=true.
	// It must NOT steal the displaced [A, B] row (and any queued sends on it).
	larger, err := EnsureConversation(store, ConversationSeed{
		Platform:             "sms",
		RemoteConversationID: "grp-abc",
		Title:                "ABC Group",
		IsGroup:              true,
		RosterIncomplete:     true,
		Participants: []ParticipantSeed{
			{Raw: "+15555550101", Name: "Alice"},
			{Raw: "+15555550102", Name: "Bob"},
		},
	})
	if err != nil {
		t.Fatalf("EnsureConversation(larger partial): %v", err)
	}
	if larger.ConversationID == orig.ConversationID {
		t.Fatalf("partial group roster hijacked displaced group %q instead of creating a fresh conversation", orig.ConversationID)
	}
	// Even a complete verified group roster [A, B] (RosterIncomplete=false)
	// must NEVER reuse a displaced group row in EnsureConversation — live ingest
	// owns group rebinding from full protobuf history so omitted snapshot
	// members can never steer queued sends onto a different group.
	completeGroup, err := EnsureConversation(store, ConversationSeed{
		Platform:             "sms",
		RemoteConversationID: "grp-ab-replacement",
		Title:                "AB Replacement",
		IsGroup:              true,
		RosterIncomplete:     false,
		Participants: []ParticipantSeed{
			{Raw: "+15555550101", Name: "Alice"},
			{Raw: "+15555550102", Name: "Bob"},
		},
	})
	if err != nil {
		t.Fatalf("EnsureConversation(completeGroup): %v", err)
	}
	if completeGroup.ConversationID == orig.ConversationID {
		t.Fatalf("complete group seed hijacked displaced group %q instead of creating a fresh conversation", orig.ConversationID)
	}
	stillDisplaced, err := store.GetConversation(orig.ConversationID)
	if err != nil {
		t.Fatalf("GetConversation(orig): %v", err)
	}
	if !strings.HasPrefix(stillDisplaced.RemoteConversationID, sqlite.DisplacedRemoteIDPrefix) {
		t.Fatalf("orig remote ID = %q, want still displaced", stillDisplaced.RemoteConversationID)
	}

	// An existing live [A, B] group must reject a superset [A, B, C] seed with
	// ErrConversationBindingConflict rather than silently reusing the stale [A, B] row.
	liveAB, err := EnsureConversation(store, ConversationSeed{
		Platform:             "sms",
		RemoteConversationID: "grp-live-ab",
		Title:                "Live AB",
		IsGroup:              true,
		Participants: []ParticipantSeed{
			{Raw: "+15555550101", Name: "Alice"},
			{Raw: "+15555550102", Name: "Bob"},
		},
	})
	if err != nil {
		t.Fatalf("EnsureConversation(liveAB): %v", err)
	}
	if _, err := EnsureConversation(store, ConversationSeed{
		Platform:             "sms",
		RemoteConversationID: "grp-live-ab",
		Title:                "Live ABC",
		IsGroup:              true,
		Participants: []ParticipantSeed{
			{Raw: "+15555550101", Name: "Alice"},
			{Raw: "+15555550102", Name: "Bob"},
			{Raw: "+15555550106", Name: "Carol"},
		},
	}); !errors.Is(err, sqlite.ErrConversationBindingConflict) {
		t.Fatalf("EnsureConversation(superset on existing AB group) err = %v, want ErrConversationBindingConflict (liveAB=%q)", err, liveAB.ConversationID)
	}
}

func TestEnsureConversationRollsBackCompletelyOnParticipantWriteFailure(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "rollback.sqlite3")
	store, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("sqlite.Open(): %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	// Inject a trigger that aborts participant insertion AFTER account, device,
	// identity, and conversation inserts have already executed inside the tx.
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open(): %v", err)
	}
	t.Cleanup(func() { _ = rawDB.Close() })
	if _, err := rawDB.Exec(`
		CREATE TRIGGER fail_participant_insert
		BEFORE INSERT ON conversation_participants
		BEGIN
			SELECT RAISE(ABORT, 'injected participant failure');
		END;
	`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}

	_, err = EnsureConversationContext(context.Background(), store, ConversationSeed{
		Platform:             "sms",
		RemoteConversationID: "999",
		Title:                "Rollback Test",
		Participants:         []ParticipantSeed{{Raw: "+15555550119", Name: "Rollback Test"}},
	})
	if err == nil {
		t.Fatal("expected error from injected participant insert failure")
	}

	// Verify full rollback: no partial conversation, identity, or account rows.
	if _, err := store.GetConversationByRemote(googleAccountID, "999"); !errors.Is(err, sqlite.ErrNotFound) {
		t.Fatalf("expected rolled-back conversation, got err=%v", err)
	}
	if _, err := store.GetAccount(googleAccountID); !errors.Is(err, sqlite.ErrNotFound) {
		t.Fatalf("expected rolled-back account, got err=%v", err)
	}
}

func TestEnsureConversationValidation(t *testing.T) {
	store := openTestV2Store(t)

	if _, err := EnsureConversation(nil, ConversationSeed{Platform: "sms", RemoteConversationID: "1"}); err == nil {
		t.Fatal("expected error for nil store")
	}
	if _, err := EnsureConversation(store, ConversationSeed{Platform: "sms", RemoteConversationID: "   "}); err == nil {
		t.Fatal("expected error for empty remote conversation ID")
	}
	if _, err := EnsureConversation(store, ConversationSeed{Platform: "sms", RemoteConversationID: "100"}); err == nil {
		t.Fatal("expected error when Google conversation has no verified peer participants")
	}
	if _, err := EnsureConversation(store, ConversationSeed{Platform: "telegram", RemoteConversationID: "1"}); !errors.Is(err, ErrPlatformNotSendable) {
		t.Fatalf("err = %v, want ErrPlatformNotSendable", err)
	}
}
