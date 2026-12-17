package web

import (
	"encoding/json"
	"maps"
	"net/http"
	"path/filepath"
	"testing"

	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"

	"github.com/maxghenis/openmessage/internal/client"
	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
	"github.com/maxghenis/openmessage/internal/v2read"
	"github.com/maxghenis/openmessage/internal/v2wire"
)

func googleProtocolReport(id, number string, kind gmproto.ConversationType) *gmproto.Conversation {
	return &gmproto.Conversation{
		ConversationID: id, Type: kind,
		Participants: []*gmproto.Participant{{ID: &gmproto.SmallInfo{Number: number}}},
	}
}

func TestPhoneProtocolReachesConversationsAndSearch(t *testing.T) {
	var protocols client.PhoneProtocols
	ts := newTestServerWithOptions(t, APIOptions{GooglePhoneProtocol: protocols.Label})
	protocols.Note(googleProtocolReport("1", "+12025550101", gmproto.ConversationType_RCS))
	protocols.Note(googleProtocolReport("2", "+12025550102", gmproto.ConversationType_SMS))
	for _, chat := range []struct{ id, number, hint string }{
		{"now-rcs", "+12025550101", "Text"},
		{"now-text", "+12025550102", "RCS"},
		{"unreported", "+12025550103", "Text"},
	} {
		if err := ts.store.UpsertConversation(&db.Conversation{
			ConversationID: chat.id, Name: "Nathan " + chat.id, LastMessageTS: 100, SourcePlatform: "sms",
			Participants: `[{"number":"` + chat.number + `"}]`, DisplayProtocol: chat.hint,
		}); err != nil {
			t.Fatal(err)
		}
		if err := ts.store.UpsertMessage(&db.Message{
			MessageID: "m-" + chat.id, ConversationID: chat.id, Body: "lunch tomorrow?", TimestampMS: 100, SourcePlatform: "sms",
		}); err != nil {
			t.Fatal(err)
		}
	}

	want := map[string]string{"now-rcs": "RCS", "now-text": "Text", "unreported": "Text"}
	checkPhoneLabels(t, ts, "/api/conversations", want)
	checkPhoneLabels(t, ts, "/api/search?q=lunch", want)
	checkPhoneLabels(t, ts, "/api/search?q=Nathan", want)
}

func TestPhoneProtocolForV2Conversations(t *testing.T) {
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "v2.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	seed := func(id, address string) string {
		t.Helper()
		conv, err := v2wire.EnsureConversation(store, v2wire.ConversationSeed{
			Platform: "sms", RemoteConversationID: id,
			Participants: []v2wire.ParticipantSeed{
				{Raw: "+12025550100", IsSelf: true},
				{Raw: address, Name: "Nathan"},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		return conv.ConversationID
	}
	phone := seed("1", "+1 (202) 555-0101")
	email := seed("2", "+12025550102@example.org")
	var protocols client.PhoneProtocols
	ts := newTestServerWithOptions(t, APIOptions{
		V2Primary: true, Reads: v2read.New(store), GooglePhoneProtocol: protocols.Label,
	})
	checkPhoneLabels(t, ts, "/api/conversations", map[string]string{phone: "", email: ""})

	protocols.Note(googleProtocolReport("1", "+12025550101", gmproto.ConversationType_RCS))
	protocols.Note(googleProtocolReport("2", "+12025550102", gmproto.ConversationType_SMS))
	want := map[string]string{phone: "RCS", email: ""}
	checkPhoneLabels(t, ts, "/api/conversations", want)
	checkPhoneLabels(t, ts, "/api/search?q=Nathan", want)
}

func checkPhoneLabels(t *testing.T, ts *testServer, path string, want map[string]string) {
	t.Helper()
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
		t.Fatalf("%s: %v", path, err)
	}
	got := map[string]string{}
	for _, row := range rows {
		got[row.ConversationID] = row.DisplayProtocol
	}
	if !maps.Equal(got, want) {
		t.Errorf("%s labels = %v, want %v", path, got, want)
	}
}
