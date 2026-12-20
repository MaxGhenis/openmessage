package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/maxghenis/openmessage/internal/bridge"
)

// Google Messages normally echoes a sent message with the TmpID it was sent
// with, and the ingest worker correlates that TmpID to the outbox row's
// transport request ID. On the live install the phone echoes every sent
// message with an empty TmpID (observed in raw inbox frames on 2026-10-16, on
// both the QR and the Google-account pairing), so nothing correlated the echo
// and it projected as a second copy of the sent message beside the local row.
//
// The functions here pair such echoes with their sends by content instead.
// Within one conversation and one body, sent-but-unbound text intents are
// aligned in time order with the outgoing messages this machine first saw
// near the moment each send went out (see pairEchoes).
//
// Both times are on this machine's clock. "Went out" is the intent's
// updated_at_ms: for an unbound confirmed or uncertain intent, that is when
// the dispatcher recorded the transport's answer. "First seen" is when the
// echo frame was received, which for a stored row is its created_at_ms. On
// the live store every one of 44 doubled sends had its echo first seen
// 0.28-0.79 s after the confirm. The echo's own timestamp comes from the
// phone's clock, which ran 0.6 s behind to 3.7 s ahead on the same sends, so
// it is not used. Measuring from the send rather than from the intent's
// creation keeps retried and scheduled sends matchable (one live send went
// out 47 minutes after it was created). Each pair then goes through the
// normal reconcile, so the local row takes the real remote ID and any echo
// row already projected is merged into it (repointLocalMessage).

const (
	// echoTypicalLagMS and echoLagSpreadMS describe when an echo is first
	// seen after its send went out: 0.28-0.79 s on all 44 doubled live sends.
	echoTypicalLagMS = int64(500)
	echoLagSpreadMS  = int64(1000)
	// echoUnpairedCost is what leaving a send or an echo unpaired costs in
	// pairEchoes. A pair costs echoPairCost, which grows with the square of
	// how far its lag is from typical, like a negative log-likelihood. So a
	// pair beats leaving both its send and its echo unpaired only while its
	// lag is within about -5.2 s to +6.2 s, and a lone echo is never taken
	// from the send it fits for a worse fit elsewhere.
	echoUnpairedCost = int64(8000)
	// echoMaxLagMS keeps the arithmetic small; any lag beyond it is far
	// outside what echoUnpairedCost allows anyway.
	echoMaxLagMS = int64(60 * 1000)
	// echoMaxStampSkewMS bounds how far an echo's own (phone) timestamp may be
	// from when this machine first saw it. A real echo is stamped as it is
	// sent (live store: -1.35 s to +3.3 s). An old message that arrives now (a
	// history catch-up inserting a months-old text, or a live re-delivery of
	// one when a reaction changes) is first seen now but stamped long ago, so
	// it is never an echo candidate, however well its arrival time fits.
	echoMaxStampSkewMS = int64(5 * 60 * 1000)
)

// EchoMaxLag is echoMaxLagMS as a duration: no echo first seen later than
// this after its send went out (the intent's updated_at_ms) is ever paired
// with that send by content. The messaging dispatcher stops treating a sent
// message as still awaiting its echo after it.
const EchoMaxLag = time.Duration(echoMaxLagMS) * time.Millisecond

// UncorrelatedEchoRequest is an outgoing message frame that names no
// transport request. SeenAtMS is when this machine received the frame;
// OccurredAtMS is the phone's stamp on the message. Media is whether the frame
// carries an attachment, and MIME is that attachment's type (empty when it
// names none).
type UncorrelatedEchoRequest struct {
	AccountID            string
	RemoteConversationID string
	RemoteMessageID      string
	Body                 string
	ReplyToRemoteID      string
	Media                bool
	MIME                 string
	Attachments          []DisplacedAttachmentSnapshot
	SeenAtMS             int64
	OccurredAtMS         int64
	Status               string
}

// Media sends pair the same way, with two differences that follow from how
// the Google adapter sends one (google.Adapter.SendMedia): the image goes out
// as a message of its own with no text, and a caption follows as a separate
// text message. So the echo of the image is an outgoing message with an
// attachment and no text, paired with the conversation's media sends whatever
// their caption; and the echo of a caption is an ordinary text echo, paired
// alongside the conversation's text sends of the same body. The adapter
// sends the caption trimmed (and sends none when that leaves nothing), so a
// caption is paired by that text (captionText), while the sent message keeps
// the caption as it was typed, which other platforms send unchanged. Pairing
// a caption moves it out of the sent message, where it showed until then,
// leaving it to the echo's own row, so the conversation reads as the phone
// shows it: the image, then the caption. Since that echo stays a row no send
// binds, the send records it as its caption's echo (caption_remote_id), so it
// is never paired again (see splitCaptionTx). All six media sends on the live
// store (none with a caption) had one such echo, first seen 0.27-0.59 s after
// the send went out. An image's echo shows only that the image went out, so a
// send left uncertain with a caption to send (the caption was refused, or its
// call timed out) takes the image's remote ID from it but stays uncertain,
// until its caption's own echo settles it (awaitsCaption). The caption's call
// can run up to its timeout after the image went out, so the image's echo can
// come while the send is still dispatching, when it pairs with nothing
// (sendWentOutPredicate) and projects as a message of its own. So once the
// dispatcher records the send's outcome, it pairs the send with the echoes
// stored meanwhile, measured from when its image went out
// (PairStoredMediaEchoes). A voice note, a video or any other attachment sent
// from the phone is an outgoing message with an attachment and no text as
// well, so a send is never paired with an echo whose attachment is of another
// kind than the one it sent (mediaClass); a kind unknown on either side
// matches any. Two of one kind, such as an image sent from the phone between
// a send's confirm and its image's echo, are told apart by time alone.

// captionText is the text a media send's caption goes out as on Google, and
// so the body of its echo; empty when no caption goes out.
func captionText(caption string) string {
	return strings.TrimSpace(caption)
}

// mediaClass is the kind of media a MIME type names: its top-level type
// (image, video, audio, ...), lowercased. The phone may re-encode a sent
// image (a PNG echoes as a JPEG), so the subtype says nothing. It is empty
// when the type is unknown: empty, malformed, or application/octet-stream,
// which a send or a frame gets when it names no type.
func mediaClass(mime string) string {
	mime = strings.ToLower(strings.TrimSpace(mime))
	if i := strings.IndexByte(mime, ';'); i >= 0 {
		mime = strings.TrimSpace(mime[:i])
	}
	major, _, ok := strings.Cut(mime, "/")
	if !ok || major == "" || mime == "application/octet-stream" {
		return ""
	}
	return major
}

// sendWentOutPredicate selects intents the transport accepted (or may have
// accepted). An uncertain intent the user already sent again is left alone:
// the resend owns the echo. It expects the outbox as o and the intent's local
// message as m.
const sendWentOutPredicate = `
	o.state IN ('confirmed', 'uncertain', 'store_failed')
	AND m.direction = 'outgoing'
	AND NOT (o.state = 'uncertain' AND EXISTS (
		SELECT 1 FROM outbox AS again WHERE again.send_again_of_outbox_id = o.outbox_id
	))
`

// unboundIntentPredicate selects sent intents whose local row still carries
// the transport request ID because no echo has bound it to the real remote ID.
const unboundIntentPredicate = `
	(o.result_remote_id IS NULL OR o.result_remote_id = o.transport_request_id)
	AND m.remote_message_id = o.transport_request_id
	AND ` + sendWentOutPredicate

