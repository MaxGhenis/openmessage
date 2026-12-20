package importer

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/maxghenis/openmessage/internal/db"
)

// A reply in Signal Desktop's history links to the message it quotes, whichever
// way OpenMessage stored that message.
func TestSignalDesktopReplyLinksToTheMessageItQuotes(t *testing.T) {
	const (
		me, taylor = "+15551230000", "+15551234567"
		myACI      = "99999999-8888-7777-6666-555555555555"
		thread     = "signal:" + taylor
		sent       = int64(1700000000000)
		edited     = sent + 60_000
		replied    = sent + 120_000
	)
	mine := signalDesktopMessageRow{ID: "mine", ConversationID: "peer", Type: "outgoing", Body: "mine", SentAt: sent}
	theirs := signalDesktopMessageRow{ID: "theirs", ConversationID: "peer", Type: "incoming", Body: "theirs", SentAt: sent, Source: taylor}
	reply := func(quoted int64, author string) signalDesktopMessageRow {
		return signalDesktopMessageRow{ID: "reply", ConversationID: "peer", Type: "incoming", Body: "reply", SentAt: replied, Source: taylor,
			QuoteJSON: fmt.Sprintf(`{"id":%d,"authorAci":%q}`, quoted, author)}
	}
	live := func(id, body, sender string, at int64, fromMe bool) *db.Message {
		return &db.Message{MessageID: id, ConversationID: thread, Body: body, TimestampMS: at,
			SenderNumber: sender, IsFromMe: fromMe, SourcePlatform: "signal"}
	}

	receivedID, _ := signalDesktopMessageIDs(thread, me, sent, "", false)

	for _, tc := range []struct {
		name   string
		stored *db.Message
		rows   []signalDesktopMessageRow
		want   string
	}{
		{"mine, imported before it", nil, []signalDesktopMessageRow{mine, reply(sent, myACI)}, "mine"},
		{"mine, imported after it", nil, []signalDesktopMessageRow{reply(sent, myACI), mine}, "mine"},
		{"theirs, imported before it", nil, []signalDesktopMessageRow{theirs, reply(sent, taylor)}, "theirs"},
		{"theirs, imported after it", nil, []signalDesktopMessageRow{reply(sent, taylor), theirs}, "theirs"},
		{"mine, sent from OpenMessage and stored without a sender when it was confirmed", live(fmt.Sprintf("signal:%d", sent), "live", "", sent+4000, true),
			[]signalDesktopMessageRow{reply(sent, myACI)}, "live"},
		{"mine, stored as received", live(receivedID, "live", me, sent, false),
			[]signalDesktopMessageRow{reply(sent, myACI)}, "live"},
		{"theirs, quoted by the time of its edit", live("signal:theirs", "live", taylor, sent, false),
			[]signalDesktopMessageRow{reply(edited, taylor)}, "live"},
		{"theirs, imported after it, when I sent one at the same time", live(fmt.Sprintf("signal:%d", sent), "live", me, sent, true),
			[]signalDesktopMessageRow{reply(sent, taylor), theirs}, "theirs"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { store.Close() })
			if tc.stored != nil {
				if err := store.UpsertSignalEdit(tc.stored, edited, true); err != nil {
					t.Fatal(err)
				}
			}
			supportDir := stubSignalDesktopExport(t, signalDesktopExport{
				Conversations: []signalDesktopConversationRow{
					{ID: "peer", Type: "private", ProfileFullName: "Taylor", E164: taylor, ActiveAt: replied},
					{ID: "self", Type: "private", E164: me, ServiceID: myACI},
				},
				Messages: tc.rows,
			})
			result, err := (&SignalDesktop{SupportDir: supportDir, MyAddress: me, SinceMS: -1}).ImportFromDB(store)
			if err != nil || len(result.Errors) != 0 {
				t.Fatalf("ImportFromDB = %+v, %v", result, err)
			}
			messages, err := store.GetMessagesByConversation(thread, 10)
			if err != nil {
				t.Fatal(err)
			}
			for _, message := range messages {
				if message.Body != "reply" {
					continue
				}
				quoted, err := store.GetMessageByID(message.ReplyToID)
				if err != nil {
					t.Fatal(err)
				}
				if quoted == nil || quoted.Body != tc.want {
					t.Errorf("the reply points at %q (%+v), want %q", message.ReplyToID, quoted, tc.want)
				}
				return
			}
			t.Fatal("the reply isn't stored")
		})
	}
}

