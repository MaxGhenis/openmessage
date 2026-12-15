package db

import (
	"database/sql"
	"errors"
	"slices"
	"strconv"
	"strings"
)

// A Signal edit names the message it changes by a time. That is when the
// message was sent or, for a message that was edited before, when that earlier
// edit was made. A reaction to an edited message names it the same way. So each
// message keeps the times of its edits in signal_edit_times, latest first, with
// a comma before and after each one.

const signalMessagesNamedByQuery = `
	SELECT ` + messageColumns + `
	FROM messages
	WHERE (conversation_id = ? AND timestamp_ms = ?)
		OR (conversation_id = ? AND signal_edit_times != '' AND instr(signal_edit_times, ?) > 0)
		OR (conversation_id = ? AND message_id = ?)
	ORDER BY message_id ASC`

// SignalMessagesNamedBy returns the messages in a conversation that were sent
// or edited at exactly timeMS. A send whose row has a later time, when it was
// confirmed, still has the time it was sent in its ID.
func (s *Store) SignalMessagesNamedBy(conversationID string, timeMS int64) ([]*Message, error) {
	rows, err := s.db.Query(signalMessagesNamedByQuery,
		conversationID, timeMS, conversationID, formatSignalEditTimes([]int64{timeMS}),
		conversationID, "signal:"+strconv.FormatInt(timeMS, 10))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanMessages(rows)
}

// SignalQuotedMessageID returns the ID of the message that a reply quotes: the
// one that author sent or edited at timeMS. It returns "" if that isn't stored.
// A message you sent can be stored without a sender, so yours also counts.
func (s *Store) SignalQuotedMessageID(conversationID, author string, timeMS int64) (string, error) {
	messages, err := s.SignalMessagesNamedBy(conversationID, timeMS)
	if err != nil {
		return "", err
	}
	mine := ""
	for _, m := range messages {
		if author != "" && strings.EqualFold(strings.TrimSpace(m.SenderNumber), author) {
			return m.MessageID, nil
		}
		if m.IsFromMe && mine == "" {
			mine = m.MessageID
		}
	}
	return mine, nil
}

// UpsertSignalMessage stores m, which shows the latest of the edits made at
// editTimes. If the stored message has a later edit, it keeps its content and
// only remembers the times, because Signal can deliver an edit late or twice.
func (s *Store) UpsertSignalMessage(m *Message, editTimes ...int64) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	latest, err := isLatestSignalEdit(tx, m.MessageID, editTimes)
	if err != nil {
		return err
	}
	if latest {
		if err := s.upsertMessageAndIndexTx(tx, m); err != nil {
			return err
		}
	}
	if err := addSignalEditTimes(tx, m.MessageID, editTimes); err != nil {
		return err
	}
	return tx.Commit()
}

// SignalEditTimes returns the times of a message's edits, latest first.
func (s *Store) SignalEditTimes(messageID string) ([]int64, error) {
	return signalEditTimes(s.db, messageID)
}

func signalEditTimes(q interface {
	QueryRow(string, ...any) *sql.Row
}, messageID string) ([]int64, error) {
	var stored string
	err := q.QueryRow(`SELECT signal_edit_times FROM messages WHERE message_id = ?`, messageID).Scan(&stored)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	var times []int64
	for _, field := range strings.Split(stored, ",") {
		if timeMS, err := strconv.ParseInt(field, 10, 64); err == nil {
			times = append(times, timeMS)
		}
	}
	return times, nil
}

// isLatestSignalEdit reports whether content that shows the edits made at
// editTimes may replace what the store has. Content without edits always may,
// and the upsert keeps an edited body from going back to the original.
func isLatestSignalEdit(tx *sql.Tx, messageID string, editTimes []int64) (bool, error) {
	stored, err := signalEditTimes(tx, messageID)
	if err != nil || len(stored) == 0 || len(editTimes) == 0 {
		return err == nil, err
	}
	return slices.Max(editTimes) > slices.Max(stored), nil
}

func addSignalEditTimes(tx *sql.Tx, messageID string, editTimes []int64) error {
	editTimes = slices.DeleteFunc(editTimes, func(timeMS int64) bool { return timeMS <= 0 })
	if len(editTimes) == 0 {
		return nil
	}
	stored, err := signalEditTimes(tx, messageID)
	if err != nil {
		return err
	}
	_, err = tx.Exec(`UPDATE messages SET signal_edit_times = ? WHERE message_id = ?`,
		formatSignalEditTimes(append(stored, editTimes...)), messageID)
	return err
}

func formatSignalEditTimes(times []int64) string {
	slices.Sort(times)
	var out strings.Builder
	out.WriteString(",")
	for _, timeMS := range slices.Backward(slices.Compact(times)) {
		out.WriteString(strconv.FormatInt(timeMS, 10) + ",")
	}
	return out.String()
}