// unboundTextIntentPredicate and unboundMediaIntentPredicate select the
// unbound sends of one kind.
const (
	unboundTextIntentPredicate  = `o.kind = 'text' AND ` + unboundIntentPredicate
	unboundMediaIntentPredicate = `o.kind = 'media' AND ` + unboundIntentPredicate
)

// unsplitCaptionPredicate selects sent media intents whose local row still
// shows the caption, bound or not, and whose caption has no echo paired yet.
// A caption that is only whitespace is selected too, and never pairs: its
// captionText is empty.
const unsplitCaptionPredicate = `
	o.kind = 'media'
	AND m.body <> ''
	AND o.caption_remote_id IS NULL
	AND o.state IN ('confirmed', 'uncertain', 'store_failed')
	AND m.direction = 'outgoing'
	AND NOT (o.state = 'uncertain' AND EXISTS (
		SELECT 1 FROM outbox AS again WHERE again.send_again_of_outbox_id = o.outbox_id
	))
	AND NOT (o.state = 'uncertain' AND COALESCE(o.error_code, '') IN ('send_media_caption_not_sent', 'transport_timeout_caption_not_sent'))`

// mediaEchoPredicate and textEchoPredicate tell the two kinds of echo apart.
// They expect the echo's message as e.
const (
	mediaEchoPredicate = `trim(e.body) = ''
		AND EXISTS (SELECT 1 FROM message_attachments AS a WHERE a.message_id = e.message_id)`
	textEchoPredicate = `NOT EXISTS (SELECT 1 FROM message_attachments AS a WHERE a.message_id = e.message_id)`
)

// echoGroup is a set of sends and the echoes they can be paired with, all in
// one conversation: the media sends and the image echoes (media), or the text
// sends of body, the unsplit captions whose captionText is body, and the text
// echoes of body.
type echoGroup struct {
	conversationID string
	media          bool
	body           string
}

type echoIntent struct {
	outboxID           string
	transportRequestID string
	sentAtMS           int64
	// captionOf is the local message of a media send whose caption this
	// intent stands for, or empty for a send paired by its request ID.
	captionOf string
	// caption is a media send's caption as stored (its message's body), for
	// the send's image as for its caption; empty for a text send.
	caption string
	// state is the send's outbox state (see sendWentOutPredicate).
	state OutboxState
	// class is the kind of media a media send sent (mediaClass); empty when
	// unknown, and for a text send or a caption.
	class string
}

// awaitsCaption reports whether a media send's image echo must leave the
// send as it is: the send is uncertain, and a caption was to follow the
// image (captionText). The image's echo shows the image went out, not the
// caption, which may have been refused; so the echo binds the send
// (bindUncertainMediaTx) and the caption's own echo settles it
// (splitCaptionTx). A send whose caption echo came first no longer shows its
// caption, so its image's echo confirms it, as for any image.
func (i echoIntent) awaitsCaption() bool {
	return i.captionOf == "" && i.state == OutboxUncertain && captionText(i.caption) != ""
}

type echoCandidate struct {
	remoteMessageID string
	seenAtMS        int64
	// occurredAtMS is the phone's stamp; only an incoming frame carries it
	// here (stored rows are filtered in SQL).
	occurredAtMS int64
	// class is the kind of media the echo's attachment is (mediaClass);
	// empty when unknown, and for a text echo.
	class           string
	status          string
	replyToRemoteID string
	attachments     []DisplacedAttachmentSnapshot
}

// stampFitsSeen reports whether a message's phone stamp is close enough to
// when it was first seen for it to be a fresh echo (see echoMaxStampSkewMS).
func stampFitsSeen(occurredAtMS, seenAtMS int64) bool {
	d := occurredAtMS - seenAtMS
	return d >= -echoMaxStampSkewMS && d <= echoMaxStampSkewMS
}

type echoPair struct {
	intent echoIntent
	echo   echoCandidate
}

// finalizedSend is a media send whose outcome the dispatcher just recorded
// (see PairStoredMediaEchoes). Only its own pair is acted on, so pairing it
// never binds another send as a side effect. It is measured from when its
// image went out, sentAtMS, when the sender reported it. And no echo first
// seen before its transport call started, calledAtMS, is taken for its own:
// its echo has usually not come yet, and an image sent from the phone just
// before can fit well enough to pair with it in the echo's absence.
type finalizedSend struct {
	requestID  string
	calledAtMS int64
	sentAtMS   int64
}

// pairEchoes aligns intents with echoes in time order. Sends of one account
// go out one at a time and their echoes arrive in that order, so the k-th
// paired send takes the k-th paired echo: pairs never cross. Among such
// alignments it picks the one with the least total cost: a pair costs
// echoPairCost, a pair it refuses (media of another kind, or too far apart) is
// never made, and leaving an intent or an echo unpaired (a send whose echo
// has not arrived, a text typed on the phone) costs echoUnpairedCost. Closest-first pairing is not enough: two identical
// texts a second apart can each lie nearer the other's echo. It is pure and
// deterministic, so the live path and the repair share the rule.
func pairEchoes(intents []echoIntent, echoes []echoCandidate) []echoPair {
	sort.SliceStable(intents, func(i, j int) bool {
		if intents[i].sentAtMS != intents[j].sentAtMS {
			return intents[i].sentAtMS < intents[j].sentAtMS
		}
		return intents[i].transportRequestID < intents[j].transportRequestID
	})
	sort.SliceStable(echoes, func(i, j int) bool {
		if echoes[i].seenAtMS != echoes[j].seenAtMS {
			return echoes[i].seenAtMS < echoes[j].seenAtMS
		}
		return echoes[i].remoteMessageID < echoes[j].remoteMessageID
	})
	n, m := len(intents), len(echoes)
	const skip = echoUnpairedCost
	// cost[i][j] is the least cost of aligning intents[i:] with echoes[j:].
	cost := make([][]int64, n+1)
	for i := range cost {
		cost[i] = make([]int64, m+1)
	}
	for i := n; i >= 0; i-- {
		for j := m; j >= 0; j-- {
			switch {
			case i == n:
				cost[i][j] = int64(m-j) * skip
			case j == m:
				cost[i][j] = int64(n-i) * skip
			default:
				best := min(cost[i+1][j], cost[i][j+1]) + skip
				if c, ok := echoPairCost(intents[i], echoes[j]); ok {
					best = min(best, cost[i+1][j+1]+c)
				}
				cost[i][j] = best
			}
		}
	}
	var pairs []echoPair
	for i, j := 0, 0; i < n && j < m; {
		// Prefer a pair, then leaving the echo, on ties.
		if c, ok := echoPairCost(intents[i], echoes[j]); ok && cost[i][j] == cost[i+1][j+1]+c {
			pairs = append(pairs, echoPair{intent: intents[i], echo: echoes[j]})
			i, j = i+1, j+1
		} else if cost[i][j] == cost[i][j+1]+skip {
			j++
		} else {
			i++
		}
	}
	return pairs
}

// echoPairCost is the cost of pairing a send with an echo:
// ((lag - typical) / spread)^2 / 2, scaled by 1000, where lag is how long
// after the send went out the echo was first seen. It reports false for a lag
// beyond echoMaxLagMS either way, and for a media send and an echo whose
// attachments are of different known kinds (mediaClass), however well their
// timing fits.
func echoPairCost(intent echoIntent, echo echoCandidate) (int64, bool) {
	if intent.class != "" && echo.class != "" && intent.class != echo.class {
		return 0, false
	}
	lag := echo.seenAtMS - intent.sentAtMS
	if lag < -echoMaxLagMS || lag > echoMaxLagMS {
		return 0, false
	}
	off := lag - echoTypicalLagMS
	return off * off * 1000 / (2 * echoLagSpreadMS * echoLagSpreadMS), true
}

