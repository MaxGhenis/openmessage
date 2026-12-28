//go:build unix

package cmd

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/maxghenis/openmessage/internal/db"
)

// compactTestBodyMarker appears in every message body the tests save, so a
// test can show that no output carries message content.
const compactTestBodyMarker = "zqxj-private-body"

// buildBloatedLegacyStore creates <dataDir>/messages.db the way stores were
// created before New chose incremental auto-vacuum, saves messages through
// the store's own write path, and deletes most of them, so the file holds
// many free pages. It returns the data directory and the kept message IDs.
func buildBloatedLegacyStore(t *testing.T) (string, []string) {
	t.Helper()
	dataDir := t.TempDir()
	path := filepath.Join(dataDir, legacyDatabaseName)
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open raw store: %v", err)
	}
	// The switch to WAL writes the file's first page, which fixes
	// auto_vacuum at none.
	if _, err := raw.Exec(`PRAGMA journal_mode=WAL`); err != nil {
		raw.Close()
		t.Fatalf("create raw store: %v", err)
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("close raw store: %v", err)
	}
	store, err := db.New(path)
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer store.Close()
	kept := saveAndThinMessages(t, store, thinnedStoreMessages(), 1500, 10)
	return dataDir, kept
}

// thinnedStoreMessages is how many messages a test store saves before it
// deletes nine in ten. The race job saves fewer: each save costs it far more
// time, and these tests check data, not concurrency.
func thinnedStoreMessages() int {
	if raceDetectorEnabled {
		return 80
	}
	return 400
}

// saveAndThinMessages saves count messages of about bodyBytes each and
// deletes all but every keepEvery-th, returning the IDs it kept. Each body
// starts with its message's own token, note<NNNNN>.
func saveAndThinMessages(t *testing.T, store *db.Store, count, bodyBytes, keepEvery int) []string {
	t.Helper()
	if err := store.UpsertConversation(&db.Conversation{ConversationID: "c1", Name: "Compact Test Contact"}); err != nil {
		t.Fatalf("UpsertConversation(): %v", err)
	}
	words := []string{"harbor", "lantern", "meadow", "quartz", "saffron", "tundra", "velvet", "zephyr"}
	r := rand.New(rand.NewSource(int64(count)))
	var kept []string
	for i := 0; i < count; i++ {
		var body strings.Builder
		fmt.Fprintf(&body, "note%05d %s", i, compactTestBodyMarker)
		for body.Len() < bodyBytes {
			body.WriteByte(' ')
			body.WriteString(words[r.Intn(len(words))])
		}
		id := fmt.Sprintf("msg-%05d", i)
		if err := store.UpsertMessage(&db.Message{
			MessageID:      id,
			ConversationID: "c1",
			Body:           body.String(),
			TimestampMS:    int64(1_700_000_000_000 + i),
			SourcePlatform: "sms",
		}); err != nil {
			t.Fatalf("UpsertMessage(%s): %v", id, err)
		}
		if i%keepEvery == 0 {
			kept = append(kept, id)
		}
	}
	for i := 0; i < count; i++ {
		if i%keepEvery != 0 {
			if err := store.DeleteMessageByID(fmt.Sprintf("msg-%05d", i)); err != nil {
				t.Fatalf("DeleteMessageByID(): %v", err)
			}
		}
	}
	return kept
}

func testCompactDependencies(t *testing.T) compactDependencies {
	t.Helper()
	deps := defaultCompactDependencies()
	deps.now = func() time.Time { return time.Date(2026, 11, 3, 23, 0, 0, 0, time.UTC) }
	deps.version = "test-version"
	deps.commit = "test-commit"
	deps.probeURL = "http://127.0.0.1:7007/api/status"
	deps.httpClient = &http.Client{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
		return nil, syscall.ECONNREFUSED
	})}
	deps.availableBytes = func(string) (uint64, error) { return ^uint64(0), nil }
	tempDir := t.TempDir()
	deps.tempDir = func() string { return tempDir }
	return deps
}

