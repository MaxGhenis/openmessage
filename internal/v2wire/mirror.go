package v2wire

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/migration"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
	"github.com/maxghenis/openmessage/internal/v2keys"
)

const (
	googleAccountID   = "google-primary"
	whatsappAccountID = "whatsapp-primary"
	signalAccountID   = "signal-primary"
)

var (
	// ErrPlatformNotSendable marks conversations whose legacy platform is not
	// backed by one of the live Wave-3 dispatch adapters.
	ErrPlatformNotSendable = errors.New("conversation platform is not sendable")

	// ErrReplyTargetUnavailable marks legacy reply targets that cannot be
	// represented with a stable transport remote ID.
	ErrReplyTargetUnavailable = errors.New("reply target is unavailable")
)

func accountForLegacyConversationMeta(legacyConversationID, sourcePlatform string) (string, bool) {
	legacyConversationID = strings.TrimSpace(legacyConversationID)
	if legacyConversationID == "" {
		return "", false
	}
	if strings.HasPrefix(legacyConversationID, "whatsapp:") {
		return whatsappAccountID, true
	}
	if strings.HasPrefix(legacyConversationID, "signal:") ||
		strings.HasPrefix(legacyConversationID, "signal-group:") {
		return signalAccountID, true
	}
	switch sourcePlatform {
	case "whatsapp":
		return whatsappAccountID, true
	case "signal":
		return signalAccountID, true
	case "", "sms":
		return googleAccountID, true
	default:
		return "", false
	}
}

// AccountForConversation applies the same routing predicates as the legacy
// HTTP send path. Prefix routing intentionally wins over stored metadata.
func AccountForConversation(legacy *db.Store, legacyConversationID string) (string, error) {
	if legacy == nil {
		return "", errors.New("route conversation: legacy store is nil")
	}
	legacyConversationID = strings.TrimSpace(legacyConversationID)
	if legacyConversationID == "" {
		return "", errors.New("route conversation: conversation id is empty")
	}
	if strings.HasPrefix(legacyConversationID, "whatsapp:") {
		return whatsappAccountID, nil
	}
	if strings.HasPrefix(legacyConversationID, "signal:") ||
		strings.HasPrefix(legacyConversationID, "signal-group:") {
		return signalAccountID, nil
	}

	conversation, err := legacy.GetConversation(legacyConversationID)
	if err != nil {
		return "", fmt.Errorf("route conversation %q: %w", legacyConversationID, err)
	}
	if accountID, ok := accountForLegacyConversationMeta(legacyConversationID, conversation.SourcePlatform); ok {
		return accountID, nil
	}
	return "", fmt.Errorf(
		"%w: conversation %q uses platform %q",
		ErrPlatformNotSendable,
		legacyConversationID,
		conversation.SourcePlatform,
	)
}

// MirrorConversation idempotently resolves or creates the v2 account, local
// device, and conversation needed by the outbox. When a migrated or ingested
// v2 row already unambiguously owns the legacy thread under the routed account,
// it adopts that v2 conversation ID without modifying its metadata; ambiguous
// or unsafe ownership fails with sqlite.ErrConversationIdentityConflict before
// bootstrapping the account or device.
func MirrorConversation(
	legacy *db.Store,
	v2 *sqlite.Store,
	legacyConversationID string,
) (accountID string, conversationID string, err error) {
	mirrored, err := mirrorConversation(legacy, v2, legacyConversationID)
	if err != nil {
		return "", "", err
	}
	return mirrored.accountID, mirrored.conversationID, nil
}

type mirroredConversation struct {
	accountID      string
	conversationID string
	remoteID       string
	deviceID       string
	adopted        bool
	expectedTarget *sqlite.ExpectedTarget
}

// Package-internal test hooks for deterministic concurrent-ingest/rebind tests.
var (
	afterSubmitReplayCheck         func(accountID, legacyConversationID string)
	beforeMirrorInitialNaturalKey  func(accountID, legacyConversationID string)
	beforeMirrorConversationUpsert func(accountID, legacyConversationID string)
	beforeMirrorAdoptionReturn     func(accountID, legacyConversationID, adoptedID string)
	afterGoogleRosterVerified      func(legacyConversationID, v2ConversationID string)
)

func resolveInitialLegacyConversation(
	legacy *db.Store,
	legacyConversationID string,
	preloaded *db.Conversation,
) (string, *db.Conversation, error) {
	if preloaded != nil && strings.TrimSpace(preloaded.ConversationID) == strings.TrimSpace(legacyConversationID) {
		if legacy == nil {
			return "", nil, errors.New("route conversation: legacy store is nil")
		}
		trimmed := strings.TrimSpace(legacyConversationID)
		if trimmed == "" {
			return "", nil, errors.New("route conversation: conversation id is empty")
		}
		accountID, ok := accountForLegacyConversationMeta(trimmed, preloaded.SourcePlatform)
		if !ok {
			return "", nil, fmt.Errorf(
				"%w: conversation %q uses platform %q",
				ErrPlatformNotSendable,
				trimmed,
				preloaded.SourcePlatform,
			)
		}
		return accountID, preloaded, nil
	}
	return loadLegacyConversationForMirror(legacy, legacyConversationID)
}

func loadLegacyConversationForMirror(
	legacy *db.Store,
	legacyConversationID string,
) (string, *db.Conversation, error) {
	if legacy == nil {
		return "", nil, errors.New("route conversation: legacy store is nil")
	}
	legacyConversationID = strings.TrimSpace(legacyConversationID)
	if legacyConversationID == "" {
		return "", nil, errors.New("route conversation: conversation id is empty")
	}
	conversation, err := legacy.GetConversation(legacyConversationID)
	if err != nil {
		return "", nil, fmt.Errorf("mirror conversation %q: %w", legacyConversationID, err)
	}
	accountID, ok := accountForLegacyConversationMeta(legacyConversationID, conversation.SourcePlatform)
	if !ok {
		return "", nil, fmt.Errorf(
			"%w: conversation %q uses platform %q",
			ErrPlatformNotSendable,
			legacyConversationID,
			conversation.SourcePlatform,
		)
	}
	return accountID, conversation, nil
}

func mirrorConversation(
	legacy *db.Store,
	v2 *sqlite.Store,
	legacyConversationID string,
) (mirroredConversation, error) {
	return mirrorConversationWithSnapshot(legacy, v2, legacyConversationID, "", nil)
}

