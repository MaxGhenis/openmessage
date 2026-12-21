package sqlite

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/v2keys"
)

// OutboxKind identifies the shape of an outbound intent.
type OutboxKind string

const (
	OutboxKindText     OutboxKind = "text"
	OutboxKindMedia    OutboxKind = "media"
	OutboxKindReaction OutboxKind = "reaction"
	OutboxKindRead     OutboxKind = "read"
)

// OutboxState is the persisted delivery state of an outbound intent.
type OutboxState string

const (
	OutboxQueued        OutboxState = "queued"
	OutboxDispatching   OutboxState = "dispatching"
	OutboxNotDispatched OutboxState = "not_dispatched"
	OutboxUncertain     OutboxState = "uncertain"
	OutboxConfirmed     OutboxState = "confirmed"
	OutboxStoreFailed   OutboxState = "store_failed"
	OutboxRejected      OutboxState = "rejected"
	OutboxCanceled      OutboxState = "canceled"
)

// EnqueueDisposition describes whether Enqueue inserted a new intent or
// returned the row already associated with its idempotency key.
type EnqueueDisposition string

const (
	EnqueueInserted EnqueueDisposition = "inserted"
	EnqueueExisting EnqueueDisposition = "existing"

	// Longer aliases keep call sites self-documenting when the shorter names
	// would be ambiguous next to other repository results.
	EnqueueDispositionInserted = EnqueueInserted
	EnqueueDispositionExisting = EnqueueExisting
)

// ExpectedTarget records the immutable recipient identity verified when an
// adopted Google outbound intent was created.
type ExpectedTarget struct {
	Kind                 ConversationKind `json:"kind"`
	RemoteConversationID string           `json:"remote_conversation_id"`
	PeerIdentityIDs      []string         `json:"peer_identity_ids"`
	PeerKeys             []string         `json:"peer_keys,omitempty"`
	SelfKeys             []string         `json:"self_keys,omitempty"`
	SelfIdentityIDs      []string         `json:"self_identity_ids,omitempty"`
	ExactPeers           bool             `json:"exact_peers,omitempty"`
}

func filterPeerIDMapExcluding(peers map[string]struct{}, exclude []string) map[string]struct{} {
	if len(exclude) == 0 || len(peers) == 0 {
		return peers
	}
	skip := make(map[string]struct{}, len(exclude))
	for _, id := range exclude {
		skip[id] = struct{}{}
	}
	filtered := make(map[string]struct{}, len(peers))
	for id := range peers {
		if _, drop := skip[id]; !drop {
			filtered[id] = struct{}{}
		}
	}
	return filtered
}

func filterExpectedPeerIDs(peerIDs []string, learnedSelfIDs map[string]struct{}) []string {
	if len(peerIDs) == 0 || len(learnedSelfIDs) == 0 {
		return peerIDs
	}
	filtered := make([]string, 0, len(peerIDs))
	for _, id := range peerIDs {
		if _, isSelf := learnedSelfIDs[id]; !isSelf {
			filtered = append(filtered, id)
		}
	}
	return filtered
}

func expectedTargetMatchesCurrent(
	target *ExpectedTarget,
	currentKind ConversationKind,
	currentRemoteID string,
	currentPeers map[string]struct{},
	learnedSelfIDs map[string]struct{},
) bool {
	if target == nil {
		return true
	}
	if target.Kind != "" && currentKind != target.Kind {
		return false
	}
	effectivePeers := filterPeerIDMapExcluding(currentPeers, target.SelfIdentityIDs)
	expectedPeerIDs := filterExpectedPeerIDs(target.PeerIdentityIDs, learnedSelfIDs)
	if len(target.PeerIdentityIDs) > 0 && len(expectedPeerIDs) == 0 {
		return false
	}
	if target.ExactPeers {
		if target.RemoteConversationID != "" && currentRemoteID != target.RemoteConversationID {
			return false
		}
		if len(expectedPeerIDs) > 0 && !peerIDSetExactMatch(expectedPeerIDs, effectivePeers) {
			return false
		}
		return true
	}
	if len(expectedPeerIDs) == 0 {
		return true
	}
	expectedPeers := make(map[string]struct{}, len(expectedPeerIDs))
	for _, id := range expectedPeerIDs {
		expectedPeers[id] = struct{}{}
	}
	return !googleRosterInvalidatesPendingSends(currentKind, expectedPeers, effectivePeers)
}

func marshalExpectedTarget(target *ExpectedTarget) (*string, error) {
	if target == nil {
		return nil, nil
	}
	normalized := *target
	if len(target.PeerIdentityIDs) > 0 {
		normalized.PeerIdentityIDs = append([]string(nil), target.PeerIdentityIDs...)
		sort.Strings(normalized.PeerIdentityIDs)
	}
	if len(target.PeerKeys) > 0 {
		normalized.PeerKeys = append([]string(nil), target.PeerKeys...)
		sort.Strings(normalized.PeerKeys)
	}
	if len(target.SelfKeys) > 0 {
		normalized.SelfKeys = append([]string(nil), target.SelfKeys...)
		sort.Strings(normalized.SelfKeys)
	}
	if len(target.SelfIdentityIDs) > 0 {
		normalized.SelfIdentityIDs = append([]string(nil), target.SelfIdentityIDs...)
		sort.Strings(normalized.SelfIdentityIDs)
	}
	raw, err := json.Marshal(normalized)
	if err != nil {
		return nil, fmt.Errorf("marshal expected target: %w", err)
	}
	text := string(raw)
	return &text, nil
}

// ParseExpectedTarget decodes a persisted expected_target_json payload.
func ParseExpectedTarget(raw *string) (*ExpectedTarget, error) {
	if raw == nil || strings.TrimSpace(*raw) == "" {
		return nil, nil
	}
	var target ExpectedTarget
	if err := json.Unmarshal([]byte(*raw), &target); err != nil {
		return nil, fmt.Errorf("parse expected target: %w", err)
	}
	return &target, nil
}

// ExpectedTarget decodes the item's persisted expected_target_json, if any.
func (o OutboxItem) ExpectedTarget() (*ExpectedTarget, error) {
	return ParseExpectedTarget(o.ExpectedTargetJSON)
}

// NewOutboxItem contains the caller-owned identity and intent fields for a new
// durable outbound operation. A zero ScheduledFor means immediately eligible.
type NewOutboxItem struct {
	OutboxID                     string
	AccountID                    string
	ConversationID               string
	Kind                         OutboxKind
	IdempotencyKey               string
	PayloadHash                  string
	Operation                    string
	LocalMessageID               string
	TransportRequestID           string
	SendAgainOfOutboxID          string
	ExpectedRemoteConversationID string
	ExpectedTarget               *ExpectedTarget
	ReplayOnly                   bool
	ScheduledFor                 time.Time
	ScheduledForMS               int64
}

// OutboxItem mirrors one row in outbox. Nullable database fields are pointers.
type OutboxItem struct {
	OutboxID            string
	AccountID           string
	ConversationID      string
	Kind                OutboxKind
	IdempotencyKey      string
	PayloadHash         string
	Operation           string
	State               OutboxState
	LocalMessageID      *string
	TransportRequestID  string
	SendAgainOfOutboxID *string
	ResultRemoteID      *string
	ErrorClass          *string
	ErrorCode           *string
	ErrorDetail         *string
	AttemptCount        int64
	LeaseOwner          *string
	LeaseToken          *string
	LeaseExpiresAtMS    *int64
	TransportCalledAtMS *int64
	ScheduledForMS      int64
	NextAttemptAtMS     *int64
	ExpectedTargetJSON  *string
	CreatedAtMS         int64
	UpdatedAtMS         int64
}

// ListPendingParams scopes a deterministic outbox-tray read. Empty account and
// conversation IDs leave their respective dimensions unfiltered.
type ListPendingParams struct {
	AccountID      string
	ConversationID string
	Limit          int
	// Filter optionally selects matching rows inside a single read-only SQLite
	// snapshot before Limit is applied so concurrent dispatch transitions cannot
	// skip or duplicate deliveries. Callers must pass a pure predicate that does
	// not issue re-entrant queries on the same store.
	Filter func(PendingRow) (bool, error)
}

// PendingRow embeds the durable outbox row and carries nullable sources used
// by the messaging layer to build kind-specific summaries.
type PendingRow struct {
	OutboxItem
	Body      *string
	MediaFile *string
	MediaMIME *string
	Emoji     *string
}

// CarryableIntent is the complete, self-contained payload needed to recreate
// one provably-unsent outgoing message in a freshly migrated store. The
// account-scoped remote conversation ID is the cross-store natural key; the
// old conversation primary key is retained only for operator-facing reports.
// MessagePresent distinguishes a missing optimistic row from a legitimate
// empty body, while empty blob fields identify a missing media carrier.
type CarryableIntent struct {
	OutboxItem
	RemoteConversationID      string
	Body                      string
	ReplyToRemoteID           *string
	ReplyParentState          *OutboxState
	ReplyParentResultRemoteID *string
	MessageOccurredAtMS       int64
	MessagePresent            bool
	BlobHash                  string
	BlobSizeBytes             int64
	MIME                      string
	Filename                  string
}

// CarryReviewIntent identifies a maybe-sent row that cutover must report and
// must never enqueue automatically.
type CarryReviewIntent struct {
	OutboxID             string
	AccountID            string
	ConversationID       string
	RemoteConversationID string
	Kind                 OutboxKind
	State                OutboxState
	IdempotencyKey       string
}

// OutboxAttachment is the persisted blob metadata for one media outbox intent.
// M2 stores exactly one attachment at ordinal zero. Enqueue stamps OutboxID,
// Ordinal, and CreatedAtMS; GetOutboxAttachment populates every field.
type OutboxAttachment struct {
	OutboxID    string
	BlobHash    string
	MIME        string
	Filename    string
	Ordinal     int64
	SizeBytes   int64
	CreatedAtMS int64
}

// OutboxReaction is the persisted payload for one reaction intent. Enqueue
// stamps OutboxID and CreatedAtMS; GetOutboxReaction populates every field.
type OutboxReaction struct {
	OutboxID        string
	TargetMessageID string
	Emoji           string
	Action          string
	CreatedAtMS     int64
}

// OutboxReadReceipt is the persisted payload for one read-receipt intent.
// Enqueue stamps OutboxID and CreatedAtMS; GetOutboxReadReceipt populates every
// field.
type OutboxReadReceipt struct {
	OutboxID          string
	DeviceID          string
	LastReadMessageID string
	ReadAtMS          int64
	CreatedAtMS       int64
}

// LeaseRequest controls one atomic due-row claim.
type LeaseRequest struct {
	Owner    string
	Now      time.Time
	Duration time.Duration
	Limit    int
}

// Lease is an outbox row with an active dispatch lease. OutboxItem is embedded
// so callers can use the persisted fields directly.
type Lease struct {
	OutboxItem
}

// LeaseFailedCode is the error code, with error class transient, of a due row
// that LeaseDueBatch set aside because its lease failed on the row itself.
// Like the dispatcher's load_message and load_roster codes, it names the
// operation that failed.
const LeaseFailedCode = "lease"

// A row the store sets aside after a failed lease comes due again
// leaseRetryDelay later, the dispatcher's default delay after its other
// pre-call failures. The delay doubles while the row's leases keep failing, up
// to maxLeaseRetryDelay, so a row that can never lease settles at one failed
// lease every five minutes. After the clock steps back, the delay can restart
// lower (see setAsideOutboxRow).
const (
	leaseRetryDelay    = 5 * time.Second
	maxLeaseRetryDelay = 5 * time.Minute
)

// LeaseFailure reports a due row whose lease failed on the row itself.
type LeaseFailure struct {
	OutboxID string
	// Err says why the lease failed.
	Err error
	// RetryAt gives the time the row, now not_dispatched with LeaseFailedCode,
	// comes due again. It stays zero when the call could not set the row aside
	// either.
	RetryAt time.Time
	// SetAsideErr says why the call could not set the row aside. The call
	// leaves such a row as it was, still due, and the next call meets it again.
	SetAsideErr error
}

// LeaseBatch holds one LeaseDueBatch claim: the rows it leased and the due rows
// whose lease failed, each in due order.
type LeaseBatch struct {
	Leases []Lease
	Failed []LeaseFailure
}

// Attempt identifies the active lease crossing the transport-call boundary.
// AttemptToken and ConnectionGeneration are reserved for the dispatcher layer;
// this repository persists only the lease phase and stable request identity.
// When ExpectedRemoteConversationID is non-empty, MarkTransportCalled also
// atomically verifies that the conversation still holds that non-displaced
// remote binding before committing transport_called_at_ms.
type Attempt struct {
	OutboxID                     string
	LeaseToken                   string
	AttemptToken                 string
	ConnectionGeneration         uint64
	StartedAt                    time.Time
	ExpectedRemoteConversationID string
	EnforceSignalSenderOwnership bool
	ExpectedSignalSenderID       string
	BindSignalSenderID           string
}

// Confirmation records a known remote result for the active lease.
type Confirmation struct {
	OutboxID          string
	LeaseToken        string
	ResultRemoteID    string
	TransportResultID string
}

// ReactionConfirmation records that the transport accepted a reaction for the
// active lease. ResultRemoteID is empty when the transport returns no identity
// for a reaction. OccurredAt is when the transport accepted it, and orders the
// reaction against other mutations of the same reactor.
type ReactionConfirmation struct {
	OutboxID              string
	LeaseToken            string
	ResultRemoteID        string
	OccurredAt            time.Time
	ActorIdentityID       string
	EnforceActorOwnership bool
}

// ReconcileRequest identifies one accepted transport request and its
// authoritative remote result without requiring an active dispatch lease.
type ReconcileRequest struct {
	AccountID          string
	TransportRequestID string
	ResultRemoteID     string
	// ConfirmedAtMS records the transport confirmation time when known (for
	// example an echo timestamp on an uncertain send); zero falls back to now
	// for uncertain rows or preserves any earlier confirmation/store_failed time.
	ConfirmedAtMS int64
}

// ReconcileOutcome describes whether a transport result changed durable
// state. A missing correlation row and an inapplicable result are distinct so
// callers can observe the storage decision without treating either as an
// error.
type ReconcileOutcome string

const (
	ReconcileOutcomeReconciled ReconcileOutcome = "reconciled"
	ReconcileOutcomeEnriched   ReconcileOutcome = "enriched"
	ReconcileOutcomeNoop       ReconcileOutcome = "noop"
	ReconcileOutcomeNotFound   ReconcileOutcome = "notfound"
)

// RecoveredLeases reports how expired dispatch leases were classified, and
// which expired leases the call could not recover.
type RecoveredLeases struct {
	NotDispatched int
	Uncertain     int
	// Failed holds the expired leases whose recovery failed on the row itself,
	// in the order the call met them. The call left each such row as it was.
	Failed []LeaseRecoveryFailure
}

// LeaseRecoveryFailure reports an expired lease whose recovery write failed
// on the row itself (see isRowLeaseFailure).
type LeaseRecoveryFailure struct {
	OutboxID string
	// TransportCalled reports whether the row's transport call had started.
	// Recovery then makes the row uncertain, and otherwise makes it due again.
	TransportCalled bool
	// Err says why the recovery write failed.
	Err error
}

// OutboxRepository owns durable outbound intent, leasing, and phase changes.
//
// Every write after the insert sets updated_at_ms to MAX(updated_at_ms, now),
// so a row's updated_at_ms never falls. A writer's clock read can predate the
// row it changes: SendText reads the clock for scheduled_for_ms and the insert
// reads it again for created_at_ms, and a dispatcher whose lease time falls
// between the two still leases the row. A wall clock stepped back does the
// same to any write. A plain now would then move updated_at_ms below
// created_at_ms, which the 0005 CHECK refuses, and on 2026-11-03 that refusal
// in LeaseDue stopped the dispatcher. If a correct clock set the current value,
// the clamp also keeps the better time: the write commits after the one that
// set it, so it happened no earlier. If a clock that ran ahead set it, the
// clamp keeps that time until the local clock passes it.
type OutboxRepository struct {
	store *Store
	now   func() time.Time
}

type enqueueCarriers struct {
	attachment  *OutboxAttachment
	reaction    *OutboxReaction
	readReceipt *OutboxReadReceipt
	readCursor  *ReadCursor
}

// NewOutboxRepository creates an outbox repository. The clock is required so
// all storage-owned timestamps are deterministic in tests.
func NewOutboxRepository(
	store *Store,
	now func() time.Time,
) (*OutboxRepository, error) {
	if store == nil || store.db == nil {
		return nil, fmt.Errorf("create outbox repository: store is nil")
	}
	if now == nil {
		return nil, fmt.Errorf("create outbox repository: now function is nil")
	}
	return &OutboxRepository{store: store, now: now}, nil
}

// Enqueue inserts a queued outbound intent. Reusing an account-scoped
// idempotency key returns the original row only when operation, conversation,
// and payload hash are identical.
func (r *OutboxRepository) Enqueue(
	ctx context.Context,
	item NewOutboxItem,
) (OutboxItem, EnqueueDisposition, error) {
	return r.enqueue(ctx, item, nil, enqueueCarriers{})
}

// EnqueueOutgoingMessage atomically inserts an outbound intent and its
// optimistic outgoing message. When the idempotency key already names the same
// intent, it returns the existing outbox row without validating or writing the
// candidate message.
func (r *OutboxRepository) EnqueueOutgoingMessage(
	ctx context.Context,
	item NewOutboxItem,
	message Message,
) (OutboxItem, EnqueueDisposition, error) {
	return r.enqueue(ctx, item, &message, enqueueCarriers{})
}

// EnqueueOutgoingMediaMessage atomically inserts a media intent, its
// optimistic outgoing message, and its blob metadata. An idempotent replay
// returns the existing intent only when its complete persisted pair exists.
func (r *OutboxRepository) EnqueueOutgoingMediaMessage(
	ctx context.Context,
	item NewOutboxItem,
	message Message,
	attachment OutboxAttachment,
) (OutboxItem, EnqueueDisposition, error) {
	return r.enqueue(ctx, item, &message, enqueueCarriers{attachment: &attachment})
}

// EnqueueReaction atomically inserts a message-less reaction intent and its
// typed carrier row. An idempotent replay requires the persisted pair to
// remain intact.
func (r *OutboxRepository) EnqueueReaction(
	ctx context.Context,
	item NewOutboxItem,
	reaction OutboxReaction,
) (OutboxItem, EnqueueDisposition, error) {
	return r.enqueue(ctx, item, nil, enqueueCarriers{reaction: &reaction})
}

// EnqueueReadReceipt atomically inserts a message-less read-receipt intent,
// its typed carrier row, and the monotone local read cursor. An idempotent
// replay validates the carrier but deliberately does not update the cursor.
func (r *OutboxRepository) EnqueueReadReceipt(
	ctx context.Context,
	item NewOutboxItem,
	receipt OutboxReadReceipt,
	cursor ReadCursor,
) (OutboxItem, EnqueueDisposition, error) {
	return r.enqueue(ctx, item, nil, enqueueCarriers{
		readReceipt: &receipt,
		readCursor:  &cursor,
	})
}

// GetOutboxAttachment returns the ordinal-zero attachment for outboxID. A
// missing row wraps database/sql.ErrNoRows so callers can use errors.Is.
func (r *OutboxRepository) GetOutboxAttachment(
	ctx context.Context,
	outboxID string,
) (OutboxAttachment, error) {
	if strings.TrimSpace(outboxID) == "" {
		return OutboxAttachment{}, fmt.Errorf("get outbox attachment: outbox ID is empty")
	}

	var attachment OutboxAttachment
	if err := r.store.db.QueryRowContext(ctx, `
		SELECT outbox_id, ordinal, blob_hash, size_bytes, mime, filename, created_at_ms
		FROM outbox_attachments
		WHERE outbox_id = ? AND ordinal = 0
	`, outboxID).Scan(
		&attachment.OutboxID,
		&attachment.Ordinal,
		&attachment.BlobHash,
		&attachment.SizeBytes,
		&attachment.MIME,
		&attachment.Filename,
		&attachment.CreatedAtMS,
	); err != nil {
		return OutboxAttachment{}, fmt.Errorf("get outbox attachment for outbox item %q: %w", outboxID, err)
	}
	return attachment, nil
}

// GetOutboxReaction returns the typed reaction payload for outboxID. A
// missing row wraps database/sql.ErrNoRows so callers can use errors.Is.
func (r *OutboxRepository) GetOutboxReaction(
	ctx context.Context,
	outboxID string,
) (OutboxReaction, error) {
	if strings.TrimSpace(outboxID) == "" {
		return OutboxReaction{}, fmt.Errorf("get outbox reaction: outbox ID is empty")
	}

	var reaction OutboxReaction
	if err := r.store.db.QueryRowContext(ctx, `
		SELECT outbox_id, target_message_id, emoji, action, created_at_ms
		FROM outbox_reactions
		WHERE outbox_id = ?
	`, outboxID).Scan(
		&reaction.OutboxID,
		&reaction.TargetMessageID,
		&reaction.Emoji,
		&reaction.Action,
		&reaction.CreatedAtMS,
	); err != nil {
		return OutboxReaction{}, fmt.Errorf(
			"get outbox reaction for outbox item %q: %w",
			outboxID,
			err,
		)
	}
	return reaction, nil
}

// GetOutboxReadReceipt returns the typed read-receipt payload for outboxID. A
// missing row wraps database/sql.ErrNoRows so callers can use errors.Is.
func (r *OutboxRepository) GetOutboxReadReceipt(
	ctx context.Context,
	outboxID string,
) (OutboxReadReceipt, error) {
	if strings.TrimSpace(outboxID) == "" {
		return OutboxReadReceipt{}, fmt.Errorf("get outbox read receipt: outbox ID is empty")
	}

	var receipt OutboxReadReceipt
	if err := r.store.db.QueryRowContext(ctx, `
		SELECT outbox_id, device_id, last_read_message_id, read_at_ms, created_at_ms
		FROM outbox_read_receipts
		WHERE outbox_id = ?
	`, outboxID).Scan(
		&receipt.OutboxID,
		&receipt.DeviceID,
		&receipt.LastReadMessageID,
		&receipt.ReadAtMS,
		&receipt.CreatedAtMS,
	); err != nil {
		return OutboxReadReceipt{}, fmt.Errorf(
			"get outbox read receipt for outbox item %q: %w",
			outboxID,
			err,
		)
	}
	return receipt, nil
}

