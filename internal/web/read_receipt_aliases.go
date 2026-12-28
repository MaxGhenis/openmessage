package web

import (
	"database/sql"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	watypes "go.mau.fi/whatsmeow/types"
	_ "modernc.org/sqlite"

	"github.com/maxghenis/openmessage/internal/storage/sqlite"
	"github.com/maxghenis/openmessage/internal/v2keys"
)

// readReceiptPeerLookup resolves currently verified same-account peer remote
// conversation IDs (WhatsApp LID <-> PN JID; Signal ACI <-> E.164) at read time
// without mutating stored read_receipt_overrides rows.
type readReceiptPeerLookup struct {
	v2                    *V2Options
	v2Primary             bool
	whatsappSessionDBPath string
	signalContacts        func() map[string]string
}

func newReadReceiptPeerLookup(
	v2 *V2Options,
	v2Primary bool,
	dataDir string,
	signalContacts func() map[string]string,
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
	}
}

// expand returns remoteConversationID followed by any currently verified
// same-account peer remote conversation IDs, deduplicated.
func (l *readReceiptPeerLookup) expand(platform, accountID, remoteConversationID string) []string {
	p := normalizeReadReceiptPlatform(platform)
	rid := strings.TrimSpace(remoteConversationID)
	if rid == "" {
		return nil
	}
	out := []string{rid}
	if l == nil {
		return out
	}
	seen := map[string]struct{}{rid: {}}
	var peers []string
	switch p {
	case "whatsapp":
		peers = l.lookupWhatsAppPeers(rid)
	case "signal":
		peers = l.lookupSignalPeers(accountID, rid)
	}
	for _, peer := range peers {
		peer = strings.TrimSpace(peer)
		if peer == "" {
			continue
		}
		if _, dup := seen[peer]; dup {
			continue
		}
		seen[peer] = struct{}{}
		out = append(out, peer)
	}
	return out
}

func (l *readReceiptPeerLookup) lookupWhatsAppPeers(convID string) []string {
	user, server, ok := parseWAConversationID(convID)
	if !ok || l.whatsappSessionDBPath == "" {
		return nil
	}
	if _, err := os.Stat(l.whatsappSessionDBPath); err != nil {
		return nil
	}
	absPath, err := filepath.Abs(l.whatsappSessionDBPath)
	if err != nil {
		return nil
	}
	normalized := filepath.ToSlash(absPath)
	if len(normalized) >= 3 && normalized[1] == ':' && normalized[2] == '/' {
		normalized = "/" + normalized
	}
	dsn := (&url.URL{
		Scheme:   "file",
		Path:     normalized,
		RawQuery: "mode=ro&_pragma=busy_timeout(1000)",
	}).String()
	conn, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil
	}
	conn.SetMaxOpenConns(1)
	defer func() { _ = conn.Close() }()

	switch server {
	case watypes.HiddenUserServer:
		var rawPN string
		if err := conn.QueryRow(`SELECT pn FROM whatsmeow_lid_map WHERE lid = ?`, user).Scan(&rawPN); err == nil {
			if pn := normalizeWAUserDigits(rawPN, watypes.DefaultUserServer); pn != "" {
				return []string{"whatsapp:" + pn + "@" + watypes.DefaultUserServer}
			}
		}
	case watypes.DefaultUserServer:
		rows, err := conn.Query(`SELECT lid FROM whatsmeow_lid_map WHERE pn = ?`, user)
		if err != nil {
			return nil
		}
		defer func() { _ = rows.Close() }()
		var peers []string
		for rows.Next() {
			var rawLID string
			if err := rows.Scan(&rawLID); err != nil {
				continue
			}
			if lid := normalizeWAUserDigits(rawLID, watypes.HiddenUserServer); lid != "" {
				peers = append(peers, "whatsapp:"+lid+"@"+watypes.HiddenUserServer)
			}
		}
		if err := rows.Err(); err != nil {
			return nil
		}
		return peers
	}
	return nil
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

func (l *readReceiptPeerLookup) lookupSignalPeers(accountID, convID string) []string {
	var sigContacts map[string]string
	if l.signalContacts != nil {
		sigContacts = l.signalContacts()
	}
	var out []string
	out = append(out, signalPeersFromContacts(convID, sigContacts)...)
	if l.v2Primary && l.v2 != nil && l.v2.V2Store != nil && strings.TrimSpace(accountID) != "" {
		out = append(out, signalPeersFromV2Store(l.v2.V2Store, accountID, convID, sigContacts)...)
	}
	return out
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

func signalPeersFromV2Store(v2Store *sqlite.Store, accountID, remote string, sigContacts map[string]string) []string {
	if v2Store == nil || strings.TrimSpace(accountID) == "" {
		return nil
	}
	addr, ok := strings.CutPrefix(strings.TrimSpace(remote), "signal:")
	if !ok {
		return nil
	}
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return nil
	}
	key, err := v2keys.IdentityKey(accountID, "signal", addr)
	if err != nil || (key.Kind != "signal_aci" && key.Kind != "e164") {
		return nil
	}
	ident, err := v2Store.GetIdentityByCanonical(accountID, sqlite.IdentityKind(key.Kind), key.Canonical)
	if err != nil {
		return nil
	}
	srcLink, err := v2Store.GetPersonIdentity(ident.IdentityID)
	if err != nil || srcLink.Confidence < 1.0 || srcLink.Provenance != sqlite.IdentityProvenanceBridgeAlias {
		return nil
	}
	links, err := v2Store.ListPersonIdentities(srcLink.PersonID)
	if err != nil {
		return nil
	}
	var out []string
	for _, link := range links {
		if link.IdentityID == ident.IdentityID || link.Confidence < 1.0 || link.Provenance != sqlite.IdentityProvenanceBridgeAlias {
			continue
		}
		peerIdent, err := v2Store.GetIdentity(link.IdentityID)
		if err != nil || peerIdent.AccountID != accountID {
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
		return nil
	}
	return out
}
