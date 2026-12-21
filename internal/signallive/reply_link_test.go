package signallive

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/maxghenis/openmessage/internal/db"
	"github.com/rs/zerolog"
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
			{at: m, target: 5_000, body: "reply", kind: "edit", quote: quoteOf(0, chainTaylor)}}, "theirs"},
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
				if tc.name == "an edited reply that never arrived, sent seconds after the message it quotes" && quoted.Edited {
					t.Errorf("quoted original was overwritten/marked edited: %+v", quoted)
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

// A same-body outgoing sync arriving within 15s of a received-only Desktop row
// must not heuristically match that row and erase its "received:" marker.
func TestSignalOutgoingSyncDoesNotEraseReceivedMarkerAndCaptureQuote(t *testing.T) {
	const (
		m      = int64(60_000)
		thread = "signal:" + chainTaylor
	)
	b := openChainBridge(t, t.TempDir())
	receivedID := localOutgoingMessageID(thread, chainStart+m, "")
	if err := b.store.UpsertMessage(&db.Message{
		MessageID:      receivedID,
		ConversationID: thread,
		Body:           "ping",
		TimestampMS:    chainStart + m,
		SenderNumber:   chainMe,
		IsFromMe:       true,
		SourcePlatform: "signal",
		SourceID:       "received:" + strings.TrimPrefix(receivedID, "signal:"),
	}); err != nil {
		t.Fatal(err)
	}

	// Deliver original send + edit at T = chainStart + m, then a same-body
	// outgoing sync at T + 1s, then a reply quoting T.
	chainStep{body: "mine", mine: true}.receive(b)
	chainStep{at: m, body: "mine 2", kind: "edit", mine: true}.receive(b)
	chainStep{at: m + 1_000, body: "ping", mine: true}.receive(b)
	chainStep{at: 3 * m, body: "reply", quote: quoteOf(m, chainMe)}.receive(b)

	rec, err := b.store.GetMessageByID(receivedID)
	if err != nil || rec == nil {
		t.Fatalf("received-only row = %+v, %v", rec, err)
	}
	if !strings.HasPrefix(rec.SourceID, "received:") {
		t.Fatalf("received-only SourceID = %q, want received: prefix preserved", rec.SourceID)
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
		if err != nil || quoted == nil || quoted.Body != "mine 2" {
			t.Fatalf("reply points at %q (%+v), want edited message \"mine 2\"", message.ReplyToID, quoted)
		}
		return
	}
	t.Fatal("the reply isn't stored")
}

// When startup cleanup drops an incompatible duplicate send, any outgoing reply
// that linked to the deleted row has its dangling reply_to_id cleared so it can
// still be edited after restart without ErrReplyTargetNotFound.
func TestSignalOutgoingReplyRemainsEditableAfterIncompatibleDedupeRestart(t *testing.T) {
	const (
		thread = "signal:" + chainTaylor
		t1     = int64(1700000000000)
		t2     = int64(1700000004000)
		tReply = int64(1700000010000)
	)
	dbPath := filepath.Join(t.TempDir(), "messages.db")
	store, err := db.New(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: thread,
		Name:           "Taylor",
		SourcePlatform: "signal",
		LastMessageTS:  tReply,
	}); err != nil {
		t.Fatal(err)
	}
	// Earlier send confirmed at t2 (shorter body so cleanup deletes it) colliding
	// with a distinct send sent at t2.
	for _, m := range []*db.Message{
		{MessageID: "signal:1700000000000", ConversationID: thread, SenderNumber: chainMe, Body: "short", TimestampMS: t2, Status: "sent", IsFromMe: true, SourcePlatform: "signal", SourceID: "1700000000000"},
		{MessageID: "signal:1700000004000", ConversationID: thread, SenderNumber: chainMe, Body: "longer newer send", TimestampMS: t2, Status: "sent", IsFromMe: true, SourcePlatform: "signal", SourceID: "1700000004000"},
		{MessageID: "signal:1700000010000", ConversationID: thread, SenderNumber: chainMe, Body: "my reply", TimestampMS: tReply, Status: "sent", IsFromMe: true, ReplyToID: "signal:1700000000000", SourcePlatform: "signal", SourceID: "1700000010000"},
	} {
		if err := store.UpsertMessage(m); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	// Reopen runs startup dedupeSignalMessages(). Because signal:1700000000000
	// carries an authoritative send timestamp different from its confirmation
	// TimestampMS (t2), it is a distinct send and must NOT be deleted as a
	// duplicate of signal:1700000004000; the reply stays linked to it and remains editable.
	store, err = db.New(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	keptEarlier, err := store.GetMessageByID("signal:1700000000000")
	if err != nil || keptEarlier == nil || keptEarlier.Body != "short" {
		t.Fatalf("distinct send with drifted confirmation time was deleted: %+v, %v", keptEarlier, err)
	}
	keptNewer, err := store.GetMessageByID("signal:1700000004000")
	if err != nil || keptNewer == nil || keptNewer.Body != "longer newer send" {
		t.Fatalf("newer send = %+v, %v", keptNewer, err)
	}
	reply, err := store.GetMessageByID("signal:1700000010000")
	if err != nil || reply == nil {
		t.Fatalf("reply after restart = %+v, %v", reply, err)
	}
	if reply.ReplyToID != "signal:1700000000000" {
		t.Fatalf("reply.ReplyToID after restart = %q, want %q", reply.ReplyToID, "signal:1700000000000")
	}

	origNow := now
	defer func() { now = origNow }()
	now = func() time.Time { return time.UnixMilli(tReply + 60_000) }

	bridge := &Bridge{
		account:   chainMe,
		connected: true,
		configDir: t.TempDir(),
		store:     store,
		logger:    zerolog.Nop(),
	}
	installDaemonCallForTest(bridge, func(_ context.Context, method string, params map[string]any) (json.RawMessage, error) {
		return json.RawMessage(`{"timestamp":1700000070000,"results":[{"recipientAddress":{"number":"+15551234567"},"type":"SUCCESS"}]}`), nil
	})
	updated, err := bridge.EditMessage(thread, "signal:1700000010000", "my edited reply")
	if err != nil {
		t.Fatalf("EditMessage after incompatible dedupe restart = %v, want nil", err)
	}
	if updated.Body != "my edited reply" || !updated.Edited {
		t.Fatalf("updated reply = %+v, want edited body", updated)
	}
}

// If an earlier send signal:T1 has its confirmation time stored as TimestampMS=T2
// and an edit targeting a missing reply sent at T2 quotes either T1 or a third
// message T0, applying the edit must not treat signal:T1 as an exact sent-time
// match for T2 and must neither self-link nor overwrite signal:T1's ReplyToID.
func TestSignalEditedReplyDoesNotSelfLinkOrAttachQuoteOnConfirmationCollision(t *testing.T) {
	const (
		thread = "signal:" + chainTaylor
		t0     = chainStart - 60_000
		t2     = chainStart + 4_000
		tEdit  = chainStart + 60_000
	)
	for _, tc := range []struct {
		name  string
		quote map[string]any
	}{
		{"quotes T1 itself", quoteOf(0, chainMe)},
		{"quotes third stored message T0", map[string]any{"id": t0, "author": chainTaylor, "authorNumber": chainTaylor, "text": "third"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := openChainBridge(t, t.TempDir())
			thirdID := "signal:" + signalIncomingSourceID(thread, chainTaylor, t0, "")
			for _, m := range []*db.Message{
				{
					MessageID:      thirdID,
					ConversationID: thread,
					SenderNumber:   chainTaylor,
					Body:           "third",
					TimestampMS:    t0,
					Status:         "received",
					SourcePlatform: "signal",
					SourceID:       strings.TrimPrefix(thirdID, "signal:"),
				},
				{
					MessageID:      "signal:1700000000000",
					ConversationID: thread,
					SenderNumber:   chainMe,
					Body:           "original send",
					TimestampMS:    t2, // confirmation time collides with missing reply's sent time
					Status:         "sent",
					IsFromMe:       true,
					SourcePlatform: "signal",
					SourceID:       "1700000000000",
				},
			} {
				if err := b.store.UpsertMessage(m); err != nil {
					t.Fatal(err)
				}
			}

			chainStep{at: tEdit - chainStart, target: t2 - chainStart, body: "edited reply", kind: "edit", mine: true, quote: tc.quote}.receive(b)

			got, err := b.store.GetMessageByID("signal:1700000000000")
			if err != nil || got == nil {
				t.Fatalf("signal:1700000000000 = %+v, %v", got, err)
			}
			if got.ReplyToID != "" {
				t.Fatalf("confirmation-colliding message gained ReplyToID = %q, want empty", got.ReplyToID)
			}
			if got.Body != "original send" || got.Edited {
				t.Fatalf("confirmation-colliding message was overwritten by edit: body=%q edited=%v, want body=%q edited=false", got.Body, got.Edited, "original send")
			}

			// Replaying T1 (whose confirmation TimestampMS drifted to T2) must
			// NOT discover or consume the missing-edit placeholder materialized
			// for T2.
			chainStep{at: 0, body: "original send", mine: true}.receive(b)
			if gotAfter, err := b.store.GetMessageByID("signal:1700000000000"); err != nil || gotAfter == nil || gotAfter.Body != "original send" || gotAfter.Edited {
				t.Fatalf("replay of drifted T1 consumed T2 placeholder: %+v, %v", gotAfter, err)
			}
			phID := "signal:" + signalMissingEditSourceID(thread, chainMe, t2)
			if keptPH, err := b.store.GetMessageByID(phID); err != nil || keptPH == nil || keptPH.Body != "edited reply" {
				t.Fatalf("T2 missing-edit placeholder disappeared after drifted T1 replay: %+v, %v", keptPH, err)
			}
		})
	}
}

// Merging a missing-edit placeholder into an outgoing message matched by
// heuristic body/timestamp dedup must never produce a self-link or overwrite
// the matched local message's own reply link with another send's quote.
func TestSignalMissingEditPlaceholderMergeRejectsSelfLink(t *testing.T) {
	const (
		thread = "signal:" + chainTaylor
		tPrev  = chainStart - 120_000
		tThird = chainStart - 60_000
		tLocal = chainStart
		tReply = chainStart + 5_000
		tEdit  = chainStart + 60_000
	)
	for _, tc := range []struct {
		name             string
		initialReplyToID string
		quote            map[string]any
		wantReplyToID    string
	}{
		{
			name:             "placeholder quoting matched local message does not self-link",
			initialReplyToID: "",
			quote:            quoteOf(0, chainMe),
			wantReplyToID:    "",
		},
		{
			name:             "placeholder quoting third message preserves heuristic match's own reply link",
			initialReplyToID: "signal:" + signalIncomingSourceID(thread, chainTaylor, tPrev, ""),
			quote:            map[string]any{"id": tThird, "author": chainTaylor, "authorNumber": chainTaylor, "text": "third"},
			wantReplyToID:    "signal:" + signalIncomingSourceID(thread, chainTaylor, tPrev, ""),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := openChainBridge(t, t.TempDir())
			prevID := "signal:" + signalIncomingSourceID(thread, chainTaylor, tPrev, "")
			thirdID := "signal:" + signalIncomingSourceID(thread, chainTaylor, tThird, "")
			localID := localOutgoingMessageID(thread, tLocal, "")
			for _, m := range []*db.Message{
				{MessageID: prevID, ConversationID: thread, SenderNumber: chainTaylor, Body: "prev", TimestampMS: tPrev, Status: "received", SourcePlatform: "signal", SourceID: strings.TrimPrefix(prevID, "signal:")},
				{MessageID: thirdID, ConversationID: thread, SenderNumber: chainTaylor, Body: "third", TimestampMS: tThird, Status: "received", SourcePlatform: "signal", SourceID: strings.TrimPrefix(thirdID, "signal:")},
				{MessageID: localID, ConversationID: thread, Body: "edited reply", TimestampMS: tLocal, Status: "sent", IsFromMe: true, ReplyToID: tc.initialReplyToID, SourcePlatform: "signal", SourceID: strings.TrimPrefix(localID, "signal:")},
			} {
				if err := b.store.UpsertMessage(m); err != nil {
					t.Fatal(err)
				}
			}

			// Outgoing edit arrives before its original reply at tReply.
			chainStep{at: tEdit - chainStart, target: tReply - chainStart, body: "edited reply", kind: "edit", mine: true, quote: tc.quote}.receive(b)

			// Original outgoing sync arrives at tReply (within 15s of tLocal)
			// with matching text, heuristically matching localID and merging the placeholder.
			chainStep{at: tReply - chainStart, body: "edited reply", mine: true}.receive(b)

			got, err := b.store.GetMessageByID(localID)
			if err != nil || got == nil {
				t.Fatalf("local outgoing row = %+v, %v", got, err)
			}
			if got.ReplyToID != tc.wantReplyToID {
				t.Fatalf("merged message ReplyToID = %q, want %q", got.ReplyToID, tc.wantReplyToID)
			}
		})
	}
}

// A live outgoing sync for the current account must not match or overwrite a
// previous account's edited numeric signal:<T> row, so quotes for the current
// account resolve to the current account's message instead of the old one.
func TestSignalLiveOutgoingSyncDoesNotHijackPreviousAccountEditedNumericRow(t *testing.T) {
	const (
		oldMe  = "+15559990000"
		thread = "signal:" + chainTaylor
		m      = int64(60_000)
	)
	b := openChainBridge(t, t.TempDir())
	numericID := "signal:1700000000000"
	if err := b.store.UpsertMessage(&db.Message{
		MessageID:      numericID,
		ConversationID: thread,
		SenderNumber:   oldMe,
		Body:           "previous account edited body",
		TimestampMS:    chainStart,
		Status:         "sent",
		IsFromMe:       true,
		Edited:         true,
		SourcePlatform: "signal",
		SourceID:       "1700000000000",
	}); err != nil {
		t.Fatal(err)
	}

	// Also seed an incoming received-only row at plain "signal:<hash>" to prove
	// the live outgoing fallback uses a disjoint "signal:<ts>:<hash>" namespace
	// and never overwrites it.
	receivedOnlyHash := signalIncomingSourceID(thread, chainMe, chainStart, "")
	receivedOnlyID := "signal:" + receivedOnlyHash
	if err := b.store.UpsertMessage(&db.Message{
		MessageID:      receivedOnlyID,
		ConversationID: thread,
		SenderNumber:   chainMe,
		Body:           "incoming received-only message",
		TimestampMS:    chainStart,
		Status:         "received",
		IsFromMe:       false,
		SourcePlatform: "signal",
		SourceID:       "received:" + receivedOnlyHash,
	}); err != nil {
		t.Fatal(err)
	}

	// Current account (chainMe) syncs an outgoing send at chainStart, then a
	// reply quotes chainMe at chainStart.
	chainStep{body: "current account message", mine: true}.receive(b)
	chainStep{at: m, body: "reply", quote: quoteOf(0, chainMe)}.receive(b)

	if receivedAfter, err := b.store.GetMessageByID(receivedOnlyID); err != nil || receivedAfter == nil ||
		receivedAfter.IsFromMe || receivedAfter.Body != "incoming received-only message" ||
		!strings.HasPrefix(receivedAfter.SourceID, "received:") {
		t.Fatalf("incoming received-only row was overwritten by live fallback: %+v, %v", receivedAfter, err)
	}

	prev, err := b.store.GetMessageByID(numericID)
	if err != nil || prev == nil {
		t.Fatalf("previous account row = %+v, %v", prev, err)
	}
	if prev.SenderNumber != oldMe || prev.Body != "previous account edited body" {
		t.Fatalf("previous account row was hijacked: %+v", prev)
	}

	messages, err := b.store.GetMessagesByConversation(thread, 20)
	if err != nil {
		t.Fatal(err)
	}
	var currentMsg *db.Message
	foundReply := false
	for _, msg := range messages {
		if msg.Body == "current account message" {
			currentMsg = msg
			continue
		}
		if msg.Body != "reply" {
			continue
		}
		foundReply = true
		quoted, err := b.store.GetMessageByID(msg.ReplyToID)
		if err != nil || quoted == nil || quoted.Body != "current account message" || quoted.MessageID == numericID {
			t.Fatalf("reply linked to %q (%+v), want current account message (not %q)", msg.ReplyToID, quoted, numericID)
		}
	}
	if currentMsg == nil {
		t.Fatal("current account message not stored")
	}
	if !foundReply {
		t.Fatal("reply not stored")
	}

	// The fallback outgoing message must remain editable via its "<ts>:<hash>" SourceID
	// (both through legacy EditMessage and through v2 SendEditRequest), while
	// attempting to edit the previous account's retained numeric row must be rejected.
	origNow := now
	defer func() { now = origNow }()
	now = func() time.Time { return time.UnixMilli(chainStart + 60_000) }
	b.account = chainMe
	b.connected = true
	var capturedEditTS int64
	installDaemonCallForTest(b, func(_ context.Context, method string, params map[string]any) (json.RawMessage, error) {
		if ts, ok := params["editTimestamp"].(int64); ok {
			capturedEditTS = ts
		}
		return json.RawMessage(`{"timestamp":1700000060000,"results":[{"recipientAddress":{"number":"+15551234567"},"type":"SUCCESS"}]}`), nil
	})
	if _, err := b.EditMessage(thread, numericID, "hijack previous account"); !errors.Is(err, ErrEditNotEditable) {
		t.Fatalf("EditMessage on previous account row = %v, want ErrEditNotEditable", err)
	}
	if prevAfter, err := b.store.GetMessageByID(numericID); err != nil || prevAfter == nil || prevAfter.Body != "previous account edited body" {
		t.Fatalf("previous account row after rejected edit = %+v, %v", prevAfter, err)
	}
	if capturedEditTS != 0 {
		t.Fatalf("rejected cross-account edit dispatched RPC editTimestamp=%d", capturedEditTS)
	}

	updated, err := b.EditMessage(thread, currentMsg.MessageID, "current account edited")
	if err != nil {
		t.Fatalf("EditMessage on fallback outgoing message = %v, want nil", err)
	}
	if updated.Body != "current account edited" || !updated.Edited || capturedEditTS != chainStart {
		t.Fatalf("updated fallback message = %+v, capturedEditTS=%d", updated, capturedEditTS)
	}

	// Migrated v2 path forwards the composite SourceID directly to SendEditRequest,
	// which must verify ownership of the fallback hash and reject wrong accounts
	// or wrong conversations.
	capturedEditTS = 0
	if _, err := b.SendEditRequest(thread, currentMsg.SourceID, "edited via v2", ReplyTarget{}); err != nil {
		t.Fatalf("SendEditRequest(fallback SourceID=%q) = %v, want nil", currentMsg.SourceID, err)
	}
	if capturedEditTS != chainStart {
		t.Fatalf("v2 SendEditRequest editTimestamp = %d, want %d", capturedEditTS, chainStart)
	}
	capturedEditTS = 0
	if _, err := b.SendEditRequest("signal:+15558887777", currentMsg.SourceID, "wrong chat", ReplyTarget{}); !errors.Is(err, ErrEditNotEditable) {
		t.Fatalf("SendEditRequest(wrong chat) = %v, want ErrEditNotEditable", err)
	}
	b.mu.Lock()
	b.account = oldMe
	b.mu.Unlock()
	if _, err := b.SendEditRequest(thread, currentMsg.SourceID, "wrong account", ReplyTarget{}); !errors.Is(err, ErrEditNotEditable) {
		t.Fatalf("SendEditRequest(wrong account) = %v, want ErrEditNotEditable", err)
	}
	// Even for a bare numeric target, SendEditRequestForAuthor must reject when
	// the active bridge account switched away from the validated expectedAuthor.
	if _, err := b.SendEditRequestForAuthor(thread, fmt.Sprintf("%d", chainStart), chainMe, "switched account numeric", ReplyTarget{}); !errors.Is(err, ErrEditNotEditable) {
		t.Fatalf("SendEditRequestForAuthor(switched account) = %v, want ErrEditNotEditable", err)
	}
	if capturedEditTS != 0 {
		t.Fatalf("rejected fallback SendEditRequest dispatched RPC editTimestamp=%d", capturedEditTS)
	}
	b.mu.Lock()
	b.account = chainMe
	b.mu.Unlock()

	// Outbound reactions and quotes must verify fallback ownership against
	// (conversationID, account) and reject wrong chats, wrong accounts, and
	// legacy "signal:" prefixes.
	args, err := ReactionTargetArgsForConversation(thread, ReactionTarget{RemoteID: currentMsg.SourceID, Outgoing: true}, chainMe)
	if err != nil {
		t.Fatalf("ReactionTargetArgsForConversation(fallback SourceID=%q) = %v, want nil", currentMsg.SourceID, err)
	}
	if strings.Join(args, " ") != "-a "+chainMe+" -t 1700000000000" {
		t.Fatalf("ReactionTargetArgsForConversation(fallback) = %q, want -a %s -t 1700000000000", args, chainMe)
	}
	for _, bad := range []struct {
		name   string
		conv   string
		acct   string
		remote string
	}{
		{"wrong chat", "signal:+15558887777", chainMe, currentMsg.SourceID},
		{"wrong account", thread, oldMe, currentMsg.SourceID},
		{"malformed fallback", thread, chainMe, "1700000000000:notahash"},
		{"legacy signal prefix", thread, chainMe, "signal:1700000000000"},
	} {
		if _, err := ReactionTargetArgsForConversation(bad.conv, ReactionTarget{RemoteID: bad.remote, Outgoing: true}, bad.acct); err == nil {
			t.Fatalf("ReactionTargetArgsForConversation(%s) succeeded, want error", bad.name)
		}
	}

	sentAt := time.UnixMilli(chainStart)
	quoteArgs, err := QuoteArgsForConversation(thread, ReplyTarget{RemoteID: currentMsg.SourceID, Outgoing: true, SentAt: sentAt, Text: "quoted"}, chainMe, nil)
	if err != nil {
		t.Fatalf("QuoteArgsForConversation(fallback) = %v, want nil", err)
	}
	if strings.Join(quoteArgs, " ") != "--quote-timestamp 1700000000000 --quote-author "+chainMe+" --quote-message quoted" {
		t.Fatalf("QuoteArgsForConversation(fallback) = %q", quoteArgs)
	}
	if _, err := QuoteArgsForConversation("signal:+15558887777", ReplyTarget{RemoteID: currentMsg.SourceID, Outgoing: true, SentAt: sentAt, Text: "quoted"}, chainMe, nil); err == nil {
		t.Fatal("QuoteArgsForConversation(wrong chat) succeeded, want error")
	}
	if _, err := QuoteArgsForConversation(thread, ReplyTarget{RemoteID: currentMsg.SourceID, Outgoing: true, SentAt: sentAt, Text: "quoted"}, oldMe, nil); err == nil {
		t.Fatal("QuoteArgsForConversation(wrong account) succeeded, want error")
	}

	// Legacy store quote lookup (SentAt zero, resolved via signalQuoteSpec)
	// must also enforce fallback ownership on (conversationID, account), and
	// quoting the previous account's displaced numeric row must retain oldMe as
	// quoteAuthor rather than naming chainMe.
	var capturedQuoteTS int64
	var capturedQuoteAuthor string
	installDaemonCallForTest(b, func(_ context.Context, method string, params map[string]any) (json.RawMessage, error) {
		if method == "send" {
			if ts, ok := params["quoteTimestamp"].(int64); ok {
				capturedQuoteTS = ts
			}
			if author, ok := params["quoteAuthor"].(string); ok {
				capturedQuoteAuthor = author
			}
		}
		return json.RawMessage(`{"timestamp":1700000010000,"results":[{"recipientAddress":{"number":"+15551234567"},"type":"SUCCESS"}]}`), nil
	})
	if _, err := b.SendTextRequest(thread, "replying to fallback", ReplyTarget{RemoteID: currentMsg.MessageID}); err != nil {
		t.Fatalf("SendTextRequest(legacy fallback quote) = %v, want nil", err)
	}
	if capturedQuoteTS != chainStart || capturedQuoteAuthor != chainMe {
		t.Fatalf("legacy fallback quote params = (%d, %q), want (%d, %q)", capturedQuoteTS, capturedQuoteAuthor, chainStart, chainMe)
	}
	capturedQuoteTS, capturedQuoteAuthor = 0, ""
	if _, err := b.SendTextRequest(thread, "replying to displaced numeric", ReplyTarget{RemoteID: numericID}); err != nil {
		t.Fatalf("SendTextRequest(displaced numeric quote) = %v, want nil", err)
	}
	if capturedQuoteTS != chainStart || capturedQuoteAuthor != oldMe {
		t.Fatalf("displaced numeric quote params = (%d, %q), want (%d, %q)", capturedQuoteTS, capturedQuoteAuthor, chainStart, oldMe)
	}
	// Even when the displaced numeric row's TimestampMS drifted from its send
	// timestamp, legacy quoting must use the authoritative send timestamp and oldMe.
	const driftedTS = chainStart + 4_500
	driftedID := "signal:1700000003000"
	if err := b.store.UpsertMessage(&db.Message{
		MessageID: driftedID, ConversationID: thread, SenderNumber: oldMe,
		Body: "drifted old numeric", TimestampMS: driftedTS, Status: "sent",
		IsFromMe: true, SourcePlatform: "signal", SourceID: "1700000003000",
	}); err != nil {
		t.Fatal(err)
	}
	capturedQuoteTS, capturedQuoteAuthor = 0, ""
	if _, err := b.SendTextRequest(thread, "replying to drifted numeric", ReplyTarget{RemoteID: driftedID}); err != nil {
		t.Fatalf("SendTextRequest(drifted displaced numeric) = %v, want nil", err)
	}
	if capturedQuoteTS != 1700000003000 || capturedQuoteAuthor != oldMe {
		t.Fatalf("drifted displaced numeric quote = (%d, %q), want (1700000003000, %q)", capturedQuoteTS, capturedQuoteAuthor, oldMe)
	}
	// A displaced Desktop local row must also retain oldMe as quoteAuthor.
	displacedLocalID := localOutgoingMessageID(thread, chainStart+4_000, "")
	if err := b.store.UpsertMessage(&db.Message{
		MessageID: displacedLocalID, ConversationID: thread, SenderNumber: oldMe,
		Body: "old desktop local", TimestampMS: chainStart + 4_000, Status: "sent",
		IsFromMe: true, SourcePlatform: "signal", SourceID: strings.TrimPrefix(displacedLocalID, "signal:"),
	}); err != nil {
		t.Fatal(err)
	}
	capturedQuoteTS, capturedQuoteAuthor = 0, ""
	if _, err := b.SendTextRequest(thread, "replying to displaced local", ReplyTarget{RemoteID: displacedLocalID}); err != nil {
		t.Fatalf("SendTextRequest(displaced local quote) = %v, want nil", err)
	}
	if capturedQuoteTS != chainStart+4_000 || capturedQuoteAuthor != oldMe {
		t.Fatalf("displaced local quote = (%d, %q), want (%d, %q)", capturedQuoteTS, capturedQuoteAuthor, chainStart+4_000, oldMe)
	}
	capturedQuoteTS = 0
	if _, err := b.SendTextRequest("signal:+15558887777", "wrong chat quote", ReplyTarget{RemoteID: currentMsg.MessageID}); err == nil {
		t.Fatal("SendTextRequest(legacy fallback quote in wrong chat) succeeded, want error")
	}
	// Switching to oldMe: quoting chainMe's positively attributed & hash-verified
	// composite fallback resolves as a displaced non-self quote naming chainMe,
	// whereas an unattributed or mismatched-author fallback must be rejected.
	b.mu.Lock()
	b.account = oldMe
	b.mu.Unlock()
	capturedQuoteTS, capturedQuoteAuthor = 0, ""
	if _, err := b.SendTextRequest(thread, "displaced verified fallback quote", ReplyTarget{RemoteID: currentMsg.MessageID}); err != nil {
		t.Fatalf("SendTextRequest(displaced verified fallback quote) = %v, want nil", err)
	}
	if capturedQuoteTS != chainStart || capturedQuoteAuthor != chainMe {
		t.Fatalf("displaced verified fallback quote = (%d, %q), want (%d, %q)", capturedQuoteTS, capturedQuoteAuthor, chainStart, chainMe)
	}
	unattribSrc := fmt.Sprintf("%d:%s", chainStart+6_000, signalIncomingSourceID(thread, chainMe, chainStart+6_000, ""))
	unattribID := "signal:" + unattribSrc
	if err := b.store.UpsertMessage(&db.Message{
		MessageID: unattribID, ConversationID: thread, SenderNumber: "",
		Body: "unattributed fallback", TimestampMS: chainStart + 6_000, Status: "sent",
		IsFromMe: true, SourcePlatform: "signal", SourceID: unattribSrc,
	}); err != nil {
		t.Fatal(err)
	}
	capturedQuoteTS = 0
	if _, err := b.SendTextRequest(thread, "unattributed wrong account quote", ReplyTarget{RemoteID: unattribID}); err == nil {
		t.Fatal("SendTextRequest(unattributed fallback under wrong account) succeeded, want error")
	}
	if capturedQuoteTS != 0 {
		t.Fatalf("rejected unattributed fallback quote dispatched RPC quoteTimestamp=%d", capturedQuoteTS)
	}
	mismatchSrc := fmt.Sprintf("%d:%s", chainStart+7_000, signalIncomingSourceID(thread, chainMe, chainStart+7_000, ""))
	mismatchID := "signal:" + mismatchSrc
	if err := b.store.UpsertMessage(&db.Message{
		MessageID: mismatchID, ConversationID: thread, SenderNumber: oldMe,
		Body: "mismatched fallback", TimestampMS: chainStart + 7_000, Status: "sent",
		IsFromMe: true, SourcePlatform: "signal", SourceID: mismatchSrc,
	}); err != nil {
		t.Fatal(err)
	}
	capturedQuoteTS = 0
	if _, err := b.SendTextRequest(thread, "mismatched author fallback quote", ReplyTarget{RemoteID: mismatchID}); err == nil {
		t.Fatal("SendTextRequest(mismatched-author fallback) succeeded, want error")
	}
	if capturedQuoteTS != 0 {
		t.Fatalf("rejected mismatched-author fallback quote dispatched RPC quoteTimestamp=%d", capturedQuoteTS)
	}
	b.mu.Lock()
	b.account = chainMe
	b.mu.Unlock()

	// Exact live replay must repair a dangling legacy ReplyToID when the quoted
	// target is now present in the conversation.
	const parentTS = chainStart + 10_000
	const childTS = chainStart + 20_000
	parentID := "signal:1700000010000"
	childID := "signal:1700000020000"
	if err := b.store.UpsertMessage(&db.Message{
		MessageID: parentID, ConversationID: thread, SenderNumber: chainMe,
		Body: "real parent", TimestampMS: parentTS, Status: "sent",
		IsFromMe: true, SourcePlatform: "signal", SourceID: "1700000010000",
	}); err != nil {
		t.Fatal(err)
	}
	if err := b.store.UpsertMessage(&db.Message{
		MessageID: childID, ConversationID: thread, SenderNumber: chainMe,
		Body: "child with dangling link", TimestampMS: childTS, Status: "sent",
		IsFromMe: true, ReplyToID: "signal:deadbeefdeadbeefdeadbeefdeadbeefdeadbeef",
		SourcePlatform: "signal", SourceID: "1700000020000",
	}); err != nil {
		t.Fatal(err)
	}
	chainStep{at: 20_000, body: "child with dangling link", mine: true, quote: quoteOf(10_000, chainMe)}.receive(b)
	repaired, err := b.store.GetMessageByID(childID)
	if err != nil || repaired == nil {
		t.Fatalf("repaired child row = %+v, %v", repaired, err)
	}
	if repaired.ReplyToID != parentID {
		t.Fatalf("exact live replay did not repair dangling ReplyToID: got %q, want %q", repaired.ReplyToID, parentID)
	}

	// P0: After a numeric ownership conflict (e.g. unresolvable ACI), live sync
	// must bypass the 15-second body heuristic so an unrelated senderless local
	// "[Photo]" row never has its attachment overwritten.
	const photoTS = chainStart + 30_000
	photoNumericID := "signal:1700000030000"
	photoLocalID := localOutgoingMessageID(thread, photoTS-2_000, "")
	if err := b.store.UpsertMessage(&db.Message{
		MessageID: photoNumericID, ConversationID: thread, SenderNumber: "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee",
		Body: "[Photo]", TimestampMS: photoTS, Status: "sent",
		IsFromMe: true, SourcePlatform: "signal", SourceID: "1700000030000",
	}); err != nil {
		t.Fatal(err)
	}
	if err := b.store.UpsertMessage(&db.Message{
		MessageID: photoLocalID, ConversationID: thread, SenderNumber: "",
		Body: "[Photo]", MediaID: "signalatt:keep-photo-1", TimestampMS: photoTS - 2_000, Status: "sent",
		IsFromMe: true, SourcePlatform: "signal", SourceID: strings.TrimPrefix(photoLocalID, "signal:"),
	}); err != nil {
		t.Fatal(err)
	}
	chainStep{at: 30_000, body: "[Photo]", mine: true}.receive(b)
	keptLocalPhoto, err := b.store.GetMessageByID(photoLocalID)
	if err != nil || keptLocalPhoto == nil || keptLocalPhoto.MediaID != "signalatt:keep-photo-1" {
		t.Fatalf("senderless local [Photo] row was overwritten after numeric conflict: %+v, %v", keptLocalPhoto, err)
	}
	wantPhotoFallbackID := "signal:1700000030000:" + signalIncomingSourceID(thread, chainMe, photoTS, "")
	if gotFB, err := b.store.GetMessageByID(wantPhotoFallbackID); err != nil || gotFB == nil {
		t.Fatalf("expected account-specific fallback %q after numeric conflict, got %+v, %v", wantPhotoFallbackID, gotFB, err)
	}

	// Quote resolution must prefer the verified account-specific composite
	// fallback over a senderless local:<hash> alias at the same timestamp.
	senderlessLocalAtPhoto := localOutgoingMessageID(thread, photoTS, "")
	if err := b.store.UpsertMessage(&db.Message{
		MessageID: senderlessLocalAtPhoto, ConversationID: thread, SenderNumber: "",
		Body: "senderless local at same ts", TimestampMS: photoTS, Status: "sent",
		IsFromMe: true, SourcePlatform: "signal", SourceID: strings.TrimPrefix(senderlessLocalAtPhoto, "signal:"),
	}); err != nil {
		t.Fatal(err)
	}
	chainStep{at: 35_000, body: "reply to fallback not senderless local", quote: quoteOf(30_000, chainMe)}.receive(b)
	var replyToFB *db.Message
	allMsgs, err := b.store.GetMessagesByConversation(thread, 50)
	if err != nil {
		t.Fatal(err)
	}
	for _, msg := range allMsgs {
		if msg.Body == "reply to fallback not senderless local" {
			replyToFB = msg
			break
		}
	}
	if replyToFB == nil || replyToFB.ReplyToID != wantPhotoFallbackID {
		t.Fatalf("quote picked %+v, want ReplyToID=%q (not senderless local %q)", replyToFB, wantPhotoFallbackID, senderlessLocalAtPhoto)
	}

	// Before the current account's fallback arrives, a senderless local alias
	// must NOT capture a quote when another account owns the numeric row.
	const preFallbackTS = chainStart + 40_000
	preFallbackNumericID := "signal:1700000040000"
	preFallbackLocalID := localOutgoingMessageID(thread, preFallbackTS, "")
	if err := b.store.UpsertMessage(&db.Message{
		MessageID: preFallbackNumericID, ConversationID: thread, SenderNumber: oldMe,
		Body: "oldMe numeric before fallback", TimestampMS: preFallbackTS, Status: "sent",
		IsFromMe: true, SourcePlatform: "signal", SourceID: "1700000040000",
	}); err != nil {
		t.Fatal(err)
	}
	if err := b.store.UpsertMessage(&db.Message{
		MessageID: preFallbackLocalID, ConversationID: thread, SenderNumber: "",
		Body: "senderless local before fallback", TimestampMS: preFallbackTS, Status: "sent",
		IsFromMe: true, SourcePlatform: "signal", SourceID: strings.TrimPrefix(preFallbackLocalID, "signal:"),
	}); err != nil {
		t.Fatal(err)
	}
	chainStep{at: 45_000, body: "early reply before fallback", mine: true, quote: quoteOf(40_000, chainMe)}.receive(b)
	earlyReply, err := b.store.GetMessageByID("signal:1700000045000")
	if err != nil || earlyReply == nil {
		t.Fatalf("earlyReply = %+v, %v", earlyReply, err)
	}
	if earlyReply.ReplyToID != "" {
		t.Fatalf("earlyReply linked to %q before fallback arrived, want empty", earlyReply.ReplyToID)
	}
	// Once chainMe's fallback arrives and the reply replays, it links to the verified fallback.
	chainStep{at: 40_000, body: "chainMe late fallback", mine: true}.receive(b)
	chainStep{at: 45_000, body: "early reply before fallback", mine: true, quote: quoteOf(40_000, chainMe)}.receive(b)
	wantLateFB := "signal:1700000040000:" + signalIncomingSourceID(thread, chainMe, preFallbackTS, "")
	if repairedEarly, err := b.store.GetMessageByID("signal:1700000045000"); err != nil || repairedEarly == nil || repairedEarly.ReplyToID != wantLateFB {
		t.Fatalf("repairedEarly = %+v, %v; want ReplyToID=%q", repairedEarly, err, wantLateFB)
	}

	// When another chat owns the numeric slot, live sync must still match an
	// exact deterministic Desktop local row with positive account ownership
	// (preserving its usable signallocal: photo reference).
	const ownedPhotoTS = chainStart + 50_000
	otherChatPhotoID := "signal:1700000050000"
	ownedLocalPhotoID := localOutgoingMessageID(thread, ownedPhotoTS, "")
	if err := b.store.UpsertMessage(&db.Message{
		MessageID: otherChatPhotoID, ConversationID: "signal:+15558887777", SenderNumber: chainMe,
		Body: "[Photo]", TimestampMS: ownedPhotoTS, Status: "sent",
		IsFromMe: true, SourcePlatform: "signal", SourceID: "1700000050000",
	}); err != nil {
		t.Fatal(err)
	}
	if err := b.store.UpsertMessage(&db.Message{
		MessageID: ownedLocalPhotoID, ConversationID: thread, SenderNumber: chainMe,
		Body: "[Photo]", MediaID: "signallocal:keep-desktop-photo", TimestampMS: ownedPhotoTS, Status: "sent",
		IsFromMe: true, SourcePlatform: "signal", SourceID: strings.TrimPrefix(ownedLocalPhotoID, "signal:"),
	}); err != nil {
		t.Fatal(err)
	}
	chainStep{at: 50_000, body: "[Photo]", mine: true}.receive(b)
	if keptOwned, err := b.store.GetMessageByID(ownedLocalPhotoID); err != nil || keptOwned == nil || keptOwned.MediaID != "signallocal:keep-desktop-photo" {
		t.Fatalf("verified Desktop local photo was not preserved: %+v, %v", keptOwned, err)
	}
	unwantedPhotoFB := "signal:1700000050000:" + signalIncomingSourceID(thread, chainMe, ownedPhotoTS, "")
	if dupFB, err := b.store.GetMessageByID(unwantedPhotoFB); err != nil || dupFB != nil {
		t.Fatalf("unexpected duplicate composite fallback %q alongside verified Desktop local row: %+v, %v", unwantedPhotoFB, dupFB, err)
	}

	// Cross-chat numeric conflict must also reject a senderless local alias
	// before the verified fallback arrives.
	const crossChatTS = chainStart + 55_000
	if err := b.store.UpsertMessage(&db.Message{
		MessageID: "signal:1700000055000", ConversationID: "signal:+15558887777", SenderNumber: oldMe,
		Body: "other chat numeric", TimestampMS: crossChatTS, Status: "sent",
		IsFromMe: true, SourcePlatform: "signal", SourceID: "1700000055000",
	}); err != nil {
		t.Fatal(err)
	}
	crossChatLocalID := localOutgoingMessageID(thread, crossChatTS, "")
	if err := b.store.UpsertMessage(&db.Message{
		MessageID: crossChatLocalID, ConversationID: thread, SenderNumber: "",
		Body: "senderless local on cross-chat conflict", TimestampMS: crossChatTS, Status: "sent",
		IsFromMe: true, SourcePlatform: "signal", SourceID: strings.TrimPrefix(crossChatLocalID, "signal:"),
	}); err != nil {
		t.Fatal(err)
	}
	chainStep{at: 56_000, body: "early cross-chat reply", mine: true, quote: quoteOf(55_000, chainMe)}.receive(b)
	if earlyCross, err := b.store.GetMessageByID("signal:1700000056000"); err != nil || earlyCross == nil || earlyCross.ReplyToID != "" {
		t.Fatalf("earlyCross = %+v, %v; want empty ReplyToID on cross-chat numeric conflict", earlyCross, err)
	}

	// Verified ACI alias: live replay, outbound quotes, and live edits under
	// chainMe (phone number) must match an existing ACI-hashed fallback and
	// ACI-sender row without duplicating or mis-targeting a nearby message.
	const myACI = "99999999-8888-7777-6666-555555555555"
	b.mu.Lock()
	if b.contactByACI == nil {
		b.contactByACI = map[string]string{}
	}
	b.contactByACI[myACI] = chainMe
	b.mu.Unlock()
	const aciTS = chainStart + 70_000
	aciHash := signalIncomingSourceID(thread, myACI, aciTS, "")
	aciSource := "1700000070000:" + aciHash
	aciFBID := "signal:" + aciSource
	if err := b.store.UpsertMessage(&db.Message{
		MessageID: "signal:1700000070000", ConversationID: thread, SenderNumber: oldMe,
		Body: "oldMe numeric at aciTS", TimestampMS: aciTS, Status: "sent",
		IsFromMe: true, SourcePlatform: "signal", SourceID: "1700000070000",
	}); err != nil {
		t.Fatal(err)
	}
	if err := b.store.UpsertMessage(&db.Message{
		MessageID: aciFBID, ConversationID: thread, SenderNumber: myACI,
		Body: "aci fallback original", TimestampMS: aciTS, Status: "sent",
		IsFromMe: true, SourcePlatform: "signal", SourceID: aciSource,
	}); err != nil {
		t.Fatal(err)
	}
	nearbyID := "signal:1700000072000"
	if err := b.store.UpsertMessage(&db.Message{
		MessageID: nearbyID, ConversationID: thread, SenderNumber: chainMe,
		Body: "nearby unrelated message", TimestampMS: aciTS + 2_000, Status: "sent",
		IsFromMe: true, SourcePlatform: "signal", SourceID: "1700000072000",
	}); err != nil {
		t.Fatal(err)
	}
	// Live edit BEFORE replay: verify aciFBID still carries SenderNumber==myACI
	// right before the edit so alias-aware edit matching is exercised directly,
	// editing aciFBID rather than nearbyID.
	if preEdit, err := b.store.GetMessageByID(aciFBID); err != nil || preEdit == nil || preEdit.SenderNumber != myACI {
		t.Fatalf("pre-edit ACI fallback = %+v, %v; want SenderNumber=%q", preEdit, err, myACI)
	}
	chainStep{at: 75_000, target: 70_000, kind: "edit", body: "aci fallback edited", mine: true}.receive(b)
	if editedACI, err := b.store.GetMessageByID(aciFBID); err != nil || editedACI == nil || editedACI.Body != "aci fallback edited" {
		t.Fatalf("ACI fallback after alias-aware edit = %+v, %v", editedACI, err)
	}
	if untouchedNearby, err := b.store.GetMessageByID(nearbyID); err != nil || untouchedNearby == nil || untouchedNearby.Body != "nearby unrelated message" {
		t.Fatalf("nearby message was overwritten by edit of ACI row: %+v, %v", untouchedNearby, err)
	}
	// Live replay converges onto aciFBID without creating a phone-hashed duplicate.
	chainStep{at: 70_000, body: "aci fallback replayed", mine: true}.receive(b)
	phoneDup := "signal:1700000070000:" + signalIncomingSourceID(thread, chainMe, aciTS, "")
	if dup, err := b.store.GetMessageByID(phoneDup); err != nil || dup != nil {
		t.Fatalf("live replay created duplicate phone fallback %q alongside %q: %+v, %v", phoneDup, aciFBID, dup, err)
	}
	// Outbound quote of aciFBID succeeds under chainMe.
	capturedQuoteTS, capturedQuoteAuthor = 0, ""
	if _, err := b.SendTextRequest(thread, "quoting aci fallback", ReplyTarget{RemoteID: aciFBID}); err != nil {
		t.Fatalf("SendTextRequest(ACI fallback quote) = %v, want nil", err)
	}
	if capturedQuoteTS != aciTS || capturedQuoteAuthor != chainMe {
		t.Fatalf("ACI fallback quote = (%d, %q), want (%d, %q)", capturedQuoteTS, capturedQuoteAuthor, aciTS, chainMe)
	}

	// Authoritative send ID priority over nearby timestamp proximity: an edit
	// targeting T where signal:T has confirmation drift T+4s must update
	// signal:T, NOT closer unrelated rows at T+2s (both same raw phone sender
	// and ACI sender).
	const driftT = chainStart + 80_000
	driftNumericID := "signal:1700000080000"
	closerSamePhoneID := localOutgoingMessageID(thread, driftT+2_000, "")
	closerACILocalID := localOutgoingMessageID(thread, driftT+2_500, "")
	if err := b.store.UpsertMessage(&db.Message{
		MessageID: driftNumericID, ConversationID: thread, SenderNumber: chainMe,
		Body: "intended drifted send", TimestampMS: driftT + 4_000, Status: "sent",
		IsFromMe: true, SourcePlatform: "signal", SourceID: "1700000080000",
	}); err != nil {
		t.Fatal(err)
	}
	if err := b.store.UpsertMessage(&db.Message{
		MessageID: closerSamePhoneID, ConversationID: thread, SenderNumber: chainMe,
		Body: "unrelated closer same-phone local", TimestampMS: driftT + 2_000, Status: "sent",
		IsFromMe: true, SourcePlatform: "signal", SourceID: strings.TrimPrefix(closerSamePhoneID, "signal:"),
	}); err != nil {
		t.Fatal(err)
	}
	if err := b.store.UpsertMessage(&db.Message{
		MessageID: closerACILocalID, ConversationID: thread, SenderNumber: myACI,
		Body: "unrelated closer ACI local", TimestampMS: driftT + 2_500, Status: "sent",
		IsFromMe: true, SourcePlatform: "signal", SourceID: strings.TrimPrefix(closerACILocalID, "signal:"),
	}); err != nil {
		t.Fatal(err)
	}
	chainStep{at: 86_000, target: 80_000, kind: "edit", body: "intended drifted edited", mine: true}.receive(b)
	if gotIntended, err := b.store.GetMessageByID(driftNumericID); err != nil || gotIntended == nil || gotIntended.Body != "intended drifted edited" {
		t.Fatalf("drifted send row = %+v, %v; want edited body", gotIntended, err)
	}
	if gotSamePhone, err := b.store.GetMessageByID(closerSamePhoneID); err != nil || gotSamePhone == nil || gotSamePhone.Body != "unrelated closer same-phone local" || gotSamePhone.Edited {
		t.Fatalf("unrelated closer same-phone local row was overwritten: %+v, %v", gotSamePhone, err)
	}
	if gotCloser, err := b.store.GetMessageByID(closerACILocalID); err != nil || gotCloser == nil || gotCloser.Body != "unrelated closer ACI local" || gotCloser.Edited {
		t.Fatalf("unrelated closer ACI local row was overwritten: %+v, %v", gotCloser, err)
	}

	// Senderless outbox message signal:T confirmed at T+4s alongside a closer
	// normalized same-phone Desktop row at T+2s: edit targeting T must update
	// the verified senderless outbox row, NOT overwrite the closer Desktop row.
	const outboxT = chainStart + 90_000
	outboxID := "signal:1700000090000"
	closerDesktopID := localOutgoingMessageID(thread, outboxT+2_000, "")
	if err := b.store.UpsertMessage(&db.Message{
		MessageID: outboxID, ConversationID: thread, SenderNumber: "",
		Body: "senderless outbox send", TimestampMS: outboxT + 4_000, Status: "sent",
		IsFromMe: true, SourcePlatform: "signal", SourceID: "1700000090000",
	}); err != nil {
		t.Fatal(err)
	}
	if err := b.store.UpsertMessage(&db.Message{
		MessageID: closerDesktopID, ConversationID: thread, SenderNumber: chainMe,
		Body: "unrelated desktop msg", TimestampMS: outboxT + 2_000, Status: "sent",
		IsFromMe: true, SourcePlatform: "signal", SourceID: strings.TrimPrefix(closerDesktopID, "signal:"),
	}); err != nil {
		t.Fatal(err)
	}
	chainStep{at: 96_000, target: 90_000, kind: "edit", body: "senderless outbox edited", mine: true}.receive(b)
	if gotOutbox, err := b.store.GetMessageByID(outboxID); err != nil || gotOutbox == nil || gotOutbox.Body != "senderless outbox edited" {
		t.Fatalf("senderless outbox row = %+v, %v; want edited body", gotOutbox, err)
	}
	if gotDesktop, err := b.store.GetMessageByID(closerDesktopID); err != nil || gotDesktop == nil || gotDesktop.Body != "unrelated desktop msg" || gotDesktop.Edited {
		t.Fatalf("unrelated closer desktop row was overwritten instead of senderless outbox row: %+v, %v", gotDesktop, err)
	}

	// Second chained edit targeting E=96_000 on the still-senderless outbox row
	// must hit the edit-time match on outboxID, NOT overwrite a closer Desktop
	// message at E+2s.
	closerAfterFirstEditID := localOutgoingMessageID(thread, outboxT+8_000, "")
	if err := b.store.UpsertMessage(&db.Message{
		MessageID: closerAfterFirstEditID, ConversationID: thread, SenderNumber: chainMe,
		Body: "unrelated desktop near E", TimestampMS: outboxT + 8_000, Status: "sent",
		IsFromMe: true, SourcePlatform: "signal", SourceID: strings.TrimPrefix(closerAfterFirstEditID, "signal:"),
	}); err != nil {
		t.Fatal(err)
	}
	chainStep{at: 102_000, target: 96_000, kind: "edit", body: "senderless outbox edited twice", mine: true}.receive(b)
	if gotOutbox2, err := b.store.GetMessageByID(outboxID); err != nil || gotOutbox2 == nil || gotOutbox2.Body != "senderless outbox edited twice" {
		t.Fatalf("senderless outbox after second edit = %+v, %v", gotOutbox2, err)
	}
	if gotNearE, err := b.store.GetMessageByID(closerAfterFirstEditID); err != nil || gotNearE == nil || gotNearE.Body != "unrelated desktop near E" || gotNearE.Edited {
		t.Fatalf("unrelated desktop row near E was overwritten by second edit: %+v, %v", gotNearE, err)
	}

	// Live replay with incomplete alias cache: an existing ACI-hashed composite
	// fallback whose SenderNumber was normalized to chainMe must be matched in
	// place without duplicating, even when contactByACI lacks that ACI.
	const uncachedACITS = chainStart + 110_000
	const uncachedACI = "11111111-aaaa-bbbb-cccc-222222222222"
	uncachedSource := "1700000110000:" + signalIncomingSourceID(thread, uncachedACI, uncachedACITS, "")
	uncachedFBID := "signal:" + uncachedSource
	if err := b.store.UpsertMessage(&db.Message{
		MessageID: "signal:1700000110000", ConversationID: thread, SenderNumber: oldMe,
		Body: "oldMe at uncachedACITS", TimestampMS: uncachedACITS, Status: "sent",
		IsFromMe: true, SourcePlatform: "signal", SourceID: "1700000110000",
	}); err != nil {
		t.Fatal(err)
	}
	if err := b.store.UpsertMessage(&db.Message{
		MessageID: uncachedFBID, ConversationID: thread, SenderNumber: chainMe,
		Body: "normalized ACI fallback", TimestampMS: uncachedACITS, Status: "sent",
		IsFromMe: true, SourcePlatform: "signal", SourceID: uncachedSource,
	}); err != nil {
		t.Fatal(err)
	}
	chainStep{at: 110_000, body: "original unedited replay", mine: true}.receive(b)
	uncachedPhoneDup := "signal:1700000110000:" + signalIncomingSourceID(thread, chainMe, uncachedACITS, "")
	if dup, err := b.store.GetMessageByID(uncachedPhoneDup); err != nil || dup != nil {
		t.Fatalf("live replay with incomplete alias cache duplicated %q alongside %q: %+v, %v", uncachedPhoneDup, uncachedFBID, dup, err)
	}
	// Composite fallback replay must preserve existing non-placeholder Desktop
	// edited text instead of overwriting it with the original replay body.
	if gotNorm, err := b.store.GetMessageByID(uncachedFBID); err != nil || gotNorm == nil || gotNorm.Body != "normalized ACI fallback" {
		t.Fatalf("normalized ACI fallback after replay = %+v, %v; want preserved text", gotNorm, err)
	}
	// Incoming phone-number-only quotes still resolve the uniquely owned
	// normalized ACI fallback, while outbound quotes require verified alias
	// provenance before dispatching an ACI-hashed composite fallback.
	chainStep{
		at:    115_000,
		body:  "reply quoting uncached ACI fallback",
		quote: map[string]any{"id": uncachedACITS, "author": chainMe, "authorNumber": chainMe, "text": "normalized ACI fallback"},
	}.receive(b)
	incomingQuoteReplyID := "signal:" + signalIncomingSourceID(thread, chainTaylor, chainStart+115_000, "")
	if gotReply, err := b.store.GetMessageByID(incomingQuoteReplyID); err != nil || gotReply == nil || gotReply.ReplyToID != uncachedFBID {
		t.Fatalf("incoming phone-only quote ReplyToID = %+v, %v; want %q", gotReply, err, uncachedFBID)
	}
	if _, err := b.signalQuoteSpec(thread, uncachedFBID, chainMe); err == nil {
		t.Fatal("signalQuoteSpec(unverified uncached ACI fallback) succeeded, want error until alias provenance is verified")
	}
	b.mu.Lock()
	// Isolate the contact cache for uncachedACI so an earlier test ACI for
	// chainMe does not make the phone <-> ACI mapping ambiguous.
	b.contactByACI = map[string]string{uncachedACI: chainMe}
	b.mu.Unlock()
	if spec, err := b.signalQuoteSpec(thread, uncachedFBID, chainMe); err != nil || spec.timestampMS != uncachedACITS || spec.author != chainMe {
		t.Fatalf("signalQuoteSpec(verified ACI fallback) = (%+v, %v), want timestamp=%d author=%q", spec, err, uncachedACITS, chainMe)
	}
	if spec, err := b.replyQuoteSpec(thread, ReplyTarget{
		RemoteID: uncachedSource,
		AuthorID: chainMe,
		SentAt:   time.UnixMilli(uncachedACITS),
		Text:     "normalized ACI fallback",
	}, chainMe); err != nil || spec.timestampMS != uncachedACITS || spec.author != chainMe {
		t.Fatalf("replyQuoteSpec(verified ACI fallback) = (%+v, %v), want timestamp=%d author=%q", spec, err, uncachedACITS, chainMe)
	}
	b.mu.Lock()
	delete(b.contactByACI, uncachedACI)
	b.mu.Unlock()

	// Displaced outgoing v2 reaction targets (numeric and hash-verified
	// composite) must resolve with the displaced author and authoritative send
	// timestamp, while an unverified displaced composite must fail.
	dispReactComp := fmt.Sprintf("%d:%s", uncachedACITS, signalIncomingSourceID(thread, oldMe, uncachedACITS, ""))
	if args, err := ReactionTargetArgsForConversation(thread, ReactionTarget{
		RemoteID: fmt.Sprint(uncachedACITS), AuthorID: oldMe, DisplacedOutgoing: true,
	}, chainMe); err != nil || strings.Join(args, " ") != fmt.Sprintf("-a %s -t %d", oldMe, uncachedACITS) {
		t.Fatalf("ReactionTargetArgsForConversation(displaced numeric) = (%q, %v)", args, err)
	}
	if args, err := ReactionTargetArgsForConversation(thread, ReactionTarget{
		RemoteID: dispReactComp, AuthorID: oldMe, DisplacedOutgoing: true,
	}, chainMe); err != nil || strings.Join(args, " ") != fmt.Sprintf("-a %s -t %d", oldMe, uncachedACITS) {
		t.Fatalf("ReactionTargetArgsForConversation(displaced composite) = (%q, %v)", args, err)
	}
	if _, err := ReactionTargetArgsForConversation(thread, ReactionTarget{
		RemoteID: fmt.Sprintf("%d:0000000000000000000000000000000000000000", uncachedACITS), AuthorID: oldMe, DisplacedOutgoing: true,
	}, chainMe); err == nil {
		t.Fatal("ReactionTargetArgsForConversation(unverified displaced composite) succeeded, want error")
	}
	// Uniqueness check must scan the complete timestamp bucket (not truncate at
	// 10 rows) and require a non-empty account.
	if fb, count := b.findUniqueOwnedSignalFallback(thread, "", uncachedACITS); count != 0 || fb != nil {
		t.Fatalf("findUniqueOwnedSignalFallback with empty account = (%+v, %d), want (nil, 0)", fb, count)
	}
	// First verify a sole eligible fallback beyond 12 earlier-sorting rows still resolves.
	const soleBeyondTS = chainStart + 118_000
	for i := 0; i < 12; i++ {
		if err := b.store.UpsertMessage(&db.Message{
			MessageID: fmt.Sprintf("signal:000-sole-filler-%02d", i), ConversationID: thread, SenderNumber: chainTaylor,
			Body: "filler", TimestampMS: soleBeyondTS, Status: "received", SourcePlatform: "signal",
			SourceID: fmt.Sprintf("000-sole-filler-%02d", i),
		}); err != nil {
			t.Fatal(err)
		}
	}
	soleSrc := "1700000118000:" + signalIncomingSourceID(thread, "cccccccc-1111-2222-3333-444444444444", soleBeyondTS, "")
	if err := b.store.UpsertMessage(&db.Message{
		MessageID: "signal:" + soleSrc, ConversationID: thread, SenderNumber: chainMe,
		Body: "sole fallback beyond 10", TimestampMS: soleBeyondTS, Status: "sent",
		IsFromMe: true, SourcePlatform: "signal", SourceID: soleSrc,
	}); err != nil {
		t.Fatal(err)
	}
	if fb, count := b.findUniqueOwnedSignalFallback(thread, chainMe, soleBeyondTS); count != 1 || fb == nil || fb.MessageID != "signal:"+soleSrc {
		t.Fatalf("sole fallback beyond 10 fillers = (%+v, %d), want (%q, 1)", fb, count, "signal:"+soleSrc)
	}
	// Next arrange one eligible fallback inside the first 10 rows (by message_id
	// order) and a second eligible fallback past the 10-row cutoff, so a
	// LIMIT-10 query would falsely report a unique match. Also verify that an
	// edit targeting crowdedTS suppresses speculative nearby editing of an
	// unrelated send at crowdedTS+2s when multiple owned fallbacks exist.
	const crowdedTS = chainStart + 120_000
	fbA := "1700000120000:000000000000000000000000000000000000000a"
	fbB := "1700000120000:fffffffffffffffffffffffffffffffffffffffb"
	for i := 0; i < 10; i++ {
		if err := b.store.UpsertMessage(&db.Message{
			MessageID: fmt.Sprintf("signal:1700000120000:55555555555555555555555555555555555555%02d", i), ConversationID: thread, SenderNumber: chainTaylor,
			Body: "mid filler", TimestampMS: crowdedTS, Status: "received", SourcePlatform: "signal",
			SourceID: fmt.Sprintf("1700000120000:55555555555555555555555555555555555555%02d", i),
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, src := range []string{fbA, fbB} {
		if err := b.store.UpsertMessage(&db.Message{
			MessageID: "signal:" + src, ConversationID: thread, SenderNumber: chainMe,
			Body: "ambiguous fallback", TimestampMS: crowdedTS + 4_000, Status: "sent",
			IsFromMe: true, SourcePlatform: "signal", SourceID: src,
		}); err != nil {
			t.Fatal(err)
		}
	}
	ambigNearID := fmt.Sprintf("signal:%d", crowdedTS+2_000)
	if err := b.store.UpsertMessage(&db.Message{
		MessageID: ambigNearID, ConversationID: thread, SenderNumber: chainMe,
		Body: "unrelated near ambiguous", TimestampMS: crowdedTS + 2_000, Status: "sent",
		IsFromMe: true, SourcePlatform: "signal", SourceID: fmt.Sprint(crowdedTS + 2_000),
	}); err != nil {
		t.Fatal(err)
	}
	if fb, count := b.findUniqueOwnedSignalFallback(thread, chainMe, crowdedTS); count < 2 || fb != nil {
		t.Fatalf("findUniqueOwnedSignalFallback with 1 before and 1 after 10-row cutoff = (%+v, %d), want (nil, >=2)", fb, count)
	}
	chainStep{at: crowdedTS - chainStart + 30_000, target: crowdedTS - chainStart, body: "edit ambiguous T", kind: "edit", mine: true}.receive(b)
	if gotNear, err := b.store.GetMessageByID(ambigNearID); err != nil || gotNear == nil || gotNear.Body != "unrelated near ambiguous" || gotNear.Edited {
		t.Fatalf("ambiguous composite fallback edit overwrote unrelated nearby send: %+v, %v", gotNear, err)
	}

	// Verified ACI quote must classify as self and use authoritative RemoteID
	// send timestamp rather than drifted confirmation SentAt.
	if spec, err := resolveQuoteSpecForAliases(thread, ReplyTarget{
		RemoteID: fmt.Sprint(soleBeyondTS),
		AuthorID: uncachedACI,
		SentAt:   time.UnixMilli(soleBeyondTS + 9_000),
		Text:     "aci self quote",
	}, chainMe, []string{chainMe, uncachedACI}, nil); err != nil || spec.timestampMS != soleBeyondTS || spec.author != chainMe {
		t.Fatalf("resolveQuoteSpecForAliases(verified ACI) = (%+v, %v), want ts=%d author=%q", spec, err, soleBeyondTS, chainMe)
	}
	// Displaced numeric outgoing quote (previous account on this installation)
	// must use the authoritative numeric RemoteID timestamp even when SentAt
	// drifted to a later edit time.
	if spec, err := resolveQuoteSpecForAliases(thread, ReplyTarget{
		RemoteID:          fmt.Sprint(soleBeyondTS),
		AuthorID:          oldMe,
		DisplacedOutgoing: true,
		SentAt:            time.UnixMilli(soleBeyondTS + 9_000),
		Text:              "displaced numeric quote",
	}, chainMe, []string{chainMe}, nil); err != nil || spec.timestampMS != soleBeyondTS || spec.author != oldMe {
		t.Fatalf("resolveQuoteSpecForAliases(displaced numeric) = (%+v, %v), want ts=%d author=%q", spec, err, soleBeyondTS, oldMe)
	}
	// Displaced composite quote (non-self author) must verify against the
	// recorded author and use the authoritative timestamp, or fail when unverified.
	oldCompSrc := fmt.Sprintf("%d:%s", soleBeyondTS, signalIncomingSourceID(thread, oldMe, soleBeyondTS, ""))
	if spec, err := resolveQuoteSpecForAliases(thread, ReplyTarget{
		RemoteID: oldCompSrc,
		AuthorID: oldMe,
		SentAt:   time.UnixMilli(soleBeyondTS + 9_000),
		Text:     "displaced composite quote",
	}, chainMe, []string{chainMe}, nil); err != nil || spec.timestampMS != soleBeyondTS || spec.author != oldMe {
		t.Fatalf("resolveQuoteSpecForAliases(displaced composite) = (%+v, %v), want ts=%d author=%q", spec, err, soleBeyondTS, oldMe)
	}
	if _, err := resolveQuoteSpecForAliases(thread, ReplyTarget{
		RemoteID: fmt.Sprintf("%d:0000000000000000000000000000000000000000", soleBeyondTS),
		AuthorID: oldMe,
		SentAt:   time.UnixMilli(soleBeyondTS + 9_000),
		Text:     "unverifiable displaced composite",
	}, chainMe, []string{chainMe}, nil); err == nil {
		t.Fatal("resolveQuoteSpecForAliases accepted unverifiable displaced composite")
	}

	// Live incoming message arriving over a Desktop received-only row must
	// relocate the received-only row cleanly without inheriting its real local
	// media file or reply, must increment unread count, and must fire
	// OnIncomingMessage.
	const liveRelocTS = chainStart + 165_000
	liveRelocID := "signal:" + signalIncomingSourceID(thread, chainTaylor, liveRelocTS, "")
	liveRelocRecSource := "received:" + signalIncomingSourceID(thread, chainTaylor, liveRelocTS, "")
	recFile := filepath.Join(t.TempDir(), "rec-only.jpg")
	if err := os.WriteFile(recFile, []byte("fake-jpg-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	recMediaID := encodeSignalLocalAttachmentRef(recFile)
	if err := b.store.UpsertMessage(&db.Message{
		MessageID: liveRelocID, ConversationID: thread, SenderNumber: chainTaylor,
		Body: "[Photo]", MimeType: "image/jpeg", MediaID: recMediaID, ReplyToID: "signal:old-parent",
		TimestampMS: liveRelocTS, Status: "received", SourcePlatform: "signal", SourceID: liveRelocRecSource,
	}); err != nil {
		t.Fatal(err)
	}
	beforeConvo, err := b.store.GetConversation(thread)
	if err != nil || beforeConvo == nil {
		t.Fatalf("GetConversation(%q) before live reloc = (%+v, %v)", thread, beforeConvo, err)
	}
	beforeUnread := beforeConvo.UnreadCount
	incomingFired := false
	origOnIncoming := b.callbacks.OnIncomingMessage
	b.callbacks.OnIncomingMessage = func(m *db.Message) {
		if m != nil && m.MessageID == liveRelocID {
			incomingFired = true
		}
	}
	liveAttLine, err := json.Marshal(map[string]any{
		"account": chainMe,
		"envelope": map[string]any{
			"source":     chainTaylor,
			"sourceName": "Taylor",
			"timestamp":  liveRelocTS,
			"dataMessage": map[string]any{
				"timestamp": liveRelocTS,
				"message":   "live genuine incoming photo",
				"attachments": []map[string]any{{
					"id":          "missing-live-att",
					"contentType": "image/jpeg",
					"size":        512,
				}},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := b.handleReceiveOutput(chainMe, append(liveAttLine, '\n')); err != nil {
		t.Fatal(err)
	}
	b.callbacks.OnIncomingMessage = origOnIncoming
	if !incomingFired {
		t.Fatalf("OnIncomingMessage did not fire for genuine live message colliding with received-only row")
	}
	if afterConvo, err := b.store.GetConversation(thread); err != nil || afterConvo == nil || afterConvo.UnreadCount != beforeUnread+1 {
		t.Fatalf("UnreadCount after genuine live arrival over received-only row = (%+v, %v), want %d", afterConvo, err, beforeUnread+1)
	}
	wantLiveMediaID := encodeSignalAttachmentRef("missing-live-att")
	if gotLive, err := b.store.GetMessageByID(liveRelocID); err != nil || gotLive == nil ||
		gotLive.Body != "live genuine incoming photo" || gotLive.MediaID != wantLiveMediaID || gotLive.ReplyToID != "" {
		t.Fatalf("live incoming message contaminated by received-only row: %+v, %v (want MediaID %q)", gotLive, err, wantLiveMediaID)
	}
	if gotReloc, err := b.store.GetMessageByID("signal:" + liveRelocRecSource); err != nil || gotReloc == nil || gotReloc.MediaID != recMediaID {
		t.Fatalf("relocated received-only row after live arrival = %+v, %v", gotReloc, err)
	}
	if genuine, err := b.store.IsSignalGenuineSend(liveRelocID); err != nil || !genuine {
		t.Fatalf("IsSignalGenuineSend(%q) after live arrival = (%v, %v), want (true, nil)", liveRelocID, genuine, err)
	}

	// When relocation fails (occupied destination), handleDataMessage must abort
	// without inflating conversation UnreadCount.
	const failRelocTS = chainStart + 167_000
	failRelocHash := signalIncomingSourceID(thread, chainTaylor, failRelocTS, "")
	failRelocID := "signal:" + failRelocHash
	failRelocDest := "signal:received:" + failRelocHash
	if err := b.store.UpsertMessage(&db.Message{
		MessageID: failRelocID, ConversationID: thread, SenderNumber: chainTaylor,
		Body: "rec colliding", TimestampMS: failRelocTS, Status: "received",
		SourcePlatform: "signal", SourceID: "received:" + failRelocHash,
	}); err != nil {
		t.Fatal(err)
	}
	if err := b.store.UpsertMessage(&db.Message{
		MessageID: failRelocDest, ConversationID: thread, SenderNumber: chainTaylor,
		Body: "unrelated occupant", TimestampMS: failRelocTS, Status: "received",
		SourcePlatform: "signal", SourceID: "unrelated-occupant-source",
	}); err != nil {
		t.Fatal(err)
	}
	convoBeforeFail, err := b.store.GetConversation(thread)
	if err != nil || convoBeforeFail == nil {
		t.Fatalf("GetConversation before failed reloc = (%+v, %v)", convoBeforeFail, err)
	}
	failLine, err := json.Marshal(map[string]any{
		"account": chainMe,
		"envelope": map[string]any{
			"source":     chainTaylor,
			"sourceName": "Taylor",
			"timestamp":  failRelocTS,
			"dataMessage": map[string]any{
				"timestamp": failRelocTS,
				"message":   "should abort relocation",
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := b.handleReceiveOutput(chainMe, append(failLine, '\n')); err != nil {
		t.Fatalf("handleReceiveOutput unexpected error: %v", err)
	}
	if convoAfterFail, err := b.store.GetConversation(thread); err != nil || convoAfterFail == nil || convoAfterFail.UnreadCount != convoBeforeFail.UnreadCount {
		t.Fatalf("UnreadCount inflated after failed relocation: got %+v (%v), want %d", convoAfterFail, err, convoBeforeFail.UnreadCount)
	}
	if keptOcc, err := b.store.GetMessageByID(failRelocDest); err != nil || keptOcc == nil || keptOcc.Body != "unrelated occupant" {
		t.Fatalf("unrelated relocation destination occupant was modified: %+v, %v", keptOcc, err)
	}
	if keptRec, err := b.store.GetMessageByID(failRelocID); err != nil || keptRec == nil || keptRec.Body != "rec colliding" {
		t.Fatalf("aborted relocation modified colliding received-only row: %+v, %v", keptRec, err)
	}
	// Outbound quote and reaction must reject received-only rows.
	if _, err := b.signalQuoteSpec(thread, failRelocID, chainMe); err == nil {
		t.Fatal("signalQuoteSpec(received-only row) succeeded, want error")
	}
	if err := b.SendReaction(thread, failRelocID, "👍", "add"); err == nil {
		t.Fatal("SendReaction(received-only row) succeeded, want error")
	}
	// Unedited live sentMessage replay must preserve Desktop-edited text on an
	// existing numeric row (even without Edited=true).
	const numEditTS = chainStart + 168_000
	numEditID := fmt.Sprintf("signal:%d", numEditTS)
	if err := b.store.UpsertMessage(&db.Message{
		MessageID: numEditID, ConversationID: thread, SenderNumber: chainMe,
		Body: "desktop edited numeric text", TimestampMS: numEditTS, Status: "sent",
		IsFromMe: true, SourcePlatform: "signal", SourceID: fmt.Sprint(numEditTS),
	}); err != nil {
		t.Fatal(err)
	}
	chainStep{at: numEditTS - chainStart, body: "original unedited numeric text", mine: true}.receive(b)
	if gotNum, err := b.store.GetMessageByID(numEditID); err != nil || gotNum == nil || gotNum.Body != "desktop edited numeric text" {
		t.Fatalf("numeric sentMessage replay reversed Desktop-edited body: %+v, %v", gotNum, err)
	}

	// Legacy signalQuoteSpec must preserve the recorded sender on a displaced
	// composite fallback row (where legacyReplyTarget clears outgoing AuthorID).
	const dispCompTS = chainStart + 170_000
	dispCompSrc := fmt.Sprintf("%d:%s", dispCompTS, signalIncomingSourceID(thread, oldMe, dispCompTS, ""))
	dispCompID := "signal:" + dispCompSrc
	if err := b.store.UpsertMessage(&db.Message{
		MessageID: dispCompID, ConversationID: thread, SenderNumber: oldMe,
		Body: "legacy displaced composite", TimestampMS: dispCompTS + 9_000,
		Status: "sent", IsFromMe: true, SourcePlatform: "signal", SourceID: dispCompSrc,
	}); err != nil {
		t.Fatal(err)
	}
	if spec, err := b.signalQuoteSpec(thread, dispCompID, chainMe); err != nil || spec.timestampMS != dispCompTS || spec.author != oldMe {
		t.Fatalf("signalQuoteSpec(displaced composite) = (%+v, %v), want ts=%d author=%q", spec, err, dispCompTS, oldMe)
	}

	// Exact owned Desktop local outgoing row ("signal:local:<hash>") must match
	// deterministically (preserving a valid replayed quote) even when the numeric
	// slot is unoccupied and the 15s body heuristic would otherwise discard quotes.
	const exactLocalTS = chainStart + 175_000
	exactLocalID := localOutgoingMessageID(thread, exactLocalTS, "")
	if err := b.store.UpsertMessage(&db.Message{
		MessageID: exactLocalID, ConversationID: thread, SenderNumber: chainMe,
		Body: "desktop local reply", TimestampMS: exactLocalTS,
		Status: "sent", IsFromMe: true, SourcePlatform: "signal",
		SourceID: strings.TrimPrefix(exactLocalID, "signal:"),
	}); err != nil {
		t.Fatal(err)
	}
	chainStep{at: exactLocalTS - chainStart, body: "desktop local reply", mine: true, quote: quoteOf(10_000, chainMe)}.receive(b)
	if gotLocal, err := b.store.GetMessageByID(exactLocalID); err != nil || gotLocal == nil || gotLocal.ReplyToID != parentID {
		t.Fatalf("exact owned Desktop local row lost valid replayed quote: %+v, %v (want ReplyToID=%q)", gotLocal, err, parentID)
	}

	// Drifted composite fallback (sent at T1, confirmed at T2) must not be
	// overwritten by an edit targeting a missing message at T2.
	const compT1 = chainStart + 130_000
	const compT2 = compT1 + 4_000
	compSrc := fmt.Sprintf("%d:%s", compT1, signalIncomingSourceID(thread, chainMe, compT1, ""))
	compID := "signal:" + compSrc
	if err := b.store.UpsertMessage(&db.Message{
		MessageID: compID, ConversationID: thread, SenderNumber: chainMe,
		Body: "original composite send", TimestampMS: compT2, Status: "sent",
		IsFromMe: true, SourcePlatform: "signal", SourceID: compSrc,
	}); err != nil {
		t.Fatal(err)
	}
	chainStep{at: compT2 - chainStart + 60_000, target: compT2 - chainStart, body: "edit of missing T2", kind: "edit", mine: true}.receive(b)
	if gotComp, err := b.store.GetMessageByID(compID); err != nil || gotComp == nil || gotComp.Body != "original composite send" || gotComp.Edited {
		t.Fatalf("drifted composite fallback was overwritten by edit: %+v, %v", gotComp, err)
	}

	// Uncached ACI composite fallback with drifted confirmation time (T+4s)
	// alongside an unrelated numeric send at T+2s: a phone-only edit targeting T
	// must edit the ACI composite fallback and leave the unrelated send untouched.
	const uncachedEditT = chainStart + 136_000
	const uncachedEditACI = "dddddddd-1111-2222-3333-444444444444"
	uncachedEditSrc := fmt.Sprintf("%d:%s", uncachedEditT, signalIncomingSourceID(thread, uncachedEditACI, uncachedEditT, ""))
	uncachedEditID := "signal:" + uncachedEditSrc
	unrelatedNearID := fmt.Sprintf("signal:%d", uncachedEditT+2_000)
	for _, m := range []*db.Message{
		{
			MessageID: uncachedEditID, ConversationID: thread, SenderNumber: chainMe,
			Body: "uncached ACI drifted", TimestampMS: uncachedEditT + 4_000, Status: "sent",
			IsFromMe: true, SourcePlatform: "signal", SourceID: uncachedEditSrc,
		},
		{
			MessageID: unrelatedNearID, ConversationID: thread, SenderNumber: chainMe,
			Body: "unrelated near send", TimestampMS: uncachedEditT + 2_000, Status: "sent",
			IsFromMe: true, SourcePlatform: "signal", SourceID: fmt.Sprint(uncachedEditT + 2_000),
		},
	} {
		if err := b.store.UpsertMessage(m); err != nil {
			t.Fatal(err)
		}
	}
	chainStep{at: uncachedEditT - chainStart + 30_000, target: uncachedEditT - chainStart, body: "uncached ACI edited", kind: "edit", mine: true}.receive(b)
	if gotUE, err := b.store.GetMessageByID(uncachedEditID); err != nil || gotUE == nil || gotUE.Body != "uncached ACI edited" || !gotUE.Edited {
		t.Fatalf("uncached ACI drifted fallback after edit = %+v, %v; want edited", gotUE, err)
	}
	if gotUnrel, err := b.store.GetMessageByID(unrelatedNearID); err != nil || gotUnrel == nil || gotUnrel.Body != "unrelated near send" || gotUnrel.Edited {
		t.Fatalf("unrelated nearby send was overwritten: %+v, %v", gotUnrel, err)
	}

	// Legacy SendReaction on a drifted composite fallback (sent at compT1,
	// confirmed at compT2) must send targetTimestamp == compT1, not compT2.
	b.account = chainMe
	b.connected = true
	var reactedTS int64
	installDaemonCallForTest(b, func(_ context.Context, method string, params map[string]any) (json.RawMessage, error) {
		if method == "sendReaction" {
			if ts, ok := params["targetTimestamp"].(int64); ok {
				reactedTS = ts
			}
			return json.RawMessage(`{}`), nil
		}
		return json.RawMessage(`{}`), nil
	})
	if err := b.SendReaction(thread, compID, "🔥", ""); err != nil {
		t.Fatalf("SendReaction(drifted composite) = %v", err)
	}
	if reactedTS != compT1 {
		t.Fatalf("legacy SendReaction(drifted composite) targetTimestamp = %d, want authoritative %d (not confirmation %d)", reactedTS, compT1, compT2)
	}

	// Missing-edit placeholder arriving before the original message must transfer
	// its edit timestamp so a later reply quoting the edit time resolves cleanly.
	const preEditSent = chainStart + 142_000
	const preEditAt = preEditSent + 5_000
	const preEditReply = preEditAt + 5_000
	chainStep{at: preEditAt - chainStart, target: preEditSent - chainStart, body: "edited before original", kind: "edit"}.receive(b)
	chainStep{at: preEditSent - chainStart, body: "original arriving late"}.receive(b)
	chainStep{
		at:    preEditReply - chainStart,
		body:  "reply quoting edit time",
		quote: map[string]any{"id": preEditAt, "author": chainTaylor, "authorNumber": chainTaylor, "text": "edited before original"},
	}.receive(b)
	origPreEditID := "signal:" + signalIncomingSourceID(thread, chainTaylor, preEditSent, "")
	replyPreEditID := "signal:" + signalIncomingSourceID(thread, chainTaylor, preEditReply, "")
	if gotReply, err := b.store.GetMessageByID(replyPreEditID); err != nil || gotReply == nil || gotReply.ReplyToID != origPreEditID {
		t.Fatalf("reply quoting transferred edit time = %+v, %v; want ReplyToID=%q", gotReply, err, origPreEditID)
	}

	// Wrong-account ownership checks must reject outbound reactions and
	// OwnsAccountAddress for another account's sender identity.
	if b.OwnsAccountAddress(oldMe) {
		t.Fatalf("OwnsAccountAddress(%q) = true while connected as %q, want false", oldMe, chainMe)
	}
	if !b.OwnsAccountAddress(chainMe) {
		t.Fatalf("OwnsAccountAddress(%q) = false while connected as %q, want true", chainMe, chainMe)
	}
	if _, _, err := resolveReactionTargetForAliases(thread, ReactionTarget{
		RemoteID: fmt.Sprint(chainStart),
		AuthorID: oldMe,
		Outgoing: true,
	}, chainMe, []string{chainMe}); err == nil {
		t.Fatalf("resolveReactionTargetForAliases allowed wrong-account outgoing target %q under %q", oldMe, chainMe)
	}

	// Storage-boundary concurrency test: a pre-fetched message copy holding a
	// stale nonempty Reactions snapshot would resurrect a reaction removed
	// concurrently before UpsertSignalEdit unless Reactions is cleared to ""
	// (as applySignalEdit does).
	const reactEditTS = chainStart + 150_000
	reactEditID := fmt.Sprintf("signal:%d", reactEditTS)
	chainStep{at: reactEditTS - chainStart, body: "before react edit", mine: true}.receive(b)
	chainStep{at: reactEditTS - chainStart + 2_000, target: reactEditTS - chainStart, body: "👍", kind: "react", mine: true}.receive(b)
	staleSnapshot, err := b.store.GetMessageByID(reactEditID)
	if err != nil || staleSnapshot == nil || staleSnapshot.Reactions == "" {
		t.Fatalf("expected nonempty reaction snapshot before removal: %+v, %v", staleSnapshot, err)
	}
	if _, err := b.store.UpdateMessageReactions(reactEditID, func(string) (string, bool, error) {
		return "", true, nil
	}); err != nil {
		t.Fatal(err)
	}
	// Passing staleSnapshot with Reactions cleared (matching applySignalEdit)
	// must keep Reactions empty.
	cleared := *staleSnapshot
	cleared.Reactions = ""
	cleared.Body = "after react edit"
	cleared.Edited = true
	if err := b.store.UpsertSignalEdit(&cleared, reactEditTS+10_000, true); err != nil {
		t.Fatal(err)
	}
	if gotRE, err := b.store.GetMessageByID(reactEditID); err != nil || gotRE == nil || gotRE.Body != "after react edit" || gotRE.Reactions != "" {
		t.Fatalf("edit resurrected removed reaction: %+v, %v", gotRE, err)
	}
}

// Same-account outgoing sends at the same timestamp in two different chats must
// not move the first chat's numeric signal:<T> row into the second chat.
func TestSignalLiveOutgoingSyncCrossChatTimestampCollisionPreservesOriginalChat(t *testing.T) {
	const (
		otherPeer  = "+15558887777"
		otherChat  = "signal:" + otherPeer
		taylorChat = "signal:" + chainTaylor
	)
	b := openChainBridge(t, t.TempDir())
	numericID := "signal:1700000000000"
	if err := b.store.UpsertMessage(&db.Message{
		MessageID: numericID, ConversationID: otherChat, SenderNumber: chainMe,
		Body: "sent in other chat", TimestampMS: chainStart, Status: "sent",
		IsFromMe: true, SourcePlatform: "signal", SourceID: "1700000000000",
	}); err != nil {
		t.Fatal(err)
	}

	chainStep{body: "sent in taylor chat", mine: true}.receive(b)

	other, err := b.store.GetMessageByID(numericID)
	if err != nil || other == nil {
		t.Fatalf("other chat numeric row = %+v, %v", other, err)
	}
	if other.ConversationID != otherChat || other.Body != "sent in other chat" {
		t.Fatalf("other chat row was moved or overwritten: %+v", other)
	}
	msgs, err := b.store.GetMessagesByConversation(taylorChat, 10)
	if err != nil || len(msgs) != 1 || msgs[0].Body != "sent in taylor chat" || !strings.HasPrefix(msgs[0].SourceID, "1700000000000:") {
		t.Fatalf("taylor chat messages = %+v, %v", msgs, err)
	}
}

// Materializing a missing-edit placeholder must drop a ReplyToID whose target
// was deleted between quote lookup and persistence.
func TestSignalMissingEditPlaceholderDropsDeletedReplyTarget(t *testing.T) {
	const thread = "signal:" + chainTaylor
	b := openChainBridge(t, t.TempDir())
	if err := b.materializeMissingSignalEdit(signalMissingEditArgs{
		ConversationID: thread,
		TimestampMS:    chainStart + 5_000,
		SenderName:     "Taylor",
		SenderNumber:   chainTaylor,
		Body:           "edited reply",
		ReplyToID:      "signal:deleted-between-lookup-and-write",
		DataMessage:    &signalDataMessage{Message: "edited reply"},
		Account:        chainMe,
		IsFromMe:       false,
		Status:         "received",
	}); err != nil {
		t.Fatal(err)
	}
	msgs, err := b.store.GetMessagesByConversation(thread, 10)
	if err != nil || len(msgs) != 1 {
		t.Fatalf("messages = %+v, %v", msgs, err)
	}
	if msgs[0].ReplyToID != "" {
		t.Fatalf("placeholder persisted deleted ReplyToID = %q, want empty", msgs[0].ReplyToID)
	}
}

// Replaying an exact outgoing sync transcript after its quoted target arrives
// must repair an initially empty ReplyToID (unlike heuristic text matches).
func TestSignalExactOutgoingSyncReplayRepairsEmptyReplyLink(t *testing.T) {
	const (
		thread = "signal:" + chainTaylor
		m      = int64(60_000)
	)
	b := openChainBridge(t, t.TempDir())
	// Reply arrives before quoted target -> initially unlinked.
	chainStep{at: m, body: "my reply", mine: true, quote: quoteOf(0, chainTaylor)}.receive(b)
	replyID := "signal:1700000060000"
	before, err := b.store.GetMessageByID(replyID)
	if err != nil || before == nil || before.ReplyToID != "" {
		t.Fatalf("initial reply = %+v, %v; want empty ReplyToID", before, err)
	}

	// Quoted target arrives, then the exact outgoing sync replays.
	chainStep{body: "theirs"}.receive(b)
	chainStep{at: m, body: "my reply", mine: true, quote: quoteOf(0, chainTaylor)}.receive(b)

	after, err := b.store.GetMessageByID(replyID)
	if err != nil || after == nil {
		t.Fatalf("replayed reply = %+v, %v", after, err)
	}
	quoted, err := b.store.GetMessageByID(after.ReplyToID)
	if err != nil || quoted == nil || quoted.Body != "theirs" {
		t.Fatalf("replayed reply ReplyToID = %q (%+v), want \"theirs\"", after.ReplyToID, quoted)
	}
}

// A Desktop-edited outgoing row kept at its deterministic signal:local:<hash>
// ID (shortened from "longer original" to "short") must be matched in place by
// an unedited live sentMessage replay and survive reopening the store without
// being overwritten or deleted by startup deduplication.
func TestSignalDesktopEditedLocalRowSurvivesReplayAndReopen(t *testing.T) {
	const (
		thread = "signal:" + chainTaylor
		at     = int64(70_000)
		ts     = chainStart + at
	)
	dir := t.TempDir()
	b := openChainBridge(t, dir)
	localID := localOutgoingMessageID(thread, ts, "")
	if _, err := b.store.UpsertSignalDesktopMessage(&db.Message{
		MessageID:      localID,
		ConversationID: thread,
		SenderName:     "Me",
		SenderNumber:   chainMe,
		Body:           "short",
		TimestampMS:    ts,
		Status:         "sent",
		IsFromMe:       true,
		SourcePlatform: "signal",
		SourceID:       strings.TrimPrefix(localID, "signal:"),
	}, chainMe, []string{chainMe}, true, "", "", "", "", "", 0, ts+500); err != nil {
		t.Fatal(err)
	}
	// Replay the longer unedited original sentMessage.
	chainStep{at: at, body: "longer original message before desktop edit", mine: true}.receive(b)

	// Reopen the database to run startup deduplication.
	if err := b.store.Close(); err != nil {
		t.Fatal(err)
	}
	b = openChainBridge(t, dir)

	gotLocal, err := b.store.GetMessageByID(localID)
	if err != nil || gotLocal == nil || gotLocal.Body != "short" {
		t.Fatalf("Desktop-edited local row after replay+reopen = %+v, %v; want body \"short\"", gotLocal, err)
	}
	if dupNum, err := b.store.GetMessageByID("signal:1700000070000"); err != nil || dupNum != nil {
		t.Fatalf("replay created duplicate numeric row alongside Desktop-edited local row: %+v, %v", dupNum, err)
	}
}

// Reclassifying a local outgoing row as received: must prevent live sync from
// merging into it or carrying over its attachment or reply link.
func TestSignalReclassifiedReceivedLocalRowNotMergedByLiveSync(t *testing.T) {
	const (
		thread = "signal:" + chainTaylor
		at     = int64(80_000)
		ts     = chainStart + at
	)
	b := openChainBridge(t, t.TempDir())
	localID := localOutgoingMessageID(thread, ts, "")
	if err := b.store.UpsertMessage(&db.Message{
		MessageID:      localID,
		ConversationID: thread,
		SenderName:     "Me",
		SenderNumber:   chainMe,
		Body:           "received-only local outgoing",
		MediaID:        "signallocal:do-not-carry",
		ReplyToID:      "signal:some-other-parent",
		TimestampMS:    ts,
		Status:         "sent",
		IsFromMe:       true,
		SourcePlatform: "signal",
		SourceID:       "received:" + strings.TrimPrefix(localID, "signal:"),
	}); err != nil {
		t.Fatal(err)
	}
	chainStep{at: at, body: "received-only local outgoing", mine: true}.receive(b)

	keptRec, err := b.store.GetMessageByID(localID)
	if err != nil || keptRec == nil || !strings.HasPrefix(keptRec.SourceID, "received:") {
		t.Fatalf("received-only local row was mutated: %+v, %v", keptRec, err)
	}
	genRow, err := b.store.GetMessageByID("signal:1700000080000")
	if err != nil || genRow == nil || genRow.Body != "received-only local outgoing" || genRow.MediaID != "" || genRow.ReplyToID != "" {
		t.Fatalf("genuine live send carried over received-only metadata or missed numeric slot: %+v, %v", genRow, err)
	}

	// After switching accounts, a reply explicitly quoting a previously linked
	// account's stored signal:<ts> outgoing message must still resolve to it,
	// while never matching a senderless row.
	const prevAcct = "+15559990000"
	const prevTS = chainStart + 90_000
	prevID := "signal:1700000090000"
	if err := b.store.UpsertMessage(&db.Message{
		MessageID: prevID, ConversationID: thread, SenderName: "Old Me", SenderNumber: prevAcct,
		Body: "sent from previous account", TimestampMS: prevTS, Status: "sent", IsFromMe: true,
		SourcePlatform: "signal", SourceID: "1700000090000",
	}); err != nil {
		t.Fatal(err)
	}
	chainStep{at: 91_000, body: "reply quoting previous account", quote: quoteOf(90_000, prevAcct)}.receive(b)
	allAfterSwitch, err := b.store.GetMessagesByConversation(thread, 20)
	if err != nil {
		t.Fatal(err)
	}
	var foundPrevQuote *db.Message
	for _, msg := range allAfterSwitch {
		if msg.Body == "reply quoting previous account" {
			foundPrevQuote = msg
			break
		}
	}
	if foundPrevQuote == nil || foundPrevQuote.ReplyToID != prevID {
		t.Fatalf("reply quoting previous account = %+v, want ReplyToID=%q", foundPrevQuote, prevID)
	}
	// Historical Desktop local send with positive sender attribution also resolves,
	// while a senderless local send does NOT resolve for a non-current author.
	const prevLocalTS = chainStart + 95_000
	prevLocalID := localOutgoingMessageID(thread, prevLocalTS, "")
	if err := b.store.UpsertMessage(&db.Message{
		MessageID: prevLocalID, ConversationID: thread, SenderName: "Old Me", SenderNumber: prevAcct,
		Body: "previous account desktop local", TimestampMS: prevLocalTS, Status: "sent", IsFromMe: true,
		SourcePlatform: "signal", SourceID: strings.TrimPrefix(prevLocalID, "signal:"),
	}); err != nil {
		t.Fatal(err)
	}
	chainStep{at: 96_000, body: "reply quoting previous desktop local", quote: quoteOf(95_000, prevAcct)}.receive(b)
	const senderlessPrevTS = chainStart + 97_000
	senderlessPrevID := localOutgoingMessageID(thread, senderlessPrevTS, "")
	if err := b.store.UpsertMessage(&db.Message{
		MessageID: senderlessPrevID, ConversationID: thread, SenderNumber: "",
		Body: "senderless desktop local", TimestampMS: senderlessPrevTS, Status: "sent", IsFromMe: true,
		SourcePlatform: "signal", SourceID: strings.TrimPrefix(senderlessPrevID, "signal:"),
	}); err != nil {
		t.Fatal(err)
	}
	chainStep{at: 98_000, body: "reply quoting senderless local", quote: quoteOf(97_000, prevAcct)}.receive(b)
	allAfterLocal, err := b.store.GetMessagesByConversation(thread, 25)
	if err != nil {
		t.Fatal(err)
	}
	var gotHistLocal, gotSenderlessLocal *db.Message
	for _, msg := range allAfterLocal {
		if msg.Body == "reply quoting previous desktop local" {
			gotHistLocal = msg
		} else if msg.Body == "reply quoting senderless local" {
			gotSenderlessLocal = msg
		}
	}
	if gotHistLocal == nil || gotHistLocal.ReplyToID != prevLocalID {
		t.Fatalf("reply quoting historical Desktop local = %+v, want ReplyToID=%q", gotHistLocal, prevLocalID)
	}
	if gotSenderlessLocal == nil || gotSenderlessLocal.ReplyToID != "" {
		t.Fatalf("reply quoting non-current author matched senderless local = %+v, want empty", gotSenderlessLocal)
	}

	// Historical phone-only quote targeting an ACI-owned local message after an
	// account switch must resolve through verified signal_account_aliases.
	const prevACI = "33334444-5555-6666-7777-888899990000"
	if err := b.store.RecordSignalAccountAlias(prevAcct, prevACI); err != nil {
		t.Fatal(err)
	}
	const prevACILocalTS = chainStart + 99_000
	prevACILocalID := localOutgoingMessageID(thread, prevACILocalTS, "")
	if err := b.store.UpsertMessage(&db.Message{
		MessageID: prevACILocalID, ConversationID: thread, SenderName: "Old Me", SenderNumber: prevACI,
		Body: "historical ACI-owned local", TimestampMS: prevACILocalTS, Status: "sent", IsFromMe: true,
		SourcePlatform: "signal", SourceID: strings.TrimPrefix(prevACILocalID, "signal:"),
	}); err != nil {
		t.Fatal(err)
	}
	chainStep{at: 100_000, body: "phone quote of historical ACI local", quote: quoteOf(99_000, prevAcct)}.receive(b)
	allAfterAlias, err := b.store.GetMessagesByConversation(thread, 30)
	if err != nil {
		t.Fatal(err)
	}
	var gotAliasHist *db.Message
	for _, msg := range allAfterAlias {
		if msg.Body == "phone quote of historical ACI local" {
			gotAliasHist = msg
			break
		}
	}
	if gotAliasHist == nil || gotAliasHist.ReplyToID != prevACILocalID {
		t.Fatalf("phone-only quote of historical ACI local = %+v, want ReplyToID=%q", gotAliasHist, prevACILocalID)
	}

	// Mixed-case ACI actor IDs in reaction JSON must match case-insensitively
	// across add, replace (no double-counting), and remove.
	rx1, chg1, err := updateStoredReactions("", "AAAA1111-2222-3333-4444-555566667777", "👍")
	if err != nil || !chg1 || !strings.Contains(rx1, `"count":1`) {
		t.Fatalf("uppercase ACI reaction add = (%q, %v, %v)", rx1, chg1, err)
	}
	rx2, chg2, err := updateStoredReactions(rx1, "aaaa1111-2222-3333-4444-555566667777", "🔥")
	if err != nil || !chg2 || strings.Contains(rx2, "👍") || !strings.Contains(rx2, `"count":1`) {
		t.Fatalf("lowercase ACI reaction replace = (%q, %v, %v); want single 🔥 without 👍", rx2, chg2, err)
	}
	rx3, chg3, err := updateStoredReactions(rx2, "AaAa1111-2222-3333-4444-555566667777", "")
	if err != nil || !chg3 || rx3 != "" {
		t.Fatalf("mixed-case ACI reaction remove = (%q, %v, %v); want empty", rx3, chg3, err)
	}

	// Cold contact cache: persisted unambiguous alias must resolve both exact
	// self-edits and phone-only quotes of an ACI-sender outgoing message, and an
	// exact-timestamp candidate with unresolved ownership must fail closed
	// instead of speculatively editing a nearby phone-number message.
	const coldACI = "5555aaaa-7777-8888-9999-00001111bbbb"
	if err := b.store.RecordSignalAccountAlias(chainMe, coldACI); err != nil {
		t.Fatal(err)
	}
	b.mu.Lock()
	b.contactByACI = map[string]string{}
	b.mu.Unlock()
	const coldOff = int64(110_000)
	const coldTS = chainStart + coldOff
	coldOrigID := fmt.Sprintf("signal:%d", coldTS)
	coldNearID := fmt.Sprintf("signal:%d", coldTS+2_000)
	if err := b.store.UpsertMessage(&db.Message{
		MessageID: coldOrigID, ConversationID: thread, SenderName: "Me", SenderNumber: coldACI,
		Body: "cold ACI original", TimestampMS: coldTS, Status: "sent", IsFromMe: true,
		SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", coldTS),
	}); err != nil {
		t.Fatal(err)
	}
	if err := b.store.UpsertMessage(&db.Message{
		MessageID: coldNearID, ConversationID: thread, SenderName: "Me", SenderNumber: chainMe,
		Body: "cold nearby phone", TimestampMS: coldTS + 2_000, Status: "sent", IsFromMe: true,
		SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", coldTS+2_000),
	}); err != nil {
		t.Fatal(err)
	}
	chainStep{at: coldOff + 5_000, target: coldOff, body: "cold ACI edited", kind: "edit", mine: true}.receive(b)
	if gotColdOrig, err := b.store.GetMessageByID(coldOrigID); err != nil || gotColdOrig == nil || gotColdOrig.Body != "cold ACI edited" {
		t.Fatalf("cold-cache edit did not update exact ACI message: %+v, %v", gotColdOrig, err)
	}
	if gotColdNear, err := b.store.GetMessageByID(coldNearID); err != nil || gotColdNear == nil || gotColdNear.Body != "cold nearby phone" {
		t.Fatalf("cold-cache edit overwrote nearby phone message: %+v, %v", gotColdNear, err)
	}
	chainStep{at: coldOff + 6_000, body: "cold-cache phone quote of ACI msg", quote: quoteOf(coldOff, chainMe)}.receive(b)
	allCold, err := b.store.GetMessagesByConversation(thread, 40)
	if err != nil {
		t.Fatal(err)
	}
	var gotColdQuote *db.Message
	for _, msg := range allCold {
		if msg.Body == "cold-cache phone quote of ACI msg" {
			gotColdQuote = msg
			break
		}
	}
	if gotColdQuote == nil || gotColdQuote.ReplyToID != coldOrigID {
		t.Fatalf("cold-cache phone-only quote of ACI message = %+v, want ReplyToID=%q", gotColdQuote, coldOrigID)
	}

	// Unresolved exact candidate (no persisted alias, cold cache) must fail
	// closed for edits rather than overwriting a nearby phone-number send.
	const unknownACI = "66667777-8888-9999-0000-111122223333"
	const unresOff = int64(120_000)
	const unresTS = chainStart + unresOff
	unresOrigID := fmt.Sprintf("signal:%d", unresTS)
	unresNearID := fmt.Sprintf("signal:%d", unresTS+2_000)
	if err := b.store.UpsertMessage(&db.Message{
		MessageID: unresOrigID, ConversationID: thread, SenderName: "Other", SenderNumber: unknownACI,
		Body: "unresolved ACI exact", TimestampMS: unresTS, Status: "sent", IsFromMe: true,
		SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", unresTS),
	}); err != nil {
		t.Fatal(err)
	}
	if err := b.store.UpsertMessage(&db.Message{
		MessageID: unresNearID, ConversationID: thread, SenderName: "Me", SenderNumber: chainMe,
		Body: "unresolved nearby untouched", TimestampMS: unresTS + 2_000, Status: "sent", IsFromMe: true,
		SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", unresTS+2_000),
	}); err != nil {
		t.Fatal(err)
	}
	chainStep{at: unresOff + 5_000, target: unresOff, body: "must not overwrite nearby", kind: "edit", mine: true}.receive(b)
	if gotUnresNear, err := b.store.GetMessageByID(unresNearID); err != nil || gotUnresNear == nil || gotUnresNear.Body != "unresolved nearby untouched" {
		t.Fatalf("edit with unresolved exact candidate overwrote nearby send: %+v, %v", gotUnresNear, err)
	}

	// Live composite-ID validation must accept both lowercase->uppercase and
	// uppercase->lowercase ACI hash spellings while rejecting unrelated senders.
	const caseLowerACI = "aabb1122-3344-5566-7788-9900aabbccdd"
	caseUpperACI := strings.ToUpper(caseLowerACI)
	const unrelatedACI = "ffeeddcc-bbaa-9988-7766-554433221100"
	const caseTS = chainStart + 130_000
	compFromUpper := fmt.Sprintf("%d:%s", caseTS, signalIncomingSourceID(thread, caseUpperACI, caseTS, ""))
	compFromLower := fmt.Sprintf("%d:%s", caseTS, signalIncomingSourceID(thread, caseLowerACI, caseTS, ""))
	if gotTS, ok := signalEditableTimestampForAliases(thread, []string{caseLowerACI}, compFromUpper); !ok || gotTS != caseTS {
		t.Fatalf("lowercase alias vs uppercase-ACI composite = (%d, %v), want (%d, true)", gotTS, ok, caseTS)
	}
	if gotTS, ok := signalEditableTimestampForAliases(thread, []string{caseUpperACI}, compFromLower); !ok || gotTS != caseTS {
		t.Fatalf("uppercase alias vs lowercase-ACI composite = (%d, %v), want (%d, true)", gotTS, ok, caseTS)
	}
	if gotTS, ok := signalEditableTimestampForAliases(thread, []string{unrelatedACI}, compFromUpper); ok {
		t.Fatalf("unrelated alias accepted uppercase-ACI composite: (%d, true)", gotTS)
	}
	// Also verify bridge-level live edit validation accepts an uppercase-ACI
	// composite fallback when only the lowercase persisted alias is known.
	if gotTS, ok := b.signalEditableTimestampForAccount(thread, chainMe, fmt.Sprintf("%d:%s", caseTS, signalIncomingSourceID(thread, strings.ToUpper(coldACI), caseTS, ""))); !ok || gotTS != caseTS {
		t.Fatalf("bridge.signalEditableTimestampForAccount(uppercase-ACI composite via cold persisted alias) = (%d, %v), want (%d, true)", gotTS, ok, caseTS)
	}

	// Chained edit with unresolved edit-time candidate (ACI-owned message edited
	// at E, cold cache without mapping, unrelated phone message at E+2s) must
	// fail closed rather than overwriting the nearby phone message.
	const chainEditACI = "7777aaaa-8888-9999-0000-11112222cccc"
	const chainOrigTS = chainStart + 140_000
	const chainEditOff = int64(141_000)
	const chainEditTS = chainStart + chainEditOff
	chainEditOrigID := fmt.Sprintf("signal:%d", chainOrigTS)
	chainEditNearID := fmt.Sprintf("signal:%d", chainEditTS+2_000)
	if err := b.store.UpsertMessage(&db.Message{
		MessageID: chainEditOrigID, ConversationID: thread, SenderName: "Other", SenderNumber: chainEditACI,
		Body: "first edited body", TimestampMS: chainOrigTS, Status: "sent", IsFromMe: true, Edited: true,
		SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", chainOrigTS),
	}); err != nil {
		t.Fatal(err)
	}
	if err := b.store.UpdateExistingSignalEdit(&db.Message{
		MessageID: chainEditOrigID, ConversationID: thread, SenderName: "Other", SenderNumber: chainEditACI,
		Body: "first edited body", TimestampMS: chainOrigTS, Status: "sent", IsFromMe: true, Edited: true,
		SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", chainOrigTS),
	}, chainEditTS, true); err != nil {
		t.Fatal(err)
	}
	if err := b.store.UpsertMessage(&db.Message{
		MessageID: chainEditNearID, ConversationID: thread, SenderName: "Me", SenderNumber: chainMe,
		Body: "chained edit nearby untouched", TimestampMS: chainEditTS + 2_000, Status: "sent", IsFromMe: true,
		SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", chainEditTS+2_000),
	}); err != nil {
		t.Fatal(err)
	}
	chainStep{at: chainEditOff + 5_000, target: chainEditOff, body: "must not overwrite chained nearby", kind: "edit", mine: true}.receive(b)
	if gotNear, err := b.store.GetMessageByID(chainEditNearID); err != nil || gotNear == nil || gotNear.Body != "chained edit nearby untouched" {
		t.Fatalf("chained edit with unresolved ACI edit-time candidate overwrote nearby send: %+v, %v", gotNear, err)
	}

	// Drifted composite fallback (authoritative send TS = T, confirmation
	// TimestampMS = T+5000, unresolved ACI sender) must also prevent editing an
	// unrelated nearby phone message at T+2s.
	const driftCompACI = "8888bbbb-9999-0000-1111-22223333dddd"
	const driftCompOff = int64(150_000)
	const driftCompTS = chainStart + driftCompOff
	driftCompSource := fmt.Sprintf("%d:%s", driftCompTS, signalIncomingSourceID(thread, driftCompACI, driftCompTS, ""))
	driftCompNearID := fmt.Sprintf("signal:%d", driftCompTS+2_000)
	if err := b.store.UpsertMessage(&db.Message{
		MessageID: "signal:" + driftCompSource, ConversationID: thread, SenderName: "Other", SenderNumber: driftCompACI,
		Body: "drifted composite original", TimestampMS: driftCompTS + 5_000, Status: "sent", IsFromMe: true,
		SourcePlatform: "signal", SourceID: driftCompSource,
	}); err != nil {
		t.Fatal(err)
	}
	if err := b.store.UpsertMessage(&db.Message{
		MessageID: driftCompNearID, ConversationID: thread, SenderName: "Me", SenderNumber: chainMe,
		Body: "drifted composite nearby untouched", TimestampMS: driftCompTS + 2_000, Status: "sent", IsFromMe: true,
		SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", driftCompTS+2_000),
	}); err != nil {
		t.Fatal(err)
	}
	chainStep{at: driftCompOff + 7_000, target: driftCompOff, body: "must not overwrite drifted composite nearby", kind: "edit", mine: true}.receive(b)
	if gotNear, err := b.store.GetMessageByID(driftCompNearID); err != nil || gotNear == nil || gotNear.Body != "drifted composite nearby untouched" {
		t.Fatalf("drifted composite fallback with unresolved ACI overwrote nearby send: %+v, %v", gotNear, err)
	}

	// Legacy outgoing edit authorization must enforce unified 1:1 alias
	// uniqueness across cached and persisted mappings: conflicting cached A->P
	// + cached B->P, or cached A->P + persisted B->P, must reject EditMessage
	// with ErrEditNotEditable.
	const conflictPhone = "+15550008899"
	const conflictACIA = "aaaa1111-bbbb-2222-cccc-333344445555"
	const conflictACIB = "bbbb2222-cccc-3333-dddd-444455556666"
	const conflictEditTS = chainStart + 160_000
	conflictMsgID := fmt.Sprintf("signal:%d", conflictEditTS)
	if err := b.store.UpsertMessage(&db.Message{
		MessageID: conflictMsgID, ConversationID: thread, SenderName: "Acct A", SenderNumber: conflictACIA,
		Body: "acct A numeric outgoing", TimestampMS: conflictEditTS, Status: "sent", IsFromMe: true,
		SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", conflictEditTS),
	}); err != nil {
		t.Fatal(err)
	}
	b.mu.Lock()
	b.account = conflictPhone
	b.contactByACI = map[string]string{
		conflictACIA: conflictPhone,
		conflictACIB: conflictPhone,
	}
	b.mu.Unlock()
	if _, err := b.EditMessage(thread, conflictMsgID, "should fail cached conflict"); !errors.Is(err, ErrEditNotEditable) {
		t.Fatalf("EditMessage(conflicting cached ACIs) = %v, want ErrEditNotEditable", err)
	}
	// Also test cached A->P conflicting with persisted B->P.
	if err := b.store.RecordSignalAccountAlias(conflictPhone, conflictACIB); err != nil {
		t.Fatal(err)
	}
	b.mu.Lock()
	b.contactByACI = map[string]string{conflictACIA: conflictPhone}
	b.mu.Unlock()
	if _, err := b.EditMessage(thread, conflictMsgID, "should fail cached-vs-persisted conflict"); !errors.Is(err, ErrEditNotEditable) {
		t.Fatalf("EditMessage(cached A->P vs persisted B->P) = %v, want ErrEditNotEditable", err)
	}

	// Outbound quote resolution (signalQuoteSpec) must also preserve explicit
	// author A instead of collapsing A to P under conflicting cached/persisted
	// aliases.
	if spec, err := b.signalQuoteSpec(thread, conflictMsgID, conflictPhone); err != nil || spec.author != conflictACIA {
		t.Fatalf("signalQuoteSpec(cached A->P vs persisted B->P) = (%+v, %v), want author=%q", spec, err, conflictACIA)
	}
	b.mu.Lock()
	b.contactByACI = map[string]string{
		conflictACIA: conflictPhone,
		conflictACIB: conflictPhone,
	}
	b.mu.Unlock()
	if spec, err := b.signalQuoteSpec(thread, conflictMsgID, conflictPhone); err != nil || spec.author != conflictACIA {
		t.Fatalf("signalQuoteSpec(conflicting cached A->P & B->P) = (%+v, %v), want author=%q", spec, err, conflictACIA)
	}

	// Incoming group edit identifying A by service ID must NOT collapse to P
	// and edit a P-owned message when A and B both map to P.
	const grpID = "group-ambig-1"
	const grpConv = "signal-group:" + grpID
	const grpTS = chainStart + 170_000
	grpPMsgID := "signal:" + signalIncomingSourceID(grpConv, conflictPhone, grpTS, "")
	if err := b.store.UpsertMessage(&db.Message{
		MessageID: grpPMsgID, ConversationID: grpConv, SenderName: "P", SenderNumber: conflictPhone,
		Body: "P original in group", TimestampMS: grpTS, Status: "received", IsFromMe: false,
		SourcePlatform: "signal", SourceID: strings.TrimPrefix(grpPMsgID, "signal:"),
	}); err != nil {
		t.Fatal(err)
	}
	if err := b.handleEditMessage("+15559990000", &signalEnvelope{
		SourceUUID: conflictACIA,
		Timestamp:  grpTS + 5_000,
		EditMessage: &signalEditMessage{
			TargetSentTimestamp: grpTS,
			DataMessage: &signalDataMessage{
				Timestamp: grpTS + 5_000,
				Message:   "A must not overwrite P",
				GroupInfo: &signalGroupInfo{GroupID: grpID, GroupName: "Ambig Group"},
			},
		},
	}, false); err != nil && !errors.Is(err, errSignalEditTargetNotFound) {
		t.Fatalf("handleEditMessage(ambiguous group ACI) = %v", err)
	}
	if gotGrpP, err := b.store.GetMessageByID(grpPMsgID); err != nil || gotGrpP == nil || gotGrpP.Body != "P original in group" {
		t.Fatalf("ambiguous ACI group edit overwrote P-owned message: %+v, %v", gotGrpP, err)
	}

	// Senderless Desktop signal:local: row at exact T must stop speculative
	// editing of an unrelated phone-number outgoing message at T+2s.
	b.mu.Lock()
	b.account = chainMe
	b.contactByACI = map[string]string{}
	b.mu.Unlock()
	const slDeskOff = int64(180_000)
	const slDeskTS = chainStart + slDeskOff
	slDeskID := localOutgoingMessageID(thread, slDeskTS, "")
	slNearID := fmt.Sprintf("signal:%d", slDeskTS+2_000)
	if err := b.store.UpsertMessage(&db.Message{
		MessageID: slDeskID, ConversationID: thread, SenderName: "Me", SenderNumber: "",
		Body: "senderless desktop local at T", TimestampMS: slDeskTS, Status: "sent", IsFromMe: true,
		SourcePlatform: "signal", SourceID: strings.TrimPrefix(slDeskID, "signal:"),
	}); err != nil {
		t.Fatal(err)
	}
	if err := b.store.UpsertMessage(&db.Message{
		MessageID: slNearID, ConversationID: thread, SenderName: "Me", SenderNumber: chainMe,
		Body: "senderless nearby untouched", TimestampMS: slDeskTS + 2_000, Status: "sent", IsFromMe: true,
		SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", slDeskTS+2_000),
	}); err != nil {
		t.Fatal(err)
	}
	slEditLine := fmt.Sprintf(`{"envelope":{"sourceNumber":%q,"timestamp":%d,"syncMessage":{"sentMessage":{"destinationNumber":%q,"timestamp":%d,"editMessage":{"targetSentTimestamp":%d,"dataMessage":{"timestamp":%d,"message":"must not edit nearby via senderless local"}}}}}}`, chainMe, slDeskTS+5_000, chainTaylor, slDeskTS+5_000, slDeskTS, slDeskTS+5_000)
	if resolved, err := b.processReceiveLine(chainMe, []byte(slEditLine), false); err != nil || !resolved {
		t.Fatalf("processReceiveLine(edit with senderless local) = (%v, %v), want (true, nil)", resolved, err)
	}
	if gotSLNear, err := b.store.GetMessageByID(slNearID); err != nil || gotSLNear == nil || gotSLNear.Body != "senderless nearby untouched" {
		t.Fatalf("edit targeting senderless Desktop local overwrote nearby send: %+v, %v", gotSLNear, err)
	}
	if gotSLLocal, err := b.store.GetMessageByID(slDeskID); err != nil || gotSLLocal == nil || gotSLLocal.Body != "senderless desktop local at T" {
		t.Fatalf("senderless Desktop local was mutated unexpectedly: %+v, %v", gotSLLocal, err)
	}
	if slPh := b.findSignalMissingEditAlias(thread, slDeskTS, chainMe, true); slPh == nil || slPh.Body != "must not edit nearby via senderless local" {
		t.Fatalf("recovery did not preserve separate edit placeholder beside senderless Desktop local: %+v", slPh)
	}

	// Crowded exact timestamp (10+ incoming messages sorting before a senderless
	// Desktop signal:local: row at T) must still prevent speculative editing of
	// an unrelated outgoing message at T+2s.
	const crowdOff = int64(190_000)
	const crowdTS = chainStart + crowdOff
	for i := 0; i < 12; i++ {
		incID := fmt.Sprintf("signal:%040x", i+1)
		if err := b.store.UpsertMessage(&db.Message{
			MessageID: incID, ConversationID: thread, SenderName: "Peer", SenderNumber: fmt.Sprintf("+155500020%02d", i),
			Body: fmt.Sprintf("crowd incoming %d", i), TimestampMS: crowdTS, Status: "received", IsFromMe: false,
			SourcePlatform: "signal", SourceID: strings.TrimPrefix(incID, "signal:"),
		}); err != nil {
			t.Fatal(err)
		}
	}
	crowdLocalID := localOutgoingMessageID(thread, crowdTS, "")
	crowdNearID := fmt.Sprintf("signal:%d", crowdTS+2_000)
	if err := b.store.UpsertMessage(&db.Message{
		MessageID: crowdLocalID, ConversationID: thread, SenderName: "Me", SenderNumber: "",
		Body: "crowded senderless local at T", TimestampMS: crowdTS, Status: "sent", IsFromMe: true,
		SourcePlatform: "signal", SourceID: strings.TrimPrefix(crowdLocalID, "signal:"),
	}); err != nil {
		t.Fatal(err)
	}
	if err := b.store.UpsertMessage(&db.Message{
		MessageID: crowdNearID, ConversationID: thread, SenderName: "Me", SenderNumber: chainMe,
		Body: "crowded nearby untouched", TimestampMS: crowdTS + 2_000, Status: "sent", IsFromMe: true,
		SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", crowdTS+2_000),
	}); err != nil {
		t.Fatal(err)
	}
	chainStep{at: crowdOff + 5_000, target: crowdOff, body: "must not edit crowded nearby", kind: "edit", mine: true}.receive(b)
	if gotCrowdNear, err := b.store.GetMessageByID(crowdNearID); err != nil || gotCrowdNear == nil || gotCrowdNear.Body != "crowded nearby untouched" {
		t.Fatalf("crowded-timestamp edit with senderless local overwrote nearby send: %+v, %v", gotCrowdNear, err)
	}

	// Durable ingress capture (resolveContactAddressAtCapture / observeIngress)
	// must NOT emit an ambiguous phone ResolvedSource when two ACIs map to the
	// same phone, so the v2 decoder preserves the explicit ACI identity.
	b.mu.Lock()
	b.contactByACI = map[string]string{
		conflictACIA: conflictPhone,
		conflictACIB: conflictPhone,
	}
	b.mu.Unlock()
	if gotCap := b.resolveContactAddressAtCapture(conflictACIA); gotCap != "" {
		t.Fatalf("resolveContactAddressAtCapture(ambiguous ACI) = %q, want empty", gotCap)
	}
	var capturedLines []IngressLine
	stopObserve := b.ObserveIngressLine(func(line IngressLine) {
		capturedLines = append(capturedLines, line)
	})
	defer stopObserve()
	ambigLine := fmt.Sprintf(`{"envelope":{"sourceUuid":%q,"timestamp":%d,"editMessage":{"targetSentTimestamp":%d,"dataMessage":{"timestamp":%d,"message":"v2 ingress edit","groupInfo":{"groupId":%q}}}}}`, conflictACIA, grpTS+6_000, grpTS, grpTS+6_000, grpID)
	if _, err := b.processReceiveLine(chainMe, []byte(ambigLine), false); err != nil {
		t.Fatalf("processReceiveLine(ambiguous ACI edit) = %v", err)
	}
	if len(capturedLines) != 1 || capturedLines[0].ResolvedSource != "" {
		t.Fatalf("captured IngressLine.ResolvedSource for ambiguous ACI = %+v, want empty ResolvedSource", capturedLines)
	}
	// Verify placeholder recovery preserved P's message untouched AND created
	// a separate placeholder for A instead of looping on target-not-found.
	if gotGrpPAfter, err := b.store.GetMessageByID(grpPMsgID); err != nil || gotGrpPAfter == nil || gotGrpPAfter.Body != "P original in group" {
		t.Fatalf("recovery edit overwrote P-owned message: %+v, %v", gotGrpPAfter, err)
	}

	// Fuzzy body+drift sync match at T+2s must NOT consume an explicit
	// missing-edit placeholder belonging to T.
	b.mu.Lock()
	b.account = chainMe
	b.contactByACI = map[string]string{}
	b.mu.Unlock()
	const phSyncOff = int64(200_000)
	const phSyncTS = chainStart + phSyncOff
	phID := fmt.Sprintf("signal:missing-edit:%d", phSyncTS)
	if err := b.store.UpsertMessage(&db.Message{
		MessageID: phID, ConversationID: thread, SenderName: "Me", SenderNumber: chainMe,
		Body: "OK", TimestampMS: phSyncTS, Status: "sent", IsFromMe: true, Edited: true,
		SourcePlatform: "signal", SourceID: strings.TrimPrefix(phID, "signal:"),
	}); err != nil {
		t.Fatal(err)
	}
	otherDeskID := localOutgoingMessageID(thread, phSyncTS+2_000, "")
	if err := b.store.UpsertMessage(&db.Message{
		MessageID: otherDeskID, ConversationID: thread, SenderName: "Me", SenderNumber: chainMe,
		Body: "OK", TimestampMS: phSyncTS + 2_000, Status: "sent", IsFromMe: true,
		SourcePlatform: "signal", SourceID: strings.TrimPrefix(otherDeskID, "signal:"),
	}); err != nil {
		t.Fatal(err)
	}
	chainStep{at: phSyncOff, body: "original before edit", mine: true}.receive(b)
	if gotOther, err := b.store.GetMessageByID(otherDeskID); err != nil || gotOther == nil || gotOther.Edited {
		t.Fatalf("separate Desktop message at T+2s consumed T's placeholder: %+v, %v", gotOther, err)
	}
	if gotT, err := b.store.GetMessageByID(fmt.Sprintf("signal:%d", phSyncTS)); err != nil || gotT == nil || gotT.Body != "OK" || !gotT.Edited {
		t.Fatalf("T did not complete its own placeholder: %+v, %v", gotT, err)
	}

	// Ambiguous ACIs A & B sharing cached phone P must NOT collapse to P in
	// live group reactions: a reaction targeting A must not hit P's message at
	// the same timestamp, and A's and B's reactions must keep distinct actor keys
	// so B's removal cannot erase A's reaction.
	b.mu.Lock()
	b.account = chainMe
	b.contactByACI = map[string]string{
		conflictACIA: conflictPhone,
		conflictACIB: conflictPhone,
	}
	b.mu.Unlock()
	const rxGrpTS = chainStart + 210_000
	rxGrpPMsgID := "signal:" + signalIncomingSourceID(grpConv, conflictPhone, rxGrpTS, "")
	rxGrpAMsgID := "signal:" + signalIncomingSourceID(grpConv, conflictACIA, rxGrpTS, "")
	for _, m := range []*db.Message{
		{
			MessageID: rxGrpPMsgID, ConversationID: grpConv, SenderName: "PhonePeer", SenderNumber: conflictPhone,
			Body: "P msg in group", TimestampMS: rxGrpTS, Status: "received", IsFromMe: false,
			SourcePlatform: "signal", SourceID: strings.TrimPrefix(rxGrpPMsgID, "signal:"),
		},
		{
			MessageID: rxGrpAMsgID, ConversationID: grpConv, SenderName: "ACIA", SenderNumber: conflictACIA,
			Body: "A msg in group", TimestampMS: rxGrpTS, Status: "received", IsFromMe: false,
			SourcePlatform: "signal", SourceID: strings.TrimPrefix(rxGrpAMsgID, "signal:"),
		},
	} {
		if err := b.store.UpsertMessage(m); err != nil {
			t.Fatal(err)
		}
	}
	// A and B both react 👍 to A's message at rxGrpTS; then B removes 👍.
	// P's message at rxGrpTS must remain untouched, and A's 👍 must survive B's removal.
	reactALine := fmt.Sprintf(`{"envelope":{"sourceUuid":%q,"timestamp":%d,"serverReceivedTimestamp":%d,"dataMessage":{"timestamp":%d,"groupInfo":{"groupId":%q},"reaction":{"emoji":"👍","targetAuthorUuid":%q,"targetSentTimestamp":%d,"isRemove":false}}}}`, conflictACIA, rxGrpTS+1_000, rxGrpTS+1_000, rxGrpTS+1_000, grpID, conflictACIA, rxGrpTS)
	reactBLine := fmt.Sprintf(`{"envelope":{"sourceUuid":%q,"timestamp":%d,"serverReceivedTimestamp":%d,"dataMessage":{"timestamp":%d,"groupInfo":{"groupId":%q},"reaction":{"emoji":"👍","targetAuthorUuid":%q,"targetSentTimestamp":%d,"isRemove":false}}}}`, conflictACIB, rxGrpTS+2_000, rxGrpTS+2_000, rxGrpTS+2_000, grpID, conflictACIA, rxGrpTS)
	removeBLine := fmt.Sprintf(`{"envelope":{"sourceUuid":%q,"timestamp":%d,"serverReceivedTimestamp":%d,"dataMessage":{"timestamp":%d,"groupInfo":{"groupId":%q},"reaction":{"emoji":"👍","targetAuthorUuid":%q,"targetSentTimestamp":%d,"isRemove":true}}}}`, conflictACIB, rxGrpTS+3_000, rxGrpTS+3_000, rxGrpTS+3_000, grpID, conflictACIA, rxGrpTS)
	for _, rawLine := range []string{reactALine, reactBLine, removeBLine} {
		if _, err := b.processReceiveLine(chainMe, []byte(rawLine), false); err != nil {
			t.Fatalf("processReceiveLine(ambiguous group reaction) = %v", err)
		}
	}
	if gotP, err := b.store.GetMessageByID(rxGrpPMsgID); err != nil || gotP == nil || gotP.Reactions != "" {
		t.Fatalf("ambiguous ACI reaction leaked onto P's group message: %+v, %v", gotP, err)
	}
	if gotA, err := b.store.GetMessageByID(rxGrpAMsgID); err != nil || gotA == nil || !strings.Contains(gotA.Reactions, conflictACIA) || strings.Contains(gotA.Reactions, conflictACIB) {
		t.Fatalf("ambiguous ACI B removal erased A's reaction or left B behind: %+v, %v", gotA, err)
	}

	// Combined phone + ACI payloads with ambiguous phone P (A & B both mapped
	// to P) must preserve explicit ACIs for quotes, reaction targets, and actor
	// removals instead of collapsing onto P.
	const combGrpTS = chainStart + 220_000
	combPMsgID := "signal:" + signalIncomingSourceID(grpConv, conflictPhone, combGrpTS, "")
	combAMsgID := "signal:" + signalIncomingSourceID(grpConv, conflictACIA, combGrpTS, "")
	for _, m := range []*db.Message{
		{
			MessageID: combPMsgID, ConversationID: grpConv, SenderName: "PhonePeer", SenderNumber: conflictPhone,
			Body: "P combined msg", TimestampMS: combGrpTS, Status: "received", IsFromMe: false,
			SourcePlatform: "signal", SourceID: strings.TrimPrefix(combPMsgID, "signal:"),
		},
		{
			MessageID: combAMsgID, ConversationID: grpConv, SenderName: "ACIA", SenderNumber: conflictACIA,
			Body: "A combined msg", TimestampMS: combGrpTS, Status: "received", IsFromMe: false,
			SourcePlatform: "signal", SourceID: strings.TrimPrefix(combAMsgID, "signal:"),
		},
	} {
		if err := b.store.UpsertMessage(m); err != nil {
			t.Fatal(err)
		}
	}
	combQuoteLine := fmt.Sprintf(`{"envelope":{"sourceNumber":%q,"sourceUuid":%q,"timestamp":%d,"dataMessage":{"timestamp":%d,"message":"combined quote reply","groupInfo":{"groupId":%q},"quote":{"id":%d,"author":%q,"authorNumber":%q,"authorUuid":%q,"text":"A combined msg"}}}}`,
		conflictPhone, conflictACIB, combGrpTS+1_000, combGrpTS+1_000, grpID, combGrpTS, conflictPhone, conflictPhone, conflictACIA)
	combReactALine := fmt.Sprintf(`{"envelope":{"sourceNumber":%q,"sourceUuid":%q,"timestamp":%d,"serverReceivedTimestamp":%d,"dataMessage":{"timestamp":%d,"groupInfo":{"groupId":%q},"reaction":{"emoji":"🔥","targetAuthorNumber":%q,"targetAuthorUuid":%q,"targetSentTimestamp":%d,"isRemove":false}}}}`,
		conflictPhone, conflictACIA, combGrpTS+2_000, combGrpTS+2_000, combGrpTS+2_000, grpID, conflictPhone, conflictACIA, combGrpTS)
	combReactBLine := fmt.Sprintf(`{"envelope":{"sourceNumber":%q,"sourceUuid":%q,"timestamp":%d,"serverReceivedTimestamp":%d,"dataMessage":{"timestamp":%d,"groupInfo":{"groupId":%q},"reaction":{"emoji":"🔥","targetAuthorNumber":%q,"targetAuthorUuid":%q,"targetSentTimestamp":%d,"isRemove":false}}}}`,
		conflictPhone, conflictACIB, combGrpTS+3_000, combGrpTS+3_000, combGrpTS+3_000, grpID, conflictPhone, conflictACIA, combGrpTS)
	combRemoveBLine := fmt.Sprintf(`{"envelope":{"sourceNumber":%q,"sourceUuid":%q,"timestamp":%d,"serverReceivedTimestamp":%d,"dataMessage":{"timestamp":%d,"groupInfo":{"groupId":%q},"reaction":{"emoji":"🔥","targetAuthorNumber":%q,"targetAuthorUuid":%q,"targetSentTimestamp":%d,"isRemove":true}}}}`,
		conflictPhone, conflictACIB, combGrpTS+4_000, combGrpTS+4_000, combGrpTS+4_000, grpID, conflictPhone, conflictACIA, combGrpTS)
	for _, rawLine := range []string{combQuoteLine, combReactALine, combReactBLine, combRemoveBLine} {
		if _, err := b.processReceiveLine(chainMe, []byte(rawLine), false); err != nil {
			t.Fatalf("processReceiveLine(combined ambiguous phone+ACI) = %v", err)
		}
	}
	// Verify durable ingress capture preserved explicit ACI on combined
	// phone+ACI payloads for both actor (ResolvedSource) and reaction target
	// (ResolvedReactionTarget).
	var foundCombCapture bool
	for _, capLine := range capturedLines {
		if capLine.ResolvedSource == conflictACIA && capLine.ResolvedReactionTarget == conflictACIA {
			foundCombCapture = true
			break
		}
	}
	if !foundCombCapture {
		t.Fatalf("durable ingress capture did not preserve explicit ACI on combined phone+ACI reaction: %+v", capturedLines)
	}
	combReplyID := "signal:" + signalIncomingSourceID(grpConv, conflictACIB, combGrpTS+1_000, "")
	if gotReply, err := b.store.GetMessageByID(combReplyID); err != nil || gotReply == nil || gotReply.ReplyToID != combAMsgID {
		t.Fatalf("combined phone+ACI quote linked to %+v, want ReplyToID=%q (not P=%q), err=%v", gotReply, combAMsgID, combPMsgID, err)
	}
	if gotCombP, err := b.store.GetMessageByID(combPMsgID); err != nil || gotCombP == nil || gotCombP.Reactions != "" {
		t.Fatalf("combined phone+ACI reaction leaked onto P's group message: %+v, %v", gotCombP, err)
	}
	if gotCombA, err := b.store.GetMessageByID(combAMsgID); err != nil || gotCombA == nil || !strings.Contains(gotCombA.Reactions, conflictACIA) || strings.Contains(gotCombA.Reactions, conflictACIB) {
		t.Fatalf("combined phone+ACI B removal erased A's reaction or left B behind: %+v, %v", gotCombA, err)
	}

	// Incremental phone/ACI ambiguity across restart:
	// 1) Group message arrives from (P, A) at T before ambiguity exists (stored under P).
	// 2) Later envelope from (P, B) establishes phone ambiguity durably.
	// 3) After restart (fresh Bridge with empty caches), an A-specific quote
	//    still resolves to the original message, a B-specific quote does NOT,
	//    and replaying the original (P, A) envelope updates in place without
	//    creating a duplicate message.
	const incPhone = "+15558881234"
	const incACIA = "aaaaaaaa-1111-4444-8888-111111111111"
	const incACIB = "bbbbbbbb-2222-4444-8888-222222222222"
	const incGroupID = "group-incremental-ambig"
	const incGroupConv = "signal-group:" + incGroupID
	const incTS = chainStart + 240_000
	incLineA := fmt.Sprintf(`{"envelope":{"sourceNumber":%q,"sourceUuid":%q,"timestamp":%d,"dataMessage":{"timestamp":%d,"message":"first from A","groupInfo":{"groupId":%q,"groupName":"Inc Group"}}}}`,
		incPhone, incACIA, incTS, incTS, incGroupID)
	incLineB := fmt.Sprintf(`{"envelope":{"sourceNumber":%q,"sourceUuid":%q,"timestamp":%d,"dataMessage":{"timestamp":%d,"message":"second from B","groupInfo":{"groupId":%q,"groupName":"Inc Group"}}}}`,
		incPhone, incACIB, incTS+1_000, incTS+1_000, incGroupID)
	if _, err := b.processReceiveLine(chainMe, []byte(incLineA), false); err != nil {
		t.Fatalf("processReceiveLine(incLineA): %v", err)
	}
	origIncID := "signal:" + signalIncomingSourceID(incGroupConv, incPhone, incTS, "")
	if orig, err := b.store.GetMessageByID(origIncID); err != nil || orig == nil {
		t.Fatalf("original incremental message not stored under %q: %+v, %v", origIncID, orig, err)
	}
	if _, err := b.processReceiveLine(chainMe, []byte(incLineB), false); err != nil {
		t.Fatalf("processReceiveLine(incLineB): %v", err)
	}
	// Simulate process restart with a fresh Bridge sharing only the SQLite store.
	restarted := &Bridge{
		store:   b.store,
		logger:  zerolog.Nop(),
		account: chainMe,
	}
	if !restarted.isAmbiguousPhoneNumber(incPhone) {
		t.Fatalf("restarted Bridge did not retain ambiguity for %q", incPhone)
	}
	quoteALine := fmt.Sprintf(`{"envelope":{"sourceNumber":"+15557770001","timestamp":%d,"dataMessage":{"timestamp":%d,"message":"quote A after restart","groupInfo":{"groupId":%q},"quote":{"id":%d,"author":%q,"authorNumber":%q,"authorUuid":%q,"text":"first from A"}}}}`,
		incTS+2_000, incTS+2_000, incGroupID, incTS, incPhone, incPhone, incACIA)
	quoteBLine := fmt.Sprintf(`{"envelope":{"sourceNumber":"+15557770002","timestamp":%d,"dataMessage":{"timestamp":%d,"message":"quote B after restart","groupInfo":{"groupId":%q},"quote":{"id":%d,"author":%q,"authorNumber":%q,"authorUuid":%q,"text":"first from A"}}}}`,
		incTS+3_000, incTS+3_000, incGroupID, incTS, incPhone, incPhone, incACIB)
	for _, rawLine := range []string{quoteALine, quoteBLine, incLineA} {
		if _, err := restarted.processReceiveLine(chainMe, []byte(rawLine), false); err != nil {
			t.Fatalf("restarted.processReceiveLine(): %v", err)
		}
	}
	quoteAReplyID := "signal:" + signalIncomingSourceID(incGroupConv, "+15557770001", incTS+2_000, "")
	if gotQA, err := b.store.GetMessageByID(quoteAReplyID); err != nil || gotQA == nil || gotQA.ReplyToID != origIncID {
		t.Fatalf("A-specific quote after restart linked to %+v, want ReplyToID=%q, err=%v", gotQA, origIncID, err)
	}
	quoteBReplyID := "signal:" + signalIncomingSourceID(incGroupConv, "+15557770002", incTS+3_000, "")
	if gotQB, err := b.store.GetMessageByID(quoteBReplyID); err != nil || gotQB == nil || gotQB.ReplyToID != "" {
		t.Fatalf("B-specific quote wrongly matched A's message: %+v, err=%v", gotQB, err)
	}
	// Replaying incLineA after restart must NOT create a duplicate message row.
	incMsgs, err := b.store.GetMessagesByConversation(incGroupConv, 20)
	if err != nil {
		t.Fatalf("GetMessagesByConversation(incGroupConv): %v", err)
	}
	if len(incMsgs) != 4 {
		t.Fatalf("incGroupConv message count after replay = %d, want 4 (no duplicate on replay)", len(incMsgs))
	}

	// Direct-message replay after incremental phone/ACI ambiguity across
	// restart: original DM from (dmPhone, dmACIA) was stored in signal:dmPhone;
	// after (dmPhone, dmACIB) establishes ambiguity and restart occurs,
	// replaying the original (dmPhone, dmACIA) envelope must update the
	// existing row in signal:dmPhone rather than creating a duplicate row in
	// signal:dmACIA.
	const dmPhone = "+15558882345"
	const dmACIA = "dddddddd-1111-4444-8888-111111111111"
	const dmACIB = "eeeeeeee-2222-4444-8888-222222222222"
	const dmTS = chainStart + 250_000
	dmLineA := fmt.Sprintf(`{"envelope":{"sourceNumber":%q,"sourceUuid":%q,"timestamp":%d,"dataMessage":{"timestamp":%d,"message":"dm first from A"}}}`,
		dmPhone, dmACIA, dmTS, dmTS)
	dmLineB := fmt.Sprintf(`{"envelope":{"sourceNumber":%q,"sourceUuid":%q,"timestamp":%d,"dataMessage":{"timestamp":%d,"message":"dm second from B"}}}`,
		dmPhone, dmACIB, dmTS+1_000, dmTS+1_000)
	if _, err := b.processReceiveLine(chainMe, []byte(dmLineA), false); err != nil {
		t.Fatalf("processReceiveLine(dmLineA): %v", err)
	}
	if _, err := b.processReceiveLine(chainMe, []byte(dmLineB), false); err != nil {
		t.Fatalf("processReceiveLine(dmLineB): %v", err)
	}
	restartedDM := &Bridge{
		store:   b.store,
		logger:  zerolog.Nop(),
		account: chainMe,
	}
	if _, err := restartedDM.processReceiveLine(chainMe, []byte(dmLineA), false); err != nil {
		t.Fatalf("restartedDM.processReceiveLine(dmLineA replay): %v", err)
	}
	dmPhoneMsgs, err := b.store.GetMessagesByConversation("signal:"+dmPhone, 20)
	if err != nil {
		t.Fatalf("GetMessagesByConversation(signal:%s): %v", dmPhone, err)
	}
	if len(dmPhoneMsgs) != 1 {
		t.Fatalf("direct chat signal:%s message count after replay = %d, want 1", dmPhone, len(dmPhoneMsgs))
	}
	dmACIMsgs, err := b.store.GetMessagesByConversation("signal:"+dmACIA, 20)
	if err != nil {
		t.Fatalf("GetMessagesByConversation(signal:%s): %v", dmACIA, err)
	}
	if len(dmACIMsgs) != 0 {
		t.Fatalf("direct-message replay duplicated row into signal:%s: %+v", dmACIA, dmACIMsgs)
	}

	// ACI-only reaction target resolution at capture must match incoming author
	// resolution: unambiguous 1:1 ACI resolves to phone; ambiguous ACI returns "".
	const rxACI = "cccccccc-3333-4444-8888-333333333333"
	const rxPhone = "+15558889999"
	restarted.mu.Lock()
	restarted.contactByACI = map[string]string{rxACI: rxPhone}
	restarted.mu.Unlock()
	if got := restarted.resolveReactionTargetAtCapture(&signalReaction{TargetAuthorUUID: rxACI}); got != rxPhone {
		t.Fatalf("resolveReactionTargetAtCapture(unambiguous ACI-only) = %q, want %q", got, rxPhone)
	}
	if got := restarted.resolveReactionTargetAtCapture(&signalReaction{TargetAuthorUUID: incACIA}); got != "" {
		t.Fatalf("resolveReactionTargetAtCapture(ambiguous ACI-only) = %q, want empty", got)
	}

	// Nested editMessage.dataMessage.quote (both incoming and sent-sync) must
	// also observe (authorNumber, authorUuid) pairs before resolving the quote,
	// so if an edit is the first envelope introducing a conflicting ACI B for
	// phone P, it cannot link to A's earlier phone-keyed message.
	const editAmbPhone = "+15558883456"
	const editAmbACIA = "12121212-1111-4444-8888-111111111111"
	const editAmbACIB = "34343434-2222-4444-8888-222222222222"
	const editAmbGrpID = "group-edit-quote-ambig"
	const editAmbConv = "signal-group:" + editAmbGrpID
	const editAmbTS = chainStart + 260_000
	editAmbOrigLine := fmt.Sprintf(`{"envelope":{"sourceNumber":%q,"sourceUuid":%q,"timestamp":%d,"dataMessage":{"timestamp":%d,"message":"orig A in edit-ambig group","groupInfo":{"groupId":%q,"groupName":"Edit Ambig Group"}}}}`,
		editAmbPhone, editAmbACIA, editAmbTS, editAmbTS, editAmbGrpID)
	editAmbReplyLine := fmt.Sprintf(`{"envelope":{"sourceNumber":"+15557770003","timestamp":%d,"dataMessage":{"timestamp":%d,"message":"initial reply without quote","groupInfo":{"groupId":%q}}}}`,
		editAmbTS+1_000, editAmbTS+1_000, editAmbGrpID)
	editAmbEditLine := fmt.Sprintf(`{"envelope":{"sourceNumber":"+15557770003","timestamp":%d,"editMessage":{"targetSentTimestamp":%d,"dataMessage":{"timestamp":%d,"message":"edited reply quoting B","groupInfo":{"groupId":%q},"quote":{"id":%d,"author":%q,"authorNumber":%q,"authorUuid":%q,"text":"orig A in edit-ambig group"}}}}}`,
		editAmbTS+2_000, editAmbTS+1_000, editAmbTS+2_000, editAmbGrpID, editAmbTS, editAmbPhone, editAmbPhone, editAmbACIB)
	for _, rawLine := range []string{editAmbOrigLine, editAmbReplyLine, editAmbEditLine} {
		if _, err := restarted.processReceiveLine(chainMe, []byte(rawLine), false); err != nil {
			t.Fatalf("restarted.processReceiveLine(edit-quote ambig): %v", err)
		}
	}
	editAmbReplyID := "signal:" + signalIncomingSourceID(editAmbConv, "+15557770003", editAmbTS+1_000, "")
	if gotEditReply, err := b.store.GetMessageByID(editAmbReplyID); err != nil || gotEditReply == nil || gotEditReply.ReplyToID != "" {
		t.Fatalf("edited reply introducing conflicting ACI B wrongly linked to A's message: %+v, err=%v", gotEditReply, err)
	}

	// Live DM reply after incremental phone reuse must stay in A's exclusive
	// signal:<phone> thread (matching Desktop import) AND link to A's original
	// message, while outbound send on signal:<phone> must route to A's verified
	// ACI rather than the reused phone number (and reject ambiguous phones
	// without an exclusive ACI).
	liveDMReplyLine := fmt.Sprintf(`{"envelope":{"sourceNumber":%q,"sourceUuid":%q,"timestamp":%d,"dataMessage":{"timestamp":%d,"message":"live reply from A after reuse","quote":{"id":%d,"author":%q,"authorNumber":%q,"authorUuid":%q,"text":"dm first from A"}}}}`,
		dmPhone, dmACIA, dmTS+5_000, dmTS+5_000, dmTS, dmPhone, dmPhone, dmACIA)
	if _, err := restartedDM.processReceiveLine(chainMe, []byte(liveDMReplyLine), false); err != nil {
		t.Fatalf("restartedDM.processReceiveLine(liveDMReplyLine): %v", err)
	}
	dmOrigID := "signal:" + signalIncomingSourceID("signal:"+dmPhone, dmPhone, dmTS, "")
	dmLiveReplyID := "signal:" + signalIncomingSourceID("signal:"+dmPhone, dmACIA, dmTS+5_000, "")
	if gotLiveReply, err := b.store.GetMessageByID(dmLiveReplyID); err != nil || gotLiveReply == nil || gotLiveReply.ConversationID != "signal:"+dmPhone || gotLiveReply.ReplyToID != dmOrigID {
		t.Fatalf("live DM reply after phone reuse = (%+v, %v), want ConversationID=%q ReplyToID=%q", gotLiveReply, err, "signal:"+dmPhone, dmOrigID)
	}
	if dmACIMsgsAfter, err := b.store.GetMessagesByConversation("signal:"+dmACIA, 20); err != nil || len(dmACIMsgsAfter) != 0 {
		t.Fatalf("live DM reply split into signal:%s: %+v, %v", dmACIA, dmACIMsgsAfter, err)
	}
	// Outbound recipient resolution on signal:<dmPhone> must route to dmACIA,
	// never the reused phone number.
	if gotTarget, isGroup, err := restartedDM.resolveOutboundConversationTarget("signal:" + dmPhone); err != nil || isGroup || !strings.EqualFold(gotTarget, dmACIA) {
		t.Fatalf("resolveOutboundConversationTarget(exclusive ambiguous DM) = (%q, %v, %v), want (%q, false, nil)", gotTarget, isGroup, err, dmACIA)
	}
	// An ambiguous phone thread with NO exclusive author ACI must fail closed.
	if gotTarget, _, err := restartedDM.resolveOutboundConversationTarget("signal:" + editAmbPhone); err == nil {
		t.Fatalf("resolveOutboundConversationTarget(ambiguous phone without exclusive ACI) = (%q, nil), want error", gotTarget)
	}

	// Chained incoming edits after phone reuse on an UNREPLAYED phone-keyed
	// message (whose stored SenderNumber is STILL the phone, not the ACI!):
	// Edit #1 targets original ts (found via FindSignalMessageByAuthorACI),
	// Edit #2 targets Edit #1's timestamp (must find the phone-keyed row via
	// SignalMessagesEditedAt + SignalMessageAuthorACI), while B's edit targeting
	// Edit #1 must be rejected.
	const freshPhone = "+15558889012"
	const freshACIA = "a1a1a1a1-1111-4444-8888-111111111111"
	const freshACIB = "b2b2b2b2-2222-4444-8888-222222222222"
	const freshTS = chainStart + 270_000
	freshLineA := fmt.Sprintf(`{"envelope":{"sourceNumber":%q,"sourceUuid":%q,"timestamp":%d,"dataMessage":{"timestamp":%d,"message":"fresh phone-keyed A"}}}`,
		freshPhone, freshACIA, freshTS, freshTS)
	freshLineB := fmt.Sprintf(`{"envelope":{"sourceNumber":%q,"sourceUuid":%q,"timestamp":%d,"dataMessage":{"timestamp":%d,"message":"fresh B triggers ambiguity"}}}`,
		freshPhone, freshACIB, freshTS+1_000, freshTS+1_000)
	for _, rawLine := range []string{freshLineA, freshLineB} {
		if _, err := restartedDM.processReceiveLine(chainMe, []byte(rawLine), false); err != nil {
			t.Fatalf("restartedDM.processReceiveLine(fresh setup): %v", err)
		}
	}
	freshOrigID := "signal:" + signalIncomingSourceID("signal:"+freshPhone, freshPhone, freshTS, "")
	if origCheck, err := b.store.GetMessageByID(freshOrigID); err != nil || origCheck == nil || origCheck.SenderNumber != freshPhone {
		t.Fatalf("fresh setup message = (%+v, %v), want SenderNumber=%q", origCheck, err, freshPhone)
	}
	dmEdit1TS := freshTS + 6_000
	dmEdit2TS := freshTS + 7_000
	dmEdit1Line := fmt.Sprintf(`{"envelope":{"sourceNumber":%q,"sourceUuid":%q,"timestamp":%d,"editMessage":{"targetSentTimestamp":%d,"dataMessage":{"timestamp":%d,"message":"fresh A edit 1"}}}}`,
		freshPhone, freshACIA, dmEdit1TS, freshTS, dmEdit1TS)
	dmEdit2Line := fmt.Sprintf(`{"envelope":{"sourceNumber":%q,"sourceUuid":%q,"timestamp":%d,"editMessage":{"targetSentTimestamp":%d,"dataMessage":{"timestamp":%d,"message":"fresh A edit 2"}}}}`,
		freshPhone, freshACIA, dmEdit2TS, dmEdit1TS, dmEdit2TS)
	dmEditBLine := fmt.Sprintf(`{"envelope":{"sourceNumber":%q,"sourceUuid":%q,"timestamp":%d,"editMessage":{"targetSentTimestamp":%d,"dataMessage":{"timestamp":%d,"message":"fresh B hijack"}}}}`,
		freshPhone, freshACIB, freshTS+8_000, dmEdit1TS, freshTS+8_000)
	var dmCaptured []IngressLine
	stopDMObserve := restartedDM.ObserveIngressLine(func(line IngressLine) {
		dmCaptured = append(dmCaptured, line)
	})
	defer stopDMObserve()
	for _, rawLine := range []string{dmEdit1Line, dmEdit2Line, dmEditBLine} {
		if _, err := restartedDM.processReceiveLine(chainMe, []byte(rawLine), false); err != nil {
			t.Fatalf("restartedDM.processReceiveLine(chained DM edit): %v", err)
		}
	}
	if gotDMOrig, err := b.store.GetMessageByID(freshOrigID); err != nil || gotDMOrig == nil || gotDMOrig.Body != "fresh A edit 2" {
		t.Fatalf("chained incoming edit on phone-keyed row = (%+v, %v), want Body=%q", gotDMOrig, err, "fresh A edit 2")
	}
	// Verify capture carried ResolvedConversationID="signal:<freshPhone>" for A's
	// DM edits while keeping B's ResolvedConversationID empty.
	if len(dmCaptured) != 3 || dmCaptured[0].ResolvedConversationID != "signal:"+freshPhone || dmCaptured[1].ResolvedConversationID != "signal:"+freshPhone || dmCaptured[2].ResolvedConversationID != "" {
		t.Fatalf("DM capture ResolvedConversationIDs = %+v, want [signal:%s, signal:%s, \"\"]", dmCaptured, freshPhone, freshPhone)
	}
	// Chained-edit uniqueness across direct sender AND durable author ACI:
	// seed a second ACI-keyed message belonging to freshACIA with the same edit
	// timestamp dmEdit2TS; findTimestampTarget must fail closed (nil) instead
	// of arbitrarily picking the direct match over the phone-keyed ACI match.
	tieID := "signal:" + signalIncomingSourceID("signal:"+freshPhone, freshACIA, freshTS+2_000, "")
	if err := b.store.UpsertMessage(&db.Message{
		MessageID: tieID, ConversationID: "signal:" + freshPhone, SenderName: "A", SenderNumber: freshACIA,
		Body: "second A msg", TimestampMS: freshTS + 2_000, Status: "received", IsFromMe: false,
		SourcePlatform: "signal", SourceID: strings.TrimPrefix(tieID, "signal:"),
	}); err != nil {
		t.Fatal(err)
	}
	if err := b.store.UpdateExistingSignalEditWithReplyAuth(&db.Message{
		MessageID: tieID, ConversationID: "signal:" + freshPhone, SenderName: "A", SenderNumber: freshACIA,
		Body: "second A msg edited at dmEdit2TS", TimestampMS: freshTS + 2_000, Status: "received", IsFromMe: false,
		Edited: true, SourcePlatform: "signal", SourceID: strings.TrimPrefix(tieID, "signal:"),
	}, dmEdit2TS, true, nil); err != nil {
		t.Fatal(err)
	}
	if tiedTarget, _, err := restartedDM.findTimestampTarget("signal:"+freshPhone, dmEdit2TS, freshACIA, chainMe, true); err != nil || tiedTarget != nil {
		t.Fatalf("findTimestampTarget(tied direct + ACI edited rows) = (%+v, %v), want (nil, nil) fail-closed", tiedTarget, err)
	}
	// Described quote target with ambiguous phone must resolve via durable
	// author ACI (or fail closed when none exists or when DisplacedOutgoing=true).
	if spec, err := restartedDM.resolveQuoteSpecWithStore("signal:"+freshPhone, ReplyTarget{
		RemoteID: strings.TrimPrefix(freshOrigID, "signal:"),
		AuthorID: freshPhone,
		SentAt:   time.UnixMilli(freshTS),
		Text:     "fresh A edit 2",
	}, chainMe); err != nil || !strings.EqualFold(spec.author, freshACIA) {
		t.Fatalf("resolveQuoteSpecWithStore(ambiguous phone with durable ACI) = (%+v, %v), want author=%q", spec, err, freshACIA)
	}
	if spec, err := restartedDM.resolveQuoteSpecWithStore("signal:"+freshPhone, ReplyTarget{
		RemoteID:          fmt.Sprintf("%d", freshTS+9_000),
		AuthorID:          freshPhone,
		Outgoing:          false,
		DisplacedOutgoing: true,
		SentAt:            time.UnixMilli(freshTS + 9_000),
		Text:              "former account outgoing",
	}, chainMe); err == nil {
		t.Fatalf("resolveQuoteSpecWithStore(DisplacedOutgoing ambiguous phone) = (%+v, nil), want fail-closed error", spec)
	}
	if spec, err := restartedDM.resolveQuoteSpecWithStore("signal:"+editAmbPhone, ReplyTarget{
		RemoteID: "nonexistent",
		AuthorID: editAmbPhone,
		SentAt:   time.UnixMilli(editAmbTS),
		Text:     "ambiguous",
	}, chainMe); err == nil {
		t.Fatalf("resolveQuoteSpecWithStore(ambiguous phone without ACI) = (%+v, nil), want error", spec)
	}
	// Direct ambiguity regressions for DownloadMediaRef and SendReactionRequest:
	if _, _, err := restartedDM.DownloadMediaRef(chainMe, "remote", "att-1", "", editAmbPhone, false); err == nil {
		t.Fatalf("DownloadMediaRef(ambiguous phone without exclusive ACI) = nil, want fail-closed error")
	}
	var sentReactionParams map[string]any
	installDaemonCallForTest(restartedDM, func(_ context.Context, method string, params map[string]any) (json.RawMessage, error) {
		if method == "sendReaction" {
			sentReactionParams = params
			return json.RawMessage(`{}`), nil
		}
		return nil, fmt.Errorf("unexpected method %s", method)
	})
	if err := restartedDM.SendReactionRequest("signal:"+freshPhone, ReactionTarget{
		RemoteID:          fmt.Sprintf("%d", freshTS+9_000),
		AuthorID:          freshPhone,
		Outgoing:          false,
		DisplacedOutgoing: true,
		SentAt:            time.UnixMilli(freshTS + 9_000),
	}, "👍", "add"); err == nil {
		t.Fatalf("SendReactionRequest(DisplacedOutgoing ambiguous phone) = nil, want fail-closed error")
	}
	if err := restartedDM.SendReactionRequest("signal:"+freshPhone, ReactionTarget{
		RemoteID: strings.TrimPrefix(freshOrigID, "signal:"),
		AuthorID: freshPhone,
		SentAt:   time.UnixMilli(freshTS),
	}, "👍", "add"); err != nil {
		t.Fatalf("SendReactionRequest(ambiguous phone with durable ACI): %v", err)
	}
	if gotAuthor, _ := sentReactionParams["targetAuthor"].(string); !strings.EqualFold(gotAuthor, freshACIA) {
		t.Fatalf("SendReactionRequest targetAuthor = %q, want %q", gotAuthor, freshACIA)
	}
	if gotRecips, _ := sentReactionParams["recipients"].([]string); len(gotRecips) != 1 || !strings.EqualFold(gotRecips[0], freshACIA) {
		t.Fatalf("SendReactionRequest recipients = %v, want [%q]", gotRecips, freshACIA)
	}
	// Legacy signalQuoteSpec and SendReaction must enforce the same displaced
	// outgoing exclusion and strict ambiguous-phone fail-closed guard.
	displacedLegacyID := fmt.Sprintf("signal:%d", freshTS+12_000)
	if err := b.store.UpsertMessage(&db.Message{
		MessageID: displacedLegacyID, ConversationID: "signal:" + freshPhone,
		SenderName: "OldAccount", SenderNumber: freshPhone,
		Body: "displaced previous-account send", TimestampMS: freshTS + 12_000,
		Status: "sent", IsFromMe: true, SourcePlatform: "signal",
		SourceID: fmt.Sprintf("%d", freshTS+12_000),
	}); err != nil {
		t.Fatal(err)
	}
	if spec, err := restartedDM.signalQuoteSpec("signal:"+freshPhone, displacedLegacyID, chainMe); err == nil {
		t.Fatalf("legacy signalQuoteSpec(displaced outgoing ambiguous phone) = (%+v, nil), want fail-closed error", spec)
	}
	if err := restartedDM.SendReaction("signal:"+freshPhone, displacedLegacyID, "👍", "add"); err == nil {
		t.Fatalf("legacy SendReaction(displaced outgoing ambiguous phone) = nil, want fail-closed error")
	}
	ambigGroupNoProvID := "signal:" + signalIncomingSourceID(editAmbConv, editAmbPhone, editAmbTS+5_000, "")
	if err := b.store.UpsertMessage(&db.Message{
		MessageID: ambigGroupNoProvID, ConversationID: editAmbConv,
		SenderName: "Ambig", SenderNumber: editAmbPhone,
		Body: "group msg without ACI provenance", TimestampMS: editAmbTS + 5_000,
		Status: "received", IsFromMe: false, SourcePlatform: "signal",
		SourceID: strings.TrimPrefix(ambigGroupNoProvID, "signal:"),
	}); err != nil {
		t.Fatal(err)
	}
	if err := restartedDM.SendReaction(editAmbConv, ambigGroupNoProvID, "👍", "add"); err == nil {
		t.Fatalf("legacy SendReaction(ambiguous phone without provenance) = nil, want fail-closed error")
	}
	// Outbound recipient resolution must fail closed when DB reads error.
	closedStore, err := db.New(filepath.Join(t.TempDir(), "closed.db"))
	if err != nil {
		t.Fatal(err)
	}
	_ = closedStore.Close()
	closedBridge := &Bridge{store: closedStore, logger: zerolog.Nop(), account: chainMe}
	if gotTarget, _, err := closedBridge.resolveOutboundConversationTarget("signal:" + dmPhone); err == nil {
		t.Fatalf("resolveOutboundConversationTarget(closed DB) = (%q, nil), want fail-closed error", gotTarget)
	}
}
