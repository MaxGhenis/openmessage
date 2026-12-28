package web

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/rs/zerolog"
	watypes "go.mau.fi/whatsmeow/types"

	"github.com/maxghenis/openmessage/internal/storage/sqlite"
	"github.com/maxghenis/openmessage/internal/v2keys"
	"github.com/maxghenis/openmessage/internal/whatsapplive"
)

// readReceiptPeerLookup resolves currently verified same-account peer remote
// conversation IDs (WhatsApp LID <-> PN JID; Signal ACI <-> E.164).
type readReceiptPeerLookup struct {
	v2                    *V2Options
	v2Primary             bool
	whatsappSessionDBPath string
	signalContacts        func() map[string]string
	logger                zerolog.Logger
}

func newReadReceiptPeerLookup(
	v2 *V2Options,
	v2Primary bool,
	dataDir string,
	signalContacts func() map[string]string,
	logger zerolog.Logger,
) *readReceiptPeerLookup {
	sessionPath := ""
	if trimmed := strings.TrimSpace(dataDir); trimmed != "" {
		sessionPath = filepath.Join(trimmed, "whatsapp-session.db")
	}
	return &readReceiptPeerLookup{
		v2:                    v2,
		v2Primary:             v2Primary,
		whatsappSessionDBPath: sessionPath,
		signalContacts:        signalContacts,
		logger:                logger,
	}
}

// readReceiptPeerResolver caches per-request WhatsApp session LID mappings and
// Signal contacts across multiple expand calls (such as settings snapshots).
type readReceiptPeerResolver struct {
	lookup            *readReceiptPeerLookup
	waLoaded          bool
	waErr             error
	waLIDToPN         map[string]watypes.JID
	waPNToLIDs        map[string][]watypes.JID
	sigContactsLoaded bool
	sigContacts       map[string]string
}

func (l *readReceiptPeerLookup) newResolver() *readReceiptPeerResolver {
	return &readReceiptPeerResolver{lookup: l}
}

// expand returns remoteConversationID followed by any currently verified,
// symmetric same-account peer remote conversation IDs, deduplicated.
func (l *readReceiptPeerLookup) expand(platform, accountID, remoteConversationID string) ([]string, error) {
	return l.expandWith(platform, accountID, remoteConversationID, l.lookupPeers)
}

func (r *readReceiptPeerResolver) expand(platform, accountID, remoteConversationID string) ([]string, error) {
	if r == nil || r.lookup == nil {
		rid := strings.TrimSpace(remoteConversationID)
		if rid == "" {
			return nil, nil
		}
		return []string{rid}, nil
	}
	return r.lookup.expandWith(platform, accountID, remoteConversationID, r.lookupPeers)
}

func (l *readReceiptPeerLookup) expandWith(
	platform, accountID, remoteConversationID string,
	lookupFn func(platform, accountID, convID string) ([]string, error),
) ([]string, error) {
	p := normalizeReadReceiptPlatform(platform)
	rid := strings.TrimSpace(remoteConversationID)
	if rid == "" {
		return nil, nil
	}
	out := []string{rid}
	if l == nil {
		return out, nil
	}
	peers, err := lookupFn(p, accountID, rid)
	if err != nil {
		return nil, err
	}
	seen := map[string]struct{}{rid: {}}
	for _, peer := range peers {
		peer = strings.TrimSpace(peer)
		if peer == "" {
			continue
		}
		if _, dup := seen[peer]; dup {
			continue
		}
		reversePeers, err := lookupFn(p, accountID, peer)
		if err != nil {
			return nil, err
		}
		if !containsPeerConversationID(p, reversePeers, rid) {
			continue
		}
		seen[peer] = struct{}{}
		out = append(out, peer)
	}
	return out, nil
}

func containsPeerConversationID(platform string, peers []string, target string) bool {
	for _, peer := range peers {
		if samePeerConversationID(platform, peer, target) {
			return true
		}
	}
	return false
}