// reconcileEchoGroupTx pairs the sends of one echo group with the group's
// unclaimed echo rows, plus incoming (a frame not projected yet, of the
// group's kind), and acts on each pair: a send is reconciled to its echo, and
// a caption moves out of its sent message, claiming its echo. With finalized,
// only that send's pair is acted on (see finalizedSend). It reports how many
// pairs changed durable state and whether incoming was one of them.
func (r *OutboxRepository) reconcileEchoGroupTx(
	ctx context.Context,
	tx *sql.Tx,
	accountID string,
	group echoGroup,
	incoming *echoCandidate,
	finalized *finalizedSend,
) (int, bool, error) {
	// The last column is the type of the media a media send sent, for its
	// class; a text group's sends and captions have none.
	intentQuery := `
		SELECT o.outbox_id, o.transport_request_id, o.updated_at_ms, '', m.body, o.state,
			COALESCE((
				SELECT oa.mime FROM outbox_attachments AS oa
				WHERE oa.outbox_id = o.outbox_id AND oa.ordinal = 0
			), '')
		FROM outbox AS o
		JOIN messages AS m ON m.message_id = o.local_message_id
		WHERE o.account_id = ?
		  AND m.conversation_id = ?
		  AND ` + unboundMediaIntentPredicate
	intentArgs := []any{accountID, group.conversationID}
	echoPredicate := mediaEchoPredicate
	if !group.media {
		intentQuery = `
			SELECT o.outbox_id, o.transport_request_id, o.updated_at_ms,
				CASE WHEN o.kind = 'media' THEN m.message_id ELSE '' END,
				CASE WHEN o.kind = 'media' THEN m.body ELSE '' END,
				o.state, ''
			FROM outbox AS o
			JOIN messages AS m ON m.message_id = o.local_message_id
			WHERE o.account_id = ?
			  AND m.conversation_id = ?
			  AND ((m.body = ? AND ` + unboundTextIntentPredicate + `) OR (` + unsplitCaptionPredicate + `))`
		intentArgs = append(intentArgs, group.body)
		echoPredicate = `e.body = ? AND ` + textEchoPredicate
	}
	rows, err := tx.QueryContext(ctx, intentQuery, intentArgs...)
	if err != nil {
		return 0, false, fmt.Errorf("list unbound intents: %w", err)
	}
	var intents []echoIntent
	for rows.Next() {
		var intent echoIntent
		var mime string
		if err := rows.Scan(&intent.outboxID, &intent.transportRequestID, &intent.sentAtMS, &intent.captionOf, &intent.caption, &intent.state, &mime); err != nil {
			rows.Close()
			return 0, false, fmt.Errorf("scan unbound intent: %w", err)
		}
		intent.class = mediaClass(mime)
		if intent.captionOf != "" && captionText(intent.caption) != group.body {
			continue
		}
		if finalized != nil && intent.transportRequestID == finalized.requestID && finalized.sentAtMS > 0 {
			intent.sentAtMS = finalized.sentAtMS
		}
		intents = append(intents, intent)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return 0, false, fmt.Errorf("list unbound intents: %w", err)
	}
	if len(intents) == 0 {
		return 0, false, nil
	}
	firstSent, lastSent := intents[0].sentAtMS, intents[0].sentAtMS
	for _, intent := range intents[1:] {
		firstSent, lastSent = min(firstSent, intent.sentAtMS), max(lastSent, intent.sentAtMS)
	}

	// An echo row is claimed once it is some intent's own local row: that is
	// what binding it does. A caption's echo stays a row of its own, so it is
	// claimed instead by the media send whose caption it took
	// (caption_remote_id), counted in the conversation that send's message is
	// in now: a repair can move a message without its send. Both checks are
	// per conversation, so a remote ID Google reused in another thread blocks
	// nothing here. Bounding the phone stamp too lets the conversation-time
	// index serve this, and drops rows that were stored long after they were
	// sent.
	echoArgs := []any{
		accountID, group.conversationID,
		firstSent - echoMaxLagMS - echoMaxStampSkewMS, lastSent + echoMaxLagMS + echoMaxStampSkewMS,
		firstSent - echoMaxLagMS, lastSent + echoMaxLagMS,
		echoMaxStampSkewMS, echoMaxStampSkewMS,
	}
	if !group.media {
		echoArgs = append(echoArgs, group.body)
	}
	// The last column is the type of the echo's attachment, for its class; a
	// text echo has none.
	rows, err = tx.QueryContext(ctx, `
		SELECT e.remote_message_id, e.created_at_ms,
			COALESCE((
				SELECT a.mime FROM message_attachments AS a
				WHERE a.message_id = e.message_id
				ORDER BY a.ordinal LIMIT 1
			), ''),
			COALESCE(e.legacy_send_status, '')
		FROM messages AS e
		WHERE e.account_id = ?
		  AND e.conversation_id = ?
		  AND e.occurred_at_ms BETWEEN ? AND ?
		  AND e.created_at_ms BETWEEN ? AND ?
		  AND e.occurred_at_ms BETWEEN e.created_at_ms - ? AND e.created_at_ms + ?
		  AND e.direction = 'outgoing'
		  AND e.remote_message_id NOT LIKE '` + DisplacedRemoteIDPrefix + `%'
		  AND `+echoPredicate+`
		  AND NOT EXISTS (
		      SELECT 1 FROM outbox AS o WHERE o.local_message_id = e.message_id
		  )
		  AND NOT EXISTS (
		      SELECT 1 FROM outbox AS oc
		      JOIN messages AS mc ON mc.message_id = oc.local_message_id
		      WHERE oc.account_id = e.account_id
		        AND oc.caption_remote_id = e.remote_message_id
		        AND mc.conversation_id = e.conversation_id
		  )
	`, echoArgs...)
	if err != nil {
		return 0, false, fmt.Errorf("list echo rows: %w", err)
	}
	var echoes []echoCandidate
	incomingIsRow := false
	for rows.Next() {
		var echo echoCandidate
		var mime, legacySendStatus string
		if err := rows.Scan(&echo.remoteMessageID, &echo.seenAtMS, &mime, &legacySendStatus); err != nil {
			rows.Close()
			return 0, false, fmt.Errorf("scan echo row: %w", err)
		}
		isCurrentIncoming := incoming != nil && echo.remoteMessageID == incoming.remoteMessageID
		if !isCurrentIncoming && (bridge.IsSendingSendStatus(legacySendStatus) || (incoming != nil && bridge.IsFailedSendStatus(legacySendStatus))) {
			continue
		}
		echo.class = mediaClass(mime)
		echo.status = legacySendStatus
		if isCurrentIncoming {
			incomingIsRow = true
			if incoming.status != "" {
				echo.status = incoming.status
			}
			echo.replyToRemoteID = incoming.replyToRemoteID
			echo.attachments = incoming.attachments
		}
		echoes = append(echoes, echo)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return 0, false, fmt.Errorf("list echo rows: %w", err)
	}
	if incoming != nil && !incomingIsRow && stampFitsSeen(incoming.occurredAtMS, incoming.seenAtMS) {
		// Not yet a row: either new, or a status re-delivery of a message
		// already bound to an intent (whose row then holds this remote ID),
		// or of a caption echo already claimed whose own row has not
		// projected yet.
		var bound int
		err := tx.QueryRowContext(ctx, `
			SELECT 1 FROM messages
			WHERE account_id = ? AND conversation_id = ? AND remote_message_id = ?
			UNION ALL
			SELECT 1 FROM outbox AS oc
			JOIN messages AS mc ON mc.message_id = oc.local_message_id
			WHERE oc.account_id = ? AND oc.caption_remote_id = ? AND mc.conversation_id = ?
			LIMIT 1
		`, accountID, group.conversationID, incoming.remoteMessageID,
			accountID, incoming.remoteMessageID, group.conversationID).Scan(&bound)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			echoes = append(echoes, *incoming)
		case err != nil:
			return 0, false, fmt.Errorf("read incoming echo row: %w", err)
		}
	}

	if incoming != nil && bridge.ClassifySendEvidence(incoming.status) == bridge.SendEvidenceDelivered {
		var boundUncertainReqID string
		err := tx.QueryRowContext(ctx, `
			SELECT o.transport_request_id
			FROM outbox AS o
			JOIN messages AS m ON m.message_id = o.local_message_id
			WHERE o.account_id = ?
			  AND m.conversation_id = ?
			  AND m.remote_message_id = ?
			  AND o.state = 'uncertain'
			  AND NOT EXISTS (
				SELECT 1 FROM outbox AS again WHERE again.send_again_of_outbox_id = o.outbox_id
			  )
			LIMIT 1
		`, accountID, group.conversationID, incoming.remoteMessageID).Scan(&boundUncertainReqID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return 0, false, fmt.Errorf("read bound uncertain intent: %w", err)
		}
		if err == nil && boundUncertainReqID != "" {
			confirmedAtMS := incoming.occurredAtMS
			if confirmedAtMS <= 0 {
				confirmedAtMS = incoming.seenAtMS
			}
			outcome, cerr := r.reconcileConfirmTx(ctx, tx, ReconcileRequest{
				AccountID:          accountID,
				TransportRequestID: boundUncertainReqID,
				ResultRemoteID:     incoming.remoteMessageID,
				ConfirmedAtMS:      confirmedAtMS,
			})
			if cerr != nil {
				return 0, false, cerr
			}
			if outcome == ReconcileOutcomeReconciled || outcome == ReconcileOutcomeEnriched {
				return 1, true, nil
			}
		}
	}

	changed := 0
	incomingMatched := false
	for _, pair := range pairEchoes(intents, echoes) {
		if finalized != nil && (pair.intent.transportRequestID != finalized.requestID || pair.echo.seenAtMS < finalized.calledAtMS) {
			continue
		}
		applied, err := r.applyEchoPairTx(ctx, tx, accountID, group, pair)
		if err != nil {
			return 0, false, err
		}
		if applied {
			changed++
			if incoming != nil && pair.echo.remoteMessageID == incoming.remoteMessageID {
				incomingMatched = true
			}
		}
	}
	return changed, incomingMatched, nil
}

