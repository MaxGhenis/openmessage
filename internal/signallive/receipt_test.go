package signallive

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/rs/zerolog"
	_ "modernc.org/sqlite"

	"github.com/maxghenis/openmessage/internal/db"
)

func newReceiptTestStore(t *testing.T) *db.Store {
	t.Helper()
	store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func TestHandleReceiptMessageUpdatesDirectMessagesAndEmitsCallbacks(t *testing.T) {
	store := newReceiptTestStore(t)
	for _, msg := range []*db.Message{
		{
			MessageID:      "signal:1700000000100",
			ConversationID: "signal:+15551234567",
			SenderNumber:   "+15550000000",
			Body:           "first",
			TimestampMS:    1700000000100,
			Status:         "sent",
			IsFromMe:       true,
			SourcePlatform: "signal",
			SourceID:       "1700000000100",
		},
		{
			MessageID:      "signal:local:abc123",
			ConversationID: "signal:+15551234567",
			SenderNumber:   "+15550000000",
			Body:           "second",
			TimestampMS:    1700000000200,
			Status:         "OUTGOING_SENDING",
			IsFromMe:       true,
			SourcePlatform: "signal",
			SourceID:       "local:abc123",
		},
	} {
		if err := store.UpsertMessage(msg); err != nil {
			t.Fatalf("seed message %s: %v", msg.MessageID, err)
		}
	}

	var changed []string
	convoChanges := 0
	bridge := &Bridge{
		store:        store,
		logger:       zerolog.Nop(),
		configDir:    t.TempDir(),
		contactByACI: map[string]string{},
		callbacks: Callbacks{
			OnMessagesChange: func(conversationID string) {
				changed = append(changed, conversationID)
			},
			OnConversationsChange: func() {
				convoChanges++
			},
		},
	}

	deliveryLine := []byte(`{"account":"+15550000000","envelope":{"sourceNumber":"+15551234567","timestamp":1700000000500,"receiptMessage":{"when":1700000000500,"isDelivery":true,"timestamps":[1700000000100,1700000000200]}}}`)
	if processed, err := bridge.processReceiveLine("+15550000000", deliveryLine, true); err != nil || !processed {
		t.Fatalf("processReceiveLine(delivery) = (%v, %v), want (true, nil)", processed, err)
	}

	for _, id := range []string{"signal:1700000000100", "signal:local:abc123"} {
		msg, err := store.GetMessageByID(id)
		if err != nil {
			t.Fatalf("GetMessageByID(%s): %v", id, err)
		}
		if msg == nil || msg.Status != "delivered" {
			t.Fatalf("%s status = %+v, want delivered", id, msg)
		}
	}
	if len(changed) != 1 || changed[0] != "signal:+15551234567" || convoChanges != 1 {
		t.Fatalf("callbacks after delivery: changed=%v convoChanges=%d", changed, convoChanges)
	}

	readLine := []byte(`{"account":"+15550000000","envelope":{"sourceNumber":"+15551234567","timestamp":1700000000600,"receiptMessage":{"when":1700000000600,"isRead":true,"timestamps":[1700000000100]}}}`)
	if processed, err := bridge.processReceiveLine("+15550000000", readLine, true); err != nil || !processed {
		t.Fatalf("processReceiveLine(read) = (%v, %v), want (true, nil)", processed, err)
	}
	msg1, err := store.GetMessageByID("signal:1700000000100")
	if err != nil {
		t.Fatalf("GetMessageByID() after read: %v", err)
	}
	if msg1.Status != "read" {
		t.Fatalf("status after read = %q, want read", msg1.Status)
	}
	msg2, err := store.GetMessageByID("signal:local:abc123")
	if err != nil {
		t.Fatalf("GetMessageByID(second) after read: %v", err)
	}
	if msg2.Status != "delivered" {
		t.Fatalf("second status = %q, want delivered", msg2.Status)
	}
	if len(changed) != 2 || convoChanges != 2 {
		t.Fatalf("callbacks after read: changed=%v convoChanges=%d", changed, convoChanges)
	}

	// Monotonic: late delivery receipt must not downgrade "read" or emit callbacks.
	lateDelivery := []byte(`{"account":"+15550000000","envelope":{"sourceNumber":"+15551234567","timestamp":1700000000700,"receiptMessage":{"when":1700000000700,"type":"DELIVERY","timestamps":[1700000000100]}}}`)
	if processed, err := bridge.processReceiveLine("+15550000000", lateDelivery, true); err != nil || !processed {
		t.Fatalf("processReceiveLine(lateDelivery) = (%v, %v), want (true, nil)", processed, err)
	}
	msg1, _ = store.GetMessageByID("signal:1700000000100")
	if msg1.Status != "read" {
		t.Fatalf("status after late delivery = %q, want read", msg1.Status)
	}
	if len(changed) != 2 || convoChanges != 2 {
		t.Fatalf("late delivery emitted unexpected callbacks: changed=%v convoChanges=%d", changed, convoChanges)
	}
	if status := bridge.receiveRecoveryStatus(); status != nil {
		t.Fatalf("unexpected recovery quarantine: %+v", status)
	}
}

func TestHandleReceiptMessageSupportsTypeVariantsAndACIResolution(t *testing.T) {
	store := newReceiptTestStore(t)
	for _, msg := range []*db.Message{
		{
			MessageID:      "signal:1700000001000",
			ConversationID: "signal:+15551234567",
			SenderNumber:   "+15550000000",
			Body:           "aci to e164",
			TimestampMS:    1700000001000,
			Status:         "sent",
			IsFromMe:       true,
			SourcePlatform: "signal",
			SourceID:       "1700000001000",
		},
		{
			MessageID:      "signal:1700000002000",
			ConversationID: "signal:aci-peer-2",
			SenderNumber:   "+15550000000",
			Body:           "e164 to aci",
			TimestampMS:    1700000002000,
			Status:         "sent",
			IsFromMe:       true,
			SourcePlatform: "signal",
			SourceID:       "1700000002000",
		},
		{
			MessageID:      "signal:1700000003000",
			ConversationID: "signal:+15551234567",
			SenderNumber:   "+15550000000",
			Body:           "wrapped viewed",
			TimestampMS:    1700000003000,
			Status:         "delivered",
			IsFromMe:       true,
			SourcePlatform: "signal",
			SourceID:       "1700000003000",
		},
	} {
		if err := store.UpsertMessage(msg); err != nil {
			t.Fatalf("seed message %s: %v", msg.MessageID, err)
		}
	}

	bridge := &Bridge{
		store:  store,
		logger: zerolog.Nop(),
		contactByACI: map[string]string{
			"aci-peer-1": "+15551234567",
			"aci-peer-2": "+15559876543",
		},
	}

	// Receipt with only sourceServiceId resolves to +15551234567 via contactByACI.
	aciLine := []byte(`{"account":"+15550000000","envelope":{"sourceServiceId":"aci-peer-1","timestamp":1700000001500,"receiptMessage":{"when":1700000001500,"type":"READ","timestamps":[1700000001000]}}}`)
	if processed, err := bridge.processReceiveLine("+15550000000", aciLine, true); err != nil || !processed {
		t.Fatalf("processReceiveLine(aci) = (%v, %v), want (true, nil)", processed, err)
	}
	if m, _ := store.GetMessageByID("signal:1700000001000"); m == nil || m.Status != "read" {
		t.Fatalf("aci->e164 message = %+v, want read", m)
	}

	// Receipt with sourceNumber matches conversation stored under signal:<aci>.
	e164Line := []byte(`{"account":"+15550000000","envelope":{"sourceNumber":"+15559876543","timestamp":1700000002500,"receiptMessage":{"when":1700000002500,"isViewed":true,"timestamps":[1700000002000]}}}`)
	if processed, err := bridge.processReceiveLine("+15550000000", e164Line, true); err != nil || !processed {
		t.Fatalf("processReceiveLine(e164) = (%v, %v), want (true, nil)", processed, err)
	}
	if m, _ := store.GetMessageByID("signal:1700000002000"); m == nil || m.Status != "read" {
		t.Fatalf("e164->aci message = %+v, want read", m)
	}

	// Result-wrapped payload with type=VIEWED.
	wrappedLine := []byte(`{"result":{"account":"+15550000000","envelope":{"sourceNumber":"+15551234567","timestamp":1700000003500,"receiptMessage":{"when":1700000003500,"type":"VIEWED","timestamps":[1700000003000]}}}}`)
	if processed, err := bridge.processReceiveLine("+15550000000", wrappedLine, true); err != nil || !processed {
		t.Fatalf("processReceiveLine(wrapped) = (%v, %v), want (true, nil)", processed, err)
	}
	if m, _ := store.GetMessageByID("signal:1700000003000"); m == nil || m.Status != "read" {
		t.Fatalf("wrapped message = %+v, want read", m)
	}
}

func TestHandleReceiptMessageGroupAndCollisionGuards(t *testing.T) {
	store := newReceiptTestStore(t)

	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: "signal-group:empty-roster",
		Name:           "Live Group",
		IsGroup:        true,
		Participants:   "[]",
		LastMessageTS:  1700000004000,
		SourcePlatform: "signal",
	}); err != nil {
		t.Fatalf("seed empty-roster group: %v", err)
	}
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: "signal-group:populated-roster",
		Name:           "Imported Group",
		IsGroup:        true,
		Participants:   `[{"name":"Alice","number":"+15551111111"},{"name":"Bob","number":"+15552222222"}]`,
		LastMessageTS:  1700000005000,
		SourcePlatform: "signal",
	}); err != nil {
		t.Fatalf("seed populated-roster group: %v", err)
	}

	for _, msg := range []*db.Message{
		{
			MessageID:      "signal:1700000004000",
			ConversationID: "signal-group:empty-roster",
			SenderNumber:   "+15550000000",
			Body:           "live group msg",
			TimestampMS:    1700000004000,
			Status:         "sent",
			IsFromMe:       true,
			SourcePlatform: "signal",
			SourceID:       "1700000004000",
		},
		{
			MessageID:      "signal:1700000004000-dm",
			ConversationID: "signal:+15559999999",
			SenderNumber:   "+15550000000",
			Body:           "unrelated 1:1 colliding ts",
			TimestampMS:    1700000004000,
			Status:         "sent",
			IsFromMe:       true,
			SourcePlatform: "signal",
			SourceID:       "1700000004000-dm",
		},
		{
			MessageID:      "signal:1700000005000",
			ConversationID: "signal-group:populated-roster",
			SenderNumber:   "+15550000000",
			Body:           "imported group msg",
			TimestampMS:    1700000005000,
			Status:         "sent",
			IsFromMe:       true,
			SourcePlatform: "signal",
			SourceID:       "1700000005000",
		},
		{
			MessageID:      "signal:1700000006000-dm",
			ConversationID: "signal:+15551111111",
			SenderNumber:   "+15550000000",
			Body:           "alice 1:1",
			TimestampMS:    1700000006000,
			Status:         "sent",
			IsFromMe:       true,
			SourcePlatform: "signal",
			SourceID:       "1700000006000-dm",
		},
		{
			MessageID:      "signal:1700000006000-grp",
			ConversationID: "signal-group:empty-roster",
			SenderNumber:   "+15550000000",
			Body:           "group colliding with alice 1:1",
			TimestampMS:    1700000006000,
			Status:         "sent",
			IsFromMe:       true,
			SourcePlatform: "signal",
			SourceID:       "1700000006000-grp",
		},
	} {
		if err := store.UpsertMessage(msg); err != nil {
			t.Fatalf("seed message %s: %v", msg.MessageID, err)
		}
	}

	bridge := &Bridge{store: store, logger: zerolog.Nop(), contactByACI: map[string]string{}}

	// P2P group receipt (no groupId) from Alice updates unpopulated group, NOT Bob's 1:1 DM.
	groupReceipt := []byte(`{"account":"+15550000000","envelope":{"sourceNumber":"+15551111111","timestamp":1700000004500,"receiptMessage":{"when":1700000004500,"isRead":true,"timestamps":[1700000004000]}}}`)
	if processed, err := bridge.processReceiveLine("+15550000000", groupReceipt, true); err != nil || !processed {
		t.Fatalf("processReceiveLine(groupReceipt) = (%v, %v)", processed, err)
	}
	if m, _ := store.GetMessageByID("signal:1700000004000"); m == nil || m.Status != "read" {
		t.Fatalf("live group msg = %+v, want read", m)
	}
	if m, _ := store.GetMessageByID("signal:1700000004000-dm"); m == nil || m.Status != "sent" {
		t.Fatalf("unrelated 1:1 DM = %+v, want sent (unchanged)", m)
	}

	// Non-member Carol must NOT update populated-roster group.
	nonMemberReceipt := []byte(`{"account":"+15550000000","envelope":{"sourceNumber":"+15553333333","timestamp":1700000005500,"receiptMessage":{"when":1700000005500,"isDelivery":true,"timestamps":[1700000005000]}}}`)
	if processed, err := bridge.processReceiveLine("+15550000000", nonMemberReceipt, true); err != nil || !processed {
		t.Fatalf("processReceiveLine(nonMember) = (%v, %v)", processed, err)
	}
	if m, _ := store.GetMessageByID("signal:1700000005000"); m == nil || m.Status != "sent" {
		t.Fatalf("populated group after non-member = %+v, want sent", m)
	}

	// Member Bob DOES update populated-roster group.
	memberReceipt := []byte(`{"account":"+15550000000","envelope":{"sourceNumber":"+15552222222","timestamp":1700000005600,"receiptMessage":{"when":1700000005600,"isDelivery":true,"timestamps":[1700000005000]}}}`)
	if processed, err := bridge.processReceiveLine("+15550000000", memberReceipt, true); err != nil || !processed {
		t.Fatalf("processReceiveLine(member) = (%v, %v)", processed, err)
	}
	if m, _ := store.GetMessageByID("signal:1700000005000"); m == nil || m.Status != "delivered" {
		t.Fatalf("populated group after member = %+v, want delivered", m)
	}

	// Confirmed 1:1 match takes precedence over unverified empty-roster group fallback at same ts.
	dmPriorityReceipt := []byte(`{"account":"+15550000000","envelope":{"sourceNumber":"+15551111111","timestamp":1700000006500,"receiptMessage":{"when":1700000006500,"isRead":true,"timestamps":[1700000006000]}}}`)
	if processed, err := bridge.processReceiveLine("+15550000000", dmPriorityReceipt, true); err != nil || !processed {
		t.Fatalf("processReceiveLine(dmPriority) = (%v, %v)", processed, err)
	}
	if m, _ := store.GetMessageByID("signal:1700000006000-dm"); m == nil || m.Status != "read" {
		t.Fatalf("alice 1:1 = %+v, want read", m)
	}
	if m, _ := store.GetMessageByID("signal:1700000006000-grp"); m == nil || m.Status != "sent" {
		t.Fatalf("colliding unverified group = %+v, want sent (untouched)", m)
	}

	// Ambiguous collision across TWO unpopulated groups must update neither.
	for _, grp := range []struct {
		convoID string
		msgID   string
	}{
		{"signal-group:ambig-1", "signal:1700000006500-a"},
		{"signal-group:ambig-2", "signal:1700000006500-b"},
	} {
		if err := store.UpsertConversation(&db.Conversation{
			ConversationID: grp.convoID,
			Name:           grp.convoID,
			IsGroup:        true,
			Participants:   "[]",
			LastMessageTS:  1700000006500,
			SourcePlatform: "signal",
		}); err != nil {
			t.Fatalf("seed %s: %v", grp.convoID, err)
		}
		if err := store.UpsertMessage(&db.Message{
			MessageID:      grp.msgID,
			ConversationID: grp.convoID,
			SenderNumber:   "+15550000000",
			Body:           "ambiguous group msg",
			TimestampMS:    1700000006500,
			Status:         "sent",
			IsFromMe:       true,
			SourcePlatform: "signal",
			SourceID:       "1700000006500-" + grp.convoID,
		}); err != nil {
			t.Fatalf("seed %s: %v", grp.msgID, err)
		}
	}
	ambigReceipt := []byte(`{"account":"+15550000000","envelope":{"sourceNumber":"+15551111111","timestamp":1700000006900,"receiptMessage":{"when":1700000006900,"isRead":true,"timestamps":[1700000006500]}}}`)
	if processed, err := bridge.processReceiveLine("+15550000000", ambigReceipt, true); err != nil || !processed {
		t.Fatalf("processReceiveLine(ambigReceipt) = (%v, %v)", processed, err)
	}
	for _, msgID := range []string{"signal:1700000006500-a", "signal:1700000006500-b"} {
		if m, _ := store.GetMessageByID(msgID); m == nil || m.Status != "sent" {
			t.Fatalf("%s = %+v, want sent (ambiguous multi-group skipped)", msgID, m)
		}
	}
}

