package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/maxghenis/openmessage/internal/app"
	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
	"github.com/maxghenis/openmessage/internal/whatsapplive"
)

const (
	maxControlJSONBodyBytes     = 8 * 1024
	serverTypingRefreshInterval = 2500 * time.Millisecond
	maxConcurrentTypingDispatch = 16
	typingCancelHandoffWait     = 150 * time.Millisecond
	typingStopHandoffWait       = 2 * time.Second
	typingStopSemWait           = 1 * time.Second
	typingTargetRetention       = 60 * time.Second
)

// typingDrainWait and typingOptOutTotalTimeout bound opt-out lease draining and
// clearing-stop dispatch. Vars so tests can compress them.
var (
	typingDrainWait              = 1500 * time.Millisecond
	typingOptOutTotalTimeout     = 2500 * time.Millisecond
	testBeforeOptOutClearSelect  func(ctx context.Context, clearsDone <-chan struct{})
	testBeforeTypingSettingsRead func()
)

func whatsAppStatusIsPaired(raw any) bool {
	switch s := raw.(type) {
	case whatsapplive.StatusSnapshot:
		return s.Paired
	case *whatsapplive.StatusSnapshot:
		return s != nil && s.Paired
	case map[string]any:
		if paired, ok := s["paired"].(bool); ok {
			return paired
		}
		if connected, ok := s["connected"].(bool); ok {
			return connected
		}
	}
	return false
}

type inFlightTypingLease struct {
	cancel context.CancelFunc
	done   chan struct{}
	typing bool
}

type typingTargetState struct {
	active             bool
	activeTyping       bool
	activeCanceled     bool
	cancelActive       context.CancelFunc
	done               chan struct{}
	waiters            int
	latestSeq          uint64
	lastDelivered      bool
	lastTyping         bool
	lastUncertainStart bool
	lastUncertainAt    time.Time
	lastDeliveredEpoch uint64
	lastDispatchedAt   time.Time
	lastActivityAt     time.Time
	lastReq            app.TypingTargetRequest
}

type typingDispatchCoordinator struct {
	mu                 sync.Mutex
	nextID             uint64
	nextSeq            uint64
	epoch              uint64
	platformResetEpoch map[string]uint64
	inFlight           map[uint64]inFlightTypingLease
	perTarget          map[string]*typingTargetState
	sem                chan struct{}
}

func newTypingDispatchCoordinator() *typingDispatchCoordinator {
	return &typingDispatchCoordinator{
		platformResetEpoch: make(map[string]uint64),
		inFlight:           make(map[uint64]inFlightTypingLease),
		perTarget:          make(map[string]*typingTargetState),
		sem:                make(chan struct{}, maxConcurrentTypingDispatch),
	}
}

func shouldRetainTargetState(entry *typingTargetState, now time.Time) bool {
	if entry == nil {
		return false
	}
	if entry.active || entry.waiters > 0 {
		return true
	}
	if entry.lastDelivered && entry.lastTyping && !entry.lastDispatchedAt.IsZero() && now.Sub(entry.lastDispatchedAt) < typingTargetRetention {
		return true
	}
	if entry.lastUncertainStart && !entry.lastUncertainAt.IsZero() && now.Sub(entry.lastUncertainAt) < typingTargetRetention {
		return true
	}
	return false
}

func (c *typingDispatchCoordinator) pruneTargetIfIdleLocked(targetKey string, entry *typingTargetState, now time.Time) {
	if entry != nil && c.perTarget[targetKey] == entry && !shouldRetainTargetState(entry, now) {
		delete(c.perTarget, targetKey)
	}
}

func (c *typingDispatchCoordinator) pruneStaleTargetsLocked(now time.Time) {
	if len(c.perTarget) <= 64 {
		return
	}
	for key, entry := range c.perTarget {
		if !shouldRetainTargetState(entry, now) {
			delete(c.perTarget, key)
		}
	}
}

