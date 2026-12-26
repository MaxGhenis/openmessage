package whatsapplive

import (
	"context"
	"database/sql"
	"encoding/json"
	"sort"
	"strings"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	watypes "go.mau.fi/whatsmeow/types"
	waevents "go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"

	"github.com/maxghenis/openmessage/internal/bridge"
)

var sendPeerMessage = func(cli *whatsmeow.Client, ctx context.Context, message *waE2E.Message) (whatsmeow.SendResponse, error) {
	return cli.SendPeerMessage(ctx, message)
}

const (
	undecryptableBackfillBaseCount        = 20
	undecryptableBackfillMaxCount         = 50
	undecryptableBackfillPerMsgBoost      = 4
	undecryptableBackfillCooldown         = time.Minute
	undecryptableBackfillMaxAttempts      = 5
	undecryptableBackfillSeenCap          = 512
	undecryptableBackfillMaxMissedPerChat = 256
	undecryptableBackfillTimeout          = 15 * time.Second
)

type undecryptableBackfillState struct {
	ChatKey                string
	EarliestTSMS           int64
	LatestTSMS             int64
	MissedCount            int
	Missed                 map[string]int64
	LastAttemptMS          int64
	Attempts               int
	InFlight               bool
	inFlightCovered        map[string]struct{}
	inFlightEvictedCovered int
	inFlightEvictedZeroIDs map[string]struct{}
	evictedZeroIDs         map[string]struct{}
}

type undecryptableBackfillAttempt struct {
	Attempts        int
	MissedCount     int
	AnchorTS        int64
	CoveredIDs      []string
	UncappedCovered int
}

func (s *undecryptableBackfillState) clone() *undecryptableBackfillState {
	if s == nil {
		return nil
	}
	cp := *s
	if len(s.Missed) > 0 {
		cp.Missed = make(map[string]int64, len(s.Missed))
		for id, ts := range s.Missed {
			cp.Missed[id] = ts
		}
	} else {
		cp.Missed = nil
	}
	cp.inFlightCovered = nil
	cp.inFlightEvictedCovered = 0
	cp.inFlightEvictedZeroIDs = nil
	cp.evictedZeroIDs = nil
	return &cp
}

func (s *undecryptableBackfillState) recomputeTimestamps() {
	prevEarliest := s.EarliestTSMS
	prevLatest := s.LatestTSMS
	if prevLatest == 0 {
		prevLatest = prevEarliest
	}
	hasUntracked := s.MissedCount > len(s.Missed)

	if len(s.Missed) == 0 {
		if hasUntracked {
			s.EarliestTSMS = prevEarliest
			s.LatestTSMS = prevLatest
		} else {
			s.EarliestTSMS = 0
			s.LatestTSMS = 0
		}
		return
	}
	var earliest, latest int64
	for _, ts := range s.Missed {
		if ts <= 0 {
			continue
		}
		if earliest == 0 || ts < earliest {
			earliest = ts
		}
		if ts > latest {
			latest = ts
		}
	}
	if hasUntracked {
		if prevEarliest > 0 && (earliest == 0 || prevEarliest < earliest) {
			earliest = prevEarliest
		}
		if prevLatest > latest {
			latest = prevLatest
		}
	}
	s.EarliestTSMS = earliest
	s.LatestTSMS = latest
}

func (s *undecryptableBackfillState) evictOldestMissed() (string, int64) {
	if len(s.Missed) == 0 {
		return "", 0
	}
	var oldestID string
	var oldestTS int64
	first := true
	for id, ts := range s.Missed {
		if first || ts < oldestTS || (ts == oldestTS && id < oldestID) {
			oldestID = id
			oldestTS = ts
			first = false
		}
	}
	if oldestID != "" {
		delete(s.Missed, oldestID)
	}
	return oldestID, oldestTS
}

