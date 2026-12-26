package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"

	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/whatsapplive"
)

func testSendApp(t *testing.T) *App {
	t.Helper()
	store, err := db.New(":memory:")
	if err != nil {
		t.Fatalf("create db: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	return &App{
		Store:  store,
		Logger: zerolog.Nop(),
	}
}

func TestSendTextToConversationSMSPersistsOutgoingMessage(t *testing.T) {
	a := testSendApp(t)
	if err := a.Store.UpsertConversation(&db.Conversation{
		ConversationID: "sms-conv-1",
		Name:           "Taylor",
		LastMessageTS:  time.Now().UnixMilli(),
	}); err != nil {
		t.Fatalf("seed conversation: %v", err)
	}

	originalGetGoogleConversation := getGoogleConversationForSend
	originalSendGoogleTextPayload := sendGoogleTextPayload
	getGoogleConversationForSend = func(_ *App, conversationID string) (*gmproto.Conversation, error) {
		if conversationID != "sms-conv-1" {
			t.Fatalf("conversationID = %q, want sms-conv-1", conversationID)
		}
		return &gmproto.Conversation{ConversationID: conversationID}, nil
	}
	sendGoogleTextPayload = func(_ *App, payload *gmproto.SendMessageRequest) (*gmproto.SendMessageResponse, error) {
		if payload.GetConversationID() != "sms-conv-1" {
			t.Fatalf("conversationID = %q, want sms-conv-1", payload.GetConversationID())
		}
		if payload.GetMessagePayload().GetMessageInfo()[0].GetMessageContent().GetContent() != "hello sms" {
			t.Fatalf("unexpected message payload: %#v", payload.GetMessagePayload())
		}
		return &gmproto.SendMessageResponse{Status: gmproto.SendMessageResponse_SUCCESS}, nil
	}
	t.Cleanup(func() {
		getGoogleConversationForSend = originalGetGoogleConversation
		sendGoogleTextPayload = originalSendGoogleTextPayload
	})

	conv, msg, err := a.SendTextToConversation("sms-conv-1", "hello sms")
	if err != nil {
		t.Fatalf("SendTextToConversation(): %v", err)
	}
	if conv == nil || conv.ConversationID != "sms-conv-1" {
		t.Fatalf("unexpected conversation: %#v", conv)
	}
	if msg == nil || msg.Body != "hello sms" {
		t.Fatalf("unexpected message: %#v", msg)
	}
	stored, err := a.Store.GetMessageByID(msg.MessageID)
	if err != nil {
		t.Fatalf("GetMessageByID(): %v", err)
	}
	if stored == nil || stored.Body != "hello sms" {
		t.Fatalf("expected persisted outgoing sms message, got %#v", stored)
	}
}

func TestSendTextToConversationSMSRejectedUsesPhoneReachability(t *testing.T) {
	a := testSendApp(t)
	a.SessionPath = filepath.Join(t.TempDir(), "session.json")
	if err := os.WriteFile(a.SessionPath, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	a.RecordGooglePhoneResponding(false)
	if err := a.Store.UpsertConversation(&db.Conversation{
		ConversationID: "sms-conv-1",
		Name:           "Taylor",
		LastMessageTS:  time.Now().UnixMilli(),
	}); err != nil {
		t.Fatalf("seed conversation: %v", err)
	}

	originalGetGoogleConversation := getGoogleConversationForSend
	originalSendGoogleTextPayload := sendGoogleTextPayload
	getGoogleConversationForSend = func(_ *App, conversationID string) (*gmproto.Conversation, error) {
		return &gmproto.Conversation{ConversationID: conversationID}, nil
	}
	sendGoogleTextPayload = func(_ *App, payload *gmproto.SendMessageRequest) (*gmproto.SendMessageResponse, error) {
		return &gmproto.SendMessageResponse{Status: gmproto.SendMessageResponse_UNKNOWN}, nil
	}
	t.Cleanup(func() {
		getGoogleConversationForSend = originalGetGoogleConversation
		sendGoogleTextPayload = originalSendGoogleTextPayload
	})

	_, _, err := a.SendTextToConversation("sms-conv-1", "hello sms")
	if err == nil {
		t.Fatal("expected send rejection")
	}
	if !strings.Contains(err.Error(), "phone isn't responding") {
		t.Fatalf("expected phone reachability error, got %v", err)
	}
	if a.googleSendFailures.Load() != 0 {
		t.Fatalf("googleSendFailures = %d, want 0", a.googleSendFailures.Load())
	}
	if a.GoogleStatus().NeedsRepair {
		t.Fatal("phone-offline send rejection must not mark Google session for repair")
	}
}

func TestSendTextToConversationLookupAuthErrorMarksDisconnected(t *testing.T) {
	a := testSendApp(t)
	a.Connected.Store(true)
	a.SessionPath = filepath.Join(t.TempDir(), "session.json")
	if err := os.WriteFile(a.SessionPath, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := a.Store.UpsertConversation(&db.Conversation{
		ConversationID: "sms-conv-auth",
		Name:           "Taylor",
		LastMessageTS:  time.Now().UnixMilli(),
	}); err != nil {
		t.Fatalf("seed conversation: %v", err)
	}

	originalGetGoogleConversation := getGoogleConversationForSend
	getGoogleConversationForSend = func(_ *App, conversationID string) (*gmproto.Conversation, error) {
		return nil, errors.New("HTTP 401: invalid authentication credentials")
	}
	t.Cleanup(func() {
		getGoogleConversationForSend = originalGetGoogleConversation
	})

	_, _, err := a.SendTextToConversation("sms-conv-auth", "hello sms")
	if err == nil {
		t.Fatal("expected lookup error")
	}
	if a.Connected.Load() {
		t.Fatal("auth-invalid lookup error should mark Google disconnected")
	}
	if a.GoogleStatus().NeedsRepair {
		t.Fatal("auth-invalid lookup error should use cookie-refresh reconnect, not repair")
	}
	if got := a.GoogleStatus().LastError; got != googleAuthExpiredStatusMessage {
		t.Fatalf("last error = %q, want %q", got, googleAuthExpiredStatusMessage)
	}
}

func TestSendTextToConversationUnsupportedPlatform(t *testing.T) {
	a := testSendApp(t)
	if err := a.Store.UpsertConversation(&db.Conversation{
		ConversationID: "gchat:1",
		Name:           "Imported Chat",
		LastMessageTS:  time.Now().UnixMilli(),
		SourcePlatform: "gchat",
	}); err != nil {
		t.Fatalf("seed conversation: %v", err)
	}

	_, _, err := a.SendTextToConversation("gchat:1", "hello")
	if err == nil {
		t.Fatal("expected unsupported platform error")
	}
	if !strings.Contains(err.Error(), "not supported") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestSendTextToConversationGoogleAuthErrorMarksDisconnected(t *testing.T) {
	a := testSendApp(t)
	a.Connected.Store(true)
	if err := a.Store.UpsertConversation(&db.Conversation{
		ConversationID: "sms-conv-1",
		Name:           "Taylor",
		LastMessageTS:  time.Now().UnixMilli(),
		SourcePlatform: "sms",
	}); err != nil {
		t.Fatalf("seed conversation: %v", err)
	}

	originalGetGoogleConversation := getGoogleConversationForSend
	getGoogleConversationForSend = func(_ *App, _ string) (*gmproto.Conversation, error) {
		return nil, errors.New("get conversation: HTTP 401: 16: Request had invalid authentication credentials")
	}
	t.Cleanup(func() {
		getGoogleConversationForSend = originalGetGoogleConversation
	})

	_, _, err := a.SendTextToConversation("sms-conv-1", "hello sms")
	if err == nil {
		t.Fatal("expected send error")
	}
	if a.Connected.Load() {
		t.Fatal("expected auth error to mark Google disconnected")
	}
	if got := a.GoogleStatus().LastError; got != googleAuthExpiredStatusMessage {
		t.Fatalf("last error = %q, want %q", got, googleAuthExpiredStatusMessage)
	}
}

func TestStoreBackfillMessage_ReconcilesContentlessOutgoingStatusAndDropsEmptyStubs(t *testing.T) {
	a := testSendApp(t)
	if err := a.Store.UpsertConversation(&db.Conversation{
		ConversationID: "c-bf", Name: "Backfill", SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := a.Store.ClaimOutgoingSendKey("k_bf", "c-bf"); err != nil {
		t.Fatal(err)
	}
	localBF, err := a.Store.ReserveGoogleTmpAliasForSendKey("wire-bf", "k_bf", "k_bf", "c-bf")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Store.CompleteOutgoingSendKeyForWire("k_bf", "wire-bf", localBF, db.OutgoingSendStatusSent); err != nil {
		t.Fatal(err)
	}
	mkProto := func(id, wireTmpID, body string, status gmproto.MessageStatusType, ts int64) *gmproto.Message {
		var info []*gmproto.MessageInfo
		if body != "" {
			info = []*gmproto.MessageInfo{{
				Data: &gmproto.MessageInfo_MessageContent{MessageContent: &gmproto.MessageContent{Content: body}},
			}}
		}
		return &gmproto.Message{
			MessageID: id, ConversationID: "c-bf", Timestamp: ts * 1000, TmpID: wireTmpID,
			SenderParticipant: &gmproto.Participant{IsMe: true, FullName: "Me", ID: &gmproto.SmallInfo{Number: "+15550000"}},
			MessageStatus:     &gmproto.MessageStatus{Status: status},
			MessageInfo:       info,
		}
	}

	a.storeMessage(mkProto("canon-bf-1", "wire-bf", "backfill text", gmproto.MessageStatusType_OUTGOING_SENDING, 1000))
	a.storeMessage(mkProto("canon-bf-1", "", "", gmproto.MessageStatusType_OUTGOING_COMPLETE, 1100))
	if k, err := a.Store.GetOutgoingSendKey("k_bf"); err != nil || k.DeliveryStatus != db.OutgoingSendDeliveryDelivered {
		t.Fatalf("after backfill contentless OUTGOING_COMPLETE: (%+v, %v), want delivered", k, err)
	}
	if m, err := a.Store.GetMessageByID("canon-bf-1"); err != nil || m == nil || m.Body != "backfill text" || m.Status != "OUTGOING_COMPLETE" {
		t.Fatalf("canon-bf-1 after backfill update = (%+v, %v)", m, err)
	}

	// Contentless OUTGOING_FAILED_GENERIC through backfill reconciles delivery_status='failed',
	// preserves message body, and makes the key eligible for reclaim.
	if _, _, err := a.Store.ClaimOutgoingSendKey("k_bf_fail", "c-bf"); err != nil {
		t.Fatal(err)
	}
	localBFFail, err := a.Store.ReserveGoogleTmpAliasForSendKey("wire-bf-fail", "k_bf_fail", "k_bf_fail", "c-bf")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Store.CompleteOutgoingSendKeyForWire("k_bf_fail", "wire-bf-fail", localBFFail, db.OutgoingSendStatusSent); err != nil {
		t.Fatal(err)
	}
	a.storeMessage(mkProto("canon-bf-fail", "wire-bf-fail", "backfill fail text", gmproto.MessageStatusType_OUTGOING_SENDING, 1200))
	a.storeMessage(mkProto("canon-bf-fail", "", "", gmproto.MessageStatusType_OUTGOING_FAILED_GENERIC, 1300))
	kBFFail, err := a.Store.GetOutgoingSendKey("k_bf_fail")
	if err != nil || kBFFail.DeliveryStatus != db.OutgoingSendDeliveryFailed {
		t.Fatalf("after backfill contentless OUTGOING_FAILED_GENERIC: (%+v, %v), want failed", kBFFail, err)
	}
	if m, err := a.Store.GetMessageByID("canon-bf-fail"); err != nil || m == nil || m.Body != "backfill fail text" || m.Status != "OUTGOING_FAILED_GENERIC" {
		t.Fatalf("canon-bf-fail after backfill update = (%+v, %v)", m, err)
	}
	if ok, err := a.Store.ReclaimOutgoingSendKey("k_bf_fail", kBFFail.UpdatedAtMS); err != nil || !ok {
		t.Fatalf("reclaim after backfill contentless FAILED = (%v, %v), want true", ok, err)
	}

	a.storeMessage(mkProto("canon-bf-unrelated-stub", "", "", gmproto.MessageStatusType_OUTGOING_DELIVERED, 2000))
	if m, err := a.Store.GetMessageByID("canon-bf-unrelated-stub"); err != nil || m != nil {
		t.Fatalf("unrelated backfill empty stub should be skipped, got (%+v, %v)", m, err)
	}
}

func TestSendWhatsAppInitFailureMarksNotDispatchedAndNilStoreKeyedGoogleRejected(t *testing.T) {
	// Point WhatsAppSessionPath at an existing regular file so whatsapplive.New fails in ensureWhatsApp().
	tmpFile := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(tmpFile, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	a := &App{
		WhatsAppSessionPath: tmpFile,
		Logger:              zerolog.Nop(),
	}
	if _, err := a.SendWhatsAppTextWithID("whatsapp:15551234567@s.whatsapp.net", "hi", "", "REQ1"); !errors.Is(err, whatsapplive.ErrSendNotDispatched) {
		t.Fatalf("SendWhatsAppTextWithID init error = %v, want ErrSendNotDispatched", err)
	}
	if _, err := a.SendWhatsAppMediaContextWithID(context.Background(), "whatsapp:15551234567@s.whatsapp.net", []byte("img"), "a.png", "image/png", "", "", "REQ2"); !errors.Is(err, whatsapplive.ErrSendNotDispatched) {
		t.Fatalf("SendWhatsAppMediaContextWithID init error = %v, want ErrSendNotDispatched", err)
	}

	_, _, err := DispatchGoogleForSendKey(nil, zerolog.Nop(), "c1", "k1", "k1", func(string) (*gmproto.SendMessageResponse, error) {
		t.Fatal("send callback should not be called when store is nil for keyed send")
		return nil, nil
	})
	if !IsGooglePreDispatchError(err) {
		t.Fatalf("DispatchGoogleForSendKey(nil, keyed) error = %v, want ErrGooglePreDispatch", err)
	}
}
