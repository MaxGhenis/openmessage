package web

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
)

const (
	maxControlJSONBodyBytes     = 8 * 1024
	serverTypingRefreshInterval = 2500 * time.Millisecond
	maxConcurrentTypingDispatch = 16
	typingCancelHandoffWait     = 150 * time.Millisecond
)

type typingTargetState struct {
	active           bool
	activeTyping     bool
	cancelActive     context.CancelFunc
	done             chan struct{}
	lastDelivered    bool
	lastTyping       bool
	lastDispatchedAt time.Time
}

type typingDispatchCoordinator struct {
	mu        sync.Mutex
	nextID    uint64
	epoch     uint64
	inFlight  map[uint64]context.CancelFunc
	perTarget map[string]*typingTargetState
	sem       chan struct{}
}

func newTypingDispatchCoordinator() *typingDispatchCoordinator {
	return &typingDispatchCoordinator{
		inFlight:  make(map[uint64]context.CancelFunc),
		perTarget: make(map[string]*typingTargetState),
		sem:       make(chan struct{}, maxConcurrentTypingDispatch),
	}
}

func (c *typingDispatchCoordinator) CancelAll() {
	c.mu.Lock()
	c.epoch++
	for id, cancel := range c.inFlight {
		cancel()
		delete(c.inFlight, id)
	}
	for _, entry := range c.perTarget {
		if entry.cancelActive != nil {
			entry.cancelActive()
		}
		entry.lastDelivered = false
		entry.lastTyping = false
		entry.lastDispatchedAt = time.Time{}
	}
	c.mu.Unlock()
}

type typingDispatchLease struct {
	ctx    context.Context
	epoch  uint64
	finish func(delivered bool)
}

func (c *typingDispatchCoordinator) currentEpoch() uint64 {
	c.mu.Lock()
	epoch := c.epoch
	c.mu.Unlock()
	return epoch
}

func (c *typingDispatchCoordinator) acquire(
	parent context.Context,
	targetKey string,
	typing bool,
	expectedEpoch uint64,
) (lease typingDispatchLease, skipReason string) {
	for {
		c.mu.Lock()
		if c.epoch != expectedEpoch {
			c.mu.Unlock()
			return typingDispatchLease{}, "disabled"
		}
		entry := c.perTarget[targetKey]
		if entry != nil && entry.active {
			if typing == entry.activeTyping {
				c.mu.Unlock()
				return typingDispatchLease{}, "coalesced"
			}
			// A newer stop supersedes an in-flight start for the same conversation.
			if entry.cancelActive != nil {
				entry.cancelActive()
			}
			waitDone := entry.done
			c.mu.Unlock()

			timer := time.NewTimer(typingCancelHandoffWait)
			select {
			case <-waitDone:
				timer.Stop()
			case <-parent.Done():
				timer.Stop()
				return typingDispatchLease{}, "cancelled"
			case <-timer.C:
				return typingDispatchLease{}, "busy"
			}
			continue
		}

		now := time.Now()
		if typing && entry != nil && entry.lastDelivered && entry.lastTyping && now.Sub(entry.lastDispatchedAt) < serverTypingRefreshInterval {
			c.mu.Unlock()
			return typingDispatchLease{}, "rate_limited"
		}

		select {
		case c.sem <- struct{}{}:
		default:
			c.mu.Unlock()
			return typingDispatchLease{}, "busy"
		}

		if entry == nil {
			entry = &typingTargetState{}
			c.perTarget[targetKey] = entry
		}
		ctx, cancel := context.WithTimeout(parent, 5*time.Second)
		c.nextID++
		id := c.nextID
		done := make(chan struct{})
		entry.active = true
		entry.activeTyping = typing
		entry.cancelActive = cancel
		entry.done = done
		c.inFlight[id] = cancel
		c.mu.Unlock()

		var once sync.Once
		return typingDispatchLease{
			ctx:   ctx,
			epoch: expectedEpoch,
			finish: func(delivered bool) {
				once.Do(func() {
					cancel()
					c.mu.Lock()
					delete(c.inFlight, id)
					if entry.done == done {
						entry.active = false
						entry.cancelActive = nil
						entry.done = nil
						if delivered && c.epoch == expectedEpoch {
							entry.lastDelivered = true
							entry.lastTyping = typing
							entry.lastDispatchedAt = time.Now()
						}
					}
					close(done)
					c.mu.Unlock()
					<-c.sem
				})
			},
		}, ""
	}
}

func decodeBoundedControlJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxControlJSONBodyBytes)
	if err := json.NewDecoder(r.Body).Decode(dst); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			httpError(w, "request body too large", http.StatusRequestEntityTooLarge)
			return false
		}
		httpError(w, "invalid JSON: "+err.Error(), http.StatusBadRequest)
		return false
	}
	return true
}

func typingSkipReasonFromError(err error) (string, bool) {
	if err == nil {
		return "", false
	}
	var skipper interface{ TypingSkipReason() string }
	if errors.As(err, &skipper) {
		if reason := strings.TrimSpace(skipper.TypingSkipReason()); reason != "" {
			return reason, true
		}
	}
	return "", false
}

func isSupportedTypingPlatform(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "sms", "rcs", "google", "google_messages", "whatsapp", "whatsmeow", "signal", "signal_cli":
		return true
	default:
		return false
	}
}

func isSupportedV2TypingKind(kind string) bool {
	switch sqlite.ConversationKind(strings.TrimSpace(kind)) {
	case sqlite.ConversationKindDirect, sqlite.ConversationKindGroup:
		return true
	default:
		return false
	}
}

func isLegacyTypingPlatform(conv *db.Conversation) (string, bool) {
	if conv == nil {
		return "", false
	}
	platform := strings.TrimSpace(conv.SourcePlatform)
	if platform == "" {
		platform = "sms"
	}
	if !isSupportedTypingPlatform(platform) {
		return "", false
	}
	return platform, true
}
