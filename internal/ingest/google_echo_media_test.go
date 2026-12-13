package ingest

// Images sent from OpenMessage, echoed without a TmpID. Before sends carried
// their image and media echoes were paired, each sent image showed as an
// "Empty message" (the local row, with no attachment) beside its echo (the
// image, often only as a thumbnail): all six media sends on the live store
// on 2026-10-24. The Google adapter sends an image as a message with no
// text and any caption as a separate text message, so a captioned image has
// two echoes. These tests drive the real service, worker and store.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"math/rand"
	"reflect"
	"testing"
	"testing/quick"
	"time"

	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/messaging"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
)

// sentImage is the image every test sends; the sent message must end up
// holding exactly these bytes.
var sentImage = []byte("\x89PNG\r\n\x1a\n the original, full-size image")

func sentImageHash() string {
	sum := sha256.Sum256(sentImage)
	return hex.EncodeToString(sum[:])
}

// untaggedImageEcho is the echo of an image: an outgoing message with one
// media part and no text, and no TmpID.
func untaggedImageEcho(remoteID string, status gmproto.MessageStatusType, occurredAt time.Time) *gmproto.Message {
	message := googleEchoMessage(remoteID, "", "", true, occurredAt)
	message.MessageStatus = &gmproto.MessageStatus{Status: status}
	message.MessageInfo = []*gmproto.MessageInfo{{
		Data: &gmproto.MessageInfo_MediaContent{MediaContent: &gmproto.MediaContent{
			MediaID:       "media-" + remoteID,
			MediaName:     "image.png",
			MimeType:      "image/png",
			Size:          7547,
			DecryptionKey: []byte{0x0a},
		}},
	}}
	return message
}

// imageEcho delivers an image echo this machine receives at arrivedAt.
func (h *googleEchoHarness) imageEcho(t *testing.T, remoteID string, status gmproto.MessageStatusType, arrivedAt time.Time) {
	t.Helper()
	if arrivedAt.Before(h.clock.Now()) {
		t.Fatalf("echo arrives at %v, before the clock's %v", arrivedAt, h.clock.Now())
	}
	h.clock.Set(arrivedAt)
	h.appendMessage(t, untaggedImageEcho(remoteID, status, arrivedAt.Add(phoneClockOffset)))
	h.waitDrained(t)
	if errors := h.counters.Snapshot(googleEchoAccountID).EchoErrors; errors != 0 {
		t.Fatalf("echo reconcile failed %d times", errors)
	}
}

func (h *googleEchoHarness) enqueueImage(t *testing.T, key, caption string) messaging.Submission {
	t.Helper()
	return h.enqueueImageReplyingTo(t, key, caption, "")
}

// enqueueImageReplyingTo queues an image sent as a reply to replyTo, a
// message of the test conversation (none when empty).
func (h *googleEchoHarness) enqueueImageReplyingTo(t *testing.T, key, caption, replyTo string) messaging.Submission {
	t.Helper()
	submission, err := h.service.SendMedia(context.Background(), messaging.SendMediaCommand{
		CommonCommand: messaging.CommonCommand{
			AccountID:      googleEchoAccountID,
			ConversationID: googleEchoConversationID,
			IdempotencyKey: "google-echo-image-" + key,
		},
		Content:          bytes.NewReader(sentImage),
		Filename:         "image.png",
		MIME:             "image/png",
		Caption:          caption,
		ReplyToMessageID: replyTo,
	})
	if err != nil {
		t.Fatalf("MessageService.SendMedia(): %v", err)
	}
	return submission
}

// transportRequestID returns the request ID an outbox item goes out with.
func (h *googleEchoHarness) transportRequestID(t *testing.T, outboxID string) string {
	t.Helper()
	outbox, err := sqlite.NewOutboxRepository(h.store, h.clock.Now)
	if err != nil {
		t.Fatalf("NewOutboxRepository(): %v", err)
	}
	item, err := outbox.FindByID(context.Background(), outboxID)
	if err != nil {
		t.Fatalf("FindByID(): %v", err)
	}
	return item.TransportRequestID
}

// replyTo returns the remote ID of the message messageID quotes, or empty.
func (h *googleEchoHarness) replyTo(t *testing.T, messageID string) string {
	t.Helper()
	inspection := openSQLiteInspector(t, h.storePath)
	defer inspection.Close()
	var reply sql.NullString
	if err := inspection.QueryRow(`SELECT reply_to_remote_id FROM messages WHERE message_id = ?`, messageID).Scan(&reply); err != nil {
		t.Fatalf("read the quote of %s: %v", messageID, err)
	}
	return reply.String
}

// captionEcho returns the echo a media send's caption was paired with, or
// empty.
func (h *googleEchoHarness) captionEcho(t *testing.T, outboxID string) string {
	t.Helper()
	inspection := openSQLiteInspector(t, h.storePath)
	defer inspection.Close()
	var echo sql.NullString
	if err := inspection.QueryRow(`SELECT caption_remote_id FROM outbox WHERE outbox_id = ?`, outboxID).Scan(&echo); err != nil {
		t.Fatalf("read the caption echo of %s: %v", outboxID, err)
	}
	return echo.String
}

func (h *googleEchoHarness) sendImageAt(t *testing.T, key, caption string, createdAt, sentAt time.Time) messaging.Submission {
	t.Helper()
	h.clock.Set(createdAt)
	submission := h.enqueueImage(t, key, caption)
	h.clock.Set(sentAt)
	h.confirm(t, submission.OutboxID)
	return submission
}

// shownMessage is what a message row shows: its text and its attachments, as
// "state:blob hash" per ordinal.
type shownMessage struct {
	body        string
	attachments []string
}

func (h *googleEchoHarness) shown(t *testing.T, messageID string) shownMessage {
	t.Helper()
	inspection, err := sql.Open("sqlite", h.storePath)
	if err != nil {
		t.Fatalf("sql.Open(inspect): %v", err)
	}
	defer inspection.Close()
	var shown shownMessage
	if err := inspection.QueryRow(`SELECT body FROM messages WHERE message_id = ?`, messageID).Scan(&shown.body); err != nil {
		t.Fatalf("read message %s: %v", messageID, err)
	}
	rows, err := inspection.Query(`
		SELECT state, COALESCE(blob_hash, '')
		FROM message_attachments
		WHERE message_id = ?
		ORDER BY ordinal
	`, messageID)
	if err != nil {
		t.Fatalf("read attachments of %s: %v", messageID, err)
	}
	defer rows.Close()
	for rows.Next() {
		var state, hash string
		if err := rows.Scan(&state, &hash); err != nil {
			t.Fatalf("scan attachment: %v", err)
		}
		shown.attachments = append(shown.attachments, state+":"+hash)
	}
	return shown
}

// messageWithRemoteID returns the ID of the test conversation's row holding
// remoteID.
func (h *googleEchoHarness) messageWithRemoteID(t *testing.T, remoteID string) string {
	t.Helper()
	for messageID, remote := range h.remoteIDs(t) {
		if remote == remoteID {
			return messageID
		}
	}
	t.Fatalf("no message holds %q (rows %v)", remoteID, h.remoteIDs(t))
	return ""
}

// assertShowsSentImage checks that messageID shows the image it sent, the
// original bytes, with caption as its text.
func assertShowsSentImage(t *testing.T, h *googleEchoHarness, messageID, caption string) {
	t.Helper()
	want := "downloaded:" + sentImageHash()
	if got := h.shown(t, messageID); got.body != caption || len(got.attachments) != 1 || got.attachments[0] != want {
		t.Fatalf("message %s shows %q %v, want %q with the sent image %s", messageID, got.body, got.attachments, caption, want)
	}
}

// dropSentAttachments puts sent images back as builds before this fix stored
// them: a message with no attachment.
func (h *googleEchoHarness) dropSentAttachments(t *testing.T) {
	t.Helper()
	db, err := sql.Open("sqlite", h.storePath)
	if err != nil {
		t.Fatalf("sql.Open(): %v", err)
	}
	defer db.Close()
	// One connection, so it waits for the harness's writers as the store's do.
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`PRAGMA busy_timeout = 5000`); err != nil {
		t.Fatalf("set busy timeout: %v", err)
	}
	if _, err := db.Exec(`
		DELETE FROM message_attachments
		WHERE message_id IN (SELECT local_message_id FROM outbox WHERE kind = 'media')
	`); err != nil {
		t.Fatalf("drop sent attachments: %v", err)
	}
}

// The live sequence of 2026-10-24: an image sent with no caption, its echo
// first seen 0.51 s after the send went out, then re-delivered.
func TestGoogleImageEchoMergesIntoTheSentImage(t *testing.T) {
	h := newGoogleEchoHarness(t, nil)
	send := h.enqueueImage(t, "image", "")
	// Queued, the message already shows the image it is sending.
	assertShowsSentImage(t, h, send.LocalMessageID, "")
	h.clock.Set(googleEchoNow.Add(2541 * time.Millisecond))
	h.confirm(t, send.OutboxID)
	h.imageEcho(t, "89928", complete, googleEchoNow.Add(3052*time.Millisecond))
	h.imageEcho(t, "89928", delivered, googleEchoNow.Add(5*time.Second))

	h.assertBound(t, send, "89928")
	if got := h.countV2Messages(t); got != 1 {
		t.Fatalf("messages = %d, want one", got)
	}
	// It keeps the original it sent, not the echo's reference.
	assertShowsSentImage(t, h, send.LocalMessageID, "")
	if snapshot := h.counters.Snapshot(googleEchoAccountID); snapshot.EchoContentMatched != 1 || snapshot.EchoErrors != 0 {
		t.Fatalf("counters = %+v, want one content match and no errors", snapshot)
	}
}

