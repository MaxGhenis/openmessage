package web

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"

	"github.com/maxghenis/openmessage/internal/client"
	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/signallive"
	"github.com/maxghenis/openmessage/internal/v2keys"
	"github.com/maxghenis/openmessage/internal/whatsapplive"
)

const outboundReadReceiptTimeout = 30 * time.Second

var googleMarkRead = func(ctx context.Context, cli *client.Client, conversationID, messageID string) error {
	return cli.GM.MarkRead(ctx, conversationID, messageID)
}

type pendingReadDispatch struct {
	batch              *db.UnreadReceiptBatch
	sendReceipt        bool
	pausedSeq          uint64
	suppressedMaxRowID int64
}

type readActionKind int

const (
	readActionNoop readActionKind = iota
	readActionSyncCursor
	readActionAsync
)

type preparedReadAction struct {
	kind                 readActionKind
	ifHasUnreadOrPending bool
	platform             string
	googleMsgID          string
	waBatches            []whatsapplive.ReadReceiptBatch
	signalTargets        []signallive.ReadReceiptTarget
}

type readReceiptDispatcher struct {
	store                 *db.Store
	logger                zerolog.Logger
	getClient             func() *client.Client
	googlePhoneResponding func() bool
	markGoogleAuthExpired func(error) bool
	markWhatsAppRead      func(conversationID string, messageIDs []string, senderID string, readAt time.Time) error
	markWhatsAppReadCtx   func(ctx context.Context, conversationID string, messageIDs []string, senderID string, readAt time.Time) error
	markSignalRead        func(conversationID string, targets []signallive.ReadReceiptTarget) error
	markSignalReadCtx     func(ctx context.Context, conversationID string, targets []signallive.ReadReceiptTarget) error
	onCursorCommitted     func(conversationID string, mirrorTS int64)
	onSendFailed          func(conversationID string)

	mu           sync.Mutex
	settingsMu   sync.RWMutex
	pausedSeq    uint64
	activeCancel map[string]context.CancelFunc
	inFlight     map[string]bool
	pending      map[string]pendingReadDispatch
}

func newReadReceiptDispatcher(
	store *db.Store,
	logger zerolog.Logger,
	getClient func() *client.Client,
	googlePhoneResponding func() bool,
	markGoogleAuthExpired func(error) bool,
	markWhatsAppRead func(conversationID string, messageIDs []string, senderID string, readAt time.Time) error,
	markWhatsAppReadCtx func(ctx context.Context, conversationID string, messageIDs []string, senderID string, readAt time.Time) error,
	markSignalRead func(conversationID string, targets []signallive.ReadReceiptTarget) error,
	markSignalReadCtx func(ctx context.Context, conversationID string, targets []signallive.ReadReceiptTarget) error,
	onCursorCommitted func(conversationID string, mirrorTS int64),
	onSendFailed func(conversationID string),
) *readReceiptDispatcher {
	return &readReceiptDispatcher{
		store:                 store,
		logger:                logger,
		getClient:             getClient,
		googlePhoneResponding: googlePhoneResponding,
		markGoogleAuthExpired: markGoogleAuthExpired,
		markWhatsAppRead:      markWhatsAppRead,
		markWhatsAppReadCtx:   markWhatsAppReadCtx,
		markSignalRead:        markSignalRead,
		markSignalReadCtx:     markSignalReadCtx,
		onCursorCommitted:     onCursorCommitted,
		onSendFailed:          onSendFailed,
		activeCancel:          make(map[string]context.CancelFunc),
		inFlight:              make(map[string]bool),
		pending:               make(map[string]pendingReadDispatch),
	}
}

func (d *readReceiptDispatcher) sendEnabled() bool {
	if d == nil || d.store == nil {
		return true
	}
	enabled, err := d.store.SendReadReceiptsEnabled()
	if err != nil {
		d.logger.Warn().Err(err).Msg("Failed to read outbound read-receipt setting; failing closed")
		return false
	}
	return enabled
}

func (d *readReceiptDispatcher) googleReady() bool {
	if d == nil || d.googlePhoneResponding == nil {
		return true
	}
	return d.googlePhoneResponding()
}

func (d *readReceiptDispatcher) lockSettings() {
	if d != nil {
		d.settingsMu.Lock()
	}
}

func (d *readReceiptDispatcher) unlockSettings() {
	if d != nil {
		d.settingsMu.Unlock()
	}
}

func (d *readReceiptDispatcher) rlockSettings() {
	if d != nil {
		d.settingsMu.RLock()
	}
}

func (d *readReceiptDispatcher) runlockSettings() {
	if d != nil {
		d.settingsMu.RUnlock()
	}
}

func (d *readReceiptDispatcher) currentPausedSeq() uint64 {
	if d == nil {
		return 0
	}
	d.mu.Lock()
	seq := d.pausedSeq
	d.mu.Unlock()
	return seq
}

