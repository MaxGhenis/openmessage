package v2wire

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/rs/zerolog"

	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/messaging"
	"github.com/maxghenis/openmessage/internal/storage/blob"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
	"github.com/maxghenis/openmessage/internal/v2keys"
)

const (
	projectorInitialBatchLimit = 128
	projectorFallbackInterval  = 5 * time.Second
	projectorReplayWindow      = 24 * time.Hour
)

// projectorMaxDeferredPerScan bounds how many deferred unverifiable-target
// confirmations are retried on a single scan, rotating round-robin across scans
// without evicting recoverable rows within projectorReplayWindow.
var projectorMaxDeferredPerScan = 64

// EventPublisher is the cycle-free subset of web.EventBroker used by the
// projector. internal/web imports v2wire for its handlers, so v2wire cannot
// import web solely to name the concrete broker.
type EventPublisher interface {
	PublishMessages(conversationID string)
	PublishConversations()
}

// Projector makes confirmed v2 sends visible to the still-legacy-reading UI.
// Blobs is retained in the wiring shape because v2blob references are owned by
// that store, though projection itself needs only the attachment hash metadata.
type Projector struct {
	V2Store *sqlite.Store
	Outbox  *sqlite.OutboxRepository
	Legacy  *db.Store
	Blobs   *blob.BlobStore
	Events  EventPublisher
	Service *messaging.MessageService
	Logger  zerolog.Logger
	Now     func() time.Time
}

type projectorCursor struct {
	updatedAtMS   int64
	processedRows map[projectorRowKey]struct{}
	deferred      map[string]sqlite.PendingRow
	deferredOrder []string
}

type projectorRowKey struct {
	updatedAtMS int64
	outboxID    string
}

func newProjectorCursor(updatedAtMS int64) projectorCursor {
	return projectorCursor{
		updatedAtMS:   updatedAtMS,
		processedRows: make(map[projectorRowKey]struct{}),
	}
}

func (p *Projector) now() time.Time {
	if p != nil && p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

// Run scans immediately, then wakes on service state transitions with a
// five-second fallback. Projection errors are retried because the legacy
// upsert is idempotent; a single malformed or temporarily blocked row must not
// permanently stop visibility for later confirmations.
func (p *Projector) Run(ctx context.Context) error {
	if p == nil {
		return errors.New("run v2 projector: projector is nil")
	}
	if ctx == nil {
		return errors.New("run v2 projector: context is nil")
	}
	if p.V2Store == nil {
		return errors.New("run v2 projector: v2 store is nil")
	}
	if p.Outbox == nil {
		return errors.New("run v2 projector: outbox repository is nil")
	}
	if p.Legacy == nil {
		return errors.New("run v2 projector: legacy store is nil")
	}
	if p.Service == nil {
		return errors.New("run v2 projector: message service is nil")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	cursor := newProjectorCursor(p.now().Add(-projectorReplayWindow).UnixMilli())
	startup := newStartupRepairState()
	startupRepairErr := p.stepStartupRepair(ctx, &startup, &cursor)
	if onStartupRepairAttempt != nil {
		onStartupRepairAttempt(startupRepairErr)
	}
	if startupRepairErr != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		p.Logger.Warn().Err(startupRepairErr).Msg("V2 legacy bare projection startup repair had errors")
	}
	ticker := time.NewTicker(projectorFallbackInterval)
	defer ticker.Stop()

	for {
		// Capture the broadcast channel before scanning so a change concurrent
		// with the query remains observable after the scan finishes.
		changes := p.Service.Changes()
		if startup.hasPending() {
			if err := p.stepStartupRepair(ctx, &startup, &cursor); err != nil {
				if ctxErr := ctx.Err(); ctxErr != nil {
					return ctxErr
				}
				p.Logger.Warn().Err(err).Msg("V2 legacy bare projection startup repair retry had errors")
			}
		}
		if err := p.projectConfirmedSince(ctx, &cursor); err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			p.Logger.Error().Err(err).Msg("V2 legacy visibility projection failed")
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-changes:
		case <-ticker.C:
		}
	}
}

var (
	errProjectionTargetUnverifiable  = errors.New("projection target roster temporarily unavailable")
	onStartupRepairAttempt           func(err error)
	onStartupRepairListScan          func()
	afterResolveLegacyConversationID func(v2ConvID, legacyConvID string)
	beforeProjectLegacyWrite         func(outboxID, legacyConvID string)
)

