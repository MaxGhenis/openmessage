package db

import (
	"path/filepath"
	"testing"
	"time"
)

func TestGooglePendingTextDraftDeletionRollsBackReceipt(t *testing.T) {
	s, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.UpsertDraft(&Draft{DraftID: "draft", ConversationID: "thread", Body: "original"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`CREATE TRIGGER fail_draft_delete BEFORE DELETE ON drafts
		BEGIN SELECT RAISE(ABORT, 'fixture failure'); END`); err != nil {
		t.Fatal(err)
	}
	if err := s.StageGoogleText("tmp_draft", "thread", "edited", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.AcknowledgeGoogleText("tmp_draft", "draft", ""); err == nil {
		t.Fatal("acknowledgement should report failed draft delete")
	}
	if pending, err := s.GooglePendingTexts("thread"); err != nil || len(pending) != 0 {
		t.Fatalf("receipt escaped rollback: %v, %v", pending, err)
	}
	if draft, err := s.GetDraft("draft"); err != nil || draft == nil || draft.Body != "original" {
		t.Fatalf("draft was not preserved by rollback: %v, %v", draft, err)
	}
}

func TestGoogleUntaggedEchoPairsIdenticalSendsOnceAndRejectsOldLiveUpdates(t *testing.T) {
	s, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	old := &Message{MessageID: "100", ConversationID: "thread", Body: "same", IsFromMe: true, Status: "OUTGOING_COMPLETE", TimestampMS: time.Now().Add(-time.Second).UnixMilli()}
	if err := s.UpsertMessage(old); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"tmp_1", "tmp_2"} {
		if err := s.StageGoogleText(id, "thread", "same", ""); err != nil {
			t.Fatal(err)
		}
		if err := s.AcknowledgeGoogleText(id, "", ""); err != nil {
			t.Fatal(err)
		}
	}
	assertPending := func(want int) {
		t.Helper()
		if rows, err := s.GooglePendingTexts("thread"); err != nil || len(rows) != want {
			t.Fatalf("got %d pending, want %d, error: %v", len(rows), want, err)
		}
	}
	if err := s.StoreGoogleEcho(old, ""); err != nil {
		t.Fatal(err)
	}
	if err := s.StoreGoogleEcho(old, ""); err != nil {
		t.Fatal(err)
	}
	assertPending(2)
	// Also reject a not-yet-stored historical lookalike dated before the trailing clock window.
	older := *old
	older.MessageID = "101"
	older.TimestampMS = time.Now().Add(-10 * time.Minute).UnixMilli()
	if err := s.StoreGoogleEcho(&older, ""); err != nil {
		t.Fatal(err)
	}
	assertPending(2)
	echo := &Message{MessageID: "123", ConversationID: "thread", Body: "same", IsFromMe: true, Status: "OUTGOING_COMPLETE", TimestampMS: time.Now().Add(-10 * time.Minute).UnixMilli()}
	if err := s.StoreGoogleEcho(echo, ""); err != nil {
		t.Fatal(err)
	}
	assertPending(2)
	echo.MessageID = "122"
	echo.TimestampMS = time.Now().UnixMilli()
	if err := s.StoreGoogleEcho(echo, ""); err != nil {
		t.Fatal(err)
	}
	assertPending(1)
	if err := s.StoreGoogleEcho(echo, ""); err != nil {
		t.Fatal(err)
	}
	assertPending(1)
	echo.MessageID = "124"
	if err := s.StoreGoogleEcho(echo, ""); err != nil {
		t.Fatal(err)
	}
	assertPending(0)
	for i, want := range []string{"122", "124"} {
		var canonical string
		if err := s.db.QueryRow(`SELECT canonical_id FROM google_pending_texts WHERE tmp_id = ?`, []string{"tmp_1", "tmp_2"}[i]).Scan(&canonical); err != nil || canonical != want {
			t.Fatalf("canonical = %q, want %q: %v", canonical, want, err)
		}
	}
}

func TestGoogleBodylessStatusKeepsEditedDraftTextAcrossReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "persist.sqlite")
	s, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertDraft(&Draft{DraftID: "draft", ConversationID: "thread", Body: "first draft"}); err != nil {
		t.Fatal(err)
	}
	if err := s.StageGoogleText("tmp_draft", "thread", "edited", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.AcknowledgeGoogleText("tmp_draft", "draft", ""); err != nil {
		t.Fatal(err)
	}
	event := &Message{MessageID: "123", ConversationID: "thread", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: time.Now().UnixMilli()}
	if err := s.StoreGoogleEcho(event, "tmp_draft"); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = New(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if draft, err := s.GetDraft("draft"); err != nil || draft != nil {
		t.Fatalf("draft not retired: %v %v", draft, err)
	}
	if rows, err := s.LatestWebMessages("thread", 10); err != nil || len(rows) != 1 || !rows[0].AcknowledgedPending || rows[0].Body != "edited" {
		t.Fatalf("ack receipt not preserved: %+v, %v", rows, err)
	}
	if threads, err := s.DueGooglePendingThreads(time.Now().Add(time.Minute), 10); err != nil || len(threads) != 1 || threads[0] != "thread" {
		t.Fatalf("receipt stopped recovery: %v, %v", threads, err)
	}
	event.Body = "edited"
	if err := s.StoreGoogleEcho(event, "tmp_draft"); err != nil {
		t.Fatal(err)
	}
	event.Body, event.Status = "", "OUTGOING_DELIVERED"
	if err := s.StoreGoogleEcho(event, "tmp_draft"); err != nil {
		t.Fatal(err)
	}
	if rows, err := s.LatestWebMessages("thread", 10); err != nil || len(rows) != 1 || rows[0].AcknowledgedPending || rows[0].Body != "edited" || rows[0].Status != "OUTGOING_DELIVERED" {
		t.Fatalf("expected canonical delivered text: %+v, %v", rows, err)
	}
}

func TestGoogleTaggedEchoCorrectsInferredPair(t *testing.T) {
	for _, taggedID := range []string{"123", "124"} {
		t.Run(taggedID, func(t *testing.T) {
			s, err := New(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			for _, id := range []string{"tmp_1", "tmp_2"} {
				if err := s.StageGoogleText(id, "thread", "same", "reply"); err != nil {
					t.Fatal(err)
				}
				if err := s.AcknowledgeGoogleText(id, "", ""); err != nil {
					t.Fatal(err)
				}
			}
			first := &Message{MessageID: "123", ConversationID: "thread", Body: "same", ReplyToID: "reply", IsFromMe: true, Status: "OUTGOING_COMPLETE", TimestampMS: time.Now().UnixMilli()}
			second := *first
			second.MessageID = "124"
			if err := s.StoreGoogleEcho(first, ""); err != nil {
				t.Fatal(err)
			}
			if taggedID == "123" {
				// A tag for the same canonical ID proves the other receipt owned it.
				if err := s.StoreGoogleEcho(first, "tmp_2"); err != nil {
					t.Fatal(err)
				}
				if err := s.StoreGoogleEcho(&second, ""); err != nil {
					t.Fatal(err)
				}
			} else {
				// A tag for a different canonical ID displaces a FIFO guess.
				if err := s.StoreGoogleEcho(&second, "tmp_1"); err != nil {
					t.Fatal(err)
				}
			}
			rows, err := s.LatestWebMessages("thread", 10)
			if err != nil || len(rows) != 2 || rows[0].AcknowledgedPending || rows[1].AcknowledgedPending {
				t.Fatalf("mixed tags left a duplicate receipt: %v %v", rows, err)
			}
			for id, want := range map[string]string{"tmp_1": "124", "tmp_2": "123"} {
				var got string
				if err := s.db.QueryRow("SELECT canonical_id FROM google_pending_texts WHERE tmp_id = ?", id).Scan(&got); err != nil || got != want {
					t.Fatalf("%s canonical = %q, want %q: %v", id, got, want, err)
				}
			}
		})
	}
}

func TestOldGooglePendingReceiptSurvivesUntilEcho(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old-thread.sqlite")
	s, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	const tmp, thread = "tmp_old", "older-thread"
	if err := s.StageGoogleText(tmp, thread, "acknowledged while online", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.AcknowledgeGoogleText(tmp, "", ""); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	started := now.Add(-72 * time.Hour)
	if _, err := s.db.Exec(`UPDATE google_pending_texts SET started_at = ?, next_pull = ? WHERE tmp_id = ?`, started.UnixMilli(), started.UnixMilli(), tmp); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = New(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if rows, err := s.LatestWebMessages(thread, 10); err != nil || len(rows) != 1 || rows[0].MessageID != tmp || !rows[0].AcknowledgedPending {
		t.Fatalf("lost outstanding receipt after days offline: %+v, %v", rows, err)
	}
	if rows, err := s.GooglePendingTexts(thread); err != nil || len(rows) != 1 || rows[0].MessageID != tmp {
		t.Fatalf("lost outstanding compatibility overlay: %+v, %v", rows, err)
	}
	if due, err := s.DueGooglePendingThreads(now, 10); err != nil || len(due) != 1 || due[0] != thread {
		t.Fatalf("older thread not scheduled to recover: %+v, %v", due, err)
	}
	if err := s.DeferGooglePendingPull(thread, now, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if due, err := s.DueGooglePendingThreads(now.Add(59*time.Minute), 10); err != nil || len(due) != 0 {
		t.Fatalf("old unresolved receipt should use the slow retry cadence: %+v, %v", due, err)
	}
	echo := &Message{MessageID: "123", ConversationID: thread, Body: "acknowledged while online", IsFromMe: true, Status: "OUTGOING_COMPLETE", TimestampMS: started.Add(time.Second).UnixMilli()}
	matched, err := s.RecoverGoogleEcho(echo, "", nil)
	if err != nil || !matched {
		t.Fatalf("old receipt did not settle on canonical echo: matched=%v, %v", matched, err)
	}
	if rows, err := s.LatestWebMessages(thread, 10); err != nil || len(rows) != 1 || rows[0].MessageID != echo.MessageID || rows[0].AcknowledgedPending {
		t.Fatalf("expected one canonical row after recovery: %+v, %v", rows, err)
	}
}

func TestTaggedCorrectionPreservesDisplacedReceiptBody(t *testing.T) {
	s, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for id, body := range map[string]string{"tmp_original": "original body", "tmp_tagged": "tagged body"} {
		if err := s.StageGoogleText(id, "thread", body, ""); err != nil {
			t.Fatal(err)
		}
		if err := s.AcknowledgeGoogleText(id, "", ""); err != nil {
			t.Fatal(err)
		}
	}
	original := &Message{MessageID: "123", ConversationID: "thread", Body: "original body", IsFromMe: true, Status: "OUTGOING_COMPLETE", TimestampMS: time.Now().UnixMilli()}
	if err := s.StoreGoogleEcho(original, ""); err != nil {
		t.Fatal(err)
	}
	correction := *original
	correction.Body = "tagged body"
	if err := s.StoreGoogleEcho(&correction, "tmp_tagged"); err != nil {
		t.Fatal(err)
	}
	pending, err := s.GooglePendingTexts("thread")
	if err != nil || len(pending) != 1 || pending[0].MessageID != "tmp_original" || pending[0].Body != "original body" {
		t.Fatalf("displaced receipt was not restored: %+v, %v", pending, err)
	}
	original.MessageID = "124"
	if err := s.StoreGoogleEcho(original, "tmp_original"); err != nil {
		t.Fatal(err)
	}
	if rows, err := s.GooglePendingTexts("thread"); err != nil || len(rows) != 0 {
		t.Fatalf("later exact echo did not settle receipt: %+v, %v", rows, err)
	}
}

func TestGoogleUntaggedEchoTrailingPhoneClock(t *testing.T) {
	s, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	for _, tc := range []struct {
		id, body string
	}{
		{"tmp_trailing_ok", "clock behind 90s"},
		{"tmp_trailing_too_old", "clock behind 3m"},
	} {
		if err := s.StageGoogleText(tc.id, "thread", tc.body, ""); err != nil {
			t.Fatal(err)
		}
		if err := s.AcknowledgeGoogleText(tc.id, "", ""); err != nil {
			t.Fatal(err)
		}
	}

	now := time.Now()
	withinWindow := &Message{
		MessageID:      "canon_90s",
		ConversationID: "thread",
		Body:           "clock behind 90s",
		IsFromMe:       true,
		Status:         "OUTGOING_COMPLETE",
		TimestampMS:    now.Add(-90 * time.Second).UnixMilli(),
	}
	res, err := s.StoreGoogleMessageAndReconcile(withinWindow, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if !res.MatchedPending {
		t.Fatalf("expected !exists echo 90s before staging to settle receipt: %+v", res)
	}

	tooOld := &Message{
		MessageID:      "canon_3m",
		ConversationID: "thread",
		Body:           "clock behind 3m",
		IsFromMe:       true,
		Status:         "OUTGOING_COMPLETE",
		TimestampMS:    now.Add(-3 * time.Minute).UnixMilli(),
	}
	resOld, err := s.StoreGoogleMessageAndReconcile(tooOld, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if resOld.MatchedPending {
		t.Fatalf("expected !exists echo 3m before staging NOT to settle receipt: %+v", resOld)
	}

	pending, err := s.GooglePendingTexts("thread")
	if err != nil || len(pending) != 1 || pending[0].MessageID != "tmp_trailing_too_old" {
		t.Fatalf("pending = %+v, err = %v; want only tmp_trailing_too_old", pending, err)
	}
	webRows, err := s.LatestWebMessages("thread", 10)
	if err != nil {
		t.Fatal(err)
	}
	// Expect: canon_90s (settled, no duplicate pending), canon_3m (stored canonical),
	// and tmp_trailing_too_old (unsettled pending).
	if len(webRows) != 3 {
		t.Fatalf("expected 3 web rows (2 canonical + 1 unsettled pending), got %d: %+v", len(webRows), webRows)
	}
	for _, r := range webRows {
		if r.MessageID == "tmp_trailing_ok" {
			t.Fatalf("settled receipt left a duplicate web row: %+v", webRows)
		}
	}
}

func TestGooglePendingRetriesScheduleDueAndClear(t *testing.T) {
	s, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	now := time.Now()
	// A thread with only a google_pending_retries row is due once next_pull passes.
	if err := s.ScheduleGooglePendingRetry("retry-only", now, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if due, err := s.DueGooglePendingThreads(now, 10); err != nil || len(due) != 0 {
		t.Fatalf("future retry returned early: %v, %v", due, err)
	}
	if due, err := s.DueGooglePendingThreads(now.Add(time.Minute), 10); err != nil || len(due) != 1 || due[0] != "retry-only" {
		t.Fatalf("retry-only thread not returned when due: %v, %v", due, err)
	}

	// A due receipt and a retry row for the same thread are deduplicated to one.
	if err := s.StageGoogleText("tmp_dup", "dup", "hello", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.AcknowledgeGoogleText("tmp_dup", "", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.ScheduleGooglePendingRetry("dup", now, now.Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	if due, err := s.DueGooglePendingThreads(now.Add(2*time.Minute), 10); err != nil || len(due) != 2 || due[0] != "dup" || due[1] != "retry-only" {
		t.Fatalf("receipt and retry not deduplicated: %v, %v", due, err)
	}

	// ClearGooglePendingRetry drops a thread that has only a retry row.
	if err := s.ClearGooglePendingRetry("retry-only"); err != nil {
		t.Fatal(err)
	}
	if due, err := s.DueGooglePendingThreads(now.Add(time.Minute), 10); err != nil || len(due) != 1 || due[0] != "dup" {
		t.Fatalf("cleared retry-only thread still returned: %v, %v", due, err)
	}
	if err := s.ClearGooglePendingRetry("dup"); err != nil {
		t.Fatal(err)
	}
	// The acknowledged receipt on "dup" is still open and due once its next_pull passes.
	if due, err := s.DueGooglePendingThreads(now.Add(2*time.Minute), 10); err != nil || len(due) != 1 || due[0] != "dup" {
		t.Fatalf("open acknowledged receipt on dup should remain due: %v, %v", due, err)
	}
	if err := s.StoreGoogleEcho(&Message{
		MessageID: "canon_dup", ConversationID: "dup", Body: "hello", IsFromMe: true, Status: "OUTGOING_COMPLETE", TimestampMS: now.UnixMilli(),
	}, "tmp_dup"); err != nil {
		t.Fatal(err)
	}
	if due, err := s.DueGooglePendingThreads(now.Add(2*time.Minute), 10); err != nil || len(due) != 0 {
		t.Fatalf("settled dup thread still returned: %v, %v", due, err)
	}

	// DeferGooglePendingPull upserts a retry row so a thread with no due
	// receipt stays tracked until next_pull.
	if err := s.StageGoogleText("tmp_def", "deferred-only", "queued", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.DeferGooglePendingPull("deferred-only", now, now.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if due, err := s.DueGooglePendingThreads(now.Add(time.Minute), 10); err != nil || len(due) != 0 {
		t.Fatalf("deferred-only returned before next_pull: %v, %v", due, err)
	}
	if due, err := s.DueGooglePendingThreads(now.Add(3*time.Minute), 10); err != nil || len(due) != 1 || due[0] != "deferred-only" {
		t.Fatalf("deferred-only thread not kept due: %v, %v", due, err)
	}
	if err := s.ClearGooglePendingRetry("deferred-only"); err != nil {
		t.Fatal(err)
	}
	if due, err := s.DueGooglePendingThreads(now.Add(3*time.Minute), 10); err != nil || len(due) != 0 {
		t.Fatalf("cleared deferred-only thread still returned: %v, %v", due, err)
	}
}

func TestStoreGoogleMessageAndReconcileUnifiesPendingAndAliases(t *testing.T) {
	s, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	now := time.Now().UnixMilli()
	if err := s.UpsertConversation(&Conversation{ConversationID: "conv1", LastMessageTS: now - 5000}); err != nil {
		t.Fatal(err)
	}

	// Reserve a UUID wireTmpID -> local_message_id, stage a receipt, and verify
	// canReuseTmpPlaceholderIDTx refuses to reuse a retained receipt's tmp_id.
	wireID := "11111111-1111-1111-1111-111111111111"
	localID, err := s.ReserveGoogleTmpAlias(wireID, "tmp_ui_key", "conv1")
	if err != nil {
		t.Fatal(err)
	}
	if localID != "tmp_ui_key" {
		t.Fatalf("localID = %q, want tmp_ui_key", localID)
	}
	if err := s.StageGoogleText(localID, "conv1", "unified hello", ""); err != nil {
		t.Fatal(err)
	}
	// Delete the alias row to prove google_pending_texts alone blocks reuse.
	if err := s.DeleteOutgoingTmpAlias(wireID); err != nil {
		t.Fatal(err)
	}
	otherLocal, err := s.ReserveGoogleTmpAlias("22222222-2222-2222-2222-222222222222", "tmp_ui_key", "conv1")
	if err != nil {
		t.Fatal(err)
	}
	if otherLocal == "tmp_ui_key" {
		t.Fatal("ReserveGoogleTmpAlias reused tmp_id owned by google_pending_texts")
	}
	// Re-register the original alias for the tagged echo test.
	if err := s.RegisterOutgoingTmpAlias(wireID, localID); err != nil {
		t.Fatal(err)
	}
	if err := s.AcknowledgeGoogleText(localID, "", ""); err != nil {
		t.Fatal(err)
	}

	echo := &Message{
		MessageID:      "canon_unified",
		ConversationID: "conv1",
		Body:           "unified hello",
		IsFromMe:       true,
		Status:         "OUTGOING_COMPLETE",
		TimestampMS:    now,
	}
	res, err := s.StoreGoogleMessageAndReconcile(echo, wireID, true)
	if err != nil {
		t.Fatal(err)
	}
	if !res.MatchedPending || !res.MatchedAlias || !res.MessageChanged || !res.RecencyChanged {
		t.Fatalf("unexpected reconcile result on first echo: %+v", res)
	}

	// Unchanged re-upsert reports MessageChanged=false and RecencyChanged=false.
	resReplay, err := s.StoreGoogleMessageAndReconcile(echo, wireID, true)
	if err != nil {
		t.Fatal(err)
	}
	if resReplay.MessageChanged || resReplay.RecencyChanged || resReplay.MatchedPending {
		t.Fatalf("unchanged re-upsert reported change: %+v", resReplay)
	}

	// Status change reports MessageChanged=true, RecencyChanged=false.
	delivered := *echo
	delivered.Body = ""
	delivered.Status = "OUTGOING_DELIVERED"
	resStatus, err := s.StoreGoogleMessageAndReconcile(&delivered, wireID, true)
	if err != nil {
		t.Fatal(err)
	}
	if !resStatus.MessageChanged || resStatus.RecencyChanged {
		t.Fatalf("status change result = %+v, want MessageChanged=true RecencyChanged=false", resStatus)
	}
}

func TestAcknowledgeGoogleTextSendKeyMessageID(t *testing.T) {
	s, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	now := time.Now().UnixMilli()
	seedKey := func(key string) {
		t.Helper()
		if _, err := s.db.Exec(`INSERT INTO outgoing_send_keys (idempotency_key, conversation_id, message_id, status, created_at, updated_at)
			VALUES (?, 'conv1', '', ?, ?, ?)`, key, OutgoingSendStatusSending, now, now); err != nil {
			t.Fatal(err)
		}
	}
	readKeyMsgID := func(key string) string {
		t.Helper()
		var msgID string
		if err := s.db.QueryRow(`SELECT message_id FROM outgoing_send_keys WHERE idempotency_key = ?`, key).Scan(&msgID); err != nil {
			t.Fatal(err)
		}
		return msgID
	}

	// 1. Tagged (non-inferred) echo before ACK -> outgoing_send_keys gets canonical_id.
	seedKey("key_exact")
	if err := s.StageGoogleText("tmp_exact", "conv1", "exact body", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.StoreGoogleEcho(&Message{
		MessageID: "canon_exact", ConversationID: "conv1", Body: "exact body", IsFromMe: true, Status: "OUTGOING_COMPLETE", TimestampMS: now,
	}, "tmp_exact"); err != nil {
		t.Fatal(err)
	}
	if err := s.AcknowledgeGoogleText("tmp_exact", "", "key_exact"); err != nil {
		t.Fatal(err)
	}
	if got := readKeyMsgID("key_exact"); got != "canon_exact" {
		t.Fatalf("non-inferred send key message_id = %q, want canon_exact", got)
	}

	// 2. Untagged (inferred) echo before ACK -> outgoing_send_keys keeps tmpID.
	seedKey("key_inferred")
	if err := s.StageGoogleText("tmp_inferred", "conv1", "inferred body", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.StoreGoogleEcho(&Message{
		MessageID: "canon_inferred", ConversationID: "conv1", Body: "inferred body", IsFromMe: true, Status: "OUTGOING_COMPLETE", TimestampMS: now,
	}, ""); err != nil {
		t.Fatal(err)
	}
	if err := s.AcknowledgeGoogleText("tmp_inferred", "", "key_inferred"); err != nil {
		t.Fatal(err)
	}
	if got := readKeyMsgID("key_inferred"); got != "tmp_inferred" {
		t.Fatalf("inferred send key message_id = %q, want tmp_inferred", got)
	}

	// 3. No echo before ACK -> outgoing_send_keys keeps tmpID.
	seedKey("key_none")
	if err := s.StageGoogleText("tmp_none", "conv1", "no echo yet", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.AcknowledgeGoogleText("tmp_none", "", "key_none"); err != nil {
		t.Fatal(err)
	}
	if got := readKeyMsgID("key_none"); got != "tmp_none" {
		t.Fatalf("unmatched send key message_id = %q, want tmp_none", got)
	}
}

func TestPruneExpiredTmpAliasesKeepsOpenPendingReceiptAlias(t *testing.T) {
	s, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	const wireUUID = "uuid-day-offline"
	localID, err := s.ReserveGoogleTmpAlias(wireUUID, "key-day-offline", "conv-offline")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.StageGoogleText(localID, "conv-offline", "sent before offline day", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.AcknowledgeGoogleText(localID, "", ""); err != nil {
		t.Fatal(err)
	}

	// Backdate both alias and receipt past the 24h retention cutoff.
	oldMS := time.Now().Add(-26 * time.Hour).UnixMilli()
	if _, err := s.db.Exec(`UPDATE outgoing_tmp_aliases SET created_at = ? WHERE wire_tmp_id = ?`, oldMS, wireUUID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE google_pending_texts SET started_at = ? WHERE tmp_id = ?`, oldMS, localID); err != nil {
		t.Fatal(err)
	}

	// Startup repair runs expired alias pruning; the open receipt's alias must survive.
	if _, err := s.RepairOrphanTmpMessages(); err != nil {
		t.Fatal(err)
	}
	resolved, err := s.ResolveGoogleTmpAlias("conv-offline", wireUUID)
	if err != nil || resolved != localID {
		t.Fatalf("alias pruned for open receipt: resolved=%q, want %q, err=%v", resolved, localID, err)
	}

	// When the tagged echo arrives later, it resolves via the surviving alias and leaves 0 duplicates.
	if err := s.StoreGoogleEcho(&Message{
		MessageID:      "canon-after-day",
		ConversationID: "conv-offline",
		Body:           "sent before offline day",
		IsFromMe:       true,
		Status:         "OUTGOING_COMPLETE",
		TimestampMS:    oldMS + 1000,
	}, wireUUID); err != nil {
		t.Fatal(err)
	}
	if rows, err := s.LatestWebMessages("conv-offline", 10); err != nil || len(rows) != 1 || rows[0].MessageID != "canon-after-day" || rows[0].AcknowledgedPending {
		t.Fatalf("expected single canonical row after day-offline echo: %+v, err=%v", rows, err)
	}
}

func TestReceiptOwnedCanonicalExcludedFromScheduledPlaceholderAndStartupRepair(t *testing.T) {
	s, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	now := time.Now().UnixMilli()
	// 1. Web send "OK" settles onto untagged echo "canon-ok".
	if err := s.StageGoogleText("tmp_web_ok", "conv-ok", "OK", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.AcknowledgeGoogleText("tmp_web_ok", "", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.StoreGoogleEcho(&Message{
		MessageID:      "canon-ok",
		ConversationID: "conv-ok",
		Body:           "OK",
		IsFromMe:       true,
		Status:         "OUTGOING_COMPLETE",
		TimestampMS:    now,
	}, ""); err != nil {
		t.Fatal(err)
	}

	// 2. Scheduled send "OK" reserves an alias before the echo (simulate race by
	// setting after_seq = 0 so canon-ok would otherwise be visible to out-of-order lookup).
	schedID, err := s.ReserveGoogleTmpAlias("wire-sched-ok", "sched-ok", "conv-ok")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE outgoing_tmp_aliases SET after_seq = 0 WHERE wire_tmp_id = ?`, "wire-sched-ok"); err != nil {
		t.Fatal(err)
	}
	resolvedID, err := s.RecordOutgoingMessageForWireTmpID(&Message{
		MessageID:      schedID,
		ConversationID: "conv-ok",
		Body:           "OK",
		IsFromMe:       true,
		Status:         "OUTGOING_SENDING",
		TimestampMS:    now + 500,
		SourcePlatform: "sms",
	}, "wire-sched-ok", "")
	if err != nil {
		t.Fatal(err)
	}
	if resolvedID != schedID {
		t.Fatalf("scheduled send wrongly claimed receipt-owned canon-ok: resolvedID=%q, want %q", resolvedID, schedID)
	}
	if msg, err := s.GetMessageByID(schedID); err != nil || msg == nil {
		t.Fatalf("scheduled placeholder missing: %v, %v", msg, err)
	}

	// 3. Startup repair must also exclude receipt-owned canon-ok in both plan and apply queries.
	plan, err := s.PlanTmpPlaceholderRepair(true)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan) != 0 {
		t.Fatalf("startup repair planned pair against receipt-owned canonical: %+v", plan)
	}
	if repaired, err := s.RepairOrphanTmpMessages(); err != nil || repaired != 0 {
		t.Fatalf("startup repair deleted scheduled placeholder using receipt-owned canonical: repaired=%d err=%v", repaired, err)
	}
	if msg, err := s.GetMessageByID(schedID); err != nil || msg == nil {
		t.Fatalf("scheduled placeholder was deleted by startup repair: %v, %v", msg, err)
	}
}

func TestGoogleUntaggedEchoRequiresConfirmedStatusAndRematchesOnConfirm(t *testing.T) {
	s, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	if err := s.StageGoogleText("tmp_retry", "conv-status", "retry me", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.AcknowledgeGoogleText("tmp_retry", "", ""); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixMilli()

	// A failed phone message with the same body must not settle the accepted web retry.
	if err := s.StoreGoogleEcho(&Message{
		MessageID:      "phone-failed",
		ConversationID: "conv-status",
		Body:           "retry me",
		IsFromMe:       true,
		Status:         "OUTGOING_FAILED_GENERIC",
		TimestampMS:    now - 1000,
	}, ""); err != nil {
		t.Fatal(err)
	}
	if pending, err := s.GooglePendingTexts("conv-status"); err != nil || len(pending) != 1 {
		t.Fatalf("failed phone message settled accepted web retry: %+v, err=%v", pending, err)
	}

	// An unconfirmed OUTGOING_SENDING row must not settle yet...
	if err := s.StoreGoogleEcho(&Message{
		MessageID:      "echo-confirming",
		ConversationID: "conv-status",
		Body:           "retry me",
		IsFromMe:       true,
		Status:         "OUTGOING_SENDING",
		TimestampMS:    now + 1000,
	}, ""); err != nil {
		t.Fatal(err)
	}
	if pending, err := s.GooglePendingTexts("conv-status"); err != nil || len(pending) != 1 {
		t.Fatalf("unconfirmed OUTGOING_SENDING row settled receipt prematurely: %+v, err=%v", pending, err)
	}

	// ...and when that same stored row reaches a confirmed status, it settles the receipt.
	if err := s.StoreGoogleEcho(&Message{
		MessageID:      "echo-confirming",
		ConversationID: "conv-status",
		Body:           "",
		IsFromMe:       true,
		Status:         "OUTGOING_SENT",
		TimestampMS:    now + 1000,
	}, ""); err != nil {
		t.Fatal(err)
	}
	if pending, err := s.GooglePendingTexts("conv-status"); err != nil || len(pending) != 0 {
		t.Fatalf("stored row reaching confirmed status did not settle receipt: %+v, err=%v", pending, err)
	}
	var canonical string
	if err := s.db.QueryRow(`SELECT canonical_id FROM google_pending_texts WHERE tmp_id = 'tmp_retry'`).Scan(&canonical); err != nil || canonical != "echo-confirming" {
		t.Fatalf("canonical_id = %q, want echo-confirming (err=%v)", canonical, err)
	}
}

func TestGoogleTagCorrectionRespectsAliasAfterSeqForNewerSend(t *testing.T) {
	s, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	// Send 1 reserves alias and stages receipt.
	tmp1, err := s.ReserveGoogleTmpAlias("wire-1", "key-1", "conv-seq")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.StageGoogleText(tmp1, "conv-seq", "same", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.AcknowledgeGoogleText(tmp1, "", ""); err != nil {
		t.Fatal(err)
	}

	// Untagged echo canon_1 arrives and is inferred-matched to tmp1.
	now := time.Now().UnixMilli()
	if err := s.StoreGoogleEcho(&Message{
		MessageID:      "canon_1",
		ConversationID: "conv-seq",
		Body:           "same",
		IsFromMe:       true,
		Status:         "OUTGOING_COMPLETE",
		TimestampMS:    now,
	}, ""); err != nil {
		t.Fatal(err)
	}

	// Send 2 is staged AFTER canon_1 was already ingested (its alias after_seq >= canon_1's ingest_seq).
	tmp2, err := s.ReserveGoogleTmpAlias("wire-2", "key-2", "conv-seq")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.StageGoogleText(tmp2, "conv-seq", "same", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.AcknowledgeGoogleText(tmp2, "", ""); err != nil {
		t.Fatal(err)
	}

	// Tagged echo canon_2 arrives for tmp1, displacing canon_1.
	// canon_1 was stored before tmp2's alias after_seq, so tmp2 must NOT be hidden behind canon_1.
	if err := s.StoreGoogleEcho(&Message{
		MessageID:      "canon_2",
		ConversationID: "conv-seq",
		Body:           "same",
		IsFromMe:       true,
		Status:         "OUTGOING_COMPLETE",
		TimestampMS:    now + 2000,
	}, "wire-1"); err != nil {
		t.Fatal(err)
	}

	pending, err := s.GooglePendingTexts("conv-seq")
	if err != nil || len(pending) != 1 || pending[0].MessageID != tmp2 {
		t.Fatalf("newer send %s was wrongly hidden behind earlier canon_1: pending=%+v err=%v", tmp2, pending, err)
	}
}

func TestGoogleUntaggedEchoAcceptsFiveMinuteFastPhoneClock(t *testing.T) {
	s, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	for _, tc := range []struct{ id, body string }{
		{"tmp_fast_ok", "ahead 90s"},
		{"tmp_fast_too_far", "ahead 6m"},
	} {
		if err := s.StageGoogleText(tc.id, "conv-fast", tc.body, ""); err != nil {
			t.Fatal(err)
		}
		if err := s.AcknowledgeGoogleText(tc.id, "", ""); err != nil {
			t.Fatal(err)
		}
	}

	now := time.Now()
	if err := s.StoreGoogleEcho(&Message{
		MessageID:      "canon-fast-ok",
		ConversationID: "conv-fast",
		Body:           "ahead 90s",
		IsFromMe:       true,
		Status:         "OUTGOING_COMPLETE",
		TimestampMS:    now.Add(90 * time.Second).UnixMilli(),
	}, ""); err != nil {
		t.Fatal(err)
	}
	if err := s.StoreGoogleEcho(&Message{
		MessageID:      "canon-fast-too-far",
		ConversationID: "conv-fast",
		Body:           "ahead 6m",
		IsFromMe:       true,
		Status:         "OUTGOING_COMPLETE",
		TimestampMS:    now.Add(6 * time.Minute).UnixMilli(),
	}, ""); err != nil {
		t.Fatal(err)
	}

	pending, err := s.GooglePendingTexts("conv-fast")
	if err != nil || len(pending) != 1 || pending[0].MessageID != "tmp_fast_too_far" {
		t.Fatalf("expected only 6m-ahead receipt to remain pending: %+v, err=%v", pending, err)
	}
}

func TestGoogleTaggedEchoSettlesWhenPhoneReusesGoogleID(t *testing.T) {
	s, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	now := time.Now().UnixMilli()
	// Older exact receipt owns Google ID "reused-42".
	if err := s.StageGoogleText("tmp_old_phone", "conv-old", "before reset", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.AcknowledgeGoogleText("tmp_old_phone", "", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.StoreGoogleEcho(&Message{
		MessageID:      "reused-42",
		ConversationID: "conv-old",
		Body:           "before reset",
		IsFromMe:       true,
		Status:         "OUTGOING_COMPLETE",
		TimestampMS:    now - 10000,
	}, "tmp_old_phone"); err != nil {
		t.Fatal(err)
	}

	// Phone resets ID space and reuses "reused-42" for a new send.
	if err := s.StageGoogleText("tmp_new_phone", "conv-new", "after reset", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.AcknowledgeGoogleText("tmp_new_phone", "", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.StoreGoogleEcho(&Message{
		MessageID:      "reused-42",
		ConversationID: "conv-new",
		Body:           "after reset",
		IsFromMe:       true,
		Status:         "OUTGOING_COMPLETE",
		TimestampMS:    now,
	}, "tmp_new_phone"); err != nil {
		t.Fatal(err)
	}

	if pending, err := s.GooglePendingTexts("conv-new"); err != nil || len(pending) != 0 {
		t.Fatalf("new receipt left open after phone reused Google ID: %+v, err=%v", pending, err)
	}
	var owner string
	if err := s.db.QueryRow(`SELECT tmp_id FROM google_pending_texts WHERE canonical_id = 'reused-42'`).Scan(&owner); err != nil || owner != "tmp_new_phone" {
		t.Fatalf("canonical owner = %q, want tmp_new_phone (err=%v)", owner, err)
	}
}

func TestGoogleTagCorrectionDisplacesUnderClockSkew(t *testing.T) {
	for _, tc := range []struct {
		name   string
		offset time.Duration
	}{
		{name: "slow_phone_90s", offset: -90 * time.Second},
		{name: "fast_phone_90s", offset: 90 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := New(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			for _, id := range []string{"tmp_1", "tmp_2"} {
				if err := s.StageGoogleText(id, "conv-skew", "same", ""); err != nil {
					t.Fatal(err)
				}
				if err := s.AcknowledgeGoogleText(id, "", ""); err != nil {
					t.Fatal(err)
				}
			}
			ts := time.Now().Add(tc.offset).UnixMilli()
			if err := s.StoreGoogleEcho(&Message{
				MessageID: "c1", ConversationID: "conv-skew", Body: "same", IsFromMe: true, Status: "OUTGOING_COMPLETE", TimestampMS: ts,
			}, ""); err != nil {
				t.Fatal(err)
			}
			if err := s.StoreGoogleEcho(&Message{
				MessageID: "c2", ConversationID: "conv-skew", Body: "same", IsFromMe: true, Status: "OUTGOING_COMPLETE", TimestampMS: ts + 500,
			}, "tmp_1"); err != nil {
				t.Fatal(err)
			}
			if pending, err := s.GooglePendingTexts("conv-skew"); err != nil || len(pending) != 0 {
				t.Fatalf("displacement under %s left pending receipts: %+v, err=%v", tc.name, pending, err)
			}
		})
	}
}
