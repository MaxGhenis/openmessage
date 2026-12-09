package app

import (
	"context"
	"errors"
	"time"

	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"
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
		didFetch := true
		coveredLocalBoundary := false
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
			if cursor == nil || len(result.GetMessages()) == 0 ||
				(len(local) != 0 && len(pageMessages) != 0 &&
					reconcileBatchReachedLocalBoundary(pageMessages, local[0].TimestampMS, local[0].MessageID)) {
				coveredLocalBoundary = true
				break
			}
		}
		if !a.Connected.Load() || !pull.stillCurrent() {
			return
		}
		var snapshot *gmproto.Conversation
		if pull.history != nil && len(messages) != 0 {
			// Pending recovery can get here before v2 knows this thread. A
			// message-only frame can be acknowledged by raw ingest without
			// ever being placed in v2 history. Do not settle without context.
			if !didFetch {
				return
			}
			if lookup, ok := pull.gm.(historyConversationClient); ok {
				snapshot, err = lookup.getHistoryConversation(thread)
			}
			if err != nil || snapshot.GetConversationID() != thread {
				a.deferPendingGoogleThread(thread, now, time.Minute)
				if err != nil {
					a.HandleGoogleAuthExpiredError(err)
					a.Logger.Debug().Err(err).Str("conv_id", thread).Msg("Pending Google conversation lookup failed")
					return
				}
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
				if err := a.storeMessage(msg); err != nil {
					writeFailed = true
					break
				}
				if !pull.stillCurrent() {
					return
				}
				if err := a.Store.AdvanceConversationRecency(dbMsg); err != nil {
					a.Logger.Warn().Err(err).Str("conv_id", thread).Msg("Could not advance recovered Google conversation")
				}
				if err := a.Store.ClearGoogleHistoryGap(dbMsg.MessageID); err != nil {
					a.Logger.Warn().Err(err).Str("msg_id", dbMsg.MessageID).Msg("Could not clear recovered Google history gap")
				}
				changed = true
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
		a.deferPendingGoogleThread(thread, now, 5*time.Minute)
	}
}

func offerPendingGoogleHistory(pull *googleCatchUp, thread string, snapshot *gmproto.Conversation, msg *gmproto.Message) error {
	if !pull.stillCurrent() {
		return ErrGoogleHistoryClosed
	}
	if pull.history == nil {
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
