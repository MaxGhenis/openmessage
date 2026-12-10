package v2wire

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/messaging"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
)

type editTestRegistry struct {
	caps   map[string]bridge.CapabilitySet
	sender bridge.EditSender
}

func (r editTestRegistry) Snapshot(string) (bridge.Snapshot, bool) { return bridge.Snapshot{}, false }

func (r editTestRegistry) Capabilities(accountID string) bridge.CapabilitySet {
	return r.caps[accountID]
}

func (r editTestRegistry) Acquire(ctx context.Context, accountID string, capability bridge.Capability) (*bridge.DispatchLease, error) {
	if capability != bridge.CapabilityEditMessage || !r.caps[accountID].EditMessage || r.sender == nil {
		return nil, bridge.ErrCapabilityUnavailable
	}
	return &bridge.DispatchLease{
		AccountID: accountID,
		Ctx:       ctx,
		Edit:      r.sender,
	}, nil
}

type fakeEditSender struct {
	requests []bridge.EditRequest
	err      error
}

func (f *fakeEditSender) EditMessage(_ context.Context, req bridge.EditRequest) (bridge.SendResult, error) {
	f.requests = append(f.requests, req)
	if f.err != nil {
		return bridge.SendResult{}, f.err
	}
	return bridge.SendResult{RemoteMessageID: req.Target.RemoteID, AcceptedAt: time.Now()}, nil
}

