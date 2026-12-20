package sqlite

import (
	"context"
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
