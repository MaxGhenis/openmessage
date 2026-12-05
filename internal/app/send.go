package app

import (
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
		gmConv, err := getGoogleConversationForSend(a, conversationID)
		if err != nil {
			if !a.HandleGoogleAuthExpiredError(err) {
				a.RecordGoogleSendError(err)
			}
			return conv, nil, fmt.Errorf("get Google conversation: %w", err)
		}
		localMsgID, wireTmpID := ResolveGoogleSendTmpIDs("")
		payload, err := buildGoogleTextPayloadWithTmpID(gmConv, conversationID, body, wireTmpID)
		if err != nil {
			return conv, nil, err
		}
		if a.Store != nil {
			if err := a.Store.RegisterOutgoingTmpAlias(wireTmpID, localMsgID); err != nil {
				a.Logger.Warn().Err(err).Str("wire_tmp_id", wireTmpID).Msg("Failed to register outgoing tmp alias")
			}
		}
		resp, err := sendGoogleTextPayload(a, payload)
		if err != nil {
			if a.Store != nil {
				_ = a.Store.DeleteOutgoingTmpAlias(wireTmpID)
			}
			if !a.HandleGoogleAuthExpiredError(err) {
				a.RecordGoogleSendError(err)
			}
			return conv, nil, fmt.Errorf("send Google message: %w", err)
		}
		if resp.GetStatus() != gmproto.SendMessageResponse_SUCCESS {
			if a.Store != nil {
				_ = a.Store.DeleteOutgoingTmpAlias(wireTmpID)
			}
			a.RecordGoogleSendOutcomeWithPhone(false, a.GooglePhoneResponding())
			return conv, nil, fmt.Errorf("%s", GoogleSendRejectedMessage(resp.GetStatus().String(), a.GooglePhoneResponding()))
		}
		a.RecordGoogleSendOutcome(true)
		msg := &db.Message{
			MessageID:      localMsgID,
			ConversationID: conversationID,
			Body:           body,
			IsFromMe:       true,
			TimestampMS:    time.Now().UnixMilli(),
			Status:         "OUTGOING_SENDING",
			SourcePlatform: "sms",
		}
		if err := a.Store.RecordOutgoingMessage(msg, ""); err != nil {
			return conv, nil, fmt.Errorf("persist sent message: %w", err)
		}
		return conv, msg, nil
	default:
		return conv, nil, fmt.Errorf("sending is not supported for platform %s via OpenMessage yet", conv.SourcePlatform)
	}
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

func buildGoogleTextPayloadWithTmpID(conv *gmproto.Conversation, conversationID, body, tmpID string) (*gmproto.SendMessageRequest, error) {
	if conv == nil {
		return nil, fmt.Errorf("get Google conversation: no conversation returned")
	}
	myParticipantID, simPayload := ExtractSIMAndParticipant(conv)
	return BuildSendPayloadWithTmpID(conversationID, body, "", myParticipantID, simPayload, tmpID), nil
}
