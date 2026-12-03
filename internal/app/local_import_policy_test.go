package app

import "testing"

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
