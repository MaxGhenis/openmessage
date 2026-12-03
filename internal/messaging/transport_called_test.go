package messaging

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/maxghenis/openmessage/internal/bridge"
)

// TestDeliveryFromItemCarriesTransportCalledAt: the transport-call marker
// reaches every service read that the send tools report from. It is zero
// before the transport call, set (and equal across Get, ListPending and an
// idempotent replay) while the call runs, and zero again once the attempt
// ends confirmed, uncertain or rejected.
func TestDeliveryFromItemCarriesTransportCalledAt(t *testing.T) {
	outcomes := []struct {
		name  string
		step  sendStep
		final OutboxState
	}{
		{"confirmed", sendStep{result: bridge.SendResult{RemoteMessageID: "remote-1"}}, OutboxConfirmed},
		{"uncertain", sendStep{err: bridge.OpError{
			Class: bridge.FailureTransient, Operation: "send_text", Dispatch: bridge.DispatchUncertain,
			Cause: errors.New("connection dropped mid-send"),
		}}, OutboxUncertain},
		{"rejected", sendStep{err: bridge.OpError{
			Class: bridge.FailureUnsupported, Operation: "send_text", Cause: errors.New("refused"),
		}}, OutboxRejected},
	}
	for _, outcome := range outcomes {
		t.Run(outcome.name, func(t *testing.T) {
			clock := newManualClock(messagingTestTime)
			store := openMessagingTestStore(t, clock.Now())
			sender := &scriptedTextSender{steps: []sendStep{outcome.step}}
			registry := newScriptedRegistry("scripted", sender)
			registry.setAvailable(true)
			service := newMessagingTestService(t, store, registry, clock)
			command := SendTextCommand{CommonCommand: testCommonCommand("key-called-" + outcome.name), Body: "carry the marker"}
			submission := mustSendText(t, service, command)
			if !submission.TransportCalledAt.IsZero() {
				t.Fatalf("fresh submission TransportCalledAt = %v, want zero", submission.TransportCalledAt)
			}
			before, err := service.Get(context.Background(), submission.OutboxID)
			if err != nil {
				t.Fatalf("Get(before): %v", err)
			}
			if before.TransportCalled() || before.InFlight() {
				t.Fatalf("queued delivery reports a transport call: %+v", before)
			}

			var during Delivery
			var duringPending []PendingDelivery
			var duringReplay Submission
			var readErr error
			sender.onSend = func() {
				during, readErr = service.Get(context.Background(), submission.OutboxID)
				if readErr != nil {
					return
				}
				duringPending, readErr = service.ListPending(context.Background(), ListPendingQuery{Limit: 10})
				if readErr != nil {
					return
				}
				duringReplay, readErr = service.SendText(context.Background(), command)
			}
			if _, err := service.DispatchDue(context.Background(), 4); err != nil {
				t.Fatalf("DispatchDue(): %v", err)
			}
			if readErr != nil {
				t.Fatalf("read during the transport call: %v", readErr)
			}
			row := mustOutboxItem(t, service, submission.OutboxID)
			if during.State != OutboxDispatching || !during.InFlight() {
				t.Fatalf("delivery during the call = %+v, want dispatching and in flight", during)
			}
			if !during.TransportCalledAt.Equal(clock.Now()) {
				t.Fatalf("TransportCalledAt = %v, want the marker instant %v", during.TransportCalledAt, clock.Now())
			}
			if len(duringPending) != 1 || !duringPending[0].TransportCalledAt.Equal(during.TransportCalledAt) {
				t.Fatalf("pending during the call = %+v, want the same marker", duringPending)
			}
			if !duringReplay.Deduplicated || !duringReplay.TransportCalledAt.Equal(during.TransportCalledAt) {
				t.Fatalf("replay during the call = %+v, want the same marker", duringReplay)
			}

			after, err := service.Get(context.Background(), submission.OutboxID)
			if err != nil {
				t.Fatalf("Get(after): %v", err)
			}
			if after.State != outcome.final || row.State != outcome.final {
				t.Fatalf("final state = %s (row %s), want %s", after.State, row.State, outcome.final)
			}
			if after.TransportCalled() || after.InFlight() || row.TransportCalledAtMS != nil {
				t.Fatalf("finished delivery still reports a transport call: %+v (row marker %v)", after, row.TransportCalledAtMS)
			}
		})
	}
}

// TestWaitKeepsTheLastObservedDeliveryOnError: when a read fails after an
// earlier one succeeded, Wait returns the delivery it last read rather than a
// zero value, so a caller never falls back to an older state than one it
// already saw.
func TestWaitKeepsTheLastObservedDeliveryOnError(t *testing.T) {
	clock := newManualClock(messagingTestTime)
	store := openMessagingTestStore(t, clock.Now())
	registry := newScriptedRegistry("scripted", &scriptedTextSender{})
	service := newMessagingTestService(t, store, registry, clock)
	service.pollDelay = time.Hour // only a change signal wakes the poll
	submission := mustSendText(t, service, SendTextCommand{CommonCommand: testCommonCommand("key-wait-last"), Body: "never dispatched"})

	type waited struct {
		delivery Delivery
		err      error
	}
	result := make(chan waited, 1)
	go func() {
		delivery, err := service.Wait(context.Background(), submission.OutboxID)
		result <- waited{delivery, err}
	}()
	// Let the first read land, then fail every later one and wake the poll.
	time.Sleep(200 * time.Millisecond)
	if err := store.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	service.signalChange()
	select {
	case got := <-result:
		if got.err == nil {
			t.Fatalf("Wait after the store closed returned no error: %+v", got.delivery)
		}
		if got.delivery.OutboxID != submission.OutboxID || got.delivery.State != OutboxQueued {
			t.Fatalf("Wait returned %+v with %v, want the queued delivery it read first", got.delivery, got.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Wait did not return after a failed read")
	}
}