func answeringBackend() *http.Client {
	return &http.Client{Transport: roundTripperFunc(func(request *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`{"connected":true}`)),
			Request:    request,
		}, nil
	})}
}

func legacyStoreStats(t *testing.T, path string) compactFiles {
	t.Helper()
	files, err := readCompactFiles(context.Background(), path, true)
	if err != nil {
		t.Fatalf("readCompactFiles(): %v", err)
	}
	return files
}

// A dry run reads the store, even beside a running app, and writes nothing:
// no backup, and the main file keeps every byte.
func TestCompactDryRunReportsAndChangesNothing(t *testing.T) {
	dataDir, _ := buildBloatedLegacyStore(t)
	path := filepath.Join(dataDir, legacyDatabaseName)
	before := fileSHA256(t, path)
	deps := testCompactDependencies(t)
	deps.httpClient = answeringBackend()

	out, err := executeCompact(context.Background(), compactOptions{dataDir: dataDir}, deps)
	if err != nil {
		t.Fatalf("dry run: %v", err)
	}
	if out.Applied || out.After != nil || out.BackupPath != "" {
		t.Fatalf("dry run applied something: %+v", out)
	}
	if out.Before == nil || out.Before.FreePages == 0 || out.Before.AutoVacuum != "none" {
		t.Fatalf("dry run Before = %+v, want free pages under auto_vacuum none", out.Before)
	}
	if out.RequiredFreeBytes == 0 {
		t.Error("dry run reported no space need")
	}
	if fileSHA256(t, path) != before {
		t.Error("dry run changed the main file")
	}
	for _, sidecar := range []string{path + "-wal", path + "-shm"} {
		if _, err := os.Stat(sidecar); !os.IsNotExist(err) {
			t.Errorf("dry run created sidecar %s: %v", sidecar, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dataDir, "compact-backups")); !os.IsNotExist(err) {
		t.Errorf("dry run created a backup directory: %v", err)
	}
}

func TestCompactRefusesWhileTheBackendAnswers(t *testing.T) {
	dataDir, _ := buildBloatedLegacyStore(t)
	path := filepath.Join(dataDir, legacyDatabaseName)
	before := fileSHA256(t, path)
	deps := testCompactDependencies(t)
	deps.httpClient = answeringBackend()

	_, err := executeCompact(context.Background(), compactOptions{dataDir: dataDir, apply: true}, deps)
	if got := ExitCode(err); got != refusedRunningExitCode {
		t.Fatalf("ExitCode = %d, want %d (%v)", got, refusedRunningExitCode, err)
	}
	if !strings.Contains(err.Error(), "quit the app") {
		t.Errorf("refusal does not say what to do: %v", err)
	}
	if fileSHA256(t, path) != before {
		t.Error("refused run changed the main file")
	}
	if _, err := os.Stat(filepath.Join(dataDir, "compact-backups")); !os.IsNotExist(err) {
		t.Errorf("refused run created a backup directory: %v", err)
	}
}

func TestCompactRefusesWhileTheInstanceLockIsHeld(t *testing.T) {
	dataDir, _ := buildBloatedLegacyStore(t)
	lock, err := acquireInstanceLock(filepath.Join(dataDir, instanceLockName), instanceLockRecord{PID: 4242, Process: "test-daemon"})
	if err != nil {
		t.Fatalf("acquire lock: %v", err)
	}
	defer lock.Close()

	_, err = executeCompact(context.Background(), compactOptions{dataDir: dataDir, apply: true}, testCompactDependencies(t))
	if got := ExitCode(err); got != refusedRunningExitCode {
		t.Fatalf("ExitCode = %d, want %d (%v)", got, refusedRunningExitCode, err)
	}
}

func TestCompactRefusesWithoutSpaceBeforeWritingAnything(t *testing.T) {
	dataDir, _ := buildBloatedLegacyStore(t)
	path := filepath.Join(dataDir, legacyDatabaseName)
	before := fileSHA256(t, path)
	deps := testCompactDependencies(t)
	deps.availableBytes = func(string) (uint64, error) { return 1 << 20, nil }

	_, err := executeCompact(context.Background(), compactOptions{dataDir: dataDir, apply: true}, deps)
	if got := ExitCode(err); got != preflightExitCode {
		t.Fatalf("ExitCode = %d, want %d (%v)", got, preflightExitCode, err)
	}
	if !strings.Contains(err.Error(), "insufficient free space") {
		t.Errorf("error does not name the shortfall: %v", err)
	}
	if fileSHA256(t, path) != before {
		t.Error("refused run changed the main file")
	}
	if _, err := os.Stat(filepath.Join(dataDir, "compact-backups")); !os.IsNotExist(err) {
		t.Errorf("refused run created a backup directory: %v", err)
	}
}

// --apply backs the store up, rewrites it, and shows every row survived: the
// backup and the rewritten store each hold exactly the rows the store held.
func TestCompactApplyBacksUpThenRewritesKeepingEveryRow(t *testing.T) {
	ctx := context.Background()
	dataDir, kept := buildBloatedLegacyStore(t)
	path := filepath.Join(dataDir, legacyDatabaseName)
	original, err := readOnlyContentDigest(ctx, path)
	if err != nil {
		t.Fatalf("digest the store: %v", err)
	}
	deps := testCompactDependencies(t)

	out, err := executeCompact(ctx, compactOptions{dataDir: dataDir, apply: true}, deps)
	if err != nil {
		t.Fatalf("compact --apply: %v", err)
	}
	if !out.Applied || out.After == nil {
		t.Fatalf("compact --apply did not finish: %+v", out)
	}
	before, after := out.Before, out.After
	if after.FreePages != 0 || after.AutoVacuum != "incremental" {
		t.Errorf("after: %d free pages under auto_vacuum %s, want none under incremental", after.FreePages, after.AutoVacuum)
	}
	if after.FileBytes >= before.FileBytes || after.FileBytes != after.Pages*after.PageSize {
		t.Errorf("main file %d -> %d bytes for %d pages of %d, want a smaller file of exactly its pages", before.FileBytes, after.FileBytes, after.Pages, after.PageSize)
	}
	if after.WALBytes != 0 {
		t.Errorf("WAL after compact = %d bytes, want 0", after.WALBytes)
	}
	if out.QuickCheck != "ok" || out.Tables == 0 || out.Rows == 0 {
		t.Errorf("checks = quick_check %q over %d tables and %d rows", out.QuickCheck, out.Tables, out.Rows)
	}

	canonicalDataDir, err := filepath.EvalSymlinks(dataDir)
	if err != nil {
		t.Fatalf("resolve data dir: %v", err)
	}
	wantBackup := filepath.Join(canonicalDataDir, "compact-backups", "20261103T230000Z", legacyDatabaseName)
	if out.BackupPath != wantBackup {
		t.Fatalf("backup = %s, want %s", out.BackupPath, wantBackup)
	}
	for path, mode := range map[string]os.FileMode{wantBackup: 0o600, filepath.Dir(wantBackup): 0o700} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("stat %s: %v", path, err)
		}
		if info.Mode().Perm() != mode {
			t.Errorf("%s mode = %v, want %v", path, info.Mode().Perm(), mode)
		}
	}
	for name, file := range map[string]string{"backup": wantBackup, "rewritten store": path} {
		digest, err := readOnlyContentDigest(ctx, file)
		if err != nil {
			t.Fatalf("digest the %s: %v", name, err)
		}
		if changed := db.ChangedTables(original, digest); len(changed) != 0 {
			t.Errorf("the %s differs from the original store in %v", name, changed)
		}
		// Query the search index directly with MATCH before reopening through
		// db.New, proving the preserved index works without relying on the LIKE
		// fallback or a startup rebuild. The index finds messages by rowid and
		// the store holds gaps where messages were deleted, so a VACUUM that
		// renumbered the rows would point the kept term at the wrong message.
		// That catches wholesale renumbering, not every rowid. The deleted term
		// checks that a deleted message stays out of the index.
		assertReadOnlyFTSMatch(t, ctx, file, name, "note00010", []string{kept[1]})
		assertReadOnlyFTSMatch(t, ctx, file, name, "note00011", nil)
	}

	store, err := db.New(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	results, err := store.SearchMessages("note00010", "", 10)
	store.Close()
	if err != nil || len(results) != 1 || results[0].MessageID != kept[1] {
		t.Fatalf("search after compact = %d results (err %v), want kept message %s", len(results), err, kept[1])
	}

	// A second run finds nothing to do and takes no second backup.
	again, err := executeCompact(ctx, compactOptions{dataDir: dataDir, apply: true}, deps)
	if err != nil || !again.NothingToDo || again.BackupPath != "" {
		t.Fatalf("second run = %+v (err %v), want nothing to do", again, err)
	}
}

