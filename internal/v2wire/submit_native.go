package v2wire

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/messaging"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
	"github.com/maxghenis/openmessage/internal/v2read"
)

// ErrRecipientsChanged reports that a chat no longer reaches the people the
// caller was shown.
var ErrRecipientsChanged = errors.New("recipients_changed")

// NativeDeps are the v2 store and services needed to submit using v2-native
// conversation and message IDs. Unlike Deps, this path has no legacy store.
type NativeDeps struct {
	V2       *sqlite.Store
	Service  *messaging.MessageService
	Registry bridge.Registry
}

// SubmitTextV2 resolves the account from an existing v2 conversation and
// submits directly to the durable messaging service without mirroring legacy
// state.
func SubmitTextV2(
	ctx context.Context,
	deps NativeDeps,
	input TextInput,
) (messaging.Submission, error) {
	if err := validateNativeSubmitDeps(ctx, deps); err != nil {
		return messaging.Submission{}, err
	}
	conversation, err := deps.V2.GetConversation(input.ConversationID)
	if err != nil {
		return messaging.Submission{}, fmt.Errorf(
			"resolve v2 conversation %q: %w",
			input.ConversationID,
			err,
		)
	}
	if !deps.Registry.Capabilities(conversation.AccountID).TextSend {
		return messaging.Submission{}, fmt.Errorf(
			"%w: account %q does not support text sends",
			ErrPlatformNotSendable,
			conversation.AccountID,
		)
	}

	replyToMessageID, err := validateNativeReplyTarget(
		ctx,
		deps.V2,
		input.ReplyToID,
		conversation.AccountID,
		conversation.ConversationID,
	)
	if err != nil {
		return messaging.Submission{}, err
	}
	expectedTarget, err := expectRecipients(ctx, deps, conversation, input.ExpectedRecipients, input.IdempotencyKey)
	if err != nil {
		return messaging.Submission{}, err
	}
	expectedRemoteID := ""
	if expectedTarget != nil {
		expectedRemoteID = conversation.RemoteConversationID
	}
	submission, err := deps.Service.SendText(ctx, messaging.SendTextCommand{
		CommonCommand: messaging.CommonCommand{
			AccountID:                    conversation.AccountID,
			ConversationID:               conversation.ConversationID,
			ExpectedRemoteConversationID: expectedRemoteID,
			ExpectedTarget:               expectedTarget,
			IdempotencyKey:               input.IdempotencyKey,
			NotBefore:                    input.NotBefore,
		},
		Body:             input.Body,
		ReplyToMessageID: replyToMessageID,
	})
	return submission, recipientsError(err, input.ExpectedRecipients)
}

