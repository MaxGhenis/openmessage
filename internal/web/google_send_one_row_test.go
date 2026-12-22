package web

import (
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"

	"github.com/maxghenis/openmessage/internal/client"
	"github.com/maxghenis/openmessage/internal/db"
)

// However Google's copy of a sent text arrives, the thread ends up with that
// copy alone. Until it arrives, the thread shows the text.
func TestSentTextEndsAsOneRow(t *testing.T) {
	const thread, body = "conv-one-row", "one row please"
	for _, route := range []string{"text", "draft"} {
		for _, arrives := range []string{"before the acknowledgement", "after it", "after a restart", "after a day offline"} {
			for _, tagged := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s/%s/tagged=%v", route, arrives, tagged), func(t *testing.T) {
					path := filepath.Join(t.TempDir(), "messages.db")
					store, err := db.New(path)
					if err != nil {
						t.Fatal(err)
					}
					defer func() { store.Close() }()
					if err := store.UpsertConversation(&db.Conversation{ConversationID: thread, SourcePlatform: "sms"}); err != nil {
						t.Fatal(err)
					}
					if err := store.UpsertDraft(&db.Draft{DraftID: "draft", ConversationID: thread, Body: body}); err != nil {
						t.Fatal(err)
					}

					sent := time.Now()
					var tmpID string
					echo := func() {
						t.Helper()
						id := tmpID
						if !tagged {
							id = ""
						}
						if _, err := client.StoreAndReconcileGoogleMessage(store, zerolog.Nop(), id, &db.Message{
							MessageID: "18001", ConversationID: thread, Body: body, IsFromMe: true,
							Status: "OUTGOING_DELIVERED", TimestampMS: sent.UnixMilli() + 200, SourcePlatform: "sms",
						}, arrives == "before the acknowledgement" || arrives == "after it"); err != nil {
							t.Fatal(err)
						}
					}
					gm, requests := newMockGoogleWebClientWithHook(t, thread, func(req *gmproto.SendMessageRequest) gmproto.SendMessageResponse_Status {
						tmpID = req.GetTmpID()
						if arrives == "before the acknowledgement" {
							echo()
						}
						return gmproto.SendMessageResponse_SUCCESS
					})
					handler := APIHandlerWithOptions(store, &client.Client{GM: gm, Logger: zerolog.Nop()}, zerolog.Nop(), nil, APIOptions{})
					post := func() {
						t.Helper()
						url, payload := "/api/send", `{"conversation_id":"`+thread+`","message":"`+body+`","idempotency_key":"tmp_mx_one_row"}`
						if route == "draft" {
							url, payload = "/api/drafts/send", `{"draft_id":"draft","body":"`+body+`"}`
						}
						req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7007"+url, strings.NewReader(payload))
						req.Header.Set("Content-Type", "application/json")
						rec := httptest.NewRecorder()
						handler.ServeHTTP(rec, req)
						if rec.Code != http.StatusOK {
							t.Fatalf("%s = %d: %s", url, rec.Code, rec.Body)
						}
					}
					check := func(when string, wantID string) {
						t.Helper()
						rows, err := store.GetMessagesByConversation(thread, 10)
						if err != nil {
							t.Fatal(err)
						}
						if len(rows) != 1 || rows[0].Body != body || (wantID != "" && rows[0].MessageID != wantID) {
							var got []string
							for _, row := range rows {
								got = append(got, row.MessageID+" "+row.Status)
							}
							t.Errorf("%s: %d rows %q, want one (%s)", when, len(rows), got, wantID)
						}
					}

					post()
					if route == "draft" {
						if draft, err := store.GetDraft("draft"); err != nil || draft != nil {
							t.Errorf("the sent draft is still there: %v, %v", draft, err)
						}
					}
					if arrives == "before the acknowledgement" {
						check("after the send", "18001")
					} else {
						check("before Google's copy", "")
					}
					if strings.HasPrefix(arrives, "after a ") {
						if err := store.Close(); err != nil {
							t.Fatal(err)
						}
						if arrives == "after a day offline" {
							const day = 26 * 60 * 60 * 1000
							raw, err := sql.Open("sqlite", path)
							if err != nil {
								t.Fatal(err)
							}
							for _, query := range []string{
								`UPDATE outgoing_tmp_aliases SET created_at = created_at - ?`,
								`UPDATE messages SET timestamp_ms = timestamp_ms - ?`,
							} {
								if _, err := raw.Exec(query, day); err != nil {
									t.Fatal(err)
								}
							}
							if err := raw.Close(); err != nil {
								t.Fatal(err)
							}
							sent = sent.Add(-day * time.Millisecond)
						}
						if store, err = db.New(path); err != nil {
							t.Fatal(err)
						}
						if _, err := store.RepairOrphanTmpMessages(); err != nil {
							t.Fatal(err)
						}
						check("after startup repair", "")
					}
					if arrives != "before the acknowledgement" {
						echo()
					}
					check("after Google's copy", "18001")
					if route == "text" && !strings.HasPrefix(arrives, "after a ") {
						post()
						check("after the same request again", "18001")
					}
					if n := len(requests()); n != 1 {
						t.Errorf("sent %d times, want 1", n)
					}
				})
			}
		}
	}
}
