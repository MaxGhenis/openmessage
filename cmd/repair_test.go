package cmd

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
	_ "modernc.org/sqlite"

	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
)

// seedRepairStore provisions a current v2 store with the Google account the
// repair plans for, and returns its path.
func seedRepairStore(t *testing.T) string {
	t.Helper()
	dataDir := t.TempDir()
	t.Setenv("OPENMESSAGES_DATA_DIR", dataDir)
	t.Setenv("OPENMESSAGES_DEMO", "0")
	t.Setenv("OPENMESSAGES_APP_SANDBOX", "1")
	v2Dir := filepath.Join(dataDir, "v2")
	if err := os.MkdirAll(v2Dir, 0o700); err != nil {
		t.Fatalf("create v2 dir: %v", err)
	}
	storePath := filepath.Join(v2Dir, "store.sqlite3")
	store, err := sqlite.Open(storePath)
	if err != nil {
		t.Fatalf("sqlite.Open(): %v", err)
	}
	nowMS := time.Now().UnixMilli()
	if err := store.UpsertAccount(sqlite.Account{
		AccountID:   "google-primary",
		BridgeKey:   "google_messages",
		Mode:        sqlite.AccountModeLive,
		Enabled:     true,
		ConfigJSON:  "{}",
		CreatedAtMS: nowMS,
		UpdatedAtMS: nowMS,
	}); err != nil {
		store.Close()
		t.Fatalf("UpsertAccount(): %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	return storePath
}

// A dry run needs no exclusive ownership (no daemon probe, no instance lock),
// so it must never migrate: run beside the app, a migration's write lock
// would stall the daemon's writes.
func TestRepairDryRunNeverMigratesTheStore(t *testing.T) {
	storePath := seedRepairStore(t)
	latest := rollBackLedgerOneVersion(t, storePath)

	var stdout, stderr bytes.Buffer
	err := runRepairGoogleIDSpace(context.Background(), zerolog.Nop(), []string{"--since", "1"}, &stdout, &stderr)
	if !errors.Is(err, sqlite.ErrMigrationPending) || !strings.Contains(err.Error(), "reopen the OpenMessage app") {
		t.Fatalf("dry run error = %v, want ErrMigrationPending telling the user to reopen the app", err)
	}
	if got := ledgerVersionCount(t, storePath); got != latest-1 {
		t.Fatalf("ledger rows = %d after the dry run, want %d: the dry run applied a migration", got, latest-1)
	}
}

// The reference snapshot is the user's own backup. The repair reads a migrated
// copy of it and never writes the file itself, so a read-only snapshot works
// and stays byte-identical.
func TestRepairDryRunReadsACopyOfTheReferenceSnapshot(t *testing.T) {
	storePath := seedRepairStore(t)
	reference := filepath.Join(t.TempDir(), "reference.sqlite3")
	payload, err := os.ReadFile(storePath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(reference, payload, 0o400); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	if err := runRepairGoogleIDSpace(
		context.Background(), zerolog.Nop(),
		[]string{"--since", "1", "--reference", reference, "--json"}, &stdout, &stderr,
	); err != nil {
		t.Fatalf("dry run with a read-only reference: %v\n%s", err, stderr.String())
	}
	after, err := os.ReadFile(reference)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(payload, after) {
		t.Fatal("the repair wrote the reference snapshot")
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if _, err := os.Stat(reference + suffix); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("the repair created %s next to the reference snapshot: %v", reference+suffix, err)
		}
	}
}

func TestRunRepairTmpPlaceholdersDryRunAndApply(t *testing.T) {
	dataDir := t.TempDir()
	t.Setenv("OPENMESSAGES_DATA_DIR", dataDir)
	t.Setenv("OPENMESSAGES_DEMO", "0")
	t.Setenv("OPENMESSAGES_APP_SANDBOX", "1")

	dbPath := filepath.Join(dataDir, "messages.db")
	store, err := db.New(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: "conv-repair-cli", Name: "Repair CLI", SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.ClaimOutgoingSendKey("tmp_cli_corrob", "conv-repair-cli"); err != nil {
		t.Fatal(err)
	}
	if err := store.CompleteOutgoingSendKey("tmp_cli_corrob", "tmp_cli_corrob", db.OutgoingSendStatusSent); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixMilli()
	for _, spec := range []struct {
		tmpID, canonID, body string
		ts                   int64
	}{
		{"tmp_cli_corrob", "canon-cli-1", "corroborated", now + 100},
		{"tmp_cli_uncorr", "canon-cli-2", "uncorroborated", now + 200},
	} {
		if err := store.UpsertMessage(&db.Message{
			MessageID: spec.tmpID, ConversationID: "conv-repair-cli", Body: spec.body, IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: spec.ts, SourcePlatform: "sms",
		}); err != nil {
			t.Fatal(err)
		}
		if err := store.UpsertMessage(&db.Message{
			MessageID: spec.canonID, ConversationID: "conv-repair-cli", Body: spec.body, IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: spec.ts + 400, SourcePlatform: "sms",
		}); err != nil {
			t.Fatal(err)
		}
	}
	store.Close()

	// Clear message_ingest_seq so both placeholder and canonical rows model pre-upgrade historical rows.
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.Exec(`DELETE FROM message_ingest_seq WHERE message_id IN ('tmp_cli_corrob', 'tmp_cli_uncorr', 'canon-cli-1', 'canon-cli-2')`); err != nil {
		rawDB.Close()
		t.Fatal(err)
	}
	rawDB.Close()

	// P3 #8 (already on main): refuse --report pointing at live store or sidecar files.
	for _, badReport := range []string{dbPath, dbPath + "-wal", filepath.Join(dataDir, "v2", "store.sqlite3-shm")} {
		var badOut, badErr bytes.Buffer
		if rerr := runRepairTmpPlaceholders(zerolog.Nop(), []string{"--report", badReport}, &badOut, &badErr); rerr == nil {
			t.Fatalf("--report %q succeeded, want refusal", badReport)
		}
	}

	// Default mode without --include-corroborated-sends skips unlinked send-window heuristics.
	var defaultOut, defaultErr bytes.Buffer
	if err := runRepairTmpPlaceholders(zerolog.Nop(), []string{"--json"}, &defaultOut, &defaultErr); err != nil {
		t.Fatalf("default dry run failed: %v\n%s", err, defaultErr.String())
	}
	var defaultParsed tmpPlaceholderRepairOutput
	if err := json.Unmarshal(defaultOut.Bytes(), &defaultParsed); err != nil {
		t.Fatalf("decode default json: %v (%s)", err, defaultOut.String())
	}
	if len(defaultParsed.Candidates) != 0 {
		t.Fatalf("default candidates without --include-corroborated-sends = %+v, want empty", defaultParsed.Candidates)
	}

	// With --include-corroborated-sends: dry-run and --apply operate from the exact same plan.
	var dryOut, dryErr bytes.Buffer
	if err := runRepairTmpPlaceholders(zerolog.Nop(), []string{"--include-corroborated-sends", "--json"}, &dryOut, &dryErr); err != nil {
		t.Fatalf("dry run failed: %v\n%s", err, dryErr.String())
	}
	var dryParsed tmpPlaceholderRepairOutput
	if err := json.Unmarshal(dryOut.Bytes(), &dryParsed); err != nil {
		t.Fatalf("decode dry run json: %v (%s)", err, dryOut.String())
	}
	if !dryParsed.OK || dryParsed.Applied || dryParsed.Removed != 0 || len(dryParsed.Candidates) != 1 || dryParsed.Candidates[0].PlaceholderID != "tmp_cli_corrob" {
		t.Fatalf("dry run output = %+v, want OK=true Applied=false Removed=0 Candidates=[tmp_cli_corrob]", dryParsed)
	}

	reportFile := filepath.Join(t.TempDir(), "repair-report.json")
	var applyOut, applyErr bytes.Buffer
	if err := runRepairTmpPlaceholders(zerolog.Nop(), []string{"--include-corroborated-sends", "--apply", "--skip-daemon-probe", "--json", "--report", reportFile}, &applyOut, &applyErr); err != nil {
		t.Fatalf("apply failed: %v\n%s", err, applyErr.String())
	}
	var applyParsed tmpPlaceholderRepairOutput
	if err := json.Unmarshal(applyOut.Bytes(), &applyParsed); err != nil {
		t.Fatalf("decode apply json: %v (%s)", err, applyOut.String())
	}
	if !applyParsed.OK || !applyParsed.Applied || applyParsed.Removed != 1 || applyParsed.BackupDir == "" || applyParsed.ReportPath != reportFile {
		t.Fatalf("apply output = %+v, want OK=true Applied=true Removed=1 with BackupDir and ReportPath", applyParsed)
	}
	if _, err := os.Stat(filepath.Join(applyParsed.BackupDir, "messages.db")); err != nil {
		t.Fatalf("expected backup messages.db in %s: %v", applyParsed.BackupDir, err)
	}
	if _, err := os.Stat(reportFile); err != nil {
		t.Fatalf("expected report file %s: %v", reportFile, err)
	}

	verifyStore, err := db.New(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer verifyStore.Close()
	if m, _ := verifyStore.GetMessageByID("tmp_cli_corrob"); m != nil {
		t.Fatalf("corroborated placeholder tmp_cli_corrob should be removed: %+v", m)
	}
	if m, _ := verifyStore.GetMessageByID("tmp_cli_uncorr"); m == nil {
		t.Fatal("uncorroborated placeholder tmp_cli_uncorr must be preserved")
	}
}

func TestRunRepairTmpPlaceholdersSymlinkReportAndPreMigrationBackup(t *testing.T) {
	root := t.TempDir()
	dataDir := filepath.Join(root, "data")
	subDir := filepath.Join(dataDir, "sub")
	otherDir := filepath.Join(root, "other")
	for _, dir := range []string{subDir, otherDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("OPENMESSAGES_DATA_DIR", dataDir)
	t.Setenv("OPENMESSAGES_DEMO", "0")
	t.Setenv("OPENMESSAGES_APP_SANDBOX", "1")

	dbPath := filepath.Join(dataDir, "messages.db")
	// Seed an un-migrated SQLite store (no outgoing_tmp_aliases table yet) to verify
	// --apply backs up pre-migration store files even when Candidates is empty.
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.Exec(`CREATE TABLE pre_migration_marker (v INTEGER NOT NULL); INSERT INTO pre_migration_marker(v) VALUES (1);`); err != nil {
		rawDB.Close()
		t.Fatal(err)
	}
	rawDB.Close()
	for _, sidecar := range []string{dbPath + "-wal", dbPath + "-shm"} {
		_ = os.Remove(sidecar)
	}

	linkPath := filepath.Join(otherDir, "link")
	if err := os.Symlink(subDir, linkPath); err != nil {
		t.Fatal(err)
	}
	danglingWAL := filepath.Join(otherDir, "dangling.json")
	if err := os.Symlink(filepath.Join("..", "data", "messages.db-wal"), danglingWAL); err != nil {
		t.Fatal(err)
	}

	t.Chdir(otherDir)
	for _, badReport := range []string{
		linkPath + "/../messages.db",
		linkPath + "/../messages.db-wal",
		"link/../messages.db",
		"link/../messages.db-wal",
		danglingWAL,
	} {
		var badOut, badErr bytes.Buffer
		if rerr := runRepairTmpPlaceholders(zerolog.Nop(), []string{"--report", badReport}, &badOut, &badErr); rerr == nil {
			t.Fatalf("--report %q succeeded, want refusal", badReport)
		}
	}

	var out, errBuf bytes.Buffer
	if err := runRepairTmpPlaceholders(zerolog.Nop(), []string{"--apply", "--skip-daemon-probe", "--json"}, &out, &errBuf); err != nil {
		t.Fatalf("--apply on empty legacy store failed: %v\n%s", err, errBuf.String())
	}
	var parsed tmpPlaceholderRepairOutput
	if err := json.Unmarshal(out.Bytes(), &parsed); err != nil {
		t.Fatalf("decode apply json: %v (%s)", err, out.String())
	}
	if !parsed.OK || !parsed.Applied || len(parsed.Candidates) != 0 || parsed.Removed != 0 || parsed.BackupDir == "" {
		t.Fatalf("apply output = %+v, want OK=true Applied=true Candidates=0 Removed=0 non-empty BackupDir", parsed)
	}

	backupDB, err := sql.Open("sqlite", filepath.Join(parsed.BackupDir, "messages.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer backupDB.Close()
	var backupAliases int
	if err := backupDB.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'outgoing_tmp_aliases'`).Scan(&backupAliases); err != nil {
		t.Fatal(err)
	}
	if backupAliases != 0 {
		t.Fatalf("backup DB outgoing_tmp_aliases table count = %d, want 0 (backup must precede db.New migration)", backupAliases)
	}
}

func TestRunRepairTmpPlaceholdersHotWALAndUniqueBackupDirs(t *testing.T) {
	dataDir := t.TempDir()
	t.Setenv("OPENMESSAGES_DATA_DIR", dataDir)
	t.Setenv("OPENMESSAGES_DEMO", "0")
	t.Setenv("OPENMESSAGES_APP_SANDBOX", "1")

	dbPath := filepath.Join(dataDir, "messages.db")
	rawDB, err := sql.Open("sqlite", "file:"+filepath.ToSlash(dbPath)+"?_pragma=journal_mode(WAL)")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.Exec(`CREATE TABLE wal_marker (v TEXT NOT NULL); INSERT INTO wal_marker(v) VALUES ('base');`); err != nil {
		rawDB.Close()
		t.Fatal(err)
	}
	if _, err := rawDB.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		rawDB.Close()
		t.Fatal(err)
	}
	preCheckpointMain, err := os.ReadFile(dbPath)
	if err != nil {
		rawDB.Close()
		t.Fatal(err)
	}
	if _, err := rawDB.Exec(`INSERT INTO wal_marker(v) VALUES ('hot-wal-frame')`); err != nil {
		rawDB.Close()
		t.Fatal(err)
	}
	walBytes, err := os.ReadFile(dbPath + "-wal")
	if err != nil || len(walBytes) == 0 {
		rawDB.Close()
		t.Fatalf("expected non-empty WAL: len=%d err=%v", len(walBytes), err)
	}
	rawDB.Close()
	if err := os.WriteFile(dbPath, preCheckpointMain, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dbPath+"-wal", walBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	fixedTime := time.Date(2026, 12, 10, 5, 0, 0, 0, time.UTC)
	prevNow := repairNow
	repairNow = func() time.Time { return fixedTime }
	t.Cleanup(func() { repairNow = prevNow })

	var out1, err1 bytes.Buffer
	if err := runRepairTmpPlaceholders(zerolog.Nop(), []string{"--apply", "--skip-daemon-probe", "--json"}, &out1, &err1); err != nil {
		t.Fatalf("first apply failed: %v\n%s", err, err1.String())
	}
	var parsed1 tmpPlaceholderRepairOutput
	if err := json.Unmarshal(out1.Bytes(), &parsed1); err != nil {
		t.Fatalf("decode first apply: %v", err)
	}

	// Mutate DB and run a second --apply in the same second; both backups must
	// stay distinct and retain their respective pre-repair states.
	mutDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mutDB.Exec(`INSERT INTO wal_marker(v) VALUES ('second-run')`); err != nil {
		mutDB.Close()
		t.Fatal(err)
	}
	mutDB.Close()

	var out2, err2 bytes.Buffer
	if err := runRepairTmpPlaceholders(zerolog.Nop(), []string{"--apply", "--skip-daemon-probe", "--json"}, &out2, &err2); err != nil {
		t.Fatalf("second apply failed: %v\n%s", err, err2.String())
	}
	var parsed2 tmpPlaceholderRepairOutput
	if err := json.Unmarshal(out2.Bytes(), &parsed2); err != nil {
		t.Fatalf("decode second apply: %v", err)
	}
	if parsed1.BackupDir == "" || parsed2.BackupDir == "" || parsed1.BackupDir == parsed2.BackupDir {
		t.Fatalf("expected distinct backup dirs across back-to-back applies, got %q and %q", parsed1.BackupDir, parsed2.BackupDir)
	}

	checkBackupCount := func(backupDir string, want int) {
		t.Helper()
		bdb, berr := sql.Open("sqlite", filepath.Join(backupDir, "messages.db"))
		if berr != nil {
			t.Fatal(berr)
		}
		defer bdb.Close()
		var cnt int
		if serr := bdb.QueryRow(`SELECT COUNT(*) FROM wal_marker`).Scan(&cnt); serr != nil {
			t.Fatal(serr)
		}
		if cnt != want {
			t.Fatalf("backup %s wal_marker rows = %d, want %d", backupDir, cnt, want)
		}
	}
	checkBackupCount(parsed1.BackupDir, 2)
	checkBackupCount(parsed2.BackupDir, 3)
}

func TestRunRepairTruncatedStorePreservesWAL(t *testing.T) {
	walPayload := []byte("non-empty-wal-sentinel-bytes-must-survive")

	for _, size := range []int64{0, minSQLiteFileBytes - 1} {
		dataDir := t.TempDir()
		t.Setenv("OPENMESSAGES_DATA_DIR", dataDir)
		t.Setenv("OPENMESSAGES_DEMO", "0")
		t.Setenv("OPENMESSAGES_APP_SANDBOX", "1")

		dbPath := filepath.Join(dataDir, "messages.db")
		if err := os.WriteFile(dbPath, make([]byte, size), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dbPath+"-wal", walPayload, 0o600); err != nil {
			t.Fatal(err)
		}

		for _, apply := range []bool{false, true} {
			var args []string
			if apply {
				args = []string{"--apply", "--skip-daemon-probe", "--json"}
			} else {
				args = []string{"--json"}
			}
			var out, errBuf bytes.Buffer
			err := runRepairTmpPlaceholders(zerolog.Nop(), args, &out, &errBuf)
			if !errors.Is(err, errTruncatedStore) {
				t.Fatalf("size=%d apply=%v: err = %v, want errors.Is(_, errTruncatedStore)", size, apply, err)
			}
			gotWAL, rerr := os.ReadFile(dbPath + "-wal")
			if rerr != nil {
				t.Fatalf("size=%d apply=%v: WAL missing after truncated check: %v", size, apply, rerr)
			}
			if !bytes.Equal(gotWAL, walPayload) {
				t.Fatalf("size=%d apply=%v: WAL mutated = %q, want %q", size, apply, gotWAL, walPayload)
			}
			if entries, derr := os.ReadDir(filepath.Join(dataDir, "repair-backups")); derr == nil && len(entries) > 0 {
				t.Fatalf("size=%d apply=%v: unexpected backup dirs created: %v", size, apply, entries)
			}
		}

		v2Dir := filepath.Join(dataDir, "v2")
		if err := os.MkdirAll(v2Dir, 0o700); err != nil {
			t.Fatal(err)
		}
		v2Path := filepath.Join(v2Dir, "store.sqlite3")
		if err := os.WriteFile(v2Path, make([]byte, size), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(v2Path+"-wal", walPayload, 0o600); err != nil {
			t.Fatal(err)
		}
		for _, apply := range []bool{false, true} {
			_, _, _, err := openRepairStore(dataDir, "openmessage repair test", apply, true)
			if !errors.Is(err, errTruncatedStore) {
				t.Fatalf("v2 size=%d apply=%v: err = %v, want errors.Is(_, errTruncatedStore)", size, apply, err)
			}
			gotWAL, rerr := os.ReadFile(v2Path + "-wal")
			if rerr != nil {
				t.Fatalf("v2 size=%d apply=%v: WAL missing: %v", size, apply, rerr)
			}
			if !bytes.Equal(gotWAL, walPayload) {
				t.Fatalf("v2 size=%d apply=%v: WAL mutated = %q, want %q", size, apply, gotWAL, walPayload)
			}
		}
	}
}
