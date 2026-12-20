package db

import (
	"database/sql"
	"errors"
	"slices"
	"strconv"
	"strings"
)

// A Signal edit names the message it changes by a time: when the message was
// sent or, for a message that was edited before, when its last edit was made.
// So each Signal message keeps the times of its edits in signal_edit_times,
// latest first, with a comma before and after each one.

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
	numericConflict := false
	if mine && timeMS > 0 {
		if numRow, err := s.GetMessageByID("signal:" + strconv.FormatInt(timeMS, 10)); err == nil && numRow != nil {
			if numRow.ConversationID != conversationID {
				numericConflict = true
			} else if numSender := strings.TrimSpace(numRow.SenderNumber); numSender != "" &&
				!slices.ContainsFunc(authors, func(author string) bool { return strings.EqualFold(author, numSender) }) {
				numericConflict = true
			}
		}
	}
	quoted := func(m *Message) bool {
		if m == nil || m.ConversationID != conversationID {
			return false
		}
		// A Signal Desktop row with no sent timestamp keeps the hash of its
		// received time, marked with "received:" in SourceID. Signal quotes
		// name a message by its sent or edit time, never its received time.
		if strings.HasPrefix(strings.TrimSpace(m.SourceID), "received:") {
			return false
		}
		sender := strings.TrimSpace(m.SenderNumber)
		if sender == "" {
			if numericConflict {
				return false
			}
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
		if quoted(m) && !strings.HasPrefix(m.MessageID, "signal:missing-edit:") {
			return m.MessageID, nil
		}
	}
	return "", nil
}

