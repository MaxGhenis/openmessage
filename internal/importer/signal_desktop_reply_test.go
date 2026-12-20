package importer

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/v2keys"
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
	// Outgoing Desktop ID hashes (conversationID, "me", sent), omitting the account.
	outgoingID, sourceID := signalDesktopMessageIDs(thread, oldMe, sent, "", true)
	for _, tc := range []struct {
		name               string
		previousEdited     bool
		includeNewOutgoing bool
	}{
		{"reply only against previous account outgoing row", false, false},
		{"current account outgoing + reply against previous account edited row", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { store.Close() })

			if err := store.UpsertArchivedMessage(&db.Message{
				MessageID:      outgoingID,
				ConversationID: thread,
				Body:           "previous account message",
				TimestampMS:    sent,
				SenderNumber:   oldMe,
				IsFromMe:       true,
				Edited:         tc.previousEdited,
				SourcePlatform: "signal",
				SourceID:       sourceID,
			}); err != nil {
				t.Fatal(err)
			}

			receivedOnlyID := "signal:" + v2keys.SignalIncomingSourceID(thread, me, sent)
			if tc.includeNewOutgoing {
				// Pre-seed an incoming received-only row sharing the plain
				// signal:<hash> ID to verify outgoing fallbacks use a disjoint
				// namespace and never overwrite it.
				if err := store.UpsertArchivedMessage(&db.Message{
					MessageID:      receivedOnlyID,
					ConversationID: thread,
					Body:           "incoming received-only row",
					TimestampMS:    sent,
					SenderNumber:   me,
					IsFromMe:       false,
					SourcePlatform: "signal",
					SourceID:       "received:" + v2keys.SignalIncomingSourceID(thread, me, sent),
				}); err != nil {
					t.Fatal(err)
				}
			}

			rows := []signalDesktopMessageRow{
				{
					ID:             "reply",
					ConversationID: "peer",
					Type:           "incoming",
					Body:           "reply",
					SentAt:         replied,
					Source:         taylor,
					QuoteJSON:      fmt.Sprintf(`{"id":%d,"authorAci":%q}`, sent, myACI),
				},
			}
			if tc.includeNewOutgoing {
				rows = append([]signalDesktopMessageRow{{
					ID:             "new-outgoing",
					ConversationID: "peer",
					Type:           "outgoing",
					Body:           "current account message",
					SentAt:         sent,
				}}, rows...)
			}
			supportDir := stubSignalDesktopExport(t, signalDesktopExport{
				Conversations: []signalDesktopConversationRow{
					{ID: "peer", Type: "private", ProfileFullName: "Taylor", E164: taylor, ActiveAt: replied},
					{ID: "self", Type: "private", E164: me, ServiceID: myACI},
				},
				Messages: rows,
			})
			result, err := (&SignalDesktop{SupportDir: supportDir, MyAddress: me, SinceMS: -1}).ImportFromDB(store)
			if err != nil || len(result.Errors) != 0 {
				t.Fatalf("ImportFromDB = %+v, %v", result, err)
			}

			prev, err := store.GetMessageByID(outgoingID)
			if err != nil || prev == nil {
				t.Fatalf("previous account row = %+v, %v", prev, err)
			}
			if prev.SenderNumber != oldMe || prev.Body != "previous account message" {
				t.Fatalf("previous account row was overwritten: %+v", prev)
			}

			wantFallbackSourceID := fmt.Sprintf("%d:%s", sent, v2keys.SignalIncomingSourceID(thread, me, sent))
			wantFallbackID := "signal:" + wantFallbackSourceID
			if tc.includeNewOutgoing {
				current, err := store.GetMessageByID(wantFallbackID)
				if err != nil || current == nil {
					t.Fatalf("current account fallback row %q = %+v, %v; want preserved message", wantFallbackID, current, err)
				}
				if current.SenderNumber != me || current.Body != "current account message" || current.SourceID != wantFallbackSourceID {
					t.Fatalf("current account fallback row = %+v, want sender=%q body=%q source_id=%q", current, me, "current account message", wantFallbackSourceID)
				}
				receivedRow, err := store.GetMessageByID(receivedOnlyID)
				if err != nil || receivedRow == nil || receivedRow.IsFromMe || receivedRow.Body != "incoming received-only row" || !strings.HasPrefix(receivedRow.SourceID, "received:") {
					t.Fatalf("incoming received-only row was overwritten: %+v, %v", receivedRow, err)
				}
			}

			messages, err := store.GetMessagesByConversation(thread, 10)
			if err != nil {
				t.Fatal(err)
			}
			foundReply := false
			for _, message := range messages {
				if message.Body != "reply" {
					continue
				}
				foundReply = true
				wantReplyTo := ""
				if tc.includeNewOutgoing {
					wantReplyTo = wantFallbackID
				}
				if message.ReplyToID != wantReplyTo {
					t.Fatalf("reply linked to %q, want %q", message.ReplyToID, wantReplyTo)
				}
				break
			}
			if !foundReply {
				t.Fatal("the reply isn't stored")
			}

			if tc.includeNewOutgoing {
				// Received-only (SentAt==0) cross-account collision must also
				// import under a disjoint "received:sent:<hash>" source_id
				// even when an incoming "received:<hash>" row already exists.
				const recTS = sent + 30_000
				recLocalID, recLocalSource := signalDesktopMessageIDs(thread, oldMe, recTS, "", true)
				if err := store.UpsertArchivedMessage(&db.Message{
					MessageID:      recLocalID,
					ConversationID: thread,
					Body:           "old received-only local",
					TimestampMS:    recTS,
					SenderNumber:   oldMe,
					IsFromMe:       true,
					SourcePlatform: "signal",
					SourceID:       "received:" + recLocalSource,
				}); err != nil {
					t.Fatal(err)
				}
				recHash := v2keys.SignalIncomingSourceID(thread, me, recTS)
				if err := store.UpsertArchivedMessage(&db.Message{
					MessageID:      "signal:" + recHash,
					ConversationID: thread,
					Body:           "incoming received-only at recTS",
					TimestampMS:    recTS,
					SenderNumber:   me,
					IsFromMe:       false,
					SourcePlatform: "signal",
					SourceID:       "received:" + recHash,
				}); err != nil {
					t.Fatal(err)
				}
				recDir := stubSignalDesktopExport(t, signalDesktopExport{
					Conversations: []signalDesktopConversationRow{
						{ID: "peer", Type: "private", ProfileFullName: "Taylor", E164: taylor, ActiveAt: recTS},
						{ID: "self", Type: "private", E164: me, ServiceID: myACI},
					},
					Messages: []signalDesktopMessageRow{{
						ID:             "rec-outgoing",
						ConversationID: "peer",
						Type:           "outgoing",
						Body:           "current received-only outgoing",
						ReceivedAt:     recTS,
					}},
				})
				recResult, err := (&SignalDesktop{SupportDir: recDir, MyAddress: me, SinceMS: -1}).ImportFromDB(store)
				if err != nil || len(recResult.Errors) != 0 {
					t.Fatalf("ImportFromDB(received-only collision) = %+v, %v", recResult, err)
				}
				wantRecFallback := "signal:received:sent:" + recHash
				gotRec, err := store.GetMessageByID(wantRecFallback)
				if err != nil || gotRec == nil || gotRec.SourceID != "received:sent:"+recHash || gotRec.Body != "current received-only outgoing" {
					t.Fatalf("received-only outgoing fallback = %+v, %v", gotRec, err)
				}

				// Desktop rescan must resolve an existing live composite fallback
				// (whose numeric slot is held by oldMe) BEFORE duplicate prediction
				// so an initially unlinked live reply gets its ReplyToID repaired.
				const liveReplyTS = sent + 60_000
				liveReplyHash := v2keys.SignalIncomingSourceID(thread, me, liveReplyTS)
				liveReplySource := fmt.Sprintf("%d:%s", liveReplyTS, liveReplyHash)
				liveReplyID := "signal:" + liveReplySource
				if err := store.UpsertArchivedMessage(&db.Message{
					MessageID:      fmt.Sprintf("signal:%d", liveReplyTS),
					ConversationID: thread,
					Body:           "oldMe numeric at liveReplyTS",
					TimestampMS:    liveReplyTS,
					SenderNumber:   oldMe,
					IsFromMe:       true,
					SourcePlatform: "signal",
					SourceID:       fmt.Sprintf("%d", liveReplyTS),
				}); err != nil {
					t.Fatal(err)
				}
				if err := store.UpsertArchivedMessage(&db.Message{
					MessageID:      liveReplyID,
					ConversationID: thread,
					Body:           "my live fallback reply",
					TimestampMS:    liveReplyTS,
					SenderNumber:   me,
					IsFromMe:       true,
					SourcePlatform: "signal",
					SourceID:       liveReplySource,
				}); err != nil {
					t.Fatal(err)
				}
				rescanDir := stubSignalDesktopExport(t, signalDesktopExport{
					Conversations: []signalDesktopConversationRow{
						{ID: "peer", Type: "private", ProfileFullName: "Taylor", E164: taylor, ActiveAt: liveReplyTS},
						{ID: "self", Type: "private", E164: me, ServiceID: myACI},
					},
					Messages: []signalDesktopMessageRow{{
						ID:             "live-fallback-reply",
						ConversationID: "peer",
						Type:           "outgoing",
						Body:           "my live fallback reply",
						SentAt:         liveReplyTS,
						QuoteJSON:      fmt.Sprintf(`{"id":%d,"authorAci":%q}`, sent, myACI),
					}},
				})
				rescanResult, err := (&SignalDesktop{SupportDir: rescanDir, MyAddress: me, SinceMS: -1}).ImportFromDB(store)
				if err != nil || len(rescanResult.Errors) != 0 {
					t.Fatalf("ImportFromDB(fallback rescan) = %+v, %v", rescanResult, err)
				}
				repairedLive, err := store.GetMessageByID(liveReplyID)
				if err != nil || repairedLive == nil || repairedLive.ReplyToID != wantFallbackID {
					t.Fatalf("live composite fallback after Desktop rescan = %+v, %v; want ReplyToID=%q", repairedLive, err, wantFallbackID)
				}

				// Reverse collision order: oldMe owns signal:local:<hash> while
				// me owns signal:<ts> with empty ReplyToID. Rescanning with
				// MyAddress set to myACI must resolve me's numeric row, keep
				// me's canonical E.164 SenderNumber, and repair ReplyToID.
				const revTS = sent + 90_000
				revLocalID, revLocalSource := signalDesktopMessageIDs(thread, oldMe, revTS, "", true)
				revNumericID := fmt.Sprintf("signal:%d", revTS)
				if err := store.UpsertArchivedMessage(&db.Message{
					MessageID:      revLocalID,
					ConversationID: thread,
					Body:           "oldMe local at revTS",
					TimestampMS:    revTS,
					SenderNumber:   oldMe,
					IsFromMe:       true,
					SourcePlatform: "signal",
					SourceID:       revLocalSource,
				}); err != nil {
					t.Fatal(err)
				}
				if err := store.UpsertArchivedMessage(&db.Message{
					MessageID:      revNumericID,
					ConversationID: thread,
					Body:           "my numeric reply at revTS",
					TimestampMS:    revTS,
					SenderNumber:   me,
					IsFromMe:       true,
					SourcePlatform: "signal",
					SourceID:       fmt.Sprintf("%d", revTS),
				}); err != nil {
					t.Fatal(err)
				}
				revDir := stubSignalDesktopExport(t, signalDesktopExport{
					Conversations: []signalDesktopConversationRow{
						{ID: "peer", Type: "private", ProfileFullName: "Taylor", E164: taylor, ActiveAt: revTS},
						{ID: "self", Type: "private", E164: me, ServiceID: myACI},
					},
					Messages: []signalDesktopMessageRow{{
						ID:             "rev-numeric-reply",
						ConversationID: "peer",
						Type:           "outgoing",
						Body:           "my numeric reply at revTS",
						SentAt:         revTS,
						QuoteJSON:      fmt.Sprintf(`{"id":%d,"authorAci":%q}`, sent, myACI),
					}},
				})
				revResult, err := (&SignalDesktop{SupportDir: revDir, MyAddress: myACI, SinceMS: -1}).ImportFromDB(store)
				if err != nil || len(revResult.Errors) != 0 {
					t.Fatalf("ImportFromDB(reverse collision rescan) = %+v, %v", revResult, err)
				}
				repairedNumeric, err := store.GetMessageByID(revNumericID)
				if err != nil || repairedNumeric == nil || repairedNumeric.ReplyToID != wantFallbackID || repairedNumeric.SenderNumber != me {
					t.Fatalf("numeric row after reverse collision rescan = %+v, %v; want ReplyToID=%q SenderNumber=%q", repairedNumeric, err, wantFallbackID, me)
				}

				// Direct local rescan using MyAddress=myACI must preserve the
				// row's existing canonical E.164 SenderNumber, while a row
				// stored with myACI must upgrade to E.164 once MyAddress=me.
				const directLocalTS = sent + 110_000
				directLocalID, directLocalSource := signalDesktopMessageIDs(thread, me, directLocalTS, "", true)
				if err := store.UpsertArchivedMessage(&db.Message{
					MessageID: directLocalID, ConversationID: thread, Body: "direct local",
					TimestampMS: directLocalTS, SenderNumber: me, IsFromMe: true,
					SourcePlatform: "signal", SourceID: directLocalSource,
				}); err != nil {
					t.Fatal(err)
				}
				const aciUpgradeTS = sent + 115_000
				aciUpgradeID, aciUpgradeSource := signalDesktopMessageIDs(thread, myACI, aciUpgradeTS, "", true)
				if err := store.UpsertArchivedMessage(&db.Message{
					MessageID: aciUpgradeID, ConversationID: thread, Body: "stored with aci",
					TimestampMS: aciUpgradeTS, SenderNumber: myACI, IsFromMe: true,
					SourcePlatform: "signal", SourceID: aciUpgradeSource,
				}); err != nil {
					t.Fatal(err)
				}
				directDir := stubSignalDesktopExport(t, signalDesktopExport{
					Conversations: []signalDesktopConversationRow{
						{ID: "peer", Type: "private", ProfileFullName: "Taylor", E164: taylor, ActiveAt: directLocalTS},
						{ID: "self", Type: "private", E164: me, ServiceID: myACI},
					},
					Messages: []signalDesktopMessageRow{{
						ID: "direct-local-rescan", ConversationID: "peer", Type: "outgoing",
						Body: "direct local updated", SentAt: directLocalTS,
					}},
				})
				directRes, err := (&SignalDesktop{SupportDir: directDir, MyAddress: myACI, SinceMS: -1}).ImportFromDB(store)
				if err != nil || len(directRes.Errors) != 0 {
					t.Fatalf("ImportFromDB(direct local ACI rescan) = %+v, %v", directRes, err)
				}
				if gotDirect, err := store.GetMessageByID(directLocalID); err != nil || gotDirect == nil || gotDirect.SenderNumber != me {
					t.Fatalf("direct local rescan overwrote canonical sender: %+v, %v; want %q", gotDirect, err, me)
				}
				upgradeDir := stubSignalDesktopExport(t, signalDesktopExport{
					Conversations: []signalDesktopConversationRow{
						{ID: "peer", Type: "private", ProfileFullName: "Taylor", E164: taylor, ActiveAt: aciUpgradeTS},
						{ID: "self", Type: "private", E164: me, ServiceID: myACI},
					},
					Messages: []signalDesktopMessageRow{{
						ID: "aci-upgrade-rescan", ConversationID: "peer", Type: "outgoing",
						Body: "stored with aci", SentAt: aciUpgradeTS,
					}},
				})
				upgradeRes, err := (&SignalDesktop{SupportDir: upgradeDir, MyAddress: me, SinceMS: -1}).ImportFromDB(store)
				if err != nil || len(upgradeRes.Errors) != 0 {
					t.Fatalf("ImportFromDB(ACI->E164 upgrade rescan) = %+v, %v", upgradeRes, err)
				}
				if gotUpgraded, err := store.GetMessageByID(aciUpgradeID); err != nil || gotUpgraded == nil || gotUpgraded.SenderNumber != me {
					t.Fatalf("ACI local row did not upgrade to canonical phone: %+v, %v; want %q", gotUpgraded, err, me)
				}

				// Pre-existing ACI-hashed composite fallback must be found and
				// updated on rescan (with canonical E.164 SenderNumber) and quote
				// resolution after learning the phone number, without creating a
				// duplicate local or E.164-hashed fallback.
				const aciFBTS = sent + 130_000
				aciHash := v2keys.SignalIncomingSourceID(thread, myACI, aciFBTS)
				aciFBSource := fmt.Sprintf("%d:%s", aciFBTS, aciHash)
				aciFBID := "signal:" + aciFBSource
				aciLocalID, _ := signalDesktopMessageIDs(thread, me, aciFBTS, "", true)
				if err := store.UpsertArchivedMessage(&db.Message{
					MessageID: fmt.Sprintf("signal:%d", aciFBTS), ConversationID: thread, Body: "oldMe at aciFBTS",
					TimestampMS: aciFBTS, SenderNumber: oldMe, IsFromMe: true,
					SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", aciFBTS),
				}); err != nil {
					t.Fatal(err)
				}
				if err := store.UpsertArchivedMessage(&db.Message{
					MessageID: aciFBID, ConversationID: thread, Body: "aci fallback msg",
					TimestampMS: aciFBTS, SenderNumber: myACI, IsFromMe: true,
					SourcePlatform: "signal", SourceID: aciFBSource,
				}); err != nil {
					t.Fatal(err)
				}
				aciDir := stubSignalDesktopExport(t, signalDesktopExport{
					Conversations: []signalDesktopConversationRow{
						{ID: "peer", Type: "private", ProfileFullName: "Taylor", E164: taylor, ActiveAt: aciFBTS + 1000},
						{ID: "self", Type: "private", E164: me, ServiceID: myACI},
					},
					Messages: []signalDesktopMessageRow{
						{ID: "aci-fb-rescan", ConversationID: "peer", Type: "outgoing", Body: "aci fallback updated", SentAt: aciFBTS},
						{ID: "reply-to-aci-fb", ConversationID: "peer", Type: "incoming", Body: "replying to aci fb", SentAt: aciFBTS + 1000, Source: taylor, QuoteJSON: fmt.Sprintf(`{"id":%d,"author":%q}`, aciFBTS, me)},
					},
				})
				aciRes, err := (&SignalDesktop{SupportDir: aciDir, MyAddress: me, SinceMS: -1}).ImportFromDB(store)
				if err != nil || len(aciRes.Errors) != 0 {
					t.Fatalf("ImportFromDB(ACI fallback phone rescan) = %+v, %v", aciRes, err)
				}
				if gotACIFB, err := store.GetMessageByID(aciFBID); err != nil || gotACIFB == nil || gotACIFB.Body != "aci fallback updated" || gotACIFB.SenderNumber != me {
					t.Fatalf("ACI fallback was not updated/upgraded in place: %+v, %v", gotACIFB, err)
				}
				if dupLocal, err := store.GetMessageByID(aciLocalID); err != nil || dupLocal != nil {
					t.Fatalf("duplicate local row %q created alongside ACI fallback %q: %+v, %v", aciLocalID, aciFBID, dupLocal, err)
				}
				phoneDupFB := fmt.Sprintf("signal:%d:%s", aciFBTS, v2keys.SignalIncomingSourceID(thread, me, aciFBTS))
				if dup, err := store.GetMessageByID(phoneDupFB); err != nil || dup != nil {
					t.Fatalf("duplicate phone-hashed fallback %q created alongside ACI fallback %q: %+v, %v", phoneDupFB, aciFBID, dup, err)
				}
				msgsAfterACI, err := store.GetMessagesByConversation(thread, 50)
				if err != nil {
					t.Fatal(err)
				}
				foundACIReply := false
				for _, m := range msgsAfterACI {
					if m.Body == "replying to aci fb" {
						foundACIReply = true
						if m.ReplyToID != aciFBID {
							t.Fatalf("reply to ACI fallback linked to %q, want %q", m.ReplyToID, aciFBID)
						}
					}
				}
				if !foundACIReply {
					t.Fatal("reply to ACI fallback not stored")
				}

				// Received-only outgoing collision fallback stored under ACI hash
				// must also be reused (not duplicated) after resolving to E.164.
				const recACITS = sent + 150_000
				recACILocalID, recACILocalSource := signalDesktopMessageIDs(thread, oldMe, recACITS, "", true)
				recACIHash := v2keys.SignalIncomingSourceID(thread, myACI, recACITS)
				recACIFBID := "signal:received:sent:" + recACIHash
				if err := store.UpsertArchivedMessage(&db.Message{
					MessageID: recACILocalID, ConversationID: thread, Body: "oldMe rec local",
					TimestampMS: recACITS, SenderNumber: oldMe, IsFromMe: true,
					SourcePlatform: "signal", SourceID: "received:" + recACILocalSource,
				}); err != nil {
					t.Fatal(err)
				}
				if err := store.UpsertArchivedMessage(&db.Message{
					MessageID: recACIFBID, ConversationID: thread, Body: "aci rec fallback",
					TimestampMS: recACITS, SenderNumber: myACI, IsFromMe: true,
					SourcePlatform: "signal", SourceID: "received:sent:" + recACIHash,
				}); err != nil {
					t.Fatal(err)
				}
				recACIDir := stubSignalDesktopExport(t, signalDesktopExport{
					Conversations: []signalDesktopConversationRow{
						{ID: "peer", Type: "private", ProfileFullName: "Taylor", E164: taylor, ActiveAt: recACITS},
						{ID: "self", Type: "private", E164: me, ServiceID: myACI},
					},
					Messages: []signalDesktopMessageRow{{
						ID: "rec-aci-rescan", ConversationID: "peer", Type: "outgoing",
						Body: "aci rec fallback updated", ReceivedAt: recACITS,
					}},
				})
				recACIRes, err := (&SignalDesktop{SupportDir: recACIDir, MyAddress: me, SinceMS: -1}).ImportFromDB(store)
				if err != nil || len(recACIRes.Errors) != 0 {
					t.Fatalf("ImportFromDB(received-only ACI rescan) = %+v, %v", recACIRes, err)
				}
				if gotRecACI, err := store.GetMessageByID(recACIFBID); err != nil || gotRecACI == nil || gotRecACI.Body != "aci rec fallback updated" || gotRecACI.SenderNumber != me {
					t.Fatalf("received-only ACI fallback not reused: %+v, %v", gotRecACI, err)
				}
				recPhoneDup := "signal:received:sent:" + v2keys.SignalIncomingSourceID(thread, me, recACITS)
				if dup, err := store.GetMessageByID(recPhoneDup); err != nil || dup != nil {
					t.Fatalf("duplicate phone received-only fallback %q created: %+v, %v", recPhoneDup, dup, err)
				}
			}
		})
	}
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