func TestEditMessageV2UpdatesMessageAndEnforcesCapabilitiesAndConstraints(t *testing.T) {
	store := openV2TestStore(t)
	sender := &fakeEditSender{}
	registry := editTestRegistry{
		caps: map[string]bridge.CapabilitySet{
			"account-whatsapp": {TextSend: true, EditMessage: true},
			"account-google":   {TextSend: true, EditMessage: false},
		},
		sender: sender,
	}

	nowMS := time.Now().UnixMilli()
	for _, acct := range []string{"account-whatsapp", "account-google"} {
		if err := store.UpsertAccount(sqlite.Account{
			AccountID: acct, BridgeKey: "test", DisplayName: acct,
			Mode: sqlite.AccountModeLive, Enabled: true, ConfigJSON: "{}",
			CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
		}); err != nil {
			t.Fatalf("UpsertAccount(%q): %v", acct, err)
		}
	}
	for _, conv := range []sqlite.Conversation{
		{
			ConversationID: "conv-wa", AccountID: "account-whatsapp",
			RemoteConversationID: "whatsapp:15551234567@s.whatsapp.net",
			Kind:                 sqlite.ConversationKindDirect, Title: "Alice",
			NotificationMode: sqlite.NotificationModeAll, MetadataJSON: "{}",
			CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
		},
		{
			ConversationID: "conv-google", AccountID: "account-google",
			RemoteConversationID: "1234",
			Kind:                 sqlite.ConversationKindDirect, Title: "Bob",
			NotificationMode: sqlite.NotificationModeAll, MetadataJSON: "{}",
			CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
		},
	} {
		if err := store.UpsertConversation(conv); err != nil {
			t.Fatalf("UpsertConversation(%q): %v", conv.ConversationID, err)
		}
	}

	replySenderIdentity := "id-peer-1"
	if err := store.UpsertIdentity(sqlite.Identity{
		IdentityID: replySenderIdentity, AccountID: "account-whatsapp",
		Kind: "e164", CanonicalValue: "+15559876543", RawValue: "+15559876543",
		DisplayName: "Bob", MetadataJSON: "{}", CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
	}); err != nil {
		t.Fatalf("UpsertIdentity(): %v", err)
	}
	replyOccurredMS := nowMS - 120_000
	projectV2TestMessage(t, store, sqlite.Message{
		MessageID: "msg-wa-parent", ConversationID: "conv-wa", AccountID: "account-whatsapp",
		RemoteMessageID: "parent-remote-1", SenderIdentityID: &replySenderIdentity,
		Direction: sqlite.MessageDirectionIncoming, Body: "parent quoted text",
		State: sqlite.MessageStateActive, OccurredAtMS: replyOccurredMS,
	})

	replyTo := "parent-remote-1"
	projectV2TestMessage(t, store, sqlite.Message{
		MessageID: "msg-wa-out", ConversationID: "conv-wa", AccountID: "account-whatsapp",
		RemoteMessageID: "wa-remote-1", Direction: sqlite.MessageDirectionOutgoing,
		Body: "original body", ReplyToRemoteID: &replyTo,
		State: sqlite.MessageStateActive, OccurredAtMS: nowMS,
	})
	projectV2TestMessage(t, store, sqlite.Message{
		MessageID: "msg-wa-in", ConversationID: "conv-wa", AccountID: "account-whatsapp",
		RemoteMessageID: "wa-remote-2", Direction: sqlite.MessageDirectionIncoming,
		Body: "incoming body", State: sqlite.MessageStateActive, OccurredAtMS: nowMS,
	})
	projectV2TestMessage(t, store, sqlite.Message{
		MessageID: "msg-google-out", ConversationID: "conv-google", AccountID: "account-google",
		RemoteMessageID: "gm-remote-1", Direction: sqlite.MessageDirectionOutgoing,
		Body: "sms body", State: sqlite.MessageStateActive, OccurredAtMS: nowMS,
	})

	deps := NativeDeps{V2: store, Registry: registry}
	res, err := EditMessageV2(context.Background(), deps, EditInput{
		ConversationID: "conv-wa",
		MessageID:      "msg-wa-out",
		Body:           "  updated body  ",
	})
	if err != nil {
		t.Fatalf("EditMessageV2() error = %v", err)
	}
	if res.Body != "updated body" || res.MessageID != "msg-wa-out" {
		t.Fatalf("result = %+v", res)
	}
	if len(sender.requests) != 1 || sender.requests[0].Target.RemoteID != "wa-remote-1" ||
		sender.requests[0].ReplyTo == nil || sender.requests[0].ReplyTo.RemoteID != "parent-remote-1" ||
		sender.requests[0].ReplyTo.AuthorID != "+15559876543" ||
		sender.requests[0].ReplyTo.Text != "parent quoted text" ||
		sender.requests[0].ReplyTo.SentAt.UnixMilli() != replyOccurredMS {
		t.Fatalf("sender requests = %+v, want full resolved ReplyTo", sender.requests)
	}

	// Scheduled message created hours ago and confirmed now must pass its confirmed timestamp as Target.SentAt.
	schedOccurredMS := nowMS - 2*60*60*1000
	schedConfirmedMS := nowMS - 60*1000
	outboxRepo, err := sqlite.NewOutboxRepository(store, func() time.Time { return time.UnixMilli(schedOccurredMS) })
	if err != nil {
		t.Fatalf("NewOutboxRepository(): %v", err)
	}
	if _, _, err := outboxRepo.EnqueueOutgoingMessage(context.Background(), sqlite.NewOutboxItem{
		OutboxID: "outbox-sched-1", AccountID: "account-whatsapp", ConversationID: "conv-wa",
		Kind: sqlite.OutboxKindText, IdempotencyKey: "req-sched-1", PayloadHash: "hash-sched-1",
		Operation: "send_text", LocalMessageID: "msg-wa-sched",
		TransportRequestID: "wa-sched-req-1", ScheduledFor: time.UnixMilli(schedConfirmedMS),
	}, sqlite.Message{
		MessageID: "msg-wa-sched", ConversationID: "conv-wa", AccountID: "account-whatsapp",
		RemoteMessageID: "wa-sched-req-1", Direction: sqlite.MessageDirectionOutgoing,
		Body: "scheduled", State: sqlite.MessageStateActive, OccurredAtMS: schedOccurredMS,
	}); err != nil {
		t.Fatalf("EnqueueOutgoingMessage(): %v", err)
	}
	outboxConfirmRepo, err := sqlite.NewOutboxRepository(store, func() time.Time { return time.UnixMilli(schedConfirmedMS) })
	if err != nil {
		t.Fatalf("NewOutboxRepository(confirm): %v", err)
	}
	leased, err := outboxConfirmRepo.LeaseDue(context.Background(), sqlite.LeaseRequest{
		Owner: "worker-1", Now: time.UnixMilli(schedConfirmedMS), Duration: time.Minute, Limit: 10,
	})
	if err != nil || len(leased) != 1 {
		t.Fatalf("LeaseDue() = (%d, %v)", len(leased), err)
	}
	if err := outboxConfirmRepo.MarkTransportCalled(context.Background(), sqlite.Attempt{
		OutboxID: leased[0].OutboxID, LeaseToken: *leased[0].LeaseToken,
		AttemptToken: "att-1", StartedAt: time.UnixMilli(schedConfirmedMS),
	}); err != nil {
		t.Fatalf("MarkTransportCalled(): %v", err)
	}
	if err := outboxConfirmRepo.Confirm(context.Background(), sqlite.Confirmation{
		OutboxID: leased[0].OutboxID, LeaseToken: *leased[0].LeaseToken,
		TransportResultID: "wa-sched-remote-1", ResultRemoteID: "wa-sched-remote-1",
	}); err != nil {
		t.Fatalf("Confirm(): %v", err)
	}
	if _, err := EditMessageV2(context.Background(), deps, EditInput{
		ConversationID: "conv-wa", MessageID: "msg-wa-sched", Body: "scheduled edited",
	}); err != nil {
		t.Fatalf("EditMessageV2(scheduled) error = %v", err)
	}
	if gotSentAt := sender.requests[len(sender.requests)-1].Target.SentAt.UnixMilli(); gotSentAt != schedConfirmedMS {
		t.Fatalf("scheduled Target.SentAt = %d, want confirmed time %d (occurred=%d)", gotSentAt, schedConfirmedMS, schedOccurredMS)
	}

	repo, err := sqlite.NewMessageRepository(store, time.Now)
	if err != nil {
		t.Fatalf("NewMessageRepository(): %v", err)
	}
	got, err := repo.GetMessage(context.Background(), "msg-wa-out")
	if err != nil {
		t.Fatalf("GetMessage(): %v", err)
	}
	if got.Body != "updated body" || got.State != sqlite.MessageStateEdited {
		t.Fatalf("stored message = %+v, want updated body and edited state", got)
	}

	if _, err := EditMessageV2(context.Background(), deps, EditInput{
		ConversationID: "conv-google", MessageID: "msg-google-out", Body: "edit sms",
	}); !errors.Is(err, ErrPlatformNotSendable) {
		t.Fatalf("google edit err = %v, want ErrPlatformNotSendable", err)
	}
	if _, err := EditMessageV2(context.Background(), deps, EditInput{
		ConversationID: "conv-wa", MessageID: "msg-wa-in", Body: "edit incoming",
	}); !errors.Is(err, ErrEditNotEditable) {
		t.Fatalf("incoming edit err = %v, want ErrEditNotEditable", err)
	}
	if _, err := EditMessageV2(context.Background(), deps, EditInput{
		ConversationID: "conv-google", MessageID: "msg-wa-out", Body: "wrong convo",
	}); !errors.Is(err, ErrEditTargetUnavailable) {
		t.Fatalf("wrong convo err = %v, want ErrEditTargetUnavailable", err)
	}
	if _, err := EditMessageV2(context.Background(), deps, EditInput{
		ConversationID: "conv-wa", MessageID: "msg-wa-out", Body: "   ",
	}); !errors.Is(err, messaging.ErrInvalidCommand) {
		t.Fatalf("empty body err = %v, want ErrInvalidCommand", err)
	}

	// Failed wire edit must leave stored Body and State untouched.
	sender.err = errors.New("transport rejected")
	if _, err := EditMessageV2(context.Background(), deps, EditInput{
		ConversationID: "conv-wa", MessageID: "msg-wa-out", Body: "should not stick",
	}); err == nil {
		t.Fatalf("EditMessageV2() expected transport error, got nil")
	}
	sender.err = nil
	afterFail, err := repo.GetMessage(context.Background(), "msg-wa-out")
	if err != nil || afterFail.Body != "updated body" || afterFail.State != sqlite.MessageStateEdited {
		t.Fatalf("stored message mutated on failed wire edit: %+v, err=%v", afterFail, err)
	}

	// OutboxQueued (unsent) message must reject edit without dispatching on wire.
	if _, _, err := outboxRepo.EnqueueOutgoingMessage(context.Background(), sqlite.NewOutboxItem{
		OutboxID: "outbox-queued-1", AccountID: "account-whatsapp", ConversationID: "conv-wa",
		Kind: sqlite.OutboxKindText, IdempotencyKey: "req-queued-1", PayloadHash: "hash-queued-1",
		Operation: "send_text", LocalMessageID: "msg-wa-queued",
		TransportRequestID: "wa-queued-req-1", ScheduledFor: time.UnixMilli(nowMS),
	}, sqlite.Message{
		MessageID: "msg-wa-queued", ConversationID: "conv-wa", AccountID: "account-whatsapp",
		RemoteMessageID: "wa-queued-req-1", Direction: sqlite.MessageDirectionOutgoing,
		Body: "queued body", State: sqlite.MessageStateActive, OccurredAtMS: nowMS,
	}); err != nil {
		t.Fatalf("EnqueueOutgoingMessage(queued): %v", err)
	}
	reqBeforeQueued := len(sender.requests)
	if _, err := EditMessageV2(context.Background(), deps, EditInput{
		ConversationID: "conv-wa", MessageID: "msg-wa-queued", Body: "edit queued",
	}); !errors.Is(err, ErrEditNotEditable) {
		t.Fatalf("queued edit err = %v, want ErrEditNotEditable", err)
	}
	if len(sender.requests) != reqBeforeQueued {
		t.Fatalf("queued edit dispatched wire request: got %d requests, want %d", len(sender.requests), reqBeforeQueued)
	}

	// Outgoing message attributed to a non-self identity must not be editable.
	nonSelfSender := "id-peer-other"
	if err := store.UpsertIdentity(sqlite.Identity{
		IdentityID: nonSelfSender, AccountID: "account-whatsapp",
		Kind: "e164", CanonicalValue: "+15550100199", RawValue: "+15550100199",
		DisplayName: "Other", IsSelf: false, MetadataJSON: "{}", CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
	}); err != nil {
		t.Fatalf("UpsertIdentity(non-self): %v", err)
	}
	projectV2TestMessage(t, store, sqlite.Message{
		MessageID: "msg-wa-nonself", ConversationID: "conv-wa", AccountID: "account-whatsapp",
		RemoteMessageID: "wa-nonself-1", SenderIdentityID: &nonSelfSender,
		Direction: sqlite.MessageDirectionOutgoing, Body: "wrong owner",
		State: sqlite.MessageStateActive, OccurredAtMS: nowMS,
	})
	if _, err := EditMessageV2(context.Background(), deps, EditInput{
		ConversationID: "conv-wa", MessageID: "msg-wa-nonself", Body: "edit attempt",
	}); !errors.Is(err, ErrEditNotEditable) {
		t.Fatalf("non-self outgoing edit err = %v, want ErrEditNotEditable", err)
	}

	// OutboxStoreFailed preserves result_remote_id as Target.RemoteID before local repair completes.
	sfOccurredMS := nowMS - 90*60*1000
	sfConfirmedMS := nowMS - 30*1000
	sfEnqueueRepo, err := sqlite.NewOutboxRepository(store, func() time.Time { return time.UnixMilli(sfOccurredMS) })
	if err != nil {
		t.Fatalf("NewOutboxRepository(sf enqueue): %v", err)
	}
	if _, _, err := sfEnqueueRepo.EnqueueOutgoingMessage(context.Background(), sqlite.NewOutboxItem{
		OutboxID: "outbox-sf-1", AccountID: "account-whatsapp", ConversationID: "conv-wa",
		Kind: sqlite.OutboxKindText, IdempotencyKey: "req-sf-1", PayloadHash: "hash-sf-1",
		Operation: "send_text", LocalMessageID: "msg-wa-storefailed",
		TransportRequestID: "wa-sf-req-provisional", ScheduledFor: time.UnixMilli(sfConfirmedMS),
	}, sqlite.Message{
		MessageID: "msg-wa-storefailed", ConversationID: "conv-wa", AccountID: "account-whatsapp",
		RemoteMessageID: "wa-sf-req-provisional", Direction: sqlite.MessageDirectionOutgoing,
		Body: "store failed before", State: sqlite.MessageStateActive, OccurredAtMS: sfOccurredMS,
	}); err != nil {
		t.Fatalf("EnqueueOutgoingMessage(store_failed): %v", err)
	}
	sfRepo, err := sqlite.NewOutboxRepository(store, func() time.Time { return time.UnixMilli(sfConfirmedMS) })
	if err != nil {
		t.Fatalf("NewOutboxRepository(sf): %v", err)
	}
	sfLeased, err := sfRepo.LeaseDue(context.Background(), sqlite.LeaseRequest{
		Owner: "worker-sf", Now: time.UnixMilli(sfConfirmedMS), Duration: time.Minute, Limit: 10,
	})
	if err != nil || len(sfLeased) != 1 || sfLeased[0].OutboxID != "outbox-sf-1" {
		t.Fatalf("LeaseDue(sf) = (%+v, %v)", sfLeased, err)
	}
	if err := sfRepo.MarkTransportCalled(context.Background(), sqlite.Attempt{
		OutboxID: sfLeased[0].OutboxID, LeaseToken: *sfLeased[0].LeaseToken,
		AttemptToken: "att-sf-1", StartedAt: time.UnixMilli(sfConfirmedMS),
	}); err != nil {
		t.Fatalf("MarkTransportCalled(sf): %v", err)
	}
	if err := sfRepo.MarkStoreFailed(context.Background(), sfLeased[0].OutboxID, *sfLeased[0].LeaseToken, "wa-sf-remote-confirmed", "projection boom"); err != nil {
		t.Fatalf("MarkStoreFailed(sf): %v", err)
	}
	if _, err := EditMessageV2(context.Background(), deps, EditInput{
		ConversationID: "conv-wa", MessageID: "msg-wa-storefailed", Body: "store failed edited",
	}); err != nil {
		t.Fatalf("EditMessageV2(store_failed) error = %v", err)
	}
	lastReq := sender.requests[len(sender.requests)-1]
	if lastReq.Target.RemoteID != "wa-sf-remote-confirmed" {
		t.Fatalf("store_failed Target.RemoteID = %q, want %q", lastReq.Target.RemoteID, "wa-sf-remote-confirmed")
	}
	// Migrated outgoing row carrying a failed legacy send status must be rejected.
	failedStatus := "OUTGOING_FAILED"
	projectV2TestMessage(t, store, sqlite.Message{
		MessageID: "msg-wa-migrated-failed", ConversationID: "conv-wa", AccountID: "account-whatsapp",
		RemoteMessageID: "wa-migrated-fail-1", Direction: sqlite.MessageDirectionOutgoing,
		Body: "failed on legacy", LegacySendStatus: &failedStatus,
		State: sqlite.MessageStateActive, OccurredAtMS: nowMS,
	})
	if _, err := EditMessageV2(context.Background(), deps, EditInput{
		ConversationID: "conv-wa", MessageID: "msg-wa-migrated-failed", Body: "retry via edit",
	}); !errors.Is(err, ErrEditNotEditable) {
		t.Fatalf("EditMessageV2(migrated failed) err = %v, want ErrEditNotEditable", err)
	}

	// Late ReconcileConfirm after MarkStoreFailed must keep SentAt at the first
	// transport confirmation time rather than reopening an expired edit window.
	laterMS := sfConfirmedMS + 30*60*1000
	laterRepo, err := sqlite.NewOutboxRepository(store, func() time.Time { return time.UnixMilli(laterMS) })
	if err != nil {
		t.Fatalf("NewOutboxRepository(later): %v", err)
	}
	if _, err := laterRepo.ReconcileConfirm(context.Background(), sqlite.ReconcileRequest{
		AccountID: "account-whatsapp", TransportRequestID: "req-wa-sf", ResultRemoteID: "wa-sf-remote-confirmed",
	}); err != nil {
		t.Fatalf("ReconcileConfirm(store_failed): %v", err)
	}
	if _, err := EditMessageV2(context.Background(), deps, EditInput{
		ConversationID: "conv-wa", MessageID: "msg-wa-storefailed", Body: "after late reconcile",
	}); err != nil {
		t.Fatalf("EditMessageV2(after late reconcile) error = %v", err)
	}
	lastReq = sender.requests[len(sender.requests)-1]
	if lastReq.Target.SentAt.UnixMilli() != sfConfirmedMS {
		t.Fatalf("post-reconcile Target.SentAt = %d, want first confirmation %d (not repair time %d)", lastReq.Target.SentAt.UnixMilli(), sfConfirmedMS, laterMS)
	}
}

