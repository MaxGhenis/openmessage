package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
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
	ReceiptStatus    string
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
	if limit <= 0 {
		return []Message{}, nil
	}
	query := `
		SELECT ` + messageColumns + `
		FROM messages
		WHERE conversation_id = ?
		ORDER BY occurred_at_ms DESC, message_id DESC
		LIMIT ?
	`
	args := []any{conversationID, limit}
	if beforeMS > 0 {
		query = `
			SELECT ` + messageColumns + `
			FROM messages
			WHERE conversation_id = ? AND occurred_at_ms < ?
			ORDER BY occurred_at_ms DESC, message_id DESC
			LIMIT ?
		`
		args = []any{conversationID, beforeMS, limit}
		if beforeID != "" {
			query = messagesBeforeCursorQuery
			args = []any{conversationID, beforeMS, beforeID, limit}
		}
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
			receipt_status,
			occurred_at_ms,
			created_at_ms,
			updated_at_ms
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
		storedReceiptStatus(message.ReceiptStatus),
		message.OccurredAtMS,
		nowMS,
		nowMS,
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
			receipt_status,
			occurred_at_ms,
			created_at_ms,
			updated_at_ms
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(account_id, conversation_id, remote_message_id) DO UPDATE SET
			sender_identity_id = excluded.sender_identity_id,
			direction = excluded.direction,
			body = excluded.body,
			reply_to_remote_id = excluded.reply_to_remote_id,
			legacy_send_status = excluded.legacy_send_status,
			state = excluded.state,
			receipt_status = CASE
				WHEN messages.receipt_status = 'failed' THEN 'failed'
				WHEN excluded.receipt_status = 'failed' THEN 'failed'
				WHEN excluded.receipt_status = 'read' THEN 'read'
				WHEN excluded.receipt_status = 'delivered' AND messages.receipt_status = '' THEN 'delivered'
				ELSE messages.receipt_status
			END,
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
			OR (messages.receipt_status != 'failed' AND excluded.receipt_status = 'failed')
			OR (messages.receipt_status != 'failed' AND excluded.receipt_status = 'read' AND messages.receipt_status != 'read')
			OR (messages.receipt_status = '' AND excluded.receipt_status = 'delivered')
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
		storedReceiptStatus(message.ReceiptStatus),
		message.OccurredAtMS,
		nowMS,
		nowMS,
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
	receipt_status,
	occurred_at_ms,
	created_at_ms,
	updated_at_ms`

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
	` + alias + `.receipt_status,
	` + alias + `.occurred_at_ms,
	` + alias + `.created_at_ms,
	` + alias + `.updated_at_ms`
}

func scanMessage(row rowScanner) (Message, error) {
	var message Message
	err := row.Scan(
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
		&message.ReceiptStatus,
		&message.OccurredAtMS,
		&message.CreatedAtMS,
		&message.UpdatedAtMS,
	)
	return message, err
}

func storedReceiptStatus(status string) string {
	if strings.EqualFold(strings.TrimSpace(status), "failed") {
		return "failed"
	}
	normalized, ok := NormalizeReceiptStatus(status)
	if !ok {
		return ""
	}
	return normalized
}

// NormalizeReceiptStatus canonicalizes a persisted delivery/read receipt value
// ("delivered" or "read") and reports whether it is recognized.
func NormalizeReceiptStatus(status string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "delivered":
		return "delivered", true
	case "read":
		return "read", true
	default:
		return "", false
	}
}

// ShouldUpgradeReceiptStatus reports whether next strictly advances current
// in the monotonic receipt hierarchy ("" < "delivered" < "read").
func ShouldUpgradeReceiptStatus(current, next string) bool {
	nextNorm, ok := NormalizeReceiptStatus(next)
	if !ok {
		return false
	}
	curNorm, _ := NormalizeReceiptStatus(current)
	return curNorm != "read" && (nextNorm == "read" || (nextNorm == "delivered" && curNorm == ""))
}

// FindOutgoingMessagesByRemoteIDs returns outgoing messages in accountID whose
// remote_message_id matches any non-empty value in remoteIDs.
func (r *MessageRepository) FindOutgoingMessagesByRemoteIDs(
	ctx context.Context,
	accountID string,
	remoteIDs []string,
) ([]Message, error) {
	if r == nil || r.store == nil || r.store.db == nil {
		return nil, nil
	}
	return findOutgoingMessagesByRemoteIDsTx(ctx, r.store.db, accountID, remoteIDs)
}