// An outgoing received-only Desktop row must not canonicalize onto a distinct
// numeric signal:<T> send sharing its timestamp (which would drop "received:"),
// nor win startup deduplication and delete the real send on reopen.
func TestSignalDesktopOutgoingWithoutSentTimeDoesNotCanonicalizeOntoNumericSend(t *testing.T) {
	const (
		me     = "+15551230000"
		myACI  = "99999999-8888-7777-6666-555555555555"
		taylor = "+15551234567"
		thread = "signal:" + taylor
		ts     = int64(1700000000000)
	)
	dbPath := filepath.Join(t.TempDir(), "messages.db")
	store, err := db.New(dbPath)
	if err != nil {
		t.Fatal(err)
	}

	numericID := fmt.Sprintf("signal:%d", ts)
	if err := store.UpsertMessage(&db.Message{
		MessageID:      numericID,
		ConversationID: thread,
		Body:           "real numeric send",
		TimestampMS:    ts,
		SenderNumber:   me,
		IsFromMe:       true,
		SourcePlatform: "signal",
		SourceID:       fmt.Sprintf("%d", ts),
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertMessage(&db.Message{
		MessageID:      "signal:reply-to-numeric",
		ConversationID: thread,
		Body:           "reply to numeric",
		TimestampMS:    ts + 60_000,
		SenderNumber:   taylor,
		ReplyToID:      numericID,
		SourcePlatform: "signal",
	}); err != nil {
		t.Fatal(err)
	}

	supportDir := stubSignalDesktopExport(t, signalDesktopExport{
		Conversations: []signalDesktopConversationRow{
			{ID: "peer", Type: "private", ProfileFullName: "Taylor", E164: taylor, ActiveAt: ts},
			{ID: "self", Type: "private", E164: me, ServiceID: myACI},
		},
		Messages: []signalDesktopMessageRow{
			{
				ID:             "outgoing-received-only",
				ConversationID: "peer",
				Type:           "outgoing",
				Body:           "much longer unrelated received-only row",
				SentAt:         0,
				ReceivedAt:     ts,
			},
		},
	})
	result, err := (&SignalDesktop{SupportDir: supportDir, MyAddress: me, SinceMS: -1}).ImportFromDB(store)
	if err != nil || len(result.Errors) != 0 {
		t.Fatalf("ImportFromDB = %+v, %v", result, err)
	}

	// Reopen runs startup dedupeSignalMessages(); both the real numeric send and
	// the longer received-only row must survive, and replies to numericID stay intact.
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = db.New(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })

	numeric, err := store.GetMessageByID(numericID)
	if err != nil || numeric == nil {
		t.Fatalf("numeric send after reopen = %+v, %v", numeric, err)
	}
	if numeric.Body != "real numeric send" || numeric.SourceID != fmt.Sprintf("%d", ts) {
		t.Fatalf("numeric send mutated = %+v, want untouched", numeric)
	}
	reply, err := store.GetMessageByID("signal:reply-to-numeric")
	if err != nil || reply == nil || reply.ReplyToID != numericID {
		t.Fatalf("reply to numeric send after reopen = %+v, %v; want ReplyToID=%q", reply, err, numericID)
	}

	recID, _ := signalDesktopMessageIDs(thread, me, ts, "", true)
	rec, err := store.GetMessageByID(recID)
	if err != nil || rec == nil {
		t.Fatalf("received-only row after reopen = %+v, %v", rec, err)
	}
	if !strings.HasPrefix(rec.SourceID, "received:") {
		t.Fatalf("received-only row SourceID = %q, want received: prefix", rec.SourceID)
	}
}

// Upgrading from an older DB where an outgoing received-only Desktop row was
// stored without a "received:" prefix must not bind a reply-first import to
// that row; the batch updates the row to "received:" before resolving links.
func TestSignalDesktopUpgradeDoesNotBindReplyToLegacyUnmarkedReceivedRow(t *testing.T) {
	const (
		me      = "+15551230000"
		myACI   = "99999999-8888-7777-6666-555555555555"
		taylor  = "+15551234567"
		thread  = "signal:" + taylor
		when    = int64(1700000060000)
		replied = when + 60_000
	)
	store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })

	// Seed legacy main format: outgoing received-only row stored without "received:".
	legacyID, legacySourceID := signalDesktopMessageIDs(thread, me, when, "", true)
	if err := store.UpsertArchivedMessage(&db.Message{
		MessageID:      legacyID,
		ConversationID: thread,
		Body:           "legacy unmarked outgoing",
		TimestampMS:    when,
		SenderNumber:   me,
		IsFromMe:       true,
		SourcePlatform: "signal",
		SourceID:       legacySourceID,
	}); err != nil {
		t.Fatal(err)
	}

	supportDir := stubSignalDesktopExport(t, signalDesktopExport{
		Conversations: []signalDesktopConversationRow{
			{ID: "peer", Type: "private", ProfileFullName: "Taylor", E164: taylor, ActiveAt: replied},
			{ID: "self", Type: "private", E164: me, ServiceID: myACI},
		},
		// Reply appears BEFORE the received-only row in the export.
		Messages: []signalDesktopMessageRow{
			{
				ID:             "reply",
				ConversationID: "peer",
				Type:           "incoming",
				Body:           "reply",
				SentAt:         replied,
				Source:         taylor,
				QuoteJSON:      fmt.Sprintf(`{"id":%d,"authorAci":%q}`, when, myACI),
			},
			{
				ID:             "outgoing-received-only",
				ConversationID: "peer",
				Type:           "outgoing",
				Body:           "legacy unmarked outgoing",
				SentAt:         0,
				ReceivedAt:     when,
			},
		},
	})
	for pass := 1; pass <= 2; pass++ {
		result, err := (&SignalDesktop{SupportDir: supportDir, MyAddress: me, SinceMS: -1}).ImportFromDB(store)
		if err != nil || len(result.Errors) != 0 {
			t.Fatalf("pass %d ImportFromDB = %+v, %v", pass, result, err)
		}
		rec, err := store.GetMessageByID(legacyID)
		if err != nil || rec == nil || !strings.HasPrefix(rec.SourceID, "received:") {
			t.Fatalf("pass %d legacy row = %+v, %v; want received: SourceID", pass, rec, err)
		}
		messages, err := store.GetMessagesByConversation(thread, 10)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, m := range messages {
			if m.Body != "reply" {
				continue
			}
			found = true
			if m.ReplyToID != "" {
				t.Fatalf("pass %d reply linked to %q (legacy row %q), want empty ReplyToID", pass, m.ReplyToID, legacyID)
			}
		}
		if !found {
			t.Fatalf("pass %d: reply not stored", pass)
		}
	}
}

