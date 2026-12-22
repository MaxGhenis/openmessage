package v2wire

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/rand"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/quick"
	"time"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/bridgeadapters/scripted"
	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/messaging"
	"github.com/maxghenis/openmessage/internal/storage/blob"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
	"github.com/maxghenis/openmessage/internal/v2keys"
	"github.com/maxghenis/openmessage/internal/v2read"
)

// googleChat is who a Google chat is with, as the phone last said. The
// account's own number is in every chat besides these people.
type googleChat struct {
	id     string
	title  string
	group  bool
	people []string
}

// googleChatFixture is a v2 store holding Google chats a test can change.
type googleChatFixture struct {
	t        *testing.T
	store    *sqlite.Store
	messages *sqlite.MessageRepository
	outbox   *sqlite.OutboxRepository
	blobRoot string
	deps     NativeDeps
	// sameIDs gives chats their remote ID as their local ID too, as some have.
	sameIDs bool
}

func (f *googleChatFixture) remoteID(chatID string) string {
	if f.sameIDs {
		return chatID
	}
	return "remote-" + chatID
}

func newGoogleChatFixture(t *testing.T) *googleChatFixture {
	t.Helper()
	f := &googleChatFixture{t: t, store: openV2TestStore(t), blobRoot: filepath.Join(t.TempDir(), "blobs")}
	blobs, err := blob.New(f.blobRoot)
	if err != nil {
		t.Fatalf("blob.New(): %v", err)
	}
	if f.messages, err = sqlite.NewMessageRepository(f.store, time.Now); err != nil {
		t.Fatalf("NewMessageRepository(): %v", err)
	}
	if f.outbox, err = sqlite.NewOutboxRepository(f.store, time.Now); err != nil {
		t.Fatalf("NewOutboxRepository(): %v", err)
	}
	if err := f.store.UpsertAccount(sqlite.Account{
		AccountID: googleAccountID, BridgeKey: "google_messages", DisplayName: "Google Messages",
		Mode: sqlite.AccountModeLive, Enabled: true, ConfigJSON: "{}", CreatedAtMS: 1, UpdatedAtMS: 1,
	}); err != nil {
		t.Fatalf("UpsertAccount(): %v", err)
	}
	registry := submitTestRegistry{caps: map[string]bridge.CapabilitySet{
		googleAccountID: {TextSend: true, MediaSend: true, Reactions: true},
	}}
	f.deps = NativeDeps{V2: f.store, Service: newSubmitTestService(t, f.store, registry, blobs), Registry: registry}
	return f
}

// save makes the store say what chat says.
func (f *googleChatFixture) save(chat googleChat) {
	f.t.Helper()
	kind := sqlite.ConversationKindDirect
	if chat.group {
		kind = sqlite.ConversationKindGroup
	}
	if err := f.store.UpsertConversation(sqlite.Conversation{
		ConversationID: chat.id, AccountID: googleAccountID, RemoteConversationID: f.remoteID(chat.id),
		Kind: kind, Title: chat.title, NotificationMode: sqlite.NotificationModeAll,
		MetadataJSON: "{}", CreatedAtMS: 1, UpdatedAtMS: 1,
	}); err != nil {
		f.t.Fatalf("UpsertConversation(%q): %v", chat.id, err)
	}
	const self = "+15550009999"
	var participants []sqlite.ConversationParticipant
	for _, address := range append([]string{self}, chat.people...) {
		key, err := v2keys.IdentityKey(googleAccountID, "sms", address)
		if err != nil {
			f.t.Fatalf("IdentityKey(%q): %v", address, err)
		}
		if err := f.store.UpsertIdentity(sqlite.Identity{
			IdentityID: "identity-" + address, AccountID: googleAccountID, Kind: sqlite.IdentityKind(key.Kind),
			CanonicalValue: key.Canonical, RawValue: address, DisplayName: "Person " + address,
			IsSelf: address == self, MetadataJSON: "{}", CreatedAtMS: 1, UpdatedAtMS: 1,
		}); err != nil {
			f.t.Fatalf("UpsertIdentity(%q): %v", address, err)
		}
		participants = append(participants, sqlite.ConversationParticipant{
			IdentityID: "identity-" + address, Role: sqlite.ParticipantRoleMember, IsActive: true,
		})
	}
	if err := f.store.ReplaceConversationParticipants(chat.id, participants); err != nil {
		f.t.Fatalf("ReplaceConversationParticipants(%q): %v", chat.id, err)
	}
}

// receive stores a message from the chat.
func (f *googleChatFixture) receive(chatID, messageID string) {
	f.t.Helper()
	projectV2TestMessage(f.t, f.store, sqlite.Message{
		MessageID: messageID, ConversationID: chatID, AccountID: googleAccountID,
		RemoteMessageID: "remote-" + messageID, Direction: sqlite.MessageDirectionIncoming,
		Body: "hello", State: sqlite.MessageStateActive, OccurredAtMS: 1_900_000_000_000,
	})
}

// recipients is the value a client is shown with the chat.
func (f *googleChatFixture) recipients(chatID string) string {
	f.t.Helper()
	conversation, err := v2read.New(f.store).GetConversation(chatID)
	if err != nil {
		f.t.Fatalf("GetConversation(%q): %v", chatID, err)
	}
	return conversation.Recipients
}

