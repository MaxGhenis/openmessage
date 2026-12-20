package messaging

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
)

func TestSubmissionsRejectDisplacedRemoteConversationFast(t *testing.T) {
	now := time.UnixMilli(1700000000000)
	clock := &manualClock{now: now}
	store := openMessagingTestStore(t, now)
	seedMessagingDevice(t, store, "device-1", "account-1", now)
	seedMessagingMessage(t, store, clock, sqlite.Message{
		MessageID:       "msg-1",
		ConversationID:  "conversation-1",
		AccountID:       "account-1",
		RemoteMessageID: "remote-msg-1",
		Direction:       sqlite.MessageDirectionIncoming,
		Body:            "hi",
		State:           sqlite.MessageStateActive,
		OccurredAtMS:    now.UnixMilli(),
	})

	if _, err := store.DisplaceConversationRemoteID("account-1", "remote-conversation", now.UnixMilli()); err != nil {
		t.Fatalf("DisplaceConversationRemoteID(): %v", err)
	}

	registry := &scriptedRegistry{
		platform:             bridge.PlatformGoogle,
		sender:               &scriptedTextSender{},
		media:                &scriptedMediaSender{},
		reaction:             &scriptedReactionSender{},
		readReceipt:          &scriptedReadReceiptSender{},
		mediaSendDeclared:    true,
		reactionsDeclared:    true,
		readReceiptsDeclared: true,
		available:            true,
	}
	service := newMessagingTestService(t, store, registry, clock)

	if _, err := service.SendText(context.Background(), SendTextCommand{
		CommonCommand: testCommonCommand("disp-text"),
		Body:          "hello",
	}); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("SendText() err = %v, want ErrInvalidState", err)
	}

	if _, err := service.SendMedia(context.Background(), SendMediaCommand{
		CommonCommand: testCommonCommand("disp-media"),
		Content:       bytes.NewReader([]byte("img")),
		MIME:          "image/png",
		Filename:      "a.png",
	}); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("SendMedia() err = %v, want ErrInvalidState", err)
	}

	if _, err := service.SendReaction(context.Background(), SendReactionCommand{
		CommonCommand:   testCommonCommand("disp-react"),
		TargetMessageID: "msg-1",
		Emoji:           "👍",
	}); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("SendReaction() err = %v, want ErrInvalidState", err)
	}

	if _, err := service.MarkRead(context.Background(), MarkReadCommand{
		CommonCommand:     testCommonCommand("disp-read"),
		DeviceID:          "device-1",
		LastReadMessageID: "msg-1",
	}); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("MarkRead() err = %v, want ErrInvalidState", err)
	}

	pending, err := service.ListPending(context.Background(), ListPendingQuery{Limit: 10})
	if err != nil {
		t.Fatalf("ListPending(): %v", err)
	}
	if len(pending) != 0 {
		t.Fatalf("expected 0 outbox rows enqueued for displaced conversation, got %+v", pending)
	}
}

