package client

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/mautrix-gmessages/pkg/libgm"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/events"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/db"
)

// OnSessionInvalid is called when the session is genuinely dead (server-side
// logout / invalid credentials) and the user must re-pair. The session file
// should be deleted.
type OnSessionInvalid func()

// OnConnectionLost is called when the live connection dropped but the session
// is (likely) still valid — a transient error. The session must be KEPT so a
// reconnect can succeed; deleting it here would force a spurious manual re-pair
// on a mere network blip or token-refresh race.
type OnConnectionLost func()

type EventHandler struct {
	Store                    *db.Store
	Logger                   zerolog.Logger
	SessionPath              string
	Client                   *Client
	Now                      func() time.Time
	PersistCookiesEvery      time.Duration
	OnConversationsChange    func()
	OnSessionInvalid         OnSessionInvalid
	OnConnectionLost         OnConnectionLost
	OnIncomingMessage        func(*db.Message)
	OnPendingMedia           func(conversationID, messageID string)
	OnMessagesChange         func(string)
	OnRealtimeGapRecovered   func(string)
	OnTypingChange           func(conversationID, senderName, senderNumber string, typing bool)
	OnGoogleAvatarCandidates func([]db.ContactAvatarCandidate)
	OnPhoneRespondingChange  func(bool)
	GoogleReadCursorObserver bridge.GoogleReadCursorObserver

	cookieSaveMu     sync.Mutex
	nextCookieSaveAt time.Time
	lastCookieHash   [32]byte
}

// cookieSaveRetryDivisor shortens the cookie-persist throttle after a failed
// save. A transient failure then costs a fraction of the interval instead of a
// full one, while a persistent failure still cannot turn every inbound event
// into a write attempt.
const cookieSaveRetryDivisor = 10

func (h *EventHandler) Handle(rawEvt any) {
	switch evt := rawEvt.(type) {
	case *events.ClientReady:
		h.handleClientReady(evt)
	case *libgm.WrappedMessage:
		h.handleMessage(evt)
	case *gmproto.Conversation:
		h.handleConversation(evt)
	case *events.AuthTokenRefreshed:
		h.handleAuthRefresh()
	case *events.PairSuccessful:
		h.Logger.Info().Str("phone_id", evt.PhoneID).Msg("Pairing successful")
	case *events.ListenFatalError:
		// Treat as transient: mark the connection lost (keep the session) and
		// let the reconnect watchdog retry. libgm raises this on a single
		// failed token refresh or a one-off 401, so deleting the session here
		// would force a needless re-pair. A genuine logout arrives separately
		// as GaiaLoggedOut (handled below) and DOES drop the session.
		h.Logger.Error().Err(evt.Error).Msg("Listen fatal error — marking connection lost")
		if h.GoogleReadCursorObserver != nil {
			h.GoogleReadCursorObserver.ObserveRealtimeGap(h.readCursorClient(), "listen_fatal_error")
		}
		if h.OnConnectionLost != nil {
			h.OnConnectionLost()
		}
	case *events.GaiaLoggedOut:
		// Explicit server-side logout: the session is genuinely dead. Without
		// handling this, libgm keeps long-polling and getting "logged out"
		// replies while Connected stays true — the classic zombie where SMS
		// silently stops for months.
		h.Logger.Warn().Msg("Google account logged out server-side — session invalid")
		if h.GoogleReadCursorObserver != nil {
			h.GoogleReadCursorObserver.ObserveRealtimeGap(h.readCursorClient(), "gaia_logged_out")
		}
		if h.OnSessionInvalid != nil {
			h.OnSessionInvalid()
		}
	case *events.PingFailed:
		// Repeated ping failures mean the long-poll is no longer healthy.
		// Surface it and, once it persists, mark the connection lost so the
		// watchdog reconnects instead of sitting in a silent zombie state.
		h.Logger.Warn().Err(evt.Error).Int("count", evt.ErrorCount).Msg("Google Messages ping failed")
		if evt.ErrorCount >= 3 && h.OnConnectionLost != nil {
			h.OnConnectionLost()
		}
	case *events.NoDataReceived:
		h.Logger.Debug().Msg("Google Messages long-poll received no data")
	case *events.ListenTemporaryError:
		h.Logger.Warn().Err(evt.Error).Msg("Listen temporary error")
	case *events.ListenRecovered:
		h.Logger.Info().Msg("Listen recovered")
		if h.GoogleReadCursorObserver != nil {
			h.GoogleReadCursorObserver.ObserveRealtimeGap(h.readCursorClient(), "listen_recovered")
		}
		if h.OnRealtimeGapRecovered != nil {
			h.OnRealtimeGapRecovered("listen_recovered")
		}
	case *events.PhoneNotResponding:
		h.Logger.Warn().Msg("Phone not responding")
		if h.GoogleReadCursorObserver != nil {
			h.GoogleReadCursorObserver.ObserveRealtimeGap(h.readCursorClient(), "phone_not_responding")
		}
		if h.OnPhoneRespondingChange != nil {
			h.OnPhoneRespondingChange(false)
		}
	case *events.PhoneRespondingAgain:
		h.Logger.Info().Msg("Phone responding again")
		if h.GoogleReadCursorObserver != nil {
			h.GoogleReadCursorObserver.ObserveRealtimeGap(h.readCursorClient(), "phone_responding_again")
		}
		if h.OnPhoneRespondingChange != nil {
			h.OnPhoneRespondingChange(true)
		}
		if h.OnRealtimeGapRecovered != nil {
			h.OnRealtimeGapRecovered("phone_responding_again")
		}
	case *gmproto.TypingData:
		h.handleTyping(evt)
	default:
		h.Logger.Debug().Type("type", evt).Msg("Unhandled event")
	}

	switch rawEvt.(type) {
	case *libgm.WrappedMessage, *gmproto.Conversation, *events.ListenRecovered, *events.ClientReady:
		h.maybePersistRotatedCookies()
	}
}

