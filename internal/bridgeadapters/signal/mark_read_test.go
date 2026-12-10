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
		if !errors.As(err, &opErr) || opErr.Class != bridge.FailureUnsupported || opErr.Fingerprint != "signal_read_receipt_target_unsupported" || opErr.Dispatch != bridge.DispatchNotCalled {
			t.Fatalf("MarkRead() OpError = %v, want FailureUnsupported with DispatchNotCalled", err)
		}
	})

	t.Run("maps partial unsupported error to DispatchUncertain", func(t *testing.T) {
		p := newFakePoller()
		p.status = signallive.StatusSnapshot{Connected: true, Account: "+15550001111"}
		p.readReceiptErr = &signallive.PartialReadReceiptUnsupportedError{Cause: signallive.ErrReadReceiptTargetUnsupported}
		a := &Adapter{accountID: "signal-primary", poller: p}

		err := a.MarkRead(context.Background(), bridge.ReadReceiptRequest{
			Conversation: bridge.ConversationRef{RemoteID: "signal-group:group-1"},
			Messages: []bridge.MessageRef{
				{RemoteID: "abc", AuthorID: "+15551234567", SentAt: time.UnixMilli(1000)},
				{RemoteID: "received:def", AuthorID: "+15551234567", SentAt: time.UnixMilli(2000)},
			},
		})
		var opErr bridge.OpError
		if !errors.As(err, &opErr) || opErr.Class != bridge.FailureUnsupported || opErr.Dispatch != bridge.DispatchUncertain {
			t.Fatalf("MarkRead(partial unsupported) OpError = %+v, want FailureUnsupported with DispatchUncertain", opErr)
		}
	})

	t.Run("preserves DispatchUncertain when real Bridge encounters mid-batch failure", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		live := &signallive.Bridge{}
		adapter := &Adapter{accountID: "signal-primary", poller: live}
		err := adapter.MarkRead(ctx, bridge.ReadReceiptRequest{
			Conversation: bridge.ConversationRef{RemoteID: "signal:+15551234567"},
			Messages:     []bridge.MessageRef{{RemoteID: "abc", AuthorID: "+15551234567", SentAt: time.UnixMilli(1000)}},
		})
		var opErr bridge.OpError
		if !errors.As(err, &opErr) || opErr.Dispatch != bridge.DispatchNotCalled {
			t.Fatalf("MarkRead(pre-canceled real bridge) = %+v, want DispatchNotCalled", err)
		}

		// Context-aware poller receives SendReadReceiptRequestContext and unknown error maps to DispatchUncertain.
		ctxPoller := &fakeContextReadPoller{
			fakePoller: fakePoller{
				started: make(chan *fakePollerRun, 1),
				status:  signallive.StatusSnapshot{Connected: true, Account: "+15550001111"},
			},
			ctxErr: errors.New("partial failure after batch 1"),
		}
		adapter2 := &Adapter{accountID: "signal-primary", poller: ctxPoller}
		err2 := adapter2.MarkRead(context.Background(), bridge.ReadReceiptRequest{
			Conversation: bridge.ConversationRef{RemoteID: "signal:+15551234567"},
			Messages:     []bridge.MessageRef{{RemoteID: "abc", AuthorID: "+15551234567", SentAt: time.UnixMilli(1000)}},
		})
		if !ctxPoller.called || !errors.As(err2, &opErr) || opErr.Dispatch != bridge.DispatchNotCalled {
			t.Fatalf("ctxPoller called=%v err=%v, want ctx poller called with DispatchNotCalled for non-CommandError", ctxPoller.called, err2)
		}
	})
}

