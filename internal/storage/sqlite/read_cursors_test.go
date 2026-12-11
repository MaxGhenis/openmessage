package sqlite

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestReadCursorUpsertIsMonotone(t *testing.T) {
	store, _ := openOutboxTestRepository(t, func() time.Time {
		return time.UnixMilli(outboxTestTimeMS)
	})
	seedMessageConversation(t, store, "conversation-a", "account-a")
	seedOutboxTestDevice(t, store, "device-a", "account-a")
	for _, messageID := range []string{"message-first", "message-equal", "message-forward"} {
		seedOutboxTestMessage(t, store, messageID, "account-a", "conversation-a")
	}

	firstID := "message-first"
	first := ReadCursor{
		AccountID:         "account-a",
		DeviceID:          "device-a",
		ConversationID:    "conversation-a",
		LastReadMessageID: &firstID,
		LastReadAtMS:      100,
		UpdatedAtMS:       1_000,
	}
	if err := store.UpsertReadCursor(first); err != nil {
		t.Fatalf("UpsertReadCursor(first): %v", err)
	}
	assertReadCursor(t, store, first)

	backwardID := "message-equal"
	backward := first
	backward.LastReadMessageID = &backwardID
	backward.LastReadAtMS = 99
	backward.UpdatedAtMS = 2_000
	if err := store.UpsertReadCursor(backward); err != nil {
		t.Fatalf("UpsertReadCursor(backward): %v", err)
	}
	assertReadCursor(t, store, first)

	equal := backward
	equal.LastReadAtMS = 100
	equal.UpdatedAtMS = 3_000
	if err := store.UpsertReadCursor(equal); err != nil {
		t.Fatalf("UpsertReadCursor(equal): %v", err)
	}
	assertReadCursor(t, store, equal)

	forwardID := "message-forward"
	forward := equal
	forward.LastReadMessageID = &forwardID
	forward.LastReadAtMS = 101
	forward.UpdatedAtMS = 4_000
	if err := store.UpsertReadCursor(forward); err != nil {
		t.Fatalf("UpsertReadCursor(forward): %v", err)
	}
	assertReadCursor(t, store, forward)
}

func TestReadCursorAllowsNullMessageAtZero(t *testing.T) {
	store, _ := openOutboxTestRepository(t, func() time.Time {
		return time.UnixMilli(outboxTestTimeMS)
	})
	seedMessageConversation(t, store, "conversation-a", "account-a")
	seedOutboxTestDevice(t, store, "device-a", "account-a")
	sourceUpdatedAtMS := int64(500)
	cursor := ReadCursor{
		AccountID:         "account-a",
		DeviceID:          "device-a",
		ConversationID:    "conversation-a",
		LastReadAtMS:      0,
		SourceUpdatedAtMS: &sourceUpdatedAtMS,
		UpdatedAtMS:       1_000,
	}
	if err := store.UpsertReadCursor(cursor); err != nil {
		t.Fatalf("UpsertReadCursor(): %v", err)
	}
	got, err := store.GetReadCursor("device-a", "conversation-a")
	if err != nil {
		t.Fatalf("GetReadCursor(): %v", err)
	}
	if got.LastReadMessageID != nil || got.LastReadAtMS != 0 || got.SourceUpdatedAtMS != nil {
		t.Fatalf("GetReadCursor() = %+v, want null message/source and zero time", got)
	}
}

