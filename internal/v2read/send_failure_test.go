package v2read

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
)

// A message that wasn't sent says why in the app's own words, and names its
// send only when a retry is safe. The stored detail never leaves the store.
func TestV2ReadSaysWhyASendFailed(t *testing.T) {
	const secret = "raw-transport-detail"
	const signedOut = "Not sent. The app was signed out of Signal. Reconnect it, then retry."
	for _, test := range []struct {
		name                       string
		bridgeKey                  string
		class, code, detail        string
		cancel, uncertain, waiting bool
		wantStatus, wantError      string
		wantRetry                  bool
	}{
		{
			name: "signed out", bridgeKey: "signal_cli", class: "reauth_required", code: "send_text",
			wantStatus: db.OutgoingSendStatusFailed, wantError: signedOut, wantRetry: true,
		},
		{
			name: "other people", bridgeKey: "signal_cli", class: "recipient_mismatch", code: "send_text",
			wantStatus: db.OutgoingSendStatusFailed, wantError: bridge.SendRecipientsUnclear,
		},
		{
			// The class allows a retry, but nobody is named in this chat.
			name: "people not known", bridgeKey: "google_messages", class: "reauth_required", code: "send_text",
			wantStatus: db.OutgoingSendStatusFailed, wantError: bridge.SendRecipientsUnclear,
		},
		{
			name: "refused by the send call", bridgeKey: "google_messages", class: "reauth_required", code: "send_text",
			detail:     "send_text: reauth_required: send Google text: ",
			wantStatus: db.OutgoingSendStatusFailed, wantError: "This may have been sent. Check your phone.",
		},
		{
			name: "no known reason", bridgeKey: "signal_cli", class: "unsupported", code: "no_route",
			wantStatus: db.OutgoingSendStatusFailed, wantError: "Not sent.",
		},
		{
			name: "canceled", bridgeKey: "signal_cli", cancel: true,
			wantStatus: db.OutgoingSendStatusFailed, wantError: "Canceled before it was sent.",
		},
		{
			name: "uncertain", bridgeKey: "signal_cli", uncertain: true, class: "reauth_required", code: "send_text",
			wantStatus: db.OutgoingSendStatusSending,
		},
		{name: "waiting", bridgeKey: "signal_cli", waiting: true, wantStatus: db.OutgoingSendStatusSending},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			store, _, source := openSourceTestStore(t)
			seedSourceAccount(t, store, "acct", test.bridgeKey)
			seedSourceConversation(t, store, sqlite.Conversation{
				ConversationID: "conv", AccountID: "acct", RemoteConversationID: "remote-conv",
				Kind: sqlite.ConversationKindDirect, Title: "Thread", NotificationMode: sqlite.NotificationModeAll,
			})
			outbox, err := sqlite.NewOutboxRepository(store, func() time.Time { return time.UnixMilli(sourceTestTimeMS) })
			if err != nil {
				t.Fatalf("NewOutboxRepository(): %v", err)
			}
			if _, _, err := outbox.EnqueueOutgoingMessage(ctx, sqlite.NewOutboxItem{
				OutboxID: "outbox-1", AccountID: "acct", ConversationID: "conv", Kind: sqlite.OutboxKindText,
				IdempotencyKey: "key-1", PayloadHash: "hash-1", Operation: "send_text",
				LocalMessageID: "message-1", TransportRequestID: "req-1",
			}, sqlite.Message{
				MessageID: "message-1", ConversationID: "conv", AccountID: "acct", RemoteMessageID: "req-1",
				Direction: sqlite.MessageDirectionOutgoing, Body: "hello", State: sqlite.MessageStateActive,
				OccurredAtMS: sourceTestTimeMS,
			}); err != nil {
				t.Fatalf("EnqueueOutgoingMessage(): %v", err)
			}
			if test.cancel {
				if err := outbox.Cancel(ctx, "outbox-1"); err != nil {
					t.Fatalf("Cancel(): %v", err)
				}
			} else if !test.waiting {
				leases, err := outbox.LeaseDue(ctx, sqlite.LeaseRequest{
					Owner: "test", Now: time.UnixMilli(sourceTestTimeMS), Duration: time.Minute, Limit: 1,
				})
				if err != nil || len(leases) != 1 {
					t.Fatalf("LeaseDue() = %+v, %v; want one lease", leases, err)
				}
				token := *leases[0].LeaseToken
				if test.uncertain {
					if err := outbox.MarkTransportCalled(ctx, sqlite.Attempt{OutboxID: "outbox-1", LeaseToken: token}); err != nil {
						t.Fatalf("MarkTransportCalled(): %v", err)
					}
					err = outbox.MarkUncertain(ctx, "outbox-1", token, test.class, test.code, secret)
				} else {
					err = outbox.Reject(ctx, "outbox-1", token, test.class, test.code, test.detail+secret)
				}
				if err != nil {
					t.Fatalf("end the send: %v", err)
				}
			}

			messages, err := source.GetMessagesByConversation("conv", 10)
			if err != nil || len(messages) != 1 {
				t.Fatalf("GetMessagesByConversation() = %+v, %v; want one message", messages, err)
			}
			got := messages[0]
			wantOutboxID := ""
			if test.wantRetry {
				wantOutboxID = "outbox-1"
			}
			if got.Status != test.wantStatus || got.SendError != test.wantError || got.RetryOutboxID != wantOutboxID {
				t.Fatalf("message = %q, %q, %q; want %q, %q, %q", got.Status, got.SendError, got.RetryOutboxID,
					test.wantStatus, test.wantError, wantOutboxID)
			}
			if raw, err := json.Marshal(got); err != nil || strings.Contains(string(raw), secret) {
				t.Fatalf("message JSON = %s, %v; it must not hold the stored detail", raw, err)
			}
		})
	}
}
