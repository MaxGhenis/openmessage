package signallive

import (
	"path/filepath"
	"testing"

	"github.com/maxghenis/openmessage/internal/db"
	"github.com/rs/zerolog"
)

func TestLiveReactionRecordsServerReceivedTimestamp(t *testing.T) {
	store, err := db.New(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("db.Open(): %v", err)
	}
	defer store.Close()

	const conversationID = "signal:+15551234567"
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: conversationID,
		Name:           "Taylor",
		LastMessageTS:  1700000000123,
		SourcePlatform: "signal",
	}); err != nil {
		t.Fatalf("UpsertConversation(): %v", err)
	}
	if err := store.UpsertMessage(&db.Message{
		MessageID:      "signal:target-msg",
		ConversationID: conversationID,
		SenderName:     "Taylor",
		SenderNumber:   "+15551234567",
		Body:           "hello",
		TimestampMS:    1700000000123,
		SourcePlatform: "signal",
		SourceID:       "target-msg",
	}); err != nil {
		t.Fatalf("UpsertMessage(): %v", err)
	}

	b := &Bridge{
		store:     store,
		logger:    zerolog.Nop(),
		configDir: t.TempDir(),
	}

	payload := `{"account":"+15551230000","envelope":{"source":"+15551234567","sourceName":"Taylor","timestamp":1700000001123,"serverReceivedTimestamp":1700000001999,"dataMessage":{"timestamp":1700000001123,"reaction":{"emoji":"😂","targetAuthor":"+15551234567","targetSentTimestamp":1700000000123,"isRemove":false}}}}`
	if err := b.handleReceiveOutput("+15551230000", []byte(payload+"\n")); err != nil {
		t.Fatalf("handleReceiveOutput(): %v", err)
	}

	// Behind or tied Desktop export must keep the live reaction.
	replaced, err := store.ReplaceSignalDesktopReactions("signal:target-msg", "", 1700000001999)
	if err != nil || replaced {
		t.Fatalf("tied ReplaceSignalDesktopReactions = (%v, %v), want (false, nil)", replaced, err)
	}
	msg, err := store.GetMessageByID("signal:target-msg")
	if err != nil || msg == nil || msg.Reactions == "" {
		t.Fatalf("expected live reaction to be preserved, got %+v, err=%v", msg, err)
	}

	// Caught-up Desktop export replaces with empty list.
	replaced, err = store.ReplaceSignalDesktopReactions("signal:target-msg", "", 1700000002000)
	if err != nil || !replaced {
		t.Fatalf("caught-up ReplaceSignalDesktopReactions = (%v, %v), want (true, nil)", replaced, err)
	}
	msg, err = store.GetMessageByID("signal:target-msg")
	if err != nil || msg == nil || msg.Reactions != "" {
		t.Fatalf("expected reactions to be cleared, got %+v, err=%v", msg, err)
	}
}
