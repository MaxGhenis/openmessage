package importer

import (
	"fmt"
	"testing"

	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/v2keys"
)

// The import runs every 30 seconds over rows the live connection stored. It
// must not lose their mention flags or undo an edit.
func TestSignalDesktopImportKeepsMentionFlags(t *testing.T) {
	const (
		conversationID = "signal-group:group-1"
		sender         = "+15551230001"
	)
	type live struct{ mentionsMe, edited bool }
	tests := []struct {
		name    string
		live    *live  // nil when the live connection never stored the message
		desktop string // Desktop's mentionsMe column, as SQL
		want    bool
	}{
		{"both saw the mention", &live{mentionsMe: true}, "1", true},
		{"only the live connection saw it", &live{mentionsMe: true}, "0", true},
		{"only Desktop saw it", &live{}, "1", true},
		{"Desktop has the only copy", nil, "1", true},
		{"nobody was mentioned", &live{}, "0", false},
		{"Desktop has the only copy, no mention", nil, "0", false},
		{"an edit removed the mention", &live{edited: true}, "1", false},
		{"an edit added the mention", &live{mentionsMe: true, edited: true}, "0", true},
		{"Desktop has no value", nil, "NULL", false},
		{"Desktop has a malformed value", nil, "'bad'", false},
	}

	schema := signalTestSchema + signalTestMessagesTable + `
		INSERT INTO conversations (id, type, name, groupId, active_at) VALUES ('group', 'group', 'Group', 'group-1', 1);`
	ids := make([]string, len(tests))
	sourceIDs := make([]string, len(tests))
	for i, tt := range tests {
		sentAt := int64(1_700_000_000_000 + i)
		sourceIDs[i] = v2keys.SignalIncomingSourceID(conversationID, sender, sentAt)
		ids[i] = "signal:" + sourceIDs[i]
		schema += fmt.Sprintf(`
			INSERT INTO messages (id, conversationId, type, body, sent_at, received_at, source, json, mentionsMe)
			VALUES ('desktop-%d', 'group', 'incoming', 'hello', %d, %d, '%s', '{}', %s);`, i, sentAt, sentAt, sender, tt.desktop)
	}
	_, store := newSignalDesktopLinuxProfile(t, "closed", schema)
	for i, tt := range tests {
		if tt.live == nil {
			continue
		}
		if err := store.UpsertMessage(&db.Message{
			MessageID: ids[i], ConversationID: conversationID, SenderName: "Ann", SenderNumber: sender,
			Body: "hello", TimestampMS: int64(1_700_000_000_000 + i), Status: "received", SourcePlatform: "signal", SourceID: sourceIDs[i],
			MentionsMe: tt.live.mentionsMe, Edited: tt.live.edited,
		}); err != nil {
			t.Fatal(err)
		}
	}

	for pass := 1; pass <= 2; pass++ {
		result, err := (&SignalDesktop{SinceMS: -1}).ImportFromDB(store)
		if err != nil || len(result.Errors) > 0 {
			t.Fatalf("import %d: %+v, %v", pass, result, err)
		}
		messages, err := store.GetMessagesByConversation(conversationID, 100)
		if err != nil || len(messages) != len(tests) {
			t.Fatalf("import %d left %d messages, want %d: %v", pass, len(messages), len(tests), err)
		}
		for i, tt := range tests {
			message, err := store.GetMessageByID(ids[i])
			if err != nil || message == nil {
				t.Fatalf("%s: message = %v, %v", tt.name, message, err)
			}
			if message.MentionsMe != tt.want {
				t.Errorf("import %d, %s: mentions_me = %v, want %v", pass, tt.name, message.MentionsMe, tt.want)
			}
		}
	}
}