func TestDispatchRejectsPreCallWhenConversationDisplacedAfterEnqueue(t *testing.T) {
	now := time.UnixMilli(1700000000000)
	clock := &manualClock{now: now}
	store := openMessagingTestStore(t, now)
	seedMessagingDevice(t, store, "device-1", "account-1", now)
	seedMessagingMessage(t, store, clock, sqlite.Message{
		MessageID:       "msg-1",
		ConversationID:  "conversation-1",
		AccountID:       "account-1",
		RemoteMessageID: "remote-msg-1",
		Direction:       sqlite.MessageDirectionIncoming,
		Body:            "hi",
		State:           sqlite.MessageStateActive,
		OccurredAtMS:    now.UnixMilli(),
	})

	textSender := &scriptedTextSender{}
	mediaSender := &scriptedMediaSender{}
	reactionSender := &scriptedReactionSender{}
	readSender := &scriptedReadReceiptSender{}
	registry := &scriptedRegistry{
		platform:             bridge.PlatformGoogle,
		sender:               textSender,
		media:                mediaSender,
		reaction:             reactionSender,
		readReceipt:          readSender,
		mediaSendDeclared:    true,
		reactionsDeclared:    true,
		readReceiptsDeclared: true,
		available:            true,
	}
	service := newMessagingTestService(t, store, registry, clock)

	// Enqueue all four outbox kinds while the conversation still has a live remote ID.
	textSub := mustSendText(t, service, SendTextCommand{
		CommonCommand: testCommonCommand("queued-text"),
		Body:          "hello",
	})
	mediaSub := mustSendMedia(t, service, SendMediaCommand{
		CommonCommand: testCommonCommand("queued-media"),
		Content:       bytes.NewReader([]byte("bytes")),
		MIME:          "image/jpeg",
		Filename:      "photo.jpg",
	})
	reactSub := mustSendReaction(t, service, SendReactionCommand{
		CommonCommand:   testCommonCommand("queued-react"),
		TargetMessageID: "msg-1",
		Emoji:           "❤️",
	})
	readSub, err := service.MarkRead(context.Background(), MarkReadCommand{
		CommonCommand:     testCommonCommand("queued-read"),
		DeviceID:          "device-1",
		LastReadMessageID: "msg-1",
	})
	if err != nil {
		t.Fatalf("MarkRead(): %v", err)
	}

	// Displace the conversation binding before dispatch runs.
	if _, err := store.DisplaceConversationRemoteID("account-1", "remote-conversation", now.UnixMilli()+1000); err != nil {
		t.Fatalf("DisplaceConversationRemoteID(): %v", err)
	}

	if _, err := service.DispatchDue(context.Background(), 10); err != nil {
		t.Fatalf("DispatchDue(): %v", err)
	}

	for _, id := range []string{textSub.OutboxID, mediaSub.OutboxID, reactSub.OutboxID, readSub.OutboxID} {
		delivery, err := service.Get(context.Background(), id)
		if err != nil {
			t.Fatalf("Get(%q): %v", id, err)
		}
		if delivery.State != OutboxRejected {
			t.Fatalf("outbox %q state = %q, want %q", id, delivery.State, OutboxRejected)
		}
		if delivery.ErrorClass != string(bridge.FailureRecipientMismatch) || delivery.ErrorCode != "displaced_remote_conversation" {
			t.Fatalf("outbox %q error = (%q, %q), want (%q, displaced_remote_conversation)",
				id, delivery.ErrorClass, delivery.ErrorCode, bridge.FailureRecipientMismatch)
		}
	}

	if len(textSender.requests) != 0 || len(mediaSender.requests) != 0 || len(reactionSender.requests) != 0 || len(readSender.requests) != 0 {
		t.Fatalf("expected 0 transport calls for displaced conversation, got text=%d media=%d react=%d read=%d",
			len(textSender.requests), len(mediaSender.requests), len(reactionSender.requests), len(readSender.requests))
	}

	// SendAgain on the rejected item must also fail fast while still displaced.
	if _, err := service.SendAgain(context.Background(), textSub.OutboxID, "resend-while-displaced"); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("SendAgain() while displaced err = %v, want ErrInvalidState", err)
	}

	// Verify once rebound back to a live ID, SendAgain succeeds.
	if err := store.ReassignConversationRemoteID("account-1", "2655", "conversation-1", now.UnixMilli()+2000); err != nil {
		t.Fatalf("ReassignConversationRemoteID(): %v", err)
	}
	if _, err := service.SendAgain(context.Background(), textSub.OutboxID, "resend-after-rebind"); err != nil {
		t.Fatalf("SendAgain() after rebind: %v", err)
	}
}

type hookReader struct {
	r      io.Reader
	onRead func()
	fired  bool
}

func (h *hookReader) Read(p []byte) (int, error) {
	if !h.fired && h.onRead != nil {
		h.fired = true
		h.onRead()
	}
	return h.r.Read(p)
}

