package db

import (
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
)

// A Signal edit names the message it changes by a time: when the message was
// sent or, for a message that was edited before, when its last edit was made.
// So each Signal message keeps the times of its edits in signal_edit_times,
// latest first, with a comma before and after each one.
//
// An edit whose message isn't stored waits as a stand-in: a message of its own,
// at the time the edit names. It goes into the message that gains that time, by
// being stored or by being edited then.
const signalStandInPrefix = "signal:missing-edit:"

// Both queries return real messages before stand-ins, whose IDs sort last.
const signalMessagesStoredAtQuery = `
	SELECT ` + messageColumns + `
	FROM messages
	WHERE conversation_id = ? AND timestamp_ms = ? AND source_platform = 'signal'
	ORDER BY message_id ASC`

const signalMessagesEditedAtQuery = `
	SELECT ` + messageColumns + `
	FROM messages
	WHERE conversation_id = ? AND signal_edit_times != '' AND instr(signal_edit_times, ?) > 0
	ORDER BY message_id ASC`

// SignalMessagesEditedAt returns the messages in a conversation that have an
// edit made at exactly timeMS.
func (s *Store) SignalMessagesEditedAt(conversationID string, timeMS int64) ([]*Message, error) {
	rows, err := s.db.Query(signalMessagesEditedAtQuery, conversationID, formatSignalEditTimes([]int64{timeMS}))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanMessages(rows)
}

// SignalQuotedMessageID returns the ID of the stored message that a reply
// quotes, or "" if it isn't stored. Signal names that message by its author and
// the time it was sent or last edited. ids are the IDs it can have if it was
// sent at timeMS, and authors are the author's number and account ID. If mine,
// the author is this account, whose sends can be stored without a sender.
func (s *Store) SignalQuotedMessageID(conversationID string, ids, authors []string, mine bool, timeMS int64) (string, error) {
	quoted := func(m *Message) bool {
		if m == nil || m.ConversationID != conversationID {
			return false
		}
		sender := strings.TrimSpace(m.SenderNumber)
		if sender == "" {
			return mine && m.IsFromMe
		}
		return slices.ContainsFunc(authors, func(author string) bool { return strings.EqualFold(author, sender) })
	}
	for _, id := range ids {
		m, err := s.GetMessageByID(id)
		if err != nil {
			return "", err
		}
		if quoted(m) {
			return m.MessageID, nil
		}
	}
	edited, err := s.SignalMessagesEditedAt(conversationID, timeMS)
	if err != nil {
		return "", err
	}
	for _, m := range edited {
		// An edit whose message hasn't arrived is stored under an ID of its own,
		// which goes away when the message does arrive.
		if quoted(m) && !strings.HasPrefix(m.MessageID, signalStandInPrefix) {
			return m.MessageID, nil
		}
	}
	return "", nil
}

// UpsertSignalEdit applies an edit made at editedMS to the message it names.
// edit has the new text, the author, and the time the edit names as its
// TimestampMS. It's also the stand-in, stored if no message has that time. If
// the message already has a later edit, an edit that arrives late doesn't
// replace its text, and only adds its time, so a later edit can still name it.
func (s *Store) UpsertSignalEdit(edit *Message, editedMS int64) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	message, err := signalEditTargetTx(tx, edit)
	if err != nil {
		return err
	}
	if message == nil {
		message = edit
	} else {
		applySignalEdit(message, edit)
	}
	times, err := signalEditTimesTx(tx, message.MessageID)
	if err != nil {
		return err
	}
	if editedMS <= 0 || len(times) == 0 || times[0] <= editedMS {
		if err := s.upsertMessageAndIndexTx(tx, message); err != nil {
			return err
		}
	}
	if err := s.addSignalEditTime(tx, message.MessageID, editedMS); err != nil {
		return err
	}
	return tx.Commit()
}

// signalEditTargetTx returns the message that an edit names, or nil if it isn't
// stored: the author's message sent at that time, else the one edited then.
func signalEditTargetTx(tx *sql.Tx, edit *Message) (*Message, error) {
	if edit.IsFromMe {
		m, err := loadMessageByIDTx(tx, "signal:"+strconv.FormatInt(edit.TimestampMS, 10))
		if err != nil {
			return nil, err
		}
		if m != nil && m.ConversationID == edit.ConversationID && signalEditIsBy(edit, m) {
			return m, nil
		}
	}
	sent, err := signalMessagesTx(tx, signalMessagesStoredAtQuery, edit.ConversationID, edit.TimestampMS)
	if err != nil {
		return nil, err
	}
	for _, m := range sent {
		if signalSentMS(m) == edit.TimestampMS && signalEditIsBy(edit, m) {
			return m, nil
		}
	}
	edited, err := signalMessagesTx(tx, signalMessagesEditedAtQuery, edit.ConversationID, formatSignalEditTimes([]int64{edit.TimestampMS}))
	if err != nil {
		return nil, err
	}
	for _, m := range edited {
		if signalEditIsBy(edit, m) {
			return m, nil
		}
	}
	return nil, nil
}

// signalSentMS returns the time Signal names a message by. One that I sent from
// OpenMessage is stored at the time it was confirmed, with Signal's in its ID.
func signalSentMS(m *Message) int64 {
	if sentMS, err := strconv.ParseInt(strings.TrimPrefix(m.MessageID, "signal:"), 10, 64); err == nil && m.IsFromMe {
		return sentMS
	}
	return m.TimestampMS
}

