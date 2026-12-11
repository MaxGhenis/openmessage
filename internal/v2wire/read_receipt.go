package v2wire

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/maxghenis/openmessage/internal/messaging"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
	"github.com/maxghenis/openmessage/internal/v2keys"
)

const (
	v2ReadReceiptSkewWindowMS   = int64(15 * 60 * 1000)
	v2ReadReceiptForwardPageCap = 200
	v2ReadReceiptBatchSize      = 50
)

// SubmitMarkReadV2 advances the local v2 read cursor and, when sendReceipt is
// true and the account declares ReadReceipts, enqueues durable outbound read
// receipts via MessageService.MarkReadBatch for unacknowledged incoming
// messages. It returns the conversation's RemoteConversationID.
func SubmitMarkReadV2(
	ctx context.Context,
	deps NativeDeps,
	conversationID string,
	sendReceipt bool,
	now time.Time,
) (string, error) {
	return SubmitMarkReadV2AtGeneration(ctx, deps, conversationID, sendReceipt, nil, now)
}

// SubmitMarkReadV2AtGeneration works like SubmitMarkReadV2 while ensuring that
// when sendReceipt is true, any enqueued read-receipt batch commits at
// expectedPauseGen (capturing the current generation when nil). If a concurrent
// pause bumped the generation before enqueue, it falls back cleanly to updating
// only the local watermark without sending remote read receipts.
func SubmitMarkReadV2AtGeneration(
	ctx context.Context,
	deps NativeDeps,
	conversationID string,
	sendReceipt bool,
	expectedPauseGen *int64,
	now time.Time,
) (string, error) {
	if err := validateNativeSubmitDeps(ctx, deps); err != nil {
		return "", err
	}
	if now.IsZero() {
		now = time.Now()
	}
	conversation, err := resolveNativeConversation(deps.V2, conversationID)
	if err != nil {
		return "", err
	}
	if sendReceipt && expectedPauseGen == nil {
		gen, genErr := deps.V2.GetReadReceiptPauseGeneration(ctx)
		if genErr != nil {
			return "", fmt.Errorf("read v2 read-receipt pause generation: %w", genErr)
		}
		expectedPauseGen = &gen
	}

	nowMS := now.UnixMilli()
	deviceID, err := resolveOrEnsureLocalDevice(
		ctx,
		deps.V2,
		conversation.AccountID,
		v2keys.LocalInstallationDeviceID(conversation.AccountID),
		nowMS,
	)
	if err != nil {
		return "", err
	}

	var hasCursor bool
	var cursorLastAtMS int64
	var cursorLastMessageID string
	var cursorLastRowID int64
	var cursorUpdatedAtMS int64
	var cursorClampedIDs []string
	var cursorPendingTargetIDs []string
	if cursor, cursorErr := deps.V2.GetReadCursor(deviceID, conversation.ConversationID); cursorErr == nil {
		if cursor.LastReadMessageID != nil {
			cursorLastMessageID = strings.TrimSpace(*cursor.LastReadMessageID)
		}
		if cursor.LastReadAtMS > 0 || cursor.LastReadRowID > 0 || len(cursor.ClampedMessageIDs) > 0 || len(cursor.PendingTargetIDs) > 0 {
			hasCursor = true
			cursorLastAtMS = cursor.LastReadAtMS
			cursorLastRowID = cursor.LastReadRowID
			cursorUpdatedAtMS = cursor.UpdatedAtMS
			cursorClampedIDs = cursor.ClampedMessageIDs
			cursorPendingTargetIDs = cursor.PendingTargetIDs
		}
	} else if !errors.Is(cursorErr, sqlite.ErrNotFound) {
		return "", fmt.Errorf("load v2 read cursor for %q: %w", conversation.ConversationID, cursorErr)
	} else if seedCursor, latestErr := deps.V2.GetLatestReadCursorForConversation(ctx, conversation.ConversationID); latestErr != nil {
		if !errors.Is(latestErr, sqlite.ErrNotFound) {
			return "", fmt.Errorf("load cross-device v2 read cursor for %q: %w", conversation.ConversationID, latestErr)
		}
	} else if seedCursor.LastReadAtMS > 0 || seedCursor.LastReadRowID > 0 || len(seedCursor.ClampedMessageIDs) > 0 || len(seedCursor.PendingTargetIDs) > 0 {
		hasCursor = true
		cursorLastAtMS = seedCursor.LastReadAtMS
		cursorLastRowID = seedCursor.LastReadRowID
		cursorUpdatedAtMS = seedCursor.UpdatedAtMS
		cursorClampedIDs = seedCursor.ClampedMessageIDs
		cursorPendingTargetIDs = seedCursor.PendingTargetIDs
		if seedCursor.LastReadMessageID != nil {
			cursorLastMessageID = strings.TrimSpace(*seedCursor.LastReadMessageID)
		}
		if err := upsertV2CursorWithExtras(deps.V2, conversation, deviceID, cursorLastMessageID, cursorLastAtMS, cursorLastRowID, nowMS, cursorClampedIDs, cursorPendingTargetIDs, nil); err != nil {
			return "", err
		}
	}

	repo, err := sqlite.NewMessageRepository(deps.V2, time.Now)
	if err != nil {
		return "", fmt.Errorf("open v2 message repository: %w", err)
	}

	if !hasCursor {
		return submitMarkReadUncursoredV2(ctx, deps, repo, conversation, deviceID, sendReceipt, expectedPauseGen, now, nowMS)
	}
	return submitMarkReadCursoredV2(
		ctx,
		deps,
		repo,
		conversation,
		deviceID,
		cursorLastAtMS,
		cursorLastMessageID,
		cursorLastRowID,
		cursorUpdatedAtMS,
		cursorClampedIDs,
		cursorPendingTargetIDs,
		sendReceipt,
		expectedPauseGen,
		now,
		nowMS,
	)
}