// A captioned image is two messages on the phone: the image, then the
// caption, which the Google adapter sends trimmed. The sent message shows both,
// the caption as typed, until the caption's echo arrives, then the caption is
// its own message, whichever echo comes first.
func TestGoogleCaptionEchoBecomesItsOwnMessage(t *testing.T) {
	for _, captionFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("captionFirst=%v", captionFirst), func(t *testing.T) {
			h := newGoogleEchoHarness(t, nil)
			send := h.sendImageAt(t, "captioned", "  look at this\n", googleEchoNow, googleEchoNow.Add(time.Second))
			if len(h.sender.captions) != 1 || h.sender.captions[0] != "  look at this\n" {
				t.Fatalf("captions sent = %q, want the caption as typed", h.sender.captions)
			}
			assertShowsSentImage(t, h, send.LocalMessageID, "  look at this\n")

			image := func(at time.Duration) { h.imageEcho(t, "89928", complete, googleEchoNow.Add(at)) }
			caption := func(at time.Duration) { h.echo(t, "89929", "look at this", complete, googleEchoNow.Add(at)) }
			if captionFirst {
				caption(1400 * time.Millisecond)
				image(1500 * time.Millisecond)
			} else {
				image(1400 * time.Millisecond)
				caption(1500 * time.Millisecond)
			}

			h.assertBound(t, send, "89928")
			if got := h.countV2Messages(t); got != 2 {
				t.Fatalf("messages = %d (%v), want the image and its caption", got, h.remoteIDs(t))
			}
			assertShowsSentImage(t, h, send.LocalMessageID, "")
			if got := h.shown(t, h.messageWithRemoteID(t, "89929")); got.body != "look at this" || len(got.attachments) != 0 {
				t.Fatalf("caption message shows %q %v, want the caption alone", got.body, got.attachments)
			}
		})
	}
}

// Sol r1 P2-3: the Google adapter sends an image with no text and no quote,
// and its caption, with the quote, as a message of its own. So no frame of
// the image (its echo, or any status re-delivery of it) speaks for either.
// The sent message is the only copy of both (the dispatcher sends the caption
// from it and SendAgain copies it), so it keeps them until the caption's own
// echo moves them out, and for good if that echo never comes (the caption was
// refused, or its echo lost). Before, the image echo's projection erased
// them, and the caption echo that followed paired with nothing.
func TestGoogleImageEchoKeepsTheCaptionUntilItsEcho(t *testing.T) {
	for _, captionEchoes := range []bool{true, false} {
		t.Run(fmt.Sprintf("captionEchoes=%v", captionEchoes), func(t *testing.T) {
			h := newGoogleEchoHarness(t, nil)
			h.echo(t, "89000", "hello", complete, googleEchoNow)
			send := h.enqueueImageReplyingTo(t, "quoted", "  look at this\n", h.messageWithRemoteID(t, "89000"))
			h.clock.Set(googleEchoNow.Add(time.Second))
			h.confirm(t, send.OutboxID)
			keepsCaption := func(when string) {
				t.Helper()
				assertShowsSentImage(t, h, send.LocalMessageID, "  look at this\n")
				if got := h.replyTo(t, send.LocalMessageID); got != "89000" {
					t.Fatalf("%s: sent image quotes %q, want 89000 until its caption's echo", when, got)
				}
			}

			h.imageEcho(t, "89928", complete, googleEchoNow.Add(1400*time.Millisecond))
			h.assertBound(t, send, "89928")
			keepsCaption("after the image's echo")
			h.imageEcho(t, "89928", delivered, googleEchoNow.Add(1450*time.Millisecond))
			keepsCaption("after its re-delivery")

			if captionEchoes {
				caption := untaggedEcho("89929", "look at this", complete, googleEchoNow.Add(1500*time.Millisecond+phoneClockOffset))
				caption.ReplyMessage = &gmproto.ReplyMessage{MessageID: "89000"}
				h.clock.Set(googleEchoNow.Add(1500 * time.Millisecond))
				h.appendMessage(t, caption)
				h.waitDrained(t)
			}
			h.imageEcho(t, "89928", delivered, googleEchoNow.Add(time.Minute))
			h.assertBound(t, send, "89928")
			matched := uint64(2)
			if !captionEchoes {
				keepsCaption("a minute later")
				if got := h.countV2Messages(t); got != 2 {
					t.Fatalf("messages = %d (%v), want the quoted text and the image, showing its caption", got, h.remoteIDs(t))
				}
				matched = 1
			} else {
				assertShowsSentImage(t, h, send.LocalMessageID, "")
				if got := h.replyTo(t, send.LocalMessageID); got != "" {
					t.Fatalf("sent image still quotes %q beside its caption, which quotes it too", got)
				}
				captionRow := h.messageWithRemoteID(t, "89929")
				if got := h.shown(t, captionRow); got.body != "look at this" || len(got.attachments) != 0 {
					t.Fatalf("caption message shows %q %v, want the caption alone", got.body, got.attachments)
				}
				if got := h.replyTo(t, captionRow); got != "89000" {
					t.Fatalf("caption quotes %q, want 89000", got)
				}
				if got := h.captionEcho(t, send.OutboxID); got != "89929" {
					t.Fatalf("caption echo = %q, want 89929", got)
				}
				if got := h.countV2Messages(t); got != 3 {
					t.Fatalf("messages = %d (%v), want the quoted text, the image and its caption", got, h.remoteIDs(t))
				}
			}
			// The image echo and the caption echo are each paired with the
			// send: the caption is not left over because it was already gone.
			if snapshot := h.counters.Snapshot(googleEchoAccountID); snapshot.EchoContentMatched != matched || snapshot.EchoErrors != 0 {
				t.Fatalf("counters = %+v, want %d content matches and no errors", snapshot, matched)
			}
		})
	}
}

// Sol r1 P2-2: a paired caption's echo stays a row of its own, so pairing it
// must claim it. Otherwise a later frame of the same text (here a DELIVERED
// re-delivery of the caption, which gets past the inbox's dedupe, or the
// startup repair) pairs the same echo again: with a text sent since, which
// then holds the caption's remote ID, or with a later image's caption, which
// leaves that image before its own echo is in. Whichever echo comes first:
// in the image-first order the claim needs the image echo to leave the
// caption for its own echo (P2-3).
func TestGoogleCaptionEchoIsClaimedOnce(t *testing.T) {
	at := func(d time.Duration) time.Time { return googleEchoNow.Add(d) }
	for _, captionFirst := range []bool{true, false} {
		t.Run(fmt.Sprintf("captionFirst=%v", captionFirst), func(t *testing.T) {
			captionAt, imageAt := 1400*time.Millisecond, 1500*time.Millisecond
			if !captionFirst {
				captionAt, imageAt = imageAt, captionAt
			}
			sendCaptioned := func(t *testing.T) (*googleEchoHarness, messaging.Submission) {
				t.Helper()
				h := newGoogleEchoHarness(t, nil)
				image := h.sendImageAt(t, "a", "ok", at(0), at(time.Second))
				if captionFirst {
					h.echo(t, "95001", "ok", complete, at(captionAt))
					h.imageEcho(t, "95000", complete, at(imageAt))
				} else {
					h.imageEcho(t, "95000", complete, at(imageAt))
					h.echo(t, "95001", "ok", complete, at(captionAt))
				}
				h.assertBound(t, image, "95000")
				assertShowsSentImage(t, h, image.LocalMessageID, "")
				if got := h.captionEcho(t, image.OutboxID); got != "95001" {
					t.Fatalf("image's caption echo = %q, want 95001", got)
				}
				return h, image
			}
			replayCaption := func(t *testing.T, h *googleEchoHarness) {
				t.Helper()
				h.echoStamped(t, "95001", "ok", delivered, at(3300*time.Millisecond), at(captionAt+phoneClockOffset))
			}

			t.Run("standalone text", func(t *testing.T) {
				h, image := sendCaptioned(t)
				text := h.sendAt(t, "b", "ok", at(3*time.Second), at(3*time.Second))
				replayCaption(t, h)
				if delivery := h.delivery(t, text.OutboxID); delivery.RemoteMessageID == "95001" {
					t.Fatalf("text took the image's caption echo: %+v", delivery)
				}
				h.echo(t, "95002", "ok", complete, at(3500*time.Millisecond))
				h.assertBound(t, text, "95002")
				h.assertBound(t, image, "95000")
				if caption := h.messageWithRemoteID(t, "95001"); caption == text.LocalMessageID || caption == image.LocalMessageID {
					t.Fatalf("caption echo merged into a send (rows %v)", h.remoteIDs(t))
				}
				if got := h.countV2Messages(t); got != 3 {
					t.Fatalf("messages = %d (%v), want the image, its caption and the text", got, h.remoteIDs(t))
				}
				if got := h.captionEcho(t, image.OutboxID); got != "95001" {
					t.Fatalf("image's caption echo = %q, want 95001", got)
				}
			})

			t.Run("repair", func(t *testing.T) {
				h, image := sendCaptioned(t)
				text := h.sendAt(t, "b", "ok", at(3*time.Second), at(3*time.Second))
				report, err := h.service.RepairUncorrelatedEchoDuplicates(context.Background())
				if err != nil || report.Merged != 0 || report.Failed != 0 {
					t.Fatalf("repair = %+v, %v; want nothing paired (the caption echo is the image's)", report, err)
				}
				if delivery := h.delivery(t, text.OutboxID); delivery.RemoteMessageID == "95001" {
					t.Fatalf("text took the image's caption echo: %+v", delivery)
				}
				h.echo(t, "95002", "ok", complete, at(3500*time.Millisecond))
				h.assertBound(t, text, "95002")
				h.assertBound(t, image, "95000")
				if got := h.countV2Messages(t); got != 3 {
					t.Fatalf("messages = %d (%v), want the image, its caption and the text", got, h.remoteIDs(t))
				}
			})

			t.Run("second image", func(t *testing.T) {
				h, image := sendCaptioned(t)
				second := h.sendImageAt(t, "d", "ok", at(3*time.Second), at(3*time.Second))
				replayCaption(t, h)
				assertShowsSentImage(t, h, second.LocalMessageID, "ok")
				h.echo(t, "95003", "ok", complete, at(3400*time.Millisecond))
				h.imageEcho(t, "95004", complete, at(3500*time.Millisecond))
				h.assertBound(t, second, "95004")
				assertShowsSentImage(t, h, second.LocalMessageID, "")
				assertShowsSentImage(t, h, image.LocalMessageID, "")
				if got := h.countV2Messages(t); got != 4 {
					t.Fatalf("messages = %d (%v), want two images and two captions", got, h.remoteIDs(t))
				}
				if first, again := h.captionEcho(t, image.OutboxID), h.captionEcho(t, second.OutboxID); first != "95001" || again != "95003" {
					t.Fatalf("caption echoes = %q and %q, want 95001 and 95003", first, again)
				}
			})
		})
	}
}