func samePeerConversationID(platform, a, b string) bool {
	a = strings.TrimSpace(a)
	b = strings.TrimSpace(b)
	if a == b {
		return true
	}
	switch platform {
	case "whatsapp":
		ua, sa, oka := parseWAConversationID(a)
		ub, sb, okb := parseWAConversationID(b)
		return oka && okb && ua == ub && sa == sb
	case "signal":
		return strings.EqualFold(a, b)
	default:
		return false
	}
}

func (l *readReceiptPeerLookup) lookupPeers(platform, accountID, convID string) ([]string, error) {
	switch platform {
	case "whatsapp":
		return l.lookupWhatsAppPeers(convID)
	case "signal":
		var sigContacts map[string]string
		if l.signalContacts != nil {
			sigContacts = l.signalContacts()
		}
		return l.lookupSignalPeers(accountID, convID, sigContacts)
	default:
		return nil, nil
	}
}

func (r *readReceiptPeerResolver) lookupPeers(platform, accountID, convID string) ([]string, error) {
	switch platform {
	case "whatsapp":
		return r.lookupWhatsAppPeers(convID)
	case "signal":
		if !r.sigContactsLoaded {
			r.sigContactsLoaded = true
			if r.lookup.signalContacts != nil {
				r.sigContacts = r.lookup.signalContacts()
			}
		}
		return r.lookup.lookupSignalPeers(accountID, convID, r.sigContacts)
	default:
		return nil, nil
	}
}

func (r *readReceiptPeerResolver) lookupWhatsAppPeers(convID string) ([]string, error) {
	user, server, ok := parseWAConversationID(convID)
	if !ok || r.lookup.whatsappSessionDBPath == "" {
		return nil, nil
	}
	if !r.waLoaded {
		r.waLoaded = true
		r.waLIDToPN, r.waPNToLIDs, r.waErr = whatsapplive.LoadLIDMapFromSessionStore(r.lookup.whatsappSessionDBPath)
		if r.waErr != nil {
			r.lookup.logger.Warn().Err(r.waErr).Msg("Failed to look up WhatsApp peer in session store")
		}
	}
	if r.waErr != nil {
		return nil, r.waErr
	}
	switch server {
	case watypes.HiddenUserServer:
		if pnJID, exists := r.waLIDToPN[user]; exists {
			if pn := normalizeWAUserDigits(pnJID.User, watypes.DefaultUserServer); pn != "" {
				return []string{"whatsapp:" + pn + "@" + watypes.DefaultUserServer}, nil
			}
		}
	case watypes.DefaultUserServer:
		var peers []string
		for _, lidJID := range r.waPNToLIDs[user] {
			if lid := normalizeWAUserDigits(lidJID.User, watypes.HiddenUserServer); lid != "" {
				peers = append(peers, "whatsapp:"+lid+"@"+watypes.HiddenUserServer)
			}
		}
		return peers, nil
	}
	return nil, nil
}

func (l *readReceiptPeerLookup) lookupWhatsAppPeers(convID string) ([]string, error) {
	user, server, ok := parseWAConversationID(convID)
	if !ok || l.whatsappSessionDBPath == "" {
		return nil, nil
	}
	switch server {
	case watypes.HiddenUserServer:
		pnJID, err := whatsapplive.LookupPNFromSessionStore(l.whatsappSessionDBPath, user)
		if err != nil {
			l.logger.Warn().Err(err).Msg("Failed to look up WhatsApp peer in session store")
			return nil, err
		}
		if pn := normalizeWAUserDigits(pnJID.User, watypes.DefaultUserServer); pn != "" {
			return []string{"whatsapp:" + pn + "@" + watypes.DefaultUserServer}, nil
		}
	case watypes.DefaultUserServer:
		lidJIDs, err := whatsapplive.LookupLIDsFromSessionStore(l.whatsappSessionDBPath, user)
		if err != nil {
			l.logger.Warn().Err(err).Msg("Failed to look up WhatsApp peer in session store")
			return nil, err
		}
		var peers []string
		for _, lidJID := range lidJIDs {
			if lid := normalizeWAUserDigits(lidJID.User, watypes.HiddenUserServer); lid != "" {
				peers = append(peers, "whatsapp:"+lid+"@"+watypes.HiddenUserServer)
			}
		}
		return peers, nil
	}
	return nil, nil
}

