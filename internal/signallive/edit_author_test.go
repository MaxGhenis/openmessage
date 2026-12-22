package signallive

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/maxghenis/openmessage/internal/db"
)

const (
	groupRobin   = "+15557654321"
	groupUnnamed = "" // Signal can leave out who sent a group message
	groupOutbox  = "me, from OpenMessage"
)

// groupStep is a message to a group at a time, or an edit of the one at target.
type groupStep struct {
	from       string
	at, target int64
	body       string
	edit       bool
}

func (s groupStep) receive(t *testing.T, b *Bridge) {
	t.Helper()
	if s.from == groupOutbox && !s.edit {
		// Stored as it is when sent from OpenMessage: no sender, a later time.
		sentMS := chainStart + s.at
		if err := b.store.UpsertMessage(&db.Message{
			MessageID: fmt.Sprintf("signal:%d", sentMS), ConversationID: "signal-group:g",
			Body: s.body, TimestampMS: sentMS + 4000, IsFromMe: true, Status: "sent",
			SourcePlatform: "signal", SourceID: fmt.Sprint(sentMS),
		}); err != nil {
			t.Fatal(err)
		}
		return
	}
	group := map[string]any{"groupId": "g", "groupName": "Crew"}
	data := map[string]any{"timestamp": chainStart + s.at, "message": s.body, "groupInfo": group}
	edit := map[string]any{"targetSentTimestamp": chainStart + s.target, "dataMessage": data}
	env := map[string]any{"source": s.from, "timestamp": chainStart + s.at}
	switch {
	case s.from == chainMe || s.from == groupOutbox:
		sent := data
		if s.edit {
			sent = map[string]any{"editMessage": edit}
		}
		env["source"] = chainMe
		env["syncMessage"] = map[string]any{"sentMessage": sent}
	case s.edit:
		env["editMessage"] = edit
	default:
		env["dataMessage"] = data
	}
	line, err := json.Marshal(map[string]any{"account": chainMe, "envelope": env})
	if err != nil {
		t.Fatal(err)
	}
	if err := b.handleReceiveOutput(chainMe, append(line, '\n')); err != nil {
		t.Fatal(err)
	}
}

func groupRow(from, body string, edited bool) string {
	if from == chainMe || from == groupOutbox {
		from = "me"
	}
	return fmt.Sprintf("%q: %s, edited %v", from, body, edited)
}

func groupRows(t *testing.T, b *Bridge) (rows, ids []string) {
	t.Helper()
	messages, err := b.store.GetMessagesByConversation("signal-group:g", 20)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range messages {
		from := m.SenderNumber
		if m.IsFromMe {
			from = chainMe
		}
		rows = append(rows, groupRow(from, m.Body, m.Edited))
		ids = append(ids, m.MessageID)
	}
	slices.Sort(rows)
	return rows, ids
}

func groupOrders(steps []groupStep) [][]groupStep {
	if len(steps) == 0 {
		return [][]groupStep{nil}
	}
	var orders [][]groupStep
	for i, step := range steps {
		for _, rest := range groupOrders(slices.Delete(slices.Clone(steps), i, i+1)) {
			orders = append(orders, append([]groupStep{step}, rest...))
		}
	}
	return orders
}

// Only the author of a message can change it. In a group, somebody else's edit
// that names the time of a message, or of its edit, is stored as theirs, and the
// message keeps its own text. That holds in any order.
func TestSignalEditByAnotherPersonLeavesTheMessage(t *testing.T) {
	const m = int64(60_000)
	people := []string{chainTaylor, groupRobin, groupUnnamed, chainMe}
	for _, author := range append(slices.Clone(people), groupOutbox) {
		for _, other := range people {
			if other == author || (author == groupOutbox && other == chainMe) {
				continue
			}
			t.Run(fmt.Sprintf("message by %q, edits by %q", author, other), func(t *testing.T) {
				b := openChainBridge(t, t.TempDir())
				steps := []groupStep{
					{from: author, body: "A"},
					{from: author, at: m, body: "B", edit: true},
					{from: other, at: 2 * m, body: "X", edit: true},
					{from: other, at: 3 * m, target: m, body: "Y", edit: true},
				}
				want := []string{groupRow(author, "B", true), groupRow(other, "X", true), groupRow(other, "Y", true)}
				slices.Sort(want)
				for _, order := range groupOrders(steps) {
					for range 2 { // Signal can deliver each one again
						for _, step := range order {
							step.receive(t, b)
						}
						if got, _ := groupRows(t, b); !slices.Equal(got, want) {
							t.Fatalf("after %+v:\n%s\nwant\n%s", order, strings.Join(got, "\n"), strings.Join(want, "\n"))
						}
					}
					_, ids := groupRows(t, b)
					for _, id := range ids {
						if err := b.store.DeleteMessageByID(id); err != nil {
							t.Fatal(err)
						}
					}
				}
			})
		}
	}
}

