package google

import (
	"bytes"
	"context"
	"testing"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
)

func TestGoogleAdapterRejectsDisplacedRemoteConversationIDPreCall(t *testing.T) {
	displaced := bridge.ConversationRef{
		RemoteID: sqlite.DisplacedRemoteIDPrefix + "2764:8f01829ca480979134709cd333c13e1d",
		Kind:     "direct",
	}

	t.Run("SendText", func(t *testing.T) {
		fake := &fakeTextSendClient{}
		adapter := newTextSendTestAdapter(t, fake)
		_, err := adapter.SendText(context.Background(), bridge.TextRequest{
			AccountID:    "google-primary",
			Conversation: displaced,
			Body:         "hello",
			RequestID:    "req-1",
		})
		failure := requireTextOpError(t, err)
		if failure.Class != bridge.FailureRecipientMismatch || failure.Dispatch != bridge.DispatchNotCalled || failure.Fingerprint != "google_displaced_remote_conversation" {
			t.Fatalf("SendText failure = %+v", failure)
		}
		if fake.conversationCalls != 0 || fake.sendCalls != 0 {
			t.Fatalf("expected 0 transport calls, got conv=%d send=%d", fake.conversationCalls, fake.sendCalls)
		}
	})

	t.Run("SendMedia", func(t *testing.T) {
		fake := &fakeMediaSendClient{}
		adapter := newMediaSendTestAdapter(t, fake)
		_, err := adapter.SendMedia(context.Background(), bridge.MediaRequest{
			AccountID:    "google-primary",
			Conversation: displaced,
			Reader:       bytes.NewReader([]byte("img")),
			Size:         3,
			MIME:         "image/png",
			Filename:     "a.png",
			RequestID:    "req-2",
		})
		failure := requireMediaOpError(t, err)
		if failure.Class != bridge.FailureRecipientMismatch || failure.Dispatch != bridge.DispatchNotCalled || failure.Fingerprint != "google_displaced_remote_conversation" {
			t.Fatalf("SendMedia failure = %+v", failure)
		}
		if fake.conversationID != "" || fake.uploadCalls != 0 || len(fake.sent) != 0 {
			t.Fatalf("expected 0 transport calls, got convID=%q upload=%d send=%d", fake.conversationID, fake.uploadCalls, len(fake.sent))
		}
	})

	t.Run("SendReaction", func(t *testing.T) {
		fake := &fakeReactionSendClient{}
		adapter := newReactionSendTestAdapter(t, fake)
		_, err := adapter.SendReaction(context.Background(), bridge.ReactionRequest{
			AccountID:    "google-primary",
			Conversation: displaced,
			Target:       bridge.MessageRef{RemoteID: "m1"},
			Emoji:        "👍",
			Action:       bridge.ReactionAdd,
			RequestID:    "req-3",
		})
		failure := requireReactionOpError(t, err)
		if failure.Class != bridge.FailureRecipientMismatch || failure.Dispatch != bridge.DispatchNotCalled || failure.Fingerprint != "google_displaced_remote_conversation" {
			t.Fatalf("SendReaction failure = %+v", failure)
		}
		if fake.conversationCalls != 0 || fake.sendCalls != 0 {
			t.Fatalf("expected 0 transport calls, got conv=%d send=%d", fake.conversationCalls, fake.sendCalls)
		}
	})

	t.Run("MarkRead", func(t *testing.T) {
		fake := &fakeReadSendClient{}
		adapter := newReadSendTestAdapter(t, fake)
		err := adapter.MarkRead(context.Background(), bridge.ReadReceiptRequest{
			AccountID:    "google-primary",
			Conversation: displaced,
			Messages:     []bridge.MessageRef{{RemoteID: "m1"}},
		})
		failure, ok := asOpError(err)
		if !ok {
			t.Fatalf("MarkRead error = %T %v, want bridge.OpError", err, err)
		}
		if failure.Class != bridge.FailureRecipientMismatch || failure.Dispatch != bridge.DispatchNotCalled || failure.Fingerprint != "google_displaced_remote_conversation" {
			t.Fatalf("MarkRead failure = %+v", failure)
		}
		if fake.calls != 0 {
			t.Fatalf("expected 0 transport calls, got %d", fake.calls)
		}
	})
}
