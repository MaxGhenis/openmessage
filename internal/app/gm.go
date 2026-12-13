package app

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"strings"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"

	"github.com/maxghenis/openmessage/internal/client"
	"github.com/maxghenis/openmessage/internal/db"
)

var (
	// Test-only overrides for Google send operations when tests don't install
	// a mock *client.Client on App. Production paths capture the client and cache
	// generation once via BeginGoogleSendSession and keep using that client.
	getGoogleConversationForSend func(a *App, conversationID string) (*gmproto.Conversation, error)
	sendGoogleTextPayload        func(a *App, payload *gmproto.SendMessageRequest) (*gmproto.SendMessageResponse, error)
	uploadGoogleMedia            func(a *App, data []byte, filename, mime string) (*gmproto.MediaContent, error)
)

// GoogleSendSession pins a single Google client pointer and cache generation
// across a multi-step send (upload, lookup, send, and stale-SIM retry) so a
// phone or session switch mid-operation never mixes phones or resends to a
// newly connected device.
type GoogleSendSession struct {
	app        *App
	cli        *client.Client
	generation uint64
}

// BeginGoogleSendSession atomically captures the current Google client and
// conversation cache generation.
func (a *App) BeginGoogleSendSession() GoogleSendSession {
	if a == nil {
		return GoogleSendSession{}
	}
	a.clientMu.RLock()
	cli := a.Client
	gen := a.googleConvCache.Version()
	a.clientMu.RUnlock()
	return GoogleSendSession{
		app:        a,
		cli:        cli,
		generation: gen,
	}
}

// Client returns the Google client captured when the session started.
func (s GoogleSendSession) Client() *client.Client {
	return s.cli
}

// Generation returns the cache generation captured when the session started.
func (s GoogleSendSession) Generation() uint64 {
	return s.generation
}

// IsCurrent reports whether both the App's Google client and cache generation
// still match what was captured at the start of this session.
func (s GoogleSendSession) IsCurrent() bool {
	if s.app == nil {
		return true
	}
	s.app.clientMu.RLock()
	same := s.app.Client == s.cli && s.app.googleConvCache.Version() == s.generation
	s.app.clientMu.RUnlock()
	return same
}

func (s GoogleSendSession) GetConversation(conversationID string) (*gmproto.Conversation, error) {
	if getGoogleConversationForSend != nil {
		return getGoogleConversationForSend(s.app, conversationID)
	}
	if s.cli == nil {
		return nil, fmt.Errorf(ErrNotConnected)
	}
	return s.cli.GM.GetConversation(context.Background(), conversationID)
}

func (s GoogleSendSession) SendText(payload *gmproto.SendMessageRequest) (*gmproto.SendMessageResponse, error) {
	if sendGoogleTextPayload != nil {
		return sendGoogleTextPayload(s.app, payload)
	}
	if s.cli == nil {
		return nil, fmt.Errorf(ErrNotConnected)
	}
	return s.cli.GM.SendMessage(context.Background(), payload)
}

func (s GoogleSendSession) UploadMedia(data []byte, filename, mime string) (*gmproto.MediaContent, error) {
	if uploadGoogleMedia != nil {
		return uploadGoogleMedia(s.app, data, filename, mime)
	}
	if s.cli == nil {
		return nil, fmt.Errorf(ErrNotConnected)
	}
	return s.cli.GM.UploadMedia(context.Background(), data, filename, mime)
}

// LookupConversation performs a fresh GetConversation call with the pinned
// client, updating the shared cache within this session's generation if the
// response carries routing metadata.
func (s GoogleSendSession) LookupConversation(conversationID string) (GoogleConversationSendMeta, error) {
	id := strings.TrimSpace(conversationID)
	cache := s.app.GoogleConversationCache()
	startVer, startSeq := cache.Token(id)
	conv, err := s.GetConversation(id)
	if err != nil {
		if IsGoogleAccountSwitchError(err) {
			cache.InvalidateAllIfVersion(s.generation)
		}
		return GoogleConversationSendMeta{}, err
	}
	if conv == nil {
		return GoogleConversationSendMeta{}, nil
	}
	if HasGoogleSendMeta(conv) {
		cache.StoreIfToken(id, conv, startVer, startSeq)
	}
	return NewGoogleConversationSendMeta(conv, false), nil
}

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

