package signal

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/signallive"
)

type receiptFakePoller struct {
	*fakePoller
	calls []struct {
		convID  string
		targets []signallive.ReadReceiptTarget
	}
	err error
}

func (p *receiptFakePoller) SendReadReceiptRequestContext(ctx context.Context, conversationID string, targets []signallive.ReadReceiptTarget) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	p.calls = append(p.calls, struct {
		convID  string
		targets []signallive.ReadReceiptTarget
	}{convID: conversationID, targets: targets})
	return p.err
}

func TestMarkReadGuardsAndDispatch(t *testing.T) {
	t.Run("not connected", func(t *testing.T) {
		adapter := &Adapter{accountID: "signal-primary", poller: newFakePoller()}
		err := adapter.MarkRead(context.Background(), bridge.ReadReceiptRequest{
			AccountID:    "signal-primary",
			Conversation: bridge.ConversationRef{RemoteID: "signal:+15551110001"},
			Messages:     []bridge.MessageRef{{RemoteID: "0123456789012345678901234567890123456789", SentAt: time.UnixMilli(1000)}},
		})
		var opErr bridge.OpError
		if !errors.As(err, &opErr) || opErr.Fingerprint != "signal_not_connected" || opErr.Dispatch != bridge.DispatchNotCalled {
			t.Fatalf("MarkRead() err = %+v, want signal_not_connected", err)
		}
	})

	t.Run("unsupported target", func(t *testing.T) {
		base := newFakePoller()
		base.status = signallive.StatusSnapshot{Connected: true, Paired: true, Account: "+15551230000"}
		poller := &receiptFakePoller{fakePoller: base, err: signallive.ErrReadReceiptTargetUnsupported}
		adapter := &Adapter{accountID: "signal-primary", poller: poller}

		err := adapter.MarkRead(context.Background(), bridge.ReadReceiptRequest{
			AccountID:    "signal-primary",
			Conversation: bridge.ConversationRef{RemoteID: "signal:+15551110001"},
			Messages:     []bridge.MessageRef{{RemoteID: "received:bad", SentAt: time.UnixMilli(1000)}},
		})
		var opErr bridge.OpError
		if !errors.As(err, &opErr) || opErr.Class != bridge.FailureUnsupported || opErr.Dispatch != bridge.DispatchNotCalled {
			t.Fatalf("MarkRead() err = %+v, want FailureUnsupported", err)
		}
	})

	t.Run("success", func(t *testing.T) {
		base := newFakePoller()
		base.status = signallive.StatusSnapshot{Connected: true, Paired: true, Account: "+15551230000"}
		poller := &receiptFakePoller{fakePoller: base}
		adapter := &Adapter{accountID: "signal-primary", poller: poller}

		err := adapter.MarkRead(context.Background(), bridge.ReadReceiptRequest{
			AccountID:    "signal-primary",
			Conversation: bridge.ConversationRef{RemoteID: "signal:+15551110001"},
			Messages: []bridge.MessageRef{{
				RemoteID: "0123456789012345678901234567890123456789",
				AuthorID: "+15551110001",
				SentAt:   time.UnixMilli(1700000001000),
			}},
		})
		if err != nil {
			t.Fatalf("MarkRead() err = %v", err)
		}
		if len(poller.calls) != 1 || poller.calls[0].convID != "signal:+15551110001" {
			t.Fatalf("calls = %+v, want 1 call to signal:+15551110001", poller.calls)
		}
	})

	t.Run("context cancelled", func(t *testing.T) {
		base := newFakePoller()
		base.status = signallive.StatusSnapshot{Connected: true, Paired: true, Account: "+15551230000"}
		poller := &receiptFakePoller{fakePoller: base}
		adapter := &Adapter{accountID: "signal-primary", poller: poller}

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		err := adapter.MarkRead(ctx, bridge.ReadReceiptRequest{
			AccountID:    "signal-primary",
			Conversation: bridge.ConversationRef{RemoteID: "signal:+15551110001"},
			Messages:     []bridge.MessageRef{{RemoteID: "0123456789012345678901234567890123456789", SentAt: time.UnixMilli(1700000001000)}},
		})
		var opErr bridge.OpError
		if !errors.As(err, &opErr) || opErr.Class != bridge.FailureTransient || opErr.Dispatch != bridge.DispatchNotCalled {
			t.Fatalf("MarkRead(cancelled) err = %+v, want FailureTransient + DispatchNotCalled", err)
		}
		if len(poller.calls) != 0 {
			t.Fatalf("poller calls = %d, want 0", len(poller.calls))
		}
	})

	t.Run("transient poller error", func(t *testing.T) {
		base := newFakePoller()
		base.status = signallive.StatusSnapshot{Connected: true, Paired: true, Account: "+15551230000"}
		poller := &receiptFakePoller{fakePoller: base, err: errors.New("temporary rpc timeout")}
		adapter := &Adapter{accountID: "signal-primary", poller: poller}

		err := adapter.MarkRead(context.Background(), bridge.ReadReceiptRequest{
			AccountID:    "signal-primary",
			Conversation: bridge.ConversationRef{RemoteID: "signal:+15551110001"},
			Messages:     []bridge.MessageRef{{RemoteID: "0123456789012345678901234567890123456789", SentAt: time.UnixMilli(1700000001000)}},
		})
		var opErr bridge.OpError
		if !errors.As(err, &opErr) || opErr.Class != bridge.FailureTransient {
			t.Fatalf("MarkRead(transient) err = %+v, want FailureTransient", err)
		}
	})
}
