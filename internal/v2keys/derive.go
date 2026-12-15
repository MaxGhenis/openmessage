// Package v2keys owns deterministic keys shared by v2 migration and live
// ingestion.
package v2keys

import (
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Identity is the natural key for an account-scoped identity.
type Identity struct {
	AccountID string
	Kind      string
	Canonical string
}

// DeriveID deterministically mints a v2 primary key from an entity, account,
// and natural key.
func DeriveID(entity, accountID, naturalKey string) string {
	sum := sha256.Sum256([]byte(entity + "\x1f" + accountID + "\x1f" + naturalKey))
	return hex.EncodeToString(sum[:])[:32]
}

var signalACI = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// IdentityKey classifies and canonicalizes a platform identity.
func IdentityKey(accountID, platform, raw string) (Identity, error) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return Identity{}, fmt.Errorf("identity value is empty")
	}
	kind := "username"
	canonical := value
	switch {
	case strings.HasPrefix(value, "+"):
		var digits strings.Builder
		for _, character := range value[1:] {
			if character >= '0' && character <= '9' {
				digits.WriteRune(character)
			}
		}
		if digits.Len() == 0 {
			return Identity{}, fmt.Errorf("invalid E.164 identity %q", value)
		}
		kind = "e164"
		canonical = "+" + digits.String()
	case platform == "signal" && signalACI.MatchString(value):
		kind = "signal_aci"
		canonical = strings.ToLower(value)
	case strings.Contains(value, "@") && platform == "whatsapp":
		kind = "jid"
		canonical = strings.ToLower(value)
	case strings.Contains(value, "@"):
		kind = "email"
		canonical = strings.ToLower(value)
	case strings.HasPrefix(value, "legacy-participant:"):
		kind = "legacy_participant"
	}
	return Identity{AccountID: accountID, Kind: kind, Canonical: canonical}, nil
}

// NormalizeRemoteConversationID preserves the legacy remote conversation form
// while removing whitespace around Signal address payloads.
func NormalizeRemoteConversationID(platform, legacyID string) string {
	value := strings.TrimSpace(legacyID)
	if platform != "signal" {
		return value
	}
	if strings.HasPrefix(value, "signal-group:") {
		return "signal-group:" + strings.TrimSpace(strings.TrimPrefix(value, "signal-group:"))
	}
	if strings.HasPrefix(value, "signal:") {
		return "signal:" + strings.TrimSpace(strings.TrimPrefix(value, "signal:"))
	}
	return value
}

// SignalIncomingSourceID computes the body-independent SHA-1 message id used
// by the Signal live bridge for incoming envelopes.
func SignalIncomingSourceID(conversationID, source string, timestamp int64) string {
	sum := sha1.Sum([]byte(strings.Join([]string{
		strings.TrimSpace(conversationID),
		strings.TrimSpace(source),
		strconv.FormatInt(timestamp, 10),
	}, "\x1f")))
	return hex.EncodeToString(sum[:])
}

