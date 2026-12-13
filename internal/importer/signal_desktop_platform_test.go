package importer

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha1"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/pbkdf2"
	_ "modernc.org/sqlite"

	"github.com/maxghenis/openmessage/internal/db"
)

func setTestTempRoot(t *testing.T, dir string) {
	t.Helper()
	t.Setenv("TMPDIR", dir)
	t.Setenv("TMP", dir)
	t.Setenv("TEMP", dir)
	setTestCacheDir(t, t.TempDir())
}

func setTestCacheDir(t *testing.T, dir string) {
	t.Helper()
	t.Setenv("XDG_CACHE_HOME", dir)
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv("LocalAppData", dir)
}

func setTestHomeDir(t *testing.T, dir string) {
	t.Helper()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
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

func stubDarwinSafeStorage(t *testing.T, fn func(context.Context, string) ([]byte, error)) {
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

		stubDarwinSafeStorage(t, func(_ context.Context, service string) ([]byte, error) {
			if service != "Signal Safe Storage" {
				return nil, errors.New("unexpected keychain service: " + service)
			}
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

	t.Run("resolves Darwin Safe Storage per profile before fallback", func(t *testing.T) {
		want := strings.Repeat("29", 32)
		secret := []byte("darwin-beta-secret")
		encHex := encryptSignalTestKey(t, "v10", want, secret, 1003)
		betaDir := filepath.Join(t.TempDir(), "Signal Beta")
		if err := os.MkdirAll(betaDir, 0o700); err != nil {
			t.Fatalf("mkdir Signal Beta: %v", err)
		}
		cfgPath := filepath.Join(betaDir, "config.json")
		if err := os.WriteFile(cfgPath, []byte(`{"encryptedKey":"`+encHex+`"}`), 0o600); err != nil {
			t.Fatalf("write config.json: %v", err)
		}

		var services []string
		stubDarwinSafeStorage(t, func(_ context.Context, service string) ([]byte, error) {
			services = append(services, service)
			if service == "Signal Beta Safe Storage" {
				return secret, nil
			}
			return nil, errors.New("not found")
		})

		got, err := signalDesktopSQLKeyForOS("darwin", cfgPath)
		if err != nil || got != want {
			t.Fatalf("signalDesktopSQLKeyForOS(darwin beta) = (%q, %v), want %q", got, err, want)
		}
		if !slices.Equal(services, []string{"Signal Beta Safe Storage"}) {
			t.Fatalf("queried services = %v, want [Signal Beta Safe Storage]", services)
		}
	})

	t.Run("validates ciphertext length and safeStorageBackend before keyring commands", func(t *testing.T) {
		stubLinuxSecretLookup(t,
			func(file string) (string, error) {
				t.Fatalf("unexpected LookPath(%q) before validation", file)
				return "", errors.New("unexpected")
			},
			func(_ context.Context, bin string, _ ...string) ([]byte, error) {
				t.Fatalf("unexpected command %q before validation", bin)
				return nil, errors.New("unexpected")
			},
		)

		// Unaligned v11 ciphertext (5 bytes instead of 16-byte AES block multiple).
		badCipherHex := hex.EncodeToString([]byte("v11short"))
		cfgPath := filepath.Join(t.TempDir(), "config.json")
		_ = os.WriteFile(cfgPath, []byte(`{"encryptedKey":"`+badCipherHex+`"}`), 0o600)
		if _, err := signalDesktopSQLKeyForOS("linux", cfgPath); err == nil || !strings.Contains(err.Error(), "length") {
			t.Fatalf("expected ciphertext length error, got %v", err)
		}

		want := strings.Repeat("3a", 32)
		validV11Hex := encryptSignalTestKey(t, "v11", want, []byte("sec"), 1)
		_ = os.WriteFile(cfgPath, []byte(`{"encryptedKey":"`+validV11Hex+`","safeStorageBackend":"dpapi"}`), 0o600)
		if _, err := signalDesktopSQLKeyForOS("linux", cfgPath); err == nil || !strings.Contains(err.Error(), "safeStorageBackend") {
			t.Fatalf("expected unsupported safeStorageBackend error, got %v", err)
		}

		_ = os.WriteFile(cfgPath, []byte(`{"encryptedKey":"`+validV11Hex+`","safeStorageBackend":"basic_text"}`), 0o600)
		if _, err := signalDesktopSQLKeyForOS("linux", cfgPath); err == nil || !strings.Contains(err.Error(), "incompatible") {
			t.Fatalf("expected basic_text/v11 incompatibility error, got %v", err)
		}
	})

	t.Run("routes safeStorageBackend and shares one deadline across lookups", func(t *testing.T) {
		want := strings.Repeat("4b", 32)
		secret := []byte("gnome-only-secret")
		encHex := encryptSignalTestKey(t, "v11", want, secret, 1)
		cfgPath := filepath.Join(t.TempDir(), "config.json")
		if err := os.WriteFile(cfgPath, []byte(`{"encryptedKey":"`+encHex+`","safeStorageBackend":"gnome_libsecret"}`), 0o600); err != nil {
			t.Fatalf("write config.json: %v", err)
		}

		var deadlines []time.Time
		stubLinuxSecretLookup(t,
			func(file string) (string, error) {
				if file == "kwallet-query" {
					t.Fatal("unexpected kwallet-query lookup for gnome_libsecret backend")
				}
				if file == "secret-tool" {
					return "/usr/bin/secret-tool", nil
				}
				return "", errors.New("not found")
			},
			func(ctx context.Context, _ string, args ...string) ([]byte, error) {
				dl, ok := ctx.Deadline()
				if !ok {
					t.Fatal("expected deadline on keyring lookup ctx")
				}
				deadlines = append(deadlines, dl)
				if len(deadlines) == 1 {
					return nil, errors.New("miss first app")
				}
				if len(args) >= 5 && args[4] == "Signal Beta" {
					return secret, nil
				}
				return nil, errors.New("miss")
			},
		)

		got, err := signalDesktopSQLKeyForOS("linux", cfgPath)
		if err != nil || got != want {
			t.Fatalf("signalDesktopSQLKeyForOS(gnome_libsecret) = (%q, %v), want %q", got, err, want)
		}
		if len(deadlines) != 2 || !deadlines[0].Equal(deadlines[1]) {
			t.Fatalf("expected shared single deadline across lookups, got %v", deadlines)
		}
	})

	t.Run("queries KWallet D-Bus networkWallet when kwalletrc omits Default Wallet", func(t *testing.T) {
		t.Setenv("OPENMESSAGE_KWALLET", "")
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		setTestHomeDir(t, t.TempDir())
		want := strings.Repeat("6d", 32)
		secret := []byte("dbus-kwallet-secret")
		encHex := encryptSignalTestKey(t, "v11", want, secret, 1)
		cfgPath := filepath.Join(t.TempDir(), "config.json")
		if err := os.WriteFile(cfgPath, []byte(`{"encryptedKey":"`+encHex+`","safeStorageBackend":"kwallet6"}`), 0o600); err != nil {
			t.Fatalf("write config.json: %v", err)
		}

		var seenWallets []string
		stubLinuxSecretLookup(t,
			func(file string) (string, error) {
				switch file {
				case "secret-tool":
					t.Fatal("unexpected secret-tool lookup for kwallet6 backend")
				case "gdbus", "kwallet-query":
					return "/usr/bin/" + file, nil
				}
				return "", errors.New("not found")
			},
			func(_ context.Context, bin string, args ...string) ([]byte, error) {
				if bin == "/usr/bin/gdbus" {
					return []byte("('DBusWorkWallet',)\n"), nil
				}
				if bin == "/usr/bin/kwallet-query" && len(args) == 5 {
					seenWallets = append(seenWallets, args[4])
					return secret, nil
				}
				return nil, errors.New("not found")
			},
		)

		got, err := signalDesktopSQLKeyForOS("linux", cfgPath)
		if err != nil || got != want {
			t.Fatalf("signalDesktopSQLKeyForOS(kwallet dbus) = (%q, %v), want %q", got, err, want)
		}
		if !slices.Equal(seenWallets, []string{"DBusWorkWallet"}) {
			t.Fatalf("kwallet wallets = %v, want [DBusWorkWallet]", seenWallets)
		}
	})

	t.Run("falls through D-Bus clients when qdbus6 fails and prioritizes kwalletd5 for kwallet5 backend", func(t *testing.T) {
		t.Setenv("OPENMESSAGE_KWALLET", "")
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		setTestHomeDir(t, t.TempDir())
		want := strings.Repeat("8e", 32)
		secret := []byte("kde5-dbus-secret")
		encHex := encryptSignalTestKey(t, "v11", want, secret, 1)
		cfgPath := filepath.Join(t.TempDir(), "config.json")
		if err := os.WriteFile(cfgPath, []byte(`{"encryptedKey":"`+encHex+`","safeStorageBackend":"kwallet5"}`), 0o600); err != nil {
			t.Fatalf("write config.json: %v", err)
		}

		var qdbus6Services []string
		var seenWallets []string
		stubLinuxSecretLookup(t,
			func(file string) (string, error) {
				switch file {
				case "qdbus6", "gdbus", "kwallet-query":
					return "/usr/bin/" + file, nil
				}
				return "", errors.New("not found")
			},
			func(_ context.Context, bin string, args ...string) ([]byte, error) {
				switch bin {
				case "/usr/bin/qdbus6":
					if len(args) > 0 {
						qdbus6Services = append(qdbus6Services, args[0])
					}
					return nil, errors.New("qdbus6 unavailable in KDE5 session")
				case "/usr/bin/gdbus":
					if len(args) >= 4 && args[3] == "org.kde.kwalletd5" {
						return []byte("('KDE5Wallet',)\n"), nil
					}
					return nil, errors.New("kwalletd6 inactive")
				case "/usr/bin/kwallet-query":
					if len(args) == 5 {
						seenWallets = append(seenWallets, args[4])
						return secret, nil
					}
				}
				return nil, errors.New("not found")
			},
		)

		got, err := signalDesktopSQLKeyForOS("linux", cfgPath)
		if err != nil || got != want {
			t.Fatalf("signalDesktopSQLKeyForOS(kwallet5 fallback) = (%q, %v), want %q", got, err, want)
		}
		if len(qdbus6Services) != 2 || qdbus6Services[0] != "org.kde.kwalletd5" {
			t.Fatalf("expected qdbus6 to query kwalletd5 first for kwallet5 backend, got %v", qdbus6Services)
		}
		if !slices.Equal(seenWallets, []string{"KDE5Wallet"}) {
			t.Fatalf("kwallet wallets = %v, want [KDE5Wallet]", seenWallets)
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
		setTestHomeDir(t, t.TempDir())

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
		origDelay := snapshotRetryDelayFn
		origHook := snapshotRetryHook
		t.Cleanup(func() {
			snapshotRetryDelayFn = origDelay
			snapshotRetryHook = origHook
		})
		snapshotRetryDelayFn = func(int) time.Duration { return 5 * time.Millisecond }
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

		origDelay := snapshotRetryDelayFn
		origHook := snapshotRetryHook
		t.Cleanup(func() {
			snapshotRetryDelayFn = origDelay
			snapshotRetryHook = origHook
		})
		snapshotRetryDelayFn = func(int) time.Duration { return 5 * time.Millisecond }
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

		origDelay := snapshotRetryDelayFn
		origHook := snapshotRetryHook
		t.Cleanup(func() {
			snapshotRetryDelayFn = origDelay
			snapshotRetryHook = origHook
		})
		snapshotRetryDelayFn = func(int) time.Duration { return 5 * time.Millisecond }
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
		if count, err := countSignalSnapshotTempDirs(snapTempRoot); err != nil {
			t.Fatal(err)
		} else if count != 0 {
			t.Fatalf("expected temp snapshot dirs cleaned up after failure, found %d", count)
		}
	})

	t.Run("spaces default retry backoff across multiple seconds", func(t *testing.T) {
		var total time.Duration
		for attempt := 0; attempt < snapshotMaxAttempts; attempt++ {
			total += defaultSnapshotRetryDelay(attempt)
		}
		if total < 3*time.Second {
			t.Fatalf("total default snapshot retry backoff = %v, want >= 3s", total)
		}
	})

	t.Run("enforces temp snapshot byte budget", func(t *testing.T) {
		dir := t.TempDir()
		dbPath := filepath.Join(dir, "db.sqlite")
		if err := os.WriteFile(dbPath, bytes.Repeat([]byte("a"), 128), 0o600); err != nil {
			t.Fatalf("write db: %v", err)
		}
		if err := os.WriteFile(dbPath+"-wal", bytes.Repeat([]byte("b"), 128), 0o600); err != nil {
			t.Fatalf("write wal: %v", err)
		}
		origMax := signalSnapshotMaxBytes
		t.Cleanup(func() { signalSnapshotMaxBytes = origMax })
		signalSnapshotMaxBytes = 200
		t.Setenv("OPENMESSAGES_SIGNAL_MAX_SNAPSHOT_BYTES", "")

		snapTempRoot := t.TempDir()
		setTestTempRoot(t, snapTempRoot)
		if _, _, err := snapshotSQLiteFiles(context.Background(), dbPath); err == nil || !strings.Contains(err.Error(), "budget") {
			t.Fatalf("expected temp byte budget error, got %v", err)
		}
		if count, err := countSignalSnapshotTempDirs(snapTempRoot); err != nil {
			t.Fatal(err)
		} else if count != 0 {
			t.Fatalf("expected no temp dirs when budget exceeded, found %d", count)
		}
	})

	t.Run("honors OPENMESSAGES_SIGNAL_MAX_SNAPSHOT_BYTES override", func(t *testing.T) {
		dir := t.TempDir()
		dbPath := filepath.Join(dir, "db.sqlite")
		if err := os.WriteFile(dbPath, bytes.Repeat([]byte("a"), 128), 0o600); err != nil {
			t.Fatalf("write db: %v", err)
		}
		if err := os.WriteFile(dbPath+"-wal", bytes.Repeat([]byte("b"), 128), 0o600); err != nil {
			t.Fatalf("write wal: %v", err)
		}
		origMax := signalSnapshotMaxBytes
		t.Cleanup(func() { signalSnapshotMaxBytes = origMax })
		signalSnapshotMaxBytes = 0
		t.Setenv("OPENMESSAGES_SIGNAL_MAX_SNAPSHOT_BYTES", "200")

		snapTempRoot := t.TempDir()
		setTestTempRoot(t, snapTempRoot)
		if _, _, err := snapshotSQLiteFiles(context.Background(), dbPath); err == nil || !strings.Contains(err.Error(), "budget") {
			t.Fatalf("expected env budget error, got %v", err)
		}
		if count, err := countSignalSnapshotTempDirs(snapTempRoot); err != nil {
			t.Fatal(err)
		} else if count != 0 {
			t.Fatalf("expected no temp dirs when env budget exceeded, found %d", count)
		}
	})

	t.Run("allows archives larger than 2 GiB when temp disk space suffices", func(t *testing.T) {
		origMax := signalSnapshotMaxBytes
		origAvail := tempDirAvailableBytesFn
		t.Cleanup(func() {
			signalSnapshotMaxBytes = origMax
			tempDirAvailableBytesFn = origAvail
		})
		signalSnapshotMaxBytes = 0
		t.Setenv("OPENMESSAGES_SIGNAL_MAX_SNAPSHOT_BYTES", "")
		tempDirAvailableBytesFn = func(string) (uint64, bool, error) {
			return 20 << 30, true, nil
		}
		metas := [len(sqliteSnapshotSuffixes)]snapshotFileMeta{
			{exists: true, size: 3 << 30},
			{exists: true, size: 256 << 20},
		}
		limit, err := resolveSnapshotCopyLimit(t.TempDir(), metas)
		if err != nil {
			t.Fatalf("resolveSnapshotCopyLimit(>2GiB): %v", err)
		}
		if wantMin := int64(3<<30) + int64(256<<20); limit < wantMin {
			t.Fatalf("resolveSnapshotCopyLimit = %d, want >= %d", limit, wantMin)
		}
	})

	t.Run("rejects snapshot before copying when temp disk free space is insufficient", func(t *testing.T) {
		dir := t.TempDir()
		dbPath := filepath.Join(dir, "db.sqlite")
		if err := os.WriteFile(dbPath, bytes.Repeat([]byte("a"), 128), 0o600); err != nil {
			t.Fatalf("write db: %v", err)
		}
		if err := os.WriteFile(dbPath+"-wal", bytes.Repeat([]byte("b"), 128), 0o600); err != nil {
			t.Fatalf("write wal: %v", err)
		}
		origMax := signalSnapshotMaxBytes
		origAvail := tempDirAvailableBytesFn
		t.Cleanup(func() {
			signalSnapshotMaxBytes = origMax
			tempDirAvailableBytesFn = origAvail
		})
		signalSnapshotMaxBytes = 0
		t.Setenv("OPENMESSAGES_SIGNAL_MAX_SNAPSHOT_BYTES", "")
		tempDirAvailableBytesFn = func(string) (uint64, bool, error) {
			return 100, true, nil
		}

		snapTempRoot := t.TempDir()
		setTestTempRoot(t, snapTempRoot)
		if _, _, err := snapshotSQLiteFiles(context.Background(), dbPath); err == nil || !strings.Contains(err.Error(), "available temp space") {
			t.Fatalf("expected available temp space error, got %v", err)
		}
		if count, err := countSignalSnapshotTempDirs(snapTempRoot); err != nil {
			t.Fatal(err)
		} else if count != 0 {
			t.Fatalf("expected no temp dirs when disk space insufficient, found %d", count)
		}
	})

	t.Run("stops copy mid-stream when volume free space drops below reserve", func(t *testing.T) {
		dir := t.TempDir()
		dbPath := filepath.Join(dir, "db.sqlite")
		// Fixture exceeds copyFileChecked's 128 KiB buffer so at least one chunk
		// is written before the mid-copy free-space check triggers.
		if err := os.WriteFile(dbPath, bytes.Repeat([]byte("a"), 256<<10), 0o600); err != nil {
			t.Fatalf("write db: %v", err)
		}
		origMax := signalSnapshotMaxBytes
		origAvail := tempDirAvailableBytesFn
		t.Cleanup(func() {
			signalSnapshotMaxBytes = origMax
			tempDirAvailableBytesFn = origAvail
		})
		signalSnapshotMaxBytes = 0
		t.Setenv("OPENMESSAGES_SIGNAL_MAX_SNAPSHOT_BYTES", "")

		var calls atomic.Int32
		tempDirAvailableBytesFn = func(string) (uint64, bool, error) {
			switch calls.Add(1) {
			case 1, 2:
				// Preflight and first 128 KiB chunk see enough space.
				return 4 << 20, true, nil
			default:
				// Simulate another writer consuming space below the 1 MiB reserve floor
				// before the second 128 KiB chunk is written.
				return 512 << 10, true, nil
			}
		}

		snapTempRoot := t.TempDir()
		setTestTempRoot(t, snapTempRoot)
		if _, _, err := snapshotSQLiteFiles(context.Background(), dbPath); err == nil || !strings.Contains(err.Error(), "reserve") {
			t.Fatalf("expected free-space reserve error mid-copy, got %v", err)
		}
		if got := calls.Load(); got != 3 {
			t.Fatalf("expected preflight + 2 per-write space checks (3 calls), got %d", got)
		}
		if count, err := countSignalSnapshotTempDirs(snapTempRoot); err != nil {
			t.Fatal(err)
		} else if count != 0 {
			t.Fatalf("expected partial snapshot dir removed on mid-copy reserve stop, found %d", count)
		}
	})

	t.Run("enforces temp free-space preflight and mid-copy reserve even with explicit byte cap", func(t *testing.T) {
		dir := t.TempDir()
		dbPath := filepath.Join(dir, "db.sqlite")
		if err := os.WriteFile(dbPath, bytes.Repeat([]byte("a"), 256<<10), 0o600); err != nil {
			t.Fatalf("write db: %v", err)
		}
		origMax := signalSnapshotMaxBytes
		origAvail := tempDirAvailableBytesFn
		t.Cleanup(func() {
			signalSnapshotMaxBytes = origMax
			tempDirAvailableBytesFn = origAvail
		})
		signalSnapshotMaxBytes = 0
		t.Setenv("OPENMESSAGES_SIGNAL_MAX_SNAPSHOT_BYTES", "1048576")

		snapTempRoot := t.TempDir()
		setTestTempRoot(t, snapTempRoot)

		// Preflight must still reject when temp free space is below the 1 MiB reserve floor.
		tempDirAvailableBytesFn = func(string) (uint64, bool, error) {
			return 768 << 10, true, nil
		}
		if _, _, err := snapshotSQLiteFiles(context.Background(), dbPath); err == nil || !strings.Contains(err.Error(), "available temp space") {
			t.Fatalf("expected available temp space error with explicit cap, got %v", err)
		}

		// Live guard must still re-read before every write and stop mid-copy when free space drops below reserve under the cap.
		var calls atomic.Int32
		tempDirAvailableBytesFn = func(string) (uint64, bool, error) {
			switch calls.Add(1) {
			case 1, 2:
				return 4 << 20, true, nil
			default:
				return 512 << 10, true, nil
			}
		}
		if _, _, err := snapshotSQLiteFiles(context.Background(), dbPath); err == nil || !strings.Contains(err.Error(), "reserve") {
			t.Fatalf("expected mid-copy reserve error with explicit cap, got %v", err)
		}
		if got := calls.Load(); got != 3 {
			t.Fatalf("expected preflight + 2 per-write space checks (3 calls), got %d", got)
		}
	})

	t.Run("stops copyFile immediately when bytes exceed budget", func(t *testing.T) {
		dir := t.TempDir()
		src := filepath.Join(dir, "db.sqlite")
		dst := filepath.Join(dir, "copy.sqlite")
		if err := os.WriteFile(src, bytes.Repeat([]byte("z"), 256), 0o600); err != nil {
			t.Fatalf("write src: %v", err)
		}
		if _, err := copyFile(context.Background(), src, dst, 64); !errors.Is(err, errSnapshotByteBudgetExceeded) {
			t.Fatalf("expected errSnapshotByteBudgetExceeded, got %v", err)
		}
		if _, err := os.Stat(dst); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected over-budget dst to be removed, stat err=%v", err)
		}
	})

	t.Run("captures uncheckpointed frames from a real live WAL database", func(t *testing.T) {
		dir := t.TempDir()
		dbPath := filepath.Join(dir, "db.sqlite")
		writer, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatalf("sql.Open writer: %v", err)
		}
		defer writer.Close()

		for _, stmt := range []string{
			`PRAGMA journal_mode = WAL;`,
			`PRAGMA wal_autocheckpoint = 0;`,
			`CREATE TABLE items (id TEXT PRIMARY KEY, val TEXT);`,
			`INSERT INTO items VALUES ('base', 'one');`,
		} {
			if _, err := writer.Exec(stmt); err != nil {
				t.Fatalf("writer exec %q: %v", stmt, err)
			}
		}
		// Force base row into main DB file, then write WAL-only uncommitted/uncheckpointed frame.
		if _, err := writer.Exec(`PRAGMA wal_checkpoint(TRUNCATE);`); err != nil {
			t.Fatalf("checkpoint base: %v", err)
		}
		if _, err := writer.Exec(`INSERT INTO items VALUES ('wal_only', 'two');`); err != nil {
			t.Fatalf("insert wal row: %v", err)
		}

		walInfo, err := os.Stat(dbPath + "-wal")
		if err != nil || walInfo.Size() == 0 {
			t.Fatalf("expected non-empty live -wal before snapshot, err=%v info=%v", err, walInfo)
		}

		snapPath, cleanup, err := snapshotSQLiteFiles(context.Background(), dbPath)
		if err != nil {
			t.Fatalf("snapshotSQLiteFiles(real WAL): %v", err)
		}
		defer cleanup()

		snapReader, err := sql.Open("sqlite", snapPath)
		if err != nil {
			t.Fatalf("sql.Open snapshot: %v", err)
		}
		defer snapReader.Close()

		var count int
		if err := snapReader.QueryRow(`SELECT COUNT(*) FROM items`).Scan(&count); err != nil {
			t.Fatalf("query snapshot count: %v", err)
		}
		if count != 2 {
			t.Fatalf("snapshot row count = %d, want 2 (including uncheckpointed WAL row)", count)
		}
		var walVal string
		if err := snapReader.QueryRow(`SELECT val FROM items WHERE id = 'wal_only'`).Scan(&walVal); err != nil || walVal != "two" {
			t.Fatalf("snapshot wal_only row = (%q, %v), want \"two\"", walVal, err)
		}
	})

	t.Run("accepts append-only WAL growth under the same header on a busy database", func(t *testing.T) {
		dir := t.TempDir()
		dbPath := filepath.Join(dir, "db.sqlite")
		writer, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatalf("sql.Open writer: %v", err)
		}
		defer writer.Close()

		for _, stmt := range []string{
			`PRAGMA journal_mode = WAL;`,
			`PRAGMA wal_autocheckpoint = 0;`,
			`CREATE TABLE items (id TEXT PRIMARY KEY, val TEXT);`,
			`INSERT INTO items VALUES ('base', 'one');`,
			`PRAGMA wal_checkpoint(TRUNCATE);`,
			`INSERT INTO items VALUES ('wal_one', 'two');`,
		} {
			if _, err := writer.Exec(stmt); err != nil {
				t.Fatalf("writer exec %q: %v", stmt, err)
			}
		}

		origDelay := snapshotRetryDelayFn
		origHook := snapshotRetryHook
		t.Cleanup(func() {
			snapshotRetryDelayFn = origDelay
			snapshotRetryHook = origHook
		})
		snapshotRetryDelayFn = func(int) time.Duration { return 5 * time.Millisecond }
		attempts := 0
		snapshotRetryHook = func(attempt int) {
			attempts = attempt + 1
			// Commit a new row while the snapshot copy has already completed,
			// simulating continuous WAL appends during a slow snapshot.
			if _, execErr := writer.Exec(`INSERT OR REPLACE INTO items VALUES ('wal_two', 'three');`); execErr != nil {
				t.Fatalf("append WAL row during hook: %v", execErr)
			}
		}

		snapPath, returnedMetas, cleanup, err := snapshotSQLiteFilesWithMeta(context.Background(), dbPath)
		if err != nil {
			t.Fatalf("snapshotSQLiteFilesWithMeta(busy WAL): %v", err)
		}
		defer cleanup()
		if attempts != 1 {
			t.Fatalf("expected busy append-only WAL snapshot to succeed in 1 attempt, got %d", attempts)
		}

		curMetas, err := statSnapshotSet(dbPath)
		if err != nil {
			t.Fatalf("statSnapshotSet after busy WAL: %v", err)
		}
		if returnedMetas[1] == curMetas[1] {
			t.Fatalf("expected returned WAL meta to stay behind post-copy WAL growth so SkipUnchanged re-syncs trailing commits")
		}

		snapReader, err := sql.Open("sqlite", snapPath)
		if err != nil {
			t.Fatalf("sql.Open snapshot: %v", err)
		}
		defer snapReader.Close()

		var walOne string
		if err := snapReader.QueryRow(`SELECT val FROM items WHERE id = 'wal_one'`).Scan(&walOne); err != nil || walOne != "two" {
			t.Fatalf("snapshot wal_one = (%q, %v), want two", walOne, err)
		}
	})

	t.Run("ignores partial trailing WAL frame in snapshot", func(t *testing.T) {
		dir := t.TempDir()
		dbPath := filepath.Join(dir, "db.sqlite")
		writer, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatalf("sql.Open writer: %v", err)
		}
		defer writer.Close()

		for _, stmt := range []string{
			`PRAGMA journal_mode = WAL;`,
			`PRAGMA wal_autocheckpoint = 0;`,
			`CREATE TABLE items (id TEXT PRIMARY KEY, val TEXT);`,
			`INSERT INTO items VALUES ('base', 'one');`,
			`PRAGMA wal_checkpoint(TRUNCATE);`,
			`INSERT INTO items VALUES ('wal_committed', 'two');`,
		} {
			if _, err := writer.Exec(stmt); err != nil {
				t.Fatalf("writer exec %q: %v", stmt, err)
			}
		}

		// Append half a WAL frame after the committed frame to simulate copying mid-append.
		f, err := os.OpenFile(dbPath+"-wal", os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			t.Fatalf("open wal for trailing partial bytes: %v", err)
		}
		if _, err := f.Write(bytes.Repeat([]byte{0x5a}, 128)); err != nil {
			_ = f.Close()
			t.Fatalf("append partial frame bytes: %v", err)
		}
		if err := f.Close(); err != nil {
			t.Fatalf("close wal: %v", err)
		}

		snapPath, cleanup, err := snapshotSQLiteFiles(context.Background(), dbPath)
		if err != nil {
			t.Fatalf("snapshotSQLiteFiles(partial WAL frame): %v", err)
		}
		defer cleanup()

		snapReader, err := sql.Open("sqlite", snapPath)
		if err != nil {
			t.Fatalf("sql.Open snapshot: %v", err)
		}
		defer snapReader.Close()

		var val string
		if err := snapReader.QueryRow(`SELECT val FROM items WHERE id = 'wal_committed'`).Scan(&val); err != nil || val != "two" {
			t.Fatalf("snapshot wal_committed = (%q, %v), want two", val, err)
		}
	})

	t.Run("retries when WAL header resets even if WAL grows", func(t *testing.T) {
		dir := t.TempDir()
		dbPath := filepath.Join(dir, "db.sqlite")
		if err := os.WriteFile(dbPath, []byte("main-db"), 0o600); err != nil {
			t.Fatalf("write db: %v", err)
		}
		walHeader1 := bytes.Repeat([]byte("A"), 64)
		walHeader2 := bytes.Repeat([]byte("B"), 128)
		if err := os.WriteFile(dbPath+"-wal", walHeader1, 0o600); err != nil {
			t.Fatalf("write wal: %v", err)
		}

		origDelay := snapshotRetryDelayFn
		origHook := snapshotRetryHook
		t.Cleanup(func() {
			snapshotRetryDelayFn = origDelay
			snapshotRetryHook = origHook
		})
		snapshotRetryDelayFn = func(int) time.Duration { return 5 * time.Millisecond }
		attempts := 0
		snapshotRetryHook = func(attempt int) {
			attempts = attempt + 1
			if attempt == 0 {
				_ = os.WriteFile(dbPath+"-wal", walHeader2, 0o600)
			}
		}

		snapPath, cleanup, err := snapshotSQLiteFiles(context.Background(), dbPath)
		if err != nil {
			t.Fatalf("snapshotSQLiteFiles(WAL header reset): %v", err)
		}
		defer cleanup()
		if attempts != 2 {
			t.Fatalf("expected 2 attempts when WAL header reset, got %d", attempts)
		}
		gotWAL, err := os.ReadFile(snapPath + "-wal")
		if err != nil {
			t.Fatalf("read snap wal: %v", err)
		}
		if !bytes.Equal(gotWAL, walHeader2) {
			t.Fatalf("expected snapshot WAL after reset, got %d bytes", len(gotWAL))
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
			if err := verifySignalDesktopIdentity(&signalDesktopExport{SelfNumber: num}, "+15550001111", true); err != nil {
				t.Fatalf("unexpected error for %q: %v", num, err)
			}
		}
	})

	t.Run("normalizes uuid_id device suffix against bare conversation serviceId", func(t *testing.T) {
		exported := &signalDesktopExport{
			SelfServiceID: "cdebb474-9b7a-4cb5-8bbc-b0ce740a513a.2",
			Conversations: []signalDesktopConversationRow{{
				ID: "self", Type: "private", ServiceID: "cdebb474-9b7a-4cb5-8bbc-b0ce740a513a", E164: "+15550001111",
			}},
		}
		if err := verifySignalDesktopIdentity(exported, "+15550001111", true); err != nil {
			t.Fatalf("expected normalized ACI.deviceId to match conversation serviceId: %v", err)
		}
	})

	t.Run("rejects mismatched E164 or service ID conversation", func(t *testing.T) {
		err := verifySignalDesktopIdentity(&signalDesktopExport{SelfNumber: "+15559990000"}, "+15550001111", true)
		if !errors.Is(err, errSignalProfileAccountMismatch) {
			t.Fatalf("expected errSignalProfileAccountMismatch, got %v", err)
		}

		err = verifySignalDesktopIdentity(&signalDesktopExport{
			SelfServiceID: "uuid-other.1",
			Conversations: []signalDesktopConversationRow{{
				ID: "self", Type: "private", ServiceID: "uuid-other", E164: "+15559990000",
			}},
		}, "+15550001111", true)
		if !errors.Is(err, errSignalProfileAccountMismatch) {
			t.Fatalf("expected uuid->e164 mismatch error, got %v", err)
		}
	})

	t.Run("fails closed during automatic import when profile identity cannot be verified", func(t *testing.T) {
		for _, tc := range []signalDesktopExport{
			{},
			{SelfServiceID: "unresolvable-aci.1"},
		} {
			err := verifySignalDesktopIdentity(&tc, "+15550001111", true)
			if !errors.Is(err, errSignalProfileAccountMismatch) {
				t.Fatalf("expected fail-closed errSignalProfileAccountMismatch for %+v, got %v", tc, err)
			}
		}
		// Explicit target allows legacy fixtures without items metadata.
		if err := verifySignalDesktopIdentity(&signalDesktopExport{}, "+15550001111", false); err != nil {
			t.Fatalf("unexpected error for explicit target empty metadata: %v", err)
		}
	})
}

