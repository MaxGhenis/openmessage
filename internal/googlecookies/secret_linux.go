//go:build linux

package googlecookies

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const (
	linuxKeyringLookupTimeout = 3 * time.Second
	linuxKeyringWaitDelay     = 500 * time.Millisecond
)

// NativeSupported reports whether this build can refresh cookies without an
// external script: Linux with a readable Chrome or Chromium profile present.
func NativeSupported() bool {
	return cookieDBPath(DefaultChromeProfile()) != ""
}

func linuxBrowserUserDataDirs(home string) []string {
	var dirs []string
	configDir := strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME"))
	if configDir == "" || !filepath.IsAbs(configDir) {
		if home != "" {
			configDir = filepath.Join(home, ".config")
		} else {
			configDir = ""
		}
	}
	if configDir != "" {
		dirs = append(dirs,
			filepath.Join(configDir, "google-chrome"),
			filepath.Join(configDir, "chromium"),
			filepath.Join(configDir, "google-chrome-beta"),
			filepath.Join(configDir, "google-chrome-unstable"),
		)
	}
	if home != "" {
		dirs = append(dirs,
			filepath.Join(home, "snap", "chromium", "common", "chromium"),
			filepath.Join(home, ".var", "app", "com.google.Chrome", "config", "google-chrome"),
			filepath.Join(home, ".var", "app", "org.chromium.Chromium", "config", "chromium"),
		)
	}
	return dirs
}

func defaultChromeProfileDir(home string) string {
	bases := linuxBrowserUserDataDirs(home)
	if len(bases) == 0 {
		return ""
	}
	for _, base := range bases {
		def := filepath.Join(base, "Default")
		if cookieDBPath(def) != "" {
			return def
		}
	}
	for _, base := range bases {
		entries, err := os.ReadDir(base)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if !entry.IsDir() || !strings.HasPrefix(entry.Name(), "Profile ") {
				continue
			}
			candidate := filepath.Join(base, entry.Name())
			if cookieDBPath(candidate) != "" {
				return candidate
			}
		}
	}
	for _, base := range bases {
		if info, err := os.Stat(base); err == nil && info.IsDir() {
			return filepath.Join(base, "Default")
		}
	}
	return filepath.Join(bases[0], "Default")
}

func resolvePlatformProfileDir(arg, defaultProfile string) string {
	direct := filepath.Join(filepath.Dir(filepath.Clean(defaultProfile)), arg)
	if cookieDBPath(direct) != "" {
		return direct
	}
	home, err := os.UserHomeDir()
	if err != nil {
		home = ""
	}
	for _, base := range linuxBrowserUserDataDirs(home) {
		candidate := filepath.Join(base, arg)
		if cookieDBPath(candidate) != "" {
			return candidate
		}
	}
	return direct
}

type linuxSecretReaderDeps struct {
	lookPath   func(string) (string, error)
	runCommand func(context.Context, string, ...string) ([]byte, error)
}

func defaultLinuxSecretReaderDeps() linuxSecretReaderDeps {
	return linuxSecretReaderDeps{
		lookPath: exec.LookPath,
		runCommand: func(ctx context.Context, name string, args ...string) ([]byte, error) {
			lookupCtx, cancel := context.WithTimeout(ctx, linuxKeyringLookupTimeout)
			defer cancel()
			cmd := exec.CommandContext(lookupCtx, name, args...)
			cmd.WaitDelay = linuxKeyringWaitDelay
			return cmd.Output()
		},
	}
}

func chromeSafeStorageSecrets(ctx context.Context) ([][]byte, error) {
	return collectLinuxChromeSecrets(ctx, defaultLinuxSecretReaderDeps())
}

type kwalletTarget struct {
	folder string
	entry  string
}

func kwalletTargets() []kwalletTarget {
	folder := strings.TrimSpace(os.Getenv("OPENMESSAGE_KWALLET_FOLDER"))
	entry := strings.TrimSpace(os.Getenv("OPENMESSAGE_KWALLET_ENTRY"))
	if folder != "" || entry != "" {
		if folder == "" {
			folder = "Chrome Keys"
		}
		if entry == "" {
			entry = "Chrome Safe Storage"
		}
		return []kwalletTarget{{folder: folder, entry: entry}}
	}
	return []kwalletTarget{
		{folder: "Chrome Keys", entry: "Chrome Safe Storage"},
		{folder: "Chromium Keys", entry: "Chromium Safe Storage"},
	}
}

// collectLinuxChromeSecrets gathers candidate Chrome Safe Storage secrets on
// Linux without logging values: GNOME Keyring / libsecret (chrome & chromium),
// KWallet (kwallet-query for Chrome & Chromium), and Chrome's built-in v10
// "peanuts" fallback for headless/XFCE/no-keyring environments.
func collectLinuxChromeSecrets(ctx context.Context, deps linuxSecretReaderDeps) ([][]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	var secrets [][]byte
	if path, err := deps.lookPath("secret-tool"); err == nil && path != "" {
		for _, app := range []string{"chrome", "chromium"} {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			out, err := deps.runCommand(
				ctx,
				path,
				"lookup",
				"xdg:schema", "chrome_libsecret_os_crypt_password_v2",
				"application", app,
			)
			if err == nil {
				if secret := bytes.TrimRight(out, "\r\n"); len(secret) > 0 {
					secrets = append(secrets, secret)
				}
			}
		}
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if path, err := deps.lookPath("kwallet-query"); err == nil && path != "" {
		wallet := envOrDefault("OPENMESSAGE_KWALLET", "kdewallet")
		for _, target := range kwalletTargets() {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			out, err := deps.runCommand(
				ctx,
				path,
				"--folder", target.folder,
				"--read-password", target.entry,
				wallet,
			)
			if err == nil {
				if secret := bytes.TrimRight(out, "\r\n"); len(secret) > 0 {
					secrets = append(secrets, secret)
				}
			}
		}
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Chrome uses "peanuts" (v10, PBKDF2 1 iteration) when no desktop keyring
	// backend is active (XFCE, headless, containers, or --password-store=basic).
	secrets = append(secrets, []byte("peanuts"))
	return deduplicateSecrets(secrets), nil
}

func envOrDefault(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}
