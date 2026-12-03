package importer

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/pbkdf2"

	"github.com/maxghenis/openmessage/internal/db"
)

func setTestTempRoot(t *testing.T, dir string) {
	t.Helper()
	t.Setenv("TMPDIR", dir)
	t.Setenv("TMP", dir)
	t.Setenv("TEMP", dir)
}

func encryptSignalTestKey(t *testing.T, prefix, want string, secret []byte, iterations int) string {
	t.Helper()
	key := pbkdf2.Key(secret, []byte("saltysalt"), iterations, 16, sha1.New)
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatalf("NewCipher: %v", err)
	}
	padLen := aes.BlockSize - (len(want) % aes.BlockSize)
	padded := append([]byte(want), bytes.Repeat([]byte{byte(padLen)}, padLen)...)
	ciphertext := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, bytes.Repeat([]byte(" "), aes.BlockSize)).CryptBlocks(ciphertext, padded)
	return hex.EncodeToString(append([]byte(prefix), ciphertext...))
}

func stubLinuxSecretLookup(
	t *testing.T,
	lookPath func(string) (string, error),
	runCmd func(context.Context, string, ...string) ([]byte, error),
) {
	t.Helper()
	origLookPath := signalDesktopLookPath
	origSecretCmd := runLinuxSecretCommand
	t.Cleanup(func() {
		signalDesktopLookPath = origLookPath
		runLinuxSecretCommand = origSecretCmd
	})
	signalDesktopLookPath = lookPath
	runLinuxSecretCommand = runCmd
}

func stubDarwinSafeStorage(t *testing.T, fn func(context.Context) ([]byte, error)) {
	t.Helper()
	orig := runSignalSafeStoragePassword
	t.Cleanup(func() {
		runSignalSafeStoragePassword = orig
	})
	runSignalSafeStoragePassword = fn
}

