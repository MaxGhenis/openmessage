package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/maxghenis/openmessage/internal/app"
	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/readsource"
)

const personNumberLookupLimit = 100

// findPersonConversationsForName finds the serving store's conversations for a
// person name by combining:
//  1. Substring matches against Name and Participants (keeping group chats only
//     when includeGroups is true, matching existing behavior). The account
//     owner is a participant of every chat, so see participantsMatch.
//  2. Direct (non-group) conversations whose non-self participant matches a
//     number associated with name in the legacy store (address book, thread
//     participants, and sender names), never matching group chats or thread-ID
//     only hits. Displaced direct conversations are retained for reads because
//     they still hold that person's history (unlike send routes, which withhold
//     them via ConversationRouteProblem).
//
// Results are deduplicated by conversation ID and sorted newest first.
func findPersonConversationsForName(
	reads readsource.ReadSource,
	people *db.Store,
	name string,
	includeGroups bool,
) ([]*db.Conversation, error) {
	allConvs, err := reads.ListConversations(1000)
	if err != nil {
		return nil, fmt.Errorf("list conversations: %v", err)
	}

	nameLower := strings.ToLower(name)
	seen := make(map[string]*db.Conversation)
	for _, c := range allConvs {
		if c == nil {
			continue
		}
		if !includeGroups && c.IsGroup {
			continue
		}
		if strings.Contains(strings.ToLower(c.Name), nameLower) ||
			participantsMatch(c.Participants, nameLower) {
			seen[c.ConversationID] = c
		}
	}

	if people != nil {
		for _, number := range routeNumbersForName(people, name, personNumberLookupLimit) {
			wantNorm := normalizePersonIdentifier(number)
			if wantNorm == "" {
				continue
			}
			queries := []string{number}
			if wantNorm != strings.ToLower(strings.TrimSpace(number)) {
				queries = append(queries, wantNorm)
			}
			for _, q := range queries {
				numberConvos, searchErr := reads.SearchConversationsByMetadata(q, personNumberLookupLimit)
				if searchErr != nil {
					continue
				}
				for _, c := range numberConvos {
					if c == nil || c.IsGroup {
						continue
					}
					if _, exists := seen[c.ConversationID]; exists {
						continue
					}
					if !directConversationHasOtherParticipant(c, wantNorm) {
						continue
					}
					seen[c.ConversationID] = c
				}
			}
		}
	}

	results := make([]*db.Conversation, 0, len(seen))
	for _, c := range seen {
		results = append(results, c)
	}
	sort.Slice(results, func(i, j int) bool {
		if results[i].LastMessageTS != results[j].LastMessageTS {
			return results[i].LastMessageTS > results[j].LastMessageTS
		}
		return results[i].ConversationID < results[j].ConversationID
	})
	return results, nil
}

// participantsMatch reports whether nameLower is part of a participant's name or
// address. The account owner counts only in a chat that holds nobody else.
func participantsMatch(participantsJSON, nameLower string) bool {
	var participants []routeParticipant
	if err := json.Unmarshal([]byte(participantsJSON), &participants); err != nil {
		return strings.Contains(strings.ToLower(participantsJSON), nameLower)
	}
	owner, others := false, false
	for _, p := range participants {
		matches := false
		for _, value := range []string{p.Name, p.Number, p.Phone, p.Email, p.ID} {
			matches = matches || strings.Contains(strings.ToLower(value), nameLower)
		}
		if p.IsMe || p.IsMeCamel {
			owner = owner || matches
			continue
		}
		if matches {
			return true
		}
		others = true
	}
	return owner && !others
}

func directConversationHasOtherParticipant(conv *db.Conversation, wantNorm string) bool {
	if conv == nil || conv.IsGroup || wantNorm == "" || strings.TrimSpace(conv.Participants) == "" {
		return false
	}
	var participants []routeParticipant
	if err := json.Unmarshal([]byte(conv.Participants), &participants); err != nil {
		return false
	}
	for _, participant := range participants {
		if participant.IsMe || participant.IsMeCamel {
			continue
		}
		for _, raw := range []string{participant.Number, participant.Phone, participant.Email, participant.ID} {
			if normalizePersonIdentifier(raw) == wantNorm {
				return true
			}
		}
	}
	return false
}