// Sol r1 P3-1: the Google adapter sends a reply's quote with the caption, not
// with the image, so the caption's echo carries it. When the caption moves
// out of the sent image, the quote goes with it, or the thread shows it twice.
// Here both echoes outrun the confirm and project as rows of their own, and
// the startup repair pairs them.
func TestGoogleCaptionTakesTheQuoteFromTheSentImage(t *testing.T) {
	h := newGoogleEchoHarness(t, nil)
	target := h.sendAt(t, "target", "hi", googleEchoNow, googleEchoNow)
	h.echo(t, "96000", "hi", complete, googleEchoNow.Add(500*time.Millisecond))
	h.assertBound(t, target, "96000")

	at := googleEchoNow.Add(time.Minute)
	h.clock.Set(at)
	send := h.enqueueImageReplyingTo(t, "quoted", "look", target.LocalMessageID)
	if got := h.replyTo(t, send.LocalMessageID); got != "96000" {
		t.Fatalf("queued image quotes %q, want 96000", got)
	}
	h.imageEcho(t, "96001", complete, at.Add(300*time.Millisecond))
	caption := untaggedEcho("96002", "look", complete, at.Add(400*time.Millisecond+phoneClockOffset))
	caption.ReplyMessage = &gmproto.ReplyMessage{MessageID: "96000"}
	h.clock.Set(at.Add(400 * time.Millisecond))
	h.appendMessage(t, caption)
	h.waitDrained(t)
	if got := h.countV2Messages(t); got != 4 {
		t.Fatalf("messages before the confirm = %d (%v), want the target, the send and both echoes", got, h.remoteIDs(t))
	}
	h.clock.Set(at.Add(800 * time.Millisecond))
	h.confirm(t, send.OutboxID)

	report, err := h.service.RepairUncorrelatedEchoDuplicates(context.Background())
	if err != nil || report.Failed != 0 {
		t.Fatalf("repair = %+v, %v; want no failure", report, err)
	}
	h.assertBound(t, send, "96001")
	assertShowsSentImage(t, h, send.LocalMessageID, "")
	captionRow := h.messageWithRemoteID(t, "96002")
	if got := h.shown(t, captionRow); got.body != "look" || len(got.attachments) != 0 {
		t.Fatalf("caption message shows %q %v, want the caption alone", got.body, got.attachments)
	}
	if got := h.replyTo(t, captionRow); got != "96000" {
		t.Fatalf("caption quotes %q, want 96000", got)
	}
	if got := h.countV2Messages(t); got != 3 {
		t.Fatalf("messages = %d (%v), want the target, the image and its caption", got, h.remoteIDs(t))
	}
	if got := h.replyTo(t, send.LocalMessageID); got != "" {
		t.Fatalf("sent image still quotes %q beside its caption, which quotes it too", got)
	}
}

// Sol r1 P3-2: the Google adapter tags a caption with its image's request ID
// plus ":caption" (bridge.CaptionRequestIDSuffix). A phone that echoes that
// tag must still see the caption move out of the sent message, as an
// untagged caption echo does, whichever echo comes first; before, the tag
// matched no send and the caption showed twice.
func TestGoogleTaggedCaptionEchoSplitsTheCaption(t *testing.T) {
	for _, captionFirst := range []bool{true, false} {
		t.Run(fmt.Sprintf("captionFirst=%v", captionFirst), func(t *testing.T) {
			h := newGoogleEchoHarness(t, nil)
			send := h.sendImageAt(t, "tagged", "  look\n", googleEchoNow, googleEchoNow.Add(time.Second))
			requestID := h.transportRequestID(t, send.OutboxID)
			caption := func(at time.Duration) {
				h.clock.Set(googleEchoNow.Add(at))
				h.appendMessage(t, googleEchoMessage("97001", requestID+":caption", "look", true, googleEchoNow.Add(at+phoneClockOffset)))
				h.waitDrained(t)
			}
			image := func(at time.Duration) {
				h.clock.Set(googleEchoNow.Add(at))
				message := untaggedImageEcho("97000", complete, googleEchoNow.Add(at+phoneClockOffset))
				message.TmpID = requestID
				h.appendMessage(t, message)
				h.waitDrained(t)
			}
			if captionFirst {
				caption(1400 * time.Millisecond)
				assertShowsSentImage(t, h, send.LocalMessageID, "")
				image(1500 * time.Millisecond)
			} else {
				image(1400 * time.Millisecond)
				// The image's echo leaves the caption for the caption's (P2-3).
				assertShowsSentImage(t, h, send.LocalMessageID, "  look\n")
				caption(1500 * time.Millisecond)
			}

			h.assertBound(t, send, "97000")
			assertShowsSentImage(t, h, send.LocalMessageID, "")
			if got := h.countV2Messages(t); got != 2 {
				t.Fatalf("messages = %d (%v), want the image and its caption", got, h.remoteIDs(t))
			}
			if got := h.shown(t, h.messageWithRemoteID(t, "97001")); got.body != "look" || len(got.attachments) != 0 {
				t.Fatalf("caption message shows %q %v, want the caption alone", got.body, got.attachments)
			}
			if snapshot := h.counters.Snapshot(googleEchoAccountID); snapshot.EchoNotFound != 0 || snapshot.EchoErrors != 0 {
				t.Fatalf("counters = %+v, want both echoes matched to the send", snapshot)
			}
			if got := h.captionEcho(t, send.OutboxID); got != "97001" {
				t.Fatalf("caption echo = %q, want 97001", got)
			}
		})
	}
}

// sendImageLeftUncertain queues an image with caption and dispatches it at
// +1 s, the sender failing it with captionErr once the image is out, and
// checks the send is left uncertain.
func (h *googleEchoHarness) sendImageLeftUncertain(t *testing.T, key, caption string, captionErr error) messaging.Submission {
	t.Helper()
	h.sender.mediaErr = captionErr
	send := h.enqueueImage(t, key, caption)
	h.clock.Set(googleEchoNow.Add(time.Second))
	if processed, err := h.service.DispatchDue(context.Background(), 1); err != nil || processed != 1 {
		t.Fatalf("DispatchDue() = %d, %v; want 1, nil", processed, err)
	}
	if delivery := h.delivery(t, send.OutboxID); delivery.State != messaging.OutboxUncertain || delivery.ErrorCode != "send_media" || delivery.RemoteMessageID != "" {
		t.Fatalf("delivery after the caption failed = %+v, want uncertain (send_media) with no remote ID", delivery)
	}
	return send
}

// Sol r1 P2-4: the Google adapter sends a captioned image as two messages, so
// the image's echo shows only that the image went out. When the phone takes
// the image and refuses the caption (google.Adapter.SendMedia's
// google_caption_send_rejected), the send is left uncertain, and its image's
// echo must bind it without settling it: it takes the image's remote ID, the
// refused caption stays on the sent image, and the user can send it again.
// Before, the image's echo confirmed the send, which then read as delivered
// and could not be sent again. Live, and through a pre-fix build's echo rows
// and the startup repair.
func TestGoogleImageEchoLeavesRefusedCaptionUncertain(t *testing.T) {
	refused := bridge.OpError{
		Class:       bridge.FailureTransient,
		Operation:   "send_media",
		Fingerprint: "google_caption_send_rejected",
		Cause:       errors.New("Google media caption send returned FAILED"),
	}
	for _, viaRepair := range []bool{false, true} {
		t.Run(fmt.Sprintf("viaRepair=%v", viaRepair), func(t *testing.T) {
			var h *googleEchoHarness
			if viaRepair {
				h = newGoogleEchoHarnessWithObserver(t, nil, preFixObserver)
			} else {
				h = newGoogleEchoHarness(t, nil)
			}
			send := h.sendImageLeftUncertain(t, "refused", "look at this", refused)
			h.imageEcho(t, "95001", complete, googleEchoNow.Add(1400*time.Millisecond))
			h.imageEcho(t, "95001", delivered, googleEchoNow.Add(5*time.Second))
			if viaRepair {
				if got := h.countV2Messages(t); got != 2 {
					t.Fatalf("messages before repair = %d (%v), want the send beside its image's echo", got, h.remoteIDs(t))
				}
				report, err := h.service.RepairUncorrelatedEchoDuplicates(context.Background())
				if err != nil || report.Merged != 1 || report.Failed != 0 {
					t.Fatalf("repair = %+v, %v; want the image paired", report, err)
				}
			}

			if delivery := h.delivery(t, send.OutboxID); delivery.State != messaging.OutboxUncertain || delivery.ErrorCode != "send_media" || delivery.RemoteMessageID != "95001" {
				t.Fatalf("delivery = %+v, want still uncertain (send_media), bound to its image's echo 95001", delivery)
			}
			if got := h.remoteIDs(t)[send.LocalMessageID]; got != "95001" {
				t.Fatalf("sent image holds %q, want its echo 95001 (rows %v)", got, h.remoteIDs(t))
			}
			if got := h.countV2Messages(t); got != 1 {
				t.Fatalf("messages = %d (%v), want the sent image alone", got, h.remoteIDs(t))
			}
			assertShowsSentImage(t, h, send.LocalMessageID, "look at this")
			if viaRepair {
				if again, err := h.service.RepairUncorrelatedEchoDuplicates(context.Background()); err != nil || again.Merged != 0 || again.Failed != 0 {
					t.Fatalf("second repair = %+v, %v; want nothing paired", again, err)
				}
			}
			if _, err := h.service.SendAgain(context.Background(), send.OutboxID, "google-echo-image-refused-again"); err != nil {
				t.Fatalf("SendAgain() after the image's echo: %v", err)
			}
		})
	}
}

