package sqlite

import (
	"database/sql"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const startReadChecksum = "5e9506a90fecb7eb30c251ae82dc46e510c59f0bf0d72442329352ece9725cac"

// TestStartReadMigrationMovesEachChatToItsNewestMessage runs migration 0015 on
// a version 14 store. The stored messages of each chat are at 1000 and 2000 ms,
// and two chats have none. Account a's device was created at 500, before them, and
// account b's at 3000, after them.
func TestStartReadMigrationMovesEachChatToItsNewestMessage(t *testing.T) {
	position := slices.IndexFunc(embeddedMigrations, func(m migration) bool { return m.name == "start_read" })
	if position < 0 {
		t.Fatal("embedded migrations have no start_read")
	}
	if got := embeddedMigrations[position].checksumSHA256; got != startReadChecksum {
		t.Fatalf("start_read checksum = %s, want pinned %s", got, startReadChecksum)
	}
	path := filepath.Join(t.TempDir(), "store.sqlite3")
	openStoreAtVersion(t, path, position)
	database, err := sql.Open("sqlite", storeDSN(path))
	if err != nil {
		t.Fatalf("sql.Open(): %v", err)
	}
	old := &Store{db: database}
	_, err = database.Exec(`UPDATE store_metadata SET created_at_ms = 1`)
	mustRepositoryWrite(t, "date the store", err)
	for _, device := range []struct {
		id, account string
		kind        DeviceKind
		current     bool
		createdMS   int64
	}{
		{"a-spare", "account-a", DeviceKindLocalInstallation, false, 4000},
		{"z-current", "account-a", DeviceKindLocalInstallation, true, 500},
		{"b-2", "account-b", DeviceKindLocalInstallation, false, 4000},
		{"b-1", "account-b", DeviceKindLocalInstallation, false, 3000},
		{"phone", "account-c", DeviceKindRemoteEndpoint, false, 500},
	} {
		seedMessageAccount(t, old, device.account, "signal")
		mustRepositoryWrite(t, "UpsertDevice", old.UpsertDevice(Device{
			DeviceID: device.id, AccountID: device.account, Kind: device.kind, State: DeviceStateActive,
			IsCurrent: device.current, CreatedAtMS: device.createdMS, UpdatedAtMS: device.createdMS,
		}))
	}
	for _, chat := range []struct{ id, account string }{
		{"old-cursor", "account-a"}, {"later-cursor", "account-a"}, {"no-cursor", "account-a"},
		{"empty", "account-a"}, {"empty-cursor", "account-a"}, {"second-account", "account-b"}, {"no-device", "account-c"},
	} {
		_, err := database.Exec(`
			INSERT INTO conversations (
				conversation_id, account_id, remote_conversation_id, kind, created_at_ms, updated_at_ms
			) VALUES (?, ?, ?, 'direct', 1, 1)
		`, chat.id, chat.account, "remote-"+chat.id)
		mustRepositoryWrite(t, "insert conversation", err)
		if strings.HasPrefix(chat.id, "empty") {
			continue
		}
		for id, atMS := range map[string]int64{chat.id + "-1": 1000, chat.id + "-2": 2000} {
			_, err := database.Exec(`
				INSERT INTO messages (
					message_id, conversation_id, account_id, remote_message_id,
					direction, occurred_at_ms, created_at_ms, updated_at_ms
				) VALUES (?, ?, ?, ?, 'incoming', ?, 1, 1)
			`, id, chat.id, chat.account, id, atMS)
			mustRepositoryWrite(t, "insert message", err)
		}
	}
	for _, cursor := range []ReadCursor{
		{DeviceID: "z-current", ConversationID: "old-cursor", LastReadMessageID: stringPointer("old-cursor-1"), LastReadAtMS: 1000},
		{DeviceID: "a-spare", ConversationID: "old-cursor"},
		{DeviceID: "z-current", ConversationID: "later-cursor", LastReadAtMS: 9000},
		{DeviceID: "z-current", ConversationID: "empty-cursor"},
	} {
		cursor.AccountID, cursor.UpdatedAtMS = "account-a", 1
		mustRepositoryWrite(t, "UpsertReadCursor", old.UpsertReadCursor(cursor))
	}
	if err := database.Close(); err != nil {
		t.Fatalf("close version 14 store: %v", err)
	}

	store, err := Open(path)
	if err != nil {
		t.Fatalf("Open(version 14): %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	want := []string{
		"a-spare old-cursor none 0",
		"b-1 second-account none 3000",
		"z-current empty none 500",
		"z-current empty-cursor none 500",
		"z-current later-cursor none 9000",
		"z-current no-cursor none 2000",
		"z-current old-cursor none 2000",
	}
	if got := storedReadCursors(t, store); !slices.Equal(got, want) {
		t.Fatalf("cursors after 0015 = %q, want %q", got, want)
	}
}

func TestStartReadMigrationWritesNothingToAnEmptyStore(t *testing.T) {
	if got := storedReadCursors(t, openRepositoryTestStore(t)); len(got) != 0 {
		t.Fatalf("cursors in a new store = %q, want none", got)
	}
}

func storedReadCursors(t *testing.T, store *Store) []string {
	t.Helper()
	rows, err := store.db.Query(`
		SELECT device_id || ' ' || conversation_id || ' ' || COALESCE(last_read_message_id, 'none') || ' ' || last_read_at_ms
		FROM read_cursors
		ORDER BY device_id, conversation_id
	`)
	if err != nil {
		t.Fatalf("read cursors: %v", err)
	}
	cursors, err := collectRows(rows, func(row rowScanner) (string, error) {
		var cursor string
		err := row.Scan(&cursor)
		return cursor, err
	})
	if err != nil {
		t.Fatalf("read cursors: %v", err)
	}
	return cursors
}
