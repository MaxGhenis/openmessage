package migration

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"runtime"
	"sort"

	"github.com/maxghenis/openmessage/internal/storage/blob"

	_ "modernc.org/sqlite"
)

var targetCountTables = []string{
	"accounts", "devices", "identities", "people", "person_identities",
	"conversations", "conversation_participants", "inbox", "messages",
	"message_attachments", "outbox", "outbox_attachments", "reactions", "reaction_snapshot_fences",
	"read_cursors",
}

const (
	migration0011Checksum = "a0b486411095e4b1960dba219a0eefbafc243363d450875ba93443fcc0e367f3"
	migration0012Checksum = "2036294984a86c2a23ff623678de7b8d6b151874bb8f424344ae6fabd67ad485"
	migration0013Checksum = "42ea31dad26fce1270a77b2ec1e493f3ad8004c7c0599479bd52b41a5349257a"
	migration0014Checksum = "b62a1350768e394853097918b2a741ffef196a512795f729560ea94513f87838"
	migration0015Checksum = "5e9506a90fecb7eb30c251ae82dc46e510c59f0bf0d72442329352ece9725cac"
	migration0016Checksum = "4ce579ca3b7c0b1f02dd36bf30167a8c5143d4eec649864910e1470f599db9d8"
	migration0017Checksum = "6877e972460ec6dea817aaf732f12dcde72f2ff4fd149a9f836ca50060238737"
	migration0018Checksum = "836a8727e5af6b2c3846fd2268d96961572b5d0d50771fa2f69e661d166b556f"
	migration0019Checksum = "cfa14853390612c3627d570733d5c1144e5285f9daa5650960569e3bf1fa3621"
)

func checkpointAndSyncSQLite(ctx context.Context, path string) error {
	database, err := sql.Open("sqlite", path)
	if err != nil {
		return err
	}
	database.SetMaxOpenConns(1)
	var busy, logFrames, checkpointed int64
	if err := database.QueryRowContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)").Scan(
		&busy, &logFrames, &checkpointed,
	); err != nil {
		_ = database.Close()
		return err
	}
	if busy != 0 || logFrames != checkpointed {
		_ = database.Close()
		return fmt.Errorf(
			"WAL checkpoint incomplete: busy=%d log=%d checkpointed=%d",
			busy, logFrames, checkpointed,
		)
	}
	if err := database.Close(); err != nil {
		return err
	}
	for _, sidecar := range []string{path + "-wal", path + "-shm"} {
		if err := os.Remove(sidecar); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove SQLite sidecar %s: %w", sidecar, err)
		}
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return err
	}
	return syncStagedSQLiteFile(path)
}

func syncStagedSQLiteFile(path string) error {
	// Only the staged output reaches this point. FlushFileBuffers needs
	// write access on Windows. Retain the original Unix access mode.
	flags := os.O_RDONLY
	if runtime.GOOS == "windows" {
		flags = os.O_RDWR
	}
	file, err := os.OpenFile(path, flags, 0)
	if err != nil {
		return err
	}
	syncErr := file.Sync()
	closeErr := file.Close()
	if syncErr != nil {
		return syncErr
	}
	return closeErr
}

