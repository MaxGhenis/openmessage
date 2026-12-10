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
		if h.OnConnectionLost != nil {
			h.OnConnectionLost()
		}
	case *events.GaiaLoggedOut:
		// Explicit server-side logout: the session is genuinely dead. Without
		// handling this, libgm keeps long-polling and getting "logged out"
		// replies while Connected stays true — the classic zombie where SMS
		// silently stops for months.
		h.Logger.Warn().Msg("Google account logged out server-side — session invalid")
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
		if h.OnRealtimeGapRecovered != nil {
			h.OnRealtimeGapRecovered("listen_recovered")
		}
	case *events.PhoneNotResponding:
		h.Logger.Warn().Msg("Phone not responding")
		if h.OnPhoneRespondingChange != nil {
			h.OnPhoneRespondingChange(false)
		}
	case *events.PhoneRespondingAgain:
		h.Logger.Info().Msg("Phone responding again")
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

	for _, conv := range evt.Conversations {
		h.storeConversation(conv)
	}
	if len(evt.Conversations) > 0 && h.OnConversationsChange != nil {
		h.OnConversationsChange()
	}
}

func (h *EventHandler) handleMessage(evt *libgm.WrappedMessage) {
	msg := evt.Message
	dbMsg := BuildGoogleMessage(msg)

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

	allowUnarchive := !evt.IsOld && !GoogleStatusNonConversational(dbMsg.Status) && !db.IsTapbackMessage(dbMsg)
	if _, err := StoreAndReconcileGoogleMessageWithOptions(h.Store, h.Logger, msg.GetTmpID(), dbMsg, db.MessageStoreOptions{
		AllowUnarchive:   allowUnarchive,
		AdvanceRecency:   true,
		IgnoreExistingID: msg.GetTmpID(),
	}); err != nil {
		h.Logger.Error().Err(err).Str("msg_id", dbMsg.MessageID).Msg("Failed to store message")
		return
	}

	h.Logger.Debug().
		Str("msg_id", dbMsg.MessageID).
		Str("from", dbMsg.SenderName).
		Bool("is_old", evt.IsOld).
		Msg("Stored message")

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
	_, err := StoreAndReconcileGoogleMessageWithOptions(store, logger, wireTmpID, dbMsg, db.MessageStoreOptions{
		AdvanceRecency: advanceRecency,
	})
	return err
}