func submitMarkReadUncursoredV2(
	ctx context.Context,
	deps NativeDeps,
	repo *sqlite.MessageRepository,
	conversation sqlite.Conversation,
	deviceID string,
	sendReceipt bool,
	expectedPauseGen *int64,
	now time.Time,
	nowMS int64,
) (string, error) {
	snapshotMaxRowID, err := repo.GetMaxMessageRowID(ctx, conversation.ConversationID)
	if err != nil {
		return "", fmt.Errorf("snapshot v2 max rowid for %q: %w", conversation.ConversationID, err)
	}
	if snapshotMaxRowID <= 0 {
		return conversation.RemoteConversationID, nil
	}
	recent, err := repo.ListMessagesByConversationBounded(ctx, conversation.ConversationID, 0, "", snapshotMaxRowID, 100)
	if err != nil {
		return "", fmt.Errorf("list v2 messages for %q: %w", conversation.ConversationID, err)
	}
	var loadedRowIDs map[string]int64
	if len(recent) > 0 {
		ids := make([]string, len(recent))
		for i, msg := range recent {
			ids[i] = msg.MessageID
		}
		if loadedRowIDs, err = repo.GetMessageRowIDs(ctx, ids); err == nil {
			sort.SliceStable(recent, func(i, j int) bool {
				if recent[i].OccurredAtMS != recent[j].OccurredAtMS {
					return recent[i].OccurredAtMS > recent[j].OccurredAtMS
				}
				ri, rj := loadedRowIDs[recent[i].MessageID], loadedRowIDs[recent[j].MessageID]
				if ri != rj {
					return ri > rj
				}
				return recent[i].MessageID > recent[j].MessageID
			})
		}
	}

	var latestMessageID string
	var latestMessageAtMS int64
	if len(recent) > 0 && recent[0].OccurredAtMS > 0 {
		latestMessageID = recent[0].MessageID
		latestMessageAtMS = recent[0].OccurredAtMS
	}

	var incoming []sqlite.Message
	var uncursorGroupAtMS int64
	var outgoingFloorRowID int64
	for _, msg := range recent {
		if msg.OccurredAtMS <= 0 {
			continue
		}
		if msg.FromHistorySync {
			continue
		}
		if msg.Direction != sqlite.MessageDirectionIncoming {
			if loadedRowIDs == nil {
				break
			}
			if rowID := loadedRowIDs[msg.MessageID]; rowID > outgoingFloorRowID {
				outgoingFloorRowID = rowID
			}
			continue
		}
		if outgoingFloorRowID > 0 && loadedRowIDs[msg.MessageID] <= outgoingFloorRowID {
			continue
		}
		if uncursorGroupAtMS == 0 {
			uncursorGroupAtMS = msg.OccurredAtMS
		} else if msg.OccurredAtMS != uncursorGroupAtMS {
			// On a thread with no prior v2 cursor, only acknowledge the newest
			// incoming timestamp rather than re-receipting historical backlog.
			break
		}
		incoming = append(incoming, msg)
	}
	for i, j := 0, len(incoming)-1; i < j; i, j = i+1, j-1 {
		incoming[i], incoming[j] = incoming[j], incoming[i]
	}

	cursorRowIDToStore := snapshotMaxRowID
	if sendReceipt && len(incoming) > 0 && deps.Service != nil && deps.Registry != nil && deps.Registry.Capabilities(conversation.AccountID).ReadReceipts {
		err := enqueueV2ReadReceiptChunks(ctx, deps, conversation, deviceID, incoming, loadedRowIDs, 0, latestMessageID, latestMessageAtMS, cursorRowIDToStore, nil, nil, expectedPauseGen, now, nowMS)
		if err == nil {
			return conversation.RemoteConversationID, nil
		}
		if !errors.Is(err, messaging.ErrUnsupported) && !errors.Is(err, sqlite.ErrReadReceiptsPaused) {
			return "", err
		}
	}

	if latestMessageAtMS > 0 || cursorRowIDToStore > 0 {
		if err := upsertV2Cursor(deps.V2, conversation, deviceID, latestMessageID, latestMessageAtMS, cursorRowIDToStore, nowMS); err != nil {
			return "", err
		}
	}
	return conversation.RemoteConversationID, nil
}

