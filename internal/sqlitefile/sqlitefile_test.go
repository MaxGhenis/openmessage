package sqlitefile

import (
	"database/sql"
	"path/filepath"
	"testing"

	_ "modernc.org/sqlite"
)

func TestURI(t *testing.T) {
	tests := []struct {
		path, query, want string
	}{
		{"/var/lib/om/messages.db", "mode=ro", "file:///var/lib/om/messages.db?mode=ro"},
		{"C:/Users/me/messages.db", "mode=ro", "file:///C:/Users/me/messages.db?mode=ro"},
		{"d:/x.db", "", "file:///d:/x.db"},
		{"/tmp/a b#?.db", "mode=rw", "file:///tmp/a%20b%23%3F.db?mode=rw"},
	}
	for _, tt := range tests {
		if got := URI(tt.path, tt.query); got != tt.want {
			t.Errorf("URI(%q, %q) = %q, want %q", tt.path, tt.query, got, tt.want)
		}
	}
}

// The URI must open a real database at a temp path, which on Windows is a
// drive path: "file://C:/..." made backup, migrate and repair fail there.
func TestURIOpensADatabaseAtATempPath(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store #1.db")
	rw, err := sql.Open("sqlite", URI(path, "mode=rwc"))
	if err != nil {
		t.Fatal(err)
	}
	defer rw.Close()
	if _, err := rw.Exec("CREATE TABLE t (v INTEGER); INSERT INTO t VALUES (7)"); err != nil {
		t.Fatalf("create through %q: %v", URI(path, "mode=rwc"), err)
	}

	ro, err := sql.Open("sqlite", URI(path, "mode=ro"))
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	var v int
	if err := ro.QueryRow("SELECT v FROM t").Scan(&v); err != nil {
		t.Fatalf("read through %q: %v", URI(path, "mode=ro"), err)
	}
	if v != 7 {
		t.Fatalf("v = %d, want 7", v)
	}
}
