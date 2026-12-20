package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const signalProvenanceChecksum = "19c6ee0602e6e1e72152282c8142557810a600886bc1b3690e58277ee1722781"

func signalProvenanceMigration(t *testing.T) int {
	t.Helper()
	for i, migration := range embeddedMigrations {
		if migration.name == "signal_provenance" {
			return i
		}
	}
	t.Fatal("embedded migrations have no signal_provenance")
	return -1
}

// TestSignalProvenanceMigrationAppliesToBlankAndExistingDatabase verifies
// migration 0015 adds messages.signal_author_aci, messages.signal_last_edit_at_ms,
// signal_message_edits, and their lookup indexes on blank and existing v14 stores.
func TestSignalProvenanceMigrationAppliesToBlankAndExistingDatabase(t *testing.T) {
	position := signalProvenanceMigration(t)
	if got := embeddedMigrations[position].checksumSHA256; got != signalProvenanceChecksum {
		t.Fatalf("signal_provenance checksum = %s, want pinned %s", got, signalProvenanceChecksum)
	}

	t.Run("blank", func(t *testing.T) {
		store := openRepositoryTestStore(t)
		assertSignalProvenanceSchemaAndPlans(t, store.db)
	})

	t.Run("existing v14 store with populated messages", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "store.sqlite3")
		database, err := sql.Open("sqlite", storeDSN(path))
		if err != nil {
			t.Fatalf("sql.Open(): %v", err)
		}
		if err := enableWAL(context.Background(), database); err != nil {
			_ = database.Close()
			t.Fatalf("enableWAL(): %v", err)
		}
		if err := runMigrations(context.Background(), database, embeddedMigrations[:position]); err != nil {
			_ = database.Close()
			t.Fatalf("runMigrations(before 0015): %v", err)
		}
		seedReadStoreInto(t, &Store{db: database}, 4245)
		ledgerBefore := readLedgerRows(t, database)
		if err := database.Close(); err != nil {
			t.Fatalf("close pre-migration database: %v", err)
		}

		store, err := Open(path)
		if err != nil {
			t.Fatalf("Open(): %v", err)
		}
		t.Cleanup(func() {
			if err := store.Close(); err != nil {
				t.Errorf("Close(): %v", err)
			}
		})
		ledgerAfter := readLedgerRows(t, store.db)
		if len(ledgerAfter) != len(embeddedMigrations) {
			t.Fatalf("migrated ledger rows = %d, want %d", len(ledgerAfter), len(embeddedMigrations))
		}
		if !slices.Equal(ledgerAfter[:position], ledgerBefore) {
			t.Fatalf("earlier ledger rows changed")
		}
		assertSignalProvenanceSchemaAndPlans(t, store.db)

		if _, err := store.db.Exec(`
			UPDATE messages SET signal_author_aci = 'UPPERCASE-ACI'
			WHERE message_id = (SELECT MIN(message_id) FROM messages)
		`); err == nil {
			t.Fatal("uppercase signal_author_aci succeeded, want CHECK failure")
		}
		if _, err := store.db.Exec(`
			UPDATE messages SET signal_last_edit_at_ms = 0
			WHERE message_id = (SELECT MIN(message_id) FROM messages)
		`); err == nil {
			t.Fatal("zero signal_last_edit_at_ms succeeded, want CHECK failure")
		}
	})

	t.Run("v14 upgrade protects edited row from stale edit replay and undated edit", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "upgrade-replay.sqlite3")
		database, err := sql.Open("sqlite", storeDSN(path))
		if err != nil {
			t.Fatalf("sql.Open(): %v", err)
		}
		if err := enableWAL(context.Background(), database); err != nil {
			_ = database.Close()
			t.Fatalf("enableWAL(): %v", err)
		}
		if err := runMigrations(context.Background(), database, embeddedMigrations[:position]); err != nil {
			_ = database.Close()
			t.Fatalf("runMigrations(before 0015): %v", err)
		}
		// Seed a v14 Signal edited incoming message (body from edit 300) AND an
		// active outgoing message (submitted at occurred_at_ms=90, wire send
		// timestamp in remote_message_id='100') plus an unrelated DM outgoing
		// edit sharing ts 100 and a displaced account's edit against a
		// senderless outgoing row to exercise strict destination, ownership,
		// and active-body recovery during migration 0015 backfill.
		for _, stmt := range []string{
			`INSERT INTO accounts (account_id, bridge_key, created_at_ms, updated_at_ms) VALUES ('sig', 'signal_cli', 1, 1)`,
			`INSERT INTO identities (identity_id, account_id, kind, canonical_value, raw_value, display_name, is_self, metadata_json, created_at_ms, updated_at_ms) VALUES ('id-self', 'sig', 'e164', '+15551230000', '+15551230000', 'Me', 1, '{}', 1, 1)`,
			`INSERT INTO identities (identity_id, account_id, kind, canonical_value, raw_value, display_name, is_self, metadata_json, created_at_ms, updated_at_ms) VALUES ('id-peer', 'sig', 'e164', '+15559997777', '+15559997777', 'Peer', 0, '{}', 1, 1)`,
			`INSERT INTO conversations (conversation_id, account_id, remote_conversation_id, kind, title, notification_mode, is_favorite, last_message_at_ms, metadata_json, created_at_ms, updated_at_ms) VALUES ('conv-dm', 'sig', 'signal:+15559997777', 'direct', 'Peer', 'all', 0, 300, '{}', 1, 1)`,
			`INSERT INTO messages (message_id, conversation_id, account_id, remote_message_id, sender_identity_id, direction, body, state, occurred_at_ms, created_at_ms, updated_at_ms) VALUES ('msg-1', 'conv-dm', 'sig', 'remote-1', 'id-peer', 'incoming', 'body from edit 300', 'edited', 100, 100, 300)`,
			`INSERT INTO messages (message_id, conversation_id, account_id, remote_message_id, sender_identity_id, direction, body, state, occurred_at_ms, created_at_ms, updated_at_ms) VALUES ('msg-out-1', 'conv-dm', 'sig', '100', NULL, 'outgoing', 'original outgoing body', 'active', 90, 90, 90)`,
			`INSERT INTO inbox (inbox_id, account_id, generation, dedupe_key, codec, codec_version, received_at_ms, payload, processed_at_ms) VALUES ('in-e200', 'sig', 1, 'env:+15559997777:200', 'signal.jsonrpc', 1, 200, CAST('{"account":"+15551230000","resolved_source":"+15559997777","line":{"envelope":{"sourceNumber":"+15559997777","timestamp":200,"editMessage":{"targetSentTimestamp":100,"dataMessage":{"timestamp":200,"message":"body from edit 200"}}}}}' AS BLOB), 200)`,
			`INSERT INTO inbox (inbox_id, account_id, generation, dedupe_key, codec, codec_version, received_at_ms, payload, processed_at_ms) VALUES ('in-e300', 'sig', 1, 'env:+15559997777:300', 'signal.jsonrpc', 1, 300, CAST('{"account":"+15551230000","resolved_source":"+15559997777","line":{"envelope":{"sourceNumber":"+15559997777","timestamp":300,"editMessage":{"targetSentTimestamp":100,"dataMessage":{"timestamp":300,"message":"body from edit 300"}}}}}' AS BLOB), 300)`,
			`INSERT INTO inbox (inbox_id, account_id, generation, dedupe_key, codec, codec_version, received_at_ms, payload, processed_at_ms) VALUES ('in-other-dm-out', 'sig', 1, 'env:+15551230000:450', 'signal.jsonrpc', 1, 450, CAST('{"account":"+15551230000","line":{"envelope":{"sourceNumber":"+15551230000","timestamp":450,"syncMessage":{"sentMessage":{"destinationNumber":"+15550009999","timestamp":450,"editMessage":{"targetSentTimestamp":100,"dataMessage":{"timestamp":450,"message":"other dm edit"}}}}}}}' AS BLOB), 450)`,
			`INSERT INTO inbox (inbox_id, account_id, generation, dedupe_key, codec, codec_version, received_at_ms, payload, processed_at_ms) VALUES ('in-displaced-out', 'sig', 1, 'env:+15550001111:460', 'signal.jsonrpc', 1, 460, CAST('{"account":"+15550001111","line":{"envelope":{"sourceNumber":"+15550001111","timestamp":460,"syncMessage":{"sentMessage":{"destinationNumber":"+15559997777","timestamp":460,"editMessage":{"targetSentTimestamp":100,"dataMessage":{"timestamp":460,"message":"displaced acct edit"}}}}}}}' AS BLOB), 460)`,
			`INSERT INTO inbox (inbox_id, account_id, generation, dedupe_key, codec, codec_version, received_at_ms, payload, processed_at_ms) VALUES ('in-self-dm-out', 'sig', 1, 'env:+15551230000:420', 'signal.jsonrpc', 1, 420, CAST('{"account":"+15551230000","line":{"envelope":{"sourceNumber":"+15551230000","timestamp":420,"syncMessage":{"sentMessage":{"destinationNumber":"+15559997777","timestamp":420,"editMessage":{"targetSentTimestamp":100,"dataMessage":{"timestamp":420,"message":"synced self edit 420"}}}}}}}' AS BLOB), 420)`,
			`INSERT INTO inbox (inbox_id, account_id, generation, dedupe_key, codec, codec_version, received_at_ms, payload, processed_at_ms) VALUES ('in-undated', 'sig', 1, 'env:+15559997777:undated', 'signal.jsonrpc', 1, 350, CAST('{}' AS BLOB), NULL)`,
		} {
			if _, err := database.Exec(stmt); err != nil {
				_ = database.Close()
				t.Fatalf("seed v14 row (%s): %v", stmt, err)
			}
		}
		if err := database.Close(); err != nil {
			t.Fatalf("close v14 db: %v", err)
		}

		store, err := Open(path)
		if err != nil {
			t.Fatalf("Open(upgrade v14->v15): %v", err)
		}
		defer store.Close()
		repo, err := NewMessageRepository(store, func() time.Time { return time.UnixMilli(400) })
		if err != nil {
			t.Fatalf("NewMessageRepository(): %v", err)
		}
		// Immediately after upgrade (before any new edit), migration 0015's
		// single-pass post-hook must already have recovered watermark 300 on
		// msg-1 and recovered synced self edit 420 (body+state+watermark) on
		// msg-out-1 (using remote_message_id='100', NOT occurred_at_ms=90),
		// while rejecting other-DM edit 450 and displaced-account edit 460.
		upgraded, err := repo.GetMessage(context.Background(), "msg-1")
		if err != nil || upgraded.SignalLastEditAtMS == nil || *upgraded.SignalLastEditAtMS != 300 {
			t.Fatalf("immediately post-upgrade message = (%+v, %v), want watermark=300", upgraded, err)
		}
		upgradedOut, err := repo.GetMessage(context.Background(), "msg-out-1")
		if err != nil || upgradedOut.Body != "synced self edit 420" || upgradedOut.State != MessageStateEdited || upgradedOut.SignalLastEditAtMS == nil || *upgradedOut.SignalLastEditAtMS != 420 {
			t.Fatalf("post-upgrade outgoing message = (%+v, %v), want body='synced self edit 420' state=edited watermark=420", upgradedOut, err)
		}
		found300, ok300, err := repo.FindSignalTargetByEditTimestamp(context.Background(), "sig", "conv-dm", "signal:+15559997777", MessageDirectionIncoming, "+15559997777", "", 300, false, nil)
		if err != nil || !ok300 || found300.MessageID != "msg-1" {
			t.Fatalf("FindSignalTargetByEditTimestamp(immediately post-upgrade 300) = (%+v, %v, %v), want msg-1", found300, ok300, err)
		}
		// Outgoing edit lookup must NEVER match an incoming row.
		if foundOut, okOut, err := repo.FindSignalTargetByEditTimestamp(context.Background(), "sig", "conv-dm", "signal:+15559997777", MessageDirectionOutgoing, "+15559997777", "", 300, true, []string{"+15559997777"}); err != nil || okOut {
			t.Fatalf("FindSignalTargetByEditTimestamp(outgoing filter on incoming row) = (%+v, %v, %v), want not found", foundOut, okOut, err)
		}
		// Replaying edit 200 after v14->v15 upgrade must refuse to overwrite body from edit 300.
		updated, err := repo.ApplySignalEditMutation(context.Background(), "sig", "conv-dm", "remote-1", MessageDirectionIncoming, "msg-1", "", "body from edit 200", "in-e200", 200)
		if err != nil || updated {
			t.Fatalf("ApplySignalEditMutation(replayed edit 200) = (%v, %v), want (false, nil)", updated, err)
		}
		got, err := repo.GetMessage(context.Background(), "msg-1")
		if err != nil || got.Body != "body from edit 300" || got.SignalLastEditAtMS == nil || *got.SignalLastEditAtMS != 300 {
			t.Fatalf("post-replay message = (%+v, %v), want body='body from edit 300' watermark=300", got, err)
		}
		// Undated edit (editAtMS=0) must also be rejected once watermark 300 is established.
		updatedUndated, err := repo.ApplySignalEditMutation(context.Background(), "sig", "conv-dm", "remote-1", MessageDirectionIncoming, "msg-1", "", "undated overwrite", "in-undated", 0)
		if err != nil || updatedUndated {
			t.Fatalf("ApplySignalEditMutation(undated edit) = (%v, %v), want (false, nil)", updatedUndated, err)
		}
		gotAfterUndated, err := repo.GetMessage(context.Background(), "msg-1")
		if err != nil || gotAfterUndated.Body != "body from edit 300" {
			t.Fatalf("post-undated message = (%+v, %v), want body='body from edit 300'", gotAfterUndated, err)
		}
		// ApplyOutboundEditWithTimestamp records newer edit 500, and for a
		// previously-absent stale timestamp 250 returns ErrEditConflict while
		// still recording 250 in signal_message_edits and keeping body/watermark 500.
		if err := repo.ApplyOutboundEditWithTimestamp(context.Background(), "sig", "conv-dm", "msg-out-1", "synced self edit 420", "outbound edit 500", 500); err != nil {
			t.Fatalf("ApplyOutboundEditWithTimestamp(500): %v", err)
		}
		if err := repo.ApplyOutboundEditWithTimestamp(context.Background(), "sig", "conv-dm", "msg-out-1", "outbound edit 500", "stale outbound edit 250", 250); !errors.Is(err, ErrEditConflict) {
			t.Fatalf("ApplyOutboundEditWithTimestamp(stale 250) = %v, want ErrEditConflict", err)
		}
		gotAfterStaleOut, err := repo.GetMessage(context.Background(), "msg-out-1")
		if err != nil || gotAfterStaleOut.Body != "outbound edit 500" || gotAfterStaleOut.SignalLastEditAtMS == nil || *gotAfterStaleOut.SignalLastEditAtMS != 500 {
			t.Fatalf("post-stale-outbound message = (%+v, %v), want body='outbound edit 500' watermark=500", gotAfterStaleOut, err)
		}
		var edit250Count, edit500Count int
		if err := store.db.QueryRow(`SELECT COUNT(*) FROM signal_message_edits WHERE message_id = 'msg-out-1' AND edit_at_ms = 250`).Scan(&edit250Count); err != nil || edit250Count != 1 {
			t.Fatalf("signal_message_edits count for stale accepted edit 250 = (%d, %v), want 1", edit250Count, err)
		}
		if err := store.db.QueryRow(`SELECT COUNT(*) FROM signal_message_edits WHERE message_id = 'msg-out-1' AND edit_at_ms = 500`).Scan(&edit500Count); err != nil || edit500Count != 1 {
			t.Fatalf("signal_message_edits count for outbound edit 500 = (%d, %v), want 1", edit500Count, err)
		}
		// Historical edited-to-edited upsert with older watermark 180 must not
		// regress edited body from watermark 500.
		oldWM := int64(180)
		if err := repo.ImportMessage(context.Background(), MessageProjection{
			Message: Message{
				MessageID:          "msg-out-1",
				ConversationID:     "conv-dm",
				AccountID:          "sig",
				RemoteMessageID:    "100",
				Direction:          MessageDirectionOutgoing,
				Body:               "stale imported edit 180",
				SignalLastEditAtMS: &oldWM,
				State:              MessageStateEdited,
				OccurredAtMS:       90,
			},
		}); err != nil {
			t.Fatalf("ImportMessage(stale edit 180): %v", err)
		}
		gotAfterImport, err := repo.GetMessage(context.Background(), "msg-out-1")
		if err != nil || gotAfterImport.Body != "outbound edit 500" || gotAfterImport.SignalLastEditAtMS == nil || *gotAfterImport.SignalLastEditAtMS != 500 {
			t.Fatalf("post-stale-import message = (%+v, %v), want body='outbound edit 500' watermark=500", gotAfterImport, err)
		}
	})
}

