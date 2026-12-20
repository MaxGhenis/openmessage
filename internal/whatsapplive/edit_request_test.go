package whatsapplive

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/whatsmeow"
	waE2E "go.mau.fi/whatsmeow/proto/waE2E"
	watypes "go.mau.fi/whatsmeow/types"

	"github.com/maxghenis/openmessage/internal/db"
)

func TestSendEditRequestBuildsProtocolEditAndPreservesReply(t *testing.T) {
	bridge := connectedMediaTestBridge()

	originalSend := sendTextMessage
	originalIsConnected := clientIsConnected
	defer func() {
		sendTextMessage = originalSend
		clientIsConnected = originalIsConnected
	}()
	clientIsConnected = func(*whatsmeow.Client) bool { return true }

	wantTimestamp := time.UnixMilli(1700000001234)
	var gotTo watypes.JID
	var gotMessage *waE2E.Message
	var gotRequestID string
	sendTextMessage = func(_ *whatsmeow.Client, _ context.Context, to watypes.JID, message *waE2E.Message, extra ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
		gotTo = to
		gotMessage = message
		if len(extra) != 1 {
			t.Fatalf("SendMessage extras = %d, want 1", len(extra))
		}
		gotRequestID = string(extra[0].ID)
		return whatsmeow.SendResponse{ID: "edit-stanza-1", Timestamp: wantTimestamp}, nil
	}

	acceptedAt, err := bridge.SendEditRequest(
		"whatsapp:15551234567@s.whatsapp.net",
		"whatsapp:target-msg-1",
		"whatsapp:reply-9",
		"  edited body  ",
		"edit-req-1",
	)
	if err != nil {
		t.Fatalf("SendEditRequest() error = %v", err)
	}
	if !acceptedAt.Equal(wantTimestamp) {
		t.Fatalf("acceptedAt = %s, want %s", acceptedAt, wantTimestamp)
	}
	if gotTo.String() != "15551234567@s.whatsapp.net" {
		t.Fatalf("recipient = %q", gotTo.String())
	}
	if gotRequestID == "" {
		t.Fatal("expected non-empty request ID")
	}
	pm := gotMessage.GetEditedMessage().GetMessage().GetProtocolMessage()
	if pm == nil || pm.GetType() != waE2E.ProtocolMessage_MESSAGE_EDIT {
		t.Fatalf("unexpected edit protocol message: %+v", gotMessage)
	}
	if pm.GetKey().GetID() != "target-msg-1" || !pm.GetKey().GetFromMe() {
		t.Fatalf("edit key = %+v, want target-msg-1 fromMe=true", pm.GetKey())
	}
	if pm.GetEditedMessage().GetExtendedTextMessage().GetText() != "edited body" {
		t.Fatalf("edited text = %q, want trimmed body", pm.GetEditedMessage().GetExtendedTextMessage().GetText())
	}
	if pm.GetEditedMessage().GetExtendedTextMessage().GetContextInfo().GetStanzaID() != "reply-9" {
		t.Fatalf("reply stanza = %q, want reply-9", pm.GetEditedMessage().GetExtendedTextMessage().GetContextInfo().GetStanzaID())
	}

	// Editing an @lid conversation with nil legacy store must not panic or read legacy state.
	bridge.store = nil
	if _, err := bridge.SendEditRequest("whatsapp:123456789012345@lid", "target-lid-1", "", "lid edit", "edit-req-2"); err != nil {
		t.Fatalf("SendEditRequest(@lid, nil store) error = %v", err)
	}
	if gotTo.User != "123456789012345" || gotTo.Server != watypes.HiddenUserServer {
		t.Fatalf("@lid recipient = %s, want 123456789012345@lid", gotTo.String())
	}
}