func (d *readReceiptDispatcher) suppressPending() {
	if d == nil {
		return
	}
	d.mu.Lock()
	d.pausedSeq++
	cancels := make([]context.CancelFunc, 0, len(d.activeCancel))
	for convID, cancel := range d.activeCancel {
		if cancel != nil {
			cancels = append(cancels, cancel)
		}
		delete(d.activeCancel, convID)
	}
	for convID, pend := range d.pending {
		pend.sendReceipt = false
		if maxRow := batchMaxRowID(pend.batch); maxRow > pend.suppressedMaxRowID {
			pend.suppressedMaxRowID = maxRow
		}
		d.pending[convID] = pend
	}
	d.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
}

func (d *readReceiptDispatcher) notifyCommitted(conversationID string, batch *db.UnreadReceiptBatch) {
	if d == nil || d.onCursorCommitted == nil || batch == nil {
		return
	}
	mirrorTS := batch.MaxTS
	if mirrorTS <= 0 && batch.Conversation != nil {
		mirrorTS = batch.Conversation.LastMessageTS
	}
	if mirrorTS <= 0 {
		mirrorTS = 1
	}
	d.onCursorCommitted(conversationID, mirrorTS)
}

func (d *readReceiptDispatcher) advanceCursor(conversationID string, batch *db.UnreadReceiptBatch, localOnly bool) bool {
	if d == nil || d.store == nil || batch == nil {
		return false
	}
	maxRowID := batch.LastTargetRowID
	suppressedRowID := int64(0)
	preservePending := batch.HasMore
	if localOnly {
		preservePending = false
		suppressedRowID = batchMaxRowID(batch)
		if suppressedRowID > maxRowID {
			maxRowID = suppressedRowID
		}
	}
	if batch.MaxTS <= 0 && suppressedRowID <= 0 && maxRowID <= 0 {
		return false
	}
	if err := d.store.UpsertReadReceiptCursor(db.ReadReceiptCursor{
		ConversationID:      conversationID,
		LastMessageTS:       batch.MaxTS,
		LastMessageID:       batch.LatestCanonicalID,
		LastMessageRowID:    maxRowID,
		BackdatedFloorRowID: batch.BackdatedFloorRowID,
		AckedIDsAtTS:        batch.AckedIDsAtTS,
		SuppressedRowID:     suppressedRowID,
		PreservePending:     preservePending,
	}); err != nil {
		d.logger.Debug().Err(err).Str("conv_id", conversationID).Msg("Failed to advance read-receipt cursor")
		return false
	}
	return true
}

func (d *readReceiptDispatcher) advanceCursorIfExisting(conversationID string, batch *db.UnreadReceiptBatch) bool {
	if d == nil || d.store == nil || batch == nil || batch.MaxTS <= 0 {
		return false
	}
	cursor, err := d.store.GetReadReceiptCursor(conversationID)
	if err != nil || cursor == nil || cursor.LastMessageTS <= 0 {
		return false
	}
	return d.advanceCursor(conversationID, batch, true)
}

func (d *readReceiptDispatcher) commitSyncCursor(conversationID string, batch *db.UnreadReceiptBatch, onlyIfUnreadOrPending bool) {
	advanced := false
	hasUnreadOrPending := batch.Conversation.UnreadCount > 0 ||
		len(batch.Targets) > 0 ||
		batch.SnapshotMaxRowID > 0 ||
		(batch.Cursor != nil && batch.Cursor.PendingSinceTS > 0)
	if !onlyIfUnreadOrPending || hasUnreadOrPending {
		advanced = d.advanceCursor(conversationID, batch, true)
	} else {
		advanced = d.advanceCursorIfExisting(conversationID, batch)
	}
	if advanced || batch.MaxTS <= 0 {
		d.notifyCommitted(conversationID, batch)
	}
}

