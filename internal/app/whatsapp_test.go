package app

import (
	"path/filepath"
	"testing"

	"github.com/rs/zerolog"
)

func TestAppTellsItsWhatsAppBridgeWhetherToKeepLeftGroups(t *testing.T) {
	for _, keep := range []bool{false, true} {
		a := &App{
			WhatsAppSessionPath: filepath.Join(t.TempDir(), "wa-session.db"),
			Logger:              zerolog.Nop(),
			KeepLeftGroups:      keep,
		}
		bridge, err := a.InitializeWhatsApp()
		if err != nil {
			t.Fatalf("InitializeWhatsApp(): %v", err)
		}
		t.Cleanup(func() { _ = bridge.Close() })
		if bridge.KeepLeftGroups != keep {
			t.Fatalf("bridge.KeepLeftGroups = %v, want %v", bridge.KeepLeftGroups, keep)
		}
	}
}
