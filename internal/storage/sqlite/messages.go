package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// MessageDirection is the persisted direction of a normalized message.
type MessageDirection string

const (
	MessageDirectionIncoming MessageDirection = "incoming"
	MessageDirectionOutgoing MessageDirection = "outgoing"
)

// MessageState is the current normalized state of a message.
type MessageState string

const (
	MessageStateActive  MessageState = "active"
	MessageStateEdited  MessageState = "edited"
	MessageStateDeleted MessageState = "deleted"

	// messageSeqExpr derives a monotonic per-message sequence without extra
	// write/index overhead on normal inserts; scaling rowid by 1024 provides
	// sub-slot headroom so delete-gated inserts stop triggering once rowid advances.
	messageSeqExpr = "(CASE WHEN ingest_seq > 0 THEN ingest_seq ELSE (rowid << 10) END)"
)

// InboxRecord is one durable, undecoded transport frame. ReceivedAtMS and
// ProcessedAtMS are populated on reads; AppendInbox stamps ReceivedAtMS with
// the repository's injected clock and always stores ProcessedAtMS as NULL.
type InboxRecord struct {
	InboxID       string
	AccountID     string
	Generation    int64
	DedupeKey     string
	Codec         string
	CodecVersion  int64
	ReceivedAtMS  int64
	Payload       []byte
	ProcessedAtMS *int64
}

// Message is one normalized projected message. CreatedAtMS and UpdatedAtMS are
// populated on reads; ProjectMessage stamps them with the injected clock.
type Message struct {
	MessageID        string
	ConversationID   string
	AccountID        string
	RemoteMessageID  string
	SenderIdentityID *string
	Direction        MessageDirection
	Body             string
	ReplyToRemoteID  *string
	LegacySendStatus *string
	State            MessageState
	FromHistorySync  bool
	OccurredAtMS     int64
	CreatedAtMS      int64
	UpdatedAtMS      int64
}

// SearchQuery narrows a bounded message-body LIKE query. Zero values leave a
// field unconstrained, and a non-positive Limit uses the legacy default of 20.
// SenderCanonicalValue corresponds to db.SearchFilter.Phone at the read seam.
type SearchQuery struct {
	AccountID            string
	ConversationID       string
	SenderCanonicalValue string
	SinceMS              int64
	UntilMS              int64
	Limit                int
}

// MessageProjection describes a normalized message and its attachments.
// ProjectMessage requires InboxID to identify the durable frame from which the
// message was decoded; ImportMessage ignores InboxID for historical imports.
type MessageProjection struct {
	InboxID     string
	Message     Message
	Attachments []MessageAttachment
}

// MessageRepository owns durable inbox ingestion and normalized projection.
type MessageRepository struct {
	store *Store
	now   func() time.Time
}

// NewMessageRepository creates an inbox/message repository. now is required so
// all storage-owned timestamps are deterministic in tests.
func NewMessageRepository(
	store *Store,
	now func() time.Time,
) (*MessageRepository, error) {
	if store == nil || store.db == nil {
		return nil, fmt.Errorf("create message repository: store is nil")
	}
	if now == nil {
		return nil, fmt.Errorf("create message repository: now function is nil")
	}
	return &MessageRepository{store: store, now: now}, nil
}

// AppendInbox commits a raw transport frame before decoding. A nonempty
// account-scoped dedupe key returns the original inbox ID without changing the
// stored frame.
func (r *MessageRepository) AppendInbox(
	ctx context.Context,
	record InboxRecord,
) (string, error) {
	receivedAtMS, err := r.nowMS("append inbox")
	if err != nil {
		return "", err
	}

	result, err := r.store.db.ExecContext(ctx, `
		INSERT INTO inbox (
			inbox_id,
			account_id,
			generation,
			dedupe_key,
			codec,
			codec_version,
			received_at_ms,
			payload
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(account_id, dedupe_key) WHERE dedupe_key <> '' DO NOTHING
	`,
		record.InboxID,
		record.AccountID,
		record.Generation,
		record.DedupeKey,
		record.Codec,
		record.CodecVersion,
		receivedAtMS,
		record.Payload,
	)
	if err != nil {
		return "", invalidInboxConstraintError(err, record.InboxID)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return "", fmt.Errorf("append inbox %q: read rows affected: %w", record.InboxID, err)
	}
	if affected == 1 {
		return record.InboxID, nil
	}
	if affected != 0 || record.DedupeKey == "" {
		return "", fmt.Errorf(
			"append inbox %q: unexpected rows affected: %d",
			record.InboxID,
			affected,
		)
	}

	var existingID string
	if err := r.store.db.QueryRowContext(ctx, `
		SELECT inbox_id
		FROM inbox
		WHERE account_id = ? AND dedupe_key = ?
	`, record.AccountID, record.DedupeKey).Scan(&existingID); err != nil {
		return "", fmt.Errorf(
			"append inbox %q: read existing deduplicated row: %w",
			record.InboxID,
			err,
		)
	}
	return existingID, nil
}

// Unprocessed returns durable frames in receipt order. Multiple workers may
// observe the same row; ProjectMessage provides the idempotent serialization
// boundary.
func (r *MessageRepository) Unprocessed(ctx context.Context) ([]InboxRecord, error) {
	rows, err := r.store.db.QueryContext(ctx, `
		SELECT `+inboxColumns+`
		FROM inbox
		WHERE processed_at_ms IS NULL
		ORDER BY received_at_ms, inbox_id
	`)
	if err != nil {
		return nil, fmt.Errorf("list unprocessed inbox records: %w", err)
	}
	records, err := collectRows(rows, scanInboxRecord)
	if err != nil {
		return nil, fmt.Errorf("list unprocessed inbox records: %w", err)
	}
	return records, nil
}

// MarkInboxProcessed removes a durable frame from the worker's unprocessed
// queue without deleting its payload. Repeated calls, including calls for a
// row that is already processed or does not exist for the account, succeed.
func (r *MessageRepository) MarkInboxProcessed(
	ctx context.Context,
	inboxID string,
	accountID string,
) error {
	nowMS, err := r.nowMS("mark inbox processed")
	if err != nil {
		return err
	}
	return markInboxProcessed(ctx, r.store.db, inboxID, accountID, nowMS)
}

type inboxProcessExecer interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func markInboxProcessed(
	ctx context.Context,
	execer inboxProcessExecer,
	inboxID string,
	accountID string,
	processedAtMS int64,
) error {
	_, err := execer.ExecContext(ctx, `
		UPDATE inbox
		SET processed_at_ms = ?
		WHERE inbox_id = ? AND account_id = ? AND processed_at_ms IS NULL
	`, processedAtMS, inboxID, accountID)
	if err == nil {
		return nil
	}
	if isSQLiteConstraint(err) {
		return fmt.Errorf(
			"mark inbox %q for account %q processed: %w: %w",
			inboxID,
			accountID,
			ErrInvalidInboxRecord,
			mapConstraintError(err),
		)
	}
	return fmt.Errorf(
		"mark inbox %q for account %q processed: %w",
		inboxID,
		accountID,
		err,
	)
}

// GetMessage returns the normalized message with messageID.
func (r *MessageRepository) GetMessage(
	ctx context.Context,
	messageID string,
) (Message, error) {
	message, err := scanMessage(r.store.db.QueryRowContext(ctx, `
		SELECT `+messageColumns+`
		FROM messages
		WHERE message_id = ?
	`, messageID))
	if errors.Is(err, sql.ErrNoRows) {
		return Message{}, notFound("message", messageID)
	}
	if err != nil {
		return Message{}, fmt.Errorf("get message %q: %w", messageID, err)
	}
	return message, nil
}

