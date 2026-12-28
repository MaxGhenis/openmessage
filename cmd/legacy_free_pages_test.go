//go:build unix

package cmd

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/maxghenis/openmessage/internal/db"
)

// testReclaimStep is small, so even the smaller stores the race job builds
// hold several steps of free pages.
const testReclaimStep = 16 << 10

// testReclaimer has small thresholds, so a test store exercises several
// steps.
func testReclaimer(store *db.Store, logs *bytes.Buffer) *legacyFreePageReclaimer {
	r := newLegacyFreePageReclaimer(store, zerolog.New(logs))
	r.minFree = 4 * testReclaimStep
	r.step = testReclaimStep
	r.pause = 0
	r.warnFree = 4 * testReclaimStep
	return r
}

func newIncrementalStoreWithFreePages(t *testing.T) (*db.Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), legacyDatabaseName)
	store, err := db.New(path)
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	t.Cleanup(func() { store.Close() })
	saveAndThinMessages(t, store, thinnedStoreMessages(), 1500, 10)
	return store, path
}

func TestLegacyFreePageReclaimerReturnsEveryFreePageAndKeepsEveryRow(t *testing.T) {
	ctx := context.Background()
	store, path := newIncrementalStoreWithFreePages(t)
	if _, err := store.CheckpointPassive(ctx); err != nil {
		t.Fatalf("initial CheckpointPassive(): %v", err)
	}
	physicalBefore, err := fileSizeOrZero(path)
	if err != nil {
		t.Fatalf("stat before: %v", err)
	}
	before, err := store.StorageStats(ctx)
	if err != nil {
		t.Fatalf("StorageStats(): %v", err)
	}
	if before.AutoVacuum != db.AutoVacuumIncremental || before.FreeBytes() < 4*testReclaimStep {
		t.Fatalf("setup: %+v, want an incremental store with several steps of free pages", before)
	}
	digest, err := store.ContentDigest(ctx)
	if err != nil {
		t.Fatalf("ContentDigest(): %v", err)
	}

	var logs bytes.Buffer
	freed, err := testReclaimer(store, &logs).pass(ctx)
	if err != nil {
		t.Fatalf("pass(): %v", err)
	}
	after, err := store.StorageStats(ctx)
	if err != nil {
		t.Fatalf("StorageStats(): %v", err)
	}
	if freed != before.FreeBytes() || after.FreePages != 0 {
		t.Errorf("pass freed %d of %d free bytes, %d free pages left", freed, before.FreeBytes(), after.FreePages)
	}
	if after.PageCount > before.PageCount-before.FreePages {
		t.Errorf("pages %d -> %d with %d free; the file should lose at least the free pages", before.PageCount, after.PageCount, before.FreePages)
	}
	// Verify the physical file on disk actually shrank while the store stays open.
	physicalAfter, err := fileSizeOrZero(path)
	if err != nil {
		t.Fatalf("stat after: %v", err)
	}
	if physicalAfter >= physicalBefore || physicalAfter != after.FileBytes() {
		t.Errorf("physical file while open: %d -> %d bytes, want %d bytes", physicalBefore, physicalAfter, after.FileBytes())
	}
	if got, err := store.ContentDigest(ctx); err != nil || len(db.ChangedTables(digest, got)) != 0 {
		t.Errorf("tables changed: %v (err %v)", db.ChangedTables(digest, got), err)
	}
	if !strings.Contains(logs.String(), "freed_bytes") {
		t.Errorf("pass did not log what it returned: %s", logs.String())
	}
}

func TestLegacyFreePageReclaimerLeavesASmallFreelist(t *testing.T) {
	ctx := context.Background()
	store, _ := newIncrementalStoreWithFreePages(t)
	before, err := store.StorageStats(ctx)
	if err != nil {
		t.Fatalf("StorageStats(): %v", err)
	}
	var logs bytes.Buffer
	r := testReclaimer(store, &logs)
	r.minFree = before.FreeBytes() + 1
	if freed, err := r.pass(ctx); err != nil || freed != 0 {
		t.Fatalf("pass() = %d, %v; want nothing under the threshold", freed, err)
	}
	if after, err := store.StorageStats(ctx); err != nil || after != before {
		t.Fatalf("stats %+v -> %+v (err %v)", before, after, err)
	}
}

// A store without auto-vacuum can't hand pages back in steps, so the
// reclaimer says once how to compact it and changes nothing.
func TestLegacyFreePageReclaimerSaysOnceToCompactAStoreWithoutAutoVacuum(t *testing.T) {
	ctx := context.Background()
	dataDir, _ := buildBloatedLegacyStore(t)
	store, err := db.New(filepath.Join(dataDir, legacyDatabaseName))
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer store.Close()
	before, err := store.StorageStats(ctx)
	if err != nil {
		t.Fatalf("StorageStats(): %v", err)
	}
	var logs bytes.Buffer
	r := testReclaimer(store, &logs)
	if before.FreeBytes() < r.warnFree {
		t.Fatalf("setup: %d free bytes, want at least the %d that draw the warning", before.FreeBytes(), r.warnFree)
	}
	for i := 0; i < 2; i++ {
		if freed, err := r.pass(ctx); err != nil || freed != 0 {
			t.Fatalf("pass %d = %d, %v; want nothing freed", i, freed, err)
		}
	}
	if got := strings.Count(logs.String(), "openmessage compact --apply"); got != 1 {
		t.Errorf("warned %d times, want once:\n%s", got, logs.String())
	}
	if after, err := store.StorageStats(ctx); err != nil || after != before {
		t.Fatalf("stats %+v -> %+v (err %v)", before, after, err)
	}
}

