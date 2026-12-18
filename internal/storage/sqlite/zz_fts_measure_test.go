package sqlite

// THROWAWAY MEASUREMENT HARNESS — never commit. Runs only when FTS_STORE is
// set to a COPY of a v2 store (never the live one).

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func zzMedian(d []time.Duration) time.Duration {
	s := slices.Clone(d)
	slices.Sort(s)
	return s[len(s)/2]
}

func zzTime(t *testing.T, n int, f func()) time.Duration {
	var ds []time.Duration
	for range n {
		start := time.Now()
		f()
		ds = append(ds, time.Since(start))
	}
	return zzMedian(ds)
}

func zzIDs(t *testing.T, db *sql.DB, q string, args ...any) []string {
	t.Helper()
	rows, err := db.Query(q, args...)
	if err != nil {
		t.Fatalf("%v\n%s", err, q)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		m, err := scanMessage(rows)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, m.MessageID)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func zzSize(t *testing.T, db *sql.DB, prefix string) int64 {
	var n sql.NullInt64
	if err := db.QueryRow(`SELECT sum(pgsize) FROM dbstat WHERE name LIKE ? || '%'`, prefix).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n.Int64
}

// ftsCandidateStatement mirrors searchMessagesStatement with the substring
// predicate on the FTS column and the join on rowid.
func ftsCandidateStatement(table, form, query string, filter SearchQuery) (string, []any) {
	conditions := []string{"f.body LIKE '%' || ? || '%'"}
	args := []any{query}
	if filter.AccountID != "" {
		conditions = append(conditions, "m.account_id = ?")
		args = append(args, filter.AccountID)
	}
	if filter.ConversationID != "" {
		conditions = append(conditions, "m.conversation_id = ?")
		args = append(args, filter.ConversationID)
	}
	if filter.SenderCanonicalValue != "" {
		conditions = append(conditions, `m.sender_identity_id IN (SELECT identity_id FROM identities WHERE canonical_value = ?)`)
		args = append(args, filter.SenderCanonicalValue)
	}
	if filter.SinceMS > 0 {
		conditions = append(conditions, "m.occurred_at_ms >= ?")
		args = append(args, filter.SinceMS)
	}
	if filter.UntilMS > 0 {
		conditions = append(conditions, "m.occurred_at_ms <= ?")
		args = append(args, filter.UntilMS)
	}
	args = append(args, filter.Limit)
	join := table + " AS f JOIN messages AS m ON m.rowid = f.rowid"
	if form == "cross" {
		join = table + " AS f CROSS JOIN messages AS m ON m.rowid = f.rowid"
	}
	return `SELECT ` + prefixedMessageColumns("m") + ` FROM ` + join + ` WHERE ` +
		strings.Join(conditions, " AND ") + ` ORDER BY m.occurred_at_ms DESC, m.message_id DESC LIMIT ?`, args
}

var zzWord = regexp.MustCompile(`[\p{L}\p{N}']{3,}`)

func TestZZMeasureFTS(t *testing.T) {
	src := os.Getenv("FTS_STORE")
	if src == "" {
		t.Skip("FTS_STORE not set")
	}
	runs := 5
	if v := os.Getenv("FTS_RUNS"); v != "" {
		fmt.Sscan(v, &runs)
	}
	ctx := context.Background()
	start := time.Now()
	store, err := Open(src) // applies pending migrations (0011) to the COPY
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("Open (pending migrations) %v", time.Since(start))
	t.Logf("ledger: %v", probeStrings(t, store.db, `SELECT version || ' ' || name || ' ' || execution_ms || 'ms' FROM schema_migrations WHERE version >= 11`))
	for _, index := range searchIndexes {
		t.Logf("size %s: %d bytes", index, zzSize(t, store.db, index))
	}
	db := store.db
	defer store.Close()
	db.SetMaxOpenConns(1)
	var nMsg int
	db.QueryRow(`SELECT count(*) FROM messages`).Scan(&nMsg)
	var bodyBytes int64
	db.QueryRow(`SELECT sum(length(CAST(body AS BLOB))) FROM messages`).Scan(&bodyBytes)
	t.Logf("messages=%d body bytes=%d messages table size=%d", nMsg, bodyBytes, zzSize(t, db, "messages"))

	variants := []string{}
	if v := os.Getenv("FTS_VARIANTS"); v != "" {
		variants = strings.Split(v, ",")
	}
	for _, detail := range variants {
		table := "zz_fts_" + detail
		var exists int
		db.QueryRow(`SELECT count(*) FROM sqlite_schema WHERE name = ?`, table).Scan(&exists)
		if exists == 0 {
			start := time.Now()
			probeExec(t, db, fmt.Sprintf(`CREATE VIRTUAL TABLE %s USING fts5(body, content='messages', content_rowid='rowid', tokenize='trigram case_sensitive 0 remove_diacritics 0', detail=%s)`, table, detail))
			probeExec(t, db, fmt.Sprintf(`INSERT INTO %[1]s(%[1]s) VALUES ('rebuild')`, table))
			t.Logf("build detail=%s: %v size=%d", detail, time.Since(start), zzSize(t, db, table))
		} else {
			t.Logf("reuse detail=%s size=%d", detail, zzSize(t, db, table))
		}
	}
	if os.Getenv("FTS_INTEGRITY") != "" {
		for _, detail := range variants {
			table := "zz_fts_" + detail
			start := time.Now()
			_, err := db.Exec(fmt.Sprintf(`INSERT INTO %[1]s(%[1]s, rank) VALUES ('integrity-check', 1)`, table))
			t.Logf("fts integrity-check %s: %v err=%v", detail, time.Since(start), err)
		}
		start := time.Now()
		t.Logf("quick_check %v in %v", probeStrings(t, db, `PRAGMA quick_check`), time.Since(start))
	}

	// Term selection by document frequency of words.
	df := map[string]int{}
	rows, err := db.QueryContext(ctx, `SELECT body FROM messages`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var b string
		rows.Scan(&b)
		seen := map[string]bool{}
		for _, w := range zzWord.FindAllString(strings.ToLower(b), -1) {
			if !seen[w] && utf8.RuneCountInString(w) <= 12 {
				seen[w] = true
				df[w]++
			}
		}
	}
	rows.Close()
	type wf struct {
		w string
		n int
	}
	var words []wf
	for w, n := range df {
		words = append(words, wf{w, n})
	}
	sort.Slice(words, func(i, j int) bool {
		if words[i].n != words[j].n {
			return words[i].n > words[j].n
		}
		return words[i].w < words[j].w
	})
	pickAt := func(target int, minLen int) string {
		best := ""
		bestDiff := 1 << 30
		for _, w := range words {
			if utf8.RuneCountInString(w.w) < minLen {
				continue
			}
			d := w.n - target
			if d < 0 {
				d = -d
			}
			if d < bestDiff {
				best, bestDiff = w.w, d
			}
		}
		return best
	}
	type term struct{ class, q string }
	terms := []term{
		{"absent", "zqxjvkw"},
		{"df~1", pickAt(1, 6)},
		{"df~10", pickAt(10, 5)},
		{"df~100", pickAt(100, 4)},
		{"df~1000", pickAt(1000, 3)},
		{"top-word", words[0].w},
		{"top3-letter", pickAt(words[0].n, 3)},
		{"1-char", "e"},
		{"2-char", "ok"},
	}
	// Typed prefixes of a medium word.
	mid := pickAt(100, 7)
	for i := 1; i <= utf8.RuneCountInString(mid); i++ {
		terms = append(terms, term{fmt.Sprintf("typed-%d", i), string([]rune(mid)[:i])})
	}
	// Busiest conversation, a frequent sender, account, windows.
	var busyConv, account, sender string
	db.QueryRow(`SELECT conversation_id FROM messages GROUP BY conversation_id ORDER BY count(*) DESC LIMIT 1`).Scan(&busyConv)
	db.QueryRow(`SELECT account_id FROM messages GROUP BY account_id ORDER BY count(*) DESC LIMIT 1`).Scan(&account)
	db.QueryRow(`SELECT i.canonical_value FROM messages m JOIN identities i ON i.identity_id = m.sender_identity_id WHERE i.is_self = 0 GROUP BY i.canonical_value ORDER BY count(*) DESC LIMIT 1`).Scan(&sender)
	var maxMS int64
	db.QueryRow(`SELECT max(occurred_at_ms) FROM messages`).Scan(&maxMS)
	filters := []struct {
		name string
		f    SearchQuery
	}{
		{"unscoped", SearchQuery{Limit: 30}},
		{"account", SearchQuery{AccountID: account, Limit: 30}},
		{"busiest-conv", SearchQuery{ConversationID: busyConv, Limit: 30}},
		{"top-sender", SearchQuery{SenderCanonicalValue: sender, Limit: 50}},
		{"last-30d", SearchQuery{SinceMS: maxMS - 30*86400000, UntilMS: maxMS, Limit: 50}},
		{"last-365d", SearchQuery{SinceMS: maxMS - 365*86400000, UntilMS: maxMS, Limit: 50}},
	}
	if os.Getenv("FTS_FILTERS") == "unscoped" {
		filters = filters[:1]
	}
	repo := mustMessageRepository(t, store, 1<<40)
	var smallConv string
	db.QueryRow(`SELECT conversation_id FROM messages GROUP BY conversation_id HAVING count(*) BETWEEN 50 AND 500 ORDER BY count(*) DESC LIMIT 1`).Scan(&smallConv)
	filters = append(filters, struct {
		name string
		f    SearchQuery
	}{"small-conv", SearchQuery{ConversationID: smallConv, Limit: 50}})
	out := os.Getenv("FTS_OUT")
	logf := func(format string, a ...any) {
		line := fmt.Sprintf(format, a...)
		t.Log(line)
		if out != "" {
			f, _ := os.OpenFile(out, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
			fmt.Fprintln(f, line)
			f.Close()
		}
	}
	ms := func(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }
	{
		var conversations, participants, identities int
		db.QueryRow(`SELECT count(*) FROM conversations`).Scan(&conversations)
		db.QueryRow(`SELECT count(*) FROM conversation_participants`).Scan(&participants)
		db.QueryRow(`SELECT count(*) FROM identities`).Scan(&identities)
		logf("conversations=%d participants=%d identities=%d", conversations, participants, identities)
		nameDF := map[string]int{}
		rows, _ := db.Query(`SELECT title FROM conversations UNION ALL SELECT display_name FROM conversation_participants UNION ALL SELECT display_name FROM identities UNION ALL SELECT canonical_value FROM identities`)
		for rows.Next() {
			var v string
			rows.Scan(&v)
			for _, w := range zzWord.FindAllString(strings.ToLower(v), -1) {
				nameDF[w]++
			}
		}
		rows.Close()
		var names []wf
		for w, n := range nameDF {
			names = append(names, wf{w, n})
		}
		sort.Slice(names, func(i, j int) bool {
			if names[i].n != names[j].n {
				return names[i].n > names[j].n
			}
			return names[i].w < names[j].w
		})
		pickName := func(target int) string {
			best, bestDiff := "", 1<<30
			for _, w := range names {
				d := w.n - target
				if d < 0 {
					d = -d
				}
				if d < bestDiff && utf8.RuneCountInString(w.w) >= 4 {
					best, bestDiff = w.w, d
				}
			}
			return best
		}
		for _, tm := range []term{{"absent", "zqxjvkw"}, {"df~1", pickName(1)}, {"df~10", pickName(10)}, {"df~100", pickName(100)}, {"top", names[0].w}, {"digits", "555"}, {"1-char", "a"}, {"2-char", "jo"}} {
			exact := "%" + escapeLikePattern(tm.q) + "%"
			want := zzConvIDs(t, db, likeConversationsByNameQuery, exact, exact, exact, exact, 30)
			dLike := zzTime(t, runs, func() { zzConvIDs(t, db, likeConversationsByNameQuery, exact, exact, exact, exact, 30) })
			var got []Conversation
			dNew := zzTime(t, runs, func() {
				var err error
				got, err = store.SearchConversationsByName(tm.q, 30)
				if err != nil {
					t.Fatal(err)
				}
			})
			var gotIDs []string
			for _, c := range got {
				gotIDs = append(gotIDs, c.ConversationID)
			}
			mark := ""
			if !slices.Equal(gotIDs, want) {
				mark = "!MISMATCH"
			}
			logf("names %-8s df=%-5d n=%-3d like=%8.2f search=%8.2f trigram=%v%s", tm.class, nameDF[tm.q], len(want), ms(dLike), ms(dNew), likePatternUsesTrigrams("%"+trigramCandidatePattern(tm.q)+"%"), mark)
		}
	}
	for _, fl := range filters {
		for _, tm := range terms {
			likeSQL, likeArgs := likeSearchMessagesStatement(tm.q, fl.f)
			want := zzIDs(t, db, likeSQL, likeArgs...)
			dLike := zzTime(t, runs, func() { zzIDs(t, db, likeSQL, likeArgs...) })
			line := fmt.Sprintf("%-12s %-12s df=%-6d n=%-3d like=%8.2f", fl.name, tm.class, df[tm.q], len(want), ms(dLike))
			if likePatternUsesTrigrams(tm.q) {
				q, a := trigramSearchMessagesStatement(tm.q, fl.f)
				got := zzIDs(t, db, q, a...)
				mark := ""
				if !slices.Equal(got, want) {
					mark = "!MISMATCH"
				}
				line += fmt.Sprintf(" fts=%8.2f%s", ms(zzTime(t, runs, func() { zzIDs(t, db, q, a...) })), mark)
			} else {
				line += fmt.Sprintf(" fts=%8s", "-")
			}
			var complete bool
			dProbe := zzTime(t, runs, func() {
				var err error
				_, complete, err = searchRecentMessages(ctx, db, tm.q, fl.f, zzWindow(fl.f))
				if err != nil {
					t.Fatal(err)
				}
			})
			var got []Message
			var path searchPath
			dSearch := zzTime(t, runs, func() {
				var err error
				got, path, err = repo.searchMessages(ctx, tm.q, fl.f, recentSearchWindow)
				if err != nil {
					t.Fatal(err)
				}
			})
			var gotIDs []string
			for _, m := range got {
				gotIDs = append(gotIDs, m.MessageID)
			}
			mark := ""
			if !slices.Equal(gotIDs, want) {
				mark = "!MISMATCH"
			}
			line += fmt.Sprintf(" probe=%7.2f complete=%-5v search=%8.2f%s path=%q", ms(dProbe), complete, ms(dSearch), mark, path)
			logf("%s", line)
		}
		q, a := trigramSearchMessagesStatement("abc", fl.f)
		logf("plan fts %s: %q", fl.name, explainPlanLines(t, db, q, a...))
		q, a = recentSearchMessagesStatement("abc", fl.f, recentSearchWindow)
		logf("plan probe %s: %q", fl.name, explainPlanLines(t, db, q, a...))
		q, a = recentWindowCountStatement(fl.f, recentSearchWindow)
		logf("plan count %s: %q", fl.name, explainPlanLines(t, db, q, a...))
	}
}

func zzConvIDs(t *testing.T, db *sql.DB, q string, args ...any) []string {
	t.Helper()
	return queryConversationIDs(t, db, q, args...)
}

func zzWindow(f SearchQuery) int { return recentSearchWindow }
