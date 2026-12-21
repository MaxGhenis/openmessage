package messaging

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand"
	"strings"
	"testing"
	"time"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
)

// notDispatchedReaction is what a transport answers when it cannot name the
// target yet (Signal: no sent timestamp): nothing was sent, retry later.
func notDispatchedReaction() sendStep {
	return sendStep{err: bridge.OpError{
		Class: bridge.FailureTransient, Operation: reactionOperation,
		Dispatch: bridge.DispatchNotCalled, Cause: errors.New("scripted: target has no transport timestamp"),
	}}
}

// A transport that needs to know whose message a reaction targets cannot read
// that off AuthorID: it is empty for this account's sends and for an incoming
// message stored with no sender alike.
func TestReactionTargetRefTellsAnOwnMessageFromASenderlessIncomingOne(t *testing.T) {
	clock := newManualClock(messagingTestTime)
	store := openMessagingTestStore(t, clock.Now())
	senderless := mustProjectDispatchMessage(t, store, clock, sqlite.Message{
		MessageID:       "message-senderless-incoming",
		ConversationID:  "conversation-1",
		AccountID:       "account-1",
		RemoteMessageID: "1700000000123",
		Direction:       sqlite.MessageDirectionIncoming,
		Body:            "group message stored with no source",
		State:           sqlite.MessageStateActive,
		OccurredAtMS:    1_700_000_000_123,
	})
	text := &scriptedTextSender{steps: []sendStep{{result: bridge.SendResult{RemoteMessageID: "1700000000555"}}}}
	reactions := &scriptedReactionSender{steps: []sendStep{{}, {}}}
	registry := newScriptedRegistry("reaction-direction", text)
	registry.setReactionSender(reactions)
	registry.setAvailable(true)
	service := newMessagingTestService(t, store, registry, clock)
	own := mustSendText(t, service, SendTextCommand{
		CommonCommand: testCommonCommand("reaction-direction-own"),
		Body:          "own send",
	})
	if processed, err := service.DispatchDue(context.Background(), 1); err != nil || processed != 1 {
		t.Fatalf("DispatchDue(own send) = %d, %v; want 1, nil", processed, err)
	}

	for index, targetID := range []string{senderless.MessageID, own.LocalMessageID} {
		mustSendDispatchReaction(t, service, SendReactionCommand{
			CommonCommand:   testCommonCommand(fmt.Sprintf("reaction-direction-%d", index)),
			TargetMessageID: targetID,
			Emoji:           "👍",
		})
		clock.Advance(time.Millisecond)
	}
	if processed, err := service.DispatchDue(context.Background(), 2); err != nil || processed != 2 {
		t.Fatalf("DispatchDue(reactions) = %d, %v; want 2, nil", processed, err)
	}
	requests := reactions.snapshotRequests()
	if len(requests) != 2 {
		t.Fatalf("reaction requests = %+v, want two", requests)
	}
	wantIncoming := bridge.MessageRef{RemoteID: "1700000000123", SentAt: time.UnixMilli(1_700_000_000_123)}
	wantOwn := bridge.MessageRef{
		RemoteID: "1700000000555", Outgoing: true, SentAt: time.UnixMilli(messagingTestTime.UnixMilli()),
	}
	if !targetRefEqual(requests[0].Target, wantIncoming) {
		t.Fatalf("senderless incoming target = %+v, want %+v", requests[0].Target, wantIncoming)
	}
	if !targetRefEqual(requests[1].Target, wantOwn) {
		t.Fatalf("own target = %+v, want %+v", requests[1].Target, wantOwn)
	}
}

