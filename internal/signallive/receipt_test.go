package signallive

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
	_ "modernc.org/sqlite"

	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/v2keys"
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
			SourceID:       "1700000000200",
		},
		{
			MessageID:      "signal:local:unreconciled-1",
			ConversationID: "signal:+15551234567",
			SenderNumber:   "+15550000000",
			Body:           "wallclock unreconciled",
			TimestampMS:    1700000000200,
			Status:         "sent",
			IsFromMe:       true,
			SourcePlatform: "signal",
			SourceID:       "local:unreconciled-1",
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
	unrec, err := store.GetMessageByID("signal:local:unreconciled-1")
	if err != nil || unrec == nil || unrec.Status != "sent" {
		t.Fatalf("unreconciled local row = (%+v, %v), want sent unchanged", unrec, err)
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
		ConversationID: "signal-group:live-listgroups",
		Name:           "Live ListGroups",
		IsGroup:        true,
		Participants:   "[]",
		LastMessageTS:  1700000004000,
		SourcePlatform: "signal",
	}); err != nil {
		t.Fatalf("seed live-listgroups group: %v", err)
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
			MessageID:      "signal:empty-alice-in",
			ConversationID: "signal-group:empty-roster",
			SenderNumber:   "+15551111111",
			Body:           "alice spoke here earlier",
			TimestampMS:    1700000003000,
			Status:         "received",
			IsFromMe:       false,
			SourcePlatform: "signal",
			SourceID:       "empty-alice-in",
		},
		{
			MessageID:      "signal:live-former-dave-in",
			ConversationID: "signal-group:live-listgroups",
			SenderNumber:   "+15554444444",
			Body:           "dave former member before leaving",
			TimestampMS:    1700000003000,
			Status:         "received",
			IsFromMe:       false,
			SourcePlatform: "signal",
			SourceID:       "live-former-dave-in",
		},
		{
			MessageID:      "signal:populated-dave-in",
			ConversationID: "signal-group:populated-roster",
			SenderNumber:   "+15554444444",
			Body:           "dave former member",
			TimestampMS:    1700000003000,
			Status:         "received",
			IsFromMe:       false,
			SourcePlatform: "signal",
			SourceID:       "populated-dave-in",
		},
		{
			MessageID:      "signal:1700000004000",
			ConversationID: "signal-group:live-listgroups",
			SenderNumber:   "+15550000000",
			Body:           "live listgroups msg",
			TimestampMS:    1700000004000,
			Status:         "sent",
			IsFromMe:       true,
			SourcePlatform: "signal",
			SourceID:       "1700000004000",
		},
		{
			MessageID:      "signal:1700000004000-empty",
			ConversationID: "signal-group:empty-roster",
			SenderNumber:   "+15550000000",
			Body:           "unverified empty-roster colliding ts",
			TimestampMS:    1700000004000,
			Status:         "sent",
			IsFromMe:       true,
			SourcePlatform: "signal",
			SourceID:       "1700000004000-empty",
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
			MessageID:      "signal:1700000004100-empty",
			ConversationID: "signal-group:empty-roster",
			SenderNumber:   "+15550000000",
			Body:           "empty roster with historical sender only",
			TimestampMS:    1700000004100,
			Status:         "sent",
			IsFromMe:       true,
			SourcePlatform: "signal",
			SourceID:       "1700000004100-empty",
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
		{
			MessageID:      "signal:1700000006200-dm",
			ConversationID: "signal:+15551111111",
			SenderNumber:   "+15550000000",
			Body:           "alice 1:1 colliding with verified group",
			TimestampMS:    1700000006200,
			Status:         "sent",
			IsFromMe:       true,
			SourcePlatform: "signal",
			SourceID:       "1700000006200-dm",
		},
		{
			MessageID:      "signal:1700000006200-grp",
			ConversationID: "signal-group:populated-roster",
			SenderNumber:   "+15550000000",
			Body:           "alice group colliding with alice 1:1",
			TimestampMS:    1700000006200,
			Status:         "sent",
			IsFromMe:       true,
			SourcePlatform: "signal",
			SourceID:       "1700000006200-grp",
		},
	} {
		if err := store.UpsertMessage(msg); err != nil {
			t.Fatalf("seed message %s: %v", msg.MessageID, err)
		}
	}

	bridge := &Bridge{account: "+15550000000", configDir: t.TempDir(), store: store, logger: zerolog.Nop(), contactByACI: map[string]string{}}
	listGroupCalls := 0
	installDaemonCallForTest(bridge, func(ctx context.Context, method string, params map[string]any) (json.RawMessage, error) {
		listGroupCalls++
		return json.RawMessage(`[{"id":"live-listgroups","name":"Live ListGroups","active":true,"isMember":true,"members":[{"number":"+15550000000"},{"number":"+15551111111"}]}]`), nil
	})

	// P2P group receipt from silent member Alice populates live-listgroups via listGroups --output=json
	// and updates ONLY live-listgroups (NOT empty-roster with historical incoming msg, NOT Bob's 1:1).
	groupReceipt := []byte(`{"account":"+15550000000","envelope":{"sourceNumber":"+15551111111","timestamp":1700000004500,"receiptMessage":{"when":1700000004500,"isRead":true,"timestamps":[1700000004000]}}}`)
	if processed, err := bridge.processReceiveLine("+15550000000", groupReceipt, true); err != nil || !processed {
		t.Fatalf("processReceiveLine(groupReceipt) = (%v, %v)", processed, err)
	}
	if m, _ := store.GetMessageByID("signal:1700000004000"); m == nil || m.Status != "read" {
		t.Fatalf("live-listgroups msg = %+v, want read", m)
	}
	if m, _ := store.GetMessageByID("signal:1700000004000-empty"); m == nil || m.Status != "sent" {
		t.Fatalf("empty-roster group msg = %+v, want sent (unchanged)", m)
	}
	if m, _ := store.GetMessageByID("signal:1700000004000-dm"); m == nil || m.Status != "sent" {
		t.Fatalf("unrelated 1:1 DM = %+v, want sent (unchanged)", m)
	}
	if listGroupCalls != 1 {
		t.Fatalf("listGroupCalls = %d, want 1", listGroupCalls)
	}

	// Historical incoming sender in empty-roster group MUST NOT authorize receipts when unpopulated.
	emptyOnlyReceipt := []byte(`{"account":"+15550000000","envelope":{"sourceNumber":"+15551111111","timestamp":1700000004600,"receiptMessage":{"when":1700000004600,"isRead":true,"timestamps":[1700000004100]}}}`)
	if processed, err := bridge.processReceiveLine("+15550000000", emptyOnlyReceipt, true); err != nil || !processed {
		t.Fatalf("processReceiveLine(emptyOnlyReceipt) = (%v, %v)", processed, err)
	}
	if m, _ := store.GetMessageByID("signal:1700000004100-empty"); m == nil || m.Status != "sent" {
		t.Fatalf("empty-roster with only historical sender = %+v, want sent (no historical fallback)", m)
	}

	// Former member Dave (posted historically in live-listgroups AND populated-roster) stays rejected.
	for _, ts := range []int64{1700000004000, 1700000005000} {
		_ = ts
	}
	if err := store.UpsertMessage(&db.Message{
		MessageID: "signal:1700000004200-live", ConversationID: "signal-group:live-listgroups",
		SenderNumber: "+15550000000", Body: "live former test", TimestampMS: 1700000004200,
		Status: "sent", IsFromMe: true, SourcePlatform: "signal", SourceID: "1700000004200",
	}); err != nil {
		t.Fatalf("seed 1700000004200-live: %v", err)
	}
	daveLiveReceipt := []byte(`{"account":"+15550000000","envelope":{"sourceNumber":"+15554444444","timestamp":1700000004700,"receiptMessage":{"when":1700000004700,"isRead":true,"timestamps":[1700000004200]}}}`)
	if _, err := bridge.processReceiveLine("+15550000000", daveLiveReceipt, true); err != nil {
		t.Fatalf("processReceiveLine(daveLiveReceipt): %v", err)
	}
	if m, _ := store.GetMessageByID("signal:1700000004200-live"); m == nil || m.Status != "sent" {
		t.Fatalf("live-listgroups after former member Dave = %+v, want sent", m)
	}

	// Former member Dave (has historical incoming msg, omitted from populated roster) and non-member Carol
	// must NOT update populated-roster group.
	for _, sender := range []string{"+15554444444", "+15553333333"} {
		receipt := []byte(fmt.Sprintf(`{"account":"+15550000000","envelope":{"sourceNumber":%q,"timestamp":1700000005500,"receiptMessage":{"when":1700000005500,"isDelivery":true,"timestamps":[1700000005000]}}}`, sender))
		if processed, err := bridge.processReceiveLine("+15550000000", receipt, true); err != nil || !processed {
			t.Fatalf("processReceiveLine(%s) = (%v, %v)", sender, processed, err)
		}
		if m, _ := store.GetMessageByID("signal:1700000005000"); m == nil || m.Status != "sent" {
			t.Fatalf("populated group after %s = %+v, want sent", sender, m)
		}
	}

	// Member Bob DOES update populated-roster group.
	memberReceipt := []byte(`{"account":"+15550000000","envelope":{"sourceNumber":"+15552222222","timestamp":1700000005600,"receiptMessage":{"when":1700000005600,"isDelivery":true,"timestamps":[1700000005000]}}}`)
	if processed, err := bridge.processReceiveLine("+15550000000", memberReceipt, true); err != nil || !processed {
		t.Fatalf("processReceiveLine(member) = (%v, %v)", processed, err)
	}
	if m, _ := store.GetMessageByID("signal:1700000005000"); m == nil || m.Status != "delivered" {
		t.Fatalf("populated group after member = %+v, want delivered", m)
	}

	// Verified 1:1 match advances DM while colliding unverified empty-roster group is skipped.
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

	// Verified 1:1 + verified populated-roster group collision must leave BOTH sent.
	dmGroupCollideReceipt := []byte(`{"account":"+15550000000","envelope":{"sourceNumber":"+15551111111","timestamp":1700000006600,"receiptMessage":{"when":1700000006600,"isRead":true,"timestamps":[1700000006200]}}}`)
	if processed, err := bridge.processReceiveLine("+15550000000", dmGroupCollideReceipt, true); err != nil || !processed {
		t.Fatalf("processReceiveLine(dmGroupCollide) = (%v, %v)", processed, err)
	}
	if m, _ := store.GetMessageByID("signal:1700000006200-dm"); m == nil || m.Status != "sent" {
		t.Fatalf("colliding verified 1:1 = %+v, want sent (ambiguous)", m)
	}
	if m, _ := store.GetMessageByID("signal:1700000006200-grp"); m == nil || m.Status != "sent" {
		t.Fatalf("colliding verified group = %+v, want sent (ambiguous)", m)
	}

	// Ambiguous collision across TWO verified empty-roster groups must update neither.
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
			MessageID:      "signal:ambig-in-" + grp.convoID,
			ConversationID: grp.convoID,
			SenderNumber:   "+15551111111",
			Body:           "alice history",
			TimestampMS:    1700000006400,
			Status:         "received",
			IsFromMe:       false,
			SourcePlatform: "signal",
			SourceID:       "ambig-in-" + grp.convoID,
		}); err != nil {
			t.Fatalf("seed incoming %s: %v", grp.convoID, err)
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
	bridge := &Bridge{
		store:        store,
		logger:       zerolog.Nop(),
		configDir:    t.TempDir(),
		contactByACI: map[string]string{},
	}
	cliCalls := 0
	installDaemonCallForTest(bridge, func(ctx context.Context, method string, params map[string]any) (json.RawMessage, error) {
		cliCalls++
		return nil, nil
	})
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

	bridge := &Bridge{
		store:        store,
		logger:       zerolog.Nop(),
		configDir:    t.TempDir(),
		contactByACI: map[string]string{},
	}
	inRefresh := make(chan struct{})
	releaseRefresh := make(chan struct{})
	installDaemonCallForTest(bridge, func(ctx context.Context, method string, params map[string]any) (json.RawMessage, error) {
		close(inRefresh)
		<-releaseRefresh
		return json.RawMessage("Number: +15551234567 ACI: aci-race-peer Name: Alice\n"), nil
	})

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

	bridge := &Bridge{
		store:        store,
		logger:       zerolog.Nop(),
		configDir:    t.TempDir(),
		contactByACI: map[string]string{},
	}
	contactCalls := 0
	groupCalls := 0
	installDaemonCallForTest(bridge, func(ctx context.Context, method string, params map[string]any) (json.RawMessage, error) {
		switch method {
		case "listGroups":
			groupCalls++
			return json.RawMessage("[]"), nil
		case "listContacts":
			contactCalls++
			return json.RawMessage("Number: +15557778888 ACI: uncached-aci-3 Name: Charlie\n"), nil
		}
		return json.RawMessage("[]"), nil
	})

	// sourceServiceId is PNI:... (unmapped) while sourceUuid maps to +15557778888 matching UPPERCASE UNCACHED-ACI-3.
	line := []byte(`{"account":"+15550000000","envelope":{"sourceServiceId":"PNI:unknown-pni","sourceUuid":"UNCACHED-ACI-3","timestamp":1700000090100,"receiptMessage":{"when":1700000090100,"isRead":true,"timestamps":[1700000090000]}}}`)
	if processed, err := bridge.processReceiveLine("+15550000000", line, true); err != nil || !processed {
		t.Fatalf("processReceiveLine = (%v, %v)", processed, err)
	}
	if contactCalls != 1 {
		t.Fatalf("contactCalls = %d, want 1 listContacts refresh (groupCalls=%d)", contactCalls, groupCalls)
	}
	if groupCalls != 1 {
		t.Fatalf("groupCalls = %d, want 1 listGroups refresh", groupCalls)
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

	bridge := &Bridge{account: "+15550000000", configDir: t.TempDir(), store: store, logger: zerolog.Nop(), contactByACI: map[string]string{}}
	// listGroups returns empty members first; historical incoming message alone must NOT authorize receipts.
	listGroupsPayload := `[]`
	installDaemonCallForTest(bridge, func(ctx context.Context, method string, params map[string]any) (json.RawMessage, error) {
		return json.RawMessage(listGroupsPayload), nil
	})
	if err := store.UpsertMessage(&db.Message{
		MessageID:      "signal:1700000119000-in",
		ConversationID: "signal-group:self-only-aci",
		SenderNumber:   "+15554445555",
		Body:           "peer history",
		TimestampMS:    1700000119000,
		Status:         "received",
		IsFromMe:       false,
		SourcePlatform: "signal",
		SourceID:       "1700000119000-in",
	}); err != nil {
		t.Fatalf("seed peer incoming: %v", err)
	}

	line := []byte(`{"account":"+15550000000","envelope":{"sourceNumber":"+15554445555","timestamp":1700000120500,"receiptMessage":{"when":1700000120500,"isRead":true,"timestamps":[1700000120000]}}}`)
	if processed, err := bridge.processReceiveLine("+15550000000", line, true); err != nil || !processed {
		t.Fatalf("processReceiveLine = (%v, %v), want (true, nil)", processed, err)
	}
	if m, _ := store.GetMessageByID("signal:1700000120000"); m == nil || m.Status != "sent" {
		t.Fatalf("group message with only self-ACI + history = %+v, want sent without roster evidence", m)
	}

	// Once listGroups populates current group members, self-ACI-only roster allows verifying the current member.
	listGroupsPayload = `[{"id":"self-only-aci","name":"Self ACI Group","active":true,"isMember":true,"members":[{"number":"+15554445555"}]}]`
	lineVerified := []byte(`{"account":"+15550000000","envelope":{"sourceNumber":"+15554445555","timestamp":1700000120600,"receiptMessage":{"when":1700000120600,"isRead":true,"timestamps":[1700000120000]}}}`)
	if processed, err := bridge.processReceiveLine("+15550000000", lineVerified, true); err != nil || !processed {
		t.Fatalf("processReceiveLine(verified) = (%v, %v), want (true, nil)", processed, err)
	}
	if m, _ := store.GetMessageByID("signal:1700000120000"); m == nil || m.Status != "read" {
		t.Fatalf("verified group message = %+v, want read", m)
	}
}

func TestHandleDataMessageQuoteIDAndAuthorServiceIDReadInference(t *testing.T) {
	store := newReceiptTestStore(t)
	bridge := &Bridge{
		account:      "+15550000000",
		store:        store,
		logger:       zerolog.Nop(),
		contactByACI: map[string]string{"aci-self": "+15550000000"},
	}

	for _, msg := range []*db.Message{
		{MessageID: "signal:1700000200000", ConversationID: "signal:+15552000001", SenderNumber: "+15550000000", Body: "earlier 1:1", TimestampMS: 1700000200000, Status: "sent", IsFromMe: true, SourcePlatform: "signal", SourceID: "1700000200000"},
		{MessageID: "signal:1700000202000", ConversationID: "signal:+15552000001", SenderNumber: "+15550000000", Body: "quoted 1:1", TimestampMS: 1700000202000, Status: "sent", IsFromMe: true, SourcePlatform: "signal", SourceID: "1700000202000"},
		{MessageID: "signal:1700000210000", ConversationID: "signal:+15552000001", SenderNumber: "+15550000000", Body: "later 1:1", TimestampMS: 1700000210000, Status: "sent", IsFromMe: true, SourcePlatform: "signal", SourceID: "1700000210000"},
		{MessageID: "signal:1700000205000", ConversationID: "signal-group:quote-grp", SenderNumber: "+15550000000", Body: "quoted group msg", TimestampMS: 1700000205000, Status: "sent", IsFromMe: true, SourcePlatform: "signal", SourceID: "1700000205000"},
	} {
		if err := store.UpsertMessage(msg); err != nil {
			t.Fatalf("seed %s: %v", msg.MessageID, err)
		}
	}

	// Upstream signal-cli serializes quote target timestamp in quote.id with authorNumber.
	dmQuote := []byte(`{"account":"+15550000000","envelope":{"sourceNumber":"+15552000001","timestamp":1700000206000,"dataMessage":{"timestamp":1700000206000,"message":"replying","quote":{"id":1700000202000,"authorNumber":"+15550000000","text":"quoted 1:1"}}}}`)
	if processed, err := bridge.processReceiveLine("+15550000000", dmQuote, true); err != nil || !processed {
		t.Fatalf("processReceiveLine(dmQuote) = (%v, %v)", processed, err)
	}
	if m, _ := store.GetMessageByID("signal:1700000200000"); m == nil || m.Status != "read" {
		t.Fatalf("earlier 1:1 after reply = %+v, want read", m)
	}
	if m, _ := store.GetMessageByID("signal:1700000202000"); m == nil || m.Status != "read" {
		t.Fatalf("quoted 1:1 via quote.id = %+v, want read", m)
	}
	if m, _ := store.GetMessageByID("signal:1700000210000"); m == nil || m.Status != "sent" {
		t.Fatalf("later 1:1 = %+v, want sent unchanged", m)
	}

	// In a group, quoting a non-self author must NOT mark our message read.
	grpNonSelfQuote := []byte(`{"account":"+15550000000","envelope":{"sourceNumber":"+15552000002","timestamp":1700000206000,"dataMessage":{"timestamp":1700000206000,"message":"quoting peer","groupInfo":{"groupId":"quote-grp","type":"DELIVER"},"quote":{"id":1700000205000,"authorNumber":"+15559998888","text":"other"}}}}`)
	if processed, err := bridge.processReceiveLine("+15550000000", grpNonSelfQuote, true); err != nil || !processed {
		t.Fatalf("processReceiveLine(grpNonSelfQuote) = (%v, %v)", processed, err)
	}
	if m, _ := store.GetMessageByID("signal:1700000205000"); m == nil || m.Status != "sent" {
		t.Fatalf("group msg quoted with non-self author = %+v, want sent", m)
	}

	// Group quote using quote.id + authorServiceId mapped to self promotes the quoted group msg.
	grpSelfQuote := []byte(`{"account":"+15550000000","envelope":{"sourceNumber":"+15552000002","timestamp":1700000207000,"dataMessage":{"timestamp":1700000207000,"message":"quoting you","groupInfo":{"groupId":"quote-grp","type":"DELIVER"},"quote":{"id":1700000205000,"authorServiceId":"aci-self","text":"quoted group msg"}}}}`)
	if processed, err := bridge.processReceiveLine("+15550000000", grpSelfQuote, true); err != nil || !processed {
		t.Fatalf("processReceiveLine(grpSelfQuote) = (%v, %v)", processed, err)
	}
	if m, _ := store.GetMessageByID("signal:1700000205000"); m == nil || m.Status != "read" {
		t.Fatalf("group msg quoted via quote.id + authorServiceId = %+v, want read", m)
	}
}

func TestSendTextJSONTimestampAndSentMessageReconciliationWithReceipts(t *testing.T) {
	store := newReceiptTestStore(t)
	bridge := &Bridge{
		account:      "+15550000000",
		connected:    true,
		configDir:    t.TempDir(),
		store:        store,
		logger:       zerolog.Nop(),
		contactByACI: map[string]string{},
	}

	installDaemonCallForTest(bridge, func(ctx context.Context, method string, params map[string]any) (json.RawMessage, error) {
		return json.RawMessage(`{"timestamp":1700000301000,"results":[{"recipientAddress":{"number":"+15553000001"},"type":"SUCCESS"}]}`), nil
	})

	sentMsg, err := bridge.SendText("signal:+15553000001", "hi canonical", "")
	if err != nil {
		t.Fatalf("SendText(): %v", err)
	}
	if sentMsg.MessageID != "signal:1700000301000" || sentMsg.SourceID != "1700000301000" {
		t.Fatalf("SendText() identity = (%q, %q), want canonical wire ts", sentMsg.MessageID, sentMsg.SourceID)
	}
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: "signal:+15553000001",
		Name:           "Peer",
		LastMessageTS:  sentMsg.TimestampMS,
		SourcePlatform: "signal",
	}); err != nil {
		t.Fatalf("UpsertConversation(): %v", err)
	}
	if err := store.RecordOutgoingMessage(sentMsg, ""); err != nil {
		t.Fatalf("RecordOutgoingMessage(): %v", err)
	}
	receipt := []byte(`{"account":"+15550000000","envelope":{"sourceNumber":"+15553000001","timestamp":1700000301500,"receiptMessage":{"when":1700000301500,"isRead":true,"timestamps":[1700000301000]}}}`)
	if processed, err := bridge.processReceiveLine("+15550000000", receipt, true); err != nil || !processed {
		t.Fatalf("processReceiveLine(SendText receipt) = (%v, %v)", processed, err)
	}
	if m, _ := store.GetMessageByID("signal:1700000301000"); m == nil || m.Status != "read" {
		t.Fatalf("persisted SendText message = %+v, want read", m)
	}

	// Legacy signal:local:... row is reconciled on SyncMessage.SentMessage echo without duplicating rows,
	// allowing subsequent receipts at the wire timestamp to upgrade status.
	if err := store.UpsertMessage(&db.Message{
		MessageID:      "signal:local:deadbeef",
		ConversationID: "signal:+15553000002",
		SenderNumber:   "+15550000000",
		Body:           "echo body",
		TimestampMS:    1700000302500,
		Status:         "sent",
		IsFromMe:       true,
		SourcePlatform: "signal",
		SourceID:       "local:deadbeef",
	}); err != nil {
		t.Fatalf("seed legacy local msg: %v", err)
	}
	syncEcho := []byte(`{"account":"+15550000000","envelope":{"sourceNumber":"+15550000000","timestamp":1700000302000,"syncMessage":{"sentMessage":{"destinationNumber":"+15553000002","timestamp":1700000302000,"message":"echo body"}}}}`)
	if processed, err := bridge.processReceiveLine("+15550000000", syncEcho, true); err != nil || !processed {
		t.Fatalf("processReceiveLine(syncEcho) = (%v, %v)", processed, err)
	}
	wantAlias := v2keys.SignalSentLocalAlias("signal:+15553000002", 1700000302000)
	if m, _ := store.GetMessageByID("signal:local:deadbeef"); m == nil || m.SourceID != wantAlias || m.TimestampMS != 1700000302000 {
		t.Fatalf("reconciled local message = %+v, want SourceID=%s and TimestampMS=1700000302000", m, wantAlias)
	}
	if dup, _ := store.GetMessageByID("signal:1700000302000"); dup != nil {
		t.Fatalf("unexpected duplicate canonical message inserted: %+v", dup)
	}
	echoReceipt := []byte(`{"account":"+15550000000","envelope":{"sourceNumber":"+15553000002","timestamp":1700000302900,"receiptMessage":{"when":1700000302900,"isRead":true,"timestamps":[1700000302000]}}}`)
	if processed, err := bridge.processReceiveLine("+15550000000", echoReceipt, true); err != nil || !processed {
		t.Fatalf("processReceiveLine(echoReceipt) = (%v, %v)", processed, err)
	}
	if m, _ := store.GetMessageByID("signal:local:deadbeef"); m == nil || m.Status != "read" {
		t.Fatalf("legacy local message after receipt = %+v, want read", m)
	}
	// A subsequent canonical v2wire/SendText write for signal:<ts> atomically
	// promotes the same-conversation reconciled local row without duplicates or
	// status loss.
	if err := store.UpsertMessage(&db.Message{
		MessageID:      "signal:1700000302000",
		ConversationID: "signal:+15553000002",
		SenderNumber:   "+15550000000",
		Body:           "echo body",
		TimestampMS:    1700000302000,
		Status:         "sent",
		IsFromMe:       true,
		SourcePlatform: "signal",
		SourceID:       "1700000302000",
	}); err != nil {
		t.Fatalf("canonical write alongside reconciled local row failed: %v", err)
	}
	if old, _ := store.GetMessageByID("signal:local:deadbeef"); old != nil {
		t.Fatalf("reconciled local row still exists after canonical upsert: %+v", old)
	}
	if canon, _ := store.GetMessageByID("signal:1700000302000"); canon == nil || canon.Status != "read" {
		t.Fatalf("promoted canonical row = %+v, want status=read", canon)
	}
}

