package importer

import (
	"database/sql"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/v2keys"
)

// nodeSQLiteAddon stands in for Signal's native SQLCipher addon, so the real
// export script can read an unencrypted database.
const nodeSQLiteAddon = `
const { DatabaseSync } = require('node:sqlite');
exports.databaseOpen = (path) => new DatabaseSync(path);
exports.databaseClose = (db) => db.close();
exports.databaseInitTokenizer = () => {};
exports.statementNew = (db, query) => ({ statement: db.prepare(query), rows: [] });
exports.statementStep = (s, params) => {
  if (params !== null) s.rows = s.statement.all(...(params || []));
  const row = s.rows.shift();
  return row && [...Object.keys(row), ...Object.values(row)];
};
`

// newSignalDesktopDatabase creates a database with the tables and columns the
// export script reads, and makes ImportFromDB run that script against it.
func newSignalDesktopDatabase(t *testing.T) (supportDir string, desktop *sql.DB) {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	if out, err := exec.Command(node, "-e", "require('node:sqlite')").CombinedOutput(); err != nil {
		t.Skipf("this node has no node:sqlite module: %v: %s", err, out)
	}

	dir := t.TempDir()
	supportDir = filepath.Join(dir, "Signal")
	if err := os.MkdirAll(filepath.Join(supportDir, "sql"), 0o700); err != nil {
		t.Fatal(err)
	}
	addonPath := filepath.Join(dir, "addon.cjs")
	if err := os.WriteFile(addonPath, []byte(nodeSQLiteAddon), 0o600); err != nil {
		t.Fatal(err)
	}
	desktop, err = sql.Open("sqlite", filepath.Join(supportDir, "sql", "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { desktop.Close() })
	if _, err := desktop.Exec(`
		CREATE TABLE conversations (
			id TEXT PRIMARY KEY, type TEXT, name TEXT, profileName TEXT, profileFamilyName TEXT, profileFullName TEXT,
			e164 TEXT, serviceId TEXT, groupId TEXT, members TEXT, active_at INTEGER
		);
		CREATE TABLE messages (
			id TEXT PRIMARY KEY, conversationId TEXT, type TEXT, body TEXT, sent_at INTEGER, received_at INTEGER,
			source TEXT, sourceServiceId TEXT, json TEXT, mentionsMe INTEGER NOT NULL DEFAULT 0
		);
		CREATE TABLE message_attachments (messageId TEXT, contentType TEXT, path TEXT, fileName TEXT, caption TEXT);
	`); err != nil {
		t.Fatal(err)
	}

	originalNodePath, originalAddonPath, originalSQLKey := signalDesktopNodePathFn, signalDesktopAddonPathFn, signalDesktopSQLKeyFn
	t.Cleanup(func() {
		signalDesktopNodePathFn, signalDesktopAddonPathFn, signalDesktopSQLKeyFn = originalNodePath, originalAddonPath, originalSQLKey
	})
	signalDesktopNodePathFn = func() (string, error) { return node, nil }
	signalDesktopAddonPathFn = func() (string, error) { return addonPath, nil }
	signalDesktopSQLKeyFn = func(string) (string, error) { return "deadbeef", nil }
	return supportDir, desktop
}

// The Signal Desktop import rewrites rows that the live connection stored, and
// it runs every 30 seconds. It must not clear their mention flags.
func TestSignalDesktopImportKeepsMentionFlags(t *testing.T) {
	const (
		conversationID = "signal-group:group-1"
		sender         = "+15551234567"
	)
	type live struct{ mentionsMe, edited bool }
	tests := []struct {
		name    string
		live    *live // nil when the live connection never stored the message
		desktop int   // Desktop's mentionsMe column
		want    bool
	}{
		{"both saw the mention", &live{mentionsMe: true}, 1, true},
		{"only the live connection saw it", &live{mentionsMe: true}, 0, true},
		{"only Desktop saw it", &live{}, 1, true},
		{"Desktop has the only copy", nil, 1, true},
		{"nobody was mentioned", &live{}, 0, false},
		{"Desktop has the only copy, no mention", nil, 0, false},
		{"an edit removed the mention", &live{edited: true}, 1, false},
		{"an edit added the mention", &live{mentionsMe: true, edited: true}, 0, true},
	}

	supportDir, desktop := newSignalDesktopDatabase(t)
	store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err := desktop.Exec(`
		INSERT INTO conversations (id, type, name, e164, serviceId, groupId, active_at) VALUES
			('taylor', 'private', 'Taylor', ?, 'cdebb474-9b7a-4cb5-8bbc-b0ce740a513a', NULL, 1),
			('group', 'group', 'Group', NULL, NULL, 'group-1', 1)
	`, sender); err != nil {
		t.Fatal(err)
	}
	ids := make([]string, len(tests))
	for i, tt := range tests {
		sentAt := int64(1_700_000_000_000 + i)
		// Both writers derive this ID, so the import updates the live row.
		sourceID := v2keys.SignalIncomingSourceID(conversationID, sender, sentAt)
		ids[i] = "signal:" + sourceID
		if tt.live != nil {
			if err := store.UpsertMessage(&db.Message{
				MessageID: ids[i], ConversationID: conversationID, SenderName: "Taylor", SenderNumber: sender,
				Body: "hello", TimestampMS: sentAt, Status: "received", SourcePlatform: "signal", SourceID: sourceID,
				MentionsMe: tt.live.mentionsMe, Edited: tt.live.edited,
			}); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := desktop.Exec(`
			INSERT INTO messages (id, conversationId, type, body, sent_at, received_at, source, json, mentionsMe)
			VALUES (?, 'group', 'incoming', 'hello', ?, ?, ?, '{}', ?)
		`, ids[i], sentAt, sentAt, sender, tt.desktop); err != nil {
			t.Fatal(err)
		}
	}

	for pass := 1; pass <= 2; pass++ {
		result, err := (&SignalDesktop{SupportDir: supportDir, MyAddress: "+15550001111", SinceMS: -1}).ImportFromDB(store)
		if err != nil {
			t.Fatal(err)
		}
		if len(result.Errors) > 0 {
			t.Fatalf("import %d: %v", pass, result.Errors)
		}
		messages, err := store.GetMessagesByConversation(conversationID, 100)
		if err != nil {
			t.Fatal(err)
		}
		if len(messages) != len(tests) {
			t.Fatalf("import %d left %d messages, want %d", pass, len(messages), len(tests))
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