// signalEditIsBy says whether an edit is by the author of m. My messages can be
// stored without a sender, and my notes to myself as received.
func signalEditIsBy(edit, m *Message) bool {
	if edit.IsFromMe && m.IsFromMe {
		return true
	}
	return (edit.IsFromMe || !m.IsFromMe) && strings.EqualFold(strings.TrimSpace(edit.SenderNumber), strings.TrimSpace(m.SenderNumber))
}

// applySignalEdit puts an edit's text into m. Storing m keeps the photo and the
// reply link it has if the edit brings none.
func applySignalEdit(m, edit *Message) {
	m.Body, m.MentionsMe, m.Edited = edit.Body, edit.MentionsMe, true
	m.MediaID, m.MimeType, m.ReplyToID = edit.MediaID, edit.MimeType, edit.ReplyToID
}

// AddSignalEditTime remembers that a stored message was edited at editedMS.
func (s *Store) AddSignalEditTime(messageID string, editedMS int64) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := s.addSignalEditTime(tx, messageID, editedMS); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) addSignalEditTime(tx *sql.Tx, messageID string, editedMS int64) error {
	if editedMS <= 0 {
		return nil
	}
	times, err := signalEditTimesTx(tx, messageID)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE messages SET signal_edit_times = ? WHERE message_id = ?`,
		formatSignalEditTimes(append(times, editedMS)), messageID); err != nil {
		return err
	}
	return s.foldSignalStandInTx(tx, messageID, editedMS)
}

// foldSignalStandInTx moves the edit that waits at timeMS into the message it
// names, which was just stored as sent then, or just got an edit made then.
func (s *Store) foldSignalStandInTx(tx *sql.Tx, messageID string, timeMS int64) error {
	message, err := loadMessageByIDTx(tx, messageID)
	if err != nil || message == nil || timeMS <= 0 {
		return err
	}
	stored, err := signalMessagesTx(tx, signalMessagesStoredAtQuery, message.ConversationID, timeMS)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(stored, func(m *Message) bool {
		return m.MessageID != messageID && strings.HasPrefix(m.MessageID, signalStandInPrefix) && signalEditIsBy(m, message)
	})
	if i < 0 {
		return nil
	}
	standIn := stored[i]
	times, err := signalEditTimesTx(tx, messageID)
	if err != nil {
		return err
	}
	standInTimes, err := signalEditTimesTx(tx, standIn.MessageID)
	if err != nil {
		return err
	}
	// Older versions stored a stand-in without its edit's time.
	if len(times) == 0 || (len(standInTimes) > 0 && standInTimes[0] >= times[0]) {
		applySignalEdit(message, standIn)
	}
	if message.Reactions, err = addSignalReactions(message.Reactions, standIn.Reactions); err != nil {
		return err
	}
	if _, err := s.upsertMessageAndIndexCoreTx(tx, message, 0, false); err != nil {
		return err
	}
	if _, err := tx.Exec(`
		UPDATE messages SET signal_edit_times = ?, signal_reaction_server_ts = MAX(signal_reaction_server_ts,
			(SELECT signal_reaction_server_ts FROM messages WHERE message_id = ?))
		WHERE message_id = ?`,
		formatSignalEditTimes(append(times, standInTimes...)), standIn.MessageID, messageID); err != nil {
		return err
	}
	if err := migrateMessageReferencesTx(tx, standIn.MessageID, messageID); err != nil {
		return err
	}
	_, err = s.deleteMessages(tx, `message_id = ?`, standIn.MessageID)
	return err
}

// addSignalReactions adds a stand-in's reactions to its message's. A person has
// one reaction to a message, and the one to the edited text is the later one.
func addSignalReactions(stored, added string) (string, error) {
	if stored == "" || added == "" {
		return stored + added, nil
	}
	var before, reactions []tapbackReaction
	if err := errors.Join(json.Unmarshal([]byte(stored), &before), json.Unmarshal([]byte(added), &reactions)); err != nil {
		return "", err
	}
	var err error
	for _, reaction := range reactions {
		for _, actor := range reaction.Actors {
			for _, old := range before {
				if stored, _, err = mergeReaction(stored, old.Emoji, actor, true); err != nil {
					return "", err
				}
			}
			if stored, _, err = mergeReaction(stored, reaction.Emoji, actor, false); err != nil {
				return "", err
			}
		}
	}
	return stored, nil
}

func signalMessagesTx(tx *sql.Tx, query string, args ...any) ([]*Message, error) {
	rows, err := tx.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanMessages(rows)
}

// signalEditTimesTx returns the times of a message's edits, latest first.
func signalEditTimesTx(tx *sql.Tx, messageID string) ([]int64, error) {
	var stored string
	err := tx.QueryRow(`SELECT signal_edit_times FROM messages WHERE message_id = ?`, messageID).Scan(&stored)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return parseSignalEditTimes(stored), err
}

func parseSignalEditTimes(stored string) []int64 {
	var times []int64
	for _, field := range strings.Split(stored, ",") {
		if timeMS, err := strconv.ParseInt(field, 10, 64); err == nil {
			times = append(times, timeMS)
		}
	}
	return times
}

func formatSignalEditTimes(times []int64) string {
	if len(times) == 0 {
		return ""
	}
	times = slices.Clone(times)
	slices.Sort(times)
	var out strings.Builder
	out.WriteString(",")
	for _, timeMS := range slices.Backward(slices.Compact(times)) {
		out.WriteString(strconv.FormatInt(timeMS, 10) + ",")
	}
	return out.String()
}