// applyEchoPairTx acts on one pair and reports whether it changed durable
// state. A send is reconciled to its echo, which merges any echo row into the
// send's local row (repointLocalMessage); an uncertain media send still
// awaiting its caption's echo is only bound to its image's
// (bindUncertainMediaTx). A caption is split from its media send's local row
// (splitCaptionTx); the echo keeps its own row, or projects as one.
func (r *OutboxRepository) applyEchoPairTx(
	ctx context.Context,
	tx *sql.Tx,
	accountID string,
	group echoGroup,
	pair echoPair,
) (bool, error) {
	if pair.intent.captionOf == "" {
		confirmedAtMS := pair.echo.occurredAtMS
		if confirmedAtMS <= 0 {
			confirmedAtMS = pair.echo.seenAtMS
		}
		var displaced *DisplacedEchoSnapshot
		if pair.echo.remoteMessageID != "" {
			legacyStatus := pair.echo.status
			occurredAtMS := pair.echo.occurredAtMS
			if occurredAtMS <= 0 {
				occurredAtMS = pair.echo.seenAtMS
			}
			displaced = &DisplacedEchoSnapshot{
				RemoteMessageID:      pair.echo.remoteMessageID,
				Direction:            string(MessageDirectionOutgoing),
				Body:                 group.body,
				LegacySendStatus:     &legacyStatus,
				LegacySendStatusAtMS: occurredAtMS,
				State:                string(MessageStateActive),
				OccurredAtMS:         occurredAtMS,
			}
			if pair.echo.replyToRemoteID != "" {
				rt := pair.echo.replyToRemoteID
				displaced.ReplyToRemoteID = &rt
			}
			if len(pair.echo.attachments) > 0 {
				displaced.Attachments = pair.echo.attachments
			}
		}
		if pair.intent.awaitsCaption() {
			return r.bindUncertainMediaTx(ctx, tx, accountID, pair.intent.transportRequestID, pair.echo.remoteMessageID, true, bridge.ClassifySendEvidence(pair.echo.status), displaced)
		}
		outcome, err := r.reconcileConfirmTx(ctx, tx, ReconcileRequest{
			AccountID:          accountID,
			TransportRequestID: pair.intent.transportRequestID,
			ResultRemoteID:     pair.echo.remoteMessageID,
			ConfirmedAtMS:      confirmedAtMS,
			CorrelateOnly:      bridge.IsNonEditableSendStatus(pair.echo.status),
			Heuristic:          true,
			Evidence:           bridge.ClassifySendEvidence(pair.echo.status),
			FromEcho:           true,
			DisplacedEcho:      displaced,
		})
		if err != nil {
			return false, err
		}
		return outcome == ReconcileOutcomeReconciled || outcome == ReconcileOutcomeEnriched, nil
	}
	if bridge.IsFailedSendStatus(pair.echo.status) {
		res, err := tx.ExecContext(ctx, `
			UPDATE outbox SET caption_failed = 1 WHERE outbox_id = ? AND caption_failed = 0
		`, pair.intent.outboxID)
		if err != nil {
			return false, fmt.Errorf("mark failed caption on outbox %q: %w", pair.intent.outboxID, err)
		}
		affected, err := res.RowsAffected()
		return err == nil && affected > 0, err
	}
	if bridge.ClassifySendEvidence(pair.echo.status) != bridge.SendEvidenceDelivered {
		return false, nil
	}
	nowMS, err := r.nowMS("split caption")
	if err != nil {
		return false, err
	}
	return r.splitCaptionTx(
		ctx,
		tx,
		nowMS,
		pair.intent.outboxID,
		pair.intent.captionOf,
		pair.intent.caption,
		pair.echo.remoteMessageID,
		true,
	)
}

