package signallive

import (
	"path/filepath"
	"testing"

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