// GetMessageByRemote returns the normalized message selected by the same
// account-scoped natural key used by ProjectMessage. This is useful to recover
// the effective local message ID after a projection collides with a row that
// was already stored for the same remote message.
func (r *MessageRepository) GetMessageByRemote(
	ctx context.Context,
	accountID string,
	conversationID string,
	remoteMessageID string,
) (Message, error) {
	message, err := scanMessage(r.store.db.QueryRowContext(ctx, `
		SELECT `+messageColumns+`
		FROM messages
		WHERE account_id = ?
		  AND conversation_id = ?
		  AND remote_message_id = ?
	`, accountID, conversationID, remoteMessageID))
	if errors.Is(err, sql.ErrNoRows) {
		return Message{}, fmt.Errorf(
			"message for account %q, conversation %q, and remote ID %q: %w",
			accountID,
			conversationID,
			remoteMessageID,
			ErrNotFound,
		)
	}
	if err != nil {
		return Message{}, fmt.Errorf(
			"get message for account %q, conversation %q, and remote ID %q: %w",
			accountID,
			conversationID,
			remoteMessageID,
			err,
		)
	}
	return message, nil
}

// Keyset pages compare (occurred_at_ms, message_id) as one row value, which
// SQLite turns into a range on messages_conversation_time_idx and so reads only
// the page. The equivalent OR form,
// occurred_at_ms < ? OR (occurred_at_ms = ? AND message_id < ?), bounds only
// conversation_id: each page then walks every row between the conversation's
// newest message and the cursor, and walking a whole thread is quadratic.
// Both columns are NOT NULL, so the two forms select the same rows.
const (
	messagesBeforeCursorQuery = `
		SELECT ` + messageColumns + `
		FROM messages
		WHERE conversation_id = ?
		  AND (occurred_at_ms, message_id) < (?, ?)
		ORDER BY occurred_at_ms DESC, message_id DESC
		LIMIT ?
	`
	messagesAfterCursorQuery = `
		SELECT ` + messageColumns + `
		FROM messages
		WHERE conversation_id = ?
		  AND (occurred_at_ms, message_id) > (?, ?)
		ORDER BY occurred_at_ms ASC, message_id ASC
		LIMIT ?
	`
)

// ListMessagesByConversation returns a newest-first page. beforeMS == 0
// selects the latest page; otherwise beforeID is the deterministic tie cursor.
func (r *MessageRepository) ListMessagesByConversation(
	ctx context.Context,
	conversationID string,
	beforeMS int64,
	beforeID string,
	limit int,
) ([]Message, error) {
	return r.ListMessagesByConversationBounded(ctx, conversationID, beforeMS, beforeID, 0, limit)
}

// ListMessagesByConversationBounded returns a newest-first page constrained
// to messages with monotonic ingest_seq <= maxSeq when maxSeq > 0.
func (r *MessageRepository) ListMessagesByConversationBounded(
	ctx context.Context,
	conversationID string,
	beforeMS int64,
	beforeID string,
	maxSeq int64,
	limit int,
) ([]Message, error) {
	if limit <= 0 {
		return []Message{}, nil
	}
	var query string
	var args []any
	switch {
	case beforeMS > 0 && beforeID != "" && maxSeq > 0:
		query = `
			SELECT ` + messageColumns + `
			FROM messages
			WHERE conversation_id = ?
			  AND ` + messageSeqExpr + ` <= ?
			  AND (occurred_at_ms, message_id) < (?, ?)
			ORDER BY occurred_at_ms DESC, message_id DESC
			LIMIT ?
		`
		args = []any{conversationID, maxSeq, beforeMS, beforeID, limit}
	case beforeMS > 0 && beforeID != "":
		query = messagesBeforeCursorQuery
		args = []any{conversationID, beforeMS, beforeID, limit}
	case beforeMS > 0 && maxSeq > 0:
		query = `
			SELECT ` + messageColumns + `
			FROM messages
			WHERE conversation_id = ? AND ` + messageSeqExpr + ` <= ? AND occurred_at_ms < ?
			ORDER BY occurred_at_ms DESC, message_id DESC
			LIMIT ?
		`
		args = []any{conversationID, maxSeq, beforeMS, limit}
	case beforeMS > 0:
		query = `
			SELECT ` + messageColumns + `
			FROM messages
			WHERE conversation_id = ? AND occurred_at_ms < ?
			ORDER BY occurred_at_ms DESC, message_id DESC
			LIMIT ?
		`
		args = []any{conversationID, beforeMS, limit}
	case maxSeq > 0:
		query = `
			SELECT ` + messageColumns + `
			FROM messages
			WHERE conversation_id = ? AND ` + messageSeqExpr + ` <= ?
			ORDER BY occurred_at_ms DESC, message_id DESC
			LIMIT ?
		`
		args = []any{conversationID, maxSeq, limit}
	default:
		query = `
			SELECT ` + messageColumns + `
			FROM messages
			WHERE conversation_id = ?
			ORDER BY occurred_at_ms DESC, message_id DESC
			LIMIT ?
		`
		args = []any{conversationID, limit}
	}
	rows, err := r.store.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list messages for conversation %q: %w", conversationID, err)
	}
	messages, err := collectRows(rows, scanMessage)
	if err != nil {
		return nil, fmt.Errorf("list messages for conversation %q: %w", conversationID, err)
	}
	return messages, nil
}

// MessageWithRowID pairs a normalized message with its SQLite rowid.
type MessageWithRowID struct {
	Message
	RowID int64
}

// SignalTimestampMatch holds an incoming Signal message matching a sent
// timestamp along with its conversation remote ID and sender identity strings.
type SignalTimestampMatch struct {
	Message
	RemoteConversationID string
	SenderRaw            string
	SenderCanonical      string
}

// ListMessagesByConversationWithRowIDSince returns an oldest-first page of
// messages in conversationID ordered by (occurred_at_ms ASC, ingest_seq ASC).
func (r *MessageRepository) ListMessagesByConversationWithRowIDSince(
	ctx context.Context,
	conversationID string,
	sinceMS int64,
	afterRowID int64,
	limit int,
) ([]MessageWithRowID, error) {
	return r.ListMessagesByConversationWithRowIDSinceBounded(ctx, conversationID, sinceMS, afterRowID, 0, limit)
}

