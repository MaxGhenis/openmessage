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
	whatsAppOffline := fmt.Errorf("not connected: %w", whatsapplive.ErrSendNotDispatched)
	whatsAppTimeout := fmt.Errorf("send WhatsApp message: %w", context.DeadlineExceeded)
	signalUnpaired := errors.New("signal is not paired")
	signalTimeout := signallive.NewCommandError("send Signal message: timed out")
	for _, tc := range []struct {
		name, conversationID string
		err                  error
		nothingWentOut       bool
		repeatErr            error // a repeat that sends nothing fails with this
	}{
		{"WhatsApp not connected", whatsApp, whatsAppOffline, true, nil},
		{"WhatsApp timeout", whatsApp, whatsAppTimeout, false, nil},
		{"WhatsApp timeout, then not connected", whatsApp, whatsAppTimeout, false, whatsAppOffline},
		{"Signal not paired", signal, signalUnpaired, true, nil},
		{"Signal daemon stopped", signal, signalNotDispatchedError{signallive.NewCommandError("send Signal message: daemon not running")}, true, nil},
		{"Signal timeout", signal, signalTimeout, false, nil},
		{"Signal timeout, then not paired", signal, signalTimeout, false, signalUnpaired},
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
				opts := APIOptions{
					SendWhatsAppText: text, SendWhatsAppMedia: media, SendSignalText: text, SendSignalMedia: media,
				}
				if tc.repeatErr != nil {
					// As in the app, where each WhatsApp try has its own message ID.
					opts.SendWhatsAppTextWithID = func(_, _, _, _ string) (*db.Message, error) { return record() }
					opts.SendWhatsAppMediaContextWithID = func(context.Context, string, []byte, string, string, string, string, string) (*db.Message, error) {
						return record()
					}
				}
				ts := newTestServerWithOptions(t, opts)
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
					// There's no earlier send to give the key back to.
					send("asking to repeat a send the app doesn't know", 1234, http.StatusBadGateway, 2)
					sendErr = nil
					send("a retry", 0, http.StatusOK, 3)
					send("another retry", 0, http.StatusOK, 3)
					return
				}
				first := send("a retry", 0, http.StatusConflict, 1)
				if tc.repeatErr != nil {
					// The first send may have gone out, whatever became of its repeats.
					sendErr = tc.repeatErr
					for tries := 2; tries < 4; tries++ {
						send("asking to send it again, but nothing goes out", first, http.StatusBadGateway, tries)
						if again := send("a retry in another tab", 0, http.StatusConflict, tries); again != first {
							t.Fatalf("a retry in another tab asks about the send at %d, want the first one at %d", again, first)
						}
					}
					sendErr = nil
					send("the first yes, once it can be sent", first, http.StatusOK, 4)
					send("the same yes again", first, http.StatusOK, 4)
					send("a retry once it's sent", 0, http.StatusOK, 4)
					return
				}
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