func TestIdempotentRetriesSurviveDisplacementWhileNewInsertsRejectAtomically(t *testing.T) {
	now := time.UnixMilli(1700000000000)
	clock := &manualClock{now: now}
	store := openMessagingTestStore(t, now)
	seedMessagingDevice(t, store, "device-1", "account-1", now)
	seedMessagingMessage(t, store, clock, sqlite.Message{
		MessageID:       "msg-1",
		ConversationID:  "conversation-1",
		AccountID:       "account-1",
		RemoteMessageID: "remote-msg-1",
		Direction:       sqlite.MessageDirectionIncoming,
		Body:            "hi",
		State:           sqlite.MessageStateActive,
		OccurredAtMS:    now.UnixMilli(),
	})

	registry := &scriptedRegistry{
		platform:             bridge.PlatformGoogle,
		sender:               &scriptedTextSender{},
		media:                &scriptedMediaSender{},
		reaction:             &scriptedReactionSender{},
		readReceipt:          &scriptedReadReceiptSender{},
		mediaSendDeclared:    true,
		reactionsDeclared:    true,
		readReceiptsDeclared: true,
		available:            true,
	}
	service := newMessagingTestService(t, store, registry, clock)

	// Commit all four kinds while live.
	textSub := mustSendText(t, service, SendTextCommand{
		CommonCommand: testCommonCommand("replay-text"),
		Body:          "hello",
	})
	mediaSub := mustSendMedia(t, service, SendMediaCommand{
		CommonCommand: testCommonCommand("replay-media"),
		Content:       bytes.NewReader([]byte("img-bytes")),
		MIME:          "image/png",
		Filename:      "a.png",
	})
	reactSub := mustSendReaction(t, service, SendReactionCommand{
		CommonCommand:   testCommonCommand("replay-react"),
		TargetMessageID: "msg-1",
		Emoji:           "👍",
	})
	readSub, err := service.MarkRead(context.Background(), MarkReadCommand{
		CommonCommand:     testCommonCommand("replay-read"),
		DeviceID:          "device-1",
		LastReadMessageID: "msg-1",
	})
	if err != nil {
		t.Fatalf("MarkRead(): %v", err)
	}

	// Displace the conversation AFTER those submissions committed.
	if _, err := store.DisplaceConversationRemoteID("account-1", "remote-conversation", now.UnixMilli()+1000); err != nil {
		t.Fatalf("DisplaceConversationRemoteID(): %v", err)
	}

	// Replaying the same keys after displacement must return the original IDs.
	textReplay, err := service.SendText(context.Background(), SendTextCommand{
		CommonCommand: testCommonCommand("replay-text"),
		Body:          "hello",
	})
	if err != nil || !textReplay.Deduplicated || textReplay.OutboxID != textSub.OutboxID {
		t.Fatalf("SendText replay = (%+v, %v), want deduplicated %q", textReplay, err, textSub.OutboxID)
	}
	mediaReplay, err := service.SendMedia(context.Background(), SendMediaCommand{
		CommonCommand: testCommonCommand("replay-media"),
		Content:       bytes.NewReader([]byte("img-bytes")),
		MIME:          "image/png",
		Filename:      "a.png",
	})
	if err != nil || !mediaReplay.Deduplicated || mediaReplay.OutboxID != mediaSub.OutboxID {
		t.Fatalf("SendMedia replay = (%+v, %v), want deduplicated %q", mediaReplay, err, mediaSub.OutboxID)
	}
	reactReplay, err := service.SendReaction(context.Background(), SendReactionCommand{
		CommonCommand:   testCommonCommand("replay-react"),
		TargetMessageID: "msg-1",
		Emoji:           "👍",
	})
	if err != nil || !reactReplay.Deduplicated || reactReplay.OutboxID != reactSub.OutboxID {
		t.Fatalf("SendReaction replay = (%+v, %v), want deduplicated %q", reactReplay, err, reactSub.OutboxID)
	}
	readReplay, err := service.MarkRead(context.Background(), MarkReadCommand{
		CommonCommand:     testCommonCommand("replay-read"),
		DeviceID:          "device-1",
		LastReadMessageID: "msg-1",
	})
	if err != nil || !readReplay.Deduplicated || readReplay.OutboxID != readSub.OutboxID {
		t.Fatalf("MarkRead replay = (%+v, %v), want deduplicated %q", readReplay, err, readSub.OutboxID)
	}

	// Conflicting payload on an existing key still surfaces ErrIdempotencyConflict.
	if _, err := service.SendText(context.Background(), SendTextCommand{
		CommonCommand: testCommonCommand("replay-text"),
		Body:          "different body",
	}); !errors.Is(err, sqlite.ErrIdempotencyConflict) {
		t.Fatalf("SendText conflicting replay err = %v, want ErrIdempotencyConflict", err)
	}

	// Brand-new key still rejects atomically with ErrInvalidState.
	if _, err := service.SendText(context.Background(), SendTextCommand{
		CommonCommand: testCommonCommand("new-after-displacement"),
		Body:          "new",
	}); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("SendText new key after displacement err = %v, want ErrInvalidState", err)
	}

	// Rebind live, then race displacement mid-stream during SendMedia's blob Put.
	if err := store.ReassignConversationRemoteID("account-1", "2655", "conversation-1", now.UnixMilli()+2000); err != nil {
		t.Fatalf("ReassignConversationRemoteID(): %v", err)
	}
	racedReader := &hookReader{
		r: bytes.NewReader([]byte("streaming-attachment")),
		onRead: func() {
			if _, err := store.DisplaceConversationRemoteID("account-1", "2655", now.UnixMilli()+3000); err != nil {
				t.Errorf("DisplaceConversationRemoteID(mid-stream): %v", err)
			}
		},
	}
	if _, err := service.SendMedia(context.Background(), SendMediaCommand{
		CommonCommand: testCommonCommand("raced-media"),
		Content:       racedReader,
		MIME:          "image/jpeg",
		Filename:      "race.jpg",
	}); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("SendMedia raced with displacement err = %v, want ErrInvalidState", err)
	}
	pending, err := service.ListPending(context.Background(), ListPendingQuery{Limit: 20})
	if err != nil {
		t.Fatalf("ListPending(): %v", err)
	}
	if len(pending) != 4 {
		t.Fatalf("pending count = %d, want only the 4 original pre-displacement items", len(pending))
	}
}