func TestLegacyEditMessageEnforcesEligibilityAndWindow(t *testing.T) {
	store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer store.Close()

	convoID := "whatsapp:15551234567@s.whatsapp.net"
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: convoID,
		Name:           "Alice",
		SourcePlatform: "whatsapp",
		LastMessageTS:  1700000000000,
	}); err != nil {
		t.Fatalf("seed conversation: %v", err)
	}

	fixedNow := time.UnixMilli(1700000900000)
	originalNow := nowFunc
	originalSend := sendTextMessage
	originalIsConnected := clientIsConnected
	defer func() {
		nowFunc = originalNow
		sendTextMessage = originalSend
		clientIsConnected = originalIsConnected
	}()
	nowFunc = func() time.Time { return fixedNow }
	clientIsConnected = func(*whatsmeow.Client) bool { return true }

	sendCalls := 0
	sendTextMessage = func(_ *whatsmeow.Client, _ context.Context, _ watypes.JID, _ *waE2E.Message, _ ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
		sendCalls++
		return whatsmeow.SendResponse{ID: "edit-ok", Timestamp: fixedNow}, nil
	}

	var changed []string
	bridge := connectedMediaTestBridge()
	bridge.store = store
	bridge.logger = zerolog.Nop()
	bridge.callbacks = Callbacks{
		OnMessagesChange: func(id string) { changed = append(changed, id) },
	}

	for _, m := range []*db.Message{
		{
			MessageID: "whatsapp:recent", ConversationID: convoID, Body: "original",
			TimestampMS: fixedNow.Add(-5 * time.Minute).UnixMilli(), Status: "sent",
			IsFromMe: true, SourcePlatform: "whatsapp", SourceID: "recent",
		},
		{
			MessageID: "whatsapp:expired", ConversationID: convoID, Body: "too old",
			TimestampMS: fixedNow.Add(-16 * time.Minute).UnixMilli(), Status: "sent",
			IsFromMe: true, SourcePlatform: "whatsapp", SourceID: "expired",
		},
		{
			MessageID: "whatsapp:incoming", ConversationID: convoID, Body: "theirs",
			TimestampMS: fixedNow.Add(-1 * time.Minute).UnixMilli(), Status: "delivered",
			IsFromMe: false, SourcePlatform: "whatsapp", SourceID: "incoming",
		},
		{
			MessageID: "whatsapp:media", ConversationID: convoID, Body: "photo caption",
			TimestampMS: fixedNow.Add(-1 * time.Minute).UnixMilli(), Status: "sent",
			IsFromMe: true, MediaID: "wa:m1", MimeType: "image/jpeg", SourcePlatform: "whatsapp", SourceID: "media",
		},
	} {
		if err := store.UpsertMessage(m); err != nil {
			t.Fatalf("seed %s: %v", m.MessageID, err)
		}
	}

	updated, err := bridge.EditMessage(convoID, "whatsapp:recent", "updated text")
	if err != nil {
		t.Fatalf("EditMessage(recent) error = %v", err)
	}
	if updated.Body != "updated text" || !updated.Edited {
		t.Fatalf("updated message = %+v", updated)
	}
	if sendCalls != 1 {
		t.Fatalf("sendCalls = %d, want 1", sendCalls)
	}
	if len(changed) != 1 || changed[0] != convoID {
		t.Fatalf("OnMessagesChange = %v, want [%s]", changed, convoID)
	}

	if _, err := bridge.EditMessage(convoID, "whatsapp:expired", "nope"); !errors.Is(err, ErrEditWindowExpired) {
		t.Fatalf("expired err = %v, want ErrEditWindowExpired", err)
	}
	if _, err := bridge.EditMessage(convoID, "whatsapp:incoming", "nope"); !errors.Is(err, ErrEditNotEditable) {
		t.Fatalf("incoming err = %v, want ErrEditNotEditable", err)
	}
	if _, err := bridge.EditMessage(convoID, "whatsapp:media", "nope"); !errors.Is(err, ErrEditNotEditable) {
		t.Fatalf("media err = %v, want ErrEditNotEditable", err)
	}
	if _, err := bridge.EditMessage(convoID, "whatsapp:missing", "nope"); !errors.Is(err, ErrEditTargetNotFound) {
		t.Fatalf("missing err = %v, want ErrEditTargetNotFound", err)
	}

	// Concurrent unpair/client clearing under b.mu.Lock must not race or panic.
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			_, _ = bridge.EditMessage(convoID, "whatsapp:recent", "updated text")
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			bridge.mu.Lock()
			saved := bridge.client
			bridge.client = nil
			bridge.mu.Unlock()
			bridge.mu.Lock()
			bridge.client = saved
			bridge.mu.Unlock()
		}
	}()
	wg.Wait()
}