// ListMessagesByConversationWithRowIDSinceBounded returns an oldest-first page
// of messages in conversationID bounded to ingest_seq <= maxSeq when maxSeq > 0.
func (r *MessageRepository) ListMessagesByConversationWithRowIDSinceBounded(
	ctx context.Context,
	conversationID string,
	sinceMS int64,
	afterSeq int64,
	maxSeq int64,
	limit int,
) ([]MessageWithRowID, error) {
	if limit <= 0 {
		return []MessageWithRowID{}, nil
	}
	var query string
	var args []any
	switch {
	case afterSeq > 0 && maxSeq > 0:
		query = `
			SELECT ` + messageSeqExpr + `, ` + messageColumns + `
			FROM messages
			WHERE conversation_id = ?
			  AND ` + messageSeqExpr + ` <= ?
			  AND (occurred_at_ms > ? OR (occurred_at_ms = ? AND ` + messageSeqExpr + ` > ?))
			ORDER BY occurred_at_ms ASC, ` + messageSeqExpr + ` ASC
			LIMIT ?
		`
		args = []any{conversationID, maxSeq, sinceMS, sinceMS, afterSeq, limit}
	case afterSeq > 0:
		query = `
			SELECT ` + messageSeqExpr + `, ` + messageColumns + `
			FROM messages
			WHERE conversation_id = ?
			  AND (occurred_at_ms > ? OR (occurred_at_ms = ? AND ` + messageSeqExpr + ` > ?))
			ORDER BY occurred_at_ms ASC, ` + messageSeqExpr + ` ASC
			LIMIT ?
		`
		args = []any{conversationID, sinceMS, sinceMS, afterSeq, limit}
	case maxSeq > 0:
		query = `
			SELECT ` + messageSeqExpr + `, ` + messageColumns + `
			FROM messages
			WHERE conversation_id = ? AND ` + messageSeqExpr + ` <= ? AND occurred_at_ms >= ?
			ORDER BY occurred_at_ms ASC, ` + messageSeqExpr + ` ASC
			LIMIT ?
		`
		args = []any{conversationID, maxSeq, sinceMS, limit}
	default:
		query = `
			SELECT ` + messageSeqExpr + `, ` + messageColumns + `
			FROM messages
			WHERE conversation_id = ? AND occurred_at_ms >= ?
			ORDER BY occurred_at_ms ASC, ` + messageSeqExpr + ` ASC
			LIMIT ?
		`
		args = []any{conversationID, sinceMS, limit}
	}
	rows, err := r.store.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list messages with rowid since %d for conversation %q: %w", sinceMS, conversationID, err)
	}
	return collectRows(rows, func(row rowScanner) (MessageWithRowID, error) {
		var entry MessageWithRowID
		var fromHistorySync int64
		scanArgs := append([]any{&entry.RowID}, scanMessageFields(&entry.Message, &fromHistorySync)...)
		err := row.Scan(scanArgs...)
		entry.FromHistorySync = fromHistorySync != 0
		return entry, err
	})
}

// GetIncomingSignalMessagesAtTimestamp returns incoming messages for accountID
// matching occurredAtMS along with their conversation remote ID and sender.
func (r *MessageRepository) GetIncomingSignalMessagesAtTimestamp(
	ctx context.Context,
	accountID string,
	occurredAtMS int64,
) ([]SignalTimestampMatch, error) {
	if strings.TrimSpace(accountID) == "" || occurredAtMS <= 0 {
		return nil, nil
	}
	rows, err := r.store.db.QueryContext(ctx, `
		SELECT `+prefixedMessageColumns("m")+`,
		       c.remote_conversation_id,
		       COALESCE(i.raw_value, ''),
		       COALESCE(i.canonical_value, '')
		FROM messages m
		JOIN conversations c ON c.account_id = m.account_id AND c.conversation_id = m.conversation_id
		LEFT JOIN identities i ON i.account_id = m.account_id AND i.identity_id = m.sender_identity_id
		WHERE m.account_id = ? AND m.direction = 'incoming' AND m.occurred_at_ms = ?
		ORDER BY m.rowid ASC
	`, accountID, occurredAtMS)
	if err != nil {
		return nil, fmt.Errorf("query Signal messages at %d for account %q: %w", occurredAtMS, accountID, err)
	}
	return collectRows(rows, func(row rowScanner) (SignalTimestampMatch, error) {
		var match SignalTimestampMatch
		var fromHistorySync int64
		scanArgs := append(
			scanMessageFields(&match.Message, &fromHistorySync),
			&match.RemoteConversationID,
			&match.SenderRaw,
			&match.SenderCanonical,
		)
		err := row.Scan(scanArgs...)
		match.FromHistorySync = fromHistorySync != 0
		return match, err
	})
}

// GetMessageRowIDs returns SQLite insertion rowids for the requested message IDs.
func (r *MessageRepository) GetMessageRowIDs(
	ctx context.Context,
	messageIDs []string,
) (map[string]int64, error) {
	result := make(map[string]int64, len(messageIDs))
	if len(messageIDs) == 0 {
		return result, nil
	}
	placeholders := make([]string, 0, len(messageIDs))
	args := make([]any, 0, len(messageIDs))
	seen := make(map[string]struct{}, len(messageIDs))
	for _, id := range messageIDs {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		placeholders = append(placeholders, "?")
		args = append(args, id)
	}
	if len(args) == 0 {
		return result, nil
	}
	query := `SELECT message_id, ` + messageSeqExpr + ` FROM messages WHERE message_id IN (` + strings.Join(placeholders, ",") + `)`
	rows, err := r.store.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("get message rowids: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var rowID int64
		if err := rows.Scan(&id, &rowID); err != nil {
			return nil, fmt.Errorf("scan message rowid: %w", err)
		}
		result[id] = rowID
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate message rowids: %w", err)
	}
	return result, nil
}

// GetMaxMessageRowID returns the highest SQLite insertion rowid in
// conversationID, or 0 when the conversation has no messages.
func (r *MessageRepository) GetMaxMessageRowID(
	ctx context.Context,
	conversationID string,
) (int64, error) {
	if strings.TrimSpace(conversationID) == "" {
		return 0, nil
	}
	var maxRowID sql.NullInt64
	if err := r.store.db.QueryRowContext(
		ctx,
		`SELECT MAX(`+messageSeqExpr+`) FROM messages WHERE conversation_id = ?`,
		conversationID,
	).Scan(&maxRowID); err != nil {
		return 0, fmt.Errorf("get max message rowid for conversation %q: %w", conversationID, err)
	}
	if !maxRowID.Valid {
		return 0, nil
	}
	return maxRowID.Int64, nil
}

// GetMinLiveIncomingSeq returns the minimum monotonic ingest_seq and minimum
// occurred_at_ms across non-history incoming messages in conversationID with
// monotonic seq > afterSeq.
func (r *MessageRepository) GetMinLiveIncomingSeq(
	ctx context.Context,
	conversationID string,
	afterSeq int64,
) (minSeq int64, occurredAtMS int64, found bool, err error) {
	if strings.TrimSpace(conversationID) == "" {
		return 0, 0, false, nil
	}
	var nullMinSeq, nullMinAt sql.NullInt64
	err = r.store.db.QueryRowContext(ctx, `
		SELECT MIN(`+messageSeqExpr+`), MIN(occurred_at_ms)
		FROM messages
		WHERE conversation_id = ?
		  AND direction = 'incoming'
		  AND from_history_sync = 0
		  AND occurred_at_ms > 0
		  AND `+messageSeqExpr+` > ?
	`, conversationID, afterSeq).Scan(&nullMinSeq, &nullMinAt)
	if err != nil {
		return 0, 0, false, fmt.Errorf("get min live incoming seq for conversation %q: %w", conversationID, err)
	}
	if !nullMinSeq.Valid || !nullMinAt.Valid {
		return 0, 0, false, nil
	}
	return nullMinSeq.Int64, nullMinAt.Int64, true, nil
}

