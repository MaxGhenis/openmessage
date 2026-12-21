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

const signalProvenanceChecksum = "8eed43abc1fe6286d3e52b418c426c25375177bba62092164f11b1bb5244fb1d"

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
		found300, ok300, err := repo.FindSignalTargetByEditTimestamp(context.Background(), "sig", "conv-dm", "signal:+15559997777", MessageDirectionIncoming, "+15559997777", "", 300, false, false, nil)
		if err != nil || !ok300 || found300.MessageID != "msg-1" {
			t.Fatalf("FindSignalTargetByEditTimestamp(immediately post-upgrade 300) = (%+v, %v, %v), want msg-1", found300, ok300, err)
		}
		// Outgoing edit lookup must NEVER match an incoming row.
		if foundOut, okOut, err := repo.FindSignalTargetByEditTimestamp(context.Background(), "sig", "conv-dm", "signal:+15559997777", MessageDirectionOutgoing, "+15559997777", "", 300, true, true, []string{"+15559997777"}); err != nil || okOut {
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

func TestSignalOutboxConfirmationPreservesDisplacedAccountNumericRow(t *testing.T) {
	ctx := context.Background()
	now := time.UnixMilli(1_700_000_200_000).UTC()
	store, err := Open(filepath.Join(t.TempDir(), "outbox-collision.db"))
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	defer store.Close()

	const (
		accID      = "acct-signal-collision"
		convID     = "conv-signal-collision"
		remoteConv = "signal:+15559990001"
		oldSelfID  = "ident-old-account"
		newSelfID  = "ident-new-account"
		oldPhone   = "+15551110001"
		newPhone   = "+15552220002"
		sharedTS   = "1700000201000"
	)
	mustExec(t, store.db, `INSERT INTO accounts (account_id, bridge_key, created_at_ms, updated_at_ms) VALUES (?, 'signal_cli', 1, 1)`, accID)
	mustExec(t, store.db, `
		INSERT INTO identities (identity_id, account_id, kind, canonical_value, raw_value, display_name, is_self, metadata_json, created_at_ms, updated_at_ms)
		VALUES
			(?, ?, 'e164', ?, ?, 'Old Self', 0, '{}', 1, 1),
			(?, ?, 'e164', ?, ?, 'New Self', 1, '{}', 1, 1)
	`, oldSelfID, accID, oldPhone, oldPhone, newSelfID, accID, newPhone, newPhone)
	mustExec(t, store.db, `
		INSERT INTO conversations (conversation_id, account_id, remote_conversation_id, kind, title, created_at_ms, updated_at_ms)
		VALUES (?, ?, ?, 'direct', 'Peer', 1, 1)
	`, convID, accID, remoteConv)
	// Displaced previous account already owns numeric remote_message_id sharedTS.
	mustExec(t, store.db, `
		INSERT INTO messages (message_id, conversation_id, account_id, remote_message_id, sender_identity_id, direction, body, state, occurred_at_ms, created_at_ms, updated_at_ms)
		VALUES ('msg-displaced-old', ?, ?, ?, ?, 'outgoing', 'displaced account body', 'edited', 1700000201000, 1, 1)
	`, convID, accID, sharedTS, oldSelfID)

	outboxRepo, err := NewOutboxRepository(store, func() time.Time { return now })
	if err != nil {
		t.Fatalf("NewOutboxRepository(): %v", err)
	}
	// Enqueue a senderless local outgoing send (testing the worst-case guard
	// even when SenderIdentityID is nil) and confirm it with sharedTS.
	item, _, err := outboxRepo.EnqueueOutgoingMessage(ctx, NewOutboxItem{
		OutboxID:           "ob-new-send",
		AccountID:          accID,
		ConversationID:     convID,
		Kind:               OutboxKindText,
		IdempotencyKey:     "idem-new-send",
		PayloadHash:        strings.Repeat("a", 64),
		Operation:          "send_text",
		LocalMessageID:     "msg-local-new",
		TransportRequestID: "req-new-send",
		ScheduledFor:       now,
	}, Message{
		MessageID:       "msg-local-new",
		ConversationID:  convID,
		AccountID:       accID,
		RemoteMessageID: "req-new-send",
		Direction:       MessageDirectionOutgoing,
		Body:            "active account body",
		State:           MessageStateActive,
		OccurredAtMS:    now.UnixMilli(),
	})
	if err != nil {
		t.Fatalf("EnqueueOutgoingMessage(): %v", err)
	}
	leased, err := outboxRepo.LeaseDue(ctx, LeaseRequest{Owner: "test", Now: now, Duration: time.Minute, Limit: 1})
	if err != nil || len(leased) != 1 || leased[0].OutboxID != item.OutboxID {
		t.Fatalf("LeaseDue() = (%+v, %v)", leased, err)
	}
	leaseToken := mustLeaseToken(t, leased[0].OutboxItem)
	if err := outboxRepo.MarkTransportCalled(ctx, Attempt{OutboxID: item.OutboxID, LeaseToken: leaseToken}); err != nil {
		t.Fatalf("MarkTransportCalled(): %v", err)
	}
	if err := outboxRepo.Confirm(ctx, Confirmation{
		OutboxID:       item.OutboxID,
		LeaseToken:     leaseToken,
		ResultRemoteID: sharedTS,
	}); err != nil {
		t.Fatalf("Confirm(): %v", err)
	}

	msgsRepo, err := NewMessageRepository(store, func() time.Time { return now })
	if err != nil {
		t.Fatalf("NewMessageRepository(): %v", err)
	}
	oldRow, err := msgsRepo.GetMessage(ctx, "msg-displaced-old")
	if err != nil {
		t.Fatalf("displaced row disappeared: %v", err)
	}
	if oldRow.RemoteMessageID != sharedTS || oldRow.Body != "displaced account body" {
		t.Fatalf("displaced row mutated: %+v", oldRow)
	}
	wantFallback := sharedTS + ":" + v2keys.SignalIncomingSourceID(remoteConv, newPhone, 1700000201000)
	newRow, err := msgsRepo.GetMessage(ctx, "msg-local-new")
	if err != nil {
		t.Fatalf("GetMessage(new): %v", err)
	}
	if newRow.RemoteMessageID != wantFallback || newRow.Body != "active account body" {
		t.Fatalf("new row = %+v, want RemoteMessageID=%q Body=%q", newRow, wantFallback, "active account body")
	}

	// P2-8: When the displaced account owns sharedTS2 AND an active-account
	// echo ALREADY exists under the active account's ACI-derived composite ID,
	// confirmation using the phone-seeded local send must reuse and merge that
	// ACI-derived composite instead of creating a second phone-derived copy.
	const (
		newSelfACIID = "ident-new-account-aci"
		newACI       = "aaaaaaaa-2222-4444-8888-222222222222"
		sharedTS2    = "1700000202000"
	)
	mustExec(t, store.db, `
		INSERT INTO identities (identity_id, account_id, kind, canonical_value, raw_value, display_name, is_self, metadata_json, created_at_ms, updated_at_ms)
		VALUES (?, ?, 'signal_aci', ?, ?, 'New Self ACI', 1, ?, 1, 1)
	`, newSelfACIID, accID, newACI, newACI, fmt.Sprintf(`{"signal_aliases":[%q]}`, newPhone))
	mustExec(t, store.db, `
		INSERT INTO messages (message_id, conversation_id, account_id, remote_message_id, sender_identity_id, direction, body, state, occurred_at_ms, created_at_ms, updated_at_ms)
		VALUES ('msg-displaced-old-2', ?, ?, ?, ?, 'outgoing', 'displaced 2', 'active', 1700000202000, 1, 1)
	`, convID, accID, sharedTS2, oldSelfID)
	aciCompositeID := sharedTS2 + ":" + v2keys.SignalIncomingSourceID(remoteConv, newACI, 1700000202000)
	mustExec(t, store.db, `
		INSERT INTO messages (message_id, conversation_id, account_id, remote_message_id, sender_identity_id, direction, body, state, occurred_at_ms, created_at_ms, updated_at_ms)
		VALUES ('msg-echo-aci-comp', ?, ?, ?, ?, 'outgoing', 'active account body 2', 'active', 1700000202000, 1, 1)
	`, convID, accID, aciCompositeID, newSelfACIID)
	phoneSenderID := newSelfID
	item2, _, err := outboxRepo.EnqueueOutgoingMessage(ctx, NewOutboxItem{
		OutboxID:           "ob-new-send-2",
		AccountID:          accID,
		ConversationID:     convID,
		Kind:               OutboxKindText,
		IdempotencyKey:     "idem-new-send-2",
		PayloadHash:        strings.Repeat("b", 64),
		Operation:          "send_text",
		LocalMessageID:     "msg-local-new-2",
		TransportRequestID: "req-new-send-2",
		ScheduledFor:       now,
	}, Message{
		MessageID:        "msg-local-new-2",
		ConversationID:   convID,
		AccountID:        accID,
		RemoteMessageID:  "req-new-send-2",
		SenderIdentityID: &phoneSenderID,
		Direction:        MessageDirectionOutgoing,
		Body:             "active account body 2",
		State:            MessageStateActive,
		OccurredAtMS:     now.UnixMilli(),
	})
	if err != nil {
		t.Fatalf("EnqueueOutgoingMessage(2): %v", err)
	}
	leased2, err := outboxRepo.LeaseDue(ctx, LeaseRequest{Owner: "test", Now: now, Duration: time.Minute, Limit: 1})
	if err != nil || len(leased2) != 1 || leased2[0].OutboxID != item2.OutboxID {
		t.Fatalf("LeaseDue(2) = (%+v, %v)", leased2, err)
	}
	tok2 := mustLeaseToken(t, leased2[0].OutboxItem)
	if err := outboxRepo.MarkTransportCalled(ctx, Attempt{OutboxID: item2.OutboxID, LeaseToken: tok2}); err != nil {
		t.Fatalf("MarkTransportCalled(2): %v", err)
	}
	if err := outboxRepo.Confirm(ctx, Confirmation{
		OutboxID:       item2.OutboxID,
		LeaseToken:     tok2,
		ResultRemoteID: sharedTS2,
	}); err != nil {
		t.Fatalf("Confirm(2): %v", err)
	}
	reusedRow, err := msgsRepo.GetMessage(ctx, "msg-local-new-2")
	if err != nil || reusedRow.RemoteMessageID != aciCompositeID {
		t.Fatalf("confirmed row = (%+v, %v), want reused ACI composite %q", reusedRow, err, aciCompositeID)
	}
	if _, err := msgsRepo.GetMessage(ctx, "msg-echo-aci-comp"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("echo ACI composite should have been merged and deleted, got err=%v", err)
	}

	// P2-8: Metadata-only signal_aliases ACI on the active phone self identity
	// (no separate materialized ACI identity row) must still reuse an existing
	// ACI-hashed composite during outbox confirmation.
	const (
		metaACI   = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
		sharedTS3 = "1700000203000"
	)
	mustExec(t, store.db, `UPDATE identities SET is_self = 0, metadata_json = '{}' WHERE identity_id = ?`, newSelfACIID)
	mustExec(t, store.db, `UPDATE identities SET metadata_json = ? WHERE identity_id = ?`, fmt.Sprintf(`{"signal_aliases":[%q]}`, metaACI), newSelfID)
	metaCompositeID := sharedTS3 + ":" + v2keys.SignalIncomingSourceID(remoteConv, metaACI, 1700000203000)
	mustExec(t, store.db, `
		INSERT INTO messages (message_id, conversation_id, account_id, remote_message_id, sender_identity_id, direction, body, state, occurred_at_ms, created_at_ms, updated_at_ms)
		VALUES ('msg-echo-meta-aci-comp', ?, ?, ?, ?, 'outgoing', 'active account body 3', 'active', 1700000203000, 1, 1)
	`, convID, accID, metaCompositeID, newSelfID)
	mustExec(t, store.db, `
		INSERT INTO messages (message_id, conversation_id, account_id, remote_message_id, sender_identity_id, direction, body, state, occurred_at_ms, created_at_ms, updated_at_ms)
		VALUES ('msg-old-num-collision-3', ?, ?, ?, ?, 'outgoing', 'old account body 3', 'active', 1700000203000, 1, 1)
	`, convID, accID, sharedTS3, oldSelfID)
	item3, _, err := outboxRepo.EnqueueOutgoingMessage(ctx, NewOutboxItem{
		OutboxID:           "ob-new-send-3",
		AccountID:          accID,
		ConversationID:     convID,
		Kind:               OutboxKindText,
		IdempotencyKey:     "idem-new-send-3",
		PayloadHash:        strings.Repeat("c", 64),
		Operation:          "send_text",
		LocalMessageID:     "msg-local-new-3",
		TransportRequestID: "req-new-send-3",
		ScheduledFor:       now,
	}, Message{
		MessageID:        "msg-local-new-3",
		ConversationID:   convID,
		AccountID:        accID,
		RemoteMessageID:  "req-new-send-3",
		SenderIdentityID: &phoneSenderID,
		Direction:        MessageDirectionOutgoing,
		Body:             "active account body 3",
		State:            MessageStateActive,
		OccurredAtMS:     now.UnixMilli(),
	})
	if err != nil {
		t.Fatalf("EnqueueOutgoingMessage(3): %v", err)
	}
	leased3, err := outboxRepo.LeaseDue(ctx, LeaseRequest{Owner: "test", Now: now, Duration: time.Minute, Limit: 1})
	if err != nil || len(leased3) != 1 || leased3[0].OutboxID != item3.OutboxID {
		t.Fatalf("LeaseDue(3) = (%+v, %v)", leased3, err)
	}
	tok3 := mustLeaseToken(t, leased3[0].OutboxItem)
	if err := outboxRepo.MarkTransportCalled(ctx, Attempt{OutboxID: item3.OutboxID, LeaseToken: tok3}); err != nil {
		t.Fatalf("MarkTransportCalled(3): %v", err)
	}
	if err := outboxRepo.Confirm(ctx, Confirmation{
		OutboxID:       item3.OutboxID,
		LeaseToken:     tok3,
		ResultRemoteID: sharedTS3,
	}); err != nil {
		t.Fatalf("Confirm(3): %v", err)
	}
	reusedMetaRow, err := msgsRepo.GetMessage(ctx, "msg-local-new-3")
	if err != nil || reusedMetaRow.RemoteMessageID != metaCompositeID {
		t.Fatalf("confirmed row (metadata alias) = (%+v, %v), want reused ACI composite %q", reusedMetaRow, err, metaCompositeID)
	}
	if _, err := msgsRepo.GetMessage(ctx, "msg-echo-meta-aci-comp"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("echo metadata ACI composite should have been merged and deleted, got err=%v", err)
	}

	// P2-6 (R75): Delayed confirmation for a displaced sender (after another
	// account becomes active and newSelfID loses is_self) must still reuse and
	// merge an existing senderless ACI-derived composite belonging to that
	// historical sender instead of duplicating it.
	const (
		newestSelfID  = "ident-newest-self"
		newestSelfNum = "+15559998888"
		sharedTS4     = "1700000204000"
	)
	mustExec(t, store.db, `
		INSERT INTO identities (identity_id, account_id, kind, canonical_value, raw_value, display_name, is_self, metadata_json, created_at_ms, updated_at_ms)
		VALUES (?, ?, 'e164', ?, ?, 'Newest', 1, '{}', 1, 1)
	`, newestSelfID, accID, newestSelfNum, newestSelfNum)
	item4, _, err := outboxRepo.EnqueueOutgoingMessage(ctx, NewOutboxItem{
		OutboxID:           "ob-displaced-confirm-4",
		AccountID:          accID,
		ConversationID:     convID,
		Kind:               OutboxKindText,
		IdempotencyKey:     "idem-displaced-confirm-4",
		PayloadHash:        strings.Repeat("d", 64),
		Operation:          "send_text",
		LocalMessageID:     "msg-local-displaced-4",
		TransportRequestID: "req-displaced-confirm-4",
		ScheduledFor:       now,
	}, Message{
		MessageID:        "msg-local-displaced-4",
		ConversationID:   convID,
		AccountID:        accID,
		RemoteMessageID:  "req-displaced-confirm-4",
		SenderIdentityID: &phoneSenderID,
		Direction:        MessageDirectionOutgoing,
		Body:             "displaced delayed confirm body",
		State:            MessageStateActive,
		OccurredAtMS:     now.UnixMilli(),
	})
	if err != nil {
		t.Fatalf("EnqueueOutgoingMessage(4): %v", err)
	}
	leased4, err := outboxRepo.LeaseDue(ctx, LeaseRequest{Owner: "test", Now: now, Duration: time.Minute, Limit: 1})
	if err != nil || len(leased4) != 1 || leased4[0].OutboxID != item4.OutboxID {
		t.Fatalf("LeaseDue(4) = (%+v, %v)", leased4, err)
	}
	tok4 := mustLeaseToken(t, leased4[0].OutboxItem)
	if err := outboxRepo.MarkTransportCalled(ctx, Attempt{OutboxID: item4.OutboxID, LeaseToken: tok4}); err != nil {
		t.Fatalf("MarkTransportCalled(4): %v", err)
	}
	// Displace newSelfID after transport was called, while an existing
	// senderless ACI-derived composite echo and numeric collision already exist.
	mustExec(t, store.db, `UPDATE identities SET is_self = 0 WHERE identity_id = ?`, newSelfID)
	mustExec(t, store.db, `
		INSERT INTO messages (message_id, conversation_id, account_id, remote_message_id, sender_identity_id, direction, body, state, occurred_at_ms, created_at_ms, updated_at_ms)
		VALUES ('msg-num-coll-4', ?, ?, ?, ?, 'outgoing', 'newest account numeric', 'active', 1700000204000, 1, 1)
	`, convID, accID, sharedTS4, newestSelfID)
	displacedACICompID := sharedTS4 + ":" + v2keys.SignalIncomingSourceID(remoteConv, metaACI, 1700000204000)
	mustExec(t, store.db, `
		INSERT INTO messages (message_id, conversation_id, account_id, remote_message_id, sender_identity_id, direction, body, state, occurred_at_ms, created_at_ms, updated_at_ms)
		VALUES ('msg-echo-displaced-senderless-4', ?, ?, ?, NULL, 'outgoing', 'displaced delayed confirm body', 'active', 1700000204000, 1, 1)
	`, convID, accID, displacedACICompID)
	if err := outboxRepo.Confirm(ctx, Confirmation{
		OutboxID:       item4.OutboxID,
		LeaseToken:     tok4,
		ResultRemoteID: sharedTS4,
	}); err != nil {
		t.Fatalf("Confirm(4 displaced senderless ACI composite): %v", err)
	}
	reusedDisplacedRow, err := msgsRepo.GetMessage(ctx, "msg-local-displaced-4")
	if err != nil || reusedDisplacedRow.RemoteMessageID != displacedACICompID {
		t.Fatalf("confirmed displaced row = (%+v, %v), want reused ACI composite %q", reusedDisplacedRow, err, displacedACICompID)
	}
	if _, err := msgsRepo.GetMessage(ctx, "msg-echo-displaced-senderless-4"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("displaced senderless ACI echo should have been merged and deleted, got err=%v", err)
	}

	// P2-5 (R76): Even when the numeric slot is EMPTY, Signal confirmation must
	// still locate and merge an existing verified ACI composite echo instead of
	// creating a duplicate numeric row.
	const sharedTS5 = "1700000205000"
	emptySlotACICompID := sharedTS5 + ":" + v2keys.SignalIncomingSourceID(remoteConv, metaACI, 1700000205000)
	mustExec(t, store.db, `
		INSERT INTO messages (message_id, conversation_id, account_id, remote_message_id, sender_identity_id, direction, body, state, occurred_at_ms, created_at_ms, updated_at_ms)
		VALUES ('msg-echo-empty-num-slot-5', ?, ?, ?, NULL, 'outgoing', 'empty numeric slot echo', 'active', 1700000205000, 1, 1)
	`, convID, accID, emptySlotACICompID)
	item5, _, err := outboxRepo.EnqueueOutgoingMessage(ctx, NewOutboxItem{
		OutboxID:           "ob-empty-num-slot-5",
		AccountID:          accID,
		ConversationID:     convID,
		Kind:               OutboxKindText,
		IdempotencyKey:     "idem-empty-num-slot-5",
		PayloadHash:        strings.Repeat("f", 64),
		Operation:          "send_text",
		LocalMessageID:     "msg-local-empty-slot-5",
		TransportRequestID: "req-empty-num-slot-5",
		ScheduledFor:       now,
	}, Message{
		MessageID:        "msg-local-empty-slot-5",
		ConversationID:   convID,
		AccountID:        accID,
		RemoteMessageID:  "req-empty-num-slot-5",
		SenderIdentityID: &phoneSenderID,
		Direction:        MessageDirectionOutgoing,
		Body:             "empty numeric slot echo",
		State:            MessageStateActive,
		OccurredAtMS:     now.UnixMilli(),
	})
	if err != nil {
		t.Fatalf("EnqueueOutgoingMessage(5): %v", err)
	}
	leased5, err := outboxRepo.LeaseDue(ctx, LeaseRequest{Owner: "test", Now: now, Duration: time.Minute, Limit: 1})
	if err != nil || len(leased5) != 1 || leased5[0].OutboxID != item5.OutboxID {
		t.Fatalf("LeaseDue(5) = (%+v, %v)", leased5, err)
	}
	tok5 := mustLeaseToken(t, leased5[0].OutboxItem)
	if err := outboxRepo.MarkTransportCalled(ctx, Attempt{OutboxID: item5.OutboxID, LeaseToken: tok5}); err != nil {
		t.Fatalf("MarkTransportCalled(5): %v", err)
	}
	if err := outboxRepo.Confirm(ctx, Confirmation{
		OutboxID:       item5.OutboxID,
		LeaseToken:     tok5,
		ResultRemoteID: sharedTS5,
	}); err != nil {
		t.Fatalf("Confirm(5 empty numeric slot): %v", err)
	}
	reusedEmptySlotRow, err := msgsRepo.GetMessage(ctx, "msg-local-empty-slot-5")
	if err != nil || reusedEmptySlotRow.RemoteMessageID != emptySlotACICompID {
		t.Fatalf("confirmed empty-slot row = (%+v, %v), want reused ACI composite %q", reusedEmptySlotRow, err, emptySlotACICompID)
	}
	if _, err := msgsRepo.GetMessage(ctx, "msg-echo-empty-num-slot-5"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("empty-slot echo composite should have been merged and deleted, got err=%v", err)
	}
}

func TestSignalUnknownOrderEditsMergeAndRejectedProjectionProvenance(t *testing.T) {
	ctx := context.Background()
	now := time.UnixMilli(1_700_000_300_000).UTC()
	store, err := Open(filepath.Join(t.TempDir(), "unknown-order.db"))
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	defer store.Close()

	const (
		accID      = "acct-signal-order"
		convID     = "conv-signal-order"
		remoteConv = "signal:+15559990002"
		senderA    = "ident-sender-a"
		senderB    = "ident-sender-b"
	)
	mustExec(t, store.db, `INSERT INTO accounts (account_id, bridge_key, created_at_ms, updated_at_ms) VALUES (?, 'signal_cli', 1, 1)`, accID)
	mustExec(t, store.db, `
		INSERT INTO identities (identity_id, account_id, kind, canonical_value, raw_value, display_name, is_self, metadata_json, created_at_ms, updated_at_ms)
		VALUES
			(?, ?, 'e164', '+15553330001', '+15553330001', 'A', 0, '{}', 1, 1),
			(?, ?, 'e164', '+15553330002', '+15553330002', 'B', 0, '{}', 1, 1)
	`, senderA, accID, senderB, accID)
	mustExec(t, store.db, `
		INSERT INTO conversations (conversation_id, account_id, remote_conversation_id, kind, title, created_at_ms, updated_at_ms)
		VALUES (?, ?, ?, 'direct', 'Peer', 1, 1)
	`, convID, accID, remoteConv)

	msgsRepo, err := NewMessageRepository(store, func() time.Time { return now })
	if err != nil {
		t.Fatalf("NewMessageRepository(): %v", err)
	}
	idA := senderA
	idB := senderB

	// 1. Two undated Signal edited projections with no edit history: second
	// must NOT overwrite the first unknown-order edited body or attachments.
	if err := msgsRepo.ImportMessage(ctx, MessageProjection{
		Message: Message{
			MessageID:        "msg-undated-1",
			ConversationID:   convID,
			AccountID:        accID,
			RemoteMessageID:  "remote-undated",
			SenderIdentityID: &idA,
			Direction:        MessageDirectionIncoming,
			Body:             "unknown-order original edit",
			State:            MessageStateEdited,
			OccurredAtMS:     1_700_000_000_500,
		},
	}); err != nil {
		t.Fatalf("ImportMessage(undated 1): %v", err)
	}
	if err := msgsRepo.ImportMessage(ctx, MessageProjection{
		Message: Message{
			MessageID:        "msg-undated-2",
			ConversationID:   convID,
			AccountID:        accID,
			RemoteMessageID:  "remote-undated",
			SenderIdentityID: &idA,
			Direction:        MessageDirectionIncoming,
			Body:             "second undated edit must not overwrite",
			State:            MessageStateEdited,
			OccurredAtMS:     1_700_000_000_500,
		},
		Attachments: []MessageAttachment{{
			RemoteID:  "att-undated-2",
			Ordinal:   0,
			RemoteRef: []byte(`{"id":"att-undated-2"}`),
			MIME:      "image/png",
			State:     "pending",
		}},
	}); err != nil {
		t.Fatalf("ImportMessage(undated 2): %v", err)
	}
	gotUndated, err := msgsRepo.GetMessage(ctx, "msg-undated-1")
	if err != nil || gotUndated.Body != "unknown-order original edit" || gotUndated.SignalLastEditAtMS != nil {
		t.Fatalf("undated edited row = (%+v, %v), want preserved body and nil watermark", gotUndated, err)
	}
	var attCount int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM message_attachments WHERE message_id = 'msg-undated-1'`).Scan(&attCount); err != nil || attCount != 0 {
		t.Fatalf("undated rejected projection wrote %d attachments (err=%v), want 0", attCount, err)
	}

	// 2. Duplicate merging preserves unknown-order edited survivor body, NULL
	// watermark, AND pending attachment reference at conflicting ordinals,
	// while retaining validated edit timestamps without promoting the watermark.
	mustExec(t, store.db, `
		INSERT INTO messages (message_id, conversation_id, account_id, remote_message_id, sender_identity_id, direction, body, state, signal_last_edit_at_ms, occurred_at_ms, created_at_ms, updated_at_ms)
		VALUES
			('msg-merge-surv', ?, ?, 'merge-surv', ?, 'incoming', 'unknown', 'edited', NULL, 500, 1, 1),
			('msg-merge-dup',  ?, ?, 'merge-dup',  ?, 'incoming', 'earlier', 'edited', 620,  500, 1, 1)
	`, convID, accID, senderA, convID, accID, senderA)
	mustExec(t, store.db, `
		INSERT INTO signal_message_edits (account_id, conversation_id, message_id, edit_at_ms)
		VALUES (?, ?, 'msg-merge-dup', 620)
	`, accID, convID)
	mustExec(t, store.db, `
		INSERT INTO message_attachments (message_id, remote_id, ordinal, remote_ref, filename, mime, state, created_at_ms, updated_at_ms)
		VALUES
			('msg-merge-surv', 'surv-att', 0, ?, 'surv.jpg', 'image/jpeg', 'pending', 1, 1),
			('msg-merge-dup',  'dup-att',  0, ?, 'dup.jpg',  'image/jpeg', 'pending', 1, 1)
	`, []byte(`{"id":"surv-att"}`), []byte(`{"id":"dup-att"}`))
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := mergeDuplicateMessage(ctx, tx, "msg-merge-dup", "msg-merge-surv", now.UnixMilli()); err != nil {
		tx.Rollback()
		t.Fatalf("mergeDuplicateMessage(): %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	gotMerged, err := msgsRepo.GetMessage(ctx, "msg-merge-surv")
	if err != nil || gotMerged.Body != "unknown" || gotMerged.SignalLastEditAtMS != nil {
		t.Fatalf("merged unknown-order survivor = (%+v, %v), want body='unknown' and nil watermark", gotMerged, err)
	}
	var survAttRemoteID string
	if err := store.db.QueryRow(`SELECT remote_id FROM message_attachments WHERE message_id = 'msg-merge-surv' AND ordinal = 0`).Scan(&survAttRemoteID); err != nil || survAttRemoteID != "surv-att" {
		t.Fatalf("merged survivor attachment remote_id = (%q, %v), want 'surv-att' preserved", survAttRemoteID, err)
	}
	var mergedEdits int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM signal_message_edits WHERE message_id = 'msg-merge-surv' AND edit_at_ms = 620`).Scan(&mergedEdits); err != nil || mergedEdits != 1 {
		t.Fatalf("merged historical edit count = (%d, %v), want 1", mergedEdits, err)
	}

	// 2b. P2-7: Equal-watermark duplicate must NOT replace a survivor's
	// conflicting pending attachment reference.
	mustExec(t, store.db, `
		INSERT INTO messages (message_id, conversation_id, account_id, remote_message_id, sender_identity_id, direction, body, state, signal_last_edit_at_ms, occurred_at_ms, created_at_ms, updated_at_ms)
		VALUES
			('msg-eq-surv', ?, ?, 'eq-surv', ?, 'incoming', 'surv body', 'edited', 700, 510, 1, 1),
			('msg-eq-dup',  ?, ?, 'eq-dup',  ?, 'incoming', 'dup body',  'edited', 700, 510, 1, 1)
	`, convID, accID, senderA, convID, accID, senderA)
	mustExec(t, store.db, `
		INSERT INTO message_attachments (message_id, remote_id, ordinal, remote_ref, filename, mime, state, created_at_ms, updated_at_ms)
		VALUES
			('msg-eq-surv', 'surv-eq-att', 0, ?, 'surv-eq.jpg', 'image/jpeg', 'pending', 1, 1),
			('msg-eq-dup',  'dup-eq-att',  0, ?, 'dup-eq.jpg',  'image/jpeg', 'pending', 1, 1),
			('msg-eq-dup',  'dup-eq-att2', 1, ?, 'dup-eq2.jpg', 'image/jpeg', 'pending', 1, 1)
	`, []byte(`{"id":"surv-eq-att"}`), []byte(`{"id":"dup-eq-att"}`), []byte(`{"id":"dup-eq-att2"}`))
	txEq, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := mergeDuplicateMessage(ctx, txEq, "msg-eq-dup", "msg-eq-surv", now.UnixMilli()); err != nil {
		txEq.Rollback()
		t.Fatalf("mergeDuplicateMessage(equal watermark): %v", err)
	}
	if err := txEq.Commit(); err != nil {
		t.Fatal(err)
	}
	var eqAttRemoteID string
	if err := store.db.QueryRow(`SELECT remote_id FROM message_attachments WHERE message_id = 'msg-eq-surv' AND ordinal = 0`).Scan(&eqAttRemoteID); err != nil || eqAttRemoteID != "surv-eq-att" {
		t.Fatalf("equal-watermark survivor attachment remote_id = (%q, %v), want 'surv-eq-att' preserved", eqAttRemoteID, err)
	}
	var eqExtraAttCount int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM message_attachments WHERE message_id = 'msg-eq-surv' AND ordinal = 1`).Scan(&eqExtraAttCount); err != nil || eqExtraAttCount != 0 {
		t.Fatalf("equal-watermark conflicting duplicate admitted extra ordinal 1 attachment: count=(%d, %v), want 0", eqExtraAttCount, err)
	}

	// 3. Stale same-direction projection from a different sender (stored ACI
	// NULL) cannot contribute edit timestamps, and a newer wrong-direction
	// projection cannot flip direction, body, or edit history.
	wm800 := int64(800)
	wm600 := int64(600)
	wm950 := int64(950)
	if err := msgsRepo.ImportMessage(ctx, MessageProjection{
		Message: Message{
			MessageID:          "msg-sender-a-edited",
			ConversationID:     convID,
			AccountID:          accID,
			RemoteMessageID:    "remote-sender-a",
			SenderIdentityID:   &idA,
			Direction:          MessageDirectionIncoming,
			Body:               "sender A edit at 800",
			State:              MessageStateEdited,
			SignalLastEditAtMS: &wm800,
			OccurredAtMS:       500,
		},
		SignalEditTimesMS: []int64{800},
	}); err != nil {
		t.Fatalf("ImportMessage(sender A): %v", err)
	}
	if err := msgsRepo.ImportMessage(ctx, MessageProjection{
		Message: Message{
			MessageID:          "msg-sender-b-stale",
			ConversationID:     convID,
			AccountID:          accID,
			RemoteMessageID:    "remote-sender-a",
			SenderIdentityID:   &idB,
			Direction:          MessageDirectionIncoming,
			Body:               "sender B stale",
			State:              MessageStateEdited,
			SignalLastEditAtMS: &wm600,
			OccurredAtMS:       500,
		},
		SignalEditTimesMS: []int64{600},
	}); err != nil {
		t.Fatalf("ImportMessage(sender B stale): %v", err)
	}
	var rogueEdits int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM signal_message_edits WHERE message_id = 'msg-sender-a-edited' AND edit_at_ms = 600`).Scan(&rogueEdits); err != nil || rogueEdits != 0 {
		t.Fatalf("stale other-sender edit count = (%d, %v), want 0", rogueEdits, err)
	}

	if err := msgsRepo.ImportMessage(ctx, MessageProjection{
		Message: Message{
			MessageID:          "msg-outgoing-orig",
			ConversationID:     convID,
			AccountID:          accID,
			RemoteMessageID:    "remote-dir-check",
			Direction:          MessageDirectionOutgoing,
			Body:               "outgoing body",
			State:              MessageStateEdited,
			SignalLastEditAtMS: &wm800,
			OccurredAtMS:       500,
		},
		SignalEditTimesMS: []int64{800},
	}); err != nil {
		t.Fatalf("ImportMessage(outgoing): %v", err)
	}
	if err := msgsRepo.ImportMessage(ctx, MessageProjection{
		Message: Message{
			MessageID:          "msg-incoming-newer",
			ConversationID:     convID,
			AccountID:          accID,
			RemoteMessageID:    "remote-dir-check",
			SenderIdentityID:   &idA,
			Direction:          MessageDirectionIncoming,
			Body:               "newer wrong-direction body",
			State:              MessageStateEdited,
			SignalLastEditAtMS: &wm950,
			OccurredAtMS:       500,
		},
		SignalEditTimesMS: []int64{950},
	}); err != nil {
		t.Fatalf("ImportMessage(newer incoming on outgoing): %v", err)
	}
	gotOut, err := msgsRepo.GetMessage(ctx, "msg-outgoing-orig")
	if err != nil || gotOut.Direction != MessageDirectionOutgoing || gotOut.Body != "outgoing body" {
		t.Fatalf("outgoing row after newer wrong-direction import = (%+v, %v), want preserved outgoing", gotOut, err)
	}
	var wrongDirEdits int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM signal_message_edits WHERE message_id = 'msg-outgoing-orig' AND edit_at_ms = 950`).Scan(&wrongDirEdits); err != nil || wrongDirEdits != 0 {
		t.Fatalf("wrong-direction edit count = (%d, %v), want 0", wrongDirEdits, err)
	}

	// 4. P2-6: A newer senderless incoming projection must NOT replace an
	// already-identified incoming row's body, erase sender_identity_id, or
	// advance its watermark.
	if err := msgsRepo.ImportMessage(ctx, MessageProjection{
		Message: Message{
			MessageID:          "msg-senderless-overwrite",
			ConversationID:     convID,
			AccountID:          accID,
			RemoteMessageID:    "remote-sender-a",
			SenderIdentityID:   nil,
			Direction:          MessageDirectionIncoming,
			Body:               "senderless spoofed edit",
			State:              MessageStateEdited,
			SignalLastEditAtMS: &wm950,
			OccurredAtMS:       500,
		},
		SignalEditTimesMS: []int64{950},
	}); err != nil {
		t.Fatalf("ImportMessage(newer senderless incoming): %v", err)
	}
	gotIdentified, err := msgsRepo.GetMessage(ctx, "msg-sender-a-edited")
	if err != nil || gotIdentified.Body != "sender A edit at 800" || gotIdentified.SenderIdentityID == nil || *gotIdentified.SenderIdentityID != idA {
		t.Fatalf("identified incoming row after newer senderless import = (%+v, %v), want preserved body and sender", gotIdentified, err)
	}

	// 4b. P2-2: An incoming row identified only by signal_author_aci (NULL
	// sender_identity_id) must NOT accept a newer projection carrying an
	// unrelated sender_identity_id without affirmative alias proof.
	aciOnlyA := "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	if err := msgsRepo.ImportMessage(ctx, MessageProjection{
		Message: Message{
			MessageID:          "msg-aci-only-a",
			ConversationID:     convID,
			AccountID:          accID,
			RemoteMessageID:    "remote-aci-only-a",
			SenderIdentityID:   nil,
			SignalAuthorACI:    &aciOnlyA,
			Direction:          MessageDirectionIncoming,
			Body:               "aci A edit at 800",
			State:              MessageStateEdited,
			SignalLastEditAtMS: &wm800,
			OccurredAtMS:       505,
		},
		SignalEditTimesMS: []int64{800},
	}); err != nil {
		t.Fatalf("ImportMessage(aci-only A): %v", err)
	}
	if err := msgsRepo.ImportMessage(ctx, MessageProjection{
		Message: Message{
			MessageID:          "msg-aci-only-b-spoof",
			ConversationID:     convID,
			AccountID:          accID,
			RemoteMessageID:    "remote-aci-only-a",
			SenderIdentityID:   &idB,
			SignalAuthorACI:    nil,
			Direction:          MessageDirectionIncoming,
			Body:               "sender B hijack at 950",
			State:              MessageStateEdited,
			SignalLastEditAtMS: &wm950,
			OccurredAtMS:       505,
		},
		SignalEditTimesMS: []int64{950},
	}); err != nil {
		t.Fatalf("ImportMessage(sender B onto aci-only A): %v", err)
	}
	gotACIOnly, err := msgsRepo.GetMessage(ctx, "msg-aci-only-a")
	if err != nil || gotACIOnly.Body != "aci A edit at 800" || gotACIOnly.SenderIdentityID != nil || gotACIOnly.SignalLastEditAtMS == nil || *gotACIOnly.SignalLastEditAtMS != 800 {
		t.Fatalf("aci-only incoming row after unrelated sender B import = (%+v, %v), want preserved body/nil sender/watermark 800", gotACIOnly, err)
	}

	// 5. P1-4 + P1-1: Displaced account's senderless composite with historical
	// edit E must NOT be matched by active account B's edit-time lookup or
	// mutated by ApplySignalEditMutation.
	const (
		oldAcct = "+15551112222"
		newAcct = "+15553334444"
		compTS  = int64(1_700_000_005_000)
		editE   = int64(1_700_000_006_000)
	)
	mustExec(t, store.db, `
		INSERT INTO identities (identity_id, account_id, kind, canonical_value, raw_value, display_name, is_self, metadata_json, created_at_ms, updated_at_ms)
		VALUES ('ident-active-b', ?, 'e164', ?, ?, 'Active B', 1, '{}', 1, 1)
	`, accID, newAcct, newAcct)
	oldCompRemoteID := fmt.Sprintf("%d:%s", compTS, v2keys.SignalIncomingSourceID(remoteConv, oldAcct, compTS))
	mustExec(t, store.db, `
		INSERT INTO messages (message_id, conversation_id, account_id, remote_message_id, sender_identity_id, direction, body, state, occurred_at_ms, created_at_ms, updated_at_ms)
		VALUES ('msg-displaced-comp', ?, ?, ?, NULL, 'outgoing', 'old account composite', 'active', ?, 1, 1)
	`, convID, accID, oldCompRemoteID, compTS)
	mustExec(t, store.db, `
		INSERT INTO signal_message_edits (account_id, conversation_id, message_id, edit_at_ms)
		VALUES (?, ?, 'msg-displaced-comp', ?)
	`, accID, convID, editE)
	mustExec(t, store.db, `
		INSERT INTO inbox (inbox_id, account_id, generation, dedupe_key, codec, codec_version, received_at_ms, payload)
		VALUES ('inbox-displaced-edit', ?, 1, 'dedupe-displaced-edit', 'signal_cli', 1, ?, ?)
	`, accID, editE+100, []byte(`{}`))
	if _, found, err := msgsRepo.FindSignalTargetByEditTimestamp(ctx, accID, convID, remoteConv, MessageDirectionOutgoing, newAcct, "", editE, true, true, []string{newAcct}); err != nil || found {
		t.Fatalf("FindSignalTargetByEditTimestamp(displaced senderless composite) = (found=%v, err=%v), want false", found, err)
	}
	// Round 78 P1-2: Pending outgoing edit resolution must also reject the
	// displaced account's senderless composite even when active self ACI B exists.
	// Remove ident-active-b-aci immediately afterward so subsequent metadata-only
	// alias fixtures in this test retain a single active self identity (Round 79 P1-1).
	const activeACIB = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	mustExec(t, store.db, `
		INSERT INTO identities (identity_id, account_id, kind, canonical_value, raw_value, display_name, is_self, metadata_json, created_at_ms, updated_at_ms)
		VALUES ('ident-active-b-aci', ?, 'signal_aci', ?, ?, 'Active B ACI', 1, '{}', 1, 1)
	`, accID, activeACIB, activeACIB)
	if _, found, err := msgsRepo.ResolveSignalPendingACIParent(ctx, accID, convID, activeACIB, editE, ""); err != nil || found {
		t.Fatalf("ResolveSignalPendingACIParent(displaced senderless composite) = (found=%v, err=%v), want false", found, err)
	}
	mustExec(t, store.db, `DELETE FROM identities WHERE identity_id = 'ident-active-b-aci'`)
	applied, err := msgsRepo.ApplySignalEditMutation(
		ctx,
		accID,
		convID,
		oldCompRemoteID,
		MessageDirectionOutgoing,
		"msg-displaced-comp",
		"",
		false,
		newAcct,
		"hijacked body",
		"inbox-displaced-edit",
		editE+100,
	)
	if err != nil || applied {
		t.Fatalf("ApplySignalEditMutation(displaced senderless composite) = (%v, %v), want (false, nil)", applied, err)
	}
	gotDisplaced, err := msgsRepo.GetMessage(ctx, "msg-displaced-comp")
	if err != nil || gotDisplaced.Body != "old account composite" {
		t.Fatalf("displaced composite after rejected edit = (%+v, %v), want unchanged body", gotDisplaced, err)
	}
	var hijackedEdits int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM signal_message_edits WHERE message_id = 'msg-displaced-comp' AND edit_at_ms = ?`, editE+100).Scan(&hijackedEdits); err != nil || hijackedEdits != 0 {
		t.Fatalf("displaced composite hijacked edit history count = (%d, %v), want 0", hijackedEdits, err)
	}

	// 6. P2-3 (R75): Active phone self identity with metadata-only ACI alias
	// must pass ApplySignalEditMutation for a senderless ACI-hashed composite.
	const (
		metaSelfACI = "cccccccc-cccc-4ccc-8ccc-cccccccccccc"
		metaCompTS  = int64(1_700_000_008_000)
	)
	mustExec(t, store.db, `UPDATE identities SET metadata_json = ? WHERE identity_id = 'ident-active-b'`, fmt.Sprintf(`{"signal_aliases":[%q]}`, metaSelfACI))
	metaCompRemoteID := fmt.Sprintf("%d:%s", metaCompTS, v2keys.SignalIncomingSourceID(remoteConv, metaSelfACI, metaCompTS))
	mustExec(t, store.db, `
		INSERT INTO messages (message_id, conversation_id, account_id, remote_message_id, sender_identity_id, direction, body, state, occurred_at_ms, created_at_ms, updated_at_ms)
		VALUES ('msg-meta-self-comp', ?, ?, ?, NULL, 'outgoing', 'before meta edit', 'active', ?, 1, 1)
	`, convID, accID, metaCompRemoteID, metaCompTS)
	mustExec(t, store.db, `
		INSERT INTO inbox (inbox_id, account_id, generation, dedupe_key, codec, codec_version, received_at_ms, payload)
		VALUES ('inbox-meta-self-edit', ?, 1, 'dedupe-meta-self-edit', 'signal_cli', 1, ?, ?)
	`, accID, metaCompTS+200, []byte(`{}`))
	appliedMeta, err := msgsRepo.ApplySignalEditMutation(
		ctx, accID, convID, metaCompRemoteID, MessageDirectionOutgoing,
		"msg-meta-self-comp", "", false, newAcct, "after meta edit", "inbox-meta-self-edit", metaCompTS+200,
	)
	if err != nil || !appliedMeta {
		t.Fatalf("ApplySignalEditMutation(metadata-only ACI composite) = (%v, %v), want (true, nil)", appliedMeta, err)
	}
	gotMetaComp, err := msgsRepo.GetMessage(ctx, "msg-meta-self-comp")
	if err != nil || gotMetaComp.Body != "after meta edit" {
		t.Fatalf("meta-self composite after edit = (%+v, %v), want 'after meta edit'", gotMetaComp, err)
	}

	// 7. P2-7 (R75): Equal-timestamp edited projection AND equal-timestamp
	// ApplySignalEditMutation must NOT overwrite conflicting body content.
	if err := msgsRepo.ImportMessage(ctx, MessageProjection{
		Message: Message{
			MessageID:          "msg-eq-proj-conflict",
			ConversationID:     convID,
			AccountID:          accID,
			RemoteMessageID:    "remote-sender-a",
			SenderIdentityID:   &idA,
			Direction:          MessageDirectionIncoming,
			Body:               "conflicting equal-ts body",
			State:              MessageStateEdited,
			SignalLastEditAtMS: &wm800,
			OccurredAtMS:       500,
		},
		SignalEditTimesMS: []int64{800},
	}); err != nil {
		t.Fatalf("ImportMessage(equal-ts conflict): %v", err)
	}
	gotEqProj, err := msgsRepo.GetMessage(ctx, "msg-sender-a-edited")
	if err != nil || gotEqProj.Body != "sender A edit at 800" {
		t.Fatalf("equal-ts conflicting projection overwrote body: (%+v, %v)", gotEqProj, err)
	}
	mustExec(t, store.db, `
		INSERT INTO inbox (inbox_id, account_id, generation, dedupe_key, codec, codec_version, received_at_ms, payload)
		VALUES ('inbox-eq-mut', ?, 1, 'dedupe-eq-mut', 'signal_cli', 1, 800, ?)
	`, accID, []byte(`{}`))
	appliedEqMut, err := msgsRepo.ApplySignalEditMutation(
		ctx, accID, convID, "remote-sender-a", MessageDirectionIncoming,
		"msg-sender-a-edited", idA, true, "", "replayed equal-ts body", "inbox-eq-mut", 800,
	)
	if err != nil || appliedEqMut {
		t.Fatalf("ApplySignalEditMutation(equal-ts conflict) = (%v, %v), want (false, nil)", appliedEqMut, err)
	}
	gotEqMut, err := msgsRepo.GetMessage(ctx, "msg-sender-a-edited")
	if err != nil || gotEqMut.Body != "sender A edit at 800" {
		t.Fatalf("equal-ts edit mutation overwrote body: (%+v, %v)", gotEqMut, err)
	}

	// 8. P2-11 (R76): Identical accepted outbound edit at the already-stored
	// watermark (e.g. synced echo landed first) must return nil (idempotent
	// success) while divergent content at the same watermark still returns
	// ErrEditConflict.
	if err := msgsRepo.ApplyOutboundEditWithTimestamp(ctx, accID, convID, "msg-meta-self-comp", "before meta edit", "after meta edit", metaCompTS+200); err != nil {
		t.Fatalf("ApplyOutboundEditWithTimestamp(idempotent equal watermark) = %v, want nil", err)
	}
	if err := msgsRepo.ApplyOutboundEditWithTimestamp(ctx, accID, convID, "msg-meta-self-comp", "after meta edit", "divergent equal watermark", metaCompTS+200); !errors.Is(err, ErrEditConflict) {
		t.Fatalf("ApplyOutboundEditWithTimestamp(divergent equal watermark) = %v, want ErrEditConflict", err)
	}
}