func (p *Projector) legacyConversationGuardForRow(
	row sqlite.PendingRow,
) (string, func(participants string, isGroup bool, sourcePlatform string) (allow bool, retryable bool), bool, error) {
	if row.ExpectedTargetJSON != nil {
		expected, err := sqlite.ParseExpectedTarget(row.ExpectedTargetJSON)
		if err != nil {
			return "", nil, false, err
		}
		// A target without peers can't show that the legacy chat is the same
		// one, now or later, so its row is treated like one with no target.
		if expected != nil && len(expected.PeerKeys) > 0 && row.AccountID == googleAccountID {
			status, cerr := checkLegacyAgainstExpectedTarget(p.Legacy, p.V2Store, expected)
			if cerr != nil {
				return "", nil, false, cerr
			}
			switch status {
			case googleRosterMatch:
				guard, gerr := p.buildLegacyExpectedTargetGuard(expected)
				if gerr != nil {
					return "", nil, false, gerr
				}
				return expected.RemoteConversationID, guard, true, nil
			case googleRosterMismatch:
				return "", nil, false, nil
			default:
				if row.ConversationID != expected.RemoteConversationID {
					return "", nil, false, fmt.Errorf("conversation %q: %w", row.ConversationID, errProjectionTargetUnverifiable)
				}
				// The older store may never have an address for the person. A chat
				// with the same ID in both stores is then found by that ID.
			}
		}
	}
	convID, ok, err := p.legacyConversationID(row.ConversationID)
	if err != nil || !ok {
		return "", nil, ok, err
	}
	if afterResolveLegacyConversationID != nil {
		afterResolveLegacyConversationID(row.ConversationID, convID)
	}
	if p.Legacy != nil && (row.AccountID == googleAccountID || row.AccountID == whatsappAccountID || row.AccountID == signalAccountID) {
		accountID := row.AccountID
		platformGuard := func(_ string, _ bool, sourcePlatform string) (bool, bool) {
			routedAcct, rok := accountForLegacyConversationMeta(convID, sourcePlatform)
			return rok && routedAcct == accountID, false
		}
		if legacyConv, lerr := p.Legacy.GetConversation(convID); lerr == nil {
			if routedAcct, rok := accountForLegacyConversationMeta(convID, legacyConv.SourcePlatform); !rok || routedAcct != row.AccountID {
				return "", nil, false, nil
			}
			return convID, platformGuard, true, nil
		} else if errors.Is(lerr, sql.ErrNoRows) {
			if convID != row.ConversationID {
				// Projection selected a different legacy conversation ID that
				// disappeared before the guard lookup (e.g. concurrent alias
				// consolidation): treat as retryable instead of dropping the
				// transactional existence and platform guard.
				return "", nil, false, fmt.Errorf("conversation %q: %w", row.ConversationID, errProjectionTargetUnverifiable)
			}
		} else {
			return "", nil, false, lerr
		}
	}
	return convID, nil, true, nil
}

func (p *Projector) buildLegacyExpectedTargetGuard(
	expected *sqlite.ExpectedTarget,
) (func(participants string, isGroup bool, sourcePlatform string) (allow bool, retryable bool), error) {
	selfKeys := map[string]struct{}{}
	if p.V2Store != nil {
		v2Self, err := p.V2Store.ListSelfIdentities(googleAccountID)
		if err != nil {
			return nil, err
		}
		for _, id := range v2Self {
			selfKeys[googleIdentityCanonicalKey(googleAccountID, id.Kind, id.CanonicalValue)] = struct{}{}
		}
	}
	for _, k := range expected.SelfKeys {
		selfKeys[k] = struct{}{}
	}
	return func(participants string, isGroup bool, sourcePlatform string) (bool, bool) {
		if routedAcct, ok := accountForLegacyConversationMeta(expected.RemoteConversationID, sourcePlatform); !ok || routedAcct != googleAccountID {
			return false, false
		}
		if isGroup != (expected.Kind == sqlite.ConversationKindGroup) {
			return false, false
		}
		txSelfKeys := mergeLegacySelfKeysFromJSON(selfKeys, participants)
		txWant := filterOutKeyMap(expected.PeerKeys, txSelfKeys)
		if len(txWant) == 0 {
			return false, true
		}
		legacyPeerKeys, parseState := parseLegacyGooglePeerKeys(googleAccountID, participants, txSelfKeys)
		switch compareLegacyPeerKeys(legacyPeerKeys, parseState, txWant) {
		case googleRosterMatch:
			return true, false
		case googleRosterMismatch:
			return false, false
		default:
			// googleRosterUnavailable or googleRosterIncomplete: defer and retry.
			return false, true
		}
	}, nil
}