func TestHandleReceiptMessageIgnoresSelfEmptyAndUnrelatedWithoutQuarantine(t *testing.T) {
	store := newReceiptTestStore(t)
	if err := store.UpsertMessage(&db.Message{
		MessageID:      "signal:1700000007000",
		ConversationID: "signal:+15550000000",
		SenderNumber:   "+15550000000",
		Body:           "note to self",
		TimestampMS:    1700000007000,
		Status:         "sent",
		IsFromMe:       true,
		SourcePlatform: "signal",
		SourceID:       "1700000007000",
	}); err != nil {
		t.Fatalf("seed message: %v", err)
	}

	bridge := &Bridge{
		store:        store,
		logger:       zerolog.Nop(),
		configDir:    t.TempDir(),
		contactByACI: map[string]string{},
	}

	ignored := []string{
		`{"account":"+15550000000","envelope":{"sourceNumber":"+15550000000","timestamp":1700000007100,"receiptMessage":{"when":1700000007100,"isRead":true,"timestamps":[1700000007000]}}}`,
		`{"account":"+15550000000","envelope":{"sourceNumber":"+15551234567","timestamp":1700000007200,"receiptMessage":{"when":1700000007200,"isRead":true,"timestamps":[]}}}`,
		`{"account":"+15550000000","envelope":{"sourceNumber":"+15551234567","timestamp":1700000007300,"receiptMessage":{"when":1700000007300,"isDelivery":true,"timestamps":[9999999999999]}}}`,
		`{"account":"+15550000000","envelope":{"sourceNumber":"+15551234567","timestamp":1700000007400,"receiptMessage":{"when":1700000007400}}}`,
		`{"account":"+15550000000","envelope":{"timestamp":1700000007500,"receiptMessage":{"when":1700000007500,"isDelivery":true,"timestamps":[1700000007000]}}}`,
	}
	for _, raw := range ignored {
		if processed, err := bridge.processReceiveLine("+15550000000", []byte(raw), true); err != nil || !processed {
			t.Fatalf("processReceiveLine(%s) = (%v, %v), want (true, nil)", raw, processed, err)
		}
	}

	if m, _ := store.GetMessageByID("signal:1700000007000"); m == nil || m.Status != "sent" {
		t.Fatalf("note-to-self message = %+v, want sent", m)
	}
	if status := bridge.receiveRecoveryStatus(); status != nil {
		t.Fatalf("ignored receipt payload was quarantined: %+v", status)
	}
}