func TestHandleReceiptMessageIgnoresV2WireUpdatedAtMSCollision(t *testing.T) {
	store := newReceiptTestStore(t)
	if err := store.UpsertMessage(&db.Message{
		MessageID:      "signal:1700000401000",
		ConversationID: "signal:+15553000009",
		SenderNumber:   "+15550000000",
		Body:           "v2wire projected",
		TimestampMS:    1700000409999,
		Status:         "sent",
		IsFromMe:       true,
		SourcePlatform: "signal",
		SourceID:       "1700000401000",
	}); err != nil {
		t.Fatalf("seed message: %v", err)
	}
	bridge := &Bridge{store: store, logger: zerolog.Nop(), contactByACI: map[string]string{}}

	wrongReceipt := []byte(`{"account":"+15550000000","envelope":{"sourceNumber":"+15553000009","timestamp":1700000410000,"receiptMessage":{"when":1700000410000,"isRead":true,"timestamps":[1700000409999]}}}`)
	if processed, err := bridge.processReceiveLine("+15550000000", wrongReceipt, true); err != nil || !processed {
		t.Fatalf("processReceiveLine(wrongReceipt) = (%v, %v)", processed, err)
	}
	if m, _ := store.GetMessageByID("signal:1700000401000"); m == nil || m.Status != "sent" {
		t.Fatalf("after colliding UpdatedAtMS receipt = %+v, want sent", m)
	}

	wireReceipt := []byte(`{"account":"+15550000000","envelope":{"sourceNumber":"+15553000009","timestamp":1700000410100,"receiptMessage":{"when":1700000410100,"isRead":true,"timestamps":[1700000401000]}}}`)
	if processed, err := bridge.processReceiveLine("+15550000000", wireReceipt, true); err != nil || !processed {
		t.Fatalf("processReceiveLine(wireReceipt) = (%v, %v)", processed, err)
	}
	if m, _ := store.GetMessageByID("signal:1700000401000"); m == nil || m.Status != "read" {
		t.Fatalf("after canonical wire ts receipt = %+v, want read", m)
	}
}

