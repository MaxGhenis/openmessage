package web

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"

	"github.com/maxghenis/openmessage/internal/bridge"
)

func TestGoogleReadTargetAllOrders(t *testing.T) {
	if got := googleReadTarget(nil, "base", nil); got.ID != "" {
		t.Fatalf("target %+v for an empty list", got)
	}
	for n := 1; n <= 5; n++ {
		list := make([]bridge.GoogleReadMessage, n)
		var generate func(int, int)
		generate = func(i, used int) {
			// Every weak ordering has exactly one representation with no gaps
			// between timestamp ranks. All ranks fit in the same millisecond.
			if i < n {
				for rank := range n {
					list[i] = bridge.GoogleReadMessage{ID: string(rune('a' + i)), TimestampUS: 1000 + int64(rank)}
					generate(i+1, used|1<<rank)
				}
				return
			}
			if used&(used+1) != 0 {
				return
			}
			for seen := range 1 << n {
				claims := make(map[string]readReceiptClaim)
				for j, m := range list {
					if seen&(1<<j) != 0 {
						claims[m.ID] = readReceiptClaim{MessageID: m.ID, TimestampMS: 1}
					}
				}
				for mine := range 1 << n {
					for j := range list {
						list[j].FromMe = mine&(1<<j) != 0
					}
					for _, known := range list {
						checkGoogleReadTarget(t, list, known, claims)
					}
				}
			}
		}
		generate(0, 0)
	}
}

func checkGoogleReadTarget(t *testing.T, list []bridge.GoogleReadMessage, known bridge.GoogleReadMessage, claims map[string]readReceiptClaim) {
	// Test each destination independently against every message it would
	// cover, without relying on traversal order or a tie breaker.
	var best int64
	hasStrictlyOlder := slices.ContainsFunc(list, func(m bridge.GoogleReadMessage) bool {
		return m.TimestampUS > 0 && m.TimestampUS < known.TimestampUS
	})
	if hasStrictlyOlder {
		for _, candidate := range list {
			if candidate == known || candidate.FromMe || candidate.TimestampUS < known.TimestampUS {
				continue
			}
			safe := true
			for _, m := range list {
				if _, ok := claims[m.ID]; !ok && !m.FromMe && m != known &&
					known.TimestampUS <= m.TimestampUS && m.TimestampUS <= candidate.TimestampUS {
					safe = false
				}
			}
			if safe {
				best = max(best, candidate.TimestampUS)
			}
		}
	}
	got := googleReadTarget(list, known.ID, claims)
	if got.TimestampUS != best || got == known || got.FromMe || (best > 0 && !slices.Contains(list, got)) || (best == 0 && got.ID != "") {
		t.Fatalf("phone %+v, known %s, claims %v: got %+v, want incoming at %d", list, known.ID, claims, got, best)
	}
}

func TestGoogleReadTargetRequiresReliableOrder(t *testing.T) {
	older := bridge.GoogleReadMessage{ID: "7", TimestampUS: 500}
	known := bridge.GoogleReadMessage{ID: "9", TimestampUS: 2000}
	next := bridge.GoogleReadMessage{ID: "11", TimestampUS: 3000}
	claims := map[string]readReceiptClaim{"11": {MessageID: "v2-11", TimestampMS: 3}}
	for _, test := range []struct {
		name string
		row  bridge.GoogleReadMessage
		want string
	}{
		{"older but higher ID", bridge.GoogleReadMessage{ID: "10", TimestampUS: 1000}, ""},
		{"large whole number", bridge.GoogleReadMessage{ID: "18446744073709551616", TimestampUS: 1000}, ""},
		{"already read", bridge.GoogleReadMessage{ID: "8", TimestampUS: 1000}, "11"},
		{"system", bridge.GoogleReadMessage{ID: "10", TimestampUS: 2500, System: true}, "11"},
		{"outgoing", bridge.GoogleReadMessage{ID: "10", TimestampUS: 1000, FromMe: true}, "11"},
		{"missing timestamp", bridge.GoogleReadMessage{ID: "a"}, ""},
		{"missing ID", bridge.GoogleReadMessage{TimestampUS: 2500}, ""},
	} {
		got := googleReadTarget([]bridge.GoogleReadMessage{next, known, test.row, older}, known.ID, claims)
		if got.ID != test.want {
			t.Errorf("%s: got %q, want %q", test.name, got.ID, test.want)
		}
	}
	next.TimestampUS = 4000
	if got := googleReadTarget([]bridge.GoogleReadMessage{older, known, next}, known.ID, claims); got.ID != "" {
		t.Fatal("an old claim matched a reused ID with a different timestamp")
	}
}