func (d *readReceiptDispatcher) prepareAction(conversationID string, batch *db.UnreadReceiptBatch, sendReceipt bool) preparedReadAction {
	if batch == nil || batch.Conversation == nil {
		return preparedReadAction{kind: readActionNoop}
	}
	if !sendReceipt {
		return preparedReadAction{kind: readActionSyncCursor, ifHasUnreadOrPending: true}
	}

	platform := resolveReadReceiptPlatform(conversationID, batch.Conversation)
	switch platform {
	case "google":
		msgID := latestGoogleReadTarget(batch.Targets, batch.TargetRowIDs, batch.FallbackGoogleTargetID)
		if msgID == "" {
			return preparedReadAction{kind: readActionSyncCursor, ifHasUnreadOrPending: true}
		}
		if !d.googleReady() {
			return preparedReadAction{kind: readActionNoop}
		}
		return preparedReadAction{
			kind:        readActionAsync,
			platform:    "google",
			googleMsgID: msgID,
		}
	case "whatsapp":
		batches := buildWhatsAppReadBatches(batch.Targets)
		if len(batches) == 0 {
			return preparedReadAction{kind: readActionSyncCursor, ifHasUnreadOrPending: true}
		}
		if d.markWhatsAppRead == nil && d.markWhatsAppReadCtx == nil {
			return preparedReadAction{kind: readActionNoop}
		}
		return preparedReadAction{
			kind:      readActionAsync,
			platform:  "whatsapp",
			waBatches: batches,
		}
	case "signal":
		signalTargets := buildSignalReadTargets(batch.Targets)
		if len(signalTargets) == 0 {
			return preparedReadAction{kind: readActionSyncCursor, ifHasUnreadOrPending: true}
		}
		if d.markSignalRead == nil && d.markSignalReadCtx == nil {
			return preparedReadAction{kind: readActionNoop}
		}
		return preparedReadAction{
			kind:          readActionAsync,
			platform:      "signal",
			signalTargets: signalTargets,
		}
	default:
		return preparedReadAction{kind: readActionSyncCursor, ifHasUnreadOrPending: true}
	}
}

func (d *readReceiptDispatcher) shouldReportHeld(conversationID string, batch *db.UnreadReceiptBatch, sendReceipt bool) bool {
	if d == nil || !sendReceipt || batch == nil || batch.Conversation == nil {
		return false
	}
	if resolveReadReceiptPlatform(conversationID, batch.Conversation) != "google" {
		return false
	}
	return latestGoogleReadTarget(batch.Targets, batch.TargetRowIDs, batch.FallbackGoogleTargetID) != "" && !d.googleReady()
}

func (d *readReceiptDispatcher) dispatch(conversationID string, batch *db.UnreadReceiptBatch, sendReceipt bool) {
	d.dispatchAtSeq(conversationID, batch, sendReceipt, d.currentPausedSeq())
}

func (d *readReceiptDispatcher) dispatchAtSeq(conversationID string, batch *db.UnreadReceiptBatch, sendReceipt bool, expectedSeq uint64) {
	if d == nil || d.store == nil || batch == nil || batch.Conversation == nil {
		return
	}
	claimed, effectiveSend := d.claimOrQueue(conversationID, batch, sendReceipt, expectedSeq)
	if !claimed {
		return
	}
	d.driveWithSuppression(conversationID, batch, effectiveSend, expectedSeq, 0)
}

func (d *readReceiptDispatcher) drive(conversationID string, batch *db.UnreadReceiptBatch, sendReceipt bool, startSeq uint64) {
	d.driveWithSuppression(conversationID, batch, sendReceipt, startSeq, 0)
}

func (d *readReceiptDispatcher) driveWithSuppression(conversationID string, batch *db.UnreadReceiptBatch, sendReceipt bool, startSeq uint64, suppressedMaxRowID int64) {
	for {
		if sendReceipt && (d.currentPausedSeq() != startSeq || !d.sendEnabled()) {
			sendReceipt = false
		}
		action := d.prepareAction(conversationID, batch, sendReceipt)
		switch action.kind {
		case readActionSyncCursor:
			d.commitSyncCursor(conversationID, batch, action.ifHasUnreadOrPending)
		case readActionNoop:
			if sendReceipt && d.shouldReportHeld(conversationID, batch, sendReceipt) && d.onSendFailed != nil {
				d.onSendFailed(conversationID)
			}
		case readActionAsync:
			snapshot := cloneUnreadBatch(batch)
			go func(b *db.UnreadReceiptBatch, act preparedReadAction, seq uint64, suppFloor int64) {
				ctx, cancel := context.WithTimeout(context.Background(), outboundReadReceiptTimeout)
				d.mu.Lock()
				alreadyPaused := d.pausedSeq != seq || !d.sendEnabled()
				if !alreadyPaused {
					if d.activeCancel == nil {
						d.activeCancel = make(map[string]context.CancelFunc)
					}
					d.activeCancel[conversationID] = cancel
				}
				d.mu.Unlock()
				if alreadyPaused {
					cancel()
					d.commitSyncCursor(conversationID, b, true)
					nextBatch, nextSend, nextSeq, nextSupp, hasNext := d.completeAndPopNext(conversationID, false, 0, suppFloor, seq)
					if hasNext {
						d.driveWithSuppression(conversationID, nextBatch, nextSend, nextSeq, nextSupp)
					}
					return
				}

				var ok bool
				switch act.platform {
				case "google":
					ok = d.sendGoogleRead(ctx, conversationID, act.googleMsgID)
				case "whatsapp":
					ok = d.sendWhatsAppRead(ctx, conversationID, act.waBatches, time.Now())
				case "signal":
					ok = d.sendSignalRead(ctx, conversationID, act.signalTargets)
				}
				d.mu.Lock()
				delete(d.activeCancel, conversationID)
				pausedNow := d.pausedSeq != seq
				d.mu.Unlock()
				cancel()

				if ok {
					if d.advanceCursor(conversationID, b, false) || b.MaxTS <= 0 {
						d.notifyCommitted(conversationID, b)
					}
				} else if pausedNow || !d.sendEnabled() {
					d.commitSyncCursor(conversationID, b, true)
				} else if d.onSendFailed != nil {
					d.onSendFailed(conversationID)
				}
				nextBatch, nextSend, nextSeq, nextSupp, hasNext := d.completeAndPopNext(conversationID, ok && b.HasMore && d.sendEnabled(), b.SnapshotMaxRowID, suppFloor, seq)
				if hasNext {
					d.driveWithSuppression(conversationID, nextBatch, nextSend, nextSeq, nextSupp)
				}
			}(snapshot, action, startSeq, suppressedMaxRowID)
			return
		}

		nextBatch, nextSend, nextSeq, nextSupp, hasNext := d.completeAndPopNext(conversationID, false, 0, suppressedMaxRowID, startSeq)
		if !hasNext {
			return
		}
		batch, sendReceipt, startSeq, suppressedMaxRowID = nextBatch, nextSend, nextSeq, nextSupp
	}
}

