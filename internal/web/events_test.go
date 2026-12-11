package web

import (
	"fmt"
	"testing"
	"time"
)

func collectBrokerEvents(ch <-chan StreamEvent, quiet time.Duration) []StreamEvent {
	events := make([]StreamEvent, 0)
	timer := time.NewTimer(quiet)
	defer timer.Stop()

	for {
		select {
		case evt := <-ch:
			events = append(events, evt)
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(quiet)
		case <-timer.C:
			return events
		}
	}
}

func TestEventSubscriberCollapsePreservesLatestStatusAndGlobalRefreshes(t *testing.T) {
	connected := false
	sub := &eventSubscriber{
		pending: map[string]StreamEvent{
			EventTypeStatus: {Type: EventTypeStatus, Connected: &connected},
			streamEventKey(StreamEvent{Type: EventTypeMessages, ConversationID: "c1"}): {Type: EventTypeMessages, ConversationID: "c1"},
			streamEventKey(StreamEvent{Type: EventTypeDrafts, ConversationID: "c2"}):   {Type: EventTypeDrafts, ConversationID: "c2"},
		},
		order: []string{
			EventTypeStatus,
			streamEventKey(StreamEvent{Type: EventTypeMessages, ConversationID: "c1"}),
			streamEventKey(StreamEvent{Type: EventTypeDrafts, ConversationID: "c2"}),
		},
	}

	sub.collapseLocked(StreamEvent{Type: EventTypeMessages, ConversationID: "c9"})

	if len(sub.order) != 4 {
		t.Fatalf("collapsed order length = %d, want 4", len(sub.order))
	}
	if sub.order[0] != EventTypeStatus {
		t.Fatalf("first collapsed event key = %q, want %q", sub.order[0], EventTypeStatus)
	}
	if evt, ok := sub.pending[EventTypeStatus]; !ok || evt.Connected == nil || *evt.Connected {
		t.Fatalf("collapsed status event = %+v, want connected=false", evt)
	}
	if evt, ok := sub.pending[EventTypeConversations]; !ok || evt.Type != EventTypeConversations {
		t.Fatalf("collapsed conversations event missing: %+v", evt)
	}
	if evt, ok := sub.pending[streamEventKey(StreamEvent{Type: EventTypeMessages})]; !ok || evt.ConversationID != "" {
		t.Fatalf("collapsed global messages event = %+v, want empty conversation", evt)
	}
	if evt, ok := sub.pending[streamEventKey(StreamEvent{Type: EventTypeDrafts})]; !ok || evt.ConversationID != "" {
		t.Fatalf("collapsed global drafts event = %+v, want empty conversation", evt)
	}
}

func TestEventSubscriberCollapsePreservesReadReceiptFailed(t *testing.T) {
	sub := &eventSubscriber{
		pending: make(map[string]StreamEvent),
	}
	sub.collapseLocked(StreamEvent{Type: EventTypeReadReceiptFailed, ConversationID: "c1"})
	sub.collapseLocked(StreamEvent{Type: EventTypeMessages, ConversationID: "c1"})
	sub.collapseLocked(StreamEvent{Type: EventTypeReadReceiptFailed, ConversationID: "c2"})

	if _, ok := sub.pending[streamEventKey(StreamEvent{Type: EventTypeReadReceiptFailed, ConversationID: "c1"})]; !ok {
		t.Fatalf("collapse dropped c1 read_receipt_failed: %+v", sub.pending)
	}
	if _, ok := sub.pending[streamEventKey(StreamEvent{Type: EventTypeReadReceiptFailed, ConversationID: "c2"})]; !ok {
		t.Fatalf("collapse dropped c2 read_receipt_failed: %+v", sub.pending)
	}
}

func TestEventSubscriberCollapseTrimsOldestReadReceiptFailed(t *testing.T) {
	sub := &eventSubscriber{
		pending: make(map[string]StreamEvent),
	}
	// Pre-populate more failures than subscriberMaxPending can hold alongside Status+global events.
	total := subscriberMaxPending + 10
	for i := 0; i < total; i++ {
		sub.collapseLocked(StreamEvent{
			Type:           EventTypeReadReceiptFailed,
			ConversationID: fmt.Sprintf("conv-%03d", i),
		})
	}
	incomingKey := streamEventKey(StreamEvent{Type: EventTypeReadReceiptFailed, ConversationID: "conv-newest"})
	sub.collapseLocked(StreamEvent{
		Type:           EventTypeReadReceiptFailed,
		ConversationID: "conv-newest",
	})

	if _, ok := sub.pending[incomingKey]; !ok {
		t.Fatalf("collapse dropped newest read_receipt_failed %q", incomingKey)
	}
	oldestKey := streamEventKey(StreamEvent{Type: EventTypeReadReceiptFailed, ConversationID: "conv-000"})
	if _, ok := sub.pending[oldestKey]; ok {
		t.Fatalf("collapse kept oldest read_receipt_failed %q instead of trimming oldest", oldestKey)
	}
	if len(sub.order) != subscriberMaxPending {
		t.Fatalf("collapsed len(order) = %d, want %d", len(sub.order), subscriberMaxPending)
	}
}