// CancelAll bumps the dispatch epoch, cancels active start dispatches, drains
// in-flight leases before returning, and returns targets that may still have an
// active typing indicator so the caller can send server-side clearing stops.
func (c *typingDispatchCoordinator) CancelAll(ctx context.Context) []app.TypingTargetRequest {
	if ctx == nil {
		ctx = context.Background()
	}

	c.mu.Lock()
	c.epoch++
	bumpEpoch := c.epoch
	activeStartReqs := make(map[string]app.TypingTargetRequest)
	startDones := make([]chan struct{}, 0, len(c.inFlight))
	seenDones := make(map[chan struct{}]struct{}, len(c.inFlight))
	type stopWaiter struct {
		done   chan struct{}
		cancel context.CancelFunc
	}
	var stopWaiters []stopWaiter

	for key, entry := range c.perTarget {
		if !entry.active || entry.done == nil {
			continue
		}
		entry.activeCanceled = true
		if entry.activeTyping {
			if strings.TrimSpace(entry.lastReq.RemoteID) != "" {
				activeStartReqs[key] = entry.lastReq
			}
			if entry.cancelActive != nil {
				entry.cancelActive()
			}
			startDones = append(startDones, entry.done)
			seenDones[entry.done] = struct{}{}
		} else {
			stopWaiters = append(stopWaiters, stopWaiter{
				done:   entry.done,
				cancel: entry.cancelActive,
			})
			seenDones[entry.done] = struct{}{}
		}
	}
	for _, lf := range c.inFlight {
		if _, seen := seenDones[lf.done]; seen {
			continue
		}
		if lf.typing {
			lf.cancel()
			if lf.done != nil {
				startDones = append(startDones, lf.done)
			}
		} else if lf.done != nil {
			stopWaiters = append(stopWaiters, stopWaiter{
				done:   lf.done,
				cancel: lf.cancel,
			})
		}
	}
	c.mu.Unlock()

	drainCtx, drainCancel := context.WithTimeout(ctx, typingDrainWait)
	defer drainCancel()

	for _, done := range startDones {
		select {
		case <-done:
		case <-drainCtx.Done():
		}
	}
	for _, sw := range stopWaiters {
		timer := time.NewTimer(typingCancelHandoffWait)
		select {
		case <-sw.done:
			timer.Stop()
		case <-timer.C:
			if sw.cancel != nil {
				sw.cancel()
			}
			select {
			case <-sw.done:
			case <-drainCtx.Done():
			}
		case <-drainCtx.Done():
			timer.Stop()
			if sw.cancel != nil {
				sw.cancel()
			}
		}
	}

	c.mu.Lock()
	now := time.Now()
	clearTargets := make([]app.TypingTargetRequest, 0, len(activeStartReqs))
	addedKeys := make(map[string]struct{}, len(activeStartReqs))
	for key, req := range activeStartReqs {
		req.Typing = false
		clearTargets = append(clearTargets, req)
		addedKeys[key] = struct{}{}
	}
	for key, entry := range c.perTarget {
		if entry.lastDeliveredEpoch >= bumpEpoch {
			// Preserve delivery tracking if a concurrent enable + new start landed
			// after this opt-out epoch bump (for example in standalone unit calls).
			continue
		}
		hasDeliveredStart := entry.lastDelivered && entry.lastTyping &&
			!entry.lastDispatchedAt.IsZero() && now.Sub(entry.lastDispatchedAt) < typingTargetRetention
		hasUncertainStart := entry.lastUncertainStart &&
			!entry.lastUncertainAt.IsZero() && now.Sub(entry.lastUncertainAt) < typingTargetRetention
		if _, already := addedKeys[key]; !already && (hasDeliveredStart || hasUncertainStart) &&
			strings.TrimSpace(entry.lastReq.RemoteID) != "" {
			req := entry.lastReq
			req.Typing = false
			clearTargets = append(clearTargets, req)
		}
		entry.lastDelivered = false
		entry.lastTyping = false
		entry.lastUncertainStart = false
		entry.lastUncertainAt = time.Time{}
		entry.lastDeliveredEpoch = 0
		entry.lastDispatchedAt = time.Time{}
		entry.lastReq = app.TypingTargetRequest{}
		if !entry.active && entry.waiters == 0 {
			delete(c.perTarget, key)
		}
	}
	c.mu.Unlock()
	return clearTargets
}