func (h *EventHandler) handleClientReady(evt *events.ClientReady) {
	h.Logger.Info().
		Str("session_id", evt.SessionID).
		Int("conversations", len(evt.Conversations)).
		Msg("Client ready")
	if h.OnPhoneRespondingChange != nil {
		h.OnPhoneRespondingChange(true)
	}

	if h.GoogleReadCursorObserver != nil {
		if cursorClient := h.readCursorClient(); cursorClient != nil {
			snapshots := make([]bridge.GoogleConversationBoundary, 0, len(evt.Conversations))
			for _, conv := range evt.Conversations {
				if snap, ok := GoogleConversationBoundaryFromProto(cursorClient, conv); ok {
					snapshots = append(snapshots, snap)
				}
			}
			h.GoogleReadCursorObserver.ObserveClientReady(cursorClient, snapshots)
		}
	}
	for _, conv := range evt.Conversations {
		h.storeConversation(conv)
	}
	if len(evt.Conversations) > 0 && h.OnConversationsChange != nil {
		h.OnConversationsChange()
	}
}

func (h *EventHandler) handleMessage(evt *libgm.WrappedMessage) {
	msg := evt.Message
	body := ExtractMessageBody(msg)
	senderName, senderNumber := ExtractSenderInfo(msg)

	dbMsg := &db.Message{
		MessageID:      msg.GetMessageID(),
		ConversationID: msg.GetConversationID(),
		SenderName:     senderName,
		SenderNumber:   senderNumber,
		Body:           body,
		TimestampMS:    msg.GetTimestamp() / 1000, // proto timestamp is microseconds
		Status:         MessageStatusString(msg),
		IsFromMe:       MessageIsFromMe(msg),
	}

	if media := ExtractMediaInfo(msg); media != nil {
		dbMsg.MediaID = media.MediaID
		dbMsg.MimeType = media.MimeType
		dbMsg.DecryptionKey = hex.EncodeToString(media.DecryptionKey)
	}

	if reactions := ExtractReactions(msg); reactions != nil {
		if b, err := json.Marshal(reactions); err == nil {
			dbMsg.Reactions = string(b)
		}
	}
	dbMsg.ReplyToID = ExtractReplyToID(msg)

	// iMessage tapbacks (e.g. `Loved "see you then"`) arrive from iPhones as
	// plain SMS/RCS text. Convert them into an emoji reaction on the message
	// they refer to instead of storing them as a separate message.
	if applied, err := h.Store.ApplyTapback(dbMsg); err != nil {
		h.Logger.Warn().Err(err).Str("msg_id", dbMsg.MessageID).Msg("Failed to apply tapback")
	} else if applied {
		h.Logger.Debug().Str("msg_id", dbMsg.MessageID).Str("conv_id", dbMsg.ConversationID).Msg("Applied tapback as reaction")
		if h.OnMessagesChange != nil {
			h.OnMessagesChange(dbMsg.ConversationID)
		}
		if h.OnConversationsChange != nil {
			h.OnConversationsChange()
		}
		return
	}

	// Drop completed contentless stubs (e.g. an empty message that group
	// activity leaks into a 1:1 thread). They would render as "Empty message"
	// and wrongly surface the conversation in recents.
	if db.IsEmptyStubMessage(dbMsg) {
		h.Logger.Debug().Str("msg_id", dbMsg.MessageID).Str("conv_id", dbMsg.ConversationID).Msg("Skipped empty stub message")
		return
	}

	if err := StoreAndReconcileGoogleMessage(h.Store, h.Logger, msg.GetTmpID(), dbMsg, true); err != nil {
		h.Logger.Error().Err(err).Str("msg_id", dbMsg.MessageID).Msg("Failed to store message")
		if !dbMsg.IsFromMe {
			h.observeGoogleIncomingMessageGap(msg, dbMsg.TimestampMS, "store_failed")
		}
		return
	}

	h.Logger.Debug().
		Str("msg_id", dbMsg.MessageID).
		Str("from", senderName).
		Bool("is_old", evt.IsOld).
		Msg("Stored message")

	if !dbMsg.IsFromMe && h.GoogleReadCursorObserver != nil {
		if cursorClient := h.readCursorClient(); cursorClient != nil {
			msgID := GoogleMessageID(msg)
			convID := GoogleMessageConversationID(msg)
			if !evt.IsOld && msgID != "" && convID != "" && dbMsg.TimestampMS > 0 {
				h.GoogleReadCursorObserver.ObserveLiveMessage(bridge.GoogleLiveMessageCandidate{
					Client:               cursorClient,
					RemoteConversationID: convID,
					RemoteMessageID:      msgID,
					TimestampMS:          dbMsg.TimestampMS,
					PendingMedia:         messageNeedsPendingMediaRefresh(msg, dbMsg),
				})
			} else {
				reason := "untracked_incoming"
				if evt.IsOld {
					reason = "old_message"
				}
				h.observeGoogleIncomingMessageGap(msg, dbMsg.TimestampMS, reason)
			}
		}
	}
	if !dbMsg.IsFromMe && !evt.IsOld && h.OnIncomingMessage != nil {
		h.OnIncomingMessage(dbMsg)
	}
	if !dbMsg.IsFromMe && !evt.IsOld && h.OnPhoneRespondingChange != nil {
		h.OnPhoneRespondingChange(true)
	}
	if !dbMsg.IsFromMe && !evt.IsOld && h.OnPendingMedia != nil && messageNeedsPendingMediaRefresh(msg, dbMsg) {
		h.OnPendingMedia(dbMsg.ConversationID, dbMsg.MessageID)
	}
	if h.OnMessagesChange != nil {
		h.OnMessagesChange(dbMsg.ConversationID)
	}
	if h.OnConversationsChange != nil {
		h.OnConversationsChange()
	}
}

