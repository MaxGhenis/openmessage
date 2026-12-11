package messaging

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
)

func TestQueuedReadSurvivesRestartAndMapsRequest(t *testing.T) {
	clock := newManualClock(messagingTestTime)
	store := openMessagingTestStore(t, clock.Now())
	seedDispatchDevice(t, store, "device-read-restart", clock.Now())
	identityID := "identity-read-author"
	seedDispatchIdentity(t, store, identityID, "reader-target-author@example.test", clock.Now())
	target := mustProjectDispatchMessage(t, store, clock, sqlite.Message{
		MessageID:        "message-read-target",
		ConversationID:   "conversation-1",
		AccountID:        "account-1",
		RemoteMessageID:  "remote-read-target",
		SenderIdentityID: &identityID,
		Direction:        sqlite.MessageDirectionIncoming,
		Body:             "read target body is not copied",
		State:            sqlite.MessageStateActive,
		OccurredAtMS:     clock.Now().Add(-3 * time.Minute).UnixMilli(),
	})
	readAt := clock.Now().Add(-time.Minute)

	beforeRestart := newScriptedRegistry("read-before-restart", &scriptedTextSender{})
	beforeRestart.setReadReceiptSender(&scriptedReadReceiptSender{})
	first := newMessagingTestService(t, store, beforeRestart, clock)
	submission := mustMarkDispatchRead(t, first, MarkReadCommand{
		CommonCommand:     testCommonCommand("read-restart"),
		DeviceID:          "device-read-restart",
		LastReadMessageID: target.MessageID,
		LastReadAt:        readAt,
	})

	sender := &scriptedReadReceiptSender{steps: []readReceiptStep{{}}}
	afterRestart := newScriptedRegistry("read-after-restart", &scriptedTextSender{})
	afterRestart.setReadReceiptSender(sender)
	afterRestart.setAvailable(true)
	restarted := newMessagingTestService(t, store, afterRestart, clock)

	if before := mustDelivery(t, restarted, submission.OutboxID); before.State != OutboxQueued ||
		before.LocalMessageID != "" {
		t.Fatalf("restarted read delivery = %+v, want queued without local message", before)
	}
	if processed, err := restarted.DispatchDue(context.Background(), 4); err != nil || processed != 1 {
		t.Fatalf("DispatchDue(restarted read) = %d, %v; want 1, nil", processed, err)
	}
	if after := mustDelivery(t, restarted, submission.OutboxID); after.State != OutboxConfirmed ||
		after.RemoteMessageID != "" {
		t.Fatalf("read delivery after restart = %+v", after)
	}

	requests := sender.snapshotRequests()
	if len(requests) != 1 {
		t.Fatalf("read requests = %+v, want one", requests)
	}
	request := requests[0]
	if request.AccountID != "account-1" ||
		request.Conversation.RemoteID != "remote-conversation" ||
		len(request.Messages) != 1 ||
		request.Messages[0].RemoteID != target.RemoteMessageID ||
		request.Messages[0].AuthorID != "reader-target-author@example.test" ||
		!request.Messages[0].SentAt.Equal(time.UnixMilli(target.OccurredAtMS)) ||
		request.Messages[0].Text != "" ||
		!request.ReadAt.Equal(readAt) {
		t.Fatalf("mapped read request = %+v", request)
	}
}

func TestDeclaredButUnwiredReadReturnsToQueuedWithoutAttempt(t *testing.T) {
	clock := newManualClock(messagingTestTime)
	store := openMessagingTestStore(t, clock.Now())
	seedDispatchDevice(t, store, "device-read-unwired", clock.Now())
	registry := newScriptedRegistry("read-unwired", &scriptedTextSender{})
	registry.setReadReceiptSender(&scriptedReadReceiptSender{})
	service := newMessagingTestService(t, store, registry, clock)
	target := mustCanceledDispatchTarget(t, service, "read-unwired-target")
	submission := mustMarkDispatchRead(t, service, MarkReadCommand{
		CommonCommand:     testCommonCommand("read-unwired"),
		DeviceID:          "device-read-unwired",
		LastReadMessageID: target.LocalMessageID,
	})
	registry.setReadReceiptSender(nil)
	registry.setReadReceiptsDeclared(true)
	registry.setAvailable(true)

	if processed, err := service.DispatchDue(context.Background(), 1); err != nil || processed != 1 {
		t.Fatalf("DispatchDue(unwired read) = %d, %v; want 1, nil", processed, err)
	}
	assertQueuedWithoutAttempt(t, service, submission.OutboxID)
}

func TestUnavailableReadAccountReturnsToQueuedWithoutAttempt(t *testing.T) {
	clock := newManualClock(messagingTestTime)
	store := openMessagingTestStore(t, clock.Now())
	seedDispatchDevice(t, store, "device-read-unavailable", clock.Now())
	sender := &scriptedReadReceiptSender{}
	registry := newScriptedRegistry("read-account-unavailable", &scriptedTextSender{})
	registry.setReadReceiptSender(sender)
	service := newMessagingTestService(t, store, registry, clock)
	target := mustCanceledDispatchTarget(t, service, "read-unavailable-target")
	submission := mustMarkDispatchRead(t, service, MarkReadCommand{
		CommonCommand:     testCommonCommand("read-account-unavailable"),
		DeviceID:          "device-read-unavailable",
		LastReadMessageID: target.LocalMessageID,
	})

	if processed, err := service.DispatchDue(context.Background(), 1); err != nil || processed != 1 {
		t.Fatalf("DispatchDue(unavailable read account) = %d, %v; want 1, nil", processed, err)
	}
	assertQueuedWithoutAttempt(t, service, submission.OutboxID)
	if got := sender.requestCount(); got != 0 {
		t.Fatalf("unavailable read send count = %d, want 0", got)
	}
}

func TestReadLeaseWithoutSenderReturnsToQueuedWithoutAttempt(t *testing.T) {
	clock := newManualClock(messagingTestTime)
	store := openMessagingTestStore(t, clock.Now())
	seedDispatchDevice(t, store, "device-read-nil-lease", clock.Now())
	baseRegistry := newScriptedRegistry("read-nil-lease", &scriptedTextSender{})
	baseRegistry.setReadReceiptSender(&scriptedReadReceiptSender{})
	baseRegistry.setAvailable(true)
	service := newMessagingTestService(
		t,
		store,
		nilCapabilityLeaseRegistry{
			scriptedRegistry: baseRegistry,
			capability:       bridge.CapabilityReadReceipts,
		},
		clock,
	)
	target := mustCanceledDispatchTarget(t, service, "read-nil-target")
	submission := mustMarkDispatchRead(t, service, MarkReadCommand{
		CommonCommand:     testCommonCommand("read-nil-lease"),
		DeviceID:          "device-read-nil-lease",
		LastReadMessageID: target.LocalMessageID,
	})

	if processed, err := service.DispatchDue(context.Background(), 1); err != nil || processed != 1 {
		t.Fatalf("DispatchDue(nil read sender) = %d, %v; want 1, nil", processed, err)
	}
	assertQueuedWithoutAttempt(t, service, submission.OutboxID)
}

func TestUndeclaredReadCapabilityIsRejected(t *testing.T) {
	clock := newManualClock(messagingTestTime)
	store := openMessagingTestStore(t, clock.Now())
	seedDispatchDevice(t, store, "device-read-undeclared", clock.Now())
	sender := &scriptedReadReceiptSender{}
	registry := newScriptedRegistry("read-undeclared", &scriptedTextSender{})
	registry.setReadReceiptSender(sender)
	service := newMessagingTestService(t, store, registry, clock)
	target := mustCanceledDispatchTarget(t, service, "read-undeclared-target")
	submission := mustMarkDispatchRead(t, service, MarkReadCommand{
		CommonCommand:     testCommonCommand("read-undeclared"),
		DeviceID:          "device-read-undeclared",
		LastReadMessageID: target.LocalMessageID,
	})
	registry.setReadReceiptSender(nil)
	registry.setReadReceiptsDeclared(false)
	registry.setAvailable(true)

	if processed, err := service.DispatchDue(context.Background(), 1); err != nil || processed != 1 {
		t.Fatalf("DispatchDue(undeclared read) = %d, %v; want 1, nil", processed, err)
	}
	delivery := mustDelivery(t, service, submission.OutboxID)
	if delivery.State != OutboxRejected ||
		delivery.ErrorClass != string(bridge.FailureUnsupported) ||
		delivery.ErrorCode != "read_receipts_unsupported" {
		t.Fatalf("undeclared read delivery = %+v, want rejected/unsupported", delivery)
	}
	if row := mustOutboxItem(t, service, submission.OutboxID); row.AttemptCount != 0 {
		t.Fatalf("undeclared read attempt count = %d, want 0", row.AttemptCount)
	}
	if got := sender.requestCount(); got != 0 {
		t.Fatalf("undeclared read send count = %d, want 0", got)
	}
}

