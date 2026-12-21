package messaging

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
)

// ResolveReplyRef resolves full quote metadata for a stored message's reply
// target so non-outbox callers (such as v2 message edits) can preserve reply
// context through transports that quote by author and sent time (Signal).
func ResolveReplyRef(
	ctx context.Context,
	store *sqlite.Store,
	message sqlite.Message,
) (*bridge.MessageRef, error) {
	if store == nil {
		return nil, errors.New("resolve reply ref: store is nil")
	}
	if message.ReplyToRemoteID == nil {
		return nil, nil
	}
	outbox, err := sqlite.NewOutboxRepository(store, time.Now)
	if err != nil {
		return nil, err
	}
	messages, err := sqlite.NewMessageRepository(store, time.Now)
	if err != nil {
		return nil, err
	}
	svc := &MessageService{store: store, outbox: outbox, messages: messages}
	ref, _, err := svc.replyRefForLease(ctx, sqlite.OutboxItem{
		AccountID:      message.AccountID,
		ConversationID: message.ConversationID,
	}, message)
	return ref, err
}

// replyRefForLease describes the message a text or media send replies to.
//
// The outbox message stores only the quoted message's remote ID, as it stood
// when the reply was submitted. A transport that quotes by author and sent
// time rather than by remote ID (Signal) needs the stored message itself, so
// the ref carries its author, occurred time, body and first attachment.
//
// The quoted message is the one the conversation holds under that remote ID.
// When the reply was submitted while the quoted message was an outgoing one
// still waiting for its transport ID, the stored ID is that message's
// transport request ID. Confirming the send has since moved the message to
// the transport's ID, so the outbox row carrying the request ID leads back to
// it, and the ref names its current remote ID.
//
// A quoted message the store does not hold, or an outgoing one the transport
// has not accepted yet, yields a bare ref (RemoteID only), which is what every
// reply carried before. Store errors fail the attempt before the transport is
// called, like the other pre-call loads.
// SetReplyAliasResolver registers an optional resolver consulted during
// dispatch when a reply target still carries its provisional transport request
// ID, allowing exact external alias mappings (such as legacy Google echo
// reconciliation) to supply the permanent remote ID before transport call.
func (s *MessageService) SetReplyAliasResolver(resolver ReplyAliasResolver) {
	if s == nil {
		return
	}
	s.replyAliasMu.Lock()
	s.replyAliasResolver = resolver
	s.replyAliasMu.Unlock()
}

func (s *MessageService) resolveProvisionalReplyAlias(
	ctx context.Context,
	accountID, conversationID, provisionalRemoteID string,
) (string, error) {
	if s == nil {
		return "", nil
	}
	s.replyAliasMu.RLock()
	resolver := s.replyAliasResolver
	s.replyAliasMu.RUnlock()
	if resolver == nil {
		return "", nil
	}
	return resolver(ctx, accountID, conversationID, provisionalRemoteID)
}

var errReplyTargetUnreconciled = errors.New("reply target never received a permanent message id")