// IsSignalIncomingSourceID reports whether id has the form
// SignalIncomingSourceID returns: 40 lowercase hexadecimal digits. An incoming
// Signal message stored under such an ID was keyed by a receiver from its
// sender and sent timestamp.
func IsSignalIncomingSourceID(id string) bool {
	if len(id) != sha1.Size*2 {
		return false
	}
	for _, r := range id {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

// SignalReceivedSourceID returns the source ID of an incoming Signal message
// that was stored with no sent timestamp, only the time it was received (a
// Signal Desktop row without one). Signal names a message by its sender and
// sent timestamp, so this message has no Signal identity. The prefix keeps it
// from passing for one keyed by SignalIncomingSourceID.
func SignalReceivedSourceID(conversationID, source string, receivedAt int64) string {
	return "received:" + SignalIncomingSourceID(conversationID, source, receivedAt)
}

// SignalLocalAlias returns the migration remote-message key for a fabricated
// local Signal message.
func SignalLocalAlias(conversationID string, timestamp int64) string {
	return "local:" + SignalIncomingSourceID(conversationID, "me", timestamp)
}

func parseSignalPhoneDigits(trimmed string) (digits string, hasPlus bool, ok bool) {
	if trimmed == "" {
		return "", false, false
	}
	hasPlus = strings.HasPrefix(trimmed, "+")
	body := trimmed
	if hasPlus {
		body = trimmed[1:]
	}
	var b strings.Builder
	for _, r := range body {
		switch {
		case r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == ' ' || r == '-' || r == '(' || r == ')' || r == '.':
		default:
			return "", hasPlus, false
		}
	}
	n := b.Len()
	if (hasPlus && n >= 1 && n <= 15) || (!hasPlus && n >= 7 && n <= 15) {
		return b.String(), hasPlus, true
	}
	return "", hasPlus, false
}

func classifySignalAccountKind(trimmed string) string {
	if signalACI.MatchString(trimmed) {
		return "aci"
	}
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "pni:") && signalACI.MatchString(trimmed[4:]) {
		return "pni"
	}
	if _, _, ok := parseSignalPhoneDigits(trimmed); ok {
		return "phone"
	}
	return "other"
}

// NormalizeSignalAccount normalizes a Signal account or sender identifier into
// canonical form for comparison. Phone numbers with or without a leading "+"
// (including common formatting characters) normalize to "+<digits>", while
// Signal ACIs/UUIDs and non-phone identifiers (such as "pni:<uuid>" or
// usernames) are lowercased.
func NormalizeSignalAccount(value string) string {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return ""
	}
	if signalACI.MatchString(trimmed) {
		return strings.ToLower(trimmed)
	}
	if digits, _, ok := parseSignalPhoneDigits(trimmed); ok {
		return "+" + digits
	}
	return strings.ToLower(trimmed)
}

// SignalAccountsMatch reports whether two Signal account/sender identifiers
// refer to the same non-empty normalized account. Two empty values never match.
func SignalAccountsMatch(a, b string) bool {
	na := NormalizeSignalAccount(a)
	nb := NormalizeSignalAccount(b)
	return na != "" && nb != "" && na == nb
}

// SignalPhoneNationalSuffixMatch reports whether one identifier is an explicit
// "+"-prefixed E.164 number and the other is a national phone number typed
// without "+" (e.g. "4155550123" or "07911123456") that matches the E.164
// number's trailing subscriber digits after a 1..3 digit country code.
func SignalPhoneNationalSuffixMatch(a, b string) bool {
	da, plusA, okA := parseSignalPhoneDigits(strings.TrimSpace(a))
	db, plusB, okB := parseSignalPhoneDigits(strings.TrimSpace(b))
	if !okA || !okB || plusA == plusB {
		return false
	}
	e164Digits, nationalDigits := da, db
	if plusB {
		e164Digits, nationalDigits = db, da
	}
	matchSuffix := func(nat string) bool {
		if len(nat) < 7 || len(e164Digits) <= len(nat) || len(e164Digits)-len(nat) > 3 {
			return false
		}
		return strings.HasSuffix(e164Digits, nat)
	}
	if matchSuffix(nationalDigits) {
		return true
	}
	if strings.HasPrefix(nationalDigits, "0") && len(nationalDigits)-1 >= 7 {
		return matchSuffix(nationalDigits[1:])
	}
	return false
}

// SignalSendersDefinitelyConflict reports whether two Signal sender identifiers
// provably belong to different accounts from their string values alone (for
// example, two different phone numbers or two different ACIs). Empty values,
// matching normalized accounts, missing-country-code national suffixes, and
// cross-namespace pairs (an ACI against a phone number without a contact lookup)
// return false.
func SignalSendersDefinitelyConflict(a, b string) bool {
	ta := strings.TrimSpace(a)
	tb := strings.TrimSpace(b)
	if ta == "" || tb == "" {
		return false
	}
	if SignalAccountsMatch(ta, tb) || SignalPhoneNationalSuffixMatch(ta, tb) {
		return false
	}
	return classifySignalAccountKind(ta) == classifySignalAccountKind(tb)
}