func submitMarkReadCursoredV2(
	ctx context.Context,
	deps NativeDeps,
	repo *sqlite.MessageRepository,
	conversation sqlite.Conversation,
	deviceID string,
	cursorLastAtMS int64,
	cursorLastMessageID string,
	cursorLastRowID int64,
	cursorUpdatedAtMS int64,
	cursorClampedIDs []string,
	cursorPendingTargetIDs []string,
	sendReceipt bool,
	expectedPauseGen *int64,
	now time.Time,
	nowMS int64,
) (string, error) {
	snapshotMaxRowID, err := repo.GetMaxMessageRowID(ctx, conversation.ConversationID)
	if err != nil {
		return "", fmt.Errorf("snapshot v2 max rowid for %q: %w", conversation.ConversationID, err)
	}
	cursorAnchorMS := cursorLastAtMS
	cursorRowID := cursorLastRowID
	if cursorLastMessageID != "" {
		if cursorRowID <= 0 {
			if rowIDs, rowErr := repo.GetMessageRowIDs(ctx, []string{cursorLastMessageID}); rowErr == nil {
				cursorRowID = rowIDs[cursorLastMessageID]
			}
		}
		if cursorMsg, msgErr := repo.GetMessage(ctx, cursorLastMessageID); msgErr == nil && cursorMsg.OccurredAtMS > 0 && cursorMsg.OccurredAtMS < cursorAnchorMS {
			cursorAnchorMS = cursorMsg.OccurredAtMS
		}
	}

	sinceMS := max(int64(1), cursorAnchorMS-v2ReadReceiptSkewWindowMS)
	var lastScannedMS, lastScannedRowID int64
	var latestEntry sqlite.MessageWithRowID
	var incoming []sqlite.Message
	targetRowIDs := make(map[string]int64)
	for snapshotMaxRowID > 0 {
		pageMS := sinceMS
		if lastScannedMS > pageMS {
			pageMS = lastScannedMS
		}
		page, err := repo.ListMessagesByConversationWithRowIDSinceBounded(ctx, conversation.ConversationID, pageMS, lastScannedRowID, snapshotMaxRowID, v2ReadReceiptForwardPageCap)
		if err != nil {
			return "", fmt.Errorf("list v2 messages for %q: %w", conversation.ConversationID, err)
		}
		if len(page) == 0 {
			break
		}
		for _, entry := range page {
			lastScannedMS = entry.OccurredAtMS
			lastScannedRowID = entry.RowID
			if entry.RowID > snapshotMaxRowID {
				continue
			}
			if entry.OccurredAtMS <= 0 {
				continue
			}
			if entry.OccurredAtMS > latestEntry.OccurredAtMS ||
				(entry.OccurredAtMS == latestEntry.OccurredAtMS && entry.RowID > latestEntry.RowID) {
				latestEntry = entry
			}
			if cursorLastRowID > 0 && entry.RowID <= cursorLastRowID {
				continue
			}
			if entry.Direction != sqlite.MessageDirectionIncoming || entry.FromHistorySync || entry.MessageID == cursorLastMessageID || containsMessageID(cursorClampedIDs, entry.MessageID) {
				continue
			}

			isPre0012MigratedRow := cursorLastRowID == 0 && cursorUpdatedAtMS > 0 && entry.CreatedAtMS <= cursorUpdatedAtMS
			afterCursor := false
			switch {
			case entry.OccurredAtMS > cursorLastAtMS:
				afterCursor = true
			case entry.OccurredAtMS > cursorAnchorMS:
				afterCursor = cursorRowID == 0 || entry.RowID > cursorRowID
			case entry.OccurredAtMS == cursorAnchorMS:
				if isPre0012MigratedRow && cursorLastMessageID != "" && entry.OccurredAtMS == cursorLastAtMS {
					afterCursor = entry.MessageID > cursorLastMessageID
				} else if cursorRowID > 0 {
					afterCursor = entry.RowID > cursorRowID
				} else if cursorUpdatedAtMS > 0 && entry.CreatedAtMS > cursorUpdatedAtMS {
					afterCursor = true
				}
			default:
				if !isPre0012MigratedRow {
					if cursorRowID > 0 {
						afterCursor = entry.RowID > cursorRowID
					} else if cursorUpdatedAtMS > 0 && entry.CreatedAtMS > cursorUpdatedAtMS {
						afterCursor = true
					}
				}
			}
			if afterCursor {
				incoming = append(incoming, entry.Message)
				targetRowIDs[entry.MessageID] = entry.RowID
			}
		}
		if len(page) < v2ReadReceiptForwardPageCap {
			break
		}
	}

	var stalePendingIDs []string
	if len(cursorPendingTargetIDs) > 0 {
		seenIncoming := make(map[string]struct{}, len(incoming))
		for _, msg := range incoming {
			seenIncoming[msg.MessageID] = struct{}{}
		}
		for _, pendingID := range cursorPendingTargetIDs {
			if _, ok := seenIncoming[pendingID]; ok {
				continue
			}
			msg, getErr := repo.GetMessage(ctx, pendingID)
			if errors.Is(getErr, sqlite.ErrNotFound) {
				stalePendingIDs = append(stalePendingIDs, pendingID)
				continue
			}
			if getErr != nil {
				return "", fmt.Errorf("load pending v2 read target %q for %q: %w", pendingID, conversation.ConversationID, getErr)
			}
			if msg.ConversationID != conversation.ConversationID ||
				msg.Direction != sqlite.MessageDirectionIncoming ||
				msg.FromHistorySync ||
				msg.OccurredAtMS <= 0 ||
				containsMessageID(cursorClampedIDs, msg.MessageID) {
				stalePendingIDs = append(stalePendingIDs, pendingID)
				continue
			}
			rowIDs, rowErr := repo.GetMessageRowIDs(ctx, []string{msg.MessageID})
			if rowErr != nil {
				return "", fmt.Errorf("load pending v2 read target rowid %q: %w", msg.MessageID, rowErr)
			}
			rowID := rowIDs[msg.MessageID]
			incoming = append(incoming, msg)
			targetRowIDs[msg.MessageID] = rowID
			seenIncoming[msg.MessageID] = struct{}{}
			if msg.OccurredAtMS > latestEntry.OccurredAtMS ||
				(msg.OccurredAtMS == latestEntry.OccurredAtMS && rowID > latestEntry.RowID) {
				latestEntry = sqlite.MessageWithRowID{Message: msg, RowID: rowID}
			}
		}
	}

	latestMessageID := latestEntry.MessageID
	latestMessageAtMS := max(cursorLastAtMS, latestEntry.OccurredAtMS)
	if latestEntry.OccurredAtMS <= 0 && snapshotMaxRowID > 0 {
		recent, err := repo.ListMessagesByConversationBounded(ctx, conversation.ConversationID, 0, "", snapshotMaxRowID, 1)
		if err != nil {
			return "", fmt.Errorf("list latest v2 message for %q: %w", conversation.ConversationID, err)
		}
		if len(recent) > 0 && recent[0].OccurredAtMS > 0 {
			latestMessageID = recent[0].MessageID
			latestMessageAtMS = max(cursorLastAtMS, recent[0].OccurredAtMS)
		}
	}
	if latestMessageID == "" && latestMessageAtMS == cursorLastAtMS {
		latestMessageID = cursorLastMessageID
	}

	cursorRowIDToStore := max(cursorLastRowID, snapshotMaxRowID)
	if sendReceipt && len(incoming) > 0 && deps.Service != nil && deps.Registry != nil && deps.Registry.Capabilities(conversation.AccountID).ReadReceipts {
		err := enqueueV2ReadReceiptChunks(ctx, deps, conversation, deviceID, incoming, targetRowIDs, cursorLastAtMS, latestMessageID, latestMessageAtMS, cursorRowIDToStore, cursorPendingTargetIDs, stalePendingIDs, expectedPauseGen, now, nowMS)
		if err == nil {
			return conversation.RemoteConversationID, nil
		}
		if !errors.Is(err, messaging.ErrUnsupported) && !errors.Is(err, sqlite.ErrReadReceiptsPaused) {
			return "", err
		}
	}

	if (latestMessageAtMS > 0 || cursorRowIDToStore > 0 || len(cursorPendingTargetIDs) > 0) &&
		(latestMessageAtMS > cursorLastAtMS ||
			cursorRowIDToStore > cursorLastRowID ||
			(latestMessageID != "" && latestMessageID != cursorLastMessageID && latestEntry.RowID > cursorRowID) ||
			len(cursorPendingTargetIDs) > 0) {
		if err := upsertV2CursorWithExtras(deps.V2, conversation, deviceID, latestMessageID, latestMessageAtMS, cursorRowIDToStore, nowMS, nil, nil, cursorPendingTargetIDs); err != nil {
			return "", err
		}
	}
	return conversation.RemoteConversationID, nil
}