func (s *MessageService) replyRefForLease(
	ctx context.Context,
	item sqlite.OutboxItem,
	message sqlite.Message,
) (*bridge.MessageRef, string, error) {
	if message.ReplyToRemoteID == nil {
		return nil, "", nil
	}
	remoteID := *message.ReplyToRemoteID
	target, found, err := s.replyTarget(ctx, item, remoteID, message.RemoteMessageID)
	if err != nil {
		return nil, "load_reply_target", err
	}
	if found && (target.MessageID == message.MessageID ||
		(strings.TrimSpace(message.RemoteMessageID) != "" && target.RemoteMessageID == message.RemoteMessageID)) {
		found = false
	}
	if !found {
		return &bridge.MessageRef{RemoteID: remoteID}, "", nil
	}
	parentRow, awaiting, err := s.ownSendRow(ctx, item.AccountID, target)
	if err != nil {
		return nil, "load_reply_target", err
	}
	resolvedRemoteID := target.RemoteMessageID
	if awaiting {
		aliasID, rerr := s.resolveProvisionalReplyAlias(ctx, item.AccountID, item.ConversationID, target.RemoteMessageID)
		if rerr != nil {
			return nil, "load_reply_target", rerr
		}
		if aliasID == "" || aliasID == target.RemoteMessageID {
			// Bound deferral for adopted Google replies while the parent still
			// carries only its provisional transport request ID: defer while
			// the parent is unsent or within provisionalTargetWindow after it
			// went out, and reject with a clear diagnostic once that window
			// expires without reconciliation.
			if item.AccountID == "google-primary" &&
				parentRow.State != sqlite.OutboxCanceled &&
				parentRow.State != sqlite.OutboxRejected {
				if expected, eerr := item.ExpectedTarget(); eerr == nil && expected != nil {
					if parentRow.State == sqlite.OutboxQueued ||
						parentRow.State == sqlite.OutboxDispatching ||
						parentRow.State == sqlite.OutboxNotDispatched {
						return nil, "reply_target_provisional", fmt.Errorf(
							"reply target %q still awaits permanent Google message id",
							target.RemoteMessageID,
						)
					}
					if s.clock != nil && parentRow.UpdatedAtMS > 0 &&
						s.clock.Now().UnixMilli()-parentRow.UpdatedAtMS >= provisionalTargetWindow.Milliseconds() {
						return nil, "reply_target_unreconciled", fmt.Errorf(
							"%w: Google reply target %q did not reconcile within %s",
							errReplyTargetUnreconciled,
							target.RemoteMessageID,
							provisionalTargetWindow,
						)
					}
					return nil, "reply_target_provisional", fmt.Errorf(
						"reply target %q still awaits permanent Google message id",
						target.RemoteMessageID,
					)
				}
			}
			return &bridge.MessageRef{RemoteID: target.RemoteMessageID}, "", nil
		}
		resolvedRemoteID = aliasID
	}
	authorID, authorACI, isSelf, err := s.messageAuthor(item, target)
	if err != nil {
		return nil, "load_reply_target_author", err
	}
	mime, hasAttachment, err := s.messages.FirstAttachmentMIME(ctx, target.MessageID)
	if err != nil {
		return nil, "load_reply_target_attachment", err
	}
	return &bridge.MessageRef{
		RemoteID:          resolvedRemoteID,
		AuthorID:          authorID,
		AuthorACI:         authorACI,
		Outgoing:          target.Direction == sqlite.MessageDirectionOutgoing && isSelf,
		DisplacedOutgoing: target.Direction == sqlite.MessageDirectionOutgoing && !isSelf,
		SentAt:            time.UnixMilli(target.OccurredAtMS),
		Text:              target.Body,
		HasAttachment:     hasAttachment,
		AttachmentMIME:    mime,
	}, "", nil
}