func TestDisplacedReactionToScheduledSendRejectsImmediatelyInsteadOfDeferring(t *testing.T) {
	now := time.UnixMilli(1700000000000)
	clock := &manualClock{now: now}
	store := openMessagingTestStore(t, now)

	reactionSender := &scriptedReactionSender{}
	registry := &scriptedRegistry{
		platform:          bridge.PlatformGoogle,
		sender:            &scriptedTextSender{},
		reaction:          reactionSender,
		reactionsDeclared: true,
		available:         true,
	}
	service := newMessagingTestService(t, store, registry, clock)

	// Schedule an outgoing message days in the future, then queue a due reaction on it.
	scheduledCmd := testCommonCommand("future-send")
	scheduledCmd.NotBefore = now.Add(48 * time.Hour)
	sendSub := mustSendText(t, service, SendTextCommand{
		CommonCommand: scheduledCmd,
		Body:          "scheduled for later",
	})
	reactSub := mustSendReaction(t, service, SendReactionCommand{
		CommonCommand:   testCommonCommand("due-react-on-future"),
		TargetMessageID: sendSub.LocalMessageID,
		Emoji:           "🎉",
	})

	// Displace the conversation before dispatch runs.
	if _, err := store.DisplaceConversationRemoteID("account-1", "remote-conversation", now.UnixMilli()+1000); err != nil {
		t.Fatalf("DisplaceConversationRemoteID(): %v", err)
	}

	if processed, err := service.DispatchDue(context.Background(), 10); err != nil || processed != 1 {
		t.Fatalf("DispatchDue() = (%d, %v), want (1, nil)", processed, err)
	}
	delivery, err := service.Get(context.Background(), reactSub.OutboxID)
	if err != nil {
		t.Fatalf("Get(reaction): %v", err)
	}
	if delivery.State != OutboxRejected || delivery.ErrorCode != "displaced_remote_conversation" {
		t.Fatalf("reaction delivery = %+v, want terminal rejected (displaced_remote_conversation), not deferred reaction_target_unsent", delivery)
	}
	if len(reactionSender.requests) != 0 {
		t.Fatalf("expected 0 reaction sends, got %d", len(reactionSender.requests))
	}
}

