// Package sqlitefile builds SQLite "file:" URIs from filesystem paths.
package sqlitefile

import (
	"net/url"
	"path/filepath"
)

// URI returns the SQLite URI for the database at path with rawQuery (such as
// "mode=ro") as its query, escaping characters such as '?' and '#' in the
// path.
//
// A Windows drive path gets a leading slash, "file:///C:/dir/db", as SQLite
// documents. Without it net/url writes "file://C:/dir/db", SQLite reads "C:"
// as the URI's authority and refuses to open it (modernc.org/sqlite reports
// "out of memory").
func URI(path, rawQuery string) string {
	normalized := filepath.ToSlash(path)
	if isDrivePath(normalized) {
		normalized = "/" + normalized
	}
	return (&url.URL{Scheme: "file", Path: normalized, RawQuery: rawQuery}).String()
}

// isDrivePath reports whether path (with forward slashes) starts with a drive
// letter, a colon and a slash, as "C:/Users" does. It checks the bytes rather
// than filepath.VolumeName so the result is the same on every platform.
func isDrivePath(path string) bool {
	if len(path) < 3 {
		return false
	}
	drive := path[0]
	return ((drive >= 'a' && drive <= 'z') || (drive >= 'A' && drive <= 'Z')) &&
		path[1] == ':' && path[2] == '/'
}