func (p *Projector) legacyConversationIDForRow(row sqlite.PendingRow) (string, bool, error) {
	convID, _, ok, err := p.legacyConversationGuardForRow(row)
	return convID, ok, err
}

func (p *Projector) legacyConversationID(v2ConversationID string) (string, bool, error) {
	if p == nil || p.V2Store == nil || p.Legacy == nil {
		return v2ConversationID, true, nil
	}
	conv, err := p.V2Store.GetConversation(v2ConversationID)
	if errors.Is(err, sqlite.ErrNotFound) {
		return v2ConversationID, true, nil
	}
	if err != nil {
		return "", false, err
	}
	if conv.AccountID == googleAccountID && conv.ConversationID != conv.RemoteConversationID {
		// Derived/adopted Google confirmations without a persisted
		// ExpectedTarget snapshot (for example historical pre-0014 rows) lack
		// immutable original-recipient evidence: both stores may have moved to
		// a replacement thread since confirmation. Never project solely because
		// the two current rosters agree.
		return "", false, nil
	}
	isDerivedAdopted := conv.ConversationID != conv.RemoteConversationID &&
		conv.ConversationID == v2keys.DeriveID("conversation", conv.AccountID, conv.RemoteConversationID)
	resolved, err := resolveLegacyConversationID(p.Legacy, conv)
	if err != nil {
		return "", false, err
	}
	if resolved != "" {
		if isDerivedAdopted && resolved == conv.ConversationID {
			// A shadowing legacy conversation literally keyed by this derived v2
			// hash was introduced after adoption: refuse ambiguous projection.
			return "", false, nil
		}
		return resolved, true, nil
	}
	if isDerivedAdopted {
		// Adopted/migrated non-Google v2 conversation whose original legacy
		// conversation is absent: if MergeConversationIDs recorded a verified
		// consolidation target that exists in legacy, project into that target;
		// otherwise defer retryably so temporary absence never drops visibility
		// or writes an orphan under the opaque v2 hash.
		mergedTarget, merr := p.Legacy.ResolveMergedConversationID(conv.RemoteConversationID)
		if merr != nil {
			return "", false, merr
		}
		if mergedTarget != "" {
			if mergedTarget == conv.ConversationID {
				return "", false, nil
			}
			return mergedTarget, true, nil
		}
		return "", false, fmt.Errorf("conversation %q: %w", v2ConversationID, errProjectionTargetUnverifiable)
	}
	return v2ConversationID, true, nil
}

type startupRepairState struct {
	needsInitialScan bool
	pending          map[string]db.Message
	order            []string
}

func newStartupRepairState() startupRepairState {
	return startupRepairState{needsInitialScan: true}
}

func (s *startupRepairState) hasPending() bool {
	return s.needsInitialScan || len(s.order) > 0
}

func (s *startupRepairState) enqueue(bare db.Message) {
	if s.pending == nil {
		s.pending = make(map[string]db.Message)
	}
	if _, exists := s.pending[bare.MessageID]; !exists {
		s.order = append(s.order, bare.MessageID)
	}
	s.pending[bare.MessageID] = bare
}

// RepairLegacyBareProjections scans legacy pending un-prefixed Google SMS/RCS
// messages and reconciles any that correspond to confirmed V2 outbox entries,
// even when older than the 24-hour projector replay window.
func (p *Projector) RepairLegacyBareProjections(ctx context.Context) error {
	state := newStartupRepairState()
	return p.stepStartupRepair(ctx, &state, nil)
}

