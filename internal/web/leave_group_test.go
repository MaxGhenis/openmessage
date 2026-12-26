package web

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
	"github.com/maxghenis/openmessage/internal/v2read"
)

const leaveGroupRemoteID = "whatsapp:120363019999999999@g.us"

// leaveGroupHarness is a v2-primary server over a WhatsApp group with two
// messages and three chats nobody can leave. The legacy store has the same
// group under its older remote ID, so a write that lands there shows.
type leaveGroupHarness struct {
	handler http.Handler
	legacy  *db.Store
	v2Store *sqlite.Store
	reads   *v2read.Source
	events  <-chan StreamEvent
	log     bytes.Buffer
	leave   func() error // what the bridge answers
	asked   []string     // the IDs the bridge was asked to leave
}

func newLeaveGroupHarness(t *testing.T) *leaveGroupHarness {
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
	for id, bridgeKey := range map[string]string{"wa-1": "whatsmeow", "sig-1": "signal_cli"} {
		if err := v2Store.UpsertAccount(sqlite.Account{
			AccountID: id, BridgeKey: bridgeKey, DisplayName: id, Mode: sqlite.AccountModeLive,
			Enabled: true, ConfigJSON: "{}", CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, chat := range []struct {
		id, account, remoteID string
		kind                  sqlite.ConversationKind
	}{
		{"v2-group", "wa-1", leaveGroupRemoteID, sqlite.ConversationKindGroup},
		{"v2-direct", "wa-1", "whatsapp:15551234567@s.whatsapp.net", sqlite.ConversationKindDirect},
		{"v2-signal", "sig-1", "signal-group:abc", sqlite.ConversationKindGroup},
		{"v2-no-group-id", "wa-1", "whatsapp:imported", sqlite.ConversationKindGroup},
	} {
		if err := v2Store.UpsertConversation(sqlite.Conversation{
			ConversationID: chat.id, AccountID: chat.account, RemoteConversationID: chat.remoteID,
			Kind: chat.kind, Title: chat.id, NotificationMode: sqlite.NotificationModeAll,
			MetadataJSON: "{}", CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := legacy.UpsertConversation(&db.Conversation{
		ConversationID: leaveGroupRemoteID, Name: "v2-group", IsGroup: true, SourcePlatform: "whatsapp",
	}); err != nil {
		t.Fatal(err)
	}
	messages, err := sqlite.NewMessageRepository(v2Store, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	for i, body := range []string{"first", "second"} {
		if err := messages.ImportMessage(context.Background(), sqlite.MessageProjection{Message: sqlite.Message{
			MessageID: "m-" + body, ConversationID: "v2-group", AccountID: "wa-1", RemoteMessageID: body,
			Direction: sqlite.MessageDirectionIncoming, Body: body, State: sqlite.MessageStateActive,
			OccurredAtMS: nowMS + int64(i),
		}}); err != nil {
			t.Fatal(err)
		}
		if err := legacy.UpsertMessage(&db.Message{
			MessageID: "whatsapp:" + body, ConversationID: leaveGroupRemoteID, Body: body,
			TimestampMS: nowMS + int64(i), SourcePlatform: "whatsapp",
		}); err != nil {
			t.Fatal(err)
		}
	}
	broker := NewEventBroker()
	subscription, events := broker.Subscribe()
	t.Cleanup(func() { broker.Unsubscribe(subscription) })
	h := &leaveGroupHarness{
		legacy: legacy, v2Store: v2Store, reads: v2read.New(v2Store), events: events,
		leave: func() error { return nil },
	}
	h.handler = APIHandlerWithOptions(legacy, nil, zerolog.New(&h.log), nil, APIOptions{
		Reads: h.reads, V2Primary: true, V2: &V2Options{V2Store: v2Store}, Events: broker,
		LeaveWhatsAppGroup: func(id string) error {
			h.asked = append(h.asked, id)
			return h.leave()
		},
	})
	return h
}

func postLeaveGroup(t *testing.T, handler http.Handler, id string) (int, map[string]any) {
	t.Helper()
	return postJSONTo(t, handler, "/api/whatsapp/leave-group", `{"conversation_id":"`+id+`"}`)
}

// archived returns the v2 IDs of the chats in Archive.
func (h *leaveGroupHarness) archived(t *testing.T) []string {
	t.Helper()
	conversations, err := h.reads.ListConversations(10)
	if err != nil {
		t.Fatal(err)
	}
	if len(conversations) != 4 {
		t.Fatalf("listed %d chats, want 4", len(conversations))
	}
	var ids []string
	for _, conversation := range conversations {
		if conversation.Tab == db.TabArchive {
			ids = append(ids, conversation.ConversationID)
		}
	}
	return ids
}

// bodies returns the group's message texts in v2, oldest first.
func (h *leaveGroupHarness) bodies(t *testing.T) string {
	t.Helper()
	messages, err := h.reads.GetMessagesByConversationAfter("v2-group", 0, "", 10)
	if err != nil {
		t.Fatal(err)
	}
	var bodies []string
	for _, message := range messages {
		bodies = append(bodies, message.Body)
	}
	return strings.Join(bodies, ", ")
}

func (h *leaveGroupHarness) legacyRows(t *testing.T) []any {
	t.Helper()
	conversations, err := h.legacy.ListConversations(10)
	if err != nil {
		t.Fatal(err)
	}
	messages, err := h.legacy.GetMessagesByConversation(leaveGroupRemoteID, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(conversations) != 1 || len(messages) != 2 {
		t.Fatalf("legacy store has %d chats and %d messages, want 1 and 2", len(conversations), len(messages))
	}
	return []any{conversations, messages}
}

func TestLeavingAGroupOnV2PrimaryArchivesItsChat(t *testing.T) {
	for _, id := range []string{"v2-group", leaveGroupRemoteID} {
		t.Run("by "+id, func(t *testing.T) {
			h := newLeaveGroupHarness(t)
			bodiesBefore, legacyBefore := h.bodies(t), h.legacyRows(t)

			code, body := postLeaveGroup(t, h.handler, id)

			want := map[string]any{"success": true, "conversation_id": "v2-group", "archived": true}
			if code != http.StatusOK || !reflect.DeepEqual(body, want) {
				t.Fatalf("answer = %d %v, want 200 %v", code, body, want)
			}
			if !reflect.DeepEqual(h.asked, []string{leaveGroupRemoteID}) {
				t.Fatalf("bridge was asked to leave %q, want %q once", h.asked, leaveGroupRemoteID)
			}
			if got := h.archived(t); !reflect.DeepEqual(got, []string{"v2-group"}) {
				t.Fatalf("archived = %q, want only v2-group", got)
			}
			if got := h.bodies(t); got != bodiesBefore || got != "first, second" {
				t.Fatalf("messages went from %q to %q, want both kept", bodiesBefore, got)
			}
			if got := h.legacyRows(t); !reflect.DeepEqual(got, legacyBefore) {
				t.Fatal("the route changed the legacy store")
			}
			for _, want := range []StreamEvent{
				{Type: EventTypeMessages, ConversationID: "v2-group"},
				{Type: EventTypeDrafts, ConversationID: "v2-group"},
				{Type: EventTypeConversations},
			} {
				select {
				case event := <-h.events:
					if event != want {
						t.Fatalf("event = %+v, want %+v", event, want)
					}
				case <-time.After(5 * time.Second):
					t.Fatalf("no %s event was published", want.Type)
				}
			}
		})
	}
}

func TestLeavingAGroupOnV2PrimaryRefusesOtherChats(t *testing.T) {
	h := newLeaveGroupHarness(t)
	for _, refusal := range []struct {
		name, id string
		status   int
		message  string
	}{
		{"unknown chat", "gone", http.StatusNotFound, "conversation not found"},
		{"direct chat", "v2-direct", http.StatusBadRequest, "conversation is not a WhatsApp group"},
		{"Signal group", "v2-signal", http.StatusBadRequest, "conversation is not a WhatsApp thread"},
		{"group without a WhatsApp ID", "v2-no-group-id", http.StatusConflict, "OpenMessage doesn't have this group's WhatsApp ID, so it can't leave it. Leave the group in WhatsApp instead."},
	} {
		t.Run(refusal.name, func(t *testing.T) {
			code, body := postLeaveGroup(t, h.handler, refusal.id)
			if code != refusal.status || body["error"] != refusal.message {
				t.Fatalf("answer = %d %v, want %d %q", code, body, refusal.status, refusal.message)
			}
			if len(h.asked) != 0 {
				t.Fatalf("bridge was asked to leave %q, want nothing", h.asked)
			}
			if got := h.archived(t); len(got) != 0 {
				t.Fatalf("archived = %q, want nothing", got)
			}
		})
	}
}

func TestLeavingAGroupOnV2PrimaryThatFails(t *testing.T) {
	t.Run("on WhatsApp", func(t *testing.T) {
		h := newLeaveGroupHarness(t)
		h.leave = func() error { return errors.New("leave WhatsApp group: not allowed") }
		code, body := postLeaveGroup(t, h.handler, "v2-group")
		if code != http.StatusBadGateway || body["error"] != "leave WhatsApp group: not allowed" {
			t.Fatalf("answer = %d %v, want 502 with the reason", code, body)
		}
		if got := h.archived(t); len(got) != 0 {
			t.Fatalf("archived = %q, want nothing: the person is still in the group", got)
		}
	})

	// Here the person has left, so an error would make them try again.
	t.Run("only in archiving", func(t *testing.T) {
		h := newLeaveGroupHarness(t)
		h.leave = func() error { return h.v2Store.Close() }
		code, body := postLeaveGroup(t, h.handler, "v2-group")
		if code != http.StatusOK || body["success"] != true || body["archived"] != false {
			t.Fatalf("answer = %d %v, want success and not archived", code, body)
		}
		if !strings.Contains(h.log.String(), "database is closed") {
			t.Fatalf("log = %q, want the archive failure", h.log.String())
		}
		select {
		case <-h.events:
		case <-time.After(5 * time.Second):
			t.Fatal("no event was published")
		}
	})
}

func TestLeavingAGroupOnLegacyPrimaryIsUnchanged(t *testing.T) {
	h := newLeaveGroupHarness(t)
	var leaveErr error
	handler := APIHandlerWithOptions(h.legacy, nil, zerolog.Nop(), nil, APIOptions{
		LeaveWhatsAppGroup: func(string) error { return leaveErr },
	})

	code, body := postLeaveGroup(t, handler, leaveGroupRemoteID)
	want := map[string]any{"success": true, "conversation_id": leaveGroupRemoteID}
	if code != http.StatusOK || !reflect.DeepEqual(body, want) {
		t.Fatalf("answer = %d %v, want 200 %v", code, body, want)
	}

	leaveErr = errors.New("remove local WhatsApp group thread: disk is full")
	code, body = postLeaveGroup(t, handler, leaveGroupRemoteID)
	if code != http.StatusBadGateway || body["error"] != leaveErr.Error() {
		t.Fatalf("answer = %d %v, want 502 %q", code, body, leaveErr)
	}
}
