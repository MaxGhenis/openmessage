package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// ErrConversationBindingConflict reports that a remote conversation ID is
// already bound to an existing conversation whose roster cannot be reconciled
// safely with the caller's seed participants.
var ErrConversationBindingConflict = errors.New("conversation binding conflict")

// SeedConversationRequest describes an atomic insert-if-absent (and optional
// roster-verified Google rebind of displaced 1:1 direct rows) operation for
// ensuring a v2 conversation exists before returning a canonical conversation
// ID or submitting to the outbox.
type SeedConversationRequest struct {
	AccountID            string
	BridgeKey            string
	RemoteConversationID string
	Kind                 ConversationKind
	Title                string
	LocalDeviceID        string
	NowMS                int64
	RosterAwareRebind    bool
	RequireVerifiedPeers bool
	RosterIncomplete     bool
	// PeerWithoutAddress: the phone listed somebody it gave no address for.
	PeerWithoutAddress bool
	Identities         []Identity
	MintConversationID func(salt int) string
}

// EnsureSeededConversation atomically ensures the account, current local device
// (reusing any migrated local installation device), conversation, and seed
// participants exist within a single SQLite write transaction.
//
// Existing account, device, identity, and conversation metadata are never
// overwritten. When RosterAwareRebind is true:
//   - An existing active binding is never displaced here (live ingest owns
//     active binding transitions). A private chat with nobody stored takes the
//     one person a complete roster names, if canAddFirstPersonTx allows it. Any
//     other new non-self peer or roster contradiction returns
//     ErrConversationBindingConflict without mutating the stored row.
//   - When RemoteConversationID is unbound, only a previously displaced 1:1
//     direct row matching the exact sole peer may be rebound — active bindings
//     holding another wire ID and displaced group rows are never hijacked.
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
	if req.RequireVerifiedPeers && len(seedPeerIDs) == 0 {
		return Conversation{}, fmt.Errorf("ensure seeded conversation %q: no verified peer participants", remoteID)
	}

	existing, err := getConversationByRemoteTx(ctx, tx, accountID, remoteID)
	if err == nil {
		existingPeers, peersErr := listConversationPeerIdentitiesTx(ctx, tx, accountID, existing.ConversationID)
		if peersErr != nil {
			return Conversation{}, peersErr
		}

		if req.RosterAwareRebind {
			// Never attach new non-self peers onto an existing Google binding,
			// except the first person of a chat that holds nothing for anybody
			// else, and never displace an active binding out from under live
			// ingest. Reject contradictions or ambiguous empty-roster writes
			// cleanly so queued sends can never be steered onto a replacement
			// recipient.
			addPerson := false
			if len(existingPeers) == 0 && len(seedPeerIDs) == 1 {
				if addPerson, err = canAddFirstPersonTx(ctx, tx, req, existing, seedPeerIDs[0]); err != nil {
					return Conversation{}, err
				}
			}
			if len(existingPeers) == 0 {
				if len(seedPeerIDs) > 0 && !addPerson {
					return Conversation{}, fmt.Errorf(
						"%w: existing conversation %q for remote ID %q has no stored peer roster",
						ErrConversationBindingConflict,
						existing.ConversationID,
						remoteID,
					)
				}
			} else if len(seedPeerIDs) == 0 || !seedRosterConsistent(existing.Kind, existingPeers, req.Kind, seedPeerIDs) {
				return Conversation{}, fmt.Errorf(
					"%w: existing conversation %q for remote ID %q does not match requested roster",
					ErrConversationBindingConflict,
					existing.ConversationID,
					remoteID,
				)
			}
			for _, identity := range resolvedIdentities {
				if !identity.IsSelf && !addPerson {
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

		// Non-Google (address-keyed) existing conversation: never overwrite
		// metadata; only link seed participants if the peer roster is empty or
		// the identity is self.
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

	// No conversation currently holds remoteID. For roster-aware Google 1:1
	// direct threads with a complete single-peer roster, rebind ONLY a
	// previously displaced direct row matching that sole peer. Active bindings
	// holding a distinct live wire ID (e.g. separate SMS vs RCS threads) and
	// displaced group rows (whose snapshots can omit members) are never reused
	// here — live ingest owns group rebinding from full protobuf history.
	if req.RosterAwareRebind && req.Kind == ConversationKindDirect && !req.RosterIncomplete && len(seedPeerIDs) == 1 {
		if matched, found, matchErr := findDisplacedDirectThreadBySolePeerTx(ctx, tx, accountID, seedPeerIDs[0]); matchErr != nil {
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

// canAddFirstPersonTx reports whether a stored Google chat with nobody in it can
// take the one person the phone names for it. A new chat's first message can be
// Google's own line, which names no sender, so the chat is stored with nobody.
// The chat must be private on both sides and the phone's list complete, and
// nothing in the chat may be about anybody else: no other title, nobody who left,
// no message from another person, and no send that could still go out, by itself
// or by hand, without saying who it is for. A send that says so is checked
// against the chat's people before it goes out.
func canAddFirstPersonTx(
	ctx context.Context,
	tx *sql.Tx,
	req SeedConversationRequest,
	existing Conversation,
	personID string,
) (bool, error) {
	if existing.Kind != ConversationKindDirect || req.Kind != ConversationKindDirect ||
		req.RosterIncomplete || req.PeerWithoutAddress {
		return false, nil
	}
	if title := strings.TrimSpace(existing.Title); title != "" && title != strings.TrimSpace(req.Title) {
		return false, nil
	}
	var elsewhere bool
	if err := tx.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM messages
			WHERE conversation_id = ?
			  AND direction = 'incoming'
			  AND sender_identity_id IS NOT NULL
			  AND sender_identity_id <> ?
		) OR EXISTS (
			SELECT 1 FROM conversation_participants
			WHERE conversation_id = ?
			  AND is_active = 0
		)
	`, existing.ConversationID, personID, existing.ConversationID).Scan(&elsewhere); err != nil {
		return false, fmt.Errorf("check empty conversation %q: %w", existing.ConversationID, err)
	}
	if elsewhere {
		return false, nil
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT DISTINCT state, IFNULL(error_class, ''), IFNULL(error_code, '')
		FROM outbox
		WHERE conversation_id = ?
		  AND kind IN ('text', 'media', 'reaction')
		  AND state NOT IN ('confirmed', 'store_failed', 'canceled')
		  AND expected_target_json IS NULL
	`, existing.ConversationID)
	if err != nil {
		return false, fmt.Errorf("check sends of empty conversation %q: %w", existing.ConversationID, err)
	}
	defer rows.Close()
	for rows.Next() {
		var state OutboxState
		var class, code string
		if err := rows.Scan(&state, &class, &code); err != nil {
			return false, fmt.Errorf("check sends of empty conversation %q: %w", existing.ConversationID, err)
		}
		if state != OutboxRejected || !RefusedOverRecipients(class, code) {
			return false, nil
		}
	}
	if err := rows.Err(); err != nil {
		return false, fmt.Errorf("check sends of empty conversation %q: %w", existing.ConversationID, err)
	}
	return true, nil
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
	if existingKind != seedKind || len(seedPeerIDs) != len(existingPeers) {
		return false
	}
	stored := make(map[string]struct{}, len(existingPeers))
	for _, peer := range existingPeers {
		stored[peer.IdentityID] = struct{}{}
	}
	for _, id := range seedPeerIDs {
		if _, ok := stored[id]; !ok {
			return false
		}
	}
	return true
}

const displacedDirectConversationBySolePeerQuery = `
	SELECT ` + conversationColumns + `
	FROM conversations c
	WHERE c.account_id = ? AND c.kind = 'direct'
	  AND c.remote_conversation_id LIKE 'displaced:%'
	  AND c.conversation_id IN (
	      SELECT p.conversation_id FROM conversation_participants p
	      WHERE p.identity_id = ? AND p.account_id = ? AND p.is_active = 1
	  )
	  AND NOT EXISTS (
	      SELECT 1 FROM conversation_participants p2
	      JOIN identities i2
	        ON i2.account_id = p2.account_id AND i2.identity_id = p2.identity_id
	      WHERE p2.account_id = c.account_id AND p2.conversation_id = c.conversation_id
	        AND p2.is_active = 1 AND i2.is_self = 0 AND p2.identity_id <> ?
	  )
	ORDER BY c.last_message_at_ms DESC, c.conversation_id
	LIMIT 1
`

// findDisplacedDirectThreadBySolePeerTx matches ONLY a previously displaced
// 1:1 direct row with the exact sole peer so an active thread holding a
// distinct live wire ID (e.g. separate SMS vs RCS threads) or any displaced
// group row is never hijacked.
func findDisplacedDirectThreadBySolePeerTx(
	ctx context.Context,
	tx *sql.Tx,
	accountID string,
	peerID string,
) (Conversation, bool, error) {
	if peerID == "" {
		return Conversation{}, false, nil
	}
	convo, err := scanConversation(tx.QueryRowContext(
		ctx,
		displacedDirectConversationBySolePeerQuery,
		accountID, peerID, accountID, peerID,
	))
	if errors.Is(err, sql.ErrNoRows) {
		return Conversation{}, false, nil
	}
	if err != nil {
		return Conversation{}, false, fmt.Errorf("find displaced direct conversation by sole peer: %w", err)
	}
	return convo, true, nil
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
