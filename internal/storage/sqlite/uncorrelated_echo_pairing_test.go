package sqlite

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"testing"
	"testing/quick"
	"time"
)

// TestPairEchoesFindsEveryTrueEchoProperty generates sends at least 2 s
// apart, each echo received 0.3 s before to 1 s after its send went out (the
// live store shows 0.28-0.79 s after; "before" covers a frame that outruns
// the transport's answer), some echoes missing, plus identical texts typed on
// the phone at least 30 s from every send. For any such input, in any input
// order, pairEchoes returns exactly the true pairs: no phone text is taken for
// an echo, no send takes another's echo, no pairs cross, and every pair beats
// leaving its send and echo unpaired.
//
// Closer than that, the input is ambiguous, not the rule: when two identical
// texts go out a second apart and the first one's echo never arrives, the
// lone echo fits either send. Either answer shows the same two messages.
func TestPairEchoesFindsEveryTrueEchoProperty(t *testing.T) {
	check := func(seed int64) bool {
		r := rand.New(rand.NewSource(seed))
		var intents []echoIntent
		var echoes []echoCandidate
		truth := map[string]string{}
		var sendTimes []int64
		at := int64(0)
		for i, n := 0, 1+r.Intn(8); i < n; i++ {
			at += 2000 + int64(r.Intn(60_000))
			id := fmt.Sprintf("req-%d", i)
			intents = append(intents, echoIntent{transportRequestID: id, sentAtMS: at})
			sendTimes = append(sendTimes, at)
			if r.Intn(5) == 0 {
				continue // this send's echo has not arrived
			}
			echo := fmt.Sprintf("echo-%d", i)
			echoes = append(echoes, echoCandidate{remoteMessageID: echo, seenAtMS: at - 300 + int64(r.Intn(1300))})
			truth[id] = echo
		}
		for k, n := 0, r.Intn(4); k < n; k++ {
			stamp := int64(r.Intn(int(at + 120_000)))
			far := true
			for _, s := range sendTimes {
				if d := stamp - s; d > -30_000 && d < 30_000 {
					far = false
				}
			}
			if far {
				echoes = append(echoes, echoCandidate{remoteMessageID: fmt.Sprintf("phone-%d", k), seenAtMS: stamp})
			}
		}
		r.Shuffle(len(intents), func(i, j int) { intents[i], intents[j] = intents[j], intents[i] })
		r.Shuffle(len(echoes), func(i, j int) { echoes[i], echoes[j] = echoes[j], echoes[i] })

		pairs := pairEchoes(intents, echoes)
		got := map[string]string{}
		var last *echoPair
		for i := range pairs {
			p := pairs[i]
			got[p.intent.transportRequestID] = p.echo.remoteMessageID
			if c, ok := echoPairCost(p.intent, p.echo); !ok || c >= 2*echoUnpairedCost {
				t.Logf("pair that leaving both unpaired beats: %+v (cost %d)", p, c)
				return false
			}
			if last != nil && (p.intent.sentAtMS < last.intent.sentAtMS || p.echo.seenAtMS < last.echo.seenAtMS) {
				t.Logf("pairs cross: %+v then %+v", *last, p)
				return false
			}
			last = &pairs[i]
		}
		if len(got) != len(truth) {
			t.Logf("seed %d: got %v, want %v", seed, got, truth)
			return false
		}
		for id, echo := range truth {
			if got[id] != echo {
				t.Logf("seed %d: %s paired with %q, want %q (got %v)", seed, id, got[id], echo, got)
				return false
			}
		}
		return true
	}
	if err := quick.Check(check, &quick.Config{MaxCount: 20_000}); err != nil {
		t.Fatal(err)
	}
}

func TestPairEchoesTwoIdenticalTextsASecondApart(t *testing.T) {
	// The case closest-first gets wrong: each send is nearer the other's echo.
	intents := []echoIntent{{transportRequestID: "a", sentAtMS: 32_000}, {transportRequestID: "b", sentAtMS: 33_000}}
	echoes := []echoCandidate{{remoteMessageID: "echo-a", seenAtMS: 32_780}, {remoteMessageID: "echo-b", seenAtMS: 33_300}}
	pairs := pairEchoes(intents, echoes)
	if len(pairs) != 2 || pairs[0].echo.remoteMessageID != "echo-a" || pairs[1].echo.remoteMessageID != "echo-b" {
		t.Fatalf("pairs = %+v, want a->echo-a, b->echo-b", pairs)
	}
}

// A send whose echo never arrived, the next send's echo, and the same words
// typed on the phone a few seconds later: summed linear distance (5.4 s +
// 7 s) is less than leaving two items unpaired, so a linear cost shifts every
// pair by one. The squared cost does not.
func TestPairEchoesDoesNotShiftPastAMissingEcho(t *testing.T) {
	intents := []echoIntent{{transportRequestID: "no-echo", sentAtMS: 0}, {transportRequestID: "next", sentAtMS: 5_000}}
	echoes := []echoCandidate{{remoteMessageID: "echo-next", seenAtMS: 5_400}, {remoteMessageID: "phone", seenAtMS: 12_000}}
	pairs := pairEchoes(intents, echoes)
	if len(pairs) != 1 || pairs[0].intent.transportRequestID != "next" || pairs[0].echo.remoteMessageID != "echo-next" {
		t.Fatalf("pairs = %+v, want only next->echo-next", pairs)
	}
}

func TestEchoPairCostBounds(t *testing.T) {
	for _, tc := range []struct {
		lagMS    int64
		pairable bool // beats leaving both unpaired
	}{
		{-6_000, false}, {-5_000, true}, {-300, true}, {500, true}, {800, true}, {6_000, true}, {6_500, false}, {30_000, false}, {120_000, false},
		// Weeks apart: the squared lag must not overflow into a cheap pair.
		{30 * 24 * 3600 * 1000, false}, {-30 * 24 * 3600 * 1000, false}, {math.MaxInt64 / 2, false},
	} {
		c, ok := echoPairCost(echoIntent{transportRequestID: "s", sentAtMS: 1_000_000}, echoCandidate{remoteMessageID: "e", seenAtMS: 1_000_000 + tc.lagMS})
		if got := ok && c < 2*echoUnpairedCost; got != tc.pairable {
			t.Errorf("lag %d ms: cost %d (ok=%v), pairable=%v, want %v", tc.lagMS, c, ok, got, tc.pairable)
		}
	}
}

// Sol r1 P2-1: an image's echo carries an attachment and no text, and so does
// an attachment of any kind sent from the phone. A send's media is never
// paired with an echo of another kind (by top-level MIME type), however well
// its timing fits. The phone may re-encode an image (PNG to JPEG), and a type
// it does not know (octet-stream, or none) is compatible with any.
func TestEchoPairCostRefusesAnotherMediaKind(t *testing.T) {
	for _, tc := range []struct {
		sent, echoed string
		ok           bool
	}{
		{"image/png", "image/jpeg", true},
		{"image/png", "IMAGE/JPEG; x=1", true},
		{"image/png", "audio/amr", false},
		{"video/mp4", "image/jpeg", false},
		{"application/octet-stream", "audio/amr", true},
		{"image/png", "application/octet-stream", true},
		{"", "", true},
	} {
		_, ok := echoPairCost(
			echoIntent{transportRequestID: "s", sentAtMS: 1_000_000, class: mediaClass(tc.sent)},
			echoCandidate{remoteMessageID: "e", seenAtMS: 1_000_500, class: mediaClass(tc.echoed)},
		)
		if ok != tc.ok {
			t.Errorf("send %q, echo %q: pairable=%v, want %v", tc.sent, tc.echoed, ok, tc.ok)
		}
	}

	// A voice note sent from the phone fits the image send's timing better
	// than the image's own echo; it is skipped.
	intents := []echoIntent{{transportRequestID: "image", sentAtMS: 0, class: mediaClass("image/png")}}
	echoes := []echoCandidate{
		{remoteMessageID: "voice", seenAtMS: 500, class: mediaClass("audio/amr")},
		{remoteMessageID: "echo", seenAtMS: 900, class: mediaClass("image/jpeg")},
	}
	pairs := pairEchoes(intents, echoes)
	if len(pairs) != 1 || pairs[0].echo.remoteMessageID != "echo" {
		t.Fatalf("pairs = %+v, want only image->echo", pairs)
	}
}

