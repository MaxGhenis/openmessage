package db

import (
	"path/filepath"
	"testing"
)

func openSignalReactionsTestStore(t *testing.T) *Store {
	t.Helper()
	store, err := New(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	if err := store.UpsertConversation(&Conversation{
		ConversationID: "signal:+15551234567",
		Name:           "Peer",
		LastMessageTS:  1000,
		SourcePlatform: "signal",
	}); err != nil {
		t.Fatalf("UpsertConversation(): %v", err)
	}
	if err := store.UpsertMessage(&Message{
		MessageID:      "signal:msg-1",
		ConversationID: "signal:+15551234567",
		SenderName:     "Peer",
		SenderNumber:   "+15551234567",
		Body:           "hello",
		TimestampMS:    1000,
		SourcePlatform: "signal",
		SourceID:       "msg-1",
	}); err != nil {
		t.Fatalf("UpsertMessage(): %v", err)
	}
	return store
}

func TestUpdateMessageReactionsWithServerTS(t *testing.T) {
	store := openSignalReactionsTestStore(t)

	// Record first live reaction with serverReceivedTimestamp = 2000.
	changed, err := store.UpdateMessageReactionsWithServerTS("signal:msg-1", 2000, func(stored string) (string, bool, error) {
		return `[{"emoji":"👍","count":1,"actors":["+15551234567"]}]`, true, nil
	})
	if err != nil || !changed {
		t.Fatalf("first update = (%v, %v), want (true, nil)", changed, err)
	}

	var serverTS int64
	if err := store.db.QueryRow(`SELECT signal_reaction_server_ts FROM messages WHERE message_id = ?`, "signal:msg-1").Scan(&serverTS); err != nil {
		t.Fatalf("query serverTS: %v", err)
	}
	if serverTS != 2000 {
		t.Fatalf("signal_reaction_server_ts = %d, want 2000", serverTS)
	}

	// Out-of-order older serverTS must not regress the stored timestamp.
	changed, err = store.UpdateMessageReactionsWithServerTS("signal:msg-1", 1500, func(stored string) (string, bool, error) {
		return `[{"emoji":"❤️","count":1,"actors":["+15551234567"]}]`, true, nil
	})
	if err != nil || !changed {
		t.Fatalf("older serverTS update = (%v, %v), want (true, nil)", changed, err)
	}
	if err := store.db.QueryRow(`SELECT signal_reaction_server_ts FROM messages WHERE message_id = ?`, "signal:msg-1").Scan(&serverTS); err != nil {
		t.Fatalf("query serverTS: %v", err)
	}
	if serverTS != 2000 {
		t.Fatalf("signal_reaction_server_ts regressed to %d, want 2000", serverTS)
	}

	// No-op change with serverTS <= 0 must not alter the stored timestamp.
	changed, err = store.UpdateMessageReactionsWithServerTS("signal:msg-1", 0, func(stored string) (string, bool, error) {
		return stored, false, nil
	})
	if err != nil || changed {
		t.Fatalf("no-op zero serverTS update = (%v, %v), want (false, nil)", changed, err)
	}
	if err := store.db.QueryRow(`SELECT signal_reaction_server_ts FROM messages WHERE message_id = ?`, "signal:msg-1").Scan(&serverTS); err != nil {
		t.Fatalf("query serverTS: %v", err)
	}
	if serverTS != 2000 {
		t.Fatalf("signal_reaction_server_ts changed on zero serverTS no-op to %d, want 2000", serverTS)
	}

	// Idempotent live event with newer serverTS must still advance signal_reaction_server_ts.
	changed, err = store.UpdateMessageReactionsWithServerTS("signal:msg-1", 3000, func(stored string) (string, bool, error) {
		return stored, false, nil
	})
	if err != nil || changed {
		t.Fatalf("no-op newer serverTS update = (%v, %v), want (false, nil)", changed, err)
	}
	if err := store.db.QueryRow(`SELECT signal_reaction_server_ts FROM messages WHERE message_id = ?`, "signal:msg-1").Scan(&serverTS); err != nil {
		t.Fatalf("query serverTS: %v", err)
	}
	if serverTS != 3000 {
		t.Fatalf("signal_reaction_server_ts = %d, want 3000", serverTS)
	}
}

func TestReplaceSignalDesktopReactions(t *testing.T) {
	store := openSignalReactionsTestStore(t)

	const liveReactions = `[{"emoji":"👍","count":1,"actors":["+15551234567"]}]`
	if _, err := store.UpdateMessageReactionsWithServerTS("signal:msg-1", 2000, func(string) (string, bool, error) {
		return liveReactions, true, nil
	}); err != nil {
		t.Fatalf("seed live reaction: %v", err)
	}

	// Behind (1500 < 2000): keep stored list.
	replaced, err := store.ReplaceSignalDesktopReactions("signal:msg-1", `[{"emoji":"😂","count":1}]`, 1500)
	if err != nil || replaced {
		t.Fatalf("behind replace = (%v, %v), want (false, nil)", replaced, err)
	}
	msg, _ := store.GetMessageByID("signal:msg-1")
	if msg.Reactions != liveReactions {
		t.Fatalf("behind reactions = %q, want %q", msg.Reactions, liveReactions)
	}

	// Tie (2000 == 2000): keep stored list.
	replaced, err = store.ReplaceSignalDesktopReactions("signal:msg-1", `[{"emoji":"😂","count":1}]`, 2000)
	if err != nil || replaced {
		t.Fatalf("tie replace = (%v, %v), want (false, nil)", replaced, err)
	}
	msg, _ = store.GetMessageByID("signal:msg-1")
	if msg.Reactions != liveReactions {
		t.Fatalf("tie reactions = %q, want %q", msg.Reactions, liveReactions)
	}

	// Caught up strictly past (2001 > 2000), but empty: an empty list never
	// clears, because Desktop can't tell a removal from reactions it never had.
	replaced, err = store.ReplaceSignalDesktopReactions("signal:msg-1", "", 2001)
	if err != nil || replaced {
		t.Fatalf("caught-up empty replace = (%v, %v), want (false, nil)", replaced, err)
	}
	msg, _ = store.GetMessageByID("signal:msg-1")
	if msg.Reactions != liveReactions {
		t.Fatalf("caught-up empty reactions = %q, want %q", msg.Reactions, liveReactions)
	}

	// Caught up strictly past with a list: Desktop's list replaces the stored one.
	const desktopReactions = `[{"emoji":"😂","count":1}]`
	replaced, err = store.ReplaceSignalDesktopReactions("signal:msg-1", desktopReactions, 2002)
	if err != nil || !replaced {
		t.Fatalf("caught-up replace = (%v, %v), want (true, nil)", replaced, err)
	}
	msg, _ = store.GetMessageByID("signal:msg-1")
	if msg.Reactions != desktopReactions {
		t.Fatalf("caught-up reactions = %q, want %q", msg.Reactions, desktopReactions)
	}
}