func mirrorConversationWithSnapshot(
	legacy *db.Store,
	v2 *sqlite.Store,
	legacyConversationID string,
	initialAccountID string,
	initialConv *db.Conversation,
) (mirroredConversation, error) {
	if v2 == nil {
		return mirroredConversation{}, errors.New("mirror conversation: v2 store is nil")
	}
	legacyConversationID = strings.TrimSpace(legacyConversationID)
	accountID := initialAccountID
	conversation := initialConv
	if conversation == nil || accountID == "" {
		var err error
		accountID, conversation, err = loadLegacyConversationForMirror(legacy, legacyConversationID)
		if err != nil {
			return mirroredConversation{}, err
		}
	}
	if beforeMirrorInitialNaturalKey != nil {
		beforeMirrorInitialNaturalKey(accountID, legacyConversationID)
	}
	remoteID, adoptedID, initialExpected, err := mirrorNaturalKey(legacy, v2, accountID, legacyConversationID)
	if err != nil {
		return mirroredConversation{}, err
	}
	if adoptedID != "" && accountID == googleAccountID {
		matched, merr := legacyConversationMatchesExpectedTarget(v2, conversation, initialExpected)
		if merr != nil {
			return mirroredConversation{}, fmt.Errorf("mirror conversation %q: %w", legacyConversationID, merr)
		}
		if !matched {
			return mirroredConversation{}, fmt.Errorf(
				"mirror conversation %q: adopted google v2 conversation %q peer roster does not match initial legacy roster: %w",
				legacyConversationID,
				adoptedID,
				sqlite.ErrConversationIdentityConflict,
			)
		}
		initialExpected = mergeLegacySelfIntoExpectedTarget(initialExpected, conversation)
	}

	bridgeKey, displayName := accountBootstrap(accountID)
	nowMS := time.Now().UnixMilli()
	if _, err := v2.EnsureAccount(sqlite.Account{
		AccountID:   accountID,
		BridgeKey:   bridgeKey,
		DisplayName: displayName,
		Mode:        sqlite.AccountModeLive,
		Enabled:     true,
		ConfigJSON:  "{}",
		CreatedAtMS: nowMS,
		UpdatedAtMS: nowMS,
	}); err != nil {
		return mirroredConversation{}, fmt.Errorf("mirror account %q: %w", accountID, err)
	}
	deviceID, err := EnsureLocalDevice(v2, accountID, nowMS)
	if err != nil {
		return mirroredConversation{}, err
	}
	if adoptedID != "" {
		if beforeMirrorAdoptionReturn != nil {
			beforeMirrorAdoptionReturn(accountID, legacyConversationID, adoptedID)
		}
		recheckedRemoteID, recheckedAdoptedID, recheckedExpected, rerr := mirrorNaturalKey(legacy, v2, accountID, legacyConversationID)
		if rerr != nil {
			return mirroredConversation{}, rerr
		}
		if recheckedAdoptedID != adoptedID || recheckedRemoteID != remoteID {
			return mirroredConversation{}, fmt.Errorf(
				"mirror conversation %q: adopted v2 conversation %q changed or disappeared: %w",
				legacyConversationID,
				adoptedID,
				sqlite.ErrConversationIdentityConflict,
			)
		}
		if accountID == googleAccountID && (initialExpected == nil || !expectedTargetsMatch(initialExpected, recheckedExpected)) {
			return mirroredConversation{}, fmt.Errorf(
				"mirror conversation %q: adopted google v2 conversation %q peer roster changed during bootstrap: %w",
				legacyConversationID,
				adoptedID,
				sqlite.ErrConversationIdentityConflict,
			)
		}
		return mirroredConversation{
			accountID:      accountID,
			conversationID: adoptedID,
			remoteID:       remoteID,
			deviceID:       deviceID,
			adopted:        true,
			expectedTarget: mergeVerifiedSelfTarget(initialExpected, recheckedExpected),
		}, nil
	}

	kind := sqlite.ConversationKindDirect
	if conversation.IsGroup {
		kind = sqlite.ConversationKindGroup
	}
	if beforeMirrorConversationUpsert != nil {
		beforeMirrorConversationUpsert(accountID, legacyConversationID)
	}
	if err := v2.UpsertOwnedConversation(sqlite.Conversation{
		ConversationID:       legacyConversationID,
		AccountID:            accountID,
		RemoteConversationID: remoteID,
		Kind:                 kind,
		Title:                conversation.Name,
		NotificationMode:     sqlite.NotificationModeAll,
		IsFavorite:           conversation.IsFavorite,
		LastMessageAtMS:      max(conversation.LastMessageTS, 0),
		MetadataJSON:         "{}",
		CreatedAtMS:          nowMS,
		UpdatedAtMS:          nowMS,
	}); err != nil {
		if errors.Is(err, sqlite.ErrConversationIdentityConflict) {
			if racedRemoteID, racedID, racedExpected, rerr := mirrorNaturalKey(legacy, v2, accountID, legacyConversationID); rerr == nil && racedID != "" {
				if accountID == googleAccountID {
					matched, merr := legacyConversationMatchesExpectedTarget(v2, conversation, racedExpected)
					if merr != nil {
						return mirroredConversation{}, fmt.Errorf("mirror conversation %q: %w", legacyConversationID, merr)
					}
					if !matched {
						return mirroredConversation{}, fmt.Errorf(
							"mirror conversation %q: raced google v2 conversation %q peer roster does not match initial legacy roster: %w",
							legacyConversationID,
							racedID,
							sqlite.ErrConversationIdentityConflict,
						)
					}
					racedExpected = mergeLegacySelfIntoExpectedTarget(racedExpected, conversation)
				}
				return mirroredConversation{
					accountID:      accountID,
					conversationID: racedID,
					remoteID:       racedRemoteID,
					deviceID:       deviceID,
					adopted:        true,
					expectedTarget: racedExpected,
				}, nil
			}
			if owner, lookupErr := v2.GetConversationByRemote(accountID, remoteID); lookupErr == nil {
				return mirroredConversation{}, naturalKeyOwnedElsewhere(legacyConversationID, owner.ConversationID, err)
			}
		}
		return mirroredConversation{}, fmt.Errorf("mirror conversation %q: %w", legacyConversationID, err)
	}

	mirrored, err := v2.GetConversationByRemote(accountID, remoteID)
	if err != nil {
		return mirroredConversation{}, fmt.Errorf("load mirrored conversation %q: %w", legacyConversationID, err)
	}
	if mirrored.ConversationID != legacyConversationID {
		if racedRemoteID, racedID, racedExpected, rerr := mirrorNaturalKey(legacy, v2, accountID, legacyConversationID); rerr == nil && racedID != "" {
			if accountID == googleAccountID {
				matched, merr := legacyConversationMatchesExpectedTarget(v2, conversation, racedExpected)
				if merr != nil {
					return mirroredConversation{}, fmt.Errorf("mirror conversation %q: %w", legacyConversationID, merr)
				}
				if !matched {
					return mirroredConversation{}, fmt.Errorf(
						"mirror conversation %q: raced google v2 conversation %q peer roster does not match initial legacy roster: %w",
						legacyConversationID,
						racedID,
						sqlite.ErrConversationIdentityConflict,
					)
				}
				racedExpected = mergeLegacySelfIntoExpectedTarget(racedExpected, conversation)
			}
			return mirroredConversation{
				accountID:      accountID,
				conversationID: racedID,
				remoteID:       racedRemoteID,
				deviceID:       deviceID,
				adopted:        true,
				expectedTarget: racedExpected,
			}, nil
		}
		return mirroredConversation{}, naturalKeyOwnedElsewhere(
			legacyConversationID,
			mirrored.ConversationID,
			sqlite.ErrConversationIdentityConflict,
		)
	}
	if accountID == googleAccountID {
		if err := mirrorGooglePeople(v2, mirrored.ConversationID, conversation, nowMS); err != nil {
			return mirroredConversation{}, fmt.Errorf("mirror people of conversation %q: %w", legacyConversationID, err)
		}
	}
	return mirroredConversation{
		accountID:      accountID,
		conversationID: mirrored.ConversationID,
		remoteID:       mirrored.RemoteConversationID,
		deviceID:       deviceID,
	}, nil
}

// mirrorGooglePeople stores a legacy chat's people on a mirrored chat that has
// nobody, because a send is refused when only the phone knows who a chat is
// with (ingest.CheckSendTarget). It stores the account's own numbers too: the
// phone can list one without saying that it's yours.
func mirrorGooglePeople(v2 *sqlite.Store, conversationID string, legacyConv *db.Conversation, nowMS int64) error {
	selfKeys := mergeLegacySelfKeys(nil, legacyConv)
	if _, err := ensureGoogleIdentities(v2, selfKeys, true, nowMS); err != nil {
		return err
	}
	peers, err := v2.ListConversationPeerIdentities(googleAccountID, conversationID)
	if err != nil || len(peers) > 0 {
		return err
	}
	keys, _ := parseLegacyGooglePeerKeys(googleAccountID, legacyConv.Participants, selfKeys)
	identityIDs, err := ensureGoogleIdentities(v2, keys, false, nowMS)
	if err != nil {
		return err
	}
	return v2.AddConversationMembers(conversationID, identityIDs)
}

// ensureGoogleIdentities returns the ID of each key's identity, storing the
// ones that are missing. With self, it marks them as the account's own.
func ensureGoogleIdentities(v2 *sqlite.Store, keys map[string]struct{}, self bool, nowMS int64) ([]string, error) {
	identityIDs := make([]string, 0, len(keys))
	for key := range keys {
		kind, canonical, _ := strings.Cut(key, "\x1f")
		identity, err := v2.GetIdentityByCanonical(googleAccountID, sqlite.IdentityKind(kind), canonical)
		missing := errors.Is(err, sqlite.ErrNotFound)
		if err != nil && !missing {
			return nil, err
		}
		if missing {
			identity = sqlite.Identity{
				IdentityID:     v2keys.DeriveID("identity", googleAccountID, key),
				AccountID:      googleAccountID,
				Kind:           sqlite.IdentityKind(kind),
				CanonicalValue: canonical,
				RawValue:       canonical,
				MetadataJSON:   "{}",
				CreatedAtMS:    nowMS,
			}
		}
		if missing || self && !identity.IsSelf {
			identity.IsSelf = self
			identity.UpdatedAtMS = nowMS
			if err := v2.UpsertIdentity(identity); err != nil {
				return nil, err
			}
		}
		identityIDs = append(identityIDs, identity.IdentityID)
	}
	return identityIDs, nil
}

// resolveLegacyConversationID maps a v2 conversation back to the legacy thread
// it belongs to: the v2 ID if a legacy conversation has that exact ID, else
// the v2 row's remote conversation ID if a legacy conversation has that exact
// ID, else "".
func resolveLegacyConversationID(legacy *db.Store, conv sqlite.Conversation) (string, error) {
	if legacy == nil {
		return "", nil
	}
	if conv.ConversationID != "" {
		if _, err := legacy.GetConversation(conv.ConversationID); err == nil {
			return conv.ConversationID, nil
		} else if !errors.Is(err, sql.ErrNoRows) {
			return "", err
		}
	}
	if conv.RemoteConversationID != "" && conv.RemoteConversationID != conv.ConversationID {
		// A v2 conversation whose remote ID no longer matches its derived
		// primary key was displaced, rebound, or migrated from a differently
		// formatted legacy ID (such as a spaced Signal ID), so its current
		// remote ID may belong to another thread in the legacy store.
		if conv.ConversationID != v2keys.DeriveID("conversation", conv.AccountID, conv.RemoteConversationID) {
			return "", nil
		}
		if _, err := legacy.GetConversation(conv.RemoteConversationID); err == nil {
			return conv.RemoteConversationID, nil
		} else if !errors.Is(err, sql.ErrNoRows) {
			return "", err
		}
	}
	return "", nil
}

