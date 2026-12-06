package signallive

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/maxghenis/openmessage/internal/v2keys"
)

// ErrReadReceiptTargetUnsupported reports an incoming Signal target that cannot
// be addressed with a read receipt (for example, a desktop import lacking a
// sent timestamp or a group message with no stored sender).
var ErrReadReceiptTargetUnsupported = errors.New("signal read receipt target is unsupported")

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
	if len(targets) == 0 {
		return errors.New("at least one Signal read receipt target is required")
	}
	account, err := b.usableAccount()
	if err != nil {
		return err
	}
	batches, unsupported := buildReadReceiptBatches(conversationID, targets, b.resolveContactAddressForRequest)
	if len(batches) == 0 {
		return unsupported
	}

	for _, batch := range batches {
		args := make([]string, 0, 7+len(batch.timestamps))
		args = append(args, "-a", account, "sendReceipt", "--type", "read", "-t")
		for _, ts := range batch.timestamps {
			args = append(args, strconv.FormatInt(ts, 10))
		}
		args = append(args, "--", batch.recipient)

		if err := b.lockForRequest(); err != nil {
			return gateNotDispatchedError("send Signal read receipt", err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), sendTimeout)
		output, cmdErr := runSignalCLI(ctx, b.configDir, args...)
		cancel()
		b.commandMu.Unlock()
		if cmdErr != nil {
			return commandError("send Signal read receipt", cmdErr, output)
		}
	}
	return unsupported
}
