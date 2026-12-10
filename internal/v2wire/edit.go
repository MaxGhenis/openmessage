package v2wire

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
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

	// ErrEditConflict reports that the message body changed concurrently before
	// the outbound edit could be committed locally.
	ErrEditConflict = sqlite.ErrEditConflict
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

type editLockEntry struct {
	sem  chan struct{}
	refs int
}

type editLockManager struct {
	mu    sync.Mutex
	locks map[string]*editLockEntry
}

var outboundEditLocks = &editLockManager{
	locks: make(map[string]*editLockEntry),
}

func (m *editLockManager) acquire(ctx context.Context, key string) (func(), error) {
	m.mu.Lock()
	entry := m.locks[key]
	if entry == nil {
		entry = &editLockEntry{sem: make(chan struct{}, 1)}
		m.locks[key] = entry
	}
	entry.refs++
	m.mu.Unlock()

	releaseRef := func() {
		m.mu.Lock()
		entry.refs--
		if entry.refs == 0 {
			delete(m.locks, key)
		}
		m.mu.Unlock()
	}

	select {
	case entry.sem <- struct{}{}:
		return func() {
			<-entry.sem
			releaseRef()
		}, nil
	case <-ctx.Done():
		releaseRef()
		return nil, ctx.Err()
	}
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

	unlock, err := outboundEditLocks.acquire(ctx, messageID)
	if err != nil {
		return EditResult{}, fmt.Errorf("edit v2 message: %w", err)
	}
	defer unlock()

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
	account, err := deps.V2.GetAccount(target.AccountID)
	if err != nil {
		return EditResult{}, fmt.Errorf("resolve v2 account %q for edit target %q: %w", target.AccountID, messageID, err)
	}
	if !account.Enabled || account.Mode != sqlite.AccountModeLive {
		return EditResult{}, fmt.Errorf("%w: account %q is not active for message edits", ErrPlatformNotSendable, target.AccountID)
	}
	if !deps.Registry.Capabilities(target.AccountID).EditMessage {
		return EditResult{}, fmt.Errorf("%w: account %q does not support message edits", ErrPlatformNotSendable, target.AccountID)
	}
	if target.Direction != sqlite.MessageDirectionOutgoing || target.State == sqlite.MessageStateDeleted {
		return EditResult{}, fmt.Errorf("%w: only active outgoing messages can be edited", ErrEditNotEditable)
	}
	if target.SenderIdentityID != nil && strings.TrimSpace(*target.SenderIdentityID) != "" {
		sender, err := deps.V2.GetIdentity(*target.SenderIdentityID)
		if err != nil {
			return EditResult{}, fmt.Errorf("resolve sender identity for edit target %q: %w", messageID, err)
		}
		if !sender.IsSelf {
			return EditResult{}, fmt.Errorf("%w: message sender is not owned by this account", ErrEditNotEditable)
		}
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
	targetRemoteID := target.RemoteMessageID
	if delivery, ok, err := outbox.LatestDeliveryForLocalMessage(ctx, target.AccountID, target.MessageID); err != nil {
		return EditResult{}, fmt.Errorf("check send state for edit target %q: %w", messageID, err)
	} else if ok {
		if delivery.State != sqlite.OutboxConfirmed && delivery.State != sqlite.OutboxStoreFailed {
			return EditResult{}, fmt.Errorf("%w: message has not finished sending", ErrEditNotEditable)
		}
		if delivery.ConfirmedAtMS > sentAtMS {
			sentAtMS = delivery.ConfirmedAtMS
		}
		if delivery.State == sqlite.OutboxStoreFailed && strings.TrimSpace(delivery.ResultRemoteID) != "" {
			targetRemoteID = strings.TrimSpace(delivery.ResultRemoteID)
		}
	} else if target.LegacySendStatus != nil && bridge.IsNonEditableSendStatus(*target.LegacySendStatus) {
		return EditResult{}, fmt.Errorf("%w: migrated message send status %q cannot be edited", ErrEditNotEditable, strings.TrimSpace(*target.LegacySendStatus))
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
	editReq := bridge.EditRequest{
		AccountID: target.AccountID,
		Conversation: bridge.ConversationRef{
			RemoteID: conversation.RemoteConversationID,
			Kind:     string(conversation.Kind),
		},
		Target: bridge.MessageRef{
			RemoteID: targetRemoteID,
			Outgoing: true,
			SentAt:   time.UnixMilli(sentAtMS),
		},
		ReplyTo:   replyTo,
		Body:      body,
		RequestID: reqID,
	}
	if _, err := lease.Edit.EditMessage(ctx, editReq); err != nil {
		var opErr bridge.OpError
		if editReq.ReplyTo != nil &&
			errors.As(err, &opErr) &&
			opErr.Fingerprint == "signal_edit_reply_target_missing" &&
			opErr.Dispatch == bridge.DispatchNotCalled {
			editReq.ReplyTo = nil
			_, err = lease.Edit.EditMessage(ctx, editReq)
		}
		if err != nil {
			return EditResult{}, err
		}
	}

	// Transport already accepted the edit; persist locally even if caller ctx
	// cancels right after dispatch (mirrors dispatch.go storageMutationContext).
	mutCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	if err := repository.ApplyOutboundEdit(mutCtx, target.AccountID, target.ConversationID, target.MessageID, target.Body, body); err != nil {
		if errors.Is(err, sqlite.ErrMessageDeleted) {
			return EditResult{}, fmt.Errorf("%w: message was deleted while editing", ErrEditNotEditable)
		}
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