func TestMarkTransportCalledRevalidatesBindingAtomically(t *testing.T) {
	now := time.UnixMilli(1700000000000)
	clock := &manualClock{now: now}
	store := openMessagingTestStore(t, now)
	seedMessagingDevice(t, store, "device-1", "account-1", now)
	seedMessagingMessage(t, store, clock, sqlite.Message{
		MessageID:       "msg-1",
		ConversationID:  "conversation-1",
		AccountID:       "account-1",
		RemoteMessageID: "remote-msg-1",
		Direction:       sqlite.MessageDirectionIncoming,
		Body:            "hi",
		State:           sqlite.MessageStateActive,
		OccurredAtMS:    now.UnixMilli(),
	})

	outbox, err := sqlite.NewOutboxRepository(store, clock.Now)
	if err != nil {
		t.Fatalf("NewOutboxRepository(): %v", err)
	}
	readSender := &scriptedReadReceiptSender{}
	registry := &scriptedRegistry{
		platform:             bridge.PlatformGoogle,
		readReceipt:          readSender,
		readReceiptsDeclared: true,
		available:            true,
	}
	service := newMessagingTestService(t, store, registry, clock)

	readSub, err := service.MarkRead(context.Background(), MarkReadCommand{
		CommonCommand:     testCommonCommand("read-race"),
		DeviceID:          "device-1",
		LastReadMessageID: "msg-1",
	})
	if err != nil {
		t.Fatalf("MarkRead(): %v", err)
	}

	// Lease the read receipt while live, then displace the conversation right
	// before the durable MarkTransportCalled commit boundary.
	batch, err := outbox.LeaseDueBatch(context.Background(), sqlite.LeaseRequest{
		Owner:    "worker-1",
		Now:      now,
		Duration: 30 * time.Second,
		Limit:    1,
	})
	if err != nil || len(batch.Leases) != 1 {
		t.Fatalf("LeaseDueBatch() = (%+v, %v), want 1 lease", batch, err)
	}
	lease := batch.Leases[0]

	if _, err := store.DisplaceConversationRemoteID("account-1", "remote-conversation", now.UnixMilli()+1000); err != nil {
		t.Fatalf("DisplaceConversationRemoteID(): %v", err)
	}

	// 1. MarkTransportCalled must fail with ErrDisplacedConversation and NOT stamp transport_called_at_ms.
	err = outbox.MarkTransportCalled(context.Background(), sqlite.Attempt{
		OutboxID:                     lease.OutboxID,
		LeaseToken:                   *lease.LeaseToken,
		AttemptToken:                 lease.OutboxID + ":" + *lease.LeaseToken,
		StartedAt:                    now,
		ExpectedRemoteConversationID: "remote-conversation",
	})
	if !errors.Is(err, sqlite.ErrDisplacedConversation) {
		t.Fatalf("MarkTransportCalled(displaced) err = %v, want ErrDisplacedConversation", err)
	}
	row, err := outbox.FindByID(context.Background(), readSub.OutboxID)
	if err != nil {
		t.Fatalf("FindByID(): %v", err)
	}
	if row.TransportCalledAtMS != nil {
		t.Fatalf("transport_called_at_ms = %v, want nil after displaced guard failure", *row.TransportCalledAtMS)
	}

	// 2. Rebind to a new live remote ID: stale expected ID must fail with ErrConversationBindingChanged.
	if err := store.ReassignConversationRemoteID("account-1", "2655", "conversation-1", now.UnixMilli()+2000); err != nil {
		t.Fatalf("ReassignConversationRemoteID(): %v", err)
	}
	err = outbox.MarkTransportCalled(context.Background(), sqlite.Attempt{
		OutboxID:                     lease.OutboxID,
		LeaseToken:                   *lease.LeaseToken,
		AttemptToken:                 lease.OutboxID + ":" + *lease.LeaseToken,
		StartedAt:                    now,
		ExpectedRemoteConversationID: "remote-conversation",
	})
	if !errors.Is(err, sqlite.ErrConversationBindingChanged) {
		t.Fatalf("MarkTransportCalled(rebound) err = %v, want ErrConversationBindingChanged", err)
	}

	// 3. Wrong lease token still returns ErrLeaseLost (never misclassified as displaced/binding-changed).
	err = outbox.MarkTransportCalled(context.Background(), sqlite.Attempt{
		OutboxID:                     lease.OutboxID,
		LeaseToken:                   "wrong-token",
		AttemptToken:                 lease.OutboxID + ":wrong-token",
		StartedAt:                    now,
		ExpectedRemoteConversationID: "remote-conversation",
	})
	if !errors.Is(err, sqlite.ErrLeaseLost) {
		t.Fatalf("MarkTransportCalled(wrong token) err = %v, want ErrLeaseLost", err)
	}

	// 4. Matching current live remote ID succeeds.
	if err := outbox.MarkTransportCalled(context.Background(), sqlite.Attempt{
		OutboxID:                     lease.OutboxID,
		LeaseToken:                   *lease.LeaseToken,
		AttemptToken:                 lease.OutboxID + ":" + *lease.LeaseToken,
		StartedAt:                    now,
		ExpectedRemoteConversationID: "2655",
	}); err != nil {
		t.Fatalf("MarkTransportCalled(live matching) err = %v, want nil", err)
	}
}