type googleReceiptPhone struct {
	list             []bridge.GoogleReadMessage
	lists            int
	marks            []string
	listErr, markErr error
	onList, onMark   func()
}

func (p *googleReceiptPhone) ListReadMessagesWithClient(ctx context.Context, client any, id string) ([]bridge.GoogleReadMessage, error) {
	p.lists++
	if p.onList != nil {
		p.onList()
	}
	if client != p || id != "c" || ctx.Done() != nil {
		panic("wrong phone, conversation or cancelable list context")
	}
	if p.listErr != nil || len(p.list) == 0 {
		return p.list, p.listErr
	}
	minTS := p.list[0].TimestampUS
	for _, m := range p.list[1:] {
		if m.TimestampUS < minTS {
			minTS = m.TimestampUS
		}
	}
	withOlder := make([]bridge.GoogleReadMessage, 0, len(p.list)+1)
	withOlder = append(withOlder, bridge.GoogleReadMessage{ID: "0", TimestampUS: minTS - 500, FromMe: true})
	withOlder = append(withOlder, p.list...)
	return withOlder, nil
}

func (p *googleReceiptPhone) MarkReadWithClient(ctx context.Context, client any, id, target string) error {
	p.marks = append(p.marks, target)
	if p.onMark != nil {
		p.onMark()
	}
	if client != p || id != "c" || ctx.Done() != nil {
		panic("wrong phone, conversation or cancelable mark context")
	}
	return p.markErr
}

func googleMessages(ids ...string) []bridge.GoogleReadMessage {
	var list []bridge.GoogleReadMessage
	for i, id := range ids {
		list = append(list, bridge.GoogleReadMessage{ID: id, TimestampUS: int64(i+1) * 1000})
	}
	return list
}

func (p *googleReceiptPhone) report(g *GoogleReadReceipts, i int, unread bool) {
	g.Observe(p, &gmproto.Conversation{
		ConversationID: "c", Unread: unread, LatestMessageID: p.list[i].ID, LastMessageTimestamp: p.list[i].TimestampUS,
	})
}

func (p *googleReceiptPhone) claim(g *GoogleReadReceipts, indices ...int) (int, []string) {
	var claims []readReceiptClaim
	for _, i := range indices {
		m := p.list[i]
		claims = append(claims, readReceiptClaim{MessageID: "v2-" + m.ID, SourceID: m.ID, TimestampMS: m.TimestampUS / 1000})
	}
	var done []string
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	sent := g.send(ctx, p, "c", claims, func(id string) { done = append(done, id) })
	return sent, done
}

func TestGooglePhoneOnlyMessageAndRepeatedScroll(t *testing.T) {
	g := NewGoogleReadReceipts()
	p := &googleReceiptPhone{list: googleMessages("base", "lost", "visible")}
	p.report(g, 0, true)
	p.claim(g, 1)
	if p.lists != 0 {
		t.Fatal("asked without a known read")
	}
	p.report(g, 0, false)
	for range 2 {
		sent, done := p.claim(g, 0, 2)
		if sent != 0 || !slices.Equal(done, []string{"v2-base"}) {
			t.Fatalf("sent %d, done %v before lost message was read", sent, done)
		}
		p.report(g, 0, false)
		p.report(g, 2, true)
	}
	if p.lists != 1 || len(p.marks) != 0 {
		t.Fatalf("repeated scroll over a gap: %+v", p)
	}
	p.report(g, 1, false)
	p.report(g, 0, false)
	sent, done := p.claim(g, 2)
	if sent != 1 || !slices.Equal(done, []string{"v2-visible"}) || !slices.Equal(p.marks, []string{"visible"}) {
		t.Fatalf("sent %d, done %v after phone read lost message: %+v", sent, done, p)
	}
	if _, done := p.claim(g, 2); p.lists != 2 || !slices.Equal(done, []string{"v2-visible"}) {
		t.Fatalf("repeated completed claim: %+v, done %v", p, done)
	}
}