func TestSignalDesktopSQLKeyPlainAndEncrypted(t *testing.T) {
	t.Run("reads plaintext hex key", func(t *testing.T) {
		cfgPath := filepath.Join(t.TempDir(), "config.json")
		want := strings.Repeat("a1", 32)
		if err := os.WriteFile(cfgPath, []byte(`{"key":"`+want+`"}`), 0o600); err != nil {
			t.Fatalf("write config.json: %v", err)
		}
		got, err := signalDesktopSQLKeyForOS("linux", cfgPath)
		if err != nil {
			t.Fatalf("signalDesktopSQLKeyForOS(): %v", err)
		}
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})

	t.Run("rejects malformed plaintext key in config.json", func(t *testing.T) {
		cfgPath := filepath.Join(t.TempDir(), "config.json")
		if err := os.WriteFile(cfgPath, []byte(`{"key":"deadbeef\" ; DROP TABLE messages;"}`), 0o600); err != nil {
			t.Fatalf("write config.json: %v", err)
		}
		if _, err := signalDesktopSQLKeyForOS("linux", cfgPath); err == nil {
			t.Fatal("expected invalid plaintext key to be rejected")
		}
	})

	t.Run("decrypts Linux v10 encryptedKey with peanuts without keyring calls", func(t *testing.T) {
		want := strings.Repeat("b2", 32)
		encHex := encryptSignalTestKey(t, "v10", want, []byte("peanuts"), 1)
		cfgPath := filepath.Join(t.TempDir(), "config.json")
		if err := os.WriteFile(cfgPath, []byte(`{"encryptedKey":"`+encHex+`"}`), 0o600); err != nil {
			t.Fatalf("write config.json: %v", err)
		}

		stubLinuxSecretLookup(t,
			func(file string) (string, error) {
				t.Fatalf("unexpected LookPath(%q) for v10 key", file)
				return "", errors.New("unexpected")
			},
			func(_ context.Context, bin string, _ ...string) ([]byte, error) {
				t.Fatalf("unexpected secret command %q for v10 key", bin)
				return nil, errors.New("unexpected")
			},
		)

		got, err := signalDesktopSQLKeyForOS("linux", cfgPath)
		if err != nil {
			t.Fatalf("signalDesktopSQLKeyForOS(linux, v10): %v", err)
		}
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})

	t.Run("decrypts Linux v11 encryptedKey via secret-tool", func(t *testing.T) {
		want := strings.Repeat("e5", 32)
		secret := []byte("gnome-keyring-secret")
		encHex := encryptSignalTestKey(t, "v11", want, secret, 1)
		cfgPath := filepath.Join(t.TempDir(), "config.json")
		if err := os.WriteFile(cfgPath, []byte(`{"encryptedKey":"`+encHex+`"}`), 0o600); err != nil {
			t.Fatalf("write config.json: %v", err)
		}

		var sawLookup bool
		stubLinuxSecretLookup(t,
			func(file string) (string, error) {
				if file == "secret-tool" {
					return "/usr/bin/secret-tool", nil
				}
				return "", errors.New("not found")
			},
			func(_ context.Context, bin string, args ...string) ([]byte, error) {
				if bin == "/usr/bin/secret-tool" &&
					len(args) == 5 &&
					args[0] == "lookup" &&
					args[1] == "xdg:schema" &&
					args[2] == "chrome_libsecret_os_crypt_password_v2" &&
					args[3] == "application" &&
					args[4] == "Signal" {
					sawLookup = true
					return append(append([]byte(nil), secret...), '\n'), nil
				}
				return nil, errors.New("not found")
			},
		)

		got, err := signalDesktopSQLKeyForOS("linux", cfgPath)
		if err != nil {
			t.Fatalf("signalDesktopSQLKeyForOS(linux, v11 secret-tool): %v", err)
		}
		if !sawLookup {
			t.Fatal("expected secret-tool lookup with xdg:schema chrome_libsecret_os_crypt_password_v2 application Signal")
		}
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})

	t.Run("decrypts Linux v11 encryptedKey via Chromium Keys in KWallet", func(t *testing.T) {
		want := strings.Repeat("c3", 32)
		secret := []byte("kwallet-test-secret")
		encHex := encryptSignalTestKey(t, "v11", want, secret, 1)
		cfgPath := filepath.Join(t.TempDir(), "config.json")
		if err := os.WriteFile(cfgPath, []byte(`{"encryptedKey":"`+encHex+`"}`), 0o600); err != nil {
			t.Fatalf("write config.json: %v", err)
		}

		var sawChromiumKeys bool
		stubLinuxSecretLookup(t,
			func(file string) (string, error) {
				if file == "kwallet-query" {
					return "/usr/bin/kwallet-query", nil
				}
				return "", errors.New("not found")
			},
			func(_ context.Context, bin string, args ...string) ([]byte, error) {
				if bin == "/usr/bin/kwallet-query" && len(args) >= 4 && args[1] == "Chromium Keys" && args[3] == "Chromium Safe Storage" {
					sawChromiumKeys = true
					return append(append([]byte(nil), secret...), '\n'), nil
				}
				return nil, errors.New("not found")
			},
		)

		got, err := signalDesktopSQLKeyForOS("linux", cfgPath)
		if err != nil {
			t.Fatalf("signalDesktopSQLKeyForOS(linux, v11 kwallet): %v", err)
		}
		if !sawChromiumKeys {
			t.Fatal("expected kwallet-query to check Chromium Keys / Chromium Safe Storage")
		}
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})

	t.Run("returns keyring error when Linux v11 secret is unavailable", func(t *testing.T) {
		want := strings.Repeat("f6", 32)
		encHex := encryptSignalTestKey(t, "v11", want, []byte("missing-secret"), 1)
		cfgPath := filepath.Join(t.TempDir(), "config.json")
		if err := os.WriteFile(cfgPath, []byte(`{"encryptedKey":"`+encHex+`"}`), 0o600); err != nil {
			t.Fatalf("write config.json: %v", err)
		}

		stubLinuxSecretLookup(t,
			func(string) (string, error) { return "", errors.New("not found") },
			func(context.Context, string, ...string) ([]byte, error) { return nil, errors.New("not found") },
		)

		_, err := signalDesktopSQLKeyForOS("linux", cfgPath)
		if err == nil || !strings.Contains(err.Error(), "v11") {
			t.Fatalf("expected clear v11 keyring error, got %v", err)
		}
	})

	t.Run("returns clear error when Linux v11 keyring secret does not decrypt key", func(t *testing.T) {
		want := strings.Repeat("d4", 32)
		encHex := encryptSignalTestKey(t, "v11", want, []byte("real-secret"), 1)
		cfgPath := filepath.Join(t.TempDir(), "config.json")
		if err := os.WriteFile(cfgPath, []byte(`{"encryptedKey":"`+encHex+`"}`), 0o600); err != nil {
			t.Fatalf("write config.json: %v", err)
		}

		stubLinuxSecretLookup(t,
			func(file string) (string, error) {
				if file == "secret-tool" {
					return "/usr/bin/secret-tool", nil
				}
				return "", errors.New("not found")
			},
			func(_ context.Context, _ string, _ ...string) ([]byte, error) {
				return []byte("wrong-secret\n"), nil
			},
		)

		_, err := signalDesktopSQLKeyForOS("linux", cfgPath)
		if err == nil || !strings.Contains(err.Error(), "v11") || strings.Contains(err.Error(), "PKCS7") {
			t.Fatalf("expected clean v11 decryption error without PKCS7 leak, got %v", err)
		}
	})

	t.Run("decrypts Darwin v10 encryptedKey via Safe Storage 1003 iterations", func(t *testing.T) {
		want := strings.Repeat("19", 32)
		secret := []byte("darwin-keychain-secret")
		encHex := encryptSignalTestKey(t, "v10", want, secret, 1003)
		cfgPath := filepath.Join(t.TempDir(), "config.json")
		if err := os.WriteFile(cfgPath, []byte(`{"encryptedKey":"`+encHex+`"}`), 0o600); err != nil {
			t.Fatalf("write config.json: %v", err)
		}

		stubDarwinSafeStorage(t, func(context.Context) ([]byte, error) {
			return append(append([]byte(nil), secret...), '\n'), nil
		})

		got, err := signalDesktopSQLKeyForOS("darwin", cfgPath)
		if err != nil {
			t.Fatalf("signalDesktopSQLKeyForOS(darwin): %v", err)
		}
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})

	t.Run("rejects unsupported OS for encryptedKey decryption", func(t *testing.T) {
		want := strings.Repeat("2a", 32)
		encHex := encryptSignalTestKey(t, "v10", want, []byte("peanuts"), 1)
		cfgPath := filepath.Join(t.TempDir(), "config.json")
		if err := os.WriteFile(cfgPath, []byte(`{"encryptedKey":"`+encHex+`"}`), 0o600); err != nil {
			t.Fatalf("write config.json: %v", err)
		}

		if _, err := signalDesktopSQLKeyForOS("windows", cfgPath); err == nil || !strings.Contains(err.Error(), "windows") {
			t.Fatalf("expected unsupported OS error for windows, got %v", err)
		}
	})

	t.Run("stops Linux keyring queries on first decrypting secret", func(t *testing.T) {
		want := strings.Repeat("5a", 32)
		secret := []byte("first-match-secret")
		encHex := encryptSignalTestKey(t, "v11", want, secret, 1)
		cfgPath := filepath.Join(t.TempDir(), "config.json")
		if err := os.WriteFile(cfgPath, []byte(`{"encryptedKey":"`+encHex+`"}`), 0o600); err != nil {
			t.Fatalf("write config.json: %v", err)
		}

		var calls int
		stubLinuxSecretLookup(t,
			func(file string) (string, error) {
				if file == "secret-tool" || file == "kwallet-query" {
					return "/usr/bin/" + file, nil
				}
				return "", errors.New("not found")
			},
			func(_ context.Context, _ string, _ ...string) ([]byte, error) {
				calls++
				return secret, nil
			},
		)

		got, err := signalDesktopSQLKeyForOS("linux", cfgPath)
		if err != nil {
			t.Fatalf("signalDesktopSQLKeyForOS(): %v", err)
		}
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
		if calls != 1 {
			t.Fatalf("expected early stop after 1 keyring call, got %d calls", calls)
		}
	})

	t.Run("resolves KWallet name from kwalletrc and env override", func(t *testing.T) {
		cfgHome := t.TempDir()
		if err := os.WriteFile(filepath.Join(cfgHome, "kwalletrc"), []byte("[Wallet]\nDefault Wallet=CustomVault\n"), 0o600); err != nil {
			t.Fatalf("write kwalletrc: %v", err)
		}
		t.Setenv("OPENMESSAGE_KWALLET", "")
		t.Setenv("XDG_CONFIG_HOME", cfgHome)

		want := strings.Repeat("7c", 32)
		secret := []byte("custom-kwallet-secret")
		encHex := encryptSignalTestKey(t, "v11", want, secret, 1)
		cfgPath := filepath.Join(t.TempDir(), "config.json")
		if err := os.WriteFile(cfgPath, []byte(`{"encryptedKey":"`+encHex+`"}`), 0o600); err != nil {
			t.Fatalf("write config.json: %v", err)
		}

		var wallets []string
		stubLinuxSecretLookup(t,
			func(file string) (string, error) {
				if file == "kwallet-query" {
					return "/usr/bin/kwallet-query", nil
				}
				return "", errors.New("not found")
			},
			func(_ context.Context, bin string, args ...string) ([]byte, error) {
				if bin == "/usr/bin/kwallet-query" && len(args) == 5 {
					wallets = append(wallets, args[4])
					return secret, nil
				}
				return nil, errors.New("not found")
			},
		)

		got, err := signalDesktopSQLKeyForOS("linux", cfgPath)
		if err != nil || got != want {
			t.Fatalf("signalDesktopSQLKeyForOS(kwalletrc) = (%q, %v), want %q", got, err, want)
		}
		if len(wallets) != 1 || wallets[0] != "CustomVault" {
			t.Fatalf("expected kwallet-query against CustomVault, got %v", wallets)
		}

		t.Setenv("OPENMESSAGE_KWALLET", "OverrideVault")
		wallets = nil
		got, err = signalDesktopSQLKeyForOS("linux", cfgPath)
		if err != nil || got != want {
			t.Fatalf("signalDesktopSQLKeyForOS(OPENMESSAGE_KWALLET) = (%q, %v), want %q", got, err, want)
		}
		if len(wallets) != 1 || wallets[0] != "OverrideVault" {
			t.Fatalf("expected kwallet-query against OverrideVault, got %v", wallets)
		}
	})
}

