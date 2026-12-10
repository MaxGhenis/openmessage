package signallive

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/v2keys"
)

// ErrReadReceiptTargetUnsupported reports an incoming Signal target that cannot
// be addressed with a read receipt (for example, a desktop import lacking a
// sent timestamp or a group message with no stored sender).
var ErrReadReceiptTargetUnsupported = errors.New("signal read receipt target is unsupported")

// ErrReceiveRecoveryBusy reports that receive-recovery replay holds recoveryMu
// so read receipts fail fast without waiting in Status().
var ErrReceiveRecoveryBusy = errors.New("signal receive recovery replay in progress")

type receiveRecoveryBusyError struct {
	prefix string
}

func (e *receiveRecoveryBusyError) Error() string {
	return e.prefix + ": " + ErrReceiveRecoveryBusy.Error()
}

func (e *receiveRecoveryBusyError) Unwrap() error {
	return ErrReceiveRecoveryBusy
}

func (*receiveRecoveryBusyError) SignalSendNotDispatched() {}

// ReadReceiptStatus returns the bridge connection snapshot without blocking on
// recoveryMu. When recoveryMu is held (such as during receive-recovery
// replay), ready is false so read receipts fail fast instead of stalling the
// send queue in Status().
func (b *Bridge) ReadReceiptStatus() (StatusSnapshot, bool) {
	if b == nil {
		return StatusSnapshot{}, true
	}
	if !b.recoveryMu.TryLock() {
		return StatusSnapshot{}, false
	}
	b.recoveryMu.Unlock()
	b.mu.RLock()
	account := b.account
	if account == "" {
		account = b.firstStoredAccount()
	}
	snapshot := StatusSnapshot{
		Connected: b.connected,
		Paired:    account != "",
		Account:   account,
	}
	b.mu.RUnlock()
	return snapshot, true
}

// PartialReadReceiptUnsupportedError reports that valid batches were dispatched,
// while one or more additional targets in the request were unsupported.
type PartialReadReceiptUnsupportedError struct {
	Cause          error
	UnsupportedIDs []string
}

func (e *PartialReadReceiptUnsupportedError) Error() string {
	return "dispatched valid Signal read receipts; " + e.Cause.Error()
}

func (e *PartialReadReceiptUnsupportedError) Unwrap() error {
	return e.Cause
}

// UnsupportedReadTargetIDs returns the remote target IDs that were unsupported.
func (e *PartialReadReceiptUnsupportedError) UnsupportedReadTargetIDs() []string {
	return append([]string(nil), e.UnsupportedIDs...)
}

// IsPartialReadReceiptUnsupported reports whether err is a partial-unsupported
// result where at least one valid read receipt batch was already dispatched.
func IsPartialReadReceiptUnsupported(err error) bool {
	var partial *PartialReadReceiptUnsupportedError
	return errors.As(err, &partial)
}

type PartialReadReceiptSendError struct {
	Cause          error
	DispatchedIDs  []string
	UncertainIDs   []string
	UnsupportedIDs []string
	NotDispatched  bool
}

// DispatchedReadTargetIDs returns the remote target IDs whose recipient batch
// was already sent before the failure.
func (e *PartialReadReceiptSendError) DispatchedReadTargetIDs() []string {
	if e == nil || len(e.DispatchedIDs) == 0 {
		return nil
	}
	return append([]string(nil), e.DispatchedIDs...)
}

// UncertainReadTargetIDs returns any remote target IDs from the failing batch
// whose dispatch certainty is unknown.
func (e *PartialReadReceiptSendError) UncertainReadTargetIDs() []string {
	if e == nil || len(e.UncertainIDs) == 0 {
		return nil
	}
	return append([]string(nil), e.UncertainIDs...)
}

// UnsupportedReadTargetIDs returns any remote target IDs known to be
// permanently unsupported alongside a partial or interrupted read-receipt send.
func (e *PartialReadReceiptSendError) UnsupportedReadTargetIDs() []string {
	if e == nil || len(e.UnsupportedIDs) == 0 {
		return nil
	}
	return append([]string(nil), e.UnsupportedIDs...)
}

func (e *PartialReadReceiptSendError) Error() string {
	if e == nil || e.Cause == nil {
		return ""
	}
	return e.Cause.Error()
}

