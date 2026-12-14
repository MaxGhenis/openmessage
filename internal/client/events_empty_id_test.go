package client

import (
	"testing"

	"github.com/rs/zerolog"
	"go.mau.fi/mautrix-gmessages/pkg/libgm"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"

	"github.com/maxghenis/openmessage/internal/db"
)

func TestEventHandlerSkipsEmptyGoogleIDsAndUsesFallbacks(t *testing.T) {
	store, err := db.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	var convChanges, msgChanges int
	handler := &EventHandler{
		Store:  store,
		Logger: zerolog.Nop(),
		OnConversationsChange: func() {
			convChanges++
		},
		OnMessagesChange: func(string) {
			msgChanges++
		},
	}

	// Phantom conversation with empty ID (matching the observed Mia Beveridge bug).
	handler.Handle(&gmproto.Conversation{
		ConversationID:       "",
		Name:                 "Mia Beveridge",
		LastMessageTimestamp: 1797273584252 * 1000,
	})

	// Phantom outgoing media message with empty message_id and conversation_id.
	handler.Handle(&libgm.WrappedMessage{
		Message: &gmproto.Message{
			MessageID:      "",
			ConversationID: "",
			Timestamp:      1797273584252 * 1000,
			MessageStatus:  &gmproto.MessageStatus{Status: gmproto.MessageStatusType_OUTGOING_DELIVERED},
			MessageInfo: []*gmproto.MessageInfo{{
				Data: &gmproto.MessageInfo_MediaContent{
					MediaContent: &gmproto.MediaContent{
						MediaID:  "media-1",
						MimeType: "image/jpeg",
					},
				},
			}},
		},
	})

	if convChanges != 0 || msgChanges != 0 {
		t.Fatalf("empty-ID events should not fire callbacks: convChanges=%d msgChanges=%d", convChanges, msgChanges)
	}
	convs, err := store.ListConversations(10)
	if err != nil {
		t.Fatalf("ListConversations: %v", err)
	}
	if len(convs) != 0 {
		t.Fatalf("empty-ID conversation should not be stored, got %+v", convs)
	}
	msgCount, err := store.MessageCount("")
	if err != nil {
		t.Fatalf("MessageCount: %v", err)
	}
	if msgCount != 0 {
		t.Fatalf("empty-ID message should not be stored, got count=%d", msgCount)
	}

	// Fallback IDs (SomeKindOfGroupID / AnotherMessageID) must still be extracted and stored.
	handler.Handle(&gmproto.Conversation{
		ConversationID:       "",
		SomeKindOfGroupID:    &gmproto.SomeKindOfGroupID{ConversationID: "1"},
		Name:                 "Mia Beveridge",
		LastMessageTimestamp: 1797273584252 * 1000,
	})
	handler.Handle(&libgm.WrappedMessage{
		Message: &gmproto.Message{
			MessageID:         "",
			AnotherMessageID:  &gmproto.AnotherMessageID{MessageID: "m-fallback-1"},
			ConversationID:    "",
			SomeKindOfGroupID: &gmproto.SomeKindOfGroupID{ConversationID: "1"},
			Timestamp:         1797273584252 * 1000,
			MessageStatus:     &gmproto.MessageStatus{Status: gmproto.MessageStatusType_OUTGOING_DELIVERED},
			MessageInfo: []*gmproto.MessageInfo{{
				Data: &gmproto.MessageInfo_MessageContent{
					MessageContent: &gmproto.MessageContent{Content: "hello via fallback"},
				},
			}},
		},
	})

	conv, err := store.GetConversation("1")
	if err != nil || conv == nil {
		t.Fatalf("fallback conversation 1 not stored: conv=%+v err=%v", conv, err)
	}
	msg, err := store.GetMessageByID("m-fallback-1")
	if err != nil || msg == nil || msg.ConversationID != "1" {
		t.Fatalf("fallback message m-fallback-1 not stored under conv 1: msg=%+v err=%v", msg, err)
	}
}