// GetMinUncoveredLiveIncomingSeq returns the minimum monotonic ingest_seq of any
// non-history incoming message in conversationID with monotonic seq > afterSeq
// that is either strictly newer than afterOccurredAtMS or (when coveredMessageIDs
// is non-empty) at afterOccurredAtMS with a message_id outside coveredMessageIDs.
func (r *MessageRepository) GetMinUncoveredLiveIncomingSeq(
	ctx context.Context,
	conversationID string,
	afterSeq int64,
	afterOccurredAtMS int64,
	coveredMessageIDs ...string,
) (minSeq int64, found bool, err error) {
	if strings.TrimSpace(conversationID) == "" {
		return 0, false, nil
	}
	covered := normalizeUniqueNonEmptyStrings(coveredMessageIDs)
	if len(covered) == 0 {
		var nullMinSeq sql.NullInt64
		err = r.store.db.QueryRowContext(ctx, `
			SELECT MIN(`+messageSeqExpr+`)
			FROM messages
			WHERE conversation_id = ?
			  AND direction = 'incoming'
			  AND from_history_sync = 0
			  AND occurred_at_ms > ?
			  AND `+messageSeqExpr+` > ?
		`, conversationID, afterOccurredAtMS, afterSeq).Scan(&nullMinSeq)
		if err != nil {
			return 0, false, fmt.Errorf("get min uncovered live incoming seq for conversation %q: %w", conversationID, err)
		}
		if !nullMinSeq.Valid {
			return 0, false, nil
		}
		return nullMinSeq.Int64, true, nil
	}
	if len(covered) <= 500 {
		placeholders := strings.Repeat("?,", len(covered)-1) + "?"
		args := make([]any, 0, 4+len(covered))
		args = append(args, conversationID, afterSeq, afterOccurredAtMS, afterOccurredAtMS)
		for _, id := range covered {
			args = append(args, id)
		}
		var nullMinSeq sql.NullInt64
		err = r.store.db.QueryRowContext(ctx, `
			SELECT MIN(`+messageSeqExpr+`)
			FROM messages
			WHERE conversation_id = ?
			  AND direction = 'incoming'
			  AND from_history_sync = 0
			  AND `+messageSeqExpr+` > ?
			  AND (occurred_at_ms > ? OR (occurred_at_ms = ? AND message_id NOT IN (`+placeholders+`)))
		`, args...).Scan(&nullMinSeq)
		if err != nil {
			return 0, false, fmt.Errorf("get min uncovered live incoming seq for conversation %q: %w", conversationID, err)
		}
		if !nullMinSeq.Valid {
			return 0, false, nil
		}
		return nullMinSeq.Int64, true, nil
	}
	coveredSet := make(map[string]struct{}, len(covered))
	for _, id := range covered {
		coveredSet[id] = struct{}{}
	}
	rows, err := r.store.db.QueryContext(ctx, `
		SELECT message_id, occurred_at_ms, `+messageSeqExpr+`
		FROM messages
		WHERE conversation_id = ?
		  AND direction = 'incoming'
		  AND from_history_sync = 0
		  AND `+messageSeqExpr+` > ?
		  AND occurred_at_ms >= ?
		ORDER BY `+messageSeqExpr+` ASC
	`, conversationID, afterSeq, afterOccurredAtMS)
	if err != nil {
		return 0, false, fmt.Errorf("get min uncovered live incoming seq for conversation %q: %w", conversationID, err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var (
			id         string
			occurredAt int64
			seq        int64
		)
		if scanErr := rows.Scan(&id, &occurredAt, &seq); scanErr != nil {
			return 0, false, fmt.Errorf("scan min uncovered live incoming seq for conversation %q: %w", conversationID, scanErr)
		}
		if occurredAt > afterOccurredAtMS {
			return seq, true, nil
		}
		if _, ok := coveredSet[id]; !ok {
			return seq, true, nil
		}
	}
	if rowsErr := rows.Err(); rowsErr != nil {
		return 0, false, fmt.Errorf("iterate min uncovered live incoming seq for conversation %q: %w", conversationID, rowsErr)
	}
	return 0, false, nil
}

// ListMessagesByConversationAfter returns an oldest-first page after the
// supplied timestamp and optional deterministic tie cursor.
func (r *MessageRepository) ListMessagesByConversationAfter(
	ctx context.Context,
	conversationID string,
	afterMS int64,
	afterID string,
	limit int,
) ([]Message, error) {
	if limit <= 0 {
		return []Message{}, nil
	}
	query := `
		SELECT ` + messageColumns + `
		FROM messages
		WHERE conversation_id = ? AND occurred_at_ms > ?
		ORDER BY occurred_at_ms ASC, message_id ASC
		LIMIT ?
	`
	args := []any{conversationID, afterMS, limit}
	if afterID != "" {
		query = messagesAfterCursorQuery
		args = []any{conversationID, afterMS, afterID, limit}
	}
	rows, err := r.store.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list messages after cursor for conversation %q: %w", conversationID, err)
	}
	messages, err := collectRows(rows, scanMessage)
	if err != nil {
		return nil, fmt.Errorf("list messages after cursor for conversation %q: %w", conversationID, err)
	}
	return messages, nil
}

// ListMessagesAroundMessage returns the anchor and its neighboring messages in
// chronological order. Missing anchors and cross-conversation anchors wrap
// ErrNotFound.
func (r *MessageRepository) ListMessagesAroundMessage(
	ctx context.Context,
	conversationID string,
	messageID string,
	before int,
	after int,
) ([]Message, error) {
	if before < 0 {
		before = 0
	}
	if after < 0 {
		after = 0
	}
	if before == 0 {
		before = 40
	}
	if after == 0 {
		after = 40
	}

	anchor, err := r.GetMessage(ctx, messageID)
	if err != nil {
		return nil, err
	}
	if anchor.ConversationID != conversationID {
		return nil, fmt.Errorf("message %q in conversation %q: %w", messageID, conversationID, ErrNotFound)
	}

	beforeRows, err := r.store.db.QueryContext(
		ctx, messagesBeforeCursorQuery,
		conversationID, anchor.OccurredAtMS, anchor.MessageID, before,
	)
	if err != nil {
		return nil, fmt.Errorf("list messages before %q: %w", messageID, err)
	}
	beforeMessages, err := collectRows(beforeRows, scanMessage)
	if err != nil {
		return nil, fmt.Errorf("list messages before %q: %w", messageID, err)
	}

	afterRows, err := r.store.db.QueryContext(
		ctx, messagesAfterCursorQuery,
		conversationID, anchor.OccurredAtMS, anchor.MessageID, after,
	)
	if err != nil {
		return nil, fmt.Errorf("list messages after %q: %w", messageID, err)
	}
	afterMessages, err := collectRows(afterRows, scanMessage)
	if err != nil {
		return nil, fmt.Errorf("list messages after %q: %w", messageID, err)
	}

	result := make([]Message, 0, len(beforeMessages)+1+len(afterMessages))
	for i := len(beforeMessages) - 1; i >= 0; i-- {
		result = append(result, beforeMessages[i])
	}
	result = append(result, anchor)
	result = append(result, afterMessages...)
	return result, nil
}

// SearchMessages performs the R5 substring-compatible LIKE scan. FTS and
// relevance ranking are intentionally deferred; rows are ordered by recency
// with message ID as a deterministic tie-breaker.
func (r *MessageRepository) SearchMessages(
	ctx context.Context,
	query string,
	filter SearchQuery,
) ([]Message, error) {
	if filter.Limit <= 0 {
		filter.Limit = 20
	}
	if filter.SinceMS > 0 && filter.UntilMS > 0 && filter.UntilMS < filter.SinceMS {
		filter.SinceMS, filter.UntilMS = filter.UntilMS, filter.SinceMS
	}

	statement, args := searchMessagesStatement(query, filter)
	rows, err := r.store.db.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, fmt.Errorf("search messages: %w", err)
	}
	messages, err := collectRows(rows, scanMessage)
	if err != nil {
		return nil, fmt.Errorf("search messages: %w", err)
	}
	return messages, nil
}

