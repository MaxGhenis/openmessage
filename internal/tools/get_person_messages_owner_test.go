package tools

import (
	"testing"

	"github.com/maxghenis/openmessage/internal/db"
)

func TestParticipantsMatchSkipsTheOwner(t *testing.T) {
	const (
		alice = `{"name":"Alice Example","number":"+15550000001"}`
		owner = `{"name":"Sam Owner","number":"+15550009999","is_me":true}`
		camel = `{"name":"Sam Owner","number":"+15550009999","isMe":true}`
		other = `{"name":"Sam Friend","number":"+15550000002"}`
	)
	for _, tc := range []struct {
		name, participants, query string
		want                      bool
	}{
		{"another person's name", "[" + owner + "," + alice + "]", "alice", true},
		{"another person's number", "[" + owner + "," + alice + "]", "5550000001", true},
		{"nobody by that name", "[" + owner + "," + alice + "]", "bob", false},
		{"the owner's name", "[" + owner + "," + alice + "]", "sam", false},
		{"the owner's number", "[" + alice + "," + owner + "]", "5550009999", false},
		{"the owner marked the other way", "[" + camel + "," + alice + "]", "sam", false},
		{"somebody with the owner's first name", "[" + owner + "," + other + "]", "sam", true},
		{"a chat with only the owner", "[" + owner + "]", "sam", true},
		{"a field name", "[" + alice + "]", "number", false},
		{"text that isn't a list", "Alice Example", "alice", true},
		{"nobody stored", "[]", "alice", false},
	} {
		if got := participantsMatch(tc.participants, tc.query); got != tc.want {
			t.Errorf("%s: participantsMatch(%s, %q) = %t, want %t", tc.name, tc.participants, tc.query, got, tc.want)
		}
	}
}

// The lookup behind the person tools leaves out a chat that only the owner's
// name matches, and keeps one with somebody else of that name.
func TestFindPersonConversationsSkipsTheOwner(t *testing.T) {
	a := testApp(t)
	const owner = `{"name":"Sam Owner","number":"+15550009999","is_me":true}`
	for id, other := range map[string]string{
		"with-alice": `{"name":"Alice Example","number":"+15550000001"}`,
		"with-sam":   `{"name":"Sam Friend","number":"+15550000002"}`,
	} {
		if err := a.Store.UpsertConversation(&db.Conversation{
			ConversationID: id,
			Participants:   "[" + owner + "," + other + "]",
			LastMessageTS:  1,
			SourcePlatform: "sms",
		}); err != nil {
			t.Fatal(err)
		}
	}
	got, err := findPersonConversationsForName(a.Store, nil, "sam", true)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ConversationID != "with-sam" {
		t.Fatalf("found %d chats (%+v), want only with-sam", len(got), got)
	}
}
