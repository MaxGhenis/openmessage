package importer

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/maxghenis/openmessage/internal/db"
)

// makeAttributedBody builds a minimal streamtyped-style attributedBody blob
// with the given text using a single-byte length (text < 128 bytes).
func makeAttributedBody(text string) []byte {
	blob := []byte("streamtyped\x81\xe8\x03\x84\x01@\x84\x84\x84NSMutableAttributedString\x00")
	blob = append(blob, []byte("\x84\x84NSString\x01\x94\x84\x01+")...)
	blob = append(blob, byte(len(text)))
	blob = append(blob, []byte(text)...)
	return blob
}

func TestDecodeAttributedBody(t *testing.T) {
	t.Run("short text", func(t *testing.T) {
		got := decodeAttributedBody(makeAttributedBody("Hello there"))
		if got != "Hello there" {
			t.Errorf("got %q, want %q", got, "Hello there")
		}
	})

	t.Run("unicode text", func(t *testing.T) {
		want := "héllo 👋 wörld"
		got := decodeAttributedBody(makeAttributedBody(want))
		if got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	})

	t.Run("two-byte length (>127 bytes)", func(t *testing.T) {
		text := ""
		for i := 0; i < 200; i++ {
			text += "x"
		}
		blob := []byte("\x84\x84NSString\x01\x94\x84\x01+\x81")
		blob = append(blob, byte(len(text)&0xff), byte(len(text)>>8))
		blob = append(blob, []byte(text)...)
		if got := decodeAttributedBody(blob); got != text {
			t.Errorf("two-byte length: got %d chars, want %d", len(got), len(text))
		}
	})

	t.Run("no NSString marker returns empty", func(t *testing.T) {
		if got := decodeAttributedBody([]byte("garbage data with no marker")); got != "" {
			t.Errorf("expected empty, got %q", got)
		}
	})

	t.Run("length past end returns empty (no panic)", func(t *testing.T) {
		blob := []byte("\x84\x84NSString\x01\x94\x84\x01+\x7f") // claims 127 bytes but none follow
		if got := decodeAttributedBody(blob); got != "" {
			t.Errorf("expected empty for truncated blob, got %q", got)
		}
	})

	t.Run("empty blob returns empty", func(t *testing.T) {
		if got := decodeAttributedBody(nil); got != "" {
			t.Errorf("expected empty, got %q", got)
		}
	})
}

func TestIMessageImportFromDBWithParticipantsDoesNotDeadlock(t *testing.T) {
	chatDBPath := filepath.Join(t.TempDir(), "chat.db")
	chatDB, err := sql.Open("sqlite", chatDBPath)
	if err != nil {
		t.Fatalf("open temp chat.db: %v", err)
	}
	schema := `
		CREATE TABLE chat (ROWID INTEGER PRIMARY KEY, guid TEXT, display_name TEXT, style INTEGER);
		CREATE TABLE handle (ROWID INTEGER PRIMARY KEY, id TEXT, uncanonicalized_id TEXT);
		CREATE TABLE chat_handle_join (chat_id INTEGER, handle_id INTEGER);
		CREATE TABLE message (ROWID INTEGER PRIMARY KEY, guid TEXT, text TEXT, attributedBody BLOB, date INTEGER, is_from_me INTEGER, handle_id INTEGER);
		CREATE TABLE chat_message_join (chat_id INTEGER, message_id INTEGER);
		INSERT INTO chat (ROWID, guid, display_name, style) VALUES (1, 'iMessage;-;+15550100100', '', 45);
		INSERT INTO handle (ROWID, id, uncanonicalized_id) VALUES (1, '+15550100100', 'Alice');
		INSERT INTO chat_handle_join (chat_id, handle_id) VALUES (1, 1);
		INSERT INTO message (ROWID, guid, text, attributedBody, date, is_from_me, handle_id)
			VALUES (1, 'msg-1', 'hello from imessage', NULL, 700000000000000000, 0, 1);
		INSERT INTO chat_message_join (chat_id, message_id) VALUES (1, 1);
	`
	if _, err := chatDB.Exec(schema); err != nil {
		chatDB.Close()
		t.Fatalf("seed temp chat.db: %v", err)
	}
	if err := chatDB.Close(); err != nil {
		t.Fatalf("close temp chat.db: %v", err)
	}

	store, err := db.New(":memory:")
	if err != nil {
		t.Fatalf("db.New: %v", err)
	}
	defer store.Close()

	type importOutcome struct {
		res *ImportResult
		err error
	}
	done := make(chan importOutcome, 1)
	go func() {
		res, err := (&IMessage{DBPath: chatDBPath, MyName: "Me"}).ImportFromDB(store)
		done <- importOutcome{res: res, err: err}
	}()

	var outcome importOutcome
	select {
	case outcome = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("ImportFromDB deadlocked with SetMaxOpenConns(1)")
	}
	if outcome.err != nil {
		t.Fatalf("ImportFromDB: %v", outcome.err)
	}
	if outcome.res.ConversationsCreated != 1 || outcome.res.MessagesImported != 1 {
		t.Fatalf("ImportFromDB result = %+v, want 1 conversation and 1 message", outcome.res)
	}
	conv, err := store.GetConversation("imessage:iMessage;-;+15550100100")
	if err != nil || conv == nil {
		t.Fatalf("GetConversation = %v, %v", conv, err)
	}
	if conv.Name != "Alice" {
		t.Fatalf("conversation name = %q, want %q", conv.Name, "Alice")
	}
}