func normalizePersonIdentifier(value string) string {
	trimmed := strings.TrimSpace(value)
	lower := strings.ToLower(trimmed)
	if strings.HasSuffix(lower, "@s.whatsapp.net") {
		trimmed = trimmed[:len(trimmed)-len("@s.whatsapp.net")]
	}
	return normalizeRouteIdentifier(trimmed)
}

func getPersonMessagesTool() mcp.Tool {
	return mcp.NewTool("get_person_messages",
		mcp.WithDescription("Get all messages with a person across all platforms (SMS, Google Chat, iMessage, WhatsApp). Searches by name or identifier."),
		mcp.WithString("name", mcp.Required(), mcp.Description("Person's name to search for (case-insensitive partial match)")),
		mcp.WithNumber("limit", mcp.Description("Maximum messages to return (default 50; capped at 500 on the v2 store)")),
		mcp.WithReadOnlyHintAnnotation(true),
		mcp.WithDestructiveHintAnnotation(false),
	)
}

func getPersonMessagesHandler(a *app.App, configured ...Options) server.ToolHandlerFunc {
	options := resolvedOptions(a, configured)
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args := req.GetArguments()
		name := strArg(args, "name")
		if name == "" {
			return errorResult("name is required"), nil
		}
		limit, capped := personReadLimit(intArg(args, "limit", 50), maxPersonMessagesLimit, options.V2Primary)

		var people *db.Store
		if a != nil {
			people = a.Store
		}

		// Find all conversations for this person (by name or legacy-known number)
		matchingConvs, err := findPersonConversationsForName(options.Reads, people, name, true)
		if err != nil {
			return errorResult(err.Error()), nil
		}

		if len(matchingConvs) == 0 {
			return textResult(fmt.Sprintf("No conversations found with '%s'.", name)), nil
		}

		// Build IDs and metadata map for display
		matchingConvIDs := make([]string, 0, len(matchingConvs))
		convMap := make(map[string]*struct{ name, platform string }, len(matchingConvs))
		for _, c := range matchingConvs {
			matchingConvIDs = append(matchingConvIDs, c.ConversationID)
			platform := c.SourcePlatform
			if platform == "" {
				platform = "sms"
			}
			convMap[c.ConversationID] = &struct{ name, platform string }{personConversationLabel(c), platform}
		}

		// Batch fetch all messages in one query
		msgs, err := options.Reads.GetMessagesByConversations(matchingConvIDs, limit)
		if err != nil {
			return errorResult(fmt.Sprintf("get messages: %v", err)), nil
		}

		// Group messages by conversation for display
		var sb strings.Builder
		sb.WriteString(messagePreamble)
		fmt.Fprintf(&sb, "Messages with '%s' across %d conversation(s):\n", name, len(matchingConvIDs))
		// Only when the read actually hit the cap: a complete result must not
		// tell the agent to re-query.
		if capped && len(msgs) >= limit {
			fmt.Fprintf(&sb, "(limit capped at %d on the v2 store — only the newest %d messages are shown)\n", maxPersonMessagesLimit, len(msgs))
		}
		sb.WriteString("\n")

		currentConv := ""
		totalMsgs := 0
		for _, m := range msgs {
			if m.ConversationID != currentConv {
				if currentConv != "" {
					sb.WriteString("\n")
				}
				currentConv = m.ConversationID
				if info, ok := convMap[currentConv]; ok {
					fmt.Fprintf(&sb, "--- %s [%s] (ID: %s) ---\n", info.name, info.platform, currentConv)
				}
			}

			sb.WriteString(formatMessageLine(m))
			sb.WriteByte('\n')
			totalMsgs++
		}

		fmt.Fprintf(&sb, "\nTotal: %d messages across %d conversation(s)\n", totalMsgs, len(matchingConvIDs))
		return textResult(sb.String()), nil
	}
}
