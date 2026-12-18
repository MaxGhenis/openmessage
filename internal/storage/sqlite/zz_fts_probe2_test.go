package sqlite

// THROWAWAY PROBE — never commit.

import (
	"database/sql"
	"fmt"
	"math/rand"
	"path/filepath"
	"strings"
	"testing"
)

func TestZZProbeFTSEdges(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "p.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	probeExec(t, db, `CREATE TABLE msg (id TEXT PRIMARY KEY, body TEXT NOT NULL DEFAULT '') STRICT`)
	probeExec(t, db, `CREATE VIRTUAL TABLE f USING fts5(body, content='msg', content_rowid='rowid', tokenize='trigram case_sensitive 0', detail=none, columnsize=0)`)
	probeExec(t, db, `CREATE TRIGGER ai AFTER INSERT ON msg BEGIN INSERT INTO f(rowid, body) VALUES (new.rowid, new.body); END`)
	probeExec(t, db, `CREATE TRIGGER ad AFTER DELETE ON msg BEGIN INSERT INTO f(f, rowid, body) VALUES ('delete', old.rowid, old.body); END`)
	t.Logf("schema objects: %v", probeStrings(t, db, `SELECT type || ':' || name FROM sqlite_schema ORDER BY name`))
	t.Logf("table_list: %v", probeStrings(t, db, `SELECT name || ':' || type || ':' || strict FROM pragma_table_list WHERE schema='main' ORDER BY name`))

	// Diacritics default: does 'cafe' match 'café' through the index? (LIKE says no.)
	probeExec(t, db, `INSERT INTO msg VALUES ('d1', 'café au lait')`)
	t.Logf("default diacritics: like=%v fts=%v", probeStrings(t, db, `SELECT id FROM msg WHERE body LIKE '%cafe%'`),
		probeStrings(t, db, `SELECT id FROM f JOIN msg ON msg.rowid=f.rowid WHERE f.body LIKE '%cafe%'`))
	t.Logf("fts candidates for cafe (MATCH): %v", probeStrings(t, db, `SELECT rowid FROM f WHERE f MATCH '"caf" AND "afe"'`))

	// Random bytes (invalid UTF-8, NULs) as bodies and queries.
	r := rand.New(rand.NewSource(1))
	alphabet := []string{"a", "b", "A", "B", "\x00", "\xff", "\xc3", "\xa9", "é", "É", "%", "_", "\xe2\x82", "😀", "\xf0\x9f", " "}
	randStr := func(n int) string {
		var sb strings.Builder
		for range n {
			sb.WriteString(alphabet[r.Intn(len(alphabet))])
		}
		return sb.String()
	}
	var bodies []string
	for i := range 400 {
		b := randStr(r.Intn(12))
		bodies = append(bodies, b)
		probeExec(t, db, `INSERT INTO msg VALUES (?, ?)`, fmt.Sprintf("r%04d", i), b)
	}
	mismatches := 0
	for i := range 3000 {
		var q string
		if i%2 == 0 {
			b := bodies[r.Intn(len(bodies))]
			if len(b) == 0 {
				continue
			}
			s := r.Intn(len(b))
			e := s + r.Intn(len(b)-s+1)
			q = b[s:e]
		} else {
			q = randStr(1 + r.Intn(5))
		}
		want := probeStrings(t, db, `SELECT id FROM msg WHERE body LIKE '%' || ? || '%' ORDER BY id`, q)
		got := probeStrings(t, db, `SELECT msg.id FROM f JOIN msg ON msg.rowid=f.rowid WHERE f.body LIKE '%' || ? || '%' ORDER BY msg.id`, q)
		if strings.Join(want, ",") != strings.Join(got, ",") {
			mismatches++
			if mismatches <= 8 {
				t.Logf("MISMATCH q=%q like=%d fts=%d", q, len(want), len(got))
			}
		}
	}
	t.Logf("random-bytes mismatches: %d", mismatches)

	// Does the FTS integrity-check (rank=1, compares to content) catch drift?
	_, err = db.Exec(`INSERT INTO f(f, rank) VALUES ('integrity-check', 1)`)
	t.Logf("clean integrity-check: %v", err)
	probeExec(t, db, `INSERT INTO f(rowid, body) VALUES (99999, 'phantom')`)
	_, err = db.Exec(`INSERT INTO f(f, rank) VALUES ('integrity-check', 1)`)
	t.Logf("phantom row integrity-check: %v", err)
	_, err = db.Exec(`INSERT INTO f(f, rank) VALUES ('integrity-check', 0)`)
	t.Logf("phantom row integrity-check rank0: %v", err)
	probeExec(t, db, `INSERT INTO f(f) VALUES ('rebuild')`)
	probeExec(t, db, `DROP TRIGGER ai`)
	probeExec(t, db, `INSERT INTO msg VALUES ('unindexed', 'hello there')`)
	_, err = db.Exec(`INSERT INTO f(f, rank) VALUES ('integrity-check', 1)`)
	t.Logf("missing row integrity-check: %v", err)
	t.Logf("PRAGMA integrity_check with missing row: %v", probeStrings(t, db, `PRAGMA integrity_check`))
}
