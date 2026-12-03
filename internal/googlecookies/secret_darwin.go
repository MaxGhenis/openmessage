//go:build darwin

package googlecookies

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
)

// runKeychainLookup reads the generic password for an allowlisted browser's
// fixed (service, account) pair from the login keychain. Replaced in tests so
// unit tests never touch the live macOS Keychain.
var runKeychainLookup = func(ctx context.Context, service, account string) ([]byte, error) {
	return exec.CommandContext(ctx,
		"/usr/bin/security", "find-generic-password", "-w",
		"-a", account,
		"-s", service,
	).Output()
}

// NativeSupported reports whether this build can refresh cookies without an
// external script: macOS with an allowlisted Chromium browser selected and a
// readable profile present. Keychain reads execute /usr/bin/security, so
// macOS may prompt for access to "<Browser> Safe Storage"; prefer one-time
// "Allow" over "Always Allow" because granting Always Allow to /usr/bin/security
// applies to that system tool across processes running as the same user.
func NativeSupported() bool {
	if _, err := SelectedBrowser(); err != nil {
		return false
	}
	profile := DefaultChromeProfile()
	if profile == "" {
		return false
	}
	for _, c := range []string{
		filepath.Join(profile, "Network", "Cookies"),
		filepath.Join(profile, "Cookies"),
	} {
		if _, err := os.Stat(c); err == nil {
			return true
		}
	}
	return false
}

func defaultChromeProfileDir(home string) string {
	b, err := SelectedBrowser()
	if err != nil || len(b.DarwinProfileParts) == 0 {
		return ""
	}
	parts := append([]string{home}, b.DarwinProfileParts...)
	return filepath.Join(parts...)
}

// chromeSafeStorageSecret reads the selected Chromium browser's cookie
// encryption password from the login keychain using its fixed allowlisted
// service and account names. The value itself is never logged.
func chromeSafeStorageSecret(ctx context.Context) ([]byte, error) {
	b, err := SelectedBrowser()
	if err != nil {
		return nil, err
	}
	out, err := runKeychainLookup(ctx, b.KeychainService, b.KeychainAccount)
	if err != nil {
		return nil, fmt.Errorf("read %s from keychain: %w", b.KeychainService, err)
	}
	secret := bytes.TrimRight(out, "\n")
	if len(secret) == 0 {
		return nil, fmt.Errorf("%s key was empty", b.KeychainService)
	}
	return secret, nil
}
