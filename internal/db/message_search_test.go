package db

import (
	"bytes"
	"errors"
	"fmt"
	"math/rand"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"testing/quick"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog"
)

// searchLetters are ASCII letters, which LIKE matches ignoring case, and
// letters with a case pair outside ASCII, which it matches only exactly while
// the trigram index folds them: É and é, the Kelvin sign and k, long s and s.
var searchLetters = []string{
	"a", "A", "b", "B", "e", "E", "k", "K", "n", "N", "s", "S", "i", "I",
	"é", "É", "ß", "\u1e9e", // capital sharp s
	"\u0131", "\u0130", // dotless i, capital I with a dot
	"\u212a", "\u017f", // the Kelvin sign, long s
	"σ", "Σ", "\u03c2", // final sigma
}

// searchOddAtoms are the other pieces of random bodies and queries: FTS5 query
// syntax, LIKE's wildcards, whitespace, NUL, multi-byte characters, a
// combining mark, and bytes that aren't valid UTF-8.
var searchOddAtoms = []string{
	"0", "5", " ", "\t", "\n",
	`"`, "*", "^", ":", "(", ")", "-", "+", "{", "}", ",", ".", "'", `\`,
	"AND", "OR", "NOT", "NEAR", "near",
	"%", "_",
	"\x00",
	"😀", "日", "\u0301", "\ufffd", // a combining acute accent, the replacement character
	"\xc3", "\xff", "\x80", "\xed\xa0\x80",
}

// searchQueries are queries that test one rule each: quoting, FTS5 syntax,
// wildcards, NUL, short runs and invalid UTF-8.
var searchQueries = []string{
	"", " ", "   ", `"`, `""`, `"""`, `a"b`, `"ab"`, `a""b`,
	"NEAR(a b)", "a AND b", "a OR b", "NOT a", "a*", "^ab", "body:abc", "message_id:a",
	"%", "_", "%%", "a%b", "abc%", "%abc", "ab_c", "a_bc_de", "abc_def",
	"\x00", "ab\x00c", "abc\x00", "\x00abc", "abc\x00def",
	"\xc3\xc3\xc3", "\xed\xa0\x80ab", "ÉÉÉ", "ééé", "KKK", "kkk", "\u212a\u212a\u212a", "SSS", "\u017f\u017f\u017f",
}

// caseSwaps maps each letter to its other case, ASCII and not.
var caseSwaps = map[string]string{
	"é": "É", "É": "é", "ß": "\u1e9e", "\u1e9e": "ß", "\u0131": "I", "\u0130": "i",
	"\u212a": "k", "\u017f": "s", "σ": "Σ", "Σ": "σ", "\u03c2": "Σ",
}

func swapCase(atom string) string {
	if swapped, ok := caseSwaps[atom]; ok {
		return swapped
	}
	if strings.ToLower(atom) != atom {
		return strings.ToLower(atom)
	}
	return strings.ToUpper(atom)
}

type searchCaseMessage struct {
	Atoms              []string
	Conv, Sender, Time int
}

type searchCaseQuery struct {
	Atoms  []string // the query is their concatenation
	Text   string   // the query when Atoms is nil
	Filter SearchFilter
}

func (q searchCaseQuery) query() string {
	if q.Atoms == nil {
		return q.Text
	}
	return strings.Join(q.Atoms, "")
}

// searchCase is a store of messages and the searches to run on it.
type searchCase struct {
	Messages []searchCaseMessage
	Queries  []searchCaseQuery
}

var (
	searchConvs   = []string{"c0", "c1", "c2"}
	searchSenders = []string{"+15550001", "+15550002"}
	searchTimes   = []int64{0, 1000, 2000, 3000}
)

func randomSearchAtom(r *rand.Rand) string {
	if r.Intn(2) == 0 {
		return searchLetters[r.Intn(len(searchLetters))]
	}
	return searchOddAtoms[r.Intn(len(searchOddAtoms))]
}

func randomSearchFilter(r *rand.Rand) SearchFilter {
	var f SearchFilter
	if r.Intn(4) == 0 {
		f.Phone = searchSenders[r.Intn(len(searchSenders))]
	}
	if r.Intn(4) == 0 {
		f.ConversationID = searchConvs[r.Intn(len(searchConvs))]
	}
	if r.Intn(4) == 0 {
		f.SinceMS = searchTimes[r.Intn(len(searchTimes))]
	}
	if r.Intn(4) == 0 {
		f.UntilMS = searchTimes[r.Intn(len(searchTimes))]
	}
	f.Limit = r.Intn(13) // 0 takes the default
	return f
}

func (searchCase) Generate(r *rand.Rand, _ int) reflect.Value {
	c := searchCase{Messages: make([]searchCaseMessage, r.Intn(25))}
	for i := range c.Messages {
		atoms := make([]string, r.Intn(11))
		for j := range atoms {
			atoms[j] = randomSearchAtom(r)
		}
		c.Messages[i] = searchCaseMessage{Atoms: atoms, Conv: r.Intn(len(searchConvs)), Sender: r.Intn(len(searchSenders)), Time: r.Intn(len(searchTimes))}
	}
	c.Queries = make([]searchCaseQuery, 8)
	for i := range c.Queries {
		q := searchCaseQuery{Filter: randomSearchFilter(r)}
		switch kind := r.Intn(10); {
		case kind < 4 && len(c.Messages) > 0:
			// A piece of a stored body, some letters in the other case.
			body := c.Messages[r.Intn(len(c.Messages))].Atoms
			if len(body) == 0 {
				q.Atoms = []string{}
				break
			}
			start := r.Intn(len(body))
			end := start + 1 + r.Intn(min(6, len(body)-start))
			q.Atoms = append([]string{}, body[start:end]...)
			for j := range q.Atoms {
				if r.Intn(3) == 0 {
					q.Atoms[j] = swapCase(q.Atoms[j])
				}
			}
		case kind < 7:
			q.Atoms = make([]string, r.Intn(6))
			for j := range q.Atoms {
				q.Atoms[j] = randomSearchAtom(r)
			}
		default:
			q.Text = searchQueries[r.Intn(len(searchQueries))]
		}
		c.Queries[i] = q
	}
	return reflect.ValueOf(c)
}

// normalizedSearchFilter applies SearchMessagesFiltered's defaults, for calls
// that go straight to one search path.
func normalizedSearchFilter(f SearchFilter) SearchFilter {
	if f.Limit <= 0 {
		f.Limit = 20
	}
	if f.SinceMS > 0 && f.UntilMS > 0 && f.UntilMS < f.SinceMS {
		f.SinceMS, f.UntilMS = f.UntilMS, f.SinceMS
	}
	return f
}

func messageIDs(msgs []*Message) []string {
	ids := make([]string, len(msgs))
	for i, m := range msgs {
		ids[i] = m.MessageID
	}
	return ids
}

// queryIDs returns the message_id of every row query returns.
func queryIDs(t testing.TB, s *Store, query string, args ...any) (map[string]bool, error) {
	t.Helper()
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids[id] = true
	}
	return ids, rows.Err()
}

