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
	old := &Message{MessageID: "100", ConversationID: "thread", Body: "same", IsFromMe: true, TimestampMS: time.Now().Add(-time.Second).UnixMilli()}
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
	// Also reject a not-yet-stored historical lookalike dated before staging.
	older := *old
	older.MessageID = "101"
	if err := s.StoreGoogleEcho(&older, ""); err != nil {
		t.Fatal(err)
	}
	assertPending(2)
	echo := &Message{MessageID: "123", ConversationID: "thread", Body: "same", IsFromMe: true, TimestampMS: time.Now().Add(-45123 * time.Millisecond).UnixMilli()}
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
			first := &Message{MessageID: "123", ConversationID: "thread", Body: "same", ReplyToID: "reply", IsFromMe: true, TimestampMS: time.Now().UnixMilli()}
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
	echo := &Message{MessageID: "123", ConversationID: thread, Body: "acknowledged while online", IsFromMe: true, TimestampMS: started.Add(time.Second).UnixMilli()}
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
	original := &Message{MessageID: "123", ConversationID: "thread", Body: "original body", IsFromMe: true, TimestampMS: time.Now().UnixMilli()}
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