// A write that lands between the backup and the rewrite stops the run before
// it rewrites anything, so the backup always matches what was rewritten.
func TestCompactStopsWhenTheStoreChangesAfterTheBackup(t *testing.T) {
	dataDir, _ := buildBloatedLegacyStore(t)
	path := filepath.Join(dataDir, legacyDatabaseName)
	before := legacyStoreStats(t, path)
	deps := testCompactDependencies(t)
	deps.afterBackup = func() error {
		store, err := db.New(path)
		if err != nil {
			return err
		}
		defer store.Close()
		return store.UpsertMessage(&db.Message{MessageID: "late", ConversationID: "c1", Body: "late " + compactTestBodyMarker, TimestampMS: 1_800_000_000_000, SourcePlatform: "sms"})
	}

	out, err := executeCompact(context.Background(), compactOptions{dataDir: dataDir, apply: true}, deps)
	if got := ExitCode(err); got != verificationFailureExitCode {
		t.Fatalf("ExitCode = %d, want %d (%v)", got, verificationFailureExitCode, err)
	}
	if out.Applied {
		t.Fatal("the run rewrote the store after the check failed")
	}
	if !strings.Contains(err.Error(), "messages") || strings.Contains(err.Error(), compactTestBodyMarker) {
		t.Errorf("error should name the changed tables and nothing more: %v", err)
	}
	after := legacyStoreStats(t, path)
	if after.AutoVacuum != "none" || after.FreePages == 0 || after.FreePages > before.FreePages {
		t.Errorf("store after the refused rewrite: %+v, before: %+v", after, before)
	}
	if _, err := os.Stat(out.BackupPath); err != nil {
		t.Errorf("the backup should stay for diagnosis: %v", err)
	}
}

