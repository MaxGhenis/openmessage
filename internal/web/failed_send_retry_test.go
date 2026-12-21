package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"mime/multipart"
	"net/http"
	"testing"

	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/signallive"
	"github.com/maxghenis/openmessage/internal/whatsapplive"
)

type signalNotDispatchedError struct{ error }

func (e signalNotDispatchedError) Unwrap() error            { return e.error }
func (e signalNotDispatchedError) SignalSendNotDispatched() {}

// A retry sends a failed WhatsApp or Signal message only if nothing went out. If
// it may have gone out, the person is asked, and each yes covers one send.
func TestFailedSendIsRetriedOnlyIfNothingWentOut(t *testing.T) {
	const whatsApp, signal = "whatsapp:15551234567@s.whatsapp.net", "signal:+15551234567"
	for _, tc := range []struct {
		name, conversationID string
		err                  error
		nothingWentOut       bool
	}{
		{"WhatsApp not connected", whatsApp, fmt.Errorf("not connected: %w", whatsapplive.ErrSendNotDispatched), true},
		{"WhatsApp timeout", whatsApp, fmt.Errorf("send WhatsApp message: %w", context.DeadlineExceeded), false},
		{"Signal not paired", signal, errors.New("signal is not paired"), true},
		{"Signal daemon stopped", signal, signalNotDispatchedError{signallive.NewCommandError("send Signal message: daemon not running")}, true},
		{"Signal timeout", signal, signallive.NewCommandError("send Signal message: timed out"), false},
	} {
		for _, path := range []string{"/api/send", "/api/send-media"} {
			t.Run(tc.name+path, func(t *testing.T) {
				sends := 0
				sendErr := tc.err
				record := func() (*db.Message, error) {
					sends++
					if sendErr != nil {
						return nil, sendErr
					}
					return &db.Message{MessageID: "sent", ConversationID: tc.conversationID, IsFromMe: true, TimestampMS: 1234, Status: "sent"}, nil
				}
				text := func(conversationID, body, replyToID string) (*db.Message, error) { return record() }
				media := func(conversationID string, data []byte, filename, mime, caption, replyToID string) (*db.Message, error) {
					return record()
				}
				ts := newTestServerWithOptions(t, APIOptions{
					SendWhatsAppText: text, SendWhatsAppMedia: media, SendSignalText: text, SendSignalMedia: media,
				})
				// send posts the message and returns the answer's interrupted_at.
				send := func(step string, sendAgain int64, wantCode, wantSends int) int64 {
					t.Helper()
					var body bytes.Buffer
					contentType := "application/json"
					if path == "/api/send" {
						_ = json.NewEncoder(&body).Encode(map[string]any{
							"conversation_id": tc.conversationID, "message": "hello", "idempotency_key": "tmp_one", "send_again": sendAgain,
						})
					} else {
						form := multipart.NewWriter(&body)
						_ = form.WriteField("conversation_id", tc.conversationID)
						_ = form.WriteField("idempotency_key", "tmp_one")
						if sendAgain != 0 {
							_ = form.WriteField("send_again", fmt.Sprint(sendAgain))
						}
						part, _ := form.CreateFormFile("file", "menu.pdf")
						_, _ = part.Write([]byte("%PDF"))
						_ = form.Close()
						contentType = form.FormDataContentType()
					}
					resp, err := http.Post(ts.server.URL+path, contentType, &body)
					if err != nil {
						t.Fatal(err)
					}
					defer resp.Body.Close()
					var answer struct {
						InterruptedAt int64 `json:"interrupted_at"`
					}
					if err := json.NewDecoder(resp.Body).Decode(&answer); err != nil {
						t.Fatalf("%s: %v", step, err)
					}
					if resp.StatusCode != wantCode || sends != wantSends || (answer.InterruptedAt != 0) != (wantCode == http.StatusConflict) {
						t.Fatalf("%s = %d %+v after %d sends, want %d after %d", step, resp.StatusCode, answer, sends, wantCode, wantSends)
					}
					return answer.InterruptedAt
				}

				send("a send that fails", 0, http.StatusBadGateway, 1)
				if tc.nothingWentOut {
					sendErr = nil
					send("a retry", 0, http.StatusOK, 2)
					send("another retry", 0, http.StatusOK, 2)
					return
				}
				first := send("a retry", 0, http.StatusConflict, 1)
				send("asking about another send", first+1, http.StatusConflict, 1)
				send("asking to send it again, which fails too", first, http.StatusBadGateway, 2)
				sendErr = nil
				send("asking about the first send again", first, http.StatusConflict, 2)
				second := send("a retry of the second send", 0, http.StatusConflict, 2)
				send("asking to send it again", second, http.StatusOK, 3)
				send("asking once it's sent", second, http.StatusOK, 3)
			})
		}
	}
}

func TestWhatsAppFailedSendPreservesTransportMessageID(t *testing.T) {
	const whatsApp = "whatsapp:15551234567@s.whatsapp.net"
	for _, path := range []string{"/api/send", "/api/send-media"} {
		t.Run(path, func(t *testing.T) {
			const rawID = "WA_HTTP_ERR_1"
			dispatchedErr := whatsapplive.MarkSendDispatched(rawID, fmt.Errorf("send timed out"))
			ts := newTestServerWithOptions(t, APIOptions{
				SendWhatsAppText: func(string, string, string) (*db.Message, error) {
					return nil, dispatchedErr
				},
				SendWhatsAppMedia: func(string, []byte, string, string, string, string) (*db.Message, error) {
					return nil, dispatchedErr
				},
			})

			key := "tmp_wa_http_" + rawID
			var body bytes.Buffer
			contentType := "application/json"
			if path == "/api/send" {
				_ = json.NewEncoder(&body).Encode(map[string]any{
					"conversation_id": whatsApp,
					"message":         "hello",
					"idempotency_key": key,
				})
			} else {
				writer := multipart.NewWriter(&body)
				_ = writer.WriteField("conversation_id", whatsApp)
				_ = writer.WriteField("idempotency_key", key)
				part, _ := writer.CreateFormFile("file", "photo.png")
				_, _ = part.Write([]byte("png"))
				_ = writer.Close()
				contentType = writer.FormDataContentType()
			}
			resp, err := http.Post(ts.server.URL+path, contentType, &body)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusBadGateway {
				t.Fatalf("status = %d, want 502", resp.StatusCode)
			}
			got, err := ts.store.GetOutgoingSendKey(key)
			if err != nil || got == nil || got.MessageID != "whatsapp:"+rawID || got.Status != db.OutgoingSendStatusFailed {
				t.Fatalf("GetOutgoingSendKey(%q) = (%+v, %v), want whatsapp:%s / failed", key, got, err, rawID)
			}
		})
	}
}