func (e *PartialReadReceiptSendError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// IsPartialReadReceiptSendError reports whether a read-receipt send failed
// after one or more prior recipient batches already dispatched.
func IsPartialReadReceiptSendError(err error) bool {
	var partial *PartialReadReceiptSendError
	return errors.As(err, &partial) && !partial.NotDispatched
}

// ReadReceiptTarget describes one Signal message to acknowledge with a read receipt.
type ReadReceiptTarget struct {
	RemoteID string
	AuthorID string
	Outgoing bool
	SentAt   time.Time
}

type readReceiptBatch struct {
	recipient  string
	timestamps []int64
	remoteIDs  []string
}

func buildReadReceiptBatches(
	conversationID string,
	targets []ReadReceiptTarget,
	resolveAuthor func(string) string,
) ([]readReceiptBatch, error, []string) {
	convTarget, isGroup, err := parseConversationTarget(conversationID)
	if err != nil {
		return nil, err, nil
	}

	var batches []readReceiptBatch
	byRecipient := make(map[string]int, len(targets))
	seenTS := make(map[string]map[int64]struct{}, len(targets))
	var unsupported error
	var unsupportedIDs []string

	for _, target := range targets {
		if target.Outgoing {
			continue
		}
		remoteID := strings.TrimPrefix(strings.TrimSpace(target.RemoteID), "signal:")
		ts := target.SentAt.UnixMilli()
		if !v2keys.IsSignalIncomingSourceID(remoteID) || ts <= 0 {
			if unsupported == nil {
				unsupported = ErrReadReceiptTargetUnsupported
			}
			if rawID := strings.TrimSpace(target.RemoteID); rawID != "" {
				unsupportedIDs = append(unsupportedIDs, rawID)
			}
			continue
		}

		author := normalizeSignalAddress(target.AuthorID)
		if author == "" && !isGroup {
			author = convTarget
		}
		if author != "" && resolveAuthor != nil {
			author = normalizeSignalAddress(resolveAuthor(author))
		}
		if author == "" {
			if unsupported == nil {
				unsupported = ErrReadReceiptTargetUnsupported
			}
			if rawID := strings.TrimSpace(target.RemoteID); rawID != "" {
				unsupportedIDs = append(unsupportedIDs, rawID)
			}
			continue
		}

		idx, ok := byRecipient[author]
		if !ok {
			idx = len(batches)
			byRecipient[author] = idx
			batches = append(batches, readReceiptBatch{recipient: author})
			seenTS[author] = make(map[int64]struct{})
		}
		if _, dup := seenTS[author][ts]; dup {
			if rawID := strings.TrimSpace(target.RemoteID); rawID != "" {
				batches[idx].remoteIDs = append(batches[idx].remoteIDs, rawID)
			}
			continue
		}
		seenTS[author][ts] = struct{}{}
		batches[idx].timestamps = append(batches[idx].timestamps, ts)
		if rawID := strings.TrimSpace(target.RemoteID); rawID != "" {
			batches[idx].remoteIDs = append(batches[idx].remoteIDs, rawID)
		}
	}
	return batches, unsupported, unsupportedIDs
}

// SendReadReceiptRequest sends Signal read receipts for the incoming targets in
// conversationID, grouped per sender with their sent timestamps.
func (b *Bridge) SendReadReceiptRequest(conversationID string, targets []ReadReceiptTarget) error {
	return b.SendReadReceiptRequestContext(context.Background(), conversationID, targets)
}

// SendReadReceiptRequestContext sends Signal read receipts while honoring ctx
// cancellation across batches and signal-cli invocations.
func (b *Bridge) SendReadReceiptRequestContext(ctx context.Context, conversationID string, targets []ReadReceiptTarget) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return commandNotDispatchedError("send Signal read receipt", err, nil)
	}
	if len(targets) == 0 {
		return errors.New("at least one Signal read receipt target is required")
	}
	progress := bridge.ReadReceiptProgressFromContext(ctx)
	if !progress.BeginTracking() {
		return commandNotDispatchedError("send Signal read receipt", context.DeadlineExceeded, nil)
	}
	status, ready := b.ReadReceiptStatus()
	if !ready {
		return &receiveRecoveryBusyError{prefix: "send Signal read receipt"}
	}
	account := strings.TrimSpace(status.Account)
	if !status.Connected || account == "" {
		return errors.New("signal live sync is not connected")
	}
	refreshedContacts := false
	resolvedAuthors := make(map[string]string, len(targets))
	batches, unsupported, unsupportedIDs := buildReadReceiptBatches(conversationID, targets, func(value string) string {
		if cached, ok := resolvedAuthors[value]; ok {
			return cached
		}
		resolved := b.resolveContactAddressWithRefresh(ctx, value, !refreshedContacts, func() {
			refreshedContacts = true
		})
		resolvedAuthors[value] = resolved
		return resolved
	})
	if err := ctx.Err(); err != nil {
		return commandNotDispatchedError("send Signal read receipt", err, nil)
	}
	progress.MarkUnsupported(unsupportedIDs)
	if len(batches) == 0 {
		return unsupported
	}

	dispatched := 0
	var dispatchedIDs []string
	var firstPermanentErr error
	for i, batch := range batches {
		cancelErr := ctx.Err()
		if cancelErr == nil && !progress.BeginBatch(batch.remoteIDs) {
			cancelErr = context.DeadlineExceeded
		}
		if cancelErr != nil {
			if dispatched > 0 {
				return &PartialReadReceiptSendError{
					Cause:          commandError("send Signal read receipt", cancelErr, nil),
					DispatchedIDs:  append([]string(nil), dispatchedIDs...),
					UnsupportedIDs: append([]string(nil), unsupportedIDs...),
				}
			}
			gateErr := commandNotDispatchedError("send Signal read receipt", cancelErr, nil)
			if len(unsupportedIDs) > 0 {
				return &PartialReadReceiptSendError{
					Cause:          gateErr,
					UnsupportedIDs: append([]string(nil), unsupportedIDs...),
					NotDispatched:  true,
				}
			}
			return gateErr
		}
		params := map[string]any{
			"account":         account,
			"recipient":       batch.recipient,
			"targetTimestamp": batch.timestamps,
			"type":            "read",
		}
		if cmd := b.callDaemonCommandContext(ctx, "send Signal read receipt", "sendReceipt", params); cmd != nil {
			if IsPermanentRecipientError(cmd) && (dispatched > 0 || i < len(batches)-1 || unsupported != nil) {
				progress.FinishBatchUnsupported()
				if firstPermanentErr == nil {
					firstPermanentErr = cmd
				}
				if unsupported == nil {
					unsupported = ErrReadReceiptTargetUnsupported
				}
				unsupportedIDs = append(unsupportedIDs, batch.remoteIDs...)
				continue
			}
			isUncertain := !IsRateLimitError(cmd) && !IsSendAccountInvalidError(cmd) && !IsSendNotDispatchedError(cmd) && !IsPermanentRecipientError(cmd)
			if isUncertain {
				progress.FinishBatchUncertain()
			} else {
				progress.FinishBatchNotDispatched()
			}
			if dispatched > 0 || len(unsupportedIDs) > 0 || i < len(batches)-1 {
				var uncertainIDs []string
				if isUncertain {
					uncertainIDs = append([]string(nil), batch.remoteIDs...)
				}
				return &PartialReadReceiptSendError{
					Cause:          cmd,
					DispatchedIDs:  append([]string(nil), dispatchedIDs...),
					UncertainIDs:   uncertainIDs,
					UnsupportedIDs: append([]string(nil), unsupportedIDs...),
					NotDispatched:  dispatched == 0,
				}
			}
			return cmd
		}
		progress.FinishBatchDispatched()
		dispatched++
		dispatchedIDs = append(dispatchedIDs, batch.remoteIDs...)
	}
	if dispatched == 0 && firstPermanentErr != nil {
		return firstPermanentErr
	}
	if unsupported != nil {
		return &PartialReadReceiptUnsupportedError{
			Cause:          unsupported,
			UnsupportedIDs: unsupportedIDs,
		}
	}
	return nil
}