// bindUncertainMediaTx binds the uncertain media send transportRequestID to
// its image's echo, remoteID, as reconcileConfirmTx would, but leaves it
// uncertain with its error: the send records the image's remote ID, and its
// local row takes it, merging any echo row (repointLocalMessage). Bound, the
// send is never paired with another image echo, and an idempotent replay of
// it still matches its row (isRequestBoundOrConfirmedRemoteID). Its caption's
// echo settles it (splitCaptionTx); until then the user can send it again.
// It reports false, changing nothing, when the send is no longer an unbound
// uncertain media send.
func (r *OutboxRepository) bindUncertainMediaTx(
	ctx context.Context,
	tx *sql.Tx,
	accountID string,
	transportRequestID string,
	remoteID string,
	heuristic bool,
	evidence string,
	displacedHint *DisplacedEchoSnapshot,
) (bool, error) {
	nowMS, err := r.nowMS("bind uncertain media send")
	if err != nil {
		return false, err
	}
	var existingHeur int
	var prevRemoteID sql.NullString
	_ = tx.QueryRowContext(ctx, `
		SELECT heuristic_echo, result_remote_id FROM outbox
		WHERE account_id = ? AND transport_request_id = ? AND kind = 'media' AND state = 'uncertain'
	`, accountID, transportRequestID).Scan(&existingHeur, &prevRemoteID)
	priorRemoteID := transportRequestID
	if prevRemoteID.Valid && prevRemoteID.String != "" {
		priorRemoteID = prevRemoteID.String
	}

	var outboxID string
	var localMessageID sql.NullString
	err = tx.QueryRowContext(ctx, `
		UPDATE outbox
		SET result_remote_id = ?,
			heuristic_echo = CASE WHEN ? = 0 THEN 0 ELSE MAX(heuristic_echo, ?) END,
			updated_at_ms = MAX(updated_at_ms, ?)
		WHERE account_id = ?
		  AND transport_request_id = ?
		  AND kind = 'media'
		  AND state = 'uncertain'
		  AND (result_remote_id IS NULL OR result_remote_id = transport_request_id OR (heuristic_echo = 1 AND ? = 0))
		RETURNING outbox_id, local_message_id
	`, remoteID, boolToInt(heuristic), boolToInt(heuristic), nowMS, accountID, transportRequestID, boolToInt(heuristic)).Scan(&outboxID, &localMessageID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("bind uncertain media send %q to its image's echo %q: %w", transportRequestID, remoteID, err)
	}
	if localMessageID.Valid {
		if err := r.repointLocalMessageWithDisplaced(ctx, tx, accountID, localMessageID.String, priorRemoteID, remoteID, heuristic, existingHeur != 0, evidence, displacedHint); err != nil {
			return false, fmt.Errorf("bind uncertain media send %q: outbox item %q: %w", transportRequestID, outboxID, err)
		}
		if evidence == bridge.SendEvidenceDelivered {
			if _, err := tx.ExecContext(ctx, `
				UPDATE messages
				SET legacy_send_status = COALESCE(NULLIF(trim(legacy_send_status), ''), 'OUTGOING_DELIVERED'),
					updated_at_ms = MAX(updated_at_ms, ?)
				WHERE message_id = ?
				  AND direction = 'outgoing'
				  AND (legacy_send_status IS NULL OR trim(legacy_send_status) = '' OR legacy_send_status IN ('OUTGOING_SENDING', 'OUTGOING_RESENDING', 'OUTGOING_YET_TO_SEND'))
			`, nowMS, localMessageID.String); err != nil {
				return false, fmt.Errorf("record image delivery evidence for %q: %w", localMessageID.String, err)
			}
		}
	}
	return true, nil
}

