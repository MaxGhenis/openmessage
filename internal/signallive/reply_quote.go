package signallive

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/maxghenis/openmessage/internal/db"
)

// ReplyTarget is the message a durable Signal send quotes. RemoteID names it.
// The other fields describe the stored message; the v2 dispatcher fills them
// from the v2 store (bridge.MessageRef). A zero SentAt means they are absent,
// and the quote is resolved from the legacy store by RemoteID
// (signalQuoteSpec). Outgoing reports that this account sent the message;
// resolveQuoteSpec does not read it and still takes an empty AuthorID as this
// account. DisplacedOutgoing marks a historical outgoing message sent by a
// previous Signal account on this installation; resolveQuoteSpec uses it to
// accept the authoritative numeric send timestamp in RemoteID even when
// AuthorID is not the currently active account. ProvisionalRemoteID reports
// that RemoteID is still the request ID of this account's send;
// resolveQuoteSpec does not read it either.
type ReplyTarget struct {
	RemoteID            string
	AuthorID            string
	AuthorACI           string
	Outgoing            bool
	DisplacedOutgoing   bool
	ProvisionalRemoteID bool
	SentAt              time.Time
	Text                string
	HasAttachment       bool
	AttachmentMIME      string
}

// Quote parameter rules for resolving target against account: Signal
// identifies the quoted message by its author and sent timestamp.
//
// An empty AuthorID, or one matching account, quotes this account; any other
// author goes through resolveAuthor, which maps an ACI to its number when the
// contact is known.
//
// The timestamp is SentAt, the stored occurred time. The v2 decoder sets it
// to the Signal sent timestamp, and so does the migration for every message
// the legacy store took from Signal, but not for a text sent from the legacy
// desktop path: that row kept its completion time and a "local:<sha1>" ID,
// so a quote of it carries the completion time (a limitation the legacy
// store already had, not one this path adds). One more case differs. A
// message this account sent through the v2 outbox keeps its submit time as
// its occurred time, while confirming the send set its remote ID to the
// timestamp signal-cli reported. So for a message this account wrote, a
// RemoteID that is a decimal timestamp wins over SentAt. Every v2 writer gives
// such messages either that timestamp or a non-numeric ID ("local:<sha1>"
// aliases, unconfirmed request IDs). Incoming messages carry SHA-1 IDs and
// always use SentAt.
//
// The quoted text is the trimmed body, else a placeholder naming the first
// attachment's kind, else "Attachment".
type signalQuoteSpec struct {
	timestampMS int64
	author      string
	message     string
}

func (s signalQuoteSpec) args() []string {
	if s.timestampMS <= 0 {
		return nil
	}
	return []string{
		"--quote-timestamp", strconv.FormatInt(s.timestampMS, 10),
		"--quote-author", s.author,
		"--quote-message", s.message,
	}
}

// QuoteArgs formats resolved quote fields for a reply to target sent from account.
func QuoteArgs(target ReplyTarget, account string, resolveAuthor func(string) string) ([]string, error) {
	spec, err := resolveQuoteSpec("", target, account, resolveAuthor)
	if err != nil {
		return nil, err
	}
	return spec.args(), nil
}

// QuoteArgsForConversation formats resolved quote fields while verifying
// ownership of "<ts>:<40-hex>" collision-fallback remote IDs against
// (conversationID, account).
func QuoteArgsForConversation(conversationID string, target ReplyTarget, account string, resolveAuthor func(string) string) ([]string, error) {
	spec, err := resolveQuoteSpec(conversationID, target, account, resolveAuthor)
	if err != nil {
		return nil, err
	}
	return spec.args(), nil
}

func applyQuoteRPCParams(params map[string]any, spec signalQuoteSpec) {
	if spec.timestampMS <= 0 {
		return
	}
	params["quoteTimestamp"] = spec.timestampMS
	params["quoteAuthor"] = spec.author
	params["quoteMessage"] = spec.message
}

