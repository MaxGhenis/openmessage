package importer

import (
	"database/sql"
	"path/filepath"
	"testing"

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

	res, err := (&IMessage{DBPath: chatDBPath, MyName: "Me"}).ImportFromDB(store)
	if err != nil {
		t.Fatalf("ImportFromDB: %v", err)
	}
	if res.ConversationsCreated != 1 || res.MessagesImported != 1 {
		t.Fatalf("ImportFromDB result = %+v, want 1 conversation and 1 message", res)
	}
	conv, err := store.GetConversation("imessage:iMessage;-;+15550100100")
	if err != nil || conv == nil {
		t.Fatalf("GetConversation = %v, %v", conv, err)
	}
	if conv.Name != "Alice" {
		t.Fatalf("conversation name = %q, want %q", conv.Name, "Alice")
	}
}
