package db

import (
	"database/sql"
	"strings"
)

// MessageHasContent reports whether a message carries real conversational
// content. Empty placeholder/reaction-artifact messages — e.g. an emoji
// reaction made in a group that arrives as an empty stub in the reactor's 1:1
// thread, read receipts, or auto-download placeholders — have no body, media,
// or reactions of their own and must never advance a conversation's recency.
func MessageHasContent(m *Message) bool {
	if m == nil {
		return false
	}
	return strings.TrimSpace(m.Body) != "" ||
		strings.TrimSpace(m.MediaID) != "" ||
		strings.TrimSpace(m.Reactions) != ""
}

// IsGoogleMediaPlaceholderBody reports whether body matches one of Google
// Messages' synthetic unhydrated MMS/media placeholder strings.
func IsGoogleMediaPlaceholderBody(body string) bool {
	normalized := strings.ToLower(strings.Join(strings.Fields(body), " "))
	switch normalized {
	case "image from phone",
		"photo from phone",
		"video from phone",
		"audio from phone",
		"voice from phone",
		"voice message from phone",
		"media from phone",
		"attachment from phone",
		"file from phone",
		"mms from phone",
		"gif from phone",
		"sticker from phone",
		"contact from phone",
		"vcard from phone",
		"card from phone",
		"location from phone",
		"slide from phone",
		"slideshow from phone",
		"tap to download from phone",
		"tap to download":
		return true
	default:
		return false
	}
}

// IsPendingGoogleMediaPlaceholder reports whether m is an incoming unhydrated
// Google Messages media placeholder (for example a Type=3 MMS notification
// before MediaID arrives, or a DOWNLOAD/PROCESSING status without media).
// Completed ordinary SMS/RCS text messages containing phrases like "Image from
// phone" or "tap to download" are NOT treated as placeholders.
func IsPendingGoogleMediaPlaceholder(m *Message) bool {
	if m == nil || m.IsFromMe {
		return false
	}
	platform := strings.ToLower(strings.TrimSpace(m.SourcePlatform))
	if platform != "" && platform != "sms" {
		return false
	}
	if strings.TrimSpace(m.MediaID) != "" || strings.TrimSpace(m.Reactions) != "" {
		return false
	}
	if m.MediaPlaceholder {
		return true
	}
	status := strings.ToUpper(strings.TrimSpace(m.Status))
	if strings.Contains(status, "DOWNLOAD") || strings.Contains(status, "PROCESSING") {
		return true
	}
	if (status == "" || status == "UNKNOWN") && IsGoogleMediaPlaceholderBody(m.Body) {
		return true
	}
	return false
}

// IsNonConversationalGoogleStatus reports deleted/tombstone message statuses
// that do not represent live conversational activity.
func IsNonConversationalGoogleStatus(status string) bool {
	s := strings.ToUpper(strings.TrimSpace(status))
	if s == "" {
		return false
	}
	return s == "OUTGOING_DELETED" ||
		s == "INCOMING_DELETED" ||
		strings.HasSuffix(s, "_DELETED") ||
		strings.Contains(s, "TOMBSTONE")
}

// IsTapbackMessage reports whether m is a plain Google SMS/RCS tapback fallback
// text (e.g. "Liked \"hello\"") without media or existing reaction payload.
// Native WhatsApp/Signal messages never use SMS tapback fallback syntax.
func IsTapbackMessage(m *Message) bool {
	if m == nil || strings.TrimSpace(m.MediaID) != "" || strings.TrimSpace(m.MimeType) != "" || strings.TrimSpace(m.Reactions) != "" {
		return false
	}
	platform := strings.ToLower(strings.TrimSpace(m.SourcePlatform))
	if platform != "" && platform != "sms" {
		return false
	}
	_, ok := ParseTapback(m.Body)
	return ok
}

// MessageHasQualifyingContent reports whether m carries genuine conversational
// activity eligible to advance qualifying_activity_ts or auto-unarchive a
// conversation.
func MessageHasQualifyingContent(m *Message) bool {
	if !MessageHasContent(m) || IsEmptyStubMessage(m) {
		return false
	}
	if IsNonConversationalGoogleStatus(m.Status) {
		return false
	}
	if IsPendingGoogleMediaPlaceholder(m) {
		return false
	}
	if IsTapbackMessage(m) {
		return false
	}
	return true
}

// AdvanceConversationRecency raises a conversation's last_message_ts to the
// message's timestamp, but only when the message carries real content (see
// MessageHasContent) and only ever forwards in time. Contentless messages are
// ignored so they cannot float a conversation to the top of the inbox.
func advanceConversationRecencyTx(tx *sql.Tx, m *Message) error {
	if !MessageHasContent(m) {
		return nil
	}
	return bumpConversationTimestampUSWith(tx, m.ConversationID, m.TimestampMS, effectiveTimestampUS(m.TimestampMS, m.TimestampUS))
}

func (s *Store) AdvanceConversationRecency(m *Message) error {
	if !MessageHasContent(m) {
		return nil
	}
	return bumpConversationTimestampUSWith(s.db, m.ConversationID, m.TimestampMS, effectiveTimestampUS(m.TimestampMS, m.TimestampUS))
}

// RepairContentlessRecency repairs conversations already corrupted by a
// contentless message having advanced their recency. For each conversation
// whose newest stored message is contentless AND is currently setting the
// conversation's last_message_ts, it lowers last_message_ts to the newest
// content-bearing message.
//
// Conversations whose recency comes from metadata (last_message_ts newer than
// any stored message — typical when recent history hasn't been backfilled yet)
// are intentionally left untouched, because that recency is legitimate. It
// returns the number of conversations changed.
func (s *Store) RepairContentlessRecency() (int, error) {
	const contentPredicate = `(TRIM(body) != '' OR TRIM(COALESCE(media_id,'')) != '' OR TRIM(COALESCE(reactions,'')) != '')`
	const msgEffUS = `CASE WHEN m.timestamp_us > 0 THEN m.timestamp_us ELSE m.timestamp_ms * 1000 END`
	res, err := s.db.Exec(`
		UPDATE conversations
		SET last_message_ts = (
				SELECT MAX(m.timestamp_ms) FROM messages m
				WHERE m.conversation_id = conversations.conversation_id AND ` + contentPredicate + `
			),
			last_message_us = (
				SELECT MAX(` + msgEffUS + `) FROM messages m
				WHERE m.conversation_id = conversations.conversation_id AND ` + contentPredicate + `
			)
		WHERE
			-- a stored message is currently setting recency and the newest message is contentless...
			(
				(
					last_message_us > 0
					AND last_message_us = (
						SELECT MAX(` + msgEffUS + `) FROM messages m
						WHERE m.conversation_id = conversations.conversation_id
					)
					AND last_message_us > (
						SELECT MAX(` + msgEffUS + `) FROM messages m
						WHERE m.conversation_id = conversations.conversation_id AND ` + contentPredicate + `
					)
				)
				OR (
					last_message_us = 0
					AND last_message_ts = (
						SELECT MAX(m.timestamp_ms) FROM messages m
						WHERE m.conversation_id = conversations.conversation_id
					)
					AND last_message_ts > (
						SELECT MAX(m.timestamp_ms) FROM messages m
						WHERE m.conversation_id = conversations.conversation_id AND ` + contentPredicate + `
					)
				)
			)
			-- ...and at least one content-bearing message exists to drop down to.
			AND EXISTS (
				SELECT 1 FROM messages m
				WHERE m.conversation_id = conversations.conversation_id AND ` + contentPredicate + `
			)
	`)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	return int(n), err
}