func batchMaxRowID(batch *db.UnreadReceiptBatch) int64 {
	if batch == nil {
		return 0
	}
	maxRow := max(batch.SnapshotMaxRowID, max(batch.LastTargetRowID, batch.FirstTargetRowID))
	for _, rowID := range batch.TargetRowIDs {
		if rowID > maxRow {
			maxRow = rowID
		}
	}
	return maxRow
}

func filterUnsuppressedTargets(targets []*db.Message, rowIDs map[string]int64, suppressedMaxRowID int64) ([]*db.Message, bool) {
	if suppressedMaxRowID <= 0 {
		return targets, len(targets) > 0
	}
	kept := make([]*db.Message, 0, len(targets))
	for _, msg := range targets {
		if msg == nil {
			continue
		}
		if rowID := rowIDs[msg.MessageID]; rowID > 0 && rowID <= suppressedMaxRowID {
			continue
		}
		kept = append(kept, msg)
	}
	return kept, len(kept) > 0
}

func cloneUnreadBatch(batch *db.UnreadReceiptBatch) *db.UnreadReceiptBatch {
	if batch == nil {
		return nil
	}
	var convoCopy *db.Conversation
	if batch.Conversation != nil {
		c := *batch.Conversation
		convoCopy = &c
	}
	var cursorCopy *db.ReadReceiptCursor
	if batch.Cursor != nil {
		c := *batch.Cursor
		c.AckedIDsAtTS = append([]string(nil), batch.Cursor.AckedIDsAtTS...)
		cursorCopy = &c
	}
	var rowIDsCopy map[string]int64
	if len(batch.TargetRowIDs) > 0 {
		rowIDsCopy = make(map[string]int64, len(batch.TargetRowIDs))
		for k, v := range batch.TargetRowIDs {
			rowIDsCopy[k] = v
		}
	}
	return &db.UnreadReceiptBatch{
		Conversation:             convoCopy,
		Cursor:                   cursorCopy,
		Targets:                  append([]*db.Message(nil), batch.Targets...),
		TargetRowIDs:             rowIDsCopy,
		MaxTS:                    batch.MaxTS,
		LatestCanonicalID:        batch.LatestCanonicalID,
		FallbackGoogleTargetID:   batch.FallbackGoogleTargetID,
		LastTargetRowID:          batch.LastTargetRowID,
		BackdatedFloorRowID:      batch.BackdatedFloorRowID,
		FirstTargetRowID:         batch.FirstTargetRowID,
		SnapshotMaxRowID:         batch.SnapshotMaxRowID,
		OverallMaxTS:             batch.OverallMaxTS,
		OverallLatestCanonicalID: batch.OverallLatestCanonicalID,
		AckedIDsAtTS:             append([]string(nil), batch.AckedIDsAtTS...),
		HasMore:                  batch.HasMore,
	}
}