// Sol r1 P2-4: a caption whose call timed out may still have gone out. Its
// echo then settles the send its image's echo bound but left uncertain: both
// of its messages are in. A caption echo that comes first takes the caption
// off the sent image and settles nothing (the image may not be out), so the
// image's echo that follows confirms the send as for any image. A caption
// echo tagged with the image's request ID (bridge.CaptionRequestIDSuffix)
// settles it the same way; a tagged image echo confirms the send on its own
// (ReconcileConfirm), so the image's echo here is untagged.
func TestGoogleCaptionEchoSettlesUncertainImageSend(t *testing.T) {
	timedOut := bridge.OpError{
		Class:       bridge.FailureTransient,
		Operation:   "send_media",
		Fingerprint: "google_caption_send_failed",
		Dispatch:    bridge.DispatchUncertain,
		Cause:       errors.New("send Google media caption: context deadline exceeded"),
	}
	for _, tagged := range []bool{false, true} {
		for _, captionFirst := range []bool{false, true} {
			t.Run(fmt.Sprintf("tagged=%v/captionFirst=%v", tagged, captionFirst), func(t *testing.T) {
				h := newGoogleEchoHarness(t, nil)
				send := h.sendImageLeftUncertain(t, "timed-out", "look at this", timedOut)
				requestID := h.transportRequestID(t, send.OutboxID)
				image := func(at time.Duration) { h.imageEcho(t, "96001", complete, googleEchoNow.Add(at)) }
				caption := func(at time.Duration) {
					if !tagged {
						h.echo(t, "96002", "look at this", complete, googleEchoNow.Add(at))
						return
					}
					h.clock.Set(googleEchoNow.Add(at))
					h.appendMessage(t, googleEchoMessage("96002", requestID+":caption", "look at this", true, googleEchoNow.Add(at+phoneClockOffset)))
					h.waitDrained(t)
				}
				if captionFirst {
					caption(1400 * time.Millisecond)
					assertShowsSentImage(t, h, send.LocalMessageID, "")
					if delivery := h.delivery(t, send.OutboxID); delivery.State != messaging.OutboxUncertain || delivery.RemoteMessageID != "" {
						t.Fatalf("delivery after the caption's echo alone = %+v, want still uncertain and unbound", delivery)
					}
					image(1500 * time.Millisecond)
				} else {
					image(1400 * time.Millisecond)
					if delivery := h.delivery(t, send.OutboxID); delivery.State != messaging.OutboxUncertain || delivery.RemoteMessageID != "96001" {
						t.Fatalf("delivery after the image's echo = %+v, want uncertain at 96001 until its caption's echo", delivery)
					}
					assertShowsSentImage(t, h, send.LocalMessageID, "look at this")
					caption(1500 * time.Millisecond)
				}

				h.assertBound(t, send, "96001")
				if delivery := h.delivery(t, send.OutboxID); delivery.ErrorClass != "" || delivery.ErrorCode != "" {
					t.Fatalf("settled delivery = %+v, want its error cleared", delivery)
				}
				assertShowsSentImage(t, h, send.LocalMessageID, "")
				if got := h.shown(t, h.messageWithRemoteID(t, "96002")); got.body != "look at this" || len(got.attachments) != 0 {
					t.Fatalf("caption message shows %q %v, want the caption alone", got.body, got.attachments)
				}
				if got := h.countV2Messages(t); got != 2 {
					t.Fatalf("messages = %d (%v), want the image and its caption", got, h.remoteIDs(t))
				}
				if got := h.captionEcho(t, send.OutboxID); got != "96002" {
					t.Fatalf("caption echo = %q, want 96002", got)
				}
				if snapshot := h.counters.Snapshot(googleEchoAccountID); snapshot.EchoNotFound != 0 || snapshot.EchoErrors != 0 {
					t.Fatalf("counters = %+v, want both echoes matched to the send", snapshot)
				}
			})
		}
	}
}