func parseWAConversationID(convID string) (user string, server string, ok bool) {
	rawJID, hasPrefix := strings.CutPrefix(strings.TrimSpace(convID), "whatsapp:")
	if !hasPrefix {
		return "", "", false
	}
	jid, err := watypes.ParseJID(rawJID)
	if err != nil {
		return "", "", false
	}
	jid = jid.ToNonAD()
	if jid.User == "" || (jid.Server != watypes.HiddenUserServer && jid.Server != watypes.DefaultUserServer) {
		return "", "", false
	}
	return jid.User, jid.Server, true
}

func normalizeWAUserDigits(raw, expectedServer string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if strings.Contains(trimmed, "@") {
		jid, err := watypes.ParseJID(trimmed)
		if err != nil || jid.Server != expectedServer {
			return ""
		}
		trimmed = jid.User
	}
	trimmed = strings.TrimPrefix(trimmed, "+")
	if trimmed == "" {
		return ""
	}
	for _, ch := range trimmed {
		if ch < '0' || ch > '9' {
			return ""
		}
	}
	return trimmed
}

func (l *readReceiptPeerLookup) lookupSignalPeers(accountID, convID string, sigContacts map[string]string) ([]string, error) {
	var out []string
	out = append(out, signalPeersFromContacts(convID, sigContacts)...)
	if l.v2Primary && l.v2 != nil && l.v2.V2Store != nil && strings.TrimSpace(accountID) != "" {
		v2Peers, err := signalPeersFromV2Store(l.v2.V2Store, accountID, convID, sigContacts)
		if err != nil {
			l.logger.Warn().Err(signalV2LookupCause(err)).Msg("Failed to look up Signal peer in v2 store")
			return nil, err
		}
		out = append(out, v2Peers...)
	}
	return out, nil
}

func signalPeersFromContacts(convID string, contacts map[string]string) []string {
	if len(contacts) == 0 {
		return nil
	}
	rawAddr, ok := strings.CutPrefix(strings.TrimSpace(convID), "signal:")
	if !ok {
		return nil
	}
	rawAddr = strings.TrimSpace(rawAddr)
	if rawAddr == "" {
		return nil
	}
	if strings.HasPrefix(rawAddr, "+") {
		if matched := signalContactACIForNumber(contacts, rawAddr); matched != "" {
			return []string{"signal:" + matched}
		}
		return nil
	}
	if num := signalContactNumberForACI(contacts, rawAddr); num != "" {
		if matchedACI := signalContactACIForNumber(contacts, num); matchedACI != "" && strings.EqualFold(matchedACI, rawAddr) {
			return []string{"signal:" + num}
		}
	}
	return nil
}

func signalContactNumberForACI(contacts map[string]string, aci string) string {
	aci = strings.TrimSpace(aci)
	if aci == "" {
		return ""
	}
	if num, ok := contacts[aci]; ok {
		return strings.TrimSpace(num)
	}
	for k, num := range contacts {
		if strings.EqualFold(strings.TrimSpace(k), aci) {
			return strings.TrimSpace(num)
		}
	}
	return ""
}

func signalContactACIForNumber(contacts map[string]string, number string) string {
	number = strings.TrimSpace(number)
	if number == "" {
		return ""
	}
	var matched string
	for aci, num := range contacts {
		if strings.TrimSpace(num) == number && strings.TrimSpace(aci) != "" {
			trimmedACI := strings.TrimSpace(aci)
			if matched != "" && !strings.EqualFold(matched, trimmedACI) {
				return ""
			}
			matched = trimmedACI
		}
	}
	return matched
}