func TestReadCursorForeignKeysAndChecksMapConstraintErrors(t *testing.T) {
	tests := []struct {
		name   string
		cursor func(*testing.T, *Store) ReadCursor
	}{
		{
			name: "unknown device",
			cursor: func(_ *testing.T, _ *Store) ReadCursor {
				messageID := "message-a"
				return ReadCursor{
					AccountID: "account-a", DeviceID: "missing", ConversationID: "conversation-a",
					LastReadMessageID: &messageID, LastReadAtMS: 100, UpdatedAtMS: 1_000,
				}
			},
		},
		{
			name: "cross-account device",
			cursor: func(t *testing.T, store *Store) ReadCursor {
				seedMessageAccount(t, store, "account-b", "test-b")
				seedOutboxTestDevice(t, store, "device-b", "account-b")
				messageID := "message-a"
				return ReadCursor{
					AccountID: "account-a", DeviceID: "device-b", ConversationID: "conversation-a",
					LastReadMessageID: &messageID, LastReadAtMS: 100, UpdatedAtMS: 1_000,
				}
			},
		},
		{
			name: "cross-account conversation",
			cursor: func(t *testing.T, store *Store) ReadCursor {
				seedMessageAccount(t, store, "account-b", "test-b")
				seedMessageConversation(t, store, "conversation-b", "account-b")
				seedOutboxTestMessage(t, store, "message-b", "account-b", "conversation-b")
				messageID := "message-b"
				return ReadCursor{
					AccountID: "account-a", DeviceID: "device-a", ConversationID: "conversation-b",
					LastReadMessageID: &messageID, LastReadAtMS: 100, UpdatedAtMS: 1_000,
				}
			},
		},
		{
			name: "cross-conversation message",
			cursor: func(t *testing.T, store *Store) ReadCursor {
				seedMessageConversation(t, store, "conversation-b", "account-a")
				seedOutboxTestMessage(t, store, "message-b", "account-a", "conversation-b")
				messageID := "message-b"
				return ReadCursor{
					AccountID: "account-a", DeviceID: "device-a", ConversationID: "conversation-a",
					LastReadMessageID: &messageID, LastReadAtMS: 100, UpdatedAtMS: 1_000,
				}
			},
		},
		{
			name: "message requires positive read time",
			cursor: func(_ *testing.T, _ *Store) ReadCursor {
				messageID := "message-a"
				return ReadCursor{
					AccountID: "account-a", DeviceID: "device-a", ConversationID: "conversation-a",
					LastReadMessageID: &messageID, LastReadAtMS: 0, UpdatedAtMS: 1_000,
				}
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			store, _ := openOutboxTestRepository(t, func() time.Time {
				return time.UnixMilli(outboxTestTimeMS)
			})
			seedMessageConversation(t, store, "conversation-a", "account-a")
			seedOutboxTestDevice(t, store, "device-a", "account-a")
			seedOutboxTestMessage(t, store, "message-a", "account-a", "conversation-a")
			if err := store.UpsertReadCursor(test.cursor(t, store)); !errors.Is(err, ErrConstraintViolation) {
				t.Fatalf("UpsertReadCursor() error = %v, want ErrConstraintViolation", err)
			}
			assertRowCount(t, store.db, "read_cursors", 0)
		})
	}
}

func TestGetReadCursorMissingReturnsNotFound(t *testing.T) {
	store, _ := openOutboxTestRepository(t, func() time.Time {
		return time.UnixMilli(outboxTestTimeMS)
	})
	if _, err := store.GetReadCursor("missing-device", "missing-conversation"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetReadCursor(missing) error = %v, want ErrNotFound", err)
	}
}

func assertReadCursor(t *testing.T, store *Store, want ReadCursor) {
	t.Helper()
	got, err := store.GetReadCursor(want.DeviceID, want.ConversationID)
	if err != nil {
		t.Fatalf("GetReadCursor(): %v", err)
	}
	if got.AccountID != want.AccountID || got.DeviceID != want.DeviceID ||
		got.ConversationID != want.ConversationID || got.LastReadAtMS != want.LastReadAtMS ||
		got.UpdatedAtMS != want.UpdatedAtMS || got.SourceUpdatedAtMS != nil ||
		(got.LastReadMessageID == nil) != (want.LastReadMessageID == nil) ||
		(got.LastReadMessageID != nil && *got.LastReadMessageID != *want.LastReadMessageID) {
		t.Fatalf("GetReadCursor() = %+v, want %+v", got, want)
	}
}

