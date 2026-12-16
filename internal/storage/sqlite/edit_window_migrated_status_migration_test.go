package sqlite

import (
	"context"
	"database/sql"
	"path/filepath"
	"slices"
	"testing"
)

const editWindowMigratedStatusChecksum = "42ea31dad26fce1270a77b2ec1e493f3ad8004c7c0599479bd52b41a5349257a"

func editWindowMigratedStatusMigration(t *testing.T) int {
	t.Helper()
	for i, migration := range embeddedMigrations {
		if migration.name == "edit_window_and_migrated_status" {
			return i
		}
	}
	t.Fatal("embedded migrations have no edit_window_and_migrated_status")
	return -1
}

// TestEditWindowAndMigratedStatusMigrationAppliesToBlankAndExistingDatabase
// verifies migration 0013 adds messages.legacy_send_status and
// outbox.confirmed_at_ms with their CHECK constraints on both blank and
// existing pre-0013 databases.
func TestEditWindowAndMigratedStatusMigrationAppliesToBlankAndExistingDatabase(t *testing.T) {
	position := editWindowMigratedStatusMigration(t)
	if got := embeddedMigrations[position].checksumSHA256; got != editWindowMigratedStatusChecksum {
		t.Fatalf("edit_window_and_migrated_status checksum = %s, want pinned %s", got, editWindowMigratedStatusChecksum)
	}

	t.Run("blank", func(t *testing.T) {
		store := openRepositoryTestStore(t)
		assertEditWindowMigratedStatusSchema(t, store.db, position)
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
			t.Fatalf("runMigrations(before 0013): %v", err)
		}
		seed := seedReadStoreInto(t, &Store{db: database}, 4243)
		if len(seed.outboxLocal) == 0 {
			_ = database.Close()
			t.Fatal("seed wrote no outbox rows")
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
		assertEditWindowMigratedStatusSchema(t, store.db, position)

		var outboxRows, confirmedStamped int
		if err := store.db.QueryRow(`SELECT COUNT(*), COUNT(confirmed_at_ms) FROM outbox`).Scan(&outboxRows, &confirmedStamped); err != nil {
			t.Fatalf("count confirmed_at_ms: %v", err)
		}
		if outboxRows != len(seed.outboxLocal) || confirmedStamped != 0 {
			t.Fatalf("outbox rows = %d with %d confirmed_at_ms, want %d with 0", outboxRows, confirmedStamped, len(seed.outboxLocal))
		}
		if _, err := store.db.Exec(`
			UPDATE messages SET legacy_send_status = '   '
			WHERE message_id = (SELECT MIN(message_id) FROM messages)
		`); err == nil {
			t.Fatal("blank legacy_send_status succeeded, want CHECK failure")
		}
		if _, err := store.db.Exec(`
			UPDATE outbox SET confirmed_at_ms = 0
			WHERE outbox_id = (SELECT MIN(outbox_id) FROM outbox)
		`); err == nil {
			t.Fatal("non-positive confirmed_at_ms succeeded, want CHECK failure")
		}
	})
}

func assertEditWindowMigratedStatusSchema(t *testing.T, db *sql.DB, position int) {
	t.Helper()
	ledger := readLedgerRow(t, db, position+1)
	if ledger.name != "edit_window_and_migrated_status" || ledger.checksum != editWindowMigratedStatusChecksum {
		t.Fatalf("ledger row %d = %+v, want edit_window_and_migrated_status with pinned checksum", position+1, ledger)
	}
	for _, spec := range []struct {
		table    string
		column   string
		wantType string
	}{
		{table: "messages", column: "legacy_send_status", wantType: "TEXT"},
		{table: "outbox", column: "confirmed_at_ms", wantType: "INTEGER"},
	} {
		var colType string
		var notNull int
		var defVal sql.NullString
		if err := db.QueryRow(`
			SELECT type, "notnull", dflt_value
			FROM pragma_table_info(?)
			WHERE name = ?
		`, spec.table, spec.column).Scan(&colType, &notNull, &defVal); err != nil {
			t.Fatalf("inspect %s.%s: %v", spec.table, spec.column, err)
		}
		if colType != spec.wantType || notNull != 0 || defVal.Valid {
			t.Fatalf("%s.%s schema = type %q, notnull %d, default %v; want nullable %s with no default", spec.table, spec.column, colType, notNull, defVal, spec.wantType)
		}
	}
}