type hookRosterRepository struct {
	base            rosterRepository
	afterListPeers  func()
	firedAfterPeers bool
}

func (r *hookRosterRepository) ListConversationPeerIdentities(accountID, conversationID string) ([]sqlite.Identity, error) {
	peers, err := r.base.ListConversationPeerIdentities(accountID, conversationID)
	if err == nil && !r.firedAfterPeers && r.afterListPeers != nil {
		r.firedAfterPeers = true
		r.afterListPeers()
	}
	return peers, err
}

func (r *hookRosterRepository) ListSelfIdentities(accountID string) ([]sqlite.Identity, error) {
	return r.base.ListSelfIdentities(accountID)
}

func TestDispatchHandlesConcurrentSelfDiscoveryBetweenPeerAndSelfReads(t *testing.T) {
	now := time.UnixMilli(1700000000000)
	clock := &manualClock{now: now}
	store := openMessagingTestStore(t, now)
	const (
		accountID = "account-1"
		convID    = "conversation-1"
		aliceID   = "id-alice-concurrent-self"
		ownerID   = "id-owner-concurrent-self"
	)
	for _, id := range []sqlite.Identity{
		{
			IdentityID: aliceID, AccountID: accountID, Kind: sqlite.IdentityKind("e164"),
			CanonicalValue: "+15550001111", RawValue: "+15550001111", DisplayName: "Alice", IsSelf: false,
			MetadataJSON: "{}", CreatedAtMS: now.UnixMilli(), UpdatedAtMS: now.UnixMilli(),
		},
		{
			IdentityID: ownerID, AccountID: accountID, Kind: sqlite.IdentityKind("e164"),
			CanonicalValue: "+15550009797", RawValue: "+15550009797", DisplayName: "Me", IsSelf: false,
			MetadataJSON: "{}", CreatedAtMS: now.UnixMilli(), UpdatedAtMS: now.UnixMilli(),
		},
	} {
		if err := store.UpsertIdentity(id); err != nil {
			t.Fatalf("UpsertIdentity(%s): %v", id.DisplayName, err)
		}
	}
	if err := store.ReplaceConversationParticipants(convID, []sqlite.ConversationParticipant{
		{AccountID: accountID, ConversationID: convID, IdentityID: aliceID, Role: sqlite.ParticipantRoleMember, DisplayName: "Alice", IsActive: true},
		{AccountID: accountID, ConversationID: convID, IdentityID: ownerID, Role: sqlite.ParticipantRoleMember, DisplayName: "Me", IsActive: true},
	}); err != nil {
		t.Fatalf("ReplaceConversationParticipants(): %v", err)
	}

	textSender := &scriptedTextSender{
		steps: []sendStep{{result: bridge.SendResult{RemoteMessageID: "gm-concurrent-self-ok", AcceptedAt: now}}},
	}
	registry := &scriptedRegistry{
		platform:  bridge.PlatformGoogle,
		sender:    textSender,
		available: true,
	}
	service := newMessagingTestService(t, store, registry, clock)
	// Simulate ingest marking ownerID IsSelf=true strictly BETWEEN
	// ListConversationPeerIdentities and ListSelfIdentities during dispatch.
	hook := &hookRosterRepository{
		base: service.roster,
		afterListPeers: func() {
			if err := store.UpsertIdentity(sqlite.Identity{
				IdentityID: ownerID, AccountID: accountID, Kind: sqlite.IdentityKind("e164"),
				CanonicalValue: "+15550009797", RawValue: "+15550009797", DisplayName: "Me", IsSelf: true,
				MetadataJSON: "{}", CreatedAtMS: now.UnixMilli(), UpdatedAtMS: now.UnixMilli() + 500,
			}); err != nil {
				t.Errorf("UpsertIdentity(owner concurrent self): %v", err)
			}
		},
	}
	service.roster = hook

	sub, err := service.SendText(context.Background(), SendTextCommand{
		CommonCommand: CommonCommand{
			AccountID:                    accountID,
			ConversationID:               convID,
			ExpectedRemoteConversationID: "remote-conversation",
			ExpectedTarget: &sqlite.ExpectedTarget{
				Kind:                 sqlite.ConversationKindDirect,
				RemoteConversationID: "remote-conversation",
				PeerIdentityIDs:      []string{aliceID, ownerID},
				PeerKeys:             []string{"e164\x1f+15550001111", "e164\x1f+15550009797"},
				ExactPeers:           false,
			},
			IdempotencyKey: "concurrent-self-discovery-key",
		},
		Body: "hello alice across concurrent self discovery",
	})
	if err != nil {
		t.Fatalf("SendText(): %v", err)
	}
	if _, err := service.DispatchDue(context.Background(), 10); err != nil {
		t.Fatalf("DispatchDue(): %v", err)
	}
	if !hook.firedAfterPeers {
		t.Fatal("hookRosterRepository.afterListPeers did not fire")
	}
	delivery, err := service.Get(context.Background(), sub.OutboxID)
	if err != nil {
		t.Fatalf("Get(): %v", err)
	}
	if delivery.State != OutboxConfirmed {
		t.Fatalf("delivery = %+v, want confirmed", delivery)
	}
	if len(textSender.requests) != 1 {
		t.Fatalf("len(textSender.requests) = %d, want 1", len(textSender.requests))
	}
	convRef := textSender.requests[0].Conversation
	if len(convRef.Peers) != 1 || convRef.Peers[0].Canonical != "+15550001111" {
		t.Fatalf("dispatched ConversationRef.Peers = %+v, want only Alice", convRef.Peers)
	}
	if len(convRef.Self) != 1 || convRef.Self[0].Canonical != "+15550009797" {
		t.Fatalf("dispatched ConversationRef.Self = %+v, want learned owner", convRef.Self)
	}
}
