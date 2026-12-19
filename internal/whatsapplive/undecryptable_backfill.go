package whatsapplive

import (
	"context"
	"strings"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	watypes "go.mau.fi/whatsmeow/types"
	waevents "go.mau.fi/whatsmeow/types/events"
)

var sendPeerMessage = func(cli *whatsmeow.Client, ctx context.Context, message *waE2E.Message) (whatsmeow.SendResponse, error) {
	return cli.SendPeerMessage(ctx, message)
}

const (
	undecryptableBackfillBaseCount   = 20
	undecryptableBackfillMaxCount    = 50
	undecryptableBackfillPerMsgBoost = 4
	undecryptableBackfillCooldown    = time.Minute
	undecryptableBackfillMaxAttempts = 5
	undecryptableBackfillSeenCap     = 512
	undecryptableBackfillTimeout     = 15 * time.Second
)

type undecryptableBackfillState struct {
	ChatKey       string
	EarliestTSMS  int64
	MissedCount   int
	LastAttemptMS int64
	Attempts      int
	InFlight      bool
}

func (s *undecryptableBackfillState) requestCount() int {
	n := undecryptableBackfillBaseCount
	if boost := s.MissedCount * undecryptableBackfillPerMsgBoost; boost > n {
		n = boost
	}
	if n > undecryptableBackfillMaxCount {
		n = undecryptableBackfillMaxCount
	}
	return n
}

func (b *Bridge) loadUndecryptableBackfillState() error {
	b.runtimeMu.Lock()
	database := b.runtimeDB
	b.runtimeMu.Unlock()
	if database == nil {
		return nil
	}

	rows, err := database.QueryContext(
		context.Background(),
		`SELECT chat_key, earliest_ts_ms, missed_count, last_attempt_ms, attempts
		 FROM openmessage_whatsapp_undecryptable_backfill`,
	)
	if err != nil {
		return err
	}
	defer rows.Close()

	loaded := map[string]*undecryptableBackfillState{}
	for rows.Next() {
		var st undecryptableBackfillState
		if err := rows.Scan(&st.ChatKey, &st.EarliestTSMS, &st.MissedCount, &st.LastAttemptMS, &st.Attempts); err != nil {
			return err
		}
		st.ChatKey = strings.TrimSpace(st.ChatKey)
		if st.ChatKey == "" {
			continue
		}
		cp := st
		loaded[cp.ChatKey] = &cp
	}
	if err := rows.Err(); err != nil {
		return err
	}

	b.mu.Lock()
	b.pendingUndecryptableBackfill = loaded
	b.mu.Unlock()
	return nil
}

func (b *Bridge) syncUndecryptableBackfillDB(chatKey string) {
	if chatKey == "" {
		return
	}
	b.undecryptableBackfillDBMu.Lock()
	defer b.undecryptableBackfillDBMu.Unlock()

	b.runtimeMu.Lock()
	database := b.runtimeDB
	b.runtimeMu.Unlock()
	if database == nil {
		return
	}

	b.mu.RLock()
	st := b.pendingUndecryptableBackfill[chatKey]
	var snapshot *undecryptableBackfillState
	if st != nil {
		cp := *st
		snapshot = &cp
	}
	b.mu.RUnlock()

	if snapshot == nil {
		if _, err := database.ExecContext(
			context.Background(),
			`DELETE FROM openmessage_whatsapp_undecryptable_backfill WHERE chat_key = ?`,
			chatKey,
		); err != nil {
			b.logger.Warn().
				Err(err).
				Str("chat_key", chatKey).
				Msg("Failed to clear persisted WhatsApp undecryptable backfill marker")
		}
		return
	}
	if _, err := database.ExecContext(
		context.Background(),
		`INSERT INTO openmessage_whatsapp_undecryptable_backfill
		 (chat_key, earliest_ts_ms, missed_count, last_attempt_ms, attempts)
		 VALUES (?, ?, ?, ?, ?)
		 ON CONFLICT(chat_key) DO UPDATE SET
		     earliest_ts_ms = excluded.earliest_ts_ms,
		     missed_count = excluded.missed_count,
		     last_attempt_ms = excluded.last_attempt_ms,
		     attempts = excluded.attempts`,
		snapshot.ChatKey, snapshot.EarliestTSMS, snapshot.MissedCount, snapshot.LastAttemptMS, snapshot.Attempts,
	); err != nil {
		b.logger.Warn().
			Err(err).
			Str("chat_key", chatKey).
			Msg("Failed to persist WhatsApp undecryptable backfill marker")
	}
}

