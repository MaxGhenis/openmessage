package web

import (
	"fmt"
	"sync"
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

func TestEventBrokerTypingKeysKeepDistinctGroupSendersAndMedia(t *testing.T) {
	broker := NewEventBroker()
	id, ch := broker.Subscribe()
	defer broker.Unsubscribe(id)

	broker.PublishTypingWithMedia("group-1", "Alice", "+15551110001", true, "")
	broker.PublishTypingWithMedia("group-1", "Bob", "+15551110002", true, "audio")

	events := collectBrokerEvents(ch, 50*time.Millisecond)
	if len(events) != 2 {
		t.Fatalf("captured %d events (%+v), want 2 distinct group typing events", len(events), events)
	}
	if events[0].SenderName != "Alice" || events[1].SenderName != "Bob" || events[1].Media != "audio" {
		t.Fatalf("unexpected typing events: %+v", events)
	}
}

func TestEventSubscriberEnqueueMovesUpdatedKeyToTailPreservingOrder(t *testing.T) {
	sub := &eventSubscriber{
		notify:  make(chan struct{}, 1),
		done:    make(chan struct{}),
		pending: make(map[string]StreamEvent),
	}
	typingTrue := true
	typingFalse := false

	// Phone number variations and JID suffixes must coalesce to the same actor key.
	sub.enqueue(StreamEvent{Type: EventTypeTyping, ConversationID: "c1", SenderName: "Alice", SenderNumber: "+1 (555) 111-0001", Typing: &typingTrue})
	sub.enqueue(StreamEvent{Type: EventTypeMessages, ConversationID: "c1"})
	sub.enqueue(StreamEvent{Type: EventTypeTyping, ConversationID: "c1", SenderNumber: "15551110001@s.whatsapp.net", Typing: &typingFalse})
	sub.enqueue(StreamEvent{Type: EventTypeTyping, ConversationID: "c1", SenderName: "Alice", SenderNumber: "5551110001", Typing: &typingTrue})

	var events []StreamEvent
	for {
		evt, ok := sub.next()
		if !ok {
			break
		}
		events = append(events, evt)
	}
	if len(events) != 2 {
		t.Fatalf("captured %d events (%+v), want 2 (messages then newer typing:true)", len(events), events)
	}
	if events[0].Type != EventTypeMessages || events[1].Type != EventTypeTyping || events[1].Typing == nil || !*events[1].Typing {
		t.Fatalf("event order = %+v, want [messages, typing:true]", events)
	}

	// Distinct LIDs and non-phone JIDs/colon IDs must stay distinct from phone numbers and each other.
	lidKey := streamEventKey(StreamEvent{Type: EventTypeTyping, ConversationID: "g1", SenderNumber: "15551110001@lid"})
	phoneKey := streamEventKey(StreamEvent{Type: EventTypeTyping, ConversationID: "g1", SenderNumber: "+15551110001"})
	if lidKey == phoneKey {
		t.Fatalf("LID key %q unexpectedly collided with phone key %q", lidKey, phoneKey)
	}
	sipA := streamEventKey(StreamEvent{Type: EventTypeTyping, ConversationID: "g1", SenderNumber: "sip:alice@example.com"})
	sipB := streamEventKey(StreamEvent{Type: EventTypeTyping, ConversationID: "g1", SenderNumber: "sip:bob@example.com"})
	if sipA == sipB || sipA != "typing:g1:id:sip:alice@example.com" {
		t.Fatalf("SIP colon keys collided or stripped unexpectedly: sipA=%q sipB=%q", sipA, sipB)
	}
	schemeA := streamEventKey(StreamEvent{Type: EventTypeTyping, ConversationID: "g1", SenderNumber: "scheme:alice"})
	schemeB := streamEventKey(StreamEvent{Type: EventTypeTyping, ConversationID: "g1", SenderNumber: "scheme:bob"})
	if schemeA == schemeB || schemeA != "typing:g1:raw:scheme:alice" {
		t.Fatalf("colon IDs collided unexpectedly: schemeA=%q schemeB=%q", schemeA, schemeB)
	}
}

func TestEventSubscriberOverflowWithTypingEmitsGlobalTypingClear(t *testing.T) {
	sub := &eventSubscriber{
		notify:  make(chan struct{}, 1),
		done:    make(chan struct{}),
		pending: make(map[string]StreamEvent),
	}
	typingTrue := true

	sub.enqueue(StreamEvent{Type: EventTypeTyping, ConversationID: "c-stale", SenderName: "Alice", SenderNumber: "+15551110001", Typing: &typingTrue})
	for i := 0; i < subscriberMaxPending+32; i++ {
		sub.enqueue(StreamEvent{Type: EventTypeMessages, ConversationID: fmt.Sprintf("c-%d", i)})
	}

	var events []StreamEvent
	for {
		evt, ok := sub.next()
		if !ok {
			break
		}
		events = append(events, evt)
	}
	var sawTypingReset bool
	for _, evt := range events {
		if evt.Type == EventTypeTyping && evt.ConversationID == "" && evt.Typing != nil && !*evt.Typing {
			sawTypingReset = true
		}
	}
	if !sawTypingReset {
		t.Fatalf("overflow events = %+v, want global typing reset event", events)
	}
}

func TestPublishTypingStateDropsExpiredAndSupersededUpdates(t *testing.T) {
	broker := NewEventBroker()
	id, ch := broker.Subscribe()
	defer broker.Unsubscribe(id)

	nowMS := time.Now().UnixMilli()

	// Already expired typing start is dropped.
	broker.PublishTypingState("c1", "Alice", "+15551110001", true, "", nowMS-15_000, nowMS-1000)

	// Valid stop at t=nowMS-500 clears Alice, so a delayed start from t=nowMS-1000 must not resurrect.
	broker.PublishTypingState("c1", "Alice", "+15551110001", false, "", nowMS-500, 0)
	// Delayed start superseded by stop is dropped.
	broker.PublishTypingState("c1", "Alice", "+15551110001", true, "", nowMS-1000, nowMS+8000)
	stopEvents := collectBrokerEvents(ch, 50*time.Millisecond)
	if len(stopEvents) != 1 || stopEvents[0].Typing == nil || *stopEvents[0].Typing {
		t.Fatalf("after stop + delayed start captured %+v, want 1 clear event", stopEvents)
	}

	// A fresher start after clear is delivered with remaining TTL, and an older stop does not kill it.
	broker.PublishTypingState("c1", "Alice", "+15551110001", true, "audio", nowMS, nowMS+9000)
	broker.PublishTypingState("c1", "Alice", "+15551110001", false, "", nowMS-100, 0)

	events := collectBrokerEvents(ch, 50*time.Millisecond)
	if len(events) != 1 {
		t.Fatalf("captured %d events (%+v), want 1 (fresh audio start only)", len(events), events)
	}
	if events[0].Typing == nil || !*events[0].Typing || events[0].Media != "audio" || events[0].TTLMS <= 0 {
		t.Fatalf("events[0] = %+v, want fresh audio start with positive TTLMS", events[0])
	}

	// prepareTypingSSEEvent drops frames that expired while queued in subscriber buffer.
	typingTrue := true
	if _, keep := prepareTypingSSEEvent(StreamEvent{
		Type:      EventTypeTyping,
		Typing:    &typingTrue,
		ExpiresAt: nowMS - 1,
	}, nowMS); keep {
		t.Fatal("prepareTypingSSEEvent kept expired typing start")
	}
	prepared, keep := prepareTypingSSEEvent(StreamEvent{
		Type:      EventTypeTyping,
		Typing:    &typingTrue,
		ExpiresAt: nowMS + 4500,
	}, nowMS)
	if !keep || prepared.TTLMS != 4500 {
		t.Fatalf("prepareTypingSSEEvent() = (%+v, %v), want TTLMS=4500, keep=true", prepared, keep)
	}
}

func TestEventSubscriberAndBrokerPreserveNewestTypingUnderSlowSubscriber(t *testing.T) {
	// 1. Direct subscriber queue never replaces a newer pending typing stop with an older start.
	sub := &eventSubscriber{
		out:     make(chan StreamEvent, 1),
		notify:  make(chan struct{}, 1),
		done:    make(chan struct{}),
		pending: make(map[string]StreamEvent),
	}
	typingTrue := true
	typingFalse := false
	sub.enqueue(StreamEvent{Type: EventTypeTyping, ConversationID: "c1", SenderNumber: "+15551110001", Typing: &typingFalse, Timestamp: 2000})
	sub.enqueue(StreamEvent{Type: EventTypeTyping, ConversationID: "c1", SenderNumber: "+15551110001", Typing: &typingTrue, Timestamp: 1000})

	evt, ok := sub.next()
	if !ok || evt.Typing == nil || *evt.Typing || evt.Timestamp != 2000 {
		t.Fatalf("sub.next() = (%+v, %v), want newer stop ts=2000", evt, ok)
	}

	// 2. Concurrent PublishTypingState calls with out-of-order goroutine scheduling never allow
	// an older start to land behind a newer stop on a slow subscriber.
	for iter := 0; iter < 50; iter++ {
		broker := NewEventBroker()
		id, ch := broker.Subscribe()
		nowMS := time.Now().UnixMilli()
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			broker.PublishTypingState("c1", "Alice", "+15551110001", true, "", nowMS+100, nowMS+10_000)
		}()
		go func() {
			defer wg.Done()
			broker.PublishTypingState("c1", "Alice", "+15551110001", false, "", nowMS+200, 0)
		}()
		wg.Wait()

		events := collectBrokerEvents(ch, 15*time.Millisecond)
		broker.Unsubscribe(id)
		if len(events) == 0 {
			t.Fatalf("iter %d: expected stop event, got none", iter)
		}
		last := events[len(events)-1]
		if last.Typing == nil || *last.Typing {
			t.Fatalf("iter %d: final SSE typing state = %+v, want stop (false)", iter, events)
		}
	}
}