func TestExportDesktopArchiveAlwaysUsesSnapshot(t *testing.T) {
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
	if err := os.WriteFile(dbPath+"-wal", []byte("wal-bytes"), 0o600); err != nil {
		t.Fatalf("write wal: %v", err)
	}
	if err := os.WriteFile(dbPath+"-shm", []byte("shm-bytes"), 0o600); err != nil {
		t.Fatalf("write shm: %v", err)
	}
	okJSON, _ := json.Marshal(signalDesktopExport{SelfNumber: "+15550001111"})
	s := &SignalDesktop{MyAddress: "+15550001111"}

	if signalDesktopSnapshotTimeout <= signalDesktopHelperTimeout {
		t.Fatalf("expected snapshot timeout %v > helper timeout %v", signalDesktopSnapshotTimeout, signalDesktopHelperTimeout)
	}
	wantOrig := make(map[string][]byte, 3)
	for _, suffix := range []string{"", "-wal", "-shm"} {
		data, err := os.ReadFile(dbPath + suffix)
		if err != nil {
			t.Fatalf("read original %s: %v", dbPath+suffix, err)
		}
		wantOrig[suffix] = data
	}

	var seenPaths []string
	var snapDir string
	runSignalDesktopHelper = func(ctx context.Context, _, _, _ string, args ...string) ([]byte, error) {
		deadline, ok := ctx.Deadline()
		if !ok {
			t.Fatal("expected helper ctx to have a deadline")
		}
		remaining := time.Until(deadline)
		if remaining <= signalDesktopHelperTimeout-5*time.Second || remaining > signalDesktopHelperTimeout {
			t.Fatalf("helper ctx remaining deadline = %v, want (~%v)", remaining, signalDesktopHelperTimeout)
		}
		seenPaths = append(seenPaths, args[0])
		snapDir = filepath.Dir(args[0])
		if _, err := os.Stat(args[0] + "-wal"); err != nil {
			t.Fatalf("expected snapshot -wal alongside snap db: %v", err)
		}
		if _, err := os.Stat(args[0] + "-shm"); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected snapshot to omit -shm, stat err=%v", err)
		}
		// Mutate snapshot files in place to prove live source files are not hard-linked.
		if err := os.WriteFile(args[0], []byte("mutated-snapshot"), 0o600); err != nil {
			t.Fatalf("mutate snapshot db: %v", err)
		}
		if err := os.WriteFile(args[0]+"-wal", []byte("mutated-snapshot-wal"), 0o600); err != nil {
			t.Fatalf("mutate snapshot -wal: %v", err)
		}
		return okJSON, nil
	}
	if _, err := s.exportDesktopArchive(dir, dbPath, 0); err != nil {
		t.Fatalf("exportDesktopArchive: %v", err)
	}
	if len(seenPaths) != 1 || seenPaths[0] == dbPath || snapDir == dir {
		t.Fatalf("expected single snapshot read distinct from live %q, got %v", dbPath, seenPaths)
	}
	if _, err := os.Stat(snapDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected snapshot temp dir %q to be cleaned up, err=%v", snapDir, err)
	}
	for _, suffix := range []string{"", "-wal", "-shm"} {
		got, err := os.ReadFile(dbPath + suffix)
		if err != nil {
			t.Fatalf("expected live source file %s to remain untouched: %v", dbPath+suffix, err)
		}
		if !bytes.Equal(got, wantOrig[suffix]) {
			t.Fatalf("live source file %s mutated: got %q, want %q", dbPath+suffix, got, wantOrig[suffix])
		}
	}

	runSignalDesktopHelper = func(_ context.Context, _, _, _ string, _ ...string) ([]byte, error) {
		return []byte("SENSITIVE_STDOUT_BODY"), &exec.ExitError{Stderr: []byte("SqliteError: file is not a database")}
	}
	_, err := s.exportDesktopArchive(dir, dbPath, 0)
	if err == nil || strings.Contains(err.Error(), "SENSITIVE_STDOUT_BODY") || !strings.Contains(err.Error(), "file is not a database") {
		t.Fatalf("expected helper stderr without stdout leak, got %v", err)
	}
}

