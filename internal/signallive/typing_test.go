package signallive

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/maxghenis/openmessage/internal/db"
)

func TestHandleTypingMessageSupportsDirectGroupIDAndResolvesContactName(t *testing.T) {
	store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer store.Close()

	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: "signal:+15551234567",
		Name:           "Taylor Swift",
		IsGroup:        false,
		SourcePlatform: "signal",
		LastMessageTS:  1000,
	}); err != nil {
		t.Fatalf("UpsertConversation(dm): %v", err)
	}
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: "signal-group:abc+123=",
		Name:           "Hiking",
		IsGroup:        true,
		SourcePlatform: "signal",
		LastMessageTS:  1000,
	}); err != nil {
		t.Fatalf("UpsertConversation(group): %v", err)
	}

	type typingEvt struct {
		conversationID string
		senderName     string
		senderNumber   string
		typing         bool
	}
	var got []typingEvt

	bridge := &Bridge{
		store:  store,
		logger: zerolog.Nop(),
		callbacks: Callbacks{
			OnTypingChange: func(conversationID, senderName, senderNumber string, typing bool) {
				got = append(got, typingEvt{conversationID, senderName, senderNumber, typing})
			},
		},
	}

	// signal-cli emits groupId directly on typingMessage (without groupInfo wrapper).
	groupLine := []byte(`{"account":"+15550001111","envelope":{"sourceNumber":"+15551234567","timestamp":1700000000123,"typingMessage":{"action":"STARTED","timestamp":1700000000123,"groupId":"abc+123="}}}`)
	if processed, err := bridge.processReceiveLine("+15550001111", groupLine, true); err != nil || !processed {
		t.Fatalf("processReceiveLine(group typing) = (%v, %v), want (true, nil)", processed, err)
	}

	// Unknown peer with no envSourceName, participant entry, or DM conversation leaves senderName empty.
	unknownLine := []byte(`{"account":"+15550001111","envelope":{"sourceNumber":"+15559876543","timestamp":1700000000125,"typingMessage":{"action":"STARTED","groupId":"abc+123="}}}`)
	if processed, err := bridge.processReceiveLine("+15550001111", unknownLine, true); err != nil || !processed {
		t.Fatalf("processReceiveLine(unknown typing) = (%v, %v), want (true, nil)", processed, err)
	}

	// Own-number typing echo must be ignored.
	selfLine := []byte(`{"account":"+15550001111","envelope":{"sourceNumber":"+15550001111","timestamp":1700000000124,"typingMessage":{"action":"STARTED"}}}`)
	if processed, err := bridge.processReceiveLine("+15550001111", selfLine, true); err != nil || !processed {
		t.Fatalf("processReceiveLine(self typing) = (%v, %v), want (true, nil)", processed, err)
	}

	if len(got) != 2 {
		t.Fatalf("len(got) = %d, want 2", len(got))
	}
	if got[0].conversationID != "signal-group:abc+123=" {
		t.Fatalf("conversationID = %q, want signal-group:abc+123=", got[0].conversationID)
	}
	if got[0].senderName != "Taylor Swift" {
		t.Fatalf("senderName = %q, want Taylor Swift", got[0].senderName)
	}
	if !got[0].typing {
		t.Fatal("typing = false, want true")
	}
	if got[1].senderName != "" || got[1].senderNumber != "+15559876543" {
		t.Fatalf("got[1] = %+v, want empty senderName with preserved senderNumber", got[1])
	}
}

func TestSendTypingBuildsSignalCLIArgs(t *testing.T) {
	origRun := runSignalCLI
	t.Cleanup(func() { runSignalCLI = origRun })

	var calls [][]string
	runSignalCLI = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		calls = append(calls, append([]string(nil), args...))
		return nil, nil
	}

	bridge := &Bridge{
		configDir: t.TempDir(),
		logger:    zerolog.Nop(),
		connected: true,
		account:   "+15550001111",
	}

	if err := bridge.SendTyping(context.Background(), "signal:+15551234567", true); err != nil {
		t.Fatalf("SendTyping(dm, true): %v", err)
	}
	if err := bridge.SendTyping(context.Background(), "signal:+15551234567", false); err != nil {
		t.Fatalf("SendTyping(dm, false): %v", err)
	}
	if err := bridge.SendTyping(context.Background(), "signal-group:grp123", true); err != nil {
		t.Fatalf("SendTyping(group, true): %v", err)
	}

	want := [][]string{
		{"-a", "+15550001111", "sendTyping", "+15551234567"},
		{"-a", "+15550001111", "sendTyping", "-s", "+15551234567"},
		{"-a", "+15550001111", "sendTyping", "--group-id", "grp123"},
	}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("signal-cli calls = %#v, want %#v", calls, want)
	}
}

func TestSendTypingWaitsThroughShortReceivePollLock(t *testing.T) {
	origRun := runSignalCLI
	t.Cleanup(func() { runSignalCLI = origRun })

	sent := make(chan []string, 1)
	runSignalCLI = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		sent <- append([]string(nil), args...)
		return nil, nil
	}

	bridge := &Bridge{
		configDir: t.TempDir(),
		logger:    zerolog.Nop(),
		connected: true,
		account:   "+15550001111",
	}

	// Hold commandMu longer than the legacy 250ms budget to verify SendTyping
	// waits through a receive poll rather than dropping the typing event.
	bridge.commandMu.Lock()
	go func() {
		time.Sleep(320 * time.Millisecond)
		bridge.commandMu.Unlock()
	}()

	if err := bridge.SendTyping(context.Background(), "signal:+15551234567", true); err != nil {
		t.Fatalf("SendTyping(): %v", err)
	}
	select {
	case args := <-sent:
		if !reflect.DeepEqual(args, []string{"-a", "+15550001111", "sendTyping", "+15551234567"}) {
			t.Fatalf("signal-cli args = %#v", args)
		}
	case <-time.After(time.Second):
		t.Fatal("SendTyping returned without dispatching sendTyping while commandMu cleared after 320ms")
	}
}
