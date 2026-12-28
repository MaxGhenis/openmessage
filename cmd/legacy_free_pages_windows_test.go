package cmd

import (
	"bytes"
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"github.com/maxghenis/openmessage/internal/db"
	"github.com/rs/zerolog"
)

func TestFreePagesWarningOmitsUnavailableCompact(t *testing.T) {
	path := filepath.Join(t.TempDir(), legacyDatabaseName)
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec("PRAGMA journal_mode=WAL"); err != nil {
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}
	store, err := db.New(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	var logs bytes.Buffer
	reclaimer := newLegacyFreePageReclaimer(store, zerolog.New(&logs))
	reclaimer.warnFree = 0
	for range 2 {
		if _, err := reclaimer.pass(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	output := logs.String()
	if strings.Contains(output, "compact --apply") || strings.Count(output, "the legacy store holds free pages") != 1 {
		t.Fatalf("unexpected free-page warning: %s", output)
	}
}