func TestEarlyReceiptBufferedAndReconciledOnPersistAndSendText(t *testing.T) {
	t.Run("observer reconciles early receipt with uncached ACI after commit", func(t *testing.T) {
		store := newReceiptTestStore(t)
		bridge := &Bridge{
			account:      "+15550000000",
			configDir:    t.TempDir(),
			store:        store,
			logger:       zerolog.Nop(),
			contactByACI: map[string]string{},
		}
		bridge.ensureOutgoingObserver()
		defer bridge.Close()

		cliEntered := make(chan struct{}, 4)
		releaseCLI := make(chan struct{})
		cliCalls := 0
		installDaemonCallForTest(bridge, func(ctx context.Context, method string, params map[string]any) (json.RawMessage, error) {
			cliCalls++
			select {
			case cliEntered <- struct{}{}:
			default:
			}
			<-releaseCLI
			return json.RawMessage("Number: +15553000003 ACI: aci-early-1 Name: Early Peer\n"), nil
		})

		// Early receipt arrives before outgoing row is committed; unmatched buffering must not refresh contacts.
		earlyReceipt := []byte(`{"account":"+15550000000","envelope":{"sourceUuid":"aci-early-1","timestamp":1700000501200,"receiptMessage":{"when":1700000501200,"isRead":true,"timestamps":[1700000501000]}}}`)
		if processed, err := bridge.processReceiveLine("+15550000000", earlyReceipt, true); err != nil || !processed {
			t.Fatalf("processReceiveLine(earlyReceipt) = (%v, %v)", processed, err)
		}
		if cliCalls != 0 {
			t.Fatalf("cliCalls during early unmatched receipt = %d, want 0", cliCalls)
		}

		// Persisting the outgoing message fires observer NON-BLOCKING even when signal-cli is stalled;
		// once background refresh finishes, buffered receipt reconciles asynchronously.
		if err := store.UpsertConversation(&db.Conversation{
			ConversationID: "signal:+15553000003",
			Name:           "Early Peer",
			LastMessageTS:  1700000501000,
			SourcePlatform: "signal",
		}); err != nil {
			t.Fatalf("UpsertConversation(): %v", err)
		}
		if err := store.RecordOutgoingMessage(&db.Message{
			MessageID:      "signal:1700000501000",
			ConversationID: "signal:+15553000003",
			SenderNumber:   "+15550000000",
			Body:           "raced outgoing",
			TimestampMS:    1700000501000,
			Status:         "sent",
			IsFromMe:       true,
			SourcePlatform: "signal",
			SourceID:       "1700000501000",
		}, ""); err != nil {
			t.Fatalf("RecordOutgoingMessage(): %v", err)
		}
		select {
		case <-cliEntered:
		case <-time.After(2 * time.Second):
			t.Fatalf("expected async contact refresh to start after RecordOutgoingMessage")
		}
		close(releaseCLI)

		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if m, _ := store.GetMessageByID("signal:1700000501000"); m != nil && m.Status == "read" {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if m, _ := store.GetMessageByID("signal:1700000501000"); m == nil || m.Status != "read" {
			t.Fatalf("message after async RecordOutgoingMessage reconcile = %+v, want read", m)
		}
	})

	t.Run("SendText applies buffered early receipt in memory without consuming before commit", func(t *testing.T) {
		store := newReceiptTestStore(t)
		bridge := &Bridge{
			account:      "+15550000000",
			connected:    true,
			configDir:    t.TempDir(),
			store:        store,
			logger:       zerolog.Nop(),
			contactByACI: map[string]string{},
		}
		bridge.ensureOutgoingObserver()
		defer bridge.Close()

		installDaemonCallForTest(bridge, func(ctx context.Context, method string, params map[string]any) (json.RawMessage, error) {
			early := []byte(`{"account":"+15550000000","envelope":{"sourceNumber":"+15553000004","timestamp":1700000502100,"receiptMessage":{"when":1700000502100,"isDelivery":true,"timestamps":[1700000502000]}}}`)
			if _, err := bridge.processReceiveLine("+15550000000", early, true); err != nil {
				t.Errorf("in-flight early receipt failed: %v", err)
			}
			return json.RawMessage(`{"timestamp":1700000502000,"results":[{"recipientAddress":{"number":"+15553000004"},"type":"SUCCESS"}]}`), nil
		})

		msg, err := bridge.SendText("signal:+15553000004", "fast receipt", "")
		if err != nil {
			t.Fatalf("SendText(): %v", err)
		}
		if msg.Status != "delivered" {
			t.Fatalf("SendText() returned status = %q, want delivered from pending receipt", msg.Status)
		}
		// Pre-save hook must retain pending evidence until post-commit reconciliation succeeds.
		if snap := bridge.snapshotPendingReceipts(1700000502000); len(snap) != 1 {
			t.Fatalf("pendingReceipts before DB commit = %+v, want still buffered", snap)
		}
		// Even if DB save sees a stale "sent" copy, post-commit reconciliation advances DB to delivered and consumes entry.
		msgCopy := *msg
		msgCopy.Status = "sent"
		if err := store.UpsertMessage(&msgCopy); err != nil {
			t.Fatalf("UpsertMessage(): %v", err)
		}
		if m, _ := store.GetMessageByID(msg.MessageID); m == nil || m.Status != "delivered" {
			t.Fatalf("persisted status after post-commit reconcile = %+v, want delivered", m)
		}
		if snap := bridge.snapshotPendingReceipts(1700000502000); len(snap) != 0 {
			t.Fatalf("pendingReceipts after DB commit = %+v, want consumed", snap)
		}
	})

	t.Run("pendingReceipts buffer bounds oldest entries", func(t *testing.T) {
		store := newReceiptTestStore(t)
		bridge := &Bridge{
			account:      "+15550000000",
			configDir:    t.TempDir(),
			store:        store,
			logger:       zerolog.Nop(),
			contactByACI: map[string]string{},
		}
		bridge.ensureOutgoingObserver()
		defer bridge.Close()

		const baseTS = int64(1700000510000)
		total := maxPendingSignalReceipts + 5
		for i := 0; i < total; i++ {
			ts := baseTS + int64(i)
			line := []byte(fmt.Sprintf(`{"account":"+15550000000","envelope":{"sourceNumber":"+15553000005","timestamp":%d,"receiptMessage":{"when":%d,"isRead":true,"timestamps":[%d]}}}`, ts+10, ts+10, ts))
			if processed, err := bridge.processReceiveLine("+15550000000", line, true); err != nil || !processed {
				t.Fatalf("buffer receipt %d: (%v, %v)", i, processed, err)
			}
		}

		oldestTS := baseTS
		if err := store.UpsertMessage(&db.Message{
			MessageID:      fmt.Sprintf("signal:%d", oldestTS),
			ConversationID: "signal:+15553000005",
			SenderNumber:   "+15550000000",
			Body:           "oldest evicted",
			TimestampMS:    oldestTS,
			Status:         "sent",
			IsFromMe:       true,
			SourcePlatform: "signal",
			SourceID:       fmt.Sprintf("%d", oldestTS),
		}); err != nil {
			t.Fatalf("seed oldest: %v", err)
		}
		if m, _ := store.GetMessageByID(fmt.Sprintf("signal:%d", oldestTS)); m == nil || m.Status != "sent" {
			t.Fatalf("evicted oldest message = %+v, want sent", m)
		}

		newestTS := baseTS + int64(total-1)
		if err := store.UpsertMessage(&db.Message{
			MessageID:      fmt.Sprintf("signal:%d", newestTS),
			ConversationID: "signal:+15553000005",
			SenderNumber:   "+15550000000",
			Body:           "newest retained",
			TimestampMS:    newestTS,
			Status:         "sent",
			IsFromMe:       true,
			SourcePlatform: "signal",
			SourceID:       fmt.Sprintf("%d", newestTS),
		}); err != nil {
			t.Fatalf("seed newest: %v", err)
		}
		if m, _ := store.GetMessageByID(fmt.Sprintf("signal:%d", newestTS)); m == nil || m.Status != "read" {
			t.Fatalf("retained newest message = %+v, want read", m)
		}
		_ = time.Second
	})
}

func TestHandleReactionDoesNotPromoteFuzzyOrMissingTargetAuthorToRead(t *testing.T) {
	store := newReceiptTestStore(t)
	if err := store.UpsertMessage(&db.Message{
		MessageID:      "signal:1700000600000",
		ConversationID: "signal:+15553000006",
		SenderNumber:   "+15550000000",
		Body:           "react target",
		TimestampMS:    1700000600000,
		Status:         "sent",
		IsFromMe:       true,
		SourcePlatform: "signal",
		SourceID:       "1700000600000",
	}); err != nil {
		t.Fatalf("seed message: %v", err)
	}
	bridge := &Bridge{account: "+15550000000", store: store, logger: zerolog.Nop(), contactByACI: map[string]string{}}

	// Fuzzy ±15s match (off by +5s) attaches reaction but must NOT promote status to read.
	fuzzy := []byte(`{"account":"+15550000000","envelope":{"sourceNumber":"+15553000006","timestamp":1700000606000,"dataMessage":{"timestamp":1700000606000,"reaction":{"emoji":"👍","targetAuthor":"+15550000000","targetSentTimestamp":1700000605000}}}}`)
	if processed, err := bridge.processReceiveLine("+15550000000", fuzzy, true); err != nil || !processed {
		t.Fatalf("processReceiveLine(fuzzy reaction) = (%v, %v)", processed, err)
	}
	if m, _ := store.GetMessageByID("signal:1700000600000"); m == nil || m.Status != "sent" || m.Reactions == "" || m.Reactions == "[]" {
		t.Fatalf("after fuzzy reaction = %+v, want status=sent with attached reaction", m)
	}

	// Exact timestamp with missing targetAuthor or non-self targetAuthor must NOT promote to read.
	for _, reactionJSON := range []string{
		`{"emoji":"❤️","targetSentTimestamp":1700000600000}`,
		`{"emoji":"😂","targetAuthor":"+15559998888","targetSentTimestamp":1700000600000}`,
	} {
		line := []byte(fmt.Sprintf(`{"account":"+15550000000","envelope":{"sourceNumber":"+15553000006","timestamp":1700000607000,"dataMessage":{"timestamp":1700000607000,"reaction":%s}}}`, reactionJSON))
		if processed, err := bridge.processReceiveLine("+15550000000", line, true); err != nil || !processed {
			t.Fatalf("processReceiveLine(non-self reaction %s) = (%v, %v)", reactionJSON, processed, err)
		}
		if m, _ := store.GetMessageByID("signal:1700000600000"); m == nil || m.Status != "sent" {
			t.Fatalf("after reaction %s: %+v, want sent", reactionJSON, m)
		}
	}

	// Exact timestamp with explicit self targetAuthor promotes to read.
	exactSelf := []byte(`{"account":"+15550000000","envelope":{"sourceNumber":"+15553000006","timestamp":1700000608000,"dataMessage":{"timestamp":1700000608000,"reaction":{"emoji":"🔥","targetAuthor":"+15550000000","targetSentTimestamp":1700000600000}}}}`)
	if processed, err := bridge.processReceiveLine("+15550000000", exactSelf, true); err != nil || !processed {
		t.Fatalf("processReceiveLine(exactSelf reaction) = (%v, %v)", processed, err)
	}
	if m, _ := store.GetMessageByID("signal:1700000600000"); m == nil || m.Status != "read" {
		t.Fatalf("after exact self reaction = %+v, want read", m)
	}
}

func TestNonConversationalDataMessagesDoNotMarkPriorMessagesRead(t *testing.T) {
	store := newReceiptTestStore(t)
	if err := store.UpsertMessage(&db.Message{
		MessageID:      "signal:1700000700000",
		ConversationID: "signal:+15553000007",
		SenderNumber:   "+15550000000",
		Body:           "prior msg",
		TimestampMS:    1700000700000,
		Status:         "sent",
		IsFromMe:       true,
		SourcePlatform: "signal",
		SourceID:       "1700000700000",
	}); err != nil {
		t.Fatalf("seed message: %v", err)
	}
	bridge := &Bridge{account: "+15550000000", store: store, logger: zerolog.Nop(), contactByACI: map[string]string{}}

	for _, payload := range []string{
		`{"account":"+15550000000","envelope":{"sourceNumber":"+15553000007","timestamp":1700000710000,"dataMessage":{"timestamp":1700000710000,"expiresInSeconds":60,"isExpirationUpdate":true}}}`,
		`{"account":"+15550000000","envelope":{"sourceNumber":"+15553000007","timestamp":1700000711000,"dataMessage":{"timestamp":1700000711000,"remoteDelete":{"timestamp":1700000700000}}}}`,
		`{"account":"+15550000000","envelope":{"sourceNumber":"+15553000007","timestamp":1700000712000,"dataMessage":{"timestamp":1700000712000,"groupInfo":{"groupId":"grp","type":"UPDATE"}}}}`,
	} {
		if _, err := bridge.processReceiveLine("+15550000000", []byte(payload), true); err != nil {
			t.Fatalf("processReceiveLine(%s): %v", payload, err)
		}
		if m, _ := store.GetMessageByID("signal:1700000700000"); m == nil || m.Status != "sent" {
			t.Fatalf("after control payload %s = %+v, want sent", payload, m)
		}
	}

	reply := []byte(`{"account":"+15550000000","envelope":{"sourceNumber":"+15553000007","timestamp":1700000713000,"dataMessage":{"timestamp":1700000713000,"message":"saw it"}}}`)
	if processed, err := bridge.processReceiveLine("+15550000000", reply, true); err != nil || !processed {
		t.Fatalf("processReceiveLine(reply) = (%v, %v)", processed, err)
	}
	if m, _ := store.GetMessageByID("signal:1700000700000"); m == nil || m.Status != "read" {
		t.Fatalf("after real reply = %+v, want read", m)
	}
}

func TestRound2PendingGroupCacheLookupRaceSentEchoQuoteAndSendFallback(t *testing.T) {
	t.Run("pending receipts isolate groupCache across distinct senders", func(t *testing.T) {
		store := newReceiptTestStore(t)
		if err := store.UpsertConversation(&db.Conversation{
			ConversationID: "signal-group:pending-isolation",
			Name:           "Isolated Group",
			IsGroup:        true,
			Participants:   `[{"name":"Member","number":"+15551110001"}]`,
			LastMessageTS:  1700000800000,
			SourcePlatform: "signal",
		}); err != nil {
			t.Fatalf("seed group: %v", err)
		}
		bridge := &Bridge{account: "+15550000000", store: store, logger: zerolog.Nop(), contactByACI: map[string]string{}}
		bridge.ensureOutgoingObserver()
		defer bridge.Close()

		// Buffer member delivery receipt first, then outsider read receipt for the SAME timestamp.
		memberDelivery := []byte(`{"account":"+15550000000","envelope":{"sourceNumber":"+15551110001","timestamp":1700000800100,"receiptMessage":{"when":1700000800100,"isDelivery":true,"timestamps":[1700000800000]}}}`)
		outsiderRead := []byte(`{"account":"+15550000000","envelope":{"sourceNumber":"+15559990001","timestamp":1700000800200,"receiptMessage":{"when":1700000800200,"isRead":true,"timestamps":[1700000800000]}}}`)
		if _, err := bridge.processReceiveLine("+15550000000", memberDelivery, true); err != nil {
			t.Fatalf("memberDelivery: %v", err)
		}
		if _, err := bridge.processReceiveLine("+15550000000", outsiderRead, true); err != nil {
			t.Fatalf("outsiderRead: %v", err)
		}

		// Pre-save applyPendingReceiptsToMessage must stay delivered (not poisoned to read by outsider).
		preSave := &db.Message{
			MessageID:      "signal:1700000800000",
			ConversationID: "signal-group:pending-isolation",
			SenderNumber:   "+15550000000",
			Body:           "group isolation test",
			TimestampMS:    1700000800000,
			Status:         "sent",
			IsFromMe:       true,
			SourcePlatform: "signal",
			SourceID:       "1700000800000",
		}
		bridge.applyPendingReceiptsToMessage(preSave)
		if preSave.Status != "delivered" {
			t.Fatalf("preSave status = %q, want delivered (outsider read must not piggyback on member cache)", preSave.Status)
		}

		// Reset to sent and persist -> post-commit reconcile must stop at delivered (NOT read).
		preSave.Status = "sent"
		if err := store.UpsertMessage(preSave); err != nil {
			t.Fatalf("UpsertMessage: %v", err)
		}
		if m, _ := store.GetMessageByID("signal:1700000800000"); m == nil || m.Status != "delivered" {
			t.Fatalf("persisted status = %+v, want delivered (outsider read isolated)", m)
		}
	})

	t.Run("out-of-order SentMessage shares canonical wire ID and avoids duplicate or cross-send hijack", func(t *testing.T) {
		store := newReceiptTestStore(t)
		bridge := &Bridge{account: "+15550000000", connected: true, configDir: t.TempDir(), store: store, logger: zerolog.Nop(), contactByACI: map[string]string{}}

		// SentMessage arrives BEFORE SendText/v2wire commits.
		echoFirst := []byte(`{"account":"+15550000000","envelope":{"sourceNumber":"+15550000000","timestamp":1700000810000,"syncMessage":{"sentMessage":{"destinationNumber":"+15551110002","timestamp":1700000810000,"message":"hello race"}}}}`)
		if _, err := bridge.processReceiveLine("+15550000000", echoFirst, true); err != nil {
			t.Fatalf("echoFirst: %v", err)
		}
		if m, _ := store.GetMessageByID("signal:1700000810000"); m == nil || m.SourceID != "1700000810000" {
			t.Fatalf("echoFirst stored = %+v, want canonical signal:1700000810000", m)
		}
		// Late RecordOutgoingMessage for same canonical message succeeds cleanly (ON CONFLICT(message_id)).
		if err := store.RecordOutgoingMessage(&db.Message{
			MessageID:      "signal:1700000810000",
			ConversationID: "signal:+15551110002",
			SenderNumber:   "+15550000000",
			Body:           "hello race",
			TimestampMS:    1700000810000,
			Status:         "sent",
			IsFromMe:       true,
			SourcePlatform: "signal",
			SourceID:       "1700000810000",
		}, ""); err != nil {
			t.Fatalf("late RecordOutgoingMessage hit unique conflict: %v", err)
		}

		// Already-reconciled signal:local: row must NOT be reused by a second same-body send within 15s.
		if err := store.UpsertMessage(&db.Message{
			MessageID:      "signal:local:first-ok",
			ConversationID: "signal:+15551110002",
			SenderNumber:   "+15550000000",
			Body:           "ok",
			TimestampMS:    1700000820000,
			Status:         "read",
			IsFromMe:       true,
			SourcePlatform: "signal",
			SourceID:       "1700000820000",
		}); err != nil {
			t.Fatalf("seed reconciled local: %v", err)
		}
		secondOK := []byte(`{"account":"+15550000000","envelope":{"sourceNumber":"+15550000000","timestamp":1700000823000,"syncMessage":{"sentMessage":{"destinationNumber":"+15551110002","timestamp":1700000823000,"message":"ok"}}}}`)
		if _, err := bridge.processReceiveLine("+15550000000", secondOK, true); err != nil {
			t.Fatalf("secondOK: %v", err)
		}
		if first, _ := store.GetMessageByID("signal:local:first-ok"); first == nil || first.TimestampMS != 1700000820000 || first.SourceID != "1700000820000" {
			t.Fatalf("first reconciled row was hijacked: %+v", first)
		}
		if second, _ := store.GetMessageByID("signal:1700000823000"); second == nil || second.SourceID != "1700000823000" {
			t.Fatalf("second same-body send missing canonical row: %+v", second)
		}

		// Ambiguous multiple unresolved signal:local: candidates with same body within 15s skip fuzzy match.
		for _, id := range []string{"signal:local:dup-a", "signal:local:dup-b"} {
			if err := store.UpsertMessage(&db.Message{
				MessageID: id, ConversationID: "signal:+15551110003", SenderNumber: "+15550000000",
				Body: "same", TimestampMS: 1700000830000, Status: "sent", IsFromMe: true,
				SourcePlatform: "signal", SourceID: strings.TrimPrefix(id, "signal:"),
			}); err != nil {
				t.Fatalf("seed %s: %v", id, err)
			}
		}
		if got := bridge.matchLocalOutgoingMessage("signal:+15551110003", "same", 1700000831000); got != nil {
			t.Fatalf("ambiguous matchLocalOutgoingMessage = %+v, want nil", got)
		}
	})

	t.Run("peer quote of peer own message skips 1:1 bulk read inference and outgoing quote keeps canonical ID", func(t *testing.T) {
		store := newReceiptTestStore(t)
		bridge := &Bridge{account: "+15550000000", store: store, logger: zerolog.Nop(), contactByACI: map[string]string{}}
		if err := store.UpsertMessage(&db.Message{
			MessageID:      "signal:1700000840000",
			ConversationID: "signal:+15551110004",
			SenderNumber:   "+15550000000",
			Body:           "our earlier unread",
			TimestampMS:    1700000840000,
			Status:         "sent",
			IsFromMe:       true,
			SourcePlatform: "signal",
			SourceID:       "1700000840000",
		}); err != nil {
			t.Fatalf("seed message: %v", err)
		}

		// Peer quotes THEIR OWN earlier message: must NOT mark our prior 1:1 messages read.
		peerSelfQuote := []byte(`{"account":"+15550000000","envelope":{"sourceNumber":"+15551110004","timestamp":1700000850000,"dataMessage":{"timestamp":1700000850000,"message":"quoting myself","quote":{"id":1700000835000,"authorNumber":"+15551110004","text":"my old note"}}}}`)
		if _, err := bridge.processReceiveLine("+15550000000", peerSelfQuote, true); err != nil {
			t.Fatalf("peerSelfQuote: %v", err)
		}
		if m, _ := store.GetMessageByID("signal:1700000840000"); m == nil || m.Status != "sent" {
			t.Fatalf("after peer-self-quote = %+v, want sent unchanged", m)
		}

		// Peer quotes OUR outgoing canonical message: incoming row's ReplyToID keeps canonical ID for UI jumps.
		peerQuoteSelf := []byte(`{"account":"+15550000000","envelope":{"sourceNumber":"+15551110004","timestamp":1700000855000,"dataMessage":{"timestamp":1700000855000,"message":"replying to you","quote":{"id":1700000840000,"authorNumber":"+15550000000","text":"our earlier unread"}}}}`)
		if _, err := bridge.processReceiveLine("+15550000000", peerQuoteSelf, true); err != nil {
			t.Fatalf("peerQuoteSelf: %v", err)
		}
		msgs, err := store.GetMessagesByConversation("signal:+15551110004", 10)
		if err != nil {
			t.Fatalf("GetMessagesByConversation: %v", err)
		}
		var replyRow *db.Message
		for _, m := range msgs {
			if m.Body == "replying to you" {
				replyRow = m
			}
		}
		if replyRow == nil || replyRow.ReplyToID != "signal:1700000840000" {
			t.Fatalf("incoming reply row = %+v, want ReplyToID=signal:1700000840000", replyRow)
		}
		if m, _ := store.GetMessageByID("signal:1700000840000"); m == nil || m.Status != "read" {
			t.Fatalf("quoted canonical message = %+v, want read", m)
		}
	})

	t.Run("reaction on drifted v2wire TimestampMS resolves by wire ID and marks read", func(t *testing.T) {
		store := newReceiptTestStore(t)
		bridge := &Bridge{account: "+15550000000", store: store, logger: zerolog.Nop(), contactByACI: map[string]string{}}
		if err := store.UpsertMessage(&db.Message{
			MessageID:      "signal:1700000860000",
			ConversationID: "signal:+15551110005",
			SenderNumber:   "+15550000000",
			Body:           "drifted v2wire outbox update time",
			TimestampMS:    1700000920000, // +60s (>15s reaction window)
			Status:         "sent",
			IsFromMe:       true,
			SourcePlatform: "signal",
			SourceID:       "1700000860000",
		}); err != nil {
			t.Fatalf("seed drifted row: %v", err)
		}
		react := []byte(`{"account":"+15550000000","envelope":{"sourceNumber":"+15551110005","timestamp":1700000930000,"dataMessage":{"timestamp":1700000930000,"reaction":{"emoji":"🎉","targetAuthorNumber":"+15550000000","targetSentTimestamp":1700000860000}}}}`)
		if _, err := bridge.processReceiveLine("+15550000000", react, true); err != nil {
			t.Fatalf("processReceiveLine(react): %v", err)
		}
		if m, _ := store.GetMessageByID("signal:1700000860000"); m == nil || m.Status != "read" || !strings.Contains(m.Reactions, "🎉") {
			t.Fatalf("drifted v2wire msg after reaction = %+v, want read with 🎉 reaction", m)
		}
	})

	t.Run("group SendText recipient results authorize receipt on empty-roster group and SendText exit-0 non-JSON falls back cleanly", func(t *testing.T) {
		store := newReceiptTestStore(t)
		var logBuf bytes.Buffer
		bridge := &Bridge{
			account:      "+15550000000",
			connected:    true,
			configDir:    t.TempDir(),
			store:        store,
			logger:       zerolog.New(&logBuf),
			groupMembers: map[string][]string{},
			contactByACI: map[string]string{},
		}
		if err := store.UpsertConversation(&db.Conversation{
			ConversationID: "signal-group:send-recip-grp",
			Name:           "Send Recipients Group",
			IsGroup:        true,
			Participants:   "[]",
			LastMessageTS:  1700000870000,
			SourcePlatform: "signal",
		}); err != nil {
			t.Fatalf("seed group: %v", err)
		}

		installDaemonCallForTest(bridge, func(ctx context.Context, method string, params map[string]any) (json.RawMessage, error) {
			return json.RawMessage(`{"timestamp":1700000870000,"results":[{"recipientAddress":{"number":"+15551110006","uuid":"aci-send-6"},"type":"SUCCESS"}]}`), nil
		})
		sent, err := bridge.SendText("signal-group:send-recip-grp", "group hello", "")
		if err != nil {
			t.Fatalf("SendText(group): %v", err)
		}
		if err := store.RecordOutgoingMessage(sent, ""); err != nil {
			t.Fatalf("RecordOutgoingMessage: %v", err)
		}

		// Receipt using ACI from send result verifies even without listGroups.
		installDaemonCallForTest(bridge, func(ctx context.Context, method string, params map[string]any) (json.RawMessage, error) {
			return nil, fmt.Errorf("listGroups should not be needed")
		})
		receipt := []byte(`{"account":"+15550000000","envelope":{"sourceServiceId":"aci-send-6","timestamp":1700000870500,"receiptMessage":{"when":1700000870500,"isRead":true,"timestamps":[1700000870000]}}}`)
		if _, err := bridge.processReceiveLine("+15550000000", receipt, true); err != nil {
			t.Fatalf("processReceiveLine(group send recip receipt): %v", err)
		}
		if m, _ := store.GetMessageByID("signal:1700000870000"); m == nil || m.Status != "read" {
			t.Fatalf("group message after send-result recipient receipt = %+v, want read", m)
		}

		// SendText returns an error for invalid structured JSON daemon results instead of a fake sent placeholder.
		for _, invalid := range []json.RawMessage{
			json.RawMessage(`{"timestamp":1700000870000}`),
			json.RawMessage(`"ok"`),
		} {
			installDaemonCallForTest(bridge, func(ctx context.Context, method string, params map[string]any) (json.RawMessage, error) {
				return invalid, nil
			})
			msg, err := bridge.SendText("signal:+15551110006", "delivered plain", "")
			if err == nil || msg != nil {
				t.Fatalf("SendText(%s) = (%+v, %v), want (nil, error)", string(invalid), msg, err)
			}
		}
	})

	t.Run("concurrent lookup-to-enqueue race between RecordOutgoingMessage and early receipt never strands receipt", func(t *testing.T) {
		store := newReceiptTestStore(t)
		bridge := &Bridge{
			account:      "+15550000000",
			configDir:    t.TempDir(),
			store:        store,
			logger:       zerolog.Nop(),
			contactByACI: map[string]string{},
		}
		bridge.ensureOutgoingObserver()
		defer bridge.Close()

		const iterations = 25
		for i := 0; i < iterations; i++ {
			ts := int64(1700000950000 + i)
			id := fmt.Sprintf("signal:%d", ts)
			receipt := []byte(fmt.Sprintf(`{"account":"+15550000000","envelope":{"sourceNumber":"+15551110007","timestamp":%d,"receiptMessage":{"when":%d,"isRead":true,"timestamps":[%d]}}}`, ts+10, ts+10, ts))
			errCh := make(chan error, 2)
			go func() {
				errCh <- store.RecordOutgoingMessage(&db.Message{
					MessageID:      id,
					ConversationID: "signal:+15551110007",
					SenderNumber:   "+15550000000",
					Body:           "race msg",
					TimestampMS:    ts,
					Status:         "sent",
					IsFromMe:       true,
					SourcePlatform: "signal",
					SourceID:       fmt.Sprintf("%d", ts),
				}, "")
			}()
			go func() {
				_, err := bridge.processReceiveLine("+15550000000", receipt, true)
				errCh <- err
			}()
			for j := 0; j < 2; j++ {
				if err := <-errCh; err != nil {
					t.Fatalf("iteration %d concurrent error: %v", i, err)
				}
			}
			m, err := store.GetMessageByID(id)
			if err != nil || m == nil || m.Status != "read" {
				t.Fatalf("iteration %d row = (%+v, %v), want status=read", i, m, err)
			}
		}
	})
}

func TestRound3GroupVerificationWarningsRaceAndPeerQuoteResolution(t *testing.T) {
	t.Run("explicit group send recipient roster does not fall through to broader group membership", func(t *testing.T) {
		store := newReceiptTestStore(t)
		const groupID = "group-strict-roster"
		const convID = "signal-group:" + groupID
		if err := store.UpsertConversation(&db.Conversation{
			ConversationID: convID, IsGroup: true, SourcePlatform: "signal",
			Participants: `[{"number":"+15551110001"},{"number":"+15551110002"}]`,
		}); err != nil {
			t.Fatalf("UpsertConversation: %v", err)
		}
		if err := store.UpsertMessage(&db.Message{
			MessageID: "signal:1700001001000", ConversationID: convID,
			SenderNumber: "+15550000000", Body: "subset send", TimestampMS: 1700001001000,
			Status: "sent", IsFromMe: true, SourcePlatform: "signal", SourceID: "1700001001000",
		}); err != nil {
			t.Fatalf("UpsertMessage: %v", err)
		}
		bridge := &Bridge{
			account:             "+15550000000",
			configDir:           t.TempDir(),
			store:               store,
			logger:              zerolog.Nop(),
			groupSendRecipients: map[int64][]string{1700001001000: {"+15551110001"}},
		}
		// Sender +15551110002 is in the group roster, NOT in the send-time recipient roster for 1700001001000.
		outsiderReceipt := []byte(`{"account":"+15550000000","envelope":{"sourceNumber":"+15551110002","timestamp":1700001002000,"receiptMessage":{"when":1700001002000,"isRead":true,"timestamps":[1700001001000]}}}`)
		if _, err := bridge.processReceiveLine("+15550000000", outsiderReceipt, true); err != nil {
			t.Fatalf("processReceiveLine(outsider): %v", err)
		}
		if m, _ := store.GetMessageByID("signal:1700001001000"); m == nil || m.Status != "sent" {
			t.Fatalf("status after non-send-recipient group member = %+v, want sent", m)
		}
		rosterReceipt := []byte(`{"account":"+15550000000","envelope":{"sourceNumber":"+15551110001","timestamp":1700001003000,"receiptMessage":{"when":1700001003000,"isRead":true,"timestamps":[1700001001000]}}}`)
		if _, err := bridge.processReceiveLine("+15550000000", rosterReceipt, true); err != nil {
			t.Fatalf("processReceiveLine(roster): %v", err)
		}
		if m, _ := store.GetMessageByID("signal:1700001001000"); m == nil || m.Status != "read" {
			t.Fatalf("status after send-recipient member = %+v, want read", m)
		}
	})

	t.Run("stale group participants refresh via listGroups even with WARN log lines and closed race safety", func(t *testing.T) {
		const groupID = "group-stale-roster"
		const convID = "signal-group:" + groupID
		newMemberACI := "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"

		store := newReceiptTestStore(t)
		// Seed conversation with STALE peer roster missing +15551110009.
		if err := store.UpsertConversation(&db.Conversation{
			ConversationID: convID, Name: "Stale Group", IsGroup: true, SourcePlatform: "signal",
			Participants: `[{"number":"+15551110001"}]`,
		}); err != nil {
			t.Fatalf("UpsertConversation: %v", err)
		}
		if err := store.UpsertMessage(&db.Message{
			MessageID: "signal:1700001010000", ConversationID: convID,
			SenderNumber: "+15550000000", Body: "stale roster msg", TimestampMS: 1700001010000,
			Status: "sent", IsFromMe: true, SourcePlatform: "signal", SourceID: "1700001010000",
		}); err != nil {
			t.Fatalf("UpsertMessage: %v", err)
		}

		bridge := &Bridge{
			account:   "+15550000000",
			configDir: t.TempDir(),
			store:     store,
			logger:    zerolog.Nop(),
			groupMembers: map[string][]string{
				groupID: {"+15551110001"},
			},
		}
		listCalls := 0
		installDaemonCallForTest(bridge, func(_ context.Context, method string, _ map[string]any) (json.RawMessage, error) {
			switch method {
			case "listGroups":
				listCalls++
				// Prefix and suffix noisy WARN/INFO lines around multi-line JSON.
				return json.RawMessage("WARN main something\n[\n  {\"id\":\"" + groupID + "\",\"name\":\"Refreshed Group\",\"isMember\":true,\"members\":[{\"number\":\"+15550000000\"},{\"number\":\"+15551110001\"},{\"number\":\"+15551110009\",\"aci\":\"" + newMemberACI + "\"}]}\n]\nINFO tail log\n"), nil
			case "listContacts":
				return json.RawMessage("[]"), nil
			default:
				return nil, fmt.Errorf("unexpected method: %s", method)
			}
		})
		receipt := []byte(`{"account":"+15550000000","envelope":{"sourceServiceId":"` + newMemberACI + `","timestamp":1700001011000,"receiptMessage":{"when":1700001011000,"isRead":true,"timestamps":[1700001010000]}}}`)
		if _, err := bridge.processReceiveLine("+15550000000", receipt, true); err != nil {
			t.Fatalf("processReceiveLine(refreshed member): %v", err)
		}
		if listCalls != 1 {
			t.Fatalf("listGroups call count = %d, want 1", listCalls)
		}
		if m, _ := store.GetMessageByID("signal:1700001010000"); m == nil || m.Status != "read" {
			t.Fatalf("group msg after listGroups refresh = %+v, want read", m)
		}

		// Concurrent parseSignalSendRecipientAddress + Close() must be race-free.
		done := make(chan struct{})
		rawMember := json.RawMessage(`{"number":"+15551110010","aci":"12345678-1111-2222-3333-123456789012"}`)
		go func() {
			defer close(done)
			for i := 0; i < 50; i++ {
				bridge.parseSignalSendRecipientAddress(rawMember)
			}
		}()
		bridge.Close()
		<-done
	})

	t.Run("peer quote resolution prefers E164 over UUID, resolves ACI via contacts, and guards authorless 1:1 quotes", func(t *testing.T) {
		store := newReceiptTestStore(t)
		const (
			account  = "+15550000000"
			peerNum  = "+15551110020"
			peerACI  = "77777777-8888-9999-aaaa-bbbbbbbbbbbb"
			directID = "signal:" + peerNum
			groupID  = "signal-group:quote-grp"
		)
		bridge := &Bridge{
			account: account,
			store:   store,
			logger:  zerolog.Nop(),
			contactByACI: map[string]string{
				peerACI: peerNum,
			},
		}

		// Incoming peer message stored under E.164 hash (how handleDataMessage stores it).
		wantDirectPeer := "signal:" + signalIncomingSourceID(directID, peerNum, 1700001020000, "")
		wantGroupPeer := "signal:" + signalIncomingSourceID(groupID, peerNum, 1700001021000, "")

		// 1. Peer quote carrying BOTH authorNumber and authorUuid prefers authorNumber.
		if got := bridge.resolveSignalQuoteReplyID(groupID, account, &signalQuotedMessage{
			ID:           1700001021000,
			AuthorNumber: peerNum,
			AuthorUUID:   peerACI,
		}); got != wantGroupPeer {
			t.Fatalf("both number+uuid quote ReplyToID = %q, want %q", got, wantGroupPeer)
		}

		// 2. ACI-only peer quote resolves via bridge contacts to E.164.
		if got := bridge.resolveSignalQuoteReplyID(groupID, account, &signalQuotedMessage{
			ID:        1700001021000,
			AuthorACI: peerACI,
		}); got != wantGroupPeer {
			t.Fatalf("ACI-only contact-resolved quote ReplyToID = %q, want %q", got, wantGroupPeer)
		}

		// 3. Authorless 1:1 quote MUST NOT fabricate "signal:<quoteTS>" when no outgoing msg exists at quoteTS;
		// instead it resolves to the 1:1 peer's incoming message hash.
		if got := bridge.resolveSignalQuoteReplyID(directID, account, &signalQuotedMessage{
			ID: 1700001020000,
		}); got != wantDirectPeer {
			t.Fatalf("authorless 1:1 non-self quote ReplyToID = %q, want peer incoming hash %q", got, wantDirectPeer)
		}

		// 4. Authorless 1:1 quote DOES resolve to outgoing message when DB holds that outgoing message.
		if err := store.UpsertMessage(&db.Message{
			MessageID: "signal:1700001022000", ConversationID: directID,
			SenderNumber: account, Body: "my msg", TimestampMS: 1700001022000,
			Status: "sent", IsFromMe: true, SourcePlatform: "signal", SourceID: "1700001022000",
		}); err != nil {
			t.Fatalf("seed outgoing quoted msg: %v", err)
		}
		if got := bridge.resolveSignalQuoteReplyID(directID, account, &signalQuotedMessage{
			ID: 1700001022000,
		}); got != "signal:1700001022000" {
			t.Fatalf("authorless 1:1 self quote ReplyToID = %q, want signal:1700001022000", got)
		}
	})
}

func TestGroupReceiptRefreshesRosterBeforeCheckingStaleStoredParticipants(t *testing.T) {
	store := newReceiptTestStore(t)
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: "signal-group:roster-refresh",
		Name:           "Group",
		IsGroup:        true,
		Participants:   `[{"name":"Self","number":"+15550000000","is_me":true},{"name":"Removed","number":"+15556660001"}]`,
		LastMessageTS:  1700002001000,
		SourcePlatform: "signal",
	}); err != nil {
		t.Fatalf("seed group: %v", err)
	}
	if err := store.UpsertMessage(&db.Message{
		MessageID:      "signal:1700002001000",
		ConversationID: "signal-group:roster-refresh",
		SenderNumber:   "+15550000000",
		Body:           "group msg",
		TimestampMS:    1700002001000,
		Status:         "sent",
		IsFromMe:       true,
		SourcePlatform: "signal",
		SourceID:       "1700002001000",
	}); err != nil {
		t.Fatalf("seed message: %v", err)
	}

	bridge := &Bridge{
		store:     store,
		logger:    zerolog.Nop(),
		configDir: t.TempDir(),
	}
	installDaemonCallForTest(bridge, func(ctx context.Context, method string, params map[string]any) (json.RawMessage, error) {
		if method == "listGroups" {
			return json.RawMessage(`[{"id":"roster-refresh","name":"Group","members":[{"number":"+15550000000"},{"number":"+15556660002"}]}]`), nil
		}
		return json.RawMessage("[]"), nil
	})

	// Receipt from removed ex-member (+15556660001) still in stale DB JSON must be rejected after live refresh.
	staleReceipt := []byte(`{"account":"+15550000000","envelope":{"sourceNumber":"+15556660001","timestamp":1700002001100,"receiptMessage":{"when":1700002001100,"isRead":true,"timestamps":[1700002001000]}}}`)
	if processed, err := bridge.processReceiveLine("+15550000000", staleReceipt, true); err != nil || !processed {
		t.Fatalf("processReceiveLine(stale) = (%v, %v)", processed, err)
	}
	if m, _ := store.GetMessageByID("signal:1700002001000"); m == nil || m.Status != "sent" {
		t.Fatalf("after ex-member receipt status = %+v, want sent", m)
	}

	// Receipt from current live member (+15556660002) succeeds.
	memberReceipt := []byte(`{"account":"+15550000000","envelope":{"sourceNumber":"+15556660002","timestamp":1700002001200,"receiptMessage":{"when":1700002001200,"isRead":true,"timestamps":[1700002001000]}}}`)
	if processed, err := bridge.processReceiveLine("+15550000000", memberReceipt, true); err != nil || !processed {
		t.Fatalf("processReceiveLine(member) = (%v, %v)", processed, err)
	}
	if m, _ := store.GetMessageByID("signal:1700002001000"); m == nil || m.Status != "read" {
		t.Fatalf("after current member receipt status = %+v, want read", m)
	}
}

