package sqlite

import (
	"context"
	"database/sql"
	"path/filepath"
	"slices"
	"testing"
)

const editAcceptedAtMSChecksum = "ab4fa858ca611a76add8bfa13258086f810538eb758284514bb365bc1bc68c85"

func editAcceptedAtMSMigration(t *testing.T) int {
	t.Helper()
	for i, migration := range embeddedMigrations {
		if migration.name == "edit_accepted_at_ms" {
			return i
		}
	}
	t.Fatal("embedded migrations have no edit_accepted_at_ms")
	return -1
}

// TestEditAcceptedAtMSMigrationAppliesToBlankAndExistingDatabase verifies
// migration 0014 adds nullable messages.edit_accepted_at_ms with its positive
// CHECK constraint on both blank and existing pre-0014 databases.
func TestEditAcceptedAtMSMigrationAppliesToBlankAndExistingDatabase(t *testing.T) {
	position := editAcceptedAtMSMigration(t)
	if got := embeddedMigrations[position].checksumSHA256; got != editAcceptedAtMSChecksum {
		t.Fatalf("edit_accepted_at_ms checksum = %s, want pinned %s", got, editAcceptedAtMSChecksum)
	}

	t.Run("blank", func(t *testing.T) {
		store := openRepositoryTestStore(t)
		assertEditAcceptedAtMSSchema(t, store.db, position)
	})

	t.Run("existing store with rows", func(t *testing.T) {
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
			t.Fatalf("runMigrations(before 0014): %v", err)
		}
		seed := seedReadStoreInto(t, &Store{db: database}, 4244)
		if len(seed.messages) == 0 {
			_ = database.Close()
			t.Fatal("seed wrote no message rows")
		}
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
		assertEditAcceptedAtMSSchema(t, store.db, position)

		var msgRows, acceptedStamped int
		if err := store.db.QueryRow(`SELECT COUNT(*), COUNT(edit_accepted_at_ms) FROM messages`).Scan(&msgRows, &acceptedStamped); err != nil {
			t.Fatalf("count edit_accepted_at_ms: %v", err)
		}
		if msgRows == 0 || acceptedStamped != 0 {
			t.Fatalf("messages rows = %d with %d edit_accepted_at_ms, want >0 with 0", msgRows, acceptedStamped)
		}
		if _, err := store.db.Exec(`
			UPDATE messages SET edit_accepted_at_ms = 0
			WHERE message_id = (SELECT MIN(message_id) FROM messages)
		`); err == nil {
			t.Fatal("non-positive edit_accepted_at_ms succeeded, want CHECK failure")
		}
	})
}

func assertEditAcceptedAtMSSchema(t *testing.T, db *sql.DB, position int) {
	t.Helper()
	ledger := readLedgerRow(t, db, position+1)
	if ledger.name != "edit_accepted_at_ms" || ledger.checksum != editAcceptedAtMSChecksum {
		t.Fatalf("ledger row %d = %+v, want edit_accepted_at_ms with pinned checksum", position+1, ledger)
	}
	var colType string
	var notNull int
	var defVal sql.NullString
	if err := db.QueryRow(`
		SELECT type, "notnull", dflt_value
		FROM pragma_table_info('messages')
		WHERE name = 'edit_accepted_at_ms'
	`).Scan(&colType, &notNull, &defVal); err != nil {
		t.Fatalf("inspect messages.edit_accepted_at_ms: %v", err)
	}
	if colType != "INTEGER" || notNull != 0 || defVal.Valid {
		t.Fatalf("messages.edit_accepted_at_ms schema = type %q, notnull %d, default %v; want nullable INTEGER with no default", colType, notNull, defVal)
	}
}
