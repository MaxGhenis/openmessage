package app

import (
	"testing"

	"github.com/rs/zerolog"

	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/importer"
)

func TestParseLocalImportPolicy(t *testing.T) {
	tests := []struct {
		name         string
		raw          string
		wantWhatsApp bool
		wantSignal   bool
		wantIMessage bool
		wantAny      bool
	}{
		{
			name:         "unset enables all",
			raw:          "",
			wantWhatsApp: true,
			wantSignal:   true,
			wantIMessage: true,
			wantAny:      true,
		},
		{
			name:         "single platform",
			raw:          "signal",
			wantWhatsApp: true,
			wantSignal:   false,
			wantIMessage: true,
			wantAny:      true,
		},
		{
			name:         "multiple platforms with whitespace and mixed case",
			raw:          " WhatsApp , IMessage ",
			wantWhatsApp: false,
			wantSignal:   true,
			wantIMessage: false,
			wantAny:      true,
		},
		{
			name:         "all disables every platform",
			raw:          "all",
			wantWhatsApp: false,
			wantSignal:   false,
			wantIMessage: false,
			wantAny:      false,
		},
		{
			name:         "all mixed case with list disables every platform",
			raw:          "signal, ALL",
			wantWhatsApp: false,
			wantSignal:   false,
			wantIMessage: false,
			wantAny:      false,
		},
		{
			name:         "all three listed individually",
			raw:          "whatsapp,signal,imessage",
			wantWhatsApp: false,
			wantSignal:   false,
			wantIMessage: false,
			wantAny:      false,
		},
		{
			name:         "unknown token ignored without affecting known platforms",
			raw:          "unknown,signal",
			wantWhatsApp: true,
			wantSignal:   false,
			wantIMessage: true,
			wantAny:      true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			policy := ParseLocalImportPolicy(tt.raw)
			if got := policy.Enabled("whatsapp"); got != tt.wantWhatsApp {
				t.Errorf("Enabled(whatsapp) = %v, want %v", got, tt.wantWhatsApp)
			}
			if got := policy.Enabled("signal"); got != tt.wantSignal {
				t.Errorf("Enabled(signal) = %v, want %v", got, tt.wantSignal)
			}
			if got := policy.Enabled("imessage"); got != tt.wantIMessage {
				t.Errorf("Enabled(imessage) = %v, want %v", got, tt.wantIMessage)
			}
			if got := policy.AnyEnabled(); got != tt.wantAny {
				t.Errorf("AnyEnabled() = %v, want %v", got, tt.wantAny)
			}
		})
	}
}

func TestLocalImportEnabledReadsEnv(t *testing.T) {
	t.Setenv(DisableLocalImportEnv, "whatsapp,signal")
	if LocalImportEnabled("whatsapp") {
		t.Fatal("whatsapp should be disabled")
	}
	if LocalImportEnabled("signal") {
		t.Fatal("signal should be disabled")
	}
	if !LocalImportEnabled("imessage") {
		t.Fatal("imessage should remain enabled")
	}
}

func TestStartupWhatsAppMediaRepairRespectsDisableLocalImport(t *testing.T) {
	orig := repairLegacyWhatsAppMedia
	t.Cleanup(func() { repairLegacyWhatsAppMedia = orig })

	tests := []struct {
		name      string
		envValue  string
		wantCalls int
	}{
		{name: "unset runs repair", envValue: "", wantCalls: 1},
		{name: "signal leaves whatsapp repair enabled", envValue: "signal", wantCalls: 1},
		{name: "whatsapp skips repair", envValue: "whatsapp", wantCalls: 0},
		{name: "all skips repair", envValue: "all", wantCalls: 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("OPENMESSAGES_APP_SANDBOX", "")
			t.Setenv(DisableLocalImportEnv, tt.envValue)
			calls := 0
			repairLegacyWhatsAppMedia = func(*db.Store) (*importer.MediaRepairResult, error) {
				calls++
				return &importer.MediaRepairResult{}, nil
			}
			store, err := db.New(":memory:")
			if err != nil {
				t.Fatalf("db.New: %v", err)
			}
			t.Cleanup(func() { store.Close() })

			repairStartupArtifacts(zerolog.Nop(), store)
			if calls != tt.wantCalls {
				t.Fatalf("repairLegacyWhatsAppMedia calls = %d, want %d", calls, tt.wantCalls)
			}
		})
	}
}