func TestSignalDesktopSupportDirForLinuxPrefersNewestDB(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home[1]")
	flatpakDir := filepath.Join(home, ".var", "app", "org.signal.Signal", "config", "Signal")
	appImageDir := filepath.Join(home, ".config", "Signal AppImage")
	betaDir := filepath.Join(home, ".config", "Signal Beta")
	snapDir := filepath.Join(home, "snap", "signal-desktop", "current", ".config", "Signal")
	for _, dir := range []string{flatpakDir, appImageDir, betaDir, snapDir} {
		if err := os.MkdirAll(filepath.Join(dir, "sql"), 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	for _, dir := range []string{flatpakDir, appImageDir, betaDir} {
		if err := os.WriteFile(filepath.Join(dir, "sql", "db.sqlite"), []byte("db"), 0o600); err != nil {
			t.Fatalf("write db in %s: %v", dir, err)
		}
	}
	// Empty db.sqlite in Snap should be ignored even if newer.
	if err := os.WriteFile(filepath.Join(snapDir, "sql", "db.sqlite"), nil, 0o600); err != nil {
		t.Fatalf("write empty db: %v", err)
	}
	older := time.Now().Add(-48 * time.Hour)
	mid := time.Now().Add(-24 * time.Hour)
	newer := time.Now().Add(-1 * time.Hour)
	if err := os.Chtimes(filepath.Join(flatpakDir, "sql", "db.sqlite"), older, older); err != nil {
		t.Fatalf("chtimes flatpak db: %v", err)
	}
	if err := os.Chtimes(filepath.Join(betaDir, "sql", "db.sqlite"), mid, mid); err != nil {
		t.Fatalf("chtimes beta db: %v", err)
	}
	if err := os.Chtimes(filepath.Join(appImageDir, "sql", "db.sqlite"), newer, newer); err != nil {
		t.Fatalf("chtimes appImage db: %v", err)
	}

	// Switched from Flatpak to AppImage without deleting Flatpak: picks newest DB.
	got := signalDesktopSupportDirForOS("linux", home, "")
	if got != appImageDir {
		t.Fatalf("got %q, want newest dir %q", got, appImageDir)
	}

	// If Flatpak has a newer -wal file, it wins even if db.sqlite itself is older.
	if err := os.WriteFile(filepath.Join(flatpakDir, "sql", "db.sqlite-wal"), []byte("wal"), 0o600); err != nil {
		t.Fatalf("write flatpak wal: %v", err)
	}
	if got := signalDesktopSupportDirForOS("linux", home, ""); got != flatpakDir {
		t.Fatalf("got %q with newer wal, want %q", got, flatpakDir)
	}

	// When no DB exists yet, honor absolute XDG_CONFIG_HOME and ignore relative XDG_CONFIG_HOME.
	emptyHome := t.TempDir()
	xdg := filepath.Join(emptyHome, "xdg-cfg")
	if got := signalDesktopSupportDirForOS("linux", emptyHome, xdg); got != filepath.Join(xdg, "Signal") {
		t.Fatalf("XDG fallback = %q, want %q", got, filepath.Join(xdg, "Signal"))
	}
	if got := signalDesktopSupportDirForOS("linux", emptyHome, "relative/cfg"); got != filepath.Join(emptyHome, ".config", "Signal") {
		t.Fatalf("relative XDG fallback = %q, want %q", got, filepath.Join(emptyHome, ".config", "Signal"))
	}

	// Empty home + empty XDG (or unsupported OS) must not produce relative paths.
	if got := signalDesktopSupportDirForOS("linux", "", ""); got != "" {
		t.Fatalf("empty home/XDG fallback = %q, want empty", got)
	}
	if got := signalDesktopSupportDirForOS("darwin", "", ""); got != "" {
		t.Fatalf("empty darwin home fallback = %q, want empty", got)
	}
	if got := signalDesktopSupportDirForOS("windows", emptyHome, ""); got != "" {
		t.Fatalf("unsupported OS fallback = %q, want empty", got)
	}
}

func TestSignalDesktopAddonPathsIncludesLinuxPackages(t *testing.T) {
	home := "/home/tester"
	paths := signalDesktopAddonPathsForOS("linux", "amd64", home)
	joined := filepath.ToSlash(strings.Join(paths, "\n"))
	for _, wantSubstr := range []string{
		"/opt/Signal/resources/app.asar.unpacked/",
		"/usr/lib/signal-desktop/app.asar.unpacked/",
		"/snap/signal-desktop/current/",
		"/var/lib/flatpak/app/org.signal.Signal/",
		"/home/tester/.local/share/flatpak/app/org.signal.Signal/",
	} {
		if !strings.Contains(joined, wantSubstr) {
			t.Fatalf("expected %q in Linux addon candidates:\n%s", wantSubstr, joined)
		}
	}
	for _, path := range paths {
		slash := filepath.ToSlash(path)
		if strings.HasPrefix(slash, "/tmp/") || strings.HasPrefix(slash, "/var/tmp/") {
			t.Fatalf("unexpected shared temp addon candidate %q", path)
		}
	}

	darwinNoHome := signalDesktopAddonPathsForOS("darwin", "arm64", "")
	if len(darwinNoHome) != 1 || !strings.HasPrefix(darwinNoHome[0], filepath.Join(string(filepath.Separator), "Applications")) {
		t.Fatalf("expected only /Applications path when home is empty, got %v", darwinNoHome)
	}
	if got := signalDesktopAddonPathsForOS("windows", "amd64", home); got != nil {
		t.Fatalf("expected nil addon paths on unsupported OS, got %v", got)
	}
}

func TestSignalDesktopAddonOverrideValidation(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("OPENMESSAGES_SIGNAL_ADDON_PATH", dir)
	if _, err := signalDesktopAddonPath(); err == nil || !strings.Contains(err.Error(), "directory") {
		t.Fatalf("expected directory override error, got %v", err)
	}

	t.Setenv("OPENMESSAGES_SIGNAL_ADDON_PATH", filepath.Join(dir, "missing.node"))
	if _, err := signalDesktopAddonPath(); err == nil || !strings.Contains(err.Error(), "OPENMESSAGES_SIGNAL_ADDON_PATH") {
		t.Fatalf("expected missing override error, got %v", err)
	}

	addonFile := filepath.Join(dir, "addon.node")
	if err := os.WriteFile(addonFile, []byte("elf"), 0o600); err != nil {
		t.Fatalf("write addonFile: %v", err)
	}
	t.Setenv("OPENMESSAGES_SIGNAL_ADDON_PATH", addonFile)
	got, err := signalDesktopAddonPath()
	if err != nil || got != addonFile {
		t.Fatalf("signalDesktopAddonPath() = (%q, %v), want %q", got, err, addonFile)
	}

	t.Chdir(dir)
	t.Setenv("OPENMESSAGES_SIGNAL_ADDON_PATH", "addon.node")
	gotRel, err := signalDesktopAddonPath()
	if err != nil || !filepath.IsAbs(gotRel) || gotRel != addonFile {
		t.Fatalf("relative override = (%q, %v), want abs %q", gotRel, err, addonFile)
	}
}

func TestSnapshotSQLiteFilesCopiesSidecarsWithoutSHM(t *testing.T) {
	t.Run("copies wal and journal while omitting shm and cleaning up", func(t *testing.T) {
		dir := t.TempDir()
		dbPath := filepath.Join(dir, "db.sqlite")
		for _, item := range []struct {
			suffix string
			data   string
		}{
			{"", "main-db"},
			{"-wal", "wal-data"},
			{"-shm", "shm-data"},
			{"-journal", "journal-data"},
		} {
			if err := os.WriteFile(dbPath+item.suffix, []byte(item.data), 0o600); err != nil {
				t.Fatalf("write %s: %v", item.suffix, err)
			}
		}

		snapPath, cleanup, err := snapshotSQLiteFiles(context.Background(), dbPath)
		if err != nil {
			t.Fatalf("snapshotSQLiteFiles(): %v", err)
		}
		for _, item := range []struct {
			suffix string
			data   string
		}{
			{"", "main-db"},
			{"-wal", "wal-data"},
			{"-journal", "journal-data"},
		} {
			raw, err := os.ReadFile(snapPath + item.suffix)
			if err != nil {
				t.Fatalf("read snapshot %s: %v", item.suffix, err)
			}
			if string(raw) != item.data {
				t.Fatalf("snapshot %s = %q, want %q", item.suffix, string(raw), item.data)
			}
		}
		if _, err := os.Stat(snapPath + "-shm"); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected -shm not to be copied to snapshot, err=%v", err)
		}

		cleanup()
		if _, err := os.Stat(filepath.Dir(snapPath)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected temp snapshot dir to be removed, err=%v", err)
		}
	})

	t.Run("fails when sidecar cannot be copied as a file", func(t *testing.T) {
		badDir := t.TempDir()
		badDB := filepath.Join(badDir, "db.sqlite")
		if err := os.WriteFile(badDB, []byte("main-db"), 0o600); err != nil {
			t.Fatalf("write badDB: %v", err)
		}
		if err := os.Mkdir(badDB+"-wal", 0o700); err != nil {
			t.Fatalf("mkdir fake wal: %v", err)
		}
		if _, _, err := snapshotSQLiteFiles(context.Background(), badDB); err == nil {
			t.Fatal("expected error when -wal sidecar cannot be copied as a file")
		}
	})

	t.Run("retries on concurrent WAL mutation and settles cleanly", func(t *testing.T) {
		retryDir := t.TempDir()
		retryDB := filepath.Join(retryDir, "db.sqlite")
		if err := os.WriteFile(retryDB, []byte("db-v1"), 0o600); err != nil {
			t.Fatalf("write retryDB: %v", err)
		}
		if err := os.WriteFile(retryDB+"-wal", []byte("wal-v1"), 0o600); err != nil {
			t.Fatalf("write retryWAL: %v", err)
		}
		origHook := snapshotRetryHook
		t.Cleanup(func() { snapshotRetryHook = origHook })
		attempts := 0
		snapshotRetryHook = func(attempt int) {
			attempts = attempt + 1
			if attempt == 0 {
				_ = os.WriteFile(retryDB+"-wal", []byte("wal-v2-updated"), 0o600)
			}
		}
		retrySnap, retryCleanup, err := snapshotSQLiteFiles(context.Background(), retryDB)
		if err != nil {
			t.Fatalf("snapshotSQLiteFiles(retry) failed: %v", err)
		}
		defer retryCleanup()
		if attempts != 2 {
			t.Fatalf("expected 2 snapshot attempts after concurrent WAL write, got %d", attempts)
		}
		gotWAL, err := os.ReadFile(retrySnap + "-wal")
		if err != nil {
			t.Fatalf("read retried wal: %v", err)
		}
		if string(gotWAL) != "wal-v2-updated" {
			t.Fatalf("retried wal = %q, want wal-v2-updated", string(gotWAL))
		}
	})

	t.Run("detects same-size same-mtime header/WAL byte mutations", func(t *testing.T) {
		retryDir := t.TempDir()
		retryDB := filepath.Join(retryDir, "db.sqlite")
		fixedTime := time.Now().Add(-time.Minute).Truncate(time.Second)
		if err := os.WriteFile(retryDB, []byte("SQLite-head-v1"), 0o600); err != nil {
			t.Fatalf("write retryDB: %v", err)
		}
		walPath := retryDB + "-wal"
		if err := os.WriteFile(walPath, []byte("wal-0001"), 0o600); err != nil {
			t.Fatalf("write retryWAL: %v", err)
		}
		_ = os.Chtimes(walPath, fixedTime, fixedTime)

		origHook := snapshotRetryHook
		t.Cleanup(func() { snapshotRetryHook = origHook })
		attempts := 0
		snapshotRetryHook = func(attempt int) {
			attempts = attempt + 1
			if attempt == 0 {
				// Exact same length ("wal-0002") and exact same mtime.
				_ = os.WriteFile(walPath, []byte("wal-0002"), 0o600)
				_ = os.Chtimes(walPath, fixedTime, fixedTime)
			}
		}
		retrySnap, retryCleanup, err := snapshotSQLiteFiles(context.Background(), retryDB)
		if err != nil {
			t.Fatalf("snapshotSQLiteFiles(same-size header mutation) failed: %v", err)
		}
		defer retryCleanup()
		if attempts != 2 {
			t.Fatalf("expected retry on same-size/same-mtime byte change, got %d attempt(s)", attempts)
		}
		gotWAL, err := os.ReadFile(retrySnap + "-wal")
		if err != nil {
			t.Fatalf("read retried wal: %v", err)
		}
		if string(gotWAL) != "wal-0002" {
			t.Fatalf("retried wal = %q, want wal-0002", string(gotWAL))
		}
	})

	t.Run("cleans up temp dir when concurrent mutations exhaust retries", func(t *testing.T) {
		retryDir := t.TempDir()
		retryDB := filepath.Join(retryDir, "db.sqlite")
		if err := os.WriteFile(retryDB, []byte("db-v1"), 0o600); err != nil {
			t.Fatalf("write retryDB: %v", err)
		}
		snapTempRoot := t.TempDir()
		setTestTempRoot(t, snapTempRoot)

		origHook := snapshotRetryHook
		t.Cleanup(func() { snapshotRetryHook = origHook })
		failAttempts := 0
		snapshotRetryHook = func(attempt int) {
			failAttempts = attempt + 1
			_ = os.WriteFile(retryDB+"-wal", []byte("wal-churn-"+time.Now().Format(time.RFC3339Nano)), 0o600)
		}
		if _, _, err := snapshotSQLiteFiles(context.Background(), retryDB); err == nil || !strings.Contains(err.Error(), "changed during snapshot") {
			t.Fatalf("expected snapshot change error, got %v", err)
		}
		if failAttempts != snapshotMaxAttempts {
			t.Fatalf("expected %d attempts on persistent mutation, got %d", snapshotMaxAttempts, failAttempts)
		}
		leftovers, err := os.ReadDir(snapTempRoot)
		if err != nil {
			t.Fatalf("readdir snapTempRoot: %v", err)
		}
		if len(leftovers) != 0 {
			t.Fatalf("expected temp snapshot dirs cleaned up after failure, found %d", len(leftovers))
		}
	})

	t.Run("stops immediately when context is canceled", func(t *testing.T) {
		dir := t.TempDir()
		dbPath := filepath.Join(dir, "db.sqlite")
		if err := os.WriteFile(dbPath, []byte("db"), 0o600); err != nil {
			t.Fatalf("write db: %v", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, _, err := snapshotSQLiteFiles(ctx, dbPath); !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	})
}

func TestVerifySignalDesktopIdentity(t *testing.T) {
	t.Run("accepts matching E164 and legacy device suffix", func(t *testing.T) {
		for _, num := range []string{"+15550001111", "+15550001111.1"} {
			if err := verifySignalDesktopIdentity(&signalDesktopExport{SelfNumber: num}, "+15550001111"); err != nil {
				t.Fatalf("unexpected error for %q: %v", num, err)
			}
		}
	})

	t.Run("rejects mismatched E164 or service ID conversation", func(t *testing.T) {
		err := verifySignalDesktopIdentity(&signalDesktopExport{SelfNumber: "+15559990000"}, "+15550001111")
		if !errors.Is(err, errSignalProfileAccountMismatch) {
			t.Fatalf("expected errSignalProfileAccountMismatch, got %v", err)
		}

		err = verifySignalDesktopIdentity(&signalDesktopExport{
			SelfServiceID: "uuid-other",
			Conversations: []signalDesktopConversationRow{{
				ID: "self", Type: "private", ServiceID: "uuid-other", E164: "+15559990000",
			}},
		}, "+15550001111")
		if !errors.Is(err, errSignalProfileAccountMismatch) {
			t.Fatalf("expected uuid->e164 mismatch error, got %v", err)
		}
	})

	t.Run("allows fixtures without items identity metadata", func(t *testing.T) {
		if err := verifySignalDesktopIdentity(&signalDesktopExport{}, "+15550001111"); err != nil {
			t.Fatalf("unexpected error for empty metadata: %v", err)
		}
	})
}

func TestExportDesktopArchiveDirectReadAndSnapshotFallback(t *testing.T) {
	origRunHelper := runSignalDesktopHelper
	origNodePath := signalDesktopNodePathFn
	origAddonPath := signalDesktopAddonPathFn
	origSQLKey := signalDesktopSQLKeyFn
	origWriteHelper := writeSignalDesktopHelperFn
	t.Cleanup(func() {
		runSignalDesktopHelper = origRunHelper
		signalDesktopNodePathFn = origNodePath
		signalDesktopAddonPathFn = origAddonPath
		signalDesktopSQLKeyFn = origSQLKey
		writeSignalDesktopHelperFn = origWriteHelper
	})

	signalDesktopNodePathFn = func() (string, error) { return "/usr/bin/node", nil }
	signalDesktopAddonPathFn = func() (string, error) { return "/tmp/addon.node", nil }
	signalDesktopSQLKeyFn = func(string) (string, error) { return "cafebabe", nil }
	writeSignalDesktopHelperFn = func() (string, func(), error) { return "/tmp/helper.cjs", func() {}, nil }

	dir := t.TempDir()
	dbPath := filepath.Join(dir, "db.sqlite")
	if err := os.WriteFile(dbPath, []byte("sqlite-bytes"), 0o600); err != nil {
		t.Fatalf("write db: %v", err)
	}
	okJSON, _ := json.Marshal(signalDesktopExport{SelfNumber: "+15550001111"})
	s := &SignalDesktop{MyAddress: "+15550001111"}

	t.Run("reads live db directly without copying", func(t *testing.T) {
		var seenPaths []string
		runSignalDesktopHelper = func(_ context.Context, _, _, _ string, args ...string) ([]byte, error) {
			seenPaths = append(seenPaths, args[0])
			return okJSON, nil
		}
		if _, err := s.exportDesktopArchive(dir, dbPath, 0); err != nil {
			t.Fatalf("exportDesktopArchive: %v", err)
		}
		if len(seenPaths) != 1 || seenPaths[0] != dbPath {
			t.Fatalf("expected single direct read of %q, got %v", dbPath, seenPaths)
		}
	})

	t.Run("falls back to snapshot on SQLITE_BUSY error", func(t *testing.T) {
		var seenPaths []string
		runSignalDesktopHelper = func(_ context.Context, _, _, _ string, args ...string) ([]byte, error) {
			seenPaths = append(seenPaths, args[0])
			if len(seenPaths) == 1 {
				return nil, &exec.ExitError{Stderr: []byte("SqliteError: database is locked")}
			}
			return okJSON, nil
		}
		if _, err := s.exportDesktopArchive(dir, dbPath, 0); err != nil {
			t.Fatalf("exportDesktopArchive fallback: %v", err)
		}
		if len(seenPaths) != 2 || seenPaths[0] != dbPath || seenPaths[1] == dbPath {
			t.Fatalf("expected direct path then snapshot path, got %v", seenPaths)
		}
	})

	t.Run("does not snapshot on non-lock errors", func(t *testing.T) {
		var calls int
		runSignalDesktopHelper = func(_ context.Context, _, _, _ string, _ ...string) ([]byte, error) {
			calls++
			return nil, &exec.ExitError{Stderr: []byte("SqliteError: file is not a database")}
		}
		if _, err := s.exportDesktopArchive(dir, dbPath, 0); err == nil {
			t.Fatal("expected non-lock error to fail")
		}
		if calls != 1 {
			t.Fatalf("expected 1 call without snapshot fallback on wrong key, got %d", calls)
		}
	})
}

func TestImportFromDBMultiProfileMatchingAndMismatch(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("profile discovery test covers linux/darwin paths")
	}

	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("OPENMESSAGES_SIGNAL_DESKTOP_DIR", "")

	var betaDir, stableDir string
	if runtime.GOOS == "darwin" {
		betaDir = filepath.Join(home, "Library", "Application Support", "Signal Beta")
		stableDir = filepath.Join(home, "Library", "Application Support", "Signal")
	} else {
		betaDir = filepath.Join(home, ".config", "Signal Beta")
		stableDir = filepath.Join(home, ".config", "Signal")
	}
	for _, dir := range []string{betaDir, stableDir} {
		if err := os.MkdirAll(filepath.Join(dir, "sql"), 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
		if err := os.WriteFile(filepath.Join(dir, "sql", "db.sqlite"), []byte("db"), 0o600); err != nil {
			t.Fatalf("write db %s: %v", dir, err)
		}
	}
	older := time.Now().Add(-2 * time.Hour)
	newer := time.Now().Add(-5 * time.Minute)
	_ = os.Chtimes(filepath.Join(stableDir, "sql", "db.sqlite"), older, older)
	_ = os.Chtimes(filepath.Join(betaDir, "sql", "db.sqlite"), newer, newer)

	origRunHelper := runSignalDesktopHelper
	origNodePath := signalDesktopNodePathFn
	origAddonPath := signalDesktopAddonPathFn
	origSQLKey := signalDesktopSQLKeyFn
	origWriteHelper := writeSignalDesktopHelperFn
	t.Cleanup(func() {
		runSignalDesktopHelper = origRunHelper
		signalDesktopNodePathFn = origNodePath
		signalDesktopAddonPathFn = origAddonPath
		signalDesktopSQLKeyFn = origSQLKey
		writeSignalDesktopHelperFn = origWriteHelper
	})

	signalDesktopNodePathFn = func() (string, error) { return "/usr/bin/node", nil }
	signalDesktopAddonPathFn = func() (string, error) { return "/tmp/addon.node", nil }
	signalDesktopSQLKeyFn = func(string) (string, error) { return "deadbeef", nil }
	writeSignalDesktopHelperFn = func() (string, func(), error) { return "/tmp/helper.cjs", func() {}, nil }

	runSignalDesktopHelper = func(_ context.Context, _, _, _ string, args ...string) ([]byte, error) {
		switch {
		case strings.HasPrefix(args[0], betaDir):
			return json.Marshal(signalDesktopExport{
				SelfNumber: "+15559990000",
				Conversations: []signalDesktopConversationRow{{
					ID: "c-beta", Type: "private", ProfileFullName: "Wrong Account", E164: "+15558881111", ActiveAt: 1000,
				}},
			})
		case strings.HasPrefix(args[0], stableDir):
			return json.Marshal(signalDesktopExport{
				SelfNumber: "+15550001111",
				Conversations: []signalDesktopConversationRow{{
					ID: "c-stable", Type: "private", ProfileFullName: "Alice", E164: "+15551234567", ActiveAt: 2000,
				}},
				Messages: []signalDesktopMessageRow{{
					ID: "m1", ConversationID: "c-stable", Type: "incoming", Body: "hi from stable", SentAt: 2000, ReceivedAt: 2000, Source: "+15551234567",
				}},
			})
		default:
			return nil, errors.New("unexpected db path")
		}
	}

	store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatalf("db.New: %v", err)
	}
	defer store.Close()

	// Newest profile (Signal Beta) belongs to +15559990000; auto-discovery skips it and imports Signal (+15550001111).
	imp := &SignalDesktop{MyName: "Me", MyAddress: "+15550001111", SinceMS: -1}
	res, err := imp.ImportFromDB(store)
	if err != nil {
		t.Fatalf("ImportFromDB auto multi-profile: %v", err)
	}
	if res.MessagesImported != 1 {
		t.Fatalf("MessagesImported = %d, want 1", res.MessagesImported)
	}
	if convo, err := store.GetConversation("signal:+15558881111"); err == nil && convo != nil {
		t.Fatalf("unexpected conversation imported from wrong profile: %+v", convo)
	}

	// Explicit SupportDir pointing at mismatched profile must fail instead of falling back.
	explicitWrong := &SignalDesktop{SupportDir: betaDir, MyName: "Me", MyAddress: "+15550001111", SinceMS: -1}
	if _, err := explicitWrong.ImportFromDB(store); !errors.Is(err, errSignalProfileAccountMismatch) {
		t.Fatalf("expected errSignalProfileAccountMismatch for explicit wrong dir, got %v", err)
	}

	// Unknown MyAddress must fail rather than mixing any profile.
	unknownAddr := &SignalDesktop{MyName: "Me", MyAddress: "+15557776666", SinceMS: -1}
	if _, err := unknownAddr.ImportFromDB(store); !errors.Is(err, errSignalProfileAccountMismatch) {
		t.Fatalf("expected errSignalProfileAccountMismatch when no profile matches, got %v", err)
	}
}

func TestLooksLikeSignalHexKey(t *testing.T) {
	if !looksLikeSignalHexKey(hex.EncodeToString(bytes.Repeat([]byte{0xab}, 32))) {
		t.Fatal("expected 64-char hex key to be accepted")
	}
	if looksLikeSignalHexKey("not-hex-key") {
		t.Fatal("expected non-hex key to be rejected")
	}
}
