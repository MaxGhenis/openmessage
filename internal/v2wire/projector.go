package v2wire

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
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

var projectorMaxDeferred = 512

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
	updatedAtMS     int64
	processedRows   map[projectorRowKey]struct{}
	deferred        map[string]sqlite.PendingRow
	evictedOldestMS int64
	evictedScanMS   int64
	evictedDone     map[string]struct{}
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
	pendingStartupRepair := false
	startupRepairErr := p.RepairLegacyBareProjections(ctx)
	if onStartupRepairAttempt != nil {
		onStartupRepairAttempt(startupRepairErr)
	}
	if startupRepairErr != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		pendingStartupRepair = true
		p.Logger.Warn().Err(startupRepairErr).Msg("V2 legacy bare projection startup repair had errors")
	}
	cursor := newProjectorCursor(p.now().Add(-projectorReplayWindow).UnixMilli())
	ticker := time.NewTicker(projectorFallbackInterval)
	defer ticker.Stop()

	for {
		// Capture the broadcast channel before scanning so a change concurrent
		// with the query remains observable after the scan finishes.
		changes := p.Service.Changes()
		if pendingStartupRepair {
			if err := p.RepairLegacyBareProjections(ctx); err != nil {
				if ctxErr := ctx.Err(); ctxErr != nil {
					return ctxErr
				}
				p.Logger.Warn().Err(err).Msg("V2 legacy bare projection startup repair retry had errors")
			} else {
				pendingStartupRepair = false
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
		if expected != nil && row.AccountID == googleAccountID {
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
				return "", nil, false, fmt.Errorf("conversation %q: %w", row.ConversationID, errProjectionTargetUnverifiable)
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
	want := make(map[string]struct{}, len(expected.PeerKeys))
	for _, k := range expected.PeerKeys {
		want[k] = struct{}{}
	}
	return func(participants string, isGroup bool, sourcePlatform string) (bool, bool) {
		if routedAcct, ok := accountForLegacyConversationMeta(expected.RemoteConversationID, sourcePlatform); !ok || routedAcct != googleAccountID {
			return false, false
		}
		if isGroup != (expected.Kind == sqlite.ConversationKindGroup) {
			return false, false
		}
		legacyPeerKeys, ok := parseLegacyGooglePeerKeys(googleAccountID, participants, selfKeys)
		if !ok {
			return false, true
		}
		if len(legacyPeerKeys) != len(want) {
			return false, false
		}
		for k := range legacyPeerKeys {
			if _, exists := want[k]; !exists {
				return false, false
			}
		}
		return true, false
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

// RepairLegacyBareProjections scans legacy pending un-prefixed Google SMS/RCS
// messages and reconciles any that correspond to confirmed V2 outbox entries,
// even when older than the 24-hour projector replay window.
func (p *Projector) RepairLegacyBareProjections(ctx context.Context) error {
	if p == nil || p.Legacy == nil || p.Outbox == nil || p.V2Store == nil {
		return nil
	}
	bareRows, err := p.Legacy.ListPendingGoogleBarePlaceholders()
	if err != nil {
		return fmt.Errorf("repair bare v2 projections: list candidates: %w", err)
	}
	if len(bareRows) == 0 {
		return nil
	}
	repository, err := sqlite.NewMessageRepository(p.V2Store, time.Now)
	if err != nil {
		return fmt.Errorf("repair bare v2 projections: create message repository: %w", err)
	}

	var repairErr error
	for _, bare := range bareRows {
		if err := ctx.Err(); err != nil {
			return err
		}
		row, err := p.Outbox.FindPendingRowByTransportRequestID(ctx, googleAccountID, bare.MessageID)
		if errors.Is(err, sqlite.ErrNotFound) {
			continue
		}
		if err != nil {
			repairErr = errors.Join(repairErr, err)
			continue
		}
		if row.State != sqlite.OutboxConfirmed {
			continue
		}
		targetConvID, ok, err := p.legacyConversationIDForRow(row)
		if err != nil {
			repairErr = errors.Join(repairErr, err)
			continue
		}
		if !ok || targetConvID != bare.ConversationID {
			continue
		}
		if row.Kind != sqlite.OutboxKindText && row.Kind != sqlite.OutboxKindMedia {
			continue
		}
		if err := p.projectMessageRow(ctx, repository, row); err != nil {
			repairErr = errors.Join(repairErr, err)
		}
	}
	return repairErr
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
	// Retry previously deferred unverifiable-target confirmations independently
	// of the main scan watermark so an unresolved roster or temporarily absent
	// legacy thread never pins subsequent confirmations or grows processedRows.
	if len(cursor.deferred) > 0 {
		deferredRows := make([]sqlite.PendingRow, 0, len(cursor.deferred))
		for _, row := range cursor.deferred {
			deferredRows = append(deferredRows, row)
		}
		sort.Slice(deferredRows, func(i, j int) bool {
			if deferredRows[i].UpdatedAtMS != deferredRows[j].UpdatedAtMS {
				return deferredRows[i].UpdatedAtMS < deferredRows[j].UpdatedAtMS
			}
			return deferredRows[i].OutboxID < deferredRows[j].OutboxID
		})
		nowMS := p.now().UnixMilli()
		for _, row := range deferredRows {
			if row.UpdatedAtMS > 0 && nowMS-row.UpdatedAtMS > projectorReplayWindow.Milliseconds() {
				delete(cursor.deferred, row.OutboxID)
				continue
			}
			if err := p.projectMessageRow(ctx, repository, row); err != nil {
				batchErr = errors.Join(batchErr, err)
				continue
			}
			delete(cursor.deferred, row.OutboxID)
		}
	}
	if cursor.evictedOldestMS > 0 {
		if err := p.rescanEvictedDeferredPage(ctx, repository, cursor); err != nil {
			batchErr = errors.Join(batchErr, err)
		}
	}
	for _, row := range rows {
		if row.UpdatedAtMS > maxSeenMS {
			maxSeenMS = row.UpdatedAtMS
		}
		if cursor.alreadyProcessed(row) {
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

func (p *Projector) rescanEvictedDeferredPage(
	ctx context.Context,
	repository *sqlite.MessageRepository,
	cursor *projectorCursor,
) error {
	minRetainMS := p.now().Add(-projectorReplayWindow).UnixMilli()
	if cursor.evictedOldestMS < minRetainMS {
		cursor.evictedOldestMS = minRetainMS
	}
	if cursor.evictedOldestMS > cursor.updatedAtMS {
		cursor.clearEvicted()
		return nil
	}
	scanStart := cursor.evictedScanMS
	if scanStart < cursor.evictedOldestMS {
		scanStart = cursor.evictedOldestMS
	}
	sinceMS := scanStart
	if sinceMS > 0 {
		sinceMS--
	}
	pageLimit := max(projectorMaxDeferred, 1)
	page, err := p.Outbox.ListConfirmedSince(ctx, sinceMS, pageLimit)
	if err != nil {
		return fmt.Errorf("rescan evicted deferred confirmations: %w", err)
	}
	var (
		pageErr      error
		stillPending bool
		lastSeenMS   int64
	)
	for _, row := range page {
		if row.UpdatedAtMS > cursor.updatedAtMS {
			break
		}
		lastSeenMS = row.UpdatedAtMS
		if row.State != sqlite.OutboxConfirmed {
			continue
		}
		if _, inDeferred := cursor.deferred[row.OutboxID]; inDeferred {
			continue
		}
		if _, done := cursor.evictedDone[row.OutboxID]; done {
			continue
		}
		switch row.Kind {
		case sqlite.OutboxKindText, sqlite.OutboxKindMedia:
			if perr := p.projectMessageRow(ctx, repository, row); perr != nil {
				pageErr = errors.Join(pageErr, perr)
				stillPending = true
				continue
			}
		}
		if cursor.evictedDone == nil {
			cursor.evictedDone = make(map[string]struct{})
		}
		cursor.evictedDone[row.OutboxID] = struct{}{}
	}
	if len(page) < pageLimit || lastSeenMS >= cursor.updatedAtMS {
		if !stillPending {
			cursor.clearEvicted()
		} else {
			cursor.evictedScanMS = cursor.evictedOldestMS
		}
		return pageErr
	}
	if lastSeenMS > scanStart {
		cursor.evictedScanMS = lastSeenMS
	} else {
		cursor.evictedScanMS = scanStart + 1
	}
	return pageErr
}

func (c *projectorCursor) clearEvicted() {
	c.evictedOldestMS = 0
	c.evictedScanMS = 0
	c.evictedDone = nil
}

func (c *projectorCursor) deferRow(row sqlite.PendingRow) {
	if c.deferred == nil {
		c.deferred = make(map[string]sqlite.PendingRow)
	}
	c.deferred[row.OutboxID] = row
	limit := max(projectorMaxDeferred, 1)
	for len(c.deferred) > limit {
		var oldestID string
		var oldestMS int64
		first := true
		for id, candidate := range c.deferred {
			if first || candidate.UpdatedAtMS < oldestMS || (candidate.UpdatedAtMS == oldestMS && id < oldestID) {
				oldestID = id
				oldestMS = candidate.UpdatedAtMS
				first = false
			}
		}
		delete(c.deferred, oldestID)
		if oldestMS > 0 && (c.evictedOldestMS == 0 || oldestMS < c.evictedOldestMS) {
			c.evictedOldestMS = oldestMS
			if c.evictedScanMS == 0 || oldestMS < c.evictedScanMS {
				c.evictedScanMS = oldestMS
			}
		}
	}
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