// Neither the text nor the JSON output names a message, a body or a contact:
// only paths, sizes and counts.
func TestCompactOutputCarriesNoMessageContent(t *testing.T) {
	for _, args := range [][]string{{"--apply"}, {"--apply", "--json"}, {}, {"--json"}} {
		dataDir, kept := buildBloatedLegacyStore(t)
		t.Setenv("OPENMESSAGES_DATA_DIR", dataDir)
		var stdout, stderr bytes.Buffer
		if err := runCompactCommand(context.Background(), args, testCompactDependencies(t), &stdout, &stderr); err != nil {
			t.Fatalf("compact %v: %v", args, err)
		}
		output := stdout.String() + stderr.String()
		for _, private := range []string{compactTestBodyMarker, "note000", kept[0], "Compact Test Contact", "harbor", "lantern"} {
			if strings.Contains(output, private) {
				t.Errorf("compact %v output contains %q:\n%s", args, private, output)
			}
		}
		if len(args) > 0 && args[len(args)-1] == "--json" {
			var decoded compactOutput
			if err := json.Unmarshal(stdout.Bytes(), &decoded); err != nil || !decoded.OK || decoded.Before == nil {
				t.Errorf("compact %v JSON = %+v (err %v)", args, decoded, err)
			}
		}
	}
}

