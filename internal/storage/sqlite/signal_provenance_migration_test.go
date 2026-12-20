package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/maxghenis/openmessage/internal/v2keys"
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
		// Seed a v14 Signal edited incoming message (stale body from edit 200
		// while edit 300 also exists in inbox), an overlapping send at ts=200
		// edited at ts=350 (authoritative send precedence), an active outgoing
		// photo message whose caption was removed in edit 420 -> "[Photo]", a
		// multi-self account whose senderless outgoing row must be skipped, and
		// other-DM / displaced-account edits.
		validCompHash := v2keys.SignalIncomingSourceID("signal:+15559997777", "+15551230000", 700)
		wrongCompHash := v2keys.SignalIncomingSourceID("signal:+15559997777", "+15550001111", 701)
		for _, stmt := range []string{
			`INSERT INTO accounts (account_id, bridge_key, created_at_ms, updated_at_ms) VALUES ('sig', 'signal_cli', 1, 1)`,
			`INSERT INTO accounts (account_id, bridge_key, created_at_ms, updated_at_ms) VALUES ('sig-multi', 'signal_cli', 1, 1)`,
			`INSERT INTO identities (identity_id, account_id, kind, canonical_value, raw_value, display_name, is_self, metadata_json, created_at_ms, updated_at_ms) VALUES ('id-self', 'sig', 'e164', '+15551230000', '+15551230000', 'Me', 1, '{}', 1, 1)`,
			`INSERT INTO identities (identity_id, account_id, kind, canonical_value, raw_value, display_name, is_self, metadata_json, created_at_ms, updated_at_ms) VALUES ('id-peer', 'sig', 'e164', '+15559997777', '+15559997777', 'Peer', 0, '{}', 1, 1)`,
			`INSERT INTO identities (identity_id, account_id, kind, canonical_value, raw_value, display_name, is_self, metadata_json, created_at_ms, updated_at_ms) VALUES ('id-multi-1', 'sig-multi', 'e164', '+15551110001', '+15551110001', 'Me1', 1, '{}', 1, 1)`,
			`INSERT INTO identities (identity_id, account_id, kind, canonical_value, raw_value, display_name, is_self, metadata_json, created_at_ms, updated_at_ms) VALUES ('id-multi-2', 'sig-multi', 'e164', '+15551110002', '+15551110002', 'Me2', 1, '{}', 1, 1)`,
			`INSERT INTO conversations (conversation_id, account_id, remote_conversation_id, kind, title, notification_mode, is_favorite, last_message_at_ms, metadata_json, created_at_ms, updated_at_ms) VALUES ('conv-dm', 'sig', 'signal:+15559997777', 'direct', 'Peer', 'all', 0, 300, '{}', 1, 1)`,
			`INSERT INTO conversations (conversation_id, account_id, remote_conversation_id, kind, title, notification_mode, is_favorite, last_message_at_ms, metadata_json, created_at_ms, updated_at_ms) VALUES ('conv-multi', 'sig-multi', 'signal:+15559997777', 'direct', 'Peer', 'all', 0, 300, '{}', 1, 1)`,
			`INSERT INTO messages (message_id, conversation_id, account_id, remote_message_id, sender_identity_id, direction, body, state, occurred_at_ms, created_at_ms, updated_at_ms) VALUES ('msg-1', 'conv-dm', 'sig', 'remote-1', 'id-peer', 'incoming', 'body from edit 200', 'edited', 100, 100, 300)`,
			`INSERT INTO messages (message_id, conversation_id, account_id, remote_message_id, sender_identity_id, direction, body, state, occurred_at_ms, created_at_ms, updated_at_ms) VALUES ('msg-overlap', 'conv-dm', 'sig', 'remote-200', 'id-peer', 'incoming', 'orig at 200', 'active', 200, 200, 200)`,
			`INSERT INTO messages (message_id, conversation_id, account_id, remote_message_id, sender_identity_id, direction, body, state, occurred_at_ms, created_at_ms, updated_at_ms) VALUES ('msg-desktop-unknown', 'conv-dm', 'sig', 'remote-600', 'id-peer', 'incoming', 'desktop edited body not in inbox', 'edited', 600, 600, 650)`,
			`INSERT INTO messages (message_id, conversation_id, account_id, remote_message_id, sender_identity_id, direction, body, reply_to_remote_id, state, occurred_at_ms, created_at_ms, updated_at_ms) VALUES ('msg-out-1', 'conv-dm', 'sig', '100', NULL, 'outgoing', 'original photo caption', 'remote-1', 'active', 90, 90, 90)`,
			fmt.Sprintf(`INSERT INTO messages (message_id, conversation_id, account_id, remote_message_id, sender_identity_id, direction, body, state, occurred_at_ms, created_at_ms, updated_at_ms) VALUES ('msg-out-comp-valid', 'conv-dm', 'sig', '700:%s', 'id-self', 'outgoing', 'valid composite orig', 'active', 690, 690, 690)`, validCompHash),
			fmt.Sprintf(`INSERT INTO messages (message_id, conversation_id, account_id, remote_message_id, sender_identity_id, direction, body, state, occurred_at_ms, created_at_ms, updated_at_ms) VALUES ('msg-out-comp-wrong', 'conv-dm', 'sig', '701:%s', 'id-self', 'outgoing', 'wrong owner composite orig', 'active', 691, 691, 691)`, wrongCompHash),
			`INSERT INTO messages (message_id, conversation_id, account_id, remote_message_id, sender_identity_id, direction, body, state, occurred_at_ms, created_at_ms, updated_at_ms) VALUES ('msg-out-comp-bad', 'conv-dm', 'sig', '702:not-a-sha1', 'id-self', 'outgoing', 'malformed composite orig', 'active', 692, 692, 692)`,
			`INSERT INTO messages (message_id, conversation_id, account_id, remote_message_id, sender_identity_id, direction, body, state, occurred_at_ms, created_at_ms, updated_at_ms) VALUES ('msg-out-multi', 'conv-multi', 'sig-multi', '100', NULL, 'outgoing', 'multi self orig', 'active', 90, 90, 90)`,
			`INSERT INTO inbox (inbox_id, account_id, generation, dedupe_key, codec, codec_version, received_at_ms, payload, processed_at_ms) VALUES ('in-e200', 'sig', 1, 'env:+15559997777:200', 'signal.jsonrpc', 1, 200, CAST('{"account":"+15551230000","resolved_source":"+15559997777","line":{"envelope":{"sourceNumber":"+15559997777","timestamp":200,"editMessage":{"targetSentTimestamp":100,"dataMessage":{"timestamp":200,"message":"body from edit 200"}}}}}' AS BLOB), 200)`,
			`INSERT INTO inbox (inbox_id, account_id, generation, dedupe_key, codec, codec_version, received_at_ms, payload, processed_at_ms) VALUES ('in-e300', 'sig', 1, 'env:+15559997777:300', 'signal.jsonrpc', 1, 300, CAST('{"account":"+15551230000","resolved_source":"+15559997777","line":{"envelope":{"sourceNumber":"+15559997777","timestamp":300,"editMessage":{"targetSentTimestamp":100,"dataMessage":{"timestamp":300,"message":"body from edit 300"}}}}}' AS BLOB), 300)`,
			`INSERT INTO inbox (inbox_id, account_id, generation, dedupe_key, codec, codec_version, received_at_ms, payload, processed_at_ms) VALUES ('in-overlap-350', 'sig', 1, 'env:+15559997777:350', 'signal.jsonrpc', 1, 350, CAST('{"account":"+15551230000","resolved_source":"+15559997777","line":{"envelope":{"sourceNumber":"+15559997777","timestamp":350,"editMessage":{"targetSentTimestamp":200,"dataMessage":{"timestamp":350,"message":"edit of 200 only"}}}}}' AS BLOB), 350)`,
			`INSERT INTO inbox (inbox_id, account_id, generation, dedupe_key, codec, codec_version, received_at_ms, payload, processed_at_ms) VALUES ('in-desktop-620', 'sig', 1, 'env:+15559997777:620', 'signal.jsonrpc', 1, 620, CAST('{"account":"+15551230000","resolved_source":"+15559997777","line":{"envelope":{"sourceNumber":"+15559997777","timestamp":620,"editMessage":{"targetSentTimestamp":600,"dataMessage":{"timestamp":620,"message":"older inbox edit 620"}}}}}' AS BLOB), 620)`,
			`INSERT INTO inbox (inbox_id, account_id, generation, dedupe_key, codec, codec_version, received_at_ms, payload, processed_at_ms) VALUES ('in-other-dm-out', 'sig', 1, 'env:+15551230000:450', 'signal.jsonrpc', 1, 450, CAST('{"account":"+15551230000","line":{"envelope":{"sourceNumber":"+15551230000","timestamp":450,"syncMessage":{"sentMessage":{"destinationNumber":"+15550009999","timestamp":450,"editMessage":{"targetSentTimestamp":100,"dataMessage":{"timestamp":450,"message":"other dm edit"}}}}}}}' AS BLOB), 450)`,
			`INSERT INTO inbox (inbox_id, account_id, generation, dedupe_key, codec, codec_version, received_at_ms, payload, processed_at_ms) VALUES ('in-displaced-out', 'sig', 1, 'env:+15550001111:460', 'signal.jsonrpc', 1, 460, CAST('{"account":"+15550001111","line":{"envelope":{"sourceNumber":"+15550001111","timestamp":460,"syncMessage":{"sentMessage":{"destinationNumber":"+15559997777","timestamp":460,"editMessage":{"targetSentTimestamp":100,"dataMessage":{"timestamp":460,"message":"displaced acct edit"}}}}}}}' AS BLOB), 460)`,
			`INSERT INTO inbox (inbox_id, account_id, generation, dedupe_key, codec, codec_version, received_at_ms, payload, processed_at_ms) VALUES ('in-self-dm-out', 'sig', 1, 'env:+15551230000:420', 'signal.jsonrpc', 1, 420, CAST('{"account":"+15551230000","line":{"envelope":{"sourceNumber":"+15551230000","timestamp":420,"syncMessage":{"sentMessage":{"destinationNumber":"+15559997777","timestamp":420,"editMessage":{"targetSentTimestamp":100,"dataMessage":{"timestamp":420,"message":"","attachments":[{"contentType":"image/jpeg"}]}}}}}}}' AS BLOB), 420)`,
			`INSERT INTO inbox (inbox_id, account_id, generation, dedupe_key, codec, codec_version, received_at_ms, payload, processed_at_ms) VALUES ('in-comp-valid', 'sig', 1, 'env:+15551230000:750', 'signal.jsonrpc', 1, 750, CAST('{"account":"+15551230000","line":{"envelope":{"sourceNumber":"+15551230000","timestamp":750,"syncMessage":{"sentMessage":{"destinationNumber":"+15559997777","timestamp":750,"editMessage":{"targetSentTimestamp":700,"dataMessage":{"timestamp":750,"message":""}}}}}}}' AS BLOB), 750)`,
			`INSERT INTO inbox (inbox_id, account_id, generation, dedupe_key, codec, codec_version, received_at_ms, payload, processed_at_ms) VALUES ('in-comp-wrong', 'sig', 1, 'env:+15551230000:751', 'signal.jsonrpc', 1, 751, CAST('{"account":"+15551230000","line":{"envelope":{"sourceNumber":"+15551230000","timestamp":751,"syncMessage":{"sentMessage":{"destinationNumber":"+15559997777","timestamp":751,"editMessage":{"targetSentTimestamp":701,"dataMessage":{"timestamp":751,"message":"must not apply wrong owner"}}}}}}}' AS BLOB), 751)`,
			`INSERT INTO inbox (inbox_id, account_id, generation, dedupe_key, codec, codec_version, received_at_ms, payload, processed_at_ms) VALUES ('in-comp-bad', 'sig', 1, 'env:+15551230000:752', 'signal.jsonrpc', 1, 752, CAST('{"account":"+15551230000","line":{"envelope":{"sourceNumber":"+15551230000","timestamp":752,"syncMessage":{"sentMessage":{"destinationNumber":"+15559997777","timestamp":752,"editMessage":{"targetSentTimestamp":702,"dataMessage":{"timestamp":752,"message":"must not apply malformed"}}}}}}}' AS BLOB), 752)`,
			`INSERT INTO inbox (inbox_id, account_id, generation, dedupe_key, codec, codec_version, received_at_ms, payload, processed_at_ms) VALUES ('in-multi-out', 'sig-multi', 1, 'env:+15551110001:420', 'signal.jsonrpc', 1, 420, CAST('{"account":"+15551110001","line":{"envelope":{"sourceNumber":"+15551110001","timestamp":420,"syncMessage":{"sentMessage":{"destinationNumber":"+15559997777","timestamp":420,"editMessage":{"targetSentTimestamp":100,"dataMessage":{"timestamp":420,"message":"ambiguous multi self edit"}}}}}}}' AS BLOB), 420)`,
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
		// Immediately after upgrade:
		// - msg-1 repairs stale inbox body ('body from edit 200' -> 'body from edit 300')
		//   and watermark 300, WITHOUT stealing msg-overlap's edit 350 (send-time precedence).
		// - msg-overlap acquires edit 350.
		// - msg-out-1 recovers empty-caption photo edit 420 as "[Photo]" + watermark 420.
		// - msg-out-multi stays untouched because sig-multi has 2 conflicting self accounts.
		upgraded, err := repo.GetMessage(context.Background(), "msg-1")
		if err != nil || upgraded.Body != "body from edit 300" || upgraded.SignalLastEditAtMS == nil || *upgraded.SignalLastEditAtMS != 300 {
			t.Fatalf("immediately post-upgrade msg-1 = (%+v, %v), want body='body from edit 300' watermark=300", upgraded, err)
		}
		upgradedOverlap, err := repo.GetMessage(context.Background(), "msg-overlap")
		if err != nil || upgradedOverlap.Body != "edit of 200 only" || upgradedOverlap.State != MessageStateEdited || upgradedOverlap.SignalLastEditAtMS == nil || *upgradedOverlap.SignalLastEditAtMS != 350 {
			t.Fatalf("post-upgrade msg-overlap = (%+v, %v), want body='edit of 200 only' watermark=350", upgradedOverlap, err)
		}
		upgradedOut, err := repo.GetMessage(context.Background(), "msg-out-1")
		if err != nil || upgradedOut.Body != "[Photo]" || upgradedOut.State != MessageStateEdited || upgradedOut.SignalLastEditAtMS == nil || *upgradedOut.SignalLastEditAtMS != 420 {
			t.Fatalf("post-upgrade outgoing message = (%+v, %v), want body='[Photo]' state=edited watermark=420", upgradedOut, err)
		}
		upgradedMulti, err := repo.GetMessage(context.Background(), "msg-out-multi")
		if err != nil || upgradedMulti.Body != "multi self orig" || upgradedMulti.State != MessageStateActive || upgradedMulti.SignalLastEditAtMS != nil {
			t.Fatalf("post-upgrade multi-self outgoing message = (%+v, %v), want untouched active", upgradedMulti, err)
		}
		// Valid owner-matched composite outgoing ID recovers unsupported-content
		// display body ("[Unsupported Signal message]") + watermark 750;
		// wrong-owner and malformed composite IDs stay untouched.
		gotCompValid, err := repo.GetMessage(context.Background(), "msg-out-comp-valid")
		if err != nil || gotCompValid.Body != "[Unsupported Signal message]" || gotCompValid.State != MessageStateEdited || gotCompValid.SignalLastEditAtMS == nil || *gotCompValid.SignalLastEditAtMS != 750 {
			t.Fatalf("post-upgrade valid composite = (%+v, %v), want '[Unsupported Signal message]' watermark=750", gotCompValid, err)
		}
		for _, untouchedID := range []string{"msg-out-comp-wrong", "msg-out-comp-bad"} {
			uMsg, uErr := repo.GetMessage(context.Background(), untouchedID)
			if uErr != nil || uMsg.State != MessageStateActive || uMsg.SignalLastEditAtMS != nil {
				t.Fatalf("post-upgrade %s = (%+v, %v), want untouched active", untouchedID, uMsg, uErr)
			}
		}
		// Unknown-order Desktop edited body keeps its edit timestamp in
		// signal_message_edits while leaving signal_last_edit_at_ms NULL so
		// equal-timestamp inbox replay at 620 cannot overwrite it.
		gotDesktopUnknown, err := repo.GetMessage(context.Background(), "msg-desktop-unknown")
		if err != nil || gotDesktopUnknown.Body != "desktop edited body not in inbox" || gotDesktopUnknown.SignalLastEditAtMS != nil {
			t.Fatalf("post-upgrade msg-desktop-unknown = (%+v, %v), want preserved body with NULL watermark", gotDesktopUnknown, err)
		}
		if updatedDesk, err := repo.ApplySignalEditMutation(context.Background(), "sig", "conv-dm", "remote-600", MessageDirectionIncoming, "msg-desktop-unknown", "id-peer", true, "", "older inbox edit 620", "in-desktop-620", 620); err != nil || updatedDesk {
			t.Fatalf("ApplySignalEditMutation(replay 620 on unknown-order Desktop edit) = (%v, %v), want (false, nil)", updatedDesk, err)
		}
		// Historical edited import with watermark 620 must also NOT overwrite
		// the unknown-order Desktop edited body (NULL watermark).
		deskWM := int64(620)
		if err := repo.ImportMessage(context.Background(), MessageProjection{
			Message: Message{
				MessageID:          "msg-desktop-unknown",
				ConversationID:     "conv-dm",
				AccountID:          "sig",
				RemoteMessageID:    "remote-600",
				Direction:          MessageDirectionIncoming,
				Body:               "stale imported edit 620 over desktop",
				SignalLastEditAtMS: &deskWM,
				State:              MessageStateEdited,
				OccurredAtMS:       600,
			},
		}); err != nil {
			t.Fatalf("ImportMessage(620 over unknown-order Desktop edit): %v", err)
		}
		if gotDeskAfterImport, err := repo.GetMessage(context.Background(), "msg-desktop-unknown"); err != nil || gotDeskAfterImport.Body != "desktop edited body not in inbox" || gotDeskAfterImport.SignalLastEditAtMS != nil {
			t.Fatalf("post-import unknown-order Desktop edit = (%+v, %v), want preserved body with NULL watermark", gotDeskAfterImport, err)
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
		updated, err := repo.ApplySignalEditMutation(context.Background(), "sig", "conv-dm", "remote-1", MessageDirectionIncoming, "msg-1", "id-peer", true, "", "body from edit 200", "in-e200", 200)
		if err != nil || updated {
			t.Fatalf("ApplySignalEditMutation(replayed edit 200) = (%v, %v), want (false, nil)", updated, err)
		}
		got, err := repo.GetMessage(context.Background(), "msg-1")
		if err != nil || got.Body != "body from edit 300" || got.SignalLastEditAtMS == nil || *got.SignalLastEditAtMS != 300 {
			t.Fatalf("post-replay message = (%+v, %v), want body='body from edit 300' watermark=300", got, err)
		}
		// Undated edit (editAtMS=0) must also be rejected once watermark 300 is established.
		updatedUndated, err := repo.ApplySignalEditMutation(context.Background(), "sig", "conv-dm", "remote-1", MessageDirectionIncoming, "msg-1", "id-peer", true, "", "undated overwrite", "in-undated", 0)
		if err != nil || updatedUndated {
			t.Fatalf("ApplySignalEditMutation(undated edit) = (%v, %v), want (false, nil)", updatedUndated, err)
		}
		gotAfterUndated, err := repo.GetMessage(context.Background(), "msg-1")
		if err != nil || gotAfterUndated.Body != "body from edit 300" {
			t.Fatalf("post-undated message = (%+v, %v), want body='body from edit 300'", gotAfterUndated, err)
		}
		// ApplyOutboundEditWithTimestamp records newer edit 500, and for BOTH a
		// stale timestamp (250) and a changed-body conflict (550 with wrong
		// expectedBody) returns ErrEditConflict while retaining both timestamps.
		if err := repo.ApplyOutboundEditWithTimestamp(context.Background(), "sig", "conv-dm", "msg-out-1", "[Photo]", "outbound edit 500", 500); err != nil {
			t.Fatalf("ApplyOutboundEditWithTimestamp(500): %v", err)
		}
		if err := repo.ApplyOutboundEditWithTimestamp(context.Background(), "sig", "conv-dm", "msg-out-1", "outbound edit 500", "stale outbound edit 250", 250); !errors.Is(err, ErrEditConflict) {
			t.Fatalf("ApplyOutboundEditWithTimestamp(stale 250) = %v, want ErrEditConflict", err)
		}
		if err := repo.ApplyOutboundEditWithTimestamp(context.Background(), "sig", "conv-dm", "msg-out-1", "wrong expected body", "changed-body edit 550", 550); !errors.Is(err, ErrEditConflict) {
			t.Fatalf("ApplyOutboundEditWithTimestamp(changed-body 550) = %v, want ErrEditConflict", err)
		}
		gotAfterStaleOut, err := repo.GetMessage(context.Background(), "msg-out-1")
		if err != nil || gotAfterStaleOut.Body != "outbound edit 500" || gotAfterStaleOut.SignalLastEditAtMS == nil || *gotAfterStaleOut.SignalLastEditAtMS != 500 {
			t.Fatalf("post-stale-outbound message = (%+v, %v), want body='outbound edit 500' watermark=500", gotAfterStaleOut, err)
		}
		for _, ts := range []int64{250, 500, 550} {
			var cnt int
			if err := store.db.QueryRow(`SELECT COUNT(*) FROM signal_message_edits WHERE message_id = 'msg-out-1' AND edit_at_ms = ?`, ts).Scan(&cnt); err != nil || cnt != 1 {
				t.Fatalf("signal_message_edits count for edit %d = (%d, %v), want 1", ts, cnt, err)
			}
		}
		// Historical edited-to-edited upsert with older watermark 180 and NULL
		// sender/reply must preserve newer body, sender_identity_id,
		// reply_to_remote_id, occurred_at_ms, and watermark.
		if _, err := store.db.Exec(`UPDATE messages SET sender_identity_id = 'id-self' WHERE message_id = 'msg-out-1'`); err != nil {
			t.Fatalf("set sender_identity_id on msg-out-1: %v", err)
		}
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
				OccurredAtMS:       50,
			},
		}); err != nil {
			t.Fatalf("ImportMessage(stale edit 180): %v", err)
		}
		gotAfterImport, err := repo.GetMessage(context.Background(), "msg-out-1")
		if err != nil || gotAfterImport.Body != "outbound edit 500" ||
			gotAfterImport.SenderIdentityID == nil || *gotAfterImport.SenderIdentityID != "id-self" ||
			gotAfterImport.ReplyToRemoteID == nil || *gotAfterImport.ReplyToRemoteID != "remote-1" ||
			gotAfterImport.OccurredAtMS != 90 ||
			gotAfterImport.SignalLastEditAtMS == nil || *gotAfterImport.SignalLastEditAtMS != 500 {
			t.Fatalf("post-stale-import message = (%+v, %v), want body/sender/reply/occurred/watermark preserved", gotAfterImport, err)
		}
		// Rejected stale incoming projection targeting an outgoing row must NOT
		// populate signal_author_aci or record signal_message_edits.
		staleInACI := "33333333-3333-3333-3333-333333333333"
		staleInWM := int64(400)
		if err := repo.ImportMessage(context.Background(), MessageProjection{
			Message: Message{
				MessageID:          "msg-out-1",
				ConversationID:     "conv-dm",
				AccountID:          "sig",
				RemoteMessageID:    "100",
				Direction:          MessageDirectionIncoming,
				Body:               "wrong direction stale edit",
				SignalAuthorACI:    &staleInACI,
				SignalLastEditAtMS: &staleInWM,
				State:              MessageStateEdited,
				OccurredAtMS:       90,
			},
			SignalEditTimesMS: []int64{401},
		}); err != nil {
			t.Fatalf("ImportMessage(stale wrong-direction): %v", err)
		}
		gotAfterWrongDir, err := repo.GetMessage(context.Background(), "msg-out-1")
		if err != nil || gotAfterWrongDir.SignalAuthorACI != nil || gotAfterWrongDir.Direction != MessageDirectionOutgoing {
			t.Fatalf("post-wrong-direction message = (%+v, %v), want outgoing with NULL signal_author_aci", gotAfterWrongDir, err)
		}
		var wrongDirEditCnt int
		if err := store.db.QueryRow(`SELECT COUNT(*) FROM signal_message_edits WHERE message_id = 'msg-out-1' AND edit_at_ms = 401`).Scan(&wrongDirEditCnt); err != nil || wrongDirEditCnt != 0 {
			t.Fatalf("wrong-direction edit timestamp recorded = (%d, %v), want 0", wrongDirEditCnt, err)
		}
		// Conflicting non-empty SignalAuthorACI upsert must fail with
		// ErrSignalAuthorConflict without altering body or ACI.
		aciA := "11111111-1111-1111-1111-111111111111"
		aciB := "22222222-2222-2222-2222-222222222222"
		if err := repo.ImportMessage(context.Background(), MessageProjection{
			Message: Message{
				MessageID:       "msg-aci-a",
				ConversationID:  "conv-dm",
				AccountID:       "sig",
				RemoteMessageID: "remote-aci-conflict",
				Direction:       MessageDirectionIncoming,
				Body:            "author A body",
				SignalAuthorACI: &aciA,
				State:           MessageStateActive,
				OccurredAtMS:    600,
			},
		}); err != nil {
			t.Fatalf("ImportMessage(aciA): %v", err)
		}
		if err := repo.ImportMessage(context.Background(), MessageProjection{
			Message: Message{
				MessageID:       "msg-aci-b",
				ConversationID:  "conv-dm",
				AccountID:       "sig",
				RemoteMessageID: "remote-aci-conflict",
				Direction:       MessageDirectionIncoming,
				Body:            "author B hijack body",
				SignalAuthorACI: &aciB,
				State:           MessageStateActive,
				OccurredAtMS:    600,
			},
		}); !errors.Is(err, ErrSignalAuthorConflict) {
			t.Fatalf("ImportMessage(conflicting aciB) = %v, want ErrSignalAuthorConflict", err)
		}
		gotACIA, err := repo.GetMessage(context.Background(), "msg-aci-a")
		if err != nil || gotACIA.Body != "author A body" || gotACIA.SignalAuthorACI == nil || *gotACIA.SignalAuthorACI != aciA {
			t.Fatalf("post-conflict aciA message = (%+v, %v), want untouched author A body & ACI", gotACIA, err)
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
