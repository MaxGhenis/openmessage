package whatsapplive

import (
	"testing"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/whatsmeow/proto/waE2E"
	watypes "go.mau.fi/whatsmeow/types"
	waevents "go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"

	"github.com/maxghenis/openmessage/internal/db"
)

func TestHandleMessageIncrementsUnreadCountForNewIncomingOnly(t *testing.T) {
	store, err := db.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	bridge := &Bridge{store: store, logger: zerolog.Nop()}
	chatJID := watypes.NewJID("15551112222", watypes.DefaultUserServer)

	incoming := &waevents.Message{
		Info: watypes.MessageInfo{
			MessageSource: watypes.MessageSource{
				Chat:     chatJID,
				Sender:   chatJID,
				IsFromMe: false,
			},
			ID:        "wa-msg-1",
			Timestamp: time.Now(),
		},
		Message: &waE2E.Message{Conversation: proto.String("hello")},
	}

	if !bridge.handleMessage(incoming) {
		t.Fatal("handleMessage(incoming) returned false")
	}
	convo, err := store.GetConversation(waConversationID(chatJID))
	if err != nil {
		t.Fatal(err)
	}
	if convo.UnreadCount != 1 {
		t.Fatalf("UnreadCount after first incoming = %d, want 1", convo.UnreadCount)
	}

	// Duplicate delivery of the same message must not double-count unread.
	if !bridge.handleMessage(incoming) {
		t.Fatal("handleMessage(duplicate) returned false")
	}
	convo, err = store.GetConversation(waConversationID(chatJID))
	if err != nil {
		t.Fatal(err)
	}
	if convo.UnreadCount != 1 {
		t.Fatalf("UnreadCount after duplicate incoming = %d, want 1", convo.UnreadCount)
	}

	// Outgoing message must not increment unread.
	outgoing := &waevents.Message{
		Info: watypes.MessageInfo{
			MessageSource: watypes.MessageSource{
				Chat:     chatJID,
				Sender:   chatJID,
				IsFromMe: true,
			},
			ID:        "wa-msg-2",
			Timestamp: time.Now().Add(time.Second),
		},
		Message: &waE2E.Message{Conversation: proto.String("reply")},
	}
	if !bridge.handleMessage(outgoing) {
		t.Fatal("handleMessage(outgoing) returned false")
	}
	convo, err = store.GetConversation(waConversationID(chatJID))
	if err != nil {
		t.Fatal(err)
	}
	if convo.UnreadCount != 1 {
		t.Fatalf("UnreadCount after outgoing = %d, want 1", convo.UnreadCount)
	}

	// History-sync replay must not increment unread.
	history := &waevents.Message{
		Info: watypes.MessageInfo{
			MessageSource: watypes.MessageSource{
				Chat:     chatJID,
				Sender:   chatJID,
				IsFromMe: false,
			},
			ID:        "wa-msg-hist",
			Timestamp: time.Now().Add(-time.Hour),
		},
		Message: &waE2E.Message{Conversation: proto.String("older")},
	}
	bridge.handleMessageWithoutIngress(history)
	convo, err = store.GetConversation(waConversationID(chatJID))
	if err != nil {
		t.Fatal(err)
	}
	if convo.UnreadCount != 1 {
		t.Fatalf("UnreadCount after history sync = %d, want 1", convo.UnreadCount)
	}
}