func (r *OutboxRepository) enqueue(
	ctx context.Context,
	item NewOutboxItem,
	message *Message,
	carriers enqueueCarriers,
) (OutboxItem, EnqueueDisposition, error) {
	if err := validateNewOutboxItem(item); err != nil {
		return OutboxItem{}, "", fmt.Errorf("enqueue outbox item: %w", err)
	}
	if err := validateOutboxAttachmentPair(item, carriers); err != nil {
		return OutboxItem{}, "", fmt.Errorf("enqueue outbox item %q: %w", item.OutboxID, err)
	}
	nowMS, err := r.nowMS("enqueue outbox item")
	if err != nil {
		return OutboxItem{}, "", err
	}
	scheduledForMS, err := scheduledForMilliseconds(item, nowMS)
	if err != nil {
		return OutboxItem{}, "", fmt.Errorf("enqueue outbox item %q: %w", item.OutboxID, err)
	}

	expectedTargetJSON, err := marshalExpectedTarget(item.ExpectedTarget)
	if err != nil {
		return OutboxItem{}, "", fmt.Errorf("enqueue outbox item %q: %w", item.OutboxID, err)
	}

	tx, err := r.store.db.BeginTx(ctx, nil)
	if err != nil {
		return OutboxItem{}, "", fmt.Errorf("enqueue outbox item %q: begin transaction: %w", item.OutboxID, err)
	}
	defer tx.Rollback()

	var affected int64
	if !item.ReplayOnly {
		result, err := tx.ExecContext(ctx, `
			INSERT INTO outbox (
				outbox_id,
				account_id,
				conversation_id,
				kind,
				idempotency_key,
				payload_hash,
				operation,
				state,
				local_message_id,
				transport_request_id,
				send_again_of_outbox_id,
				expected_target_json,
				attempt_count,
				scheduled_for_ms,
				created_at_ms,
				updated_at_ms
			) VALUES (?, ?, ?, ?, ?, ?, ?, 'queued', ?, ?, ?, ?, 0, ?, ?, ?)
			ON CONFLICT(account_id, idempotency_key) DO NOTHING
		`,
			item.OutboxID,
			item.AccountID,
			item.ConversationID,
			item.Kind,
			item.IdempotencyKey,
			item.PayloadHash,
			item.Operation,
			nullableOutboxText(item.LocalMessageID),
			item.TransportRequestID,
			nullableOutboxText(item.SendAgainOfOutboxID),
			expectedTargetJSON,
			scheduledForMS,
			nowMS,
			nowMS,
		)
		if err != nil {
			return OutboxItem{}, "", fmt.Errorf(
				"enqueue outbox item %q: %w",
				item.OutboxID,
				mapConstraintError(err),
			)
		}
		affected, err = result.RowsAffected()
		if err != nil {
			return OutboxItem{}, "", fmt.Errorf("enqueue outbox item %q: read rows affected: %w", item.OutboxID, err)
		}
	}

	disposition := EnqueueInserted
	var row OutboxItem
	switch affected {
	case 1:
		var actualRemoteID string
		var actualKind ConversationKind
		haveConv := false
		if item.ExpectedRemoteConversationID != "" || item.ExpectedTarget != nil {
			bindErr := tx.QueryRowContext(ctx, `
				SELECT remote_conversation_id, kind FROM conversations
				WHERE account_id = ? AND conversation_id = ?
			`, item.AccountID, item.ConversationID).Scan(&actualRemoteID, &actualKind)
			if errors.Is(bindErr, sql.ErrNoRows) {
				return OutboxItem{}, "", fmt.Errorf(
					"enqueue outbox item %q: conversation %q missing before enqueue: %w",
					item.OutboxID,
					item.ConversationID,
					ErrConversationIdentityConflict,
				)
			}
			if bindErr != nil {
				return OutboxItem{}, "", fmt.Errorf("enqueue outbox item %q: verify conversation binding: %w", item.OutboxID, bindErr)
			}
			haveConv = true
		}
		if item.SendAgainOfOutboxID != "" && item.ExpectedTarget != nil {
			if strings.HasPrefix(strings.TrimSpace(actualRemoteID), DisplacedRemoteIDPrefix) {
				return OutboxItem{}, "", fmt.Errorf(
					"enqueue outbox item %q for conversation %q (%s): %w",
					item.OutboxID,
					item.ConversationID,
					actualRemoteID,
					ErrDisplacedConversation,
				)
			}
			if item.ExpectedTarget.Kind != "" && actualKind != item.ExpectedTarget.Kind {
				return OutboxItem{}, "", fmt.Errorf(
					"enqueue outbox item %q: conversation %q kind changed from %q to %q: %w",
					item.OutboxID,
					item.ConversationID,
					item.ExpectedTarget.Kind,
					actualKind,
					ErrConversationIdentityConflict,
				)
			}
			if len(item.ExpectedTarget.PeerIdentityIDs) > 0 {
				currentPeers, peerErr := activePeerIdentityIDsForExpectedTargetTx(ctx, tx, item.AccountID, item.ConversationID, item.ExpectedTarget)
				if peerErr != nil {
					return OutboxItem{}, "", fmt.Errorf("enqueue outbox item %q: verify peer roster: %w", item.OutboxID, peerErr)
				}
				learnedSelfIDs, selfErr := selfIdentityIDsTx(ctx, tx, item.AccountID)
				if selfErr != nil {
					return OutboxItem{}, "", fmt.Errorf("enqueue outbox item %q: read self identities: %w", item.OutboxID, selfErr)
				}
				expectedPeerIDs := filterExpectedPeerIDs(item.ExpectedTarget.PeerIdentityIDs, learnedSelfIDs)
				rosterMatches := len(expectedPeerIDs) > 0
				if rosterMatches {
					if item.ExpectedTarget.ExactPeers {
						rosterMatches = peerIDSetExactMatch(expectedPeerIDs, currentPeers)
					} else {
						expectedPeers := make(map[string]struct{}, len(expectedPeerIDs))
						for _, id := range expectedPeerIDs {
							expectedPeers[id] = struct{}{}
						}
						rosterMatches = !googleRosterInvalidatesPendingSends(actualKind, expectedPeers, currentPeers)
					}
				}
				if !rosterMatches {
					return OutboxItem{}, "", fmt.Errorf(
						"enqueue outbox item %q: conversation %q peer roster changed before send again: %w",
						item.OutboxID,
						item.ConversationID,
						ErrConversationIdentityConflict,
					)
				}
			}
			if actualRemoteID != item.ExpectedTarget.RemoteConversationID {
				refreshed := *item.ExpectedTarget
				refreshed.RemoteConversationID = actualRemoteID
				refreshedJSON, merr := marshalExpectedTarget(&refreshed)
				if merr != nil {
					return OutboxItem{}, "", fmt.Errorf("enqueue outbox item %q: %w", item.OutboxID, merr)
				}
				if _, uerr := tx.ExecContext(ctx, `
					UPDATE outbox SET expected_target_json = ? WHERE outbox_id = ?
				`, refreshedJSON, item.OutboxID); uerr != nil {
					return OutboxItem{}, "", fmt.Errorf("enqueue outbox item %q: refresh rebound expected target: %w", item.OutboxID, uerr)
				}
			}
		} else {
			expectedRemoteID := item.ExpectedRemoteConversationID
			if expectedRemoteID == "" && item.ExpectedTarget != nil {
				expectedRemoteID = item.ExpectedTarget.RemoteConversationID
			}
			if haveConv && ((expectedRemoteID != "" && actualRemoteID != expectedRemoteID) ||
				(item.ExpectedTarget != nil && item.ExpectedTarget.Kind != "" && actualKind != item.ExpectedTarget.Kind)) {
				return OutboxItem{}, "", fmt.Errorf(
					"enqueue outbox item %q: conversation %q binding/kind changed from (%q,%q) to (%q,%q): %w",
					item.OutboxID,
					item.ConversationID,
					expectedRemoteID,
					expectedTargetKind(item.ExpectedTarget),
					actualRemoteID,
					actualKind,
					ErrConversationIdentityConflict,
				)
			}
			if item.ExpectedTarget != nil && len(item.ExpectedTarget.PeerIdentityIDs) > 0 {
				currentPeers, peerErr := activePeerIdentityIDsForExpectedTargetTx(ctx, tx, item.AccountID, item.ConversationID, item.ExpectedTarget)
				if peerErr != nil {
					return OutboxItem{}, "", fmt.Errorf("enqueue outbox item %q: verify peer roster: %w", item.OutboxID, peerErr)
				}
				learnedSelfIDs, selfErr := selfIdentityIDsTx(ctx, tx, item.AccountID)
				if selfErr != nil {
					return OutboxItem{}, "", fmt.Errorf("enqueue outbox item %q: read self identities: %w", item.OutboxID, selfErr)
				}
				if !expectedTargetMatchesCurrent(item.ExpectedTarget, actualKind, actualRemoteID, currentPeers, learnedSelfIDs) {
					return OutboxItem{}, "", fmt.Errorf(
						"enqueue outbox item %q: conversation %q peer roster changed before enqueue: %w",
						item.OutboxID,
						item.ConversationID,
						ErrConversationIdentityConflict,
					)
				}
			}
		}
		row, err = scanOutboxItem(tx.QueryRowContext(ctx, `
			SELECT `+outboxColumns+`
			FROM outbox
			WHERE outbox_id = ?
		`, item.OutboxID))
	case 0:
		disposition = EnqueueExisting
		row, err = scanOutboxItem(tx.QueryRowContext(ctx, `
			SELECT `+outboxColumns+`
			FROM outbox
			WHERE account_id = ? AND idempotency_key = ?
		`, item.AccountID, item.IdempotencyKey))
		// The SendAgain link is part of an intent's identity: reusing one
		// idempotency key against two different predecessors (whose payloads may
		// hash identically) must conflict loudly, not silently return the first
		// successor.
		if err == nil && (row.Operation != item.Operation ||
			row.ConversationID != item.ConversationID ||
			row.PayloadHash != item.PayloadHash ||
			!sameSendAgainLink(row.SendAgainOfOutboxID, item.SendAgainOfOutboxID)) {
			return OutboxItem{}, "", fmt.Errorf(
				"enqueue outbox item %q for account %q and idempotency key %q: %w",
				item.OutboxID,
				item.AccountID,
				item.IdempotencyKey,
				ErrIdempotencyConflict,
			)
		}
	default:
		return OutboxItem{}, "", fmt.Errorf(
			"enqueue outbox item %q: affected %d rows, want 0 or 1",
			item.OutboxID,
			affected,
		)
	}
	if err != nil {
		return OutboxItem{}, "", fmt.Errorf("enqueue outbox item %q: read effective row: %w", item.OutboxID, err)
	}
	if disposition == EnqueueExisting && message != nil {
		if err := validateExistingOutgoingPair(ctx, tx, row); err != nil {
			return OutboxItem{}, "", err
		}
	}
	if disposition == EnqueueExisting && row.Kind == OutboxKindMedia {
		if err := validateExistingOutboxAttachment(ctx, tx, row.OutboxID); err != nil {
			return OutboxItem{}, "", err
		}
	}
	if disposition == EnqueueExisting && row.Kind == OutboxKindReaction {
		if err := validateExistingOutboxReaction(ctx, tx, row.OutboxID); err != nil {
			return OutboxItem{}, "", err
		}
	}
	if disposition == EnqueueExisting && row.Kind == OutboxKindRead {
		if err := validateExistingOutboxReadReceipt(ctx, tx, row.OutboxID); err != nil {
			return OutboxItem{}, "", err
		}
	}
	if disposition == EnqueueInserted {
		var remoteConversationID string
		err := tx.QueryRowContext(ctx, `
			SELECT remote_conversation_id
			FROM conversations
			WHERE conversation_id = ? AND account_id = ?
		`, item.ConversationID, item.AccountID).Scan(&remoteConversationID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return OutboxItem{}, "", fmt.Errorf(
				"enqueue outbox item %q: read conversation binding: %w",
				item.OutboxID,
				err,
			)
		}
		if err == nil && strings.HasPrefix(strings.TrimSpace(remoteConversationID), DisplacedRemoteIDPrefix) {
			return OutboxItem{}, "", fmt.Errorf(
				"enqueue outbox item %q for conversation %q (%s): %w",
				item.OutboxID,
				item.ConversationID,
				remoteConversationID,
				ErrDisplacedConversation,
			)
		}
	}
	if disposition == EnqueueInserted && message != nil {
		if err := r.insertOutgoingMessage(ctx, tx, item, *message, nowMS); err != nil {
			return OutboxItem{}, "", err
		}
	}
	if disposition == EnqueueInserted && carriers.attachment != nil {
		if err := r.insertOutboxAttachment(ctx, tx, item.OutboxID, *carriers.attachment, nowMS); err != nil {
			return OutboxItem{}, "", err
		}
		if message != nil {
			if err := insertOutgoingMessageAttachment(ctx, tx, message.MessageID, *carriers.attachment, nowMS); err != nil {
				return OutboxItem{}, "", err
			}
		}
	}
	if disposition == EnqueueInserted && carriers.reaction != nil {
		if err := r.insertOutboxReaction(ctx, tx, item.OutboxID, *carriers.reaction, nowMS); err != nil {
			return OutboxItem{}, "", err
		}
	}
	if disposition == EnqueueInserted && carriers.readReceipt != nil {
		if err := r.insertOutboxReadReceipt(ctx, tx, item.OutboxID, *carriers.readReceipt, nowMS); err != nil {
			return OutboxItem{}, "", err
		}
		if err := r.store.upsertReadCursorTx(ctx, tx, *carriers.readCursor); err != nil {
			return OutboxItem{}, "", err
		}
	}
	if err := tx.Commit(); err != nil {
		return OutboxItem{}, "", fmt.Errorf("enqueue outbox item %q: commit: %w", item.OutboxID, err)
	}
	return row, disposition, nil
}

func (r *OutboxRepository) insertOutboxAttachment(
	ctx context.Context,
	tx *sql.Tx,
	outboxID string,
	attachment OutboxAttachment,
	nowMS int64,
) error {
	_, err := tx.ExecContext(ctx, `
		INSERT INTO outbox_attachments (
			outbox_id,
			ordinal,
			blob_hash,
			size_bytes,
			mime,
			filename,
			created_at_ms
		) VALUES (?, 0, ?, ?, ?, ?, ?)
	`,
		outboxID,
		attachment.BlobHash,
		attachment.SizeBytes,
		attachment.MIME,
		attachment.Filename,
		nowMS,
	)
	if err != nil {
		return fmt.Errorf(
			"enqueue outbox attachment for outbox item %q: %w",
			outboxID,
			mapConstraintError(err),
		)
	}
	return nil
}

// insertOutgoingMessageAttachment gives an outgoing media message the image it
// sends as its downloaded attachment (ordinal 0, no remote reference), so the
// message shows it from the moment it is queued instead of an empty bubble.
// When the platform's echo of the send merges into the message
// (repointLocalMessage), this downloaded row is the one kept
// (mergeDuplicateMessage), so the message keeps the original rather than the
// copy the echo names, which Google often gives only as a thumbnail.
func insertOutgoingMessageAttachment(
	ctx context.Context,
	tx *sql.Tx,
	messageID string,
	attachment OutboxAttachment,
	nowMS int64,
) error {
	_, err := tx.ExecContext(ctx, `
		INSERT INTO message_attachments (
			message_id,
			ordinal,
			filename,
			mime,
			size_bytes,
			state,
			blob_hash,
			created_at_ms,
			updated_at_ms
		) VALUES (?, 0, ?, ?, ?, 'downloaded', ?, ?, ?)
	`,
		messageID,
		attachment.Filename,
		attachment.MIME,
		attachment.SizeBytes,
		attachment.BlobHash,
		nowMS,
		nowMS,
	)
	if err != nil {
		return fmt.Errorf(
			"enqueue outgoing message %q: attachment: %w",
			messageID,
			mapConstraintError(err),
		)
	}
	return nil
}

func (r *OutboxRepository) insertOutboxReaction(
	ctx context.Context,
	tx *sql.Tx,
	outboxID string,
	reaction OutboxReaction,
	nowMS int64,
) error {
	_, err := tx.ExecContext(ctx, `
		INSERT INTO outbox_reactions (
			outbox_id,
			target_message_id,
			emoji,
			action,
			created_at_ms
		) VALUES (?, ?, ?, ?, ?)
	`,
		outboxID,
		reaction.TargetMessageID,
		reaction.Emoji,
		reaction.Action,
		nowMS,
	)
	if err != nil {
		return fmt.Errorf(
			"enqueue outbox reaction for outbox item %q: %w",
			outboxID,
			mapConstraintError(err),
		)
	}
	return nil
}

func (r *OutboxRepository) insertOutboxReadReceipt(
	ctx context.Context,
	tx *sql.Tx,
	outboxID string,
	receipt OutboxReadReceipt,
	nowMS int64,
) error {
	_, err := tx.ExecContext(ctx, `
		INSERT INTO outbox_read_receipts (
			outbox_id,
			device_id,
			last_read_message_id,
			read_at_ms,
			created_at_ms
		) VALUES (?, ?, ?, ?, ?)
	`,
		outboxID,
		receipt.DeviceID,
		receipt.LastReadMessageID,
		receipt.ReadAtMS,
		nowMS,
	)
	if err != nil {
		return fmt.Errorf(
			"enqueue outbox read receipt for outbox item %q: %w",
			outboxID,
			mapConstraintError(err),
		)
	}
	return nil
}

func validateOutboxAttachmentPair(
	item NewOutboxItem,
	carriers enqueueCarriers,
) error {
	switch item.Kind {
	case OutboxKindMedia:
		if carriers.attachment == nil {
			return fmt.Errorf("media kind requires an attachment")
		}
		if carriers.reaction != nil || carriers.readReceipt != nil || carriers.readCursor != nil {
			return fmt.Errorf("media kind accepts only an attachment carrier")
		}
	case OutboxKindReaction:
		if carriers.reaction == nil {
			return fmt.Errorf("reaction kind requires a reaction carrier")
		}
		if carriers.attachment != nil || carriers.readReceipt != nil || carriers.readCursor != nil {
			return fmt.Errorf("reaction kind accepts only a reaction carrier")
		}
	case OutboxKindRead:
		if carriers.readReceipt == nil {
			return fmt.Errorf("read kind requires a read-receipt carrier")
		}
		if carriers.readCursor == nil {
			return fmt.Errorf("read kind requires a read cursor")
		}
		if carriers.attachment != nil || carriers.reaction != nil {
			return fmt.Errorf("read kind accepts only a read-receipt carrier")
		}
	default:
		if carriers.attachment != nil {
			return fmt.Errorf("kind %q does not accept an attachment", item.Kind)
		}
		if carriers.reaction != nil {
			return fmt.Errorf("kind %q does not accept a reaction carrier", item.Kind)
		}
		if carriers.readReceipt != nil || carriers.readCursor != nil {
			return fmt.Errorf("kind %q does not accept a read-receipt carrier", item.Kind)
		}
	}
	if carriers.attachment != nil {
		if err := validateBlobHash(carriers.attachment.BlobHash); err != nil {
			return err
		}
		if carriers.attachment.SizeBytes <= 0 {
			return fmt.Errorf("outbox attachment size must be positive")
		}
		if strings.TrimSpace(carriers.attachment.MIME) == "" {
			return fmt.Errorf("outbox attachment MIME type is empty")
		}
	}
	return nil
}

func validateExistingOutboxAttachment(
	ctx context.Context,
	tx *sql.Tx,
	outboxID string,
) error {
	var exists bool
	if err := tx.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM outbox_attachments
			WHERE outbox_id = ? AND ordinal = 0
		)
	`, outboxID).Scan(&exists); err != nil {
		return fmt.Errorf(
			"enqueue outgoing media message for existing outbox item %q: inspect attachment: %w",
			outboxID,
			err,
		)
	}
	if !exists {
		return fmt.Errorf(
			"enqueue outgoing media message for existing outbox item %q: attachment is missing",
			outboxID,
		)
	}
	return nil
}

func validateExistingOutboxReaction(
	ctx context.Context,
	tx *sql.Tx,
	outboxID string,
) error {
	var exists bool
	if err := tx.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM outbox_reactions
			WHERE outbox_id = ?
		)
	`, outboxID).Scan(&exists); err != nil {
		return fmt.Errorf(
			"enqueue reaction for existing outbox item %q: inspect reaction: %w",
			outboxID,
			err,
		)
	}
	if !exists {
		return fmt.Errorf(
			"enqueue reaction for existing outbox item %q: reaction is missing",
			outboxID,
		)
	}
	return nil
}

func validateExistingOutboxReadReceipt(
	ctx context.Context,
	tx *sql.Tx,
	outboxID string,
) error {
	var exists bool
	if err := tx.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM outbox_read_receipts
			WHERE outbox_id = ?
		)
	`, outboxID).Scan(&exists); err != nil {
		return fmt.Errorf(
			"enqueue read receipt for existing outbox item %q: inspect receipt: %w",
			outboxID,
			err,
		)
	}
	if !exists {
		return fmt.Errorf(
			"enqueue read receipt for existing outbox item %q: receipt is missing",
			outboxID,
		)
	}
	return nil
}

func (r *OutboxRepository) insertOutgoingMessage(
	ctx context.Context,
	tx *sql.Tx,
	item NewOutboxItem,
	message Message,
	nowMS int64,
) error {
	if message.Direction != MessageDirectionOutgoing {
		return fmt.Errorf(
			"enqueue outgoing message %q: %w: direction %q is not outgoing",
			message.MessageID,
			ErrInvalidMessage,
			message.Direction,
		)
	}
	if message.State != MessageStateActive {
		return fmt.Errorf(
			"enqueue outgoing message %q: %w: state %q is not active",
			message.MessageID,
			ErrInvalidMessage,
			message.State,
		)
	}
	if item.LocalMessageID == "" || message.MessageID != item.LocalMessageID {
		return fmt.Errorf(
			"enqueue outgoing message %q: %w: message ID does not match outbox local message ID %q",
			message.MessageID,
			ErrInvalidMessage,
			item.LocalMessageID,
		)
	}
	if message.AccountID != item.AccountID || message.ConversationID != item.ConversationID {
		return fmt.Errorf(
			"enqueue outgoing message %q: %w: message account/conversation does not match outbox intent",
			message.MessageID,
			ErrInvalidMessage,
		)
	}

	_, err := tx.ExecContext(ctx, `
		INSERT INTO messages (
			message_id,
			conversation_id,
			account_id,
			remote_message_id,
			sender_identity_id,
			direction,
			body,
			reply_to_remote_id,
			state,
			occurred_at_ms,
			created_at_ms,
			updated_at_ms
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		message.MessageID,
		message.ConversationID,
		message.AccountID,
		message.RemoteMessageID,
		message.SenderIdentityID,
		message.Direction,
		message.Body,
		message.ReplyToRemoteID,
		message.State,
		message.OccurredAtMS,
		nowMS,
		nowMS,
	)
	if err == nil {
		return nil
	}
	messageRepository := &MessageRepository{store: r.store, now: r.now}
	return messageRepository.mapMessageWriteError(ctx, tx, message, err)
}

