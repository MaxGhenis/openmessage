// Package googlecookies refreshes the Google account cookies inside
// OpenMessage's session.json from a local Chrome profile.
//
// Google-account libgm sessions authenticate with five .google.com account
// cookies (SID, HSID, SSID, APISID, and SAPISID) plus SAPISIDHASH. The cookies
// rotate roughly every 30 minutes. When the backend has been offline long
// enough (laptop asleep, travel), the stored cookies expire and every token
// refresh returns HTTP 401 — the session looks dead, but the phone-side device
// link is usually still intact. Rewriting auth_data.cookies with fresh values
// from the user's signed-in Chrome profile and reconnecting revives it with no
// re-pairing. A messages.google.com OSID cookie exists only when the user has
// used Messages for web in that Chrome profile; it is carried when present but
// is never required.
//
// This is the native (in-process) equivalent of
// scripts/refresh-google-session-cookies-{linux,macos}.py, so app installs
// self-heal without any external script configured.
package googlecookies

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha1"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"golang.org/x/crypto/pbkdf2"
	_ "modernc.org/sqlite"
)

type requiredCookie struct {
	host string
	name string
}

var requiredCookies = []requiredCookie{
	{".google.com", "SID"},
	{".google.com", "HSID"},
	{".google.com", "SSID"},
	{".google.com", "APISID"},
	{".google.com", "SAPISID"},
}

var hostPriority = map[string]int{
	"messages.google.com": 0,
	".google.com":         1,
	"accounts.google.com": 2,
}

// DefaultChromeProfile returns the Chrome profile directory to read cookies
// from, honouring the same OPENMESSAGE_CHROME_PROFILE override as the
// standalone refresh scripts.
func DefaultChromeProfile() string {
	if p := strings.TrimSpace(os.Getenv("OPENMESSAGE_CHROME_PROFILE")); p != "" {
		return p
	}
	home, err := os.UserHomeDir()
	if err != nil {
		home = ""
	}
	return defaultChromeProfileDir(home)
}

// ResolveChromeProfile resolves a user-supplied --google-chrome profile
// argument relative to defaultProfile (or across installed browser data dirs
// when OPENMESSAGE_CHROME_PROFILE is unset).
func ResolveChromeProfile(arg, defaultProfile string) string {
	if strings.ContainsRune(arg, filepath.Separator) || defaultProfile == "" {
		return arg
	}
	if strings.TrimSpace(os.Getenv("OPENMESSAGE_CHROME_PROFILE")) != "" {
		return filepath.Join(filepath.Dir(filepath.Clean(defaultProfile)), arg)
	}
	return resolvePlatformProfileDir(arg, defaultProfile)
}

// Refresh reads Google cookies from the Chrome profile and rewrites
// auth_data.cookies in sessionPath. It never logs or returns cookie values.
func Refresh(ctx context.Context, profile, sessionPath string) error {
	_, err := RefreshWithStats(ctx, profile, sessionPath)
	return err
}

// RefreshStats counts what a refresh wrote, never the values: how many
// cookies it installed, and how many of those were new or differed from the
// session's previous cookies. Changed == 0 means Chrome holds the very
// cookies Google just rejected, so a reconnect is unlikely to help.
type RefreshStats struct {
	Cookies int
	Changed int
}

// RefreshWithStats is Refresh, also reporting RefreshStats.
func RefreshWithStats(ctx context.Context, profile, sessionPath string) (RefreshStats, error) {
	cookies, err := Load(ctx, profile)
	if err != nil {
		return RefreshStats{}, err
	}
	if err := ctx.Err(); err != nil {
		return RefreshStats{}, err
	}
	return installCookies(sessionPath, cookies)
}

func installCookies(sessionPath string, cookies map[string]string) (RefreshStats, error) {
	previous := sessionCookies(sessionPath)
	if err := UpdateSessionCookies(sessionPath, cookies); err != nil {
		return RefreshStats{}, err
	}
	stats := RefreshStats{Cookies: len(cookies)}
	for name, value := range cookies {
		if old, ok := previous[name]; !ok || old != value {
			stats.Changed++
		}
	}
	return stats, nil
}

// sessionCookies reads auth_data.cookies from sessionPath for comparison
// only; an unreadable session counts every refreshed cookie as changed.
func sessionCookies(sessionPath string) map[string]string {
	raw, err := os.ReadFile(sessionPath)
	if err != nil {
		return nil
	}
	var data struct {
		AuthData struct {
			Cookies map[string]string `json:"cookies"`
		} `json:"auth_data"`
	}
	if err := json.Unmarshal(raw, &data); err != nil {
		return nil
	}
	return data.AuthData.Cookies
}

