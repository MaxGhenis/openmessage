package app

import (
	"context"
	"errors"
	"time"

	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"

	"github.com/maxghenis/openmessage/internal/db"
)

const (
	googlePendingThreadLimit = 4
	googlePendingPageLimit   = 2
	googlePendingPageSize    = 50
)

// RecoverGooglePendingTexts is called serially by the legacy daemon. It only
// reads Google history; an acknowledged text is never resubmitted. Keeping the
// work in the store lets a reconnect or daemon restart recover a missed echo
// even when the thread is not one of the most recently active conversations.
func (a *App) RecoverGooglePendingTexts() {
	if !a.Connected.Load() || a.backfillRunning.Load() {
		return
	}
	now := time.Now()
	threads, err := a.Store.DueGooglePendingThreads(now, googlePendingThreadLimit)
	if err != nil {
		a.Logger.Warn().Err(err).Msg("Could not check for unconfirmed Google texts")
	}
	if len(threads) == 0 {
		return
	}
	pull := a.beginGoogleCatchUp("pending_text")
	if pull == nil {
		return
	}
	defer pull.finish()
	for _, thread := range threads {
		if !a.Connected.Load() || !pull.stillCurrent() {
			return
		}
		local, err := a.Store.GoogleHistoryBoundary(thread)
		if err != nil {
			a.Logger.Warn().Err(err).Str("conv_id", thread).Msg("Could not read pending text pull boundary")
			a.deferPendingGoogleThread(thread, now, time.Minute)
			continue
		}
		var cursor *gmproto.Cursor
		var messages []*gmproto.Message
		var snapshot *gmproto.Conversation
		didFetch := true
		coveredLocalBoundary := false
		// Stop early only once the pages reach BOTH the local boundary and the
		// oldest unresolved receipt (past the trailing phone-clock skew window,
		// or once every open receipt's tagged echo has been fetched).
		oldestReceiptTS := int64(0)
		receiptsKnown := true
		receiptsBefore := 0
		openReceipts := map[string]string{}
		if receipts, rerr := a.Store.GooglePendingTexts(thread); rerr != nil {
			receiptsKnown = false
			a.Logger.Warn().Err(rerr).Str("conv_id", thread).Msg("Could not read pending Google receipts")
		} else if len(receipts) != 0 {
			receiptsBefore = len(receipts)
			oldestReceiptTS = receipts[len(receipts)-1].TimestampMS
			for _, r := range receipts {
				openReceipts[r.MessageID] = r.Body
			}
		}
		reachedReceipt := receiptsKnown && oldestReceiptTS == 0
		ensureSnapshot := func() (ok bool, abort bool) {
			if !pull.historyEnabled() || snapshot != nil || len(messages) == 0 {
				return true, false
			}
			var lookupErr error
			if lookup, hasLookup := pull.gm.(historyConversationClient); hasLookup {
				snapshot, lookupErr = lookup.getHistoryConversation(thread)
			}
			if lookupErr != nil || snapshot.GetConversationID() != thread {
				a.deferPendingGoogleThread(thread, now, time.Minute)
				if lookupErr != nil {
					a.HandleGoogleAuthExpiredError(lookupErr)
					a.Logger.Debug().Err(lookupErr).Str("conv_id", thread).Msg("Pending Google conversation lookup failed")
					return false, true
				}
				return false, false
			}
			return true, false
		}
		snapshotAborted := false
		snapshotFailed := false
		for page := 0; page < googlePendingPageLimit; page++ {
			if !a.Connected.Load() || !pull.stillCurrent() {
				return
			}
			result, err := pull.gm.FetchMessages(thread, googlePendingPageSize, cursor)
			if err != nil {
				a.deferPendingGoogleThread(thread, now, time.Minute)
				a.HandleGoogleAuthExpiredError(err)
				a.Logger.Debug().Err(err).Str("conv_id", thread).Msg("Pending Google text pull failed")
				didFetch = false
				break
			}
			pageStart := len(messages)
			for _, msg := range result.GetMessages() {
				if msg.GetConversationID() == thread {
					messages = append(messages, msg)
				}
			}
			cursor = result.GetCursor()
			pageMessages := messages[pageStart:]
			exhausted := cursor == nil || len(result.GetMessages()) == 0
			if !coveredLocalBoundary && (len(local) != 0 && len(pageMessages) != 0 &&
				reconcileBatchReachedLocalBoundary(pageMessages, local[0].TimestampMS, local[0].MessageID)) {
				coveredLocalBoundary = true
			}
			if !reachedReceipt && receiptsKnown {
				for _, msg := range pageMessages {
					if len(openReceipts) > 0 && msg.GetTmpID() != "" {
						dbMsg := legacyGoogleMessage(msg)
						if dbMsg.IsFromMe && dbMsg.Body != "" && dbMsg.MediaID == "" && dbMsg.MimeType == "" {
							if pendingID, rerr := a.Store.ResolveGoogleTmpAlias(thread, msg.GetTmpID()); rerr == nil {
								if wantBody, exists := openReceipts[pendingID]; exists && wantBody == dbMsg.Body {
									delete(openReceipts, pendingID)
								}
							}
						}
					}
					if msg.GetTimestamp()/1000 <= oldestReceiptTS-db.GooglePendingTrailingClockMS {
						reachedReceipt = true
						break
					}
				}
				if len(openReceipts) == 0 {
					reachedReceipt = true
				}
			}
			if exhausted {
				coveredLocalBoundary = true
				break
			}
			if coveredLocalBoundary && reachedReceipt {
				break
			}
			// Look up the v2 conversation snapshot before fetching page two so
			// a page-two failure can still process and settle page one's echo.
			if page+1 < googlePendingPageLimit && len(messages) != 0 {
				ok, abort := ensureSnapshot()
				if abort {
					snapshotAborted = true
					break
				}
				if !ok {
					snapshotFailed = true
					break
				}
			}
		}
		if snapshotAborted || !a.Connected.Load() || !pull.stillCurrent() {
			return
		}
		if snapshotFailed {
			continue
		}
		if len(messages) != 0 {
			ok, abort := ensureSnapshot()
			if abort {
				return
			}
			if !ok {
				continue
			}
		}
		changed := false
		writeFailed := false
		for _, msg := range oldestFirst(messages) {
			if !pull.stillCurrent() {
				return
			}
			dbMsg := legacyGoogleMessage(msg)
			if coveredLocalBoundary {
				// Commit oldest to newest. Never checkpoint rows above a failed write.
				if err := offerPendingGoogleHistory(pull, thread, snapshot, msg); err != nil {
					writeFailed = true
					break
				}
				if db.IsEmptyStubMessage(dbMsg) {
					continue
				}
				res, err := a.Store.StoreGoogleMessageAndReconcile(dbMsg, msg.GetTmpID(), true)
				if err != nil {
					a.Logger.Error().Err(err).Str("msg_id", dbMsg.MessageID).Msg("Failed to store recovered Google message")
					writeFailed = true
					break
				}
				if !pull.stillCurrent() {
					return
				}
				if err := a.Store.ClearGoogleHistoryGap(dbMsg.MessageID); err != nil {
					a.Logger.Warn().Err(err).Str("msg_id", dbMsg.MessageID).Msg("Could not clear recovered Google history gap")
				}
				if res.MessageChanged || res.MatchedPending {
					changed = true
				}
			} else {
				matched, err := a.Store.RecoverGoogleEcho(dbMsg, msg.GetTmpID(), func() error {
					return offerPendingGoogleHistory(pull, thread, snapshot, msg)
				})
				if err != nil {
					a.Logger.Warn().Err(err).Str("conv_id", thread).Msg("Could not reconcile pending Google text")
					writeFailed = true
					break
				}
				changed = changed || matched
			}
		}
		if remaining, rerr := a.Store.GooglePendingTexts(thread); rerr == nil && len(remaining) < receiptsBefore {
			// A covered-boundary write can settle a receipt without changing the row.
			changed = true
		}
		if changed {
			a.emitConversationsChange()
			a.emitMessagesChange(thread)
		}
		// Send no more queries on a failed connection. Backoff lets other
		// due threads go first on the next ready generation or tick.
		if !didFetch {
			return
		}
		if writeFailed {
			a.deferPendingGoogleThread(thread, now, time.Minute)
			continue
		}
		if remaining, rerr := a.Store.GooglePendingTexts(thread); rerr == nil && len(remaining) == 0 {
			// Nothing left to settle: drop the retry row so a quiet thread is
			// not pulled again every interval.
			if err := a.Store.ClearGooglePendingRetry(thread); err != nil {
				a.Logger.Warn().Err(err).Str("conv_id", thread).Msg("Could not clear Google pending retry")
			}
			continue
		}
		a.deferPendingGoogleThread(thread, now, 5*time.Minute)
	}
}

func offerPendingGoogleHistory(pull *googleCatchUp, thread string, snapshot *gmproto.Conversation, msg *gmproto.Message) error {
	if !pull.stillCurrent() {
		return ErrGoogleHistoryClosed
	}
	if !pull.historyEnabled() {
		return nil
	}
	err := pull.history.AppendHistoryMessage(context.Background(), thread, snapshot, msg)
	pull.record(err)
	if errors.Is(err, ErrGoogleHistoryDisabled) {
		return nil
	}
	return err
}

func (a *App) deferPendingGoogleThread(thread string, now time.Time, delay time.Duration) {
	next := time.Now().Add(delay)
	if err := a.Store.DeferGooglePendingPull(thread, now, next); err != nil {
		a.Logger.Warn().Err(err).Str("conv_id", thread).Msg("Could not defer pending Google text pull")
	}
}
