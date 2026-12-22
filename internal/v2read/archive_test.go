package v2read

import (
	"fmt"
	"math/rand"
	"reflect"
	"testing"
	"time"

	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
)

// archiveChat is the plain model of one chat: when it was archived, if it is,
// and when each incoming message in it was sent.
type archiveChat struct {
	mode       sqlite.NotificationMode
	archived   bool
	archivedAt int64
	last       int64
	incoming   []int64
}

func (c archiveChat) tab() string {
	if !c.archived {
		return db.TabInbox
	}
	for _, at := range c.incoming {
		if c.mode == sqlite.NotificationModeAll && at > c.archivedAt {
			return db.TabInbox
		}
	}
	return db.TabArchive
}

// setMode changes the mode and leaves the chat where it is.
func (c *archiveChat) setMode(mode sqlite.NotificationMode) {
	c.archived = c.tab() == db.TabArchive
	c.archivedAt = max(c.archivedAt, c.last)
	c.mode = mode
}

// fileMessage stores a message and moves the chat's time, as ingest does.
func fileMessage(t *testing.T, store *sqlite.Store, messages *sqlite.MessageRepository, chatID, messageID string, direction sqlite.MessageDirection, at int64) {
	t.Helper()
	importSourceMessage(t, messages, sqlite.Message{
		MessageID: messageID, ConversationID: chatID, AccountID: "account", RemoteMessageID: "remote-" + messageID,
		Direction: direction, Body: messageID, State: sqlite.MessageStateActive, OccurredAtMS: at,
	})
	if err := store.BumpConversationRecency(chatID, at); err != nil {
		t.Fatal(err)
	}
}

// Whatever the order of archiving, bringing back, messages and mode changes,
// the list, the search and the single chat all follow the model. The clock
// moves slowly and messages arrive late, so many are as old as the archiving
// or older.
func TestArchiveFollowsTheModelProperty(t *testing.T) {
	modes := []sqlite.NotificationMode{sqlite.NotificationModeAll, sqlite.NotificationModeMentions, sqlite.NotificationModeMuted}
	directions := []sqlite.MessageDirection{sqlite.MessageDirectionIncoming, sqlite.MessageDirectionOutgoing}
	for seed := int64(1); seed <= 10; seed++ {
		t.Run(fmt.Sprintf("seed %d", seed), func(t *testing.T) {
			r := rand.New(rand.NewSource(seed))
			store, messages, source := openSourceTestStore(t)
			seedSourceAccount(t, store, "account", "google_messages")
			chats := map[string]*archiveChat{}
			ids := []string{"chat-0", "chat-1", "chat-2"}
			for _, id := range ids {
				chats[id] = &archiveChat{mode: sqlite.NotificationModeAll}
				seedSourceConversation(t, store, sqlite.Conversation{
					ConversationID: id, AccountID: "account", RemoteConversationID: "remote-" + id,
					Kind: sqlite.ConversationKindDirect, Title: "Title of " + id, NotificationMode: sqlite.NotificationModeAll,
				})
			}
			tabs := func(conversations []*db.Conversation, err error) map[string]string {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
				got := map[string]string{}
				for _, conversation := range conversations {
					got[conversation.ConversationID] = conversation.Tab
				}
				return got
			}

			clock := int64(10)
			var trail []string
			for step := range 150 {
				id := ids[r.Intn(len(ids))]
				chat := chats[id]
				var err error
				switch r.Intn(6) {
				case 0, 1:
					chat.archived = r.Intn(3) > 0
					chat.archivedAt = chat.last
					if chat.last == 0 {
						chat.archivedAt = time.Now().UnixMilli() // later than any message here
					}
					trail = append(trail, fmt.Sprintf("%s archived %t", id, chat.archived))
					err = store.SetConversationArchived(id, chat.archived)
				case 2:
					chat.setMode(modes[r.Intn(len(modes))])
					trail = append(trail, fmt.Sprintf("%s mode %s", id, chat.mode))
					err = store.SetConversationNotificationMode(id, chat.mode)
				default:
					clock += int64(r.Intn(3))
					at, direction := clock-int64(r.Intn(6)), directions[r.Intn(2)]
					trail = append(trail, fmt.Sprintf("%s %s at %d", id, direction, at))
					fileMessage(t, store, messages, id, fmt.Sprintf("message-%d", step), direction, at)
					chat.last = max(chat.last, at)
					if direction == sqlite.MessageDirectionIncoming {
						chat.incoming = append(chat.incoming, at)
					}
				}
				if err != nil {
					t.Fatal(err)
				}

				want, single := map[string]string{}, map[string]string{}
				for id, chat := range chats {
					want[id] = chat.tab()
					conversation, err := source.GetConversation(id)
					if err != nil {
						t.Fatal(err)
					}
					single[id] = conversation.Tab
				}
				for name, got := range map[string]map[string]string{
					"list":        tabs(source.ListConversations(len(ids))),
					"search":      tabs(source.SearchConversationsByMetadata("title of", len(ids))),
					"single chat": single,
				} {
					if !reflect.DeepEqual(got, want) {
						t.Fatalf("%s: tabs = %v, want %v after %q", name, got, want, trail)
					}
				}
			}
		})
	}
}

// The migration archives a chat at the time of its last message, and a chat can
// have had messages between then and the upgrade that made v2 show Archive.
func TestChatArchivedBeforeTheUpgradeIsWhereItsLaterMessagesPutIt(t *testing.T) {
	const archivedAt, later = int64(100), int64(150)
	for name, tc := range map[string]struct {
		mode      sqlite.NotificationMode
		direction sqlite.MessageDirection
		want      string
	}{
		"they wrote":                {sqlite.NotificationModeAll, sqlite.MessageDirectionIncoming, db.TabInbox},
		"only the owner wrote":      {sqlite.NotificationModeAll, sqlite.MessageDirectionOutgoing, db.TabArchive},
		"they wrote, muted":         {sqlite.NotificationModeMuted, sqlite.MessageDirectionIncoming, db.TabArchive},
		"they wrote, mentions-only": {sqlite.NotificationModeMentions, sqlite.MessageDirectionIncoming, db.TabArchive},
	} {
		t.Run(name, func(t *testing.T) {
			store, messages, source := openSourceTestStore(t)
			seedSourceAccount(t, store, "account", "google_messages")
			at := archivedAt
			seedSourceConversation(t, store, sqlite.Conversation{
				ConversationID: "chat", AccountID: "account", RemoteConversationID: "remote-chat",
				Kind: sqlite.ConversationKindDirect, Title: "Chat", NotificationMode: tc.mode, ArchivedAtMS: &at,
			})
			fileMessage(t, store, messages, "chat", "last-before", sqlite.MessageDirectionIncoming, archivedAt)
			fileMessage(t, store, messages, "chat", "since", tc.direction, later)

			listed, err := source.ListConversations(1)
			if err != nil {
				t.Fatal(err)
			}
			if len(listed) != 1 || listed[0].Tab != tc.want {
				t.Fatalf("listed = %+v, want one chat in tab %q", listed, tc.want)
			}
		})
	}
}
