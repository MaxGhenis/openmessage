package v2wire

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	watypes "go.mau.fi/whatsmeow/types"

	"github.com/maxghenis/openmessage/internal/storage/sqlite"
	"github.com/maxghenis/openmessage/internal/v2keys"
)

// ParticipantSeed describes an identity to link into a newly ensured v2
// conversation without overwriting existing participant rows.
type ParticipantSeed struct {
	Raw    string
	Name   string
	IsSelf bool
}

// ConversationSeed describes a direct or group conversation to ensure in the
// v2 canonical store before returning a v2 conversation ID or submitting to the
// durable outbox.
type ConversationSeed struct {
	Platform             string
	RemoteConversationID string
	Title                string
	IsGroup              bool
	RosterIncomplete     bool
	// PeerWithoutAddress: the phone listed somebody it gave no address for. They
	// may be the chat's real person, so a chat stored with nobody stays that way.
	PeerWithoutAddress bool
	Participants       []ParticipantSeed
}

// EnsureConversation idempotently returns the v2 conversation for
// (platform account, normalized remote conversation ID).
func EnsureConversation(
	v2 *sqlite.Store,
	seed ConversationSeed,
) (sqlite.Conversation, error) {
	return EnsureConversationContext(context.Background(), v2, seed)
}

// EnsureConversationContext atomically ensures the v2 account, current local
// installation device (reusing any migrated device), conversation, and seed
// participants within a single SQLite write transaction.
//
// Existing conversation metadata is never overwritten. For Google Messages,
// verified peer participants are required, a private chat stored with nobody
// takes the one person a complete roster names if nothing stored in it could be
// for anybody else (sqlite.Store.EnsureSeededConversation has the conditions),
// any other contradicting or empty-roster binding returns
// sqlite.ErrConversationBindingConflict without mutating the stored row, and
// only previously displaced 1:1 direct rows may be rebound by sole peer.
func EnsureConversationContext(
	ctx context.Context,
	v2 *sqlite.Store,
	seed ConversationSeed,
) (sqlite.Conversation, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if v2 == nil {
		return sqlite.Conversation{}, errors.New("ensure v2 conversation: v2 store is nil")
	}
	accountID, platformKey, bridgeKey, err := resolveV2Platform(seed.Platform)
	if err != nil {
		return sqlite.Conversation{}, err
	}
	remoteID := v2keys.NormalizeRemoteConversationID(platformKey, seed.RemoteConversationID)
	if strings.TrimSpace(remoteID) == "" {
		return sqlite.Conversation{}, errors.New("ensure v2 conversation: remote conversation id is empty")
	}

	kind := sqlite.ConversationKindDirect
	if seed.IsGroup {
		kind = sqlite.ConversationKindGroup
	}

	nowMS := time.Now().UnixMilli()
	rosterIncomplete := seed.RosterIncomplete
	identities := make([]sqlite.Identity, 0, len(seed.Participants))
	for _, participant := range seed.Participants {
		raw := normalizeSeedParticipantRaw(platformKey, participant.Raw)
		if raw == "" {
			if !participant.IsSelf {
				rosterIncomplete = true
			}
			continue
		}
		key, err := v2keys.IdentityKey(accountID, platformKey, raw)
		if err != nil {
			if !participant.IsSelf {
				rosterIncomplete = true
			}
			continue
		}
		identities = append(identities, sqlite.Identity{
			IdentityID:     v2keys.DeriveID("identity", accountID, key.Kind+"\x1f"+key.Canonical),
			AccountID:      accountID,
			Kind:           sqlite.IdentityKind(key.Kind),
			CanonicalValue: key.Canonical,
			RawValue:       raw,
			DisplayName:    strings.TrimSpace(participant.Name),
			IsSelf:         participant.IsSelf,
			MetadataJSON:   "{}",
			CreatedAtMS:    nowMS,
			UpdatedAtMS:    nowMS,
		})
	}

	return v2.EnsureSeededConversation(ctx, sqlite.SeedConversationRequest{
		AccountID:            accountID,
		BridgeKey:            bridgeKey,
		RemoteConversationID: remoteID,
		Kind:                 kind,
		Title:                strings.TrimSpace(seed.Title),
		LocalDeviceID:        localDeviceID(accountID),
		NowMS:                nowMS,
		RosterAwareRebind:    platformKey == "google",
		RequireVerifiedPeers: platformKey == "google",
		RosterIncomplete:     rosterIncomplete,
		PeerWithoutAddress:   seed.PeerWithoutAddress,
		Identities:           identities,
		MintConversationID: func(salt int) string {
			if salt == 0 {
				return v2keys.DeriveID("conversation", accountID, remoteID)
			}
			return v2keys.DeriveID(
				"conversation",
				accountID,
				remoteID+"\x1frebind\x1f"+strconv.Itoa(salt),
			)
		},
	})
}

// NormalizeWhatsAppSeedPeer matches live ingest's whatsAppIdentity
// normalization using whatsmeow's JID parser: default-server phone JIDs
// (including device/agent suffixes like 15555550105.0:2@s.whatsapp.net)
// normalize to E.164 (+<digits>), while LID and other JIDs stay canonical
// non-AD JID strings.
func NormalizeWhatsAppSeedPeer(raw string) string {
	value := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(raw), "whatsapp:"))
	if value == "" {
		return ""
	}
	if parsed, err := watypes.ParseJID(value); err == nil {
		parsed = parsed.ToNonAD()
		if strings.EqualFold(parsed.Server, watypes.DefaultUserServer) && allASCIIDigits(parsed.User) {
			return "+" + parsed.User
		}
		return parsed.String()
	}
	return value
}

func normalizeSeedParticipantRaw(platformKey, raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if platformKey == "whatsapp" {
		return NormalizeWhatsAppSeedPeer(trimmed)
	}
	if platformKey == "signal" {
		return strings.TrimSpace(strings.TrimPrefix(trimmed, "signal:"))
	}
	return trimmed
}

func allASCIIDigits(value string) bool {
	if value == "" {
		return false
	}
	for _, r := range value {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func resolveV2Platform(platform string) (accountID, platformKey, bridgeKey string, err error) {
	switch strings.ToLower(strings.TrimSpace(platform)) {
	case "", "sms", "rcs", "google", "google_messages", "gmessages":
		return googleAccountID, "google", "google_messages", nil
	case "whatsapp":
		return whatsappAccountID, "whatsapp", "whatsmeow", nil
	case "signal":
		return signalAccountID, "signal", "signal_cli", nil
	default:
		return "", "", "", fmt.Errorf("%w: unsupported platform %q", ErrPlatformNotSendable, platform)
	}
}
