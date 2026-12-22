package v2read

import (
	"fmt"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
)

// TestUnreadCountsAgreeAcrossListSearchAndSingleChat checks the count of one
// chat per rule. Times are milliseconds after the store was opened.
func TestUnreadCountsAgreeAcrossListSearchAndSingleChat(t *testing.T) {
	store, messages, source := openSourceTestStore(t)
	openedMS := time.Now().UnixMilli()

	const (
		in      = sqlite.MessageDirectionIncoming
		out     = sqlite.MessageDirectionOutgoing
		active  = sqlite.MessageStateActive
		deleted = sqlite.MessageStateDeleted
	)
	type message struct {
		direction sqlite.MessageDirection
		state     sqlite.MessageState
		atMS      int64
	}
	// A cursor names the message at its index, or only a time when index is -1.
	type cursor struct {
		index  int
		readMS int64
	}
	busy := make([]message, 105)
	for i := range busy {
		busy[i] = message{in, active, int64(i + 1)}
	}
	newestDeleted := slices.Clone(busy)
	for i := 95; i < len(newestDeleted); i++ {
		newestDeleted[i].state = deleted
	}
	// The "early" account's device is older than the store, as after a copy from
	// legacy. The "late" account's device was linked 10 s after the store opened.
	chats := map[string]struct {
		account  string
		messages []message
		cursor   *cursor
		want     int
	}{
		"before and after the store":  {"early", []message{{in, active, -60_000}, {in, active, 5_000}}, nil, 1},
		"before and after the device": {"late", []message{{in, active, 5_000}, {in, active, 15_000}}, nil, 1},
		"no local device":             {"none", []message{{in, active, 5_000}}, nil, 0},
		"read to a message":           {"early", []message{{in, active, 1}, {in, active, 2}, {in, active, 3}, {in, active, 4}}, &cursor{1, openedMS + 2}, 2},
		"read to a time":              {"early", []message{{in, active, 2}, {in, active, 3}}, &cursor{-1, openedMS + 2}, 1},
		"never read":                  {"early", []message{{in, active, -9_000}, {in, active, -8_000}}, &cursor{-1, 0}, 2},
		"answered":                    {"early", []message{{in, active, 1}, {out, active, 2}, {in, active, 3}}, nil, 1},
		"answered in one millisecond": {"early", []message{{in, active, 1}, {out, active, 1}, {in, active, 1}}, nil, 1},
		"deleted and edited":          {"early", []message{{in, deleted, 1}, {in, sqlite.MessageStateEdited, 2}}, nil, 1},
		"deleted among unread":        {"early", []message{{in, active, 1}, {in, deleted, 2}, {in, active, 3}, {in, deleted, 4}}, nil, 2},
		"answer deleted":              {"early", []message{{in, active, 1}, {out, deleted, 2}, {in, active, 3}}, nil, 1},
		"more than 100":               {"early", busy, nil, 100},
		"more than 100, 10 deleted":   {"early", newestDeleted, nil, 90},
		"empty":                       {"early", nil, nil, 0},
	}

	for account, createdMS := range map[string]int64{"early": openedMS - 1_000_000, "late": openedMS + 10_000, "none": 0} {
		seedSourceAccount(t, store, account, "signal_cli")
		if createdMS == 0 {
			continue
		}
		if err := store.UpsertDevice(sqlite.Device{
			DeviceID: "device-" + account, AccountID: account, Kind: sqlite.DeviceKindLocalInstallation,
			State: sqlite.DeviceStateActive, IsCurrent: true, CreatedAtMS: createdMS, UpdatedAtMS: createdMS,
		}); err != nil {
			t.Fatal(err)
		}
	}
	want := map[string]int{}
	for name, chat := range chats {
		seedSourceConversation(t, store, sqlite.Conversation{
			ConversationID: name, AccountID: chat.account, RemoteConversationID: "remote " + name,
			Kind: sqlite.ConversationKindGroup, Title: "Chat: " + name, NotificationMode: sqlite.NotificationModeAll,
		})
		messageID := func(i int) string { return fmt.Sprintf("%s %03d", name, i) }
		for i, message := range chat.messages {
			importSourceMessage(t, messages, sqlite.Message{
				MessageID: messageID(i), RemoteMessageID: messageID(i), ConversationID: name, AccountID: chat.account,
				Direction: message.direction, Body: "hello", State: message.state, OccurredAtMS: openedMS + message.atMS,
			})
		}
		if chat.cursor != nil {
			read := sqlite.ReadCursor{
				AccountID: chat.account, DeviceID: "device-" + chat.account, ConversationID: name,
				LastReadAtMS: chat.cursor.readMS, UpdatedAtMS: 1,
			}
			if chat.cursor.index >= 0 {
				read.LastReadMessageID = stringPointer(messageID(chat.cursor.index))
			}
			if err := store.UpsertReadCursor(read); err != nil {
				t.Fatal(err)
			}
		}
		want[name] = chat.want
	}

	counts := func(conversations []*db.Conversation, err error) map[string]int {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]int{}
		for _, conversation := range conversations {
			got[conversation.ConversationID] = conversation.UnreadCount
		}
		return got
	}
	if got := counts(source.ListConversations(50)); !reflect.DeepEqual(got, want) {
		t.Errorf("listed counts = %v, want %v", got, want)
	}
	if got := counts(source.SearchConversationsByMetadata("chat:", 50)); !reflect.DeepEqual(got, want) {
		t.Errorf("searched counts = %v, want %v", got, want)
	}
	for name := range chats {
		for _, id := range []string{name, "remote " + name} {
			conversation, err := source.GetConversation(id)
			if err != nil {
				t.Fatalf("GetConversation(%q): %v", id, err)
			}
			if conversation.UnreadCount != want[name] {
				t.Errorf("GetConversation(%q) unread = %d, want %d", id, conversation.UnreadCount, want[name])
			}
		}
	}
}