func TestEventSubscriberEnqueueRefreshPreservesNewestReadReceiptFailedOnCollapse(t *testing.T) {
	sub := &eventSubscriber{
		pending: make(map[string]StreamEvent),
	}
	// Fill queue below overflow threshold with 120 failures.
	for i := 0; i < 120; i++ {
		sub.enqueue(StreamEvent{
			Type:           EventTypeReadReceiptFailed,
			ConversationID: fmt.Sprintf("conv-%03d", i),
			Timestamp:      1,
		})
	}
	// Refresh conv-000 so it becomes newest before overflow collapse.
	sub.enqueue(StreamEvent{
		Type:           EventTypeReadReceiptFailed,
		ConversationID: "conv-000",
		Timestamp:      2,
	})
	// Push beyond subscriberMaxPending to trigger collapseLocked.
	for i := 120; i < subscriberMaxPending+10; i++ {
		sub.enqueue(StreamEvent{
			Type:           EventTypeReadReceiptFailed,
			ConversationID: fmt.Sprintf("conv-%03d", i),
			Timestamp:      3,
		})
	}

	refreshedKey := streamEventKey(StreamEvent{Type: EventTypeReadReceiptFailed, ConversationID: "conv-000"})
	got, ok := sub.pending[refreshedKey]
	if !ok {
		t.Fatalf("collapse dropped refreshed read_receipt_failed %q", refreshedKey)
	}
	if got.Timestamp != 2 {
		t.Fatalf("refreshed event Timestamp = %d, want 2", got.Timestamp)
	}
	oldestKey := streamEventKey(StreamEvent{Type: EventTypeReadReceiptFailed, ConversationID: "conv-001"})
	if _, ok := sub.pending[oldestKey]; ok {
		t.Fatalf("collapse kept unrefreshed oldest %q instead of trimming it", oldestKey)
	}
}

func TestEventBrokerRejectsNewestSubscriberAtLimit(t *testing.T) {
	b := NewEventBroker()
	ids := make([]int, 0, maxEventSubscribers)
	for i := 0; i < maxEventSubscribers; i++ {
		id, _, ok := b.TrySubscribe()
		if !ok {
			t.Fatalf("subscriber %d rejected before limit", i)
		}
		ids = append(ids, id)
	}
	if _, _, ok := b.TrySubscribe(); ok {
		t.Fatal("subscriber above limit accepted")
	}
	b.Unsubscribe(ids[0])
	if _, _, ok := b.TrySubscribe(); !ok {
		t.Fatal("subscriber rejected after slot released")
	}
	for _, id := range ids[1:] {
		b.Unsubscribe(id)
	}
}

func TestEventBrokerOverflowFallsBackToGlobalRefresh(t *testing.T) {
	broker := NewEventBroker()
	id, ch := broker.Subscribe()
	defer broker.Unsubscribe(id)

	for i := 0; i < subscriberMaxPending+32; i++ {
		broker.PublishMessages(fmt.Sprintf("c-%d", i))
	}

	events := collectBrokerEvents(ch, 100*time.Millisecond)
	if len(events) == 0 {
		t.Fatal("expected at least one event from broker")
	}

	var (
		sawGlobalConversations bool
		sawGlobalMessages      bool
		sawGlobalDrafts        bool
	)
	for _, evt := range events {
		if evt.Type == EventTypeConversations {
			sawGlobalConversations = true
		}
		if evt.Type == EventTypeMessages && evt.ConversationID == "" {
			sawGlobalMessages = true
		}
		if evt.Type == EventTypeDrafts && evt.ConversationID == "" {
			sawGlobalDrafts = true
		}
	}

	if !sawGlobalConversations || !sawGlobalMessages || !sawGlobalDrafts {
		t.Fatalf("overflow events = %+v, want global conversations/messages/drafts refreshes", events)
	}
}