func validateTarget(
	ctx context.Context,
	options Options,
	dataset legacyDataset,
	state *transformState,
	report *Report,
) error {
	database, err := sql.Open("sqlite", readOnlySQLiteDSN(options.TempStorePath))
	if err != nil {
		return fmt.Errorf("%w: open staged database for validation: %v", ErrValidation, err)
	}
	database.SetMaxOpenConns(1)
	defer database.Close()
	if _, err := database.ExecContext(ctx, "PRAGMA query_only=ON"); err != nil {
		return fmt.Errorf("%w: make validation connection read-only: %v", ErrValidation, err)
	}

	quick, err := quickCheck(ctx, database)
	if err != nil {
		return fmt.Errorf("%w: quick-check staged database: %v", ErrValidation, err)
	}
	report.Validation.QuickCheck = quick
	if err := database.QueryRowContext(ctx, "PRAGMA user_version").Scan(&report.Target.SchemaVersion); err != nil {
		return fmt.Errorf("%w: read staged schema version: %v", ErrValidation, err)
	}
	if err := loadMigrationChecksums(ctx, database, &report.Target.MigrationChecksums); err != nil {
		return fmt.Errorf("%w: read staged migration ledger: %v", ErrValidation, err)
	}
	for _, table := range targetCountTables {
		count, err := queryCount(ctx, database, "SELECT COUNT(*) FROM "+table)
		if err != nil {
			return fmt.Errorf("%w: count staged %s: %v", ErrValidation, table, err)
		}
		report.Target.Counts[table] = count
	}

	actualHistoryByPlatform, actualHistory, actualScheduled, err := classifyTargetMessages(ctx, database, state)
	if err != nil {
		return fmt.Errorf("%w: classify staged messages: %v", ErrValidation, err)
	}
	fillTableReconciliations(dataset, state, report, actualHistory)
	fillPlatformReconciliations(dataset, state, report, actualHistoryByPlatform)
	if err := fillIdentityReport(ctx, database, report); err != nil {
		return fmt.Errorf("%w: inspect staged identity graph: %v", ErrValidation, err)
	}

	fkViolations, err := foreignKeyCheck(ctx, database)
	if err != nil {
		return fmt.Errorf("%w: run foreign_key_check: %v", ErrValidation, err)
	}
	report.Validation.ForeignKeyViolations = fkViolations
	orphans, err := detectOrphans(ctx, database)
	if err != nil {
		return fmt.Errorf("%w: detect staged orphans: %v", ErrValidation, err)
	}
	report.Validation.Orphans = orphans

	report.SampledHashes, err = sampledHashChecks(ctx, database, dataset, state)
	if err != nil {
		return fmt.Errorf("%w: sample staged message hashes: %v", ErrValidation, err)
	}
	report.Validation.SampledHashesMatched = true
	for _, sample := range report.SampledHashes {
		if !sample.Matched {
			report.Validation.SampledHashesMatched = false
			break
		}
	}

	report.Validation.BlobReferencesValid, report.Media.ScheduledBlobsVerified =
		validateScheduledBlobs(ctx, database, options.TempBlobPath, state.scheduledBlobs)
	// A scheduled media send's queued message carries the image it will send
	// (see sqlite.OutboxRepository.EnqueueOutgoingMediaMessage), so the table
	// holds one row per legacy attachment, pending its remote copy, plus one
	// per scheduled media send, already downloaded. The pending rows are
	// counted, not inferred from the total, and countsMatch holds them to the
	// legacy attachments.
	pending, err := queryCount(ctx, database, `SELECT COUNT(*) FROM message_attachments WHERE state = 'pending'`)
	if err != nil {
		return fmt.Errorf("%w: count staged pending attachments: %v", ErrValidation, err)
	}
	report.Media.PendingAttachments = pending
	report.Schedule.PendingMedia = state.expectedPendingMedia

	unchanged, evidenceErr := completeSourceFileEvidence(&report.Source)
	if evidenceErr != nil {
		return fmt.Errorf("%w: complete legacy source evidence: %v", ErrValidation, evidenceErr)
	}
	report.Validation.SourceUnchanged = unchanged

	countsMatched := countsMatch(dataset, state, report, actualHistory, actualScheduled, actualHistoryByPlatform)
	report.Validation.CountsMatched = countsMatched
	report.Validation.Passed = quick == "ok" &&
		report.Target.SchemaVersion == 19 && len(report.Target.MigrationChecksums) == 19 &&
		report.Target.MigrationChecksums[10] == migration0011Checksum &&
		report.Target.MigrationChecksums[11] == migration0012Checksum &&
		report.Target.MigrationChecksums[12] == migration0013Checksum &&
		report.Target.MigrationChecksums[13] == migration0014Checksum &&
		report.Target.MigrationChecksums[14] == migration0015Checksum &&
		report.Target.MigrationChecksums[15] == migration0016Checksum &&
		report.Target.MigrationChecksums[16] == migration0017Checksum &&
		report.Target.MigrationChecksums[17] == migration0018Checksum &&
		report.Target.MigrationChecksums[18] == migration0019Checksum &&
		len(fkViolations) == 0 && orphanTotal(orphans) == 0 &&
		countsMatched && report.Validation.SampledHashesMatched &&
		report.Validation.BlobReferencesValid && report.Validation.SourceUnchanged &&
		len(report.MessageCollisions) == 0

	appendMediaWarnings(report)
	if !report.Validation.Passed {
		return fmt.Errorf("%w: staged v2 store failed one or more integrity gates", ErrValidation)
	}
	return nil
}

