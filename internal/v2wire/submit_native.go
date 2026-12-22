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
	expectedTarget, err := nativeGoogleExpectedTarget(deps.V2, conversation)
	if err != nil {
		return messaging.Submission{}, fmt.Errorf(
			"capture native google expected target %q: %w",
			conversation.ConversationID,
			err,
		)
	}
	if err := checkExpectedRecipients(ctx, deps, conversation, input.ExpectedRecipients, input.IdempotencyKey); err != nil {
		return messaging.Submission{}, err
	}
	expectedRemoteID := ""
	if expectedTarget != nil {
		expectedRemoteID = conversation.RemoteConversationID
	}
	return deps.Service.SendText(ctx, messaging.SendTextCommand{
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
	expectedTarget, err := nativeGoogleExpectedTarget(deps.V2, conversation)
	if err != nil {
		return messaging.Submission{}, fmt.Errorf(
			"capture native google expected target %q: %w",
			conversation.ConversationID,
			err,
		)
	}
	if err := checkExpectedRecipients(ctx, deps, conversation, input.ExpectedRecipients, input.IdempotencyKey); err != nil {
		return messaging.Submission{}, err
	}
	expectedRemoteID := ""
	if expectedTarget != nil {
		expectedRemoteID = conversation.RemoteConversationID
	}
	return deps.Service.SendMedia(ctx, messaging.SendMediaCommand{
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

// checkExpectedRecipients refuses a submission when the chat's
// db.Conversation.Recipients is no longer the value the caller read. Empty
// means the caller has none. "direct" means a private chat whose person wasn't
// known yet, so it still matches once they are. Text and media call it after
// capturing their ExpectedTarget: a change before this read is refused here,
// and enqueue refuses one after it. A key that is already stored passes,
// because enqueue then returns the stored row and creates nothing.
func checkExpectedRecipients(
	ctx context.Context,
	deps NativeDeps,
	conversation sqlite.Conversation,
	expected, idempotencyKey string,
) error {
	if expected == "" {
		return nil
	}
	current, err := v2read.New(deps.V2).GetConversation(conversation.ConversationID)
	if err != nil {
		return fmt.Errorf("read recipients of v2 conversation %q: %w", conversation.ConversationID, err)
	}
	if current.Recipients == expected || expected == "direct" && strings.HasPrefix(current.Recipients, "direct:") {
		return nil
	}
	outbox, err := sqlite.NewOutboxRepository(deps.V2, time.Now)
	if err != nil {
		return err
	}
	_, err = outbox.FindByIdempotencyKey(ctx, conversation.AccountID, idempotencyKey)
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