// emptyStore deletes every message and its index entry, and forgets the
// message count the search router read.
func emptyStore(t testing.TB, s *Store) {
	t.Helper()
	tx, err := s.db.Begin()
	if err != nil {
		t.Fatalf("Begin(): %v", err)
	}
	if _, err := s.deleteMessages(tx, "1 = 1"); err != nil {
		tx.Rollback()
		t.Fatalf("empty the store: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("Commit(): %v", err)
	}
	s.messageCountReadAt = time.Time{}
}

// The index path, the router and the LIKE scan return the same messages in
// the same order, for any store whose index holds one entry per message with
// its stored body (what every write path keeps, see
// TestSearchIndexMatchesMessagesOverRandomWrites), any query and any filter.
// The probe's query never fails to parse and selects every message the LIKE
// pattern matches.
func TestSearchPathsAgreeWithLikeOverRandomStores(t *testing.T) {
	store := newTestStore(t)
	if !store.ftsEnabled {
		t.Skip("fts index not enabled in this sqlite build")
	}
	seen := map[string]int{}
	property := func(c searchCase) bool {
		emptyStore(t, store)
		for i, m := range c.Messages {
			msg := &Message{
				MessageID:      fmt.Sprintf("m%02d", i),
				ConversationID: searchConvs[m.Conv],
				SenderNumber:   searchSenders[m.Sender],
				Body:           strings.Join(m.Atoms, ""),
				TimestampMS:    searchTimes[m.Time],
			}
			if err := store.UpsertMessage(msg); err != nil {
				t.Fatalf("UpsertMessage(%q): %v", msg.Body, err)
			}
		}
		for _, sq := range c.Queries {
			query, f := sq.query(), normalizedSearchFilter(sq.Filter)
			like, err := store.searchMessagesLike(query, f)
			if err != nil {
				t.Fatalf("searchMessagesLike(%q, %+v): %v", query, f, err)
			}
			indexed, err := store.searchMessagesIndexed(query, f)
			if err != nil {
				t.Logf("searchMessagesIndexed(%q, %+v): %v", query, f, err)
				return false
			}
			if !reflect.DeepEqual(indexed, like) {
				t.Logf("query %q, filter %+v: index path %q, LIKE %q", query, f, messageIDs(indexed), messageIDs(like))
				return false
			}
			pays, err := store.searchIndexPays(query, f)
			if err != nil {
				t.Logf("searchIndexPays(%q, %+v): %v", query, f, err)
				return false
			}
			routed, err := store.SearchMessagesFiltered(query, sq.Filter)
			if err != nil {
				t.Fatalf("SearchMessagesFiltered(%q, %+v): %v", query, sq.Filter, err)
			}
			if !reflect.DeepEqual(routed, like) {
				t.Logf("query %q, filter %+v: router %q, LIKE %q", query, sq.Filter, messageIDs(routed), messageIDs(like))
				return false
			}

			matches, err := queryIDs(t, store, `SELECT message_id FROM messages WHERE body LIKE ?`, searchLikePattern(query))
			if err != nil {
				t.Fatalf("LIKE %q: %v", query, err)
			}
			if match := searchIndexMatch(query); match != "" {
				candidates, err := queryIDs(t, store, `SELECT message_id FROM `+searchIndexTable+` WHERE `+searchIndexTable+` MATCH ?`, match)
				if err != nil {
					t.Logf("query %q: probe %q: %v", query, match, err)
					return false
				}
				for id := range matches {
					if !candidates[id] {
						t.Logf("query %q: probe %q misses %s, which LIKE matches", query, match, id)
						return false
					}
				}
				for _, tri := range searchIndexTrigrams(query, searchIndexMaxTrigramTries) {
					triCandidates, err := queryIDs(t, store, `SELECT message_id FROM `+searchIndexTable+` WHERE `+searchIndexTable+` MATCH ?`, tri)
					if err != nil {
						t.Logf("query %q: trigram %q: %v", query, tri, err)
						return false
					}
					for id := range matches {
						if !triCandidates[id] {
							t.Logf("query %q: trigram %q misses %s, which LIKE matches", query, tri, id)
							return false
						}
					}
				}
				seen["indexable query"]++
				if len(candidates) > len(matches) {
					seen["probe finds rows LIKE drops"]++
				}
			} else {
				seen["query the index can't narrow"]++
			}
			if pays {
				seen["router takes the index"]++
			} else {
				seen["router takes the scan"]++
			}
			if len(like) > 0 {
				seen["a match"]++
			}
			if len(like) == f.Limit {
				seen["limit cuts the matches"]++
			}
			if f.Phone != "" || f.ConversationID != "" || f.SinceMS > 0 || f.UntilMS > 0 {
				seen["filtered"]++
			}
			for _, r := range []struct{ name, chars string }{
				{"query with a double quote", `"`},
				{"query with a LIKE wildcard", "%_"},
				{"query with NUL", "\x00"},
				{"query with FTS5 syntax", "*^:()+-"},
			} {
				if strings.ContainsAny(query, r.chars) {
					seen[r.name]++
				}
			}
			for _, kw := range []string{"AND", "OR", "NOT", "NEAR"} {
				if strings.Contains(query, kw) {
					seen["query with an FTS5 keyword"]++
				}
			}
			if !utf8.ValidString(query) {
				seen["query with invalid UTF-8"]++
			}
			if len(like) > 0 && hasASCIICaseVariant(query, like) {
				seen["match in the other ASCII case"]++
			}
		}
		return true
	}
	cases := 500
	if raceDetectorEnabled {
		cases = 100
	}
	if err := quick.Check(property, &quick.Config{MaxCount: cases, Rand: rand.New(rand.NewSource(20261103))}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"indexable query", "probe finds rows LIKE drops", "query the index can't narrow",
		"router takes the index", "router takes the scan", "a match", "limit cuts the matches", "filtered",
		"query with a double quote", "query with a LIKE wildcard", "query with NUL", "query with FTS5 syntax",
		"query with an FTS5 keyword", "query with invalid UTF-8", "match in the other ASCII case",
	} {
		if seen[want] == 0 {
			t.Errorf("no search drew a %s", want)
		}
	}
	t.Logf("searches drawn: %v", seen)
}

// hasASCIICaseVariant reports whether some message in msgs contains query only
// with ASCII letters in the other case.
func hasASCIICaseVariant(query string, msgs []*Message) bool {
	if query == "" || strings.ContainsAny(query, "%_\x00") {
		return false
	}
	for _, m := range msgs {
		if !strings.Contains(m.Body, query) {
			return true
		}
	}
	return false
}

// Each rule the index path must follow to return LIKE's rows, on one store.
// LIKE ignores case for ASCII letters only, and its % and _ stay wildcards.
func TestSearchIndexPathFollowsLike(t *testing.T) {
	store := newTestStore(t)
	if !store.ftsEnabled {
		t.Skip("fts index not enabled in this sqlite build")
	}
	bodies := map[string]string{
		"ascii":   "Dinner at Nine",
		"accent":  "école",
		"ACCENT":  "ÉCOLE",
		"quote":   `she said "hi there"`,
		"syntax":  "NEAR(a b) AND c* ^d body:e",
		"percent": "50% off today",
		"under":   "file_name.txt",
		"kelvin":  "300 \u212a",
		"emoji":   "party 😀😀😀 time",
		"spaces":  "a   gap",
		"nul":     "before\x00after",
	}
	for id, body := range bodies {
		if err := store.UpsertMessage(&Message{MessageID: id, ConversationID: "c1", Body: body, TimestampMS: 1000}); err != nil {
			t.Fatalf("seed %s: %v", id, err)
		}
	}
	for _, tc := range []struct {
		query string
		want  []string
	}{
		{"DINNER", []string{"ascii"}},          // ASCII letters match in either case
		{"nine", []string{"ascii"}},            // ...
		{"éco", []string{"accent"}},            // é matches only é
		{"ÉCO", []string{"ACCENT"}},            // and É only É
		{"cole", []string{"accent", "ACCENT"}}, // the ASCII rest matches either case
		{`"hi`, []string{"quote"}},             // a double quote is a character
		{`said "hi there"`, []string{"quote"}}, // ...even around a phrase
		{"NEAR(a b)", []string{"syntax"}},      // FTS5 syntax is text
		{"c* ^d", []string{"syntax"}},          // ...
		{"body:e", []string{"syntax"}},         // ...a column filter too
		{"50%", []string{"percent"}},           // % stays a wildcard: "%50%%"
		{"50%today", []string{"percent"}},      // ...so this matches "50% off today"
		{"e_n", []string{"under"}},             // _ matches any one character
		{"file_name", []string{"under"}},       // ...including _
		{"300 k", nil},                         // the Kelvin sign isn't k to LIKE
		{"😀😀", []string{"emoji"}},              // multi-byte characters
		{"   ", []string{"spaces"}},            // three spaces
		{"after", nil},                         // LIKE stops reading a body at NUL
		{"fore", []string{"nul"}},              // ...but reads up to it
		{"", nil},                              // the empty query lists every message; checked below
	} {
		f := normalizedSearchFilter(SearchFilter{Limit: 50})
		like, err := store.searchMessagesLike(tc.query, f)
		if err != nil {
			t.Fatalf("searchMessagesLike(%q): %v", tc.query, err)
		}
		indexed, err := store.searchMessagesIndexed(tc.query, f)
		if err != nil {
			t.Fatalf("searchMessagesIndexed(%q): %v", tc.query, err)
		}
		if !reflect.DeepEqual(indexed, like) {
			t.Errorf("query %q: index path %q, LIKE %q", tc.query, messageIDs(indexed), messageIDs(like))
		}
		if tc.query == "" {
			if len(like) != len(bodies) {
				t.Errorf("empty query: LIKE found %d messages, want all %d", len(like), len(bodies))
			}
			continue
		}
		got := messageIDs(like)
		if len(got) == 0 {
			got = nil
		}
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("query %q: LIKE found %q, want %q", tc.query, got, tc.want)
		}
	}
}