// A reply imported for one Signal account must not fall back to linking against
// a previous account's outgoing message that shares the same conversation and
// timestamp (and therefore the same deterministic outgoing Desktop message ID).
func TestSignalDesktopReplyDoesNotLinkToPreviousAccountOutgoingID(t *testing.T) {
	const (
		oldMe   = "+15559990000"
		me      = "+15551230000"
		myACI   = "99999999-8888-7777-6666-555555555555"
		taylor  = "+15551234567"
		thread  = "signal:" + taylor
		sent    = int64(1700000000000)
		replied = sent + 120_000
	)
	store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })

	// Outgoing Desktop ID hashes (conversationID, "me", sent), omitting the account.
	outgoingID, sourceID := signalDesktopMessageIDs(thread, oldMe, sent, "", true)
	if err := store.UpsertArchivedMessage(&db.Message{
		MessageID:      outgoingID,
		ConversationID: thread,
		Body:           "previous account message",
		TimestampMS:    sent,
		SenderNumber:   oldMe,
		IsFromMe:       true,
		SourcePlatform: "signal",
		SourceID:       sourceID,
	}); err != nil {
		t.Fatal(err)
	}

	supportDir := stubSignalDesktopExport(t, signalDesktopExport{
		Conversations: []signalDesktopConversationRow{
			{ID: "peer", Type: "private", ProfileFullName: "Taylor", E164: taylor, ActiveAt: replied},
			{ID: "self", Type: "private", E164: me, ServiceID: myACI},
		},
		Messages: []signalDesktopMessageRow{
			{
				ID:             "reply",
				ConversationID: "peer",
				Type:           "incoming",
				Body:           "reply",
				SentAt:         replied,
				Source:         taylor,
				QuoteJSON:      fmt.Sprintf(`{"id":%d,"authorAci":%q}`, sent, myACI),
			},
		},
	})
	result, err := (&SignalDesktop{SupportDir: supportDir, MyAddress: me, SinceMS: -1}).ImportFromDB(store)
	if err != nil || len(result.Errors) != 0 {
		t.Fatalf("ImportFromDB = %+v, %v", result, err)
	}

	messages, err := store.GetMessagesByConversation(thread, 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, message := range messages {
		if message.Body != "reply" {
			continue
		}
		if message.ReplyToID != "" {
			t.Fatalf("reply linked to %q (previous account ID %q), want empty ReplyToID", message.ReplyToID, outgoingID)
		}
		return
	}
	t.Fatal("the reply isn't stored")
}

// An outgoing Signal Desktop row without a sent timestamp falls back to its
// received time. It must be marked with a "received:" source ID so quotes
// targeting an edit or send at that timestamp do not link to it.
func TestSignalDesktopOutgoingWithoutSentTimeDoesNotCaptureQuote(t *testing.T) {
	const (
		me      = "+15551230000"
		myACI   = "99999999-8888-7777-6666-555555555555"
		taylor  = "+15551234567"
		thread  = "signal:" + taylor
		sent    = int64(1700000000000)
		edited  = sent + 60_000
		replied = sent + 120_000
	)
	for _, tc := range []struct {
		name       string
		hasEdited  bool
		replyFirst bool
		wantBody   string
	}{
		{"without edited match, stays unlinked", false, false, ""},
		{"without edited match, reply imported first, stays unlinked", false, true, ""},
		{"with edited match at same timestamp, links to edited message", true, false, "edited mine"},
		{"with edited match at same timestamp, reply imported first, links to edited message", true, true, "edited mine"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { store.Close() })

			if tc.hasEdited {
				editedMsg := &db.Message{
					MessageID:      fmt.Sprintf("signal:%d", sent),
					ConversationID: thread,
					Body:           "edited mine",
					TimestampMS:    sent,
					SenderNumber:   me,
					IsFromMe:       true,
					Edited:         true,
					SourcePlatform: "signal",
				}
				if err := store.UpsertSignalEdit(editedMsg, edited, true); err != nil {
					t.Fatal(err)
				}
			}

			outgoingReceivedOnly := signalDesktopMessageRow{
				ID:             "outgoing-received-only",
				ConversationID: "peer",
				Type:           "outgoing",
				Body:           "outgoing received only",
				SentAt:         0,
				ReceivedAt:     edited,
			}
			replyRow := signalDesktopMessageRow{
				ID:             "reply",
				ConversationID: "peer",
				Type:           "incoming",
				Body:           "reply",
				SentAt:         replied,
				Source:         taylor,
				QuoteJSON:      fmt.Sprintf(`{"id":%d,"authorAci":%q}`, edited, myACI),
			}
			rows := []signalDesktopMessageRow{outgoingReceivedOnly, replyRow}
			if tc.replyFirst {
				rows = []signalDesktopMessageRow{replyRow, outgoingReceivedOnly}
			}

			supportDir := stubSignalDesktopExport(t, signalDesktopExport{
				Conversations: []signalDesktopConversationRow{
					{ID: "peer", Type: "private", ProfileFullName: "Taylor", E164: taylor, ActiveAt: replied},
					{ID: "self", Type: "private", E164: me, ServiceID: myACI},
				},
				Messages: rows,
			})
			for pass := 1; pass <= 2; pass++ {
				result, err := (&SignalDesktop{SupportDir: supportDir, MyAddress: me, SinceMS: -1}).ImportFromDB(store)
				if err != nil || len(result.Errors) != 0 {
					t.Fatalf("pass %d ImportFromDB = %+v, %v", pass, result, err)
				}

				receivedOnlyID, _ := signalDesktopMessageIDs(thread, me, edited, "", true)
				recMsg, err := store.GetMessageByID(receivedOnlyID)
				if err != nil || recMsg == nil {
					t.Fatalf("pass %d outgoing received-only row = %+v, %v", pass, recMsg, err)
				}
				if !strings.HasPrefix(recMsg.SourceID, "received:") {
					t.Fatalf("pass %d outgoing received-only SourceID = %q, want received: prefix", pass, recMsg.SourceID)
				}

				messages, err := store.GetMessagesByConversation(thread, 10)
				if err != nil {
					t.Fatal(err)
				}
				found := false
				for _, message := range messages {
					if message.Body != "reply" {
						continue
					}
					found = true
					if tc.wantBody == "" {
						if message.ReplyToID != "" {
							t.Fatalf("pass %d reply linked to %q, want empty ReplyToID", pass, message.ReplyToID)
						}
						break
					}
					quoted, err := store.GetMessageByID(message.ReplyToID)
					if err != nil || quoted == nil || quoted.Body != tc.wantBody {
						t.Fatalf("pass %d reply linked to %q (%+v), want %q", pass, message.ReplyToID, quoted, tc.wantBody)
					}
					break
				}
				if !found {
					t.Fatalf("pass %d: the reply isn't stored", pass)
				}
			}
		})
	}
}