type legacyParticipantJSON struct {
	Name      string `json:"name"`
	Number    string `json:"number"`
	Phone     string `json:"phone"`
	Email     string `json:"email"`
	ID        string `json:"id"`
	ContactID string `json:"contact_id"`
	IsMe      bool   `json:"is_me"`
	IsMeCamel bool   `json:"isMe"`
}

func googleIdentityCanonicalKey(accountID string, kind sqlite.IdentityKind, canonical string) string {
	if key, err := v2keys.IdentityKey(accountID, "sms", canonical); err == nil {
		return key.Kind + "\x1f" + key.Canonical
	}
	return string(kind) + "\x1f" + strings.TrimSpace(canonical)
}

type googleRosterStatus int

const (
	googleRosterUnavailable googleRosterStatus = iota
	googleRosterIncomplete
	googleRosterMismatch
	googleRosterMatch
)

type legacyPeerParseState int

const (
	legacyPeersComplete legacyPeerParseState = iota
	legacyPeersEmpty
	legacyPeersIncomplete
)

// v2GoogleExpectedTarget builds an ExpectedTarget snapshot and self-key set
// from a single read of a Google v2 conversation's active non-self peers.
// Returns (nil, selfKeys, nil) when the conversation has no active non-self peers.
func v2GoogleExpectedTarget(
	v2 *sqlite.Store,
	conv sqlite.Conversation,
) (*sqlite.ExpectedTarget, map[string]struct{}, error) {
	return v2GoogleExpectedTargetWithExtraSelf(v2, conv, nil)
}

func v2GoogleExpectedTargetWithExtraSelf(
	v2 *sqlite.Store,
	conv sqlite.Conversation,
	extraSelfKeys map[string]struct{},
) (*sqlite.ExpectedTarget, map[string]struct{}, error) {
	if v2 == nil || conv.AccountID != googleAccountID {
		return nil, nil, nil
	}
	v2Peers, err := v2.ListConversationPeerIdentities(conv.AccountID, conv.ConversationID)
	if err != nil {
		return nil, nil, err
	}
	return googleExpectedTargetForPeers(v2, conv, v2Peers, extraSelfKeys)
}

// googleExpectedTargetForPeers builds the snapshot from peers the caller read.
func googleExpectedTargetForPeers(
	v2 *sqlite.Store,
	conv sqlite.Conversation,
	v2Peers []sqlite.Identity,
	extraSelfKeys map[string]struct{},
) (*sqlite.ExpectedTarget, map[string]struct{}, error) {
	if len(v2Peers) == 0 {
		return nil, nil, nil
	}
	v2Self, err := v2.ListSelfIdentities(conv.AccountID)
	if err != nil {
		return nil, nil, err
	}
	selfKeys := make(map[string]struct{}, len(v2Self)+len(extraSelfKeys))
	for _, id := range v2Self {
		selfKeys[googleIdentityCanonicalKey(conv.AccountID, id.Kind, id.CanonicalValue)] = struct{}{}
	}
	for k := range extraSelfKeys {
		selfKeys[k] = struct{}{}
	}
	v2PeerKeys := make(map[string]struct{}, len(v2Peers))
	peerIDs := make([]string, 0, len(v2Peers))
	peerKeyList := make([]string, 0, len(v2Peers))
	var selfIDs []string
	for _, peer := range v2Peers {
		key := googleIdentityCanonicalKey(conv.AccountID, peer.Kind, peer.CanonicalValue)
		if _, isSelf := selfKeys[key]; isSelf {
			selfIDs = append(selfIDs, peer.IdentityID)
			continue
		}
		if _, seen := v2PeerKeys[key]; !seen {
			v2PeerKeys[key] = struct{}{}
			peerKeyList = append(peerKeyList, key)
		}
		peerIDs = append(peerIDs, peer.IdentityID)
	}
	if len(v2PeerKeys) == 0 {
		return nil, selfKeys, nil
	}
	var selfKeyList []string
	if len(selfKeys) > 0 {
		selfKeyList = make([]string, 0, len(selfKeys))
		for k := range selfKeys {
			selfKeyList = append(selfKeyList, k)
		}
	}
	return &sqlite.ExpectedTarget{
		Kind:                 conv.Kind,
		RemoteConversationID: conv.RemoteConversationID,
		PeerIdentityIDs:      peerIDs,
		PeerKeys:             peerKeyList,
		SelfKeys:             selfKeyList,
		SelfIdentityIDs:      selfIDs,
	}, selfKeys, nil
}

// nativeGoogleExpectedTarget captures an immutable ExpectedTarget for derived
// Google conversations submitted via v2-native APIs so rollback projection and
// dispatch retain original recipient evidence even if both stores later move.
func nativeGoogleExpectedTarget(
	v2 *sqlite.Store,
	conv sqlite.Conversation,
) (*sqlite.ExpectedTarget, error) {
	if v2 == nil || conv.AccountID != googleAccountID || conv.ConversationID == conv.RemoteConversationID {
		return nil, nil
	}
	expected, _, err := v2GoogleExpectedTarget(v2, conv)
	return expected, err
}

// checkGoogleLegacyRoster compares an adopted Google v2 conversation with its
// legacy conversation using one peer read and returns the verified immutable
// ExpectedTarget snapshot alongside the status so callers never re-read peers.
func checkGoogleLegacyRoster(
	legacy *db.Store,
	v2 *sqlite.Store,
	conv sqlite.Conversation,
	legacyConvID string,
) (googleRosterStatus, *sqlite.ExpectedTarget, error) {
	if legacy == nil || v2 == nil || conv.AccountID != googleAccountID {
		return googleRosterUnavailable, nil, nil
	}
	legacyConv, err := legacy.GetConversation(legacyConvID)
	if errors.Is(err, sql.ErrNoRows) {
		return googleRosterUnavailable, nil, nil
	}
	if err != nil {
		return googleRosterUnavailable, nil, err
	}
	if routedAcct, ok := accountForLegacyConversationMeta(legacyConvID, legacyConv.SourcePlatform); !ok || routedAcct != googleAccountID {
		return googleRosterMismatch, nil, nil
	}
	if legacyConv.IsGroup != (conv.Kind == sqlite.ConversationKindGroup) {
		return googleRosterMismatch, nil, nil
	}
	legacySelf := mergeLegacySelfKeys(nil, legacyConv)
	expected, selfKeys, err := v2GoogleExpectedTargetWithExtraSelf(v2, conv, legacySelf)
	if err != nil {
		return googleRosterUnavailable, nil, err
	}
	if expected == nil {
		return googleRosterUnavailable, nil, nil
	}
	v2PeerKeys := make(map[string]struct{}, len(expected.PeerKeys))
	for _, k := range expected.PeerKeys {
		v2PeerKeys[k] = struct{}{}
	}
	legacyPeerKeys, parseState := parseLegacyGooglePeerKeys(conv.AccountID, legacyConv.Participants, selfKeys)
	switch compareLegacyPeerKeys(legacyPeerKeys, parseState, v2PeerKeys) {
	case googleRosterMismatch:
		return googleRosterMismatch, nil, nil
	case googleRosterIncomplete:
		return googleRosterIncomplete, nil, nil
	case googleRosterUnavailable:
		return googleRosterUnavailable, expected, nil
	}
	expected.ExactPeers = true
	return googleRosterMatch, expected, nil
}

func compareLegacyPeerKeys(
	legacyPeerKeys map[string]struct{},
	parseState legacyPeerParseState,
	expectedPeerKeys map[string]struct{},
) googleRosterStatus {
	for k := range legacyPeerKeys {
		if _, exists := expectedPeerKeys[k]; !exists {
			return googleRosterMismatch
		}
	}
	switch parseState {
	case legacyPeersEmpty:
		return googleRosterUnavailable
	case legacyPeersIncomplete:
		return googleRosterIncomplete
	}
	if len(legacyPeerKeys) != len(expectedPeerKeys) {
		return googleRosterMismatch
	}
	return googleRosterMatch
}

func parseLegacyGooglePeerKeys(
	accountID string,
	participantsJSON string,
	selfKeys map[string]struct{},
) (map[string]struct{}, legacyPeerParseState) {
	trimmed := strings.TrimSpace(participantsJSON)
	if trimmed == "" {
		return nil, legacyPeersEmpty
	}
	var rawElems []json.RawMessage
	if err := json.Unmarshal([]byte(trimmed), &rawElems); err != nil {
		return nil, legacyPeersIncomplete
	}
	legacyPeerKeys := make(map[string]struct{}, len(rawElems))
	hasIncomplete := false
	for _, elem := range rawElems {
		var p legacyParticipantJSON
		if err := json.Unmarshal(elem, &p); err != nil {
			hasIncomplete = true
			continue
		}
		if p.IsMe || p.IsMeCamel {
			continue
		}
		val := strings.TrimSpace(p.Number)
		if val == "" {
			val = strings.TrimSpace(p.Phone)
		}
		if val == "" {
			val = strings.TrimSpace(p.Email)
		}
		if strings.EqualFold(val, "me") {
			continue
		}
		if val == "" {
			if strings.EqualFold(strings.TrimSpace(p.ID), "me") || strings.EqualFold(strings.TrimSpace(p.ContactID), "me") {
				continue
			}
			// Participant-only or contact-only rows (e.g. {"name":"Alice","number":"","id":"42"})
			// lack an addressable phone/email and cannot verify or refute an E.164 target.
			hasIncomplete = true
			continue
		}
		key, kerr := v2keys.IdentityKey(accountID, "sms", val)
		if kerr != nil {
			hasIncomplete = true
			continue
		}
		canon := key.Kind + "\x1f" + key.Canonical
		if _, isSelf := selfKeys[canon]; isSelf {
			continue
		}
		legacyPeerKeys[canon] = struct{}{}
	}
	if hasIncomplete {
		return legacyPeerKeys, legacyPeersIncomplete
	}
	if len(legacyPeerKeys) == 0 {
		return nil, legacyPeersEmpty
	}
	return legacyPeerKeys, legacyPeersComplete
}

