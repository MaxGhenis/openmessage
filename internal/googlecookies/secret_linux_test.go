//go:build linux

package googlecookies

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestLinuxNativeSupported(t *testing.T) {
	emptyProfile := t.TempDir()
	t.Setenv("OPENMESSAGE_CHROME_PROFILE", emptyProfile)
	if NativeSupported() {
		t.Fatal("NativeSupported() = true for empty profile, want false")
	}

	// Supports <profile>/Cookies as well as <profile>/Network/Cookies.
	if err := os.WriteFile(filepath.Join(emptyProfile, "Cookies"), []byte{}, 0o600); err != nil {
		t.Fatalf("write Cookies placeholder: %v", err)
	}
	if !NativeSupported() {
		t.Fatal("NativeSupported() = false when Cookies exists, want true")
	}
}

func TestLinuxDefaultChromeProfileDir(t *testing.T) {
	t.Run("defaults to google-chrome when no DB exists", func(t *testing.T) {
		home := t.TempDir()
		got := defaultChromeProfileDir(home)
		want := filepath.Join(home, ".config", "google-chrome", "Default")
		if got != want {
			t.Fatalf("defaultChromeProfileDir() = %q, want %q", got, want)
		}
	})

	t.Run("falls back to chromium when only chromium has cookies", func(t *testing.T) {
		home := t.TempDir()
		chromiumNet := filepath.Join(home, ".config", "chromium", "Default", "Network")
		if err := os.MkdirAll(chromiumNet, 0o700); err != nil {
			t.Fatalf("mkdir chromium: %v", err)
		}
		if err := os.WriteFile(filepath.Join(chromiumNet, "Cookies"), []byte{}, 0o600); err != nil {
			t.Fatalf("write chromium Cookies: %v", err)
		}
		got := defaultChromeProfileDir(home)
		want := filepath.Join(home, ".config", "chromium", "Default")
		if got != want {
			t.Fatalf("defaultChromeProfileDir() = %q, want %q", got, want)
		}
	})

	t.Run("prefers google-chrome over chromium when both have cookies", func(t *testing.T) {
		home := t.TempDir()
		for _, browser := range []string{"google-chrome", "chromium"} {
			dir := filepath.Join(home, ".config", browser, "Default", "Network")
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatalf("mkdir %s: %v", browser, err)
			}
			if err := os.WriteFile(filepath.Join(dir, "Cookies"), []byte{}, 0o600); err != nil {
				t.Fatalf("write %s Cookies: %v", browser, err)
			}
		}
		got := defaultChromeProfileDir(home)
		want := filepath.Join(home, ".config", "google-chrome", "Default")
		if got != want {
			t.Fatalf("defaultChromeProfileDir() = %q, want %q", got, want)
		}
	})
}

