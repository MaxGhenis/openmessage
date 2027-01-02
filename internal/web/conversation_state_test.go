package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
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
	v2        *sqlite.Store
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
		legacy: legacy, v2: v2Store, reads: reads, events: events, customTab: tab.TabID,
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
	for _, request := range []struct {
		name, path, body string
		status           int
		message          string
	}{
		{"custom tab in bulk with one unknown chat", "move", `{"ids":["v2-a","gone","v2-b"],"tab":"` + h.customTab + `"}`, http.StatusNotFound, "conversation not found"},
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

// deleteCustomTab returns the status of deleting the tab and how many are left.
func (h *conversationStateHarness) deleteCustomTab(t *testing.T) (int, int) {
	t.Helper()
	recorder := httptest.NewRecorder()
	h.handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodDelete, "http://127.0.0.1/api/tabs/"+h.customTab, nil))
	tabs, err := h.legacy.ListTabs()
	if err != nil {
		t.Fatal(err)
	}
	return recorder.Code, len(tabs)
}

func TestCustomTabsOnV2Primary(t *testing.T) {
	h := newConversationStateHarness(t)
	legacyBefore := h.legacyRows(t)
	inbox, archive, work := chatState{Mode: "all"}, chatState{Mode: "all", Tab: "archive"}, chatState{Mode: "all", Tab: h.customTab}
	for _, step := range []struct {
		path, body string
		a, b       chatState
	}{
		{"remote-a/tab", `{"tab":"` + h.customTab + `"}`, work, inbox},
		{"move", `{"ids":["v2-a","remote-b"],"tab":"archive"}`, archive, archive},
		{"move", `{"ids":["remote-a","v2-b"],"tab":"` + h.customTab + `"}`, work, work},
		{"v2-a/tab", `{"tab":""}`, inbox, work},
		{"v2-a/tab", `{"tab":"` + h.customTab + `"}`, work, work},
	} {
		if code, body := postJSONTo(t, h.handler, "/api/conversations/"+step.path, step.body); code != http.StatusOK {
			t.Fatalf("POST %s %s = %d %v, want 200", step.path, step.body, code, body)
		}
		if got, want := h.listed(t), (map[string]chatState{"v2-a": step.a, "v2-b": step.b}); !reflect.DeepEqual(got, want) {
			t.Fatalf("after %s %s: listed = %+v, want %+v", step.path, step.body, got, want)
		}
	}

	if code, left := h.deleteCustomTab(t); code != http.StatusOK || left != 0 {
		t.Fatalf("delete = %d with %d tabs left, want 200 and none", code, left)
	}
	if got := h.listed(t); !reflect.DeepEqual(got, untouchedChats) {
		t.Fatalf("after deleting the tab: listed = %+v, want %+v", got, untouchedChats)
	}
	if got := h.legacyRows(t); !reflect.DeepEqual(got, legacyBefore) {
		t.Fatalf("legacy rows changed from %+v to %+v", legacyBefore, got)
	}
}

// With the tab gone first, its chats would be left in a tab that doesn't exist.
func TestDeletingATabKeepsItWhenV2CannotEmptyIt(t *testing.T) {
	h := newConversationStateHarness(t)
	if err := h.v2.Close(); err != nil {
		t.Fatal(err)
	}
	if code, left := h.deleteCustomTab(t); code != http.StatusBadRequest || left != 1 {
		t.Fatalf("delete = %d with %d tabs left, want 400 and the tab", code, left)
	}
}