func TestUpsertMessageMonotonicLegacySendStatus(t *testing.T) {
	ctx := context.Background()
	store := openIdentityGraphTestStore(t)
	if _, err := store.db.ExecContext(ctx, `INSERT INTO accounts (account_id, bridge_key, created_at_ms, updated_at_ms) VALUES ('acct', 'google_messages', 1, 1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `INSERT INTO conversations (conversation_id, account_id, remote_conversation_id, kind, created_at_ms, updated_at_ms) VALUES ('conv', 'acct', 'remote-conv', 'direct', 1, 1)`); err != nil {
		t.Fatal(err)
	}
	msgs, err := NewMessageRepository(store, func() time.Time { return time.UnixMilli(1000) })
	if err != nil {
		t.Fatalf("NewMessageRepository(): %v", err)
	}
	delivered := "OUTGOING_DELIVERED"
	if err := msgs.ImportMessage(ctx, MessageProjection{Message: Message{
		MessageID:        "msg-mono-1",
		ConversationID:   "conv",
		AccountID:        "acct",
		RemoteMessageID:  "remote-mono-1",
		Direction:        MessageDirectionOutgoing,
		Body:             "delivered first",
		LegacySendStatus: &delivered,
		State:            MessageStateActive,
		OccurredAtMS:     1000,
	}}); err != nil {
		t.Fatalf("ImportMessage(delivered): %v", err)
	}
	sending := "OUTGOING_SENDING"
	if err := msgs.ImportMessage(ctx, MessageProjection{Message: Message{
		MessageID:        "msg-mono-1",
		ConversationID:   "conv",
		AccountID:        "acct",
		RemoteMessageID:  "remote-mono-1",
		Direction:        MessageDirectionOutgoing,
		Body:             "delivered first",
		LegacySendStatus: &sending,
		State:            MessageStateActive,
		OccurredAtMS:     1000,
	}}); err != nil {
		t.Fatalf("ImportMessage(delayed sending): %v", err)
	}
	got, err := msgs.GetMessageByRemote(ctx, "acct", "conv", "remote-mono-1")
	if err != nil {
		t.Fatalf("GetMessageByRemote(): %v", err)
	}
	if got.LegacySendStatus == nil || *got.LegacySendStatus != delivered {
		t.Fatalf("LegacySendStatus = %v, want %q preserved over delayed sending", got.LegacySendStatus, delivered)
	}

	// Delivered must also never regress to terminal failure.
	failed := "OUTGOING_FAILED_GENERIC"
	if err := msgs.ImportMessage(ctx, MessageProjection{Message: Message{
		MessageID:        "msg-mono-1",
		ConversationID:   "conv",
		AccountID:        "acct",
		RemoteMessageID:  "remote-mono-1",
		Direction:        MessageDirectionOutgoing,
		Body:             "delivered first",
		LegacySendStatus: &failed,
		State:            MessageStateActive,
		OccurredAtMS:     1000,
	}}); err != nil {
		t.Fatalf("ImportMessage(late failed): %v", err)
	}
	got, err = msgs.GetMessageByRemote(ctx, "acct", "conv", "remote-mono-1")
	if err != nil {
		t.Fatalf("GetMessageByRemote(): %v", err)
	}
	if got.LegacySendStatus == nil || *got.LegacySendStatus != delivered {
		t.Fatalf("LegacySendStatus = %v, want %q preserved over late failure", got.LegacySendStatus, delivered)
	}

	// Genuine retry (OUTGOING_AWAITING_RETRY) must advance a previously failed row.
	if err := msgs.ImportMessage(ctx, MessageProjection{Message: Message{
		MessageID:        "msg-mono-2",
		ConversationID:   "conv",
		AccountID:        "acct",
		RemoteMessageID:  "remote-mono-2",
		Direction:        MessageDirectionOutgoing,
		Body:             "failed then retried",
		LegacySendStatus: &failed,
		State:            MessageStateActive,
		OccurredAtMS:     2000,
	}}); err != nil {
		t.Fatalf("ImportMessage(failed): %v", err)
	}
	retrying := "OUTGOING_AWAITING_RETRY"
	if err := msgs.ImportMessage(ctx, MessageProjection{Message: Message{
		MessageID:        "msg-mono-2",
		ConversationID:   "conv",
		AccountID:        "acct",
		RemoteMessageID:  "remote-mono-2",
		Direction:        MessageDirectionOutgoing,
		Body:             "failed then retried",
		LegacySendStatus: &retrying,
		State:            MessageStateActive,
		OccurredAtMS:     2000,
	}}); err != nil {
		t.Fatalf("ImportMessage(awaiting retry): %v", err)
	}
	gotRetry, err := msgs.GetMessageByRemote(ctx, "acct", "conv", "remote-mono-2")
	if err != nil {
		t.Fatalf("GetMessageByRemote(retry): %v", err)
	}
	if gotRetry.LegacySendStatus == nil || *gotRetry.LegacySendStatus != retrying {
		t.Fatalf("LegacySendStatus = %v, want %q after genuine retry", gotRetry.LegacySendStatus, retrying)
	}

	// Out-of-order delayed older retry (UpdatedAtMS=1000) must not overwrite newer failure (UpdatedAtMS=2000).
	if err := msgs.ImportMessage(ctx, MessageProjection{Message: Message{
		MessageID:        "msg-mono-ooo",
		ConversationID:   "conv",
		AccountID:        "acct",
		RemoteMessageID:  "remote-mono-ooo",
		Direction:        MessageDirectionOutgoing,
		Body:             "ooo status",
		LegacySendStatus: &failed,
		State:            MessageStateActive,
		OccurredAtMS:     2000,
		UpdatedAtMS:      2000,
	}}); err != nil {
		t.Fatalf("ImportMessage(newer failed): %v", err)
	}
	if err := msgs.ImportMessage(ctx, MessageProjection{Message: Message{
		MessageID:        "msg-mono-ooo",
		ConversationID:   "conv",
		AccountID:        "acct",
		RemoteMessageID:  "remote-mono-ooo",
		Direction:        MessageDirectionOutgoing,
		Body:             "ooo status",
		LegacySendStatus: &retrying,
		State:            MessageStateActive,
		OccurredAtMS:     2000,
		UpdatedAtMS:      1000,
	}}); err != nil {
		t.Fatalf("ImportMessage(older delayed retry): %v", err)
	}
	gotOOO, err := msgs.GetMessageByRemote(ctx, "acct", "conv", "remote-mono-ooo")
	if err != nil {
		t.Fatalf("GetMessageByRemote(ooo): %v", err)
	}
	if gotOOO.LegacySendStatus == nil || *gotOOO.LegacySendStatus != failed {
		t.Fatalf("LegacySendStatus = %v, want %q preserved over older delayed retry", gotOOO.LegacySendStatus, failed)
	}

	// PreserveHistoricalSendStatus must be scoped to message_id so another thread sharing remote_message_id is untouched.
	if _, err := store.db.ExecContext(ctx, `INSERT INTO conversations (conversation_id, account_id, remote_conversation_id, kind, created_at_ms, updated_at_ms) VALUES ('conv-other', 'acct', 'remote-conv-other', 'direct', 1, 1)`); err != nil {
		t.Fatal(err)
	}
	if err := msgs.ImportMessage(ctx, MessageProjection{Message: Message{
		MessageID:        "msg-shared-b",
		ConversationID:   "conv-other",
		AccountID:        "acct",
		RemoteMessageID:  "remote-mono-ooo",
		Direction:        MessageDirectionOutgoing,
		Body:             "shared remote id in B",
		LegacySendStatus: &failed,
		State:            MessageStateActive,
		OccurredAtMS:     3000,
	}}); err != nil {
		t.Fatalf("ImportMessage(conv-other): %v", err)
	}
	if err := msgs.PreserveHistoricalSendStatus(ctx, "msg-mono-ooo", delivered, 4000); err != nil {
		t.Fatalf("PreserveHistoricalSendStatus(): %v", err)
	}
	gotA, _ := msgs.GetMessage(ctx, "msg-mono-ooo")
	gotB, _ := msgs.GetMessage(ctx, "msg-shared-b")
	if gotA.LegacySendStatus == nil || *gotA.LegacySendStatus != delivered {
		t.Fatalf("conv A LegacySendStatus = %v, want %q", gotA.LegacySendStatus, delivered)
	}
	if gotB.LegacySendStatus == nil || *gotB.LegacySendStatus != failed {
		t.Fatalf("conv B LegacySendStatus = %v, want %q untouched", gotB.LegacySendStatus, failed)
	}
}

func TestEvidenceOrderingWithAdvancingClockAndHeuristicProvenance(t *testing.T) {
	ctx := context.Background()
	store := openIdentityGraphTestStore(t)

	now := int64(5000)
	clock := func() time.Time { return time.UnixMilli(now) }
	msgs, err := NewMessageRepository(store, clock)
	if err != nil {
		t.Fatalf("NewMessageRepository(): %v", err)
	}
	outbox, err := NewOutboxRepository(store, clock)
	if err != nil {
		t.Fatalf("NewOutboxRepository(): %v", err)
	}

	if _, err := store.db.ExecContext(ctx, `INSERT INTO accounts (account_id, bridge_key, created_at_ms, updated_at_ms) VALUES ('acct', 'google_messages', 1, 1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `INSERT INTO conversations (conversation_id, account_id, remote_conversation_id, kind, created_at_ms, updated_at_ms) VALUES ('conv', 'acct', 'remote-conv', 'direct', 1, 1)`); err != nil {
		t.Fatal(err)
	}

	// Advancing clock: newer failure (evidence=2000, now=5000) must not be overwritten by older retry (evidence=1000, now=6000).
	failed := "OUTGOING_FAILED"
	retrying := "OUTGOING_AWAITING_RETRY"
	if err := msgs.ImportMessage(ctx, MessageProjection{Message: Message{
		MessageID:        "msg-adv-1",
		ConversationID:   "conv",
		AccountID:        "acct",
		RemoteMessageID:  "rem-adv-1",
		Direction:        MessageDirectionOutgoing,
		Body:             "advancing clock",
		LegacySendStatus: &failed,
		State:            MessageStateActive,
		OccurredAtMS:     2000,
		UpdatedAtMS:      2000,
	}}); err != nil {
		t.Fatalf("ImportMessage(failed): %v", err)
	}
	now = 6000
	if err := msgs.ImportMessage(ctx, MessageProjection{Message: Message{
		MessageID:        "msg-adv-1",
		ConversationID:   "conv",
		AccountID:        "acct",
		RemoteMessageID:  "rem-adv-1",
		Direction:        MessageDirectionOutgoing,
		Body:             "advancing clock",
		LegacySendStatus: &retrying,
		State:            MessageStateActive,
		OccurredAtMS:     2000,
		UpdatedAtMS:      1000,
	}}); err != nil {
		t.Fatalf("ImportMessage(older retry): %v", err)
	}
	got, err := msgs.GetMessageByRemote(ctx, "acct", "conv", "rem-adv-1")
	if err != nil {
		t.Fatal(err)
	}
	if got.LegacySendStatus == nil || *got.LegacySendStatus != failed {
		t.Fatalf("LegacySendStatus = %v, want %q preserved over older retry with advancing clock", got.LegacySendStatus, failed)
	}

	// MarkStoreFailed preserves permanent result_remote_id bound during dispatching CorrelateOnly.
	if _, err := store.db.ExecContext(ctx, `
		INSERT INTO messages (message_id, conversation_id, account_id, remote_message_id, direction, body, state, occurred_at_ms, created_at_ms, updated_at_ms)
		VALUES ('msg-disp-1', 'conv', 'acct', 'req-disp-1', 'outgoing', 'hello', 'active', 6000, 6000, 6000)
	`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `
		INSERT INTO outbox (outbox_id, account_id, conversation_id, kind, transport_request_id, idempotency_key, payload_hash, operation, local_message_id, state, attempt_count, scheduled_for_ms, lease_owner, lease_token, lease_expires_at_ms, transport_called_at_ms, created_at_ms, updated_at_ms)
		VALUES ('ob-disp-1', 'acct', 'conv', 'media', 'req-disp-1', 'idem-disp-1', 'hash-disp-1', 'send_media', 'msg-disp-1', 'dispatching', 1, 6000, 'worker-1', 'lease-1', 60000, 6000, 6000, 6000)
	`); err != nil {
		t.Fatal(err)
	}
	outcome, err := outbox.ReconcileConfirm(ctx, ReconcileRequest{
		AccountID:          "acct",
		TransportRequestID: "req-disp-1",
		ResultRemoteID:     "perm-disp-1",
		CorrelateOnly:      true,
		Heuristic:          true,
	})
	if err != nil || outcome != ReconcileOutcomeEnriched {
		t.Fatalf("ReconcileConfirm(dispatching CorrelateOnly) = (%q, %v), want (enriched, nil)", outcome, err)
	}
	if err := outbox.MarkStoreFailed(ctx, "ob-disp-1", "lease-1", "tmp-transport-1", "confirm failed"); err != nil {
		t.Fatalf("MarkStoreFailed: %v", err)
	}
	var resRemoteID string
	var heur int
	if err := store.db.QueryRowContext(ctx, `SELECT result_remote_id, heuristic_echo FROM outbox WHERE outbox_id = 'ob-disp-1'`).Scan(&resRemoteID, &heur); err != nil {
		t.Fatal(err)
	}
	if resRemoteID != "perm-disp-1" || heur != 1 {
		t.Fatalf("got (result_remote_id=%q, heuristic_echo=%d), want (perm-disp-1, 1)", resRemoteID, heur)
	}

	// CorrelateOnly on OutboxUncertain persists heuristic_echo and ConfirmBoundUncertain preserves it.
	if _, err := store.db.ExecContext(ctx, `
		INSERT INTO messages (message_id, conversation_id, account_id, remote_message_id, direction, body, state, occurred_at_ms, created_at_ms, updated_at_ms)
		VALUES ('msg-unc-1', 'conv', 'acct', 'req-unc-1', 'outgoing', '', 'active', 6000, 6000, 6000)
	`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `
		INSERT INTO outbox (outbox_id, account_id, conversation_id, kind, transport_request_id, idempotency_key, payload_hash, operation, local_message_id, state, attempt_count, scheduled_for_ms, created_at_ms, updated_at_ms)
		VALUES ('ob-unc-1', 'acct', 'conv', 'media', 'req-unc-1', 'idem-unc-1', 'hash-unc-1', 'send_media', 'msg-unc-1', 'uncertain', 1, 6000, 6000, 6000)
	`); err != nil {
		t.Fatal(err)
	}
	outcome, err = outbox.ReconcileConfirm(ctx, ReconcileRequest{
		AccountID:          "acct",
		TransportRequestID: "req-unc-1",
		ResultRemoteID:     "perm-unc-1",
		CorrelateOnly:      true,
		Heuristic:          true,
	})
	if err != nil || outcome != ReconcileOutcomeEnriched {
		t.Fatalf("ReconcileConfirm(uncertain CorrelateOnly) = (%q, %v), want (enriched, nil)", outcome, err)
	}
	outcome, err = outbox.ConfirmBoundUncertain(ctx, UncorrelatedEchoRequest{
		AccountID:            "acct",
		RemoteConversationID: "remote-conv",
		RemoteMessageID:      "perm-unc-1",
		Status:               "OUTGOING_DELIVERED",
		OccurredAtMS:         6500,
		SeenAtMS:             6500,
	})
	if err != nil || outcome != ReconcileOutcomeReconciled {
		t.Fatalf("ConfirmBoundUncertain = (%q, %v), want (reconciled, nil)", outcome, err)
	}
	var uncState string
	if err := store.db.QueryRowContext(ctx, `SELECT state, result_remote_id, heuristic_echo FROM outbox WHERE outbox_id = 'ob-unc-1'`).Scan(&uncState, &resRemoteID, &heur); err != nil {
		t.Fatal(err)
	}
	if uncState != "confirmed" || resRemoteID != "perm-unc-1" || heur != 1 {
		t.Fatalf("got (state=%q, result_remote_id=%q, heuristic_echo=%d), want (confirmed, perm-unc-1, 1)", uncState, resRemoteID, heur)
	}
}

func TestRound15EchoProvenanceDispatchAndReplay(t *testing.T) {
	ctx := context.Background()
	store := openIdentityGraphTestStore(t)

	now := int64(7000)
	clock := func() time.Time { return time.UnixMilli(now) }
	msgs, err := NewMessageRepository(store, clock)
	if err != nil {
		t.Fatalf("NewMessageRepository(): %v", err)
	}
	outbox, err := NewOutboxRepository(store, clock)
	if err != nil {
		t.Fatalf("NewOutboxRepository(): %v", err)
	}

	if _, err := store.db.ExecContext(ctx, `INSERT INTO accounts (account_id, bridge_key, created_at_ms, updated_at_ms) VALUES ('acct', 'google_messages', 1, 1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `INSERT INTO conversations (conversation_id, account_id, remote_conversation_id, kind, created_at_ms, updated_at_ms) VALUES ('conv', 'acct', 'remote-conv', 'direct', 1, 1)`); err != nil {
		t.Fatal(err)
	}

	// 1. P0 #1: contentless OUTGOING_SENDING frame must not erase outgoing text or reply target.
	replyTarget := "parent-1"
	sendingStatus := "OUTGOING_SENDING"
	if _, err := store.db.ExecContext(ctx, `
		INSERT INTO messages (message_id, conversation_id, account_id, remote_message_id, direction, body, reply_to_remote_id, state, occurred_at_ms, created_at_ms, updated_at_ms)
		VALUES ('msg-text-keep', 'conv', 'acct', 'perm-text-keep', 'outgoing', 'important text', ?, 'active', 7000, 7000, 7000)
	`, replyTarget); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `
		INSERT INTO outbox (outbox_id, account_id, conversation_id, kind, transport_request_id, idempotency_key, payload_hash, operation, local_message_id, result_remote_id, state, attempt_count, scheduled_for_ms, lease_owner, lease_token, lease_expires_at_ms, created_at_ms, updated_at_ms)
		VALUES ('ob-text-keep', 'acct', 'conv', 'text', 'req-text-keep', 'idem-text-keep', 'hash-tk', 'send_text', 'msg-text-keep', 'perm-text-keep', 'dispatching', 1, 7000, 'w', 'l-tk', 60000, 7000, 7000)
	`); err != nil {
		t.Fatal(err)
	}
	if err := msgs.ImportMessage(ctx, MessageProjection{Message: Message{
		MessageID:        "msg-status-only",
		ConversationID:   "conv",
		AccountID:        "acct",
		RemoteMessageID:  "perm-text-keep",
		Direction:        MessageDirectionOutgoing,
		Body:             "",
		LegacySendStatus: &sendingStatus,
		State:            MessageStateActive,
		OccurredAtMS:     7000,
		UpdatedAtMS:      7100,
	}}); err != nil {
		t.Fatalf("ImportMessage(contentless sending): %v", err)
	}
	kept, err := msgs.GetMessage(ctx, "msg-text-keep")
	if err != nil {
		t.Fatal(err)
	}
	if kept.Body != "important text" || kept.ReplyToRemoteID == nil || *kept.ReplyToRemoteID != replyTarget {
		t.Fatalf("kept = (%q, %v), want body=%q reply=%q", kept.Body, kept.ReplyToRemoteID, "important text", replyTarget)
	}

	// 2. P1 #3: store-failure repair preserves heuristic_echo=1.
	if _, err := store.db.ExecContext(ctx, `
		INSERT INTO messages (message_id, conversation_id, account_id, remote_message_id, direction, body, state, occurred_at_ms, created_at_ms, updated_at_ms)
		VALUES ('msg-sf-1', 'conv', 'acct', 'perm-sf-1', 'outgoing', '', 'active', 7000, 7000, 7000)
	`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `
		INSERT INTO outbox (outbox_id, account_id, conversation_id, kind, transport_request_id, idempotency_key, payload_hash, operation, local_message_id, result_remote_id, heuristic_echo, state, attempt_count, scheduled_for_ms, created_at_ms, updated_at_ms)
		VALUES ('ob-sf-1', 'acct', 'conv', 'media', 'req-sf-1', 'idem-sf-1', 'hash-sf', 'send_media', 'msg-sf-1', 'perm-sf-1', 1, 'store_failed', 1, 7000, 7000, 7000)
	`); err != nil {
		t.Fatal(err)
	}
	outcome, err := outbox.ReconcileConfirm(ctx, ReconcileRequest{
		AccountID:          "acct",
		TransportRequestID: "req-sf-1",
		ResultRemoteID:     "perm-sf-1",
	})
	if err != nil || outcome != ReconcileOutcomeReconciled {
		t.Fatalf("ReconcileConfirm(store_failed repair) = (%q, %v), want (reconciled, nil)", outcome, err)
	}
	var heur int
	if err := store.db.QueryRowContext(ctx, `SELECT heuristic_echo FROM outbox WHERE outbox_id = 'ob-sf-1'`).Scan(&heur); err != nil {
		t.Fatal(err)
	}
	if heur != 1 {
		t.Fatalf("store_failed repair heuristic_echo = %d, want 1 preserved", heur)
	}

	// 3. P1 #4(b): caption-first heuristic split preserves heuristic_echo=1 when image later confirms.
	if _, err := store.db.ExecContext(ctx, `
		INSERT INTO messages (message_id, conversation_id, account_id, remote_message_id, direction, body, state, occurred_at_ms, created_at_ms, updated_at_ms)
		VALUES ('msg-capfirst-1', 'conv', 'acct', 'req-capfirst-1', 'outgoing', 'cap text', 'active', 7000, 7000, 7000)
	`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `
		INSERT INTO outbox (outbox_id, account_id, conversation_id, kind, transport_request_id, idempotency_key, payload_hash, operation, local_message_id, state, attempt_count, scheduled_for_ms, created_at_ms, updated_at_ms)
		VALUES ('ob-capfirst-1', 'acct', 'conv', 'media', 'req-capfirst-1', 'idem-capfirst-1', 'hash-cf', 'send_media', 'msg-capfirst-1', 'uncertain', 1, 7000, 7000, 7000)
	`); err != nil {
		t.Fatal(err)
	}
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	applied, err := outbox.splitCaptionTx(ctx, tx, 7100, "ob-capfirst-1", "msg-capfirst-1", "cap text", "cap-echo-1", true)
	if err != nil || !applied {
		tx.Rollback()
		t.Fatalf("splitCaptionTx = (%v, %v), want (true, nil)", applied, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := outbox.ReconcileConfirm(ctx, ReconcileRequest{
		AccountID:          "acct",
		TransportRequestID: "req-capfirst-1",
		ResultRemoteID:     "img-exact-1",
	}); err != nil {
		t.Fatal(err)
	}
	var capHeur int
	if err := store.db.QueryRowContext(ctx, `SELECT caption_heuristic FROM outbox WHERE outbox_id = 'ob-capfirst-1'`).Scan(&capHeur); err != nil {
		t.Fatal(err)
	}
	if capHeur != 1 {
		t.Fatalf("caption-first caption_heuristic = %d, want 1 preserved", capHeur)
	}
	capDeliv, ok, err := outbox.LatestDeliveryForLocalMessage(ctx, "acct", "msg-capfirst-1")
	if err != nil || !ok || !capDeliv.HeuristicEcho {
		t.Fatalf("LatestDeliveryForLocalMessage(caption-first) = (%+v, %v, %v), want HeuristicEcho=true", capDeliv, ok, err)
	}

	// 4. P1 #5: MarkUncertain promotes already-delivered bound message to confirmed.
	if _, err := store.db.ExecContext(ctx, `
		INSERT INTO messages (message_id, conversation_id, account_id, remote_message_id, direction, body, legacy_send_status, legacy_send_status_at_ms, state, occurred_at_ms, created_at_ms, updated_at_ms)
		VALUES ('msg-deliv-disp', 'conv', 'acct', 'perm-deliv-disp', 'outgoing', 'hi', 'OUTGOING_DELIVERED', 7200, 'active', 7000, 7000, 7200)
	`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `
		INSERT INTO outbox (outbox_id, account_id, conversation_id, kind, transport_request_id, idempotency_key, payload_hash, operation, local_message_id, result_remote_id, state, attempt_count, scheduled_for_ms, lease_owner, lease_token, lease_expires_at_ms, transport_called_at_ms, created_at_ms, updated_at_ms)
		VALUES ('ob-deliv-disp', 'acct', 'conv', 'text', 'req-deliv-disp', 'idem-deliv-disp', 'hash-dd', 'send_text', 'msg-deliv-disp', 'perm-deliv-disp', 'dispatching', 1, 7000, 'w', 'l-dd', 60000, 7000, 7000, 7000)
	`); err != nil {
		t.Fatal(err)
	}
	if err := outbox.MarkUncertain(ctx, "ob-deliv-disp", "l-dd", "timeout", "transport_timeout", "timed out"); err != nil {
		t.Fatalf("MarkUncertain: %v", err)
	}
	var ddState string
	if err := store.db.QueryRowContext(ctx, `SELECT state FROM outbox WHERE outbox_id = 'ob-deliv-disp'`).Scan(&ddState); err != nil {
		t.Fatal(err)
	}
	if ddState != "confirmed" {
		t.Fatalf("ob-deliv-disp state = %q, want confirmed", ddState)
	}

	// 5. P1 #6: Conflicting permanent IDs (A -> B) repoint localMessage from A to B.
	if _, err := store.db.ExecContext(ctx, `
		INSERT INTO messages (message_id, conversation_id, account_id, remote_message_id, direction, body, state, occurred_at_ms, created_at_ms, updated_at_ms)
		VALUES ('msg-conflict-1', 'conv', 'acct', 'perm-A', 'outgoing', 'hi', 'active', 7000, 7000, 7000)
	`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `
		INSERT INTO outbox (outbox_id, account_id, conversation_id, kind, transport_request_id, idempotency_key, payload_hash, operation, local_message_id, result_remote_id, state, attempt_count, scheduled_for_ms, created_at_ms, updated_at_ms)
		VALUES ('ob-conflict-1', 'acct', 'conv', 'text', 'req-conflict-1', 'idem-conflict-1', 'hash-c1', 'send_text', 'msg-conflict-1', 'perm-A', 'uncertain', 1, 7000, 7000, 7000)
	`); err != nil {
		t.Fatal(err)
	}
	if _, err := outbox.ReconcileConfirm(ctx, ReconcileRequest{
		AccountID:          "acct",
		TransportRequestID: "req-conflict-1",
		ResultRemoteID:     "perm-B",
	}); err != nil {
		t.Fatalf("ReconcileConfirm(perm-B): %v", err)
	}
	repointed, err := msgs.GetMessage(ctx, "msg-conflict-1")
	if err != nil {
		t.Fatal(err)
	}
	if repointed.RemoteMessageID != "perm-B" {
		t.Fatalf("repointed.RemoteMessageID = %q, want perm-B", repointed.RemoteMessageID)
	}
}

func TestRound16BindingsMigrationAndReplyPreservation(t *testing.T) {
	ctx := context.Background()
	store := openIdentityGraphTestStore(t)

	now := int64(8000)
	clock := func() time.Time { return time.UnixMilli(now) }
	msgs, err := NewMessageRepository(store, clock)
	if err != nil {
		t.Fatalf("NewMessageRepository(): %v", err)
	}
	outbox, err := NewOutboxRepository(store, clock)
	if err != nil {
		t.Fatalf("NewOutboxRepository(): %v", err)
	}

	if _, err := store.db.ExecContext(ctx, `INSERT INTO accounts (account_id, bridge_key, created_at_ms, updated_at_ms) VALUES ('acct', 'google_messages', 1, 1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `INSERT INTO conversations (conversation_id, account_id, remote_conversation_id, kind, created_at_ms, updated_at_ms) VALUES ('conv', 'acct', 'remote-conv', 'direct', 1, 1)`); err != nil {
		t.Fatal(err)
	}

	// 1. P0 #1: populated OUTGOING_SENDING frame without reply preserves durable reply_to_remote_id.
	replyTarget := "parent-reply-16"
	sendingStatus := "OUTGOING_SENDING"
	if _, err := store.db.ExecContext(ctx, `
		INSERT INTO messages (message_id, conversation_id, account_id, remote_message_id, direction, body, reply_to_remote_id, state, occurred_at_ms, created_at_ms, updated_at_ms)
		VALUES ('msg-pop-reply', 'conv', 'acct', 'perm-pop-reply', 'outgoing', 'populated text', ?, 'active', 8000, 8000, 8000)
	`, replyTarget); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `
		INSERT INTO outbox (outbox_id, account_id, conversation_id, kind, transport_request_id, idempotency_key, payload_hash, operation, local_message_id, result_remote_id, state, attempt_count, scheduled_for_ms, lease_owner, lease_token, lease_expires_at_ms, created_at_ms, updated_at_ms)
		VALUES ('ob-pop-reply', 'acct', 'conv', 'text', 'req-pop-reply', 'idem-pop-reply', 'hash-pr', 'send_text', 'msg-pop-reply', 'perm-pop-reply', 'dispatching', 1, 8000, 'w', 'l-pr', 60000, 8000, 8000)
	`); err != nil {
		t.Fatal(err)
	}
	if err := msgs.ImportMessage(ctx, MessageProjection{Message: Message{
		MessageID:        "msg-pop-incoming",
		ConversationID:   "conv",
		AccountID:        "acct",
		RemoteMessageID:  "perm-pop-reply",
		Direction:        MessageDirectionOutgoing,
		Body:             "populated text",
		ReplyToRemoteID:  nil,
		LegacySendStatus: &sendingStatus,
		State:            MessageStateActive,
		OccurredAtMS:     8000,
		UpdatedAtMS:      8100,
	}}); err != nil {
		t.Fatalf("ImportMessage(populated sending without reply): %v", err)
	}
	gotReply, err := msgs.GetMessage(ctx, "msg-pop-reply")
	if err != nil {
		t.Fatal(err)
	}
	if gotReply.ReplyToRemoteID == nil || *gotReply.ReplyToRemoteID != replyTarget {
		t.Fatalf("gotReply.ReplyToRemoteID = %v, want %q preserved", gotReply.ReplyToRemoteID, replyTarget)
	}

	// 2. P0 #2: correcting a heuristic binding from displaced message A to B restores A.
	if _, err := store.db.ExecContext(ctx, `
		INSERT INTO messages (message_id, conversation_id, account_id, remote_message_id, direction, body, legacy_send_status, legacy_send_status_at_ms, state, occurred_at_ms, created_at_ms, updated_at_ms)
		VALUES
			('msg-send-x', 'conv', 'acct', 'req-x', 'outgoing', 'same text', NULL, 0, 'active', 8000, 8000, 8000),
			('msg-phone-A', 'conv', 'acct', 'perm-phone-A', 'outgoing', 'same text', 'OUTGOING_FAILED', 7900, 'active', 7900, 7900, 7900)
	`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `
		INSERT INTO outbox (outbox_id, account_id, conversation_id, kind, transport_request_id, idempotency_key, payload_hash, operation, local_message_id, state, attempt_count, scheduled_for_ms, created_at_ms, updated_at_ms)
		VALUES ('ob-x', 'acct', 'conv', 'text', 'req-x', 'idem-x', 'hash-x', 'send_text', 'msg-send-x', 'uncertain', 1, 8000, 8000, 8000)
	`); err != nil {
		t.Fatal(err)
	}
	if _, err := outbox.ReconcileConfirm(ctx, ReconcileRequest{
		AccountID:          "acct",
		TransportRequestID: "req-x",
		ResultRemoteID:     "perm-phone-A",
		CorrelateOnly:      true,
		Heuristic:          true,
	}); err != nil {
		t.Fatalf("ReconcileConfirm(bind A): %v", err)
	}
	if _, err := outbox.ReconcileConfirm(ctx, ReconcileRequest{
		AccountID:          "acct",
		TransportRequestID: "req-x",
		ResultRemoteID:     "perm-B-16",
	}); err != nil {
		t.Fatalf("ReconcileConfirm(confirm B): %v", err)
	}
	restoredA, err := msgs.GetMessage(ctx, "msg-phone-A")
	if err != nil {
		t.Fatalf("GetMessage(msg-phone-A) after correction: %v", err)
	}
	if restoredA.RemoteMessageID != "perm-phone-A" || restoredA.LegacySendStatus == nil || *restoredA.LegacySendStatus != "OUTGOING_FAILED" {
		t.Fatalf("restoredA = (%q, %v), want (perm-phone-A, OUTGOING_FAILED)", restoredA.RemoteMessageID, restoredA.LegacySendStatus)
	}

	// 3. P1 #4: MarkCalledNotDispatched clears tentative result_remote_id and restores local remote_message_id.
	if _, err := store.db.ExecContext(ctx, `
		INSERT INTO messages (message_id, conversation_id, account_id, remote_message_id, direction, body, state, occurred_at_ms, created_at_ms, updated_at_ms)
		VALUES ('msg-nd-1', 'conv', 'acct', 'perm-nd-bad', 'outgoing', 'nd', 'active', 8000, 8000, 8000)
	`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `
		INSERT INTO outbox (outbox_id, account_id, conversation_id, kind, transport_request_id, idempotency_key, payload_hash, operation, local_message_id, result_remote_id, heuristic_echo, state, attempt_count, scheduled_for_ms, lease_owner, lease_token, lease_expires_at_ms, transport_called_at_ms, created_at_ms, updated_at_ms)
		VALUES ('ob-nd-1', 'acct', 'conv', 'text', 'req-nd-1', 'idem-nd-1', 'hash-nd', 'send_text', 'msg-nd-1', 'perm-nd-bad', 1, 'dispatching', 1, 8000, 'w', 'l-nd', 60000, 8000, 8000, 8000)
	`); err != nil {
		t.Fatal(err)
	}
	if err := outbox.MarkCalledNotDispatched(ctx, "ob-nd-1", "l-nd", "lookup", "not_dispatched", "lookup failed", time.UnixMilli(9000)); err != nil {
		t.Fatalf("MarkCalledNotDispatched: %v", err)
	}
	var ndRes *string
	var ndHeur int
	if err := store.db.QueryRowContext(ctx, `SELECT result_remote_id, heuristic_echo FROM outbox WHERE outbox_id = 'ob-nd-1'`).Scan(&ndRes, &ndHeur); err != nil {
		t.Fatal(err)
	}
	ndMsg, err := msgs.GetMessage(ctx, "msg-nd-1")
	if err != nil {
		t.Fatal(err)
	}
	if ndRes != nil || ndHeur != 0 || ndMsg.RemoteMessageID != "req-nd-1" {
		t.Fatalf("after MarkCalledNotDispatched: res=%v heur=%d remote=%q, want (nil, 0, req-nd-1)", ndRes, ndHeur, ndMsg.RemoteMessageID)
	}

	// 4. P2 #6: stale store_failed repair (ResultRemoteID == TransportRequestID) preserves permanent P.
	if _, err := store.db.ExecContext(ctx, `
		INSERT INTO messages (message_id, conversation_id, account_id, remote_message_id, direction, body, state, occurred_at_ms, created_at_ms, updated_at_ms)
		VALUES ('msg-stale-sf', 'conv', 'acct', 'perm-P-16', 'outgoing', 'hi', 'active', 8000, 8000, 8000)
	`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `
		INSERT INTO outbox (outbox_id, account_id, conversation_id, kind, transport_request_id, idempotency_key, payload_hash, operation, local_message_id, result_remote_id, state, attempt_count, scheduled_for_ms, created_at_ms, updated_at_ms)
		VALUES ('ob-stale-sf', 'acct', 'conv', 'text', 'req-stale-sf', 'idem-stale-sf', 'hash-ssf', 'send_text', 'msg-stale-sf', 'perm-P-16', 'store_failed', 1, 8000, 8000, 8000)
	`); err != nil {
		t.Fatal(err)
	}
	if _, err := outbox.ReconcileConfirm(ctx, ReconcileRequest{
		AccountID:          "acct",
		TransportRequestID: "req-stale-sf",
		ResultRemoteID:     "req-stale-sf",
	}); err != nil {
		t.Fatalf("ReconcileConfirm(stale repair): %v", err)
	}
	var staleRes string
	if err := store.db.QueryRowContext(ctx, `SELECT result_remote_id FROM outbox WHERE outbox_id = 'ob-stale-sf'`).Scan(&staleRes); err != nil {
		t.Fatal(err)
	}
	if staleRes != "perm-P-16" {
		t.Fatalf("stale repair overwrote permanent ID: got %q, want perm-P-16", staleRes)
	}
}

func TestRound17LiveDisplacedCaptionFailAndStatusPair(t *testing.T) {
	ctx := context.Background()
	store := openIdentityGraphTestStore(t)

	now := int64(9000)
	clock := func() time.Time { return time.UnixMilli(now) }
	msgs, err := NewMessageRepository(store, clock)
	if err != nil {
		t.Fatalf("NewMessageRepository(): %v", err)
	}
	outbox, err := NewOutboxRepository(store, clock)
	if err != nil {
		t.Fatalf("NewOutboxRepository(): %v", err)
	}

	if _, err := store.db.ExecContext(ctx, `INSERT INTO accounts (account_id, bridge_key, created_at_ms, updated_at_ms) VALUES ('acct', 'google_messages', 1, 1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `INSERT INTO conversations (conversation_id, account_id, remote_conversation_id, kind, created_at_ms, updated_at_ms) VALUES ('conv', 'acct', 'remote-conv', 'direct', 1, 1)`); err != nil {
		t.Fatal(err)
	}

	// 1. P0 #1: live pre-projection DisplacedEcho is restored when correcting A -> B.
	if _, err := store.db.ExecContext(ctx, `
		INSERT INTO messages (message_id, conversation_id, account_id, remote_message_id, direction, body, state, occurred_at_ms, created_at_ms, updated_at_ms)
		VALUES ('msg-live-x', 'conv', 'acct', 'req-live-x', 'outgoing', 'live text', 'active', 9000, 9000, 9000)
	`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `
		INSERT INTO outbox (outbox_id, account_id, conversation_id, kind, transport_request_id, idempotency_key, payload_hash, operation, local_message_id, state, attempt_count, scheduled_for_ms, created_at_ms, updated_at_ms)
		VALUES ('ob-live-x', 'acct', 'conv', 'text', 'req-live-x', 'idem-live-x', 'hash-lx', 'send_text', 'msg-live-x', 'uncertain', 1, 9000, 9000, 9000)
	`); err != nil {
		t.Fatal(err)
	}
	failedStr := "OUTGOING_FAILED"
	if _, err := outbox.ReconcileConfirm(ctx, ReconcileRequest{
		AccountID:          "acct",
		TransportRequestID: "req-live-x",
		ResultRemoteID:     "perm-live-A",
		CorrelateOnly:      true,
		Heuristic:          true,
		DisplacedEcho: &DisplacedEchoSnapshot{
			RemoteMessageID:  "perm-live-A",
			Direction:        "outgoing",
			Body:             "live text",
			LegacySendStatus: &failedStr,
			State:            "active",
			OccurredAtMS:     8900,
		},
	}); err != nil {
		t.Fatalf("ReconcileConfirm(live bind A): %v", err)
	}
	if _, err := outbox.ReconcileConfirm(ctx, ReconcileRequest{
		AccountID:          "acct",
		TransportRequestID: "req-live-x",
		ResultRemoteID:     "perm-live-B",
	}); err != nil {
		t.Fatalf("ReconcileConfirm(live confirm B): %v", err)
	}
	restoredLiveA, err := msgs.GetMessageByRemote(ctx, "acct", "conv", "perm-live-A")
	if err != nil {
		t.Fatalf("GetMessageByRemote(perm-live-A): %v", err)
	}
	if restoredLiveA.LegacySendStatus == nil || *restoredLiveA.LegacySendStatus != failedStr {
		t.Fatalf("restoredLiveA.LegacySendStatus = %v, want %q", restoredLiveA.LegacySendStatus, failedStr)
	}

	// 2. P1 #3: failed caption echo marks caption_failed=1.
	if _, err := store.db.ExecContext(ctx, `
		INSERT INTO messages (message_id, conversation_id, account_id, remote_message_id, direction, body, state, occurred_at_ms, created_at_ms, updated_at_ms)
		VALUES ('msg-capfail-1', 'conv', 'acct', 'perm-capfail-1', 'outgoing', 'cap', 'active', 9000, 9000, 9000)
	`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `
		INSERT INTO outbox (outbox_id, account_id, conversation_id, kind, transport_request_id, idempotency_key, payload_hash, operation, local_message_id, result_remote_id, state, attempt_count, scheduled_for_ms, created_at_ms, updated_at_ms)
		VALUES ('ob-capfail-1', 'acct', 'conv', 'media', 'req-capfail-1', 'idem-capfail-1', 'hash-cf1', 'send_media', 'msg-capfail-1', 'perm-capfail-1', 'confirmed', 1, 9000, 9000, 9000)
	`); err != nil {
		t.Fatal(err)
	}
	if _, err := outbox.ReconcileCaptionEcho(ctx, ReconcileRequest{
		AccountID:          "acct",
		TransportRequestID: "req-capfail-1",
		ResultRemoteID:     "cap-fail-remote-1",
		CorrelateOnly:      true,
	}); err != nil {
		t.Fatalf("ReconcileCaptionEcho(failed): %v", err)
	}
	deliv, ok, err := outbox.LatestDeliveryForLocalMessage(ctx, "acct", "msg-capfail-1")
	if err != nil || !ok || !deliv.CaptionFailed {
		t.Fatalf("LatestDeliveryForLocalMessage = (%+v, %v, %v), want CaptionFailed=true", deliv, ok, err)
	}

	// 3. P2 #4: winning OUTGOING_DELIVERED (1000) over OUTGOING_FAILED (2000) takes evidence ts=1000.
	delivered := "OUTGOING_DELIVERED"
	if err := msgs.ImportMessage(ctx, MessageProjection{Message: Message{
		MessageID:        "msg-pair-ts",
		ConversationID:   "conv",
		AccountID:        "acct",
		RemoteMessageID:  "rem-pair-ts",
		Direction:        MessageDirectionOutgoing,
		Body:             "pair ts",
		LegacySendStatus: &failedStr,
		State:            MessageStateActive,
		OccurredAtMS:     2000,
		UpdatedAtMS:      2000,
	}}); err != nil {
		t.Fatal(err)
	}
	if err := msgs.ImportMessage(ctx, MessageProjection{Message: Message{
		MessageID:        "msg-pair-ts",
		ConversationID:   "conv",
		AccountID:        "acct",
		RemoteMessageID:  "rem-pair-ts",
		Direction:        MessageDirectionOutgoing,
		Body:             "pair ts",
		LegacySendStatus: &delivered,
		State:            MessageStateActive,
		OccurredAtMS:     2000,
		UpdatedAtMS:      1000,
	}}); err != nil {
		t.Fatal(err)
	}
	var gotStatus string
	var gotStatusTS int64
	if err := store.db.QueryRowContext(ctx, `SELECT legacy_send_status, legacy_send_status_at_ms FROM messages WHERE message_id = 'msg-pair-ts'`).Scan(&gotStatus, &gotStatusTS); err != nil {
		t.Fatal(err)
	}
	if gotStatus != delivered || gotStatusTS != 1000 {
		t.Fatalf("got (status=%q, legacy_send_status_at_ms=%d), want (%q, 1000)", gotStatus, gotStatusTS, delivered)
	}
}

func TestRound18DisplacementCaptionKeyAndSendAgainRace(t *testing.T) {
	ctx := context.Background()
	store := openIdentityGraphTestStore(t)

	now := int64(10000)
	clock := func() time.Time { return time.UnixMilli(now) }
	msgs, err := NewMessageRepository(store, clock)
	if err != nil {
		t.Fatalf("NewMessageRepository(): %v", err)
	}
	outbox, err := NewOutboxRepository(store, clock)
	if err != nil {
		t.Fatalf("NewOutboxRepository(): %v", err)
	}

	if _, err := store.db.ExecContext(ctx, `INSERT INTO accounts (account_id, bridge_key, created_at_ms, updated_at_ms) VALUES ('acct', 'google_messages', 1, 1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `INSERT INTO conversations (conversation_id, account_id, remote_conversation_id, kind, created_at_ms, updated_at_ms) VALUES ('conv', 'acct', 'remote-conv', 'direct', 1, 1), ('conv2', 'acct', 'remote-conv-2', 'direct', 1, 1)`); err != nil {
		t.Fatal(err)
	}

	// 1. P0 #1: conversation-scoped live displacement preserves reply target & evidence timestamp across two conversations with same remote ID.
	replyA := "reply-phone-A"
	failedStr := "OUTGOING_FAILED"
	for _, tc := range []struct {
		convID, msgID, obID, reqID, idem string
	}{
		{"conv", "msg-c1", "ob-c1", "req-c1", "idem-c1"},
		{"conv2", "msg-c2", "ob-c2", "req-c2", "idem-c2"},
	} {
		if _, err := store.db.ExecContext(ctx, `
			INSERT INTO messages (message_id, conversation_id, account_id, remote_message_id, direction, body, state, occurred_at_ms, created_at_ms, updated_at_ms)
			VALUES (?, ?, 'acct', ?, 'outgoing', 'hi', 'active', 10000, 10000, 10000)
		`, tc.msgID, tc.convID, tc.reqID); err != nil {
			t.Fatal(err)
		}
		if _, err := store.db.ExecContext(ctx, `
			INSERT INTO outbox (outbox_id, account_id, conversation_id, kind, transport_request_id, idempotency_key, payload_hash, operation, local_message_id, state, attempt_count, scheduled_for_ms, created_at_ms, updated_at_ms)
			VALUES (?, 'acct', ?, 'text', ?, ?, ?, 'send_text', ?, 'uncertain', 1, 10000, 10000, 10000)
		`, tc.obID, tc.convID, tc.reqID, tc.idem, "h-"+tc.obID, tc.msgID); err != nil {
			t.Fatal(err)
		}
		if _, err := outbox.ReconcileConfirm(ctx, ReconcileRequest{
			AccountID:          "acct",
			TransportRequestID: tc.reqID,
			ResultRemoteID:     "shared-rem-A",
			CorrelateOnly:      true,
			Heuristic:          true,
			DisplacedEcho: &DisplacedEchoSnapshot{
				RemoteMessageID:      "shared-rem-A",
				Direction:            "outgoing",
				Body:                 "phone msg",
				ReplyToRemoteID:      &replyA,
				LegacySendStatus:     &failedStr,
				LegacySendStatusAtMS: 9500,
				State:                "active",
				OccurredAtMS:         9500,
			},
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := outbox.ReconcileConfirm(ctx, ReconcileRequest{
			AccountID:          "acct",
			TransportRequestID: tc.reqID,
			ResultRemoteID:     "auth-" + tc.obID,
		}); err != nil {
			t.Fatal(err)
		}
		got, err := msgs.GetMessageByRemote(ctx, "acct", tc.convID, "shared-rem-A")
		if err != nil {
			t.Fatalf("conv %s restored displaced message missing: %v", tc.convID, err)
		}
		if got.ReplyToRemoteID == nil || *got.ReplyToRemoteID != replyA {
			t.Fatalf("conv %s restored reply = %v, want %q", tc.convID, got.ReplyToRemoteID, replyA)
		}
	}

	// 2. P1 #3: unresolved caption sets UnresolvedCaption=true on LatestDeliveryForLocalMessage.
	if _, err := store.db.ExecContext(ctx, `
		INSERT INTO messages (message_id, conversation_id, account_id, remote_message_id, direction, body, legacy_send_status, state, occurred_at_ms, created_at_ms, updated_at_ms)
		VALUES ('msg-unres-cap', 'conv', 'acct', 'perm-unres-cap', 'outgoing', 'waiting caption', 'OUTGOING_DELIVERED', 'active', 10000, 10000, 10000)
	`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `
		INSERT INTO outbox (outbox_id, account_id, conversation_id, kind, transport_request_id, idempotency_key, payload_hash, operation, local_message_id, result_remote_id, unresolved_caption, state, attempt_count, scheduled_for_ms, created_at_ms, updated_at_ms)
		VALUES ('ob-unres-cap', 'acct', 'conv', 'media', 'req-unres-cap', 'idem-unres-cap', 'hash-uc', 'send_media', 'msg-unres-cap', 'perm-unres-cap', 1, 'confirmed', 1, 10000, 10000, 10000)
	`); err != nil {
		t.Fatal(err)
	}
	deliv, ok, err := outbox.LatestDeliveryForLocalMessage(ctx, "acct", "msg-unres-cap")
	if err != nil || !ok || !deliv.UnresolvedCaption {
		t.Fatalf("LatestDeliveryForLocalMessage = (%+v, %v, %v), want UnresolvedCaption=true", deliv, ok, err)
	}

	// 3. P1 #4: splitCaptionTx must NOT confirm an uncertain media send whose image is still sending.
	if _, err := store.db.ExecContext(ctx, `
		INSERT INTO messages (message_id, conversation_id, account_id, remote_message_id, direction, body, legacy_send_status, state, occurred_at_ms, created_at_ms, updated_at_ms)
		VALUES ('msg-img-sending', 'conv', 'acct', 'perm-img-sending', 'outgoing', 'cap here', 'OUTGOING_SENDING', 'active', 10000, 10000, 10000)
	`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `
		INSERT INTO outbox (outbox_id, account_id, conversation_id, kind, transport_request_id, idempotency_key, payload_hash, operation, local_message_id, result_remote_id, state, attempt_count, scheduled_for_ms, created_at_ms, updated_at_ms)
		VALUES ('ob-img-sending', 'acct', 'conv', 'media', 'req-img-sending', 'idem-img-sending', 'hash-is', 'send_media', 'msg-img-sending', 'perm-img-sending', 'uncertain', 1, 10000, 10000, 10000)
	`); err != nil {
		t.Fatal(err)
	}
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	applied, err := outbox.splitCaptionTx(ctx, tx, 10100, "ob-img-sending", "msg-img-sending", "cap here", "cap-echo-sending", false)
	if err != nil || !applied {
		tx.Rollback()
		t.Fatalf("splitCaptionTx = (%v, %v), want (true, nil)", applied, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var imgSendingState string
	if err := store.db.QueryRowContext(ctx, `SELECT state FROM outbox WHERE outbox_id = 'ob-img-sending'`).Scan(&imgSendingState); err != nil {
		t.Fatal(err)
	}
	if imgSendingState != "uncertain" {
		t.Fatalf("ob-img-sending state = %q, want uncertain preserved while image is still sending", imgSendingState)
	}

	// 4. P1 #6: EnqueueOutgoingMessage rejects SendAgain pointing at a confirmed predecessor.
	_, _, err = outbox.EnqueueOutgoingMessage(ctx, NewOutboxItem{
		OutboxID:            "ob-sa-race",
		AccountID:           "acct",
		ConversationID:      "conv",
		Kind:                OutboxKindText,
		IdempotencyKey:      "idem-sa-race",
		PayloadHash:         "hash-sar",
		Operation:           "send_text",
		LocalMessageID:      "msg-sa-race",
		TransportRequestID:  "req-sa-race",
		SendAgainOfOutboxID: "ob-unres-cap",
		ScheduledForMS:      10000,
	}, Message{
		MessageID:       "msg-sa-race",
		ConversationID:  "conv",
		AccountID:       "acct",
		RemoteMessageID: "req-sa-race",
		Direction:       MessageDirectionOutgoing,
		Body:            "retry",
		State:           MessageStateActive,
		OccurredAtMS:    10000,
	})
	if !errors.Is(err, ErrInvalidOutboxState) {
		t.Fatalf("EnqueueOutgoingMessage(SendAgain of confirmed) err = %v, want ErrInvalidOutboxState", err)
	}

	// 5. P2 #7: authoritative delivery corrects already-confirmed heuristic binding and clears heuristic_echo=0.
	if _, err := store.db.ExecContext(ctx, `
		INSERT INTO messages (message_id, conversation_id, account_id, remote_message_id, direction, body, state, occurred_at_ms, created_at_ms, updated_at_ms)
		VALUES ('msg-conf-heur', 'conv', 'acct', 'heur-A', 'outgoing', 'hi', 'active', 10000, 10000, 10000)
	`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `
		INSERT INTO outbox (outbox_id, account_id, conversation_id, kind, transport_request_id, idempotency_key, payload_hash, operation, local_message_id, result_remote_id, heuristic_echo, state, attempt_count, scheduled_for_ms, created_at_ms, updated_at_ms)
		VALUES ('ob-conf-heur', 'acct', 'conv', 'text', 'req-conf-heur', 'idem-conf-heur', 'hash-ch', 'send_text', 'msg-conf-heur', 'heur-A', 1, 'confirmed', 1, 10000, 10000, 10000)
	`); err != nil {
		t.Fatal(err)
	}
	if _, err := outbox.ReconcileConfirm(ctx, ReconcileRequest{
		AccountID:          "acct",
		TransportRequestID: "req-conf-heur",
		ResultRemoteID:     "exact-B",
	}); err != nil {
		t.Fatalf("ReconcileConfirm(authoritative correction): %v", err)
	}
	var chRes string
	var chHeur int
	if err := store.db.QueryRowContext(ctx, `SELECT result_remote_id, heuristic_echo FROM outbox WHERE outbox_id = 'ob-conf-heur'`).Scan(&chRes, &chHeur); err != nil {
		t.Fatal(err)
	}
	if chRes != "exact-B" || chHeur != 0 {
		t.Fatalf("after authoritative correction: (res=%q, heur=%d), want (exact-B, 0)", chRes, chHeur)
	}
}

func TestRound19ReviewFixes(t *testing.T) {
	ctx := context.Background()
	now := time.UnixMilli(20000).UTC()
	store := openIdentityGraphTestStore(t)
	clock := func() time.Time { return now }
	outbox, err := NewOutboxRepository(store, clock)
	if err != nil {
		t.Fatal(err)
	}
	msgs, err := NewMessageRepository(store, clock)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := store.db.ExecContext(ctx, `
		INSERT INTO accounts (account_id, bridge_key, created_at_ms, updated_at_ms)
		VALUES ('acct', 'google_messages', 1000, 1000);
		INSERT INTO conversations (conversation_id, account_id, remote_conversation_id, kind, created_at_ms, updated_at_ms)
		VALUES ('conv', 'acct', 'rc-1', 'direct', 1000, 1000);
	`); err != nil {
		t.Fatal(err)
	}

	// 1. P0 #1 + P1 #2: Heuristic binding preserves displaced message + reactions + fence,
	// and authoritative correction restores A while clearing A's delivery status from B.
	if _, err := store.db.ExecContext(ctx, `
		INSERT INTO messages (message_id, conversation_id, account_id, remote_message_id, direction, body, legacy_send_status, legacy_send_status_at_ms, state, occurred_at_ms, created_at_ms, updated_at_ms)
		VALUES ('msg-disp-A', 'conv', 'acct', 'phone-A', 'outgoing', 'hi', 'OUTGOING_DELIVERED', 15000, 'active', 15000, 15000, 15000);
		INSERT INTO reactions (message_id, reactor_key, account_id, conversation_id, reactor_is_self, reactor_label, emoji, state, occurred_at_ms, source_seq_ms, created_at_ms, updated_at_ms)
		VALUES ('msg-disp-A', 'self', 'acct', 'conv', 1, 'Me', '👍', 'active', 15100, 15100, 15100, 15100);
		INSERT INTO reaction_snapshot_fences (message_id, source_seq_ms, updated_at_ms)
		VALUES ('msg-disp-A', 15100, 15100);
	`); err != nil {
		t.Fatal(err)
	}
	if _, _, err := outbox.EnqueueOutgoingMessage(ctx, NewOutboxItem{
		OutboxID:           "ob-r19-1",
		AccountID:          "acct",
		ConversationID:     "conv",
		Kind:               OutboxKindText,
		IdempotencyKey:     "idem-r19-1",
		PayloadHash:        "hash-r19-1",
		Operation:          "send_text",
		LocalMessageID:     "msg-local-1",
		TransportRequestID: "req-r19-1",
		ScheduledFor:       now,
	}, Message{
		MessageID:       "msg-local-1",
		ConversationID:  "conv",
		AccountID:       "acct",
		RemoteMessageID: "req-r19-1",
		Direction:       MessageDirectionOutgoing,
		Body:            "hi",
		State:           MessageStateActive,
		OccurredAtMS:    now.UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := outbox.LeaseDue(ctx, LeaseRequest{Owner: "worker-1", Now: now, Duration: time.Minute, Limit: 10}); err != nil {
		t.Fatal(err)
	}
	leased, err := outbox.FindByID(ctx, "ob-r19-1")
	if err != nil || leased.LeaseToken == nil {
		t.Fatalf("FindByID leased = (%+v, %v)", leased, err)
	}
	if err := outbox.MarkTransportCalled(ctx, Attempt{
		OutboxID:     "ob-r19-1",
		LeaseToken:   *leased.LeaseToken,
		AttemptToken: "att-r19-1",
		StartedAt:    now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := outbox.MarkUncertain(ctx, "ob-r19-1", *leased.LeaseToken, "transient", "timeout", "timed out"); err != nil {
		t.Fatal(err)
	}
	if _, err := outbox.ReconcileConfirm(ctx, ReconcileRequest{
		AccountID:          "acct",
		TransportRequestID: "req-r19-1",
		ResultRemoteID:     "phone-A",
		Heuristic:          true,
		Evidence:           "delivered",
	}); err != nil {
		t.Fatalf("ReconcileConfirm(heuristic A): %v", err)
	}
	// Simulate A's delivery status having been merged onto msg-local-1 before correction.
	if _, err := store.db.ExecContext(ctx, `
		UPDATE messages SET legacy_send_status = 'OUTGOING_DELIVERED', legacy_send_status_at_ms = 15000 WHERE message_id = 'msg-local-1'
	`); err != nil {
		t.Fatal(err)
	}
	if _, err := outbox.ReconcileConfirm(ctx, ReconcileRequest{
		AccountID:          "acct",
		TransportRequestID: "req-r19-1",
		ResultRemoteID:     "exact-B",
		Heuristic:          false,
		Evidence:           "delivered",
	}); err != nil {
		t.Fatalf("ReconcileConfirm(authoritative B): %v", err)
	}
	var restoredEmoji string
	var restoredFence int64
	if err := store.db.QueryRowContext(ctx, `SELECT emoji FROM reactions WHERE message_id = 'msg-disp-A'`).Scan(&restoredEmoji); err != nil || restoredEmoji != "👍" {
		t.Fatalf("restored reaction = (%q, %v), want 👍", restoredEmoji, err)
	}
	if err := store.db.QueryRowContext(ctx, `SELECT source_seq_ms FROM reaction_snapshot_fences WHERE message_id = 'msg-disp-A'`).Scan(&restoredFence); err != nil || restoredFence != 15100 {
		t.Fatalf("restored fence = (%d, %v), want 15100", restoredFence, err)
	}
	var localStatus *string
	if err := store.db.QueryRowContext(ctx, `SELECT legacy_send_status FROM messages WHERE message_id = 'msg-local-1'`).Scan(&localStatus); err != nil {
		t.Fatal(err)
	}
	if localStatus != nil {
		t.Fatalf("msg-local-1 legacy_send_status = %q, want NULL (A's status cleared)", *localStatus)
	}

	// 2. P1 #5: caption_heuristic remains true even if image is exact.
	if _, err := store.db.ExecContext(ctx, `
		INSERT INTO messages (message_id, conversation_id, account_id, remote_message_id, direction, body, state, occurred_at_ms, created_at_ms, updated_at_ms)
		VALUES ('msg-cap-heur', 'conv', 'acct', 'exact-img', 'outgoing', '', 'active', 20000, 20000, 20000);
		INSERT INTO outbox (outbox_id, account_id, conversation_id, kind, transport_request_id, idempotency_key, payload_hash, operation, local_message_id, result_remote_id, caption_remote_id, heuristic_echo, caption_heuristic, state, attempt_count, scheduled_for_ms, created_at_ms, updated_at_ms)
		VALUES ('ob-cap-heur', 'acct', 'conv', 'media', 'req-cap-heur', 'idem-cap-heur', 'hash-ch2', 'send_media', 'msg-cap-heur', 'exact-img', 'cap-heur-1', 0, 1, 'confirmed', 1, 20000, 20000, 20000);
	`); err != nil {
		t.Fatal(err)
	}
	delivery, ok, err := outbox.LatestDeliveryForLocalMessage(ctx, "acct", "msg-cap-heur")
	if err != nil || !ok || !delivery.HeuristicEcho {
		t.Fatalf("LatestDeliveryForLocalMessage = (%+v, %v, %v), want HeuristicEcho=true", delivery, ok, err)
	}

	// 3. P2 #10: PreserveHistoricalSendStatus advances timestamp on repeated identical status.
	if _, err := store.db.ExecContext(ctx, `
		INSERT INTO messages (message_id, conversation_id, account_id, remote_message_id, direction, body, legacy_send_status, legacy_send_status_at_ms, state, occurred_at_ms, created_at_ms, updated_at_ms)
		VALUES ('msg-hist-ts', 'conv', 'acct', 'hist-1', 'outgoing', 'hi', 'OUTGOING_FAILED', 1000, 'active', 1000, 1000, 1000)
	`); err != nil {
		t.Fatal(err)
	}
	if err := msgs.PreserveHistoricalSendStatus(ctx, "msg-hist-ts", "OUTGOING_FAILED", 2000); err != nil {
		t.Fatal(err)
	}
	var ts int64
	if err := store.db.QueryRowContext(ctx, `SELECT legacy_send_status_at_ms FROM messages WHERE message_id = 'msg-hist-ts'`).Scan(&ts); err != nil || ts != 2000 {
		t.Fatalf("legacy_send_status_at_ms = (%d, %v), want 2000", ts, err)
	}

	// 4. P0 #2 + P1 #6 + P2 #8/#13: Exact echo confirming same heuristic ID merges production JSON dependencies and records failure status.
	if _, err := store.db.ExecContext(ctx, `
		INSERT INTO messages (message_id, conversation_id, account_id, remote_message_id, direction, body, state, occurred_at_ms, created_at_ms, updated_at_ms)
		VALUES ('msg-same-id', 'conv', 'acct', 'same-A', 'outgoing', 'hi', 'active', 20000, 20000, 20000);
		INSERT INTO outbox (outbox_id, account_id, conversation_id, kind, transport_request_id, idempotency_key, payload_hash, operation, local_message_id, result_remote_id, heuristic_echo, displaced_echo_json, state, attempt_count, scheduled_for_ms, created_at_ms, updated_at_ms)
		VALUES ('ob-same-id', 'acct', 'conv', 'text', 'req-same-id', 'idem-same-id', 'hash-si', 'send_text', 'msg-same-id', 'same-A', 1, '{"message_id":"msg-disp-same","conversation_id":"conv","account_id":"acct","remote_message_id":"same-A","direction":"outgoing","body":"hi","state":"active","occurred_at_ms":20000,"created_at_ms":20000,"updated_at_ms":20000,"reactions":[{"reactor_key":"self","label":"Me","emoji":"❤️","state":"active","is_self":true,"occurred_at_ms":20100,"source_seq_ms":20100,"created_at_ms":20100,"updated_at_ms":20100}]}', 'confirmed', 1, 20000, 20000, 20000);
	`); err != nil {
		t.Fatal(err)
	}
	if _, err := outbox.ReconcileConfirm(ctx, ReconcileRequest{
		AccountID:          "acct",
		TransportRequestID: "req-same-id",
		ResultRemoteID:     "same-A",
		Heuristic:          false,
		Evidence:           "failed",
		FromEcho:           true,
	}); err != nil {
		t.Fatal(err)
	}
	var sameHeur int
	if err := store.db.QueryRowContext(ctx, `SELECT heuristic_echo FROM outbox WHERE outbox_id = 'ob-same-id'`).Scan(&sameHeur); err != nil || sameHeur != 0 {
		t.Fatalf("same-ID authoritative upgrade heuristic_echo = (%d, %v), want 0", sameHeur, err)
	}
	var mergedEmoji string
	if err := store.db.QueryRowContext(ctx, `SELECT emoji FROM reactions WHERE message_id = 'msg-same-id'`).Scan(&mergedEmoji); err != nil || mergedEmoji != "❤️" {
		t.Fatalf("same-ID authoritative upgrade merged reaction = (%q, %v), want ❤️", mergedEmoji, err)
	}
	var sameFailStatus string
	if err := store.db.QueryRowContext(ctx, `SELECT legacy_send_status FROM messages WHERE message_id = 'msg-same-id'`).Scan(&sameFailStatus); err != nil || sameFailStatus != "OUTGOING_FAILED" {
		t.Fatalf("same-ID authoritative failure status = (%q, %v), want OUTGOING_FAILED", sameFailStatus, err)
	}
}
