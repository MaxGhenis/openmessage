package googlecookies

import (
	"fmt"
	"os"
	"sort"
	"strings"
)

// ChromeBrowserEnv selects which supported Chromium browser's profile and
// macOS Safe Storage Keychain item OpenMessage uses for native Google cookie
// pairing and refresh. Defaults to "chrome" when unset.
const ChromeBrowserEnv = "OPENMESSAGE_CHROME_BROWSER"

// ChromiumBrowser describes a supported Chromium browser's fixed macOS
// Keychain lookup attributes and default profile location. Only allowlisted
// browsers may be selected so environment overrides cannot point /usr/bin/security
// at arbitrary unrelated Keychain items.
type ChromiumBrowser struct {
	ID                 string
	KeychainService    string
	KeychainAccount    string
	DarwinProfileParts []string
	LinuxProfileParts  []string
}

var supportedChromiumBrowsers = map[string]ChromiumBrowser{
	"chrome": {
		ID:                 "chrome",
		KeychainService:    "Chrome Safe Storage",
		KeychainAccount:    "Chrome",
		DarwinProfileParts: []string{"Library", "Application Support", "Google", "Chrome", "Default"},
		LinuxProfileParts:  []string{".config", "google-chrome", "Default"},
	},
	"chromium": {
		ID:                 "chromium",
		KeychainService:    "Chromium Safe Storage",
		KeychainAccount:    "Chromium",
		DarwinProfileParts: []string{"Library", "Application Support", "Chromium", "Default"},
		LinuxProfileParts:  []string{".config", "chromium", "Default"},
	},
	"brave": {
		ID:                 "brave",
		KeychainService:    "Brave Safe Storage",
		KeychainAccount:    "Brave",
		DarwinProfileParts: []string{"Library", "Application Support", "BraveSoftware", "Brave-Browser", "Default"},
		LinuxProfileParts:  []string{".config", "BraveSoftware", "Brave-Browser", "Default"},
	},
	"arc": {
		ID:                 "arc",
		KeychainService:    "Arc Safe Storage",
		KeychainAccount:    "Arc",
		DarwinProfileParts: []string{"Library", "Application Support", "Arc", "User Data", "Default"},
	},
	"edge": {
		ID:                 "edge",
		KeychainService:    "Microsoft Edge Safe Storage",
		KeychainAccount:    "Microsoft Edge",
		DarwinProfileParts: []string{"Library", "Application Support", "Microsoft Edge", "Default"},
		LinuxProfileParts:  []string{".config", "microsoft-edge", "Default"},
	},
	"vivaldi": {
		ID:                 "vivaldi",
		KeychainService:    "Vivaldi Safe Storage",
		KeychainAccount:    "Vivaldi",
		DarwinProfileParts: []string{"Library", "Application Support", "Vivaldi", "Default"},
		LinuxProfileParts:  []string{".config", "vivaldi", "Default"},
	},
}

// SupportedBrowserIDs returns the sorted allowlist of browser identifiers
// accepted by OPENMESSAGE_CHROME_BROWSER.
func SupportedBrowserIDs() []string {
	ids := make([]string, 0, len(supportedChromiumBrowsers))
	for id := range supportedChromiumBrowsers {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// ResolveBrowser maps a browser identifier (empty defaults to "chrome") to its
// fixed allowlisted ChromiumBrowser metadata.
func ResolveBrowser(raw string) (ChromiumBrowser, error) {
	id := strings.ToLower(strings.TrimSpace(raw))
	if id == "" {
		id = "chrome"
	}
	b, ok := supportedChromiumBrowsers[id]
	if !ok {
		return ChromiumBrowser{}, fmt.Errorf(
			"unsupported %s %q (supported: %s)",
			ChromeBrowserEnv,
			strings.TrimSpace(raw),
			strings.Join(SupportedBrowserIDs(), ", "),
		)
	}
	return b, nil
}

// SelectedBrowser resolves the browser configured by OPENMESSAGE_CHROME_BROWSER.
func SelectedBrowser() (ChromiumBrowser, error) {
	return ResolveBrowser(os.Getenv(ChromeBrowserEnv))
}