// SetSignalReplyToIfUnresolved atomically sets reply_to_id on messageID when
// its current reply_to_id is empty or does not point to an eligible stored
// Signal message in the same conversation, and replyToID itself points to an
// eligible stored Signal message in that conversation. It modifies only
// reply_to_id so concurrent updates to other columns (such as reactions) are
// preserved.
func (s *Store) SetSignalReplyToIfUnresolved(messageID, replyToID string) (bool, error) {
	messageID = strings.TrimSpace(messageID)
	replyToID = strings.TrimSpace(replyToID)
	if messageID == "" || replyToID == "" || messageID == replyToID {
		return false, nil
	}
	res, err := s.db.Exec(`
		UPDATE messages
		SET reply_to_id = ?
		WHERE message_id = ?
			AND source_platform = 'signal'
			AND reply_to_id != ?
			AND (
				reply_to_id = ''
				OR NOT EXISTS (
					SELECT 1 FROM messages AS cur
					WHERE cur.message_id = messages.reply_to_id
						AND cur.message_id != messages.message_id
						AND cur.source_platform = 'signal'
						AND cur.conversation_id = messages.conversation_id
						AND trim(cur.source_id) NOT LIKE 'received:%'
						AND cur.message_id NOT LIKE 'signal:missing-edit:%'
				)
			)
			AND EXISTS (
				SELECT 1 FROM messages AS target
				WHERE target.message_id = ?
					AND target.source_platform = 'signal'
					AND target.conversation_id = messages.conversation_id
					AND trim(target.source_id) NOT LIKE 'received:%'
					AND target.message_id NOT LIKE 'signal:missing-edit:%'
			)`,
		replyToID, messageID, replyToID, replyToID,
	)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// ClearSignalRepliesTo clears reply_to_id on Signal messages that point to
// messageID (e.g. when a previously unmarked row is reclassified as received:)
// and returns the IDs of messages whose reply link was cleared.
func (s *Store) ClearSignalRepliesTo(messageID string) ([]string, error) {
	messageID = strings.TrimSpace(messageID)
	if messageID == "" {
		return nil, nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	rows, err := tx.Query(
		`SELECT message_id FROM messages WHERE source_platform = 'signal' AND reply_to_id = ?`,
		messageID,
	)
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, nil
	}
	if _, err := tx.Exec(
		`UPDATE messages SET reply_to_id = '' WHERE source_platform = 'signal' AND reply_to_id = ?`,
		messageID,
	); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return ids, nil
}

type signalReplyTargetQuerier interface {
	QueryRow(query string, args ...any) *sql.Row
}

// validateSignalReplyTarget returns replyToID only if it currently points to
// an existing, eligible Signal message in conversationID (not self, not
// received:-only, not a missing-edit placeholder), or "" otherwise.
func validateSignalReplyTarget(q signalReplyTargetQuerier, conversationID, messageID, replyToID string) (string, error) {
	replyToID = strings.TrimSpace(replyToID)
	if replyToID == "" || replyToID == strings.TrimSpace(messageID) || strings.HasPrefix(replyToID, "signal:missing-edit:") {
		return "", nil
	}
	var targetSourceID, targetConvoID, targetPlatform string
	err := q.QueryRow(
		`SELECT source_id, conversation_id, source_platform FROM messages WHERE message_id = ?`,
		replyToID,
	).Scan(&targetSourceID, &targetConvoID, &targetPlatform)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if targetPlatform != "signal" || targetConvoID != conversationID || strings.HasPrefix(strings.TrimSpace(targetSourceID), "received:") {
		return "", nil
	}
	return replyToID, nil
}

func validateSignalReplyTargetTx(tx *sql.Tx, conversationID, messageID, replyToID string) (string, error) {
	return validateSignalReplyTarget(tx, conversationID, messageID, replyToID)
}

// HasValidSignalReplyTarget reports whether replyToID currently points to an
// existing, eligible Signal message in conversationID.
func (s *Store) HasValidSignalReplyTarget(conversationID, messageID, replyToID string) (bool, error) {
	if s == nil || s.db == nil {
		return false, nil
	}
	valid, err := validateSignalReplyTarget(s.db, conversationID, messageID, replyToID)
	if err != nil {
		return false, err
	}
	return valid != "", nil
}

// pruneInvalidSignalReplyTx clears any stored reply_to_id on messageID that no
// longer points to an existing, eligible Signal target in conversationID. This
// prevents a pre-existing dangling or received:-only reply link from surviving
// a conflict upsert when the incoming message carried no quote or an invalid one.
func pruneInvalidSignalReplyTx(tx *sql.Tx, conversationID, messageID string) error {
	var storedReply string
	err := tx.QueryRow(`SELECT reply_to_id FROM messages WHERE message_id = ?`, messageID).Scan(&storedReply)
	if errors.Is(err, sql.ErrNoRows) || strings.TrimSpace(storedReply) == "" {
		return nil
	}
	if err != nil {
		return err
	}
	valid, err := validateSignalReplyTargetTx(tx, conversationID, messageID, storedReply)
	if err != nil {
		return err
	}
	if valid == "" {
		_, err = tx.Exec(`UPDATE messages SET reply_to_id = '' WHERE message_id = ?`, messageID)
		return err
	}
	return nil
}

// UpsertSignalMessage stores a live Signal message while atomically validating
// that any ReplyToID still points to an existing, eligible target message in
// the same conversation. If the target was deleted or marked received: between
// quote lookup and persistence, ReplyToID is cleared so no dangling or invalid
// link is written or preserved on conflict.
func (s *Store) UpsertSignalMessage(m *Message) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	copyMsg := *m
	if copyMsg.ReplyToID != "" {
		validReply, err := validateSignalReplyTargetTx(tx, copyMsg.ConversationID, copyMsg.MessageID, copyMsg.ReplyToID)
		if err != nil {
			return err
		}
		copyMsg.ReplyToID = validReply
	}
	if err := s.upsertMessageAndIndexTx(tx, &copyMsg); err != nil {
		return err
	}
	if copyMsg.ReplyToID == "" {
		if err := pruneInvalidSignalReplyTx(tx, copyMsg.ConversationID, copyMsg.MessageID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// UpsertSignalEdit stores m, the result of an edit made at editedMS, and, if
// keepTime, remembers that time. If the message already has a later edit, an
// edit that arrives late doesn't replace its text, and only adds its time, so
// a later edit can still name it.
func (s *Store) UpsertSignalEdit(m *Message, editedMS int64, keepTime bool) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var stored string
	if err := tx.QueryRow(`SELECT signal_edit_times FROM messages WHERE message_id = ?`, m.MessageID).Scan(&stored); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if times := parseSignalEditTimes(stored); editedMS <= 0 || len(times) == 0 || times[0] <= editedMS {
		copyMsg := *m
		if copyMsg.ReplyToID != "" {
			validReply, err := validateSignalReplyTargetTx(tx, copyMsg.ConversationID, copyMsg.MessageID, copyMsg.ReplyToID)
			if err != nil {
				return err
			}
			copyMsg.ReplyToID = validReply
		}
		if err := s.upsertMessageAndIndexTx(tx, &copyMsg); err != nil {
			return err
		}
		if copyMsg.ReplyToID == "" {
			if err := pruneInvalidSignalReplyTx(tx, copyMsg.ConversationID, copyMsg.MessageID); err != nil {
				return err
			}
		}
	}
	if keepTime {
		if err := addSignalEditTime(tx, m.MessageID, editedMS); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// AddSignalEditTime remembers that a stored message was edited at editedMS.
func (s *Store) AddSignalEditTime(messageID string, editedMS int64) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := addSignalEditTime(tx, messageID, editedMS); err != nil {
		return err
	}
	return tx.Commit()
}

// TransferSignalEditTimes copies all edit timestamps recorded on fromMessageID
// onto toMessageID inside a single transaction (used when a missing-edit
// placeholder is superseded by the real message).
func (s *Store) TransferSignalEditTimes(fromMessageID, toMessageID string) error {
	fromMessageID = strings.TrimSpace(fromMessageID)
	toMessageID = strings.TrimSpace(toMessageID)
	if fromMessageID == "" || toMessageID == "" || fromMessageID == toMessageID {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var fromStored string
	if err := tx.QueryRow(`SELECT signal_edit_times FROM messages WHERE message_id = ?`, fromMessageID).Scan(&fromStored); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	fromTimes := parseSignalEditTimes(fromStored)
	if len(fromTimes) == 0 {
		return nil
	}
	var toStored string
	if err := tx.QueryRow(`SELECT signal_edit_times FROM messages WHERE message_id = ?`, toMessageID).Scan(&toStored); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	combined := append(parseSignalEditTimes(toStored), fromTimes...)
	if _, err := tx.Exec(`UPDATE messages SET signal_edit_times = ? WHERE message_id = ?`, formatSignalEditTimes(combined), toMessageID); err != nil {
		return err
	}
	return tx.Commit()
}

// MarkSignalGenuineSend durably records that messageID originated from a row
// with a genuine sent timestamp so later partial Desktop rescans do not
// reclassify it in place as a received-only collision.
func (s *Store) MarkSignalGenuineSend(messageID string) error {
	messageID = strings.TrimSpace(messageID)
	if messageID == "" {
		return nil
	}
	_, err := s.db.Exec(`INSERT OR IGNORE INTO signal_genuine_sends (message_id) VALUES (?)`, messageID)
	return err
}

// IsSignalGenuineSend reports whether messageID was durably recorded as a
// genuine sent-timestamp Signal message.
func (s *Store) IsSignalGenuineSend(messageID string) (bool, error) {
	messageID = strings.TrimSpace(messageID)
	if messageID == "" {
		return false, nil
	}
	var exists int
	err := s.db.QueryRow(`SELECT 1 FROM signal_genuine_sends WHERE message_id = ?`, messageID).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// RelocateAndReplaceSignalMessage atomically moves an existing received-only
// row from oldID to relocated.MessageID, deletes oldID (including its FTS row),
// and inserts replacement cleanly so none of the relocated row's media,
// reactions, or reply links contaminate the replacement message.
func (s *Store) RelocateAndReplaceSignalMessage(oldID string, relocated, replacement *Message) error {
	oldID = strings.TrimSpace(oldID)
	if oldID == "" || relocated == nil || replacement == nil || strings.TrimSpace(relocated.MessageID) == "" || relocated.MessageID == oldID {
		return errors.New("invalid Signal message relocation arguments")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := s.upsertMessageAndIndexTx(tx, relocated); err != nil {
		return err
	}
	if _, err := s.deleteMessages(tx, `message_id = ?`, oldID); err != nil {
		return err
	}
	if err := s.upsertMessageAndIndexTx(tx, replacement); err != nil {
		return err
	}
	return tx.Commit()
}

func addSignalEditTime(tx *sql.Tx, messageID string, editedMS int64) error {
	if editedMS <= 0 {
		return nil
	}
	var stored string
	err := tx.QueryRow(`SELECT signal_edit_times FROM messages WHERE message_id = ?`, messageID).Scan(&stored)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = tx.Exec(`UPDATE messages SET signal_edit_times = ? WHERE message_id = ?`,
		formatSignalEditTimes(append(parseSignalEditTimes(stored), editedMS)), messageID)
	return err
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
	times = slices.Clone(times)
	slices.Sort(times)
	var out strings.Builder
	out.WriteString(",")
	for _, timeMS := range slices.Backward(slices.Compact(times)) {
		out.WriteString(strconv.FormatInt(timeMS, 10) + ",")
	}
	return out.String()
}