var submissionKinds = []string{"text", "media", "reaction"}

// submit sends to the chat, or reacts to its message "message-<chat ID>".
func (f *googleChatFixture) submit(kind, chatID, key, expected string) (messaging.Submission, error) {
	switch kind {
	case "text":
		return SubmitTextV2(context.Background(), f.deps, TextInput{
			ConversationID: chatID, Body: "text " + key, IdempotencyKey: key, ExpectedRecipients: expected,
		})
	case "media":
		return SubmitMediaV2(context.Background(), f.deps, MediaInput{
			ConversationID: chatID, Content: strings.NewReader("file " + key), Filename: "photo.jpg", MIME: "image/jpeg",
			IdempotencyKey: key, ExpectedRecipients: expected,
		})
	default:
		return SubmitReactionV2(context.Background(), f.deps, ReactionInput{
			MessageID: "message-" + chatID, Emoji: "👍", IdempotencyKey: key, ExpectedRecipients: expected,
		})
	}
}

// row is the outbox row a submission stored.
func (f *googleChatFixture) row(submission messaging.Submission) sqlite.OutboxItem {
	f.t.Helper()
	item, err := f.outbox.FindByID(context.Background(), submission.OutboxID)
	if err != nil {
		f.t.Fatalf("FindByID(%q): %v", submission.OutboxID, err)
	}
	return item
}

// stored counts the chat's pending outbox rows and messages, and every stored file.
func (f *googleChatFixture) stored(chatID string) [3]int {
	f.t.Helper()
	rows, err := f.outbox.ListPending(context.Background(), sqlite.ListPendingParams{ConversationID: chatID, Limit: 1_000})
	if err != nil {
		f.t.Fatalf("ListPending(): %v", err)
	}
	messages, err := f.messages.ListMessagesByConversation(context.Background(), chatID, 0, "", 1_000)
	if err != nil {
		f.t.Fatalf("ListMessagesByConversation(): %v", err)
	}
	files := 0
	if err := filepath.WalkDir(f.blobRoot, func(_ string, entry fs.DirEntry, err error) error {
		if err == nil && !entry.IsDir() {
			files++
		}
		return err
	}); err != nil {
		f.t.Fatalf("WalkDir(): %v", err)
	}
	return [3]int{len(rows), len(messages), files}
}

// Google can turn a private chat into a group while a client still shows the
// private one (#380).
func TestSubmitV2RefusesOnceAPrivateChatBecomesAGroup(t *testing.T) {
	for _, kind := range submissionKinds {
		t.Run(kind, func(t *testing.T) {
			f := newGoogleChatFixture(t)
			chat := googleChat{id: "chat", title: "Alice", people: []string{"+15550001111"}}
			f.save(chat)
			f.receive(chat.id, "message-chat")
			shown := f.recipients(chat.id)
			first, err := f.submit(kind, chat.id, "before", shown)
			if err != nil {
				t.Fatalf("submit to the chat shown: %v", err)
			}

			chat.title, chat.group, chat.people = "Climbers", true, append(chat.people, "+15550002222")
			f.save(chat)
			before := f.stored(chat.id)
			if _, err := f.submit(kind, chat.id, "after", shown); !errors.Is(err, ErrRecipientsChanged) {
				t.Fatalf("submit with the private chat's value = %v, want ErrRecipientsChanged", err)
			}
			if after := f.stored(chat.id); after != before {
				t.Fatalf("a refused submission left rows, messages, files = %v, want %v", after, before)
			}

			repeat, err := f.submit(kind, chat.id, "before", shown)
			if err != nil || !repeat.Deduplicated || repeat.OutboxID != first.OutboxID {
				t.Fatalf("repeat of a stored submission = %+v, %v; want %q again", repeat, err, first.OutboxID)
			}
			for key, expected := range map[string]string{"no-value": "", "group-value": f.recipients(chat.id)} {
				if _, err := f.submit(kind, chat.id, key, expected); err != nil {
					t.Errorf("submit with %s %q: %v", key, expected, err)
				}
			}
		})
	}
}

func TestSubmitV2ReachesChatsWithoutAPhoneNumber(t *testing.T) {
	f := newGoogleChatFixture(t)
	for id, people := range map[string][]string{
		"short-code": {"22000"},
		"email":      {"alice@example.com"},
		"yourself":   nil,
	} {
		f.save(googleChat{id: id, people: people})
		f.receive(id, "message-"+id)
		value := f.recipients(id)
		if named := value != "direct"; value == "" || named != (len(people) > 0) {
			t.Errorf("%s: value %q for people %v", id, value, people)
		}
		for _, kind := range submissionKinds {
			if _, err := f.submit(kind, id, kind+"-"+id, value); err != nil {
				t.Errorf("%s: submit %s: %v", id, kind, err)
			}
		}
	}
}

