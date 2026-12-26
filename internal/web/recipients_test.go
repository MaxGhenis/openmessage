package web

import (
	"bytes"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/messaging"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
	"github.com/maxghenis/openmessage/internal/v2read"
	"github.com/maxghenis/openmessage/internal/v2wire"
)

// reactingRegistry is the harness registry on an account that can also react.
type reactingRegistry struct{ *a3Registry }

func (r reactingRegistry) Capabilities(accountID string) bridge.CapabilitySet {
	capabilities := r.a3Registry.Capabilities(accountID)
	capabilities.Reactions = true
	return capabilities
}

// Every route that stores something for a chat takes the value a client read
// with the chat, and answers 409 recipients_changed once that is out of date.
func TestV1SubmissionsRefuseAnOutOfDateRecipientsValue(t *testing.T) {
	h := newA3Harness(t, true)
	h.handler = APIHandlerWithOptions(h.legacy, nil, zerolog.Nop(), nil, APIOptions{
		V2Primary: true, Reads: v2read.New(h.v2),
		V2: &V2Options{Service: h.service, V2Store: h.v2, Registry: reactingRegistry{h.registry}},
	})
	chat, err := v2wire.EnsureConversation(h.v2, v2wire.ConversationSeed{
		Platform: "sms", RemoteConversationID: "1",
		Participants: []v2wire.ParticipantSeed{{Raw: "+12025550100", IsSelf: true}, {Raw: "+12025550101", Name: "Nathan"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	messages, err := sqlite.NewMessageRepository(h.v2, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	if err := messages.ImportMessage(t.Context(), sqlite.MessageProjection{Message: sqlite.Message{
		MessageID: "message", ConversationID: chat.ConversationID, AccountID: chat.AccountID, RemoteMessageID: "remote-message",
		Direction: sqlite.MessageDirectionIncoming, Body: "hello", State: sqlite.MessageStateActive, OccurredAtMS: 1_900_000_000_000,
	}}); err != nil {
		t.Fatal(err)
	}

	recipients := func(path string) string {
		t.Helper()
		response := h.request(t, http.MethodGet, path, "", nil)
		assertA3Status(t, response, http.StatusOK)
		var rows []struct {
			ConversationID string
			Recipients     string `json:"recipients"`
		}
		if err := json.Unmarshal(response.body, &rows); err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		if len(rows) != 1 || rows[0].ConversationID != chat.ConversationID {
			t.Fatalf("GET %s = %s, want the one chat", path, response.body)
		}
		return rows[0].Recipients
	}
	shown := recipients("/api/conversations")
	if found := recipients("/api/search?q=Nathan"); shown == "" || found != shown {
		t.Fatalf("recipients = %q in the list and %q in the search, want the same value", shown, found)
	}
	single := h.request(t, http.MethodGet, "/api/conversations/"+chat.ConversationID, "", nil)
	assertA3Status(t, single, http.StatusOK)
	var one struct {
		ConversationID string
		Recipients     string `json:"recipients"`
	}
	if err := json.Unmarshal(single.body, &one); err != nil || one.ConversationID != chat.ConversationID || one.Recipients != shown {
		t.Fatalf("the single chat = %s, %v; want recipients %q", single.body, err, shown)
	}
	assertA3Status(t, h.request(t, http.MethodGet, "/api/conversations/missing", "", nil), http.StatusNotFound)

	postJSON := func(path, key string) a3HTTPResponse {
		return h.request(t, http.MethodPost, path, "application/json", fmt.Appendf(nil,
			`{"conversation_id":%q,"message_id":"message","emoji":"👍","body":"hi","idempotency_key":%q,"expected_recipients":%q}`,
			chat.ConversationID, key, shown))
	}
	postMedia := func(key string) a3HTTPResponse {
		t.Helper()
		var body bytes.Buffer
		form := multipart.NewWriter(&body)
		for name, value := range map[string]string{
			"conversation_id": chat.ConversationID, "idempotency_key": key, "expected_recipients": shown,
		} {
			if err := form.WriteField(name, value); err != nil {
				t.Fatal(err)
			}
		}
		file, err := form.CreateFormFile("file", "photo.png")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := file.Write([]byte("\x89PNG\r\n\x1a\nfake")); err != nil {
			t.Fatal(err)
		}
		if err := form.Close(); err != nil {
			t.Fatal(err)
		}
		return h.request(t, http.MethodPost, "/api/v1/outbox/media", form.FormDataContentType(), body.Bytes())
	}
	const textPath = "/api/v1/outbox/messages"
	assertA3Status(t, postJSON(textPath, "before"), http.StatusOK)

	chat.Kind = sqlite.ConversationKindGroup
	if err := h.v2.UpsertConversation(chat); err != nil {
		t.Fatal(err)
	}
	for name, response := range map[string]a3HTTPResponse{
		"text":       postJSON(textPath, "text"),
		"media":      postMedia("media"),
		"reaction":   postJSON("/api/v1/outbox/reactions", "reaction"),
		"/api/react": postJSON("/api/react", "react"),
	} {
		if response.status != http.StatusConflict || string(bytes.TrimSpace(response.body)) != `{"error":"recipients_changed"}` {
			t.Errorf("%s with the private chat's value = %d %s, want 409 recipients_changed", name, response.status, response.body)
		}
	}
	if files := a3BlobFiles(t, h.blobRoot); len(files) != 0 {
		t.Errorf("a refused file was stored: %v", files)
	}
	assertA3Status(t, postJSON(textPath, "before"), http.StatusOK)
	pending, err := h.service.ListPending(t.Context(), messaging.ListPendingQuery{Limit: 10})
	if err != nil || len(pending) != 1 {
		t.Errorf("pending = %+v, %v; want only the text sent before the change", pending, err)
	}
}