func TestSearchIndexMatchBuildsFTS5sPhrases(t *testing.T) {
	for query, want := range map[string]string{
		"":                       "",
		"ab":                     "",
		"abc":                    `"abc"`,
		"a b":                    `"a b"`,
		`a"b`:                    `"a""b"`,
		`""`:                     "",
		`"""`:                    `""""""""`,
		"NEAR(a b)":              `"NEAR(a b)"`,
		"ab%cde_fg":              `"cde"`,
		"abc%def":                `"abc" "def"`,
		"%%abc__":                `"abc"`,
		"abc\x00def":             `"abc"`,
		"ab\x00cde":              "",
		"日本":                     "",
		"日本語":                    `"日本語"`,
		"é\u0301":                "",
		"\xc3\xc3\xc3":           "\"\xc3\xc3\xc3\"",
		"\x80\x80ab":             "",                           // a continuation byte starts no character
		"\xe6\x97\xa5\x80\x80ab": "\"\xe6\x97\xa5\x80\x80ab\"", // 日, a, b
	} {
		if got := searchIndexMatch(query); got != want {
			t.Errorf("searchIndexMatch(%q) = %q, want %q", query, got, want)
		}
	}
}

func TestQualifiedMessageColumnsQualifiesEveryColumn(t *testing.T) {
	plain := strings.Split(messageColumns, ", ")
	qualified := strings.Split(qualifiedMessageColumns("m"), ", ")
	if len(qualified) != len(plain) {
		t.Fatalf("qualifiedMessageColumns gives %d columns, messageColumns has %d", len(qualified), len(plain))
	}
	for i, column := range qualified {
		if column != "m."+plain[i] {
			t.Errorf("column %d = %q, want %q", i, column, "m."+plain[i])
		}
	}
}

var (
	routeStoreOnce       sync.Once
	routeStoreBytes      []byte
	routeStoreFTSEnabled bool
	routeStoreInitErr    error
)

// routeStore holds 4,000 messages that all contain "text", 3 that contain
// "zebra", a conversation of 3,000 messages and one of 5. The seeded SQLite
// image is built once per test process and copied per test so -race runs do
// not spend minutes rebuilding the same 4,000-row FTS5 trigram index.
func routeStore(t *testing.T) *Store {
	t.Helper()
	routeStoreOnce.Do(func() {
		dir, err := os.MkdirTemp("", "openmessage-route-store-*")
		if err != nil {
			routeStoreInitErr = fmt.Errorf("MkdirTemp: %w", err)
			return
		}
		defer os.RemoveAll(dir)
		path := filepath.Join(dir, "route.db")
		store, err := New(sqliteFileURI(path))
		if err != nil {
			routeStoreInitErr = fmt.Errorf("New: %w", err)
			return
		}
		routeStoreFTSEnabled = store.ftsEnabled
		if store.ftsEnabled {
			tx, err := store.db.Begin()
			if err != nil {
				store.Close()
				routeStoreInitErr = fmt.Errorf("Begin: %w", err)
				return
			}
			for i := 0; i < 4000; i++ {
				conv := "big"
				switch {
				case i < 5:
					conv = "tiny"
				case i >= 3005:
					conv = fmt.Sprintf("c%d", i%50)
				}
				body := fmt.Sprintf("filler text number %d", i)
				if i == 1 || i == 1000 || i == 3999 {
					body += " zebra"
				}
				if err := store.upsertMessageAndIndexTx(tx, &Message{MessageID: fmt.Sprintf("m%04d", i), ConversationID: conv, Body: body, TimestampMS: int64(i)}); err != nil {
					tx.Rollback()
					store.Close()
					routeStoreInitErr = fmt.Errorf("seed: %w", err)
					return
				}
			}
			if err := tx.Commit(); err != nil {
				store.Close()
				routeStoreInitErr = fmt.Errorf("Commit: %w", err)
				return
			}
			// Check incremental indexing here: New repairs a dirty index when
			// it reopens a copy, which would hide a regression from the tests.
			if inSync, err := searchIndexInSync(store.db); err != nil || !inSync {
				store.Close()
				routeStoreInitErr = fmt.Errorf("search index out of sync after seeding (in sync: %v, err: %v)", inSync, err)
				return
			}
			if _, err := store.db.Exec("PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
				store.Close()
				routeStoreInitErr = fmt.Errorf("wal_checkpoint: %w", err)
				return
			}
		}
		if err := store.Close(); err != nil {
			routeStoreInitErr = fmt.Errorf("Close: %w", err)
			return
		}
		data, err := os.ReadFile(path)
		if err != nil {
			routeStoreInitErr = fmt.Errorf("ReadFile: %w", err)
			return
		}
		routeStoreBytes = data
	})
	if routeStoreInitErr != nil {
		t.Fatalf("seed route store template: %v", routeStoreInitErr)
	}
	if !routeStoreFTSEnabled {
		t.Skip("fts index not enabled in this sqlite build")
	}
	path := filepath.Join(t.TempDir(), "route.db")
	if err := os.WriteFile(path, routeStoreBytes, 0o600); err != nil {
		t.Fatalf("write route store copy: %v", err)
	}
	store, err := New(sqliteFileURI(path))
	if err != nil {
		t.Fatalf("open route store copy: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	if !store.ftsEnabled {
		t.Fatalf("route store copy opened without FTS, though the template in this process had it")
	}
	return store
}

// sqliteFileURI names path as a SQLite URI. The driver ends a plain file name
// at its first '?', so New(path) under a TMPDIR or GOTMPDIR holding one would
// open and write another file. A URI's path is percent-encoded and SQLite
// decodes it, so '?', '#' and '%' stay part of the file name.
func sqliteFileURI(path string) string {
	return "file:" + (&url.URL{Path: filepath.ToSlash(path)}).EscapedPath()
}

func TestSQLiteFileURIKeepsReservedCharactersInPath(t *testing.T) {
	root := t.TempDir()
	name := "route?x=1#y%3F"
	if runtime.GOOS == "windows" {
		// Windows forbids '?' in file names; '#' and '%' still need escaping.
		name = "route#y%3F"
	}
	dir := filepath.Join(root, name)
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	path := filepath.Join(dir, "route.db")
	store, err := New(sqliteFileURI(path))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := store.UpsertMessage(&Message{MessageID: "m1", ConversationID: "c1", Body: "hello", TimestampMS: 1}); err != nil {
		store.Close()
		t.Fatalf("UpsertMessage: %v", err)
	}
	// New's DSN options still reach the driver after the URI's path.
	var limit int64
	if err := store.db.QueryRow("PRAGMA journal_size_limit").Scan(&limit); err != nil || limit != JournalSizeLimitBytes {
		store.Close()
		t.Fatalf("journal_size_limit = %d, err %v; want %d", limit, err, JournalSizeLimitBytes)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if info, err := os.Stat(path); err != nil || info.Size() == 0 {
		t.Fatalf("database at %q: info %v, err %v; want a non-empty file", path, info, err)
	}
	// The plain path would end at the '?' in dir's name.
	truncated := filepath.Join(root, "route")
	if _, err := os.Lstat(truncated); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Lstat(%q) err = %v, want not exist: New opened the path cut at '?'", truncated, err)
	}
}

// The router takes the index for a rare word and the scan for a common one,
// a query too short to look up, and a filter that keeps fewer messages than
// the index path would spend on its candidates. Every search returns LIKE's
// rows.
func TestSearchRoutesByCost(t *testing.T) {
	store := routeStore(t)
	for _, tc := range []struct {
		query string
		f     SearchFilter
		index bool
		want  int
	}{
		{"zebra", SearchFilter{}, true, 3},
		{"ZEBRA", SearchFilter{}, true, 3},
		{"zebra", SearchFilter{ConversationID: "big"}, true, 1},
		{"zebra", SearchFilter{ConversationID: "tiny"}, false, 1},
		{"zebra", SearchFilter{SinceMS: 1, UntilMS: 3}, false, 1},
		{"text", SearchFilter{}, false, 20},
		{"text", SearchFilter{ConversationID: "tiny"}, false, 5},
		{"ze", SearchFilter{}, false, 3},
		{"number 3999", SearchFilter{}, true, 1},
		{"no such words", SearchFilter{}, true, 0},
	} {
		f := normalizedSearchFilter(tc.f)
		pays, err := store.searchIndexPays(tc.query, f)
		if err != nil {
			t.Fatalf("searchIndexPays(%q, %+v): %v", tc.query, tc.f, err)
		}
		if pays != tc.index {
			t.Errorf("searchIndexPays(%q, %+v) = %v, want %v", tc.query, tc.f, pays, tc.index)
		}
		got, err := store.SearchMessagesFiltered(tc.query, tc.f)
		if err != nil {
			t.Fatalf("SearchMessagesFiltered(%q, %+v): %v", tc.query, tc.f, err)
		}
		like, err := store.searchMessagesLike(tc.query, f)
		if err != nil {
			t.Fatalf("searchMessagesLike(%q, %+v): %v", tc.query, tc.f, err)
		}
		if !reflect.DeepEqual(got, like) || len(got) != tc.want {
			t.Errorf("SearchMessagesFiltered(%q, %+v) = %q, want LIKE's %d: %q", tc.query, tc.f, messageIDs(got), tc.want, messageIDs(like))
		}
	}
}

// An index that fails a query is logged, and the scan answers, so the search
// returns LIKE's rows and no error.
func TestSearchLogsIndexErrorsAndScans(t *testing.T) {
	for _, tc := range []struct {
		name, breakIndex, logged string
	}{
		{"index gone", `DROP TABLE ` + searchIndexTable, "Message search index probe failed"},
		{"index without message IDs", `DROP TABLE ` + searchIndexTable + `; CREATE VIRTUAL TABLE ` + searchIndexTable + ` USING fts5(body, tokenize='trigram'); INSERT INTO ` + searchIndexTable + `(body) SELECT body FROM messages`, "Message search index query failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := routeStore(t)
			var logs bytes.Buffer
			store.SetLogger(zerolog.New(&logs))
			if _, err := store.db.Exec(tc.breakIndex); err != nil {
				t.Fatalf("break the index: %v", err)
			}
			got, err := store.SearchMessagesFiltered("zebra", SearchFilter{})
			if err != nil {
				t.Fatalf("SearchMessagesFiltered(): %v", err)
			}
			if want := []string{"m3999", "m1000", "m0001"}; !reflect.DeepEqual(messageIDs(got), want) {
				t.Errorf("SearchMessagesFiltered() = %q, want %q", messageIDs(got), want)
			}
			if !strings.Contains(logs.String(), tc.logged) || !strings.Contains(logs.String(), `"level":"error"`) {
				t.Errorf("log = %q, want an error %q", logs.String(), tc.logged)
			}
		})
	}
}

