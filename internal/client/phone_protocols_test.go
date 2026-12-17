package client

import (
	"testing"

	"github.com/rs/zerolog"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"

	"github.com/maxghenis/openmessage/internal/db"
)

const (
	rcsType = gmproto.ConversationType_RCS
	smsType = gmproto.ConversationType_SMS
)

func googlePerson(number string, isMe bool) *gmproto.Participant {
	return &gmproto.Participant{ID: &gmproto.SmallInfo{Number: number}, IsMe: isMe}
}

func googleChat(id string, kind gmproto.ConversationType, people ...*gmproto.Participant) *gmproto.Conversation {
	return &gmproto.Conversation{ConversationID: id, Type: kind, Participants: people}
}

func storedChat(id, participants string) *db.Conversation {
	return &db.Conversation{ConversationID: id, SourcePlatform: "sms", Participants: participants}
}

func TestPhoneProtocolLabel(t *testing.T) {
	me := googlePerson("+12025550100", true)
	ana := googlePerson("+12025550101", false)
	ben := googlePerson("+12025550102", false)
	const storedAna = `[{"number":"+12025550100","is_me":true},{"number":"+12025550101"}]`
	group := func(c *gmproto.Conversation) *gmproto.Conversation { c.IsGroupChat = true; return c }
	deleted := func(c *gmproto.Conversation) *gmproto.Conversation {
		c.Status = gmproto.ConversationStatus_DELETED
		return c
	}

	tests := []struct {
		name    string
		reports []*gmproto.Conversation
		stored  *db.Conversation
		want    string
	}{
		{"RCS", []*gmproto.Conversation{googleChat("1", rcsType, me, ana)}, storedChat("1", storedAna), "RCS"},
		{"Text", []*gmproto.Conversation{googleChat("1", smsType, me, ana)}, storedChat("1", storedAna), "Text"},
		{"latest report wins", []*gmproto.Conversation{googleChat("1", rcsType, me, ana), googleChat("1", smsType, me, ana)}, storedChat("1", storedAna), "Text"},
		{"no report", nil, storedChat("1", storedAna), ""},
		{"unknown type", []*gmproto.Conversation{googleChat("1", 0, me, ana)}, storedChat("1", storedAna), ""},
		{"one of two chats has no type", []*gmproto.Conversation{googleChat("1", rcsType, me, ana), googleChat("2", 0, me, ana)}, storedChat("1", storedAna), ""},
		{"type no longer reported", []*gmproto.Conversation{googleChat("1", rcsType, me, ana), googleChat("1", 0, me, ana)}, storedChat("1", storedAna), ""},
		{"reported email is not a number", []*gmproto.Conversation{googleChat("1", rcsType, me, googlePerson("+12025550101@example.org", false))}, storedChat("1", storedAna), ""},
		{"stored email is not a number", []*gmproto.Conversation{googleChat("1", rcsType, me, ana)}, storedChat("1", `[{"number":"+12025550101@example.org"}]`), ""},
		{"number written differently", []*gmproto.Conversation{googleChat("1", rcsType, me, googlePerson("+1 (202) 555-0101", false))}, storedChat("1", storedAna), "RCS"},
		{"same people under a new ID", []*gmproto.Conversation{googleChat("9", rcsType, me, ana)}, storedChat("1", storedAna), "RCS"},
		{"ID reused for someone else", []*gmproto.Conversation{googleChat("1", rcsType, me, ben)}, storedChat("1", storedAna), ""},
		{"ID moved to someone else", []*gmproto.Conversation{googleChat("1", rcsType, me, ana), googleChat("1", rcsType, me, ben)}, storedChat("1", storedAna), ""},
		{"two chats disagree", []*gmproto.Conversation{googleChat("1", rcsType, me, ana), googleChat("2", smsType, me, ana)}, storedChat("1", storedAna), ""},
		{"two chats agree", []*gmproto.Conversation{googleChat("1", rcsType, me, ana), googleChat("2", rcsType, me, ana)}, storedChat("1", storedAna), "RCS"},
		{"deleted chat no longer counts", []*gmproto.Conversation{googleChat("1", rcsType, me, ana), googleChat("2", smsType, me, ana), deleted(googleChat("2", smsType, me, ana))}, storedChat("1", storedAna), "RCS"},
		{"Google lists me twice", []*gmproto.Conversation{googleChat("1", rcsType, me, googlePerson("+12025550100", false), ana)}, storedChat("1", storedAna), "RCS"},
		{"the store lists me twice", []*gmproto.Conversation{googleChat("1", rcsType, me, ana)}, storedChat("1", `[{"number":"+12025550100","is_me":true},{"number":"+12025550100"},{"number":"+12025550101"}]`), "RCS"},
		{"group and private chat are separate", []*gmproto.Conversation{group(googleChat("1", rcsType, me, ana))}, storedChat("1", storedAna), ""},
		{"private chat with two people", []*gmproto.Conversation{googleChat("1", rcsType, me, ana, ben)}, storedChat("1", `[{"number":"+12025550101"},{"number":"+12025550102"}]`), ""},
		{"number without a country", []*gmproto.Conversation{googleChat("1", rcsType, me, googlePerson("2025550101", false))}, storedChat("1", `[{"number":"2025550101"}]`), ""},
		{"nobody else", []*gmproto.Conversation{googleChat("1", rcsType, me)}, storedChat("1", `[{"number":"+12025550100","is_me":true}]`), ""},
		{"unreadable participants", []*gmproto.Conversation{googleChat("1", rcsType, me, ana)}, storedChat("1", `{`), ""},
		{"another platform", []*gmproto.Conversation{googleChat("1", rcsType, me, ana)}, &db.Conversation{SourcePlatform: "whatsapp", Participants: storedAna}, ""},
		{"group in any order", []*gmproto.Conversation{group(googleChat("1", rcsType, me, ben, ana))}, &db.Conversation{SourcePlatform: "sms", IsGroup: true, Participants: `[{"number":"+12025550101"},{"number":"+12025550102"}]`}, "RCS"},
		{"group with someone else in it", []*gmproto.Conversation{group(googleChat("1", rcsType, me, ana, ben))}, &db.Conversation{SourcePlatform: "sms", IsGroup: true, Participants: storedAna}, ""},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var protocols PhoneProtocols
			for _, report := range test.reports {
				protocols.Note(report)
			}
			if got := protocols.Label(test.stored); got != test.want {
				t.Fatalf("label = %q, want %q", got, test.want)
			}
		})
	}
}

