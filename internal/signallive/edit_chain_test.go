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
// to an edited message names the time of its latest edit. Edits find their
// message by those times. Reactions still go where they go on main: to the
// author's message sent at that time, else to the author's nearest message.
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
	quote    map[string]any
}

func (s chainStep) line() string {
	data := map[string]any{"timestamp": chainStart + s.at, "message": s.body, "quote": s.quote}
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
		sent := map[string]any{"destination": chainTaylor, "timestamp": chainStart + s.at, "message": s.body, "quote": s.quote}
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

func TestSignalEditsReachTheMessageTheyName(t *testing.T) {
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
			// A send time comes before an edit time, as on main.
			{"an edit of a message sent at the time of another edit", []chainStep{say(0, "A"), edit(m, 0, "B"), say(m, "X"), edit(2*m, m, "Y")}, []string{"B (edited)", "Y (edited)"}},
			{"a reaction", []chainStep{say(0, "A"), react(m, 0)}, []string{"A 👍1"}},
			// Reactions to edits, as on main: the edited message isn't found, so
			// the reaction goes to the author's message within 15 seconds, if any.
			{"a reaction to an edited message", []chainStep{say(0, "A"), edit(m, 0, "B"), react(2*m, m)}, []string{"B (edited)"}},
			{"a reaction to an edit near another message", []chainStep{say(0, "A"), edit(m, 0, "B"), say(m+10*s, "X"), react(2*m, m)}, []string{"B (edited)", "X 👍1"}},
			{"a reaction to the text before the last edit", []chainStep{say(0, "A"), edit(m, 0, "B"), edit(2*m, m, "C"), react(3*m, m)}, []string{"C (edited)"}},
			{"a reaction to a second edit near another message", []chainStep{say(0, "A"), edit(m, 0, "B"), edit(m+10*s, m, "C"), say(m+23*s, "X"), react(2*m, m+10*s)}, []string{"C (edited)", "X 👍1"}},
			{"a reaction to a message sent at the time of an edit", []chainStep{say(0, "A"), edit(m, 0, "B"), say(m, "X"), react(2*m, m)}, []string{"B (edited)", "X 👍1"}},
			{"an edit that arrives after a later one", []chainStep{say(0, "A"), edit(m, 0, "B"), edit(3*m, 0, "D"), edit(2*m, m, "C"), edit(4*m, 2*m, "E")}, []string{"E (edited)"}},
			{"an edit that arrives after a later one, alone", []chainStep{say(0, "A"), edit(m, 0, "B"), edit(3*m, 0, "D"), edit(2*m, m, "C")}, []string{"D (edited)"}},
			{"a late edit of a message that isn't stored", []chainStep{say(10*s, "A"), edit(m, 10*s, "B"), edit(2*m, m, "C"), edit(20*s, 0, "Y")}, []string{"C (edited)"}},
			{"an edit that arrives after a later one, twice", []chainStep{say(0, "A"), edit(m, 0, "B"), edit(3*m, 0, "D"), edit(2*m, m, "C"), edit(2*m, m, "C")}, []string{"D (edited)"}},
			{"a reaction taken back after its edit", []chainStep{say(0, "A"), edit(m, 0, "B"), say(m+5*s, "X"), react(2*m, m), unreact(3*m, m, "👍")}, []string{"B (edited)", "X"}},
			// The reason reactions don't use edit times: one that arrives before
			// its edit goes to X, and so does its removal after the edit.
			{"a reaction before its edit, taken back after", []chainStep{say(0, "A"), say(55*s, "X"), react(m+5*s, m), edit(m, 0, "B"), unreact(2*m, m, "👍")}, []string{"B (edited)", "X"}},
			// As on main, both reactions go to X, the nearest message to the edit's
			// time, and the removal takes X's away.
			{"a reaction taken back twice beside another", []chainStep{say(0, "A"), edit(20*s, 0, "B"), say(27*s, "X"), react(m, 20*s), react(m+s, 27*s), unreact(2*m, 20*s, "👍"), unreact(2*m, 20*s, "👍")}, []string{"B (edited)", "X"}},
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
		// As on main, a reaction that names the edit's time finds no message.
		{"then a reaction to it", []chainStep{{at: 2 * m, target: m, body: "👍", kind: "react", mine: true}}, []string{"B (edited)"}},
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
		for _, first := range []struct {
			name  string
			steps []chainStep
		}{
			{"a message", []chainStep{{body: "X", mine: mine}}},
			// An edit of a message that isn't stored leaves an edited stand-in.
			{"an edited stand-in", []chainStep{{at: 5 * s, body: "X", kind: "edit", mine: mine}}},
			{"an edited message", []chainStep{{body: "X", mine: mine}, {at: 5 * s, body: "X2", kind: "edit", mine: mine}}},
		} {
			t.Run(fmt.Sprintf("mine %v, guess at %s", mine, first.name), func(t *testing.T) {
				got := runEditChain(t, append(slices.Clone(first.steps),
					chainStep{at: 20 * s, target: 10 * s, body: "B", kind: "edit", mine: mine},
					chainStep{at: 10 * s, body: "A", mine: mine},
					chainStep{at: 30 * s, target: 20 * s, body: "C", kind: "edit", mine: mine},
				))
				if !slices.Contains(got, "C (edited)") || slices.Contains(got, "A") {
					t.Errorf("thread = %q, want C on A", got)
				}
				if want := "B (edited)"; !slices.Contains(got, want) {
					t.Errorf("thread = %q, want the guess %q kept", got, want)
				}
			})
		}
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

// A message sent through the outbox is stored without a sender, at the time
// Signal confirmed it, until Signal's copy of it arrives. A reaction to it
// before then goes to my nearest message, as on main, and so does its removal
// after the copy arrives.
func TestSignalReactionToAnOutboxMessageComesOffWhereItWent(t *testing.T) {
	const s = int64(1000)
	for _, tc := range []struct {
		name     string
		confirmS int64
	}{
		{"outbox farther than X (+6s vs -2s)", 6},
		{"outbox closer than X (+1s vs -2s)", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := openChainBridge(t, t.TempDir())
			chainStep{at: -2 * s, body: "X", mine: true}.receive(b)
			if err := b.store.UpsertMessage(&db.Message{
				MessageID: fmt.Sprintf("signal:%d", chainStart), ConversationID: "signal:" + chainTaylor,
				Body: "A", TimestampMS: chainStart + tc.confirmS*s, IsFromMe: true, Status: "sent",
				SourcePlatform: "signal", SourceID: fmt.Sprint(chainStart),
			}); err != nil {
				t.Fatal(err)
			}
			chainStep{at: 10 * s, body: "👍", kind: "react", mine: true}.receive(b)
			chainStep{body: "A", mine: true}.receive(b)
			chainStep{at: 20 * s, body: "👍", kind: "react", mine: true, remove: true}.receive(b)
			if got, want := chainThread(t, b), []string{"X", "A"}; !slices.Equal(got, want) {
				t.Errorf("thread = %q, want %q", got, want)
			}

			// Same consistency when the reaction arrives even BEFORE the outbox row exists.
			b2 := openChainBridge(t, t.TempDir())
			chainStep{at: -2 * s, body: "X", mine: true}.receive(b2)
			chainStep{at: 10 * s, body: "👍", kind: "react", mine: true}.receive(b2)
			if err := b2.store.UpsertMessage(&db.Message{
				MessageID: fmt.Sprintf("signal:%d", chainStart), ConversationID: "signal:" + chainTaylor,
				Body: "A", TimestampMS: chainStart + tc.confirmS*s, IsFromMe: true, Status: "sent",
				SourcePlatform: "signal", SourceID: fmt.Sprint(chainStart),
			}); err != nil {
				t.Fatal(err)
			}
			chainStep{body: "A", mine: true}.receive(b2)
			chainStep{at: 20 * s, body: "👍", kind: "react", mine: true, remove: true}.receive(b2)
			if got, want := chainThread(t, b2), []string{"X", "A"}; !slices.Equal(got, want) {
				t.Errorf("pre-outbox reaction thread = %q, want %q", got, want)
			}
		})
	}

	// Duplicate reaction removal must not remove the same actor's reaction from
	// another nearby message, and removing a different emoji must leave the
	// stored reaction intact.
	b3 := openChainBridge(t, t.TempDir())
	chainStep{at: 0, body: "M1", mine: true}.receive(b3)
	chainStep{at: 2 * s, body: "M2", mine: true}.receive(b3)
	chainStep{at: 10 * s, target: 0, body: "👍", kind: "react", mine: true}.receive(b3)
	chainStep{at: 11 * s, target: 2 * s, body: "👍", kind: "react", mine: true}.receive(b3)
	// Removing a different emoji ("😂") on M1 must leave M1's "👍" intact.
	chainStep{at: 12 * s, target: 0, body: "😂", kind: "react", mine: true, remove: true}.receive(b3)
	if got, want := chainThread(t, b3), []string{"M1 👍1", "M2 👍1"}; !slices.Equal(got, want) {
		t.Errorf("after wrong-emoji remove = %q, want %q", got, want)
	}
	// Removing "👍" from M1 twice must leave M2's "👍" intact.
	chainStep{at: 13 * s, target: 0, body: "👍", kind: "react", mine: true, remove: true}.receive(b3)
	chainStep{at: 14 * s, target: 0, body: "👍", kind: "react", mine: true, remove: true}.receive(b3)
	if got, want := chainThread(t, b3), []string{"M1", "M2 👍1"}; !slices.Equal(got, want) {
		t.Errorf("after duplicate remove = %q, want %q", got, want)
	}

	// Redirected nearby reaction removal: if a reaction targeting missing T
	// landed on X (T-2s), then a nearer message Y (T+1s) independently receives
	// 👍, both a mismatched-emoji removal and a duplicate 👍 removal for T (even
	// across a bridge restart!) must never touch Y's 👍.
	dir4 := t.TempDir()
	b4 := openChainBridge(t, dir4)
	chainStep{at: -2 * s, body: "X", mine: true}.receive(b4)
	chainStep{at: 10 * s, target: 0, body: "👍", kind: "react", mine: true}.receive(b4)
	chainStep{at: 1 * s, body: "Y", mine: true}.receive(b4)
	chainStep{at: 11 * s, target: 1 * s, body: "👍", kind: "react", mine: true}.receive(b4)
	// Reopen a fresh bridge against the same store to verify redirect durability.
	b4.store.Close()
	b4 = openChainBridge(t, dir4)
	// Mismatched-emoji removal for T must not touch X or fall through to Y.
	chainStep{at: 12 * s, target: 0, body: "😂", kind: "react", mine: true, remove: true}.receive(b4)
	if got, want := chainThread(t, b4), []string{"X 👍1", "Y 👍1"}; !slices.Equal(got, want) {
		t.Errorf("redirected mismatched remove = %q, want %q", got, want)
	}
	// Duplicate 👍 removals for T must remove X's 👍 and leave Y's 👍 intact.
	chainStep{at: 13 * s, target: 0, body: "👍", kind: "react", mine: true, remove: true}.receive(b4)
	chainStep{at: 14 * s, target: 0, body: "👍", kind: "react", mine: true, remove: true}.receive(b4)
	if got, want := chainThread(t, b4), []string{"X", "Y 👍1"}; !slices.Equal(got, want) {
		t.Errorf("redirected duplicate remove = %q, want %q", got, want)
	}

	// Replayed nearby reaction ADD after a nearer message Y arrives must consult
	// the recorded redirect and never plant a duplicate reaction on Y.
	b5 := openChainBridge(t, t.TempDir())
	chainStep{at: -2 * s, body: "X", mine: true}.receive(b5)
	chainStep{at: 10 * s, target: 0, body: "👍", kind: "react", mine: true}.receive(b5)
	chainStep{at: 1 * s, body: "Y", mine: true}.receive(b5)
	chainStep{at: 12 * s, target: 0, body: "👍", kind: "react", mine: true}.receive(b5)
	if got, want := chainThread(t, b5), []string{"X 👍1", "Y"}; !slices.Equal(got, want) {
		t.Errorf("replayed nearby add planted reaction on nearer Y: %q, want %q", got, want)
	}
	chainStep{at: 13 * s, target: 0, body: "👍", kind: "react", mine: true, remove: true}.receive(b5)
	if got, want := chainThread(t, b5), []string{"X", "Y"}; !slices.Equal(got, want) {
		t.Errorf("after removing replayed nearby reaction = %q, want %q", got, want)
	}

	// Exact-target arrival + replayed reaction add must atomically move the
	// guessed reaction off X onto exact target A and clear the redirect — both
	// for the same emoji and when the actor switches to a different emoji.
	b6 := openChainBridge(t, t.TempDir())
	chainStep{at: -2 * s, body: "X", mine: true}.receive(b6)
	chainStep{at: 10 * s, target: 0, body: "👍", kind: "react", mine: true}.receive(b6)
	chainStep{at: 0, body: "A", mine: true}.receive(b6)
	chainStep{at: 12 * s, target: 0, body: "👍", kind: "react", mine: true}.receive(b6)
	if got, want := chainThread(t, b6), []string{"X", "A 👍1"}; !slices.Equal(got, want) {
		t.Errorf("exact-target reaction replay left duplicate on guessed X: %q, want %q", got, want)
	}

	b7 := openChainBridge(t, t.TempDir())
	chainStep{at: -2 * s, body: "X", mine: true}.receive(b7)
	chainStep{at: 10 * s, target: 0, body: "👍", kind: "react", mine: true}.receive(b7)
	chainStep{at: 0, body: "A", mine: true}.receive(b7)
	chainStep{at: 12 * s, target: 0, body: "❤️", kind: "react", mine: true}.receive(b7)
	if got, want := chainThread(t, b7), []string{"X", "A ❤️1"}; !slices.Equal(got, want) {
		t.Errorf("changed-emoji exact-target reaction left duplicate on guessed X: %q, want %q", got, want)
	}

	// Received-only rows must stay excluded from nearby reaction matching too.
	b8 := openChainBridge(t, t.TempDir())
	if err := b8.store.UpsertMessage(&db.Message{
		MessageID: "signal:received:1111111111111111111111111111111111111111", ConversationID: "signal:" + chainTaylor,
		SenderNumber: chainTaylor, Body: "rec-only", TimestampMS: chainStart - s, Status: "received",
		SourcePlatform: "signal", SourceID: "received:1111111111111111111111111111111111111111",
	}); err != nil {
		t.Fatal(err)
	}
	chainStep{at: 10 * s, target: 0, body: "👍", kind: "react"}.receive(b8)
	if gotRec, err := b8.store.GetMessageByID("signal:received:1111111111111111111111111111111111111111"); err != nil || gotRec == nil || gotRec.Reactions != "" {
		t.Errorf("received-only row accepted nearby reaction: %+v, %v", gotRec, err)
	}

	// After a guessed nearby reaction on X is removed, a subsequent independent
	// same-emoji reaction directly on X must NOT be erased by a duplicate
	// removal targeting the original missing message T.
	b9 := openChainBridge(t, t.TempDir())
	chainStep{at: -2 * s, body: "X", mine: true}.receive(b9)
	chainStep{at: 10 * s, target: 0, body: "👍", kind: "react", mine: true}.receive(b9)
	chainStep{at: 11 * s, target: 0, body: "👍", kind: "react", mine: true, remove: true}.receive(b9)
	chainStep{at: 12 * s, target: -2 * s, body: "👍", kind: "react", mine: true}.receive(b9)
	chainStep{at: 13 * s, target: 0, body: "👍", kind: "react", mine: true, remove: true}.receive(b9)
	if got, want := chainThread(t, b9), []string{"X 👍1"}; !slices.Equal(got, want) {
		t.Errorf("duplicate removal after redirect removal erased independent reaction on X: %q, want %q", got, want)
	}

	// A matching removal that finds its guessed emoji already absent on X must
	// still retire the redirect so a duplicate removal cannot erase a subsequent
	// independent same-emoji reaction on X.
	b10 := openChainBridge(t, t.TempDir())
	chainStep{at: -2 * s, body: "X", mine: true}.receive(b10)
	chainStep{at: 10 * s, target: 0, body: "👍", kind: "react", mine: true}.receive(b10)
	// Clear X's reactions directly before the matching removal arrives.
	if _, err := b10.store.UpdateMessageReactionsWithServerTS(fmt.Sprintf("signal:%d", chainStart-2*s), 0, func(string) (string, bool, error) {
		return "", true, nil
	}); err != nil {
		t.Fatal(err)
	}
	chainStep{at: 11 * s, target: 0, body: "👍", kind: "react", mine: true, remove: true}.receive(b10)
	chainStep{at: 12 * s, target: -2 * s, body: "👍", kind: "react", mine: true}.receive(b10)
	chainStep{at: 13 * s, target: 0, body: "👍", kind: "react", mine: true, remove: true}.receive(b10)
	if got, want := chainThread(t, b10), []string{"X 👍1"}; !slices.Equal(got, want) {
		t.Errorf("no-op matching removal failed to retire redirect: %q, want %q", got, want)
	}
}
