package v2wire

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/messaging"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
)

// Deps are the transitional stores and v2 services shared by HTTP and later
// Wave-3 callers.
type Deps struct {
	Legacy   *db.Store
	V2       *sqlite.Store
	Service  *messaging.MessageService
	Registry bridge.Registry
}

type TextInput struct {
	ConversationID string
	Body           string
	ReplyToID      string
	IdempotencyKey string
	NotBefore      time.Time
}

type MediaInput struct {
	ConversationID string
	Content        io.Reader
	Filename       string
	MIME           string
	Caption        string
	ReplyToID      string
	IdempotencyKey string
	NotBefore      time.Time
}

// SubmitText mirrors only the graph needed by the durable service, rejects
// non-live/unwired accounts before enqueue, and forwards caller-controlled
// idempotency and scheduling unchanged.
func SubmitText(ctx context.Context, deps Deps, input TextInput) (messaging.Submission, error) {
	if err := validateSubmitDeps(ctx, deps); err != nil {
		return messaging.Submission{}, err
	}
	accountID, conversationID, err := MirrorConversation(deps.Legacy, deps.V2, input.ConversationID)
	if err != nil {
		return messaging.Submission{}, err
	}
	if !deps.Registry.Capabilities(accountID).TextSend {
		return messaging.Submission{}, fmt.Errorf(
			"%w: account %q does not support text sends",
			ErrPlatformNotSendable,
			accountID,
		)
	}

	replyToMessageID := ""
	if input.ReplyToID != "" {
		replyToMessageID, err = mirrorSubmitReplyTarget(
			ctx,
			deps,
			input.ReplyToID,
			accountID,
			conversationID,
		)
		if err != nil {
			if errors.Is(err, ErrReplyTargetUnavailable) {
				if existing, handled, existingErr := resolveExistingSubmissionOnUnavailableReply(ctx, deps.V2, accountID, conversationID, sqlite.OutboxKindText, input.IdempotencyKey, input.Body); existingErr != nil {
					return messaging.Submission{}, existingErr
				} else if handled {
					return existing, nil
				}
			}
			return messaging.Submission{}, err
		}
	}
	return deps.Service.SendText(ctx, messaging.SendTextCommand{
		CommonCommand: messaging.CommonCommand{
			AccountID:      accountID,
			ConversationID: conversationID,
			IdempotencyKey: input.IdempotencyKey,
			NotBefore:      input.NotBefore,
		},
		Body:             input.Body,
		ReplyToMessageID: replyToMessageID,
	})
}

// SubmitMedia is the streaming media counterpart to SubmitText.
func SubmitMedia(ctx context.Context, deps Deps, input MediaInput) (messaging.Submission, error) {
	if err := validateSubmitDeps(ctx, deps); err != nil {
		return messaging.Submission{}, err
	}
	accountID, conversationID, err := MirrorConversation(deps.Legacy, deps.V2, input.ConversationID)
	if err != nil {
		return messaging.Submission{}, err
	}
	if !deps.Registry.Capabilities(accountID).MediaSend {
		return messaging.Submission{}, fmt.Errorf(
			"%w: account %q does not support media sends",
			ErrPlatformNotSendable,
			accountID,
		)
	}

	replyToMessageID := ""
	if input.ReplyToID != "" {
		replyToMessageID, err = mirrorSubmitReplyTarget(
			ctx,
			deps,
			input.ReplyToID,
			accountID,
			conversationID,
		)
		if err != nil {
			if errors.Is(err, ErrReplyTargetUnavailable) {
				if existing, handled, existingErr := resolveExistingSubmissionOnUnavailableReply(ctx, deps.V2, accountID, conversationID, sqlite.OutboxKindMedia, input.IdempotencyKey, input.Caption); existingErr != nil {
					return messaging.Submission{}, existingErr
				} else if handled {
					return existing, nil
				}
			}
			return messaging.Submission{}, err
		}
	}
	return deps.Service.SendMedia(ctx, messaging.SendMediaCommand{
		CommonCommand: messaging.CommonCommand{
			AccountID:      accountID,
			ConversationID: conversationID,
			IdempotencyKey: input.IdempotencyKey,
			NotBefore:      input.NotBefore,
		},
		Content:          input.Content,
		Filename:         input.Filename,
		MIME:             input.MIME,
		Caption:          input.Caption,
		ReplyToMessageID: replyToMessageID,
	})
}

func validateSubmitDeps(ctx context.Context, deps Deps) error {
	if ctx == nil {
		return errors.New("submit message: context is nil")
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("submit message: %w", err)
	}
	if deps.Legacy == nil {
		return errors.New("submit message: legacy store is nil")
	}
	if deps.V2 == nil {
		return errors.New("submit message: v2 store is nil")
	}
	if deps.Service == nil {
		return errors.New("submit message: service is nil")
	}
	if deps.Registry == nil {
		return errors.New("submit message: registry is nil")
	}
	return nil
}