func validateExistingOutgoingPair(
	ctx context.Context,
	tx *sql.Tx,
	item OutboxItem,
) error {
	if item.LocalMessageID == nil {
		return fmt.Errorf(
			"enqueue outgoing message for existing outbox item %q: %w: local message ID is missing",
			item.OutboxID,
			ErrInvalidMessage,
		)
	}
	message, err := scanMessage(tx.QueryRowContext(ctx, `
		SELECT `+messageColumns+`
		FROM messages
		WHERE message_id = ?
	`, *item.LocalMessageID))
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf(
			"enqueue outgoing message for existing outbox item %q: %w: message %q does not exist",
			item.OutboxID,
			ErrInvalidMessage,
			*item.LocalMessageID,
		)
	}
	if err != nil {
		return fmt.Errorf(
			"enqueue outgoing message for existing outbox item %q: read message %q: %w",
			item.OutboxID,
			*item.LocalMessageID,
			err,
		)
	}
	if message.AccountID != item.AccountID ||
		message.ConversationID != item.ConversationID ||
		message.Direction != MessageDirectionOutgoing ||
		message.State != MessageStateActive ||
		!isRequestBoundOrConfirmedRemoteID(message.RemoteMessageID, item) {
		return fmt.Errorf(
			"enqueue outgoing message for existing outbox item %q: %w: message %q is not its active request-bound outgoing pair",
			item.OutboxID,
			ErrInvalidMessage,
			message.MessageID,
		)
	}
	return nil
}

// isRequestBoundOrConfirmedRemoteID accepts the message's remote id in both of
// its legitimate lifetimes: the placeholder transport_request_id it is born
// with, and the confirmed result id the reconcile repoint moves it to. Without
// the second arm, an idempotent replay AFTER delivery (the exact case the
// idempotency key exists for -- a lost API response, client retries the same
// key) would spuriously fail pair validation on any platform whose real remote
// id differs from the request id (Signal at Confirm time, Google at echo time).
func isRequestBoundOrConfirmedRemoteID(remoteMessageID string, item OutboxItem) bool {
	if remoteMessageID == item.TransportRequestID {
		return true
	}
	return item.ResultRemoteID != nil && remoteMessageID == *item.ResultRemoteID
}

// EarliestDue returns the wall-clock time at which the earliest queued or
// not-dispatched row becomes leaseable, or ok=false when none exist.
func (r *OutboxRepository) EarliestDue(ctx context.Context) (time.Time, bool, error) {
	var earliestMS sql.NullInt64
	if err := r.store.db.QueryRowContext(ctx, `
		SELECT MIN(COALESCE(next_attempt_at_ms, scheduled_for_ms))
		FROM outbox
		WHERE state IN ('queued','not_dispatched')
	`).Scan(&earliestMS); err != nil {
		return time.Time{}, false, fmt.Errorf("find earliest due outbox item: %w", err)
	}
	if !earliestMS.Valid {
		return time.Time{}, false, nil
	}
	return time.UnixMilli(earliestMS.Int64), true, nil
}

// ListCarryable returns every provably-unsent outgoing intent with the full
// message/media payload required to enqueue it in another store. It is
// intentionally unbounded: cutover is an offline, all-or-reported operation,
// so silently truncating the carry set would lose durable work.
func (r *OutboxRepository) ListCarryable(ctx context.Context) ([]CarryableIntent, error) {
	rows, err := r.store.db.QueryContext(ctx, `
		SELECT `+prefixedOutboxColumns("o")+`,
			c.remote_conversation_id,
			m.message_id,
			m.body,
			m.reply_to_remote_id,
			p.state,
			p.result_remote_id,
			m.occurred_at_ms,
			oa.blob_hash,
			oa.size_bytes,
			oa.mime,
			oa.filename
		FROM outbox o
		LEFT JOIN conversations c
			ON c.account_id = o.account_id AND c.conversation_id = o.conversation_id
		LEFT JOIN messages m
			ON m.message_id = o.local_message_id
			AND m.account_id = o.account_id
			AND m.conversation_id = o.conversation_id
		LEFT JOIN outbox p
			ON p.account_id = o.account_id
			AND p.conversation_id = o.conversation_id
			AND p.transport_request_id = m.reply_to_remote_id
		LEFT JOIN outbox_attachments oa
			ON oa.outbox_id = o.outbox_id AND oa.ordinal = 0
		WHERE o.state IN ('queued', 'not_dispatched')
		ORDER BY o.created_at_ms, o.outbox_id
	`)
	if err != nil {
		return nil, fmt.Errorf("list carryable outbox items: query: %w", err)
	}
	items, err := collectRows(rows, scanCarryableIntent)
	if err != nil {
		return nil, fmt.Errorf("list carryable outbox items: scan: %w", err)
	}
	return items, nil
}

// ListCarryReview returns the nonterminal states whose transport outcome may
// be known or unknown but is never provably unsent. This separate enumerator
// keeps ListCarryable's safety contract exact while giving cutover complete
// operator-facing evidence for uncertain, in-flight, and store-failed rows.
func (r *OutboxRepository) ListCarryReview(ctx context.Context) ([]CarryReviewIntent, error) {
	rows, err := r.store.db.QueryContext(ctx, `
		SELECT
			o.outbox_id,
			o.account_id,
			o.conversation_id,
			COALESCE(c.remote_conversation_id, ''),
			o.kind,
			o.state,
			o.idempotency_key
		FROM outbox o
		LEFT JOIN conversations c
			ON c.account_id = o.account_id AND c.conversation_id = o.conversation_id
		WHERE o.state IN ('uncertain', 'dispatching', 'store_failed')
		ORDER BY o.created_at_ms, o.outbox_id
	`)
	if err != nil {
		return nil, fmt.Errorf("list carry-review outbox items: query: %w", err)
	}
	items, err := collectRows(rows, func(row rowScanner) (CarryReviewIntent, error) {
		var item CarryReviewIntent
		err := row.Scan(
			&item.OutboxID,
			&item.AccountID,
			&item.ConversationID,
			&item.RemoteConversationID,
			&item.Kind,
			&item.State,
			&item.IdempotencyKey,
		)
		return item, err
	})
	if err != nil {
		return nil, fmt.Errorf("list carry-review outbox items: scan: %w", err)
	}
	return items, nil
}

// ListPending returns every outbox-tray row, ordered by its due key and enriched
// with nullable per-kind summary data. Some returned states are not cancelable
// or automatically retryable.
func (r *OutboxRepository) ListPending(
	ctx context.Context,
	p ListPendingParams,
) ([]PendingRow, error) {
	if p.Limit <= 0 {
		return nil, fmt.Errorf("list pending outbox items: limit must be positive")
	}

	query := `
		SELECT ` + prefixedOutboxColumns("o") + `,
			m.body,
			oa.filename,
			oa.mime,
			orx.emoji
		FROM outbox o
		LEFT JOIN messages m ON m.message_id = o.local_message_id
		LEFT JOIN outbox_attachments oa ON oa.outbox_id = o.outbox_id AND oa.ordinal = 0
		LEFT JOIN outbox_reactions orx ON orx.outbox_id = o.outbox_id
		WHERE o.state IN ('queued','dispatching','not_dispatched','uncertain','store_failed')`
	args := make([]any, 0, 3)
	if p.AccountID != "" {
		query += ` AND o.account_id = ?`
		args = append(args, p.AccountID)
	}
	if p.ConversationID != "" {
		query += ` AND o.conversation_id = ?`
		args = append(args, p.ConversationID)
	}
	query += `
		ORDER BY COALESCE(o.next_attempt_at_ms, o.scheduled_for_ms), o.created_at_ms, o.outbox_id`
	if p.Filter == nil {
		query += `
		LIMIT ?`
		args = append(args, p.Limit)
		rows, err := r.store.db.QueryContext(ctx, query, args...)
		if err != nil {
			return nil, fmt.Errorf("list pending outbox items: query: %w", err)
		}
		items, err := collectRows(rows, scanPendingRow)
		if err != nil {
			return nil, fmt.Errorf("list pending outbox items: scan: %w", err)
		}
		return items, nil
	}

	tx, err := r.store.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("list pending outbox items: begin read tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list pending outbox items: query: %w", err)
	}
	defer rows.Close()

	items := make([]PendingRow, 0, p.Limit)
	for rows.Next() {
		item, serr := scanPendingRow(rows)
		if serr != nil {
			return nil, fmt.Errorf("list pending outbox items: scan: %w", serr)
		}
		keep, ferr := p.Filter(item)
		if ferr != nil {
			return nil, fmt.Errorf("list pending outbox items: filter %q: %w", item.OutboxID, ferr)
		}
		if !keep {
			continue
		}
		items = append(items, item)
		if len(items) >= p.Limit {
			break
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list pending outbox items: iterate: %w", err)
	}
	return items, nil
}

// ListConfirmedSince returns confirmed outbox rows updated strictly after the
// watermark, ordered deterministically and enriched with nullable per-kind
// payload data.
func (r *OutboxRepository) ListConfirmedSince(
	ctx context.Context,
	sinceMS int64,
	limit int,
) ([]PendingRow, error) {
	if limit <= 0 {
		return nil, fmt.Errorf("list confirmed outbox items: limit must be positive")
	}

	rows, err := r.store.db.QueryContext(ctx, `
		SELECT `+prefixedOutboxColumns("o")+`,
			m.body,
			oa.filename,
			oa.mime,
			orx.emoji
		FROM outbox o
		LEFT JOIN messages m ON m.message_id = o.local_message_id
		LEFT JOIN outbox_attachments oa ON oa.outbox_id = o.outbox_id AND oa.ordinal = 0
		LEFT JOIN outbox_reactions orx ON orx.outbox_id = o.outbox_id
		WHERE o.state = 'confirmed'
		  AND o.updated_at_ms > ?
		ORDER BY o.updated_at_ms, o.outbox_id
		LIMIT ?
	`, sinceMS, limit)
	if err != nil {
		return nil, fmt.Errorf("list confirmed outbox items: query: %w", err)
	}
	items, err := collectRows(rows, scanPendingRow)
	if err != nil {
		return nil, fmt.Errorf("list confirmed outbox items: scan: %w", err)
	}
	return items, nil
}

// LeaseDue claims due queued and retryable rows, as LeaseDueBatch does, and
// returns only the leases. The dispatcher calls LeaseDueBatch, which also
// reports the due rows whose lease failed.
func (r *OutboxRepository) LeaseDue(
	ctx context.Context,
	req LeaseRequest,
) ([]Lease, error) {
	batch, err := r.LeaseDueBatch(ctx, req)
	return batch.Leases, err
}

// LeaseDueBatch atomically claims up to req.Limit due queued and retryable
// rows, in due order. An uncertain row is structurally ineligible regardless of
// its next-attempt value.
//
// The call leases each row under its own savepoint, so a lease that fails on
// the row itself undoes only that row's writes and the rows after it still
// lease. A failure belongs to the row when SQLite refuses the write as a
// constraint the row cannot meet (a CHECK, NOT NULL, STRICT type or trigger)
// or a value of the wrong type or size, when a trigger skips the write, or
// when the leased row's stored values do not read back. LeaseDueBatch then
// records the error on the row and sets it aside: not_dispatched, error class
// transient and code LeaseFailedCode, due again after leaseRetryDelay (see
// setAsideOutboxRow). If that write fails too, the call leaves the row as it
// was and goes past it. Failed reports both.
//
// A due row has state queued or not_dispatched: its transport call never
// started, or the transport proved the call sent nothing
// (MarkCalledNotDispatched). Setting it aside keeps its transport_called_at_ms
// NULL and its attempt_count, and touches no row outside the due set, so
// neither the set-aside nor its retry calls the transport again for an intent
// that a call may have sent.
//
// The call meets each due row at most once, so rows it can neither lease nor
// set aside cost it one lease and one set-aside apiece, however many of them
// come first.
//
// Any other failure (busy, locked, I/O, corruption, cancellation) belongs to
// the store, not the row, and fails the whole call as before, committing
// nothing.
func (r *OutboxRepository) LeaseDueBatch(
	ctx context.Context,
	req LeaseRequest,
) (LeaseBatch, error) {
	if strings.TrimSpace(req.Owner) == "" {
		return LeaseBatch{}, fmt.Errorf("lease due outbox items: owner is empty")
	}
	if req.Limit <= 0 {
		return LeaseBatch{}, fmt.Errorf("lease due outbox items: limit must be positive")
	}
	if req.Duration <= 0 {
		return LeaseBatch{}, fmt.Errorf("lease due outbox items: duration must be positive")
	}
	nowMS := req.Now.UnixMilli()
	if nowMS <= 0 {
		return LeaseBatch{}, fmt.Errorf("lease due outbox items: current Unix time is not positive")
	}
	expiresAtMS := req.Now.Add(req.Duration).UnixMilli()
	if expiresAtMS <= nowMS {
		return LeaseBatch{}, fmt.Errorf("lease due outbox items: lease expiry must be after now")
	}

	tx, err := r.store.db.BeginTx(ctx, nil)
	if err != nil {
		return LeaseBatch{}, fmt.Errorf("lease due outbox items: begin transaction: %w", err)
	}
	defer tx.Rollback()

	batch := LeaseBatch{Leases: make([]Lease, 0, req.Limit)}
	// The due rows come a page at a time, in due order, each page starting
	// after the last row the call has met. A row the call leases or sets aside
	// leaves the due set, and a row it leaves as it was keeps its place behind
	// the next page, so the call meets each due row at most once. Nothing else
	// writes the store while this transaction holds its write lock. The first
	// page holds req.Limit rows, and later pages double until they reach
	// maxDueOutboxPage rows, so a long run of rows that fail costs few selects.
	var after *dueOutboxRow
	pageSize := req.Limit
	for {
		page, err := selectDueOutboxPage(ctx, tx, nowMS, after, pageSize)
		if err != nil {
			return LeaseBatch{}, fmt.Errorf("lease due outbox items: %w", err)
		}
		for _, row := range page {
			if len(batch.Leases) == req.Limit {
				break
			}
			lease, failure, err := leaseCandidate(ctx, tx, row.outboxID, req.Owner, nowMS, expiresAtMS)
			if err != nil {
				return LeaseBatch{}, err
			}
			if failure != nil {
				batch.Failed = append(batch.Failed, *failure)
				continue
			}
			batch.Leases = append(batch.Leases, lease)
		}
		if len(batch.Leases) == req.Limit || len(page) < pageSize {
			break
		}
		after = &page[len(page)-1]
		if pageSize < maxDueOutboxPage {
			pageSize = min(2*pageSize, maxDueOutboxPage)
		}
	}

	if err := tx.Commit(); err != nil {
		return LeaseBatch{}, fmt.Errorf("lease due outbox items: commit: %w", err)
	}
	return batch, nil
}

// maxDueOutboxPage stops LeaseDueBatch's pages from doubling past 4,096 rows.
// A first page above it keeps its size: it holds req.Limit rows, and the batch
// already makes room for that many leases.
const maxDueOutboxPage = 4096

// dueOutboxRow holds a due row's id and its place in due order.
type dueOutboxRow struct {
	outboxID    string
	dueAtMS     int64
	createdAtMS int64
}

// selectDueOutboxPage returns up to limit due rows in due order, after the row
// after when it is not nil.
//
// The order, the cursor and the scanned key all read created_at_ms through
// IFNULL(created_at_ms, 0). The schema forbids a NULL there, but a schema
// edit or a botched table rebuild that drops the NOT NULL lets a row hold
// one. Scanning that NULL would fail the whole call, and comparing it would
// hide the row from every page after the first. With IFNULL the row keeps a
// place in the order and its lease decides its fate: the leased row does not
// read back, so the call sets it aside like any row that fails on itself.
func selectDueOutboxPage(
	ctx context.Context,
	tx *sql.Tx,
	nowMS int64,
	after *dueOutboxRow,
	limit int,
) ([]dueOutboxRow, error) {
	query := `
		SELECT outbox_id, COALESCE(next_attempt_at_ms, scheduled_for_ms), IFNULL(created_at_ms, 0)
		FROM outbox
		WHERE scheduled_for_ms <= ?
		  AND state IN ('queued', 'not_dispatched')
		  AND (next_attempt_at_ms IS NULL OR next_attempt_at_ms <= ?)
		  AND (lease_expires_at_ms IS NULL OR lease_expires_at_ms <= ?)`
	arguments := []any{nowMS, nowMS, nowMS}
	if after != nil {
		query += `
		  AND (COALESCE(next_attempt_at_ms, scheduled_for_ms), IFNULL(created_at_ms, 0), outbox_id) > (?, ?, ?)`
		arguments = append(arguments, after.dueAtMS, after.createdAtMS, after.outboxID)
	}
	query += `
		ORDER BY COALESCE(next_attempt_at_ms, scheduled_for_ms), IFNULL(created_at_ms, 0), outbox_id
		LIMIT ?`
	arguments = append(arguments, limit)
	rows, err := tx.QueryContext(ctx, query, arguments...)
	if err != nil {
		return nil, fmt.Errorf("select candidates: %w", err)
	}
	page, err := collectRows(rows, func(row rowScanner) (dueOutboxRow, error) {
		var due dueOutboxRow
		err := row.Scan(&due.outboxID, &due.dueAtMS, &due.createdAtMS)
		return due, err
	})
	if err != nil {
		return nil, fmt.Errorf("scan candidates: %w", err)
	}
	return page, nil
}

// leaseCandidate leases one due row under its own savepoint. A lease that
// fails on the row (isRowLeaseFailure) comes back as a LeaseFailure, after
// leaseCandidate sets the row aside when that write works. Any other error
// fails the caller's whole transaction.
func leaseCandidate(
	ctx context.Context,
	tx *sql.Tx,
	id, owner string,
	nowMS, expiresAtMS int64,
) (Lease, *LeaseFailure, error) {
	if _, err := tx.ExecContext(ctx, `SAVEPOINT lease_candidate`); err != nil {
		return Lease{}, nil, fmt.Errorf("lease outbox item %q: open savepoint: %w", id, err)
	}
	lease, leaseErr := leaseOutboxRow(ctx, tx, id, owner, nowMS, expiresAtMS)
	if leaseErr != nil && !isRowLeaseFailure(leaseErr) {
		return Lease{}, nil, leaseErr
	}
	var failure *LeaseFailure
	if leaseErr != nil {
		// ROLLBACK TO keeps the savepoint open, so the set-aside runs under it
		// too. A trigger's RAISE(ROLLBACK) ends the whole transaction instead;
		// then no savepoint remains, and this fails the call.
		if err := rollbackToLeaseCandidate(ctx, tx); err != nil {
			return Lease{}, nil, errors.Join(leaseErr, err)
		}
		failure = &LeaseFailure{OutboxID: id, Err: leaseErr}
		retryAtMS, setAsideErr := setAsideOutboxRow(ctx, tx, id, leaseErr, nowMS)
		switch {
		case setAsideErr == nil:
			failure.RetryAt = time.UnixMilli(retryAtMS)
		case isRowLeaseFailure(setAsideErr):
			if err := rollbackToLeaseCandidate(ctx, tx); err != nil {
				return Lease{}, nil, errors.Join(leaseErr, setAsideErr, err)
			}
			failure.SetAsideErr = setAsideErr
		default:
			return Lease{}, nil, errors.Join(leaseErr, setAsideErr)
		}
	}
	if _, err := tx.ExecContext(ctx, `RELEASE lease_candidate`); err != nil {
		return Lease{}, nil, fmt.Errorf("lease outbox item %q: release savepoint: %w", id, err)
	}
	return lease, failure, nil
}

func rollbackToLeaseCandidate(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, `ROLLBACK TO lease_candidate`); err != nil {
		return fmt.Errorf("roll back to savepoint: %w", err)
	}
	return nil
}

