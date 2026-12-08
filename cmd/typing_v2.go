package cmd

import (
	"strings"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/client"
	"github.com/maxghenis/openmessage/internal/signallive"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
	"github.com/maxghenis/openmessage/internal/v2keys"
)

func publishV2TypingEphemeral(
	store *sqlite.Store,
	publish func(conversationID, senderName, senderNumber string, typing bool, media string),
	event bridge.EphemeralEvent,
) {
	if store == nil || publish == nil || event.Typing == nil {
		return
	}
	typing := event.Typing
	if typing.Actor.IsSelf {
		return
	}
	conv, err := store.GetConversationByRemote(event.AccountID, typing.RemoteConversationID)
	if err != nil {
		return
	}
	senderName := strings.TrimSpace(typing.Actor.Name)
	senderNumber := strings.TrimSpace(typing.Actor.Canonical)
	if senderNumber == "" {
		senderNumber = strings.TrimSpace(typing.Actor.Raw)
	}

	if selfIdentities, err := store.ListSelfIdentities(event.AccountID); err == nil {
		for _, selfID := range selfIdentities {
			if typingActorMatchesIdentity(typing.Actor, selfID) {
				return
			}
		}
	}

	participants, err := store.ListParticipants(conv.ConversationID)
	if err == nil {
		var fallbackPeerName string
		for _, participant := range participants {
			identity, idErr := store.GetIdentity(participant.IdentityID)
			if idErr != nil {
				continue
			}
			displayName := strings.TrimSpace(participant.DisplayName)
			if displayName == "" {
				displayName = strings.TrimSpace(identity.DisplayName)
			}
			if typingActorMatchesIdentity(typing.Actor, identity) {
				if identity.IsSelf {
					return
				}
				if senderName == "" && displayName != "" {
					senderName = displayName
				}
				if senderNumber == "" && strings.TrimSpace(identity.CanonicalValue) != "" {
					senderNumber = strings.TrimSpace(identity.CanonicalValue)
				}
			} else if !identity.IsSelf && fallbackPeerName == "" && displayName != "" {
				fallbackPeerName = displayName
			}
		}
		if senderName == "" && conv.Kind == sqlite.ConversationKindDirect {
			if fallbackPeerName != "" {
				senderName = fallbackPeerName
			} else if title := strings.TrimSpace(conv.Title); title != "" {
				senderName = title
			}
		}
	}

	if senderName == "" {
		accountPlatform := ""
		if account, err := store.GetAccount(event.AccountID); err == nil {
			accountPlatform = v2TypingAccountPlatform(account.BridgeKey)
		}
		if identity, isSelf, found := lookupTypingIdentity(store, event.AccountID, accountPlatform, senderNumber, strings.TrimSpace(typing.Actor.Raw)); found {
			if isSelf {
				return
			}
			if name := strings.TrimSpace(identity.DisplayName); name != "" {
				senderName = name
			}
		}
	}

	publish(conv.ConversationID, senderName, senderNumber, typing.Typing, typing.Media)
}

func v2TypingAccountPlatform(bridgeKey string) string {
	switch strings.ToLower(strings.TrimSpace(bridgeKey)) {
	case "signal", "signal_cli":
		return "signal"
	case "whatsapp", "whatsmeow":
		return "whatsapp"
	case "google", "google_messages", "sms", "rcs":
		return "google_messages"
	default:
		return strings.ToLower(strings.TrimSpace(bridgeKey))
	}
}

type canonicalIdentityCandidate struct {
	kind      sqlite.IdentityKind
	canonical string
}

func appendWhatsAppIdentityAliases(dst []canonicalIdentityCandidate, raw string) []canonicalIdentityCandidate {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return dst
	}
	if e164 := whatsAppPhoneJIDToE164(trimmed); e164 != "" {
		return append(dst,
			canonicalIdentityCandidate{kind: sqlite.IdentityKind("e164"), canonical: e164},
			canonicalIdentityCandidate{kind: sqlite.IdentityKind("phone"), canonical: e164},
		)
	}
	if digits := e164Digits(trimmed); digits != "" {
		return append(dst,
			canonicalIdentityCandidate{kind: sqlite.IdentityKind("jid"), canonical: digits + "@s.whatsapp.net"},
			canonicalIdentityCandidate{kind: sqlite.IdentityKind("jid"), canonical: digits + "@c.us"},
		)
	}
	return dst
}

