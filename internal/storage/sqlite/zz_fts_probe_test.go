package sqlite

// THROWAWAY PROBE — never commit. Settles FTS5 capability questions on the
// repo's modernc SQLite build.

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

func probeExec(t *testing.T, db *sql.DB, q string, args ...any) {
	t.Helper()
	if _, err := db.Exec(q, args...); err != nil {
		t.Fatalf("%v\n%s", err, q)
	}
}

func probeStrings(t *testing.T, db *sql.DB, q string, args ...any) []string {
	t.Helper()
	rows, err := db.Query(q, args...)
	if err != nil {
		t.Fatalf("%v\n%s", err, q)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s sql.NullString
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s.String)
	}
	return out
}

func TestZZProbeFTSCapability(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "p.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	t.Logf("version %v", probeStrings(t, db, "SELECT sqlite_version()"))
	t.Logf("fts opts %v", probeStrings(t, db, "SELECT compile_options FROM pragma_compile_options WHERE compile_options LIKE '%FTS%' OR compile_options LIKE '%ICU%' OR compile_options LIKE '%LIKE%'"))

	probeExec(t, db, `PRAGMA foreign_keys=ON`)
	probeExec(t, db, `CREATE TABLE conv (id TEXT PRIMARY KEY) STRICT`)
	probeExec(t, db, `CREATE TABLE msg (id TEXT PRIMARY KEY, conv TEXT NOT NULL REFERENCES conv(id) ON DELETE CASCADE, body TEXT NOT NULL DEFAULT '', t INTEGER NOT NULL) STRICT`)
	for _, detail := range []string{"full", "none"} {
		probeExec(t, db, fmt.Sprintf(`CREATE VIRTUAL TABLE f_%s USING fts5(body, content='msg', content_rowid='rowid', tokenize='trigram case_sensitive 0 remove_diacritics 0', detail=%s)`, detail, detail))
		probeExec(t, db, fmt.Sprintf(`CREATE TRIGGER msg_ai_%[1]s AFTER INSERT ON msg BEGIN INSERT INTO f_%[1]s(rowid, body) VALUES (new.rowid, new.body); END`, detail))
		probeExec(t, db, fmt.Sprintf(`CREATE TRIGGER msg_ad_%[1]s AFTER DELETE ON msg BEGIN INSERT INTO f_%[1]s(f_%[1]s, rowid, body) VALUES ('delete', old.rowid, old.body); END`, detail))
		probeExec(t, db, fmt.Sprintf(`CREATE TRIGGER msg_au_%[1]s AFTER UPDATE OF body ON msg WHEN old.body IS NOT new.body BEGIN INSERT INTO f_%[1]s(f_%[1]s, rowid, body) VALUES ('delete', old.rowid, old.body); INSERT INTO f_%[1]s(rowid, body) VALUES (new.rowid, new.body); END`, detail))
	}
	probeExec(t, db, `INSERT INTO conv VALUES ('c1'), ('c2')`)
	bodies := []string{"abca xcab", "abcab", "Hello World", "héllo wörld", "HÉLLO", "100% sure", "a_c def", "ab", "x", "日本語のテキスト", "emoji 😀😀 ok", "", "zzz"}
	for i, b := range bodies {
		probeExec(t, db, `INSERT INTO msg VALUES (?, ?, ?, ?)`, fmt.Sprintf("m%02d", i), []string{"c1", "c2"}[i%2], b, i+1)
	}
	patterns := []string{"abcab", "abc", "ab", "a", "", "hello", "HELLO", "héllo", "HÉLLO", "éllo", "ÉLLO", "100%", "1_0", "a_c", "%", "_", "日本語", "日本", "😀😀 ", "😀", "o w", "wor%d", "llo%wö"}
	for _, detail := range []string{"full", "none"} {
		for _, p := range patterns {
			want := probeStrings(t, db, `SELECT id FROM msg WHERE body LIKE '%' || ? || '%' ORDER BY id`, p)
			got := probeStrings(t, db, fmt.Sprintf(`SELECT m.id FROM f_%[1]s AS f JOIN msg AS m ON m.rowid = f.rowid WHERE f.body LIKE '%%' || ? || '%%' ORDER BY m.id`, detail), p)
			plan := explainPlanLines(t, db, fmt.Sprintf(`SELECT m.id FROM f_%[1]s AS f JOIN msg AS m ON m.rowid = f.rowid WHERE f.body LIKE '%%' || ? || '%%' ORDER BY m.t DESC LIMIT 5`, detail), p)
			mark := "ok"
			if strings.Join(want, ",") != strings.Join(got, ",") {
				mark = "MISMATCH"
			}
			t.Logf("%s detail=%s %q like=%v fts=%v plan=%q", mark, detail, p, want, got, plan)
		}
	}
	// Upsert path fires UPDATE trigger
	probeExec(t, db, `INSERT INTO msg VALUES ('m00','c1','new body xyz',1) ON CONFLICT(id) DO UPDATE SET body=excluded.body`)
	t.Logf("after upsert: %v", probeStrings(t, db, `SELECT m.id FROM f_none f JOIN msg m ON m.rowid=f.rowid WHERE f.body LIKE '%body xyz%'`))
	// cascade delete fires DELETE trigger
	probeExec(t, db, `DELETE FROM conv WHERE id='c2'`)
	for _, detail := range []string{"full", "none"} {
		var n int
		db.QueryRow(fmt.Sprintf(`SELECT count(*) FROM f_%s`, detail)).Scan(&n)
		_, err := db.Exec(fmt.Sprintf(`INSERT INTO f_%[1]s(f_%[1]s, rank) VALUES ('integrity-check', 1)`, detail))
		t.Logf("detail=%s count=%d integrity-check err=%v", detail, n, err)
	}
	t.Logf("integrity_check: %v", probeStrings(t, db, `PRAGMA integrity_check`))
	// Rowid preservation across VACUUM and VACUUM INTO.
	before := probeStrings(t, db, `SELECT id || ':' || rowid FROM msg ORDER BY id`)
	probeExec(t, db, `DELETE FROM msg WHERE id IN ('m02','m04')`)
	probeExec(t, db, `INSERT INTO msg VALUES ('m99','c1','late row',99)`)
	before = probeStrings(t, db, `SELECT id || ':' || rowid FROM msg ORDER BY id`)
	probeExec(t, db, `VACUUM`)
	after := probeStrings(t, db, `SELECT id || ':' || rowid FROM msg ORDER BY id`)
	t.Logf("rowids preserved by VACUUM: %v (%v)", strings.Join(before, ",") == strings.Join(after, ","), after)
	into := filepath.Join(t.TempDir(), "into.db")
	probeExec(t, db, `VACUUM INTO ?`, into)
	db2, _ := sql.Open("sqlite", into)
	defer db2.Close()
	after2 := probeStrings(t, db2, `SELECT id || ':' || rowid FROM msg ORDER BY id`)
	t.Logf("rowids preserved by VACUUM INTO: %v", strings.Join(before, ",") == strings.Join(after2, ","))
	t.Logf("integrity_check copy: %v", probeStrings(t, db2, `PRAGMA integrity_check`))
	// Corrupt the FTS deliberately and see whether integrity_check/quick_check notice.
	probeExec(t, db, `INSERT INTO f_none(rowid, body) VALUES (12345, 'phantom row')`)
	t.Logf("integrity_check after phantom: %v", probeStrings(t, db, `PRAGMA integrity_check`))
	t.Logf("quick_check after phantom: %v", probeStrings(t, db, `PRAGMA quick_check`))
}
