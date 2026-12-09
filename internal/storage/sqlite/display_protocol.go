package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

const (
	displayProtocolMetaKey   = "display_protocol"
	displayProtocolTSMetaKey = "display_protocol_ts"
)

// NormalizeDisplayProtocol canonicalizes display protocol tokens while
// preserving unknown non-empty protocol strings.
func NormalizeDisplayProtocol(protocol string) string {
	trimmed := strings.TrimSpace(protocol)
	switch strings.ToUpper(trimmed) {
	case "":
		return ""
	case "RCS":
		return "RCS"
	case "TEXT", "SMS":
		return "Text"
	default:
		return trimmed
	}
}

// ParseConversationDisplayProtocol extracts the persisted display protocol and
// protocol timestamp (in milliseconds) from a v2 conversation's MetadataJSON.
func ParseConversationDisplayProtocol(metadataJSON string) (string, int64) {
	meta := decodeMetadataMap(metadataJSON)
	if len(meta) == 0 {
		return "", 0
	}
	rawProto, _ := meta[displayProtocolMetaKey].(string)
	protocol := NormalizeDisplayProtocol(rawProto)
	if protocol == "" {
		return "", 0
	}
	return protocol, parseMetadataInt64(meta[displayProtocolTSMetaKey])
}

// MergeConversationDisplayProtocolMetadata merges protocol and timestampMS into
// existingJSON monotonically and returns the updated JSON plus whether the
// stored metadata changed. Existing non-protocol metadata keys are preserved.
func MergeConversationDisplayProtocolMetadata(
	existingJSON string,
	protocol string,
	timestampMS int64,
	allowEqual bool,
) (string, bool) {
	nextProto := NormalizeDisplayProtocol(protocol)
	if nextProto == "" {
		return existingJSON, false
	}
	if timestampMS < 0 {
		timestampMS = 0
	}

	curProto, curTS := ParseConversationDisplayProtocol(existingJSON)
	shouldUpdate := false
	switch {
	case curProto == "":
		shouldUpdate = true
	case timestampMS > curTS:
		shouldUpdate = true
	case allowEqual && timestampMS == curTS && nextProto != curProto:
		shouldUpdate = true
	}
	if !shouldUpdate {
		return existingJSON, false
	}

	meta := decodeMetadataMap(existingJSON)
	if meta == nil {
		meta = make(map[string]any, 2)
	}
	meta[displayProtocolMetaKey] = nextProto
	meta[displayProtocolTSMetaKey] = timestampMS

	encoded, err := json.Marshal(meta)
	if err != nil {
		return existingJSON, false
	}
	return string(encoded), true
}

// UpdateConversationDisplayProtocol monotonically updates display protocol
// metadata on an existing v2 conversation without altering message recency.
func (s *Store) UpdateConversationDisplayProtocol(
	ctx context.Context,
	conversationID string,
	protocol string,
	timestampMS int64,
	allowEqual bool,
) (bool, error) {
	if s == nil {
		return false, nil
	}
	conversationID = strings.TrimSpace(conversationID)
	nextProto := NormalizeDisplayProtocol(protocol)
	if conversationID == "" || nextProto == "" {
		return false, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin display protocol update for %q: %w", conversationID, err)
	}
	defer func() { _ = tx.Rollback() }()

	changed, err := applyConversationDisplayProtocolTx(
		ctx,
		tx,
		conversationID,
		nextProto,
		timestampMS,
		allowEqual,
	)
	if err != nil || !changed {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit display protocol update for %q: %w", conversationID, err)
	}
	return true, nil
}

func applyConversationDisplayProtocolTx(
	ctx context.Context,
	tx *sql.Tx,
	conversationID string,
	protocol string,
	timestampMS int64,
	allowEqual bool,
) (bool, error) {
	conversation, err := getConversationTx(ctx, tx, conversationID)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}

	nextMeta, changed := MergeConversationDisplayProtocolMetadata(
		conversation.MetadataJSON,
		protocol,
		timestampMS,
		allowEqual,
	)
	if !changed {
		return false, nil
	}

	if _, err := tx.ExecContext(
		ctx,
		`UPDATE conversations SET metadata_json = ? WHERE conversation_id = ?`,
		nextMeta,
		conversationID,
	); err != nil {
		return false, fmt.Errorf("update display protocol metadata for %q: %w", conversationID, err)
	}
	return true, nil
}