func (s *undecryptableBackfillState) noteEvicted(evictedID string, evictedTS int64) {
	if evictedID == "" {
		return
	}
	if evictedTS == 0 {
		if s.evictedZeroIDs == nil {
			s.evictedZeroIDs = map[string]struct{}{}
		}
		if len(s.evictedZeroIDs) < undecryptableBackfillMaxMissedPerChat {
			s.evictedZeroIDs[evictedID] = struct{}{}
		}
	}
	if _, inFlight := s.inFlightCovered[evictedID]; inFlight {
		delete(s.inFlightCovered, evictedID)
		s.inFlightEvictedCovered++
		if evictedTS == 0 {
			if s.inFlightEvictedZeroIDs == nil {
				s.inFlightEvictedZeroIDs = map[string]struct{}{}
			}
			s.inFlightEvictedZeroIDs[evictedID] = struct{}{}
		}
	}
}

// selectCoveredMisses identifies all pending misses covered by a single capped
// backfill request anchored at anchorTS. WhatsApp's HistorySyncOnDemandRequest
// only accepts a live message anchor and returns up to undecryptableBackfillMaxCount
// (50) messages immediately preceding it, so a subsequent live-message anchor
// cannot reach misses older than that 50-message backward window. Misses strictly
// older than anchorTS (or with unknown timestamp 0) and any untracked/evicted
// misses are therefore marked covered by this anchor attempt.
func (s *undecryptableBackfillState) selectCoveredMisses(anchorTS int64) ([]string, int) {
	type missedItem struct {
		id string
		ts int64
	}
	items := make([]missedItem, 0, len(s.Missed))
	for id, ts := range s.Missed {
		if ts == 0 || ts < anchorTS {
			items = append(items, missedItem{id: id, ts: ts})
		}
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].ts != items[j].ts {
			return items[i].ts > items[j].ts
		}
		return items[i].id > items[j].id
	})
	coveredIDs := make([]string, len(items))
	for i, item := range items {
		coveredIDs[i] = item.id
	}
	uncapped := 0
	if extra := s.MissedCount - len(s.Missed); extra > 0 {
		uncapped = extra
	}
	return coveredIDs, uncapped
}

func (s *undecryptableBackfillState) requestCount() int {
	if s.Attempts > 1 {
		return undecryptableBackfillMaxCount
	}
	n := undecryptableBackfillBaseCount
	if boost := s.MissedCount * undecryptableBackfillPerMsgBoost; boost > n {
		n = boost
	}
	if n > undecryptableBackfillMaxCount {
		n = undecryptableBackfillMaxCount
	}
	return n
}

