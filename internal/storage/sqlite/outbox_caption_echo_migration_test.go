package sqlite

import (
	"context"
	"database/sql"
	"path/filepath"
	"slices"
	"testing"
)

const outboxCaptionEchoChecksum = "2036294984a86c2a23ff623678de7b8d6b151874bb8f424344ae6fabd67ad485"

// outboxCaptionEchoMigration returns the position of the outbox_caption_echo
// migration, found by name so the test survives a renumbering when parallel
// migrations land first.
func outboxCaptionEchoMigration(t *testing.T) int {
	t.Helper()
	for i, migration := range embeddedMigrations {
		if migration.name == "outbox_caption_echo" {
			return i
		}
	}
	t.Fatal("embedded migrations have no outbox_caption_echo")
	return -1
}

// The migration adds outbox.caption_remote_id, NULL on every existing send,
// and a partial index on it, and leaves earlier ledger rows alone.
func TestOutboxCaptionEchoMigrationAppliesToBlankAndExistingDatabase(t *testing.T) {
	position := outboxCaptionEchoMigration(t)
	if got := embeddedMigrations[position].checksumSHA256; got != outboxCaptionEchoChecksum {
		t.Fatalf("outbox_caption_echo checksum = %s, want pinned %s (an applied migration must never change)", got, outboxCaptionEchoChecksum)
	}

	t.Run("blank", func(t *testing.T) {
		store := openRepositoryTestStore(t)
		assertOutboxCaptionEchoSchema(t, store.db, position)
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
			t.Fatalf("runMigrations(before outbox_caption_echo): %v", err)
		}
		seed := seedReadStoreInto(t, &Store{db: database}, 4243)
		if len(seed.outboxLocal) == 0 {
			_ = database.Close()
			t.Fatal("seed wrote no outbox rows; the migration would add the column to nothing")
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
			t.Fatalf("earlier ledger rows changed:\nbefore: %+v\nafter:  %+v", ledgerBefore, ledgerAfter[:position])
		}
		assertOutboxCaptionEchoSchema(t, store.db, position)

		var sends, claimed int
		if err := store.db.QueryRow(`SELECT COUNT(*), COUNT(caption_remote_id) FROM outbox`).Scan(&sends, &claimed); err != nil {
			t.Fatalf("count caption claims: %v", err)
		}
		if sends != len(seed.outboxLocal) || claimed != 0 {
			t.Fatalf("outbox rows = %d with %d caption claims, want the %d seeded rows with none", sends, claimed, len(seed.outboxLocal))
		}
		if _, err := store.db.Exec(`
			UPDATE outbox SET caption_remote_id = ' '
			WHERE outbox_id = (SELECT MIN(outbox_id) FROM outbox)
		`); err == nil {
			t.Fatal("a blank caption claim was stored, want the CHECK to refuse it")
		}
	})
}

func assertOutboxCaptionEchoSchema(t *testing.T, db *sql.DB, position int) {
	t.Helper()
	ledger := readLedgerRow(t, db, position+1)
	if ledger.name != "outbox_caption_echo" || ledger.checksum != outboxCaptionEchoChecksum {
		t.Fatalf("ledger row %d = %+v, want outbox_caption_echo with the pinned checksum", position+1, ledger)
	}

	var columnType string
	var notNull int
	var defaultValue sql.NullString
	if err := db.QueryRow(`
		SELECT type, "notnull", dflt_value
		FROM pragma_table_info('outbox')
		WHERE name = 'caption_remote_id'
	`).Scan(&columnType, &notNull, &defaultValue); err != nil {
		t.Fatalf("inspect caption_remote_id: %v", err)
	}
	if columnType != "TEXT" || notNull != 0 || defaultValue.Valid {
		t.Fatalf("caption_remote_id schema = type %q, notnull %d, default %v; want nullable TEXT with no default", columnType, notNull, defaultValue)
	}

	rows, err := db.Query(`SELECT name FROM pragma_index_info('outbox_caption_remote_idx') ORDER BY seqno`)
	if err != nil {
		t.Fatalf("read outbox_caption_remote_idx columns: %v", err)
	}
	var columns []string
	for rows.Next() {
		var column string
		if err := rows.Scan(&column); err != nil {
			rows.Close()
			t.Fatalf("scan outbox_caption_remote_idx column: %v", err)
		}
		columns = append(columns, column)
	}
	rows.Close()
	if want := []string{"account_id", "caption_remote_id"}; !slices.Equal(columns, want) {
		t.Fatalf("outbox_caption_remote_idx columns = %v, want %v", columns, want)
	}
	var table string
	var partial, unique int
	if err := db.QueryRow(`
		SELECT tbl_name, sql LIKE '%WHERE caption_remote_id IS NOT NULL%', sql LIKE '%UNIQUE%'
		FROM sqlite_schema
		WHERE type = 'index' AND name = 'outbox_caption_remote_idx'
	`).Scan(&table, &partial, &unique); err != nil {
		t.Fatalf("read outbox_caption_remote_idx definition: %v", err)
	}
	if table != "outbox" || partial != 1 || unique != 0 {
		t.Fatalf("outbox_caption_remote_idx on %s partial=%d unique=%d, want a partial, non-unique index on outbox", table, partial, unique)
	}
}