// Both people can send at the same millisecond. An edit goes to its author's
// message, whichever was stored first.
func TestSignalEditWithTwoMessagesAtTheSameTime(t *testing.T) {
	const m = int64(60_000)
	people := []string{chainTaylor, groupRobin, groupUnnamed, chainMe}
	for i, first := range people {
		for _, second := range people[i+1:] {
			t.Run(fmt.Sprintf("%q and %q", first, second), func(t *testing.T) {
				for _, order := range groupOrders([]groupStep{
					{from: first, body: "A"},
					{from: second, body: "B"},
					{from: second, at: m, body: "C", edit: true},
				}) {
					b := openChainBridge(t, t.TempDir())
					for _, step := range order {
						step.receive(t, b)
					}
					want := []string{groupRow(first, "A", false), groupRow(second, "C", true)}
					slices.Sort(want)
					if got, _ := groupRows(t, b); !slices.Equal(got, want) {
						t.Fatalf("after %+v: %q, want %q", order, got, want)
					}
				}
			})
		}
	}
}

// An edit that is incomplete or can't be read changes no stored message, and the
// next good edit still works.
func TestSignalEditThatIsIncompleteLeavesTheMessage(t *testing.T) {
	at := func(ms int64) string { return fmt.Sprint(chainStart + ms) }
	data := `{"timestamp":` + at(60_000) + `,"message":"B"}`
	for _, tc := range []struct{ name, edit, extra, extraMine string }{
		// A sent message with nothing in it is stored as an unsupported one.
		{name: "null", edit: `null`, extraMine: signalUnsupportedMessagePlaceholder},
		{name: "a list", edit: `[]`},
		{name: "empty", edit: `{}`},
		{name: "no target", edit: `{"dataMessage":` + data + `}`},
		{name: "target 0", edit: `{"targetSentTimestamp":0,"dataMessage":` + data + `}`},
		{name: "target null", edit: `{"targetSentTimestamp":null,"dataMessage":` + data + `}`},
		{name: "target in quotes", edit: `{"targetSentTimestamp":"` + at(0) + `","dataMessage":` + data + `}`},
		{name: "target with a fraction", edit: `{"targetSentTimestamp":` + at(0) + `.5,"dataMessage":` + data + `}`},
		{name: "target too large", edit: `{"targetSentTimestamp":1e30,"dataMessage":` + data + `}`},
		// It names a time that no message has, so it's stored as a message of its own.
		{name: "target below 0", edit: `{"targetSentTimestamp":-5,"dataMessage":` + data + `}`, extra: "B (edited)"},
		{name: "no message", edit: `{"targetSentTimestamp":` + at(0) + `}`},
		{name: "message null", edit: `{"targetSentTimestamp":` + at(0) + `,"dataMessage":null}`},
		{name: "message a list", edit: `{"targetSentTimestamp":` + at(0) + `,"dataMessage":[]}`},
		{name: "text a number", edit: `{"targetSentTimestamp":` + at(0) + `,"dataMessage":{"timestamp":` + at(60_000) + `,"message":5}}`},
		{name: "cut short", edit: `{"targetSentTimestamp":` + at(0) + `,"dataMessage":{"message":"B"`},
	} {
		for _, mine := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, mine %v", tc.name, mine), func(t *testing.T) {
				b := openChainBridge(t, t.TempDir())
				installDaemonCallForTest(b, func(context.Context, string, map[string]any) (json.RawMessage, error) {
					return json.RawMessage("{}"), nil
				})
				chainStep{body: "A", mine: mine}.receive(b)
				line := `{"account":"` + chainMe + `","envelope":{"source":"` + chainTaylor + `","timestamp":` + at(60_000) + `,"editMessage":` + tc.edit + `}}`
				if mine {
					line = `{"account":"` + chainMe + `","envelope":{"source":"` + chainMe + `","timestamp":` + at(60_000) +
						`,"syncMessage":{"sentMessage":{"destination":"` + chainTaylor + `","editMessage":` + tc.edit + `}}}}`
				}
				_ = b.handleReceiveOutput(chainMe, []byte(line+"\n"))
				b.replayReceiveRecoveryQueue(chainMe)
				thread := func(body string) []string {
					rows := []string{tc.extra, body}
					if mine {
						rows = append(rows, tc.extraMine)
					}
					return slices.DeleteFunc(rows, func(row string) bool { return row == "" })
				}
				if got, want := chainThread(t, b), thread("A"); !slices.Equal(got, want) {
					t.Fatalf("thread = %q, want the message unchanged: %q", got, want)
				}
				chainStep{at: 120_000, body: "C", kind: "edit", mine: mine}.receive(b)
				if got, want := chainThread(t, b), thread("C (edited)"); !slices.Equal(got, want) {
					t.Errorf("thread = %q, want the next edit applied: %q", got, want)
				}
			})
		}
	}
}