// searchMessagesStatement builds SearchMessages' SQL for an already
// normalized filter.
//
// The sender filter selects the sender's identity IDs in a subquery so the
// planner can seek messages_sender_time_idx per identity. Joining identities
// and filtering on i.canonical_value instead walked that whole index, every
// attributed message, because no identities index leads with canonical_value.
// The subquery needs no account_id match: the composite foreign key
// messages(account_id, sender_identity_id) -> identities(account_id,
// identity_id) already makes a sender identity belong to the message's account.
func searchMessagesStatement(query string, filter SearchQuery) (string, []any) {
	conditions := []string{"m.body LIKE '%' || ? || '%'"}
	args := []any{query}
	if filter.AccountID != "" {
		// direction's CHECK allows exactly these two values, so the IN changes
		// no result; it lets messages_account_direction_time_idx bound a date
		// window per direction instead of reading the account's every row.
		conditions = append(conditions, "m.account_id = ? AND m.direction IN ('incoming', 'outgoing')")
		args = append(args, filter.AccountID)
	}
	if filter.ConversationID != "" {
		conditions = append(conditions, "m.conversation_id = ?")
		args = append(args, filter.ConversationID)
	}
	if filter.SenderCanonicalValue != "" {
		conditions = append(conditions, `m.sender_identity_id IN (
			SELECT identity_id FROM identities WHERE canonical_value = ?
		)`)
		args = append(args, filter.SenderCanonicalValue)
	}
	if filter.SinceMS > 0 {
		conditions = append(conditions, "m.occurred_at_ms >= ?")
		args = append(args, filter.SinceMS)
	}
	if filter.UntilMS > 0 {
		conditions = append(conditions, "m.occurred_at_ms <= ?")
		args = append(args, filter.UntilMS)
	}
	args = append(args, filter.Limit)

	// A listing with no substring walks messages_time_idx from the newest end
	// (of the window, if any) and stops after limit rows; filtered by account
	// it reads that account's rows inside the window. A substring search that
	// no conversation or sender bounds must not use an index: for a rare or
	// absent term the planner would walk messages_time_idx and fetch each row
	// out of rowid order, several times slower than one sequential scan. Pin
	// that scan (with its top-N sort) until full-text search replaces LIKE.
	from := "messages AS m"
	if query != "" && filter.ConversationID == "" && filter.SenderCanonicalValue == "" {
		from = "messages AS m NOT INDEXED"
	}
	statement := `
		SELECT ` + prefixedMessageColumns("m") + `
		FROM ` + from + `
		WHERE ` + strings.Join(conditions, " AND ") + `
		ORDER BY m.occurred_at_ms DESC, m.message_id DESC
		LIMIT ?
	`
	return statement, args
}

// ImportMessage atomically upserts a historical normalized message by remote
// ID and records its attachments without requiring or modifying an inbox row.
// Like ProjectMessage, it leaves a sent image's caption alone
// (keepSentCaption).
func (r *MessageRepository) ImportMessage(
	ctx context.Context,
	projection MessageProjection,
) error {
	message := projection.Message
	tx, err := r.store.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("import message %q: begin transaction: %w", message.MessageID, err)
	}
	defer tx.Rollback()

	nowMS, err := r.nowMS("import message")
	if err != nil {
		return err
	}
	if err := keepSentCaption(ctx, tx, &message); err != nil {
		return fmt.Errorf("import message %q: %w", message.MessageID, err)
	}
	if err := r.upsertMessage(ctx, tx, message, nowMS); err != nil {
		return err
	}
	if err := r.recordProjectionAttachments(ctx, tx, message, projection.Attachments, "import message"); err != nil {
		return err
	}

	if err := tx.Commit(); err != nil {
		if isSQLiteConstraint(err) {
			return invalidMessageConstraintError(nil, err, "commit message import")
		}
		return fmt.Errorf("import message %q: commit: %w", message.MessageID, err)
	}
	return nil
}

// InsertHistoricalMessage inserts a message recovered from fetched history,
// with its attachments, only when no row already holds its primary key or its
// (account, conversation, remote message) natural key. It never updates an
// existing row: ProjectMessage and ImportMessage overwrite body, state,
// occurrence time, sender and reply target unconditionally (but for a sent
// image's caption, see keepSentCaption), which would let a fetched copy
// resurrect a deleted row, revert an edit, or regress newer content. inserted
// reports whether this call created the row; attachments are recorded only
// then. Like ImportMessage it does not touch the inbox.
func (r *MessageRepository) InsertHistoricalMessage(
	ctx context.Context,
	projection MessageProjection,
) (inserted bool, err error) {
	message := projection.Message
	tx, err := r.store.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("insert historical message %q: begin transaction: %w", message.MessageID, err)
	}
	defer tx.Rollback()

	nowMS, err := r.nowMS("insert historical message")
	if err != nil {
		return false, err
	}
	result, err := tx.ExecContext(ctx, `
		INSERT INTO messages (
			message_id,
			conversation_id,
			account_id,
			remote_message_id,
			sender_identity_id,
			direction,
			body,
			reply_to_remote_id,
			legacy_send_status,
			state,
			occurred_at_ms,
			created_at_ms,
			updated_at_ms,
			from_history_sync
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT DO NOTHING
	`,
		message.MessageID,
		message.ConversationID,
		message.AccountID,
		message.RemoteMessageID,
		message.SenderIdentityID,
		message.Direction,
		message.Body,
		message.ReplyToRemoteID,
		nullableTrimmedString(message.LegacySendStatus),
		message.State,
		message.OccurredAtMS,
		nowMS,
		nowMS,
		fromHistorySyncInt(message.FromHistorySync),
	)
	if err != nil {
		return false, r.mapMessageWriteError(ctx, tx, message, err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("insert historical message %q: read rows affected: %w", message.MessageID, err)
	}
	if affected == 0 {
		return false, nil
	}
	attachmentRepository := &MessageAttachmentRepository{store: r.store, now: r.now}
	for _, attachment := range projection.Attachments {
		attachment.MessageID = message.MessageID
		if err := attachmentRepository.RecordInboundAttachment(ctx, tx, attachment); err != nil {
			return false, fmt.Errorf(
				"insert historical message %q: record attachment ordinal %d: %w",
				message.MessageID,
				attachment.Ordinal,
				err,
			)
		}
	}
	if err := tx.Commit(); err != nil {
		if isSQLiteConstraint(err) {
			return false, invalidMessageConstraintError(nil, err, "commit historical message insert")
		}
		return false, fmt.Errorf("insert historical message %q: commit: %w", message.MessageID, err)
	}
	return true, nil
}

