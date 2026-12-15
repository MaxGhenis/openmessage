package db

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestSignalMessagesNamedByUsesItsIndexes(t *testing.T) {
	store, err := New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	rows, err := store.db.Query("EXPLAIN QUERY PLAN "+signalMessagesNamedByQuery, "c", 1, "c", ",1,", "c", "signal:1")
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
	// Without the second index, every edit and reaction reads the whole chat.
	for _, index := range []string{"idx_messages_conv_ts (conversation_id=? AND timestamp_ms=?)", "idx_messages_signal_edits (conversation_id=?)"} {
		if !strings.Contains(strings.Join(plan, "\n"), index) {
			t.Errorf("query plan doesn't use %s:\n%s", index, strings.Join(plan, "\n"))
		}
	}
}

// Two copies of one message can each have some of its edits. The cleanup at
// startup keeps the copy with the latest one, even if its text is shorter.
func TestStartupKeepsTheCopyWithTheLatestSignalEdit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "messages.db")
	store, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	const start = int64(1_700_000_000_000)
	for id, edit := range map[string]struct {
		body  string
		times []int64
	}{
		"signal:a": {"a longer text from an earlier edit", []int64{start + 2_000}},
		"signal:b": {"the latest", []int64{start + 1_000, start + 3_000}},
		"signal:c": {"the longest text, from an edit whose time isn't known", nil},
	} {
		if err := store.UpsertSignalMessage(&Message{
			MessageID: id, ConversationID: "signal:+1", SenderNumber: "+1", TimestampMS: start, SourcePlatform: "signal", Body: edit.body, Edited: true,
		}, edit.times...); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if store, err = New(path); err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	kept, err := store.GetMessagesByConversation("signal:+1", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(kept) != 1 || kept[0].Body != "the latest" {
		t.Fatalf("kept %d copies, the first saying %q", len(kept), kept[0].Body)
	}
}
