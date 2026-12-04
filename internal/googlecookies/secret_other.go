//go:build !darwin && !linux

package googlecookies

import (
	"context"
	"fmt"
	"path/filepath"
)

// NativeSupported is darwin and linux only for now; other platforms configure
// OPENMESSAGE_COOKIE_REFRESH_SCRIPT instead.
func NativeSupported() bool {
	return false
}

func defaultChromeProfileDir(home string) string {
	if home == "" {
		return ""
	}
	b, err := SelectedBrowser()
	if err != nil || len(b.LinuxProfileParts) == 0 {
		return ""
	}
	parts := append([]string{home}, b.LinuxProfileParts...)
	return filepath.Join(parts...)
}

func resolvePlatformProfileDir(arg, defaultProfile string) string {
	return filepath.Join(filepath.Dir(filepath.Clean(defaultProfile)), arg)
}

func chromeSafeStorageSecrets(ctx context.Context) ([][]byte, error) {
	return nil, fmt.Errorf("native Chrome cookie refresh is not supported on this platform")
}
