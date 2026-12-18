package db

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

func TestGoogleEditCandidates(t *testing.T) {
	outgoing := func(m *Message) {
		m.IsFromMe, m.Status = true, "OUTGOING_DELIVERED"
	}
	for _, tc := range []struct {
		name   string
		change func(a, b *Message)
		want   bool
	}{
		{"1 ms", nil, true},
		{"0 ms", func(a, b *Message) { a.TimestampMS = b.TimestampMS }, false},
		{"10 ms", func(a, b *Message) { a.TimestampMS = b.TimestampMS - 10 }, true},
		{"11 ms", func(a, b *Message) { a.TimestampMS = b.TimestampMS - 11 }, false},
		{"other chat", func(a, b *Message) { a.ConversationID = "other" }, false},
		{"missing chat", func(a, b *Message) { a.ConversationID, b.ConversationID = "", "" }, false},
		{"other direction", func(a, b *Message) { outgoing(a) }, false},
		{"other sender", func(a, b *Message) { a.SenderNumber = "+2" }, false},
		{"unknown sender", func(a, b *Message) { a.SenderNumber, b.SenderNumber = "", "" }, false},
		{"other platform", func(a, b *Message) { a.SourcePlatform = "signal" }, false},
		{"empty ID", func(a, b *Message) { a.MessageID = "" }, false},
		{"temporary", func(a, b *Message) { a.MessageID = "tmp_a" }, false},
		{"pending", func(a, b *Message) { a.Status = "INCOMING_AUTO_DOWNLOADING" }, false},
		{"blank", func(a, b *Message) { a.Body = "  " }, false},
		{"media ID", func(a, b *Message) { a.MediaID = "media" }, false},
		{"media type", func(a, b *Message) { a.MimeType = "image/jpeg" }, false},
		{"new other platform", func(a, b *Message) { b.SourcePlatform = "signal" }, false},
		{"new empty ID", func(a, b *Message) { b.MessageID = "" }, false},
		{"new temporary", func(a, b *Message) { b.MessageID = "tmp_b" }, false},
		{"new pending", func(a, b *Message) { b.Status = "INCOMING_AUTO_DOWNLOADING" }, false},
		{"new blank", func(a, b *Message) { b.Body = "  " }, false},
		{"new media ID", func(a, b *Message) { b.MediaID = "media" }, false},
		{"new media type", func(a, b *Message) { b.MimeType = "image/jpeg" }, false},
		{"outgoing", func(a, b *Message) {
			outgoing(a)
			outgoing(b)
			b.SenderNumber, b.Status = "", "OUTGOING_COMPLETE"
		}, true},
		{"sending", func(a, b *Message) {
			outgoing(a)
			outgoing(b)
			a.Status = "OUTGOING_SENDING"
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestStore(t)
			a := Message{MessageID: "a", ConversationID: "c", SenderNumber: "+1", TimestampMS: 1000, Status: "INCOMING_COMPLETE", Body: "before"}
			b := a
			b.MessageID, b.TimestampMS, b.Body = "b", 1001, "after"
			if tc.change != nil {
				tc.change(&a, &b)
			}
			if err := s.UpsertMessage(&a); err != nil {
				t.Fatal(err)
			}
			res, err := s.StoreGoogleMessageAndReconcile(&b, "", true)
			if err != nil {
				t.Fatal(err)
			}
			got := res.EditCandidates
			if tc.want {
				if len(got) != 1 || *got[0] != a {
					t.Fatalf("expected only %+v, got %v", a, got)
				}
			} else if len(got) != 0 {
				t.Fatalf("unexpected candidate %+v", got[0])
			}
		})
	}
}

func TestGoogleEditCandidatesRequireNewUntaggedLiveDelivery(t *testing.T) {
	s := newTestStore(t)
	a := Message{MessageID: "a", ConversationID: "c", SenderNumber: "+1", TimestampMS: 1000, Status: "INCOMING_COMPLETE", Body: "before"}
	if err := s.UpsertMessage(&a); err != nil {
		t.Fatal(err)
	}
	check := func(id, tag string, live bool) {
		t.Helper()
		b := a
		b.MessageID, b.TimestampMS, b.Body = id, 1001, "after"
		res, err := s.StoreGoogleMessageAndReconcile(&b, tag, live)
		if err != nil {
			t.Fatal(err)
		}
		if len(res.EditCandidates) != 0 {
			t.Fatalf("%s (live=%v) returned candidates %v", id, live, res.EditCandidates)
		}
	}
	check("tagged", "wire", true)
	check("history", "", false)
	check("history", "", true)
	if changed, err := s.MarkGoogleMessageReplaced(&a, "history"); err != nil || !changed {
		t.Fatalf("mark original = %v, %v", changed, err)
	}
	check("already labeled", "", true)

	next := a
	next.MessageID, next.TimestampMS = "next", 1002
	res, err := s.StoreGoogleMessageAndReconcile(&next, "", true)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.EditCandidates) != 3 {
		t.Fatalf("wanted all three messages at 1001, got %v", res.EditCandidates)
	}
}

