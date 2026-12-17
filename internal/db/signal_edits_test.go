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

// Desktop's copy is stored unedited with its edit times while its text is the
// one stored. Once live edits the row, Desktop's copy changes neither the text
// nor the times, however new its edit: live writes an edit's text before its
// time, so a stored time can't say which edit is newer.
func TestUpsertArchivedSignalMessageNeverReplacesAnEdit(t *testing.T) {
	store, err := New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	desktop := func(body string) *Message {
		return &Message{MessageID: "signal:1000", ConversationID: "signal:+1", SenderNumber: "+1",
			TimestampMS: 1_000, SourcePlatform: "signal", Body: body}
	}
	editedAt := func(at int64) bool {
		t.Helper()
		matches, err := store.SignalMessagesEditedAt("signal:+1", at)
		if err != nil {
			t.Fatal(err)
		}
		return len(matches) == 1 && matches[0].MessageID == "signal:1000"
	}
	check := func(step, body string, edited bool) {
		t.Helper()
		got, err := store.GetMessageByID("signal:1000")
		if err != nil || got == nil || got.Body != body || got.Edited != edited {
			t.Fatalf("%s: stored = %+v, %v; want %q, edited=%v", step, got, err, body, edited)
		}
	}

	updated, err := store.UpsertArchivedSignalMessage(desktop("desktop v1"), []int64{2_000, 3_000})
	if err != nil || updated {
		t.Fatalf("new message: updated=%v, err=%v, want false, nil", updated, err)
	}
	check("new message", "desktop v1", false)
	if !editedAt(2_000) || !editedAt(3_000) {
		t.Fatal("a new message lost Desktop's edit times")
	}

	updated, err = store.UpsertArchivedSignalMessage(desktop("desktop v2"), []int64{4_000})
	if err != nil || !updated {
		t.Fatalf("newer Desktop text: updated=%v, err=%v, want true, nil", updated, err)
	}
	check("newer Desktop text", "desktop v2", false)
	if !editedAt(4_000) {
		t.Fatal("an unedited row lost Desktop's edit time")
	}

	updated, err = store.UpsertArchivedSignalMessage(desktop("desktop v2"), []int64{4_000})
	if err != nil || updated {
		t.Fatalf("same copy again: updated=%v, err=%v, want false, nil", updated, err)
	}

	if err := store.EditMessage("signal:1000", "live C"); err != nil {
		t.Fatal(err)
	}
	updated, err = store.UpsertArchivedSignalMessage(desktop("desktop v3"), []int64{9_000})
	if err != nil || updated {
		t.Fatalf("Desktop copy over a live edit: updated=%v, err=%v, want false, nil", updated, err)
	}
	check("after a live edit", "live C", true)
	if editedAt(9_000) {
		t.Fatal("Desktop's edit time went on a row live had edited")
	}
}

// When live holds a message under another ID than Desktop's copy, the startup
// cleanup must keep live's edit, even when Desktop's copy has longer text.
func TestSignalStartupCleanupKeepsALiveEditOverDesktopsCopy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "messages.db")
	store, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpsertArchivedSignalMessage(&Message{MessageID: "signal:desktop-copy",
		ConversationID: "signal:+1", SenderNumber: "+1", TimestampMS: 1_000, SourcePlatform: "signal",
		Body: "the longer text Desktop kept"}, []int64{2_000}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertMessage(&Message{MessageID: "signal:1000", ConversationID: "signal:+1",
		SenderNumber: "+1", TimestampMS: 1_000, SourcePlatform: "signal", Body: "C", Edited: true}); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = New(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if got, err := store.GetMessageByID("signal:1000"); err != nil || got == nil || got.Body != "C" {
		t.Fatalf("live edit after restart = %+v, %v; want C", got, err)
	}
	if got, _ := store.GetMessageByID("signal:desktop-copy"); got != nil {
		t.Fatalf("Desktop's copy survived the cleanup: %+v", got)
	}
}