// StoreAndReconcileGoogleMessage atomically upserts dbMsg, optionally advances
// conversation recency, and reconciles any matching Google tmp_ placeholder in
// the same SQLite transaction.
func StoreAndReconcileGoogleMessage(store *db.Store, logger zerolog.Logger, wireTmpID string, dbMsg *db.Message, advanceRecency bool) error {
	if store == nil || dbMsg == nil {
		return nil
	}
	res, err := store.StoreGoogleMessageAndReconcile(dbMsg, wireTmpID, advanceRecency)
	if err != nil {
		return err
	}
	wireTmpID = strings.TrimSpace(wireTmpID)
	switch {
	case res.MatchedFallback && len(res.DeletedPlaceholderIDs) > 0:
		logger.Debug().Str("tmp_id", res.DeletedPlaceholderIDs[0]).Str("msg_id", dbMsg.MessageID).Str("conv_id", dbMsg.ConversationID).Msg("Cleaned up unmatched tmp placeholder by content")
	case len(res.DeletedPlaceholderIDs) > 0 || res.MatchedAlias:
		logger.Debug().Str("tmp_id", wireTmpID).Str("conv_id", dbMsg.ConversationID).Msg("Cleaned up tmp message")
	}
	if res.RestoredPlaceholderID != "" {
		logger.Debug().Str("tmp_id", res.RestoredPlaceholderID).Str("msg_id", dbMsg.MessageID).Str("conv_id", dbMsg.ConversationID).Msg("Restored provisionally displaced tmp placeholder")
	}
	return nil
}