func signalNumberHasOtherACI(contacts map[string]string, number, aci string) bool {
	number = strings.TrimSpace(number)
	aci = strings.TrimSpace(aci)
	if number == "" {
		return false
	}
	for otherACI, otherNum := range contacts {
		otherACI = strings.TrimSpace(otherACI)
		if strings.TrimSpace(otherNum) == number && otherACI != "" && !strings.EqualFold(otherACI, aci) {
			return true
		}
	}
	return false
}

func signalV2LookupCause(err error) error {
	for unwrapped := errors.Unwrap(err); unwrapped != nil; unwrapped = errors.Unwrap(err) {
		err = unwrapped
	}
	return err
}

func signalPeersFromV2Store(v2Store *sqlite.Store, accountID, remote string, sigContacts map[string]string) ([]string, error) {
	if v2Store == nil || strings.TrimSpace(accountID) == "" {
		return nil, nil
	}
	addr, ok := strings.CutPrefix(strings.TrimSpace(remote), "signal:")
	if !ok {
		return nil, nil
	}
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return nil, nil
	}
	key, err := v2keys.IdentityKey(accountID, "signal", addr)
	if err != nil || (key.Kind != "signal_aci" && key.Kind != "e164") {
		return nil, nil
	}
	ident, err := v2Store.GetIdentityByCanonical(accountID, sqlite.IdentityKind(key.Kind), key.Canonical)
	if err != nil {
		if errors.Is(err, sqlite.ErrNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("query v2 identity: %w", signalV2LookupCause(err))
	}
	srcLink, err := v2Store.GetPersonIdentity(ident.IdentityID)
	if err != nil {
		if errors.Is(err, sqlite.ErrNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("query v2 person identity: %w", signalV2LookupCause(err))
	}
	if srcLink.Confidence < 1.0 || srcLink.Provenance != sqlite.IdentityProvenanceBridgeAlias {
		return nil, nil
	}
	links, err := v2Store.ListPersonIdentities(srcLink.PersonID)
	if err != nil {
		return nil, fmt.Errorf("list v2 person identities: %w", signalV2LookupCause(err))
	}
	var out []string
	for _, link := range links {
		if link.IdentityID == ident.IdentityID || link.Confidence < 1.0 || link.Provenance != sqlite.IdentityProvenanceBridgeAlias {
			continue
		}
		peerIdent, err := v2Store.GetIdentity(link.IdentityID)
		if err != nil {
			if errors.Is(err, sqlite.ErrNotFound) {
				continue
			}
			return nil, fmt.Errorf("get v2 peer identity: %w", signalV2LookupCause(err))
		}
		if peerIdent.AccountID != accountID {
			continue
		}
		if peerIdent.Kind != sqlite.IdentityKind("signal_aci") && peerIdent.Kind != sqlite.IdentityKind("e164") {
			continue
		}
		// Never conflate two distinct numbers or two distinct ACIs on the same person.
		if peerIdent.Kind == ident.Kind {
			continue
		}
		canonical := strings.TrimSpace(peerIdent.CanonicalValue)
		if canonical == "" {
			continue
		}
		if ident.Kind == sqlite.IdentityKind("signal_aci") {
			if liveNum := signalContactNumberForACI(sigContacts, ident.CanonicalValue); liveNum != "" && liveNum != canonical {
				continue
			}
			if signalNumberHasOtherACI(sigContacts, canonical, ident.CanonicalValue) {
				continue
			}
		} else if ident.Kind == sqlite.IdentityKind("e164") {
			if liveNum := signalContactNumberForACI(sigContacts, canonical); liveNum != "" && liveNum != strings.TrimSpace(ident.CanonicalValue) {
				continue
			}
			if signalNumberHasOtherACI(sigContacts, ident.CanonicalValue, canonical) {
				continue
			}
		}
		out = append(out, "signal:"+canonical)
	}
	if len(out) != 1 {
		return nil, nil
	}
	return out, nil
}
