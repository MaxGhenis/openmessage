package db

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
	"unicode/utf8"
)

var errSearchIndexDirty = errors.New("message search index dirty")

func (s *Store) SearchMessages(query, phoneNumber string, limit int) ([]*Message, error) {
	return s.SearchMessagesFiltered(query, SearchFilter{Phone: phoneNumber, Limit: limit})
}

// SearchMessagesFiltered returns the messages that f keeps and whose body
// matches `body LIKE '%' || query || '%'`, newest first with message_id
// breaking ties, at most f.Limit of them. It answers from the versioned
// messages_fts_v2 trigram index when selectSearchIndexTrigram finds a single
// trigram whose candidate set costs less than a LIKE scan of messages, and
// from the scan otherwise. Both return the same rows (see
// searchMessagesIndexedByTrigram). An index error is logged and the scan
// answers instead, so a broken or dirtied index slows search down but changes
// no result.
func (s *Store) SearchMessagesFiltered(query string, f SearchFilter) ([]*Message, error) {
	if f.Limit <= 0 {
		f.Limit = 20
	}
	if f.SinceMS > 0 && f.UntilMS > 0 && f.UntilMS < f.SinceMS {
		f.SinceMS, f.UntilMS = f.UntilMS, f.SinceMS
	}
	if s.ftsEnabled {
		trigram, pays, err := s.selectSearchIndexTrigram(query, f)
		if err != nil {
			s.logger.Error().Err(err).Msg("Message search index probe failed; searching with a LIKE scan")
		} else if pays {
			msgs, err := s.searchMessagesIndexedByTrigram(query, trigram, f)
			if err == nil {
				return msgs, nil
			}
			if !errors.Is(err, errSearchIndexDirty) {
				s.logger.Error().Err(err).Msg("Message search index query failed; searching with a LIKE scan")
			}
		}
	}
	return s.searchMessagesLike(query, f)
}

// searchIndexCandidateCost is about how many rows a LIKE scan reads in the
// time the index path spends on one candidate: finding it in the index,
// fetching its message by message_id, checking LIKE on its stored body, and
// sorting it. On an 80,000-message store a candidate costs about 7 µs and a
// scanned row about 0.45 µs.
const searchIndexCandidateCost = 16

// searchIndexMinFilteredRows is the minimum number of rows a conversation,
// sender, or date filter must keep before counting the archive or probing the
// global trigram index can pay off. Below this threshold a filtered LIKE scan
// reads only a handful of rows via existing indexes in tens of microseconds.
const searchIndexMinFilteredRows = 64

// searchIndexMaxTrigramTries caps how many distinct trigrams
// selectSearchIndexTrigram probes when looking for a selective postings list.
const searchIndexMaxTrigramTries = 12

// sqliteMaxLikePatternBytes matches SQLite's default
// SQLITE_MAX_LIKE_PATTERN_LENGTH. Patterns longer than this fail a LIKE scan
// with "LIKE or GLOB pattern too complex"; bypassing the index preserves that
// error instead of returning empty results when FTS finds zero candidates and
// SQLite never evaluates LIKE.
const sqliteMaxLikePatternBytes = 50000

// messageCountTTL is how long the search router trusts a message count. It
// needs only the count's rough size, and counting 80,000 messages takes about
// 3 ms.
const messageCountTTL = 10 * time.Minute

// searchIndexPays reports whether the index answers query under f faster than
// a LIKE scan.
func (s *Store) searchIndexPays(query string, f SearchFilter) (bool, error) {
	_, pays, err := s.selectSearchIndexTrigram(query, f)
	return pays, err
}

