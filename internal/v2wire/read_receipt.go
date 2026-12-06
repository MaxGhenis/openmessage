package v2wire

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/maxghenis/openmessage/internal/messaging"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
	"github.com/maxghenis/openmessage/internal/v2keys"
)

// SubmitMarkReadV2 advances the local v2 read cursor and, when sendReceipt is
// true and the account declares ReadReceipts, enqueues durable outbound read
// receipts via MessageService.MarkRead for unacknowledged incoming messages.
func SubmitMarkReadV2(
	ctx context.Context,
	deps NativeDeps,
	conversationID string,
	sendReceipt bool,
	now time.Time,
) error {
	if err := validateNativeSubmitDeps(ctx, deps); err != nil {
		return err
	}
	if now.IsZero() {
		now = time.Now()
	}
	conversation, err := resolveNativeConversation(deps.V2, conversationID)
	if err != nil {
		return err
	}

	nowMS := now.UnixMilli()
	deviceID := localDeviceID(conversation.AccountID)
	if err := ensureLocalDevice(deps.V2, conversation.AccountID, nowMS); err != nil {
		return err
	}

	var hasCursor bool
	var cursorLastAtMS int64
	if cursor, cursorErr := deps.V2.GetReadCursor(deviceID, conversation.ConversationID); cursorErr == nil {
		hasCursor = true
		cursorLastAtMS = cursor.LastReadAtMS
	} else if !errors.Is(cursorErr, sqlite.ErrNotFound) {
		return fmt.Errorf("load v2 read cursor for %q: %w", conversation.ConversationID, cursorErr)
	}

	repo, err := sqlite.NewMessageRepository(deps.V2, time.Now)
	if err != nil {
		return fmt.Errorf("open v2 message repository: %w", err)
	}
	recent, err := repo.ListMessagesByConversation(ctx, conversation.ConversationID, 0, "", 50)
	if err != nil {
		return fmt.Errorf("list v2 messages for %q: %w", conversation.ConversationID, err)
	}

	var incoming []sqlite.Message
	var latestMessageID string
	var latestMessageAtMS int64
	for _, msg := range recent {
		if msg.OccurredAtMS > latestMessageAtMS {
			latestMessageAtMS = msg.OccurredAtMS
			latestMessageID = msg.MessageID
		}
		if msg.Direction != sqlite.MessageDirectionIncoming {
			continue
		}
		if hasCursor && msg.OccurredAtMS <= cursorLastAtMS {
			continue
		}
		incoming = append(incoming, msg)
		if !hasCursor {
			// On a thread with no prior v2 cursor, only acknowledge the latest
			// incoming message rather than re-receipting historical backlog.
			break
		}
		if len(incoming) >= 20 {
			break
		}
	}

	// Reverse newest-first into chronological order.
	for i, j := 0, len(incoming)-1; i < j; i, j = i+1, j-1 {
		incoming[i], incoming[j] = incoming[j], incoming[i]
	}

	if sendReceipt && len(incoming) > 0 && deps.Registry.Capabilities(conversation.AccountID).ReadReceipts {
		targets := incoming
		if conversation.AccountID == googleAccountID {
			targets = incoming[len(incoming)-1:]
		}
		var firstErr error
		for _, target := range targets {
			_, err := deps.Service.MarkRead(ctx, messaging.MarkReadCommand{
				CommonCommand: messaging.CommonCommand{
					AccountID:      conversation.AccountID,
					ConversationID: conversation.ConversationID,
					IdempotencyKey: "mark-read:" + deviceID + ":" + target.MessageID,
				},
				DeviceID:          deviceID,
				LastReadMessageID: target.MessageID,
				LastReadAt:        time.UnixMilli(maxInt64(nowMS, target.OccurredAtMS)),
			})
			if err != nil && firstErr == nil {
				firstErr = err
			}
		}
		if firstErr != nil {
			return firstErr
		}
	}

	cursorAtMS := maxInt64(nowMS, latestMessageAtMS)
	var cursorMsgID *string
	if latestMessageID != "" {
		cursorMsgID = &latestMessageID
	}
	if err := deps.V2.UpsertReadCursor(sqlite.ReadCursor{
		AccountID:         conversation.AccountID,
		DeviceID:          deviceID,
		ConversationID:    conversation.ConversationID,
		LastReadMessageID: cursorMsgID,
		LastReadAtMS:      cursorAtMS,
		UpdatedAtMS:       nowMS,
	}); err != nil {
		return fmt.Errorf("advance v2 read cursor for %q: %w", conversation.ConversationID, err)
	}
	return nil
}

func resolveNativeConversation(store *sqlite.Store, id string) (sqlite.Conversation, error) {
	trimmed := strings.TrimSpace(id)
	if trimmed == "" {
		return sqlite.Conversation{}, fmt.Errorf("%w: conversation_id is required", messaging.ErrInvalidCommand)
	}
	conv, err := store.GetConversation(trimmed)
	if err == nil {
		return conv, nil
	}
	if !errors.Is(err, sqlite.ErrNotFound) {
		return sqlite.Conversation{}, fmt.Errorf("resolve v2 conversation %q: %w", trimmed, err)
	}

	accounts, listErr := store.ListAccounts()
	if listErr != nil {
		return sqlite.Conversation{}, fmt.Errorf("resolve v2 conversation %q: %w", trimmed, listErr)
	}
	var best *sqlite.Conversation
	for _, account := range accounts {
		remoteID := v2keys.NormalizeRemoteConversationID(platformForBridgeKey(account.BridgeKey), trimmed)
		candidate, lookupErr := store.GetConversationByRemote(account.AccountID, remoteID)
		if lookupErr != nil {
			continue
		}
		if best == nil || candidate.LastMessageAtMS > best.LastMessageAtMS ||
			(candidate.LastMessageAtMS == best.LastMessageAtMS && candidate.ConversationID < best.ConversationID) {
			copyConv := candidate
			best = &copyConv
		}
	}
	if best == nil {
		return sqlite.Conversation{}, fmt.Errorf("resolve v2 conversation %q: %w", trimmed, sqlite.ErrNotFound)
	}
	return *best, nil
}

func platformForBridgeKey(bridgeKey string) string {
	switch strings.TrimSpace(bridgeKey) {
	case "google_messages":
		return "sms"
	case "whatsmeow":
		return "whatsapp"
	case "signal_cli":
		return "signal"
	default:
		return strings.TrimSpace(bridgeKey)
	}
}

func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}
