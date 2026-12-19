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
	"github.com/maxghenis/openmessage/internal/v2keys"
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
	mirrored, err := mirrorConversation(deps.Legacy, deps.V2, input.ConversationID)
	if err != nil {
		if sub, handled, replayErr := replayCommittedLegacyText(ctx, deps, input); handled {
			return sub, replayErr
		}
		return messaging.Submission{}, err
	}
	expectedTarget, err := verifyAdoptedSendTarget(deps.Legacy, deps.V2, mirrored, input.ConversationID)
	if err != nil {
		if sub, handled, replayErr := replayCommittedLegacyText(ctx, deps, input); handled {
			return sub, replayErr
		}
		return messaging.Submission{}, err
	}
	accountID, conversationID := mirrored.accountID, mirrored.conversationID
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
			return messaging.Submission{}, err
		}
	}
	return deps.Service.SendText(ctx, messaging.SendTextCommand{
		CommonCommand: messaging.CommonCommand{
			AccountID:                    accountID,
			ConversationID:               conversationID,
			ExpectedRemoteConversationID: mirrored.remoteID,
			ExpectedTarget:               expectedTarget,
			IdempotencyKey:               input.IdempotencyKey,
			NotBefore:                    input.NotBefore,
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
	mirrored, err := mirrorConversation(deps.Legacy, deps.V2, input.ConversationID)
	if err != nil {
		if sub, handled, replayErr := replayCommittedLegacyMedia(ctx, deps, input); handled {
			return sub, replayErr
		}
		return messaging.Submission{}, err
	}
	expectedTarget, err := verifyAdoptedSendTarget(deps.Legacy, deps.V2, mirrored, input.ConversationID)
	if err != nil {
		if sub, handled, replayErr := replayCommittedLegacyMedia(ctx, deps, input); handled {
			return sub, replayErr
		}
		return messaging.Submission{}, err
	}
	accountID, conversationID := mirrored.accountID, mirrored.conversationID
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
			return messaging.Submission{}, err
		}
	}
	return deps.Service.SendMedia(ctx, messaging.SendMediaCommand{
		CommonCommand: messaging.CommonCommand{
			AccountID:                    accountID,
			ConversationID:               conversationID,
			ExpectedRemoteConversationID: mirrored.remoteID,
			ExpectedTarget:               expectedTarget,
			IdempotencyKey:               input.IdempotencyKey,
			NotBefore:                    input.NotBefore,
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

func mirrorSubmitReplyTarget(
	ctx context.Context,
	deps Deps,
	legacyMessageID string,
	accountID string,
	conversationID string,
) (string, error) {
	messageID, err := MirrorReplyTarget(deps.Legacy, deps.V2, legacyMessageID)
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

// verifyAdoptedSendTarget refuses sending into an adopted Google conversation
// that lacks a consistent peer roster between v2 and legacy, and returns the
// exact ExpectedTarget snapshot captured by that single peer read.
func verifyAdoptedSendTarget(legacy *db.Store, v2 *sqlite.Store, mirrored mirroredConversation, legacyConversationID string) (*sqlite.ExpectedTarget, error) {
	if !mirrored.adopted || mirrored.accountID != googleAccountID {
		return nil, nil
	}
	conv, err := v2.GetConversation(mirrored.conversationID)
	if errors.Is(err, sqlite.ErrNotFound) {
		return nil, fmt.Errorf(
			"mirror conversation %q: adopted google v2 conversation %q disappeared: %w",
			legacyConversationID,
			mirrored.conversationID,
			sqlite.ErrConversationIdentityConflict,
		)
	}
	if err != nil {
		return nil, fmt.Errorf("verify adopted google send target %q: %w", legacyConversationID, err)
	}
	status, expected, err := checkGoogleLegacyRoster(legacy, v2, conv, legacyConversationID)
	if err != nil {
		return nil, fmt.Errorf("verify adopted google send target %q: %w", legacyConversationID, err)
	}
	if afterGoogleRosterVerified != nil {
		afterGoogleRosterVerified(legacyConversationID, mirrored.conversationID)
	}
	if status != googleRosterMatch || expected == nil || len(expected.PeerIdentityIDs) == 0 {
		return nil, fmt.Errorf(
			"mirror conversation %q: adopted google v2 conversation %q lacks matching peer roster to verify recipient: %w",
			legacyConversationID,
			mirrored.conversationID,
			sqlite.ErrConversationIdentityConflict,
		)
	}
	return expected, nil
}

// resolveCommittedLegacyReplayTarget checks read-only whether (accountID, idempotencyKey)
// already has a committed outbox intent for legacyConversationID, enabling idempotent
// HTTP replays after displacement or roster replacement without ever creating new rows.
func resolveCommittedLegacyReplayTarget(
	ctx context.Context,
	deps Deps,
	legacyConversationID string,
	idempotencyKey string,
) (accountID string, conversationID string, found bool, err error) {
	if strings.TrimSpace(idempotencyKey) == "" {
		return "", "", false, nil
	}
	accountID, err = AccountForConversation(deps.Legacy, legacyConversationID)
	if err != nil {
		return "", "", false, nil
	}
	outboxRepo, err := sqlite.NewOutboxRepository(deps.V2, time.Now)
	if err != nil {
		return "", "", false, err
	}
	existing, err := outboxRepo.FindByIdempotencyKey(ctx, accountID, idempotencyKey)
	if errors.Is(err, sqlite.ErrNotFound) {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, err
	}
	legacyID := strings.TrimSpace(legacyConversationID)
	normalizedRemote := v2keys.NormalizeRemoteConversationID(accountPlatform(accountID), legacyID)
	matchesConversation := false
	if expected, perr := existing.ExpectedTarget(); perr == nil && expected != nil && expected.RemoteConversationID != "" {
		matchesConversation = expected.RemoteConversationID == normalizedRemote || expected.RemoteConversationID == legacyID
	} else {
		if conv, cerr := deps.V2.GetConversation(existing.ConversationID); cerr == nil && conv.AccountID == accountID {
			matchesConversation = conv.ConversationID == legacyID ||
				conv.RemoteConversationID == normalizedRemote ||
				conv.RemoteConversationID == legacyID ||
				conv.ConversationID == v2keys.DeriveID("conversation", accountID, legacyID) ||
				conv.ConversationID == v2keys.DeriveID("conversation", accountID, normalizedRemote)
		}
	}
	if !matchesConversation {
		return "", "", true, fmt.Errorf(
			"replay legacy submission %q for conversation %q: %w",
			idempotencyKey,
			legacyID,
			sqlite.ErrIdempotencyConflict,
		)
	}
	return accountID, existing.ConversationID, true, nil
}

func resolveMirroredReplyTargetReadOnly(
	ctx context.Context,
	legacy *db.Store,
	v2 *sqlite.Store,
	legacyMessageID string,
	legacyConversationID string,
	accountID string,
	conversationID string,
) (string, error) {
	legacyMessageID = strings.TrimSpace(legacyMessageID)
	if legacyMessageID == "" {
		return "", nil
	}
	target, err := legacy.GetMessageByID(legacyMessageID)
	if err != nil {
		return "", fmt.Errorf("load replay reply target %q: %w", legacyMessageID, err)
	}
	if target == nil || target.ConversationID != strings.TrimSpace(legacyConversationID) {
		return "", fmt.Errorf("%w: legacy message %q does not belong to conversation %q", ErrReplyTargetUnavailable, legacyMessageID, legacyConversationID)
	}
	repository, err := sqlite.NewMessageRepository(v2, time.Now)
	if err != nil {
		return "", fmt.Errorf("open replay reply target repo: %w", err)
	}
	var remoteMessageID string
	if accountID == googleAccountID && db.IsGoogleV2PlaceholderID(target.MessageID) {
		requestID := db.GoogleV2PlaceholderRequestID(target.MessageID)
		outboxRepo, oerr := sqlite.NewOutboxRepository(v2, time.Now)
		if oerr != nil {
			return "", fmt.Errorf("open replay reply outbox repo: %w", oerr)
		}
		if row, ferr := outboxRepo.FindPendingRowByTransportRequestID(ctx, googleAccountID, requestID); ferr == nil {
			if row.ResultRemoteID != nil && strings.TrimSpace(*row.ResultRemoteID) != "" {
				remoteMessageID = strings.TrimSpace(*row.ResultRemoteID)
			} else {
				remoteMessageID = requestID
			}
		} else {
			return "", fmt.Errorf("%w: legacy message %q has no stable remote id", ErrReplyTargetUnavailable, legacyMessageID)
		}
	} else {
		remoteMessageID, err = replyRemoteID(accountID, target)
		if err != nil {
			return "", err
		}
	}
	if existing, err := repository.GetMessageByRemote(ctx, accountID, conversationID, remoteMessageID); err == nil {
		return existing.MessageID, nil
	} else if !errors.Is(err, sqlite.ErrNotFound) {
		return "", fmt.Errorf("load replay reply target %q: %w", legacyMessageID, err)
	}
	if accountID == signalAccountID {
		if bareID, ok := strings.CutPrefix(remoteMessageID, "signal:"); ok && bareID != "" {
			if existing, err := repository.GetMessageByRemote(ctx, accountID, conversationID, bareID); err == nil {
				if existing.Direction == sqlite.MessageDirectionOutgoing ||
					(existing.SenderIdentityID != nil && strings.TrimSpace(*existing.SenderIdentityID) != "") {
					return existing.MessageID, nil
				}
			} else if !errors.Is(err, sqlite.ErrNotFound) {
				return "", fmt.Errorf("load replay reply target %q: %w", legacyMessageID, err)
			}
		}
	}
	return "", fmt.Errorf("%w: reply target %q not mirrored in conversation %q", ErrReplyTargetUnavailable, legacyMessageID, conversationID)
}

func replayCommittedLegacyText(ctx context.Context, deps Deps, input TextInput) (messaging.Submission, bool, error) {
	accountID, conversationID, found, err := resolveCommittedLegacyReplayTarget(ctx, deps, input.ConversationID, input.IdempotencyKey)
	if !found {
		return messaging.Submission{}, false, nil
	}
	if err != nil {
		return messaging.Submission{}, true, err
	}
	if !deps.Registry.Capabilities(accountID).TextSend {
		return messaging.Submission{}, true, fmt.Errorf(
			"%w: account %q does not support text sends",
			ErrPlatformNotSendable,
			accountID,
		)
	}
	replyToMessageID, err := resolveMirroredReplyTargetReadOnly(ctx, deps.Legacy, deps.V2, input.ReplyToID, input.ConversationID, accountID, conversationID)
	if err != nil {
		return messaging.Submission{}, true, err
	}
	sub, err := deps.Service.SendText(ctx, messaging.SendTextCommand{
		CommonCommand: messaging.CommonCommand{
			AccountID:      accountID,
			ConversationID: conversationID,
			IdempotencyKey: input.IdempotencyKey,
			NotBefore:      input.NotBefore,
			ReplayOnly:     true,
		},
		Body:             input.Body,
		ReplyToMessageID: replyToMessageID,
	})
	if errors.Is(err, sqlite.ErrNotFound) {
		return messaging.Submission{}, false, nil
	}
	return sub, true, err
}

func replayCommittedLegacyMedia(ctx context.Context, deps Deps, input MediaInput) (messaging.Submission, bool, error) {
	accountID, conversationID, found, err := resolveCommittedLegacyReplayTarget(ctx, deps, input.ConversationID, input.IdempotencyKey)
	if !found {
		return messaging.Submission{}, false, nil
	}
	if err != nil {
		return messaging.Submission{}, true, err
	}
	if !deps.Registry.Capabilities(accountID).MediaSend {
		return messaging.Submission{}, true, fmt.Errorf(
			"%w: account %q does not support media sends",
			ErrPlatformNotSendable,
			accountID,
		)
	}
	replyToMessageID, err := resolveMirroredReplyTargetReadOnly(ctx, deps.Legacy, deps.V2, input.ReplyToID, input.ConversationID, accountID, conversationID)
	if err != nil {
		return messaging.Submission{}, true, err
	}
	sub, err := deps.Service.SendMedia(ctx, messaging.SendMediaCommand{
		CommonCommand: messaging.CommonCommand{
			AccountID:      accountID,
			ConversationID: conversationID,
			IdempotencyKey: input.IdempotencyKey,
			NotBefore:      input.NotBefore,
			ReplayOnly:     true,
		},
		Content:          input.Content,
		Filename:         input.Filename,
		MIME:             input.MIME,
		Caption:          input.Caption,
		ReplyToMessageID: replyToMessageID,
	})
	if errors.Is(err, sqlite.ErrNotFound) {
		return messaging.Submission{}, false, nil
	}
	return sub, true, err
}
