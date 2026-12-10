package ingest

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/maxghenis/openmessage/internal/storage/sqlite"
)

var (
	v2TemplateOnce  sync.Once
	v2TemplateBytes []byte
	v2TemplateErr   error
)

func cachedV2TemplateBytes(t *testing.T) []byte {
	t.Helper()
	v2TemplateOnce.Do(func() {
		dir, err := os.MkdirTemp("", "openmessage-ingest-v2-template-*")
		if err != nil {
			v2TemplateErr = fmt.Errorf("MkdirTemp: %w", err)
			return
		}
		defer os.RemoveAll(dir)

		path := filepath.Join(dir, "v2.sqlite3")
		store, err := sqlite.Open(path)
		if err != nil {
			v2TemplateErr = fmt.Errorf("sqlite.Open(): %w", err)
			return
		}
		if err := store.Close(); err != nil {
			v2TemplateErr = fmt.Errorf("store.Close(): %w", err)
			return
		}
		raw, err := sql.Open("sqlite", inspectorDSN(path))
		if err != nil {
			v2TemplateErr = fmt.Errorf("sql.Open(checkpoint): %w", err)
			return
		}
		if _, err := raw.Exec("PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
			_ = raw.Close()
			v2TemplateErr = fmt.Errorf("wal_checkpoint: %w", err)
			return
		}
		if err := raw.Close(); err != nil {
			v2TemplateErr = fmt.Errorf("raw.Close(): %w", err)
			return
		}
		data, err := os.ReadFile(path)
		if err != nil {
			v2TemplateErr = fmt.Errorf("ReadFile(): %w", err)
			return
		}
		v2TemplateBytes = data
	})
	if v2TemplateErr != nil {
		t.Fatalf("init cached v2 sqlite template: %v", v2TemplateErr)
	}
	return v2TemplateBytes
}

func openCachedV2TestStore(t *testing.T, path string) *sqlite.Store {
	t.Helper()
	if err := os.WriteFile(path, cachedV2TemplateBytes(t), 0o600); err != nil {
		t.Fatalf("write cached v2 template: %v", err)
	}
	store, err := sqlite.Open(path)
	if err != nil {
		t.Fatalf("sqlite.Open(%s): %v", path, err)
	}
	return store
}
