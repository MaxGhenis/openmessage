package signallive

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/maxghenis/openmessage/internal/v2keys"
)

// ErrReadReceiptTargetUnsupported reports an incoming Signal target that cannot
// be addressed with a read receipt (for example, a desktop import lacking a
// sent timestamp or a group message with no stored sender).
var ErrReadReceiptTargetUnsupported = errors.New("signal read receipt target is unsupported")

// ErrReadReceiptClientChanged reports that the Signal daemon that received the
// message is no longer the active daemon on the bridge.
var ErrReadReceiptClientChanged = errors.New("signal read receipt receiving client is no longer current")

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
}

func buildReadReceiptBatches(
	conversationID string,
	targets []ReadReceiptTarget,
	resolveAuthor func(string) string,
) ([]readReceiptBatch, error) {
	convTarget, isGroup, err := parseConversationTarget(conversationID)
	if err != nil {
		return nil, err
	}

	var batches []readReceiptBatch
	byRecipient := make(map[string]int, len(targets))
	seenTS := make(map[string]map[int64]struct{}, len(targets))
	var unsupported error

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
			continue
		}
		seenTS[author][ts] = struct{}{}
		batches[idx].timestamps = append(batches[idx].timestamps, ts)
	}
	return batches, unsupported
}

// SendReadReceiptRequest sends Signal read receipts for the incoming targets in
// conversationID, grouped per sender with their sent timestamps.
func (b *Bridge) SendReadReceiptRequest(conversationID string, targets []ReadReceiptTarget) error {
	return b.SendReadReceiptRequestContext(context.Background(), conversationID, targets)
}

// SendReadReceiptRequestContext sends Signal read receipts while honoring ctx
// cancellation across batches and signal-cli invocations.
func (b *Bridge) SendReadReceiptRequestContext(ctx context.Context, conversationID string, targets []ReadReceiptTarget) error {
	status := b.Status()
	account := strings.TrimSpace(status.Account)
	if !status.Connected || account == "" {
		return commandNotDispatchedError("send Signal read receipt", errors.New("signal live sync is not connected"), nil)
	}
	return b.sendReadReceiptWithDaemon(ctx, b.activeDaemon(), account, conversationID, targets)
}

// SendReadReceiptWithDaemon sends Signal read receipts strictly through client
// and only when client is still the active daemon on b.
func (b *Bridge) SendReadReceiptWithDaemon(ctx context.Context, client SignalDaemon, conversationID string, targets []ReadReceiptTarget) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return commandNotDispatchedError("send Signal read receipt", err, nil)
	}
	if len(targets) == 0 {
		return commandNotDispatchedError("send Signal read receipt", errors.New("at least one Signal read receipt target is required"), nil)
	}
	b.daemonMu.RLock()
	currentDaemon := b.daemon
	b.daemonMu.RUnlock()
	if client == nil || currentDaemon != client {
		return ErrReadReceiptClientChanged
	}
	status := b.Status()
	account := strings.TrimSpace(status.Account)
	if !status.Connected || account == "" {
		return commandNotDispatchedError("send Signal read receipt", errSignalDaemonNotRunning, nil)
	}
	return b.sendReadReceiptWithDaemon(ctx, client, account, conversationID, targets)
}

func (b *Bridge) sendReadReceiptWithDaemon(ctx context.Context, daemon SignalDaemon, account string, conversationID string, targets []ReadReceiptTarget) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return commandNotDispatchedError("send Signal read receipt", err, nil)
	}
	if len(targets) == 0 {
		return errors.New("at least one Signal read receipt target is required")
	}

	resolvedAuthors := make(map[string]string, len(targets))
	batches, unsupported := buildReadReceiptBatches(conversationID, targets, func(value string) string {
		if cached, ok := resolvedAuthors[value]; ok {
			return cached
		}
		resolved := b.resolveContactAddressAtCapture(value)
		if resolved == "" {
			resolved = normalizeSignalAddress(value)
		}
		resolvedAuthors[value] = resolved
		return resolved
	})
	if err := ctx.Err(); err != nil {
		return commandNotDispatchedError("send Signal read receipt", err, nil)
	}
	if len(batches) == 0 {
		if unsupported != nil {
			return unsupported
		}
		return ErrReadReceiptTargetUnsupported
	}

	var firstErr error
	for _, batch := range batches {
		if err := ctx.Err(); err != nil {
			return commandNotDispatchedError("send Signal read receipt", err, nil)
		}
		params := map[string]any{
			"account":         account,
			"recipient":       batch.recipient,
			"targetTimestamp": batch.timestamps,
			"type":            "read",
		}
		if err := b.callDaemonCommandContextWithDaemon(ctx, daemon, "send Signal read receipt", "sendReceipt", params); err != nil {
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	if firstErr != nil {
		return firstErr
	}
	return nil
}