func TestFuzzyMatchDoesNotReuseAlreadyReconciledOrDesktopOutgoingRow(t *testing.T) {
	store := newReceiptTestStore(t)
	const convID = "signal:+15557770001"
	const firstTS = int64(1700003001000)
	const secondTS = int64(1700003005000) // within 15s drift window
	alias1 := v2keys.SignalSentLocalAlias(convID, firstTS)
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: convID, Name: "Peer", LastMessageTS: firstTS, SourcePlatform: "signal",
	}); err != nil {
		t.Fatalf("seed conv: %v", err)
	}
	if err := store.UpsertMessage(&db.Message{
		MessageID: "signal:" + v2keys.SignalLocalAlias(convID, firstTS), ConversationID: convID, SenderNumber: "+15550000000",
		Body: "same text", TimestampMS: firstTS, Status: "sent", IsFromMe: true,
		SourcePlatform: "signal", SourceID: alias1,
	}); err != nil {
		t.Fatalf("seed confirmed desktop/local msg: %v", err)
	}
	legacySentID := "signal:local:legacy-sent-marker"
	if err := store.UpsertMessage(&db.Message{
		MessageID: legacySentID, ConversationID: convID, SenderNumber: "+15550000000",
		Body: "same text", TimestampMS: firstTS + 1000, Status: "sent", IsFromMe: true,
		SourcePlatform: "signal", SourceID: fmt.Sprintf("sent:%d", firstTS+1000),
	}); err != nil {
		t.Fatalf("seed legacy sent: msg: %v", err)
	}

	bridge := &Bridge{account: "+15550000000", store: store, logger: zerolog.Nop()}
	secondEcho := fmt.Appendf(nil, `{"account":"+15550000000","envelope":{"sourceNumber":"+15550000000","timestamp":%d,"syncMessage":{"sentMessage":{"destinationNumber":"+15557770001","timestamp":%d,"message":"same text"}}}}`, secondTS, secondTS)
	if processed, err := bridge.processReceiveLine("+15550000000", secondEcho, true); err != nil || !processed {
		t.Fatalf("processReceiveLine = (%v, %v)", processed, err)
	}
	rows, err := store.GetMessagesByConversation(convID, 10)
	if err != nil {
		t.Fatalf("GetMessagesByConversation: %v", err)
	}
	if len(rows) != 3 {
		t.Fatalf("got %d rows, want 3 distinct outgoing messages", len(rows))
	}
	firstRow, _ := store.GetMessageByID("signal:" + v2keys.SignalLocalAlias(convID, firstTS))
	if firstRow == nil || firstRow.TimestampMS != firstTS {
		t.Fatalf("first reconciled row was overwritten: %+v", firstRow)
	}
	secondRow, _ := store.GetMessageByID(fmt.Sprintf("signal:%d", secondTS))
	if secondRow == nil || secondRow.TimestampMS != secondTS {
		t.Fatalf("missing new canonical row for second send: %+v", secondRow)
	}
}

