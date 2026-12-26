package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"
)

// ReadCursor is the latest device-scoped read position for one conversation.
// LastReadMessageID may be nil for imported cursors that only approximate a
// position; M3 read-receipt submissions always provide it.
type ReadCursor struct {
	AccountID         string
	DeviceID          string
	ConversationID    string
	LastReadMessageID *string
	LastReadAtMS      int64
	SourceUpdatedAtMS *int64
	UpdatedAtMS       int64
}

// UpsertReadCursor stores a cursor, and never moves a stored one back: an older
// or equal write succeeds and changes nothing. At one time, message IDs decide,
// in the order UnreadCounts reads them, and a cursor with no message comes last,
// since it covers the whole millisecond.
func (s *Store) UpsertReadCursor(cursor ReadCursor) error {
	if err := upsertReadCursor(
		context.Background(),
		s.db,
		cursor,
	); err != nil {
		return fmt.Errorf(
			"upsert read cursor for device %q and conversation %q: %w",
			cursor.DeviceID,
			cursor.ConversationID,
			err,
		)
	}
	return nil
}

func (s *Store) upsertReadCursorTx(
	ctx context.Context,
	tx *sql.Tx,
	cursor ReadCursor,
) error {
	if err := upsertReadCursor(ctx, tx, cursor); err != nil {
		return fmt.Errorf(
			"upsert read cursor for device %q and conversation %q: %w",
			cursor.DeviceID,
			cursor.ConversationID,
			err,
		)
	}
	return nil
}

type readCursorExecer interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func upsertReadCursor(
	ctx context.Context,
	execer readCursorExecer,
	cursor ReadCursor,
) error {
	_, err := execer.ExecContext(ctx, `
		INSERT INTO read_cursors (
			account_id,
			device_id,
			conversation_id,
			last_read_message_id,
			last_read_at_ms,
			source_updated_at_ms,
			updated_at_ms
		) VALUES (?, ?, ?, ?, ?, NULL, ?)
		ON CONFLICT(device_id, conversation_id) DO UPDATE SET
			last_read_message_id = excluded.last_read_message_id,
			last_read_at_ms      = excluded.last_read_at_ms,
			updated_at_ms        = excluded.updated_at_ms
		WHERE (excluded.last_read_at_ms + (excluded.last_read_message_id IS NULL), COALESCE(excluded.last_read_message_id, ''))
		    > (read_cursors.last_read_at_ms + (read_cursors.last_read_message_id IS NULL), COALESCE(read_cursors.last_read_message_id, ''))
	`,
		cursor.AccountID,
		cursor.DeviceID,
		cursor.ConversationID,
		cursor.LastReadMessageID,
		cursor.LastReadAtMS,
		cursor.UpdatedAtMS,
	)
	if err != nil {
		return mapConstraintError(err)
	}
	return nil
}

// GetReadCursor returns the cursor for one device and conversation.
func (s *Store) GetReadCursor(deviceID, conversationID string) (ReadCursor, error) {
	var cursor ReadCursor
	err := s.db.QueryRowContext(context.Background(), `
		SELECT
			account_id,
			device_id,
			conversation_id,
			last_read_message_id,
			last_read_at_ms,
			source_updated_at_ms,
			updated_at_ms
		FROM read_cursors
		WHERE device_id = ? AND conversation_id = ?
	`, deviceID, conversationID).Scan(
		&cursor.AccountID,
		&cursor.DeviceID,
		&cursor.ConversationID,
		&cursor.LastReadMessageID,
		&cursor.LastReadAtMS,
		&cursor.SourceUpdatedAtMS,
		&cursor.UpdatedAtMS,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return ReadCursor{}, notFound("read cursor", deviceID+"/"+conversationID)
	}
	if err != nil {
		return ReadCursor{}, fmt.Errorf(
			"get read cursor for device %q and conversation %q: %w",
			deviceID,
			conversationID,
			err,
		)
	}
	return cursor, nil
}

// localDeviceOfConversation picks the device GetLocalInstallationDevice returns
// for the account of conversation c.
const localDeviceOfConversation = `(
	SELECT device_id FROM devices
	WHERE account_id = c.account_id AND kind = 'local_installation'
	ORDER BY is_current DESC, device_id
	LIMIT 1
)`