// mirrorSubmitReplyTarget resolves a legacy reply target for a mirror send to
// conversationID. It refuses a target from another conversation before
// MirrorReplyTarget writes the target's conversation and message into v2, so
// a refused reply leaves nothing behind, then checks the mirrored copy too.
func mirrorSubmitReplyTarget(
	ctx context.Context,
	deps Deps,
	legacyMessageID string,
	accountID string,
	conversationID string,
) (string, error) {
	legacyMessageID = strings.TrimSpace(legacyMessageID)
	if legacyMessageID == "" {
		return "", fmt.Errorf("%w: message id is empty", ErrReplyTargetUnavailable)
	}
	legacyTarget, err := deps.Legacy.GetMessageByID(legacyMessageID)
	if err != nil {
		return "", fmt.Errorf("load legacy reply target %q: %w", legacyMessageID, err)
	}
	if legacyTarget == nil {
		return "", fmt.Errorf("%w: legacy message %q does not exist", ErrReplyTargetUnavailable, legacyMessageID)
	}
	// MirrorConversation keeps a v2 conversation ID equal to its trimmed
	// legacy ID, so this matches the check on the mirrored copy below.
	if targetConversationID := strings.TrimSpace(legacyTarget.ConversationID); targetConversationID != conversationID {
		return "", fmt.Errorf(
			"%w: legacy message %q belongs to conversation %q",
			ErrReplyTargetUnavailable,
			legacyMessageID,
			targetConversationID,
		)
	}
	messageID, err := mirrorReplyTargetRow(deps.V2, legacyTarget, accountID, conversationID)
	if err != nil {
		return "", err
	}
	repository, err := sqlite.NewMessageRepository(deps.V2, time.Now)
	if err != nil {
		return "", fmt.Errorf("validate mirrored reply target %q: %w", legacyMessageID, err)
	}
	target, err := repository.GetMessage(ctx, messageID)
	if err != nil {
		return "", fmt.Errorf("validate mirrored reply target %q: %w", legacyMessageID, err)
	}
	if target.AccountID != accountID || target.ConversationID != conversationID {
		return "", fmt.Errorf(
			"%w: legacy message %q belongs to conversation %q",
			ErrReplyTargetUnavailable,
			legacyMessageID,
			target.ConversationID,
		)
	}
	return messageID, nil
}

// resolveExistingSubmissionOnUnavailableReply resolves an already-persisted
// idempotent submission when reply-target lookup fails with
// ErrReplyTargetUnavailable (for example because the quoted message was
// revoked or deleted after the original send succeeded). Returning the
// original submission (or ErrIdempotencyConflict if the intent differs)
// prevents telling the caller "nothing was queued" for a send that already
// went out.
func resolveExistingSubmissionOnUnavailableReply(
	ctx context.Context,
	store *sqlite.Store,
	accountID, conversationID string,
	kind sqlite.OutboxKind,
	idempotencyKey, body string,
) (messaging.Submission, bool, error) {
	idempotencyKey = strings.TrimSpace(idempotencyKey)
	if idempotencyKey == "" {
		return messaging.Submission{}, false, nil
	}
	outboxRepo, err := sqlite.NewOutboxRepository(store, time.Now)
	if err != nil {
		return messaging.Submission{}, false, nil
	}
	existing, err := outboxRepo.FindByIdempotencyKey(ctx, accountID, idempotencyKey)
	if errors.Is(err, sqlite.ErrNotFound) {
		return messaging.Submission{}, false, nil
	}
	if err != nil {
		return messaging.Submission{}, false, fmt.Errorf("check idempotency key %q: %w", idempotencyKey, err)
	}
	if existing.ConversationID != conversationID || existing.Kind != kind {
		return messaging.Submission{}, true, fmt.Errorf("%w: idempotency key %q already used for another request", messaging.ErrIdempotencyConflict, idempotencyKey)
	}
	localMessageID := ""
	if existing.LocalMessageID != nil {
		localMessageID = *existing.LocalMessageID
		msgRepo, err := sqlite.NewMessageRepository(store, time.Now)
		if err == nil {
			if msg, msgErr := msgRepo.GetMessage(ctx, localMessageID); msgErr == nil {
				if msg.Body != body || msg.ReplyToRemoteID == nil {
					return messaging.Submission{}, true, fmt.Errorf("%w: idempotency key %q already used with different payload", messaging.ErrIdempotencyConflict, idempotencyKey)
				}
			}
		}
	}
	return messaging.Submission{
		OutboxID:       existing.OutboxID,
		LocalMessageID: localMessageID,
		State:          messaging.OutboxState(existing.State),
		ScheduledFor:   time.UnixMilli(existing.ScheduledForMS).UTC(),
		Deduplicated:   true,
	}, true, nil
}
