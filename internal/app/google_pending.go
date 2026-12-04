package app

import (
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
		local, err := a.Store.GetMessagesByConversation(thread, 1)
		if err != nil {
			a.Logger.Warn().Err(err).Str("conv_id", thread).Msg("Could not read pending text pull boundary")
			continue
		}
		var cursor *gmproto.Cursor
		var messages []*gmproto.Message
		didFetch := true
		coveredLocalBoundary := len(local) == 0
		for page := 0; page < googlePendingPageLimit; page++ {
			if !a.Connected.Load() || !pull.stillCurrent() {
				return
			}
			result, err := pull.gm.FetchMessages(thread, googlePendingPageSize, cursor)
			if err != nil {
				a.HandleGoogleAuthExpiredError(err)
				a.Logger.Debug().Err(err).Str("conv_id", thread).Msg("Pending Google text pull failed")
				didFetch = false
				break
			}
			for _, msg := range result.GetMessages() {
				if msg.GetConversationID() == thread {
					messages = append(messages, msg)
				}
			}
			if len(local) != 0 && reconcileBatchReachedLocalBoundary(result.GetMessages(), local[0].TimestampMS, local[0].MessageID) {
				coveredLocalBoundary = true
			}
			cursor = result.GetCursor()
			if cursor == nil || len(result.GetMessages()) == 0 {
				coveredLocalBoundary = true
				break
			}
		}
		if !a.Connected.Load() || !pull.stillCurrent() {
			return
		}
		// Don't advance the local history boundary if a busy thread exceeds
		// the page budget before we reach already-stored history.
		if coveredLocalBoundary {
			for _, msg := range oldestFirst(messages) {
				pull.storeMessage(thread, nil, msg)
			}
			if len(messages) != 0 {
				a.emitMessagesChange(thread)
			}
		}
		// If a request was unanswered, the fail-fast client must not pull more
		// threads. Leave this thread due for the next ready polling interval.
		if !didFetch {
			return
		}
		if err := a.Store.DeferGooglePendingPull(thread, now, now.Add(5*time.Minute)); err != nil {
			a.Logger.Warn().Err(err).Str("conv_id", thread).Msg("Could not defer pending Google text pull")
		}
	}
}