func TestDuplicateReadReturnsSameSubmissionAndDispatchesOnce(t *testing.T) {
	clock := newManualClock(messagingTestTime)
	store := openMessagingTestStore(t, clock.Now())
	seedDispatchDevice(t, store, "device-read-dedup", clock.Now())
	sender := &scriptedReadReceiptSender{}
	registry := newScriptedRegistry("read-dedup", &scriptedTextSender{})
	registry.setReadReceiptSender(sender)
	registry.setAvailable(true)
	service := newMessagingTestService(t, store, registry, clock)
	target := mustCanceledDispatchTarget(t, service, "read-dedup-target")
	command := MarkReadCommand{
		CommonCommand:     testCommonCommand("read-dedup"),
		DeviceID:          "device-read-dedup",
		LastReadMessageID: target.LocalMessageID,
		LastReadAt:        clock.Now(),
	}

	first := mustMarkDispatchRead(t, service, command)
	command.LastReadAt = clock.Now().Add(time.Minute)
	second := mustMarkDispatchRead(t, service, command)
	assertDeduplicatedSubmission(t, first, second)
	if processed, err := service.DispatchDue(context.Background(), 4); err != nil || processed != 1 {
		t.Fatalf("DispatchDue(duplicate read) = %d, %v; want 1, nil", processed, err)
	}
	if got := sender.requestCount(); got != 1 {
		t.Fatalf("duplicate read send count = %d, want 1", got)
	}
	requests := sender.snapshotRequests()
	if len(requests) != 1 || !requests[0].ReadAt.Equal(messagingTestTime) {
		t.Fatalf("deduplicated read request = %+v, want original ReadAt", requests)
	}
}

func TestReadConfirmHasNoRemoteMessageID(t *testing.T) {
	clock := newManualClock(messagingTestTime)
	store := openMessagingTestStore(t, clock.Now())
	seedDispatchDevice(t, store, "device-read-confirm", clock.Now())
	sender := &scriptedReadReceiptSender{}
	registry := newScriptedRegistry("read-confirm", &scriptedTextSender{})
	registry.setReadReceiptSender(sender)
	registry.setAvailable(true)
	service := newMessagingTestService(t, store, registry, clock)
	target := mustCanceledDispatchTarget(t, service, "read-confirm-target")
	submission := mustMarkDispatchRead(t, service, MarkReadCommand{
		CommonCommand:     testCommonCommand("read-confirm"),
		DeviceID:          "device-read-confirm",
		LastReadMessageID: target.LocalMessageID,
	})

	if processed, err := service.DispatchDue(context.Background(), 1); err != nil || processed != 1 {
		t.Fatalf("DispatchDue(read confirm) = %d, %v; want 1, nil", processed, err)
	}
	delivery, err := service.Wait(context.Background(), submission.OutboxID)
	if err != nil {
		t.Fatalf("Wait(confirmed read): %v", err)
	}
	row := mustOutboxItem(t, service, submission.OutboxID)
	if delivery.State != OutboxConfirmed || delivery.RemoteMessageID != "" ||
		row.ResultRemoteID != nil {
		t.Fatalf("confirmed read delivery/row = %+v / %+v, want confirmed with NULL result", delivery, row)
	}
}

func TestPostCallReadTimeoutBecomesUncertainAndIsNotRedispatched(t *testing.T) {
	clock := newManualClock(messagingTestTime)
	store := openMessagingTestStore(t, clock.Now())
	seedDispatchDevice(t, store, "device-read-timeout", clock.Now())
	sender := &scriptedReadReceiptSender{steps: []readReceiptStep{{err: bridge.OpError{
		Class:     bridge.FailureTransient,
		Operation: readOperation,
		Dispatch:  bridge.DispatchUncertain,
		Cause:     context.DeadlineExceeded,
	}}}}
	registry := newScriptedRegistry("read-timeout", &scriptedTextSender{})
	registry.setReadReceiptSender(sender)
	registry.setAvailable(true)
	service := newMessagingTestService(t, store, registry, clock)
	target := mustCanceledDispatchTarget(t, service, "read-timeout-target")
	submission := mustMarkDispatchRead(t, service, MarkReadCommand{
		CommonCommand:     testCommonCommand("read-timeout"),
		DeviceID:          "device-read-timeout",
		LastReadMessageID: target.LocalMessageID,
	})

	if processed, err := service.DispatchDue(context.Background(), 1); err != nil || processed != 1 {
		t.Fatalf("DispatchDue(read timeout) = %d, %v; want 1, nil", processed, err)
	}
	delivery := mustDelivery(t, service, submission.OutboxID)
	if delivery.State != OutboxUncertain || delivery.ErrorCode != readOperation || delivery.Warning == "" {
		t.Fatalf("read timeout delivery = %+v, want uncertain", delivery)
	}
	if processed, err := service.DispatchDue(context.Background(), 1); err != nil || processed != 0 {
		t.Fatalf("DispatchDue(after read timeout) = %d, %v; want 0, nil", processed, err)
	}
	if got := sender.requestCount(); got != 1 {
		t.Fatalf("read timeout send count = %d, want 1", got)
	}
}

func TestReadCursorPersistsThroughTerminalDispatchFailure(t *testing.T) {
	clock := newManualClock(messagingTestTime)
	store := openMessagingTestStore(t, clock.Now())
	seedDispatchDevice(t, store, "device-read-terminal", clock.Now())
	sender := &scriptedReadReceiptSender{steps: []readReceiptStep{{err: bridge.OpError{
		Class:     bridge.FailureUnsupported,
		Operation: readOperation,
		Dispatch:  bridge.DispatchNotCalled,
		Cause:     context.Canceled,
	}}}}
	registry := newScriptedRegistry("read-terminal", &scriptedTextSender{})
	registry.setReadReceiptSender(sender)
	registry.setAvailable(true)
	service := newMessagingTestService(t, store, registry, clock)
	target := mustCanceledDispatchTarget(t, service, "read-terminal-target")
	readAt := clock.Now().Add(-time.Second)
	submission := mustMarkDispatchRead(t, service, MarkReadCommand{
		CommonCommand:     testCommonCommand("read-terminal"),
		DeviceID:          "device-read-terminal",
		LastReadMessageID: target.LocalMessageID,
		LastReadAt:        readAt,
	})

	before, err := store.GetReadCursor("device-read-terminal", "conversation-1")
	if err != nil {
		t.Fatalf("GetReadCursor(before dispatch): %v", err)
	}
	if processed, err := service.DispatchDue(context.Background(), 1); err != nil || processed != 1 {
		t.Fatalf("DispatchDue(terminal read) = %d, %v; want 1, nil", processed, err)
	}
	delivery := mustDelivery(t, service, submission.OutboxID)
	after, err := store.GetReadCursor("device-read-terminal", "conversation-1")
	if err != nil {
		t.Fatalf("GetReadCursor(after dispatch): %v", err)
	}
	if delivery.State != OutboxRejected || before.LastReadMessageID == nil ||
		after.LastReadMessageID == nil || *before.LastReadMessageID != target.LocalMessageID ||
		*after.LastReadMessageID != target.LocalMessageID ||
		before.LastReadAtMS != readAt.UnixMilli() || after.LastReadAtMS != readAt.UnixMilli() {
		t.Fatalf("terminal read delivery/cursors = %+v / %+v / %+v", delivery, before, after)
	}
}

func TestReactionAndReadExpiredLeaseRecoveryClassifiesPreAndPostCall(t *testing.T) {
	t.Run("reaction", func(t *testing.T) {
		clock := newManualClock(messagingTestTime)
		store := openMessagingTestStore(t, clock.Now())
		registry := newScriptedRegistry("reaction-recovery", &scriptedTextSender{})
		registry.setReactionSender(&scriptedReactionSender{})
		service := newMessagingTestService(t, store, registry, clock)
		target := mustCanceledDispatchTarget(t, service, "reaction-recovery-target")
		first := mustSendDispatchReaction(t, service, SendReactionCommand{
			CommonCommand:   testCommonCommand("reaction-recovery-pre"),
			TargetMessageID: target.LocalMessageID,
			Emoji:           "👍",
		})
		clock.Advance(time.Millisecond)
		second := mustSendDispatchReaction(t, service, SendReactionCommand{
			CommonCommand:   testCommonCommand("reaction-recovery-post"),
			TargetMessageID: target.LocalMessageID,
			Emoji:           "👎",
		})
		assertExpiredDispatchLeaseRecovery(t, service, clock, first.OutboxID, second.OutboxID)
	})

	t.Run("read", func(t *testing.T) {
		clock := newManualClock(messagingTestTime)
		store := openMessagingTestStore(t, clock.Now())
		seedDispatchDevice(t, store, "device-read-recovery", clock.Now())
		registry := newScriptedRegistry("read-recovery", &scriptedTextSender{})
		registry.setReadReceiptSender(&scriptedReadReceiptSender{})
		service := newMessagingTestService(t, store, registry, clock)
		target := mustCanceledDispatchTarget(t, service, "read-recovery-target")
		first := mustMarkDispatchRead(t, service, MarkReadCommand{
			CommonCommand:     testCommonCommand("read-recovery-pre"),
			DeviceID:          "device-read-recovery",
			LastReadMessageID: target.LocalMessageID,
		})
		clock.Advance(time.Millisecond)
		second := mustMarkDispatchRead(t, service, MarkReadCommand{
			CommonCommand:     testCommonCommand("read-recovery-post"),
			DeviceID:          "device-read-recovery",
			LastReadMessageID: target.LocalMessageID,
		})
		assertExpiredDispatchLeaseRecovery(t, service, clock, first.OutboxID, second.OutboxID)
	})
}