func TestResolveWhatsAppReplyStanzaIDForProjectedAndEchoedReplies(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "wa-edit-reply.db")
	store, err := db.New(dbPath)
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	const convoID = "whatsapp:15550004444@s.whatsapp.net"
	nowMS := time.Now().UnixMilli()
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: convoID, Name: "Peer",
		Participants:  `[{"name":"Peer","number":"+15550004444"}]`,
		LastMessageTS: nowMS, SourcePlatform: "whatsapp",
	}); err != nil {
		t.Fatalf("UpsertConversation(): %v", err)
	}
	for _, m := range []*db.Message{
		{
			MessageID: "whatsapp:original", ConversationID: convoID,
			Body: "bare source parent", TimestampMS: nowMS - 10_000,
			Status: "delivered", SourcePlatform: "whatsapp", SourceID: "remote-1",
		},
		{
			// Colliding parent whose legacy message_id equals "whatsapp:" + original's source_id.
			MessageID: "whatsapp:remote-1", ConversationID: convoID,
			Body: "colliding parent", TimestampMS: nowMS - 9_000,
			Status: "delivered", SourcePlatform: "whatsapp", SourceID: "remote-2",
		},
		{
			MessageID: "whatsapp:wa-r5-lid", ConversationID: convoID,
			Body: "prefixed source parent", TimestampMS: nowMS - 8_000,
			Status: "delivered", SourcePlatform: "whatsapp", SourceID: "whatsapp:wa-r5-explicit-source",
		},
		{
			// Unrelated message whose local message_id collides with an absent
			// quoted parent's stanza ("remote-absent-parent").
			MessageID: "whatsapp:remote-absent-parent", ConversationID: convoID,
			Body: "unrelated colliding message", TimestampMS: nowMS - 7_000,
			Status: "delivered", SourcePlatform: "whatsapp", SourceID: "unrelated-real-stanza",
		},
		{
			// Pre-upgrade reply storing wire stanza "whatsapp:remote-1" (quoting
			// whatsapp:original whose SourceID is "remote-1", NOT colliding whatsapp:remote-1)
			// with NO row in whatsapp_reply_quote_stanzas.
			MessageID: "whatsapp:pre-upgrade-reply", ConversationID: convoID,
			Body: "pre-upgrade reply", TimestampMS: nowMS - 800,
			Status: "delivered", IsFromMe: true, ReplyToID: "whatsapp:remote-1",
			SourcePlatform: "whatsapp", SourceID: "pre-upgrade-reply",
		},
	} {
		if err := store.UpsertMessage(m); err != nil {
			t.Fatalf("UpsertMessage(%s): %v", m.MessageID, err)
		}
	}
	// Post-upgrade projected reply to Parent A (persisting authoritative stanza "remote-1").
	if _, wrote, err := store.RecordConfirmedSendPreservingConversationWithGuard(&db.Message{
		MessageID: "whatsapp:reply-to-bare", ConversationID: convoID,
		Body: "projected reply to bare source parent", TimestampMS: nowMS - 1_000,
		Status: "sent", IsFromMe: true, ReplyToID: "whatsapp:original",
		ReplyQuoteStanzaID: "remote-1", SourcePlatform: "whatsapp", SourceID: "reply-to-bare",
	}, nil); err != nil || !wrote {
		t.Fatalf("RecordConfirmedSend(reply-to-bare) = (%v, %v)", wrote, err)
	}
	// Post-upgrade echoed reply to colliding Parent B (incoming wire stanza "whatsapp:remote-2"
	// resolves local ReplyToID to "whatsapp:remote-1" while persisting stanza "remote-2").
	if err := store.StoreWhatsAppEchoAndDeliveryEvidence(&db.Message{
		MessageID: "whatsapp:reply-to-colliding-b", ConversationID: convoID,
		Body: "echoed reply to colliding parent B", TimestampMS: nowMS - 950,
		Status: "delivered", IsFromMe: true, ReplyToID: "whatsapp:remote-2",
		SourcePlatform: "whatsapp", SourceID: "reply-to-colliding-b",
	}); err != nil {
		t.Fatalf("StoreWhatsAppEchoAndDeliveryEvidence(reply-to-colliding-b): %v", err)
	}
	if gotB, err := store.GetMessageByID("whatsapp:reply-to-colliding-b"); err != nil || gotB == nil || gotB.ReplyToID != "whatsapp:remote-1" {
		t.Fatalf("reply-to-colliding-b stored ReplyToID = (%+v, %v), want whatsapp:remote-1", gotB, err)
	}
	// Post-upgrade echoed reply to prefixed-source parent (incoming wire stanza
	// "whatsapp:wa-r5-explicit-source" resolves local ReplyToID to "whatsapp:wa-r5-lid").
	if err := store.StoreWhatsAppEchoAndDeliveryEvidence(&db.Message{
		MessageID: "whatsapp:reply-to-prefixed", ConversationID: convoID,
		Body: "echoed reply to prefixed source parent", TimestampMS: nowMS - 900,
		Status: "delivered", IsFromMe: true, ReplyToID: "whatsapp:wa-r5-explicit-source",
		SourcePlatform: "whatsapp", SourceID: "reply-to-prefixed",
	}); err != nil {
		t.Fatalf("StoreWhatsAppEchoAndDeliveryEvidence(reply-to-prefixed): %v", err)
	}
	if gotP, err := store.GetMessageByID("whatsapp:reply-to-prefixed"); err != nil || gotP == nil || gotP.ReplyToID != "whatsapp:wa-r5-lid" {
		t.Fatalf("reply-to-prefixed stored ReplyToID = (%+v, %v), want whatsapp:wa-r5-lid", gotP, err)
	}
	// Reply to an absent parent whose stanza collides with an unrelated local message_id:
	// echo storage deliberately leaves local ReplyToID empty while retaining authoritative
	// stanza "remote-absent-parent". Editing must still preserve "remote-absent-parent".
	if err := store.StoreWhatsAppEchoAndDeliveryEvidence(&db.Message{
		MessageID: "whatsapp:reply-to-absent-colliding", ConversationID: convoID,
		Body: "reply to absent colliding parent", TimestampMS: nowMS - 850,
		Status: "delivered", IsFromMe: true, ReplyToID: "whatsapp:remote-absent-parent",
		SourcePlatform: "whatsapp", SourceID: "reply-to-absent-colliding",
	}); err != nil {
		t.Fatalf("StoreWhatsAppEchoAndDeliveryEvidence(reply-to-absent-colliding): %v", err)
	}
	if gotA, err := store.GetMessageByID("whatsapp:reply-to-absent-colliding"); err != nil || gotA == nil || gotA.ReplyToID != "" {
		t.Fatalf("reply-to-absent-colliding stored ReplyToID = (%+v, %v), want empty navigation link", gotA, err)
	}

	b := connectedMediaTestBridge()
	b.store = store
	b.logger = zerolog.Nop()

	originalSend := sendTextMessage
	originalIsConnected := clientIsConnected
	defer func() {
		sendTextMessage = originalSend
		clientIsConnected = originalIsConnected
	}()
	clientIsConnected = func(*whatsmeow.Client) bool { return true }

	var gotMessage *waE2E.Message
	sendTextMessage = func(_ *whatsmeow.Client, _ context.Context, _ watypes.JID, message *waE2E.Message, _ ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
		gotMessage = message
		return whatsmeow.SendResponse{ID: "edit-stanza-reply-test", Timestamp: time.Now()}, nil
	}

	cases := []struct {
		name         string
		replyMsgID   string
		wantStanzaID string
	}{
		{name: "projected reply to bare source_id parent A", replyMsgID: "whatsapp:reply-to-bare", wantStanzaID: "remote-1"},
		{name: "echoed reply to colliding parent B (stored reply_to_id whatsapp:remote-1)", replyMsgID: "whatsapp:reply-to-colliding-b", wantStanzaID: "remote-2"},
		{name: "echoed reply to prefixed source_id parent", replyMsgID: "whatsapp:reply-to-prefixed", wantStanzaID: "wa-r5-explicit-source"},
		{name: "echoed reply to absent parent with empty navigation link", replyMsgID: "whatsapp:reply-to-absent-colliding", wantStanzaID: "remote-absent-parent"},
		{name: "pre-upgrade reply with colliding wire stanza ID", replyMsgID: "whatsapp:pre-upgrade-reply", wantStanzaID: "remote-1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotMessage = nil
			if _, err := b.EditMessage(convoID, tc.replyMsgID, "edited body for "+tc.name); err != nil {
				t.Fatalf("EditMessage(%q): %v", tc.replyMsgID, err)
			}
			pm := gotMessage.GetEditedMessage().GetMessage().GetProtocolMessage()
			if pm == nil || pm.GetType() != waE2E.ProtocolMessage_MESSAGE_EDIT {
				t.Fatalf("unexpected edit protocol message: %+v", gotMessage)
			}
			gotStanza := pm.GetEditedMessage().GetExtendedTextMessage().GetContextInfo().GetStanzaID()
			if gotStanza != tc.wantStanzaID {
				t.Fatalf("EditMessage(%q) outgoing StanzaID = %q, want %q", tc.replyMsgID, gotStanza, tc.wantStanzaID)
			}
		})
	}

	const mergedConvoID = "whatsapp:15550005555@s.whatsapp.net"
	if err := store.MergeConversationIDs(convoID, mergedConvoID); err != nil {
		t.Fatalf("MergeConversationIDs(): %v", err)
	}
	t.Run("merged conversation preserves colliding parent B quote stanza", func(t *testing.T) {
		gotMessage = nil
		if _, err := b.EditMessage(mergedConvoID, "whatsapp:reply-to-colliding-b", "edited after merge"); err != nil {
			t.Fatalf("EditMessage(after merge): %v", err)
		}
		pm := gotMessage.GetEditedMessage().GetMessage().GetProtocolMessage()
		if pm == nil || pm.GetType() != waE2E.ProtocolMessage_MESSAGE_EDIT {
			t.Fatalf("unexpected edit protocol message: %+v", gotMessage)
		}
		if gotStanza := pm.GetEditedMessage().GetExtendedTextMessage().GetContextInfo().GetStanzaID(); gotStanza != "remote-2" {
			t.Fatalf("EditMessage(after merge) outgoing StanzaID = %q, want %q", gotStanza, "remote-2")
		}
	})

	t.Run("stanza lookup failure propagates error instead of falling back to reply_to_id", func(t *testing.T) {
		rawDB, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatalf("sql.Open(): %v", err)
		}
		if _, err := rawDB.Exec(`DROP TABLE whatsapp_reply_quote_stanzas`); err != nil {
			_ = rawDB.Close()
			t.Fatalf("DROP TABLE whatsapp_reply_quote_stanzas: %v", err)
		}
		if err := rawDB.Close(); err != nil {
			t.Fatalf("rawDB.Close(): %v", err)
		}

		gotMessage = nil
		if _, err := b.EditMessage(mergedConvoID, "whatsapp:reply-to-colliding-b", "edited with stanza lookup error"); err == nil {
			t.Fatalf("EditMessage(dropped stanza table) succeeded (sent=%+v), want lookup error", gotMessage)
		}
		if gotMessage != nil {
			t.Fatalf("EditMessage(dropped stanza table) dispatched wire edit %+v, want no send on lookup failure", gotMessage)
		}
	})
}
