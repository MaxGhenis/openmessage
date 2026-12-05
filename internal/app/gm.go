package app

import (
	"context"
	"fmt"
	"math/rand"
	"strings"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"

	"github.com/maxghenis/openmessage/internal/db"
)

var (
	getGoogleConversationForSend = func(a *App, conversationID string) (*gmproto.Conversation, error) {
		cli := a.GetClient()
		if cli == nil {
			return nil, fmt.Errorf(ErrNotConnected)
		}
		return cli.GM.GetConversation(context.Background(), conversationID)
	}
	sendGoogleTextPayload = func(a *App, payload *gmproto.SendMessageRequest) (*gmproto.SendMessageResponse, error) {
		cli := a.GetClient()
		if cli == nil {
			return nil, fmt.Errorf(ErrNotConnected)
		}
		return cli.GM.SendMessage(context.Background(), payload)
	}
	uploadGoogleMedia = func(a *App, data []byte, filename, mime string) (*gmproto.MediaContent, error) {
		cli := a.GetClient()
		if cli == nil {
			return nil, fmt.Errorf(ErrNotConnected)
		}
		return cli.GM.UploadMedia(context.Background(), data, filename, mime)
	}
)

// ErrNotConnected is the error message returned when an operation requires
// a Google Messages connection but one is not established.
const ErrNotConnected = "not connected to Google Messages"

// ContactNumberMysteriousInt is the default value for the MysteriousInt field
// in ContactNumber structs used for conversation lookups and message sending.
const ContactNumberMysteriousInt = 7

// NewContactNumbers builds a ContactNumber slice from phone number strings,
// suitable for GetOrCreateConversation requests.
func NewContactNumbers(phones []string) []*gmproto.ContactNumber {
	numbers := make([]*gmproto.ContactNumber, len(phones))
	for i, phone := range phones {
		numbers[i] = &gmproto.ContactNumber{
			MysteriousInt: ContactNumberMysteriousInt,
			Number:        phone,
			Number2:       phone,
		}
	}
	return numbers
}

// ExtractSIMAndParticipant finds the current user's participant ID and SIM
// payload from a conversation, falling back to the conversation's SIM card.
func ExtractSIMAndParticipant(conv *gmproto.Conversation) (participantID string, sim *gmproto.SIMPayload) {
	for _, p := range conv.GetParticipants() {
		if p.GetIsMe() {
			if id := p.GetID(); id != nil {
				participantID = id.GetNumber()
			}
			sim = p.GetSimPayload()
			break
		}
	}
	if sim == nil {
		if sc := conv.GetSimCard(); sc != nil {
			sim = sc.GetSIMData().GetSIMPayload()
		}
	}
	return
}

// BuildSendPayload constructs a SendMessageRequest matching the format used by
// the mautrix bridge: MessageInfo array (not MessagePayloadContent), TmpID in 3
// places, SIMPayload, and ParticipantID.
func BuildSendPayload(conversationID, message, replyToID, participantID string, sim *gmproto.SIMPayload) *gmproto.SendMessageRequest {
	return BuildSendPayloadWithTmpID(conversationID, message, replyToID, participantID, sim, "")
}

func newSendTmpID(preferred string) string {
	if preferred = strings.TrimSpace(preferred); preferred != "" {
		return preferred
	}
	return fmt.Sprintf("tmp_%012d", rand.Int63n(1e12))
}

// IsUUID reports whether s is a canonical 36-character hyphenated UUID.
func IsUUID(s string) bool {
	if len(s) != 36 || s[8] != '-' || s[13] != '-' || s[18] != '-' || s[23] != '-' {
		return false
	}
	_, err := uuid.Parse(s)
	return err == nil
}

// NewGoogleWireTmpID returns a fresh UUIDv4 string suitable for Google
// Messages' SendMessageRequest.TmpID field (which drops non-UUID values).
func NewGoogleWireTmpID() string {
	return uuid.NewString()
}

// ResolveGoogleSendTmpIDs returns an injective tmp_-prefixed local
// placeholder message ID for messages.db alongside a fresh canonical UUIDv4
// TmpID to send on the Google Messages wire. Non-draft keys preserve Web UI
// queuedSendID prefixes (`tmp_mx...`) while escaping reserved/non-tmp prefixes
// (`tmp_auto_`, `tmp_key_`, `tmp_draft_`) so distinct caller keys, case
// variants, and draft sends can never collide on localID or wire_tmp_id.
func ResolveGoogleSendTmpIDs(localOrKey string) (localID, wireTmpID string) {
	wireTmpID = NewGoogleWireTmpID()
	trimmed := strings.TrimSpace(localOrKey)
	if trimmed == "" {
		return "tmp_auto_" + wireTmpID, wireTmpID
	}
	if strings.HasPrefix(trimmed, "tmp_") {
		if strings.HasPrefix(trimmed, "tmp_auto_") ||
			strings.HasPrefix(trimmed, "tmp_key_") ||
			strings.HasPrefix(trimmed, "tmp_draft_") {
			return "tmp_key_" + trimmed, wireTmpID
		}
		return trimmed, wireTmpID
	}
	return "tmp_key_" + trimmed, wireTmpID
}

// GoogleSendDispatch carries the local placeholder ID and wire UUID TmpID for a
// Google Messages send.
type GoogleSendDispatch struct {
	LocalMessageID string
	WireTmpID      string
}