// A reaction to this account's own send that has not gone out yet is held
// before the transport is called. Once the send is confirmed, the next
// attempt carries the transport's ID for it.
func TestReactionToOwnPendingSendFollowsItsConfirmation(t *testing.T) {
	clock := newManualClock(messagingTestTime)
	store := openMessagingTestStore(t, clock.Now())
	text := &scriptedTextSender{steps: []sendStep{{result: bridge.SendResult{RemoteMessageID: "1700000000555"}}}}
	reactions := &scriptedReactionSender{steps: []sendStep{{}}}
	registry := newScriptedRegistry("reaction-own-pending", text)
	registry.setReactionSender(reactions)
	registry.setAvailable(true)
	service := newMessagingTestService(t, store, registry, clock)

	// The reaction is due now; its target is scheduled a little later, so the
	// first reaction attempt finds a message that has not been sent.
	ownCommand := testCommonCommand("reaction-own-pending-send")
	ownCommand.NotBefore = clock.Now().Add(2 * time.Second)
	own := mustSendText(t, service, SendTextCommand{CommonCommand: ownCommand, Body: "scheduled"})
	reaction := mustSendDispatchReaction(t, service, SendReactionCommand{
		CommonCommand:   testCommonCommand("reaction-own-pending"),
		TargetMessageID: own.LocalMessageID,
		Emoji:           "👍",
	})

	if processed, err := service.DispatchDue(context.Background(), 4); err != nil || processed != 1 {
		t.Fatalf("DispatchDue(reaction before its target) = %d, %v; want 1, nil", processed, err)
	}
	submittedAt := time.UnixMilli(messagingTestTime.UnixMilli())
	if requests := reactions.snapshotRequests(); len(requests) != 0 {
		t.Fatalf("reaction requests while the send was pending = %+v, want none", requests)
	}
	if row := mustOutboxItem(t, service, reaction.OutboxID); row.State != sqlite.OutboxNotDispatched ||
		row.ErrorCode == nil || *row.ErrorCode != "reaction_target_unsent" {
		t.Fatalf("reaction row = %+v, want not_dispatched (reaction_target_unsent) awaiting its retry", row)
	}

	clock.Advance(3 * time.Second)
	if processed, err := service.DispatchDue(context.Background(), 4); err != nil || processed != 1 {
		t.Fatalf("DispatchDue(own send) = %d, %v; want 1, nil", processed, err)
	}
	clock.Advance(defaultRetryDelay)
	if processed, err := service.DispatchDue(context.Background(), 4); err != nil || processed != 1 {
		t.Fatalf("DispatchDue(reaction retry) = %d, %v; want 1, nil", processed, err)
	}
	requests := reactions.snapshotRequests()
	wantConfirmed := bridge.MessageRef{RemoteID: "1700000000555", Outgoing: true, SentAt: submittedAt}
	if len(requests) != 1 || !targetRefEqual(requests[0].Target, wantConfirmed) {
		t.Fatalf("reaction target after the send confirmed = %+v, want %+v", requests, wantConfirmed)
	}
	if delivery := mustDelivery(t, service, reaction.OutboxID); delivery.State != OutboxConfirmed {
		t.Fatalf("reaction delivery = %+v, want confirmed", delivery)
	}
}

func TestDescribedReplyRefStatesWhoSentTheQuotedMessage(t *testing.T) {
	clock := newManualClock(messagingTestTime)
	store := openMessagingTestStore(t, clock.Now())
	incoming := projectReplyTarget(t, store, clock, sqlite.Message{
		MessageID:       "message-quoted-senderless",
		ConversationID:  "conversation-1",
		AccountID:       "account-1",
		RemoteMessageID: "4f2b7c9d0e1a3b5c7d9e1f2a4b6c8d0e2f4a6b8c",
		Direction:       sqlite.MessageDirectionIncoming,
		Body:            "incoming",
		State:           sqlite.MessageStateActive,
		OccurredAtMS:    1_700_000_000_123,
	})
	text := &scriptedTextSender{steps: []sendStep{
		{result: bridge.SendResult{RemoteMessageID: "1700000000555"}},
		{result: bridge.SendResult{RemoteMessageID: "1700000000556"}},
		{result: bridge.SendResult{RemoteMessageID: "1700000000557"}},
	}}
	registry := newScriptedRegistry("reply-direction", text)
	registry.setAvailable(true)
	service := newMessagingTestService(t, store, registry, clock)
	own := mustSendText(t, service, SendTextCommand{
		CommonCommand: testCommonCommand("reply-direction-own"),
		Body:          "own send",
	})
	if processed, err := service.DispatchDue(context.Background(), 1); err != nil || processed != 1 {
		t.Fatalf("DispatchDue(own send) = %d, %v; want 1, nil", processed, err)
	}
	for index, quotedID := range []string{incoming.MessageID, own.LocalMessageID} {
		clock.Advance(time.Millisecond)
		mustSendText(t, service, SendTextCommand{
			CommonCommand:    testCommonCommand(fmt.Sprintf("reply-direction-%d", index)),
			Body:             "reply",
			ReplyToMessageID: quotedID,
		})
	}
	if processed, err := service.DispatchDue(context.Background(), 2); err != nil || processed != 2 {
		t.Fatalf("DispatchDue(replies) = %d, %v; want 2, nil", processed, err)
	}
	requests := text.snapshotRequests()
	if len(requests) != 3 || requests[1].ReplyTo == nil || requests[2].ReplyTo == nil {
		t.Fatalf("text requests = %+v, want the own send and two replies", requests)
	}
	if requests[1].ReplyTo.Outgoing || requests[1].ReplyTo.AuthorID != "" {
		t.Fatalf("reply ref to a senderless incoming message = %+v, want no author and not outgoing", requests[1].ReplyTo)
	}
	if !requests[2].ReplyTo.Outgoing || requests[2].ReplyTo.AuthorID != "" {
		t.Fatalf("reply ref to an own send = %+v, want outgoing", requests[2].ReplyTo)
	}
}

