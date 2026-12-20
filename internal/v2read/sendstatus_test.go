package v2read

import (
	"context"
	"testing"
	"time"

	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
)

// An outgoing v2 message must carry its durable send state on the read DTO, so
// the composer can render it honestly after a refetch. queued/uncertain read as
// "sending" (never "failed"), confirmed as "sent", rejected as "failed", and a
// message with no outbox row carries no status.
func TestV2ReadOutgoingMessageStatusReflectsOutbox(t *testing.T) {
	store, messages, source := openSourceTestStore(t)
	seedSourceAccount(t, store, "acct", "google_messages")
	seedSourceConversation(t, store, sqlite.Conversation{
		ConversationID:       "conv",
		AccountID:            "acct",
		RemoteConversationID: "remote-conv",
		Kind:                 sqlite.ConversationKindDirect,
		Title:                "Thread",
		NotificationMode:     sqlite.NotificationModeAll,
	})
	outbox, err := sqlite.NewOutboxRepository(store, func() time.Time { return time.UnixMilli(sourceTestTimeMS) })
	if err != nil {
		t.Fatalf("NewOutboxRepository(): %v", err)
	}
	ctx := context.Background()

	// enqueue creates the optimistic outgoing message + a queued outbox row.
	enqueue := func(t *testing.T, id string) sqlite.OutboxItem {
		t.Helper()
		item, disp, err := outbox.EnqueueOutgoingMessage(ctx, sqlite.NewOutboxItem{
			OutboxID:           "outbox-" + id,
			AccountID:          "acct",
			ConversationID:     "conv",
			Kind:               sqlite.OutboxKindText,
			IdempotencyKey:     "key-" + id,
			PayloadHash:        "hash-" + id,
			Operation:          "send_text",
			LocalMessageID:     id,
			TransportRequestID: "req-" + id,
		}, sqlite.Message{
			MessageID:       id,
			ConversationID:  "conv",
			AccountID:       "acct",
			RemoteMessageID: "req-" + id,
			Direction:       sqlite.MessageDirectionOutgoing,
			Body:            "body-" + id,
			State:           sqlite.MessageStateActive,
			OccurredAtMS:    sourceTestTimeMS,
		})
		if err != nil || disp != sqlite.EnqueueInserted {
			t.Fatalf("enqueue %q: disp=%q err=%v", id, disp, err)
		}
		return item
	}
	lease := func(t *testing.T, id string) sqlite.Lease {
		t.Helper()
		leases, err := outbox.LeaseDue(ctx, sqlite.LeaseRequest{
			Owner:    "test",
			Now:      time.UnixMilli(sourceTestTimeMS),
			Duration: time.Minute,
			Limit:    10,
		})
		if err != nil {
			t.Fatalf("LeaseDue(): %v", err)
		}
		for _, l := range leases {
			if l.OutboxID == "outbox-"+id {
				return l
			}
		}
		t.Fatalf("no lease for %q", id)
		return sqlite.Lease{}
	}
	statusFor := func(t *testing.T, id string) *db.Message {
		t.Helper()
		msgs, err := source.GetMessagesByConversation("conv", 100)
		if err != nil {
			t.Fatalf("GetMessagesByConversation(): %v", err)
		}
		for _, m := range msgs {
			if m.MessageID == id {
				return m
			}
		}
		t.Fatalf("message %q not found", id)
		return nil
	}

	// queued → sending
	enqueue(t, "queued-msg")
	if got := statusFor(t, "queued-msg"); got.Status != db.OutgoingSendStatusSending || got.IdempotencyKey != "key-queued-msg" {
		t.Fatalf("queued DTO = %+v, want Status=sending IdempotencyKey=key-queued-msg", got)
	}

	// confirmed → sent
	enqueue(t, "confirmed-msg")
	cl := lease(t, "confirmed-msg")
	if cl.LeaseToken == nil {
		t.Fatal("confirmed lease has no token")
	}
	if err := outbox.MarkTransportCalled(ctx, sqlite.Attempt{
		OutboxID:   "outbox-confirmed-msg",
		LeaseToken: *cl.LeaseToken,
	}); err != nil {
		t.Fatalf("MarkTransportCalled(): %v", err)
	}
	if err := outbox.Confirm(ctx, sqlite.Confirmation{
		OutboxID:       "outbox-confirmed-msg",
		LeaseToken:     *cl.LeaseToken,
		ResultRemoteID: "permanent-confirmed",
	}); err != nil {
		t.Fatalf("Confirm(): %v", err)
	}
	if got := statusFor(t, "confirmed-msg"); got.Status != db.OutgoingSendStatusSent || got.IdempotencyKey != "key-confirmed-msg" {
		t.Fatalf("confirmed DTO = %+v, want Status=sent IdempotencyKey=key-confirmed-msg", got)
	}

	// confirmed outbox + OUTGOING_FAILED* legacy_send_status → failed with suppressed IdempotencyKey
	enqueue(t, "confirmed-then-failed-msg")
	cfl := lease(t, "confirmed-then-failed-msg")
	if err := outbox.MarkTransportCalled(ctx, sqlite.Attempt{
		OutboxID:   "outbox-confirmed-then-failed-msg",
		LeaseToken: *cfl.LeaseToken,
	}); err != nil {
		t.Fatalf("MarkTransportCalled(confirmed-then-failed): %v", err)
	}
	if err := outbox.Confirm(ctx, sqlite.Confirmation{
		OutboxID:       "outbox-confirmed-then-failed-msg",
		LeaseToken:     *cfl.LeaseToken,
		ResultRemoteID: "permanent-confirmed-then-failed",
	}); err != nil {
		t.Fatalf("Confirm(confirmed-then-failed): %v", err)
	}
	failedStatus := "OUTGOING_FAILED_GENERIC"
	importSourceMessage(t, messages, sqlite.Message{
		MessageID:        "confirmed-then-failed-msg",
		ConversationID:   "conv",
		AccountID:        "acct",
		RemoteMessageID:  "permanent-confirmed-then-failed",
		Direction:        sqlite.MessageDirectionOutgoing,
		Body:             "body-confirmed-then-failed-msg",
		LegacySendStatus: &failedStatus,
		State:            sqlite.MessageStateActive,
		OccurredAtMS:     sourceTestTimeMS,
	})
	if got := statusFor(t, "confirmed-then-failed-msg"); got.Status != db.OutgoingSendStatusFailed || got.IdempotencyKey != "" {
		t.Fatalf("confirmed+failed DTO = %+v, want Status=failed IdempotencyKey=\"\"", got)
	}

	// store_failed → sent, repaired SourceID from result_remote_id, and later SentAtMS
	enqueue(t, "storefailed-msg")
	sfLease := lease(t, "storefailed-msg")
	if sfLease.LeaseToken == nil {
		t.Fatal("store_failed lease has no token")
	}
	sfUpdatedMS := sourceTestTimeMS + 5000
	sfOutbox, err := sqlite.NewOutboxRepository(store, func() time.Time { return time.UnixMilli(sfUpdatedMS) })
	if err != nil {
		t.Fatalf("NewOutboxRepository(sf): %v", err)
	}
	if err := sfOutbox.MarkTransportCalled(ctx, sqlite.Attempt{
		OutboxID:   "outbox-storefailed-msg",
		LeaseToken: *sfLease.LeaseToken,
	}); err != nil {
		t.Fatalf("MarkTransportCalled(storefailed): %v", err)
	}
	if err := sfOutbox.MarkStoreFailed(ctx, "outbox-storefailed-msg", *sfLease.LeaseToken, "permanent-storefailed", "projection failed"); err != nil {
		t.Fatalf("MarkStoreFailed(): %v", err)
	}
	sfMsg := statusFor(t, "storefailed-msg")
	if sfMsg.Status != db.OutgoingSendStatusSent || sfMsg.SourceID != "permanent-storefailed" || sfMsg.SentAtMS != sfUpdatedMS || sfMsg.IdempotencyKey != "key-storefailed-msg" {
		t.Fatalf("store_failed DTO = %+v, want Status=%q SourceID=%q SentAtMS=%d IdempotencyKey=key-storefailed-msg", sfMsg, db.OutgoingSendStatusSent, "permanent-storefailed", sfUpdatedMS)
	}

	// rejected → failed
	enqueue(t, "rejected-msg")
	rl := lease(t, "rejected-msg")
	if err := outbox.Reject(ctx, "outbox-rejected-msg", *rl.LeaseToken, "unsupported", "no_route", "nope"); err != nil {
		t.Fatalf("Reject(): %v", err)
	}
	if got := statusFor(t, "rejected-msg"); got.Status != db.OutgoingSendStatusFailed || got.IdempotencyKey != "" {
		t.Fatalf("rejected DTO = %+v, want Status=failed IdempotencyKey=\"\"", got)
	}

	// canceled → failed
	enqueue(t, "canceled-msg")
	if err := outbox.Cancel(ctx, "outbox-canceled-msg"); err != nil {
		t.Fatalf("Cancel(): %v", err)
	}
	if got := statusFor(t, "canceled-msg"); got.Status != db.OutgoingSendStatusFailed || got.IdempotencyKey != "" {
		t.Fatalf("canceled DTO = %+v, want Status=failed IdempotencyKey=\"\"", got)
	}

	// uncertain → sending (never failed: an ambiguous send is not a failure)
	enqueue(t, "uncertain-msg")
	ul := lease(t, "uncertain-msg")
	if err := outbox.MarkTransportCalled(ctx, sqlite.Attempt{
		OutboxID:   "outbox-uncertain-msg",
		LeaseToken: *ul.LeaseToken,
	}); err != nil {
		t.Fatalf("MarkTransportCalled(uncertain): %v", err)
	}
	if err := outbox.MarkUncertain(ctx, "outbox-uncertain-msg", *ul.LeaseToken, "transient", "timeout", "unknown"); err != nil {
		t.Fatalf("MarkUncertain(): %v", err)
	}
	if got := statusFor(t, "uncertain-msg"); got.Status != db.OutgoingSendStatusSending || got.IdempotencyKey != "key-uncertain-msg" {
		t.Fatalf("uncertain DTO = %+v, want Status=sending IdempotencyKey=key-uncertain-msg", got)
	}

	// A received message (no outbox row) carries no status.
	importSourceMessage(t, messages, sqlite.Message{
		MessageID:       "incoming-msg",
		ConversationID:  "conv",
		AccountID:       "acct",
		RemoteMessageID: "remote-incoming",
		Direction:       sqlite.MessageDirectionIncoming,
		Body:            "hi",
		State:           sqlite.MessageStateActive,
		OccurredAtMS:    sourceTestTimeMS,
	})
	if got := statusFor(t, "incoming-msg").Status; got != "" {
		t.Fatalf("incoming status = %q, want empty", got)
	}

	// Late ReconcileConfirm on store_failed must keep SentAtMS at the first
	// confirmation time rather than advancing to the repair timestamp.
	repairMS := sfUpdatedMS + 20*60*1000
	repairOutbox, err := sqlite.NewOutboxRepository(store, func() time.Time { return time.UnixMilli(repairMS) })
	if err != nil {
		t.Fatalf("NewOutboxRepository(repair): %v", err)
	}
	if _, err := repairOutbox.ReconcileConfirm(ctx, sqlite.ReconcileRequest{
		AccountID:          "acct",
		TransportRequestID: "req-storefailed-msg",
		ResultRemoteID:     "permanent-storefailed",
	}); err != nil {
		t.Fatalf("ReconcileConfirm(store_failed): %v", err)
	}
	if got := statusFor(t, "storefailed-msg"); got.SentAtMS != sfUpdatedMS {
		t.Fatalf("storefailed-msg SentAtMS after late repair = %d, want first confirmation %d (not %d)", got.SentAtMS, sfUpdatedMS, repairMS)
	}

	// Migrated outgoing rows without outbox rows surface their carried legacy status.
	for _, tc := range []struct {
		id     string
		legacy string
		want   string
	}{
		{id: "migrated-failed", legacy: "OUTGOING_FAILED", want: db.OutgoingSendStatusFailed},
		{id: "migrated-sending", legacy: "OUTGOING_SENDING", want: db.OutgoingSendStatusSending},
		{id: "migrated-sent", legacy: "sent", want: "sent"},
	} {
		legacyStatus := tc.legacy
		importSourceMessage(t, messages, sqlite.Message{
			MessageID:        tc.id,
			ConversationID:   "conv",
			AccountID:        "acct",
			RemoteMessageID:  "remote-" + tc.id,
			Direction:        sqlite.MessageDirectionOutgoing,
			Body:             tc.id,
			LegacySendStatus: &legacyStatus,
			State:            sqlite.MessageStateActive,
			OccurredAtMS:     sourceTestTimeMS,
		})
		if got := statusFor(t, tc.id).Status; got != tc.want {
			t.Fatalf("%s status = %q, want %q", tc.id, got, tc.want)
		}
	}
}
