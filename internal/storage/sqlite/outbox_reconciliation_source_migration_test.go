package sqlite

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
)

const outboxReconciliationSourceChecksum = "cfa14853390612c3627d570733d5c1144e5285f9daa5650960569e3bf1fa3621"

// The migration leaves every existing send without a source, and the column
// takes only the two known ones.
func TestOutboxReconciliationSourceMigrationKeepsExistingSends(t *testing.T) {
	position := -1
	for i, migration := range embeddedMigrations {
		if migration.name == "outbox_reconciliation_source" {
			position = i
		}
	}
	if position < 0 {
		t.Fatal("embedded migrations have no outbox_reconciliation_source")
	}
	if got := embeddedMigrations[position].checksumSHA256; got != outboxReconciliationSourceChecksum {
		t.Errorf("checksum = %s, want pinned %s (an applied migration must never change)", got, outboxReconciliationSourceChecksum)
	}

	path := filepath.Join(t.TempDir(), "store.sqlite3")
	database, err := sql.Open("sqlite", storeDSN(path))
	if err != nil {
		t.Fatalf("sql.Open(): %v", err)
	}
	defer database.Close()
	if err := enableWAL(context.Background(), database); err != nil {
		t.Fatalf("enableWAL(): %v", err)
	}
	if err := runMigrations(context.Background(), database, embeddedMigrations[:position]); err != nil {
		t.Fatalf("runMigrations(before outbox_reconciliation_source): %v", err)
	}
	seed := seedReadStoreInto(t, &Store{db: database}, 4243)
	if len(seed.outboxLocal) == 0 {
		t.Fatal("seed wrote no outbox rows; the migration would add the column to nothing")
	}
	if err := database.Close(); err != nil {
		t.Fatalf("close pre-migration database: %v", err)
	}

	store, err := Open(path)
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	defer store.Close()
	var sends, sourced int
	if err := store.db.QueryRow(`SELECT COUNT(*), COUNT(reconciliation_source) FROM outbox`).Scan(&sends, &sourced); err != nil {
		t.Fatalf("count sources: %v", err)
	}
	if sends != len(seed.outboxLocal) || sourced != 0 {
		t.Fatalf("outbox has %d sends, %d with a source, want the %d seeded ones with none", sends, sourced, len(seed.outboxLocal))
	}
	for source, allowed := range map[string]bool{"exact": true, "content_fallback": true, "": false, "guess": false} {
		_, err := store.db.Exec(`
			UPDATE outbox SET reconciliation_source = ?
			WHERE outbox_id = (SELECT MIN(outbox_id) FROM outbox)
		`, source)
		if (err == nil) != allowed {
			t.Errorf("storing source %q: error %v, want allowed = %v", source, err, allowed)
		}
	}
}
