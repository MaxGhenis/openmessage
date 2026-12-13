package web

import (
	"strings"
	"sync"
	"time"
)

const (
	EventTypeConversations = "conversations"
	EventTypeDrafts        = "drafts"
	EventTypeHeartbeat     = "heartbeat"
	EventTypeMessages      = "messages"
	EventTypeStatus        = "status"
	EventTypeTyping        = "typing"

	subscriberChannelBuffer = 8
	subscriberMaxPending    = 128
	maxEventSubscribers     = 32

	defaultTypingEventTTL      = 12 * time.Second
	typingWatermarkMaxEntries  = 256
	typingWatermarkRetentionMS = 60_000
)

// StreamEvent is a small invalidation payload pushed to connected browsers.
type StreamEvent struct {
	Type           string `json:"type"`
	ConversationID string `json:"conversation_id,omitempty"`
	Connected      *bool  `json:"connected,omitempty"`
	SenderName     string `json:"sender_name,omitempty"`
	SenderNumber   string `json:"sender_number,omitempty"`
	Timestamp      int64  `json:"timestamp,omitempty"`
	ExpiresAt      int64  `json:"expires_at,omitempty"`
	TTLMS          int64  `json:"ttl_ms,omitempty"`
	Typing         *bool  `json:"typing,omitempty"`
	Media          string `json:"media,omitempty"`
}

type eventSubscriber struct {
	out    chan StreamEvent
	notify chan struct{}
	done   chan struct{}

	mu      sync.Mutex
	order   []string
	pending map[string]StreamEvent
}

func newEventSubscriber() *eventSubscriber {
	sub := &eventSubscriber{
		out:     make(chan StreamEvent, subscriberChannelBuffer),
		notify:  make(chan struct{}, 1),
		done:    make(chan struct{}),
		pending: make(map[string]StreamEvent),
	}
	go sub.run()
	return sub
}

func (s *eventSubscriber) run() {
	for {
		select {
		case <-s.notify:
			for {
				evt, ok := s.next()
				if !ok {
					break
				}
				select {
				case s.out <- evt:
				case <-s.done:
					return
				}
			}
		case <-s.done:
			return
		}
	}
}

func (s *eventSubscriber) enqueue(evt StreamEvent) {
	key := streamEventKey(evt)

	s.mu.Lock()
	if existing, exists := s.pending[key]; exists {
		if evt.Type == EventTypeTyping {
			if evt.Timestamp > 0 && existing.Timestamp > 0 && evt.Timestamp < existing.Timestamp {
				s.mu.Unlock()
				return
			}
			for i, existingKey := range s.order {
				if existingKey == key {
					s.order = append(s.order[:i], s.order[i+1:]...)
					break
				}
			}
			s.order = append(s.order, key)
		}
	} else {
		s.order = append(s.order, key)
	}
	s.pending[key] = evt
	if len(s.order) > subscriberMaxPending {
		s.collapseLocked(evt)
	}
	s.mu.Unlock()

	select {
	case s.notify <- struct{}{}:
	default:
	}
}

func (s *eventSubscriber) next() (StreamEvent, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if len(s.order) == 0 {
		return StreamEvent{}, false
	}
	key := s.order[0]
	s.order = s.order[1:]
	evt := s.pending[key]
	delete(s.pending, key)
	return evt, true
}

func (s *eventSubscriber) collapseLocked(incoming StreamEvent) {
	statusEvt, hasStatus := s.pending[EventTypeStatus]
	if incoming.Type == EventTypeStatus {
		statusEvt = incoming
		hasStatus = true
	}
	hasTyping := incoming.Type == EventTypeTyping
	if !hasTyping {
		for _, evt := range s.pending {
			if evt.Type == EventTypeTyping {
				hasTyping = true
				break
			}
		}
	}

	s.order = s.order[:0]
	s.pending = make(map[string]StreamEvent)
	if hasStatus {
		s.pending[EventTypeStatus] = statusEvt
		s.order = append(s.order, EventTypeStatus)
	}
	s.pending[EventTypeConversations] = StreamEvent{Type: EventTypeConversations}
	s.pending[streamEventKey(StreamEvent{Type: EventTypeMessages})] = StreamEvent{Type: EventTypeMessages}
	s.pending[streamEventKey(StreamEvent{Type: EventTypeDrafts})] = StreamEvent{Type: EventTypeDrafts}
	s.order = append(s.order, EventTypeConversations, streamEventKey(StreamEvent{Type: EventTypeMessages}), streamEventKey(StreamEvent{Type: EventTypeDrafts}))
	if hasTyping {
		typingResetKey := streamEventKey(StreamEvent{Type: EventTypeTyping})
		typingFalse := false
		s.pending[typingResetKey] = StreamEvent{Type: EventTypeTyping, Typing: &typingFalse}
		s.order = append(s.order, typingResetKey)
	}
}

