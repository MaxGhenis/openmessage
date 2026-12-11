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
	if got := statusFor(t, "queued-msg").Status; got != db.OutgoingSendStatusSending {
		t.Fatalf("queued status = %q, want sending", got)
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
	if got := statusFor(t, "confirmed-msg").Status; got != db.OutgoingSendStatusSent {
		t.Fatalf("confirmed status = %q, want sent", got)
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
	if sfMsg.Status != db.OutgoingSendStatusSent || sfMsg.SourceID != "permanent-storefailed" || sfMsg.SentAtMS != sfUpdatedMS {
		t.Fatalf("store_failed DTO = %+v, want Status=%q SourceID=%q SentAtMS=%d", sfMsg, db.OutgoingSendStatusSent, "permanent-storefailed", sfUpdatedMS)
	}

	// rejected → failed
	enqueue(t, "rejected-msg")
	rl := lease(t, "rejected-msg")
	if err := outbox.Reject(ctx, "outbox-rejected-msg", *rl.LeaseToken, "unsupported", "no_route", "nope"); err != nil {
		t.Fatalf("Reject(): %v", err)
	}
	if got := statusFor(t, "rejected-msg").Status; got != db.OutgoingSendStatusFailed {
		t.Fatalf("rejected status = %q, want failed", got)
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
	if got := statusFor(t, "uncertain-msg").Status; got != db.OutgoingSendStatusSending {
		t.Fatalf("uncertain status = %q, want sending (never failed)", got)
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

	// Delivery and read receipts advance confirmed sends and historical outgoing
	// rows monotonically without overriding queued or rejected outbox states.
	if changed, err := messages.UpgradeOutgoingReceiptStatusByMessageID(ctx, "confirmed-msg", "delivered"); err != nil || !changed {
		t.Fatalf("upgrade confirmed-msg delivered = (%v, %v), want (true, nil)", changed, err)
	}
	if got := statusFor(t, "confirmed-msg").Status; got != "delivered" {
		t.Fatalf("confirmed delivered status = %q, want delivered", got)
	}
	if changed, err := messages.UpgradeOutgoingReceiptStatusByMessageID(ctx, "confirmed-msg", "read"); err != nil || !changed {
		t.Fatalf("upgrade confirmed-msg read = (%v, %v), want (true, nil)", changed, err)
	}
	if got := statusFor(t, "confirmed-msg").Status; got != "read" {
		t.Fatalf("confirmed read status = %q, want read", got)
	}

	importSourceMessage(t, messages, sqlite.Message{
		MessageID: "hist-read-msg", ConversationID: "conv", AccountID: "acct",
		RemoteMessageID: "1700000001111", Direction: sqlite.MessageDirectionOutgoing,
		Body: "hist", State: sqlite.MessageStateActive, ReceiptStatus: "delivered",
		OccurredAtMS: sourceTestTimeMS,
	})
	if got := statusFor(t, "hist-read-msg").Status; got != "delivered" {
		t.Fatalf("historical outgoing status = %q, want delivered", got)
	}
	// Attempting receipt upgrade on queued/rejected messages refuses without overriding live state.
	for _, id := range []string{"queued-msg", "rejected-msg"} {
		if changed, err := messages.UpgradeOutgoingReceiptStatusByMessageID(ctx, id, "read"); err != nil || changed {
			t.Fatalf("UpgradeOutgoingReceiptStatusByMessageID(%s) = (%v, %v), want (false, nil)", id, changed, err)
		}
	}
	if got := statusFor(t, "queued-msg").Status; got != db.OutgoingSendStatusSending {
		t.Fatalf("queued status after receipt attempt = %q, want sending", got)
	}
	if got := statusFor(t, "rejected-msg").Status; got != db.OutgoingSendStatusFailed {
		t.Fatalf("rejected status after receipt attempt = %q, want failed", got)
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
