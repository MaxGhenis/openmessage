package v2wire

import (
	"context"
	"errors"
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
}