// PromoteHistoryMessageToLive clears from_history_sync on an existing history
// row when catch-up explicitly classifies the message as an unread live arrival,
// and rewinds any covering read_cursors in that conversation below the promoted
// row so v2 read-receipt selection still acknowledges it.
func (r *MessageRepository) PromoteHistoryMessageToLive(
	ctx context.Context,
	messageID string,
) (bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	messageID = strings.TrimSpace(messageID)
	if messageID == "" {
		return false, nil
	}
	tx, err := r.store.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("promote history message %q to live: begin transaction: %w", messageID, err)
	}
	defer tx.Rollback()

	result, err := tx.ExecContext(ctx, `
		UPDATE messages
		SET from_history_sync = 0
		WHERE message_id = ?
		  AND from_history_sync = 1
	`, messageID)
	if err != nil {
		return false, fmt.Errorf("promote history message %q to live: %w", messageID, err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("promote history message %q to live: read rows affected: %w", messageID, err)
	}
	if affected == 0 {
		return false, nil
	}

	var (
		convID       string
		direction    MessageDirection
		occurredAtMS int64
		msgSeq       int64
	)
	if err := tx.QueryRowContext(ctx, `
		SELECT conversation_id, direction, occurred_at_ms, `+messageSeqExpr+`
		FROM messages
		WHERE message_id = ?
	`, messageID).Scan(&convID, &direction, &occurredAtMS, &msgSeq); err != nil {
		return false, fmt.Errorf("promote history message %q to live: load position: %w", messageID, err)
	}
	if direction == MessageDirectionIncoming && convID != "" {
		nowMS, nowErr := r.nowMS("promote history message to live")
		if nowErr != nil {
			return false, nowErr
		}
		rows, queryErr := tx.QueryContext(ctx, `
			SELECT device_id, last_read_message_id, last_read_at_ms, last_read_rowid, clamped_message_ids_json, updated_at_ms
			FROM read_cursors
			WHERE conversation_id = ?
		`, convID)
		if queryErr != nil {
			return false, fmt.Errorf("promote history message %q to live: load read cursors: %w", messageID, queryErr)
		}
		type cursorRow struct {
			deviceID    string
			lastMsgID   sql.NullString
			lastAtMS    int64
			lastRowID   int64
			clampedJSON sql.NullString
			updatedAtMS int64
		}
		var cursors []cursorRow
		for rows.Next() {
			var row cursorRow
			if scanErr := rows.Scan(&row.deviceID, &row.lastMsgID, &row.lastAtMS, &row.lastRowID, &row.clampedJSON, &row.updatedAtMS); scanErr != nil {
				_ = rows.Close()
				return false, fmt.Errorf("promote history message %q to live: scan read cursor: %w", messageID, scanErr)
			}
			cursors = append(cursors, row)
		}
		if rowsErr := rows.Err(); rowsErr != nil {
			_ = rows.Close()
			return false, fmt.Errorf("promote history message %q to live: iterate read cursors: %w", messageID, rowsErr)
		}
		if closeErr := rows.Close(); closeErr != nil {
			return false, fmt.Errorf("promote history message %q to live: close read cursors: %w", messageID, closeErr)
		}

		for _, cursor := range cursors {
			clampedIDs, decErr := decodeClampedMessageIDs(cursor.clampedJSON.String)
			if decErr != nil {
				return false, fmt.Errorf("promote history message %q to live: decode clamped ids: %w", messageID, decErr)
			}
			filteredClamped := make([]string, 0, len(clampedIDs))
			hadClamped := false
			for _, id := range clampedIDs {
				if id == messageID {
					hadClamped = true
					continue
				}
				filteredClamped = append(filteredClamped, id)
			}
			coversSeq := msgSeq > 0 && cursor.lastRowID >= msgSeq
			coversID := cursor.lastMsgID.Valid && cursor.lastMsgID.String == messageID
			coversUnseq := cursor.lastRowID == 0 && occurredAtMS > 0 && cursor.lastAtMS >= occurredAtMS
			if !coversSeq && !coversID && !coversUnseq && !hadClamped {
				continue
			}

			newRowID := cursor.lastRowID
			if msgSeq > 0 && (cursor.lastRowID >= msgSeq || (cursor.lastRowID == 0 && occurredAtMS <= 1)) {
				newRowID = msgSeq - 1
			}
			newAtMS := cursor.lastAtMS
			if occurredAtMS > 0 && cursor.lastAtMS >= occurredAtMS {
				newAtMS = occurredAtMS - 1
			}
			var newMsgID any
			if !coversSeq && !coversID && !coversUnseq && cursor.lastMsgID.Valid {
				newMsgID = cursor.lastMsgID.String
			}
			clampedJSON, encErr := encodeClampedMessageIDs(filteredClamped)
			if encErr != nil {
				return false, fmt.Errorf("promote history message %q to live: encode clamped ids: %w", messageID, encErr)
			}
			if _, updErr := tx.ExecContext(ctx, `
				UPDATE read_cursors
				SET last_read_message_id = ?,
					last_read_at_ms = ?,
					last_read_rowid = ?,
					clamped_message_ids_json = ?,
					updated_at_ms = MAX(updated_at_ms, ?)
				WHERE device_id = ?
				  AND conversation_id = ?
			`, newMsgID, newAtMS, newRowID, clampedJSON, nowMS, cursor.deviceID, convID); updErr != nil {
				return false, fmt.Errorf("promote history message %q to live: rewind read cursor: %w", messageID, updErr)
			}
		}
	}

	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("promote history message %q to live: commit: %w", messageID, err)
	}
	return true, nil
}

