package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// SeedConversationRequest describes an atomic insert-if-absent (and optional
// roster-aware Google rebind) operation for ensuring a v2 conversation exists
// before returning a canonical conversation ID or submitting to the outbox.
type SeedConversationRequest struct {
	AccountID            string
	BridgeKey            string
	RemoteConversationID string
	Kind                 ConversationKind
	Title                string
	LocalDeviceID        string
	NowMS                int64
	RosterAwareRebind    bool
	Identities           []Identity
	MintConversationID   func(salt int) string
}

// EnsureSeededConversation atomically ensures the account, current local device
// (reusing any migrated local installation device), conversation, and seed
// participants exist within a single SQLite write transaction.
//
// Existing account, device, identity, and conversation metadata are never
// overwritten. When RosterAwareRebind is true and an existing row already holds
// RemoteConversationID with a contradicting non-empty peer roster, that row's
// participants are left untouched, its remote binding is atomically displaced,
// and the wire ID is either rebound to a roster-matching thread or assigned to
// a freshly minted conversation.
func (s *Store) EnsureSeededConversation(
	ctx context.Context,
	req SeedConversationRequest,
) (Conversation, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	accountID := strings.TrimSpace(req.AccountID)
	bridgeKey := strings.TrimSpace(req.BridgeKey)
	remoteID := strings.TrimSpace(req.RemoteConversationID)
	if accountID == "" {
		return Conversation{}, errors.New("ensure seeded conversation: account ID is empty")
	}
	if bridgeKey == "" {
		return Conversation{}, errors.New("ensure seeded conversation: bridge key is empty")
	}
	if remoteID == "" {
		return Conversation{}, errors.New("ensure seeded conversation: remote conversation ID is empty")
	}
	if req.Kind != ConversationKindDirect && req.Kind != ConversationKindGroup {
		return Conversation{}, fmt.Errorf("ensure seeded conversation: invalid kind %q", req.Kind)
	}
	if req.MintConversationID == nil {
		return Conversation{}, errors.New("ensure seeded conversation: MintConversationID is nil")
	}
	nowMS := req.NowMS
	if nowMS <= 0 {
		return Conversation{}, errors.New("ensure seeded conversation: NowMS must be positive")
	}
	localDeviceID := strings.TrimSpace(req.LocalDeviceID)
	if localDeviceID == "" {
		localDeviceID = "local-primary:" + accountID
	}

	// storeDSN configures writable transactions as BEGIN IMMEDIATE, serializing
	// lookup, ID reservation, rebind, and participant inserts atomically.
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Conversation{}, fmt.Errorf("ensure seeded conversation %q: begin: %w", remoteID, err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := ensureAccountIfAbsentTx(ctx, tx, accountID, bridgeKey, nowMS); err != nil {
		return Conversation{}, err
	}
	if err := ensureLocalDeviceIfAbsentTx(ctx, tx, accountID, localDeviceID, nowMS); err != nil {
		return Conversation{}, err
	}

	resolvedIdentities, seedPeerIDs, err := ensureSeedIdentitiesTx(ctx, tx, accountID, req.Identities, nowMS)
	if err != nil {
		return Conversation{}, err
	}

	existing, err := getConversationByRemoteTx(ctx, tx, accountID, remoteID)
	if err == nil {
		existingPeers, peersErr := listConversationPeerIdentitiesTx(ctx, tx, accountID, existing.ConversationID)
		if peersErr != nil {
			return Conversation{}, peersErr
		}

		if req.RosterAwareRebind && len(existingPeers) > 0 && len(seedPeerIDs) > 0 &&
			!seedRosterConsistent(existing.Kind, existingPeers, req.Kind, seedPeerIDs) {
			// Contradicting binding: never write new participants into the old
			// conversation. Atomically displace the stale holder and rebind or
			// mint a clean thread for the confirmed roster.
			if err := displaceConversationRemoteIDTx(ctx, tx, existing.ConversationID, remoteID, nowMS); err != nil {
				return Conversation{}, err
			}
			if matched, found, matchErr := findThreadByRosterTx(ctx, tx, accountID, req.Kind, seedPeerIDs); matchErr != nil {
				return Conversation{}, matchErr
			} else if found && matched.ConversationID != existing.ConversationID {
				if err := setConversationRemoteIDTx(ctx, tx, matched.ConversationID, remoteID, nowMS); err != nil {
					return Conversation{}, err
				}
				rebound, loadErr := getConversationTx(ctx, tx, matched.ConversationID)
				if loadErr != nil {
					return Conversation{}, loadErr
				}
				if err := tx.Commit(); err != nil {
					return Conversation{}, fmt.Errorf("ensure seeded conversation %q: commit: %w", remoteID, err)
				}
				return rebound, nil
			}
			created, createErr := createSeededConversationTx(ctx, tx, req, accountID, remoteID, resolvedIdentities, nowMS)
			if createErr != nil {
				return Conversation{}, createErr
			}
			if err := tx.Commit(); err != nil {
				return Conversation{}, fmt.Errorf("ensure seeded conversation %q: commit: %w", remoteID, err)
			}
			return created, nil
		}

		// Existing conversation matches (or roster is not yet populated). Never
		// overwrite conversation metadata; only link seed participants when the
		// row has no non-self peers yet (or link missing self rows) so an
		// already-populated peer roster is never widened.
		for _, identity := range resolvedIdentities {
			if len(existingPeers) > 0 && !identity.IsSelf {
				continue
			}
			if err := insertConversationParticipantIfAbsentTx(ctx, tx, accountID, existing.ConversationID, identity); err != nil {
				return Conversation{}, err
			}
		}
		if err := tx.Commit(); err != nil {
			return Conversation{}, fmt.Errorf("ensure seeded conversation %q: commit: %w", remoteID, err)
		}
		return existing, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return Conversation{}, err
	}

	// No conversation currently holds remoteID. For roster-aware Google threads,
	// rebind an existing displaced/prior thread for the same roster when present.
	if req.RosterAwareRebind && len(seedPeerIDs) > 0 {
		if matched, found, matchErr := findThreadByRosterTx(ctx, tx, accountID, req.Kind, seedPeerIDs); matchErr != nil {
			return Conversation{}, matchErr
		} else if found {
			if err := setConversationRemoteIDTx(ctx, tx, matched.ConversationID, remoteID, nowMS); err != nil {
				return Conversation{}, err
			}
			rebound, loadErr := getConversationTx(ctx, tx, matched.ConversationID)
			if loadErr != nil {
				return Conversation{}, loadErr
			}
			if err := tx.Commit(); err != nil {
				return Conversation{}, fmt.Errorf("ensure seeded conversation %q: commit: %w", remoteID, err)
			}
			return rebound, nil
		}
	}

	created, err := createSeededConversationTx(ctx, tx, req, accountID, remoteID, resolvedIdentities, nowMS)
	if err != nil {
		return Conversation{}, err
	}
	if err := tx.Commit(); err != nil {
		return Conversation{}, fmt.Errorf("ensure seeded conversation %q: commit: %w", remoteID, err)
	}
	return created, nil
}

func ensureAccountIfAbsentTx(
	ctx context.Context,
	tx *sql.Tx,
	accountID string,
	bridgeKey string,
	nowMS int64,
) error {
	_, err := tx.ExecContext(ctx, `
		INSERT INTO accounts (
			account_id,
			bridge_key,
			remote_account_id,
			display_name,
			mode,
			enabled,
			config_json,
			created_at_ms,
			updated_at_ms
		) VALUES (?, ?, NULL, ?, ?, 1, '{}', ?, ?)
		ON CONFLICT(account_id) DO NOTHING
	`, accountID, bridgeKey, accountID, AccountModeLive, nowMS, nowMS)
	if err != nil {
		return fmt.Errorf("ensure v2 account %q: %w", accountID, mapConstraintError(err))
	}
	return nil
}

func ensureLocalDeviceIfAbsentTx(
	ctx context.Context,
	tx *sql.Tx,
	accountID string,
	localDeviceID string,
	nowMS int64,
) error {
	var existingDeviceID string
	err := tx.QueryRowContext(ctx, `
		SELECT device_id
		FROM devices
		WHERE account_id = ? AND kind = ? AND is_current = 1
		LIMIT 1
	`, accountID, DeviceKindLocalInstallation).Scan(&existingDeviceID)
	if err == nil {
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("lookup current local device for account %q: %w", accountID, err)
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO devices (
			device_id,
			account_id,
			remote_device_id,
			kind,
			display_name,
			state,
			is_current,
			last_seen_at_ms,
			created_at_ms,
			updated_at_ms
		) VALUES (?, ?, NULL, ?, 'OpenMessage', ?, 1, NULL, ?, ?)
		ON CONFLICT(device_id) DO NOTHING
	`, localDeviceID, accountID, DeviceKindLocalInstallation, DeviceStateActive, nowMS, nowMS)
	if err != nil {
		return fmt.Errorf("ensure local device for account %q: %w", accountID, mapConstraintError(err))
	}
	return nil
}

func ensureSeedIdentitiesTx(
	ctx context.Context,
	tx *sql.Tx,
	accountID string,
	seeds []Identity,
	nowMS int64,
) ([]Identity, []string, error) {
	resolved := make([]Identity, 0, len(seeds))
	seenByID := make(map[string]struct{}, len(seeds))
	peerIDs := make([]string, 0, len(seeds))
	seenPeers := make(map[string]struct{}, len(seeds))

	for _, seed := range seeds {
		canonical := strings.TrimSpace(seed.CanonicalValue)
		if canonical == "" || seed.Kind == "" {
			continue
		}
		identity, err := scanIdentity(tx.QueryRowContext(
			ctx,
			"SELECT "+identityColumns+`
			 FROM identities
			 WHERE account_id = ? AND kind = ? AND canonical_value = ?`,
			accountID,
			seed.Kind,
			canonical,
		))
		if errors.Is(err, sql.ErrNoRows) {
			metadataJSON := seed.MetadataJSON
			if strings.TrimSpace(metadataJSON) == "" {
				metadataJSON = "{}"
			}
			_, insErr := tx.ExecContext(ctx, `
				INSERT INTO identities (
					identity_id,
					account_id,
					kind,
					canonical_value,
					raw_value,
					display_name,
					is_self,
					metadata_json,
					created_at_ms,
					updated_at_ms
				) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
				ON CONFLICT(account_id, kind, canonical_value) DO NOTHING
			`,
				seed.IdentityID,
				accountID,
				seed.Kind,
				canonical,
				seed.RawValue,
				strings.TrimSpace(seed.DisplayName),
				seed.IsSelf,
				metadataJSON,
				nowMS,
				nowMS,
			)
			if insErr != nil {
				return nil, nil, fmt.Errorf("ensure v2 identity %q: %w", canonical, mapConstraintError(insErr))
			}
			identity, err = scanIdentity(tx.QueryRowContext(
				ctx,
				"SELECT "+identityColumns+`
				 FROM identities
				 WHERE account_id = ? AND kind = ? AND canonical_value = ?`,
				accountID,
				seed.Kind,
				canonical,
			))
			if err != nil {
				return nil, nil, fmt.Errorf("load ensured v2 identity %q: %w", canonical, err)
			}
		} else if err != nil {
			return nil, nil, fmt.Errorf("lookup v2 identity %q: %w", canonical, err)
		}

		// Preserve caller's display name for participant link while using the
		// canonical stored identity ID and IsSelf flag.
		if _, dup := seenByID[identity.IdentityID]; !dup {
			seenByID[identity.IdentityID] = struct{}{}
			linkIdentity := identity
			if strings.TrimSpace(seed.DisplayName) != "" && strings.TrimSpace(linkIdentity.DisplayName) == "" {
				linkIdentity.DisplayName = strings.TrimSpace(seed.DisplayName)
			}
			resolved = append(resolved, linkIdentity)
		}
		if !identity.IsSelf {
			if _, dup := seenPeers[identity.IdentityID]; !dup {
				seenPeers[identity.IdentityID] = struct{}{}
				peerIDs = append(peerIDs, identity.IdentityID)
			}
		}
	}
	return resolved, peerIDs, nil
}

func getConversationTx(ctx context.Context, tx *sql.Tx, conversationID string) (Conversation, error) {
	conversation, err := scanConversation(tx.QueryRowContext(
		ctx,
		"SELECT "+conversationColumns+" FROM conversations WHERE conversation_id = ?",
		conversationID,
	))
	if errors.Is(err, sql.ErrNoRows) {
		return Conversation{}, notFound("conversation", conversationID)
	}
	if err != nil {
		return Conversation{}, fmt.Errorf("get conversation %q: %w", conversationID, err)
	}
	return conversation, nil
}

func getConversationByRemoteTx(
	ctx context.Context,
	tx *sql.Tx,
	accountID string,
	remoteID string,
) (Conversation, error) {
	conversation, err := scanConversation(tx.QueryRowContext(
		ctx,
		"SELECT "+conversationColumns+`
		 FROM conversations
		 WHERE account_id = ? AND remote_conversation_id = ?`,
		accountID,
		remoteID,
	))
	if errors.Is(err, sql.ErrNoRows) {
		return Conversation{}, fmt.Errorf(
			"conversation for account %q and remote ID %q: %w",
			accountID,
			remoteID,
			ErrNotFound,
		)
	}
	if err != nil {
		return Conversation{}, fmt.Errorf("lookup v2 conversation %q: %w", remoteID, err)
	}
	return conversation, nil
}

func listConversationPeerIdentitiesTx(
	ctx context.Context,
	tx *sql.Tx,
	accountID string,
	conversationID string,
) ([]Identity, error) {
	rows, err := tx.QueryContext(ctx, conversationPeerIdentitiesQuery, accountID, conversationID)
	if err != nil {
		return nil, fmt.Errorf("list peer identities for conversation %q: %w", conversationID, err)
	}
	identities, err := collectRows(rows, func(row rowScanner) (Identity, error) {
		var identity Identity
		err := row.Scan(
			&identity.IdentityID,
			&identity.AccountID,
			&identity.Kind,
			&identity.CanonicalValue,
			&identity.RawValue,
			&identity.DisplayName,
			&identity.IsSelf,
			&identity.MetadataJSON,
			&identity.CreatedAtMS,
			&identity.UpdatedAtMS,
		)
		return identity, err
	})
	if err != nil {
		return nil, fmt.Errorf("list peer identities for conversation %q: %w", conversationID, err)
	}
	return identities, nil
}

func seedRosterConsistent(
	existingKind ConversationKind,
	existingPeers []Identity,
	seedKind ConversationKind,
	seedPeerIDs []string,
) bool {
	if existingKind != seedKind {
		return false
	}
	stored := make(map[string]struct{}, len(existingPeers))
	for _, peer := range existingPeers {
		stored[peer.IdentityID] = struct{}{}
	}
	if existingKind == ConversationKindDirect {
		if len(seedPeerIDs) != len(existingPeers) {
			return false
		}
		for _, id := range seedPeerIDs {
			if _, ok := stored[id]; !ok {
				return false
			}
		}
		return true
	}
	for _, id := range seedPeerIDs {
		if _, ok := stored[id]; ok {
			return true
		}
	}
	return false
}

func findThreadByRosterTx(
	ctx context.Context,
	tx *sql.Tx,
	accountID string,
	kind ConversationKind,
	peerIDs []string,
) (Conversation, bool, error) {
	if len(peerIDs) == 0 {
		return Conversation{}, false, nil
	}
	if kind == ConversationKindDirect {
		if len(peerIDs) != 1 {
			return Conversation{}, false, nil
		}
		convo, err := scanConversation(tx.QueryRowContext(
			ctx,
			directConversationBySolePeerQuery,
			accountID, peerIDs[0], accountID, peerIDs[0],
		))
		if errors.Is(err, sql.ErrNoRows) {
			return Conversation{}, false, nil
		}
		if err != nil {
			return Conversation{}, false, fmt.Errorf("find direct conversation by sole peer: %w", err)
		}
		return convo, true, nil
	}

	want := make(map[string]struct{}, len(peerIDs))
	for _, id := range peerIDs {
		want[id] = struct{}{}
	}
	rows, err := tx.QueryContext(ctx, groupConversationsWithMemberQuery, accountID, peerIDs[0], accountID)
	if err != nil {
		return Conversation{}, false, fmt.Errorf("list group conversations by member: %w", err)
	}
	groups, err := collectRows(rows, scanConversation)
	if err != nil {
		return Conversation{}, false, fmt.Errorf("list group conversations by member: %w", err)
	}
	for _, group := range groups {
		peers, err := listConversationPeerIdentitiesTx(ctx, tx, accountID, group.ConversationID)
		if err != nil {
			return Conversation{}, false, err
		}
		if len(peers) != len(want) {
			continue
		}
		match := true
		for _, peer := range peers {
			if _, ok := want[peer.IdentityID]; !ok {
				match = false
				break
			}
		}
		if match {
			return group, true, nil
		}
	}
	return Conversation{}, false, nil
}

func displaceConversationRemoteIDTx(
	ctx context.Context,
	tx *sql.Tx,
	conversationID string,
	remoteID string,
	nowMS int64,
) error {
	_, err := tx.ExecContext(ctx, `
		UPDATE conversations
		SET remote_conversation_id = ?,
		    updated_at_ms = MAX(updated_at_ms, ?)
		WHERE conversation_id = ?
	`, displacedRemoteID(remoteID, conversationID), nowMS, conversationID)
	if err != nil {
		return fmt.Errorf("displace remote ID %q on conversation %q: %w", remoteID, conversationID, mapConstraintError(err))
	}
	return nil
}

func setConversationRemoteIDTx(
	ctx context.Context,
	tx *sql.Tx,
	conversationID string,
	remoteID string,
	nowMS int64,
) error {
	_, err := tx.ExecContext(ctx, `
		UPDATE conversations
		SET remote_conversation_id = ?,
		    updated_at_ms = MAX(updated_at_ms, ?)
		WHERE conversation_id = ?
	`, remoteID, nowMS, conversationID)
	if err != nil {
		return fmt.Errorf("rebind conversation %q to remote ID %q: %w", conversationID, remoteID, mapConstraintError(err))
	}
	return nil
}

func mintConversationIDTx(
	ctx context.Context,
	tx *sql.Tx,
	mint func(salt int) string,
) (string, error) {
	for salt := 0; ; salt++ {
		candidate := strings.TrimSpace(mint(salt))
		if candidate == "" {
			return "", errors.New("ensure seeded conversation: minted empty conversation ID")
		}
		var exists int
		err := tx.QueryRowContext(
			ctx,
			`SELECT 1 FROM conversations WHERE conversation_id = ?`,
			candidate,
		).Scan(&exists)
		if errors.Is(err, sql.ErrNoRows) {
			return candidate, nil
		}
		if err != nil {
			return "", fmt.Errorf("check v2 conversation id %q: %w", candidate, err)
		}
	}
}

func createSeededConversationTx(
	ctx context.Context,
	tx *sql.Tx,
	req SeedConversationRequest,
	accountID string,
	remoteID string,
	identities []Identity,
	nowMS int64,
) (Conversation, error) {
	conversationID, err := mintConversationIDTx(ctx, tx, req.MintConversationID)
	if err != nil {
		return Conversation{}, err
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO conversations (
			conversation_id,
			account_id,
			remote_conversation_id,
			kind,
			title,
			remote_revision,
			notification_mode,
			is_favorite,
			archived_at_ms,
			last_message_at_ms,
			metadata_json,
			created_at_ms,
			updated_at_ms
		) VALUES (?, ?, ?, ?, ?, NULL, ?, 0, NULL, 0, '{}', ?, ?)
	`,
		conversationID,
		accountID,
		remoteID,
		req.Kind,
		strings.TrimSpace(req.Title),
		NotificationModeAll,
		nowMS,
		nowMS,
	)
	if err != nil {
		return Conversation{}, fmt.Errorf("insert v2 conversation %q: %w", remoteID, mapConstraintError(err))
	}
	for _, identity := range identities {
		if err := insertConversationParticipantIfAbsentTx(ctx, tx, accountID, conversationID, identity); err != nil {
			return Conversation{}, err
		}
	}
	return getConversationTx(ctx, tx, conversationID)
}

func insertConversationParticipantIfAbsentTx(
	ctx context.Context,
	tx *sql.Tx,
	accountID string,
	conversationID string,
	identity Identity,
) error {
	_, err := tx.ExecContext(ctx, `
		INSERT INTO conversation_participants (
			account_id,
			conversation_id,
			identity_id,
			role,
			display_name,
			is_active,
			joined_at_ms,
			left_at_ms
		) VALUES (?, ?, ?, ?, ?, 1, NULL, NULL)
		ON CONFLICT (conversation_id, identity_id) DO NOTHING
	`,
		accountID,
		conversationID,
		identity.IdentityID,
		ParticipantRoleMember,
		strings.TrimSpace(identity.DisplayName),
	)
	if err != nil {
		if isSQLiteConstraint(err) {
			return invalidParticipantConstraintError(
				nil,
				err,
				"ensure participant identity %q",
				identity.IdentityID,
			)
		}
		return fmt.Errorf("ensure participant %q on conversation %q: %w", identity.IdentityID, conversationID, err)
	}
	return nil
}