// If an incremental import runs before a full rescan and temporarily binds a
// reply to a legacy unmarked outgoing received-only row, the subsequent full
// rescan marks that row "received:" and clears (or repairs) the stale link.
func TestSignalDesktopIncrementalThenFullClearsLegacyReceivedReplyLink(t *testing.T) {
	const (
		me      = "+15551230000"
		myACI   = "99999999-8888-7777-6666-555555555555"
		taylor  = "+15551234567"
		thread  = "signal:" + taylor
		when    = int64(1700000060000)
		replied = when + 60_000
	)
	replyRow := signalDesktopMessageRow{
		ID:             "reply",
		ConversationID: "peer",
		Type:           "incoming",
		Body:           "reply",
		SentAt:         replied,
		Source:         taylor,
		QuoteJSON:      fmt.Sprintf(`{"id":%d,"authorAci":%q}`, when, myACI),
	}
	receivedRow := signalDesktopMessageRow{
		ID:             "outgoing-received-only",
		ConversationID: "peer",
		Type:           "outgoing",
		Body:           "legacy unmarked outgoing",
		SentAt:         0,
		ReceivedAt:     when,
	}
	convos := []signalDesktopConversationRow{
		{ID: "peer", Type: "private", ProfileFullName: "Taylor", E164: taylor, ActiveAt: replied},
		{ID: "self", Type: "private", E164: me, ServiceID: myACI},
	}

	// Cover all three full-scan shapes so ClearSignalRepliesTo accounting is
	// exercised directly (target-first and reply-absent cannot rely on replyRow
	// pre-populating replyBefore).
	for _, tc := range []struct {
		name     string
		fullRows []signalDesktopMessageRow
	}{
		{"reply before received-only target", []signalDesktopMessageRow{replyRow, receivedRow}},
		{"received-only target before reply", []signalDesktopMessageRow{receivedRow, replyRow}},
		{"reply absent from full export", []signalDesktopMessageRow{receivedRow}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { store.Close() })

			legacyID, legacySourceID := signalDesktopMessageIDs(thread, me, when, "", true)
			if err := store.UpsertArchivedMessage(&db.Message{
				MessageID:      legacyID,
				ConversationID: thread,
				Body:           "legacy unmarked outgoing",
				TimestampMS:    when,
				SenderNumber:   me,
				IsFromMe:       true,
				SourcePlatform: "signal",
				SourceID:       legacySourceID,
			}); err != nil {
				t.Fatal(err)
			}

			// Step 1: incremental import includes only the reply (not the older legacy row).
			incDir := stubSignalDesktopExport(t, signalDesktopExport{
				Conversations: convos,
				Messages:      []signalDesktopMessageRow{replyRow},
			})
			if res, err := (&SignalDesktop{SupportDir: incDir, MyAddress: me, SinceMS: when + 1}).ImportFromDB(store); err != nil || len(res.Errors) != 0 {
				t.Fatalf("incremental ImportFromDB = %+v, %v", res, err)
			}

			// Step 2: full import marks legacy row "received:" and clears stale link.
			fullDir := stubSignalDesktopExport(t, signalDesktopExport{
				Conversations: convos,
				Messages:      tc.fullRows,
			})
			fullRes, err := (&SignalDesktop{SupportDir: fullDir, MyAddress: me, SinceMS: -1}).ImportFromDB(store)
			if err != nil || len(fullRes.Errors) != 0 {
				t.Fatalf("full ImportFromDB = %+v, %v", fullRes, err)
			}
			if fullRes.MessagesUpdated != 1 {
				t.Fatalf("full ImportFromDB MessagesUpdated = %d, want 1 for cleared reply link", fullRes.MessagesUpdated)
			}

			// Step 3: a second unchanged full import must report 0 updates.
			repeatRes, err := (&SignalDesktop{SupportDir: fullDir, MyAddress: me, SinceMS: -1}).ImportFromDB(store)
			if err != nil || len(repeatRes.Errors) != 0 {
				t.Fatalf("repeat ImportFromDB = %+v, %v", repeatRes, err)
			}
			if repeatRes.MessagesUpdated != 0 {
				t.Fatalf("repeat unchanged ImportFromDB MessagesUpdated = %d, want 0", repeatRes.MessagesUpdated)
			}

			rec, err := store.GetMessageByID(legacyID)
			if err != nil || rec == nil || !strings.HasPrefix(rec.SourceID, "received:") {
				t.Fatalf("legacy row after full import = %+v, %v; want received: SourceID", rec, err)
			}
			messages, err := store.GetMessagesByConversation(thread, 10)
			if err != nil {
				t.Fatal(err)
			}
			for _, m := range messages {
				if m.Body != "reply" {
					continue
				}
				if m.ReplyToID != "" {
					t.Fatalf("reply kept stale ReplyToID = %q after full rescan, want empty", m.ReplyToID)
				}
				return
			}
			t.Fatal("reply not stored")
		})
	}
}

// Two rows in the same fresh Desktop batch sharing a new reply's message ID
// must not cause that newly imported reply to be double-counted as updated.
func TestSignalDesktopNewBatchDuplicateReplyDoesNotCountAsUpdated(t *testing.T) {
	const (
		me      = "+15551230000"
		myACI   = "99999999-8888-7777-6666-555555555555"
		taylor  = "+15551234567"
		thread  = "signal:" + taylor
		sent    = int64(1700000000000)
		replied = sent + 60_000
	)
	store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })

	replyCopy := func(id string) signalDesktopMessageRow {
		return signalDesktopMessageRow{
			ID:             id,
			ConversationID: "peer",
			Type:           "incoming",
			Body:           "reply",
			SentAt:         replied,
			Source:         taylor,
			QuoteJSON:      fmt.Sprintf(`{"id":%d,"authorAci":%q}`, sent, myACI),
		}
	}
	supportDir := stubSignalDesktopExport(t, signalDesktopExport{
		Conversations: []signalDesktopConversationRow{
			{ID: "peer", Type: "private", ProfileFullName: "Taylor", E164: taylor, ActiveAt: replied},
			{ID: "self", Type: "private", E164: me, ServiceID: myACI},
		},
		Messages: []signalDesktopMessageRow{
			{ID: "mine", ConversationID: "peer", Type: "outgoing", Body: "mine", SentAt: sent},
			replyCopy("reply-1"),
			replyCopy("reply-2"),
		},
	})
	res, err := (&SignalDesktop{SupportDir: supportDir, MyAddress: me, SinceMS: -1}).ImportFromDB(store)
	if err != nil || len(res.Errors) != 0 {
		t.Fatalf("ImportFromDB = %+v, %v", res, err)
	}
	if res.MessagesImported != 2 || res.MessagesUpdated != 0 {
		t.Fatalf("ImportFromDB = (imported=%d, updated=%d), want (2, 0)", res.MessagesImported, res.MessagesUpdated)
	}
}