// checkLegacyAgainstExpectedTarget verifies a legacy conversation directly
// against an outbox row's immutable ExpectedTarget snapshot, protecting
// projection even when both v2 and legacy have since moved to another recipient.
func checkLegacyAgainstExpectedTarget(
	legacy *db.Store,
	v2 *sqlite.Store,
	expected *sqlite.ExpectedTarget,
) (googleRosterStatus, error) {
	if legacy == nil || expected == nil || strings.TrimSpace(expected.RemoteConversationID) == "" || len(expected.PeerKeys) == 0 {
		return googleRosterUnavailable, nil
	}
	legacyConv, err := legacy.GetConversation(expected.RemoteConversationID)
	if errors.Is(err, sql.ErrNoRows) {
		return googleRosterUnavailable, nil
	}
	if err != nil {
		return googleRosterUnavailable, err
	}
	if routedAcct, ok := accountForLegacyConversationMeta(expected.RemoteConversationID, legacyConv.SourcePlatform); !ok || routedAcct != googleAccountID {
		return googleRosterMismatch, nil
	}
	if legacyConv.IsGroup != (expected.Kind == sqlite.ConversationKindGroup) {
		return googleRosterMismatch, nil
	}
	selfKeys := map[string]struct{}{}
	if v2 != nil {
		v2Self, serr := v2.ListSelfIdentities(googleAccountID)
		if serr != nil {
			return googleRosterUnavailable, serr
		}
		for _, id := range v2Self {
			selfKeys[googleIdentityCanonicalKey(googleAccountID, id.Kind, id.CanonicalValue)] = struct{}{}
		}
	}
	selfKeys = mergeLegacySelfKeys(selfKeys, legacyConv)
	for _, k := range expected.SelfKeys {
		selfKeys[k] = struct{}{}
	}
	legacyPeerKeys, parseState := parseLegacyGooglePeerKeys(googleAccountID, legacyConv.Participants, selfKeys)
	want := filterOutKeyMap(expected.PeerKeys, selfKeys)
	if len(want) == 0 {
		return googleRosterUnavailable, nil
	}
	return compareLegacyPeerKeys(legacyPeerKeys, parseState, want), nil
}

// AdoptedPendingRowFilter pre-loads conversation roster metadata once and
// returns a pure in-memory predicate that validates each pending row surfaced
// for an adopted legacy conversation ID inside ListPending's read snapshot.
// Historical snapshot-free Google rows, malformed/incomplete rosters, and rows
// belonging to an earlier recipient are excluded even if both stores have since
// moved the conversation to a replacement recipient.
func AdoptedPendingRowFilter(
	legacy *db.Store,
	v2 *sqlite.Store,
	legacyConversationID, v2ConversationID string,
) (func(sqlite.PendingRow) (bool, error), error) {
	legacyID := strings.TrimSpace(legacyConversationID)
	v2ID := strings.TrimSpace(v2ConversationID)
	if legacy == nil || v2 == nil || legacyID == "" {
		return func(sqlite.PendingRow) (bool, error) { return true, nil }, nil
	}

	var (
		hasLegacyConv    bool
		legacyConv       *db.Conversation
		legacyPeerKeys   map[string]struct{}
		legacyParseState legacyPeerParseState
		filterSelfKeys   map[string]struct{}
		hasV2Conv        bool
		v2Conv           sqlite.Conversation
		curV2Expected    *sqlite.ExpectedTarget
	)
	if lc, lerr := legacy.GetConversation(legacyID); lerr == nil && lc != nil {
		hasLegacyConv = true
		legacyConv = lc
	} else if lerr != nil && !errors.Is(lerr, sql.ErrNoRows) {
		return nil, fmt.Errorf("load legacy conversation %q for pending filter: %w", legacyID, lerr)
	}
	if vc, verr := v2.GetConversation(v2ID); verr == nil {
		hasV2Conv = true
		v2Conv = vc
		if vc.AccountID == googleAccountID {
			exp, selfKeys, gerr := v2GoogleExpectedTarget(v2, vc)
			if gerr != nil {
				return nil, fmt.Errorf("load v2 google roster %q for pending filter: %w", v2ID, gerr)
			}
			curV2Expected = exp
			filterSelfKeys = mergeLegacySelfKeys(selfKeys, legacyConv)
			if hasLegacyConv {
				legacyPeerKeys, legacyParseState = parseLegacyGooglePeerKeys(googleAccountID, legacyConv.Participants, filterSelfKeys)
			}
		}
	} else if verr != nil && !errors.Is(verr, sqlite.ErrNotFound) {
		return nil, fmt.Errorf("load v2 conversation %q for pending filter: %w", v2ID, verr)
	}

	return func(row sqlite.PendingRow) (bool, error) {
		expected, perr := row.ExpectedTarget()
		if perr != nil {
			return false, nil
		}
		if expected == nil {
			// Match Projector.legacyConversationID: historical snapshot-free
			// adopted Google rows lack immutable original-recipient evidence.
			if row.AccountID == googleAccountID {
				return false, nil
			}
			return true, nil
		}
		if expected.RemoteConversationID != "" && expected.RemoteConversationID != legacyID {
			return false, nil
		}
		if row.AccountID == googleAccountID {
			if len(expected.PeerKeys) == 0 || !hasLegacyConv || !hasV2Conv {
				return false, nil
			}
			if routedAcct, ok := accountForLegacyConversationMeta(legacyID, legacyConv.SourcePlatform); !ok || routedAcct != googleAccountID {
				return false, nil
			}
			if legacyConv.IsGroup != (expected.Kind == sqlite.ConversationKindGroup) {
				return false, nil
			}
			rowSelfKeys := filterSelfKeys
			rowLegacyPeerKeys := legacyPeerKeys
			rowLegacyParseState := legacyParseState
			if len(expected.SelfKeys) > 0 {
				rowSelfKeys = make(map[string]struct{}, len(filterSelfKeys)+len(expected.SelfKeys))
				for k := range filterSelfKeys {
					rowSelfKeys[k] = struct{}{}
				}
				for _, k := range expected.SelfKeys {
					rowSelfKeys[k] = struct{}{}
				}
				rowLegacyPeerKeys, rowLegacyParseState = parseLegacyGooglePeerKeys(googleAccountID, legacyConv.Participants, rowSelfKeys)
			}
			want := filterOutKeyMap(expected.PeerKeys, rowSelfKeys)
			if len(want) == 0 {
				return false, nil
			}
			switch compareLegacyPeerKeys(rowLegacyPeerKeys, rowLegacyParseState, want) {
			case googleRosterMatch, googleRosterUnavailable:
				// Match or genuinely empty temporary roster refresh.
			default:
				// Reject both verified mismatches and malformed/incomplete rosters.
				return false, nil
			}
			if v2Conv.Kind != expected.Kind || curV2Expected == nil || !sameStringSet(filterOutKeys(curV2Expected.PeerKeys, rowSelfKeys), filterOutKeys(expected.PeerKeys, rowSelfKeys)) {
				return false, nil
			}
		}
		return true, nil
	}, nil
}

func sameStringSet(a, b []string) bool {
	setA := make(map[string]struct{}, len(a))
	for _, s := range a {
		setA[s] = struct{}{}
	}
	setB := make(map[string]struct{}, len(b))
	for _, s := range b {
		setB[s] = struct{}{}
	}
	if len(setA) != len(setB) {
		return false
	}
	for s := range setA {
		if _, ok := setB[s]; !ok {
			return false
		}
	}
	return true
}

func expectedTargetsMatch(a, b *sqlite.ExpectedTarget) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Kind == b.Kind &&
		a.RemoteConversationID == b.RemoteConversationID &&
		a.ExactPeers == b.ExactPeers &&
		sameStringSet(a.PeerIdentityIDs, b.PeerIdentityIDs) &&
		sameStringSet(a.PeerKeys, b.PeerKeys)
}

