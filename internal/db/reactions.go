package db

import (
	"database/sql"
	"encoding/json"
	"errors"
	"sort"
	"strings"
)

// StoredReaction represents a single emoji aggregate in messages.reactions JSON.
type StoredReaction struct {
	Emoji  string   `json:"emoji"`
	Count  int      `json:"count"`
	Actors []string `json:"actors,omitempty"`
}

// ParseStoredReactions decodes a stored messages.reactions JSON array.
func ParseStoredReactions(value string) ([]StoredReaction, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil, nil
	}
	var reactions []StoredReaction
	if err := json.Unmarshal([]byte(value), &reactions); err != nil {
		return nil, err
	}
	return reactions, nil
}

// UpdateStoredReactions applies an actor's reaction change (set emoji, or empty
// string to remove) to existingJSON, stripping any prior reaction from actorID
// or aliasActors so each actor holds at most one reaction per message.
func UpdateStoredReactions(existingJSON, actorID, emoji string, aliasActors ...string) (string, bool, error) {
	reactions, err := ParseStoredReactions(existingJSON)
	if err != nil {
		return "", false, err
	}

	actorID = strings.TrimSpace(actorID)
	emoji = strings.TrimSpace(emoji)
	removeActors := make(map[string]struct{}, 1+len(aliasActors))
	if actorID != "" {
		removeActors[actorID] = struct{}{}
	}
	for _, alias := range aliasActors {
		if trimmed := strings.TrimSpace(alias); trimmed != "" {
			removeActors[trimmed] = struct{}{}
		}
	}

	changed := false
	if len(removeActors) > 0 {
		for i := range reactions {
			isTargetEmoji := emoji != "" && strings.TrimSpace(reactions[i].Emoji) == emoji
			filtered := reactions[i].Actors[:0]
			removed := 0
			for _, existingActor := range reactions[i].Actors {
				trimmedActor := strings.TrimSpace(existingActor)
				if _, match := removeActors[trimmedActor]; match {
					// Keep actorID intact on its target emoji unless it is an alias being replaced.
					if isTargetEmoji && actorID != "" && trimmedActor == actorID {
						filtered = append(filtered, existingActor)
						continue
					}
					removed++
					continue
				}
				filtered = append(filtered, existingActor)
			}
			if removed > 0 {
				reactions[i].Actors = filtered
				reactions[i].Count = max(0, reactions[i].Count-removed)
				changed = true
			}
		}
	}

	if emoji != "" {
		found := false
		for i := range reactions {
			if strings.TrimSpace(reactions[i].Emoji) != emoji {
				continue
			}
			found = true
			if actorID == "" || !reactionHasActor(reactions[i].Actors, actorID) {
				if actorID != "" {
					reactions[i].Actors = append(reactions[i].Actors, actorID)
				}
				reactions[i].Emoji = emoji
				reactions[i].Count++
				changed = true
			}
			break
		}
		if !found {
			entry := StoredReaction{
				Emoji: emoji,
				Count: 1,
			}
			if actorID != "" {
				entry.Actors = []string{actorID}
			}
			reactions = append(reactions, entry)
			changed = true
		}
	}

	compacted := make([]StoredReaction, 0, len(reactions))
	for _, reaction := range reactions {
		reaction.Emoji = strings.TrimSpace(reaction.Emoji)
		if reaction.Emoji == "" || reaction.Count <= 0 {
			continue
		}
		compacted = append(compacted, reaction)
	}
	reactions = compacted

	sort.Slice(reactions, func(i, j int) bool {
		return reactions[i].Emoji < reactions[j].Emoji
	})

	if !changed {
		return existingJSON, false, nil
	}
	if len(reactions) == 0 {
		return "", true, nil
	}

	data, err := json.Marshal(reactions)
	if err != nil {
		return "", false, err
	}
	return string(data), true, nil
}

// GetMessageReactionState returns a message's conversation ID and monotonic
// reactions_version counter for compare-and-swap reaction updates.
func (s *Store) GetMessageReactionState(messageID string) (conversationID string, version int64, found bool, err error) {
	err = s.db.QueryRow(
		`SELECT conversation_id, reactions_version FROM messages WHERE message_id = ?`,
		messageID,
	).Scan(&conversationID, &version)
	if errors.Is(err, sql.ErrNoRows) {
		return "", 0, false, nil
	}
	if err != nil {
		return "", 0, false, err
	}
	return conversationID, version, true, nil
}

// ApplyMessageReaction atomically reads, updates, and writes messages.reactions
// inside a write transaction. Returns changed=false if the message does not
// exist or no reaction change was needed.
func (s *Store) ApplyMessageReaction(messageID, actorID, emoji string, aliasActors ...string) (bool, error) {
	changed, _, err := s.applyMessageReaction(messageID, actorID, emoji, nil, aliasActors...)
	return changed, err
}

// ApplyMessageReactionAtVersion atomically updates messages.reactions only when
// the message's reactions_version still equals expectedVersion.
func (s *Store) ApplyMessageReactionAtVersion(messageID string, expectedVersion int64, actorID, emoji string, aliasActors ...string) (bool, error) {
	changed, _, err := s.applyMessageReaction(messageID, actorID, emoji, &expectedVersion, aliasActors...)
	return changed, err
}

// ApplyMessageReactionAtVersionStatus behaves like ApplyMessageReactionAtVersion
// and also reports versionMatched=true when the message still existed at
// expectedVersion (so an idempotent no-op is distinguished from a CAS skip).
func (s *Store) ApplyMessageReactionAtVersionStatus(messageID string, expectedVersion int64, actorID, emoji string, aliasActors ...string) (changed bool, versionMatched bool, err error) {
	return s.applyMessageReaction(messageID, actorID, emoji, &expectedVersion, aliasActors...)
}

func (s *Store) applyMessageReaction(messageID, actorID, emoji string, expectedVersion *int64, aliasActors ...string) (bool, bool, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return false, false, err
	}
	defer tx.Rollback()

	var existing string
	var version int64
	if err := tx.QueryRow(`SELECT reactions, reactions_version FROM messages WHERE message_id = ?`, messageID).Scan(&existing, &version); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, false, nil
		}
		return false, false, err
	}
	if expectedVersion != nil && version != *expectedVersion {
		return false, false, nil
	}
	if s.afterReactionReadHook != nil {
		s.afterReactionReadHook()
	}

	next, changed, err := UpdateStoredReactions(existing, actorID, emoji, aliasActors...)
	if err != nil || !changed {
		return false, err == nil, err
	}

	if _, err := tx.Exec(`UPDATE messages SET reactions = ?, reactions_version = reactions_version + 1 WHERE message_id = ?`, next, messageID); err != nil {
		return false, false, err
	}
	if err := tx.Commit(); err != nil {
		return false, false, err
	}
	return true, true, nil
}

func reactionHasActor(actors []string, actorID string) bool {
	for _, actor := range actors {
		if strings.TrimSpace(actor) == actorID {
			return true
		}
	}
	return false
}
