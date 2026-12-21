package signallive

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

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
	const desktopList = `[{"emoji":"😂","count":1,"actors":["+15550000001"]}]`
	replaced, err := store.ReplaceSignalDesktopReactions("signal:target-msg", desktopList, 1700000001999)
	if err != nil || replaced {
		t.Fatalf("tied ReplaceSignalDesktopReactions = (%v, %v), want (false, nil)", replaced, err)
	}
	msg, err := store.GetMessageByID("signal:target-msg")
	if err != nil || msg == nil || msg.Reactions == "" {
		t.Fatalf("expected live reaction to be preserved, got %+v, err=%v", msg, err)
	}

	// A caught-up Desktop export replaces the live list with its own.
	replaced, err = store.ReplaceSignalDesktopReactions("signal:target-msg", desktopList, 1700000002000)
	if err != nil || !replaced {
		t.Fatalf("caught-up ReplaceSignalDesktopReactions = (%v, %v), want (true, nil)", replaced, err)
	}
	msg, err = store.GetMessageByID("signal:target-msg")
	if err != nil || msg == nil || msg.Reactions != desktopList {
		t.Fatalf("expected Desktop's list, got %+v, err=%v", msg, err)
	}
}

func TestSendReactionRecordsServerTimestamp(t *testing.T) {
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
		account:   "+15551230000",
		connected: true,
		configDir: t.TempDir(),
		store:     store,
		logger:    zerolog.Nop(),
	}
	installDaemonCallForTest(b, func(context.Context, string, map[string]any) (json.RawMessage, error) {
		return json.RawMessage("{}"), nil
	})

	behindDesktopTS := time.Now().UnixMilli() - 60_000
	if err := b.SendReaction(conversationID, "signal:target-msg", "😂", "add"); err != nil {
		t.Fatalf("SendReaction(): %v", err)
	}

	// Behind Desktop export must not replace the locally sent reaction.
	const desktopList = `[{"emoji":"😂","count":1,"actors":["+15550000001"]}]`
	replaced, err := store.ReplaceSignalDesktopReactions("signal:target-msg", desktopList, behindDesktopTS)
	if err != nil || replaced {
		t.Fatalf("behind ReplaceSignalDesktopReactions = (%v, %v), want (false, nil)", replaced, err)
	}
	msg, err := store.GetMessageByID("signal:target-msg")
	if err != nil || msg == nil || msg.Reactions == "" {
		t.Fatalf("expected locally sent reaction to survive behind Desktop import, got %+v, err=%v", msg, err)
	}

	// A caught-up Desktop export replaces it with Desktop's list.
	caughtUpDesktopTS := time.Now().UnixMilli() + 60_000
	replaced, err = store.ReplaceSignalDesktopReactions("signal:target-msg", desktopList, caughtUpDesktopTS)
	if err != nil || !replaced {
		t.Fatalf("caught-up ReplaceSignalDesktopReactions = (%v, %v), want (true, nil)", replaced, err)
	}
	msg, err = store.GetMessageByID("signal:target-msg")
	if err != nil || msg == nil || msg.Reactions != desktopList {
		t.Fatalf("expected Desktop's list after a caught-up import, got %+v, err=%v", msg, err)
	}
}