func (p *Projector) stepStartupRepair(
	ctx context.Context,
	state *startupRepairState,
	cursor *projectorCursor,
) error {
	if p == nil || p.Legacy == nil || p.Outbox == nil || p.V2Store == nil || state == nil {
		return nil
	}
	if !state.hasPending() {
		return nil
	}
	repository, err := sqlite.NewMessageRepository(p.V2Store, time.Now)
	if err != nil {
		return fmt.Errorf("repair bare v2 projections: create message repository: %w", err)
	}

	if state.needsInitialScan {
		if onStartupRepairListScan != nil {
			onStartupRepairListScan()
		}
		bareRows, err := p.Legacy.ListPendingGoogleBarePlaceholders()
		if err != nil {
			return fmt.Errorf("repair bare v2 projections: list candidates: %w", err)
		}
		var repairErr error
		for _, bare := range bareRows {
			if err := ctx.Err(); err != nil {
				return err
			}
			repairedRow, err := p.repairBareCandidate(ctx, repository, bare)
			if err != nil {
				repairErr = errors.Join(repairErr, err)
				state.enqueue(bare)
				continue
			}
			if repairedRow != nil && cursor != nil {
				delete(cursor.deferred, repairedRow.OutboxID)
				cursor.markProcessed(*repairedRow)
			}
		}
		state.needsInitialScan = false
		return repairErr
	}

	budget := max(projectorMaxDeferredPerScan, 1)
	remaining := len(state.order)
	retried := 0
	var repairErr error
	for remaining > 0 && retried < budget {
		if err := ctx.Err(); err != nil {
			return err
		}
		id := state.order[0]
		state.order[0] = ""
		state.order = state.order[1:]
		remaining--
		bare, ok := state.pending[id]
		if !ok {
			continue
		}
		retried++
		curBare, err := p.Legacy.GetMessageByID(bare.MessageID)
		if err != nil {
			repairErr = errors.Join(repairErr, err)
			state.order = append(state.order, id)
			continue
		}
		if curBare == nil {
			delete(state.pending, id)
			continue
		}
		repairedRow, err := p.repairBareCandidate(ctx, repository, bare)
		if err != nil {
			repairErr = errors.Join(repairErr, err)
			state.order = append(state.order, id)
			continue
		}
		delete(state.pending, id)
		if repairedRow != nil && cursor != nil {
			delete(cursor.deferred, repairedRow.OutboxID)
			cursor.markProcessed(*repairedRow)
		}
	}
	if len(state.order) == 0 {
		state.order = nil
	}
	return repairErr
}