// ProjectMessage atomically upserts a normalized message by remote ID and
// marks its source inbox row processed. A replay of an already-processed inbox
// row returns without writing either timestamp. A frame with no text leaves a
// sent image's caption and quote alone (keepSentCaption).
func (r *MessageRepository) ProjectMessage(
	ctx context.Context,
	projection MessageProjection,
) error {
	tx, err := r.store.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("project message %q: begin transaction: %w", projection.Message.MessageID, err)
	}
	defer tx.Rollback()

	var (
		inboxAccountID string
		receivedAtMS   int64
		processedAtMS  sql.NullInt64
	)
	if err := tx.QueryRowContext(ctx, `
		SELECT account_id, received_at_ms, processed_at_ms
		FROM inbox
		WHERE inbox_id = ?
	`, projection.InboxID).Scan(
		&inboxAccountID,
		&receivedAtMS,
		&processedAtMS,
	); errors.Is(err, sql.ErrNoRows) {
		return invalidMessageError(
			orphanMessageError(ErrOrphanMessageInbox),
			"source inbox %q does not exist",
			projection.InboxID,
		)
	} else if err != nil {
		return fmt.Errorf(
			"project message %q: read inbox %q: %w",
			projection.Message.MessageID,
			projection.InboxID,
			err,
		)
	}
	if inboxAccountID != projection.Message.AccountID {
		return invalidMessageError(
			ErrCrossAccountMessage,
			"source inbox %q account %q does not match message account %q",
			projection.InboxID,
			inboxAccountID,
			projection.Message.AccountID,
		)
	}
	message := projection.Message
	// Before the replay check, so that a replayed image frame is compared with
	// the row as its first projection left it.
	if err := keepSentCaption(ctx, tx, &message); err != nil {
		return fmt.Errorf("project message %q: %w", message.MessageID, err)
	}
	if processedAtMS.Valid {
		existing, err := scanMessage(tx.QueryRowContext(ctx, `
			SELECT `+messageColumns+`
			FROM messages
			WHERE account_id = ?
			  AND conversation_id = ?
			  AND remote_message_id = ?
		`,
			message.AccountID,
			message.ConversationID,
			message.RemoteMessageID,
		))
		naturalKeyExists := true
		if errors.Is(err, sql.ErrNoRows) {
			naturalKeyExists = false
		} else if err != nil {
			return fmt.Errorf(
				"project message %q: read processed inbox natural key: %w",
				message.MessageID,
				err,
			)
		}
		// Execute the same SQLite write inside the transaction that will be
		// rolled back. This keeps SQLite authoritative for orphan/cross-account
		// validation even when the source inbox has already been processed.
		if err := r.upsertMessage(ctx, tx, message, processedAtMS.Int64); err != nil {
			return err
		}
		if !naturalKeyExists || !sameProjectedMessage(existing, message) {
			return fmt.Errorf(
				"%w: %w: processed inbox %q does not match message natural key/content (%q, %q, %q)",
				ErrInvalidMessage,
				ErrInboxProjectionConflict,
				projection.InboxID,
				message.AccountID,
				message.ConversationID,
				message.RemoteMessageID,
			)
		}
		return nil
	}

	nowMS, err := r.nowMS("project message")
	if err != nil {
		return err
	}
	if err := r.upsertMessage(ctx, tx, message, nowMS); err != nil {
		return err
	}
	if err := r.recordProjectionAttachments(ctx, tx, message, projection.Attachments, "project message"); err != nil {
		return err
	}

	result, err := tx.ExecContext(ctx, `
		UPDATE inbox
		SET processed_at_ms = ?
		WHERE inbox_id = ? AND account_id = ? AND processed_at_ms IS NULL
	`, nowMS, projection.InboxID, message.AccountID)
	if err != nil {
		if isSQLiteConstraint(err) {
			return invalidMessageConstraintError(
				nil,
				err,
				"mark source inbox %q processed at %d after receipt at %d",
				projection.InboxID,
				nowMS,
				receivedAtMS,
			)
		}
		return fmt.Errorf(
			"project message %q: mark inbox %q processed: %w",
			message.MessageID,
			projection.InboxID,
			err,
		)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf(
			"project message %q: read processed inbox rows affected: %w",
			message.MessageID,
			err,
		)
	}
	if affected != 1 {
		return fmt.Errorf(
			"project message %q: mark inbox %q processed: affected %d rows, want 1",
			message.MessageID,
			projection.InboxID,
			affected,
		)
	}

	if err := tx.Commit(); err != nil {
		if isSQLiteConstraint(err) {
			return invalidMessageConstraintError(nil, err, "commit message projection")
		}
		return fmt.Errorf("project message %q: commit: %w", message.MessageID, err)
	}
	return nil
}

