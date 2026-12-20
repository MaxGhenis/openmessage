package sqlite

import (
	"context"
	"database/sql"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const signalProvenanceChecksum = "19c6ee0602e6e1e72152282c8142557810a600886bc1b3690e58277ee1722781"

func signalProvenanceMigration(t *testing.T) int {
	t.Helper()
	for i, migration := range embeddedMigrations {
		if migration.name == "signal_provenance" {
			return i
		}
	}
	t.Fatal("embedded migrations have no signal_provenance")
	return -1
}

// TestSignalProvenanceMigrationAppliesToBlankAndExistingDatabase verifies
// migration 0015 adds messages.signal_author_aci, messages.signal_last_edit_at_ms,
// signal_message_edits, and their lookup indexes on blank and existing v14 stores.
func TestSignalProvenanceMigrationAppliesToBlankAndExistingDatabase(t *testing.T) {
	position := signalProvenanceMigration(t)
	if got := embeddedMigrations[position].checksumSHA256; got != signalProvenanceChecksum {
		t.Fatalf("signal_provenance checksum = %s, want pinned %s", got, signalProvenanceChecksum)
	}

	t.Run("blank", func(t *testing.T) {
		store := openRepositoryTestStore(t)
		assertSignalProvenanceSchemaAndPlans(t, store.db)
	})

	t.Run("existing v14 store with populated messages", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "store.sqlite3")
		database, err := sql.Open("sqlite", storeDSN(path))
		if err != nil {
			t.Fatalf("sql.Open(): %v", err)
		}
		if err := enableWAL(context.Background(), database); err != nil {
			_ = database.Close()
			t.Fatalf("enableWAL(): %v", err)
		}
		if err := runMigrations(context.Background(), database, embeddedMigrations[:position]); err != nil {
			_ = database.Close()
			t.Fatalf("runMigrations(before 0015): %v", err)
		}
		seedReadStoreInto(t, &Store{db: database}, 4245)
		ledgerBefore := readLedgerRows(t, database)
		if err := database.Close(); err != nil {
			t.Fatalf("close pre-migration database: %v", err)
		}

		store, err := Open(path)
		if err != nil {
			t.Fatalf("Open(): %v", err)
		}
		t.Cleanup(func() {
			if err := store.Close(); err != nil {
				t.Errorf("Close(): %v", err)
			}
		})
		ledgerAfter := readLedgerRows(t, store.db)
		if len(ledgerAfter) != len(embeddedMigrations) {
			t.Fatalf("migrated ledger rows = %d, want %d", len(ledgerAfter), len(embeddedMigrations))
		}
		if !slices.Equal(ledgerAfter[:position], ledgerBefore) {
			t.Fatalf("earlier ledger rows changed")
		}
		assertSignalProvenanceSchemaAndPlans(t, store.db)

		if _, err := store.db.Exec(`
			UPDATE messages SET signal_author_aci = 'UPPERCASE-ACI'
			WHERE message_id = (SELECT MIN(message_id) FROM messages)
		`); err == nil {
			t.Fatal("uppercase signal_author_aci succeeded, want CHECK failure")
		}
		if _, err := store.db.Exec(`
			UPDATE messages SET signal_last_edit_at_ms = 0
			WHERE message_id = (SELECT MIN(message_id) FROM messages)
		`); err == nil {
			t.Fatal("zero signal_last_edit_at_ms succeeded, want CHECK failure")
		}
	})
}

func assertSignalProvenanceSchemaAndPlans(t *testing.T, database *sql.DB) {
	t.Helper()
	assertPragmaInt(t, database, "user_version", len(embeddedMigrations))
	cols := map[string]bool{}
	rows, err := database.Query(`PRAGMA table_info(messages)`)
	if err != nil {
		t.Fatalf("PRAGMA table_info(messages): %v", err)
	}
	for rows.Next() {
		var cid int
		var name, colType string
		var notNull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dflt, &pk); err != nil {
			rows.Close()
			t.Fatalf("scan table_info: %v", err)
		}
		cols[name] = true
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		t.Fatalf("rows.Err(): %v", err)
	}
	rows.Close()
	for _, wantCol := range []string{"signal_author_aci", "signal_last_edit_at_ms"} {
		if !cols[wantCol] {
			t.Fatalf("messages table missing %s column", wantCol)
		}
	}

	readPlan := func(query string, args ...any) string {
		t.Helper()
		pRows, err := database.Query("EXPLAIN QUERY PLAN "+query, args...)
		if err != nil {
			t.Fatalf("EXPLAIN QUERY PLAN: %v", err)
		}
		defer pRows.Close()
		var details []string
		for pRows.Next() {
			var id, parent, notused int
			var detail string
			if err := pRows.Scan(&id, &parent, &notused, &detail); err != nil {
				t.Fatalf("scan plan: %v", err)
			}
			details = append(details, detail)
		}
		if err := pRows.Err(); err != nil {
			t.Fatalf("plan rows.Err(): %v", err)
		}
		return strings.Join(details, " | ")
	}

	aciPlan := readPlan(`
		SELECT message_id
		FROM messages
		WHERE account_id = ? AND conversation_id = ? AND signal_author_aci IS NOT NULL AND signal_author_aci = ? AND occurred_at_ms = ? AND direction = 'incoming'
		ORDER BY message_id ASC LIMIT 2
	`, "acc", "conv", "aaaaaaaa-1111-4444-8888-111111111111", int64(1700000000000))
	if !strings.Contains(aciPlan, "messages_signal_author_aci_idx") {
		t.Fatalf("signal_author_aci query plan = %q, want messages_signal_author_aci_idx", aciPlan)
	}

	editPlan := readPlan(`
		SELECT m.message_id
		FROM signal_message_edits AS e
		CROSS JOIN messages AS m ON m.message_id = e.message_id
		WHERE e.account_id = ? AND e.conversation_id = ? AND e.edit_at_ms = ?
		ORDER BY e.message_id ASC
	`, "acc", "conv", int64(1700000005000))
	if !strings.Contains(editPlan, "signal_message_edits_lookup_idx") || strings.Contains(editPlan, "TEMP B-TREE") {
		t.Fatalf("signal_message_edits query plan = %q, want signal_message_edits_lookup_idx without TEMP B-TREE", editPlan)
	}
}