func TestImportFromDBMultiProfileMatchingAndMismatch(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("profile discovery test covers linux/darwin paths")
	}

	home := t.TempDir()
	setTestHomeDir(t, home)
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
	betaDB := filepath.Join(betaDir, "sql", "db.sqlite")
	stableDB := filepath.Join(stableDir, "sql", "db.sqlite")
	betaCfg := filepath.Join(betaDir, "config.json")
	stableCfg := filepath.Join(stableDir, "config.json")

	if err := os.MkdirAll(filepath.Dir(betaDB), 0o700); err != nil {
		t.Fatalf("mkdir %s: %v", betaDir, err)
	}
	if err := os.MkdirAll(filepath.Dir(stableDB), 0o700); err != nil {
		t.Fatalf("mkdir %s: %v", stableDir, err)
	}
	if err := os.WriteFile(betaDB, []byte("db-beta"), 0o600); err != nil {
		t.Fatalf("write db %s: %v", betaDB, err)
	}
	if err := os.WriteFile(stableDB, []byte("db-stable"), 0o600); err != nil {
		t.Fatalf("write db %s: %v", stableDB, err)
	}
	older := time.Now().Add(-2 * time.Hour)
	newer := time.Now().Add(-5 * time.Minute)
	_ = os.Chtimes(stableDB, older, older)
	_ = os.Chtimes(betaDB, newer, newer)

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

	defaultSQLKeyFn := func(cfgPath string) (string, error) {
		switch filepath.Clean(cfgPath) {
		case betaCfg:
			return "beta-key", nil
		case stableCfg:
			return "stable-key", nil
		default:
			return "", errors.New("unexpected config path: " + cfgPath)
		}
	}

	signalDesktopNodePathFn = func() (string, error) { return "/usr/bin/node", nil }
	signalDesktopAddonPathFn = func() (string, error) { return "/tmp/addon.node", nil }
	signalDesktopSQLKeyFn = defaultSQLKeyFn
	writeSignalDesktopHelperFn = func() (string, func(), error) { return "/tmp/helper.cjs", func() {}, nil }

	runSignalDesktopHelper = func(_ context.Context, _, _, sqlKey string, args ...string) ([]byte, error) {
		if args[0] == betaDB || args[0] == stableDB {
			t.Fatalf("expected helper to receive snapshot path, got live %q", args[0])
		}
		rawDB, err := os.ReadFile(args[0])
		if err != nil {
			t.Fatalf("read snapshot %q: %v", args[0], err)
		}
		switch {
		case sqlKey == "beta-key" && string(rawDB) == "db-beta":
			return json.Marshal(signalDesktopExport{
				SelfNumber: "+15559990000",
				Conversations: []signalDesktopConversationRow{{
					ID: "c-beta", Type: "private", ProfileFullName: "Wrong Account", E164: "+15558881111", ActiveAt: 1000,
				}},
			})
		case sqlKey == "stable-key" && string(rawDB) == "db-stable":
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
			return nil, errors.New("unexpected snapshot content/key")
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

	// If newer profile fails export (e.g. missing Beta Keychain secret/config), continue to older matching profile
	// and cache both profiles' fingerprints so idle polls skip copying Stable until Beta or Stable changes.
	signalDesktopSQLKeyFn = func(cfgPath string) (string, error) {
		if filepath.Clean(cfgPath) == betaCfg {
			return "", errors.New("missing Beta keychain entry")
		}
		return defaultSQLKeyFn(cfgPath)
	}
	cachedFallback := &SignalDesktop{MyName: "Me", MyAddress: "+15550001111", SinceMS: -1, SkipUnchanged: true}
	var stableHelperCalls atomic.Int32
	origTestHelper := runSignalDesktopHelper
	runSignalDesktopHelper = func(ctx context.Context, helperPath, nodePath, sqlKey string, args ...string) ([]byte, error) {
		stableHelperCalls.Add(1)
		return origTestHelper(ctx, helperPath, nodePath, sqlKey, args...)
	}
	resFallback, err := cachedFallback.ImportFromDB(store)
	if err != nil {
		t.Fatalf("expected fallback past Beta export error, got %v", err)
	}
	if resFallback == nil {
		t.Fatal("expected non-nil ImportResult after fallback")
	}
	if stableHelperCalls.Load() != 1 {
		t.Fatalf("expected 1 helper call on initial fallback, got %d", stableHelperCalls.Load())
	}
	if _, err := cachedFallback.ImportFromDB(store); err != nil {
		t.Fatalf("cached repeat after Beta fallback failed: %v", err)
	}
	if stableHelperCalls.Load() != 1 {
		t.Fatalf("expected idle poll after Beta key failure to skip copying Stable, got %d helper calls", stableHelperCalls.Load())
	}
	// Updating Beta's config.json invalidates the cached fingerprint and retries Beta.
	if err := os.WriteFile(betaCfg, []byte(`{"encryptedKey":"updated"}`), 0o600); err != nil {
		t.Fatalf("write beta config.json: %v", err)
	}
	signalDesktopSQLKeyFn = defaultSQLKeyFn
	if _, err := cachedFallback.ImportFromDB(store); err != nil {
		t.Fatalf("import after Beta config change failed: %v", err)
	}
	if stableHelperCalls.Load() <= 1 {
		t.Fatalf("expected Beta config.json change to invalidate cache and re-probe, got %d helper calls", stableHelperCalls.Load())
	}
	runSignalDesktopHelper = origTestHelper

	// Newer unverified profile (missing number_id and unresolvable uuid_id) must be rejected fail-closed.
	signalDesktopSQLKeyFn = defaultSQLKeyFn
	runSignalDesktopHelper = func(_ context.Context, _, _, sqlKey string, args ...string) ([]byte, error) {
		rawDB, _ := os.ReadFile(args[0])
		if sqlKey == "beta-key" && string(rawDB) == "db-beta" {
			return json.Marshal(signalDesktopExport{
				SelfServiceID: "unresolvable-beta-aci.1",
				Conversations: []signalDesktopConversationRow{{
					ID: "c-beta-unverified", Type: "private", ProfileFullName: "Secret Stranger", E164: "+15553334444", ActiveAt: 5000,
				}},
			})
		}
		return nil, errors.New("stable unavailable")
	}
	if _, err := imp.ImportFromDB(store); err == nil {
		t.Fatal("expected automatic import to fail closed when newest profile lacks positive verification and stable fails")
	}
	if convo, err := store.GetConversation("signal:+15553334444"); err == nil && convo != nil {
		t.Fatalf("unexpected unverified profile imported into store: %+v", convo)
	}

	// Address-less manual import (MyAddress == "") keeps Stable default even when Beta is newer.
	var selectedKeys []string
	var selectedContents []string
	runSignalDesktopHelper = func(_ context.Context, _, _, sqlKey string, args ...string) ([]byte, error) {
		if args[0] == betaDB || args[0] == stableDB {
			t.Fatalf("expected snapshot path, got live %q", args[0])
		}
		rawDB, err := os.ReadFile(args[0])
		if err != nil {
			t.Fatalf("read snapshot %q: %v", args[0], err)
		}
		selectedKeys = append(selectedKeys, sqlKey)
		selectedContents = append(selectedContents, string(rawDB))
		return json.Marshal(signalDesktopExport{
			SelfNumber: "+15550001111",
			Conversations: []signalDesktopConversationRow{{
				ID: "c-manual-stable", Type: "private", ProfileFullName: "Manual Stable", E164: "+15552223333", ActiveAt: 6000,
			}},
		})
	}
	manualImp := &SignalDesktop{MyName: "Me", SinceMS: -1}
	if _, err := manualImp.ImportFromDB(store); err != nil {
		t.Fatalf("address-less ImportFromDB with both Signal and Signal Beta failed: %v", err)
	}
	if !slices.Equal(selectedKeys, []string{"stable-key"}) || !slices.Equal(selectedContents, []string{"db-stable"}) {
		t.Fatalf("expected address-less manual import to read only Stable snapshot, keys=%v contents=%v", selectedKeys, selectedContents)
	}

	// Address-less manual import must return the Stable error instead of falling through to Signal Beta.
	var stableCalls, betaCalls int
	runSignalDesktopHelper = func(_ context.Context, _, _, sqlKey string, args ...string) ([]byte, error) {
		rawDB, _ := os.ReadFile(args[0])
		switch {
		case sqlKey == "stable-key" && string(rawDB) == "db-stable":
			stableCalls++
			return nil, errors.New("stable export failed")
		case sqlKey == "beta-key" && string(rawDB) == "db-beta":
			betaCalls++
			t.Fatalf("unexpected fallback to Beta snapshot during address-less import")
		default:
			t.Fatalf("unexpected key=%q content=%q", sqlKey, string(rawDB))
		}
		return nil, errors.New("unexpected")
	}
	if _, err := (&SignalDesktop{MyName: "Me", SinceMS: -1}).ImportFromDB(store); err == nil || !strings.Contains(err.Error(), "stable export failed") {
		t.Fatalf("expected Stable export error without Beta fallback, got %v", err)
	}
	if stableCalls != 1 || betaCalls != 0 {
		t.Fatalf("expected stableCalls=1 betaCalls=0, got stable=%d beta=%d", stableCalls, betaCalls)
	}

	// Manual import (Incremental=false, SinceMS=0) scans full history (sinceArg="0") even after received
	// Signal messages exist, while Incremental=true applies the 5-minute lookback cutoff.
	latestTS := int64(1_700_000_500_000)
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: "signal:+15552223333", Name: "Manual Stable", SourcePlatform: "signal",
		LastMessageTS: latestTS, Participants: "[]",
	}); err != nil {
		t.Fatalf("UpsertConversation: %v", err)
	}
	if err := store.UpsertMessage(&db.Message{
		MessageID: "signal:live-latest", ConversationID: "signal:+15552223333",
		SenderName: "Manual Stable", SenderNumber: "+15552223333", Body: "live rx",
		TimestampMS: latestTS, Status: "received", SourcePlatform: "signal", SourceID: "live-latest",
	}); err != nil {
		t.Fatalf("UpsertMessage: %v", err)
	}

	var seenSinceArgs []string
	runSignalDesktopHelper = func(_ context.Context, _, _, _ string, args ...string) ([]byte, error) {
		seenSinceArgs = append(seenSinceArgs, args[3])
		return json.Marshal(signalDesktopExport{SelfNumber: "+15550001111"})
	}
	if _, err := (&SignalDesktop{SupportDir: stableDir, MyName: "Me"}).ImportFromDB(store); err != nil {
		t.Fatalf("manual default full ImportFromDB: %v", err)
	}
	if _, err := (&SignalDesktop{MyName: "Me"}).ImportFromDB(store); err != nil {
		t.Fatalf("address-less manual default full ImportFromDB: %v", err)
	}
	incImp := &SignalDesktop{MyName: "Me", MyAddress: "+15550001111", Incremental: true}
	if _, err := incImp.ImportFromDB(store); err != nil {
		t.Fatalf("first incremental polling ImportFromDB: %v", err)
	}
	if _, err := incImp.ImportFromDB(store); err != nil {
		t.Fatalf("second incremental polling ImportFromDB: %v", err)
	}
	wantLookback := "1700000200000"
	if !slices.Equal(seenSinceArgs, []string{"0", "0", "0", wantLookback}) {
		t.Fatalf("seen since args = %v, want [0 0 0 %s]", seenSinceArgs, wantLookback)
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

func TestSignalDesktopSkipUnchangedCachesAndInvalidates(t *testing.T) {
	supportDir := t.TempDir()
	dbPath := filepath.Join(supportDir, "sql", "db.sqlite")
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		t.Fatalf("mkdir sql: %v", err)
	}
	if err := os.WriteFile(dbPath, []byte("db-v1"), 0o600); err != nil {
		t.Fatalf("write db: %v", err)
	}
	if err := os.WriteFile(dbPath+"-wal", []byte("wal-v1"), 0o600); err != nil {
		t.Fatalf("write wal: %v", err)
	}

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
	signalDesktopSQLKeyFn = func(string) (string, error) { return "test-key", nil }
	writeSignalDesktopHelperFn = func() (string, func(), error) { return "/tmp/helper.cjs", func() {}, nil }

	helperCalls := 0
	selfNum := "+15550001111"
	var failNext bool
	runSignalDesktopHelper = func(_ context.Context, _, _, _ string, args ...string) ([]byte, error) {
		helperCalls++
		if failNext {
			return nil, errors.New("transient helper error")
		}
		return json.Marshal(signalDesktopExport{
			SelfNumber: selfNum,
			Conversations: []signalDesktopConversationRow{{
				ID: "c1", Type: "private", ProfileFullName: "Alice", E164: "+15551234567", ActiveAt: 2000,
			}},
			Messages: []signalDesktopMessageRow{{
				ID: "m1", ConversationID: "c1", Type: "incoming", Body: "hi", SentAt: 2000, ReceivedAt: 2000, Source: "+15551234567",
			}},
		})
	}

	store1, err := db.New(filepath.Join(t.TempDir(), "messages1.db"))
	if err != nil {
		t.Fatalf("db.New store1: %v", err)
	}
	defer store1.Close()

	store2, err := db.New(filepath.Join(t.TempDir(), "messages2.db"))
	if err != nil {
		t.Fatalf("db.New store2: %v", err)
	}
	defer store2.Close()

	imp := &SignalDesktop{
		SupportDir:    supportDir,
		MyName:        "Me",
		MyAddress:     selfNum,
		Incremental:   true,
		SkipUnchanged: true,
	}

	// 1. Initial import runs helper.
	res, err := imp.ImportFromDB(store1)
	if err != nil || helperCalls != 1 || res.MessagesImported != 1 {
		t.Fatalf("first import: res=%+v calls=%d err=%v", res, helperCalls, err)
	}

	// 2. Unchanged idle tick skips snapshot & helper.
	res, err = imp.ImportFromDB(store1)
	if err != nil || helperCalls != 1 || res.MessagesImported != 0 {
		t.Fatalf("idle repeat: res=%+v calls=%d err=%v", res, helperCalls, err)
	}

	// 3. Mutating WAL invalidates cache and runs helper.
	if err := os.WriteFile(dbPath+"-wal", []byte("wal-v2-changed"), 0o600); err != nil {
		t.Fatalf("update wal: %v", err)
	}
	if _, err := imp.ImportFromDB(store1); err != nil || helperCalls != 2 {
		t.Fatalf("after wal change: calls=%d want=2 err=%v", helperCalls, err)
	}
	if _, err := imp.ImportFromDB(store1); err != nil || helperCalls != 2 {
		t.Fatalf("repeat after wal change should skip: calls=%d want=2 err=%v", helperCalls, err)
	}

	// 4. Different store invalidates cache.
	if _, err := imp.ImportFromDB(store2); err != nil || helperCalls != 3 {
		t.Fatalf("different store: calls=%d want=3 err=%v", helperCalls, err)
	}
	if _, err := imp.ImportFromDB(store2); err != nil || helperCalls != 3 {
		t.Fatalf("repeat on store2 should skip: calls=%d want=3 err=%v", helperCalls, err)
	}

	// 5. Cutoff mode change invalidates cache.
	imp.SinceMS = -1
	if _, err := imp.ImportFromDB(store2); err != nil || helperCalls != 4 {
		t.Fatalf("cutoff change: calls=%d want=4 err=%v", helperCalls, err)
	}
	if _, err := imp.ImportFromDB(store2); err != nil || helperCalls != 4 {
		t.Fatalf("repeat after cutoff change should skip: calls=%d want=4 err=%v", helperCalls, err)
	}

	// 6. MyAddress change invalidates cache.
	selfNum = "+15550002222"
	imp.MyAddress = selfNum
	if _, err := imp.ImportFromDB(store2); err != nil || helperCalls != 5 {
		t.Fatalf("MyAddress change: calls=%d want=5 err=%v", helperCalls, err)
	}

	// 7. Helper failure after copying caches pre-copy fingerprint for 30s poll (RetryFailed=false),
	// while RetryFailed=true (30m rescan) and file changes still retry.
	errImp := &SignalDesktop{SupportDir: supportDir, MyName: "Me", Incremental: true, SkipUnchanged: true}
	failNext = true
	if _, err := errImp.ImportFromDB(store1); err == nil {
		t.Fatal("expected helper failure")
	}
	failNext = false
	if _, err := errImp.ImportFromDB(store1); err != nil || helperCalls != 6 {
		t.Fatalf("unchanged 30s poll after helper failure should skip: calls=%d want=6 err=%v", helperCalls, err)
	}
	fullRetryImp := &SignalDesktop{SupportDir: supportDir, MyName: "Me", SinceMS: -1, SkipUnchanged: true, RetryFailed: true}
	failNext = true
	if _, err := fullRetryImp.ImportFromDB(store1); err == nil {
		t.Fatal("expected helper failure on fullRetryImp")
	}
	failNext = false
	if _, err := fullRetryImp.ImportFromDB(store1); err != nil || helperCalls != 8 {
		t.Fatalf("RetryFailed=true should retry after helper failure: calls=%d want=8 err=%v", helperCalls, err)
	}
	if err := os.WriteFile(dbPath+"-wal", []byte("wal-v3-after-fail"), 0o600); err != nil {
		t.Fatalf("update wal: %v", err)
	}
	if _, err := errImp.ImportFromDB(store1); err != nil || helperCalls != 9 {
		t.Fatalf("retry after wal change: calls=%d want=9 err=%v", helperCalls, err)
	}
	if _, err := errImp.ImportFromDB(store1); err != nil || helperCalls != 9 {
		t.Fatalf("repeat after recovered import should skip: calls=%d want=9 err=%v", helperCalls, err)
	}

	// 8. SkipUnchanged=false always runs helper.
	manual := &SignalDesktop{SupportDir: supportDir, MyName: "Me", Incremental: true, SkipUnchanged: false}
	if _, err := manual.ImportFromDB(store1); err != nil || helperCalls != 10 {
		t.Fatalf("manual 1st run: calls=%d want=10 err=%v", helperCalls, err)
	}
	if _, err := manual.ImportFromDB(store1); err != nil || helperCalls != 11 {
		t.Fatalf("manual 2nd run: calls=%d want=11 err=%v", helperCalls, err)
	}
}

