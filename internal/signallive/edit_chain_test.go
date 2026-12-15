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

// Each edit in a chain names the time of the edit before it, and a reaction to
// an edited message names the time of its latest edit.
const (
	chainMe     = "+15551230000"
	chainTaylor = "+15551234567"
	chainStart  = int64(1700000000000)
)

type chainStep struct {
	at     int64 // milliseconds after the first message
	target int64 // what an edit or a reaction points at, in the same unit
	body   string
	kind   string // "", "edit" or "react"
	mine   bool
}

func (s chainStep) line() string {
	data := map[string]any{"timestamp": chainStart + s.at, "message": s.body}
	if s.kind == "react" {
		data = map[string]any{"timestamp": chainStart + s.at, "reaction": map[string]any{
			"emoji": s.body, "targetAuthor": chainTaylor, "targetSentTimestamp": chainStart + s.target}}
	}
	edit := map[string]any{"targetSentTimestamp": chainStart + s.target, "dataMessage": data}
	env := map[string]any{"source": chainTaylor, "sourceName": "Taylor", "timestamp": chainStart + s.at}
	switch {
	case s.mine:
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
		for _, tc := range []struct {
			name  string
			steps []chainStep
			want  []string
		}{
			{"one edit", []chainStep{say(0, "A"), edit(m, 0, "B")}, []string{"B (edited)"}},
			{"a quick second edit", []chainStep{say(0, "A"), edit(5*s, 0, "B"), edit(8*s, 5*s, "C")}, []string{"C (edited)"}},
			{"a second edit a minute later", []chainStep{say(0, "A"), edit(m, 0, "B"), edit(2*m, m, "C")}, []string{"C (edited)"}},
			{"a second edit that names a time near another message", []chainStep{say(0, "A"), edit(m, 0, "B"), say(m+10*s, "X"), edit(2*m, m, "C")}, []string{"C (edited)", "X"}},
			{"an edit of a message that never arrived", []chainStep{say(0, "X"), edit(m, 500, "B")}, []string{"X", "B (edited)"}},
			{"the same edit twice", []chainStep{say(0, "A"), edit(m, 0, "B"), edit(2*m, m, "C"), edit(2*m, m, "C")}, []string{"C (edited)"}},
			{"another edit at the time of the last", []chainStep{say(0, "A"), edit(m, 0, "B"), edit(2*m, m, "C"), edit(2*m, m, "D")}, []string{"C (edited)"}},
			{"an older edit again", []chainStep{say(0, "A"), edit(m, 0, "B"), edit(2*m, m, "C"), edit(m, 0, "B")}, []string{"C (edited)"}},
			{"a middle edit again", []chainStep{say(0, "A"), edit(m, 0, "B"), edit(2*m, m, "C"), edit(3*m, 2*m, "D"), edit(2*m, m, "C")}, []string{"D (edited)"}},
			{"two edits before their message, and one after", []chainStep{edit(m, 0, "B"), edit(2*m, m, "C"), say(0, "A"), edit(3*m, 2*m, "D")}, []string{"D (edited)"}},
			{"two edits before their message, and one after that names the first", []chainStep{edit(m, 0, "B"), edit(2*m, m, "C"), say(0, "A"), edit(3*m, m, "D")}, []string{"D (edited)"}},
			{"the second edit a restart before the first, and one after", []chainStep{say(0, "A"), edit(2*m, m, "C"), edit(m, 0, "B"), edit(3*m, 2*m, "D")}, []string{"B (edited)", "D (edited)"}},
			{"a third edit that names the first", []chainStep{say(0, "A"), edit(m, 0, "B"), edit(2*m, m, "C"), edit(3*m, m, "D")}, []string{"D (edited)"}},
		} {
			t.Run(who+"/"+tc.name, func(t *testing.T) {
				if got := runEditChain(t, tc.steps); !slices.Equal(got, tc.want) {
					t.Errorf("thread = %q, want %q", got, tc.want)
				}
			})
		}
	}

	react := func(at, target int64) chainStep {
		return chainStep{at: at, target: target, body: "👍", kind: "react"}
	}
	say := func(at int64, body string) chainStep { return chainStep{at: at, body: body} }
	edit := func(at, target int64, body string) chainStep {
		return chainStep{at: at, target: target, body: body, kind: "edit"}
	}
	for _, tc := range []struct {
		name  string
		steps []chainStep
		want  []string
	}{
		{"a reaction", []chainStep{say(0, "A"), react(m, 0)}, []string{"A 👍1"}},
		{"a reaction to an edited message", []chainStep{say(0, "A"), edit(m, 0, "B"), react(2*m, m)}, []string{"B (edited) 👍1"}},
		{"a reaction to an edit near another message", []chainStep{say(0, "A"), edit(m, 0, "B"), say(m+10*s, "X"), react(2*m, m)}, []string{"B (edited) 👍1", "X"}},
		{"an edit at the time of my message", []chainStep{{body: "X", mine: true}, edit(m, 0, "B")}, []string{"B (edited)", "X"}},
		{"a reaction to an edit that arrived after a newer one", []chainStep{say(0, "A"), edit(2*m, 0, "C"), edit(m, 0, "B"), react(3*m, m)}, []string{"C (edited) 👍1"}},
		{"a reaction to the text before the last edit", []chainStep{say(0, "A"), edit(m, 0, "B"), edit(2*m, m, "C"), react(3*m, m)}, []string{"C (edited) 👍1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := runEditChain(t, tc.steps); !slices.Equal(got, tc.want) {
				t.Errorf("thread = %q, want %q", got, tc.want)
			}
		})
	}
}