// selectSearchIndexTrigram chooses a single selective FTS5 trigram query when
// answering query under f from the trigram index costs less than a LIKE scan.
//
// The scan reads messages newest first and stops at f.Limit matches. When n of
// the store's N messages match a single trigram, the index path reads a single
// postings list of length n (no multi-term postings intersection) and checks
// LIKE on those n stored rows. So the index pays when:
//
//	searchIndexCandidateCost·n < min(F, Limit·N/n)
//
// Ordering matters for worst-case latency:
//  1. Bypass patterns exceeding SQLite's LIKE byte limit.
//  2. Extract up to searchIndexMaxTrigramTries distinct 3-character trigrams.
//  3. Reject dirty/unversioned indexes before touching FTS.
//  4. For filtered searches, check if the filter keeps <= searchIndexMinFilteredRows
//     rows BEFORE counting the full archive or probing FTS.
//  5. Probe one trigram at a time with LIMIT maxCandidates+1 (O(maxCandidates)
//     work, no multi-phrase initialization or postings intersection) and use
//     the first trigram with hits <= maxCandidates directly in the indexed query.
func (s *Store) selectSearchIndexTrigram(query string, f SearchFilter) (string, bool, error) {
	if !utf8.ValidString(query) || len(searchLikePattern(query)) > sqliteMaxLikePatternBytes {
		return "", false, nil
	}
	trigrams := searchIndexTrigrams(query, searchIndexMaxTrigramTries)
	if len(trigrams) == 0 {
		return "", false, nil
	}
	clean, err := searchIndexClean(s.db)
	if err != nil {
		return "", false, err
	}
	if !clean {
		return "", false, nil
	}
	conditions, args := searchFilterConditions(f, "")
	kept := 0
	if len(conditions) > 0 {
		if err := s.db.QueryRow(
			`SELECT count(*) FROM (SELECT 1 FROM messages WHERE `+strings.Join(conditions, " AND ")+` LIMIT ?)`,
			append(append([]any{}, args...), searchIndexMinFilteredRows+1)...,
		).Scan(&kept); err != nil {
			return "", false, fmt.Errorf("count messages the search filter keeps: %w", err)
		}
		if kept <= searchIndexMinFilteredRows {
			return "", false, nil
		}
	}
	total, err := s.searchedMessageCount()
	if err != nil {
		return "", false, err
	}
	if total == 0 {
		return "", false, nil
	}
	// cost·n < Limit·N/n
	most := int(math.Sqrt(float64(f.Limit) * float64(total) / searchIndexCandidateCost))
	scanBound := total
	if len(conditions) > 0 {
		maxBudget := searchIndexCandidateCost * most
		if maxBudget > searchIndexMinFilteredRows {
			if err := s.db.QueryRow(
				`SELECT count(*) FROM (SELECT 1 FROM messages WHERE `+strings.Join(conditions, " AND ")+` LIMIT ?)`,
				append(append([]any{}, args...), maxBudget+1)...,
			).Scan(&kept); err != nil {
				return "", false, fmt.Errorf("count messages the search filter keeps: %w", err)
			}
		}
		scanBound = kept
	}
	if scanBound <= 0 {
		return "", false, nil
	}
	// Require both n <= most and searchIndexCandidateCost·n < scanBound.
	maxCandidates := most
	if byFilter := (scanBound - 1) / searchIndexCandidateCost; byFilter < maxCandidates {
		maxCandidates = byFilter
	}
	for _, tri := range trigrams {
		var hits int
		if err := s.db.QueryRow(
			`SELECT count(*) FROM (SELECT 1 FROM `+searchIndexTable+` WHERE `+searchIndexTable+` MATCH ? LIMIT ?)`,
			tri, maxCandidates+1,
		).Scan(&hits); err != nil {
			return "", false, fmt.Errorf("count search index candidates: %w", err)
		}
		if hits <= maxCandidates {
			return tri, true, nil
		}
	}
	return "", false, nil
}

// searchIndexTrigrams extracts up to maxSample distinct quoted 3-character
// FTS5 trigram queries from query's indexable runs, prioritizing the start and
// end of each run before evenly spaced interior trigrams.
func searchIndexTrigrams(query string, maxSample int) []string {
	if maxSample <= 0 {
		return nil
	}
	if nul := strings.IndexByte(query, 0); nul >= 0 {
		query = query[:nul]
	}
	var priority, interior []string
	seen := make(map[string]struct{})
	add := func(dst *[]string, raw string) {
		q := `"` + strings.ReplaceAll(raw, `"`, `""`) + `"`
		if _, dup := seen[q]; dup {
			return
		}
		seen[q] = struct{}{}
		*dst = append(*dst, q)
	}
	for _, run := range strings.FieldsFunc(query, func(r rune) bool { return r == '%' || r == '_' }) {
		starts := fts5CharStarts(run)
		if len(starts) < 3 {
			continue
		}
		starts = append(starts, len(run))
		n := len(starts) - 3 // number of trigrams
		add(&priority, run[starts[0]:starts[3]])
		if n > 1 {
			add(&priority, run[starts[n-1]:starts[n+2]])
		}
		if n > 2 {
			step := 1
			if n-2 > maxSample {
				step = (n - 2) / maxSample
			}
			for i := 1; i < n-1; i += step {
				add(&interior, run[starts[i]:starts[i+3]])
			}
		}
	}
	out := make([]string, 0, min(maxSample, len(priority)+len(interior)))
	for _, q := range priority {
		if len(out) >= maxSample {
			return out
		}
		out = append(out, q)
	}
	for _, q := range interior {
		if len(out) >= maxSample {
			return out
		}
		out = append(out, q)
	}
	return out
}

