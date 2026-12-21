package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/maxghenis/openmessage/internal/v2keys"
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
	MessageID          string
	ConversationID     string
	AccountID          string
	RemoteMessageID    string
	SenderIdentityID   *string
	Direction          MessageDirection
	Body               string
	ReplyToRemoteID    *string
	LegacySendStatus   *string
	SignalAuthorACI    *string
	SignalLastEditAtMS *int64
	State              MessageState
	OccurredAtMS       int64
	CreatedAtMS        int64
	UpdatedAtMS        int64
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
	InboxID           string
	Message           Message
	Attachments       []MessageAttachment
	SignalEditTimesMS []int64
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

// inboxByDedupeKeyQuery repeats the condition of the partial index
// inbox_dedupe_uq. Without it SQLite can't use that index and reads the inbox.
const inboxByDedupeKeyQuery = `
	SELECT inbox_id
	FROM inbox
	WHERE account_id = ? AND dedupe_key = ? AND dedupe_key <> ''
`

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

	if record.Codec == "signal.jsonrpc" {
		if legacyKey, incomingACI, ok := legacySignalCombinedDedupeKey(record.DedupeKey); ok {
			var legacyInboxID string
			var legacyPayload []byte
			lErr := r.store.db.QueryRowContext(
				ctx,
				`SELECT inbox_id, payload FROM inbox WHERE account_id = ? AND dedupe_key = ? AND dedupe_key <> ''`,
				record.AccountID,
				legacyKey,
			).Scan(&legacyInboxID, &legacyPayload)
			if lErr == nil && storedSignalPayloadMatchesACI(legacyPayload, incomingACI) {
				return legacyInboxID, nil
			}
			if lErr != nil && !errors.Is(lErr, sql.ErrNoRows) {
				return "", fmt.Errorf("append inbox %q: check legacy signal dedupe key: %w", record.InboxID, lErr)
			}
		}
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
	if err := r.store.db.QueryRowContext(
		ctx, inboxByDedupeKeyQuery, record.AccountID, record.DedupeKey,
	).Scan(&existingID); err != nil {
		return "", fmt.Errorf(
			"append inbox %q: read existing deduplicated row: %w",
			record.InboxID,
			err,
		)
	}
	return existingID, nil
}

// legacySignalCombinedDedupeKey decomposes a combined-field Signal dedupe key
// ("env:<phone>:<aci>:<ts>") into the pre-upgrade key ("env:<phone>:<ts>") and
// explicit ACI so WAL replays across upgrades deduplicate identical envelopes
// without collapsing distinct ACIs sharing the same phone.
func legacySignalCombinedDedupeKey(dedupeKey string) (legacyKey, aci string, ok bool) {
	rest, hasPrefix := strings.CutPrefix(strings.TrimSpace(dedupeKey), "env:")
	if !hasPrefix {
		return "", "", false
	}
	parts := strings.Split(rest, ":")
	if len(parts) != 3 || !strings.HasPrefix(parts[0], "+") || parts[1] == "" || strings.HasPrefix(parts[1], "+") || parts[2] == "" {
		return "", "", false
	}
	return "env:" + parts[0] + ":" + parts[2], parts[1], true
}

func storedSignalPayloadMatchesACI(payload []byte, targetACI string) bool {
	if len(payload) == 0 || strings.TrimSpace(targetACI) == "" {
		return false
	}
	var frame struct {
		Line json.RawMessage `json:"line"`
	}
	if err := json.Unmarshal(payload, &frame); err != nil || len(frame.Line) == 0 {
		return false
	}
	var probe struct {
		Envelope struct {
			SourceServiceID string `json:"sourceServiceId"`
			SourceUUID      string `json:"sourceUuid"`
		} `json:"envelope"`
		Result *struct {
			Envelope struct {
				SourceServiceID string `json:"sourceServiceId"`
				SourceUUID      string `json:"sourceUuid"`
			} `json:"envelope"`
		} `json:"result"`
	}
	if err := json.Unmarshal(frame.Line, &probe); err != nil {
		return false
	}
	storedACI := strings.TrimSpace(probe.Envelope.SourceServiceID)
	if storedACI == "" {
		storedACI = strings.TrimSpace(probe.Envelope.SourceUUID)
	}
	if storedACI == "" && probe.Result != nil {
		storedACI = strings.TrimSpace(probe.Result.Envelope.SourceServiceID)
		if storedACI == "" {
			storedACI = strings.TrimSpace(probe.Result.Envelope.SourceUUID)
		}
	}
	return storedACI != "" && strings.EqualFold(storedACI, strings.TrimSpace(targetACI))
}

// GetInboxRecord returns the durable inbox record for inboxID, or ErrNotFound.
func (r *MessageRepository) GetInboxRecord(ctx context.Context, inboxID string) (InboxRecord, error) {
	row := r.store.db.QueryRowContext(ctx, `
		SELECT `+inboxColumns+`
		FROM inbox
		WHERE inbox_id = ?
	`, inboxID)
	rec, err := scanInboxRecord(row)
	if errors.Is(err, sql.ErrNoRows) {
		return InboxRecord{}, ErrNotFound
	}
	if err != nil {
		return InboxRecord{}, fmt.Errorf("get inbox record %q: %w", inboxID, err)
	}
	return rec, nil
}

// HasNewerProcessedSignalInbox reports whether a processed Signal inbox frame
// for accountID already exists at a strictly higher generation or later
// received_at_ms timestamp than the candidate frame.
func (r *MessageRepository) HasNewerProcessedSignalInbox(
	ctx context.Context,
	accountID string,
	generation int64,
	receivedAtMS int64,
) (bool, error) {
	var exists bool
	err := r.store.db.QueryRowContext(ctx, `
		SELECT EXISTS(
			SELECT 1
			FROM inbox
			WHERE account_id = ?
				AND codec = 'signal.jsonrpc'
				AND processed_at_ms IS NOT NULL
				AND (
					(? > 0 AND generation > ?)
					OR (? > 0 AND received_at_ms > ?)
				)
		)
	`, accountID, generation, generation, receivedAtMS, receivedAtMS).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("check newer processed signal inbox: %w", err)
	}
	return exists, nil
}

// FindSignalIncomingTargetByAuthorACI locates a unique incoming Signal message
// in conversationID (matching remoteConversationID) at occurredAtMS that was
// originally stored under an E.164 sender identity (before phone ambiguity
// arose) when durable inbox provenance proves the original incoming data
// message envelope belonged to remoteConversationID and carried authorACI.
// ErrAmbiguousSignalTarget reports that multiple distinct Signal messages
// matched an ACI or edit-timestamp lookup and the caller must fail closed.
var ErrAmbiguousSignalTarget = errors.New("ambiguous signal target")

