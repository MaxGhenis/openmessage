package web

import (
	"net/http"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
	"github.com/maxghenis/openmessage/internal/v2read"
)

// conversationStateHarness is a v2-primary server over two chats. The legacy
// store has the same chats under their older remote IDs, so a write that lands
// there shows.
type conversationStateHarness struct {
	handler   http.Handler
	legacy    *db.Store
	reads     *v2read.Source
	events    <-chan StreamEvent
	customTab string
}

// chatState is what the page lists for a chat.
type chatState struct {
	Favorite bool
	Mode     string
	Tab      string
}

func newConversationStateHarness(t *testing.T) *conversationStateHarness {
	t.Helper()
	legacy, err := db.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = legacy.Close() })
	v2Store, err := sqlite.Open(filepath.Join(t.TempDir(), "v2.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = v2Store.Close() })
	nowMS := time.Now().UnixMilli()
	if err := v2Store.UpsertAccount(sqlite.Account{
		AccountID: "gm-1", BridgeKey: "google_messages", DisplayName: "Google", Mode: sqlite.AccountModeLive,
		Enabled: true, ConfigJSON: "{}", CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
	}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a", "b"} {
		if err := v2Store.UpsertConversation(sqlite.Conversation{
			ConversationID: "v2-" + name, AccountID: "gm-1", RemoteConversationID: "remote-" + name,
			Kind: sqlite.ConversationKindDirect, Title: name, NotificationMode: sqlite.NotificationModeAll,
			MetadataJSON: "{}", CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
		}); err != nil {
			t.Fatal(err)
		}
		if err := legacy.UpsertConversation(&db.Conversation{ConversationID: "remote-" + name, Name: name}); err != nil {
			t.Fatal(err)
		}
	}
	tab, err := legacy.CreateTab("Work")
	if err != nil {
		t.Fatal(err)
	}
	reads := v2read.New(v2Store)
	broker := NewEventBroker()
	subscription, events := broker.Subscribe()
	t.Cleanup(func() { broker.Unsubscribe(subscription) })
	return &conversationStateHarness{
		handler: APIHandlerWithOptions(legacy, nil, zerolog.Nop(), nil, APIOptions{
			Reads: reads, V2Primary: true, V2: &V2Options{V2Store: v2Store}, Events: broker,
		}),
		legacy: legacy, reads: reads, events: events, customTab: tab.TabID,
	}
}

// listed returns every listed chat's state by v2 ID.
func (h *conversationStateHarness) listed(t *testing.T) map[string]chatState {
	t.Helper()
	conversations, err := h.reads.ListConversations(10)
	if err != nil {
		t.Fatal(err)
	}
	states := map[string]chatState{}
	for _, conversation := range conversations {
		states[conversation.ConversationID] = chatState{conversation.IsFavorite, conversation.NotificationMode, conversation.Tab}
	}
	return states
}

func (h *conversationStateHarness) legacyRows(t *testing.T) []*db.Conversation {
	t.Helper()
	rows, err := h.legacy.ListConversations(10)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

var untouchedChats = map[string]chatState{"v2-a": {Mode: "all"}, "v2-b": {Mode: "all"}}

func TestConversationStateRoutesWriteTheStoreThePageReads(t *testing.T) {
	routes := map[string]struct {
		path string // after the chat ID; "" is the bulk move
		body string
		want chatState
	}{
		"favorite":  {"favorite", `{"favorite":true}`, chatState{Favorite: true, Mode: "all"}},
		"mute":      {"notification-mode", `{"notification_mode":" Muted "}`, chatState{Mode: "muted"}},
		"archive":   {"tab", `{"tab":"archive"}`, chatState{Mode: "all", Tab: "archive"}},
		"bulk move": {"", `"tab":"archive"`, chatState{Mode: "all", Tab: "archive"}},
	}
	post := func(t *testing.T, h *conversationStateHarness, path, body, id string) (int, map[string]any) {
		if path == "" {
			return postJSONTo(t, h.handler, "/api/conversations/move", `{"ids":["`+id+`"],`+body+`}`)
		}
		return postJSONTo(t, h.handler, "/api/conversations/"+id+"/"+path, body)
	}
	for name, route := range routes {
		for _, id := range []string{"v2-a", "remote-a"} {
			t.Run(name+" by "+id, func(t *testing.T) {
				h := newConversationStateHarness(t)
				legacyBefore := h.legacyRows(t)

				code, body := post(t, h, route.path, route.body, id)

				if code != http.StatusOK {
					t.Fatalf("status = %d %v, want 200", code, body)
				}
				if route.path == "" {
					if body["moved"] != float64(1) || body["tab"] != "archive" {
						t.Fatalf("bulk move answered %v, want one chat moved to archive", body)
					}
				} else {
					favorite, _ := body["is_favorite"].(bool)
					mode, _ := body["notification_mode"].(string)
					tab, _ := body["tab"].(string)
					if got := (chatState{favorite, mode, tab}); got != route.want || body["ConversationID"] != "v2-a" {
						t.Fatalf("answer = %v, want v2-a with %+v", body, route.want)
					}
				}
				want := map[string]chatState{"v2-a": route.want, "v2-b": {Mode: "all"}}
				if got := h.listed(t); !reflect.DeepEqual(got, want) {
					t.Fatalf("listed = %+v, want %+v", got, want)
				}
				if got := h.legacyRows(t); !reflect.DeepEqual(got, legacyBefore) {
					t.Fatalf("legacy rows changed from %+v to %+v", legacyBefore, got)
				}
				select {
				case event := <-h.events:
					if event.Type != EventTypeConversations {
						t.Fatalf("event = %+v, want %s", event, EventTypeConversations)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("no conversations event was published")
				}
			})
		}
		t.Run(name+" of an unknown chat", func(t *testing.T) {
			h := newConversationStateHarness(t)
			code, body := post(t, h, route.path, route.body, "gone")
			if code != http.StatusNotFound || body["error"] != "conversation not found" {
				t.Fatalf("status = %d %v, want 404", code, body)
			}
			if got := h.listed(t); !reflect.DeepEqual(got, untouchedChats) {
				t.Fatalf("listed = %+v, want %+v", got, untouchedChats)
			}
		})
	}
}

func TestConversationStateRoutesRefuseWithoutChangingAnything(t *testing.T) {
	h := newConversationStateHarness(t)
	const customTabError = "Custom tabs aren't available with this message store yet. You can still use Archive."
	for _, request := range []struct {
		name, path, body string
		status           int
		message          string
	}{
		{"custom tab", "v2-a/tab", `{"tab":"` + h.customTab + `"}`, http.StatusConflict, customTabError},
		{"custom tab in bulk", "move", `{"ids":["v2-a","remote-b"],"tab":"` + h.customTab + `"}`, http.StatusConflict, customTabError},
		{"unknown tab", "v2-a/tab", `{"tab":"missing"}`, http.StatusBadRequest, `set tab: unknown conversation tab "missing"`},
		{"unknown tab in bulk", "move", `{"ids":["v2-a"],"tab":"missing"}`, http.StatusBadRequest, `move conversations: unknown conversation tab "missing"`},
		{"unknown mode", "v2-a/notification-mode", `{"notification_mode":"loud"}`, http.StatusBadRequest, `set notification mode: invalid notification mode "loud"`},
		{"no favorite", "v2-a/favorite", `{}`, http.StatusBadRequest, "favorite is required"},
		{"bulk move with one unknown chat", "move", `{"ids":["v2-a","gone","v2-b"],"tab":"archive"}`, http.StatusNotFound, "conversation not found"},
	} {
		t.Run(request.name, func(t *testing.T) {
			code, body := postJSONTo(t, h.handler, "/api/conversations/"+request.path, request.body)
			if code != request.status || body["error"] != request.message {
				t.Fatalf("answer = %d %v, want %d %q", code, body, request.status, request.message)
			}
			if got := h.listed(t); !reflect.DeepEqual(got, untouchedChats) {
				t.Fatalf("listed = %+v, want %+v", got, untouchedChats)
			}
		})
	}
}

func TestMoveBringsChatsBackFromTheArchive(t *testing.T) {
	h := newConversationStateHarness(t)
	for _, step := range []struct {
		path, body string
		want       map[string]chatState
	}{
		{"move", `{"ids":["v2-a","remote-b"],"tab":"archive"}`, map[string]chatState{"v2-a": {Mode: "all", Tab: "archive"}, "v2-b": {Mode: "all", Tab: "archive"}}},
		{"remote-a/tab", `{"tab":""}`, map[string]chatState{"v2-a": {Mode: "all"}, "v2-b": {Mode: "all", Tab: "archive"}}},
		{"move", `{"ids":["v2-b"],"tab":""}`, untouchedChats},
	} {
		if code, body := postJSONTo(t, h.handler, "/api/conversations/"+step.path, step.body); code != http.StatusOK {
			t.Fatalf("POST %s %s = %d %v, want 200", step.path, step.body, code, body)
		}
		if got := h.listed(t); !reflect.DeepEqual(got, step.want) {
			t.Fatalf("after %s %s: listed = %+v, want %+v", step.path, step.body, got, step.want)
		}
	}
}
