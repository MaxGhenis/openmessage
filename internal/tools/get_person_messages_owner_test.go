package tools

import "testing"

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