func assertExpiredDispatchLeaseRecovery(
	t *testing.T,
	service *MessageService,
	clock *manualClock,
	preCallID, postCallID string,
) {
	t.Helper()
	leases, err := service.outbox.LeaseDue(context.Background(), sqlite.LeaseRequest{
		Owner:    "dispatch-recovery-test",
		Now:      clock.Now(),
		Duration: defaultLeaseTime,
		Limit:    2,
	})
	if err != nil {
		t.Fatalf("LeaseDue(recovery): %v", err)
	}
	if len(leases) != 2 {
		t.Fatalf("recovery leases = %d, want 2", len(leases))
	}
	var postCallLease *sqlite.Lease
	for index := range leases {
		if leases[index].OutboxID == postCallID {
			postCallLease = &leases[index]
		}
	}
	if postCallLease == nil || postCallLease.LeaseToken == nil {
		t.Fatalf("post-call lease = %+v, want active lease", postCallLease)
	}
	if err := service.outbox.MarkTransportCalled(context.Background(), sqlite.Attempt{
		OutboxID:             postCallID,
		LeaseToken:           *postCallLease.LeaseToken,
		AttemptToken:         "dispatch-recovery-attempt",
		ConnectionGeneration: 7,
		StartedAt:            clock.Now(),
	}); err != nil {
		t.Fatalf("MarkTransportCalled(recovery): %v", err)
	}

	clock.Advance(defaultLeaseTime + time.Second)
	recovered, err := service.outbox.RecoverExpiredLeases(context.Background(), clock.Now())
	if err != nil {
		t.Fatalf("RecoverExpiredLeases(): %v", err)
	}
	if recovered.NotDispatched != 1 || recovered.Uncertain != 1 {
		t.Fatalf("RecoverExpiredLeases() = %+v, want one pre-call and one post-call", recovered)
	}
	preCall := mustOutboxItem(t, service, preCallID)
	postCall := mustOutboxItem(t, service, postCallID)
	if preCall.State != sqlite.OutboxNotDispatched || preCall.AttemptCount != 0 ||
		postCall.State != sqlite.OutboxUncertain || postCall.AttemptCount != 1 {
		t.Fatalf("recovered pre/post rows = %+v / %+v", preCall, postCall)
	}
}

func seedDispatchDevice(t *testing.T, store *sqlite.Store, deviceID string, now time.Time) {
	t.Helper()
	if err := store.UpsertDevice(sqlite.Device{
		DeviceID:    deviceID,
		AccountID:   "account-1",
		Kind:        sqlite.DeviceKindLocalInstallation,
		DisplayName: "Dispatch test device",
		State:       sqlite.DeviceStateActive,
		IsCurrent:   true,
		CreatedAtMS: now.UnixMilli(),
		UpdatedAtMS: now.UnixMilli(),
	}); err != nil {
		t.Fatalf("UpsertDevice(dispatch): %v", err)
	}
}

func mustMarkDispatchRead(
	t *testing.T,
	service *MessageService,
	command MarkReadCommand,
) Submission {
	t.Helper()
	submission, err := service.MarkRead(context.Background(), command)
	if err != nil {
		t.Fatalf("MarkRead(): %v", err)
	}
	return submission
}

// A read receipt is not held for its target's send the way a reaction is: it
// says how far the conversation is read, so it goes out even when the last
// message read is this account's own, still waiting to be sent.
func TestReadReceiptToAnUnsentOwnMessageIsNotHeld(t *testing.T) {
	clock := newManualClock(messagingTestTime)
	store := openMessagingTestStore(t, clock.Now())
	seedDispatchDevice(t, store, "device-read-unsent", clock.Now())
	sender := &scriptedReadReceiptSender{}
	registry := newScriptedRegistry("read-unsent", &scriptedTextSender{})
	registry.setReadReceiptSender(sender)
	registry.setAvailable(true)
	service := newMessagingTestService(t, store, registry, clock)
	scheduled := testCommonCommand("read-unsent-send")
	scheduled.NotBefore = clock.Now().Add(24 * time.Hour)
	target := mustSendText(t, service, SendTextCommand{CommonCommand: scheduled, Body: "not sent yet"})
	submission := mustMarkDispatchRead(t, service, MarkReadCommand{
		CommonCommand:     testCommonCommand("read-unsent"),
		DeviceID:          "device-read-unsent",
		LastReadMessageID: target.LocalMessageID,
		LastReadAt:        clock.Now(),
	})

	if processed, err := service.DispatchDue(context.Background(), 4); err != nil || processed != 1 {
		t.Fatalf("DispatchDue(read) = %d, %v; want the read receipt, nil", processed, err)
	}
	if got := sender.requestCount(); got != 1 {
		t.Fatalf("read requests = %d, want the receipt sent, not held", got)
	}
	if delivery := mustDelivery(t, service, submission.OutboxID); delivery.State != OutboxConfirmed {
		t.Fatalf("read delivery = %+v, want confirmed", delivery)
	}
}

func TestMarkReadBatchAtomicRollbackAndCoalescedDispatch(t *testing.T) {
	clock := newManualClock(messagingTestTime)
	store := openMessagingTestStore(t, clock.Now())
	seedDispatchDevice(t, store, "device-read-batch", clock.Now())
	identityID := "identity-batch-author"
	seedDispatchIdentity(t, store, identityID, "+15551234567", clock.Now())

	m1 := mustProjectDispatchMessage(t, store, clock, sqlite.Message{
		MessageID:        "msg-batch-1",
		ConversationID:   "conversation-1",
		AccountID:        "account-1",
		RemoteMessageID:  "remote-batch-1",
		SenderIdentityID: &identityID,
		Direction:        sqlite.MessageDirectionIncoming,
		Body:             "first",
		State:            sqlite.MessageStateActive,
		OccurredAtMS:     clock.Now().Add(-2 * time.Minute).UnixMilli(),
	})
	m2 := mustProjectDispatchMessage(t, store, clock, sqlite.Message{
		MessageID:        "msg-batch-2",
		ConversationID:   "conversation-1",
		AccountID:        "account-1",
		RemoteMessageID:  "remote-batch-2",
		SenderIdentityID: &identityID,
		Direction:        sqlite.MessageDirectionIncoming,
		Body:             "second",
		State:            sqlite.MessageStateActive,
		OccurredAtMS:     clock.Now().Add(-time.Minute).UnixMilli(),
	})

	sender := &scriptedReadReceiptSender{steps: []readReceiptStep{{}}}
	registry := newScriptedRegistry("read-batch", &scriptedTextSender{})
	registry.setReadReceiptSender(sender)
	registry.setAvailable(true)
	service := newMessagingTestService(t, store, registry, clock)

	// One invalid target in batch rejects all without committing outbox or cursor.
	if _, err := service.MarkReadBatch(context.Background(), MarkReadBatchCommand{
		CommonCommand:    testCommonCommand("batch-rollback"),
		DeviceID:         "device-read-batch",
		TargetMessageIDs: []string{m1.MessageID, "nonexistent-msg"},
	}); err == nil {
		t.Fatal("MarkReadBatch(with invalid target) succeeded, want error")
	}
	if _, err := store.GetReadCursor("device-read-batch", "conversation-1"); err == nil {
		t.Fatal("read_cursor was committed on failed MarkReadBatch")
	}
	if pending, err := service.ListPending(context.Background(), ListPendingQuery{Limit: 10}); err != nil || len(pending) != 0 {
		t.Fatalf("pending after rollback = %+v, err=%v; want empty", pending, err)
	}

	subs, err := service.MarkReadBatch(context.Background(), MarkReadBatchCommand{
		CommonCommand:    testCommonCommand("batch-valid"),
		DeviceID:         "device-read-batch",
		TargetMessageIDs: []string{m1.MessageID, m2.MessageID},
		ReadAt:           clock.Now(),
		CursorAt:         time.UnixMilli(m2.OccurredAtMS),
	})
	if err != nil {
		t.Fatalf("MarkReadBatch(valid) err = %v", err)
	}
	if len(subs) != 2 {
		t.Fatalf("MarkReadBatch submissions = %d, want 2", len(subs))
	}
	cursor, err := store.GetReadCursor("device-read-batch", "conversation-1")
	if err != nil {
		t.Fatal(err)
	}
	if cursor.LastReadAtMS != m2.OccurredAtMS || cursor.LastReadMessageID == nil || *cursor.LastReadMessageID != m2.MessageID {
		t.Fatalf("cursor = %+v, want LastReadAtMS=%d id=%s", cursor, m2.OccurredAtMS, m2.MessageID)
	}

	processed, err := service.DispatchDue(context.Background(), 10)
	if err != nil || processed != 2 {
		t.Fatalf("DispatchDue(batch) = %d, %v; want 2, nil", processed, err)
	}
	requests := sender.snapshotRequests()
	if len(requests) != 1 {
		t.Fatalf("transport MarkRead calls = %d, want 1 coalesced call", len(requests))
	}
	if len(requests[0].Messages) != 2 ||
		requests[0].Messages[0].RemoteID != "remote-batch-1" ||
		requests[0].Messages[1].RemoteID != "remote-batch-2" {
		t.Fatalf("coalesced request.Messages = %+v, want [remote-batch-1, remote-batch-2]", requests[0].Messages)
	}
	if requests[0].Conversation.Kind != string(sqlite.ConversationKindDirect) || requests[0].Conversation.RemoteID != "remote-conversation" {
		t.Fatalf("coalesced request.Conversation = %+v, want Kind=direct RemoteID=remote-conversation", requests[0].Conversation)
	}
}

