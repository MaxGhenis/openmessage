package tools

import (
	"errors"
	"fmt"
	"strings"

	"github.com/maxghenis/openmessage/internal/storage/sqlite"
	"github.com/maxghenis/openmessage/internal/v2read"
)

// conversationSendRefusal explains why a send to the conversation could reach
// the wrong person, or returns "". It applies the check resolve_contact_routes
// applies to its routes, so the send tools never take an ID that tool
// withholds. The dispatcher lets a Google conversation with no stored peer
// through (issue #464).
//
// Only v2 reads know these problems; legacy reads pass. An ID the reads can't
// find also passes, and the send path refuses it.
func conversationSendRefusal(reads any, conversationID string) string {
	problems, ok := reads.(routeProblemReader)
	if !ok {
		return ""
	}
	conversationID = strings.TrimSpace(conversationID)
	problem, err := problems.ConversationRouteProblem(conversationID)
	switch {
	case errors.Is(err, sqlite.ErrNotFound):
		return ""
	case err != nil:
		return fmt.Sprintf("Could not check conversation %s before sending: %v", conversationID, err)
	case problem != "":
		return fmt.Sprintf("Won't send to conversation %s: %s. resolve_contact_routes lists the person's other routes, and send_message sends to a phone number.", conversationID, problem)
	}
	return ""
}

// v2PrimaryReads returns the reads an in-process v2-primary send checks its
// conversation against, or nil when sends take legacy IDs.
func v2PrimaryReads(v2 *V2Dependencies) any {
	if v2 == nil || !v2.V2Primary || v2.V2Store == nil {
		return nil
	}
	return v2read.New(v2.V2Store)
}