// Joining the external-content search index to messages by rowid preserves
// exact LIKE parity even when a legacy store contains a matching row with a
// NULL message_id (both return a scan error).
func TestSearchIndexPathMatchesLikeOnNullMessageID(t *testing.T) {
	store := routeStore(t)
	if _, err := store.db.Exec(`INSERT INTO messages (message_id, conversation_id, body, timestamp_ms) VALUES (NULL, 'c1', 'a zebra without an id', 5000)`); err != nil {
		t.Fatalf("insert a message without an ID: %v", err)
	}
	if err := store.rebuildFTS(); err != nil {
		t.Fatalf("rebuildFTS(): %v", err)
	}
	f := normalizedSearchFilter(SearchFilter{})
	if _, err := store.searchMessagesLike("zebra", f); err == nil {
		t.Errorf("searchMessagesLike(zebra) read a NULL message_id without an error")
	}
	if _, err := store.searchMessagesIndexed("zebra", f); err == nil {
		t.Errorf("searchMessagesIndexed(zebra) read a NULL message_id without an error")
	}
}

// Existing pre-versioned stores can hold stale equal-count FTS entries (for
// example body='' from an older status-only upsert) or missing entries.
// Reopening the store must detect both and rebuild messages_fts transactionally
// so authoritative FTS search never omits matching messages.
func TestSearchIndexRebuildsStaleEqualCountAndMissingEntriesOnReopen(t *testing.T) {
	t.Run("equal-count stale empty FTS body on legacy store", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "messages.db")
		store, err := New(path)
		if err != nil {
			t.Fatalf("New(): %v", err)
		}
		if !store.ftsEnabled {
			store.Close()
			t.Skip("fts index not enabled in this sqlite build")
		}
		if err := store.UpsertMessage(&Message{
			MessageID:      "m1",
			ConversationID: "c1",
			Body:           "unique zebra message",
			TimestampMS:    1000,
		}); err != nil {
			store.Close()
			t.Fatalf("UpsertMessage(): %v", err)
		}
		// Simulate a stale equal-count index (body indexed as '' while messages
		// holds 'unique zebra message') and no search_index_state row.
		for _, stmt := range []string{
			`INSERT INTO ` + searchIndexTable + `(` + searchIndexTable + `, rowid, message_id, body) SELECT 'delete', rowid, message_id, body FROM messages WHERE message_id = 'm1'`,
			`INSERT INTO ` + searchIndexTable + `(rowid, message_id, body) SELECT rowid, message_id, '' FROM messages WHERE message_id = 'm1'`,
			`DELETE FROM search_index_state`,
		} {
			if _, err := store.db.Exec(stmt); err != nil {
				store.Close()
				t.Fatalf("corrupt %s: %v", stmt, err)
			}
		}
		if err := store.Close(); err != nil {
			t.Fatalf("Close(): %v", err)
		}

		reopened, err := New(path)
		if err != nil {
			t.Fatalf("New(reopen): %v", err)
		}
		defer reopened.Close()

		got, err := reopened.SearchMessagesFiltered("zebra", SearchFilter{})
		if err != nil {
			t.Fatalf("SearchMessagesFiltered(zebra): %v", err)
		}
		if want := []string{"m1"}; !reflect.DeepEqual(messageIDs(got), want) {
			t.Fatalf("SearchMessagesFiltered(zebra) = %q, want %q", messageIDs(got), want)
		}
		if clean, err := searchIndexClean(reopened.db); err != nil || !clean {
			t.Fatalf("searchIndexClean() = %v, %v, want true, nil", clean, err)
		}
	})

	t.Run("missing FTS entry on reopen", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "messages.db")
		store, err := New(path)
		if err != nil {
			t.Fatalf("New(): %v", err)
		}
		if !store.ftsEnabled {
			store.Close()
			t.Skip("fts index not enabled in this sqlite build")
		}
		for _, msg := range []*Message{
			{MessageID: "m1", ConversationID: "c1", Body: "unique zebra message", TimestampMS: 1000},
			{MessageID: "m2", ConversationID: "c1", Body: "other message", TimestampMS: 2000},
		} {
			if err := store.UpsertMessage(msg); err != nil {
				store.Close()
				t.Fatalf("UpsertMessage(%s): %v", msg.MessageID, err)
			}
		}
		if _, err := store.db.Exec(`
			INSERT INTO ` + searchIndexTable + `(` + searchIndexTable + `, rowid, message_id, body)
			SELECT 'delete', rowid, message_id, body FROM messages WHERE message_id = 'm1'
		`); err != nil {
			store.Close()
			t.Fatalf("delete fts row: %v", err)
		}
		if err := store.Close(); err != nil {
			t.Fatalf("Close(): %v", err)
		}

		reopened, err := New(path)
		if err != nil {
			t.Fatalf("New(reopen): %v", err)
		}
		defer reopened.Close()

		got, err := reopened.SearchMessagesFiltered("zebra", SearchFilter{})
		if err != nil {
			t.Fatalf("SearchMessagesFiltered(zebra): %v", err)
		}
		if want := []string{"m1"}; !reflect.DeepEqual(messageIDs(got), want) {
			t.Fatalf("SearchMessagesFiltered(zebra) = %q, want %q", messageIDs(got), want)
		}
	})
}