// A previous account's numeric signal:<T> row must not cause canonicalization
// to suppress the current account's Desktop outgoing message, and ACI vs E.164
// aliases of the SAME account must remain compatible for updates and replies.
func TestSignalDesktopAccountOwnershipChecksCanonicalNumericAndSameAccountAliases(t *testing.T) {
	const (
		oldMe   = "+15559990000"
		me      = "+15551230000"
		myACI   = "99999999-8888-7777-6666-555555555555"
		taylor  = "+15551234567"
		thread  = "signal:" + taylor
		sent    = int64(1700000000000)
		replied = sent + 60_000
	)

	t.Run("previous account numeric ID does not suppress current account Desktop import", func(t *testing.T) {
		store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { store.Close() })

		numericID := fmt.Sprintf("signal:%d", sent)
		if err := store.UpsertMessage(&db.Message{
			MessageID: numericID, ConversationID: thread, Body: "previous account numeric",
			TimestampMS: sent, SenderNumber: oldMe, IsFromMe: true, Edited: true,
			SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", sent),
		}); err != nil {
			t.Fatal(err)
		}

		supportDir := stubSignalDesktopExport(t, signalDesktopExport{
			Conversations: []signalDesktopConversationRow{
				{ID: "peer", Type: "private", ProfileFullName: "Taylor", E164: taylor, ActiveAt: replied},
				{ID: "self", Type: "private", E164: me, ServiceID: myACI},
			},
			Messages: []signalDesktopMessageRow{
				{ID: "mine", ConversationID: "peer", Type: "outgoing", Body: "current account message", SentAt: sent},
				{
					ID: "reply", ConversationID: "peer", Type: "incoming", Body: "reply",
					SentAt: replied, Source: taylor,
					QuoteJSON: fmt.Sprintf(`{"id":%d,"authorAci":%q}`, sent, myACI),
				},
			},
		})
		res, err := (&SignalDesktop{SupportDir: supportDir, MyAddress: me, SinceMS: -1}).ImportFromDB(store)
		if err != nil || len(res.Errors) != 0 {
			t.Fatalf("ImportFromDB = %+v, %v", res, err)
		}
		if res.MessagesImported != 2 {
			t.Fatalf("MessagesImported = %d, want 2 (current account outgoing + reply)", res.MessagesImported)
		}

		prev, err := store.GetMessageByID(numericID)
		if err != nil || prev == nil || prev.SenderNumber != oldMe || prev.Body != "previous account numeric" {
			t.Fatalf("previous account numeric row mutated: %+v, %v", prev, err)
		}
		desktopID, _ := signalDesktopMessageIDs(thread, me, sent, "", true)
		mine, err := store.GetMessageByID(desktopID)
		if err != nil || mine == nil || mine.Body != "current account message" {
			t.Fatalf("current account Desktop row = %+v, %v", mine, err)
		}
		replyID, _ := signalDesktopMessageIDs(thread, taylor, replied, "", false)
		reply, err := store.GetMessageByID(replyID)
		if err != nil || reply == nil || reply.ReplyToID != desktopID {
			t.Fatalf("reply = %+v, %v; want ReplyToID=%q", reply, err, desktopID)
		}
	})

	t.Run("same account ACI and phone number aliases stay compatible on update", func(t *testing.T) {
		store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { store.Close() })

		desktopID, desktopSource := signalDesktopMessageIDs(thread, myACI, sent, "", true)
		if err := store.UpsertArchivedMessage(&db.Message{
			MessageID: desktopID, ConversationID: thread, Body: "before update",
			TimestampMS: sent, SenderNumber: myACI, IsFromMe: true,
			SourcePlatform: "signal", SourceID: desktopSource,
		}); err != nil {
			t.Fatal(err)
		}

		supportDir := stubSignalDesktopExport(t, signalDesktopExport{
			Conversations: []signalDesktopConversationRow{
				{ID: "peer", Type: "private", ProfileFullName: "Taylor", E164: taylor, ActiveAt: replied},
				{ID: "self", Type: "private", E164: me, ServiceID: myACI},
			},
			Messages: []signalDesktopMessageRow{
				{ID: "mine", ConversationID: "peer", Type: "outgoing", Body: "after update", SentAt: sent},
				{
					ID: "reply", ConversationID: "peer", Type: "incoming", Body: "reply",
					SentAt: replied, Source: taylor,
					QuoteJSON: fmt.Sprintf(`{"id":%d,"authorAci":%q}`, sent, myACI),
				},
			},
		})
		res, err := (&SignalDesktop{SupportDir: supportDir, MyAddress: me, SinceMS: -1}).ImportFromDB(store)
		if err != nil || len(res.Errors) != 0 {
			t.Fatalf("ImportFromDB = %+v, %v", res, err)
		}
		updated, err := store.GetMessageByID(desktopID)
		if err != nil || updated == nil || updated.Body != "after update" {
			t.Fatalf("same-account alias row = %+v, %v; want updated body", updated, err)
		}
		replyID, _ := signalDesktopMessageIDs(thread, taylor, replied, "", false)
		reply, err := store.GetMessageByID(replyID)
		if err != nil || reply == nil || reply.ReplyToID != desktopID {
			t.Fatalf("reply = %+v, %v; want ReplyToID=%q", reply, err, desktopID)
		}
	})

	t.Run("MyAddress as ACI still recognizes outgoing quote resolved to E.164", func(t *testing.T) {
		store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { store.Close() })

		supportDir := stubSignalDesktopExport(t, signalDesktopExport{
			Conversations: []signalDesktopConversationRow{
				{ID: "peer", Type: "private", ProfileFullName: "Taylor", E164: taylor, ActiveAt: replied},
				{ID: "self", Type: "private", E164: me, ServiceID: myACI},
			},
			Messages: []signalDesktopMessageRow{
				{ID: "mine", ConversationID: "peer", Type: "outgoing", Body: "my outgoing", SentAt: sent},
				{
					ID: "reply", ConversationID: "peer", Type: "incoming", Body: "reply",
					SentAt: replied, Source: taylor,
					QuoteJSON: fmt.Sprintf(`{"id":%d,"authorAci":%q}`, sent, myACI),
				},
			},
		})
		res, err := (&SignalDesktop{SupportDir: supportDir, MyAddress: myACI, SinceMS: -1}).ImportFromDB(store)
		if err != nil || len(res.Errors) != 0 {
			t.Fatalf("ImportFromDB = %+v, %v", res, err)
		}
		desktopID, _ := signalDesktopMessageIDs(thread, myACI, sent, "", true)
		replyID, _ := signalDesktopMessageIDs(thread, taylor, replied, "", false)
		reply, err := store.GetMessageByID(replyID)
		if err != nil || reply == nil || reply.ReplyToID != desktopID {
			t.Fatalf("reply with ACI MyAddress = %+v, %v; want ReplyToID=%q", reply, err, desktopID)
		}
	})

	t.Run("authorless quote does not infer MyAddress and link to outgoing message", func(t *testing.T) {
		store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { store.Close() })

		supportDir := stubSignalDesktopExport(t, signalDesktopExport{
			Conversations: []signalDesktopConversationRow{
				{ID: "peer", Type: "private", ProfileFullName: "Taylor", E164: taylor, ActiveAt: replied},
				{ID: "self", Type: "private", E164: me, ServiceID: myACI},
			},
			Messages: []signalDesktopMessageRow{
				{ID: "mine", ConversationID: "peer", Type: "outgoing", Body: "unrelated outgoing", SentAt: sent},
				{
					ID: "reply", ConversationID: "peer", Type: "incoming", Body: "reply",
					SentAt: replied, Source: taylor,
					QuoteJSON: fmt.Sprintf(`{"id":%d}`, sent),
				},
			},
		})
		res, err := (&SignalDesktop{SupportDir: supportDir, MyAddress: me, SinceMS: -1}).ImportFromDB(store)
		if err != nil || len(res.Errors) != 0 {
			t.Fatalf("ImportFromDB = %+v, %v", res, err)
		}
		replyID, _ := signalDesktopMessageIDs(thread, taylor, replied, "", false)
		reply, err := store.GetMessageByID(replyID)
		if err != nil || reply == nil {
			t.Fatalf("reply = %+v, %v", reply, err)
		}
		if reply.ReplyToID != "" {
			t.Fatalf("authorless quote linked to %q, want empty ReplyToID", reply.ReplyToID)
		}
	})
}