func (r *MessageRepository) FindSignalIncomingTargetByAuthorACI(
	ctx context.Context,
	accountID string,
	conversationID string,
	remoteConversationID string,
	authorACI string,
	occurredAtMS int64,
) (Message, bool, error) {
	accountID = strings.TrimSpace(accountID)
	conversationID = strings.TrimSpace(conversationID)
	remoteConversationID = strings.TrimSpace(remoteConversationID)
	authorACI = strings.ToLower(strings.TrimSpace(authorACI))
	if r == nil || r.store == nil || r.store.db == nil || accountID == "" || conversationID == "" || authorACI == "" || strings.HasPrefix(authorACI, "+") || occurredAtMS <= 0 {
		return Message{}, false, nil
	}
	matchedByID := make(map[string]Message)
	// 1. Indexed direct lookup via messages.signal_author_aci (covers both live
	//    and migrated Desktop phone-keyed rows without needing inbox frames).
	directRows, err := r.store.db.QueryContext(ctx, `
		SELECT `+messageColumns+`
		FROM messages
		WHERE account_id = ?
			AND conversation_id = ?
			AND signal_author_aci IS NOT NULL
			AND signal_author_aci = ?
			AND occurred_at_ms = ?
			AND direction = 'incoming'
			AND remote_message_id NOT LIKE 'missing-edit:%'
			AND trim(remote_message_id) NOT LIKE 'received:%'
		ORDER BY message_id ASC
		LIMIT 2
	`, accountID, conversationID, authorACI, occurredAtMS)
	if err != nil {
		return Message{}, false, fmt.Errorf("find signal incoming target by signal_author_aci: %w", err)
	}
	for directRows.Next() {
		msg, scanErr := scanMessage(directRows)
		if scanErr != nil {
			directRows.Close()
			return Message{}, false, fmt.Errorf("scan signal incoming target by signal_author_aci: %w", scanErr)
		}
		matchedByID[msg.MessageID] = msg
	}
	if err := directRows.Err(); err != nil {
		directRows.Close()
		return Message{}, false, fmt.Errorf("iterate signal incoming target by signal_author_aci: %w", err)
	}
	directRows.Close()
	if len(matchedByID) > 1 {
		return Message{}, false, ErrAmbiguousSignalTarget
	}

	// 2. Fallback for pre-0015 phone-keyed incoming rows whose durable
	//    signal_author_aci column is still NULL: check durable inbox frames.
	if remoteConversationID != "" {
		rows, err := r.store.db.QueryContext(ctx, `
			SELECT
				`+prefixedMessageColumns("m")+`,
				i.canonical_value
			FROM messages AS m
			JOIN identities AS i
				ON i.identity_id = m.sender_identity_id
				AND i.account_id = m.account_id
			WHERE m.account_id = ?
				AND m.conversation_id = ?
				AND m.occurred_at_ms = ?
				AND m.direction = 'incoming'
				AND m.signal_author_aci IS NULL
				AND m.remote_message_id NOT LIKE 'missing-edit:%'
				AND trim(m.remote_message_id) NOT LIKE 'received:%'
				AND i.kind = 'e164'
			ORDER BY m.message_id ASC
		`, accountID, conversationID, occurredAtMS)
		if err != nil {
			return Message{}, false, fmt.Errorf("find signal incoming target by author ACI: %w", err)
		}
		type candidate struct {
			msg   Message
			phone string
		}
		var candidates []candidate
		for rows.Next() {
			var (
				msg   Message
				phone string
			)
			if err := rows.Scan(
				&msg.MessageID,
				&msg.ConversationID,
				&msg.AccountID,
				&msg.RemoteMessageID,
				&msg.SenderIdentityID,
				&msg.Direction,
				&msg.Body,
				&msg.ReplyToRemoteID,
				&msg.LegacySendStatus,
				&msg.SignalAuthorACI,
				&msg.SignalLastEditAtMS,
				&msg.State,
				&msg.OccurredAtMS,
				&msg.CreatedAtMS,
				&msg.UpdatedAtMS,
				&phone,
			); err != nil {
				rows.Close()
				return Message{}, false, fmt.Errorf("scan signal incoming target candidate: %w", err)
			}
			candidates = append(candidates, candidate{msg: msg, phone: strings.TrimSpace(phone)})
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return Message{}, false, fmt.Errorf("iterate signal incoming target candidates: %w", err)
		}
		rows.Close()

		for i := range candidates {
			cand := &candidates[i]
			if _, already := matchedByID[cand.msg.MessageID]; already {
				continue
			}
			if cand.phone == "" {
				continue
			}
			expectedPhoneRemoteID := v2keys.SignalIncomingSourceID(remoteConversationID, cand.phone, occurredAtMS)
			if cand.msg.RemoteMessageID != expectedPhoneRemoteID {
				continue
			}
			proven, pErr := r.signalInboxProvesAuthorACI(ctx, accountID, remoteConversationID, cand.phone, authorACI, occurredAtMS)
			if pErr != nil {
				return Message{}, false, pErr
			}
			if proven {
				matchedByID[cand.msg.MessageID] = cand.msg
				if len(matchedByID) > 1 {
					return Message{}, false, ErrAmbiguousSignalTarget
				}
			}
		}
	}
	if len(matchedByID) != 1 {
		return Message{}, false, nil
	}
	for _, msg := range matchedByID {
		return msg, true, nil
	}
	return Message{}, false, nil
}

// ErrSignalAuthorConflict is returned when an upsert with a non-empty Signal
// author ACI targets an existing row that already carries a different durable
// author ACI.
var ErrSignalAuthorConflict = errors.New("signal author aci conflict")

func (r *MessageRepository) signalInboxProvesAuthorACI(
	ctx context.Context,
	accountID string,
	remoteConversationID string,
	phone string,
	authorACI string,
	occurredAtMS int64,
) (bool, error) {
	return signalInboxProvesAuthorACIQueryer(ctx, r.store.db, accountID, remoteConversationID, phone, authorACI, occurredAtMS)
}

func signalInboxProvesAuthorACIQueryer(
	ctx context.Context,
	q interface {
		QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	},
	accountID string,
	remoteConversationID string,
	phone string,
	authorACI string,
	occurredAtMS int64,
) (bool, error) {
	phone = strings.TrimSpace(phone)
	authorACI = strings.TrimSpace(authorACI)
	if phone == "" || authorACI == "" || occurredAtMS <= 0 {
		return false, nil
	}
	aciSpellings := []string{authorACI}
	if lower := strings.ToLower(authorACI); lower != authorACI {
		aciSpellings = append(aciSpellings, lower)
	}
	if upper := strings.ToUpper(authorACI); upper != authorACI {
		aciSpellings = append(aciSpellings, upper)
	}
	// Exact O(1) inbox_dedupe_uq point lookups only; migration 0015 and live
	// ingest materialize durable signal_author_aci on messages for skewed
	// timestamps so misses never scan a phone's inbox history.
	for _, aciVal := range aciSpellings {
		for _, candidateKey := range []string{
			fmt.Sprintf("env:%s:%s:%d", phone, aciVal, occurredAtMS),
			fmt.Sprintf("env:%s:%d", aciVal, occurredAtMS),
		} {
			var payload []byte
			qErr := q.QueryRowContext(
				ctx,
				`SELECT payload FROM inbox WHERE account_id = ? AND dedupe_key = ? AND dedupe_key <> ''`,
				accountID,
				candidateKey,
			).Scan(&payload)
			if qErr == nil && storedSignalIncomingPayloadMatches(payload, remoteConversationID, phone, authorACI, occurredAtMS) {
				return true, nil
			}
			if qErr != nil && !errors.Is(qErr, sql.ErrNoRows) {
				return false, fmt.Errorf("probe signal inbox provenance: %w", qErr)
			}
		}
	}
	legacyKey := fmt.Sprintf("env:%s:%d", phone, occurredAtMS)
	var legacyPayload []byte
	qErr := q.QueryRowContext(
		ctx,
		`SELECT payload FROM inbox WHERE account_id = ? AND dedupe_key = ? AND dedupe_key <> ''`,
		accountID,
		legacyKey,
	).Scan(&legacyPayload)
	if qErr == nil && storedSignalIncomingPayloadMatches(legacyPayload, remoteConversationID, phone, authorACI, occurredAtMS) {
		return true, nil
	}
	if qErr != nil && !errors.Is(qErr, sql.ErrNoRows) {
		return false, fmt.Errorf("probe legacy signal inbox provenance: %w", qErr)
	}
	return false, nil
}

