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
		if err := s.upsertMessageAndIndexTx(tx, m); err != nil {
			return err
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

func addSignalEditTime(tx *sql.Tx, messageID string, editedMS int64) error {
	return addSignalEditTimes(tx, messageID, []int64{editedMS})
}

func addSignalEditTimes(tx *sql.Tx, messageID string, editTimes []int64) error {
	var valid []int64
	for _, editedMS := range editTimes {
		if editedMS > 0 {
			valid = append(valid, editedMS)
		}
	}
	if len(valid) == 0 {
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
	formatted := formatSignalEditTimes(append(parseSignalEditTimes(stored), valid...))
	if formatted == stored {
		return nil
	}
	_, err = tx.Exec(`UPDATE messages SET signal_edit_times = ? WHERE message_id = ?`, formatted, messageID)
	return err
}

// UpsertArchivedSignalMessage stores a Signal message read from Signal
// Desktop's archive and merges editTimes into signal_edit_times. When the
// message is already stored with an edit, Desktop's text replaces the stored
// text only if Desktop's latest edit is newer than the latest stored edit.
// It reports whether an existing message's body or edited state changed.
func (s *Store) UpsertArchivedSignalMessage(m *Message, editTimes []int64) (bool, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()

	var latestDesktop int64
	for _, t := range editTimes {
		if t > latestDesktop {
			latestDesktop = t
		}
	}
	if latestDesktop > 0 {
		m.Edited = true
	}

	var storedBody, storedEditTimes string
	var mentionsMe, edited bool
	updated := false
	err = tx.QueryRow(`SELECT body, mentions_me, edited, signal_edit_times FROM messages WHERE message_id = ?`, m.MessageID).
		Scan(&storedBody, &mentionsMe, &edited, &storedEditTimes)
	if err == nil {
		m.MentionsMe = mentionsMe || (m.MentionsMe && !edited)
		var latestStored int64
		if times := parseSignalEditTimes(storedEditTimes); len(times) > 0 {
			latestStored = times[0]
		}
		// An edited row with no stored time has an edit of unknown age (live
		// can apply one without recording it), so it keeps its text, as on main.
		if (edited && latestStored == 0) || (latestStored > 0 && latestDesktop <= latestStored) {
			m.Body = storedBody
			m.Edited = true
		}
		updated = m.Body != storedBody || m.Edited != edited
	} else if !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}

	if err := s.upsertMessageAndIndexTx(tx, m); err != nil {
		return false, err
	}
	if err := addSignalEditTimes(tx, m.MessageID, editTimes); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return updated, nil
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