func fillTableReconciliations(
	dataset legacyDataset,
	state *transformState,
	report *Report,
	actualHistory int64,
) {
	add := func(name string, legacy, v2, reconciled int64, disposition string) {
		report.TableCounts[name] = TableReconciliation{
			Legacy: legacy, V2: v2, Reconciled: reconciled,
			ReconciliationRatio: reconciliationRatio(reconciled, legacy),
			Disposition:         disposition,
		}
	}
	add("accounts", int64(len(state.accounts)), report.Target.Counts["accounts"], report.Target.Counts["accounts"], "derived")
	add("devices", int64(len(state.accounts)), report.Target.Counts["devices"], report.Target.Counts["devices"], "derived")
	add("identities", int64(len(state.identities)), report.Target.Counts["identities"], report.Target.Counts["identities"], "derived")
	add("people", int64(len(dataset.unified)), report.Target.Counts["people"], report.Target.Counts["people"], "unified_contacts")
	add("person_identities", state.expectedLinks, report.Target.Counts["person_identities"], report.Target.Counts["person_identities"], "explicit")
	add("conversations", int64(len(dataset.conversations)), report.Target.Counts["conversations"], report.Target.Counts["conversations"], "migrated")
	add("conversation_participants", state.expectedParticipants, report.Target.Counts["conversation_participants"], report.Target.Counts["conversation_participants"], "derived")
	add("messages", int64(len(dataset.messages)), actualHistory, actualHistory, "migrated_history")
	add("message_attachments", dataset.mediaRows+state.expectedPendingMedia, report.Target.Counts["message_attachments"], report.Target.Counts["message_attachments"], "pending_remote_ref_or_scheduled_media_blob")
	add("contacts", int64(len(dataset.contacts)), int64(len(state.contactIdentityKeys)), state.contactRowsMapped, "address_book_identities")
	add("unified_contacts", int64(len(dataset.unified)), report.Target.Counts["people"], report.Target.Counts["people"], "people")
	add("scheduled_messages", int64(len(dataset.scheduled)), report.Target.Counts["outbox"], int64(len(dataset.scheduled)), "mapped_or_counted_skip")
	add("outbox", dataset.scheduleByStatus["pending"], report.Target.Counts["outbox"], report.Target.Counts["outbox"], "pending_only")
	add("outbox_attachments", state.expectedPendingMedia, report.Target.Counts["outbox_attachments"], report.Target.Counts["outbox_attachments"], "scheduled_media_blob")
	// An empty conversation needs no cursor.
	add("read_cursors", state.expectedCursors, report.Target.Counts["read_cursors"], report.Target.Counts["read_cursors"], "lossy_approximation")

	for _, dropped := range []struct {
		name  string
		count int64
	}{
		{"transcripts", dataset.dropped.TranscriptBearingMessages},
		{"contact_avatars", dataset.dropped.ContactAvatars},
		{"drafts", dataset.dropped.Drafts},
		{"contact_meta", dataset.dropped.ContactMetaCRM},
		{"outgoing_send_keys", dataset.dropped.OutgoingSendKeys},
		{"malformed_messages", dataset.dropped.MalformedMessages},
		{"orphaned_messages", dataset.dropped.OrphanedMessages},
		{"platform_mismatch_messages", dataset.dropped.PlatformMismatchMessages},
		{"non_positive_timestamp_messages", dataset.dropped.NonPositiveTimestampMessages},
		{"unmappable_messages", dataset.dropped.UnmappableMessages},
		{"malformed_participants", dataset.dropped.MalformedParticipants},
		{"unmappable_unified_contacts", dataset.dropped.UnmappableUnifiedContacts},
		{"reaction_messages_dropped_with_parent", dataset.dropped.ReactionMessagesDroppedWithParent},
	} {
		add(dropped.name, dropped.count, 0, dropped.count, "dropped_with_count")
	}
	add("tabs", report.LegacyTabs, 0, report.LegacyTabs, "kept_in_legacy_store")
	add("reactions", report.Reactions.RowsPlannable, report.Target.Counts["reactions"],
		report.Reactions.RowsSeeded,
		"row_grained; see reaction collapse/surplus/dedup/drop counters")
}

