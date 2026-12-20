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
		want   string // the quoted message's text, or "" for no link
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
		{"mine, which isn't stored", nil, []chainStep{myReply(quoteOf(0, chainMe))}, ""},
		{"theirs, which isn't stored", nil, []chainStep{myReply(quoteOf(0, chainTaylor))}, ""},
		{"theirs, which isn't stored, when I sent one at the same time", nil, []chainStep{mine, reply(quoteOf(0, chainTaylor))}, ""},
		{"an edit whose message never arrived", nil, []chainStep{{at: 2 * m, target: m, body: "theirs 2", kind: "edit"}, reply(quoteOf(2*m, chainTaylor))}, ""},
		{"an edited reply", nil, []chainStep{mine, {at: 2 * m, body: "first try"},
			{at: 3 * m, target: 2 * m, body: "reply", kind: "edit", quote: quoteOf(0, chainMe)}}, "mine"},
		{"an edited reply whose first version never arrived", nil, []chainStep{mine,
			{at: 3 * m, target: 2 * m, body: "reply", kind: "edit", quote: quoteOf(0, chainMe)}}, "mine"},
		{"my edited reply whose first version never arrived", nil, []chainStep{theirs,
			{at: 3 * m, target: 2 * m, body: "reply", kind: "edit", mine: true, quote: quoteOf(0, chainTaylor)}}, "theirs"},
		{"an edited reply that never arrived, sent seconds after the message it quotes", nil, []chainStep{theirs,
			{at: m, target: 5_000, body: "reply", kind: "edit", quote: quoteOf(0, chainTaylor)}}, ""},
		{"theirs, named only by author", nil, []chainStep{theirs, reply(map[string]any{"id": chainStart, "author": chainTaylor})}, "theirs"},
		{"theirs, named only by number", nil, []chainStep{theirs, reply(map[string]any{"id": chainStart, "authorNumber": chainTaylor})}, "theirs"},
		{"theirs, named only by account ID", nil, []chainStep{theirs, reply(map[string]any{"id": chainStart, "authorUuid": taylorACI})}, "theirs"},
		{"theirs, named only by an account ID we don't know",
			&db.Message{MessageID: "signal:" + signalIncomingSourceID(thread, "unknown-account", chainStart, ""), Body: "theirs", TimestampMS: chainStart, SenderNumber: "unknown-account"},
			[]chainStep{reply(map[string]any{"id": chainStart, "author": "unknown-account"})}, "theirs"},
		{"theirs, stored before we knew their number",
			&db.Message{MessageID: "signal:" + signalIncomingSourceID(thread, taylorACI, chainStart, ""), Body: "theirs", TimestampMS: chainStart, SenderNumber: taylorACI},
			[]chainStep{reply(map[string]any{"id": chainStart, "author": chainTaylor, "authorNumber": chainTaylor, "authorUuid": taylorACI})}, "theirs"},
		{"mine, stored without a sender and with the time it was confirmed",
			&db.Message{MessageID: "signal:1700000000000", Body: "sent here", TimestampMS: chainStart + 4000, IsFromMe: true},
			[]chainStep{reply(quoteOf(0, chainMe))}, "sent here"},
		{"mine, confirmed when I sent another",
			&db.Message{MessageID: "signal:1699999999000", Body: "sent before it", TimestampMS: chainStart, IsFromMe: true},
			[]chainStep{reply(quoteOf(0, chainMe))}, ""},
		{"mine, stored by the Signal Desktop import",
			&db.Message{MessageID: localOutgoingMessageID(thread, chainStart, ""), Body: "imported", TimestampMS: chainStart, SenderNumber: chainMe, IsFromMe: true},
			[]chainStep{reply(quoteOf(0, chainMe))}, "imported"},
		{"theirs, stored only by received time",
			&db.Message{MessageID: "signal:" + signalIncomingSourceID(thread, chainTaylor, chainStart, ""), SourceID: "received:" + signalIncomingSourceID(thread, chainTaylor, chainStart, ""), Body: "received-only", TimestampMS: chainStart, SenderNumber: chainTaylor},
			[]chainStep{reply(quoteOf(0, chainTaylor))}, ""},
		{"theirs, after an edit, when another message was received at the edit time",
			&db.Message{MessageID: "signal:" + signalIncomingSourceID(thread, chainTaylor, chainStart+m, ""), SourceID: "received:" + signalIncomingSourceID(thread, chainTaylor, chainStart+m, ""), Body: "received-at-edit-time", TimestampMS: chainStart + m, SenderNumber: chainTaylor},
			[]chainStep{theirs, edit(m, "theirs 2", false), reply(quoteOf(m, chainTaylor))}, "theirs 2"},
		{"mine, after an edit, when an outgoing Desktop row was received at the edit time",
			&db.Message{MessageID: localOutgoingMessageID(thread, chainStart+m, ""), SourceID: "received:local:abc", Body: "outgoing-received-at-edit", TimestampMS: chainStart + m, SenderNumber: chainMe, IsFromMe: true},
			[]chainStep{mine, edit(m, "mine 2", true), reply(quoteOf(m, chainMe))}, "mine 2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := openChainBridge(t, t.TempDir())
			b.contactByACI = map[string]string{taylorACI: chainTaylor}
			if tc.stored != nil {
				tc.stored.ConversationID, tc.stored.SourcePlatform = thread, "signal"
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
				if tc.want == "" {
					if message.ReplyToID != "" {
						t.Errorf("the reply points at %q, want no link", message.ReplyToID)
					}
					return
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

// Two of my replies can have the same text, and a phone send is matched to a
// stored one by its text. The one it finds keeps its own link.
func TestSignalSendMatchedByTextKeepsItsReplyLink(t *testing.T) {
	const thread = "signal:" + chainTaylor
	b := openChainBridge(t, t.TempDir())
	first, second := chainStep{body: "first"}, chainStep{at: 1_000, body: "second"}
	first.receive(b)
	second.receive(b)
	quoted := map[int64]string{}
	for _, at := range []int64{0, 1_000} {
		quoted[at] = "signal:" + signalIncomingSourceID(thread, chainTaylor, chainStart+at, "")
		if m, err := b.store.GetMessageByID(quoted[at]); err != nil || m == nil {
			t.Fatalf("the message sent at %d isn't stored: %v", at, err)
		}
		sent := chainStart + 60_000 + 5*at
		if err := b.store.UpsertMessage(&db.Message{
			MessageID: localOutgoingMessageID(thread, sent, ""), ConversationID: thread, Body: "yes", TimestampMS: sent,
			SenderNumber: chainMe, IsFromMe: true, ReplyToID: quoted[at], SourcePlatform: "signal",
		}); err != nil {
			t.Fatal(err)
		}
	}
	chainStep{at: 60_000, body: "yes", mine: true, quote: quoteOf(0, chainTaylor)}.receive(b)
	for _, at := range []int64{0, 1_000} {
		reply, err := b.store.GetMessageByID(localOutgoingMessageID(thread, chainStart+60_000+5*at, ""))
		if err != nil || reply == nil {
			t.Fatalf("the reply to the message sent at %d is gone: %v", at, err)
		}
		if reply.ReplyToID != quoted[at] {
			t.Errorf("the reply to the message sent at %d points at %q, want %q", at, reply.ReplyToID, quoted[at])
		}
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