// TestReactionTargetRefInvariants checks, over seeded random conversations,
// the target ref of every reaction the dispatcher maps:
//
//   - The ref names the target message's current remote ID: its outbox
//     request ID until the transport confirms the send, then the transport's.
//     A reaction to a send that has not gone out, or never will (canceled),
//     is not mapped at all: it is held (reaction_target_unsent) or rejected
//     (reaction_target_never_sent) before the transport call.
//   - Outgoing is set exactly for a message this account sent, whether or not
//     the stored message names a sender.
//   - AuthorID is the sender's canonical value, "" when the message names
//     none, and SentAt is the occurred time.
//   - The reply-only fields (Text and the attachment fields) stay empty.
//   - The mapping is deterministic: a retried attempt carries the same ref.
func TestReactionTargetRefInvariants(t *testing.T) {
	for seed := int64(1); seed <= int64(propertyCases(40, 10)); seed++ {
		seed := seed
		t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
			checkReactionTargetRefInvariants(t, seed)
		})
	}
}

type reactionRefCase struct {
	name     string
	targetID string // local message ID the reaction targets
	want     bridge.MessageRef
	// stopCode is set when the reaction stops before the transport call:
	// reaction_target_unsent (held) or reaction_target_never_sent (rejected).
	stopCode string
}

