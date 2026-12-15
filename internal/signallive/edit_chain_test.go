package signallive

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/maxghenis/openmessage/internal/db"
)

// Each edit of a message names the time of the edit before it, and a reaction
// to an edited message names the time of its latest edit.
const (
	chainMe     = "+15551230000"
	chainTaylor = "+15551234567"
	chainStart  = int64(1700000000000)
)

type chainStep struct {
	at       int64 // milliseconds after the first message
	target   int64 // what an edit or a reaction points at, in the same unit
	body     string
	kind     string // "", "edit" or "react"
	mine     bool   // my message, or for a reaction, to my message
	noAuthor bool   // a reaction that doesn't say whose message it is
	remove   bool   // a reaction taken back
}

func (s chainStep) line() string {
	data := map[string]any{"timestamp": chainStart + s.at, "message": s.body}
	if s.kind == "react" {
		reaction := map[string]any{"emoji": s.body, "targetAuthor": chainTaylor, "targetSentTimestamp": chainStart + s.target}
		if s.mine {
			reaction["targetAuthor"] = chainMe
		}
		if s.noAuthor {
			delete(reaction, "targetAuthor")
		}
		if s.remove {
			reaction["isRemove"] = true
		}
		data = map[string]any{"timestamp": chainStart + s.at, "reaction": reaction}
	}
	edit := map[string]any{"targetSentTimestamp": chainStart + s.target, "dataMessage": data}
	env := map[string]any{"source": chainTaylor, "sourceName": "Taylor", "timestamp": chainStart + s.at}
	switch {
	case s.mine && s.kind != "react":
		sent := map[string]any{"destination": chainTaylor, "timestamp": chainStart + s.at, "message": s.body}
		if s.kind == "edit" {
			sent = map[string]any{"destination": chainTaylor, "editMessage": edit}
		}
		env["source"], env["sourceName"] = chainMe, "Me"
		env["syncMessage"] = map[string]any{"sentMessage": sent}
	case s.kind == "edit":
		env["editMessage"] = edit
	default:
		env["dataMessage"] = data
	}
	line, _ := json.Marshal(map[string]any{"account": chainMe, "envelope": env})
	return string(line)
}

// receive handles one line. A line that can't be applied waits in the recovery
// queue, and the bridge retries it.
func (s chainStep) receive(b *Bridge) {
	_ = b.handleReceiveOutput(chainMe, []byte(s.line()+"\n"))
	b.replayReceiveRecoveryQueue(chainMe)
}

