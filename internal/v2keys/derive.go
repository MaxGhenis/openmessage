// Package v2keys owns deterministic keys shared by v2 migration and live
// ingestion.
package v2keys

import (
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"sort"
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

// RosterPeer pairs a keyed identity with whether it belongs to the local
// account.
type RosterPeer struct {
	Identity Identity
	IsSelf   bool
}

// NonSelfPeers folds duplicate canonical identities with OR semantics for
// IsSelf (matching Google snapshots that list self both flagged and unflagged)
// and returns the unique non-self identities in encounter order.
func NonSelfPeers(peers []RosterPeer) []Identity {
	byKey := make(map[string]RosterPeer, len(peers))
	order := make([]string, 0, len(peers))
	for _, p := range peers {
		natural := p.Identity.Kind + "\x1f" + p.Identity.Canonical
		if existing, ok := byKey[natural]; ok {
			existing.IsSelf = existing.IsSelf || p.IsSelf
			byKey[natural] = existing
			continue
		}
		byKey[natural] = p
		order = append(order, natural)
	}
	out := make([]Identity, 0, len(order))
	for _, natural := range order {
		if entry := byKey[natural]; !entry.IsSelf {
			out = append(out, entry.Identity)
		}
	}
	return out
}

// PeerRosterKey builds a canonical key for a positively identified non-self
// peer roster, returning "" when any peer lacks a usable address or when a
// direct roster does not name a single distinct peer.
func PeerRosterKey(isGroup bool, identities []Identity) string {
	if len(identities) == 0 {
		return ""
	}
	peers := make([]string, 0, len(identities))
	for _, id := range identities {
		if id.Kind == "" || id.Kind == "legacy_participant" || !hasAlphanumeric(id.Canonical) {
			return ""
		}
		peers = append(peers, id.Kind+":"+id.Canonical)
	}
	sort.Strings(peers)
	deduped := peers[:0]
	for _, peer := range peers {
		if len(deduped) == 0 || deduped[len(deduped)-1] != peer {
			deduped = append(deduped, peer)
		}
	}
	if !isGroup && len(deduped) != 1 {
		return ""
	}
	prefix := "direct:"
	if isGroup {
		prefix = "group:"
	}
	return prefix + strings.Join(deduped, ",")
}

func hasAlphanumeric(value string) bool {
	for _, r := range value {
		if (r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') {
			return true
		}
	}
	return false
}