func assertSignalProvenanceSchemaAndPlans(t *testing.T, database *sql.DB) {
	t.Helper()
	assertPragmaInt(t, database, "user_version", len(embeddedMigrations))
	cols := map[string]bool{}
	rows, err := database.Query(`PRAGMA table_info(messages)`)
	if err != nil {
		t.Fatalf("PRAGMA table_info(messages): %v", err)
	}
	for rows.Next() {
		var cid int
		var name, colType string
		var notNull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dflt, &pk); err != nil {
			rows.Close()
			t.Fatalf("scan table_info: %v", err)
		}
		cols[name] = true
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		t.Fatalf("rows.Err(): %v", err)
	}
	rows.Close()
	for _, wantCol := range []string{"signal_author_aci", "signal_last_edit_at_ms"} {
		if !cols[wantCol] {
			t.Fatalf("messages table missing %s column", wantCol)
		}
	}

	readPlan := func(query string, args ...any) string {
		t.Helper()
		pRows, err := database.Query("EXPLAIN QUERY PLAN "+query, args...)
		if err != nil {
			t.Fatalf("EXPLAIN QUERY PLAN: %v", err)
		}
		defer pRows.Close()
		var details []string
		for pRows.Next() {
			var id, parent, notused int
			var detail string
			if err := pRows.Scan(&id, &parent, &notused, &detail); err != nil {
				t.Fatalf("scan plan: %v", err)
			}
			details = append(details, detail)
		}
		if err := pRows.Err(); err != nil {
			t.Fatalf("plan rows.Err(): %v", err)
		}
		return strings.Join(details, " | ")
	}

	aciPlan := readPlan(`
		SELECT message_id
		FROM messages
		WHERE account_id = ? AND conversation_id = ? AND signal_author_aci IS NOT NULL AND signal_author_aci = ? AND occurred_at_ms = ? AND direction = 'incoming'
		ORDER BY message_id ASC LIMIT 2
	`, "acc", "conv", "aaaaaaaa-1111-4444-8888-111111111111", int64(1700000000000))
	if !strings.Contains(aciPlan, "messages_signal_author_aci_idx") {
		t.Fatalf("signal_author_aci query plan = %q, want messages_signal_author_aci_idx", aciPlan)
	}

	editPlan := readPlan(`
		SELECT m.message_id
		FROM signal_message_edits AS e
		CROSS JOIN messages AS m ON m.message_id = e.message_id
		WHERE e.account_id = ? AND e.conversation_id = ? AND e.edit_at_ms = ?
		ORDER BY e.message_id ASC
	`, "acc", "conv", int64(1700000005000))
	if !strings.Contains(editPlan, "signal_message_edits_lookup_idx") || strings.Contains(editPlan, "TEMP B-TREE") {
		t.Fatalf("signal_message_edits query plan = %q, want signal_message_edits_lookup_idx without TEMP B-TREE", editPlan)
	}
}
