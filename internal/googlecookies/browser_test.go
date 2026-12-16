package googlecookies

import (
	"strings"
	"testing"
)

func TestResolveBrowserAllowlist(t *testing.T) {
	tests := []struct {
		raw         string
		wantID      string
		wantService string
		wantAccount string
	}{
		{raw: "", wantID: "chrome", wantService: "Chrome Safe Storage", wantAccount: "Chrome"},
		{raw: "  CHROME ", wantID: "chrome", wantService: "Chrome Safe Storage", wantAccount: "Chrome"},
		{raw: "chromium", wantID: "chromium", wantService: "Chromium Safe Storage", wantAccount: "Chromium"},
		{raw: "brave", wantID: "brave", wantService: "Brave Safe Storage", wantAccount: "Brave"},
		{raw: "arc", wantID: "arc", wantService: "Arc Safe Storage", wantAccount: "Arc"},
		{raw: "edge", wantID: "edge", wantService: "Microsoft Edge Safe Storage", wantAccount: "Microsoft Edge"},
		{raw: "vivaldi", wantID: "vivaldi", wantService: "Vivaldi Safe Storage", wantAccount: "Vivaldi"},
	}

	for _, tt := range tests {
		t.Run(tt.raw, func(t *testing.T) {
			b, err := ResolveBrowser(tt.raw)
			if err != nil {
				t.Fatalf("ResolveBrowser(%q) error = %v", tt.raw, err)
			}
			if b.ID != tt.wantID || b.KeychainService != tt.wantService || b.KeychainAccount != tt.wantAccount {
				t.Fatalf("ResolveBrowser(%q) = %+v, want id=%q service=%q account=%q",
					tt.raw, b, tt.wantID, tt.wantService, tt.wantAccount)
			}
		})
	}
}

func TestResolveBrowserRejectsArbitraryValues(t *testing.T) {
	rejected := []string{
		"Chrome Safe Storage",
		"iCloud",
		"login",
		"1Password",
		"../secret",
		"aside",
	}
	for _, raw := range rejected {
		t.Run(raw, func(t *testing.T) {
			_, err := ResolveBrowser(raw)
			if err == nil {
				t.Fatalf("ResolveBrowser(%q) succeeded, want allowlist rejection", raw)
			}
			if !strings.Contains(err.Error(), "unsupported "+ChromeBrowserEnv) {
				t.Fatalf("ResolveBrowser(%q) error = %q, want unsupported message", raw, err)
			}
		})
	}
}