func TestCheckCompactSpaceAddsNeedsThatShareAFilesystem(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	needs := []spaceNeed{{dir: a, bytes: 100, what: "one"}, {dir: filepath.Join(b, "not", "yet"), bytes: 100, what: "two"}}
	if total, err := checkCompactSpace(needs, func(string) (uint64, error) { return 150, nil }); err == nil || total != 200 {
		t.Fatalf("150 bytes free for two 100-byte needs on one filesystem: total %d, err %v; want an error", total, err)
	}
	if total, err := checkCompactSpace(needs, func(string) (uint64, error) { return 200, nil }); err != nil || total != 200 {
		t.Fatalf("200 bytes free: total %d, err %v; want no error", total, err)
	}
}

func TestSQLiteTempDirFollowsSQLitesOrder(t *testing.T) {
	first, second := t.TempDir(), t.TempDir()
	t.Setenv("SQLITE_TMPDIR", first)
	t.Setenv("TMPDIR", second)
	if got := sqliteTempDir(); got != first {
		t.Errorf("with SQLITE_TMPDIR set: %s, want %s", got, first)
	}
	t.Setenv("SQLITE_TMPDIR", "")
	if got := sqliteTempDir(); got != second {
		t.Errorf("with only TMPDIR set: %s, want %s", got, second)
	}
	t.Setenv("TMPDIR", filepath.Join(second, "missing"))
	if got := sqliteTempDir(); got != "/var/tmp" && got != "/usr/tmp" && got != "/tmp" && got != "." {
		t.Errorf("with TMPDIR missing: %s, want a system fallback", got)
	}
}

