package v2wire

import (
	"bytes"
	"context"
	"database/sql"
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
	ConversationID            string
	InitialLegacyConversation *db.Conversation
	Body                      string
	ReplyToID                 string
	IdempotencyKey            string
	NotBefore                 time.Time
	ExpectedIsGroup           *bool
	ExpectedPeers             []string
	ExpectedRecipients        string // v2-primary only; see checkExpectedRecipients
}

type MediaInput struct {
	ConversationID            string
	InitialLegacyConversation *db.Conversation
	Content                   io.Reader
	Filename                  string
	MIME                      string
	Caption                   string
	ReplyToID                 string
	IdempotencyKey            string
	NotBefore                 time.Time
	ExpectedRecipients        string // v2-primary only; see checkExpectedRecipients
}

// SubmitText mirrors only the graph needed by the durable service, rejects
// non-live/unwired accounts before enqueue, and forwards caller-controlled
// idempotency and scheduling unchanged.
func SubmitText(ctx context.Context, deps Deps, input TextInput) (messaging.Submission, error) {
	if err := validateSubmitDeps(ctx, deps); err != nil {
		return messaging.Submission{}, err
	}
	initialAccountID, initialConv, initialErr := resolveInitialLegacyConversation(deps.Legacy, input.ConversationID, input.InitialLegacyConversation)
	if sub, handled, replayErr := replayCommittedLegacyTextWithAccount(ctx, deps, input, initialAccountID); handled {
		return sub, replayErr
	}
	if initialErr != nil {
		return messaging.Submission{}, initialErr
	}
	if initialAccountID == googleAccountID {
		if err := verifyCallerExpectedGoogleTarget(deps.V2, input.ConversationID, initialConv, nil, input.ExpectedIsGroup, input.ExpectedPeers); err != nil {
			return messaging.Submission{}, err
		}
	}
	if afterSubmitReplayCheck != nil {
		afterSubmitReplayCheck(initialAccountID, strings.TrimSpace(input.ConversationID))
	}
	mirrored, err := mirrorConversationWithSnapshot(deps.Legacy, deps.V2, input.ConversationID, initialAccountID, initialConv)
	if err != nil {
		if sub, handled, replayErr := replayCommittedLegacyTextWithAccount(ctx, deps, input, initialAccountID); handled {
			return sub, replayErr
		}
		return messaging.Submission{}, err
	}
	expectedTarget, err := verifyAdoptedSendTarget(deps.Legacy, deps.V2, mirrored, input.ConversationID)
	if err != nil {
		if sub, handled, replayErr := replayCommittedLegacyTextWithAccount(ctx, deps, input, initialAccountID); handled {
			return sub, replayErr
		}
		return messaging.Submission{}, err
	}
	if mirrored.accountID == googleAccountID {
		if err := verifyCallerExpectedGoogleTarget(deps.V2, input.ConversationID, initialConv, expectedTarget, input.ExpectedIsGroup, input.ExpectedPeers); err != nil {
			if sub, handled, replayErr := replayCommittedLegacyTextWithAccount(ctx, deps, input, initialAccountID); handled {
				return sub, replayErr
			}
			return messaging.Submission{}, err
		}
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
			if sub, handled, replayErr := replayCommittedLegacyTextWithAccount(ctx, deps, input, initialAccountID); handled {
				return sub, replayErr
			}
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
	initialAccountID, initialConv, initialErr := resolveInitialLegacyConversation(deps.Legacy, input.ConversationID, input.InitialLegacyConversation)
	if sub, handled, replayErr := replayCommittedLegacyMediaWithAccount(ctx, deps, &input, initialAccountID); handled {
		return sub, replayErr
	}
	if initialErr != nil {
		return messaging.Submission{}, initialErr
	}
	if afterSubmitReplayCheck != nil {
		afterSubmitReplayCheck(initialAccountID, strings.TrimSpace(input.ConversationID))
	}
	mirrored, err := mirrorConversationWithSnapshot(deps.Legacy, deps.V2, input.ConversationID, initialAccountID, initialConv)
	if err != nil {
		if sub, handled, replayErr := replayCommittedLegacyMediaWithAccount(ctx, deps, &input, initialAccountID); handled {
			return sub, replayErr
		}
		return messaging.Submission{}, err
	}
	expectedTarget, err := verifyAdoptedSendTarget(deps.Legacy, deps.V2, mirrored, input.ConversationID)
	if err != nil {
		if sub, handled, replayErr := replayCommittedLegacyMediaWithAccount(ctx, deps, &input, initialAccountID); handled {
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
			if sub, handled, replayErr := replayCommittedLegacyMediaWithAccount(ctx, deps, &input, initialAccountID); handled {
				return sub, replayErr
			}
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
	if mirrored.expectedTarget != nil && !expectedTargetsMatch(mirrored.expectedTarget, expected) {
		return nil, fmt.Errorf(
			"mirror conversation %q: adopted google v2 conversation %q peer roster changed during submission: %w",
			legacyConversationID,
			mirrored.conversationID,
			sqlite.ErrConversationIdentityConflict,
		)
	}
	return mergeVerifiedSelfTarget(mirrored.expectedTarget, expected), nil
}

// resolveCommittedLegacyReplayTarget checks read-only whether (accountID, idempotencyKey)
// already has a committed outbox intent for legacyConversationID, enabling idempotent
// HTTP replays after displacement or roster replacement without ever creating new rows.
func resolveCommittedLegacyReplayTarget(
	ctx context.Context,
	deps Deps,
	legacyConversationID string,
	idempotencyKey string,
	knownAccountID string,
) (accountID string, conversationID string, found bool, err error) {
	if strings.TrimSpace(idempotencyKey) == "" {
		return "", "", false, nil
	}
	accountID = knownAccountID
	if accountID == "" {
		accountID, err = AccountForConversation(deps.Legacy, legacyConversationID)
		if err != nil {
			return "", "", false, nil
		}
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
	// Require unambiguous immutable evidence of the original legacy conversation
	// identity: either ExpectedTarget.RemoteConversationID (captured at submit
	// time) or the v2 primary key with ownership consistency checks so neither
	// spaced Signal IDs, rebound snapshot-free Google rows, nor a shadowing
	// legacy conversation literally keyed by another thread's v2 hash can
	// falsely deduplicate.
	matchesConversation := false
	if expected, perr := existing.ExpectedTarget(); perr == nil && expected != nil && expected.RemoteConversationID != "" {
		matchesConversation = expected.RemoteConversationID == legacyID
	} else {
		conv, cerr := deps.V2.GetConversation(existing.ConversationID)
		if cerr != nil && !errors.Is(cerr, sqlite.ErrNotFound) {
			return "", "", true, fmt.Errorf("load conversation for replay %q: %w", existing.ConversationID, cerr)
		}
		if cerr == nil {
			normalized := v2keys.NormalizeRemoteConversationID(accountPlatform(accountID), legacyID)
			remoteMatchesLegacy := conv.RemoteConversationID == legacyID ||
				conv.RemoteConversationID == normalized ||
				conv.RemoteConversationID == sqlite.DisplacedRemoteIDPrefix+legacyID+":"+existing.ConversationID ||
				conv.RemoteConversationID == sqlite.DisplacedRemoteIDPrefix+normalized+":"+existing.ConversationID
			if existing.ConversationID == legacyID {
				matchesConversation = remoteMatchesLegacy
			} else if accountID != googleAccountID && existing.ConversationID == v2keys.DeriveID("conversation", accountID, legacyID) && remoteMatchesLegacy {
				if _, serr := deps.Legacy.GetConversation(existing.ConversationID); errors.Is(serr, sql.ErrNoRows) {
					matchesConversation = true
				} else if serr != nil {
					return "", "", true, fmt.Errorf("check shadowing legacy conversation %q: %w", existing.ConversationID, serr)
				}
			}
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

func resolveMirroredReplyTargetCandidatesReadOnly(
	ctx context.Context,
	legacy *db.Store,
	v2 *sqlite.Store,
	legacyMessageID string,
	legacyConversationID string,
	accountID string,
	conversationID string,
) ([]string, error) {
	legacyMessageID = strings.TrimSpace(legacyMessageID)
	if legacyMessageID == "" {
		return []string{""}, nil
	}
	target, err := loadLegacyReplyTargetMessage(legacy, legacyMessageID)
	if err != nil {
		return nil, err
	}
	if target.ConversationID != strings.TrimSpace(legacyConversationID) {
		return nil, fmt.Errorf("%w: legacy message %q belongs to conversation %q", ErrReplyTargetUnavailable, legacyMessageID, target.ConversationID)
	}
	repository, err := sqlite.NewMessageRepository(v2, time.Now)
	if err != nil {
		return nil, fmt.Errorf("open replay reply target repo: %w", err)
	}
	existingID, _, remoteMessageID, err := resolveExistingReplyTargetInV2(
		ctx, legacy, v2, repository, legacyMessageID, target, accountID, conversationID,
	)
	if err != nil {
		return nil, err
	}
	var candidates []string
	appendCandidate := func(id string) {
		if id == "" {
			return
		}
		for _, existing := range candidates {
			if existing == id {
				return
			}
		}
		candidates = append(candidates, id)
	}
	appendCandidate(existingID)
	// When a Google tmp_v2_<requestID> placeholder already reconciled in legacy
	// before v2 ingest caught up (or while a canonical legacy-reply copy coexists
	// with the original parent local message), preserve read-only replay identity
	// for intents committed under the parent's local message ID without affecting
	// canonical quote selection on fresh sends.
	if accountID == googleAccountID && strings.HasPrefix(legacyMessageID, db.GoogleV2PlaceholderPrefix) {
		requestID := strings.TrimPrefix(legacyMessageID, db.GoogleV2PlaceholderPrefix)
		placeholderID, _, _, perr := resolveGoogleV2PlaceholderTarget(
			ctx, v2, repository, legacyMessageID, requestID, accountID, conversationID,
		)
		if perr != nil {
			return nil, perr
		}
		appendCandidate(placeholderID)
	}
	// If v2 echo reconciliation later merged and deleted a legacy-reply copy or
	// an ingest-derived echo row into the surviving canonical/parent message
	// (repointLocalMessage), retain those deterministic IDs as read-only replay
	// candidates once v2 target ownership is verified.
	if existingID != "" {
		if remoteMessageID != "" {
			appendCandidate(legacyReplyMirrorMessageID(accountID, conversationID, remoteMessageID))
			appendCandidate(v2keys.DeriveID("message", accountID, strings.TrimSpace(legacyConversationID)+"\x1f"+remoteMessageID))
		}
		if accountID == googleAccountID && strings.HasPrefix(legacyMessageID, "tmp_") {
			appendCandidate(legacyReplyMirrorMessageID(accountID, conversationID, legacyMessageID))
		}
	}
	if len(candidates) == 0 {
		return nil, fmt.Errorf("replay reply target %q does not match committed intent: %w", legacyMessageID, sqlite.ErrIdempotencyConflict)
	}
	return candidates, nil
}

func replayCommittedLegacyTextWithAccount(ctx context.Context, deps Deps, input TextInput, knownAccountID string) (messaging.Submission, bool, error) {
	accountID, conversationID, found, err := resolveCommittedLegacyReplayTarget(ctx, deps, input.ConversationID, input.IdempotencyKey, knownAccountID)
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
	replyCandidates, err := resolveMirroredReplyTargetCandidatesReadOnly(ctx, deps.Legacy, deps.V2, input.ReplyToID, input.ConversationID, accountID, conversationID)
	if err != nil {
		return messaging.Submission{}, true, err
	}
	var lastErr error
	for _, replyToMessageID := range replyCandidates {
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
		if err == nil {
			return sub, true, nil
		}
		lastErr = err
		if !errors.Is(err, sqlite.ErrIdempotencyConflict) {
			return messaging.Submission{}, true, err
		}
	}
	return messaging.Submission{}, true, lastErr
}

func replayCommittedLegacyMediaWithAccount(ctx context.Context, deps Deps, input *MediaInput, knownAccountID string) (messaging.Submission, bool, error) {
	accountID, conversationID, found, err := resolveCommittedLegacyReplayTarget(ctx, deps, input.ConversationID, input.IdempotencyKey, knownAccountID)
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
	replyCandidates, err := resolveMirroredReplyTargetCandidatesReadOnly(ctx, deps.Legacy, deps.V2, input.ReplyToID, input.ConversationID, accountID, conversationID)
	if err != nil {
		return messaging.Submission{}, true, err
	}
	var buffered []byte
	hasBuffered := false
	if input.Content != nil {
		var rerr error
		buffered, rerr = io.ReadAll(io.LimitReader(input.Content, messaging.DefaultMaxMediaBytes+1))
		if rerr != nil {
			return messaging.Submission{}, true, fmt.Errorf("read replay media content: %w", rerr)
		}
		hasBuffered = true
	}
	var lastErr error
	for _, replyToMessageID := range replyCandidates {
		content := input.Content
		if hasBuffered {
			content = bytes.NewReader(buffered)
		}
		sub, err := deps.Service.SendMedia(ctx, messaging.SendMediaCommand{
			CommonCommand: messaging.CommonCommand{
				AccountID:      accountID,
				ConversationID: conversationID,
				IdempotencyKey: input.IdempotencyKey,
				NotBefore:      input.NotBefore,
				ReplayOnly:     true,
			},
			Content:          content,
			Filename:         input.Filename,
			MIME:             input.MIME,
			Caption:          input.Caption,
			ReplyToMessageID: replyToMessageID,
		})
		if errors.Is(err, sqlite.ErrNotFound) {
			if hasBuffered {
				input.Content = bytes.NewReader(buffered)
			}
			return messaging.Submission{}, false, nil
		}
		if err == nil {
			return sub, true, nil
		}
		lastErr = err
		if !errors.Is(err, sqlite.ErrIdempotencyConflict) {
			return messaging.Submission{}, true, err
		}
	}
	return messaging.Submission{}, true, lastErr
}