func mergeUnreadBatches(prev, next *db.UnreadReceiptBatch) *db.UnreadReceiptBatch {
	if prev == nil {
		return cloneUnreadBatch(next)
	}
	if next == nil {
		return cloneUnreadBatch(prev)
	}
	merged := cloneUnreadBatch(prev)
	if next.Conversation != nil {
		if merged.Conversation == nil {
			c := *next.Conversation
			merged.Conversation = &c
		} else {
			if next.Conversation.UnreadCount > merged.Conversation.UnreadCount {
				merged.Conversation.UnreadCount = next.Conversation.UnreadCount
			}
			if next.Conversation.LastMessageTS > merged.Conversation.LastMessageTS {
				merged.Conversation.LastMessageTS = next.Conversation.LastMessageTS
			}
		}
	}
	seenTargets := make(map[string]struct{}, len(merged.Targets)+len(next.Targets))
	for _, m := range merged.Targets {
		if m != nil {
			seenTargets[m.MessageID] = struct{}{}
		}
	}
	for _, m := range next.Targets {
		if m == nil {
			continue
		}
		if _, ok := seenTargets[m.MessageID]; !ok {
			seenTargets[m.MessageID] = struct{}{}
			merged.Targets = append(merged.Targets, m)
		}
	}
	if len(next.TargetRowIDs) > 0 {
		if merged.TargetRowIDs == nil {
			merged.TargetRowIDs = make(map[string]int64, len(next.TargetRowIDs))
		}
		for k, v := range next.TargetRowIDs {
			if v > merged.TargetRowIDs[k] {
				merged.TargetRowIDs[k] = v
			}
		}
	}
	if next.HasMore {
		merged.HasMore = true
	}
	if next.MaxTS > merged.MaxTS {
		merged.MaxTS = next.MaxTS
		merged.LatestCanonicalID = next.LatestCanonicalID
		merged.FallbackGoogleTargetID = next.FallbackGoogleTargetID
		merged.LastTargetRowID = next.LastTargetRowID
		merged.BackdatedFloorRowID = next.BackdatedFloorRowID
		merged.AckedIDsAtTS = append([]string(nil), next.AckedIDsAtTS...)
	} else if next.MaxTS == merged.MaxTS {
		if next.LastTargetRowID > merged.LastTargetRowID {
			merged.LastTargetRowID = next.LastTargetRowID
			merged.LatestCanonicalID = next.LatestCanonicalID
			if next.FallbackGoogleTargetID != "" {
				merged.FallbackGoogleTargetID = next.FallbackGoogleTargetID
			}
		} else if next.LatestCanonicalID != "" && merged.LatestCanonicalID == "" {
			merged.LatestCanonicalID = next.LatestCanonicalID
		}
		if next.FallbackGoogleTargetID != "" && merged.FallbackGoogleTargetID == "" {
			merged.FallbackGoogleTargetID = next.FallbackGoogleTargetID
		}
		if next.BackdatedFloorRowID > merged.BackdatedFloorRowID {
			merged.BackdatedFloorRowID = next.BackdatedFloorRowID
		}
		merged.AckedIDsAtTS = append(merged.AckedIDsAtTS, next.AckedIDsAtTS...)
	}
	if next.FirstTargetRowID > 0 && (merged.FirstTargetRowID == 0 || next.FirstTargetRowID < merged.FirstTargetRowID) {
		merged.FirstTargetRowID = next.FirstTargetRowID
	}
	if next.SnapshotMaxRowID > merged.SnapshotMaxRowID {
		merged.SnapshotMaxRowID = next.SnapshotMaxRowID
	}
	if next.OverallMaxTS > merged.OverallMaxTS {
		merged.OverallMaxTS = next.OverallMaxTS
		merged.OverallLatestCanonicalID = next.OverallLatestCanonicalID
	}
	return merged
}