func TestHandleDataMessageAdvancesSignalReadOnReplyQuoteReactionAndPreservesStatusOnSentSync(t *testing.T) {
	store := newReceiptTestStore(t)
	for _, msg := range []*db.Message{
		{
			MessageID:      "signal:1700000010000",
			ConversationID: "signal:+15551234567",
			SenderNumber:   "+15550000000",
			Body:           "first dm",
			TimestampMS:    1700000010000,
			Status:         "sent",
			IsFromMe:       true,
			SourcePlatform: "signal",
			SourceID:       "1700000010000",
		},
		{
			MessageID:      "signal:1700000019000",
			ConversationID: "signal:+15551234567",
			SenderNumber:   "+15550000000",
			Body:           "concurrent dm",
			TimestampMS:    1700000019000,
			Status:         "sent",
			IsFromMe:       true,
			SourcePlatform: "signal",
			SourceID:       "1700000019000",
		},
		{
			MessageID:      "signal:1700000030000",
			ConversationID: "signal-group:grp1",
			SenderNumber:   "+15550000000",
			Body:           "group quoted",
			TimestampMS:    1700000030000,
			Status:         "sent",
			IsFromMe:       true,
			SourcePlatform: "signal",
			SourceID:       "1700000030000",
		},
		{
			MessageID:      "signal:1700000031000",
			ConversationID: "signal-group:grp1",
			SenderNumber:   "+15550000000",
			Body:           "group reacted",
			TimestampMS:    1700000031000,
			Status:         "sent",
			IsFromMe:       true,
			SourcePlatform: "signal",
			SourceID:       "1700000031000",
		},
		{
			MessageID:      "signal:1700000032000",
			ConversationID: "signal-group:grp1",
			SenderNumber:   "+15550000000",
			Body:           "group other",
			TimestampMS:    1700000032000,
			Status:         "sent",
			IsFromMe:       true,
			SourcePlatform: "signal",
			SourceID:       "1700000032000",
		},
	} {
		if err := store.UpsertMessage(msg); err != nil {
			t.Fatalf("seed %s: %v", msg.MessageID, err)
		}
	}

	bridge := &Bridge{store: store, logger: zerolog.Nop(), contactByACI: map[string]string{}}

	// 1:1 incoming reply at 1700000020000 marks 1700000010000 read, leaves 1700000019000 (1s before) sent.
	dmReply := []byte(`{"account":"+15550000000","envelope":{"sourceNumber":"+15551234567","timestamp":1700000020000,"dataMessage":{"timestamp":1700000020000,"message":"got it"}}}`)
	if processed, err := bridge.processReceiveLine("+15550000000", dmReply, true); err != nil || !processed {
		t.Fatalf("processReceiveLine(dmReply) = (%v, %v)", processed, err)
	}
	if m, _ := store.GetMessageByID("signal:1700000010000"); m == nil || m.Status != "read" {
		t.Fatalf("first dm = %+v, want read", m)
	}
	if m, _ := store.GetMessageByID("signal:1700000019000"); m == nil || m.Status != "sent" {
		t.Fatalf("concurrent dm = %+v, want sent", m)
	}

	// Group quote reply marks only the quoted outgoing message read.
	groupQuote := []byte(`{"account":"+15550000000","envelope":{"sourceNumber":"+15551234567","timestamp":1700000040000,"dataMessage":{"timestamp":1700000040000,"message":"replying","groupInfo":{"groupId":"grp1"},"quote":{"timestamp":1700000030000,"author":"+15550000000","text":"group quoted"}}}}`)
	if processed, err := bridge.processReceiveLine("+15550000000", groupQuote, true); err != nil || !processed {
		t.Fatalf("processReceiveLine(groupQuote) = (%v, %v)", processed, err)
	}
	if m, _ := store.GetMessageByID("signal:1700000030000"); m == nil || m.Status != "read" {
		t.Fatalf("group quoted = %+v, want read", m)
	}
	if m, _ := store.GetMessageByID("signal:1700000032000"); m == nil || m.Status != "sent" {
		t.Fatalf("group other = %+v, want sent", m)
	}

	// Group reaction marks reacted outgoing message read.
	groupReaction := []byte(`{"account":"+15550000000","envelope":{"sourceNumber":"+15551234567","timestamp":1700000041000,"dataMessage":{"timestamp":1700000041000,"groupInfo":{"groupId":"grp1"},"reaction":{"emoji":"👍","targetAuthorNumber":"+15550000000","targetSentTimestamp":1700000031000}}}}`)
	if processed, err := bridge.processReceiveLine("+15550000000", groupReaction, true); err != nil || !processed {
		t.Fatalf("processReceiveLine(groupReaction) = (%v, %v)", processed, err)
	}
	if m, _ := store.GetMessageByID("signal:1700000031000"); m == nil || m.Status != "read" {
		t.Fatalf("group reacted = %+v, want read", m)
	}

	// Subsequent SentMessage sync echo must not downgrade read back to sent.
	sentSync := []byte(`{"account":"+15550000000","envelope":{"sourceNumber":"+15550000000","timestamp":1700000042000,"syncMessage":{"sentMessage":{"destinationNumber":"+15551234567","timestamp":1700000010000,"message":"first dm"}}}}`)
	if processed, err := bridge.processReceiveLine("+15550000000", sentSync, true); err != nil || !processed {
		t.Fatalf("processReceiveLine(sentSync) = (%v, %v)", processed, err)
	}
	if m, _ := store.GetMessageByID("signal:1700000010000"); m == nil || m.Status != "read" {
		t.Fatalf("first dm after sentSync = %+v, want read preserved", m)
	}

	// v2wire.Projector-style row (TimestampMS = UpdatedAtMS != canonical resultRemoteID) matches both receiptMessage and quote reply.
	for _, row := range []*db.Message{
		{
			MessageID:      "signal:1700000050000",
			ConversationID: "signal:+15551234567",
			SenderNumber:   "+15550000000",
			Body:           "projected receipt",
			TimestampMS:    1700000050450,
			Status:         "sent",
			IsFromMe:       true,
			SourcePlatform: "signal",
			SourceID:       "1700000050000",
		},
		{
			MessageID:      "signal:1700000060000",
			ConversationID: "signal-group:grp1",
			SenderNumber:   "+15550000000",
			Body:           "projected group quote",
			TimestampMS:    1700000060450,
			Status:         "sent",
			IsFromMe:       true,
			SourcePlatform: "signal",
			SourceID:       "1700000060000",
		},
	} {
		if err := store.UpsertMessage(row); err != nil {
			t.Fatalf("seed projected %s: %v", row.MessageID, err)
		}
	}
	projectedReceipt := []byte(`{"account":"+15550000000","envelope":{"sourceNumber":"+15551234567","timestamp":1700000051000,"receiptMessage":{"when":1700000051000,"isDelivery":true,"timestamps":[1700000050000]}}}`)
	if processed, err := bridge.processReceiveLine("+15550000000", projectedReceipt, true); err != nil || !processed {
		t.Fatalf("processReceiveLine(projectedReceipt) = (%v, %v)", processed, err)
	}
	if m, _ := store.GetMessageByID("signal:1700000050000"); m == nil || m.Status != "delivered" {
		t.Fatalf("projected dm = %+v, want delivered", m)
	}
	projectedQuote := []byte(`{"account":"+15550000000","envelope":{"sourceNumber":"+15551234567","timestamp":1700000061000,"dataMessage":{"timestamp":1700000061000,"message":"quoted","groupInfo":{"groupId":"grp1"},"quote":{"timestamp":1700000060000,"author":"+15550000000","text":"projected group quote"}}}}`)
	if processed, err := bridge.processReceiveLine("+15550000000", projectedQuote, true); err != nil || !processed {
		t.Fatalf("processReceiveLine(projectedQuote) = (%v, %v)", processed, err)
	}
	if m, _ := store.GetMessageByID("signal:1700000060000"); m == nil || m.Status != "read" {
		t.Fatalf("projected group quote = %+v, want read", m)
	}
}

