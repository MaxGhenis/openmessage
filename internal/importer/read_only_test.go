package importer

import (
	"bytes"
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/maxghenis/openmessage/internal/db"
)

// closedAppDatabase returns a database whose rows are still in its write-ahead
// log, as an app that isn't running can leave it. A read-write reader would
// move the log into the database when it closes.
func closedAppDatabase(t *testing.T, seed string) string {
	t.Helper()
	live := filepath.Join(t.TempDir(), "live.db")
	app, err := sql.Open("sqlite", live)
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	app.SetMaxOpenConns(1)
	if _, err := app.Exec("PRAGMA journal_mode=WAL; PRAGMA wal_autocheckpoint=0;" + seed); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "Group Containers #1")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{"", "-wal"} {
		raw, err := os.ReadFile(live + suffix)
		if err != nil || len(raw) == 0 {
			t.Fatalf("read %s: %d bytes, %v", live+suffix, len(raw), err)
		}
		if err := os.WriteFile(filepath.Join(dir, "app.db"+suffix), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return filepath.Join(dir, "app.db")
}

func TestImportsLeaveAnotherAppsDatabaseUnchanged(t *testing.T) {
	const whatsAppSchema = `
		CREATE TABLE ZWACHATSESSION (Z_PK INTEGER PRIMARY KEY, ZCONTACTJID VARCHAR, ZPARTNERNAME VARCHAR, ZLASTMESSAGEDATE REAL, ZREMOVED INTEGER);
		CREATE TABLE ZWAGROUPMEMBER (Z_PK INTEGER PRIMARY KEY, ZCHATSESSION INTEGER, ZMEMBERJID VARCHAR, ZCONTACTNAME VARCHAR);
		CREATE TABLE ZWAMESSAGE (Z_PK INTEGER PRIMARY KEY, ZSTANZAID VARCHAR, ZTEXT VARCHAR, ZMESSAGEDATE REAL,
			ZISFROMME INTEGER, ZFROMJID VARCHAR, ZPUSHNAME VARCHAR, ZCHATSESSION INTEGER, ZMEDIAITEM INTEGER);
		CREATE TABLE ZWAMEDIAITEM (Z_PK INTEGER PRIMARY KEY, ZMEDIALOCALPATH VARCHAR);`
	for _, tt := range []struct {
		name string
		seed string
		run  func(t *testing.T, store *db.Store, path string)
	}{
		{"iMessage", `
			CREATE TABLE chat (ROWID INTEGER PRIMARY KEY, guid TEXT, display_name TEXT, style INTEGER);
			CREATE TABLE handle (ROWID INTEGER PRIMARY KEY, id TEXT, uncanonicalized_id TEXT);
			CREATE TABLE chat_handle_join (chat_id INTEGER, handle_id INTEGER);
			CREATE TABLE message (ROWID INTEGER PRIMARY KEY, guid TEXT, text TEXT, attributedBody BLOB, date INTEGER, is_from_me INTEGER, handle_id INTEGER);
			CREATE TABLE chat_message_join (chat_id INTEGER, message_id INTEGER);
			INSERT INTO chat VALUES (1, 'iMessage;-;+15550100100', '', 45);
			INSERT INTO handle VALUES (1, '+15550100100', 'Alice');
			INSERT INTO chat_handle_join VALUES (1, 1);
			INSERT INTO message VALUES (1, 'msg-1', 'hello', NULL, 700000000000000000, 0, 1);
			INSERT INTO chat_message_join VALUES (1, 1);`,
			func(t *testing.T, store *db.Store, path string) {
				result, err := (&IMessage{DBPath: path}).ImportFromDB(store)
				if err != nil || result.MessagesImported != 1 {
					t.Fatalf("import = %+v, %v; want 1 message", result, err)
				}
			}},
		{"WhatsApp", whatsAppSchema + `
			INSERT INTO ZWACHATSESSION VALUES (1, '15550000002@s.whatsapp.net', 'Bea', 1001, 0);
			INSERT INTO ZWAMESSAGE VALUES (1, 'stanza-1', 'hi', 1001, 0, '15550000002@s.whatsapp.net', '', 1, NULL);`,
			func(t *testing.T, store *db.Store, path string) {
				result, err := (&WhatsAppNative{DBPath: path, SinceMS: -1}).ImportFromDB(store)
				if err != nil || result.MessagesImported != 1 {
					t.Fatalf("import = %+v, %v; want 1 message", result, err)
				}
			}},
		{"WhatsApp media repair", whatsAppSchema + `
			INSERT INTO ZWAMEDIAITEM VALUES (7, 'Media/photo.jpg');
			INSERT INTO ZWAMESSAGE (Z_PK, ZSTANZAID, ZMEDIAITEM) VALUES (1, 'stanza-1', 7);`,
			func(t *testing.T, store *db.Store, path string) {
				media := filepath.Join(filepath.Dir(path), "Message", "Media")
				if err := os.MkdirAll(media, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(media, "photo.jpg"), []byte("jpeg"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := store.UpsertMessage(&db.Message{
					MessageID: "whatsapp:stanza-1", SourceID: "stanza-1", ConversationID: "whatsapp:bea",
					Body: "[Photo]", TimestampMS: 1, SourcePlatform: "whatsapp",
				}); err != nil {
					t.Fatal(err)
				}
				result, err := (&WhatsAppNative{DBPath: path}).RepairLegacyMediaPlaceholders(store)
				if err != nil || result.MessagesRepaired != 1 {
					t.Fatalf("repair = %+v, %v; want 1 message", result, err)
				}
			}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := closedAppDatabase(t, tt.seed)
			before := map[string][]byte{}
			for _, suffix := range []string{"", "-wal"} {
				raw, err := os.ReadFile(path + suffix)
				if err != nil {
					t.Fatal(err)
				}
				before[suffix] = raw
			}

			tt.run(t, testStore(t), path)

			for suffix, want := range before {
				got, err := os.ReadFile(path + suffix)
				if err != nil || !bytes.Equal(got, want) {
					t.Errorf("the import changed app.db%s: %d bytes before, %d after, %v", suffix, len(want), len(got), err)
				}
			}
		})
	}
}

// Opening a missing file read-write would create an empty database in the
// other app's folder.
func TestIMessageImportDoesNotCreateAMissingDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "chat.db")
	if _, err := (&IMessage{DBPath: path}).ImportFromDB(testStore(t)); err == nil {
		t.Error("import of a missing database succeeded")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("import left a file behind: %v", err)
	}
}