// An edit made in OpenMessage starts or continues a chain too. Signal returns
// its time when the send finishes, which can be after a later edit arrives.
func TestSignalEditFromOpenMessageJoinsTheChain(t *testing.T) {
	const m = int64(60_000)
	original := now
	t.Cleanup(func() { now = original })
	now = func() time.Time { return time.UnixMilli(chainStart + 5*m) }
	phoneEdit := func(at, target int64, body string) chainStep {
		return chainStep{at: at, target: target, body: body, kind: "edit", mine: true}
	}
	for _, tc := range []struct {
		name   string
		during []chainStep
		after  []chainStep
		want   []string
	}{
		{"on its own", nil, nil, []string{"B (edited)"}},
		{"then one on the phone", nil, []chainStep{phoneEdit(2*m, m, "C")}, []string{"C (edited)"}},
		{"a later one arrives first", []chainStep{phoneEdit(2*m, 0, "C")}, nil, []string{"C (edited)"}},
		{"a later one arrives first, and one after that names ours", []chainStep{phoneEdit(2*m, 0, "C")}, []chainStep{phoneEdit(3*m, m, "D")}, []string{"D (edited)"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := openChainBridge(t, t.TempDir())
			b.account, b.connected = chainMe, true
			chainStep{body: "A", mine: true}.receive(b)
			installDaemonCallForTest(b, func(context.Context, string, map[string]any) (json.RawMessage, error) {
				for _, step := range tc.during {
					step.receive(b)
				}
				return json.RawMessage(fmt.Sprintf(`{"timestamp":%d,"results":[{"recipientAddress":{"number":%q},"type":"SUCCESS"}]}`, chainStart+m, chainTaylor)), nil
			})
			edited, err := b.EditMessage("signal:"+chainTaylor, fmt.Sprintf("signal:%d", chainStart), "B")
			if err != nil {
				t.Fatal(err)
			}
			if got := chainThread(t, b); edited.Body+" (edited)" != got[0] {
				t.Errorf("the edit returned %q, but the thread shows %q", edited.Body, got)
			}
			for _, step := range tc.after {
				step.receive(b)
			}
			if got := chainThread(t, b); !slices.Equal(got, tc.want) {
				t.Errorf("thread = %q, want %q", got, tc.want)
			}
		})
	}
}

// A second edit that arrives first waits, and finds its message once the first
// edit is in.
func TestSignalEditWaitsForTheOneBeforeIt(t *testing.T) {
	const m = int64(60_000)
	b := openChainBridge(t, t.TempDir())
	for _, step := range []chainStep{
		{body: "A"},
		{at: 2 * m, target: m, body: "C", kind: "edit"},
		{at: m, target: 0, body: "B", kind: "edit"},
	} {
		_ = b.handleReceiveOutput(chainMe, []byte(step.line()+"\n"))
	}
	b.replayReceiveRecoveryQueue(chainMe)
	if got := chainThread(t, b); !slices.Equal(got, []string{"C (edited)"}) {
		t.Errorf("thread = %q, want only C", got)
	}
}

// Some of my messages are stored with a time that isn't the one Signal gave
// them. An edit on the phone names Signal's.
func TestSignalEditFindsASendStoredAtAnotherTime(t *testing.T) {
	const m = int64(60_000)
	for _, tc := range []struct {
		name, id string
		at       int64
		steps    []chainStep
	}{
		{"stored before it was sent", "signal:local:a", -500, []chainStep{{body: "A", mine: true}}},
		{"stored when it was confirmed", fmt.Sprintf("signal:%d", chainStart), 9_000, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := openChainBridge(t, t.TempDir())
			if err := b.store.UpsertMessage(&db.Message{
				MessageID: tc.id, SourceID: strings.TrimPrefix(tc.id, "signal:"), ConversationID: "signal:" + chainTaylor,
				SenderNumber: chainMe, IsFromMe: true, Body: "A", TimestampMS: chainStart + tc.at, SourcePlatform: "signal",
			}); err != nil {
				t.Fatal(err)
			}
			for _, step := range append(tc.steps, chainStep{at: m, body: "B", kind: "edit", mine: true}) {
				step.receive(b)
			}
			if got := chainThread(t, b); !slices.Equal(got, []string{"B (edited)"}) {
				t.Errorf("thread = %q, want only B", got)
			}
		})
	}
}