func ensureUndecryptableBackfillColumns(database *sql.DB) error {
	rows, err := database.QueryContext(
		context.Background(),
		`PRAGMA table_info(openmessage_whatsapp_undecryptable_backfill)`,
	)
	if err != nil {
		return err
	}
	cols := map[string]bool{}
	for rows.Next() {
		var (
			cid        int
			name       string
			colType    string
			notNull    int
			defaultVal sql.NullString
			pk         int
		)
		if err := rows.Scan(&cid, &name, &colType, &notNull, &defaultVal, &pk); err != nil {
			_ = rows.Close()
			return err
		}
		cols[name] = true
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()

	if !cols["latest_ts_ms"] {
		if _, err := database.ExecContext(
			context.Background(),
			`ALTER TABLE openmessage_whatsapp_undecryptable_backfill ADD COLUMN latest_ts_ms INTEGER NOT NULL DEFAULT 0`,
		); err != nil {
			return err
		}
	}
	if !cols["missed_json"] {
		if _, err := database.ExecContext(
			context.Background(),
			`ALTER TABLE openmessage_whatsapp_undecryptable_backfill ADD COLUMN missed_json TEXT NOT NULL DEFAULT ''`,
		); err != nil {
			return err
		}
	}
	return nil
}

func (b *Bridge) loadUndecryptableBackfillState() error {
	b.runtimeMu.Lock()
	defer b.runtimeMu.Unlock()
	if b.runtimeDB == nil {
		return nil
	}
	if err := ensureUndecryptableBackfillColumns(b.runtimeDB); err != nil {
		return err
	}

	rows, err := b.runtimeDB.QueryContext(
		context.Background(),
		`SELECT chat_key, earliest_ts_ms, latest_ts_ms, missed_count, missed_json, last_attempt_ms, attempts
		 FROM openmessage_whatsapp_undecryptable_backfill`,
	)
	if err != nil {
		return err
	}
	defer rows.Close()

	loaded := map[string]*undecryptableBackfillState{}
	for rows.Next() {
		var (
			st         undecryptableBackfillState
			missedJSON string
		)
		if err := rows.Scan(
			&st.ChatKey,
			&st.EarliestTSMS,
			&st.LatestTSMS,
			&st.MissedCount,
			&missedJSON,
			&st.LastAttemptMS,
			&st.Attempts,
		); err != nil {
			return err
		}
		st.ChatKey = strings.TrimSpace(st.ChatKey)
		if st.ChatKey == "" {
			continue
		}
		if strings.TrimSpace(missedJSON) != "" {
			var decoded map[string]int64
			if err := json.Unmarshal([]byte(missedJSON), &decoded); err != nil {
				b.logger.Warn().
					Err(err).
					Str("chat_key", st.ChatKey).
					Msg("Failed to decode persisted WhatsApp undecryptable missed IDs")
			} else if len(decoded) > 0 {
				st.Missed = decoded
				if st.MissedCount < len(st.Missed) {
					st.MissedCount = len(st.Missed)
				}
				st.recomputeTimestamps()
			}
		}
		if st.LatestTSMS == 0 && st.EarliestTSMS > 0 {
			st.LatestTSMS = st.EarliestTSMS
		}
		if st.MissedCount <= 0 && len(st.Missed) == 0 {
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

	b.mu.RLock()
	closed := b.closed
	var snapshot *undecryptableBackfillState
	if !closed {
		snapshot = b.pendingUndecryptableBackfill[chatKey].clone()
	}
	b.mu.RUnlock()
	if closed {
		return
	}

	var missedJSON string
	if snapshot != nil && len(snapshot.Missed) > 0 {
		encoded, err := json.Marshal(snapshot.Missed)
		if err != nil {
			b.logger.Warn().
				Err(err).
				Str("chat_key", chatKey).
				Msg("Failed to encode WhatsApp undecryptable missed IDs")
		} else {
			missedJSON = string(encoded)
		}
	}

	b.runtimeMu.Lock()
	defer b.runtimeMu.Unlock()
	if b.runtimeDB == nil {
		return
	}

	if snapshot == nil {
		if _, err := b.runtimeDB.ExecContext(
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
	persistedAttempts := snapshot.Attempts
	if snapshot.InFlight && persistedAttempts > 0 {
		persistedAttempts--
	}
	if _, err := b.runtimeDB.ExecContext(
		context.Background(),
		`INSERT INTO openmessage_whatsapp_undecryptable_backfill
		 (chat_key, earliest_ts_ms, latest_ts_ms, missed_count, missed_json, last_attempt_ms, attempts)
		 VALUES (?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(chat_key) DO UPDATE SET
		     earliest_ts_ms = excluded.earliest_ts_ms,
		     latest_ts_ms = excluded.latest_ts_ms,
		     missed_count = excluded.missed_count,
		     missed_json = excluded.missed_json,
		     last_attempt_ms = excluded.last_attempt_ms,
		     attempts = excluded.attempts`,
		snapshot.ChatKey,
		snapshot.EarliestTSMS,
		snapshot.LatestTSMS,
		snapshot.MissedCount,
		missedJSON,
		snapshot.LastAttemptMS,
		persistedAttempts,
	); err != nil {
		b.logger.Warn().
			Err(err).
			Str("chat_key", chatKey).
			Msg("Failed to persist WhatsApp undecryptable backfill marker")
	}
}

func (b *Bridge) clearUndecryptableBackfillDB() {
	b.undecryptableBackfillDBMu.Lock()
	defer b.undecryptableBackfillDBMu.Unlock()

	b.mu.RLock()
	closed := b.closed
	b.mu.RUnlock()
	if closed {
		return
	}

	b.runtimeMu.Lock()
	defer b.runtimeMu.Unlock()
	if b.runtimeDB == nil {
		return
	}
	if _, err := b.runtimeDB.ExecContext(
		context.Background(),
		`DELETE FROM openmessage_whatsapp_undecryptable_backfill`,
	); err != nil {
		b.logger.Warn().
			Err(err).
			Msg("Failed to clear persisted WhatsApp undecryptable backfill markers")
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
	b.handleUndecryptableMessageWithSource(nil, evt)
}

func (b *Bridge) handleUndecryptableMessageWithSource(source *whatsmeow.Client, evt *waevents.UndecryptableMessage) {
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
	if tsMS < 0 {
		tsMS = 0
	}

	var missedCount int
	changed := false

	b.mu.Lock()
	if b.closed || (source != nil && b.client != source) {
		b.mu.Unlock()
		return
	}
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
			LatestTSMS:   tsMS,
			MissedCount:  1,
			Missed:       map[string]int64{msgID: tsMS},
		}
		b.pendingUndecryptableBackfill[chatKey] = st
		changed = true
	} else {
		if st.Missed == nil {
			st.Missed = map[string]int64{}
		}
		if prevTS, exists := st.Missed[msgID]; exists {
			if tsMS > 0 && prevTS != tsMS {
				st.Missed[msgID] = tsMS
				st.recomputeTimestamps()
				changed = true
			}
		} else if !alreadySeen {
			if len(st.Missed) >= undecryptableBackfillMaxMissedPerChat {
				evictedID, evictedTS := st.evictOldestMissed()
				st.noteEvicted(evictedID, evictedTS)
			}
			st.Missed[msgID] = tsMS
			st.MissedCount++
			st.recomputeTimestamps()
			changed = true
		} else if tsMS > 0 {
			if _, wasEvictedZero := st.evictedZeroIDs[msgID]; wasEvictedZero {
				delete(st.evictedZeroIDs, msgID)
				if _, wasInFlightEvictedZero := st.inFlightEvictedZeroIDs[msgID]; wasInFlightEvictedZero {
					delete(st.inFlightEvictedZeroIDs, msgID)
					if st.inFlightEvictedCovered > 0 {
						st.inFlightEvictedCovered--
					}
					if st.inFlightCovered == nil {
						st.inFlightCovered = map[string]struct{}{}
					}
					st.inFlightCovered[msgID] = struct{}{}
				}
				if len(st.Missed) >= undecryptableBackfillMaxMissedPerChat {
					evictedID, evictedTS := st.evictOldestMissed()
					st.noteEvicted(evictedID, evictedTS)
				}
				st.Missed[msgID] = tsMS
				st.recomputeTimestamps()
				changed = true
			}
		}
	}
	missedCount = st.MissedCount
	b.mu.Unlock()

	if changed {
		b.syncUndecryptableBackfillDB(chatKey)
		b.logger.Warn().
			Str("chat_jid", chatKey).
			Str("msg_id", msgID).
			Bool("is_unavailable", evt.IsUnavailable).
			Int("missed_count", missedCount).
			Msg("Recorded undecryptable WhatsApp message for backfill on next message")
	}
}

func (b *Bridge) isEligibleUndecryptableBackfillAnchor(chatJID watypes.JID, evt *waevents.Message) bool {
	if evt == nil || evt.Message == nil {
		return false
	}
	if evt.Info.IsGroup && b.shouldSuppressLeftGroup(waConversationID(chatJID)) {
		return false
	}
	if extractReactionMessage(evt.Message) != nil || extractProtocolMessage(evt.Message) != nil || hasEncryptedReactionMessage(evt.Message) {
		return false
	}
	body := extractMessageBody(evt.Message)
	return !bridge.IsReadReceiptPlaceholderBody(body)
}

func (b *Bridge) maybeTriggerUndecryptableBackfill(source *whatsmeow.Client, chatJID watypes.JID, evt *waevents.Message) {
	if evt == nil || evt.Message == nil {
		return
	}
	msgID := strings.TrimSpace(string(evt.Info.ID))
	if msgID == "" || evt.Info.Timestamp.IsZero() {
		return
	}
	eligibleAnchor := b.isEligibleUndecryptableBackfillAnchor(chatJID, evt)

	normChat := chatJID.ToNonAD()
	rawChat := evt.Info.Chat.ToNonAD()
	normKey := normChat.String()
	rawKey := rawChat.String()

	lookupCli := source
	if lookupCli == nil {
		b.mu.RLock()
		lookupCli = b.client
		b.mu.RUnlock()
	}
	var lidChat watypes.JID
	pnChat := normChat
	if pnChat.Server != watypes.DefaultUserServer && rawChat.Server == watypes.DefaultUserServer {
		pnChat = rawChat
	}
	if pnChat.Server == watypes.DefaultUserServer {
		lidChat = b.lidForPhoneJID(lookupCli, context.Background(), pnChat).ToNonAD()
	}
	lidKey := ""
	if !lidChat.IsEmpty() && lidChat.String() != normKey && lidChat.String() != rawKey {
		lidKey = lidChat.String()
	}

	now := time.Now()
	nowMS := now.UnixMilli()
	anchorTS := evt.Info.Timestamp.UnixMilli()

	var (
		matchedKey  string
		count       int
		attempt     undecryptableBackfillAttempt
		cli         *whatsmeow.Client
		needsDBSync bool
		trigger     bool
	)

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
	if st == nil && lidKey != "" {
		if cand := b.pendingUndecryptableBackfill[lidKey]; cand != nil {
			st = cand
			matchedKey = lidKey
		}
	}
	if st == nil {
		b.mu.Unlock()
		return
	}

	delete(st.evictedZeroIDs, msgID)
	_, wasMissed := st.Missed[msgID]
	if wasMissed {
		delete(st.Missed, msgID)
		if st.MissedCount > 0 {
			st.MissedCount--
		}
		st.recomputeTimestamps()
		needsDBSync = true
		if st.MissedCount <= 0 && len(st.Missed) == 0 && !st.InFlight {
			delete(b.pendingUndecryptableBackfill, matchedKey)
			b.mu.Unlock()
			b.syncUndecryptableBackfillDB(matchedKey)
			return
		}
	}

	if eligibleAnchor && !st.InFlight {
		targetTS := st.LatestTSMS
		if targetTS == 0 {
			targetTS = st.EarliestTSMS
		}
		anchorAfterMisses := targetTS == 0 || anchorTS > targetTS
		if anchorAfterMisses {
			if st.Attempts >= undecryptableBackfillMaxAttempts {
				delete(b.pendingUndecryptableBackfill, matchedKey)
				needsDBSync = true
			} else if st.LastAttemptMS == 0 || now.Sub(time.UnixMilli(st.LastAttemptMS)) >= undecryptableBackfillCooldown {
				cli = source
				if cli == nil {
					cli = b.client
				}
				if cli != nil {
					st.InFlight = true
					st.LastAttemptMS = nowMS
					st.Attempts++
					count = st.requestCount()
					coveredIDs, uncapped := st.selectCoveredMisses(anchorTS)
					st.inFlightCovered = make(map[string]struct{}, len(coveredIDs))
					for _, id := range coveredIDs {
						st.inFlightCovered[id] = struct{}{}
					}
					st.inFlightEvictedCovered = 0
					st.inFlightEvictedZeroIDs = nil
					attempt = undecryptableBackfillAttempt{
						Attempts:        st.Attempts,
						MissedCount:     st.MissedCount,
						AnchorTS:        anchorTS,
						CoveredIDs:      coveredIDs,
						UncappedCovered: uncapped,
					}
					trigger = true
				}
			}
		}
	}
	b.mu.Unlock()

	if !trigger {
		if needsDBSync {
			b.syncUndecryptableBackfillDB(matchedKey)
		}
		return
	}

	// Build distinct target chat JIDs: prefer normalized PN JID first when
	// available, then raw JID or known LID if different, because WhatsApp's
	// primary device may index HistorySyncOnDemandRequest by either space.
	var targetChats []watypes.JID
	addTargetChat := func(jid watypes.JID) {
		jid = jid.ToNonAD()
		if jid.IsEmpty() {
			return
		}
		for _, existing := range targetChats {
			if existing.String() == jid.String() {
				return
			}
		}
		targetChats = append(targetChats, jid)
	}
	addTargetChat(normChat)
	addTargetChat(rawChat)
	addTargetChat(lidChat)
	if len(targetChats) == 0 {
		b.releaseUndecryptableBackfill(matchedKey, false, attempt)
		return
	}

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), undecryptableBackfillTimeout)
		defer cancel()
		var sentTargets []string
		var lastErr error
		for _, targetChat := range targetChats {
			anchorInfo := &watypes.MessageInfo{
				MessageSource: watypes.MessageSource{
					Chat:     targetChat,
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
			req := cli.BuildHistorySyncRequest(anchorInfo, count)
			if hsReq := req.GetProtocolMessage().GetPeerDataOperationRequestMessage().GetHistorySyncOnDemandRequest(); hsReq != nil {
				// Current WhatsApp primary devices treat OldestMsgTimestampMS as Unix
				// milliseconds; whatsmeow's BuildHistorySyncRequest sets seconds.
				hsReq.OldestMsgTimestampMS = proto.Int64(evt.Info.Timestamp.UnixMilli())
			}
			if _, err := sendPeerMessage(cli, ctx, req); err != nil {
				lastErr = err
				b.logger.Warn().
					Err(err).
					Str("chat_jid", targetChat.String()).
					Str("anchor_msg_id", msgID).
					Int("attempt", attempt.Attempts).
					Msg("Failed to request WhatsApp history sync backfill after undecryptable message")
				continue
			}
			sentTargets = append(sentTargets, targetChat.String())
		}
		if len(sentTargets) == 0 {
			b.logger.Warn().
				Err(lastErr).
				Str("chat_key", matchedKey).
				Str("anchor_msg_id", msgID).
				Int("attempt", attempt.Attempts).
				Msg("All WhatsApp history sync backfill requests failed")
			b.releaseUndecryptableBackfill(matchedKey, false, attempt)
			return
		}
		b.logger.Info().
			Strs("chat_jids", sentTargets).
			Str("anchor_msg_id", msgID).
			Int("count", count).
			Int("missed_count", attempt.MissedCount).
			Msg("Requested WhatsApp history sync backfill after undecryptable message")
		b.releaseUndecryptableBackfill(matchedKey, true, attempt)
	}()
}

func (s *undecryptableBackfillState) removeAttemptedMisses(attempt undecryptableBackfillAttempt) {
	removed := 0
	for _, id := range attempt.CoveredIDs {
		if ts, ok := s.Missed[id]; ok {
			if attempt.AnchorTS > 0 && ts >= attempt.AnchorTS {
				continue
			}
			delete(s.Missed, id)
			removed++
		}
	}
	totalRemoved := removed + attempt.UncappedCovered + s.inFlightEvictedCovered
	if totalRemoved > 0 {
		if s.MissedCount >= totalRemoved {
			s.MissedCount -= totalRemoved
		} else {
			s.MissedCount = 0
		}
	}
	if s.MissedCount < len(s.Missed) {
		s.MissedCount = len(s.Missed)
	}
	if s.MissedCount <= len(s.Missed) {
		s.evictedZeroIDs = nil
	}
	s.recomputeTimestamps()
}

func (b *Bridge) releaseUndecryptableBackfill(chatKey string, succeeded bool, attempt undecryptableBackfillAttempt) {
	changed := false
	b.mu.Lock()
	st := b.pendingUndecryptableBackfill[chatKey]
	if st != nil {
		st.InFlight = false
		if succeeded || st.Attempts >= undecryptableBackfillMaxAttempts {
			st.removeAttemptedMisses(attempt)
			if st.MissedCount > 0 || len(st.Missed) > 0 {
				st.Attempts = 0
				st.LastAttemptMS = 0
			}
		}
		st.inFlightCovered = nil
		st.inFlightEvictedCovered = 0
		st.inFlightEvictedZeroIDs = nil
		if st.MissedCount <= 0 && len(st.Missed) == 0 {
			delete(b.pendingUndecryptableBackfill, chatKey)
		}
		changed = true
	}
	b.mu.Unlock()

	if changed {
		b.syncUndecryptableBackfillDB(chatKey)
	}
}