func (r *MessageRepository) upsertMessage(
	ctx context.Context,
	tx *sql.Tx,
	message Message,
	nowMS int64,
) error {
	// Edited rows must not revert when a delayed or redelivered original frame
	// arrives with state='active'. (Deleted-row live re-delivery semantics are
	// governed by ingest's TestHistoryWorkerNeverRewritesExistingRow.)
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO messages (
			message_id,
			conversation_id,
			account_id,
			remote_message_id,
			sender_identity_id,
			direction,
			body,
			reply_to_remote_id,
			legacy_send_status,
			state,
			occurred_at_ms,
			created_at_ms,
			updated_at_ms,
			from_history_sync
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(account_id, conversation_id, remote_message_id) DO UPDATE SET
			sender_identity_id = excluded.sender_identity_id,
			direction = excluded.direction,
			body = excluded.body,
			reply_to_remote_id = excluded.reply_to_remote_id,
			legacy_send_status = excluded.legacy_send_status,
			state = excluded.state,
			occurred_at_ms = excluded.occurred_at_ms,
			updated_at_ms = MAX(messages.updated_at_ms, excluded.updated_at_ms)
		WHERE (messages.state != 'edited' OR excluded.state != 'active')
		  AND (
			messages.sender_identity_id IS NOT excluded.sender_identity_id
			OR messages.direction IS NOT excluded.direction
			OR messages.body IS NOT excluded.body
			OR messages.reply_to_remote_id IS NOT excluded.reply_to_remote_id
			OR messages.legacy_send_status IS NOT excluded.legacy_send_status
			OR messages.state IS NOT excluded.state
			OR messages.occurred_at_ms IS NOT excluded.occurred_at_ms
		  )
	`,
		message.MessageID,
		message.ConversationID,
		message.AccountID,
		message.RemoteMessageID,
		message.SenderIdentityID,
		message.Direction,
		message.Body,
		message.ReplyToRemoteID,
		nullableTrimmedString(message.LegacySendStatus),
		message.State,
		message.OccurredAtMS,
		nowMS,
		nowMS,
		fromHistorySyncInt(message.FromHistorySync),
	); err != nil {
		return r.mapMessageWriteError(ctx, tx, message, err)
	}
	return nil
}

// keepSentCaption keeps the caption and quote of a Google media send's own
// message through the frames of its image. The Google adapter sends the image
// with no text and no quote, and the caption, with the quote, as a message of
// its own (google.Adapter.SendMedia), so no frame of the image speaks for
// either. Once the image's echo has bound the sent message to its remote ID,
// a frame with no text that lands on that message takes the message's body,
// and its quote unless the frame quotes something. That message is the only
// copy of both: the dispatcher sends the caption from it, and SendAgain
// copies it. They leave it only when the caption's own echo is paired
// (OutboxRepository.splitCaptionTx); until then, and for good if that echo
// never comes, the message shows them. Other platforms' frames overwrite the
// message as before.
func keepSentCaption(ctx context.Context, tx *sql.Tx, message *Message) error {
	if message.Direction != MessageDirectionOutgoing || strings.TrimSpace(message.Body) != "" {
		return nil
	}
	var (
		body    string
		replyTo sql.NullString
	)
	err := tx.QueryRowContext(ctx, `
		SELECT m.body, m.reply_to_remote_id
		FROM messages AS m
		JOIN accounts AS a ON a.account_id = m.account_id
		WHERE m.account_id = ?
		  AND m.conversation_id = ?
		  AND m.remote_message_id = ?
		  AND m.direction = 'outgoing'
		  AND a.bridge_key = 'google_messages'
		  AND EXISTS (
		      SELECT 1 FROM outbox AS o
		      WHERE o.local_message_id = m.message_id AND o.kind = 'media'
		  )
	`, message.AccountID, message.ConversationID, message.RemoteMessageID).Scan(&body, &replyTo)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read the caption of sent message %q: %w", message.RemoteMessageID, err)
	}
	message.Body = body
	if message.ReplyToRemoteID == nil && replyTo.Valid {
		message.ReplyToRemoteID = &replyTo.String
	}
	return nil
}

func (r *MessageRepository) recordProjectionAttachments(
	ctx context.Context,
	tx *sql.Tx,
	message Message,
	attachments []MessageAttachment,
	op string,
) error {
	if len(attachments) == 0 {
		return nil
	}
	// upsertMessage preserves the first local message_id on a natural-key
	// conflict. Resolve that effective parent inside this transaction so a
	// duplicate inbound frame cannot point attachments at a discarded ID.
	var attachmentMessageID string
	if err := tx.QueryRowContext(ctx, `
		SELECT message_id
		FROM messages
		WHERE account_id = ?
		  AND conversation_id = ?
		  AND remote_message_id = ?
	`, message.AccountID, message.ConversationID, message.RemoteMessageID).Scan(
		&attachmentMessageID,
	); err != nil {
		return fmt.Errorf("%s %q: resolve attachment parent: %w", op, message.MessageID, err)
	}
	attachmentRepository := &MessageAttachmentRepository{store: r.store, now: r.now}
	for _, attachment := range attachments {
		attachment.MessageID = attachmentMessageID
		if err := attachmentRepository.RecordInboundAttachment(ctx, tx, attachment); err != nil {
			return fmt.Errorf(
				"%s %q: record attachment ordinal %d: %w",
				op,
				message.MessageID,
				attachment.Ordinal,
				err,
			)
		}
	}
	return nil
}

const inboxColumns = `
	inbox_id,
	account_id,
	generation,
	dedupe_key,
	codec,
	codec_version,
	received_at_ms,
	payload,
	processed_at_ms`

func scanInboxRecord(row rowScanner) (InboxRecord, error) {
	var record InboxRecord
	err := row.Scan(
		&record.InboxID,
		&record.AccountID,
		&record.Generation,
		&record.DedupeKey,
		&record.Codec,
		&record.CodecVersion,
		&record.ReceivedAtMS,
		&record.Payload,
		&record.ProcessedAtMS,
	)
	return record, err
}

const messageColumns = `
	message_id,
	conversation_id,
	account_id,
	remote_message_id,
	sender_identity_id,
	direction,
	body,
	reply_to_remote_id,
	legacy_send_status,
	state,
	occurred_at_ms,
	created_at_ms,
	updated_at_ms,
	from_history_sync`

func prefixedMessageColumns(alias string) string {
	return alias + `.message_id,
	` + alias + `.conversation_id,
	` + alias + `.account_id,
	` + alias + `.remote_message_id,
	` + alias + `.sender_identity_id,
	` + alias + `.direction,
	` + alias + `.body,
	` + alias + `.reply_to_remote_id,
	` + alias + `.legacy_send_status,
	` + alias + `.state,
	` + alias + `.occurred_at_ms,
	` + alias + `.created_at_ms,
	` + alias + `.updated_at_ms,
	` + alias + `.from_history_sync`
}

func scanMessageFields(message *Message, fromHistorySync *int64) []any {
	return []any{
		&message.MessageID,
		&message.ConversationID,
		&message.AccountID,
		&message.RemoteMessageID,
		&message.SenderIdentityID,
		&message.Direction,
		&message.Body,
		&message.ReplyToRemoteID,
		&message.LegacySendStatus,
		&message.State,
		&message.OccurredAtMS,
		&message.CreatedAtMS,
		&message.UpdatedAtMS,
		fromHistorySync,
	}
}

func scanMessage(row rowScanner) (Message, error) {
	var message Message
	var fromHistorySync int64
	err := row.Scan(scanMessageFields(&message, &fromHistorySync)...)
	message.FromHistorySync = fromHistorySync != 0
	return message, err
}

func fromHistorySyncInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

func sameProjectedMessage(existing Message, candidate Message) bool {
	return optionalStringEqual(existing.SenderIdentityID, candidate.SenderIdentityID) &&
		existing.Direction == candidate.Direction &&
		existing.Body == candidate.Body &&
		optionalStringEqual(existing.ReplyToRemoteID, candidate.ReplyToRemoteID) &&
		optionalStringEqual(nullableTrimmedString(existing.LegacySendStatus), nullableTrimmedString(candidate.LegacySendStatus)) &&
		existing.State == candidate.State &&
		existing.OccurredAtMS == candidate.OccurredAtMS
}

func nullableTrimmedString(value *string) *string {
	if value == nil {
		return nil
	}
	trimmed := strings.TrimSpace(*value)
	if trimmed == "" {
		return nil
	}
	return &trimmed
}

func optionalStringEqual(left, right *string) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}

func (r *MessageRepository) nowMS(operation string) (int64, error) {
	nowMS := r.now().UnixMilli()
	if nowMS <= 0 {
		return 0, fmt.Errorf("%s: current Unix time is not positive", operation)
	}
	return nowMS, nil
}

func invalidInboxConstraintError(cause error, inboxID string) error {
	if !isSQLiteConstraint(cause) {
		return fmt.Errorf("append inbox %q: %w", inboxID, cause)
	}
	if isSQLiteErrorCode(cause, sqliteConstraintForeignKeyCode) {
		return fmt.Errorf(
			"%w: %w: %w: append inbox %q: %w",
			ErrInvalidInboxRecord,
			ErrConstraintViolation,
			ErrOrphanInboxAccount,
			inboxID,
			cause,
		)
	}
	return fmt.Errorf(
		"%w: %w: append inbox %q: %w",
		ErrInvalidInboxRecord,
		ErrConstraintViolation,
		inboxID,
		cause,
	)
}

func (r *MessageRepository) mapMessageWriteError(
	ctx context.Context,
	tx *sql.Tx,
	message Message,
	cause error,
) error {
	if !isSQLiteConstraint(cause) {
		return fmt.Errorf("project message %q: upsert: %w", message.MessageID, cause)
	}
	var specific error
	if isSQLiteErrorCode(cause, sqliteConstraintForeignKeyCode) {
		var err error
		specific, err = classifyMessageForeignKey(ctx, tx, message)
		if err != nil {
			return fmt.Errorf(
				"project message %q: classify foreign key constraint: %w",
				message.MessageID,
				err,
			)
		}
	}
	return invalidMessageConstraintError(
		specific,
		cause,
		"upsert message %q",
		message.MessageID,
	)
}

func classifyMessageForeignKey(
	ctx context.Context,
	tx *sql.Tx,
	message Message,
) (error, error) {
	var conversationAccountID string
	err := tx.QueryRowContext(ctx, `
		SELECT account_id
		FROM conversations
		WHERE conversation_id = ?
	`, message.ConversationID).Scan(&conversationAccountID)
	if errors.Is(err, sql.ErrNoRows) {
		return orphanMessageError(ErrOrphanMessageConversation), nil
	}
	if err != nil {
		return nil, err
	}
	if conversationAccountID != message.AccountID {
		return ErrCrossAccountMessage, nil
	}

	if message.SenderIdentityID == nil {
		return nil, nil
	}
	var identityAccountID string
	err = tx.QueryRowContext(ctx, `
		SELECT account_id
		FROM identities
		WHERE identity_id = ?
	`, *message.SenderIdentityID).Scan(&identityAccountID)
	if errors.Is(err, sql.ErrNoRows) {
		return orphanMessageError(ErrOrphanMessageIdentity), nil
	}
	if err != nil {
		return nil, err
	}
	if identityAccountID != message.AccountID {
		return ErrCrossAccountMessage, nil
	}
	return nil, nil
}

func orphanMessageError(specific error) error {
	return fmt.Errorf("%w: %w", ErrOrphanMessage, specific)
}

func invalidMessageConstraintError(
	specific error,
	cause error,
	format string,
	args ...any,
) error {
	detail := fmt.Sprintf(format, args...)
	if specific == nil {
		return fmt.Errorf(
			"%w: %w: %s: %w",
			ErrInvalidMessage,
			ErrConstraintViolation,
			detail,
			cause,
		)
	}
	return fmt.Errorf(
		"%w: %w: %w: %s: %w",
		ErrInvalidMessage,
		ErrConstraintViolation,
		specific,
		detail,
		cause,
	)
}

func invalidMessageError(specific error, format string, args ...any) error {
	detail := fmt.Sprintf(format, args...)
	return fmt.Errorf(
		"%w: %w: %w: %s",
		ErrInvalidMessage,
		ErrConstraintViolation,
		specific,
		detail,
	)
}