func whatsAppPhoneJIDToE164(raw string) string {
	trimmed := strings.ToLower(strings.TrimSpace(raw))
	user, domain, ok := strings.Cut(trimmed, "@")
	if !ok || (domain != "s.whatsapp.net" && domain != "c.us") {
		return ""
	}
	user, _, _ = strings.Cut(user, ":")
	if user == "" {
		return ""
	}
	for _, r := range user {
		if r < '0' || r > '9' {
			return ""
		}
	}
	return "+" + user
}

func e164Digits(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if !strings.HasPrefix(trimmed, "+") {
		return ""
	}
	var digits strings.Builder
	for _, r := range trimmed[1:] {
		if r >= '0' && r <= '9' {
			digits.WriteRune(r)
		} else if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' {
			return ""
		}
	}
	if digits.Len() == 0 {
		return ""
	}
	return digits.String()
}

func lookupTypingIdentity(store *sqlite.Store, accountID, accountPlatform string, candidates ...string) (sqlite.Identity, bool, bool) {
	if store == nil || strings.TrimSpace(accountID) == "" {
		return sqlite.Identity{}, false, false
	}
	platforms := []string{accountPlatform}
	if accountPlatform == "" {
		platforms = []string{"signal", "whatsapp", ""}
	}
	seenKeys := make(map[string]struct{})
	for _, rawCandidate := range candidates {
		trimmed := strings.TrimSpace(rawCandidate)
		if trimmed == "" {
			continue
		}
		var queries []canonicalIdentityCandidate
		for _, platform := range platforms {
			key, err := v2keys.IdentityKey(accountID, platform, trimmed)
			if err != nil {
				continue
			}
			queries = append(queries, canonicalIdentityCandidate{
				kind:      sqlite.IdentityKind(key.Kind),
				canonical: key.Canonical,
			})
			if key.Kind == "e164" {
				queries = append(queries, canonicalIdentityCandidate{
					kind:      sqlite.IdentityKind("phone"),
					canonical: key.Canonical,
				})
			}
			if platform == "whatsapp" {
				queries = appendWhatsAppIdentityAliases(queries, trimmed)
			}
		}
		for _, q := range queries {
			dedupeKey := string(q.kind) + "\x00" + q.canonical
			if _, seen := seenKeys[dedupeKey]; seen {
				continue
			}
			seenKeys[dedupeKey] = struct{}{}
			identity, err := store.GetIdentityByCanonical(accountID, q.kind, q.canonical)
			if err != nil {
				continue
			}
			if identity.IsSelf {
				return identity, true, true
			}
			if strings.TrimSpace(identity.DisplayName) != "" {
				return identity, false, true
			}
		}
	}
	return sqlite.Identity{}, false, false
}

func typingActorMatchesIdentity(actor bridge.IdentityRef, identity sqlite.Identity) bool {
	actorCandidates := []string{
		strings.TrimSpace(actor.Canonical),
		strings.TrimSpace(actor.Raw),
	}
	identityCandidates := []string{
		strings.TrimSpace(identity.CanonicalValue),
		strings.TrimSpace(identity.RawValue),
	}
	for _, a := range actorCandidates {
		if a == "" {
			continue
		}
		normA := client.NormalizeTypingParticipant(a)
		e164A := whatsAppPhoneJIDToE164(a)
		if e164A == "" {
			if digits := e164Digits(a); digits != "" {
				e164A = "+" + digits
			}
		}
		for _, b := range identityCandidates {
			if b == "" {
				continue
			}
			if strings.EqualFold(a, b) {
				return true
			}
			if normB := client.NormalizeTypingParticipant(b); normA != "" && normA == normB {
				return true
			}
			if e164A != "" {
				e164B := whatsAppPhoneJIDToE164(b)
				if e164B == "" {
					if digits := e164Digits(b); digits != "" {
						e164B = "+" + digits
					}
				}
				if e164B != "" && e164A == e164B {
					return true
				}
			}
			if signallive.AddressesMatch(a, b) {
				return true
			}
		}
	}
	return false
}