// Records are saved before they're handled and replayed at the next start, so
// one that panics would stop Signal at every start.
func TestSignalSentEditWithoutContentIsSkipped(t *testing.T) {
	b := openChainBridge(t, t.TempDir())
	line := fmt.Sprintf(`{"account":%q,"envelope":{"source":%q,"timestamp":2,"syncMessage":{"sentMessage":{"destination":%q,"editMessage":{"targetSentTimestamp":1}}}}}`,
		chainMe, chainMe, chainTaylor)
	if handled, err := b.processReceiveLine(chainMe, []byte(line), false); err != nil || !handled {
		t.Fatalf("handled = %v, %v", handled, err)
	}
}

// A send of mine is matched to a message stored before Signal confirmed it by
// its text. Once that message is edited, a send with its new text is another
// message, and a send matched to it doesn't count as an edit.
func TestSignalSendTimeIsNotAnEdit(t *testing.T) {
	const s = int64(1000)
	for _, tc := range []struct {
		name  string
		body  string
		steps []chainStep
		want  []string
	}{
		// Without the edit, the send would be taken for the stored message.
		{"a send with an edited message's text", "A", []chainStep{
			{at: 3 * s, body: "OK", kind: "edit", mine: true},
			{at: 12 * s, body: "OK", mine: true},
		}, []string{"OK (edited)", "OK"}},
		// The send is taken for the stored message, as before.
		{"an edit that arrives after a send matched to its message", "OK", []chainStep{
			{at: 10 * s, body: "OK", mine: true},
			{at: 5 * s, body: "B", kind: "edit", mine: true},
		}, []string{"B (edited)"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := openChainBridge(t, t.TempDir())
			if err := b.store.UpsertMessage(&db.Message{
				MessageID: "signal:local:a", SourceID: "local:a", ConversationID: "signal:" + chainTaylor,
				SenderNumber: chainMe, IsFromMe: true, Body: tc.body, TimestampMS: chainStart, SourcePlatform: "signal",
			}); err != nil {
				t.Fatal(err)
			}
			for _, step := range tc.steps {
				step.receive(b)
			}
			if got := chainThread(t, b); !slices.Equal(got, tc.want) {
				t.Errorf("thread = %q, want %q", got, tc.want)
			}
		})
	}
}

// Replay waits while live receipt handles a line, so the two never move the
// same waiting edit at once.
func TestSignalRecoveryReplayWaitsForLiveReceipt(t *testing.T) {
	const m = int64(60_000)
	b := openChainBridge(t, t.TempDir())
	for _, step := range []chainStep{
		{body: "A"},
		{at: 2 * m, target: m, body: "C", kind: "edit"},
		{at: m, target: 0, body: "B", kind: "edit"},
	} {
		_ = b.handleReceiveOutput(chainMe, []byte(step.line()+"\n"))
	}
	b.walMu.Lock()
	done := make(chan struct{})
	go func() {
		b.replayReceiveRecoveryQueue(chainMe)
		close(done)
	}()
	select {
	case <-done:
		b.walMu.Unlock()
		t.Fatal("replay ran while live receipt held the WAL lock")
	case <-time.After(300 * time.Millisecond):
	}
	b.walMu.Unlock()
	<-done
	if got := chainThread(t, b); !slices.Equal(got, []string{"C (edited)"}) {
		t.Errorf("thread = %q, want only C", got)
	}
}

// In a group, an edit without an author can't name a message by one of its
// edits, which could be anyone's.
func TestSignalGroupEditWithoutAnAuthorKeepsToSendTimes(t *testing.T) {
	const m = int64(60_000)
	const ben = "+15557654321"
	b := openChainBridge(t, t.TempDir())
	group := map[string]any{"groupId": "chain-group", "type": "DELIVER"}
	envelope := func(source string, at, target int64, body string) string {
		data := map[string]any{"timestamp": chainStart + at, "message": body, "groupInfo": group}
		env := map[string]any{"timestamp": chainStart + at}
		if source != "" {
			env["source"], env["sourceNumber"] = source, source
		}
		if target < 0 {
			env["dataMessage"] = data
		} else {
			env["editMessage"] = map[string]any{"targetSentTimestamp": chainStart + target, "dataMessage": data}
		}
		line, _ := json.Marshal(map[string]any{"account": chainMe, "envelope": env})
		return string(line)
	}
	for _, line := range []string{
		envelope(ben, 0, -1, "A"),
		envelope(ben, m, 0, "B"),
		envelope("", 2*m, m, "C"),
	} {
		_ = b.handleReceiveOutput(chainMe, []byte(line+"\n"))
		b.replayReceiveRecoveryQueue(chainMe)
	}
	messages, err := b.store.GetMessagesByConversation("signal-group:chain-group", 20)
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(messages, func(msg *db.Message) bool { return msg.TimestampMS == chainStart })
	if i < 0 || messages[i].Body != "B" {
		t.Errorf("Ben's message isn't B: %d messages, found at %d", len(messages), i)
	}
}