func TestHandleReceiptMessageSkipsContactRefreshOnUnmatchedTimestamps(t *testing.T) {
	store := newReceiptTestStore(t)
	origRun := runSignalCLI
	defer func() { runSignalCLI = origRun }()

	cliCalls := 0
	runSignalCLI = func(ctx context.Context, configDir string, args ...string) ([]byte, error) {
		cliCalls++
		return nil, nil
	}

	bridge := &Bridge{
		store:        store,
		logger:       zerolog.Nop(),
		configDir:    t.TempDir(),
		contactByACI: map[string]string{},
	}
	unmatchedACI := []byte(`{"account":"+15550000000","envelope":{"sourceServiceId":"unknown-aci-uuid","timestamp":1700000070100,"receiptMessage":{"when":1700000070100,"isRead":true,"timestamps":[1700000070000]}}}`)
	if processed, err := bridge.processReceiveLine("+15550000000", unmatchedACI, true); err != nil || !processed {
		t.Fatalf("processReceiveLine(unmatchedACI) = (%v, %v)", processed, err)
	}
	if cliCalls != 0 {
		t.Fatalf("cliCalls = %d, want 0 when no timestamp candidates match", cliCalls)
	}
}

func TestHandleReceiptMessageConcurrentReadNotDowngradedByDelivery(t *testing.T) {
	store := newReceiptTestStore(t)
	if err := store.UpsertMessage(&db.Message{
		MessageID:      "signal:1700000080000",
		ConversationID: "signal:+15551234567",
		SenderNumber:   "+15550000000",
		Body:           "race window test",
		TimestampMS:    1700000080000,
		Status:         "sent",
		IsFromMe:       true,
		SourcePlatform: "signal",
		SourceID:       "1700000080000",
	}); err != nil {
		t.Fatalf("seed message: %v", err)
	}

	origRun := runSignalCLI
	defer func() { runSignalCLI = origRun }()

	inRefresh := make(chan struct{})
	releaseRefresh := make(chan struct{})
	runSignalCLI = func(ctx context.Context, configDir string, args ...string) ([]byte, error) {
		close(inRefresh)
		<-releaseRefresh
		return []byte("Number: +15551234567 ACI: aci-race-peer Name: Alice\n"), nil
	}

	bridge := &Bridge{
		store:        store,
		logger:       zerolog.Nop(),
		configDir:    t.TempDir(),
		contactByACI: map[string]string{},
	}

	deliveryDone := make(chan error, 1)
	go func() {
		deliveryLine := []byte(`{"account":"+15550000000","envelope":{"sourceServiceId":"aci-race-peer","timestamp":1700000080100,"receiptMessage":{"when":1700000080100,"isDelivery":true,"timestamps":[1700000080000]}}}`)
		_, err := bridge.processReceiveLine("+15550000000", deliveryLine, true)
		deliveryDone <- err
	}()

	<-inRefresh
	// Concurrent read receipt or reply arrives while delivery handler holds stale Status="sent".
	readLine := []byte(`{"account":"+15550000000","envelope":{"sourceNumber":"+15551234567","timestamp":1700000080200,"receiptMessage":{"when":1700000080200,"isRead":true,"timestamps":[1700000080000]}}}`)
	if processed, err := bridge.processReceiveLine("+15550000000", readLine, true); err != nil || !processed {
		t.Fatalf("concurrent read processReceiveLine = (%v, %v)", processed, err)
	}
	close(releaseRefresh)

	if err := <-deliveryDone; err != nil {
		t.Fatalf("delivery processReceiveLine error: %v", err)
	}
	got, err := store.GetMessageByID("signal:1700000080000")
	if err != nil || got == nil {
		t.Fatalf("GetMessageByID = (%+v, %v)", got, err)
	}
	if got.Status != "read" {
		t.Fatalf("status = %q after concurrent read + slow delivery, want read", got.Status)
	}
}