// fts5CharStarts returns the byte offsets of every non-continuation byte in s,
// matching FTS5's character boundaries (fts5ExprCountChar).
func fts5CharStarts(s string) []int {
	starts := make([]int, 0, len(s))
	for i := 0; i < len(s); i++ {
		if s[i]&0xC0 != 0x80 {
			starts = append(starts, i)
		}
	}
	return starts
}

// searchedMessageCount returns the number of messages, counted at most
// messageCountTTL ago.
func (s *Store) searchedMessageCount() (int, error) {
	s.messageCountMu.Lock()
	defer s.messageCountMu.Unlock()
	if !s.messageCountReadAt.IsZero() && time.Since(s.messageCountReadAt) < messageCountTTL {
		return s.messageCount, nil
	}
	var n int
	if err := s.db.QueryRow(`SELECT count(*) FROM messages`).Scan(&n); err != nil {
		return 0, fmt.Errorf("count messages: %w", err)
	}
	s.messageCount, s.messageCountReadAt = n, time.Now()
	return n, nil
}

// searchIndexMatch returns the FTS5 query that selects the index rows FTS5
// reads for `body LIKE '%' || query || '%'`. It builds the query as FTS5
// builds it for that LIKE (sqlite3Fts5ExprPattern): each run of 3 or more
// characters between the wildcards % and _ becomes a phrase, its double
// quotes doubled, and the phrases are ANDed. Inside a phrase every other
// character is literal, FTS5 syntax such as *, ^, : and NEAR included. A
// pattern with no run that long gives "": the trigram index can't narrow it.
// SQLite reads a text argument up to its first NUL, so the runs stop there.
func searchIndexMatch(query string) string {
	if nul := strings.IndexByte(query, 0); nul >= 0 {
		query = query[:nul]
	}
	var phrases []string
	for _, run := range strings.FieldsFunc(query, func(r rune) bool { return r == '%' || r == '_' }) {
		if fts5CharCount(run) >= 3 {
			phrases = append(phrases, `"`+strings.ReplaceAll(run, `"`, `""`)+`"`)
		}
	}
	return strings.Join(phrases, " ")
}

// fts5CharCount counts characters as FTS5 does when it decides whether a run
// is long enough to look up (fts5ExprCountChar): every byte that doesn't
// continue a UTF-8 sequence starts one.
func fts5CharCount(s string) int {
	n := 0
	for i := 0; i < len(s); i++ {
		if s[i]&0xC0 != 0x80 {
			n++
		}
	}
	return n
}

// searchMessagesIndexed answers a search from the trigram index using the
// first extracted trigram (or body LIKE when query has no 3-character run).
func (s *Store) searchMessagesIndexed(query string, f SearchFilter) ([]*Message, error) {
	trigrams := searchIndexTrigrams(query, 1)
	trigram := ""
	if len(trigrams) > 0 {
		trigram = trigrams[0]
	}
	return s.searchMessagesIndexedByTrigram(query, trigram, f)
}