func mergeVerifiedSelfTarget(base, next *sqlite.ExpectedTarget) *sqlite.ExpectedTarget {
	if next == nil {
		return nil
	}
	if base == nil || (len(base.SelfKeys) == 0 && len(base.SelfIdentityIDs) == 0) {
		return next
	}
	merged := *next
	peerKeySet := make(map[string]struct{}, len(merged.PeerKeys))
	for _, k := range merged.PeerKeys {
		peerKeySet[k] = struct{}{}
	}
	peerIDSet := make(map[string]struct{}, len(merged.PeerIdentityIDs))
	for _, id := range merged.PeerIdentityIDs {
		peerIDSet[id] = struct{}{}
	}
	selfKeySet := make(map[string]struct{}, len(merged.SelfKeys)+len(base.SelfKeys))
	for _, k := range merged.SelfKeys {
		if _, isPeer := peerKeySet[k]; !isPeer {
			selfKeySet[k] = struct{}{}
		}
	}
	for _, k := range base.SelfKeys {
		if _, isPeer := peerKeySet[k]; !isPeer {
			selfKeySet[k] = struct{}{}
		}
	}
	if len(selfKeySet) > 0 {
		merged.SelfKeys = make([]string, 0, len(selfKeySet))
		for k := range selfKeySet {
			merged.SelfKeys = append(merged.SelfKeys, k)
		}
		sort.Strings(merged.SelfKeys)
	}
	selfIDSet := make(map[string]struct{}, len(merged.SelfIdentityIDs)+len(base.SelfIdentityIDs))
	for _, id := range merged.SelfIdentityIDs {
		if _, isPeer := peerIDSet[id]; !isPeer {
			selfIDSet[id] = struct{}{}
		}
	}
	for _, id := range base.SelfIdentityIDs {
		if _, isPeer := peerIDSet[id]; !isPeer {
			selfIDSet[id] = struct{}{}
		}
	}
	if len(selfIDSet) > 0 {
		merged.SelfIdentityIDs = make([]string, 0, len(selfIDSet))
		for id := range selfIDSet {
			merged.SelfIdentityIDs = append(merged.SelfIdentityIDs, id)
		}
		sort.Strings(merged.SelfIdentityIDs)
	}
	return &merged
}

func mergeLegacySelfIntoExpectedTarget(target *sqlite.ExpectedTarget, legacyConv *db.Conversation) *sqlite.ExpectedTarget {
	if target == nil || legacyConv == nil {
		return target
	}
	extra := mergeLegacySelfKeys(nil, legacyConv)
	if len(extra) == 0 {
		return target
	}
	keys := make([]string, 0, len(extra))
	for k := range extra {
		keys = append(keys, k)
	}
	return mergeVerifiedSelfTarget(&sqlite.ExpectedTarget{SelfKeys: keys}, target)
}

func mergeLegacySelfKeys(base map[string]struct{}, legacyConv *db.Conversation) map[string]struct{} {
	if legacyConv == nil {
		return mergeLegacySelfKeysFromJSON(base, "")
	}
	return mergeLegacySelfKeysFromJSON(base, legacyConv.Participants)
}

func mergeLegacySelfKeysFromJSON(base map[string]struct{}, participantsJSON string) map[string]struct{} {
	merged := make(map[string]struct{}, len(base))
	for k := range base {
		merged[k] = struct{}{}
	}
	raw := strings.TrimSpace(participantsJSON)
	if raw == "" || raw == "[]" || raw == "null" {
		return merged
	}
	var rawElems []json.RawMessage
	if err := json.Unmarshal([]byte(raw), &rawElems); err != nil {
		return merged
	}
	for _, elem := range rawElems {
		var p legacyParticipantJSON
		if err := json.Unmarshal(elem, &p); err != nil {
			continue
		}
		if !p.IsMe && !p.IsMeCamel {
			continue
		}
		val := strings.TrimSpace(p.Number)
		if val == "" {
			val = strings.TrimSpace(p.Phone)
		}
		if val == "" {
			val = strings.TrimSpace(p.Email)
		}
		if val == "" || strings.EqualFold(val, "me") {
			continue
		}
		if key, err := v2keys.IdentityKey(googleAccountID, "sms", val); err == nil {
			merged[key.Kind+"\x1f"+key.Canonical] = struct{}{}
		}
	}
	return merged
}

func filterOutKeys(keys []string, exclude map[string]struct{}) []string {
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		if _, skip := exclude[k]; !skip {
			out = append(out, k)
		}
	}
	return out
}

func filterOutKeyMap(keys []string, exclude map[string]struct{}) map[string]struct{} {
	out := make(map[string]struct{}, len(keys))
	for _, k := range keys {
		if _, skip := exclude[k]; !skip {
			out[k] = struct{}{}
		}
	}
	return out
}

func legacyConversationMatchesExpectedTarget(
	v2 *sqlite.Store,
	legacyConv *db.Conversation,
	expected *sqlite.ExpectedTarget,
) (bool, error) {
	if v2 == nil || legacyConv == nil || expected == nil {
		return false, nil
	}
	if legacyConv.IsGroup != (expected.Kind == sqlite.ConversationKindGroup) {
		return false, nil
	}
	v2Self, err := v2.ListSelfIdentities(googleAccountID)
	if err != nil {
		return false, err
	}
	selfKeys := make(map[string]struct{}, len(v2Self))
	for _, id := range v2Self {
		selfKeys[googleIdentityCanonicalKey(googleAccountID, id.Kind, id.CanonicalValue)] = struct{}{}
	}
	selfKeys = mergeLegacySelfKeys(selfKeys, legacyConv)
	expectedPeerKeys := filterOutKeyMap(expected.PeerKeys, selfKeys)
	if len(expectedPeerKeys) == 0 {
		return false, nil
	}
	legacyPeerKeys, parseState := parseLegacyGooglePeerKeys(googleAccountID, legacyConv.Participants, selfKeys)
	return compareLegacyPeerKeys(legacyPeerKeys, parseState, expectedPeerKeys) == googleRosterMatch, nil
}

// verifyCallerExpectedGoogleTarget verifies optional caller-supplied Google
// recipient expectations (such as a direct-vs-group kind and peer list captured
// during /api/new-conversation before POST /api/v1/outbox/messages) against
// both the legacy conversation and any adopted v2 ExpectedTarget snapshot.
func verifyCallerExpectedGoogleTarget(
	v2 *sqlite.Store,
	legacyConversationID string,
	legacyConv *db.Conversation,
	expectedTarget *sqlite.ExpectedTarget,
	expectedIsGroup *bool,
	expectedPeers []string,
) error {
	if expectedIsGroup == nil && len(expectedPeers) == 0 {
		return nil
	}
	if expectedIsGroup != nil {
		if legacyConv != nil && legacyConv.IsGroup != *expectedIsGroup {
			return fmt.Errorf(
				"mirror conversation %q: caller expected is_group=%t but legacy thread has is_group=%t: %w",
				legacyConversationID,
				*expectedIsGroup,
				legacyConv.IsGroup,
				sqlite.ErrConversationIdentityConflict,
			)
		}
		if expectedTarget != nil && (expectedTarget.Kind == sqlite.ConversationKindGroup) != *expectedIsGroup {
			return fmt.Errorf(
				"mirror conversation %q: caller expected is_group=%t but v2 thread kind is %q: %w",
				legacyConversationID,
				*expectedIsGroup,
				expectedTarget.Kind,
				sqlite.ErrConversationIdentityConflict,
			)
		}
	}
	if len(expectedPeers) == 0 {
		return nil
	}
	var selfKeys map[string]struct{}
	if v2 != nil {
		v2Self, err := v2.ListSelfIdentities(googleAccountID)
		if err != nil {
			return fmt.Errorf("verify caller expected google target %q: %w", legacyConversationID, err)
		}
		selfKeys = make(map[string]struct{}, len(v2Self))
		for _, id := range v2Self {
			selfKeys[googleIdentityCanonicalKey(googleAccountID, id.Kind, id.CanonicalValue)] = struct{}{}
		}
	}
	selfKeys = mergeLegacySelfKeys(selfKeys, legacyConv)

	rawWantKeys := make(map[string]struct{}, len(expectedPeers))
	wantKeys := make(map[string]struct{}, len(expectedPeers))
	wantKeyList := make([]string, 0, len(expectedPeers))
	for _, rawPeer := range expectedPeers {
		rawPeer = strings.TrimSpace(rawPeer)
		if rawPeer == "" {
			continue
		}
		key := googleIdentityCanonicalKey(googleAccountID, sqlite.IdentityKind("e164"), rawPeer)
		rawWantKeys[key] = struct{}{}
		if _, isSelf := selfKeys[key]; isSelf {
			continue
		}
		if _, seen := wantKeys[key]; !seen {
			wantKeys[key] = struct{}{}
			wantKeyList = append(wantKeyList, key)
		}
	}
	if len(rawWantKeys) == 0 {
		return fmt.Errorf(
			"mirror conversation %q: caller expected_peers contained no verifiable peer identity: %w",
			legacyConversationID,
			sqlite.ErrConversationIdentityConflict,
		)
	}
	// Note-to-self: every caller expected peer is a known self identity.
	// Allow only threads with zero non-self peers (never authorize another person).
	if len(wantKeys) == 0 {
		if expectedTarget != nil && len(filterOutKeys(expectedTarget.PeerKeys, selfKeys)) > 0 {
			return fmt.Errorf(
				"mirror conversation %q: note-to-self send cannot target v2 conversation with non-self peers: %w",
				legacyConversationID,
				sqlite.ErrConversationIdentityConflict,
			)
		}
		if legacyConv != nil {
			legacyPeerKeys, parseState := parseLegacyGooglePeerKeys(googleAccountID, legacyConv.Participants, selfKeys)
			if parseState == legacyPeersIncomplete || len(legacyPeerKeys) > 0 {
				return fmt.Errorf(
					"mirror conversation %q: note-to-self send cannot target legacy conversation with non-self or unverifiable peers: %w",
					legacyConversationID,
					sqlite.ErrConversationIdentityConflict,
				)
			}
		}
		return nil
	}
	if expectedTarget != nil {
		v2NonSelfKeys := filterOutKeys(expectedTarget.PeerKeys, selfKeys)
		if len(v2NonSelfKeys) == 0 || !sameStringSet(v2NonSelfKeys, wantKeyList) {
			return fmt.Errorf(
				"mirror conversation %q: adopted google v2 conversation peers do not match caller expected_peers: %w",
				legacyConversationID,
				sqlite.ErrConversationIdentityConflict,
			)
		}
	}
	if legacyConv != nil {
		legacyPeerKeys, parseState := parseLegacyGooglePeerKeys(googleAccountID, legacyConv.Participants, selfKeys)
		switch parseState {
		case legacyPeersComplete:
			if compareLegacyPeerKeys(legacyPeerKeys, parseState, wantKeys) != googleRosterMatch {
				return fmt.Errorf(
					"mirror conversation %q: legacy conversation peers do not match caller expected_peers: %w",
					legacyConversationID,
					sqlite.ErrConversationIdentityConflict,
				)
			}
		case legacyPeersIncomplete:
			return fmt.Errorf(
				"mirror conversation %q: legacy conversation has unverifiable peer roster for caller expected_peers: %w",
				legacyConversationID,
				sqlite.ErrConversationIdentityConflict,
			)
		}
	}
	return nil
}