// UpsertConversationMergingDisplayProtocol atomically upserts conversation inside
// a BEGIN IMMEDIATE transaction while monotonically merging display protocol
// metadata against the currently committed row's metadata_json. Non-protocol
// metadata keys supplied on conversation (such as WhatsApp subject provenance)
// overlay any stored non-protocol keys cleanly.
func (s *Store) UpsertConversationMergingDisplayProtocol(
	ctx context.Context,
	conversation Conversation,
	protocol string,
	timestampMS int64,
	allowEqual bool,
) error {
	return s.upsertConversationMergingDisplayProtocol(ctx, false, conversation, protocol, timestampMS, allowEqual)
}

// UpsertOwnedConversationMergingDisplayProtocol performs the same transactional
// metadata merge as UpsertConversationMergingDisplayProtocol while enforcing
// UpsertOwnedConversation's natural-key ownership guard inside the transaction.
func (s *Store) UpsertOwnedConversationMergingDisplayProtocol(
	ctx context.Context,
	conversation Conversation,
	protocol string,
	timestampMS int64,
	allowEqual bool,
) error {
	return s.upsertConversationMergingDisplayProtocol(ctx, true, conversation, protocol, timestampMS, allowEqual)
}

func (s *Store) upsertConversationMergingDisplayProtocol(
	ctx context.Context,
	owned bool,
	conversation Conversation,
	protocol string,
	timestampMS int64,
	allowEqual bool,
) error {
	if s == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin conversation upsert %q: %w", conversation.ConversationID, err)
	}
	defer func() { _ = tx.Rollback() }()

	existingMeta := "{}"
	existing, err := getConversationByRemoteTx(ctx, tx, conversation.AccountID, conversation.RemoteConversationID)
	if err == nil {
		if owned && existing.ConversationID != conversation.ConversationID {
			return fmt.Errorf(
				"upsert conversation %q: natural key (%q, %q): %w: %w",
				conversation.ConversationID,
				conversation.AccountID,
				conversation.RemoteConversationID,
				ErrConstraintViolation,
				ErrConversationIdentityConflict,
			)
		}
		if strings.TrimSpace(existing.MetadataJSON) != "" {
			existingMeta = existing.MetadataJSON
		}
	} else if !errors.Is(err, ErrNotFound) {
		return err
	}

	conversation.MetadataJSON = mergeMetadataForUpsert(
		existingMeta,
		conversation.MetadataJSON,
		protocol,
		timestampMS,
		allowEqual,
	)

	if owned {
		if err := upsertOwnedConversationOn(ctx, tx, conversation); err != nil {
			return err
		}
	} else {
		if _, err := execConversationUpsertOn(ctx, tx, upsertConversationSQL, conversation); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit conversation upsert %q: %w", conversation.ConversationID, err)
	}
	return nil
}

func mergeMetadataForUpsert(
	existingJSON string,
	incomingJSON string,
	protocol string,
	timestampMS int64,
	allowEqual bool,
) string {
	merged := decodeMetadataMap(existingJSON)
	if incoming := decodeMetadataMap(incomingJSON); len(incoming) > 0 {
		if merged == nil {
			merged = make(map[string]any, len(incoming))
		}
		for k, v := range incoming {
			if k == displayProtocolMetaKey || k == displayProtocolTSMetaKey {
				continue
			}
			merged[k] = v
		}
	}

	baseJSON := "{}"
	if len(merged) > 0 {
		if encoded, err := json.Marshal(merged); err == nil {
			baseJSON = string(encoded)
		}
	}
	if nextMeta, changed := MergeConversationDisplayProtocolMetadata(
		baseJSON,
		protocol,
		timestampMS,
		allowEqual,
	); changed {
		return nextMeta
	}
	return baseJSON
}

func decodeMetadataMap(raw string) map[string]any {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "{}" {
		return nil
	}
	dec := json.NewDecoder(strings.NewReader(trimmed))
	dec.UseNumber()
	var meta map[string]any
	if err := dec.Decode(&meta); err != nil {
		return nil
	}
	return meta
}

func parseMetadataInt64(raw any) int64 {
	switch v := raw.(type) {
	case json.Number:
		if i, err := v.Int64(); err == nil {
			if i < 0 {
				return 0
			}
			return i
		}
		if f, err := v.Float64(); err == nil && f > 0 {
			return int64(f)
		}
	case float64:
		if v > 0 {
			return int64(v)
		}
	case int64:
		if v > 0 {
			return v
		}
	case int:
		if v > 0 {
			return int64(v)
		}
	}
	return 0
}