func isBackfillableWhatsAppChat(chatJID watypes.JID) bool {
	if chatJID.IsEmpty() {
		return false
	}
	switch chatJID.Server {
	case watypes.BroadcastServer, watypes.NewsletterServer:
		return false
	default:
		return true
	}
}

func (b *Bridge) handleUndecryptableMessage(evt *waevents.UndecryptableMessage) {
	if evt == nil {
		return
	}
	if evt.IsUnavailable && evt.UnavailableType == waevents.UnavailableTypeViewOnce {
		return
	}
	chatJID := b.normalizeConversationJID(evt.Info.Chat).ToNonAD()
	if !isBackfillableWhatsAppChat(chatJID) {
		return
	}
	msgID := strings.TrimSpace(string(evt.Info.ID))
	if msgID == "" {
		return
	}
	chatKey := chatJID.String()
	seenKey := chatKey + "|" + msgID
	tsMS := evt.Info.Timestamp.UnixMilli()

	var snapshot undecryptableBackfillState
	changed := false

	b.mu.Lock()
	if b.pendingUndecryptableBackfill == nil {
		b.pendingUndecryptableBackfill = map[string]*undecryptableBackfillState{}
	}
	if b.undecryptableBackfillSeen == nil {
		b.undecryptableBackfillSeen = map[string]struct{}{}
	}
	_, alreadySeen := b.undecryptableBackfillSeen[seenKey]
	if !alreadySeen {
		if len(b.undecryptableBackfillSeen) >= undecryptableBackfillSeenCap {
			clear(b.undecryptableBackfillSeen)
		}
		b.undecryptableBackfillSeen[seenKey] = struct{}{}
	}

	st := b.pendingUndecryptableBackfill[chatKey]
	if st == nil {
		st = &undecryptableBackfillState{
			ChatKey:      chatKey,
			EarliestTSMS: tsMS,
			MissedCount:  1,
		}
		b.pendingUndecryptableBackfill[chatKey] = st
		changed = true
	} else {
		if tsMS > 0 && (st.EarliestTSMS == 0 || tsMS < st.EarliestTSMS) {
			st.EarliestTSMS = tsMS
			changed = true
		}
		if !alreadySeen {
			st.MissedCount++
			changed = true
		}
	}
	snapshot = *st
	b.mu.Unlock()

	if changed {
		b.syncUndecryptableBackfillDB(chatKey)
		b.logger.Warn().
			Str("chat_jid", chatKey).
			Str("msg_id", msgID).
			Bool("is_unavailable", evt.IsUnavailable).
			Int("missed_count", snapshot.MissedCount).
			Msg("Recorded undecryptable WhatsApp message for backfill on next message")
	}
}