func (d *readReceiptDispatcher) claimOrQueue(conversationID string, batch *db.UnreadReceiptBatch, sendReceipt bool, expectedSeq uint64) (bool, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if sendReceipt && d.pausedSeq != expectedSeq {
		sendReceipt = false
	}
	if d.inFlight[conversationID] {
		existing := d.pending[conversationID]
		suppressedMaxRowID := existing.suppressedMaxRowID
		nextSeq := expectedSeq
		var merged *db.UnreadReceiptBatch
		switch {
		case existing.batch == nil:
			merged = cloneUnreadBatch(batch)
			if !sendReceipt {
				if maxRow := batchMaxRowID(batch); maxRow > suppressedMaxRowID {
					suppressedMaxRowID = maxRow
				}
			}
		case !existing.sendReceipt && sendReceipt:
			if maxRow := batchMaxRowID(existing.batch); maxRow > suppressedMaxRowID {
				suppressedMaxRowID = maxRow
			}
			// Drop prior local-only targets entirely even when callers omit TargetRowIDs.
			prevNoTargets := cloneUnreadBatch(existing.batch)
			prevNoTargets.Targets = nil
			prevNoTargets.FallbackGoogleTargetID = ""
			merged = mergeUnreadBatches(prevNoTargets, batch)
		case !sendReceipt:
			if maxRow := batchMaxRowID(batch); maxRow > suppressedMaxRowID {
				suppressedMaxRowID = maxRow
			}
			nextNoTargets := cloneUnreadBatch(batch)
			nextNoTargets.Targets = nil
			nextNoTargets.FallbackGoogleTargetID = ""
			merged = mergeUnreadBatches(existing.batch, nextNoTargets)
		default:
			merged = mergeUnreadBatches(existing.batch, batch)
		}
		if suppressedMaxRowID > 0 && suppressedMaxRowID > merged.SnapshotMaxRowID {
			merged.SnapshotMaxRowID = suppressedMaxRowID
		}
		mergedSend := (existing.sendReceipt || sendReceipt) && sendReceipt
		if existing.sendReceipt && sendReceipt && suppressedMaxRowID > 0 {
			filteredTargets, hasRemaining := filterUnsuppressedTargets(merged.Targets, merged.TargetRowIDs, suppressedMaxRowID)
			merged.Targets = filteredTargets
			mergedSend = hasRemaining || merged.FallbackGoogleTargetID != ""
		} else if !existing.sendReceipt && sendReceipt {
			if suppressedMaxRowID > 0 {
				filteredTargets, hasRemaining := filterUnsuppressedTargets(merged.Targets, merged.TargetRowIDs, suppressedMaxRowID)
				merged.Targets = filteredTargets
				if !hasRemaining {
					merged.FallbackGoogleTargetID = ""
				}
			}
			mergedSend = len(merged.Targets) > 0 || merged.FallbackGoogleTargetID != ""
		} else if !sendReceipt {
			if suppressedMaxRowID > 0 {
				filteredTargets, _ := filterUnsuppressedTargets(merged.Targets, merged.TargetRowIDs, suppressedMaxRowID)
				merged.Targets = filteredTargets
			}
			if !existing.sendReceipt || batchMaxRowID(batch) == 0 {
				merged.Targets = nil
				merged.FallbackGoogleTargetID = ""
				mergedSend = false
			} else {
				mergedSend = len(merged.Targets) > 0
				if !mergedSend {
					merged.FallbackGoogleTargetID = ""
				}
			}
		}
		if existing.sendReceipt && existing.pausedSeq > nextSeq {
			nextSeq = existing.pausedSeq
		}
		d.pending[conversationID] = pendingReadDispatch{
			batch:              merged,
			sendReceipt:        mergedSend,
			pausedSeq:          nextSeq,
			suppressedMaxRowID: suppressedMaxRowID,
		}
		return false, false
	}
	d.inFlight[conversationID] = true
	return true, sendReceipt
}

func (d *readReceiptDispatcher) completeAndPopNext(conversationID string, checkMore bool, checkMaxRowID, suppressedFloor int64, startSeq uint64) (*db.UnreadReceiptBatch, bool, uint64, int64, bool) {
	for {
		d.mu.Lock()
		if d.pausedSeq != startSeq {
			checkMore = false
		}
		pend, hasPending := d.pending[conversationID]
		if hasPending {
			delete(d.pending, conversationID)
			d.mu.Unlock()
			if pend.suppressedMaxRowID > suppressedFloor {
				suppressedFloor = pend.suppressedMaxRowID
			}
			if pend.sendReceipt && !d.sendEnabled() {
				pend.sendReceipt = false
			}
			filtered := d.filterAlreadyAcked(conversationID, pend.batch, suppressedFloor)
			if len(filtered.Targets) == 0 && filtered.FallbackGoogleTargetID == "" {
				pend.sendReceipt = false
			}
			hasMoreTargets := len(filtered.Targets) > 0 ||
				filtered.FallbackGoogleTargetID != "" ||
				!pend.sendReceipt
			if hasMoreTargets {
				return filtered, pend.sendReceipt, pend.pausedSeq, suppressedFloor, true
			}
			if suppressedFloor > 0 && d.store != nil {
				_ = d.store.UpsertReadReceiptCursor(db.ReadReceiptCursor{
					ConversationID:  conversationID,
					SuppressedRowID: suppressedFloor,
				})
			}
			continue
		}
		d.mu.Unlock()

		if checkMore && d.store != nil && d.sendEnabled() {
			nextBatch, err := d.store.SelectUnreadReceiptBatchBoundedWithSuppression(conversationID, 50, checkMaxRowID, suppressedFloor)
			if err == nil && nextBatch != nil {
				nextBatch = d.filterAlreadyAcked(conversationID, nextBatch, suppressedFloor)
				if len(nextBatch.Targets) > 0 {
					if checkMaxRowID > 0 {
						nextBatch.SnapshotMaxRowID = checkMaxRowID
					}
					d.mu.Lock()
					pausedBeforeNext := d.pausedSeq != startSeq
					d.mu.Unlock()
					if pausedBeforeNext || !d.sendEnabled() {
						return nextBatch, false, startSeq, suppressedFloor, true
					}
					return nextBatch, true, startSeq, suppressedFloor, true
				}
				if suppressedFloor > 0 {
					d.commitSyncCursor(conversationID, nextBatch, true)
				}
			}
			checkMore = false
			continue
		}

		d.mu.Lock()
		if _, arrived := d.pending[conversationID]; arrived {
			d.mu.Unlock()
			continue
		}
		delete(d.inFlight, conversationID)
		d.mu.Unlock()
		return nil, false, 0, 0, false
	}
}

