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

func TestGoogleUntaggedEchoPairsIdenticalSendsOnceDespitePhoneClockSkew(t *testing.T) {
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
	if err := s.StoreLiveGoogleEcho(old, "", time.Now()); err != nil {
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
	if err := s.StoreLiveGoogleEcho(echo, "", time.Now()); err != nil {
		t.Fatal(err)
	}
	assertPending(1)
	if err := s.StoreLiveGoogleEcho(echo, "", time.Now()); err != nil {
		t.Fatal(err)
	}
	assertPending(1)
	echo.MessageID = "124"
	if err := s.StoreLiveGoogleEcho(echo, "", time.Now()); err != nil {
		t.Fatal(err)
	}
	assertPending(0)
	for i, want := range []string{"123", "124"} {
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
