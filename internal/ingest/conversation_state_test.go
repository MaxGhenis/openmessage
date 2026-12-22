package ingest

import (
	"database/sql"
	"testing"
	"time"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
)

// What a person sets on a conversation outlives everything the phone sends
// about it, also when they set it after the worker read the conversation and
// before it writes the conversation back.
func TestIngestKeepsWhatThePersonSetOnAConversation(t *testing.T) {
	const (
		conversationID = "conversation-state"
		remoteID       = "whatsapp:15551234567@s.whatsapp.net"
	)
	peer := bridge.IdentityRef{Raw: "+15551234567", Name: "Alice"}
	snapshot := func(title string, participants ...bridge.Participant) []bridge.Event {
		return []bridge.Event{{Kind: bridge.EventConversation, Conversation: &bridge.ConversationEvent{
			RemoteConversationID: remoteID, Kind: "group", Title: title, Participants: participants,
		}}}
	}
	member := func(identity bridge.IdentityRef) bridge.Participant {
		return bridge.Participant{Identity: identity, Role: "member", Active: true}
	}
	events := map[string][]bridge.Event{
		"message": {{Kind: bridge.EventMessage, Message: &bridge.MessageEvent{
			RemoteConversationID: remoteID, RemoteMessageID: "m1", Sender: peer,
			Direction: "incoming", Body: "hello", OccurredAt: time.UnixMilli(workerPathNowMS - 500),
		}}},
		"title":        snapshot("New title", member(peer)),
		"participants": snapshot("Title", member(peer), member(bridge.IdentityRef{Raw: "+15557654321", Name: "Bob"})),
	}
	type state struct {
		mode     sqlite.NotificationMode
		favorite bool
		archived int64
		tab      string
	}
	read := func(t *testing.T, store *sqlite.Store) state {
		t.Helper()
		conversation, err := store.GetConversation(conversationID)
		if err != nil {
			t.Fatal(err)
		}
		got := state{mode: conversation.NotificationMode, favorite: conversation.IsFavorite, tab: conversation.TabID}
		if conversation.ArchivedAtMS != nil {
			got.archived = *conversation.ArchivedAtMS
		}
		return got
	}
	// Every write the worker makes to an existing conversation row is an insert
	// that falls back to an update, so this trigger runs in the gap after the
	// worker's read, as a click on the page could. No click both archives a chat
	// and files it under a tab; here one row stands for both.
	const setInTheGap = `CREATE TRIGGER set_in_the_gap BEFORE INSERT ON conversations BEGIN
		UPDATE conversations SET notification_mode = 'mentions', is_favorite = 0, archived_at_ms = 42, tab_id = 'tab-work';
	END`

	for payload := range events {
		for _, inTheGap := range []bool{false, true} {
			if inTheGap && payload == "message" {
				continue // a message leaves the row of a known conversation alone
			}
			name := payload + " after the change"
			if inTheGap {
				name = payload + " around the change"
			}
			t.Run(name, func(t *testing.T) {
				harness := newWorkerPathHarness(t, bridge.PlatformWhatsApp, events)
				workerPathSeedConversation(t, harness.store, conversationID, remoteID, "Title")
				want := state{mode: sqlite.NotificationModeMentions, archived: 42, tab: "tab-work"}
				if inTheGap {
					raw, err := sql.Open("sqlite", harness.store.Path())
					if err != nil {
						t.Fatal(err)
					}
					defer raw.Close()
					if _, err := raw.Exec(setInTheGap); err != nil {
						t.Fatal(err)
					}
				} else {
					if err := harness.store.SetConversationNotificationMode(conversationID, sqlite.NotificationModeMuted); err != nil {
						t.Fatal(err)
					}
					if err := harness.store.SetConversationArchived(conversationID, true); err != nil {
						t.Fatal(err)
					}
					want = read(t, harness.store)
					if want.mode != sqlite.NotificationModeMuted || !want.favorite || want.archived == 0 {
						t.Fatalf("state before the event = %+v, want muted, favorite and archived", want)
					}
				}

				harness.process(t, payload)

				if got := read(t, harness.store); got != want {
					t.Fatalf("state after the event = %+v, want %+v", got, want)
				}
				// The event itself was applied.
				conversation, err := harness.store.GetConversation(conversationID)
				if err != nil {
					t.Fatal(err)
				}
				participants, err := harness.store.ListParticipants(conversationID)
				if err != nil {
					t.Fatal(err)
				}
				messages, err := harness.messages.ListMessagesByConversation(t.Context(), conversationID, 0, "", 10)
				if err != nil {
					t.Fatal(err)
				}
				applied := map[string]bool{
					"message":      len(messages) == 1,
					"title":        conversation.Title == "New title",
					"participants": len(participants) == 2,
				}
				if !applied[payload] {
					t.Fatalf("%s was not applied: %+v, %d participants, %d messages", payload, conversation, len(participants), len(messages))
				}
			})
		}
	}
}
