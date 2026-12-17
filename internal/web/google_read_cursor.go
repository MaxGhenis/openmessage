package web

import (
	"strings"
	"sync"

	"github.com/maxghenis/openmessage/internal/bridge"
)

const maxPendingGoogleCursorMsgs = 1000

type googlePendingCursorMsg struct {
	MessageID    string
	TimestampMS  int64
	Seen         bool
	PendingMedia bool
	ClaimID      string
}

type googleConvCursorState struct {
	hasBoundary      bool
	hasGap           bool
	boundaryEpoch    uint64
	boundaryID       string
	boundaryTS       int64
	latestIncomingTS int64
	inFlight         bool
	pending          []googlePendingCursorMsg
}

type googleCursorClaim struct {
	ClaimID     string
	RemoteMsgID string
	TimestampMS int64
}

type googleCursorPlan struct {
	ShouldSend     bool
	Client         any
	Epoch          uint64
	TargetMsgID    string
	TargetTS       int64
	Covered        []googlePendingCursorMsg
	AlreadyDoneIDs []string
}

// GoogleReadCursorTracker tracks phone-confirmed Google Messages read
// boundaries and contiguous live incoming messages per connection generation.
// Because Google's MarkRead is a cursor that marks all earlier messages read,
// outbound receipts may only advance along an unbroken chain of seen live
// messages starting from a phone-confirmed unread=false boundary.
type GoogleReadCursorTracker struct {
	mu     sync.Mutex
	client any
	gapSeq uint64
	convs  map[string]*googleConvCursorState
}

// NewGoogleReadCursorTracker constructs an empty GoogleReadCursorTracker.
func NewGoogleReadCursorTracker() *GoogleReadCursorTracker {
	return &GoogleReadCursorTracker{
		gapSeq: 1,
		convs:  make(map[string]*googleConvCursorState),
	}
}

