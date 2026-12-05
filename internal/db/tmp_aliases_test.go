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