// Load reads and decrypts the Google cookies of a Chrome profile using the
// platform's Chrome Safe Storage secret(s). It is what Refresh writes into
// session.json and what `pair --google-chrome` pairs with.
// Callers must never log the returned values.
func Load(ctx context.Context, profile string) (map[string]string, error) {
	if profile == "" {
		return nil, fmt.Errorf("no Chrome profile directory")
	}
	secrets, err := chromeSafeStorageSecrets(ctx)
	if err != nil {
		return nil, fmt.Errorf("chrome safe storage secret: %w", err)
	}
	return loadChromeCookiesWithSecrets(ctx, profile, secrets)
}

// DeriveKey derives the AES-128 key Chrome uses for cookie encryption.
func DeriveKey(secret []byte, iterations int) []byte {
	return pbkdf2.Key(secret, []byte("saltysalt"), iterations, 16, sha1.New)
}

// DecryptCookie decrypts one Chrome encrypted_value. It returns ("", nil) for
// values without a v10/v11 prefix (unencrypted or unknown scheme).
func DecryptCookie(encrypted []byte, host string, key []byte) (string, error) {
	if len(encrypted) < 3 {
		return "", nil
	}
	prefix := string(encrypted[:3])
	if prefix != "v10" && prefix != "v11" {
		return "", nil
	}
	ciphertext := encrypted[3:]
	if len(ciphertext) == 0 || len(ciphertext)%aes.BlockSize != 0 {
		return "", fmt.Errorf("ciphertext length %d not a block multiple", len(ciphertext))
	}

	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	iv := []byte("                ") // 16 spaces
	padded := make([]byte, len(ciphertext))
	cipher.NewCBCDecrypter(block, iv).CryptBlocks(padded, ciphertext)

	padLen := int(padded[len(padded)-1])
	if padLen < 1 || padLen > aes.BlockSize || padLen > len(padded) {
		return "", fmt.Errorf("invalid cookie padding")
	}
	for i := len(padded) - padLen; i < len(padded); i++ {
		if int(padded[i]) != padLen {
			return "", fmt.Errorf("invalid cookie padding")
		}
	}
	plain := padded[:len(padded)-padLen]

	// Chrome 130+ prepends SHA256(host_key) to the plaintext.
	hostHash := sha256.Sum256([]byte(host))
	if len(plain) >= 32 && strings.HasPrefix(string(plain), string(hostHash[:])) {
		plain = plain[32:]
	}
	if !utf8.Valid(plain) {
		return "", fmt.Errorf("decrypted cookie is not valid UTF-8")
	}
	return string(plain), nil
}

// LoadChromeCookies reads the profile's cookie DB and returns the decrypted
// Google cookies, trying both known PBKDF2 iteration counts and keeping the
// best-scoring result. The five .google.com account cookies are required;
// messages.google.com cookies such as OSID are carried only when present.
func LoadChromeCookies(profile string, secret []byte) (map[string]string, error) {
	return loadChromeCookiesWithSecrets(context.Background(), profile, [][]byte{secret})
}

func loadChromeCookiesWithSecrets(ctx context.Context, profile string, secrets [][]byte) (map[string]string, error) {
	if len(secrets) == 0 {
		return nil, fmt.Errorf("no Chrome Safe Storage secrets provided")
	}
	dbCopy, cleanup, err := snapshotCookieDB(ctx, profile)
	if err != nil {
		return nil, err
	}
	defer cleanup()

	rows, err := readCookieRows(ctx, dbCopy)
	if err != nil {
		return nil, err
	}

	uniqueSecrets := deduplicateSecrets(secrets)
	var best *attempt
	// 1003 is macOS, 1 is Linux/basic; trying both keeps the loader portable.
	for _, secret := range uniqueSecrets {
		for _, iterations := range []int{1003, 1} {
			key := DeriveKey(secret, iterations)
			att := evaluateRows(rows, func(_ string) []byte { return key })
			if best == nil || betterAttempt(att, best) {
				best = att
			}
		}
	}

	// On Linux, a single Chrome profile can contain both legacy/no-keyring v10
	// cookies ("peanuts", 1 iteration) and keyring-backed v11 cookies (1
	// iteration). When "peanuts" is present alongside other candidate secrets,
	// also score a prefix-dispatch pass so mixed profiles decrypt cleanly.
	if hasPeanutsSecret(uniqueSecrets) && len(uniqueSecrets) > 1 {
		peanutsKey := DeriveKey([]byte("peanuts"), 1)
		for _, secret := range uniqueSecrets {
			if bytes.Equal(secret, []byte("peanuts")) {
				continue
			}
			keyringKey := DeriveKey(secret, 1)
			att := evaluateRows(rows, func(prefix string) []byte {
				if prefix == "v10" {
					return peanutsKey
				}
				return keyringKey
			})
			if best == nil || betterAttempt(att, best) {
				best = att
			}
		}
	}

	var missing []string
	for _, req := range requiredCookies {
		if hv, ok := best.values[req.name]; !ok || hv.host != req.host {
			missing = append(missing, req.host+":"+req.name)
		}
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("missing required cookies: %s", strings.Join(missing, ", "))
	}

	out := make(map[string]string, len(best.values))
	for name, hv := range best.values {
		out[name] = hv.value
	}
	return out, nil
}