// splitCaptionTx moves the caption of media send outboxID out of its sent
// message messageID, now that the caption's echo, echoRemoteID, is in: the
// message keeps the image, and the echo's own row shows the caption. A
// reply's quote goes with the caption, since the Google adapter sends the
// quote with the caption and not with the image. It is the only way either
// leaves the message: the image's own frames keep them (keepSentCaption).
// The send then claims the echo as its caption's (caption_remote_id), so no
// later frame pairs it again. An uncertain send its image's echo already
// bound (bindUncertainMediaTx) is then confirmed: both of its messages are
// in. It reports false, changing nothing, when the message no longer shows
// caption. Otherwise it leaves the send's updated_at_ms alone: for an unbound
// send that is when it went out, which its image's echo still pairs against.
func (r *OutboxRepository) splitCaptionTx(
	ctx context.Context,
	tx *sql.Tx,
	nowMS int64,
	outboxID string,
	messageID string,
	caption string,
	echoRemoteID string,
	heuristic bool,
) (bool, error) {
	result, err := tx.ExecContext(ctx, `
		UPDATE messages
		SET body = '',
			reply_to_remote_id = NULL,
			updated_at_ms = MAX(updated_at_ms, ?)
		WHERE message_id = ? AND body = ?
	`, nowMS, messageID, caption)
	if err != nil {
		return false, fmt.Errorf("split caption from message %q: %w", messageID, err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("split caption from message %q: read rows affected: %w", messageID, err)
	}
	if affected != 1 {
		return false, nil
	}
	result, err = tx.ExecContext(ctx, `
		UPDATE outbox
		SET caption_remote_id = ?,
			caption_failed = 0,
			unresolved_caption = 0
		WHERE outbox_id = ? AND caption_remote_id IS NULL
	`, echoRemoteID, outboxID)
	if err != nil {
		return false, fmt.Errorf("claim caption echo %q for outbox item %q: %w", echoRemoteID, outboxID, err)
	}
	affected, err = result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("claim caption echo %q for outbox item %q: read rows affected: %w", echoRemoteID, outboxID, err)
	}
	if affected != 1 {
		return false, fmt.Errorf("claim caption echo %q for outbox item %q: its caption already has an echo", echoRemoteID, outboxID)
	}
	if heuristic {
		if _, err := tx.ExecContext(ctx, `
			UPDATE outbox
			SET caption_heuristic = 1
			WHERE outbox_id = ?
		`, outboxID); err != nil {
			return false, fmt.Errorf("record heuristic caption provenance for outbox item %q: %w", outboxID, err)
		}
	}
	// Only settle an uncertain media send when both its bound image AND its
	// caption have positive delivery evidence.
	var imgStatus sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT legacy_send_status FROM messages WHERE message_id = ?`, messageID).Scan(&imgStatus); err == nil &&
		imgStatus.Valid && bridge.ClassifySendEvidence(imgStatus.String) == bridge.SendEvidenceDelivered {
		if _, err := tx.ExecContext(ctx, `
			UPDATE outbox
			SET state = 'confirmed',
				error_class = NULL,
				error_code = NULL,
				error_detail = NULL,
				next_attempt_at_ms = NULL,
				confirmed_at_ms = COALESCE(confirmed_at_ms, ?),
				updated_at_ms = MAX(updated_at_ms, ?)
			WHERE outbox_id = ?
			  AND kind = 'media'
			  AND state = 'uncertain'
			  AND caption_failed = 0
			  AND result_remote_id IS NOT NULL
			  AND result_remote_id <> ''
			  AND result_remote_id <> transport_request_id
		`, nowMS, nowMS, outboxID); err != nil {
			return false, fmt.Errorf("settle outbox item %q on its caption's echo %q: %w", outboxID, echoRemoteID, err)
		}
	}
	return true, nil
}

// ReconcileCaptionEcho applies the echo of a media send's caption that names
// the send's transport request (see bridge.CaptionParentRequestID; req holds
// the parent's ID): the caption moves out of the sent message, and an
// uncertain send its image's echo bound is confirmed, as when its echo is
// paired by content (splitCaptionTx). The tag is exact, so neither
// the echo's text nor its timing is checked. It returns Reconciled when the
// caption moved, Noop when its echo is already claimed or the send has not
// gone out yet (a status re-delivery or the startup repair finishes it), and
// NotFound when no media send has that request ID.
func (r *OutboxRepository) ReconcileCaptionEcho(
	ctx context.Context,
	req ReconcileRequest,
) (ReconcileOutcome, error) {
	checks := []struct {
		name  string
		value string
	}{
		{name: "account ID", value: req.AccountID},
		{name: "transport request ID", value: req.TransportRequestID},
		{name: "remote result ID", value: req.ResultRemoteID},
	}
	for _, check := range checks {
		if strings.TrimSpace(check.value) == "" {
			return "", fmt.Errorf("reconcile caption echo: %s is empty", check.name)
		}
	}

	tx, err := r.store.db.BeginTx(ctx, nil)
	if err != nil {
		return "", fmt.Errorf("reconcile caption echo: begin transaction: %w", err)
	}
	defer tx.Rollback()

	var (
		outboxID         string
		state            OutboxState
		errorCode        string
		claimed          sql.NullString
		captionHeuristic int
		messageID        string
		body             string
	)
	err = tx.QueryRowContext(ctx, `
		SELECT o.outbox_id, o.state, COALESCE(o.error_code, ''), o.caption_remote_id, o.caption_heuristic, m.message_id, m.body
		FROM outbox AS o
		JOIN messages AS m ON m.message_id = o.local_message_id
		WHERE o.account_id = ? AND o.transport_request_id = ? AND o.kind = 'media'
	`, req.AccountID, req.TransportRequestID).Scan(&outboxID, &state, &errorCode, &claimed, &captionHeuristic, &messageID, &body)
	if errors.Is(err, sql.ErrNoRows) {
		return ReconcileOutcomeNotFound, nil
	}
	if err != nil {
		return "", fmt.Errorf("reconcile caption echo: read media send: %w", err)
	}
	if state == OutboxUncertain &&
		(errorCode == "send_media_caption_not_sent" || errorCode == "transport_timeout_caption_not_sent") {
		return ReconcileOutcomeNoop, nil
	}
	if claimed.Valid {
		if captionHeuristic == 0 {
			return ReconcileOutcomeNoop, nil
		}
		nowMS, err := r.nowMS("reconcile heuristic caption echo")
		if err != nil {
			return "", err
		}
		if req.CorrelateOnly {
			if _, err := tx.ExecContext(ctx, `
				UPDATE outbox
				SET caption_remote_id = NULL,
					caption_heuristic = 0,
					caption_failed = 1,
					unresolved_caption = 1,
					state = CASE WHEN state = 'confirmed' THEN 'uncertain' ELSE state END,
					error_class = CASE WHEN state = 'confirmed' THEN 'transient' ELSE error_class END,
					error_code = CASE WHEN state = 'confirmed' THEN 'send_media_caption_not_sent' ELSE error_code END,
					error_detail = CASE WHEN state = 'confirmed' THEN 'tagged caption delivery failed after heuristic pairing' ELSE error_detail END,
					updated_at_ms = MAX(updated_at_ms, ?)
				WHERE outbox_id = ?
			`, nowMS, outboxID); err != nil {
				return "", fmt.Errorf("reconcile caption echo: fail heuristic caption: %w", err)
			}
			if err := commitReconcile(tx, ReconcileOutcomeReconciled, req.TransportRequestID); err != nil {
				return "", err
			}
			return ReconcileOutcomeReconciled, nil
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE outbox
			SET caption_remote_id = ?,
				caption_heuristic = 0,
				caption_failed = 0,
				unresolved_caption = 0,
				updated_at_ms = MAX(updated_at_ms, ?)
			WHERE outbox_id = ?
		`, req.ResultRemoteID, nowMS, outboxID); err != nil {
			return "", fmt.Errorf("reconcile caption echo: upgrade heuristic caption: %w", err)
		}
		var imgStatus sql.NullString
		if err := tx.QueryRowContext(ctx, `SELECT legacy_send_status FROM messages WHERE message_id = ?`, messageID).Scan(&imgStatus); err == nil &&
			imgStatus.Valid && bridge.ClassifySendEvidence(imgStatus.String) == bridge.SendEvidenceDelivered {
			if _, err := tx.ExecContext(ctx, `
				UPDATE outbox
				SET state = 'confirmed',
					error_class = NULL,
					error_code = NULL,
					error_detail = NULL,
					next_attempt_at_ms = NULL,
					confirmed_at_ms = COALESCE(confirmed_at_ms, ?),
					updated_at_ms = MAX(updated_at_ms, ?)
				WHERE outbox_id = ?
				  AND kind = 'media'
				  AND state = 'uncertain'
				  AND caption_failed = 0
				  AND result_remote_id IS NOT NULL
				  AND result_remote_id <> ''
				  AND result_remote_id <> transport_request_id
			`, nowMS, nowMS, outboxID); err != nil {
				return "", fmt.Errorf("reconcile caption echo: confirm upgraded media send: %w", err)
			}
		}
		if err := commitReconcile(tx, ReconcileOutcomeEnriched, req.TransportRequestID); err != nil {
			return "", err
		}
		return ReconcileOutcomeEnriched, nil
	}
	switch state {
	case OutboxConfirmed, OutboxUncertain, OutboxStoreFailed:
	case OutboxDispatching:
		if !req.CorrelateOnly {
			nowMS, err := r.nowMS("record early caption echo")
			if err != nil {
				return "", err
			}
			if _, err := tx.ExecContext(ctx, `
				UPDATE outbox
				SET early_caption_remote_id = ?,
					early_caption_evidence = ?,
					updated_at_ms = MAX(updated_at_ms, ?)
				WHERE outbox_id = ? AND state = 'dispatching' AND early_caption_remote_id IS NULL
			`, req.ResultRemoteID, bridge.SendEvidenceDelivered, nowMS, outboxID); err != nil {
				return "", fmt.Errorf("reconcile caption echo: record early caption: %w", err)
			}
			if err := commitReconcile(tx, ReconcileOutcomeEnriched, req.TransportRequestID); err != nil {
				return "", err
			}
			return ReconcileOutcomeEnriched, nil
		}
	default:
		return ReconcileOutcomeNoop, nil
	}
	if req.CorrelateOnly {
		if _, err := tx.ExecContext(ctx, `
			UPDATE outbox SET caption_failed = 1 WHERE outbox_id = ?
		`, outboxID); err != nil {
			return "", fmt.Errorf("reconcile caption echo: mark caption failed: %w", err)
		}
		if err := commitReconcile(tx, ReconcileOutcomeReconciled, req.TransportRequestID); err != nil {
			return "", err
		}
		return ReconcileOutcomeReconciled, nil
	}

	nowMS, err := r.nowMS("reconcile caption echo")
	if err != nil {
		return "", err
	}
	// The body as stored, which the image's frames leave alone
	// (keepSentCaption). A build before that erased it on the image echo's
	// projection, leaving only the quote and the claim to change.
	applied, err := r.splitCaptionTx(ctx, tx, nowMS, outboxID, messageID, body, req.ResultRemoteID, false)
	if err != nil {
		return "", fmt.Errorf("reconcile caption echo: %w", err)
	}
	if !applied {
		return ReconcileOutcomeNoop, nil
	}
	if err := commitReconcile(tx, ReconcileOutcomeReconciled, req.TransportRequestID); err != nil {
		return "", err
	}
	return ReconcileOutcomeReconciled, nil
}