// StoreAndReconcileGoogleMessageWithOptions atomically upserts dbMsg using
// opts, reconciles any matching Google tmp_ placeholder in the same SQLite
// transaction, and reports whether the conversation was unarchived.
func StoreAndReconcileGoogleMessageWithOptions(store *db.Store, logger zerolog.Logger, wireTmpID string, dbMsg *db.Message, opts db.MessageStoreOptions) (bool, error) {
	if store == nil || dbMsg == nil {
		return false, nil
	}
	res, err := store.StoreGoogleMessageAndReconcileWithOptions(dbMsg, wireTmpID, opts)
	if err != nil {
		return false, err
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
	return res.Unarchived, nil
}

func (h *EventHandler) handleConversation(conv *gmproto.Conversation) {
	if !h.storeConversation(conv) {
		return
	}
	if h.OnConversationsChange != nil {
		h.OnConversationsChange()
	}
}

// BuildGoogleMessage converts a Google Messages proto message into a legacy
// db.Message record.
func BuildGoogleMessage(msg *gmproto.Message) *db.Message {
	body := ExtractMessageBody(msg)
	senderName, senderNumber := ExtractSenderInfo(msg)

	dbMsg := &db.Message{
		MessageID:      msg.GetMessageID(),
		ConversationID: msg.GetConversationID(),
		SenderName:     senderName,
		SenderNumber:   senderNumber,
		Body:           body,
		TimestampMS:    msg.GetTimestamp() / 1000, // proto timestamp is microseconds
		TimestampUS:    msg.GetTimestamp(),
		Status:         MessageStatusString(msg),
		IsFromMe:       MessageIsFromMe(msg),
		SourcePlatform: "sms",
	}

	if media := ExtractMediaInfo(msg); media != nil {
		dbMsg.MediaID = media.MediaID
		dbMsg.MimeType = media.MimeType
		dbMsg.DecryptionKey = hex.EncodeToString(media.DecryptionKey)
	}
	dbMsg.MediaPlaceholder = msg.GetType() == 3 && dbMsg.MediaID == ""

	if reactions := ExtractReactions(msg); reactions != nil {
		if b, err := json.Marshal(reactions); err == nil {
			dbMsg.Reactions = string(b)
		}
	}
	dbMsg.ReplyToID = ExtractReplyToID(msg)
	return dbMsg
}

// GoogleStatusNonConversational reports whether a Google Messages message
// status denotes a non-conversational system tombstone or deleted frame that
// must never unarchive a conversation.
func GoogleStatusNonConversational(status string) bool {
	upper := strings.ToUpper(strings.TrimSpace(status))
	return strings.Contains(upper, "TOMBSTONE") ||
		upper == "MESSAGE_DELETED" ||
		upper == "INCOMING_DELETED" ||
		upper == "OUTGOING_DELETED"
}

// ConversationStatusKeepArchived reports whether Google Messages places the
// conversation in a folder/lock state that suppresses automatic unarchiving.
// ConversationStatusRestrictedFolder reports whether a Google Messages folder
// status represents Spam, Blocked, Trash, Deleted, or Cross-Country storage
// where neither incoming nor outgoing messages should auto-unarchive.
func ConversationStatusRestrictedFolder(status gmproto.ConversationStatus) bool {
	switch status {
	case gmproto.ConversationStatus_SPAM_FOLDER,
		gmproto.ConversationStatus_BLOCKED_FOLDER,
		gmproto.ConversationStatus_TRASH_FOLDER,
		gmproto.ConversationStatus_DELETED,
		gmproto.ConversationStatus_CROSS_COUNTRY_FOLDER:
		return true
	default:
		return false
	}
}

func ConversationStatusKeepArchived(status gmproto.ConversationStatus) bool {
	switch status {
	case gmproto.ConversationStatus_KEEP_ARCHIVED,
		gmproto.ConversationStatus_SPAM_FOLDER,
		gmproto.ConversationStatus_BLOCKED_FOLDER,
		gmproto.ConversationStatus_TRASH_FOLDER,
		gmproto.ConversationStatus_DELETED,
		gmproto.ConversationStatus_CROSS_COUNTRY_FOLDER:
		return true
	default:
		return false
	}
}

// ConversationStatusArchived reports whether Google Messages places the
// conversation in an archived or non-inbox folder.
func ConversationStatusArchived(status gmproto.ConversationStatus) bool {
	return status == gmproto.ConversationStatus_ARCHIVED || ConversationStatusKeepArchived(status)
}

// BuildConversationSnapshot converts a Google Messages conversation into a
// legacy db.Conversation snapshot and avatar candidates.
func BuildConversationSnapshot(conv *gmproto.Conversation, avatarSource string) (*db.Conversation, []db.ContactAvatarCandidate) {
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
					Source:         avatarSource,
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

	status := conv.GetStatus()
	tab := db.TabInbox
	if ConversationStatusArchived(status) {
		tab = db.TabArchive
	}

	lastUS := conv.GetLastMessageTimestamp()

	return &db.Conversation{
		ConversationID:    conv.GetConversationID(),
		Name:              conv.GetName(),
		IsGroup:           conv.GetIsGroupChat(),
		Participants:      participantsJSON,
		LastMessageTS:     lastUS / 1000, // microseconds to milliseconds
		LastMessageUS:     lastUS,
		UnreadCount:       unread,
		Tab:               tab,
		KeepArchived:      ConversationStatusKeepArchived(status),
		RestrictedFolder:  ConversationStatusRestrictedFolder(status),
		FolderStatusKnown: status != gmproto.ConversationStatus_UNKNOWN_CONVERSATION_STATUS,
	}, avatarCandidates
}

func (h *EventHandler) storeConversation(conv *gmproto.Conversation) bool {
	dbConv, avatarCandidates := BuildConversationSnapshot(conv, "live")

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
	senderNumber := strings.TrimSpace(evt.GetUser().GetNumber())
	senderName := h.typingSenderName(conversationID, senderNumber)
	typing := evt.GetType() == gmproto.TypingTypes_STARTED_TYPING
	h.Logger.Debug().
		Str("conv_id", conversationID).
		Str("sender_number", senderNumber).
		Bool("typing", typing).
		Msg("Received typing event")
	h.OnTypingChange(conversationID, senderName, senderNumber, typing)
}

func (h *EventHandler) typingSenderName(conversationID, senderNumber string) string {
	conv, err := h.Store.GetConversation(conversationID)
	if err != nil || conv == nil {
		return ""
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
			if participant.IsMe {
				continue
			}
			if normalizedSender != "" && normalizeTypingParticipant(participant.Number) == normalizedSender {
				return strings.TrimSpace(participant.Name)
			}
		}
	}

	if !conv.IsGroup {
		return strings.TrimSpace(conv.Name)
	}
	return ""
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

func normalizeTypingParticipant(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	replacer := strings.NewReplacer(" ", "", "-", "", "(", "", ")", "")
	return replacer.Replace(value)
}

func (h *EventHandler) handleAuthRefresh() {
	if h.Client == nil || h.SessionPath == "" {
		return
	}
	authData := h.Client.GM.AuthData
	authData.CookiesLock.RLock()
	sessionData, err := h.Client.SessionData()
	authData.CookiesLock.RUnlock()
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

	authData := h.Client.GM.AuthData
	authData.CookiesLock.RLock()
	cookiesJSON, err := json.Marshal(authData.Cookies)
	if err != nil {
		// Keeps the full interval on purpose: a marshal failure is deterministic
		// for these cookies, so an early retry only repeats it.
		authData.CookiesLock.RUnlock()
		h.Logger.Warn().Err(err).Msg("Failed to marshal rotated Google cookies")
		return
	}
	cookieHash := sha256.Sum256(cookiesJSON)
	if cookieHash == h.lastCookieHash {
		authData.CookiesLock.RUnlock()
		return
	}
	sessionData, err := h.Client.SessionData()
	authData.CookiesLock.RUnlock()
	if err != nil {
		h.nextCookieSaveAt = retryAt
		h.Logger.Warn().Err(err).Msg("Failed to get session data for rotated cookie save")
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
