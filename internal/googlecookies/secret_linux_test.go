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
	"time"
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

	// Unsupported browser must report unsupported even when OPENMESSAGE_CHROME_PROFILE points to a real DB.
	t.Setenv(ChromeBrowserEnv, "untrusted-service")
	if NativeSupported() {
		t.Fatal("NativeSupported() = true for unsupported browser")
	}
	t.Setenv(ChromeBrowserEnv, "arc")
	if NativeSupported() {
		t.Fatal("NativeSupported() = true for macOS-only browser arc on linux")
	}
}

func TestLinuxDefaultChromeProfileDir(t *testing.T) {
	t.Run("defaults to google-chrome when no DB exists", func(t *testing.T) {
		t.Setenv("XDG_CONFIG_HOME", "")
		home := t.TempDir()
		got := defaultChromeProfileDir(home)
		want := filepath.Join(home, ".config", "google-chrome", "Default")
		if got != want {
			t.Fatalf("defaultChromeProfileDir() = %q, want %q", got, want)
		}
	})

	t.Run("respects XDG_CONFIG_HOME", func(t *testing.T) {
		xdg := t.TempDir()
		t.Setenv("XDG_CONFIG_HOME", xdg)
		home := t.TempDir()
		dir := filepath.Join(xdg, "chromium", "Default", "Network")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("mkdir xdg chromium: %v", err)
		}
		if err := os.WriteFile(filepath.Join(dir, "Cookies"), []byte{}, 0o600); err != nil {
			t.Fatalf("write xdg Cookies: %v", err)
		}
		got := defaultChromeProfileDir(home)
		want := filepath.Join(xdg, "chromium", "Default")
		if got != want {
			t.Fatalf("defaultChromeProfileDir() = %q, want %q", got, want)
		}
	})

	t.Run("falls back to chromium when only chromium has cookies", func(t *testing.T) {
		t.Setenv("XDG_CONFIG_HOME", "")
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

	t.Run("falls back to snap and flatpak chromium paths", func(t *testing.T) {
		t.Setenv("XDG_CONFIG_HOME", "")
		home := t.TempDir()
		snapDir := filepath.Join(home, "snap", "chromium", "common", "chromium", "Default", "Network")
		if err := os.MkdirAll(snapDir, 0o700); err != nil {
			t.Fatalf("mkdir snap chromium: %v", err)
		}
		if err := os.WriteFile(filepath.Join(snapDir, "Cookies"), []byte{}, 0o600); err != nil {
			t.Fatalf("write snap Cookies: %v", err)
		}
		got := defaultChromeProfileDir(home)
		want := filepath.Join(home, "snap", "chromium", "common", "chromium", "Default")
		if got != want {
			t.Fatalf("defaultChromeProfileDir() = %q, want %q", got, want)
		}
	})

	t.Run("scans Profile directories across beta, unstable, snap, flatpak, and glob-metachar HOME", func(t *testing.T) {
		t.Setenv("XDG_CONFIG_HOME", "")
		cases := []struct {
			name string
			rel  []string
		}{
			{name: "google-chrome-beta", rel: []string{".config", "google-chrome-beta", "Profile 2"}},
			{name: "google-chrome-unstable", rel: []string{".config", "google-chrome-unstable", "Profile 3"}},
			{name: "snap", rel: []string{"snap", "chromium", "common", "chromium", "Profile 4"}},
			{name: "flatpak chrome", rel: []string{".var", "app", "com.google.Chrome", "config", "google-chrome", "Profile 5"}},
			{name: "flatpak chromium", rel: []string{".var", "app", "org.chromium.Chromium", "config", "chromium", "Profile 6"}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				home := filepath.Join(t.TempDir(), "home[1]")
				dir := filepath.Join(append([]string{home}, tc.rel...)...)
				if err := os.MkdirAll(filepath.Join(dir, "Network"), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "Network", "Cookies"), []byte{}, 0o600); err != nil {
					t.Fatal(err)
				}
				if got := defaultChromeProfileDir(home); got != dir {
					t.Fatalf("defaultChromeProfileDir() = %q, want %q", got, dir)
				}
			})
		}
	})

	t.Run("DefaultChromeProfile uses absolute XDG_CONFIG_HOME even if HOME is unset", func(t *testing.T) {
		xdg := t.TempDir()
		t.Setenv("HOME", "")
		t.Setenv("XDG_CONFIG_HOME", xdg)
		t.Setenv("OPENMESSAGE_CHROME_PROFILE", "")
		dir := filepath.Join(xdg, "google-chrome", "Default", "Network")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "Cookies"), []byte{}, 0o600); err != nil {
			t.Fatal(err)
		}
		want := filepath.Join(xdg, "google-chrome", "Default")
		if got := DefaultChromeProfile(); got != want {
			t.Fatalf("DefaultChromeProfile() = %q, want %q", got, want)
		}
	})

	t.Run("ignores relative XDG_CONFIG_HOME", func(t *testing.T) {
		t.Setenv("XDG_CONFIG_HOME", "relative/config")
		home := t.TempDir()
		dir := filepath.Join(home, ".config", "chromium", "Default", "Network")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("mkdir chromium: %v", err)
		}
		if err := os.WriteFile(filepath.Join(dir, "Cookies"), []byte{}, 0o600); err != nil {
			t.Fatalf("write Cookies: %v", err)
		}
		got := defaultChromeProfileDir(home)
		want := filepath.Join(home, ".config", "chromium", "Default")
		if got != want {
			t.Fatalf("defaultChromeProfileDir() = %q, want %q", got, want)
		}
	})

	t.Run("scans Profile directories when Default has no cookies", func(t *testing.T) {
		t.Setenv("XDG_CONFIG_HOME", "")
		home := t.TempDir()
		p1 := filepath.Join(home, ".config", "chromium", "Profile 1", "Network")
		if err := os.MkdirAll(p1, 0o700); err != nil {
			t.Fatalf("mkdir Profile 1: %v", err)
		}
		if err := os.WriteFile(filepath.Join(p1, "Cookies"), []byte{}, 0o600); err != nil {
			t.Fatalf("write Cookies: %v", err)
		}
		got := defaultChromeProfileDir(home)
		want := filepath.Join(home, ".config", "chromium", "Profile 1")
		if got != want {
			t.Fatalf("defaultChromeProfileDir() = %q, want %q", got, want)
		}
	})

	t.Run("ResolveChromeProfile finds Profile across installed browsers when env unset", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("XDG_CONFIG_HOME", "")
		t.Setenv("OPENMESSAGE_CHROME_PROFILE", "")

		chromeDef := filepath.Join(home, ".config", "google-chrome", "Default", "Network")
		chromiumP1 := filepath.Join(home, ".config", "chromium", "Profile 1", "Network")
		for _, dir := range []string{chromeDef, chromiumP1} {
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "Cookies"), []byte{}, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		got := ResolveChromeProfile("Profile 1", DefaultChromeProfile())
		want := filepath.Join(home, ".config", "chromium", "Profile 1")
		if got != want {
			t.Fatalf("ResolveChromeProfile(Profile 1) = %q, want %q", got, want)
		}
	})

	t.Run("prefers google-chrome over chromium when both have cookies", func(t *testing.T) {
		t.Setenv("XDG_CONFIG_HOME", "")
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

	t.Run("respects allowlisted OPENMESSAGE_CHROME_BROWSER on linux", func(t *testing.T) {
		t.Setenv("XDG_CONFIG_HOME", "")
		home := t.TempDir()
		for _, tc := range []struct {
			browser string
			wantRel string
		}{
			{browser: "brave", wantRel: filepath.Join(".config", "BraveSoftware", "Brave-Browser", "Default")},
			{browser: "edge", wantRel: filepath.Join(".config", "microsoft-edge", "Default")},
			{browser: "vivaldi", wantRel: filepath.Join(".config", "vivaldi", "Default")},
		} {
			t.Setenv(ChromeBrowserEnv, tc.browser)
			want := filepath.Join(home, tc.wantRel)
			if got := defaultChromeProfileDir(home); got != want {
				t.Fatalf("%s defaultChromeProfileDir() = %q, want %q", tc.browser, got, want)
			}
		}
		t.Setenv(ChromeBrowserEnv, "arc")
		if got := defaultChromeProfileDir(home); got != "" {
			t.Fatalf("arc defaultChromeProfileDir() = %q, want empty on linux", got)
		}
	})

	t.Run("ignores symlinked profile directories during auto-discovery", func(t *testing.T) {
		t.Setenv("XDG_CONFIG_HOME", "")
		t.Setenv(ChromeBrowserEnv, "")
		home := t.TempDir()
		outside := t.TempDir()
		if err := os.MkdirAll(filepath.Join(outside, "Network"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(outside, "Network", "Cookies"), []byte("db"), 0o600); err != nil {
			t.Fatal(err)
		}
		chromeBase := filepath.Join(home, ".config", "google-chrome")
		if err := os.MkdirAll(chromeBase, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(chromeBase, "Default")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(chromeBase, "Profile 1")); err != nil {
			t.Fatal(err)
		}
		// Real chromium profile should win over symlinked google-chrome profiles.
		realChromium := filepath.Join(home, ".config", "chromium", "Default", "Network")
		if err := os.MkdirAll(realChromium, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(realChromium, "Cookies"), []byte("db"), 0o600); err != nil {
			t.Fatal(err)
		}
		want := filepath.Join(home, ".config", "chromium", "Default")
		if got := defaultChromeProfileDir(home); got != want {
			t.Fatalf("defaultChromeProfileDir() = %q, want %q", got, want)
		}
	})
}

func TestCollectLinuxChromeSecrets(t *testing.T) {
	t.Run("collects libsecret, kwallet chrome and chromium, and peanuts fallback in order", func(t *testing.T) {
		t.Setenv("OPENMESSAGE_KWALLET_FOLDER", "")
		t.Setenv("OPENMESSAGE_KWALLET_ENTRY", "")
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
				case name == "/usr/bin/kwallet-query" && strings.Contains(joined, "Chrome Keys"):
					return []byte("kwallet-chrome-secret\n"), nil
				case name == "/usr/bin/kwallet-query" && strings.Contains(joined, "Chromium Keys"):
					return []byte("kwallet-chromium-secret\n"), nil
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
			[]byte("kwallet-chrome-secret"),
			[]byte("kwallet-chromium-secret"),
			[]byte("peanuts"),
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("secrets = %q, want %q", got, want)
		}
	})

	t.Run("uses explicit kwallet folder override without querying default chromium entry", func(t *testing.T) {
		t.Setenv("OPENMESSAGE_KWALLET_FOLDER", "Custom Keys")
		t.Setenv("OPENMESSAGE_KWALLET_ENTRY", "")
		var kwalletCalls []string
		deps := linuxSecretReaderDeps{
			lookPath: func(bin string) (string, error) {
				if bin == "kwallet-query" {
					return "/usr/bin/kwallet-query", nil
				}
				return "", errors.New("not found")
			},
			runCommand: func(_ context.Context, _ string, args ...string) ([]byte, error) {
				kwalletCalls = append(kwalletCalls, strings.Join(args, " "))
				return []byte("custom-kwallet-secret\n"), nil
			},
		}

		got, err := collectLinuxChromeSecrets(context.Background(), deps)
		if err != nil {
			t.Fatalf("collectLinuxChromeSecrets(): %v", err)
		}
		if len(kwalletCalls) != 1 || !strings.Contains(kwalletCalls[0], "Custom Keys") {
			t.Fatalf("kwallet calls = %q, want single Custom Keys query", kwalletCalls)
		}
		want := [][]byte{[]byte("custom-kwallet-secret"), []byte("peanuts")}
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

	t.Run("uses explicit kwallet entry and wallet overrides", func(t *testing.T) {
		t.Setenv("OPENMESSAGE_KWALLET", "workwallet")
		t.Setenv("OPENMESSAGE_KWALLET_FOLDER", "")
		t.Setenv("OPENMESSAGE_KWALLET_ENTRY", "Custom Entry")
		var kwalletCalls []string
		deps := linuxSecretReaderDeps{
			lookPath: func(bin string) (string, error) {
				if bin == "kwallet-query" {
					return "/usr/bin/kwallet-query", nil
				}
				return "", errors.New("not found")
			},
			runCommand: func(_ context.Context, _ string, args ...string) ([]byte, error) {
				kwalletCalls = append(kwalletCalls, strings.Join(args, " "))
				return []byte("entry-secret\n"), nil
			},
		}

		got, err := collectLinuxChromeSecrets(context.Background(), deps)
		if err != nil {
			t.Fatalf("collectLinuxChromeSecrets(): %v", err)
		}
		if len(kwalletCalls) != 1 || !strings.Contains(kwalletCalls[0], "--folder Chrome Keys --read-password Custom Entry workwallet") {
			t.Fatalf("kwallet calls = %q, want Chrome Keys + Custom Entry + workwallet", kwalletCalls)
		}
		want := [][]byte{[]byte("entry-secret"), []byte("peanuts")}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("secrets = %q, want %q", got, want)
		}
	})

	t.Run("scopes keyring lookup to allowlisted OPENMESSAGE_CHROME_BROWSER and rejects unsupported", func(t *testing.T) {
		t.Setenv("OPENMESSAGE_KWALLET_FOLDER", "")
		t.Setenv("OPENMESSAGE_KWALLET_ENTRY", "")
		t.Setenv("OPENMESSAGE_KWALLET", "kdewallet")
		t.Setenv(ChromeBrowserEnv, "brave")
		var calls []string
		deps := linuxSecretReaderDeps{
			lookPath: func(bin string) (string, error) { return "/usr/bin/" + bin, nil },
			runCommand: func(_ context.Context, name string, args ...string) ([]byte, error) {
				calls = append(calls, name+" "+strings.Join(args, " "))
				return []byte("brave-secret\n"), nil
			},
		}
		got, err := collectLinuxChromeSecrets(context.Background(), deps)
		if err != nil {
			t.Fatalf("collectLinuxChromeSecrets(brave): %v", err)
		}
		want := [][]byte{[]byte("brave-secret"), []byte("peanuts")}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("secrets = %q, want %q", got, want)
		}
		if len(calls) != 2 || !strings.Contains(calls[0], "application brave") || !strings.Contains(calls[1], "Brave Keys") {
			t.Fatalf("unexpected brave keyring calls: %q", calls)
		}

		t.Setenv(ChromeBrowserEnv, "untrusted")
		if _, err := collectLinuxChromeSecrets(context.Background(), deps); err == nil || !strings.Contains(err.Error(), "unsupported "+ChromeBrowserEnv) {
			t.Fatalf("collectLinuxChromeSecrets(untrusted) err = %v, want unsupported error", err)
		}
		t.Setenv(ChromeBrowserEnv, "arc")
		if _, err := collectLinuxChromeSecrets(context.Background(), deps); err == nil || !strings.Contains(err.Error(), "not supported on linux") {
			t.Fatalf("collectLinuxChromeSecrets(arc) err = %v, want not supported on linux", err)
		}
	})

	t.Run("resolves configured KDE network wallet from kwalletrc and dbus", func(t *testing.T) {
		xdg := t.TempDir()
		t.Setenv("XDG_CONFIG_HOME", xdg)
		t.Setenv("OPENMESSAGE_KWALLET", "")
		t.Setenv("OPENMESSAGE_KWALLET_FOLDER", "")
		t.Setenv("OPENMESSAGE_KWALLET_ENTRY", "")
		t.Setenv(ChromeBrowserEnv, "")

		rcContent := "[Wallet]\nEnabled=true\nDefault Wallet=primary-wallet\n"
		if err := os.WriteFile(filepath.Join(xdg, "kwalletrc"), []byte(rcContent), 0o600); err != nil {
			t.Fatal(err)
		}
		var kwalletArgs string
		deps := linuxSecretReaderDeps{
			lookPath: func(bin string) (string, error) {
				if bin == "kwallet-query" {
					return "/usr/bin/kwallet-query", nil
				}
				return "", errors.New("not found")
			},
			runCommand: func(_ context.Context, _ string, args ...string) ([]byte, error) {
				kwalletArgs = strings.Join(args, " ")
				return []byte("rc-secret\n"), nil
			},
		}
		if _, err := collectLinuxChromeSecrets(context.Background(), deps); err != nil {
			t.Fatal(err)
		}
		if !strings.HasSuffix(kwalletArgs, " primary-wallet") {
			t.Fatalf("kwallet-query args = %q, want trailing primary-wallet from kwalletrc", kwalletArgs)
		}

		// When kwalletrc has no Default Wallet, fall back to gdbus networkWallet().
		if err := os.Remove(filepath.Join(xdg, "kwalletrc")); err != nil {
			t.Fatal(err)
		}
		deps.lookPath = func(bin string) (string, error) {
			if bin == "kwallet-query" || bin == "gdbus" {
				return "/usr/bin/" + bin, nil
			}
			return "", errors.New("not found")
		}
		deps.runCommand = func(_ context.Context, name string, args ...string) ([]byte, error) {
			if name == "/usr/bin/gdbus" {
				return []byte("('dbus-wallet',)\n"), nil
			}
			kwalletArgs = strings.Join(args, " ")
			return []byte("dbus-secret\n"), nil
		}
		if _, err := collectLinuxChromeSecrets(context.Background(), deps); err != nil {
			t.Fatal(err)
		}
		if !strings.HasSuffix(kwalletArgs, " dbus-wallet") {
			t.Fatalf("kwallet-query args = %q, want trailing dbus-wallet from gdbus", kwalletArgs)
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

func TestDefaultLinuxSecretReaderDepsSubprocessAndWaitDelay(t *testing.T) {
	binDir := t.TempDir()
	secretTool := filepath.Join(binDir, "secret-tool")
	if err := os.WriteFile(secretTool, []byte("#!/bin/sh\necho \"stub-$5\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	kwallet := filepath.Join(binDir, "kwallet-query")
	// Spawn a pipe-holding grandchild when OPENMESSAGE_HANG_KWALLET=1 to prove WaitDelay bounds wait.
	if err := os.WriteFile(kwallet, []byte("#!/bin/sh\nif [ \"$OPENMESSAGE_HANG_KWALLET\" = \"1\" ]; then\n  sleep 30 &\n  wait\nfi\necho \"kwallet-stub\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}

	t.Run("invokes secret-tool and kwallet-query subprocesses", func(t *testing.T) {
		t.Setenv("PATH", binDir)
		t.Setenv("OPENMESSAGE_KWALLET_FOLDER", "Chrome Keys")
		t.Setenv("OPENMESSAGE_KWALLET_ENTRY", "Chrome Safe Storage")

		got, err := chromeSafeStorageSecrets(context.Background())
		if err != nil {
			t.Fatalf("chromeSafeStorageSecrets(): %v", err)
		}
		want := [][]byte{
			[]byte("stub-chrome"),
			[]byte("stub-chromium"),
			[]byte("kwallet-stub"),
			[]byte("peanuts"),
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("secrets = %q, want %q", got, want)
		}
	})

	t.Run("WaitDelay bounds runCommand when grandchild holds stdout", func(t *testing.T) {
		t.Setenv("OPENMESSAGE_HANG_KWALLET", "1")
		deps := defaultLinuxSecretReaderDeps()
		ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
		defer cancel()
		start := time.Now()
		_, runErr := deps.runCommand(ctx, kwallet, "--folder", "Chrome Keys", "--read-password", "Chrome Safe Storage", "kdewallet")
		if runErr == nil {
			t.Fatal("expected error from canceled hanging kwallet stub")
		}
		if elapsed := time.Since(start); elapsed > 3*time.Second {
			t.Fatalf("runCommand took %v, expected WaitDelay to bound return", elapsed)
		}
	})
}