func TestIMessageImportFromDBIncrementalWindowAndDedup(t *testing.T) {
	chatDBPath := filepath.Join(t.TempDir(), "chat.db")
	chatDB, err := sql.Open("sqlite", chatDBPath)
	if err != nil {
		t.Fatalf("open temp chat.db: %v", err)
	}
	oldDate := int64(700_000_000) * 1_000_000_000    // 2023-03-09
	recentDate := int64(700_010_000) * 1_000_000_000 // +10,000s (~2.7h later, well past 5m overlap)
	schema := `
		CREATE TABLE chat (ROWID INTEGER PRIMARY KEY, guid TEXT, display_name TEXT, style INTEGER);
		CREATE TABLE handle (ROWID INTEGER PRIMARY KEY, id TEXT, uncanonicalized_id TEXT);
		CREATE TABLE chat_handle_join (chat_id INTEGER, handle_id INTEGER);
		CREATE TABLE message (ROWID INTEGER PRIMARY KEY, guid TEXT, text TEXT, attributedBody BLOB, date INTEGER, is_from_me INTEGER, handle_id INTEGER);
		CREATE TABLE chat_message_join (chat_id INTEGER, message_id INTEGER);
		INSERT INTO chat (ROWID, guid, display_name, style) VALUES
			(1, 'iMessage;-;+15550100100', 'Alice', 45),
			(2, 'iMessage;-;+15550100200', 'Bob', 45);
		INSERT INTO handle (ROWID, id, uncanonicalized_id) VALUES
			(1, '+15550100100', 'Alice'),
			(2, '+15550100200', 'Bob');
		INSERT INTO chat_handle_join (chat_id, handle_id) VALUES (1, 1), (2, 2);
	`
	if _, err := chatDB.Exec(schema); err != nil {
		chatDB.Close()
		t.Fatalf("create temp chat.db schema: %v", err)
	}
	if _, err := chatDB.Exec(
		`INSERT INTO message (ROWID, guid, text, attributedBody, date, is_from_me, handle_id) VALUES
			(1, 'msg-old', 'old message', NULL, ?, 0, 1),
			(2, 'msg-recent', 'recent message', NULL, ?, 0, 2)`,
		oldDate, recentDate,
	); err != nil {
		chatDB.Close()
		t.Fatalf("seed messages: %v", err)
	}
	if _, err := chatDB.Exec(`INSERT INTO chat_message_join (chat_id, message_id) VALUES (1, 1), (2, 2)`); err != nil {
		chatDB.Close()
		t.Fatalf("link messages: %v", err)
	}

	store, err := db.New(":memory:")
	if err != nil {
		chatDB.Close()
		t.Fatalf("db.New: %v", err)
	}
	defer store.Close()

	// First pass: empty store runs a full import.
	first, err := (&IMessage{DBPath: chatDBPath, MyName: "Me"}).ImportFromDB(store)
	if err != nil {
		chatDB.Close()
		t.Fatalf("first ImportFromDB: %v", err)
	}
	if first.ConversationsCreated != 2 || first.MessagesImported != 2 || first.MessagesDuplicate != 0 {
		chatDB.Close()
		t.Fatalf("first ImportFromDB = %+v, want 2 convs, 2 imported, 0 duplicate", first)
	}

	// Second pass with no changes: old chat is skipped via the 5-minute window and
	// the recent in-window message is counted as duplicate instead of imported.
	second, err := (&IMessage{DBPath: chatDBPath, MyName: "Me"}).ImportFromDB(store)
	if err != nil {
		chatDB.Close()
		t.Fatalf("second ImportFromDB: %v", err)
	}
	if second.ConversationsCreated != 0 || second.MessagesImported != 0 || second.MessagesDuplicate != 1 {
		chatDB.Close()
		t.Fatalf("second ImportFromDB = %+v, want 0 convs, 0 imported, 1 duplicate", second)
	}

	// Editing an in-window message counts as imported/updated.
	if _, err := chatDB.Exec(`UPDATE message SET text = 'recent message edited' WHERE guid = 'msg-recent'`); err != nil {
		chatDB.Close()
		t.Fatalf("update recent message: %v", err)
	}
	edited, err := (&IMessage{DBPath: chatDBPath, MyName: "Me"}).ImportFromDB(store)
	if err != nil {
		chatDB.Close()
		t.Fatalf("edited ImportFromDB: %v", err)
	}
	if edited.ConversationsCreated != 0 || edited.MessagesImported != 1 || edited.MessagesDuplicate != 0 {
		chatDB.Close()
		t.Fatalf("edited ImportFromDB = %+v, want 0 convs, 1 imported, 0 duplicate", edited)
	}

	// An older backdated message outside the 5-minute window is skipped by default
	// incremental sync, and recovered by an explicit full sync (SinceMS: -1).
	if _, err := chatDB.Exec(
		`INSERT INTO message (ROWID, guid, text, attributedBody, date, is_from_me, handle_id) VALUES (3, 'msg-missed', 'older missed', NULL, ?, 0, 1)`,
		oldDate+1_000_000_000,
	); err != nil {
		chatDB.Close()
		t.Fatalf("insert older message: %v", err)
	}
	if _, err := chatDB.Exec(`INSERT INTO chat_message_join (chat_id, message_id) VALUES (1, 3)`); err != nil {
		chatDB.Close()
		t.Fatalf("link older message: %v", err)
	}
	if err := chatDB.Close(); err != nil {
		t.Fatalf("close temp chat.db: %v", err)
	}

	inc, err := (&IMessage{DBPath: chatDBPath, MyName: "Me"}).ImportFromDB(store)
	if err != nil {
		t.Fatalf("incremental ImportFromDB: %v", err)
	}
	if inc.MessagesImported != 0 || inc.MessagesDuplicate != 1 {
		t.Fatalf("incremental ImportFromDB = %+v, want 0 imported, 1 duplicate", inc)
	}

	full, err := (&IMessage{DBPath: chatDBPath, MyName: "Me", SinceMS: -1}).ImportFromDB(store)
	if err != nil {
		t.Fatalf("full ImportFromDB: %v", err)
	}
	if full.ConversationsCreated != 0 || full.MessagesImported != 1 || full.MessagesDuplicate != 2 {
		t.Fatalf("full ImportFromDB = %+v, want 0 convs, 1 imported, 2 duplicates", full)
	}
}
