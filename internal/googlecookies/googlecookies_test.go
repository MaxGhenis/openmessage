package googlecookies

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"
)

type dbCookie struct {
	host      string
	name      string
	encrypted []byte
}

// writeCookieDB builds a minimal Chrome-shaped cookies SQLite file.
func writeCookieDB(t *testing.T, path string, cookies []dbCookie) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open cookie db: %v", err)
	}
	defer db.Close()
	if _, err := db.Exec(`create table cookies (host_key text, name text, encrypted_value blob, value text)`); err != nil {
		t.Fatalf("create table: %v", err)
	}
	for _, c := range cookies {
		if _, err := db.Exec(
			`insert into cookies (host_key, name, encrypted_value, value) values (?, ?, ?, '')`,
			c.host, c.name, c.encrypted,
		); err != nil {
			t.Fatalf("insert cookie: %v", err)
		}
	}
}

// encryptCookie mirrors Chrome's v10 scheme so DecryptCookie can be tested
// without a live Chrome profile: AES-128-CBC, IV of 16 spaces, PKCS7 padding,
// optional SHA256(host) plaintext prefix (Chrome 130+).
func encryptCookie(t *testing.T, value, host string, key []byte, withHostHash bool) []byte {
	t.Helper()
	plain := []byte(value)
	if withHostHash {
		h := sha256.Sum256([]byte(host))
		plain = append(h[:], plain...)
	}
	padLen := aes.BlockSize - len(plain)%aes.BlockSize
	for i := 0; i < padLen; i++ {
		plain = append(plain, byte(padLen))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatalf("new cipher: %v", err)
	}
	out := make([]byte, len(plain))
	cipher.NewCBCEncrypter(block, []byte("                ")).CryptBlocks(out, plain)
	return append([]byte("v10"), out...)
}

func TestDeriveKeyChromePBKDF2Vectors(t *testing.T) {
	// Fixed Chrome vectors guard key derivation before Wave 1 changes credential storage.
	tests := []struct {
		iterations int
		want       string
	}{
		{iterations: 1, want: "d7d4df19d842591632e8dfb427ab3474"},
		{iterations: 1003, want: "01ab06dc67d036480129f3e40d53ca5f"},
	}
	for _, tt := range tests {
		t.Run(tt.want, func(t *testing.T) {
			got := hex.EncodeToString(DeriveKey([]byte("test-secret"), tt.iterations))
			if got != tt.want {
				t.Fatalf("DeriveKey(iterations=%d) = %s, want %s", tt.iterations, got, tt.want)
			}
		})
	}
}

func TestDecryptCookieRoundTrip(t *testing.T) {
	key := DeriveKey([]byte("test-secret"), 1003)
	for _, withHash := range []bool{false, true} {
		enc := encryptCookie(t, "cookie-value-123", ".google.com", key, withHash)
		got, err := DecryptCookie(enc, ".google.com", key)
		if err != nil {
			t.Fatalf("DecryptCookie(withHash=%v): %v", withHash, err)
		}
		if got != "cookie-value-123" {
			t.Fatalf("DecryptCookie(withHash=%v) = %q, want %q", withHash, got, "cookie-value-123")
		}
	}
}

func TestDecryptCookieV11(t *testing.T) {
	// Cookie refresh must keep accepting Chrome's v11 envelope through Wave 1.
	key := DeriveKey([]byte("test-secret"), 1003)
	encrypted := encryptCookie(t, "cookie-value-123", ".google.com", key, true)
	copy(encrypted[:3], "v11")

	got, err := DecryptCookie(encrypted, ".google.com", key)
	if err != nil {
		t.Fatalf("DecryptCookie(v11): %v", err)
	}
	if got != "cookie-value-123" {
		t.Fatalf("DecryptCookie(v11) = %q, want %q", got, "cookie-value-123")
	}
}

func TestDecryptCookieIgnoresUnencrypted(t *testing.T) {
	key := DeriveKey([]byte("test-secret"), 1003)
	got, err := DecryptCookie([]byte("plain"), ".google.com", key)
	if err != nil {
		t.Fatalf("DecryptCookie() unexpected error: %v", err)
	}
	if got != "" {
		t.Fatalf("DecryptCookie() = %q, want empty for non-v10 value", got)
	}
}