// An older concurrent writer that updates messages and leaves an equal-count
// stale FTS entry trips the dirty trigger on messages. While dirty, the running
// store bypasses FTS and falls back to LIKE without clearing the dirty mark on
// subsequent synced writes; the next rebuildFTS repairs the index and clears it.
func TestSearchFallsBackWhenConcurrentLegacyWriterDirtiesIndex(t *testing.T) {
	store := newTestStore(t)
	if !store.ftsEnabled {
		t.Skip("fts index not enabled in this sqlite build")
	}
	if err := store.UpsertMessage(&Message{
		MessageID:      "m1",
		ConversationID: "c1",
		Body:           "unique zebra message",
		Status:         "sent",
		TimestampMS:    1000,
	}); err != nil {
		t.Fatalf("UpsertMessage(m1): %v", err)
	}

	// Simulate an older concurrent writer doing a status-only upsert that keeps
	// messages.body intact but leaves a stale index entry.
	for _, stmt := range []string{
		`UPDATE messages SET status = 'delivered' WHERE message_id = 'm1'`,
		`INSERT INTO ` + searchIndexTable + `(` + searchIndexTable + `, rowid, message_id, body) SELECT 'delete', rowid, message_id, body FROM messages WHERE message_id = 'm1'`,
		`INSERT INTO ` + searchIndexTable + `(rowid, message_id, body) SELECT rowid, message_id, '' FROM messages WHERE message_id = 'm1'`,
	} {
		if _, err := store.db.Exec(stmt); err != nil {
			t.Fatalf("simulate legacy writer (%s): %v", stmt, err)
		}
	}

	if clean, err := searchIndexClean(store.db); err != nil || clean {
		t.Fatalf("searchIndexClean() after legacy write = %v, %v, want false, nil", clean, err)
	}
	if pays, err := store.searchIndexPays("zebra", normalizedSearchFilter(SearchFilter{})); err != nil || pays {
		t.Fatalf("searchIndexPays() while dirty = %v, %v, want false, nil", pays, err)
	}
	got, err := store.SearchMessagesFiltered("zebra", SearchFilter{})
	if err != nil {
		t.Fatalf("SearchMessagesFiltered(zebra) while dirty: %v", err)
	}
	if want := []string{"m1"}; !reflect.DeepEqual(messageIDs(got), want) {
		t.Fatalf("SearchMessagesFiltered(zebra) while dirty = %q, want %q", messageIDs(got), want)
	}

	// A synced write from the current binary must not clear a pre-existing dirty mark.
	if err := store.UpsertMessage(&Message{
		MessageID:      "m2",
		ConversationID: "c1",
		Body:           "another message",
		TimestampMS:    2000,
	}); err != nil {
		t.Fatalf("UpsertMessage(m2): %v", err)
	}
	if clean, err := searchIndexClean(store.db); err != nil || clean {
		t.Fatalf("searchIndexClean() after synced write on dirty store = %v, %v, want false, nil", clean, err)
	}

	// Rebuilding repairs the index and restores clean state.
	if err := store.rebuildFTS(); err != nil {
		t.Fatalf("rebuildFTS(): %v", err)
	}
	if clean, err := searchIndexClean(store.db); err != nil || !clean {
		t.Fatalf("searchIndexClean() after rebuildFTS = %v, %v, want true, nil", clean, err)
	}
	indexed, err := store.searchMessagesIndexed("zebra", normalizedSearchFilter(SearchFilter{}))
	if err != nil {
		t.Fatalf("searchMessagesIndexed(zebra) after rebuild: %v", err)
	}
	if want := []string{"m1"}; !reflect.DeepEqual(messageIDs(indexed), want) {
		t.Fatalf("searchMessagesIndexed(zebra) after rebuild = %q, want %q", messageIDs(indexed), want)
	}
}

// A selective filter that retains at most searchIndexMinFilteredRows rows must
// choose the scan before counting the whole archive or probing messages_fts_v2.
func TestSearchNarrowFilterSkipsArchiveCountAndFTSProbe(t *testing.T) {
	store := routeStore(t)
	if _, err := store.db.Exec(`DROP TABLE ` + searchIndexTable); err != nil {
		t.Fatalf("DROP TABLE %s: %v", searchIndexTable, err)
	}
	store.messageCountMu.Lock()
	store.messageCountReadAt = time.Time{}
	store.messageCountMu.Unlock()
	for _, f := range []SearchFilter{
		{ConversationID: "tiny"},
		{SinceMS: 1, UntilMS: 3},
	} {
		pays, err := store.searchIndexPays("zebra", normalizedSearchFilter(f))
		if err != nil {
			t.Fatalf("searchIndexPays(zebra, %+v) probed dropped %s: %v", f, searchIndexTable, err)
		}
		if pays {
			t.Errorf("searchIndexPays(zebra, %+v) = true, want false", f)
		}
		store.messageCountMu.Lock()
		countedArchive := !store.messageCountReadAt.IsZero()
		store.messageCountMu.Unlock()
		if countedArchive {
			t.Errorf("searchIndexPays(zebra, %+v) counted the entire archive on a narrow filter", f)
		}
	}
}

// If a legacy writer dirties the index AFTER selectSearchIndexTrigram returned
// clean but BEFORE searchMessagesIndexedByTrigram executes, the indexed query
// checks search_index_state in the same SQLite read snapshot and returns
// errSearchIndexDirty instead of silently returning stale/empty rows.
func TestSearchIndexedQueryChecksDirtyInSameSnapshot(t *testing.T) {
	store := routeStore(t)
	f := normalizedSearchFilter(SearchFilter{})
	trigram, pays, err := store.selectSearchIndexTrigram("zebra", f)
	if err != nil || !pays || trigram == "" {
		t.Fatalf("selectSearchIndexTrigram(zebra) = %q, %v, %v, want non-empty, true, nil", trigram, pays, err)
	}
	// Simulate a legacy status-only writer committing between probe and query.
	for _, stmt := range []string{
		`UPDATE messages SET status = 'read' WHERE message_id = 'm3999'`,
		`INSERT INTO ` + searchIndexTable + `(` + searchIndexTable + `, rowid, message_id, body) SELECT 'delete', rowid, message_id, body FROM messages WHERE message_id = 'm3999'`,
		`INSERT INTO ` + searchIndexTable + `(rowid, message_id, body) SELECT rowid, message_id, '' FROM messages WHERE message_id = 'm3999'`,
	} {
		if _, err := store.db.Exec(stmt); err != nil {
			t.Fatalf("simulate legacy writer (%s): %v", stmt, err)
		}
	}
	if _, err := store.searchMessagesIndexedByTrigram("zebra", trigram, f); !errors.Is(err, errSearchIndexDirty) {
		t.Fatalf("searchMessagesIndexedByTrigram() err = %v, want errSearchIndexDirty", err)
	}
	got, err := store.SearchMessagesFiltered("zebra", SearchFilter{})
	if err != nil {
		t.Fatalf("SearchMessagesFiltered(zebra): %v", err)
	}
	if want := []string{"m3999", "m1000", "m0001"}; !reflect.DeepEqual(messageIDs(got), want) {
		t.Fatalf("SearchMessagesFiltered(zebra) = %q, want %q", messageIDs(got), want)
	}
}