func resolveQuoteSpec(conversationID string, target ReplyTarget, account string, resolveAuthor func(string) string) (signalQuoteSpec, error) {
	return resolveQuoteSpecForAliases(conversationID, target, account, []string{account}, resolveAuthor)
}

func resolveQuoteSpecForAliases(conversationID string, target ReplyTarget, account string, aliases []string, resolveAuthor func(string) string) (signalQuoteSpec, error) {
	author := normalizeSignalAddress(target.AuthorID)
	if author == "" && !target.Outgoing && !target.DisplacedOutgoing {
		author = normalizeSignalAddress(target.AuthorACI)
	}
	resolvedAuthor := author
	if author != "" && resolveAuthor != nil {
		if r := normalizeSignalAddress(resolveAuthor(author)); r != "" {
			resolvedAuthor = r
		}
	}
	// Require affirmative outgoing ownership before interpreting an empty
	// author as self so an incoming message with a missing sender identity is
	// never misattributed to the connected account.
	self := (author == "" && target.Outgoing) ||
		addressesMatch(author, account) ||
		(resolvedAuthor != "" && addressesMatch(resolvedAuthor, account))
	if !self && author != "" {
		for _, alias := range aliases {
			if addressesMatch(author, alias) || (resolvedAuthor != "" && addressesMatch(resolvedAuthor, alias)) {
				self = true
				break
			}
		}
	}
	if self {
		author = account
	} else {
		author = resolvedAuthor
	}
	if author == "" {
		return signalQuoteSpec{}, errors.New("signal reply target author is unavailable")
	}
	trimmedRemoteID := strings.TrimSpace(target.RemoteID)
	if strings.HasPrefix(trimmedRemoteID, "received:") ||
		strings.HasPrefix(trimmedRemoteID, "signal:received:") ||
		strings.HasPrefix(trimmedRemoteID, "missing-edit:") ||
		strings.HasPrefix(trimmedRemoteID, "signal:missing-edit:") {
		return signalQuoteSpec{}, errors.New("signal reply target timestamp is unavailable")
	}

	var timestampMS int64
	if remoteTimestamp, ok := signalTimestampID(target.RemoteID); ok && (self || target.DisplacedOutgoing) {
		timestampMS = remoteTimestamp
	} else if _, _, isFallback := signalFallbackTimestamp(target.RemoteID); isFallback && self {
		if verifiedTS, ok := signalEditableTimestampForAliases(conversationID, aliases, target.RemoteID); ok {
			timestampMS = verifiedTS
		} else {
			return signalQuoteSpec{}, errors.New("signal reply target timestamp is unavailable")
		}
	} else if _, _, isFallback := signalFallbackTimestamp(target.RemoteID); isFallback && !self {
		nonSelfAliases := []string{author}
		if rawTargetAuthor := normalizeSignalAddress(target.AuthorID); rawTargetAuthor != "" && !addressesMatch(rawTargetAuthor, author) {
			nonSelfAliases = append(nonSelfAliases, rawTargetAuthor)
		}
		if targetAlias := normalizeSignalAddress(target.AuthorACI); targetAlias != "" && !addressesMatch(targetAlias, author) {
			nonSelfAliases = append(nonSelfAliases, targetAlias)
		}
		if verifiedTS, ok := signalEditableTimestampForAliases(conversationID, nonSelfAliases, target.RemoteID); ok {
			timestampMS = verifiedTS
		} else {
			return signalQuoteSpec{}, errors.New("signal reply target timestamp is unavailable")
		}
	} else if !target.SentAt.IsZero() {
		timestampMS = target.SentAt.UnixMilli()
	}
	if timestampMS <= 0 {
		return signalQuoteSpec{}, errors.New("signal reply target timestamp is unavailable")
	}

	quoteBody := strings.TrimSpace(target.Text)
	if quoteBody == "" && target.HasAttachment {
		quoteBody = signalAttachmentPlaceholder([]signalAttachment{{ContentType: target.AttachmentMIME}})
	}
	if quoteBody == "" {
		quoteBody = "Attachment"
	}
	return signalQuoteSpec{
		timestampMS: timestampMS,
		author:      author,
		message:     quoteBody,
	}, nil
}

