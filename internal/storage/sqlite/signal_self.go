package sqlite

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/maxghenis/openmessage/internal/v2keys"
)

// ReconcileActiveSignalSelf updates stored Signal self identities for accountID
// so only activeRaw (along with keepIdentityIDs and any unambiguous 1:1
// verified cross-kind e164 <-> signal_aci alias) carries is_self=1.
//
// In the same SQLite transaction it also migrates stored reaction reactor keys
// across account switches: demoted accounts' 'self' reactions move under their
// identity ID (reactor_is_self=0), and promoted active identities' reactions
// move under SelfReactorKey ('self', reactor_is_self=1) so subsequent sent
// reaction removals match the same (message_id, reactor_key) primary key.
func (s *Store) ReconcileActiveSignalSelf(accountID, activeRaw string, keepIdentityIDs ...string) error {
	if s == nil || s.db == nil {
		return nil
	}
	activeRaw = strings.TrimSpace(activeRaw)
	if activeRaw == "" {
		return nil
	}
	keepIDs := map[string]bool{}
	for _, id := range keepIdentityIDs {
		if trimmed := strings.TrimSpace(id); trimmed != "" {
			keepIDs[trimmed] = true
		}
	}

	ctx := context.Background()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("reconcile active signal self: begin tx: %w", err)
	}
	defer tx.Rollback()

	rows, err := tx.QueryContext(
		ctx,
		"SELECT "+identityColumns+" FROM identities WHERE account_id = ? ORDER BY identity_id",
		accountID,
	)
	if err != nil {
		return fmt.Errorf("reconcile active signal self: list identities: %w", err)
	}
	allIdentities, err := collectRows(rows, scanIdentity)
	if err != nil {
		return fmt.Errorf("reconcile active signal self: scan identities: %w", err)
	}

	keepCanon := map[string]bool{}
	if activeKey, activeKeyErr := v2keys.IdentityKey(accountID, "signal", activeRaw); activeKeyErr == nil {
		activeLower := strings.ToLower(activeKey.Canonical)
		keepCanon[activeLower] = true
		// Build a strict 1:1 cross-kind (e164 <-> signal_aci) verified alias
		// graph across all stored Signal identities so reconnecting an account
		// restores is_self=1 on its verified aliases even after both were
		// previously demoted, without ever conflating ambiguous links.
		edges := map[string]map[string]struct{}{}
		addEdge := func(a, b string) {
			aLower := strings.ToLower(strings.TrimSpace(a))
			bLower := strings.ToLower(strings.TrimSpace(b))
			if aLower == "" || bLower == "" || aLower == bLower {
				return
			}
			if edges[aLower] == nil {
				edges[aLower] = map[string]struct{}{}
			}
			edges[aLower][bLower] = struct{}{}
			if edges[bLower] == nil {
				edges[bLower] = map[string]struct{}{}
			}
			edges[bLower][aLower] = struct{}{}
		}
		for _, ident := range allIdentities {
			if ident.Kind != IdentityKind("e164") && ident.Kind != IdentityKind("signal_aci") {
				continue
			}
			var meta struct {
				SignalAliases []string `json:"signal_aliases"`
			}
			if json.Unmarshal([]byte(ident.MetadataJSON), &meta) != nil {
				continue
			}
			for _, alias := range meta.SignalAliases {
				aKey, aErr := v2keys.IdentityKey(accountID, "signal", alias)
				if aErr != nil {
					continue
				}
				crossKind := (ident.Kind == IdentityKind("e164") && aKey.Kind == "signal_aci") ||
					(ident.Kind == IdentityKind("signal_aci") && aKey.Kind == "e164")
				if crossKind {
					addEdge(ident.CanonicalValue, aKey.Canonical)
				}
			}
		}
		if len(edges[activeLower]) == 1 {
			for peer := range edges[activeLower] {
				if len(edges[peer]) == 1 {
					keepCanon[peer] = true
				}
			}
		}
	}

	nowMS := time.Now().UTC().UnixMilli()
	materialized := false
	// Materialize the connected Signal account's identity row if it does not
	// exist yet so subsequent self reactions have a concrete owner to demote
	// cleanly when switching away to another account later.
	if activeKey, activeKeyErr := v2keys.IdentityKey(accountID, "signal", activeRaw); activeKeyErr == nil {
		foundActive := false
		for _, ident := range allIdentities {
			if strings.EqualFold(strings.TrimSpace(ident.CanonicalValue), activeKey.Canonical) {
				foundActive = true
				break
			}
		}
		if !foundActive {
			materialized = true
			newIdent := Identity{
				IdentityID:     v2keys.DeriveID("identity", accountID, activeKey.Kind+"\x1f"+activeKey.Canonical),
				AccountID:      accountID,
				Kind:           IdentityKind(activeKey.Kind),
				CanonicalValue: activeKey.Canonical,
				RawValue:       activeRaw,
				DisplayName:    activeRaw,
				IsSelf:         true,
				MetadataJSON:   "{}",
				CreatedAtMS:    nowMS,
				UpdatedAtMS:    nowMS,
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO identities (
					identity_id, account_id, kind, canonical_value, raw_value,
					display_name, is_self, metadata_json, created_at_ms, updated_at_ms
				) VALUES (?, ?, ?, ?, ?, ?, 1, '{}', ?, ?)
				ON CONFLICT(account_id, kind, canonical_value) DO UPDATE SET
					is_self = 1,
					updated_at_ms = MAX(identities.updated_at_ms, identities.created_at_ms, excluded.updated_at_ms)`,
				newIdent.IdentityID, newIdent.AccountID, newIdent.Kind, newIdent.CanonicalValue,
				newIdent.RawValue, newIdent.DisplayName, newIdent.CreatedAtMS, newIdent.UpdatedAtMS,
			); err != nil {
				return fmt.Errorf("reconcile active signal self: materialize active identity %q: %w", activeKey.Canonical, err)
			}
			allIdentities = append(allIdentities, newIdent)
		}
	}

	var demoted []Identity
	var promoted []Identity
	var activeSelf []Identity
	for _, ident := range allIdentities {
		shouldBeSelf := keepIDs[ident.IdentityID] || keepCanon[strings.ToLower(strings.TrimSpace(ident.CanonicalValue))]
		if shouldBeSelf {
			activeSelf = append(activeSelf, ident)
		} else if ident.IsSelf {
			demoted = append(demoted, ident)
		}
		if ident.IsSelf == shouldBeSelf {
			continue
		}
		if shouldBeSelf {
			promoted = append(promoted, ident)
		}
		if _, err := tx.ExecContext(
			ctx,
			`UPDATE identities SET is_self = ?, updated_at_ms = MAX(updated_at_ms, created_at_ms, ?) WHERE identity_id = ?`,
			shouldBeSelf, nowMS, ident.IdentityID,
		); err != nil {
			return fmt.Errorf("reconcile active signal self: update identity %q: %w", ident.IdentityID, err)
		}
	}
	if len(demoted) == 0 && len(promoted) == 0 && !materialized {
		// Connected self identities are already reconciled; avoid scanning the
		// reactions table on unchanged routine calls.
		return nil
	}

	// Step 1: Demote previously active account's 'self' reactions under its
	// stable identity_id BEFORE promoting the newly active account's reactions
	// into 'self', so distinct accounts' reactions on the same message coexist.
	if len(demoted) > 0 {
		demoteLabel := func(ident Identity) string {
			if name := strings.TrimSpace(ident.DisplayName); name != "" {
				return name
			}
			return strings.TrimSpace(ident.CanonicalValue)
		}
		for _, ident := range demoted {
			label := demoteLabel(ident)
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO reactions (
					message_id, reactor_key, account_id, conversation_id,
					reactor_identity_id, reactor_is_self, reactor_label,
					emoji, state, occurred_at_ms, source_seq_ms, created_at_ms, updated_at_ms
				)
				SELECT
					message_id, ?, account_id, conversation_id,
					?, 0, ?,
					emoji, state, occurred_at_ms, source_seq_ms, created_at_ms, MAX(updated_at_ms, ?)
				FROM reactions
				WHERE account_id = ? AND reactor_key = ? AND reactor_identity_id = ?
				ON CONFLICT(message_id, reactor_key) DO UPDATE SET
					reactor_identity_id = excluded.reactor_identity_id,
					reactor_is_self = 0,
					reactor_label = excluded.reactor_label,
					emoji = CASE WHEN excluded.state = 'removed' THEN reactions.emoji ELSE excluded.emoji END,
					state = excluded.state,
					occurred_at_ms = excluded.occurred_at_ms,
					source_seq_ms = excluded.source_seq_ms,
					updated_at_ms = MAX(reactions.updated_at_ms, excluded.updated_at_ms)
				WHERE excluded.occurred_at_ms >= reactions.occurred_at_ms`,
				ident.IdentityID, ident.IdentityID, label, nowMS,
				accountID, SelfReactorKey, ident.IdentityID,
			); err != nil {
				return fmt.Errorf("reconcile active signal self: demote reactions for %q: %w", ident.IdentityID, err)
			}
			if _, err := tx.ExecContext(
				ctx,
				`DELETE FROM reactions WHERE account_id = ? AND reactor_key = ? AND reactor_identity_id = ?`,
				accountID, SelfReactorKey, ident.IdentityID,
			); err != nil {
				return fmt.Errorf("reconcile active signal self: delete demoted self reactions for %q: %w", ident.IdentityID, err)
			}
		}
		// Migrate any legacy 'self' reactions with NULL reactor_identity_id to
		// one deterministic owner from the demoted account (preferring e164).
		owner := demoted[0]
		for _, ident := range demoted {
			if ident.Kind == IdentityKind("e164") {
				owner = ident
				break
			}
		}
		ownerLabel := demoteLabel(owner)
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO reactions (
				message_id, reactor_key, account_id, conversation_id,
				reactor_identity_id, reactor_is_self, reactor_label,
				emoji, state, occurred_at_ms, source_seq_ms, created_at_ms, updated_at_ms
			)
			SELECT
				message_id, ?, account_id, conversation_id,
				?, 0, ?,
				emoji, state, occurred_at_ms, source_seq_ms, created_at_ms, MAX(updated_at_ms, ?)
			FROM reactions
			WHERE account_id = ? AND reactor_key = ? AND reactor_identity_id IS NULL
			ON CONFLICT(message_id, reactor_key) DO UPDATE SET
				reactor_identity_id = excluded.reactor_identity_id,
				reactor_is_self = 0,
				reactor_label = excluded.reactor_label,
				emoji = CASE WHEN excluded.state = 'removed' THEN reactions.emoji ELSE excluded.emoji END,
				state = excluded.state,
				occurred_at_ms = excluded.occurred_at_ms,
				source_seq_ms = excluded.source_seq_ms,
				updated_at_ms = MAX(reactions.updated_at_ms, excluded.updated_at_ms)
			WHERE excluded.occurred_at_ms >= reactions.occurred_at_ms`,
			owner.IdentityID, owner.IdentityID, ownerLabel, nowMS,
			accountID, SelfReactorKey,
		); err != nil {
			return fmt.Errorf("reconcile active signal self: demote untagged self reactions: %w", err)
		}
		if _, err := tx.ExecContext(
			ctx,
			`DELETE FROM reactions WHERE account_id = ? AND reactor_key = ? AND reactor_identity_id IS NULL`,
			accountID, SelfReactorKey,
		); err != nil {
			return fmt.Errorf("reconcile active signal self: delete untagged demoted self reactions: %w", err)
		}
	}

	// Step 2: Promote active self identities' reactions into SelfReactorKey
	// ('self') so subsequent sent-reaction removals hit the same primary key.
	for _, ident := range activeSelf {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO reactions (
				message_id, reactor_key, account_id, conversation_id,
				reactor_identity_id, reactor_is_self, reactor_label,
				emoji, state, occurred_at_ms, source_seq_ms, created_at_ms, updated_at_ms
			)
			SELECT
				message_id, ?, account_id, conversation_id,
				?, 1, ?,
				emoji, state, occurred_at_ms, source_seq_ms, created_at_ms, MAX(updated_at_ms, ?)
			FROM reactions
			WHERE account_id = ? AND reactor_key = ?
			ON CONFLICT(message_id, reactor_key) DO UPDATE SET
				reactor_identity_id = excluded.reactor_identity_id,
				reactor_is_self = 1,
				reactor_label = excluded.reactor_label,
				emoji = CASE WHEN excluded.state = 'removed' THEN reactions.emoji ELSE excluded.emoji END,
				state = excluded.state,
				occurred_at_ms = excluded.occurred_at_ms,
				source_seq_ms = excluded.source_seq_ms,
				updated_at_ms = MAX(reactions.updated_at_ms, excluded.updated_at_ms)
			WHERE excluded.occurred_at_ms >= reactions.occurred_at_ms`,
			SelfReactorKey, ident.IdentityID, SelfReactorLabel, nowMS,
			accountID, ident.IdentityID,
		); err != nil {
			return fmt.Errorf("reconcile active signal self: promote reactions for %q: %w", ident.IdentityID, err)
		}
		if _, err := tx.ExecContext(
			ctx,
			`DELETE FROM reactions WHERE account_id = ? AND reactor_key = ?`,
			accountID, ident.IdentityID,
		); err != nil {
			return fmt.Errorf("reconcile active signal self: delete promoted identity reactions for %q: %w", ident.IdentityID, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("reconcile active signal self: commit: %w", err)
	}
	return nil
}