func TestLegacyFreePageReclaimerRunsPassesUntilCancelled(t *testing.T) {
	store, _ := newIncrementalStoreWithFreePages(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	var logs bytes.Buffer
	r := testReclaimer(store, &logs)
	go func() {
		r.run(ctx, time.Millisecond, time.Millisecond)
		close(done)
	}()
	deadline := time.Now().Add(30 * time.Second)
	for {
		stats, err := store.StorageStats(context.Background())
		if err != nil {
			t.Fatalf("StorageStats(): %v", err)
		}
		if stats.FreePages == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("free pages still %d after 30 s of passes", stats.FreePages)
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("run did not return after its context ended")
	}
}

// Tail-only reclaims write fewer than SQLite's 1,000-frame auto-checkpoint
// threshold. When an active reader delays the passive checkpoint, the
// reclaimer remembers and retries on a later pass even after FreePages == 0,
// shrinking the physical file on disk while the store remains open.
func TestLegacyFreePageReclaimerRetriesDeferredPassiveCheckpoint(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), legacyDatabaseName)
	store, err := db.New(path)
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer store.Close()
	if err := store.UpsertConversation(&db.Conversation{ConversationID: "c1", Name: "c1"}); err != nil {
		t.Fatalf("UpsertConversation(): %v", err)
	}
	// Write a small prefix and then a large tail, checkpoint so the main file
	// grows to full size, then delete only the tail so incremental_vacuum
	// truncates tail pages in a few WAL frames (< 1,000).
	for i := 0; i < 60; i++ {
		if err := store.UpsertMessage(&db.Message{
			MessageID:      fmt.Sprintf("tail-%03d", i),
			ConversationID: "c1",
			Body:           strings.Repeat("x", 4000),
			TimestampMS:    int64(1_700_000_000_000 + i),
			SourcePlatform: "sms",
		}); err != nil {
			t.Fatalf("UpsertMessage: %v", err)
		}
	}
	if _, err := store.CheckpointPassive(ctx); err != nil {
		t.Fatalf("initial checkpoint: %v", err)
	}
	physicalBefore, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat before: %v", err)
	}
	for i := 10; i < 60; i++ {
		if err := store.DeleteMessageByID(fmt.Sprintf("tail-%03d", i)); err != nil {
			t.Fatalf("DeleteMessageByID: %v", err)
		}
	}

	// Hold an active read snapshot so the passive checkpoint cannot truncate
	// the main file during the first reclaim pass.
	reader, err := openReadOnlySQLite(ctx, path)
	if err != nil {
		t.Fatalf("open reader: %v", err)
	}
	defer reader.Close()
	rtx, err := reader.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin reader tx: %v", err)
	}
	var count int
	if err := rtx.QueryRowContext(ctx, `SELECT count(*) FROM messages`).Scan(&count); err != nil {
		rtx.Rollback()
		t.Fatalf("reader query: %v", err)
	}

	var logs bytes.Buffer
	r := testReclaimer(store, &logs)
	freed, err := r.pass(ctx)
	if err != nil {
		rtx.Rollback()
		t.Fatalf("first pass(): %v", err)
	}
	if freed == 0 {
		rtx.Rollback()
		t.Fatal("first pass freed 0 bytes")
	}
	afterFirst, err := store.StorageStats(ctx)
	if err != nil {
		rtx.Rollback()
		t.Fatalf("StorageStats(): %v", err)
	}
	if afterFirst.FreePages != 0 {
		rtx.Rollback()
		t.Fatalf("FreePages after first pass = %d, want 0", afterFirst.FreePages)
	}
	if !r.checkpointPending {
		rtx.Rollback()
		t.Fatal("checkpointPending = false while active reader held old snapshot")
	}
	duringReader, err := os.Stat(path)
	if err != nil {
		rtx.Rollback()
		t.Fatalf("stat during reader: %v", err)
	}
	if duringReader.Size() < physicalBefore.Size() {
		rtx.Rollback()
		t.Fatalf("physical file shrank from %d to %d despite active reader", physicalBefore.Size(), duringReader.Size())
	}

	// Release the reader; the next pass sees FreePages == 0 but retries the
	// deferred passive checkpoint and shrinks the physical file while open.
	if err := rtx.Rollback(); err != nil {
		t.Fatalf("rollback reader: %v", err)
	}
	if _, err := r.pass(ctx); err != nil {
		t.Fatalf("second pass(): %v", err)
	}
	if r.checkpointPending {
		t.Fatal("checkpointPending still true after reader released")
	}
	physicalAfter, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat after: %v", err)
	}
	if physicalAfter.Size() >= physicalBefore.Size() || physicalAfter.Size() != afterFirst.FileBytes() {
		t.Fatalf("physical file after deferred checkpoint = %d bytes (before %d), want %d", physicalAfter.Size(), physicalBefore.Size(), afterFirst.FileBytes())
	}
}