func TestReadCursorLastReadRowIDAndPauseGenerationGuard(t *testing.T) {
	store, repository := openOutboxTestRepository(t, func() time.Time {
		return time.UnixMilli(outboxTestTimeMS)
	})
	seedMessageConversation(t, store, "conversation-a", "account-a")
	seedOutboxTestDevice(t, store, "device-a", "account-a")
	seedOutboxTestMessage(t, store, "msg-200", "account-a", "conversation-a")
	seedOutboxTestMessage(t, store, "msg-150", "account-a", "conversation-a")

	msg200ID := "msg-200"
	if err := store.UpsertReadCursor(ReadCursor{
		AccountID:         "account-a",
		DeviceID:          "device-a",
		ConversationID:    "conversation-a",
		LastReadMessageID: &msg200ID,
		LastReadAtMS:      200,
		LastReadRowID:     1,
		UpdatedAtMS:       1_000,
	}); err != nil {
		t.Fatalf("UpsertReadCursor(initial): %v", err)
	}
	// Backdated local-only suppression advances LastReadRowID even when LastReadAtMS < existing.
	if err := store.UpsertReadCursor(ReadCursor{
		AccountID:         "account-a",
		DeviceID:          "device-a",
		ConversationID:    "conversation-a",
		LastReadMessageID: &msg200ID,
		LastReadAtMS:      150,
		LastReadRowID:     2,
		UpdatedAtMS:       2_000,
	}); err != nil {
		t.Fatalf("UpsertReadCursor(backdated rowid): %v", err)
	}
	got, err := store.GetReadCursor("device-a", "conversation-a")
	if err != nil {
		t.Fatalf("GetReadCursor(): %v", err)
	}
	if got.LastReadAtMS != 200 || got.LastReadRowID != 2 || got.LastReadMessageID == nil || *got.LastReadMessageID != "msg-200" {
		t.Fatalf("got cursor = %+v, want LastReadAtMS=200 LastReadRowID=2 LastReadMessageID=msg-200", got)
	}

	// PauseReadReceipts bumps generation and cancels queued read items, then rejects stale generation enqueues.
	gen0, err := store.GetReadReceiptPauseGeneration(context.Background())
	if err != nil || gen0 != 0 {
		t.Fatalf("initial pause generation = %d, %v; want 0, nil", gen0, err)
	}
	queued, _, err := repository.EnqueueReadReceiptsBatchAtGeneration(context.Background(), []ReadReceiptBatchEntry{{
		Item: NewOutboxItem{
			OutboxID: "ob-read-gen0", AccountID: "account-a", ConversationID: "conversation-a",
			Kind: OutboxKindRead, IdempotencyKey: "k-gen0", PayloadHash: "h-gen0",
			Operation: "mark_read", TransportRequestID: "req-gen0",
		},
		Receipt: OutboxReadReceipt{DeviceID: "device-a", LastReadMessageID: "msg-200", ReadAtMS: 200},
	}}, ReadCursor{
		AccountID: "account-a", DeviceID: "device-a", ConversationID: "conversation-a",
		LastReadMessageID: &msg200ID, LastReadAtMS: 200, LastReadRowID: 2, UpdatedAtMS: 3_000,
	}, &gen0)
	if err != nil || len(queued) != 1 {
		t.Fatalf("EnqueueReadReceiptsBatchAtGeneration(gen0) = %+v, %v", queued, err)
	}
	gen1, canceled, err := repository.PauseReadReceipts(context.Background())
	if err != nil || gen1 != 1 || canceled != 1 {
		t.Fatalf("PauseReadReceipts() = (gen=%d, canceled=%d, err=%v), want (1, 1, nil)", gen1, canceled, err)
	}
	staleItem, _, err := repository.EnqueueReadReceiptsBatchAtGeneration(context.Background(), []ReadReceiptBatchEntry{{
		Item: NewOutboxItem{
			OutboxID: "ob-read-stale", AccountID: "account-a", ConversationID: "conversation-a",
			Kind: OutboxKindRead, IdempotencyKey: "k-stale", PayloadHash: "h-stale",
			Operation: "mark_read", TransportRequestID: "req-stale",
		},
		Receipt: OutboxReadReceipt{DeviceID: "device-a", LastReadMessageID: "msg-150", ReadAtMS: 250},
	}}, ReadCursor{
		AccountID: "account-a", DeviceID: "device-a", ConversationID: "conversation-a",
		LastReadMessageID: &msg200ID, LastReadAtMS: 250, LastReadRowID: 2, UpdatedAtMS: 4_000,
	}, &gen0)
	if !errors.Is(err, ErrReadReceiptsPaused) || len(staleItem) != 0 {
		t.Fatalf("EnqueueReadReceiptsBatchAtGeneration(stale gen) = (%+v, %v), want ErrReadReceiptsPaused", staleItem, err)
	}
	if _, findErr := repository.FindByID(context.Background(), "ob-read-stale"); !errors.Is(findErr, ErrNotFound) {
		t.Fatalf("stale outbox item should not exist: %v", findErr)
	}
}