// A client can open a private chat before the store knows who it is with. Once
// it does, the client has to read the chat again before it can send.
func TestSubmitV2GuardsAPrivateChatWhosePersonIsntKnownYet(t *testing.T) {
	f := newGoogleChatFixture(t)
	chat := googleChat{id: "chat", title: "New chat"}
	f.save(chat)
	f.receive(chat.id, "message-chat")
	shown := f.recipients(chat.id)

	chat.people = []string{"+15550001111"}
	f.save(chat)
	for _, kind := range submissionKinds {
		if _, err := f.submit(kind, chat.id, kind+"-known", shown); !errors.Is(err, ErrRecipientsChanged) {
			t.Errorf("%s once the person is known = %v, want ErrRecipientsChanged", kind, err)
		}
		if _, err := f.submit(kind, chat.id, kind+"-reread", f.recipients(chat.id)); err != nil {
			t.Errorf("%s with the value read again: %v", kind, err)
		}
	}
	chat.group, chat.people = true, []string{"+15550001111", "+15550002222"}
	f.save(chat)
	before := f.stored(chat.id)
	for _, kind := range submissionKinds {
		if _, err := f.submit(kind, chat.id, kind+"-group", shown); !errors.Is(err, ErrRecipientsChanged) {
			t.Errorf("%s once the chat is a group = %v, want ErrRecipientsChanged", kind, err)
		}
	}
	if after := f.stored(chat.id); after != before {
		t.Errorf("refused submissions left rows, messages, files = %v, want %v", after, before)
	}
}

// changingFile is a file whose chat changes while the app reads it.
type changingFile struct {
	io.Reader
	change func()
}

func (f *changingFile) Read(p []byte) (int, error) {
	if f.change != nil {
		f.change()
		f.change = nil
	}
	return f.Reader.Read(p)
}

func TestSubmitV2RefusesAChatThatChangesWhileTheFileIsRead(t *testing.T) {
	const alice, bob = "+15550001111", "+15550002222"
	group := googleChat{group: true, people: []string{alice, bob}}
	for name, tc := range map[string]struct {
		people []string
		after  googleChat
	}{
		"known person to a group":          {[]string{alice}, group},
		"known person to someone else":     {[]string{alice}, googleChat{people: []string{bob}}},
		"person not known yet, to a group": {nil, group},
		"person not known yet, to someone": {nil, googleChat{people: []string{alice}}},
	} {
		for _, sameIDs := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, same IDs %t", name, sameIDs), func(t *testing.T) {
				f := newGoogleChatFixture(t)
				f.sameIDs = sameIDs
				chat := googleChat{id: "chat", people: tc.people}
				tc.after.id = chat.id
				f.save(chat)
				_, err := SubmitMediaV2(context.Background(), f.deps, MediaInput{
					ConversationID: chat.id, Filename: "photo.jpg", MIME: "image/jpeg", IdempotencyKey: "key", ExpectedRecipients: f.recipients(chat.id),
					Content: &changingFile{Reader: strings.NewReader("file"), change: func() { f.save(tc.after) }},
				})
				if !errors.Is(err, ErrRecipientsChanged) {
					t.Fatalf("submit = %v, want ErrRecipientsChanged", err)
				}
				if stored := f.stored(chat.id); stored[0] != 0 || stored[1] != 0 {
					t.Fatalf("a refused file left %d rows and %d messages", stored[0], stored[1])
				}
			})
		}
	}
}

// The people a submission is held to are the ones its value was checked
// against, whichever way the chat changes right after they are read.
func TestSubmitV2HoldsAMessageToThePeopleItChecked(t *testing.T) {
	const alice, bob = "+15550001111", "+15550002222"
	for name, tc := range map[string]struct{ read, after []string }{
		"someone else, then Alice": {[]string{bob}, []string{alice}},
		"nobody known, then Alice": {nil, []string{alice}},
		"Alice, then someone else": {[]string{alice}, []string{bob}},
	} {
		for _, sameIDs := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, same IDs %t", name, sameIDs), func(t *testing.T) {
				f := newGoogleChatFixture(t)
				f.sameIDs = sameIDs
				f.save(googleChat{id: "chat", people: []string{alice}})
				shown := f.recipients("chat")
				f.save(googleChat{id: "chat", people: tc.read})
				afterReadingPeers = func() { f.save(googleChat{id: "chat", people: tc.after}) }
				t.Cleanup(func() { afterReadingPeers = nil })
				_, err := SubmitMediaV2(context.Background(), f.deps, MediaInput{
					ConversationID: "chat", Filename: "photo.jpg", MIME: "image/jpeg", IdempotencyKey: "key", ExpectedRecipients: shown,
					Content: &changingFile{Reader: strings.NewReader("file"), change: func() {
						f.save(googleChat{id: "chat", people: []string{bob}})
					}},
				})
				if stored := f.stored("chat"); !errors.Is(err, ErrRecipientsChanged) || stored[0] != 0 {
					t.Fatalf("a message for Alice = %v with %d rows stored in a chat with Bob, want ErrRecipientsChanged and none", err, stored[0])
				}
			})
		}
	}
}

// changingRegistry changes the chat after a submission reads it as private and
// before it reads who is in it.
type changingRegistry struct {
	bridge.Registry
	change func()
}

func (r changingRegistry) Capabilities(accountID string) bridge.CapabilitySet {
	r.change()
	return r.Registry.Capabilities(accountID)
}

