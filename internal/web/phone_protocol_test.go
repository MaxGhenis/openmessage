package web

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/maxghenis/openmessage/internal/db"
)

func TestPhoneProtocolReachesConversationsAndSearch(t *testing.T) {
	ts := newTestServerWithOptions(t, APIOptions{GooglePhoneProtocol: func(conv *db.Conversation) string {
		return map[string]string{"reported": "RCS"}[conv.ConversationID]
	}})
	for _, id := range []string{"reported", "unreported"} {
		if err := ts.store.UpsertConversation(&db.Conversation{
			ConversationID: id, Name: "Nathan " + id, LastMessageTS: 100, SourcePlatform: "sms", DisplayProtocol: "Text",
		}); err != nil {
			t.Fatal(err)
		}
		if err := ts.store.UpsertMessage(&db.Message{
			MessageID: "m-" + id, ConversationID: id, Body: "lunch tomorrow?", TimestampMS: 100, SourcePlatform: "sms",
		}); err != nil {
			t.Fatal(err)
		}
	}

	for name, path := range map[string]string{
		"conversation list": "/api/conversations",
		"search by message": "/api/search?q=lunch",
		"search by name":    "/api/search?q=Nathan",
	} {
		t.Run(name, func(t *testing.T) {
			resp, err := http.Get(ts.server.URL + path)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			var rows []struct {
				ConversationID  string
				DisplayProtocol string `json:"display_protocol"`
			}
			if err := json.NewDecoder(resp.Body).Decode(&rows); err != nil {
				t.Fatal(err)
			}
			got := map[string]string{}
			for _, row := range rows {
				got[row.ConversationID] = row.DisplayProtocol
			}
			if len(got) != 2 || got["reported"] != "RCS" || got["unreported"] != "Text" {
				t.Fatalf("labels = %v, want the phone's report, else the stored hint", got)
			}
		})
	}
}