func TestSignalDesktopSkipUnchangedRerunsWhenMissingAttachmentAppears(t *testing.T) {
	supportDir := t.TempDir()
	dbPath := filepath.Join(supportDir, "sql", "db.sqlite")
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		t.Fatalf("mkdir sql: %v", err)
	}
	if err := os.WriteFile(dbPath, []byte("db-v1"), 0o600); err != nil {
		t.Fatalf("write db: %v", err)
	}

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
	signalDesktopSQLKeyFn = func(string) (string, error) { return "test-key", nil }
	writeSignalDesktopHelperFn = func() (string, func(), error) { return "/tmp/helper.cjs", func() {}, nil }

	helperCalls := 0
	runSignalDesktopHelper = func(_ context.Context, _, _, _ string, _ ...string) ([]byte, error) {
		helperCalls++
		return json.Marshal(signalDesktopExport{
			SelfNumber: "+15550001111",
			Conversations: []signalDesktopConversationRow{{
				ID: "c1", Type: "private", ProfileFullName: "Alice", E164: "+15551234567", ActiveAt: 2000,
			}},
			Messages: []signalDesktopMessageRow{{
				ID:             "m-attach",
				ConversationID: "c1",
				Type:           "incoming",
				SentAt:         2000,
				ReceivedAt:     2000,
				Source:         "+15551234567",
				ContentType:    "image/png",
				AttachmentPath: "ab/late.png",
			}},
		})
	}

	store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatalf("db.New: %v", err)
	}
	defer store.Close()

	imp := &SignalDesktop{
		SupportDir:    supportDir,
		MyName:        "Me",
		MyAddress:     "+15550001111",
		SinceMS:       -1,
		SkipUnchanged: true,
	}

	// 1. sql/ landed before attachments.noindex/: message imports without MediaID.
	if _, err := imp.ImportFromDB(store); err != nil || helperCalls != 1 {
		t.Fatalf("initial import: calls=%d err=%v", helperCalls, err)
	}
	msgID, _ := signalDesktopMessageIDs("signal:+15551234567", "+15551234567", 2000, "[Photo]", false)
	gotMsg, err := store.GetMessageByID(msgID)
	if err != nil || gotMsg == nil || gotMsg.MediaID != "" {
		t.Fatalf("expected unlinked media before attachment file appears, got %+v err=%v", gotMsg, err)
	}

	// 2. While attachment is still missing, repeat skips.
	if _, err := imp.ImportFromDB(store); err != nil || helperCalls != 1 {
		t.Fatalf("expected skip while attachment still missing: calls=%d err=%v", helperCalls, err)
	}

	// 3. Attachment lands without sql/db.sqlite changing: cache invalidates and links media.
	attachFile := filepath.Join(supportDir, "attachments.noindex", "ab", "late.png")
	if err := os.MkdirAll(filepath.Dir(attachFile), 0o700); err != nil {
		t.Fatalf("mkdir attachment dir: %v", err)
	}
	if err := os.WriteFile(attachFile, []byte("png-bytes"), 0o600); err != nil {
		t.Fatalf("write late attachment: %v", err)
	}
	if _, err := imp.ImportFromDB(store); err != nil || helperCalls != 2 {
		t.Fatalf("expected rerun once missing attachment appears: calls=%d want=2 err=%v", helperCalls, err)
	}
	gotMsg, err = store.GetMessageByID(msgID)
	if err != nil || gotMsg == nil || !strings.HasPrefix(gotMsg.MediaID, "signallocal:") {
		t.Fatalf("expected linked local media after attachment appeared, got %+v err=%v", gotMsg, err)
	}

	// 4. Subsequent idle poll skips again cleanly.
	if _, err := imp.ImportFromDB(store); err != nil || helperCalls != 2 {
		t.Fatalf("expected skip after attachment linked: calls=%d want=2 err=%v", helperCalls, err)
	}
}

func TestSignalDesktopConcurrentImportsSerializeAndSweep(t *testing.T) {
	supportDir := t.TempDir()
	dbPath := filepath.Join(supportDir, "sql", "db.sqlite")
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		t.Fatalf("mkdir sql: %v", err)
	}
	if err := os.WriteFile(dbPath, []byte("db-v1"), 0o600); err != nil {
		t.Fatalf("write db: %v", err)
	}

	snapTempRoot := t.TempDir()
	setTestTempRoot(t, snapTempRoot)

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
	signalDesktopSQLKeyFn = func(string) (string, error) { return "test-key", nil }
	writeSignalDesktopHelperFn = func() (string, func(), error) { return "/tmp/helper.cjs", func() {}, nil }

	var active atomic.Int32
	var maxActive atomic.Int32
	enteredFirst := make(chan struct{})
	releaseFirst := make(chan struct{})
	var releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(func() { close(releaseFirst) })
	}
	t.Cleanup(release)
	var callNum atomic.Int32
	runSignalDesktopHelper = func(_ context.Context, _, _, _ string, _ ...string) ([]byte, error) {
		n := active.Add(1)
		for {
			cur := maxActive.Load()
			if n <= cur || maxActive.CompareAndSwap(cur, n) {
				break
			}
		}
		defer active.Add(-1)

		// Ensure at most one snapshot directory exists inside snapTempRoot at once.
		count, err := countSignalSnapshotTempDirs(snapTempRoot)
		if err != nil {
			t.Error(err)
			return nil, err
		}
		if count > 1 {
			err := fmt.Errorf("expected at most 1 snapshot temp dir at a time, found %d", count)
			t.Error(err)
			return nil, err
		}

		if callNum.Add(1) == 1 {
			close(enteredFirst)
			<-releaseFirst
		}
		return json.Marshal(signalDesktopExport{
			SelfNumber: "+15550001111",
			Conversations: []signalDesktopConversationRow{{
				ID: "c1", Type: "private", ProfileFullName: "Alice", E164: "+15551234567", ActiveAt: 2000,
			}},
		})
	}

	store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatalf("db.New: %v", err)
	}
	defer store.Close()

	incImp := &SignalDesktop{SupportDir: supportDir, MyName: "Me", MyAddress: "+15550001111", Incremental: true}
	fullImp := &SignalDesktop{SupportDir: supportDir, MyName: "Me", MyAddress: "+15550001111", SinceMS: -1}

	firstCtx, cancelFirst := context.WithCancel(context.Background())
	defer cancelFirst()

	var wg sync.WaitGroup
	errCh := make(chan error, 3)
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, err := fullImp.ImportFromDBContext(firstCtx, store)
		errCh <- err
	}()
	select {
	case <-enteredFirst:
	case err := <-errCh:
		wg.Wait()
		t.Fatalf("first ImportFromDBContext exited before entering helper: %v", err)
	case <-time.After(5 * time.Second):
		cancelFirst()
		release()
		wg.Wait()
		t.Fatal("timed out waiting for first ImportFromDBContext to enter helper")
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, err := incImp.ImportFromDBContext(context.Background(), store)
		errCh <- err
	}()

	// A third caller with a canceled context waiting on the lock unblocks promptly.
	waitCtx, cancelWait := context.WithCancel(context.Background())
	go func() {
		time.Sleep(15 * time.Millisecond)
		cancelWait()
	}()
	if _, err := (&SignalDesktop{SupportDir: supportDir}).ImportFromDBContext(waitCtx, store); !errors.Is(err, context.Canceled) {
		release()
		wg.Wait()
		t.Fatalf("expected waiting import to abort with context.Canceled, got %v", err)
	}

	release()
	wg.Wait()
	close(errCh)
	for err := range errCh {
		if err != nil {
			t.Fatalf("concurrent ImportFromDBContext failed: %v", err)
		}
	}
	if maxActive.Load() != 1 {
		t.Fatalf("max concurrent Signal Desktop imports = %d, want 1", maxActive.Load())
	}
}

func TestSweepSignalDesktopSnapshotDirs(t *testing.T) {
	tmpRoot := t.TempDir()
	origAlive := signalProcessAliveFn
	t.Cleanup(func() { signalProcessAliveFn = origAlive })
	signalProcessAliveFn = func(pid int) bool {
		return pid == 424242
	}

	mkDir := func(name string, withMarker bool) string {
		dir := filepath.Join(tmpRoot, name)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", name, err)
		}
		if withMarker {
			if err := os.WriteFile(filepath.Join(dir, signalSnapshotMarkerFile), []byte("signal-snapshot\n"), 0o600); err != nil {
				t.Fatalf("write marker %s: %v", name, err)
			}
		}
		return dir
	}

	userDataDir := mkDir("openmessage-signal-db-data", false)
	unmarkedMatchingNameDir := mkDir("openmessage-signal-db-20261210-01", false)
	legacyDir := mkDir("openmessage-signal-db-legacy", true)
	nonDigitSuffixDir := mkDir("openmessage-signal-db-999999-stale", true)
	zeroPIDDir := mkDir("openmessage-signal-db-0-12345", true)
	deadPIDDir := mkDir("openmessage-signal-db-999999-12345", true)
	liveOtherPIDDir := mkDir("openmessage-signal-db-424242-12345", true)
	activeOwnDir := mkDir(fmt.Sprintf("openmessage-signal-db-%d-12345", os.Getpid()), true)
	activeSignalSnapshotDirs.Store(activeOwnDir, struct{}{})
	t.Cleanup(func() { activeSignalSnapshotDirs.Delete(activeOwnDir) })
	unrelatedDir := mkDir("other-temp-dir", false)

	removed := sweepSignalDesktopSnapshotDirs(tmpRoot)
	if removed != 1 {
		t.Fatalf("sweepSignalDesktopSnapshotDirs removed %d dirs, want 1", removed)
	}
	if _, err := os.Stat(deadPIDDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected stale dir %s to be removed, stat err=%v", deadPIDDir, err)
	}
	for _, kept := range []string{userDataDir, unmarkedMatchingNameDir, legacyDir, nonDigitSuffixDir, zeroPIDDir, liveOtherPIDDir, activeOwnDir, unrelatedDir} {
		if _, err := os.Stat(kept); err != nil {
			t.Fatalf("expected dir %s to be preserved: %v", kept, err)
		}
	}
}

func TestSnapshotSQLiteFilesSameSizeWALAndPreCopyMeta(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "db.sqlite")
	if err := os.WriteFile(dbPath, []byte("main-db-bytes"), 0o600); err != nil {
		t.Fatalf("write db: %v", err)
	}
	walPath := dbPath + "-wal"
	walHeader := make([]byte, walHeaderBytes)
	walHeader[0], walHeader[1], walHeader[2], walHeader[3] = 0x37, 0x7f, 0x06, 0x82
	for i := 4; i < walHeaderBytes; i++ {
		walHeader[i] = 0x12
	}
	walBefore := append(append([]byte(nil), walHeader...), bytes.Repeat([]byte{0xaa}, 128)...)
	if err := os.WriteFile(walPath, walBefore, 0o600); err != nil {
		t.Fatalf("write wal: %v", err)
	}
	beforeMetas, err := statSnapshotSet(dbPath)
	if err != nil {
		t.Fatalf("statSnapshotSet before: %v", err)
	}

	origDelay := snapshotRetryDelayFn
	origHook := snapshotRetryHook
	t.Cleanup(func() {
		snapshotRetryDelayFn = origDelay
		snapshotRetryHook = origHook
	})
	snapshotRetryDelayFn = func(int) time.Duration { return 5 * time.Millisecond }
	attempts := 0
	snapshotRetryHook = func(attempt int) {
		attempts = attempt + 1
		// Rewrite the WAL within the exact same size under the same 32-byte header.
		walAfter := append(append([]byte(nil), walHeader...), bytes.Repeat([]byte{0xbb}, 128)...)
		if err := os.WriteFile(walPath, walAfter, 0o600); err != nil {
			t.Fatalf("rewrite wal in hook: %v", err)
		}
	}

	_, returnedMetas, cleanup, err := snapshotSQLiteFilesWithMeta(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("snapshotSQLiteFilesWithMeta(same-size WAL): %v", err)
	}
	defer cleanup()
	if attempts != 1 {
		t.Fatalf("expected same-size WAL rewrite to succeed in 1 attempt, got %d", attempts)
	}
	if returnedMetas[1] != beforeMetas[1] {
		t.Fatalf("expected pre-copy WAL meta when WAL changed mid-copy, got %+v want %+v", returnedMetas[1], beforeMetas[1])
	}
}

func countSignalSnapshotTempDirs(root string) (int, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return 0, fmt.Errorf("readdir %s: %w", root, err)
	}
	count := 0
	for _, entry := range entries {
		if entry.IsDir() && strings.HasPrefix(entry.Name(), signalSnapshotTempPrefix) {
			count++
		}
	}
	return count, nil
}