type partialUnsupportedBatchErr struct {
	cause error
	ids   []string
}

func (e *partialUnsupportedBatchErr) Error() string                      { return e.cause.Error() }
func (e *partialUnsupportedBatchErr) Unwrap() error                      { return e.cause }
func (e *partialUnsupportedBatchErr) UnsupportedReadTargetIDs() []string { return e.ids }

func TestDispatchReadBatchIsolatesPartialUnsupportedAndTrayKindFilter(t *testing.T) {
	clock := newManualClock(messagingTestTime)
	store := openMessagingTestStore(t, clock.Now())
	seedDispatchDevice(t, store, "device-read-partial", clock.Now())
	identityID := "identity-partial-author"
	seedDispatchIdentity(t, store, identityID, "+15551234567", clock.Now())

	validMsg := mustProjectDispatchMessage(t, store, clock, sqlite.Message{
		MessageID: "msg-valid-read", ConversationID: "conversation-1", AccountID: "account-1",
		RemoteMessageID: "remote-valid-1", SenderIdentityID: &identityID,
		Direction: sqlite.MessageDirectionIncoming, Body: "valid", State: sqlite.MessageStateActive,
		OccurredAtMS: clock.Now().Add(-2 * time.Minute).UnixMilli(),
	})
	badMsg := mustProjectDispatchMessage(t, store, clock, sqlite.Message{
		MessageID: "msg-bad-read", ConversationID: "conversation-1", AccountID: "account-1",
		RemoteMessageID: "remote-bad-1", SenderIdentityID: &identityID,
		Direction: sqlite.MessageDirectionIncoming, Body: "bad", State: sqlite.MessageStateActive,
		OccurredAtMS: clock.Now().Add(-time.Minute).UnixMilli(),
	})

	sender := &scriptedReadReceiptSender{steps: []readReceiptStep{{
		err: bridge.OpError{
			Class:       bridge.FailureUnsupported,
			Operation:   "mark_read",
			Fingerprint: "partial_unsupported",
			Dispatch:    bridge.DispatchUncertain,
			Cause:       &partialUnsupportedBatchErr{cause: errors.New("unsupported target"), ids: []string{"remote-bad-1"}},
		},
	}}}
	registry := newScriptedRegistry("read-partial", &scriptedTextSender{})
	registry.setReadReceiptSender(sender)
	registry.setAvailable(true)
	service := newMessagingTestService(t, store, registry, clock)

	subs, err := service.MarkReadBatch(context.Background(), MarkReadBatchCommand{
		CommonCommand:    testCommonCommand("batch-partial"),
		DeviceID:         "device-read-partial",
		TargetMessageIDs: []string{validMsg.MessageID, badMsg.MessageID},
		ReadAt:           clock.Now(),
	})
	if err != nil {
		t.Fatal(err)
	}

	// Filtering kinds excludes OutboxKindRead from outbox tray results.
	trayOnly, err := service.ListPending(context.Background(), ListPendingQuery{
		Kinds: []sqlite.OutboxKind{sqlite.OutboxKindText, sqlite.OutboxKindMedia, sqlite.OutboxKindReaction},
		Limit: 20,
	})
	if err != nil || len(trayOnly) != 0 {
		t.Fatalf("tray-filtered ListPending = %+v, err=%v; want empty", trayOnly, err)
	}

	processed, err := service.DispatchDue(context.Background(), 10)
	if err != nil || processed != 2 {
		t.Fatalf("DispatchDue(partial) = %d, %v; want 2, nil", processed, err)
	}
	validDelivery := mustDelivery(t, service, subs[0].OutboxID)
	badDelivery := mustDelivery(t, service, subs[1].OutboxID)
	if validDelivery.State != OutboxConfirmed {
		t.Fatalf("validDelivery state = %s, want confirmed", validDelivery.State)
	}
	if badDelivery.State != OutboxRejected {
		t.Fatalf("badDelivery state = %s, want rejected", badDelivery.State)
	}
}

func TestDispatchReadBatchCancelsQueuedAndLeasedWhenDisabled(t *testing.T) {
	clock := newManualClock(messagingTestTime)
	store := openMessagingTestStore(t, clock.Now())
	seedDispatchDevice(t, store, "device-read-pause", clock.Now())
	identityID := "identity-pause-author"
	seedDispatchIdentity(t, store, identityID, "+15557654321", clock.Now())

	m1 := mustProjectDispatchMessage(t, store, clock, sqlite.Message{
		MessageID: "msg-pause-1", ConversationID: "conversation-1", AccountID: "account-1",
		RemoteMessageID: "remote-pause-1", SenderIdentityID: &identityID,
		Direction: sqlite.MessageDirectionIncoming, Body: "one", State: sqlite.MessageStateActive,
		OccurredAtMS: clock.Now().Add(-2 * time.Minute).UnixMilli(),
	})
	m2 := mustProjectDispatchMessage(t, store, clock, sqlite.Message{
		MessageID: "msg-pause-2", ConversationID: "conversation-1", AccountID: "account-1",
		RemoteMessageID: "remote-pause-2", SenderIdentityID: &identityID,
		Direction: sqlite.MessageDirectionIncoming, Body: "two", State: sqlite.MessageStateActive,
		OccurredAtMS: clock.Now().Add(-time.Minute).UnixMilli(),
	})

	sender := &scriptedReadReceiptSender{steps: []readReceiptStep{{}, {}}}
	registry := newScriptedRegistry("read-pause", &scriptedTextSender{})
	registry.setReadReceiptSender(sender)
	registry.setAvailable(true)
	service := newMessagingTestService(t, store, registry, clock)

	// 1. CancelPendingReadReceipts cancels queued read outbox rows cleanly.
	sub1, err := service.MarkReadBatch(context.Background(), MarkReadBatchCommand{
		CommonCommand:    testCommonCommand("pause-queued"),
		DeviceID:         "device-read-pause",
		TargetMessageIDs: []string{m1.MessageID},
		ReadAt:           clock.Now(),
	})
	if err != nil || len(sub1) != 1 {
		t.Fatalf("MarkReadBatch(1) = %+v, %v", sub1, err)
	}
	if err := service.CancelPendingReadReceipts(context.Background()); err != nil {
		t.Fatalf("CancelPendingReadReceipts(): %v", err)
	}
	d1 := mustDelivery(t, service, sub1[0].OutboxID)
	if d1.State != OutboxCanceled {
		t.Fatalf("queued read after CancelPendingReadReceipts = %s, want canceled", d1.State)
	}
	if got := len(sender.snapshotRequests()); got != 0 {
		t.Fatalf("transport calls after queued cancel = %d, want 0", got)
	}

	// 2. Disabling via readReceiptsEnabled check cancels newly leased read batches in DispatchDue without touching transport.
	service.SetReadReceiptsEnabledCheck(func() bool { return false })
	sub2, err := service.MarkReadBatch(context.Background(), MarkReadBatchCommand{
		CommonCommand:    testCommonCommand("pause-leased"),
		DeviceID:         "device-read-pause",
		TargetMessageIDs: []string{m2.MessageID},
		ReadAt:           clock.Now().Add(time.Second),
	})
	if err != nil || len(sub2) != 1 {
		t.Fatalf("MarkReadBatch(2) = %+v, %v", sub2, err)
	}
	processed, err := service.DispatchDue(context.Background(), 10)
	if err != nil || processed != 1 {
		t.Fatalf("DispatchDue(paused) = %d, %v; want 1, nil", processed, err)
	}
	d2 := mustDelivery(t, service, sub2[0].OutboxID)
	if d2.State != OutboxCanceled {
		t.Fatalf("leased read when disabled = %s, want canceled", d2.State)
	}
	if got := len(sender.snapshotRequests()); got != 0 {
		t.Fatalf("transport calls when disabled = %d, want 0", got)
	}
}

