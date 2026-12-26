package cutover

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/maxghenis/openmessage/internal/storage/blob"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
	"github.com/maxghenis/openmessage/internal/v2keys"
)

const carryTestNowMS int64 = 2_100_000_000_000

func TestCutoverCarriesPendingOutbox(t *testing.T) {
	ctx := context.Background()
	now := time.UnixMilli(carryTestNowMS)
	old := openCarryTestEndpoint(t, "old", now)
	fresh := openCarryTestEndpoint(t, "fresh", now.Add(time.Second))
	seedCarryAccount(t, old.Store, "account-a")
	seedCarryAccount(t, fresh.Store, "account-a")
	seedCarryConversation(t, old.Store, "old-conversation", "account-a", "remote-thread")
	seedCarryConversation(t, fresh.Store, "fresh-conversation", "account-a", "remote-thread")

	futureMS := now.Add(24 * time.Hour).UnixMilli()
	queued := enqueueCarryText(t, ctx, old, "queued", "old-conversation", futureMS)

	mediaBytes := []byte("pending attachment bytes")
	mediaRef, err := old.BlobStore.Put(ctx, bytes.NewReader(mediaBytes), "image/png", int64(len(mediaBytes)))
	if err != nil {
		t.Fatalf("put old media blob: %v", err)
	}
	notDispatched := enqueueCarryMedia(
		t,
		ctx,
		old,
		"not-dispatched",
		"old-conversation",
		carryTestNowMS,
		mediaRef,
	)
	notDispatchedLease := leaseCarryItem(t, ctx, old, now)
	if notDispatchedLease.OutboxID != notDispatched.OutboxID {
		t.Fatalf("leased outbox ID = %q, want %q", notDispatchedLease.OutboxID, notDispatched.OutboxID)
	}
	if err := old.OutboxRepository.MarkNotDispatched(
		ctx,
		notDispatched.OutboxID,
		*notDispatchedLease.LeaseToken,
		"transport",
		"offline",
		"scripted pre-call failure",
		now.Add(time.Minute),
	); err != nil {
		t.Fatalf("mark not dispatched: %v", err)
	}

	confirmed := enqueueCarryText(t, ctx, old, "confirmed", "old-conversation", carryTestNowMS)
	confirmedLease := leaseCarryItem(t, ctx, old, now)
	markCarryTransportCalled(t, ctx, old, confirmedLease)
	if err := old.OutboxRepository.Confirm(ctx, sqlite.Confirmation{
		OutboxID:       confirmed.OutboxID,
		LeaseToken:     *confirmedLease.LeaseToken,
		ResultRemoteID: "confirmed-remote",
	}); err != nil {
		t.Fatalf("confirm outbox row: %v", err)
	}

	uncertain := enqueueCarryText(t, ctx, old, "uncertain", "old-conversation", carryTestNowMS)
	uncertainLease := leaseCarryItem(t, ctx, old, now)
	markCarryTransportCalled(t, ctx, old, uncertainLease)
	if err := old.OutboxRepository.MarkUncertain(
		ctx,
		uncertain.OutboxID,
		*uncertainLease.LeaseToken,
		"transport",
		"timeout",
		"result unknown",
	); err != nil {
		t.Fatalf("mark uncertain: %v", err)
	}

	dispatching := enqueueCarryText(t, ctx, old, "dispatching", "old-conversation", carryTestNowMS)
	dispatchingLease := leaseCarryItem(t, ctx, old, now)
	if dispatchingLease.OutboxID != dispatching.OutboxID {
		t.Fatalf("dispatching lease ID = %q, want %q", dispatchingLease.OutboxID, dispatching.OutboxID)
	}

	storeFailed := enqueueCarryText(t, ctx, old, "store-failed", "old-conversation", carryTestNowMS)
	storeFailedLease := leaseCarryItem(t, ctx, old, now)
	markCarryTransportCalled(t, ctx, old, storeFailedLease)
	if err := old.OutboxRepository.MarkStoreFailed(
		ctx,
		storeFailed.OutboxID,
		*storeFailedLease.LeaseToken,
		"accepted-remote",
		"projection failed",
	); err != nil {
		t.Fatalf("mark store failed: %v", err)
	}

	rejected := enqueueCarryText(t, ctx, old, "rejected", "old-conversation", carryTestNowMS)
	rejectedLease := leaseCarryItem(t, ctx, old, now)
	if err := old.OutboxRepository.Reject(
		ctx,
		rejected.OutboxID,
		*rejectedLease.LeaseToken,
		"remote",
		"invalid",
		"rejected",
	); err != nil {
		t.Fatalf("reject outbox row: %v", err)
	}

	canceled := enqueueCarryText(t, ctx, old, "canceled", "old-conversation", carryTestNowMS)
	if err := old.OutboxRepository.Cancel(ctx, canceled.OutboxID); err != nil {
		t.Fatalf("cancel outbox row: %v", err)
	}

	report, err := CarryPendingOutbox(ctx, old, fresh)
	if err != nil {
		t.Fatalf("CarryPendingOutbox(): %v", err)
	}
	assertCarryEntryIDs(t, "carried", report.Carried, []string{queued.OutboxID, notDispatched.OutboxID})
	assertCarryEntryStates(t, "reported", report.Reported, []sqlite.OutboxState{
		sqlite.OutboxUncertain,
		sqlite.OutboxDispatching,
		sqlite.OutboxStoreFailed,
	})
	if len(report.Uncarryable) != 0 {
		t.Fatalf("uncarryable = %+v, want none", report.Uncarryable)
	}

	freshRows, err := fresh.OutboxRepository.ListCarryable(ctx)
	if err != nil {
		t.Fatalf("fresh ListCarryable(): %v", err)
	}
	if len(freshRows) != 2 {
		t.Fatalf("fresh carryable rows = %+v, want exactly two", freshRows)
	}
	byID := make(map[string]sqlite.CarryableIntent, len(freshRows))
	for _, row := range freshRows {
		byID[row.OutboxID] = row
		if row.ConversationID != "fresh-conversation" || row.RemoteConversationID != "remote-thread" {
			t.Fatalf("carried conversation mapping = %+v", row)
		}
	}
	if got := byID[queued.OutboxID]; got.IdempotencyKey != queued.IdempotencyKey ||
		got.ScheduledForMS != futureMS || got.Body != "body-queued" ||
		got.ReplyToRemoteID == nil || *got.ReplyToRemoteID != "reply-remote-queued" {
		t.Fatalf("carried queued row = %+v", got)
	}
	if got := byID[notDispatched.OutboxID]; got.IdempotencyKey != notDispatched.IdempotencyKey ||
		got.ScheduledForMS != carryTestNowMS || got.BlobHash != mediaRef.Hash ||
		got.BlobSizeBytes != int64(len(mediaBytes)) || got.MIME != "image/png" ||
		got.Filename != "pending.png" {
		t.Fatalf("carried not-dispatched media row = %+v", got)
	}
	reader, err := fresh.BlobStore.Open(blob.BlobRef{Hash: mediaRef.Hash})
	if err != nil {
		t.Fatalf("open carried media blob: %v", err)
	}
	carriedMedia, readErr := io.ReadAll(reader)
	closeErr := reader.Close()
	if readErr != nil || closeErr != nil {
		t.Fatalf("read carried media blob: read=%v close=%v", readErr, closeErr)
	}
	if !bytes.Equal(carriedMedia, mediaBytes) {
		t.Fatalf("carried media bytes = %q, want %q", carriedMedia, mediaBytes)
	}

	second, err := CarryPendingOutbox(ctx, old, fresh)
	if err != nil {
		t.Fatalf("CarryPendingOutbox(second): %v", err)
	}
	if len(second.Carried) != 0 {
		t.Fatalf("second carried = %+v, want no double-enqueue", second.Carried)
	}
	assertCarryEntryStates(t, "second reported", second.Reported, []sqlite.OutboxState{
		sqlite.OutboxUncertain,
		sqlite.OutboxDispatching,
		sqlite.OutboxStoreFailed,
	})
	secondRows, err := fresh.OutboxRepository.ListCarryable(ctx)
	if err != nil {
		t.Fatalf("fresh ListCarryable(second): %v", err)
	}
	if len(secondRows) != 2 {
		t.Fatalf("fresh rows after second carry = %d, want 2", len(secondRows))
	}
}