func TestPublishTypingStateSameMillisecondTiePrefersStop(t *testing.T) {
	nowMS := time.Now().UnixMilli()
	expiresMS := nowMS + 10_000

	t.Run("actor clear stop then start", func(t *testing.T) {
		broker := NewEventBroker()
		id, ch := broker.Subscribe()
		defer broker.Unsubscribe(id)

		broker.PublishTypingState("c1", "Alice", "+15551110001", false, "", nowMS, 0)
		broker.PublishTypingState("c1", "Alice", "+15551110001", true, "", nowMS, expiresMS)
		broker.PublishConversations()

		var got []StreamEvent
		for evt := range ch {
			if evt.Type == EventTypeConversations {
				break
			}
			got = append(got, evt)
		}
		if len(got) != 1 || got[0].Typing == nil || *got[0].Typing {
			t.Fatalf("events = %+v, want single stop event", got)
		}
	})

	t.Run("actor clear start then stop", func(t *testing.T) {
		broker := NewEventBroker()
		id, ch := broker.Subscribe()
		defer broker.Unsubscribe(id)

		broker.PublishTypingState("c1", "Alice", "+15551110001", true, "", nowMS, expiresMS)
		broker.PublishTypingState("c1", "Alice", "+15551110001", false, "", nowMS, 0)
		broker.PublishConversations()

		var got []StreamEvent
		for evt := range ch {
			if evt.Type == EventTypeConversations {
				break
			}
			got = append(got, evt)
		}
		if len(got) == 0 || got[len(got)-1].Typing == nil || *got[len(got)-1].Typing {
			t.Fatalf("events = %+v, want final event to be stop", got)
		}
	})

	t.Run("conversation clear stop then start", func(t *testing.T) {
		broker := NewEventBroker()
		id, ch := broker.Subscribe()
		defer broker.Unsubscribe(id)

		broker.PublishTypingState("c1", "", "", false, "", nowMS, 0)
		broker.PublishTypingState("c1", "Bob", "+15551110002", true, "", nowMS, expiresMS)
		broker.PublishConversations()

		var got []StreamEvent
		for evt := range ch {
			if evt.Type == EventTypeConversations {
				break
			}
			got = append(got, evt)
		}
		if len(got) != 1 || got[0].Typing == nil || *got[0].Typing {
			t.Fatalf("events = %+v, want single conversation stop event", got)
		}
	})

	t.Run("global clear stop then start", func(t *testing.T) {
		broker := NewEventBroker()
		id, ch := broker.Subscribe()
		defer broker.Unsubscribe(id)

		broker.PublishTypingState("", "", "", false, "", nowMS, 0)
		broker.PublishTypingState("c1", "Bob", "+15551110002", true, "", nowMS, expiresMS)
		broker.PublishConversations()

		var got []StreamEvent
		for evt := range ch {
			if evt.Type == EventTypeConversations {
				break
			}
			got = append(got, evt)
		}
		if len(got) != 1 || got[0].Typing == nil || *got[0].Typing {
			t.Fatalf("events = %+v, want single global stop event", got)
		}
	})
}

func TestEventSubscriberEnqueueKeepsNonTypingPositionInQueue(t *testing.T) {
	sub := &eventSubscriber{
		notify:  make(chan struct{}, 1),
		done:    make(chan struct{}),
		pending: make(map[string]StreamEvent),
	}

	sub.enqueue(StreamEvent{Type: EventTypeMessages, ConversationID: "c-busy", SenderName: "first"})
	sub.enqueue(StreamEvent{Type: EventTypeMessages, ConversationID: "c-waiting"})
	sub.enqueue(StreamEvent{Type: EventTypeMessages, ConversationID: "c-busy", SenderName: "second"})

	var events []StreamEvent
	for {
		evt, ok := sub.next()
		if !ok {
			break
		}
		events = append(events, evt)
	}
	if len(events) != 2 {
		t.Fatalf("captured %d events (%+v), want 2", len(events), events)
	}
	if events[0].ConversationID != "c-busy" || events[0].SenderName != "second" || events[1].ConversationID != "c-waiting" {
		t.Fatalf("event order = %+v, want [c-busy(second), c-waiting]", events)
	}
}
