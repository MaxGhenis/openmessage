package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
	"github.com/maxghenis/openmessage/internal/v2read"
)

func TestLegacyEditEndpointAndStatusCapabilities(t *testing.T) {
	store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer store.Close()

	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: "whatsapp:15551234567@s.whatsapp.net",
		Name:           "Alice",
		SourcePlatform: "whatsapp",
		LastMessageTS:  1000,
	}); err != nil {
		t.Fatalf("seed conversation: %v", err)
	}
	if err := store.UpsertMessage(&db.Message{
		MessageID:      "whatsapp:m1",
		ConversationID: "whatsapp:15551234567@s.whatsapp.net",
		Body:           "before",
		TimestampMS:    time.Now().UnixMilli(),
		Status:         "sent",
		IsFromMe:       true,
		SourcePlatform: "whatsapp",
		SourceID:       "m1",
	}); err != nil {
		t.Fatalf("seed whatsapp msg: %v", err)
	}
	if err := store.UpsertMessage(&db.Message{
		MessageID:      "sms-1",
		ConversationID: "conv-sms",
		Body:           "sms before",
		TimestampMS:    time.Now().UnixMilli(),
		Status:         "sent",
		IsFromMe:       true,
		SourcePlatform: "sms",
	}); err != nil {
		t.Fatalf("seed sms msg: %v", err)
	}

	handler := APIHandlerWithOptions(store, nil, zerolog.Nop(), nil, APIOptions{
		EditWhatsAppMessage: func(conversationID, messageID, body string) (*db.Message, error) {
			if err := store.EditMessage(messageID, body); err != nil {
				return nil, err
			}
			return store.GetMessageByID(messageID)
		},
	})

	statusRec := httptest.NewRecorder()
	handler.ServeHTTP(statusRec, httptest.NewRequest(http.MethodGet, "http://127.0.0.1/api/status", nil))
	if statusRec.Code != http.StatusOK {
		t.Fatalf("GET /api/status = %d", statusRec.Code)
	}
	var statusPayload map[string]any
	if err := json.Unmarshal(statusRec.Body.Bytes(), &statusPayload); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	caps := statusPayload["capabilities"].(map[string]any)
	if caps["google"].(map[string]any)["edit_message"] != false {
		t.Fatalf("google edit_message = %v, want false", caps["google"])
	}
	if caps["whatsapp"].(map[string]any)["edit_message"] != true {
		t.Fatalf("whatsapp edit_message = %v, want true", caps["whatsapp"])
	}
	if caps["signal"].(map[string]any)["edit_message"] != false {
		t.Fatalf("signal edit_message = %v, want false when unwired", caps["signal"])
	}

	code, body := postJSONTo(t, handler, "/api/edit", `{"conversation_id":"whatsapp:15551234567@s.whatsapp.net","message_id":"whatsapp:m1","body":"after"}`)
	if code != http.StatusOK || body["success"] != true {
		t.Fatalf("POST /api/edit whatsapp = %d %v, want 200 success", code, body)
	}
	updated, err := store.GetMessageByID("whatsapp:m1")
	if err != nil || updated.Body != "after" || !updated.Edited {
		t.Fatalf("updated message = %+v, err=%v", updated, err)
	}

	// Unsupported SMS / Google Messages edit must fail with 501.
	smsCode, _ := postJSONTo(t, handler, "/api/edit", `{"conversation_id":"conv-sms","message_id":"sms-1","body":"after"}`)
	if smsCode != http.StatusNotImplemented {
		t.Fatalf("POST /api/edit sms = %d, want 501", smsCode)
	}
}

type v2EditHarnessAdapter struct {
	accountID string
	platform  bridge.Platform
	canEdit   bool
	edited    []bridge.EditRequest
}

func (a *v2EditHarnessAdapter) AccountID() string         { return a.accountID }
func (a *v2EditHarnessAdapter) Platform() bridge.Platform { return a.platform }
func (a *v2EditHarnessAdapter) Start(context.Context, bridge.StartRequest, bridge.ConnectionSink) (bridge.Run, error) {
	return nil, nil
}
func (a *v2EditHarnessAdapter) DeclaredCapabilities() bridge.CapabilitySet {
	return bridge.CapabilitySet{TextSend: true, EditMessage: a.canEdit}
}

