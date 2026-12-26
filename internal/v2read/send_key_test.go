package v2read

import (
	"context"
	"database/sql"
	"math/rand"
	"strconv"
	"strings"
	"testing"
	"testing/quick"
	"time"

	_ "modernc.org/sqlite"

	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
)

// sendKeyFixture is a store with one conversation and the outbox that sends to
// it. Every message has the same text, so only its IDs can tell two apart.
type sendKeyFixture struct {
	t        *testing.T
	outbox   *sqlite.OutboxRepository
	messages *sqlite.MessageRepository
	source   *Source
}

func newSendKeyFixture(t *testing.T, bridgeKey string) *sendKeyFixture {
	t.Helper()
	store, messages, source := openSourceTestStore(t)
	seedSourceAccount(t, store, "acct", bridgeKey)
	seedSourceConversation(t, store, sqlite.Conversation{
		ConversationID:       "conv",
		AccountID:            "acct",
		RemoteConversationID: "remote-conv",
		Kind:                 sqlite.ConversationKindDirect,
		Title:                "Thread",
		NotificationMode:     sqlite.NotificationModeAll,
	})
	outbox, err := sqlite.NewOutboxRepository(store, func() time.Time { return time.UnixMilli(sourceTestTimeMS) })
	if err != nil {
		t.Fatalf("NewOutboxRepository(): %v", err)
	}
	return &sendKeyFixture{t: t, outbox: outbox, messages: messages, source: source}
}

func (f *sendKeyFixture) must(err error) {
	f.t.Helper()
	if err != nil {
		f.t.Fatal(err)
	}
}

func (f *sendKeyFixture) message(id, remoteID string) sqlite.Message {
	return sqlite.Message{
		MessageID:       id,
		ConversationID:  "conv",
		AccountID:       "acct",
		RemoteMessageID: remoteID,
		Direction:       sqlite.MessageDirectionOutgoing,
		Body:            "same text",
		State:           sqlite.MessageStateActive,
		OccurredAtMS:    sourceTestTimeMS,
	}
}

func (f *sendKeyFixture) enqueue(id, key string, kind sqlite.OutboxKind) {
	f.t.Helper()
	item := sqlite.NewOutboxItem{
		OutboxID:           "outbox-" + id,
		AccountID:          "acct",
		ConversationID:     "conv",
		Kind:               kind,
		IdempotencyKey:     key,
		PayloadHash:        "hash-" + id,
		Operation:          "send_" + string(kind),
		LocalMessageID:     "local-" + id,
		TransportRequestID: "req-" + id,
	}
	message := f.message("local-"+id, "req-"+id)
	var err error
	if kind == sqlite.OutboxKindMedia {
		_, _, err = f.outbox.EnqueueOutgoingMediaMessage(context.Background(), item, message, sqlite.OutboxAttachment{
			BlobHash: strings.Repeat("ab", 32), SizeBytes: 3, MIME: "image/png", Filename: "photo.png",
		})
	} else {
		_, _, err = f.outbox.EnqueueOutgoingMessage(context.Background(), item, message)
	}
	f.must(err)
}

func (f *sendKeyFixture) item(id string) sqlite.OutboxItem {
	f.t.Helper()
	item, err := f.outbox.FindByID(context.Background(), "outbox-"+id)
	f.must(err)
	return item
}

// lease leases the first send that is due.
func (f *sendKeyFixture) lease() {
	f.t.Helper()
	leases, err := f.outbox.LeaseDue(context.Background(), sqlite.LeaseRequest{
		Owner: "test", Now: time.UnixMilli(sourceTestTimeMS), Duration: time.Hour, Limit: 1,
	})
	f.must(err)
	if len(leases) != 1 {
		f.t.Fatalf("LeaseDue() = %d leases, want 1", len(leases))
	}
}

func (f *sendKeyFixture) call(id string) {
	f.t.Helper()
	f.must(f.outbox.MarkTransportCalled(context.Background(), sqlite.Attempt{
		OutboxID: "outbox-" + id, LeaseToken: *f.item(id).LeaseToken,
	}))
}

