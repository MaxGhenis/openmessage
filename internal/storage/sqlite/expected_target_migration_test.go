package sqlite

import (
	"context"
	"database/sql"
	"path/filepath"
	"slices"
	"testing"
)

const outboxExpectedTargetChecksum = "b62a1350768e394853097918b2a741ffef196a512795f729560ea94513f87838"

func outboxExpectedTargetMigration(t *testing.T) int {
	t.Helper()
	for i, migration := range embeddedMigrations {
		if migration.name == "outbox_expected_target" {
			return i
		}
	}
	t.Fatal("embedded migrations have no outbox_expected_target")
	return -1
}

// TestOutboxExpectedTargetMigrationAppliesToBlankAndExistingDatabase verifies
// migration 0014 adds outbox.expected_target_json with its CHECK constraint on
// both blank and existing pre-0014 databases with populated outbox rows.
func TestOutboxExpectedTargetMigrationAppliesToBlankAndExistingDatabase(t *testing.T) {
	position := outboxExpectedTargetMigration(t)
	if got := embeddedMigrations[position].checksumSHA256; got != outboxExpectedTargetChecksum {
		t.Fatalf("outbox_expected_target checksum = %s, want pinned %s", got, outboxExpectedTargetChecksum)
	}

	t.Run("blank", func(t *testing.T) {
		store := openRepositoryTestStore(t)
		assertOutboxExpectedTargetSchema(t, store.db)
	})

	t.Run("existing v13 store with populated outbox rows", func(t *testing.T) {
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
		assertOutboxExpectedTargetSchema(t, store.db)

		var outboxRows, populated int
		if err := store.db.QueryRow(`SELECT COUNT(*), COUNT(expected_target_json) FROM outbox`).Scan(&outboxRows, &populated); err != nil {
			t.Fatalf("count expected_target_json: %v", err)
		}
		if outboxRows != len(seed.outboxLocal) || populated != 0 {
			t.Fatalf("outbox rows = %d with %d expected_target_json, want %d with 0", outboxRows, populated, len(seed.outboxLocal))
		}
		if _, err := store.db.Exec(`
			UPDATE outbox SET expected_target_json = '   '
			WHERE outbox_id = (SELECT MIN(outbox_id) FROM outbox)
		`); err == nil {
			t.Fatal("blank expected_target_json succeeded, want CHECK failure")
		}
	})
}

func assertOutboxExpectedTargetSchema(t *testing.T, database *sql.DB) {
	t.Helper()
	assertPragmaInt(t, database, "user_version", len(embeddedMigrations))
	var hasColumn bool
	rows, err := database.Query(`PRAGMA table_info(outbox)`)
	if err != nil {
		t.Fatalf("PRAGMA table_info(outbox): %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var cid int
		var name, colType string
		var notNull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dflt, &pk); err != nil {
			t.Fatalf("scan table_info: %v", err)
		}
		if name == "expected_target_json" {
			hasColumn = true
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows.Err(): %v", err)
	}
	if !hasColumn {
		t.Fatal("outbox table missing expected_target_json column")
	}
}
