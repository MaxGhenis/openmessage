package app

import (
	"os"
	"strings"

	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/importer"
)

// repairLegacyWhatsAppMedia runs startup legacy WhatsApp media placeholder
// repair from the local desktop store. Overridden in unit tests so startup
// gating can be verified without touching a real desktop database.
var repairLegacyWhatsAppMedia = func(store *db.Store) (*importer.MediaRepairResult, error) {
	return (&importer.WhatsAppNative{}).RepairLegacyMediaPlaceholders(store)
}

// DisableLocalImportEnv disables periodic imports from local desktop app
// databases. It accepts a comma-separated list of platforms ("whatsapp",
// "signal", "imessage") or "all".
const DisableLocalImportEnv = "OPENMESSAGES_DISABLE_LOCAL_IMPORT"

// LocalImportPolicy controls which local desktop app databases OpenMessage may
// read during startup repairs and background syncs.
type LocalImportPolicy struct {
	disabled map[string]bool
}

// ParseLocalImportPolicy parses an OPENMESSAGES_DISABLE_LOCAL_IMPORT value.
func ParseLocalImportPolicy(raw string) LocalImportPolicy {
	disabled := map[string]bool{}
	for _, token := range strings.Split(raw, ",") {
		if name := strings.ToLower(strings.TrimSpace(token)); name != "" {
			disabled[name] = true
		}
	}
	return LocalImportPolicy{disabled: disabled}
}

// LocalImportPolicyFromEnv reads OPENMESSAGES_DISABLE_LOCAL_IMPORT from the
// process environment.
func LocalImportPolicyFromEnv() LocalImportPolicy {
	return ParseLocalImportPolicy(os.Getenv(DisableLocalImportEnv))
}

// Enabled reports whether local desktop DB imports are enabled for platform.
func (p LocalImportPolicy) Enabled(platform string) bool {
	if len(p.disabled) == 0 {
		return true
	}
	if p.disabled["all"] {
		return false
	}
	return !p.disabled[strings.ToLower(strings.TrimSpace(platform))]
}

// AnyEnabled reports whether at least one of the known local desktop DB
// importers (whatsapp, signal, imessage) is enabled.
func (p LocalImportPolicy) AnyEnabled() bool {
	return p.Enabled("whatsapp") || p.Enabled("signal") || p.Enabled("imessage")
}

// LocalImportEnabled reports whether local desktop DB imports are enabled for
// platform in the current process environment.
func LocalImportEnabled(platform string) bool {
	return LocalImportPolicyFromEnv().Enabled(platform)
}
