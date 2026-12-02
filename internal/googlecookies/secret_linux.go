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

const linuxKeyringLookupTimeout = 3 * time.Second

// NativeSupported reports whether this build can refresh cookies without an
// external script: Linux with a readable Chrome or Chromium profile present.
func NativeSupported() bool {
	return cookieDBPath(DefaultChromeProfile()) != ""
}

func defaultChromeProfileDir(home string) string {
	candidates := []string{
		filepath.Join(home, ".config", "google-chrome", "Default"),
		filepath.Join(home, ".config", "chromium", "Default"),
		filepath.Join(home, ".config", "google-chrome-beta", "Default"),
		filepath.Join(home, ".config", "google-chrome-unstable", "Default"),
	}
	for _, dir := range candidates {
		if cookieDBPath(dir) != "" {
			return dir
		}
	}
	return candidates[0]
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
			return exec.CommandContext(lookupCtx, name, args...).Output()
		},
	}
}

func chromeSafeStorageSecrets(ctx context.Context) ([][]byte, error) {
	return collectLinuxChromeSecrets(ctx, defaultLinuxSecretReaderDeps())
}

// collectLinuxChromeSecrets gathers candidate Chrome Safe Storage secrets on
// Linux without logging values: GNOME Keyring / libsecret (chrome & chromium),
// KWallet (kwallet-query), and Chrome's built-in v10 "peanuts" fallback for
// headless/XFCE/no-keyring environments.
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
		folder := envOrDefault("OPENMESSAGE_KWALLET_FOLDER", "Chrome Keys")
		entry := envOrDefault("OPENMESSAGE_KWALLET_ENTRY", "Chrome Safe Storage")
		out, err := deps.runCommand(
			ctx,
			path,
			"--folder", folder,
			"--read-password", entry,
			wallet,
		)
		if err == nil {
			if secret := bytes.TrimRight(out, "\r\n"); len(secret) > 0 {
				secrets = append(secrets, secret)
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
