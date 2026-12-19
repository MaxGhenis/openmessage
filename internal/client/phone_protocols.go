package client

import (
	"encoding/json"
	"slices"
	"strings"
	"sync"

	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"

	"github.com/maxghenis/openmessage/internal/db"
)

// PhoneProtocols remembers whether Google Messages last reported each
// conversation as RCS or Text. It is kept in memory only: the app fetches the
// recent conversations again whenever it starts.
//
// Google's conversation IDs can come back for someone else after a phone
// change, so a report is found by the phone numbers it describes, never by its
// conversation ID. The zero value is ready to use.
type PhoneProtocols struct {
	mu       sync.Mutex
	rosters  map[string]string            // conversation ID -> roster
	byRoster map[string]map[string]string // roster -> conversation ID -> label
}

// Note records what Google says about a conversation now, replacing what it
// said about the same conversation ID before.
func (p *PhoneProtocols) Note(conv *gmproto.Conversation) {
	id := conv.GetConversationID()
	if p == nil || id == "" {
		return
	}
	people := make([]rosterPerson, 0, len(conv.GetParticipants()))
	for _, participant := range conv.GetParticipants() {
		number := participant.GetID().GetNumber()
		if number == "" {
			number = participant.GetFormattedNumber()
		}
		people = append(people, rosterPerson{Number: number, IsMe: participant.GetIsMe()})
	}
	roster := phoneRoster(conv.GetIsGroupChat(), people)
	if conv.GetStatus() == gmproto.ConversationStatus_DELETED {
		roster = ""
	}
	label := ""
	switch conv.GetType() {
	case gmproto.ConversationType_RCS:
		label = "RCS"
	case gmproto.ConversationType_SMS:
		label = "Text"
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	if p.rosters == nil {
		p.rosters = make(map[string]string)
		p.byRoster = make(map[string]map[string]string)
	}
	delete(p.byRoster[p.rosters[id]], id)
	p.rosters[id] = roster
	if roster == "" {
		return
	}
	if p.byRoster[roster] == nil {
		p.byRoster[roster] = make(map[string]string)
	}
	p.byRoster[roster][id] = label
}

// Reset forgets every report, for when a different phone may be paired next.
func (p *PhoneProtocols) Reset() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.rosters, p.byRoster = nil, nil
}

// Label returns "RCS" or "Text" for a stored Google conversation, or "" when
// Google hasn't reported on these people since the app started, or has two
// conversations with them that disagree.
func (p *PhoneProtocols) Label(conv *db.Conversation) string {
	if p == nil || conv == nil || conv.SourcePlatform != "sms" || conv.HasNonPhonePeer {
		return ""
	}
	var people []rosterPerson
	if json.Unmarshal([]byte(conv.Participants), &people) != nil {
		return ""
	}
	roster := phoneRoster(conv.IsGroup, people)

	p.mu.Lock()
	defer p.mu.Unlock()
	found := ""
	for _, label := range p.byRoster[roster] {
		if label == "" || (found != "" && label != found) {
			return ""
		}
		found = label
	}
	return found
}

type rosterPerson struct {
	Number string `json:"number"`
	IsMe   bool   `json:"is_me"`
}

// phoneRoster identifies the people in a conversation besides the user. It is
// "" unless each of them has a full international number and a private chat has
// exactly one. Google sometimes lists the user twice, once without the flag, so
// a number flagged once counts as the user's everywhere.
func phoneRoster(isGroup bool, people []rosterPerson) string {
	var mine, others []string
	for _, person := range people {
		number, ok := InternationalNumber(person.Number)
		switch {
		case person.IsMe && ok:
			mine = append(mine, number)
		case person.IsMe:
		case !ok:
			return ""
		default:
			others = append(others, number)
		}
	}
	others = slices.DeleteFunc(others, func(number string) bool { return slices.Contains(mine, number) })
	slices.Sort(others)
	others = slices.Compact(others)
	if len(others) == 0 || (!isGroup && len(others) != 1) {
		return ""
	}
	kind := "direct"
	if isGroup {
		kind = "group"
	}
	return kind + strings.Join(others, "")
}

// InternationalNumber returns a phone number as "+" and its digits. It accepts
// only numbers that start with "+" and have 7 to 15 digits: anything else needs
// a guess about the country.
func InternationalNumber(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if !strings.HasPrefix(trimmed, "+") {
		return "", false
	}
	var digits strings.Builder
	for _, r := range trimmed[1:] {
		switch {
		case r >= '0' && r <= '9':
			digits.WriteRune(r)
		case r == ' ' || r == '-' || r == '(' || r == ')' || r == '.':
		default:
			return "", false
		}
	}
	if digits.Len() < 7 || digits.Len() > 15 {
		return "", false
	}
	return "+" + digits.String(), true
}