func TestHandleReceiptMessageRefreshesContactsAtMostOnceAndHandlesCaseInsensitivePNI(t *testing.T) {
	store := newReceiptTestStore(t)
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: "signal-group:many-uncached",
		Name:           "Uncached Group",
		IsGroup:        true,
		Participants:   `[{"name":"Self","number":"+15550000000","is_me":true},{"name":"U1","number":"uncached-aci-1"},{"name":"U2","number":"uncached-aci-2"},{"name":"U3","number":"UNCACHED-ACI-3"}]`,
		LastMessageTS:  1700000090000,
		SourcePlatform: "signal",
	}); err != nil {
		t.Fatalf("seed group: %v", err)
	}
	if err := store.UpsertMessage(&db.Message{
		MessageID:      "signal:1700000090000",
		ConversationID: "signal-group:many-uncached",
		SenderNumber:   "+15550000000",
		Body:           "group message",
		TimestampMS:    1700000090000,
		Status:         "sent",
		IsFromMe:       true,
		SourcePlatform: "signal",
		SourceID:       "1700000090000",
	}); err != nil {
		t.Fatalf("seed message: %v", err)
	}

	origRun := runSignalCLI
	defer func() { runSignalCLI = origRun }()
	cliCalls := 0
	runSignalCLI = func(ctx context.Context, configDir string, args ...string) ([]byte, error) {
		cliCalls++
		return []byte("Number: +15557778888 ACI: uncached-aci-3 Name: Charlie\n"), nil
	}

	bridge := &Bridge{
		store:        store,
		logger:       zerolog.Nop(),
		configDir:    t.TempDir(),
		contactByACI: map[string]string{},
	}

	// sourceServiceId is PNI:... (unmapped) while sourceUuid maps to +15557778888 matching UPPERCASE UNCACHED-ACI-3.
	line := []byte(`{"account":"+15550000000","envelope":{"sourceServiceId":"PNI:unknown-pni","sourceUuid":"UNCACHED-ACI-3","timestamp":1700000090100,"receiptMessage":{"when":1700000090100,"isRead":true,"timestamps":[1700000090000]}}}`)
	if processed, err := bridge.processReceiveLine("+15550000000", line, true); err != nil || !processed {
		t.Fatalf("processReceiveLine = (%v, %v)", processed, err)
	}
	if cliCalls != 1 {
		t.Fatalf("cliCalls = %d, want at most 1 listContacts refresh", cliCalls)
	}
	if m, _ := store.GetMessageByID("signal:1700000090000"); m == nil || m.Status != "read" {
		t.Fatalf("group message = %+v, want read", m)
	}
}

