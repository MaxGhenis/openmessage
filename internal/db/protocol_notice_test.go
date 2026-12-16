package db

import (
	"strings"
	"testing"

	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"
)

// Notices arrive in any order: a backfill stores the newest page first, and
// Google can correct or resend one.
func TestDisplayProtocolFollowsTheNewestNotice(t *testing.T) {
	const (
		text  = "TOMBSTONE_PROTOCOL_SWITCH_TO_TEXT"
		rcs   = "TOMBSTONE_PROTOCOL_SWITCH_TO_RCS"
		noRCS = "OUTGOING_FAILED_RECIPIENT_LOST_RCS"
	)
	message := func(id string, at int64, status string) *Message {
		return &Message{MessageID: id, ConversationID: "c1", Body: "Notice", TimestampMS: at, Status: status}
	}
	inAnotherChat := func(m *Message) *Message {
		m.ConversationID = "c2"
		return m
	}
	withoutText := func(m *Message) *Message {
		m.Body = ""
		return m
	}
	tests := []struct {
		name     string
		saved    string     // a label that an earlier version saved
		messages []*Message // in the order they arrive
		want     string
	}{
		{"no notice", "", []*Message{message("m1", 1000, "INCOMING_COMPLETE")}, ""},
		{"no notice, but a saved label", "RCS", nil, "RCS"},
		{"a backfill brings the older notice last", "", []*Message{message("m2", 2000, text), message("m1", 1000, rcs)}, "Text"},
		{"the newest notice has no text", "", []*Message{message("m1", 1000, rcs), withoutText(message("m2", 2000, text))}, "Text"},
		{"an earlier version saved the wrong label", "Text", []*Message{message("m1", 1000, rcs)}, "RCS"},
		{"the newest notice comes again without a time", "", []*Message{message("m1", 1000, rcs), message("m2", 2000, text), message("m2", 0, text)}, "Text"},
		{"the newest notice is corrected without a time", "", []*Message{message("m1", 1000, text), message("m2", 2000, text), message("m2", 0, rcs)}, "RCS"},
		{"the newest notice turns out to be older", "", []*Message{message("m1", 1000, rcs), message("m2", 2000, text), message("m2", 500, text)}, "RCS"},
		{"the newest notice turns out to be a message", "", []*Message{message("m1", 1000, rcs), message("m2", 2000, text), message("m2", 2000, "INCOMING_COMPLETE")}, "RCS"},
		{"the newest notice moves to another chat", "", []*Message{message("m1", 1000, rcs), message("m2", 2000, text), inAnotherChat(message("m2", 2000, text))}, "RCS"},
		{"the only notice turns out to be a message", "Text", []*Message{message("m1", 1000, rcs), message("m1", 1000, "INCOMING_COMPLETE")}, "Text"},
		{"the only notice moves to another chat", "Text", []*Message{message("m1", 1000, rcs), inAnotherChat(message("m1", 1000, rcs))}, "Text"},
		{"another chat has a newer notice", "", []*Message{message("m1", 1000, text), inAnotherChat(message("m2", 2000, rcs))}, "Text"},
		{"newer statuses that aren't about the protocol", "", []*Message{message("m1", 1000, text), message("m2", 2000, noRCS), message("m3", 3000, "TOMBSTONE_PARTICIPANT_JOINED")}, "Text"},
		// Messages sort by time and then by ID, and "a" comes after "Z".
		{"two notices at the same time", "", []*Message{message("a", 1000, text), message("Z", 1000, rcs)}, "Text"},
	}
	// Every case holds with the two labels the other way around.
	swap := map[string]string{text: rcs, rcs: text, "Text": "RCS", "RCS": "Text"}
	for _, tt := range tests[:len(tests):len(tests)] {
		other := tt
		other.name, other.saved, other.want, other.messages = tt.name+", the other way around", swap[tt.saved], swap[tt.want], nil
		for _, m := range tt.messages {
			swapped := *m
			if status, ok := swap[m.Status]; ok {
				swapped.Status = status
			}
			other.messages = append(other.messages, &swapped)
		}
		tests = append(tests, other)
	}
	for _, tt := range tests {
		for _, conversationFirst := range []bool{true, false} {
			name := tt.name
			if !conversationFirst {
				name += ", stored before its conversation"
			}
			t.Run(name, func(t *testing.T) {
				store := newTestStore(t)
				addConversations := func() {
					for _, c := range []*Conversation{{ConversationID: "c1", Name: "Ann", DisplayProtocol: tt.saved}, {ConversationID: "c2", Name: "Bob"}} {
						if err := store.UpsertConversation(c); err != nil {
							t.Fatal(err)
						}
					}
				}
				if conversationFirst {
					addConversations()
				}
				for _, m := range tt.messages {
					if err := store.UpsertMessage(m); err != nil {
						t.Fatal(err)
					}
				}
				if !conversationFirst {
					addConversations()
				}
				// An update that doesn't know the label leaves it alone.
				if err := store.UpsertConversation(&Conversation{ConversationID: "c1", Name: "Ann"}); err != nil {
					t.Fatal(err)
				}

				one, err := store.GetConversation("c1")
				if err != nil {
					t.Fatal(err)
				}
				all, err := store.ListConversations(10)
				if err != nil {
					t.Fatal(err)
				}
				byPlatform, err := store.ListConversationsByPlatform("sms", 10)
				if err != nil {
					t.Fatal(err)
				}
				found, err := store.SearchConversationsByMetadata("Ann", 10)
				if err != nil {
					t.Fatal(err)
				}
				for query, conversations := range map[string][]*Conversation{
					"GetConversation": {one}, "ListConversations": all, "ListConversationsByPlatform": byPlatform, "SearchConversationsByMetadata": found,
				} {
					seen := false
					for _, c := range conversations {
						if c.ConversationID != "c1" {
							continue
						}
						seen = true
						if c.DisplayProtocol != tt.want {
							t.Errorf("%s: display protocol = %q, want %q", query, c.DisplayProtocol, tt.want)
						}
					}
					if !seen {
						t.Errorf("%s didn't return the conversation", query)
					}
				}
			})
		}
	}
}