func setupTestSignalMultiProfiles(t *testing.T) (betaDir, stableDir string) {
	t.Helper()
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("profile discovery test covers linux/darwin paths")
	}
	home := t.TempDir()
	setTestHomeDir(t, home)
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("OPENMESSAGES_SIGNAL_DESKTOP_DIR", "")

	if runtime.GOOS == "darwin" {
		betaDir = filepath.Join(home, "Library", "Application Support", "Signal Beta")
		stableDir = filepath.Join(home, "Library", "Application Support", "Signal")
	} else {
		betaDir = filepath.Join(home, ".config", "Signal Beta")
		stableDir = filepath.Join(home, ".config", "Signal")
	}
	for _, dir := range []string{betaDir, stableDir} {
		if err := os.MkdirAll(filepath.Join(dir, "sql"), 0o700); err != nil {
			t.Fatalf("mkdir sql: %v", err)
		}
		if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{"key":"abc"}`), 0o600); err != nil {
			t.Fatalf("write config: %v", err)
		}
		if err := os.WriteFile(filepath.Join(dir, "sql", "db.sqlite"), []byte("db-bytes"), 0o600); err != nil {
			t.Fatalf("write db: %v", err)
		}
	}
	// Give Beta a newer mtime so it is tried before Stable.
	future := time.Now().Add(time.Minute)
	if err := os.Chtimes(filepath.Join(betaDir, "sql", "db.sqlite"), future, future); err != nil {
		t.Fatalf("chtimes beta: %v", err)
	}
	return betaDir, stableDir
}

func TestSignalDesktopBetaFailedProfileRetryAndUnreadableConfig(t *testing.T) {
	origRunHelper := runSignalDesktopHelper
	origNodePath := signalDesktopNodePathFn
	origAddonPath := signalDesktopAddonPathFn
	origSQLKey := signalDesktopSQLKeyFn
	origWriteHelper := writeSignalDesktopHelperFn
	origDBStat := signalDesktopExportDBStatFn
	t.Cleanup(func() {
		runSignalDesktopHelper = origRunHelper
		signalDesktopNodePathFn = origNodePath
		signalDesktopAddonPathFn = origAddonPath
		signalDesktopSQLKeyFn = origSQLKey
		writeSignalDesktopHelperFn = origWriteHelper
		signalDesktopExportDBStatFn = origDBStat
	})
	signalDesktopNodePathFn = func() (string, error) { return "/usr/bin/node", nil }
	signalDesktopAddonPathFn = func() (string, error) { return "/tmp/addon.node", nil }
	signalDesktopSQLKeyFn = func(string) (string, error) { return "test-key", nil }
	writeSignalDesktopHelperFn = func() (string, func(), error) { return "/tmp/helper.cjs", func() {}, nil }

	t.Run("30m full poll retries failed beta profile even when both profiles stay idle", func(t *testing.T) {
		setupTestSignalMultiProfiles(t)

		failBeta := true
		var calls []string
		// Distinguish profiles via distinct keys returned by signalDesktopSQLKeyFn.
		signalDesktopSQLKeyFn = func(cfgPath string) (string, error) {
			return filepath.Base(filepath.Dir(cfgPath)), nil
		}
		runSignalDesktopHelper = func(_ context.Context, _, _, key string, _ ...string) ([]byte, error) {
			calls = append(calls, key)
			if key == "Signal Beta" && failBeta {
				return nil, errors.New("simulated temp space exhaustion")
			}
			msgBody := "from-" + key
			sentAt := int64(2000)
			if key == "Signal Beta" {
				sentAt = 3000
			}
			return json.Marshal(signalDesktopExport{
				SelfNumber: "+15550001111",
				Conversations: []signalDesktopConversationRow{{
					ID: "c1", Type: "private", ProfileFullName: "Alice", E164: "+15551234567", ActiveAt: sentAt,
				}},
				Messages: []signalDesktopMessageRow{{
					ID:             "m-" + key,
					ConversationID: "c1",
					Type:           "incoming",
					Body:           msgBody,
					SentAt:         sentAt,
					ReceivedAt:     sentAt,
					Source:         "+15551234567",
				}},
			})
		}

		store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
		if err != nil {
			t.Fatalf("db.New: %v", err)
		}
		defer store.Close()

		incImp := &SignalDesktop{MyName: "Me", MyAddress: "+15550001111", Incremental: true, SkipUnchanged: true}
		fullImp := &SignalDesktop{MyName: "Me", MyAddress: "+15550001111", SinceMS: -1, SkipUnchanged: true, RetryFailed: true}

		// 1. Both loops hit Beta failure first and fall back to Stable.
		if _, err := incImp.ImportFromDB(store); err != nil {
			t.Fatalf("incImp 1st: %v", err)
		}
		if _, err := fullImp.ImportFromDB(store); err != nil {
			t.Fatalf("fullImp 1st: %v", err)
		}

		// 2. While Beta & Stable remain idle and temp space is freed, 30s incremental skips.
		failBeta = false
		calls = nil
		if _, err := incImp.ImportFromDB(store); err != nil {
			t.Fatalf("incImp 2nd: %v", err)
		}
		if len(calls) != 0 {
			t.Fatalf("expected 30s incremental poll to stay cached while idle, got calls=%v", calls)
		}

		// 3. 30m full poll retries failed Beta profile even though files stayed idle.
		if res, err := fullImp.ImportFromDB(store); err != nil {
			t.Fatalf("fullImp 2nd: %v", err)
		} else if res.MessagesImported != 1 {
			t.Fatalf("expected Beta message imported on full retry, got res=%+v", res)
		}
		if !slices.Equal(calls, []string{"Signal Beta"}) {
			t.Fatalf("expected full poll to retry Signal Beta, got calls=%v", calls)
		}
	})

	t.Run("30m full poll retries beta profile when db vanishes mid-poll and returns before fingerprint", func(t *testing.T) {
		betaDir, _ := setupTestSignalMultiProfiles(t)
		betaDB := filepath.Join(betaDir, "sql", "db.sqlite")
		betaBackup := filepath.Join(betaDir, "sql", "db.sqlite.bak")

		vanishOnce := true
		signalDesktopExportDBStatFn = func(path string) (os.FileInfo, error) {
			if vanishOnce && filepath.Clean(path) == filepath.Clean(betaDB) {
				vanishOnce = false
				if err := os.Rename(betaDB, betaBackup); err != nil {
					t.Fatalf("rename beta db out: %v", err)
				}
				info, err := os.Stat(path)
				if err := os.Rename(betaBackup, betaDB); err != nil {
					t.Fatalf("rename beta db back: %v", err)
				}
				return info, err
			}
			return os.Stat(path)
		}

		var calls []string
		signalDesktopSQLKeyFn = func(cfgPath string) (string, error) {
			return filepath.Base(filepath.Dir(cfgPath)), nil
		}
		runSignalDesktopHelper = func(_ context.Context, _, _, key string, _ ...string) ([]byte, error) {
			calls = append(calls, key)
			sentAt := int64(2000)
			if key == "Signal Beta" {
				sentAt = 3000
			}
			return json.Marshal(signalDesktopExport{
				SelfNumber: "+15550001111",
				Conversations: []signalDesktopConversationRow{{
					ID: "c1", Type: "private", ProfileFullName: "Alice", E164: "+15551234567", ActiveAt: sentAt,
				}},
				Messages: []signalDesktopMessageRow{{
					ID:             "m-midpoll-" + key,
					ConversationID: "c1",
					Type:           "incoming",
					Body:           "from-" + key,
					SentAt:         sentAt,
					ReceivedAt:     sentAt,
					Source:         "+15551234567",
				}},
			})
		}

		store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
		if err != nil {
			t.Fatalf("db.New: %v", err)
		}
		defer store.Close()

		fullImp := &SignalDesktop{MyName: "Me", MyAddress: "+15550001111", SinceMS: -1, SkipUnchanged: true, RetryFailed: true}
		if _, err := fullImp.ImportFromDB(store); err != nil {
			t.Fatalf("fullImp 1st: %v", err)
		}
		if !slices.Equal(calls, []string{"Signal"}) {
			t.Fatalf("expected 1st poll to fall back to Signal after Beta vanished mid-poll, got calls=%v", calls)
		}

		calls = nil
		res, err := fullImp.ImportFromDB(store)
		if err != nil {
			t.Fatalf("fullImp 2nd: %v", err)
		}
		if res.MessagesImported != 1 {
			t.Fatalf("expected Beta message imported on full retry, got res=%+v", res)
		}
		if !slices.Equal(calls, []string{"Signal Beta"}) {
			t.Fatalf("expected 2nd full poll to retry Signal Beta, got calls=%v", calls)
		}
	})

	t.Run("unreadable beta config.json does not disable SkipUnchanged caching", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("chmod 000 permission test requires non-root unix")
		}
		signalDesktopExportDBStatFn = os.Stat
		betaDir, _ := setupTestSignalMultiProfiles(t)
		betaConfig := filepath.Join(betaDir, "config.json")
		if err := os.Chmod(betaConfig, 0o000); err != nil {
			t.Fatalf("chmod beta config: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(betaConfig, 0o600) })

		signalDesktopSQLKeyFn = func(cfgPath string) (string, error) {
			if _, err := os.ReadFile(cfgPath); err != nil {
				return "", err
			}
			return filepath.Base(filepath.Dir(cfgPath)), nil
		}
		helperCalls := 0
		runSignalDesktopHelper = func(_ context.Context, _, _, _ string, _ ...string) ([]byte, error) {
			helperCalls++
			return json.Marshal(signalDesktopExport{
				SelfNumber: "+15550001111",
				Conversations: []signalDesktopConversationRow{{
					ID: "c1", Type: "private", ProfileFullName: "Alice", E164: "+15551234567", ActiveAt: 2000,
				}},
			})
		}

		store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
		if err != nil {
			t.Fatalf("db.New: %v", err)
		}
		defer store.Close()

		imp := &SignalDesktop{MyName: "Me", MyAddress: "+15550001111", Incremental: true, SkipUnchanged: true}
		if _, err := imp.ImportFromDB(store); err != nil || helperCalls != 1 {
			t.Fatalf("1st import: calls=%d err=%v", helperCalls, err)
		}
		if _, err := imp.ImportFromDB(store); err != nil || helperCalls != 1 {
			t.Fatalf("expected idle 2nd incremental poll to skip despite unreadable Beta config.json: calls=%d err=%v", helperCalls, err)
		}
	})
}

func TestSignalDesktopSkipUnchangedRerunsAfterProfileMoveWithMissingAttachment(t *testing.T) {
	newSupportDir := t.TempDir()
	dbPath := filepath.Join(newSupportDir, "sql", "db.sqlite")
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		t.Fatalf("mkdir sql: %v", err)
	}
	if err := os.WriteFile(dbPath, []byte("db-v1"), 0o600); err != nil {
		t.Fatalf("write db: %v", err)
	}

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
	signalDesktopSQLKeyFn = func(string) (string, error) { return "test-key", nil }
	writeSignalDesktopHelperFn = func() (string, func(), error) { return "/tmp/helper.cjs", func() {}, nil }

	helperCalls := 0
	runSignalDesktopHelper = func(_ context.Context, _, _, _ string, _ ...string) ([]byte, error) {
		helperCalls++
		return json.Marshal(signalDesktopExport{
			SelfNumber: "+15550001111",
			Conversations: []signalDesktopConversationRow{{
				ID: "c1", Type: "private", ProfileFullName: "Alice", E164: "+15551234567", ActiveAt: 2000,
			}},
			Messages: []signalDesktopMessageRow{{
				ID:             "m-moved",
				ConversationID: "c1",
				Type:           "incoming",
				SentAt:         2000,
				ReceivedAt:     2000,
				Source:         "+15551234567",
				ContentType:    "image/png",
				AttachmentPath: "ab/moved.png",
			}},
		})
	}

	store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatalf("db.New: %v", err)
	}
	defer store.Close()

	// Seed existing message pointing to a deleted old-profile attachment path.
	deletedOldPath := filepath.Join(t.TempDir(), "old-profile", "attachments.noindex", "ab", "moved.png")
	msgID, sourceID := signalDesktopMessageIDs("signal:+15551234567", "+15551234567", 2000, "[Photo]", false)
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: "signal:+15551234567",
		Name:           "Alice",
		Participants:   `[{"name":"Alice","number":"+15551234567"}]`,
		LastMessageTS:  2000,
		SourcePlatform: "signal",
	}); err != nil {
		t.Fatalf("seed conversation: %v", err)
	}
	if err := store.UpsertMessage(&db.Message{
		MessageID:      msgID,
		ConversationID: "signal:+15551234567",
		SenderName:     "Alice",
		SenderNumber:   "+15551234567",
		Body:           "[Photo]",
		TimestampMS:    2000,
		Status:         "received",
		MediaID:        encodeSignalDesktopLocalAttachment(deletedOldPath),
		MimeType:       "image/png",
		SourcePlatform: "signal",
		SourceID:       sourceID,
	}); err != nil {
		t.Fatalf("seed message: %v", err)
	}

	imp := &SignalDesktop{
		SupportDir:    newSupportDir,
		MyName:        "Me",
		MyAddress:     "+15550001111",
		SinceMS:       -1,
		SkipUnchanged: true,
	}

	// 1. First import sees old MediaID file missing and watches the new path.
	if _, err := imp.ImportFromDB(store); err != nil || helperCalls != 1 {
		t.Fatalf("1st import: calls=%d err=%v", helperCalls, err)
	}

	// 2. When attachment lands in newSupportDir, SkipUnchanged invalidates and updates MediaID.
	newAttach := filepath.Join(newSupportDir, "attachments.noindex", "ab", "moved.png")
	if err := os.MkdirAll(filepath.Dir(newAttach), 0o700); err != nil {
		t.Fatalf("mkdir new attachment dir: %v", err)
	}
	if err := os.WriteFile(newAttach, []byte("png-bytes"), 0o600); err != nil {
		t.Fatalf("write new attachment: %v", err)
	}
	if _, err := imp.ImportFromDB(store); err != nil || helperCalls != 2 {
		t.Fatalf("expected rerun when moved attachment appeared: calls=%d want=2 err=%v", helperCalls, err)
	}
	gotMsg, err := store.GetMessageByID(msgID)
	wantMediaID := encodeSignalDesktopLocalAttachment(newAttach)
	if err != nil || gotMsg == nil || gotMsg.MediaID != wantMediaID {
		t.Fatalf("got MediaID=%q want %q (err=%v)", gotMsg.MediaID, wantMediaID, err)
	}

	// 3. Also test when old backup attachment STILL EXISTS during the 1st import
	// on the restored profile, then is deleted after the new attachment lands.
	backupDir := t.TempDir()
	backupAttach := filepath.Join(backupDir, "attachments.noindex", "cd", "backup.png")
	if err := os.MkdirAll(filepath.Dir(backupAttach), 0o700); err != nil {
		t.Fatalf("mkdir backup attachment: %v", err)
	}
	if err := os.WriteFile(backupAttach, []byte("backup-png"), 0o600); err != nil {
		t.Fatalf("write backup attachment: %v", err)
	}
	msg2ID, source2ID := signalDesktopMessageIDs("signal:+15551234567", "+15551234567", 2500, "[Photo]", false)
	if err := store.UpsertMessage(&db.Message{
		MessageID:      msg2ID,
		ConversationID: "signal:+15551234567",
		SenderName:     "Alice",
		SenderNumber:   "+15551234567",
		Body:           "[Photo]",
		TimestampMS:    2500,
		Status:         "received",
		MediaID:        encodeSignalDesktopLocalAttachment(backupAttach),
		MimeType:       "image/png",
		SourcePlatform: "signal",
		SourceID:       source2ID,
	}); err != nil {
		t.Fatalf("seed backup message: %v", err)
	}
	runSignalDesktopHelper = func(_ context.Context, _, _, _ string, _ ...string) ([]byte, error) {
		helperCalls++
		return json.Marshal(signalDesktopExport{
			SelfNumber: "+15550001111",
			Conversations: []signalDesktopConversationRow{{
				ID: "c1", Type: "private", ProfileFullName: "Alice", E164: "+15551234567", ActiveAt: 2500,
			}},
			Messages: []signalDesktopMessageRow{{
				ID:             "m-backup-restore",
				ConversationID: "c1",
				Type:           "incoming",
				SentAt:         2500,
				ReceivedAt:     2500,
				Source:         "+15551234567",
				ContentType:    "image/png",
				AttachmentPath: "cd/backup.png",
			}},
		})
	}
	imp2 := &SignalDesktop{
		SupportDir:    newSupportDir,
		MyName:        "Me",
		MyAddress:     "+15550001111",
		SinceMS:       -1,
		SkipUnchanged: true,
	}
	// While backupAttach exists and restoredAttach is missing, imp2 still watches restoredAttach.
	if _, err := imp2.ImportFromDB(store); err != nil || helperCalls != 3 {
		t.Fatalf("imp2 1st import: calls=%d want=3 err=%v", helperCalls, err)
	}
	restoredAttach := filepath.Join(newSupportDir, "attachments.noindex", "cd", "backup.png")
	if err := os.MkdirAll(filepath.Dir(restoredAttach), 0o700); err != nil {
		t.Fatalf("mkdir restored attachment: %v", err)
	}
	if err := os.WriteFile(restoredAttach, []byte("restored-png"), 0o600); err != nil {
		t.Fatalf("write restored attachment: %v", err)
	}
	if err := os.Remove(backupAttach); err != nil {
		t.Fatalf("remove backup attachment: %v", err)
	}
	if _, err := imp2.ImportFromDB(store); err != nil || helperCalls != 4 {
		t.Fatalf("expected rerun when restored attachment appeared even though backup existed during 1st poll: calls=%d want=4 err=%v", helperCalls, err)
	}
	gotMsg2, err := store.GetMessageByID(msg2ID)
	wantMediaID2 := encodeSignalDesktopLocalAttachment(restoredAttach)
	if err != nil || gotMsg2 == nil || gotMsg2.MediaID != wantMediaID2 {
		t.Fatalf("got restored MediaID=%q want %q (err=%v)", gotMsg2.MediaID, wantMediaID2, err)
	}
}

func TestImportFromDBContextCancelsDuringWriteLoops(t *testing.T) {
	setTestCacheDir(t, t.TempDir())
	supportDir := t.TempDir()
	dbPath := filepath.Join(supportDir, "sql", "db.sqlite")
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		t.Fatalf("mkdir sql: %v", err)
	}
	if err := os.WriteFile(dbPath, []byte("db-bytes"), 0o600); err != nil {
		t.Fatalf("write db: %v", err)
	}

	origRunHelper := runSignalDesktopHelper
	origNodePath := signalDesktopNodePathFn
	origAddonPath := signalDesktopAddonPathFn
	origSQLKey := signalDesktopSQLKeyFn
	origWriteHelper := writeSignalDesktopHelperFn
	origWriteStepHook := signalDesktopWriteStepHook
	t.Cleanup(func() {
		runSignalDesktopHelper = origRunHelper
		signalDesktopNodePathFn = origNodePath
		signalDesktopAddonPathFn = origAddonPath
		signalDesktopSQLKeyFn = origSQLKey
		writeSignalDesktopHelperFn = origWriteHelper
		signalDesktopWriteStepHook = origWriteStepHook
	})
	signalDesktopNodePathFn = func() (string, error) { return "/usr/bin/node", nil }
	signalDesktopAddonPathFn = func() (string, error) { return "/tmp/addon.node", nil }
	signalDesktopSQLKeyFn = func(string) (string, error) { return "test-key", nil }
	writeSignalDesktopHelperFn = func() (string, func(), error) { return "/tmp/helper.cjs", func() {}, nil }
	runSignalDesktopHelper = func(_ context.Context, _, _, _ string, _ ...string) ([]byte, error) {
		return json.Marshal(signalDesktopExport{
			SelfNumber: "+15550001111",
			Conversations: []signalDesktopConversationRow{{
				ID: "c1", Type: "private", ProfileFullName: "Alice", E164: "+15551234567", ActiveAt: 2000,
			}},
			Messages: []signalDesktopMessageRow{
				{ID: "m1", ConversationID: "c1", Type: "incoming", Body: "one", SentAt: 1000, ReceivedAt: 1000, Source: "+15551234567"},
				{ID: "m2", ConversationID: "c1", Type: "incoming", Body: "two", SentAt: 2000, ReceivedAt: 2000, Source: "+15551234567"},
			},
		})
	}

	t.Run("cancels during message write loop, flushes summaries for written chats without caching lastSync", func(t *testing.T) {
		store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
		if err != nil {
			t.Fatalf("db.New: %v", err)
		}
		defer store.Close()

		ctx, cancel := context.WithCancel(context.Background())
		msgSteps := 0
		signalDesktopWriteStepHook = func(phase string) {
			if phase == "message" {
				msgSteps++
				if msgSteps == 2 {
					cancel()
				}
			}
		}
		imp := &SignalDesktop{SupportDir: supportDir, MyName: "Me", MyAddress: "+15550001111", SinceMS: -1, SkipUnchanged: true}
		if _, err := imp.ImportFromDBContext(ctx, store); !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled during message loop, got %v", err)
		}
		signalDesktopWriteStepHook = nil
		// c1 received m1 (ts=1000) before cancel, so its summary must exist with ts=1000 (not unwritten ActiveAt=2000).
		convo, err := store.GetConversation("signal:+15551234567")
		if err != nil || convo == nil {
			t.Fatalf("expected conversation summary flushed for written messages on cancel, err=%v convo=%+v", err, convo)
		}
		if convo.LastMessageTS != 1000 {
			t.Fatalf("flushed LastMessageTS = %d, want 1000 (newest written message)", convo.LastMessageTS)
		}
		msgs, err := store.GetMessagesByConversation("signal:+15551234567", 10)
		if err != nil {
			t.Fatalf("GetMessagesByConversation: %v", err)
		}
		if len(msgs) != 1 {
			t.Fatalf("expected only 1 message written before cancel, got %d", len(msgs))
		}
		// Subsequent non-canceled import must not be skipped via SkipUnchanged and must advance timestamp to 2000.
		res, err := imp.ImportFromDBContext(context.Background(), store)
		if err != nil {
			t.Fatalf("follow-up ImportFromDBContext: %v", err)
		}
		if res.MessagesImported != 1 {
			t.Fatalf("expected remaining message imported after interrupted run, got res=%+v", res)
		}
		if convo, _ := store.GetConversation("signal:+15551234567"); convo == nil || convo.LastMessageTS != 2000 {
			t.Fatalf("expected conversation summary updated to 2000 after follow-up import, got %+v", convo)
		}
	})

	t.Run("cancels during conversation summary step still flushes written chat summary", func(t *testing.T) {
		store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
		if err != nil {
			t.Fatalf("db.New: %v", err)
		}
		defer store.Close()

		ctx, cancel := context.WithCancel(context.Background())
		signalDesktopWriteStepHook = func(phase string) {
			if phase == "conversation" {
				cancel()
			}
		}
		imp := &SignalDesktop{SupportDir: supportDir, MyName: "Me", MyAddress: "+15550001111", SinceMS: -1, SkipUnchanged: true}
		if _, err := imp.ImportFromDBContext(ctx, store); !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled during conversation step, got %v", err)
		}
		signalDesktopWriteStepHook = nil
		convo, err := store.GetConversation("signal:+15551234567")
		if err != nil || convo == nil {
			t.Fatalf("expected written conversation flushed on cancel, got %+v (err=%v)", convo, err)
		}
		if convo.LastMessageTS != 2000 {
			t.Fatalf("LastMessageTS = %d, want 2000", convo.LastMessageTS)
		}
	})

	t.Run("writes in export timestamp order and upserts each summary after its last exported message", func(t *testing.T) {
		origHelper := runSignalDesktopHelper
		t.Cleanup(func() { runSignalDesktopHelper = origHelper })
		runSignalDesktopHelper = func(_ context.Context, _, _, _ string, _ ...string) ([]byte, error) {
			return json.Marshal(signalDesktopExport{
				SelfNumber: "+15550001111",
				Conversations: []signalDesktopConversationRow{
					// Most active chat listed first, as in signal_desktop_export.cjs.
					{ID: "c1", Type: "private", ProfileFullName: "Alice", E164: "+15551234567", ActiveAt: 2000},
					{ID: "c2", Type: "private", ProfileFullName: "Bob", E164: "+15557654321", ActiveAt: 1500},
					{ID: "c3", Type: "private", ProfileFullName: "Carol", E164: "+15559990000", ActiveAt: 3000},
				},
				// Exported in chronological order across all chats.
				Messages: []signalDesktopMessageRow{
					{ID: "m1", ConversationID: "c1", Type: "incoming", Body: "a1", SentAt: 1000, ReceivedAt: 1000, Source: "+15551234567"},
					{ID: "m2", ConversationID: "c2", Type: "incoming", Body: "b1", SentAt: 1200, ReceivedAt: 1200, Source: "+15557654321"},
					{ID: "m3", ConversationID: "c2", Type: "incoming", Body: "b2", SentAt: 1500, ReceivedAt: 1500, Source: "+15557654321"},
					{ID: "m4", ConversationID: "c1", Type: "incoming", Body: "a2", SentAt: 2000, ReceivedAt: 2000, Source: "+15551234567"},
					{ID: "m5", ConversationID: "c3", Type: "incoming", Body: "c1", SentAt: 3000, ReceivedAt: 3000, Source: "+15559990000"},
				},
			})
		}

		store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
		if err != nil {
			t.Fatalf("db.New: %v", err)
		}
		defer store.Close()

		ctx, cancel := context.WithCancel(context.Background())
		msgSteps := 0
		var c2ReadyBeforeNextMsg bool
		signalDesktopWriteStepHook = func(phase string) {
			if phase == "message" {
				msgSteps++
				if msgSteps == 4 {
					// After m3 (c2's last exported message), c2's summary must already exist before m4 lands.
					if c2, _ := store.GetConversation("signal:+15557654321"); c2 != nil && c2.LastMessageTS == 1500 {
						c2ReadyBeforeNextMsg = true
					}
					cancel()
				}
			}
		}
		imp := &SignalDesktop{SupportDir: supportDir, MyName: "Me", MyAddress: "+15550001111", SinceMS: -1, SkipUnchanged: true}
		if _, err := imp.ImportFromDBContext(ctx, store); !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled before m4, got %v", err)
		}
		signalDesktopWriteStepHook = nil

		if !c2ReadyBeforeNextMsg {
			t.Fatal("expected c2 summary to be upserted right after its last exported message m3 landed")
		}
		c1, _ := store.GetConversation("signal:+15551234567")
		if c1 == nil || c1.LastMessageTS != 1000 {
			t.Fatalf("expected c1 summary flushed with newest written timestamp 1000, got %+v", c1)
		}
		if c3, _ := store.GetConversation("signal:+15559990000"); c3 != nil {
			t.Fatalf("expected c3 (0 written messages) not to have a summary row, got %+v", c3)
		}
		latestRecv, err := store.LatestReceivedTimestamp("signal")
		if err != nil {
			t.Fatalf("LatestReceivedTimestamp: %v", err)
		}
		if latestRecv != 1500 {
			t.Fatalf("LatestReceivedTimestamp = %d, want 1500 (chronological write order prevents skipping earlier history)", latestRecv)
		}
	})

	t.Run("full rescan preserves newer live conversation timestamp and unread count", func(t *testing.T) {
		store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
		if err != nil {
			t.Fatalf("db.New: %v", err)
		}
		defer store.Close()

		if err := store.UpsertConversation(&db.Conversation{
			ConversationID: "signal:+15551234567",
			Name:           "Alice",
			Participants:   `[{"name":"Alice","number":"+15551234567"}]`,
			LastMessageTS:  9000,
			UnreadCount:    2,
			SourcePlatform: "signal",
		}); err != nil {
			t.Fatalf("seed live conversation: %v", err)
		}

		imp := &SignalDesktop{SupportDir: supportDir, MyName: "Me", MyAddress: "+15550001111", SinceMS: -1}
		if _, err := imp.ImportFromDBContext(context.Background(), store); err != nil {
			t.Fatalf("ImportFromDBContext: %v", err)
		}
		convo, err := store.GetConversation("signal:+15551234567")
		if err != nil {
			t.Fatalf("GetConversation: %v", err)
		}
		if convo.LastMessageTS != 9000 {
			t.Fatalf("LastMessageTS = %d, want preserved live 9000", convo.LastMessageTS)
		}
		if convo.UnreadCount != 2 {
			t.Fatalf("UnreadCount = %d, want preserved 2", convo.UnreadCount)
		}
	})

	t.Run("retries failed conversation summary upsert on cancel flush and stops on first busy error", func(t *testing.T) {
		origHelper := runSignalDesktopHelper
		origUpsert := upsertImportedConversationFn
		t.Cleanup(func() {
			runSignalDesktopHelper = origHelper
			upsertImportedConversationFn = origUpsert
			signalDesktopWriteStepHook = nil
		})
		runSignalDesktopHelper = func(_ context.Context, _, _, _ string, _ ...string) ([]byte, error) {
			return json.Marshal(signalDesktopExport{
				SelfNumber: "+15550001111",
				Conversations: []signalDesktopConversationRow{
					{ID: "c1", Type: "private", ProfileFullName: "Alice", E164: "+15551234567", ActiveAt: 3000},
					{ID: "c2", Type: "private", ProfileFullName: "Bob", E164: "+15557654321", ActiveAt: 2000},
					{ID: "c3", Type: "private", ProfileFullName: "Carol", E164: "+15559990000", ActiveAt: 4000},
				},
				Messages: []signalDesktopMessageRow{
					{ID: "m1", ConversationID: "c1", Type: "incoming", Body: "a1", SentAt: 1000, ReceivedAt: 1000, Source: "+15551234567"},
					{ID: "m2", ConversationID: "c2", Type: "incoming", Body: "b1", SentAt: 1500, ReceivedAt: 1500, Source: "+15557654321"},
					{ID: "m3", ConversationID: "c3", Type: "incoming", Body: "c1", SentAt: 2000, ReceivedAt: 2000, Source: "+15559990000"},
					{ID: "m4", ConversationID: "c3", Type: "incoming", Body: "c2", SentAt: 4000, ReceivedAt: 4000, Source: "+15559990000"},
				},
			})
		}

		// 1. Failed summary upsert during main loop is not marked summarized, so cancel flush retries it.
		storeRetry, err := db.New(filepath.Join(t.TempDir(), "retry.db"))
		if err != nil {
			t.Fatalf("db.New retry: %v", err)
		}
		defer storeRetry.Close()

		var c1Upserts atomic.Int32
		upsertImportedConversationFn = func(store *db.Store, c *db.Conversation) error {
			if c.ConversationID == "signal:+15551234567" && c1Upserts.Add(1) == 1 {
				return errors.New("transient upsert failure")
			}
			return store.UpsertImportedConversation(c)
		}
		ctxRetry, cancelRetry := context.WithCancel(context.Background())
		msgSteps := 0
		signalDesktopWriteStepHook = func(phase string) {
			if phase == "message" {
				msgSteps++
				if msgSteps == 4 {
					cancelRetry()
				}
			}
		}
		imp := &SignalDesktop{SupportDir: supportDir, MyName: "Me", MyAddress: "+15550001111", SinceMS: -1}
		if _, err := imp.ImportFromDBContext(ctxRetry, storeRetry); !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled on retry subtest, got %v", err)
		}
		if got := c1Upserts.Load(); got != 2 {
			t.Fatalf("c1 summary upsert calls = %d, want 2 (retried during cancel flush after initial failure)", got)
		}
		if c1, _ := storeRetry.GetConversation("signal:+15551234567"); c1 == nil || c1.LastMessageTS != 1000 {
			t.Fatalf("expected c1 summary persisted by cancel flush, got %+v", c1)
		}

		// 2. Cancel flush stops after its first SQLite busy-timeout error instead of waiting per pending chat.
		storeBusy, err := db.New(filepath.Join(t.TempDir(), "busy.db"))
		if err != nil {
			t.Fatalf("db.New busy: %v", err)
		}
		defer storeBusy.Close()

		var flushCalls atomic.Int32
		var cancelTriggered atomic.Bool
		upsertImportedConversationFn = func(store *db.Store, c *db.Conversation) error {
			if cancelTriggered.Load() {
				flushCalls.Add(1)
				return errors.New("database is locked (SQLITE_BUSY)")
			}
			return store.UpsertImportedConversation(c)
		}
		runSignalDesktopHelper = func(_ context.Context, _, _, _ string, _ ...string) ([]byte, error) {
			return json.Marshal(signalDesktopExport{
				SelfNumber: "+15550001111",
				Conversations: []signalDesktopConversationRow{
					{ID: "c1", Type: "private", ProfileFullName: "Alice", E164: "+15551234567", ActiveAt: 4000},
					{ID: "c2", Type: "private", ProfileFullName: "Bob", E164: "+15557654321", ActiveAt: 5000},
					{ID: "c3", Type: "private", ProfileFullName: "Carol", E164: "+15559990000", ActiveAt: 6000},
				},
				Messages: []signalDesktopMessageRow{
					{ID: "m1", ConversationID: "c1", Type: "incoming", Body: "a1", SentAt: 1000, ReceivedAt: 1000, Source: "+15551234567"},
					{ID: "m2", ConversationID: "c2", Type: "incoming", Body: "b1", SentAt: 2000, ReceivedAt: 2000, Source: "+15557654321"},
					{ID: "m3", ConversationID: "c3", Type: "incoming", Body: "c1", SentAt: 3000, ReceivedAt: 3000, Source: "+15559990000"},
					{ID: "m4", ConversationID: "c1", Type: "incoming", Body: "a2", SentAt: 4000, ReceivedAt: 4000, Source: "+15551234567"},
					{ID: "m5", ConversationID: "c2", Type: "incoming", Body: "b2", SentAt: 5000, ReceivedAt: 5000, Source: "+15557654321"},
					{ID: "m6", ConversationID: "c3", Type: "incoming", Body: "c2", SentAt: 6000, ReceivedAt: 6000, Source: "+15559990000"},
				},
			})
		}
		ctxBusy, cancelBusy := context.WithCancel(context.Background())
		busySteps := 0
		signalDesktopWriteStepHook = func(phase string) {
			if phase == "message" {
				busySteps++
				if busySteps == 4 {
					cancelTriggered.Store(true)
					cancelBusy()
				}
			}
		}
		if _, err := imp.ImportFromDBContext(ctxBusy, storeBusy); !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled on busy subtest, got %v", err)
		}
		if got := flushCalls.Load(); got != 1 {
			t.Fatalf("flush upsert calls after busy error = %d, want 1 (stop on first busy-timeout error)", got)
		}
		for _, want := range []struct {
			id string
			ts int64
		}{
			{id: "signal:+15551234567", ts: 1000},
			{id: "signal:+15557654321", ts: 2000},
			{id: "signal:+15559990000", ts: 3000},
		} {
			convo, err := storeBusy.GetConversation(want.id)
			if err != nil || convo == nil {
				t.Fatalf("expected initial chat row %s to remain visible despite busy cancel flush, got convo=%+v err=%v", want.id, convo, err)
			}
			if convo.LastMessageTS != want.ts {
				t.Fatalf("chat %s LastMessageTS = %d, want %d", want.id, convo.LastMessageTS, want.ts)
			}
		}
	})

	t.Run("advances last_message_ts per message even when cancel flush stops on busy error", func(t *testing.T) {
		origHelper := runSignalDesktopHelper
		origUpsert := upsertImportedConversationFn
		t.Cleanup(func() {
			runSignalDesktopHelper = origHelper
			upsertImportedConversationFn = origUpsert
			signalDesktopWriteStepHook = nil
		})

		storeBusy, err := db.New(filepath.Join(t.TempDir(), "busy-recency.db"))
		if err != nil {
			t.Fatalf("db.New: %v", err)
		}
		defer storeBusy.Close()

		var flushCalls atomic.Int32
		var cancelTriggered atomic.Bool
		upsertImportedConversationFn = func(store *db.Store, c *db.Conversation) error {
			if cancelTriggered.Load() {
				flushCalls.Add(1)
				return errors.New("database is locked (SQLITE_BUSY)")
			}
			return store.UpsertImportedConversation(c)
		}
		// Backup order: B1, A1 (years old), A2 (today), A2-out-of-order, B2, A3, B3.
		runSignalDesktopHelper = func(_ context.Context, _, _, _ string, _ ...string) ([]byte, error) {
			return json.Marshal(signalDesktopExport{
				SelfNumber: "+15550001111",
				Conversations: []signalDesktopConversationRow{
					{ID: "c1", Type: "private", ProfileFullName: "Alice", E164: "+15551234567", ActiveAt: 9000},
					{ID: "c2", Type: "private", ProfileFullName: "Bob", E164: "+15557654321", ActiveAt: 8500},
				},
				Messages: []signalDesktopMessageRow{
					{ID: "b1", ConversationID: "c2", Type: "incoming", Body: "b1", SentAt: 2000, ReceivedAt: 2000, Source: "+15557654321"},
					{ID: "a1", ConversationID: "c1", Type: "incoming", Body: "a1", SentAt: 1000, ReceivedAt: 1000, Source: "+15551234567"},
					{ID: "a2", ConversationID: "c1", Type: "incoming", Body: "a2", SentAt: 7000, ReceivedAt: 7000, Source: "+15551234567"},
					{ID: "a2-old", ConversationID: "c1", Type: "incoming", Body: "a2-old", SentAt: 500, ReceivedAt: 500, Source: "+15551234567"},
					{ID: "b2", ConversationID: "c2", Type: "incoming", Body: "b2", SentAt: 5000, ReceivedAt: 5000, Source: "+15557654321"},
					{ID: "a3", ConversationID: "c1", Type: "incoming", Body: "a3", SentAt: 9000, ReceivedAt: 9000, Source: "+15551234567"},
					{ID: "b3", ConversationID: "c2", Type: "incoming", Body: "b3", SentAt: 8500, ReceivedAt: 8500, Source: "+15557654321"},
				},
			})
		}

		ctxBusy, cancelBusy := context.WithCancel(context.Background())
		msgSteps := 0
		signalDesktopWriteStepHook = func(phase string) {
			if phase == "message" {
				msgSteps++
				// Cancel right before A3 so B1, A1, A2, A2-old, and B2 have already been written.
				if msgSteps == 6 {
					cancelTriggered.Store(true)
					cancelBusy()
				}
			}
		}
		imp := &SignalDesktop{SupportDir: supportDir, MyName: "Me", MyAddress: "+15550001111", SinceMS: -1}
		if _, err := imp.ImportFromDBContext(ctxBusy, storeBusy); !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		if got := flushCalls.Load(); got != 1 {
			t.Fatalf("flush upsert calls after busy error = %d, want 1", got)
		}
		// Flush hit SQLITE_BUSY on B (first in writtenOrder) and stopped before A,
		// yet A already has A2's timestamp (and did not move backward on A2-old).
		convoA, err := storeBusy.GetConversation("signal:+15551234567")
		if err != nil || convoA == nil {
			t.Fatalf("GetConversation(A): convo=%+v err=%v", convoA, err)
		}
		if convoA.LastMessageTS != 7000 {
			t.Fatalf("chat A LastMessageTS = %d, want 7000", convoA.LastMessageTS)
		}
		convoB, err := storeBusy.GetConversation("signal:+15557654321")
		if err != nil || convoB == nil {
			t.Fatalf("GetConversation(B): convo=%+v err=%v", convoB, err)
		}
		if convoB.LastMessageTS != 5000 {
			t.Fatalf("chat B LastMessageTS = %d, want 5000", convoB.LastMessageTS)
		}
	})
}

func TestImportFromDBContextRechecksPairedAccountAfterLockWait(t *testing.T) {
	setTestCacheDir(t, t.TempDir())
	supportDir := t.TempDir()
	dbPath := filepath.Join(supportDir, "sql", "db.sqlite")
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		t.Fatalf("mkdir sql: %v", err)
	}
	if err := os.WriteFile(dbPath, []byte("db-bytes"), 0o600); err != nil {
		t.Fatalf("write db: %v", err)
	}

	origRunHelper := runSignalDesktopHelper
	origNodePath := signalDesktopNodePathFn
	origAddonPath := signalDesktopAddonPathFn
	origSQLKey := signalDesktopSQLKeyFn
	origWriteHelper := writeSignalDesktopHelperFn
	origLockWaitHook := signalDesktopLockWaitHook
	t.Cleanup(func() {
		runSignalDesktopHelper = origRunHelper
		signalDesktopNodePathFn = origNodePath
		signalDesktopAddonPathFn = origAddonPath
		signalDesktopSQLKeyFn = origSQLKey
		writeSignalDesktopHelperFn = origWriteHelper
		signalDesktopLockWaitHook = origLockWaitHook
	})
	signalDesktopNodePathFn = func() (string, error) { return "/usr/bin/node", nil }
	signalDesktopAddonPathFn = func() (string, error) { return "/tmp/addon.node", nil }
	signalDesktopSQLKeyFn = func(string) (string, error) { return "test-key", nil }
	writeSignalDesktopHelperFn = func() (string, func(), error) { return "/tmp/helper.cjs", func() {}, nil }

	t.Run("skips import when user unpairs while waiting for lock", func(t *testing.T) {
		store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
		if err != nil {
			t.Fatalf("db.New: %v", err)
		}
		defer store.Close()

		var helperCalls atomic.Int32
		runSignalDesktopHelper = func(_ context.Context, _, _, _ string, _ ...string) ([]byte, error) {
			helperCalls.Add(1)
			return json.Marshal(signalDesktopExport{
				SelfNumber: "+15550001111",
				Conversations: []signalDesktopConversationRow{{
					ID: "c1", Type: "private", ProfileFullName: "Alice", E164: "+15551234567", ActiveAt: 1000,
				}},
				Messages: []signalDesktopMessageRow{{
					ID: "m1", ConversationID: "c1", Type: "incoming", Body: "hello", SentAt: 1000, ReceivedAt: 1000, Source: "+15551234567",
				}},
			})
		}

		var paired atomic.Bool
		paired.Store(true)
		imp := &SignalDesktop{
			SupportDir:    supportDir,
			MyName:        "Me",
			MyAddress:     "+15550001111",
			SinceMS:       -1,
			SkipUnchanged: true,
			ResolveAccount: func() (string, bool) {
				return "+15550001111", paired.Load()
			},
		}

		signalDesktopImportLock <- struct{}{}
		t.Cleanup(func() {
			signalDesktopLockWaitHook = nil
			select {
			case <-signalDesktopImportLock:
			default:
			}
		})
		waiting := make(chan struct{})
		signalDesktopLockWaitHook = func() { close(waiting) }
		type importOutcome struct {
			res *ImportResult
			err error
		}
		done := make(chan importOutcome, 1)
		go func() {
			res, err := imp.ImportFromDBContext(context.Background(), store)
			done <- importOutcome{res: res, err: err}
		}()

		select {
		case <-waiting:
		case out := <-done:
			t.Fatalf("ImportFromDBContext returned before lock wait hook: res=%+v err=%v", out.res, out.err)
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for lock wait hook")
		}
		paired.Store(false)
		<-signalDesktopImportLock
		signalDesktopLockWaitHook = nil

		var out importOutcome
		select {
		case out = <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for ImportFromDBContext after unpair")
		}
		if out.err != nil {
			t.Fatalf("ImportFromDBContext after unpair: %v", out.err)
		}
		if out.res == nil || out.res.MessagesImported != 0 {
			t.Fatalf("expected empty result after unpair, got %+v", out.res)
		}
		if got := helperCalls.Load(); got != 0 {
			t.Fatalf("helper calls after unpair = %d, want 0", got)
		}
		if msgs, _ := store.GetMessagesByConversation("signal:+15551234567", 10); len(msgs) != 0 {
			t.Fatalf("expected no messages imported after unpair, got %d", len(msgs))
		}

		// Re-pairing later must not be skipped by SkipUnchanged from the aborted run.
		paired.Store(true)
		res, err := imp.ImportFromDBContext(context.Background(), store)
		if err != nil {
			t.Fatalf("ImportFromDBContext after re-pair: %v", err)
		}
		if res.MessagesImported != 1 {
			t.Fatalf("MessagesImported after re-pair = %d, want 1", res.MessagesImported)
		}
	})

	t.Run("uses new account when user links a different account while waiting for lock", func(t *testing.T) {
		store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
		if err != nil {
			t.Fatalf("db.New: %v", err)
		}
		defer store.Close()

		runSignalDesktopHelper = func(_ context.Context, _, _, _ string, _ ...string) ([]byte, error) {
			return json.Marshal(signalDesktopExport{
				SelfNumber: "+15550002222",
				Conversations: []signalDesktopConversationRow{{
					ID: "c1", Type: "private", ProfileFullName: "Alice", E164: "+15551234567", ActiveAt: 1000,
				}},
				Messages: []signalDesktopMessageRow{{
					ID: "m1", ConversationID: "c1", Type: "outgoing", Body: "from new account", SentAt: 1000, ReceivedAt: 1000,
				}},
			})
		}

		var mu sync.Mutex
		curAccount := "+15550001111"
		imp := &SignalDesktop{
			SupportDir: supportDir,
			MyName:     "Me",
			MyAddress:  "+15550001111",
			SinceMS:    -1,
			ResolveAccount: func() (string, bool) {
				mu.Lock()
				defer mu.Unlock()
				return curAccount, true
			},
		}

		signalDesktopImportLock <- struct{}{}
		t.Cleanup(func() {
			signalDesktopLockWaitHook = nil
			select {
			case <-signalDesktopImportLock:
			default:
			}
		})
		waiting := make(chan struct{})
		signalDesktopLockWaitHook = func() { close(waiting) }
		type importOutcome struct {
			res *ImportResult
			err error
		}
		done := make(chan importOutcome, 1)
		go func() {
			res, err := imp.ImportFromDBContext(context.Background(), store)
			done <- importOutcome{res: res, err: err}
		}()

		select {
		case <-waiting:
		case out := <-done:
			t.Fatalf("ImportFromDBContext returned before lock wait hook: res=%+v err=%v", out.res, out.err)
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for lock wait hook")
		}
		mu.Lock()
		curAccount = "+15550002222"
		mu.Unlock()
		<-signalDesktopImportLock
		signalDesktopLockWaitHook = nil

		var out importOutcome
		select {
		case out = <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for ImportFromDBContext after relink")
		}
		if out.err != nil {
			t.Fatalf("ImportFromDBContext after relink: %v", out.err)
		}
		if out.res == nil || out.res.MessagesImported != 1 {
			t.Fatalf("MessagesImported after relink = %+v, want 1", out.res)
		}
		msgs, err := store.GetMessagesByConversation("signal:+15551234567", 10)
		if err != nil || len(msgs) != 1 {
			t.Fatalf("GetMessagesByConversation: len=%d err=%v", len(msgs), err)
		}
		if msgs[0].SenderNumber != "+15550002222" {
			t.Fatalf("SenderNumber = %q, want newly linked +15550002222", msgs[0].SenderNumber)
		}
	})

	t.Run("discards export when user unpairs during export", func(t *testing.T) {
		store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
		if err != nil {
			t.Fatalf("db.New: %v", err)
		}
		defer store.Close()

		var paired atomic.Bool
		paired.Store(true)
		var helperCalls atomic.Int32
		runSignalDesktopHelper = func(_ context.Context, _, _, _ string, _ ...string) ([]byte, error) {
			if helperCalls.Add(1) == 1 {
				paired.Store(false)
			}
			return json.Marshal(signalDesktopExport{
				SelfNumber: "+15550001111",
				Conversations: []signalDesktopConversationRow{{
					ID: "c1", Type: "private", ProfileFullName: "Alice", E164: "+15551234567", ActiveAt: 1000,
				}},
				Messages: []signalDesktopMessageRow{{
					ID: "m1", ConversationID: "c1", Type: "incoming", Body: "after unpair", SentAt: 1000, ReceivedAt: 1000, Source: "+15551234567",
				}},
			})
		}

		imp := &SignalDesktop{
			SupportDir:    supportDir,
			MyName:        "Me",
			MyAddress:     "+15550001111",
			SinceMS:       -1,
			SkipUnchanged: true,
			ResolveAccount: func() (string, bool) {
				return "+15550001111", paired.Load()
			},
		}
		res, err := imp.ImportFromDBContext(context.Background(), store)
		if err != nil {
			t.Fatalf("ImportFromDBContext unpair during export: %v", err)
		}
		if res == nil || res.MessagesImported != 0 || res.ConversationsCreated != 0 {
			t.Fatalf("expected empty result when unpaired during export, got %+v", res)
		}
		if msgs, _ := store.GetMessagesByConversation("signal:+15551234567", 10); len(msgs) != 0 {
			t.Fatalf("expected 0 stored messages after unpair during export, got %d", len(msgs))
		}
		if _, err := store.GetConversation("signal:+15551234567"); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("expected no stored conversation after unpair during export, got %v", err)
		}

		// Re-pairing later must not be skipped by SkipUnchanged from the discarded export.
		paired.Store(true)
		res, err = imp.ImportFromDBContext(context.Background(), store)
		if err != nil {
			t.Fatalf("ImportFromDBContext after re-pair: %v", err)
		}
		if res.MessagesImported != 1 {
			t.Fatalf("MessagesImported after re-pair = %d, want 1", res.MessagesImported)
		}
	})

	t.Run("discards export when user links another account during export", func(t *testing.T) {
		store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
		if err != nil {
			t.Fatalf("db.New: %v", err)
		}
		defer store.Close()

		var mu sync.Mutex
		curAccount := "+15550001111"
		var helperCalls atomic.Int32
		runSignalDesktopHelper = func(_ context.Context, _, _, _ string, _ ...string) ([]byte, error) {
			call := helperCalls.Add(1)
			selfNum := "+15550001111"
			body := "old account msg"
			if call == 1 {
				mu.Lock()
				curAccount = "+15550002222"
				mu.Unlock()
			} else {
				selfNum = "+15550002222"
				body = "new account msg"
			}
			return json.Marshal(signalDesktopExport{
				SelfNumber: selfNum,
				Conversations: []signalDesktopConversationRow{{
					ID: "c1", Type: "private", ProfileFullName: "Alice", E164: "+15551234567", ActiveAt: 1000,
				}},
				Messages: []signalDesktopMessageRow{{
					ID: "m1", ConversationID: "c1", Type: "outgoing", Body: body, SentAt: 1000, ReceivedAt: 1000,
				}},
			})
		}

		imp := &SignalDesktop{
			SupportDir:    supportDir,
			MyName:        "Me",
			MyAddress:     "+15550001111",
			SinceMS:       -1,
			SkipUnchanged: true,
			ResolveAccount: func() (string, bool) {
				mu.Lock()
				defer mu.Unlock()
				return curAccount, true
			},
		}
		res, err := imp.ImportFromDBContext(context.Background(), store)
		if err != nil {
			t.Fatalf("ImportFromDBContext relink during export: %v", err)
		}
		if res == nil || res.MessagesImported != 0 {
			t.Fatalf("expected empty result when relinked during export, got %+v", res)
		}
		if msgs, _ := store.GetMessagesByConversation("signal:+15551234567", 10); len(msgs) != 0 {
			t.Fatalf("expected 0 stored messages after relink during export, got %d", len(msgs))
		}

		res, err = imp.ImportFromDBContext(context.Background(), store)
		if err != nil {
			t.Fatalf("ImportFromDBContext on new account: %v", err)
		}
		if res.MessagesImported != 1 {
			t.Fatalf("MessagesImported on new account = %d, want 1", res.MessagesImported)
		}
		msgs, err := store.GetMessagesByConversation("signal:+15551234567", 10)
		if err != nil || len(msgs) != 1 || msgs[0].SenderNumber != "+15550002222" {
			t.Fatalf("unexpected messages after relink: len=%d err=%v msgs=%+v", len(msgs), err, msgs)
		}
	})
}

func TestImportFromDBExplicitDirRequiresPositiveMatchWithResolveAccount(t *testing.T) {
	setTestCacheDir(t, t.TempDir())
	supportDir := t.TempDir()
	dbPath := filepath.Join(supportDir, "sql", "db.sqlite")
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		t.Fatalf("mkdir sql: %v", err)
	}
	if err := os.WriteFile(dbPath, []byte("db-bytes"), 0o600); err != nil {
		t.Fatalf("write db: %v", err)
	}
	t.Setenv("OPENMESSAGES_SIGNAL_DESKTOP_DIR", supportDir)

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
	signalDesktopSQLKeyFn = func(string) (string, error) { return "test-key", nil }
	writeSignalDesktopHelperFn = func() (string, func(), error) { return "/tmp/helper.cjs", func() {}, nil }

	// Archive does not name its account (legacy/stripped items table).
	runSignalDesktopHelper = func(_ context.Context, _, _, _ string, _ ...string) ([]byte, error) {
		return json.Marshal(signalDesktopExport{
			Conversations: []signalDesktopConversationRow{{
				ID: "c1", Type: "private", ProfileFullName: "Alice", E164: "+15551234567", ActiveAt: 1000,
			}},
			Messages: []signalDesktopMessageRow{{
				ID: "m1", ConversationID: "c1", Type: "outgoing", Body: "legacy outgoing", SentAt: 1000, ReceivedAt: 1000,
			}},
		})
	}

	// Daemon import with ResolveAccount and OPENMESSAGES_SIGNAL_DESKTOP_DIR must reject
	// archives without a positive account match instead of attributing them to account B.
	daemonStore, err := db.New(filepath.Join(t.TempDir(), "daemon.db"))
	if err != nil {
		t.Fatalf("db.New daemon: %v", err)
	}
	defer daemonStore.Close()
	daemonImp := &SignalDesktop{
		MyName:  "Me",
		SinceMS: -1,
		ResolveAccount: func() (string, bool) {
			return "+15550002222", true
		},
	}
	if _, err := daemonImp.ImportFromDBContext(context.Background(), daemonStore); !errors.Is(err, errSignalProfileAccountMismatch) {
		t.Fatalf("expected errSignalProfileAccountMismatch for unnamed explicit dir with ResolveAccount, got %v", err)
	}
	if msgs, _ := daemonStore.GetMessagesByConversation("signal:+15551234567", 10); len(msgs) != 0 {
		t.Fatalf("expected 0 messages imported on rejected explicit dir, got %d", len(msgs))
	}

	// Manual import (ResolveAccount == nil) continues to accept legacy archives without account metadata.
	manualStore, err := db.New(filepath.Join(t.TempDir(), "manual.db"))
	if err != nil {
		t.Fatalf("db.New manual: %v", err)
	}
	defer manualStore.Close()
	manualImp := &SignalDesktop{
		MyName:    "Me",
		MyAddress: "+15550001111",
		SinceMS:   -1,
	}
	res, err := manualImp.ImportFromDBContext(context.Background(), manualStore)
	if err != nil {
		t.Fatalf("manual ImportFromDBContext with unnamed explicit dir: %v", err)
	}
	if res.MessagesImported != 1 {
		t.Fatalf("manual MessagesImported = %d, want 1", res.MessagesImported)
	}
	msgs, err := manualStore.GetMessagesByConversation("signal:+15551234567", 10)
	if err != nil || len(msgs) != 1 || msgs[0].SenderNumber != "+15550001111" {
		t.Fatalf("unexpected manual import messages: len=%d err=%v msgs=%+v", len(msgs), err, msgs)
	}
}

func TestSignalDesktopMismatchAndCopyFailureSkipPollUntilInvalidated(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("profile discovery test covers linux/darwin paths")
	}
	setTestCacheDir(t, t.TempDir())

	origRunHelper := runSignalDesktopHelper
	origNodePath := signalDesktopNodePathFn
	origAddonPath := signalDesktopAddonPathFn
	origSQLKey := signalDesktopSQLKeyFn
	origWriteHelper := writeSignalDesktopHelperFn
	origRetryHook := snapshotRetryHook
	origAvail := tempDirAvailableBytesFn
	origUpsertConvo := upsertImportedConversationFn
	t.Cleanup(func() {
		runSignalDesktopHelper = origRunHelper
		signalDesktopNodePathFn = origNodePath
		signalDesktopAddonPathFn = origAddonPath
		signalDesktopSQLKeyFn = origSQLKey
		writeSignalDesktopHelperFn = origWriteHelper
		snapshotRetryHook = origRetryHook
		tempDirAvailableBytesFn = origAvail
		upsertImportedConversationFn = origUpsertConvo
	})
	signalDesktopNodePathFn = func() (string, error) { return "/usr/bin/node", nil }
	signalDesktopAddonPathFn = func() (string, error) { return "/tmp/addon.node", nil }
	signalDesktopSQLKeyFn = func(string) (string, error) { return "test-key", nil }
	writeSignalDesktopHelperFn = func() (string, func(), error) { return "/tmp/helper.cjs", func() {}, nil }

	t.Run("two polls after mismatch perform zero copies while account/file/profile changes and 30m retry", func(t *testing.T) {
		home := t.TempDir()
		setTestHomeDir(t, home)
		t.Setenv("XDG_CONFIG_HOME", "")
		t.Setenv("OPENMESSAGES_SIGNAL_DESKTOP_DIR", "")

		var stableDir, betaDir string
		if runtime.GOOS == "darwin" {
			stableDir = filepath.Join(home, "Library", "Application Support", "Signal")
			betaDir = filepath.Join(home, "Library", "Application Support", "Signal Beta")
		} else {
			stableDir = filepath.Join(home, ".config", "Signal")
			betaDir = filepath.Join(home, ".config", "Signal Beta")
		}
		if err := os.MkdirAll(filepath.Join(stableDir, "sql"), 0o700); err != nil {
			t.Fatalf("mkdir stable sql: %v", err)
		}
		if err := os.WriteFile(filepath.Join(stableDir, "config.json"), []byte(`{"key":"abc"}`), 0o600); err != nil {
			t.Fatalf("write stable config: %v", err)
		}
		if err := os.WriteFile(filepath.Join(stableDir, "sql", "db.sqlite"), []byte("stable-db"), 0o600); err != nil {
			t.Fatalf("write stable db: %v", err)
		}

		var copyCount int
		snapshotRetryHook = func(int) { copyCount++ }

		desktopNum := "+15550009999"
		runSignalDesktopHelper = func(_ context.Context, _, _, _ string, _ ...string) ([]byte, error) {
			return json.Marshal(signalDesktopExport{
				SelfNumber: desktopNum,
				Conversations: []signalDesktopConversationRow{{
					ID: "c1", Type: "private", ProfileFullName: "Alice", E164: "+15551234567", ActiveAt: 2000,
				}},
				Messages: []signalDesktopMessageRow{{
					ID: "m1", ConversationID: "c1", Type: "incoming", Body: "hi", SentAt: 2000, ReceivedAt: 2000, Source: "+15551234567",
				}},
			})
		}

		store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
		if err != nil {
			t.Fatalf("db.New: %v", err)
		}
		defer store.Close()

		pairedAccount := "+15550001111"
		incImp := &SignalDesktop{
			MyName:        "Me",
			Incremental:   true,
			SkipUnchanged: true,
			ResolveAccount: func() (string, bool) {
				return pairedAccount, true
			},
		}
		fullImp := &SignalDesktop{
			MyName:        "Me",
			SinceMS:       -1,
			SkipUnchanged: true,
			RetryFailed:   true,
			ResolveAccount: func() (string, bool) {
				return pairedAccount, true
			},
		}

		// Poll 1: mismatch copies once and returns error.
		if _, err := incImp.ImportFromDB(store); !errors.Is(err, errSignalProfileAccountMismatch) {
			t.Fatalf("poll 1 err = %v, want errSignalProfileAccountMismatch", err)
		}
		if copyCount != 1 {
			t.Fatalf("copyCount after poll 1 = %d, want 1", copyCount)
		}

		// Two subsequent 30s polls while unchanged must skip with 0 copies.
		for poll := 2; poll <= 3; poll++ {
			res, err := incImp.ImportFromDB(store)
			if err != nil {
				t.Fatalf("poll %d err = %v, want nil skip", poll, err)
			}
			if res.MessagesImported != 0 {
				t.Fatalf("poll %d res = %+v, want empty skip", poll, res)
			}
			if copyCount != 1 {
				t.Fatalf("copyCount after poll %d = %d, want 1 (0 new copies)", poll, copyCount)
			}
		}

		// 30m rescan (RetryFailed=true) retries every time even while files remain unchanged.
		if _, err := fullImp.ImportFromDB(store); !errors.Is(err, errSignalProfileAccountMismatch) {
			t.Fatalf("fullImp 1st err = %v, want mismatch", err)
		}
		if _, err := fullImp.ImportFromDB(store); !errors.Is(err, errSignalProfileAccountMismatch) {
			t.Fatalf("fullImp 2nd err = %v, want mismatch", err)
		}
		if copyCount != 3 {
			t.Fatalf("copyCount after two 30m rescans = %d, want 3", copyCount)
		}

		// Changing Signal Desktop files invalidates 30s poll cache.
		if err := os.WriteFile(filepath.Join(stableDir, "sql", "db.sqlite-wal"), []byte("wal-change"), 0o600); err != nil {
			t.Fatalf("write wal: %v", err)
		}
		if _, err := incImp.ImportFromDB(store); !errors.Is(err, errSignalProfileAccountMismatch) {
			t.Fatalf("poll after file change err = %v, want mismatch", err)
		}
		if copyCount != 4 {
			t.Fatalf("copyCount after file change = %d, want 4", copyCount)
		}

		// Adding a second profile changes the candidate list and invalidates 30s poll cache.
		if err := os.MkdirAll(filepath.Join(betaDir, "sql"), 0o700); err != nil {
			t.Fatalf("mkdir beta sql: %v", err)
		}
		if err := os.WriteFile(filepath.Join(betaDir, "config.json"), []byte(`{"key":"abc"}`), 0o600); err != nil {
			t.Fatalf("write beta config: %v", err)
		}
		if err := os.WriteFile(filepath.Join(betaDir, "sql", "db.sqlite"), []byte("beta-db"), 0o600); err != nil {
			t.Fatalf("write beta db: %v", err)
		}
		if _, err := incImp.ImportFromDB(store); !errors.Is(err, errSignalProfileAccountMismatch) {
			t.Fatalf("poll after profile list change err = %v, want mismatch", err)
		}
		if copyCount != 6 {
			t.Fatalf("copyCount after profile list change (both profiles tried) = %d, want 6", copyCount)
		}
		if _, err := incImp.ImportFromDB(store); err != nil || copyCount != 6 {
			t.Fatalf("idle poll after multi-profile mismatch should skip: copyCount=%d err=%v", copyCount, err)
		}

		// Changing OpenMessage paired account invalidates 30s poll cache and imports.
		pairedAccount = desktopNum
		res, err := incImp.ImportFromDB(store)
		if err != nil {
			t.Fatalf("poll after account change err = %v", err)
		}
		if res.MessagesImported != 1 {
			t.Fatalf("MessagesImported after account match = %d, want 1", res.MessagesImported)
		}
		if copyCount != 7 {
			t.Fatalf("copyCount after account match = %d, want 7", copyCount)
		}
	})

	t.Run("mid-copy failure caches pre-copy fingerprint and skips 30s polls until 30m retry", func(t *testing.T) {
		supportDir := t.TempDir()
		dbPath := filepath.Join(supportDir, "sql", "db.sqlite")
		if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
			t.Fatalf("mkdir sql: %v", err)
		}
		if err := os.WriteFile(filepath.Join(supportDir, "config.json"), []byte(`{"key":"abc"}`), 0o600); err != nil {
			t.Fatalf("write config: %v", err)
		}
		if err := os.WriteFile(dbPath, bytes.Repeat([]byte("a"), 256*1024), 0o600); err != nil {
			t.Fatalf("write db: %v", err)
		}

		var availCalls int
		failMidCopy := true
		tempDirAvailableBytesFn = func(string) (uint64, bool, error) {
			availCalls++
			// Call 1: resolveSnapshotCopyBudget (enough space). Call 2+: guard.beforeWrite drops below reserve.
			if failMidCopy && availCalls > 1 && availCalls%2 == 0 {
				return signalSnapshotMinFreeSpaceReserve / 2, true, nil
			}
			return 512 << 20, true, nil
		}
		runSignalDesktopHelper = func(_ context.Context, _, _, _ string, _ ...string) ([]byte, error) {
			return json.Marshal(signalDesktopExport{
				SelfNumber: "+15550001111",
				Conversations: []signalDesktopConversationRow{{
					ID: "c1", Type: "private", ProfileFullName: "Alice", E164: "+15551234567", ActiveAt: 2000,
				}},
				Messages: []signalDesktopMessageRow{{
					ID: "m1", ConversationID: "c1", Type: "incoming", Body: "hi", SentAt: 2000, ReceivedAt: 2000, Source: "+15551234567",
				}},
			})
		}

		store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
		if err != nil {
			t.Fatalf("db.New: %v", err)
		}
		defer store.Close()

		incImp := &SignalDesktop{SupportDir: supportDir, MyName: "Me", MyAddress: "+15550001111", Incremental: true, SkipUnchanged: true}
		fullImp := &SignalDesktop{SupportDir: supportDir, MyName: "Me", MyAddress: "+15550001111", SinceMS: -1, SkipUnchanged: true, RetryFailed: true}

		if _, err := incImp.ImportFromDB(store); err == nil {
			t.Fatal("expected mid-copy space guard error")
		}
		afterFirstFailCalls := availCalls
		for poll := 2; poll <= 3; poll++ {
			if _, err := incImp.ImportFromDB(store); err != nil {
				t.Fatalf("poll %d after mid-copy failure err = %v", poll, err)
			}
			if availCalls != afterFirstFailCalls {
				t.Fatalf("poll %d should skip copy after mid-copy failure: availCalls=%d want=%d", poll, availCalls, afterFirstFailCalls)
			}
		}

		// Once disk space recovers, 30m rescan (RetryFailed=true) retries and succeeds even with files unchanged.
		failMidCopy = false
		res, err := fullImp.ImportFromDB(store)
		if err != nil || res.MessagesImported != 1 {
			t.Fatalf("fullImp after mid-copy failure: res=%+v err=%v", res, err)
		}
	})

	t.Run("lock, cancel, and store-write errors still retry on the next 30s poll", func(t *testing.T) {
		supportDir := t.TempDir()
		dbPath := filepath.Join(supportDir, "sql", "db.sqlite")
		if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
			t.Fatalf("mkdir sql: %v", err)
		}
		if err := os.WriteFile(filepath.Join(supportDir, "config.json"), []byte(`{"key":"abc"}`), 0o600); err != nil {
			t.Fatalf("write config: %v", err)
		}
		if err := os.WriteFile(dbPath, []byte("db-bytes"), 0o600); err != nil {
			t.Fatalf("write db: %v", err)
		}

		store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
		if err != nil {
			t.Fatalf("db.New: %v", err)
		}
		defer store.Close()

		var helperCalls int
		runSignalDesktopHelper = func(_ context.Context, _, _, _ string, _ ...string) ([]byte, error) {
			helperCalls++
			return json.Marshal(signalDesktopExport{
				SelfNumber: "+15550001111",
				Conversations: []signalDesktopConversationRow{{
					ID: "c1", Type: "private", ProfileFullName: "Alice", E164: "+15551234567", ActiveAt: 2000,
				}},
				Messages: []signalDesktopMessageRow{{
					ID: "m1", ConversationID: "c1", Type: "incoming", Body: "hi", SentAt: 2000, ReceivedAt: 2000, Source: "+15551234567",
				}},
			})
		}

		// 1. Lock error retries on next poll.
		imp := &SignalDesktop{SupportDir: supportDir, MyName: "Me", MyAddress: "+15550001111", Incremental: true, SkipUnchanged: true, SkipIfLocked: true}
		signalDesktopImportLock <- struct{}{}
		_, err = imp.ImportFromDB(store)
		<-signalDesktopImportLock
		if !errors.Is(err, ErrSignalImportLocked) {
			t.Fatalf("expected ErrSignalImportLocked, got %v", err)
		}

		// 2. Context cancel retries on next poll.
		canceledCtx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := imp.ImportFromDBContext(canceledCtx, store); !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}

		// 3. Store-write error (result.Errors non-empty) retries on next poll.
		failWrite := true
		upsertImportedConversationFn = func(s *db.Store, c *db.Conversation) error {
			if failWrite {
				return errors.New("simulated sqlite write error")
			}
			return s.UpsertImportedConversation(c)
		}
		res, err := imp.ImportFromDB(store)
		if err != nil || len(res.Errors) == 0 {
			t.Fatalf("expected store write error in res.Errors, res=%+v err=%v", res, err)
		}
		failWrite = false
		beforeRetry := helperCalls
		res, err = imp.ImportFromDB(store)
		if err != nil || len(res.Errors) != 0 || helperCalls != beforeRetry+1 {
			t.Fatalf("expected retry after store-write error: res=%+v err=%v calls=%d->%d", res, err, beforeRetry, helperCalls)
		}
	})
}

func TestSignalDesktopLinuxKeyringFailureSkipsPollUntilFilesChange(t *testing.T) {
	setTestCacheDir(t, t.TempDir())
	supportDir := t.TempDir()
	dbPath := filepath.Join(supportDir, "sql", "db.sqlite")
	cfgPath := filepath.Join(supportDir, "config.json")
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		t.Fatalf("mkdir sql: %v", err)
	}
	if err := os.WriteFile(dbPath, []byte("db-bytes"), 0o600); err != nil {
		t.Fatalf("write db: %v", err)
	}

	wantKey := strings.Repeat("a1", 32)
	secret := []byte("unlocked-gnome-secret")
	encHex := encryptSignalTestKey(t, "v11", wantKey, secret, 1)
	if err := os.WriteFile(cfgPath, []byte(`{"encryptedKey":"`+encHex+`","safeStorageBackend":"gnome_libsecret"}`), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	origRunHelper := runSignalDesktopHelper
	origNodePath := signalDesktopNodePathFn
	origAddonPath := signalDesktopAddonPathFn
	origSQLKey := signalDesktopSQLKeyFn
	origWriteHelper := writeSignalDesktopHelperFn
	origRetryHook := snapshotRetryHook
	t.Cleanup(func() {
		runSignalDesktopHelper = origRunHelper
		signalDesktopNodePathFn = origNodePath
		signalDesktopAddonPathFn = origAddonPath
		signalDesktopSQLKeyFn = origSQLKey
		writeSignalDesktopHelperFn = origWriteHelper
		snapshotRetryHook = origRetryHook
	})
	signalDesktopNodePathFn = func() (string, error) { return "/usr/bin/node", nil }
	signalDesktopAddonPathFn = func() (string, error) { return "/tmp/addon.node", nil }
	signalDesktopSQLKeyFn = func(path string) (string, error) {
		return signalDesktopSQLKeyForOS("linux", path)
	}
	writeSignalDesktopHelperFn = func() (string, func(), error) { return "/tmp/helper.cjs", func() {}, nil }

	var lookupCalls int
	keyringLocked := true
	stubLinuxSecretLookup(t,
		func(file string) (string, error) {
			if file == "secret-tool" {
				return "/usr/bin/secret-tool", nil
			}
			return "", errors.New("not found")
		},
		func(_ context.Context, _ string, _ ...string) ([]byte, error) {
			lookupCalls++
			if keyringLocked {
				return nil, errors.New("keyring locked or prompt cancelled")
			}
			return secret, nil
		},
	)

	var copyCount int
	snapshotRetryHook = func(int) { copyCount++ }
	runSignalDesktopHelper = func(_ context.Context, _, _, key string, _ ...string) ([]byte, error) {
		if key != wantKey {
			return nil, fmt.Errorf("unexpected sql key %q", key)
		}
		return json.Marshal(signalDesktopExport{
			SelfNumber: "+15550001111",
			Conversations: []signalDesktopConversationRow{{
				ID: "c1", Type: "private", ProfileFullName: "Alice", E164: "+15551234567", ActiveAt: 2000,
			}},
			Messages: []signalDesktopMessageRow{{
				ID: "m1", ConversationID: "c1", Type: "incoming", Body: "unlocked", SentAt: 2000, ReceivedAt: 2000, Source: "+15551234567",
			}},
		})
	}

	store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatalf("db.New: %v", err)
	}
	defer store.Close()

	incImp := &SignalDesktop{SupportDir: supportDir, MyName: "Me", MyAddress: "+15550001111", Incremental: true, SkipUnchanged: true}
	fullImp := &SignalDesktop{SupportDir: supportDir, MyName: "Me", MyAddress: "+15550001111", SinceMS: -1, SkipUnchanged: true, RetryFailed: true}

	// Poll 1: fails Linux keyring lookup without copying DB.
	if _, err := incImp.ImportFromDB(store); err == nil {
		t.Fatal("expected locked keyring error")
	}
	if lookupCalls == 0 || copyCount != 0 {
		t.Fatalf("unexpected counts after poll 1: lookupCalls=%d copyCount=%d", lookupCalls, copyCount)
	}
	afterFirstPoll := lookupCalls

	// Polls 2 & 3 while Signal Desktop files remain unchanged must not call secret-tool again.
	for poll := 2; poll <= 3; poll++ {
		if _, err := incImp.ImportFromDB(store); err != nil {
			t.Fatalf("poll %d err = %v, want nil skip", poll, err)
		}
		if lookupCalls != afterFirstPoll {
			t.Fatalf("poll %d raised keyring lookup again: lookupCalls=%d want=%d", poll, lookupCalls, afterFirstPoll)
		}
	}

	// 30m rescan (RetryFailed=true) still retries even when files remain unchanged.
	if _, err := fullImp.ImportFromDB(store); err == nil {
		t.Fatal("expected locked keyring error on fullImp 1st")
	}
	beforeFullRetry := lookupCalls
	keyringLocked = false
	res, err := fullImp.ImportFromDB(store)
	if err != nil || res.MessagesImported != 1 || lookupCalls == beforeFullRetry {
		t.Fatalf("fullImp retry after keyring unlock: res=%+v err=%v lookups=%d->%d", res, err, beforeFullRetry, lookupCalls)
	}

	// Changing Signal Desktop files also wakes the 30s poll back up.
	if err := os.WriteFile(dbPath+"-wal", []byte("wal-updated"), 0o600); err != nil {
		t.Fatalf("write wal: %v", err)
	}
	beforeFileChange := lookupCalls
	res, err = incImp.ImportFromDB(store)
	if err != nil || lookupCalls == beforeFileChange || copyCount == 0 {
		t.Fatalf("expected 30s poll to retry after file change: res=%+v err=%v lookups=%d->%d copies=%d", res, err, beforeFileChange, lookupCalls, copyCount)
	}
}

func TestSignalDesktopFirstPollScansFullHistoryAfterLiveMessage(t *testing.T) {
	setTestCacheDir(t, t.TempDir())
	supportDir := t.TempDir()
	dbPath := filepath.Join(supportDir, "sql", "db.sqlite")
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		t.Fatalf("mkdir sql: %v", err)
	}
	if err := os.WriteFile(filepath.Join(supportDir, "config.json"), []byte(`{"key":"abc"}`), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	if err := os.WriteFile(dbPath, []byte("db-bytes"), 0o600); err != nil {
		t.Fatalf("write db: %v", err)
	}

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
	signalDesktopSQLKeyFn = func(string) (string, error) { return "test-key", nil }
	writeSignalDesktopHelperFn = func() (string, func(), error) { return "/tmp/helper.cjs", func() {}, nil }

	store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatalf("db.New: %v", err)
	}
	defer store.Close()

	// A live Signal message lands right after linking, BEFORE the first 30s poll runs.
	liveTS := int64(2_000_000)
	oldHistoryTS := int64(1_000_000) // Well older than liveTS - 5m (1_700_000)
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: "signal:+15551234567", Name: "Alice", SourcePlatform: "signal",
		LastMessageTS: liveTS, Participants: "[]",
	}); err != nil {
		t.Fatalf("UpsertConversation: %v", err)
	}
	if err := store.UpsertMessage(&db.Message{
		MessageID: "signal:live-first", ConversationID: "signal:+15551234567",
		SenderName: "Alice", SenderNumber: "+15551234567", Body: "live msg",
		TimestampMS: liveTS, Status: "received", SourcePlatform: "signal", SourceID: "live-first",
	}); err != nil {
		t.Fatalf("UpsertMessage: %v", err)
	}

	var seenSince []string
	var failOnce bool
	failOnce = true
	account := "+15550001111"
	runSignalDesktopHelper = func(_ context.Context, _, _, _ string, args ...string) ([]byte, error) {
		sinceArg := args[3]
		seenSince = append(seenSince, sinceArg)
		if failOnce {
			failOnce = false
			return nil, errors.New("transient export failure")
		}
		sinceVal, _ := strconv.ParseInt(sinceArg, 10, 64)
		var msgs []signalDesktopMessageRow
		if sinceVal <= oldHistoryTS {
			msgs = append(msgs, signalDesktopMessageRow{
				ID: "m-old", ConversationID: "c1", Type: "incoming", Body: "old history",
				SentAt: oldHistoryTS, ReceivedAt: oldHistoryTS, Source: "+15551234567",
			})
		}
		return json.Marshal(signalDesktopExport{
			SelfNumber: account,
			Conversations: []signalDesktopConversationRow{{
				ID: "c1", Type: "private", ProfileFullName: "Alice", E164: "+15551234567", ActiveAt: liveTS,
			}},
			Messages: msgs,
		})
	}

	incImp := &SignalDesktop{
		SupportDir:    supportDir,
		MyName:        "Me",
		Incremental:   true,
		SkipUnchanged: true,
		ResolveAccount: func() (string, bool) {
			return account, true
		},
	}

	// Failed attempt does not mark first sync complete.
	if _, err := incImp.ImportFromDB(store); err == nil {
		t.Fatal("expected transient export failure")
	}

	// After DB files update, retry still scans full history ("0") and imports old history.
	if err := os.WriteFile(dbPath+"-wal", []byte("wal-v1"), 0o600); err != nil {
		t.Fatalf("write wal: %v", err)
	}
	res, err := incImp.ImportFromDB(store)
	if err != nil {
		t.Fatalf("first successful poll err = %v", err)
	}
	if res.MessagesImported != 1 {
		t.Fatalf("expected old history imported on first successful poll, got %+v", res)
	}
	msgs, listErr := store.GetMessagesByConversation("signal:+15551234567", 10)
	if listErr != nil || len(msgs) != 2 {
		t.Fatalf("expected 2 messages (live + old history), got len=%d err=%v", len(msgs), listErr)
	}
	var sawOld bool
	for _, m := range msgs {
		if m.Body == "old history" && m.TimestampMS == oldHistoryTS {
			sawOld = true
		}
	}
	if !sawOld {
		t.Fatalf("expected old history message at %d in store, got %+v", oldHistoryTS, msgs)
	}

	// Subsequent poll after files change applies the 5-minute lookback window.
	if err := os.WriteFile(dbPath+"-wal", []byte("wal-v2"), 0o600); err != nil {
		t.Fatalf("write wal v2: %v", err)
	}
	if _, err := incImp.ImportFromDB(store); err != nil {
		t.Fatalf("second poll err = %v", err)
	}

	// Linking a different account scans full history ("0") again on its first poll.
	account = "+15550002222"
	if _, err := incImp.ImportFromDB(store); err != nil {
		t.Fatalf("new account first poll err = %v", err)
	}

	wantSince := []string{"0", "0", strconv.FormatInt(liveTS-5*60*1000, 10), "0"}
	if !slices.Equal(seenSince, wantSince) {
		t.Fatalf("seen since args = %v, want %v", seenSince, wantSince)
	}
}
