package web

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/mautrix-gmessages/pkg/libgm"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"

	"github.com/maxghenis/openmessage/internal/client"
	"github.com/maxghenis/openmessage/internal/db"
)

type fixtureGoogleTextClient func(*gmproto.SendMessageRequest) (*gmproto.SendMessageResponse, error)

func (fixtureGoogleTextClient) GetConversation(context.Context, string) (*gmproto.Conversation, error) {
	return &gmproto.Conversation{
		Participants: []*gmproto.Participant{{IsMe: true, ID: &gmproto.SmallInfo{Number: "fixture-participant"}, SimPayload: &gmproto.SIMPayload{SIMNumber: 1}}},
	}, nil
}

func (send fixtureGoogleTextClient) SendMessage(_ context.Context, req *gmproto.SendMessageRequest) (*gmproto.SendMessageResponse, error) {
	return send(req)
}

func TestLegacyGoogleTextSendAcknowledgementAndEcho(t *testing.T) {
	for _, tc := range []struct {
		name, route, body            string
		before, untagged, emptyFirst bool
	}{
		{"early tagged echo", "/api/send", `{"conversation_id":"thread","message":"fixture","reply_to_id":"quoted","idempotency_key":"fixture-key"}`, true, false, true},
		{"early untagged echo", "/api/send", `{"conversation_id":"thread","message":"fixture","idempotency_key":"fixture-key"}`, true, true, false},
		{"delayed tagged echo", "/api/send", `{"conversation_id":"thread","message":"fixture","idempotency_key":"fixture-key"}`, false, false, true},
		{"delayed untagged echo", "/api/send", `{"conversation_id":"thread","message":"fixture","idempotency_key":"fixture-key"}`, false, true, false},
		{"edited draft receives an empty status after ACK", "/api/drafts/send", `{"draft_id":"draft","body":"fixture"}`, false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const thread = "thread"
			var handler *client.EventHandler
			var tmpID string
			wantReply := ""
			if strings.Contains(tc.body, "quoted") {
				wantReply = "quoted"
			}
			echo := func(empty bool) {
				tag := tmpID
				if tc.untagged {
					tag = ""
				}
				m := &gmproto.Message{
					MessageID: "123", ConversationID: thread, TmpID: tag,
					Timestamp:         time.Now().UnixMicro(),
					SenderParticipant: &gmproto.Participant{IsMe: true},
					MessageInfo: []*gmproto.MessageInfo{{Data: &gmproto.MessageInfo_MessageContent{
						MessageContent: &gmproto.MessageContent{Content: "fixture"},
					}}},
				}
				if empty {
					m.MessageInfo = nil
					m.MessageStatus = &gmproto.MessageStatus{Status: gmproto.MessageStatusType_OUTGOING_SENDING}
				}
				handler.Handle(&libgm.WrappedMessage{Message: m})
			}
			calls := 0
			ts := newTestServerWithOptions(t, APIOptions{googleText: fixtureGoogleTextClient(func(req *gmproto.SendMessageRequest) (*gmproto.SendMessageResponse, error) {
				calls++
				tmpID = req.GetTmpID()
				payload := req.GetMessagePayload()
				if tmpID == "" || req.GetConversationID() != thread || payload.GetConversationID() != thread ||
					payload.GetTmpID() != tmpID || payload.GetTmpID2() != tmpID ||
					payload.GetParticipantID() != "fixture-participant" || req.GetSIMPayload().GetSIMNumber() != 1 ||
					req.GetReply().GetMessageID() != wantReply ||
					len(payload.GetMessageInfo()) != 1 || payload.GetMessageInfo()[0].GetMessageContent().GetContent() != "fixture" {
					t.Errorf("unexpected outbound request: %v", req)
				}
				if tc.before {
					echo(tc.emptyFirst)
				}
				return &gmproto.SendMessageResponse{Status: gmproto.SendMessageResponse_SUCCESS}, nil
			})})
			store := ts.store
			handler = &client.EventHandler{Store: store, Logger: zerolog.Nop()}
			if err := store.UpsertConversation(&db.Conversation{ConversationID: thread}); err != nil {
				t.Fatal(err)
			}
			if tc.route == "/api/drafts/send" {
				if err := store.UpsertDraft(&db.Draft{DraftID: "draft", ConversationID: thread, Body: "original, not sent"}); err != nil {
					t.Fatal(err)
				}
			}
			post := func(deduplicated bool, wantID string) {
				t.Helper()
				resp, err := http.Post(ts.server.URL+tc.route, "application/json", strings.NewReader(tc.body))
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				var payload struct {
					Success, Deduplicated bool
					Status                string
					MessageID             string `json:"message_id"`
				}
				if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
					t.Fatal(err)
				}
				if resp.StatusCode != http.StatusOK || !payload.Success || payload.Status != "SUCCESS" ||
					payload.MessageID != googleTextWantID(wantID, tc.route, tmpID) || payload.Deduplicated != deduplicated {
					t.Fatalf("unexpected response HTTP %d: %+v", resp.StatusCode, payload)
				}
			}
			list := func(pending bool) []*db.Message {
				t.Helper()
				url := ts.server.URL + "/api/conversations/thread/messages"
				if pending {
					url += "?include_pending=1"
				}
				resp, err := http.Get(url)
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				var messages []*db.Message
				if err := json.NewDecoder(resp.Body).Decode(&messages); err != nil || resp.StatusCode != http.StatusOK {
					t.Fatalf("load thread HTTP %d: %v", resp.StatusCode, err)
				}
				return messages
			}
			post(false, "")
			localID := googleTextLocalMessageID(tc.route, tmpID)
			if tc.route == "/api/send" {
				post(true, localID)
			} else if draft, err := store.GetDraft("draft"); err != nil || draft != nil {
				t.Fatalf("draft not retired at acknowledgment: %v, %v", draft, err)
			}
			if !tc.before || tc.emptyFirst {
				if !tc.before && tc.emptyFirst {
					echo(true)
				}
				if canonical := list(false); len(canonical) != 0 {
					t.Fatalf("pending text leaked into canonical list: %+v", canonical)
				}
				if visible := list(true); len(visible) != 1 || !visible[0].AcknowledgedPending || visible[0].Body != "fixture" || visible[0].MessageID != googleTextLocalMessageID(tc.route, tmpID) {
					t.Fatalf("submitted text not visible while echo is missing: %v", visible)
				}
				echo(false)
			}
			if tc.route == "/api/send" {
				// A tagged echo binds the send key to the canonical row; an
				// untagged (inferred) one keeps the local placeholder ID.
				finalID := localID
				if !tc.untagged {
					finalID = "123"
				}
				post(true, finalID)
			}
			rows := list(true)
			if len(rows) != 1 || rows[0].MessageID != "123" || rows[0].AcknowledgedPending || calls != 1 {
				t.Fatalf("want one canonical row and one transport call, got %d rows, %d calls", len(rows), calls)
			}
		})
	}
}

// googleTextLocalMessageID returns the collision-free local placeholder ID a
// Google text send reports: "tmp_om_<wireTmpID>" for /api/send and drafts alike.
func googleTextLocalMessageID(_, wireTmpID string) string {
	return db.GoogleGeneratedPlaceholderPrefix + wireTmpID
}

// googleTextWantID resolves an expected response ID: empty means the local
// placeholder ID derived from the wire TmpID the fixture observed.
func googleTextWantID(want, route, wireTmpID string) string {
	if want != "" {
		return want
	}
	return googleTextLocalMessageID(route, wireTmpID)
}