// SubmitMediaV2 is the streaming media counterpart to SubmitTextV2.
func SubmitMediaV2(
	ctx context.Context,
	deps NativeDeps,
	input MediaInput,
) (messaging.Submission, error) {
	if err := validateNativeSubmitDeps(ctx, deps); err != nil {
		return messaging.Submission{}, err
	}
	conversation, err := deps.V2.GetConversation(input.ConversationID)
	if err != nil {
		return messaging.Submission{}, fmt.Errorf(
			"resolve v2 conversation %q: %w",
			input.ConversationID,
			err,
		)
	}
	if !deps.Registry.Capabilities(conversation.AccountID).MediaSend {
		return messaging.Submission{}, fmt.Errorf(
			"%w: account %q does not support media sends",
			ErrPlatformNotSendable,
			conversation.AccountID,
		)
	}

	replyToMessageID, err := validateNativeReplyTarget(
		ctx,
		deps.V2,
		input.ReplyToID,
		conversation.AccountID,
		conversation.ConversationID,
	)
	if err != nil {
		return messaging.Submission{}, err
	}
	expectedTarget, err := expectRecipients(ctx, deps, conversation, input.ExpectedRecipients, input.IdempotencyKey)
	if err != nil {
		return messaging.Submission{}, err
	}
	expectedRemoteID := ""
	if expectedTarget != nil {
		expectedRemoteID = conversation.RemoteConversationID
	}
	submission, err := deps.Service.SendMedia(ctx, messaging.SendMediaCommand{
		CommonCommand: messaging.CommonCommand{
			AccountID:                    conversation.AccountID,
			ConversationID:               conversation.ConversationID,
			ExpectedRemoteConversationID: expectedRemoteID,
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
	return submission, recipientsError(err, input.ExpectedRecipients)
}

func validateNativeSubmitDeps(ctx context.Context, deps NativeDeps) error {
	if ctx == nil {
		return errors.New("submit v2 message: context is nil")
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("submit v2 message: %w", err)
	}
	if deps.V2 == nil {
		return errors.New("submit v2 message: v2 store is nil")
	}
	if deps.Service == nil {
		return errors.New("submit v2 message: service is nil")
	}
	if deps.Registry == nil {
		return errors.New("submit v2 message: registry is nil")
	}
	return nil
}

// afterReadingPeers lets a test change the chat right after expectRecipients
// read who is in it.
var afterReadingPeers func()

// expectRecipients captures who a submission to a Google chat is for, and
// refuses it unless they are who the caller's db.Conversation.Recipients value
// names. Both come from one read of the chat's people, so the ones enqueue and
// dispatch check again are the ones the caller was shown. A private chat with
// nobody to name yet can only be held to staying private.
func expectRecipients(
	ctx context.Context,
	deps NativeDeps,
	conversation sqlite.Conversation,
	expected, idempotencyKey string,
) (*sqlite.ExpectedTarget, error) {
	if expected == "" {
		target, err := nativeGoogleExpectedTarget(deps.V2, conversation)
		if err != nil {
			return nil, fmt.Errorf("capture native google expected target %q: %w", conversation.ConversationID, err)
		}
		return target, nil
	}
	current := "" // only Google chats have a value
	var peers []sqlite.Identity
	if conversation.AccountID == googleAccountID {
		var err error
		peers, err = deps.V2.ListConversationPeerIdentities(conversation.AccountID, conversation.ConversationID)
		if err != nil {
			return nil, fmt.Errorf("read recipients of v2 conversation %q: %w", conversation.ConversationID, err)
		}
		current = v2read.GoogleRecipients(conversation.Kind, peers)
	}
	if afterReadingPeers != nil {
		afterReadingPeers()
	}
	if err := checkExpectedRecipients(ctx, deps, conversation.AccountID, current, expected, idempotencyKey); err != nil {
		return nil, err
	}
	if conversation.AccountID != googleAccountID || conversation.ConversationID == conversation.RemoteConversationID {
		return nil, nil
	}
	target, _, err := googleExpectedTargetForPeers(deps.V2, conversation, peers, nil)
	if err != nil {
		return nil, fmt.Errorf("capture native google expected target %q: %w", conversation.ConversationID, err)
	}
	if target == nil {
		// Nobody is known yet, or only an own number that isn't marked as one.
		target = &sqlite.ExpectedTarget{Kind: conversation.Kind, RemoteConversationID: conversation.RemoteConversationID}
		for _, peer := range peers {
			target.PeerIdentityIDs = append(target.PeerIdentityIDs, peer.IdentityID)
		}
	}
	return target, nil
}

// recipientsError tells a caller that gave a recipients value that the chat
// changed between expectRecipients and enqueue, so it can show who is there now.
func recipientsError(err error, expected string) error {
	if expected != "" && errors.Is(err, sqlite.ErrConversationIdentityConflict) {
		return fmt.Errorf("%w: %w", ErrRecipientsChanged, err)
	}
	return err
}

// checkExpectedRecipients compares the chat's current value with the one the
// caller read. "direct" means a private chat whose person wasn't known yet, so
// it still matches once they are. A key that is already stored passes, because
// enqueue then returns the stored row and creates nothing.
func checkExpectedRecipients(
	ctx context.Context,
	deps NativeDeps,
	accountID, current, expected, idempotencyKey string,
) error {
	if current == expected || expected == "direct" && strings.HasPrefix(current, "direct:") {
		return nil
	}
	outbox, err := sqlite.NewOutboxRepository(deps.V2, time.Now)
	if err != nil {
		return err
	}
	_, err = outbox.FindByIdempotencyKey(ctx, accountID, idempotencyKey)
	if errors.Is(err, sqlite.ErrNotFound) {
		return ErrRecipientsChanged
	}
	return err
}

func validateNativeReplyTarget(
	ctx context.Context,
	store *sqlite.Store,
	messageID string,
	accountID string,
	conversationID string,
) (string, error) {
	if messageID == "" {
		return "", nil
	}
	repository, err := sqlite.NewMessageRepository(store, time.Now)
	if err != nil {
		return "", fmt.Errorf("validate v2 reply target %q: %w", messageID, err)
	}
	target, err := repository.GetMessage(ctx, messageID)
	if err != nil {
		return "", fmt.Errorf(
			"%w: load v2 message %q: %v",
			ErrReplyTargetUnavailable,
			messageID,
			err,
		)
	}
	if target.AccountID != accountID || target.ConversationID != conversationID {
		return "", fmt.Errorf(
			"%w: v2 message %q belongs to conversation %q",
			ErrReplyTargetUnavailable,
			messageID,
			target.ConversationID,
		)
	}
	return target.MessageID, nil
}
