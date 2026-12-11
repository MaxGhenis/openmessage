package db

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/maxghenis/openmessage/internal/v2keys"
)

// newTestStore creates an in-memory Store for testing.
func newTestStore(t *testing.T) *Store {
	t.Helper()
	store, err := New(":memory:")
	if err != nil {
		t.Fatalf("failed to create test store: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	return store
}

func TestUpsertMessage_InsertAndUpdate(t *testing.T) {
	store := newTestStore(t)

	t.Run("insert new message", func(t *testing.T) {
		msg := &Message{
			MessageID:      "msg-1",
			ConversationID: "conv-1",
			SenderName:     "Alice",
			SenderNumber:   "+15551234567",
			Body:           "Hello",
			TimestampMS:    1000,
			Status:         "sent",
			IsFromMe:       false,
		}
		if err := store.UpsertMessage(msg); err != nil {
			t.Fatalf("insert message: %v", err)
		}

		got, err := store.GetMessageByID("msg-1")
		if err != nil {
			t.Fatalf("get message: %v", err)
		}
		if got == nil {
			t.Fatal("expected message, got nil")
		}
		if got.Body != "Hello" {
			t.Errorf("body: got %q, want %q", got.Body, "Hello")
		}
		if got.SenderName != "Alice" {
			t.Errorf("sender_name: got %q, want %q", got.SenderName, "Alice")
		}
		if got.Status != "sent" {
			t.Errorf("status: got %q, want %q", got.Status, "sent")
		}
		if got.SourcePlatform != "sms" {
			t.Errorf("source platform: got %q, want sms", got.SourcePlatform)
		}
	})

	t.Run("update existing message", func(t *testing.T) {
		msg := &Message{
			MessageID:      "msg-1",
			ConversationID: "conv-1",
			SenderName:     "Alice",
			SenderNumber:   "+15551234567",
			Body:           "Hello (edited)",
			TimestampMS:    1000,
			Status:         "delivered",
			IsFromMe:       false,
		}
		if err := store.UpsertMessage(msg); err != nil {
			t.Fatalf("update message: %v", err)
		}

		got, err := store.GetMessageByID("msg-1")
		if err != nil {
			t.Fatalf("get message: %v", err)
		}
		if got.Body != "Hello (edited)" {
			t.Errorf("body after update: got %q, want %q", got.Body, "Hello (edited)")
		}
		if got.Status != "delivered" {
			t.Errorf("status after update: got %q, want %q", got.Status, "delivered")
		}
	})

	t.Run("upsert preserves all fields", func(t *testing.T) {
		msg := &Message{
			MessageID:      "msg-full",
			ConversationID: "conv-1",
			SenderName:     "Bob",
			SenderNumber:   "+15559876543",
			Body:           "Full message",
			TimestampMS:    2000,
			Status:         "read",
			IsFromMe:       true,
			MentionsMe:     true,
			MediaID:        "media-xyz",
			MimeType:       "image/png",
			DecryptionKey:  "deadbeef",
			Reactions:      `[{"emoji":"thumbsup","count":1}]`,
			ReplyToID:      "msg-1",
		}
		if err := store.UpsertMessage(msg); err != nil {
			t.Fatalf("upsert full message: %v", err)
		}

		got, err := store.GetMessageByID("msg-full")
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		if got.MediaID != "media-xyz" {
			t.Errorf("MediaID: got %q, want %q", got.MediaID, "media-xyz")
		}
		if got.MimeType != "image/png" {
			t.Errorf("MimeType: got %q, want %q", got.MimeType, "image/png")
		}
		if got.DecryptionKey != "deadbeef" {
			t.Errorf("DecryptionKey: got %q, want %q", got.DecryptionKey, "deadbeef")
		}
		if got.Reactions != `[{"emoji":"thumbsup","count":1}]` {
			t.Errorf("Reactions: got %q", got.Reactions)
		}
		if got.ReplyToID != "msg-1" {
			t.Errorf("ReplyToID: got %q, want %q", got.ReplyToID, "msg-1")
		}
		if !got.IsFromMe {
			t.Error("IsFromMe: got false, want true")
		}
		if !got.MentionsMe {
			t.Error("MentionsMe: got false, want true")
		}
	})

	t.Run("upsert ignores transcript fields", func(t *testing.T) {
		msg := &Message{
			MessageID:       "msg-transcript",
			ConversationID:  "conv-1",
			Body:            "[Voice note]",
			MediaID:         "media-1",
			MimeType:        "audio/ogg",
			TimestampMS:     3000,
			Transcript:      "seeded transcript",
			TranscribedAtMS: 12345,
			TranscriptModel: "whisper-large-v3",
			SourcePlatform:  "sms",
			SenderName:      "Alice",
			SenderNumber:    "+15551234567",
		}
		if err := store.UpsertMessage(msg); err != nil {
			t.Fatalf("upsert transcript-bearing message: %v", err)
		}

		got, err := store.GetMessageByID("msg-transcript")
		if err != nil {
			t.Fatalf("get message: %v", err)
		}
		if got == nil {
			t.Fatal("expected message, got nil")
		}
		if got.Transcript != "" || got.TranscribedAtMS != 0 || got.TranscriptModel != "" {
			t.Fatalf("UpsertMessage should not persist transcript fields, got transcript=%q transcribed_at=%d model=%q", got.Transcript, got.TranscribedAtMS, got.TranscriptModel)
		}
	})
}

// TestUpsertMessage_StatusUpdatePreservesContent guards the data-loss path
// where a status-only re-delivery of an existing message_id (empty media /
// reactions / body, as happens on delivery/read receipts) must NOT wipe the
// media references and reactions already stored on the complete row.
func TestUpsertMessage_StatusUpdatePreservesContent(t *testing.T) {
	store := newTestStore(t)

	full := &Message{
		MessageID:      "msg-media",
		ConversationID: "conv-1",
		SenderName:     "Alice",
		SenderNumber:   "+15551234567",
		Body:           "Check this photo",
		TimestampMS:    1000,
		Status:         "sent",
		MediaID:        "media-abc",
		MimeType:       "image/jpeg",
		DecryptionKey:  "cafebabe",
		Reactions:      `[{"emoji":"heart","count":2}]`,
		ReplyToID:      "msg-0",
	}
	if err := store.UpsertMessage(full); err != nil {
		t.Fatalf("insert full message: %v", err)
	}

	// Simulate a status-only update: same message_id, only status changes,
	// content fields empty (this is exactly what the live bridges re-deliver).
	statusOnly := &Message{
		MessageID:      "msg-media",
		ConversationID: "conv-1",
		SenderName:     "",
		SenderNumber:   "",
		Body:           "",
		TimestampMS:    0,
		Status:         "delivered",
	}
	if err := store.UpsertMessage(statusOnly); err != nil {
		t.Fatalf("status-only upsert: %v", err)
	}

	got, err := store.GetMessageByID("msg-media")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	// Volatile field updated...
	if got.Status != "delivered" {
		t.Errorf("status: got %q, want %q", got.Status, "delivered")
	}
	// ...content preserved.
	if got.MediaID != "media-abc" {
		t.Errorf("MediaID wiped: got %q, want %q", got.MediaID, "media-abc")
	}
	if got.MimeType != "image/jpeg" {
		t.Errorf("MimeType wiped: got %q, want %q", got.MimeType, "image/jpeg")
	}
	if got.DecryptionKey != "cafebabe" {
		t.Errorf("DecryptionKey wiped: got %q, want %q", got.DecryptionKey, "cafebabe")
	}
	if got.Reactions != `[{"emoji":"heart","count":2}]` {
		t.Errorf("Reactions wiped: got %q", got.Reactions)
	}
	if got.Body != "Check this photo" {
		t.Errorf("Body wiped: got %q, want %q", got.Body, "Check this photo")
	}
	if got.SenderName != "Alice" {
		t.Errorf("SenderName wiped: got %q, want %q", got.SenderName, "Alice")
	}
	if got.TimestampMS != 1000 {
		t.Errorf("TimestampMS wiped: got %d, want %d", got.TimestampMS, 1000)
	}
	if got.ReplyToID != "msg-0" {
		t.Errorf("ReplyToID wiped: got %q, want %q", got.ReplyToID, "msg-0")
	}

	// A genuine edit (non-empty body) must still update the body.
	edit := &Message{
		MessageID:      "msg-media",
		ConversationID: "conv-1",
		Body:           "Check this photo (edited)",
		TimestampMS:    1500,
		Status:         "delivered",
	}
	if err := store.UpsertMessage(edit); err != nil {
		t.Fatalf("edit upsert: %v", err)
	}
	got, err = store.GetMessageByID("msg-media")
	if err != nil {
		t.Fatalf("get after edit: %v", err)
	}
	if got.Body != "Check this photo (edited)" {
		t.Errorf("edit not applied: got %q", got.Body)
	}
	if got.MediaID != "media-abc" {
		t.Errorf("MediaID wiped on edit: got %q", got.MediaID)
	}
}

func TestGetMessages_Filters(t *testing.T) {
	store := newTestStore(t)

	// Seed messages from different senders at different times.
	msgs := []Message{
		{MessageID: "m1", ConversationID: "c1", SenderNumber: "+1111", Body: "A", TimestampMS: 1000},
		{MessageID: "m2", ConversationID: "c1", SenderNumber: "+2222", Body: "B", TimestampMS: 2000},
		{MessageID: "m3", ConversationID: "c1", SenderNumber: "+1111", Body: "C", TimestampMS: 3000},
		{MessageID: "m4", ConversationID: "c2", SenderNumber: "+1111", Body: "D", TimestampMS: 4000},
		{MessageID: "m5", ConversationID: "c2", SenderNumber: "+3333", Body: "E", TimestampMS: 5000},
	}
	for i := range msgs {
		if err := store.UpsertMessage(&msgs[i]); err != nil {
			t.Fatalf("seed message %d: %v", i, err)
		}
	}

	t.Run("filter by phone number", func(t *testing.T) {
		got, err := store.GetMessages("+1111", 0, 0, 100)
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		if len(got) != 3 {
			t.Fatalf("count: got %d, want 3", len(got))
		}
		// Results should be ordered by timestamp DESC.
		if got[0].MessageID != "m4" {
			t.Errorf("first result: got %q, want m4", got[0].MessageID)
		}
	})

	t.Run("filter by after timestamp", func(t *testing.T) {
		got, err := store.GetMessages("", 3000, 0, 100)
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		if len(got) != 3 {
			t.Fatalf("count: got %d, want 3 (timestamps 3000, 4000, 5000)", len(got))
		}
	})

	t.Run("filter by before timestamp", func(t *testing.T) {
		got, err := store.GetMessages("", 0, 2000, 100)
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		if len(got) != 2 {
			t.Fatalf("count: got %d, want 2 (timestamps 1000, 2000)", len(got))
		}
	})

	t.Run("filter by after and before timestamp", func(t *testing.T) {
		got, err := store.GetMessages("", 2000, 4000, 100)
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		if len(got) != 3 {
			t.Fatalf("count: got %d, want 3 (timestamps 2000, 3000, 4000)", len(got))
		}
	})

	t.Run("filter by phone number and time range", func(t *testing.T) {
		got, err := store.GetMessages("+1111", 1500, 3500, 100)
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		if len(got) != 1 {
			t.Fatalf("count: got %d, want 1 (only m3 at 3000)", len(got))
		}
		if got[0].MessageID != "m3" {
			t.Errorf("got %q, want m3", got[0].MessageID)
		}
	})

	t.Run("limit constrains results", func(t *testing.T) {
		got, err := store.GetMessages("", 0, 0, 2)
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		if len(got) != 2 {
			t.Fatalf("count: got %d, want 2", len(got))
		}
		// Should be the two most recent (DESC order).
		if got[0].MessageID != "m5" {
			t.Errorf("first: got %q, want m5", got[0].MessageID)
		}
		if got[1].MessageID != "m4" {
			t.Errorf("second: got %q, want m4", got[1].MessageID)
		}
	})

	t.Run("no filters returns all up to limit", func(t *testing.T) {
		got, err := store.GetMessages("", 0, 0, 100)
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		if len(got) != 5 {
			t.Fatalf("count: got %d, want 5", len(got))
		}
	})

	t.Run("wrong phone number returns empty", func(t *testing.T) {
		got, err := store.GetMessages("+9999", 0, 0, 100)
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		if len(got) != 0 {
			t.Errorf("count: got %d, want 0", len(got))
		}
	})
}

func TestGetMessagesByConversation(t *testing.T) {
	store := newTestStore(t)

	// Seed messages across two conversations.
	for i := 0; i < 5; i++ {
		store.UpsertMessage(&Message{
			MessageID:      fmt.Sprintf("c1-m%d", i),
			ConversationID: "conv-1",
			Body:           fmt.Sprintf("msg %d", i),
			TimestampMS:    int64(1000 + i*100),
		})
	}
	for i := 0; i < 3; i++ {
		store.UpsertMessage(&Message{
			MessageID:      fmt.Sprintf("c2-m%d", i),
			ConversationID: "conv-2",
			Body:           fmt.Sprintf("msg %d", i),
			TimestampMS:    int64(2000 + i*100),
		})
	}

	t.Run("returns only messages from specified conversation", func(t *testing.T) {
		got, err := store.GetMessagesByConversation("conv-1", 100)
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		if len(got) != 5 {
			t.Fatalf("count: got %d, want 5", len(got))
		}
		for _, m := range got {
			if m.ConversationID != "conv-1" {
				t.Errorf("message %s has conversation %q, want conv-1", m.MessageID, m.ConversationID)
			}
		}
	})

	t.Run("ordered by timestamp DESC", func(t *testing.T) {
		got, err := store.GetMessagesByConversation("conv-1", 100)
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		for i := 1; i < len(got); i++ {
			if got[i].TimestampMS > got[i-1].TimestampMS {
				t.Errorf("not DESC: msg[%d].ts=%d > msg[%d].ts=%d", i, got[i].TimestampMS, i-1, got[i-1].TimestampMS)
			}
		}
	})

	t.Run("limit constrains results", func(t *testing.T) {
		got, err := store.GetMessagesByConversation("conv-1", 3)
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		if len(got) != 3 {
			t.Fatalf("count: got %d, want 3", len(got))
		}
	})

	t.Run("nonexistent conversation returns empty", func(t *testing.T) {
		got, err := store.GetMessagesByConversation("nonexistent", 100)
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		if len(got) != 0 {
			t.Errorf("count: got %d, want 0", len(got))
		}
	})
}

func TestGetMessagesByConversationsReturnsNewestLimitAscending(t *testing.T) {
	store := newTestStore(t)

	for i := 0; i < 6; i++ {
		if err := store.UpsertMessage(&Message{
			MessageID:      fmt.Sprintf("conv-1-%d", i),
			ConversationID: "conv-1",
			Body:           fmt.Sprintf("c1 msg %d", i),
			TimestampMS:    int64(1000 + i*100),
		}); err != nil {
			t.Fatalf("seed conv-1 message %d: %v", i, err)
		}
		if err := store.UpsertMessage(&Message{
			MessageID:      fmt.Sprintf("conv-2-%d", i),
			ConversationID: "conv-2",
			Body:           fmt.Sprintf("c2 msg %d", i),
			TimestampMS:    int64(1050 + i*100),
		}); err != nil {
			t.Fatalf("seed conv-2 message %d: %v", i, err)
		}
	}

	got, err := store.GetMessagesByConversations([]string{"conv-1", "conv-2"}, 5)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if len(got) != 5 {
		t.Fatalf("count: got %d, want 5", len(got))
	}

	wantIDs := []string{"conv-2-3", "conv-1-4", "conv-2-4", "conv-1-5", "conv-2-5"}
	for i, want := range wantIDs {
		if got[i].MessageID != want {
			t.Fatalf("msg[%d]: got %q, want %q", i, got[i].MessageID, want)
		}
	}
}

func TestGetMessagesByConversationsRangeReturnsNewestLimitAscending(t *testing.T) {
	store := newTestStore(t)

	for i := 0; i < 6; i++ {
		if err := store.UpsertMessage(&Message{
			MessageID:      fmt.Sprintf("range-1-%d", i),
			ConversationID: "conv-1",
			Body:           fmt.Sprintf("range c1 msg %d", i),
			TimestampMS:    int64(1000 + i*100),
		}); err != nil {
			t.Fatalf("seed range conv-1 message %d: %v", i, err)
		}
		if err := store.UpsertMessage(&Message{
			MessageID:      fmt.Sprintf("range-2-%d", i),
			ConversationID: "conv-2",
			Body:           fmt.Sprintf("range c2 msg %d", i),
			TimestampMS:    int64(1050 + i*100),
		}); err != nil {
			t.Fatalf("seed range conv-2 message %d: %v", i, err)
		}
	}

	got, err := store.GetMessagesByConversationsRange([]string{"conv-1", "conv-2"}, 1200, 1600, 4)
	if err != nil {
		t.Fatalf("get range: %v", err)
	}
	if len(got) != 4 {
		t.Fatalf("count: got %d, want 4", len(got))
	}

	wantIDs := []string{"range-1-4", "range-2-4", "range-1-5", "range-2-5"}
	for i, want := range wantIDs {
		if got[i].MessageID != want {
			t.Fatalf("msg[%d]: got %q, want %q", i, got[i].MessageID, want)
		}
	}
}

func TestGetMessagesByConversationsUsesMessageIDTieBreaker(t *testing.T) {
	store := newTestStore(t)

	for _, msg := range []*Message{
		{MessageID: "a", ConversationID: "conv-1", TimestampMS: 1000},
		{MessageID: "b", ConversationID: "conv-1", TimestampMS: 1000},
		{MessageID: "c", ConversationID: "conv-1", TimestampMS: 1000},
	} {
		if err := store.UpsertMessage(msg); err != nil {
			t.Fatalf("seed %s: %v", msg.MessageID, err)
		}
	}

	got, err := store.GetMessagesByConversations([]string{"conv-1"}, 2)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("count: got %d, want 2", len(got))
	}
	if got[0].MessageID != "b" || got[1].MessageID != "c" {
		t.Fatalf("got ids [%s %s], want [b c]", got[0].MessageID, got[1].MessageID)
	}
}

func TestGetMessagesByConversationsRangeUsesMessageIDTieBreaker(t *testing.T) {
	store := newTestStore(t)

	for _, msg := range []*Message{
		{MessageID: "a", ConversationID: "conv-1", TimestampMS: 1000},
		{MessageID: "b", ConversationID: "conv-1", TimestampMS: 1000},
		{MessageID: "c", ConversationID: "conv-1", TimestampMS: 1000},
	} {
		if err := store.UpsertMessage(msg); err != nil {
			t.Fatalf("seed %s: %v", msg.MessageID, err)
		}
	}

	got, err := store.GetMessagesByConversationsRange([]string{"conv-1"}, 900, 1100, 2)
	if err != nil {
		t.Fatalf("get range: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("count: got %d, want 2", len(got))
	}
	if got[0].MessageID != "b" || got[1].MessageID != "c" {
		t.Fatalf("got ids [%s %s], want [b c]", got[0].MessageID, got[1].MessageID)
	}
}

func TestSetMessageTranscript(t *testing.T) {
	store := newTestStore(t)

	msg := &Message{
		MessageID:      "audio-1",
		ConversationID: "conv-1",
		Body:           "[Voice note]",
		MediaID:        "media-x",
		MimeType:       "audio/ogg",
		TimestampMS:    1700000000000,
	}
	if err := store.UpsertMessage(msg); err != nil {
		t.Fatalf("upsert: %v", err)
	}

	got, err := store.GetMessageByID("audio-1")
	if err != nil {
		t.Fatal(err)
	}
	if got.Transcript != "" {
		t.Errorf("expected empty transcript, got %q", got.Transcript)
	}
	if got.TranscribedAtMS != 0 {
		t.Errorf("expected zero transcribed_at, got %d", got.TranscribedAtMS)
	}

	firstModel := "faster-whisper:base.en"
	if err := store.SetMessageTranscript("audio-1", "hello world", &firstModel); err != nil {
		t.Fatalf("set transcript: %v", err)
	}

	got, err = store.GetMessageByID("audio-1")
	if err != nil {
		t.Fatal(err)
	}
	if got.Transcript != "hello world" {
		t.Errorf("transcript: %q", got.Transcript)
	}
	if got.TranscriptModel != "faster-whisper:base.en" {
		t.Errorf("model: %q", got.TranscriptModel)
	}
	if got.TranscribedAtMS == 0 {
		t.Errorf("expected non-zero transcribed_at")
	}
	firstTranscribedAt := got.TranscribedAtMS

	if err := store.UpsertMessage(msg); err != nil {
		t.Fatalf("re-upsert: %v", err)
	}
	got, err = store.GetMessageByID("audio-1")
	if err != nil {
		t.Fatal(err)
	}
	if got.Transcript != "hello world" {
		t.Fatalf("transcript wiped by re-sync — got %q", got.Transcript)
	}

	updatedModel := "faster-whisper:large-v3"
	if err := store.SetMessageTranscript("audio-1", "better text", &updatedModel); err != nil {
		t.Fatalf("set transcript again: %v", err)
	}
	got, err = store.GetMessageByID("audio-1")
	if err != nil {
		t.Fatal(err)
	}
	if got.Transcript != "better text" {
		t.Errorf("transcript not overwritten: %q", got.Transcript)
	}
	if got.TranscriptModel != "faster-whisper:large-v3" {
		t.Errorf("model not overwritten: %q", got.TranscriptModel)
	}
	if got.TranscribedAtMS <= firstTranscribedAt {
		t.Errorf("expected updated transcribed_at, got %d <= %d", got.TranscribedAtMS, firstTranscribedAt)
	}

	updatedAt := got.TranscribedAtMS
	if err := store.SetMessageTranscript("audio-1", "better text", &updatedModel); err != nil {
		t.Fatalf("idempotent rewrite: %v", err)
	}
	got, err = store.GetMessageByID("audio-1")
	if err != nil {
		t.Fatal(err)
	}
	if got.TranscribedAtMS != updatedAt {
		t.Errorf("unchanged transcribed_at on identical rewrite: got %d, want %d", got.TranscribedAtMS, updatedAt)
	}

	if err := store.SetMessageTranscript("audio-1", "updated text without new model", nil); err != nil {
		t.Fatalf("preserve model when omitted: %v", err)
	}
	got, err = store.GetMessageByID("audio-1")
	if err != nil {
		t.Fatal(err)
	}
	if got.TranscriptModel != "faster-whisper:large-v3" {
		t.Fatalf("model changed when omitted: got %q, want faster-whisper:large-v3", got.TranscriptModel)
	}

	clearModel := "faster-whisper:large-v3"
	if err := store.SetMessageTranscript("audio-1", "", &clearModel); err != nil {
		t.Fatalf("clear transcript: %v", err)
	}
	got, err = store.GetMessageByID("audio-1")
	if err != nil {
		t.Fatal(err)
	}
	if got.Transcript != "" || got.TranscribedAtMS != 0 || got.TranscriptModel != "" {
		t.Errorf("expected transcript metadata cleared, got transcript=%q transcribed_at=%d model=%q", got.Transcript, got.TranscribedAtMS, got.TranscriptModel)
	}
	if err := store.SetMessageTranscript("audio-1", "", nil); err != nil {
		t.Fatalf("idempotent clear: %v", err)
	}
	got, err = store.GetMessageByID("audio-1")
	if err != nil {
		t.Fatal(err)
	}
	if got.Transcript != "" || got.TranscribedAtMS != 0 || got.TranscriptModel != "" {
		t.Errorf("expected cleared transcript metadata after idempotent clear, got transcript=%q transcribed_at=%d model=%q", got.Transcript, got.TranscribedAtMS, got.TranscriptModel)
	}

	if err := store.SetMessageTranscript("nonexistent", "x", nil); err == nil {
		t.Errorf("expected error for nonexistent message_id")
	}

	got, err = store.GetMessageByID("audio-1")
	if err != nil {
		t.Fatal(err)
	}
	if got.Body != "[Voice note]" || got.MediaID != "media-x" || got.MimeType != "audio/ogg" {
		t.Errorf("audio metadata mutated: body=%q media_id=%q mime_type=%q", got.Body, got.MediaID, got.MimeType)
	}
}

func TestSetMessageTranscriptRejectsOversizedValues(t *testing.T) {
	store := newTestStore(t)
	if err := store.UpsertMessage(&Message{
		MessageID:      "audio-oversized",
		ConversationID: "c1",
		Body:           "[Voice note]",
		MediaID:        "media-x",
		MimeType:       "audio/ogg",
		TimestampMS:    1000,
	}); err != nil {
		t.Fatal(err)
	}

	tooLongTranscript := strings.Repeat("x", MaxTranscriptBytes+1)
	if err := store.SetMessageTranscript("audio-oversized", tooLongTranscript, nil); err == nil {
		t.Fatal("expected oversized transcript error")
	}
	tooLongModel := strings.Repeat("m", MaxTranscriptModelBytes+1)
	if err := store.SetMessageTranscript("audio-oversized", "ok", &tooLongModel); err == nil {
		t.Fatal("expected oversized model error")
	}
}

func TestSearchMessages_Comprehensive(t *testing.T) {
	store := newTestStore(t)

	msgs := []Message{
		{MessageID: "s1", SenderNumber: "+1111", Body: "Hello world", TimestampMS: 1000},
		{MessageID: "s2", SenderNumber: "+2222", Body: "hello there", TimestampMS: 2000},
		{MessageID: "s3", SenderNumber: "+1111", Body: "HELLO AGAIN", TimestampMS: 3000},
		{MessageID: "s4", SenderNumber: "+1111", Body: "Goodbye", TimestampMS: 4000},
		{MessageID: "s5", SenderNumber: "+2222", Body: "Nothing relevant", TimestampMS: 5000},
	}
	for i := range msgs {
		if err := store.UpsertMessage(&msgs[i]); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}

	t.Run("case insensitive search via LIKE", func(t *testing.T) {
		// SQLite LIKE is case-insensitive for ASCII by default.
		got, err := store.SearchMessages("hello", "", 100)
		if err != nil {
			t.Fatalf("search: %v", err)
		}
		if len(got) != 3 {
			t.Errorf("count: got %d, want 3", len(got))
		}
	})

	t.Run("search with phone number filter", func(t *testing.T) {
		got, err := store.SearchMessages("hello", "+1111", 100)
		if err != nil {
			t.Fatalf("search: %v", err)
		}
		if len(got) != 2 {
			t.Errorf("count: got %d, want 2", len(got))
		}
	})

	t.Run("search with limit", func(t *testing.T) {
		got, err := store.SearchMessages("hello", "", 1)
		if err != nil {
			t.Fatalf("search: %v", err)
		}
		if len(got) != 1 {
			t.Errorf("count: got %d, want 1", len(got))
		}
		// Should return the most recent match (DESC order).
		if got[0].MessageID != "s3" {
			t.Errorf("got %q, want s3 (most recent hello)", got[0].MessageID)
		}
	})

	t.Run("no results for nonexistent query", func(t *testing.T) {
		got, err := store.SearchMessages("zzzzz", "", 100)
		if err != nil {
			t.Fatalf("search: %v", err)
		}
		if len(got) != 0 {
			t.Errorf("count: got %d, want 0", len(got))
		}
	})

	t.Run("special characters in search query", func(t *testing.T) {
		// Insert a message with special characters.
		store.UpsertMessage(&Message{
			MessageID:   "s-special",
			Body:        "Price is $100.00 (50% off!)",
			TimestampMS: 6000,
		})

		got, err := store.SearchMessages("$100", "", 100)
		if err != nil {
			t.Fatalf("search: %v", err)
		}
		if len(got) != 1 {
			t.Errorf("count: got %d, want 1", len(got))
		}

		got, err = store.SearchMessages("50%", "", 100)
		if err != nil {
			t.Fatalf("search: %v", err)
		}
		if len(got) != 1 {
			t.Errorf("count: got %d, want 1", len(got))
		}
	})

	t.Run("search with emoji in body", func(t *testing.T) {
		store.UpsertMessage(&Message{
			MessageID:   "s-emoji",
			Body:        "Great job! 🎉",
			TimestampMS: 7000,
		})
		got, err := store.SearchMessages("🎉", "", 100)
		if err != nil {
			t.Fatalf("search: %v", err)
		}
		if len(got) != 1 {
			t.Errorf("count: got %d, want 1", len(got))
		}
	})

	t.Run("partial word match", func(t *testing.T) {
		got, err := store.SearchMessages("ell", "", 100)
		if err != nil {
			t.Fatalf("search: %v", err)
		}
		// Should match "Hello world", "hello there", "HELLO AGAIN".
		if len(got) != 3 {
			t.Errorf("count: got %d, want 3", len(got))
		}
	})
}

func TestSearchMessagesStatusOnlyUpsertPreservesFTSBody(t *testing.T) {
	store := newTestStore(t)
	if !store.ftsEnabled {
		t.Skip("fts index not enabled in this sqlite build")
	}
	for _, msg := range []Message{
		{MessageID: "fts-status-1", ConversationID: "c1", Body: "needle alpha", TimestampMS: 1000},
		{MessageID: "fts-status-2", ConversationID: "c1", Body: "needle beta", TimestampMS: 2000},
	} {
		if err := store.UpsertMessage(&msg); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	if err := store.UpsertMessage(&Message{
		MessageID:      "fts-status-1",
		ConversationID: "c1",
		Body:           "",
		Status:         "OUTGOING_DELIVERED",
		TimestampMS:    3000,
	}); err != nil {
		t.Fatalf("status-only upsert: %v", err)
	}

	got, err := store.SearchMessages("needle", "", 10)
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("search result count = %d, want 2: %#v", len(got), got)
	}
	seen := map[string]bool{}
	for _, msg := range got {
		seen[msg.MessageID] = true
	}
	if !seen["fts-status-1"] || !seen["fts-status-2"] {
		t.Fatalf("expected both messages to remain searchable, got %#v", seen)
	}
}

func TestGetMessageByID_EdgeCases(t *testing.T) {
	store := newTestStore(t)

	store.UpsertMessage(&Message{
		MessageID:      "msg-exists",
		ConversationID: "c1",
		Body:           "I exist",
		TimestampMS:    1000,
	})

	t.Run("existing message returns correctly", func(t *testing.T) {
		got, err := store.GetMessageByID("msg-exists")
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		if got == nil {
			t.Fatal("expected message, got nil")
		}
		if got.Body != "I exist" {
			t.Errorf("body: got %q, want %q", got.Body, "I exist")
		}
	})

	t.Run("nonexistent message returns nil without error", func(t *testing.T) {
		got, err := store.GetMessageByID("does-not-exist")
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		if got != nil {
			t.Errorf("expected nil, got %+v", got)
		}
	})

	t.Run("empty ID returns nil without error", func(t *testing.T) {
		got, err := store.GetMessageByID("")
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		if got != nil {
			t.Errorf("expected nil, got %+v", got)
		}
	})
}

func TestDeleteTmpMessages_Comprehensive(t *testing.T) {
	store := newTestStore(t)

	t.Run("deletes only tmp_ messages in specified conversation", func(t *testing.T) {
		store.UpsertMessage(&Message{MessageID: "tmp_aaa", ConversationID: "c1", TimestampMS: 1000})
		store.UpsertMessage(&Message{MessageID: "tmp_bbb", ConversationID: "c1", TimestampMS: 1001})
		store.UpsertMessage(&Message{MessageID: "real-1", ConversationID: "c1", TimestampMS: 900})
		store.UpsertMessage(&Message{MessageID: "tmp_ccc", ConversationID: "c2", TimestampMS: 1000})

		n, err := store.DeleteTmpMessages("c1")
		if err != nil {
			t.Fatalf("delete: %v", err)
		}
		if n != 2 {
			t.Errorf("deleted count: got %d, want 2", n)
		}

		// c1 should have only the real message.
		c1Msgs, _ := store.GetMessagesByConversation("c1", 100)
		if len(c1Msgs) != 1 {
			t.Fatalf("c1 messages: got %d, want 1", len(c1Msgs))
		}
		if c1Msgs[0].MessageID != "real-1" {
			t.Errorf("remaining message: got %q, want real-1", c1Msgs[0].MessageID)
		}

		// c2 should be untouched.
		c2Msgs, _ := store.GetMessagesByConversation("c2", 100)
		if len(c2Msgs) != 1 {
			t.Fatalf("c2 messages: got %d, want 1", len(c2Msgs))
		}
	})

	t.Run("no tmp_ messages returns zero", func(t *testing.T) {
		store2 := newTestStore(t)
		store2.UpsertMessage(&Message{MessageID: "real-only", ConversationID: "c1", TimestampMS: 1000})

		n, err := store2.DeleteTmpMessages("c1")
		if err != nil {
			t.Fatalf("delete: %v", err)
		}
		if n != 0 {
			t.Errorf("deleted count: got %d, want 0", n)
		}
	})

	t.Run("nonexistent conversation returns zero", func(t *testing.T) {
		store3 := newTestStore(t)
		n, err := store3.DeleteTmpMessages("no-such-conv")
		if err != nil {
			t.Fatalf("delete: %v", err)
		}
		if n != 0 {
			t.Errorf("deleted count: got %d, want 0", n)
		}
	})
}

func TestDeleteMessageByID_RemovesSearchIndexEntry(t *testing.T) {
	store := newTestStore(t)
	if !store.ftsEnabled {
		t.Skip("fts index not enabled in this sqlite build")
	}

	msg := &Message{
		MessageID:      "msg-delete-me",
		ConversationID: "c1",
		Body:           "Price is $100.00 (50% off!)",
		TimestampMS:    1000,
	}
	if err := store.UpsertMessage(msg); err != nil {
		t.Fatalf("upsert: %v", err)
	}

	got, err := store.SearchMessages("$100", "", 10)
	if err != nil {
		t.Fatalf("search before delete: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("expected 1 result before delete, got %d", len(got))
	}

	if err := store.DeleteMessageByID(msg.MessageID); err != nil {
		t.Fatalf("delete by id: %v", err)
	}

	got, err = store.SearchMessages("$100", "", 10)
	if err != nil {
		t.Fatalf("search after delete: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("expected 0 results after delete, got %d", len(got))
	}
}

func TestGetMessagesByConversationPaging(t *testing.T) {
	store := newTestStore(t)

	for i, ts := range []int64{100, 200, 300, 400, 500} {
		if err := store.UpsertMessage(&Message{
			MessageID:      fmt.Sprintf("m%d", i+1),
			ConversationID: "c1",
			Body:           fmt.Sprintf("msg %d", i+1),
			TimestampMS:    ts,
		}); err != nil {
			t.Fatalf("seed message %d: %v", i+1, err)
		}
	}

	before, err := store.GetMessagesByConversationBefore("c1", 400, "m4", 2)
	if err != nil {
		t.Fatalf("before query: %v", err)
	}
	if len(before) != 2 {
		t.Fatalf("before count: got %d, want 2", len(before))
	}
	if before[0].TimestampMS != 300 || before[1].TimestampMS != 200 {
		t.Fatalf("before ordering: got [%d %d], want [300 200]", before[0].TimestampMS, before[1].TimestampMS)
	}

	after, err := store.GetMessagesByConversationAfter("c1", 200, "m2", 2)
	if err != nil {
		t.Fatalf("after query: %v", err)
	}
	if len(after) != 2 {
		t.Fatalf("after count: got %d, want 2", len(after))
	}
	if after[0].TimestampMS != 300 || after[1].TimestampMS != 400 {
		t.Fatalf("after ordering: got [%d %d], want [300 400]", after[0].TimestampMS, after[1].TimestampMS)
	}
}

func TestGetMessagesByConversationPagingWithDuplicateTimestamps(t *testing.T) {
	store := newTestStore(t)

	for _, msg := range []*Message{
		{MessageID: "m1", ConversationID: "c1", Body: "msg 1", TimestampMS: 100},
		{MessageID: "m2", ConversationID: "c1", Body: "msg 2", TimestampMS: 200},
		{MessageID: "m3", ConversationID: "c1", Body: "msg 3", TimestampMS: 200},
		{MessageID: "m4", ConversationID: "c1", Body: "msg 4", TimestampMS: 300},
	} {
		if err := store.UpsertMessage(msg); err != nil {
			t.Fatalf("seed message %s: %v", msg.MessageID, err)
		}
	}

	before, err := store.GetMessagesByConversationBefore("c1", 200, "m3", 10)
	if err != nil {
		t.Fatalf("before query: %v", err)
	}
	if len(before) != 2 {
		t.Fatalf("before count: got %d, want 2", len(before))
	}
	if before[0].MessageID != "m2" || before[1].MessageID != "m1" {
		t.Fatalf("before boundary = [%s %s], want [m2 m1]", before[0].MessageID, before[1].MessageID)
	}

	after, err := store.GetMessagesByConversationAfter("c1", 200, "m2", 10)
	if err != nil {
		t.Fatalf("after query: %v", err)
	}
	if len(after) != 2 {
		t.Fatalf("after count: got %d, want 2", len(after))
	}
	if after[0].MessageID != "m3" || after[1].MessageID != "m4" {
		t.Fatalf("after boundary = [%s %s], want [m3 m4]", after[0].MessageID, after[1].MessageID)
	}
}

func TestRecordOutgoingMessageDeletesDraftAtomically(t *testing.T) {
	store := newTestStore(t)

	if err := store.UpsertConversation(&Conversation{
		ConversationID: "c1",
		Name:           "Alice",
		LastMessageTS:  100,
	}); err != nil {
		t.Fatalf("seed conversation: %v", err)
	}
	if err := store.UpsertDraft(&Draft{
		DraftID:        "d1",
		ConversationID: "c1",
		Body:           "Draft body",
		CreatedAt:      200,
	}); err != nil {
		t.Fatalf("seed draft: %v", err)
	}

	msg := &Message{
		MessageID:      "m-outgoing",
		ConversationID: "c1",
		Body:           "Sent body",
		IsFromMe:       true,
		TimestampMS:    999,
		Status:         "OUTGOING_SENDING",
	}
	if err := store.RecordOutgoingMessage(msg, "d1"); err != nil {
		t.Fatalf("record outgoing message: %v", err)
	}

	got, err := store.GetMessageByID("m-outgoing")
	if err != nil {
		t.Fatalf("get outgoing message: %v", err)
	}
	if got == nil || got.Body != "Sent body" {
		t.Fatalf("stored outgoing message = %#v, want body %q", got, "Sent body")
	}

	draft, err := store.GetDraft("d1")
	if err != nil {
		t.Fatalf("get draft: %v", err)
	}
	if draft != nil {
		t.Fatalf("draft still exists after outgoing record: %#v", draft)
	}

	conv, err := store.GetConversation("c1")
	if err != nil {
		t.Fatalf("get conversation: %v", err)
	}
	if conv.LastMessageTS != 999 {
		t.Fatalf("conversation timestamp = %d, want 999", conv.LastMessageTS)
	}
}

func TestSearchMessages_FTSFallbackStillFindsSpecialQueries(t *testing.T) {
	store := newTestStore(t)
	if !store.ftsEnabled {
		t.Skip("fts index not enabled in this sqlite build")
	}

	if err := store.UpsertMessage(&Message{
		MessageID:      "special-1",
		ConversationID: "c1",
		Body:           "Price is $100.00 (50% off!)",
		TimestampMS:    1000,
	}); err != nil {
		t.Fatalf("upsert special chars: %v", err)
	}
	if err := store.UpsertMessage(&Message{
		MessageID:      "special-2",
		ConversationID: "c1",
		Body:           "Great job! 🎉",
		TimestampMS:    1001,
	}); err != nil {
		t.Fatalf("upsert emoji: %v", err)
	}

	for _, q := range []string{"$100", "50%", "🎉"} {
		got, err := store.SearchMessages(q, "", 10)
		if err != nil {
			t.Fatalf("search %q: %v", q, err)
		}
		if len(got) != 1 {
			t.Fatalf("search %q returned %d results, want 1", q, len(got))
		}
	}
}

func TestGetMessages_OrderingIsDescending(t *testing.T) {
	store := newTestStore(t)

	for i := 0; i < 10; i++ {
		store.UpsertMessage(&Message{
			MessageID:   fmt.Sprintf("m%d", i),
			TimestampMS: int64(i * 1000),
		})
	}

	got, err := store.GetMessages("", 0, 0, 100)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	for i := 1; i < len(got); i++ {
		if got[i].TimestampMS > got[i-1].TimestampMS {
			t.Errorf("not DESC at index %d: %d > %d", i, got[i].TimestampMS, got[i-1].TimestampMS)
		}
	}
}

func TestUpsertMessage_EmptyBody(t *testing.T) {
	store := newTestStore(t)

	// Media-only messages can have empty bodies.
	msg := &Message{
		MessageID:   "media-only",
		MediaID:     "mid-1",
		MimeType:    "video/mp4",
		Body:        "",
		TimestampMS: 1000,
	}
	if err := store.UpsertMessage(msg); err != nil {
		t.Fatalf("upsert: %v", err)
	}

	got, err := store.GetMessageByID("media-only")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Body != "" {
		t.Errorf("body: got %q, want empty", got.Body)
	}
	if got.MediaID != "mid-1" {
		t.Errorf("MediaID: got %q, want mid-1", got.MediaID)
	}
}

func TestLatestReceivedTimestampIgnoresOutgoing(t *testing.T) {
	store := newTestStore(t)
	rows := []*Message{
		{MessageID: "sig-in-1", TimestampMS: 100, IsFromMe: false, SourcePlatform: "signal", ConversationID: "c1"},
		{MessageID: "sig-in-2", TimestampMS: 200, IsFromMe: false, SourcePlatform: "signal", ConversationID: "c1"},
		{MessageID: "sig-out-3", TimestampMS: 300, IsFromMe: true, SourcePlatform: "signal", ConversationID: "c1"},
	}
	for _, m := range rows {
		if err := store.UpsertMessage(m); err != nil {
			t.Fatalf("upsert %s: %v", m.MessageID, err)
		}
	}
	got, err := store.LatestReceivedTimestamp("signal")
	if err != nil {
		t.Fatalf("LatestReceivedTimestamp: %v", err)
	}
	if got != 200 {
		t.Fatalf("latest received ts = %d, want 200 (outgoing at 300 should be ignored)", got)
	}
	all, _ := store.LatestTimestamp("signal")
	if all != 300 {
		t.Fatalf("LatestTimestamp sanity = %d, want 300", all)
	}
}

func TestListLegacyWhatsAppMediaPlaceholdersIncludesStickers(t *testing.T) {
	store := newTestStore(t)
	rows := []*Message{
		{
			MessageID:      "whatsapp:sticker-placeholder",
			ConversationID: "whatsapp:group@g.us",
			Body:           "[Sticker]",
			TimestampMS:    3000,
			SourcePlatform: "whatsapp",
			SourceID:       "sticker-placeholder",
		},
		{
			MessageID:      "whatsapp:photo-placeholder",
			ConversationID: "whatsapp:group@g.us",
			Body:           "[Photo]",
			TimestampMS:    2000,
			SourcePlatform: "whatsapp",
			SourceID:       "photo-placeholder",
		},
		{
			MessageID:      "whatsapp:sticker-has-media",
			ConversationID: "whatsapp:group@g.us",
			Body:           "[Sticker]",
			TimestampMS:    1000,
			SourcePlatform: "whatsapp",
			SourceID:       "sticker-has-media",
			MediaID:        "wa:already-present",
		},
		{
			MessageID:      "sms:sticker-placeholder",
			ConversationID: "sms:thread-1",
			Body:           "[Sticker]",
			TimestampMS:    4000,
			SourcePlatform: "sms",
			SourceID:       "sms-sticker",
		},
	}
	for _, row := range rows {
		if err := store.UpsertMessage(row); err != nil {
			t.Fatalf("upsert %s: %v", row.MessageID, err)
		}
	}

	got, err := store.ListLegacyWhatsAppMediaPlaceholders(10)
	if err != nil {
		t.Fatalf("ListLegacyWhatsAppMediaPlaceholders: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d placeholders, want 2", len(got))
	}
	if got[0].MessageID != "whatsapp:sticker-placeholder" {
		t.Fatalf("first placeholder = %q, want whatsapp:sticker-placeholder", got[0].MessageID)
	}
	if got[1].MessageID != "whatsapp:photo-placeholder" {
		t.Fatalf("second placeholder = %q, want whatsapp:photo-placeholder", got[1].MessageID)
	}
}

func TestPlatformStats(t *testing.T) {
	store := newTestStore(t)

	msgs := []*Message{
		{MessageID: "s1", ConversationID: "c1", Body: "hi", TimestampMS: 5000, SourcePlatform: "sms", IsFromMe: false},
		{MessageID: "s2", ConversationID: "c1", Body: "yo", TimestampMS: 9000, SourcePlatform: "sms", IsFromMe: true}, // newest sms, but outgoing
		{MessageID: "w1", ConversationID: "c2", Body: "hey", TimestampMS: 3000, SourcePlatform: "whatsapp", IsFromMe: false},
		{MessageID: "u1", ConversationID: "c3", Body: "??", TimestampMS: 7000, SourcePlatform: "", IsFromMe: false}, // blank defaults to sms
	}
	for _, m := range msgs {
		if err := store.UpsertMessage(m); err != nil {
			t.Fatalf("insert %s: %v", m.MessageID, err)
		}
	}

	stats, err := store.PlatformStats()
	if err != nil {
		t.Fatalf("PlatformStats: %v", err)
	}
	if len(stats) != 2 {
		t.Fatalf("platform count: got %d, want 2 (%+v)", len(stats), stats)
	}

	// Ordered by latest activity DESC: sms(9000), whatsapp(3000).
	if stats[0].Platform != "sms" || stats[1].Platform != "whatsapp" {
		t.Fatalf("ordering: got %s, %s; want sms, whatsapp",
			stats[0].Platform, stats[1].Platform)
	}

	sms := stats[0]
	if sms.Count != 3 {
		t.Errorf("sms count: got %d, want 3", sms.Count)
	}
	if sms.LatestMS != 9000 {
		t.Errorf("sms latest: got %d, want 9000", sms.LatestMS)
	}
	// Newest sms message is outgoing, so latest *received* must use the next
	// inbound SMS-row timestamp. This is the gap-masking case the status command
	// exists to surface.
	if sms.LatestRecvMS != 7000 {
		t.Errorf("sms latest received: got %d, want 7000", sms.LatestRecvMS)
	}
}

func TestPlatformStats_Empty(t *testing.T) {
	store := newTestStore(t)
	stats, err := store.PlatformStats()
	if err != nil {
		t.Fatalf("PlatformStats on empty store: %v", err)
	}
	if len(stats) != 0 {
		t.Fatalf("empty store: got %d platforms, want 0", len(stats))
	}
}

// Silence detection reads these on daemons whose readers use the legacy store:
// the newest incoming timestamp, and incoming timestamps inside a window. The
// app's own outgoing rows, including failed sends, never count.
func TestIncomingMessageActivityTimestamps(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	msgs := []*Message{
		{MessageID: "s1", ConversationID: "c1", Body: "a", TimestampMS: 1000, SourcePlatform: "sms"},
		{MessageID: "s2", ConversationID: "c1", Body: "b", TimestampMS: 3000, SourcePlatform: "sms"},
		{MessageID: "r1", ConversationID: "c2", Body: "c", TimestampMS: 2000, SourcePlatform: "rcs"},
		{MessageID: "w1", ConversationID: "c3", Body: "d", TimestampMS: 2500, SourcePlatform: "whatsapp"},
		// A send Google rejected: stamped now by the app, not delivered.
		{MessageID: "out1", ConversationID: "c1", Body: "e", TimestampMS: 9000, SourcePlatform: "sms", IsFromMe: true, Status: "OUTGOING_FAILED:FAILURE_2"},
	}
	for _, m := range msgs {
		if err := store.UpsertMessage(m); err != nil {
			t.Fatalf("insert %s: %v", m.MessageID, err)
		}
	}

	latest, err := store.LatestIncomingMessageTimestamp(ctx, []string{"sms", "rcs"}, 1<<62)
	if err != nil {
		t.Fatalf("LatestIncomingMessageTimestamp: %v", err)
	}
	if latest != 3000 {
		t.Fatalf("LatestIncomingMessageTimestamp(sms, rcs) = %d, want 3000 (the failed send at 9000 is not delivery)", latest)
	}
	// A row stamped past the bound (a skewed sender clock) is ignored.
	if latest, err := store.LatestIncomingMessageTimestamp(ctx, []string{"sms", "rcs"}, 2500); err != nil || latest != 2000 {
		t.Fatalf("LatestIncomingMessageTimestamp(sms, rcs, <=2500) = %d, %v; want 2000", latest, err)
	}
	if latest, err := store.LatestIncomingMessageTimestamp(ctx, []string{"signal"}, 1<<62); err != nil || latest != 0 {
		t.Fatalf("LatestIncomingMessageTimestamp(signal) = %d, %v; want 0, nil", latest, err)
	}

	got, err := store.IncomingMessageTimestampsBetween(ctx, []string{"sms", "rcs"}, 1000, 9000)
	if err != nil {
		t.Fatalf("IncomingMessageTimestampsBetween: %v", err)
	}
	if want := []int64{1000, 2000, 3000}; !reflect.DeepEqual(got, want) {
		t.Fatalf("IncomingMessageTimestampsBetween = %v, want %v (inclusive, ascending, incoming only)", got, want)
	}
	if got, err := store.IncomingMessageTimestampsBetween(ctx, nil, 0, 10000); err != nil || len(got) != 0 {
		t.Fatalf("IncomingMessageTimestampsBetween(no platforms) = %v, %v; want empty", got, err)
	}
	if got, err := store.IncomingMessageTimestampsBetween(ctx, []string{"sms"}, 5000, 1000); err != nil || len(got) != 0 {
		t.Fatalf("IncomingMessageTimestampsBetween(inverted) = %v, %v; want empty", got, err)
	}
}

func TestLatestConversationPreviews(t *testing.T) {
	store := newTestStore(t)

	msgs := []*Message{
		{
			MessageID:      "c1-old",
			ConversationID: "c1",
			Body:           "Older received message",
			TimestampMS:    1000,
		},
		{
			MessageID:      "c1-new",
			ConversationID: "c1",
			Body:           "Latest\nsent   message",
			TimestampMS:    2000,
			IsFromMe:       true,
		},
		{
			MessageID:      "c2-photo",
			ConversationID: "c2",
			TimestampMS:    3000,
			MediaID:        "media-photo",
			MimeType:       "image/jpeg",
		},
		{
			MessageID:      "c3-audio",
			ConversationID: "c3",
			TimestampMS:    4000,
			MediaID:        "media-audio",
			MimeType:       "audio/ogg",
			IsFromMe:       true,
		},
		{
			MessageID:      "c4-long",
			ConversationID: "c4",
			Body:           strings.Repeat("🙂", 160),
			TimestampMS:    5000,
		},
	}
	for _, msg := range msgs {
		if err := store.UpsertMessage(msg); err != nil {
			t.Fatalf("upsert %s: %v", msg.MessageID, err)
		}
	}

	previews, err := store.LatestConversationPreviews([]string{"c1", "c2", "c3", "c4", "c1", "", "missing"})
	if err != nil {
		t.Fatalf("LatestConversationPreviews: %v", err)
	}

	if got, want := previews["c1"], "You: Latest sent message"; got != want {
		t.Fatalf("c1 preview = %q, want %q", got, want)
	}
	if got, want := previews["c2"], "Photo"; got != want {
		t.Fatalf("c2 preview = %q, want %q", got, want)
	}
	if got, want := previews["c3"], "You: Audio"; got != want {
		t.Fatalf("c3 preview = %q, want %q", got, want)
	}
	if got := previews["c4"]; len([]rune(got)) != 120 || !strings.HasSuffix(got, "…") {
		t.Fatalf("c4 preview = %q, want 120 runes ending in ellipsis", got)
	}
	if _, ok := previews["missing"]; ok {
		t.Fatalf("missing conversation should not have a preview: %#v", previews)
	}
}

func TestSearchMessagesFiltered_DateWindow(t *testing.T) {
	store := newTestStore(t)
	day := int64(24 * 60 * 60 * 1000)
	base := int64(1_700_000_000_000) // fixed reference instant

	for i := 0; i < 5; i++ { // one "flight" message per day, days 0..4
		m := &Message{
			MessageID:      fmt.Sprintf("m%d", i),
			ConversationID: "c1",
			SenderName:     "Travel",
			Body:           fmt.Sprintf("your flight booking %d", i),
			TimestampMS:    base + int64(i)*day,
			SourcePlatform: "sms",
		}
		if err := store.UpsertMessage(m); err != nil {
			t.Fatalf("insert m%d: %v", i, err)
		}
	}

	// Window covering days 1..3 inclusive.
	got, err := store.SearchMessagesFiltered("flight", SearchFilter{
		SinceMS: base + 1*day, UntilMS: base + 3*day, Limit: 100,
	})
	if err != nil {
		t.Fatalf("windowed search: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("windowed search: got %d, want 3", len(got))
	}
	for _, m := range got {
		if m.TimestampMS < base+1*day || m.TimestampMS > base+3*day {
			t.Errorf("message %s ts %d outside window", m.MessageID, m.TimestampMS)
		}
	}

	// Swapped bounds (until < since) are normalized, not treated as empty.
	swapped, err := store.SearchMessagesFiltered("flight", SearchFilter{
		SinceMS: base + 3*day, UntilMS: base + 1*day, Limit: 100,
	})
	if err != nil {
		t.Fatalf("swapped search: %v", err)
	}
	if len(swapped) != 3 {
		t.Errorf("swapped bounds: got %d, want 3", len(swapped))
	}

	// No bounds → all five; legacy wrapper agrees.
	all, err := store.SearchMessagesFiltered("flight", SearchFilter{Limit: 100})
	if err != nil {
		t.Fatalf("unbounded search: %v", err)
	}
	if len(all) != 5 {
		t.Errorf("unbounded: got %d, want 5", len(all))
	}
	legacy, err := store.SearchMessages("flight", "", 100)
	if err != nil {
		t.Fatalf("legacy search: %v", err)
	}
	if len(legacy) != 5 {
		t.Errorf("legacy wrapper: got %d, want 5", len(legacy))
	}
}

func TestSearchMessagesFilteredConversationID(t *testing.T) {
	store := newTestStore(t)

	for _, convID := range []string{"c1", "c2"} {
		if err := store.UpsertConversation(&Conversation{ConversationID: convID, Name: convID, LastMessageTS: 100}); err != nil {
			t.Fatalf("seed conversation %s: %v", convID, err)
		}
	}
	for _, msg := range []*Message{
		{MessageID: "m1", ConversationID: "c1", Body: "thread needle", TimestampMS: 100},
		{MessageID: "m2", ConversationID: "c2", Body: "thread needle", TimestampMS: 200},
	} {
		if err := store.UpsertMessage(msg); err != nil {
			t.Fatalf("seed message %s: %v", msg.MessageID, err)
		}
	}

	got, err := store.SearchMessagesFiltered("needle", SearchFilter{ConversationID: "c1", Limit: 10})
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("got %d messages, want 1", len(got))
	}
	if got[0].ConversationID != "c1" || got[0].MessageID != "m1" {
		t.Fatalf("got message %s in %s, want m1 in c1", got[0].MessageID, got[0].ConversationID)
	}
}

func TestGetMessagesAroundMessage(t *testing.T) {
	store := newTestStore(t)

	if err := store.UpsertConversation(&Conversation{ConversationID: "c1", Name: "Alice", LastMessageTS: 500}); err != nil {
		t.Fatalf("seed conversation: %v", err)
	}
	for i := 1; i <= 5; i++ {
		if err := store.UpsertMessage(&Message{
			MessageID:      fmt.Sprintf("m%d", i),
			ConversationID: "c1",
			Body:           fmt.Sprintf("message %d", i),
			TimestampMS:    int64(i * 100),
		}); err != nil {
			t.Fatalf("seed message %d: %v", i, err)
		}
	}

	got, err := store.GetMessagesAroundMessage("c1", "m3", 2, 1)
	if err != nil {
		t.Fatalf("around: %v", err)
	}
	wantIDs := []string{"m1", "m2", "m3", "m4"}
	if len(got) != len(wantIDs) {
		t.Fatalf("got %d messages, want %d", len(got), len(wantIDs))
	}
	for i, want := range wantIDs {
		if got[i].MessageID != want {
			t.Fatalf("result %d = %s, want %s", i, got[i].MessageID, want)
		}
	}

	if _, err := store.GetMessagesAroundMessage("other", "m3", 1, 1); !errors.Is(err, ErrMessageNotFound) {
		t.Fatalf("wrong conversation err = %v, want ErrMessageNotFound", err)
	}
}

func TestOutgoingSignalReceiptHelpers(t *testing.T) {
	store := newTestStore(t)

	for _, msg := range []*Message{
		{
			MessageID:      "signal:1700000000100",
			ConversationID: "signal:+15551234567",
			SenderNumber:   "+15550000000",
			Body:           "outgoing 1:1",
			TimestampMS:    1700000000100,
			Status:         "sent",
			IsFromMe:       true,
			SourcePlatform: "signal",
			SourceID:       "1700000000100",
		},
		{
			MessageID:      "signal:local:abc",
			ConversationID: "signal-group:grp1",
			SenderNumber:   "+15550000000",
			Body:           "outgoing group",
			TimestampMS:    1700000000150,
			Status:         "sent",
			IsFromMe:       true,
			SourcePlatform: "signal",
			SourceID:       "1700000000150",
		},
		{
			MessageID:      "signal:local:unreconciled-wallclock",
			ConversationID: "signal-group:grp1",
			SenderNumber:   "+15550000000",
			Body:           "unreconciled wallclock local row",
			TimestampMS:    1700000000100,
			Status:         "sent",
			IsFromMe:       true,
			SourcePlatform: "signal",
			SourceID:       "local:unreconciled-wallclock",
		},
		{
			MessageID:      "signal:local:empty-source",
			ConversationID: "signal-group:grp1",
			SenderNumber:   "+15550000000",
			Body:           "unreconciled empty source_id local row",
			TimestampMS:    1700000000100,
			Status:         "sent",
			IsFromMe:       true,
			SourcePlatform: "signal",
			SourceID:       "",
		},
		{
			MessageID:      "signal:incoming1",
			ConversationID: "signal-group:grp1",
			SenderNumber:   "+15559998888",
			Body:           "incoming group",
			TimestampMS:    1700000000100,
			Status:         "received",
			IsFromMe:       false,
			SourcePlatform: "signal",
			SourceID:       "incoming1",
		},
		{
			MessageID:      "whatsapp:w1",
			ConversationID: "whatsapp:15551234567@s.whatsapp.net",
			SenderNumber:   "+15550000000",
			Body:           "whatsapp outgoing",
			TimestampMS:    1700000000100,
			Status:         "sent",
			IsFromMe:       true,
			SourcePlatform: "whatsapp",
			SourceID:       "w1",
		},
	} {
		if err := store.UpsertMessage(msg); err != nil {
			t.Fatalf("seed message %s: %v", msg.MessageID, err)
		}
	}

	// Unreconciled signal:local: rows with wall-clock TimestampMS must NOT match Branch 1,
	// while signal:1700000000100 and reconciled signal:local:abc (at 1700000000150) match cleanly.
	got, err := store.GetOutgoingMessagesByPlatformAtTimestamp("signal", 1700000000100)
	if err != nil {
		t.Fatalf("GetOutgoingMessagesByPlatformAtTimestamp(100): %v", err)
	}
	if len(got) != 1 || got[0].MessageID != "signal:1700000000100" {
		t.Fatalf("got(100) = %+v, want [signal:1700000000100] (unreconciled signal:local: excluded)", got)
	}
	gotReconciled, err := store.GetOutgoingMessagesByPlatformAtTimestamp("signal", 1700000000150)
	if err != nil {
		t.Fatalf("GetOutgoingMessagesByPlatformAtTimestamp(150): %v", err)
	}
	if len(gotReconciled) != 1 || gotReconciled[0].MessageID != "signal:local:abc" {
		t.Fatalf("got(150) = %+v, want [signal:local:abc]", gotReconciled)
	}

	if upgraded, err := store.UpgradeSignalMessageStatus("signal:1700000000100", "read"); err != nil || !upgraded {
		t.Fatalf("UpgradeSignalMessageStatus(read) = (%v, %v), want (true, nil)", upgraded, err)
	}
	if upgraded, err := store.UpgradeSignalMessageStatus("signal:1700000000100", "delivered"); err != nil || upgraded {
		t.Fatalf("UpgradeSignalMessageStatus(delivered after read) = (%v, %v), want (false, nil)", upgraded, err)
	}
	updated, err := store.GetMessageByID("signal:1700000000100")
	if err != nil {
		t.Fatalf("GetMessageByID(): %v", err)
	}
	if updated == nil || updated.Status != "read" || updated.Body != "outgoing 1:1" {
		t.Fatalf("updated = %+v, want status=read and preserved body", updated)
	}

	// Rank-1 sent must not be downgraded back to rank-0 sending via UpsertMessage.
	if err := store.UpsertMessage(&Message{
		MessageID:      "signal:local:abc",
		ConversationID: "signal-group:grp1",
		Status:         OutgoingSendStatusSending,
		IsFromMe:       true,
		SourcePlatform: "signal",
	}); err != nil {
		t.Fatalf("UpsertMessage(sent->sending): %v", err)
	}
	if afterSending, _ := store.GetMessageByID("signal:local:abc"); afterSending == nil || afterSending.Status != "sent" {
		t.Fatalf("sent overwritten by sending: %+v", afterSending)
	}

	senders, err := store.GetDistinctIncomingSenders("signal-group:grp1", 10)
	if err != nil {
		t.Fatalf("GetDistinctIncomingSenders(): %v", err)
	}
	if len(senders) != 1 || senders[0] != "+15559998888" {
		t.Fatalf("senders = %v, want [+15559998888]", senders)
	}

	// UpsertMessage must not downgrade an outgoing Signal message from read/delivered back to sent, sending, or failed.
	for _, downgrade := range []string{"sent", OutgoingSendStatusSending, "failed", "OUTGOING_FAILED:boom"} {
		if err := store.UpsertMessage(&Message{
			MessageID:      "signal:1700000000100",
			ConversationID: "signal:+15551234567",
			SenderNumber:   "+15550000000",
			Body:           "outgoing 1:1",
			TimestampMS:    1700000000100,
			Status:         downgrade,
			IsFromMe:       true,
			SourcePlatform: "signal",
			SourceID:       "1700000000100",
		}); err != nil {
			t.Fatalf("UpsertMessage(%s) downgrade guard: %v", downgrade, err)
		}
		afterSync, _ := store.GetMessageByID("signal:1700000000100")
		if afterSync == nil || afterSync.Status != "read" {
			t.Fatalf("afterSync(%s) status = %+v, want read preserved", downgrade, afterSync)
		}
	}

	// v2wire.Projector-style row where TimestampMS is UpdatedAtMS (after remote ID) still matches canonical ts.
	if err := store.UpsertMessage(&Message{
		MessageID:      "signal:1700000009000",
		ConversationID: "signal:+15551234567",
		SenderNumber:   "+15550000000",
		Body:           "v2 projected",
		TimestampMS:    1700000009450,
		Status:         "delivered",
		IsFromMe:       true,
		SourcePlatform: "signal",
		SourceID:       "1700000009000",
	}); err != nil {
		t.Fatalf("seed v2 projected message: %v", err)
	}
	projectedMatches, err := store.GetOutgoingMessagesByPlatformAtTimestamp("signal", 1700000009000)
	if err != nil {
		t.Fatalf("GetOutgoingMessagesByPlatformAtTimestamp(projected): %v", err)
	}
	if len(projectedMatches) != 1 || projectedMatches[0].MessageID != "signal:1700000009000" {
		t.Fatalf("projectedMatches = %+v, want [signal:1700000009000]", projectedMatches)
	}
	if err := store.UpsertMessage(&Message{
		MessageID:      "signal:1700000009000",
		ConversationID: "signal:+15551234567",
		Status:         "sending",
		IsFromMe:       true,
		SourcePlatform: "signal",
	}); err != nil {
		t.Fatalf("UpsertMessage(delivered->sending): %v", err)
	}
	afterSending, _ := store.GetMessageByID("signal:1700000009000")
	if afterSending == nil || afterSending.Status != "delivered" {
		t.Fatalf("delivered overwritten by sending: %+v", afterSending)
	}

	// Whitespace/case variants, OUTGOING_COMPLETE, and non-enumerated rank-0 statuses stay aligned between Go and SQL.
	if rank := SignalStatusRank("  READ  "); rank != 3 {
		t.Fatalf("SignalStatusRank(\"  READ  \") = %d, want 3", rank)
	}
	if rank := SignalStatusRank("VIEWED"); rank != 3 {
		t.Fatalf("SignalStatusRank(\"VIEWED\") = %d, want 3", rank)
	}
	if rank := SignalStatusRank("OUTGOING_COMPLETE"); rank != 1 {
		t.Fatalf("SignalStatusRank(\"OUTGOING_COMPLETE\") = %d, want 1", rank)
	}
	if rank := SignalStatusRank("YET_TO_SEND"); rank != 0 {
		t.Fatalf("SignalStatusRank(\"YET_TO_SEND\") = %d, want 0", rank)
	}
	if !ShouldUpgradeSignalStatus("YET_TO_SEND", "delivered") {
		t.Fatalf("ShouldUpgradeSignalStatus(YET_TO_SEND, delivered) = false, want true")
	}
	if ShouldUpgradeSignalStatus("  VIEWED ", "delivered") {
		t.Fatalf("ShouldUpgradeSignalStatus(VIEWED, delivered) = true, want false")
	}

	for _, tc := range []struct {
		id     string
		status string
		next   string
	}{
		{id: "signal:yet-to-send", status: "YET_TO_SEND", next: "delivered"},
		{id: "signal:outgoing-complete", status: "OUTGOING_COMPLETE", next: "  delivered  "},
		{id: "signal:upper-delivered", status: "  DELIVERED  ", next: "READ"},
	} {
		if err := store.UpsertMessage(&Message{
			MessageID:      tc.id,
			ConversationID: "signal:+15551234567",
			SenderNumber:   "+15550000000",
			Body:           tc.id,
			TimestampMS:    1700000010000,
			Status:         tc.status,
			IsFromMe:       true,
			SourcePlatform: "signal",
			SourceID:       strings.TrimPrefix(tc.id, "signal:"),
		}); err != nil {
			t.Fatalf("seed %s: %v", tc.id, err)
		}
		if upgraded, err := store.UpgradeSignalMessageStatus(tc.id, tc.next); err != nil || !upgraded {
			t.Fatalf("UpgradeSignalMessageStatus(%s -> %q) = (%v, %v), want (true, nil)", tc.id, tc.next, upgraded, err)
		}
		gotMsg, _ := store.GetMessageByID(tc.id)
		want := strings.ToLower(strings.TrimSpace(tc.next))
		if gotMsg == nil || gotMsg.Status != want {
			t.Fatalf("%s status = %+v, want %q", tc.id, gotMsg, want)
		}
	}

	// Uppercase/whitespace stored statuses like "  READ  " must not be downgraded to delivered or rank-0 "QUEUED"/"YET_TO_SEND".
	if err := store.UpsertMessage(&Message{
		MessageID:      "signal:stored-read-ws",
		ConversationID: "signal:+15551234567",
		SenderNumber:   "+15550000000",
		Body:           "ws read",
		TimestampMS:    1700000011000,
		Status:         "  READ  ",
		IsFromMe:       true,
		SourcePlatform: "signal",
		SourceID:       "stored-read-ws",
	}); err != nil {
		t.Fatalf("seed signal:stored-read-ws: %v", err)
	}
	if upgraded, err := store.UpgradeSignalMessageStatus("signal:stored-read-ws", "delivered"); err != nil || upgraded {
		t.Fatalf("UpgradeSignalMessageStatus(stored-read-ws -> delivered) = (%v, %v), want (false, nil)", upgraded, err)
	}
	if err := store.UpsertMessage(&Message{
		MessageID:      "signal:stored-read-ws",
		ConversationID: "signal:+15551234567",
		Status:         "QUEUED",
		IsFromMe:       true,
		SourcePlatform: "signal",
	}); err != nil {
		t.Fatalf("UpsertMessage(stored-read-ws -> QUEUED): %v", err)
	}
	if gotWS, _ := store.GetMessageByID("signal:stored-read-ws"); gotWS == nil || gotWS.Status != "  READ  " {
		t.Fatalf("stored-read-ws overwritten by QUEUED: %+v", gotWS)
	}
	if err := store.UpsertMessage(&Message{
		MessageID:      "signal:1700000009000",
		ConversationID: "signal:+15551234567",
		Status:         "YET_TO_SEND",
		IsFromMe:       true,
		SourcePlatform: "signal",
	}); err != nil {
		t.Fatalf("UpsertMessage(delivered -> YET_TO_SEND): %v", err)
	}
	if afterYet, _ := store.GetMessageByID("signal:1700000009000"); afterYet == nil || afterYet.Status != "delivered" {
		t.Fatalf("delivered overwritten by YET_TO_SEND: %+v", afterYet)
	}

	// Direct MarkOutgoingSignalReadBefore coverage: non-positive no-op, queued->read, cutoff boundary, group/whatsapp exclusions.
	if n, err := store.MarkOutgoingSignalReadBefore("signal:+15557654321", 0); err != nil || n != 0 {
		t.Fatalf("MarkOutgoingSignalReadBefore(0) = (%d, %v), want (0, nil)", n, err)
	}
	for _, msg := range []*Message{
		{
			MessageID:      "signal:before-queued",
			ConversationID: "signal:+15557654321",
			SenderNumber:   "+15550000000",
			Body:           "queued before",
			TimestampMS:    1700000020000,
			Status:         "QUEUED",
			IsFromMe:       true,
			SourcePlatform: "signal",
			SourceID:       "before-queued",
		},
		{
			MessageID:      "signal:before-complete",
			ConversationID: "signal:+15557654321",
			SenderNumber:   "+15550000000",
			Body:           "before cutoff complete",
			TimestampMS:    1700000020500,
			Status:         "OUTGOING_COMPLETE",
			IsFromMe:       true,
			SourcePlatform: "signal",
			SourceID:       "before-complete",
		},
		{
			MessageID:      "signal:at-cutoff",
			ConversationID: "signal:+15557654321",
			SenderNumber:   "+15550000000",
			Body:           "exact cutoff",
			TimestampMS:    1700000025000,
			Status:         "sent",
			IsFromMe:       true,
			SourcePlatform: "signal",
			SourceID:       "at-cutoff",
		},
		{
			MessageID:      "signal:after-cutoff",
			ConversationID: "signal:+15557654321",
			SenderNumber:   "+15550000000",
			Body:           "after cutoff",
			TimestampMS:    1700000025001,
			Status:         "sent",
			IsFromMe:       true,
			SourcePlatform: "signal",
			SourceID:       "after-cutoff",
		},
		{
			MessageID:      "signal:already-viewed",
			ConversationID: "signal:+15557654321",
			SenderNumber:   "+15550000000",
			Body:           "already viewed",
			TimestampMS:    1700000021000,
			Status:         "VIEWED",
			IsFromMe:       true,
			SourcePlatform: "signal",
			SourceID:       "already-viewed",
		},
		{
			MessageID:      "signal:grp-before",
			ConversationID: "signal-group:mark-test",
			SenderNumber:   "+15550000000",
			Body:           "group before",
			TimestampMS:    1700000020000,
			Status:         "sent",
			IsFromMe:       true,
			SourcePlatform: "signal",
			SourceID:       "grp-before",
		},
	} {
		if err := store.UpsertMessage(msg); err != nil {
			t.Fatalf("seed %s: %v", msg.MessageID, err)
		}
	}
	marked, err := store.MarkOutgoingSignalReadBefore("signal:+15557654321", 1700000025000)
	if err != nil || marked != 2 {
		t.Fatalf("MarkOutgoingSignalReadBefore = (%d, %v), want (2, nil)", marked, err)
	}
	if m, _ := store.GetMessageByID("signal:before-queued"); m == nil || m.Status != "QUEUED" {
		t.Fatalf("signal:before-queued = %+v, want QUEUED unchanged", m)
	}
	if m, _ := store.GetMessageByID("signal:before-complete"); m == nil || m.Status != "read" {
		t.Fatalf("signal:before-complete = %+v, want read", m)
	}
	if m, _ := store.GetMessageByID("signal:at-cutoff"); m == nil || m.Status != "read" {
		t.Fatalf("signal:at-cutoff = %+v, want read", m)
	}
	if m, _ := store.GetMessageByID("signal:already-viewed"); m == nil || m.Status != "VIEWED" {
		t.Fatalf("signal:already-viewed = %+v, want VIEWED unchanged", m)
	}
	if m, _ := store.GetMessageByID("signal:after-cutoff"); m == nil || m.Status != "sent" {
		t.Fatalf("signal:after-cutoff = %+v, want sent unchanged", m)
	}
	if n, err := store.MarkOutgoingSignalReadBefore("signal-group:mark-test", 1700000025000); err != nil || n != 0 {
		t.Fatalf("MarkOutgoingSignalReadBefore(group) = (%d, %v), want (0, nil)", n, err)
	}
	if m, _ := store.GetMessageByID("signal:grp-before"); m == nil || m.Status != "sent" {
		t.Fatalf("signal:grp-before = %+v, want sent unchanged", m)
	}

	t.Run("v2wire TimestampMS collisions and GetMessageByPlatformSourceID", func(t *testing.T) {
		s := newTestStore(t)
		for _, msg := range []*Message{
			{
				MessageID:      "signal:1700000001000",
				ConversationID: "signal:+15551110001",
				SenderNumber:   "+15550000000",
				Body:           "v2wire canonical",
				TimestampMS:    1700000009450,
				Status:         "sent",
				IsFromMe:       true,
				SourcePlatform: "signal",
				SourceID:       "1700000001000",
			},
			{
				MessageID:      "signal:local:reconciled-1",
				ConversationID: "signal:+15551110001",
				SenderNumber:   "+15550000000",
				Body:           "reconciled local",
				TimestampMS:    1700000008450,
				Status:         "sent",
				IsFromMe:       true,
				SourcePlatform: "signal",
				SourceID:       "1700000002000",
			},
			{
				MessageID:      "signal:received:ignored",
				ConversationID: "signal:+15551110001",
				SenderNumber:   "+15550000000",
				Body:           "received prefix",
				TimestampMS:    1700000007450,
				Status:         "sent",
				IsFromMe:       true,
				SourcePlatform: "signal",
				SourceID:       "received:ignored",
			},
		} {
			if err := s.UpsertMessage(msg); err != nil {
				t.Fatalf("seed %s: %v", msg.MessageID, err)
			}
		}

		for _, wrongTS := range []int64{1700000009450, 1700000008450, 1700000007450} {
			got, err := s.GetOutgoingMessagesByPlatformAtTimestamp("signal", wrongTS)
			if err != nil {
				t.Fatalf("GetOutgoingMessagesByPlatformAtTimestamp(%d): %v", wrongTS, err)
			}
			if len(got) != 0 {
				t.Fatalf("GetOutgoingMessagesByPlatformAtTimestamp(%d) = %+v, want 0 rows", wrongTS, got)
			}
		}

		if got, err := s.GetOutgoingMessagesByPlatformAtTimestamp("signal", 1700000001000); err != nil || len(got) != 1 || got[0].MessageID != "signal:1700000001000" {
			t.Fatalf("wire ts 1700000001000 = (%+v, %v), want signal:1700000001000", got, err)
		}
		if got, err := s.GetOutgoingMessagesByPlatformAtTimestamp("signal", 1700000002000); err != nil || len(got) != 1 || got[0].MessageID != "signal:local:reconciled-1" {
			t.Fatalf("reconciled ts 1700000002000 = (%+v, %v), want signal:local:reconciled-1", got, err)
		}
		if m, err := s.GetMessageByPlatformSourceID("signal", "1700000002000"); err != nil || m == nil || m.MessageID != "signal:local:reconciled-1" {
			t.Fatalf("GetMessageByPlatformSourceID(found) = (%+v, %v), want signal:local:reconciled-1", m, err)
		}
		if m, err := s.GetMessageByPlatformSourceID("signal", "missing"); err != nil || m != nil {
			t.Fatalf("GetMessageByPlatformSourceID(missing) = (%+v, %v), want (nil, nil)", m, err)
		}
	})

	t.Run("status normalization wildcard safety and MarkOutgoingSignalReadBefore guards", func(t *testing.T) {
		s := newTestStore(t)
		for _, tc := range []struct {
			id     string
			status string
		}{
			{"signal:tab-delivered", "\tDELIVERED\t"},
			{"signal:vtab-delivered", "\vDELIVERED\f"},
			{"signal:nl-failed", "\nOUTGOING_FAILED\t"},
			{"signal:x-wildcard", "OUTGOINGXFAILED"},
		} {
			if err := s.UpsertMessage(&Message{
				MessageID:      tc.id,
				ConversationID: "signal:+15551110002",
				SenderNumber:   "+15550000000",
				Body:           tc.id,
				TimestampMS:    1700000030000,
				Status:         tc.status,
				IsFromMe:       true,
				SourcePlatform: "signal",
				SourceID:       tc.id,
			}); err != nil {
				t.Fatalf("seed %s: %v", tc.id, err)
			}
		}

		if changed, err := s.UpgradeSignalMessageStatus("signal:tab-delivered", "sent"); err != nil || changed {
			t.Fatalf("Upgrade(tab-delivered -> sent) = (%v, %v), want (false, nil)", changed, err)
		}
		if changed, err := s.UpgradeSignalMessageStatus("signal:vtab-delivered", "sent"); err != nil || changed {
			t.Fatalf("Upgrade(vtab-delivered -> sent) = (%v, %v), want (false, nil)", changed, err)
		}
		if m, _ := s.GetMessageByID("signal:tab-delivered"); m == nil || m.Status != "\tDELIVERED\t" {
			t.Fatalf("tab-delivered after sent attempt = %+v", m)
		}
		if changed, err := s.UpgradeSignalMessageStatus("signal:tab-delivered", "read"); err != nil || !changed {
			t.Fatalf("Upgrade(tab-delivered -> read) = (%v, %v), want (true, nil)", changed, err)
		}
		if changed, err := s.UpgradeSignalMessageStatus("signal:nl-failed", "sent"); err != nil || changed {
			t.Fatalf("Upgrade(nl-failed -> sent) = (%v, %v), want (false, nil)", changed, err)
		}
		if changed, err := s.UpgradeSignalMessageStatus("signal:x-wildcard", "sent"); err != nil || !changed {
			t.Fatalf("Upgrade(OUTGOINGXFAILED -> sent) = (%v, %v), want (true, nil)", changed, err)
		}

		for _, msg := range []*Message{
			{MessageID: "signal:mr-failed", ConversationID: "signal:+15551110003", Status: "FAILED", TimestampMS: 1700000040000, IsFromMe: true, SourcePlatform: "signal", SourceID: "mr-failed"},
			{MessageID: "signal:mr-outgoing-failed", ConversationID: "signal:+15551110003", Status: "OUTGOING_FAILED:timeout", TimestampMS: 1700000041000, IsFromMe: true, SourcePlatform: "signal", SourceID: "mr-outgoing-failed"},
			{MessageID: "signal:mr-canceled", ConversationID: "signal:+15551110003", Status: "CANCELED", TimestampMS: 1700000042000, IsFromMe: true, SourcePlatform: "signal", SourceID: "mr-canceled"},
			{MessageID: "signal:mr-empty", ConversationID: "signal:+15551110003", Status: "", TimestampMS: 1700000043000, IsFromMe: true, SourcePlatform: "signal", SourceID: "mr-empty"},
			{MessageID: "signal:mr-queued", ConversationID: "signal:+15551110003", Status: "QUEUED", TimestampMS: 1700000044000, IsFromMe: true, SourcePlatform: "signal", SourceID: "mr-queued"},
			{MessageID: "signal:1700000045000", ConversationID: "signal:+15551110003", Status: "sent", TimestampMS: 1700000099000, IsFromMe: true, SourcePlatform: "signal", SourceID: "1700000045000"},
			{MessageID: "signal:1700000060000", ConversationID: "signal:+15551110003", Status: "delivered", TimestampMS: 1700000046000, IsFromMe: true, SourcePlatform: "signal", SourceID: "1700000060000"},
		} {
			if err := s.UpsertMessage(msg); err != nil {
				t.Fatalf("seed %s: %v", msg.MessageID, err)
			}
		}

		n, err := s.MarkOutgoingSignalReadBefore("signal:+15551110003", 1700000050000)
		if err != nil || n != 1 {
			t.Fatalf("MarkOutgoingSignalReadBefore = (%d, %v), want (1, nil)", n, err)
		}
		for _, want := range []struct {
			id     string
			status string
		}{
			{"signal:mr-failed", "FAILED"},
			{"signal:mr-outgoing-failed", "OUTGOING_FAILED:timeout"},
			{"signal:mr-canceled", "CANCELED"},
			{"signal:mr-empty", ""},
			{"signal:mr-queued", "QUEUED"},
			{"signal:1700000045000", "read"},
			{"signal:1700000060000", "delivered"},
		} {
			if m, _ := s.GetMessageByID(want.id); m == nil || m.Status != want.status {
				t.Fatalf("%s = %+v, want status=%q", want.id, m, want.status)
			}
		}
	})

	t.Run("SetSignalOutgoingObserver fires post-commit", func(t *testing.T) {
		s := newTestStore(t)
		var observed []string
		s.SetSignalOutgoingObserver(func(m *Message) {
			persisted, err := s.GetMessageByID(m.MessageID)
			if err != nil || persisted == nil {
				t.Errorf("observer expected post-commit visibility for %s, got (%+v, %v)", m.MessageID, persisted, err)
			}
			observed = append(observed, m.MessageID)
		})

		if err := s.UpsertMessage(&Message{
			MessageID:      "signal:obs-upsert",
			ConversationID: "signal:+15551110004",
			SenderNumber:   "+15550000000",
			Body:           "upsert outgoing",
			TimestampMS:    1700000070000,
			Status:         "sent",
			IsFromMe:       true,
			SourcePlatform: "signal",
			SourceID:       "obs-upsert",
		}); err != nil {
			t.Fatalf("UpsertMessage(signal out): %v", err)
		}
		if err := s.UpsertConversation(&Conversation{
			ConversationID: "signal:+15551110004",
			Name:           "Peer",
			LastMessageTS:  1700000070000,
			SourcePlatform: "signal",
		}); err != nil {
			t.Fatalf("UpsertConversation(): %v", err)
		}
		if err := s.RecordOutgoingMessage(&Message{
			MessageID:      "signal:obs-record",
			ConversationID: "signal:+15551110004",
			SenderNumber:   "+15550000000",
			Body:           "record outgoing",
			TimestampMS:    1700000071000,
			Status:         "sent",
			IsFromMe:       true,
			SourcePlatform: "signal",
			SourceID:       "obs-record",
		}, ""); err != nil {
			t.Fatalf("RecordOutgoingMessage(signal out): %v", err)
		}
		if err := s.UpsertMessage(&Message{
			MessageID:      "signal:obs-incoming",
			ConversationID: "signal:+15551110004",
			SenderNumber:   "+15551110004",
			Body:           "incoming",
			TimestampMS:    1700000072000,
			Status:         "received",
			IsFromMe:       false,
			SourcePlatform: "signal",
			SourceID:       "obs-incoming",
		}); err != nil {
			t.Fatalf("UpsertMessage(signal in): %v", err)
		}
		if err := s.UpsertMessage(&Message{
			MessageID:      "whatsapp:obs-other",
			ConversationID: "whatsapp:15551110004@s.whatsapp.net",
			SenderNumber:   "15550000000",
			Body:           "wa out",
			TimestampMS:    1700000073000,
			Status:         "sent",
			IsFromMe:       true,
			SourcePlatform: "whatsapp",
			SourceID:       "obs-other",
		}); err != nil {
			t.Fatalf("UpsertMessage(wa out): %v", err)
		}

		want := []string{"signal:obs-upsert", "signal:obs-record"}
		if !reflect.DeepEqual(observed, want) {
			t.Fatalf("observed IDs = %v, want %v", observed, want)
		}
	})
}

func TestSignalStoreOpenDoesNotBackfillReadByRepliesAndQueriesUseIndexes(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "messages.db")
	store, err := New(dbPath)
	if err != nil {
		t.Fatalf("New(): %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	// Historical incoming rows (including pre-a1fd191 Desktop rows that hold
	// receive time under a plain 40-hex source_id) must NOT retroactively mark
	// prior outgoing rows as read on store open.
	for _, msg := range []*Message{
		{
			MessageID:      "signal:1700000001000",
			ConversationID: "signal:+15551234567",
			SenderNumber:   "+15550000000",
			Body:           "before historical reply",
			TimestampMS:    1700000001000,
			Status:         "sent",
			IsFromMe:       true,
			SourcePlatform: "signal",
			SourceID:       "1700000001000",
		},
		{
			MessageID:      "signal:1700000002000",
			ConversationID: "signal:+15551234567",
			SenderNumber:   "+15550000000",
			Body:           "delivered before historical reply",
			TimestampMS:    1700000002000,
			Status:         "delivered",
			IsFromMe:       true,
			SourcePlatform: "signal",
			SourceID:       "1700000002000",
		},
		{
			MessageID:      "signal:" + v2keys.SignalIncomingSourceID("signal:+15551234567", "+15551234567", 1700000090000),
			ConversationID: "signal:+15551234567",
			SenderNumber:   "+15551234567",
			Body:           "possibly late received desktop row",
			TimestampMS:    1700000090000,
			Status:         "received",
			IsFromMe:       false,
			SourcePlatform: "signal",
			SourceID:       v2keys.SignalIncomingSourceID("signal:+15551234567", "+15551234567", 1700000090000),
		},
	} {
		if err := store.UpsertMessage(msg); err != nil {
			t.Fatalf("seed %s: %v", msg.MessageID, err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close(): %v", err)
	}

	reopened, err := New(dbPath)
	if err != nil {
		t.Fatalf("reopen New(): %v", err)
	}
	t.Cleanup(func() { _ = reopened.Close() })

	for id, want := range map[string]string{
		"signal:1700000001000": "sent",
		"signal:1700000002000": "delivered",
	} {
		m, err := reopened.GetMessageByID(id)
		if err != nil || m == nil || m.Status != want {
			t.Fatalf("%s status after reopen = (%+v, %v), want %q (no false read backfill)", id, m, err, want)
		}
	}

	// Verify EXPLAIN QUERY PLAN uses indexes (no SCAN messages) on receipt lookup,
	// platform source lookup, distinct incoming sender lookup, and signal existence check.
	for name, query := range map[string]string{
		"receipt lookup": `
			EXPLAIN QUERY PLAN
			SELECT message_id FROM (
				SELECT message_id FROM messages
				WHERE source_platform = 'signal' AND is_from_me = 1 AND timestamp_ms = 1700000000000
				  AND (source_id = '' OR source_id GLOB '*[^0-9]*')
				  AND substr(source_id, 1, 6) != 'local:'
				  AND substr(source_id, 1, 11) != 'sent-local:'
				  AND substr(source_id, 1, 9) != 'received:'
				  AND substr(source_id, 1, 13) != 'missing-edit:'
				  AND substr(message_id, 1, length('signal')+7) != 'signal' || ':local:'
				  AND substr(message_id, 1, length('signal')+10) != 'signal' || ':received:'
				  AND NOT (
					substr(message_id, 1, length('signal')+1) = 'signal' || ':'
					AND substr(message_id, length('signal')+2) != ''
					AND substr(message_id, length('signal')+2) NOT GLOB '*[^0-9]*'
				  )
				UNION
				SELECT message_id FROM messages WHERE source_platform = 'signal' AND is_from_me = 1 AND source_id = '1700000000000' AND source_id != ''
				UNION
				SELECT message_id FROM messages WHERE source_platform = 'signal' AND is_from_me = 1 AND message_id = 'signal:1700000000000'
			)
		`,
		"platform source lookup": `
			EXPLAIN QUERY PLAN
			SELECT message_id FROM messages
			WHERE source_platform = 'signal' AND source_id = '1700000000000' AND source_id != ''
			LIMIT 1
		`,
		"distinct incoming senders": `
			EXPLAIN QUERY PLAN
			SELECT DISTINCT sender_number FROM messages
			WHERE conversation_id = 'signal-group:grp1' AND is_from_me = 0 AND sender_number != ''
			ORDER BY sender_number ASC
			LIMIT 500
		`,
		"signal existence check": `
			EXPLAIN QUERY PLAN
			SELECT EXISTS (SELECT 1 FROM messages WHERE source_platform = 'signal' AND timestamp_ms > 0)
		`,
	} {
		rows, err := reopened.db.Query(query)
		if err != nil {
			t.Fatalf("EXPLAIN (%s): %v", name, err)
		}
		for rows.Next() {
			var id, parent, notused int
			var detail string
			if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
				rows.Close()
				t.Fatalf("scan EXPLAIN (%s): %v", name, err)
			}
			if strings.Contains(detail, "SCAN messages") && !strings.Contains(detail, "USING COVERING INDEX") {
				rows.Close()
				t.Fatalf("%s fell back to full table scan: %s", name, detail)
			}
		}
		rows.Close()
	}
}

func TestDedupeSignalMessagesPreservesStatusAndCanonicalSourceID(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "messages.db")
	store, err := New(dbPath)
	if err != nil {
		t.Fatalf("New(): %v", err)
	}
	for _, msg := range []*Message{
		{
			MessageID:      "signal:1700000080000",
			ConversationID: "signal:+15551234567",
			SenderNumber:   "+15550000000",
			Body:           "hello dedupe",
			TimestampMS:    1700000080000,
			Status:         "read",
			IsFromMe:       true,
			Reactions:      "",
			SourcePlatform: "signal",
			SourceID:       "1700000080000",
		},
		{
			MessageID:      "signal:local:desktop-copy",
			ConversationID: "signal:+15551234567",
			SenderNumber:   "+15550000000",
			Body:           "hello dedupe",
			TimestampMS:    1700000080000,
			Status:         "sent",
			IsFromMe:       true,
			Reactions:      `[{"emoji":"❤️","count":1}]`,
			SourcePlatform: "signal",
			SourceID:       "local:desktop-copy",
		},
	} {
		if err := store.UpsertMessage(msg); err != nil {
			t.Fatalf("seed %s: %v", msg.MessageID, err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close(): %v", err)
	}

	reopened, err := New(dbPath)
	if err != nil {
		t.Fatalf("reopen New(): %v", err)
	}
	defer reopened.Close()

	rows, err := reopened.GetMessagesByConversation("signal:+15551234567", 10)
	if err != nil {
		t.Fatalf("GetMessagesByConversation(): %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("got %d rows after dedupe reopen, want 1", len(rows))
	}
	if rows[0].MessageID != "signal:1700000080000" || rows[0].Status != "read" || rows[0].SourceID != "1700000080000" || !strings.Contains(rows[0].Reactions, "❤️") {
		t.Fatalf("surviving row = %+v, want message_id=signal:1700000080000, status=read, source_id=1700000080000, and merged reactions", rows[0])
	}
	if got, err := reopened.GetOutgoingMessagesByPlatformAtTimestamp("signal", 1700000080000); err != nil || len(got) != 1 {
		t.Fatalf("GetOutgoingMessagesByPlatformAtTimestamp() = (%+v, %v), want 1 surviving row", got, err)
	}
}

func TestRound3SignalDedupeSquattersV2WireAndBackfillGuards(t *testing.T) {
	t.Run("dedupe prefers canonical over local, covers v2wire mismatches, retargets replies, and repairs squatters", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "messages.db")
		store, err := New(dbPath)
		if err != nil {
			t.Fatalf("New(): %v", err)
		}

		// Case A: canonical v2wire-style row (sender_number="", TimestampMS=outbox UpdatedAtMS)
		// alongside a local desktop/reconciled row with reactions & non-empty body & reply pointing at local.
		for _, msg := range []*Message{
			{
				MessageID: "signal:1700000100000", ConversationID: "signal:+15551110001",
				SenderNumber: "", Body: "hello v2wire", TimestampMS: 1700000199999,
				Status: "sent", IsFromMe: true, SourcePlatform: "signal", SourceID: "1700000100000",
			},
			{
				MessageID: "signal:local:copy-a", ConversationID: "signal:+15551110001",
				SenderNumber: "+15550000000", Body: "hello v2wire", TimestampMS: 1700000100000,
				Status: "read", IsFromMe: true, Reactions: `[{"emoji":"🔥","count":1}]`,
				SourcePlatform: "signal", SourceID: "sent:1700000100000",
			},
			{
				MessageID: "signal:reply-to-local", ConversationID: "signal:+15551110001",
				SenderNumber: "+15551110001", Body: "reply", TimestampMS: 1700000110000,
				Status: "received", ReplyToID: "signal:local:copy-a",
				SourcePlatform: "signal", SourceID: "reply-hash-1",
			},
			// Case B: legacy squatter row (signal:local:... holding bare numeric source_id)
			// in a group conversation so 1:1 reply backfill does not conflate status.
			{
				MessageID: "signal:local:legacy-squatter", ConversationID: "signal-group:squatter-grp",
				SenderNumber: "+15550000000", Body: "squatter body", TimestampMS: 1700000120000,
				Status: "delivered", IsFromMe: true,
				SourcePlatform: "signal", SourceID: "1700000120000",
			},
			{
				MessageID: "signal:reply-to-squatter", ConversationID: "signal-group:squatter-grp",
				SenderNumber: "+15551110002", Body: "reply2", TimestampMS: 1700000130000,
				Status: "received", ReplyToID: "signal:local:legacy-squatter",
				SourcePlatform: "signal", SourceID: "reply-hash-2",
			},
		} {
			if err := store.UpsertMessage(msg); err != nil {
				t.Fatalf("seed %s: %v", msg.MessageID, err)
			}
		}

		// SignalDuplicateWouldBeDropped predicts that an anchored confirmed Desktop copy loses to canonical signal:1700000100000,
		// while an unanchored local: copy with different body or media is preserved.
		wouldDrop, err := store.SignalDuplicateWouldBeDropped(&Message{
			MessageID: "signal:local:another-desktop-copy", ConversationID: "signal:+15551110001",
			SenderNumber: "+15550000000", Body: "much longer desktop body", TimestampMS: 1700000100000,
			Reactions: `[{"emoji":"🎉","count":2}]`, IsFromMe: true,
			SourcePlatform: "signal", SourceID: v2keys.SignalSentLocalAlias("signal:+15551110001", 1700000100000),
		})
		if err != nil || !wouldDrop {
			t.Fatalf("SignalDuplicateWouldBeDropped(sent-local vs canonical) = (%v, %v), want (true, nil)", wouldDrop, err)
		}
		wouldKeepUnanchored, err := store.SignalDuplicateWouldBeDropped(&Message{
			MessageID: "signal:local:unanchored-other-body", ConversationID: "signal:+15551110001",
			SenderNumber: "", Body: "distinct pre-PR desktop message", TimestampMS: 1700000100000,
			IsFromMe: true, SourcePlatform: "signal", SourceID: "local:unanchored-other-body",
		})
		if err != nil || wouldKeepUnanchored {
			t.Fatalf("SignalDuplicateWouldBeDropped(unanchored distinct body) = (%v, %v), want (false, nil)", wouldKeepUnanchored, err)
		}

		if err := store.Close(); err != nil {
			t.Fatalf("Close(): %v", err)
		}
		reopened, err := New(dbPath)
		if err != nil {
			t.Fatalf("reopen New(): %v", err)
		}
		t.Cleanup(func() { _ = reopened.Close() })

		canon, err := reopened.GetMessageByID("signal:1700000100000")
		if err != nil || canon == nil || canon.Status != "read" || !strings.Contains(canon.Reactions, "🔥") {
			t.Fatalf("canonical after dedupe = (%+v, %v), want status=read + merged reactions", canon, err)
		}
		if gone, _ := reopened.GetMessageByID("signal:local:copy-a"); gone != nil {
			t.Fatalf("duplicate local copy survived: %+v", gone)
		}
		reply1, err := reopened.GetMessageByID("signal:reply-to-local")
		if err != nil || reply1 == nil || reply1.ReplyToID != "signal:1700000100000" {
			t.Fatalf("reply1 ReplyToID = %+v, want signal:1700000100000", reply1)
		}

		// Legacy squatter promoted cleanly to canonical signal:1700000120000 with reply retargeted.
		promoted, err := reopened.GetMessageByID("signal:1700000120000")
		if err != nil || promoted == nil || promoted.Status != "delivered" || promoted.SourceID != "1700000120000" {
			t.Fatalf("promoted squatter = (%+v, %v), want canonical delivered row", promoted, err)
		}
		if goneSquatter, _ := reopened.GetMessageByID("signal:local:legacy-squatter"); goneSquatter != nil {
			t.Fatalf("legacy squatter survived promotion: %+v", goneSquatter)
		}
		reply2, err := reopened.GetMessageByID("signal:reply-to-squatter")
		if err != nil || reply2 == nil || reply2.ReplyToID != "signal:1700000120000" {
			t.Fatalf("reply2 ReplyToID = %+v, want signal:1700000120000", reply2)
		}
	})

	t.Run("MarkOutgoingSignalReadBefore excludes unreconciled local/received/sending/failed rows and promotes sent-local/sent", func(t *testing.T) {
		store := newTestStore(t)
		const convID = "signal:+15552220001"
		sentLocalTS := int64(1700000002500)
		for _, msg := range []*Message{
			{
				MessageID: "signal:local:unrec-bf", ConversationID: convID,
				SenderNumber: "+15550000000", Body: "unreconciled", TimestampMS: 1700000001000,
				Status: "sent", IsFromMe: true, SourcePlatform: "signal", SourceID: "local:unrec-bf",
			},
			{
				MessageID: "signal:local:rec-bf", ConversationID: convID,
				SenderNumber: "+15550000000", Body: "reconciled", TimestampMS: 1700000002000,
				Status: "sent", IsFromMe: true, SourcePlatform: "signal", SourceID: "sent:1700000002000",
			},
			{
				MessageID: "signal:" + v2keys.SignalLocalAlias(convID, sentLocalTS), ConversationID: convID,
				SenderNumber: "+15550000000", Body: "sent-local confirmed", TimestampMS: sentLocalTS,
				Status: "delivered", IsFromMe: true, SourcePlatform: "signal", SourceID: v2keys.SignalSentLocalAlias(convID, sentLocalTS),
			},
			{
				MessageID: "signal:out-sending", ConversationID: convID,
				SenderNumber: "+15550000000", Body: "sending", TimestampMS: 1700000003000,
				Status: OutgoingSendStatusSending, IsFromMe: true, SourcePlatform: "signal", SourceID: "1700000003000",
			},
			{
				MessageID: "signal:out-failed", ConversationID: convID,
				SenderNumber: "+15550000000", Body: "failed", TimestampMS: 1700000003500,
				Status: "FAILED", IsFromMe: true, SourcePlatform: "signal", SourceID: "1700000003500",
			},
			{
				MessageID: "signal:out-after", ConversationID: convID,
				SenderNumber: "+15550000000", Body: "after cutoff", TimestampMS: 1700000095000,
				Status: "sent", IsFromMe: true, SourcePlatform: "signal", SourceID: "1700000095000",
			},
		} {
			if err := store.UpsertMessage(msg); err != nil {
				t.Fatalf("seed %s: %v", msg.MessageID, err)
			}
		}

		updated, err := store.MarkOutgoingSignalReadBefore(convID, 1700000090000-SignalReplyReadGraceMS)
		if err != nil || updated != 2 {
			t.Fatalf("MarkOutgoingSignalReadBefore = (%d, %v), want (2, nil)", updated, err)
		}
		wantStatus := map[string]string{
			"signal:local:unrec-bf": "sent",
			"signal:local:rec-bf":   "read",
			"signal:" + v2keys.SignalLocalAlias(convID, sentLocalTS): "read",
			"signal:out-sending": OutgoingSendStatusSending,
			"signal:out-failed":  "FAILED",
			"signal:out-after":   "sent",
		}
		for id, want := range wantStatus {
			m, err := store.GetMessageByID(id)
			if err != nil || m == nil || m.Status != want {
				t.Fatalf("%s status = (%+v, %v), want %q", id, m, err, want)
			}
		}
		if !IsSignalNonConversationalBody("[Unsupported Signal message]") || IsSignalNonConversationalBody("got it") {
			t.Fatalf("unexpected IsSignalNonConversationalBody classification")
		}
	})
}

func TestRound4SignalLocalPromotionAndDedupeHardening(t *testing.T) {
	t.Run("PromoteSignalLocalMessage preserves transcript metadata", func(t *testing.T) {
		store := newTestStore(t)
		const convID = "signal:+15551110001"
		const oldID = "signal:local:audio-old"
		if err := store.UpsertConversation(&Conversation{
			ConversationID: convID, Name: "Peer", LastMessageTS: 1700010001000, SourcePlatform: "signal",
		}); err != nil {
			t.Fatalf("UpsertConversation: %v", err)
		}
		if err := store.UpsertMessage(&Message{
			MessageID: oldID, ConversationID: convID, SenderNumber: "+15550000000",
			Body: "", TimestampMS: 1700010000500, Status: "delivered", IsFromMe: true,
			MediaID: "att-1", MimeType: "audio/ogg", SourcePlatform: "signal", SourceID: "local:audio-old",
		}); err != nil {
			t.Fatalf("UpsertMessage: %v", err)
		}
		model := "whisper-small"
		if err := store.SetMessageTranscript(oldID, "voice note transcript", &model); err != nil {
			t.Fatalf("SetMessageTranscript: %v", err)
		}

		promoted, err := store.PromoteSignalLocalMessage(oldID, &Message{
			MessageID: "signal:1700010001000", ConversationID: convID, SenderNumber: "+15550000000",
			Body: "", TimestampMS: 1700010001000, Status: "sent", IsFromMe: true,
			SourcePlatform: "signal", SourceID: "1700010001000",
		})
		if err != nil {
			t.Fatalf("PromoteSignalLocalMessage: %v", err)
		}
		if promoted == nil || promoted.Transcript != "voice note transcript" || promoted.TranscriptModel != model || promoted.TranscribedAtMS == 0 {
			t.Fatalf("promoted transcript lost = %+v", promoted)
		}
		got, err := store.GetMessageByID("signal:1700010001000")
		if err != nil || got == nil || got.Transcript != "voice note transcript" || got.TranscriptModel != model || got.TranscribedAtMS == 0 {
			t.Fatalf("stored promoted row transcript lost = (%+v, %v)", got, err)
		}
		if got.Status != "delivered" {
			t.Fatalf("promoted status = %q, want delivered", got.Status)
		}
	})

	t.Run("canonical Signal upsert atomically promotes existing same-conv local duplicate", func(t *testing.T) {
		store := newTestStore(t)
		const convID = "signal:+15551110002"
		const ts = int64(1700010002000)
		alias := v2keys.SignalLocalAlias(convID, ts)
		localID := "signal:" + alias
		if err := store.UpsertConversation(&Conversation{
			ConversationID: convID, Name: "Peer", LastMessageTS: ts, SourcePlatform: "signal",
		}); err != nil {
			t.Fatalf("UpsertConversation: %v", err)
		}
		if err := store.UpsertMessage(&Message{
			MessageID: localID, ConversationID: convID, SenderNumber: "+15550000000",
			Body: "desktop draft", TimestampMS: ts, Status: "read", IsFromMe: true,
			SourcePlatform: "signal", SourceID: alias,
		}); err != nil {
			t.Fatalf("UpsertMessage(local): %v", err)
		}

		canon := &Message{
			MessageID: "signal:1700010002000", ConversationID: convID, SenderNumber: "+15550000000",
			Body: "desktop draft", TimestampMS: ts, Status: "sent", IsFromMe: true,
			SourcePlatform: "signal", SourceID: "1700010002000",
		}
		if err := store.UpsertMessage(canon); err != nil {
			t.Fatalf("UpsertMessage(canonical): %v", err)
		}
		if old, _ := store.GetMessageByID(localID); old != nil {
			t.Fatalf("duplicate local row survived canonical upsert: %+v", old)
		}
		rows, err := store.GetMessagesByConversation(convID, 10)
		if err != nil || len(rows) != 1 || rows[0].MessageID != "signal:1700010002000" || rows[0].Status != "read" {
			t.Fatalf("conversation rows after canonical auto-promote = (%+v, %v), want single read canonical row", rows, err)
		}
	})

	t.Run("dedupeSignalMessages preserves transcript and never reverts retargeted reply_to_id on upgraded winner", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "dedupe-retarget.db")
		store, err := New(dbPath)
		if err != nil {
			t.Fatalf("New(): %v", err)
		}
		const convID = "signal:+15551110003"
		if err := store.UpsertConversation(&Conversation{
			ConversationID: convID, Name: "Peer", LastMessageTS: 1700010004000, SourcePlatform: "signal",
		}); err != nil {
			t.Fatalf("UpsertConversation: %v", err)
		}

		// Group A: parent duplicate where canonical signal:1700010003000 wins and local loser holds transcript.
		for _, m := range []*Message{
			{
				MessageID: "signal:1700010003000", ConversationID: convID, SenderNumber: "+15550000000",
				Body: "", TimestampMS: 1700010003000, Status: "sent", IsFromMe: true,
				MediaID: "a1", MimeType: "audio/ogg", SourcePlatform: "signal", SourceID: "1700010003000",
			},
			{
				MessageID: "signal:local:parent-loser", ConversationID: convID, SenderNumber: "+15550000000",
				Body: "", TimestampMS: 1700010003000, Status: "delivered", IsFromMe: true,
				MediaID: "a1", MimeType: "audio/ogg", SourcePlatform: "signal", SourceID: "",
			},
			// Group B: child duplicate where canonical signal:1700010004000 has empty reply_to_id
			// while loser carries reply_to_id pointing at A's loser ("signal:local:parent-loser").
			{
				MessageID: "signal:1700010004000", ConversationID: convID, SenderNumber: "+15550000000",
				Body: "child", TimestampMS: 1700010004000, Status: "sent", IsFromMe: true,
				SourcePlatform: "signal", SourceID: "1700010004000",
			},
			{
				MessageID: "signal:local:child-loser", ConversationID: convID, SenderNumber: "+15550000000",
				Body: "child", TimestampMS: 1700010004000, Status: "read", IsFromMe: true,
				ReplyToID: "signal:local:parent-loser", SourcePlatform: "signal", SourceID: "",
			},
		} {
			if err := store.UpsertMessage(m); err != nil {
				t.Fatalf("seed %s: %v", m.MessageID, err)
			}
		}
		model := "tiny"
		if err := store.SetMessageTranscript("signal:local:parent-loser", "kept transcript", &model); err != nil {
			t.Fatalf("SetMessageTranscript: %v", err)
		}
		if err := store.Close(); err != nil {
			t.Fatalf("Close(): %v", err)
		}

		reopened, err := New(dbPath)
		if err != nil {
			t.Fatalf("reopen New(): %v", err)
		}
		t.Cleanup(func() { _ = reopened.Close() })

		parent, _ := reopened.GetMessageByID("signal:1700010003000")
		if parent == nil || parent.Transcript != "kept transcript" || parent.TranscriptModel != model || parent.Status != "delivered" {
			t.Fatalf("parent winner after dedupe = %+v, want transcript + delivered", parent)
		}
		child, _ := reopened.GetMessageByID("signal:1700010004000")
		if child == nil || child.ReplyToID != "signal:1700010003000" || child.Status != "read" {
			t.Fatalf("child winner after dedupe = %+v, want retargeted ReplyToID=signal:1700010003000 and status=read", child)
		}
	})

	t.Run("signalProtocolSentTSExpr and outgoing receipt index lookup handle canonical empty source_id and Desktop aliases", func(t *testing.T) {
		store := newTestStore(t)
		const convID = "signal:+15551110004"
		if err := store.UpsertConversation(&Conversation{
			ConversationID: convID, Name: "Peer", LastMessageTS: 1700010006000, SourcePlatform: "signal",
		}); err != nil {
			t.Fatalf("UpsertConversation: %v", err)
		}
		desktopTS := int64(1700010005000)
		desktopAlias := v2keys.SignalLocalAlias(convID, desktopTS)
		desktopSentAlias := v2keys.SignalSentLocalAlias(convID, desktopTS)
		prePRDesktopTS := int64(1700010005100)
		prePRDesktopAlias := v2keys.SignalLocalAlias(convID, prePRDesktopTS)
		for _, m := range []*Message{
			// Desktop SentAt > 0 confirmed outgoing row:
			{
				MessageID: "signal:" + desktopAlias, ConversationID: convID, SenderNumber: "+15550000000",
				Body: "desktop", TimestampMS: desktopTS, Status: "sent", IsFromMe: true,
				SourcePlatform: "signal", SourceID: desktopSentAlias,
			},
			// Pre-PR Desktop local: row without sent_at must NOT match:
			{
				MessageID: "signal:" + prePRDesktopAlias, ConversationID: convID, SenderNumber: "+15550000000",
				Body: "pre-pr desktop", TimestampMS: prePRDesktopTS, Status: "sent", IsFromMe: true,
				SourcePlatform: "signal", SourceID: prePRDesktopAlias,
			},
			// Unreconciled body-hash placeholder at same timestamp must NOT match:
			{
				MessageID: "signal:local:bodyhash", ConversationID: convID, SenderNumber: "+15550000000",
				Body: "pending", TimestampMS: desktopTS, Status: "sent", IsFromMe: true,
				SourcePlatform: "signal", SourceID: "local:otherbodyhash",
			},
			// Pending fallback at same timestamp must NOT match:
			{
				MessageID: "signal:local:pendinghash", ConversationID: convID, SenderNumber: "+15550000000",
				Body: "pending2", TimestampMS: desktopTS, Status: "sent", IsFromMe: true,
				SourcePlatform: "signal", SourceID: "local-pending:pendinghash",
			},
			// Canonical signal:<ts> with empty source_id and shifted timestamp_ms > reply cutoff:
			{
				MessageID: "signal:1700010005500", ConversationID: convID, SenderNumber: "+15550000000",
				Body: "canonical empty source_id", TimestampMS: 1700010099999, Status: "sent", IsFromMe: true,
				SourcePlatform: "signal", SourceID: "",
			},
		} {
			if err := store.UpsertMessage(m); err != nil {
				t.Fatalf("seed %s: %v", m.MessageID, err)
			}
		}

		matched, err := store.GetOutgoingMessagesByPlatformAtTimestamp("signal", desktopTS)
		if err != nil || len(matched) != 1 || matched[0].MessageID != "signal:"+desktopAlias {
			t.Fatalf("GetOutgoingMessagesByPlatformAtTimestamp(desktop) = (%+v, %v), want [%s]", matched, err, "signal:"+desktopAlias)
		}
		if prePRMatched, err := store.GetOutgoingMessagesByPlatformAtTimestamp("signal", prePRDesktopTS); err != nil || len(prePRMatched) != 0 {
			t.Fatalf("GetOutgoingMessagesByPlatformAtTimestamp(prePR local:) = (%+v, %v), want none", prePRMatched, err)
		}

		// Verify Branch 4 partial index plan uses idx_messages_outgoing_ts rather than SCAN messages.
		rows, err := store.db.Query(`
			EXPLAIN QUERY PLAN
			SELECT `+messageColumns+`
			FROM messages
			WHERE source_platform = 'signal' AND is_from_me = 1 AND timestamp_ms = ? AND timestamp_ms > 0
			  AND substr(source_id, 1, 11) = 'sent-local:'
		`, desktopTS)
		if err != nil {
			t.Fatalf("EXPLAIN QUERY PLAN: %v", err)
		}
		defer rows.Close()
		var planDetails []string
		for rows.Next() {
			var id, parent, notused int
			var detail string
			if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
				t.Fatalf("scan plan: %v", err)
			}
			planDetails = append(planDetails, detail)
		}
		plan := strings.Join(planDetails, "; ")
		if !strings.Contains(plan, "idx_messages_outgoing_ts") {
			t.Fatalf("expected EXPLAIN QUERY PLAN to use idx_messages_outgoing_ts, got: %s", plan)
		}

		// Reply-read inference uses <ts> from signal:1700010005500 when source_id == ""
		// and sent-local timestamp, while excluding pre-PR local: rows.
		updated, err := store.MarkOutgoingSignalReadBefore(convID, 1700010006000)
		if err != nil {
			t.Fatalf("MarkOutgoingSignalReadBefore: %v", err)
		}
		if updated != 2 {
			t.Fatalf("MarkOutgoingSignalReadBefore updated = %d, want 2", updated)
		}
		canonRow, _ := store.GetMessageByID("signal:1700010005500")
		if canonRow == nil || canonRow.Status != "read" {
			t.Fatalf("canonical empty-source_id row after read inference = %+v, want read", canonRow)
		}
		if prePRRow, _ := store.GetMessageByID("signal:" + prePRDesktopAlias); prePRRow == nil || prePRRow.Status != "sent" {
			t.Fatalf("pre-PR local row after read inference = %+v, want sent", prePRRow)
		}
	})

	t.Run("canonical Signal upsert skips pre-PR Desktop row with conflicting body at same ts", func(t *testing.T) {
		store := newTestStore(t)
		const convID = "signal:+15551110009"
		const ts = int64(1700010009000)
		alias := v2keys.SignalLocalAlias(convID, ts)
		localID := "signal:" + alias
		if err := store.UpsertConversation(&Conversation{
			ConversationID: convID, Name: "Peer", LastMessageTS: ts, SourcePlatform: "signal",
		}); err != nil {
			t.Fatalf("UpsertConversation: %v", err)
		}
		if err := store.UpsertMessage(&Message{
			MessageID: localID, ConversationID: convID, SenderNumber: "+15550000000",
			Body: "historical desktop received_at msg", TimestampMS: ts, Status: "sent", IsFromMe: true,
			SourcePlatform: "signal", SourceID: alias,
		}); err != nil {
			t.Fatalf("UpsertMessage(local): %v", err)
		}
		if err := store.UpsertMessage(&Message{
			MessageID: "signal:1700010009000", ConversationID: convID, SenderNumber: "+15550000000",
			Body: "new distinct outgoing send", TimestampMS: ts, Status: "sent", IsFromMe: true,
			SourcePlatform: "signal", SourceID: "1700010009000",
		}); err != nil {
			t.Fatalf("UpsertMessage(canon): %v", err)
		}
		old, err := store.GetMessageByID(localID)
		if err != nil || old == nil || old.Body != "historical desktop received_at msg" {
			t.Fatalf("pre-PR Desktop row unexpectedly absorbed = (%+v, %v)", old, err)
		}
		canon, err := store.GetMessageByID("signal:1700010009000")
		if err != nil || canon == nil || canon.Body != "new distinct outgoing send" {
			t.Fatalf("canonical row = (%+v, %v), want preserved separately", canon, err)
		}
	})

	t.Run("dedupeSignalMessages skips incompatible pre-PR Desktop row sharing timestamp", func(t *testing.T) {
		store := newTestStore(t)
		const convID = "signal:+15550009998"
		const ts = int64(1700010010000)
		alias := v2keys.SignalLocalAlias(convID, ts)
		localID := "signal:" + alias
		if err := store.UpsertConversation(&Conversation{
			ConversationID: convID, Name: "Peer", LastMessageTS: ts, SourcePlatform: "signal",
		}); err != nil {
			t.Fatalf("UpsertConversation: %v", err)
		}
		// Seed canonical first, then pre-PR Desktop row keyed by received_at == ts with unrelated body.
		if err := store.UpsertMessage(&Message{
			MessageID: "signal:1700010010000", ConversationID: convID, SenderNumber: "+15550000000",
			Body: "canonical live send", TimestampMS: ts, Status: "read", IsFromMe: true,
			SourcePlatform: "signal", SourceID: "1700010010000",
		}); err != nil {
			t.Fatalf("UpsertMessage(canon): %v", err)
		}
		if err := store.UpsertMessage(&Message{
			MessageID: localID, ConversationID: convID, SenderNumber: "+15550000000",
			Body: "unrelated historical desktop received_at msg", TimestampMS: ts, Status: "sent", IsFromMe: true,
			SourcePlatform: "signal", SourceID: alias,
		}); err != nil {
			t.Fatalf("UpsertMessage(local): %v", err)
		}
		if err := store.dedupeSignalMessages(); err != nil {
			t.Fatalf("dedupeSignalMessages(): %v", err)
		}
		old, err := store.GetMessageByID(localID)
		if err != nil || old == nil || old.Body != "unrelated historical desktop received_at msg" {
			t.Fatalf("incompatible pre-PR Desktop row after dedupe = (%+v, %v), want preserved", old, err)
		}
		canon, err := store.GetMessageByID("signal:1700010010000")
		if err != nil || canon == nil || canon.Body != "canonical live send" || canon.Status != "read" {
			t.Fatalf("canonical row after dedupe = (%+v, %v), want preserved cleanly", canon, err)
		}
	})

	t.Run("dedupe, upsert, and SignalDuplicateWouldBeDropped keep distinct photos sharing caption and timestamp", func(t *testing.T) {
		store := newTestStore(t)
		const convID = "signal:+15550009997"
		const ts = int64(1700010011000)
		alias := v2keys.SignalLocalAlias(convID, ts)
		localID := "signal:" + alias
		if err := store.UpsertConversation(&Conversation{
			ConversationID: convID, Name: "Peer", LastMessageTS: ts, SourcePlatform: "signal",
		}); err != nil {
			t.Fatalf("UpsertConversation: %v", err)
		}
		// Canonical send of photo B at wire time ts with caption "sunset".
		if err := store.UpsertMessage(&Message{
			MessageID: "signal:1700010011000", ConversationID: convID, SenderNumber: "+15550000000",
			Body: "sunset", MediaID: "signalatt:photo-b", MimeType: "image/jpeg",
			TimestampMS: ts, Status: "read", IsFromMe: true, SourcePlatform: "signal", SourceID: "1700010011000",
		}); err != nil {
			t.Fatalf("UpsertMessage(photo B): %v", err)
		}
		// Pre-PR Desktop import without --account (SenderNumber=="") of photo A at received_at==ts with same caption.
		photoA := &Message{
			MessageID: localID, ConversationID: convID, SenderNumber: "",
			Body: "sunset", MediaID: "signallocal:photo-a", MimeType: "image/jpeg",
			TimestampMS: ts, Status: "sent", IsFromMe: true, SourcePlatform: "signal", SourceID: alias,
		}
		dropped, err := store.SignalDuplicateWouldBeDropped(photoA)
		if err != nil || dropped {
			t.Fatalf("SignalDuplicateWouldBeDropped(distinct photo A) = (%v, %v), want (false, nil)", dropped, err)
		}
		if err := store.UpsertMessage(photoA); err != nil {
			t.Fatalf("UpsertMessage(photo A): %v", err)
		}
		// Re-upserting canonical photo B must not fold photo A either.
		if err := store.UpsertMessage(&Message{
			MessageID: "signal:1700010011000", ConversationID: convID, SenderNumber: "+15550000000",
			Body: "sunset", MediaID: "signalatt:photo-b", MimeType: "image/jpeg",
			TimestampMS: ts, Status: "read", IsFromMe: true, SourcePlatform: "signal", SourceID: "1700010011000",
		}); err != nil {
			t.Fatalf("re-UpsertMessage(photo B): %v", err)
		}
		if err := store.dedupeSignalMessages(); err != nil {
			t.Fatalf("dedupeSignalMessages(): %v", err)
		}
		gotA, err := store.GetMessageByID(localID)
		if err != nil || gotA == nil || gotA.MediaID != "signallocal:photo-a" {
			t.Fatalf("photo A after dedupe = (%+v, %v), want preserved", gotA, err)
		}
		gotB, err := store.GetMessageByID("signal:1700010011000")
		if err != nil || gotB == nil || gotB.MediaID != "signalatt:photo-b" {
			t.Fatalf("photo B after dedupe = (%+v, %v), want preserved", gotB, err)
		}

		// Matching sender, media AND caption on an unanchored local duplicate still predicts drop and dedupes.
		sameMediaDup := &Message{
			MessageID: "signal:local:same-media", ConversationID: convID, SenderNumber: "+15550000000",
			Body: "sunset", MediaID: "signalatt:photo-b", MimeType: "image/jpeg",
			TimestampMS: ts, Status: "sent", IsFromMe: true, SourcePlatform: "signal", SourceID: "local:same-media",
		}
		if droppedSame, err := store.SignalDuplicateWouldBeDropped(sameMediaDup); err != nil || !droppedSame {
			t.Fatalf("SignalDuplicateWouldBeDropped(matching media+caption) = (%v, %v), want (true, nil)", droppedSame, err)
		}
		if err := store.UpsertMessage(sameMediaDup); err != nil {
			t.Fatalf("UpsertMessage(sameMediaDup): %v", err)
		}
		if err := store.dedupeSignalMessages(); err != nil {
			t.Fatalf("dedupeSignalMessages(sameMediaDup): %v", err)
		}
		if gone, _ := store.GetMessageByID("signal:local:same-media"); gone != nil {
			t.Fatalf("same-media duplicate survived dedupe: %+v", gone)
		}
	})

	t.Run("dedupe and SignalDuplicateWouldBeDropped enforce sender match, edited-winner re-import, sent-local photo precedence, and atomic alias merge", func(t *testing.T) {
		store := newTestStore(t)
		const convID = "signal:+15550009996"
		if err := store.UpsertConversation(&Conversation{
			ConversationID: convID, Name: "Peer", LastMessageTS: 1700010025000, SourcePlatform: "signal",
		}); err != nil {
			t.Fatalf("UpsertConversation: %v", err)
		}

		// 1. P2-1: Old import without --account (SenderNumber=="") holding "OK" at received_at==T
		// must NOT be merged into or dropped by a new send "OK" at wire time T with SenderNumber="+15550000000".
		const textTS = int64(1700010020000)
		oldNoAcctID := "signal:" + v2keys.SignalLocalAlias(convID, textTS)
		oldNoAcct := &Message{
			MessageID: oldNoAcctID, ConversationID: convID, SenderNumber: "",
			Body: "OK", TimestampMS: textTS, Status: "sent", IsFromMe: true,
			SourcePlatform: "signal", SourceID: v2keys.SignalLocalAlias(convID, textTS),
		}
		if err := store.UpsertMessage(oldNoAcct); err != nil {
			t.Fatalf("UpsertMessage(oldNoAcct): %v", err)
		}
		newSendOK := &Message{
			MessageID: "signal:1700010020000", ConversationID: convID, SenderNumber: "+15550000000",
			Body: "OK", TimestampMS: textTS, Status: "sent", IsFromMe: true,
			SourcePlatform: "signal", SourceID: "1700010020000",
		}
		if err := store.UpsertMessage(newSendOK); err != nil {
			t.Fatalf("UpsertMessage(newSendOK): %v", err)
		}
		if err := store.dedupeSignalMessages(); err != nil {
			t.Fatalf("dedupeSignalMessages(oldNoAcct): %v", err)
		}
		if keptOld, _ := store.GetMessageByID(oldNoAcctID); keptOld == nil {
			t.Fatal("old Desktop row without --account was deleted by matching-body send")
		}
		if keptNew, _ := store.GetMessageByID("signal:1700010020000"); keptNew == nil {
			t.Fatal("new canonical send missing after dedupe")
		}
		if dropped, err := store.SignalDuplicateWouldBeDropped(oldNoAcct); err != nil || dropped {
			t.Fatalf("SignalDuplicateWouldBeDropped(oldNoAcct vs +15550000000) = (%v, %v), want (false, nil)", dropped, err)
		}

		// 2. P2-2: Re-import WITH --account of a Desktop row without sent_at (received: prefix,
		// received_at == wire time) beside an edited canonical send must be skipped & deduped.
		const editTS = int64(1700010021000)
		if err := store.UpsertMessage(&Message{
			MessageID: "signal:1700010021000", ConversationID: convID, SenderNumber: "+15550000000",
			Body: "original text", TimestampMS: editTS, Status: "read", IsFromMe: true,
			SourcePlatform: "signal", SourceID: "1700010021000",
		}); err != nil {
			t.Fatalf("UpsertMessage(edit canon): %v", err)
		}
		if err := store.EditMessage("signal:1700010021000", "edited shorter"); err != nil {
			t.Fatalf("EditMessage(edit canon): %v", err)
		}
		staleReceivedCopy := &Message{
			MessageID: "signal:" + v2keys.SignalLocalAlias(convID, editTS), ConversationID: convID, SenderNumber: "+15550000000",
			Body: "original text", TimestampMS: editTS, Status: "sent", IsFromMe: true,
			SourcePlatform: "signal", SourceID: "received:" + strings.TrimPrefix(v2keys.SignalLocalAlias(convID, editTS), "local:"),
		}
		if dropped, err := store.SignalDuplicateWouldBeDropped(staleReceivedCopy); err != nil || !dropped {
			t.Fatalf("SignalDuplicateWouldBeDropped(stale received copy of edited send) = (%v, %v), want (true, nil)", dropped, err)
		}
		if err := store.UpsertMessage(staleReceivedCopy); err != nil {
			t.Fatalf("UpsertMessage(staleReceivedCopy): %v", err)
		}
		if err := store.dedupeSignalMessages(); err != nil {
			t.Fatalf("dedupeSignalMessages(staleReceivedCopy): %v", err)
		}
		if gone, _ := store.GetMessageByID(staleReceivedCopy.MessageID); gone != nil {
			t.Fatalf("stale received copy survived dedupe beside edited canonical send: %+v", gone)
		}

		// 3. P2-3: Pre-v0.2.9 Desktop photo with a longer caption at received_at==T must NOT outrank
		// or delete a confirmed sent-local: photo B at wire time T when another chat owns signal:T.
		const photoTS = int64(1700010022000)
		oldPhotoA := &Message{
			MessageID: "signal:local:old-photo-longer", ConversationID: convID, SenderNumber: "",
			Body: "a much longer caption on the old pre-v0.2.9 photo", MediaID: "signallocal:photo-a", MimeType: "image/jpeg",
			TimestampMS: photoTS, Status: "sent", IsFromMe: true,
			SourcePlatform: "signal", SourceID: "local:old-photo-longer",
		}
		if err := store.UpsertMessage(oldPhotoA); err != nil {
			t.Fatalf("UpsertMessage(oldPhotoA): %v", err)
		}
		confirmedPhotoB := &Message{
			MessageID: "signal:" + v2keys.SignalLocalAlias(convID, photoTS), ConversationID: convID, SenderNumber: "+15550000000",
			Body: "short", MediaID: "signalatt:photo-b", MimeType: "image/jpeg",
			TimestampMS: photoTS, Status: "delivered", IsFromMe: true,
			SourcePlatform: "signal", SourceID: v2keys.SignalSentLocalAlias(convID, photoTS),
		}
		if dropped, err := store.SignalDuplicateWouldBeDropped(confirmedPhotoB); err != nil || dropped {
			t.Fatalf("SignalDuplicateWouldBeDropped(confirmedPhotoB vs longer oldPhotoA) = (%v, %v), want (false, nil)", dropped, err)
		}
		if err := store.UpsertMessage(confirmedPhotoB); err != nil {
			t.Fatalf("UpsertMessage(confirmedPhotoB): %v", err)
		}
		if err := store.dedupeSignalMessages(); err != nil {
			t.Fatalf("dedupeSignalMessages(photoA vs photoB): %v", err)
		}
		if gotB, _ := store.GetMessageByID(confirmedPhotoB.MessageID); gotB == nil || gotB.MediaID != "signalatt:photo-b" {
			t.Fatalf("confirmedPhotoB deleted or altered by dedupe: %+v", gotB)
		}
		if gotA, _ := store.GetMessageByID(oldPhotoA.MessageID); gotA == nil || gotA.MediaID != "signallocal:photo-a" {
			t.Fatalf("oldPhotoA deleted or altered by dedupe: %+v", gotA)
		}

		// 4. P2-5: Upserting an exact sent-local: row when canonical signal:<ts> already exists in the
		// same conversation (e.g. racing importer vs live bridge echo) merges atomically into canonical.
		const raceTS = int64(1700010023000)
		if err := store.UpsertMessage(&Message{
			MessageID: "signal:1700010023000", ConversationID: convID, SenderNumber: "+15550000000",
			Body: "live echo", TimestampMS: raceTS, Status: "read", IsFromMe: true,
			SourcePlatform: "signal", SourceID: "1700010023000",
		}); err != nil {
			t.Fatalf("UpsertMessage(race canon): %v", err)
		}
		sentLocalRace := &Message{
			MessageID: "signal:" + v2keys.SignalLocalAlias(convID, raceTS), ConversationID: convID, SenderNumber: "+15550000000",
			Body: "live echo", TimestampMS: raceTS, Status: "sent", IsFromMe: true,
			Reactions:      `[{"emoji":"❤️","count":1}]`,
			SourcePlatform: "signal", SourceID: v2keys.SignalSentLocalAlias(convID, raceTS),
		}
		if err := store.UpsertMessage(sentLocalRace); err != nil {
			t.Fatalf("UpsertMessage(sentLocalRace): %v", err)
		}
		if dup, _ := store.GetMessageByID("signal:" + v2keys.SignalLocalAlias(convID, raceTS)); dup != nil {
			t.Fatalf("sent-local row should merge into canonical instead of creating duplicate: %+v", dup)
		}
		mergedCanon, _ := store.GetMessageByID("signal:1700010023000")
		if mergedCanon == nil || mergedCanon.Status != "read" || !strings.Contains(mergedCanon.Reactions, "❤️") {
			t.Fatalf("canonical after sent-local merge = %+v, want read + reaction", mergedCanon)
		}

		// 5. Round 9 P2-1: Do not match two empty sender numbers (e.g. old Desktop import without
		// --account vs v2wire projected send) and require equal media_id even when winner is edited.
		const projEditTS = int64(1700010024000)
		oldPhotoNoAcct := &Message{
			MessageID: "signal:local:old-photo-no-acct", ConversationID: convID, SenderNumber: "",
			Body: "[Photo]", MediaID: "signallocal:photo-keep", MimeType: "image/jpeg",
			TimestampMS: projEditTS, Status: "sent", IsFromMe: true,
			SourcePlatform: "signal", SourceID: "local:old-photo-no-acct",
		}
		if err := store.UpsertMessage(oldPhotoNoAcct); err != nil {
			t.Fatalf("UpsertMessage(oldPhotoNoAcct): %v", err)
		}
		projEditedText := &Message{
			MessageID: "signal:1700010024000", ConversationID: convID, SenderNumber: "",
			Body: "edited projected text", TimestampMS: projEditTS, Status: "sent", IsFromMe: true,
			SourcePlatform: "signal", SourceID: "1700010024000", Edited: true,
		}
		if err := store.UpsertMessage(projEditedText); err != nil {
			t.Fatalf("UpsertMessage(projEditedText): %v", err)
		}
		if dropped, err := store.SignalDuplicateWouldBeDropped(oldPhotoNoAcct); err != nil || dropped {
			t.Fatalf("SignalDuplicateWouldBeDropped(oldPhotoNoAcct vs edited projected) = (%v, %v), want (false, nil)", dropped, err)
		}
		if err := store.dedupeSignalMessages(); err != nil {
			t.Fatalf("dedupeSignalMessages(oldPhotoNoAcct): %v", err)
		}
		if keptPhoto, _ := store.GetMessageByID(oldPhotoNoAcct.MessageID); keptPhoto == nil || keptPhoto.MediaID != "signallocal:photo-keep" {
			t.Fatalf("oldPhotoNoAcct deleted or lost media = %+v", keptPhoto)
		}
		if keptText, _ := store.GetMessageByID(projEditedText.MessageID); keptText == nil || keptText.MediaID != "" || keptText.Body != "edited projected text" {
			t.Fatalf("projEditedText corrupted by photo merge = %+v", keptText)
		}

		// Same non-empty sender still must not merge unanchored photo into an edited text-only winner.
		const sameSenderPhotoTS = int64(1700010024500)
		if err := store.UpsertMessage(&Message{
			MessageID: "signal:1700010024500", ConversationID: convID, SenderNumber: "+15550000000",
			Body: "edited text only", TimestampMS: sameSenderPhotoTS, Status: "sent", IsFromMe: true,
			SourcePlatform: "signal", SourceID: "1700010024500", Edited: true,
		}); err != nil {
			t.Fatalf("UpsertMessage(sameSenderEdited): %v", err)
		}
		unanchoredSameSenderPhoto := &Message{
			MessageID: "signal:local:same-sender-photo", ConversationID: convID, SenderNumber: "+15550000000",
			Body: "[Photo]", MediaID: "signallocal:other-photo", MimeType: "image/jpeg",
			TimestampMS: sameSenderPhotoTS, Status: "sent", IsFromMe: true,
			SourcePlatform: "signal", SourceID: "local:same-sender-photo",
		}
		if dropped, err := store.SignalDuplicateWouldBeDropped(unanchoredSameSenderPhoto); err != nil || dropped {
			t.Fatalf("SignalDuplicateWouldBeDropped(same-sender photo vs edited text) = (%v, %v), want (false, nil)", dropped, err)
		}
		if err := store.UpsertMessage(unanchoredSameSenderPhoto); err != nil {
			t.Fatalf("UpsertMessage(unanchoredSameSenderPhoto): %v", err)
		}
		if err := store.dedupeSignalMessages(); err != nil {
			t.Fatalf("dedupeSignalMessages(sameSenderPhoto): %v", err)
		}
		if keptPhoto, _ := store.GetMessageByID(unanchoredSameSenderPhoto.MessageID); keptPhoto == nil || keptPhoto.MediaID != "signallocal:other-photo" {
			t.Fatalf("same-sender photo deleted by edited text winner = %+v", keptPhoto)
		}
		if keptCanon, _ := store.GetMessageByID("signal:1700010024500"); keptCanon == nil || keptCanon.MediaID != "" {
			t.Fatalf("edited text winner absorbed photo attachment = %+v", keptCanon)
		}

		// Two empty senders with identical body "OK" (old Desktop without --account vs v2wire projected send)
		// must stay distinct in dedupe, SignalDuplicateWouldBeDropped, and canonical UpsertMessage promotion.
		const uneditedEmptyTS = int64(1700010025000)
		emptyLocalAlias := v2keys.SignalLocalAlias(convID, uneditedEmptyTS)
		emptyLocalRow := &Message{
			MessageID: "signal:" + emptyLocalAlias, ConversationID: convID, SenderNumber: "",
			Body: "OK", TimestampMS: uneditedEmptyTS, Status: "sent", IsFromMe: true,
			SourcePlatform: "signal", SourceID: emptyLocalAlias,
		}
		if err := store.UpsertMessage(emptyLocalRow); err != nil {
			t.Fatalf("UpsertMessage(emptyLocalRow): %v", err)
		}
		emptyProjRow := &Message{
			MessageID: "signal:1700010025000", ConversationID: convID, SenderNumber: "",
			Body: "OK", TimestampMS: uneditedEmptyTS, Status: "sent", IsFromMe: true,
			SourcePlatform: "signal", SourceID: "1700010025000",
		}
		if err := store.UpsertMessage(emptyProjRow); err != nil {
			t.Fatalf("UpsertMessage(emptyProjRow): %v", err)
		}
		if keptLocal, _ := store.GetMessageByID(emptyLocalRow.MessageID); keptLocal == nil {
			t.Fatal("empty-sender unanchored Desktop row was promoted by empty-sender canonical upsert")
		}
		if dropped, err := store.SignalDuplicateWouldBeDropped(emptyLocalRow); err != nil || dropped {
			t.Fatalf("SignalDuplicateWouldBeDropped(emptyLocalRow vs emptyProjRow) = (%v, %v), want (false, nil)", dropped, err)
		}
		if err := store.dedupeSignalMessages(); err != nil {
			t.Fatalf("dedupeSignalMessages(emptyOK): %v", err)
		}
		if keptLocal, _ := store.GetMessageByID(emptyLocalRow.MessageID); keptLocal == nil {
			t.Fatal("empty-sender unanchored Desktop row was deleted by empty-sender dedupe")
		}
		if keptCanon, _ := store.GetMessageByID(emptyProjRow.MessageID); keptCanon == nil {
			t.Fatal("empty-sender projected row missing after dedupe")
		}

		// 6. Round 9 P2-3: Verify promotion lookups use idx_messages_source / primary key rather than scans.
		checkPlan := func(label, query string, args ...any) {
			t.Helper()
			rows, err := store.db.Query("EXPLAIN QUERY PLAN "+query, args...)
			if err != nil {
				t.Fatalf("EXPLAIN QUERY PLAN(%s): %v", label, err)
			}
			defer rows.Close()
			var plans []string
			for rows.Next() {
				var id, parent, notused int
				var detail string
				if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
					t.Fatalf("scan query plan(%s): %v", label, err)
				}
				plans = append(plans, detail)
			}
			joined := strings.Join(plans, " | ")
			if strings.Contains(joined, "SCAN") {
				t.Fatalf("%s query plan = %q, must not perform SCAN", label, joined)
			}
			if !strings.Contains(joined, "SEARCH") ||
				(!strings.Contains(joined, "idx_messages_source") && !strings.Contains(joined, "sqlite_autoindex_messages_1") && !strings.Contains(joined, "USING PRIMARY KEY")) {
				t.Fatalf("%s query plan = %q, want SEARCH via idx_messages_source or primary-key index", label, joined)
			}
		}
		checkPlan("canonical->local promotion", signalCanonLocalPromotionQuery, convID, "1", "sent:1", "sent-local:1", "local:1")
		checkPlan("sent-local->pk promotion", signalSentLocalPKLookupQuery, "signal:1", convID)
		checkPlan("sent-local->source promotion", signalSentLocalSourceLookupQuery, "1", convID)

		// 7. Round 10 P2-3: A sent-local: import racing live sync must not fold an
		// unrelated legacy local:H row (e.g. receive-only photo A) into signal:T.
		const sentLocalRaceTS = int64(1700010026000)
		const sentLocalRaceTSStr = "1700010026000"
		raceLocalHash := v2keys.SignalLocalAlias(convID, sentLocalRaceTS)
		raceLocalMsgID := "signal:" + raceLocalHash
		if err := store.UpsertMessage(&Message{
			MessageID: raceLocalMsgID, ConversationID: convID, SenderNumber: "",
			Body: "[Photo]", MediaID: "signallocal:photo-a", MimeType: "image/jpeg",
			TimestampMS: sentLocalRaceTS, Status: "sent", IsFromMe: true,
			SourcePlatform: "signal", SourceID: raceLocalHash,
		}); err != nil {
			t.Fatalf("UpsertMessage(raceLocalPhoto): %v", err)
		}
		if err := store.UpsertMessage(&Message{
			MessageID: "signal:" + sentLocalRaceTSStr, ConversationID: convID, SenderNumber: "",
			Body: "text B", TimestampMS: sentLocalRaceTS, Status: "sent", IsFromMe: true,
			SourcePlatform: "signal", SourceID: sentLocalRaceTSStr,
		}); err != nil {
			t.Fatalf("UpsertMessage(raceCanonicalText): %v", err)
		}
		sentLocalB := &Message{
			MessageID: raceLocalMsgID, ConversationID: convID, SenderNumber: "",
			Body: "text B", TimestampMS: sentLocalRaceTS, Status: "sent", IsFromMe: true,
			SourcePlatform: "signal", SourceID: v2keys.SignalSentLocalAlias(convID, sentLocalRaceTS),
		}
		if err := store.UpsertMessage(sentLocalB); err != nil {
			t.Fatalf("UpsertMessage(sentLocalB): %v", err)
		}
		keptOldPhoto, err := store.GetMessageByID(raceLocalMsgID)
		if err != nil || keptOldPhoto == nil || keptOldPhoto.SourceID != raceLocalHash || keptOldPhoto.MediaID != "signallocal:photo-a" {
			t.Fatalf("legacy local:H photo row after sent-local race = (%+v, %v), want untouched", keptOldPhoto, err)
		}
		keptCanonB, err := store.GetMessageByID("signal:" + sentLocalRaceTSStr)
		if err != nil || keptCanonB == nil || keptCanonB.MediaID != "" || keptCanonB.Body != "text B" {
			t.Fatalf("canonical signal:%s after sent-local race = (%+v, %v), want text B with empty MediaID", sentLocalRaceTSStr, keptCanonB, err)
		}
	})
}

func TestEditMessageUpdatesBodyEditedFlagAndSearchIndex(t *testing.T) {
	store := newTestStore(t)

	if err := store.UpsertConversation(&Conversation{ConversationID: "c1", Name: "Alice", LastMessageTS: 500}); err != nil {
		t.Fatalf("seed conversation: %v", err)
	}
	if err := store.UpsertMessage(&Message{
		MessageID:      "m1",
		ConversationID: "c1",
		Body:           "before edit needle",
		TimestampMS:    500,
		Status:         "sent",
		IsFromMe:       true,
		SourcePlatform: "whatsapp",
	}); err != nil {
		t.Fatalf("seed message: %v", err)
	}

	if err := store.EditMessage("m1", "after replacement"); err != nil {
		t.Fatalf("EditMessage(): %v", err)
	}

	got, err := store.GetMessageByID("m1")
	if err != nil {
		t.Fatalf("GetMessageByID(): %v", err)
	}
	if got.Body != "after replacement" || !got.Edited {
		t.Fatalf("edited message = %+v, want body=%q edited=true", got, "after replacement")
	}

	// Status-only redelivery must preserve Edited=true.
	if err := store.UpsertMessage(&Message{
		MessageID:      "m1",
		ConversationID: "c1",
		Status:         "read",
		IsFromMe:       true,
		SourcePlatform: "whatsapp",
	}); err != nil {
		t.Fatalf("status upsert: %v", err)
	}
	got, err = store.GetMessageByID("m1")
	if err != nil {
		t.Fatalf("GetMessageByID() after status: %v", err)
	}
	if !got.Edited || got.Body != "after replacement" {
		t.Fatalf("message after status upsert = %+v, want edited=true and body preserved", got)
	}

	// Non-empty unedited redelivery (history sync / transport echo) must preserve edited body and Edited=true.
	if err := store.UpsertMessage(&Message{
		MessageID:      "m1",
		ConversationID: "c1",
		SenderName:     "Me",
		Body:           "before original needle",
		TimestampMS:    1000,
		Status:         "delivered",
		IsFromMe:       true,
		SourcePlatform: "whatsapp",
		Edited:         false,
	}); err != nil {
		t.Fatalf("unedited redelivery upsert: %v", err)
	}
	got, err = store.GetMessageByID("m1")
	if err != nil {
		t.Fatalf("GetMessageByID() after redelivery: %v", err)
	}
	if !got.Edited || got.Body != "after replacement" || got.Status != "delivered" {
		t.Fatalf("message after unedited redelivery = %+v, want edited=true, body=\"after replacement\", status=\"delivered\"", got)
	}

	// FTS index must reflect the new body and drop the old body.
	oldHits, err := store.SearchMessages("needle", "", 10)
	if err != nil {
		t.Fatalf("SearchMessages(old): %v", err)
	}
	if len(oldHits) != 0 {
		t.Fatalf("old body still matched in search: %+v", oldHits)
	}
	newHits, err := store.SearchMessages("replacement", "", 10)
	if err != nil {
		t.Fatalf("SearchMessages(new): %v", err)
	}
	if len(newHits) != 1 || newHits[0].MessageID != "m1" {
		t.Fatalf("new body search hits = %+v, want m1", newHits)
	}
	if store.ftsEnabled {
		filter := normalizedSearchFilter(SearchFilter{Limit: 10})
		oldIndexed, err := store.searchMessagesIndexed("needle", filter)
		if err != nil {
			t.Fatalf("searchMessagesIndexed(old): %v", err)
		}
		if len(oldIndexed) != 0 {
			t.Fatalf("old body still matched in trigram search: %+v", oldIndexed)
		}
		newIndexed, err := store.searchMessagesIndexed("replacement", filter)
		if err != nil {
			t.Fatalf("searchMessagesIndexed(new): %v", err)
		}
		if len(newIndexed) != 1 || newIndexed[0].MessageID != "m1" || !newIndexed[0].Edited {
			t.Fatalf("new body trigram search hits = %+v, want m1 edited=true", newIndexed)
		}
	}

	if err := store.EditMessage("missing", "body"); !errors.Is(err, ErrMessageNotFound) {
		t.Fatalf("EditMessage(missing) err = %v, want ErrMessageNotFound", err)
	}

	// Regression: shortened edited Signal message outranks and removes an anchored
	// confirmed Desktop duplicate and a same-sender re-imported unanchored copy,
	// while an unanchored local: row without --account (SenderNumber=="") stays distinct.
	if err := store.UpsertMessage(&Message{
		MessageID: "signal:1700000100000", ConversationID: "signal:+15551234567",
		SenderNumber: "+15550001111", Body: "very long unedited message before shortening",
		TimestampMS: 1700000100000, Status: "sent", IsFromMe: true, SourcePlatform: "signal", SourceID: "1700000100000",
	}); err != nil {
		t.Fatalf("seed canonical signal msg: %v", err)
	}
	if err := store.EditMessage("signal:1700000100000", "ok"); err != nil {
		t.Fatalf("EditMessage(signal): %v", err)
	}
	unanchoredNoAcct := &Message{
		MessageID: "signal:local:zzzdifferenthash", ConversationID: "signal:+15551234567",
		SenderNumber: "", Body: "very long unedited message before shortening",
		TimestampMS: 1700000100000, Status: "sent", IsFromMe: true, SourcePlatform: "signal", SourceID: "local:zzzdifferenthash",
	}
	if dropped, err := store.SignalDuplicateWouldBeDropped(unanchoredNoAcct); err != nil || dropped {
		t.Fatalf("SignalDuplicateWouldBeDropped(unanchored no-account mismatched sender) = (%v, %v), want (false, nil)", dropped, err)
	}
	if err := store.UpsertMessage(unanchoredNoAcct); err != nil {
		t.Fatalf("insert unanchored no-acct row: %v", err)
	}
	unanchoredSameSender := &Message{
		MessageID: "signal:local:zzzsamesender", ConversationID: "signal:+15551234567",
		SenderNumber: "+15550001111", Body: "very long unedited message before shortening",
		TimestampMS: 1700000100000, Status: "sent", IsFromMe: true, SourcePlatform: "signal", SourceID: "received:zzzsamesender",
	}
	if dropped, err := store.SignalDuplicateWouldBeDropped(unanchoredSameSender); err != nil || !dropped {
		t.Fatalf("SignalDuplicateWouldBeDropped(same-sender unanchored copy of edited send) = (%v, %v), want (true, nil)", dropped, err)
	}
	if err := store.UpsertMessage(unanchoredSameSender); err != nil {
		t.Fatalf("insert unanchored same-sender dup: %v", err)
	}
	desktopDup := &Message{
		MessageID: "signal:" + v2keys.SignalLocalAlias("signal:+15551234567", 1700000100000), ConversationID: "signal:+15551234567",
		SenderNumber: "+15550001111", Body: "very long unedited message before shortening",
		TimestampMS: 1700000100000, Status: "sent", IsFromMe: true, SourcePlatform: "signal",
		SourceID: v2keys.SignalSentLocalAlias("signal:+15551234567", 1700000100000),
	}
	dropped, err := store.SignalDuplicateWouldBeDropped(desktopDup)
	if err != nil {
		t.Fatalf("SignalDuplicateWouldBeDropped(): %v", err)
	}
	if !dropped {
		t.Fatal("SignalDuplicateWouldBeDropped(anchored desktop dup) = false, want true")
	}
	if _, err := store.db.Exec(`
		INSERT INTO messages (
			message_id, conversation_id, sender_number, body, timestamp_ms,
			status, is_from_me, source_platform, source_id
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, desktopDup.MessageID, desktopDup.ConversationID, desktopDup.SenderNumber, desktopDup.Body, desktopDup.TimestampMS,
		desktopDup.Status, 1, desktopDup.SourcePlatform, desktopDup.SourceID); err != nil {
		t.Fatalf("seed dup with raw SQL: %v", err)
	}
	if err := store.dedupeSignalMessages(); err != nil {
		t.Fatalf("dedupeSignalMessages(): %v", err)
	}
	kept, err := store.GetMessageByID("signal:1700000100000")
	if err != nil || kept == nil || !kept.Edited || kept.Body != "ok" {
		t.Fatalf("canonical edited row after dedupe = %+v, err=%v; want ok/edited=true", kept, err)
	}
	if gone, err := store.GetMessageByID(desktopDup.MessageID); err != nil || gone != nil {
		t.Fatalf("anchored desktop dup after dedupe = (%+v, %v), want deleted", gone, err)
	}
	if goneSameSender, err := store.GetMessageByID(unanchoredSameSender.MessageID); err != nil || goneSameSender != nil {
		t.Fatalf("same-sender unanchored copy of edited send = (%+v, %v), want deleted", goneSameSender, err)
	}
	if stillUnanchored, err := store.GetMessageByID(unanchoredNoAcct.MessageID); err != nil || stillUnanchored == nil {
		t.Fatalf("unanchored no-account row after dedupe = (%+v, %v), want preserved", stillUnanchored, err)
	}
}