func (t *GoogleReadCursorTracker) GapSeq() uint64 {
	if t == nil {
		return 0
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.gapSeq == 0 {
		t.gapSeq = 1
	}
	return t.gapSeq
}

func (t *GoogleReadCursorTracker) ObserveClientReady(client any, conversations []bridge.GoogleConversationBoundary) {
	if t == nil || client == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.gapSeq == 0 {
		t.gapSeq = 1
	}
	if !sameReadReceiptClient(t.client, client) {
		t.client = client
		t.convs = make(map[string]*googleConvCursorState)
	}
	for _, conv := range conversations {
		t.observeConversationLocked(conv)
	}
}

func (t *GoogleReadCursorTracker) ObserveConversationSnapshot(snapshot bridge.GoogleConversationBoundary) {
	if t == nil || snapshot.Client == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if !sameReadReceiptClient(t.client, snapshot.Client) {
		return
	}
	t.observeConversationLocked(snapshot)
}

func (t *GoogleReadCursorTracker) ObserveLiveMessage(msg bridge.GoogleLiveMessageCandidate) {
	if t == nil || msg.Client == nil {
		return
	}
	convID := strings.TrimSpace(msg.RemoteConversationID)
	msgID := strings.TrimSpace(msg.RemoteMessageID)
	if convID == "" || msgID == "" || msg.TimestampMS <= 0 {
		return
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	if !sameReadReceiptClient(t.client, msg.Client) {
		return
	}
	state := t.getOrCreateConvLocked(convID)
	if msg.TimestampMS > state.latestIncomingTS {
		state.latestIncomingTS = msg.TimestampMS
	}
	if !state.hasBoundary || state.hasGap {
		return
	}
	if msg.TimestampMS < state.boundaryTS || (msg.TimestampMS == state.boundaryTS && msgID == state.boundaryID) {
		return
	}
	for i := range state.pending {
		if state.pending[i].MessageID == msgID {
			if state.pending[i].PendingMedia && !msg.PendingMedia {
				state.pending[i].PendingMedia = false
			}
			return
		}
	}
	if len(state.pending) >= maxPendingGoogleCursorMsgs {
		state.hasGap = true
		state.boundaryEpoch++
		state.pending = nil
		return
	}

	entry := googlePendingCursorMsg{
		MessageID:    msgID,
		TimestampMS:  msg.TimestampMS,
		PendingMedia: msg.PendingMedia,
	}
	insertAt := len(state.pending)
	for insertAt > 0 && state.pending[insertAt-1].TimestampMS > entry.TimestampMS {
		insertAt--
	}
	state.pending = append(state.pending, googlePendingCursorMsg{})
	copy(state.pending[insertAt+1:], state.pending[insertAt:])
	state.pending[insertAt] = entry
}

func (t *GoogleReadCursorTracker) ObservePendingMediaResolved(client any, remoteConvID, remoteMsgID string) {
	if t == nil || client == nil {
		return
	}
	convID := strings.TrimSpace(remoteConvID)
	msgID := strings.TrimSpace(remoteMsgID)
	if convID == "" || msgID == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if !sameReadReceiptClient(t.client, client) {
		return
	}
	state := t.convs[convID]
	if state == nil {
		return
	}
	for i := range state.pending {
		if state.pending[i].MessageID == msgID {
			state.pending[i].PendingMedia = false
			return
		}
	}
}

func (t *GoogleReadCursorTracker) ObserveConversationGap(gap bridge.GoogleConversationGap) {
	if t == nil || gap.Client == nil {
		return
	}
	convID := strings.TrimSpace(gap.RemoteConversationID)
	if convID == "" {
		return
	}
	msgID := strings.TrimSpace(gap.RemoteMessageID)

	t.mu.Lock()
	defer t.mu.Unlock()
	if !sameReadReceiptClient(t.client, gap.Client) {
		return
	}
	state := t.getOrCreateConvLocked(convID)
	if gap.TimestampMS > state.latestIncomingTS {
		state.latestIncomingTS = gap.TimestampMS
	}
	if gap.FromHistory && msgID != "" {
		for _, existing := range state.pending {
			if existing.MessageID == msgID && (gap.TimestampMS <= 0 || existing.TimestampMS == gap.TimestampMS) {
				return
			}
		}
	}
	if state.hasBoundary && gap.TimestampMS > 0 && (gap.TimestampMS < state.boundaryTS || (gap.TimestampMS == state.boundaryTS && msgID != "" && msgID == state.boundaryID)) {
		return
	}
	state.hasGap = true
	state.boundaryEpoch++
	state.pending = nil
}

func (t *GoogleReadCursorTracker) ObserveRealtimeGap(client any, _ string) {
	if t == nil || client == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if !sameReadReceiptClient(t.client, client) {
		return
	}
	if t.gapSeq == 0 {
		t.gapSeq = 1
	}
	t.gapSeq++
	for _, state := range t.convs {
		state.hasGap = true
		state.boundaryEpoch++
		state.pending = nil
	}
}

func (t *GoogleReadCursorTracker) PlanCursor(remoteConvID string, claims []googleCursorClaim) googleCursorPlan {
	if t == nil {
		return googleCursorPlan{}
	}
	convID := strings.TrimSpace(remoteConvID)
	if convID == "" {
		return googleCursorPlan{}
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	if t.client == nil {
		return googleCursorPlan{}
	}
	state := t.convs[convID]
	if state == nil || !state.hasBoundary || state.hasGap {
		return googleCursorPlan{}
	}

	var alreadyDone []string
	for _, claim := range claims {
		if claim.ClaimID == "" || claim.RemoteMsgID == "" || claim.TimestampMS <= 0 {
			continue
		}
		if claim.TimestampMS < state.boundaryTS || (claim.TimestampMS == state.boundaryTS && claim.RemoteMsgID == state.boundaryID) {
			alreadyDone = append(alreadyDone, claim.ClaimID)
			continue
		}
		for i := range state.pending {
			if state.pending[i].MessageID == claim.RemoteMsgID && state.pending[i].TimestampMS == claim.TimestampMS {
				if state.pending[i].PendingMedia {
					break
				}
				state.pending[i].Seen = true
				state.pending[i].ClaimID = claim.ClaimID
				break
			}
		}
	}

	if state.inFlight {
		return googleCursorPlan{AlreadyDoneIDs: alreadyDone}
	}

	lastSeen := -1
	for i := range state.pending {
		if !state.pending[i].Seen || state.pending[i].PendingMedia {
			break
		}
		lastSeen = i
	}
	if lastSeen < 0 {
		return googleCursorPlan{AlreadyDoneIDs: alreadyDone}
	}

	state.inFlight = true
	target := state.pending[lastSeen]
	covered := make([]googlePendingCursorMsg, lastSeen+1)
	copy(covered, state.pending[:lastSeen+1])
	return googleCursorPlan{
		ShouldSend:     true,
		Client:         t.client,
		Epoch:          state.boundaryEpoch,
		TargetMsgID:    target.MessageID,
		TargetTS:       target.TimestampMS,
		Covered:        covered,
		AlreadyDoneIDs: alreadyDone,
	}
}

func (t *GoogleReadCursorTracker) FinishCursor(client any, remoteConvID string, epoch uint64, targetMsgID string, targetTS int64, advanceBoundary bool) {
	if t == nil {
		return
	}
	convID := strings.TrimSpace(remoteConvID)
	if convID == "" {
		return
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	if !sameReadReceiptClient(t.client, client) {
		return
	}
	state := t.convs[convID]
	if state == nil {
		return
	}
	state.inFlight = false
	if !advanceBoundary || !state.hasBoundary || state.hasGap || state.boundaryEpoch != epoch {
		return
	}
	if targetTS >= state.boundaryTS {
		state.boundaryID = targetMsgID
		state.boundaryTS = targetTS
	}
	prunePendingUpTo(state, targetMsgID, targetTS)
}

func (t *GoogleReadCursorTracker) getOrCreateConvLocked(convID string) *googleConvCursorState {
	if t.convs == nil {
		t.convs = make(map[string]*googleConvCursorState)
	}
	state := t.convs[convID]
	if state == nil {
		state = &googleConvCursorState{}
		t.convs[convID] = state
	}
	return state
}

func (t *GoogleReadCursorTracker) observeConversationLocked(snapshot bridge.GoogleConversationBoundary) {
	convID := strings.TrimSpace(snapshot.RemoteConversationID)
	if convID == "" {
		return
	}
	latestID := strings.TrimSpace(snapshot.LatestMessageID)
	latestTS := snapshot.LastMessageTS

	if !snapshot.Unread {
		if latestID == "" || latestTS <= 0 {
			return
		}
		state := t.getOrCreateConvLocked(convID)
		if state.latestIncomingTS > 0 && latestTS < state.latestIncomingTS {
			return
		}
		if snapshot.GapSeq != 0 && snapshot.GapSeq != t.gapSeq {
			return
		}
		if state.hasBoundary {
			if latestTS < state.boundaryTS {
				return
			}
			if latestTS == state.boundaryTS && latestID == state.boundaryID && !state.hasGap {
				return
			}
		}
		state.hasBoundary = true
		state.hasGap = false
		state.boundaryID = latestID
		state.boundaryTS = latestTS
		prunePendingUpTo(state, latestID, latestTS)
		return
	}

	state := t.convs[convID]
	if state != nil && state.hasBoundary && (latestTS <= 0 || latestTS <= state.boundaryTS) {
		state.hasBoundary = false
		state.boundaryEpoch++
		state.boundaryID = ""
		state.boundaryTS = 0
		state.pending = nil
	}
}

func prunePendingUpTo(state *googleConvCursorState, targetID string, targetTS int64) {
	if len(state.pending) == 0 {
		return
	}
	for i, msg := range state.pending {
		if msg.MessageID == targetID {
			state.pending = append([]googlePendingCursorMsg(nil), state.pending[i+1:]...)
			return
		}
	}
	kept := state.pending[:0]
	for _, msg := range state.pending {
		if msg.TimestampMS > targetTS {
			kept = append(kept, msg)
		}
	}
	if len(kept) == 0 {
		state.pending = nil
		return
	}
	out := make([]googlePendingCursorMsg, len(kept))
	copy(out, kept)
	state.pending = out
}
