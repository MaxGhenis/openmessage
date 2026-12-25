//go:build unix

package importer

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/v2keys"
)

// On a Mac the import runs every 30 seconds over rows the live connection
// stored. It must not lose their mention flags or undo an edit.
func TestSignalDesktopImportKeepsMentionFlags(t *testing.T) {
	const (
		conversationID = "signal-group:group-1"
		sender         = "+15551230001"
		startMS        = int64(1_700_000_000_000)
	)
	type live struct{ mentionsMe, edited bool }
	tests := []struct {
		name    string
		live    *live  // nil when the live connection never stored the message
		desktop string // Desktop's mentionsMe column, as SQL
		edited  bool   // whether Desktop saw an edit, which leaves mentionsMe as it was
		want    bool
	}{
		{"both saw the mention", &live{mentionsMe: true}, "1", false, true},
		{"only the live connection saw it", &live{mentionsMe: true}, "0", false, true},
		{"only Desktop saw it", &live{}, "1", false, true},
		{"nobody was mentioned", &live{}, "0", false, false},
		{"an edit removed the mention", &live{edited: true}, "1", true, false},
		{"an edit removed it and Desktop hasn't seen that yet", &live{edited: true}, "1", false, false},
		{"an edit added the mention", &live{mentionsMe: true, edited: true}, "0", true, true},
		{"an edit kept it and Desktop hasn't seen that yet", &live{mentionsMe: true, edited: true}, "1", false, true},
		{"Desktop has the only copy", nil, "1", false, true},
		{"Desktop has the only copy, no mention", nil, "0", false, false},
		{"Desktop has the only copy, edited", nil, "1", true, false},
		{"Desktop has no value", nil, "NULL", false, false},
		{"Desktop has text", nil, "'bad'", false, false},
		{"Desktop has 2", nil, "2", false, false},
		{"Desktop has -1", nil, "-1", false, false},
	}

	schema := signalTestSchema + signalTestMessagesTable + `
		INSERT INTO conversations (id, type, name, groupId, active_at) VALUES ('group', 'group', 'Group', 'group-1', 1);`
	ids := make([]string, len(tests))
	sourceIDs := make([]string, len(tests))
	for i, tt := range tests {
		sentAt := startMS + int64(i)
		sourceIDs[i] = v2keys.SignalIncomingSourceID(conversationID, sender, sentAt)
		ids[i] = "signal:" + sourceIDs[i]
		json := "{}"
		if tt.edited {
			json = fmt.Sprintf(`{"editMessageTimestamp":%d}`, sentAt+500)
		}
		schema += fmt.Sprintf(`
			INSERT INTO messages (id, conversationId, type, body, sent_at, received_at, source, json, mentionsMe)
			VALUES ('desktop-%d', 'group', 'incoming', 'hello', %d, %d, '%s', '%s', %s);`, i, sentAt, sentAt, sender, json, tt.desktop)
	}

	for _, mode := range []struct {
		name, state, goos string
		sinceMS           int64
	}{
		{"a full import on Linux", "closed", "linux", -1},
		{"the regular import on a Mac", "running", "darwin", 0},
	} {
		t.Run(mode.name, func(t *testing.T) {
			dbPath, store := newSignalDesktopLinuxProfile(t, mode.state, schema)
			desktop := &SignalDesktop{SupportDir: filepath.Dir(filepath.Dir(dbPath)), SinceMS: mode.sinceMS}
			if mode.goos == "darwin" {
				addon := os.Getenv("OPENMESSAGES_SIGNAL_ADDON_PATH")
				goos, addonFn, keyFn := signalDesktopGOOS, signalDesktopAddonPathFn, signalDesktopSQLKeyFn
				t.Cleanup(func() { signalDesktopGOOS, signalDesktopAddonPathFn, signalDesktopSQLKeyFn = goos, addonFn, keyFn })
				signalDesktopGOOS = "darwin"
				signalDesktopAddonPathFn = func() (string, error) { return addon, nil }
				signalDesktopSQLKeyFn = func(string) (string, error) { return signalTestKey, nil }
				t.Setenv("OPENMESSAGE_TEST_EXPECT_SNAPSHOT", "0")
			}
			for i, tt := range tests {
				if tt.live == nil {
					continue
				}
				if err := store.UpsertMessage(&db.Message{
					MessageID: ids[i], ConversationID: conversationID, SenderName: "Ann", SenderNumber: sender,
					Body: "hello", TimestampMS: startMS + int64(i), Status: "received", SourcePlatform: "signal", SourceID: sourceIDs[i],
					MentionsMe: tt.live.mentionsMe, Edited: tt.live.edited,
				}); err != nil {
					t.Fatal(err)
				}
			}

			for pass := 1; pass <= 2; pass++ {
				result, err := desktop.ImportFromDB(store)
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
		})
	}
}