func TestMarkReadClassifiesRateLimitReauthRecipientAndUncertainErrors(t *testing.T) {
	req := bridge.ReadReceiptRequest{
		Conversation: bridge.ConversationRef{RemoteID: "signal:+15551234567"},
		Messages:     []bridge.MessageRef{{RemoteID: "abc", AuthorID: "+15551234567", SentAt: time.UnixMilli(1000)}},
	}

	t.Run("rate limit maps to FailureRateLimited with RetryAt", func(t *testing.T) {
		p := newFakePoller()
		p.status = signallive.StatusSnapshot{Connected: true, Account: "+15550001111"}
		p.readReceiptErr = signallive.NewCommandError("send Signal read receipt: Rate limit exceeded, retry after 90")
		a := &Adapter{accountID: "signal-primary", poller: p}

		before := time.Now()
		err := a.MarkRead(context.Background(), req)
		var opErr bridge.OpError
		if !errors.As(err, &opErr) || opErr.Class != bridge.FailureRateLimited || opErr.Dispatch != bridge.DispatchNotCalled {
			t.Fatalf("MarkRead(rate limit) = %+v, want FailureRateLimited + DispatchNotCalled", err)
		}
		if delta := opErr.RetryAt.Sub(before); delta < 80*time.Second || delta > 100*time.Second {
			t.Fatalf("RetryAt delta = %v, want ~90s", delta)
		}
	})

	t.Run("local auth error maps to FailureReauthRequired", func(t *testing.T) {
		p := newFakePoller()
		p.status = signallive.StatusSnapshot{Connected: true, Account: "+15550001111"}
		p.readReceiptErr = signallive.NewCommandError("send Signal read receipt: Authorization failed!")
		a := &Adapter{accountID: "signal-primary", poller: p}

		err := a.MarkRead(context.Background(), req)
		var opErr bridge.OpError
		if !errors.As(err, &opErr) || opErr.Class != bridge.FailureReauthRequired || opErr.Dispatch != bridge.DispatchNotCalled {
			t.Fatalf("MarkRead(auth) = %+v, want FailureReauthRequired + DispatchNotCalled", err)
		}
	})

	t.Run("unregistered recipient maps to FailureUnsupported", func(t *testing.T) {
		p := newFakePoller()
		p.status = signallive.StatusSnapshot{Connected: true, Account: "+15550001111"}
		p.readReceiptErr = signallive.NewCommandError("send Signal read receipt: User +15551234567 is not registered.")
		a := &Adapter{accountID: "signal-primary", poller: p}

		err := a.MarkRead(context.Background(), req)
		var opErr bridge.OpError
		if !errors.As(err, &opErr) || opErr.Class != bridge.FailureUnsupported || opErr.Dispatch != bridge.DispatchNotCalled {
			t.Fatalf("MarkRead(unregistered recipient) = %+v, want FailureUnsupported + DispatchNotCalled", err)
		}
	})

	t.Run("generic CommandError maps to FailureTransient with DispatchUncertain", func(t *testing.T) {
		p := newFakePoller()
		p.status = signallive.StatusSnapshot{Connected: true, Account: "+15550001111"}
		p.readReceiptErr = signallive.NewCommandError("send Signal read receipt: exit status 1: timed out")
		a := &Adapter{accountID: "signal-primary", poller: p}

		err := a.MarkRead(context.Background(), req)
		var opErr bridge.OpError
		if !errors.As(err, &opErr) || opErr.Class != bridge.FailureTransient || opErr.Dispatch != bridge.DispatchUncertain {
			t.Fatalf("MarkRead(generic cmd) = %+v, want FailureTransient + DispatchUncertain", err)
		}
	})

	t.Run("partial send failure preserves DispatchUncertain even for recipient error", func(t *testing.T) {
		p := newFakePoller()
		p.status = signallive.StatusSnapshot{Connected: true, Account: "+15550001111"}
		p.readReceiptErr = &signallive.PartialReadReceiptSendError{
			Cause: signallive.NewCommandError("send Signal read receipt: User +15559998888 is not registered."),
		}
		a := &Adapter{accountID: "signal-primary", poller: p}

		err := a.MarkRead(context.Background(), req)
		var opErr bridge.OpError
		if !errors.As(err, &opErr) || opErr.Class != bridge.FailureUnsupported || opErr.Dispatch != bridge.DispatchUncertain {
			t.Fatalf("MarkRead(partial recipient error) = %+v, want FailureUnsupported + DispatchUncertain", err)
		}
	})

	t.Run("pre-dispatch partial send error keeps DispatchNotCalled while preserving UnsupportedIDs", func(t *testing.T) {
		p := newFakePoller()
		p.status = signallive.StatusSnapshot{Connected: true, Account: "+15550001111"}
		p.readReceiptErr = &signallive.PartialReadReceiptSendError{
			Cause:          signallive.NewCommandError("HTTP 429 Too Many Requests"),
			UnsupportedIDs: []string{"1700000000000"},
			NotDispatched:  true,
		}
		a := &Adapter{accountID: "signal-primary", poller: p}

		err := a.MarkRead(context.Background(), req)
		var opErr bridge.OpError
		if !errors.As(err, &opErr) || opErr.Class != bridge.FailureRateLimited || opErr.Dispatch != bridge.DispatchNotCalled {
			t.Fatalf("MarkRead(pre-dispatch partial) = %+v, want FailureRateLimited + DispatchNotCalled", err)
		}
		var partial *signallive.PartialReadReceiptSendError
		if !errors.As(err, &partial) || len(partial.UnsupportedReadTargetIDs()) != 1 {
			t.Fatalf("UnsupportedReadTargetIDs lost: %v", err)
		}
	})
}

type fakeContextReadPoller struct {
	fakePoller
	called bool
	ctxErr error
}

func (p *fakeContextReadPoller) SendReadReceiptRequestContext(_ context.Context, _ string, _ []signallive.ReadReceiptTarget) error {
	p.called = true
	return p.ctxErr
}

type blockingStatusPoller struct {
	fakePoller
	entered chan struct{}
	release chan struct{}
}