func TestUpdateSessionCookiesPreservesOtherFields(t *testing.T) {
	dir := t.TempDir()
	sessionPath := filepath.Join(dir, "session.json")
	original := map[string]any{
		"phone_id": "abc123",
		"auth_data": map[string]any{
			"tachyon_token": "keep-me",
			"cookies":       map[string]any{"OLD": "stale"},
		},
	}
	raw, _ := json.Marshal(original)
	if err := os.WriteFile(sessionPath, raw, 0o600); err != nil {
		t.Fatalf("write session: %v", err)
	}

	newCookies := map[string]string{"SID": "fresh", "OSID": "fresh2"}
	if err := UpdateSessionCookies(sessionPath, newCookies); err != nil {
		t.Fatalf("UpdateSessionCookies(): %v", err)
	}

	updatedRaw, err := os.ReadFile(sessionPath)
	if err != nil {
		t.Fatalf("read updated session: %v", err)
	}
	var updated map[string]any
	if err := json.Unmarshal(updatedRaw, &updated); err != nil {
		t.Fatalf("parse updated session: %v", err)
	}
	if updated["phone_id"] != "abc123" {
		t.Fatalf("phone_id lost: %v", updated["phone_id"])
	}
	authData := updated["auth_data"].(map[string]any)
	if authData["tachyon_token"] != "keep-me" {
		t.Fatalf("tachyon_token lost: %v", authData["tachyon_token"])
	}
	cookies := authData["cookies"].(map[string]any)
	if cookies["SID"] != "fresh" || cookies["OSID"] != "fresh2" {
		t.Fatalf("cookies not replaced: %v", cookies)
	}
	if _, exists := cookies["OLD"]; exists {
		t.Fatalf("stale cookie survived replacement")
	}
}

func TestInstallCookiesCountsChangedCookiesNeverValues(t *testing.T) {
	sessionPath := filepath.Join(t.TempDir(), "session.json")
	raw, _ := json.Marshal(map[string]any{"auth_data": map[string]any{
		"cookies": map[string]string{"SID": "same", "HSID": "old", "GONE": "x"},
	}})
	if err := os.WriteFile(sessionPath, raw, 0o600); err != nil {
		t.Fatalf("write session: %v", err)
	}
	stats, err := installCookies(sessionPath, map[string]string{"SID": "same", "HSID": "new", "SSID": "added"})
	if err != nil {
		t.Fatalf("installCookies(): %v", err)
	}
	if stats != (RefreshStats{Cookies: 3, Changed: 2}) {
		t.Fatalf("stats = %+v, want 3 cookies with 2 changed (HSID rotated, SSID added)", stats)
	}

	// Installing the same set again changes nothing; that is the "Chrome
	// holds the cookies Google just rejected" signal.
	stats, err = installCookies(sessionPath, map[string]string{"SID": "same", "HSID": "new", "SSID": "added"})
	if err != nil || stats.Changed != 0 {
		t.Fatalf("reinstall stats = %+v, %v; want 0 changed", stats, err)
	}

	// An unreadable session counts every cookie as changed rather than
	// failing the comparison; the write itself still decides the error.
	if err := os.WriteFile(sessionPath, []byte("{"), 0o600); err != nil {
		t.Fatalf("corrupt session: %v", err)
	}
	if _, err := installCookies(sessionPath, map[string]string{"SID": "v"}); err == nil {
		t.Fatal("installCookies() on an unparseable session = nil error, want the parse failure")
	}
}