// Each of these statuses sets the label, and no other status changes it. That
// holds after an earlier notice and after a label that an earlier version saved.
func TestDisplayProtocolOfEachStatus(t *testing.T) {
	labels := map[string]string{}
	for label, statuses := range map[string][]gmproto.MessageStatusType{
		"Text": {
			gmproto.MessageStatusType_TOMBSTONE_MMS_GROUP_CREATED,
			gmproto.MessageStatusType_TOMBSTONE_SMS_BROADCAST_CREATED,
			gmproto.MessageStatusType_TOMBSTONE_ONE_ON_ONE_SMS_CREATED,
			gmproto.MessageStatusType_TOMBSTONE_SWITCH_TO_GROUP_MMS,
			gmproto.MessageStatusType_TOMBSTONE_SWITCH_TO_BROADCAST_SMS,
			gmproto.MessageStatusType_TOMBSTONE_PROTOCOL_SWITCH_TO_TEXT,
			gmproto.MessageStatusType_MESSAGE_STATUS_TOMBSTONE_PROTOCOL_SWITCH_E2EE_TO_TEXT,
			gmproto.MessageStatusType_MESSAGE_STATUS_TOMBSTONE_GROUP_PROTOCOL_SWITCH_E2EE_TO_MMS,
		},
		"RCS": {
			gmproto.MessageStatusType_TOMBSTONE_RCS_GROUP_CREATED,
			gmproto.MessageStatusType_TOMBSTONE_ONE_ON_ONE_RCS_CREATED,
			gmproto.MessageStatusType_TOMBSTONE_ENCRYPTED_ONE_ON_ONE_RCS_CREATED,
			gmproto.MessageStatusType_TOMBSTONE_PROTOCOL_SWITCH_TO_RCS,
			gmproto.MessageStatusType_TOMBSTONE_PROTOCOL_SWITCH_TO_ENCRYPTED_RCS,
			gmproto.MessageStatusType_TOMBSTONE_PROTOCOL_SWITCH_TO_ENCRYPTED_RCS_INFO,
			gmproto.MessageStatusType_MESSAGE_STATUS_TOMBSTONE_ENCRYPTED_GROUP_CREATED,
			gmproto.MessageStatusType_MESSAGE_STATUS_TOMBSTONE_GROUP_PROTOCOL_SWITCH_RCS_TO_E2EE,
			gmproto.MessageStatusType_MESSAGE_STATUS_TOMBSTONE_GROUP_PROTOCOL_SWITCH_E2EE_TO_RCS,
			gmproto.MessageStatusType_MESSAGE_STATUS_TOMBSTONE_PROTOCOL_SWITCH_TEXT_TO_E2EE,
			gmproto.MessageStatusType_MESSAGE_STATUS_TOMBSTONE_PROTOCOL_SWITCH_RCS_TO_E2EE,
			gmproto.MessageStatusType_MESSAGE_STATUS_TOMBSTONE_PROTOCOL_SWITCH_E2EE_TO_RCS,
			gmproto.MessageStatusType_MESSAGE_STATUS_TOMBSTONE_RCS_GROUP_SELF_CREATED,
			gmproto.MessageStatusType_MESSAGE_STATUS_TOMBSTONE_RBM_INCOMING_CONVERSATION_CREATED,
		},
	} {
		for _, status := range statuses {
			labels[status.String()] = label
		}
	}
	store := newTestStore(t)
	for before, notice := range map[string]string{"Text": "TOMBSTONE_PROTOCOL_SWITCH_TO_TEXT", "RCS": "TOMBSTONE_PROTOCOL_SWITCH_TO_RCS"} {
		for _, status := range gmproto.MessageStatusType_name {
			afterNotice, afterSaved := status+" after a "+before+" notice", status+" after a saved "+before
			for _, c := range []*Conversation{{ConversationID: afterNotice}, {ConversationID: afterSaved, DisplayProtocol: before}} {
				if err := store.UpsertConversation(c); err != nil {
					t.Fatal(err)
				}
			}
			for _, m := range []*Message{
				{MessageID: afterNotice + " 1", ConversationID: afterNotice, TimestampMS: 1000, Status: notice},
				{MessageID: afterNotice + " 2", ConversationID: afterNotice, TimestampMS: 2000, Status: status},
				{MessageID: afterSaved, ConversationID: afterSaved, TimestampMS: 2000, Status: status},
			} {
				m.Body = "Notice"
				if err := store.UpsertMessage(m); err != nil {
					t.Fatal(err)
				}
			}
			want := labels[status]
			if want == "" {
				want = before
			}
			check := func(id, want string) {
				t.Helper()
				if c, err := store.GetConversation(id); err != nil || c.DisplayProtocol != want {
					t.Errorf("%s: conversation = %+v, %v; want %s", id, c, err, want)
				}
			}
			check(afterNotice, want)
			check(afterSaved, want)
			// The saved label is still there when the message turns out to be another kind.
			if err := store.UpsertMessage(&Message{MessageID: afterSaved, ConversationID: afterSaved, Body: "Notice", TimestampMS: 2000, Status: "INCOMING_COMPLETE"}); err != nil {
				t.Fatal(err)
			}
			check(afterSaved, before)
		}
	}
}

// Without an index of only the notices, each conversation in the list reads its
// whole history.
func TestDisplayProtocolUsesItsIndex(t *testing.T) {
	store := newTestStore(t)
	var index string
	if err := store.db.QueryRow(`SELECT sql FROM sqlite_master WHERE name = 'idx_messages_protocol_notice'`).Scan(&index); err != nil || !strings.HasSuffix(index, " WHERE "+isProtocolNotice) {
		t.Fatalf("the index covers more than the notices: %s, %v", index, err)
	}
	rows, err := store.db.Query(`EXPLAIN QUERY PLAN SELECT ` + conversationColumns + ` FROM conversations`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(plan, "\n"); !strings.Contains(got, "idx_messages_protocol_notice (conversation_id=?)") || strings.Contains(got, "TEMP B-TREE") {
		t.Fatalf("query plan:\n%s", got)
	}
}