func TestSignalEditBackfillGraphOrderIndependentAndLinear(t *testing.T) {
	// 1. Round 71 mixed phone/ACI example across edge permutations: every
	// ordering must mark (300->400, A) and (400->500, P) ambiguous.
	mkNode := func(ak string, ts int64) signalEditGraphNodeKey {
		return signalEditGraphNodeKey{
			accountID:    "acc",
			remoteConvID: "conv",
			direction:    MessageDirectionIncoming,
			authorKey:    ak,
			ts:           ts,
		}
	}
	msgKeys := [][]string{
		{"aci:a", "src:+1"}, // 0: orig 100
		{"aci:a", "src:+1"}, // 1: orig 150
		{"aci:a", "src:+1"}, // 2: orig 175
	}
	origSeeds := map[signalEditGraphNodeKey][]int{
		mkNode("aci:a", 100):  {0},
		mkNode("src:+1", 100): {0},
		mkNode("aci:a", 150):  {1},
		mkNode("src:+1", 150): {1},
		mkNode("aci:a", 175):  {2},
		mkNode("src:+1", 175): {2},
	}
	baseEdges := []signalEditGraphEdge{
		{accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming, authorKey: "aci:a", targetTS: 100, editTS: 300},
		{accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming, authorKey: "aci:a", targetTS: 150, editTS: 200},
		{accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming, authorKey: "src:+1", targetTS: 200, editTS: 300},
		{accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming, authorKey: "aci:a", targetTS: 300, editTS: 400},
		{accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming, authorKey: "src:+1", targetTS: 175, editTS: 400},
		{accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming, authorKey: "src:+1", targetTS: 400, editTS: 500},
	}
	type edgeKey struct {
		authorKey string
		targetTS  int64
		editTS    int64
	}
	wantByEdge := map[edgeKey]int{
		{"aci:a", 100, 300}:  0,
		{"aci:a", 150, 200}:  1,
		{"src:+1", 200, 300}: 1,
		{"aci:a", 300, 400}:  -2,
		{"src:+1", 175, 400}: 2,
		{"src:+1", 400, 500}: -2,
	}
	// Check forward, reverse, and rotated orderings.
	orders := [][]int{
		{0, 1, 2, 3, 4, 5},
		{1, 2, 0, 3, 4, 5},
		{5, 4, 3, 2, 1, 0},
		{4, 5, 3, 2, 1, 0},
	}
	for _, ord := range orders {
		perm := make([]signalEditGraphEdge, len(ord))
		for i, idx := range ord {
			perm[i] = baseEdges[idx]
		}
		got, _ := resolveSignalEditBackfillGraph(msgKeys, origSeeds, nil, perm)
		for i, e := range perm {
			k := edgeKey{e.authorKey, e.targetTS, e.editTS}
			if got[i] != wantByEdge[k] {
				t.Fatalf("order %v edge %+v: owner = %d, want %d", ord, e, got[i], wantByEdge[k])
			}
		}
	}

	// 1b. P1-3 3-witness regression across ALL 720 edge permutations:
	// A(100->300), B(110->300), C(120->300), C(130->400), P(300->400), C(400->500).
	// Every permutation must mark C(400->500) ambiguous (-2).
	w3Keys := [][]string{
		{"aci:a", "src:+1"}, // 0: 100
		{"aci:b", "src:+1"}, // 1: 110
		{"aci:c", "src:+1"}, // 2: 120
		{"aci:c", "src:+1"}, // 3: 130
	}
	w3Seeds := map[signalEditGraphNodeKey][]int{
		mkNode("aci:a", 100):  {0},
		mkNode("src:+1", 100): {0},
		mkNode("aci:b", 110):  {1},
		mkNode("src:+1", 110): {1},
		mkNode("aci:c", 120):  {2},
		mkNode("src:+1", 120): {2},
		mkNode("aci:c", 130):  {3},
		mkNode("src:+1", 130): {3},
	}
	w3Edges := []signalEditGraphEdge{
		{accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming, authorKey: "aci:a", targetTS: 100, editTS: 300},
		{accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming, authorKey: "aci:b", targetTS: 110, editTS: 300},
		{accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming, authorKey: "aci:c", targetTS: 120, editTS: 300},
		{accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming, authorKey: "aci:c", targetTS: 130, editTS: 400},
		{accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming, authorKey: "src:+1", targetTS: 300, editTS: 400},
		{accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming, authorKey: "aci:c", targetTS: 400, editTS: 500},
	}
	var permute func(a []int, k int, visit func([]int))
	permute = func(a []int, k int, visit func([]int)) {
		if k == len(a) {
			visit(a)
			return
		}
		for i := k; i < len(a); i++ {
			a[k], a[i] = a[i], a[k]
			permute(a, k+1, visit)
			a[k], a[i] = a[i], a[k]
		}
	}
	permCount := 0
	permute([]int{0, 1, 2, 3, 4, 5}, 0, func(ord []int) {
		permCount++
		perm := make([]signalEditGraphEdge, len(ord))
		for i, idx := range ord {
			perm[i] = w3Edges[idx]
		}
		got, _ := resolveSignalEditBackfillGraph(w3Keys, w3Seeds, nil, perm)
		for i, e := range perm {
			if e.authorKey == "aci:c" && e.targetTS == 400 && e.editTS == 500 && got[i] != -2 {
				t.Fatalf("3-witness perm %v: C(400->500) owner = %d, want -2 (ambiguous)", ord, got[i])
			}
		}
	})
	if permCount != 720 {
		t.Fatalf("tested %d permutations, want 720", permCount)
	}

	// 1c. Round 74 P1-3 regression across ALL 720 permutations: adding an
	// authoritative original D at the intermediate phone timestamp 400 must
	// NOT suppress ambiguity for C(400->500).
	w3DKeys := [][]string{
		{"aci:a", "src:+1"}, // 0: 100
		{"aci:b", "src:+1"}, // 1: 110
		{"aci:c", "src:+1"}, // 2: 120
		{"aci:c", "src:+1"}, // 3: 130
		{"aci:d", "src:+1"}, // 4: 400
	}
	w3DSeeds := map[signalEditGraphNodeKey][]int{
		mkNode("aci:a", 100):  {0},
		mkNode("src:+1", 100): {0},
		mkNode("aci:b", 110):  {1},
		mkNode("src:+1", 110): {1},
		mkNode("aci:c", 120):  {2},
		mkNode("src:+1", 120): {2},
		mkNode("aci:c", 130):  {3},
		mkNode("src:+1", 130): {3},
		mkNode("aci:d", 400):  {4},
		mkNode("src:+1", 400): {4},
	}
	permCount = 0
	permute([]int{0, 1, 2, 3, 4, 5}, 0, func(ord []int) {
		permCount++
		perm := make([]signalEditGraphEdge, len(ord))
		for i, idx := range ord {
			perm[i] = w3Edges[idx]
		}
		got, _ := resolveSignalEditBackfillGraph(w3DKeys, w3DSeeds, nil, perm)
		for i, e := range perm {
			if e.authorKey == "aci:c" && e.targetTS == 400 && e.editTS == 500 && got[i] != -2 {
				t.Fatalf("3-witness+origD perm %v: C(400->500) owner = %d, want -2 (ambiguous)", ord, got[i])
			}
		}
	})
	if permCount != 720 {
		t.Fatalf("tested %d permutations for 3-witness+origD, want 720", permCount)
	}

	// 1d. Round 74 P2-9 unrelated-author isolation across ALL 720 permutations:
	// 3 converging witnesses on phone +1 at 300->400 must NOT suppress an
	// unrelated author D's clean ACI chain 130->400->500.
	w3IsoKeys := [][]string{
		{"aci:a", "src:+1"}, // 0: 100
		{"aci:b", "src:+1"}, // 1: 110
		{"aci:c", "src:+1"}, // 2: 120
		{"aci:d", "src:+1"}, // 3: 130
	}
	w3IsoSeeds := map[signalEditGraphNodeKey][]int{
		mkNode("aci:a", 100):  {0},
		mkNode("src:+1", 100): {0},
		mkNode("aci:b", 110):  {1},
		mkNode("src:+1", 110): {1},
		mkNode("aci:c", 120):  {2},
		mkNode("src:+1", 120): {2},
		mkNode("aci:d", 130):  {3},
		mkNode("src:+1", 130): {3},
	}
	w3IsoEdges := []signalEditGraphEdge{
		{accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming, authorKey: "aci:a", targetTS: 100, editTS: 300},
		{accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming, authorKey: "aci:b", targetTS: 110, editTS: 300},
		{accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming, authorKey: "aci:c", targetTS: 120, editTS: 300},
		{accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming, authorKey: "aci:d", targetTS: 130, editTS: 400},
		{accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming, authorKey: "src:+1", targetTS: 300, editTS: 400},
		{accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming, authorKey: "aci:d", targetTS: 400, editTS: 500},
	}
	permCount = 0
	permute([]int{0, 1, 2, 3, 4, 5}, 0, func(ord []int) {
		permCount++
		perm := make([]signalEditGraphEdge, len(ord))
		for i, idx := range ord {
			perm[i] = w3IsoEdges[idx]
		}
		got, _ := resolveSignalEditBackfillGraph(w3IsoKeys, w3IsoSeeds, nil, perm)
		for i, e := range perm {
			if e.authorKey == "aci:d" && e.targetTS == 400 && e.editTS == 500 && got[i] != 3 {
				t.Fatalf("3-witness isolation perm %v: D(400->500) owner = %d, want 3", ord, got[i])
			}
		}
	})
	if permCount != 720 {
		t.Fatalf("tested %d permutations for 3-witness isolation, want 720", permCount)
	}

	// 2. High-degree shared-phone fixture (Orientation 1): K=200 ACIs sharing
	// phone +1 and E=200 ambiguous phone edges must run linearly and never
	// poison an unrelated historical author's clean ACI edit chain.
	const K = 200
	hdKeys := make([][]string, 0, K+2)
	hdSeeds := make(map[signalEditGraphNodeKey][]int)
	for i := 0; i < K; i++ {
		aci := fmt.Sprintf("aci:%03d", i)
		hdKeys = append(hdKeys, []string{aci, "src:+1"})
		ts := int64(1000 + i)
		hdSeeds[mkNode(aci, ts)] = []int{i}
		hdSeeds[mkNode("src:+1", ts)] = []int{i}
	}
	// Two originals from author 0 and author 1 share T0=5000 on phone +1.
	hdKeys = append(hdKeys, []string{"aci:000", "src:+1"}, []string{"aci:001", "src:+1"})
	hdSeeds[mkNode("src:+1", 5000)] = []int{K, K + 1}
	hdEdges := make([]signalEditGraphEdge, 0, K+2)
	for i := 0; i < K; i++ {
		hdEdges = append(hdEdges, signalEditGraphEdge{
			accountID:    "acc",
			remoteConvID: "conv",
			direction:    MessageDirectionIncoming,
			authorKey:    "src:+1",
			targetTS:     int64(5000 + i),
			editTS:       int64(5001 + i),
		})
	}
	// Unrelated historical author 199 (who also used +1 at ts=1199) edits
	// cleanly onto timestamp 5001 and then 5001 -> 9000 via aci:199.
	hdEdges = append(hdEdges,
		signalEditGraphEdge{accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming, authorKey: "aci:199", targetTS: 1199, editTS: 5001},
		signalEditGraphEdge{accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming, authorKey: "aci:199", targetTS: 5001, editTS: 9000},
	)
	gotHD, expansions := resolveSignalEditBackfillGraph(hdKeys, hdSeeds, nil, hdEdges)
	if expansions > 10*len(hdEdges) {
		t.Fatalf("high-degree orientation 1 edge visits = %d, want <= %d (10*E)", expansions, 10*len(hdEdges))
	}
	for i := 0; i < K; i++ {
		if gotHD[i] != -2 {
			t.Fatalf("ambiguous phone edge %d owner = %d, want -2", i, gotHD[i])
		}
	}
	if gotHD[K] != 199 || gotHD[K+1] != 199 {
		t.Fatalf("unrelated author 199 ACI chain owners = (%d, %d), want (199, 199)", gotHD[K], gotHD[K+1])
	}

	// 2b. High-degree Orientation 2 (P2-9): 1 ACI with K=200 historical phones
	// and E=200 distinct ACI target timestamps must NOT allocate any K*E table
	// and must run linearly with every edge uniquely owned.
	hd2Keys := make([][]string, 0, K)
	hd2Seeds := make(map[signalEditGraphNodeKey][]int)
	hd2Edges := make([]signalEditGraphEdge, 0, K)
	for i := 0; i < K; i++ {
		phone := fmt.Sprintf("src:+1555%04d", i)
		hd2Keys = append(hd2Keys, []string{"aci:000", phone})
		ts := int64(2000 + i)
		hd2Seeds[mkNode("aci:000", ts)] = []int{i}
		hd2Seeds[mkNode(phone, ts)] = []int{i}
		hd2Edges = append(hd2Edges, signalEditGraphEdge{
			accountID:    "acc",
			remoteConvID: "conv",
			direction:    MessageDirectionIncoming,
			authorKey:    "aci:000",
			targetTS:     ts,
			editTS:       int64(8000 + i),
		})
	}
	gotHD2, exp2 := resolveSignalEditBackfillGraph(hd2Keys, hd2Seeds, nil, hd2Edges)
	if exp2 > 3*len(hd2Edges) {
		t.Fatalf("high-degree orientation 2 edge visits = %d, want <= %d (3*E)", exp2, 3*len(hd2Edges))
	}
	for i := 0; i < K; i++ {
		if gotHD2[i] != i {
			t.Fatalf("orientation 2 edge %d owner = %d, want %d", i, gotHD2[i], i)
		}
	}

	// 3. Round 75 P1-1: Multi-hop alias convergence (P -> ACI -> P) across
	// permutations must match an uncapped exact reference traversal (marking
	// P(500->600) ambiguous -2).
	mhKeys := [][]string{
		{"aci:a", "src:+1"}, // 0: 100
		{"aci:b", "src:+1"}, // 1: 110
		{"aci:c", "src:+1"}, // 2: 120
		{"aci:c", "src:+2"}, // 3: 130
		{"aci:c", "src:+2"}, // 4: 140
		{"aci:d", "src:+1"}, // 5: 150
	}
	mhSeeds := map[signalEditGraphNodeKey][]int{
		mkNode("aci:a", 100):  {0},
		mkNode("src:+1", 100): {0},
		mkNode("aci:b", 110):  {1},
		mkNode("src:+1", 110): {1},
		mkNode("aci:c", 120):  {2},
		mkNode("src:+1", 120): {2},
		mkNode("aci:c", 130):  {3},
		mkNode("src:+2", 130): {3},
		mkNode("aci:c", 140):  {4},
		mkNode("src:+2", 140): {4},
		mkNode("aci:d", 150):  {5},
		mkNode("src:+1", 150): {5},
	}
	mhEdges := []signalEditGraphEdge{
		{accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming, authorKey: "aci:a", targetTS: 100, editTS: 300},
		{accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming, authorKey: "aci:b", targetTS: 110, editTS: 300},
		{accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming, authorKey: "aci:c", targetTS: 120, editTS: 300},
		{accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming, authorKey: "aci:c", targetTS: 130, editTS: 400},
		{accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming, authorKey: "aci:c", targetTS: 140, editTS: 400},
		{accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming, authorKey: "aci:d", targetTS: 150, editTS: 500},
		{accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming, authorKey: "src:+1", targetTS: 300, editTS: 400},
		{accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming, authorKey: "aci:c", targetTS: 400, editTS: 500},
		{accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming, authorKey: "src:+1", targetTS: 500, editTS: 600},
	}
	wantMH := []int{0, 1, 2, 3, 4, 5, -2, -2, -2}
	permute([]int{0, 1, 2}, 0, func(first3 []int) {
		for _, tail := range [][]int{{3, 4, 5, 6, 7, 8}, {8, 7, 6, 5, 4, 3}} {
			ord := append(append([]int(nil), first3...), tail...)
			perm := make([]signalEditGraphEdge, len(ord))
			for i, idx := range ord {
				perm[i] = mhEdges[idx]
			}
			got, _ := resolveSignalEditBackfillGraph(mhKeys, mhSeeds, nil, perm)
			for i, origIdx := range ord {
				if got[i] != wantMH[origIdx] {
					t.Fatalf("multi-hop perm %v edge %d: got %d, want %d", ord, origIdx, got[i], wantMH[origIdx])
				}
			}
		}
	})

	// 4. Round 75 P2-1: Shared phone fan-out (K ACIs -> 3000, K phone edges
	// 3000 -> 4000+i, K ACI edges 4000 -> 5000+i) must stay strictly linear in
	// actual edge visits and resolve every ACI edge uniquely.
	fanKeys := make([][]string, 0, K)
	fanSeeds := make(map[signalEditGraphNodeKey][]int)
	fanEdges := make([]signalEditGraphEdge, 0, 3*K)
	for i := 0; i < K; i++ {
		aci := fmt.Sprintf("aci:%04d", i)
		ts := int64(1000 + i)
		fanKeys = append(fanKeys, []string{aci, "src:+1"})
		fanSeeds[mkNode(aci, ts)] = []int{i}
		fanSeeds[mkNode("src:+1", ts)] = []int{i}
		fanEdges = append(fanEdges, signalEditGraphEdge{
			accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming,
			authorKey: aci, targetTS: ts, editTS: 3000,
		})
	}
	for i := 0; i < K; i++ {
		fanEdges = append(fanEdges, signalEditGraphEdge{
			accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming,
			authorKey: "src:+1", targetTS: 3000, editTS: int64(4000 + i),
		})
	}
	for i := 0; i < K; i++ {
		fanEdges = append(fanEdges, signalEditGraphEdge{
			accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming,
			authorKey: fmt.Sprintf("aci:%04d", i), targetTS: 4000, editTS: int64(5000 + i),
		})
	}
	gotFan, fanWork := resolveSignalEditBackfillGraph(fanKeys, fanSeeds, nil, fanEdges)
	if fanWork > 10*len(fanEdges) {
		t.Fatalf("shared fan-out actual edge visits = %d, want <= %d (10*E)", fanWork, 10*len(fanEdges))
	}
	for i := 0; i < K; i++ {
		if gotFan[2*K+i] != i {
			t.Fatalf("shared fan-out ACI edge %d owner = %d, want %d", i, gotFan[2*K+i], i)
		}
	}

	// 5. Round 76 P2-1: Double-overflow original registration across ALL 720
	// registration orders must retain the 5th original (C, P) and mark
	// C(300->400) ambiguous (-2).
	type origDef struct {
		ts   int64
		keys []string
	}
	dblOrigs := []origDef{
		{100, []string{"aci:a", "src:p"}},
		{100, []string{"aci:b", "src:p"}},
		{100, []string{"aci:c", "src:q"}},
		{100, []string{"aci:c", "src:r"}},
		{100, []string{"aci:c", "src:p"}},
		{120, []string{"aci:c", "src:s"}},
	}
	dblEdges := []signalEditGraphEdge{
		{accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming, authorKey: "src:p", targetTS: 100, editTS: 300},
		{accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming, authorKey: "aci:c", targetTS: 120, editTS: 300},
		{accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming, authorKey: "aci:c", targetTS: 300, editTS: 400},
	}
	dblPermCount := 0
	permute([]int{0, 1, 2, 3, 4, 5}, 0, func(ord []int) {
		dblPermCount++
		keys := make([][]string, len(ord))
		seeds := make(map[signalEditGraphNodeKey][]int)
		ov := make(map[signalEditGraphNodeKey]bool)
		for idx, oi := range ord {
			keys[idx] = dblOrigs[oi].keys
			for _, ak := range dblOrigs[oi].keys {
				nk := mkNode(ak, dblOrigs[oi].ts)
				seeds[nk] = append(seeds[nk], idx)
				if len(seeds[nk]) > 2 {
					ov[nk] = true
				}
			}
		}
		got, _ := resolveSignalEditBackfillGraph(keys, seeds, ov, dblEdges)
		if got[2] != -2 {
			t.Fatalf("double-overflow perm %v: C(300->400) owner = %d, want -2", ord, got[2])
		}
	})
	if dblPermCount != 720 {
		t.Fatalf("tested %d double-overflow permutations, want 720", dblPermCount)
	}

	// 6. Round 76 P2-2: Shared-timestamp isolation across K=200 independent
	// authors sharing ts=3000 with an overflowing 3-witness phone component:
	// ZERO independent chains suppressed and strictly linear edge visits.
	isoKeys := [][]string{
		{"aci:a", "src:p"},
		{"aci:b", "src:p"},
		{"aci:c", "src:p"},
	}
	isoSeeds := map[signalEditGraphNodeKey][]int{
		mkNode("aci:a", 100): {0}, mkNode("src:p", 100): {0},
		mkNode("aci:b", 110): {1}, mkNode("src:p", 110): {1},
		mkNode("aci:c", 120): {2}, mkNode("src:p", 120): {2},
	}
	isoEdges := []signalEditGraphEdge{
		{accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming, authorKey: "aci:a", targetTS: 100, editTS: 3000},
		{accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming, authorKey: "aci:b", targetTS: 110, editTS: 3000},
		{accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming, authorKey: "aci:c", targetTS: 120, editTS: 3000},
		{accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming, authorKey: "src:p", targetTS: 3000, editTS: 3500},
	}
	for i := 0; i < K; i++ {
		oIdx := 3 + i
		aciU := fmt.Sprintf("aci:u%04d", i)
		phoneU := fmt.Sprintf("src:u%04d", i)
		tsU := int64(1000 + i)
		isoKeys = append(isoKeys, []string{aciU, phoneU})
		isoSeeds[mkNode(aciU, tsU)] = []int{oIdx}
		isoSeeds[mkNode(phoneU, tsU)] = []int{oIdx}
		isoEdges = append(isoEdges,
			signalEditGraphEdge{accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming, authorKey: aciU, targetTS: tsU, editTS: 3000},
			signalEditGraphEdge{accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming, authorKey: aciU, targetTS: 3000, editTS: int64(5000 + i)},
		)
	}
	gotIso, isoWork := resolveSignalEditBackfillGraph(isoKeys, isoSeeds, nil, isoEdges)
	if isoWork > 5*len(isoEdges) {
		t.Fatalf("shared-ts isolation work = %d, want <= %d (5*E)", isoWork, 5*len(isoEdges))
	}
	for i := 0; i < K; i++ {
		if gotIso[4+2*i+1] != 3+i {
			t.Fatalf("shared-ts independent chain %d suppressed: got %d, want %d", i, gotIso[4+2*i+1], 3+i)
		}
	}

	// 7. Round 77 P2-11 (Case A): 4 originals sharing phone P with A,B,C
	// converging at 300, P editing 300->400, D editing 130->400 followed by
	// 71 consecutive D-only edits. All 71 D-only edits must stay uniquely owned
	// by D (index 3) with linear work.
	chainKeys := [][]string{
		{"aci:a", "src:p"},
		{"aci:b", "src:p"},
		{"aci:c", "src:p"},
		{"aci:d", "src:p"},
	}
	chainSeeds := make(map[signalEditGraphNodeKey][]int)
	chainOv := make(map[signalEditGraphNodeKey]bool)
	for o, ts := range []int64{100, 110, 120, 130} {
		appendSignalEditBackfillOriginal(chainSeeds, chainOv, "acc", "conv", MessageDirectionIncoming, ts, chainKeys[o], o)
	}
	chainEdges := []signalEditGraphEdge{
		{accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming, authorKey: "aci:a", targetTS: 100, editTS: 300},
		{accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming, authorKey: "aci:b", targetTS: 110, editTS: 300},
		{accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming, authorKey: "aci:c", targetTS: 120, editTS: 300},
		{accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming, authorKey: "src:p", targetTS: 300, editTS: 400},
		{accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming, authorKey: "aci:d", targetTS: 130, editTS: 400},
	}
	for step := 0; step < 71; step++ {
		chainEdges = append(chainEdges, signalEditGraphEdge{
			accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming,
			authorKey: "aci:d", targetTS: int64(400 + step), editTS: int64(401 + step),
		})
	}
	gotChain, chainWork := resolveSignalEditBackfillGraph(chainKeys, chainSeeds, chainOv, chainEdges)
	if chainWork > 8*len(chainEdges) {
		t.Fatalf("71-edit shared-phone chain work = %d, want <= %d (8*E)", chainWork, 8*len(chainEdges))
	}
	for step := 0; step < 71; step++ {
		if gotChain[5+step] != 3 {
			t.Fatalf("71-edit chain step %d owner = %d, want 3", step, gotChain[5+step])
		}
	}

	// 8. Round 77 P2-11 (Case B): Scaled K=200 independent ACI chains sharing
	// historical phone P reaching overflowed ts=400. ZERO final edits may be
	// suppressed and total work must stay strictly linear.
	spKeys := [][]string{
		{"aci:a", "src:p"},
		{"aci:b", "src:p"},
		{"aci:c", "src:p"},
	}
	spSeeds := make(map[signalEditGraphNodeKey][]int)
	spOv := make(map[signalEditGraphNodeKey]bool)
	for o, ts := range []int64{100, 110, 120} {
		appendSignalEditBackfillOriginal(spSeeds, spOv, "acc", "conv", MessageDirectionIncoming, ts, spKeys[o], o)
	}
	spEdges := []signalEditGraphEdge{
		{accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming, authorKey: "aci:a", targetTS: 100, editTS: 300},
		{accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming, authorKey: "aci:b", targetTS: 110, editTS: 300},
		{accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming, authorKey: "aci:c", targetTS: 120, editTS: 300},
		{accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming, authorKey: "src:p", targetTS: 300, editTS: 400},
	}
	for i := 0; i < K; i++ {
		oIdx := 3 + i
		di := fmt.Sprintf("aci:d%04d", i)
		ts := int64(1000 + i)
		aks := []string{di, "src:p"}
		spKeys = append(spKeys, aks)
		appendSignalEditBackfillOriginal(spSeeds, spOv, "acc", "conv", MessageDirectionIncoming, ts, aks, oIdx)
		spEdges = append(spEdges,
			signalEditGraphEdge{accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming, authorKey: di, targetTS: ts, editTS: 400},
			signalEditGraphEdge{accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming, authorKey: di, targetTS: 400, editTS: int64(5000 + i)},
		)
	}
	gotSP, spWork := resolveSignalEditBackfillGraph(spKeys, spSeeds, spOv, spEdges)
	if spWork > 8*len(spEdges) {
		t.Fatalf("scaled shared-phone work = %d, want <= %d (8*E)", spWork, 8*len(spEdges))
	}
	for i := 0; i < K; i++ {
		if gotSP[4+2*i+1] != 3+i {
			t.Fatalf("scaled shared-phone chain %d suppressed: got %d, want %d", i, gotSP[4+2*i+1], 3+i)
		}
	}

	// 9. Round 77 P2-12: Registering K=400 colliding originals on one (key, ts)
	// via appendSignalEditBackfillOriginal must do O(K) work, not K(K-1)/2.
	const regK = 400
	regSeeds := make(map[signalEditGraphNodeKey][]int)
	regOv := make(map[signalEditGraphNodeKey]bool)
	totalRegWork := 0
	for i := 0; i < regK; i++ {
		_, w := appendSignalEditBackfillOriginal(
			regSeeds,
			regOv,
			"acc",
			"conv",
			MessageDirectionIncoming,
			777,
			[]string{"src:p", "src:p"},
			i,
		)
		totalRegWork += w
	}
	if totalRegWork > 3*regK {
		t.Fatalf("registration work for %d colliding originals = %d, want <= %d", regK, totalRegWork, 3*regK)
	}
	if gotLen := len(regSeeds[mkNode("src:p", 777)]); gotLen != regK {
		t.Fatalf("registered colliding originals = %d, want %d", gotLen, regK)
	}

	// 10. Round 78 P2-7 + P2-8: Shared phone funnel (P: 1000+i -> 3000,
	// P: 3000 -> 4000, A_i: 4000 -> 5000+i) in BOTH forward and reversed edge
	// orders must identify all K=200 final edits uniquely with linear work.
	funnelKeys := make([][]string, K)
	funnelSeeds := make(map[signalEditGraphNodeKey][]int)
	funnelOv := make(map[signalEditGraphNodeKey]bool)
	funnelEdges := make([]signalEditGraphEdge, 0, 2*K+1)
	for i := 0; i < K; i++ {
		ai := fmt.Sprintf("aci:f%04d", i)
		ts := int64(1000 + i)
		aks := []string{ai, "src:p"}
		funnelKeys[i] = aks
		appendSignalEditBackfillOriginal(funnelSeeds, funnelOv, "acc", "conv", MessageDirectionIncoming, ts, aks, i)
		funnelEdges = append(funnelEdges, signalEditGraphEdge{
			accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming,
			authorKey: "src:p", targetTS: ts, editTS: 3000,
		})
	}
	funnelEdges = append(funnelEdges, signalEditGraphEdge{
		accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming,
		authorKey: "src:p", targetTS: 3000, editTS: 4000,
	})
	for i := 0; i < K; i++ {
		funnelEdges = append(funnelEdges, signalEditGraphEdge{
			accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming,
			authorKey: fmt.Sprintf("aci:f%04d", i), targetTS: 4000, editTS: int64(5000 + i),
		})
	}
	gotFunnelFwd, fwWork := resolveSignalEditBackfillGraph(funnelKeys, funnelSeeds, funnelOv, funnelEdges)
	if fwWork > 6*len(funnelEdges) {
		t.Fatalf("shared-phone funnel (fwd) work = %d, want <= %d", fwWork, 6*len(funnelEdges))
	}
	for i := 0; i < K; i++ {
		if gotFunnelFwd[K+1+i] != i {
			t.Fatalf("shared-phone funnel (fwd) edge %d owner = %d, want %d", i, gotFunnelFwd[K+1+i], i)
		}
	}
	revFunnel := make([]signalEditGraphEdge, len(funnelEdges))
	for i := range funnelEdges {
		revFunnel[len(funnelEdges)-1-i] = funnelEdges[i]
	}
	gotFunnelRev, revWork := resolveSignalEditBackfillGraph(funnelKeys, funnelSeeds, funnelOv, revFunnel)
	if revWork > 6*len(revFunnel) {
		t.Fatalf("shared-phone funnel (rev) work = %d, want <= %d", revWork, 6*len(revFunnel))
	}
	for i := 0; i < K; i++ {
		if gotFunnelRev[K-1-i] != i {
			t.Fatalf("shared-phone funnel (rev) edge %d owner = %d, want %d", i, gotFunnelRev[K-1-i], i)
		}
	}

	// 11. Round 78 P2-7 (non-increasing edge isolation): Adding an unrelated
	// non-increasing edge A:100->99 must NOT suppress any of 72 consecutive
	// D-only edits.
	nonIncEdges := append([]signalEditGraphEdge{
		{accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming, authorKey: "aci:a", targetTS: 100, editTS: 99},
	}, chainEdges...)
	nonIncEdges = append(nonIncEdges, signalEditGraphEdge{
		accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming,
		authorKey: "aci:d", targetTS: 471, editTS: 472,
	})
	gotNonInc, nonIncWork := resolveSignalEditBackfillGraph(chainKeys, chainSeeds, chainOv, nonIncEdges)
	if nonIncWork > 10*len(nonIncEdges) {
		t.Fatalf("non-increasing 72-edit chain work = %d, want <= %d", nonIncWork, 10*len(nonIncEdges))
	}
	for step := 0; step < 72; step++ {
		if gotNonInc[6+step] != 3 {
			t.Fatalf("non-increasing 72-edit chain step %d owner = %d, want 3", step, gotNonInc[6+step])
		}
	}

	// 12. Round 79 P2-4: High-candidate (>8 active originals for D) component
	// with an unrelated non-increasing edge A:100->99 and a 200-edit D chain
	// must resolve all 200 D edits uniquely in BOTH forward and reversed order.
	hcKeys := [][]string{
		{"aci:a", "src:p"},
		{"aci:b", "src:p"},
		{"aci:c", "src:p"},
		{"aci:d", "src:p"},
	}
	hcSeeds := make(map[signalEditGraphNodeKey][]int)
	hcOv := make(map[signalEditGraphNodeKey]bool)
	for o, ts := range []int64{100, 110, 120, 130} {
		appendSignalEditBackfillOriginal(hcSeeds, hcOv, "acc", "conv", MessageDirectionIncoming, ts, hcKeys[o], o)
	}
	for i := 0; i < 8; i++ {
		oIdx := 4 + i
		hcKeys = append(hcKeys, []string{"aci:d", "src:p"})
		appendSignalEditBackfillOriginal(hcSeeds, hcOv, "acc", "conv", MessageDirectionIncoming, int64(140+i), hcKeys[oIdx], oIdx)
	}
	hcEdges := []signalEditGraphEdge{
		{accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming, authorKey: "aci:a", targetTS: 100, editTS: 99},
		{accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming, authorKey: "aci:a", targetTS: 100, editTS: 300},
		{accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming, authorKey: "aci:b", targetTS: 110, editTS: 300},
		{accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming, authorKey: "aci:c", targetTS: 120, editTS: 300},
		{accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming, authorKey: "src:p", targetTS: 300, editTS: 400},
		{accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming, authorKey: "aci:d", targetTS: 130, editTS: 400},
	}
	for i := 0; i < 8; i++ {
		hcEdges = append(hcEdges, signalEditGraphEdge{
			accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming,
			authorKey: "aci:d", targetTS: int64(140 + i), editTS: int64(10000 + i),
		})
	}
	const hcChainLen = 200
	for j := 0; j < hcChainLen; j++ {
		hcEdges = append(hcEdges, signalEditGraphEdge{
			accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming,
			authorKey: "aci:d", targetTS: int64(400 + j), editTS: int64(401 + j),
		})
	}
	gotHCFwd, hcFwdWork := resolveSignalEditBackfillGraph(hcKeys, hcSeeds, hcOv, hcEdges)
	if hcFwdWork > 8*len(hcEdges) {
		t.Fatalf("high-candidate non-inc (fwd) work = %d, want <= %d", hcFwdWork, 8*len(hcEdges))
	}
	for j := 0; j < hcChainLen; j++ {
		if gotHCFwd[14+j] != 3 {
			t.Fatalf("high-candidate non-inc (fwd) step %d owner = %d, want 3", j, gotHCFwd[14+j])
		}
	}
	revHCEdges := make([]signalEditGraphEdge, len(hcEdges))
	for i := range hcEdges {
		revHCEdges[len(hcEdges)-1-i] = hcEdges[i]
	}
	gotHCRev, hcRevWork := resolveSignalEditBackfillGraph(hcKeys, hcSeeds, hcOv, revHCEdges)
	if hcRevWork > 8*len(revHCEdges) {
		t.Fatalf("high-candidate non-inc (rev) work = %d, want <= %d", hcRevWork, 8*len(revHCEdges))
	}
	for j := 0; j < hcChainLen; j++ {
		if gotHCRev[hcChainLen-1-j] != 3 {
			t.Fatalf("high-candidate non-inc (rev) step %d owner = %d, want 3", j, gotHCRev[hcChainLen-1-j])
		}
	}

	// 13. Round 79 P2-5: Branched shared P chain (terminal branches on every
	// internal vertex) AND diamond shared P chain (non-terminal parallel
	// branches) must both stay strictly linear with exact ownership.
	brKeys := make([][]string, K)
	brSeeds := make(map[signalEditGraphNodeKey][]int)
	brOv := make(map[signalEditGraphNodeKey]bool)
	brEdges := make([]signalEditGraphEdge, 0, 4*K+1)
	for i := 0; i < K; i++ {
		ai := fmt.Sprintf("aci:br%04d", i)
		ts := int64(1000 + i)
		aks := []string{ai, "src:p"}
		brKeys[i] = aks
		appendSignalEditBackfillOriginal(brSeeds, brOv, "acc", "conv", MessageDirectionIncoming, ts, aks, i)
		brEdges = append(brEdges, signalEditGraphEdge{
			accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming,
			authorKey: "src:p", targetTS: ts, editTS: 3000,
		})
	}
	for i := 0; i < K; i++ {
		brEdges = append(brEdges,
			signalEditGraphEdge{accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming, authorKey: "src:p", targetTS: int64(3000 + i), editTS: int64(3001 + i)},
			signalEditGraphEdge{accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming, authorKey: "src:p", targetTS: int64(3000 + i), editTS: int64(6000 + i)},
		)
	}
	brEdges = append(brEdges, signalEditGraphEdge{
		accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming,
		authorKey: "src:p", targetTS: int64(3000 + K), editTS: 4000,
	})
	for i := 0; i < K; i++ {
		brEdges = append(brEdges, signalEditGraphEdge{
			accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming,
			authorKey: fmt.Sprintf("aci:br%04d", i), targetTS: 4000, editTS: int64(5000 + i),
		})
	}
	gotBr, brWork := resolveSignalEditBackfillGraph(brKeys, brSeeds, brOv, brEdges)
	if brWork > 8*len(brEdges) {
		t.Fatalf("branched shared P chain work = %d, want <= %d", brWork, 8*len(brEdges))
	}
	for i := 0; i < K; i++ {
		if gotBr[3*K+1+i] != i {
			t.Fatalf("branched shared P chain exit %d owner = %d, want %d", i, gotBr[3*K+1+i], i)
		}
	}
	// Diamond variant: connect every 6000+i back into 3001+i (non-terminal).
	diaEdges := make([]signalEditGraphEdge, len(brEdges), len(brEdges)+K)
	copy(diaEdges, brEdges)
	for i := 0; i < K; i++ {
		diaEdges = append(diaEdges, signalEditGraphEdge{
			accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming,
			authorKey: "src:p", targetTS: int64(6000 + i), editTS: int64(3001 + i),
		})
	}
	gotDia, diaWork := resolveSignalEditBackfillGraph(brKeys, brSeeds, brOv, diaEdges)
	if diaWork > 10*len(diaEdges) {
		t.Fatalf("diamond shared P chain work = %d, want <= %d", diaWork, 10*len(diaEdges))
	}
	for i := 0; i < K; i++ {
		if gotDia[3*K+1+i] != i {
			t.Fatalf("diamond shared P chain exit %d owner = %d, want %d", i, gotDia[3*K+1+i], i)
		}
	}

	// 14. Round 80 P2-4: 200 ACIs sharing P with 9 active originals per ACI
	// (1 entering a 2,000-edge shared P chain + 8 independent ACI edits) AND
	// the harder variant where all 9 originals reach separate suspects and
	// exit at distinct points on the shared P chain must resolve every exit
	// uniquely in linear work in both forward and reversed edge orders.
	const p24ACIs = 200
	const p24ChainLen = 2000
	p24Keys := make([][]string, 0, p24ACIs*9)
	p24Seeds := make(map[signalEditGraphNodeKey][]int)
	p24Ov := make(map[signalEditGraphNodeKey]bool)
	p24Edges := make([]signalEditGraphEdge, 0, p24ACIs*9+p24ChainLen+p24ACIs)
	for i := 0; i < p24ACIs; i++ {
		ai := fmt.Sprintf("aci:p24_%04d", i)
		base := int64(10000 + i*20)
		o0 := len(p24Keys)
		aks := []string{ai, "src:p24"}
		p24Keys = append(p24Keys, aks)
		appendSignalEditBackfillOriginal(p24Seeds, p24Ov, "acc", "conv", MessageDirectionIncoming, base, aks, o0)
		p24Edges = append(p24Edges, signalEditGraphEdge{
			accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming,
			authorKey: "src:p24", targetTS: base, editTS: 3000,
		})
		for j := 1; j < 9; j++ {
			oj := len(p24Keys)
			p24Keys = append(p24Keys, aks)
			appendSignalEditBackfillOriginal(p24Seeds, p24Ov, "acc", "conv", MessageDirectionIncoming, base+int64(j), aks, oj)
			p24Edges = append(p24Edges, signalEditGraphEdge{
				accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming,
				authorKey: ai, targetTS: base + int64(j), editTS: int64(20000 + i*20 + j),
			})
		}
	}
	for step := 0; step < p24ChainLen; step++ {
		p24Edges = append(p24Edges, signalEditGraphEdge{
			accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming,
			authorKey: "src:p24", targetTS: int64(3000 + step), editTS: int64(3001 + step),
		})
	}
	p24ExitStart := len(p24Edges)
	for i := 0; i < p24ACIs; i++ {
		p24Edges = append(p24Edges, signalEditGraphEdge{
			accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming,
			authorKey: fmt.Sprintf("aci:p24_%04d", i), targetTS: int64(3000 + p24ChainLen), editTS: int64(6000 + i),
		})
	}
	gotP24Fwd, p24FwdWork := resolveSignalEditBackfillGraph(p24Keys, p24Seeds, p24Ov, p24Edges)
	if p24FwdWork > 8*len(p24Edges) {
		t.Fatalf("R80 P2-4 (fwd) work = %d, want <= %d", p24FwdWork, 8*len(p24Edges))
	}
	for i := 0; i < p24ACIs; i++ {
		if gotP24Fwd[p24ExitStart+i] != i*9 {
			t.Fatalf("R80 P2-4 (fwd) exit %d owner = %d, want %d", i, gotP24Fwd[p24ExitStart+i], i*9)
		}
	}
	revP24 := make([]signalEditGraphEdge, len(p24Edges))
	for i := range p24Edges {
		revP24[len(p24Edges)-1-i] = p24Edges[i]
	}
	gotP24Rev, p24RevWork := resolveSignalEditBackfillGraph(p24Keys, p24Seeds, p24Ov, revP24)
	if p24RevWork > 8*len(revP24) {
		t.Fatalf("R80 P2-4 (rev) work = %d, want <= %d", p24RevWork, 8*len(revP24))
	}
	for i := 0; i < p24ACIs; i++ {
		revIdx := len(p24Edges) - 1 - (p24ExitStart + i)
		if gotP24Rev[revIdx] != i*9 {
			t.Fatalf("R80 P2-4 (rev) exit %d owner = %d, want %d", i, gotP24Rev[revIdx], i*9)
		}
	}

	// 15. Round 80 P2-5: Reversed historical fan-out with K dead-end branches
	// must stay linear after materializing live adjacency slices.
	p25Keys := make([][]string, K)
	p25Seeds := make(map[signalEditGraphNodeKey][]int)
	p25Ov := make(map[signalEditGraphNodeKey]bool)
	p25Edges := make([]signalEditGraphEdge, 0, 3*K)
	for i := 0; i < K; i++ {
		ai := fmt.Sprintf("aci:p25_%04d", i)
		ts := int64(1000 + i)
		aks := []string{ai, "src:p25"}
		p25Keys[i] = aks
		appendSignalEditBackfillOriginal(p25Seeds, p25Ov, "acc", "conv", MessageDirectionIncoming, ts, aks, i)
		p25Edges = append(p25Edges,
			signalEditGraphEdge{accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming, authorKey: "src:p25", targetTS: ts, editTS: 3000},
			signalEditGraphEdge{accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming, authorKey: "src:p25", targetTS: 3000, editTS: int64(4000 + i)},
			signalEditGraphEdge{accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming, authorKey: ai, targetTS: 3000, editTS: int64(5000 + i)},
		)
	}
	revP25 := make([]signalEditGraphEdge, len(p25Edges))
	for i := range p25Edges {
		revP25[len(p25Edges)-1-i] = p25Edges[i]
	}
	gotP25Rev, p25RevWork := resolveSignalEditBackfillGraph(p25Keys, p25Seeds, p25Ov, revP25)
	if p25RevWork > 8*len(revP25) {
		t.Fatalf("R80 P2-5 reversed fan-out work = %d, want <= %d", p25RevWork, 8*len(revP25))
	}
	for i := 0; i < K; i++ {
		exitRevIdx := len(p25Edges) - 1 - (3*i + 2)
		if gotP25Rev[exitRevIdx] != i {
			t.Fatalf("R80 P2-5 reversed fan-out exit %d owner = %d, want %d", i, gotP25Rev[exitRevIdx], i)
		}
	}

	// 16. Round 80 P2-6: Shared P chain and diamond with DISTINCT exit
	// timestamps per vertex (defeating exact-target sharedBwdReach and
	// mixed-key chain compression) must stay linear via sharedFwdReach.
	p26Keys := make([][]string, K)
	p26Seeds := make(map[signalEditGraphNodeKey][]int)
	p26Ov := make(map[signalEditGraphNodeKey]bool)
	p26ChainEdges := make([]signalEditGraphEdge, 0, 3*K)
	for i := 0; i < K; i++ {
		ai := fmt.Sprintf("aci:p26_%04d", i)
		ts := int64(1000 + i)
		aks := []string{ai, "src:p26"}
		p26Keys[i] = aks
		appendSignalEditBackfillOriginal(p26Seeds, p26Ov, "acc", "conv", MessageDirectionIncoming, ts, aks, i)
		p26ChainEdges = append(p26ChainEdges,
			signalEditGraphEdge{accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming, authorKey: "src:p26", targetTS: ts, editTS: 3000},
			signalEditGraphEdge{accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming, authorKey: "src:p26", targetTS: int64(3000 + i), editTS: int64(3001 + i)},
			signalEditGraphEdge{accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming, authorKey: ai, targetTS: int64(3001 + i), editTS: int64(5000 + i)},
		)
	}
	gotP26Chain, p26ChainWork := resolveSignalEditBackfillGraph(p26Keys, p26Seeds, p26Ov, p26ChainEdges)
	if p26ChainWork > 10*len(p26ChainEdges) {
		t.Fatalf("R80 P2-6 distinct-exit chain work = %d, want <= %d", p26ChainWork, 10*len(p26ChainEdges))
	}
	for i := 0; i < K; i++ {
		if gotP26Chain[3*i+2] != i {
			t.Fatalf("R80 P2-6 distinct-exit chain exit %d owner = %d, want %d", i, gotP26Chain[3*i+2], i)
		}
	}
	p26DiaEdges := make([]signalEditGraphEdge, 0, 6*K)
	for i := 0; i < K; i++ {
		p26DiaEdges = append(p26DiaEdges, signalEditGraphEdge{
			accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming,
			authorKey: "src:p26", targetTS: int64(1000 + i), editTS: 3000,
		})
	}
	for i := 0; i < K; i++ {
		base := int64(3000 + 3*i)
		p26DiaEdges = append(p26DiaEdges,
			signalEditGraphEdge{accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming, authorKey: "src:p26", targetTS: base, editTS: base + 1},
			signalEditGraphEdge{accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming, authorKey: "src:p26", targetTS: base, editTS: base + 2},
			signalEditGraphEdge{accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming, authorKey: "src:p26", targetTS: base + 1, editTS: base + 3},
			signalEditGraphEdge{accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming, authorKey: "src:p26", targetTS: base + 2, editTS: base + 3},
			signalEditGraphEdge{accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming, authorKey: fmt.Sprintf("aci:p26_%04d", i), targetTS: base + 3, editTS: int64(20000 + i)},
		)
	}
	gotP26Dia, p26DiaWork := resolveSignalEditBackfillGraph(p26Keys, p26Seeds, p26Ov, p26DiaEdges)
	if p26DiaWork > 10*len(p26DiaEdges) {
		t.Fatalf("R80 P2-6 distinct-exit diamond work = %d, want <= %d", p26DiaWork, 10*len(p26DiaEdges))
	}
	for i := 0; i < K; i++ {
		if gotP26Dia[K+5*i+4] != i {
			t.Fatalf("R80 P2-6 distinct-exit diamond exit %d owner = %d, want %d", i, gotP26Dia[K+5*i+4], i)
		}
	}

	// 17. Round 81 P2-6: 200 ACIs sharing P with 9 originals each, 2,000-edge
	// P chain + 1,000 shortcuts + separate suspect on Z must resolve every
	// exit uniquely in both forward and reversed edge orders.
	const r81ACIs = 200
	r81Keys := make([][]string, 0, r81ACIs*9+1)
	r81Seeds := make(map[signalEditGraphNodeKey][]int)
	r81Ov := make(map[signalEditGraphNodeKey]bool)
	r81Edges := make([]signalEditGraphEdge, 0, r81ACIs*9+3202)
	for i := 0; i < r81ACIs; i++ {
		ai := fmt.Sprintf("aci:r81_%04d", i)
		aks := []string{ai, "src:r81p"}
		for j := 0; j < 9; j++ {
			o := len(r81Keys)
			ts := int64(1 + 9*i + j)
			r81Keys = append(r81Keys, aks)
			appendSignalEditBackfillOriginal(r81Seeds, r81Ov, "acc", "conv", MessageDirectionIncoming, ts, aks, o)
			dst := int64(6000)
			if j == 0 {
				dst = 3000
			}
			r81Edges = append(r81Edges, signalEditGraphEdge{
				accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming,
				authorKey: ai, targetTS: ts, editTS: dst,
			})
		}
	}
	for step := 0; step < 2000; step++ {
		r81Edges = append(r81Edges, signalEditGraphEdge{
			accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming,
			authorKey: "src:r81p", targetTS: int64(3000 + step), editTS: int64(3001 + step),
		})
	}
	for k := 0; k < 1000; k++ {
		r81Edges = append(r81Edges, signalEditGraphEdge{
			accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming,
			authorKey: "src:r81p", targetTS: int64(3000 + 2*k), editTS: int64(3002 + 2*k),
		})
	}
	zOrig := len(r81Keys)
	zKeys := []string{"aci:r81z", "src:r81p"}
	r81Keys = append(r81Keys, zKeys)
	appendSignalEditBackfillOriginal(r81Seeds, r81Ov, "acc", "conv", MessageDirectionIncoming, 2900, zKeys, zOrig)
	r81Edges = append(r81Edges,
		signalEditGraphEdge{accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming, authorKey: "src:r81p", targetTS: 3001, editTS: 6000},
		signalEditGraphEdge{accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming, authorKey: "aci:r81z", targetTS: 6000, editTS: 7000},
	)
	r81ExitStart := len(r81Edges)
	for i := 0; i < r81ACIs; i++ {
		r81Edges = append(r81Edges, signalEditGraphEdge{
			accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming,
			authorKey: fmt.Sprintf("aci:r81_%04d", i), targetTS: int64(5000 - i), editTS: int64(8000 + i),
		})
	}
	gotR81Fwd, r81FwdWork := resolveSignalEditBackfillGraph(r81Keys, r81Seeds, r81Ov, r81Edges)
	if r81FwdWork > 10*len(r81Edges) {
		t.Fatalf("R81 P2-6 shortcuts (fwd) work = %d, want <= %d", r81FwdWork, 10*len(r81Edges))
	}
	for i := 0; i < r81ACIs; i++ {
		if gotR81Fwd[r81ExitStart+i] != i*9 {
			t.Fatalf("R81 P2-6 shortcuts (fwd) exit %d owner = %d, want %d", i, gotR81Fwd[r81ExitStart+i], i*9)
		}
	}
	revR81 := make([]signalEditGraphEdge, len(r81Edges))
	for i := range r81Edges {
		revR81[len(r81Edges)-1-i] = r81Edges[i]
	}
	gotR81Rev, r81RevWork := resolveSignalEditBackfillGraph(r81Keys, r81Seeds, r81Ov, revR81)
	if r81RevWork > 10*len(revR81) {
		t.Fatalf("R81 P2-6 shortcuts (rev) work = %d, want <= %d", r81RevWork, 10*len(revR81))
	}
	for i := 0; i < r81ACIs; i++ {
		revIdx := len(r81Edges) - 1 - (r81ExitStart + i)
		if gotR81Rev[revIdx] != i*9 {
			t.Fatalf("R81 P2-6 shortcuts (rev) exit %d owner = %d, want %d", i, gotR81Rev[revIdx], i*9)
		}
	}

	// 18. Round 81 P2-7: Distinct-exit shared P chain entered via ACI edges
	// must trigger sharedFwdReach via component-wide incoming degree.
	r81P7Keys := make([][]string, K)
	r81P7Seeds := make(map[signalEditGraphNodeKey][]int)
	r81P7Ov := make(map[signalEditGraphNodeKey]bool)
	r81P7Edges := make([]signalEditGraphEdge, 0, 3*K)
	for i := 0; i < K; i++ {
		ai := fmt.Sprintf("aci:r81p7_%04d", i)
		ts := int64(1000 + i)
		aks := []string{ai, "src:r81p7"}
		r81P7Keys[i] = aks
		appendSignalEditBackfillOriginal(r81P7Seeds, r81P7Ov, "acc", "conv", MessageDirectionIncoming, ts, aks, i)
		r81P7Edges = append(r81P7Edges,
			signalEditGraphEdge{accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming, authorKey: ai, targetTS: ts, editTS: 3000},
			signalEditGraphEdge{accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming, authorKey: "src:r81p7", targetTS: int64(3000 + i), editTS: int64(3001 + i)},
			signalEditGraphEdge{accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming, authorKey: ai, targetTS: int64(3001 + i), editTS: int64(5000 + i)},
		)
	}
	gotR81P7, r81P7Work := resolveSignalEditBackfillGraph(r81P7Keys, r81P7Seeds, r81P7Ov, r81P7Edges)
	if r81P7Work > 10*len(r81P7Edges) {
		t.Fatalf("R81 P2-7 ACI-entry distinct-exit work = %d, want <= %d", r81P7Work, 10*len(r81P7Edges))
	}
	for i := 0; i < K; i++ {
		if gotR81P7[3*i+2] != i {
			t.Fatalf("R81 P2-7 ACI-entry exit %d owner = %d, want %d", i, gotR81P7[3*i+2], i)
		}
	}

	// 19. Round 81 P2-8: Cyclic pure-incoming component with K branches must
	// contract in strictly linear O(N+E) work without re-walking the cycle.
	r81P8Keys := make([][]string, 3)
	r81P8Seeds := make(map[signalEditGraphNodeKey][]int)
	r81P8Ov := make(map[signalEditGraphNodeKey]bool)
	r81P8Edges := make([]signalEditGraphEdge, 0, 4+3*K)
	for i := 0; i < 3; i++ {
		ai := fmt.Sprintf("aci:r81p8_%d", i)
		aks := []string{ai, "src:r81p8"}
		r81P8Keys[i] = aks
		appendSignalEditBackfillOriginal(r81P8Seeds, r81P8Ov, "acc", "conv", MessageDirectionIncoming, int64(100+i), aks, i)
		r81P8Edges = append(r81P8Edges, signalEditGraphEdge{
			accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming,
			authorKey: "src:r81p8", targetTS: int64(100 + i), editTS: 500,
		})
	}
	r81P8Edges = append(r81P8Edges, signalEditGraphEdge{
		accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming,
		authorKey: "aci:r81p8_0", targetTS: 500, editTS: 600,
	})
	for i := 0; i < K; i++ {
		r81P8Edges = append(r81P8Edges, signalEditGraphEdge{
			accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming,
			authorKey: "src:r81p8", targetTS: int64(10000 + i), editTS: int64(10000 + (i+1)%K),
		})
	}
	for i := 0; i < K; i++ {
		r81P8Edges = append(r81P8Edges,
			signalEditGraphEdge{accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming, authorKey: "src:r81p8", targetTS: 10000, editTS: int64(20000 + i)},
			signalEditGraphEdge{accountID: "acc", remoteConvID: "conv", direction: MessageDirectionIncoming, authorKey: "aci:r81p8_0", targetTS: int64(20000 + i), editTS: int64(30000 + i)},
		)
	}
	gotR81P8, r81P8Work := resolveSignalEditBackfillGraph(r81P8Keys, r81P8Seeds, r81P8Ov, r81P8Edges)
	if r81P8Work > 10*len(r81P8Edges) {
		t.Fatalf("R81 P2-8 cyclic branches work = %d, want <= %d", r81P8Work, 10*len(r81P8Edges))
	}
	if gotR81P8[3] != 0 {
		t.Fatalf("R81 P2-8 exit owner = %d, want 0", gotR81P8[3])
	}
}