func TestRound2PauseGenerationRaceSortOrderAndUncertainFallback(t *testing.T) {
	// 1. P1 #1 + P2 #4 + P3 #4 in messaging:
	// - Enqueue with gen=0, pause + re-enable -> DispatchDue sees pause_generation mismatch and cancels without calling transport.
	// - Out-of-order targets are sorted oldest-to-newest by SentAt so newest SentAt sits at Messages[len-1].
	// - Unclassified error transitions item to OutboxUncertain via recordSendError.
	clock := newManualClock(messagingTestTime)
	store := openMessagingTestStore(t, clock.Now())
	seedDispatchDevice(t, store, "device-r2", clock.Now())
	identityID := "identity-r2"
	seedDispatchIdentity(t, store, identityID, "r2-author@example.test", clock.Now())

	mOlder := mustProjectDispatchMessage(t, store, clock, sqlite.Message{
		MessageID: "msg-r2-older", ConversationID: "conversation-1", AccountID: "account-1",
		RemoteMessageID: "remote-r2-older", SenderIdentityID: &identityID,
		Direction: sqlite.MessageDirectionIncoming, Body: "older", State: sqlite.MessageStateActive,
		OccurredAtMS: clock.Now().Add(-5 * time.Minute).UnixMilli(),
	})
	mNewer := mustProjectDispatchMessage(t, store, clock, sqlite.Message{
		MessageID: "msg-r2-newer", ConversationID: "conversation-1", AccountID: "account-1",
		RemoteMessageID: "remote-r2-newer", SenderIdentityID: &identityID,
		Direction: sqlite.MessageDirectionIncoming, Body: "newer", State: sqlite.MessageStateActive,
		OccurredAtMS: clock.Now().Add(-1 * time.Minute).UnixMilli(),
	})

	sender := &scriptedReadReceiptSender{steps: []readReceiptStep{
		{},
		{err: errors.New("unclassified post-call error")},
	}}
	registry := newScriptedRegistry("read-r2", &scriptedTextSender{})
	registry.setReadReceiptSender(sender)
	registry.setAvailable(true)
	service := newMessagingTestService(t, store, registry, clock)

	// Sub-case A (P2 #4): Seed mNewer BEFORE mOlder (out of chronological order) and confirm Messages[len-1] is mNewer.
	enabled := true
	service.SetReadReceiptsEnabledCheck(func() bool { return enabled })
	gen0 := int64(0)
	subsSort, err := service.MarkReadBatch(context.Background(), MarkReadBatchCommand{
		CommonCommand:           testCommonCommand("r2-sort"),
		DeviceID:                "device-r2",
		TargetMessageIDs:        []string{mNewer.MessageID, mOlder.MessageID},
		ReadAt:                  clock.Now(),
		ExpectedPauseGeneration: &gen0,
	})
	if err != nil || len(subsSort) != 2 {
		t.Fatalf("MarkReadBatch(sort) = %+v, %v", subsSort, err)
	}
	if _, err := service.DispatchDue(context.Background(), 10); err != nil {
		t.Fatalf("DispatchDue(sort): %v", err)
	}
	reqs := sender.snapshotRequests()
	if len(reqs) != 1 || len(reqs[0].Messages) != 2 || reqs[0].Messages[1].RemoteID != mNewer.RemoteMessageID {
		t.Fatalf("sorted request Messages = %+v, want newest (%s) last", reqs, mNewer.RemoteMessageID)
	}

	// Sub-case B (P1 #1): Concurrent pause rejects MarkReadBatch with old gen, AND CancelPendingReadReceipts bumps generation.
	if err := service.CancelPendingReadReceipts(context.Background()); err != nil {
		t.Fatalf("CancelPendingReadReceipts(): %v", err)
	}
	if _, err := service.MarkReadBatch(context.Background(), MarkReadBatchCommand{
		CommonCommand:           testCommonCommand("r2-stale-gen"),
		DeviceID:                "device-r2",
		TargetMessageIDs:        []string{mOlder.MessageID},
		ReadAt:                  clock.Now(),
		ExpectedPauseGeneration: &gen0,
	}); !errors.Is(err, ErrReadReceiptsPaused) {
		t.Fatalf("MarkReadBatch(stale gen0) err = %v, want ErrReadReceiptsPaused", err)
	}

	// Sub-case C (P3 #4): Unclassified transport error moves outbox item to OutboxUncertain.
	gen1 := int64(1)
	subsUnc, err := service.MarkReadBatch(context.Background(), MarkReadBatchCommand{
		CommonCommand:           testCommonCommand("r2-uncertain"),
		DeviceID:                "device-r2",
		TargetMessageIDs:        []string{mNewer.MessageID},
		ReadAt:                  clock.Now().Add(time.Second),
		ExpectedPauseGeneration: &gen1,
	})
	if err != nil || len(subsUnc) != 1 {
		t.Fatalf("MarkReadBatch(uncertain) = %+v, %v", subsUnc, err)
	}
	if _, err := service.DispatchDue(context.Background(), 10); err != nil {
		t.Fatalf("DispatchDue(uncertain): %v", err)
	}
	dUnc := mustDelivery(t, service, subsUnc[0].OutboxID)
	if dUnc.State != OutboxUncertain {
		t.Fatalf("unclassified read send error state = %s, want uncertain", dUnc.State)
	}

	// Sub-case D (P2 #1): Partial pre-call failure on item 0 + disabled on item 1 cancels only item 1 without ErrLeaseLost.
	dStorePath := filepath.Join(t.TempDir(), "partial_pause.sqlite")
	dStore, err := sqlite.Open(dStorePath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dStore.Close() })
	seedMessagingStore(t, dStore, clock.Now())
	seedDispatchDevice(t, dStore, "device-d", clock.Now())
	seedDispatchIdentity(t, dStore, identityID, "r2-d@example.test", clock.Now())
	dNewer := mustProjectDispatchMessage(t, dStore, clock, sqlite.Message{
		MessageID: "msg-d-newer", ConversationID: "conversation-1", AccountID: "account-1",
		RemoteMessageID: "remote-d-newer", SenderIdentityID: &identityID,
		Direction: sqlite.MessageDirectionIncoming, Body: "newer", State: sqlite.MessageStateActive,
		OccurredAtMS: clock.Now().Add(-time.Minute).UnixMilli(),
	})
	dOlder := mustProjectDispatchMessage(t, dStore, clock, sqlite.Message{
		MessageID: "msg-d-older", ConversationID: "conversation-1", AccountID: "account-1",
		RemoteMessageID: "remote-d-older", SenderIdentityID: &identityID,
		Direction: sqlite.MessageDirectionIncoming, Body: "older", State: sqlite.MessageStateActive,
		OccurredAtMS: clock.Now().Add(-2 * time.Minute).UnixMilli(),
	})
	dService := newMessagingTestService(t, dStore, registry, clock)
	outboxRepo, err := sqlite.NewOutboxRepository(dStore, clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	// Seed valid and invalid leased rows directly to simulate partial pre-call failure in one batch.
	badItem := sqlite.NewOutboxItem{
		OutboxID: "ob-r2-bad", AccountID: "account-1", ConversationID: "conversation-1",
		Kind: sqlite.OutboxKindRead, IdempotencyKey: "k-r2-bad", PayloadHash: "h-r2-bad",
		Operation: readOperation, TransportRequestID: "req-r2-bad",
	}
	if _, _, err := outboxRepo.EnqueueReadReceipt(context.Background(), badItem, sqlite.OutboxReadReceipt{
		DeviceID: "device-d", LastReadMessageID: dNewer.MessageID, ReadAtMS: clock.Now().UnixMilli(),
	}, sqlite.ReadCursor{
		AccountID: "account-1", DeviceID: "device-d", ConversationID: "conversation-1",
		LastReadMessageID: &dNewer.MessageID, LastReadAtMS: dNewer.OccurredAtMS, UpdatedAtMS: clock.Now().UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := outboxRepo.EnqueueReadReceipt(context.Background(), sqlite.NewOutboxItem{
		OutboxID: "ob-r2-good", AccountID: "account-1", ConversationID: "conversation-1",
		Kind: sqlite.OutboxKindRead, IdempotencyKey: "k-r2-good", PayloadHash: "h-r2-good",
		Operation: readOperation, TransportRequestID: "req-r2-good",
	}, sqlite.OutboxReadReceipt{
		DeviceID: "device-d", LastReadMessageID: dOlder.MessageID, ReadAtMS: clock.Now().UnixMilli(),
	}, sqlite.ReadCursor{
		AccountID: "account-1", DeviceID: "device-d", ConversationID: "conversation-1",
		LastReadMessageID: &dNewer.MessageID, LastReadAtMS: dNewer.OccurredAtMS, UpdatedAtMS: clock.Now().UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	// Delete outbox_read_receipts row for ob-r2-bad so load_read_receipt fails pre-call for it.
	rawSQL, err := sql.Open("sqlite", dStorePath)
	if err != nil {
		t.Fatal(err)
	}
	defer rawSQL.Close()
	if _, err := rawSQL.Exec(`DELETE FROM outbox_read_receipts WHERE outbox_id = 'ob-r2-bad'`); err != nil {
		t.Fatal(err)
	}
	leaseBatch, err := outboxRepo.LeaseDueBatch(context.Background(), sqlite.LeaseRequest{
		Owner: "r2-owner", Now: clock.Now(), Duration: time.Minute, Limit: 10,
	})
	if err != nil || len(leaseBatch.Leases) != 2 {
		t.Fatalf("LeaseDueBatch = %+v, %v; want 2 leased", leaseBatch, err)
	}
	checks := 0
	dService.SetReadReceiptsEnabledCheck(func() bool {
		checks++
		return checks == 1 // true at entry, false right after prepared loop
	})
	if err := dService.dispatchReadBatch(context.Background(), leaseBatch.Leases); err != nil {
		t.Fatalf("dispatchReadBatch(partial pre-call + pause) err = %v, want nil (no ErrLeaseLost)", err)
	}
	dGood := mustDelivery(t, dService, "ob-r2-good")
	if dGood.State != OutboxCanceled {
		t.Fatalf("ob-r2-good state = %s, want canceled", dGood.State)
	}
	dBad := mustDelivery(t, dService, "ob-r2-bad")
	if dBad.State != OutboxNotDispatched {
		t.Fatalf("ob-r2-bad state = %s, want not_dispatched", dBad.State)
	}
}

func TestRound3PauseFailClosedAndMixedSignalPartialSettlement(t *testing.T) {
	// 1. Corrupting pause_generation read fails closed via markPreCallFailure (0 transport calls, OutboxNotDispatched).
	clock := newManualClock(messagingTestTime)
	storePath := filepath.Join(t.TempDir(), "round3-pause-fail.db")
	store, err := sqlite.Open(storePath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	seedMessagingStore(t, store, clock.Now())
	seedDispatchDevice(t, store, "device-r3-fail", clock.Now())
	identityID := "identity-r3-fail"
	seedDispatchIdentity(t, store, identityID, "+15551112222", clock.Now())
	msg := mustProjectDispatchMessage(t, store, clock, sqlite.Message{
		MessageID: "msg-r3-fail", ConversationID: "conversation-1", AccountID: "account-1",
		RemoteMessageID: "remote-r3-fail", SenderIdentityID: &identityID,
		Direction: sqlite.MessageDirectionIncoming, Body: "fail-closed", State: sqlite.MessageStateActive,
		OccurredAtMS: clock.Now().Add(-time.Minute).UnixMilli(),
	})
	sender := &scriptedReadReceiptSender{steps: []readReceiptStep{{}}}
	registry := newScriptedRegistry("r3-fail", &scriptedTextSender{})
	registry.setReadReceiptSender(sender)
	registry.setAvailable(true)
	service := newMessagingTestService(t, store, registry, clock)
	if _, err := service.MarkRead(context.Background(), MarkReadCommand{
		CommonCommand:     testCommonCommand("r3-fail-cmd"),
		DeviceID:          "device-r3-fail",
		LastReadMessageID: msg.MessageID,
		LastReadAt:        clock.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	rawSQL, err := sql.Open("sqlite", storePath)
	if err != nil {
		t.Fatal(err)
	}
	defer rawSQL.Close()
	if _, err := rawSQL.Exec(`ALTER TABLE read_receipt_state RENAME TO read_receipt_state_broken`); err != nil {
		t.Fatal(err)
	}
	if _, err := service.DispatchDue(context.Background(), 10); err != nil {
		t.Fatalf("DispatchDue(broken pause_generation) err = %v, want nil", err)
	}
	sender.mu.Lock()
	gotCalls := len(sender.requests)
	sender.mu.Unlock()
	if gotCalls != 0 {
		t.Fatalf("MarkRead called %d times when pause_generation read errored, want 0", gotCalls)
	}
	if _, err := rawSQL.Exec(`ALTER TABLE read_receipt_state_broken RENAME TO read_receipt_state`); err != nil {
		t.Fatal(err)
	}

	// 2. Mixed non-unsupported error wrapping UnsupportedReadTargetIDs() rejects only unsupported targets
	//    and leaves remaining items retryable (DispatchNotCalled) or uncertain (DispatchUncertain).
	for _, tc := range []struct {
		name          string
		dispatchState bridge.DispatchCertainty
		wantValid     OutboxState
	}{
		{name: "not_dispatched_rate_limit", dispatchState: bridge.DispatchNotCalled, wantValid: OutboxNotDispatched},
		{name: "uncertain_rate_limit", dispatchState: bridge.DispatchUncertain, wantValid: OutboxUncertain},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newManualClock(messagingTestTime)
			st := openMessagingTestStore(t, c.Now())
			seedDispatchDevice(t, st, "device-r3-mix", c.Now())
			id := "identity-r3-mix"
			seedDispatchIdentity(t, st, id, "+15553334444", c.Now())
			mValid := mustProjectDispatchMessage(t, st, c, sqlite.Message{
				MessageID: "m-mix-valid", ConversationID: "conversation-1", AccountID: "account-1",
				RemoteMessageID: "remote-mix-valid", SenderIdentityID: &id,
				Direction: sqlite.MessageDirectionIncoming, Body: "valid", State: sqlite.MessageStateActive,
				OccurredAtMS: c.Now().Add(-2 * time.Minute).UnixMilli(),
			})
			mBad := mustProjectDispatchMessage(t, st, c, sqlite.Message{
				MessageID: "m-mix-bad", ConversationID: "conversation-1", AccountID: "account-1",
				RemoteMessageID: "remote-mix-bad", SenderIdentityID: &id,
				Direction: sqlite.MessageDirectionIncoming, Body: "bad", State: sqlite.MessageStateActive,
				OccurredAtMS: c.Now().Add(-time.Minute).UnixMilli(),
			})
			mixSender := &scriptedReadReceiptSender{steps: []readReceiptStep{{
				err: bridge.OpError{
					Class:       bridge.FailureRateLimited,
					Operation:   "mark_read",
					RetryAt:     c.Now().Add(time.Minute),
					Fingerprint: "signal_mark_read_rate_limited",
					Dispatch:    tc.dispatchState,
					Cause:       &partialUnsupportedBatchErr{cause: errors.New("429 rate limited"), ids: []string{"remote-mix-bad"}},
				},
			}}}
			reg := newScriptedRegistry("r3-mix", &scriptedTextSender{})
			reg.setReadReceiptSender(mixSender)
			reg.setAvailable(true)
			svc := newMessagingTestService(t, st, reg, c)
			subs, err := svc.MarkReadBatch(context.Background(), MarkReadBatchCommand{
				CommonCommand:    testCommonCommand("mix-" + tc.name),
				DeviceID:         "device-r3-mix",
				TargetMessageIDs: []string{mValid.MessageID, mBad.MessageID},
				ReadAt:           c.Now(),
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := svc.DispatchDue(context.Background(), 10); err != nil {
				t.Fatal(err)
			}
			if got := mustDelivery(t, svc, subs[0].OutboxID).State; got != tc.wantValid {
				t.Fatalf("valid item state = %s, want %s", got, tc.wantValid)
			}
			if got := mustDelivery(t, svc, subs[1].OutboxID).State; got != OutboxRejected {
				t.Fatalf("unsupported item state = %s, want %s", got, OutboxRejected)
			}
		})
	}
}

type partialMixedBatchErr struct {
	cause       error
	dispatched  []string
	uncertain   []string
	unsupported []string
}

func (e *partialMixedBatchErr) Error() string                      { return e.cause.Error() }
func (e *partialMixedBatchErr) Unwrap() error                      { return e.cause }
func (e *partialMixedBatchErr) DispatchedReadTargetIDs() []string  { return e.dispatched }
func (e *partialMixedBatchErr) UncertainReadTargetIDs() []string   { return e.uncertain }
func (e *partialMixedBatchErr) UnsupportedReadTargetIDs() []string { return e.unsupported }

func TestMixedSignalPartialReadConfirmsReachedAndLeavesUntriedNotDispatched(t *testing.T) {
	for _, tc := range []struct {
		name      string
		errClass  bridge.FailureClass
		uncertain []string
		wantB     OutboxState
	}{
		{
			name:      "rate_limit_after_reached_marks_failing_and_untried_not_dispatched",
			errClass:  bridge.FailureRateLimited,
			uncertain: nil,
			wantB:     OutboxNotDispatched,
		},
		{
			name:      "uncertain_failure_after_reached_keeps_failing_uncertain_and_untried_not_dispatched",
			errClass:  bridge.FailureTransient,
			uncertain: []string{"remote-r7-b"},
			wantB:     OutboxUncertain,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newManualClock(messagingTestTime)
			st := openMessagingTestStore(t, c.Now())
			seedDispatchDevice(t, st, "device-r7", c.Now())
			id := "identity-r7"
			seedDispatchIdentity(t, st, id, "+15553334444", c.Now())

			mA := mustProjectDispatchMessage(t, st, c, sqlite.Message{
				MessageID: "m-r7-a", ConversationID: "conversation-1", AccountID: "account-1",
				RemoteMessageID: "remote-r7-a", SenderIdentityID: &id,
				Direction: sqlite.MessageDirectionIncoming, Body: "a", State: sqlite.MessageStateActive,
				OccurredAtMS: c.Now().Add(-3 * time.Minute).UnixMilli(),
			})
			mB := mustProjectDispatchMessage(t, st, c, sqlite.Message{
				MessageID: "m-r7-b", ConversationID: "conversation-1", AccountID: "account-1",
				RemoteMessageID: "remote-r7-b", SenderIdentityID: &id,
				Direction: sqlite.MessageDirectionIncoming, Body: "b", State: sqlite.MessageStateActive,
				OccurredAtMS: c.Now().Add(-2 * time.Minute).UnixMilli(),
			})
			mC := mustProjectDispatchMessage(t, st, c, sqlite.Message{
				MessageID: "m-r7-c", ConversationID: "conversation-1", AccountID: "account-1",
				RemoteMessageID: "remote-r7-c", SenderIdentityID: &id,
				Direction: sqlite.MessageDirectionIncoming, Body: "c", State: sqlite.MessageStateActive,
				OccurredAtMS: c.Now().Add(-1 * time.Minute).UnixMilli(),
			})

			mixSender := &scriptedReadReceiptSender{steps: []readReceiptStep{{
				err: bridge.OpError{
					Class:       tc.errClass,
					Operation:   "mark_read",
					RetryAt:     c.Now().Add(time.Minute),
					Fingerprint: "signal_mark_read_partial",
					Dispatch:    bridge.DispatchUncertain,
					Cause: &partialMixedBatchErr{
						cause:      errors.New("partial send failed"),
						dispatched: []string{"remote-r7-a"},
						uncertain:  tc.uncertain,
					},
				},
			}}}
			reg := newScriptedRegistry("r7-mix", &scriptedTextSender{})
			reg.setReadReceiptSender(mixSender)
			reg.setAvailable(true)
			svc := newMessagingTestService(t, st, reg, c)
			subs, err := svc.MarkReadBatch(context.Background(), MarkReadBatchCommand{
				CommonCommand:    testCommonCommand("r7-" + tc.name),
				DeviceID:         "device-r7",
				TargetMessageIDs: []string{mA.MessageID, mB.MessageID, mC.MessageID},
				ReadAt:           c.Now(),
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := svc.DispatchDue(context.Background(), 10); err != nil {
				t.Fatal(err)
			}
			if got := mustDelivery(t, svc, subs[0].OutboxID).State; got != OutboxConfirmed {
				t.Fatalf("reached item state = %s, want %s", got, OutboxConfirmed)
			}
			if got := mustDelivery(t, svc, subs[1].OutboxID).State; got != tc.wantB {
				t.Fatalf("failing item state = %s, want %s", got, tc.wantB)
			}
			if got := mustDelivery(t, svc, subs[2].OutboxID).State; got != OutboxNotDispatched {
				t.Fatalf("untried item state = %s, want %s", got, OutboxNotDispatched)
			}
		})
	}
}

type funcReadReceiptSender struct {
	fn func(context.Context, bridge.ReadReceiptRequest) error
}

func (f funcReadReceiptSender) MarkRead(ctx context.Context, req bridge.ReadReceiptRequest) error {
	return f.fn(ctx, req)
}

func TestSignalPartialAndTimeoutBatchLeavesUntriedNotDispatched(t *testing.T) {
	t.Run("batch0_uncertain_without_dispatched_leaves_untried_not_dispatched", func(t *testing.T) {
		c := newManualClock(messagingTestTime)
		st := openMessagingTestStore(t, c.Now())
		seedDispatchDevice(t, st, "device-r8-b0", c.Now())
		id := "identity-r8-b0"
		seedDispatchIdentity(t, st, id, "+15553334444", c.Now())

		mA := mustProjectDispatchMessage(t, st, c, sqlite.Message{
			MessageID: "m-r8-a", ConversationID: "conversation-1", AccountID: "account-1",
			RemoteMessageID: "remote-r8-a", SenderIdentityID: &id,
			Direction: sqlite.MessageDirectionIncoming, Body: "a", State: sqlite.MessageStateActive,
			OccurredAtMS: c.Now().Add(-3 * time.Minute).UnixMilli(),
		})
		mB := mustProjectDispatchMessage(t, st, c, sqlite.Message{
			MessageID: "m-r8-b", ConversationID: "conversation-1", AccountID: "account-1",
			RemoteMessageID: "remote-r8-b", SenderIdentityID: &id,
			Direction: sqlite.MessageDirectionIncoming, Body: "b", State: sqlite.MessageStateActive,
			OccurredAtMS: c.Now().Add(-2 * time.Minute).UnixMilli(),
		})
		mC := mustProjectDispatchMessage(t, st, c, sqlite.Message{
			MessageID: "m-r8-c", ConversationID: "conversation-1", AccountID: "account-1",
			RemoteMessageID: "remote-r8-c", SenderIdentityID: &id,
			Direction: sqlite.MessageDirectionIncoming, Body: "c", State: sqlite.MessageStateActive,
			OccurredAtMS: c.Now().Add(-1 * time.Minute).UnixMilli(),
		})

		mixSender := &scriptedReadReceiptSender{steps: []readReceiptStep{{
			err: bridge.OpError{
				Class:       bridge.FailureTransient,
				Operation:   "mark_read",
				Fingerprint: "signal_mark_read_failed",
				Dispatch:    bridge.DispatchUncertain,
				Cause: &partialMixedBatchErr{
					cause:       errors.New("connection reset by peer"),
					unsupported: []string{"remote-r8-a"},
					uncertain:   []string{"remote-r8-b"},
				},
			},
		}}}
		reg := newScriptedRegistry("r8-b0", &scriptedTextSender{})
		reg.setReadReceiptSender(mixSender)
		reg.setAvailable(true)
		svc := newMessagingTestService(t, st, reg, c)
		subs, err := svc.MarkReadBatch(context.Background(), MarkReadBatchCommand{
			CommonCommand:    testCommonCommand("r8-b0"),
			DeviceID:         "device-r8-b0",
			TargetMessageIDs: []string{mA.MessageID, mB.MessageID, mC.MessageID},
			ReadAt:           c.Now(),
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := svc.DispatchDue(context.Background(), 10); err != nil {
			t.Fatal(err)
		}
		if got := mustDelivery(t, svc, subs[0].OutboxID).State; got != OutboxRejected {
			t.Fatalf("unsupported item state = %s, want %s", got, OutboxRejected)
		}
		if got := mustDelivery(t, svc, subs[1].OutboxID).State; got != OutboxUncertain {
			t.Fatalf("uncertain item state = %s, want %s", got, OutboxUncertain)
		}
		if got := mustDelivery(t, svc, subs[2].OutboxID).State; got != OutboxNotDispatched {
			t.Fatalf("untried item state = %s, want %s", got, OutboxNotDispatched)
		}
	})

	t.Run("transport_bound_timeout_preserves_dispatched_uncertain_and_untried", func(t *testing.T) {
		c := newBoundClock(messagingTestTime, testTextBound)
		st := openMessagingTestStore(t, c.Now())
		seedDispatchDevice(t, st, "device-r8-to", c.Now())
		id := "identity-r8-to"
		seedDispatchIdentity(t, st, id, "+15553334444", c.Now())

		mA := mustProjectDispatchMessage(t, st, c, sqlite.Message{
			MessageID: "m-r8-to-a", ConversationID: "conversation-1", AccountID: "account-1",
			RemoteMessageID: "remote-r8-to-a", SenderIdentityID: &id,
			Direction: sqlite.MessageDirectionIncoming, Body: "a", State: sqlite.MessageStateActive,
			OccurredAtMS: c.Now().Add(-3 * time.Minute).UnixMilli(),
		})
		mB := mustProjectDispatchMessage(t, st, c, sqlite.Message{
			MessageID: "m-r8-to-b", ConversationID: "conversation-1", AccountID: "account-1",
			RemoteMessageID: "remote-r8-to-b", SenderIdentityID: &id,
			Direction: sqlite.MessageDirectionIncoming, Body: "b", State: sqlite.MessageStateActive,
			OccurredAtMS: c.Now().Add(-2 * time.Minute).UnixMilli(),
		})
		mC := mustProjectDispatchMessage(t, st, c, sqlite.Message{
			MessageID: "m-r8-to-c", ConversationID: "conversation-1", AccountID: "account-1",
			RemoteMessageID: "remote-r8-to-c", SenderIdentityID: &id,
			Direction: sqlite.MessageDirectionIncoming, Body: "c", State: sqlite.MessageStateActive,
			OccurredAtMS: c.Now().Add(-1 * time.Minute).UnixMilli(),
		})

		hung := newGate()
		hung.onEnter = func() {
			c.Advance(defaultTransportCallTimeout + time.Second)
			c.expire()
		}
		t.Cleanup(hung.open)

		reg := newScriptedRegistry("r8-to", &scriptedTextSender{})
		reg.setReadReceiptSender(funcReadReceiptSender{
			fn: func(ctx context.Context, _ bridge.ReadReceiptRequest) error {
				progress := bridge.ReadReceiptProgressFromContext(ctx)
				progress.BeginBatch([]string{"remote-r8-to-a"})
				progress.FinishBatchDispatched()
				progress.BeginBatch([]string{"remote-r8-to-b"})
				hung.block()
				return nil
			},
		})
		reg.setAvailable(true)
		svc := withTestTransportBounds(newMessagingTestService(t, st, reg, c))

		subs, err := svc.MarkReadBatch(context.Background(), MarkReadBatchCommand{
			CommonCommand:    testCommonCommand("r8-to"),
			DeviceID:         "device-r8-to",
			TargetMessageIDs: []string{mA.MessageID, mB.MessageID, mC.MessageID},
			ReadAt:           c.Now(),
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := dispatchWithin(t, svc, context.Background(), 10, 5*time.Second); err != nil {
			t.Fatal(err)
		}
		if got := mustDelivery(t, svc, subs[0].OutboxID).State; got != OutboxConfirmed {
			t.Fatalf("dispatched item state = %s, want %s", got, OutboxConfirmed)
		}
		if got := mustDelivery(t, svc, subs[1].OutboxID).State; got != OutboxUncertain {
			t.Fatalf("hung in-flight item state = %s, want %s", got, OutboxUncertain)
		}
		if got := mustDelivery(t, svc, subs[2].OutboxID).State; got != OutboxNotDispatched {
			t.Fatalf("untried item state = %s, want %s", got, OutboxNotDispatched)
		}
		hung.open()
		waitForStillRunning(t, svc, 0)
	})

	t.Run("timeout_before_first_batch_with_tracking_leaves_all_not_dispatched", func(t *testing.T) {
		for _, targetCount := range []int{1, 3} {
			c := newBoundClock(messagingTestTime, testTextBound)
			st := openMessagingTestStore(t, c.Now())
			seedDispatchDevice(t, st, "device-r9-pre", c.Now())
			id := "identity-r9-pre"
			seedDispatchIdentity(t, st, id, "+15553334444", c.Now())

			targetIDs := make([]string, 0, targetCount)
			for i := 0; i < targetCount; i++ {
				suffix := string(rune('a' + i))
				m := mustProjectDispatchMessage(t, st, c, sqlite.Message{
					MessageID: "m-r9-pre-" + suffix, ConversationID: "conversation-1", AccountID: "account-1",
					RemoteMessageID: "remote-r9-pre-" + suffix, SenderIdentityID: &id,
					Direction: sqlite.MessageDirectionIncoming, Body: suffix, State: sqlite.MessageStateActive,
					OccurredAtMS: c.Now().Add(-time.Duration(targetCount-i) * time.Minute).UnixMilli(),
				})
				targetIDs = append(targetIDs, m.MessageID)
			}

			hung := newGate()
			hung.onEnter = func() {
				c.Advance(defaultTransportCallTimeout + time.Second)
				c.expire()
			}
			t.Cleanup(hung.open)

			var calls atomic.Int32
			reg := newScriptedRegistry("r9-pre", &scriptedTextSender{})
			reg.setReadReceiptSender(funcReadReceiptSender{
				fn: func(ctx context.Context, _ bridge.ReadReceiptRequest) error {
					if calls.Add(1) == 1 {
						progress := bridge.ReadReceiptProgressFromContext(ctx)
						if !progress.BeginTracking() {
							return errors.New("unexpectedly sealed")
						}
						// Simulate timeout during pre-batch contact resolution (0 BeginBatch calls).
						hung.block()
						return nil
					}
					return nil
				},
			})
			reg.setAvailable(true)
			svc := withTestTransportBounds(newMessagingTestService(t, st, reg, c))

			subs, err := svc.MarkReadBatch(context.Background(), MarkReadBatchCommand{
				CommonCommand:    testCommonCommand("r9-pre-" + string(rune('0'+targetCount))),
				DeviceID:         "device-r9-pre",
				TargetMessageIDs: targetIDs,
				ReadAt:           c.Now(),
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := dispatchWithin(t, svc, context.Background(), 10, 5*time.Second); err != nil {
				t.Fatal(err)
			}
			for i, sub := range subs {
				if got := mustDelivery(t, svc, sub.OutboxID).State; got != OutboxNotDispatched {
					t.Fatalf("count=%d item[%d] state = %s, want %s", targetCount, i, got, OutboxNotDispatched)
				}
			}
			hung.open()
			waitForStillRunning(t, svc, 0)

			// Advance past retry backoff and verify every item dispatches and confirms cleanly.
			c.Advance(2 * time.Minute)
			if _, err := dispatchWithin(t, svc, context.Background(), 10, 5*time.Second); err != nil {
				t.Fatal(err)
			}
			for i, sub := range subs {
				if got := mustDelivery(t, svc, sub.OutboxID).State; got != OutboxConfirmed {
					t.Fatalf("count=%d retried item[%d] state = %s, want %s", targetCount, i, got, OutboxConfirmed)
				}
			}
		}
	})

	t.Run("transport_bound_timeout_seals_progress_before_cancel_and_blocks_new_batch", func(t *testing.T) {
		c := newBoundClock(messagingTestTime, testTextBound)
		st := openMessagingTestStore(t, c.Now())
		seedDispatchDevice(t, st, "device-r9-seal", c.Now())
		id := "identity-r9-seal"
		seedDispatchIdentity(t, st, id, "+15553334444", c.Now())

		mA := mustProjectDispatchMessage(t, st, c, sqlite.Message{
			MessageID: "m-r9-seal-a", ConversationID: "conversation-1", AccountID: "account-1",
			RemoteMessageID: "remote-r9-seal-a", SenderIdentityID: &id,
			Direction: sqlite.MessageDirectionIncoming, Body: "a", State: sqlite.MessageStateActive,
			OccurredAtMS: c.Now().Add(-2 * time.Minute).UnixMilli(),
		})
		mB := mustProjectDispatchMessage(t, st, c, sqlite.Message{
			MessageID: "m-r9-seal-b", ConversationID: "conversation-1", AccountID: "account-1",
			RemoteMessageID: "remote-r9-seal-b", SenderIdentityID: &id,
			Direction: sqlite.MessageDirectionIncoming, Body: "b", State: sqlite.MessageStateActive,
			OccurredAtMS: c.Now().Add(-1 * time.Minute).UnixMilli(),
		})

		hung := newGate()
		hung.onEnter = func() {
			c.Advance(defaultTransportCallTimeout + time.Second)
			c.expire()
		}
		t.Cleanup(hung.open)

		var calls atomic.Int32
		bStartedAfterSeal := make(chan bool, 1)
		reg := newScriptedRegistry("r9-seal", &scriptedTextSender{})
		reg.setReadReceiptSender(funcReadReceiptSender{
			fn: func(ctx context.Context, _ bridge.ReadReceiptRequest) error {
				if calls.Add(1) == 1 {
					progress := bridge.ReadReceiptProgressFromContext(ctx)
					progress.BeginBatch([]string{"remote-r9-seal-a"})
					progress.FinishBatchDispatched()
					// Pause right before BeginBatch(B) until callTransport hits timeout & cancels ctx.
					hung.block()
					bStartedAfterSeal <- progress.BeginBatch([]string{"remote-r9-seal-b"})
					return nil
				}
				return nil
			},
		})
		reg.setAvailable(true)
		svc := withTestTransportBounds(newMessagingTestService(t, st, reg, c))

		subs, err := svc.MarkReadBatch(context.Background(), MarkReadBatchCommand{
			CommonCommand:    testCommonCommand("r9-seal"),
			DeviceID:         "device-r9-seal",
			TargetMessageIDs: []string{mA.MessageID, mB.MessageID},
			ReadAt:           c.Now(),
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := dispatchWithin(t, svc, context.Background(), 10, 5*time.Second); err != nil {
			t.Fatal(err)
		}
		if got := mustDelivery(t, svc, subs[0].OutboxID).State; got != OutboxConfirmed {
			t.Fatalf("dispatched item A state = %s, want %s", got, OutboxConfirmed)
		}
		if got := mustDelivery(t, svc, subs[1].OutboxID).State; got != OutboxNotDispatched {
			t.Fatalf("untried item B state = %s, want %s", got, OutboxNotDispatched)
		}
		hung.open()
		select {
		case started := <-bStartedAfterSeal:
			if started {
				t.Fatal("BeginBatch(B) returned true after callTransport timeout sealed progress")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for BeginBatch(B) after callTransport timeout sealed progress")
		}
		waitForStillRunning(t, svc, 0)
	})
}