// settle records how a called send ended; remoteID is the ID the platform gave
// the message, for a send it accepted.
func (f *sendKeyFixture) settle(id string, state sqlite.OutboxState, remoteID string) {
	f.t.Helper()
	ctx := context.Background()
	outboxID, token := "outbox-"+id, *f.item(id).LeaseToken
	var err error
	switch state {
	case sqlite.OutboxConfirmed:
		err = f.outbox.Confirm(ctx, sqlite.Confirmation{OutboxID: outboxID, LeaseToken: token, ResultRemoteID: remoteID})
	case sqlite.OutboxStoreFailed:
		err = f.outbox.MarkStoreFailed(ctx, outboxID, token, remoteID, "disk full")
	case sqlite.OutboxUncertain:
		err = f.outbox.MarkUncertain(ctx, outboxID, token, "transient", "timeout", "no answer")
	case sqlite.OutboxRejected:
		err = f.outbox.Reject(ctx, outboxID, token, "unsupported", "no_route", "refused")
	case sqlite.OutboxNotDispatched:
		err = f.outbox.MarkCalledNotDispatched(ctx, outboxID, token, "transient", "offline", "nothing sent", time.UnixMilli(sourceTestTimeMS))
	default:
		f.t.Fatalf("settle(%q): %q does not end a called send", id, state)
	}
	f.must(err)
}

// page reads the conversation's message rows; mapPage then reads their outbox
// rows. GetMessagesByConversation does one after the other.
func (f *sendKeyFixture) page() []sqlite.Message {
	f.t.Helper()
	page, err := f.source.messages.ListMessagesByConversation(context.Background(), "conv", 0, "", 100)
	f.must(err)
	return page
}

func (f *sendKeyFixture) mapPage(page []sqlite.Message) []*db.Message {
	f.t.Helper()
	msgs, err := f.source.mapMessages(page)
	f.must(err)
	return msgs
}

// wantSend checks what the store keeps about a send: its state, the remote ID it
// ended with, and how it got that ID.
func (f *sendKeyFixture) wantSend(id string, state sqlite.OutboxState, remoteID string, source sqlite.ReconciliationSource) {
	f.t.Helper()
	item := f.item(id)
	if item.State != state {
		f.t.Fatalf("send is %q, want %q", item.State, state)
	}
	text := func(value *string) string {
		if value == nil {
			return "none"
		}
		return *value
	}
	if got := text(item.ResultRemoteID); got != remoteID {
		f.t.Fatalf("result_remote_id = %q, want %q", got, remoteID)
	}
	if got := text(item.ReconciliationSource); got != string(source) {
		f.t.Fatalf("reconciliation_source = %q, want %q", got, source)
	}
}

// onlyKey returns the idempotency key of the conversation's one message.
func (f *sendKeyFixture) onlyKey() string {
	f.t.Helper()
	msgs, err := f.source.GetMessagesByConversation("conv", 100)
	f.must(err)
	if len(msgs) != 1 {
		f.t.Fatalf("got %d messages, want 1", len(msgs))
	}
	return msgs[0].IdempotencyKey
}

// A message carries its send's key only once the platform has accepted the
// send with a permanent/exact ID.
func TestMessageCarriesItsSendKeyOnlyOnceTheSendWentOut(t *testing.T) {
	for bridgeKey, keyed := range map[string]bool{"google_messages": true, "whatsmeow": true, "signal_cli": true} {
		for _, kind := range []sqlite.OutboxKind{sqlite.OutboxKindText, sqlite.OutboxKindMedia} {
			for state, wentOut := range map[sqlite.OutboxState]bool{
				sqlite.OutboxQueued:        false,
				sqlite.OutboxDispatching:   false,
				sqlite.OutboxNotDispatched: false,
				sqlite.OutboxUncertain:     false,
				sqlite.OutboxConfirmed:     true,
				sqlite.OutboxStoreFailed:   true,
				sqlite.OutboxRejected:      false,
				sqlite.OutboxCanceled:      false,
			} {
				t.Run(bridgeKey+"/"+string(kind)+"/"+string(state), func(t *testing.T) {
					f := newSendKeyFixture(t, bridgeKey)
					f.enqueue("one", "key-one", kind)
					switch state {
					case sqlite.OutboxQueued:
					case sqlite.OutboxCanceled:
						f.must(f.outbox.Cancel(context.Background(), "outbox-one"))
					default:
						f.lease()
						f.call("one")
						if state != sqlite.OutboxDispatching {
							f.settle("one", state, "remote-one")
						}
					}
					if got := f.item("one").State; got != state {
						t.Fatalf("send is %q, want %q", got, state)
					}
					want := ""
					if keyed && wentOut {
						want = "key-one"
					}
					if got := f.onlyKey(); got != want {
						t.Fatalf("idempotency_key = %q, want %q", got, want)
					}
				})
			}
		}
	}
}