func TestGoogleMissingBoundaryAndFailedLookup(t *testing.T) {
	g := NewGoogleReadReceipts()
	p := &googleReceiptPhone{list: googleMessages("1", "2", "3")}
	p.report(g, 0, false)
	all := p.list
	p.list = all[1:]
	p.claim(g, 0)
	if p.lists != 1 || len(p.marks) != 0 {
		t.Fatalf("missing known read: %+v", p)
	}
	p.list, p.listErr = all, errors.New("offline")
	p.claim(g, 2)
	if p.lists != 2 || len(p.marks) != 0 {
		t.Fatalf("failed lookup: %+v", p)
	}
	p.listErr = nil
	sent, done := p.claim(g, 2)
	slices.Sort(done)
	if sent != 2 || !slices.Equal(done, []string{"v2-2", "v2-3"}) || p.lists != 3 || !slices.Equal(p.marks, []string{"3"}) {
		t.Fatalf("retry lost a claim: sent %d, done %v, phone %+v", sent, done, p)
	}
	p.claim(g, 1, 2)
	if p.lists != 3 {
		t.Fatal("a second tab repeated the completed batch and caused a new lookup")
	}
}

func TestGoogleMarkFailures(t *testing.T) {
	for _, test := range []struct {
		name       string
		err        error
		done       bool
		retry      bool
		dropClient bool
	}{
		{"not dispatched", bridge.OpError{Class: bridge.FailureTransient, Dispatch: bridge.DispatchNotCalled}, false, true, false},
		{"uncertain", bridge.OpError{Dispatch: bridge.DispatchUncertain}, true, false, false},
		{"changed", bridge.OpError{Class: bridge.FailureUnsupported, Dispatch: bridge.DispatchNotCalled}, true, false, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			g := NewGoogleReadReceipts()
			p := &googleReceiptPhone{list: googleMessages("1", "2", "3"), markErr: test.err}
			p.report(g, 0, false)
			sent, done := p.claim(g, 1)
			if sent != 0 || (len(done) > 0) != test.done || (g.convs["c"] == nil) != test.dropClient {
				t.Fatalf("failure: sent %d, done %v, state %+v", sent, done, g.convs["c"])
			}
			if test.name == "uncertain" {
				s := g.convs["c"]
				if s == nil || s.known != "1" || s.atUS != 1000 {
					t.Fatalf("uncertain failure changed known read boundary: got %+v, want known=1 atUS=1000", s)
				}
			}
			p.markErr = nil
			sent, _ = p.claim(g, 1)
			if (sent == 1) != test.retry || (len(p.marks) == 2) != test.retry {
				t.Fatalf("retry: sent %d, marks %v", sent, p.marks)
			}
		})
	}
}

func TestGoogleClientReplacementDuringCalls(t *testing.T) {
	for _, when := range []string{"list", "mark"} {
		t.Run(when, func(t *testing.T) {
			g := NewGoogleReadReceipts()
			p := &googleReceiptPhone{list: googleMessages("1", "2", "3")}
			q := &googleReceiptPhone{list: p.list}
			p.report(g, 1, false)
			swap := func() { q.report(g, 0, false) }
			if when == "list" {
				p.onList = swap
			} else {
				p.onMark = swap
			}
			p.claim(g, 2)
			if (len(p.marks) > 0) != (when == "mark") {
				t.Fatalf("wrong dispatches: %v", p.marks)
			}
			q.claim(g, 1)
			if !slices.Equal(q.marks, []string{"2"}) {
				t.Fatalf("old client overwrote the new boundary or leaked claims: %+v", q)
			}
		})
	}
}

func TestGoogleClearsExcessClaims(t *testing.T) {
	g := NewGoogleReadReceipts()
	p := &googleReceiptPhone{list: googleMessages("1", "2", "3")}
	p.report(g, 0, false)
	p.claim(g, 2)
	for i := range 500 {
		g.send(context.Background(), p, "c", []readReceiptClaim{{MessageID: fmt.Sprint("x", i), TimestampMS: 4}}, func(string) {})
	}
	p.claim(g, 1)
	if !slices.Equal(p.marks, []string{"2"}) {
		t.Fatalf("claim survived overflow: %v", p.marks)
	}
}

func TestGoogleWaitingRequestCanCancel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := NewGoogleReadReceipts()
		p := &googleReceiptPhone{list: googleMessages("1", "2", "3")}
		p.report(g, 0, false)
		release := make(chan struct{})
		p.onList = func() { <-release }
		go p.claim(g, 1)
		synctest.Wait()
		ctx, cancel := context.WithCancel(context.Background())
		finished := make(chan struct{})
		go func() {
			defer close(finished)
			g.send(ctx, p, "c", []readReceiptClaim{{MessageID: "3", TimestampMS: 3}}, func(string) {})
		}()
		synctest.Wait()
		cancel()
		<-finished
		close(release)
		synctest.Wait()
		if p.lists != 1 || !slices.Equal(p.marks, []string{"2"}) {
			t.Fatalf("canceled waiter changed active receipt: %+v", p)
		}
	})
}