// FindSignalTargetByEditTimestamp resolves a Signal message in
// (accountID, conversationID) that has a recorded edit at editAtMS matching
// directionFilter and author criteria. When explicitACI is non-empty for
// incoming lookups, candidates with contradictory durable signal_author_aci
// or unproven bare phone identities are rejected. Returns
// ErrAmbiguousSignalTarget when multiple distinct messages match.
func (r *MessageRepository) FindSignalTargetByEditTimestamp(
	ctx context.Context,
	accountID string,
	conversationID string,
	remoteConversationID string,
	directionFilter MessageDirection,
	targetAuthor string,
	explicitACI string,
	editAtMS int64,
	allowSenderlessOutgoing bool,
	allowSenderlessComposite bool,
	outgoingAuthors []string,
) (Message, bool, error) {
	accountID = strings.TrimSpace(accountID)
	conversationID = strings.TrimSpace(conversationID)
	remoteConversationID = strings.TrimSpace(remoteConversationID)
	targetAuthor = strings.TrimSpace(targetAuthor)
	explicitACI = strings.ToLower(strings.TrimSpace(explicitACI))
	if strings.HasPrefix(explicitACI, "+") {
		explicitACI = ""
	}
	if r == nil || r.store == nil || r.store.db == nil || accountID == "" || conversationID == "" || editAtMS <= 0 {
		return Message{}, false, nil
	}
	if directionFilter == MessageDirectionIncoming && targetAuthor == "" && explicitACI == "" {
		return Message{}, false, nil
	}
	rows, err := r.store.db.QueryContext(ctx, `
		SELECT
			`+prefixedMessageColumns("m")+`,
			COALESCE(i.kind, ''),
			COALESCE(i.canonical_value, '')
		FROM signal_message_edits AS e
		CROSS JOIN messages AS m
			ON m.message_id = e.message_id
		LEFT JOIN identities AS i
			ON i.identity_id = m.sender_identity_id
			AND i.account_id = m.account_id
		WHERE e.account_id = ?
			AND e.conversation_id = ?
			AND e.edit_at_ms = ?
			AND m.remote_message_id NOT LIKE 'missing-edit:%'
			AND trim(m.remote_message_id) NOT LIKE 'received:%'
		ORDER BY e.message_id ASC
	`, accountID, conversationID, editAtMS)
	if err != nil {
		return Message{}, false, fmt.Errorf("find signal target by edit timestamp: %w", err)
	}
	type candidate struct {
		msg       Message
		identKind string
		identVal  string
	}
	var candidates []candidate
	for rows.Next() {
		var (
			msg       Message
			identKind string
			identVal  string
		)
		if err := rows.Scan(
			&msg.MessageID,
			&msg.ConversationID,
			&msg.AccountID,
			&msg.RemoteMessageID,
			&msg.SenderIdentityID,
			&msg.Direction,
			&msg.Body,
			&msg.ReplyToRemoteID,
			&msg.LegacySendStatus,
			&msg.SignalAuthorACI,
			&msg.SignalLastEditAtMS,
			&msg.State,
			&msg.OccurredAtMS,
			&msg.CreatedAtMS,
			&msg.UpdatedAtMS,
			&identKind,
			&identVal,
		); err != nil {
			rows.Close()
			return Message{}, false, fmt.Errorf("scan signal edit target candidate: %w", err)
		}
		candidates = append(candidates, candidate{
			msg:       msg,
			identKind: strings.TrimSpace(identKind),
			identVal:  strings.TrimSpace(identVal),
		})
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return Message{}, false, fmt.Errorf("iterate signal edit target candidates: %w", err)
	}
	rows.Close()
	if len(candidates) == 0 {
		return Message{}, false, nil
	}

	var matched *Message
	for i := range candidates {
		cand := &candidates[i]
		if directionFilter != "" && cand.msg.Direction != directionFilter {
			continue
		}
		isMatch := false
		if cand.msg.Direction == MessageDirectionOutgoing {
			if cand.msg.SenderIdentityID == nil || strings.TrimSpace(*cand.msg.SenderIdentityID) == "" {
				if isComp, owned := signalCompositeOwnedByAnySeed(remoteConversationID, cand.msg.RemoteMessageID, append([]string{targetAuthor}, outgoingAuthors...)); isComp {
					isMatch = allowSenderlessComposite && owned
				} else {
					isMatch = allowSenderlessOutgoing
				}
			} else if cand.identVal != "" {
				if targetAuthor != "" && strings.EqualFold(cand.identVal, targetAuthor) {
					isMatch = true
				}
				if !isMatch {
					for _, oa := range outgoingAuthors {
						if oa = strings.TrimSpace(oa); oa != "" && strings.EqualFold(cand.identVal, oa) {
							isMatch = true
							break
						}
					}
				}
			}
		} else {
			if explicitACI != "" {
				// Explicit ACI is present: durable signal_author_aci is
				// authoritative; never allow a bare phone match to override
				// contradictory or unproven ACI provenance.
				if cand.msg.SignalAuthorACI != nil {
					isMatch = strings.EqualFold(*cand.msg.SignalAuthorACI, explicitACI)
				} else if cand.identVal != "" && strings.EqualFold(cand.identVal, explicitACI) {
					isMatch = true
				} else if cand.identKind == "e164" && cand.identVal != "" && remoteConversationID != "" {
					expectedPhoneRemoteID := v2keys.SignalIncomingSourceID(remoteConversationID, cand.identVal, cand.msg.OccurredAtMS)
					if cand.msg.RemoteMessageID == expectedPhoneRemoteID {
						proven, pErr := r.signalInboxProvesAuthorACI(ctx, accountID, remoteConversationID, cand.identVal, explicitACI, cand.msg.OccurredAtMS)
						if pErr != nil {
							return Message{}, false, pErr
						}
						isMatch = proven
					}
				}
			} else if targetAuthor != "" {
				if cand.msg.SignalAuthorACI != nil && strings.EqualFold(*cand.msg.SignalAuthorACI, targetAuthor) {
					isMatch = true
				} else if cand.identVal != "" && strings.EqualFold(cand.identVal, targetAuthor) {
					isMatch = true
				}
			}
		}
		if !isMatch {
			continue
		}
		if matched != nil && matched.MessageID != cand.msg.MessageID {
			return Message{}, false, ErrAmbiguousSignalTarget
		}
		matched = &cand.msg
	}
	if matched == nil {
		return Message{}, false, nil
	}
	return *matched, true, nil
}

