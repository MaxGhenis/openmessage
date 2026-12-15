//go:build darwin

package googlecookies

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestChromeSafeStorageSecretUsesAllowlistedServiceAndAccount(t *testing.T) {
	orig := runKeychainLookup
	t.Cleanup(func() { runKeychainLookup = orig })

	tests := []struct {
		env         string
		wantService string
		wantAccount string
	}{
		{env: "", wantService: "Chrome Safe Storage", wantAccount: "Chrome"},
		{env: "brave", wantService: "Brave Safe Storage", wantAccount: "Brave"},
		{env: "Arc", wantService: "Arc Safe Storage", wantAccount: "Arc"},
		{env: "edge", wantService: "Microsoft Edge Safe Storage", wantAccount: "Microsoft Edge"},
		{env: "chromium", wantService: "Chromium Safe Storage", wantAccount: "Chromium"},
		{env: "vivaldi", wantService: "Vivaldi Safe Storage", wantAccount: "Vivaldi"},
	}

	for _, tt := range tests {
		t.Run(tt.env, func(t *testing.T) {
			t.Setenv(ChromeBrowserEnv, tt.env)
			var gotService, gotAccount string
			runKeychainLookup = func(_ context.Context, service, account string) ([]byte, error) {
				gotService = service
				gotAccount = account
				return []byte("test-secret\n"), nil
			}

			secret, err := chromeSafeStorageSecret(context.Background())
			if err != nil {
				t.Fatalf("chromeSafeStorageSecret() error = %v", err)
			}
			if string(secret) != "test-secret" {
				t.Fatalf("secret = %q, want %q", secret, "test-secret")
			}
			if gotService != tt.wantService || gotAccount != tt.wantAccount {
				t.Fatalf("keychain lookup = (%q, %q), want (%q, %q)",
					gotService, gotAccount, tt.wantService, tt.wantAccount)
			}
		})
	}
}

func TestChromeSafeStorageSecretRejectsUnknownBrowserWithoutCallingKeychain(t *testing.T) {
	orig := runKeychainLookup
	t.Cleanup(func() { runKeychainLookup = orig })

	called := false
	runKeychainLookup = func(_ context.Context, service, account string) ([]byte, error) {
		called = true
		return []byte("should-never-be-read"), nil
	}

	t.Setenv(ChromeBrowserEnv, "Some Unrelated Keychain Service")
	if _, err := chromeSafeStorageSecret(context.Background()); err == nil {
		t.Fatal("chromeSafeStorageSecret() succeeded for unsupported browser")
	} else if !strings.Contains(err.Error(), "unsupported "+ChromeBrowserEnv) {
		t.Fatalf("error = %q, want unsupported message", err)
	}
	if called {
		t.Fatal("keychain lookup must not be invoked for unsupported browser")
	}
}

func TestDefaultChromeProfileAndNativeSupportedRespectBrowserSelection(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("OPENMESSAGE_CHROME_PROFILE", "")

	t.Setenv(ChromeBrowserEnv, "brave")
	wantProfile := filepath.Join(home, "Library", "Application Support", "BraveSoftware", "Brave-Browser", "Default")
	if got := DefaultChromeProfile(); got != wantProfile {
		t.Fatalf("DefaultChromeProfile() = %q, want %q", got, wantProfile)
	}
	if NativeSupported() {
		t.Fatal("NativeSupported() = true without Cookies DB")
	}

	cookieDir := filepath.Join(wantProfile, "Network")
	if err := os.MkdirAll(cookieDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cookieDir, "Cookies"), []byte("sqlite"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !NativeSupported() {
		t.Fatal("NativeSupported() = false when selected browser's Cookies DB exists")
	}

	// Unsupported browser must report unsupported even if OPENMESSAGE_CHROME_PROFILE points to a real DB.
	t.Setenv("OPENMESSAGE_CHROME_PROFILE", wantProfile)
	t.Setenv(ChromeBrowserEnv, "untrusted-service")
	if NativeSupported() {
		t.Fatal("NativeSupported() = true for unsupported browser")
	}
}