func enqueueV2ReadReceiptChunks(
	ctx context.Context,
	deps NativeDeps,
	conversation sqlite.Conversation,
	deviceID string,
	incoming []sqlite.Message,
	targetRowIDs map[string]int64,
	priorCursorAtMS int64,
	latestMessageID string,
	latestMessageAtMS int64,
	cursorRowIDToStore int64,
	pendingTargetIDs []string,
	stalePendingIDs []string,
	expectedPauseGen *int64,
	now time.Time,
	nowMS int64,
) error {
	if conversation.AccountID == googleAccountID {
		target := incoming[0]
		for _, candidate := range incoming[1:] {
			if candidate.OccurredAtMS > target.OccurredAtMS ||
				(candidate.OccurredAtMS == target.OccurredAtMS && targetRowIDs[candidate.MessageID] > targetRowIDs[target.MessageID]) {
				target = candidate
			}
		}
		cursorAt := max(latestMessageAtMS, target.OccurredAtMS)
		if _, err := deps.Service.MarkReadBatch(ctx, messaging.MarkReadBatchCommand{
			CommonCommand: messaging.CommonCommand{
				AccountID:      conversation.AccountID,
				ConversationID: conversation.ConversationID,
				IdempotencyKey: "mark-read:" + deviceID,
			},
			DeviceID:                deviceID,
			TargetMessageIDs:        []string{target.MessageID},
			ReadAt:                  now,
			CursorAt:                time.UnixMilli(cursorAt),
			CursorLastReadRowID:     cursorRowIDToStore,
			ClearPendingTargetIDs:   pendingTargetIDs,
			ExpectedPauseGeneration: expectedPauseGen,
		}); err != nil {
			return err
		}
		if latestMessageID != "" && latestMessageID != target.MessageID {
			if err := upsertV2Cursor(deps.V2, conversation, deviceID, latestMessageID, cursorAt, cursorRowIDToStore, nowMS); err != nil {
				return err
			}
		}
		return nil
	}

	ordered := append([]sqlite.Message(nil), incoming...)
	sort.SliceStable(ordered, func(i, j int) bool {
		ri, rj := targetRowIDs[ordered[i].MessageID], targetRowIDs[ordered[j].MessageID]
		if ri != rj {
			return ri < rj
		}
		if ordered[i].OccurredAtMS != ordered[j].OccurredAtMS {
			return ordered[i].OccurredAtMS < ordered[j].OccurredAtMS
		}
		return ordered[i].MessageID < ordered[j].MessageID
	})

	var maxIncomingAtMS int64
	for _, msg := range ordered {
		if msg.OccurredAtMS > maxIncomingAtMS {
			maxIncomingAtMS = msg.OccurredAtMS
		}
	}
	var pendingSet map[string]struct{}
	if len(pendingTargetIDs) > 0 {
		pendingSet = make(map[string]struct{}, len(pendingTargetIDs))
		for _, id := range pendingTargetIDs {
			pendingSet[id] = struct{}{}
		}
	}

	for start := 0; start < len(ordered); start += v2ReadReceiptBatchSize {
		end := min(start+v2ReadReceiptBatchSize, len(ordered))
		chunk := ordered[start:end]
		targetIDs := make([]string, len(chunk))
		var chunkCursorAtMS, chunkRowID int64
		var chunkClearPending []string
		if start == 0 && len(stalePendingIDs) > 0 {
			chunkClearPending = append(chunkClearPending, stalePendingIDs...)
		}
		for i, target := range chunk {
			targetIDs[i] = target.MessageID
			if _, ok := pendingSet[target.MessageID]; ok {
				chunkClearPending = append(chunkClearPending, target.MessageID)
			}
			if target.OccurredAtMS > chunkCursorAtMS {
				chunkCursorAtMS = target.OccurredAtMS
			}
			if rid := targetRowIDs[target.MessageID]; rid > chunkRowID {
				chunkRowID = rid
			}
		}
		isFinalChunk := end == len(ordered)
		if !isFinalChunk {
			if priorCursorAtMS > 0 {
				// Keep LastReadAtMS anchored at priorCursorAtMS across intermediate
				// ingest_seq-ordered chunks so skew scanning stays wide until the final chunk.
				chunkCursorAtMS = priorCursorAtMS
			}
			for _, rem := range ordered[end:] {
				if rem.OccurredAtMS > 0 && (chunkCursorAtMS <= 0 || rem.OccurredAtMS < chunkCursorAtMS) {
					chunkCursorAtMS = rem.OccurredAtMS
				}
			}
		} else {
			chunkCursorAtMS = max(chunkCursorAtMS, max(latestMessageAtMS, maxIncomingAtMS))
			if cursorRowIDToStore > chunkRowID {
				chunkRowID = cursorRowIDToStore
			}
		}
		if _, err := deps.Service.MarkReadBatch(ctx, messaging.MarkReadBatchCommand{
			CommonCommand: messaging.CommonCommand{
				AccountID:      conversation.AccountID,
				ConversationID: conversation.ConversationID,
				IdempotencyKey: "mark-read:" + deviceID,
			},
			DeviceID:                deviceID,
			TargetMessageIDs:        targetIDs,
			ReadAt:                  now,
			CursorAt:                time.UnixMilli(chunkCursorAtMS),
			CursorLastReadRowID:     chunkRowID,
			ClearPendingTargetIDs:   chunkClearPending,
			ExpectedPauseGeneration: expectedPauseGen,
		}); err != nil {
			return err
		}
		if isFinalChunk && latestMessageID != "" && latestMessageID != targetIDs[len(targetIDs)-1] && latestMessageAtMS >= chunkCursorAtMS {
			if err := upsertV2Cursor(deps.V2, conversation, deviceID, latestMessageID, latestMessageAtMS, chunkRowID, nowMS); err != nil {
				return err
			}
		}
	}
	return nil
}