// A send can be confirmed after the page read its message and before the page
// reads its outbox row. The message then lacks the confirmed ID, and waits for
// the next read to get its key.
func TestMessageReadBeforeItsConfirmationGetsItsKeyNextTime(t *testing.T) {
	f := newSendKeyFixture(t, "signal_cli")
	f.enqueue("one", "key-one", sqlite.OutboxKindText)
	f.lease()
	f.call("one")
	page := f.page()
	f.settle("one", sqlite.OutboxConfirmed, "remote-one")
	if got := f.mapPage(page)[0].IdempotencyKey; got != "" {
		t.Fatalf("message read before its confirmation has key %q, want none", got)
	}
	if got := f.onlyKey(); got != "key-one" {
		t.Fatalf("next read has key %q, want key-one", got)
	}
}

// Keys the app makes for its own sends stay inside it. The second is the ID of a
// scheduled send, which the migration to v2 keeps as its key.
func TestMessageNeverCarriesAnInternalSendKey(t *testing.T) {
	for _, key := range []string{"internal/draft/one", "sched:0011223344556677"} {
		for _, state := range []sqlite.OutboxState{sqlite.OutboxConfirmed, sqlite.OutboxStoreFailed} {
			f := newSendKeyFixture(t, "whatsmeow")
			f.enqueue("one", key, sqlite.OutboxKindText)
			f.lease()
			f.call("one")
			f.settle("one", state, "remote-one")
			if got := f.onlyKey(); got != "" {
				t.Fatalf("%s: idempotency_key = %q, want none", state, got)
			}
		}
	}
}