// replyQuoteSpec builds the quote for a durable send. A target the dispatcher
// described is quoted from that description and needs no legacy row; any
// other is looked up in the legacy store by RemoteID.
//
// One described target still quotes from its legacy row: a legacy message ID
// ("signal:" prefix) the legacy store holds. Of the v2 writers only the
// legacy-primary mirror (v2wire.MirrorReplyTarget) keys a message that way,
// and its copy carries no sender or attachment, so the legacy row stays the
// better source there, exactly as before.
func (b *Bridge) replyQuoteSpec(conversationID string, reply ReplyTarget, account string) (signalQuoteSpec, error) {
	if reply.SentAt.IsZero() {
		return b.signalQuoteSpec(conversationID, reply.RemoteID, account)
	}
	held, err := b.holdsLegacyReplyTarget(reply.RemoteID)
	if err != nil {
		// A failed lookup is not an absent row: quoting from the mirror's
		// description instead would name this account as the author of an
		// incoming message. Fail before signal-cli runs, as the legacy lookup
		// always did.
		return signalQuoteSpec{}, err
	}
	if held {
		return b.signalQuoteSpec(conversationID, reply.RemoteID, account)
	}
	return b.resolveQuoteSpecWithStore(conversationID, reply, account)
}

// resolveQuoteSpecWithStore resolves quote parameters strictly against the
// bridge's verified account aliases without overriding a failed composite hash
// check, and resolves or fails closed on ambiguous phone quote authors using
// durable author-ACI provenance.
func (b *Bridge) resolveQuoteSpecWithStore(conversationID string, target ReplyTarget, account string) (signalQuoteSpec, error) {
	spec, err := resolveQuoteSpecForAliases(conversationID, target, account, b.accountAliases(account), b.resolveUnambiguousContactAddress)
	if err != nil || b == nil || !strings.HasPrefix(spec.author, "+") {
		return spec, err
	}
	ambiguous, ambErr := b.isAmbiguousPhoneNumberStrict(spec.author)
	if ambErr != nil {
		return signalQuoteSpec{}, fmt.Errorf("check Signal quote author ambiguity for %s: %w", spec.author, ambErr)
	}
	if !target.Outgoing && !target.DisplacedOutgoing {
		if durableACI := normalizeSignalAddress(target.AuthorACI); durableACI != "" && !strings.HasPrefix(durableACI, "+") {
			// Prefer the durable incoming ACI whenever phone ambiguity exists
			// or current bridge contact state cannot positively establish that
			// spec.author currently belongs uniquely to durableACI (including
			// cold-cache operation after restart).
			verifiedPhone := normalizeSignalAddress(b.resolveUnambiguousContactAddress(durableACI))
			if ambiguous || !addressesMatch(verifiedPhone, spec.author) {
				spec.author = durableACI
				return spec, nil
			}
			return spec, nil
		}
	}
	if !ambiguous {
		return spec, nil
	}
	if b.store != nil {
		if remoteID := strings.TrimSpace(target.RemoteID); remoteID != "" {
			msgID := remoteID
			if !strings.HasPrefix(msgID, "signal:") {
				msgID = "signal:" + msgID
			}
			aci, aciErr := b.store.SignalMessageAuthorACI(msgID)
			if aciErr != nil {
				return signalQuoteSpec{}, fmt.Errorf("resolve ambiguous Signal quote author for %s: %w", msgID, aciErr)
			}
			if aci != "" {
				spec.author = aci
				return spec, nil
			}
		}
		if !target.Outgoing && !target.DisplacedOutgoing && strings.HasPrefix(strings.TrimSpace(conversationID), "signal:") && !strings.HasPrefix(strings.TrimSpace(conversationID), "signal-group:") {
			aci, ok, aciErr := b.store.ExclusiveSignalAuthorACIInConversation(conversationID)
			if aciErr != nil {
				return signalQuoteSpec{}, fmt.Errorf("resolve exclusive Signal quote author for %s: %w", conversationID, aciErr)
			}
			if ok && aci != "" {
				spec.author = aci
				return spec, nil
			}
		}
	}
	return signalQuoteSpec{}, fmt.Errorf("ambiguous Signal quote author %s maps to multiple accounts; cannot quote safely", spec.author)
}

