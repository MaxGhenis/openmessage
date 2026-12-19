package ingest

import (
	"strings"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
	"github.com/maxghenis/openmessage/internal/v2keys"
)

// ensureDirectPeerParticipant links an already-resolved remote identity to a
// direct conversation. Conversations minted from message frames (the only
// shape Signal 1:1 threads ever take — the Signal decoder emits no
// ConversationEvent for them) otherwise carry zero participants, which makes
// them render nameless and participant-less on every read surface (#155).
func (w *Worker) ensureDirectPeerParticipant(
	conversation sqlite.Conversation,
	identity sqlite.Identity,
) error {
	if conversation.Kind != sqlite.ConversationKindDirect {
		return nil
	}
	if identity.IsSelf || strings.TrimSpace(identity.IdentityID) == "" {
		return nil
	}
	participant := sqlite.ConversationParticipant{
		AccountID:      conversation.AccountID,
		ConversationID: conversation.ConversationID,
		IdentityID:     identity.IdentityID,
		Role:           sqlite.ParticipantRoleMember,
		DisplayName:    identity.DisplayName,
		IsActive:       true,
	}
	// Upgraded WhatsApp direct threads may carry an older phone-JID peer link
	// (e.g. 15555550105@s.whatsapp.net stored as kind="jid") from before direct
	// peer inference normalized phone JIDs to E.164. Reconcile those equivalent
	// links atomically so projecting the E.164 peer never leaves two active peers.
	var replaceIdentityIDs []string
	if identity.Kind == "e164" &&
		strings.HasPrefix(identity.CanonicalValue, "+") &&
		strings.Contains(conversation.RemoteConversationID, "@") {
		peers, err := w.store.ListConversationPeerIdentities(conversation.AccountID, conversation.ConversationID)
		if err != nil {
			return err
		}
		for _, peer := range peers {
			if peer.IdentityID == identity.IdentityID || peer.Kind != "jid" {
				continue
			}
			if whatsAppIdentity(peer.CanonicalValue, "", false).Raw == identity.CanonicalValue {
				replaceIdentityIDs = append(replaceIdentityIDs, peer.IdentityID)
			}
		}
	}
	if len(replaceIdentityIDs) > 0 {
		_, err := w.store.EnsureConversationParticipantReconciling(participant, replaceIdentityIDs)
		return err
	}
	_, err := w.store.EnsureConversationParticipant(participant)
	return err
}

// ensureDirectPeerFromRemoteID recovers the peer of a direct conversation from
// its remote conversation ID when the message itself carries no usable sender
// (every outgoing message, and inbound frames with an unresolvable sender).
// Only address-shaped remote IDs yield a peer; opaque thread ids (Google
// Messages) are skipped rather than guessed.
func (w *Worker) ensureDirectPeerFromRemoteID(
	accountID string,
	platform bridge.Platform,
	conversation sqlite.Conversation,
	remoteConversationID string,
) error {
	if conversation.Kind != sqlite.ConversationKindDirect {
		return nil
	}
	address := directPeerAddress(platform, remoteConversationID)
	if address == "" {
		return nil
	}
	identity, err := w.resolveIdentity(accountID, platform, bridge.IdentityRef{Raw: address})
	if err != nil {
		// A remote ID that does not canonicalize to a usable identity must not
		// fail the message projection it was incidental to.
		w.logger.Debug().
			Str("account_id", accountID).
			Str("remote_conversation_id", remoteConversationID).
			Err(err).
			Msg("ingest: could not derive direct peer identity from remote conversation ID")
		return nil
	}
	return w.ensureDirectPeerParticipant(conversation, identity)
}

// conversationKindForRemoteID infers a conversation's shape from its remote ID
// and reports whether the ID determines it at all.
//
// Only the Google decoder emits ConversationEvent frames, so every Signal and
// WhatsApp conversation is minted from a message frame — and message events
// carry no kind. Defaulting those to "direct" recorded every post-cutover
// Signal/WhatsApp group as a 1:1 (#155), which both mis-renders the thread and
// would let direct-peer repair attach whoever spoke first as a group's sole
// peer. The remote ID is authoritative for these platforms, so read it.
func conversationKindForRemoteID(
	platform bridge.Platform,
	remoteConversationID string,
) (sqlite.ConversationKind, bool) {
	value := strings.TrimSpace(remoteConversationID)
	if value == "" {
		return "", false
	}
	switch platform {
	case bridge.PlatformSignal:
		if strings.HasPrefix(value, "signal-group:") {
			return sqlite.ConversationKindGroup, true
		}
		if strings.HasPrefix(value, "signal:") {
			return sqlite.ConversationKindDirect, true
		}
		return "", false
	case bridge.PlatformWhatsApp:
		switch {
		case strings.Contains(value, "@g.us"):
			return sqlite.ConversationKindGroup, true
		case strings.Contains(value, "@broadcast"):
			return sqlite.ConversationKindBroadcast, true
		case strings.Contains(value, "@"):
			return sqlite.ConversationKindDirect, true
		}
		return "", false
	default:
		// Google Messages thread ids are opaque ("3031" is a group or a 1:1
		// with equal likelihood); its decoder emits ConversationEvent frames
		// that carry the real kind, so never guess here.
		return "", false
	}
}

// directPeerAddress extracts the remote party's address from a direct
// conversation's remote ID. Group forms and opaque ids return "".
func directPeerAddress(platform bridge.Platform, remoteConversationID string) string {
	value := strings.TrimSpace(remoteConversationID)
	if value == "" {
		return ""
	}
	switch platform {
	case bridge.PlatformSignal:
		if strings.HasPrefix(value, "signal-group:") {
			return ""
		}
		return strings.TrimSpace(strings.TrimPrefix(value, "signal:"))
	case bridge.PlatformWhatsApp:
		jid := strings.TrimSpace(strings.TrimPrefix(value, "whatsapp:"))
		if jid == "" || strings.Contains(jid, "@g.us") || strings.Contains(jid, "@broadcast") {
			return ""
		}
		return whatsAppIdentity(jid, "", false).Raw
	default:
		// Google Messages thread ids ("3031") and everything else are opaque:
		// they name no addressable party, so there is nothing to ensure.
		return ""
	}
}

// addressable reports whether a roster entry carries an address an identity
// can be keyed from. An entry with no number (libgm delivers these: observed
// live between 2026-08 and 2026-10, 1:1 snapshots listed the account itself
// three to five times, all but one without a number) or with one v2keys
// rejects (a bare "+") names no identity, so it can neither add a member nor
// rule one out.
func addressable(accountID string, platform bridge.Platform, reference bridge.IdentityRef) bool {
	raw := identityRaw(reference)
	if raw == "" {
		return false
	}
	_, err := v2keys.IdentityKey(accountID, string(platform), raw)
	return err == nil
}

// addressableParticipants splits roster entries into the addressable ones and
// the rest, keeping each in order.
func addressableParticipants(
	accountID string,
	platform bridge.Platform,
	participants []bridge.Participant,
) (usable, unaddressable []bridge.Participant) {
	usable = make([]bridge.Participant, 0, len(participants))
	for _, participant := range participants {
		if addressable(accountID, platform, participant.Identity) {
			usable = append(usable, participant)
		} else {
			unaddressable = append(unaddressable, participant)
		}
	}
	return usable, unaddressable
}