func TestMarkGoogleMessageReplacedRejectsStaleCandidate(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(m *Message)
	}{
		{"ID", func(m *Message) { m.MessageID = "other" }},
		{"chat", func(m *Message) { m.ConversationID = "other" }},
		{"time", func(m *Message) { m.TimestampMS++ }},
		{"body", func(m *Message) { m.Body = "different" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestStore(t)
			a := Message{MessageID: "a", ConversationID: "c", TimestampMS: 1000, Body: "before", Status: "OUTGOING_COMPLETE", IsFromMe: true}
			current := a
			tc.change(&current)
			if err := s.UpsertMessage(&current); err != nil {
				t.Fatal(err)
			}
			if changed, err := s.MarkGoogleMessageReplaced(&a, "b"); err != nil || changed {
				t.Fatalf("mark original = %v, %v", changed, err)
			}
			got, err := s.GetMessageByID(current.MessageID)
			if err != nil || got == nil || *got != current {
				t.Fatalf("got %+v, %v, want %+v", got, err, current)
			}
		})
	}
}

func TestGoogleEditLabelClearsOnUpsert(t *testing.T) {
	s := newTestStore(t)
	a := Message{MessageID: "a", ConversationID: "c", TimestampMS: 1000, Body: "before", Status: "OUTGOING_COMPLETE", IsFromMe: true}
	if err := s.UpsertMessage(&a); err != nil {
		t.Fatal(err)
	}
	if changed, err := s.MarkGoogleMessageReplaced(&a, "b"); err != nil || !changed {
		t.Fatalf("mark original = %v, %v", changed, err)
	}
	if changed, err := s.MarkGoogleMessageReplaced(&a, "other"); err != nil || changed {
		t.Fatalf("overwrite label = %v, %v", changed, err)
	}
	want := a
	want.ReplacedBy = "b"
	got, err := s.GetMessageByID(a.MessageID)
	if err != nil || got == nil || *got != want {
		t.Fatalf("got %+v, %v, want %+v", got, err, want)
	}
	if data, err := json.Marshal(got); err != nil || !strings.Contains(string(data), `"replaced_by":"b"`) {
		t.Fatalf("labeled message JSON = %s, %v", data, err)
	}
	if s.ftsEnabled {
		hits, err := s.searchMessagesIndexed(a.Body, SearchFilter{Limit: 1})
		if err != nil || len(hits) != 1 || *hits[0] != want {
			t.Fatalf("indexed search = %v, %v, want %+v", hits, err, want)
		}
	}
	if err := s.UpsertMessage(got); err != nil {
		t.Fatal(err)
	}
	got, err = s.GetMessageByID(a.MessageID)
	if err != nil || got == nil || *got != a {
		t.Fatalf("stored again = %+v, %v, want %+v", got, err, a)
	}
	if data, err := json.Marshal(got); err != nil || strings.Contains(string(data), "replaced_by") {
		t.Fatalf("unlabeled message JSON = %s, %v", data, err)
	}
}

func TestNewRequiresReplacedBy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "messages.db")
	database, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	// Fill the old schema to SQLite's column limit so the new ALTER must fail.
	var limit int
	if err := database.QueryRow(`SELECT substr(compile_options, length('MAX_COLUMN=') + 1)
		FROM pragma_compile_options WHERE compile_options GLOB 'MAX_COLUMN=*'`).Scan(&limit); err != nil {
		t.Fatal(err)
	}
	columns := strings.Split(strings.TrimSuffix(messageColumns, ", replaced_by"), ", ")
	columns = append(columns, "signal_edit_times")
	for len(columns) < limit {
		columns = append(columns, fmt.Sprintf("extra%d", len(columns)))
	}
	if _, err := database.Exec("CREATE TABLE messages (" + strings.Join(columns, ", ") + ")"); err != nil {
		t.Fatal(err)
	}
	s, err := New(path)
	if err == nil {
		s.Close()
		t.Fatal("opened a store without replaced_by")
	}
	if !strings.Contains(err.Error(), "replaced_by") {
		t.Fatalf("unexpected open error: %v", err)
	}
}
