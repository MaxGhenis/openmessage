package app

import (
	"context"
	"fmt"
	"strings"
	"time"

	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"

	"github.com/maxghenis/openmessage/internal/db"
)

var (
	sendWhatsAppConversationText = func(a *App, conversationID, body, replyToID string) (*db.Message, error) {
		return a.SendWhatsAppText(conversationID, body, replyToID)
	}
	sendSignalConversationText = func(a *App, conversationID, body, replyToID string) (*db.Message, error) {
		return a.SendSignalText(conversationID, body, replyToID)
	}
)

func (a *App) SendTextToConversation(conversationID, body string) (*db.Conversation, *db.Message, error) {
	conv, err := a.Store.GetConversation(conversationID)
	if err != nil {
		return nil, nil, fmt.Errorf("get conversation: %w", err)
	}
	if conv == nil {
		return nil, nil, fmt.Errorf("conversation %s not found", conversationID)
	}

	switch normalizeConversationPlatform(conv.SourcePlatform) {
	case "whatsapp":
		msg, err := sendWhatsAppConversationText(a, conversationID, body, "")
		if err != nil {
			return conv, nil, fmt.Errorf("send WhatsApp message: %w", err)
		}
		if err := a.Store.RecordOutgoingMessage(msg, ""); err != nil {
			return conv, nil, fmt.Errorf("persist sent message: %w", err)
		}
		return conv, msg, nil
	case "signal":
		msg, err := sendSignalConversationText(a, conversationID, body, "")
		if err != nil {
			return conv, nil, fmt.Errorf("send Signal message: %w", err)
		}
		if err := a.Store.RecordOutgoingMessage(msg, ""); err != nil {
			return conv, nil, fmt.Errorf("persist sent message: %w", err)
		}
		return conv, msg, nil
	case "sms":
		dispatch, resp, err, lookupErr := a.sendGooglePayloadWithCachedMeta(
			context.Background(),
			conversationID,
			func(participantID string, sim *gmproto.SIMPayload, wireTmpID string) *gmproto.SendMessageRequest {
				return BuildSendPayloadWithTmpID(conversationID, body, "", participantID, sim, wireTmpID)
			},
		)
		if lookupErr != nil {
			if !a.HandleGoogleAuthExpiredError(lookupErr) {
				a.RecordGoogleSendError(lookupErr)
			}
			return conv, nil, fmt.Errorf("get Google conversation: %w", lookupErr)
		}
		if err != nil {
			if !a.HandleGoogleAuthExpiredError(err) {
				a.RecordGoogleSendError(err)
			}
			return conv, nil, fmt.Errorf("send Google message: %w", err)
		}
		if resp.GetStatus() != gmproto.SendMessageResponse_SUCCESS {
			a.RecordGoogleSendOutcomeWithPhone(false, a.GooglePhoneResponding())
			return conv, nil, fmt.Errorf("%s", GoogleSendRejectedMessage(resp.GetStatus().String(), a.GooglePhoneResponding()))
		}
		a.RecordGoogleSendOutcome(true)
		msg := &db.Message{
			MessageID:      dispatch.LocalMessageID,
			ConversationID: conversationID,
			Body:           body,
			IsFromMe:       true,
			TimestampMS:    time.Now().UnixMilli(),
			Status:         "OUTGOING_SENDING",
			SourcePlatform: "sms",
		}
		resolvedID, err := a.Store.RecordOutgoingMessageForWireTmpID(msg, dispatch.WireTmpID, "")
		if err != nil {
			return conv, nil, fmt.Errorf("persist sent message: %w", err)
		}
		if resolvedID != "" && resolvedID != msg.MessageID {
			if echoed, rerr := a.Store.GetMessageByID(resolvedID); rerr == nil && echoed != nil {
				msg = echoed
			} else {
				msg.MessageID = resolvedID
			}
		}
		return conv, msg, nil
	default:
		return conv, nil, fmt.Errorf("sending is not supported for platform %s via OpenMessage yet", conv.SourcePlatform)
	}
}

func (a *App) sendGooglePayloadWithCachedMeta(
	ctx context.Context,
	conversationID string,
	buildPayload func(participantID string, sim *gmproto.SIMPayload, wireTmpID string) *gmproto.SendMessageRequest,
) (GoogleSendDispatch, *gmproto.SendMessageResponse, error, error) {
	session := a.BeginGoogleSendSession()
	fetch := func(_ context.Context, id string) (*gmproto.Conversation, error) {
		return session.GetConversation(id)
	}
	meta, err := a.ResolveGoogleConversationWith(ctx, conversationID, fetch)
	if err != nil {
		return GoogleSendDispatch{}, nil, nil, err
	}
	if meta.Conversation == nil {
		return GoogleSendDispatch{}, nil, nil, fmt.Errorf("no conversation returned")
	}
	if !session.IsCurrent() {
		return GoogleSendDispatch{}, nil, nil, fmt.Errorf("%w: Google client changed before send", ErrGooglePreDispatch)
	}
	attempt := func(m GoogleConversationSendMeta) (GoogleSendDispatchResult, error) {
		dispatch, resp, sendErr := DispatchGoogleWithTmpAlias(a.Store, a.Logger, conversationID, "", func(wireTmpID string) (*gmproto.SendMessageResponse, error) {
			payload := buildPayload(m.ParticipantID, m.SIMPayload, wireTmpID)
			return session.SendText(payload)
		})
		return GoogleSendDispatchResult{Dispatch: dispatch, Response: resp}, sendErr
	}
	res, sendErr := attempt(meta)
	finalRes, finalErr, aborted := RetryOnStaleGoogleMeta(
		ctx,
		a.GoogleConversationCache(),
		session.Generation(),
		session.IsCurrent,
		conversationID,
		meta,
		res,
		sendErr,
		fetch,
		func(r GoogleSendDispatchResult) bool {
			return r.Response != nil && r.Response.GetStatus() != gmproto.SendMessageResponse_SUCCESS
		},
		nil,
		attempt,
		IsGoogleRefreshAbortError,
	)
	if aborted {
		return GoogleSendDispatch{}, nil, nil, finalErr
	}
	return finalRes.Dispatch, finalRes.Response, finalErr, nil
}

// GoogleSendRejectedMessage builds the user-facing error for a non-SUCCESS
// Google send. UNKNOWN can mean either a temporarily unreachable phone or a
// stale linked-device session; phone reachability lets us point at the right
// recovery path.
func GoogleSendRejectedMessage(status string, phoneResponding bool) string {
	if !phoneResponding {
		return "send failed (Google Messages returned " + status + "): your phone isn't responding to OpenMessage right now. " +
			"Make sure your phone is on and connected to the internet, then try again."
	}
	return "send failed (Google Messages returned " + status + "). If this keeps happening your phone has " +
		"likely unlinked OpenMessage - open Platforms -> Google Messages -> Pair again. " +
		"Also confirm Messages is set as your phone's default SMS app."
}

func normalizeConversationPlatform(platform string) string {
	switch strings.ToLower(strings.TrimSpace(platform)) {
	case "", "sms":
		return "sms"
	case "whatsapp", "signal":
		return strings.ToLower(strings.TrimSpace(platform))
	default:
		return strings.ToLower(strings.TrimSpace(platform))
	}
}