// For any order of identical sends, answers, cancellations and echoes: a
// message's key is that of its own send, which the platform accepted; no two
// messages share a key; every accepted WhatsApp or Signal send's message has
// one; and every Google send reconciled by exact ID has one (while content-
// fallback matches withhold it). Each step is checked on a fresh read, and on
// a page whose messages were read before the step and whose outbox rows were
// read after it.
func TestMessageNeverCarriesAnotherSendsKeyProperty(t *testing.T) {
	type modelSend struct {
		id              string
		arrived         bool // the last call reached the platform
		accepted        bool // and the server got its answer
		exactReconciled bool // Google: echo reconciled by exact TransportRequestID
	}
	ctx := context.Background()
	for _, bridgeKey := range []string{"google_messages", "whatsmeow", "signal_cli"} {
		t.Run(bridgeKey, func(t *testing.T) {
			google := bridgeKey == "google_messages"
			echoID := func(id string) string { return "remote-" + id }
			// WhatsApp and Signal answer with the message's own ID. Google answers
			// with our request ID, until an echo names the real one.
			answerID := func(id string) string {
				if google {
					return "req-" + id
				}
				return echoID(id)
			}
			keysSeen := 0
			property := func(seed int64) bool {
				r := rand.New(rand.NewSource(seed))
				f := newSendKeyFixture(t, bridgeKey)
				tagged := r.Intn(2) == 0 // whether Google's echoes name our request
				var sends []*modelSend
				byKey := map[string]*modelSend{}
				byReqID := map[string]*modelSend{}
				echoes := 0

				echo := func(remoteID, requestID string) {
					echoes++
					message := f.message("echo-"+strconv.Itoa(echoes), remoteID)
					importSourceMessage(t, f.messages, message)
					var err error
					switch {
					case !google:
					case tagged:
						// The echo names every send that has gone out, whatever the store says it did.
						if send := byReqID[requestID]; send != nil {
							switch f.item(send.id).State {
							case sqlite.OutboxUncertain, sqlite.OutboxStoreFailed, sqlite.OutboxConfirmed:
								send.exactReconciled = true
							}
						}
						_, err = f.outbox.ReconcileConfirm(ctx, sqlite.ReconcileRequest{
							AccountID: "acct", TransportRequestID: requestID, ResultRemoteID: remoteID,
						})
					default:
						_, err = f.outbox.ReconcileUncorrelatedEcho(ctx, sqlite.UncorrelatedEchoRequest{
							AccountID:            "acct",
							RemoteConversationID: "remote-conv",
							RemoteMessageID:      remoteID,
							Body:                 message.Body,
							SeenAtMS:             sourceTestTimeMS,
							OccurredAtMS:         sourceTestTimeMS,
						})
					}
					f.must(err)
				}

				act := func() {
					if len(sends) == 0 || r.Intn(4) == 0 {
						send := &modelSend{id: strconv.Itoa(len(sends))}
						f.enqueue(send.id, "key-"+send.id, sqlite.OutboxKindText)
						sends = append(sends, send)
						byKey["key-"+send.id] = send
						byReqID["req-"+send.id] = send
						return
					}
					if r.Intn(8) == 0 { // the same text, sent from the phone
						echo("phone-"+strconv.Itoa(echoes), "req-phone")
						return
					}
					send := sends[r.Intn(len(sends))]
					item := f.item(send.id)
					switch {
					case item.State == sqlite.OutboxQueued, item.State == sqlite.OutboxNotDispatched:
						if r.Intn(4) == 0 {
							f.must(f.outbox.Cancel(ctx, item.OutboxID))
						} else {
							f.lease()
						}
					case item.State == sqlite.OutboxDispatching && item.TransportCalledAtMS == nil:
						f.call(send.id)
						send.arrived = r.Intn(3) != 0
					case item.State == sqlite.OutboxDispatching && send.arrived:
						switch r.Intn(5) {
						case 0: // the echo comes before the answer
							echo(echoID(send.id), item.TransportRequestID)
						case 1:
							f.settle(send.id, sqlite.OutboxUncertain, "")
						case 2:
							f.settle(send.id, sqlite.OutboxStoreFailed, answerID(send.id))
							send.accepted = true
						default:
							f.settle(send.id, sqlite.OutboxConfirmed, answerID(send.id))
							send.accepted = true
						}
					case item.State == sqlite.OutboxDispatching:
						f.settle(send.id, []sqlite.OutboxState{
							sqlite.OutboxUncertain, sqlite.OutboxRejected, sqlite.OutboxNotDispatched,
						}[r.Intn(3)], "")
					case item.State == sqlite.OutboxStoreFailed && r.Intn(2) == 0: // the repair
						_, err := f.outbox.ReconcileConfirm(ctx, sqlite.ReconcileRequest{
							AccountID:          "acct",
							TransportRequestID: item.TransportRequestID,
							ResultRemoteID:     answerID(send.id),
						})
						f.must(err)
					case send.arrived:
						echo(echoID(send.id), item.TransportRequestID)
					}
				}

				check := func(step int, read string, msgs []*db.Message) int {
					owner := map[string]string{}
					for _, m := range msgs {
						key := m.IdempotencyKey
						if key == "" {
							continue
						}
						send := byKey[key]
						expected := send != nil && send.accepted && !google
						wantSourceID := ""
						if send != nil {
							wantSourceID = answerID(send.id)
							if google {
								wantSourceID = echoID(send.id)
								expected = send.exactReconciled
							}
						}
						if !expected || owner[key] != "" ||
							m.MessageID != "local-"+send.id || m.SourceID != wantSourceID {
							t.Errorf("seed %d step %d, %s read: message %q (%q) has key %q (also on %q); its send: %+v",
								seed, step, read, m.MessageID, m.SourceID, key, owner[key], send)
						}
						owner[key] = m.MessageID
					}
					return len(owner)
				}

				for step := 0; step < 30; step++ {
					page := f.page()
					act()
					check(step, "torn", f.mapPage(page))
					got := check(step, "fresh", f.mapPage(f.page()))
					want := 0
					for _, send := range sends {
						if google {
							if send.exactReconciled {
								want++
							}
						} else if send.accepted {
							want++
						}
					}
					if got != want {
						t.Errorf("seed %d step %d: %d messages have keys, want %d", seed, step, got, want)
					}
					keysSeen += got
					if t.Failed() {
						return false
					}
				}
				return true
			}
			if err := quick.Check(property, &quick.Config{MaxCount: 12, Rand: rand.New(rand.NewSource(20261221))}); err != nil {
				t.Fatal(err)
			}
			if keysSeen == 0 {
				t.Fatal("no send was ever accepted")
			}
		})
	}
}