func TestCrossConversationSameMillisecondEchoDoesNotHijackCanonicalMessage(t *testing.T) {
	store := newReceiptTestStore(t)
	const ts = int64(1700004001000)
	const convA = "signal:+15558880001"
	const convB = "signal:+15558880002"
	for _, cid := range []string{convA, convB} {
		if err := store.UpsertConversation(&db.Conversation{
			ConversationID: cid, Name: cid, LastMessageTS: ts, SourcePlatform: "signal",
		}); err != nil {
			t.Fatalf("seed conv %s: %v", cid, err)
		}
	}
	if err := store.UpsertMessage(&db.Message{
		MessageID: fmt.Sprintf("signal:%d", ts), ConversationID: convA, SenderNumber: "+15550000000",
		Body: "hello A", TimestampMS: ts, Status: "sent", IsFromMe: true,
		SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", ts),
	}); err != nil {
		t.Fatalf("seed convA canonical msg: %v", err)
	}

	bridge := &Bridge{account: "+15550000000", store: store, logger: zerolog.Nop()}
	echoB := fmt.Appendf(nil, `{"account":"+15550000000","envelope":{"sourceNumber":"+15550000000","timestamp":%d,"syncMessage":{"sentMessage":{"destinationNumber":"+15558880002","timestamp":%d,"message":"hello B"}}}}`, ts, ts)
	if processed, err := bridge.processReceiveLine("+15550000000", echoB, true); err != nil || !processed {
		t.Fatalf("processReceiveLine(echoB) = (%v, %v)", processed, err)
	}

	msgA, _ := store.GetMessageByID(fmt.Sprintf("signal:%d", ts))
	if msgA == nil || msgA.ConversationID != convA || msgA.Body != "hello A" {
		t.Fatalf("convA canonical row was hijacked: %+v", msgA)
	}
	aliasB := v2keys.SignalSentLocalAlias(convB, ts)
	msgB, _ := store.GetMessageByID("signal:" + v2keys.SignalLocalAlias(convB, ts))
	if msgB == nil || msgB.ConversationID != convB || msgB.Body != "hello B" || msgB.SourceID != aliasB {
		t.Fatalf("convB collision row = %+v, want alias=%s", msgB, aliasB)
	}
}