// NewLegacyReplyAliasResolver resolves provisional Google transport request IDs
// to their exact reconciled canonical echo IDs from the legacy store so replies
// queued before parent echo reconciliation dispatch with the permanent quote ID
// even while v2 ingest lags behind legacy reconciliation.
func NewLegacyReplyAliasResolver(
	legacy *db.Store,
	v2 *sqlite.Store,
) func(ctx context.Context, accountID, conversationID, provisionalRemoteID string) (string, error) {
	return func(_ context.Context, accountID, conversationID, provisionalRemoteID string) (string, error) {
		if legacy == nil || accountID != googleAccountID {
			return "", nil
		}
		reqID := strings.TrimSpace(provisionalRemoteID)
		if reqID == "" {
			return "", nil
		}
		echoedID, err := legacy.GetEchoedMessageIDForTmp(db.GoogleV2PlaceholderID(reqID))
		if err != nil || echoedID == "" {
			return "", err
		}
		if v2 != nil && strings.TrimSpace(conversationID) != "" {
			conv, cerr := v2.GetConversation(conversationID)
			if cerr == nil && strings.TrimSpace(conv.RemoteConversationID) != "" {
				if msg, merr := legacy.GetMessageByID(echoedID); merr == nil && msg != nil && msg.ConversationID != conv.RemoteConversationID {
					return "", nil
				} else if merr != nil {
					return "", merr
				}
			}
		}
		return echoedID, nil
	}
}

// ResolveConversationIDForRead maps a legacy conversation ID to its adopted v2
// conversation ID without mutating either store. Unknown or unmigrated IDs
// return the input unchanged; ambiguous, displaced, or shadowing legacy IDs
// return sqlite.ErrConversationIdentityConflict so callers do not fall through
// to unfiltered direct-v2 lookups.
func ResolveConversationIDForRead(
	legacy *db.Store,
	v2 *sqlite.Store,
	conversationID string,
) (string, error) {
	conversationID = strings.TrimSpace(conversationID)
	if conversationID == "" || legacy == nil || v2 == nil {
		return conversationID, nil
	}
	accountID, err := AccountForConversation(legacy, conversationID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			// Preserve direct v2 conversation-ID filters only when no legacy
			// conversation exists under this ID.
			return conversationID, nil
		}
		if errors.Is(err, ErrPlatformNotSendable) {
			return "", fmt.Errorf("read pending for conversation %q: %w", conversationID, sqlite.ErrConversationIdentityConflict)
		}
		return "", err
	}
	_, adoptedID, _, err := mirrorNaturalKeyWithOptions(legacy, v2, accountID, conversationID, true)
	if err != nil {
		return "", err
	}
	if adoptedID == "" {
		return conversationID, nil
	}
	return adoptedID, nil
}

// mirrorNaturalKey returns either (remoteID, adoptedID, expectedTarget, nil) to
// adopt one unambiguous same-account owner (retaining the verified Google
// ExpectedTarget snapshot) or (remoteID, "", nil, nil) to write under
// legacyConversationID. Ambiguous or mismatched ownership fails with
// sqlite.ErrConversationIdentityConflict.
func mirrorNaturalKey(legacy *db.Store, v2 *sqlite.Store, accountID, legacyConversationID string) (string, string, *sqlite.ExpectedTarget, error) {
	return mirrorNaturalKeyWithOptions(legacy, v2, accountID, legacyConversationID, false)
}

func mirrorNaturalKeyWithOptions(
	legacy *db.Store,
	v2 *sqlite.Store,
	accountID, legacyConversationID string,
	forPendingRead bool,
) (string, string, *sqlite.ExpectedTarget, error) {
	normalized := v2keys.NormalizeRemoteConversationID(accountPlatform(accountID), legacyConversationID)
	keys := []migration.Placement{{AccountID: accountID, RemoteConversationID: normalized}}
	for _, placement := range migration.ConversationPlacements(legacyConversationID) {
		if placement != keys[0] {
			keys = append(keys, placement)
		}
	}
	var otherOwners []sqlite.Conversation
	seenOther := make(map[string]struct{})
	for _, key := range keys {
		owner, err := v2.GetConversationByRemote(key.AccountID, key.RemoteConversationID)
		if errors.Is(err, sqlite.ErrNotFound) {
			continue
		}
		if err != nil {
			return "", "", nil, fmt.Errorf("mirror conversation %q: %w", legacyConversationID, err)
		}
		if owner.ConversationID != legacyConversationID {
			if _, seen := seenOther[owner.ConversationID]; !seen {
				seenOther[owner.ConversationID] = struct{}{}
				otherOwners = append(otherOwners, owner)
			}
		}
	}

	existing, err := v2.GetConversation(legacyConversationID)
	if err != nil && !errors.Is(err, sqlite.ErrNotFound) {
		return "", "", nil, fmt.Errorf("mirror conversation %q: %w", legacyConversationID, err)
	}
	hasExisting := err == nil

	displaced, derr := v2.HasDisplacedConversation(accountID, legacyConversationID)
	if derr != nil {
		return "", "", nil, fmt.Errorf("mirror conversation %q: %w", legacyConversationID, derr)
	}

	derivedID := v2keys.DeriveID("conversation", accountID, legacyConversationID)
	if len(otherOwners) > 0 {
		owner := otherOwners[0]
		if len(otherOwners) == 1 && !hasExisting && !displaced &&
			owner.AccountID == accountID &&
			owner.RemoteConversationID == legacyConversationID &&
			owner.ConversationID == derivedID {
			resolved, rerr := resolveLegacyConversationID(legacy, owner)
			if rerr != nil {
				return "", "", nil, fmt.Errorf("mirror conversation %q: %w", legacyConversationID, rerr)
			}
			if resolved == legacyConversationID {
				if legacy != nil {
					if legacyConv, lerr := legacy.GetConversation(legacyConversationID); lerr == nil {
						if routedAcct, ok := accountForLegacyConversationMeta(legacyConversationID, legacyConv.SourcePlatform); !ok || routedAcct != accountID {
							return "", "", nil, naturalKeyOwnedElsewhere(
								legacyConversationID,
								owner.ConversationID,
								sqlite.ErrConversationIdentityConflict,
							)
						}
					} else if !errors.Is(lerr, sql.ErrNoRows) {
						return "", "", nil, fmt.Errorf("mirror conversation %q: %w", legacyConversationID, lerr)
					}
				}
				var expected *sqlite.ExpectedTarget
				if accountID == googleAccountID && !forPendingRead {
					var rosterStatus googleRosterStatus
					var gerr error
					rosterStatus, expected, gerr = checkGoogleLegacyRoster(legacy, v2, owner, legacyConversationID)
					if gerr != nil {
						return "", "", nil, fmt.Errorf("mirror conversation %q: %w", legacyConversationID, gerr)
					}
					if rosterStatus != googleRosterMatch {
						return "", "", nil, naturalKeyOwnedElsewhere(
							legacyConversationID,
							owner.ConversationID,
							sqlite.ErrConversationIdentityConflict,
						)
					}
				}
				return owner.RemoteConversationID, owner.ConversationID, expected, nil
			}
		}
		return "", "", nil, naturalKeyOwnedElsewhere(
			legacyConversationID,
			owner.ConversationID,
			sqlite.ErrConversationIdentityConflict,
		)
	}

	if !hasExisting {
		if displaced {
			return "", "", nil, fmt.Errorf(
				"mirror conversation %q: remote binding was displaced: %w",
				legacyConversationID,
				sqlite.ErrConversationIdentityConflict,
			)
		}
		if derivedRow, derr := v2.GetConversation(derivedID); derr == nil && derivedRow.ConversationID != legacyConversationID {
			return "", "", nil, naturalKeyOwnedElsewhere(
				legacyConversationID,
				derivedRow.ConversationID,
				sqlite.ErrConversationIdentityConflict,
			)
		} else if derr != nil && !errors.Is(derr, sqlite.ErrNotFound) {
			return "", "", nil, fmt.Errorf("mirror conversation %q: %w", legacyConversationID, derr)
		}
		return normalized, "", nil, nil
	}
	if displaced {
		return "", "", nil, fmt.Errorf(
			"mirror conversation %q: v2 conversation %q binding was displaced: %w",
			legacyConversationID,
			existing.ConversationID,
			sqlite.ErrConversationIdentityConflict,
		)
	}
	switch {
	case existing.AccountID == accountID && existing.RemoteConversationID == normalized:
		return normalized, "", nil, nil
	case existing.AccountID == accountID && existing.RemoteConversationID == legacyConversationID:
		return legacyConversationID, "", nil, nil
	default:
		return "", "", nil, fmt.Errorf(
			"mirror conversation %q: v2 conversation %q is keyed by (%q, %q): %w",
			legacyConversationID,
			existing.ConversationID,
			existing.AccountID,
			existing.RemoteConversationID,
			sqlite.ErrConversationIdentityConflict,
		)
	}
}