func TestCarryPendingOutboxReportsUncarryableRows(t *testing.T) {
	ctx := context.Background()
	now := time.UnixMilli(carryTestNowMS)
	old := openCarryTestEndpoint(t, "old", now)
	fresh := openCarryTestEndpoint(t, "fresh", now)
	seedCarryAccount(t, old.Store, "account-a")
	seedCarryAccount(t, fresh.Store, "account-a")
	seedCarryConversation(t, old.Store, "old-with-fresh-match", "account-a", "remote-with-match")
	seedCarryConversation(t, fresh.Store, "fresh-match", "account-a", "remote-with-match")
	seedCarryConversation(t, old.Store, "old-without-fresh-match", "account-a", "remote-without-match")

	missingRef := blob.BlobRef{
		Hash: "abababababababababababababababababababababababababababababababab",
		Size: 25,
		MIME: "image/png",
	}
	missingBlob := enqueueCarryMedia(
		t,
		ctx,
		old,
		"missing-blob",
		"old-with-fresh-match",
		carryTestNowMS,
		missingRef,
	)
	unresolved := enqueueCarryText(
		t,
		ctx,
		old,
		"unresolved-conversation",
		"old-without-fresh-match",
		carryTestNowMS,
	)

	report, err := CarryPendingOutbox(ctx, old, fresh)
	if err != nil {
		t.Fatalf("CarryPendingOutbox(): %v", err)
	}
	if len(report.Carried) != 0 || len(report.Reported) != 0 || len(report.Uncarryable) != 2 {
		t.Fatalf("report = %+v, want two uncarryable rows only", report)
	}
	reasons := map[string]string{}
	for _, entry := range report.Uncarryable {
		reasons[entry.OutboxID] = entry.Reason
	}
	if !strings.Contains(reasons[missingBlob.OutboxID], "blob") ||
		!strings.Contains(reasons[unresolved.OutboxID], "conversation") {
		t.Fatalf("uncarryable reasons = %+v", reasons)
	}
	rows, err := fresh.OutboxRepository.ListCarryable(ctx)
	if err != nil {
		t.Fatalf("fresh ListCarryable(): %v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("fresh carryable rows = %+v, want none", rows)
	}
}

func openCarryTestEndpoint(t *testing.T, name string, now time.Time) Endpoint {
	t.Helper()
	root := filepath.Join(t.TempDir(), name)
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatalf("create %s store root: %v", name, err)
	}
	store, err := sqlite.Open(filepath.Join(root, "store.sqlite3"))
	if err != nil {
		t.Fatalf("open %s sqlite store: %v", name, err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("close %s sqlite store: %v", name, err)
		}
	})
	blobs, err := blob.New(filepath.Join(root, "blobs"))
	if err != nil {
		t.Fatalf("open %s blob store: %v", name, err)
	}
	endpoint, err := NewEndpoint(store, blobs, func() time.Time { return now })
	if err != nil {
		t.Fatalf("NewEndpoint(%s): %v", name, err)
	}
	return endpoint
}

func seedCarryAccount(t *testing.T, store *sqlite.Store, accountID string) {
	t.Helper()
	if err := store.UpsertAccount(sqlite.Account{
		AccountID:   accountID,
		BridgeKey:   "scripted",
		DisplayName: "Scripted",
		Mode:        sqlite.AccountModeLive,
		Enabled:     true,
		ConfigJSON:  `{}`,
		CreatedAtMS: carryTestNowMS,
		UpdatedAtMS: carryTestNowMS,
	}); err != nil {
		t.Fatalf("seed account %q: %v", accountID, err)
	}
}

func seedCarryConversation(
	t *testing.T,
	store *sqlite.Store,
	conversationID, accountID, remoteConversationID string,
) {
	t.Helper()
	if err := store.UpsertConversation(sqlite.Conversation{
		ConversationID:       conversationID,
		AccountID:            accountID,
		RemoteConversationID: remoteConversationID,
		Kind:                 sqlite.ConversationKindDirect,
		Title:                remoteConversationID,
		NotificationMode:     sqlite.NotificationModeAll,
		MetadataJSON:         `{}`,
		CreatedAtMS:          carryTestNowMS,
		UpdatedAtMS:          carryTestNowMS,
	}); err != nil {
		t.Fatalf("seed conversation %q: %v", conversationID, err)
	}
}

func enqueueCarryText(
	t *testing.T,
	ctx context.Context,
	endpoint Endpoint,
	id, conversationID string,
	scheduledForMS int64,
) sqlite.OutboxItem {
	t.Helper()
	item := carryTestItem(id, conversationID, sqlite.OutboxKindText, scheduledForMS)
	reply := "reply-remote-" + id
	row, disposition, err := endpoint.OutboxRepository.EnqueueOutgoingMessage(ctx, item, sqlite.Message{
		MessageID:       item.LocalMessageID,
		ConversationID:  conversationID,
		AccountID:       item.AccountID,
		RemoteMessageID: item.TransportRequestID,
		Direction:       sqlite.MessageDirectionOutgoing,
		Body:            "body-" + id,
		ReplyToRemoteID: &reply,
		State:           sqlite.MessageStateActive,
		OccurredAtMS:    carryTestNowMS,
	})
	if err != nil {
		t.Fatalf("enqueue text %q: %v", id, err)
	}
	if disposition != sqlite.EnqueueInserted {
		t.Fatalf("enqueue text %q disposition = %q", id, disposition)
	}
	return row
}

func enqueueCarryMedia(
	t *testing.T,
	ctx context.Context,
	endpoint Endpoint,
	id, conversationID string,
	scheduledForMS int64,
	ref blob.BlobRef,
) sqlite.OutboxItem {
	t.Helper()
	item := carryTestItem(id, conversationID, sqlite.OutboxKindMedia, scheduledForMS)
	row, disposition, err := endpoint.OutboxRepository.EnqueueOutgoingMediaMessage(ctx, item, sqlite.Message{
		MessageID:       item.LocalMessageID,
		ConversationID:  conversationID,
		AccountID:       item.AccountID,
		RemoteMessageID: item.TransportRequestID,
		Direction:       sqlite.MessageDirectionOutgoing,
		Body:            "caption-" + id,
		State:           sqlite.MessageStateActive,
		OccurredAtMS:    carryTestNowMS,
	}, sqlite.OutboxAttachment{
		BlobHash:  ref.Hash,
		SizeBytes: ref.Size,
		MIME:      ref.MIME,
		Filename:  "pending.png",
	})
	if err != nil {
		t.Fatalf("enqueue media %q: %v", id, err)
	}
	if disposition != sqlite.EnqueueInserted {
		t.Fatalf("enqueue media %q disposition = %q", id, disposition)
	}
	return row
}

