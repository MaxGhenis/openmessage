package web

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/rs/zerolog"

	"github.com/maxghenis/openmessage/internal/db"
)

// A send that was in progress when the daemon died may already have gone out.
// A plain retry must never send it again. The person can choose to, and each
// choice covers one send.
func TestInterruptedSendIsResentOnlyWhenAsked(t *testing.T) {
	oldClient := gifHTTPClient
	gifHTTPClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"image/gif"}},
			Body:       io.NopCloser(strings.NewReader("GIF89a\x01\x00\x01\x00")),
			Request:    r,
		}, nil
	})}
	t.Cleanup(func() { gifHTTPClient = oldClient })

	const whatsApp, signal = "whatsapp:15551234567@s.whatsapp.net", "signal:+15551234567"
	asJSON := func(fields map[string]any) (string, io.Reader) {
		body, _ := json.Marshal(fields)
		return "application/json", bytes.NewReader(body)
	}
	asForm := func(fields map[string]any) (string, io.Reader) {
		var body bytes.Buffer
		form := multipart.NewWriter(&body)
		for name, value := range fields {
			_ = form.WriteField(name, fmt.Sprint(value))
		}
		part, _ := form.CreateFormFile("file", "menu.pdf")
		_, _ = part.Write([]byte("%PDF"))
		_ = form.Close()
		return form.FormDataContentType(), &body
	}

	for _, tc := range []struct {
		name, path, conversationID string
		fields                     map[string]any
		encode                     func(map[string]any) (string, io.Reader)
	}{
		{"text", "/api/send", signal, map[string]any{"message": "hello"}, asJSON},
		{"gif", "/api/send-gif", whatsApp, map[string]any{"url": "https://media.klipy.com/fake/again.gif"}, asJSON},
		{"media", "/api/send-media", whatsApp, nil, asForm},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, err := db.New(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { store.Close() })
			if err := store.UpsertConversation(&db.Conversation{ConversationID: tc.conversationID, Name: "Jordan Rivera"}); err != nil {
				t.Fatal(err)
			}

			key, sends := "tmp_live", 0
			duringSend := func() {}
			record := func() (*db.Message, error) {
				sends++
				id := fmt.Sprintf("sent-%d", sends)
				duringSend()
				return &db.Message{MessageID: id, ConversationID: tc.conversationID, IsFromMe: true, TimestampMS: 1234, Status: "sent"}, nil
			}
			text := func(conversationID, body, replyToID string) (*db.Message, error) { return record() }
			media := func(conversationID string, data []byte, filename, mime, caption, replyToID string) (*db.Message, error) {
				return record()
			}
			var server *httptest.Server
			// restart serves the same database as a new daemon would.
			restart := func() {
				server = httptest.NewServer(APIHandlerWithOptions(store, nil, zerolog.Nop(), nil, APIOptions{
					SendWhatsAppText: text, SendWhatsAppMedia: media, SendSignalText: text, SendSignalMedia: media,
				}))
				t.Cleanup(server.Close)
			}
			// send posts the message and returns the answer's interrupted_at.
			send := func(step string, sendAgain int64, wantStatus string, wantSends int) int64 {
				t.Helper()
				fields := map[string]any{"conversation_id": tc.conversationID, "idempotency_key": key}
				for name, value := range tc.fields {
					fields[name] = value
				}
				if sendAgain != 0 {
					fields["send_again"] = sendAgain
				}
				contentType, body := tc.encode(fields)
				resp, err := http.Post(server.URL+tc.path, contentType, body)
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				var answer struct {
					Status        string `json:"status"`
					Error         string `json:"error"`
					InterruptedAt int64  `json:"interrupted_at"`
				}
				if err := json.NewDecoder(resp.Body).Decode(&answer); err != nil {
					t.Fatalf("%s: %v", step, err)
				}
				wantCode := map[string]int{"SUCCESS": 200, "SENDING": 409, "INTERRUPTED": 409}[wantStatus]
				if answer.Status != wantStatus || resp.StatusCode != wantCode || sends != wantSends {
					t.Fatalf("%s = %d %+v after %d sends, want %d %s after %d", step, resp.StatusCode, answer, sends, wantCode, wantStatus, wantSends)
				}
				if interrupted := wantStatus == "INTERRUPTED"; (answer.InterruptedAt != 0) != interrupted || strings.Contains(answer.Error, "may already have been sent") != interrupted {
					t.Fatalf("%s: wrong warning: %+v", step, answer)
				}
				return answer.InterruptedAt
			}

			restart()
			duringSend = func() {
				duringSend = func() {}
				claim, err := store.GetOutgoingSendKey(key)
				if err != nil {
					t.Error(err)
					return
				}
				send("a retry during the send", 0, "SENDING", 1)
				send("asking during the send", claim.UpdatedAtMS, "SENDING", 1)
			}
			send("a send", 0, "SUCCESS", 1)

			// This claim belongs to a daemon that died.
			key, sends = "tmp_one", 0
			if claimed, _, err := store.ClaimOutgoingSendKey(key, tc.conversationID); err != nil || !claimed {
				t.Fatalf("claim: %v %v", claimed, err)
			}
			first := send("a retry after a crash", 0, "INTERRUPTED", 0)
			send("another retry", 0, "INTERRUPTED", 0)
			send("asking about an earlier send", first-1, "INTERRUPTED", 0)
			send("asking about a later send", first+1, "INTERRUPTED", 0)

			duringSend = func() {
				duringSend = func() {}
				send("a second tab asking too", first, "SENDING", 1)
				restart()
				second := send("a second tab after a second crash", first, "INTERRUPTED", 1)
				send("asking again", second, "SUCCESS", 2)
			}
			send("asking to send it again", first, "SUCCESS", 2)
			send("asking once it's sent", first, "SUCCESS", 2)
		})
	}
}