type typingDispatchOutcome uint8

const (
	typingOutcomeFailed typingDispatchOutcome = iota
	typingOutcomeDelivered
	typingOutcomePossiblyDelivered
)

type typingEpochSnapshot struct {
	global   uint64
	platform map[string]uint64
}

func (s typingEpochSnapshot) platformEpoch(platform string) uint64 {
	if len(s.platform) == 0 {
		return 0
	}
	return s.platform[normalizeTypingPlatform(platform)]
}

type typingDispatchLease struct {
	ctx           context.Context
	epoch         uint64
	platformEpoch uint64
	finish        func(delivered bool)
	finishOutcome func(outcome typingDispatchOutcome)
}

func (c *typingDispatchCoordinator) currentEpoch() uint64 {
	c.mu.Lock()
	epoch := c.epoch
	c.mu.Unlock()
	return epoch
}

func (c *typingDispatchCoordinator) currentEpochSnapshot() typingEpochSnapshot {
	c.mu.Lock()
	var platformCopy map[string]uint64
	if len(c.platformResetEpoch) > 0 {
		platformCopy = make(map[string]uint64, len(c.platformResetEpoch))
		for k, v := range c.platformResetEpoch {
			platformCopy[k] = v
		}
	}
	snap := typingEpochSnapshot{
		global:   c.epoch,
		platform: platformCopy,
	}
	c.mu.Unlock()
	return snap
}

// ClearPlatform drops retained target records and cancels active dispatches for
// the given normalized platform (for example, on Signal unpair).
func (c *typingDispatchCoordinator) ClearPlatform(platform string) {
	targetPlatform := normalizeTypingPlatform(platform)
	if targetPlatform == "" {
		return
	}
	c.mu.Lock()
	if c.platformResetEpoch == nil {
		c.platformResetEpoch = make(map[string]uint64)
	}
	c.platformResetEpoch[targetPlatform]++
	for key, entry := range c.perTarget {
		if normalizeTypingPlatform(entry.lastReq.Platform) != targetPlatform {
			continue
		}
		if entry.active {
			entry.activeCanceled = true
			if entry.cancelActive != nil {
				entry.cancelActive()
			}
		}
		entry.lastDelivered = false
		entry.lastTyping = false
		entry.lastUncertainStart = false
		entry.lastUncertainAt = time.Time{}
		entry.lastDeliveredEpoch = 0
		entry.lastDispatchedAt = time.Time{}
		entry.lastReq = app.TypingTargetRequest{}
		if !entry.active && entry.waiters == 0 {
			delete(c.perTarget, key)
		}
	}
	c.mu.Unlock()
}