func TestGoogleReadAdvancesBeyondCompletedTies(t *testing.T) {
	g := NewGoogleReadReceipts()
	p := &googleReceiptPhone{list: googleMessages("1", "2", "3", "4", "5")}
	p.list[0].TimestampUS = p.list[2].TimestampUS
	p.list[1].TimestampUS = p.list[2].TimestampUS
	p.report(g, 0, false)
	sent, done := p.claim(g, 1, 2, 4)
	slices.Sort(done)
	if sent != 2 || !slices.Equal(done, []string{"v2-2", "v2-3"}) {
		t.Fatalf("tied step: sent %d, done %v", sent, done)
	}
	sent, done = p.claim(g, 3)
	slices.Sort(done)
	if sent != 2 || !slices.Equal(done, []string{"v2-4", "v2-5"}) || len(p.marks) != 2 || p.marks[1] != "5" {
		t.Fatalf("after tied step: sent %d, done %v, marks %v", sent, done, p.marks)
	}
}

func TestGoogleLateMessageNeedsItsOwnClaim(t *testing.T) {
	g := NewGoogleReadReceipts()
	p := &googleReceiptPhone{list: googleMessages("10", "9", "11")}
	p.report(g, 1, false)
	p.claim(g, 2)
	if len(p.marks) != 0 {
		t.Fatalf("marked through late arrival: %v", p.marks)
	}
	sent, done := p.claim(g, 0)
	slices.Sort(done)
	if sent != 2 || !slices.Equal(done, []string{"v2-10", "v2-11"}) || !slices.Equal(p.marks, []string{"11"}) {
		t.Fatalf("after seeing late arrival: sent %d, done %v, marks %v", sent, done, p.marks)
	}
}

func TestGoogleStaleClientAtLookupDropsConversation(t *testing.T) {
	g := NewGoogleReadReceipts()
	p := &googleReceiptPhone{list: googleMessages("1", "2", "3")}
	p.report(g, 0, false)
	p.listErr = bridge.OpError{Class: bridge.FailureUnsupported, Dispatch: bridge.DispatchNotCalled}
	p.claim(g, 2)
	p.listErr = nil
	p.claim(g, 1)
	if p.lists != 1 || len(p.marks) != 0 {
		t.Fatalf("reused a stale phone: %+v", p)
	}
	p.report(g, 0, false)
	p.claim(g, 1)
	if !slices.Equal(p.marks, []string{"2"}) {
		t.Fatalf("reused a stale claim: %v", p.marks)
	}
}

func TestGoogleReadConcurrentPhoneConfirmation(t *testing.T) {
	g := NewGoogleReadReceipts()
	p := &googleReceiptPhone{list: googleMessages("1", "2", "3")}
	p.report(g, 0, false)
	p.onMark = func() { p.report(g, 2, false) }
	sent, done := p.claim(g, 1)
	if sent != 1 || !slices.Equal(done, []string{"v2-2"}) {
		t.Fatalf("lost in-flight response: sent %d, done %v", sent, done)
	}
	if sent, done := p.claim(g, 2); sent != 0 || !slices.Equal(done, []string{"v2-3"}) || p.lists != 1 {
		t.Fatalf("rolled back newer phone confirmation: sent %d, done %v, lists %d", sent, done, p.lists)
	}
}

func TestGoogleReadWindowMaySplitATie(t *testing.T) {
	claims := map[string]readReceiptClaim{"next": {MessageID: "next", TimestampMS: 2}}

	// Short page with no message strictly older than known must decline.
	shortList := googleMessages("base", "next")
	if got := googleReadTarget(shortList, "base", claims); got.ID != "" {
		t.Fatalf("short page target %+v even though no message is strictly older than known", got)
	}
	shortWithOlder := append(shortList, bridge.GoogleReadMessage{ID: "prev", TimestampUS: 999, FromMe: true})
	if got := googleReadTarget(shortWithOlder, "base", claims); got.ID != "next" {
		t.Fatalf("short page with older message target %+v, want next", got)
	}

	// Full 50-message page cut at known's timestamp also declines until a strictly older message is present.
	list := googleMessages("base", "next")
	for len(list) < 50 {
		list = append(list, bridge.GoogleReadMessage{ID: fmt.Sprint(len(list)), TimestampUS: 3000, FromMe: true})
	}
	if got := googleReadTarget(list, "base", claims); got.ID != "" {
		t.Fatalf("target %+v even though message 51 could tie the oldest timestamp", got)
	}
	list[49].TimestampUS = 999
	if got := googleReadTarget(list, "base", claims); got.ID != "next" {
		t.Fatalf("target %+v with a complete boundary timestamp", got)
	}
}