func naturalKeyOwnedElsewhere(legacyConversationID, ownerConversationID string, cause error) error {
	return fmt.Errorf(
		"mirror conversation %q: natural key belongs to v2 conversation %q: %w",
		legacyConversationID,
		ownerConversationID,
		cause,
	)
}

func loadLegacyReplyTargetMessage(legacy *db.Store, legacyMessageID string) (*db.Message, error) {
	if err := db.ValidateGoogleMessageTarget(legacyMessageID); err != nil {
		return nil, err
	}
	target, err := legacy.GetMessageByID(legacyMessageID)
	if err != nil {
		return nil, fmt.Errorf("load legacy reply target %q: %w", legacyMessageID, err)
	}
	if target == nil && strings.HasPrefix(legacyMessageID, "tmp_") {
		echoedID, eerr := legacy.GetEchoedMessageIDForTmp(legacyMessageID)
		if eerr != nil {
			return nil, fmt.Errorf("resolve google reply target %q: %w", legacyMessageID, eerr)
		}
		if echoedID != "" {
			target, err = legacy.GetMessageByID(echoedID)
			if err != nil {
				return nil, fmt.Errorf("load resolved legacy reply target %q: %w", echoedID, err)
			}
		}
	}
	if target == nil {
		return nil, fmt.Errorf("%w: legacy message %q does not exist", ErrReplyTargetUnavailable, legacyMessageID)
	}
	return target, nil
}

func resolveGoogleV2PlaceholderTarget(
	ctx context.Context,
	v2 *sqlite.Store,
	repository *sqlite.MessageRepository,
	legacyMessageID string,
	requestID string,
	accountID string,
	conversationID string,
) (existingMessageID string, remoteMessageID string, found bool, err error) {
	outboxRepo, oerr := sqlite.NewOutboxRepository(v2, time.Now)
	if oerr != nil {
		return "", "", false, fmt.Errorf("mirror reply target %q: %w", legacyMessageID, oerr)
	}
	row, ferr := outboxRepo.FindByTransportRequestID(ctx, accountID, requestID)
	if errors.Is(ferr, sqlite.ErrNotFound) {
		return "", "", false, nil
	}
	if ferr != nil {
		return "", "", false, fmt.Errorf("resolve v2 reply target %q: %w", legacyMessageID, ferr)
	}
	if row.ConversationID != conversationID {
		return "", "", true, fmt.Errorf("%w: legacy message %q belongs to conversation %q", ErrReplyTargetUnavailable, legacyMessageID, row.ConversationID)
	}
	if row.LocalMessageID != nil && strings.TrimSpace(*row.LocalMessageID) != "" {
		if existing, gerr := repository.GetMessage(ctx, strings.TrimSpace(*row.LocalMessageID)); gerr == nil && existing.AccountID == accountID && existing.ConversationID == conversationID {
			return existing.MessageID, "", true, nil
		} else if gerr != nil && !errors.Is(gerr, sqlite.ErrNotFound) {
			return "", "", true, fmt.Errorf("load v2 reply target %q: %w", legacyMessageID, gerr)
		}
	}
	if row.ResultRemoteID != nil && strings.TrimSpace(*row.ResultRemoteID) != "" {
		return "", strings.TrimSpace(*row.ResultRemoteID), true, nil
	}
	return "", requestID, true, nil
}

// resolveExistingReplyTargetInV2 resolves a legacy reply target against v2
// without mutating either store, honoring exact tmp_ echo aliases and Google
// V2 placeholder outbox rows. Canonical exact echoes take precedence over
// pre-echo placeholder outbox rows so fresh replies after legacy reconciliation
// dispatch with the canonical quote ID even if v2 ingest lags behind legacy.
// When existingMessageID is empty, the caller may mirror target under
// remoteMessageID.
func resolveExistingReplyTargetInV2(
	ctx context.Context,
	legacy *db.Store,
	v2 *sqlite.Store,
	repository *sqlite.MessageRepository,
	legacyMessageID string,
	target *db.Message,
	accountID string,
	conversationID string,
) (existingMessageID string, resolvedTarget *db.Message, remoteMessageID string, err error) {
	resolvedTarget = target
	if accountID == googleAccountID && strings.HasPrefix(strings.TrimSpace(target.MessageID), "tmp_") {
		targetID := strings.TrimSpace(target.MessageID)
		echoedID, eerr := legacy.GetEchoedMessageIDForTmp(targetID)
		if eerr != nil {
			return "", nil, "", fmt.Errorf("resolve google reply target %q: %w", legacyMessageID, eerr)
		}
		if echoedID != "" {
			if canon, cerr := legacy.GetMessageByID(echoedID); cerr == nil && canon != nil && canon.ConversationID == target.ConversationID {
				resolvedTarget = canon
			}
			remoteMessageID = echoedID
		} else if strings.HasPrefix(targetID, db.GoogleV2PlaceholderPrefix) {
			requestID := strings.TrimPrefix(targetID, db.GoogleV2PlaceholderPrefix)
			existingID, outboxRemoteID, found, perr := resolveGoogleV2PlaceholderTarget(
				ctx, v2, repository, legacyMessageID, requestID, accountID, conversationID,
			)
			if perr != nil {
				return "", nil, "", perr
			}
			if !found {
				return "", nil, "", fmt.Errorf("%w: legacy message %q has no stable remote id", ErrReplyTargetUnavailable, legacyMessageID)
			}
			if existingID != "" {
				return existingID, resolvedTarget, "", nil
			}
			remoteMessageID = outboxRemoteID
		} else {
			return "", nil, "", fmt.Errorf("%w: legacy message %q has no stable remote id", ErrReplyTargetUnavailable, legacyMessageID)
		}
	} else {
		remoteMessageID, err = replyRemoteID(accountID, target)
		if err != nil {
			return "", nil, "", err
		}
	}
	if accountID == googleAccountID {
		// Check conflicting explicit Google SourceID BEFORE looking up by
		// remoteMessageID so another migrated row whose SourceID collides with
		// this row's legacy MessageID cannot bypass the unquotable-target guard.
		if sourceID := resolvedTarget.SourceID; sourceID != "" && sourceID != remoteMessageID {
			if existing, err := repository.GetMessageByRemote(ctx, accountID, conversationID, sourceID); err == nil {
				return "", nil, "", fmt.Errorf(
					"%w: legacy message %q is already stored as %q under unquotable remote id %q",
					ErrReplyTargetUnavailable,
					legacyMessageID,
					existing.MessageID,
					sourceID,
				)
			} else if !errors.Is(err, sqlite.ErrNotFound) {
				return "", nil, "", fmt.Errorf("load mirrored reply target %q: %w", legacyMessageID, err)
			}
		}
	}
	// Check exact remoteMessageID first so an existing legacy-reply copy (e.g.
	// Signal signal:<ts>) stays stable across idempotent retries even if ingest
	// later adds a bare-ID copy.
	if existing, err := repository.GetMessageByRemote(
		ctx,
		accountID,
		conversationID,
		remoteMessageID,
	); err == nil {
		return existing.MessageID, resolvedTarget, remoteMessageID, nil
	} else if !errors.Is(err, sqlite.ErrNotFound) {
		return "", nil, "", fmt.Errorf("load mirrored reply target %q: %w", legacyMessageID, err)
	}
	if accountID == signalAccountID {
		if bareID, ok := strings.CutPrefix(remoteMessageID, "signal:"); ok && bareID != "" {
			if existing, err := repository.GetMessageByRemote(ctx, accountID, conversationID, bareID); err == nil {
				// Reuse a migrated/ingested bare-ID Signal target only when dispatch
				// can determine its quote author (outgoing, or incoming with sender).
				// Otherwise keep signal:<ts> so replyQuoteSpec can fall back to legacy.
				if existing.Direction == sqlite.MessageDirectionOutgoing ||
					(existing.SenderIdentityID != nil && strings.TrimSpace(*existing.SenderIdentityID) != "") {
					return existing.MessageID, resolvedTarget, remoteMessageID, nil
				}
			} else if !errors.Is(err, sqlite.ErrNotFound) {
				return "", nil, "", fmt.Errorf("load mirrored reply target %q: %w", legacyMessageID, err)
			}
		}
	}
	return "", resolvedTarget, remoteMessageID, nil
}