func carryTestItem(
	id, conversationID string,
	kind sqlite.OutboxKind,
	scheduledForMS int64,
) sqlite.NewOutboxItem {
	operation := "send_text"
	if kind == sqlite.OutboxKindMedia {
		operation = "send_media"
	}
	return sqlite.NewOutboxItem{
		OutboxID:           "outbox-" + id,
		AccountID:          "account-a",
		ConversationID:     conversationID,
		Kind:               kind,
		IdempotencyKey:     "idempotency-" + id,
		PayloadHash:        "payload-" + id,
		Operation:          operation,
		LocalMessageID:     "message-" + id,
		TransportRequestID: "request-" + id,
		ScheduledForMS:     scheduledForMS,
	}
}

func leaseCarryItem(
	t *testing.T,
	ctx context.Context,
	endpoint Endpoint,
	now time.Time,
) sqlite.Lease {
	t.Helper()
	leases, err := endpoint.OutboxRepository.LeaseDue(ctx, sqlite.LeaseRequest{
		Owner:    "cutover-test",
		Now:      now,
		Duration: time.Minute,
		Limit:    1,
	})
	if err != nil {
		t.Fatalf("LeaseDue(): %v", err)
	}
	if len(leases) != 1 {
		t.Fatalf("LeaseDue() rows = %+v, want one", leases)
	}
	return leases[0]
}

func markCarryTransportCalled(
	t *testing.T,
	ctx context.Context,
	endpoint Endpoint,
	lease sqlite.Lease,
) {
	t.Helper()
	if err := endpoint.OutboxRepository.MarkTransportCalled(ctx, sqlite.Attempt{
		OutboxID:   lease.OutboxID,
		LeaseToken: *lease.LeaseToken,
	}); err != nil {
		t.Fatalf("MarkTransportCalled(%q): %v", lease.OutboxID, err)
	}
}

func assertCarryEntryIDs(t *testing.T, label string, entries []CarryEntry, want []string) {
	t.Helper()
	got := make([]string, 0, len(entries))
	for _, entry := range entries {
		got = append(got, entry.OutboxID)
	}
	slices.Sort(got)
	want = slices.Clone(want)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("%s IDs = %v, want %v", label, got, want)
	}
}

func assertCarryEntryStates(
	t *testing.T,
	label string,
	entries []CarryEntry,
	want []sqlite.OutboxState,
) {
	t.Helper()
	got := make([]sqlite.OutboxState, 0, len(entries))
	for _, entry := range entries {
		got = append(got, entry.State)
	}
	slices.Sort(got)
	want = slices.Clone(want)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("%s states = %v, want %v", label, got, want)
	}
}

// A foreign idempotency collision (the fresh store already holds a different
// intent under the key) must report that one row un-carryable and keep the
// batch moving, never abort every later row or corrupt the pre-existing row.
func TestCarryPendingOutboxForeignCollisionReportsAndContinues(t *testing.T) {
	ctx := context.Background()
	now := time.UnixMilli(carryTestNowMS)
	old := openCarryTestEndpoint(t, "old", now)
	fresh := openCarryTestEndpoint(t, "fresh", now)
	seedCarryAccount(t, old.Store, "account-a")
	seedCarryConversation(t, old.Store, "conv-a", "account-a", "remote-conv-a")
	seedCarryAccount(t, fresh.Store, "account-a")
	seedCarryConversation(t, fresh.Store, "fresh-conv-a", "account-a", "remote-conv-a")

	// Old store: a colliding row (shares the fresh row's key) and a clean row.
	enqueueCarryText(t, ctx, old, "collides", "conv-a", carryTestNowMS)
	enqueueCarryText(t, ctx, old, "clean", "conv-a", carryTestNowMS)

	// Fresh store: pre-seed a DIFFERENT intent under the colliding row's key.
	foreign := carryTestItem("collides", "fresh-conv-a", sqlite.OutboxKindText, carryTestNowMS)
	foreign.OutboxID = "fresh-foreign"
	foreign.LocalMessageID = "fresh-foreign-msg"
	foreign.TransportRequestID = "fresh-foreign-req"
	foreign.PayloadHash = "different-payload"
	freshReply := "fresh-reply"
	if _, disp, err := fresh.OutboxRepository.EnqueueOutgoingMessage(ctx, foreign, sqlite.Message{
		MessageID:       foreign.LocalMessageID,
		ConversationID:  "fresh-conv-a",
		AccountID:       "account-a",
		RemoteMessageID: foreign.TransportRequestID,
		Direction:       sqlite.MessageDirectionOutgoing,
		Body:            "a different message under the same key",
		ReplyToRemoteID: &freshReply,
		State:           sqlite.MessageStateActive,
		OccurredAtMS:    carryTestNowMS,
	}); err != nil || disp != sqlite.EnqueueInserted {
		t.Fatalf("seed foreign fresh intent: disp=%q err=%v", disp, err)
	}

	report, err := CarryPendingOutbox(ctx, old, fresh)
	if err != nil {
		t.Fatalf("CarryPendingOutbox() aborted the batch on a foreign collision: %v", err)
	}
	// The clean row carried; the colliding row is reported un-carryable.
	if len(report.Carried) != 1 || report.Carried[0].OutboxID != "outbox-clean" {
		t.Fatalf("carried = %+v, want exactly the clean row", report.Carried)
	}
	var collided *CarryEntry
	for i := range report.Uncarryable {
		if report.Uncarryable[i].OutboxID == "outbox-collides" {
			collided = &report.Uncarryable[i]
		}
	}
	if collided == nil {
		t.Fatalf("colliding row not reported un-carryable: %+v", report.Uncarryable)
	}
	if !strings.Contains(collided.Reason, "idempotency") {
		t.Fatalf("un-carryable reason = %q, want it to name the idempotency collision", collided.Reason)
	}
	// The pre-existing foreign fresh row is byte-unchanged.
	got, err := fresh.OutboxRepository.FindByID(ctx, "fresh-foreign")
	if err != nil {
		t.Fatalf("fresh foreign row lookup: %v", err)
	}
	if got.PayloadHash != "different-payload" {
		t.Fatalf("foreign fresh row mutated: payload_hash = %q", got.PayloadHash)
	}
}