func (s *eventSubscriber) close() {
	close(s.done)
}

func streamEventKey(evt StreamEvent) string {
	switch evt.Type {
	case EventTypeMessages, EventTypeDrafts:
		return evt.Type + ":" + evt.ConversationID
	case EventTypeTyping:
		if strings.TrimSpace(evt.ConversationID) == "" {
			return EventTypeTyping
		}
		return evt.Type + ":" + evt.ConversationID + ":" + normalizeTypingActorKey(evt.SenderNumber, evt.SenderName)
	default:
		return evt.Type
	}
}

func stripNumericDeviceSuffix(value string) string {
	head, suffix, hasColon := strings.Cut(value, ":")
	if !hasColon || suffix == "" || strings.Contains(suffix, ":") {
		return value
	}
	for _, r := range suffix {
		if r < '0' || r > '9' {
			return value
		}
	}
	return head
}

func normalizeTypingActorKey(senderNumber, senderName string) string {
	rawNum := strings.ToLower(strings.TrimSpace(senderNumber))
	if rawNum != "" {
		if user, domain, hasAt := strings.Cut(rawNum, "@"); hasAt {
			user = stripNumericDeviceSuffix(user)
			if domain != "s.whatsapp.net" && domain != "c.us" {
				return "id:" + user + "@" + domain
			}
			rawNum = user
		} else {
			rawNum = stripNumericDeviceSuffix(rawNum)
		}
		hasLetter := false
		var digits strings.Builder
		for _, r := range rawNum {
			if r >= '0' && r <= '9' {
				digits.WriteRune(r)
			} else if r >= 'a' && r <= 'z' {
				hasLetter = true
				break
			}
		}
		if !hasLetter && digits.Len() >= 7 {
			norm := digits.String()
			if len(norm) == 11 && norm[0] == '1' {
				norm = norm[1:]
			}
			return "phone:" + norm
		}
		return "raw:" + strings.ToLower(strings.TrimSpace(senderNumber))
	}
	if name := strings.ToLower(strings.TrimSpace(senderName)); name != "" {
		return "name:" + name
	}
	return "__peer__"
}

type typingWatermark struct {
	lastEventMS int64
	lastStartMS int64
	clearedAtMS int64
	updatedAtMS int64
}

// EventBroker fans out lightweight invalidation events to SSE subscribers.
type EventBroker struct {
	mu          sync.RWMutex
	nextID      int
	subscribers map[int]*eventSubscriber

	typingMu          sync.Mutex
	typingGlobalClear int64
	typingConvClears  map[string]int64
	typingActors      map[string]typingWatermark
}

func NewEventBroker() *EventBroker {
	return &EventBroker{
		subscribers:      make(map[int]*eventSubscriber),
		typingConvClears: make(map[string]int64),
		typingActors:     make(map[string]typingWatermark),
	}
}

func (b *EventBroker) Subscribe() (int, <-chan StreamEvent) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.subscribeLocked()
}

func (b *EventBroker) TrySubscribe() (int, <-chan StreamEvent, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.subscribers) >= maxEventSubscribers {
		return 0, nil, false
	}

	id, ch := b.subscribeLocked()
	return id, ch, true
}

func (b *EventBroker) subscribeLocked() (int, <-chan StreamEvent) {
	id := b.nextID
	b.nextID++
	sub := newEventSubscriber()
	b.subscribers[id] = sub
	return id, sub.out
}

func (b *EventBroker) Unsubscribe(id int) {
	b.mu.Lock()
	sub := b.subscribers[id]
	delete(b.subscribers, id)
	b.mu.Unlock()
	if sub != nil {
		sub.close()
	}
}

func (b *EventBroker) Publish(evt StreamEvent) {
	b.mu.RLock()
	subs := make([]*eventSubscriber, 0, len(b.subscribers))
	for _, sub := range b.subscribers {
		subs = append(subs, sub)
	}
	b.mu.RUnlock()

	for _, sub := range subs {
		sub.enqueue(evt)
	}
}

func (b *EventBroker) PublishConversations() {
	if b == nil {
		return
	}
	b.Publish(StreamEvent{Type: EventTypeConversations})
}

func (b *EventBroker) PublishDrafts(conversationID string) {
	if b == nil {
		return
	}
	b.Publish(StreamEvent{
		Type:           EventTypeDrafts,
		ConversationID: conversationID,
	})
}

func (b *EventBroker) PublishMessages(conversationID string) {
	if b == nil {
		return
	}
	b.Publish(StreamEvent{
		Type:           EventTypeMessages,
		ConversationID: conversationID,
	})
}

func (b *EventBroker) PublishStatus(connected bool) {
	if b == nil {
		return
	}
	b.Publish(StreamEvent{
		Type:      EventTypeStatus,
		Connected: &connected,
	})
}