func (h *EventHandler) handleConversation(conv *gmproto.Conversation) {
	if h.GoogleReadCursorObserver != nil {
		if cursorClient := h.readCursorClient(); cursorClient != nil {
			if snap, ok := GoogleConversationBoundaryFromProto(cursorClient, conv); ok {
				h.GoogleReadCursorObserver.ObserveConversationSnapshot(snap)
			}
		}
	}
	if !h.storeConversation(conv) {
		return
	}
	if h.OnConversationsChange != nil {
		h.OnConversationsChange()
	}
}

func (h *EventHandler) readCursorClient() any {
	if h == nil || h.Client == nil || h.Client.GM == nil {
		return nil
	}
	return h.Client.GM
}

// GoogleConversationBoundaryFromProto extracts a GoogleConversationBoundary
// snapshot from a gmproto.Conversation for read-cursor tracking.
func GoogleConversationBoundaryFromProto(cursorClient any, conv *gmproto.Conversation) (bridge.GoogleConversationBoundary, bool) {
	if cursorClient == nil || conv == nil {
		return bridge.GoogleConversationBoundary{}, false
	}
	convID := strings.TrimSpace(conv.GetConversationID())
	if convID == "" {
		convID = strings.TrimSpace(conv.GetSomeKindOfGroupID().GetConversationID())
	}
	if convID == "" {
		return bridge.GoogleConversationBoundary{}, false
	}
	latestID := strings.TrimSpace(conv.GetLatestMessageID())
	if latestID == "" {
		latestID = strings.TrimSpace(conv.GetLatestMessageAnotherID().GetMessageID())
	}
	return bridge.GoogleConversationBoundary{
		Client:               cursorClient,
		RemoteConversationID: convID,
		Unread:               conv.GetUnread(),
		LatestMessageID:      latestID,
		LastMessageTS:        conv.GetLastMessageTimestamp() / 1000,
	}, true
}

func (h *EventHandler) observeGoogleIncomingMessageGap(msg *gmproto.Message, timestampMS int64, reason string) {
	if h == nil || h.GoogleReadCursorObserver == nil {
		return
	}
	cursorClient := h.readCursorClient()
	if cursorClient == nil {
		return
	}
	convID := GoogleMessageConversationID(msg)
	if convID == "" {
		h.GoogleReadCursorObserver.ObserveRealtimeGap(cursorClient, reason)
		return
	}
	h.GoogleReadCursorObserver.ObserveConversationGap(bridge.GoogleConversationGap{
		Client:               cursorClient,
		RemoteConversationID: convID,
		RemoteMessageID:      GoogleMessageID(msg),
		TimestampMS:          timestampMS,
		Reason:               reason,
	})
}

// GoogleMessageID returns the canonical or alternate message ID from a proto Message.
func GoogleMessageID(msg *gmproto.Message) string {
	if msg == nil {
		return ""
	}
	if id := strings.TrimSpace(msg.GetMessageID()); id != "" {
		return id
	}
	return strings.TrimSpace(msg.GetAnotherMessageID().GetMessageID())
}

// GoogleMessageConversationID returns the conversation ID from a proto Message.
func GoogleMessageConversationID(msg *gmproto.Message) string {
	if msg == nil {
		return ""
	}
	if id := strings.TrimSpace(msg.GetConversationID()); id != "" {
		return id
	}
	return strings.TrimSpace(msg.GetSomeKindOfGroupID().GetConversationID())
}