func legacyReplyMirrorKey(accountID, conversationID, legacyMessageID string) string {
	digest := sha256.Sum256([]byte(accountID + "\x00" + conversationID + "\x00" + legacyMessageID))
	return fmt.Sprintf("%x", digest[:])
}

func legacyReplyMirrorMessageID(accountID, conversationID, remoteMessageID string) string {
	return "legacy-reply-remote:" + legacyReplyMirrorKey(accountID, conversationID, remoteMessageID)
}

// MirrorReplyTarget ensures the legacy message being replied to has a matching
// v2 message row so the durable service can validate ownership and derive the
// platform quote reference.
func MirrorReplyTarget(
	legacy *db.Store,
	v2 *sqlite.Store,
	legacyMessageID string,
) (string, error) {
	if legacy == nil {
		return "", errors.New("mirror reply target: legacy store is nil")
	}
	if v2 == nil {
		return "", errors.New("mirror reply target: v2 store is nil")
	}
	legacyMessageID = strings.TrimSpace(legacyMessageID)
	if legacyMessageID == "" {
		return "", fmt.Errorf("%w: reply target id is empty", ErrReplyTargetUnavailable)
	}
	target, err := loadLegacyReplyTargetMessage(legacy, legacyMessageID)
	if err != nil {
		return "", err
	}

	accountID, conversationID, err := MirrorConversation(legacy, v2, target.ConversationID)
	if err != nil {
		return "", err
	}
	if target.TimestampMS <= 0 {
		return "", fmt.Errorf(
			"%w: legacy message %q has no timestamp",
			ErrReplyTargetUnavailable,
			legacyMessageID,
		)
	}

	ctx := context.Background()
	repository, err := sqlite.NewMessageRepository(v2, time.Now)
	if err != nil {
		return "", fmt.Errorf("mirror reply target %q: %w", legacyMessageID, err)
	}

	existingID, resolvedTarget, remoteMessageID, err := resolveExistingReplyTargetInV2(
		ctx, legacy, v2, repository, legacyMessageID, target, accountID, conversationID,
	)
	if err != nil {
		return "", err
	}
	if existingID != "" {
		return existingID, nil
	}
	target = resolvedTarget

	key := legacyReplyMirrorKey(accountID, conversationID, remoteMessageID)
	messageID := "legacy-reply-remote:" + key
	inboxID := "legacy-reply-remote-inbox:" + key
	effectiveInboxID, err := repository.AppendInbox(ctx, sqlite.InboxRecord{
		InboxID:      inboxID,
		AccountID:    accountID,
		Generation:   0,
		DedupeKey:    inboxID,
		Codec:        "legacy.reply",
		CodecVersion: 1,
		Payload:      []byte("{}"),
	})
	if err != nil {
		return "", fmt.Errorf("append mirrored reply target %q: %w", legacyMessageID, err)
	}
	direction := sqlite.MessageDirectionIncoming
	if target.IsFromMe {
		direction = sqlite.MessageDirectionOutgoing
	}
	if err := repository.ProjectMessage(ctx, sqlite.MessageProjection{
		InboxID: effectiveInboxID,
		Message: sqlite.Message{
			MessageID:       messageID,
			ConversationID:  conversationID,
			AccountID:       accountID,
			RemoteMessageID: remoteMessageID,
			Direction:       direction,
			Body:            target.Body,
			State:           sqlite.MessageStateActive,
			OccurredAtMS:    target.TimestampMS,
		},
	}); err != nil {
		return "", fmt.Errorf("project mirrored reply target %q: %w", legacyMessageID, err)
	}
	mirrored, err := repository.GetMessageByRemote(ctx, accountID, conversationID, remoteMessageID)
	if err != nil {
		return "", fmt.Errorf("load projected reply target %q: %w", legacyMessageID, err)
	}
	return mirrored.MessageID, nil
}

// MirrorReadCursor dual-writes legacy mark-read state into the v2 canonical
// store without broadcasting a transport read receipt.
func MirrorReadCursor(
	ctx context.Context,
	legacy *db.Store,
	v2 *sqlite.Store,
	legacyConversationID string,
	atMS int64,
) error {
	if ctx == nil {
		return errors.New("mirror read cursor: context is nil")
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("mirror read cursor: %w", err)
	}
	if atMS <= 0 {
		return errors.New("mirror read cursor: timestamp must be positive")
	}
	mirrored, err := mirrorConversation(legacy, v2, legacyConversationID)
	if err != nil {
		return err
	}
	if err := v2.UpsertReadCursor(sqlite.ReadCursor{
		AccountID:         mirrored.accountID,
		DeviceID:          mirrored.deviceID,
		ConversationID:    mirrored.conversationID,
		LastReadMessageID: nil,
		LastReadAtMS:      atMS,
		UpdatedAtMS:       atMS,
	}); err != nil {
		return fmt.Errorf("mirror read cursor for conversation %q: %w", legacyConversationID, err)
	}
	return nil
}

func replyRemoteID(accountID string, target *db.Message) (string, error) {
	switch accountID {
	case googleAccountID:
		if remoteID := strings.TrimSpace(target.MessageID); remoteID != "" && !strings.HasPrefix(remoteID, "tmp_") {
			return remoteID, nil
		}
	case whatsappAccountID:
		if remoteID := strings.TrimSpace(target.SourceID); remoteID != "" {
			return remoteID, nil
		}
	case signalAccountID:
		legacyID := strings.TrimSpace(target.MessageID)
		if strings.HasPrefix(legacyID, "signal:local:") {
			break
		}
		if strings.HasPrefix(legacyID, "signal:") {
			timestamp := strings.TrimPrefix(legacyID, "signal:")
			if parsed, err := strconv.ParseInt(timestamp, 10, 64); err == nil && parsed > 0 {
				// Return the prefixed legacy ID so MirrorReplyTarget preserves
				// existing legacy-reply copies and falls back to legacy quote
				// lookup when no sender-bearing bare-ID v2 copy can be reused.
				return legacyID, nil
			}
		}
	}
	return "", fmt.Errorf(
		"%w: legacy message %q has no stable remote id",
		ErrReplyTargetUnavailable,
		target.MessageID,
	)
}

// accountBootstrap returns the bridge key and display name an account gets
// when the mirror is the first to create it. They match the live adapter
// bootstrap (cmd/v2stack.go liveAccountSpec) and the migration's account
// table, because v2 reads derive each conversation's platform from the bridge
// key (internal/v2read platformForBridgeKey maps "google_messages" to sms and
// passes unknown keys through, so "google" would read as platform "google").
func accountBootstrap(accountID string) (bridgeKey string, displayName string) {
	switch accountID {
	case whatsappAccountID:
		return "whatsmeow", "WhatsApp"
	case signalAccountID:
		return "signal_cli", "Signal"
	default:
		return "google_messages", "Google Messages"
	}
}

// accountPlatform names the migration's platform for a live account, the
// vocabulary v2keys.NormalizeRemoteConversationID keys on.
func accountPlatform(accountID string) string {
	switch accountID {
	case whatsappAccountID:
		return "whatsapp"
	case signalAccountID:
		return "signal"
	default:
		return "sms"
	}
}

// localDeviceID names the local device the mirror creates for an account that
// has none. It is account-scoped because devices.device_id is a global primary
// key, so one shared ID would collide across accounts. Before UpsertDevice
// refused cross-account writes, a shared ID let mirroring a second account take
// over the first account's device row whenever that row had no read cursors
// (with cursors, the read_cursors foreign key failed the write).
func localDeviceID(accountID string) string {
	return "local-primary:" + accountID
}

// EnsureLocalDevice returns the ID of the account's local installation device,
// creating one only when the account has none. A migrated store already holds
// the account's current local device under a derived ID, and
// devices_current_local_uq rejects a second current one, so the mirror must
// not assume localDeviceID.
func EnsureLocalDevice(v2 *sqlite.Store, accountID string, nowMS int64) (string, error) {
	device, err := v2.EnsureLocalInstallationDevice(context.Background(), sqlite.Device{
		DeviceID:    localDeviceID(accountID),
		AccountID:   accountID,
		Kind:        sqlite.DeviceKindLocalInstallation,
		DisplayName: "OpenMessage",
		State:       sqlite.DeviceStateActive,
		IsCurrent:   true,
		CreatedAtMS: nowMS,
		UpdatedAtMS: nowMS,
	})
	if err != nil {
		return "", fmt.Errorf("ensure local device for account %q: %w", accountID, err)
	}
	return device.DeviceID, nil
}
