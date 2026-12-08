package v2wire

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"slices"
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
				candidates := mirrorReplyCandidateIDs(ctx, deps.V2, accountID, conversationID, input.ReplyToID)
				if existing, handled, existingErr := resolveExistingTextOnUnavailableReply(ctx, deps.V2, accountID, conversationID, input.IdempotencyKey, input.Body, candidates); existingErr != nil {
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
				candidates := mirrorReplyCandidateIDs(ctx, deps.V2, accountID, conversationID, input.ReplyToID)
				if existing, handled, existingErr := resolveExistingMediaOnUnavailableReply(ctx, deps.V2, accountID, conversationID, input.IdempotencyKey, input, candidates); existingErr != nil {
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

// mirrorReplyCandidateIDs returns the deterministic v2 message ID(s) that a
// mirror submit for legacyMessageID within (accountID, conversationID) could
// have recorded in its outbox payload hash before the legacy row disappeared.
func mirrorReplyCandidateIDs(
	ctx context.Context,
	store *sqlite.Store,
	accountID, conversationID, legacyMessageID string,
) []string {
	trimmed := strings.TrimSpace(legacyMessageID)
	if trimmed == "" {
		return nil
	}
	candidates := []string{mirrorReplyMessageID(accountID, conversationID, trimmed)}
	remoteCandidates := []string{trimmed}
	switch accountID {
	case whatsappAccountID:
		if !strings.HasPrefix(trimmed, "whatsapp:") {
			return candidates
		}
		remoteCandidates = []string{strings.TrimPrefix(trimmed, "whatsapp:")}
	case signalAccountID:
		if strings.HasPrefix(trimmed, "signal:") {
			if bare := strings.TrimPrefix(trimmed, "signal:"); bare != "" {
				remoteCandidates = append(remoteCandidates, bare)
			}
		}
	}
	if msgRepo, err := sqlite.NewMessageRepository(store, time.Now); err == nil {
		for _, remoteCandidate := range remoteCandidates {
			if remoteCandidate == "" {
				continue
			}
			if existing, err := msgRepo.GetMessageByRemote(ctx, accountID, conversationID, remoteCandidate); err == nil {
				if !slices.Contains(candidates, existing.MessageID) {
					candidates = append(candidates, existing.MessageID)
				}
			}
		}
	}
	return candidates
}

// resolveExistingTextOnUnavailableReply resolves an already-persisted
// idempotent text submission when reply-target lookup fails with
// ErrReplyTargetUnavailable (for example because the quoted message was
// revoked or deleted after the original send succeeded). It validates the
// complete text payload hash (body + exact reply target) against the durable
// outbox intent so a changed request with the same key returns
// ErrIdempotencyConflict rather than deduplicating.
func resolveExistingTextOnUnavailableReply(
	ctx context.Context,
	store *sqlite.Store,
	accountID, conversationID string,
	idempotencyKey, body string,
	candidateReplyIDs []string,
) (messaging.Submission, bool, error) {
	existing, found, err := lookupExistingOutboxForUnavailableReply(
		ctx,
		store,
		accountID,
		conversationID,
		sqlite.OutboxKindText,
		idempotencyKey,
	)
	if err != nil || !found {
		return messaging.Submission{}, found, err
	}
	if strings.TrimSpace(body) != "" {
		for _, candidate := range candidateReplyIDs {
			if candidate == "" {
				continue
			}
			hash, hashErr := messaging.TextPayloadHash(body, candidate)
			if hashErr == nil && hash == existing.PayloadHash {
				return deduplicatedSubmission(existing), true, nil
			}
		}
	}
	return messaging.Submission{}, true, fmt.Errorf(
		"%w: idempotency key %q already used with different payload",
		messaging.ErrIdempotencyConflict,
		strings.TrimSpace(idempotencyKey),
	)
}

// resolveExistingMediaOnUnavailableReply is the media counterpart to
// resolveExistingTextOnUnavailableReply, validating attachment bytes, size,
// MIME type, filename, caption, and exact reply target against the durable
// outbox payload hash.
func resolveExistingMediaOnUnavailableReply(
	ctx context.Context,
	store *sqlite.Store,
	accountID, conversationID string,
	idempotencyKey string,
	input MediaInput,
	candidateReplyIDs []string,
) (messaging.Submission, bool, error) {
	existing, found, err := lookupExistingOutboxForUnavailableReply(
		ctx,
		store,
		accountID,
		conversationID,
		sqlite.OutboxKindMedia,
		idempotencyKey,
	)
	if err != nil || !found {
		return messaging.Submission{}, found, err
	}
	trimmedKey := strings.TrimSpace(idempotencyKey)
	if input.Content == nil {
		return messaging.Submission{}, true, fmt.Errorf(
			"%w: idempotency key %q already used with different payload",
			messaging.ErrIdempotencyConflict,
			trimmedKey,
		)
	}
	outboxRepo, err := sqlite.NewOutboxRepository(store, time.Now)
	if err != nil {
		return messaging.Submission{}, true, fmt.Errorf(
			"%w: idempotency key %q already used with different payload",
			messaging.ErrIdempotencyConflict,
			trimmedKey,
		)
	}
	attachment, err := outboxRepo.GetOutboxAttachment(ctx, existing.OutboxID)
	if err != nil {
		return messaging.Submission{}, true, fmt.Errorf(
			"%w: idempotency key %q already used with different payload",
			messaging.ErrIdempotencyConflict,
			trimmedKey,
		)
	}
	hasher := sha256.New()
	size, err := io.Copy(hasher, io.LimitReader(input.Content, attachment.SizeBytes+1))
	if err != nil {
		return messaging.Submission{}, true, fmt.Errorf("hash media retry payload: %w", err)
	}
	if size == attachment.SizeBytes && size > 0 {
		blobHash := hex.EncodeToString(hasher.Sum(nil))
		for _, candidate := range candidateReplyIDs {
			if candidate == "" {
				continue
			}
			hash, hashErr := messaging.MediaPayloadHash(blobHash, size, input.MIME, input.Filename, input.Caption, candidate)
			if hashErr == nil && hash == existing.PayloadHash {
				return deduplicatedSubmission(existing), true, nil
			}
		}
	}
	return messaging.Submission{}, true, fmt.Errorf(
		"%w: idempotency key %q already used with different payload",
		messaging.ErrIdempotencyConflict,
		trimmedKey,
	)
}

func lookupExistingOutboxForUnavailableReply(
	ctx context.Context,
	store *sqlite.Store,
	accountID, conversationID string,
	kind sqlite.OutboxKind,
	idempotencyKey string,
) (sqlite.OutboxItem, bool, error) {
	if strings.TrimSpace(idempotencyKey) == "" {
		return sqlite.OutboxItem{}, false, nil
	}
	outboxRepo, err := sqlite.NewOutboxRepository(store, time.Now)
	if err != nil {
		return sqlite.OutboxItem{}, false, nil
	}
	existing, err := outboxRepo.FindByIdempotencyKey(ctx, accountID, idempotencyKey)
	if errors.Is(err, sqlite.ErrNotFound) {
		return sqlite.OutboxItem{}, false, nil
	}
	if err != nil {
		return sqlite.OutboxItem{}, false, fmt.Errorf("check idempotency key %q: %w", idempotencyKey, err)
	}
	if existing.ConversationID != conversationID || existing.Kind != kind {
		return sqlite.OutboxItem{}, true, fmt.Errorf(
			"%w: idempotency key %q already used for another request",
			messaging.ErrIdempotencyConflict,
			idempotencyKey,
		)
	}
	return existing, true, nil
}

func deduplicatedSubmission(existing sqlite.OutboxItem) messaging.Submission {
	localMessageID := ""
	if existing.LocalMessageID != nil {
		localMessageID = *existing.LocalMessageID
	}
	return messaging.Submission{
		OutboxID:       existing.OutboxID,
		LocalMessageID: localMessageID,
		State:          messaging.OutboxState(existing.State),
		ScheduledFor:   time.UnixMilli(existing.ScheduledForMS).UTC(),
		Deduplicated:   true,
	}
}
