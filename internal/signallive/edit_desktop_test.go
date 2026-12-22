package signallive

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/maxghenis/openmessage/internal/db"
)

// receiveOrImport receives a step, or for the kind "desktop" stores my message
// the way ImportFromDB in internal/importer does: under its own ID, unless the
// phone's copy is stored, and never marked as edited.
func receiveOrImport(t *testing.T, b *Bridge, step chainStep) {
	t.Helper()
	if step.kind != "desktop" {
		step.receive(b)
		return
	}
	const chat = "signal:" + chainTaylor
	sentMS := chainStart + step.at
	m := &db.Message{
		MessageID: localOutgoingMessageID(chat, sentMS, ""), ConversationID: chat, SenderName: "Me", SenderNumber: chainMe,
		Body: step.body, TimestampMS: sentMS, Status: "sent", IsFromMe: true, SourcePlatform: "signal",
	}
	stored, err := b.store.GetMessageByID(m.MessageID)
	if err != nil {
		t.Fatal(err)
	}
	if stored == nil {
		phoneID := fmt.Sprintf("signal:%d", sentMS)
		if stored, err = b.store.GetMessageByID(phoneID); err != nil {
			t.Fatal(err)
		}
		if stored != nil {
			m.MessageID = phoneID
		}
	}
	if stored == nil {
		dropped, err := b.store.SignalDuplicateWouldBeDropped(m)
		if err != nil {
			t.Fatal(err)
		}
		if dropped {
			return
		}
	}
	m.SourceID = strings.TrimPrefix(m.MessageID, "signal:")
	if err := b.store.UpsertArchivedMessage(m); err != nil {
		t.Fatal(err)
	}
}

// The phone's copy of my message has its first text. If an edit has changed the
// imported message, that copy is still the same message, not a second one that
// a repeated edit could then change.
func TestSignalPhoneCopyOfAnEditedImport(t *testing.T) {
	const s = int64(1000)
	imported := chainStep{body: "today", kind: "desktop"}
	phone := chainStep{body: "today", mine: true}
	first := chainStep{at: 20 * s, body: "tomorrow", kind: "edit", mine: true}
	second := chainStep{at: 30 * s, target: 20 * s, body: "no", kind: "edit", mine: true}
	for _, tc := range []struct {
		name  string
		steps []chainStep
	}{
		{"the edits came before the import", []chainStep{first, second, imported, phone, first}},
		{"the edits came after the import", []chainStep{imported, first, second, phone, first}},
		{"the phone's copy came between the edits", []chainStep{imported, first, phone, second, first}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			b := openChainBridge(t, dir)
			// Another message with the same text, seconds later.
			chainStep{at: 5 * s, body: "today", mine: true}.receive(b)
			for _, step := range tc.steps {
				receiveOrImport(t, b, step)
			}
			want := []string{"no (edited)", "today"}
			if got := chainThread(t, b); !slices.Equal(got, want) {
				t.Errorf("thread = %q, want %q", got, want)
			}
			if err := b.store.Close(); err != nil {
				t.Fatal(err)
			}
			b = openChainBridge(t, dir)
			if got := chainThread(t, b); !slices.Equal(got, want) {
				t.Errorf("thread after a restart = %q, want %q", got, want)
			}
			// The latest edit's time is kept too, so the next edit finds it.
			chainStep{at: 40 * s, target: 30 * s, body: "later", kind: "edit", mine: true}.receive(b)
			if got, want := chainThread(t, b), []string{"later (edited)", "today"}; !slices.Equal(got, want) {
				t.Errorf("thread after another edit = %q, want %q", got, want)
			}
		})
	}
}