// leaseOutboxRow leases one due row and reads it back.
func leaseOutboxRow(
	ctx context.Context,
	tx *sql.Tx,
	id, owner string,
	nowMS, expiresAtMS int64,
) (Lease, error) {
	token, err := newOutboxLeaseToken()
	if err != nil {
		return Lease{}, fmt.Errorf("lease outbox item %q: generate token: %w", id, err)
	}
	result, err := tx.ExecContext(ctx, `
		UPDATE outbox
		SET state = 'dispatching',
			error_class = NULL,
			error_code = NULL,
			error_detail = NULL,
			lease_owner = ?,
			lease_token = ?,
			lease_expires_at_ms = ?,
			transport_called_at_ms = NULL,
			next_attempt_at_ms = NULL,
			updated_at_ms = MAX(updated_at_ms, ?)
		WHERE outbox_id = ?
		  AND scheduled_for_ms <= ?
		  AND state IN ('queued', 'not_dispatched')
		  AND (next_attempt_at_ms IS NULL OR next_attempt_at_ms <= ?)
		  AND (lease_expires_at_ms IS NULL OR lease_expires_at_ms <= ?)
	`, owner, token, expiresAtMS, nowMS, id, nowMS, nowMS, nowMS)
	if err != nil {
		return Lease{}, fmt.Errorf("lease outbox item %q: update: %w", id, err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return Lease{}, fmt.Errorf("lease outbox item %q: read rows affected: %w", id, err)
	}
	if affected == 0 {
		return Lease{}, fmt.Errorf("lease outbox item %q: %w", id, errOutboxRowUnchanged)
	}
	if affected != 1 {
		return Lease{}, fmt.Errorf("lease outbox item %q: affected %d rows, want 1", id, affected)
	}
	item, err := readLeasedOutboxRow(ctx, tx, id)
	if err != nil {
		return Lease{}, fmt.Errorf("lease outbox item %q: read claimed row: %w", id, err)
	}
	return Lease{OutboxItem: item}, nil
}

// errOutboxRowUnreadable marks a leased row whose stored values do not scan
// into an OutboxItem, such as a NULL where the schema says NOT NULL.
var errOutboxRowUnreadable = errors.New("stored values do not read back")

// errOutboxRowUnchanged marks a lease or set-aside that changed no row,
// although the same transaction had just selected the row as due under the
// same predicate. Only a trigger's RAISE(IGNORE) skips such a write.
var errOutboxRowUnchanged = errors.New("the update changed no row")

// readLeasedOutboxRow reads back the row leaseOutboxRow just leased. The
// query and the scan run as separate steps, so the caller can tell a value
// that does not scan (errOutboxRowUnreadable) from a query the store failed.
func readLeasedOutboxRow(ctx context.Context, tx *sql.Tx, id string) (OutboxItem, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT `+outboxColumns+`
		FROM outbox
		WHERE outbox_id = ?
	`, id)
	if err != nil {
		return OutboxItem{}, err
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return OutboxItem{}, err
		}
		return OutboxItem{}, sql.ErrNoRows
	}
	item, err := scanOutboxItem(rows)
	if err != nil {
		// database/sql closes the rows when ctx ends, and Scan then fails.
		if ctxErr := ctx.Err(); ctxErr != nil {
			return OutboxItem{}, ctxErr
		}
		return OutboxItem{}, fmt.Errorf("%w: %w", errOutboxRowUnreadable, err)
	}
	return item, rows.Close()
}

// setAsideOutboxRow moves a due row whose lease failed out of the due set. It
// records the error, makes the row not_dispatched, and returns its new
// next_attempt_at_ms: now plus the row's delay. The delay is leaseRetryDelay,
// or, when the row's last failure was a failed lease too, twice its previous
// delay, up to maxLeaseRetryDelay. A manual retry (RetryNotDispatched) sets
// next_attempt_at_ms to now and updated_at_ms no lower, so the delay starts
// over. SQLite evaluates every SET expression against the row as it was.
//
// The store reads the previous delay back as the row's next_attempt_at_ms
// less its updated_at_ms; the set-aside that recorded the delay wrote both.
// That difference matches the delay while the clock runs forward and nothing
// else writes the row. A set-aside that ran with the clock behind the row's
// updated_at_ms, which never moves back, left a smaller difference, and so
// does a later write that moves only updated_at_ms (retargetMessageIntents).
// Then the next delay comes out less than double, never under
// leaseRetryDelay: the row retries sooner, never later, and always within
// maxLeaseRetryDelay of the failure. Counting the retry from updated_at_ms
// instead would keep the doubling exact, but after a clock step it would hold
// a row whose lease works again until the clock caught up.
func setAsideOutboxRow(
	ctx context.Context,
	tx *sql.Tx,
	id string,
	cause error,
	nowMS int64,
) (int64, error) {
	firstMS, maxMS := leaseRetryDelay.Milliseconds(), maxLeaseRetryDelay.Milliseconds()
	var retryAtMS int64
	err := tx.QueryRowContext(ctx, `
		UPDATE outbox
		SET state = 'not_dispatched',
			error_class = ?,
			error_code = ?,
			error_detail = ?,
			next_attempt_at_ms = ? + CASE
				WHEN error_code = ? AND next_attempt_at_ms > updated_at_ms
					THEN MIN(MAX(2 * (next_attempt_at_ms - updated_at_ms), ?), ?)
				ELSE ?
			END,
			updated_at_ms = MAX(updated_at_ms, ?)
		WHERE outbox_id = ?
		  AND scheduled_for_ms <= ?
		  AND state IN ('queued', 'not_dispatched')
		  AND (next_attempt_at_ms IS NULL OR next_attempt_at_ms <= ?)
		  AND (lease_expires_at_ms IS NULL OR lease_expires_at_ms <= ?)
		RETURNING next_attempt_at_ms
	`,
		string(bridge.FailureTransient),
		LeaseFailedCode,
		cause.Error(),
		nowMS,
		LeaseFailedCode,
		firstMS,
		maxMS,
		firstMS,
		nowMS,
		id,
		nowMS,
		nowMS,
		nowMS,
	).Scan(&retryAtMS)
	if errors.Is(err, sql.ErrNoRows) {
		err = errOutboxRowUnchanged
	}
	if err != nil {
		return 0, fmt.Errorf("set aside outbox item %q: %w", id, err)
	}
	return retryAtMS, nil
}

// isRowLeaseFailure reports whether err, from leasing or setting aside one due
// row or recovering one expired lease, belongs to that row rather than to the
// store: SQLite refused the write as a constraint the row cannot meet (CHECK,
// NOT NULL, STRICT type, a trigger's RAISE) or a value of the wrong type
// (SQLITE_MISMATCH) or size (SQLITE_TOOBIG), a trigger skipped the write, or
// the row's stored values do not read back. Busy, locked, I/O, corruption, an
// interrupted statement and a canceled context are the store's.
func isRowLeaseFailure(err error) bool {
	if errors.Is(err, errOutboxRowUnreadable) || errors.Is(err, errOutboxRowUnchanged) {
		return true
	}
	code, ok := sqliteErrorCode(err)
	if !ok {
		return false
	}
	switch code & 0xff {
	case sqliteConstraintCode, sqliteMismatchCode, sqliteTooBigCode:
		return true
	default:
		return false
	}
}

// MarkTransportCalled durably crosses the boundary after which an unknown
// outcome must not be retried automatically. A dispatcher commits this marker
// immediately before issuing the transport call, and the call consumes one
// attempt.
func (r *OutboxRepository) MarkTransportCalled(
	ctx context.Context,
	attempt Attempt,
) error {
	if strings.TrimSpace(attempt.OutboxID) == "" {
		return fmt.Errorf("mark transport called: outbox ID is empty")
	}
	if strings.TrimSpace(attempt.LeaseToken) == "" {
		return fmt.Errorf("mark transport called for outbox item %q: lease token is empty", attempt.OutboxID)
	}
	nowMS, err := r.nowMS("mark transport called")
	if err != nil {
		return err
	}
	if attempt.ExpectedRemoteConversationID == "" {
		result, err := r.store.db.ExecContext(ctx, `
			UPDATE outbox
			SET transport_called_at_ms = ?,
				attempt_count = attempt_count + 1,
				updated_at_ms = MAX(updated_at_ms, ?)
			WHERE outbox_id = ?
			  AND state = 'dispatching'
			  AND lease_token = ?
			  AND lease_expires_at_ms > ?
			  AND transport_called_at_ms IS NULL
		`, nowMS, nowMS, attempt.OutboxID, attempt.LeaseToken, nowMS)
		if err != nil {
			return fmt.Errorf("mark transport called for outbox item %q: %w", attempt.OutboxID, err)
		}
		return r.requireLeaseMutation(ctx, "mark transport called", attempt.OutboxID, result)
	}

	tx, err := r.store.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("mark transport called for outbox item %q: begin transaction: %w", attempt.OutboxID, err)
	}
	defer tx.Rollback()

	result, err := tx.ExecContext(ctx, `
		UPDATE outbox
		SET transport_called_at_ms = ?,
			attempt_count = attempt_count + 1,
			updated_at_ms = MAX(updated_at_ms, ?)
		WHERE outbox_id = ?
		  AND state = 'dispatching'
		  AND lease_token = ?
		  AND lease_expires_at_ms > ?
		  AND transport_called_at_ms IS NULL
		  AND EXISTS (
			SELECT 1
			FROM conversations c
			WHERE c.conversation_id = outbox.conversation_id
			  AND c.account_id = outbox.account_id
			  AND c.remote_conversation_id = ?
			  AND TRIM(c.remote_conversation_id) NOT LIKE ?
		  )
	`, nowMS, nowMS, attempt.OutboxID, attempt.LeaseToken, nowMS, attempt.ExpectedRemoteConversationID, DisplacedRemoteIDPrefix+"%")
	if err != nil {
		return fmt.Errorf("mark transport called for outbox item %q: %w", attempt.OutboxID, err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("mark transport called for outbox item %q: read rows affected: %w", attempt.OutboxID, err)
	}
	if affected == 1 {
		var (
			accountID, conversationID string
			currentKind               ConversationKind
			currentRemoteID           sql.NullString
			expectedTargetRaw         *string
		)
		if qerr := tx.QueryRowContext(ctx, `
			SELECT o.account_id, o.conversation_id, COALESCE(c.kind, 'direct'), c.remote_conversation_id, o.expected_target_json
			FROM outbox o
			LEFT JOIN conversations c
			  ON c.account_id = o.account_id AND c.conversation_id = o.conversation_id
			WHERE o.outbox_id = ?
		`, attempt.OutboxID).Scan(&accountID, &conversationID, &currentKind, &currentRemoteID, &expectedTargetRaw); qerr != nil {
			return fmt.Errorf("mark transport called for outbox item %q: verify expected target: %w", attempt.OutboxID, qerr)
		}
		expectedTarget, perr := ParseExpectedTarget(expectedTargetRaw)
		if perr != nil {
			return fmt.Errorf("mark transport called for outbox item %q: %w", attempt.OutboxID, perr)
		}
		if expectedTarget != nil {
			currentPeers, peerErr := activePeerIdentityIDsForExpectedTargetTx(ctx, tx, accountID, conversationID, expectedTarget)
			if peerErr != nil {
				return fmt.Errorf("mark transport called for outbox item %q: read active peers: %w", attempt.OutboxID, peerErr)
			}
			learnedSelfIDs, selfErr := selfIdentityIDsTx(ctx, tx, accountID)
			if selfErr != nil {
				return fmt.Errorf("mark transport called for outbox item %q: read self identities: %w", attempt.OutboxID, selfErr)
			}
			if !currentRemoteID.Valid ||
				!expectedTargetMatchesCurrent(expectedTarget, currentKind, currentRemoteID.String, currentPeers, learnedSelfIDs) {
				return fmt.Errorf(
					"mark transport called for outbox item %q: conversation %q kind/peers changed from expected target: %w",
					attempt.OutboxID,
					conversationID,
					ErrExpectedTargetChanged,
				)
			}
		}
		if attempt.EnforceSignalSenderOwnership {
			if err := verifyAndBindSignalDispatchSenderTx(
				ctx,
				tx,
				attempt.OutboxID,
				accountID,
				attempt.ExpectedSignalSenderID,
				attempt.BindSignalSenderID,
				nowMS,
			); err != nil {
				return err
			}
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("mark transport called for outbox item %q: commit: %w", attempt.OutboxID, err)
		}
		return nil
	}
	if affected != 0 {
		return fmt.Errorf("mark transport called for outbox item %q: affected %d rows, want 1", attempt.OutboxID, affected)
	}

	var (
		state               string
		leaseToken          sql.NullString
		leaseExpiresAtMS    sql.NullInt64
		transportCalledAtMS sql.NullInt64
		conversationID      string
		remoteConvID        sql.NullString
	)
	err = tx.QueryRowContext(ctx, `
		SELECT o.state, o.lease_token, o.lease_expires_at_ms, o.transport_called_at_ms,
		       o.conversation_id, c.remote_conversation_id
		FROM outbox o
		LEFT JOIN conversations c
		  ON c.conversation_id = o.conversation_id
		 AND c.account_id = o.account_id
		WHERE o.outbox_id = ?
	`, attempt.OutboxID).Scan(
		&state,
		&leaseToken,
		&leaseExpiresAtMS,
		&transportCalledAtMS,
		&conversationID,
		&remoteConvID,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return notFound("outbox item", attempt.OutboxID)
	}
	if err != nil {
		return fmt.Errorf("mark transport called for outbox item %q: inspect binding: %w", attempt.OutboxID, err)
	}
	if state != string(OutboxDispatching) ||
		!leaseToken.Valid || leaseToken.String != attempt.LeaseToken ||
		!leaseExpiresAtMS.Valid || leaseExpiresAtMS.Int64 <= nowMS ||
		transportCalledAtMS.Valid {
		return fmt.Errorf("mark transport called outbox item %q: %w", attempt.OutboxID, ErrLeaseLost)
	}
	if strings.HasPrefix(strings.TrimSpace(remoteConvID.String), DisplacedRemoteIDPrefix) {
		return fmt.Errorf(
			"mark transport called for outbox item %q: conversation %q (%s): %w",
			attempt.OutboxID,
			conversationID,
			remoteConvID.String,
			ErrDisplacedConversation,
		)
	}
	return fmt.Errorf(
		"mark transport called for outbox item %q: conversation %q binding changed from %q to %q: %w",
		attempt.OutboxID,
		conversationID,
		attempt.ExpectedRemoteConversationID,
		remoteConvID.String,
		ErrConversationBindingChanged,
	)
}

// MarkNotDispatched records a pre-call failure and makes the row safe to retry
// at retryAt.
func (r *OutboxRepository) MarkNotDispatched(
	ctx context.Context,
	outboxID, leaseToken, class, code, detail string,
	retryAt time.Time,
) error {
	return r.markNotDispatched(ctx, outboxID, leaseToken, class, code, detail, retryAt, false)
}

// MarkCalledNotDispatched records a transport result that explicitly proves no
// remote dispatch occurred even though the conservative transport-call marker
// was already committed. Crashes after that marker still recover as uncertain.
func (r *OutboxRepository) MarkCalledNotDispatched(
	ctx context.Context,
	outboxID, leaseToken, class, code, detail string,
	retryAt time.Time,
) error {
	return r.markNotDispatched(ctx, outboxID, leaseToken, class, code, detail, retryAt, true)
}

// MarkCalledNotDispatchedForPeers atomically verifies that the conversation's
// kind, remote binding, and active peer roster still match the intent's
// persisted expected_target_json (or the attempt's pre-call kind + peers)
// before releasing a called-but-undispatched Google intent for retry. If any
// changed incompatibly while the lookup was in flight, it terminally rejects
// the intent instead of retrying against a new recipient or group.
func (r *OutboxRepository) MarkCalledNotDispatchedForPeers(
	ctx context.Context,
	outboxID, leaseToken, class, code, detail string,
	retryAt time.Time,
	expectedKind ConversationKind,
	expectedPeerIDs []string,
) error {
	retryAtMS := retryAt.UnixMilli()
	if retryAtMS <= 0 {
		return fmt.Errorf("mark outbox item %q not dispatched: retry time is not positive", outboxID)
	}
	nowMS, err := r.nowMS("mark outbox item not dispatched")
	if err != nil {
		return err
	}
	tx, err := r.store.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("mark outbox item %q not dispatched: begin transaction: %w", outboxID, err)
	}
	defer tx.Rollback()

	var accountID, conversationID string
	var currentKind ConversationKind
	var currentRemoteID sql.NullString
	var expectedTargetRaw *string
	if err := tx.QueryRowContext(ctx, `
		SELECT o.account_id, o.conversation_id, COALESCE(c.kind, 'direct'), c.remote_conversation_id, o.expected_target_json
		FROM outbox o
		LEFT JOIN conversations c
		  ON c.account_id = o.account_id AND c.conversation_id = o.conversation_id
		WHERE o.outbox_id = ?
		  AND o.state = 'dispatching'
		  AND o.lease_token = ?
		  AND o.transport_called_at_ms IS NOT NULL
	`, outboxID, leaseToken).Scan(&accountID, &conversationID, &currentKind, &currentRemoteID, &expectedTargetRaw); errors.Is(err, sql.ErrNoRows) {
		var exists bool
		if qerr := tx.QueryRowContext(ctx, `
			SELECT EXISTS (SELECT 1 FROM outbox WHERE outbox_id = ?)
		`, outboxID).Scan(&exists); qerr != nil {
			return fmt.Errorf("mark called not dispatched outbox item %q: inspect lost lease: %w", outboxID, qerr)
		}
		if !exists {
			return notFound("outbox item", outboxID)
		}
		return fmt.Errorf("mark called not dispatched outbox item %q: %w", outboxID, ErrLeaseLost)
	} else if err != nil {
		return fmt.Errorf("mark outbox item %q not dispatched: read conversation: %w", outboxID, err)
	}

	expectedTarget, err := ParseExpectedTarget(expectedTargetRaw)
	if err != nil {
		return fmt.Errorf("mark outbox item %q not dispatched: %w", outboxID, err)
	}

	invalidated := false
	if expectedTarget != nil || len(expectedPeerIDs) > 0 {
		currentPeers, err := activePeerIdentityIDsForExpectedTargetTx(ctx, tx, accountID, conversationID, expectedTarget)
		if err != nil {
			return fmt.Errorf("mark outbox item %q not dispatched: read peers: %w", outboxID, err)
		}
		learnedSelfIDs, err := selfIdentityIDsTx(ctx, tx, accountID)
		if err != nil {
			return fmt.Errorf("mark outbox item %q not dispatched: read self identities: %w", outboxID, err)
		}
		if expectedTarget != nil {
			if !currentRemoteID.Valid ||
				!expectedTargetMatchesCurrent(expectedTarget, currentKind, currentRemoteID.String, currentPeers, learnedSelfIDs) {
				invalidated = true
			}
		} else {
			filteredExpectedPeerIDs := filterExpectedPeerIDs(expectedPeerIDs, learnedSelfIDs)
			if len(filteredExpectedPeerIDs) == 0 {
				invalidated = true
			} else {
				expectedPeers := make(map[string]struct{}, len(filteredExpectedPeerIDs))
				for _, id := range filteredExpectedPeerIDs {
					expectedPeers[id] = struct{}{}
				}
				if (expectedKind != "" && currentKind != expectedKind) ||
					googleRosterInvalidatesPendingSends(expectedKind, expectedPeers, currentPeers) {
					invalidated = true
				}
			}
		}
	}
	if invalidated {
		result, err := tx.ExecContext(ctx, `
			UPDATE outbox
			SET state = 'rejected',
				error_class = 'recipient_mismatch',
				error_code = 'google_roster_changed',
				error_detail = 'google conversation kind or peer roster changed during retryable transport attempt',
				next_attempt_at_ms = NULL,
				lease_owner = NULL,
				lease_token = NULL,
				lease_expires_at_ms = NULL,
				transport_called_at_ms = NULL,
				updated_at_ms = MAX(updated_at_ms, ?)
			WHERE outbox_id = ?
			  AND state = 'dispatching'
			  AND lease_token = ?
			  AND transport_called_at_ms IS NOT NULL
		`, nowMS, outboxID, leaseToken)
		if err != nil {
			return fmt.Errorf("reject outbox item %q after roster change: %w", outboxID, err)
		}
		if err := r.requireLeaseMutationWithQueryer(ctx, tx, "mark called not dispatched", outboxID, result); err != nil {
			return err
		}
		return tx.Commit()
	}

	result, err := tx.ExecContext(ctx, `
		UPDATE outbox
		SET state = 'not_dispatched',
			error_class = ?,
			error_code = ?,
			error_detail = ?,
			next_attempt_at_ms = ?,
			lease_owner = NULL,
			lease_token = NULL,
			lease_expires_at_ms = NULL,
			transport_called_at_ms = NULL,
			updated_at_ms = MAX(updated_at_ms, ?)
		WHERE outbox_id = ?
		  AND state = 'dispatching'
		  AND lease_token = ?
		  AND transport_called_at_ms IS NOT NULL
	`,
		nullableOutboxText(class),
		nullableOutboxText(code),
		nullableOutboxText(detail),
		retryAtMS,
		nowMS,
		outboxID,
		leaseToken,
	)
	if err != nil {
		return fmt.Errorf("mark outbox item %q not dispatched: %w", outboxID, err)
	}
	if err := r.requireLeaseMutationWithQueryer(ctx, tx, "mark called not dispatched", outboxID, result); err != nil {
		return err
	}
	return tx.Commit()
}

func (r *OutboxRepository) markNotDispatched(
	ctx context.Context,
	outboxID, leaseToken, class, code, detail string,
	retryAt time.Time,
	called bool,
) error {
	retryAtMS := retryAt.UnixMilli()
	if retryAtMS <= 0 {
		return fmt.Errorf("mark outbox item %q not dispatched: retry time is not positive", outboxID)
	}
	nowMS, err := r.nowMS("mark outbox item not dispatched")
	if err != nil {
		return err
	}
	calledPredicate := "transport_called_at_ms IS NULL"
	operation := "mark not dispatched"
	if called {
		calledPredicate = "transport_called_at_ms IS NOT NULL"
		operation = "mark called not dispatched"
	}
	result, err := r.store.db.ExecContext(ctx, `
		UPDATE outbox
		SET state = 'not_dispatched',
			error_class = ?,
			error_code = ?,
			error_detail = ?,
			next_attempt_at_ms = ?,
			lease_owner = NULL,
			lease_token = NULL,
			lease_expires_at_ms = NULL,
			transport_called_at_ms = NULL,
			updated_at_ms = MAX(updated_at_ms, ?)
		WHERE outbox_id = ?
		  AND state = 'dispatching'
		  AND lease_token = ?
		  AND `+calledPredicate+`
	`,
		nullableOutboxText(class),
		nullableOutboxText(code),
		nullableOutboxText(detail),
		retryAtMS,
		nowMS,
		outboxID,
		leaseToken,
	)
	if err != nil {
		return fmt.Errorf("mark outbox item %q not dispatched: %w", outboxID, err)
	}
	return r.requireLeaseMutation(ctx, operation, outboxID, result)
}

// ReleaseUnavailable returns an uncalled dispatch lease to queued state
// without consuming a transport attempt or scheduling a retry time.
func (r *OutboxRepository) ReleaseUnavailable(
	ctx context.Context,
	outboxID, leaseToken string,
) error {
	nowMS, err := r.nowMS("release unavailable outbox item")
	if err != nil {
		return err
	}
	result, err := r.store.db.ExecContext(ctx, `
		UPDATE outbox
		SET state = 'queued',
			next_attempt_at_ms = NULL,
			lease_owner = NULL,
			lease_token = NULL,
			lease_expires_at_ms = NULL,
			transport_called_at_ms = NULL,
			updated_at_ms = MAX(updated_at_ms, ?)
		WHERE outbox_id = ?
		  AND state = 'dispatching'
		  AND lease_token = ?
		  AND transport_called_at_ms IS NULL
	`, nowMS, outboxID, leaseToken)
	if err != nil {
		return fmt.Errorf("release unavailable outbox item %q: %w", outboxID, err)
	}
	return r.requireLeaseMutation(ctx, "release unavailable", outboxID, result)
}

// RetryNotDispatched makes one explicitly safe-to-retry row immediately due
// while preserving its transport request identity.
func (r *OutboxRepository) RetryNotDispatched(
	ctx context.Context,
	outboxID string,
) error {
	nowMS, err := r.nowMS("retry not-dispatched outbox item")
	if err != nil {
		return err
	}
	tx, err := r.store.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("retry not-dispatched outbox item %q: begin transaction: %w", outboxID, err)
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `
		UPDATE outbox
		SET next_attempt_at_ms = ?,
			updated_at_ms = MAX(updated_at_ms, ?)
		WHERE outbox_id = ?
		  AND state = 'not_dispatched'
	`, nowMS, nowMS, outboxID)
	if err != nil {
		return fmt.Errorf("retry not-dispatched outbox item %q: %w", outboxID, err)
	}
	return r.commitSendStateChange(ctx, tx, "retry not dispatched", outboxID, nowMS, result)
}

// ReactionTargetUnsentCode is the error code of a reaction the messaging
// dispatcher holds, before the transport call, because the message it targets
// is this account's own and that message's send has not gone out yet. Such a
// reaction is next due just after the send.
const ReactionTargetUnsentCode = "reaction_target_unsent"

// commitSendStateChange finishes Cancel and RetryNotDispatched. When the
// update changed the row, the reactions held for it as their target's send
// (ReactionTargetUnsentCode) are made due 1 ms after now, in the same
// transaction: the send is due now, or canceled and never going out, and
// either way they need not wait for its old due time. The 1 ms keeps a
// retried send ahead of them in LeaseDue's order.
func (r *OutboxRepository) commitSendStateChange(
	ctx context.Context,
	tx *sql.Tx,
	operation, outboxID string,
	nowMS int64,
	result sql.Result,
) error {
	if affected, err := result.RowsAffected(); err != nil || affected != 1 {
		_ = tx.Rollback()
		return r.requireStateMutation(ctx, operation, outboxID, result)
	}
	if _, err := wakeReactionsHeldFor(ctx, tx, outboxID, nowMS); err != nil {
		return fmt.Errorf("%s outbox item %q: wake reactions held for it: %w", operation, outboxID, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("%s outbox item %q: commit: %w", operation, outboxID, err)
	}
	return nil
}

// WakeReactionsHeldFor makes the reactions held for the send sendOutboxID
// (ReactionTargetUnsentCode) due 1 ms from now, as Cancel and
// RetryNotDispatched do, and reports how many it moved. The dispatcher calls
// it when the send changed while a reaction to it was being held.
func (r *OutboxRepository) WakeReactionsHeldFor(ctx context.Context, sendOutboxID string) (int64, error) {
	nowMS, err := r.nowMS("wake reactions held for outbox item")
	if err != nil {
		return 0, err
	}
	woken, err := wakeReactionsHeldFor(ctx, r.store.db, sendOutboxID, nowMS)
	if err != nil {
		return 0, fmt.Errorf("wake reactions held for outbox item %q: %w", sendOutboxID, err)
	}
	return woken, nil
}

// wakeReactionsHeldFor moves the reactions held for the send sendOutboxID
// that are due later than 1 ms after nowMS to that time. Only reactions to
// the send's own message are held for it.
func wakeReactionsHeldFor(
	ctx context.Context,
	execer interface {
		ExecContext(context.Context, string, ...any) (sql.Result, error)
	},
	sendOutboxID string,
	nowMS int64,
) (int64, error) {
	result, err := execer.ExecContext(ctx, `
		UPDATE outbox
		SET next_attempt_at_ms = ?,
			updated_at_ms = MAX(updated_at_ms, ?)
		WHERE kind = 'reaction'
		  AND state = 'not_dispatched'
		  AND error_code = ?
		  AND next_attempt_at_ms > ?
		  AND outbox_id IN (
		      SELECT r.outbox_id
		      FROM outbox_reactions AS r
		      JOIN outbox AS send ON send.local_message_id = r.target_message_id
		      WHERE send.outbox_id = ?
		  )
	`, nowMS+1, nowMS, ReactionTargetUnsentCode, nowMS+1, sendOutboxID)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

// Cancel transitions pending work to a terminal canceled state. Active or
// already-terminal rows are rejected so a transport call cannot race a cancel.
func (r *OutboxRepository) Cancel(ctx context.Context, outboxID string) error {
	nowMS, err := r.nowMS("cancel outbox item")
	if err != nil {
		return err
	}
	tx, err := r.store.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("cancel outbox item %q: begin transaction: %w", outboxID, err)
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `
		UPDATE outbox
		SET state = 'canceled',
			next_attempt_at_ms = NULL,
			updated_at_ms = MAX(updated_at_ms, ?)
		WHERE outbox_id = ?
		  AND state IN ('queued', 'not_dispatched')
	`, nowMS, outboxID)
	if err != nil {
		return fmt.Errorf("cancel outbox item %q: %w", outboxID, err)
	}
	return r.commitSendStateChange(ctx, tx, "cancel", outboxID, nowMS, result)
}

// MarkUncertain records an unknown outcome after the transport call boundary.
// The resulting row has no next-attempt time and is not auto-retryable.
func (r *OutboxRepository) MarkUncertain(
	ctx context.Context,
	outboxID, leaseToken, class, code, detail string,
) error {
	nowMS, err := r.nowMS("mark outbox item uncertain")
	if err != nil {
		return err
	}
	result, err := r.store.db.ExecContext(ctx, `
		UPDATE outbox
		SET state = 'uncertain',
			error_class = ?,
			error_code = ?,
			error_detail = ?,
			next_attempt_at_ms = NULL,
			lease_owner = NULL,
			lease_token = NULL,
			lease_expires_at_ms = NULL,
			transport_called_at_ms = NULL,
			updated_at_ms = MAX(updated_at_ms, ?)
		WHERE outbox_id = ?
		  AND state = 'dispatching'
		  AND lease_token = ?
		  AND transport_called_at_ms IS NOT NULL
	`,
		nullableOutboxText(class),
		nullableOutboxText(code),
		nullableOutboxText(detail),
		nowMS,
		outboxID,
		leaseToken,
	)
	if err != nil {
		return fmt.Errorf("mark outbox item %q uncertain: %w", outboxID, err)
	}
	return r.requireLeaseMutation(ctx, "mark uncertain", outboxID, result)
}

// Reject records a terminal rejection. A rejection may occur on either side of
// the call boundary, so only active lease ownership is required.
func (r *OutboxRepository) Reject(
	ctx context.Context,
	outboxID, leaseToken, class, code, detail string,
) error {
	nowMS, err := r.nowMS("reject outbox item")
	if err != nil {
		return err
	}
	result, err := r.store.db.ExecContext(ctx, `
		UPDATE outbox
		SET state = 'rejected',
			error_class = ?,
			error_code = ?,
			error_detail = ?,
			next_attempt_at_ms = NULL,
			lease_owner = NULL,
			lease_token = NULL,
			lease_expires_at_ms = NULL,
			transport_called_at_ms = NULL,
			updated_at_ms = MAX(updated_at_ms, ?)
		WHERE outbox_id = ?
		  AND state = 'dispatching'
		  AND lease_token = ?
	`,
		nullableOutboxText(class),
		nullableOutboxText(code),
		nullableOutboxText(detail),
		nowMS,
		outboxID,
		leaseToken,
	)
	if err != nil {
		return fmt.Errorf("reject outbox item %q: %w", outboxID, err)
	}
	return r.requireLeaseMutation(ctx, "reject", outboxID, result)
}

// ConfirmWithoutResult terminally confirms an active called lease whose
// operation yields no remote result identity.
func (r *OutboxRepository) ConfirmWithoutResult(
	ctx context.Context,
	outboxID, leaseToken string,
) error {
	nowMS, err := r.nowMS("confirm outbox item without result")
	if err != nil {
		return err
	}
	result, err := r.store.db.ExecContext(ctx, `
		UPDATE outbox
		SET state = 'confirmed',
			error_class = NULL,
			error_code = NULL,
			error_detail = NULL,
			next_attempt_at_ms = NULL,
			lease_owner = NULL,
			lease_token = NULL,
			lease_expires_at_ms = NULL,
			transport_called_at_ms = NULL,
			confirmed_at_ms = COALESCE(confirmed_at_ms, ?),
			updated_at_ms = MAX(updated_at_ms, ?)
		WHERE outbox_id = ?
		  AND state = 'dispatching'
		  AND lease_token = ?
		  AND transport_called_at_ms IS NOT NULL
	`, nowMS, nowMS, outboxID, leaseToken)
	if err != nil {
		return fmt.Errorf("confirm outbox item %q without result: %w", outboxID, err)
	}
	return r.requireLeaseMutation(ctx, "confirm without result", outboxID, result)
}

// ConfirmReaction terminally confirms a reaction's active called lease and, in
// the same transaction, applies the reaction to the read model as this
// account's own. Sending a reaction stores nothing else locally, so without
// this row a reader would see the reaction only if the transport later
// reported it back. The row is the one such a report addresses
// (SelfReactorKey), and it is applied with ApplyReaction's ordering rule, so a
// mutation of the same reactor that already carries a later time wins.
//
// The target's account and conversation are read from the message as it is
// stored now, not from the outbox row, because a message can be rebound to
// another conversation after its reaction was queued. applied reports whether
// the read model changed.
//
// A message whose reactions come from full snapshots (Google, which has a
// reaction_snapshot_fences row) gets no own row when the latest snapshot
// applied to it was received at or after the transport was called. Such a
// snapshot may already list the reaction under the reactor the phone names,
// and an own row beside it would count the reaction twice until the next
// snapshot. It may instead have left the phone before the phone applied the
// reaction; then the reaction shows from the next snapshot that lists it,
// the same gap the other order has, where that snapshot tombstones the own
// row.
func (r *OutboxRepository) ConfirmReaction(
	ctx context.Context,
	confirmation ReactionConfirmation,
) (applied bool, err error) {
	occurredAtMS := confirmation.OccurredAt.UnixMilli()
	if occurredAtMS <= 0 {
		return false, fmt.Errorf(
			"confirm reaction outbox item %q: occurrence time is not positive",
			confirmation.OutboxID,
		)
	}
	nowMS, err := r.nowMS("confirm reaction outbox item")
	if err != nil {
		return false, err
	}
	tx, err := r.store.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf(
			"confirm reaction outbox item %q: begin transaction: %w",
			confirmation.OutboxID,
			err,
		)
	}
	defer tx.Rollback()

	// Read before the update clears it. The update below succeeds only when
	// the row is still called under this lease, so the value is then set.
	var calledAtMS sql.NullInt64
	if err := tx.QueryRowContext(ctx, `
		SELECT transport_called_at_ms FROM outbox WHERE outbox_id = ?
	`, confirmation.OutboxID).Scan(&calledAtMS); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf(
			"confirm reaction outbox item %q: read transport call time: %w",
			confirmation.OutboxID,
			err,
		)
	}

	result, err := tx.ExecContext(ctx, `
		UPDATE outbox
		SET state = 'confirmed',
			result_remote_id = ?,
			error_class = NULL,
			error_code = NULL,
			error_detail = NULL,
			next_attempt_at_ms = NULL,
			lease_owner = NULL,
			lease_token = NULL,
			lease_expires_at_ms = NULL,
			transport_called_at_ms = NULL,
			confirmed_at_ms = COALESCE(confirmed_at_ms, ?),
			updated_at_ms = MAX(updated_at_ms, ?)
		WHERE outbox_id = ?
		  AND kind = 'reaction'
		  AND state = 'dispatching'
		  AND lease_token = ?
		  AND transport_called_at_ms IS NOT NULL
	`,
		nullableOutboxText(strings.TrimSpace(confirmation.ResultRemoteID)),
		nowMS,
		nowMS,
		confirmation.OutboxID,
		confirmation.LeaseToken,
	)
	if err != nil {
		return false, fmt.Errorf("confirm reaction outbox item %q: update: %w", confirmation.OutboxID, err)
	}
	if err := r.requireLeaseMutationWithQueryer(
		ctx, tx, "confirm reaction", confirmation.OutboxID, result,
	); err != nil {
		return false, err
	}

	reaction := ReactionApply{
		ReactorKey:    SelfReactorKey,
		ReactorIsSelf: true,
		ReactorLabel:  SelfReactorLabel,
		OccurredAtMS:  occurredAtMS,
		SourceSeqMS:   occurredAtMS,
	}
	var action string
	var snapshotSeqMS sql.NullInt64
	if err := tx.QueryRowContext(ctx, `
		SELECT m.message_id, m.account_id, m.conversation_id, r.emoji, r.action, f.source_seq_ms
		FROM outbox_reactions AS r
		JOIN messages AS m ON m.message_id = r.target_message_id
		LEFT JOIN reaction_snapshot_fences AS f ON f.message_id = m.message_id
		WHERE r.outbox_id = ?
	`, confirmation.OutboxID).Scan(
		&reaction.MessageID,
		&reaction.AccountID,
		&reaction.ConversationID,
		&reaction.Emoji,
		&action,
		&snapshotSeqMS,
	); err != nil {
		return false, fmt.Errorf(
			"confirm reaction outbox item %q: read reaction target: %w",
			confirmation.OutboxID,
			err,
		)
	}
	reaction.Action = bridge.ReactionAction(action)
	skipReactionApply := false
	if actorID := strings.TrimSpace(confirmation.ActorIdentityID); actorID != "" {
		var isSelf bool
		var displayName, canonicalValue string
		actorErr := tx.QueryRowContext(ctx, `
			SELECT is_self, display_name, canonical_value
			FROM identities
			WHERE identity_id = ? AND account_id = ?
		`, actorID, reaction.AccountID).Scan(&isSelf, &displayName, &canonicalValue)
		if actorErr != nil && !errors.Is(actorErr, sql.ErrNoRows) {
			return false, fmt.Errorf(
				"confirm reaction outbox item %q: read actor identity %q: %w",
				confirmation.OutboxID,
				actorID,
				actorErr,
			)
		}
		actorIDCopy := actorID
		reaction.ReactorIdentityID = &actorIDCopy
		if actorErr == nil && isSelf {
			reaction.ReactorKey = SelfReactorKey
			reaction.ReactorIsSelf = true
			reaction.ReactorLabel = SelfReactorLabel
		} else {
			// The dispatching Signal account was demoted (account switched)
			// between transport send and confirmation. Record the mutation
			// under that account's own demoted reactor key so it cannot
			// overwrite the newly connected account's 'self' reaction.
			label := strings.TrimSpace(displayName)
			if label == "" {
				label = strings.TrimSpace(canonicalValue)
			}
			if label == "" {
				label = actorID
			}
			reaction.ReactorKey = actorID
			reaction.ReactorIsSelf = false
			reaction.ReactorLabel = label
		}
	} else if confirmation.EnforceActorOwnership {
		// Dispatch ran without a materialized self identity. If an active self
		// identity now exists for this account (e.g. another Signal account
		// connected and reconciled before confirmation committed), refuse to
		// write to 'self' so the new account's reaction cannot be overwritten.
		var hasActiveSelf bool
		if selfErr := tx.QueryRowContext(ctx, `
			SELECT EXISTS(
				SELECT 1 FROM identities
				WHERE account_id = ? AND is_self = 1
			)
		`, reaction.AccountID).Scan(&hasActiveSelf); selfErr != nil {
			return false, fmt.Errorf(
				"confirm reaction outbox item %q: check active self identities: %w",
				confirmation.OutboxID,
				selfErr,
			)
		}
		if hasActiveSelf {
			skipReactionApply = true
		}
	}
	if !skipReactionApply && (!snapshotSeqMS.Valid || snapshotSeqMS.Int64 < calledAtMS.Int64) {
		applied, err = applyReaction(ctx, tx, reaction, nowMS)
		if err != nil {
			return false, fmt.Errorf("confirm reaction outbox item %q: %w", confirmation.OutboxID, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("confirm reaction outbox item %q: commit: %w", confirmation.OutboxID, err)
	}
	return applied, nil
}

// Confirm atomically records a known remote result for the active called
// transport lease.
func (r *OutboxRepository) Confirm(
	ctx context.Context,
	confirmation Confirmation,
) error {
	resultRemoteID := confirmation.ResultRemoteID
	if resultRemoteID == "" {
		resultRemoteID = confirmation.TransportResultID
	}
	if strings.TrimSpace(resultRemoteID) == "" {
		return fmt.Errorf("confirm outbox item %q: remote result ID is empty", confirmation.OutboxID)
	}
	nowMS, err := r.nowMS("confirm outbox item")
	if err != nil {
		return err
	}
	tx, err := r.store.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("confirm outbox item %q: begin transaction: %w", confirmation.OutboxID, err)
	}
	defer tx.Rollback()

	result, err := tx.ExecContext(ctx, `
		UPDATE outbox
		SET state = 'confirmed',
			result_remote_id = ?,
			error_class = NULL,
			error_code = NULL,
			error_detail = NULL,
			next_attempt_at_ms = NULL,
			lease_owner = NULL,
			lease_token = NULL,
			lease_expires_at_ms = NULL,
			transport_called_at_ms = NULL,
			confirmed_at_ms = COALESCE(confirmed_at_ms, ?),
			updated_at_ms = MAX(updated_at_ms, ?)
		WHERE outbox_id = ?
		  AND state = 'dispatching'
		  AND lease_token = ?
		  AND transport_called_at_ms IS NOT NULL
	`, resultRemoteID, nowMS, nowMS, confirmation.OutboxID, confirmation.LeaseToken)
	if err != nil {
		return fmt.Errorf("confirm outbox item %q: update: %w", confirmation.OutboxID, err)
	}
	if err := r.requireLeaseMutationWithQueryer(ctx, tx, "confirm", confirmation.OutboxID, result); err != nil {
		return err
	}

	var (
		accountID          string
		localMessageID     sql.NullString
		transportRequestID string
	)
	if err := tx.QueryRowContext(ctx, `
		SELECT account_id, local_message_id, transport_request_id
		FROM outbox
		WHERE outbox_id = ?
	`, confirmation.OutboxID).Scan(
		&accountID,
		&localMessageID,
		&transportRequestID,
	); err != nil {
		return fmt.Errorf(
			"confirm outbox item %q: read local message identity: %w",
			confirmation.OutboxID,
			err,
		)
	}
	if localMessageID.Valid {
		if err := r.repointLocalMessage(
			ctx,
			tx,
			accountID,
			localMessageID.String,
			transportRequestID,
			resultRemoteID,
		); err != nil {
			return fmt.Errorf("confirm outbox item %q: %w", confirmation.OutboxID, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("confirm outbox item %q: commit: %w", confirmation.OutboxID, err)
	}
	return nil
}

// ReconcileConfirm applies an accepted transport result without requiring a
// dispatch lease. The account-scoped transport request ID is the sole
// correlation key.
func (r *OutboxRepository) ReconcileConfirm(
	ctx context.Context,
	req ReconcileRequest,
) (ReconcileOutcome, error) {
	checks := []struct {
		name  string
		value string
	}{
		{name: "account ID", value: req.AccountID},
		{name: "transport request ID", value: req.TransportRequestID},
		{name: "remote result ID", value: req.ResultRemoteID},
	}
	for _, check := range checks {
		if strings.TrimSpace(check.value) == "" {
			return "", fmt.Errorf("reconcile transport result: %s is empty", check.name)
		}
	}

	tx, err := r.store.db.BeginTx(ctx, nil)
	if err != nil {
		return "", fmt.Errorf("reconcile transport result: begin transaction: %w", err)
	}
	defer tx.Rollback()

	outcome, err := r.reconcileConfirmTx(ctx, tx, req)
	if err != nil {
		return "", err
	}
	if err := commitReconcile(tx, outcome, req.TransportRequestID); err != nil {
		return "", err
	}
	return outcome, nil
}

// commitReconcile commits a reconcile that changed durable state. NotFound and
// Noop changed nothing, so their transaction is left to roll back.
func commitReconcile(tx *sql.Tx, outcome ReconcileOutcome, transportRequestID string) error {
	if outcome != ReconcileOutcomeReconciled && outcome != ReconcileOutcomeEnriched {
		return nil
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("reconcile transport request %q: commit %s: %w", transportRequestID, outcome, err)
	}
	return nil
}

// reconcileConfirmTx is ReconcileConfirm inside the caller's transaction. It
// never commits; the caller commits when the outcome changed durable state.
func (r *OutboxRepository) reconcileConfirmTx(
	ctx context.Context,
	tx *sql.Tx,
	req ReconcileRequest,
) (ReconcileOutcome, error) {
	var (
		outboxID                string
		state                   OutboxState
		kind                    OutboxKind
		localMessageID          sql.NullString
		persistedResultRemoteID sql.NullString
		localRemoteMessageID    sql.NullString
		localBody               string
		bridgeKey               string
	)
	err := tx.QueryRowContext(ctx, `
		SELECT
			o.outbox_id,
			o.state,
			o.kind,
			o.local_message_id,
			o.result_remote_id,
			m.remote_message_id,
			COALESCE(m.body, ''),
			COALESCE(a.bridge_key, '')
		FROM outbox AS o
		LEFT JOIN messages AS m ON m.message_id = o.local_message_id
		LEFT JOIN accounts AS a ON a.account_id = o.account_id
		WHERE o.account_id = ? AND o.transport_request_id = ?
	`, req.AccountID, req.TransportRequestID).Scan(
		&outboxID,
		&state,
		&kind,
		&localMessageID,
		&persistedResultRemoteID,
		&localRemoteMessageID,
		&localBody,
		&bridgeKey,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return ReconcileOutcomeNotFound, nil
	}
	if err != nil {
		return "", fmt.Errorf("reconcile transport result: read correlated outbox item: %w", err)
	}

	switch state {
	case OutboxUncertain, OutboxStoreFailed:
		// Google sends media captions in a separate transport call; if an
		// uncertain captioned Google media send receives a tagged image echo,
		// bind the image's remote ID while preserving uncertainty until the
		// caption is separately settled (or kept uncertain when withheld).
		if state == OutboxUncertain &&
			kind == OutboxKindMedia &&
			captionText(localBody) != "" &&
			(bridgeKey == "google_messages" || bridgeKey == "google") {
			bound, berr := r.bindUncertainMediaTx(ctx, tx, req.AccountID, req.TransportRequestID, req.ResultRemoteID)
			if berr != nil {
				return "", berr
			}
			if bound {
				return ReconcileOutcomeEnriched, nil
			}
			return ReconcileOutcomeNoop, nil
		}
		nowMS, err := r.nowMS("reconcile transport result")
		if err != nil {
			return "", err
		}
		confirmedAtMS := req.ConfirmedAtMS
		if confirmedAtMS <= 0 {
			confirmedAtMS = nowMS
		}
		result, err := tx.ExecContext(ctx, `
			UPDATE outbox
			SET state = 'confirmed',
				result_remote_id = ?,
				error_class = NULL,
				error_code = NULL,
				error_detail = NULL,
				next_attempt_at_ms = NULL,
				confirmed_at_ms = COALESCE(confirmed_at_ms, CASE WHEN state = 'store_failed' THEN updated_at_ms ELSE ? END),
				updated_at_ms = MAX(updated_at_ms, ?)
			WHERE outbox_id = ?
			  AND state IN ('uncertain', 'store_failed')
		`, req.ResultRemoteID, confirmedAtMS, nowMS, outboxID)
		if err != nil {
			return "", fmt.Errorf("reconcile outbox item %q: confirm: %w", outboxID, err)
		}
		if err := requireSingleReconcileMutation(result, outboxID); err != nil {
			return "", err
		}
		if localMessageID.Valid &&
			localRemoteMessageID.Valid &&
			localRemoteMessageID.String == req.TransportRequestID &&
			req.ResultRemoteID != req.TransportRequestID {
			if err := r.repointLocalMessage(
				ctx,
				tx,
				req.AccountID,
				localMessageID.String,
				req.TransportRequestID,
				req.ResultRemoteID,
			); err != nil {
				return "", fmt.Errorf("reconcile outbox item %q: %w", outboxID, err)
			}
		}
		return ReconcileOutcomeReconciled, nil

	case OutboxConfirmed:
		if persistedResultRemoteID.Valid && persistedResultRemoteID.String == req.ResultRemoteID {
			return ReconcileOutcomeNoop, nil
		}
		if !localMessageID.Valid ||
			!localRemoteMessageID.Valid ||
			localRemoteMessageID.String != req.TransportRequestID ||
			req.ResultRemoteID == req.TransportRequestID {
			return ReconcileOutcomeNoop, nil
		}

		nowMS, err := r.nowMS("reconcile transport result")
		if err != nil {
			return "", err
		}
		result, err := tx.ExecContext(ctx, `
			UPDATE outbox
			SET result_remote_id = ?,
				error_class = NULL,
				error_code = NULL,
				error_detail = NULL,
				updated_at_ms = MAX(updated_at_ms, ?)
			WHERE outbox_id = ?
			  AND state = 'confirmed'
			  AND result_remote_id = transport_request_id
		`, req.ResultRemoteID, nowMS, outboxID)
		if err != nil {
			return "", fmt.Errorf("reconcile outbox item %q: enrich: %w", outboxID, err)
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return "", fmt.Errorf(
				"reconcile outbox item %q: read enrich rows affected: %w",
				outboxID,
				err,
			)
		}
		if affected == 0 {
			return ReconcileOutcomeNoop, nil
		}
		if affected != 1 {
			return "", fmt.Errorf(
				"reconcile outbox item %q: enrich affected %d rows, want 1",
				outboxID,
				affected,
			)
		}
		if err := r.repointLocalMessage(
			ctx,
			tx,
			req.AccountID,
			localMessageID.String,
			req.TransportRequestID,
			req.ResultRemoteID,
		); err != nil {
			return "", fmt.Errorf("reconcile outbox item %q: %w", outboxID, err)
		}
		return ReconcileOutcomeEnriched, nil

	default:
		return ReconcileOutcomeNoop, nil
	}
}

func requireSingleReconcileMutation(result sql.Result, outboxID string) error {
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf(
			"reconcile outbox item %q: read confirm rows affected: %w",
			outboxID,
			err,
		)
	}
	if affected != 1 {
		return fmt.Errorf(
			"reconcile outbox item %q: confirm affected %d rows, want 1",
			outboxID,
			affected,
		)
	}
	return nil
}

func (r *OutboxRepository) repointLocalMessage(
	ctx context.Context,
	tx *sql.Tx,
	accountID, localMessageID, transportRequestID, realID string,
) error {
	if realID == transportRequestID {
		return nil
	}
	nowMS, err := r.nowMS("repoint local message")
	if err != nil {
		return err
	}

	// The natural key the UPDATE below must keep unique is scoped to the
	// conversation the local row is in now, which a repair move can change
	// from the outbox row's. If the local row is gone there is nothing to
	// repoint, and an echo row already holding realID is then the only copy
	// of the sent message, so it stays.
	var (
		localConversationID  string
		localRemoteID        string
		localDirection       MessageDirection
		localSenderID        sql.NullString
		localAuthorACI       sql.NullString
		localReplyTo         sql.NullString
		remoteConversationID string
		accountBridgeKey     string
	)
	err = tx.QueryRowContext(ctx, `
		SELECT m.conversation_id, m.remote_message_id, m.direction, m.sender_identity_id, m.signal_author_aci, m.reply_to_remote_id, c.remote_conversation_id, a.bridge_key
		FROM messages AS m
		JOIN conversations AS c ON c.conversation_id = m.conversation_id
		JOIN accounts AS a ON a.account_id = m.account_id
		WHERE m.message_id = ? AND m.account_id = ?
	`, localMessageID, accountID).Scan(
		&localConversationID,
		&localRemoteID,
		&localDirection,
		&localSenderID,
		&localAuthorACI,
		&localReplyTo,
		&remoteConversationID,
		&accountBridgeKey,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("repoint local message %q: read local row: %w", localMessageID, err)
	}

	targetRemoteID := realID
	type confirmCandidate struct {
		messageID string
		remoteID  string
		direction MessageDirection
		senderID  sql.NullString
		authorACI sql.NullString
		state     MessageState
		editAtMS  sql.NullInt64
	}
	var (
		numericRow        confirmCandidate
		numericFound      bool
		numericCompatible bool
	)
	err = tx.QueryRowContext(ctx, `
		SELECT message_id, direction, sender_identity_id, signal_author_aci, state, signal_last_edit_at_ms
		FROM messages
		WHERE account_id = ?
		  AND conversation_id = ?
		  AND remote_message_id = ?
	`, accountID, localConversationID, realID).Scan(
		&numericRow.messageID,
		&numericRow.direction,
		&numericRow.senderID,
		&numericRow.authorACI,
		&numericRow.state,
		&numericRow.editAtMS,
	)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("repoint local message %q: read remote-ID collision: %w", localMessageID, err)
	}
	if err == nil && numericRow.messageID != localMessageID {
		numericFound = true
		numericRow.remoteID = realID
		comp, compErr := messageAuthorsCompatibleForMergeTx(
			ctx,
			tx,
			accountID,
			localDirection,
			localSenderID,
			localAuthorACI,
			numericRow.direction,
			numericRow.senderID,
			numericRow.authorACI,
		)
		if compErr != nil {
			return fmt.Errorf("repoint local message %q: check remote-ID collision ownership: %w", localMessageID, compErr)
		}
		numericCompatible = comp
	}

	var duplicatesToMerge []confirmCandidate
	var retiredRemotes []string

	if isSignalBridgeKey(accountBridgeKey) {
		if ts, ok := parsePositiveSignalTimestamp(realID); ok {
			seeds, seedErr := resolveSignalDispatchSenderSeedsTx(ctx, tx, accountID, localSenderID)
			if seedErr != nil {
				return fmt.Errorf("repoint local message %q: resolve Signal sender seeds: %w", localMessageID, seedErr)
			}
			var (
				primaryCompositeID     string
				compatibleComposites   []confirmCandidate
				primaryOccupiedByOther bool
			)
			if len(seeds) > 0 && strings.TrimSpace(remoteConversationID) != "" {
				primaryCompositeID = realID + ":" + v2keys.SignalIncomingSourceID(remoteConversationID, seeds[0], ts)
				seenComposite := map[string]bool{}
				for _, seed := range seeds {
					spellings := []string{seed}
					if lower := strings.ToLower(seed); lower != seed {
						spellings = append(spellings, lower)
					}
					if upper := strings.ToUpper(seed); upper != seed {
						spellings = append(spellings, upper)
					}
					for _, sp := range spellings {
						candRemoteID := realID + ":" + v2keys.SignalIncomingSourceID(remoteConversationID, sp, ts)
						if seenComposite[candRemoteID] {
							continue
						}
						seenComposite[candRemoteID] = true
						var fb confirmCandidate
						fbErr := tx.QueryRowContext(ctx, `
							SELECT message_id, direction, sender_identity_id, signal_author_aci, state, signal_last_edit_at_ms
							FROM messages
							WHERE account_id = ?
							  AND conversation_id = ?
							  AND remote_message_id = ?
						`, accountID, localConversationID, candRemoteID).Scan(
							&fb.messageID,
							&fb.direction,
							&fb.senderID,
							&fb.authorACI,
							&fb.state,
							&fb.editAtMS,
						)
						if fbErr != nil && !errors.Is(fbErr, sql.ErrNoRows) {
							return fmt.Errorf("repoint local message %q: read composite collision: %w", localMessageID, fbErr)
						}
						if fbErr == nil && fb.messageID != localMessageID {
							fb.remoteID = candRemoteID
							fbCompat, fbCompErr := messageAuthorsCompatibleForMergeTx(
								ctx,
								tx,
								accountID,
								localDirection,
								localSenderID,
								localAuthorACI,
								fb.direction,
								fb.senderID,
								fb.authorACI,
							)
							if fbCompErr != nil {
								return fmt.Errorf("repoint local message %q: check composite collision ownership: %w", localMessageID, fbCompErr)
							}
							if !fbCompat && localDirection == MessageDirectionOutgoing && fb.direction == MessageDirectionOutgoing &&
								localSenderID.Valid && strings.TrimSpace(localSenderID.String) != "" &&
								(!fb.senderID.Valid || strings.TrimSpace(fb.senderID.String) == "") &&
								(!fb.authorACI.Valid || strings.TrimSpace(fb.authorACI.String) == "") {
								// candRemoteID was already verified against
								// localSenderID's bidirectional alias seeds;
								// allow merging a senderless outgoing echo even
								// if localSenderID has since been displaced.
								fbCompat = true
							}
							if fbCompat {
								compatibleComposites = append(compatibleComposites, fb)
							} else if candRemoteID == primaryCompositeID {
								primaryOccupiedByOther = true
							}
						}
					}
				}
			}

			if len(compatibleComposites) > 1 {
				return fmt.Errorf(
					"repoint local message %q: ambiguous compatible signal fallback rows for %q",
					localMessageID,
					realID,
				)
			}

			switch {
			case numericFound && !numericCompatible:
				if len(seeds) == 0 || strings.TrimSpace(remoteConversationID) == "" {
					return fmt.Errorf(
						"repoint local message %q: signal remote ID %q belongs to incompatible row %q and no verified dispatching sender identity exists",
						localMessageID,
						realID,
						numericRow.messageID,
					)
				}
				if len(compatibleComposites) == 1 {
					targetRemoteID = compatibleComposites[0].remoteID
					duplicatesToMerge = append(duplicatesToMerge, compatibleComposites[0])
				} else {
					if primaryOccupiedByOther {
						return fmt.Errorf(
							"repoint local message %q: signal fallback remote ID %q occupied by incompatible row",
							localMessageID,
							primaryCompositeID,
						)
					}
					targetRemoteID = primaryCompositeID
				}
			case numericFound && numericCompatible:
				if len(compatibleComposites) == 1 {
					// Both the numeric representation and a verified composite
					// representation exist and are compatible with the local
					// outgoing message. Verify mutual compatibility and
					// reconcile both proven duplicate representations
					// transactionally into the single confirmed row at realID.
					comp := compatibleComposites[0]
					mutual, mErr := messageAuthorsCompatibleForMergeTx(
						ctx,
						tx,
						accountID,
						numericRow.direction,
						numericRow.senderID,
						numericRow.authorACI,
						comp.direction,
						comp.senderID,
						comp.authorACI,
					)
					if mErr != nil {
						return fmt.Errorf("repoint local message %q: check numeric/composite mutual ownership: %w", localMessageID, mErr)
					}
					if !mutual && numericRow.direction == MessageDirectionOutgoing && comp.direction == MessageDirectionOutgoing &&
						localSenderID.Valid && strings.TrimSpace(localSenderID.String) != "" &&
						(!comp.senderID.Valid || strings.TrimSpace(comp.senderID.String) == "") &&
						(!comp.authorACI.Valid || strings.TrimSpace(comp.authorACI.String) == "") {
						mutual = true
					}
					if !mutual {
						return fmt.Errorf(
							"repoint local message %q: ambiguous numeric (%q) and composite (%q) signal candidates for %q",
							localMessageID,
							numericRow.messageID,
							comp.messageID,
							realID,
						)
					}
					// Order newest edit watermark first so merging establishes
					// the latest version deterministically before folding older rows.
					numRank := int64(-1)
					if numericRow.state == MessageStateEdited {
						numRank = 0
						if numericRow.editAtMS.Valid {
							numRank = numericRow.editAtMS.Int64
						}
					}
					compRank := int64(-1)
					if comp.state == MessageStateEdited {
						compRank = 0
						if comp.editAtMS.Valid {
							compRank = comp.editAtMS.Int64
						}
					}
					if compRank > numRank {
						duplicatesToMerge = append(duplicatesToMerge, comp, numericRow)
					} else {
						duplicatesToMerge = append(duplicatesToMerge, numericRow, comp)
					}
					retiredRemotes = append(retiredRemotes, comp.remoteID)
					targetRemoteID = realID
				} else {
					duplicatesToMerge = append(duplicatesToMerge, numericRow)
					targetRemoteID = realID
				}
			default:
				// Numeric slot is empty.
				if len(compatibleComposites) == 1 {
					targetRemoteID = compatibleComposites[0].remoteID
					duplicatesToMerge = append(duplicatesToMerge, compatibleComposites[0])
				} else {
					targetRemoteID = realID
				}
			}
		} else if numericFound {
			duplicatesToMerge = append(duplicatesToMerge, numericRow)
		}
	} else if numericFound {
		duplicatesToMerge = append(duplicatesToMerge, numericRow)
	}

	if len(duplicatesToMerge) > 0 {
		// Validate reply provenance against the complete confirmation
		// equivalence set (local row, targetRemoteID, all soon-to-be-retired
		// duplicate representations, and their verified Signal ACI + timestamp
		// provenance for pending ACI tokens) so no echo can transfer a self
		// alias or suppress a valid external reply from another duplicate.
		excludedSelfRemotes := map[string]bool{
			strings.TrimSpace(localRemoteID):  true,
			strings.TrimSpace(targetRemoteID): true,
		}
		excludedSelfMessageIDs := map[string]bool{
			localMessageID: true,
		}
		excludedSelfACIs := make(map[string]bool)
		excludedSelfTimestamps := make(map[int64]bool)
		addAuthoritativeRemoteTS := func(remoteID string) {
			remoteID = strings.TrimSpace(remoteID)
			if ts, ok := parsePositiveSignalTimestamp(remoteID); ok {
				excludedSelfTimestamps[ts] = true
				return
			}
			if ts, _, ok := parseSignalCompositeRemoteID(remoteID); ok && ts > 0 {
				excludedSelfTimestamps[ts] = true
			}
		}
		// Only authoritative Signal wire timestamps and recorded edit
		// timestamps identify this message; optimistic enqueue occurred_at_ms
		// can collide with an earlier distinct parent's wire timestamp.
		addAuthoritativeRemoteTS(realID)
		addAuthoritativeRemoteTS(targetRemoteID)
		if localAuthorACI.Valid {
			if a := strings.ToLower(strings.TrimSpace(localAuthorACI.String)); a != "" && !strings.HasPrefix(a, "+") {
				excludedSelfACIs[a] = true
			}
		}
		addSenderACISeeds := func(sid sql.NullString) error {
			if !isSignalBridgeKey(accountBridgeKey) || !sid.Valid || strings.TrimSpace(sid.String) == "" {
				return nil
			}
			seeds, sErr := resolveSignalDispatchSenderSeedsTx(ctx, tx, accountID, sid)
			if sErr != nil {
				return sErr
			}
			for _, seed := range seeds {
				if low := strings.ToLower(strings.TrimSpace(seed)); low != "" && !strings.HasPrefix(low, "+") {
					excludedSelfACIs[low] = true
				}
			}
			return nil
		}
		if err := addSenderACISeeds(localSenderID); err != nil {
			return fmt.Errorf("repoint local message %q: resolve local self ACI seeds: %w", localMessageID, err)
		}
		addEditTimestamps := func(msgID string) error {
			if !isSignalBridgeKey(accountBridgeKey) {
				return nil
			}
			eRows, eErr := tx.QueryContext(ctx, `SELECT edit_at_ms FROM signal_message_edits WHERE message_id = ?`, msgID)
			if eErr != nil {
				return eErr
			}
			defer eRows.Close()
			for eRows.Next() {
				var editTS int64
				if sErr := eRows.Scan(&editTS); sErr != nil {
					return sErr
				}
				if editTS > 0 {
					excludedSelfTimestamps[editTS] = true
				}
			}
			return eRows.Err()
		}
		if err := addEditTimestamps(localMessageID); err != nil {
			return fmt.Errorf("repoint local message %q: load local edit timestamps: %w", localMessageID, err)
		}
		hasExplicitSender := (localSenderID.Valid && strings.TrimSpace(localSenderID.String) != "") ||
			(localAuthorACI.Valid && strings.TrimSpace(localAuthorACI.String) != "")
		for _, dup := range duplicatesToMerge {
			if r := strings.TrimSpace(dup.remoteID); r != "" {
				excludedSelfRemotes[r] = true
				addAuthoritativeRemoteTS(r)
			}
			excludedSelfMessageIDs[dup.messageID] = true
			if dup.editAtMS.Valid && dup.editAtMS.Int64 > 0 {
				excludedSelfTimestamps[dup.editAtMS.Int64] = true
			}
			if (dup.senderID.Valid && strings.TrimSpace(dup.senderID.String) != "") ||
				(dup.authorACI.Valid && strings.TrimSpace(dup.authorACI.String) != "") {
				hasExplicitSender = true
			}
			if dup.authorACI.Valid {
				if a := strings.ToLower(strings.TrimSpace(dup.authorACI.String)); a != "" && !strings.HasPrefix(a, "+") {
					excludedSelfACIs[a] = true
				}
			}
			if err := addSenderACISeeds(dup.senderID); err != nil {
				return fmt.Errorf("repoint local message %q: resolve duplicate self ACI seeds: %w", localMessageID, err)
			}
			if err := addEditTimestamps(dup.messageID); err != nil {
				return fmt.Errorf("repoint local message %q: load duplicate edit timestamps: %w", localMessageID, err)
			}
		}
		if isSignalBridgeKey(accountBridgeKey) && !hasExplicitSender && len(excludedSelfACIs) == 0 && localDirection == MessageDirectionOutgoing {
			// For a genuinely senderless outgoing confirmation, derive the
			// active self ACI (including via a sole phone's verified 1:1
			// metadata alias) ONLY when all active self identities on the
			// account belong to a single verified equivalence class.
			_, selfACI, uniqueClass, sErr := resolveUniqueActiveSignalSelfClassTx(ctx, tx, accountID)
			if sErr != nil {
				return fmt.Errorf("repoint local message %q: resolve active self equivalence class: %w", localMessageID, sErr)
			}
			if uniqueClass && selfACI != "" {
				excludedSelfACIs[selfACI] = true
			}
		}
		isSelfReplyRef := func(ref string) bool {
			ref = strings.TrimSpace(ref)
			if ref == "" {
				return false
			}
			if excludedSelfRemotes[ref] {
				return true
			}
			if isSignalBridgeKey(accountBridgeKey) {
				if pACI, pTS, ok := ParseSignalPendingACIReply(ref); ok {
					if excludedSelfACIs[pACI] && excludedSelfTimestamps[pTS] {
						return true
					}
				}
			}
			return false
		}
		if localReplyTo.Valid && isSelfReplyRef(localReplyTo.String) {
			if _, err := tx.ExecContext(ctx, `
				UPDATE messages
				SET reply_to_remote_id = NULL,
					updated_at_ms = MAX(updated_at_ms, ?)
				WHERE message_id = ?
			`, nowMS, localMessageID); err != nil {
				return fmt.Errorf("repoint local message %q: clear self-alias reply: %w", localMessageID, err)
			}
		}
		multiDup := len(duplicatesToMerge) > 1
		localHadAttachments := false
		if multiDup {
			var attCount int
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM message_attachments WHERE message_id = ?`, localMessageID).Scan(&attCount); err != nil {
				return fmt.Errorf("repoint local message %q: check local attachment count: %w", localMessageID, err)
			}
			localHadAttachments = attCount > 0
		}
		for idx, dup := range duplicatesToMerge {
			opts := mergeDuplicateOptions{
				excludedSelfRemotes:         excludedSelfRemotes,
				excludedSelfMessageIDs:      excludedSelfMessageIDs,
				excludedSelfACIs:            excludedSelfACIs,
				excludedSelfTimestamps:      excludedSelfTimestamps,
				preserveExistingAttachments: multiDup && (localHadAttachments || idx > 0),
			}
			if err := mergeDuplicateRowsWithOptions(
				ctx,
				tx,
				dup.messageID,
				localMessageID,
				nowMS,
				opts,
			); err != nil {
				return fmt.Errorf(
					"repoint local message %q: merge echo duplicate %q: %w",
					localMessageID,
					dup.messageID,
					mapConstraintError(err),
				)
			}
		}
		if err := tombstoneReactionsBelowFence(ctx, tx, localMessageID, nowMS); err != nil {
			return fmt.Errorf(
				"repoint local message %q: reconcile merged reactions: %w",
				localMessageID,
				mapConstraintError(err),
			)
		}
		for _, dup := range duplicatesToMerge {
			if _, err := tx.ExecContext(ctx, `
				DELETE FROM messages
				WHERE message_id = ?
			`, dup.messageID); err != nil {
				return fmt.Errorf(
					"repoint local message %q: delete echo duplicate %q: %w",
					localMessageID,
					dup.messageID,
					mapConstraintError(err),
				)
			}
		}
		for _, retired := range retiredRemotes {
			if retired == "" || retired == targetRemoteID {
				continue
			}
			if _, err := tx.ExecContext(ctx, `
				UPDATE messages
				SET reply_to_remote_id = ?,
					updated_at_ms = MAX(updated_at_ms, ?)
				WHERE account_id = ?
				  AND conversation_id = ?
				  AND reply_to_remote_id = ?
				  AND message_id != ?
				  AND remote_message_id != ?
			`, targetRemoteID, nowMS, accountID, localConversationID, retired, localMessageID, targetRemoteID); err != nil {
				return fmt.Errorf(
					"repoint local message %q: repoint replies from retired composite %q: %w",
					localMessageID,
					retired,
					mapConstraintError(err),
				)
			}
		}
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE messages
		SET remote_message_id = ?,
			reply_to_remote_id = CASE
				WHEN reply_to_remote_id = ? THEN NULL
				ELSE reply_to_remote_id
			END,
			updated_at_ms = MAX(updated_at_ms, ?)
		WHERE message_id = ?
	`, targetRemoteID, targetRemoteID, nowMS, localMessageID); err != nil {
		return fmt.Errorf(
			"repoint local message %q: update remote ID: %w",
			localMessageID,
			mapConstraintError(err),
		)
	}
	if targetRemoteID != realID {
		if _, err := tx.ExecContext(ctx, `
			UPDATE outbox
			SET result_remote_id = ?
			WHERE account_id = ?
			  AND local_message_id = ?
			  AND result_remote_id = ?
		`, targetRemoteID, accountID, localMessageID, realID); err != nil {
			return fmt.Errorf(
				"repoint local message %q: update outbox fallback remote ID: %w",
				localMessageID,
				mapConstraintError(err),
			)
		}
	}
	return nil
}

func isSignalBridgeKey(bridgeKey string) bool {
	k := strings.ToLower(strings.TrimSpace(bridgeKey))
	return k == "signal_cli" || k == "signal"
}

func parsePositiveSignalTimestamp(raw string) (int64, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, false
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] < '0' || raw[i] > '9' {
			return 0, false
		}
	}
	ts, err := strconv.ParseInt(raw, 10, 64)
	return ts, err == nil && ts > 0
}

func verifyAndBindSignalDispatchSenderTx(
	ctx context.Context,
	tx *sql.Tx,
	outboxID, accountID, expectedSenderID, bindSenderID string,
	nowMS int64,
) error {
	expectedSenderID = strings.TrimSpace(expectedSenderID)
	bindSenderID = strings.TrimSpace(bindSenderID)
	var (
		localMessageID sql.NullString
		direction      MessageDirection
		storedSenderID sql.NullString
	)
	err := tx.QueryRowContext(ctx, `
		SELECT o.local_message_id, COALESCE(m.direction, ''), m.sender_identity_id
		FROM outbox AS o
		LEFT JOIN messages AS m
		  ON m.message_id = o.local_message_id AND m.account_id = o.account_id
		WHERE o.outbox_id = ? AND o.account_id = ?
	`, outboxID, accountID).Scan(&localMessageID, &direction, &storedSenderID)
	if err != nil {
		return fmt.Errorf("mark transport called for outbox item %q: read signal sender ownership: %w", outboxID, err)
	}
	if !localMessageID.Valid || strings.TrimSpace(localMessageID.String) == "" {
		return nil
	}
	if direction != MessageDirectionOutgoing {
		return fmt.Errorf(
			"mark transport called for outbox item %q: local message %q direction %q is not outgoing: %w",
			outboxID,
			localMessageID.String,
			direction,
			ErrSignalAccountSwitched,
		)
	}
	verifySelf := func(identityID string) (bool, error) {
		var (
			canonical string
			isSelf    int
		)
		qErr := tx.QueryRowContext(ctx, `
			SELECT canonical_value, is_self
			FROM identities
			WHERE identity_id = ? AND account_id = ?
		`, identityID, accountID).Scan(&canonical, &isSelf)
		if errors.Is(qErr, sql.ErrNoRows) {
			return false, nil
		}
		if qErr != nil {
			return false, qErr
		}
		if isSelf == 0 {
			return false, nil
		}
		selfPhone, selfACI, unique, uErr := resolveUniqueActiveSignalSelfClassTx(ctx, tx, accountID)
		if uErr != nil {
			return false, uErr
		}
		if !unique {
			return false, nil
		}
		low := strings.ToLower(strings.TrimSpace(canonical))
		return low != "" && (low == selfPhone || low == selfACI), nil
	}
	if !storedSenderID.Valid || strings.TrimSpace(storedSenderID.String) == "" {
		if expectedSenderID != "" {
			return fmt.Errorf(
				"mark transport called for outbox item %q: expected sender %q missing on local message: %w",
				outboxID,
				expectedSenderID,
				ErrSignalAccountSwitched,
			)
		}
		if bindSenderID == "" {
			return fmt.Errorf(
				"mark transport called for outbox item %q: unbound Signal message has no verified active self identity to bind: %w",
				outboxID,
				ErrSignalAccountSwitched,
			)
		}
		isSelf, sErr := verifySelf(bindSenderID)
		if sErr != nil {
			return fmt.Errorf("mark transport called for outbox item %q: verify bind sender %q: %w", outboxID, bindSenderID, sErr)
		}
		if !isSelf {
			return fmt.Errorf(
				"mark transport called for outbox item %q: bind sender %q is not an active self identity: %w",
				outboxID,
				bindSenderID,
				ErrSignalAccountSwitched,
			)
		}
		res, uErr := tx.ExecContext(ctx, `
			UPDATE messages
			SET sender_identity_id = ?,
				updated_at_ms = MAX(updated_at_ms, ?)
			WHERE message_id = ?
			  AND account_id = ?
			  AND direction = 'outgoing'
			  AND sender_identity_id IS NULL
		`, bindSenderID, nowMS, localMessageID.String, accountID)
		if uErr != nil {
			return fmt.Errorf("mark transport called for outbox item %q: bind sender %q: %w", outboxID, bindSenderID, mapConstraintError(uErr))
		}
		if aff, aErr := res.RowsAffected(); aErr != nil {
			return fmt.Errorf("mark transport called for outbox item %q: check bind rows: %w", outboxID, aErr)
		} else if aff != 1 {
			return fmt.Errorf(
				"mark transport called for outbox item %q: concurrent sender mutation while binding %q: %w",
				outboxID,
				bindSenderID,
				ErrSignalAccountSwitched,
			)
		}
		return nil
	}
	curSender := strings.TrimSpace(storedSenderID.String)
	if expectedSenderID != "" && curSender != expectedSenderID {
		return fmt.Errorf(
			"mark transport called for outbox item %q: stored sender %q != expected %q: %w",
			outboxID,
			curSender,
			expectedSenderID,
			ErrSignalAccountSwitched,
		)
	}
	isSelf, sErr := verifySelf(curSender)
	if sErr != nil {
		return fmt.Errorf("mark transport called for outbox item %q: verify sender %q: %w", outboxID, curSender, sErr)
	}
	if !isSelf {
		return fmt.Errorf(
			"mark transport called for outbox item %q: stored sender %q is no longer an active self identity: %w",
			outboxID,
			curSender,
			ErrSignalAccountSwitched,
		)
	}
	return nil
}

// resolveActiveSignalSelfClassStateTx inspects all active (is_self=1) Signal
// identities on accountID and reports whether any exist (hasSelf), whether all
// active rows belong to a single verified equivalence class (unique: a sole
// E.164 phone, a sole Signal ACI, or a verified bidirectional 1:1 phone <-> ACI
// pair), and the canonical phone and ACI of that class (deriving a verified 1:1
// metadata alias peer when only one side is present as an active row).
func resolveActiveSignalSelfClassStateTx(
	ctx context.Context,
	tx *sql.Tx,
	accountID string,
) (phone string, aci string, hasSelf bool, unique bool, err error) {
	rows, err := tx.QueryContext(ctx, `SELECT canonical_value FROM identities WHERE account_id = ? AND is_self = 1`, accountID)
	if err != nil {
		return "", "", false, false, err
	}
	var selfVals []string
	for rows.Next() {
		var v string
		if sErr := rows.Scan(&v); sErr != nil {
			rows.Close()
			return "", "", false, false, sErr
		}
		if low := strings.ToLower(strings.TrimSpace(v)); low != "" {
			selfVals = append(selfVals, low)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return "", "", false, false, err
	}
	if len(selfVals) == 0 {
		return "", "", false, false, nil
	}
	for _, v := range selfVals {
		if strings.HasPrefix(v, "+") {
			if phone != "" && phone != v {
				return "", "", true, false, nil
			}
			phone = v
		} else {
			if aci != "" && aci != v {
				return "", "", true, false, nil
			}
			aci = v
		}
	}
	aliasEdges, err := loadSignalCrossKindAliasEdgesTx(ctx, tx, accountID)
	if err != nil {
		return "", "", true, false, err
	}
	if phone != "" && aci != "" {
		peers := aliasEdges[phone]
		if len(peers) != 1 || !peers[aci] || len(aliasEdges[aci]) != 1 {
			return "", "", true, false, nil
		}
		return phone, aci, true, true, nil
	}
	if phone != "" {
		if peers := aliasEdges[phone]; len(peers) == 1 {
			for p := range peers {
				if !strings.HasPrefix(p, "+") && len(aliasEdges[p]) == 1 {
					aci = p
				}
			}
		}
		return phone, aci, true, true, nil
	}
	if peers := aliasEdges[aci]; len(peers) == 1 {
		for p := range peers {
			if strings.HasPrefix(p, "+") && len(aliasEdges[p]) == 1 {
				phone = p
			}
		}
	}
	return phone, aci, true, true, nil
}

// resolveUniqueActiveSignalSelfClassTx reports whether all active (is_self=1)
// Signal identities on accountID belong to a single verified equivalence class.
func resolveUniqueActiveSignalSelfClassTx(
	ctx context.Context,
	tx *sql.Tx,
	accountID string,
) (phone string, aci string, unique bool, err error) {
	phone, aci, _, unique, err = resolveActiveSignalSelfClassStateTx(ctx, tx, accountID)
	return phone, aci, unique, err
}

func resolveSignalDispatchSenderSeedsTx(
	ctx context.Context,
	tx *sql.Tx,
	accountID string,
	localSenderID sql.NullString,
) ([]string, error) {
	var seeds []string
	seen := map[string]bool{}
	addSeed := func(raw string) {
		v := strings.TrimSpace(raw)
		if v == "" || seen[v] {
			return
		}
		seen[v] = true
		seeds = append(seeds, v)
	}
	if localSenderID.Valid && strings.TrimSpace(localSenderID.String) != "" {
		var canonical string
		err := tx.QueryRowContext(ctx, `
			SELECT canonical_value
			FROM identities
			WHERE identity_id = ? AND account_id = ?
		`, localSenderID.String, accountID).Scan(&canonical)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if err == nil {
			addSeed(canonical)
		}
		// Expand ONLY verified bidirectional 1:1 signal_aliases metadata for
		// the recorded sender (never unrelated active self identities).
		if len(seeds) > 0 {
			edges, err := loadSignalCrossKindAliasEdgesTx(ctx, tx, accountID)
			if err != nil {
				return nil, err
			}
			baseSeeds := append([]string(nil), seeds...)
			for _, base := range baseSeeds {
				key := strings.ToLower(base)
				if peers := edges[key]; len(peers) == 1 {
					for peerKey := range peers {
						if len(edges[peerKey]) == 1 {
							addSeed(peerKey)
						}
					}
				}
			}
		}
		return seeds, nil
	}
	// Senderless outgoing row: expand ONLY when all active self identities on
	// the account belong to a single verified equivalence class.
	selfPhone, selfACI, unique, err := resolveUniqueActiveSignalSelfClassTx(ctx, tx, accountID)
	if err != nil {
		return nil, err
	}
	if unique {
		addSeed(selfPhone)
		addSeed(selfACI)
	}
	return seeds, nil
}

// MarkStoreFailed records that the remote operation was accepted but its local
// result could not be committed by the projection layer.
func (r *OutboxRepository) MarkStoreFailed(
	ctx context.Context,
	outboxID, leaseToken, transportResultID, detail string,
) error {
	if strings.TrimSpace(transportResultID) == "" {
		return fmt.Errorf("mark outbox item %q store failed: transport result ID is empty", outboxID)
	}
	nowMS, err := r.nowMS("mark outbox item store failed")
	if err != nil {
		return err
	}
	result, err := r.store.db.ExecContext(ctx, `
		UPDATE outbox
		SET state = 'store_failed',
			result_remote_id = ?,
			error_detail = ?,
			next_attempt_at_ms = NULL,
			lease_owner = NULL,
			lease_token = NULL,
			lease_expires_at_ms = NULL,
			transport_called_at_ms = NULL,
			confirmed_at_ms = COALESCE(confirmed_at_ms, ?),
			updated_at_ms = MAX(updated_at_ms, ?)
		WHERE outbox_id = ?
		  AND state = 'dispatching'
		  AND lease_token = ?
		  AND transport_called_at_ms IS NOT NULL
	`,
		transportResultID,
		nullableOutboxText(detail),
		nowMS,
		nowMS,
		outboxID,
		leaseToken,
	)
	if err != nil {
		return fmt.Errorf("mark outbox item %q store failed: %w", outboxID, err)
	}
	return r.requireLeaseMutation(ctx, "mark store failed", outboxID, result)
}

// RecoverExpiredLeases ends every expired dispatch lease. A lease whose
// transport call never started makes its row not_dispatched, due at once; a
// lease whose call started makes its row uncertain, so nothing sends it again.
//
// The call recovers each expired lease under its own savepoint, so a recovery
// write that fails on the row itself (see isRowLeaseFailure) undoes only that
// row's write, and the call goes on to the other expired leases. It leaves
// such a row as it was: dispatching, with its lease expired and its
// transport_called_at_ms and attempt_count unchanged. LeaseDueBatch and
// RetryNotDispatched pass over a dispatching row, and MarkTransportCalled
// refuses an expired lease, so the row waits, unsent, and the next call tries
// its recovery again. Failed reports each such row.
//
// Any other failure (busy, locked, I/O, corruption, cancellation) belongs to
// the store, not the row, and fails the whole call, committing nothing on the
// single-transaction fast path.
func (r *OutboxRepository) RecoverExpiredLeases(
	ctx context.Context,
	now time.Time,
) (RecoveredLeases, error) {
	nowMS := now.UnixMilli()
	if nowMS <= 0 {
		return RecoveredLeases{}, fmt.Errorf("recover expired outbox leases: current Unix time is not positive")
	}
	conn, err := r.store.db.Conn(ctx)
	if err != nil {
		return RecoveredLeases{}, fmt.Errorf("recover expired outbox leases: acquire connection: %w", err)
	}
	defer conn.Close()

	if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		// If cancellation raced SQLite stepping BEGIN IMMEDIATE, SQLite may
		// still have opened the write transaction while modernc returns
		// ctx.Err(). Always roll back before releasing the connection.
		rollbackConn(conn)
		return RecoveredLeases{}, fmt.Errorf("recover expired outbox leases: begin transaction: %w", err)
	}
	txActive := true
	defer func() {
		if txActive {
			rollbackConn(conn)
		}
	}()

	// The call reads every expired lease before it writes any, and meets each
	// once. Selecting rowid alongside a nullable outbox_id lets recovery handle
	// a rebuilt row whose outbox_id is NULL without aborting healthy leases.
	type expiredLease struct {
		rowID           int64
		outboxID        string
		hasOutboxID     bool
		transportCalled bool
	}
	rows, err := conn.QueryContext(ctx, `
		SELECT rowid, outbox_id, transport_called_at_ms IS NOT NULL
		FROM outbox
		WHERE state = 'dispatching'
		  AND lease_expires_at_ms <= ?
		ORDER BY lease_expires_at_ms, outbox_id, rowid
	`, nowMS)
	if err != nil {
		return RecoveredLeases{}, fmt.Errorf("recover expired outbox leases: select expired leases: %w", err)
	}
	expired, err := collectRows(rows, func(row rowScanner) (expiredLease, error) {
		var (
			lease    expiredLease
			outboxID sql.NullString
		)
		err := row.Scan(&lease.rowID, &outboxID, &lease.transportCalled)
		lease.hasOutboxID = outboxID.Valid
		if outboxID.Valid {
			lease.outboxID = outboxID.String
		} else {
			lease.outboxID = fmt.Sprintf("rowid:%d", lease.rowID)
		}
		return lease, err
	})
	if err != nil {
		return RecoveredLeases{}, fmt.Errorf("recover expired outbox leases: scan expired leases: %w", err)
	}

	var recovered RecoveredLeases
	isolatePerRow := false
	for _, lease := range expired {
		// A pre-call lease with a NULL outbox_id cannot be safely leased by
		// LeaseDueBatch (which scans outbox_id into string); leave it
		// dispatching and report it as a row-scoped failure so it never blocks
		// fresh sends. Post-call rows move straight to uncertain.
		if !lease.hasOutboxID && !lease.transportCalled {
			recovered.Failed = append(recovered.Failed, LeaseRecoveryFailure{
				OutboxID:        lease.outboxID,
				TransportCalled: false,
				Err:             fmt.Errorf("recover pre-call outbox lease %q: %w: outbox_id is NULL", lease.outboxID, errOutboxRowUnreadable),
			})
			continue
		}
		failed, txEnded, err := recoverExpiredLease(ctx, conn, lease.rowID, lease.outboxID, lease.transportCalled, nowMS)
		switch {
		case txEnded:
			// A row-scoped RAISE(ROLLBACK) ended the shared transaction.
			// Replay the snapshot with one transaction per lease so healthy
			// rows still recover and never get held back by the failing row.
			txActive = false
			rollbackConn(conn)
			isolatePerRow = true
		case err != nil:
			return RecoveredLeases{}, fmt.Errorf("recover expired outbox leases: %w", err)
		case failed != nil:
			recovered.Failed = append(recovered.Failed, LeaseRecoveryFailure{
				OutboxID:        lease.outboxID,
				TransportCalled: lease.transportCalled,
				Err:             failed,
			})
		case lease.transportCalled:
			recovered.Uncertain++
		default:
			recovered.NotDispatched++
		}
		if isolatePerRow {
			break
		}
	}
	if !isolatePerRow {
		if ctxErr := ctx.Err(); ctxErr != nil {
			rollbackConn(conn)
			txActive = false
			return RecoveredLeases{}, fmt.Errorf("recover expired outbox leases: %w", ctxErr)
		}
		if err := commitConn(conn); err != nil {
			// On a deferred foreign-key violation SQLite leaves the transaction
			// open and the writer lock held until ROLLBACK runs explicitly.
			rollbackConn(conn)
			txActive = false
			if isRowLeaseFailure(err) {
				isolatePerRow = true
			} else {
				return RecoveredLeases{}, fmt.Errorf("recover expired outbox leases: commit: %w", err)
			}
		} else {
			txActive = false
			return recovered, nil
		}
	}

	// Per-row transaction fallback: isolates row-scoped RAISE(ROLLBACK) and
	// deferred foreign-key violations that cannot be contained by a savepoint
	// inside a shared transaction. If a later store error aborts the fallback,
	// return whatever earlier rows already committed or failed alongside the
	// error so callers publish accurate health and wake notifications.
	recovered = RecoveredLeases{}
	for _, lease := range expired {
		if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
			rollbackConn(conn)
			return recovered, fmt.Errorf("recover expired outbox leases: begin isolated transaction: %w", err)
		}
		// Re-check inside this transaction because another writer could have
		// confirmed, canceled, or renewed the lease after the shared
		// transaction rolled back.
		var stillCalled bool
		checkErr := conn.QueryRowContext(ctx, `
			SELECT transport_called_at_ms IS NOT NULL
			FROM outbox
			WHERE rowid = ?
			  AND state = 'dispatching'
			  AND lease_expires_at_ms <= ?
		`, lease.rowID, nowMS).Scan(&stillCalled)
		if errors.Is(checkErr, sql.ErrNoRows) {
			rollbackConn(conn)
			continue
		}
		if checkErr != nil {
			rollbackConn(conn)
			return recovered, fmt.Errorf("recover expired outbox leases: recheck outbox lease %q: %w", lease.outboxID, checkErr)
		}
		lease.transportCalled = stillCalled
		if !lease.hasOutboxID && !lease.transportCalled {
			rollbackConn(conn)
			recovered.Failed = append(recovered.Failed, LeaseRecoveryFailure{
				OutboxID:        lease.outboxID,
				TransportCalled: false,
				Err:             fmt.Errorf("recover pre-call outbox lease %q: %w: outbox_id is NULL", lease.outboxID, errOutboxRowUnreadable),
			})
			continue
		}
		recoverErr := recoverOutboxLease(ctx, conn, lease.rowID, lease.outboxID, lease.transportCalled, nowMS)
		if recoverErr != nil {
			rollbackConn(conn)
			if isRowLeaseFailure(recoverErr) {
				recovered.Failed = append(recovered.Failed, LeaseRecoveryFailure{
					OutboxID:        lease.outboxID,
					TransportCalled: lease.transportCalled,
					Err:             recoverErr,
				})
				continue
			}
			return recovered, fmt.Errorf("recover expired outbox leases: %w", recoverErr)
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			rollbackConn(conn)
			return recovered, fmt.Errorf("recover expired outbox leases: %w", ctxErr)
		}
		if commitErr := commitConn(conn); commitErr != nil {
			rollbackConn(conn)
			if isRowLeaseFailure(commitErr) {
				recovered.Failed = append(recovered.Failed, LeaseRecoveryFailure{
					OutboxID:        lease.outboxID,
					TransportCalled: lease.transportCalled,
					Err:             fmt.Errorf("recover outbox lease %q: commit: %w", lease.outboxID, commitErr),
				})
				continue
			}
			return recovered, fmt.Errorf("recover expired outbox leases: commit: %w", commitErr)
		}
		if lease.transportCalled {
			recovered.Uncertain++
		} else {
			recovered.NotDispatched++
		}
	}
	return recovered, nil
}

// commitConn executes COMMIT on a pinned connection with context.Background()
// (no deadline) so neither caller cancellation nor a slow post-commit WAL
// checkpoint can replace a durable SQLite commit with a context error and hide
// committed recoveries from dispatch. Callers check ctx.Err() before calling
// commitConn.
func commitConn(conn *sql.Conn) error {
	_, err := conn.ExecContext(context.Background(), `COMMIT`)
	return err
}

// rollbackConn issues a best-effort ROLLBACK on a pinned connection using an
// uncanceled context so a failed COMMIT (such as a deferred foreign-key check)
// or canceled caller never returns the connection to the pool holding SQLite's
// writer lock.
func rollbackConn(conn *sql.Conn) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _ = conn.ExecContext(ctx, `ROLLBACK`)
}

// recoverExpiredLease recovers one expired lease under its own savepoint. A
// recovery write that fails on the row (isRowLeaseFailure) comes back as
// failed, after recoverExpiredLease undoes it. If a row-scoped RAISE(ROLLBACK)
// destroys the enclosing transaction, txEnded is reported true so the caller
// can isolate each lease in its own transaction. Any other error fails the
// caller's whole transaction.
func recoverExpiredLease(
	ctx context.Context,
	conn *sql.Conn,
	rowID int64,
	id string,
	transportCalled bool,
	nowMS int64,
) (failed error, txEnded bool, err error) {
	if _, err := conn.ExecContext(ctx, `SAVEPOINT recover_lease`); err != nil {
		return nil, false, fmt.Errorf("recover outbox item %q: open savepoint: %w", id, err)
	}
	recoverErr := recoverOutboxLease(ctx, conn, rowID, id, transportCalled, nowMS)
	if recoverErr != nil {
		if !isRowLeaseFailure(recoverErr) {
			return nil, false, recoverErr
		}
		// A trigger's RAISE(ROLLBACK) ends the whole transaction instead; then
		// no savepoint remains, so signal the caller to isolate each row in its
		// own transaction.
		if _, rbErr := conn.ExecContext(ctx, `ROLLBACK TO recover_lease`); rbErr != nil {
			return recoverErr, true, nil
		}
	}
	if _, err := conn.ExecContext(ctx, `RELEASE recover_lease`); err != nil {
		return nil, false, errors.Join(recoverErr, fmt.Errorf("recover outbox item %q: release savepoint: %w", id, err))
	}
	return recoverErr, false, nil
}

// recoverOutboxLease ends one expired lease with the outcome its transport
// call allows: not_dispatched and due at once before the call started,
// uncertain after it.
func recoverOutboxLease(
	ctx context.Context,
	conn *sql.Conn,
	rowID int64,
	id string,
	transportCalled bool,
	nowMS int64,
) error {
	query := `
		UPDATE outbox
		SET state = 'not_dispatched',
			next_attempt_at_ms = ?,
			lease_owner = NULL,
			lease_token = NULL,
			lease_expires_at_ms = NULL,
			transport_called_at_ms = NULL,
			updated_at_ms = MAX(updated_at_ms, ?)
		WHERE rowid = ?
		  AND state = 'dispatching'
		  AND lease_expires_at_ms <= ?
		  AND transport_called_at_ms IS NULL`
	arguments := []any{nowMS, nowMS, rowID, nowMS}
	phase := "pre-call"
	if transportCalled {
		query = `
		UPDATE outbox
		SET state = 'uncertain',
			next_attempt_at_ms = NULL,
			lease_owner = NULL,
			lease_token = NULL,
			lease_expires_at_ms = NULL,
			transport_called_at_ms = NULL,
			updated_at_ms = MAX(updated_at_ms, ?)
		WHERE rowid = ?
		  AND state = 'dispatching'
		  AND lease_expires_at_ms <= ?
		  AND transport_called_at_ms IS NOT NULL`
		arguments = []any{nowMS, rowID, nowMS}
		phase = "post-call"
	}
	result, err := conn.ExecContext(ctx, query, arguments...)
	if err != nil {
		return fmt.Errorf("recover %s outbox lease %q: %w", phase, id, err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("recover %s outbox lease %q: read rows affected: %w", phase, id, err)
	}
	switch affected {
	case 1:
		return nil
	case 0:
		// The transaction holds the write lock and just read the row as an
		// expired lease in this phase, so only a trigger's RAISE(IGNORE) skips
		// the write.
		return fmt.Errorf("recover %s outbox lease %q: %w", phase, id, errOutboxRowUnchanged)
	default:
		return fmt.Errorf("recover %s outbox lease %q: affected %d rows, want 1", phase, id, affected)
	}
}

// FindByID returns an outbox row by its globally unique ID.
func (r *OutboxRepository) FindByID(
	ctx context.Context,
	outboxID string,
) (OutboxItem, error) {
	item, err := scanOutboxItem(r.store.db.QueryRowContext(ctx, `
		SELECT `+outboxColumns+`
		FROM outbox
		WHERE outbox_id = ?
	`, outboxID))
	if errors.Is(err, sql.ErrNoRows) {
		return OutboxItem{}, notFound("outbox item", outboxID)
	}
	if err != nil {
		return OutboxItem{}, fmt.Errorf("find outbox item %q: %w", outboxID, err)
	}
	return item, nil
}

// FindByIdempotencyKey returns an outbox row by its (account_id, idempotency_key).
func (r *OutboxRepository) FindByIdempotencyKey(
	ctx context.Context,
	accountID, idempotencyKey string,
) (OutboxItem, error) {
	item, err := scanOutboxItem(r.store.db.QueryRowContext(ctx, `
		SELECT `+outboxColumns+`
		FROM outbox
		WHERE account_id = ? AND idempotency_key = ?
	`, accountID, idempotencyKey))
	if errors.Is(err, sql.ErrNoRows) {
		return OutboxItem{}, notFound("outbox item", idempotencyKey)
	}
	if err != nil {
		return OutboxItem{}, fmt.Errorf("find outbox item by key %q: %w", idempotencyKey, err)
	}
	return item, nil
}

// FindStoreFailedDue returns a deterministic bounded batch of accepted
// results whose local confirmation still needs repair.
func (r *OutboxRepository) FindStoreFailedDue(
	ctx context.Context,
	limit int,
) ([]OutboxItem, error) {
	if limit <= 0 {
		return nil, fmt.Errorf("find store-failed outbox items: limit must be positive")
	}
	rows, err := r.store.db.QueryContext(ctx, `
		SELECT `+outboxColumns+`
		FROM outbox
		WHERE state = 'store_failed'
		ORDER BY updated_at_ms, outbox_id
		LIMIT ?
	`, limit)
	if err != nil {
		return nil, fmt.Errorf("find store-failed outbox items: query: %w", err)
	}
	items, err := collectRows(rows, scanOutboxItem)
	if err != nil {
		return nil, fmt.Errorf("find store-failed outbox items: scan: %w", err)
	}
	return items, nil
}

// latestOutboxStateQuery seeks outbox_local_message_idx and reads its newest
// entry; read surfaces run it for every outgoing message they render.
const latestOutboxStateQuery = `
	SELECT state, COALESCE(confirmed_at_ms, updated_at_ms), updated_at_ms, COALESCE(result_remote_id, '')
	FROM outbox
	WHERE account_id = ? AND local_message_id = ?
	ORDER BY created_at_ms DESC, outbox_id DESC
	LIMIT 1
