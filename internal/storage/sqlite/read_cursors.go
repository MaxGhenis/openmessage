package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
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
	LastReadRowID     int64
	ClampedMessageIDs []string
	SourceUpdatedAtMS *int64
	UpdatedAtMS       int64
}

// UpsertReadCursor advances a cursor monotonically by read time. An older
// write succeeds without changing the stored cursor; an equal time replaces
// the message position and update timestamp. Any clamped message IDs are
// preserved across out-of-order updates and pruned once LastReadRowID reaches them.
func (s *Store) UpsertReadCursor(cursor ReadCursor) error {
	tx, err := s.db.BeginTx(context.Background(), nil)
	if err != nil {
		return fmt.Errorf(
			"upsert read cursor for device %q and conversation %q: %w",
			cursor.DeviceID,
			cursor.ConversationID,
			err,
		)
	}
	defer func() { _ = tx.Rollback() }()
	if err := upsertReadCursor(
		context.Background(),
		tx,
		cursor,
	); err != nil {
		return fmt.Errorf(
			"upsert read cursor for device %q and conversation %q: %w",
			cursor.DeviceID,
			cursor.ConversationID,
			err,
		)
	}
	if err := tx.Commit(); err != nil {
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

const readCursorColumns = `
	account_id,
	device_id,
	conversation_id,
	last_read_message_id,
	last_read_at_ms,
	last_read_rowid,
	clamped_message_ids_json,
	source_updated_at_ms,
	updated_at_ms
`

func normalizeClampedMessageIDs(existing, added []string) []string {
	if len(existing) == 0 && len(added) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(existing)+len(added))
	merged := make([]string, 0, len(existing)+len(added))
	for _, group := range [][]string{existing, added} {
		for _, id := range group {
			trimmed := strings.TrimSpace(id)
			if trimmed == "" {
				continue
			}
			if _, ok := seen[trimmed]; ok {
				continue
			}
			seen[trimmed] = struct{}{}
			merged = append(merged, trimmed)
		}
	}
	return merged
}

func decodeClampedMessageIDs(raw string) ([]string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "[]" || trimmed == "null" {
		return nil, nil
	}
	var decoded []string
	if err := json.Unmarshal([]byte(trimmed), &decoded); err != nil {
		return nil, fmt.Errorf("decode clamped message ids: %w", err)
	}
	return normalizeClampedMessageIDs(nil, decoded), nil
}

func encodeClampedMessageIDs(ids []string) (string, error) {
	if len(ids) == 0 {
		return "[]", nil
	}
	encoded, err := json.Marshal(ids)
	if err != nil {
		return "", fmt.Errorf("encode clamped message ids: %w", err)
	}
	return string(encoded), nil
}

func pruneClampedMessageIDs(
	ctx context.Context,
	tx *sql.Tx,
	conversationID string,
	ids []string,
	coveredRowID int64,
) ([]string, error) {
	if len(ids) == 0 || coveredRowID <= 0 {
		return ids, nil
	}
	covered := make(map[string]struct{})
	const chunkSize = 500
	for start := 0; start < len(ids); start += chunkSize {
		end := min(start+chunkSize, len(ids))
		chunk := ids[start:end]
		placeholders := strings.Repeat("?,", len(chunk)-1) + "?"
		args := make([]any, 0, 2+len(chunk))
		args = append(args, conversationID, coveredRowID)
		for _, id := range chunk {
			args = append(args, id)
		}
		rows, err := tx.QueryContext(ctx, `
			SELECT message_id
			FROM messages
			WHERE conversation_id = ?
			  AND `+messageSeqExpr+` <= ?
			  AND message_id IN (`+placeholders+`)
		`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var coveredID string
			if scanErr := rows.Scan(&coveredID); scanErr != nil {
				_ = rows.Close()
				return nil, scanErr
			}
			covered[coveredID] = struct{}{}
		}
		if rowsErr := rows.Err(); rowsErr != nil {
			_ = rows.Close()
			return nil, rowsErr
		}
		if closeErr := rows.Close(); closeErr != nil {
			return nil, closeErr
		}
	}
	if len(covered) == 0 {
		return ids, nil
	}
	kept := make([]string, 0, len(ids))
	for _, id := range ids {
		if _, ok := covered[id]; !ok {
			kept = append(kept, id)
		}
	}
	return kept, nil
}

func upsertReadCursor(
	ctx context.Context,
	tx *sql.Tx,
	cursor ReadCursor,
) error {
	if ctx == nil {
		ctx = context.Background()
	}
	var (
		existingRowID       int64
		existingClampedJSON sql.NullString
	)
	if err := tx.QueryRowContext(ctx, `
		SELECT last_read_rowid, clamped_message_ids_json
		FROM read_cursors
		WHERE device_id = ? AND conversation_id = ?
	`, cursor.DeviceID, cursor.ConversationID).Scan(&existingRowID, &existingClampedJSON); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return mapConstraintError(err)
	}
	existingClamped, err := decodeClampedMessageIDs(existingClampedJSON.String)
	if err != nil {
		return err
	}
	mergedClamped := normalizeClampedMessageIDs(existingClamped, cursor.ClampedMessageIDs)
	finalRowID := max(existingRowID, cursor.LastReadRowID)
	mergedClamped, err = pruneClampedMessageIDs(ctx, tx, cursor.ConversationID, mergedClamped, finalRowID)
	if err != nil {
		return mapConstraintError(err)
	}
	clampedJSON, err := encodeClampedMessageIDs(mergedClamped)
	if err != nil {
		return err
	}

	_, err = tx.ExecContext(ctx, `
		INSERT INTO read_cursors (
			account_id,
			device_id,
			conversation_id,
			last_read_message_id,
			last_read_at_ms,
			last_read_rowid,
			clamped_message_ids_json,
			source_updated_at_ms,
			updated_at_ms
		) VALUES (?, ?, ?, ?, ?, ?, ?, NULL, ?)
		ON CONFLICT(device_id, conversation_id) DO UPDATE SET
			last_read_message_id = CASE
				WHEN excluded.last_read_at_ms > read_cursors.last_read_at_ms THEN excluded.last_read_message_id
				WHEN excluded.last_read_at_ms = read_cursors.last_read_at_ms
				 AND (excluded.last_read_message_id IS NOT NULL OR read_cursors.last_read_message_id IS NULL)
				THEN excluded.last_read_message_id
				ELSE read_cursors.last_read_message_id
			END,
			last_read_at_ms = MAX(read_cursors.last_read_at_ms, excluded.last_read_at_ms),
			last_read_rowid = MAX(read_cursors.last_read_rowid, excluded.last_read_rowid),
			clamped_message_ids_json = excluded.clamped_message_ids_json,
			updated_at_ms = CASE
				WHEN excluded.last_read_at_ms >= read_cursors.last_read_at_ms
				  OR excluded.last_read_rowid > read_cursors.last_read_rowid
				  OR excluded.clamped_message_ids_json != read_cursors.clamped_message_ids_json
				THEN MAX(read_cursors.updated_at_ms, excluded.updated_at_ms)
				ELSE read_cursors.updated_at_ms
			END
		WHERE excluded.last_read_at_ms >= read_cursors.last_read_at_ms
		   OR excluded.last_read_rowid > read_cursors.last_read_rowid
		   OR excluded.clamped_message_ids_json != read_cursors.clamped_message_ids_json
	`,
		cursor.AccountID,
		cursor.DeviceID,
		cursor.ConversationID,
		cursor.LastReadMessageID,
		cursor.LastReadAtMS,
		cursor.LastReadRowID,
		clampedJSON,
		cursor.UpdatedAtMS,
	)
	if err != nil {
		return mapConstraintError(err)
	}
	return nil
}