func openChainBridge(t *testing.T, dir string) *Bridge {
	t.Helper()
	store, err := db.New(filepath.Join(dir, "messages.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	return &Bridge{store: store, logger: zerolog.Nop(), configDir: dir}
}

func chainThread(t *testing.T, b *Bridge) []string {
	t.Helper()
	messages, err := b.store.GetMessagesByConversation("signal:"+chainTaylor, 20)
	if err != nil {
		t.Fatal(err)
	}
	slices.SortFunc(messages, func(x, y *db.Message) int {
		return cmp.Or(cmp.Compare(x.TimestampMS, y.TimestampMS), cmp.Compare(x.Body, y.Body))
	})
	var thread []string
	for _, m := range messages {
		row := m.Body
		if m.Edited {
			row += " (edited)"
		}
		var reactions []storedReaction
		if strings.TrimSpace(m.Reactions) != "" {
			if err := json.Unmarshal([]byte(m.Reactions), &reactions); err != nil {
				t.Fatal(err)
			}
		}
		for _, r := range reactions {
			row += fmt.Sprintf(" %s%d", r.Emoji, r.Count)
		}
		thread = append(thread, row)
	}
	return thread
}

// runEditChain restarts the app after every step.
func runEditChain(t *testing.T, steps []chainStep) []string {
	t.Helper()
	dir := t.TempDir()
	for _, step := range steps {
		b := openChainBridge(t, dir)
		step.receive(b)
		if err := b.store.Close(); err != nil {
			t.Fatal(err)
		}
	}
	return chainThread(t, openChainBridge(t, dir))
}

func TestSignalEditsAndReactionsReachTheMessageTheyName(t *testing.T) {
	const s, m = int64(1000), int64(60_000)
	for _, mine := range []bool{false, true} {
		who := "theirs"
		if mine {
			who = "mine"
		}
		say := func(at int64, body string) chainStep { return chainStep{at: at, body: body, mine: mine} }
		edit := func(at, target int64, body string) chainStep {
			return chainStep{at: at, target: target, body: body, kind: "edit", mine: mine}
		}
		react := func(at, target int64) chainStep {
			return chainStep{at: at, target: target, body: "👍", kind: "react", mine: mine}
		}
		unreact := func(at, target int64, emoji string) chainStep {
			return chainStep{at: at, target: target, body: emoji, kind: "react", mine: mine, remove: true}
		}
		heart := chainStep{at: 2*m + 30*s, target: m + 18*s, body: "❤️", kind: "react", mine: mine}
		for _, tc := range []struct {
			name  string
			steps []chainStep
			want  []string
		}{
			{"one edit", []chainStep{say(0, "A"), edit(m, 0, "B")}, []string{"B (edited)"}},
			{"a quick second edit", []chainStep{say(0, "A"), edit(5*s, 0, "B"), edit(8*s, 5*s, "C")}, []string{"C (edited)"}},
			{"a second edit a minute later", []chainStep{say(0, "A"), edit(m, 0, "B"), edit(2*m, m, "C")}, []string{"C (edited)"}},
			{"a second edit that names a time near another message", []chainStep{say(0, "A"), edit(m, 0, "B"), say(m+10*s, "X"), edit(2*m, m, "C")}, []string{"C (edited)", "X"}},
			{"a third edit that names the first", []chainStep{say(0, "A"), edit(m, 0, "B"), edit(2*m, m, "C"), edit(3*m, m, "D")}, []string{"D (edited)"}},
			{"the message again between edits", []chainStep{say(0, "A"), edit(m, 0, "B"), say(0, "A"), edit(2*m, m, "C")}, []string{"C (edited)"}},
			{"a reaction", []chainStep{say(0, "A"), react(m, 0)}, []string{"A 👍1"}},
			{"a reaction to an edited message", []chainStep{say(0, "A"), edit(m, 0, "B"), react(2*m, m)}, []string{"B (edited) 👍1"}},
			{"a reaction to an edit near another message", []chainStep{say(0, "A"), edit(m, 0, "B"), say(m+10*s, "X"), react(2*m, m)}, []string{"B (edited) 👍1", "X"}},
			{"a reaction to the text before the last edit", []chainStep{say(0, "A"), edit(m, 0, "B"), edit(2*m, m, "C"), react(3*m, m)}, []string{"C (edited) 👍1"}},
			{"a reaction to a second edit near another message", []chainStep{say(0, "A"), edit(m, 0, "B"), edit(m+10*s, m, "C"), say(m+23*s, "X"), react(2*m, m+10*s)}, []string{"C (edited) 👍1", "X"}},
			{"a reaction to a message sent at the time of an edit", []chainStep{say(0, "A"), edit(m, 0, "B"), say(m, "X"), react(2*m, m)}, []string{"B (edited)", "X 👍1"}},
			{"an edit that arrives after a later one", []chainStep{say(0, "A"), edit(m, 0, "B"), edit(3*m, 0, "D"), edit(2*m, m, "C"), edit(4*m, 2*m, "E")}, []string{"E (edited)"}},
			{"an edit that arrives after a later one, alone", []chainStep{say(0, "A"), edit(m, 0, "B"), edit(3*m, 0, "D"), edit(2*m, m, "C")}, []string{"D (edited)"}},
			{"a late edit of a message that isn't stored", []chainStep{say(10*s, "A"), edit(m, 10*s, "B"), edit(2*m, m, "C"), edit(20*s, 0, "Y")}, []string{"C (edited)"}},
			{"an edit that arrives after a later one, twice", []chainStep{say(0, "A"), edit(m, 0, "B"), edit(3*m, 0, "D"), edit(2*m, m, "C"), edit(2*m, m, "C")}, []string{"D (edited)"}},
			{"a reaction taken back after its edit", []chainStep{say(0, "A"), edit(m, 0, "B"), say(m+5*s, "X"), react(2*m, m), unreact(3*m, m, "👍")}, []string{"B (edited)", "X"}},
			{"a reaction taken back near another reaction", []chainStep{say(0, "A"), edit(m, 0, "B"), edit(m+5*s, m, "C"), say(m+18*s, "X"), heart, unreact(3*m, m+5*s, "👍")}, []string{"C (edited)", "X ❤️1"}},
		} {
			t.Run(who+"/"+tc.name, func(t *testing.T) {
				if got := runEditChain(t, tc.steps); !slices.Equal(got, tc.want) {
					t.Errorf("thread = %q, want %q", got, tc.want)
				}
			})
		}
	}
}

// A reaction that doesn't say whose message it is finds one only by the time it
// was sent, as before edit times were kept. In a group, the time of an edit
// could also be when someone else sent a message.
func TestSignalReactionWithoutAnAuthorIgnoresEditTimes(t *testing.T) {
	const m = int64(60_000)
	got := runEditChain(t, []chainStep{
		{body: "A", mine: true},
		{at: m, body: "B", kind: "edit", mine: true},
		{at: 2 * m, target: m, body: "👍", kind: "react", noAuthor: true},
	})
	if want := []string{"B (edited)"}; !slices.Equal(got, want) {
		t.Errorf("thread = %q, want %q", got, want)
	}
}

// An edit made in OpenMessage is in the chain too: a later edit on the phone
// names it by the time Signal gave it.
func TestSignalEditFromOpenMessageJoinsTheChain(t *testing.T) {
	const m = int64(60_000)
	original := now
	t.Cleanup(func() { now = original })
	now = func() time.Time { return time.UnixMilli(chainStart + 5*m) }
	for _, tc := range []struct {
		name  string
		after []chainStep
		want  []string
	}{
		{"on its own", nil, []string{"B (edited)"}},
		{"then one on the phone", []chainStep{{at: 2 * m, target: m, body: "C", kind: "edit", mine: true}}, []string{"C (edited)"}},
		{"then a reaction to it", []chainStep{{at: 2 * m, target: m, body: "👍", kind: "react", mine: true}}, []string{"B (edited) 👍1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			b := openChainBridge(t, dir)
			b.account, b.connected = chainMe, true
			chainStep{body: "A", mine: true}.receive(b)
			installDaemonCallForTest(b, func(context.Context, string, map[string]any) (json.RawMessage, error) {
				return json.RawMessage(fmt.Sprintf(`{"timestamp":%d,"results":[{"recipientAddress":{"number":%q},"type":"SUCCESS"}]}`, chainStart+m, chainTaylor)), nil
			})
			edited, err := b.EditMessage("signal:"+chainTaylor, fmt.Sprintf("signal:%d", chainStart), "B")
			if err != nil {
				t.Fatal(err)
			}
			if edited.Body != "B" || !edited.Edited {
				t.Errorf("the edit returned %q, edited %v", edited.Body, edited.Edited)
			}
			if err := b.store.Close(); err != nil {
				t.Fatal(err)
			}
			b = openChainBridge(t, dir)
			for _, step := range tc.after {
				step.receive(b)
			}
			if got := chainThread(t, b); !slices.Equal(got, tc.want) {
				t.Errorf("thread = %q, want %q", got, tc.want)
			}
		})
	}
}

// An edit time names only a message by the author the edit or reaction names.
// In a chat, the other person can send at the time of one of my edits.
func TestSignalEditTimesKeepToTheirAuthor(t *testing.T) {
	const m = int64(60_000)
	for _, mine := range []bool{false, true} {
		who := "theirs"
		if mine {
			who = "mine"
		}
		t.Run(who+"/an edit by the other person", func(t *testing.T) {
			got := runEditChain(t, []chainStep{
				{body: "A", mine: mine},
				{at: m, body: "B", kind: "edit", mine: mine},
				{at: 2 * m, target: m, body: "C", kind: "edit", mine: !mine},
			})
			if !slices.Contains(got, "B (edited)") {
				t.Errorf("thread = %q, want the edited message kept as \"B (edited)\"", got)
			}
		})
		t.Run(who+"/an edit by the other person at the send time", func(t *testing.T) {
			got := runEditChain(t, []chainStep{
				{body: "A", mine: mine},
				{at: m, body: "B", kind: "edit", mine: !mine},
			})
			if !slices.Contains(got, "A") {
				t.Errorf("thread = %q, want the message kept as \"A\"", got)
			}
		})
		t.Run(who+"/a reaction to the other person's message", func(t *testing.T) {
			got := runEditChain(t, []chainStep{
				{body: "A", mine: mine},
				{at: m, body: "B", kind: "edit", mine: mine},
				{at: 2 * m, target: m, body: "👍", kind: "react", mine: !mine},
			})
			if want := []string{"B (edited)"}; !slices.Equal(got, want) {
				t.Errorf("thread = %q, want %q", got, want)
			}
		})
	}
}

// A message that an edit only guesses at, because the one it names isn't
// stored, doesn't take the edit's time. Otherwise a later edit or reaction that
// names that time would go to it too.
func TestSignalGuessedEditKeepsNoTime(t *testing.T) {
	const s = int64(1000)
	for _, mine := range []bool{false, true} {
		t.Run(fmt.Sprintf("mine %v", mine), func(t *testing.T) {
			got := runEditChain(t, []chainStep{
				{body: "X", mine: mine},
				{at: 20 * s, target: 10 * s, body: "B", kind: "edit", mine: mine},
				{at: 10 * s, body: "A", mine: mine},
				{at: 30 * s, target: 20 * s, body: "C", kind: "edit", mine: mine},
			})
			if want := []string{"B (edited)", "C (edited)"}; !slices.Equal(got, want) {
				t.Errorf("thread = %q, want %q", got, want)
			}
		})
	}
}

// A reaction can come before the edit it names, and then goes to the nearest
// message. Taking it back after the edit arrives removes it from there.
func TestSignalReactionTakenBackAfterItsEditArrives(t *testing.T) {
	const s, m = int64(1000), int64(60_000)
	got := runEditChain(t, []chainStep{
		{body: "A", mine: true},
		{at: m + 5*s, body: "X", mine: true},
		{at: 2 * m, target: m, body: "👍", kind: "react", mine: true},
		{at: m, body: "B", kind: "edit", mine: true},
		{at: 3 * m, target: m, body: "👍", kind: "react", mine: true, remove: true},
	})
	if want := []string{"B (edited)", "X"}; !slices.Equal(got, want) {
		t.Errorf("thread = %q, want %q", got, want)
	}
}

// Signal has the edit once it answers, so the edit succeeds even if its time
// then can't be stored.
func TestSignalEditFromOpenMessageSucceedsWithoutItsTime(t *testing.T) {
	const m = int64(60_000)
	original := now
	t.Cleanup(func() { now = original })
	now = func() time.Time { return time.UnixMilli(chainStart + 5*m) }
	dir := t.TempDir()
	b := openChainBridge(t, dir)
	b.account, b.connected = chainMe, true
	chainStep{body: "A", mine: true}.receive(b)
	installDaemonCallForTest(b, func(context.Context, string, map[string]any) (json.RawMessage, error) {
		return json.RawMessage(fmt.Sprintf(`{"timestamp":%d,"results":[{"recipientAddress":{"number":%q},"type":"SUCCESS"}]}`, chainStart+m, chainTaylor)), nil
	})
	b.callbacks.OnMessagesChange = func(string) { b.store.Close() }
	if _, err := b.EditMessage("signal:"+chainTaylor, fmt.Sprintf("signal:%d", chainStart), "B"); err != nil {
		t.Fatalf("EditMessage() = %v, want success", err)
	}
	if got, want := chainThread(t, openChainBridge(t, dir)), []string{"B (edited)"}; !slices.Equal(got, want) {
		t.Errorf("thread = %q, want %q", got, want)
	}
}

// A message sent through the outbox is stored when it's confirmed, a little
// after Signal's time for it, under an ID made from that time. Its edits find it
// by that ID, even when another message of mine is nearer the time.
func TestSignalEditOfAMessageStoredOffItsSendTime(t *testing.T) {
	const m = int64(60_000)
	b := openChainBridge(t, t.TempDir())
	for _, row := range []struct {
		id   string
		body string
		at   int64
	}{{fmt.Sprintf("signal:%d", chainStart), "A", chainStart + 3_000}, {fmt.Sprintf("signal:%d", chainStart+1_000), "Y", chainStart + 1_000}} {
		if err := b.store.UpsertMessage(&db.Message{
			MessageID: row.id, ConversationID: "signal:" + chainTaylor, SourcePlatform: "signal",
			SenderNumber: chainMe, IsFromMe: true, Status: "sent", Body: row.body, TimestampMS: row.at,
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, step := range []chainStep{
		{at: m, body: "B", kind: "edit", mine: true},
		{at: 2 * m, target: m, body: "C", kind: "edit", mine: true},
	} {
		step.receive(b)
	}
	if got, want := chainThread(t, b), []string{"Y", "C (edited)"}; !slices.Equal(got, want) {
		t.Errorf("thread = %q, want %q", got, want)
	}
}
