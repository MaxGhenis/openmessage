package app

import (
	"fmt"
	"slices"
	"testing"

	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"
)

// The phone has n new messages, newest first, followed by the m1 that
// reconcileMock seeds in the store before startup.
func startupMessages(n int) []*gmproto.Message {
	var msgs []*gmproto.Message
	for i := n + 1; i >= 1; i-- {
		msgs = append(msgs, makeMsg(fmt.Sprintf("m%d", i), "c1", fmt.Sprint(i), int64(i)*100))
	}
	return msgs
}

func TestStartupBackfillFillsFiftyNewMessagesAboveTheBoundary(t *testing.T) {
	mock, seed := reconcileMock(t)
	msgs := startupMessages(50)
	mock.messages["c1"] = [][]*gmproto.Message{msgs[:30], msgs[30:], {makeMsg("older", "c1", "older", 50)}}
	v2 := hcdNewV2(t)
	ingress := &hcdIngress{sink: v2.sink}
	a, gm, legacyDB := hcdNewApp(t, mock, ingress)
	gm.honorCount = true
	seed(a)

	if err := a.Backfill(); err != nil {
		t.Fatal(err)
	}
	v2.drain(t)
	if len(gm.fetches) != 2 {
		t.Fatalf("startup fetches = %v, want two pages down to m1", gm.fetches)
	}
	legacy := hcdLegacyMessages(t, legacyDB)
	stored := hcdV2Messages(t, v2.inspect)
	_, offers := ingress.snapshot()
	if len(offers) != len(msgs)+1 {
		t.Fatalf("got %d history offers, want one conversation and %d messages", len(offers), len(msgs))
	}
	for i, msg := range msgs {
		id := msg.GetMessageID()
		if _, ok := legacy[id]; !ok || stored[id] == nil {
			t.Errorf("%s missing after startup (legacy=%t, v2=%t)", id, ok, stored[id] != nil)
		}
		if got := offers[len(msgs)-i].MessageID; got != id {
			t.Errorf("oldest-first offer %d = %q, want %q", len(msgs)-i, got, id)
		}
	}

	a.reconcileRecentConversations("listen_recovered")
	if len(gm.fetches) != 3 {
		t.Errorf("fetches = %v, want just one more page on reconcile", gm.fetches)
	}
}

func TestStartupBackfillContinuesWhenRepliesHaveNoCursor(t *testing.T) {
	mock, seed := reconcileMock(t)
	msgs := startupMessages(70)
	for i := 1; i < 70; i += 2 {
		msgs[i].Timestamp = msgs[i-1].Timestamp // The oldest pair on each full page ties.
	}
	msgs[0].Timestamp = 0 // A missing time cannot place this page below m1.
	gm := &idCursorGM{mockGMClient: mock, pageSize: 30, all: msgs}
	a, _, legacyDB := hcdNewApp(t, mock, &hcdIngress{})
	a.gmClient = gm
	seed(a)

	if err := a.Backfill(); err != nil {
		t.Fatal(err)
	}
	if want := []string{"", "m42", "m12"}; !slices.Equal(gm.cursors, want) {
		t.Errorf("request cursors = %q, want %q", gm.cursors, want)
	}
	legacy := hcdLegacyMessages(t, legacyDB)
	for _, msg := range msgs[:70] {
		if _, ok := legacy[msg.GetMessageID()]; !ok {
			t.Errorf("missing %s after startup", msg.GetMessageID())
		}
	}
}

func TestCatchUpBoundaryIgnoresMessagesWithoutATime(t *testing.T) {
	// Google times are microseconds; the store's are milliseconds.
	msg := func(id string, ms int64) *gmproto.Message {
		return &gmproto.Message{MessageID: id, Timestamp: ms * 1000}
	}
	const storedMS, storedID = 5_000, "m5"
	for _, test := range []struct {
		name string
		page []*gmproto.Message
		want bool
	}{
		{"only newer messages", []*gmproto.Message{msg("m7", 7_000), msg("m6", 6_000)}, false},
		{"a message without a time", []*gmproto.Message{msg("m7", 7_000), msg("m0", 0)}, false},
		{"an older message", []*gmproto.Message{msg("m6", 6_000), msg("m4", 4_000)}, true},
		{"the stored message", []*gmproto.Message{msg("m6", 6_000), msg(storedID, storedMS)}, true},
	} {
		if got := reconcileBatchReachedLocalBoundary(test.page, storedMS, storedID); got != test.want {
			t.Errorf("%s: reached = %v, want %v", test.name, got, test.want)
		}
	}
}