func (b *EventBroker) PublishTyping(conversationID, senderName, senderNumber string, typing bool) {
	b.PublishTypingWithMedia(conversationID, senderName, senderNumber, typing, "")
}

func (b *EventBroker) PublishTypingWithMedia(conversationID, senderName, senderNumber string, typing bool, media string) {
	if b == nil {
		return
	}
	now := time.Now()
	var expiresAtMS int64
	if typing {
		expiresAtMS = now.Add(defaultTypingEventTTL).UnixMilli()
	}
	b.PublishTypingState(conversationID, senderName, senderNumber, typing, media, now.UnixMilli(), expiresAtMS)
}

// PublishTypingState broadcasts a typing start/stop event after dropping
// already-expired starts and out-of-order or superseded updates.
func (b *EventBroker) PublishTypingState(
	conversationID string,
	senderName string,
	senderNumber string,
	typing bool,
	media string,
	timestampMS int64,
	expiresAtMS int64,
) {
	if b == nil {
		return
	}
	nowMS := time.Now().UnixMilli()
	if timestampMS <= 0 {
		timestampMS = nowMS
	}
	if typing && expiresAtMS > 0 && nowMS >= expiresAtMS {
		return
	}
	b.typingMu.Lock()
	if !b.acceptTypingEventLocked(conversationID, senderName, senderNumber, typing, timestampMS, nowMS) {
		b.typingMu.Unlock()
		return
	}
	evt := StreamEvent{
		Type:           EventTypeTyping,
		ConversationID: conversationID,
		SenderName:     senderName,
		SenderNumber:   senderNumber,
		Timestamp:      timestampMS,
		ExpiresAt:      expiresAtMS,
		Typing:         &typing,
		Media:          media,
	}
	if typing && expiresAtMS > 0 {
		evt.TTLMS = expiresAtMS - nowMS
	}
	// Hold typingMu across subscriber enqueue so an older accepted event cannot
	// pause and overwrite a newer stop queued for a slow subscriber.
	b.Publish(evt)
	b.typingMu.Unlock()
}

func (b *EventBroker) acceptTypingEventLocked(
	conversationID string,
	senderName string,
	senderNumber string,
	typing bool,
	timestampMS int64,
	nowMS int64,
) bool {
	convKey := strings.TrimSpace(conversationID)
	actorKey := convKey + "\x00" + normalizeTypingActorKey(senderNumber, senderName)
	hasSpecificSender := strings.TrimSpace(senderNumber) != "" || strings.TrimSpace(senderName) != ""

	if b.typingConvClears == nil {
		b.typingConvClears = make(map[string]int64)
	}
	if b.typingActors == nil {
		b.typingActors = make(map[string]typingWatermark)
	}

	if convKey == "" {
		if !typing && timestampMS > b.typingGlobalClear {
			b.typingGlobalClear = timestampMS
		}
		return !typing
	}

	state := b.typingActors[actorKey]
	convClear := b.typingConvClears[convKey]

	if typing {
		if (b.typingGlobalClear > 0 && timestampMS <= b.typingGlobalClear) ||
			(convClear > 0 && timestampMS <= convClear) ||
			(state.clearedAtMS > 0 && timestampMS <= state.clearedAtMS) ||
			timestampMS < state.lastEventMS {
			return false
		}
		state.lastEventMS = timestampMS
		state.lastStartMS = timestampMS
		state.updatedAtMS = nowMS
		b.typingActors[actorKey] = state
	} else {
		if timestampMS < state.lastStartMS || timestampMS < state.lastEventMS {
			return false
		}
		if !hasSpecificSender && timestampMS > convClear {
			b.typingConvClears[convKey] = timestampMS
		}
		if timestampMS > state.clearedAtMS {
			state.clearedAtMS = timestampMS
		}
		state.lastEventMS = timestampMS
		state.updatedAtMS = nowMS
		b.typingActors[actorKey] = state
	}

	if len(b.typingActors) > typingWatermarkMaxEntries {
		cutoff := nowMS - typingWatermarkRetentionMS
		for k, entry := range b.typingActors {
			if entry.updatedAtMS < cutoff {
				delete(b.typingActors, k)
			}
		}
		for k, clearedAt := range b.typingConvClears {
			if clearedAt < cutoff {
				delete(b.typingConvClears, k)
			}
		}
	}
	return true
}

func prepareTypingSSEEvent(evt StreamEvent, nowMS int64) (StreamEvent, bool) {
	if evt.Type != EventTypeTyping {
		return evt, true
	}
	if evt.Typing != nil && *evt.Typing && evt.ExpiresAt > 0 {
		remaining := evt.ExpiresAt - nowMS
		if remaining <= 0 {
			return StreamEvent{}, false
		}
		evt.TTLMS = remaining
	}
	return evt, true
}