func (b *Bridge) maybeTriggerUndecryptableBackfill(source *whatsmeow.Client, chatJID watypes.JID, evt *waevents.Message) {
	if evt == nil || evt.Message == nil {
		return
	}
	msgID := strings.TrimSpace(string(evt.Info.ID))
	if msgID == "" || evt.Info.Timestamp.IsZero() {
		return
	}
	if extractReactionMessage(evt.Message) != nil || extractProtocolMessage(evt.Message) != nil || hasEncryptedReactionMessage(evt.Message) {
		return
	}

	normKey := chatJID.ToNonAD().String()
	rawKey := evt.Info.Chat.ToNonAD().String()

	now := time.Now()
	nowMS := now.UnixMilli()

	var (
		matchedKey string
		count      int
		snapshot   undecryptableBackfillState
		shouldDrop bool
	)

	cli := source
	if cli == nil {
		b.mu.RLock()
		cli = b.client
		b.mu.RUnlock()
	}
	if cli == nil {
		return
	}

	b.mu.Lock()
	var st *undecryptableBackfillState
	if normKey != "" {
		if cand := b.pendingUndecryptableBackfill[normKey]; cand != nil {
			st = cand
			matchedKey = normKey
		}
	}
	if st == nil && rawKey != "" && rawKey != normKey {
		if cand := b.pendingUndecryptableBackfill[rawKey]; cand != nil {
			st = cand
			matchedKey = rawKey
		}
	}
	if st == nil || st.InFlight {
		b.mu.Unlock()
		return
	}
	if st.Attempts >= undecryptableBackfillMaxAttempts {
		delete(b.pendingUndecryptableBackfill, matchedKey)
		shouldDrop = true
		b.mu.Unlock()
		if shouldDrop {
			b.syncUndecryptableBackfillDB(matchedKey)
		}
		return
	}
	if st.LastAttemptMS > 0 && now.Sub(time.UnixMilli(st.LastAttemptMS)) < undecryptableBackfillCooldown {
		b.mu.Unlock()
		return
	}

	st.InFlight = true
	st.LastAttemptMS = nowMS
	st.Attempts++
	count = st.requestCount()
	snapshot = *st
	b.mu.Unlock()

	anchorChat := evt.Info.Chat.ToNonAD()
	if anchorChat.IsEmpty() {
		anchorChat = chatJID.ToNonAD()
	}
	anchorInfo := &watypes.MessageInfo{
		MessageSource: watypes.MessageSource{
			Chat:     anchorChat,
			Sender:   watypes.EmptyJID,
			IsFromMe: evt.Info.IsFromMe,
			IsGroup:  evt.Info.IsGroup,
		},
		ID:        watypes.MessageID(msgID),
		Timestamp: evt.Info.Timestamp,
	}
	if !evt.Info.IsFromMe && !evt.Info.Sender.IsEmpty() {
		anchorInfo.Sender = evt.Info.Sender.ToNonAD()
	}

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), undecryptableBackfillTimeout)
		defer cancel()
		if _, err := sendPeerMessage(cli, ctx, cli.BuildHistorySyncRequest(anchorInfo, count)); err != nil {
			b.logger.Warn().
				Err(err).
				Str("chat_jid", anchorChat.String()).
				Str("anchor_msg_id", msgID).
				Int("attempt", snapshot.Attempts).
				Msg("Failed to request WhatsApp history sync backfill after undecryptable message")
			b.releaseUndecryptableBackfill(matchedKey, false, snapshot)
			return
		}
		b.logger.Info().
			Str("chat_jid", anchorChat.String()).
			Str("anchor_msg_id", msgID).
			Int("count", count).
			Int("missed_count", snapshot.MissedCount).
			Msg("Requested WhatsApp history sync backfill after undecryptable message")
		b.releaseUndecryptableBackfill(matchedKey, true, snapshot)
	}()
}

func (b *Bridge) releaseUndecryptableBackfill(chatKey string, succeeded bool, attemptSnapshot undecryptableBackfillState) {
	changed := false
	b.mu.Lock()
	st := b.pendingUndecryptableBackfill[chatKey]
	if st != nil {
		st.InFlight = false
		if succeeded && st.MissedCount <= attemptSnapshot.MissedCount {
			delete(b.pendingUndecryptableBackfill, chatKey)
			changed = true
		} else if succeeded {
			st.MissedCount -= attemptSnapshot.MissedCount
			st.Attempts = 0
			st.LastAttemptMS = 0
			changed = true
		} else if st.Attempts >= undecryptableBackfillMaxAttempts {
			delete(b.pendingUndecryptableBackfill, chatKey)
			changed = true
		} else {
			changed = true
		}
	}
	b.mu.Unlock()

	if changed {
		b.syncUndecryptableBackfillDB(chatKey)
	}
}