func (c *typingDispatchCoordinator) acquire(
	parent context.Context,
	targetKey string,
	req app.TypingTargetRequest,
	expected typingEpochSnapshot,
) (lease typingDispatchLease, skipReason string) {
	typing := req.Typing
	expectedEpoch := expected.global
	platform := normalizeTypingPlatform(req.Platform)
	expectedPlatformEpoch := expected.platformEpoch(platform)
	c.mu.Lock()
	if c.epoch != expectedEpoch {
		c.mu.Unlock()
		return typingDispatchLease{}, "disabled"
	}
	if c.platformResetEpoch[platform] != expectedPlatformEpoch {
		c.mu.Unlock()
		return typingDispatchLease{}, "unpaired"
	}
	now := time.Now()
	entry := c.perTarget[targetKey]
	if entry == nil {
		entry = &typingTargetState{}
		c.perTarget[targetKey] = entry
	}
	c.nextSeq++
	mySeq := c.nextSeq
	entry.latestSeq = mySeq
	entry.lastActivityAt = now

	for {
		now = time.Now()
		if c.epoch != expectedEpoch {
			c.pruneTargetIfIdleLocked(targetKey, entry, now)
			c.mu.Unlock()
			return typingDispatchLease{}, "disabled"
		}
		if c.platformResetEpoch[platform] != expectedPlatformEpoch {
			c.pruneTargetIfIdleLocked(targetKey, entry, now)
			c.mu.Unlock()
			return typingDispatchLease{}, "unpaired"
		}
		if mySeq < entry.latestSeq {
			c.pruneTargetIfIdleLocked(targetKey, entry, now)
			c.mu.Unlock()
			return typingDispatchLease{}, "superseded"
		}
		if entry.active {
			if !entry.activeCanceled && typing == entry.activeTyping {
				c.mu.Unlock()
				return typingDispatchLease{}, "coalesced"
			}
			// Cancel an active lease only once when superseded by an opposite state;
			// waiters for a newer state sleep together and resolve strictly by latestSeq.
			if typing != entry.activeTyping && !entry.activeCanceled {
				entry.activeCanceled = true
				if entry.cancelActive != nil {
					entry.cancelActive()
				}
			}
			waitDone := entry.done
			entry.waiters++
			c.mu.Unlock()

			handoffWait := typingCancelHandoffWait
			if !typing {
				// Never drop a stop quickly while waiting on a winding-down start;
				// browser fire-and-forget stops do not retry.
				handoffWait = typingStopHandoffWait
			}
			timer := time.NewTimer(handoffWait)
			var waitReason string
			select {
			case <-waitDone:
				timer.Stop()
			case <-parent.Done():
				timer.Stop()
				waitReason = "cancelled"
			case <-timer.C:
				waitReason = "busy"
			}

			c.mu.Lock()
			entry.waiters--
			if waitReason != "" {
				c.pruneTargetIfIdleLocked(targetKey, entry, time.Now())
				c.mu.Unlock()
				return typingDispatchLease{}, waitReason
			}
			continue
		}

		if typing && entry.lastDelivered && entry.lastTyping && now.Sub(entry.lastDispatchedAt) < serverTypingRefreshInterval {
			c.mu.Unlock()
			return typingDispatchLease{}, "rate_limited"
		}

		select {
		case c.sem <- struct{}{}:
		default:
			if typing {
				c.pruneTargetIfIdleLocked(targetKey, entry, now)
				c.mu.Unlock()
				return typingDispatchLease{}, "busy"
			}
			// Wait briefly for a free semaphore slot so a stop that already updated
			// latestSeq is not lost under full cross-conversation concurrency.
			entry.waiters++
			c.mu.Unlock()

			semTimer := time.NewTimer(typingStopSemWait)
			gotSem := false
			var semReason string
			select {
			case c.sem <- struct{}{}:
				semTimer.Stop()
				gotSem = true
			case <-parent.Done():
				semTimer.Stop()
				semReason = "cancelled"
			case <-semTimer.C:
				semReason = "busy"
			}

			c.mu.Lock()
			entry.waiters--
			now = time.Now()
			if !gotSem {
				c.pruneTargetIfIdleLocked(targetKey, entry, now)
				c.mu.Unlock()
				return typingDispatchLease{}, semReason
			}
			if c.epoch != expectedEpoch {
				<-c.sem
				c.pruneTargetIfIdleLocked(targetKey, entry, now)
				c.mu.Unlock()
				return typingDispatchLease{}, "disabled"
			}
			if c.platformResetEpoch[platform] != expectedPlatformEpoch {
				<-c.sem
				c.pruneTargetIfIdleLocked(targetKey, entry, now)
				c.mu.Unlock()
				return typingDispatchLease{}, "unpaired"
			}
			if mySeq < entry.latestSeq {
				<-c.sem
				c.pruneTargetIfIdleLocked(targetKey, entry, now)
				c.mu.Unlock()
				return typingDispatchLease{}, "superseded"
			}
			if entry.active {
				<-c.sem
				continue
			}
		}

		ctx, cancel := context.WithTimeout(parent, 5*time.Second)
		c.nextID++
		id := c.nextID
		done := make(chan struct{})
		entry.active = true
		entry.activeTyping = typing
		entry.activeCanceled = false
		entry.cancelActive = cancel
		entry.done = done
		entry.lastReq = req
		entry.lastActivityAt = now
		c.inFlight[id] = inFlightTypingLease{
			cancel: cancel,
			done:   done,
			typing: typing,
		}
		c.pruneStaleTargetsLocked(now)
		c.mu.Unlock()

		var once sync.Once
		finishOutcome := func(outcome typingDispatchOutcome) {
			once.Do(func() {
				cancel()
				c.mu.Lock()
				delete(c.inFlight, id)
				doneNow := time.Now()
				if entry.done == done {
					entry.active = false
					entry.activeCanceled = false
					entry.cancelActive = nil
					entry.done = nil
					entry.lastActivityAt = doneNow
					platformCurrent := c.platformResetEpoch[platform] == expectedPlatformEpoch
					switch outcome {
					case typingOutcomeDelivered:
						if platformCurrent && (c.epoch == expectedEpoch || !typing) {
							entry.lastDelivered = true
							entry.lastTyping = typing
							entry.lastUncertainStart = false
							entry.lastUncertainAt = time.Time{}
							entry.lastDeliveredEpoch = expectedEpoch
							entry.lastDispatchedAt = doneNow
							entry.lastReq = req
						}
					case typingOutcomePossiblyDelivered:
						if platformCurrent && typing && c.epoch == expectedEpoch {
							entry.lastUncertainStart = true
							entry.lastUncertainAt = doneNow
							entry.lastDeliveredEpoch = expectedEpoch
							entry.lastReq = req
						}
					}
				}
				// Free the semaphore slot before waking waiters on done so a
				// woken waiter can immediately claim capacity cleanly.
				<-c.sem
				close(done)
				c.pruneTargetIfIdleLocked(targetKey, entry, doneNow)
				c.pruneStaleTargetsLocked(doneNow)
				c.mu.Unlock()
			})
		}
		return typingDispatchLease{
			ctx:           ctx,
			epoch:         expectedEpoch,
			platformEpoch: expectedPlatformEpoch,
			finish: func(delivered bool) {
				if delivered {
					finishOutcome(typingOutcomeDelivered)
				} else {
					finishOutcome(typingOutcomeFailed)
				}
			},
			finishOutcome: finishOutcome,
		}, ""
	}
}

func decodeBoundedControlJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxControlJSONBodyBytes)
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			httpError(w, "request body too large", http.StatusRequestEntityTooLarge)
			return false
		}
		httpError(w, "invalid JSON: "+err.Error(), http.StatusBadRequest)
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	if err := dec.Decode(dst); err != nil {
		httpError(w, "invalid JSON: "+err.Error(), http.StatusBadRequest)
		return false
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		httpError(w, "invalid JSON: unexpected trailing data", http.StatusBadRequest)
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

func typingPossiblyDeliveredFromError(err error) bool {
	if err == nil {
		return false
	}
	var marker interface{ TypingPossiblyDelivered() bool }
	return errors.As(err, &marker) && marker.TypingPossiblyDelivered()
}

func normalizeTypingPlatform(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "sms", "rcs", "google", "google_messages":
		return "sms"
	case "whatsapp", "whatsmeow":
		return "whatsapp"
	case "signal", "signal_cli":
		return "signal"
	default:
		return ""
	}
}

func isSupportedTypingPlatform(raw string) bool {
	return normalizeTypingPlatform(raw) != ""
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