// dispatchImageHeldAfterImage queues an image with caption and dispatches it
// at +1 s on another goroutine. The sender reports the image out (MediaSent)
// at +1 s, then holds the call, as a caption still being sent holds it, so
// the send stays dispatching until finish lets the call end at the given
// time and waits for the dispatch.
func (h *googleEchoHarness) dispatchImageHeldAfterImage(t *testing.T, key, caption string) (messaging.Submission, func(at time.Time)) {
	t.Helper()
	sent, release := make(chan struct{}), make(chan struct{})
	h.sender.mediaSent, h.sender.releaseMedia = sent, release
	send := h.enqueueImage(t, key, caption)
	h.clock.Set(googleEchoNow.Add(time.Second))
	dispatched := make(chan error, 1)
	go func() {
		processed, err := h.service.DispatchDue(context.Background(), 1)
		if err == nil && processed != 1 {
			err = fmt.Errorf("dispatched %d sends, want 1", processed)
		}
		dispatched <- err
	}()
	released := false
	// A test that stops early still lets the call end before the harness
	// closes the store (cleanups run last-registered first).
	t.Cleanup(func() {
		if !released {
			close(release)
			select {
			case <-dispatched:
			case <-time.After(5 * time.Second):
				t.Error("DispatchDue() did not return")
			}
		}
	})
	select {
	case <-sent:
	case err := <-dispatched:
		t.Fatalf("DispatchDue() = %v before the image went out", err)
	case <-time.After(5 * time.Second):
		t.Fatal("the image was not sent")
	}
	finish := func(at time.Time) {
		t.Helper()
		h.clock.Set(at)
		released = true
		close(release)
		select {
		case err := <-dispatched:
			if err != nil {
				t.Fatalf("DispatchDue(): %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("DispatchDue() did not return")
		}
	}
	return send, finish
}

// Sol r1 P2-5: the Google adapter sends a caption after its image, in a call
// of its own that can run up to its timeout, and the send's outcome is
// recorded only when that call ends. The image's echo comes about 0.4 s after
// the image went out, so behind a slow caption it comes while the send is
// still dispatching, pairs with nothing and projects as a message of its own.
// Once the outcome is in, the dispatcher pairs the send with it, measured
// from when the image went out. Before, nothing looked at that echo again,
// and a re-delivery or the startup repair measured the send from the end of
// the caption's call: a caption call over about 5 s left the image shown
// twice for good.
func TestGoogleImageEchoDuringCaptionSendPairsAtFinalization(t *testing.T) {
	for _, captionCall := range []time.Duration{time.Second, 10 * time.Second} {
		t.Run(fmt.Sprintf("captionCall=%v", captionCall), func(t *testing.T) {
			h := newGoogleEchoHarness(t, nil)
			send, finish := h.dispatchImageHeldAfterImage(t, "slow-caption", "look at this")
			h.imageEcho(t, "96001", complete, googleEchoNow.Add(1400*time.Millisecond))
			if got := h.countV2Messages(t); got != 2 {
				t.Fatalf("messages while dispatching = %d (%v), want the send beside its image's echo", got, h.remoteIDs(t))
			}
			finalized := googleEchoNow.Add(time.Second + captionCall)
			finish(finalized)

			h.assertBound(t, send, "96001")
			if got := h.countV2Messages(t); got != 1 {
				t.Fatalf("messages = %d (%v), want the sent image alone", got, h.remoteIDs(t))
			}
			assertShowsSentImage(t, h, send.LocalMessageID, "look at this")

			// A re-delivery of the image changes nothing; the caption's echo
			// moves the caption out.
			h.imageEcho(t, "96001", delivered, finalized.Add(200*time.Millisecond))
			h.echo(t, "96002", "look at this", complete, finalized.Add(400*time.Millisecond))
			h.assertBound(t, send, "96001")
			assertShowsSentImage(t, h, send.LocalMessageID, "")
			if got := h.shown(t, h.messageWithRemoteID(t, "96002")); got.body != "look at this" || len(got.attachments) != 0 {
				t.Fatalf("caption message shows %q %v, want the caption alone", got.body, got.attachments)
			}
			if got := h.countV2Messages(t); got != 2 {
				t.Fatalf("messages = %d (%v), want the image and its caption", got, h.remoteIDs(t))
			}
			if report, err := h.service.RepairUncorrelatedEchoDuplicates(context.Background()); err != nil || report.Merged != 0 || report.Failed != 0 {
				t.Fatalf("repair = %+v, %v; want nothing left to pair", report, err)
			}
			if snapshot := h.counters.Snapshot(googleEchoAccountID); snapshot.EchoErrors != 0 {
				t.Fatalf("counters = %+v, want no reconcile errors", snapshot)
			}
		})
	}
}

// Sol r1 P2-5 with P2-4: a caption whose call timed out (after 45 s, the
// Google adapter's bound) may or may not have gone out, so the send is left
// uncertain. Its image's echo, which came while the caption was being sent,
// binds the send once that outcome is in, and leaves it uncertain for the
// caption's own echo to settle. Before, the echo stayed a second copy of the
// image, too far from the outcome for any later pairing.
func TestGoogleImageEchoDuringTimedOutCaptionBindsButStaysUncertain(t *testing.T) {
	h := newGoogleEchoHarness(t, nil)
	h.sender.mediaErr = bridge.OpError{
		Class:       bridge.FailureTransient,
		Operation:   "send_media",
		Fingerprint: "google_caption_send_failed",
		Dispatch:    bridge.DispatchUncertain,
		Cause:       errors.New("send Google media caption: context deadline exceeded"),
	}
	send, finish := h.dispatchImageHeldAfterImage(t, "timed-out-caption", "look at this")
	h.imageEcho(t, "96001", complete, googleEchoNow.Add(1400*time.Millisecond))
	if got := h.countV2Messages(t); got != 2 {
		t.Fatalf("messages while dispatching = %d (%v), want the send beside its image's echo", got, h.remoteIDs(t))
	}
	finish(googleEchoNow.Add(46 * time.Second))

	if delivery := h.delivery(t, send.OutboxID); delivery.State != messaging.OutboxUncertain || delivery.ErrorCode != "send_media" || delivery.RemoteMessageID != "96001" {
		t.Fatalf("delivery = %+v, want uncertain (send_media), bound to its image's echo 96001", delivery)
	}
	if got := h.remoteIDs(t)[send.LocalMessageID]; got != "96001" {
		t.Fatalf("sent image holds %q, want its echo 96001 (rows %v)", got, h.remoteIDs(t))
	}
	if got := h.countV2Messages(t); got != 1 {
		t.Fatalf("messages = %d (%v), want the sent image alone", got, h.remoteIDs(t))
	}
	assertShowsSentImage(t, h, send.LocalMessageID, "look at this")
}

// The pairing at a media send's finalization sees only echoes stored so far,
// which for most sends do not yet include the send's own. An image sent from
// the phone 2 s before fits well enough to pair with it when nothing else is
// there, but no echo first seen before the send's call started can be the
// send's: it is left for the send's own echo to win when it comes.
func TestGoogleImageEchoFromBeforeTheSendIsNotPairedAtFinalization(t *testing.T) {
	h := newGoogleEchoHarness(t, nil)
	h.imageEcho(t, "97001", complete, googleEchoNow.Add(time.Second)) // sent from the phone
	send := h.sendImageAt(t, "after-phone-image", "", googleEchoNow.Add(2*time.Second), googleEchoNow.Add(3*time.Second))
	assertUnpaired(t, h, send, "97001")
	h.imageEcho(t, "97002", complete, googleEchoNow.Add(3400*time.Millisecond))

	h.assertBound(t, send, "97002")
	if got := h.countV2Messages(t); got != 2 {
		t.Fatalf("messages = %d (%v), want the sent image and the phone's", got, h.remoteIDs(t))
	}
	if snapshot := h.counters.Snapshot(googleEchoAccountID); snapshot.EchoErrors != 0 {
		t.Fatalf("counters = %+v, want no reconcile errors", snapshot)
	}
}

// An image's echo is never taken for a text's, nor a text's for an image's,
// however well its timing fits: each send waits for an echo of its own kind.
func TestGoogleEchoKindsNeverCross(t *testing.T) {
	h := newGoogleEchoHarness(t, nil)
	text := h.sendAt(t, "text", "ok", googleEchoNow, googleEchoNow)
	// An image with the same text, in one message, sent from the phone.
	mms := untaggedImageEcho("91001", complete, googleEchoNow.Add(500*time.Millisecond+phoneClockOffset))
	mms.MessageInfo = append(mms.MessageInfo, &gmproto.MessageInfo{
		Data: &gmproto.MessageInfo_MessageContent{MessageContent: &gmproto.MessageContent{Content: "ok"}},
	})
	h.clock.Set(googleEchoNow.Add(500 * time.Millisecond))
	h.appendMessage(t, mms)
	h.waitDrained(t)
	assertUnpaired(t, h, text, "91001")
	h.echo(t, "91002", "ok", complete, googleEchoNow.Add(800*time.Millisecond))
	h.assertBound(t, text, "91002")

	image := h.sendImageAt(t, "image", "", googleEchoNow.Add(time.Minute), googleEchoNow.Add(time.Minute))
	h.echo(t, "91003", "ok", complete, googleEchoNow.Add(time.Minute+500*time.Millisecond)) // typed on the phone
	if delivery := h.delivery(t, image.OutboxID); delivery.RemoteMessageID == "91003" {
		t.Fatalf("image send paired with a text: %+v", delivery)
	}
	h.imageEcho(t, "91004", complete, googleEchoNow.Add(time.Minute+800*time.Millisecond))
	h.assertBound(t, image, "91004")
	if got := h.countV2Messages(t); got != 4 {
		t.Fatalf("messages = %d (%v), want two sends and two phone messages", got, h.remoteIDs(t))
	}
	if snapshot := h.counters.Snapshot(googleEchoAccountID); snapshot.EchoErrors != 0 {
		t.Fatalf("counters = %+v, want no reconcile errors", snapshot)
	}
}

// phoneVoiceNote is a voice note sent from the phone: like an image's echo,
// an outgoing message with one media part, no text and no TmpID.
func phoneVoiceNote(remoteID string, occurredAt time.Time) *gmproto.Message {
	message := untaggedImageEcho(remoteID, complete, occurredAt)
	media := message.MessageInfo[0].GetMediaContent()
	media.MimeType, media.MediaName = "audio/amr", "voice.amr"
	return message
}

// assertShowsPhoneAttachment checks that the row holding remoteID, a message
// sent from the phone, shows its own attachment, not downloaded yet, and no
// text.
func assertShowsPhoneAttachment(t *testing.T, h *googleEchoHarness, remoteID string) {
	t.Helper()
	if got := h.shown(t, h.messageWithRemoteID(t, remoteID)); got.body != "" || len(got.attachments) != 1 || got.attachments[0] != "pending:" {
		t.Fatalf("message %s shows %q %v, want its own attachment, pending", remoteID, got.body, got.attachments)
	}
}

// Sol r1 P2-1: an image's echo is an outgoing message with an attachment and
// no text, and so is an attachment of any kind sent from the phone. A voice
// note seen between an image's confirm and the image's echo fit the send's
// timing best and took its remote ID: its frame then projected onto the sent
// image, dropping the voice note's media, and the image's own echo became a
// second copy of it. A send is never paired with media of another kind.
func TestGoogleImageEchoIsNotTakenFromAPhoneAttachmentOfAnotherKind(t *testing.T) {
	h := newGoogleEchoHarness(t, nil)
	send := h.sendImageAt(t, "image", "", googleEchoNow, googleEchoNow)
	h.clock.Set(googleEchoNow.Add(300 * time.Millisecond))
	h.appendMessage(t, phoneVoiceNote("95001", googleEchoNow.Add(300*time.Millisecond+phoneClockOffset)))
	h.waitDrained(t)
	assertUnpaired(t, h, send, "95001")
	assertShowsPhoneAttachment(t, h, "95001")

	h.imageEcho(t, "95002", complete, googleEchoNow.Add(550*time.Millisecond))
	h.assertBound(t, send, "95002")
	assertShowsSentImage(t, h, send.LocalMessageID, "")
	assertShowsPhoneAttachment(t, h, "95001")
	if got := h.countV2Messages(t); got != 2 {
		t.Fatalf("messages = %d (%v), want the sent image and the phone's voice note", got, h.remoteIDs(t))
	}
}

// Images sent before this fix: the sent message has no attachment and the
// echo projected beside it. The startup repair gives the message its image,
// merges the echo into it and moves any caption out, once. A caption of only
// whitespace never goes out, so it stays.
func TestRepairMergesImageEchoesIntoSentImages(t *testing.T) {
	h := newGoogleEchoHarnessWithObserver(t, nil, preFixObserver)
	plain := h.sendImageAt(t, "plain", "", googleEchoNow, googleEchoNow)
	h.imageEcho(t, "92001", complete, googleEchoNow.Add(511*time.Millisecond))
	captioned := h.sendImageAt(t, "captioned", " here\n", googleEchoNow.Add(time.Minute), googleEchoNow.Add(time.Minute))
	h.imageEcho(t, "92002", complete, googleEchoNow.Add(time.Minute+453*time.Millisecond))
	h.echo(t, "92003", "here", complete, googleEchoNow.Add(time.Minute+600*time.Millisecond))
	blank := h.sendImageAt(t, "blank", " \n ", googleEchoNow.Add(2*time.Minute), googleEchoNow.Add(2*time.Minute))
	h.imageEcho(t, "92004", complete, googleEchoNow.Add(2*time.Minute+387*time.Millisecond))
	h.dropSentAttachments(t)
	if got := h.countV2Messages(t); got != 7 {
		t.Fatalf("messages before repair = %d, want each send beside its echoes", got)
	}

	report, err := h.service.RepairUncorrelatedEchoDuplicates(context.Background())
	if err != nil || report.Attached != 3 || report.Merged != 4 || report.Failed != 0 {
		t.Fatalf("repair = %+v, %v; want 3 attached and 4 pairs (three images, one caption)", report, err)
	}
	h.assertBound(t, plain, "92001")
	h.assertBound(t, captioned, "92002")
	h.assertBound(t, blank, "92004")
	assertShowsSentImage(t, h, plain.LocalMessageID, "")
	assertShowsSentImage(t, h, captioned.LocalMessageID, "")
	assertShowsSentImage(t, h, blank.LocalMessageID, " \n ")
	if got := h.shown(t, h.messageWithRemoteID(t, "92003")); got.body != "here" || len(got.attachments) != 0 {
		t.Fatalf("caption message shows %q %v, want the caption alone", got.body, got.attachments)
	}
	if got := h.countV2Messages(t); got != 4 {
		t.Fatalf("messages after repair = %d (%v), want three images and a caption", got, h.remoteIDs(t))
	}

	if again, err := h.service.RepairUncorrelatedEchoDuplicates(context.Background()); err != nil || again != (sqlite.EchoDuplicateRepairReport{}) {
		t.Fatalf("second repair = %+v, %v; want nothing to do", again, err)
	}
}

// Sol r1 P2-1, through the startup repair: a voice note sent from the phone,
// stored 0.5 s after an image's send went out, fits the send better than the
// image's own echo at 0.9 s. Paired, it was merged into the sent image, which
// deleted the voice note and left the image's echo beside it.
func TestRepairDoesNotMergeAPhoneAttachmentOfAnotherKind(t *testing.T) {
	h := newGoogleEchoHarnessWithObserver(t, nil, preFixObserver)
	send := h.sendImageAt(t, "image", "", googleEchoNow, googleEchoNow)
	h.clock.Set(googleEchoNow.Add(500 * time.Millisecond))
	h.appendMessage(t, phoneVoiceNote("95001", googleEchoNow.Add(500*time.Millisecond+phoneClockOffset)))
	h.waitDrained(t)
	h.imageEcho(t, "95002", complete, googleEchoNow.Add(900*time.Millisecond))
	h.dropSentAttachments(t)
	if got := h.countV2Messages(t); got != 3 {
		t.Fatalf("messages before repair = %d (%v), want the send, the voice note and the image's echo", got, h.remoteIDs(t))
	}

	report, err := h.service.RepairUncorrelatedEchoDuplicates(context.Background())
	if err != nil || report.Attached != 1 || report.Merged != 1 || report.Failed != 0 {
		t.Fatalf("repair = %+v, %v; want 1 attached and 1 pair", report, err)
	}
	h.assertBound(t, send, "95002")
	assertShowsSentImage(t, h, send.LocalMessageID, "")
	assertShowsPhoneAttachment(t, h, "95001")
	if got := h.countV2Messages(t); got != 2 {
		t.Fatalf("messages after repair = %d (%v), want the sent image and the phone's voice note", got, h.remoteIDs(t))
	}
}

// mediaEchoScenario interleaves texts and images sent from OpenMessage
// (images with or without a caption) with texts and images sent from the
// phone, at least 2 s apart, as echoScenario does for texts. A send's echo is
// received 0.2-0.8 s after its confirm, or (outran) that long before it with
// a DELIVERED re-delivery after; a caption's echo follows its image's by
// 30-230 ms. An outran captioned image's echo leads its confirm by at least
// its caption's gap plus 50 ms, so the caption's echo also comes before the
// confirm. Captions and texts share their words, so a caption must be told
// from a text by timing alone. A sent caption may be typed with whitespace
// around it, which its echo lacks.
type mediaEchoScenario struct {
	events []mediaEchoEvent
}

type mediaEchoEvent struct {
	fromApp bool
	image   bool
	outran  bool
	body    string // a text's body or an image's caption, as it echoes
	typed   string // a sent image's caption as typed
	at      time.Duration
	lag     time.Duration
	gap     time.Duration // caption echo after the image's
}

func (mediaEchoScenario) Generate(r *rand.Rand, _ int) reflect.Value {
	n := 1 + r.Intn(6)
	var scenario mediaEchoScenario
	at := time.Duration(0)
	words := []string{"ok", "on my way"}
	pads := []string{"", " ", "\n "}
	for i := 0; i < n; i++ {
		at += time.Duration(2+r.Intn(40)) * time.Second
		event := mediaEchoEvent{
			fromApp: r.Intn(3) != 0,
			image:   r.Intn(2) == 0,
			outran:  r.Intn(4) == 0,
			body:    words[r.Intn(2)],
			at:      at,
			lag:     time.Duration(200+r.Intn(600)) * time.Millisecond,
			gap:     time.Duration(30+r.Intn(200)) * time.Millisecond,
		}
		if event.image && (!event.fromApp || r.Intn(2) == 0) {
			event.body = "" // phone images, and half the sent ones, have no caption
		}
		if event.image && event.body != "" {
			event.typed = pads[r.Intn(len(pads))] + event.body + pads[r.Intn(len(pads))]
		}
		scenario.events = append(scenario.events, event)
	}
	return reflect.ValueOf(scenario)
}

func mediaEchoRemoteID(event int, caption bool) string {
	if caption {
		return fmt.Sprintf("94%03d", event)
	}
	return fmt.Sprintf("93%03d", event)
}

// runMediaEchoScenario plays the scenario through the live correlation, or
// through a pre-fix build (no content correlation, sent images without their
// attachment) followed by the startup repair, and returns the harness and
// each send.
func runMediaEchoScenario(t *testing.T, scenario mediaEchoScenario, viaRepair bool) (*googleEchoHarness, map[int]messaging.Submission) {
	t.Helper()
	var h *googleEchoHarness
	if viaRepair {
		h = newGoogleEchoHarnessWithObserver(t, nil, preFixObserver)
	} else {
		h = newGoogleEchoHarness(t, nil)
	}
	echoes := func(i int, event mediaEchoEvent, status gmproto.MessageStatusType, arrivedAt time.Time) {
		if !event.image {
			h.echo(t, mediaEchoRemoteID(i, false), event.body, status, arrivedAt)
			return
		}
		h.imageEcho(t, mediaEchoRemoteID(i, false), status, arrivedAt)
		if event.body != "" {
			h.echo(t, mediaEchoRemoteID(i, true), event.body, status, arrivedAt.Add(event.gap))
		}
	}
	enqueue := func(i int, event mediaEchoEvent) messaging.Submission {
		key := fmt.Sprintf("send-%d", i)
		if event.image {
			return h.enqueueImage(t, key, event.typed)
		}
		submission, _ := h.enqueue(t, key, event.body)
		return submission
	}
	sends := map[int]messaging.Submission{}
	for i, event := range scenario.events {
		at := googleEchoNow.Add(event.at)
		switch {
		case !event.fromApp:
			echoes(i, event, complete, at)
		case event.outran:
			// The echo leads the confirm by lag, as in echoScenario. The
			// repair measures echoes from the confirm and prefers a lag near
			// +0.5 s, so it picks a matching phone message 2 s after the
			// confirm over an echo more than 1 s early, and the scenario puts
			// two messages as little as 2 s apart.
			lead := event.lag
			if event.image && event.body != "" {
				lead = max(lead, event.gap+50*time.Millisecond)
			}
			h.clock.Set(at.Add(-lead - 100*time.Millisecond))
			sends[i] = enqueue(i, event)
			echoes(i, event, complete, at.Add(-lead))
			h.clock.Set(at)
			h.confirm(t, sends[i].OutboxID)
			echoes(i, event, delivered, at.Add(event.lag))
		default:
			h.clock.Set(at)
			sends[i] = enqueue(i, event)
			h.confirm(t, sends[i].OutboxID)
			echoes(i, event, complete, at.Add(event.lag))
		}
	}
	if viaRepair {
		h.dropSentAttachments(t)
		if _, err := h.service.RepairUncorrelatedEchoDuplicates(context.Background()); err != nil {
			t.Fatalf("RepairUncorrelatedEchoDuplicates(): %v", err)
		}
	}
	return h, sends
}

// TestUncorrelatedEchoPairsImagesAndCaptionsProperty: for any scenario,
// through the live path and through the pre-fix path plus repair,
//   - every send ends bound to its own echo (an image to its image echo),
//   - every sent image shows the original it sent, and no caption once the
//     caption's echo is in, and
//   - every message is one row: one per text or image, one per caption.
//
// It uses a fixed seed, so quick.Check draws the same inputs on every
// run. To sweep other seeds, set OPENMESSAGE_PROPERTY_SEED and
// OPENMESSAGE_PROPERTY_CASES.
func TestUncorrelatedEchoPairsImagesAndCaptionsProperty(t *testing.T) {
	property := func(scenario mediaEchoScenario) bool {
		for _, viaRepair := range []bool{false, true} {
			h, sends := runMediaEchoScenario(t, scenario, viaRepair)
			ids := h.remoteIDs(t)
			want := len(scenario.events)
			for i, event := range scenario.events {
				if event.image && event.body != "" {
					want++
					caption := h.shown(t, h.messageWithRemoteID(t, mediaEchoRemoteID(i, true)))
					if caption.body != event.body || len(caption.attachments) != 0 {
						t.Logf("viaRepair=%v: caption %d shows %q %v (%+v)", viaRepair, i, caption.body, caption.attachments, scenario.events)
						return false
					}
				}
				send, ok := sends[i]
				if !ok {
					continue
				}
				if got := ids[send.LocalMessageID]; got != mediaEchoRemoteID(i, false) {
					t.Logf("viaRepair=%v: send %d bound to %q, want its own echo %q (%+v)", viaRepair, i, got, mediaEchoRemoteID(i, false), scenario.events)
					return false
				}
				if event.image {
					shown := h.shown(t, send.LocalMessageID)
					if shown.body != "" || len(shown.attachments) != 1 || shown.attachments[0] != "downloaded:"+sentImageHash() {
						t.Logf("viaRepair=%v: sent image %d shows %q %v (%+v)", viaRepair, i, shown.body, shown.attachments, scenario.events)
						return false
					}
				}
			}
			if len(ids) != want {
				t.Logf("viaRepair=%v: rows = %d, want %d (%v; %+v)", viaRepair, len(ids), want, ids, scenario.events)
				return false
			}
		}
		return true
	}
	if err := quick.Check(property, repairPropertyConfig(t, 25, 25)); err != nil {
		t.Fatal(err)
	}
}

// Go Race drew this input on 2026-12-10 (PR #329, run 48497166408,
// case #25). The user sent an image from OpenMessage, and its echo came
// before the send's confirm. Two seconds after that confirm, the user sent
// an image from the phone. At the time, the scenario put an outran echo
// lag + 250 ms before the confirm, here 1.027 s. The repair measures both
// echoes from the confirm. The send's own echo, 1.027 s early, sat 1.527 s
// from +0.5 s, and the phone's image, 2 s late, sat 1.5 s from it, so the
// repair bound the send to the phone's image, merged that image away and
// left the send's own echo as a second copy. With a text, the repair bound
// the send to a phone text with the same words.
func TestUncorrelatedEchoOutranSendThenPhoneMessagePairsWithItsOwnEcho(t *testing.T) {
	for _, tc := range []struct {
		name   string
		events []mediaEchoEvent
	}{
		{name: "image", events: []mediaEchoEvent{
			{fromApp: true, image: true, outran: true, at: 3 * time.Second, lag: 777 * time.Millisecond, gap: 207 * time.Millisecond},
			{fromApp: false, image: true, at: 5 * time.Second, lag: 467 * time.Millisecond, gap: 197 * time.Millisecond},
		}},
		{name: "text", events: []mediaEchoEvent{
			{fromApp: true, outran: true, body: "ok", at: 3 * time.Second, lag: 777 * time.Millisecond, gap: 207 * time.Millisecond},
			{fromApp: false, body: "ok", at: 5 * time.Second, lag: 467 * time.Millisecond, gap: 197 * time.Millisecond},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, viaRepair := range []bool{false, true} {
				t.Run(fmt.Sprintf("viaRepair=%v", viaRepair), func(t *testing.T) {
					h, sends := runMediaEchoScenario(t, mediaEchoScenario{events: tc.events}, viaRepair)
					h.assertBound(t, sends[0], mediaEchoRemoteID(0, false))
					if tc.events[0].image {
						assertShowsSentImage(t, h, sends[0].LocalMessageID, "")
						assertShowsPhoneAttachment(t, h, mediaEchoRemoteID(1, false))
					}
					if got := h.countV2Messages(t); got != 2 {
						t.Fatalf("messages = %d (%v), want the send and the phone's message", got, h.remoteIDs(t))
					}
				})
			}
		})
	}
}

func (h *googleEchoHarness) taggedImageEcho(t *testing.T, remoteID, tmpID string, status gmproto.MessageStatusType, arrivedAt time.Time) {
	t.Helper()
	if arrivedAt.Before(h.clock.Now()) {
		t.Fatalf("echo arrives at %v, before the clock's %v", arrivedAt, h.clock.Now())
	}
	h.clock.Set(arrivedAt)
	message := untaggedImageEcho(remoteID, status, arrivedAt.Add(phoneClockOffset))
	message.TmpID = tmpID
	h.appendMessage(t, message)
	h.waitDrained(t)
	if errs := h.counters.Snapshot(googleEchoAccountID).EchoErrors; errs != 0 {
		t.Fatalf("echo reconcile failed %d times", errs)
	}
}

func (h *googleEchoHarness) replayImageEchoWithoutStatus(t *testing.T, remoteID string, arrivedAt time.Time) {
	t.Helper()
	if arrivedAt.Before(h.clock.Now()) {
		t.Fatalf("echo arrives at %v, before the clock's %v", arrivedAt, h.clock.Now())
	}
	h.clock.Set(arrivedAt)
	message := untaggedImageEcho(remoteID, gmproto.MessageStatusType_STATUS_UNKNOWN, arrivedAt.Add(phoneClockOffset))
	message.MessageStatus = nil
	message.TmpID = ""
	h.appendMessage(t, message)
	h.waitDrained(t)
	if errs := h.counters.Snapshot(googleEchoAccountID).EchoErrors; errs != 0 {
		t.Fatalf("echo reconcile failed %d times", errs)
	}
}

// A failed Google media echo (OUTGOING_FAILED_GENERIC) stored while a send is
// dispatching must keep its failed status on the v2 row—even if replayed without
// MessageStatus or TmpID—and never be paired by deferred media pairing
// (PairStoredMediaEchoes), live uncorrelated matching, or startup repair
// (RepairUncorrelatedEchoDuplicates).
func TestGoogleFailedMediaEchoExcludedFromContentPairingAndRepair(t *testing.T) {
	const failedStatus = gmproto.MessageStatusType_OUTGOING_FAILED_GENERIC
	for _, tagged := range []bool{true, false} {
		t.Run(fmt.Sprintf("tagged=%v", tagged), func(t *testing.T) {
			h := newGoogleEchoHarness(t, nil)
			h.sender.mediaErr = bridge.OpError{
				Class:     bridge.FailureTransient,
				Operation: "send_media",
				Dispatch:  bridge.DispatchUncertain,
				Cause:     errors.New("transport call timed out"),
			}
			send, finish := h.dispatchImageHeldAfterImage(t, "failed-echo-guard", "")
			tmpID := ""
			if tagged {
				tmpID = h.transportRequestID(t, send.OutboxID)
			}
			h.taggedImageEcho(t, "98001-failed", tmpID, failedStatus, googleEchoNow.Add(1400*time.Millisecond))
			// Replay without MessageStatus or TmpID before deferred pairing.
			h.replayImageEchoWithoutStatus(t, "98001-failed", googleEchoNow.Add(1600*time.Millisecond))
			if got := h.countV2Messages(t); got != 2 {
				t.Fatalf("messages while dispatching = %d (%v), want send + stored failed echo", got, h.remoteIDs(t))
			}

			// Finalizing with an uncertain error triggers PairStoredMediaEchoes.
			// It must NOT confirm the uncertain send with the stored failed echo.
			finish(googleEchoNow.Add(2 * time.Second))
			delivery := h.delivery(t, send.OutboxID)
			if delivery.State != messaging.OutboxUncertain || delivery.RemoteMessageID != "" {
				t.Fatalf("delivery after failed echo + PairStoredMediaEchoes = %+v, want uncertain with empty RemoteMessageID", delivery)
			}
			if got := h.remoteIDs(t)[send.LocalMessageID]; got != h.transportRequestID(t, send.OutboxID) {
				t.Fatalf("local message remote_message_id = %q, want original request ID (rows=%v)", got, h.remoteIDs(t))
			}

			// Stored failed echo carries LegacySendStatus.
			storedFailed, err := h.messages.GetMessageByRemote(context.Background(), googleEchoAccountID, googleEchoConversationID, "98001-failed")
			if err != nil {
				t.Fatalf("GetMessageByRemote(failed echo): %v", err)
			}
			if storedFailed.LegacySendStatus == nil || *storedFailed.LegacySendStatus != "OUTGOING_FAILED_GENERIC" {
				t.Fatalf("stored failed echo LegacySendStatus = %v, want OUTGOING_FAILED_GENERIC", storedFailed.LegacySendStatus)
			}

			// Live uncorrelated matching on a phone-sent image must not pair send
			// with 98001-failed, and startup repair must leave 98001-failed alone.
			h.imageEcho(t, "98002-phone", complete, googleEchoNow.Add(30*time.Second))
			if delivery := h.delivery(t, send.OutboxID); delivery.State != messaging.OutboxUncertain || delivery.RemoteMessageID != "" {
				t.Fatalf("delivery after live unrelated echo = %+v, want still uncertain and unbound", delivery)
			}
			report, err := h.service.RepairUncorrelatedEchoDuplicates(context.Background())
			if err != nil || report.Merged != 0 || report.Failed != 0 {
				t.Fatalf("RepairUncorrelatedEchoDuplicates() = %+v, %v; want Merged=0 Failed=0", report, err)
			}
			if delivery := h.delivery(t, send.OutboxID); delivery.State != messaging.OutboxUncertain || delivery.RemoteMessageID != "" {
				t.Fatalf("delivery after startup repair = %+v, want still uncertain and unbound", delivery)
			}
		})
	}
}

// When uncertain media send A is resent via SendAgain as B, and A's failed
// echo arrives while B dispatches—even if followed by a statusless replay
// without TmpID—PairStoredMediaEchoes must never bind B to A's failed echo ID;
// B must wait for and bind to its own real echo.
func TestGoogleFailedEchoNotBoundToSendAgainSuccessor(t *testing.T) {
	const failedStatus = gmproto.MessageStatusType_OUTGOING_FAILED_GENERIC
	for _, tagged := range []bool{true, false} {
		t.Run(fmt.Sprintf("tagged=%v", tagged), func(t *testing.T) {
			h := newGoogleEchoHarness(t, nil)
			h.sender.mediaErr = bridge.OpError{
				Class:     bridge.FailureTransient,
				Operation: "send_media",
				Dispatch:  bridge.DispatchUncertain,
				Cause:     errors.New("transport call timed out"),
			}
			sendA := h.enqueueImage(t, "send-a", "")
			h.clock.Set(googleEchoNow.Add(time.Second))
			if processed, err := h.service.DispatchDue(context.Background(), 1); err != nil || processed != 1 {
				t.Fatalf("DispatchDue(A) = %d, %v; want 1, nil", processed, err)
			}
			if delivery := h.delivery(t, sendA.OutboxID); delivery.State != messaging.OutboxUncertain {
				t.Fatalf("delivery A = %+v, want uncertain", delivery)
			}

			// User resends A as B.
			h.sender.mediaErr = nil
			sendB, err := h.service.SendAgain(context.Background(), sendA.OutboxID, "send-b-again")
			if err != nil {
				t.Fatalf("SendAgain(A): %v", err)
			}

			sent, release := make(chan struct{}, 1), make(chan struct{})
			h.sender.mediaSent, h.sender.releaseMedia = sent, release
			h.clock.Set(googleEchoNow.Add(2 * time.Second))
			dispatchedB := make(chan error, 1)
			go func() {
				processed, derr := h.service.DispatchDue(context.Background(), 1)
				if derr == nil && processed != 1 {
					derr = fmt.Errorf("dispatched %d sends, want 1", processed)
				}
				dispatchedB <- derr
			}()
			released := false
			drained := false
			t.Cleanup(func() {
				if !released {
					close(release)
				}
				if !drained {
					<-dispatchedB
				}
			})
			select {
			case <-sent:
			case derr := <-dispatchedB:
				drained = true
				t.Fatalf("DispatchDue(B) = %v before image went out", derr)
			case <-time.After(5 * time.Second):
				t.Fatal("B image was not sent")
			}

			// While B dispatches, A's failed echo arrives, followed by a statusless replay.
			tmpA := ""
			if tagged {
				tmpA = h.transportRequestID(t, sendA.OutboxID)
			}
			h.taggedImageEcho(t, "99001-failed-a", tmpA, failedStatus, googleEchoNow.Add(2200*time.Millisecond))
			h.replayImageEchoWithoutStatus(t, "99001-failed-a", googleEchoNow.Add(2350*time.Millisecond))

			// Finish B dispatch (runs PairStoredMediaEchoes for B).
			h.clock.Set(googleEchoNow.Add(2500 * time.Millisecond))
			released = true
			close(release)
			drained = true
			if derr := <-dispatchedB; derr != nil {
				t.Fatalf("DispatchDue(B): %v", derr)
			}
			h.sender.mediaSent, h.sender.releaseMedia = nil, nil

			// B must NOT be bound to A's failed echo, and A's failed echo keeps its status.
			reqB := h.transportRequestID(t, sendB.OutboxID)
			if got := h.remoteIDs(t)[sendB.LocalMessageID]; got != reqB {
				t.Fatalf("B local remote_message_id = %q, want %q (must not bind failed echo 99001-failed-a)", got, reqB)
			}
			if deliveryB := h.delivery(t, sendB.OutboxID); deliveryB.RemoteMessageID != reqB {
				t.Fatalf("delivery B RemoteMessageID = %q, want %q", deliveryB.RemoteMessageID, reqB)
			}
			storedFailed, err := h.messages.GetMessageByRemote(context.Background(), googleEchoAccountID, googleEchoConversationID, "99001-failed-a")
			if err != nil {
				t.Fatalf("GetMessageByRemote(99001-failed-a): %v", err)
			}
			if storedFailed.LegacySendStatus == nil || *storedFailed.LegacySendStatus != "OUTGOING_FAILED_GENERIC" {
				t.Fatalf("99001-failed-a LegacySendStatus = %v, want OUTGOING_FAILED_GENERIC", storedFailed.LegacySendStatus)
			}

			// Now B's real echo arrives; B pairs with it cleanly.
			h.imageEcho(t, "99002-real-b", complete, googleEchoNow.Add(2900*time.Millisecond))
			h.assertBound(t, sendB, "99002-real-b")
			if report, err := h.service.RepairUncorrelatedEchoDuplicates(context.Background()); err != nil || report.Merged != 0 || report.Failed != 0 {
				t.Fatalf("RepairUncorrelatedEchoDuplicates() = %+v, %v; want Merged=0 Failed=0", report, err)
			}
		})
	}
}

// P2 #1: When image A's first echo fails (tagged or untagged), a photo P sent
// from the phone 2 s later must NOT be paired with A or lost in live,
// deferred, or repair pairing.
func TestGoogleFailedMediaEchoDoesNotStealPhonePhotoAtTwoSeconds(t *testing.T) {
	const failedStatus = gmproto.MessageStatusType_OUTGOING_FAILED_GENERIC
	for _, tagged := range []bool{true, false} {
		t.Run(fmt.Sprintf("tagged=%v", tagged), func(t *testing.T) {
			h := newGoogleEchoHarness(t, nil)
			h.sender.mediaErr = bridge.OpError{
				Class:     bridge.FailureTransient,
				Operation: "send_media",
				Dispatch:  bridge.DispatchUncertain,
				Cause:     errors.New("transport call timed out"),
			}
			send, finish := h.dispatchImageHeldAfterImage(t, "failed-a-phone-p", "")
			tmpID := ""
			if tagged {
				tmpID = h.transportRequestID(t, send.OutboxID)
			}
			h.taggedImageEcho(t, "98101-failed-a", tmpID, failedStatus, googleEchoNow.Add(1400*time.Millisecond))
			finish(googleEchoNow.Add(2 * time.Second))

			// User sends photo P from the phone 2 s later (within echoMaxLagMS).
			h.imageEcho(t, "98102-phone-p", complete, googleEchoNow.Add(4*time.Second))

			delivery := h.delivery(t, send.OutboxID)
			if delivery.State != messaging.OutboxUncertain || delivery.RemoteMessageID != "" {
				t.Fatalf("send A after phone photo P = %+v, want uncertain and unbound", delivery)
			}
			if _, err := h.messages.GetMessageByRemote(context.Background(), googleEchoAccountID, googleEchoConversationID, "98102-phone-p"); err != nil {
				t.Fatalf("phone photo P lost from v2 store: %v", err)
			}
			if got := h.countV2Messages(t); got != 3 {
				t.Fatalf("messages = %d (%v), want send A + failed A echo + phone photo P", got, h.remoteIDs(t))
			}
			report, err := h.service.RepairUncorrelatedEchoDuplicates(context.Background())
			if err != nil || report.Merged != 0 || report.Failed != 0 {
				t.Fatalf("RepairUncorrelatedEchoDuplicates() = %+v, %v; want Merged=0 Failed=0", report, err)
			}
			if _, err := h.messages.GetMessageByRemote(context.Background(), googleEchoAccountID, googleEchoConversationID, "98102-phone-p"); err != nil {
				t.Fatalf("phone photo P lost after repair: %v", err)
			}
		})
	}
}

// P2 #2: A tagged statusless replay (keeping TmpID, MessageStatus == nil) of
// an already-stored failed echo must NOT confirm or merge the send.
func TestGoogleTaggedStatuslessReplayDoesNotConfirmFailedSend(t *testing.T) {
	const failedStatus = gmproto.MessageStatusType_OUTGOING_FAILED_GENERIC
	h := newGoogleEchoHarness(t, nil)
	h.sender.mediaErr = bridge.OpError{
		Class:     bridge.FailureTransient,
		Operation: "send_media",
		Dispatch:  bridge.DispatchUncertain,
		Cause:     errors.New("transport call timed out"),
	}
	send, finish := h.dispatchImageHeldAfterImage(t, "tagged-statusless-replay", "")
	tmpID := h.transportRequestID(t, send.OutboxID)
	h.taggedImageEcho(t, "98201-failed", tmpID, failedStatus, googleEchoNow.Add(1400*time.Millisecond))
	finish(googleEchoNow.Add(2 * time.Second))

	// Replay keeping TmpID, with MessageStatus == nil.
	h.clock.Set(googleEchoNow.Add(2500 * time.Millisecond))
	replay := untaggedImageEcho("98201-failed", gmproto.MessageStatusType_STATUS_UNKNOWN, googleEchoNow.Add(2500*time.Millisecond).Add(phoneClockOffset))
	replay.MessageStatus = nil
	replay.TmpID = tmpID
	h.appendMessage(t, replay)
	h.waitDrained(t)
	if errs := h.counters.Snapshot(googleEchoAccountID).EchoErrors; errs != 0 {
		t.Fatalf("echo reconcile failed %d times", errs)
	}

	delivery := h.delivery(t, send.OutboxID)
	if delivery.State != messaging.OutboxUncertain || delivery.RemoteMessageID != "" {
		t.Fatalf("delivery after tagged statusless replay = %+v, want uncertain and unbound", delivery)
	}
	storedFailed, err := h.messages.GetMessageByRemote(context.Background(), googleEchoAccountID, googleEchoConversationID, "98201-failed")
	if err != nil {
		t.Fatalf("GetMessageByRemote(98201-failed): %v", err)
	}
	if storedFailed.LegacySendStatus == nil || *storedFailed.LegacySendStatus != "OUTGOING_FAILED_GENERIC" {
		t.Fatalf("98201-failed LegacySendStatus = %v, want OUTGOING_FAILED_GENERIC", storedFailed.LegacySendStatus)
	}
	if got := h.countV2Messages(t); got != 2 {
		t.Fatalf("messages = %d (%v), want send + failed echo", got, h.remoteIDs(t))
	}
}

// P2 #3: Senderless, statusless replay (decoded as incoming) followed by a
// self-marked, statusless replay must keep the failed status and direction, and
// never let SendAgain successor B bind to A's echo.
func TestGoogleSenderlessAndSelfMarkedStatuslessReplaysPreserveFailure(t *testing.T) {
	const failedStatus = gmproto.MessageStatusType_OUTGOING_FAILED_GENERIC
	h := newGoogleEchoHarness(t, nil)
	h.sender.mediaErr = bridge.OpError{
		Class:     bridge.FailureTransient,
		Operation: "send_media",
		Dispatch:  bridge.DispatchUncertain,
		Cause:     errors.New("transport call timed out"),
	}
	sendA := h.enqueueImage(t, "senderless-replay-a", "")
	h.clock.Set(googleEchoNow.Add(time.Second))
	if processed, err := h.service.DispatchDue(context.Background(), 1); err != nil || processed != 1 {
		t.Fatalf("DispatchDue(A) = %d, %v; want 1, nil", processed, err)
	}
	h.taggedImageEcho(t, "98301-failed-a", "", failedStatus, googleEchoNow.Add(1400*time.Millisecond))

	// Replay 1: senderless and statusless (decoded as incoming by GoogleDecoder).
	h.clock.Set(googleEchoNow.Add(1600 * time.Millisecond))
	senderless := untaggedImageEcho("98301-failed-a", gmproto.MessageStatusType_STATUS_UNKNOWN, googleEchoNow.Add(1600*time.Millisecond).Add(phoneClockOffset))
	senderless.SenderParticipant = nil
	senderless.MessageStatus = nil
	senderless.TmpID = ""
	h.appendMessage(t, senderless)
	h.waitDrained(t)

	storedAfter1, err := h.messages.GetMessageByRemote(context.Background(), googleEchoAccountID, googleEchoConversationID, "98301-failed-a")
	if err != nil {
		t.Fatalf("GetMessageByRemote after senderless replay: %v", err)
	}
	if storedAfter1.Direction != sqlite.MessageDirectionOutgoing || storedAfter1.LegacySendStatus == nil || *storedAfter1.LegacySendStatus != "OUTGOING_FAILED_GENERIC" {
		t.Fatalf("after senderless replay = direction %q status %v, want outgoing / OUTGOING_FAILED_GENERIC", storedAfter1.Direction, storedAfter1.LegacySendStatus)
	}

	// Replay 2: self-marked and statusless.
	h.replayImageEchoWithoutStatus(t, "98301-failed-a", googleEchoNow.Add(1800*time.Millisecond))
	storedAfter2, err := h.messages.GetMessageByRemote(context.Background(), googleEchoAccountID, googleEchoConversationID, "98301-failed-a")
	if err != nil {
		t.Fatalf("GetMessageByRemote after self-marked replay: %v", err)
	}
	if storedAfter2.Direction != sqlite.MessageDirectionOutgoing || storedAfter2.LegacySendStatus == nil || *storedAfter2.LegacySendStatus != "OUTGOING_FAILED_GENERIC" {
		t.Fatalf("after self-marked replay = direction %q status %v, want outgoing / OUTGOING_FAILED_GENERIC", storedAfter2.Direction, storedAfter2.LegacySendStatus)
	}

	// SendAgain successor B must not bind to 98301-failed-a.
	h.sender.mediaErr = nil
	sendB, err := h.service.SendAgain(context.Background(), sendA.OutboxID, "senderless-replay-b")
	if err != nil {
		t.Fatalf("SendAgain(A): %v", err)
	}
	h.clock.Set(googleEchoNow.Add(2200 * time.Millisecond))
	if processed, err := h.service.DispatchDue(context.Background(), 1); err != nil || processed != 1 {
		t.Fatalf("DispatchDue(B) = %d, %v; want 1, nil", processed, err)
	}
	reqB := h.transportRequestID(t, sendB.OutboxID)
	if got := h.remoteIDs(t)[sendB.LocalMessageID]; got != reqB {
		t.Fatalf("B remote_message_id = %q, want %q (must not bind 98301-failed-a)", got, reqB)
	}
	h.imageEcho(t, "98302-real-b", complete, googleEchoNow.Add(2600*time.Millisecond))
	h.assertBound(t, sendB, "98302-real-b")
}

// P2 #4: When the phone retries a failed image and sends an untagged
// OUTGOING_COMPLETE for the same remote ID (even long after echoMaxLagMS), the
// matcher pairs on the new explicit status using the original receipt time.
func TestGoogleUntaggedCompleteAfterFailedEchoPairsWithOriginalReceiptTime(t *testing.T) {
	const failedStatus = gmproto.MessageStatusType_OUTGOING_FAILED_GENERIC
	h := newGoogleEchoHarness(t, nil)
	h.sender.mediaErr = bridge.OpError{
		Class:     bridge.FailureTransient,
		Operation: "send_media",
		Dispatch:  bridge.DispatchUncertain,
		Cause:     errors.New("transport call timed out"),
	}
	send, finish := h.dispatchImageHeldAfterImage(t, "retry-complete", "")
	h.taggedImageEcho(t, "98401-retried", "", failedStatus, googleEchoNow.Add(1400*time.Millisecond))
	finish(googleEchoNow.Add(2 * time.Second))

	// A phone photo arrives 2 s later; must not pair with send.
	h.imageEcho(t, "98402-phone", complete, googleEchoNow.Add(4*time.Second))
	if delivery := h.delivery(t, send.OutboxID); delivery.State != messaging.OutboxUncertain || delivery.RemoteMessageID != "" {
		t.Fatalf("delivery after unrelated phone photo = %+v, want uncertain", delivery)
	}

	// Phone retries 98401-retried 90 s later (> echoMaxLagMS) and emits untagged OUTGOING_COMPLETE.
	// Original receipt time (1400 ms) pairs cleanly with send.
	h.imageEcho(t, "98401-retried", complete, googleEchoNow.Add(92*time.Second))
	h.assertBound(t, send, "98401-retried")
	if delivery := h.delivery(t, send.OutboxID); delivery.State != messaging.OutboxConfirmed || delivery.RemoteMessageID != "98401-retried" {
		t.Fatalf("delivery after explicit OUTGOING_COMPLETE retry = %+v, want confirmed 98401-retried", delivery)
	}
	stored, err := h.messages.GetMessageByRemote(context.Background(), googleEchoAccountID, googleEchoConversationID, "98401-retried")
	if err != nil {
		t.Fatalf("GetMessageByRemote(98401-retried): %v", err)
	}
	if stored.LegacySendStatus != nil {
		t.Fatalf("98401-retried LegacySendStatus = %v, want nil after OUTGOING_COMPLETE", stored.LegacySendStatus)
	}
	if got := h.countV2Messages(t); got != 2 {
		t.Fatalf("messages = %d (%v), want send + phone photo", got, h.remoteIDs(t))
	}
}