// The phone can call a chat a group before it names the new person, so for a
// moment the group holds only the person the private chat was with.
func TestSubmitV2RefusesAChatThatBecomesAGroupWhileItIsRead(t *testing.T) {
	const alice, bob = "+15550001111", "+15550002222"
	for _, sameIDs := range []bool{false, true} {
		for _, kind := range submissionKinds {
			t.Run(fmt.Sprintf("%s, same IDs %t", kind, sameIDs), func(t *testing.T) {
				f := newGoogleChatFixture(t)
				f.sameIDs = sameIDs
				f.save(googleChat{id: "chat", people: []string{alice}})
				f.receive("chat", "message-chat")
				shown := f.recipients("chat")
				f.deps.Registry = changingRegistry{f.deps.Registry, func() {
					f.save(googleChat{id: "chat", group: true, people: []string{alice}})
				}}
				afterReadingPeers = func() { f.save(googleChat{id: "chat", group: true, people: []string{alice, bob}}) }
				t.Cleanup(func() { afterReadingPeers = nil })
				_, err := f.submit(kind, "chat", "key", shown)
				if stored := f.stored("chat"); !errors.Is(err, ErrRecipientsChanged) || stored[0] != 0 {
					t.Fatalf("a private message = %v with %d rows stored in a group, want ErrRecipientsChanged and none", err, stored[0])
				}
			})
		}
	}
}

// The value a client is shown must be the one a submission works out, or
// nothing could be sent to that chat.
func TestSubmitV2TakesTheValueShownWhoeverIsInTheChat(t *testing.T) {
	const self, alice, bob = "+15550009999", "+15550001111", "+15550002222"
	for name, extra := range map[string]struct {
		kind, canonical, raw string
		active               bool
	}{
		"someone who left":                      {"e164", "+15550003333", "+15550003333", false},
		"someone without an address":            {"legacy_participant", "legacy-participant:chat:0", "legacy-participant:chat:0", true},
		"an email that starts with a number":    {"e164", "+15550004444", "+15550004444@one.example", true},
		"your number, not marked as your own":   {"phone", self, self, true},
		"your number written another way, left": {"phone", self, "(555) 000-9999", false},
	} {
		for i, others := range [][]string{nil, {alice}, nil, {alice}} {
			sameIDs := i >= 2
			t.Run(fmt.Sprintf("%s and %d others, same IDs %t", name, len(others), sameIDs), func(t *testing.T) {
				f := newGoogleChatFixture(t)
				f.sameIDs = sameIDs
				f.save(googleChat{id: "chat", people: others})
				f.receive("chat", "message-chat")
				if err := f.store.UpsertIdentity(sqlite.Identity{
					IdentityID: "identity-extra", AccountID: googleAccountID, Kind: sqlite.IdentityKind(extra.kind),
					CanonicalValue: extra.canonical, RawValue: extra.raw, MetadataJSON: "{}", CreatedAtMS: 1, UpdatedAtMS: 1,
				}); err != nil {
					t.Fatal(err)
				}
				people := []sqlite.ConversationParticipant{{IdentityID: "identity-extra", Role: sqlite.ParticipantRoleMember, IsActive: extra.active}}
				for _, address := range append([]string{self}, others...) {
					people = append(people, sqlite.ConversationParticipant{IdentityID: "identity-" + address, Role: sqlite.ParticipantRoleMember, IsActive: true})
				}
				if err := f.store.ReplaceConversationParticipants("chat", people); err != nil {
					t.Fatal(err)
				}
				value := f.recipients("chat")
				for _, kind := range submissionKinds {
					if _, err := f.submit(kind, "chat", kind, value); err != nil {
						t.Fatalf("submit %s with the value shown, %q: %v", kind, value, err)
					}
				}
				for _, err := range f.lastChecks(len(submissionKinds)) {
					if err != nil {
						t.Errorf("the last check before the send = %v, want it to pass", err)
					}
				}
				if len(others) > 0 || !extra.active {
					return
				}
				// Whoever it was for, it isn't for Bob.
				waits, err := f.submit("text", "chat", "waits", value)
				if err != nil {
					t.Fatal(err)
				}
				if target, err := f.row(waits).ExpectedTarget(); err != nil || !target.NamesPeople() {
					t.Errorf("the message is held to %+v, %v; want the person it was for", target, err)
				}
				f.save(googleChat{id: "chat", people: []string{bob}})
				if rows, err := f.outbox.ListPending(context.Background(), sqlite.ListPendingParams{ConversationID: "chat", Limit: 10}); err != nil || slices.ContainsFunc(rows, func(row sqlite.PendingRow) bool {
					return row.State == sqlite.OutboxQueued
				}) {
					t.Errorf("a message still waits for a chat that is now with Bob: %+v, %v", rows, err)
				}
			})
		}
	}
}