func TestCollectLinuxChromeSecrets(t *testing.T) {
	t.Run("collects libsecret, kwallet, and peanuts fallback in order", func(t *testing.T) {
		deps := linuxSecretReaderDeps{
			lookPath: func(bin string) (string, error) {
				return "/usr/bin/" + bin, nil
			},
			runCommand: func(_ context.Context, name string, args ...string) ([]byte, error) {
				joined := strings.Join(args, " ")
				switch {
				case name == "/usr/bin/secret-tool" && strings.Contains(joined, "application chrome"):
					return []byte("gnome-chrome-secret\n"), nil
				case name == "/usr/bin/secret-tool" && strings.Contains(joined, "application chromium"):
					return []byte("gnome-chromium-secret\r\n"), nil
				case name == "/usr/bin/kwallet-query":
					return []byte("kwallet-secret\n"), nil
				default:
					return nil, errors.New("unexpected command")
				}
			},
		}

		got, err := collectLinuxChromeSecrets(context.Background(), deps)
		if err != nil {
			t.Fatalf("collectLinuxChromeSecrets(): %v", err)
		}
		want := [][]byte{
			[]byte("gnome-chrome-secret"),
			[]byte("gnome-chromium-secret"),
			[]byte("kwallet-secret"),
			[]byte("peanuts"),
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("secrets = %q, want %q", got, want)
		}
	})

	t.Run("falls back to peanuts when keyring tools are absent or fail", func(t *testing.T) {
		deps := linuxSecretReaderDeps{
			lookPath: func(string) (string, error) {
				return "", errors.New("not found")
			},
			runCommand: func(context.Context, string, ...string) ([]byte, error) {
				t.Fatal("runCommand should not be called when binaries are absent")
				return nil, nil
			},
		}

		got, err := collectLinuxChromeSecrets(context.Background(), deps)
		if err != nil {
			t.Fatalf("collectLinuxChromeSecrets(): %v", err)
		}
		want := [][]byte{[]byte("peanuts")}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("secrets = %q, want %q", got, want)
		}
	})

	t.Run("deduplicates identical secrets while keeping order", func(t *testing.T) {
		deps := linuxSecretReaderDeps{
			lookPath: func(bin string) (string, error) {
				return "/usr/bin/" + bin, nil
			},
			runCommand: func(_ context.Context, name string, _ ...string) ([]byte, error) {
				if name == "/usr/bin/secret-tool" {
					return []byte("shared-secret\n"), nil
				}
				return nil, errors.New("kwallet closed")
			},
		}

		got, err := collectLinuxChromeSecrets(context.Background(), deps)
		if err != nil {
			t.Fatalf("collectLinuxChromeSecrets(): %v", err)
		}
		want := [][]byte{[]byte("shared-secret"), []byte("peanuts")}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("secrets = %q, want %q", got, want)
		}
	})

	t.Run("returns context error on cancellation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := collectLinuxChromeSecrets(ctx, defaultLinuxSecretReaderDeps())
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
	})
}

func TestLinuxRefreshWithStatsUsesPeanutsFallbackWithoutKeyring(t *testing.T) {
	// Ensure no keyring binaries are discovered on PATH, exercising the
	// headless/XFCE v10 "peanuts" path end-to-end through RefreshWithStats.
	t.Setenv("PATH", t.TempDir())

	profile := filepath.Join(t.TempDir(), "Default")
	if err := os.MkdirAll(filepath.Join(profile, "Network"), 0o700); err != nil {
		t.Fatalf("mkdir profile: %v", err)
	}
	key := DeriveKey([]byte("peanuts"), 1)
	rows := make([]dbCookie, 0, len(requiredCookies)+1)
	for _, req := range requiredCookies {
		rows = append(rows, dbCookie{req.host, req.name, encryptCookie(t, "linux-"+req.name, req.host, key, true)})
	}
	rows = append(rows, dbCookie{"messages.google.com", "OSID", encryptCookie(t, "linux-OSID", "messages.google.com", key, true)})
	writeCookieDB(t, filepath.Join(profile, "Network", "Cookies"), rows)

	t.Setenv("OPENMESSAGE_CHROME_PROFILE", profile)
	if !NativeSupported() {
		t.Fatal("NativeSupported() = false, want true")
	}

	sessionPath := filepath.Join(t.TempDir(), "session.json")
	if err := os.WriteFile(sessionPath, []byte(`{"auth_data":{"cookies":{"SID":"stale"}}}`), 0o600); err != nil {
		t.Fatalf("write session: %v", err)
	}

	stats, err := RefreshWithStats(context.Background(), profile, sessionPath)
	if err != nil {
		t.Fatalf("RefreshWithStats(): %v", err)
	}
	if stats.Cookies != 6 || stats.Changed != 6 {
		t.Fatalf("stats = %+v, want {Cookies: 6, Changed: 6}", stats)
	}

	raw, err := os.ReadFile(sessionPath)
	if err != nil {
		t.Fatalf("read session: %v", err)
	}
	var parsed struct {
		AuthData struct {
			Cookies map[string]string `json:"cookies"`
		} `json:"auth_data"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("unmarshal session: %v", err)
	}
	if parsed.AuthData.Cookies["SID"] != "linux-SID" || parsed.AuthData.Cookies["OSID"] != "linux-OSID" {
		t.Fatalf("unexpected cookies written: %v", parsed.AuthData.Cookies)
	}
}