// IsEmptyGoogleStubMessage reports whether a proto Message is an empty stub
// that OpenMessage skips storing and displaying.
func IsEmptyGoogleStubMessage(msg *gmproto.Message) bool {
	if msg == nil {
		return false
	}
	dbMsg := &db.Message{
		MessageID:      msg.GetMessageID(),
		ConversationID: msg.GetConversationID(),
		Body:           ExtractMessageBody(msg),
		TimestampMS:    msg.GetTimestamp() / 1000,
		Status:         MessageStatusString(msg),
		IsFromMe:       MessageIsFromMe(msg),
	}
	if media := ExtractMediaInfo(msg); media != nil {
		dbMsg.MediaID = media.MediaID
	}
	if reactions := ExtractReactions(msg); reactions != nil {
		dbMsg.Reactions = "[]"
	}
	return db.IsEmptyStubMessage(dbMsg)
}

func (h *EventHandler) storeConversation(conv *gmproto.Conversation) bool {
	participantsJSON := "[]"
	var avatarCandidates []db.ContactAvatarCandidate
	if ps := conv.GetParticipants(); len(ps) > 0 {
		type pInfo struct {
			Name      string `json:"name"`
			Number    string `json:"number"`
			IsMe      bool   `json:"is_me,omitempty"`
			ID        string `json:"id,omitempty"` // participant ID, used to resolve reaction actors to names
			ContactID string `json:"contact_id,omitempty"`
		}
		var infos []pInfo
		for _, p := range ps {
			info := pInfo{
				Name:      p.GetFullName(),
				IsMe:      p.GetIsMe(),
				ContactID: p.GetContactID(),
			}
			if id := p.GetID(); id != nil {
				info.Number = id.GetNumber()
				info.ID = id.GetParticipantID()
			}
			if info.Number == "" {
				info.Number = p.GetFormattedNumber()
			}
			if !info.IsMe {
				avatarCandidates = append(avatarCandidates, db.ContactAvatarCandidate{
					SourcePlatform: "sms",
					ParticipantID:  info.ID,
					ContactID:      info.ContactID,
					PhoneNumber:    info.Number,
					DisplayName:    info.Name,
					Source:         "live",
				})
			}
			infos = append(infos, info)
		}
		if b, err := json.Marshal(infos); err == nil {
			participantsJSON = string(b)
		}
	}

	unread := 0
	if conv.GetUnread() {
		unread = 1
	}

	dbConv := &db.Conversation{
		ConversationID: conv.GetConversationID(),
		Name:           conv.GetName(),
		IsGroup:        conv.GetIsGroupChat(),
		Participants:   participantsJSON,
		LastMessageTS:  conv.GetLastMessageTimestamp() / 1000, // microseconds to milliseconds
		UnreadCount:    unread,
	}

	if err := h.Store.ApplyConversationSnapshot(dbConv); err != nil {
		h.Logger.Error().Err(err).Str("conv_id", dbConv.ConversationID).Msg("Failed to store conversation")
		return false
	}
	if h.OnGoogleAvatarCandidates != nil && len(avatarCandidates) > 0 {
		h.OnGoogleAvatarCandidates(avatarCandidates)
	}
	h.Logger.Debug().Str("conv_id", dbConv.ConversationID).Str("name", dbConv.Name).Msg("Stored conversation")
	return true
}

func (h *EventHandler) handleTyping(evt *gmproto.TypingData) {
	if evt == nil || h.OnTypingChange == nil {
		return
	}
	conversationID := strings.TrimSpace(evt.GetConversationID())
	if conversationID == "" {
		return
	}
	senderNumber := evt.GetUser().GetNumber()
	senderName, isMe := h.typingSender(conversationID, senderNumber)
	if isMe {
		return
	}
	senderNumber = strings.TrimSpace(senderNumber)
	typing := evt.GetType() == gmproto.TypingTypes_STARTED_TYPING
	h.Logger.Debug().
		Str("conv_id", conversationID).
		Str("sender_number", senderNumber).
		Bool("typing", typing).
		Msg("Received typing event")
	h.OnTypingChange(conversationID, senderName, senderNumber, typing)
}