func deduplicateSecrets(secrets [][]byte) [][]byte {
	seen := make(map[string]struct{}, len(secrets))
	out := make([][]byte, 0, len(secrets))
	for _, secret := range secrets {
		key := string(secret)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, secret)
	}
	return out
}

func hasPeanutsSecret(secrets [][]byte) bool {
	for _, secret := range secrets {
		if bytes.Equal(secret, []byte("peanuts")) {
			return true
		}
	}
	return false
}

func evaluateRows(rows []cookieRow, keyForPrefix func(prefix string) []byte) *attempt {
	att := &attempt{values: map[string]hostValue{}}
	for _, row := range rows {
		value := row.plainValue
		if value == "" && len(row.encrypted) > 0 {
			prefix := ""
			if len(row.encrypted) >= 3 {
				prefix = string(row.encrypted[:3])
			}
			decrypted, err := DecryptCookie(row.encrypted, row.host, keyForPrefix(prefix))
			if err != nil {
				att.failed++
				continue
			}
			value = decrypted
		}
		if value == "" {
			continue
		}
		att.ok++
		prev, exists := att.values[row.name]
		if !exists || priorityOf(row.host) < priorityOf(prev.host) {
			att.values[row.name] = hostValue{host: row.host, value: value}
		}
	}
	for _, req := range requiredCookies {
		if hv, ok := att.values[req.name]; ok && hv.host == req.host {
			att.present++
		}
	}
	return att
}

type hostValue struct {
	host  string
	value string
}

type attempt struct {
	values  map[string]hostValue
	present int
	ok      int
	failed  int
}

type cookieRow struct {
	host       string
	name       string
	encrypted  []byte
	plainValue string
}

func priorityOf(host string) int {
	if p, ok := hostPriority[host]; ok {
		return p
	}
	return 10
}

func betterAttempt(a, b *attempt) bool {
	if a.present != b.present {
		return a.present > b.present
	}
	if a.ok != b.ok {
		return a.ok > b.ok
	}
	return a.failed < b.failed
}

func cookieDBRelPathInRoot(root *os.Root) string {
	netRel := filepath.Join("Network", "Cookies")
	if netInfo, err := root.Lstat("Network"); err == nil && netInfo.IsDir() {
		if info, err := root.Lstat(netRel); err == nil && info.Mode().IsRegular() {
			return netRel
		}
	}
	if info, err := root.Lstat("Cookies"); err == nil && info.Mode().IsRegular() {
		return "Cookies"
	}
	return ""
}

func cookieDBPath(profile string) string {
	if profile == "" {
		return ""
	}
	root, err := os.OpenRoot(profile)
	if err != nil {
		return ""
	}
	defer root.Close()
	rel := cookieDBRelPathInRoot(root)
	if rel == "" {
		return ""
	}
	return filepath.Join(profile, rel)
}

var snapshotCopyRootFile = copyRootFile

// snapshotCookieDB copies the profile's cookie DB (with WAL/SHM/journal sidecars)
// to a temp dir so we read the freshest values even while Chrome holds the live
// file — Google session cookies rotate ~30 minutes, so staleness matters.
func snapshotCookieDB(ctx context.Context, profile string) (string, func(), error) {
	if err := ctx.Err(); err != nil {
		return "", nil, err
	}
	root, err := os.OpenRoot(profile)
	if err != nil {
		return "", nil, fmt.Errorf("chrome cookie DB not found under %s", profile)
	}
	defer root.Close()

	rel := cookieDBRelPathInRoot(root)
	if rel == "" {
		return "", nil, fmt.Errorf("chrome cookie DB not found under %s", profile)
	}

	const maxAttempts = 3
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return "", nil, err
		}
		beforeDB := rootFileFingerprint(root, rel)
		beforeWAL := rootFileFingerprint(root, rel+"-wal")

		tmpDir, err := os.MkdirTemp("", "om-cookie-refresh-")
		if err != nil {
			return "", nil, err
		}
		dst := filepath.Join(tmpDir, "Cookies")
		if err := snapshotCopyRootFile(ctx, root, rel, dst); err != nil {
			_ = os.RemoveAll(tmpDir)
			return "", nil, err
		}
		for _, suffix := range []string{"-wal", "-shm", "-journal"} {
			sideRel := rel + suffix
			if err := snapshotCopyRootFile(ctx, root, sideRel, dst+suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
				_ = os.RemoveAll(tmpDir)
				return "", nil, err
			}
		}

		afterDB := rootFileFingerprint(root, rel)
		afterWAL := rootFileFingerprint(root, rel+"-wal")
		if beforeDB == afterDB && beforeWAL == afterWAL {
			return dst, func() { _ = os.RemoveAll(tmpDir) }, nil
		}
		_ = os.RemoveAll(tmpDir)
	}
	return "", nil, fmt.Errorf("chrome cookie DB changed repeatedly during snapshot")
}

