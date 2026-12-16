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

func TestUpsertArchivedSignalMessageEditPrecedence(t *testing.T) {
	store, err := New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	base := func(body string, edited bool) *Message {
		return &Message{
			MessageID:      "signal:1000",
			ConversationID: "signal:+1",
			SenderNumber:   "+1",
			TimestampMS:    1_000,
			SourcePlatform: "signal",
			Body:           body,
			Edited:         edited,
		}
	}

	// New message with Desktop edit times records edited=true and all edit times.
	updated, err := store.UpsertArchivedSignalMessage(base("desktop v1", false), []int64{2_000, 3_000})
	if err != nil || updated {
		t.Fatalf("new insert: updated=%v, err=%v, want false, nil", updated, err)
	}
	got, err := store.GetMessageByID("signal:1000")
	if err != nil || got.Body != "desktop v1" || !got.Edited {
		t.Fatalf("stored = %+v, err=%v", got, err)
	}

	// Older or equal Desktop edit does not overwrite stored text, but merges times.
	updated, err = store.UpsertArchivedSignalMessage(base("stale desktop", true), []int64{1_500, 3_000})
	if err != nil || updated {
		t.Fatalf("stale/same edit: updated=%v, err=%v, want false, nil", updated, err)
	}
	got, _ = store.GetMessageByID("signal:1000")
	if got.Body != "desktop v1" || !got.Edited {
		t.Fatalf("after stale edit: body=%q edited=%v, want desktop v1, true", got.Body, got.Edited)
	}

	// Newer Desktop edit overwrites stored text and merges its edit time.
	updated, err = store.UpsertArchivedSignalMessage(base("desktop v2", true), []int64{4_000})
	if err != nil || !updated {
		t.Fatalf("newer edit: updated=%v, err=%v, want true, nil", updated, err)
	}
	got, _ = store.GetMessageByID("signal:1000")
	if got.Body != "desktop v2" || !got.Edited {
		t.Fatalf("after newer edit: body=%q edited=%v, want desktop v2, true", got.Body, got.Edited)
	}

	// Unedited Desktop copy does not overwrite a stored edited message.
	updated, err = store.UpsertArchivedSignalMessage(base("unedited desktop", false), nil)
	if err != nil || updated {
		t.Fatalf("unedited desktop: updated=%v, err=%v, want false, nil", updated, err)
	}
	got, _ = store.GetMessageByID("signal:1000")
	if got.Body != "desktop v2" || !got.Edited {
		t.Fatalf("after unedited desktop: body=%q edited=%v, want desktop v2, true", got.Body, got.Edited)
	}

	for _, at := range []int64{1_500, 2_000, 3_000, 4_000} {
		matches, err := store.SignalMessagesEditedAt("signal:+1", at)
		if err != nil || len(matches) != 1 || matches[0].MessageID != "signal:1000" {
			t.Fatalf("SignalMessagesEditedAt(%d) = %v, %v, want signal:1000", at, matches, err)
		}
	}
}

// Live can apply an edit without recording its time. Such a row keeps its
// text against any Desktop edit until a stored time says which is newer.
func TestUpsertArchivedSignalMessageKeepsAnEditOfUnknownAge(t *testing.T) {
	store, err := New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	live := &Message{MessageID: "signal:1000", ConversationID: "signal:+1", SenderNumber: "+1",
		TimestampMS: 1_000, SourcePlatform: "signal", Body: "live edit C", Edited: true}
	if err := store.UpsertMessage(live); err != nil {
		t.Fatal(err)
	}
	desktop := &Message{MessageID: "signal:1000", ConversationID: "signal:+1", SenderNumber: "+1",
		TimestampMS: 1_000, SourcePlatform: "signal", Body: "desktop edit B"}
	updated, err := store.UpsertArchivedSignalMessage(desktop, []int64{5_000})
	if err != nil || updated {
		t.Fatalf("Desktop edit over an edit of unknown age: updated=%v, err=%v, want false, nil", updated, err)
	}
	got, _ := store.GetMessageByID("signal:1000")
	if got.Body != "live edit C" || !got.Edited {
		t.Fatalf("body=%q edited=%v, want the live edit kept", got.Body, got.Edited)
	}
}