// lastChecks takes the chat's waiting submissions through the last step before
// each is sent.
func (f *googleChatFixture) lastChecks(want int) []error {
	f.t.Helper()
	ctx := context.Background()
	leases, err := f.outbox.LeaseDue(ctx, sqlite.LeaseRequest{Owner: "test", Now: time.Now().Add(time.Second), Duration: time.Minute, Limit: 10})
	if err != nil || len(leases) != want {
		f.t.Fatalf("LeaseDue() = %d rows, %v; want %d", len(leases), err, want)
	}
	var results []error
	for _, lease := range leases {
		results = append(results, f.outbox.MarkTransportCalled(ctx, sqlite.Attempt{
			OutboxID: lease.OutboxID, LeaseToken: *lease.LeaseToken, StartedAt: time.Now(), ExpectedRemoteConversationID: f.remoteID("chat"),
		}))
	}
	return results
}

// A message can wait in the queue for the phone, and its chat can change
// meanwhile. The last step before the send checks who it was for.
func TestAWaitingSubmissionV2GoesOnlyToThePeopleItWasFor(t *testing.T) {
	const alice, bob = "+15550001111", "+15550002222"
	for _, tc := range []struct {
		name          string
		before, after googleChat
		sends         bool
	}{
		{"nothing changes", googleChat{people: []string{alice}}, googleChat{people: []string{alice}}, true},
		{"private chat becomes a group", googleChat{people: []string{alice}}, googleChat{group: true, people: []string{alice, bob}}, false},
		{"nothing changes in a chat with yourself", googleChat{}, googleChat{}, true},
		{"unknown person becomes known", googleChat{}, googleChat{people: []string{alice}}, false},
		{"chat with an unknown person becomes a group", googleChat{}, googleChat{group: true, people: []string{alice, bob}}, false},
		{"group gains a person", googleChat{group: true, people: []string{alice}}, googleChat{group: true, people: []string{alice, bob}}, true},
	} {
		for i, kind := range slices.Concat(submissionKinds, submissionKinds) {
			sameIDs := i >= len(submissionKinds)
			t.Run(fmt.Sprintf("%s/%s, same IDs %t", tc.name, kind, sameIDs), func(t *testing.T) {
				f := newGoogleChatFixture(t)
				f.sameIDs = sameIDs
				tc.before.id, tc.after.id = "chat", "chat"
				f.save(tc.before)
				f.receive("chat", "message-chat")
				if _, err := f.submit(kind, "chat", "key", f.recipients("chat")); err != nil {
					t.Fatalf("submit: %v", err)
				}
				f.save(tc.after)
				err := f.lastChecks(1)[0]
				if tc.sends && err != nil {
					t.Errorf("the last check before the send = %v, want it to pass", err)
				}
				if !tc.sends && !errors.Is(err, sqlite.ErrExpectedTargetChanged) {
					t.Errorf("the last check before the send = %v, want ErrExpectedTargetChanged", err)
				}
			})
		}
	}
}

// A message to a private chat with nobody on record isn't for whoever the chat
// gets later. The last check would refuse it, and so does replacing them.
func TestAWaitingSubmissionV2IsRefusedOnceThePersonItFoundIsReplaced(t *testing.T) {
	const alice, bob = "+15550001111", "+15550002222"
	for name, after := range map[string][]string{"someone else": {bob}, "nobody": nil} {
		for i, kind := range slices.Concat(submissionKinds, submissionKinds) {
			sameIDs := i >= len(submissionKinds)
			t.Run(fmt.Sprintf("%s/%s, same IDs %t", name, kind, sameIDs), func(t *testing.T) {
				f := newGoogleChatFixture(t)
				f.sameIDs = sameIDs
				f.save(googleChat{id: "chat"})
				f.receive("chat", "message-chat")
				submission, err := f.submit(kind, "chat", "key", f.recipients("chat"))
				if err != nil {
					t.Fatalf("submit: %v", err)
				}
				f.save(googleChat{id: "chat", people: []string{alice}})
				if state := f.row(submission).State; state != sqlite.OutboxQueued {
					t.Fatalf("once the person is known the row is %s, want it queued", state)
				}
				f.save(googleChat{id: "chat", people: after})
				if state := f.row(submission).State; state != sqlite.OutboxRejected {
					t.Errorf("once they are replaced the row is %s, want it rejected", state)
				}
				if _, err := f.deps.Service.SendAgain(context.Background(), submission.OutboxID, "again"); !errors.Is(err, messaging.ErrInvalidState) {
					t.Errorf("SendAgain() = %v, want ErrInvalidState", err)
				}
			})
		}
	}
}

