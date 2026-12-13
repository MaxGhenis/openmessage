package db

import (
	"strings"
	"testing"
	"time"
)

func TestTmpAliasLifecycleAndOutOfOrderEcho(t *testing.T) {
	store, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	if err := store.UpsertConversation(&Conversation{
		ConversationID: "conv-1",
		Name:           "Alice",
		LastMessageTS:  1000,
		SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertDraft(&Draft{
		DraftID:        "draft-1",
		ConversationID: "conv-1",
		Body:           "draft body",
		CreatedAt:      1000,
	}); err != nil {
		t.Fatal(err)
	}

	const wireUUID = "11111111-2222-4333-8444-555555555555"
	const localTmp = "tmp_mx_normal_1"
	if err := store.RegisterOutgoingTmpAlias(wireUUID, localTmp); err != nil {
		t.Fatalf("RegisterOutgoingTmpAlias: %v", err)
	}

	// Normal order: RecordOutgoingMessage stores placeholder, then echo arrives with wireUUID.
	if err := store.RecordOutgoingMessage(&Message{
		MessageID:      localTmp,
		ConversationID: "conv-1",
		Body:           "hello world",
		IsFromMe:       true,
		TimestampMS:    2000,
		Status:         "OUTGOING_SENDING",
		SourcePlatform: "sms",
	}, ""); err != nil {
		t.Fatalf("RecordOutgoingMessage: %v", err)
	}
	if err := store.UpsertMessage(&Message{
		MessageID:      "17780",
		ConversationID: "conv-1",
		Body:           "hello world",
		IsFromMe:       true,
		TimestampMS:    2500,
		Status:         "OUTGOING_DELIVERED",
		SourcePlatform: "sms",
	}); err != nil {
		t.Fatalf("UpsertMessage canonical: %v", err)
	}
	deleted, matched, err := store.ResolveAndDeleteTmpPlaceholder(wireUUID, "17780")
	if err != nil {
		t.Fatalf("ResolveAndDeleteTmpPlaceholder: %v", err)
	}
	if deleted != 1 || !matched {
		t.Fatalf("ResolveAndDeleteTmpPlaceholder = (deleted=%d, matched=%v), want (1, true)", deleted, matched)
	}
	if got, err := store.GetMessageByID(localTmp); err != nil || got != nil {
		t.Fatalf("local placeholder %s still present: got=%+v err=%v", localTmp, got, err)
	}
	if hits, err := store.SearchMessages("hello", "", 10); err != nil || len(hits) != 1 || hits[0].MessageID != "17780" {
		t.Fatalf("FTS search after cleanup = %+v (err=%v), want single canonical row 17780", hits, err)
	}

	// Out-of-order race: echo arrives and resolves alias BEFORE RecordOutgoingMessage runs.
	const raceUUID = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	const raceLocal = "tmp_draft_draft-1"
	if err := store.RegisterOutgoingTmpAlias(raceUUID, raceLocal); err != nil {
		t.Fatalf("RegisterOutgoingTmpAlias(race): %v", err)
	}
	if err := store.UpsertMessage(&Message{
		MessageID:      "17781",
		ConversationID: "conv-1",
		Body:           "draft body",
		IsFromMe:       true,
		TimestampMS:    3500,
		Status:         "OUTGOING_DELIVERED",
		SourcePlatform: "sms",
	}); err != nil {
		t.Fatalf("UpsertMessage(17781): %v", err)
	}
	if err := store.UpsertConversation(&Conversation{
		ConversationID: "conv-1",
		Name:           "Alice",
		LastMessageTS:  3500,
		SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}
	deleted, matched, err = store.ResolveAndDeleteTmpPlaceholder(raceUUID, "17781")
	if err != nil || deleted != 0 || !matched {
		t.Fatalf("out-of-order ResolveAndDeleteTmpPlaceholder = (%d, %v, %v), want (0, true, nil)", deleted, matched, err)
	}

	// Now RecordOutgoingMessage runs after SendMessage returns: it must skip inserting
	// the stale OUTGOING_SENDING row, still delete the draft, and not lower last_message_ts.
	if err := store.RecordOutgoingMessage(&Message{
		MessageID:      raceLocal,
		ConversationID: "conv-1",
		Body:           "draft body",
		IsFromMe:       true,
		TimestampMS:    3000,
		Status:         "OUTGOING_SENDING",
		SourcePlatform: "sms",
	}, "draft-1"); err != nil {
		t.Fatalf("RecordOutgoingMessage(race): %v", err)
	}
	if got, err := store.GetMessageByID(raceLocal); err != nil || got != nil {
		t.Fatalf("stale placeholder %s should not have been inserted: got=%+v err=%v", raceLocal, got, err)
	}
	if d, err := store.GetDraft("draft-1"); err != nil || d != nil {
		t.Fatalf("draft-1 should have been deleted: d=%+v err=%v", d, err)
	}
	if c, err := store.GetConversation("conv-1"); err != nil || c.LastMessageTS != 3500 {
		t.Fatalf("LastMessageTS = %d, want 3500", c.LastMessageTS)
	}
	if echoed, err := store.GetEchoedMessageIDForTmp(raceLocal); err != nil || echoed != "17781" {
		t.Fatalf("GetEchoedMessageIDForTmp = (%q, %v), want 17781", echoed, err)
	}
}

func TestDeleteMatchingUnpairedTmpPlaceholder(t *testing.T) {
	store, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	for _, m := range []*Message{
		{MessageID: "tmp_dup_1", ConversationID: "c1", Body: "ok", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: 1000},
		{MessageID: "tmp_dup_2", ConversationID: "c1", Body: "ok", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: 1200},
		{MessageID: "tmp_reply_diff", ConversationID: "c1", Body: "yes", ReplyToID: "other-target", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: 2000},
		{MessageID: "tmp_media_1", ConversationID: "c1", Body: "", MediaID: "upload-media-id", MimeType: "image/png", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: 3000},
		{MessageID: "tmp_failed", ConversationID: "c1", Body: "boom", IsFromMe: true, Status: "OUTGOING_FAILED:FAILURE_2", TimestampMS: 4000},
		{MessageID: "tmp_old", ConversationID: "c1", Body: "stale", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: 5000},
	} {
		if err := store.UpsertMessage(m); err != nil {
			t.Fatal(err)
		}
	}

	// Identical sends pair 1-to-1 FIFO: first echo removes tmp_dup_1 only.
	deletedID, err := store.DeleteMatchingUnpairedTmpPlaceholder(&Message{
		MessageID: "100", ConversationID: "c1", Body: " ok ", IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: 1800,
	})
	if err != nil || deletedID != "tmp_dup_1" {
		t.Fatalf("first identical echo deleted (%q, %v), want tmp_dup_1", deletedID, err)
	}
	if got, _ := store.GetMessageByID("tmp_dup_2"); got == nil {
		t.Fatal("tmp_dup_2 should remain until second echo arrives")
	}

	// Reply mismatch must not match.
	if deletedID, err := store.DeleteMatchingUnpairedTmpPlaceholder(&Message{
		MessageID: "101", ConversationID: "c1", Body: "yes", ReplyToID: "target-1", IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: 2500,
	}); err != nil || deletedID != "" {
		t.Fatalf("reply mismatch deleted (%q, %v), want empty", deletedID, err)
	}

	// Media-only echo assigns a new server media_id but matches on empty body + mime_type.
	if deletedID, err := store.DeleteMatchingUnpairedTmpPlaceholder(&Message{
		MessageID: "102", ConversationID: "c1", Body: "", MediaID: "server-media-id", MimeType: "image/png", IsFromMe: true, Status: "OUTGOING_DISPLAYED", TimestampMS: 3700,
	}); err != nil || deletedID != "tmp_media_1" {
		t.Fatalf("media echo deleted (%q, %v), want tmp_media_1", deletedID, err)
	}

	// Failed send and out-of-window send must remain untouched.
	if deletedID, err := store.DeleteMatchingUnpairedTmpPlaceholder(&Message{
		MessageID: "103", ConversationID: "c1", Body: "boom", IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: 4500,
	}); err != nil || deletedID != "" {
		t.Fatalf("failed send deleted (%q, %v), want empty", deletedID, err)
	}
	if deletedID, err := store.DeleteMatchingUnpairedTmpPlaceholder(&Message{
		MessageID: "104", ConversationID: "c1", Body: "stale", IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: 5000 + tmpEchoLookaheadMS + 1000,
	}); err != nil || deletedID != "" {
		t.Fatalf("out-of-window send deleted (%q, %v), want empty", deletedID, err)
	}
}

func TestRepairOrphanTmpMessages(t *testing.T) {
	store, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	if err := store.UpsertConversation(&Conversation{
		ConversationID: "200",
		Name:           "Contact",
		LastMessageTS:  1050, // tmp had slightly newer clock-skew timestamp than canonical 1000
		SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}
	// Seed expired alias to verify pruning.
	if _, err := store.db.Exec(`INSERT INTO outgoing_tmp_aliases (wire_tmp_id, local_message_id, echoed_message_id, created_at) VALUES (?, ?, '', ?)`,
		"expired-uuid", "tmp_expired", time.Now().Add(-48*time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}

	for _, m := range []*Message{
		// Clock-skewed match (-50ms).
		{MessageID: "tmp_skew", ConversationID: "200", Body: "skewed", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: 1050},
		{MessageID: "17774", ConversationID: "200", Body: "skewed", IsFromMe: true, Status: "OUTGOING_DISPLAYED", TimestampMS: 1000},
		// Media-only pair with different media_id.
		{MessageID: "tmp_media", ConversationID: "200", Body: "", MediaID: "upload-1", MimeType: "image/png", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: 2000},
		{MessageID: "17775", ConversationID: "200", Body: "", MediaID: "echo-1", MimeType: "image/png", IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: 2700},
		// Two identical sends, only one canonical echo -> delete only tmp_same_1, keep tmp_same_2.
		{MessageID: "tmp_same_1", ConversationID: "200", Body: "repeat", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: 3000},
		{MessageID: "tmp_same_2", ConversationID: "200", Body: "repeat", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: 3100},
		{MessageID: "17776", ConversationID: "200", Body: "repeat", IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: 3800},
		// Unmatched pending send and failed send must survive.
		{MessageID: "tmp_pending", ConversationID: "200", Body: "still sending", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: 4000},
		{MessageID: "tmp_failed", ConversationID: "200", Body: "failed text", IsFromMe: true, Status: "OUTGOING_FAILED:FAILURE_2", TimestampMS: 4100},
		{MessageID: "17777", ConversationID: "200", Body: "failed text", IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: 4200},
	} {
		if err := store.UpsertMessage(m); err != nil {
			t.Fatal(err)
		}
	}

	// Mark pre-PR fixture rows as unsequenced (ingest_seq = 0) so startup repair
	// treats them as historical un-aliased pre-PR orphans.
	if _, err := store.db.Exec(`DELETE FROM message_ingest_seq WHERE message_id IN (SELECT message_id FROM messages WHERE conversation_id = '200')`); err != nil {
		t.Fatal(err)
	}

	// Default startup repair must leave un-aliased historical (ingest_seq == 0) rows intact
	// while still pruning expired aliases.
	if deletedDefault, err := store.RepairOrphanTmpMessages(); err != nil || deletedDefault != 0 {
		t.Fatalf("RepairOrphanTmpMessages() = (%d, %v), want (0, nil)", deletedDefault, err)
	}
	for _, preserved := range []string{"tmp_skew", "tmp_media", "tmp_same_1", "tmp_same_2", "tmp_pending", "tmp_failed"} {
		if m, _ := store.GetMessageByID(preserved); m == nil {
			t.Errorf("%s should be preserved by default startup RepairOrphanTmpMessages", preserved)
		}
	}

	deleted, err := store.RepairHistoricalOrphanTmpMessages()
	if err != nil {
		t.Fatalf("RepairHistoricalOrphanTmpMessages: %v", err)
	}
	if deleted != 3 {
		t.Fatalf("deleted = %d, want 3 (tmp_skew, tmp_media, tmp_same_1)", deleted)
	}

	for _, gone := range []string{"tmp_skew", "tmp_media", "tmp_same_1"} {
		if m, _ := store.GetMessageByID(gone); m != nil {
			t.Errorf("%s should have been deleted, got %+v", gone, m)
		}
	}
	for _, kept := range []string{"17774", "17775", "17776", "tmp_same_2", "tmp_pending", "tmp_failed"} {
		if m, _ := store.GetMessageByID(kept); m == nil {
			t.Errorf("%s should have been preserved", kept)
		}
	}

	var aliasCount int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM outgoing_tmp_aliases WHERE wire_tmp_id = 'expired-uuid'`).Scan(&aliasCount); err != nil || aliasCount != 0 {
		t.Fatalf("expired alias count = %d (err=%v), want 0", aliasCount, err)
	}
	if inSync, err := searchIndexInSync(store.db); err != nil || !inSync {
		t.Fatalf("FTS in sync = %v (err=%v), want true", inSync, err)
	}

	// Second run is a no-op.
	if deletedAgain, err := store.RepairHistoricalOrphanTmpMessages(); err != nil || deletedAgain != 0 {
		t.Fatalf("second RepairHistoricalOrphanTmpMessages = (%d, %v), want (0, nil)", deletedAgain, err)
	}
}

func TestRepairAndFallbackEdgeCases(t *testing.T) {
	store, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	// Conversation last_message_ts legitimately sits above stored rows (e.g. snapshot metadata).
	if err := store.UpsertConversation(&Conversation{
		ConversationID: "201",
		Name:           "SnapshotAhead",
		LastMessageTS:  9000,
		SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}

	// Non-tmp_ placeholder tracked via outgoing_tmp_aliases (e.g. V2Send projection)
	// plus an existing <24h alias on a tmp_ row whose echo dropped TmpID.
	if err := store.RegisterOutgoingTmpAlias("v2-req-hex-1", "v2-req-hex-1"); err != nil {
		t.Fatal(err)
	}
	if err := store.RegisterOutgoingTmpAlias("44444444-5555-4666-8777-888888888888", "tmp_with_active_alias"); err != nil {
		t.Fatal(err)
	}

	for _, m := range []*Message{
		// Plain text placeholder must NOT match a captioned MMS echo that carries MimeType != "".
		{MessageID: "tmp_text_only", ConversationID: "201", Body: "caption text", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: 1000},
		{MessageID: "18010", ConversationID: "201", Body: "caption text", MimeType: "image/jpeg", IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: 1500},
		// Non-tmp_ un-echoed alias must NOT be mistaken for canonical for tmp_wait, and MUST be cleaned up once its own echo 18011 exists.
		{MessageID: "v2-req-hex-1", ConversationID: "201", Body: "v2 body", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: 2000},
		{MessageID: "18011", ConversationID: "201", Body: "v2 body", IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: 2500},
		// tmp_with_active_alias matches 18012 -> existing alias row must be updated (not left with echoed_message_id='').
		{MessageID: "tmp_with_active_alias", ConversationID: "201", Body: "aliased", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: 3000},
		{MessageID: "18012", ConversationID: "201", Body: "aliased", IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: 3400},
	} {
		if err := store.UpsertMessage(m); err != nil {
			t.Fatal(err)
		}
	}

	// Plain text placeholder must not be matched by captioned MMS echo in fallback.
	if deletedID, err := store.DeleteMatchingUnpairedTmpPlaceholder(&Message{
		MessageID: "18010", ConversationID: "201", Body: "caption text", MimeType: "image/jpeg", IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: 1500,
	}); err != nil || deletedID != "" {
		t.Fatalf("plain text placeholder matched captioned MMS echo: (%q, %v)", deletedID, err)
	}

	// Mark pre-PR fixture rows as unsequenced (ingest_seq = 0) so startup repair
	// treats them as historical un-aliased pre-PR orphans.
	if _, err := store.db.Exec(`DELETE FROM message_ingest_seq WHERE message_id IN (SELECT message_id FROM messages WHERE conversation_id = '200')`); err != nil {
		t.Fatal(err)
	}

	deleted, err := store.RepairOrphanTmpMessages()
	if err != nil {
		t.Fatalf("RepairOrphanTmpMessages: %v", err)
	}
	if deleted != 2 {
		t.Fatalf("deleted = %d, want 2 (v2-req-hex-1, tmp_with_active_alias)", deleted)
	}
	if m, _ := store.GetMessageByID("tmp_text_only"); m == nil {
		t.Fatal("tmp_text_only should not have been deleted by captioned MMS 18010")
	}
	if m, _ := store.GetMessageByID("v2-req-hex-1"); m != nil {
		t.Fatalf("v2-req-hex-1 should have been repaired: %+v", m)
	}

	// No dangling echoed_message_id='' alias should remain for 44444444-...
	var dangling int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM outgoing_tmp_aliases WHERE local_message_id = 'tmp_with_active_alias' AND echoed_message_id = ''`).Scan(&dangling); err != nil || dangling != 0 {
		t.Fatalf("dangling un-echoed alias count = %d (err=%v), want 0", dangling, err)
	}

	// last_message_ts (9000) above maxDeletedTS (3000) must NOT be overwritten downward.
	if conv, err := store.GetConversation("201"); err != nil || conv.LastMessageTS != 9000 {
		t.Fatalf("LastMessageTS = %d (err=%v), want preserved 9000", conv.LastMessageTS, err)
	}

	// RecordOutgoingMessageForWireTmpID must scope to existing canonical message in same conversation:
	// reusing an old local_message_id after canonical deletion or in a different conversation must still insert.
	if err := store.DeleteMessageByID("18012"); err != nil {
		t.Fatal(err)
	}
	resolvedID, err := store.RecordOutgoingMessageForWireTmpID(&Message{
		MessageID: "tmp_with_active_alias", ConversationID: "201", Body: "reused key", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: 9500,
	}, "", "")
	if err != nil || resolvedID != "tmp_with_active_alias" {
		t.Fatalf("reused local_message_id after canonical deletion got (%q, %v), want inserted tmp_with_active_alias", resolvedID, err)
	}
	if m, _ := store.GetMessageByID("tmp_with_active_alias"); m == nil {
		t.Fatal("reused local_message_id row was dropped instead of inserted")
	}
}

func TestCycle2AliasReplayIsolationMIMEAndOver24hRepair(t *testing.T) {
	store, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	if err := store.UpsertConversation(&Conversation{ConversationID: "202", Name: "Cycle2"}); err != nil {
		t.Fatal(err)
	}

	// 1. EnsureOutgoingTmpAlias must not wipe an already-echoed alias on 24h startup replay.
	const reqID = "v2-req-replay-1"
	if err := store.EnsureOutgoingTmpAlias(reqID, GoogleV2PlaceholderID(reqID)); err != nil {
		t.Fatalf("EnsureOutgoingTmpAlias(initial): %v", err)
	}
	if err := store.UpsertMessage(&Message{
		MessageID: "canon-replay-1", ConversationID: "202", Body: "replay body", IsFromMe: true, Status: "OUTGOING_COMPLETE", TimestampMS: 1200,
	}); err != nil {
		t.Fatal(err)
	}
	if _, matched, err := store.ResolveAndDeleteTmpPlaceholder(reqID, "canon-replay-1"); err != nil || !matched {
		t.Fatalf("ResolveAndDeleteTmpPlaceholder = (%v, %v)", matched, err)
	}
	// Simulate 24h replay on daemon restart: EnsureOutgoingTmpAlias leaves echoed_message_id intact.
	if err := store.EnsureOutgoingTmpAlias(reqID, GoogleV2PlaceholderID(reqID)); err != nil {
		t.Fatalf("EnsureOutgoingTmpAlias(replay): %v", err)
	}
	resolved, err := store.RecordOutgoingMessageForWireTmpID(&Message{
		MessageID: GoogleV2PlaceholderID(reqID), ConversationID: "202", Body: "replay body", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: 1000,
	}, reqID, "")
	if err != nil || resolved != "canon-replay-1" {
		t.Fatalf("replay resolved = (%q, %v), want canon-replay-1", resolved, err)
	}
	if ghost, _ := store.GetMessageByID(GoogleV2PlaceholderID(reqID)); ghost != nil {
		t.Fatalf("duplicate placeholder %q was re-inserted on replay: %+v", GoogleV2PlaceholderID(reqID), ghost)
	}

	// 2. Concurrent aliases sharing local_message_id must resolve strictly by wire_tmp_id.
	if err := store.RegisterOutgoingTmpAlias("wire-shared-1", "shared-local"); err != nil {
		t.Fatal(err)
	}
	if err := store.RegisterOutgoingTmpAlias("wire-shared-2", "shared-local"); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertMessage(&Message{
		MessageID: "canon-shared-1", ConversationID: "202", Body: "shared", IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: 2100,
	}); err != nil {
		t.Fatal(err)
	}
	if _, matched, err := store.ResolveAndDeleteTmpPlaceholder("wire-shared-1", "canon-shared-1"); err != nil || !matched {
		t.Fatalf("ResolveAndDeleteTmpPlaceholder(wire-shared-1): matched=%v err=%v", matched, err)
	}
	resolved2, err := store.RecordOutgoingMessageForWireTmpID(&Message{
		MessageID: "shared-local", ConversationID: "202", Body: "second", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: 2200,
	}, "wire-shared-2", "")
	if err != nil || resolved2 != "shared-local" {
		t.Fatalf("wire-shared-2 should remain un-echoed and insert placeholder, got (%q, %v)", resolved2, err)
	}

	// 3. EnsureOutgoingTmpAliasEchoed + V2Send confirmed-status untagged early echo.
	if err := store.UpsertMessage(&Message{
		MessageID: "canon-early-tagged-1", ConversationID: "202", Body: "early tagged body", IsFromMe: true, Status: "OUTGOING_COMPLETE", TimestampMS: 1260,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.EnsureOutgoingTmpAliasEchoed("v2-early-tagged", "canon-early-tagged-1"); err != nil {
		t.Fatal(err)
	}
	resolvedEarly, err := store.RecordOutgoingMessageForWireTmpID(&Message{
		MessageID: "v2-early-tagged", ConversationID: "202", Body: "early tagged body", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: 1250,
	}, "v2-early-tagged", "")
	if err != nil || resolvedEarly != "canon-early-tagged-1" {
		t.Fatalf("early tagged alias resolved = (%q, %v), want canon-early-tagged-1", resolvedEarly, err)
	}

	// 4. Over-24h V2Send alias (after_seq = -1) must survive RepairOrphanTmpMessages
	// both in outgoing_tmp_aliases and messages (never heuristically guessed), while
	// pre-PR historical orphans (ingest_seq = 0) with parameterized MIME still repair.
	staleCreatedAt := time.Now().Add(-48 * time.Hour).UnixMilli()
	if _, err := store.db.Exec(`
		INSERT INTO outgoing_tmp_aliases (wire_tmp_id, local_message_id, echoed_message_id, after_seq, created_at)
		VALUES ('v2-old-pending', 'tmp_v2_old-pending', '', -1, ?), ('v2-old-repaired', 'tmp_v2_old-repaired', '', -1, ?)
	`, staleCreatedAt, staleCreatedAt); err != nil {
		t.Fatal(err)
	}
	for _, m := range []*Message{
		{MessageID: "tmp_v2_old-pending", ConversationID: "202", Body: "still pending >24h", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: 3000},
		{MessageID: "tmp_v2_old-repaired", ConversationID: "202", Body: "repaired >24h", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: 4000},
		{MessageID: "canon-old-repaired", ConversationID: "202", Body: "repaired >24h", IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: 4500},
		// Case-sensitive GLOB 'tmp_*': uppercase TMP_ must NOT be deleted as a tmp_ placeholder.
		{MessageID: "TMP_UPPER_REAL", ConversationID: "202", Body: "case test", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: 5000},
		{MessageID: "canon-case-test", ConversationID: "202", Body: "case test", IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: 5200},
		// Captioned media with mismatched MIME must NOT match; parameterized MIME must match.
		{MessageID: "tmp_cap_mismatch", ConversationID: "202", Body: "pic", MimeType: "image/png", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: 6000},
		{MessageID: "canon-cap-mismatch", ConversationID: "202", Body: "pic", MimeType: "image/jpeg", IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: 6300},
		{MessageID: "tmp_mime_param", ConversationID: "202", Body: "doc", MimeType: "IMAGE/JPEG; charset=utf-8", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: 7000},
		{MessageID: "canon-mime-param", ConversationID: "202", Body: "doc", MimeType: "image/jpeg", IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: 7300},
		// Zero timestamps must never match across arbitrary time.
		{MessageID: "tmp_zero_ts", ConversationID: "202", Body: "zero", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: 0},
		{MessageID: "canon-zero-ts", ConversationID: "202", Body: "zero", IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: 0},
	} {
		if err := store.UpsertMessage(m); err != nil {
			t.Fatal(err)
		}
	}
	// Mark tmp_mime_param as pre-PR historical orphan (no message_ingest_seq row) so heuristic repair exercises MIME normalization.
	if _, err := store.db.Exec(`DELETE FROM message_ingest_seq WHERE message_id = 'tmp_mime_param'`); err != nil {
		t.Fatal(err)
	}

	// Startup repair preserves un-aliased historical rows by default.
	if defaultRepaired, err := store.RepairOrphanTmpMessages(); err != nil || defaultRepaired != 0 {
		t.Fatalf("default RepairOrphanTmpMessages = (%d, %v), want 0", defaultRepaired, err)
	}

	repaired, err := store.RepairHistoricalOrphanTmpMessages()
	if err != nil {
		t.Fatalf("RepairHistoricalOrphanTmpMessages: %v", err)
	}
	if repaired != 1 {
		t.Fatalf("repaired = %d, want 1 (tmp_mime_param only; tmp_v2_old-repaired has after_seq=-1)", repaired)
	}
	for _, shouldKeep := range []string{"tmp_v2_old-pending", "tmp_v2_old-repaired", "TMP_UPPER_REAL", "tmp_cap_mismatch", "tmp_zero_ts"} {
		if m, _ := store.GetMessageByID(shouldKeep); m == nil {
			t.Fatalf("%s was unexpectedly deleted by RepairHistoricalOrphanTmpMessages", shouldKeep)
		}
	}
	if m, _ := store.GetMessageByID("tmp_mime_param"); m != nil {
		t.Fatalf("tmp_mime_param should have been repaired/deleted: %+v", m)
	}
	var pendingAliasCount int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM outgoing_tmp_aliases WHERE wire_tmp_id = 'v2-old-pending' AND echoed_message_id = ''`).Scan(&pendingAliasCount); err != nil || pendingAliasCount != 1 {
		t.Fatalf("over-24h pending alias count = %d (err=%v), want preserved 1", pendingAliasCount, err)
	}

	// 5. Retrying a placeholder whose earlier attempt stored OUTGOING_FAILED must
	// delete that stale row when an untagged out-of-order echo arrives mid-dispatch,
	// while returning the stable local placeholder ID until exact echo confirmation.
	if err := store.UpsertMessage(&Message{
		MessageID: "tmp_draft_retry1", ConversationID: "202", Body: "retry me", IsFromMe: true, Status: "OUTGOING_FAILED:FAILURE_2", TimestampMS: 8000,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.RegisterOutgoingTmpAlias("wire-retry-1", "tmp_draft_retry1"); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertMessage(&Message{
		MessageID: "canon-retry-1", ConversationID: "202", Body: "retry me", IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: 8300,
	}); err != nil {
		t.Fatal(err)
	}
	resolvedRetry, err := store.RecordOutgoingMessageForWireTmpID(&Message{
		MessageID: "tmp_draft_retry1", ConversationID: "202", Body: "retry me", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: 8200,
	}, "wire-retry-1", "")
	if err != nil || resolvedRetry != "tmp_draft_retry1" {
		t.Fatalf("retry resolved = (%q, %v), want stable provisional tmp_draft_retry1", resolvedRetry, err)
	}
	if stale, _ := store.GetMessageByID("tmp_draft_retry1"); stale != nil {
		t.Fatalf("stale OUTGOING_FAILED placeholder tmp_draft_retry1 survived retry resolution: %+v", stale)
	}
}

func TestReserveGoogleTmpAliasCollisionChecks(t *testing.T) {
	store, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	for _, cid := range []string{"conv-a", "conv-b"} {
		if err := store.UpsertConversation(&Conversation{ConversationID: cid, Name: cid, SourcePlatform: "sms"}); err != nil {
			t.Fatal(err)
		}
	}

	// Pre-existing failed message row in conv-a must NEVER be overwritten by reusing its tmp_mx idempotency key.
	if err := store.UpsertMessage(&Message{
		MessageID: "tmp_mx_failed_old", ConversationID: "conv-a", Body: "old failed",
		IsFromMe: true, Status: "OUTGOING_FAILED:FAILURE_2", TimestampMS: 1000, SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}
	localID, err := store.ReserveGoogleTmpAlias("11111111-1111-4111-8111-111111111111", "tmp_mx_failed_old", "conv-b")
	if err != nil {
		t.Fatalf("ReserveGoogleTmpAlias(colliding message): %v", err)
	}
	if localID != GoogleGeneratedPlaceholderPrefix+"11111111-1111-4111-8111-111111111111" {
		t.Fatalf("localID = %q, want %s...", localID, GoogleGeneratedPlaceholderPrefix)
	}

	// Pre-existing alias row with local_message_id blocks reuse too.
	localFresh, err := store.ReserveGoogleTmpAlias("22222222-2222-4222-8222-222222222222", "tmp_mx_fresh", "conv-a")
	if err != nil || localFresh != "tmp_mx_fresh" {
		t.Fatalf("first ReserveGoogleTmpAlias = (%q, %v), want tmp_mx_fresh", localFresh, err)
	}
	localDupAlias, err := store.ReserveGoogleTmpAlias("33333333-3333-4333-8333-333333333333", "tmp_mx_fresh", "conv-a")
	if err != nil || localDupAlias != GoogleGeneratedPlaceholderPrefix+"33333333-3333-4333-8333-333333333333" {
		t.Fatalf("concurrent ReserveGoogleTmpAlias = (%q, %v), want fresh tmp_om_", localDupAlias, err)
	}

	// Valid active ClaimOutgoingSendKey in same conv allows reuse; wrong conv / non-sending rejects.
	if claimed, _, cerr := store.ClaimOutgoingSendKey("tmp_mx_web_key", "conv-a"); cerr != nil || !claimed {
		t.Fatalf("ClaimOutgoingSendKey = (%v, %v)", claimed, cerr)
	}
	localWrongConv, err := store.ReserveGoogleTmpAlias("44444444-4444-4444-8444-444444444444", "tmp_mx_web_key", "conv-b")
	if err != nil || localWrongConv != GoogleGeneratedPlaceholderPrefix+"44444444-4444-4444-8444-444444444444" {
		t.Fatalf("wrong-conv key reuse = (%q, %v), want tmp_om_", localWrongConv, err)
	}
	localSameConv, err := store.ReserveGoogleTmpAlias("55555555-5555-4555-8555-555555555555", "tmp_mx_web_key", "conv-a")
	if err != nil || localSameConv != "tmp_mx_web_key" {
		t.Fatalf("same-conv active key reuse = (%q, %v), want tmp_mx_web_key", localSameConv, err)
	}
}

func TestReviewRound1Regressions(t *testing.T) {
	t.Run("provisional reassignment restores displaced placeholder including decryption key", func(t *testing.T) {
		store, err := New(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()

		if err := store.UpsertConversation(&Conversation{ConversationID: "c-prov", Name: "Prov", SourcePlatform: "sms"}); err != nil {
			t.Fatal(err)
		}
		const wireA = "aaaaaaaa-0000-4000-8000-00000000000a"
		const wireB = "bbbbbbbb-0000-4000-8000-00000000000b"
		if err := store.RegisterOutgoingTmpAlias(wireA, "tmp_om_A"); err != nil {
			t.Fatal(err)
		}
		if err := store.UpsertMessage(&Message{
			MessageID: "tmp_om_A", ConversationID: "c-prov", Body: "", MediaID: "m-up-A", MimeType: "image/jpeg",
			DecryptionKey: "deadbeefA", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: 1000, SourcePlatform: "sms",
		}); err != nil {
			t.Fatal(err)
		}
		if err := store.RegisterOutgoingTmpAlias(wireB, "tmp_om_B"); err != nil {
			t.Fatal(err)
		}
		if err := store.UpsertMessage(&Message{
			MessageID: "tmp_om_B", ConversationID: "c-prov", Body: "", MediaID: "m-up-B", MimeType: "image/jpeg",
			DecryptionKey: "deadbeefB", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: 1100, SourcePlatform: "sms",
		}); err != nil {
			t.Fatal(err)
		}

		// Untagged echo for send B arrives first: provisionally consumes oldest matching placeholder tmp_om_A.
		if _, err := store.StoreGoogleMessageAndReconcile(&Message{
			MessageID: "canon-B", ConversationID: "c-prov", Body: "", MediaID: "srv-B", MimeType: "image/jpeg",
			IsFromMe: true, Status: "OUTGOING_COMPLETE", TimestampMS: 1200, SourcePlatform: "sms",
		}, "", true); err != nil {
			t.Fatal(err)
		}
		if gotA, _ := store.GetMessageByID("tmp_om_A"); gotA != nil {
			t.Fatalf("tmp_om_A should have been provisionally removed, got %+v", gotA)
		}

		// Tagged update for canon-B arrives with wireB: must delete tmp_om_B, reassign canon-B
		// from wireA -> wireB (exact), and restore tmp_om_A (with DecryptionKey preserved).
		res, err := store.StoreGoogleMessageAndReconcile(&Message{
			MessageID: "canon-B", ConversationID: "c-prov", Body: "", MediaID: "srv-B", MimeType: "image/jpeg",
			IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: 1200, SourcePlatform: "sms",
		}, wireB, true)
		if err != nil {
			t.Fatal(err)
		}
		if res.RestoredPlaceholderID != "tmp_om_A" {
			t.Fatalf("RestoredPlaceholderID = %q, want tmp_om_A", res.RestoredPlaceholderID)
		}
		restoredA, err := store.GetMessageByID("tmp_om_A")
		if err != nil || restoredA == nil || restoredA.DecryptionKey != "deadbeefA" {
			t.Fatalf("restored tmp_om_A = %+v (err=%v), want DecryptionKey=deadbeefA", restoredA, err)
		}
		if gotB, _ := store.GetMessageByID("tmp_om_B"); gotB != nil {
			t.Fatalf("tmp_om_B should have been deleted on exact tag, got %+v", gotB)
		}

		// Later untagged echo for send A now consumes restored tmp_om_A cleanly.
		if _, err := store.StoreGoogleMessageAndReconcile(&Message{
			MessageID: "canon-A", ConversationID: "c-prov", Body: "", MediaID: "srv-A", MimeType: "image/jpeg",
			IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: 1300, SourcePlatform: "sms",
		}, "", true); err != nil {
			t.Fatal(err)
		}
		msgs, err := store.GetMessagesByConversation("c-prov", 10)
		if err != nil || len(msgs) != 2 {
			t.Fatalf("final messages = %+v (err=%v), want 2 canonical messages", msgs, err)
		}
		for _, m := range msgs {
			if strings.HasPrefix(m.MessageID, "tmp_") {
				t.Fatalf("unexpected remaining placeholder: %+v", m)
			}
		}
	})

	t.Run("monotonic db_sequences watermark resists row deletion and preserves post-PR unaliased rows", func(t *testing.T) {
		store, err := New(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()

		if err := store.UpsertConversation(&Conversation{ConversationID: "c-seq", Name: "Seq", SourcePlatform: "sms"}); err != nil {
			t.Fatal(err)
		}
		// Insert pre-dispatch canonical echo and a trailing dummy message that gets deleted (rowid reuse hazard).
		if err := store.UpsertMessage(&Message{
			MessageID: "canon-pre-dispatch", ConversationID: "c-seq", Body: "hello", IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: 1000, SourcePlatform: "sms",
		}); err != nil {
			t.Fatal(err)
		}
		if err := store.UpsertMessage(&Message{
			MessageID: "ephemeral-top", ConversationID: "c-seq", Body: "tmp", IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: 1050, SourcePlatform: "sms",
		}); err != nil {
			t.Fatal(err)
		}
		if err := store.RegisterOutgoingTmpAlias("wire-seq", "tmp_om_seq"); err != nil {
			t.Fatal(err)
		}
		if err := store.DeleteMessageByID("ephemeral-top"); err != nil {
			t.Fatal(err)
		}
		// Insert placeholder AFTER deleting ephemeral-top (would reuse rowid under SQLite max-rowid logic).
		if err := store.UpsertMessage(&Message{
			MessageID: "tmp_om_seq", ConversationID: "c-seq", Body: "hello", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: 1100, SourcePlatform: "sms",
		}); err != nil {
			t.Fatal(err)
		}
		// Post-PR un-aliased row must also survive RepairOrphanTmpMessages.
		if err := store.UpsertMessage(&Message{
			MessageID: "tmp_post_pr_unaliased", ConversationID: "c-seq", Body: "hello", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: 1150, SourcePlatform: "sms",
		}); err != nil {
			t.Fatal(err)
		}

		repaired, err := store.RepairOrphanTmpMessages()
		if err != nil || repaired != 0 {
			t.Fatalf("RepairOrphanTmpMessages = (%d, %v), want (0, nil)", repaired, err)
		}
		for _, id := range []string{"tmp_om_seq", "tmp_post_pr_unaliased"} {
			if m, _ := store.GetMessageByID(id); m == nil {
				t.Fatalf("%s was falsely deleted", id)
			}
		}

		// Out-of-order check on wire-seq must also ignore pre-dispatch canon-pre-dispatch.
		resolved, err := store.RecordOutgoingMessageForWireTmpID(&Message{
			MessageID: "tmp_om_seq", ConversationID: "c-seq", Body: "hello", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: 1100, SourcePlatform: "sms",
		}, "wire-seq", "")
		if err != nil || resolved != "tmp_om_seq" {
			t.Fatalf("RecordOutgoingMessageForWireTmpID = (%q, %v), want tmp_om_seq", resolved, err)
		}
	})

	t.Run("over-30d echoed claim retained while nearby placeholder exists and matched_at protects fresh claims", func(t *testing.T) {
		store, err := New(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()

		if err := store.UpsertConversation(&Conversation{ConversationID: "c-ret", Name: "Ret", SourcePlatform: "sms"}); err != nil {
			t.Fatal(err)
		}
		if err := store.UpsertMessage(&Message{
			MessageID: "canon-35d", ConversationID: "c-ret", Body: "same text", IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: 10_000, SourcePlatform: "sms",
		}); err != nil {
			t.Fatal(err)
		}
		old40d := time.Now().Add(-40 * 24 * time.Hour).UnixMilli()
		old35d := time.Now().Add(-35 * 24 * time.Hour).UnixMilli()
		if _, err := store.db.Exec(`
			INSERT INTO outgoing_tmp_aliases (wire_tmp_id, local_message_id, echoed_message_id, match_kind, after_seq, created_at, matched_at)
			VALUES ('old-claim', 'tmp_consumed', 'canon-35d', 'provisional', 0, ?, ?)
		`, old40d, old35d); err != nil {
			t.Fatal(err)
		}
		// Nearby unpaired placeholder in c-ret: even though old-claim > 30d old, claim must stay
		// intact so RepairOrphanTmpMessages does not re-pair canon-35d with tmp_nearby_pending.
		if err := store.UpsertMessage(&Message{
			MessageID: "tmp_nearby_pending", ConversationID: "c-ret", Body: "same text", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: 12_000, SourcePlatform: "sms",
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := store.db.Exec(`DELETE FROM message_ingest_seq WHERE message_id = 'tmp_nearby_pending'`); err != nil {
			t.Fatal(err)
		}
		repaired, err := store.RepairOrphanTmpMessages()
		if err != nil || repaired != 0 {
			t.Fatalf("RepairOrphanTmpMessages(with retained claim) = (%d, %v), want 0", repaired, err)
		}
		if m, _ := store.GetMessageByID("tmp_nearby_pending"); m == nil {
			t.Fatal("tmp_nearby_pending was falsely matched with already-claimed canon-35d")
		}
		var claimCount int
		if err := store.db.QueryRow(`SELECT COUNT(*) FROM outgoing_tmp_aliases WHERE wire_tmp_id = 'old-claim'`).Scan(&claimCount); err != nil || claimCount != 1 {
			t.Fatalf("claimCount = %d (err=%v), want preserved 1", claimCount, err)
		}

		// Once nearby placeholder is gone, pruning removes the >30d expired claim; meanwhile a
		// fresh-matched alias whose created_at is >30d ago survives thanks to matched_at.
		if err := store.DeleteMessageByID("tmp_nearby_pending"); err != nil {
			t.Fatal(err)
		}
		if _, err := store.db.Exec(`
			INSERT INTO outgoing_tmp_aliases (wire_tmp_id, local_message_id, echoed_message_id, match_kind, after_seq, created_at, matched_at)
			VALUES ('fresh-match-old-create', 'tmp_fresh_match', 'canon-other', 'exact', 0, ?, ?)
		`, old40d, time.Now().UnixMilli()); err != nil {
			t.Fatal(err)
		}
		if _, err := store.RepairOrphanTmpMessages(); err != nil {
			t.Fatal(err)
		}
		if err := store.db.QueryRow(`SELECT COUNT(*) FROM outgoing_tmp_aliases WHERE wire_tmp_id = 'old-claim'`).Scan(&claimCount); err != nil || claimCount != 0 {
			t.Fatalf("expired old-claim without nearby placeholder should be pruned, count=%d err=%v", claimCount, err)
		}
		if err := store.db.QueryRow(`SELECT COUNT(*) FROM outgoing_tmp_aliases WHERE wire_tmp_id = 'fresh-match-old-create'`).Scan(&claimCount); err != nil || claimCount != 1 {
			t.Fatalf("fresh matched_at claim should survive >30d created_at, count=%d err=%v", claimCount, err)
		}
	})

	t.Run("contentless hydration, status transition, failed status guard, and uncaptioned media mismatch", func(t *testing.T) {
		store, err := New(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()

		if err := store.UpsertConversation(&Conversation{ConversationID: "c-hyd", Name: "Hyd", SourcePlatform: "sms"}); err != nil {
			t.Fatal(err)
		}
		for _, m := range []*Message{
			{MessageID: "tmp_hyd", ConversationID: "c-hyd", Body: "hydrated", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: 1000, SourcePlatform: "sms"},
			{MessageID: "tmp_status_tr", ConversationID: "c-hyd", Body: "status step", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: 2000, SourcePlatform: "sms"},
			{MessageID: "tmp_fail_guard", ConversationID: "c-hyd", Body: "failed untagged", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: 3000, SourcePlatform: "sms"},
			{MessageID: "tmp_uncap", ConversationID: "c-hyd", Body: "", MediaID: "up-1", MimeType: "image/jpeg", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: 4000, SourcePlatform: "sms"},
			{MessageID: "tmp_exact_fail", ConversationID: "c-hyd", Body: "exact fail", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: 5000, SourcePlatform: "sms"},
		} {
			if err := store.UpsertMessage(m); err != nil {
				t.Fatal(err)
			}
		}
		if err := store.RegisterOutgoingTmpAlias("wire-exact-fail", "tmp_exact_fail"); err != nil {
			t.Fatal(err)
		}

		// 1. Contentless canonical followed by hydrated update must reconcile tmp_hyd.
		if _, err := store.StoreGoogleMessageAndReconcile(&Message{
			MessageID: "canon-hyd", ConversationID: "c-hyd", Body: "", IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: 1200, SourcePlatform: "sms",
		}, "", true); err != nil {
			t.Fatal(err)
		}
		if m, _ := store.GetMessageByID("tmp_hyd"); m == nil {
			t.Fatal("contentless canon-hyd should not delete tmp_hyd yet")
		}
		if _, err := store.StoreGoogleMessageAndReconcile(&Message{
			MessageID: "canon-hyd", ConversationID: "c-hyd", Body: "hydrated", IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: 1200, SourcePlatform: "sms",
		}, "", true); err != nil {
			t.Fatal(err)
		}
		if m, _ := store.GetMessageByID("tmp_hyd"); m != nil {
			t.Fatalf("hydrated canon-hyd should delete tmp_hyd, got %+v", m)
		}

		// 2. OUTGOING_SENDING then OUTGOING_DELIVERED transition must reconcile tmp_status_tr.
		if _, err := store.StoreGoogleMessageAndReconcile(&Message{
			MessageID: "canon-status-tr", ConversationID: "c-hyd", Body: "status step", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: 2200, SourcePlatform: "sms",
		}, "", true); err != nil {
			t.Fatal(err)
		}
		if m, _ := store.GetMessageByID("tmp_status_tr"); m == nil {
			t.Fatal("OUTGOING_SENDING canon must not trigger fallback deletion yet")
		}
		if _, err := store.StoreGoogleMessageAndReconcile(&Message{
			MessageID: "canon-status-tr", ConversationID: "c-hyd", Body: "status step", IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: 2200, SourcePlatform: "sms",
		}, "", true); err != nil {
			t.Fatal(err)
		}
		if m, _ := store.GetMessageByID("tmp_status_tr"); m != nil {
			t.Fatalf("confirmed status transition should delete tmp_status_tr, got %+v", m)
		}

		// 3. Untagged OUTGOING_FAILED_GENERIC must NOT trigger fallback, while exact wireTmpID DOES delete.
		if _, err := store.StoreGoogleMessageAndReconcile(&Message{
			MessageID: "canon-fail-untagged", ConversationID: "c-hyd", Body: "failed untagged", IsFromMe: true, Status: "OUTGOING_FAILED_GENERIC", TimestampMS: 3200, SourcePlatform: "sms",
		}, "", true); err != nil {
			t.Fatal(err)
		}
		if m, _ := store.GetMessageByID("tmp_fail_guard"); m == nil {
			t.Fatal("untagged OUTGOING_FAILED_GENERIC must not delete tmp_fail_guard")
		}
		if _, err := store.StoreGoogleMessageAndReconcile(&Message{
			MessageID: "canon-fail-exact", ConversationID: "c-hyd", Body: "exact fail", IsFromMe: true, Status: "OUTGOING_FAILED_GENERIC", TimestampMS: 5200, SourcePlatform: "sms",
		}, "wire-exact-fail", true); err != nil {
			t.Fatal(err)
		}
		if m, _ := store.GetMessageByID("tmp_exact_fail"); m != nil {
			t.Fatalf("exact wireTmpID should still delete placeholder on server failure status, got %+v", m)
		}

		// 4. Uncaptioned media placeholder must NOT match captioned media echo.
		if _, err := store.StoreGoogleMessageAndReconcile(&Message{
			MessageID: "canon-cap", ConversationID: "c-hyd", Body: "Check this photo", MediaID: "srv-cap", MimeType: "image/jpeg", IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: 4200, SourcePlatform: "sms",
		}, "", true); err != nil {
			t.Fatal(err)
		}
		if m, _ := store.GetMessageByID("tmp_uncap"); m == nil {
			t.Fatal("uncaptioned tmp_uncap must not match captioned canon-cap")
		}
	})

	t.Run("migrate upgrades non-unique idx_outgoing_tmp_aliases_echoed cleanly", func(t *testing.T) {
		store, err := New(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()

		if _, err := store.db.Exec(`
			DROP INDEX IF EXISTS idx_outgoing_tmp_aliases_echoed;
			CREATE INDEX idx_outgoing_tmp_aliases_echoed ON outgoing_tmp_aliases(echoed_message_id) WHERE echoed_message_id != '';
			INSERT INTO outgoing_tmp_aliases (wire_tmp_id, local_message_id, echoed_message_id, match_kind, created_at, matched_at)
			VALUES
				('dup-prov', 'tmp_1', 'canon-dup', 'provisional', 100, 100),
				('dup-exact', 'tmp_2', 'canon-dup', 'exact', 90, 90);
		`); err != nil {
			t.Fatal(err)
		}
		if err := store.migrate(); err != nil {
			t.Fatalf("migrate upgrading non-unique index: %v", err)
		}
		var idxSQL string
		if err := store.db.QueryRow(`SELECT sql FROM sqlite_master WHERE type = 'index' AND name = 'idx_outgoing_tmp_aliases_echoed'`).Scan(&idxSQL); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(strings.ToUpper(idxSQL), "UNIQUE") {
			t.Fatalf("upgraded index SQL = %q, want UNIQUE", idxSQL)
		}
		var winner string
		if err := store.db.QueryRow(`SELECT wire_tmp_id FROM outgoing_tmp_aliases WHERE echoed_message_id = 'canon-dup'`).Scan(&winner); err != nil || winner != "dup-exact" {
			t.Fatalf("remaining canonical owner = (%q, %v), want dup-exact", winner, err)
		}
	})
}

func TestReviewRound2Regressions(t *testing.T) {
	t.Run("P1-1: exact claim supersedes conflicting same-wire provisional assignment without duplicate restore", func(t *testing.T) {
		store, err := New(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()

		if err := store.UpsertConversation(&Conversation{ConversationID: "c-r2-1", Name: "C1", SourcePlatform: "sms"}); err != nil {
			t.Fatal(err)
		}
		if err := store.RegisterOutgoingTmpAlias("wire-A", "tmp_A"); err != nil {
			t.Fatal(err)
		}
		if err := store.RegisterOutgoingTmpAlias("wire-B", "tmp_B"); err != nil {
			t.Fatal(err)
		}
		if err := store.UpsertMessage(&Message{
			MessageID: "tmp_A", ConversationID: "c-r2-1", Body: "same", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: 1000,
		}); err != nil {
			t.Fatal(err)
		}
		if err := store.UpsertMessage(&Message{
			MessageID: "tmp_B", ConversationID: "c-r2-1", Body: "same", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: 1100,
		}); err != nil {
			t.Fatal(err)
		}

		// Untagged echo for send B provisionally steals wire-A / tmp_A -> canon-B.
		resB, err := store.StoreGoogleMessageAndReconcile(&Message{
			MessageID: "canon-B", ConversationID: "c-r2-1", Body: "same", IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: 1200, SourcePlatform: "sms",
		}, "", false)
		if err != nil || !resB.MatchedFallback {
			t.Fatalf("provisional B echo = (%+v, %v)", resB, err)
		}
		if m, _ := store.GetMessageByID("tmp_A"); m != nil {
			t.Fatalf("tmp_A should be provisionally suppressed: %+v", m)
		}

		// Authoritative tagged echo for send A arrives with wire-A -> canon-A.
		// Exact claim must supersede wire-A's provisional canon-B claim, free canon-B,
		// and NOT restore tmp_A alongside canon-A.
		resA, err := store.StoreGoogleMessageAndReconcile(&Message{
			MessageID: "canon-A", ConversationID: "c-r2-1", Body: "same", IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: 1300, SourcePlatform: "sms",
		}, "wire-A", false)
		if err != nil || !resA.MatchedAlias {
			t.Fatalf("tagged A echo = (%+v, %v)", resA, err)
		}
		if resA.RestoredPlaceholderID != "" {
			t.Fatalf("unexpected RestoredPlaceholderID = %q on same-wire supersede", resA.RestoredPlaceholderID)
		}
		if m, _ := store.GetMessageByID("tmp_A"); m != nil {
			t.Fatalf("tmp_A should remain gone after wire-A exact claim, got %+v", m)
		}
		if echoed, err := store.GetEchoedMessageIDForTmp("tmp_A"); err != nil || echoed != "canon-A" {
			t.Fatalf("wire-A echoed = (%q, %v), want canon-A", echoed, err)
		}

		// When B's tagged echo arrives (wire-B -> canon-B), canon-B is free and tmp_A
		// is still NOT restored alongside canon-A.
		resBTag, err := store.StoreGoogleMessageAndReconcile(&Message{
			MessageID: "canon-B", ConversationID: "c-r2-1", Body: "same", IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: 1200, SourcePlatform: "sms",
		}, "wire-B", false)
		if err != nil || !resBTag.MatchedAlias {
			t.Fatalf("tagged B echo = (%+v, %v)", resBTag, err)
		}
		if m, _ := store.GetMessageByID("tmp_A"); m != nil {
			t.Fatalf("tmp_A was falsely restored when wire-B claimed canon-B: %+v", m)
		}
		if m, _ := store.GetMessageByID("tmp_B"); m != nil {
			t.Fatalf("tmp_B should be deleted after wire-B exact claim: %+v", m)
		}
	})

	t.Run("P1-1b: conflicting exact wireTmpID does not delete placeholder", func(t *testing.T) {
		store, err := New(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()

		if err := store.UpsertConversation(&Conversation{ConversationID: "c-r2-1b", Name: "C1b", SourcePlatform: "sms"}); err != nil {
			t.Fatal(err)
		}
		if err := store.RegisterOutgoingTmpAlias("wire-locked", "tmp_locked"); err != nil {
			t.Fatal(err)
		}
		if _, err := store.StoreGoogleMessageAndReconcile(&Message{
			MessageID: "canon-owner", ConversationID: "c-r2-1b", Body: "hi", IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: 1000, SourcePlatform: "sms",
		}, "wire-locked", false); err != nil {
			t.Fatal(err)
		}
		// Suppose another placeholder with id tmp_locked somehow existed; a second
		// canonical echo claiming wire-locked exact must fail the claim and NOT delete it.
		if err := store.UpsertMessage(&Message{
			MessageID: "tmp_locked", ConversationID: "c-r2-1b", Body: "hi", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: 1000,
		}); err != nil {
			t.Fatal(err)
		}
		deleted, matched, err := store.ResolveAndDeleteTmpPlaceholder("wire-locked", "canon-intruder")
		if err != nil || !matched || deleted != 0 {
			t.Fatalf("ResolveAndDeleteTmpPlaceholder(conflicting exact) = (deleted=%d, matched=%v, err=%v), want deleted=0", deleted, matched, err)
		}
		if m, _ := store.GetMessageByID("tmp_locked"); m == nil {
			t.Fatal("tmp_locked should NOT be deleted when exact claim did not succeed")
		}
	})

	t.Run("P1-2: unregistered tagged echo records exact alias without heuristic theft", func(t *testing.T) {
		store, err := New(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()

		if err := store.UpsertConversation(&Conversation{ConversationID: "c-r2-2", Name: "C2", SourcePlatform: "sms"}); err != nil {
			t.Fatal(err)
		}
		if err := store.UpsertMessage(&Message{
			MessageID: "tmp_legacy_pending", ConversationID: "c-r2-2", Body: "hey", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: 1000, SourcePlatform: "sms",
		}); err != nil {
			t.Fatal(err)
		}

		res, err := store.StoreGoogleMessageAndReconcile(&Message{
			MessageID: "canon-v2-early", ConversationID: "c-r2-2", Body: "hey", IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: 1200, SourcePlatform: "sms",
		}, "v2-unprojected-uuid", false)
		if err != nil {
			t.Fatal(err)
		}
		if !res.RecordedEarlyAlias || res.MatchedFallback || len(res.DeletedPlaceholderIDs) != 0 {
			t.Fatalf("early tagged echo result = %+v, want RecordedEarlyAlias=true only", res)
		}
		if m, _ := store.GetMessageByID("tmp_legacy_pending"); m == nil {
			t.Fatal("unrelated legacy placeholder tmp_legacy_pending was stolen by tagged echo")
		}
	})

	t.Run("P1-4 and P2-4: provisional match returns stable local ID, preserves transcript, and promotes durable refs on exact confirm", func(t *testing.T) {
		store, err := New(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()

		if err := store.UpsertConversation(&Conversation{ConversationID: "c-r2-4", Name: "C4", SourcePlatform: "sms"}); err != nil {
			t.Fatal(err)
		}
		if err := store.RegisterOutgoingTmpAlias("wire-send-4", "tmp_send_4"); err != nil {
			t.Fatal(err)
		}
		if err := store.UpsertMessage(&Message{
			MessageID: "canon-other-4", ConversationID: "c-r2-4", Body: "voice memo", IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: 1200, SourcePlatform: "sms",
		}); err != nil {
			t.Fatal(err)
		}

		// Out-of-order untagged echo matches provisionally: returns stable tmp_send_4,
		// not canon-other-4, and GetEchoedMessageIDForTmp stays empty.
		resolved, err := store.RecordOutgoingMessageForWireTmpID(&Message{
			MessageID: "tmp_send_4", ConversationID: "c-r2-4", Body: "voice memo", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: 1000, SourcePlatform: "sms",
			Transcript: "hello transcript", TranscribedAtMS: 999, TranscriptModel: "whisper-tiny",
		}, "wire-send-4", "")
		if err != nil || resolved != "tmp_send_4" {
			t.Fatalf("RecordOutgoingMessageForWireTmpID(provisional) = (%q, %v), want tmp_send_4", resolved, err)
		}
		if exactID, err := store.GetEchoedMessageIDForTmp("tmp_send_4"); err != nil || exactID != "" {
			t.Fatalf("GetEchoedMessageIDForTmp(provisional) = (%q, %v), want empty", exactID, err)
		}

		// Seed durable references pinned to tmp_send_4 (as web/scheduler/reply do).
		if _, _, err := store.ClaimOutgoingSendKey("tmp_send_4", "c-r2-4"); err != nil {
			t.Fatal(err)
		}
		if err := store.CompleteOutgoingSendKey("tmp_send_4", resolved, OutgoingSendStatusSent); err != nil {
			t.Fatal(err)
		}
		if _, err := store.db.Exec(`
			INSERT INTO scheduled_messages (id, conversation_id, body, reply_to_id, status, sent_message_id)
			VALUES ('sched-4', 'c-r2-4', 'follow-up', 'tmp_send_4', 'sent', 'tmp_send_4')
		`); err != nil {
			t.Fatal(err)
		}
		if err := store.UpsertMessage(&Message{
			MessageID: "reply-to-tmp4", ConversationID: "c-r2-4", Body: "quoting", ReplyToID: "tmp_send_4", IsFromMe: false, TimestampMS: 1500, SourcePlatform: "sms",
		}); err != nil {
			t.Fatal(err)
		}

		// Another exact send claims canon-other-4 -> tmp_send_4 must be restored with its transcript intact!
		resOther, err := store.StoreGoogleMessageAndReconcile(&Message{
			MessageID: "canon-other-4", ConversationID: "c-r2-4", Body: "voice memo", IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: 1200, SourcePlatform: "sms",
		}, "wire-other-4", false)
		if err != nil || resOther.RestoredPlaceholderID != "tmp_send_4" {
			t.Fatalf("reassignment restore = (%+v, %v), want RestoredPlaceholderID=tmp_send_4", resOther, err)
		}
		restored, err := store.GetMessageByID("tmp_send_4")
		if err != nil || restored == nil {
			t.Fatalf("restored tmp_send_4 = (%+v, %v)", restored, err)
		}
		if restored.Transcript != "hello transcript" || restored.TranscribedAtMS != 999 || restored.TranscriptModel != "whisper-tiny" {
			t.Fatalf("restored transcript metadata lost: %+v", restored)
		}

		// Exact confirmation for wire-send-4 promotes durable references to canon-real-4.
		if _, err := store.StoreGoogleMessageAndReconcile(&Message{
			MessageID: "canon-real-4", ConversationID: "c-r2-4", Body: "voice memo", IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: 1600, SourcePlatform: "sms",
		}, "wire-send-4", false); err != nil {
			t.Fatal(err)
		}
		if exactID, err := store.GetEchoedMessageIDForTmp("tmp_send_4"); err != nil || exactID != "canon-real-4" {
			t.Fatalf("GetEchoedMessageIDForTmp(exact) = (%q, %v), want canon-real-4", exactID, err)
		}
		var sendKeyMsgID, schedSentID, schedReplyID, msgReplyID string
		if err := store.db.QueryRow(`SELECT message_id FROM outgoing_send_keys WHERE idempotency_key = 'tmp_send_4'`).Scan(&sendKeyMsgID); err != nil || sendKeyMsgID != "canon-real-4" {
			t.Fatalf("outgoing_send_keys.message_id = (%q, %v), want canon-real-4", sendKeyMsgID, err)
		}
		if err := store.db.QueryRow(`SELECT sent_message_id, reply_to_id FROM scheduled_messages WHERE id = 'sched-4'`).Scan(&schedSentID, &schedReplyID); err != nil || schedSentID != "canon-real-4" || schedReplyID != "canon-real-4" {
			t.Fatalf("scheduled_messages refs = (%q, %q, %v), want canon-real-4", schedSentID, schedReplyID, err)
		}
		if err := store.db.QueryRow(`SELECT reply_to_id FROM messages WHERE message_id = 'reply-to-tmp4'`).Scan(&msgReplyID); err != nil || msgReplyID != "canon-real-4" {
			t.Fatalf("messages.reply_to_id = (%q, %v), want canon-real-4", msgReplyID, err)
		}
	})

	t.Run("P1-3 and P1-5 and P1-6 and P1-7 and P2-3 and P2-5", func(t *testing.T) {
		store, err := New(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()

		// P1-3: DeleteOutgoingTmpAlias must preserve already-echoed aliases.
		if err := store.RegisterOutgoingTmpAlias("wire-del-keep", "tmp_del_keep"); err != nil {
			t.Fatal(err)
		}
		if _, err := store.StoreGoogleMessageAndReconcile(&Message{
			MessageID: "canon-del-keep", ConversationID: "c-r2-mix", Body: "keep", IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: 1000, SourcePlatform: "sms",
		}, "wire-del-keep", false); err != nil {
			t.Fatal(err)
		}
		if err := store.DeleteOutgoingTmpAlias("wire-del-keep"); err != nil {
			t.Fatal(err)
		}
		if exactID, err := store.GetEchoedMessageIDForTmp("tmp_del_keep"); err != nil || exactID != "canon-del-keep" {
			t.Fatalf("DeleteOutgoingTmpAlias removed claimed alias: (%q, %v)", exactID, err)
		}

		// P1-6: Expiry retains >30d provisional snapshots (even with no visible placeholder)
		// and retains >30d claims while another placeholder is provisionally displaced.
		if err := store.UpsertConversation(&Conversation{ConversationID: "c-exp-prov", Name: "Exp", SourcePlatform: "sms"}); err != nil {
			t.Fatal(err)
		}
		if err := store.UpsertMessage(&Message{
			MessageID: "canon-prov-old", ConversationID: "c-exp-prov", Body: "same", IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: 50_000, SourcePlatform: "sms",
		}); err != nil {
			t.Fatal(err)
		}
		if err := store.UpsertMessage(&Message{
			MessageID: "canon-claim-guarded", ConversationID: "c-exp-prov", Body: "same", IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: 51_000, SourcePlatform: "sms",
		}); err != nil {
			t.Fatal(err)
		}
		snapJSON, err := snapshotPlaceholderFromMessage(&Message{
			MessageID: "tmp_hidden_prov", ConversationID: "c-exp-prov", Body: "same", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: 49_500, SourcePlatform: "sms",
		}, 1)
		if err != nil {
			t.Fatal(err)
		}
		old40d := time.Now().Add(-40 * 24 * time.Hour).UnixMilli()
		if _, err := store.db.Exec(`
			INSERT INTO outgoing_tmp_aliases (wire_tmp_id, local_message_id, echoed_message_id, match_kind, provisional_msg_json, after_seq, created_at, matched_at)
			VALUES ('wire-prov-old', 'tmp_hidden_prov', 'canon-prov-old', 'provisional', ?, 0, ?, ?),
			       ('wire-claim-guarded', 'tmp_other_gone', 'canon-claim-guarded', 'exact', '', 0, ?, ?)
		`, snapJSON, old40d, old40d, old40d, old40d); err != nil {
			t.Fatal(err)
		}
		if _, err := store.RepairOrphanTmpMessages(); err != nil {
			t.Fatal(err)
		}
		var retainedCount int
		if err := store.db.QueryRow(`SELECT COUNT(*) FROM outgoing_tmp_aliases WHERE wire_tmp_id IN ('wire-prov-old', 'wire-claim-guarded')`).Scan(&retainedCount); err != nil || retainedCount != 2 {
			t.Fatalf("retained provisional snapshot / guarded claim count = %d (err=%v), want 2", retainedCount, err)
		}

		// P1-7: Status-only update (empty Body/MimeType) reconciles against merged DB row,
		// AND hydration of matching caption after initial contentless/mismatch confirmed update reconciles.
		if err := store.UpsertConversation(&Conversation{ConversationID: "c-r2-7", Name: "C7", SourcePlatform: "sms"}); err != nil {
			t.Fatal(err)
		}
		if err := store.UpsertMessage(&Message{
			MessageID: "tmp_status_only", ConversationID: "c-r2-7", Body: "status body", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: 10_000, SourcePlatform: "sms",
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := store.StoreGoogleMessageAndReconcile(&Message{
			MessageID: "canon-status-only", ConversationID: "c-r2-7", Body: "status body", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: 10_100, SourcePlatform: "sms",
		}, "", false); err != nil {
			t.Fatal(err)
		}
		if m, _ := store.GetMessageByID("tmp_status_only"); m == nil {
			t.Fatal("tmp_status_only should wait while canonical is OUTGOING_SENDING")
		}
		resStatus, err := store.StoreGoogleMessageAndReconcile(&Message{
			MessageID: "canon-status-only", ConversationID: "c-r2-7", Body: "", IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: 10_100, SourcePlatform: "sms",
		}, "", false)
		if err != nil || !resStatus.MatchedFallback {
			t.Fatalf("status-only transition result = (%+v, %v), want MatchedFallback=true", resStatus, err)
		}
		if m, _ := store.GetMessageByID("tmp_status_only"); m != nil {
			t.Fatalf("tmp_status_only should be reconciled on merged-row status transition: %+v", m)
		}

		// Caption hydration after already-confirmed uncaptioned media update:
		if err := store.UpsertMessage(&Message{
			MessageID: "tmp_hydr_cap", ConversationID: "c-r2-7", Body: "beach photo", MimeType: "image/jpeg", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: 20_000, SourcePlatform: "sms",
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := store.StoreGoogleMessageAndReconcile(&Message{
			MessageID: "canon-hydr-cap", ConversationID: "c-r2-7", Body: "", MimeType: "image/jpeg", IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: 20_100, SourcePlatform: "sms",
		}, "", false); err != nil {
			t.Fatal(err)
		}
		if m, _ := store.GetMessageByID("tmp_hydr_cap"); m == nil {
			t.Fatal("tmp_hydr_cap should not match before caption hydrates")
		}
		resHydr, err := store.StoreGoogleMessageAndReconcile(&Message{
			MessageID: "canon-hydr-cap", ConversationID: "c-r2-7", Body: "beach photo", MimeType: "image/jpeg", IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: 20_100, SourcePlatform: "sms",
		}, "", false)
		if err != nil || !resHydr.MatchedFallback {
			t.Fatalf("caption hydration reconcile = (%+v, %v), want MatchedFallback=true", resHydr, err)
		}
		if m, _ := store.GetMessageByID("tmp_hydr_cap"); m != nil {
			t.Fatalf("tmp_hydr_cap should be reconciled once caption hydrates: %+v", m)
		}

		// P2-3: canReuseTmpPlaceholderIDTx avoids outgoing_send_keys.message_id & scheduled_messages refs.
		if _, _, err := store.ClaimOutgoingSendKey("key-owning-reuse", "c-r2-7"); err != nil {
			t.Fatal(err)
		}
		if err := store.CompleteOutgoingSendKey("key-owning-reuse", "tmp_used_send_key", OutgoingSendStatusSent); err != nil {
			t.Fatal(err)
		}
		reusedKey, err := store.ReserveGoogleTmpAlias("wire-reuse-1", "tmp_used_send_key", "c-r2-7")
		if err != nil || reusedKey == "tmp_used_send_key" || !strings.HasPrefix(reusedKey, GoogleGeneratedPlaceholderPrefix) {
			t.Fatalf("ReserveGoogleTmpAlias(outgoing_send_keys.message_id) = (%q, %v), want fresh tmp_om_", reusedKey, err)
		}
		if _, err := store.db.Exec(`
			INSERT INTO scheduled_messages (id, conversation_id, body, status, sent_message_id)
			VALUES ('sched-reuse', 'c-r2-7', 'later', 'sent', 'tmp_used_sched')
		`); err != nil {
			t.Fatal(err)
		}
		reusedSched, err := store.ReserveGoogleTmpAlias("wire-reuse-2", "tmp_used_sched", "c-r2-7")
		if err != nil || reusedSched == "tmp_used_sched" || !strings.HasPrefix(reusedSched, GoogleGeneratedPlaceholderPrefix) {
			t.Fatalf("ReserveGoogleTmpAlias(scheduled_messages) = (%q, %v), want fresh tmp_om_", reusedSched, err)
		}

		// P2-5: MergeConversations updates provisional_msg_json; DeleteConversation deletes aliases.
		if err := store.UpsertConversation(&Conversation{ConversationID: "c-merge-src", Name: "Src", SourcePlatform: "sms"}); err != nil {
			t.Fatal(err)
		}
		if err := store.UpsertConversation(&Conversation{ConversationID: "c-merge-dst", Name: "Dst", SourcePlatform: "sms"}); err != nil {
			t.Fatal(err)
		}
		if err := store.UpsertMessage(&Message{
			MessageID: "canon-merge-1", ConversationID: "c-merge-src", Body: "m", IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: 30_000, SourcePlatform: "sms",
		}); err != nil {
			t.Fatal(err)
		}
		mergeSnap, err := snapshotPlaceholderFromMessage(&Message{
			MessageID: "tmp_merge_src", ConversationID: "c-merge-src", Body: "m", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: 29_900, SourcePlatform: "sms",
		}, 1)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.db.Exec(`
			INSERT INTO outgoing_tmp_aliases (wire_tmp_id, local_message_id, echoed_message_id, match_kind, provisional_msg_json, after_seq, created_at, matched_at)
			VALUES ('wire-merge-1', 'tmp_merge_src', 'canon-merge-1', 'provisional', ?, 0, 1000, 1000)
		`, mergeSnap); err != nil {
			t.Fatal(err)
		}
		if err := store.MergeConversationIDs("c-merge-src", "c-merge-dst"); err != nil {
			t.Fatal(err)
		}
		var migratedConv string
		if err := store.db.QueryRow(`SELECT json_extract(provisional_msg_json, '$.conversation_id') FROM outgoing_tmp_aliases WHERE wire_tmp_id = 'wire-merge-1'`).Scan(&migratedConv); err != nil || migratedConv != "c-merge-dst" {
			t.Fatalf("merged provisional snapshot conversation_id = (%q, %v), want c-merge-dst", migratedConv, err)
		}
		if err := store.DeleteConversation("c-merge-dst"); err != nil {
			t.Fatal(err)
		}
		var leftoverAliases int
		if err := store.db.QueryRow(`SELECT COUNT(*) FROM outgoing_tmp_aliases WHERE wire_tmp_id = 'wire-merge-1'`).Scan(&leftoverAliases); err != nil || leftoverAliases != 0 {
			t.Fatalf("DeleteConversation left %d aliases (err=%v), want 0", leftoverAliases, err)
		}
	})
}

func TestTmpAliasRound3Fixes(t *testing.T) {
	store, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	for _, cid := range []string{"conv-r3-a", "conv-r3-b", "conv-r3-mig", "conv-r3-race", "conv-r3-late", "conv-r3-hist"} {
		if err := store.UpsertConversation(&Conversation{
			ConversationID: cid, Name: cid, SourcePlatform: "sms",
		}); err != nil {
			t.Fatal(err)
		}
	}

	// P2 #1: expected_remote_id must not reconcile or delete placeholders across conversations.
	if err := store.UpsertMessage(&Message{
		MessageID: "tmp_r3_cross_a", ConversationID: "conv-r3-a", Body: "cross", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: 10_000, SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`
		INSERT INTO outgoing_tmp_aliases (wire_tmp_id, local_message_id, expected_remote_id, conversation_id, after_seq, created_at)
		VALUES ('wire-r3-cross', 'tmp_r3_cross_a', 'canon-r3-cross-1', 'conv-r3-a', 0, 1000)
	`); err != nil {
		t.Fatal(err)
	}
	resCross, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-r3-cross-1", ConversationID: "conv-r3-b", Body: "cross", IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: 10_100, SourcePlatform: "sms",
	}, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if resCross.MatchedAlias || resCross.MatchedFallback {
		t.Fatalf("cross-conversation expected_remote_id matched: %+v", resCross)
	}
	if m, _ := store.GetMessageByID("tmp_r3_cross_a"); m == nil {
		t.Fatal("tmp_r3_cross_a was deleted across conversations by StoreGoogleMessageAndReconcile")
	}
	if repaired, err := store.RepairOrphanTmpMessages(); err != nil || repaired != 0 {
		t.Fatalf("RepairOrphanTmpMessages() cross-conv = (%d, %v), want (0, nil)", repaired, err)
	}
	if m, _ := store.GetMessageByID("tmp_r3_cross_a"); m == nil {
		t.Fatal("tmp_r3_cross_a was deleted across conversations by RepairOrphanTmpMessages")
	}
	// Same-conversation expected_remote_id still reconciles on canonical message upsert.
	if err := store.UpsertMessage(&Message{
		MessageID: "tmp_r3_same_a", ConversationID: "conv-r3-a", Body: "same", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: 11_000, SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`
		INSERT INTO outgoing_tmp_aliases (wire_tmp_id, local_message_id, expected_remote_id, conversation_id, after_seq, created_at)
		VALUES ('wire-r3-same', 'tmp_r3_same_a', 'canon-r3-same-1', 'conv-r3-a', 0, 1000)
	`); err != nil {
		t.Fatal(err)
	}
	resSame, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-r3-same-1", ConversationID: "conv-r3-a", Body: "different caption", IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: 11_100, SourcePlatform: "sms",
	}, "", false)
	if err != nil || !resSame.MatchedAlias {
		t.Fatalf("same-conversation expected_remote_id reconcile = (%+v, %v), want MatchedAlias=true", resSame, err)
	}
	if m, _ := store.GetMessageByID("tmp_r3_same_a"); m != nil {
		t.Fatalf("tmp_r3_same_a should have been reconciled within conv-r3-a: %+v", m)
	}

	// P3 #5: ProjectGoogleV2OutgoingMessage bare -> tmp_v2_ migrates references across tables.
	if err := store.UpsertMessage(&Message{
		MessageID: "bare-r3-mig", ConversationID: "conv-r3-mig", Body: "v2 parent", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: 20_000, SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertMessage(&Message{
		MessageID: "reply-r3-child", ConversationID: "conv-r3-mig", Body: "child", ReplyToID: "bare-r3-mig", IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: 20_100, SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.ClaimOutgoingSendKey("key-r3-mig", "conv-r3-mig"); err != nil {
		t.Fatal(err)
	}
	if err := store.CompleteOutgoingSendKey("key-r3-mig", "bare-r3-mig", OutgoingSendStatusSent); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateScheduledMessage(&ScheduledMessage{
		ID: "sched-r3-mig", ConversationID: "conv-r3-mig", Body: "later", SendAt: 99_000, Status: ScheduleStatusSent, CreatedAt: 1000,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkScheduledMessageSent("sched-r3-mig", "bare-r3-mig"); err != nil {
		t.Fatal(err)
	}
	wantPrefixed := GoogleV2PlaceholderID("bare-r3-mig")
	if _, err := store.ProjectGoogleV2OutgoingMessage(&Message{
		MessageID: wantPrefixed, ConversationID: "conv-r3-mig", Body: "v2 parent", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: 20_000, SourcePlatform: "sms",
	}, "bare-r3-mig", ""); err != nil {
		t.Fatal(err)
	}
	if m, _ := store.GetMessageByID("bare-r3-mig"); m != nil {
		t.Fatalf("bare-r3-mig should be removed after projection conversion: %+v", m)
	}
	if replyChild, err := store.GetMessageByID("reply-r3-child"); err != nil || replyChild == nil || replyChild.ReplyToID != wantPrefixed {
		t.Fatalf("reply-r3-child.ReplyToID = (%+v, %v), want %q", replyChild, err, wantPrefixed)
	}
	if keyMig, err := store.GetOutgoingSendKey("key-r3-mig"); err != nil || keyMig == nil || keyMig.MessageID != wantPrefixed {
		t.Fatalf("outgoing_send_keys.message_id = (%+v, %v), want %q", keyMig, err, wantPrefixed)
	}
	if schedMig, err := store.GetScheduledMessage("sched-r3-mig"); err != nil || schedMig == nil || schedMig.SentMessageID != wantPrefixed {
		t.Fatalf("scheduled_messages.sent_message_id = (%+v, %v), want %q", schedMig, err, wantPrefixed)
	}

	// P3 #7: CompleteOutgoingSendKey & MarkScheduledMessageSent resolve exact echoed IDs atomically.
	for _, tc := range []struct {
		wire, local, canon string
	}{
		{"wire-r3-key", "tmp_r3_key_race", "canon-r3-key-race"},
		{"wire-r3-sched", "tmp_r3_sched_race", "canon-r3-sched-race"},
	} {
		if _, err := store.ReserveGoogleTmpAlias(tc.wire, tc.local, "conv-r3-race"); err != nil {
			t.Fatal(err)
		}
		if err := store.UpsertMessage(&Message{
			MessageID: tc.local, ConversationID: "conv-r3-race", Body: tc.wire, IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: 30_000, SourcePlatform: "sms",
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := store.StoreGoogleMessageAndReconcile(&Message{
			MessageID: tc.canon, ConversationID: "conv-r3-race", Body: tc.wire, IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: 30_100, SourcePlatform: "sms",
		}, tc.wire, false); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := store.ClaimOutgoingSendKey("key-r3-race", "conv-r3-race"); err != nil {
		t.Fatal(err)
	}
	if err := store.CompleteOutgoingSendKey("key-r3-race", "tmp_r3_key_race", OutgoingSendStatusSent); err != nil {
		t.Fatal(err)
	}
	if gotKey, err := store.GetOutgoingSendKey("key-r3-race"); err != nil || gotKey == nil || gotKey.MessageID != "canon-r3-key-race" {
		t.Fatalf("CompleteOutgoingSendKey resolved MessageID = (%+v, %v), want canon-r3-key-race", gotKey, err)
	}
	if _, _, err := store.ClaimOutgoingSendKey("key-r3-fail", "conv-r3-race"); err != nil {
		t.Fatal(err)
	}
	if err := store.CompleteOutgoingSendKey("key-r3-fail", "tmp_r3_key_race", OutgoingSendStatusFailed); err != nil {
		t.Fatal(err)
	}
	if gotFail, err := store.GetOutgoingSendKey("key-r3-fail"); err != nil || gotFail == nil || gotFail.MessageID != "tmp_r3_key_race" {
		t.Fatalf("CompleteOutgoingSendKey failed status = (%+v, %v), want tmp_r3_key_race", gotFail, err)
	}
	if err := store.CreateScheduledMessage(&ScheduledMessage{
		ID: "sched-r3-race", ConversationID: "conv-r3-race", Body: "race", SendAt: 99_000, Status: ScheduleStatusSending, CreatedAt: 1000,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkScheduledMessageSent("sched-r3-race", "tmp_r3_sched_race"); err != nil {
		t.Fatal(err)
	}
	if gotSched, err := store.GetScheduledMessage("sched-r3-race"); err != nil || gotSched == nil || gotSched.SentMessageID != "canon-r3-sched-race" {
		t.Fatalf("MarkScheduledMessageSent resolved SentMessageID = (%+v, %v), want canon-r3-sched-race", gotSched, err)
	}

	// Question #1 / Round 4 P3 #1: Pre-existing frame stored without outgoing attribution keeps
	// ingest_seq=0 ("unknown-order") so late attribution cannot hijack a later dispatch heuristically,
	// while its own tagged echo still reconciles cleanly.
	if err := store.UpsertMessage(&Message{
		MessageID: "canon-r3-late", ConversationID: "conv-r3-late", Body: "late attr", IsFromMe: false, Status: "", TimestampMS: 40_000, SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}
	var seqBefore int64
	if err := store.db.QueryRow(`SELECT COALESCE((SELECT ingest_seq FROM message_ingest_seq WHERE message_id = 'canon-r3-late'), 0)`).Scan(&seqBefore); err != nil || seqBefore != 0 {
		t.Fatalf("initial non-outgoing ingest_seq = (%d, %v), want 0", seqBefore, err)
	}
	if _, err := store.ReserveGoogleTmpAlias("wire-r3-late", "tmp_r3_late", "conv-r3-late"); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertMessage(&Message{
		MessageID: "tmp_r3_late", ConversationID: "conv-r3-late", Body: "late attr", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: 40_000, SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}
	resLate, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-r3-late", ConversationID: "conv-r3-late", Body: "late attr", IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: 40_050, SourcePlatform: "sms",
	}, "", false)
	if err != nil || resLate.MatchedFallback {
		t.Fatalf("late outgoing attribution reconcile = (%+v, %v), want MatchedFallback=false (unknown-order stays out of heuristics)", resLate, err)
	}
	var seqAfter int64
	if err := store.db.QueryRow(`SELECT COALESCE((SELECT ingest_seq FROM message_ingest_seq WHERE message_id = 'canon-r3-late'), 0)`).Scan(&seqAfter); err != nil || seqAfter != 0 {
		t.Fatalf("late-attributed ingest_seq = (%d, %v), want 0", seqAfter, err)
	}
	if m, _ := store.GetMessageByID("tmp_r3_late"); m == nil {
		t.Fatal("tmp_r3_late must not be hidden behind unknown-order canon-r3-late")
	}
	resTaggedLate, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-r3-late-app", ConversationID: "conv-r3-late", Body: "late attr", IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: 40_100, SourcePlatform: "sms",
	}, "wire-r3-late", false)
	if err != nil || !resTaggedLate.MatchedAlias {
		t.Fatalf("tagged app echo reconcile = (%+v, %v), want MatchedAlias=true", resTaggedLate, err)
	}
	if m, _ := store.GetMessageByID("tmp_r3_late"); m != nil {
		t.Fatalf("tmp_r3_late should reconcile on its own tagged echo: %+v", m)
	}

	// P3 #9: PlanCorroboratedHistoricalOrphanTmpMessages & RepairCorroboratedHistoricalOrphanTmpMessages.
	if _, _, err := store.ClaimOutgoingSendKey("tmp_hist_sendkey", "conv-r3-hist"); err != nil {
		t.Fatal(err)
	}
	if err := store.CompleteOutgoingSendKey("tmp_hist_sendkey", "tmp_hist_sendkey", OutgoingSendStatusSent); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixMilli()
	for _, spec := range []struct {
		tmpID, canonID, body string
		ts                   int64
	}{
		{"tmp_hist_sendkey", "canon-hist-1", "corrob sendkey", now + 100},
		{"tmp_hist_sched", "canon-hist-2", "corrob sched", now + 200},
		{"tmp_hist_uncorr", "canon-hist-3", "uncorroborated", now + 300},
	} {
		if err := store.UpsertMessage(&Message{
			MessageID: spec.tmpID, ConversationID: "conv-r3-hist", Body: spec.body, IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: spec.ts, SourcePlatform: "sms",
		}); err != nil {
			t.Fatal(err)
		}
		if err := store.UpsertMessage(&Message{
			MessageID: spec.canonID, ConversationID: "conv-r3-hist", Body: spec.body, IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: spec.ts + 500, SourcePlatform: "sms",
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := store.db.Exec(`DELETE FROM message_ingest_seq WHERE message_id IN (?, ?)`, spec.tmpID, spec.canonID); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.CreateScheduledMessage(&ScheduledMessage{
		ID: "sched-r3-hist", ConversationID: "conv-r3-hist", Body: "corrob sched", SendAt: now + 200, Status: ScheduleStatusSent, CreatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkScheduledMessageSent("sched-r3-hist", "tmp_hist_sched"); err != nil {
		t.Fatal(err)
	}

	if repaired, err := store.RepairOrphanTmpMessages(); err != nil || repaired != 0 {
		t.Fatalf("RepairOrphanTmpMessages() historical = (%d, %v), want 0", repaired, err)
	}
	plan, err := store.PlanCorroboratedHistoricalOrphanTmpMessages()
	if err != nil {
		t.Fatal(err)
	}
	if len(plan) != 2 || plan[0].PlaceholderID != "tmp_hist_sendkey" || plan[1].PlaceholderID != "tmp_hist_sched" {
		t.Fatalf("PlanCorroboratedHistoricalOrphanTmpMessages() = %+v, want [tmp_hist_sendkey, tmp_hist_sched]", plan)
	}
	removed, err := store.RepairCorroboratedHistoricalOrphanTmpMessages()
	if err != nil || removed != 2 {
		t.Fatalf("RepairCorroboratedHistoricalOrphanTmpMessages() = (%d, %v), want (2, nil)", removed, err)
	}
	if m, _ := store.GetMessageByID("tmp_hist_uncorr"); m == nil {
		t.Fatal("uncorroborated historical placeholder tmp_hist_uncorr must not be deleted")
	}
}

func TestTmpAliasRound4Fixes(t *testing.T) {
	store, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	for _, cid := range []string{"conv-r4-old", "conv-r4-new", "conv-r4-v2", "conv-r4-plan"} {
		if err := store.UpsertConversation(&Conversation{
			ConversationID: cid, Name: cid, SourcePlatform: "sms",
		}); err != nil {
			t.Fatal(err)
		}
	}

	// P2: Tagged echo with a reused canonical Google ID retires older exact claims (cross-thread and same-thread).
	if _, err := store.ReserveGoogleTmpAlias("wire-r4-old", "tmp_r4_old", "conv-r4-old"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-r4-shared", ConversationID: "conv-r4-old", Body: "before reset", IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: 1000, SourcePlatform: "sms",
	}, "wire-r4-old", false); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ReserveGoogleTmpAlias("wire-r4-new", "tmp_r4_new", "conv-r4-new"); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertMessage(&Message{
		MessageID: "tmp_r4_new", ConversationID: "conv-r4-new", Body: "after reset", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: 2000, SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}
	resReuse, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-r4-shared", ConversationID: "conv-r4-new", Body: "after reset", IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: 2100, SourcePlatform: "sms",
	}, "wire-r4-new", false)
	if err != nil || !resReuse.MatchedAlias || len(resReuse.DeletedPlaceholderIDs) != 1 || resReuse.DeletedPlaceholderIDs[0] != "tmp_r4_new" {
		t.Fatalf("ID reuse tagged echo = (%+v, %v), want MatchedAlias=true deleting tmp_r4_new", resReuse, err)
	}
	if m, _ := store.GetMessageByID("tmp_r4_new"); m != nil {
		t.Fatalf("tmp_r4_new should be deleted after ID reuse tagged echo: %+v", m)
	}
	if echoed, err := store.GetEchoedMessageIDForTmp("tmp_r4_new"); err != nil || echoed != "canon-r4-shared" {
		t.Fatalf("GetEchoedMessageIDForTmp(tmp_r4_new) = (%q, %v), want canon-r4-shared", echoed, err)
	}
	var oldAliasCount int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM outgoing_tmp_aliases WHERE wire_tmp_id = 'wire-r4-old'`).Scan(&oldAliasCount); err != nil || oldAliasCount != 0 {
		t.Fatalf("old exact alias wire-r4-old count = (%d, %v), want 0 (retired)", oldAliasCount, err)
	}
	// Repeat ID reuse within the same thread (conv-r4-new).
	if _, err := store.ReserveGoogleTmpAlias("wire-r4-same2", "tmp_r4_same2", "conv-r4-new"); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertMessage(&Message{
		MessageID: "tmp_r4_same2", ConversationID: "conv-r4-new", Body: "second reset", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: 3000, SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}
	resSameReuse, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-r4-shared", ConversationID: "conv-r4-new", Body: "second reset", IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: 3100, SourcePlatform: "sms",
	}, "wire-r4-same2", false)
	if err != nil || !resSameReuse.MatchedAlias || len(resSameReuse.DeletedPlaceholderIDs) != 1 || resSameReuse.DeletedPlaceholderIDs[0] != "tmp_r4_same2" {
		t.Fatalf("same-thread ID reuse = (%+v, %v), want tmp_r4_same2 deleted", resSameReuse, err)
	}

	// P3 #7: ProjectGoogleV2OutgoingMessage migrates bare-ID references on expected-ID and out-of-order paths.
	// Path A: expectedRemote != ""
	for _, m := range []*Message{
		{MessageID: "bare-r4-exp", ConversationID: "conv-r4-v2", Body: "exp bare", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: 10_000, SourcePlatform: "sms"},
		{MessageID: "canon-r4-exp", ConversationID: "conv-r4-v2", Body: "exp bare", IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: 10_100, SourcePlatform: "sms"},
		{MessageID: "reply-r4-exp", ConversationID: "conv-r4-v2", Body: "quote", ReplyToID: "bare-r4-exp", IsFromMe: false, TimestampMS: 10_200, SourcePlatform: "sms"},
	} {
		if err := store.UpsertMessage(m); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := store.ClaimOutgoingSendKey("key-r4-exp", "conv-r4-v2"); err != nil {
		t.Fatal(err)
	}
	if err := store.CompleteOutgoingSendKey("key-r4-exp", "bare-r4-exp", OutgoingSendStatusSent); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateScheduledMessage(&ScheduledMessage{
		ID: "sched-r4-exp", ConversationID: "conv-r4-v2", Body: "sched exp", ReplyToID: "bare-r4-exp", SendAt: 99_000, Status: ScheduleStatusSent, CreatedAt: 1000,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkScheduledMessageSent("sched-r4-exp", "bare-r4-exp"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ProjectGoogleV2OutgoingMessage(&Message{
		MessageID: GoogleV2PlaceholderID("bare-r4-exp"), ConversationID: "conv-r4-v2", Body: "exp bare", IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: 10_100, SourcePlatform: "sms",
	}, "bare-r4-exp", "canon-r4-exp"); err != nil {
		t.Fatal(err)
	}
	if m, _ := store.GetMessageByID("bare-r4-exp"); m != nil {
		t.Fatalf("bare-r4-exp should be deleted on expectedRemote projection: %+v", m)
	}
	if r, err := store.GetMessageByID("reply-r4-exp"); err != nil || r == nil || r.ReplyToID != "canon-r4-exp" {
		t.Fatalf("reply-r4-exp.ReplyToID = (%+v, %v), want canon-r4-exp", r, err)
	}
	if k, err := store.GetOutgoingSendKey("key-r4-exp"); err != nil || k == nil || k.MessageID != "canon-r4-exp" {
		t.Fatalf("key-r4-exp.MessageID = (%+v, %v), want canon-r4-exp", k, err)
	}
	if sm, err := store.GetScheduledMessage("sched-r4-exp"); err != nil || sm == nil || sm.SentMessageID != "canon-r4-exp" || sm.ReplyToID != "canon-r4-exp" {
		t.Fatalf("sched-r4-exp = (%+v, %v), want SentMessageID & ReplyToID == canon-r4-exp", sm, err)
	}

	// Path B: out-of-order tagged echo arrived before legacy bare row was replaced.
	if _, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-r4-ooo", ConversationID: "conv-r4-v2", Body: "ooo bare", IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: 11_100, SourcePlatform: "sms",
	}, "bare-r4-ooo", false); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertMessage(&Message{
		MessageID: "bare-r4-ooo", ConversationID: "conv-r4-v2", Body: "ooo bare", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: 11_000, SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertMessage(&Message{
		MessageID: "reply-r4-ooo", ConversationID: "conv-r4-v2", Body: "quote ooo", ReplyToID: "bare-r4-ooo", IsFromMe: false, TimestampMS: 11_200, SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.ClaimOutgoingSendKey("key-r4-ooo", "conv-r4-v2"); err != nil {
		t.Fatal(err)
	}
	if err := store.CompleteOutgoingSendKey("key-r4-ooo", "bare-r4-ooo", OutgoingSendStatusSent); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateScheduledMessage(&ScheduledMessage{
		ID: "sched-r4-ooo", ConversationID: "conv-r4-v2", Body: "sched ooo", ReplyToID: "bare-r4-ooo", SendAt: 99_000, Status: ScheduleStatusSent, CreatedAt: 1000,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkScheduledMessageSent("sched-r4-ooo", "bare-r4-ooo"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ProjectGoogleV2OutgoingMessage(&Message{
		MessageID: GoogleV2PlaceholderID("bare-r4-ooo"), ConversationID: "conv-r4-v2", Body: "ooo bare", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: 11_000, SourcePlatform: "sms",
	}, "bare-r4-ooo", ""); err != nil {
		t.Fatal(err)
	}
	if m, _ := store.GetMessageByID("bare-r4-ooo"); m != nil {
		t.Fatalf("bare-r4-ooo should be deleted on out-of-order projection: %+v", m)
	}
	if r, err := store.GetMessageByID("reply-r4-ooo"); err != nil || r == nil || r.ReplyToID != "canon-r4-ooo" {
		t.Fatalf("reply-r4-ooo.ReplyToID = (%+v, %v), want canon-r4-ooo", r, err)
	}
	if k, err := store.GetOutgoingSendKey("key-r4-ooo"); err != nil || k == nil || k.MessageID != "canon-r4-ooo" {
		t.Fatalf("key-r4-ooo.MessageID = (%+v, %v), want canon-r4-ooo", k, err)
	}
	if sm, err := store.GetScheduledMessage("sched-r4-ooo"); err != nil || sm == nil || sm.SentMessageID != "canon-r4-ooo" || sm.ReplyToID != "canon-r4-ooo" {
		t.Fatalf("sched-r4-ooo = (%+v, %v), want SentMessageID & ReplyToID == canon-r4-ooo", sm, err)
	}

	// P3 #3 & P3 #4: PlanTmpPlaceholderRepair / ApplyTmpPlaceholderRepair parity, canonical links vs send-window opt-in, ambiguity rejection, and no unplanned alias expiry.
	now := time.Now().UnixMilli()
	old40d := time.Now().Add(-40 * 24 * time.Hour).UnixMilli()
	if _, err := store.db.Exec(`
		INSERT INTO outgoing_tmp_aliases (wire_tmp_id, local_message_id, echoed_message_id, conversation_id, match_kind, after_seq, created_at, matched_at)
		VALUES ('wire-r4-expired-unplanned', 'tmp_expired_none', '', 'conv-r4-plan', '', 0, ?, 0)
	`, old40d); err != nil {
		t.Fatal(err)
	}

	// Seed expected_remote item (in conv-r4-plan).
	if err := store.UpsertMessage(&Message{
		MessageID: "tmp_plan_exp", ConversationID: "conv-r4-plan", Body: "exp item", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: now + 50, SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertMessage(&Message{
		MessageID: "canon-plan-exp", ConversationID: "conv-r4-plan", Body: "exp item", IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: now + 60, SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`
		INSERT INTO outgoing_tmp_aliases (wire_tmp_id, local_message_id, expected_remote_id, conversation_id, after_seq, created_at)
		VALUES ('wire-plan-exp', 'tmp_plan_exp', 'canon-plan-exp', 'conv-r4-plan', -1, ?)
	`, now); err != nil {
		t.Fatal(err)
	}

	// Seed canonically linked send key, unique corroborated send-window pair, and ambiguous pair (2 matching canonicals).
	for _, spec := range []struct {
		keyID, msgID, tmpID, canonID, body string
		ts                                 int64
	}{
		{"tmp_plan_linked", "canon-plan-linked", "tmp_plan_linked", "canon-plan-linked", "linked body", now + 100},
		{"tmp_plan_win", "tmp_plan_win", "tmp_plan_win", "canon-plan-win", "window unique body", now + 200},
		{"tmp_plan_ambig", "tmp_plan_ambig", "tmp_plan_ambig", "canon-plan-ambig-1", "ambiguous body", now + 300},
	} {
		if _, _, err := store.ClaimOutgoingSendKey(spec.keyID, "conv-r4-plan"); err != nil {
			t.Fatal(err)
		}
		if err := store.CompleteOutgoingSendKey(spec.keyID, spec.msgID, OutgoingSendStatusSent); err != nil {
			t.Fatal(err)
		}
		if err := store.UpsertMessage(&Message{
			MessageID: spec.tmpID, ConversationID: "conv-r4-plan", Body: spec.body, IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: spec.ts, SourcePlatform: "sms",
		}); err != nil {
			t.Fatal(err)
		}
		if err := store.UpsertMessage(&Message{
			MessageID: spec.canonID, ConversationID: "conv-r4-plan", Body: spec.body, IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: spec.ts + 50, SourcePlatform: "sms",
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := store.db.Exec(`DELETE FROM message_ingest_seq WHERE message_id IN (?, ?)`, spec.tmpID, spec.canonID); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.UpsertMessage(&Message{
		MessageID: "canon-plan-ambig-2", ConversationID: "conv-r4-plan", Body: "ambiguous body", IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: now + 360, SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`DELETE FROM message_ingest_seq WHERE message_id = 'canon-plan-ambig-2'`); err != nil {
		t.Fatal(err)
	}

	// Default plan (includeSendWindow=false): includes only expected_remote and linked_send_key (never unlinked window or ambiguous).
	strictPlan, err := store.PlanTmpPlaceholderRepair(false)
	if err != nil {
		t.Fatal(err)
	}
	if len(strictPlan) != 2 || strictPlan[0].PlaceholderID != "tmp_plan_exp" || strictPlan[1].PlaceholderID != "tmp_plan_linked" {
		t.Fatalf("PlanTmpPlaceholderRepair(false) = %+v, want [tmp_plan_exp, tmp_plan_linked]", strictPlan)
	}
	strictRemoved, err := store.ApplyTmpPlaceholderRepair(strictPlan)
	if err != nil || strictRemoved != 2 {
		t.Fatalf("ApplyTmpPlaceholderRepair(strictPlan) = (%d, %v), want (2, nil)", strictRemoved, err)
	}
	// Must NOT prune unplanned expired alias or unlinked/ambiguous placeholders.
	var expiredStill int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM outgoing_tmp_aliases WHERE wire_tmp_id = 'wire-r4-expired-unplanned'`).Scan(&expiredStill); err != nil || expiredStill != 1 {
		t.Fatalf("unplanned expired alias count = (%d, %v), want 1 preserved", expiredStill, err)
	}
	if m, _ := store.GetMessageByID("tmp_plan_win"); m == nil {
		t.Fatal("tmp_plan_win must remain under strict plan")
	}

	// With includeSendWindow=true: includes unique corroborated tmp_plan_win, still skips ambiguous tmp_plan_ambig.
	heuristicPlan, err := store.PlanTmpPlaceholderRepair(true)
	if err != nil {
		t.Fatal(err)
	}
	if len(heuristicPlan) != 1 || heuristicPlan[0].PlaceholderID != "tmp_plan_win" || heuristicPlan[0].Kind != "corroborated_send_window" {
		t.Fatalf("PlanTmpPlaceholderRepair(true) = %+v, want [tmp_plan_win (corroborated_send_window)]", heuristicPlan)
	}
	heuristicRemoved, err := store.ApplyTmpPlaceholderRepair(heuristicPlan)
	if err != nil || heuristicRemoved != 1 {
		t.Fatalf("ApplyTmpPlaceholderRepair(heuristicPlan) = (%d, %v), want (1, nil)", heuristicRemoved, err)
	}
	if m, _ := store.GetMessageByID("tmp_plan_ambig"); m == nil {
		t.Fatal("ambiguous tmp_plan_ambig must not be matched or deleted")
	}
}

func TestTmpAliasRound5Fixes(t *testing.T) {
	store, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	for _, cid := range []string{"conv-r5-p2", "conv-r5-p3", "conv-r5-mut", "conv-r5-dual"} {
		if err := store.UpsertConversation(&Conversation{
			ConversationID: cid, Name: cid, SourcePlatform: "sms",
		}); err != nil {
			t.Fatal(err)
		}
	}

	now := time.Now().UnixMilli()

	// Round 5 P2: expected_remote lookups/repairs/projections never evict another send's exact tagged claim B -> C,
	// whereas a new authoritative tagged echo D -> C still retires B cleanly.
	if _, err := store.ReserveGoogleTmpAlias("wire-r5-b", "tmp_r5_b", "conv-r5-p2"); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertMessage(&Message{
		MessageID: "tmp_r5_b", ConversationID: "conv-r5-p2", Body: "p2 msg", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: now + 10, SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-r5-c", ConversationID: "conv-r5-p2", Body: "p2 msg", IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: now + 20, SourcePlatform: "sms",
	}, "wire-r5-b", false); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertMessage(&Message{
		MessageID: "tmp_r5_a", ConversationID: "conv-r5-p2", Body: "p2 msg", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: now - 100, SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`
		INSERT INTO outgoing_tmp_aliases (wire_tmp_id, local_message_id, expected_remote_id, conversation_id, after_seq, created_at)
		VALUES ('wire-r5-a', 'tmp_r5_a', 'canon-r5-c', 'conv-r5-p2', -1, ?)
	`, now-100); err != nil {
		t.Fatal(err)
	}

	// Untagged reconcile, V2 expectedRemote projection, PlanTmpPlaceholderRepair, and RepairOrphanTmpMessagesWithOptions must all leave B -> C and tmp_r5_a intact.
	if _, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-r5-c", ConversationID: "conv-r5-p2", Body: "p2 msg", IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: now + 20, SourcePlatform: "sms",
	}, "", false); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ProjectGoogleV2OutgoingMessage(&Message{
		MessageID: GoogleV2PlaceholderID("wire-r5-a"), ConversationID: "conv-r5-p2", Body: "p2 msg", IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: now + 30, SourcePlatform: "sms",
	}, "wire-r5-a", "canon-r5-c"); err != nil {
		t.Fatal(err)
	}
	p2Plan, err := store.PlanTmpPlaceholderRepair(false)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range p2Plan {
		if item.PlaceholderID == "tmp_r5_a" {
			t.Fatalf("PlanTmpPlaceholderRepair should skip conflicted expected_remote tmp_r5_a, got %+v", item)
		}
	}
	if repaired, err := store.RepairOrphanTmpMessagesWithOptions(RepairOrphanOptions{IncludeHistoricalUnaliased: true}); err != nil || repaired != 0 {
		t.Fatalf("RepairOrphanTmpMessagesWithOptions = (%d, %v), want (0, nil)", repaired, err)
	}
	if m, _ := store.GetMessageByID("tmp_r5_a"); m == nil {
		t.Fatal("tmp_r5_a must remain when canon-r5-c is already claimed by wire-r5-b")
	}
	var bOwner string
	if err := store.db.QueryRow(`SELECT wire_tmp_id FROM outgoing_tmp_aliases WHERE echoed_message_id = 'canon-r5-c'`).Scan(&bOwner); err != nil || bOwner != "wire-r5-b" {
		t.Fatalf("exact claim owner for canon-r5-c = (%q, %v), want wire-r5-b", bOwner, err)
	}

	// Authoritative tagged echo D -> C still retires exact claim B -> C.
	if _, err := store.ReserveGoogleTmpAlias("wire-r5-d", "tmp_r5_d", "conv-r5-p2"); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertMessage(&Message{
		MessageID: "tmp_r5_d", ConversationID: "conv-r5-p2", Body: "p2 msg", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: now + 40, SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}
	resD, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-r5-c", ConversationID: "conv-r5-p2", Body: "p2 msg", IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: now + 50, SourcePlatform: "sms",
	}, "wire-r5-d", false)
	if err != nil || !resD.MatchedAlias {
		t.Fatalf("authoritative tagged echo D -> C = (%+v, %v), want MatchedAlias=true", resD, err)
	}
	if m, _ := store.GetMessageByID("tmp_r5_d"); m != nil {
		t.Fatalf("tmp_r5_d should be deleted by tagged echo D -> C: %+v", m)
	}
	if err := store.db.QueryRow(`SELECT wire_tmp_id FROM outgoing_tmp_aliases WHERE echoed_message_id = 'canon-r5-c'`).Scan(&bOwner); err != nil || bOwner != "wire-r5-d" {
		t.Fatalf("exact claim owner after tagged D -> C = (%q, %v), want wire-r5-d", bOwner, err)
	}

	// Round 5 P3 #1: Pass 1 reserves linked_send_key canonical C before Pass 2 evaluates older corroborated send-window placeholder.
	if _, _, err := store.ClaimOutgoingSendKey("tmp_r5_win", "conv-r5-p3"); err != nil {
		t.Fatal(err)
	}
	if err := store.CompleteOutgoingSendKey("tmp_r5_win", "tmp_r5_win", OutgoingSendStatusSent); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.ClaimOutgoingSendKey("tmp_r5_linked", "conv-r5-p3"); err != nil {
		t.Fatal(err)
	}
	if err := store.CompleteOutgoingSendKey("tmp_r5_linked", "canon-r5-p3-c", OutgoingSendStatusSent); err != nil {
		t.Fatal(err)
	}
	for _, m := range []*Message{
		{MessageID: "tmp_r5_win", ConversationID: "conv-r5-p3", Body: "same historical text", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: now + 100, SourcePlatform: "sms"},
		{MessageID: "canon-r5-p3-b", ConversationID: "conv-r5-p3", Body: "same historical text", IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: now + 120, SourcePlatform: "sms"},
		{MessageID: "tmp_r5_linked", ConversationID: "conv-r5-p3", Body: "same historical text", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: now + 200, SourcePlatform: "sms"},
		{MessageID: "canon-r5-p3-c", ConversationID: "conv-r5-p3", Body: "same historical text", IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: now + 220, SourcePlatform: "sms"},
	} {
		if err := store.UpsertMessage(m); err != nil {
			t.Fatal(err)
		}
		if _, err := store.db.Exec(`DELETE FROM message_ingest_seq WHERE message_id = ?`, m.MessageID); err != nil {
			t.Fatal(err)
		}
	}
	p3Plan, err := store.PlanTmpPlaceholderRepair(true)
	if err != nil {
		t.Fatal(err)
	}
	kindByPlaceholder := make(map[string]HistoricalTmpRepairPair)
	for _, item := range p3Plan {
		if item.ConversationID == "conv-r5-p3" {
			kindByPlaceholder[item.PlaceholderID] = item
		}
	}
	if got := kindByPlaceholder["tmp_r5_linked"]; got.CanonicalID != "canon-r5-p3-c" || got.Kind != "linked_send_key" {
		t.Fatalf("tmp_r5_linked plan = %+v, want CanonicalID=canon-r5-p3-c Kind=linked_send_key", got)
	}
	if got := kindByPlaceholder["tmp_r5_win"]; got.CanonicalID != "canon-r5-p3-b" || got.Kind != "corroborated_send_window" {
		t.Fatalf("tmp_r5_win plan = %+v, want CanonicalID=canon-r5-p3-b Kind=corroborated_send_window", got)
	}
	if removed, err := store.ApplyTmpPlaceholderRepair([]HistoricalTmpRepairPair{
		kindByPlaceholder["tmp_r5_linked"],
		kindByPlaceholder["tmp_r5_win"],
	}); err != nil || removed != 2 {
		t.Fatalf("ApplyTmpPlaceholderRepair(conv-r5-p3) = (%d, %v), want (2, nil)", removed, err)
	}

	// Round 5 P3 #2: ApplyTmpPlaceholderRepair revalidates full match inside tx and skips mutated pairs.
	if _, _, err := store.ClaimOutgoingSendKey("tmp_r5_mut", "conv-r5-mut"); err != nil {
		t.Fatal(err)
	}
	if err := store.CompleteOutgoingSendKey("tmp_r5_mut", "canon-r5-mut", OutgoingSendStatusSent); err != nil {
		t.Fatal(err)
	}
	for _, m := range []*Message{
		{MessageID: "tmp_r5_mut", ConversationID: "conv-r5-mut", Body: "before edit", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: now + 300, SourcePlatform: "sms"},
		{MessageID: "canon-r5-mut", ConversationID: "conv-r5-mut", Body: "before edit", IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: now + 320, SourcePlatform: "sms"},
	} {
		if err := store.UpsertMessage(m); err != nil {
			t.Fatal(err)
		}
		if _, err := store.db.Exec(`DELETE FROM message_ingest_seq WHERE message_id = ?`, m.MessageID); err != nil {
			t.Fatal(err)
		}
	}
	mutPlan, err := store.PlanTmpPlaceholderRepair(false)
	if err != nil {
		t.Fatal(err)
	}
	var mutItems []HistoricalTmpRepairPair
	for _, item := range mutPlan {
		if item.ConversationID == "conv-r5-mut" {
			mutItems = append(mutItems, item)
		}
	}
	if len(mutItems) != 1 || mutItems[0].PlaceholderID != "tmp_r5_mut" {
		t.Fatalf("conv-r5-mut plan = %+v, want [tmp_r5_mut]", mutItems)
	}
	if _, err := store.db.Exec(`UPDATE messages SET body = 'changed before apply' WHERE message_id = 'tmp_r5_mut'`); err != nil {
		t.Fatal(err)
	}
	if removed, err := store.ApplyTmpPlaceholderRepair(mutItems); err != nil || removed != 0 {
		t.Fatalf("ApplyTmpPlaceholderRepair after mutation = (%d, %v), want (0, nil)", removed, err)
	}
	if m, _ := store.GetMessageByID("tmp_r5_mut"); m == nil {
		t.Fatal("mutated tmp_r5_mut must not be deleted by ApplyTmpPlaceholderRepair")
	}

	// Round 5 P3 #3: PlanTmpPlaceholderRepair lists both bare and tmp_v2_ placeholders for expected_remote aliases and Apply deletes only listed IDs.
	for _, m := range []*Message{
		{MessageID: "tmp_r5_dual", ConversationID: "conv-r5-dual", Body: "dual exp", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: now + 400, SourcePlatform: "sms"},
		{MessageID: GoogleV2PlaceholderID("wire-r5-dual"), ConversationID: "conv-r5-dual", Body: "dual exp", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: now + 400, SourcePlatform: "sms"},
		{MessageID: "canon-r5-dual", ConversationID: "conv-r5-dual", Body: "dual exp", IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: now + 420, SourcePlatform: "sms"},
	} {
		if err := store.UpsertMessage(m); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.db.Exec(`
		INSERT INTO outgoing_tmp_aliases (wire_tmp_id, local_message_id, expected_remote_id, conversation_id, after_seq, created_at)
		VALUES ('wire-r5-dual', 'tmp_r5_dual', 'canon-r5-dual', 'conv-r5-dual', -1, ?)
	`, now+400); err != nil {
		t.Fatal(err)
	}
	fullPlan, err := store.PlanTmpPlaceholderRepair(false)
	if err != nil {
		t.Fatal(err)
	}
	var dualPlan []HistoricalTmpRepairPair
	for _, item := range fullPlan {
		if item.ConversationID == "conv-r5-dual" {
			dualPlan = append(dualPlan, item)
		}
	}
	if len(dualPlan) != 2 {
		t.Fatalf("conv-r5-dual plan len = %d (%+v), want 2 placeholders listed", len(dualPlan), dualPlan)
	}
	if removed, err := store.ApplyTmpPlaceholderRepair(dualPlan[:1]); err != nil || removed != 1 {
		t.Fatalf("ApplyTmpPlaceholderRepair(dualPlan[:1]) = (%d, %v), want (1, nil)", removed, err)
	}
	if m, _ := store.GetMessageByID(dualPlan[0].PlaceholderID); m != nil {
		t.Fatalf("dualPlan[0] %q should be deleted: %+v", dualPlan[0].PlaceholderID, m)
	}
	if m, _ := store.GetMessageByID(dualPlan[1].PlaceholderID); m == nil {
		t.Fatalf("dualPlan[1] %q must stay intact when only dualPlan[:1] was applied", dualPlan[1].PlaceholderID)
	}
	if removed, err := store.ApplyTmpPlaceholderRepair(dualPlan[1:]); err != nil || removed != 1 {
		t.Fatalf("ApplyTmpPlaceholderRepair(dualPlan[1:]) = (%d, %v), want (1, nil)", removed, err)
	}
	if m, _ := store.GetMessageByID(dualPlan[1].PlaceholderID); m != nil {
		t.Fatalf("dualPlan[1] %q should be deleted after second apply: %+v", dualPlan[1].PlaceholderID, m)
	}
}

func TestTmpAliasRound6Fixes(t *testing.T) {
	store, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	for _, cid := range []string{"conv-r6-v2", "conv-r6-prio", "conv-r6-ambig"} {
		if err := store.UpsertConversation(&Conversation{
			ConversationID: cid, Name: cid, SourcePlatform: "sms",
		}); err != nil {
			t.Fatal(err)
		}
	}

	now := time.Now().UnixMilli()

	// Round 6 P1 + P3 MatchedAlias: when another exact claim already owns
	// resultRemoteID after an ID reset, ProjectGoogleV2OutgoingMessage falls through
	// and inserts the V2 placeholder instead of dropping the send, and an untagged
	// StoreGoogleMessageAndReconcile reports MatchedAlias=false on claim refusal.
	if _, err := store.ReserveGoogleTmpAlias("wire-r6-old", "tmp_r6_old", "conv-r6-v2"); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertMessage(&Message{
		MessageID: "tmp_r6_old", ConversationID: "conv-r6-v2", Body: "old send", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: now, SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-r6-c", ConversationID: "conv-r6-v2", Body: "old send", IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: now + 10, SourcePlatform: "sms",
	}, "wire-r6-old", false); err != nil {
		t.Fatal(err)
	}

	v2PlaceholderID := GoogleV2PlaceholderID("wire-r6-new")
	projRes, err := store.ProjectGoogleV2OutgoingMessage(&Message{
		MessageID: v2PlaceholderID, ConversationID: "conv-r6-v2", Body: "new v2 send", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: now + 100, SourcePlatform: "sms",
	}, "wire-r6-new", "canon-r6-c")
	if err != nil {
		t.Fatalf("ProjectGoogleV2OutgoingMessage: %v", err)
	}
	if projRes.ResolvedID != v2PlaceholderID || !projRes.NotifyEvents {
		t.Fatalf("ProjectGoogleV2OutgoingMessage on refused claim = %+v, want ResolvedID=%q NotifyEvents=true", projRes, v2PlaceholderID)
	}
	if m, _ := store.GetMessageByID(v2PlaceholderID); m == nil || m.Body != "new v2 send" {
		t.Fatalf("expected V2 placeholder %q to be inserted on refused claim, got %+v", v2PlaceholderID, m)
	}

	untaggedRes, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-r6-c", ConversationID: "conv-r6-v2", Body: "old send", IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: now + 10, SourcePlatform: "sms",
	}, "", false)
	if err != nil {
		t.Fatalf("StoreGoogleMessageAndReconcile(untagged): %v", err)
	}
	if untaggedRes.MatchedAlias || len(untaggedRes.DeletedPlaceholderIDs) != 0 {
		t.Fatalf("untagged reconcile on refused claim = %+v, want MatchedAlias=false and no deletions", untaggedRes)
	}
	if m, _ := store.GetMessageByID(v2PlaceholderID); m == nil {
		t.Fatal("V2 placeholder must remain intact until a tagged echo arrives")
	}

	taggedRes, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-r6-c", ConversationID: "conv-r6-v2", Body: "new v2 send", IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: now + 120, SourcePlatform: "sms",
	}, "wire-r6-new", false)
	if err != nil || !taggedRes.MatchedAlias || len(taggedRes.DeletedPlaceholderIDs) != 1 || taggedRes.DeletedPlaceholderIDs[0] != v2PlaceholderID {
		t.Fatalf("tagged echo after V2 fallthrough = (%+v, %v), want MatchedAlias=true deleting %q", taggedRes, err, v2PlaceholderID)
	}

	// Round 6 P2 #1: Pass 1 reserves linked_send_key before watermarked_alias so an
	// earlier watermarked placeholder cannot claim a later linked placeholder's canonical.
	if _, err := store.ReserveGoogleTmpAlias("wire-r6-wm", "tmp_r6_wm", "conv-r6-prio"); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertMessage(&Message{
		MessageID: "tmp_r6_wm", ConversationID: "conv-r6-prio", Body: "same priority text", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: now + 200, SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.ClaimOutgoingSendKey("tmp_r6_link", "conv-r6-prio"); err != nil {
		t.Fatal(err)
	}
	if err := store.CompleteOutgoingSendKey("tmp_r6_link", "canon-r6-a", OutgoingSendStatusSent); err != nil {
		t.Fatal(err)
	}
	for _, m := range []*Message{
		{MessageID: "tmp_r6_link", ConversationID: "conv-r6-prio", Body: "same priority text", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: now + 220, SourcePlatform: "sms"},
		{MessageID: "canon-r6-a", ConversationID: "conv-r6-prio", Body: "same priority text", IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: now + 210, SourcePlatform: "sms"},
		{MessageID: "canon-r6-b", ConversationID: "conv-r6-prio", Body: "same priority text", IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: now + 230, SourcePlatform: "sms"},
	} {
		if err := store.UpsertMessage(m); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.db.Exec(`DELETE FROM message_ingest_seq WHERE message_id = 'tmp_r6_link'`); err != nil {
		t.Fatal(err)
	}
	prioPlan, err := store.PlanTmpPlaceholderRepair(true)
	if err != nil {
		t.Fatal(err)
	}
	prioByTmp := make(map[string]HistoricalTmpRepairPair)
	for _, item := range prioPlan {
		if item.ConversationID == "conv-r6-prio" {
			prioByTmp[item.PlaceholderID] = item
		}
	}
	if got := prioByTmp["tmp_r6_link"]; got.CanonicalID != "canon-r6-a" || got.Kind != "linked_send_key" {
		t.Fatalf("tmp_r6_link pair = %+v, want CanonicalID=canon-r6-a Kind=linked_send_key", got)
	}
	if got := prioByTmp["tmp_r6_wm"]; got.CanonicalID != "canon-r6-b" || got.Kind != "watermarked_alias" {
		t.Fatalf("tmp_r6_wm pair = %+v, want CanonicalID=canon-r6-b Kind=watermarked_alias", got)
	}
	if removed, err := store.ApplyTmpPlaceholderRepair([]HistoricalTmpRepairPair{
		prioByTmp["tmp_r6_wm"],
		prioByTmp["tmp_r6_link"],
	}); err != nil || removed != 2 {
		t.Fatalf("ApplyTmpPlaceholderRepair(conv-r6-prio) = (%d, %v), want (2, nil)", removed, err)
	}

	// Round 6 P2 #2: ApplyTmpPlaceholderRepair rechecks ambiguity for
	// corroborated_send_window pairs when a second matching row arrives after planning.
	if _, _, err := store.ClaimOutgoingSendKey("tmp_r6_win", "conv-r6-ambig"); err != nil {
		t.Fatal(err)
	}
	if err := store.CompleteOutgoingSendKey("tmp_r6_win", "tmp_r6_win", OutgoingSendStatusSent); err != nil {
		t.Fatal(err)
	}
	for _, m := range []*Message{
		{MessageID: "tmp_r6_win", ConversationID: "conv-r6-ambig", Body: "window ambiguous text", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: now + 300, SourcePlatform: "sms"},
		{MessageID: "canon-r6-w1", ConversationID: "conv-r6-ambig", Body: "window ambiguous text", IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: now + 310, SourcePlatform: "sms"},
	} {
		if err := store.UpsertMessage(m); err != nil {
			t.Fatal(err)
		}
		if _, err := store.db.Exec(`DELETE FROM message_ingest_seq WHERE message_id = ?`, m.MessageID); err != nil {
			t.Fatal(err)
		}
	}
	winPlan, err := store.PlanTmpPlaceholderRepair(true)
	if err != nil {
		t.Fatal(err)
	}
	var ambigItems []HistoricalTmpRepairPair
	for _, item := range winPlan {
		if item.ConversationID == "conv-r6-ambig" {
			ambigItems = append(ambigItems, item)
		}
	}
	if len(ambigItems) != 1 || ambigItems[0].PlaceholderID != "tmp_r6_win" || ambigItems[0].Kind != "corroborated_send_window" {
		t.Fatalf("conv-r6-ambig plan = %+v, want single corroborated_send_window pair", ambigItems)
	}
	if err := store.UpsertMessage(&Message{
		MessageID: "canon-r6-w2", ConversationID: "conv-r6-ambig", Body: "window ambiguous text", IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: now + 320, SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}
	if removed, err := store.ApplyTmpPlaceholderRepair(ambigItems); err != nil || removed != 0 {
		t.Fatalf("ApplyTmpPlaceholderRepair after second matching row = (%d, %v), want (0, nil)", removed, err)
	}
	if m, _ := store.GetMessageByID("tmp_r6_win"); m == nil {
		t.Fatal("tmp_r6_win must not be deleted when a second matching canonical arrives before apply")
	}
}

func TestTmpAliasRound7Fixes(t *testing.T) {
	store, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	if err := store.UpsertConversation(&Conversation{
		ConversationID: "conv-r7-dual",
		Name:           "conv-r7-dual",
		SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UnixMilli()
	for _, m := range []*Message{
		{MessageID: "tmp_r7_dual", ConversationID: "conv-r7-dual", Body: "dual single apply", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: now, SourcePlatform: "sms"},
		{MessageID: GoogleV2PlaceholderID("wire-r7-dual"), ConversationID: "conv-r7-dual", Body: "dual single apply", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: now, SourcePlatform: "sms"},
		{MessageID: "canon-r7-dual", ConversationID: "conv-r7-dual", Body: "dual single apply", IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: now + 20, SourcePlatform: "sms"},
		{MessageID: "tmp_r7_conflict", ConversationID: "conv-r7-dual", Body: "dual single apply", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: now + 30, SourcePlatform: "sms"},
	} {
		if err := store.UpsertMessage(m); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.db.Exec(`
		INSERT INTO outgoing_tmp_aliases (wire_tmp_id, local_message_id, expected_remote_id, conversation_id, after_seq, created_at)
		VALUES
			('wire-r7-dual', 'tmp_r7_dual', 'canon-r7-dual', 'conv-r7-dual', -1, ?),
			('wire-r7-conflict', 'tmp_r7_conflict', 'canon-r7-dual', 'conv-r7-dual', -1, ?)
	`, now, now+30); err != nil {
		t.Fatal(err)
	}

	plan, err := store.PlanTmpPlaceholderRepair(false)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan) != 2 {
		t.Fatalf("PlanTmpPlaceholderRepair len = %d (%+v), want 2 placeholders for wire-r7-dual", len(plan), plan)
	}
	for _, item := range plan {
		if item.WireTmpID != "wire-r7-dual" {
			t.Fatalf("unexpected plan item wire_tmp_id %q, want wire-r7-dual", item.WireTmpID)
		}
	}

	// Include a second wire_tmp_id targeting the same canonical to ensure
	// ApplyTmpPlaceholderRepair still skips competing wires while applying all
	// planned placeholders for the winning wire_tmp_id in one call.
	combinedPlan := append(append([]HistoricalTmpRepairPair{}, plan...), HistoricalTmpRepairPair{
		ConversationID: "conv-r7-dual",
		PlaceholderID:  "tmp_r7_conflict",
		CanonicalID:    "canon-r7-dual",
		TimestampMS:    now + 30,
		Kind:           "expected_remote",
		WireTmpID:      "wire-r7-conflict",
	})
	removed, err := store.ApplyTmpPlaceholderRepair(combinedPlan)
	if err != nil {
		t.Fatalf("ApplyTmpPlaceholderRepair(combinedPlan) error: %v", err)
	}
	if removed != 2 {
		t.Fatalf("ApplyTmpPlaceholderRepair(combinedPlan) removed = %d, want 2", removed)
	}
	for _, goneID := range []string{"tmp_r7_dual", GoogleV2PlaceholderID("wire-r7-dual")} {
		if m, _ := store.GetMessageByID(goneID); m != nil {
			t.Fatalf("placeholder %q should be deleted in single apply: %+v", goneID, m)
		}
	}
	if m, _ := store.GetMessageByID("canon-r7-dual"); m == nil {
		t.Fatal("canonical canon-r7-dual must remain")
	}
	if m, _ := store.GetMessageByID("tmp_r7_conflict"); m == nil {
		t.Fatal("competing wire placeholder tmp_r7_conflict must not be deleted")
	}
}

func TestStartupRepairRecomputesLastMessageUSForSpamSnapshot(t *testing.T) {
	t1 := int64(1_700_000_001_000)
	t2 := int64(1_700_000_002_000)
	t3 := int64(1_700_000_003_000)
	t3US := t3*1000 + 456

	runCase := func(t *testing.T, name string, trigger func(t *testing.T, store *Store, convID string)) {
		t.Helper()
		t.Run(name, func(t *testing.T) {
			store := newTestStore(t)
			defer store.Close()

			convID := "conv-spam-" + name
			if err := store.UpsertConversation(&Conversation{
				ConversationID: convID,
				Name:           convID,
				LastMessageTS:  t3,
				LastMessageUS:  t3US,
				SourcePlatform: "sms",
				Tab:            TabInbox,
			}); err != nil {
				t.Fatalf("UpsertConversation: %v", err)
			}
			if err := store.UpsertMessage(&Message{
				MessageID:      "canon-" + name,
				ConversationID: convID,
				Body:           "real msg",
				IsFromMe:       true,
				Status:         "OUTGOING_DELIVERED",
				TimestampMS:    t1,
				TimestampUS:    t1 * 1000,
				SourcePlatform: "sms",
			}); err != nil {
				t.Fatalf("UpsertMessage(canon): %v", err)
			}

			trigger(t, store, convID)

			conv, err := store.GetConversation(convID)
			if err != nil {
				t.Fatalf("GetConversation(after repair): %v", err)
			}
			if conv.LastMessageTS != t1 || conv.LastMessageUS != t1*1000 {
				t.Fatalf("after repair recency = (%d ms, %d us), want (%d ms, %d us)", conv.LastMessageTS, conv.LastMessageUS, t1, t1*1000)
			}

			if err := store.ApplyConversationSnapshot(&Conversation{
				ConversationID:    convID,
				Name:              convID,
				LastMessageTS:     t2,
				LastMessageUS:     t2 * 1000,
				SourcePlatform:    "sms",
				Tab:               TabArchive,
				KeepArchived:      true,
				RestrictedFolder:  true,
				FolderStatusKnown: true,
			}); err != nil {
				t.Fatalf("ApplyConversationSnapshot(spam): %v", err)
			}
			afterSpam, err := store.GetConversation(convID)
			if err != nil {
				t.Fatalf("GetConversation(after spam): %v", err)
			}
			if afterSpam.Tab != TabArchive || !afterSpam.RestrictedFolder || afterSpam.FolderLockUS != t2*1000 {
				t.Fatalf("after spam snapshot = %+v, want archived+restricted with FolderLockUS=%d", afterSpam, t2*1000)
			}
		})
	}

	runCase(t, "ApplyTmpPlaceholderRepair", func(t *testing.T, store *Store, convID string) {
		phID := "tmp_apply_" + convID
		if err := store.UpsertMessage(&Message{
			MessageID:      phID,
			ConversationID: convID,
			Body:           "real msg",
			IsFromMe:       true,
			Status:         "OUTGOING_SENDING",
			TimestampMS:    t3,
			TimestampUS:    t3US,
			SourcePlatform: "sms",
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := store.db.Exec(`
			INSERT INTO outgoing_tmp_aliases (wire_tmp_id, local_message_id, expected_remote_id, conversation_id, after_seq, created_at)
			VALUES ('wire-apply', ?, ?, ?, -1, ?)
		`, phID, "canon-ApplyTmpPlaceholderRepair", convID, t3); err != nil {
			t.Fatal(err)
		}
		plan, err := store.PlanTmpPlaceholderRepair(false)
		if err != nil || len(plan) != 1 {
			t.Fatalf("PlanTmpPlaceholderRepair = %+v, %v", plan, err)
		}
		if removed, err := store.ApplyTmpPlaceholderRepair(plan); err != nil || removed != 1 {
			t.Fatalf("ApplyTmpPlaceholderRepair = (%d, %v), want (1, nil)", removed, err)
		}
	})

	runCase(t, "RepairExpectedRemoteAliases", func(t *testing.T, store *Store, convID string) {
		phID := "tmp_exp_" + convID
		if err := store.UpsertMessage(&Message{
			MessageID:      phID,
			ConversationID: convID,
			Body:           "real msg",
			IsFromMe:       true,
			Status:         "OUTGOING_SENDING",
			TimestampMS:    t3,
			TimestampUS:    t3US,
			SourcePlatform: "sms",
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := store.db.Exec(`
			INSERT INTO outgoing_tmp_aliases (wire_tmp_id, local_message_id, expected_remote_id, conversation_id, after_seq, created_at)
			VALUES ('wire-exp', ?, ?, ?, -1, ?)
		`, phID, "canon-RepairExpectedRemoteAliases", convID, t3); err != nil {
			t.Fatal(err)
		}
		if removed, err := store.RepairOrphanTmpMessages(); err != nil || removed != 1 {
			t.Fatalf("RepairOrphanTmpMessages(expected) = (%d, %v), want (1, nil)", removed, err)
		}
	})

	runCase(t, "RepairOrphanWatermarkedAlias", func(t *testing.T, store *Store, convID string) {
		phID := "tmp_wm_" + convID
		if err := store.UpsertMessage(&Message{
			MessageID:      phID,
			ConversationID: convID,
			Body:           "real msg",
			IsFromMe:       true,
			Status:         "OUTGOING_SENDING",
			TimestampMS:    t3,
			TimestampUS:    t3US,
			SourcePlatform: "sms",
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := store.db.Exec(`
			INSERT OR REPLACE INTO message_ingest_seq (message_id, ingest_seq) VALUES (?, 10)
		`, "canon-RepairOrphanWatermarkedAlias"); err != nil {
			t.Fatal(err)
		}
		if _, err := store.db.Exec(`
			INSERT INTO outgoing_tmp_aliases (wire_tmp_id, local_message_id, expected_remote_id, conversation_id, after_seq, created_at)
			VALUES ('wire-wm', ?, '', ?, 1, ?)
		`, phID, convID, t3); err != nil {
			t.Fatal(err)
		}
		if removed, err := store.RepairOrphanTmpMessages(); err != nil || removed != 1 {
			t.Fatalf("RepairOrphanTmpMessages(watermarked) = (%d, %v), want (1, nil)", removed, err)
		}
	})
}

func TestProjectGoogleV2OutgoingMessageAtNotifiesEventsOnKeepArchivedUnarchiveEchoFirst(t *testing.T) {
	for _, tc := range []struct {
		name           string
		resultRemoteID string
		preClaimAlias  bool
	}{
		{name: "resultRemoteID_claimed", resultRemoteID: "canon-echo-first-1", preClaimAlias: false},
		{name: "outOfOrder_echo_resolved", resultRemoteID: "", preClaimAlias: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newTestStore(t)
			defer store.Close()

			const convID = "conv-echo-first-notify"
			if err := store.UpsertConversation(&Conversation{
				ConversationID:    convID,
				Name:              "Archived",
				LastMessageTS:     1000,
				LastMessageUS:     1_000_000,
				SourcePlatform:    "sms",
				Tab:               TabArchive,
				KeepArchived:      true,
				FolderLockUS:      1_000_000,
				ArchivedTS:        1000,
				ArchivedUS:        1_000_000,
				FolderStatusKnown: true,
			}); err != nil {
				t.Fatalf("UpsertConversation: %v", err)
			}

			// Phone echo arrives before v2 projector runs (via StoreGoogleMessageAndReconcileWithOptions
			// on a KEEP_ARCHIVED thread, leaving tab=archive and keep_archived=1 with QualifyingActivityUS updated).
			echoID := "canon-echo-first-" + tc.name
			if tc.resultRemoteID != "" {
				echoID = tc.resultRemoteID
			}
			if _, err := store.StoreGoogleMessageAndReconcileWithOptions(&Message{
				MessageID:      echoID,
				ConversationID: convID,
				Body:           "echo arrived first",
				IsFromMe:       true,
				Status:         "OUTGOING_DELIVERED",
				TimestampMS:    2000,
				TimestampUS:    2_000_500,
				SourcePlatform: "sms",
			}, "", MessageStoreOptions{
				AdvanceRecency: true,
				AllowUnarchive: true,
			}); err != nil {
				t.Fatalf("StoreGoogleMessageAndReconcileWithOptions(echo): %v", err)
			}
			const reqID = "v2-req-echo-first"
			prefixedID := GoogleV2PlaceholderID(reqID)
			if tc.preClaimAlias {
				if _, err := store.db.Exec(`
					INSERT INTO outgoing_tmp_aliases (wire_tmp_id, local_message_id, echoed_message_id, conversation_id, match_kind, after_seq, created_at, matched_at)
					VALUES (?, ?, ?, ?, ?, -1, 2000, 2000)
				`, reqID, prefixedID, echoID, convID, tmpMatchExact); err != nil {
					t.Fatalf("seed echoed alias: %v", err)
				}
			}

			res, err := store.ProjectGoogleV2OutgoingMessageAt(&Message{
				MessageID:      prefixedID,
				ConversationID: convID,
				Body:           "echo arrived first",
				IsFromMe:       true,
				Status:         "OUTGOING_SENDING",
				TimestampMS:    2000,
				SourcePlatform: "sms",
			}, reqID, tc.resultRemoteID, "outbox-echo-first", 2000, true)
			if err != nil {
				t.Fatalf("ProjectGoogleV2OutgoingMessageAt: %v", err)
			}
			if !res.NotifyEvents {
				t.Fatalf("NotifyEvents = false, want true when unarchiving/clearing KEEP_ARCHIVED lock (res=%+v)", res)
			}
			if len(res.DeletedPlaceholderIDs) != 0 || res.RestoredPlaceholderID != "" {
				t.Fatalf("expected no placeholder deletes/restores on echo-first path, got %+v", res)
			}
			conv, err := store.GetConversation(convID)
			if err != nil {
				t.Fatalf("GetConversation: %v", err)
			}
			if conv.Tab != TabInbox || conv.KeepArchived || conv.FolderLockUS != 0 {
				t.Fatalf("conversation = %+v, want Inbox with KeepArchived=false and FolderLockUS=0", conv)
			}
		})
	}
}

func TestProjectGoogleV2OutgoingMessageAtRespectsNewerKeepArchivedLock(t *testing.T) {
	for _, tc := range []struct {
		name           string
		storeEcho      bool
		resultRemoteID string
		preClaimAlias  bool
		snapLastTS     int64
		snapLastUS     int64
		snapWallTS     int64
		sendWallTS     int64
		projTS         int64
	}{
		{
			name:           "stored_echo_locked_after_timeout_even_when_proj_ts_newer",
			storeEcho:      true,
			resultRemoteID: "canon-locked-after-send",
			snapWallTS:     2100,
			sendWallTS:     2500,
			projTS:         5000,
		},
		{
			name:           "projection_before_echo_same_ms_as_lock",
			storeEcho:      false,
			resultRemoteID: "canon-locked-before-echo",
			snapWallTS:     2100,
			sendWallTS:     2000,
			projTS:         2000,
		},
		{
			name:           "projection_before_echo_confirmation_after_lock",
			storeEcho:      false,
			resultRemoteID: "canon-locked-after-lock",
			snapWallTS:     2100,
			sendWallTS:     2000,
			projTS:         5000,
		},
		{
			name:           "phone_clock_behind_host_projection_before_echo",
			storeEcho:      false,
			resultRemoteID: "canon-locked-phone-behind",
			snapLastTS:     2000,
			snapLastUS:     2_000_500,
			snapWallTS:     2600,
			sendWallTS:     2300,
			projTS:         5000,
		},
		{
			name:           "backward_host_clock_step_projection_before_echo",
			storeEcho:      false,
			resultRemoteID: "canon-locked-backward-host",
			snapLastTS:     3500,
			snapLastUS:     3_500_000,
			snapWallTS:     3000,
			sendWallTS:     3300,
			projTS:         5000,
		},
		{
			name:          "outOfOrder_stored_echo_locked",
			storeEcho:     true,
			preClaimAlias: true,
			snapWallTS:    2100,
			sendWallTS:    2500,
			projTS:        5000,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newTestStore(t)
			defer store.Close()
			store.SetNow(func() time.Time { return time.UnixMilli(tc.snapWallTS) })

			const convID = "conv-locked-after-send"
			if err := store.UpsertConversation(&Conversation{
				ConversationID: convID,
				Name:           "Inbox",
				LastMessageTS:  1000,
				LastMessageUS:  1_000_000,
				SourcePlatform: "sms",
				Tab:            TabInbox,
			}); err != nil {
				t.Fatalf("UpsertConversation: %v", err)
			}

			echoID := "canon-locked-" + tc.name
			if tc.resultRemoteID != "" {
				echoID = tc.resultRemoteID
			}
			if tc.storeEcho {
				if _, err := store.StoreGoogleMessageAndReconcileWithOptions(&Message{
					MessageID:      echoID,
					ConversationID: convID,
					Body:           "delivered by phone",
					IsFromMe:       true,
					Status:         "OUTGOING_DELIVERED",
					TimestampMS:    2000,
					TimestampUS:    2_000_500,
					SourcePlatform: "sms",
				}, "", MessageStoreOptions{
					AdvanceRecency: true,
					AllowUnarchive: true,
				}); err != nil {
					t.Fatalf("StoreGoogleMessageAndReconcileWithOptions: %v", err)
				}
			}

			snapLastTS := tc.snapLastTS
			snapLastUS := tc.snapLastUS
			if snapLastTS == 0 {
				snapLastTS = 2000
				snapLastUS = 2_000_500
			}
			if err := store.ApplyConversationSnapshot(&Conversation{
				ConversationID:    convID,
				Name:              "Locked on phone",
				LastMessageTS:     snapLastTS,
				LastMessageUS:     snapLastUS,
				SourcePlatform:    "sms",
				Tab:               TabArchive,
				KeepArchived:      true,
				FolderStatusKnown: true,
			}); err != nil {
				t.Fatalf("ApplyConversationSnapshot(KEEP_ARCHIVED): %v", err)
			}

			const reqID = "v2-req-locked"
			prefixedID := GoogleV2PlaceholderID(reqID)
			if tc.preClaimAlias {
				if _, err := store.db.Exec(`
					INSERT INTO outgoing_tmp_aliases (wire_tmp_id, local_message_id, echoed_message_id, conversation_id, match_kind, after_seq, created_at, matched_at)
					VALUES (?, ?, ?, ?, ?, -1, 2000, 2000)
				`, reqID, prefixedID, echoID, convID, tmpMatchExact); err != nil {
					t.Fatalf("seed alias: %v", err)
				}
			}

			res, err := store.ProjectGoogleV2OutgoingMessageAt(&Message{
				MessageID:      prefixedID,
				ConversationID: convID,
				Body:           "delivered by phone",
				IsFromMe:       true,
				Status:         "OUTGOING_SENDING",
				TimestampMS:    tc.projTS,
				SourcePlatform: "sms",
			}, reqID, tc.resultRemoteID, "outbox-locked-"+tc.name, tc.sendWallTS, true)
			if err != nil {
				t.Fatalf("ProjectGoogleV2OutgoingMessageAt: %v", err)
			}
			if res.NotifyEvents != !tc.storeEcho {
				t.Fatalf("NotifyEvents = %v, want %v (res=%+v)", res.NotifyEvents, !tc.storeEcho, res)
			}
			conv, err := store.GetConversation(convID)
			if err != nil {
				t.Fatalf("GetConversation: %v", err)
			}
			if conv.Tab != TabArchive || !conv.KeepArchived || conv.FolderLockUS != snapLastUS || conv.FolderLockWallTS != tc.snapWallTS {
				t.Fatalf("conversation = %+v, want TabArchive KeepArchived=true FolderLockUS=%d FolderLockWallTS=%d", conv, snapLastUS, tc.snapWallTS)
			}
		})
	}
}

func TestProjectGoogleV2OutgoingMessageAtFailedStoredEchoPreservesKeepArchived(t *testing.T) {
	for _, tc := range []struct {
		name           string
		resultRemoteID string
		preClaimAlias  bool
	}{
		{name: "resultRemoteID_failed", resultRemoteID: "canon-failed-1"},
		{name: "outOfOrder_failed", preClaimAlias: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newTestStore(t)
			defer store.Close()

			const convID = "conv-failed-echo"
			if err := store.UpsertConversation(&Conversation{
				ConversationID:    convID,
				Name:              "KeepArchived",
				LastMessageTS:     1000,
				LastMessageUS:     1_000_000,
				SourcePlatform:    "sms",
				Tab:               TabArchive,
				KeepArchived:      true,
				FolderLockUS:      1_000_000,
				ArchivedTS:        1000,
				ArchivedUS:        1_000_000,
				FolderStatusKnown: true,
			}); err != nil {
				t.Fatalf("UpsertConversation: %v", err)
			}

			echoID := "canon-failed-" + tc.name
			if tc.resultRemoteID != "" {
				echoID = tc.resultRemoteID
			}
			if _, err := store.StoreGoogleMessageAndReconcileWithOptions(&Message{
				MessageID:      echoID,
				ConversationID: convID,
				Body:           "failed on phone",
				IsFromMe:       true,
				Status:         "OUTGOING_FAILED_GENERIC",
				TimestampMS:    2000,
				TimestampUS:    2_000_500,
				SourcePlatform: "sms",
			}, "", MessageStoreOptions{
				AdvanceRecency: true,
				AllowUnarchive: true,
			}); err != nil {
				t.Fatalf("StoreGoogleMessageAndReconcileWithOptions: %v", err)
			}

			const reqID = "v2-req-failed"
			prefixedID := GoogleV2PlaceholderID(reqID)
			if tc.preClaimAlias {
				if _, err := store.db.Exec(`
					INSERT INTO outgoing_tmp_aliases (wire_tmp_id, local_message_id, echoed_message_id, conversation_id, match_kind, after_seq, created_at, matched_at)
					VALUES (?, ?, ?, ?, ?, -1, 2000, 2000)
				`, reqID, prefixedID, echoID, convID, tmpMatchExact); err != nil {
					t.Fatalf("seed alias: %v", err)
				}
			}

			res, err := store.ProjectGoogleV2OutgoingMessageAt(&Message{
				MessageID:      prefixedID,
				ConversationID: convID,
				Body:           "failed on phone",
				IsFromMe:       true,
				Status:         "OUTGOING_SENDING",
				TimestampMS:    2000,
				SourcePlatform: "sms",
			}, reqID, tc.resultRemoteID, "outbox-failed-"+tc.name, 2000, true)
			if err != nil {
				t.Fatalf("ProjectGoogleV2OutgoingMessageAt: %v", err)
			}
			if res.NotifyEvents {
				t.Fatalf("NotifyEvents = true, want false on failed stored echo (res=%+v)", res)
			}
			conv, err := store.GetConversation(convID)
			if err != nil {
				t.Fatalf("GetConversation: %v", err)
			}
			if conv.Tab != TabArchive || !conv.KeepArchived || conv.FolderLockUS != 1_000_000 {
				t.Fatalf("conversation = %+v, want TabArchive KeepArchived=true FolderLockUS=1000000", conv)
			}
		})
	}
}

func TestPlanTmpPlaceholderRepairFillsTimestampUSForMillisecondOnlyOrphan(t *testing.T) {
	store := newTestStore(t)
	defer store.Close()

	const convID = "conv-ms-only-repair"
	if err := store.UpsertConversation(&Conversation{
		ConversationID: convID,
		Name:           "Repair",
		LastMessageTS:  1000,
		LastMessageUS:  1_000_000,
		SourcePlatform: "sms",
	}); err != nil {
		t.Fatalf("UpsertConversation: %v", err)
	}
	if err := store.UpsertMessage(&Message{
		MessageID:      "tmp_ms_orphan",
		ConversationID: convID,
		Body:           "ms only body",
		IsFromMe:       true,
		Status:         "OUTGOING_SENDING",
		TimestampMS:    2000,
		SourcePlatform: "sms",
	}); err != nil {
		t.Fatalf("UpsertMessage(tmp): %v", err)
	}
	if err := store.UpsertMessage(&Message{
		MessageID:      "canon-ms-orphan",
		ConversationID: convID,
		Body:           "ms only body",
		IsFromMe:       true,
		Status:         "OUTGOING_DELIVERED",
		TimestampMS:    2000,
		SourcePlatform: "sms",
	}); err != nil {
		t.Fatalf("UpsertMessage(canon): %v", err)
	}
	if _, err := store.db.Exec(`INSERT OR REPLACE INTO message_ingest_seq (message_id, ingest_seq) VALUES ('canon-ms-orphan', 10)`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`
		INSERT INTO outgoing_tmp_aliases (wire_tmp_id, local_message_id, expected_remote_id, conversation_id, after_seq, created_at)
		VALUES ('wire-ms-orphan', 'tmp_ms_orphan', '', ?, 1, 2000)
	`, convID); err != nil {
		t.Fatal(err)
	}

	plan, err := store.PlanTmpPlaceholderRepair(false)
	if err != nil {
		t.Fatalf("PlanTmpPlaceholderRepair: %v", err)
	}
	if len(plan) != 1 || plan[0].TimestampMS != 2000 || plan[0].TimestampUS != 2_000_000 {
		t.Fatalf("plan = %+v, want 1 item with TimestampMS=2000 TimestampUS=2000000", plan)
	}
}