func checkReactionTargetRefInvariants(t *testing.T, seed int64) {
	random := rand.New(rand.NewSource(seed))
	clock := newManualClock(messagingTestTime)
	store := openMessagingTestStore(t, clock.Now())
	text := &scriptedTextSender{}
	media := &scriptedMediaSender{}
	reactions := &scriptedReactionSender{}
	registry := newScriptedRegistry(bridge.Platform(fmt.Sprintf("reaction-invariants-%d", seed)), text)
	registry.setMediaSender(media)
	registry.setReactionSender(reactions)
	registry.setAvailable(true)
	service := newMessagingTestService(t, store, registry, clock)

	var cases []reactionRefCase
	identityCount := 1 + random.Intn(3)
	for index := 0; index < identityCount; index++ {
		seedDispatchIdentity(t, store, fmt.Sprintf("identity-%d", index), fmt.Sprintf("+1555000%04d", index), clock.Now())
	}
	incomingCount := 1 + random.Intn(4)
	for index := 0; index < incomingCount; index++ {
		message := sqlite.Message{
			MessageID:      fmt.Sprintf("message-incoming-%d", index),
			ConversationID: "conversation-1",
			AccountID:      "account-1",
			Direction:      sqlite.MessageDirectionIncoming,
			Body:           "incoming body is not copied",
			State:          sqlite.MessageStateActive,
			OccurredAtMS:   1_700_000_000_000 + random.Int63n(1_000_000_000),
		}
		// Incoming IDs are SHA-1s from the live decoder and can be decimal
		// for a migrated row.
		if random.Intn(3) == 0 {
			message.RemoteMessageID = fmt.Sprintf("%d", 1_600_000_000_000+int64(index))
		} else {
			message.RemoteMessageID = fmt.Sprintf("%040x", random.Uint64())
		}
		author := ""
		if random.Intn(3) != 0 {
			identity := random.Intn(identityCount)
			identityID := fmt.Sprintf("identity-%d", identity)
			message.SenderIdentityID = &identityID
			author = fmt.Sprintf("+1555000%04d", identity)
		}
		var attachmentMIMEs []string
		if random.Intn(2) == 0 {
			attachmentMIMEs = []string{"image/jpeg"}
		}
		projectReplyTarget(t, store, clock, message, attachmentMIMEs...)
		cases = append(cases, reactionRefCase{
			name: message.MessageID, targetID: message.MessageID,
			want: bridge.MessageRef{
				RemoteID: message.RemoteMessageID, AuthorID: author, SentAt: time.UnixMilli(message.OccurredAtMS),
			},
		})
	}

	outgoingCount := 1 + random.Intn(5)
	for index := 0; index < outgoingCount; index++ {
		occurredMS := clock.Now().UnixMilli()
		// 0: confirmed by the transport, 1: canceled before sending,
		// 2: scheduled far in the future, so still unsent.
		fate := random.Intn(3)
		command := testCommonCommand(fmt.Sprintf("outgoing-%d", index))
		if fate == 2 {
			command.NotBefore = clock.Now().Add(1000 * time.Hour)
		}
		isMedia := random.Intn(3) == 0
		var submission Submission
		if isMedia {
			submission = mustSendMedia(t, service, SendMediaCommand{
				CommonCommand: command,
				Content:       bytes.NewReader([]byte(fmt.Sprintf("bytes-%d", index))),
				Filename:      "attachment.bin",
				MIME:          "image/png",
			})
		} else {
			submission = mustSendText(t, service, SendTextCommand{CommonCommand: command, Body: "outgoing text"})
		}
		row := mustOutboxItem(t, service, submission.OutboxID)
		wantRemote := row.TransportRequestID
		switch fate {
		case 0:
			wantRemote = fmt.Sprintf("%d", 1_700_000_000_000+int64(index))
			step := sendStep{result: bridge.SendResult{RemoteMessageID: wantRemote}}
			if isMedia {
				media.mu.Lock()
				media.steps = append(media.steps, step)
				media.mu.Unlock()
			} else {
				text.mu.Lock()
				text.steps = append(text.steps, step)
				text.mu.Unlock()
			}
			if processed, err := service.DispatchDue(context.Background(), 1); err != nil || processed != 1 {
				t.Fatalf("seed %d: DispatchDue(outgoing %d) = %d, %v", seed, index, processed, err)
			}
		case 1:
			if _, err := service.Cancel(context.Background(), submission.OutboxID); err != nil {
				t.Fatalf("seed %d: Cancel(outgoing %d): %v", seed, index, err)
			}
		}
		cases = append(cases, reactionRefCase{
			name: submission.LocalMessageID, targetID: submission.LocalMessageID,
			want:     bridge.MessageRef{RemoteID: wantRemote, Outgoing: true, SentAt: time.UnixMilli(occurredMS)},
			stopCode: map[int]string{1: "reaction_target_never_sent", 2: "reaction_target_unsent"}[fate],
		})
		clock.Advance(time.Second)
	}

	random.Shuffle(len(cases), func(i, j int) { cases[i], cases[j] = cases[j], cases[i] })
	for index, tc := range cases {
		if tc.stopCode != "" {
			reaction := mustSendDispatchReaction(t, service, SendReactionCommand{
				CommonCommand:   testCommonCommand(fmt.Sprintf("reaction-%d", index)),
				TargetMessageID: tc.targetID,
				Emoji:           "👍",
			})
			before := reactions.requestCount()
			if processed, err := service.DispatchDue(context.Background(), 1); err != nil || processed != 1 {
				t.Fatalf("seed %d case %s: DispatchDue = %d, %v", seed, tc.name, processed, err)
			}
			row := mustOutboxItem(t, service, reaction.OutboxID)
			if reactions.requestCount() != before || row.ErrorCode == nil || *row.ErrorCode != tc.stopCode {
				t.Fatalf("seed %d case %s: reaction = %+v, want it stopped uncalled with %s", seed, tc.name, row, tc.stopCode)
			}
			if row.State == sqlite.OutboxNotDispatched {
				if _, err := service.Cancel(context.Background(), reaction.OutboxID); err != nil {
					t.Fatalf("seed %d case %s: Cancel(held reaction): %v", seed, tc.name, err)
				}
			}
			continue
		}
		// The first attempt fails before dispatch, so the target is mapped twice.
		reactions.mu.Lock()
		reactions.steps = append(reactions.steps, notDispatchedReaction(), sendStep{})
		before := len(reactions.requests)
		reactions.mu.Unlock()
		mustSendDispatchReaction(t, service, SendReactionCommand{
			CommonCommand:   testCommonCommand(fmt.Sprintf("reaction-%d", index)),
			TargetMessageID: tc.targetID,
			Emoji:           "👍",
		})
		for attempt := 0; attempt < 2; attempt++ {
			if processed, err := service.DispatchDue(context.Background(), 1); err != nil || processed != 1 {
				t.Fatalf("seed %d case %s attempt %d: DispatchDue = %d, %v", seed, tc.name, attempt, processed, err)
			}
			clock.Advance(defaultRetryDelay + time.Second)
		}
		requests := reactions.snapshotRequests()[before:]
		if len(requests) != 2 {
			t.Fatalf("seed %d case %s: reaction attempts = %d, want 2", seed, tc.name, len(requests))
		}
		if !targetRefEqual(requests[0].Target, requests[1].Target) {
			t.Fatalf("seed %d case %s: retried target %+v != first %+v", seed, tc.name, requests[1].Target, requests[0].Target)
		}
		if got := requests[1].Target; !targetRefEqual(got, tc.want) {
			t.Fatalf("seed %d case %s: target = %+v, want %+v", seed, tc.name, got, tc.want)
		}
	}
}

