package signallive

import (
	"fmt"
	"slices"
	"testing"

	"github.com/maxghenis/openmessage/internal/db"
)

// storeOutboxSend stores my message "A", sent at chainStart, the way the outbox
// does: without its sender, at the later time when Signal confirmed it.
func storeOutboxSend(t *testing.T, b *Bridge, change func(*db.Message)) {
	t.Helper()
	const s = int64(1000)
	m := &db.Message{
		MessageID: fmt.Sprintf("signal:%d", chainStart), ConversationID: "signal:" + chainTaylor,
		Body: "A", TimestampMS: chainStart + 6*s, IsFromMe: true, Status: "sent",
		SourcePlatform: "signal", SourceID: fmt.Sprint(chainStart),
	}
	if change != nil {
		change(m)
	}
	if err := b.store.UpsertMessage(m); err != nil {
		t.Fatal(err)
	}
}

// A reaction or an edit names an outbox send by the time Signal sent it, which
// only its ID has. X is another message of mine, sent 2 seconds before it.
func TestSignalReactionsAndEditsReachAnOutboxSend(t *testing.T) {
	const s = int64(1000)
	const other = "+15559990000"
	react := chainStep{at: 10 * s, body: "👍", kind: "react", mine: true}
	edit := chainStep{at: 10 * s, body: "B", kind: "edit", mine: true}
	for _, tc := range []struct {
		name   string
		change func(*db.Message)
		steps  []chainStep
		want   []string
	}{
		{"a reaction", nil, []chainStep{react}, []string{"X", "A 👍1"}},
		{"a reaction taken back", nil, []chainStep{react, {at: 20 * s, body: "👍", kind: "react", mine: true, remove: true}}, []string{"X", "A"}},
		{"an edit", nil, []chainStep{edit}, []string{"X", "B (edited)"}},
		{"each later edit", nil, []chainStep{
			edit,
			{at: 30 * s, target: 10 * s, body: "C", kind: "edit", mine: true},
			{at: 60 * s, target: 30 * s, body: "D", kind: "edit", mine: true},
		}, []string{"X", "D (edited)"}},
		{"stored with its sender", func(m *db.Message) { m.SenderNumber = chainMe }, []chainStep{react}, []string{"X", "A 👍1"}},
		// These name someone else's message, or one in another chat.
		{"a reaction to Taylor's message", nil, []chainStep{{at: 10 * s, body: "👍", kind: "react"}}, []string{"X", "A"}},
		{"Taylor's edit", nil, []chainStep{{at: 10 * s, body: "B", kind: "edit"}}, []string{"X", "B (edited)", "A"}},
		{"Taylor's edit at the time of mine", nil, []chainStep{edit, {at: 30 * s, target: 10 * s, body: "C", kind: "edit"}}, []string{"X", "B (edited)", "C (edited)"}},
		{"sent from another account", func(m *db.Message) { m.SenderNumber = other }, []chainStep{react}, []string{"X 👍1", "A"}},
		{"sent in another chat", func(m *db.Message) { m.ConversationID = "signal:" + other }, []chainStep{react}, []string{"X 👍1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := openChainBridge(t, t.TempDir())
			chainStep{at: -2 * s, body: "X", mine: true}.receive(b)
			storeOutboxSend(t, b, tc.change)
			for _, step := range tc.steps {
				step.receive(b)
			}
			if got := chainThread(t, b); !slices.Equal(got, tc.want) {
				t.Errorf("thread = %q, want %q", got, tc.want)
			}
		})
	}
}

// With nothing else of mine nearby, main adds a phone's edit as a second
// message.
func TestSignalEditOfAnOutboxSendAddsNoMessage(t *testing.T) {
	b := openChainBridge(t, t.TempDir())
	storeOutboxSend(t, b, nil)
	chainStep{at: 10_000, body: "B", kind: "edit", mine: true}.receive(b)
	if got, want := chainThread(t, b), []string{"B (edited)"}; !slices.Equal(got, want) {
		t.Errorf("thread = %q, want %q", got, want)
	}
}

// If Signal Desktop's copy was stored first, both rows stay. A reaction goes to
// that copy, as on main, because it's stored at the time the reaction names.
func TestSignalReactionPrefersTheCopyStoredAtItsTime(t *testing.T) {
	b := openChainBridge(t, t.TempDir())
	storeOutboxSend(t, b, func(m *db.Message) {
		m.MessageID, m.SourceID = "signal:local:copy", "local:copy"
		m.SenderNumber, m.TimestampMS = chainMe, chainStart
	})
	storeOutboxSend(t, b, nil)
	chainStep{at: 10_000, body: "👍", kind: "react", mine: true}.receive(b)
	if got, want := chainThread(t, b), []string{"A 👍1", "A"}; !slices.Equal(got, want) {
		t.Errorf("thread = %q, want %q", got, want)
	}
}
