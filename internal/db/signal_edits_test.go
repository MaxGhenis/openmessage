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
	rows, err := store.db.Query("EXPLAIN QUERY PLAN "+signalMessagesNamedByQuery, "c", 1, "c", ",1,")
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