// The chat can also change while the app asks the phone about it. If the phone
// doesn't answer, the message is tried again only for the same people.
func TestASubmissionV2IsTriedAgainOnlyForTheSamePeople(t *testing.T) {
	const alice, bob = "+15550001111", "+15550002222"
	for name, tc := range map[string]struct {
		before, after []string
		want          sqlite.OutboxState
	}{
		"still Alice":        {[]string{alice}, []string{alice}, sqlite.OutboxNotDispatched},
		"Alice, then Bob":    {[]string{alice}, []string{bob}, sqlite.OutboxRejected},
		"still nobody":       {nil, nil, sqlite.OutboxNotDispatched},
		"nobody, then Alice": {nil, []string{alice}, sqlite.OutboxRejected},
	} {
		for _, sameIDs := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, same IDs %t", name, sameIDs), func(t *testing.T) {
				f := newGoogleChatFixture(t)
				f.sameIDs = sameIDs
				f.save(googleChat{id: "chat", people: tc.before})
				submission, err := f.submit("text", "chat", "key", f.recipients("chat"))
				if err != nil {
					t.Fatalf("submit: %v", err)
				}
				if err := f.lastChecks(1)[0]; err != nil {
					t.Fatalf("the last check before the send: %v", err)
				}
				f.save(googleChat{id: "chat", people: tc.after})
				var checked []string
				for _, person := range tc.before {
					checked = append(checked, "identity-"+person)
				}
				if err := f.outbox.MarkCalledNotDispatchedForPeers(context.Background(), submission.OutboxID, *f.row(submission).LeaseToken,
					"transient", "no_answer", "the phone didn't answer", time.Now().Add(time.Minute),
					sqlite.ConversationKindDirect, checked); err != nil {
					t.Fatalf("MarkCalledNotDispatchedForPeers(): %v", err)
				}
				if state := f.row(submission).State; state != tc.want {
					t.Errorf("the row is %s, want %s", state, tc.want)
				}
			})
		}
	}
}

// A message that may not have arrived can be sent again by hand, but not to
// somebody the chat got since.
func TestASubmissionV2ToNobodyIsNotSentAgainToSomebody(t *testing.T) {
	f := newGoogleChatFixture(t)
	f.save(googleChat{id: "chat"})
	submission, err := f.submit("text", "chat", "key", f.recipients("chat"))
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	if err := f.lastChecks(1)[0]; err != nil {
		t.Fatalf("the last check before the send: %v", err)
	}
	if err := f.outbox.MarkUncertain(context.Background(), submission.OutboxID, *f.row(submission).LeaseToken,
		"transient", "send_text", "the phone didn't answer"); err != nil {
		t.Fatalf("MarkUncertain(): %v", err)
	}
	if _, err := f.deps.Service.SendAgain(context.Background(), submission.OutboxID, "still-nobody"); err != nil {
		t.Errorf("SendAgain() with still nobody = %v", err)
	}
	f.save(googleChat{id: "chat", people: []string{"+15550001111"}})
	if _, err := f.deps.Service.SendAgain(context.Background(), submission.OutboxID, "somebody"); !errors.Is(err, sqlite.ErrConversationIdentityConflict) {
		t.Errorf("SendAgain() once there is somebody = %v, want ErrConversationIdentityConflict", err)
	}
}

// A reply can answer your own message before Google gives that one its
// permanent ID. A chat with one ID in both stores sends the reply as it is, and
// any other waits.
func TestAReplyV2WaitsForThePermanentIDUnlessTheChatHasOneID(t *testing.T) {
	for sameIDs, want := range map[bool]int{true: 2, false: 1} {
		t.Run(fmt.Sprintf("same IDs %t", sameIDs), func(t *testing.T) {
			ctx := context.Background()
			f := newGoogleChatFixture(t)
			f.sameIDs = sameIDs
			adapter := scripted.New(googleAccountID, bridge.PlatformGoogle)
			f.deps.Registry = scriptedDispatchRegistry{adapter: adapter, caps: bridge.CapabilitySet{TextSend: true}}
			f.deps.Service = newSubmitTestService(t, f.store, f.deps.Registry, nil)
			f.save(googleChat{id: "chat", people: []string{"+15550001111"}})
			shown := f.recipients("chat")

			parent, err := f.submit("text", "chat", "parent", shown)
			if err != nil {
				t.Fatalf("submit: %v", err)
			}
			requestID := f.row(parent).TransportRequestID
			adapter.EnqueueTextResult(bridge.SendResult{RemoteMessageID: requestID, AcceptedAt: time.Now(), EchoExpected: true})
			if _, err := f.deps.Service.DispatchDue(ctx, 10); err != nil {
				t.Fatalf("DispatchDue(): %v", err)
			}
			if _, err := SubmitTextV2(ctx, f.deps, TextInput{
				ConversationID: "chat", Body: "reply", ReplyToID: parent.LocalMessageID, IdempotencyKey: "reply", ExpectedRecipients: shown,
			}); err != nil {
				t.Fatalf("submit the reply: %v", err)
			}
			adapter.EnqueueTextResult(bridge.SendResult{RemoteMessageID: "remote-reply", AcceptedAt: time.Now()})
			if _, err := f.deps.Service.DispatchDue(ctx, 10); err != nil {
				t.Fatalf("DispatchDue(): %v", err)
			}
			sent := adapter.TextRequests()
			if len(sent) != want {
				t.Fatalf("%d messages went out, want %d", len(sent), want)
			}
			if want == 2 && (sent[1].ReplyTo == nil || sent[1].ReplyTo.RemoteID != requestID) {
				t.Errorf("the reply answers %+v, want %q", sent[1].ReplyTo, requestID)
			}
		})
	}
}