// readPoint is how far device d has read a conversation, given its cursor r. A
// message is read if its time and ID come no later. A cursor with no message ID
// covers its whole millisecond. With no cursor, reading starts when the device
// was created, or when this store was if that is later: the copy from legacy
// dates its devices to the oldest legacy message.
const readPoint = `(
	COALESCE(r.last_read_at_ms, MAX(d.created_at_ms, (SELECT created_at_ms FROM store_metadata)))
	    + (r.last_read_message_id IS NULL),
	COALESCE(r.last_read_message_id, '')
)`

// unreadCountsQuery counts the unread messages of each listed conversation: the
// incoming, undeleted ones newer than both the local device's readPoint and the
// newest message sent from this account. It walks each conversation newest first
// through messages_conversation_time_idx and stops at the readPoint or after 100
// rows of any state, so deleted rows among those 100 make the count lower. A
// sent message ends the count even when it was deleted. One whose every send is
// still waiting, canceled or refused was never sent, so it ends nothing. A
// conversation whose account has no local device gets no row.
const unreadCountsQuery = `
	SELECT c.conversation_id, (
		SELECT COUNT(*)
		FROM (
			SELECT direction, state,
			       SUM(sent) OVER (ORDER BY occurred_at_ms DESC, message_id DESC) AS sent_since
			FROM (
				SELECT m.message_id, m.occurred_at_ms, m.direction, m.state,
				       m.direction = 'outgoing' AND COALESCE((
				           SELECT MAX(o.state NOT IN ('queued', 'not_dispatched', 'canceled', 'rejected'))
				           FROM outbox AS o
				           WHERE o.local_message_id = m.message_id
				       ), 1) AS sent
				FROM messages AS m
				WHERE m.conversation_id = c.conversation_id
				  AND (m.occurred_at_ms, m.message_id) > ` + readPoint + `
				ORDER BY m.occurred_at_ms DESC, m.message_id DESC
				LIMIT 100
			)
		)
		WHERE sent_since = 0 AND direction = 'incoming' AND state <> 'deleted'
	)
	FROM conversations AS c
	JOIN devices AS d ON d.device_id = ` + localDeviceOfConversation + `
	LEFT JOIN read_cursors AS r
	  ON r.device_id = d.device_id AND r.conversation_id = c.conversation_id
	WHERE c.conversation_id IN (SELECT value FROM json_each(?))
`

// UnreadCounts returns how many unread messages each conversation has, at most
// 100. A conversation with none may be missing from the map.
func (s *Store) UnreadCounts(conversationIDs []string) (map[string]int, error) {
	ids, err := json.Marshal(conversationIDs)
	if err != nil {
		return nil, fmt.Errorf("count unread messages: %w", err)
	}
	rows, err := s.db.QueryContext(context.Background(), unreadCountsQuery, string(ids))
	if err != nil {
		return nil, fmt.Errorf("count unread messages: %w", err)
	}
	defer rows.Close()
	counts := make(map[string]int, len(conversationIDs))
	for rows.Next() {
		var conversationID string
		var count int
		if err := rows.Scan(&conversationID, &count); err != nil {
			return nil, fmt.Errorf("count unread messages: %w", err)
		}
		counts[conversationID] = count
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("count unread messages: %w", err)
	}
	return counts, nil
}

// lastIncomingQuery finds the newest incoming message of each listed
// conversation. It walks each one newest first through
// messages_conversation_time_idx and gives up after 100 rows, so a chat you only
// write to, such as your notes to yourself, isn't read whole.
const lastIncomingQuery = `
	SELECT c.value, (
		SELECT MAX(occurred_at_ms)
		FROM (
			SELECT occurred_at_ms, direction
			FROM messages
			WHERE conversation_id = c.value
			ORDER BY occurred_at_ms DESC, message_id DESC
			LIMIT 100
		)
		WHERE direction = 'incoming'
	)
	FROM json_each(?) AS c
`