func TestLoadChromeCookiesRequiresAllAccountCookies(t *testing.T) {
	// Exact host/name requirements guard Wave 1 from persisting partial credentials.
	secret := []byte("secret")
	key := DeriveKey(secret, 1003)

	for _, missing := range requiredCookies {
		missing := missing
		t.Run("missing "+missing.host+":"+missing.name, func(t *testing.T) {
			profile := filepath.Join(t.TempDir(), "Default")
			if err := os.MkdirAll(filepath.Join(profile, "Network"), 0o700); err != nil {
				t.Fatalf("mkdir profile: %v", err)
			}
			rows := make([]dbCookie, 0, len(requiredCookies)-1)
			for _, req := range requiredCookies {
				if req == missing {
					continue
				}
				rows = append(rows, dbCookie{req.host, req.name, encryptCookie(t, "val-"+req.name, req.host, key, true)})
			}
			writeCookieDB(t, filepath.Join(profile, "Network", "Cookies"), rows)

			_, err := LoadChromeCookies(profile, secret)
			wantErr := "missing required cookies: " + missing.host + ":" + missing.name
			if err == nil || err.Error() != wantErr {
				t.Fatalf("LoadChromeCookies() error = %v, want %q", err, wantErr)
			}
		})
	}

	t.Run("required name on wrong host", func(t *testing.T) {
		profile := filepath.Join(t.TempDir(), "Default")
		if err := os.MkdirAll(filepath.Join(profile, "Network"), 0o700); err != nil {
			t.Fatalf("mkdir profile: %v", err)
		}
		rows := make([]dbCookie, 0, len(requiredCookies))
		for _, req := range requiredCookies {
			if req.name == "SID" {
				continue
			}
			rows = append(rows, dbCookie{req.host, req.name, encryptCookie(t, "val-"+req.name, req.host, key, true)})
		}
		rows = append(rows, dbCookie{
			host:      "accounts.google.com",
			name:      "SID",
			encrypted: encryptCookie(t, "wrong-host", "accounts.google.com", key, true),
		})
		writeCookieDB(t, filepath.Join(profile, "Network", "Cookies"), rows)

		_, err := LoadChromeCookies(profile, secret)
		const wantErr = "missing required cookies: .google.com:SID"
		if err == nil || err.Error() != wantErr {
			t.Fatalf("LoadChromeCookies() error = %v, want %q", err, wantErr)
		}
	})
}

func TestLoadChromeCookiesDoesNotRequireMessagesOSID(t *testing.T) {
	profile := filepath.Join(t.TempDir(), "Default")
	if err := os.MkdirAll(filepath.Join(profile, "Network"), 0o700); err != nil {
		t.Fatalf("mkdir profile: %v", err)
	}
	secret := []byte("secret")
	key := DeriveKey(secret, 1003)
	rows := make([]dbCookie, 0, len(requiredCookies))
	for _, req := range requiredCookies {
		rows = append(rows, dbCookie{req.host, req.name, encryptCookie(t, "val-"+req.name, req.host, key, true)})
	}
	writeCookieDB(t, filepath.Join(profile, "Network", "Cookies"), rows)

	got, err := LoadChromeCookies(profile, secret)
	if err != nil {
		t.Fatalf("LoadChromeCookies(): %v", err)
	}
	if _, exists := got["OSID"]; exists {
		t.Fatalf("OSID = %q, want absent when no Chrome host provides it", got["OSID"])
	}
}

func TestLoadChromeCookiesHappyPath(t *testing.T) {
	dir := t.TempDir()
	profile := filepath.Join(dir, "Default")
	if err := os.MkdirAll(filepath.Join(profile, "Network"), 0o700); err != nil {
		t.Fatalf("mkdir profile: %v", err)
	}
	secret := []byte("secret")
	key := DeriveKey(secret, 1003)
	rows := make([]dbCookie, 0, len(requiredCookies)+3)
	for _, req := range requiredCookies {
		rows = append(rows, dbCookie{req.host, req.name, encryptCookie(t, "val-"+req.name, req.host, key, true)})
	}
	// A duplicate SID on a lower-priority host must not shadow the .google.com one.
	rows = append(rows, dbCookie{"accounts.google.com", "SID", encryptCookie(t, "wrong", "accounts.google.com", key, true)})
	// A Messages OSID is preferred over a same-name account cookie when present.
	rows = append(rows,
		dbCookie{".google.com", "OSID", encryptCookie(t, "account-osid", ".google.com", key, true)},
		dbCookie{"messages.google.com", "OSID", encryptCookie(t, "messages-osid", "messages.google.com", key, true)},
	)
	writeCookieDB(t, filepath.Join(profile, "Network", "Cookies"), rows)

	got, err := LoadChromeCookies(profile, secret)
	if err != nil {
		t.Fatalf("LoadChromeCookies(): %v", err)
	}
	if got["SID"] != "val-SID" {
		t.Fatalf("SID = %q, want %q (host priority not applied)", got["SID"], "val-SID")
	}
	if got["OSID"] != "messages-osid" {
		t.Fatalf("OSID = %q, want %q", got["OSID"], "messages-osid")
	}
}