func assertReadOnlyFTSMatch(t *testing.T, ctx context.Context, path, label, query string, wantIDs []string) {
	t.Helper()
	database, err := openReadOnlySQLite(ctx, path)
	if err != nil {
		t.Fatalf("open %s read-only: %v", label, err)
	}
	defer database.Close()
	rows, err := database.QueryContext(ctx, `SELECT message_id FROM messages_fts_v2 WHERE messages_fts_v2 MATCH ? ORDER BY message_id`, query)
	if err != nil {
		t.Fatalf("%s FTS MATCH %q: %v", label, query, err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatalf("%s FTS scan: %v", label, err)
		}
		got = append(got, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("%s FTS rows: %v", label, err)
	}
	if len(got) != len(wantIDs) {
		t.Fatalf("%s FTS MATCH %q = %v, want %v", label, query, got, wantIDs)
	}
	for i := range got {
		if got[i] != wantIDs[i] {
			t.Fatalf("%s FTS MATCH %q = %v, want %v", label, query, got, wantIDs)
		}
	}
}

func TestCompactRefusesSymlinkInstanceLockWithoutTruncatingDatabase(t *testing.T) {
	dataDir, _ := buildBloatedLegacyStore(t)
	path := filepath.Join(dataDir, legacyDatabaseName)
	before := fileSHA256(t, path)
	lockPath := filepath.Join(dataDir, instanceLockName)
	if err := os.Symlink(path, lockPath); err != nil {
		t.Fatalf("symlink instance.lock -> messages.db: %v", err)
	}

	_, err := executeCompact(context.Background(), compactOptions{dataDir: dataDir, apply: true}, testCompactDependencies(t))
	if got := ExitCode(err); got != preflightExitCode {
		t.Fatalf("ExitCode = %d, want %d (%v)", got, preflightExitCode, err)
	}
	if fileSHA256(t, path) != before {
		t.Fatal("symlink instance.lock caused messages.db to be modified or truncated")
	}
}

func TestCompactDoesNotRunMigrationsOrDeleteSignalDuplicates(t *testing.T) {
	ctx := context.Background()
	dataDir, _ := buildBloatedLegacyStore(t)
	path := filepath.Join(dataDir, legacyDatabaseName)

	// Insert two Signal rows with identical (conversation_id, sender_number, timestamp_ms)
	// directly via SQL so db.New's dedupeSignalMessages would delete one if called.
	raw, err := db.OpenMaintenance(path)
	if err != nil {
		t.Fatalf("OpenMaintenance(): %v", err)
	}
	for _, msg := range []*db.Message{
		{MessageID: "sig-dup-1", ConversationID: "c1", SenderNumber: "+15550001111", Body: "dup body " + compactTestBodyMarker, TimestampMS: 1_750_000_000_000, SourcePlatform: "signal"},
		{MessageID: "sig-dup-2", ConversationID: "c1", SenderNumber: "+15550001111", Body: "dup body longer " + compactTestBodyMarker, TimestampMS: 1_750_000_000_000, SourcePlatform: "signal"},
	} {
		if err := raw.UpsertMessage(msg); err != nil {
			raw.Close()
			t.Fatalf("UpsertMessage(%s): %v", msg.MessageID, err)
		}
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("close raw: %v", err)
	}

	original, err := readOnlyContentDigest(ctx, path)
	if err != nil {
		t.Fatalf("digest original: %v", err)
	}
	out, err := executeCompact(ctx, compactOptions{dataDir: dataDir, apply: true}, testCompactDependencies(t))
	if err != nil {
		t.Fatalf("compact --apply: %v", err)
	}
	if !out.Applied || out.After == nil {
		t.Fatalf("compact --apply did not complete: %+v", out)
	}
	afterDigest, err := readOnlyContentDigest(ctx, path)
	if err != nil {
		t.Fatalf("digest rewritten: %v", err)
	}
	if changed := db.ChangedTables(original, afterDigest); len(changed) != 0 {
		t.Fatalf("compact altered rows in %v (migrations/dedupe should not run)", changed)
	}
}

func TestCompactHandlesQueryAndHashCharactersInDataDir(t *testing.T) {
	ctx := context.Background()
	parent := t.TempDir()
	dataDir := filepath.Join(parent, "dir?mode=ro#frag")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	path := filepath.Join(dataDir, legacyDatabaseName)
	raw, err := sql.Open("sqlite", "file:"+strings.NewReplacer("?", "%3F", "#", "%23").Replace(filepath.ToSlash(path))+"?mode=rwc")
	if err != nil {
		t.Fatalf("open raw: %v", err)
	}
	if _, err := raw.Exec(`PRAGMA journal_mode=WAL`); err != nil {
		raw.Close()
		t.Fatalf("WAL: %v", err)
	}
	raw.Close()
	store, err := db.New("file:" + strings.NewReplacer("?", "%3F", "#", "%23").Replace(filepath.ToSlash(path)) + "?mode=rwc")
	if err != nil {
		t.Fatalf("db.New: %v", err)
	}
	saveAndThinMessages(t, store, thinnedStoreMessages(), 1500, 10)
	store.Close()

	out, err := executeCompact(ctx, compactOptions{dataDir: dataDir, apply: true}, testCompactDependencies(t))
	if err != nil {
		t.Fatalf("compact --apply in path with ? and #: %v", err)
	}
	if !out.Applied || out.After == nil || out.After.AutoVacuum != "incremental" || out.After.FreePages != 0 {
		t.Fatalf("unexpected output: %+v", out)
	}
	// Ensure no stray truncated "dir" file was created in parent.
	if _, err := os.Stat(filepath.Join(parent, "dir")); !os.IsNotExist(err) {
		t.Fatalf("stray file created at %s: %v", filepath.Join(parent, "dir"), err)
	}
}

func TestCompactReportsAppliedWhenPostVacuumCheckFails(t *testing.T) {
	ctx := context.Background()
	dataDir, _ := buildBloatedLegacyStore(t)
	deps := testCompactDependencies(t)
	deps.compactStore = func(ctx context.Context, s *db.Store, expected map[string]db.TableDigest) (db.CompactReport, map[string]db.TableDigest, error) {
		report, _, err := s.CompactVerified(ctx, expected)
		if err != nil {
			return report, nil, err
		}
		// Simulate a post-VACUUM checkpoint/stats failure inside Store.Compact
		// after VACUUM has already committed.
		return report, nil, fmt.Errorf("compact: checkpoint: simulated failure after vacuum")
	}

	out, err := executeCompact(ctx, compactOptions{dataDir: dataDir, apply: true}, deps)
	if got := ExitCode(err); got != rewriteFailureExitCode {
		t.Fatalf("ExitCode = %d, want %d (%v)", got, rewriteFailureExitCode, err)
	}
	if !out.Applied {
		t.Fatalf("Applied = false after VACUUM committed; want true (%+v)", out)
	}
	var summary bytes.Buffer
	writeCompactSummary(&summary, out)
	if strings.Contains(summary.String(), "Nothing was rewritten") {
		t.Fatalf("summary falsely claims nothing was rewritten:\n%s", summary.String())
	}
}

func TestCompactRefusesHardLinkedInstanceLockWithoutTruncatingDatabase(t *testing.T) {
	dataDir, _ := buildBloatedLegacyStore(t)
	path := filepath.Join(dataDir, legacyDatabaseName)
	before := fileSHA256(t, path)
	lockPath := filepath.Join(dataDir, instanceLockName)
	if err := os.Link(path, lockPath); err != nil {
		t.Fatalf("hard-link instance.lock -> messages.db: %v", err)
	}

	_, err := executeCompact(context.Background(), compactOptions{dataDir: dataDir, apply: true}, testCompactDependencies(t))
	if got := ExitCode(err); got != preflightExitCode {
		t.Fatalf("ExitCode = %d, want %d (%v)", got, preflightExitCode, err)
	}
	if fileSHA256(t, path) != before {
		t.Fatal("hard-linked instance.lock caused messages.db to be modified or truncated")
	}
}

func TestCompactStopsWhenStoreChangesRightBeforeExclusiveRewrite(t *testing.T) {
	dataDir, _ := buildBloatedLegacyStore(t)
	path := filepath.Join(dataDir, legacyDatabaseName)
	before := legacyStoreStats(t, path)
	deps := testCompactDependencies(t)
	deps.beforeRewrite = func() error {
		store, err := db.OpenMaintenance(path)
		if err != nil {
			return err
		}
		defer store.Close()
		return store.UpsertMessage(&db.Message{
			MessageID:      "boundary-write",
			ConversationID: "c1",
			Body:           "late write " + compactTestBodyMarker,
			TimestampMS:    1_800_000_000_001,
			SourcePlatform: "sms",
		})
	}

	out, err := executeCompact(context.Background(), compactOptions{dataDir: dataDir, apply: true}, deps)
	if got := ExitCode(err); got != verificationFailureExitCode {
		t.Fatalf("ExitCode = %d, want %d (%v)", got, verificationFailureExitCode, err)
	}
	if out.Applied {
		t.Fatal("compact rewrote the store despite a write at the pre-VACUUM boundary")
	}
	after := legacyStoreStats(t, path)
	if after.AutoVacuum != "none" {
		t.Fatalf("auto_vacuum changed to %s despite refused rewrite", after.AutoVacuum)
	}
	if after.FreePages == 0 || after.FreePages > before.FreePages {
		t.Fatalf("unexpected store stats after refused rewrite: %+v vs before %+v", after, before)
	}
}

func TestCompactRejectsNonStickyGroupWritableBackupParent(t *testing.T) {
	dataDir, _ := buildBloatedLegacyStore(t)
	untrustedParent := filepath.Join(t.TempDir(), "shared")
	if err := os.Mkdir(untrustedParent, 0o775); err != nil {
		t.Fatalf("mkdir shared: %v", err)
	}
	if err := os.Chmod(untrustedParent, 0o775); err != nil {
		t.Fatalf("chmod shared: %v", err)
	}
	backupDir := filepath.Join(untrustedParent, "backup")

	_, err := executeCompact(context.Background(), compactOptions{dataDir: dataDir, backupDir: backupDir, apply: true}, testCompactDependencies(t))
	if got := ExitCode(err); got != preflightExitCode {
		t.Fatalf("ExitCode = %d, want %d (%v)", got, preflightExitCode, err)
	}
	if _, statErr := os.Lstat(backupDir); !os.IsNotExist(statErr) {
		t.Fatalf("backup directory should not have been created under untrusted parent: %v", statErr)
	}
}

func TestCompactRefusesSymlinkedDatabasePointingToLock(t *testing.T) {
	dataDir, _ := buildBloatedLegacyStore(t)
	path := filepath.Join(dataDir, legacyDatabaseName)
	lockPath := filepath.Join(dataDir, instanceLockName)
	// Move the real DB to instance.lock and point messages.db -> instance.lock.
	if err := os.Rename(path, lockPath); err != nil {
		t.Fatalf("rename messages.db -> instance.lock: %v", err)
	}
	if err := os.Symlink(lockPath, path); err != nil {
		t.Fatalf("symlink messages.db -> instance.lock: %v", err)
	}
	before := fileSHA256(t, lockPath)

	_, err := executeCompact(context.Background(), compactOptions{dataDir: dataDir, apply: true}, testCompactDependencies(t))
	if got := ExitCode(err); got != preflightExitCode {
		t.Fatalf("ExitCode = %d, want %d (%v)", got, preflightExitCode, err)
	}
	if fileSHA256(t, lockPath) != before {
		t.Fatal("symlinked messages.db -> instance.lock allowed the database file to be modified")
	}
}

func TestCompactCheckpointOnlyRetrySucceedsWithZeroFreeSpace(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	path := filepath.Join(dataDir, legacyDatabaseName)
	store, err := db.New(path)
	if err != nil {
		t.Fatalf("db.New: %v", err)
	}
	if err := store.UpsertConversation(&db.Conversation{ConversationID: "c1", Name: "c1"}); err != nil {
		store.Close()
		t.Fatalf("UpsertConversation: %v", err)
	}
	if err := store.UpsertMessage(&db.Message{
		MessageID:      "m1",
		ConversationID: "c1",
		Body:           strings.Repeat("a", 4096),
		TimestampMS:    1_700_000_000_000,
		SourcePlatform: "sms",
	}); err != nil {
		store.Close()
		t.Fatalf("UpsertMessage: %v", err)
	}
	// Hold a read-only connection open while closing store so the WAL stays non-empty.
	reader, err := openReadOnlySQLite(ctx, path)
	if err != nil {
		store.Close()
		t.Fatalf("open reader: %v", err)
	}
	rtx, err := reader.BeginTx(ctx, nil)
	if err != nil {
		reader.Close()
		store.Close()
		t.Fatalf("begin reader: %v", err)
	}
	var n int
	_ = rtx.QueryRowContext(ctx, `SELECT count(*) FROM messages`).Scan(&n)
	store.Close()
	rtx.Rollback()
	reader.Close()

	before := legacyStoreStats(t, path)
	if before.AutoVacuum != "incremental" || before.FreePages != 0 || before.WALBytes == 0 {
		t.Fatalf("setup: want incremental with 0 free pages and non-empty WAL, got %+v", before)
	}

	deps := testCompactDependencies(t)
	deps.availableBytes = func(string) (uint64, error) { return 0, nil }
	out, err := executeCompact(ctx, compactOptions{dataDir: dataDir, apply: true}, deps)
	if err != nil {
		t.Fatalf("checkpoint-only retry with 0 free disk failed: %v", err)
	}
	if !out.Applied || out.After == nil || out.After.WALBytes != 0 || out.BackupPath != "" {
		t.Fatalf("unexpected checkpoint-only output: %+v", out)
	}
}
