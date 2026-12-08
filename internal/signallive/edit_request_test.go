package signallive

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/maxghenis/openmessage/internal/db"
)

func TestSendEditRequestRunsSignalCLIWithEditTimestamp(t *testing.T) {
	store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer store.Close()

	if err := store.UpsertMessage(&db.Message{
		MessageID:      "signal:1700000000100",
		ConversationID: "signal:+15551234567",
		SenderNumber:   "+15551234567",
		Body:           "quoted text",
		TimestampMS:    1700000000100,
		SourcePlatform: "signal",
	}); err != nil {
		t.Fatalf("seed reply target: %v", err)
	}

	bridge := &Bridge{
		account:   "+15551230000",
		connected: true,
		configDir: t.TempDir(),
		store:     store,
		logger:    zerolog.Nop(),
	}

	originalRun := runSignalCLI
	defer func() { runSignalCLI = originalRun }()

	var captured []string
	runSignalCLI = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		captured = append([]string(nil), args...)
		return []byte(`{"timestamp":1700000009999,"results":[{"recipientAddress":{"number":"+15551234567"},"type":"SUCCESS"}]}`), nil
	}

	ts, err := bridge.SendEditRequest(
		"signal:+15551234567",
		"1700000000222",
		"  edited signal body  ",
		ReplyTarget{RemoteID: "signal:1700000000100"},
	)
	if err != nil {
		t.Fatalf("SendEditRequest() error = %v", err)
	}
	if ts != 1700000009999 {
		t.Fatalf("timestamp = %d, want 1700000009999", ts)
	}
	wantArgs := []string{
		"--output=json",
		"-a", "+15551230000",
		"send",
		"-m", "edited signal body",
		"--edit-timestamp", "1700000000222",
		"--quote-timestamp", "1700000000100",
		"--quote-author", "+15551234567",
		"--quote-message", "quoted text",
		"+15551234567",
	}
	if !slices.Equal(captured, wantArgs) {
		t.Fatalf("signal-cli args = %q, want %q", captured, wantArgs)
	}

	// Non-timestamp IDs must be rejected before invoking signal-cli.
	called := false
	runSignalCLI = func(context.Context, string, ...string) ([]byte, error) {
		called = true
		return nil, nil
	}
	for _, badID := range []string{"", "local:abc", "signal:local:abc", "missing-edit:abc", "received:abc"} {
		if _, err := bridge.SendEditRequest("signal:+15551234567", badID, "new", ReplyTarget{}); !errors.Is(err, ErrEditNotEditable) {
			t.Fatalf("SendEditRequest(%q) err = %v, want ErrEditNotEditable", badID, err)
		}
	}
	if called {
		t.Fatal("signal-cli was called for non-timestamp edit target")
	}

	// Missing quote target must fail instead of silently dropping quote flags.
	if _, err := bridge.SendEditRequest("signal:+15551234567", "1700000000222", "new", ReplyTarget{RemoteID: "signal:999999"}); err == nil {
		t.Fatal("SendEditRequest(missing quote target) succeeded, want error")
	}
	if called {
		t.Fatal("signal-cli was called when quote resolution failed")
	}
}

func TestLegacySignalEditMessageEnforcesEligibilityAndWindow(t *testing.T) {
	store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer store.Close()

	convoID := "signal-group:group-123"
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: convoID,
		Name:           "Crew",
		IsGroup:        true,
		SourcePlatform: "signal",
		LastMessageTS:  1700000000000,
	}); err != nil {
		t.Fatalf("seed conversation: %v", err)
	}

	fixedNow := time.UnixMilli(1700100000000)
	originalNow := now
	originalRun := runSignalCLI
	defer func() {
		now = originalNow
		runSignalCLI = originalRun
	}()
	now = func() time.Time { return fixedNow }

	var captured []string
	runSignalCLI = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		captured = append([]string(nil), args...)
		return []byte(`{"timestamp":1700100000111,"results":[{"recipientAddress":{"number":"+15551234567"},"type":"SUCCESS"}]}`), nil
	}

	bridge := &Bridge{
		account:   "+15551230000",
		connected: true,
		configDir: t.TempDir(),
		store:     store,
		logger:    zerolog.Nop(),
	}

	recentTS := fixedNow.Add(-2 * time.Hour).UnixMilli()
	expiredTS := fixedNow.Add(-25 * time.Hour).UnixMilli()
	for _, m := range []*db.Message{
		{
			MessageID: "signal:1700092800000", ConversationID: convoID, Body: "before",
			TimestampMS: recentTS, Status: "sent", IsFromMe: true,
			SourcePlatform: "signal", SourceID: "1700092800000",
		},
		{
			MessageID: "signal:1700010000000", ConversationID: convoID, Body: "old",
			TimestampMS: expiredTS, Status: "sent", IsFromMe: true,
			SourcePlatform: "signal", SourceID: "1700010000000",
		},
		{
			MessageID: "signal:local:deadbeef", ConversationID: convoID, Body: "local only",
			TimestampMS: recentTS, Status: "sent", IsFromMe: true,
			SourcePlatform: "signal", SourceID: "local:deadbeef",
		},
		{
			MessageID: "signal:1700092800001", ConversationID: convoID, Body: "incoming",
			TimestampMS: recentTS, Status: "delivered", IsFromMe: false,
			SourcePlatform: "signal", SourceID: "1700092800001",
		},
	} {
		if err := store.UpsertMessage(m); err != nil {
			t.Fatalf("seed %s: %v", m.MessageID, err)
		}
	}

	updated, err := bridge.EditMessage(convoID, "signal:1700092800000", "after")
	if err != nil {
		t.Fatalf("EditMessage(recent) error = %v", err)
	}
	if updated.Body != "after" || !updated.Edited {
		t.Fatalf("updated message = %+v", updated)
	}
	wantArgs := []string{
		"--output=json",
		"-a", "+15551230000",
		"send",
		"-m", "after",
		"--edit-timestamp", "1700092800000",
		"--group-id", "group-123",
	}
	if !slices.Equal(captured, wantArgs) {
		t.Fatalf("group edit args = %q, want %q", captured, wantArgs)
	}

	if _, err := bridge.EditMessage(convoID, "signal:1700010000000", "nope"); !errors.Is(err, ErrEditWindowExpired) {
		t.Fatalf("expired err = %v, want ErrEditWindowExpired", err)
	}
	if _, err := bridge.EditMessage(convoID, "signal:local:deadbeef", "nope"); !errors.Is(err, ErrEditNotEditable) {
		t.Fatalf("local err = %v, want ErrEditNotEditable", err)
	}
	if _, err := bridge.EditMessage(convoID, "signal:1700092800001", "nope"); !errors.Is(err, ErrEditNotEditable) {
		t.Fatalf("incoming err = %v, want ErrEditNotEditable", err)
	}
	if _, err := bridge.EditMessage(convoID, "signal:999", "nope"); !errors.Is(err, ErrEditTargetNotFound) {
		t.Fatalf("missing err = %v, want ErrEditTargetNotFound", err)
	}
}