// The projector gives up on a message to a person not known yet, as it does on
// one without a target. An error would make it try again without end.
func TestProjectorSkipsASubmissionToAPersonNotKnownYet(t *testing.T) {
	f := newGoogleChatFixture(t)
	f.save(googleChat{id: "chat"})
	if _, err := f.submit("text", "chat", "key", f.recipients("chat")); err != nil {
		t.Fatal(err)
	}
	rows, err := f.outbox.ListPending(context.Background(), sqlite.ListPendingParams{ConversationID: "chat", Limit: 10})
	if err != nil || len(rows) != 1 || rows[0].ExpectedTargetJSON == nil {
		t.Fatalf("ListPending() = %+v, %v; want one row with a target", rows, err)
	}
	projector := &Projector{Legacy: openLegacyTestStore(t), V2Store: f.store}
	if id, ok, err := projector.legacyConversationIDForRow(rows[0]); ok || err != nil {
		t.Errorf("legacyConversationIDForRow() = %q, %t, %v; want no chat and no error", id, ok, err)
	}
}

// A chat copied from the older store has one ID in both. If you go back to that
// store, a message you sent is copied to the chat only if it is with the same
// person.
func TestProjectorCopiesASubmissionToTheSamePerson(t *testing.T) {
	for _, tc := range []struct {
		name           string
		people         string
		group          bool
		sameIDs, other bool // whether the copy is made, by whether the chat has one ID
		waits          bool // whether a chat with two IDs is tried again
	}{
		{name: "the same person", people: `[{"name":"Alice","number":"+15550001111"}]`, sameIDs: true, other: true},
		{name: "someone else", people: `[{"name":"Bob","number":"+15550002222"}]`},
		{name: "someone else and a person without an address", people: `[{"name":"Alice","number":"","id":"42"},{"name":"Bob","number":"+15550002222"}]`},
		{name: "a group", people: `[{"name":"Alice","number":"","id":"42"}]`, group: true},
		{name: "a person without an address", people: `[{"name":"Alice","number":"","id":"42"}]`, sameIDs: true, waits: true},
		{name: "nobody", people: `[]`, sameIDs: true, waits: true},
	} {
		for _, sameIDs := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, same IDs %t", tc.name, sameIDs), func(t *testing.T) {
				f := newGoogleChatFixture(t)
				f.sameIDs = sameIDs
				f.save(googleChat{id: "chat", people: []string{"+15550001111"}})
				if _, err := f.submit("text", "chat", "key", f.recipients("chat")); err != nil {
					t.Fatal(err)
				}
				rows, err := f.outbox.ListPending(context.Background(), sqlite.ListPendingParams{ConversationID: "chat", Limit: 10})
				if err != nil || len(rows) != 1 {
					t.Fatalf("ListPending() = %+v, %v; want one row", rows, err)
				}
				legacy := openLegacyTestStore(t)
				if err := legacy.UpsertConversation(&db.Conversation{
					ConversationID: f.remoteID("chat"), SourcePlatform: "sms", IsGroup: tc.group, Participants: tc.people,
				}); err != nil {
					t.Fatal(err)
				}
				want, waits := tc.sameIDs, false
				if !sameIDs {
					want, waits = tc.other, tc.waits
				}
				projector := &Projector{Legacy: legacy, V2Store: f.store}
				id, ok, err := projector.legacyConversationIDForRow(rows[0])
				if ok != want || ok && id != f.remoteID("chat") || errors.Is(err, errProjectionTargetUnverifiable) != waits || err != nil && !waits {
					t.Errorf("legacyConversationIDForRow() = %q, %t, %v; want a copy %t, another try %t", id, ok, err, want, waits)
				}
			})
		}
	}
}