func findOutgoingMessagesByRemoteIDsTx(
	ctx context.Context,
	q sqlQueryExecutor,
	accountID string,
	remoteIDs []string,
) ([]Message, error) {
	accountID = strings.TrimSpace(accountID)
	if accountID == "" || len(remoteIDs) == 0 {
		return nil, nil
	}
	unique := make([]string, 0, len(remoteIDs))
	seen := make(map[string]struct{}, len(remoteIDs))
	for _, id := range remoteIDs {
		trimmed := strings.TrimSpace(id)
		if trimmed == "" {
			continue
		}
		if _, exists := seen[trimmed]; exists {
			continue
		}
		seen[trimmed] = struct{}{}
		unique = append(unique, trimmed)
	}
	if len(unique) == 0 {
		return nil, nil
	}
	const maxRemoteIDChunk = 500
	var messages []Message
	for start := 0; start < len(unique); start += maxRemoteIDChunk {
		end := start + maxRemoteIDChunk
		if end > len(unique) {
			end = len(unique)
		}
		chunk := unique[start:end]
		placeholders := strings.TrimRight(strings.Repeat("?,", len(chunk)), ",")
		args := make([]any, 0, 1+len(chunk))
		args = append(args, accountID)
		for _, id := range chunk {
			args = append(args, id)
		}
		rows, err := q.QueryContext(ctx, `
			SELECT `+messageColumns+`
			FROM messages
			WHERE account_id = ?
			  AND direction = 'outgoing'
			  AND remote_message_id IN (`+placeholders+`)
			ORDER BY occurred_at_ms ASC, message_id ASC
		`, args...)
		if err != nil {
			return nil, fmt.Errorf("find outgoing messages by remote ids: %w", err)
		}
		chunkMessages, err := collectRows(rows, scanMessage)
		if err != nil {
			return nil, fmt.Errorf("find outgoing messages by remote ids: %w", err)
		}
		messages = append(messages, chunkMessages...)
	}
	if len(unique) > maxRemoteIDChunk && len(messages) > 1 {
		sort.Slice(messages, func(i, j int) bool {
			if messages[i].OccurredAtMS != messages[j].OccurredAtMS {
				return messages[i].OccurredAtMS < messages[j].OccurredAtMS
			}
			return messages[i].MessageID < messages[j].MessageID
		})
	}
	return messages, nil
}

// UpgradeOutgoingReceiptStatusByMessageID monotonically upgrades receipt_status
// for an outgoing message that is not backed by an in-flight or terminally
// failed outbox row. Returns true when the row changed.
func (r *MessageRepository) UpgradeOutgoingReceiptStatusByMessageID(
	ctx context.Context,
	messageID string,
	nextStatus string,
) (bool, error) {
	if r == nil || r.store == nil || r.store.db == nil {
		return false, nil
	}
	return upgradeOutgoingReceiptStatusByMessageIDTx(ctx, r.store.db, messageID, nextStatus)
}

func upgradeOutgoingReceiptStatusByMessageIDTx(
	ctx context.Context,
	exec sqlQueryExecutor,
	messageID string,
	nextStatus string,
) (bool, error) {
	messageID = strings.TrimSpace(messageID)
	normalized, ok := NormalizeReceiptStatus(nextStatus)
	if messageID == "" || !ok {
		return false, nil
	}
	var allowedCurrent string
	if normalized == "read" {
		allowedCurrent = "receipt_status IN ('', 'delivered')"
	} else {
		allowedCurrent = "receipt_status = ''"
	}
	result, err := exec.ExecContext(ctx, `
		UPDATE messages
		SET receipt_status = ?
		WHERE message_id = ?
		  AND direction = 'outgoing'
		  AND `+allowedCurrent+`
		  AND NOT EXISTS (
			SELECT 1
			FROM outbox AS o
			WHERE o.account_id = messages.account_id
			  AND o.local_message_id = messages.message_id
			  AND o.state IN ('queued', 'dispatching', 'not_dispatched', 'uncertain', 'rejected', 'canceled')
		  )
	`, normalized, messageID)
	if err != nil {
		return false, fmt.Errorf("upgrade receipt status for %q: %w", messageID, err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("upgrade receipt status rows for %q: %w", messageID, err)
	}
	return affected > 0, nil
}

// MarkOutgoingReadBefore monotonically upgrades confirmed or historical outgoing
// messages in conversationID whose numeric remote protocol timestamp is <=
// beforeTimestampMS to "read". Non-numeric remote IDs (local:/request aliases)
// are excluded so unconfirmed fallback clocks never bulk-mark messages read.
func (r *MessageRepository) MarkOutgoingReadBefore(
	ctx context.Context,
	accountID string,
	conversationID string,
	beforeTimestampMS int64,
) (int64, error) {
	accountID = strings.TrimSpace(accountID)
	conversationID = strings.TrimSpace(conversationID)
	if accountID == "" || conversationID == "" || beforeTimestampMS <= 0 {
		return 0, nil
	}
	const protocolSentTSExpr = `CASE
		WHEN remote_message_id != '' AND remote_message_id NOT GLOB '*[^0-9]*' AND CAST(remote_message_id AS INTEGER) > 0
			THEN CAST(remote_message_id AS INTEGER)
		ELSE 0
	END`
	result, err := r.store.db.ExecContext(ctx, `
		UPDATE messages
		SET receipt_status = 'read'
		WHERE account_id = ?
		  AND conversation_id = ?
		  AND direction = 'outgoing'
		  AND receipt_status IN ('', 'delivered')
		  AND (`+protocolSentTSExpr+`) > 0
		  AND (`+protocolSentTSExpr+`) <= ?
		  AND NOT EXISTS (
			SELECT 1
			FROM outbox AS o
			WHERE o.account_id = messages.account_id
			  AND o.local_message_id = messages.message_id
			  AND o.state IN ('queued', 'dispatching', 'not_dispatched', 'uncertain', 'rejected', 'canceled')
		  )
	`, accountID, conversationID, beforeTimestampMS)
	if err != nil {
		return 0, fmt.Errorf("mark outgoing read before %d for %q: %w", beforeTimestampMS, conversationID, err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("mark outgoing read before rows for %q: %w", conversationID, err)
	}
	return affected, nil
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