type hookEditSender struct {
	mu       sync.Mutex
	requests []bridge.EditRequest
	onSend   func(bridge.EditRequest)
}

func (f *hookEditSender) EditMessage(_ context.Context, req bridge.EditRequest) (bridge.SendResult, error) {
	if f.onSend != nil {
		f.onSend(req)
	}
	f.mu.Lock()
	f.requests = append(f.requests, req)
	f.mu.Unlock()
	return bridge.SendResult{RemoteMessageID: req.Target.RemoteID, AcceptedAt: time.Now()}, nil
}

func TestEditMessageV2ConcurrencyAndFailureModes(t *testing.T) {
	store := openV2TestStore(t)
	nowMS := time.Now().UnixMilli()
	if err := store.UpsertAccount(sqlite.Account{
		AccountID: "account-whatsapp", BridgeKey: "test", DisplayName: "WA",
		Mode: sqlite.AccountModeLive, Enabled: true, ConfigJSON: "{}",
		CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
	}); err != nil {
		t.Fatalf("UpsertAccount(): %v", err)
	}
	if err := store.UpsertConversation(sqlite.Conversation{
		ConversationID: "conv-wa", AccountID: "account-whatsapp",
		RemoteConversationID: "whatsapp:15551234567@s.whatsapp.net",
		Kind:                 sqlite.ConversationKindDirect, Title: "Alice",
		NotificationMode: sqlite.NotificationModeAll, MetadataJSON: "{}",
		CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
	}); err != nil {
		t.Fatalf("UpsertConversation(): %v", err)
	}
	projectV2TestMessage(t, store, sqlite.Message{
		MessageID: "msg-cancel", ConversationID: "conv-wa", AccountID: "account-whatsapp",
		RemoteMessageID: "wa-cancel-1", Direction: sqlite.MessageDirectionOutgoing,
		Body: "before cancel", State: sqlite.MessageStateActive, OccurredAtMS: nowMS,
	})
	projectV2TestMessage(t, store, sqlite.Message{
		MessageID: "msg-delete", ConversationID: "conv-wa", AccountID: "account-whatsapp",
		RemoteMessageID: "wa-delete-1", Direction: sqlite.MessageDirectionOutgoing,
		Body: "before delete", State: sqlite.MessageStateActive, OccurredAtMS: nowMS,
	})
	projectV2TestMessage(t, store, sqlite.Message{
		MessageID: "msg-race", ConversationID: "conv-wa", AccountID: "account-whatsapp",
		RemoteMessageID: "wa-race-1", Direction: sqlite.MessageDirectionOutgoing,
		Body: "before race", State: sqlite.MessageStateActive, OccurredAtMS: nowMS,
	})

	repo, err := sqlite.NewMessageRepository(store, time.Now)
	if err != nil {
		t.Fatalf("NewMessageRepository(): %v", err)
	}

	t.Run("caller ctx cancel after transport dispatch persists local edit", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		sender := &hookEditSender{
			onSend: func(bridge.EditRequest) { cancel() },
		}
		deps := NativeDeps{
			V2: store,
			Registry: editTestRegistry{
				caps:   map[string]bridge.CapabilitySet{"account-whatsapp": {TextSend: true, EditMessage: true}},
				sender: sender,
			},
		}
		if _, err := EditMessageV2(ctx, deps, EditInput{
			ConversationID: "conv-wa", MessageID: "msg-cancel", Body: "after cancel",
		}); err != nil {
			t.Fatalf("EditMessageV2() after post-send cancel err = %v, want nil", err)
		}
		got, err := repo.GetMessage(context.Background(), "msg-cancel")
		if err != nil || got.Body != "after cancel" || got.State != sqlite.MessageStateEdited {
			t.Fatalf("stored message = %+v, err=%v; want after cancel / edited", got, err)
		}
	})

	t.Run("delete during transport edit cannot resurrect deleted message", func(t *testing.T) {
		if _, err := repo.AppendInbox(context.Background(), sqlite.InboxRecord{
			InboxID: "inbox-del-1", AccountID: "account-whatsapp",
			Generation: 1, DedupeKey: "del-1", Codec: "test.frame", CodecVersion: 1,
			Payload: []byte("del"), ReceivedAtMS: nowMS + 1,
		}); err != nil {
			t.Fatalf("AppendInbox(): %v", err)
		}
		sender := &hookEditSender{
			onSend: func(bridge.EditRequest) {
				if _, err := repo.ApplyMessageMutation(
					context.Background(), "account-whatsapp", "conv-wa", "wa-delete-1", "delete", "", "inbox-del-1",
				); err != nil {
					t.Errorf("ApplyMessageMutation(delete): %v", err)
				}
			},
		}
		deps := NativeDeps{
			V2: store,
			Registry: editTestRegistry{
				caps:   map[string]bridge.CapabilitySet{"account-whatsapp": {TextSend: true, EditMessage: true}},
				sender: sender,
			},
		}
		if _, err := EditMessageV2(context.Background(), deps, EditInput{
			ConversationID: "conv-wa", MessageID: "msg-delete", Body: "should not resurrect",
		}); !errors.Is(err, ErrEditNotEditable) {
			t.Fatalf("EditMessageV2(deleted mid-flight) err = %v, want ErrEditNotEditable", err)
		}
		got, err := repo.GetMessage(context.Background(), "msg-delete")
		if err != nil || got.State != sqlite.MessageStateDeleted {
			t.Fatalf("stored message after concurrent delete = %+v, err=%v; want deleted", got, err)
		}
	})

	t.Run("concurrent double edit keeps wire and DB order aligned", func(t *testing.T) {
		g2ErrCh := make(chan error, 1)
		var g2Once sync.Once
		var sender *hookEditSender
		deps := NativeDeps{V2: store}
		sender = &hookEditSender{
			onSend: func(req bridge.EditRequest) {
				if req.Body == "edit A" {
					g2Once.Do(func() {
						go func() {
							_, err := EditMessageV2(context.Background(), deps, EditInput{
								ConversationID: "conv-wa", MessageID: "msg-race", Body: "edit B",
							})
							g2ErrCh <- err
						}()
						// Give goroutine 2 time to hit EditMessageV2 while edit A is mid-flight.
						time.Sleep(25 * time.Millisecond)
					})
				}
			},
		}
		deps.Registry = editTestRegistry{
			caps:   map[string]bridge.CapabilitySet{"account-whatsapp": {TextSend: true, EditMessage: true}},
			sender: sender,
		}

		if _, err := EditMessageV2(context.Background(), deps, EditInput{
			ConversationID: "conv-wa", MessageID: "msg-race", Body: "edit A",
		}); err != nil {
			t.Fatalf("EditMessageV2(A): %v", err)
		}
		if err := <-g2ErrCh; err != nil {
			t.Fatalf("EditMessageV2(B): %v", err)
		}

		sender.mu.Lock()
		lastWire := sender.requests[len(sender.requests)-1].Body
		sender.mu.Unlock()
		got, err := repo.GetMessage(context.Background(), "msg-race")
		if err != nil {
			t.Fatalf("GetMessage(): %v", err)
		}
		if got.Body != lastWire {
			t.Fatalf("DB body = %q diverged from last wire edit %q", got.Body, lastWire)
		}
	})

	t.Run("concurrent phone edit during transport dispatch triggers ErrEditConflict", func(t *testing.T) {
		projectV2TestMessage(t, store, sqlite.Message{
			MessageID: "msg-cas", ConversationID: "conv-wa", AccountID: "account-whatsapp",
			RemoteMessageID: "wa-cas-1", Direction: sqlite.MessageDirectionOutgoing,
			Body: "initial body", State: sqlite.MessageStateActive, OccurredAtMS: nowMS,
		})
		if _, err := repo.AppendInbox(context.Background(), sqlite.InboxRecord{
			InboxID: "inbox-phone-edit", AccountID: "account-whatsapp",
			Generation: 1, DedupeKey: "phone-edit-1", Codec: "test.frame", CodecVersion: 1,
			Payload: []byte("edit"), ReceivedAtMS: nowMS + 1,
		}); err != nil {
			t.Fatalf("AppendInbox(phone edit): %v", err)
		}
		sender := &hookEditSender{
			onSend: func(bridge.EditRequest) {
				if _, err := repo.ApplyMessageMutation(
					context.Background(), "account-whatsapp", "conv-wa", "wa-cas-1", "edit", "phone edit", "inbox-phone-edit",
				); err != nil {
					t.Errorf("ApplyMessageMutation(phone edit): %v", err)
				}
			},
		}
		deps := NativeDeps{
			V2: store,
			Registry: editTestRegistry{
				caps:   map[string]bridge.CapabilitySet{"account-whatsapp": {TextSend: true, EditMessage: true}},
				sender: sender,
			},
		}
		if _, err := EditMessageV2(context.Background(), deps, EditInput{
			ConversationID: "conv-wa", MessageID: "msg-cas", Body: "laptop edit",
		}); !errors.Is(err, ErrEditConflict) {
			t.Fatalf("EditMessageV2(concurrent phone edit) err = %v, want ErrEditConflict", err)
		}
		got, err := repo.GetMessage(context.Background(), "msg-cas")
		if err != nil || got.Body != "phone edit" || got.State != sqlite.MessageStateEdited {
			t.Fatalf("stored message after conflict = %+v, err=%v; want \"phone edit\"", got, err)
		}
	})

	t.Run("signal edit falls back without quote when reply target matches no stored message", func(t *testing.T) {
		store := openV2TestStore(t)
		nowMS := time.Now().UnixMilli()
		if err := store.UpsertAccount(sqlite.Account{
			AccountID:   "account-signal",
			BridgeKey:   "signal",
			DisplayName: "Signal",
			Mode:        sqlite.AccountModeLive,
			Enabled:     true,
			ConfigJSON:  "{}",
			CreatedAtMS: nowMS,
			UpdatedAtMS: nowMS,
		}); err != nil {
			t.Fatalf("UpsertAccount(): %v", err)
		}
		if err := store.UpsertConversation(sqlite.Conversation{
			ConversationID:       "conv-sig-group",
			AccountID:            "account-signal",
			RemoteConversationID: "signal-group:crew",
			Kind:                 sqlite.ConversationKindGroup,
			Title:                "Crew",
			NotificationMode:     sqlite.NotificationModeAll,
			MetadataJSON:         "{}",
			CreatedAtMS:          nowMS,
			UpdatedAtMS:          nowMS,
		}); err != nil {
			t.Fatalf("UpsertConversation(): %v", err)
		}
		missingQuoteID := "sig-missing-aci-or-e164-hash"
		projectV2TestMessage(t, store, sqlite.Message{
			MessageID:       "msg-sig-reply",
			ConversationID:  "conv-sig-group",
			AccountID:       "account-signal",
			RemoteMessageID: "1700000000900",
			Direction:       sqlite.MessageDirectionOutgoing,
			Body:            "before",
			ReplyToRemoteID: &missingQuoteID,
			State:           sqlite.MessageStateActive,
			OccurredAtMS:    nowMS,
		})

		var requests []bridge.EditRequest
		sender := &hookEditSender{
			onSend: func(req bridge.EditRequest) {
				requests = append(requests, req)
			},
		}
		// Return signal_edit_reply_target_missing on the first call (with ReplyTo)
		// and succeed on the second call (without ReplyTo).
		adapter := &conditionalMissingQuoteEditSender{inner: sender}
		deps := NativeDeps{
			V2: store,
			Registry: editTestRegistry{
				caps:   map[string]bridge.CapabilitySet{"account-signal": {TextSend: true, EditMessage: true}},
				sender: adapter,
			},
		}
		res, err := EditMessageV2(context.Background(), deps, EditInput{
			ConversationID: "conv-sig-group",
			MessageID:      "msg-sig-reply",
			Body:           "after",
		})
		if err != nil {
			t.Fatalf("EditMessageV2(missing quote fallback) error = %v", err)
		}
		if res.Body != "after" || len(requests) != 2 || requests[0].ReplyTo == nil || requests[1].ReplyTo != nil {
			t.Fatalf("requests = %+v, want 2 calls (with ReplyTo then nil ReplyTo)", requests)
		}
	})

	t.Run("signal edit does not retry without quote when dispatch is ambiguous", func(t *testing.T) {
		store := openV2TestStore(t)
		nowMS := time.Now().UnixMilli()
		if err := store.UpsertAccount(sqlite.Account{
			AccountID:   "account-signal",
			BridgeKey:   "signal",
			DisplayName: "Signal",
			Mode:        sqlite.AccountModeLive,
			Enabled:     true,
			ConfigJSON:  "{}",
			CreatedAtMS: nowMS,
			UpdatedAtMS: nowMS,
		}); err != nil {
			t.Fatalf("UpsertAccount(): %v", err)
		}
		if err := store.UpsertConversation(sqlite.Conversation{
			ConversationID:       "conv-sig-group",
			AccountID:            "account-signal",
			RemoteConversationID: "signal-group:crew",
			Kind:                 sqlite.ConversationKindGroup,
			Title:                "Crew",
			NotificationMode:     sqlite.NotificationModeAll,
			MetadataJSON:         "{}",
			CreatedAtMS:          nowMS,
			UpdatedAtMS:          nowMS,
		}); err != nil {
			t.Fatalf("UpsertConversation(): %v", err)
		}
		missingQuoteID := "sig-missing-aci-or-e164-hash"
		projectV2TestMessage(t, store, sqlite.Message{
			MessageID:       "msg-sig-reply-ambig",
			ConversationID:  "conv-sig-group",
			AccountID:       "account-signal",
			RemoteMessageID: "1700000000901",
			Direction:       sqlite.MessageDirectionOutgoing,
			Body:            "before",
			ReplyToRemoteID: &missingQuoteID,
			State:           sqlite.MessageStateActive,
			OccurredAtMS:    nowMS,
		})

		var requests []bridge.EditRequest
		sender := &hookEditSender{
			onSend: func(req bridge.EditRequest) {
				requests = append(requests, req)
			},
		}
		adapter := &conditionalMissingQuoteEditSender{
			inner:    sender,
			dispatch: bridge.DispatchUncertain,
		}
		deps := NativeDeps{
			V2: store,
			Registry: editTestRegistry{
				caps:   map[string]bridge.CapabilitySet{"account-signal": {TextSend: true, EditMessage: true}},
				sender: adapter,
			},
		}
		_, err := EditMessageV2(context.Background(), deps, EditInput{
			ConversationID: "conv-sig-group",
			MessageID:      "msg-sig-reply-ambig",
			Body:           "after",
		})
		if err == nil {
			t.Fatal("EditMessageV2(ambiguous dispatch) succeeded, want error")
		}
		if len(requests) != 1 || requests[0].ReplyTo == nil {
			t.Fatalf("requests = %+v, want 1 call with ReplyTo", requests)
		}
	})
}

type conditionalMissingQuoteEditSender struct {
	inner    *hookEditSender
	dispatch bridge.DispatchCertainty
}

func (c *conditionalMissingQuoteEditSender) EditMessage(ctx context.Context, req bridge.EditRequest) (bridge.SendResult, error) {
	if c.inner.onSend != nil {
		c.inner.onSend(req)
	}
	if req.ReplyTo != nil {
		dispatch := c.dispatch
		if dispatch == "" {
			dispatch = bridge.DispatchNotCalled
		}
		return bridge.SendResult{}, bridge.OpError{
			Class:       bridge.FailureUnsupported,
			Operation:   "edit_message",
			Fingerprint: "signal_edit_reply_target_missing",
			Dispatch:    dispatch,
			Cause:       errors.New("signal reply target not found"),
		}
	}
	return bridge.SendResult{RemoteMessageID: req.Target.RemoteID}, nil
}