func TestCarryPendingOutboxPreservesExpectedTargetAndRejectsReplacementRoster(t *testing.T) {
	ctx := context.Background()
	seedGoogleEndpoint := func(t *testing.T, convID, peerID, peerPhone, peerName string) Endpoint {
		t.Helper()
		ep := openCarryTestEndpoint(t, convID, time.UnixMilli(carryTestNowMS))
		if _, err := ep.Store.EnsureAccount(sqlite.Account{
			AccountID: "google-primary", BridgeKey: "google_messages", DisplayName: "Google Messages",
			Mode: sqlite.AccountModeLive, Enabled: true, ConfigJSON: "{}",
			CreatedAtMS: carryTestNowMS, UpdatedAtMS: carryTestNowMS,
		}); err != nil {
			t.Fatalf("EnsureAccount(): %v", err)
		}
		if err := ep.Store.UpsertConversation(sqlite.Conversation{
			ConversationID: convID, AccountID: "google-primary", RemoteConversationID: "2873",
			Kind: sqlite.ConversationKindDirect, Title: peerName,
			NotificationMode: sqlite.NotificationModeAll, MetadataJSON: "{}",
			CreatedAtMS: carryTestNowMS, UpdatedAtMS: carryTestNowMS,
		}); err != nil {
			t.Fatalf("UpsertConversation(): %v", err)
		}
		if err := ep.Store.UpsertIdentity(sqlite.Identity{
			IdentityID: peerID, AccountID: "google-primary", Kind: sqlite.IdentityKind("e164"),
			CanonicalValue: peerPhone, RawValue: peerPhone, DisplayName: peerName,
			MetadataJSON: "{}", CreatedAtMS: carryTestNowMS, UpdatedAtMS: carryTestNowMS,
		}); err != nil {
			t.Fatalf("UpsertIdentity(%s): %v", peerName, err)
		}
		if err := ep.Store.ReplaceConversationParticipants(convID, []sqlite.ConversationParticipant{{
			AccountID: "google-primary", ConversationID: convID, IdentityID: peerID,
			Role: sqlite.ParticipantRoleMember, DisplayName: peerName, IsActive: true,
		}}); err != nil {
			t.Fatalf("ReplaceConversationParticipants(%s): %v", peerName, err)
		}
		return ep
	}

	enqueueAliceIntent := func(t *testing.T, ep Endpoint, convID, aliceID string) {
		t.Helper()
		item := sqlite.NewOutboxItem{
			OutboxID:           "outbox-alice-carry",
			AccountID:          "google-primary",
			ConversationID:     convID,
			Kind:               sqlite.OutboxKindText,
			IdempotencyKey:     "key-alice-carry",
			PayloadHash:        "hash-alice-carry",
			Operation:          "text.send",
			LocalMessageID:     "msg-alice-carry",
			TransportRequestID: "req-alice-carry",
			ExpectedTarget: &sqlite.ExpectedTarget{
				Kind:                 sqlite.ConversationKindDirect,
				RemoteConversationID: "2873",
				PeerIdentityIDs:      []string{aliceID},
				PeerKeys:             []string{"e164\x1f+15550001111"},
				ExactPeers:           true,
			},
			ScheduledForMS: carryTestNowMS,
		}
		if _, _, err := ep.OutboxRepository.EnqueueOutgoingMessage(ctx, item, sqlite.Message{
			MessageID:       item.LocalMessageID,
			ConversationID:  convID,
			AccountID:       "google-primary",
			RemoteMessageID: item.TransportRequestID,
			Direction:       sqlite.MessageDirectionOutgoing,
			Body:            "private note to Alice",
			State:           sqlite.MessageStateActive,
			OccurredAtMS:    carryTestNowMS,
		}); err != nil {
			t.Fatalf("EnqueueOutgoingMessage(Alice): %v", err)
		}
	}

	t.Run("matching fresh roster carries and preserves expected_target_json", func(t *testing.T) {
		old := seedGoogleEndpoint(t, "old-conv-alice", "old-id-alice", "+15550001111", "Alice")
		enqueueAliceIntent(t, old, "old-conv-alice", "old-id-alice")
		fresh := seedGoogleEndpoint(t, "fresh-conv-alice", "fresh-id-alice", "+15550001111", "Alice")

		report, err := CarryPendingOutbox(ctx, old, fresh)
		if err != nil {
			t.Fatalf("CarryPendingOutbox(matching): %v", err)
		}
		if len(report.Carried) != 1 || len(report.Uncarryable) != 0 {
			t.Fatalf("report = %+v, want 1 carried and 0 uncarryable", report)
		}
		got, err := fresh.OutboxRepository.FindByID(ctx, "outbox-alice-carry")
		if err != nil {
			t.Fatalf("FindByID(carried): %v", err)
		}
		expected, err := got.ExpectedTarget()
		if err != nil || expected == nil || !expected.ExactPeers || len(expected.PeerIdentityIDs) != 1 || expected.PeerIdentityIDs[0] != "fresh-id-alice" ||
			len(expected.PeerKeys) != 1 || expected.PeerKeys[0] != "e164\x1f+15550001111" {
			t.Fatalf("carried ExpectedTarget = (%+v, %v), want ExactPeers=true, fresh-id-alice, and Alice canonical key", expected, err)
		}
	})

	t.Run("replacement fresh roster reports uncarryable and carries nothing", func(t *testing.T) {
		old := seedGoogleEndpoint(t, "old-conv-alice", "old-id-alice", "+15550001111", "Alice")
		enqueueAliceIntent(t, old, "old-conv-alice", "old-id-alice")
		fresh := seedGoogleEndpoint(t, "fresh-conv-bob", "fresh-id-bob", "+15559998888", "Bob")

		report, err := CarryPendingOutbox(ctx, old, fresh)
		if err != nil {
			t.Fatalf("CarryPendingOutbox(replacement): %v", err)
		}
		if len(report.Carried) != 0 || len(report.Uncarryable) != 1 || report.Uncarryable[0].OutboxID != "outbox-alice-carry" {
			t.Fatalf("report = %+v, want 0 carried and 1 uncarryable", report)
		}
		pending, err := fresh.OutboxRepository.ListPending(ctx, sqlite.ListPendingParams{Limit: 10})
		if err != nil || len(pending) != 0 {
			t.Fatalf("fresh pending rows = %+v, %v; want 0", pending, err)
		}
	})

	t.Run("rebound remote conversation ID reports uncarryable even when peers match", func(t *testing.T) {
		old := seedGoogleEndpoint(t, "old-conv-alice", "old-id-alice", "+15550001111", "Alice")
		enqueueAliceIntent(t, old, "old-conv-alice", "old-id-alice")
		// Ingest rebinds old conversation from 2873 -> 3001 while expected_target_json stays pinned to 2873.
		if err := old.Store.ReassignConversationRemoteID("google-primary", "3001", "old-conv-alice", carryTestNowMS+10); err != nil {
			t.Fatalf("ReassignConversationRemoteID(): %v", err)
		}
		fresh := seedGoogleEndpoint(t, "fresh-conv-alice", "fresh-id-alice", "+15550001111", "Alice")
		if err := fresh.Store.ReassignConversationRemoteID("google-primary", "3001", "fresh-conv-alice", carryTestNowMS+10); err != nil {
			t.Fatalf("fresh ReassignConversationRemoteID(): %v", err)
		}

		report, err := CarryPendingOutbox(ctx, old, fresh)
		if err != nil {
			t.Fatalf("CarryPendingOutbox(rebound): %v", err)
		}
		if len(report.Carried) != 0 || len(report.Uncarryable) != 1 || !strings.Contains(report.Uncarryable[0].Reason, "remote conversation ID") {
			t.Fatalf("report = %+v, want 0 carried and 1 uncarryable naming remote conversation ID", report)
		}
	})

	t.Run("existing fresh row with weaker nil expected target reports uncarryable", func(t *testing.T) {
		old := seedGoogleEndpoint(t, "old-conv-alice", "old-id-alice", "+15550001111", "Alice")
		enqueueAliceIntent(t, old, "old-conv-alice", "old-id-alice")
		fresh := seedGoogleEndpoint(t, "fresh-conv-alice", "fresh-id-alice", "+15550001111", "Alice")
		// Pre-seed a fresh row with the same idempotency key and payload but nil ExpectedTarget.
		if _, _, err := fresh.OutboxRepository.EnqueueOutgoingMessage(ctx, sqlite.NewOutboxItem{
			OutboxID:           "fresh-weaker-alice",
			AccountID:          "google-primary",
			ConversationID:     "fresh-conv-alice",
			Kind:               sqlite.OutboxKindText,
			IdempotencyKey:     "key-alice-carry",
			PayloadHash:        "hash-alice-carry",
			Operation:          "text.send",
			LocalMessageID:     "fresh-weaker-msg",
			TransportRequestID: "fresh-weaker-req",
			ScheduledForMS:     carryTestNowMS,
		}, sqlite.Message{
			MessageID:       "fresh-weaker-msg",
			ConversationID:  "fresh-conv-alice",
			AccountID:       "google-primary",
			RemoteMessageID: "fresh-weaker-req",
			Direction:       sqlite.MessageDirectionOutgoing,
			Body:            "private note to Alice",
			State:           sqlite.MessageStateActive,
			OccurredAtMS:    carryTestNowMS,
		}); err != nil {
			t.Fatalf("seed weaker fresh intent: %v", err)
		}

		report, err := CarryPendingOutbox(ctx, old, fresh)
		if err != nil {
			t.Fatalf("CarryPendingOutbox(weaker existing): %v", err)
		}
		if len(report.Carried) != 0 || len(report.Uncarryable) != 1 || !strings.Contains(report.Uncarryable[0].Reason, "recipient snapshot") {
			t.Fatalf("report = %+v, want 0 carried and 1 uncarryable naming recipient snapshot", report)
		}
	})

	t.Run("adopted group preserves ExactPeers and rejects existing fresh row with ExactPeers false", func(t *testing.T) {
		seedGroupEndpoint := func(t *testing.T, convID, aliceID, carolID string) Endpoint {
			t.Helper()
			ep := openCarryTestEndpoint(t, "group-"+convID, time.UnixMilli(carryTestNowMS))
			if err := ep.Store.UpsertAccount(sqlite.Account{
				AccountID: "google-primary", BridgeKey: "google_messages", DisplayName: "Google Messages",
				Mode: sqlite.AccountModeLive, Enabled: true, ConfigJSON: "{}",
				CreatedAtMS: carryTestNowMS, UpdatedAtMS: carryTestNowMS,
			}); err != nil {
				t.Fatalf("UpsertAccount(): %v", err)
			}
			if err := ep.Store.UpsertConversation(sqlite.Conversation{
				ConversationID: convID, AccountID: "google-primary", RemoteConversationID: "2899",
				Kind: sqlite.ConversationKindGroup, Title: "Alice + Carol",
				NotificationMode: sqlite.NotificationModeAll, MetadataJSON: "{}",
				CreatedAtMS: carryTestNowMS, UpdatedAtMS: carryTestNowMS,
			}); err != nil {
				t.Fatalf("UpsertConversation(): %v", err)
			}
			for _, peer := range []struct{ id, num, name string }{
				{aliceID, "+15550001111", "Alice"},
				{carolID, "+15550003333", "Carol"},
			} {
				if err := ep.Store.UpsertIdentity(sqlite.Identity{
					IdentityID: peer.id, AccountID: "google-primary", Kind: sqlite.IdentityKind("e164"),
					CanonicalValue: peer.num, RawValue: peer.num, DisplayName: peer.name,
					MetadataJSON: "{}", CreatedAtMS: carryTestNowMS, UpdatedAtMS: carryTestNowMS,
				}); err != nil {
					t.Fatalf("UpsertIdentity(%s): %v", peer.name, err)
				}
			}
			if err := ep.Store.ReplaceConversationParticipants(convID, []sqlite.ConversationParticipant{
				{AccountID: "google-primary", ConversationID: convID, IdentityID: aliceID, Role: sqlite.ParticipantRoleMember, DisplayName: "Alice", IsActive: true},
				{AccountID: "google-primary", ConversationID: convID, IdentityID: carolID, Role: sqlite.ParticipantRoleMember, DisplayName: "Carol", IsActive: true},
			}); err != nil {
				t.Fatalf("ReplaceConversationParticipants(): %v", err)
			}
			return ep
		}

		old := seedGroupEndpoint(t, "old-grp-conv", "old-grp-alice", "old-grp-carol")
		if _, _, err := old.OutboxRepository.EnqueueOutgoingMessage(ctx, sqlite.NewOutboxItem{
			OutboxID: "outbox-grp-exact", AccountID: "google-primary", ConversationID: "old-grp-conv",
			Kind: sqlite.OutboxKindText, IdempotencyKey: "key-grp-exact", PayloadHash: "hash-grp-exact",
			Operation: "text.send", LocalMessageID: "msg-grp-exact", TransportRequestID: "req-grp-exact",
			ExpectedTarget: &sqlite.ExpectedTarget{
				Kind:                 sqlite.ConversationKindGroup,
				RemoteConversationID: "2899",
				PeerIdentityIDs:      []string{"old-grp-alice", "old-grp-carol"},
				PeerKeys:             []string{"e164\x1f+15550001111", "e164\x1f+15550003333"},
				ExactPeers:           true,
			},
			ScheduledForMS: carryTestNowMS,
		}, sqlite.Message{
			MessageID: "msg-grp-exact", ConversationID: "old-grp-conv", AccountID: "google-primary",
			RemoteMessageID: "req-grp-exact", Direction: sqlite.MessageDirectionOutgoing,
			Body: "adopted group send", State: sqlite.MessageStateActive, OccurredAtMS: carryTestNowMS,
		}); err != nil {
			t.Fatalf("seed old adopted group intent: %v", err)
		}

		// 1. Fresh carry preserves ExactPeers=true.
		freshClean := seedGroupEndpoint(t, "fresh-grp-clean", "fresh-grp-alice", "fresh-grp-carol")
		report, err := CarryPendingOutbox(ctx, old, freshClean)
		if err != nil {
			t.Fatalf("CarryPendingOutbox(group exact): %v", err)
		}
		if len(report.Carried) != 1 || len(report.Uncarryable) != 0 {
			t.Fatalf("report(group exact) = %+v, want 1 carried", report)
		}
		carriedRow, err := freshClean.OutboxRepository.FindByID(ctx, "outbox-grp-exact")
		if err != nil {
			t.Fatalf("FindByID(carried group): %v", err)
		}
		carriedTarget, err := carriedRow.ExpectedTarget()
		if err != nil || carriedTarget == nil || !carriedTarget.ExactPeers || len(carriedTarget.PeerIdentityIDs) != 2 {
			t.Fatalf("carried group ExpectedTarget = (%+v, %v), want ExactPeers=true with 2 peers", carriedTarget, err)
		}

		// 2. Otherwise identical existing fresh row with ExactPeers=false is rejected as uncarryable.
		freshWeaker := seedGroupEndpoint(t, "fresh-grp-weaker", "fresh-w-alice", "fresh-w-carol")
		if _, _, err := freshWeaker.OutboxRepository.EnqueueOutgoingMessage(ctx, sqlite.NewOutboxItem{
			OutboxID: "fresh-grp-weaker-row", AccountID: "google-primary", ConversationID: "fresh-grp-weaker",
			Kind: sqlite.OutboxKindText, IdempotencyKey: "key-grp-exact", PayloadHash: "hash-grp-exact",
			Operation: "text.send", LocalMessageID: "fresh-grp-weaker-msg", TransportRequestID: "fresh-grp-weaker-req",
			ExpectedTarget: &sqlite.ExpectedTarget{
				Kind:                 sqlite.ConversationKindGroup,
				RemoteConversationID: "2899",
				PeerIdentityIDs:      []string{"fresh-w-alice", "fresh-w-carol"},
				PeerKeys:             []string{"e164\x1f+15550001111", "e164\x1f+15550003333"},
				ExactPeers:           false,
			},
			ScheduledForMS: carryTestNowMS,
		}, sqlite.Message{
			MessageID: "fresh-grp-weaker-msg", ConversationID: "fresh-grp-weaker", AccountID: "google-primary",
			RemoteMessageID: "fresh-grp-weaker-req", Direction: sqlite.MessageDirectionOutgoing,
			Body: "adopted group send", State: sqlite.MessageStateActive, OccurredAtMS: carryTestNowMS,
		}); err != nil {
			t.Fatalf("seed fresh weaker group intent: %v", err)
		}
		weakerReport, err := CarryPendingOutbox(ctx, old, freshWeaker)
		if err != nil {
			t.Fatalf("CarryPendingOutbox(weaker ExactPeers=false): %v", err)
		}
		if len(weakerReport.Carried) != 0 || len(weakerReport.Uncarryable) != 1 || !strings.Contains(weakerReport.Uncarryable[0].Reason, "recipient snapshot") {
			t.Fatalf("weakerReport = %+v, want 0 carried and 1 uncarryable naming recipient snapshot", weakerReport)
		}
	})

	t.Run("provisional google reply is uncarryable until parent reconciles", func(t *testing.T) {
		seedSimpleGoogleEndpoint := func(t *testing.T, convID string) Endpoint {
			t.Helper()
			dir := t.TempDir()
			store, err := sqlite.Open(filepath.Join(dir, "v2.sqlite3"))
			if err != nil {
				t.Fatalf("sqlite.Open(): %v", err)
			}
			t.Cleanup(func() { _ = store.Close() })
			blobs, err := blob.New(filepath.Join(dir, "blobs"))
			if err != nil {
				t.Fatalf("blob.New(): %v", err)
			}
			ep, err := NewEndpoint(store, blobs, func() time.Time { return time.UnixMilli(carryTestNowMS) })
			if err != nil {
				t.Fatalf("NewEndpoint(): %v", err)
			}
			if err := ep.Store.UpsertAccount(sqlite.Account{
				AccountID: "google-primary", BridgeKey: "google_messages", DisplayName: "Google",
				Mode: sqlite.AccountModeLive, Enabled: true, ConfigJSON: "{}",
				CreatedAtMS: carryTestNowMS, UpdatedAtMS: carryTestNowMS,
			}); err != nil {
				t.Fatalf("UpsertAccount(): %v", err)
			}
			if err := ep.Store.UpsertConversation(sqlite.Conversation{
				ConversationID: convID, AccountID: "google-primary", RemoteConversationID: "2899",
				Kind: sqlite.ConversationKindDirect, Title: "Alice",
				NotificationMode: sqlite.NotificationModeAll, MetadataJSON: "{}",
				CreatedAtMS: carryTestNowMS, UpdatedAtMS: carryTestNowMS,
			}); err != nil {
				t.Fatalf("UpsertConversation(): %v", err)
			}
			return ep
		}
		old := seedSimpleGoogleEndpoint(t, "old-prov-conv")
		fresh := seedSimpleGoogleEndpoint(t, "fresh-prov-conv")
		const parentReqID = "req-parent-provisional-1"

		// Enqueue and provisionally confirm parent in old store (result_remote_id == transport_request_id).
		if _, _, err := old.OutboxRepository.EnqueueOutgoingMessage(ctx, sqlite.NewOutboxItem{
			OutboxID: "old-parent-row", AccountID: "google-primary", ConversationID: "old-prov-conv",
			Kind: sqlite.OutboxKindText, IdempotencyKey: "key-parent-prov", PayloadHash: "hash-parent-prov",
			Operation: "text.send", LocalMessageID: "old-parent-msg", TransportRequestID: parentReqID,
			ScheduledForMS: carryTestNowMS,
		}, sqlite.Message{
			MessageID: "old-parent-msg", ConversationID: "old-prov-conv", AccountID: "google-primary",
			RemoteMessageID: parentReqID, Direction: sqlite.MessageDirectionOutgoing,
			Body: "parent provisional", State: sqlite.MessageStateActive, OccurredAtMS: carryTestNowMS,
		}); err != nil {
			t.Fatalf("seed parent: %v", err)
		}
		leases, err := old.OutboxRepository.LeaseDue(ctx, sqlite.LeaseRequest{
			Owner: "cutover-test", Limit: 5, Duration: time.Minute, Now: time.UnixMilli(carryTestNowMS),
		})
		if err != nil || len(leases) != 1 {
			t.Fatalf("LeaseDue(parent) = (%+v, %v), want 1", leases, err)
		}
		if err := old.OutboxRepository.MarkTransportCalled(ctx, sqlite.Attempt{
			OutboxID: leases[0].OutboxID, LeaseToken: *leases[0].LeaseToken,
			AttemptToken: "att-p1", StartedAt: time.UnixMilli(carryTestNowMS),
		}); err != nil {
			t.Fatalf("MarkTransportCalled(parent): %v", err)
		}
		if err := old.OutboxRepository.Confirm(ctx, sqlite.Confirmation{
			OutboxID: leases[0].OutboxID, LeaseToken: *leases[0].LeaseToken,
			ResultRemoteID: parentReqID,
		}); err != nil {
			t.Fatalf("Confirm(parent): %v", err)
		}

		// Queue a reply referencing parentReqID.
		replyTarget := parentReqID
		if _, _, err := old.OutboxRepository.EnqueueOutgoingMessage(ctx, sqlite.NewOutboxItem{
			OutboxID: "old-reply-row", AccountID: "google-primary", ConversationID: "old-prov-conv",
			Kind: sqlite.OutboxKindText, IdempotencyKey: "key-reply-prov", PayloadHash: "hash-reply-prov",
			Operation: "text.send", LocalMessageID: "old-reply-msg", TransportRequestID: "req-reply-1",
			ScheduledForMS: carryTestNowMS + 1000,
		}, sqlite.Message{
			MessageID: "old-reply-msg", ConversationID: "old-prov-conv", AccountID: "google-primary",
			RemoteMessageID: "req-reply-1", Direction: sqlite.MessageDirectionOutgoing,
			Body: "reply to provisional parent", ReplyToRemoteID: &replyTarget,
			State: sqlite.MessageStateActive, OccurredAtMS: carryTestNowMS + 1000,
		}); err != nil {
			t.Fatalf("seed reply: %v", err)
		}

		// While parent is still provisional, cutover must report the reply as uncarryable.
		rep1, err := CarryPendingOutbox(ctx, old, fresh)
		if err != nil {
			t.Fatalf("CarryPendingOutbox(provisional): %v", err)
		}
		if len(rep1.Carried) != 0 || len(rep1.Uncarryable) != 1 || !strings.Contains(rep1.Uncarryable[0].Reason, "permanent Google message id") {
			t.Fatalf("rep1 = %+v, want 0 carried and 1 uncarryable naming permanent Google message id", rep1)
		}

		// Once parent reconciles to a permanent ID, cutover carries the reply with the permanent quote ID.
		const permID = "gm-parent-perm-999"
		if _, err := old.OutboxRepository.ReconcileConfirm(ctx, sqlite.ReconcileRequest{
			AccountID: "google-primary", TransportRequestID: parentReqID, ResultRemoteID: permID,
		}); err != nil {
			t.Fatalf("ReconcileConfirm(parent): %v", err)
		}
		rep2, err := CarryPendingOutbox(ctx, old, fresh)
		if err != nil {
			t.Fatalf("CarryPendingOutbox(reconciled): %v", err)
		}
		if len(rep2.Carried) != 1 || len(rep2.Uncarryable) != 0 {
			t.Fatalf("rep2 = %+v, want 1 carried and 0 uncarryable", rep2)
		}
		freshMsgs, err := sqlite.NewMessageRepository(fresh.Store, func() time.Time { return time.UnixMilli(carryTestNowMS) })
		if err != nil {
			t.Fatalf("NewMessageRepository(fresh): %v", err)
		}
		carriedMsg, err := freshMsgs.GetMessage(ctx, "old-reply-msg")
		if err != nil || carriedMsg.ReplyToRemoteID == nil || *carriedMsg.ReplyToRemoteID != permID {
			t.Fatalf("carried reply message = (%+v, %v), want ReplyToRemoteID=%q", carriedMsg, err, permID)
		}
	})

	t.Run("carries adopted google send when fresh migration recognizes legacy-only self identity", func(t *testing.T) {
		ctx := context.Background()
		now := time.UnixMilli(carryTestNowMS)
		old := openCarryTestEndpoint(t, "old-self-carry", now)
		fresh := openCarryTestEndpoint(t, "fresh-self-carry", now.Add(time.Second))
		const remoteConv = "google-thread-self-carry"
		oldConvID := v2keys.DeriveID("conversation", "google-primary", remoteConv)
		freshConvID := v2keys.DeriveID("conversation", "google-primary", remoteConv)

		seedEndpoint := func(ep Endpoint, convID string, ownerIsSelf bool) (aliceID, ownerID string) {
			if err := ep.Store.UpsertAccount(sqlite.Account{
				AccountID: "google-primary", BridgeKey: "google_messages", DisplayName: "Google",
				Mode: sqlite.AccountModeLive, Enabled: true, ConfigJSON: "{}",
				CreatedAtMS: carryTestNowMS, UpdatedAtMS: carryTestNowMS,
			}); err != nil {
				t.Fatal(err)
			}
			if err := ep.Store.UpsertConversation(sqlite.Conversation{
				ConversationID: convID, AccountID: "google-primary", RemoteConversationID: remoteConv,
				Kind: sqlite.ConversationKindDirect, Title: "Alice",
				NotificationMode: sqlite.NotificationModeAll, MetadataJSON: "{}",
				CreatedAtMS: carryTestNowMS, UpdatedAtMS: carryTestNowMS,
			}); err != nil {
				t.Fatal(err)
			}
			aliceID = v2keys.DeriveID("identity", "google-primary", "e164\x1f+15550001111")
			ownerID = v2keys.DeriveID("identity", "google-primary", "e164\x1f+15550009090")
			for _, id := range []sqlite.Identity{
				{IdentityID: aliceID, AccountID: "google-primary", Kind: sqlite.IdentityKind("e164"), CanonicalValue: "+15550001111", RawValue: "+15550001111", DisplayName: "Alice", IsSelf: false, MetadataJSON: "{}", CreatedAtMS: carryTestNowMS, UpdatedAtMS: carryTestNowMS},
				{IdentityID: ownerID, AccountID: "google-primary", Kind: sqlite.IdentityKind("e164"), CanonicalValue: "+15550009090", RawValue: "+15550009090", DisplayName: "Me", IsSelf: ownerIsSelf, MetadataJSON: "{}", CreatedAtMS: carryTestNowMS, UpdatedAtMS: carryTestNowMS},
			} {
				if err := ep.Store.UpsertIdentity(id); err != nil {
					t.Fatal(err)
				}
			}
			if err := ep.Store.ReplaceConversationParticipants(convID, []sqlite.ConversationParticipant{
				{AccountID: "google-primary", ConversationID: convID, IdentityID: aliceID, Role: sqlite.ParticipantRoleMember, DisplayName: "Alice", IsActive: true},
				{AccountID: "google-primary", ConversationID: convID, IdentityID: ownerID, Role: sqlite.ParticipantRoleMember, DisplayName: "Me", IsActive: true},
			}); err != nil {
				t.Fatal(err)
			}
			return aliceID, ownerID
		}

		oldAliceID, oldOwnerID := seedEndpoint(old, oldConvID, false)
		seedEndpoint(fresh, freshConvID, true)

		item := sqlite.NewOutboxItem{
			OutboxID:           "old-outbox-self-carry",
			AccountID:          "google-primary",
			ConversationID:     oldConvID,
			Kind:               sqlite.OutboxKindText,
			IdempotencyKey:     "key-self-carry",
			PayloadHash:        "hash-self-carry",
			Operation:          "text.send",
			LocalMessageID:     "old-msg-self-carry",
			TransportRequestID: "old-req-self-carry",
			ExpectedTarget: &sqlite.ExpectedTarget{
				Kind:                 sqlite.ConversationKindDirect,
				RemoteConversationID: remoteConv,
				PeerIdentityIDs:      []string{oldAliceID, oldOwnerID},
				PeerKeys:             []string{"e164\x1f+15550001111", "e164\x1f+15550009090"},
				ExactPeers:           true,
			},
			ScheduledForMS: carryTestNowMS,
		}
		if _, _, err := old.OutboxRepository.EnqueueOutgoingMessage(ctx, item, sqlite.Message{
			MessageID:       item.LocalMessageID,
			ConversationID:  oldConvID,
			AccountID:       "google-primary",
			RemoteMessageID: item.TransportRequestID,
			Direction:       sqlite.MessageDirectionOutgoing,
			Body:            "hello alice",
			State:           sqlite.MessageStateActive,
			OccurredAtMS:    carryTestNowMS,
		}); err != nil {
			t.Fatalf("EnqueueOutgoingMessage(old): %v", err)
		}

		rep, err := CarryPendingOutbox(ctx, old, fresh)
		if err != nil {
			t.Fatalf("CarryPendingOutbox(): %v", err)
		}
		if len(rep.Carried) != 1 || len(rep.Uncarryable) != 0 {
			t.Fatalf("rep = %+v, want 1 carried and 0 uncarryable", rep)
		}
		carriedRow, err := fresh.OutboxRepository.FindByIdempotencyKey(ctx, "google-primary", "key-self-carry")
		if err != nil {
			t.Fatalf("FindByIdempotencyKey(fresh): %v", err)
		}
		carriedTarget, err := carriedRow.ExpectedTarget()
		if err != nil || carriedTarget == nil || len(carriedTarget.PeerKeys) != 1 || carriedTarget.PeerKeys[0] != "e164\x1f+15550001111" {
			t.Fatalf("carried ExpectedTarget = (%+v, %v), want sole non-self PeerKey e164\\x1f+15550001111", carriedTarget, err)
		}
	})

	t.Run("rejects existing fresh intent missing self exclusions from recipient snapshot", func(t *testing.T) {
		ctx := context.Background()
		now := time.UnixMilli(carryTestNowMS)
		old := openCarryTestEndpoint(t, "old-self-mismatch", now)
		fresh := openCarryTestEndpoint(t, "fresh-self-mismatch", now.Add(time.Second))
		const remoteConv = "google-thread-self-mismatch"
		convID := v2keys.DeriveID("conversation", "google-primary", remoteConv)
		aliceID := v2keys.DeriveID("identity", "google-primary", "e164\x1f+15550001111")
		ownerID := v2keys.DeriveID("identity", "google-primary", "e164\x1f+15550009090")

		for _, ep := range []Endpoint{old, fresh} {
			if err := ep.Store.UpsertAccount(sqlite.Account{
				AccountID: "google-primary", BridgeKey: "google_messages", DisplayName: "Google",
				Mode: sqlite.AccountModeLive, Enabled: true, ConfigJSON: "{}",
				CreatedAtMS: carryTestNowMS, UpdatedAtMS: carryTestNowMS,
			}); err != nil {
				t.Fatal(err)
			}
			if err := ep.Store.UpsertConversation(sqlite.Conversation{
				ConversationID: convID, AccountID: "google-primary", RemoteConversationID: remoteConv,
				Kind: sqlite.ConversationKindDirect, Title: "Alice",
				NotificationMode: sqlite.NotificationModeAll, MetadataJSON: "{}",
				CreatedAtMS: carryTestNowMS, UpdatedAtMS: carryTestNowMS,
			}); err != nil {
				t.Fatal(err)
			}
			for _, id := range []sqlite.Identity{
				{IdentityID: aliceID, AccountID: "google-primary", Kind: sqlite.IdentityKind("e164"), CanonicalValue: "+15550001111", RawValue: "+15550001111", DisplayName: "Alice", IsSelf: false, MetadataJSON: "{}", CreatedAtMS: carryTestNowMS, UpdatedAtMS: carryTestNowMS},
				{IdentityID: ownerID, AccountID: "google-primary", Kind: sqlite.IdentityKind("e164"), CanonicalValue: "+15550009090", RawValue: "+15550009090", DisplayName: "Me", IsSelf: false, MetadataJSON: "{}", CreatedAtMS: carryTestNowMS, UpdatedAtMS: carryTestNowMS},
			} {
				if err := ep.Store.UpsertIdentity(id); err != nil {
					t.Fatal(err)
				}
			}
		}
		if err := old.Store.ReplaceConversationParticipants(convID, []sqlite.ConversationParticipant{
			{AccountID: "google-primary", ConversationID: convID, IdentityID: aliceID, Role: sqlite.ParticipantRoleMember, DisplayName: "Alice", IsActive: true},
			{AccountID: "google-primary", ConversationID: convID, IdentityID: ownerID, Role: sqlite.ParticipantRoleMember, DisplayName: "Me", IsActive: true},
		}); err != nil {
			t.Fatal(err)
		}
		// Seed fresh with Alice alone first so freshWeaker (missing self exclusions)
		// enqueues cleanly, then activate the unflagged owner before CarryPendingOutbox.
		if err := fresh.Store.ReplaceConversationParticipants(convID, []sqlite.ConversationParticipant{
			{AccountID: "google-primary", ConversationID: convID, IdentityID: aliceID, Role: sqlite.ParticipantRoleMember, DisplayName: "Alice", IsActive: true},
		}); err != nil {
			t.Fatal(err)
		}

		// Old intent carries verified SelfKeys + SelfIdentityIDs for owner; fresh
		// already has a colliding row under the same idempotency key WITHOUT self exclusions.
		oldItem := sqlite.NewOutboxItem{
			OutboxID: "outbox-self-mismatch", AccountID: "google-primary", ConversationID: convID,
			Kind: sqlite.OutboxKindText, IdempotencyKey: "key-self-mismatch", PayloadHash: "hash-self-mismatch",
			Operation: "text.send", LocalMessageID: "msg-self-mismatch", TransportRequestID: "req-self-mismatch",
			ExpectedTarget: &sqlite.ExpectedTarget{
				Kind: sqlite.ConversationKindDirect, RemoteConversationID: remoteConv,
				PeerIdentityIDs: []string{aliceID}, PeerKeys: []string{"e164\x1f+15550001111"},
				SelfKeys: []string{"e164\x1f+15550009090"}, SelfIdentityIDs: []string{ownerID},
				ExactPeers: true,
			},
			ScheduledForMS: carryTestNowMS,
		}
		if _, _, err := old.OutboxRepository.EnqueueOutgoingMessage(ctx, oldItem, sqlite.Message{
			MessageID: oldItem.LocalMessageID, ConversationID: convID, AccountID: "google-primary",
			RemoteMessageID: oldItem.TransportRequestID, Direction: sqlite.MessageDirectionOutgoing,
			Body: "hello alice", State: sqlite.MessageStateActive, OccurredAtMS: carryTestNowMS,
		}); err != nil {
			t.Fatalf("EnqueueOutgoingMessage(old): %v", err)
		}
		freshWeaker := oldItem
		freshWeaker.ExpectedTarget = &sqlite.ExpectedTarget{
			Kind: sqlite.ConversationKindDirect, RemoteConversationID: remoteConv,
			PeerIdentityIDs: []string{aliceID}, PeerKeys: []string{"e164\x1f+15550001111"},
			ExactPeers: true,
		}
		if _, _, err := fresh.OutboxRepository.EnqueueOutgoingMessage(ctx, freshWeaker, sqlite.Message{
			MessageID: freshWeaker.LocalMessageID, ConversationID: convID, AccountID: "google-primary",
			RemoteMessageID: freshWeaker.TransportRequestID, Direction: sqlite.MessageDirectionOutgoing,
			Body: "hello alice", State: sqlite.MessageStateActive, OccurredAtMS: carryTestNowMS,
		}); err != nil {
			t.Fatalf("EnqueueOutgoingMessage(fresh weaker): %v", err)
		}
		if err := fresh.Store.ReplaceConversationParticipants(convID, []sqlite.ConversationParticipant{
			{AccountID: "google-primary", ConversationID: convID, IdentityID: aliceID, Role: sqlite.ParticipantRoleMember, DisplayName: "Alice", IsActive: true},
			{AccountID: "google-primary", ConversationID: convID, IdentityID: ownerID, Role: sqlite.ParticipantRoleMember, DisplayName: "Me", IsActive: true},
		}); err != nil {
			t.Fatal(err)
		}

		report, err := CarryPendingOutbox(ctx, old, fresh)
		if err != nil {
			t.Fatalf("CarryPendingOutbox(missing self exclusions): %v", err)
		}
		if len(report.Carried) != 0 || len(report.Uncarryable) != 1 || !strings.Contains(report.Uncarryable[0].Reason, "incompatible recipient snapshot") {
			t.Fatalf("report = %+v, want 0 carried and 1 uncarryable naming incompatible recipient snapshot", report)
		}
	})
}