func TestLoadChromeCookiesEqualPriorityHostsUseLexicographicOrder(t *testing.T) {
	profile := filepath.Join(t.TempDir(), "Default")
	if err := os.MkdirAll(filepath.Join(profile, "Network"), 0o700); err != nil {
		t.Fatalf("mkdir profile: %v", err)
	}
	secret := []byte("secret")
	key := DeriveKey(secret, 1003)
	rows := make([]dbCookie, 0, len(requiredCookies)+2)
	for _, req := range requiredCookies {
		rows = append(rows, dbCookie{req.host, req.name, encryptCookie(t, "val-"+req.name, req.host, key, true)})
	}
	// Insert mail first so SQLite's explicit ordering, not insertion order,
	// makes docs.google.com the stable winner at equal host priority.
	rows = append(rows,
		dbCookie{"mail.google.com", "OSID", encryptCookie(t, "mail-osid", "mail.google.com", key, true)},
		dbCookie{"docs.google.com", "OSID", encryptCookie(t, "docs-osid", "docs.google.com", key, true)},
	)
	writeCookieDB(t, filepath.Join(profile, "Network", "Cookies"), rows)

	for i := 0; i < 5; i++ {
		got, err := LoadChromeCookies(profile, secret)
		if err != nil {
			t.Fatalf("LoadChromeCookies() run %d: %v", i, err)
		}
		if got["OSID"] != "docs-osid" {
			t.Fatalf("LoadChromeCookies() run %d OSID = %q, want %q", i, got["OSID"], "docs-osid")
		}
	}
}

func TestLoadChromeCookiesSelectsLinuxPBKDF2Iterations(t *testing.T) {
	// Wave 1 credential handling must preserve selection of Chrome's Linux key.
	profile := filepath.Join(t.TempDir(), "Default")
	if err := os.MkdirAll(filepath.Join(profile, "Network"), 0o700); err != nil {
		t.Fatalf("mkdir profile: %v", err)
	}
	secret := []byte("secret")
	key := DeriveKey(secret, 1)
	rows := make([]dbCookie, 0, len(requiredCookies))
	for _, req := range requiredCookies {
		rows = append(rows, dbCookie{req.host, req.name, encryptCookie(t, "linux-"+req.name, req.host, key, true)})
	}
	writeCookieDB(t, filepath.Join(profile, "Network", "Cookies"), rows)

	got, err := LoadChromeCookies(profile, secret)
	if err != nil {
		t.Fatalf("LoadChromeCookies(): %v", err)
	}
	for _, req := range requiredCookies {
		want := "linux-" + req.name
		if got[req.name] != want {
			t.Fatalf("%s = %q, want %q", req.name, got[req.name], want)
		}
	}
}