func fillPlatformReconciliations(
	dataset legacyDataset,
	state *transformState,
	report *Report,
	actual map[string]int64,
) {
	platforms := map[string]bool{}
	for platform := range dataset.platformMessages {
		platforms[platform] = true
	}
	for platform := range actual {
		platforms[platform] = true
	}
	for platform := range platforms {
		legacy := dataset.platformMessages[platform]
		account := state.accounts[platform]
		report.PlatformCounts[platform] = PlatformReconciliation{
			AccountID: account.AccountID, Legacy: legacy, V2: actual[platform],
			ReconciliationRatio: reconciliationRatio(actual[platform], legacy),
		}
	}
}

func fillIdentityReport(ctx context.Context, database *sql.DB, report *Report) error {
	report.Identities.Created = report.Target.Counts["identities"]
	report.Identities.PeopleCreated = report.Target.Counts["people"]
	report.Identities.LinksByProvenance = map[string]int64{
		"explicit": 0, "address_book": 0, "bridge_alias": 0, "import": 0, "heuristic": 0,
	}
	rows, err := database.QueryContext(ctx, `
		SELECT provenance, COUNT(*)
		FROM person_identities
		GROUP BY provenance
		ORDER BY provenance
	`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var provenance string
		var count int64
		if err := rows.Scan(&provenance, &count); err != nil {
			rows.Close()
			return err
		}
		report.Identities.LinksByProvenance[provenance] = count
	}
	if err := closeRows(rows); err != nil {
		return err
	}
	return database.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM identities AS i
		LEFT JOIN person_identities AS pi ON pi.identity_id = i.identity_id
		WHERE pi.identity_id IS NULL
	`).Scan(&report.Identities.UnunifiedIdentities)
}

func classifyTargetMessages(
	ctx context.Context,
	database *sql.DB,
	state *transformState,
) (map[string]int64, int64, int64, error) {
	accountPlatforms := map[string]string{}
	for platform, account := range state.accounts {
		accountPlatforms[account.AccountID] = platform
	}
	actualByPlatform := map[string]int64{}
	var actualHistory, actualScheduled int64
	rows, err := database.QueryContext(ctx, "SELECT account_id, message_id FROM messages ORDER BY message_id")
	if err != nil {
		return nil, 0, 0, err
	}
	for rows.Next() {
		var accountID, messageID string
		if err := rows.Scan(&accountID, &messageID); err != nil {
			rows.Close()
			return nil, 0, 0, err
		}
		if _, ok := state.expectedHistory[messageID]; ok {
			actualHistory++
			actualByPlatform[accountPlatforms[accountID]]++
			continue
		}
		if _, ok := state.scheduledMessages[messageID]; ok {
			actualScheduled++
		}
	}
	if err := closeRows(rows); err != nil {
		return nil, 0, 0, err
	}
	return actualByPlatform, actualHistory, actualScheduled, nil
}

func countsMatch(
	dataset legacyDataset,
	state *transformState,
	report *Report,
	actualHistory int64,
	actualScheduled int64,
	actualHistoryByPlatform map[string]int64,
) bool {
	if actualHistory != int64(len(dataset.messages)) ||
		actualScheduled != dataset.scheduleByStatus["pending"]+dataset.scheduleByStatus["sending"] ||
		report.Target.Counts["messages"] != actualHistory+actualScheduled ||
		report.Target.Counts["accounts"] != int64(len(state.accounts)) ||
		report.Target.Counts["devices"] != int64(len(state.accounts)) ||
		report.Target.Counts["identities"] != int64(len(state.identities)) ||
		report.Target.Counts["people"] != int64(len(dataset.unified)) ||
		report.Target.Counts["person_identities"] != state.expectedLinks ||
		report.Target.Counts["conversations"] != int64(len(dataset.conversations)) ||
		report.Target.Counts["conversation_participants"] != state.expectedParticipants ||
		report.Target.Counts["message_attachments"] != dataset.mediaRows+state.expectedPendingMedia ||
		report.Media.PendingAttachments != dataset.mediaRows ||
		report.Target.Counts["outbox"] != dataset.scheduleByStatus["pending"] ||
		report.Target.Counts["outbox_attachments"] != state.expectedPendingMedia ||
		report.Target.Counts["read_cursors"] != state.expectedCursors ||
		report.Target.Counts["reactions"] != report.Reactions.RowsSeeded ||
		report.Reactions.MessagesWithReactions != report.Reactions.MessagesSeeded+
			report.Dropped.MalformedReactions+
			report.Dropped.UnmappableReactions+report.Dropped.ReactionMessagesDroppedWithParent ||
		report.Target.Counts["reaction_snapshot_fences"] != 0 ||
		report.Target.Counts["inbox"] != 0 {
		return false
	}
	for platform, legacy := range dataset.platformMessages {
		if actualHistoryByPlatform[platform] != legacy {
			return false
		}
	}
	return true
}

func loadMigrationChecksums(ctx context.Context, database *sql.DB, destination *[]string) error {
	rows, err := database.QueryContext(ctx, `
		SELECT checksum_sha256 FROM schema_migrations ORDER BY version
	`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var checksum string
		if err := rows.Scan(&checksum); err != nil {
			rows.Close()
			return err
		}
		*destination = append(*destination, checksum)
	}
	return closeRows(rows)
}

func foreignKeyCheck(ctx context.Context, database *sql.DB) ([]ForeignKeyViolation, error) {
	rows, err := database.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		return nil, err
	}
	violations := []ForeignKeyViolation{}
	for rows.Next() {
		var violation ForeignKeyViolation
		var rowID sql.NullInt64
		if err := rows.Scan(&violation.Table, &rowID, &violation.Parent, &violation.Constraint); err != nil {
			rows.Close()
			return nil, err
		}
		if rowID.Valid {
			value := rowID.Int64
			violation.RowID = &value
		}
		violations = append(violations, violation)
	}
	if err := closeRows(rows); err != nil {
		return nil, err
	}
	return violations, nil
}

func detectOrphans(ctx context.Context, database *sql.DB) (OrphanReport, error) {
	queries := []struct {
		destination *int64
		query       string
	}{
		{query: `SELECT COUNT(*) FROM messages m LEFT JOIN conversations c ON c.account_id=m.account_id AND c.conversation_id=m.conversation_id WHERE c.conversation_id IS NULL`},
		{query: `SELECT COUNT(*) FROM messages m LEFT JOIN identities i ON i.account_id=m.account_id AND i.identity_id=m.sender_identity_id WHERE m.sender_identity_id IS NOT NULL AND i.identity_id IS NULL`},
		{query: `SELECT COUNT(*) FROM conversation_participants cp LEFT JOIN identities i ON i.account_id=cp.account_id AND i.identity_id=cp.identity_id WHERE i.identity_id IS NULL`},
		{query: `SELECT COUNT(*) FROM message_attachments a LEFT JOIN messages m ON m.message_id=a.message_id WHERE m.message_id IS NULL`},
		{query: `SELECT COUNT(*) FROM outbox o LEFT JOIN accounts a ON a.account_id=o.account_id WHERE a.account_id IS NULL`},
		{query: `SELECT COUNT(*) FROM outbox o LEFT JOIN conversations c ON c.account_id=o.account_id AND c.conversation_id=o.conversation_id WHERE c.conversation_id IS NULL`},
		{query: `SELECT COUNT(*) FROM outbox_attachments a LEFT JOIN outbox o ON o.outbox_id=a.outbox_id WHERE o.outbox_id IS NULL`},
		{query: `SELECT COUNT(*) FROM read_cursors r LEFT JOIN messages m ON m.conversation_id=r.conversation_id AND m.message_id=r.last_read_message_id WHERE r.last_read_message_id IS NOT NULL AND m.message_id IS NULL`},
	}
	var report OrphanReport
	destinations := []*int64{
		&report.MessageConversations, &report.MessageSenders,
		&report.ConversationParticipants, &report.MessageAttachments,
		&report.OutboxAccounts, &report.OutboxConversations,
		&report.OutboxAttachments, &report.ReadCursorMessages,
	}
	for index := range queries {
		queries[index].destination = destinations[index]
		if err := database.QueryRowContext(ctx, queries[index].query).Scan(queries[index].destination); err != nil {
			return OrphanReport{}, err
		}
	}
	return report, nil
}

func orphanTotal(report OrphanReport) int64 {
	return report.MessageConversations + report.MessageSenders +
		report.ConversationParticipants + report.MessageAttachments +
		report.OutboxAccounts + report.OutboxConversations +
		report.OutboxAttachments + report.ReadCursorMessages
}

func sampledHashChecks(
	ctx context.Context,
	database *sql.DB,
	dataset legacyDataset,
	state *transformState,
) ([]SampledHash, error) {
	byPlatform := map[string][]expectedMessage{}
	for _, expected := range state.expectedHistory {
		byPlatform[expected.Platform] = append(byPlatform[expected.Platform], expected)
	}
	platforms := make([]string, 0, len(byPlatform))
	for platform := range byPlatform {
		platforms = append(platforms, platform)
	}
	sort.Strings(platforms)
	checks := []SampledHash{}
	for _, platform := range platforms {
		candidates := byPlatform[platform]
		sort.Slice(candidates, func(i, j int) bool {
			left := sha256.Sum256([]byte(platform + "\x1f" + candidates[i].Legacy.ID))
			right := sha256.Sum256([]byte(platform + "\x1f" + candidates[j].Legacy.ID))
			return hex.EncodeToString(left[:]) < hex.EncodeToString(right[:])
		})
		if len(candidates) > SampleMessagesPerPlatform {
			candidates = candidates[:SampleMessagesPerPlatform]
		}
		for _, expected := range candidates {
			expectedHash, err := messageSpotHash(
				expected.Legacy.Body, expected.Legacy.TimestampMS,
				expected.RemoteID, expected.MediaID,
			)
			if err != nil {
				return nil, err
			}
			var body, remoteID, attachmentRemoteID string
			var occurredAt int64
			err = database.QueryRowContext(ctx, `
				SELECT m.body, m.occurred_at_ms, m.remote_message_id,
				       COALESCE(a.remote_id, '')
				FROM messages AS m
				LEFT JOIN message_attachments AS a
				  ON a.message_id = m.message_id AND a.ordinal = 0
				WHERE m.message_id = ?
			`, expected.V2ID).Scan(&body, &occurredAt, &remoteID, &attachmentRemoteID)
			actualHash := "missing"
			if err == nil {
				actualHash, err = messageSpotHash(body, occurredAt, remoteID, attachmentRemoteID)
			}
			if err != nil && err != sql.ErrNoRows {
				return nil, err
			}
			checks = append(checks, SampledHash{
				Platform: platform, LegacyMessageID: expected.Legacy.ID,
				V2MessageID: expected.V2ID, ExpectedSHA256: expectedHash,
				ActualSHA256: actualHash, Matched: expectedHash == actualHash,
			})
		}
	}
	return checks, nil
}

func messageSpotHash(body string, occurredAt int64, remoteID, attachmentRemoteID string) (string, error) {
	payload, err := json.Marshal(struct {
		Body               string `json:"body"`
		OccurredAtMS       int64  `json:"occurred_at_ms"`
		RemoteMessageID    string `json:"remote_message_id"`
		AttachmentRemoteID string `json:"attachment_remote_id"`
	}{body, occurredAt, remoteID, attachmentRemoteID})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:]), nil
}

// validateScheduledBlobs checks every scheduled media send: its outbox
// attachment names the expected blob, the staged blob's bytes match it, and its
// queued message carries that blob as its one downloaded attachment. It
// reports whether all of that holds and how many outbox blobs it read back.
func validateScheduledBlobs(
	ctx context.Context,
	database *sql.DB,
	root string,
	expected []scheduledBlob,
) (bool, int64) {
	store, err := blob.New(root)
	if err != nil {
		return false, 0
	}
	expectedByOutbox := make(map[string]blob.BlobRef, len(expected))
	for _, item := range expected {
		if item.OutboxID == "" {
			return false, 0
		}
		if _, duplicate := expectedByOutbox[item.OutboxID]; duplicate {
			return false, 0
		}
		expectedByOutbox[item.OutboxID] = item.Ref
	}
	rows, err := database.QueryContext(ctx, `
		SELECT outbox_id, ordinal, blob_hash, size_bytes, mime
		FROM outbox_attachments
		ORDER BY outbox_id, ordinal
	`)
	if err != nil {
		return false, 0
	}
	defer rows.Close()
	var verified int64
	seen := make(map[string]bool, len(expected))
	for rows.Next() {
		var outboxID, hash, mime string
		var ordinal, size int64
		if err := rows.Scan(&outboxID, &ordinal, &hash, &size, &mime); err != nil {
			return false, verified
		}
		want, ok := expectedByOutbox[outboxID]
		if !ok || seen[outboxID] || ordinal != 0 ||
			hash != want.Hash || size != want.Size || mime != want.MIME {
			return false, verified
		}
		seen[outboxID] = true
		persisted := blob.BlobRef{Hash: hash, Size: size, MIME: mime}
		reader, err := store.Open(persisted)
		if err != nil {
			return false, verified
		}
		digest := sha256.New()
		actualSize, copyErr := io.Copy(digest, reader)
		closeErr := reader.Close()
		if copyErr != nil || closeErr != nil || ctx.Err() != nil ||
			actualSize != persisted.Size || hex.EncodeToString(digest.Sum(nil)) != persisted.Hash {
			return false, verified
		}
		verified++
	}
	// Close the outbox rows before the next query: validation holds a single
	// connection, so a query issued while they are open would wait forever.
	if err := closeRows(rows); err != nil || len(seen) != len(expectedByOutbox) {
		return false, verified
	}

	// The queued message shows the image from the moment it is queued (see
	// sqlite.OutboxRepository.EnqueueOutgoingMediaMessage), and the
	// outgoing-media backfill skips a message that already has an attachment,
	// so a pending, missing or wrong row here would never be repaired.
	attachments, err := database.QueryContext(ctx, `
		SELECT o.outbox_id, a.ordinal, a.state, COALESCE(a.blob_hash, ''),
		       COALESCE(a.size_bytes, -1), a.mime, a.filename, COALESCE(oa.filename, '')
		FROM outbox AS o
		JOIN message_attachments AS a ON a.message_id = o.local_message_id
		LEFT JOIN outbox_attachments AS oa ON oa.outbox_id = o.outbox_id AND oa.ordinal = 0
		ORDER BY o.outbox_id, a.ordinal
	`)
	if err != nil {
		return false, verified
	}
	defer attachments.Close()
	attached := make(map[string]bool, len(expectedByOutbox))
	for attachments.Next() {
		var outboxID, state, hash, mime, filename, outboxFilename string
		var ordinal, size int64
		if err := attachments.Scan(
			&outboxID, &ordinal, &state, &hash, &size, &mime, &filename, &outboxFilename,
		); err != nil {
			return false, verified
		}
		want, ok := expectedByOutbox[outboxID]
		if !ok || attached[outboxID] || ordinal != 0 || state != "downloaded" ||
			hash != want.Hash || size != want.Size || mime != want.MIME || filename != outboxFilename {
			return false, verified
		}
		attached[outboxID] = true
	}
	if err := closeRows(attachments); err != nil || len(attached) != len(expectedByOutbox) {
		return false, verified
	}
	return true, verified
}

func appendMediaWarnings(report *Report) {
	if count := report.Media.WhatsAppUnresolvable; count > 0 {
		report.Warnings = append(report.Warnings, fmt.Sprintf("%d WhatsApp attachments lacked a walocal: reference and remain pending but unresolvable", count))
	}
	if count := report.Media.UnsupportedArchiveAttachments; count > 0 {
		report.Warnings = append(report.Warnings, fmt.Sprintf("%d archive-platform attachments have no merged Opaque codec and remain pending but unresolvable", count))
	}
	if count := report.Media.SignalLocalAttachments; count > 0 {
		report.Warnings = append(report.Warnings, fmt.Sprintf("%d Signal local attachments were preserved as Opaque v1 local paths without importing bytes", count))
	}
}

func queryCount(ctx context.Context, database *sql.DB, query string) (int64, error) {
	var count int64
	err := database.QueryRowContext(ctx, query).Scan(&count)
	return count, err
}