func TestDesktopOnlyOutgoingRowMatchesReceiptsAndSentAtZeroExcluded(t *testing.T) {
	store := newReceiptTestStore(t)
	const convID = "signal:+15559990001"
	const confirmedTS = int64(1700005001000)
	const unconfirmedTS = int64(1700005002000)
	const legacyLocalTS = int64(1700005003000)
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: convID, Name: "Peer", LastMessageTS: legacyLocalTS, SourcePlatform: "signal",
	}); err != nil {
		t.Fatalf("seed conv: %v", err)
	}
	confirmedLocalID := v2keys.SignalLocalAlias(convID, confirmedTS)
	confirmedAlias := v2keys.SignalSentLocalAlias(convID, confirmedTS)
	if err := store.UpsertMessage(&db.Message{
		MessageID: "signal:" + confirmedLocalID, ConversationID: convID, SenderNumber: "+15550000000",
		Body: "sentAt > 0", TimestampMS: confirmedTS, Status: "sent", IsFromMe: true,
		SourcePlatform: "signal", SourceID: confirmedAlias,
	}); err != nil {
		t.Fatalf("seed confirmed desktop msg: %v", err)
	}
	unconfirmedAlias := v2keys.SignalLocalAlias(convID, unconfirmedTS)
	if err := store.UpsertMessage(&db.Message{
		MessageID: "signal:" + unconfirmedAlias, ConversationID: convID, SenderNumber: "+15550000000",
		Body: "sentAt <= 0", TimestampMS: unconfirmedTS, Status: "sent", IsFromMe: true,
		SourcePlatform: "signal", SourceID: "received:" + strings.TrimPrefix(unconfirmedAlias, "local:"),
	}); err != nil {
		t.Fatalf("seed unconfirmed desktop msg: %v", err)
	}
	legacyLocalAlias := v2keys.SignalLocalAlias(convID, legacyLocalTS)
	if err := store.UpsertMessage(&db.Message{
		MessageID: "signal:" + legacyLocalAlias, ConversationID: convID, SenderNumber: "+15550000000",
		Body: "pre-PR desktop without sent_at", TimestampMS: legacyLocalTS, Status: "sent", IsFromMe: true,
		SourcePlatform: "signal", SourceID: legacyLocalAlias,
	}); err != nil {
		t.Fatalf("seed legacy local desktop msg: %v", err)
	}

	bridge := &Bridge{account: "+15550000000", store: store, logger: zerolog.Nop()}
	receipt := fmt.Appendf(nil, `{"account":"+15550000000","envelope":{"sourceNumber":"+15559990001","timestamp":1700005009000,"receiptMessage":{"when":1700005009000,"isRead":true,"timestamps":[%d,%d,%d]}}}`, confirmedTS, unconfirmedTS, legacyLocalTS)
	if processed, err := bridge.processReceiveLine("+15550000000", receipt, true); err != nil || !processed {
		t.Fatalf("processReceiveLine = (%v, %v)", processed, err)
	}
	// Also verify reactions and quotes targeting legacyLocalTS do NOT mark pre-PR Desktop row read.
	react := fmt.Appendf(nil, `{"account":"+15550000000","envelope":{"sourceNumber":"+15559990001","timestamp":1700005009100,"dataMessage":{"timestamp":1700005009100,"reaction":{"emoji":"👍","targetAuthorNumber":"+15550000000","targetSentTimestamp":%d}}}}`, legacyLocalTS)
	if _, err := bridge.processReceiveLine("+15550000000", react, true); err != nil {
		t.Fatalf("processReceiveLine(react): %v", err)
	}
	quote := fmt.Appendf(nil, `{"account":"+15550000000","envelope":{"sourceNumber":"+15559990001","timestamp":1700005009200,"dataMessage":{"timestamp":1700005009200,"message":"quoting missing msg","quote":{"id":%d,"authorNumber":"+15550000000","text":"other"}}}}`, legacyLocalTS)
	if _, err := bridge.processReceiveLine("+15550000000", quote, true); err != nil {
		t.Fatalf("processReceiveLine(quote): %v", err)
	}
	if m, _ := store.GetMessageByID("signal:" + confirmedLocalID); m == nil || m.Status != "read" {
		t.Fatalf("Desktop SentAt>0 row = %+v, want read", m)
	}
	if m, _ := store.GetMessageByID("signal:" + unconfirmedAlias); m == nil || m.Status != "sent" {
		t.Fatalf("Desktop SentAt<=0 received row = %+v, want sent", m)
	}
	if m, _ := store.GetMessageByID("signal:" + legacyLocalAlias); m == nil || m.Status != "sent" {
		t.Fatalf("Pre-PR Desktop local: row = %+v, want sent (not read)", m)
	}
}

