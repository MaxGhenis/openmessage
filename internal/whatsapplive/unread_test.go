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

	// Self-read receipt from phone clears unread_count and advances read_receipt_cursors.
	convoChanged := false
	bridge.callbacks.OnConversationsChange = func() {
		convoChanged = true
	}
	bridge.handleReceipt(&waevents.Receipt{
		MessageSource: watypes.MessageSource{
			Chat: chatJID,
		},
		MessageIDs: []watypes.MessageID{"wa-msg-1"},
		Timestamp:  time.Now(),
		Type:       watypes.ReceiptTypeReadSelf,
	})
	if !convoChanged {
		t.Fatal("expected OnConversationsChange callback on ReadSelf")
	}
	convo, err = store.GetConversation(waConversationID(chatJID))
	if err != nil {
		t.Fatal(err)
	}
	if convo.UnreadCount != 0 {
		t.Fatalf("UnreadCount after ReadSelf = %d, want 0", convo.UnreadCount)
	}
	cursor, err := store.GetReadReceiptCursor(waConversationID(chatJID))
	if err != nil || cursor == nil || cursor.LastMessageID != "whatsapp:wa-msg-1" {
		t.Fatalf("read_receipt_cursor after ReadSelf = %+v, err=%v; want whatsapp:wa-msg-1", cursor, err)
	}
}

func TestHandleLegacyMessageSetsFromHistorySyncAndAtomicUnread(t *testing.T) {
	store, err := db.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	bridge := &Bridge{store: store, logger: zerolog.Nop()}
	chatJID := watypes.NewJID("15552223333", watypes.DefaultUserServer)

	histEvt := &waevents.Message{
		Info: watypes.MessageInfo{
			MessageSource: watypes.MessageSource{Chat: chatJID, Sender: chatJID, IsFromMe: false},
			ID:            "wa-hist-msg",
			Timestamp:     time.UnixMilli(1_700_000_001_000),
		},
		Message: &waE2E.Message{Conversation: proto.String("history msg")},
	}
	bridge.handleMessageWithoutIngress(histEvt)

	storedHist, err := store.GetMessageByID("whatsapp:wa-hist-msg")
	if err != nil || storedHist == nil || !storedHist.FromHistorySync {
		t.Fatalf("storedHist = %+v, err=%v; want FromHistorySync=true", storedHist, err)
	}

	liveEvt := &waevents.Message{
		Info: watypes.MessageInfo{
			MessageSource: watypes.MessageSource{Chat: chatJID, Sender: chatJID, IsFromMe: false},
			ID:            "wa-live-msg",
			Timestamp:     time.UnixMilli(1_700_000_002_000),
		},
		Message: &waE2E.Message{Conversation: proto.String("live msg")},
	}
	if err := bridge.handleLegacyMessage(liveEvt, chatJID, true); err != nil {
		t.Fatal(err)
	}
	if err := bridge.handleLegacyMessage(liveEvt, chatJID, true); err != nil {
		t.Fatal(err)
	}
	storedLive, err := store.GetMessageByID("whatsapp:wa-live-msg")
	if err != nil || storedLive == nil || storedLive.FromHistorySync {
		t.Fatalf("storedLive = %+v, err=%v; want FromHistorySync=false", storedLive, err)
	}
	convo, err := store.GetConversation(waConversationID(chatJID))
	if err != nil || convo == nil || convo.UnreadCount != 1 {
		t.Fatalf("convo = %+v, err=%v; want UnreadCount=1 after duplicate live msg", convo, err)
	}
}
