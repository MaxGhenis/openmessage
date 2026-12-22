package v2read

import (
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
)

// A client sends back the value it got from any of these reads, and a
// submission checks it against the single chat, so they must agree.
func TestRecipientsAreTheSameInEveryReadAndShowNoNumber(t *testing.T) {
	store, _, source := openSourceTestStore(t)
	seedSearchFixture(t, store)
	list, err := source.ListConversations(10)
	if err != nil {
		t.Fatal(err)
	}
	search, err := source.SearchConversationsByMetadata("e", 10)
	if err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]*regexp.Regexp{
		"conversation-direct": regexp.MustCompile(`^direct:[0-9a-f]{32}$`),
		"conversation-group":  regexp.MustCompile(`^group$`),
	} {
		single, err := source.GetConversation(id)
		if err != nil {
			t.Fatal(err)
		}
		if !want.MatchString(single.Recipients) {
			t.Errorf("%s: recipients = %q, want %s", id, single.Recipients, want)
		}
		for name, rows := range map[string][]*db.Conversation{"list": list, "search": search} {
			i := slices.IndexFunc(rows, func(row *db.Conversation) bool { return row.ConversationID == id })
			if i < 0 || rows[i].Recipients != single.Recipients {
				t.Errorf("%s: row %d of the %s disagrees with the single chat's %q", id, i, name, single.Recipients)
			}
		}
		const digits = "15550000001" // Alice, who is in the direct chat
		for i := range len(digits) - 3 {
			if strings.Contains(single.Recipients, digits[i:i+4]) {
				t.Errorf("%s: recipients %q show %q of the number", id, single.Recipients, digits[i:i+4])
			}
		}
	}
}

func TestRecipientsAreOnlyForGoogleChats(t *testing.T) {
	store, _, source := openSourceTestStore(t)
	for account, want := range map[string]string{"google_messages": "group", "whatsmeow": "", "signal_cli": ""} {
		seedSourceAccount(t, store, account, account)
		seedSourceConversation(t, store, sqlite.Conversation{
			ConversationID: "chat-" + account, AccountID: account, RemoteConversationID: "remote",
			Kind: sqlite.ConversationKindGroup, NotificationMode: sqlite.NotificationModeAll,
		})
		conversation, err := source.GetConversation("chat-" + account)
		if err != nil {
			t.Fatal(err)
		}
		if conversation.Recipients != want {
			t.Errorf("%s (%s): recipients = %q, want %q", account, conversation.SourcePlatform, conversation.Recipients, want)
		}
	}
}

func TestGoogleRecipientsNameTheOtherActivePeople(t *testing.T) {
	person := func(address string) participantInfo {
		return participantInfo{dto: participantDTO{Number: address}, isActive: true}
	}
	alice, bob := person("+15550000001"), person("+15550000002")
	self, left, unnamed := person("+15550009999"), person("+15550000003"), person(legacyParticipantPrefix+"chat:0")
	self.isSelf, left.isActive = true, false
	value := func(people ...participantInfo) string {
		return googleRecipients(sqlite.ConversationKindDirect, people)
	}

	both := value(alice, bob)
	if again := value(self, bob, left, alice, unnamed, bob); again != both {
		t.Errorf("same people in another order, with others who get nothing = %q, want %q", again, both)
	}
	seen := map[string]bool{"": true, "group": true, "direct": true}
	for _, people := range [][]participantInfo{{alice, bob}, {alice}, {bob}, {person("22000")}, {person("alice@example.com")}} {
		if got := value(people...); seen[got] {
			t.Errorf("%+v: value %q names other people too", people, got)
		} else {
			seen[got] = true
		}
	}
	// Older versions stored both under the digits alone.
	one, two := person("+15550000001"), person("+15550000001")
	one.raw, two.raw = "+15550000001@one.example", "+15550000001@two.example"
	if value(one) == value(two) || value(one) == value(alice) {
		t.Error("an email address that starts with a number has the value of someone else")
	}
	if got := value(self, left, unnamed); got != "direct" {
		t.Errorf("a chat with nobody to name has value %q, want direct", got)
	}
}

// The header shows this name, and Retry goes to the person the value names.
func TestAPrivateChatIsNamedAfterThePersonItReaches(t *testing.T) {
	left := participantInfo{dto: participantDTO{Name: "Alice", Number: "+15550000001"}}
	bob := participantInfo{dto: participantDTO{Name: "Bob", Number: "+15550000002"}, isActive: true}
	if got := directPeerName([]participantInfo{left, bob}); got != "Bob" {
		t.Errorf("a chat that Alice left is named %q, want Bob", got)
	}
	if got := directPeerName([]participantInfo{left}); got != "Alice" {
		t.Errorf("a chat with nobody else is named %q, want Alice", got)
	}
}