func TestHandleDataMessageGroupQuoteOfOtherParticipantDoesNotMarkSelfRead(t *testing.T) {
	store := newReceiptTestStore(t)
	if err := store.UpsertMessage(&db.Message{
		MessageID:      "signal:1700000100000",
		ConversationID: "signal-group:grp1",
		SenderNumber:   "+15550000000",
		Body:           "self message at colliding ts",
		TimestampMS:    1700000100000,
		Status:         "sent",
		IsFromMe:       true,
		SourcePlatform: "signal",
		SourceID:       "1700000100000",
	}); err != nil {
		t.Fatalf("seed message: %v", err)
	}

	bridge := &Bridge{store: store, logger: zerolog.Nop(), contactByACI: map[string]string{}}
	otherQuote := []byte(`{"account":"+15550000000","envelope":{"sourceNumber":"+15551234567","timestamp":1700000101000,"dataMessage":{"timestamp":1700000101000,"message":"quoting Bob","groupInfo":{"groupId":"grp1"},"quote":{"timestamp":1700000100000,"author":"+15559999999","text":"Bob's message"}}}}`)
	if processed, err := bridge.processReceiveLine("+15550000000", otherQuote, true); err != nil || !processed {
		t.Fatalf("processReceiveLine(otherQuote) = (%v, %v)", processed, err)
	}
	if m, _ := store.GetMessageByID("signal:1700000100000"); m == nil || m.Status != "sent" {
		t.Fatalf("self message after quote of other peer = %+v, want sent", m)
	}
}

