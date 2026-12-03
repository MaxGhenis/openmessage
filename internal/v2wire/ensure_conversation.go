package v2wire

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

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
	Participants         []ParticipantSeed
}

// EnsureConversation idempotently returns the v2 conversation for
// (platform account, normalized remote conversation ID). If a row already
// exists for that natural key, its metadata is preserved untouched; otherwise
// the account, local device, conversation, and any seed participants are
// created so v2-primary callers can immediately submit to the outbox.
func EnsureConversation(
	v2 *sqlite.Store,
	seed ConversationSeed,
) (sqlite.Conversation, error) {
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

	nowMS := time.Now().UnixMilli()
	conversation, err := v2.GetConversationByRemote(accountID, remoteID)
	if errors.Is(err, sqlite.ErrNotFound) {
		if err := ensureAccountAndDevice(v2, accountID, bridgeKey, nowMS); err != nil {
			return sqlite.Conversation{}, err
		}
		conversationID, err := mintV2ConversationID(v2, accountID, remoteID)
		if err != nil {
			return sqlite.Conversation{}, err
		}
		kind := sqlite.ConversationKindDirect
		if seed.IsGroup {
			kind = sqlite.ConversationKindGroup
		}
		if err := v2.UpsertConversation(sqlite.Conversation{
			ConversationID:       conversationID,
			AccountID:            accountID,
			RemoteConversationID: remoteID,
			Kind:                 kind,
			Title:                strings.TrimSpace(seed.Title),
			NotificationMode:     sqlite.NotificationModeAll,
			MetadataJSON:         "{}",
			CreatedAtMS:          nowMS,
			UpdatedAtMS:          nowMS,
		}); err != nil {
			return sqlite.Conversation{}, fmt.Errorf("ensure v2 conversation %q: %w", remoteID, err)
		}
		conversation, err = v2.GetConversationByRemote(accountID, remoteID)
		if err != nil {
			return sqlite.Conversation{}, fmt.Errorf("load ensured v2 conversation %q: %w", remoteID, err)
		}
	} else if err != nil {
		return sqlite.Conversation{}, fmt.Errorf("lookup v2 conversation %q: %w", remoteID, err)
	}

	for _, participant := range seed.Participants {
		if err := ensureSeedParticipant(v2, accountID, platformKey, conversation.ConversationID, participant, nowMS); err != nil {
			return sqlite.Conversation{}, err
		}
	}
	return conversation, nil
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

func ensureAccountAndDevice(v2 *sqlite.Store, accountID, bridgeKey string, nowMS int64) error {
	if _, err := v2.GetAccount(accountID); errors.Is(err, sqlite.ErrNotFound) {
		if err := v2.UpsertAccount(sqlite.Account{
			AccountID:   accountID,
			BridgeKey:   bridgeKey,
			DisplayName: accountID,
			Mode:        sqlite.AccountModeLive,
			Enabled:     true,
			ConfigJSON:  "{}",
			CreatedAtMS: nowMS,
			UpdatedAtMS: nowMS,
		}); err != nil {
			return fmt.Errorf("ensure v2 account %q: %w", accountID, err)
		}
	} else if err != nil {
		return fmt.Errorf("lookup v2 account %q: %w", accountID, err)
	}
	return ensureLocalDevice(v2, accountID, nowMS)
}

func mintV2ConversationID(v2 *sqlite.Store, accountID, remoteID string) (string, error) {
	candidate := v2keys.DeriveID("conversation", accountID, remoteID)
	for salt := 1; ; salt++ {
		_, err := v2.GetConversation(candidate)
		if errors.Is(err, sqlite.ErrNotFound) {
			return candidate, nil
		}
		if err != nil {
			return "", fmt.Errorf("check v2 conversation id %q: %w", candidate, err)
		}
		candidate = v2keys.DeriveID(
			"conversation",
			accountID,
			remoteID+"\x1frebind\x1f"+strconv.Itoa(salt),
		)
	}
}

func ensureSeedParticipant(
	v2 *sqlite.Store,
	accountID string,
	platformKey string,
	conversationID string,
	participant ParticipantSeed,
	nowMS int64,
) error {
	raw := strings.TrimSpace(participant.Raw)
	if raw == "" {
		return nil
	}
	key, err := v2keys.IdentityKey(accountID, platformKey, raw)
	if err != nil {
		return nil
	}
	kind := sqlite.IdentityKind(key.Kind)
	identity, err := v2.GetIdentityByCanonical(accountID, kind, key.Canonical)
	if errors.Is(err, sqlite.ErrNotFound) {
		identityID := v2keys.DeriveID("identity", accountID, key.Kind+"\x1f"+key.Canonical)
		if err := v2.UpsertIdentity(sqlite.Identity{
			IdentityID:     identityID,
			AccountID:      accountID,
			Kind:           kind,
			CanonicalValue: key.Canonical,
			RawValue:       raw,
			DisplayName:    strings.TrimSpace(participant.Name),
			IsSelf:         participant.IsSelf,
			MetadataJSON:   "{}",
			CreatedAtMS:    nowMS,
			UpdatedAtMS:    nowMS,
		}); err != nil {
			return fmt.Errorf("ensure v2 identity %q: %w", key.Canonical, err)
		}
		identity, err = v2.GetIdentityByCanonical(accountID, kind, key.Canonical)
		if err != nil {
			return fmt.Errorf("load ensured v2 identity %q: %w", key.Canonical, err)
		}
	} else if err != nil {
		return fmt.Errorf("lookup v2 identity %q: %w", key.Canonical, err)
	}
	_, err = v2.EnsureConversationParticipant(sqlite.ConversationParticipant{
		AccountID:      accountID,
		ConversationID: conversationID,
		IdentityID:     identity.IdentityID,
		Role:           sqlite.ParticipantRoleMember,
		DisplayName:    strings.TrimSpace(participant.Name),
		IsActive:       true,
	})
	if err != nil {
		return fmt.Errorf("ensure v2 participant %q: %w", identity.IdentityID, err)
	}
	return nil
}