func TestReadCursorClampedMessageIDsMergeAndPrune(t *testing.T) {
	store, _ := openOutboxTestRepository(t, func() time.Time {
		return time.UnixMilli(outboxTestTimeMS)
	})
	seedMessageConversation(t, store, "conversation-a", "account-a")
	seedOutboxTestDevice(t, store, "device-a", "account-a")
	for _, id := range []string{"m1", "m2", "m3"} {
		seedOutboxTestMessage(t, store, id, "account-a", "conversation-a")
	}
	repo, err := NewMessageRepository(store, func() time.Time { return time.UnixMilli(outboxTestTimeMS) })
	if err != nil {
		t.Fatal(err)
	}
	seqs, err := repo.GetMessageRowIDs(context.Background(), []string{"m1", "m2", "m3"})
	if err != nil {
		t.Fatal(err)
	}
	if !(seqs["m1"] < seqs["m2"] && seqs["m2"] < seqs["m3"]) {
		t.Fatalf("unexpected row seq order: %+v", seqs)
	}

	m2ID := "m2"
	if err := store.UpsertReadCursor(ReadCursor{
		AccountID:         "account-a",
		DeviceID:          "device-a",
		ConversationID:    "conversation-a",
		LastReadMessageID: &m2ID,
		LastReadAtMS:      2000,
		LastReadRowID:     seqs["m1"] - 1,
		ClampedMessageIDs: []string{"m2"},
		UpdatedAtMS:       1_000,
	}); err != nil {
		t.Fatal(err)
	}
	got, err := store.GetReadCursor("device-a", "conversation-a")
	if err != nil {
		t.Fatal(err)
	}
	if len(got.ClampedMessageIDs) != 1 || got.ClampedMessageIDs[0] != "m2" {
		t.Fatalf("initial ClampedMessageIDs = %v, want [m2]", got.ClampedMessageIDs)
	}

	// Out-of-order older timestamp upsert still merges m3 without overwriting m2 anchor.
	m3ID := "m3"
	if err := store.UpsertReadCursor(ReadCursor{
		AccountID:         "account-a",
		DeviceID:          "device-a",
		ConversationID:    "conversation-a",
		LastReadMessageID: &m3ID,
		LastReadAtMS:      1500,
		LastReadRowID:     seqs["m1"] - 1,
		ClampedMessageIDs: []string{"m3", "m2"},
		UpdatedAtMS:       2_000,
	}); err != nil {
		t.Fatal(err)
	}
	got, err = store.GetReadCursor("device-a", "conversation-a")
	if err != nil {
		t.Fatal(err)
	}
	if got.LastReadAtMS != 2000 || got.LastReadMessageID == nil || *got.LastReadMessageID != "m2" ||
		len(got.ClampedMessageIDs) != 2 || got.ClampedMessageIDs[0] != "m2" || got.ClampedMessageIDs[1] != "m3" {
		t.Fatalf("merged cursor = %+v, want LastReadAtMS=2000 LastReadMessageID=m2 ClampedMessageIDs=[m2 m3]", got)
	}

	// Advancing LastReadRowID past m2 prunes m2 while keeping m3.
	if err := store.UpsertReadCursor(ReadCursor{
		AccountID:         "account-a",
		DeviceID:          "device-a",
		ConversationID:    "conversation-a",
		LastReadMessageID: &m2ID,
		LastReadAtMS:      2500,
		LastReadRowID:     seqs["m2"],
		UpdatedAtMS:       3_000,
	}); err != nil {
		t.Fatal(err)
	}
	got, err = store.GetLatestReadCursorForConversation(context.Background(), "conversation-a")
	if err != nil {
		t.Fatal(err)
	}
	if len(got.ClampedMessageIDs) != 1 || got.ClampedMessageIDs[0] != "m3" {
		t.Fatalf("partially pruned ClampedMessageIDs = %v, want [m3]", got.ClampedMessageIDs)
	}

	// Deleting a clamped message row drops its ID from ClampedMessageIDs even without advancing LastReadRowID.
	seedOutboxTestMessage(t, store, "m4", "account-a", "conversation-a")
	if err := store.UpsertReadCursor(ReadCursor{
		AccountID:         "account-a",
		DeviceID:          "device-a",
		ConversationID:    "conversation-a",
		LastReadMessageID: &m2ID,
		LastReadAtMS:      2500,
		LastReadRowID:     seqs["m2"],
		ClampedMessageIDs: []string{"m4"},
		UpdatedAtMS:       3_500,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`DELETE FROM messages WHERE message_id = 'm4'`); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertReadCursor(ReadCursor{
		AccountID:         "account-a",
		DeviceID:          "device-a",
		ConversationID:    "conversation-a",
		LastReadMessageID: &m2ID,
		LastReadAtMS:      2500,
		LastReadRowID:     seqs["m2"],
		UpdatedAtMS:       3_600,
	}); err != nil {
		t.Fatal(err)
	}
	got, err = store.GetReadCursor("device-a", "conversation-a")
	if err != nil {
		t.Fatal(err)
	}
	if len(got.ClampedMessageIDs) != 1 || got.ClampedMessageIDs[0] != "m3" {
		t.Fatalf("ClampedMessageIDs after deleting m4 = %v, want [m3]", got.ClampedMessageIDs)
	}

	// Advancing past m3 prunes remaining clamped IDs.
	if err := store.UpsertReadCursor(ReadCursor{
		AccountID:         "account-a",
		DeviceID:          "device-a",
		ConversationID:    "conversation-a",
		LastReadMessageID: &m3ID,
		LastReadAtMS:      3000,
		LastReadRowID:     seqs["m3"],
		UpdatedAtMS:       4_000,
	}); err != nil {
		t.Fatal(err)
	}
	got, err = store.GetReadCursor("device-a", "conversation-a")
	if err != nil {
		t.Fatal(err)
	}
	if len(got.ClampedMessageIDs) != 0 {
		t.Fatalf("fully pruned ClampedMessageIDs = %v, want empty", got.ClampedMessageIDs)
	}
}

func TestReadCursorPendingTargetIDsMergeAndClear(t *testing.T) {
	store, _ := openOutboxTestRepository(t, func() time.Time {
		return time.UnixMilli(outboxTestTimeMS)
	})
	seedMessageConversation(t, store, "conversation-a", "account-a")
	seedOutboxTestDevice(t, store, "device-a", "account-a")
	for _, id := range []string{"m1", "m2", "m3"} {
		seedOutboxTestMessage(t, store, id, "account-a", "conversation-a")
	}
	repo, err := NewMessageRepository(store, func() time.Time { return time.UnixMilli(outboxTestTimeMS) })
	if err != nil {
		t.Fatal(err)
	}
	seqs, err := repo.GetMessageRowIDs(context.Background(), []string{"m1", "m2", "m3"})
	if err != nil {
		t.Fatal(err)
	}

	m3ID := "m3"
	if err := store.UpsertReadCursor(ReadCursor{
		AccountID:         "account-a",
		DeviceID:          "device-a",
		ConversationID:    "conversation-a",
		LastReadMessageID: &m3ID,
		LastReadAtMS:      3000,
		LastReadRowID:     seqs["m2"],
		PendingTargetIDs:  []string{"m1"},
		UpdatedAtMS:       1_000,
	}); err != nil {
		t.Fatal(err)
	}

	// Advancing LastReadRowID without PendingTargetIDs/ClearPendingTargetIDs preserves m1.
	if err := store.UpsertReadCursor(ReadCursor{
		AccountID:         "account-a",
		DeviceID:          "device-a",
		ConversationID:    "conversation-a",
		LastReadMessageID: &m3ID,
		LastReadAtMS:      3000,
		LastReadRowID:     seqs["m3"],
		UpdatedAtMS:       2_000,
	}); err != nil {
		t.Fatal(err)
	}
	got, err := store.GetReadCursor("device-a", "conversation-a")
	if err != nil {
		t.Fatal(err)
	}
	if len(got.PendingTargetIDs) != 1 || got.PendingTargetIDs[0] != "m1" {
		t.Fatalf("PendingTargetIDs after advancing rowid = %v, want [m1]", got.PendingTargetIDs)
	}

	// Merging another pending target keeps both, and clearing only m1 leaves m2.
	if err := store.UpsertReadCursor(ReadCursor{
		AccountID:             "account-a",
		DeviceID:              "device-a",
		ConversationID:        "conversation-a",
		LastReadMessageID:     &m3ID,
		LastReadAtMS:          3000,
		LastReadRowID:         seqs["m3"],
		PendingTargetIDs:      []string{"m2"},
		ClearPendingTargetIDs: []string{"m1"},
		UpdatedAtMS:           3_000,
	}); err != nil {
		t.Fatal(err)
	}
	got, err = store.GetReadCursor("device-a", "conversation-a")
	if err != nil {
		t.Fatal(err)
	}
	if len(got.PendingTargetIDs) != 1 || got.PendingTargetIDs[0] != "m2" {
		t.Fatalf("PendingTargetIDs after merge+clear = %v, want [m2]", got.PendingTargetIDs)
	}
}