// targetRefEqual compares every field of two refs, the direction included.
func targetRefEqual(got, want bridge.MessageRef) bool {
	return got.Outgoing == want.Outgoing && messageRefEqual(&got, &want)
}

// A displaced previous-account outgoing message preserves a non-self sender
// identity. Reaction dispatch must not mark it Outgoing=true so transport
// adapters (e.g. Signal) do not target the current account's message at the
// same timestamp.
func TestReactionTargetRefMarksDisplacedPreviousAccountOutgoingNonSelf(t *testing.T) {
	clock := newManualClock(messagingTestTime)
	store := openMessagingTestStore(t, clock.Now())
	oldIdentityID := "identity-old-me"
	seedDispatchIdentity(t, store, oldIdentityID, "+15559990000", clock.Now())
	displaced := mustProjectDispatchMessage(t, store, clock, sqlite.Message{
		MessageID:        "message-displaced-outgoing",
		ConversationID:   "conversation-1",
		AccountID:        "account-1",
		RemoteMessageID:  "1700000000555",
		SenderIdentityID: &oldIdentityID,
		Direction:        sqlite.MessageDirectionOutgoing,
		Body:             "previous account message",
		State:            sqlite.MessageStateActive,
		OccurredAtMS:     1_700_000_000_555,
	})
	reactions := &scriptedReactionSender{steps: []sendStep{{}}}
	registry := newScriptedRegistry("reaction-displaced", &scriptedTextSender{})
	registry.setReactionSender(reactions)
	registry.setAvailable(true)
	service := newMessagingTestService(t, store, registry, clock)

	mustSendDispatchReaction(t, service, SendReactionCommand{
		CommonCommand:   testCommonCommand("reaction-displaced-1"),
		TargetMessageID: displaced.MessageID,
		Emoji:           "🔥",
	})
	if processed, err := service.DispatchDue(context.Background(), 1); err != nil || processed != 1 {
		t.Fatalf("DispatchDue(displaced reaction) = %d, %v; want 1, nil", processed, err)
	}
	reqs := reactions.snapshotRequests()
	if len(reqs) != 1 {
		t.Fatalf("reaction requests = %d, want 1", len(reqs))
	}
	if reqs[0].Target.Outgoing || reqs[0].Target.AuthorID != "+15559990000" {
		t.Fatalf("displaced reaction target = %+v, want Outgoing=false AuthorID=+15559990000", reqs[0].Target)
	}

	// Resolving a reply to a displaced numeric outgoing message whose
	// OccurredAtMS drifted must preserve the transport-neutral SentAt contract
	// (OccurredAtMS) while marking DisplacedOutgoing=true and preserving
	// RemoteID so Signal's quote adapter resolves the authoritative numeric timestamp.
	driftedDisplaced := mustProjectDispatchMessage(t, store, clock, sqlite.Message{
		MessageID:        "message-displaced-drifted",
		ConversationID:   "conversation-1",
		AccountID:        "account-1",
		RemoteMessageID:  "1700000003000",
		SenderIdentityID: &oldIdentityID,
		Direction:        sqlite.MessageDirectionOutgoing,
		Body:             "drifted displaced numeric",
		State:            sqlite.MessageStateActive,
		OccurredAtMS:     1_700_000_004_500,
	})
	replyRemote := driftedDisplaced.RemoteMessageID
	replyMsg := sqlite.Message{
		MessageID:       "message-reply-to-drifted",
		ConversationID:  "conversation-1",
		AccountID:       "account-1",
		RemoteMessageID: "1700000009000",
		Direction:       sqlite.MessageDirectionOutgoing,
		Body:            "replying",
		ReplyToRemoteID: &replyRemote,
		State:           sqlite.MessageStateActive,
		OccurredAtMS:    1_700_000_009_000,
	}
	ref, err := ResolveReplyRef(context.Background(), store, replyMsg)
	if err != nil || ref == nil {
		t.Fatalf("ResolveReplyRef(drifted displaced) = %+v, %v", ref, err)
	}
	if ref.Outgoing || !ref.DisplacedOutgoing || ref.RemoteID != "1700000003000" || ref.AuthorID != "+15559990000" || ref.SentAt.UnixMilli() != 1_700_000_004_500 {
		t.Fatalf("ResolveReplyRef(drifted displaced) = %+v, want Outgoing=false DisplacedOutgoing=true RemoteID=1700000003000 AuthorID=+15559990000 SentAt=1700000004500", ref)
	}
}