// An older binary (such as v0.2.9) rebuilding the legacy messages_fts table in
// separate commits must never touch messages_fts_v2 or drop search results.
// Legacy messages_fts is preserved so a concurrently running v0.2.9 daemon
// keeps saving messages, while current-build deletes/edits and rebuilds scrub
// stale plaintext from legacy messages_fts best-effort without letting a
// damaged legacy index block store open.
func TestSearchIsolatedFromLegacyFTSTableRebuild(t *testing.T) {
	store := routeStore(t)
	// Simulate v0.2.9 creating and emptying the old messages_fts table without
	// writing to messages.
	for _, stmt := range []string{
		`CREATE VIRTUAL TABLE IF NOT EXISTS messages_fts USING fts5(message_id UNINDEXED, body, tokenize='trigram')`,
		`INSERT INTO messages_fts(message_id, body) VALUES ('revoked', 'secret revoked body')`,
		`INSERT INTO messages_fts(message_id, body) VALUES ('m3999', 'filler text number 3999 zebra')`,
	} {
		if _, err := store.db.Exec(stmt); err != nil {
			t.Fatalf("simulate legacy messages_fts (%s): %v", stmt, err)
		}
	}
	// Deleting a message scrubs it from both messages_fts_v2 and legacy messages_fts.
	if err := store.DeleteMessageByID("m3999"); err != nil {
		t.Fatalf("DeleteMessageByID(m3999): %v", err)
	}
	var legacyM3999 int
	if err := store.db.QueryRow(`SELECT count(*) FROM messages_fts WHERE message_id = 'm3999'`).Scan(&legacyM3999); err != nil {
		t.Fatalf("check legacy messages_fts delete: %v", err)
	}
	if legacyM3999 != 0 {
		t.Fatalf("deleted m3999 still present in legacy messages_fts")
	}
	// Rebuilding preserves legacy messages_fts for concurrent v0.2.9 writers while
	// scrubbing orphaned rows whose message_id is no longer in messages.
	if _, err := store.db.Exec(`UPDATE search_index_state SET dirty = 1 WHERE id = 1`); err != nil {
		t.Fatalf("mark dirty: %v", err)
	}
	if err := store.rebuildFTS(); err != nil {
		t.Fatalf("rebuildFTS(): %v", err)
	}
	var legacyExists, legacyOrphan int
	if err := store.db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE name = 'messages_fts'`).Scan(&legacyExists); err != nil {
		t.Fatalf("check legacy messages_fts exists: %v", err)
	}
	if legacyExists != 1 {
		t.Fatalf("legacy messages_fts was dropped, breaking concurrent v0.2.9 writers")
	}
	if err := store.db.QueryRow(`SELECT count(*) FROM messages_fts WHERE message_id = 'revoked'`).Scan(&legacyOrphan); err != nil {
		t.Fatalf("check legacy orphan scrubbed: %v", err)
	}
	if legacyOrphan != 0 {
		t.Fatalf("orphaned revoked body still present in legacy messages_fts after rebuild")
	}
	// Search on messages_fts_v2 remains intact even when legacy messages_fts is cleared.
	if _, err := store.db.Exec(`DELETE FROM messages_fts`); err != nil {
		t.Fatalf("clear legacy messages_fts: %v", err)
	}
	got, err := store.SearchMessagesFiltered("zebra", SearchFilter{})
	if err != nil {
		t.Fatalf("SearchMessagesFiltered(zebra): %v", err)
	}
	if want := []string{"m1000", "m0001"}; !reflect.DeepEqual(messageIDs(got), want) {
		t.Fatalf("SearchMessagesFiltered(zebra) = %q, want %q", messageIDs(got), want)
	}
}

// A damaged legacy messages_fts table (e.g. missing messages_fts_config) must
// never block opening the store or rebuilding messages_fts_v2.
func TestSearchOpenSucceedsWithDamagedLegacyFTS(t *testing.T) {
	path := filepath.Join(t.TempDir(), "messages.db")
	store, err := New(path)
	if err != nil {
		t.Fatalf("New(): %v", err)
	}
	if !store.ftsEnabled {
		store.Close()
		t.Skip("fts index not enabled in this sqlite build")
	}
	if err := store.UpsertMessage(&Message{
		MessageID:      "m1",
		ConversationID: "c1",
		Body:           "intact zebra message",
		TimestampMS:    1000,
	}); err != nil {
		store.Close()
		t.Fatalf("UpsertMessage(): %v", err)
	}
	for _, stmt := range []string{
		`CREATE VIRTUAL TABLE IF NOT EXISTS messages_fts USING fts5(message_id UNINDEXED, body, tokenize='trigram')`,
		`INSERT INTO messages_fts(message_id, body) VALUES ('m1', 'intact zebra message')`,
		`PRAGMA writable_schema = ON`,
		`DELETE FROM sqlite_master WHERE name = 'messages_fts_config'`,
		`PRAGMA writable_schema = OFF`,
		`UPDATE search_index_state SET dirty = 1 WHERE id = 1`,
	} {
		if _, err := store.db.Exec(stmt); err != nil {
			store.Close()
			t.Fatalf("damage legacy fts (%s): %v", stmt, err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close(): %v", err)
	}

	reopened, err := New(path)
	if err != nil {
		t.Fatalf("New(reopen with damaged legacy messages_fts): %v", err)
	}
	defer reopened.Close()

	got, err := reopened.SearchMessagesFiltered("zebra", SearchFilter{})
	if err != nil {
		t.Fatalf("SearchMessagesFiltered(zebra): %v", err)
	}
	if want := []string{"m1"}; !reflect.DeepEqual(messageIDs(got), want) {
		t.Fatalf("SearchMessagesFiltered(zebra) = %q, want %q", messageIDs(got), want)
	}
	// Deleting m1 must also scrub plaintext directly from messages_fts_content
	// even though messages_fts_config is missing.
	if err := reopened.DeleteMessageByID("m1"); err != nil {
		t.Fatalf("DeleteMessageByID(m1): %v", err)
	}
	var remainingLegacyContent int
	if err := reopened.db.QueryRow(`SELECT count(*) FROM messages_fts_content WHERE c0 = 'm1'`).Scan(&remainingLegacyContent); err != nil {
		t.Fatalf("check messages_fts_content: %v", err)
	}
	if remainingLegacyContent != 0 {
		t.Fatalf("revoked m1 plaintext still present in messages_fts_content with missing config")
	}
}

// External-content messages_fts_v2 stores no _content shadow table at all (so
// legacy v0.2.9 deletes and edits never leave duplicate plaintext in v2, and
// legacy deletes remain O(1) independent of v2 health). Current-build group
// deletes also scrub NULL-ID rows cleanly, and a NULL message_id never disables
// legacy orphan scrubbing.
func TestSearchExternalContentHasNoContentTableAndHandlesNullIDDeletes(t *testing.T) {
	store := newTestStore(t)
	if !store.ftsEnabled {
		t.Skip("fts index not enabled in this sqlite build")
	}
	var v2ContentTable int
	if err := store.db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE name = '` + searchIndexTable + `_content'`).Scan(&v2ContentTable); err != nil {
		t.Fatalf("check %s_content: %v", searchIndexTable, err)
	}
	if v2ContentTable != 0 {
		t.Fatalf("%s_content exists, want external-content index with zero duplicate plaintext storage", searchIndexTable)
	}

	if err := store.UpsertMessage(&Message{
		MessageID:      "secret-1",
		ConversationID: "grp1",
		Body:           "top secret group message",
		TimestampMS:    1000,
	}); err != nil {
		t.Fatalf("UpsertMessage(): %v", err)
	}
	// Simulate v0.2.9 deleting a group directly from messages (must succeed even
	// if v2 shadow tables were damaged, and sets dirty = 1).
	if _, err := store.db.Exec(`DELETE FROM messages WHERE conversation_id = 'grp1'`); err != nil {
		t.Fatalf("legacy DELETE FROM messages: %v", err)
	}
	if clean, err := searchIndexClean(store.db); err != nil || clean {
		t.Fatalf("searchIndexClean() after legacy delete = %v, %v, want false, nil", clean, err)
	}

	// Verify NULL message_id in messages does not block legacy orphan scrub and
	// that deleting a conversation containing a NULL message_id cleans both FTS
	// indexes while preserving clean state.
	for _, stmt := range []string{
		`CREATE VIRTUAL TABLE IF NOT EXISTS messages_fts USING fts5(message_id UNINDEXED, body, tokenize='trigram')`,
		`INSERT INTO messages_fts(message_id, body) VALUES ('orphan-1', 'stale orphan body')`,
		`INSERT INTO messages_fts(message_id, body) VALUES (NULL, 'null id secret')`,
		`INSERT INTO messages(message_id, conversation_id, body, timestamp_ms) VALUES (NULL, 'c-null', 'null id secret', 2000)`,
		`UPDATE search_index_state SET dirty = 1 WHERE id = 1`,
	} {
		if _, err := store.db.Exec(stmt); err != nil {
			t.Fatalf("seed null/orphan (%s): %v", stmt, err)
		}
	}
	if err := store.rebuildFTS(); err != nil {
		t.Fatalf("rebuildFTS(): %v", err)
	}
	var remainingOrphans int
	if err := store.db.QueryRow(`SELECT count(*) FROM messages_fts WHERE message_id = 'orphan-1'`).Scan(&remainingOrphans); err != nil {
		t.Fatalf("check legacy orphan: %v", err)
	}
	if remainingOrphans != 0 {
		t.Fatalf("NULL message_id disabled legacy orphan scrub")
	}

	// Now delete conversation 'c-null' on a clean store.
	if err := store.UpsertConversation(&Conversation{ConversationID: "c-null", Name: "Null Conv"}); err != nil {
		t.Fatalf("UpsertConversation(): %v", err)
	}
	if _, err := store.db.Exec(`INSERT INTO messages_fts(message_id, body) VALUES (NULL, 'null id secret')`); err != nil {
		t.Fatalf("seed legacy null row: %v", err)
	}
	if err := store.DeleteConversation("c-null"); err != nil {
		t.Fatalf("DeleteConversation(c-null): %v", err)
	}
	var remainingLegacyNull int
	if err := store.db.QueryRow(`SELECT count(*) FROM messages_fts WHERE message_id IS NULL`).Scan(&remainingLegacyNull); err != nil {
		t.Fatalf("check legacy null deleted: %v", err)
	}
	if remainingLegacyNull != 0 {
		t.Fatalf("NULL message_id row remained in legacy messages_fts after conversation delete")
	}
	if _, err := store.db.Exec(`INSERT INTO ` + searchIndexTable + `(` + searchIndexTable + `) VALUES('integrity-check')`); err != nil {
		t.Fatalf("FTS5 integrity-check after NULL-ID delete: %v", err)
	}
	if clean, err := searchIndexClean(store.db); err != nil || !clean {
		t.Fatalf("searchIndexClean() after NULL-ID delete = %v, %v, want true, nil", clean, err)
	}
}