func TestHandleReceiptMessagePropagatesConversationDBError(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "messages.db")
	store, err := db.New(dbPath)
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	if err := store.UpsertMessage(&db.Message{
		MessageID:      "signal:1700000110000",
		ConversationID: "signal-group:err-grp",
		SenderNumber:   "+15550000000",
		Body:           "group msg before db failure",
		TimestampMS:    1700000110000,
		Status:         "sent",
		IsFromMe:       true,
		SourcePlatform: "signal",
		SourceID:       "1700000110000",
	}); err != nil {
		t.Fatalf("seed message: %v", err)
	}

	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open(): %v", err)
	}
	defer rawDB.Close()
	if _, err := rawDB.Exec(`DROP TABLE conversations`); err != nil {
		t.Fatalf("DROP TABLE conversations: %v", err)
	}

	bridge := &Bridge{
		store:                 store,
		logger:                zerolog.Nop(),
		configDir:             t.TempDir(),
		contactByACI:          map[string]string{},
		lastReceiveRecoveryAt: now().UnixMilli(),
	}
	line := []byte(`{"account":"+15550000000","envelope":{"sourceNumber":"+15551111111","timestamp":1700000110500,"receiptMessage":{"when":1700000110500,"isRead":true,"timestamps":[1700000110000]}}}`)
	processed, err := bridge.processReceiveLine("+15550000000", line, true)
	if err == nil || processed {
		t.Fatalf("processReceiveLine with dropped conversations table = (%v, %v), want (false, non-nil err)", processed, err)
	}
	if m, _ := store.GetMessageByID("signal:1700000110000"); m == nil || m.Status != "sent" {
		t.Fatalf("message status after DB error = %+v, want sent", m)
	}
	if rec := bridge.receiveRecoveryStatus(); rec == nil || rec.LastIssueReason != "handle_receipt_message_failed" {
		t.Fatalf("receive recovery status = %+v, want LastIssueReason=handle_receipt_message_failed", rec)
	}
}