// replyTarget finds the message a reply's stored remote ID names in the
// outbox item's conversation: the message held under that remote ID, else the
// local message of the outbox row whose transport request ID it is.
func (s *MessageService) isSignalAccount(accountID string) (bool, error) {
	if s == nil || s.store == nil || strings.TrimSpace(accountID) == "" {
		return false, nil
	}
	account, err := s.store.GetAccount(accountID)
	if errors.Is(err, sqlite.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	k := strings.ToLower(strings.TrimSpace(account.BridgeKey))
	return k == "signal_cli" || k == "signal", nil
}

func (s *MessageService) replyTarget(
	ctx context.Context,
	item sqlite.OutboxItem,
	remoteID string,
	excludeRemoteID string,
) (sqlite.Message, bool, error) {
	if pendingACI, pendingTS, ok := sqlite.ParseSignalPendingACIReply(remoteID); ok {
		isSignal, sigErr := s.isSignalAccount(item.AccountID)
		if sigErr != nil {
			return sqlite.Message{}, false, sigErr
		}
		if isSignal {
			return s.messages.ResolveSignalPendingACIParent(
				ctx,
				item.AccountID,
				item.ConversationID,
				pendingACI,
				pendingTS,
				excludeRemoteID,
			)
		}
	}
	target, err := s.messages.GetMessageByRemote(ctx, item.AccountID, item.ConversationID, remoteID)
	if err == nil {
		return target, true, nil
	}
	if !errors.Is(err, sqlite.ErrNotFound) {
		return sqlite.Message{}, false, err
	}

	row, err := s.outbox.FindByTransportRequestID(ctx, item.AccountID, remoteID)
	if errors.Is(err, sqlite.ErrNotFound) {
		return sqlite.Message{}, false, nil
	}
	if err != nil {
		return sqlite.Message{}, false, err
	}
	if row.LocalMessageID == nil || row.ConversationID != item.ConversationID {
		return sqlite.Message{}, false, nil
	}
	target, err = s.messages.GetMessage(ctx, *row.LocalMessageID)
	if errors.Is(err, sqlite.ErrNotFound) {
		return sqlite.Message{}, false, nil
	}
	if err != nil {
		return sqlite.Message{}, false, err
	}
	if target.AccountID != item.AccountID || target.ConversationID != item.ConversationID {
		return sqlite.Message{}, false, nil
	}
	return target, true, nil
}

// ownSendRow returns the outbox row whose transport request ID target's
// remote ID still is, when target is the outgoing message that row sent.
// found is false for any other message, including one already renamed to the
// ID its platform gave it.
func (s *MessageService) ownSendRow(
	ctx context.Context,
	accountID string,
	target sqlite.Message,
) (row sqlite.OutboxItem, found bool, err error) {
	if target.Direction != sqlite.MessageDirectionOutgoing {
		return sqlite.OutboxItem{}, false, nil
	}
	row, err = s.outbox.FindByTransportRequestID(ctx, accountID, target.RemoteMessageID)
	if errors.Is(err, sqlite.ErrNotFound) {
		return sqlite.OutboxItem{}, false, nil
	}
	if err != nil {
		return sqlite.OutboxItem{}, false, err
	}
	if row.LocalMessageID == nil || *row.LocalMessageID != target.MessageID {
		return sqlite.OutboxItem{}, false, nil
	}
	return row, true, nil
}

// messageAuthor returns the canonical identity of a stored message's author
// and whether that author belongs to this account. A nil sender marks an
// outgoing message authored by self, so an empty transport-neutral AuthorID
// preserves that distinction for adapter shims. A non-self sender on an
// outgoing row (such as a migrated previous-account Signal message) reports
// isSelf=false so adapters do not attribute it to the active account.
func (s *MessageService) messageAuthor(
	item sqlite.OutboxItem,
	target sqlite.Message,
) (string, string, bool, error) {
	authorACI := ""
	if target.Direction == sqlite.MessageDirectionIncoming && target.SignalAuthorACI != nil {
		if trimmed := strings.ToLower(strings.TrimSpace(*target.SignalAuthorACI)); trimmed != "" && !strings.HasPrefix(trimmed, "+") {
			authorACI = trimmed
		}
	}
	if target.SenderIdentityID == nil {
		if target.Direction == sqlite.MessageDirectionOutgoing {
			return "", "", true, nil
		}
		return authorACI, authorACI, false, nil
	}
	identity, err := s.store.GetIdentity(*target.SenderIdentityID)
	if err != nil {
		return "", "", false, err
	}
	if identity.AccountID != item.AccountID {
		return "", "", false, fmt.Errorf(
			"target author %q belongs to account %q",
			identity.IdentityID,
			identity.AccountID,
		)
	}
	if target.Direction == sqlite.MessageDirectionOutgoing && !identity.IsSelf && authorACI == "" && s.store != nil {
		// Carry a displaced historical outgoing sender's verified 1:1
		// cross-kind alias (e.g., phone -> ACI or ACI -> phone) so downstream
		// quote/reaction targeting can verify composites hashed with either
		// spelling.
		if alias, aErr := s.store.VerifiedSignalCrossKindAlias(item.AccountID, identity.CanonicalValue); aErr == nil && alias != "" {
			authorACI = alias
		}
	}
	return identity.CanonicalValue, authorACI, identity.IsSelf, nil
}
