package db

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestSignalMessagesEditedAtUsesItsIndex(t *testing.T) {
	store, err := New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	rows, err := store.db.Query("EXPLAIN QUERY PLAN "+signalMessagesEditedAtQuery, "c", ",1,")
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
	// Without it, an edit that names an edit reads the whole chat.
	if !strings.Contains(strings.Join(plan, "\n"), "idx_messages_signal_edits (conversation_id=?)") {
		t.Errorf("query plan doesn't use idx_messages_signal_edits:\n%s", strings.Join(plan, "\n"))
	}
}

// An edit's time stays with its message when another copy of the message is
// stored, and it names that message only by the whole time and in its own chat.
func TestSignalEditTimesNameTheirMessage(t *testing.T) {
	path := filepath.Join(t.TempDir(), "messages.db")
	store, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	original := func(id, conversation string) *Message {
		return &Message{MessageID: id, ConversationID: conversation, SenderNumber: "+1", TimestampMS: 1_000, SourcePlatform: "signal", Body: "A"}
	}
	edited := original("signal:1000", "signal:+1")
	edited.Body, edited.Edited = "B", true
	if err := store.UpsertSignalEdit(edited, 61_000, true); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertMessage(original("signal:1000", "signal:+1")); err != nil {
		t.Fatal(err)
	}
	if err := store.AddSignalEditTime("signal:1000", 121_000); err != nil {
		t.Fatal(err)
	}
	other := original("signal:other", "signal:+2")
	if err := store.UpsertSignalEdit(other, 61_000, true); err != nil {
		t.Fatal(err)
	}
	if err := store.AddSignalEditTime("signal:missing", 61_000); err != nil {
		t.Fatalf("a missing message: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if store, err = New(path); err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	for _, tc := range []struct {
		at   int64
		want string
	}{{61_000, "signal:1000"}, {121_000, "signal:1000"}, {1_000, ""}, {21_000, ""}} {
		got, err := store.SignalMessagesEditedAt("signal:+1", tc.at)
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, m := range got {
			ids = append(ids, m.MessageID)
		}
		if strings.Join(ids, " ") != tc.want {
			t.Errorf("edited at %d: %q, want %q", tc.at, ids, tc.want)
		}
	}
}

func TestSignalQuotedMessageID(t *testing.T) {
	const me, taylor, chat = "+15551230000", "+15551234567", "signal:+15551234567"
	store, err := New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	for _, m := range []*Message{
		// Taylor's comes first by ID, and mine by ID at 5_000.
		{MessageID: "signal:0a", ConversationID: chat, SenderNumber: taylor, TimestampMS: 1_000},
		{MessageID: "signal:1000", ConversationID: chat, SenderNumber: me, TimestampMS: 1_000, IsFromMe: true},
		{MessageID: "signal:5000", ConversationID: chat, SenderNumber: me, TimestampMS: 5_000, IsFromMe: true},
		{MessageID: "signal:fa", ConversationID: chat, SenderNumber: taylor, TimestampMS: 5_000},
		{MessageID: "signal:2000", ConversationID: chat, TimestampMS: 2_900, IsFromMe: true},
		{MessageID: "signal:3000", ConversationID: "signal-group:g", SenderNumber: me, TimestampMS: 3_900, IsFromMe: true},
	} {
		m.SourcePlatform = "signal"
		if err := store.UpsertMessage(m); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.AddSignalEditTime("signal:0a", 61_000); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		author string
		at     int64
		want   string
	}{
		{"mine, when Taylor's has a lower ID", me, 1_000, "signal:1000"},
		{"Taylor's, when mine has a lower ID", taylor, 5_000, "signal:fa"},
		{"mine, stored without its sender at a later time", me, 2_000, "signal:2000"},
		{"mine, in another chat", me, 3_000, ""},
		{"Taylor's, by the time of its edit", taylor, 61_000, "signal:0a"},
		{"mine, when Taylor edited then", me, 61_000, ""},
		{"Taylor's, when only mine was sent then", taylor, 2_000, ""},
		{"nobody's", "", 2_000, ""},
	} {
		got, err := store.SignalQuotedMessageID(chat, tc.author, tc.author == me, tc.at)
		if err != nil {
			t.Fatal(err)
		}
		if got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

// A database from before edit times were kept gains the column, and its
// messages start with none.
func TestSignalEditTimesColumnIsAddedToAnOldDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "messages.db")
	store, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertMessage(&Message{MessageID: "signal:1000", ConversationID: "signal:+1", SenderNumber: "+1", TimestampMS: 1_000, SourcePlatform: "signal", Body: "A"}); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{"DROP INDEX idx_messages_signal_edits", "ALTER TABLE messages DROP COLUMN signal_edit_times"} {
		if _, err := store.db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if store, err = New(path); err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	var times string
	if err := store.db.QueryRow("SELECT signal_edit_times FROM messages WHERE message_id = 'signal:1000'").Scan(&times); err != nil {
		t.Fatal(err)
	}
	if times != "" {
		t.Errorf("edit times = %q, want none", times)
	}
	if err := store.AddSignalEditTime("signal:1000", 61_000); err != nil {
		t.Fatal(err)
	}
	got, err := store.SignalMessagesEditedAt("signal:+1", 61_000)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].MessageID != "signal:1000" {
		t.Errorf("edited at 61000: %v, want signal:1000", got)
	}
}