// However a chat changes after a client read it, a submission with the value
// it read is accepted exactly when the chat is still the same kind and, if it
// is private, still with the same person. A refused one stores nothing.
func TestSubmitV2AcceptsAnEarlierValueOnlyForTheSamePeople(t *testing.T) {
	f := newGoogleChatFixture(t)
	addresses := []string{"+15550001111", "+15550002222", "+15550003333", "22000", "dana@example.com"}
	chats, outcomes := 0, map[string]int{}
	property := func(seed int64) bool {
		r := rand.New(rand.NewSource(seed))
		chats++
		people := slices.Clone(addresses)
		r.Shuffle(len(people), func(i, j int) { people[i], people[j] = people[j], people[i] })
		chat := googleChat{id: fmt.Sprintf("chat-%d", chats), title: "Chat", group: r.Intn(3) == 0, people: people[:1]}
		if chat.group {
			chat.people = people[:2+r.Intn(2)]
		}
		f.sameIDs = r.Intn(2) == 0
		f.save(chat)
		f.receive(chat.id, "message-"+chat.id)
		shown, value := chat, f.recipients(chat.id)

		var steps []string
		for n := r.Intn(5); n > 0; n-- {
			// Every step replaces the slice, so shown keeps its own people.
			people := slices.Clone(chat.people)
			outsiders := slices.DeleteFunc(slices.Clone(addresses), func(address string) bool {
				return slices.Contains(people, address)
			})
			step := []string{"becomes a group", "gains a person", "loses a person", "a number changes", "renamed", "new message"}[r.Intn(6)]
			switch {
			case step == "becomes a group" && !chat.group:
				chat.group, chat.people = true, append(people, outsiders[r.Intn(len(outsiders))])
			case step == "gains a person" && chat.group && len(outsiders) > 0:
				chat.people = append(people, outsiders[r.Intn(len(outsiders))])
			case step == "loses a person" && chat.group && len(people) > 1:
				i := r.Intn(len(people))
				chat.people = slices.Delete(people, i, i+1)
			case step == "a number changes" && len(outsiders) > 0:
				people[r.Intn(len(people))] = outsiders[r.Intn(len(outsiders))]
				chat.people = people
			case step == "renamed":
				chat.title = fmt.Sprintf("Chat %d", r.Intn(100))
			case step == "new message":
				f.receive(chat.id, fmt.Sprintf("%s-new-%d", chat.id, n))
			default:
				continue
			}
			f.save(chat)
			steps = append(steps, step)
		}

		same := chat.group == shown.group && (chat.group || slices.Equal(chat.people, shown.people))
		outcomes[fmt.Sprintf("group %t, same %t", shown.group, same)]++
		kind := submissionKinds[r.Intn(len(submissionKinds))]
		before := f.stored(chat.id)
		_, err := f.submit(kind, chat.id, "key-"+chat.id, value)
		after := f.stored(chat.id)
		if same && (err != nil || after == before) {
			t.Errorf("seed %d: %+v after %v: %s = %v, want it stored", seed, shown, steps, kind, err)
			return false
		}
		if !same && (!errors.Is(err, ErrRecipientsChanged) || after != before) {
			t.Errorf("seed %d: %+v after %v: %s = %v, stored %v then %v; want it refused with nothing stored",
				seed, shown, steps, kind, err, before, after)
			return false
		}
		return true
	}
	if err := quick.Check(property, &quick.Config{MaxCount: 150, Rand: rand.New(rand.NewSource(380))}); err != nil {
		t.Fatal(err)
	}
	for _, outcome := range []string{"group false, same true", "group false, same false", "group true, same true"} {
		if outcomes[outcome] < 20 {
			t.Errorf("%q came up %d times, want at least 20: %v", outcome, outcomes[outcome], outcomes)
		}
	}
}

// A copy of a chat's people that stops partway leaves nobody, so the next one
// copies them all. Your own number becomes yours, even if it was stored before.
func TestMirrorCopiesAllOfAChatsPeopleOrNone(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v2.sqlite3")
	store, err := sqlite.Open(path)
	if err != nil {
		t.Fatalf("sqlite.Open(): %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	legacy, err := db.New(":memory:")
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	t.Cleanup(func() { _ = legacy.Close() })
	save := func(chatID, people string) {
		t.Helper()
		if err := legacy.UpsertConversation(&db.Conversation{
			ConversationID: chatID, Name: "Group", IsGroup: true, Participants: people, SourcePlatform: "sms",
		}); err != nil {
			t.Fatalf("UpsertConversation(): %v", err)
		}
	}
	people := func() []string {
		t.Helper()
		peers, err := store.ListConversationPeerIdentities(googleAccountID, "group")
		if err != nil {
			t.Fatalf("ListConversationPeerIdentities(): %v", err)
		}
		var numbers []string
		for _, peer := range peers {
			numbers = append(numbers, peer.CanonicalValue)
		}
		slices.Sort(numbers)
		return numbers
	}
	save("earlier", `[{"number":"+15550100000"}]`)
	save("group", `[]`)
	for _, chatID := range []string{"earlier", "group"} {
		if _, _, err := MirrorConversation(legacy, store, chatID); err != nil {
			t.Fatalf("MirrorConversation(%q): %v", chatID, err)
		}
	}
	save("group", `[{"number":"+15550100000","is_me":true},{"number":"+15550100001"},{"number":"+15550100002"}]`)

	other, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("sql.Open(): %v", err)
	}
	t.Cleanup(func() { _ = other.Close() })
	if _, err := other.Exec(`CREATE TRIGGER stop_partway BEFORE INSERT ON conversation_participants
		WHEN EXISTS (SELECT 1 FROM conversation_participants WHERE conversation_id = NEW.conversation_id)
		BEGIN SELECT RAISE(ABORT, 'stopped partway'); END`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}
	if _, _, err := MirrorConversation(legacy, store, "group"); err == nil || !strings.Contains(err.Error(), "stopped partway") {
		t.Fatalf("MirrorConversation() = %v, want it to stop partway", err)
	}
	if got := people(); len(got) != 0 {
		t.Fatalf("people after the copy that stopped = %q, want nobody", got)
	}
	if _, err := other.Exec(`DROP TRIGGER stop_partway`); err != nil {
		t.Fatalf("drop trigger: %v", err)
	}
	if _, _, err := MirrorConversation(legacy, store, "group"); err != nil {
		t.Fatalf("MirrorConversation(): %v", err)
	}
	if got, want := people(), []string{"+15550100001", "+15550100002"}; !slices.Equal(got, want) {
		t.Fatalf("people = %q, want %q", got, want)
	}
	self, err := store.ListSelfIdentities(googleAccountID)
	if err != nil || len(self) != 1 || self[0].CanonicalValue != "+15550100000" {
		t.Fatalf("ListSelfIdentities() = %+v, %v, want only +15550100000", self, err)
	}
}