// Missing messages_fts_v2_config or messages_fts_v2_docsize shadow tables must
// be detected and recovered cleanly on open without failing New(path), and a
// damaged v2 index must never block legacy deletes on messages.
func TestSearchOpenRecoversFromMissingV2ShadowTables(t *testing.T) {
	for _, shadow := range []string{"_config", "_docsize"} {
		t.Run("missing"+shadow, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "messages.db")
			store, err := New(path)
			if err != nil {
				t.Fatalf("New(): %v", err)
			}
			if !store.ftsEnabled {
				store.Close()
				t.Skip("fts index not enabled in this sqlite build")
			}
			if err := store.UpsertMessage(&Message{
				MessageID:      "m1",
				ConversationID: "c1",
				Body:           "recoverable zebra message",
				TimestampMS:    1000,
			}); err != nil {
				store.Close()
				t.Fatalf("UpsertMessage(): %v", err)
			}
			if err := store.UpsertMessage(&Message{
				MessageID:      "m2",
				ConversationID: "c2",
				Body:           "to be deleted by legacy writer",
				TimestampMS:    2000,
			}); err != nil {
				store.Close()
				t.Fatalf("UpsertMessage(m2): %v", err)
			}
			for _, stmt := range []string{
				`PRAGMA writable_schema = ON`,
				`DELETE FROM sqlite_master WHERE name = '` + searchIndexTable + shadow + `'`,
				`PRAGMA writable_schema = OFF`,
			} {
				if _, err := store.db.Exec(stmt); err != nil {
					store.Close()
					t.Fatalf("damage v2 %s (%s): %v", shadow, stmt, err)
				}
			}
			// Even with a missing v2 shadow table, a raw legacy DELETE on messages must succeed.
			if _, err := store.db.Exec(`DELETE FROM messages WHERE message_id = 'm2'`); err != nil {
				store.Close()
				t.Fatalf("legacy DELETE with missing v2 %s failed: %v", shadow, err)
			}
			if err := store.Close(); err != nil {
				t.Fatalf("Close(): %v", err)
			}

			reopened, err := New(path)
			if err != nil {
				t.Fatalf("New(reopen with missing %s%s): %v", searchIndexTable, shadow, err)
			}
			defer reopened.Close()

			got, err := reopened.SearchMessagesFiltered("zebra", SearchFilter{})
			if err != nil {
				t.Fatalf("SearchMessagesFiltered(zebra): %v", err)
			}
			if want := []string{"m1"}; !reflect.DeepEqual(messageIDs(got), want) {
				t.Fatalf("SearchMessagesFiltered(zebra) = %q, want %q", messageIDs(got), want)
			}
		})
	}
}

// Empty or invalid _config version, missing FTS5 structure blob 10, and
// missing triggers must be detected BEFORE recreating triggers so reopen
// rebuilds the index and keeps both FTS MATCH queries and message saves working.
func TestSearchOpenRecoversBrokenConfigAndMissingTrigger(t *testing.T) {
	assertRecoveredAndQueryable := func(t *testing.T, reopened *Store) {
		t.Helper()
		if !reopened.ftsEnabled {
			t.Fatalf("reopened.ftsEnabled = false, want true")
		}
		if err := reopened.UpsertMessage(&Message{MessageID: "m2", ConversationID: "c1", Body: "zebra two", TimestampMS: 2000}); err != nil {
			t.Fatalf("UpsertMessage after recovery: %v", err)
		}
		got, err := queryIDs(t, reopened, `SELECT message_id FROM `+searchIndexTable+` WHERE `+searchIndexTable+` MATCH '"zebra"'`)
		if err != nil {
			t.Fatalf("MATCH zebra after recovery: %v", err)
		}
		if !got["m1"] || !got["m2"] {
			t.Fatalf("MATCH zebra after recovery = %v, want both m1 and m2", got)
		}
	}

	for _, tc := range []struct {
		name string
		sql  string
	}{
		{"empty _config table", `DELETE FROM ` + searchIndexTable + `_config`},
		{"unsupported _config version", `UPDATE ` + searchIndexTable + `_config SET v = 999 WHERE k = 'version'`},
		{"missing FTS5 structure blob 10", `DELETE FROM ` + searchIndexTable + `_data WHERE id = 10`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "messages.db")
			store, err := New(path)
			if err != nil {
				t.Fatalf("New(): %v", err)
			}
			if !store.ftsEnabled {
				store.Close()
				t.Skip("fts index not enabled in this sqlite build")
			}
			if err := store.UpsertMessage(&Message{MessageID: "m1", ConversationID: "c1", Body: "zebra one", TimestampMS: 1000}); err != nil {
				store.Close()
				t.Fatalf("UpsertMessage(): %v", err)
			}
			if _, err := store.db.Exec(tc.sql); err != nil {
				store.Close()
				t.Fatalf("%s: %v", tc.name, err)
			}
			store.Close()

			reopened, err := New(path)
			if err != nil {
				t.Fatalf("New(reopen %s): %v", tc.name, err)
			}
			defer reopened.Close()
			assertRecoveredAndQueryable(t, reopened)
		})
	}

	t.Run("missing update trigger with legacy edit forces rebuild", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "messages.db")
		store, err := New(path)
		if err != nil {
			t.Fatalf("New(): %v", err)
		}
		if !store.ftsEnabled {
			store.Close()
			t.Skip("fts index not enabled in this sqlite build")
		}
		if err := store.UpsertMessage(&Message{MessageID: "m1", ConversationID: "c1", Body: "original body", TimestampMS: 1000}); err != nil {
			store.Close()
			t.Fatalf("UpsertMessage(): %v", err)
		}
		for _, stmt := range []string{
			`DROP TRIGGER trg_messages_search_index_update`,
			`UPDATE messages SET body = 'edited zebra body' WHERE message_id = 'm1'`,
		} {
			if _, err := store.db.Exec(stmt); err != nil {
				store.Close()
				t.Fatalf("%s: %v", stmt, err)
			}
		}
		store.Close()

		reopened, err := New(path)
		if err != nil {
			t.Fatalf("New(reopen missing trigger): %v", err)
		}
		defer reopened.Close()
		assertRecoveredAndQueryable(t, reopened)
	})
}