// The import, the phone's copy and the edits of my message can come in any
// order and more than once, with restarts between them. After a restart the
// thread has the message once, with its latest text, and the other message with
// the same first text as it was.
func TestSignalImportedMessageEndsWithItsLatestEditInAnyOrder(t *testing.T) {
	const s = int64(1000)
	otherImported := chainStep{at: 5 * s, body: "today", kind: "desktop"}
	otherPhone := chainStep{at: 5 * s, body: "today", mine: true}
	for _, tc := range []struct {
		name          string
		desktop       string // the text that Desktop has when it's imported
		before, after chainStep
	}{
		{"imported with its first text", "today", otherPhone, otherImported},
		{"imported with its latest text", "no", otherPhone, otherImported},
		{"imported after the other message", "today", otherImported, otherPhone},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			b := openChainBridge(t, dir)
			restart := func() {
				t.Helper()
				if err := b.store.Close(); err != nil {
					t.Fatal(err)
				}
				b = openChainBridge(t, dir)
			}
			check := func(steps []chainStep, restarts bool) {
				t.Helper()
				for _, step := range slices.Concat([]chainStep{tc.before}, steps, []chainStep{tc.after}) {
					receiveOrImport(t, b, step)
					if restarts {
						restart()
					}
				}
				restart()
				if got, want := chainThread(t, b), []string{"no (edited)", "today"}; !slices.Equal(got, want) {
					t.Fatalf("after %+v, restarts %v: thread = %q, want %q", steps, restarts, got, want)
				}
				// The latest edit's time is kept too, so the next edit finds it.
				chainStep{at: 40 * s, target: 30 * s, body: "later", kind: "edit", mine: true}.receive(b)
				if got, want := chainThread(t, b), []string{"later (edited)", "today"}; !slices.Equal(got, want) {
					t.Fatalf("after %+v and another edit, restarts %v: thread = %q, want %q", steps, restarts, got, want)
				}
				messages, err := b.store.GetMessagesByConversation("signal:"+chainTaylor, 20)
				if err != nil {
					t.Fatal(err)
				}
				for _, m := range messages {
					if err := b.store.DeleteMessageByID(m.MessageID); err != nil {
						t.Fatal(err)
					}
				}
			}
			steps := []chainStep{
				{body: tc.desktop, kind: "desktop"},
				{body: "today", mine: true},
				{at: 20 * s, body: "tomorrow", kind: "edit", mine: true},
				{at: 30 * s, target: 20 * s, body: "no", kind: "edit", mine: true},
			}
			for _, order := range chainOrders(steps) {
				for _, repeated := range order {
					check(append(slices.Clone(order), repeated), false)
				}
				twice := slices.Concat(order, order)
				check(twice, false)
				check(twice, true)
			}
		})
	}
}

// A later edit on the phone can arrive before OpenMessage has stored the edit
// it names. The page reads the thread when it's told to, so it must find the
// later text by then, and the edit returns that text too.
func TestSignalEditFromOpenMessageTellsThePageOnceTheTextIsFinal(t *testing.T) {
	const m = int64(60_000)
	original := now
	t.Cleanup(func() { now = original })
	now = func() time.Time { return time.UnixMilli(chainStart + 5*m) }
	for _, tc := range []struct {
		name    string
		waiting []chainStep
		want    string
	}{
		{"no other edit", nil, "B"},
		{"a later edit waiting", []chainStep{{at: 2 * m, target: m, body: "C", kind: "edit", mine: true}}, "C"},
		{"two later edits waiting", []chainStep{
			{at: 3 * m, target: 2 * m, body: "D", kind: "edit", mine: true},
			{at: 2 * m, target: m, body: "C", kind: "edit", mine: true},
		}, "D"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := openChainBridge(t, t.TempDir())
			b.account, b.connected = chainMe, true
			chainStep{body: "A", mine: true}.receive(b)
			for _, step := range tc.waiting {
				step.receive(b)
			}
			installDaemonCallForTest(b, func(context.Context, string, map[string]any) (json.RawMessage, error) {
				return json.RawMessage(fmt.Sprintf(`{"timestamp":%d,"results":[{"recipientAddress":{"number":%q},"type":"SUCCESS"}]}`, chainStart+m, chainTaylor)), nil
			})
			var reads []string
			b.callbacks.OnMessagesChange = func(conversationID string) {
				reads = append(reads, fmt.Sprintf("messages of %s: %q", conversationID, chainThread(t, b)))
			}
			b.callbacks.OnConversationsChange = func() {
				reads = append(reads, fmt.Sprintf("chats: %q", chainThread(t, b)))
			}
			edited, err := b.EditMessage("signal:"+chainTaylor, fmt.Sprintf("signal:%d", chainStart), "B")
			if err != nil {
				t.Fatal(err)
			}
			if edited.Body != tc.want || !edited.Edited {
				t.Errorf("the edit returned %q, edited %v; want %q", edited.Body, edited.Edited, tc.want)
			}
			thread := []string{tc.want + " (edited)"}
			want := []string{fmt.Sprintf("messages of signal:%s: %q", chainTaylor, thread), fmt.Sprintf("chats: %q", thread)}
			if !slices.Equal(reads, want) {
				t.Errorf("the page read\n%s\nwant\n%s", strings.Join(reads, "\n"), strings.Join(want, "\n"))
			}
		})
	}
}