// searchMessagesIndexedByTrigram answers a search from the versioned trigram
// index in a single SQLite read snapshot that also verifies search_index_state
// is clean. When trigram is non-empty, FTS5 reads only that single postings
// list (never initializing or intersecting every phrase in a long query); the
// outer `m.body LIKE ?` rechecks every candidate against the stored message
// body so Unicode case folding and trigram-only false positives are dropped
// and the result matches searchMessagesLike.
//
// If an unsynced writer dirtied search_index_state before this statement's
// snapshot, the UNION ALL sentinel row (dirty = 1) sorts first and returns
// errSearchIndexDirty so SearchMessagesFiltered falls back to LIKE.
func (s *Store) searchMessagesIndexedByTrigram(query, trigram string, f SearchFilter) ([]*Message, error) {
	pattern := searchLikePattern(query)
	conditions, args := searchFilterConditions(f, "m.")
	ftsPredicate := "body LIKE ?"
	ftsArg := any(pattern)
	if trigram != "" {
		ftsPredicate = searchIndexTable + " MATCH ?"
		ftsArg = trigram
	}
	q := `SELECT dirty, ` + messageColumns + ` FROM (
		SELECT 0 AS dirty, ` + qualifiedMessageColumns("m") + `
		FROM (
			SELECT DISTINCT rowid AS msg_rowid, message_id
			FROM ` + searchIndexTable + `
			WHERE ` + ftsPredicate + `
				AND EXISTS (SELECT 1 FROM search_index_state WHERE id = 1 AND version = ? AND dirty = 0)
		) f
		CROSS JOIN messages m ON m.rowid = f.msg_rowid
		WHERE ` + strings.Join(append([]string{"m.body LIKE ?"}, conditions...), " AND ") + `
		UNION ALL
		SELECT 1 AS dirty, '', '', '', '', '', 0, '', 0, 0, '', '', '', '', '', '', '', '', 0, '', 0, ''
		WHERE NOT EXISTS (SELECT 1 FROM search_index_state WHERE id = 1 AND version = ? AND dirty = 0)
	)
	ORDER BY dirty DESC, timestamp_ms DESC, message_id DESC
	LIMIT ?`
	queryArgs := make([]any, 0, 4+len(args))
	queryArgs = append(queryArgs, ftsArg, searchIndexVersion, pattern)
	queryArgs = append(queryArgs, args...)
	queryArgs = append(queryArgs, searchIndexVersion, f.Limit)

	rows, err := s.db.Query(q, queryArgs...)
	if err != nil {
		return nil, err
	}
	msgs, err := scanMessagesWithDirtySentinel(rows)
	rows.Close()
	if err != nil {
		return nil, err
	}
	if err := s.AttachMessageIdempotencyKeys(msgs); err != nil {
		return nil, err
	}
	return msgs, nil
}

func scanMessagesWithDirtySentinel(rows interface {
	Next() bool
	Scan(...any) error
	Err() error
}) ([]*Message, error) {
	var msgs []*Message
	for rows.Next() {
		var dirty int
		m := &Message{}
		if err := rows.Scan(
			&dirty,
			&m.MessageID, &m.ConversationID, &m.SenderName, &m.SenderNumber, &m.Body,
			&m.TimestampMS, &m.Status, &m.IsFromMe, &m.MentionsMe, &m.MediaID,
			&m.MimeType, &m.DecryptionKey, &m.Reactions, &m.ReplyToID,
			&m.SourcePlatform, &m.SourceID, &m.Transcript, &m.TranscribedAtMS, &m.TranscriptModel, &m.Edited, &m.ReplacedBy,
		); err != nil {
			return nil, err
		}
		if dirty != 0 {
			return nil, errSearchIndexDirty
		}
		msgs = append(msgs, m)
	}
	return msgs, rows.Err()
}

func (s *Store) searchMessagesLike(query string, f SearchFilter) ([]*Message, error) {
	conditions, args := searchFilterConditions(f, "")
	q := `SELECT ` + messageColumns + ` FROM messages WHERE ` +
		strings.Join(append([]string{"body LIKE ?"}, conditions...), " AND ") +
		` ORDER BY timestamp_ms DESC, message_id DESC LIMIT ?`
	args = append(append([]any{searchLikePattern(query)}, args...), f.Limit)

	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	return s.scanMessagesWithKeys(rows)
}

// searchLikePattern is the LIKE pattern for a body that contains query. Both
// search paths match it, % and _ in the query included.
func searchLikePattern(query string) string {
	return "%" + query + "%"
}

// searchFilterConditions returns f's conditions on messages, each column
// prefixed with prefix, and their arguments.
func searchFilterConditions(f SearchFilter, prefix string) ([]string, []any) {
	var conditions []string
	var args []any
	if f.Phone != "" {
		conditions = append(conditions, prefix+"sender_number = ?")
		args = append(args, f.Phone)
	}
	if f.ConversationID != "" {
		conditions = append(conditions, prefix+"conversation_id = ?")
		args = append(args, f.ConversationID)
	}
	if f.SinceMS > 0 {
		conditions = append(conditions, prefix+"timestamp_ms >= ?")
		args = append(args, f.SinceMS)
	}
	if f.UntilMS > 0 {
		conditions = append(conditions, prefix+"timestamp_ms <= ?")
		args = append(args, f.UntilMS)
	}
	return conditions, args
}

// qualifiedMessageColumns returns messageColumns with each column qualified
// by alias, for a query that joins messages to a table that shares column
// names with it: messages_fts_v2 has message_id and body. Prefixing only the
// list's first column left body ambiguous, so the index query failed to
// prepare from March to November 2026 and every search fell back to a scan.
func qualifiedMessageColumns(alias string) string {
	columns := strings.Split(messageColumns, ", ")
	for i, column := range columns {
		columns[i] = alias + "." + column
	}
	return strings.Join(columns, ", ")
}
