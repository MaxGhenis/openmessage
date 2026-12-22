package v2read

import (
	"encoding/json"
	"fmt"
	"maps"
	"testing"

	"github.com/maxghenis/openmessage/internal/storage/sqlite"
)

// The Mac app notifies when this time goes up, so your own send must not move
// it, and a message that arrives after a later send must. A 0 tells it that
// nobody has written lately, and a missing time that the store can't say. The
// app reads the JSON name.
func TestTheListSaysWhenAMessageLastCameIn(t *testing.T) {
	store, messages, source := openSourceTestStore(t)
	seedSourceAccount(t, store, "account", "signal_cli")

	const (
		in  = sqlite.MessageDirectionIncoming
		out = sqlite.MessageDirectionOutgoing
	)
	arrive := func(chat string, direction sqlite.MessageDirection, atMS int64) {
		t.Helper()
		id := fmt.Sprintf("%s %s %d", chat, direction, atMS)
		importSourceMessage(t, messages, sqlite.Message{
			MessageID: id, RemoteMessageID: id, ConversationID: chat, AccountID: "account",
			Direction: direction, Body: "hello", State: sqlite.MessageStateActive, OccurredAtMS: atMS,
		})
		if err := store.BumpConversationRecency(chat, atMS); err != nil {
			t.Fatal(err)
		}
	}
	for _, chat := range []string{"answered", "only you", "many of yours"} {
		seedSourceConversation(t, store, sqlite.Conversation{
			ConversationID: chat, AccountID: "account", RemoteConversationID: "remote " + chat,
			Kind: sqlite.ConversationKindGroup, Title: chat, NotificationMode: sqlite.NotificationModeAll,
		})
	}
	check := func(step string, want map[string]string) {
		t.Helper()
		listed, err := source.ListConversations(50)
		if err != nil {
			t.Fatal(err)
		}
		data, err := json.Marshal(listed)
		if err != nil {
			t.Fatal(err)
		}
		var chats []struct {
			ConversationID string
			LastMessageTS  int64
			LastIncomingTS *int64 `json:"last_incoming_ts"`
		}
		if err := json.Unmarshal(data, &chats); err != nil {
			t.Fatal(err)
		}
		got := map[string]string{}
		for _, chat := range chats {
			if chat.LastIncomingTS == nil {
				t.Fatalf("%s: %q has no last_incoming_ts", step, chat.ConversationID)
			}
			got[chat.ConversationID] = fmt.Sprintf("%d, in %d", chat.LastMessageTS, *chat.LastIncomingTS)
		}
		if !maps.Equal(got, want) {
			t.Fatalf("%s: chat times = %v, want %v", step, got, want)
		}
	}

	arrive("answered", in, 10)
	arrive("answered", out, 20)
	arrive("only you", out, 20)
	arrive("many of yours", in, 10)
	for i := range int64(99) {
		arrive("many of yours", out, 20+i)
	}
	check("you sent last", map[string]string{
		"answered": "20, in 10", "only you": "20, in 0", "many of yours": "118, in 10",
	})

	arrive("answered", in, 15)
	arrive("only you", in, 15)
	arrive("many of yours", out, 119)
	check("a message arrived late", map[string]string{
		"answered": "20, in 15", "only you": "20, in 15", "many of yours": "119, in 0",
	})
}