// ReconcileUncorrelatedEcho pairs the sends in an echo's group (see
// echoGroup) with their echoes, counting the echo itself (see pairEchoes),
// and acts on each pair. It returns Enriched or Reconciled when the echo was
// paired with a send, Noop when other pairs changed (an earlier echo row
// merged) or nothing applied, and NotFound when the conversation has no
// unbound send the echo could belong to (a message sent from the phone
// itself). An echo with both an attachment and text is never one of a send
// from here, which sends a caption as a message of its own, and is NotFound.
// ConfirmBoundUncertain promotes an already-bound uncertain outbox row to
// confirmed when positive delivery evidence arrives for its bound remote ID.
func (r *OutboxRepository) ConfirmBoundUncertain(
	ctx context.Context,
	req UncorrelatedEchoRequest,
) (ReconcileOutcome, error) {
	if strings.TrimSpace(req.AccountID) == "" ||
		strings.TrimSpace(req.RemoteConversationID) == "" ||
		strings.TrimSpace(req.RemoteMessageID) == "" {
		return ReconcileOutcomeNotFound, nil
	}
	if bridge.ClassifySendEvidence(req.Status) != bridge.SendEvidenceDelivered {
		return ReconcileOutcomeNotFound, nil
	}
	tx, err := r.store.db.BeginTx(ctx, nil)
	if err != nil {
		return "", fmt.Errorf("confirm bound uncertain: begin transaction: %w", err)
	}
	defer tx.Rollback()

	var boundUncertainReqID string
	var boundHeuristicEcho int
	err = tx.QueryRowContext(ctx, `
		SELECT o.transport_request_id, o.heuristic_echo
		FROM outbox AS o
		JOIN messages AS m ON m.message_id = o.local_message_id
		JOIN conversations AS c ON c.conversation_id = m.conversation_id
		WHERE o.account_id = ?
		  AND c.remote_conversation_id = ?
		  AND m.remote_message_id = ?
		  AND o.state = 'uncertain'
		  AND NOT EXISTS (
			SELECT 1 FROM outbox AS again WHERE again.send_again_of_outbox_id = o.outbox_id
		  )
		LIMIT 1
	`, req.AccountID, req.RemoteConversationID, req.RemoteMessageID).Scan(&boundUncertainReqID, &boundHeuristicEcho)
	if errors.Is(err, sql.ErrNoRows) {
		return ReconcileOutcomeNotFound, nil
	}
	if err != nil {
		return "", fmt.Errorf("confirm bound uncertain: %w", err)
	}
	if boundUncertainReqID == "" {
		return ReconcileOutcomeNotFound, nil
	}
	confirmedAtMS := req.OccurredAtMS
	if confirmedAtMS <= 0 {
		confirmedAtMS = req.SeenAtMS
	}
	outcome, err := r.reconcileConfirmTx(ctx, tx, ReconcileRequest{
		AccountID:          req.AccountID,
		TransportRequestID: boundUncertainReqID,
		ResultRemoteID:     req.RemoteMessageID,
		ConfirmedAtMS:      confirmedAtMS,
		Heuristic:          boundHeuristicEcho != 0,
		Evidence:           bridge.ClassifySendEvidence(req.Status),
		FromEcho:           true,
	})
	if err != nil {
		return "", err
	}
	if outcome != ReconcileOutcomeNotFound && outcome != ReconcileOutcomeNoop {
		if err := tx.Commit(); err != nil {
			return "", fmt.Errorf("confirm bound uncertain: commit: %w", err)
		}
	}
	return outcome, nil
}

func (r *OutboxRepository) ReconcileUncorrelatedEcho(
	ctx context.Context,
	req UncorrelatedEchoRequest,
) (ReconcileOutcome, error) {
	checks := []struct {
		name  string
		value string
	}{
		{name: "account ID", value: req.AccountID},
		{name: "remote conversation ID", value: req.RemoteConversationID},
		{name: "remote message ID", value: req.RemoteMessageID},
	}
	if !req.Media {
		checks = append(checks, struct {
			name  string
			value string
		}{name: "body", value: req.Body})
	}
	for _, check := range checks {
		if strings.TrimSpace(check.value) == "" {
			return "", fmt.Errorf("reconcile uncorrelated echo: %s is empty", check.name)
		}
	}
	if req.SeenAtMS <= 0 || req.OccurredAtMS <= 0 {
		return "", fmt.Errorf("reconcile uncorrelated echo: receipt or occurrence time is not positive")
	}
	if req.Media && strings.TrimSpace(req.Body) != "" {
		return ReconcileOutcomeNotFound, nil
	}

	if bridge.ClassifySendEvidence(req.Status) == bridge.SendEvidenceDelivered {
		outcome, err := r.ConfirmBoundUncertain(ctx, req)
		if err != nil {
			return "", err
		}
		if outcome != ReconcileOutcomeNotFound {
			return outcome, nil
		}
	}

	// Most outgoing frames (sent from the phone, or status re-deliveries of a
	// bound send) have no unbound send to pair with: answer them from a read,
	// without taking the write lock.
	// A text send is found by its body; an unsplit caption by its captionText,
	// which SQL cannot compute, so it is checked here.
	findQuery := `
		SELECT m.conversation_id, ''
		FROM outbox AS o
		JOIN messages AS m ON m.message_id = o.local_message_id
		JOIN conversations AS c ON c.conversation_id = m.conversation_id
		WHERE o.account_id = ?
		  AND c.remote_conversation_id = ?
		  AND ` + unboundMediaIntentPredicate + `
		LIMIT 1`
	findArgs := []any{req.AccountID, req.RemoteConversationID}
	if !req.Media {
		findQuery = `
			SELECT m.conversation_id, CASE WHEN o.kind = 'media' THEN m.body ELSE '' END
			FROM outbox AS o
			JOIN messages AS m ON m.message_id = o.local_message_id
			JOIN conversations AS c ON c.conversation_id = m.conversation_id
			WHERE o.account_id = ?
			  AND c.remote_conversation_id = ?
			  AND ((m.body = ? AND ` + unboundTextIntentPredicate + `) OR (` + unsplitCaptionPredicate + `))`
		findArgs = append(findArgs, req.Body)
	}
	group := echoGroup{media: req.Media}
	if !req.Media {
		group.body = req.Body
	}
	rows, err := r.store.db.QueryContext(ctx, findQuery, findArgs...)
	if err != nil {
		return "", fmt.Errorf("reconcile uncorrelated echo: find unbound sends: %w", err)
	}
	for rows.Next() {
		var conversationID, caption string
		if err := rows.Scan(&conversationID, &caption); err != nil {
			rows.Close()
			return "", fmt.Errorf("reconcile uncorrelated echo: scan unbound send: %w", err)
		}
		if caption == "" || captionText(caption) == req.Body {
			group.conversationID = conversationID
			break
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return "", fmt.Errorf("reconcile uncorrelated echo: find unbound sends: %w", err)
	}
	if group.conversationID == "" {
		return ReconcileOutcomeNotFound, nil
	}

	tx, err := r.store.db.BeginTx(ctx, nil)
	if err != nil {
		return "", fmt.Errorf("reconcile uncorrelated echo: begin transaction: %w", err)
	}
	defer tx.Rollback()
	changed, incomingMatched, err := r.reconcileEchoGroupTx(ctx, tx, req.AccountID, group, &echoCandidate{
		remoteMessageID: req.RemoteMessageID,
		seenAtMS:        req.SeenAtMS,
		occurredAtMS:    req.OccurredAtMS,
		class:           mediaClass(req.MIME),
		status:          req.Status,
		replyToRemoteID: req.ReplyToRemoteID,
		attachments:     req.Attachments,
	}, nil)
	if err != nil {
		return "", fmt.Errorf("reconcile uncorrelated echo: %w", err)
	}
	if changed > 0 {
		if err := tx.Commit(); err != nil {
			return "", fmt.Errorf("reconcile uncorrelated echo: commit: %w", err)
		}
	}
	if incomingMatched {
		return ReconcileOutcomeEnriched, nil
	}
	return ReconcileOutcomeNoop, nil
}

// PairStoredMediaEchoes pairs media send outboxID, whose outcome the
// dispatcher just recorded, with an image echo stored while it was
// dispatching: until the outcome is in, no echo pairs with the send
// (sendWentOutPredicate), so one that came meanwhile projected as a message
// of its own. The Google adapter sends a caption after the image, in a call
// that can run up to its timeout, so the image's echo can come well before
// the outcome, and is measured from when the image went out, imageSentAtMS
// (zero when the sender did not report it: then from updated_at_ms, as
// elsewhere). calledAtMS is when the send's transport call started: no echo
// first seen before it can be the send's (see finalizedSend). The group is
// aligned as the live path aligns it (pairEchoes), but only this send's pair
// is acted on. It reports how many pairs changed durable state, 0 when the
// send is not an unbound Google media send that went out.
func (r *OutboxRepository) PairStoredMediaEchoes(
	ctx context.Context,
	outboxID string,
	calledAtMS int64,
	imageSentAtMS int64,
) (int, error) {
	if strings.TrimSpace(outboxID) == "" {
		return 0, fmt.Errorf("pair stored media echoes: outbox ID is empty")
	}
	// Answer a send with nothing to pair (another platform, already bound,
	// or not gone out) from a read, without taking the write lock.
	var accountID, conversationID, requestID, kind, body string
	err := r.store.db.QueryRowContext(ctx, `
		SELECT o.account_id, m.conversation_id, o.transport_request_id, o.kind, m.body
		FROM outbox AS o
		JOIN accounts AS a ON a.account_id = o.account_id
		JOIN messages AS m ON m.message_id = o.local_message_id
		WHERE o.outbox_id = ?
		  AND a.bridge_key = 'google_messages'
		  AND o.kind IN ('media', 'text')
		  AND `+unboundIntentPredicate, outboxID).Scan(&accountID, &conversationID, &requestID, &kind, &body)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("pair stored media echoes of %q: read send: %w", outboxID, err)
	}

	tx, err := r.store.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("pair stored media echoes of %q: begin transaction: %w", outboxID, err)
	}
	defer tx.Rollback()
	grp := echoGroup{
		conversationID: conversationID,
		media:          kind == string(OutboxKindMedia),
	}
	if !grp.media {
		grp.body = body
	}
	changed, _, err := r.reconcileEchoGroupTx(ctx, tx, accountID, grp, nil, &finalizedSend{
		requestID:  requestID,
		calledAtMS: calledAtMS,
		sentAtMS:   imageSentAtMS,
	})
	if err != nil {
		return 0, fmt.Errorf("pair stored media echoes of %q: %w", outboxID, err)
	}
	if changed > 0 {
		if err := tx.Commit(); err != nil {
			return 0, fmt.Errorf("pair stored media echoes of %q: commit: %w", outboxID, err)
		}
	}
	return changed, nil
}

