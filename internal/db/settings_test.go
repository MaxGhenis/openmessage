package db

import (
	"path/filepath"
	"testing"
)

func TestSendTypingIndicatorsSettingDefaultsTrueAndPersists(t *testing.T) {
	store, err := New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatalf("New(): %v", err)
	}
	defer store.Close()

	enabled, err := store.SendTypingIndicatorsEnabled()
	if err != nil {
		t.Fatalf("SendTypingIndicatorsEnabled() default err = %v", err)
	}
	if !enabled {
		t.Fatal("SendTypingIndicatorsEnabled() default = false, want true")
	}

	if err := store.SetSendTypingIndicatorsEnabled(false); err != nil {
		t.Fatalf("SetSendTypingIndicatorsEnabled(false): %v", err)
	}
	enabled, err = store.SendTypingIndicatorsEnabled()
	if err != nil {
		t.Fatalf("SendTypingIndicatorsEnabled() after false err = %v", err)
	}
	if enabled {
		t.Fatal("SendTypingIndicatorsEnabled() after false = true, want false")
	}

	if err := store.SetSendTypingIndicatorsEnabled(true); err != nil {
		t.Fatalf("SetSendTypingIndicatorsEnabled(true): %v", err)
	}
	enabled, err = store.SendTypingIndicatorsEnabled()
	if err != nil {
		t.Fatalf("SendTypingIndicatorsEnabled() after true err = %v", err)
	}
	if !enabled {
		t.Fatal("SendTypingIndicatorsEnabled() after true = false, want true")
	}
}

func TestSendTypingIndicatorsSettingFailsClosedOnCorruptAndClosedDB(t *testing.T) {
	store, err := New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatalf("New(): %v", err)
	}

	if err := store.SetSetting(SettingSendTypingIndicators, "corrupt"); err != nil {
		t.Fatalf("SetSetting(): %v", err)
	}
	enabled, err := store.SendTypingIndicatorsEnabled()
	if err != nil || enabled {
		t.Fatalf("SendTypingIndicatorsEnabled(corrupt) = (%v, %v), want (false, nil)", enabled, err)
	}

	_ = store.Close()
	enabled, err = store.SendTypingIndicatorsEnabled()
	if err == nil || enabled {
		t.Fatalf("SendTypingIndicatorsEnabled(closed) = (%v, %v), want (false, error)", enabled, err)
	}
}