// LastIncomingTimes returns when each conversation's newest incoming message was
// sent, in milliseconds. A conversation without one among its newest 100
// messages is missing from the map.
func (s *Store) LastIncomingTimes(conversationIDs []string) (map[string]int64, error) {
	ids, err := json.Marshal(conversationIDs)
	if err != nil {
		return nil, fmt.Errorf("find last incoming messages: %w", err)
	}
	rows, err := s.db.QueryContext(context.Background(), lastIncomingQuery, string(ids))
	if err != nil {
		return nil, fmt.Errorf("find last incoming messages: %w", err)
	}
	defer rows.Close()
	times := make(map[string]int64, len(conversationIDs))
	for rows.Next() {
		var conversationID string
		var at sql.NullInt64
		if err := rows.Scan(&conversationID, &at); err != nil {
			return nil, fmt.Errorf("find last incoming messages: %w", err)
		}
		if at.Valid {
			times[conversationID] = at.Int64
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("find last incoming messages: %w", err)
	}
	return times, nil
}

// AdvanceReadCursor records that a device read a conversation up to a message,
// or up to a time if the cursor names none. It changes nothing unless that is
// past the device's readPoint, so with no cursor stored, a read from before the
// device was created leaves the messages between the two out of the count.
func (s *Store) AdvanceReadCursor(ctx context.Context, cursor ReadCursor) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO read_cursors (
			account_id, device_id, conversation_id,
			last_read_message_id, last_read_at_ms, updated_at_ms
		)
		SELECT :account_id, d.device_id, :conversation_id, :message_id, :read_at_ms, :now_ms
		FROM devices AS d
		LEFT JOIN read_cursors AS r
		  ON r.device_id = d.device_id AND r.conversation_id = :conversation_id
		WHERE d.device_id = :device_id
		  AND (:read_at_ms + (:message_id IS NULL), COALESCE(:message_id, '')) > `+readPoint+`
		ON CONFLICT(device_id, conversation_id) DO UPDATE SET
			last_read_message_id = excluded.last_read_message_id,
			last_read_at_ms      = excluded.last_read_at_ms,
			updated_at_ms        = excluded.updated_at_ms
	`,
		sql.Named("account_id", cursor.AccountID),
		sql.Named("conversation_id", cursor.ConversationID),
		sql.Named("message_id", cursor.LastReadMessageID),
		sql.Named("read_at_ms", cursor.LastReadAtMS),
		sql.Named("now_ms", cursor.UpdatedAtMS),
		sql.Named("device_id", cursor.DeviceID),
	)
	if err != nil {
		return fmt.Errorf(
			"advance read cursor for device %q and conversation %q: %w",
			cursor.DeviceID, cursor.ConversationID, mapConstraintError(err),
		)
	}
	return nil
}

// MarkConversationRead marks every message in the conversation read.
func (s *Store) MarkConversationRead(conversationID string) error {
	return s.MarkConversationReadUpTo(conversationID, math.MaxInt64)
}

// MarkConversationReadUpTo advances the local device's cursor to the time of the
// newest message no later than upToMS, and so covers every message at that time.
// It names no message, since a message that a cursor names can't be repaired
// into another conversation. It writes nothing for a conversation that has no
// such message or whose account has no local device.
func (s *Store) MarkConversationReadUpTo(conversationID string, upToMS int64) error {
	ctx := context.Background()
	cursor := ReadCursor{ConversationID: conversationID, UpdatedAtMS: time.Now().UnixMilli()}
	err := s.db.QueryRowContext(ctx, `
		SELECT c.account_id, d.device_id, m.occurred_at_ms
		FROM conversations AS c
		JOIN devices AS d ON d.device_id = `+localDeviceOfConversation+`
		JOIN messages AS m ON m.conversation_id = c.conversation_id
		WHERE c.conversation_id = ? AND m.occurred_at_ms <= ?
		ORDER BY m.occurred_at_ms DESC
		LIMIT 1
	`, conversationID, upToMS).Scan(&cursor.AccountID, &cursor.DeviceID, &cursor.LastReadAtMS)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("mark conversation %q read: %w", conversationID, err)
	}
	return s.AdvanceReadCursor(ctx, cursor)
}