`

// LocalMessageDelivery describes the most recent outbox delivery state for a
// local outgoing message.
type LocalMessageDelivery struct {
	State          OutboxState
	ConfirmedAtMS  int64
	UpdatedAtMS    int64
	ResultRemoteID string
}

// LatestDeliveryForLocalMessage returns the delivery state, first transport
// confirmation timestamp (falling back to updated_at_ms on legacy rows), last
// update timestamp, and transport result remote ID (populated on confirmed and
// store-failed sends) of the most recent outbox row for an optimistic outgoing
// message.
func (r *OutboxRepository) LatestDeliveryForLocalMessage(
	ctx context.Context,
	accountID, localMessageID string,
) (delivery LocalMessageDelivery, ok bool, err error) {
	var value string
	scanErr := r.store.db.QueryRowContext(
		ctx, latestOutboxStateQuery, accountID, localMessageID,
	).Scan(&value, &delivery.ConfirmedAtMS, &delivery.UpdatedAtMS, &delivery.ResultRemoteID)
	if errors.Is(scanErr, sql.ErrNoRows) {
		return LocalMessageDelivery{}, false, nil
	}
	if scanErr != nil {
		return LocalMessageDelivery{}, false, fmt.Errorf(
			"outbox state for message %q (account %q): %w",
			localMessageID,
			accountID,
			scanErr,
		)
	}
	delivery.State = OutboxState(value)
	return delivery, true, nil
}

// LatestStateForLocalMessage returns the delivery state of the most recent
// outbox row for an optimistic outgoing message, so a read surface can show
// its send lifecycle. ok is false when the message has no outbox row (a
// received message, or one whose send predates the outbox). When SendAgain has
// linked several attempts to one local message, the newest row wins.
func (r *OutboxRepository) LatestStateForLocalMessage(
	ctx context.Context,
	accountID, localMessageID string,
) (state OutboxState, ok bool, err error) {
	delivery, ok, err := r.LatestDeliveryForLocalMessage(ctx, accountID, localMessageID)
	return delivery.State, ok, err
}

// FindByTransportRequestID returns the account-scoped row carrying the stable
// request ID supplied to the transport.
func (r *OutboxRepository) FindByTransportRequestID(
	ctx context.Context,
	accountID, requestID string,
) (OutboxItem, error) {
	item, err := scanOutboxItem(r.store.db.QueryRowContext(ctx, `
		SELECT `+outboxColumns+`
		FROM outbox
		WHERE account_id = ? AND transport_request_id = ?
	`, accountID, requestID))
	if errors.Is(err, sql.ErrNoRows) {
		return OutboxItem{}, notFound("outbox transport request", accountID+"/"+requestID)
	}
	if err != nil {
		return OutboxItem{}, fmt.Errorf(
			"find outbox transport request %q for account %q: %w",
			requestID,
			accountID,
			err,
		)
	}
	return item, nil
}

// FindByResultRemoteID returns the most recently updated outbox row in the
// conversation whose reconciled result_remote_id matches resultRemoteID.
func (r *OutboxRepository) FindByResultRemoteID(
	ctx context.Context,
	accountID, conversationID, resultRemoteID string,
) (OutboxItem, error) {
	if strings.TrimSpace(accountID) == "" || strings.TrimSpace(conversationID) == "" || strings.TrimSpace(resultRemoteID) == "" {
		return OutboxItem{}, notFound("outbox result remote id", accountID+"/"+conversationID+"/"+resultRemoteID)
	}
	item, err := scanOutboxItem(r.store.db.QueryRowContext(ctx, `
		SELECT `+outboxColumns+`
		FROM outbox
		WHERE account_id = ? AND conversation_id = ? AND result_remote_id = ?
		ORDER BY updated_at_ms DESC, created_at_ms DESC, outbox_id DESC
		LIMIT 1
	`, accountID, conversationID, resultRemoteID))
	if errors.Is(err, sql.ErrNoRows) {
		return OutboxItem{}, notFound("outbox result remote id", accountID+"/"+conversationID+"/"+resultRemoteID)
	}
	if err != nil {
		return OutboxItem{}, fmt.Errorf(
			"find outbox item for result remote id %q (account %q, conversation %q): %w",
			resultRemoteID,
			accountID,
			conversationID,
			err,
		)
	}
	return item, nil
}

// FindPendingRowByTransportRequestID returns the enriched PendingRow carrying
// the stable request ID supplied to the transport.
func (r *OutboxRepository) FindPendingRowByTransportRequestID(
	ctx context.Context,
	accountID, requestID string,
) (PendingRow, error) {
	rows, err := r.store.db.QueryContext(ctx, `
		SELECT `+prefixedOutboxColumns("o")+`,
			m.body,
			oa.filename,
			oa.mime,
			orx.emoji
		FROM outbox o
		LEFT JOIN messages m ON m.message_id = o.local_message_id
		LEFT JOIN outbox_attachments oa ON oa.outbox_id = o.outbox_id AND oa.ordinal = 0
		LEFT JOIN outbox_reactions orx ON orx.outbox_id = o.outbox_id
		WHERE o.account_id = ? AND o.transport_request_id = ?
	`, accountID, requestID)
	if err != nil {
		return PendingRow{}, fmt.Errorf(
			"find outbox pending row for transport request %q (account %q): %w",
			requestID,
			accountID,
			err,
		)
	}
	items, err := collectRows(rows, scanPendingRow)
	if err != nil {
		return PendingRow{}, fmt.Errorf(
			"scan outbox pending row for transport request %q (account %q): %w",
			requestID,
			accountID,
			err,
		)
	}
	if len(items) == 0 {
		return PendingRow{}, notFound("outbox transport request", accountID+"/"+requestID)
	}
	return items[0], nil
}

const outboxColumns = `
	outbox_id,
	account_id,
	conversation_id,
	kind,
	idempotency_key,
	payload_hash,
	operation,
	state,
	local_message_id,
	transport_request_id,
	send_again_of_outbox_id,
	result_remote_id,
	error_class,
	error_code,
	error_detail,
	attempt_count,
	lease_owner,
	lease_token,
	lease_expires_at_ms,
	transport_called_at_ms,
	scheduled_for_ms,
	next_attempt_at_ms,
	expected_target_json,
	created_at_ms,
	updated_at_ms`

func prefixedOutboxColumns(alias string) string {
	columns := strings.TrimSpace(outboxColumns)
	return alias + "." + strings.ReplaceAll(columns, "\n\t", "\n\t"+alias+".")
}

func scanPendingRow(row rowScanner) (PendingRow, error) {
	var pending PendingRow
	err := row.Scan(
		&pending.OutboxID,
		&pending.AccountID,
		&pending.ConversationID,
		&pending.Kind,
		&pending.IdempotencyKey,
		&pending.PayloadHash,
		&pending.Operation,
		&pending.State,
		&pending.LocalMessageID,
		&pending.TransportRequestID,
		&pending.SendAgainOfOutboxID,
		&pending.ResultRemoteID,
		&pending.ErrorClass,
		&pending.ErrorCode,
		&pending.ErrorDetail,
		&pending.AttemptCount,
		&pending.LeaseOwner,
		&pending.LeaseToken,
		&pending.LeaseExpiresAtMS,
		&pending.TransportCalledAtMS,
		&pending.ScheduledForMS,
		&pending.NextAttemptAtMS,
		&pending.ExpectedTargetJSON,
		&pending.CreatedAtMS,
		&pending.UpdatedAtMS,
		&pending.Body,
		&pending.MediaFile,
		&pending.MediaMIME,
		&pending.Emoji,
	)
	return pending, err
}

func scanCarryableIntent(row rowScanner) (CarryableIntent, error) {
	var (
		intent                    CarryableIntent
		remoteConversationID      sql.NullString
		messageID                 sql.NullString
		body                      sql.NullString
		replyToRemoteID           sql.NullString
		replyParentState          sql.NullString
		replyParentResultRemoteID sql.NullString
		messageOccurredAtMS       sql.NullInt64
		blobHash                  sql.NullString
		blobSizeBytes             sql.NullInt64
		mime                      sql.NullString
		filename                  sql.NullString
	)
	err := row.Scan(
		&intent.OutboxID,
		&intent.AccountID,
		&intent.ConversationID,
		&intent.Kind,
		&intent.IdempotencyKey,
		&intent.PayloadHash,
		&intent.Operation,
		&intent.State,
		&intent.LocalMessageID,
		&intent.TransportRequestID,
		&intent.SendAgainOfOutboxID,
		&intent.ResultRemoteID,
		&intent.ErrorClass,
		&intent.ErrorCode,
		&intent.ErrorDetail,
		&intent.AttemptCount,
		&intent.LeaseOwner,
		&intent.LeaseToken,
		&intent.LeaseExpiresAtMS,
		&intent.TransportCalledAtMS,
		&intent.ScheduledForMS,
		&intent.NextAttemptAtMS,
		&intent.ExpectedTargetJSON,
		&intent.CreatedAtMS,
		&intent.UpdatedAtMS,
		&remoteConversationID,
		&messageID,
		&body,
		&replyToRemoteID,
		&replyParentState,
		&replyParentResultRemoteID,
		&messageOccurredAtMS,
		&blobHash,
		&blobSizeBytes,
		&mime,
		&filename,
	)
	if err != nil {
		return CarryableIntent{}, err
	}
	intent.RemoteConversationID = remoteConversationID.String
	intent.MessagePresent = messageID.Valid
	intent.Body = body.String
	if replyToRemoteID.Valid {
		intent.ReplyToRemoteID = &replyToRemoteID.String
	}
	if replyParentState.Valid {
		ps := OutboxState(replyParentState.String)
		intent.ReplyParentState = &ps
	}
	if replyParentResultRemoteID.Valid {
		intent.ReplyParentResultRemoteID = &replyParentResultRemoteID.String
	}
	intent.MessageOccurredAtMS = messageOccurredAtMS.Int64
	intent.BlobHash = blobHash.String
	intent.BlobSizeBytes = blobSizeBytes.Int64
	intent.MIME = mime.String
	intent.Filename = filename.String
	return intent, nil
}

func scanOutboxItem(row rowScanner) (OutboxItem, error) {
	var item OutboxItem
	err := row.Scan(
		&item.OutboxID,
		&item.AccountID,
		&item.ConversationID,
		&item.Kind,
		&item.IdempotencyKey,
		&item.PayloadHash,
		&item.Operation,
		&item.State,
		&item.LocalMessageID,
		&item.TransportRequestID,
		&item.SendAgainOfOutboxID,
		&item.ResultRemoteID,
		&item.ErrorClass,
		&item.ErrorCode,
		&item.ErrorDetail,
		&item.AttemptCount,
		&item.LeaseOwner,
		&item.LeaseToken,
		&item.LeaseExpiresAtMS,
		&item.TransportCalledAtMS,
		&item.ScheduledForMS,
		&item.NextAttemptAtMS,
		&item.ExpectedTargetJSON,
		&item.CreatedAtMS,
		&item.UpdatedAtMS,
	)
	return item, err
}

func expectedTargetKind(target *ExpectedTarget) ConversationKind {
	if target == nil {
		return ""
	}
	return target.Kind
}

func peerIDSetExactMatch(expected []string, current map[string]struct{}) bool {
	if len(expected) == 0 || len(current) == 0 {
		return false
	}
	want := make(map[string]struct{}, len(expected))
	for _, id := range expected {
		want[id] = struct{}{}
	}
	if len(want) != len(current) {
		return false
	}
	for id := range want {
		if _, ok := current[id]; !ok {
			return false
		}
	}
	return true
}

func validateNewOutboxItem(item NewOutboxItem) error {
	checks := []struct {
		name  string
		value string
	}{
		{name: "outbox ID", value: item.OutboxID},
		{name: "account ID", value: item.AccountID},
		{name: "conversation ID", value: item.ConversationID},
		{name: "idempotency key", value: item.IdempotencyKey},
		{name: "payload hash", value: item.PayloadHash},
		{name: "operation", value: item.Operation},
		{name: "transport request ID", value: item.TransportRequestID},
	}
	for _, check := range checks {
		if strings.TrimSpace(check.value) == "" {
			return fmt.Errorf("%s is empty", check.name)
		}
	}
	if item.SendAgainOfOutboxID != "" && strings.TrimSpace(item.SendAgainOfOutboxID) == "" {
		return fmt.Errorf("send again predecessor outbox ID is empty")
	}
	switch item.Kind {
	case OutboxKindText, OutboxKindMedia, OutboxKindReaction, OutboxKindRead:
	default:
		return fmt.Errorf("kind %q is invalid", item.Kind)
	}
	if item.ScheduledForMS < 0 {
		return fmt.Errorf("scheduled time is negative")
	}
	if !item.ScheduledFor.IsZero() && item.ScheduledForMS != 0 {
		return fmt.Errorf("ScheduledFor and ScheduledForMS are both set")
	}
	return nil
}

func scheduledForMilliseconds(item NewOutboxItem, nowMS int64) (int64, error) {
	scheduledForMS := item.ScheduledForMS
	if !item.ScheduledFor.IsZero() {
		scheduledForMS = item.ScheduledFor.UnixMilli()
	}
	if scheduledForMS == 0 {
		scheduledForMS = nowMS
	}
	if scheduledForMS <= 0 {
		return 0, fmt.Errorf("scheduled Unix time is not positive")
	}
	return scheduledForMS, nil
}

func nullableOutboxText(value string) any {
	if value == "" {
		return nil
	}
	return value
}

// sameSendAgainLink compares a stored nullable link against an incoming
// command's link, where the empty string means "no link" (stored as NULL).
func sameSendAgainLink(stored *string, incoming string) bool {
	if stored == nil {
		return incoming == ""
	}
	return *stored == incoming
}

func newOutboxLeaseToken() (string, error) {
	var token [16]byte
	if _, err := rand.Read(token[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(token[:]), nil
}

func (r *OutboxRepository) nowMS(operation string) (int64, error) {
	nowMS := r.now().UnixMilli()
	if nowMS <= 0 {
		return 0, fmt.Errorf("%s: current Unix time is not positive", operation)
	}
	return nowMS, nil
}

func (r *OutboxRepository) requireLeaseMutation(
	ctx context.Context,
	operation, outboxID string,
	result sql.Result,
) error {
	return r.requireLeaseMutationWithQueryer(ctx, r.store.db, operation, outboxID, result)
}

func (r *OutboxRepository) requireStateMutation(
	ctx context.Context,
	operation, outboxID string,
	result sql.Result,
) error {
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("%s outbox item %q: read rows affected: %w", operation, outboxID, err)
	}
	if affected == 1 {
		return nil
	}
	if affected != 0 {
		return fmt.Errorf("%s outbox item %q: affected %d rows, want 1", operation, outboxID, affected)
	}
	var exists bool
	if err := r.store.db.QueryRowContext(ctx, `
		SELECT EXISTS (SELECT 1 FROM outbox WHERE outbox_id = ?)
	`, outboxID).Scan(&exists); err != nil {
		return fmt.Errorf("%s outbox item %q: inspect state: %w", operation, outboxID, err)
	}
	if !exists {
		return notFound("outbox item", outboxID)
	}
	return fmt.Errorf("%s outbox item %q: %w", operation, outboxID, ErrInvalidOutboxState)
}

type outboxQueryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func (r *OutboxRepository) requireLeaseMutationWithQueryer(
	ctx context.Context,
	queryer outboxQueryer,
	operation, outboxID string,
	result sql.Result,
) error {
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("%s outbox item %q: read rows affected: %w", operation, outboxID, err)
	}
	if affected == 1 {
		return nil
	}
	if affected != 0 {
		return fmt.Errorf("%s outbox item %q: affected %d rows, want 1", operation, outboxID, affected)
	}
	var exists bool
	if err := queryer.QueryRowContext(ctx, `
		SELECT EXISTS (SELECT 1 FROM outbox WHERE outbox_id = ?)
	`, outboxID).Scan(&exists); err != nil {
		return fmt.Errorf("%s outbox item %q: inspect lost lease: %w", operation, outboxID, err)
	}
	if !exists {
		return notFound("outbox item", outboxID)
	}
	return fmt.Errorf("%s outbox item %q: %w", operation, outboxID, ErrLeaseLost)
}
