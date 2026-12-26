package web

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"
	"google.golang.org/protobuf/proto"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/client"
	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
	"github.com/maxghenis/openmessage/internal/v2read"
)

// A page finds its own send in the conversation by the key it sent it with. On
// v2 the message carries the key once WhatsApp or Signal has accepted the send,
// and on Google once it is confirmed with an exact remote ID (not a provisional
// request ID).
func TestV2ConversationMessagesCarrySendKeys(t *testing.T) {
	const conversationID = "v2-conversation"
	for _, tc := range []struct {
		name                 string
		platform             bridge.Platform
		accountID, bridgeKey string
		returnRequestID      bool
		wantKey              any
	}{
		{"google", bridge.PlatformGoogle, "google-primary", "google_messages", false, "client-key"},
		{"google-provisional", bridge.PlatformGoogle, "google-primary", "google_messages", true, nil},
		{"whatsapp", bridge.PlatformWhatsApp, "whatsapp-primary", "whatsmeow", false, "client-key"},
		{"signal", bridge.PlatformSignal, "signal-primary", "signal_cli", false, "client-key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newA3Harness(t, true)
			h.registry.accountID, h.registry.platform = tc.accountID, tc.platform
			h.sender.returnRequestID = tc.returnRequestID
			h.handler = APIHandlerWithOptions(h.legacy, nil, zerolog.Nop(), nil, APIOptions{
				Reads:     v2read.New(h.v2),
				V2Primary: true,
				V2:        &V2Options{Service: h.service, V2Store: h.v2, Registry: h.registry},
			})
			nowMS := time.Now().UnixMilli()
			if err := h.v2.UpsertAccount(sqlite.Account{
				AccountID: tc.accountID, BridgeKey: tc.bridgeKey, DisplayName: "Account",
				Mode: sqlite.AccountModeLive, Enabled: true, ConfigJSON: "{}",
				CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
			}); err != nil {
				t.Fatal(err)
			}
			if err := h.v2.UpsertConversation(sqlite.Conversation{
				ConversationID: conversationID, AccountID: tc.accountID, RemoteConversationID: "remote-conversation",
				Kind: sqlite.ConversationKindDirect, Title: "Friend",
				NotificationMode: sqlite.NotificationModeAll, MetadataJSON: "{}",
				CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
			}); err != nil {
				t.Fatal(err)
			}
			message := func() map[string]any {
				t.Helper()
				response := h.request(t, http.MethodGet, "/api/conversations/"+conversationID+"/messages", "", nil)
				assertA3Status(t, response, http.StatusOK)
				messages := decodeA3JSON[[]map[string]any](t, response.body)
				if len(messages) != 1 {
					t.Fatalf("got %d messages, want 1: %s", len(messages), response.body)
				}
				return messages[0]
			}

			assertA3Status(t, h.postTextToConversation(t, conversationID, "client-key", "hello"), http.StatusOK)
			if got := message(); got["idempotency_key"] != nil {
				t.Fatalf("queued message has key %v, want none", got["idempotency_key"])
			}
			if processed, err := h.service.DispatchDue(context.Background(), 1); err != nil || processed != 1 {
				t.Fatalf("DispatchDue() = %d, %v; want 1, nil", processed, err)
			}
			got := message()
			if got["Status"] != db.OutgoingSendStatusSent {
				t.Fatalf("dispatched message has status %v, want %q", got["Status"], db.OutgoingSendStatusSent)
			}
			if got["idempotency_key"] != tc.wantKey {
				t.Fatalf("sent message has key %v, want %v", got["idempotency_key"], tc.wantKey)
			}
		})
	}
}

// Every Google send route answers with the ID its message has in the
// conversation, here the phone's own, since the echo came before the answer.
func TestGoogleSendResponsesIncludeMessageID(t *testing.T) {
	store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	const convID = "conv-google-message-id"
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: convID, Name: "Friend", SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertDraft(&db.Draft{
		DraftID: "draft-1", ConversationID: convID, Body: "from a draft", CreatedAt: time.Now().UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}

	var echo db.Message
	gmCli, sent := newMockGoogleWebClientWithHook(t, convID, func(req *gmproto.SendMessageRequest) gmproto.SendMessageResponse_Status {
		message := echo
		message.MessageID = "phone-" + req.GetTmpID()
		message.ConversationID = convID
		message.IsFromMe = true
		message.Status = "OUTGOING_DELIVERED"
		message.TimestampMS = time.Now().UnixMilli()
		message.SourcePlatform = "sms"
		if _, err := store.StoreGoogleMessageAndReconcile(&message, req.GetTmpID(), true); err != nil {
			t.Errorf("store echo: %v", err)
		}
		return gmproto.SendMessageResponse_SUCCESS
	})
	handler := APIHandlerWithOptions(store, &client.Client{GM: gmCli, Logger: zerolog.Nop()}, zerolog.Nop(), nil, APIOptions{})

	var form bytes.Buffer
	writer := multipart.NewWriter(&form)
	_ = writer.WriteField("conversation_id", convID)
	_ = writer.WriteField("idempotency_key", "media-key")
	part, _ := writer.CreateFormFile("file", "menu.pdf")
	_, _ = part.Write([]byte("%PDF"))
	_ = writer.Close()

	for _, tc := range []struct {
		path, contentType, body string
		echo                    db.Message
	}{
		{"/api/send", "application/json", `{"conversation_id":"` + convID + `","message":"hello","idempotency_key":"text-key"}`, db.Message{Body: "hello"}},
		{"/api/send-media", writer.FormDataContentType(), form.String(), db.Message{MediaID: "media-1", MimeType: "application/octet-stream"}},
		{"/api/drafts/send", "application/json", `{"draft_id":"draft-1","body":"from a draft"}`, db.Message{Body: "from a draft"}},
	} {
		echo = tc.echo
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7007"+tc.path, strings.NewReader(tc.body))
		req.Header.Set("Content-Type", tc.contentType)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s status = %d (%s), want 200", tc.path, rec.Code, rec.Body.String())
		}
		var response struct {
			MessageID string `json:"message_id"`
			Success   bool   `json:"success"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
		requests := sent()
		want := "phone-" + requests[len(requests)-1].GetTmpID()
		if !response.Success || response.MessageID != want {
			t.Fatalf("%s response = %s, want success and message_id %q", tc.path, rec.Body.String(), want)
		}
		if stored, err := store.GetMessageByID(response.MessageID); err != nil || stored == nil {
			t.Fatalf("%s: message %q is not in the store (%v)", tc.path, response.MessageID, err)
		}
	}
}

// mockGoogleUpload answers both requests of a Google media upload: the first
// asks where to send the bytes, the second sends them and gets the media's ID.
func mockGoogleUpload(req *http.Request) (*http.Response, error) {
	body, err := proto.Marshal(&gmproto.UploadMediaResponse{Media: &gmproto.UploadedMedia{MediaID: "media-1"}})
	if err != nil {
		return nil, err
	}
	header := http.Header{}
	header.Set("x-goog-upload-chunk-granularity", "1")
	header.Set("x-goog-upload-url", req.URL.String())
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     header,
		Body:       io.NopCloser(bytes.NewReader(body)),
		Request:    req,
	}, nil
}