func (p *Projector) repairBareCandidate(
	ctx context.Context,
	repository *sqlite.MessageRepository,
	bare db.Message,
) (*sqlite.PendingRow, error) {
	row, err := p.Outbox.FindPendingRowByTransportRequestID(ctx, googleAccountID, bare.MessageID)
	if errors.Is(err, sqlite.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if row.State != sqlite.OutboxConfirmed {
		return nil, nil
	}
	targetConvID, ok, err := p.legacyConversationIDForRow(row)
	if err != nil {
		return nil, err
	}
	if !ok || targetConvID != bare.ConversationID {
		return nil, nil
	}
	if row.Kind != sqlite.OutboxKindText && row.Kind != sqlite.OutboxKindMedia {
		return nil, nil
	}
	if err := p.projectMessageRow(ctx, repository, row); err != nil {
		return nil, err
	}
	return &row, nil
}

func (p *Projector) projectConfirmedSince(ctx context.Context, cursor *projectorCursor) error {
	if cursor == nil {
		return errors.New("project confirmed sends: cursor is nil")
	}
	rows, err := p.listConfirmedIncludingCursorTies(ctx, cursor)
	if err != nil {
		return err
	}
	repository, err := sqlite.NewMessageRepository(p.V2Store, time.Now)
	if err != nil {
		return fmt.Errorf("project confirmed sends: create message repository: %w", err)
	}
	maxSeenMS := cursor.updatedAtMS
	var (
		batchErr         error
		earliestFailedMS int64
		hasFailure       bool
	)
	// Reconcile any newly scanned updates (for example, Google echo enrichment
	// updating result_remote_id and updated_at_ms) into cursor.deferred BEFORE
	// retrying so stale pre-enrichment copies can never replay or revert newer
	// placeholder timestamps.
	if len(cursor.deferred) > 0 {
		for _, row := range rows {
			existing, inDeferred := cursor.deferred[row.OutboxID]
			if !inDeferred {
				continue
			}
			if row.State != sqlite.OutboxConfirmed {
				delete(cursor.deferred, row.OutboxID)
				continue
			}
			if row.UpdatedAtMS >= existing.UpdatedAtMS {
				cursor.deferred[row.OutboxID] = row
			}
		}
	}
	// Retry previously deferred unverifiable-target confirmations round-robin
	// with a per-scan budget, independently of the main scan watermark, so an
	// unresolved roster or temporarily absent legacy thread never pins later
	// confirmations, never republishes healthy rows, and never drops recoverable
	// work within projectorReplayWindow.
	if len(cursor.deferredOrder) > 0 {
		budget := max(projectorMaxDeferredPerScan, 1)
		nowMS := p.now().UnixMilli()
		remaining := len(cursor.deferredOrder)
		retried := 0
		for remaining > 0 && retried < budget {
			id := cursor.deferredOrder[0]
			cursor.deferredOrder[0] = ""
			cursor.deferredOrder = cursor.deferredOrder[1:]
			remaining--
			row, ok := cursor.deferred[id]
			if !ok {
				continue
			}
			if row.UpdatedAtMS > 0 && nowMS-row.UpdatedAtMS > projectorReplayWindow.Milliseconds() {
				delete(cursor.deferred, id)
				continue
			}
			retried++
			fresh, err := p.Outbox.FindPendingRowByTransportRequestID(ctx, row.AccountID, row.TransportRequestID)
			if errors.Is(err, sqlite.ErrNotFound) {
				delete(cursor.deferred, id)
				continue
			}
			if err != nil {
				batchErr = errors.Join(batchErr, err)
				cursor.deferredOrder = append(cursor.deferredOrder, id)
				continue
			}
			if fresh.State != sqlite.OutboxConfirmed {
				delete(cursor.deferred, id)
				continue
			}
			if fresh.UpdatedAtMS >= row.UpdatedAtMS {
				row = fresh
				cursor.deferred[id] = fresh
			}
			if err := p.projectMessageRow(ctx, repository, row); err != nil {
				batchErr = errors.Join(batchErr, err)
				cursor.deferredOrder = append(cursor.deferredOrder, id)
				continue
			}
			delete(cursor.deferred, id)
			cursor.markProcessed(row)
		}
		if len(cursor.deferredOrder) == 0 {
			cursor.deferredOrder = nil
		}
	}
	for _, row := range rows {
		if row.UpdatedAtMS > maxSeenMS {
			maxSeenMS = row.UpdatedAtMS
		}
		if cursor.alreadyProcessed(row) {
			continue
		}
		// Any outbox row still pending in cursor.deferred was already refreshed
		// above; keep it under the bounded round-robin deferred queue rather
		// than projecting or retrying it a second time in the same scan.
		if _, inDeferred := cursor.deferred[row.OutboxID]; inDeferred {
			cursor.markProcessed(row)
			continue
		}
		if row.State != sqlite.OutboxConfirmed {
			// ListConfirmedSince is authoritative, but keep the write-side fence
			// explicit: no queued/uncertain/rejected intent may reach legacy.
			cursor.markProcessed(row)
			continue
		}
		switch row.Kind {
		case sqlite.OutboxKindText, sqlite.OutboxKindMedia:
			if err := p.projectMessageRow(ctx, repository, row); err != nil {
				batchErr = errors.Join(batchErr, err)
				if errors.Is(err, errProjectionTargetUnverifiable) {
					cursor.deferRow(row)
					cursor.markProcessed(row)
					continue
				}
				if !hasFailure || row.UpdatedAtMS < earliestFailedMS {
					earliestFailedMS = row.UpdatedAtMS
					hasFailure = true
				}
				continue
			}
		default:
			// Reactions and outbound read receipts deliberately stay outside the
			// Wave-3 visibility bridge.
		}
		cursor.markProcessed(row)
	}
	if hasFailure {
		// Keep the inclusive query watermark at the oldest failed row so it is
		// retried. Successfully projected later rows remain in processedRows and
		// therefore do not republish on every fallback scan.
		cursor.advanceTo(earliestFailedMS)
	} else {
		cursor.advanceTo(maxSeenMS)
	}
	return batchErr
}

// listConfirmedIncludingCursorTies turns the storage API's strict millisecond
// watermark into a lossless in-memory cursor. It queries from one millisecond
// before the cursor and remembers processed outbox IDs at and after that
// timestamp (later IDs are retained while an earlier malformed row is retried).
// If the result fills the limit, it doubles and requeries before processing;
// this prevents a batch boundary from hiding rows that share updated_at_ms. A
// later row at that same millisecond is picked up by the next inclusive scan.
func (p *Projector) listConfirmedIncludingCursorTies(
	ctx context.Context,
	cursor *projectorCursor,
) ([]sqlite.PendingRow, error) {
	sinceMS := cursor.updatedAtMS
	if sinceMS > 0 {
		sinceMS--
	}
	limit := projectorInitialBatchLimit
	for {
		rows, err := p.Outbox.ListConfirmedSince(ctx, sinceMS, limit)
		if err != nil {
			return nil, fmt.Errorf("project confirmed sends: list outbox: %w", err)
		}
		if len(rows) < limit {
			return rows, nil
		}
		maxInt := int(^uint(0) >> 1)
		if limit > maxInt/2 {
			return nil, errors.New("project confirmed sends: result exceeds addressable batch size")
		}
		limit *= 2
	}
}

func (p *Projector) projectMessageRow(
	ctx context.Context,
	repository *sqlite.MessageRepository,
	row sqlite.PendingRow,
) error {
	if row.LocalMessageID == nil || strings.TrimSpace(*row.LocalMessageID) == "" {
		return fmt.Errorf("project confirmed outbox item %q: local message id is missing", row.OutboxID)
	}
	message, err := repository.GetMessage(ctx, *row.LocalMessageID)
	if err != nil {
		return fmt.Errorf("project confirmed outbox item %q: load v2 message: %w", row.OutboxID, err)
	}
	if message.AccountID != row.AccountID || message.ConversationID != row.ConversationID {
		return fmt.Errorf(
			"project confirmed outbox item %q: v2 message belongs to account %q conversation %q",
			row.OutboxID,
			message.AccountID,
			message.ConversationID,
		)
	}
	if message.State == sqlite.MessageStateDeleted {
		// Never resurrect a revoked/deleted v2 message into legacy on replay.
		return nil
	}

	legacyConvID, legacyGuard, ok, err := p.legacyConversationGuardForRow(row)
	if err != nil {
		return fmt.Errorf("project confirmed outbox item %q: resolve legacy conversation: %w", row.OutboxID, err)
	}
	if !ok {
		return nil
	}
	legacyMessage, err := legacyProjection(row, message, legacyConvID)
	if err != nil {
		return err
	}
	legacyMessage.ReplyToID = p.resolveLegacyReplyID(ctx, repository, row, legacyConvID, message.ReplyToRemoteID)
	if row.AccountID == whatsappAccountID && message.ReplyToRemoteID != nil {
		legacyMessage.ReplyQuoteStanzaID = strings.TrimPrefix(strings.TrimSpace(*message.ReplyToRemoteID), "whatsapp:")
	}
	if row.Kind == sqlite.OutboxKindMedia {
		attachment, err := p.Outbox.GetOutboxAttachment(ctx, row.OutboxID)
		if err != nil {
			return fmt.Errorf("project confirmed media outbox item %q: load attachment: %w", row.OutboxID, err)
		}
		legacyMessage.MediaID = "v2blob:" + attachment.BlobHash
		legacyMessage.MimeType = attachment.MIME
	}

	if beforeProjectLegacyWrite != nil {
		beforeProjectLegacyWrite(row.OutboxID, legacyConvID)
	}
	if row.AccountID == googleAccountID && legacyMessage.Status == "OUTGOING_SENDING" {
		remoteID := ""
		if row.ResultRemoteID != nil {
			remoteID = strings.TrimSpace(*row.ResultRemoteID)
		}
		res, err := p.Legacy.ProjectGoogleV2OutgoingMessageWithGuard(legacyMessage, row.TransportRequestID, remoteID, legacyGuard)
		if errors.Is(err, db.ErrLegacyConversationUnavailable) {
			return fmt.Errorf("project confirmed outbox item %q: %w", row.OutboxID, errProjectionTargetUnverifiable)
		}
		if err != nil {
			return fmt.Errorf("project confirmed outbox item %q into legacy store: %w", row.OutboxID, err)
		}
		if !res.NotifyEvents {
			return nil
		}
	} else {
		storedConvID, wrote, err := p.Legacy.RecordConfirmedSendPreservingConversationWithGuard(legacyMessage, legacyGuard)
		if errors.Is(err, db.ErrLegacyConversationUnavailable) {
			return fmt.Errorf("project confirmed outbox item %q: %w", row.OutboxID, errProjectionTargetUnverifiable)
		}
		if err != nil {
			return fmt.Errorf("project confirmed outbox item %q into legacy store: %w", row.OutboxID, err)
		}
		if !wrote {
			return nil
		}
		legacyMessage.ConversationID = storedConvID
	}
	if p.Events != nil {
		p.Events.PublishMessages(legacyMessage.ConversationID)
		p.Events.PublishConversations()
	}
	return nil
}

func legacyProjection(row sqlite.PendingRow, message sqlite.Message, legacyConvID string) (*db.Message, error) {
	resultRemoteID := ""
	if row.ResultRemoteID != nil {
		resultRemoteID = strings.TrimSpace(*row.ResultRemoteID)
	}
	projected := &db.Message{
		ConversationID: legacyConvID,
		Body:           message.Body,
		TimestampMS:    row.UpdatedAtMS,
		IsFromMe:       true,
		Edited:         message.State == sqlite.MessageStateEdited,
		ReplyToID:      legacyReplyID(row.AccountID, message.ReplyToRemoteID),
	}
	switch row.AccountID {
	case googleAccountID:
		projected.MessageID = db.GoogleV2PlaceholderID(row.TransportRequestID)
		projected.Status = "OUTGOING_SENDING"
	case whatsappAccountID:
		if resultRemoteID == "" {
			return nil, fmt.Errorf("project confirmed outbox item %q: WhatsApp remote id is missing", row.OutboxID)
		}
		projected.MessageID = "whatsapp:" + resultRemoteID
		projected.Status = "sent"
		projected.SourcePlatform = "whatsapp"
		projected.SourceID = resultRemoteID
	case signalAccountID:
		if resultRemoteID == "" {
			return nil, fmt.Errorf("project confirmed outbox item %q: Signal remote id is missing", row.OutboxID)
		}
		projected.MessageID = "signal:" + resultRemoteID
		projected.Status = "sent"
		projected.SourcePlatform = "signal"
		projected.SourceID = resultRemoteID
	default:
		return nil, fmt.Errorf(
			"project confirmed outbox item %q: account %q is not projectable",
			row.OutboxID,
			row.AccountID,
		)
	}
	return projected, nil
}

func (p *Projector) resolveLegacyReplyID(
	ctx context.Context,
	repository *sqlite.MessageRepository,
	row sqlite.PendingRow,
	legacyConvID string,
	replyToRemoteID *string,
) string {
	fallback := legacyReplyID(row.AccountID, replyToRemoteID)
	if fallback == "" || p == nil || p.Legacy == nil || replyToRemoteID == nil {
		return fallback
	}
	remoteID := strings.TrimSpace(*replyToRemoteID)
	switch row.AccountID {
	case whatsappAccountID, signalAccountID:
		// Normalize any platform prefix before source_id lookup and fallback
		// validation so mirrored prefixed Signal IDs ("signal:<ts>") match
		// their bare source_id ("<ts>").
		bareRemoteID := remoteID
		if row.AccountID == whatsappAccountID {
			bareRemoteID = strings.TrimPrefix(remoteID, "whatsapp:")
		} else {
			bareRemoteID = strings.TrimPrefix(remoteID, "signal:")
		}
		// Prefer the exact stored source_id first, then check both the bare
		// and platform-prefixed forms so ingested bare WhatsApp stanza IDs
		// ("wa-r5-explicit-source") still match migrated prefixed source IDs
		// ("whatsapp:wa-r5-explicit-source").
		for _, candidate := range []string{remoteID, bareRemoteID, fallback} {
			if candidate == "" {
				continue
			}
			if existingID, err := p.Legacy.GetMessageIDByConversationSourceID(legacyConvID, candidate); err == nil && existingID != "" {
				return existingID
			}
		}
		if msg, err := p.Legacy.GetMessageByID(fallback); err == nil && msg != nil && msg.ConversationID == legacyConvID {
			storedSource := strings.TrimSpace(msg.SourceID)
			if storedSource == "" || storedSource == bareRemoteID || storedSource == remoteID || storedSource == fallback {
				return fallback
			}
			return ""
		}
		return fallback
	case googleAccountID:
		if msg, err := p.Legacy.GetMessageByID(remoteID); err == nil && msg != nil && msg.ConversationID == legacyConvID {
			return remoteID
		}
		tmpV2ID := db.GoogleV2PlaceholderID(remoteID)
		if echoedID, err := p.Legacy.GetEchoedMessageIDForTmp(tmpV2ID); err == nil && echoedID != "" {
			if msg, merr := p.Legacy.GetMessageByID(echoedID); merr == nil && msg != nil && msg.ConversationID == legacyConvID {
				return echoedID
			}
		}
		if p.Outbox != nil {
			if parentRow, err := p.Outbox.FindPendingRowByTransportRequestID(ctx, googleAccountID, remoteID); err == nil && parentRow.ConversationID == row.ConversationID {
				if parentRow.ResultRemoteID != nil {
					if permID := strings.TrimSpace(*parentRow.ResultRemoteID); permID != "" && permID != remoteID {
						if msg, merr := p.Legacy.GetMessageByID(permID); merr == nil && msg != nil && msg.ConversationID == legacyConvID {
							return permID
						}
					}
				}
				if repository != nil && parentRow.LocalMessageID != nil && strings.TrimSpace(*parentRow.LocalMessageID) != "" {
					if parentMsg, merr := repository.GetMessage(ctx, *parentRow.LocalMessageID); merr == nil {
						if permID := strings.TrimSpace(parentMsg.RemoteMessageID); permID != "" && permID != remoteID {
							if msg, lerr := p.Legacy.GetMessageByID(permID); lerr == nil && msg != nil && msg.ConversationID == legacyConvID {
								return permID
							}
						}
					}
				}
				if msg, merr := p.Legacy.GetMessageByID(tmpV2ID); merr == nil && msg != nil && msg.ConversationID == legacyConvID {
					return tmpV2ID
				}
				if parentRow.ResultRemoteID != nil {
					if permID := strings.TrimSpace(*parentRow.ResultRemoteID); permID != "" && permID != remoteID {
						return permID
					}
				}
				return tmpV2ID
			}
			// If v2 reconciled the parent to its permanent result_remote_id BEFORE
			// the reply was submitted while legacy still holds tmp_v2_<requestID>,
			// resolve result_remote_id back to the parent's original request ID so
			// the projected reply links to the still-visible legacy placeholder.
			if parentByResult, err := p.Outbox.FindByResultRemoteID(ctx, googleAccountID, row.ConversationID, remoteID); err == nil {
				parentTmpID := db.GoogleV2PlaceholderID(parentByResult.TransportRequestID)
				if echoedID, eerr := p.Legacy.GetEchoedMessageIDForTmp(parentTmpID); eerr == nil && echoedID != "" {
					if msg, merr := p.Legacy.GetMessageByID(echoedID); merr == nil && msg != nil && msg.ConversationID == legacyConvID {
						return echoedID
					}
				}
				if msg, merr := p.Legacy.GetMessageByID(parentTmpID); merr == nil && msg != nil && msg.ConversationID == legacyConvID {
					return parentTmpID
				}
			}
		}
		if msg, err := p.Legacy.GetMessageByID(tmpV2ID); err == nil && msg != nil && msg.ConversationID == legacyConvID {
			return tmpV2ID
		}
		if echoedID, err := p.Legacy.GetEchoedMessageIDForTmp(tmpV2ID); err == nil && echoedID != "" {
			return echoedID
		}
		return fallback
	default:
		return fallback
	}
}

func legacyReplyID(accountID string, replyToRemoteID *string) string {
	if replyToRemoteID == nil {
		return ""
	}
	remoteID := strings.TrimSpace(*replyToRemoteID)
	if remoteID == "" {
		return ""
	}
	switch accountID {
	case whatsappAccountID:
		if !strings.HasPrefix(remoteID, "whatsapp:") {
			return "whatsapp:" + remoteID
		}
	case signalAccountID:
		if !strings.HasPrefix(remoteID, "signal:") {
			return "signal:" + remoteID
		}
	}
	return remoteID
}

func (c *projectorCursor) alreadyProcessed(row sqlite.PendingRow) bool {
	if row.UpdatedAtMS < c.updatedAtMS {
		return true
	}
	_, ok := c.processedRows[projectorRowKey{
		updatedAtMS: row.UpdatedAtMS,
		outboxID:    row.OutboxID,
	}]
	return ok
}

func (c *projectorCursor) markProcessed(row sqlite.PendingRow) {
	if row.UpdatedAtMS < c.updatedAtMS {
		return
	}
	if c.processedRows == nil {
		c.processedRows = make(map[projectorRowKey]struct{})
	}
	c.processedRows[projectorRowKey{
		updatedAtMS: row.UpdatedAtMS,
		outboxID:    row.OutboxID,
	}] = struct{}{}
}

func (c *projectorCursor) advanceTo(updatedAtMS int64) {
	if updatedAtMS < c.updatedAtMS {
		return
	}
	c.updatedAtMS = updatedAtMS
	for key := range c.processedRows {
		if key.updatedAtMS < updatedAtMS {
			delete(c.processedRows, key)
		}
	}
}

func (c *projectorCursor) deferRow(row sqlite.PendingRow) {
	if c.deferred == nil {
		c.deferred = make(map[string]sqlite.PendingRow)
	}
	if _, exists := c.deferred[row.OutboxID]; !exists {
		c.deferredOrder = append(c.deferredOrder, row.OutboxID)
	}
	c.deferred[row.OutboxID] = row
}

func (c *projectorCursor) processedCountAt(updatedAtMS int64) int {
	count := 0
	for key := range c.processedRows {
		if key.updatedAtMS == updatedAtMS {
			count++
		}
	}
	return count
}