func (h *EventHandler) typingSender(conversationID, senderNumber string) (name string, isMe bool) {
	conv, err := h.Store.GetConversation(conversationID)
	if err != nil || conv == nil {
		return "", false
	}

	type participant struct {
		Name   string `json:"name"`
		Number string `json:"number"`
		IsMe   bool   `json:"is_me,omitempty"`
	}
	var participants []participant
	if err := json.Unmarshal([]byte(conv.Participants), &participants); err == nil {
		normalizedSender := normalizeTypingParticipant(senderNumber)
		for _, participant := range participants {
			if normalizedSender != "" && normalizeTypingParticipant(participant.Number) == normalizedSender {
				return strings.TrimSpace(participant.Name), participant.IsMe
			}
		}
	}

	if !conv.IsGroup {
		return strings.TrimSpace(conv.Name), false
	}
	return "", false
}

func messageNeedsPendingMediaRefresh(msg *gmproto.Message, dbMsg *db.Message) bool {
	if msg == nil || dbMsg == nil || dbMsg.IsFromMe {
		return false
	}
	if ExtractMediaInfo(msg) != nil {
		return false
	}
	if msg.GetType() == 3 {
		return true
	}
	body := strings.ToLower(strings.TrimSpace(dbMsg.Body))
	return body != "" && strings.HasSuffix(body, "from phone")
}

// Keep the international prefix distinct from a national number with the same digits.
var typingNumberFormat = strings.NewReplacer(" ", "", "-", "", "(", "", ")", "", ".", "")

func normalizeTypingParticipant(value string) string {
	return typingNumberFormat.Replace(strings.TrimSpace(value))
}

func (h *EventHandler) handleAuthRefresh() {
	if h.Client == nil || h.SessionPath == "" {
		return
	}
	// SessionData takes CookiesLock itself. Holding it here as well deadlocks
	// when a response is waiting to write new cookies between the two reads.
	sessionData, err := h.Client.SessionData()
	if err != nil {
		h.Logger.Error().Err(err).Msg("Failed to get session data for save")
		return
	}
	if err := SaveSession(h.SessionPath, sessionData); err != nil {
		h.Logger.Error().Err(err).Msg("Failed to save refreshed session")
		return
	}
	h.Logger.Debug().Msg("Saved refreshed auth token")
}

func (h *EventHandler) maybePersistRotatedCookies() {
	if h.Client == nil || h.SessionPath == "" {
		return
	}

	now := time.Now()
	if h.Now != nil {
		now = h.Now()
	}
	interval := h.PersistCookiesEvery
	if interval == 0 {
		interval = 5 * time.Minute
	}

	h.cookieSaveMu.Lock()
	defer h.cookieSaveMu.Unlock()
	if !h.nextCookieSaveAt.IsZero() && now.Before(h.nextCookieSaveAt) {
		return
	}
	// The throttle covers every outcome, not just a successful save: these
	// events arrive per message, so an unthrottled failure path would marshal
	// and rewrite the session on each one. Failures instead come back after
	// interval/cookieSaveRetryDivisor and leave lastCookieHash untouched, so
	// the retry still sees the pending rotation and a transient error does not
	// cost a full interval of durability.
	h.nextCookieSaveAt = now.Add(interval)
	retryAt := now.Add(interval / cookieSaveRetryDivisor)

	// One snapshot supplies both the cookies to compare and the session to save,
	// so the hash always describes what was saved. SessionData takes CookiesLock
	// itself, so nothing here may hold it.
	sessionData, err := h.Client.SessionData()
	var auth struct {
		Cookies json.RawMessage `json:"cookies"`
	}
	if err == nil {
		err = json.Unmarshal(sessionData.AuthDataJSON, &auth)
	}
	if err != nil {
		h.nextCookieSaveAt = retryAt
		h.Logger.Warn().Err(err).Msg("Failed to get session data for rotated cookie save")
		return
	}
	cookieHash := sha256.Sum256(auth.Cookies)
	if cookieHash == h.lastCookieHash {
		return
	}
	if err := SaveSession(h.SessionPath, sessionData); err != nil {
		h.nextCookieSaveAt = retryAt
		h.Logger.Warn().Err(err).Msg("Failed to persist rotated Google cookies")
		return
	}
	h.lastCookieHash = cookieHash
	h.Logger.Debug().Msg("persisted rotated Google cookies")
}