func dispatchGoogleWithResolvedTmpAlias(
	store *db.Store,
	logger zerolog.Logger,
	localID string,
	wireTmpID string,
	send func(wireTmpID string) (*gmproto.SendMessageResponse, error),
) (GoogleSendDispatch, *gmproto.SendMessageResponse, error) {
	dispatch := GoogleSendDispatch{
		LocalMessageID: localID,
		WireTmpID:      wireTmpID,
	}
	if store != nil {
		if err := store.RegisterOutgoingTmpAlias(wireTmpID, localID); err != nil {
			logger.Warn().Err(err).Str("wire_tmp_id", wireTmpID).Str("local_message_id", localID).Msg("Failed to register outgoing tmp alias")
		}
	}
	resp, err := send(wireTmpID)
	if err != nil || resp == nil || resp.GetStatus() != gmproto.SendMessageResponse_SUCCESS {
		if store != nil {
			if derr := store.DeleteOutgoingTmpAlias(wireTmpID); derr != nil {
				logger.Warn().Err(derr).Str("wire_tmp_id", wireTmpID).Msg("Failed to delete outgoing tmp alias")
			}
		}
	}
	return dispatch, resp, err
}

// DispatchGoogleWithTmpAlias resolves placeholder/wire TmpIDs, registers the
// wire-to-local alias before sending (when store is non-nil), invokes send with
// the canonical UUID wireTmpID, and cleans up the alias if the send errors or is
// rejected by Google Messages.
func DispatchGoogleWithTmpAlias(
	store *db.Store,
	logger zerolog.Logger,
	localOrKey string,
	send func(wireTmpID string) (*gmproto.SendMessageResponse, error),
) (GoogleSendDispatch, *gmproto.SendMessageResponse, error) {
	localID, wireTmpID := ResolveGoogleSendTmpIDs(localOrKey)
	return dispatchGoogleWithResolvedTmpAlias(store, logger, localID, wireTmpID, send)
}

// DispatchGoogleDraftWithTmpAlias is DispatchGoogleWithTmpAlias for draft
// sends, keeping `tmp_draft_<draftID>` in a disjoint namespace from /api/send
// caller idempotency keys.
func DispatchGoogleDraftWithTmpAlias(
	store *db.Store,
	logger zerolog.Logger,
	draftID string,
	send func(wireTmpID string) (*gmproto.SendMessageResponse, error),
) (GoogleSendDispatch, *gmproto.SendMessageResponse, error) {
	return dispatchGoogleWithResolvedTmpAlias(store, logger, "tmp_draft_"+strings.TrimSpace(draftID), NewGoogleWireTmpID(), send)
}

// BuildSendPayloadWithTmpID is BuildSendPayload with an optional caller-owned
// temporary ID. Queued sends use this to make retries idempotent server-side.
func BuildSendPayloadWithTmpID(conversationID, message, replyToID, participantID string, sim *gmproto.SIMPayload, tmpID string) *gmproto.SendMessageRequest {
	tmpID = newSendTmpID(tmpID)
	req := &gmproto.SendMessageRequest{
		ConversationID: conversationID,
		MessagePayload: &gmproto.MessagePayload{
			TmpID:                 tmpID,
			MessagePayloadContent: nil,
			MessageInfo: []*gmproto.MessageInfo{{
				Data: &gmproto.MessageInfo_MessageContent{MessageContent: &gmproto.MessageContent{
					Content: message,
				}},
			}},
			ConversationID: conversationID,
			ParticipantID:  participantID,
			TmpID2:         tmpID,
		},
		SIMPayload: sim,
		TmpID:      tmpID,
	}
	if replyToID != "" {
		req.Reply = &gmproto.ReplyPayload{
			MessageID: replyToID,
		}
	}
	return req
}

// BuildSendMediaPayload constructs a SendMessageRequest with a MediaContent attachment
// instead of text. Uses the same MessageInfo array format as BuildSendPayload.
func BuildSendMediaPayload(conversationID string, media *gmproto.MediaContent, participantID string, sim *gmproto.SIMPayload) *gmproto.SendMessageRequest {
	return BuildSendMediaPayloadWithTmpID(conversationID, media, participantID, sim, "")
}

// BuildSendMediaPayloadWithTmpID is BuildSendMediaPayload with an optional
// caller-owned temporary ID for idempotent queued media retries.
func BuildSendMediaPayloadWithTmpID(conversationID string, media *gmproto.MediaContent, participantID string, sim *gmproto.SIMPayload, tmpID string) *gmproto.SendMessageRequest {
	tmpID = newSendTmpID(tmpID)
	return &gmproto.SendMessageRequest{
		ConversationID: conversationID,
		MessagePayload: &gmproto.MessagePayload{
			TmpID:                 tmpID,
			MessagePayloadContent: nil,
			MessageInfo: []*gmproto.MessageInfo{{
				Data: &gmproto.MessageInfo_MediaContent{MediaContent: media},
			}},
			ConversationID: conversationID,
			ParticipantID:  participantID,
			TmpID2:         tmpID,
		},
		SIMPayload: sim,
		TmpID:      tmpID,
	}
}

// BuildReactionPayload constructs a SendReactionRequest using
// gmproto.MakeReactionData for proper emoji type mapping.
func BuildReactionPayload(messageID, emoji, action string, sim *gmproto.SIMPayload) *gmproto.SendReactionRequest {
	var a gmproto.SendReactionRequest_Action
	switch strings.ToLower(action) {
	case "remove":
		a = gmproto.SendReactionRequest_REMOVE
	case "switch":
		a = gmproto.SendReactionRequest_SWITCH
	default:
		a = gmproto.SendReactionRequest_ADD
	}
	return &gmproto.SendReactionRequest{
		MessageID:    messageID,
		ReactionData: gmproto.MakeReactionData(emoji),
		Action:       a,
		SIMPayload:   sim,
	}
}