func TestLoadChromeCookiesWithSecretsSelectsBestCandidate(t *testing.T) {
	profile := filepath.Join(t.TempDir(), "Default")
	if err := os.MkdirAll(profile, 0o700); err != nil {
		t.Fatalf("mkdir profile: %v", err)
	}
	peanuts := []byte("peanuts")
	key := DeriveKey(peanuts, 1)
	rows := make([]dbCookie, 0, len(requiredCookies))
	for _, req := range requiredCookies {
		rows = append(rows, dbCookie{req.host, req.name, encryptCookie(t, "val-"+req.name, req.host, key, true)})
	}
	// Put the DB directly at <profile>/Cookies (legacy/alternate Chromium path)
	// to verify both Network/Cookies and Cookies are supported.
	writeCookieDB(t, filepath.Join(profile, "Cookies"), rows)

	got, err := loadChromeCookiesWithSecrets(context.Background(), profile, [][]byte{
		[]byte("wrong-keyring-secret"),
		peanuts,
		peanuts, // duplicate should be skipped cleanly
	})
	if err != nil {
		t.Fatalf("loadChromeCookiesWithSecrets(): %v", err)
	}
	for _, req := range requiredCookies {
		want := "val-" + req.name
		if got[req.name] != want {
			t.Fatalf("%s = %q, want %q", req.name, got[req.name], want)
		}
	}
}

func TestLoadChromeCookiesReplaysWALChanges(t *testing.T) {
	profile := filepath.Join(t.TempDir(), "Default")
	if err := os.MkdirAll(filepath.Join(profile, "Network"), 0o700); err != nil {
		t.Fatalf("mkdir profile: %v", err)
	}
	dbPath := filepath.Join(profile, "Network", "Cookies")
	secret := []byte("peanuts")
	key := DeriveKey(secret, 1)

	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer db.Close()
	if _, err := db.Exec(`pragma journal_mode=WAL`); err != nil {
		t.Fatalf("enable WAL: %v", err)
	}
	if _, err := db.Exec(`create table cookies (host_key text, name text, encrypted_value blob, value text)`); err != nil {
		t.Fatalf("create table: %v", err)
	}
	for _, req := range requiredCookies {
		val := "old-" + req.name
		if _, err := db.Exec(
			`insert into cookies (host_key, name, encrypted_value, value) values (?, ?, ?, '')`,
			req.host, req.name, encryptCookie(t, val, req.host, key, true),
		); err != nil {
			t.Fatalf("insert cookie: %v", err)
		}
	}
	if _, err := db.Exec(`pragma wal_checkpoint(TRUNCATE)`); err != nil {
		t.Fatalf("checkpoint: %v", err)
	}
	// Update SID in the WAL without checkpointing while the live connection remains open.
	if _, err := db.Exec(
		`update cookies set encrypted_value = ? where host_key = '.google.com' and name = 'SID'`,
		encryptCookie(t, "fresh-wal-SID", ".google.com", key, true),
	); err != nil {
		t.Fatalf("update SID in WAL: %v", err)
	}

	got, err := LoadChromeCookies(profile, secret)
	if err != nil {
		t.Fatalf("LoadChromeCookies(): %v", err)
	}
	if got["SID"] != "fresh-wal-SID" {
		t.Fatalf("SID = %q, want %q from uncheckpointed WAL", got["SID"], "fresh-wal-SID")
	}
}

func TestLoadChromeCookiesMixedV10PeanutsAndV11Keyring(t *testing.T) {
	profile := filepath.Join(t.TempDir(), "Default")
	if err := os.MkdirAll(filepath.Join(profile, "Network"), 0o700); err != nil {
		t.Fatalf("mkdir profile: %v", err)
	}
	peanutsKey := DeriveKey([]byte("peanuts"), 1)
	keyringSecret := []byte("gnome-keyring-secret")
	keyringKey := DeriveKey(keyringSecret, 1)

	v11SID := encryptCookie(t, "v11-SID", ".google.com", keyringKey, true)
	copy(v11SID[:3], "v11")
	v11HSID := encryptCookie(t, "v11-HSID", ".google.com", keyringKey, true)
	copy(v11HSID[:3], "v11")
	v11SAPISID := encryptCookie(t, "v11-SAPISID", ".google.com", keyringKey, true)
	copy(v11SAPISID[:3], "v11")

	rows := []dbCookie{
		{".google.com", "SID", v11SID},
		{".google.com", "HSID", v11HSID},
		{".google.com", "SSID", encryptCookie(t, "v10-SSID", ".google.com", peanutsKey, true)},
		{".google.com", "APISID", encryptCookie(t, "v10-APISID", ".google.com", peanutsKey, true)},
		{".google.com", "SAPISID", v11SAPISID},
		{"messages.google.com", "OSID", encryptCookie(t, "v10-OSID", "messages.google.com", peanutsKey, true)},
	}
	writeCookieDB(t, filepath.Join(profile, "Network", "Cookies"), rows)

	got, err := loadChromeCookiesWithSecrets(context.Background(), profile, [][]byte{keyringSecret, []byte("peanuts")})
	if err != nil {
		t.Fatalf("loadChromeCookiesWithSecrets(): %v", err)
	}
	want := map[string]string{
		"SID": "v11-SID", "HSID": "v11-HSID", "SSID": "v10-SSID",
		"APISID": "v10-APISID", "SAPISID": "v11-SAPISID", "OSID": "v10-OSID",
	}
	for k, w := range want {
		if got[k] != w {
			t.Fatalf("%s = %q, want %q", k, got[k], w)
		}
	}
}

