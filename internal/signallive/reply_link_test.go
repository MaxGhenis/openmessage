package signallive

import (
	"testing"

	"github.com/maxghenis/openmessage/internal/db"
)

// quoteOf is how signal-cli 0.14 describes the message that a reply quotes:
// "id" is the time it was sent, or the time of its latest edit.
func quoteOf(at int64, author string) map[string]any {
	return map[string]any{"id": chainStart + at, "author": author, "authorNumber": author, "authorUuid": nil, "text": "old text"}
}

func TestSignalReplyLinksToTheMessageItQuotes(t *testing.T) {
	const (
		m         = int64(60_000)
		taylorACI = "11111111-2222-3333-4444-555555555555"
		thread    = "signal:" + chainTaylor
	)
	mine := chainStep{body: "mine", mine: true}
	theirs := chainStep{body: "theirs"}
	reply := func(quote map[string]any) chainStep { return chainStep{at: 3 * m, body: "reply", quote: quote} }
	myReply := func(quote map[string]any) chainStep {
		return chainStep{at: 3 * m, body: "reply", mine: true, quote: quote}
	}
	edit := func(at int64, body string, mine bool) chainStep {
		return chainStep{at: at, body: body, kind: "edit", mine: mine}
	}

	for _, tc := range []struct {
		name   string
		stored *db.Message // by something other than the live connection
		steps  []chainStep
		want   string
	}{
		{"they quote mine", nil, []chainStep{mine, reply(quoteOf(0, chainMe))}, "mine"},
		{"they quote theirs", nil, []chainStep{theirs, reply(quoteOf(0, chainTaylor))}, "theirs"},
		{"I quote mine", nil, []chainStep{mine, myReply(quoteOf(0, chainMe))}, "mine"},
		{"I quote theirs", nil, []chainStep{theirs, myReply(quoteOf(0, chainTaylor))}, "theirs"},
		{"mine, sent at the same time as theirs", nil, []chainStep{mine, theirs, reply(quoteOf(0, chainMe))}, "mine"},
		{"theirs, sent at the same time as mine", nil, []chainStep{mine, theirs, reply(quoteOf(0, chainTaylor))}, "theirs"},
		{"mine, after an edit", nil, []chainStep{mine, edit(m, "mine 2", true), reply(quoteOf(m, chainMe))}, "mine 2"},
		{"theirs, after an edit", nil, []chainStep{theirs, edit(m, "theirs 2", false), reply(quoteOf(m, chainTaylor))}, "theirs 2"},
		{"theirs, after two edits", nil, []chainStep{theirs, edit(m, "theirs 2", false),
			{at: 2 * m, target: m, body: "theirs 3", kind: "edit"}, reply(quoteOf(2*m, chainTaylor))}, "theirs 3"},
		{"mine, before its edit", nil, []chainStep{mine, reply(quoteOf(0, chainMe)), edit(m, "mine 2", true)}, "mine 2"},
		{"mine, which arrives later", nil, []chainStep{reply(quoteOf(0, chainMe)), mine}, "mine"},
		{"theirs, which arrives later", nil, []chainStep{reply(quoteOf(0, chainTaylor)), theirs}, "theirs"},
		{"an edited reply", nil, []chainStep{mine, {at: 2 * m, body: "first try"},
			{at: 3 * m, target: 2 * m, body: "reply", kind: "edit", quote: quoteOf(0, chainMe)}}, "mine"},
		{"an edited reply whose first version never arrived", nil, []chainStep{mine,
			{at: 3 * m, target: 2 * m, body: "reply", kind: "edit", quote: quoteOf(0, chainMe)}}, "mine"},
		{"my edited reply whose first version never arrived", nil, []chainStep{theirs,
			{at: 3 * m, target: 2 * m, body: "reply", kind: "edit", mine: true, quote: quoteOf(0, chainTaylor)}}, "theirs"},
		{"theirs, named by account ID", nil, []chainStep{theirs, reply(map[string]any{
			"id": chainStart, "author": taylorACI, "authorNumber": nil, "authorUuid": taylorACI})}, "theirs"},
		{"theirs, which arrives later, when I sent one at the same time", nil, []chainStep{mine, reply(quoteOf(0, chainTaylor)), theirs}, "theirs"},
		{"mine, stored without a sender and with the time it was confirmed",
			&db.Message{MessageID: "signal:1700000000000", Body: "sent here", TimestampMS: chainStart + 4000},
			[]chainStep{reply(quoteOf(0, chainMe))}, "sent here"},
		{"mine, stored by the Signal Desktop import",
			&db.Message{MessageID: "signal:local:abc", Body: "imported", TimestampMS: chainStart, SenderNumber: chainMe},
			[]chainStep{reply(quoteOf(0, chainMe))}, "imported"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := openChainBridge(t, t.TempDir())
			b.contactByACI = map[string]string{taylorACI: chainTaylor}
			if tc.stored != nil {
				tc.stored.ConversationID, tc.stored.SourcePlatform, tc.stored.IsFromMe = thread, "signal", true
				if err := b.store.UpsertMessage(tc.stored); err != nil {
					t.Fatal(err)
				}
			}
			for _, step := range tc.steps {
				step.receive(b)
			}
			messages, err := b.store.GetMessagesByConversation(thread, 20)
			if err != nil {
				t.Fatal(err)
			}
			for _, message := range messages {
				if message.Body != "reply" {
					continue
				}
				quoted, err := b.store.GetMessageByID(message.ReplyToID)
				if err != nil {
					t.Fatal(err)
				}
				if quoted == nil {
					t.Fatalf("the reply points at %q, which isn't stored", message.ReplyToID)
				}
				if quoted.Body != tc.want {
					t.Errorf("the reply points at %q, want %q", quoted.Body, tc.want)
				}
				return
			}
			t.Fatal("the reply isn't stored")
		})
	}
}

func TestSignalMessageWithoutAQuoteHasNoReplyLink(t *testing.T) {
	b := openChainBridge(t, t.TempDir())
	for _, quote := range []*signalQuotedMessage{nil, {Author: chainTaylor}} {
		if got := b.signalQuoteReplyID("signal:"+chainTaylor, quote, chainMe); got != "" {
			t.Errorf("reply link for %+v = %q, want none", quote, got)
		}
	}
}