func containsMessageID(ids []string, target string) bool {
	for _, id := range ids {
		if id == target {
			return true
		}
	}
	return false
}

func upsertV2Cursor(
	store *sqlite.Store,
	conversation sqlite.Conversation,
	deviceID string,
	messageID string,
	occurredAtMS int64,
	lastReadRowID int64,
	updatedAtMS int64,
) error {
	return upsertV2CursorWithExtras(store, conversation, deviceID, messageID, occurredAtMS, lastReadRowID, updatedAtMS, nil, nil, nil)
}

func upsertV2CursorWithExtras(
	store *sqlite.Store,
	conversation sqlite.Conversation,
	deviceID string,
	messageID string,
	occurredAtMS int64,
	lastReadRowID int64,
	updatedAtMS int64,
	clampedMessageIDs []string,
	pendingTargetIDs []string,
	clearPendingTargetIDs []string,
) error {
	if store == nil || (occurredAtMS <= 0 && lastReadRowID <= 0 && len(clampedMessageIDs) == 0 && len(pendingTargetIDs) == 0 && len(clearPendingTargetIDs) == 0) {
		return nil
	}
	var msgPtr *string
	if strings.TrimSpace(messageID) != "" && occurredAtMS > 0 {
		trimmed := strings.TrimSpace(messageID)
		msgPtr = &trimmed
	}
	if err := store.UpsertReadCursor(sqlite.ReadCursor{
		AccountID:             conversation.AccountID,
		DeviceID:              deviceID,
		ConversationID:        conversation.ConversationID,
		LastReadMessageID:     msgPtr,
		LastReadAtMS:          max(int64(0), occurredAtMS),
		LastReadRowID:         max(int64(0), lastReadRowID),
		ClampedMessageIDs:     clampedMessageIDs,
		PendingTargetIDs:      pendingTargetIDs,
		ClearPendingTargetIDs: clearPendingTargetIDs,
		UpdatedAtMS:           updatedAtMS,
	}); err != nil {
		return fmt.Errorf("advance v2 read cursor for %q: %w", conversation.ConversationID, err)
	}
	return nil
}