func TestDecryptCookieRejectsMalformedPKCS7Padding(t *testing.T) {
	key := DeriveKey([]byte("peanuts"), 1)
	plain := make([]byte, 16)
	copy(plain, "abc")
	// Malformed PKCS7: ends with 0x04, but preceding pad bytes are 0x00.
	plain[15] = 4
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatalf("new cipher: %v", err)
	}
	ct := make([]byte, len(plain))
	cipher.NewCBCEncrypter(block, []byte("                ")).CryptBlocks(ct, plain)
	if _, err := DecryptCookie(append([]byte("v10"), ct...), ".google.com", key); err == nil {
		t.Fatal("DecryptCookie() succeeded on malformed PKCS7 padding, want error")
	}
}

func TestUpdateSessionCookiesNullGuards(t *testing.T) {
	dir := t.TempDir()
	nullAuth := filepath.Join(dir, "null-auth.json")
	if err := os.WriteFile(nullAuth, []byte(`{"phone_id":"p1","auth_data":null}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := UpdateSessionCookies(nullAuth, map[string]string{"SID": "s1"}); err != nil {
		t.Fatalf("UpdateSessionCookies(null auth_data): %v", err)
	}
	raw, _ := os.ReadFile(nullAuth)
	if !strings.Contains(string(raw), `"SID":"s1"`) {
		t.Fatalf("updated session missing SID: %s", raw)
	}

	topNull := filepath.Join(dir, "top-null.json")
	if err := os.WriteFile(topNull, []byte(`null`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := UpdateSessionCookies(topNull, map[string]string{"SID": "s1"}); err == nil {
		t.Fatal("UpdateSessionCookies(top-level null) = nil, want error")
	}
}

func TestUpdateSessionCookiesPreservesLargeInt64(t *testing.T) {
	sessionPath := filepath.Join(t.TempDir(), "session.json")
	const hugeID = "9007199254740993" // 2^53 + 1; float64 would round to ...992
	original := `{"auth_data":{"browser":{"userID":` + hugeID + `},"cookies":{"SID":"old"}}}`
	if err := os.WriteFile(sessionPath, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := UpdateSessionCookies(sessionPath, map[string]string{"SID": "new"}); err != nil {
		t.Fatalf("UpdateSessionCookies(): %v", err)
	}
	updated, err := os.ReadFile(sessionPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(updated), `"userID":`+hugeID) {
		t.Fatalf("userID lost precision during refresh: %s", updated)
	}
}

func TestLoadChromeCookiesHandlesSQLNullValueColumn(t *testing.T) {
	profile := filepath.Join(t.TempDir(), "Default")
	if err := os.MkdirAll(filepath.Join(profile, "Network"), 0o700); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(profile, "Network", "Cookies")
	secret := []byte("peanuts")
	key := DeriveKey(secret, 1)

	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`create table cookies (host_key text, name text, encrypted_value blob, value text)`); err != nil {
		t.Fatal(err)
	}
	for _, req := range requiredCookies {
		if _, err := db.Exec(
			`insert into cookies (host_key, name, encrypted_value, value) values (?, ?, ?, NULL)`,
			req.host, req.name, encryptCookie(t, "nullcol-"+req.name, req.host, key, true),
		); err != nil {
			t.Fatal(err)
		}
	}

	got, err := LoadChromeCookies(profile, secret)
	if err != nil {
		t.Fatalf("LoadChromeCookies(): %v", err)
	}
	if got["SID"] != "nullcol-SID" {
		t.Fatalf("SID = %q, want %q", got["SID"], "nullcol-SID")
	}
}

func TestSnapshotCookieDBRetryAndErrors(t *testing.T) {
	t.Run("recovers when WAL mutates once mid-copy", func(t *testing.T) {
		profile := filepath.Join(t.TempDir(), "Default")
		if err := os.MkdirAll(filepath.Join(profile, "Network"), 0o700); err != nil {
			t.Fatal(err)
		}
		dbPath := filepath.Join(profile, "Network", "Cookies")
		walPath := dbPath + "-wal"
		if err := os.WriteFile(dbPath, []byte("db-v1"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(walPath, []byte("wal-v1"), 0o600); err != nil {
			t.Fatal(err)
		}

		origCopy := snapshotCopyRootFile
		t.Cleanup(func() { snapshotCopyRootFile = origCopy })
		mutated := false
		snapshotCopyRootFile = func(ctx context.Context, root *os.Root, rel, dst string) error {
			if err := origCopy(ctx, root, rel, dst); err != nil {
				return err
			}
			if !mutated && rel == filepath.Join("Network", "Cookies-wal") {
				mutated = true
				if err := os.WriteFile(walPath, []byte("wal-v2-changed-size"), 0o600); err != nil {
					return err
				}
			}
			return nil
		}

		snap, cleanup, err := snapshotCookieDB(context.Background(), profile)
		if err != nil {
			t.Fatalf("snapshotCookieDB(): %v", err)
		}
		defer cleanup()
		gotWAL, err := os.ReadFile(snap + "-wal")
		if err != nil {
			t.Fatalf("read snapshot wal: %v", err)
		}
		if string(gotWAL) != "wal-v2-changed-size" {
			t.Fatalf("snapshot wal = %q, want updated contents after retry", gotWAL)
		}
	})

	t.Run("fails after repeated mutations", func(t *testing.T) {
		profile := filepath.Join(t.TempDir(), "Default")
		if err := os.MkdirAll(filepath.Join(profile, "Network"), 0o700); err != nil {
			t.Fatal(err)
		}
		dbPath := filepath.Join(profile, "Network", "Cookies")
		if err := os.WriteFile(dbPath, []byte("db"), 0o600); err != nil {
			t.Fatal(err)
		}

		origCopy := snapshotCopyRootFile
		t.Cleanup(func() { snapshotCopyRootFile = origCopy })
		n := 0
		snapshotCopyRootFile = func(ctx context.Context, root *os.Root, rel, dst string) error {
			if err := origCopy(ctx, root, rel, dst); err != nil {
				return err
			}
			if rel == filepath.Join("Network", "Cookies") {
				n++
				return os.WriteFile(dbPath, []byte(strings.Repeat("x", n+2)), 0o600)
			}
			return nil
		}

		if _, _, err := snapshotCookieDB(context.Background(), profile); err == nil || !strings.Contains(err.Error(), "changed repeatedly") {
			t.Fatalf("snapshotCookieDB() err = %v, want repeated change error", err)
		}
	})

	t.Run("ignores disappearing sidecar but propagates real copy errors", func(t *testing.T) {
		profile := filepath.Join(t.TempDir(), "Default")
		if err := os.MkdirAll(filepath.Join(profile, "Network"), 0o700); err != nil {
			t.Fatal(err)
		}
		dbPath := filepath.Join(profile, "Network", "Cookies")
		if err := os.WriteFile(dbPath, []byte("db"), 0o600); err != nil {
			t.Fatal(err)
		}

		origCopy := snapshotCopyRootFile
		t.Cleanup(func() { snapshotCopyRootFile = origCopy })
		snapshotCopyRootFile = func(ctx context.Context, root *os.Root, rel, dst string) error {
			if strings.HasSuffix(rel, "-journal") {
				return os.ErrNotExist
			}
			if strings.HasSuffix(rel, "-shm") {
				return errors.New("disk I/O error")
			}
			return origCopy(ctx, root, rel, dst)
		}

		if _, _, err := snapshotCookieDB(context.Background(), profile); err == nil || !strings.Contains(err.Error(), "disk I/O error") {
			t.Fatalf("snapshotCookieDB() err = %v, want disk I/O error", err)
		}
	})

	t.Run("honors canceled context immediately", func(t *testing.T) {
		profile := filepath.Join(t.TempDir(), "Default")
		if err := os.MkdirAll(filepath.Join(profile, "Network"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(profile, "Network", "Cookies"), []byte("db"), 0o600); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, _, err := snapshotCookieDB(ctx, profile); !errors.Is(err, context.Canceled) {
			t.Fatalf("snapshotCookieDB(canceled) err = %v, want context.Canceled", err)
		}
	})
}

func TestUpdateSessionCookiesValidationErrors(t *testing.T) {
	dir := t.TempDir()
	cases := []struct {
		name    string
		content string
	}{
		{name: "trailing data", content: `{"auth_data":{}}{"extra":1}`},
		{name: "non-object auth_data array", content: `{"auth_data":[]}`},
		{name: "non-object auth_data string", content: `{"auth_data":"bad"}`},
		{name: "top-level array", content: `[]`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(dir, strings.ReplaceAll(tc.name, " ", "_")+".json")
			if err := os.WriteFile(path, []byte(tc.content), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := UpdateSessionCookies(path, map[string]string{"SID": "x"}); err == nil {
				t.Fatalf("UpdateSessionCookies(%s) = nil, want error", tc.name)
			}
			got, err := os.ReadFile(path)
			if err != nil || string(got) != tc.content {
				t.Fatalf("file modified on error: got %q (%v), want %q", got, err, tc.content)
			}
		})
	}

	if err := UpdateSessionCookies(filepath.Join(dir, "missing.json"), map[string]string{"SID": "x"}); err == nil {
		t.Fatal("UpdateSessionCookies(missing) = nil, want error")
	}
}

func TestResolveChromeProfileBranches(t *testing.T) {
	t.Run("returns explicit path with separator verbatim", func(t *testing.T) {
		got := ResolveChromeProfile(filepath.FromSlash("/custom/path/Profile 9"), filepath.FromSlash("/ignored/Default"))
		if got != filepath.FromSlash("/custom/path/Profile 9") {
			t.Fatalf("ResolveChromeProfile() = %q, want /custom/path/Profile 9", got)
		}
	})

	t.Run("returns bare arg when defaultProfile is empty", func(t *testing.T) {
		got := ResolveChromeProfile("Profile 9", "")
		if got != "Profile 9" {
			t.Fatalf("ResolveChromeProfile() = %q, want Profile 9", got)
		}
	})

	t.Run("uses direct sibling when OPENMESSAGE_CHROME_PROFILE is set", func(t *testing.T) {
		t.Setenv("OPENMESSAGE_CHROME_PROFILE", "/env/Default")
		got := ResolveChromeProfile("Profile 2", filepath.FromSlash("/env/Default"))
		if got != filepath.FromSlash("/env/Profile 2") {
			t.Fatalf("ResolveChromeProfile() = %q, want /env/Profile 2", got)
		}
	})

	t.Run("falls back to direct sibling when profile exists nowhere", func(t *testing.T) {
		t.Setenv("OPENMESSAGE_CHROME_PROFILE", "")
		t.Setenv("HOME", t.TempDir())
		t.Setenv("XDG_CONFIG_HOME", "")
		got := ResolveChromeProfile("Profile 99", filepath.FromSlash("/fallback/Default"))
		if got != filepath.FromSlash("/fallback/Profile 99") {
			t.Fatalf("ResolveChromeProfile() = %q, want /fallback/Profile 99", got)
		}
	})
}