// holdsLegacyReplyTarget reports whether remoteID is a legacy Signal message
// ID whose row the legacy lookup can quote. A lookup that fails (as opposed
// to finding no row) is returned as an error.
func (b *Bridge) holdsLegacyReplyTarget(remoteID string) (bool, error) {
	remoteID = strings.TrimSpace(remoteID)
	if b == nil || b.store == nil || !strings.HasPrefix(remoteID, "signal:") {
		return false, nil
	}
	target, err := b.store.GetMessageByID(remoteID)
	if err != nil {
		return false, fmt.Errorf("look up Signal reply target %q: %w", remoteID, err)
	}
	return target != nil && target.SourcePlatform == "signal" && target.TimestampMS != 0, nil
}

// legacySignalOutgoingTimestamp extracts Signal's real send timestamp T (and
// its decimal string form) when target is an outgoing row keyed as "signal:<T>".
func legacySignalOutgoingTimestamp(target *db.Message) (int64, string, bool) {
	if target == nil || !target.IsFromMe {
		return 0, "", false
	}
	rawID, ok := strings.CutPrefix(strings.TrimSpace(target.MessageID), "signal:")
	if !ok || rawID != strings.TrimSpace(rawID) {
		// Writers format "signal:<T>" with no spaces; anything else is not a
		// send time.
		return 0, "", false
	}
	ts, ok := signalTimestampID(rawID)
	if !ok {
		return 0, "", false
	}
	return ts, rawID, true
}

// legacyReplyTarget describes a legacy Signal row for QuoteArgs. An outgoing
// row whose ID is "signal:<T>" carries the numeric Signal send timestamp T in
// RemoteID so quotes target T even if the row stored a later confirmation time;
// all other rows leave RemoteID empty so the timestamp comes from the row.
func legacyReplyTarget(target *db.Message) ReplyTarget {
	authorID := target.SenderNumber
	remoteID := ""
	if trimmedMsgID := strings.TrimSpace(target.MessageID); strings.HasPrefix(trimmedMsgID, "signal:missing-edit:") {
		remoteID = trimmedMsgID
	} else if trimmedSourceID := strings.TrimSpace(target.SourceID); strings.HasPrefix(trimmedSourceID, "missing-edit:") ||
		strings.HasPrefix(trimmedSourceID, "signal:missing-edit:") ||
		strings.HasPrefix(trimmedSourceID, "received:") {
		remoteID = trimmedSourceID
	}
	if target.IsFromMe {
		authorID = ""
		if remoteID == "" {
			if _, rawID, ok := legacySignalOutgoingTimestamp(target); ok {
				remoteID = rawID
			} else if _, _, ok := signalFallbackTimestamp(target.SourceID); ok {
				remoteID = strings.TrimSpace(target.SourceID)
			}
		}
	}
	var sentAt time.Time
	if target.TimestampMS != 0 {
		sentAt = time.UnixMilli(target.TimestampMS)
	}
	return ReplyTarget{
		RemoteID:       remoteID,
		AuthorID:       authorID,
		Outgoing:       target.IsFromMe,
		SentAt:         sentAt,
		Text:           target.Body,
		HasAttachment:  target.MediaID != "",
		AttachmentMIME: target.MimeType,
	}
}

// signalTimestampID reports whether remoteID is a positive base-10 timestamp.
func signalTimestampID(remoteID string) (int64, bool) {
	remoteID = strings.TrimSpace(remoteID)
	if remoteID == "" {
		return 0, false
	}
	for _, r := range remoteID {
		if r < '0' || r > '9' {
			return 0, false
		}
	}
	timestamp, err := strconv.ParseInt(remoteID, 10, 64)
	if err != nil || timestamp <= 0 {
		return 0, false
	}
	return timestamp, true
}