func resolveNativeConversation(store *sqlite.Store, id string) (sqlite.Conversation, error) {
	trimmed := strings.TrimSpace(id)
	if trimmed == "" {
		return sqlite.Conversation{}, fmt.Errorf("%w: conversation_id is required", messaging.ErrInvalidCommand)
	}
	conv, err := store.GetConversation(trimmed)
	if err == nil {
		return conv, nil
	}
	if !errors.Is(err, sqlite.ErrNotFound) {
		return sqlite.Conversation{}, fmt.Errorf("resolve v2 conversation %q: %w", trimmed, err)
	}

	accounts, listErr := store.ListAccounts()
	if listErr != nil {
		return sqlite.Conversation{}, fmt.Errorf("resolve v2 conversation %q: %w", trimmed, listErr)
	}
	var best *sqlite.Conversation
	for _, account := range accounts {
		remoteID := v2keys.NormalizeRemoteConversationID(v2keys.SourcePlatformForBridgeKey(account.BridgeKey), trimmed)
		candidate, lookupErr := store.GetConversationByRemote(account.AccountID, remoteID)
		if lookupErr != nil {
			continue
		}
		if best == nil || candidate.LastMessageAtMS > best.LastMessageAtMS ||
			(candidate.LastMessageAtMS == best.LastMessageAtMS && candidate.ConversationID < best.ConversationID) {
			copyConv := candidate
			best = &copyConv
		}
	}
	if best == nil {
		return sqlite.Conversation{}, fmt.Errorf("resolve v2 conversation %q: %w", trimmed, sqlite.ErrNotFound)
	}
	return *best, nil
}
