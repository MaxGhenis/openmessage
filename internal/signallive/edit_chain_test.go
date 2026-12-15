package signallive

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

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
		author := chainTaylor
		data = map[string]any{"timestamp": chainStart + s.at, "reaction": map[string]any{
			"emoji": s.body, "targetAuthor": author, "targetSentTimestamp": chainStart + s.target}}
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

func runEditChain(t *testing.T, steps []chainStep) []string {
	t.Helper()
	store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	b := &Bridge{store: store, logger: zerolog.Nop(), configDir: t.TempDir()}
	for _, step := range steps {
		// A line that can't be applied waits in the recovery queue and is retried.
		_ = b.handleReceiveOutput(chainMe, []byte(step.line()+"\n"))
		b.replayReceiveRecoveryQueue(chainMe)
	}
	messages, err := store.GetMessagesByConversation("signal:"+chainTaylor, 20)
	if err != nil {
		t.Fatal(err)
	}
	slices.SortFunc(messages, func(x, y *db.Message) int { return int(x.TimestampMS - y.TimestampMS) })
	var got []string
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
		got = append(got, row)
	}
	return got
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
			{"an older edit again", []chainStep{say(0, "A"), edit(m, 0, "B"), edit(2*m, m, "C"), edit(m, 0, "B")}, []string{"C (edited)"}},
			{"a middle edit again", []chainStep{say(0, "A"), edit(m, 0, "B"), edit(2*m, m, "C"), edit(3*m, 2*m, "D"), edit(2*m, m, "C")}, []string{"D (edited)"}},
			{"two edits before their message", []chainStep{edit(m, 0, "B"), edit(2*m, m, "C"), say(0, "A")}, []string{"C (edited)"}},
			{"the second edit before the first", []chainStep{say(0, "A"), edit(2*m, m, "C"), edit(m, 0, "B")}, []string{"C (edited)"}},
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
		{"a reaction to the text before the last edit", []chainStep{say(0, "A"), edit(m, 0, "B"), edit(2*m, m, "C"), react(3*m, m)}, []string{"C (edited) 👍1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := runEditChain(t, tc.steps); !slices.Equal(got, tc.want) {
				t.Errorf("thread = %q, want %q", got, tc.want)
			}
		})
	}
}