func (p *blockingStatusPoller) Status() signallive.StatusSnapshot {
	close(p.entered)
	<-p.release
	return p.fakePoller.Status()
}

func TestMarkReadBeginsTrackingBeforeBlockingStatus(t *testing.T) {
	p := &blockingStatusPoller{
		fakePoller: fakePoller{
			started: make(chan *fakePollerRun, 1),
			status:  signallive.StatusSnapshot{Connected: true, Account: "+15550001111"},
		},
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	a := &Adapter{accountID: "signal-primary", poller: p}
	progress := &bridge.ReadReceiptProgress{}
	ctx, cancel := context.WithCancel(bridge.WithReadReceiptProgress(context.Background(), progress))

	done := make(chan error, 1)
	go func() {
		done <- a.MarkRead(ctx, bridge.ReadReceiptRequest{
			Conversation: bridge.ConversationRef{RemoteID: "signal:+15551234567"},
			Messages:     []bridge.MessageRef{{RemoteID: "abc", AuthorID: "+15551234567", SentAt: time.UnixMilli(1000)}},
		})
	}()

	select {
	case <-p.entered:
	case <-time.After(2 * time.Second):
		cancel()
		close(p.release)
		<-done
		t.Fatal("timed out waiting for Status() call")
	}
	wrapped := progress.SealAndWrapError(context.DeadlineExceeded)
	cancel()
	close(p.release)
	<-done

	var partial *bridge.PartialReadReceiptError
	if !errors.As(wrapped, &partial) || !partial.TrackedReadReceiptProgress() {
		t.Fatalf("wrapped = %#v, want PartialReadReceiptError with TrackedReadReceiptProgress=true", wrapped)
	}
	if len(partial.UncertainReadTargetIDs()) != 0 || len(partial.DispatchedReadTargetIDs()) != 0 {
		t.Fatalf("partial IDs = %+v, want none uncertain or dispatched before Status returns", partial)
	}
}

type recoveryAwarePoller struct {
	fakePoller
	ready       bool
	statusCalls int
}

func (p *recoveryAwarePoller) Status() signallive.StatusSnapshot {
	p.statusCalls++
	return p.fakePoller.Status()
}

func (p *recoveryAwarePoller) ReadReceiptStatus() (signallive.StatusSnapshot, bool) {
	if !p.ready {
		return signallive.StatusSnapshot{}, false
	}
	return p.fakePoller.status, true
}

func TestMarkReadFailsFastAndBacksOffWhileRecoveryBusy(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	p := &recoveryAwarePoller{
		fakePoller: fakePoller{
			started: make(chan *fakePollerRun, 1),
			status:  signallive.StatusSnapshot{Connected: true, Account: "+15550001111"},
		},
		ready: false,
	}
	a := &Adapter{
		accountID: "signal-primary",
		poller:    p,
		now:       func() time.Time { return now },
	}
	req := bridge.ReadReceiptRequest{
		Conversation: bridge.ConversationRef{RemoteID: "signal:+15551234567"},
		Messages:     []bridge.MessageRef{{RemoteID: "abc", AuthorID: "+15551234567", SentAt: time.UnixMilli(1000)}},
	}

	wantDelays := []time.Duration{
		10 * time.Second,
		20 * time.Second,
		40 * time.Second,
		60 * time.Second,
		60 * time.Second,
	}
	for i, wantDelay := range wantDelays {
		err := a.MarkRead(context.Background(), req)
		var opErr bridge.OpError
		if !errors.As(err, &opErr) {
			t.Fatalf("attempt %d: MarkRead() = %v, want bridge.OpError", i, err)
		}
		if opErr.Class != bridge.FailureTransient ||
			opErr.Dispatch != bridge.DispatchNotCalled ||
			opErr.Fingerprint != "signal_mark_read_recovery_busy" {
			t.Fatalf("attempt %d: OpError = %+v, want transient + not_dispatched + recovery_busy", i, opErr)
		}
		if gotDelay := opErr.RetryAt.Sub(now); gotDelay != wantDelay {
			t.Fatalf("attempt %d: RetryAt delay = %v, want %v", i, gotDelay, wantDelay)
		}
	}
	if p.statusCalls != 0 {
		t.Fatalf("blocking Status() called %d times, want 0", p.statusCalls)
	}

	// Once recovery completes, MarkRead succeeds and resets backoff streak.
	p.ready = true
	if err := a.MarkRead(context.Background(), req); err != nil {
		t.Fatalf("MarkRead after recovery = %v", err)
	}
	p.ready = false
	err := a.MarkRead(context.Background(), req)
	var opErr bridge.OpError
	if !errors.As(err, &opErr) || opErr.RetryAt.Sub(now) != 10*time.Second {
		t.Fatalf("after reset MarkRead() = %+v, want 10s initial backoff", opErr)
	}
}