func storedSignalIncomingPayloadMatches(
	payload []byte,
	remoteConversationID string,
	expectedPhone string,
	targetACI string,
	occurredAtMS int64,
) bool {
	if len(payload) == 0 || strings.TrimSpace(targetACI) == "" || occurredAtMS <= 0 {
		return false
	}
	var frame struct {
		Line           json.RawMessage `json:"line"`
		ResolvedSource string          `json:"resolved_source"`
	}
	if err := json.Unmarshal(payload, &frame); err != nil || len(frame.Line) == 0 {
		return false
	}
	type signalEnvelopeProbe struct {
		SourceNumber    string `json:"sourceNumber"`
		SourceServiceID string `json:"sourceServiceId"`
		SourceUUID      string `json:"sourceUuid"`
		Timestamp       int64  `json:"timestamp"`
		DataMessage     *struct {
			Timestamp int64           `json:"timestamp"`
			Reaction  json.RawMessage `json:"reaction"`
			GroupInfo *struct {
				GroupID string `json:"groupId"`
			} `json:"groupInfo"`
		} `json:"dataMessage"`
	}
	var probe struct {
		Envelope signalEnvelopeProbe `json:"envelope"`
		Result   *struct {
			Envelope signalEnvelopeProbe `json:"envelope"`
		} `json:"result"`
	}
	if err := json.Unmarshal(frame.Line, &probe); err != nil {
		return false
	}
	env := probe.Envelope
	if env.DataMessage == nil && probe.Result != nil {
		env = probe.Result.Envelope
	}
	if env.DataMessage == nil {
		return false
	}
	// Reject reaction-only envelopes; provenance must come from the incoming
	// data message itself.
	if trimmedReaction := strings.TrimSpace(string(env.DataMessage.Reaction)); trimmedReaction != "" && trimmedReaction != "null" {
		return false
	}
	msgTS := env.DataMessage.Timestamp
	if msgTS == 0 {
		msgTS = env.Timestamp
	}
	if msgTS != occurredAtMS {
		return false
	}
	storedACI := strings.TrimSpace(env.SourceServiceID)
	if storedACI == "" {
		storedACI = strings.TrimSpace(env.SourceUUID)
	}
	if storedACI == "" || !strings.EqualFold(storedACI, strings.TrimSpace(targetACI)) {
		return false
	}
	// Verify the effective decoded source of the durable frame matches the
	// phone-keyed candidate message so an envelope resolved to an explicit ACI
	// (projected into signal:<aci> or under an ACI hash) can never prove
	// ownership of a phone-keyed row.
	effectiveSource := strings.TrimSpace(frame.ResolvedSource)
	if effectiveSource == "" {
		effectiveSource = strings.TrimSpace(env.SourceNumber)
	}
	if effectiveSource == "" || !strings.EqualFold(effectiveSource, strings.TrimSpace(expectedPhone)) {
		return false
	}
	storedGroupID := ""
	if env.DataMessage.GroupInfo != nil {
		storedGroupID = strings.TrimSpace(env.DataMessage.GroupInfo.GroupID)
	}
	if wantGroupID, isGroup := strings.CutPrefix(strings.TrimSpace(remoteConversationID), "signal-group:"); isGroup {
		return storedGroupID != "" && storedGroupID == strings.TrimSpace(wantGroupID)
	}
	if storedGroupID != "" {
		return false
	}
	wantDirectPeer := strings.TrimPrefix(strings.TrimSpace(remoteConversationID), "signal:")
	return strings.EqualFold(effectiveSource, wantDirectPeer)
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

// ParseSignalPendingACIReply parses a structured pending explicit-ACI reply
// reference ("signal-pending-aci:<aci>:<timestamp_ms>").
func ParseSignalPendingACIReply(remoteID string) (authorACI string, targetTS int64, ok bool) {
	rest, cut := strings.CutPrefix(strings.TrimSpace(remoteID), "signal-pending-aci:")
	if !cut {
		return "", 0, false
	}
	aciPart, tsPart, hasSep := strings.Cut(rest, ":")
	if !hasSep {
		return "", 0, false
	}
	aci := strings.ToLower(strings.TrimSpace(aciPart))
	if aci == "" || strings.HasPrefix(aci, "+") {
		return "", 0, false
	}
	ts, err := strconv.ParseInt(strings.TrimSpace(tsPart), 10, 64)
	if err != nil || ts <= 0 {
		return "", 0, false
	}
	return aci, ts, true
}

// FormatSignalPendingACIReply encodes an unresolved explicit-ACI quote target
// so later-arriving parents are revalidated against durable author ACI
// provenance and uniqueness rather than blindly matched by raw hash.
func FormatSignalPendingACIReply(authorACI string, targetTS int64) string {
	aci := strings.ToLower(strings.TrimSpace(authorACI))
	if aci == "" || strings.HasPrefix(aci, "+") || targetTS <= 0 {
		return ""
	}
	return "signal-pending-aci:" + aci + ":" + strconv.FormatInt(targetTS, 10)
}

// SignalAliasIndex holds a precomputed account-scoped bidirectional cross-kind
// Signal alias map (e164 <-> signal_aci) and active self-identity set so read
// batches can validate many pending Signal references in O(1) without rescanning
// identities per message.
type SignalAliasIndex struct {
	uniquePeer map[string]string
	selfKeys   map[string]bool
}

// UniquePeer returns the unique unambiguous bidirectional 1:1 cross-kind alias
// for canonicalValue, or "" when none or ambiguous.
func (idx *SignalAliasIndex) UniquePeer(canonicalValue string) string {
	if idx == nil {
		return ""
	}
	return idx.uniquePeer[strings.ToLower(strings.TrimSpace(canonicalValue))]
}

// IsSelf reports whether canonicalValue is an active self identity on the
// indexed account.
func (idx *SignalAliasIndex) IsSelf(canonicalValue string) bool {
	if idx == nil {
		return false
	}
	return idx.selfKeys[strings.ToLower(strings.TrimSpace(canonicalValue))]
}

// HasUniqueSelfClass reports whether canonicalValue (or its verified 1:1
// cross-kind peer) is an active self identity AND every active self identity on
// the account belongs to that single equivalence class. This prevents
// attributing senderless numeric/local-alias rows when unrelated self accounts
// are concurrently marked active.
func (idx *SignalAliasIndex) HasUniqueSelfClass(canonicalValue string) bool {
	if idx == nil || len(idx.selfKeys) == 0 {
		return false
	}
	norm := strings.ToLower(strings.TrimSpace(canonicalValue))
	if norm == "" {
		return false
	}
	peer := idx.uniquePeer[norm]
	matched := false
	for k := range idx.selfKeys {
		if k == norm || (peer != "" && k == peer) {
			matched = true
			continue
		}
		return false
	}
	return matched
}

// LoadSignalAliasIndex loads the bidirectional cross-kind alias graph and
// active self identities for accountID in a single pass.
func (s *Store) LoadSignalAliasIndex(ctx context.Context, accountID string) (*SignalAliasIndex, error) {
	idx := &SignalAliasIndex{
		uniquePeer: make(map[string]string),
		selfKeys:   make(map[string]bool),
	}
	accountID = strings.TrimSpace(accountID)
	if s == nil || s.db == nil || accountID == "" {
		return idx, nil
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT canonical_value, is_self, metadata_json
		FROM identities
		WHERE account_id = ?
	`, accountID)
	if err != nil {
		return nil, fmt.Errorf("load signal alias index: %w", err)
	}
	defer rows.Close()

	edges := make(map[string]map[string]bool)
	addCrossKindEdge := func(a, b string) {
		ak, bk := strings.ToLower(strings.TrimSpace(a)), strings.ToLower(strings.TrimSpace(b))
		if ak == "" || bk == "" || ak == bk {
			return
		}
		if strings.HasPrefix(ak, "+") == strings.HasPrefix(bk, "+") {
			return
		}
		if edges[ak] == nil {
			edges[ak] = make(map[string]bool)
		}
		edges[ak][bk] = true
		if edges[bk] == nil {
			edges[bk] = make(map[string]bool)
		}
		edges[bk][ak] = true
	}

	for rows.Next() {
		var (
			canon    string
			isSelf   int
			metaJSON string
		)
		if err := rows.Scan(&canon, &isSelf, &metaJSON); err != nil {
			return nil, fmt.Errorf("scan signal alias index: %w", err)
		}
		lowCanon := strings.ToLower(strings.TrimSpace(canon))
		if lowCanon != "" && isSelf != 0 {
			idx.selfKeys[lowCanon] = true
		}
		if strings.TrimSpace(metaJSON) == "" || metaJSON == "{}" {
			continue
		}
		var meta struct {
			SignalAliases []string `json:"signal_aliases"`
		}
		if err := json.Unmarshal([]byte(metaJSON), &meta); err != nil {
			continue
		}
		for _, alias := range meta.SignalAliases {
			addCrossKindEdge(canon, alias)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate signal alias index: %w", err)
	}
	for k, peers := range edges {
		if len(peers) != 1 {
			continue
		}
		for peer := range peers {
			if len(edges[peer]) == 1 {
				idx.uniquePeer[k] = peer
			}
		}
	}
	return idx, nil
}

// ResolveSignalPendingACIParent resolves an explicit-ACI reply reference
// ("signal-pending-aci:<aci>:<ts>") against the full conversation in SQLite
// using separate indexed lookups and the same four-tier precedence as
// immediate ingestion resolution:
//  1. Incoming originals at targetTS owned by authorACI
//  2. Incoming edits at targetTS owned by authorACI
//  3. Outgoing originals at targetTS (probed by authoritative remote ID) owned by authorACI
//  4. Outgoing edits at targetTS owned by authorACI (enforcing composite hash ownership)
//
// Excludes deleted rows, received:/missing-edit: placeholders, and
// excludeRemoteID (to prevent self-replies), and returns false on ambiguity at
// any tier without falling through.
func (r *MessageRepository) ResolveSignalPendingACIParent(
	ctx context.Context,
	accountID string,
	conversationID string,
	authorACI string,
	targetTS int64,
	excludeRemoteID string,
) (Message, bool, error) {
	return r.ResolveSignalPendingACIParentCached(ctx, accountID, conversationID, authorACI, targetTS, excludeRemoteID, nil)
}

// ResolveSignalPendingACIParentCached is ResolveSignalPendingACIParent reusing
// (and lazily populating on demand) a caller-owned per-account SignalAliasIndex
// map so read batches never scan identities per reference or when no outgoing
// candidate exists.
func (r *MessageRepository) ResolveSignalPendingACIParentCached(
	ctx context.Context,
	accountID string,
	conversationID string,
	authorACI string,
	targetTS int64,
	excludeRemoteID string,
	aliasCache map[string]*SignalAliasIndex,
) (Message, bool, error) {
	accountID = strings.TrimSpace(accountID)
	conversationID = strings.TrimSpace(conversationID)
	normACI := strings.ToLower(strings.TrimSpace(authorACI))
	excludeRemoteID = strings.TrimSpace(excludeRemoteID)
	if r == nil || r.store == nil || r.store.db == nil ||
		accountID == "" || conversationID == "" ||
		normACI == "" || strings.HasPrefix(normACI, "+") || targetTS <= 0 {
		return Message{}, false, nil
	}

	var bridgeKey string
	if err := r.store.db.QueryRowContext(ctx, `
		SELECT bridge_key
		FROM accounts
		WHERE account_id = ?
	`, accountID).Scan(&bridgeKey); errors.Is(err, sql.ErrNoRows) {
		return Message{}, false, nil
	} else if err != nil {
		return Message{}, false, fmt.Errorf("resolve signal pending ACI parent: load account: %w", err)
	}
	if !isSignalBridgeKey(bridgeKey) {
		return Message{}, false, nil
	}

	var remoteConversationID string
	if err := r.store.db.QueryRowContext(ctx, `
		SELECT remote_conversation_id
		FROM conversations
		WHERE account_id = ?
		  AND conversation_id = ?
	`, accountID, conversationID).Scan(&remoteConversationID); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return Message{}, false, fmt.Errorf("resolve signal pending ACI parent: load conversation: %w", err)
	}
	remoteConversationID = strings.TrimSpace(remoteConversationID)

	type pendingCandidate struct {
		msg         Message
		senderKind  string
		senderCanon string
	}
	scanPendingRows := func(rows *sql.Rows) ([]pendingCandidate, error) {
		var out []pendingCandidate
		seen := make(map[string]bool)
		for rows.Next() {
			var (
				msg             Message
				senderID        sql.NullString
				replyTo         sql.NullString
				legacyStatus    sql.NullString
				signalAuthorACI sql.NullString
				signalLastEdit  sql.NullInt64
				direction       string
				state           string
				senderKind      string
				senderCanon     string
			)
			if err := rows.Scan(
				&msg.MessageID,
				&msg.ConversationID,
				&msg.AccountID,
				&msg.RemoteMessageID,
				&senderID,
				&direction,
				&msg.Body,
				&replyTo,
				&legacyStatus,
				&signalAuthorACI,
				&signalLastEdit,
				&state,
				&msg.OccurredAtMS,
				&msg.CreatedAtMS,
				&msg.UpdatedAtMS,
				&senderKind,
				&senderCanon,
			); err != nil {
				return nil, err
			}
			if seen[msg.MessageID] {
				continue
			}
			seen[msg.MessageID] = true
			if senderID.Valid {
				v := senderID.String
				msg.SenderIdentityID = &v
			}
			msg.Direction = MessageDirection(direction)
			if replyTo.Valid {
				v := replyTo.String
				msg.ReplyToRemoteID = &v
			}
			if legacyStatus.Valid {
				v := legacyStatus.String
				msg.LegacySendStatus = &v
			}
			if signalAuthorACI.Valid {
				v := signalAuthorACI.String
				msg.SignalAuthorACI = &v
			}
			if signalLastEdit.Valid {
				v := signalLastEdit.Int64
				msg.SignalLastEditAtMS = &v
			}
			msg.State = MessageState(state)
			if excludeRemoteID != "" && msg.RemoteMessageID == excludeRemoteID {
				continue
			}
			out = append(out, pendingCandidate{
				msg:         msg,
				senderKind:  strings.TrimSpace(senderKind),
				senderCanon: strings.TrimSpace(senderCanon),
			})
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return out, nil
	}

	incomingMatchesACI := func(c pendingCandidate) (bool, error) {
		if c.msg.SignalAuthorACI != nil && strings.TrimSpace(*c.msg.SignalAuthorACI) != "" {
			return strings.EqualFold(strings.TrimSpace(*c.msg.SignalAuthorACI), normACI), nil
		}
		if strings.EqualFold(c.senderCanon, normACI) {
			return true, nil
		}
		if c.senderCanon != "" && c.senderKind != "e164" {
			return false, nil
		}
		if remoteConversationID != "" && c.msg.OccurredAtMS > 0 {
			for _, sp := range []string{normACI, strings.ToUpper(normACI)} {
				if c.msg.RemoteMessageID == v2keys.SignalIncomingSourceID(remoteConversationID, sp, c.msg.OccurredAtMS) {
					return true, nil
				}
			}
			if c.senderKind == "e164" && c.senderCanon != "" &&
				c.msg.RemoteMessageID == v2keys.SignalIncomingSourceID(remoteConversationID, c.senderCanon, c.msg.OccurredAtMS) {
				return r.signalInboxProvesAuthorACI(ctx, accountID, remoteConversationID, c.senderCanon, normACI, c.msg.OccurredAtMS)
			}
		}
		return false, nil
	}

	// Query 1: indexed original-send-time lookup via messages_conversation_time_idx.
	origRows, err := r.store.db.QueryContext(ctx, `
		SELECT
			m.message_id,
			m.conversation_id,
			m.account_id,
			m.remote_message_id,
			m.sender_identity_id,
			m.direction,
			m.body,
			m.reply_to_remote_id,
			m.legacy_send_status,
			m.signal_author_aci,
			m.signal_last_edit_at_ms,
			m.state,
			m.occurred_at_ms,
			m.created_at_ms,
			m.updated_at_ms,
			COALESCE(i.kind, ''),
			COALESCE(i.canonical_value, '')
		FROM messages AS m
		LEFT JOIN identities AS i
			ON i.identity_id = m.sender_identity_id
			AND i.account_id = m.account_id
		WHERE m.conversation_id = ?
		  AND m.occurred_at_ms = ?
		  AND m.account_id = ?
		  AND m.state != 'deleted'
		  AND m.remote_message_id NOT LIKE 'missing-edit:%'
		  AND trim(m.remote_message_id) NOT LIKE 'received:%'
		ORDER BY m.message_id ASC
	`, conversationID, targetTS, accountID)
	if err != nil {
		return Message{}, false, fmt.Errorf("resolve signal pending ACI parent (originals): %w", err)
	}
	origCandidates, scanErr := scanPendingRows(origRows)
	origRows.Close()
	if scanErr != nil {
		return Message{}, false, fmt.Errorf("scan signal pending ACI parent (originals): %w", scanErr)
	}

	var incomingOrigs []pendingCandidate
	for _, c := range origCandidates {
		if c.msg.Direction == MessageDirectionIncoming {
			incomingOrigs = append(incomingOrigs, c)
		}
	}

	// Tier 1: Incoming originals.
	var tier1 []Message
	for _, c := range incomingOrigs {
		ok, mErr := incomingMatchesACI(c)
		if mErr != nil {
			return Message{}, false, mErr
		}
		if ok {
			tier1 = append(tier1, c.msg)
			if len(tier1) > 1 {
				return Message{}, false, nil
			}
		}
	}
	if len(tier1) == 1 {
		return tier1[0], true, nil
	}

	// Query 2: indexed edit-time lookup via signal_message_edits_lookup_idx.
	editRows, err := r.store.db.QueryContext(ctx, `
		SELECT
			m.message_id,
			m.conversation_id,
			m.account_id,
			m.remote_message_id,
			m.sender_identity_id,
			m.direction,
			m.body,
			m.reply_to_remote_id,
			m.legacy_send_status,
			m.signal_author_aci,
			m.signal_last_edit_at_ms,
			m.state,
			m.occurred_at_ms,
			m.created_at_ms,
			m.updated_at_ms,
			COALESCE(i.kind, ''),
			COALESCE(i.canonical_value, '')
		FROM signal_message_edits AS e
		CROSS JOIN messages AS m
			ON m.message_id = e.message_id
		LEFT JOIN identities AS i
			ON i.identity_id = m.sender_identity_id
			AND i.account_id = m.account_id
		WHERE e.account_id = ?
		  AND e.conversation_id = ?
		  AND e.edit_at_ms = ?
		  AND m.state != 'deleted'
		  AND m.remote_message_id NOT LIKE 'missing-edit:%'
		  AND trim(m.remote_message_id) NOT LIKE 'received:%'
		ORDER BY e.message_id ASC
	`, accountID, conversationID, targetTS)
	if err != nil {
		return Message{}, false, fmt.Errorf("resolve signal pending ACI parent (edits): %w", err)
	}
	editCandidates, scanErr := scanPendingRows(editRows)
	editRows.Close()
	if scanErr != nil {
		return Message{}, false, fmt.Errorf("scan signal pending ACI parent (edits): %w", scanErr)
	}

	var incomingEdits, outgoingEdits []pendingCandidate
	for _, c := range editCandidates {
		switch c.msg.Direction {
		case MessageDirectionIncoming:
			incomingEdits = append(incomingEdits, c)
		case MessageDirectionOutgoing:
			outgoingEdits = append(outgoingEdits, c)
		}
	}

	// Tier 2: Incoming edits.
	var tier2 []Message
	for _, c := range incomingEdits {
		ok, mErr := incomingMatchesACI(c)
		if mErr != nil {
			return Message{}, false, mErr
		}
		if ok {
			tier2 = append(tier2, c.msg)
			if len(tier2) > 1 {
				return Message{}, false, nil
			}
		}
	}
	if len(tier2) == 1 {
		return tier2[0], true, nil
	}

	probeOutgoingByRemote := func(remoteID string) (pendingCandidate, bool, error) {
		remoteID = strings.TrimSpace(remoteID)
		if remoteID == "" || (excludeRemoteID != "" && remoteID == excludeRemoteID) {
			return pendingCandidate{}, false, nil
		}
		rows, qErr := r.store.db.QueryContext(ctx, `
			SELECT
				m.message_id,
				m.conversation_id,
				m.account_id,
				m.remote_message_id,
				m.sender_identity_id,
				m.direction,
				m.body,
				m.reply_to_remote_id,
				m.legacy_send_status,
				m.signal_author_aci,
				m.signal_last_edit_at_ms,
				m.state,
				m.occurred_at_ms,
				m.created_at_ms,
				m.updated_at_ms,
				COALESCE(i.kind, ''),
				COALESCE(i.canonical_value, '')
			FROM messages AS m
			LEFT JOIN identities AS i
				ON i.identity_id = m.sender_identity_id
				AND i.account_id = m.account_id
			WHERE m.account_id = ?
			  AND m.conversation_id = ?
			  AND m.remote_message_id = ?
			  AND m.state != 'deleted'
			  AND m.remote_message_id NOT LIKE 'missing-edit:%'
			  AND trim(m.remote_message_id) NOT LIKE 'received:%'
			LIMIT 1
		`, accountID, conversationID, remoteID)
		if qErr != nil {
			return pendingCandidate{}, false, qErr
		}
		cands, sErr := scanPendingRows(rows)
		rows.Close()
		if sErr != nil {
			return pendingCandidate{}, false, sErr
		}
		if len(cands) == 0 {
			return pendingCandidate{}, false, nil
		}
		return cands[0], true, nil
	}

	// Fast indexed outgoing-candidate probes before loading the account alias
	// index: absent incoming references, incoming-only numeric collisions, and
	// self-excluded composites skip identities entirely.
	tsStr := strconv.FormatInt(targetTS, 10)
	numericCand, numericFound, numErr := probeOutgoingByRemote(tsStr)
	if numErr != nil {
		return Message{}, false, fmt.Errorf("resolve signal pending ACI parent (outgoing numeric): %w", numErr)
	}
	numericIsOutgoing := numericFound && numericCand.msg.Direction == MessageDirectionOutgoing
	var (
		aliasCand  pendingCandidate
		aliasFound bool
	)
	if remoteConversationID != "" {
		localAlias := v2keys.SignalLocalAlias(remoteConversationID, targetTS)
		var aErr error
		aliasCand, aliasFound, aErr = probeOutgoingByRemote(localAlias)
		if aErr != nil {
			return Message{}, false, fmt.Errorf("resolve signal pending ACI parent (outgoing alias): %w", aErr)
		}
	}
	aliasIsOutgoing := aliasFound && aliasCand.msg.Direction == MessageDirectionOutgoing
	hasCompositeCandidate := false
	if remoteConversationID != "" {
		cRows, cErr := r.store.db.QueryContext(ctx, `
			SELECT remote_message_id
			FROM messages
			WHERE account_id = ?
			  AND conversation_id = ?
			  AND remote_message_id >= ?
			  AND remote_message_id < ?
			  AND direction = 'outgoing'
			  AND state != 'deleted'
			LIMIT 2
		`, accountID, conversationID, tsStr+":", tsStr+";")
		if cErr != nil {
			return Message{}, false, fmt.Errorf("resolve signal pending ACI parent (probe outgoing composites): %w", cErr)
		}
		for cRows.Next() {
			var compID string
			if sErr := cRows.Scan(&compID); sErr != nil {
				cRows.Close()
				return Message{}, false, fmt.Errorf("resolve signal pending ACI parent (scan outgoing composite): %w", sErr)
			}
			if excludeRemoteID == "" || compID != excludeRemoteID {
				hasCompositeCandidate = true
				break
			}
		}
		if err := cRows.Err(); err != nil {
			cRows.Close()
			return Message{}, false, fmt.Errorf("resolve signal pending ACI parent (iterate outgoing composites): %w", err)
		}
		cRows.Close()
	}
	if !numericIsOutgoing && !aliasIsOutgoing && !hasCompositeCandidate && len(outgoingEdits) == 0 {
		return Message{}, false, nil
	}

	var aliasIndex *SignalAliasIndex
	if aliasCache != nil {
		aliasIndex = aliasCache[accountID]
	}
	if aliasIndex == nil {
		var idxErr error
		aliasIndex, idxErr = r.store.LoadSignalAliasIndex(ctx, accountID)
		if idxErr != nil {
			return Message{}, false, fmt.Errorf("resolve signal pending ACI parent: %w", idxErr)
		}
		if aliasCache != nil {
			aliasCache[accountID] = aliasIndex
		}
	}
	verifiedAlias := aliasIndex.UniquePeer(normACI)
	isSelfMember := aliasIndex.IsSelf(normACI) || (verifiedAlias != "" && aliasIndex.IsSelf(verifiedAlias))
	hasUniqueSelfClass := aliasIndex.HasUniqueSelfClass(normACI)
	authorSeeds := []string{normACI}
	if verifiedAlias != "" {
		authorSeeds = append(authorSeeds, verifiedAlias)
	}

	outgoingOwnedByACI := func(c pendingCandidate) bool {
		if c.msg.SenderIdentityID != nil && strings.TrimSpace(*c.msg.SenderIdentityID) != "" {
			if strings.EqualFold(c.senderCanon, normACI) {
				return true
			}
			if verifiedAlias != "" && strings.EqualFold(c.senderCanon, verifiedAlias) {
				return true
			}
			return false
		}
		// Enforce composite hash ownership on senderless outgoing composites
		// (matching FindSignalTargetByEditTimestamp) so a displaced account's
		// senderless composite is never attributed to the active self account,
		// while preserving verified composite evidence even if multiple self
		// identities exist. Unproven senderless numeric/local-alias rows require
		// a single verified self-equivalence class.
		if isComp, owned := signalCompositeOwnedByAnySeed(remoteConversationID, c.msg.RemoteMessageID, authorSeeds); isComp {
			return isSelfMember && owned
		}
		return hasUniqueSelfClass
	}

	// Tier 3: Outgoing originals probed by authoritative natural-key remote ID
	// (independent of occurred_at_ms, because optimistic sends retain enqueue
	// time after confirmation replaces remote_message_id with the Signal
	// timestamp). Checks verified composites and numeric tsStr before localAlias.
	matchedAuth := make(map[string]Message)
	if hasCompositeCandidate && remoteConversationID != "" {
		seenComposite := make(map[string]bool)
		for _, seed := range authorSeeds {
			for _, sp := range []string{seed, strings.ToLower(seed), strings.ToUpper(seed)} {
				compRemote := tsStr + ":" + v2keys.SignalIncomingSourceID(remoteConversationID, sp, targetTS)
				if seenComposite[compRemote] {
					continue
				}
				seenComposite[compRemote] = true
				cand, found, pErr := probeOutgoingByRemote(compRemote)
				if pErr != nil {
					return Message{}, false, fmt.Errorf("resolve signal pending ACI parent (outgoing composite): %w", pErr)
				}
				if found && cand.msg.Direction == MessageDirectionOutgoing && outgoingOwnedByACI(cand) {
					matchedAuth[cand.msg.MessageID] = cand.msg
				}
			}
		}
	}
	displacedNumeric := false
	if numericFound {
		if numericIsOutgoing && outgoingOwnedByACI(numericCand) {
			matchedAuth[numericCand.msg.MessageID] = numericCand.msg
		} else {
			displacedNumeric = true
		}
	}
	if len(matchedAuth) > 1 {
		return Message{}, false, nil
	}
	if len(matchedAuth) == 1 {
		for _, m := range matchedAuth {
			return m, true, nil
		}
	}
	if aliasIsOutgoing {
		hasSender := aliasCand.msg.SenderIdentityID != nil && strings.TrimSpace(*aliasCand.msg.SenderIdentityID) != ""
		if (hasSender || (!displacedNumeric && hasUniqueSelfClass)) && outgoingOwnedByACI(aliasCand) {
			return aliasCand.msg, true, nil
		}
	}

	// Tier 4: Outgoing edits.
	var tier4 []Message
	for _, c := range outgoingEdits {
		if outgoingOwnedByACI(c) {
			tier4 = append(tier4, c.msg)
			if len(tier4) > 1 {
				return Message{}, false, nil
			}
		}
	}
	if len(tier4) == 1 {
		return tier4[0], true, nil
	}
	return Message{}, false, nil
}

// VerifiedSignalCrossKindAlias returns the unique unambiguous bidirectional 1:1
// cross-kind Signal alias (e164 <-> signal_aci) for canonicalValue on accountID,
// or "" when none or ambiguous.
func (s *Store) VerifiedSignalCrossKindAlias(accountID, canonicalValue string) (string, error) {
	key := strings.ToLower(strings.TrimSpace(canonicalValue))
	if key == "" || strings.TrimSpace(accountID) == "" {
		return "", nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	edges, err := loadSignalCrossKindAliasEdgesTx(context.Background(), tx, accountID)
	if err != nil {
		return "", err
	}
	peers := edges[key]
	if len(peers) != 1 {
		return "", nil
	}
	for peer := range peers {
		if len(edges[peer]) == 1 {
			return peer, nil
		}
	}
	return "", nil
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
	disp, err := r.upsertMessage(ctx, tx, message, nowMS)
	if err != nil {
		return err
	}
	if disp.allowSignalEditTimes {
		if err := r.recordSignalEditTimes(ctx, tx, message, projection.SignalEditTimesMS); err != nil {
			return fmt.Errorf("import message %q: %w", message.MessageID, err)
		}
	}
	if disp.allowAttachments {
		if err := r.recordProjectionAttachments(ctx, tx, message, projection.Attachments, "import message"); err != nil {
			return err
		}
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
			signal_author_aci,
			signal_last_edit_at_ms,
			state,
			occurred_at_ms,
			created_at_ms,
			updated_at_ms
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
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
		nullableLowerTrimmedString(message.SignalAuthorACI),
		nullablePositiveInt64(message.SignalLastEditAtMS),
		message.State,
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
		if _, err := r.upsertMessage(ctx, tx, message, processedAtMS.Int64); err != nil {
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
	disp, err := r.upsertMessage(ctx, tx, message, nowMS)
	if err != nil {
		return err
	}
	if disp.allowAttachments {
		if err := r.recordProjectionAttachments(ctx, tx, message, projection.Attachments, "project message"); err != nil {
			return err
		}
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

type projectionDisposition struct {
	contentApplied       bool
	allowAttachments     bool
	allowSignalEditTimes bool
}

func parseSignalCompositeRemoteID(remoteID string) (int64, string, bool) {
	trimmed := strings.TrimSpace(remoteID)
	before, suffix, ok := strings.Cut(trimmed, ":")
	if !ok || before == "" || suffix == "" {
		return 0, "", false
	}
	ts, ok := parsePositiveSignalTimestamp(before)
	if !ok || !v2keys.IsSignalIncomingSourceID(suffix) {
		return 0, "", false
	}
	return ts, suffix, true
}

// SignalCompositeOwnedByAnySeed reports whether remoteID is a composite
// Signal outgoing fallback ID (`<ts>:<hash>`) and, if so, whether its hash
// matches any candidate seed for remoteConvID.
func SignalCompositeOwnedByAnySeed(remoteConvID, remoteID string, seeds []string) (bool, bool) {
	return signalCompositeOwnedByAnySeed(remoteConvID, remoteID, seeds)
}

func signalCompositeOwnedByAnySeed(remoteConvID, remoteID string, seeds []string) (bool, bool) {
	ts, suffix, ok := parseSignalCompositeRemoteID(remoteID)
	if !ok {
		return false, false
	}
	if strings.TrimSpace(remoteConvID) == "" {
		return true, false
	}
	for _, seed := range seeds {
		if seed = strings.TrimSpace(seed); seed != "" &&
			v2keys.SignalCompositeHashMatchesSeed(remoteConvID, seed, ts, suffix) {
			return true, true
		}
	}
	return true, false
}

func nullableStringFromPtr(value *string) sql.NullString {
	if value == nil {
		return sql.NullString{}
	}
	trimmed := strings.TrimSpace(*value)
	if trimmed == "" {
		return sql.NullString{}
	}
	return sql.NullString{String: trimmed, Valid: true}
}

func (r *MessageRepository) upsertMessage(
	ctx context.Context,
	tx *sql.Tx,
	message Message,
	nowMS int64,
) (projectionDisposition, error) {
	var accountBridgeKey string
	if err := tx.QueryRowContext(ctx, `SELECT bridge_key FROM accounts WHERE account_id = ?`, message.AccountID).Scan(&accountBridgeKey); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return projectionDisposition{}, fmt.Errorf("upsert message %q: read account bridge key: %w", message.MessageID, err)
	}
	isSignal := isSignalBridgeKey(accountBridgeKey)

	var (
		exExists         bool
		exMessageID      string
		exDirection      MessageDirection
		exSenderID       sql.NullString
		exAuthorACI      sql.NullString
		exState          MessageState
		exSignalEditAtMS sql.NullInt64
		exBody           string
	)
	checkErr := tx.QueryRowContext(ctx, `
		SELECT message_id, direction, sender_identity_id, signal_author_aci, state, signal_last_edit_at_ms, body
		FROM messages
		WHERE account_id = ?
		  AND conversation_id = ?
		  AND remote_message_id = ?
	`, message.AccountID, message.ConversationID, message.RemoteMessageID).Scan(
		&exMessageID,
		&exDirection,
		&exSenderID,
		&exAuthorACI,
		&exState,
		&exSignalEditAtMS,
		&exBody,
	)
	if checkErr == nil {
		exExists = true
	} else if !errors.Is(checkErr, sql.ErrNoRows) {
		return projectionDisposition{}, fmt.Errorf("upsert message %q: read existing row: %w", message.MessageID, checkErr)
	}

	if exExists && message.SignalAuthorACI != nil {
		if incomingACI := strings.ToLower(strings.TrimSpace(*message.SignalAuthorACI)); incomingACI != "" &&
			exAuthorACI.Valid && strings.TrimSpace(exAuthorACI.String) != "" &&
			!strings.EqualFold(strings.TrimSpace(exAuthorACI.String), incomingACI) {
			return projectionDisposition{}, fmt.Errorf(
				"upsert message (%q, %q, %q): %w (existing %q != incoming %q)",
				message.AccountID,
				message.ConversationID,
				message.RemoteMessageID,
				ErrSignalAuthorConflict,
				exAuthorACI.String,
				incomingACI,
			)
		}
	}

	if exExists {
		// Ensure an incoming sender_identity_id FK exists in this account
		// before taking any early-return disposition path so orphan or
		// cross-account sender errors always surface through SQLite.
		senderFKMissing := false
		inSender := nullableStringFromPtr(message.SenderIdentityID)
		if inSender.Valid {
			var senderOK int
			sErr := tx.QueryRowContext(ctx, `
				SELECT 1 FROM identities WHERE identity_id = ? AND account_id = ?
			`, inSender.String, message.AccountID).Scan(&senderOK)
			if errors.Is(sErr, sql.ErrNoRows) {
				senderFKMissing = true
			} else if sErr != nil {
				return projectionDisposition{}, fmt.Errorf("upsert message %q: check sender identity: %w", message.MessageID, sErr)
			}
		}

		if !senderFKMissing {
			// Reject stale active replays against an already-edited row on all
			// platforms without mutating content, attachments, or edit history.
			if exState == MessageStateEdited && message.State == MessageStateActive {
				return projectionDisposition{}, nil
			}
			if isSignal {
				inACI := nullableStringFromPtr(message.SignalAuthorACI)
				compatible, compErr := messageAuthorsCompatibleForMergeTx(
					ctx,
					tx,
					message.AccountID,
					exDirection,
					exSenderID,
					exAuthorACI,
					message.Direction,
					inSender,
					inACI,
				)
				if compErr != nil {
					return projectionDisposition{}, fmt.Errorf("upsert message %q: check sender ownership: %w", message.MessageID, compErr)
				}
				// Revalidate composite hash ownership transactionally whenever
				// an explicit outgoing sender targets a senderless composite
				// row: reject unverified composites (e.g. conflicting aliases)
				// while permitting affirmatively owned composites even when
				// unrelated active self identities coexist.
				if exDirection == MessageDirectionOutgoing && message.Direction == MessageDirectionOutgoing &&
					(!exSenderID.Valid || strings.TrimSpace(exSenderID.String) == "") &&
					inSender.Valid && strings.TrimSpace(inSender.String) != "" {
					if _, _, isComp := parseSignalCompositeRemoteID(message.RemoteMessageID); isComp {
						owned, oErr := outgoingSenderOwnsCompositeTx(
							ctx,
							tx,
							message.AccountID,
							message.ConversationID,
							inSender.String,
							message.RemoteMessageID,
						)
						if oErr != nil {
							return projectionDisposition{}, fmt.Errorf("upsert message %q: verify composite sender ownership: %w", message.MessageID, oErr)
						}
						compatible = owned
					}
				}
				// Never let a wrong-direction or incompatible-sender Signal
				// projection overwrite content, enrich signal_author_aci, write
				// attachments, or contribute signal_message_edits.
				if !compatible {
					return projectionDisposition{}, nil
				}

				// For an already-identified incoming Signal row, require
				// symmetric affirmative ownership proof before allowing a
				// projection to replace content, attach files, or advance the
				// watermark, and preserve the existing sender_identity_id if
				// omitted.
				hasAffirmativeCrossRep := false
				if exDirection == MessageDirectionIncoming && (exSenderID.Valid || exAuthorACI.Valid) {
					hasAffirmativeSender := exSenderID.Valid && inSender.Valid &&
						strings.TrimSpace(exSenderID.String) != "" &&
						strings.TrimSpace(exSenderID.String) == strings.TrimSpace(inSender.String)
					hasAffirmativeACI := exAuthorACI.Valid && inACI.Valid &&
						strings.TrimSpace(exAuthorACI.String) != "" &&
						strings.EqualFold(strings.TrimSpace(exAuthorACI.String), strings.TrimSpace(inACI.String))
					if !inSender.Valid && !inACI.Valid {
						return projectionDisposition{}, nil
					}
					if !hasAffirmativeSender && !hasAffirmativeACI {
						// Cross-representation match (one side supplies only
						// sender_identity_id and the other supplies only
						// signal_author_aci): permit only when the identity's
						// canonical value directly matches the ACI or has an
						// unambiguous bidirectional 1:1 cross-kind alias edge.
						var checkSenderID, checkACI string
						if exAuthorACI.Valid && inSender.Valid && !inACI.Valid {
							checkSenderID = strings.TrimSpace(inSender.String)
							checkACI = strings.ToLower(strings.TrimSpace(exAuthorACI.String))
						} else if exSenderID.Valid && inACI.Valid && !inSender.Valid {
							checkSenderID = strings.TrimSpace(exSenderID.String)
							checkACI = strings.ToLower(strings.TrimSpace(inACI.String))
						}
						if checkSenderID != "" && checkACI != "" {
							var senderCanon string
							if cErr := tx.QueryRowContext(ctx, `
								SELECT canonical_value
								FROM identities
								WHERE identity_id = ? AND account_id = ?
							`, checkSenderID, message.AccountID).Scan(&senderCanon); cErr != nil && !errors.Is(cErr, sql.ErrNoRows) {
								return projectionDisposition{}, fmt.Errorf("upsert message %q: load sender canonical value: %w", message.MessageID, cErr)
							}
							lowCanon := strings.ToLower(strings.TrimSpace(senderCanon))
							if lowCanon != "" {
								if lowCanon == checkACI {
									hasAffirmativeCrossRep = true
								} else if strings.HasPrefix(lowCanon, "+") {
									aliasEdges, aErr := loadSignalCrossKindAliasEdgesTx(ctx, tx, message.AccountID)
									if aErr != nil {
										return projectionDisposition{}, fmt.Errorf("upsert message %q: load signal alias graph: %w", message.MessageID, aErr)
									}
									if peers := aliasEdges[lowCanon]; len(peers) == 1 && peers[checkACI] && len(aliasEdges[checkACI]) == 1 {
										hasAffirmativeCrossRep = true
									}
								}
							}
						}
						if !hasAffirmativeCrossRep {
							return projectionDisposition{}, nil
						}
					}
					if !inSender.Valid && exSenderID.Valid {
						preservedSender := exSenderID.String
						message.SenderIdentityID = &preservedSender
					}
				}

				// Determine whether sender ownership is affirmatively proven for
				// historical timestamp enrichment when content is rejected as
				// stale or unknown-order (requiring matching populated ACI,
				// matching populated sender_identity_id, verified 1:1 cross-rep
				// alias, or both self outgoing identities).
				affirmativeSameSender := false
				if exDirection == message.Direction {
					if exAuthorACI.Valid && inACI.Valid &&
						strings.TrimSpace(exAuthorACI.String) != "" &&
						strings.EqualFold(strings.TrimSpace(exAuthorACI.String), strings.TrimSpace(inACI.String)) {
						affirmativeSameSender = true
					} else if exSenderID.Valid && inSender.Valid &&
						strings.TrimSpace(exSenderID.String) != "" &&
						strings.TrimSpace(exSenderID.String) == strings.TrimSpace(inSender.String) {
						affirmativeSameSender = true
					} else if hasAffirmativeCrossRep {
						affirmativeSameSender = true
					} else if exDirection == MessageDirectionOutgoing && exSenderID.Valid && inSender.Valid && compatible {
						affirmativeSameSender = true
					}
				}

				if exState == MessageStateEdited && message.State == MessageStateEdited {
					// For Signal edited rows, protect an existing unknown-order
					// row (NULL watermark) against EVERY edited projection
					// (both dated and undated, with or without existing edit
					// history), protect dated edited rows against older/undated
					// projections, and never overwrite conflicting bodies or
					// existing attachments at equal watermarks.
					if !exSignalEditAtMS.Valid ||
						message.SignalLastEditAtMS == nil ||
						*message.SignalLastEditAtMS < exSignalEditAtMS.Int64 {
						return projectionDisposition{
							contentApplied:       false,
							allowAttachments:     false,
							allowSignalEditTimes: affirmativeSameSender,
						}, nil
					}
					if *message.SignalLastEditAtMS == exSignalEditAtMS.Int64 {
						if exDirection == MessageDirectionIncoming && !exAuthorACI.Valid && inACI.Valid &&
							strings.TrimSpace(inACI.String) != "" && affirmativeSameSender {
							if _, aErr := tx.ExecContext(ctx, `
								UPDATE messages
								SET signal_author_aci = ?
								WHERE message_id = ?
								  AND direction = 'incoming'
								  AND signal_author_aci IS NULL
							`, strings.ToLower(strings.TrimSpace(inACI.String)), exMessageID); aErr != nil {
								return projectionDisposition{}, fmt.Errorf("upsert message %q: enrich equal-watermark author ACI: %w", message.MessageID, aErr)
							}
						}
						if message.Body != exBody {
							return projectionDisposition{
								contentApplied:       false,
								allowAttachments:     false,
								allowSignalEditTimes: affirmativeSameSender,
							}, nil
						}
						var existingAttCount int
						if attErr := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM message_attachments WHERE message_id = ?`, exMessageID).Scan(&existingAttCount); attErr != nil {
							return projectionDisposition{}, fmt.Errorf("upsert message %q: check equal-watermark attachments: %w", message.MessageID, attErr)
						}
						return projectionDisposition{
							contentApplied:       false,
							allowAttachments:     existingAttCount == 0,
							allowSignalEditTimes: affirmativeSameSender,
						}, nil
					}
				}
			}
		}
	}

	replyToRemote := message.ReplyToRemoteID
	if replyToRemote != nil && strings.TrimSpace(*replyToRemote) == strings.TrimSpace(message.RemoteMessageID) {
		replyToRemote = nil
	}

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
			signal_author_aci,
			signal_last_edit_at_ms,
			state,
			occurred_at_ms,
			created_at_ms,
			updated_at_ms
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(account_id, conversation_id, remote_message_id) DO UPDATE SET
			sender_identity_id = excluded.sender_identity_id,
			direction = excluded.direction,
			body = excluded.body,
			reply_to_remote_id = excluded.reply_to_remote_id,
			legacy_send_status = excluded.legacy_send_status,
			signal_author_aci = CASE
				WHEN messages.direction = excluded.direction AND messages.direction = 'incoming'
				THEN COALESCE(messages.signal_author_aci, excluded.signal_author_aci)
				ELSE messages.signal_author_aci
			END,
			signal_last_edit_at_ms = CASE
				WHEN excluded.signal_last_edit_at_ms IS NULL THEN messages.signal_last_edit_at_ms
				WHEN messages.signal_last_edit_at_ms IS NULL THEN excluded.signal_last_edit_at_ms
				ELSE MAX(messages.signal_last_edit_at_ms, excluded.signal_last_edit_at_ms)
			END,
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
			OR (messages.direction = excluded.direction AND messages.direction = 'incoming' AND messages.signal_author_aci IS NULL AND excluded.signal_author_aci IS NOT NULL)
			OR (excluded.signal_last_edit_at_ms IS NOT NULL AND (messages.signal_last_edit_at_ms IS NULL OR excluded.signal_last_edit_at_ms > messages.signal_last_edit_at_ms))
		  )
	`,
		message.MessageID,
		message.ConversationID,
		message.AccountID,
		message.RemoteMessageID,
		message.SenderIdentityID,
		message.Direction,
		message.Body,
		replyToRemote,
		nullableTrimmedString(message.LegacySendStatus),
		nullableLowerTrimmedString(message.SignalAuthorACI),
		nullablePositiveInt64(message.SignalLastEditAtMS),
		message.State,
		message.OccurredAtMS,
		nowMS,
		nowMS,
	); err != nil {
		return projectionDisposition{}, r.mapMessageWriteError(ctx, tx, message, err)
	}
	return projectionDisposition{
		contentApplied:       true,
		allowAttachments:     true,
		allowSignalEditTimes: true,
	}, nil
}

func (r *MessageRepository) recordSignalEditTimes(
	ctx context.Context,
	tx *sql.Tx,
	message Message,
	editTimesMS []int64,
) error {
	if len(editTimesMS) == 0 {
		return nil
	}
	var (
		actualMessageID   string
		existingDirection string
		existingAuthorACI sql.NullString
	)
	if err := tx.QueryRowContext(ctx, `
		SELECT message_id, direction, signal_author_aci
		FROM messages
		WHERE account_id = ?
		  AND conversation_id = ?
		  AND remote_message_id = ?
	`, message.AccountID, message.ConversationID, message.RemoteMessageID).Scan(
		&actualMessageID,
		&existingDirection,
		&existingAuthorACI,
	); err != nil {
		return fmt.Errorf("lookup message for signal edit times: %w", err)
	}
	if existingDirection != string(message.Direction) {
		return nil
	}
	if message.SignalAuthorACI != nil {
		if inACI := strings.ToLower(strings.TrimSpace(*message.SignalAuthorACI)); inACI != "" &&
			existingAuthorACI.Valid && strings.TrimSpace(existingAuthorACI.String) != "" &&
			!strings.EqualFold(strings.TrimSpace(existingAuthorACI.String), inACI) {
			return nil
		}
	}
	for _, editAtMS := range editTimesMS {
		if editAtMS <= 0 {
			continue
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT OR IGNORE INTO signal_message_edits (
				account_id,
				conversation_id,
				message_id,
				edit_at_ms
			) VALUES (?, ?, ?, ?)
		`, message.AccountID, message.ConversationID, actualMessageID, editAtMS); err != nil {
			return fmt.Errorf("record signal edit timestamp %d: %w", editAtMS, err)
		}
	}
	return nil
}

func nullableLowerTrimmedString(value *string) any {
	if value == nil {
		return nil
	}
	trimmed := strings.ToLower(strings.TrimSpace(*value))
	if trimmed == "" {
		return nil
	}
	return trimmed
}

func nullablePositiveInt64(value *int64) any {
	if value == nil || *value <= 0 {
		return nil
	}
	return *value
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
	signal_author_aci,
	signal_last_edit_at_ms,
	state,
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
	` + alias + `.signal_author_aci,
	` + alias + `.signal_last_edit_at_ms,
	` + alias + `.state,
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
		&message.SignalAuthorACI,
		&message.SignalLastEditAtMS,
		&message.State,
		&message.OccurredAtMS,
		&message.CreatedAtMS,
		&message.UpdatedAtMS,
	)
	return message, err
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