// A Signal send scheduled while account A is active must be rejected before
// calling the transport if account B replaces A as the active self identity
// before dispatch, preventing B's send from colliding with and deleting A's
// historical message. SendAgain must also reject signal_account_switched items
// and bind the active Signal sender on both text and media retries.
func TestSignalScheduledSendRejectedAfterAccountSwitchBetweenEnqueueAndDispatch(t *testing.T) {
	clock := newManualClock(messagingTestTime)
	store := openMessagingTestStore(t, clock.Now())
	nowMS := clock.Now().UnixMilli()
	if err := store.UpsertAccount(sqlite.Account{
		AccountID:   "account-1",
		BridgeKey:   "signal_cli",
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
		ConversationID:       "conv-signal-switch",
		AccountID:            "account-1",
		RemoteConversationID: "signal:+15557770000",
		Kind:                 sqlite.ConversationKindDirect,
		Title:                "Peer",
		NotificationMode:     sqlite.NotificationModeAll,
		MetadataJSON:         "{}",
		CreatedAtMS:          nowMS,
		UpdatedAtMS:          nowMS,
	}); err != nil {
		t.Fatalf("UpsertConversation(): %v", err)
	}
	// Seed active self identity A at enqueue time.
	if err := store.UpsertIdentity(sqlite.Identity{
		IdentityID:     "ident-self-a",
		AccountID:      "account-1",
		Kind:           "e164",
		CanonicalValue: "+15551110000",
		RawValue:       "+15551110000",
		DisplayName:    "Account A",
		IsSelf:         true,
		MetadataJSON:   "{}",
		CreatedAtMS:    nowMS,
		UpdatedAtMS:    nowMS,
	}); err != nil {
		t.Fatalf("UpsertIdentity(A): %v", err)
	}

	blobs, _ := newMessagingTestBlobStore(t)
	text := &scriptedTextSender{steps: []sendStep{
		sendAgainStepForState(OutboxRejected),
		{result: bridge.SendResult{RemoteMessageID: "1700000005000"}},
	}}
	media := &scriptedMediaSender{steps: []sendStep{
		sendAgainStepForState(OutboxRejected),
		{result: bridge.SendResult{RemoteMessageID: "1700000005001"}},
	}}
	registry := newScriptedRegistry(bridge.PlatformSignal, text)
	registry.setMediaSender(media)
	registry.setAvailable(true)
	service := newMessagingTestServiceWithBlobs(t, store, registry, blobs, clock)

	// 1. Scheduled text send under A, plus a rejected text & media send retried
	// via SendAgain under A before the A -> B account switch.
	schedSub, err := service.SendText(context.Background(), SendTextCommand{
		CommonCommand: CommonCommand{
			AccountID:      "account-1",
			ConversationID: "conv-signal-switch",
			IdempotencyKey: "sched-switch-1",
			NotBefore:      clock.Now().Add(time.Minute),
		},
		Body: "scheduled under A",
	})
	if err != nil {
		t.Fatalf("SendText(scheduled): %v", err)
	}
	origTextSub, err := service.SendText(context.Background(), SendTextCommand{
		CommonCommand: CommonCommand{
			AccountID:      "account-1",
			ConversationID: "conv-signal-switch",
			IdempotencyKey: "orig-text-for-retry",
		},
		Body: "text for SendAgain under A",
	})
	if err != nil {
		t.Fatalf("SendText(origText): %v", err)
	}
	origMediaSub, err := service.SendMedia(context.Background(), SendMediaCommand{
		CommonCommand: CommonCommand{
			AccountID:      "account-1",
			ConversationID: "conv-signal-switch",
			IdempotencyKey: "orig-media-for-retry",
		},
		Content:  bytes.NewReader([]byte("png-bytes")),
		Filename: "pic.png",
		MIME:     "image/png",
		Caption:  "media for SendAgain under A",
	})
	if err != nil {
		t.Fatalf("SendMedia(origMedia): %v", err)
	}
	// Dispatch the two immediate items once so they become OutboxRejected, then
	// reconstruct both via SendAgain while A is still active.
	if processed, err := service.DispatchDue(context.Background(), 2); err != nil || processed != 2 {
		t.Fatalf("DispatchDue(initial rejected) = (%d, %v), want (2, nil)", processed, err)
	}
	retryTextSub, err := service.SendAgain(context.Background(), origTextSub.OutboxID, "retry-text-under-a")
	if err != nil {
		t.Fatalf("SendAgain(text): %v", err)
	}
	retryMediaSub, err := service.SendAgain(context.Background(), origMediaSub.OutboxID, "retry-media-under-a")
	if err != nil {
		t.Fatalf("SendAgain(media): %v", err)
	}
	textCallsBeforeSwitch := len(text.snapshotRequests())
	mediaCallsBeforeSwitch := len(media.snapshotRequests())

	// Switch active Signal account from A -> B before dispatch runs.
	if err := store.UpsertIdentity(sqlite.Identity{
		IdentityID:     "ident-self-a",
		AccountID:      "account-1",
		Kind:           "e164",
		CanonicalValue: "+15551110000",
		RawValue:       "+15551110000",
		DisplayName:    "Account A",
		IsSelf:         false,
		MetadataJSON:   "{}",
		CreatedAtMS:    nowMS,
		UpdatedAtMS:    nowMS + 1,
	}); err != nil {
		t.Fatalf("demote identity A: %v", err)
	}
	if err := store.UpsertIdentity(sqlite.Identity{
		IdentityID:     "ident-self-b",
		AccountID:      "account-1",
		Kind:           "e164",
		CanonicalValue: "+15552220000",
		RawValue:       "+15552220000",
		DisplayName:    "Account B",
		IsSelf:         true,
		MetadataJSON:   "{}",
		CreatedAtMS:    nowMS + 1,
		UpdatedAtMS:    nowMS + 1,
	}); err != nil {
		t.Fatalf("UpsertIdentity(B): %v", err)
	}

	clock.Advance(2 * time.Minute)
	if processed, err := service.DispatchDue(context.Background(), 5); err != nil || processed != 3 {
		t.Fatalf("DispatchDue(after switch) = (%d, %v), want (3, nil)", processed, err)
	}
	if got := len(text.snapshotRequests()); got != textCallsBeforeSwitch {
		t.Fatalf("transport text calls after account switch = %d (before=%d), want 0 new calls", got, textCallsBeforeSwitch)
	}
	if got := len(media.snapshotRequests()); got != mediaCallsBeforeSwitch {
		t.Fatalf("transport media calls after account switch = %d (before=%d), want 0 new calls", got, mediaCallsBeforeSwitch)
	}
	outboxRepo, err := sqlite.NewOutboxRepository(store, clock.Now)
	if err != nil {
		t.Fatalf("NewOutboxRepository(): %v", err)
	}
	for _, id := range []string{schedSub.OutboxID, retryTextSub.OutboxID, retryMediaSub.OutboxID} {
		row, err := outboxRepo.FindByID(context.Background(), id)
		if err != nil {
			t.Fatalf("FindByID(%q): %v", id, err)
		}
		if row.State != sqlite.OutboxRejected || row.ErrorCode == nil || *row.ErrorCode != "signal_account_switched" {
			t.Fatalf("outbox row %q after switch = (state=%q code=%v), want rejected/signal_account_switched", id, row.State, row.ErrorCode)
		}
	}
	if _, err := service.SendAgain(context.Background(), schedSub.OutboxID, "retry-after-switch-rejection"); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("SendAgain(signal_account_switched) = %v, want ErrInvalidState", err)
	}

	// P1-2 (R75): When the Signal self roster is empty, new SendText must be
	// refused with ErrInvalidState (never enqueued unbound), and any pre-existing
	// unbound Signal outbox row must be rejected pre-call rather than dispatched.
	if err := store.UpsertIdentity(sqlite.Identity{
		IdentityID:     "ident-self-b",
		AccountID:      "account-1",
		Kind:           "e164",
		CanonicalValue: "+15552220000",
		RawValue:       "+15552220000",
		DisplayName:    "Account B",
		IsSelf:         false,
		MetadataJSON:   "{}",
		CreatedAtMS:    nowMS,
		UpdatedAtMS:    clock.Now().UnixMilli(),
	}); err != nil {
		t.Fatalf("clear self B: %v", err)
	}
	if _, err := service.SendText(context.Background(), SendTextCommand{
		CommonCommand: CommonCommand{
			AccountID:      "account-1",
			ConversationID: "conv-signal-switch",
			IdempotencyKey: "empty-roster-send",
		},
		Body: "must fail without active self identity",
	}); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("SendText(empty Signal self roster) = %v, want ErrInvalidState", err)
	}
	unboundItem, _, err := outboxRepo.EnqueueOutgoingMessage(context.Background(), sqlite.NewOutboxItem{
		OutboxID:           "ob-unbound-migrated",
		AccountID:          "account-1",
		ConversationID:     "conv-signal-switch",
		Kind:               sqlite.OutboxKindText,
		IdempotencyKey:     "unbound-migrated-key",
		PayloadHash:        strings.Repeat("e", 64),
		Operation:          textOperation,
		LocalMessageID:     "msg-unbound-migrated",
		TransportRequestID: "req-unbound-migrated",
		ScheduledFor:       clock.Now(),
	}, sqlite.Message{
		MessageID:        "msg-unbound-migrated",
		ConversationID:   "conv-signal-switch",
		AccountID:        "account-1",
		RemoteMessageID:  "req-unbound-migrated",
		SenderIdentityID: nil,
		Direction:        sqlite.MessageDirectionOutgoing,
		Body:             "unbound migrated schedule",
		State:            sqlite.MessageStateActive,
		OccurredAtMS:     clock.Now().UnixMilli(),
	})
	if err != nil {
		t.Fatalf("EnqueueOutgoingMessage(unbound): %v", err)
	}
	if processed, err := service.DispatchDue(context.Background(), 5); err != nil || processed != 1 {
		t.Fatalf("DispatchDue(unbound) = (%d, %v), want (1, nil)", processed, err)
	}
	if got := len(text.snapshotRequests()); got != textCallsBeforeSwitch {
		t.Fatalf("transport text calls after unbound dispatch = %d (before=%d), want 0 new calls", got, textCallsBeforeSwitch)
	}
	unboundRow, err := outboxRepo.FindByID(context.Background(), unboundItem.OutboxID)
	if err != nil || unboundRow.State != sqlite.OutboxRejected || unboundRow.ErrorCode == nil || *unboundRow.ErrorCode != "signal_account_switched" {
		t.Fatalf("unbound row after dispatch = (%+v, %v), want rejected/signal_account_switched", unboundRow, err)
	}
}
