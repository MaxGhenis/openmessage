package sqlite

import (
	"context"
	"database/sql"
	"path/filepath"
	"slices"
	"testing"
)

const outboxFailedEchoChecksum = "a1c44ca915da5906c4a90d6521705126e46f66f1bd5a64f821b121381291dfa9"

func outboxFailedEchoMigration(t *testing.T) int {
	t.Helper()
	for i, migration := range embeddedMigrations {
		if migration.name == "outbox_failed_echo" {
			return i
		}
	}
	t.Fatal("embedded migrations have no outbox_failed_echo")
	return -1
}

// TestOutboxFailedEchoMigrationAppliesToBlankAndExistingDatabase verifies
// migration 0014 adds outbox.failed_echo_remote_id and
// outbox.failed_caption_remote_id with their CHECK constraints and partial
// indexes on both blank and existing pre-0014 databases.
func TestOutboxFailedEchoMigrationAppliesToBlankAndExistingDatabase(t *testing.T) {
	position := outboxFailedEchoMigration(t)
	if got := embeddedMigrations[position].checksumSHA256; got != outboxFailedEchoChecksum {
		t.Fatalf("outbox_failed_echo checksum = %s, want pinned %s", got, outboxFailedEchoChecksum)
	}

	t.Run("blank", func(t *testing.T) {
		store := openRepositoryTestStore(t)
		assertOutboxFailedEchoSchema(t, store.db, position)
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
		assertOutboxFailedEchoSchema(t, store.db, position)

		var outboxRows, failedEchoes, failedCaptions int
		if err := store.db.QueryRow(`SELECT COUNT(*), COUNT(failed_echo_remote_id), COUNT(failed_caption_remote_id) FROM outbox`).
			Scan(&outboxRows, &failedEchoes, &failedCaptions); err != nil {
			t.Fatalf("count failed echo columns: %v", err)
		}
		if outboxRows != len(seed.outboxLocal) || failedEchoes != 0 || failedCaptions != 0 {
			t.Fatalf("outbox rows = %d (failedEcho=%d, failedCaption=%d), want %d with 0", outboxRows, failedEchoes, failedCaptions, len(seed.outboxLocal))
		}
		for _, col := range []string{"failed_echo_remote_id", "failed_caption_remote_id"} {
			if _, err := store.db.Exec(`
				UPDATE outbox SET ` + col + ` = '   '
				WHERE outbox_id = (SELECT MIN(outbox_id) FROM outbox)
			`); err == nil {
				t.Fatalf("blank %s succeeded, want CHECK failure", col)
			}
		}
	})
}

func assertOutboxFailedEchoSchema(t *testing.T, db *sql.DB, position int) {
	t.Helper()
	ledger := readLedgerRow(t, db, position+1)
	if ledger.name != "outbox_failed_echo" || ledger.checksum != outboxFailedEchoChecksum {
		t.Fatalf("ledger row %d = %+v, want outbox_failed_echo with pinned checksum", position+1, ledger)
	}
	for _, col := range []string{"failed_echo_remote_id", "failed_caption_remote_id"} {
		var colType string
		var notNull int
		var defVal sql.NullString
		if err := db.QueryRow(`
			SELECT type, "notnull", dflt_value
			FROM pragma_table_info('outbox')
			WHERE name = ?
		`, col).Scan(&colType, &notNull, &defVal); err != nil {
			t.Fatalf("inspect outbox.%s: %v", col, err)
		}
		if colType != "TEXT" || notNull != 0 || defVal.Valid {
			t.Fatalf("outbox.%s schema = type %q, notnull %d, default %v; want nullable TEXT with no default", col, colType, notNull, defVal)
		}
	}
	for _, idx := range []string{"outbox_failed_echo_remote_idx", "outbox_failed_caption_remote_idx"} {
		var partial int
		if err := db.QueryRow(`
			SELECT partial
			FROM pragma_index_list('outbox')
			WHERE name = ?
		`, idx).Scan(&partial); err != nil {
			t.Fatalf("inspect %s: %v", idx, err)
		}
		if partial != 1 {
			t.Fatalf("%s partial = %d, want 1", idx, partial)
		}
	}
}