type fileStamp struct {
	exists  bool
	size    int64
	modTime int64
}

func rootFileFingerprint(root *os.Root, rel string) fileStamp {
	info, err := root.Lstat(rel)
	if err != nil || !info.Mode().IsRegular() {
		return fileStamp{}
	}
	return fileStamp{
		exists:  true,
		size:    info.Size(),
		modTime: info.ModTime().UnixNano(),
	}
}

func copyRootFile(ctx context.Context, root *os.Root, rel, dst string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	linfo, err := root.Lstat(rel)
	if err != nil {
		return err
	}
	if !linfo.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", rel)
	}
	srcFile, err := root.OpenFile(rel, os.O_RDONLY|openNonBlockFlag, 0)
	if err != nil {
		return err
	}
	defer srcFile.Close()

	finfo, err := srcFile.Stat()
	if err != nil {
		return err
	}
	if !finfo.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", rel)
	}

	dstFile, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(dst)
		}
	}()

	buf := make([]byte, 64*1024)
	for {
		if err := ctx.Err(); err != nil {
			_ = dstFile.Close()
			return err
		}
		n, readErr := srcFile.Read(buf)
		if n > 0 {
			if _, writeErr := dstFile.Write(buf[:n]); writeErr != nil {
				_ = dstFile.Close()
				return writeErr
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			_ = dstFile.Close()
			return readErr
		}
	}
	if err := dstFile.Close(); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// readCookieRows opens the snapshot read-write so SQLite replays the WAL,
// making recently rotated cookies visible.
func readCookieRows(ctx context.Context, dbPath string) ([]cookieRow, error) {
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, err
	}
	defer db.Close()

	rows, err := db.QueryContext(ctx, `
		select coalesce(host_key, ''), coalesce(name, ''), encrypted_value, coalesce(value, '')
		from cookies
		where host_key in ('.google.com','messages.google.com','accounts.google.com')
		   or host_key like '%.google.com'
		order by host_key, name`)
	if err != nil {
		return nil, fmt.Errorf("query cookies: %w", err)
	}
	defer rows.Close()

	var out []cookieRow
	for rows.Next() {
		var row cookieRow
		if err := rows.Scan(&row.host, &row.name, &row.encrypted, &row.plainValue); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// UpdateSessionCookies rewrites auth_data.cookies in session.json atomically,
// preserving every other field.
func UpdateSessionCookies(sessionPath string, cookies map[string]string) error {
	raw, err := os.ReadFile(sessionPath)
	if err != nil {
		return fmt.Errorf("read session: %w", err)
	}
	var data map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&data); err != nil {
		return fmt.Errorf("parse session: %w", err)
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return fmt.Errorf("parse session: unexpected trailing data")
	}
	if data == nil {
		return fmt.Errorf("parse session: expected JSON object")
	}
	var authData map[string]any
	if rawAuth, exists := data["auth_data"]; exists && rawAuth != nil {
		var ok bool
		authData, ok = rawAuth.(map[string]any)
		if !ok {
			return fmt.Errorf("parse session: auth_data must be a JSON object")
		}
	} else {
		authData = map[string]any{}
		data["auth_data"] = authData
	}
	authData["cookies"] = cookies

	updated, err := json.Marshal(data)
	if err != nil {
		return fmt.Errorf("encode session: %w", err)
	}
	tmpFile, err := os.CreateTemp(filepath.Dir(sessionPath), ".session-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp session: %w", err)
	}
	tmp := tmpFile.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmp)
		}
	}()
	if err := tmpFile.Chmod(0o600); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("secure session: %w", err)
	}
	_, writeErr := tmpFile.Write(append(updated, '\n'))
	syncErr := tmpFile.Sync()
	closeErr := tmpFile.Close()
	if err := errors.Join(writeErr, syncErr, closeErr); err != nil {
		return fmt.Errorf("write session: %w", err)
	}
	if err := os.Rename(tmp, sessionPath); err != nil {
		return fmt.Errorf("replace session: %w", err)
	}
	cleanup = false
	return nil
}
