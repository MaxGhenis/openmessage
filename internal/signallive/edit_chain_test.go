package signallive

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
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
	kind     string // "", "edit", "react" or "outbox", my message as it's stored when sent from OpenMessage
	mine     bool   // my message, or for a reaction, to my message
	noAuthor bool   // a reaction that doesn't say whose message it is
	remove   bool   // a reaction taken back
	mention  bool   // mentions me
	quote    map[string]any
}

func (s chainStep) line() string {
	data := map[string]any{"timestamp": chainStart + s.at, "message": s.body, "quote": s.quote}
	if s.mention {
		data["mentions"] = []map[string]any{{"number": chainMe}}
	}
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

func (s chainStep) receive(b *Bridge) {
	if s.kind == "outbox" {
		sentMS := chainStart + s.at
		_ = b.store.UpsertMessage(&db.Message{
			MessageID: fmt.Sprintf("signal:%d", sentMS), ConversationID: "signal:" + chainTaylor,
			Body: s.body, TimestampMS: sentMS + 4000, IsFromMe: true, Status: "sent",
			SourcePlatform: "signal", SourceID: fmt.Sprint(sentMS),
		})
		return
	}
	_ = b.handleReceiveOutput(chainMe, []byte(s.line()+"\n"))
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
			{"a late edit of a message that isn't stored", []chainStep{say(10*s, "A"), edit(m, 10*s, "B"), edit(2*m, m, "C"), edit(20*s, 0, "Y")}, []string{"Y (edited)", "C (edited)"}},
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
		name          string
		before, after []chainStep
		want          []string
	}{
		{"on its own", nil, nil, []string{"B (edited)"}},
		{"after one on the phone that names it", []chainStep{{at: 2 * m, target: m, body: "C", kind: "edit", mine: true}}, nil, []string{"C (edited)"}},
		{"then one on the phone", nil, []chainStep{{at: 2 * m, target: m, body: "C", kind: "edit", mine: true}}, []string{"C (edited)"}},
		// As on main, a reaction that names the edit's time finds no message.
		{"then a reaction to it", nil, []chainStep{{at: 2 * m, target: m, body: "👍", kind: "react", mine: true}}, []string{"B (edited)"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			b := openChainBridge(t, dir)
			b.account, b.connected = chainMe, true
			chainStep{body: "A", mine: true}.receive(b)
			for _, step := range tc.before {
				step.receive(b)
			}
			var calls []string
			call := func(_ context.Context, method string, params map[string]any) (json.RawMessage, error) {
				calls = append(calls, fmt.Sprint(method, " ", params["editTimestamp"]))
				return json.RawMessage(fmt.Sprintf(`{"timestamp":%d,"results":[{"recipientAddress":{"number":%q},"type":"SUCCESS"}]}`, chainStart+m, chainTaylor)), nil
			}
			installDaemonCallForTest(b, call)
			edited, err := b.EditMessage("signal:"+chainTaylor, fmt.Sprintf("signal:%d", chainStart), "B")
			if err != nil {
				t.Fatal(err)
			}
			returned := "B"
			if len(tc.before) > 0 {
				returned = "C" // the later edit, which was waiting for this one
			}
			if edited.Body != returned || !edited.Edited {
				t.Errorf("the edit returned %q, edited %v; want %q", edited.Body, edited.Edited, returned)
			}
			if err := b.store.Close(); err != nil {
				t.Fatal(err)
			}
			b = openChainBridge(t, dir)
			b.account, b.connected = chainMe, true
			installDaemonCallForTest(b, call)
			for _, step := range append(tc.after, tc.after...) {
				step.receive(b)
			}
			b.replayReceiveRecoveryQueue(chainMe)
			if want := []string{fmt.Sprint("send ", chainStart)}; !slices.Equal(calls, want) {
				t.Errorf("calls to signal-cli = %q, want one edit of the message: %q", calls, want)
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

// An edit that names a message that isn't stored leaves the author's nearest
// message alone, and goes to the one it names when that arrives.
func TestSignalEditLeavesANearbyMessageAlone(t *testing.T) {
	const s = int64(1000)
	for _, mine := range []bool{false, true} {
		for _, first := range []struct {
			name  string
			steps []chainStep
			want  string
		}{
			{"a message", []chainStep{{body: "X", mine: mine}}, "X"},
			{"an edit whose message isn't stored", []chainStep{{at: 5 * s, body: "X", kind: "edit", mine: mine}}, "X (edited)"},
			{"an edited message", []chainStep{{body: "X", mine: mine}, {at: 5 * s, body: "X2", kind: "edit", mine: mine}}, "X2 (edited)"},
		} {
			t.Run(fmt.Sprintf("mine %v, near %s", mine, first.name), func(t *testing.T) {
				got := runEditChain(t, append(slices.Clone(first.steps),
					chainStep{at: 20 * s, target: 10 * s, body: "B", kind: "edit", mine: mine},
					chainStep{at: 10 * s, body: "A", mine: mine},
					chainStep{at: 30 * s, target: 20 * s, body: "C", kind: "edit", mine: mine},
				))
				if want := []string{first.want, "C (edited)"}; !slices.Equal(got, want) {
					t.Errorf("thread = %q, want %q", got, want)
				}
			})
		}
	}
}

// chainRows is what the thread stores, with the times of the edits in steps.
func chainRows(t *testing.T, b *Bridge, steps []chainStep) []string {
	t.Helper()
	messages, err := b.store.GetMessagesByConversation("signal:"+chainTaylor, 20)
	if err != nil {
		t.Fatal(err)
	}
	var rows []string
	for _, m := range messages {
		rows = append(rows, fmt.Sprintf("%s from %q at %d: %q, edited %v, mentions me %v",
			m.MessageID, m.SenderNumber, m.TimestampMS, m.Body, m.Edited, m.MentionsMe))
	}
	for _, step := range steps {
		if step.kind != "edit" {
			continue
		}
		edited, err := b.store.SignalMessagesEditedAt("signal:"+chainTaylor, chainStart+step.at)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range edited {
			rows = append(rows, fmt.Sprintf("edited at %d: %s", step.at, m.MessageID))
		}
	}
	slices.Sort(rows)
	return slices.Compact(rows)
}

func chainOrders(steps []chainStep) [][]chainStep {
	if len(steps) == 0 {
		return [][]chainStep{nil}
	}
	var orders [][]chainStep
	for i, step := range steps {
		for _, rest := range chainOrders(slices.Delete(slices.Clone(steps), i, i+1)) {
			orders = append(orders, append([]chainStep{step}, rest...))
		}
	}
	return orders
}

// Signal can deliver messages and their edits in any order, and more than once.
// The thread ends the same, and nothing waits in the recovery queue for it.
func TestSignalEditsEndTheSameInAnyOrder(t *testing.T) {
	const s = int64(1000)
	for _, mine := range []bool{false, true} {
		say := func(at int64, body string) chainStep { return chainStep{at: at, body: body, mine: mine} }
		edit := func(at, target int64, body string) chainStep {
			return chainStep{at: at, target: target, body: body, kind: "edit", mine: mine}
		}
		sets := []struct {
			name  string
			steps []chainStep
			want  []string
		}{
			{"each edit names the last", []chainStep{say(0, "A"), edit(5*s, 0, "B"), edit(8*s, 5*s, "C"), edit(9*s, 8*s, "D")}, []string{"D (edited)"}},
			{"both edits name the message", []chainStep{say(0, "A"), edit(5*s, 0, "B"), edit(8*s, 0, "C")}, []string{"C (edited)"}},
			{"two messages seconds apart", []chainStep{say(2*s, "A"), edit(20*s, 2*s, "B"), say(0, "X"), edit(5*s, 0, "Y")}, []string{"Y (edited)", "B (edited)"}},
			{"a message that never comes", []chainStep{say(2*s, "A"), edit(5*s, 0, "Y"), edit(8*s, 5*s, "Z")}, []string{"Z (edited)", "A"}},
			{"both of us at the same time", []chainStep{say(0, "A"), {body: "X", mine: !mine}, edit(5*s, 0, "B"), {at: 5 * s, body: "Y", kind: "edit", mine: !mine}}, []string{"B (edited)", "Y (edited)"}},
			{"a mention taken out", []chainStep{{body: "A", mine: mine, mention: true}, edit(5*s, 0, "B")}, []string{"B (edited)"}},
			{"a mention put in", []chainStep{say(0, "A"), {at: 5 * s, body: "B", kind: "edit", mine: mine, mention: true}}, []string{"B (edited)"}},
		}
		if mine {
			sent := chainStep{body: "A", kind: "outbox"}
			sets = append(sets, []struct {
				name  string
				steps []chainStep
				want  []string
			}{
				{"sent from OpenMessage", []chainStep{sent, say(0, "A"), edit(20*s, 0, "B"), edit(30*s, 20*s, "C")}, []string{"C (edited)"}},
				{"sent from OpenMessage, near another", []chainStep{sent, say(2*s, "X"), edit(20*s, 0, "B"), edit(30*s, 20*s, "C")}, []string{"X", "C (edited)"}},
			}...)
		}
		for _, tc := range sets {
			t.Run(fmt.Sprintf("mine %v, %s", mine, tc.name), func(t *testing.T) {
				b := openChainBridge(t, t.TempDir())
				orders := chainOrders(tc.steps)
				if len(tc.steps) <= 3 {
					for _, repeated := range tc.steps {
						orders = append(orders, chainOrders(append(slices.Clone(tc.steps), repeated))...)
					}
				}
				var want []string
				for i, order := range orders {
					for _, step := range order {
						step.receive(b)
					}
					if i == 0 { // the order they were sent in
						if got := chainThread(t, b); !slices.Equal(got, tc.want) {
							t.Fatalf("thread = %q, want %q", got, tc.want)
						}
						want = chainRows(t, b, tc.steps)
					}
					if got := chainRows(t, b, tc.steps); !slices.Equal(got, want) {
						t.Fatalf("after %+v:\n%s\nwant\n%s", order, strings.Join(got, "\n"), strings.Join(want, "\n"))
					}
					for _, step := range order {
						step.receive(b)
					}
					if got := chainRows(t, b, tc.steps); !slices.Equal(got, want) {
						t.Fatalf("after %+v twice:\n%s\nwant\n%s", order, strings.Join(got, "\n"), strings.Join(want, "\n"))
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
				if _, err := os.Stat(b.receiveRecoveryPath()); !os.IsNotExist(err) {
					t.Errorf("the recovery queue exists: %v", err)
				}
			})
		}
	}
}

// A group message can name no sender, and neither does its edit.
func TestSignalGroupEditWithoutASender(t *testing.T) {
	message := `{"account":"+15551230000","envelope":{"timestamp":1700000000000,"dataMessage":{"timestamp":1700000000000,"message":"A","groupInfo":{"groupId":"g","groupName":"Crew"}}}}`
	edit := `{"account":"+15551230000","envelope":{"timestamp":1700000005000,"editMessage":{"targetSentTimestamp":1700000000000,"dataMessage":{"timestamp":1700000005000,"message":"B","groupInfo":{"groupId":"g","groupName":"Crew"}}}}}`
	for _, lines := range [][]string{{message, edit}, {edit, message}} {
		b := openChainBridge(t, t.TempDir())
		for _, line := range lines {
			if err := b.handleReceiveOutput(chainMe, []byte(line+"\n")); err != nil {
				t.Fatal(err)
			}
		}
		messages, err := b.store.GetMessagesByConversation("signal-group:g", 20)
		if err != nil || len(messages) != 1 || messages[0].Body != "B" || !messages[0].Edited {
			t.Errorf("after %s: %+v, %v; want one edited message", lines, messages, err)
		}
	}
}

// Older versions stored a send at the time signal-cli returned, so Signal's copy
// finds it by its text. An edit of it can't, whichever comes first.
func TestSignalEditOfASendFoundByItsText(t *testing.T) {
	const s = int64(1000)
	sent := chainStep{body: "yes", mine: true}
	edit := chainStep{at: 20 * s, body: "no", kind: "edit", mine: true}
	for _, steps := range [][]chainStep{{sent, edit}, {edit, sent}} {
		b := openChainBridge(t, t.TempDir())
		if err := b.store.UpsertMessage(&db.Message{
			MessageID: "signal:local:old", ConversationID: "signal:" + chainTaylor, SenderNumber: chainMe,
			Body: "yes", TimestampMS: chainStart + 5*s, IsFromMe: true, Status: "sent", SourcePlatform: "signal",
		}); err != nil {
			t.Fatal(err)
		}
		for _, step := range steps {
			step.receive(b)
		}
		if got, want := chainThread(t, b), []string{"no (edited)", "yes"}; !slices.Equal(got, want) {
			t.Errorf("after %+v: thread = %q, want %q", steps, got, want)
		}
	}
}

// Signal has the edit once it answers, so the edit succeeds, and the page is
// told, even if its time then can't be stored.
func TestSignalEditFromOpenMessageSucceedsWithoutItsTime(t *testing.T) {
	const m = int64(60_000)
	original := now
	t.Cleanup(func() { now = original })
	now = func() time.Time { return time.UnixMilli(chainStart + 5*m) }
	dir := t.TempDir()
	b := openChainBridge(t, dir)
	b.account, b.connected = chainMe, true
	chainStep{body: "A", mine: true}.receive(b)
	calls := 0
	installDaemonCallForTest(b, func(context.Context, string, map[string]any) (json.RawMessage, error) {
		calls++
		return json.RawMessage(fmt.Sprintf(`{"timestamp":%d,"results":[{"recipientAddress":{"number":%q},"type":"SUCCESS"}]}`, chainStart+m, chainTaylor)), nil
	})
	raw, err := sql.Open("sqlite", filepath.Join(dir, "messages.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec(`CREATE TRIGGER no_times BEFORE UPDATE OF signal_edit_times ON messages BEGIN SELECT RAISE(ABORT, 'no times'); END`); err != nil {
		t.Fatal(err)
	}
	told := 0
	b.callbacks.OnMessagesChange = func(string) { told++ }
	edited, err := b.EditMessage("signal:"+chainTaylor, fmt.Sprintf("signal:%d", chainStart), "B")
	if err != nil {
		t.Fatalf("EditMessage() = %v, want success", err)
	}
	if edited.Body != "B" || !edited.Edited {
		t.Errorf("the edit returned %q, edited %v; want B, edited", edited.Body, edited.Edited)
	}
	if calls != 1 || told != 1 {
		t.Errorf("signal-cli was called %d times and the page told %d times, want once each", calls, told)
	}
	if timed, err := b.store.SignalMessagesEditedAt("signal:"+chainTaylor, chainStart+m); err != nil || len(timed) != 0 {
		t.Errorf("messages with the edit's time = %+v, %v; want none", timed, err)
	}
	if got, want := chainThread(t, b), []string{"B (edited)"}; !slices.Equal(got, want) {
		t.Errorf("thread = %q, want %q", got, want)
	}
}

// A message sent through the outbox is stored without a sender, at the time
// Signal confirmed it, until Signal's copy of it arrives. A reaction to it
// before then goes to my nearest message, as on main, and so does its removal
// after the copy arrives.
func TestSignalReactionToAnOutboxMessageComesOffWhereItWent(t *testing.T) {
	const s = int64(1000)
	b := openChainBridge(t, t.TempDir())
	chainStep{at: -2 * s, body: "X", mine: true}.receive(b)
	if err := b.store.UpsertMessage(&db.Message{
		MessageID: fmt.Sprintf("signal:%d", chainStart), ConversationID: "signal:" + chainTaylor,
		Body: "A", TimestampMS: chainStart + 6*s, IsFromMe: true, Status: "sent",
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
}