// The chats are in Recent by then, so the page must list them again.
func TestADeletionThatFailsAfterEmptyingTheTabIsAnnounced(t *testing.T) {
	h := newConversationStateHarness(t)
	if err := h.v2.SetConversationsTab([]string{"v2-a"}, h.customTab); err != nil {
		t.Fatal(err)
	}
	if err := h.legacy.Close(); err != nil {
		t.Fatal(err)
	}
	recorder := httptest.NewRecorder()
	h.handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodDelete, "http://127.0.0.1/api/tabs/"+h.customTab, nil))
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("delete = %d, want 400", recorder.Code)
	}
	if got := h.listed(t); !reflect.DeepEqual(got, untouchedChats) {
		t.Fatalf("listed = %+v, want %+v", got, untouchedChats)
	}
	select {
	case event := <-h.events:
		if event.Type != EventTypeConversations {
			t.Fatalf("event = %+v, want conversations", event)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no event tells the page that the chats moved")
	}
}

// seedUnread gives chat a two unread messages in v2 and a legacy count of 3.
// Chat b has no messages. It returns the time of chat a's newest message.
func (h *conversationStateHarness) seedUnread(t *testing.T) int64 {
	t.Helper()
	nowMS := time.Now().UnixMilli()
	if err := h.v2.UpsertDevice(sqlite.Device{
		DeviceID: "device-1", AccountID: "gm-1", Kind: sqlite.DeviceKindLocalInstallation,
		State: sqlite.DeviceStateActive, IsCurrent: true, CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
	}); err != nil {
		t.Fatal(err)
	}
	messages, err := sqlite.NewMessageRepository(h.v2, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	for id, atMS := range map[string]int64{"a-1": nowMS + 1_000, "a-2": nowMS + 2_000} {
		if err := messages.ImportMessage(context.Background(), sqlite.MessageProjection{Message: sqlite.Message{
			MessageID: id, RemoteMessageID: id, ConversationID: "v2-a", AccountID: "gm-1", Body: "hello",
			Direction: sqlite.MessageDirectionIncoming, State: sqlite.MessageStateActive, OccurredAtMS: atMS,
		}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := h.legacy.UpsertConversation(&db.Conversation{ConversationID: "remote-a", Name: "a", UnreadCount: 3}); err != nil {
		t.Fatal(err)
	}
	return nowMS + 2_000
}

func (h *conversationStateHarness) unread(t *testing.T) map[string]int {
	t.Helper()
	conversations, err := h.reads.ListConversations(10)
	if err != nil {
		t.Fatal(err)
	}
	counts := map[string]int{}
	for _, conversation := range conversations {
		counts[conversation.ConversationID] = conversation.UnreadCount
	}
	return counts
}

func TestMarkReadOnV2Primary(t *testing.T) {
	unread := map[string]int{"v2-a": 2, "v2-b": 0}
	for name, test := range map[string]struct {
		id     string
		status int
		answer map[string]any
		want   map[string]int
	}{
		"v2 ID":           {"v2-a", http.StatusOK, map[string]any{"status": "ok"}, map[string]int{"v2-a": 0, "v2-b": 0}},
		"older remote ID": {"remote-a", http.StatusOK, map[string]any{"status": "ok"}, map[string]int{"v2-a": 0, "v2-b": 0}},
		"empty chat":      {"v2-b", http.StatusOK, map[string]any{"status": "ok"}, unread},
		"unknown ID":      {"gone", http.StatusNotFound, map[string]any{"error": "conversation not found"}, unread},
	} {
		t.Run(name, func(t *testing.T) {
			h := newConversationStateHarness(t)
			newestMS := h.seedUnread(t)
			legacyBefore := h.legacyRows(t)
			if got := h.unread(t); !reflect.DeepEqual(got, unread) {
				t.Fatalf("unread before = %v, want %v", got, unread)
			}

			code, answer := postJSONTo(t, h.handler, "/api/mark-read", `{"conversation_id":"`+test.id+`"}`)

			if code != test.status || !reflect.DeepEqual(answer, test.answer) {
				t.Fatalf("answer = %d %v, want %d %v", code, answer, test.status, test.answer)
			}
			if got := h.unread(t); !reflect.DeepEqual(got, test.want) {
				t.Fatalf("unread after = %v, want %v", got, test.want)
			}
			cursor, err := h.v2.GetReadCursor("device-1", "v2-a")
			if test.want["v2-a"] == 0 {
				if err != nil || cursor.LastReadMessageID != nil || cursor.LastReadAtMS != newestMS {
					t.Fatalf("cursor = %+v, %v; want no message at %d", cursor, err, newestMS)
				}
			} else if !errors.Is(err, sqlite.ErrNotFound) {
				t.Fatalf("cursor = %+v, %v; want none", cursor, err)
			}
			if cursor, err := h.v2.GetReadCursor("device-1", "v2-b"); !errors.Is(err, sqlite.ErrNotFound) {
				t.Fatalf("empty chat's cursor = %+v, %v; want none", cursor, err)
			}
			if got := h.legacyRows(t); !reflect.DeepEqual(got, legacyBefore) {
				t.Fatalf("legacy rows changed from %+v to %+v", legacyBefore, got)
			}
			outbox, err := sqlite.NewOutboxRepository(h.v2, time.Now)
			if err != nil {
				t.Fatal(err)
			}
			if due, queued, err := outbox.EarliestDue(context.Background()); err != nil || queued {
				t.Fatalf("outbox has a send due %v (%v), want none", due, err)
			}
			select {
			case event := <-h.events:
				if event.Type != EventTypeConversations || test.status != http.StatusOK {
					t.Fatalf("event = %+v after status %d", event, test.status)
				}
			case <-time.After(100 * time.Millisecond):
				if test.status == http.StatusOK {
					t.Fatal("no conversations event was published")
				}
			}
		})
	}
}

func TestMarkReadUpToOnV2Primary(t *testing.T) {
	for name, test := range map[string]struct {
		id           string
		beforeNewest time.Duration
		status       int
		unread       int
	}{
		"v2 ID":              {"v2-a", time.Second, http.StatusOK, 1},
		"older remote ID":    {"remote-a", time.Second, http.StatusOK, 1},
		"before any message": {"v2-a", time.Hour, http.StatusOK, 2},
		"newest message":     {"v2-a", 0, http.StatusOK, 0},
		"unknown ID":         {"gone", 0, http.StatusNotFound, 2},
	} {
		t.Run(name, func(t *testing.T) {
			h := newConversationStateHarness(t)
			upToMS := h.seedUnread(t) - test.beforeNewest.Milliseconds()
			legacyBefore := h.legacyRows(t)

			code, answer := postJSONTo(t, h.handler, "/api/mark-read", fmt.Sprintf(`{"conversation_id":%q,"up_to_ms":%d}`, test.id, upToMS))

			if code != test.status {
				t.Fatalf("answer = %d %v, want %d", code, answer, test.status)
			}
			if got := h.unread(t)["v2-a"]; got != test.unread {
				t.Fatalf("unread after = %d, want %d", got, test.unread)
			}
			if got := h.legacyRows(t); !reflect.DeepEqual(got, legacyBefore) {
				t.Fatalf("legacy rows changed from %+v to %+v", legacyBefore, got)
			}
			outbox, err := sqlite.NewOutboxRepository(h.v2, time.Now)
			if err != nil {
				t.Fatal(err)
			}
			if due, queued, err := outbox.EarliestDue(context.Background()); err != nil || queued {
				t.Fatalf("outbox has a send due %v (%v), want none", due, err)
			}
		})
	}
}

func TestMarkReadUpToOnLegacyPrimary(t *testing.T) {
	for name, tc := range map[string]struct {
		sourcePlatform string
		lastMessageTS  int64
		messages       []*db.Message
		upToMS         int64
		wantUnread     int
	}{
		"clears when up_to_ms reaches newest incoming message": {
			lastMessageTS: 1000,
			messages: []*db.Message{
				{MessageID: "m1", ConversationID: "c1", Body: "hello", IsFromMe: false, TimestampMS: 1000, Status: "received"},
			},
			upToMS:     1000,
			wantUnread: 0,
		},
		"stays unread when a newer incoming message is stored": {
			lastMessageTS: 2000,
			messages: []*db.Message{
				{MessageID: "m1", ConversationID: "c1", Body: "seen", IsFromMe: false, TimestampMS: 1000, Status: "received"},
				{MessageID: "m2", ConversationID: "c1", Body: "unseen", IsFromMe: false, TimestampMS: 2000, Status: "received"},
			},
			upToMS:     1000,
			wantUnread: 3,
		},
		"stays unread when Google snapshot last_message_ts is newer than stored messages": {
			sourcePlatform: "sms",
			lastMessageTS:  2000,
			messages: []*db.Message{
				{MessageID: "m1", ConversationID: "c1", Body: "seen", IsFromMe: false, TimestampMS: 1000, Status: "INCOMING_COMPLETE", SourcePlatform: "sms"},
			},
			upToMS:     1000,
			wantUnread: 3,
		},
		"clears when Google chat newest message is outgoing reply from phone": {
			sourcePlatform: "sms",
			lastMessageTS:  2000,
			messages: []*db.Message{
				{MessageID: "m1", ConversationID: "c1", Body: "incoming", IsFromMe: false, TimestampMS: 1000, Status: "INCOMING_COMPLETE", SourcePlatform: "sms"},
				{MessageID: "m2", ConversationID: "c1", Body: "reply from phone", IsFromMe: true, TimestampMS: 2000, Status: "OUTGOING_COMPLETE", SourcePlatform: "sms"},
			},
			upToMS:     1000,
			wantUnread: 0,
		},
		"stays unread when a failed Google send is newer than an announced message": {
			sourcePlatform: "sms",
			lastMessageTS:  3000,
			messages: []*db.Message{
				{MessageID: "m1", ConversationID: "c1", Body: "seen", IsFromMe: false, TimestampMS: 1000, Status: "INCOMING_COMPLETE", SourcePlatform: "sms"},
				{MessageID: "m2", ConversationID: "c1", Body: "not sent", IsFromMe: true, TimestampMS: 3000, Status: "OUTGOING_FAILED:FAILURE_2", SourcePlatform: "sms"},
			},
			upToMS:     1000,
			wantUnread: 3,
		},
		"stays unread when an unconfirmed Google send is newer than an announced message": {
			sourcePlatform: "sms",
			lastMessageTS:  3000,
			messages: []*db.Message{
				{MessageID: "m1", ConversationID: "c1", Body: "seen", IsFromMe: false, TimestampMS: 1000, Status: "INCOMING_COMPLETE", SourcePlatform: "sms"},
				{MessageID: "m2", ConversationID: "c1", Body: "on its way", IsFromMe: true, TimestampMS: 3000, Status: "OUTGOING_SENDING", SourcePlatform: "sms"},
			},
			upToMS:     1000,
			wantUnread: 3,
		},
		"stays unread while a message before the last one seen is downloading": {
			sourcePlatform: "sms",
			lastMessageTS:  3000,
			messages: []*db.Message{
				{MessageID: "m1", ConversationID: "c1", Body: "seen", IsFromMe: false, TimestampMS: 1000, Status: "INCOMING_COMPLETE", SourcePlatform: "sms"},
				{MessageID: "m2", ConversationID: "c1", Body: "", IsFromMe: false, TimestampMS: 2000, Status: "INCOMING_AUTO_DOWNLOADING", SourcePlatform: "sms"},
				{MessageID: "m3", ConversationID: "c1", Body: "seen too", IsFromMe: false, TimestampMS: 3000, Status: "INCOMING_COMPLETE", SourcePlatform: "sms"},
			},
			upToMS:     3000,
			wantUnread: 3,
		},
		"stays unread when a Signal message came late with an earlier time": {
			sourcePlatform: "signal",
			lastMessageTS:  3000,
			messages: []*db.Message{
				{MessageID: "m1", ConversationID: "c1", Body: "seen", IsFromMe: false, TimestampMS: 3000, Status: "received", SourcePlatform: "signal"},
				{MessageID: "m2", ConversationID: "c1", Body: "late", IsFromMe: false, TimestampMS: 2000, Status: "received", SourcePlatform: "signal"},
			},
			upToMS:     3000,
			wantUnread: 3,
		},
		"clears when a newer Signal message follows one that came late": {
			sourcePlatform: "signal",
			lastMessageTS:  4000,
			messages: []*db.Message{
				{MessageID: "m1", ConversationID: "c1", Body: "seen", IsFromMe: false, TimestampMS: 3000, Status: "received", SourcePlatform: "signal"},
				{MessageID: "m2", ConversationID: "c1", Body: "late", IsFromMe: false, TimestampMS: 2000, Status: "received", SourcePlatform: "signal"},
				{MessageID: "m3", ConversationID: "c1", Body: "newest", IsFromMe: false, TimestampMS: 4000, Status: "received", SourcePlatform: "signal"},
			},
			upToMS:     4000,
			wantUnread: 0,
		},
		"clears after Signal edit moves last_message_ts past message": {
			sourcePlatform: "signal",
			lastMessageTS:  5000,
			messages: []*db.Message{
				{MessageID: "signal:1000", ConversationID: "c1", Body: "edited", IsFromMe: false, TimestampMS: 1000, Edited: true, Status: "received", SourcePlatform: "signal"},
			},
			upToMS:     1000,
			wantUnread: 0,
		},
		"clears when only newer incoming rows are tombstone notices": {
			lastMessageTS: 3000,
			messages: []*db.Message{
				{MessageID: "m1", ConversationID: "c1", Body: "hello", IsFromMe: false, TimestampMS: 1000, Status: "INCOMING_COMPLETE"},
				{MessageID: "m2", ConversationID: "c1", Body: "Switched to RCS", IsFromMe: false, TimestampMS: 2000, Status: "TOMBSTONE_PROTOCOL_SWITCH_TO_RCS"},
				{MessageID: "m3", ConversationID: "c1", Body: "Switched to Text", IsFromMe: false, TimestampMS: 3000, Status: "MESSAGE_STATUS_TOMBSTONE_PROTOCOL_SWITCH_E2EE_TO_TEXT"},
			},
			upToMS:     1000,
			wantUnread: 0,
		},
	} {
		t.Run(name, func(t *testing.T) {
			legacy, err := db.New(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = legacy.Close() })
			if err := legacy.UpsertConversation(&db.Conversation{
				ConversationID: "c1",
				Name:           "a",
				LastMessageTS:  tc.lastMessageTS,
				UnreadCount:    3,
				SourcePlatform: tc.sourcePlatform,
			}); err != nil {
				t.Fatal(err)
			}
			for _, m := range tc.messages {
				if err := legacy.UpsertMessage(m); err != nil {
					t.Fatal(err)
				}
			}
			broker := NewEventBroker()
			subscription, events := broker.Subscribe()
			t.Cleanup(func() { broker.Unsubscribe(subscription) })
			handler := APIHandlerWithOptions(legacy, nil, zerolog.Nop(), nil, APIOptions{Events: broker})

			code, answer := postJSONTo(t, handler, "/api/mark-read", fmt.Sprintf(`{"conversation_id":"c1","up_to_ms":%d}`, tc.upToMS))

			if code != http.StatusOK {
				t.Fatalf("answer = %d %v, want 200", code, answer)
			}
			conversation, err := legacy.GetConversation("c1")
			if err != nil || conversation.UnreadCount != tc.wantUnread {
				t.Fatalf("conversation = %+v, %v; want %d unread", conversation, err, tc.wantUnread)
			}
			select {
			case event := <-events:
				if event.Type != EventTypeConversations {
					t.Fatalf("event = %+v, want conversations", event)
				}
			case <-time.After(100 * time.Millisecond):
				t.Fatal("no conversations event was published")
			}
		})
	}
}
