package v2wire

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/messaging"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
)

var (
	// ErrEditTargetUnavailable reports that an edit names no stored message in
	// the requested conversation.
	ErrEditTargetUnavailable = errors.New("edit target is unavailable")

	// ErrEditNotEditable reports that the target message cannot be edited
	// (incoming, attachment, pending/failed send, or deleted).
	ErrEditNotEditable = errors.New("message cannot be edited")
)

type EditInput struct {
	ConversationID string
	MessageID      string
	Body           string
}

type EditResult struct {
	ConversationID string
	MessageID      string
	Body           string
}

// EditMessageV2 validates a v2 edit request, dispatches it through the
// account's EditSender capability, and updates the normalized v2 message row.
func EditMessageV2(
	ctx context.Context,
	deps NativeDeps,
	input EditInput,
) (EditResult, error) {
	if ctx == nil {
		return EditResult{}, errors.New("edit v2 message: context is nil")
	}
	if err := ctx.Err(); err != nil {
		return EditResult{}, fmt.Errorf("edit v2 message: %w", err)
	}
	if deps.V2 == nil {
		return EditResult{}, errors.New("edit v2 message: v2 store is nil")
	}
	if deps.Registry == nil {
		return EditResult{}, errors.New("edit v2 message: registry is nil")
	}

	messageID := strings.TrimSpace(input.MessageID)
	body := strings.TrimSpace(input.Body)
	if messageID == "" || body == "" {
		return EditResult{}, fmt.Errorf("%w: message_id and body are required", messaging.ErrInvalidCommand)
	}

	repository, err := sqlite.NewMessageRepository(deps.V2, time.Now)
	if err != nil {
		return EditResult{}, fmt.Errorf("resolve v2 edit target %q: %w", messageID, err)
	}
	target, err := repository.GetMessage(ctx, messageID)
	if errors.Is(err, sqlite.ErrNotFound) {
		return EditResult{}, fmt.Errorf("%w: no v2 message %q", ErrEditTargetUnavailable, messageID)
	}
	if err != nil {
		return EditResult{}, fmt.Errorf("resolve v2 edit target %q: %w", messageID, err)
	}

	conversation, err := deps.V2.GetConversation(target.ConversationID)
	if err != nil {
		return EditResult{}, fmt.Errorf("resolve v2 conversation %q of edit target %q: %w", target.ConversationID, messageID, err)
	}
	if !namesConversation(input.ConversationID, conversation) {
		return EditResult{}, fmt.Errorf("%w: v2 message %q is not in conversation %q", ErrEditTargetUnavailable, messageID, strings.TrimSpace(input.ConversationID))
	}
	if !deps.Registry.Capabilities(target.AccountID).EditMessage {
		return EditResult{}, fmt.Errorf("%w: account %q does not support message edits", ErrPlatformNotSendable, target.AccountID)
	}
	if target.Direction != sqlite.MessageDirectionOutgoing || target.State == sqlite.MessageStateDeleted {
		return EditResult{}, fmt.Errorf("%w: only active outgoing messages can be edited", ErrEditNotEditable)
	}
	if _, hasAttachment, err := repository.FirstAttachmentMIME(ctx, target.MessageID); err != nil {
		return EditResult{}, fmt.Errorf("inspect attachments for edit target %q: %w", messageID, err)
	} else if hasAttachment {
		return EditResult{}, fmt.Errorf("%w: media messages cannot be edited", ErrEditNotEditable)
	}

	outbox, err := sqlite.NewOutboxRepository(deps.V2, time.Now)
	if err != nil {
		return EditResult{}, fmt.Errorf("create outbox repository for edit target %q: %w", messageID, err)
	}
	sentAtMS := target.OccurredAtMS
	if state, confirmedAtMS, ok, err := outbox.LatestDeliveryForLocalMessage(ctx, target.AccountID, target.MessageID); err != nil {
		return EditResult{}, fmt.Errorf("check send state for edit target %q: %w", messageID, err)
	} else if ok {
		if state != sqlite.OutboxConfirmed && state != sqlite.OutboxStoreFailed {
			return EditResult{}, fmt.Errorf("%w: message has not finished sending", ErrEditNotEditable)
		}
		if confirmedAtMS > sentAtMS {
			sentAtMS = confirmedAtMS
		}
	}

	replyTo, err := messaging.ResolveReplyRef(ctx, deps.V2, target)
	if err != nil {
		return EditResult{}, fmt.Errorf("resolve reply context for edit target %q: %w", messageID, err)
	}

	lease, err := deps.Registry.Acquire(ctx, target.AccountID, bridge.CapabilityEditMessage)
	if err != nil {
		return EditResult{}, fmt.Errorf("acquire edit lease for %q: %w", target.AccountID, err)
	}
	defer lease.Close()

	reqID, err := newEditRequestID()
	if err != nil {
		return EditResult{}, err
	}
	if _, err := lease.Edit.EditMessage(ctx, bridge.EditRequest{
		AccountID: target.AccountID,
		Conversation: bridge.ConversationRef{
			RemoteID: conversation.RemoteConversationID,
			Kind:     string(conversation.Kind),
		},
		Target: bridge.MessageRef{
			RemoteID: target.RemoteMessageID,
			Outgoing: true,
			SentAt:   time.UnixMilli(sentAtMS),
		},
		ReplyTo:   replyTo,
		Body:      body,
		RequestID: reqID,
	}); err != nil {
		return EditResult{}, err
	}

	if err := repository.ApplyOutboundEdit(ctx, target.AccountID, target.ConversationID, target.MessageID, body); err != nil {
		return EditResult{}, err
	}
	return EditResult{
		ConversationID: target.ConversationID,
		MessageID:      target.MessageID,
		Body:           body,
	}, nil
}

func newEditRequestID() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("generate edit request ID: %w", err)
	}
	return "edit-" + hex.EncodeToString(raw[:]), nil
}