// Malformed UTF-8 queries bypass FTS directly so standalone continuation bytes
// cannot expand into huge FTS5 phrase queries.
func TestSearchMalformedUTF8BypassesFTS(t *testing.T) {
	store := routeStore(t)
	malformed := "ab" + strings.Repeat("\x80", 10000) + "c"
	f := normalizedSearchFilter(SearchFilter{})
	pays, err := store.searchIndexPays(malformed, f)
	if err != nil {
		t.Fatalf("searchIndexPays(malformed): %v", err)
	}
	if pays {
		t.Fatalf("searchIndexPays(malformed) = true, want false")
	}
	got, err := store.SearchMessagesFiltered(malformed, SearchFilter{})
	if err != nil {
		t.Fatalf("SearchMessagesFiltered(malformed): %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("SearchMessagesFiltered(malformed) = %q, want empty", messageIDs(got))
	}
}

// Long multi-phrase queries with many common words plus one rare trigram must
// retrieve candidates using only the single rare trigram (bounded postings
// scan) and verify the full LIKE pattern on those stored rows.
func TestSearchLongMultiPhraseQueryUsesSingleRareTrigram(t *testing.T) {
	store := routeStore(t)
	query := "filler%text%number%filler%text%number%filler%text%zebra"
	f := normalizedSearchFilter(SearchFilter{})
	trigram, pays, err := store.selectSearchIndexTrigram(query, f)
	if err != nil {
		t.Fatalf("selectSearchIndexTrigram(): %v", err)
	}
	if !pays || trigram == "" {
		t.Fatalf("selectSearchIndexTrigram() = %q, %v, want selective trigram", trigram, pays)
	}
	got, err := store.SearchMessagesFiltered(query, SearchFilter{})
	if err != nil {
		t.Fatalf("SearchMessagesFiltered(): %v", err)
	}
	like, err := store.searchMessagesLike(query, f)
	if err != nil {
		t.Fatalf("searchMessagesLike(): %v", err)
	}
	if !reflect.DeepEqual(got, like) {
		t.Fatalf("SearchMessagesFiltered() = %q, want LIKE's %q", messageIDs(got), messageIDs(like))
	}
}

// Two common terms occurring in disjoint halves of the store produce zero
// candidates, but intersecting their postings lists is expensive. Because every
// trigram exceeds the postings cap, searchIndexPays must reject FTS without
// routing to the indexed path.
func TestSearchRejectsDisjointCommonTrigrams(t *testing.T) {
	store := newTestStore(t)
	if !store.ftsEnabled {
		t.Skip("fts index not enabled in this sqlite build")
	}
	tx, err := store.db.Begin()
	if err != nil {
		t.Fatalf("Begin(): %v", err)
	}
	for i := 0; i < 4000; i++ {
		body := "alpha common half"
		if i%2 == 1 {
			body = "beta disjoint half"
		}
		if err := store.upsertMessageAndIndexTx(tx, &Message{
			MessageID:      fmt.Sprintf("d%04d", i),
			ConversationID: "c1",
			Body:           body,
			TimestampMS:    int64(i + 1),
		}); err != nil {
			tx.Rollback()
			t.Fatalf("seed %d: %v", i, err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("Commit(): %v", err)
	}

	f := normalizedSearchFilter(SearchFilter{})
	pays, err := store.searchIndexPays("alpha%beta", f)
	if err != nil {
		t.Fatalf("searchIndexPays(alpha%%beta): %v", err)
	}
	if pays {
		t.Fatalf("searchIndexPays(alpha%%beta) = true, want false when every trigram is common")
	}
	got, err := store.SearchMessagesFiltered("alpha%beta", SearchFilter{})
	if err != nil {
		t.Fatalf("SearchMessagesFiltered(alpha%%beta): %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("SearchMessagesFiltered(alpha%%beta) = %q, want empty", messageIDs(got))
	}
}

// Patterns exceeding SQLite's SQLITE_MAX_LIKE_PATTERN_LENGTH (50,000 bytes,
// including the surrounding '%' wildcards) must bypass FTS so SearchMessagesFiltered
// preserves the LIKE scan's error instead of returning an empty slice on zero
// FTS candidates.
func TestSearchOversizedLikePatternErrorParity(t *testing.T) {
	store := routeStore(t)
	for _, tc := range []struct {
		name    string
		query   string
		wantErr bool
	}{
		{"ascii at exact 50000-byte limit", strings.Repeat("z", 49998), false},
		{"ascii one byte over limit", strings.Repeat("z", 49999), true},
		{"ascii 50000 bytes plus wildcards", strings.Repeat("z", 50000), true},
		{"multibyte unicode at exact 50000-byte limit", strings.Repeat("日", 16666), false},
		{"multibyte unicode over limit", strings.Repeat("日", 16667), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := normalizedSearchFilter(SearchFilter{})
			_, likeErr := store.searchMessagesLike(tc.query, f)
			if (likeErr != nil) != tc.wantErr {
				t.Fatalf("searchMessagesLike(%s) err = %v, wantErr = %v", tc.name, likeErr, tc.wantErr)
			}
			_, gotErr := store.SearchMessagesFiltered(tc.query, SearchFilter{})
			if (gotErr != nil) != tc.wantErr {
				t.Fatalf("SearchMessagesFiltered(%s) err = %v, wantErr = %v (likeErr = %v)", tc.name, gotErr, tc.wantErr, likeErr)
			}
		})
	}
}

func BenchmarkSearchNarrowFilterDisjointCommonTerms(b *testing.B) {
	store, err := New(filepath.Join(b.TempDir(), "bench.db"))
	if err != nil {
		b.Fatalf("New(): %v", err)
	}
	defer store.Close()
	if !store.ftsEnabled {
		b.Skip("fts index not enabled in this sqlite build")
	}
	tx, err := store.db.Begin()
	if err != nil {
		b.Fatalf("Begin(): %v", err)
	}
	for i := 0; i < 20000; i++ {
		conv := "bulk"
		if i < 5 {
			conv = "tiny"
		}
		body := "alpha common half"
		if i%2 == 1 {
			body = "beta disjoint half"
		}
		if err := store.upsertMessageAndIndexTx(tx, &Message{
			MessageID:      fmt.Sprintf("b%05d", i),
			ConversationID: conv,
			Body:           body,
			TimestampMS:    int64(i + 1),
		}); err != nil {
			tx.Rollback()
			b.Fatalf("seed %d: %v", i, err)
		}
	}
	if err := tx.Commit(); err != nil {
		b.Fatalf("Commit(): %v", err)
	}

	b.Run("narrow-conversation-filter", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			if _, err := store.SearchMessagesFiltered("alpha%beta", SearchFilter{ConversationID: "tiny"}); err != nil {
				b.Fatalf("SearchMessagesFiltered: %v", err)
			}
		}
	})
	b.Run("unfiltered-disjoint-common-trigrams", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			if _, err := store.SearchMessagesFiltered("alpha%beta", SearchFilter{}); err != nil {
				b.Fatalf("SearchMessagesFiltered: %v", err)
			}
		}
	})
	b.Run("long-multi-phrase-with-rare-trigram", func(b *testing.B) {
		query := "alpha%common%half%alpha%common%half%alpha%common%qxj"
		for i := 0; i < b.N; i++ {
			if _, err := store.SearchMessagesFiltered(query, SearchFilter{}); err != nil {
				b.Fatalf("SearchMessagesFiltered: %v", err)
			}
		}
	})
}