func (d *readReceiptDispatcher) filterAlreadyAcked(conversationID string, batch *db.UnreadReceiptBatch, suppressedMaxRowID int64) *db.UnreadReceiptBatch {
	out := cloneUnreadBatch(batch)
	if out == nil {
		return nil
	}
	var cursor *db.ReadReceiptCursor
	if d.store != nil {
		var err error
		cursor, err = d.store.GetReadReceiptCursor(conversationID)
		if err != nil {
			cursor = nil
		}
	}
	if cursor != nil && cursor.SuppressedRowID > suppressedMaxRowID {
		suppressedMaxRowID = cursor.SuppressedRowID
	}
	hasTSWatermark := cursor != nil && cursor.LastMessageTS > 0
	if !hasTSWatermark && suppressedMaxRowID <= 0 {
		return out
	}
	ackedSet := make(map[string]struct{})
	if hasTSWatermark {
		ackedSet = make(map[string]struct{}, len(cursor.AckedIDsAtTS)+1)
		for _, id := range cursor.AckedIDsAtTS {
			ackedSet[id] = struct{}{}
		}
		if cursor.LastMessageID != "" {
			ackedSet[cursor.LastMessageID] = struct{}{}
		}
	}

	remaining := make([]*db.Message, 0, len(out.Targets))
	for _, msg := range out.Targets {
		if msg == nil {
			continue
		}
		rowID := out.TargetRowIDs[msg.MessageID]
		if suppressedMaxRowID > 0 && rowID > 0 && rowID <= suppressedMaxRowID {
			continue
		}
		if hasTSWatermark {
			backdatedFloor := max(cursor.LastMessageRowID, cursor.BackdatedFloorRowID)
			switch {
			case msg.TimestampMS > cursor.LastMessageTS:
				if _, acked := ackedSet[msg.MessageID]; acked {
					continue
				}
			case msg.TimestampMS == cursor.LastMessageTS:
				if _, acked := ackedSet[msg.MessageID]; acked {
					continue
				}
				if cursor.LastMessageRowID > 0 {
					if rowID <= cursor.LastMessageRowID {
						continue
					}
				} else if len(ackedSet) == 0 {
					continue
				}
			default:
				if backdatedFloor <= 0 || rowID <= backdatedFloor {
					continue
				}
			}
		}
		remaining = append(remaining, msg)
	}
	out.Targets = remaining
	if len(remaining) == 0 && (len(batch.Targets) > 0 || (suppressedMaxRowID > 0 && suppressedMaxRowID >= out.SnapshotMaxRowID) || (hasTSWatermark && out.MaxTS <= cursor.LastMessageTS)) {
		out.FallbackGoogleTargetID = ""
	}
	if len(remaining) == 0 && out.Conversation != nil &&
		((suppressedMaxRowID > 0 && suppressedMaxRowID >= out.SnapshotMaxRowID) ||
			(hasTSWatermark && out.MaxTS <= cursor.LastMessageTS)) {
		allAtTSAcked := true
		if hasTSWatermark {
			for _, id := range out.AckedIDsAtTS {
				if _, ok := ackedSet[id]; !ok {
					allAtTSAcked = false
					break
				}
			}
		}
		if allAtTSAcked {
			out.Conversation.UnreadCount = 0
		}
	}
	return out
}

func (d *readReceiptDispatcher) sendGoogleRead(ctx context.Context, conversationID, messageID string) bool {
	if ctx == nil || ctx.Err() != nil || !d.sendEnabled() || !d.googleReady() {
		return false
	}
	if d.getClient == nil {
		return false
	}
	cli := d.getClient()
	if cli == nil || cli.GM == nil {
		return false
	}
	if err := googleMarkRead(ctx, cli, conversationID, messageID); err != nil {
		if ctx.Err() == nil && d.markGoogleAuthExpired != nil {
			d.markGoogleAuthExpired(err)
		}
		d.logger.Warn().Err(err).Str("conv_id", conversationID).Str("msg_id", messageID).Msg("Failed to send Google outbound read receipt")
		return false
	}
	return true
}

func (d *readReceiptDispatcher) sendWhatsAppRead(ctx context.Context, conversationID string, batches []whatsapplive.ReadReceiptBatch, readAt time.Time) bool {
	for _, batch := range batches {
		if ctx == nil || ctx.Err() != nil || !d.sendEnabled() {
			return false
		}
		var err error
		if d.markWhatsAppReadCtx != nil {
			err = d.markWhatsAppReadCtx(ctx, conversationID, batch.MessageIDs, batch.SenderID, readAt)
		} else {
			err = d.markWhatsAppRead(conversationID, batch.MessageIDs, batch.SenderID, readAt)
		}
		if err != nil {
			if errors.Is(err, whatsapplive.ErrReadReceiptSenderUnknown) {
				d.logger.Debug().Err(err).Str("conv_id", conversationID).Str("sender_id", batch.SenderID).Msg("Skipping unsupported WhatsApp read receipt sender")
				continue
			}
			d.logger.Warn().Err(err).Str("conv_id", conversationID).Msg("Failed to send WhatsApp outbound read receipt")
			return false
		}
	}
	return true
}

