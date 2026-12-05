package db

import (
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

	deleted, err := store.RepairOrphanTmpMessages()
	if err != nil {
		t.Fatalf("RepairOrphanTmpMessages: %v", err)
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
	if deletedAgain, err := store.RepairOrphanTmpMessages(); err != nil || deletedAgain != 0 {
		t.Fatalf("second RepairOrphanTmpMessages = (%d, %v), want (0, nil)", deletedAgain, err)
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
	if err := store.EnsureOutgoingTmpAlias(reqID, reqID); err != nil {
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
	if err := store.EnsureOutgoingTmpAlias(reqID, reqID); err != nil {
		t.Fatalf("EnsureOutgoingTmpAlias(replay): %v", err)
	}
	resolved, err := store.RecordOutgoingMessageForWireTmpID(&Message{
		MessageID: reqID, ConversationID: "202", Body: "replay body", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: 1000,
	}, reqID, "")
	if err != nil || resolved != "canon-replay-1" {
		t.Fatalf("replay resolved = (%q, %v), want canon-replay-1", resolved, err)
	}
	if ghost, _ := store.GetMessageByID(reqID); ghost != nil {
		t.Fatalf("duplicate placeholder %q was re-inserted on replay: %+v", reqID, ghost)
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
	if err := store.EnsureOutgoingTmpAliasEchoed("v2-early-tagged", "canon-replay-1"); err != nil {
		t.Fatal(err)
	}
	resolvedEarly, err := store.RecordOutgoingMessageForWireTmpID(&Message{
		MessageID: "v2-early-tagged", ConversationID: "202", Body: "replay body", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: 1250,
	}, "v2-early-tagged", "")
	if err != nil || resolvedEarly != "canon-replay-1" {
		t.Fatalf("early tagged alias resolved = (%q, %v), want canon-replay-1", resolvedEarly, err)
	}

	// 4. Over-24h V2Send alias must survive RepairOrphanTmpMessages if placeholder still exists,
	// and still repair if a late canonical echo matches before pruning expired aliases.
	staleCreatedAt := time.Now().Add(-48 * time.Hour).UnixMilli()
	if _, err := store.db.Exec(`
		INSERT INTO outgoing_tmp_aliases (wire_tmp_id, local_message_id, echoed_message_id, after_rowid, created_at)
		VALUES ('v2-old-pending', 'v2-old-pending', '', -1, ?), ('v2-old-repaired', 'v2-old-repaired', '', -1, ?)
	`, staleCreatedAt, staleCreatedAt); err != nil {
		t.Fatal(err)
	}
	for _, m := range []*Message{
		{MessageID: "v2-old-pending", ConversationID: "202", Body: "still pending >24h", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: 3000},
		{MessageID: "v2-old-repaired", ConversationID: "202", Body: "repaired >24h", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: 4000},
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

	repaired, err := store.RepairOrphanTmpMessages()
	if err != nil {
		t.Fatalf("RepairOrphanTmpMessages: %v", err)
	}
	if repaired != 2 {
		t.Fatalf("repaired = %d, want 2 (v2-old-repaired and tmp_mime_param)", repaired)
	}
	for _, shouldKeep := range []string{"v2-old-pending", "TMP_UPPER_REAL", "tmp_cap_mismatch", "tmp_zero_ts"} {
		if m, _ := store.GetMessageByID(shouldKeep); m == nil {
			t.Fatalf("%s was unexpectedly deleted by RepairOrphanTmpMessages", shouldKeep)
		}
	}
	for _, shouldDelete := range []string{"v2-old-repaired", "tmp_mime_param"} {
		if m, _ := store.GetMessageByID(shouldDelete); m != nil {
			t.Fatalf("%s should have been repaired/deleted: %+v", shouldDelete, m)
		}
	}
	var pendingAliasCount int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM outgoing_tmp_aliases WHERE wire_tmp_id = 'v2-old-pending' AND echoed_message_id = ''`).Scan(&pendingAliasCount); err != nil || pendingAliasCount != 1 {
		t.Fatalf("over-24h pending alias count = %d (err=%v), want preserved 1", pendingAliasCount, err)
	}

	// 5. Retrying a placeholder whose earlier attempt stored OUTGOING_FAILED must
	// delete that stale row when an untagged out-of-order echo arrives mid-dispatch.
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
	if err != nil || resolvedRetry != "canon-retry-1" {
		t.Fatalf("retry resolved = (%q, %v), want canon-retry-1", resolvedRetry, err)
	}
	if stale, _ := store.GetMessageByID("tmp_draft_retry1"); stale != nil {
		t.Fatalf("stale OUTGOING_FAILED placeholder tmp_draft_retry1 survived retry resolution: %+v", stale)
	}
}