// EchoDuplicateRepairReport counts what RepairUncorrelatedEchoDuplicates saw.
type EchoDuplicateRepairReport struct {
	// Attached is the number of sent media messages given the image they sent
	// (see BackfillOutgoingMediaAttachments).
	Attached int
	// Groups is the number of echo groups with unbound sends or unsplit
	// captions.
	Groups int
	// Merged is the number of sends paired with their echo, captions
	// included.
	Merged int
	// Failed is the number of groups whose repair failed and rolled back.
	Failed int
}

// RepairUncorrelatedEchoDuplicates pairs every Google conversation's unbound
// sends and unsplit captions with their echo rows, exactly as the live path
// does (see pairEchoes), and acts on each pair, merging an echo row into its
// send's local row. Sent media messages first get the image they sent
// (BackfillOutgoingMediaAttachments), so that a merge keeps it rather than the
// echo's copy. Each echo group is repaired in its own transaction; a group
// that fails is counted and skipped so it cannot block the rest. It is
// idempotent: a repaired send is bound, and a split caption gone from its
// send with its echo claimed, so neither is selected again.
func (r *OutboxRepository) RepairUncorrelatedEchoDuplicates(ctx context.Context) (EchoDuplicateRepairReport, error) {
	var report EchoDuplicateRepairReport
	attached, err := r.BackfillOutgoingMediaAttachments(ctx)
	if err != nil {
		return report, fmt.Errorf("repair echo duplicates: %w", err)
	}
	report.Attached = attached

	// The third column is the group's kind: 0 a text send, 1 an unsplit
	// caption (grouped by its captionText), 2 a media send.
	rows, err := r.store.db.QueryContext(ctx, `
		SELECT DISTINCT o.account_id, m.conversation_id,
			CASE WHEN o.kind = 'media' THEN 1 ELSE 0 END, m.body
		FROM outbox AS o
		JOIN accounts AS a ON a.account_id = o.account_id
		JOIN messages AS m ON m.message_id = o.local_message_id
		WHERE a.bridge_key = 'google_messages'
		  AND m.body <> ''
		  AND ((`+unboundTextIntentPredicate+`) OR (`+unsplitCaptionPredicate+`))
		UNION
		SELECT DISTINCT o.account_id, m.conversation_id, 2, ''
		FROM outbox AS o
		JOIN accounts AS a ON a.account_id = o.account_id
		JOIN messages AS m ON m.message_id = o.local_message_id
		WHERE a.bridge_key = 'google_messages'
		  AND `+unboundMediaIntentPredicate)
	if err != nil {
		return report, fmt.Errorf("repair echo duplicates: list groups: %w", err)
	}
	type accountGroup struct {
		accountID string
		group     echoGroup
	}
	var groups []accountGroup
	seen := map[accountGroup]bool{}
	for rows.Next() {
		var g accountGroup
		var kind int
		if err := rows.Scan(&g.accountID, &g.group.conversationID, &kind, &g.group.body); err != nil {
			rows.Close()
			return report, fmt.Errorf("repair echo duplicates: scan group: %w", err)
		}
		switch kind {
		case 1:
			g.group.body = captionText(g.group.body)
		case 2:
			g.group.media = true
		}
		if (!g.group.media && g.group.body == "") || seen[g] {
			continue
		}
		seen[g] = true
		groups = append(groups, g)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return report, fmt.Errorf("repair echo duplicates: list groups: %w", err)
	}
	report.Groups = len(groups)

	var errs []error
	for _, g := range groups {
		merged, err := r.repairEchoGroup(ctx, g.accountID, g.group)
		if err != nil {
			report.Failed++
			errs = append(errs, err)
			continue
		}
		report.Merged += merged
	}
	return report, errors.Join(errs...)
}

func (r *OutboxRepository) repairEchoGroup(ctx context.Context, accountID string, group echoGroup) (int, error) {
	tx, err := r.store.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("repair echo duplicates in %q: begin transaction: %w", group.conversationID, err)
	}
	defer tx.Rollback()
	changed, _, err := r.reconcileEchoGroupTx(ctx, tx, accountID, group, nil, nil)
	if err != nil {
		return 0, fmt.Errorf("repair echo duplicates in %q: %w", group.conversationID, err)
	}
	if changed > 0 {
		if err := tx.Commit(); err != nil {
			return 0, fmt.Errorf("repair echo duplicates in %q: commit: %w", group.conversationID, err)
		}
	}
	return changed, nil
}

// BackfillOutgoingMediaAttachments gives each sent media message that has no
// attachment the image its send carried, as a new send gets it when it is
// queued (insertOutgoingMessageAttachment). Before that, a sent image showed
// as an empty message beside its echo. It is idempotent and reports how many
// messages it changed.
func (r *OutboxRepository) BackfillOutgoingMediaAttachments(ctx context.Context) (int, error) {
	nowMS, err := r.nowMS("backfill sent media attachments")
	if err != nil {
		return 0, err
	}
	result, err := r.store.db.ExecContext(ctx, `
		INSERT INTO message_attachments (
			message_id,
			ordinal,
			filename,
			mime,
			size_bytes,
			state,
			blob_hash,
			created_at_ms,
			updated_at_ms
		)
		SELECT m.message_id, 0, oa.filename, oa.mime, oa.size_bytes, 'downloaded', oa.blob_hash, ?, ?
		FROM outbox AS o
		JOIN outbox_attachments AS oa ON oa.outbox_id = o.outbox_id AND oa.ordinal = 0
		JOIN messages AS m ON m.message_id = o.local_message_id
		WHERE o.kind = 'media'
		  AND m.direction = 'outgoing'
		  AND NOT EXISTS (
			SELECT 1 FROM message_attachments AS a WHERE a.message_id = m.message_id
		  )
	`, nowMS, nowMS)
	if err != nil {
		return 0, fmt.Errorf("backfill sent media attachments: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("backfill sent media attachments: read rows affected: %w", err)
	}
	return int(affected), nil
}