type signalSyncReadMessage struct {
	Sender       string `json:"sender"`
	SenderNumber string `json:"senderNumber"`
	SenderUUID   string `json:"senderUuid"`
	Timestamp    int64  `json:"timestamp"`
}

func (b *Bridge) handleSyncReadMessages(account string, readMessages []signalSyncReadMessage) {
	if b == nil || b.store == nil || len(readMessages) == 0 {
		return
	}
	type selfReadConv struct {
		maxTS    int64
		latestID string
		idsAtTS  []string
	}
	byConv := map[string]*selfReadConv{}

	for _, item := range readMessages {
		if item.Timestamp <= 0 {
			continue
		}
		sender := b.resolveContactAddress(firstNonEmpty(item.SenderNumber, item.Sender, item.SenderUUID))
		if sender == "" || addressesMatch(sender, account) {
			continue
		}
		candidates, err := b.store.GetIncomingMessagesByPlatformAtTimestamp("signal", item.Timestamp)
		if err != nil {
			b.logger.Warn().Err(err).Int64("ts", item.Timestamp).Msg("Failed to query Signal messages for sync read receipt")
			continue
		}
		for _, msg := range candidates {
			if msg == nil {
				continue
			}
			matchesSender := (msg.SenderNumber != "" && addressesMatch(msg.SenderNumber, sender)) ||
				msg.ConversationID == signalConversationID(sender, "") ||
				msg.MessageID == "signal:"+v2keys.SignalIncomingSourceID(msg.ConversationID, sender, item.Timestamp)
			if !matchesSender {
				continue
			}
			entry := byConv[msg.ConversationID]
			if entry == nil {
				entry = &selfReadConv{}
				byConv[msg.ConversationID] = entry
			}
			if msg.TimestampMS > entry.maxTS {
				entry.maxTS = msg.TimestampMS
				entry.latestID = msg.MessageID
				entry.idsAtTS = []string{msg.MessageID}
			} else if msg.TimestampMS == entry.maxTS {
				entry.latestID = msg.MessageID
				entry.idsAtTS = append(entry.idsAtTS, msg.MessageID)
			}
		}
	}

	changedAny := false
	for convID, entry := range byConv {
		changed, err := b.store.ReconcileUnreadAfterSelfRead(convID, entry.maxTS, entry.latestID, entry.idsAtTS)
		if err != nil {
			b.logger.Warn().Err(err).Str("conv_id", convID).Msg("Failed to reconcile Signal sync read state")
			continue
		}
		if changed {
			changedAny = true
		}
	}
	if changedAny && b.callbacks.OnConversationsChange != nil {
		b.callbacks.OnConversationsChange()
	}
}