// A rescan replaces a dangling speculative reply_to_id hash once the quoted
// target is stored, counts the repair in MessagesUpdated, and stays silent on
// subsequent unchanged rescans.
func TestSignalDesktopRescanReplacesDanglingLegacyHashAndCountsUpdate(t *testing.T) {
	const (
		me      = "+15551230000"
		myACI   = "99999999-8888-7777-6666-555555555555"
		taylor  = "+15551234567"
		thread  = "signal:" + taylor
		sent    = int64(1700000000000)
		replied = sent + 60_000
	)
	store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })

	replyID, replySourceID := signalDesktopMessageIDs(thread, taylor, replied, "", false)
	if err := store.UpsertArchivedMessage(&db.Message{
		MessageID:      replyID,
		ConversationID: thread,
		Body:           "reply",
		TimestampMS:    replied,
		SenderNumber:   taylor,
		ReplyToID:      "signal:old-dangling-speculative-hash",
		SourcePlatform: "signal",
		SourceID:       replySourceID,
	}); err != nil {
		t.Fatal(err)
	}

	supportDir := stubSignalDesktopExport(t, signalDesktopExport{
		Conversations: []signalDesktopConversationRow{
			{ID: "peer", Type: "private", ProfileFullName: "Taylor", E164: taylor, ActiveAt: replied},
			{ID: "self", Type: "private", E164: me, ServiceID: myACI},
		},
		Messages: []signalDesktopMessageRow{
			{ID: "mine", ConversationID: "peer", Type: "outgoing", Body: "mine", SentAt: sent},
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

	res1, err := (&SignalDesktop{SupportDir: supportDir, MyAddress: me, SinceMS: -1}).ImportFromDB(store)
	if err != nil || len(res1.Errors) != 0 {
		t.Fatalf("first rescan = %+v, %v", res1, err)
	}
	if res1.MessagesUpdated != 1 {
		t.Fatalf("first rescan MessagesUpdated = %d, want 1", res1.MessagesUpdated)
	}
	mineID, _ := signalDesktopMessageIDs(thread, me, sent, "", true)
	reply, err := store.GetMessageByID(replyID)
	if err != nil || reply == nil || reply.ReplyToID != mineID {
		t.Fatalf("reply after rescan = %+v, %v; want ReplyToID=%q", reply, err, mineID)
	}

	res2, err := (&SignalDesktop{SupportDir: supportDir, MyAddress: me, SinceMS: -1}).ImportFromDB(store)
	if err != nil || len(res2.Errors) != 0 {
		t.Fatalf("second rescan = %+v, %v", res2, err)
	}
	if res2.MessagesUpdated != 0 {
		t.Fatalf("second unchanged rescan MessagesUpdated = %d, want 0", res2.MessagesUpdated)
	}
}

// SignalDuplicateWouldBeDropped and startup deduplication must keep received:
// rows separate from genuine sends in both directions (shorter received: row vs
// longer sent row, and shorter sent row vs longer received: row).
func TestSignalDuplicatePredictionSeparatesReceivedAndSentRows(t *testing.T) {
	const (
		me     = "+15551230000"
		myACI  = "99999999-8888-7777-6666-555555555555"
		taylor = "+15551234567"
		thread = "signal:" + taylor
		ts     = int64(1700000000000)
	)

	t.Run("shorter received-only candidate is not dropped against longer numeric send", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "messages.db")
		store, err := db.New(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		numericID := fmt.Sprintf("signal:%d", ts)
		if err := store.UpsertMessage(&db.Message{
			MessageID: numericID, ConversationID: thread, Body: "much longer genuine numeric send",
			TimestampMS: ts, SenderNumber: me, IsFromMe: true, SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", ts),
		}); err != nil {
			t.Fatal(err)
		}

		supportDir := stubSignalDesktopExport(t, signalDesktopExport{
			Conversations: []signalDesktopConversationRow{
				{ID: "peer", Type: "private", ProfileFullName: "Taylor", E164: taylor, ActiveAt: ts},
				{ID: "self", Type: "private", E164: me, ServiceID: myACI},
			},
			Messages: []signalDesktopMessageRow{
				{ID: "rec", ConversationID: "peer", Type: "outgoing", Body: "hi", SentAt: 0, ReceivedAt: ts},
			},
		})
		res, err := (&SignalDesktop{SupportDir: supportDir, MyAddress: me, SinceMS: -1}).ImportFromDB(store)
		if err != nil || len(res.Errors) != 0 {
			t.Fatalf("ImportFromDB = %+v, %v", res, err)
		}
		if res.MessagesImported != 1 {
			t.Fatalf("shorter received-only row dropped: MessagesImported=%d, want 1", res.MessagesImported)
		}
		if err := store.Close(); err != nil {
			t.Fatal(err)
		}
		store, err = db.New(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()

		recID, _ := signalDesktopMessageIDs(thread, me, ts, "", true)
		for _, id := range []string{numericID, recID} {
			if m, err := store.GetMessageByID(id); err != nil || m == nil {
				t.Fatalf("expected %s to survive reopen: %+v, %v", id, m, err)
			}
		}
	})

	t.Run("shorter genuine send is not dropped against longer existing received-only row", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "messages.db")
		store, err := db.New(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		recID, recSource := signalDesktopMessageIDs(thread, me, ts, "", true)
		if err := store.UpsertMessage(&db.Message{
			MessageID: recID, ConversationID: thread, Body: "much longer existing received-only body",
			TimestampMS: ts, SenderNumber: me, IsFromMe: true, SourcePlatform: "signal", SourceID: "received:" + recSource,
		}); err != nil {
			t.Fatal(err)
		}

		numericID := fmt.Sprintf("signal:%d", ts)
		shortSend := &db.Message{
			MessageID: numericID, ConversationID: thread, Body: "hi",
			TimestampMS: ts, SenderNumber: me, IsFromMe: true, SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", ts),
		}
		dropped, err := store.SignalDuplicateWouldBeDropped(shortSend)
		if err != nil || dropped {
			t.Fatalf("SignalDuplicateWouldBeDropped(shortSend) = (%v, %v), want (false, nil)", dropped, err)
		}
		if err := store.UpsertMessage(shortSend); err != nil {
			t.Fatal(err)
		}
		if err := store.Close(); err != nil {
			t.Fatal(err)
		}
		store, err = db.New(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()

		for _, id := range []string{numericID, recID} {
			if m, err := store.GetMessageByID(id); err != nil || m == nil {
				t.Fatalf("expected %s to survive reopen: %+v, %v", id, m, err)
			}
		}
	})

	t.Run("same-account genuine send and received-only row colliding at T survive in both orders", func(t *testing.T) {
		const tReply = ts + 5_000
		for _, tc := range []struct {
			name     string
			messages []signalDesktopMessageRow
		}{
			{
				name: "genuine first then received-only",
				messages: []signalDesktopMessageRow{
					{ID: "genuine", ConversationID: "peer", Type: "outgoing", Body: "genuine send", SentAt: ts, ReceivedAt: ts},
					{ID: "reply", ConversationID: "peer", Type: "incoming", Source: taylor, Body: "reply to genuine", SentAt: tReply, ReceivedAt: tReply,
						QuoteJSON: fmt.Sprintf(`{"id":%d,"author":%q,"text":"genuine send"}`, ts, me)},
					{ID: "rec", ConversationID: "peer", Type: "outgoing", Body: "received-only collision", SentAt: 0, ReceivedAt: ts},
				},
			},
			{
				name: "received-only first then genuine",
				messages: []signalDesktopMessageRow{
					{ID: "rec", ConversationID: "peer", Type: "outgoing", Body: "received-only collision", SentAt: 0, ReceivedAt: ts},
					{ID: "genuine", ConversationID: "peer", Type: "outgoing", Body: "genuine send", SentAt: ts, ReceivedAt: ts},
					{ID: "reply", ConversationID: "peer", Type: "incoming", Source: taylor, Body: "reply to genuine", SentAt: tReply, ReceivedAt: tReply,
						QuoteJSON: fmt.Sprintf(`{"id":%d,"author":%q,"text":"genuine send"}`, ts, me)},
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
				if err != nil {
					t.Fatal(err)
				}
				defer store.Close()

				supportDir := stubSignalDesktopExport(t, signalDesktopExport{
					Conversations: []signalDesktopConversationRow{
						{ID: "peer", Type: "private", ProfileFullName: "Taylor", E164: taylor, ActiveAt: tReply},
						{ID: "self", Type: "private", E164: me, ServiceID: myACI},
					},
					Messages: tc.messages,
				})
				imp := &SignalDesktop{SupportDir: supportDir, MyAddress: me, SinceMS: -1}
				for pass := 1; pass <= 2; pass++ {
					res, err := imp.ImportFromDB(store)
					if err != nil || len(res.Errors) != 0 {
						t.Fatalf("pass %d ImportFromDB = %+v, %v", pass, res, err)
					}
					if pass == 2 && res.MessagesImported != 0 {
						t.Fatalf("pass 2 re-import duplicated rows: MessagesImported=%d, want 0", res.MessagesImported)
					}
				}
				msgs, err := store.GetMessagesByConversation(thread, 10)
				if err != nil {
					t.Fatal(err)
				}
				if len(msgs) != 3 {
					t.Fatalf("stored %d messages, want 3: %+v", len(msgs), msgs)
				}
				var genuineMsg, recMsg, replyMsg *db.Message
				for _, m := range msgs {
					switch m.Body {
					case "genuine send":
						genuineMsg = m
					case "received-only collision":
						recMsg = m
					case "reply to genuine":
						replyMsg = m
					}
				}
				if genuineMsg == nil || recMsg == nil || replyMsg == nil {
					t.Fatalf("missing expected rows: genuine=%+v rec=%+v reply=%+v", genuineMsg, recMsg, replyMsg)
				}
				if strings.HasPrefix(genuineMsg.SourceID, "received:") {
					t.Fatalf("genuine send wrongly marked received: %+v", genuineMsg)
				}
				if !strings.HasPrefix(recMsg.SourceID, "received:") {
					t.Fatalf("received-only row missing received: prefix: %+v", recMsg)
				}
				if replyMsg.ReplyToID != genuineMsg.MessageID {
					t.Fatalf("reply ReplyToID = %q, want genuine send %q", replyMsg.ReplyToID, genuineMsg.MessageID)
				}
			})
		}
	})

	t.Run("identical-body photo genuine send and incoming received-only collision survive rescans", func(t *testing.T) {
		const tReply = ts + 5_000
		store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()

		// Pass 1: import genuine outgoing photo + reply to it.
		support1 := stubSignalDesktopExport(t, signalDesktopExport{
			Conversations: []signalDesktopConversationRow{
				{ID: "peer", Type: "private", ProfileFullName: "Taylor", E164: taylor, ActiveAt: tReply},
				{ID: "self", Type: "private", E164: me, ServiceID: myACI},
			},
			Messages: []signalDesktopMessageRow{
				{ID: "gen-photo", ConversationID: "peer", Type: "outgoing", Body: "[Photo]", SentAt: ts, ReceivedAt: ts},
				{ID: "reply-photo", ConversationID: "peer", Type: "incoming", Source: taylor, Body: "nice photo", SentAt: tReply, ReceivedAt: tReply,
					QuoteJSON: fmt.Sprintf(`{"id":%d,"author":%q,"text":"[Photo]"}`, ts, me)},
			},
		})
		res1, err := (&SignalDesktop{SupportDir: support1, MyAddress: me, SinceMS: -1}).ImportFromDB(store)
		if err != nil || len(res1.Errors) != 0 {
			t.Fatalf("pass 1 ImportFromDB = %+v, %v", res1, err)
		}
		genID, _ := signalDesktopMessageIDs(thread, me, ts, "", true)
		replyID, _ := signalDesktopMessageIDs(thread, taylor, tReply, "", false)

		// Pass 2: rescan where received-only identical-body "[Photo]" appears
		// BEFORE the genuine photo (and without the reply in the batch), plus
		// an incoming genuine + incoming received-only collision at the same time.
		const tIn = ts + 20_000
		support2 := stubSignalDesktopExport(t, signalDesktopExport{
			Conversations: []signalDesktopConversationRow{
				{ID: "peer", Type: "private", ProfileFullName: "Taylor", E164: taylor, ActiveAt: tIn},
				{ID: "self", Type: "private", E164: me, ServiceID: myACI},
			},
			Messages: []signalDesktopMessageRow{
				{ID: "rec-photo", ConversationID: "peer", Type: "outgoing", Body: "[Photo]", SentAt: 0, ReceivedAt: ts},
				{ID: "gen-photo", ConversationID: "peer", Type: "outgoing", Body: "[Photo]", SentAt: ts, ReceivedAt: ts},
				{ID: "in-rec", ConversationID: "peer", Type: "incoming", Source: taylor, Body: "incoming rec", SentAt: 0, ReceivedAt: tIn},
				{ID: "in-gen", ConversationID: "peer", Type: "incoming", Source: taylor, Body: "incoming gen", SentAt: tIn, ReceivedAt: tIn},
			},
		})
		res2, err := (&SignalDesktop{SupportDir: support2, MyAddress: me, SinceMS: -1}).ImportFromDB(store)
		if err != nil || len(res2.Errors) != 0 {
			t.Fatalf("pass 2 ImportFromDB = %+v, %v", res2, err)
		}
		genAfter, err := store.GetMessageByID(genID)
		if err != nil || genAfter == nil || strings.HasPrefix(genAfter.SourceID, "received:") {
			t.Fatalf("genuine photo after reversed rescan = %+v, %v; want non-received", genAfter, err)
		}
		replyAfter, err := store.GetMessageByID(replyID)
		if err != nil || replyAfter == nil || replyAfter.ReplyToID != genID {
			t.Fatalf("reply to genuine photo lost link: %+v, %v; want %q", replyAfter, err, genID)
		}
		inGenID, _ := signalDesktopMessageIDs(thread, taylor, tIn, "", false)
		inGen, err := store.GetMessageByID(inGenID)
		if err != nil || inGen == nil || inGen.Body != "incoming gen" || strings.HasPrefix(inGen.SourceID, "received:") {
			t.Fatalf("incoming genuine row = %+v, %v", inGen, err)
		}
		inRec, err := store.GetMessageByID("signal:" + v2keys.SignalReceivedSourceID(thread, taylor, tIn))
		if err != nil || inRec == nil || inRec.Body != "incoming rec" || !strings.HasPrefix(inRec.SourceID, "received:") {
			t.Fatalf("incoming received-only row = %+v, %v", inRec, err)
		}

		// Pass 3 (partial scan containing ONLY the equal-body received-only
		// photo, WITHOUT the genuine photo): durable genuine-send provenance
		// must prevent reclassifying the genuine photo or clearing its reply.
		support3 := stubSignalDesktopExport(t, signalDesktopExport{
			Conversations: []signalDesktopConversationRow{
				{ID: "peer", Type: "private", ProfileFullName: "Taylor", E164: taylor, ActiveAt: tIn},
				{ID: "self", Type: "private", E164: me, ServiceID: myACI},
			},
			Messages: []signalDesktopMessageRow{
				{ID: "rec-photo", ConversationID: "peer", Type: "outgoing", Body: "[Photo]", SentAt: 0, ReceivedAt: ts},
			},
		})
		res3, err := (&SignalDesktop{SupportDir: support3, MyAddress: me, SinceMS: -1}).ImportFromDB(store)
		if err != nil || len(res3.Errors) != 0 {
			t.Fatalf("pass 3 partial ImportFromDB = %+v, %v", res3, err)
		}
		if genAfter3, err := store.GetMessageByID(genID); err != nil || genAfter3 == nil || strings.HasPrefix(genAfter3.SourceID, "received:") {
			t.Fatalf("genuine photo after partial scan = %+v, %v; want non-received", genAfter3, err)
		}
		if replyAfter3, err := store.GetMessageByID(replyID); err != nil || replyAfter3 == nil || replyAfter3.ReplyToID != genID {
			t.Fatalf("reply after partial scan = %+v, %v; want %q", replyAfter3, err, genID)
		}
	})

	t.Run("received-first separate scans relocate incoming cleanly without contamination and avoid outgoing 3rd duplicate", func(t *testing.T) {
		const (
			tInSep  = ts + 30_000
			tOutSep = ts + 40_000
		)
		store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()

		// Scan 1: received-only incoming (with media/reactions/reply) and
		// received-only outgoing imported alone.
		support1 := stubSignalDesktopExport(t, signalDesktopExport{
			Conversations: []signalDesktopConversationRow{
				{ID: "peer", Type: "private", ProfileFullName: "Taylor", E164: taylor, ActiveAt: tOutSep},
				{ID: "self", Type: "private", E164: me, ServiceID: myACI},
			},
			Messages: []signalDesktopMessageRow{
				{ID: "in-rec-only", ConversationID: "peer", Type: "incoming", Source: taylor, Body: "[Photo]", SentAt: 0, ReceivedAt: tInSep, ReactionsJSON: `[{"emoji":"🔥","fromId":"peer"}]`},
				{ID: "out-rec-only", ConversationID: "peer", Type: "outgoing", Body: "received outgoing", SentAt: 0, ReceivedAt: tOutSep},
			},
		})
		if res, err := (&SignalDesktop{SupportDir: support1, MyAddress: me, SinceMS: -1}).ImportFromDB(store); err != nil || len(res.Errors) != 0 {
			t.Fatalf("scan 1 ImportFromDB = %+v, %v", res, err)
		}
		inPrimaryID, _ := signalDesktopMessageIDs(thread, taylor, tInSep, "", false)
		// Attach media and reply link to the received-only incoming row to verify
		// zero contamination when relocated.
		inExisting, err := store.GetMessageByID(inPrimaryID)
		if err != nil || inExisting == nil {
			t.Fatalf("scan 1 incoming row = %+v, %v", inExisting, err)
		}
		inExisting.MediaID = "signallocal:/tmp/photo-a.jpg"
		inExisting.ReplyToID = "signal:some-parent"
		if err := store.UpsertArchivedMessage(inExisting); err != nil {
			t.Fatal(err)
		}

		// Scan 2: rescan with both received-only (carrying a QuoteJSON!) and
		// colliding genuine rows, plus a parent message the received-only quote
		// targets, verifying deferred quote remapping does not attach to the
		// genuine incoming row.
		const tParent = ts + 25_000
		support2 := stubSignalDesktopExport(t, signalDesktopExport{
			Conversations: []signalDesktopConversationRow{
				{ID: "peer", Type: "private", ProfileFullName: "Taylor", E164: taylor, ActiveAt: tOutSep},
				{ID: "self", Type: "private", E164: me, ServiceID: myACI},
			},
			Messages: []signalDesktopMessageRow{
				{ID: "parent-msg", ConversationID: "peer", Type: "incoming", Source: taylor, Body: "parent msg", SentAt: tParent, ReceivedAt: tParent},
				{ID: "in-rec-only", ConversationID: "peer", Type: "incoming", Source: taylor, Body: "[Photo]", SentAt: 0, ReceivedAt: tInSep,
					QuoteJSON:     fmt.Sprintf(`{"id":%d,"author":%q,"text":"parent msg"}`, tParent, taylor),
					ReactionsJSON: `[{"emoji":"🔥","fromId":"peer"}]`},
				{ID: "in-gen-new", ConversationID: "peer", Type: "incoming", Source: taylor, Body: "genuine plain text", SentAt: tInSep, ReceivedAt: tInSep},
				{ID: "out-rec-only", ConversationID: "peer", Type: "outgoing", Body: "received outgoing", SentAt: 0, ReceivedAt: tOutSep},
				{ID: "out-gen-new", ConversationID: "peer", Type: "outgoing", Body: "genuine outgoing", SentAt: tOutSep, ReceivedAt: tOutSep},
			},
		})
		if res, err := (&SignalDesktop{SupportDir: support2, MyAddress: me, SinceMS: -1}).ImportFromDB(store); err != nil || len(res.Errors) != 0 {
			t.Fatalf("scan 2 ImportFromDB = %+v, %v", res, err)
		}
		// Genuine incoming text must NOT inherit media, reactions, or reply from relocated row.
		genIn, err := store.GetMessageByID(inPrimaryID)
		if err != nil || genIn == nil || genIn.Body != "genuine plain text" || genIn.MediaID != "" || genIn.Reactions != "" || genIn.ReplyToID != "" {
			t.Fatalf("genuine incoming row contaminated after relocation: %+v, %v", genIn, err)
		}
		relIn, err := store.GetMessageByID("signal:" + v2keys.SignalReceivedSourceID(thread, taylor, tInSep))
		parentID, _ := signalDesktopMessageIDs(thread, taylor, tParent, "", false)
		if err != nil || relIn == nil || relIn.MediaID != "signallocal:/tmp/photo-a.jpg" || relIn.ReplyToID != parentID {
			t.Fatalf("relocated received-only incoming row fields = %+v, %v; want MediaID & ReplyToID=%q", relIn, err, parentID)
		}
		// Outgoing received-first rescan must hold exactly 2 outgoing rows (no 3rd duplicate).
		msgs, err := store.GetMessagesByConversation(thread, 20)
		if err != nil {
			t.Fatal(err)
		}
		outCount := 0
		for _, m := range msgs {
			if m.IsFromMe {
				outCount++
			}
		}
		if outCount != 2 {
			t.Fatalf("outgoing rows after received-first rescan = %d, want 2: %+v", outCount, msgs)
		}

		// Missing-edit placeholder must be merged & completed (not suppress the
		// arriving Desktop original via SignalDuplicateWouldBeDropped).
		const tMissOrig = ts + 50_000
		const tMissEdit = tMissOrig + 5_000
		if err := store.UpsertSignalEdit(&db.Message{
			MessageID: "signal:missing-edit:desktop-test", ConversationID: thread, SenderNumber: taylor,
			Body: "edited placeholder body", TimestampMS: tMissOrig, Edited: true,
			Status: "received", SourcePlatform: "signal", SourceID: "missing-edit:desktop-test",
		}, tMissEdit, true); err != nil {
			t.Fatal(err)
		}
		support3 := stubSignalDesktopExport(t, signalDesktopExport{
			Conversations: []signalDesktopConversationRow{
				{ID: "peer", Type: "private", ProfileFullName: "Taylor", E164: taylor, ActiveAt: tMissOrig},
				{ID: "self", Type: "private", E164: me, ServiceID: myACI},
			},
			Messages: []signalDesktopMessageRow{
				{ID: "miss-orig", ConversationID: "peer", Type: "incoming", Source: taylor, Body: "original", SentAt: tMissOrig, ReceivedAt: tMissOrig},
			},
		})
		if res, err := (&SignalDesktop{SupportDir: support3, MyAddress: me, SinceMS: -1}).ImportFromDB(store); err != nil || len(res.Errors) != 0 {
			t.Fatalf("placeholder merge ImportFromDB = %+v, %v", res, err)
		}
		missOrigID, _ := signalDesktopMessageIDs(thread, taylor, tMissOrig, "", false)
		if gotOrig, err := store.GetMessageByID(missOrigID); err != nil || gotOrig == nil || gotOrig.Body != "edited placeholder body" || !gotOrig.Edited {
			t.Fatalf("Desktop original after placeholder merge = %+v, %v", gotOrig, err)
		}
		if gone, err := store.GetMessageByID("signal:missing-edit:desktop-test"); err != nil || gone != nil {
			t.Fatalf("placeholder was not removed after Desktop merge: %+v, %v", gone, err)
		}
		if editedRows, err := store.SignalMessagesEditedAt(thread, tMissEdit); err != nil || len(editedRows) != 1 || editedRows[0].MessageID != missOrigID {
			t.Fatalf("SignalMessagesEditedAt after Desktop placeholder merge = %+v, %v; want %q", editedRows, err, missOrigID)
		}

		// Senderless Desktop import (MyAddress == "") must not borrow an existing
		// previous-account row's sender to consume an identified placeholder.
		const tBorrow = ts + 60_000
		const otherAcct = "+15559990000"
		if err := store.UpsertMessage(&db.Message{
			MessageID: fmt.Sprintf("signal:%d", tBorrow), ConversationID: thread, SenderNumber: otherAcct,
			Body: "previous account msg", TimestampMS: tBorrow, IsFromMe: true, Status: "sent",
			SourcePlatform: "signal", SourceID: fmt.Sprint(tBorrow),
		}); err != nil {
			t.Fatal(err)
		}
		if err := store.UpsertSignalEdit(&db.Message{
			MessageID: "signal:missing-edit:other-acct", ConversationID: thread, SenderNumber: otherAcct,
			Body: "other account edited placeholder", TimestampMS: tBorrow, IsFromMe: true, Edited: true,
			Status: "sent", SourcePlatform: "signal", SourceID: "missing-edit:other-acct",
		}, tBorrow+5_000, true); err != nil {
			t.Fatal(err)
		}
		support4 := stubSignalDesktopExport(t, signalDesktopExport{
			Conversations: []signalDesktopConversationRow{
				{ID: "peer", Type: "private", ProfileFullName: "Taylor", E164: taylor, ActiveAt: tBorrow},
			},
			Messages: []signalDesktopMessageRow{
				{ID: "senderless-out", ConversationID: "peer", Type: "outgoing", Body: "senderless desktop out", SentAt: tBorrow, ReceivedAt: tBorrow},
			},
		})
		if res, err := (&SignalDesktop{SupportDir: support4, MyAddress: "", SinceMS: -1}).ImportFromDB(store); err != nil || len(res.Errors) != 0 {
			t.Fatalf("senderless ImportFromDB = %+v, %v", res, err)
		}
		if keptPH, err := store.GetMessageByID("signal:missing-edit:other-acct"); err != nil || keptPH == nil {
			t.Fatalf("senderless Desktop import consumed another account's identified placeholder: %+v, %v", keptPH, err)
		}
		if keptOrig, err := store.GetMessageByID(fmt.Sprintf("signal:%d", tBorrow)); err != nil || keptOrig == nil ||
			keptOrig.Body != "previous account msg" || keptOrig.SenderNumber != otherAcct {
			t.Fatalf("senderless Desktop import overwrote identified previous-account message: %+v, %v", keptOrig, err)
		}

		// Phone-only Desktop rescan (without self ServiceID mapping) must match
		// an existing ACI-hashed composite fallback whose SenderNumber was
		// normalized to me, rather than inserting a duplicate row.
		const tPhoneRescan = ts + 70_000
		if err := store.UpsertMessage(&db.Message{
			MessageID: fmt.Sprintf("signal:%d", tPhoneRescan), ConversationID: thread, SenderNumber: otherAcct,
			Body: "other account numeric occupant", TimestampMS: tPhoneRescan, IsFromMe: true, Status: "sent",
			SourcePlatform: "signal", SourceID: fmt.Sprint(tPhoneRescan),
		}); err != nil {
			t.Fatal(err)
		}
		aciFallbackSrc := fmt.Sprintf("%d:%s", tPhoneRescan, v2keys.SignalIncomingSourceID(thread, myACI, tPhoneRescan))
		aciFallbackID := "signal:" + aciFallbackSrc
		if err := store.UpsertMessage(&db.Message{
			MessageID: aciFallbackID, ConversationID: thread, SenderNumber: me,
			Body: "existing aci fallback", TimestampMS: tPhoneRescan, IsFromMe: true, Status: "sent",
			SourcePlatform: "signal", SourceID: aciFallbackSrc,
		}); err != nil {
			t.Fatal(err)
		}
		support5 := stubSignalDesktopExport(t, signalDesktopExport{
			Conversations: []signalDesktopConversationRow{
				{ID: "peer", Type: "private", ProfileFullName: "Taylor", E164: taylor, ActiveAt: tPhoneRescan + 1_000},
			},
			Messages: []signalDesktopMessageRow{
				{ID: "phone-rescan-out", ConversationID: "peer", Type: "outgoing", Body: "existing aci fallback updated", SentAt: tPhoneRescan, ReceivedAt: tPhoneRescan},
				{
					ID: "phone-rescan-reply", ConversationID: "peer", Type: "incoming", Source: taylor,
					Body: "quoting normalized aci fallback", SentAt: tPhoneRescan + 1_000, ReceivedAt: tPhoneRescan + 1_000,
					QuoteJSON: fmt.Sprintf(`{"id":%d,"author":%q}`, tPhoneRescan, me),
				},
			},
		})
		if res, err := (&SignalDesktop{SupportDir: support5, MyAddress: me, SinceMS: -1}).ImportFromDB(store); err != nil || len(res.Errors) != 0 {
			t.Fatalf("phone-only rescan ImportFromDB = %+v, %v", res, err)
		}
		if gotFB, err := store.GetMessageByID(aciFallbackID); err != nil || gotFB == nil || gotFB.Body != "existing aci fallback updated" {
			t.Fatalf("existing ACI fallback after phone-only rescan = %+v, %v", gotFB, err)
		}
		phoneDupID := fmt.Sprintf("signal:%d:%s", tPhoneRescan, v2keys.SignalIncomingSourceID(thread, me, tPhoneRescan))
		if dup, err := store.GetMessageByID(phoneDupID); err != nil || dup != nil {
			t.Fatalf("phone-only rescan created duplicate composite fallback %q: %+v, %v", phoneDupID, dup, err)
		}
		phoneReplyID, _ := signalDesktopMessageIDs(thread, taylor, tPhoneRescan+1_000, "", false)
		if gotRep, err := store.GetMessageByID(phoneReplyID); err != nil || gotRep == nil || gotRep.ReplyToID != aciFallbackID {
			t.Fatalf("phone-only Desktop quote ReplyToID = %+v, %v; want %q", gotRep, err, aciFallbackID)
		}

		// When a lower-ranked Desktop row matches an older pre-v0.2.9 body-hashed
		// row that would win dedupe, its deferred quote must still repair the
		// surviving older row's ReplyToID.
		const tSurvive = ts + 80_000
		oldBodyHashedID := "signal:000000000000000000000000000000000000000a"
		if err := store.UpsertMessage(&db.Message{
			MessageID: oldBodyHashedID, ConversationID: thread, SenderNumber: taylor,
			Body: "older pre-v0.2.9 body-hashed reply", TimestampMS: tSurvive,
			Status: "received", SourcePlatform: "signal", SourceID: "000000000000000000000000000000000000000a",
		}); err != nil {
			t.Fatal(err)
		}
		support6 := stubSignalDesktopExport(t, signalDesktopExport{
			Conversations: []signalDesktopConversationRow{
				{ID: "peer", Type: "private", ProfileFullName: "Taylor", E164: taylor, ActiveAt: tSurvive},
			},
			Messages: []signalDesktopMessageRow{
				{
					ID: "dup-quote-repair", ConversationID: "peer", Type: "incoming", Source: taylor,
					Body: "older pre-v0.2.9 body-hashed reply", SentAt: tSurvive, ReceivedAt: tSurvive,
					QuoteJSON: fmt.Sprintf(`{"id":%d,"author":%q}`, tPhoneRescan, me),
				},
			},
		})
		if res, err := (&SignalDesktop{SupportDir: support6, MyAddress: me, SinceMS: -1}).ImportFromDB(store); err != nil || len(res.Errors) != 0 {
			t.Fatalf("duplicate survivor quote repair ImportFromDB = %+v, %v", res, err)
		}
		if gotSurv, err := store.GetMessageByID(oldBodyHashedID); err != nil || gotSurv == nil || gotSurv.ReplyToID != aciFallbackID {
			t.Fatalf("surviving pre-v0.2.9 row did not receive deferred quote repair: %+v, %v; want %q", gotSurv, err, aciFallbackID)
		}

		// A separate reply quoting a surviving pre-v0.2.9 body-hashed message
		// (whose Desktop duplicate was skipped without a quote of its own) must
		// resolve to the surviving legacy row in both import orders and across
		// incremental rescans.
		const tLegacyParent = ts + 90_000
		legacyParentID := "signal:000000000000000000000000000000000000000b"
		if err := store.UpsertMessage(&db.Message{
			MessageID: legacyParentID, ConversationID: thread, SenderNumber: taylor,
			Body: "legacy parent body", TimestampMS: tLegacyParent,
			Status: "received", SourcePlatform: "signal", SourceID: "000000000000000000000000000000000000000b",
		}); err != nil {
			t.Fatal(err)
		}
		// Order 1: reply appears BEFORE the skipped parent in the same batch.
		support7 := stubSignalDesktopExport(t, signalDesktopExport{
			Conversations: []signalDesktopConversationRow{
				{ID: "peer", Type: "private", ProfileFullName: "Taylor", E164: taylor, ActiveAt: tLegacyParent + 2_000},
			},
			Messages: []signalDesktopMessageRow{
				{
					ID: "reply-before-legacy", ConversationID: "peer", Type: "incoming", Source: taylor,
					Body: "reply before skipped parent", SentAt: tLegacyParent + 1_000, ReceivedAt: tLegacyParent + 1_000,
					QuoteJSON: fmt.Sprintf(`{"id":%d,"author":%q}`, tLegacyParent, taylor),
				},
				{
					ID: "skipped-legacy-parent", ConversationID: "peer", Type: "incoming", Source: taylor,
					Body: "legacy parent body", SentAt: tLegacyParent, ReceivedAt: tLegacyParent,
				},
			},
		})
		if res, err := (&SignalDesktop{SupportDir: support7, MyAddress: me, SinceMS: -1}).ImportFromDB(store); err != nil || len(res.Errors) != 0 {
			t.Fatalf("legacy parent quote ImportFromDB = %+v, %v", res, err)
		}
		repBeforeID, _ := signalDesktopMessageIDs(thread, taylor, tLegacyParent+1_000, "", false)
		if gotRep, err := store.GetMessageByID(repBeforeID); err != nil || gotRep == nil || gotRep.ReplyToID != legacyParentID {
			t.Fatalf("reply before skipped legacy parent ReplyToID = %+v, %v; want %q", gotRep, err, legacyParentID)
		}
		// Order 2: incremental rescan containing only a later reply (parent not in batch).
		support8 := stubSignalDesktopExport(t, signalDesktopExport{
			Conversations: []signalDesktopConversationRow{
				{ID: "peer", Type: "private", ProfileFullName: "Taylor", E164: taylor, ActiveAt: tLegacyParent + 3_000},
			},
			Messages: []signalDesktopMessageRow{
				{
					ID: "reply-incremental", ConversationID: "peer", Type: "incoming", Source: taylor,
					Body: "incremental reply to legacy parent", SentAt: tLegacyParent + 2_000, ReceivedAt: tLegacyParent + 2_000,
					QuoteJSON: fmt.Sprintf(`{"id":%d,"author":%q}`, tLegacyParent, taylor),
				},
			},
		})
		if res, err := (&SignalDesktop{SupportDir: support8, MyAddress: me, SinceMS: tLegacyParent + 1_500}).ImportFromDB(store); err != nil || len(res.Errors) != 0 {
			t.Fatalf("incremental legacy parent quote ImportFromDB = %+v, %v", res, err)
		}
		repIncID, _ := signalDesktopMessageIDs(thread, taylor, tLegacyParent+2_000, "", false)
		if gotInc, err := store.GetMessageByID(repIncID); err != nil || gotInc == nil || gotInc.ReplyToID != legacyParentID {
			t.Fatalf("incremental reply to legacy parent ReplyToID = %+v, %v; want %q", gotInc, err, legacyParentID)
		}

		// After an account switch, a Desktop reply explicitly quoting a
		// previously linked account's stored signal:<ts> outgoing row must
		// still resolve to it (while never matching a senderless row).
		const oldAcct = "+15559990000"
		const tPrevAcct = ts + 100_000
		prevAcctID := fmt.Sprintf("signal:%d", tPrevAcct)
		if err := store.UpsertMessage(&db.Message{
			MessageID: prevAcctID, ConversationID: thread, SenderNumber: oldAcct,
			Body: "previous account numeric row", TimestampMS: tPrevAcct, IsFromMe: true,
			Status: "sent", SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", tPrevAcct),
		}); err != nil {
			t.Fatal(err)
		}
		support9 := stubSignalDesktopExport(t, signalDesktopExport{
			Conversations: []signalDesktopConversationRow{
				{ID: "peer", Type: "private", ProfileFullName: "Taylor", E164: taylor, ActiveAt: tPrevAcct + 2_000},
			},
			Messages: []signalDesktopMessageRow{
				{
					ID: "reply-to-prev-acct", ConversationID: "peer", Type: "incoming", Source: taylor,
					Body: "desktop reply to previous account", SentAt: tPrevAcct + 1_000, ReceivedAt: tPrevAcct + 1_000,
					QuoteJSON: fmt.Sprintf(`{"id":%d,"author":%q}`, tPrevAcct, oldAcct),
				},
			},
		})
		if res, err := (&SignalDesktop{SupportDir: support9, MyAddress: me, SinceMS: -1}).ImportFromDB(store); err != nil || len(res.Errors) != 0 {
			t.Fatalf("previous account quote ImportFromDB = %+v, %v", res, err)
		}
		repPrevID, _ := signalDesktopMessageIDs(thread, taylor, tPrevAcct+1_000, "", false)
		if gotPrevRep, err := store.GetMessageByID(repPrevID); err != nil || gotPrevRep == nil || gotPrevRep.ReplyToID != prevAcctID {
			t.Fatalf("Desktop reply quoting previous account = %+v, %v; want ReplyToID=%q", gotPrevRep, err, prevAcctID)
		}
		// Historical Desktop local row with positive sender resolves too, while
		// a senderless local row stays unlinked for a non-current author.
		const tPrevLocal = ts + 105_000
		prevLocalDeskID, _ := signalDesktopMessageIDs(thread, oldAcct, tPrevLocal, "", true)
		if err := store.UpsertMessage(&db.Message{
			MessageID: prevLocalDeskID, ConversationID: thread, SenderNumber: oldAcct,
			Body: "previous account desktop local row", TimestampMS: tPrevLocal, IsFromMe: true,
			Status: "sent", SourcePlatform: "signal", SourceID: strings.TrimPrefix(prevLocalDeskID, "signal:"),
		}); err != nil {
			t.Fatal(err)
		}
		const tSenderlessLocal = ts + 107_000
		senderlessLocalDeskID, _ := signalDesktopMessageIDs(thread, oldAcct, tSenderlessLocal, "", true)
		if err := store.UpsertMessage(&db.Message{
			MessageID: senderlessLocalDeskID, ConversationID: thread, SenderNumber: "",
			Body: "senderless local row", TimestampMS: tSenderlessLocal, IsFromMe: true,
			Status: "sent", SourcePlatform: "signal", SourceID: strings.TrimPrefix(senderlessLocalDeskID, "signal:"),
		}); err != nil {
			t.Fatal(err)
		}
		support10 := stubSignalDesktopExport(t, signalDesktopExport{
			Conversations: []signalDesktopConversationRow{
				{ID: "peer", Type: "private", ProfileFullName: "Taylor", E164: taylor, ActiveAt: tSenderlessLocal + 2_000},
			},
			Messages: []signalDesktopMessageRow{
				{
					ID: "reply-to-prev-local", ConversationID: "peer", Type: "incoming", Source: taylor,
					Body: "desktop reply to prev local", SentAt: tPrevLocal + 1_000, ReceivedAt: tPrevLocal + 1_000,
					QuoteJSON: fmt.Sprintf(`{"id":%d,"author":%q}`, tPrevLocal, oldAcct),
				},
				{
					ID: "reply-to-senderless-local", ConversationID: "peer", Type: "incoming", Source: taylor,
					Body: "desktop reply to senderless local", SentAt: tSenderlessLocal + 1_000, ReceivedAt: tSenderlessLocal + 1_000,
					QuoteJSON: fmt.Sprintf(`{"id":%d,"author":%q}`, tSenderlessLocal, oldAcct),
				},
			},
		})
		if res, err := (&SignalDesktop{SupportDir: support10, MyAddress: me, SinceMS: -1}).ImportFromDB(store); err != nil || len(res.Errors) != 0 {
			t.Fatalf("previous local quote ImportFromDB = %+v, %v", res, err)
		}
		repPrevLocalID, _ := signalDesktopMessageIDs(thread, taylor, tPrevLocal+1_000, "", false)
		if gotRepLocal, err := store.GetMessageByID(repPrevLocalID); err != nil || gotRepLocal == nil || gotRepLocal.ReplyToID != prevLocalDeskID {
			t.Fatalf("Desktop reply quoting historical local = %+v, %v; want %q", gotRepLocal, err, prevLocalDeskID)
		}
		repSenderlessID, _ := signalDesktopMessageIDs(thread, taylor, tSenderlessLocal+1_000, "", false)
		if gotRepSL, err := store.GetMessageByID(repSenderlessID); err != nil || gotRepSL == nil || gotRepSL.ReplyToID != "" {
			t.Fatalf("Desktop reply quoting non-current author matched senderless local = %+v, %v; want empty", gotRepSL, err)
		}
		// Historical phone-only Desktop quote targeting an ACI-owned local row
		// after an account switch must resolve through verified aliases.
		const oldAcctACI = "99998888-7777-6666-5555-444433332222"
		if err := store.RecordSignalAccountAlias(oldAcct, oldAcctACI); err != nil {
			t.Fatal(err)
		}
		const tPrevACILocal = ts + 110_000
		prevACILocalDeskID, _ := signalDesktopMessageIDs(thread, oldAcctACI, tPrevACILocal, "", true)
		if err := store.UpsertMessage(&db.Message{
			MessageID: prevACILocalDeskID, ConversationID: thread, SenderNumber: oldAcctACI,
			Body: "historical ACI desktop local", TimestampMS: tPrevACILocal, IsFromMe: true,
			Status: "sent", SourcePlatform: "signal", SourceID: strings.TrimPrefix(prevACILocalDeskID, "signal:"),
		}); err != nil {
			t.Fatal(err)
		}
		support11 := stubSignalDesktopExport(t, signalDesktopExport{
			Conversations: []signalDesktopConversationRow{
				{ID: "peer", Type: "private", ProfileFullName: "Taylor", E164: taylor, ActiveAt: tPrevACILocal + 2_000},
			},
			Messages: []signalDesktopMessageRow{
				{
					ID: "reply-phone-to-prev-aci", ConversationID: "peer", Type: "incoming", Source: taylor,
					Body: "desktop phone quote of prev ACI", SentAt: tPrevACILocal + 1_000, ReceivedAt: tPrevACILocal + 1_000,
					QuoteJSON: fmt.Sprintf(`{"id":%d,"author":%q}`, tPrevACILocal, oldAcct),
				},
			},
		})
		if res, err := (&SignalDesktop{SupportDir: support11, MyAddress: me, SinceMS: -1}).ImportFromDB(store); err != nil || len(res.Errors) != 0 {
			t.Fatalf("prev ACI alias quote ImportFromDB = %+v, %v", res, err)
		}
		repPrevACIID, _ := signalDesktopMessageIDs(thread, taylor, tPrevACILocal+1_000, "", false)
		if gotRepACI, err := store.GetMessageByID(repPrevACIID); err != nil || gotRepACI == nil || gotRepACI.ReplyToID != prevACILocalDeskID {
			t.Fatalf("Desktop phone-only quote of historical ACI local = %+v, %v; want %q", gotRepACI, err, prevACILocalDeskID)
		}

		// Ambiguous Desktop phone mapping (two distinct ACIs mapping to the same
		// phone number) must preserve explicit ACIs so a quote naming ACI A never
		// links to ACI B's stored message and an outgoing import for ACI A never
		// overwrites ACI B's stored outgoing message.
		const sharedPhone = "+15550007777"
		const aciA = "aaaa0001-1111-2222-3333-444455556666"
		const aciB = "bbbb0002-1111-2222-3333-444455556666"
		const tAmbigQuote = ts + 120_000
		const tAmbigOut = ts + 125_000
		storedACIBQuoteID, _ := signalDesktopMessageIDs(thread, aciB, tAmbigQuote, "", true)
		if err := store.UpsertMessage(&db.Message{
			MessageID: storedACIBQuoteID, ConversationID: thread, SenderNumber: aciB,
			Body: "ACI B message", TimestampMS: tAmbigQuote, IsFromMe: true,
			Status: "sent", SourcePlatform: "signal", SourceID: strings.TrimPrefix(storedACIBQuoteID, "signal:"),
		}); err != nil {
			t.Fatal(err)
		}
		storedACIBOutID, _ := signalDesktopMessageIDs(thread, aciB, tAmbigOut, "", true)
		if err := store.UpsertMessage(&db.Message{
			MessageID: storedACIBOutID, ConversationID: thread, SenderNumber: aciB,
			Body: "ACI B outgoing must stay intact", TimestampMS: tAmbigOut, IsFromMe: true,
			Status: "sent", SourcePlatform: "signal", SourceID: strings.TrimPrefix(storedACIBOutID, "signal:"),
		}); err != nil {
			t.Fatal(err)
		}
		support12 := stubSignalDesktopExport(t, signalDesktopExport{
			Conversations: []signalDesktopConversationRow{
				{ID: "peer", Type: "private", ProfileFullName: "Taylor", E164: taylor, ActiveAt: tAmbigOut + 2_000},
				{ID: "acct-a", Type: "private", ProfileFullName: "Account A", E164: sharedPhone, ServiceID: aciA},
				{ID: "acct-b", Type: "private", ProfileFullName: "Account B", E164: sharedPhone, ServiceID: aciB},
			},
			Messages: []signalDesktopMessageRow{
				{
					ID: "quote-explicit-aci-a", ConversationID: "peer", Type: "incoming", Source: taylor,
					Body: "quote naming ACI A only", SentAt: tAmbigQuote + 1_000, ReceivedAt: tAmbigQuote + 1_000,
					QuoteJSON: fmt.Sprintf(`{"id":%d,"authorAci":%q,"author":%q}`, tAmbigQuote, aciA, sharedPhone),
				},
				{
					ID: "outgoing-aci-a-collision", ConversationID: "peer", Type: "outgoing",
					Body: "ACI A outgoing must not overwrite ACI B", SentAt: tAmbigOut, ReceivedAt: tAmbigOut,
				},
			},
		})
		if res, err := (&SignalDesktop{SupportDir: support12, MyAddress: aciA, SinceMS: -1}).ImportFromDB(store); err != nil || len(res.Errors) != 0 {
			t.Fatalf("ambiguous two-ACI ImportFromDB = %+v, %v", res, err)
		}
		repAmbigID, _ := signalDesktopMessageIDs(thread, taylor, tAmbigQuote+1_000, "", false)
		if gotRepAmbig, err := store.GetMessageByID(repAmbigID); err != nil || gotRepAmbig == nil || gotRepAmbig.ReplyToID != "" {
			t.Fatalf("quote naming ACI A linked to ACI B under ambiguous phone mapping: %+v, %v", gotRepAmbig, err)
		}
		if gotACIBOut, err := store.GetMessageByID(storedACIBOutID); err != nil || gotACIBOut == nil ||
			gotACIBOut.Body != "ACI B outgoing must stay intact" || gotACIBOut.SenderNumber != aciB {
			t.Fatalf("ACI A outgoing overwrote ACI B outgoing under ambiguous phone mapping: %+v, %v", gotACIBOut, err)
		}

		// Even when persisted signal_account_aliases already has (sharedPhone, aciA),
		// a Desktop archive mapping both aciA and aciB to sharedPhone must keep
		// the combined uniqueness result through deferred quote resolution so a
		// quote naming aciA never links to a message stored under sharedPhone.
		if err := store.RecordSignalAccountAlias(sharedPhone, aciA); err != nil {
			t.Fatal(err)
		}
		const tAmbigPhoneStored = ts + 130_000
		storedPhoneID, _ := signalDesktopMessageIDs(thread, sharedPhone, tAmbigPhoneStored, "", true)
		if err := store.UpsertMessage(&db.Message{
			MessageID: storedPhoneID, ConversationID: thread, SenderNumber: sharedPhone,
			Body: "sharedPhone historical message", TimestampMS: tAmbigPhoneStored, IsFromMe: true,
			Status: "sent", SourcePlatform: "signal", SourceID: strings.TrimPrefix(storedPhoneID, "signal:"),
		}); err != nil {
			t.Fatal(err)
		}
		support13 := stubSignalDesktopExport(t, signalDesktopExport{
			Conversations: []signalDesktopConversationRow{
				{ID: "peer", Type: "private", ProfileFullName: "Taylor", E164: taylor, ActiveAt: tAmbigPhoneStored + 2_000},
				{ID: "acct-a", Type: "private", ProfileFullName: "Account A", E164: sharedPhone, ServiceID: aciA},
				{ID: "acct-b", Type: "private", ProfileFullName: "Account B", E164: sharedPhone, ServiceID: aciB},
			},
			Messages: []signalDesktopMessageRow{
				{
					ID: "quote-aci-a-persisted-conflict", ConversationID: "peer", Type: "incoming", Source: taylor,
					Body: "quote naming ACI A despite persisted alias", SentAt: tAmbigPhoneStored + 1_000, ReceivedAt: tAmbigPhoneStored + 1_000,
					QuoteJSON: fmt.Sprintf(`{"id":%d,"authorAci":%q}`, tAmbigPhoneStored, aciA),
				},
			},
		})
		if res, err := (&SignalDesktop{SupportDir: support13, MyAddress: aciA, SinceMS: -1}).ImportFromDB(store); err != nil || len(res.Errors) != 0 {
			t.Fatalf("persisted-vs-Desktop ambiguous ImportFromDB = %+v, %v", res, err)
		}
		repAmbigPersistedID, _ := signalDesktopMessageIDs(thread, taylor, tAmbigPhoneStored+1_000, "", false)
		if gotRepPers, err := store.GetMessageByID(repAmbigPersistedID); err != nil || gotRepPers == nil || gotRepPers.ReplyToID != "" {
			t.Fatalf("deferred quote reconstructed ambiguous alias via persisted A->P: %+v, %v", gotRepPers, err)
		}
	})
}