func TestHandleReceiptMessageGroupNonAccountIsMeParticipantAllowsFallback(t *testing.T) {
	store := newReceiptTestStore(t)
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: "signal-group:self-only-aci",
		Name:           "Self ACI Group",
		IsGroup:        true,
		Participants:   `[{"is_me":true,"name":"Me","number":"self-aci-not-account"}]`,
		LastMessageTS:  1700000120000,
		SourcePlatform: "signal",
	}); err != nil {
		t.Fatalf("seed group: %v", err)
	}
	if err := store.UpsertMessage(&db.Message{
		MessageID:      "signal:1700000120000",
		ConversationID: "signal-group:self-only-aci",
		SenderNumber:   "+15550000000",
		Body:           "group msg with self-aci-only roster",
		TimestampMS:    1700000120000,
		Status:         "sent",
		IsFromMe:       true,
		SourcePlatform: "signal",
		SourceID:       "1700000120000",
	}); err != nil {
		t.Fatalf("seed message: %v", err)
	}

	bridge := &Bridge{store: store, logger: zerolog.Nop(), contactByACI: map[string]string{}}
	line := []byte(`{"account":"+15550000000","envelope":{"sourceNumber":"+15554445555","timestamp":1700000120500,"receiptMessage":{"when":1700000120500,"isRead":true,"timestamps":[1700000120000]}}}`)
	if processed, err := bridge.processReceiveLine("+15550000000", line, true); err != nil || !processed {
		t.Fatalf("processReceiveLine = (%v, %v), want (true, nil)", processed, err)
	}
	if m, _ := store.GetMessageByID("signal:1700000120000"); m == nil || m.Status != "read" {
		t.Fatalf("group message = %+v, want read", m)
	}
}
