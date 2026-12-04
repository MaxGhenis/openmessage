package messaging

import (
	"bytes"
	"context"
	"errors"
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