func TestSignalLocalAliasPendingReceiptDrain(t *testing.T) {
	store := newReceiptTestStore(t)
	const selfAccount = "+15550000000"
	const peer = "+15559990001"
	const convID = "signal:" + peer
	const sentTS = int64(1700000999000)

	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: convID, Name: "Peer", LastMessageTS: sentTS,
		SourcePlatform: "signal", Participants: fmt.Sprintf(`[{"number":%q}]`, peer),
	}); err != nil {
		t.Fatalf("UpsertConversation: %v", err)
	}
	bridge := &Bridge{account: selfAccount, store: store, logger: zerolog.Nop()}

	// Early read receipt arrives before the local fallback / echo row exists.
	bridge.handleReceiptMessage(selfAccount, &signalEnvelope{
		SourceNumber: peer,
		Timestamp:    sentTS + 100,
		ReceiptMessage: &signalReceiptMessage{
			When:       sentTS + 100,
			IsRead:     true,
			Timestamps: []int64{sentTS},
		},
	})

	// SendText fallback wrote a signal:local: row; SyncMessage.SentMessage later
	// updates SourceID to v2keys.SignalSentLocalAlias(convID, sentTS) while keeping signal:local:.
	alias := v2keys.SignalSentLocalAlias(convID, sentTS)
	msg := &db.Message{
		MessageID:      "signal:local:fallback-parse-err",
		ConversationID: convID,
		SenderNumber:   selfAccount,
		Body:           "fallback send",
		TimestampMS:    sentTS,
		Status:         "sent",
		IsFromMe:       true,
		SourcePlatform: "signal",
		SourceID:       alias,
	}
	ts, ok := signalMessageProtocolTimestamp(msg)
	if !ok || ts != sentTS {
		t.Fatalf("signalMessageProtocolTimestamp(alias) = (%d, %v), want (%d, true)", ts, ok, sentTS)
	}
	if err := store.UpsertMessage(msg); err != nil {
		t.Fatalf("UpsertMessage: %v", err)
	}
	got, err := store.GetMessageByID(msg.MessageID)
	if err != nil || got == nil || got.Status != "read" {
		t.Fatalf("alias row after pending receipt drain = (%+v, %v), want status=read", got, err)
	}
	if snap := bridge.snapshotPendingReceipts(sentTS); len(snap) != 0 {
		t.Fatalf("pendingReceipts still present after drain: %+v", snap)
	}
}