func TestGoogleMessageKeyDependsOnReconciliationSource(t *testing.T) {
	ctx := context.Background()

	t.Run("provisional tmp ID withholds key until exact ReconcileConfirm", func(t *testing.T) {
		f := newSendKeyFixture(t, "google_messages")
		f.enqueue("one", "key-one", sqlite.OutboxKindText)
		f.lease()
		f.call("one")
		f.settle("one", sqlite.OutboxConfirmed, "req-one")

		if got := f.onlyKey(); got != "" {
			t.Fatalf("provisional tmp_ confirm: idempotency_key = %q, want empty", got)
		}
		if src := f.item("one").ReconciliationSource; src != nil {
			t.Fatalf("provisional tmp_ confirm: reconciliation_source = %q, want nil", *src)
		}

		outcome, err := f.outbox.ReconcileConfirm(ctx, sqlite.ReconcileRequest{
			AccountID:          "acct",
			TransportRequestID: "req-one",
			ResultRemoteID:     "remote-one",
		})
		f.must(err)
		if outcome != sqlite.ReconcileOutcomeEnriched {
			t.Fatalf("ReconcileConfirm() = %q, want enriched", outcome)
		}
		if got := f.onlyKey(); got != "key-one" {
			t.Fatalf("after exact ReconcileConfirm: idempotency_key = %q, want key-one", got)
		}
		if src := f.item("one").ReconciliationSource; src == nil || *src != string(sqlite.ReconciliationSourceExact) {
			t.Fatalf("reconciliation_source = %v, want exact", src)
		}
	})

	t.Run("provisional tmp ID reconciled by content fallback withholds key", func(t *testing.T) {
		f := newSendKeyFixture(t, "google_messages")
		f.enqueue("one", "key-one", sqlite.OutboxKindText)
		f.lease()
		f.call("one")
		f.settle("one", sqlite.OutboxConfirmed, "req-one")

		outcome, err := f.outbox.ReconcileUncorrelatedEcho(ctx, sqlite.UncorrelatedEchoRequest{
			AccountID:            "acct",
			RemoteConversationID: "remote-conv",
			RemoteMessageID:      "remote-one",
			Body:                 "same text",
			SeenAtMS:             sourceTestTimeMS,
			OccurredAtMS:         sourceTestTimeMS,
		})
		f.must(err)
		if outcome != sqlite.ReconcileOutcomeEnriched {
			t.Fatalf("ReconcileUncorrelatedEcho() = %q, want enriched", outcome)
		}
		if got := f.onlyKey(); got != "" {
			t.Fatalf("after content fallback: idempotency_key = %q, want empty", got)
		}
		if src := f.item("one").ReconciliationSource; src == nil || *src != string(sqlite.ReconciliationSourceContentFallback) {
			t.Fatalf("reconciliation_source = %v, want content_fallback", src)
		}
	})

	t.Run("uncertain reconciled by exact vs content fallback", func(t *testing.T) {
		for _, exact := range []bool{true, false} {
			f := newSendKeyFixture(t, "google_messages")
			f.enqueue("one", "key-one", sqlite.OutboxKindText)
			f.lease()
			f.call("one")
			f.settle("one", sqlite.OutboxUncertain, "")

			if exact {
				outcome, err := f.outbox.ReconcileConfirm(ctx, sqlite.ReconcileRequest{
					AccountID:          "acct",
					TransportRequestID: "req-one",
					ResultRemoteID:     "remote-one",
				})
				f.must(err)
				if outcome != sqlite.ReconcileOutcomeReconciled {
					t.Fatalf("ReconcileConfirm() = %q, want reconciled", outcome)
				}
				f.wantSend("one", sqlite.OutboxConfirmed, "remote-one", sqlite.ReconciliationSourceExact)
				if got := f.onlyKey(); got != "key-one" {
					t.Fatalf("exact uncertain reconcile: idempotency_key = %q, want key-one", got)
				}
			} else {
				outcome, err := f.outbox.ReconcileUncorrelatedEcho(ctx, sqlite.UncorrelatedEchoRequest{
					AccountID:            "acct",
					RemoteConversationID: "remote-conv",
					RemoteMessageID:      "remote-one",
					Body:                 "same text",
					SeenAtMS:             sourceTestTimeMS,
					OccurredAtMS:         sourceTestTimeMS,
				})
				f.must(err)
				if outcome != sqlite.ReconcileOutcomeEnriched {
					t.Fatalf("ReconcileUncorrelatedEcho() = %q, want enriched", outcome)
				}
				f.wantSend("one", sqlite.OutboxConfirmed, "remote-one", sqlite.ReconciliationSourceContentFallback)
				if got := f.onlyKey(); got != "" {
					t.Fatalf("content fallback uncertain reconcile: idempotency_key = %q, want empty", got)
				}
			}
		}
	})

	t.Run("captioned media uncertain bound by exact vs content fallback", func(t *testing.T) {
		for _, exact := range []bool{true, false} {
			f := newSendKeyFixture(t, "google_messages")
			item := sqlite.NewOutboxItem{
				OutboxID:           "outbox-cap",
				AccountID:          "acct",
				ConversationID:     "conv",
				Kind:               sqlite.OutboxKindMedia,
				IdempotencyKey:     "key-cap",
				PayloadHash:        "hash-cap",
				Operation:          "send_media",
				LocalMessageID:     "local-cap",
				TransportRequestID: "req-cap",
			}
			msg := sqlite.Message{
				MessageID:       "local-cap",
				ConversationID:  "conv",
				AccountID:       "acct",
				RemoteMessageID: "req-cap",
				Direction:       sqlite.MessageDirectionOutgoing,
				Body:            "my caption",
				State:           sqlite.MessageStateActive,
				OccurredAtMS:    sourceTestTimeMS,
			}
			_, _, err := f.outbox.EnqueueOutgoingMediaMessage(ctx, item, msg, sqlite.OutboxAttachment{
				BlobHash: strings.Repeat("ab", 32), SizeBytes: 3, MIME: "image/png", Filename: "photo.png",
			})
			f.must(err)
			f.lease()
			f.call("cap")
			f.settle("cap", sqlite.OutboxUncertain, "")

			if exact {
				outcome, err := f.outbox.ReconcileConfirm(ctx, sqlite.ReconcileRequest{
					AccountID:          "acct",
					TransportRequestID: "req-cap",
					ResultRemoteID:     "remote-img",
				})
				f.must(err)
				if outcome != sqlite.ReconcileOutcomeEnriched {
					t.Fatalf("ReconcileConfirm(image) = %q, want enriched", outcome)
				}
			} else {
				outcome, err := f.outbox.ReconcileUncorrelatedEcho(ctx, sqlite.UncorrelatedEchoRequest{
					AccountID:            "acct",
					RemoteConversationID: "remote-conv",
					RemoteMessageID:      "remote-img",
					Media:                true,
					MIME:                 "image/png",
					SeenAtMS:             sourceTestTimeMS,
					OccurredAtMS:         sourceTestTimeMS,
				})
				f.must(err)
				if outcome != sqlite.ReconcileOutcomeEnriched {
					t.Fatalf("ReconcileUncorrelatedEcho(image) = %q, want enriched", outcome)
				}
			}

			// The image has its ID now, but the send stays uncertain until its caption is in.
			source := sqlite.ReconciliationSourceContentFallback
			if exact {
				source = sqlite.ReconciliationSourceExact
			}
			f.wantSend("cap", sqlite.OutboxUncertain, "remote-img", source)
			if got := f.onlyKey(); got != "" {
				t.Fatalf("exact=%v: idempotency_key before the caption = %q, want empty", exact, got)
			}

			// Even if the caption echo is tagged, the image's reconciliation source governs.
			capOutcome, err := f.outbox.ReconcileCaptionEcho(ctx, sqlite.ReconcileRequest{
				AccountID:          "acct",
				TransportRequestID: "req-cap",
				ResultRemoteID:     "remote-cap",
			})
			f.must(err)
			if capOutcome != sqlite.ReconcileOutcomeReconciled {
				t.Fatalf("ReconcileCaptionEcho() = %q, want reconciled", capOutcome)
			}
			f.wantSend("cap", sqlite.OutboxConfirmed, "remote-img", source)

			want := ""
			if exact {
				want = "key-cap"
			}
			if got := f.onlyKey(); got != want {
				t.Fatalf("exact=%v: idempotency_key = %q, want %q", exact, got, want)
			}
		}
	})
}

// Sends from before the store kept a source have none. A Google one then shows
// no key, as before. WhatsApp and Signal ones keep theirs: their answers always
// name the message.
func TestMessageKeyOfASendWithoutAReconciliationSource(t *testing.T) {
	for bridgeKey, want := range map[string]string{"google_messages": "", "whatsmeow": "key-one", "signal_cli": "key-one"} {
		t.Run(bridgeKey, func(t *testing.T) {
			f := newSendKeyFixture(t, bridgeKey)
			f.enqueue("one", "key-one", sqlite.OutboxKindText)
			f.lease()
			f.call("one")
			f.settle("one", sqlite.OutboxConfirmed, "remote-one")

			rawDB, err := sql.Open("sqlite", f.source.store.Path())
			f.must(err)
			defer rawDB.Close()
			_, err = rawDB.ExecContext(context.Background(), `UPDATE outbox SET reconciliation_source = NULL WHERE outbox_id = 'outbox-one'`)
			f.must(err)

			if got := f.onlyKey(); got != want {
				t.Fatalf("idempotency_key = %q, want %q", got, want)
			}
		})
	}
}
