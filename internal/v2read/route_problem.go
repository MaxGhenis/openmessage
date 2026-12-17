package v2read

import (
	"strings"

	"github.com/maxghenis/openmessage/internal/storage/sqlite"
)

// legacyParticipantPrefix starts the identity value migration gives a legacy
// participant that had a name but no address. No platform thread lists such
// an identity, so it can't vouch for a thread's recipient.
const legacyParticipantPrefix = "legacy-participant:"

// ConversationRouteProblem says why a new message to the conversation could
// fail or reach the wrong person, or returns "" when nothing stands in the way.
//
// A displaced conversation lost its platform thread to another conversation,
// and the outbox refuses it. Before a Google send, the dispatcher compares the
// conversation's active peers with the people on the phone's thread, but it
// lets a conversation with no stored peer through (ingest.CheckSendTarget).
// A phone change re-numbers Google threads (issue #177), so a send to such a
// conversation can reach whoever holds its thread number now.
//
// The outbox trims the conversation ID it takes, so this trims it too.
func (s *Source) ConversationRouteProblem(conversationID string) (string, error) {
	conversation, err := s.store.GetConversation(strings.TrimSpace(conversationID))
	if err != nil {
		return "", err
	}
	if strings.HasPrefix(strings.TrimSpace(conversation.RemoteConversationID), sqlite.DisplacedRemoteIDPrefix) {
		return "its platform thread belongs to another conversation now", nil
	}
	account, err := s.store.GetAccount(conversation.AccountID)
	if err != nil {
		return "", err
	}
	if platformForBridgeKey(account.BridgeKey) != "sms" {
		return "", nil
	}
	peers, err := s.store.ListConversationPeerIdentities(conversation.AccountID, conversation.ConversationID)
	if err != nil {
		return "", err
	}
	for _, peer := range peers {
		value := strings.TrimSpace(peer.CanonicalValue)
		if peer.Kind != "" && value != "" && !strings.HasPrefix(value, legacyParticipantPrefix) {
			return "", nil
		}
	}
	return "no one is on record to check its Google thread against", nil
}