func scanReadCursor(row interface{ Scan(...any) error }) (ReadCursor, error) {
	var (
		cursor      ReadCursor
		clampedJSON sql.NullString
	)
	if err := row.Scan(
		&cursor.AccountID,
		&cursor.DeviceID,
		&cursor.ConversationID,
		&cursor.LastReadMessageID,
		&cursor.LastReadAtMS,
		&cursor.LastReadRowID,
		&clampedJSON,
		&cursor.SourceUpdatedAtMS,
		&cursor.UpdatedAtMS,
	); err != nil {
		return ReadCursor{}, err
	}
	clampedIDs, err := decodeClampedMessageIDs(clampedJSON.String)
	if err != nil {
		return ReadCursor{}, err
	}
	cursor.ClampedMessageIDs = clampedIDs
	return cursor, nil
}

// GetReadCursor returns the cursor for one device and conversation.
func (s *Store) GetReadCursor(deviceID, conversationID string) (ReadCursor, error) {
	cursor, err := scanReadCursor(s.db.QueryRowContext(context.Background(), `
		SELECT `+readCursorColumns+`
		FROM read_cursors
		WHERE device_id = ? AND conversation_id = ?
	`, deviceID, conversationID))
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

// GetLatestReadCursorForConversation returns the most advanced read cursor
// recorded for conversationID across any device.
func (s *Store) GetLatestReadCursorForConversation(ctx context.Context, conversationID string) (ReadCursor, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	cursor, err := scanReadCursor(s.db.QueryRowContext(ctx, `
		SELECT `+readCursorColumns+`
		FROM read_cursors
		WHERE conversation_id = ?
		ORDER BY last_read_at_ms DESC, last_read_rowid DESC, updated_at_ms DESC
		LIMIT 1
	`, conversationID))
	if errors.Is(err, sql.ErrNoRows) {
		return ReadCursor{}, notFound("read cursor", conversationID)
	}
	if err != nil {
		return ReadCursor{}, fmt.Errorf("get latest read cursor for conversation %q: %w", conversationID, err)
	}
	return cursor, nil
}

// GetReadReceiptPauseGeneration returns the current outbound read-receipt
// pause generation stored on s.
func (s *Store) GetReadReceiptPauseGeneration(ctx context.Context) (int64, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	return getReadReceiptPauseGenerationTx(ctx, s.db)
}