func TestPhoneProtocolsReset(t *testing.T) {
	var protocols PhoneProtocols
	stored := storedChat("1", `[{"number":"+12025550101"}]`)
	protocols.Note(googleChat("1", rcsType, googlePerson("+12025550101", false)))
	protocols.Reset()
	if got := protocols.Label(stored); got != "" {
		t.Fatalf("label after reset = %q, want none", got)
	}
	protocols.Note(googleChat("1", smsType, googlePerson("+12025550101", false)))
	if got := protocols.Label(stored); got != "Text" {
		t.Fatalf("label after a new report = %q, want Text", got)
	}
}

func TestLiveConversationReportsPhoneProtocol(t *testing.T) {
	store, err := db.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	var protocols PhoneProtocols
	handler := &EventHandler{Store: store, Logger: zerolog.Nop(), PhoneProtocols: &protocols}

	handler.handleConversation(googleChat("1", rcsType, googlePerson("+12025550100", true), googlePerson("+12025550101", false)))

	stored, err := store.GetConversation("1")
	if err != nil {
		t.Fatal(err)
	}
	if got := protocols.Label(stored); got != "RCS" {
		t.Fatalf("label = %q, want RCS", got)
	}
	if stored.DisplayProtocol != "" {
		t.Fatalf("stored protocol = %q, want nothing stored", stored.DisplayProtocol)
	}
}