// ResolveGoogleSendTmpIDs returns a collision-free tmp_-prefixed local
// placeholder message ID alongside a fresh canonical UUIDv4 TmpID to send on
// the Google Messages wire. Explicit Web UI tmp_ IDs (excluding reserved
// internal prefixes tmp_om_ / tmp_v2_) preserve client correlation when empty
// of DB collisions; empty or non-tmp_ caller keys use tmp_om_<wireTmpID>.
func ResolveGoogleSendTmpIDs(localOrKey string) (localID, wireTmpID string) {
	wireTmpID = NewGoogleWireTmpID()
	trimmed := strings.TrimSpace(localOrKey)
	if strings.HasPrefix(trimmed, "tmp_") &&
		!strings.HasPrefix(trimmed, db.GoogleGeneratedPlaceholderPrefix) &&
		!strings.HasPrefix(trimmed, db.GoogleV2PlaceholderPrefix) {
		return trimmed, wireTmpID
	}
	return db.GoogleGeneratedPlaceholderPrefix + wireTmpID, wireTmpID
}

// GoogleSendDispatch carries the local placeholder ID and wire UUID TmpID for a
// Google Messages send.
type GoogleSendDispatch struct {
	LocalMessageID string
	WireTmpID      string
}

// ErrGooglePreDispatch marks an error that happened before sending to Google
// Messages (for example, failing to reserve a local tmp alias). Callers must
// treat it as guaranteed non-dispatched rather than an ambiguous transport
// timeout.
var ErrGooglePreDispatch = errors.New("pre-dispatch send preparation failed")

// IsGooglePreDispatchError reports whether err indicates a send aborted
// before any request was dispatched to Google Messages.
func IsGooglePreDispatchError(err error) bool {
	return errors.Is(err, ErrGooglePreDispatch)
}

// DispatchGoogleWithTmpAlias allocates a collision-free local placeholder ID
// (via store.ReserveGoogleTmpAlias when store is non-nil), registers the
// wire-to-local alias before sending, invokes send with the canonical UUID
// wireTmpID, and deletes the alias only when the send is definitively rejected
// or fails before dispatch.
func DispatchGoogleWithTmpAlias(
	store *db.Store,
	logger zerolog.Logger,
	conversationID string,
	localOrKey string,
	send func(wireTmpID string) (*gmproto.SendMessageResponse, error),
) (GoogleSendDispatch, *gmproto.SendMessageResponse, error) {
	const maxReserveAttempts = 3
	var dispatch GoogleSendDispatch
	if store != nil {
		var reserveErr error
		for attempt := 0; attempt < maxReserveAttempts; attempt++ {
			wireTmpID := NewGoogleWireTmpID()
			localID, err := store.ReserveGoogleTmpAlias(wireTmpID, localOrKey, conversationID)
			if err == nil {
				dispatch = GoogleSendDispatch{
					LocalMessageID: localID,
					WireTmpID:      wireTmpID,
				}
				reserveErr = nil
				break
			}
			reserveErr = err
		}
		if reserveErr != nil {
			return GoogleSendDispatch{}, nil, fmt.Errorf("%w: reserve google tmp alias: %w", ErrGooglePreDispatch, reserveErr)
		}
	} else {
		localID, wireTmpID := ResolveGoogleSendTmpIDs(localOrKey)
		dispatch = GoogleSendDispatch{
			LocalMessageID: localID,
			WireTmpID:      wireTmpID,
		}
	}
	resp, err := send(dispatch.WireTmpID)
	if store != nil && dispatch.WireTmpID != "" {
		shouldDelete := (err == nil && resp != nil && resp.GetStatus() != gmproto.SendMessageResponse_SUCCESS) ||
			isGuaranteedNotDispatchedGoogleError(err)
		if shouldDelete {
			if derr := store.DeleteOutgoingTmpAlias(dispatch.WireTmpID); derr != nil {
				logger.Warn().Err(derr).Str("wire_tmp_id", dispatch.WireTmpID).Msg("Failed to delete outgoing tmp alias")
			}
		}
	}
	return dispatch, resp, err
}

func isGuaranteedNotDispatchedGoogleError(err error) bool {
	if err == nil {
		return false
	}
	return IsGooglePreDispatchError(err) || IsGoogleAuthExpiredError(err) || isGoogleAuthInvalid(err) || strings.Contains(err.Error(), ErrNotConnected)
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