type v2EditableHarnessAdapter struct {
	*v2EditHarnessAdapter
}

func (a *v2EditableHarnessAdapter) EditMessage(_ context.Context, req bridge.EditRequest) (bridge.SendResult, error) {
	a.edited = append(a.edited, req)
	return bridge.SendResult{RemoteMessageID: req.Target.RemoteID, AcceptedAt: time.Now()}, nil
}

func TestV2PrimaryEditEndpointUpdatesV2StoreAndCapabilities(t *testing.T) {
	v2Store, err := sqlite.Open(filepath.Join(t.TempDir(), "v2.sqlite3"))
	if err != nil {
		t.Fatalf("sqlite.Open(): %v", err)
	}
	defer v2Store.Close()
	legacy, err := db.New(filepath.Join(t.TempDir(), "legacy.db"))
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer legacy.Close()

	nowMS := time.Now().UnixMilli()
	for _, acct := range []sqlite.Account{
		{AccountID: "wa-1", BridgeKey: "whatsmeow", DisplayName: "WhatsApp", Mode: sqlite.AccountModeLive, Enabled: true, ConfigJSON: "{}", CreatedAtMS: nowMS, UpdatedAtMS: nowMS},
		{AccountID: "gm-1", BridgeKey: "google_messages", DisplayName: "Google", Mode: sqlite.AccountModeLive, Enabled: true, ConfigJSON: "{}", CreatedAtMS: nowMS, UpdatedAtMS: nowMS},
	} {
		if err := v2Store.UpsertAccount(acct); err != nil {
			t.Fatalf("UpsertAccount(%q): %v", acct.AccountID, err)
		}
	}
	for _, conv := range []sqlite.Conversation{
		{ConversationID: "conv-wa", AccountID: "wa-1", RemoteConversationID: "whatsapp:15550001@s.whatsapp.net", Kind: sqlite.ConversationKindDirect, Title: "Alice", NotificationMode: sqlite.NotificationModeAll, MetadataJSON: "{}", CreatedAtMS: nowMS, UpdatedAtMS: nowMS},
		{ConversationID: "conv-gm", AccountID: "gm-1", RemoteConversationID: "123", Kind: sqlite.ConversationKindDirect, Title: "Bob", NotificationMode: sqlite.NotificationModeAll, MetadataJSON: "{}", CreatedAtMS: nowMS, UpdatedAtMS: nowMS},
	} {
		if err := v2Store.UpsertConversation(conv); err != nil {
			t.Fatalf("UpsertConversation(%q): %v", conv.ConversationID, err)
		}
	}
	repo, err := sqlite.NewMessageRepository(v2Store, time.Now)
	if err != nil {
		t.Fatalf("NewMessageRepository(): %v", err)
	}
	for _, m := range []sqlite.Message{
		{MessageID: "m-wa", ConversationID: "conv-wa", AccountID: "wa-1", RemoteMessageID: "remote-wa-1", Direction: sqlite.MessageDirectionOutgoing, Body: "v2 before", State: sqlite.MessageStateActive, OccurredAtMS: nowMS},
		{MessageID: "m-gm", ConversationID: "conv-gm", AccountID: "gm-1", RemoteMessageID: "remote-gm-1", Direction: sqlite.MessageDirectionOutgoing, Body: "gm before", State: sqlite.MessageStateActive, OccurredAtMS: nowMS},
	} {
		if err := repo.ImportMessage(context.Background(), sqlite.MessageProjection{Message: m}); err != nil {
			t.Fatalf("ImportMessage(%q): %v", m.MessageID, err)
		}
	}

	waAdapter := &v2EditableHarnessAdapter{&v2EditHarnessAdapter{accountID: "wa-1", platform: bridge.PlatformWhatsApp, canEdit: true}}
	gmAdapter := &v2EditHarnessAdapter{accountID: "gm-1", platform: bridge.PlatformGoogle, canEdit: false}
	registry := bridge.NewRegistry()
	if err := registry.Register(waAdapter); err != nil {
		t.Fatalf("Register(wa): %v", err)
	}
	if err := registry.Register(gmAdapter); err != nil {
		t.Fatalf("Register(gm): %v", err)
	}

	handler := APIHandlerWithOptions(legacy, nil, zerolog.Nop(), nil, APIOptions{
		Reads:     v2read.New(v2Store),
		V2Primary: true,
		V2: &V2Options{
			V2Store:  v2Store,
			Registry: registry,
		},
	})

	statusRec := httptest.NewRecorder()
	handler.ServeHTTP(statusRec, httptest.NewRequest(http.MethodGet, "http://127.0.0.1/api/status", nil))
	var statusPayload map[string]any
	if err := json.Unmarshal(statusRec.Body.Bytes(), &statusPayload); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	caps := statusPayload["capabilities"].(map[string]any)
	if caps["whatsapp"].(map[string]any)["edit_message"] != true {
		t.Fatalf("v2 whatsapp edit_message = %v, want true", caps["whatsapp"])
	}
	if caps["google"].(map[string]any)["edit_message"] != false {
		t.Fatalf("v2 google edit_message = %v, want false", caps["google"])
	}

	code, body := postJSONTo(t, handler, "/api/edit", `{"conversation_id":"conv-wa","message_id":"m-wa","body":"v2 after"}`)
	if code != http.StatusOK || body["success"] != true || body["edited"] != true {
		t.Fatalf("POST /api/edit v2 whatsapp = %d %v, want 200", code, body)
	}
	if len(waAdapter.edited) != 1 || waAdapter.edited[0].Body != "v2 after" {
		t.Fatalf("waAdapter.edited = %+v", waAdapter.edited)
	}

	// v2read must surface Edited=true for the updated message.
	msgs, err := v2read.New(v2Store).GetMessagesByConversation("conv-wa", 10)
	if err != nil || len(msgs) != 1 || msgs[0].Body != "v2 after" || !msgs[0].Edited {
		t.Fatalf("v2read messages = %+v, err=%v", msgs, err)
	}

	gmCode, _ := postJSONTo(t, handler, "/api/edit", `{"conversation_id":"conv-gm","message_id":"m-gm","body":"nope"}`)
	if gmCode != http.StatusNotImplemented {
		t.Fatalf("POST /api/edit v2 google = %d, want 501", gmCode)
	}

	// Regression: V2Primary must ignore legacy edit callbacks and require an enabled live v2 account in /api/status.
	v2NoSignalHandler := APIHandlerWithOptions(legacy, nil, zerolog.Nop(), nil, APIOptions{
		Reads:               v2read.New(v2Store),
		V2Primary:           true,
		EditWhatsAppMessage: func(string, string, string) (*db.Message, error) { return nil, nil },
		EditSignalMessage:   func(string, string, string) (*db.Message, error) { return nil, nil },
		V2: &V2Options{
			V2Store:  v2Store,
			Registry: registry,
		},
	})
	rec2 := httptest.NewRecorder()
	v2NoSignalHandler.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "http://127.0.0.1/api/status", nil))
	var payload2 map[string]any
	if err := json.Unmarshal(rec2.Body.Bytes(), &payload2); err != nil {
		t.Fatalf("decode status2: %v", err)
	}
	caps2 := payload2["capabilities"].(map[string]any)
	if caps2["signal"].(map[string]any)["edit_message"] != false {
		t.Fatalf("v2 signal edit_message = %v with legacy fallback set, want false when no v2 signal account is active", caps2["signal"])
	}
	// Disabling wa-1 must turn whatsapp edit_message false in V2Primary even with legacy callback set.
	if err := v2Store.UpsertAccount(sqlite.Account{
		AccountID: "wa-1", BridgeKey: "whatsmeow", DisplayName: "WhatsApp", Mode: sqlite.AccountModeLive, Enabled: false, ConfigJSON: "{}", CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
	}); err != nil {
		t.Fatalf("disable wa-1: %v", err)
	}
	rec3 := httptest.NewRecorder()
	v2NoSignalHandler.ServeHTTP(rec3, httptest.NewRequest(http.MethodGet, "http://127.0.0.1/api/status", nil))
	var payload3 map[string]any
	if err := json.Unmarshal(rec3.Body.Bytes(), &payload3); err != nil {
		t.Fatalf("decode status3: %v", err)
	}
	caps3 := payload3["capabilities"].(map[string]any)
	if caps3["whatsapp"].(map[string]any)["edit_message"] != false {
		t.Fatalf("disabled v2 whatsapp edit_message = %v, want false", caps3["whatsapp"])
	}
}
