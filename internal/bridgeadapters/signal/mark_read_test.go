package signal

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/signallive"
)

func TestMarkReadRequiresReadyRetainedBridge(t *testing.T) {
	tests := []struct {
		name   string
		poller poller
	}{
		{name: "nil retained bridge"},
		{name: "not connected", poller: newFakePoller()},
		{
			name: "connected without account",
			poller: &fakePoller{
				started: make(chan *fakePollerRun, 1),
				status:  signallive.StatusSnapshot{Connected: true},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			adapter := &Adapter{accountID: "signal-primary", poller: tc.poller}
			err := adapter.MarkRead(context.Background(), bridge.ReadReceiptRequest{
				AccountID:    "signal-primary",
				Conversation: bridge.ConversationRef{RemoteID: "signal:+15551234567"},
				Messages:     []bridge.MessageRef{{RemoteID: "m1", AuthorID: "+15551234567", SentAt: time.UnixMilli(1700000000100)}},
			})
			var opErr bridge.OpError
			if !errors.As(err, &opErr) {
				t.Fatalf("MarkRead() error = %v (%T), want bridge.OpError", err, err)
			}
			if opErr.Class != bridge.FailureTransient ||
				opErr.Dispatch != bridge.DispatchNotCalled ||
				opErr.Operation != "mark_read" ||
				opErr.Fingerprint != "signal_not_connected" {
				t.Fatalf("MarkRead() OpError = %+v, want signal_not_connected", opErr)
			}
			if fake, ok := tc.poller.(*fakePoller); ok && fake.readReceiptCallCount() != 0 {
				t.Fatalf("SendReadReceiptRequest calls = %d, want 0", fake.readReceiptCallCount())
			}
		})
	}
}

func TestMarkReadContextAndMessageGuards(t *testing.T) {
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	readyPoller := func() *fakePoller {
		p := newFakePoller()
		p.status = signallive.StatusSnapshot{Connected: true, Account: "+15550001111"}
		return p
	}

	t.Run("nil context", func(t *testing.T) {
		p := readyPoller()
		a := &Adapter{accountID: "signal-primary", poller: p}
		err := a.MarkRead(nil, bridge.ReadReceiptRequest{
			Conversation: bridge.ConversationRef{RemoteID: "signal:+15551234567"},
			Messages:     []bridge.MessageRef{{RemoteID: "m1"}},
		})
		var opErr bridge.OpError
		if !errors.As(err, &opErr) || opErr.Fingerprint != "signal_mark_read_context_missing" || opErr.Dispatch != bridge.DispatchNotCalled {
			t.Fatalf("MarkRead(nil ctx) = %v, want signal_mark_read_context_missing", err)
		}
		if p.readReceiptCallCount() != 0 {
			t.Fatal("transport called on nil context")
		}
	})

	t.Run("canceled context", func(t *testing.T) {
		p := readyPoller()
		a := &Adapter{accountID: "signal-primary", poller: p}
		err := a.MarkRead(canceledCtx, bridge.ReadReceiptRequest{
			Conversation: bridge.ConversationRef{RemoteID: "signal:+15551234567"},
			Messages:     []bridge.MessageRef{{RemoteID: "m1"}},
		})
		var opErr bridge.OpError
		if !errors.As(err, &opErr) || opErr.Fingerprint != "signal_mark_read_context_done" || opErr.Dispatch != bridge.DispatchNotCalled {
			t.Fatalf("MarkRead(canceled ctx) = %v, want signal_mark_read_context_done", err)
		}
		if p.readReceiptCallCount() != 0 {
			t.Fatal("transport called on canceled context")
		}
	})

	t.Run("empty messages", func(t *testing.T) {
		p := readyPoller()
		a := &Adapter{accountID: "signal-primary", poller: p}
		err := a.MarkRead(context.Background(), bridge.ReadReceiptRequest{
			Conversation: bridge.ConversationRef{RemoteID: "signal:+15551234567"},
		})
		var opErr bridge.OpError
		if !errors.As(err, &opErr) || opErr.Fingerprint != "signal_mark_read_no_messages" || opErr.Dispatch != bridge.DispatchNotCalled {
			t.Fatalf("MarkRead(empty) = %v, want signal_mark_read_no_messages", err)
		}
		if p.readReceiptCallCount() != 0 {
			t.Fatal("transport called on empty messages")
		}
	})
}

func TestMarkReadSuccessAndUnsupportedMapping(t *testing.T) {
	t.Run("forwards targets to SendReadReceiptRequest", func(t *testing.T) {
		p := newFakePoller()
		p.status = signallive.StatusSnapshot{Connected: true, Account: "+15550001111"}
		a := &Adapter{accountID: "signal-primary", poller: p}

		ts := time.UnixMilli(1700000000123)
		err := a.MarkRead(context.Background(), bridge.ReadReceiptRequest{
			AccountID:    "signal-primary",
			Conversation: bridge.ConversationRef{RemoteID: "signal-group:group-1"},
			Messages: []bridge.MessageRef{
				{RemoteID: "abc", AuthorID: "+15551234567", SentAt: ts},
			},
		})
		if err != nil {
			t.Fatalf("MarkRead() err = %v", err)
		}
		if p.readReceiptCallCount() != 1 {
			t.Fatalf("calls = %d, want 1", p.readReceiptCallCount())
		}
		got := p.lastReadReceiptRequest()
		if got.conversationID != "signal-group:group-1" || len(got.targets) != 1 || got.targets[0].AuthorID != "+15551234567" || !got.targets[0].SentAt.Equal(ts) {
			t.Fatalf("recorded request = %+v", got)
		}
	})

	t.Run("maps unsupported target error to FailureUnsupported", func(t *testing.T) {
		p := newFakePoller()
		p.status = signallive.StatusSnapshot{Connected: true, Account: "+15550001111"}
		p.readReceiptErr = signallive.ErrReadReceiptTargetUnsupported
		a := &Adapter{accountID: "signal-primary", poller: p}

		err := a.MarkRead(context.Background(), bridge.ReadReceiptRequest{
			Conversation: bridge.ConversationRef{RemoteID: "signal:+15551234567"},
			Messages:     []bridge.MessageRef{{RemoteID: "received:abc", AuthorID: "+15551234567", SentAt: time.UnixMilli(1000)}},
		})
		var opErr bridge.OpError
		if !errors.As(err, &opErr) || opErr.Class != bridge.FailureUnsupported || opErr.Fingerprint != "signal_read_receipt_target_unsupported" {
			t.Fatalf("MarkRead() OpError = %v, want FailureUnsupported", err)
		}
	})
}