func (d *readReceiptDispatcher) sendSignalRead(ctx context.Context, conversationID string, targets []signallive.ReadReceiptTarget) bool {
	if ctx == nil || ctx.Err() != nil || !d.sendEnabled() {
		return false
	}
	var err error
	if d.markSignalReadCtx != nil {
		err = d.markSignalReadCtx(ctx, conversationID, targets)
	} else {
		err = d.markSignalRead(conversationID, targets)
	}
	if err != nil {
		if errors.Is(err, signallive.ErrReadReceiptTargetUnsupported) {
			// Valid batches (if partial) were sent, and permanently unsupported
			// targets cannot be sent on retry; advance watermark cleanly.
			d.logger.Debug().Err(err).Str("conv_id", conversationID).Msg("Skipping unsupported Signal read receipt target")
			return true
		}
		d.logger.Warn().Err(err).Str("conv_id", conversationID).Msg("Failed to send Signal outbound read receipt")
		return false
	}
	return true
}

func resolveReadReceiptPlatform(conversationID string, convo *db.Conversation) string {
	if strings.HasPrefix(conversationID, "whatsapp:") {
		return "whatsapp"
	}
	if strings.HasPrefix(conversationID, "signal:") || strings.HasPrefix(conversationID, "signal-group:") {
		return "signal"
	}
	if convo != nil {
		switch strings.ToLower(strings.TrimSpace(convo.SourcePlatform)) {
		case "whatsapp":
			return "whatsapp"
		case "signal":
			return "signal"
		case "", "sms", "rcs":
			return "google"
		default:
			return strings.ToLower(strings.TrimSpace(convo.SourcePlatform))
		}
	}
	return "google"
}

func latestGoogleReadTarget(targets []*db.Message, targetRowIDs map[string]int64, fallbackID string) string {
	var bestID string
	var bestTS int64
	var bestSeq int64
	found := false
	for _, msg := range targets {
		if msg == nil || msg.IsFromMe || msg.FromHistorySync {
			continue
		}
		id := strings.TrimSpace(msg.MessageID)
		if id == "" || strings.HasPrefix(id, "tmp_") {
			continue
		}
		seq := targetRowIDs[id]
		if !found ||
			msg.TimestampMS > bestTS ||
			(msg.TimestampMS == bestTS && seq >= bestSeq) {
			bestID = id
			bestTS = msg.TimestampMS
			bestSeq = seq
			found = true
		}
	}
	if found {
		return bestID
	}
	trimmed := strings.TrimSpace(fallbackID)
	if trimmed != "" && !strings.HasPrefix(trimmed, "tmp_") {
		return trimmed
	}
	return ""
}

func buildWhatsAppReadBatches(targets []*db.Message) []whatsapplive.ReadReceiptBatch {
	waTargets := make([]whatsapplive.ReadReceiptTarget, 0, len(targets))
	for _, msg := range targets {
		if msg == nil || msg.IsFromMe {
			continue
		}
		remoteID := strings.TrimSpace(msg.SourceID)
		if remoteID == "" {
			remoteID = strings.TrimPrefix(strings.TrimSpace(msg.MessageID), "whatsapp:")
		}
		if remoteID == "" || strings.HasPrefix(remoteID, "tmp_") {
			continue
		}
		waTargets = append(waTargets, whatsapplive.ReadReceiptTarget{
			MessageID: remoteID,
			SenderID:  strings.TrimSpace(msg.SenderNumber),
		})
	}
	return whatsapplive.GroupReadReceiptBatches(waTargets)
}

func buildSignalReadTargets(targets []*db.Message) []signallive.ReadReceiptTarget {
	out := make([]signallive.ReadReceiptTarget, 0, len(targets))
	for _, msg := range targets {
		if msg == nil || msg.IsFromMe || msg.TimestampMS <= 0 {
			continue
		}
		remoteID := strings.TrimSpace(msg.SourceID)
		if remoteID == "" {
			remoteID = strings.TrimPrefix(strings.TrimSpace(msg.MessageID), "signal:")
		}
		if !v2keys.IsSignalIncomingSourceID(remoteID) {
			continue
		}
		out = append(out, signallive.ReadReceiptTarget{
			RemoteID: remoteID,
			AuthorID: strings.TrimSpace(msg.SenderNumber),
			Outgoing: false,
			SentAt:   time.UnixMilli(msg.TimestampMS),
		})
	}
	return out
}
