package db

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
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

func TestRecordOutgoingMessageRetargetsReferencesAndNormalizesCanonicalTimestamp(t *testing.T) {
	store := newTestStore(t)

	const conv1 = "signal:+15551111111"
	const conv2 = "signal:+15552222222"
	const canonicalTS = int64(1700000050123)
	localID := signalLocalOutgoingMessageID(conv1, canonicalTS)

	for _, c := range []string{conv1, conv2} {
		if err := store.UpsertConversation(&Conversation{
			ConversationID: c, Name: c, LastMessageTS: canonicalTS, SourcePlatform: "signal",
		}); err != nil {
			t.Fatalf("UpsertConversation(%s): %v", c, err)
		}
	}

	if _, _, err := store.ReconcileSignalDesktopMessage(&Message{
		MessageID: localID, ConversationID: conv1, SenderName: "Me", SenderNumber: "+15550001111",
		Body: "hello target", TimestampMS: canonicalTS, Status: "sent", IsFromMe: true,
		SourcePlatform: "signal", SourceID: strings.TrimPrefix(localID, "signal:"),
	}, true, &SignalSyncState{SentAtVerified: true, BodySynthesizedKnown: true},
		func(existing, canonical *Message, existingState, canonicalState, state *SignalSyncState, hasMessage func(string) bool) (bool, string, *SignalSyncState) {
			return true, "", state
		},
	); err != nil {
		t.Fatalf("seed local message: %v", err)
	}
	if err := store.UpsertMessage(&Message{
		MessageID: "signal:reply-child", ConversationID: conv1, SenderName: "Peer",
		Body: "replying to local", TimestampMS: canonicalTS + 100, ReplyToID: localID,
		SourcePlatform: "signal",
	}); err != nil {
		t.Fatalf("seed reply child: %v", err)
	}
	if err := store.CreateScheduledMessage(&ScheduledMessage{
		ID: "sched-reply", ConversationID: conv1, Body: "scheduled quote",
		ReplyToID: localID, SendAt: canonicalTS + 5000, Status: ScheduleStatusPending,
	}); err != nil {
		t.Fatalf("CreateScheduledMessage(reply): %v", err)
	}
	if err := store.CreateScheduledMessage(&ScheduledMessage{
		ID: "sched-sent", ConversationID: conv1, Body: "hello target",
		SendAt: canonicalTS, Status: ScheduleStatusPending,
	}); err != nil {
		t.Fatalf("CreateScheduledMessage(sent): %v", err)
	}
	if err := store.MarkScheduledMessageSent("sched-sent", localID); err != nil {
		t.Fatalf("MarkScheduledMessageSent: %v", err)
	}
	if _, err := store.db.Exec(
		`INSERT INTO outgoing_send_keys (idempotency_key, message_id) VALUES (?, ?)`,
		"idem-1", localID,
	); err != nil {
		t.Fatalf("seed outgoing_send_keys: %v", err)
	}

	// Store canonical message with a skewed projector TimestampMS; RecordOutgoingMessage
	// must normalize TimestampMS to canonicalTS, fold localID, and retarget all references.
	if err := store.RecordOutgoingMessage(&Message{
		MessageID:      fmt.Sprintf("signal:%d", canonicalTS),
		ConversationID: conv1,
		SenderName:     "Me",
		SenderNumber:   "+15550001111",
		Body:           "hello target",
		TimestampMS:    canonicalTS + 9999,
		Status:         "sent",
		IsFromMe:       true,
		SourcePlatform: "signal",
		SourceID:       fmt.Sprintf("%d", canonicalTS),
	}, ""); err != nil {
		t.Fatalf("RecordOutgoingMessage(conv1): %v", err)
	}

	canonicalID := fmt.Sprintf("signal:%d", canonicalTS)
	if old, err := store.GetMessageByID(localID); err != nil || old != nil {
		t.Fatalf("stale localID still exists = %+v, %v", old, err)
	}
	canonicalMsg, err := store.GetMessageByID(canonicalID)
	if err != nil || canonicalMsg == nil {
		t.Fatalf("GetMessageByID(canonical) = %+v, %v", canonicalMsg, err)
	}
	if canonicalMsg.TimestampMS != canonicalTS {
		t.Fatalf("TimestampMS = %d, want canonical %d", canonicalMsg.TimestampMS, canonicalTS)
	}

	replyChild, _ := store.GetMessageByID("signal:reply-child")
	if replyChild.ReplyToID != canonicalID {
		t.Fatalf("reply_to_id = %q, want retargeted %q", replyChild.ReplyToID, canonicalID)
	}
	schedReply, _ := store.GetScheduledMessage("sched-reply")
	if schedReply.ReplyToID != canonicalID {
		t.Fatalf("scheduled reply_to_id = %q, want retargeted %q", schedReply.ReplyToID, canonicalID)
	}
	schedSent, _ := store.GetScheduledMessage("sched-sent")
	if schedSent.SentMessageID != canonicalID {
		t.Fatalf("scheduled sent_message_id = %q, want retargeted %q", schedSent.SentMessageID, canonicalID)
	}
	var keyMsgID string
	if err := store.db.QueryRow(`SELECT message_id FROM outgoing_send_keys WHERE idempotency_key = 'idem-1'`).Scan(&keyMsgID); err != nil {
		t.Fatalf("query outgoing_send_keys: %v", err)
	}
	if keyMsgID != canonicalID {
		t.Fatalf("outgoing_send_keys message_id = %q, want retargeted %q", keyMsgID, canonicalID)
	}

	// Second conversation trying the same signal:<ts> must be scoped rather than overwriting conv1.
	if err := store.RecordOutgoingMessage(&Message{
		MessageID:      canonicalID,
		ConversationID: conv2,
		SenderName:     "Me",
		SenderNumber:   "+15550001111",
		Body:           "second recipient",
		TimestampMS:    canonicalTS,
		Status:         "sent",
		IsFromMe:       true,
		SourcePlatform: "signal",
		SourceID:       fmt.Sprintf("%d", canonicalTS),
	}, ""); err != nil {
		t.Fatalf("RecordOutgoingMessage(conv2): %v", err)
	}
	conv1After, _ := store.GetMessageByID(canonicalID)
	if conv1After.ConversationID != conv1 || conv1After.Body != "hello target" {
		t.Fatalf("conv1 canonical row clobbered = %+v", conv1After)
	}
	conv2Msgs, _ := store.GetMessagesByConversation(conv2, 10)
	if len(conv2Msgs) != 1 || conv2Msgs[0].Body != "second recipient" {
		t.Fatalf("conv2 messages = %+v, want scoped second recipient row", conv2Msgs)
	}
}

func TestRecordSignalSentSyncCanonicalDoesNotSweepDistinctSameBodySend(t *testing.T) {
	store := newTestStore(t)

	const conv1 = "signal:+15551111111"
	const conv2 = "signal:+15552222222"
	const canonicalTS = int64(1700000105000)
	const distinctTS = canonicalTS - 2000

	for _, conv := range []string{conv1, conv2} {
		if err := store.UpsertConversation(&Conversation{
			ConversationID: conv, Name: conv, LastMessageTS: canonicalTS, SourcePlatform: "signal",
		}); err != nil {
			t.Fatalf("UpsertConversation(%s): %v", conv, err)
		}
	}

	// Single-recipient: canonical signal:<T2> AND a distinct provisional row
	// (empty SourceID, identical body "ok", within 15s) both exist.
	const distinctID = "signal:local:distinct-send-1"
	for _, msg := range []*Message{
		{
			MessageID: fmt.Sprintf("signal:%d", canonicalTS), ConversationID: conv1,
			SenderName: "Me", SenderNumber: "+15550001111", Body: "ok", TimestampMS: canonicalTS,
			Status: "sent", IsFromMe: true, SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", canonicalTS),
		},
		{
			MessageID: distinctID, ConversationID: conv1,
			SenderName: "Me", SenderNumber: "+15550001111", Body: "ok", TimestampMS: distinctTS,
			Status: "sent", IsFromMe: true, SourcePlatform: "signal", SourceID: "",
		},
		{
			MessageID: "signal:reply-to-distinct", ConversationID: conv1,
			SenderName: "Peer", SenderNumber: "+15551111111", Body: "reply", TimestampMS: canonicalTS + 100,
			ReplyToID: distinctID, Status: "received", SourcePlatform: "signal",
		},
	} {
		if err := store.UpsertMessage(msg); err != nil {
			t.Fatalf("seed %s: %v", msg.MessageID, err)
		}
	}

	if _, err := store.RecordSignalSentSyncMessage(SignalSentSyncParams{
		ConversationID:  conv1,
		TimestampMS:     canonicalTS,
		SentTimestampMS: canonicalTS,
		SenderName:      "Me",
		SenderNumber:    "+15550001111",
		Body:            "ok",
		BodyLocalID:     "signal:local:unrelated-body-local",
	}); err != nil {
		t.Fatalf("RecordSignalSentSyncMessage(conv1): %v", err)
	}
	if distinctAfter, _ := store.GetMessageByID(distinctID); distinctAfter == nil {
		t.Fatal("exact canonical sent-sync swept distinct 2s-earlier same-body provisional row")
	}
	if replyAfter, _ := store.GetMessageByID("signal:reply-to-distinct"); replyAfter == nil || replyAfter.ReplyToID != distinctID {
		t.Fatalf("reply_to_id after canonical sent-sync = %+v, want preserved %q", replyAfter, distinctID)
	}

	// Multi-recipient: scoped ID in conv2 already exists alongside a separate
	// provisional "ok" row within 15s.
	scopedID := signalLocalOutgoingMessageID(conv2, canonicalTS)
	const conv2DistinctID = "signal:local:distinct-send-2"
	if _, _, err := store.ReconcileSignalDesktopMessage(&Message{
		MessageID: scopedID, ConversationID: conv2,
		SenderName: "Me", SenderNumber: "+15550001111", Body: "ok", TimestampMS: canonicalTS,
		Status: "sent", IsFromMe: true, SourcePlatform: "signal", SourceID: strings.TrimPrefix(scopedID, "signal:"),
	}, true, &SignalSyncState{SentAtVerified: true, BodySynthesizedKnown: true},
		func(existing, canonical *Message, existingState, canonicalState, state *SignalSyncState, hasMessage func(string) bool) (bool, string, *SignalSyncState) {
			return true, "", state
		},
	); err != nil {
		t.Fatalf("seed %s: %v", scopedID, err)
	}
	if err := store.UpsertMessage(&Message{
		MessageID: conv2DistinctID, ConversationID: conv2,
		SenderName: "Me", SenderNumber: "+15550001111", Body: "ok", TimestampMS: distinctTS,
		Status: "sent", IsFromMe: true, SourcePlatform: "signal", SourceID: "",
	}); err != nil {
		t.Fatalf("seed %s: %v", conv2DistinctID, err)
	}
	if _, err := store.RecordSignalSentSyncMessage(SignalSentSyncParams{
		ConversationID:  conv2,
		TimestampMS:     canonicalTS,
		SentTimestampMS: canonicalTS,
		SenderName:      "Me",
		SenderNumber:    "+15550001111",
		Body:            "ok",
		BodyLocalID:     "signal:local:unrelated-body-local-2",
	}); err != nil {
		t.Fatalf("RecordSignalSentSyncMessage(conv2): %v", err)
	}
	if distinctAfter, _ := store.GetMessageByID(conv2DistinctID); distinctAfter == nil {
		t.Fatal("scoped multi-recipient sent-sync swept distinct 2s-earlier same-body provisional row")
	}
}

func TestFoldLocalSignalIntoCanonicalPreservesEditedBodyAndConversationLastTS(t *testing.T) {
	store := newTestStore(t)

	const conv1 = "signal:+15553330001"
	const conv2 = "signal:+15553330002"
	const ts1 = int64(1700000110000)
	const ts2 = int64(1700000120000)
	const newerActivityTS = ts2 + 50000

	if err := store.UpsertConversation(&Conversation{
		ConversationID: conv1, Name: conv1, LastMessageTS: ts1, SourcePlatform: "signal",
	}); err != nil {
		t.Fatalf("UpsertConversation(conv1): %v", err)
	}
	if err := store.UpsertConversation(&Conversation{
		ConversationID: conv2, Name: conv2, LastMessageTS: newerActivityTS, SourcePlatform: "signal",
	}); err != nil {
		t.Fatalf("UpsertConversation(conv2): %v", err)
	}

	// Case 1: Desktop imported + edited signal:local:<ts1> (EditCount=1, Body="edited B")
	// before delayed v2 projection calls RecordOutgoingMessage with "original A".
	localID := signalLocalOutgoingMessageID(conv1, ts1)
	if _, _, err := store.ReconcileSignalDesktopMessage(&Message{
		MessageID: localID, ConversationID: conv1, SenderName: "Me", SenderNumber: "+15550001111",
		Body: "edited B", TimestampMS: ts1, Status: "sent", IsFromMe: true,
		SourcePlatform: "signal", SourceID: strings.TrimPrefix(localID, "signal:"),
	}, true, &SignalSyncState{
		EditCount:            1,
		SentAtVerified:       true,
		BodySynthesizedKnown: true,
	}, func(existing, canonical *Message, existingState, canonicalState, state *SignalSyncState, hasMessage func(string) bool) (bool, string, *SignalSyncState) {
		return true, "", state
	}); err != nil {
		t.Fatalf("seed edited local row: %v", err)
	}

	canonicalID := fmt.Sprintf("signal:%d", ts1)
	if err := store.RecordOutgoingMessage(&Message{
		MessageID: canonicalID, ConversationID: conv1, SenderName: "Me", SenderNumber: "+15550001111",
		Body: "original A", TimestampMS: ts1, Status: "sent", IsFromMe: true,
		SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", ts1),
	}, ""); err != nil {
		t.Fatalf("RecordOutgoingMessage(delayed fold): %v", err)
	}
	got, err := store.GetMessageByID(canonicalID)
	if err != nil || got == nil || got.Body != "edited B" {
		t.Fatalf("canonical after delayed fold = %+v, %v; want edited B preserved", got, err)
	}

	// Case 2: Existing canonical already has a live edit ("live edited C") and conv2 already
	// has newer LastMessageTS; delayed RecordOutgoingMessage must keep the edit and never move LastMessageTS backward.
	canonical2ID := fmt.Sprintf("signal:%d", ts2)
	if err := store.UpsertMessage(&Message{
		MessageID: canonical2ID, ConversationID: conv2, SenderName: "Me", SenderNumber: "+15550001111",
		Body: "original A", TimestampMS: ts2, Status: "sent", IsFromMe: true,
		SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", ts2),
	}); err != nil {
		t.Fatalf("seed conv2 msg: %v", err)
	}
	if err := store.UpdateSignalEditedMessage(&Message{
		MessageID: canonical2ID, ConversationID: conv2, SenderName: "Me", SenderNumber: "+15550001111",
		Body: "live edited C", TimestampMS: ts2, Status: "sent", IsFromMe: true,
		SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", ts2),
	}, ts2+2000); err != nil {
		t.Fatalf("UpdateSignalEditedMessage: %v", err)
	}
	if err := store.RecordOutgoingMessage(&Message{
		MessageID: canonical2ID, ConversationID: conv2, SenderName: "Me", SenderNumber: "+15550001111",
		Body: "original A", TimestampMS: ts2, Status: "sent", IsFromMe: true,
		SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", ts2),
	}, ""); err != nil {
		t.Fatalf("RecordOutgoingMessage(delayed over edited canonical): %v", err)
	}
	got2, _ := store.GetMessageByID(canonical2ID)
	if got2.Body != "live edited C" {
		t.Fatalf("canonical2 Body = %q, want live edited C", got2.Body)
	}
	convo2After, _ := store.GetConversation(conv2)
	if convo2After.LastMessageTS != newerActivityTS {
		t.Fatalf("conv2 LastMessageTS = %d, want preserved newer %d (must not move backward)", convo2After.LastMessageTS, newerActivityTS)
	}
}

func TestPreUpgradeSentAtZeroLocalRowSurvivesStartupDedupeAndCanonicalFold(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "messages.db")
	store, err := New(dbPath)
	if err != nil {
		t.Fatalf("New(): %v", err)
	}

	const conv = "signal:+15554440001"
	const sharedTS = int64(1700000130000)
	if err := store.UpsertConversation(&Conversation{
		ConversationID: conv, Name: "Peer", LastMessageTS: sharedTS, SourcePlatform: "signal",
	}); err != nil {
		t.Fatalf("UpsertConversation: %v", err)
	}

	// Simulate a pre-upgrade SentAt=0 Desktop outgoing row stored directly as signal:local:<sha1>
	// with SourceID "local:..." and NO signal_sync_state row (sent_at_verified=0), carrying longer
	// body and reactions so naive startup dedupe would have deleted the canonical message.
	legacyLocalID := signalLocalOutgoingMessageID(conv, sharedTS)
	if err := store.UpsertMessage(&Message{
		MessageID:      legacyLocalID,
		ConversationID: conv,
		SenderName:     "Me",
		SenderNumber:   "+15550001111",
		Body:           "pre-upgrade received-only outgoing message with much longer body",
		TimestampMS:    sharedTS,
		Status:         "sent",
		IsFromMe:       true,
		Reactions:      `[{"emoji":"👍","count":1}]`,
		SourcePlatform: "signal",
		SourceID:       strings.TrimPrefix(legacyLocalID, "signal:"),
	}); err != nil {
		t.Fatalf("seed legacy unverified local row: %v", err)
	}

	canonicalID := fmt.Sprintf("signal:%d", sharedTS)
	if err := store.RecordOutgoingMessage(&Message{
		MessageID:      canonicalID,
		ConversationID: conv,
		SenderName:     "Me",
		SenderNumber:   "+15550001111",
		Body:           "short",
		TimestampMS:    sharedTS,
		Status:         "sent",
		IsFromMe:       true,
		SourcePlatform: "signal",
		SourceID:       fmt.Sprintf("%d", sharedTS),
	}, ""); err != nil {
		t.Fatalf("RecordOutgoingMessage(canonical): %v", err)
	}

	if err := store.Close(); err != nil {
		t.Fatalf("Close(): %v", err)
	}
	reopened, err := New(dbPath)
	if err != nil {
		t.Fatalf("reopen New(): %v", err)
	}
	defer reopened.Close()

	rows, err := reopened.GetMessagesByConversation(conv, 10)
	if err != nil {
		t.Fatalf("GetMessagesByConversation: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("rows after canonical send + startup dedupe = %d (%+v), want both canonical and unverified pre-upgrade rows kept", len(rows), rows)
	}
}

func TestApplySignalEditAtomicDuringConcurrentFold(t *testing.T) {
	store := newTestStore(t)

	const conv = "signal:+15555550001"
	const targetTS = int64(1700000140000)
	if err := store.UpsertConversation(&Conversation{
		ConversationID: conv, Name: "Peer", LastMessageTS: targetTS, SourcePlatform: "signal",
	}); err != nil {
		t.Fatalf("UpsertConversation: %v", err)
	}

	localID := signalLocalOutgoingMessageID(conv, targetTS)
	if _, _, err := store.ReconcileSignalDesktopMessage(&Message{
		MessageID:      localID,
		ConversationID: conv,
		SenderName:     "Me",
		SenderNumber:   "+15550001111",
		Body:           "initial body",
		TimestampMS:    targetTS,
		Status:         "sent",
		IsFromMe:       true,
		SourcePlatform: "signal",
		SourceID:       strings.TrimPrefix(localID, "signal:"),
	}, true, &SignalSyncState{SentAtVerified: true, BodySynthesizedKnown: true},
		func(existing, canonical *Message, existingState, canonicalState, state *SignalSyncState, hasMessage func(string) bool) (bool, string, *SignalSyncState) {
			return true, "", state
		},
	); err != nil {
		t.Fatalf("seed local row: %v", err)
	}

	canonicalID := fmt.Sprintf("signal:%d", targetTS)
	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)

	var foldErr, editErr error
	go func() {
		defer wg.Done()
		<-start
		foldErr = store.RecordOutgoingMessage(&Message{
			MessageID:      canonicalID,
			ConversationID: conv,
			SenderName:     "Me",
			SenderNumber:   "+15550001111",
			Body:           "initial body",
			TimestampMS:    targetTS,
			Status:         "sent",
			IsFromMe:       true,
			SourcePlatform: "signal",
			SourceID:       fmt.Sprintf("%d", targetTS),
		}, "")
	}()
	go func() {
		defer wg.Done()
		<-start
		_, editErr = store.ApplySignalEdit(SignalEditParams{
			ConversationID:  conv,
			TargetTimestamp: targetTS,
			TargetAuthor:    "+15550001111",
			Body:            "edited concurrently",
			EditedAtMS:      targetTS + 1000,
			WindowMS:        5000,
			AddressesMatch:  func(a, b string) bool { return a == b },
		})
	}()
	close(start)
	wg.Wait()

	if foldErr != nil || editErr != nil {
		t.Fatalf("concurrent fold/edit errors: fold=%v edit=%v", foldErr, editErr)
	}
	rows, err := store.GetMessagesByConversation(conv, 10)
	if err != nil {
		t.Fatalf("GetMessagesByConversation: %v", err)
	}
	if len(rows) != 1 || rows[0].MessageID != canonicalID || rows[0].Body != "edited concurrently" {
		t.Fatalf("rows after concurrent fold + edit = %+v, want single canonical row with edited body", rows)
	}
}

func TestSignalRound4Regressions(t *testing.T) {
	t.Run("unverified signal:local row with matching body and edit metadata never folds or deletes", func(t *testing.T) {
		store := newTestStore(t)

		const conv = "signal:+15556660001"
		const ts = int64(1700000310000)
		if err := store.UpsertConversation(&Conversation{
			ConversationID: conv, Name: "Peer", LastMessageTS: ts, SourcePlatform: "signal",
		}); err != nil {
			t.Fatalf("UpsertConversation: %v", err)
		}

		// Legacy receive-time-keyed signal:local row with matching body "ok" and live edit
		// metadata, but SentAtVerified = false.
		localID := signalLocalOutgoingMessageID(conv, ts)
		if err := store.UpsertMessage(&Message{
			MessageID: localID, ConversationID: conv, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "initial", TimestampMS: ts, Status: "sent", IsFromMe: true,
			SourcePlatform: "signal", SourceID: strings.TrimPrefix(localID, "signal:"),
		}); err != nil {
			t.Fatalf("UpsertMessage(local): %v", err)
		}
		if _, err := store.ApplySignalEdit(SignalEditParams{
			ConversationID: conv, TargetTimestamp: ts, TargetAuthor: "+15550001111",
			Body: "ok", EditedAtMS: ts + 500, WindowMS: 1000,
			AddressesMatch: func(a, b string) bool { return a == b },
		}); err != nil {
			t.Fatalf("ApplySignalEdit(local): %v", err)
		}
		if err := store.UpsertMessage(&Message{
			MessageID: "signal:reply-unverified", ConversationID: conv, SenderName: "Peer",
			Body: "reply", TimestampMS: ts + 100, ReplyToID: localID, SourcePlatform: "signal",
		}); err != nil {
			t.Fatalf("UpsertMessage(reply): %v", err)
		}

		canonicalID := fmt.Sprintf("signal:%d", ts)
		if err := store.RecordOutgoingMessage(&Message{
			MessageID: canonicalID, ConversationID: conv, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "ok", TimestampMS: ts, Status: "sent", IsFromMe: true,
			SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", ts),
		}, ""); err != nil {
			t.Fatalf("RecordOutgoingMessage: %v", err)
		}
		if gotLocal, _ := store.GetMessageByID(localID); gotLocal == nil || gotLocal.Body != "ok" {
			t.Fatalf("unverified edited same-body local row lost/modified: %+v", gotLocal)
		}
		if gotReply, _ := store.GetMessageByID("signal:reply-unverified"); gotReply == nil || gotReply.ReplyToID != localID {
			t.Fatalf("reply to unverified local row retargeted: %+v", gotReply)
		}

		// Sent sync replay against an unverified body-hashed local: row must also leave it intact.
		const ts2 = int64(1700000315000)
		const bodyLocalID = "signal:local:legacy-body-hashed-ok"
		if err := store.UpsertMessage(&Message{
			MessageID: bodyLocalID, ConversationID: conv, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "ok", TimestampMS: ts2, Status: "sent", IsFromMe: true,
			SourcePlatform: "signal", SourceID: strings.TrimPrefix(bodyLocalID, "signal:"),
		}); err != nil {
			t.Fatalf("UpsertMessage(bodyLocal): %v", err)
		}
		if _, err := store.RecordSignalSentSyncMessage(SignalSentSyncParams{
			ConversationID: conv, TimestampMS: ts2, SentTimestampMS: ts2,
			SenderName: "Me", SenderNumber: "+15550001111", Body: "ok",
			BodyLocalID: bodyLocalID,
		}); err != nil {
			t.Fatalf("RecordSignalSentSyncMessage: %v", err)
		}
		if gotBodyLocal, _ := store.GetMessageByID(bodyLocalID); gotBodyLocal == nil {
			t.Fatal("unverified BodyLocalID with SourceID local: was folded/deleted by sent sync")
		}
	})

	t.Run("pre-upgrade literal [Photo] protected on sent replay while known placeholder upgrades", func(t *testing.T) {
		store := newTestStore(t)

		const conv = "signal:+15556660002"
		const literalTS = int64(1700000320000)
		const placeholderTS = int64(1700000325000)
		if err := store.UpsertConversation(&Conversation{
			ConversationID: conv, Name: "Peer", LastMessageTS: placeholderTS, SourcePlatform: "signal",
		}); err != nil {
			t.Fatalf("UpsertConversation: %v", err)
		}

		literalID := fmt.Sprintf("signal:%d", literalTS)
		placeholderID := fmt.Sprintf("signal:%d", placeholderTS)
		for _, m := range []*Message{
			{
				MessageID: literalID, ConversationID: conv, SenderName: "Me", SenderNumber: "+15550001111",
				Body: "[Photo]", TimestampMS: literalTS, Status: "sent", IsFromMe: true,
				MediaID: "signalatt:att-literal", MimeType: "image/jpeg",
				SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", literalTS),
			},
			{
				MessageID: placeholderID, ConversationID: conv, SenderName: "Me", SenderNumber: "+15550001111",
				Body: "[Photo]", TimestampMS: placeholderTS, Status: "sent", IsFromMe: true,
				MediaID: "signalatt:att-synth", MimeType: "image/jpeg",
				SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", placeholderTS),
			},
		} {
			if err := store.UpsertMessage(m); err != nil {
				t.Fatalf("seed %s: %v", m.MessageID, err)
			}
		}
		// Mark only placeholderID as explicitly synthesized; literalID retains unknown pre-upgrade provenance.
		if err := store.SetSignalBodySynthesized(placeholderID, true); err != nil {
			t.Fatalf("SetSignalBodySynthesized: %v", err)
		}

		isPlaceholder := func(body, mediaID, mimeType string) bool {
			return strings.TrimSpace(body) == "[Photo]" && (mediaID != "" || mimeType != "")
		}
		if _, err := store.RecordSignalSentSyncMessage(SignalSentSyncParams{
			ConversationID: conv, TimestampMS: literalTS, SentTimestampMS: literalTS,
			SenderName: "Me", SenderNumber: "+15550001111", Body: "newer text",
			MediaID: "signalatt:att-literal", MimeType: "image/jpeg",
			IsPlaceholderBody: isPlaceholder,
		}); err != nil {
			t.Fatalf("RecordSignalSentSyncMessage(literal): %v", err)
		}
		gotLiteral, _ := store.GetMessageByID(literalID)
		if gotLiteral == nil || gotLiteral.Body != "[Photo]" {
			t.Fatalf("pre-upgrade [Photo] overwritten = %+v, want [Photo] preserved", gotLiteral)
		}

		if _, err := store.RecordSignalSentSyncMessage(SignalSentSyncParams{
			ConversationID: conv, TimestampMS: placeholderTS, SentTimestampMS: placeholderTS,
			SenderName: "Me", SenderNumber: "+15550001111", Body: "real caption",
			MediaID: "signalatt:att-synth", MimeType: "image/jpeg",
			IsPlaceholderBody: isPlaceholder,
		}); err != nil {
			t.Fatalf("RecordSignalSentSyncMessage(synth): %v", err)
		}
		gotSynth, _ := store.GetMessageByID(placeholderID)
		if gotSynth == nil || gotSynth.Body != "real caption" {
			t.Fatalf("known synthesized [Photo] = %+v, want upgraded real caption", gotSynth)
		}
	})

	t.Run("multi-recipient replay with occupied unverified scopedLocalID preserves it and distinct empty-SourceID send", func(t *testing.T) {
		store := newTestStore(t)

		const conv1 = "signal:+15556660011"
		const conv2 = "signal:+15556660012"
		const sentTS = int64(1700000330000)
		for _, c := range []string{conv1, conv2} {
			if err := store.UpsertConversation(&Conversation{
				ConversationID: c, Name: c, LastMessageTS: sentTS, SourcePlatform: "signal",
			}); err != nil {
				t.Fatalf("UpsertConversation(%s): %v", c, err)
			}
		}

		if err := store.UpsertMessage(&Message{
			MessageID: fmt.Sprintf("signal:%d", sentTS), ConversationID: conv1,
			SenderName: "Me", SenderNumber: "+15550001111", Body: "ok", TimestampMS: sentTS,
			Status: "sent", IsFromMe: true, SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", sentTS),
		}); err != nil {
			t.Fatalf("seed conv1 canonical: %v", err)
		}

		occupiedScopedID := signalLocalOutgoingMessageID(conv2, sentTS)
		const distinctID = "signal:local:distinct-multi-send"
		for _, m := range []*Message{
			{
				MessageID: occupiedScopedID, ConversationID: conv2,
				SenderName: "Me", SenderNumber: "+15550001111", Body: "unverified received-only",
				TimestampMS: sentTS, Status: "sent", IsFromMe: true,
				SourcePlatform: "signal", SourceID: strings.TrimPrefix(occupiedScopedID, "signal:"),
			},
			{
				MessageID: distinctID, ConversationID: conv2,
				SenderName: "Me", SenderNumber: "+15550001111", Body: "ok",
				TimestampMS: sentTS - 2000, Status: "sent", IsFromMe: true,
				SourcePlatform: "signal", SourceID: "",
			},
			{
				MessageID: "signal:reply-distinct-multi", ConversationID: conv2,
				SenderName: "Peer", Body: "reply", TimestampMS: sentTS + 100,
				ReplyToID: distinctID, SourcePlatform: "signal",
			},
		} {
			if err := store.UpsertMessage(m); err != nil {
				t.Fatalf("seed %s: %v", m.MessageID, err)
			}
		}

		res1, err := store.RecordSignalSentSyncMessage(SignalSentSyncParams{
			ConversationID: conv2, TimestampMS: sentTS, SentTimestampMS: sentTS,
			SenderName: "Me", SenderNumber: "+15550001111", Body: "ok",
			BodyLocalID: "signal:local:body-hashed-unused",
		})
		if err != nil {
			t.Fatalf("RecordSignalSentSyncMessage(conv2 first): %v", err)
		}
		wantVerifiedID := signalVerifiedOutgoingMessageID(conv2, sentTS)
		if res1.Message == nil || res1.Message.MessageID != wantVerifiedID {
			t.Fatalf("multi-recipient MessageID = %+v, want %q", res1.Message, wantVerifiedID)
		}
		if gotOccupied, _ := store.GetMessageByID(occupiedScopedID); gotOccupied == nil || gotOccupied.Body != "unverified received-only" {
			t.Fatalf("occupied unverified scopedLocalID overwritten = %+v", gotOccupied)
		}
		if gotDistinct, _ := store.GetMessageByID(distinctID); gotDistinct == nil {
			t.Fatal("distinct empty-SourceID send deleted when scopedLocalID was occupied")
		}
		if gotReply, _ := store.GetMessageByID("signal:reply-distinct-multi"); gotReply == nil || gotReply.ReplyToID != distinctID {
			t.Fatalf("reply to distinct send retargeted = %+v", gotReply)
		}

		// Replay via RecordOutgoingMessage for conv2 must update wantVerifiedID idempotently.
		if err := store.RecordOutgoingMessage(&Message{
			MessageID: fmt.Sprintf("signal:%d", sentTS), ConversationID: conv2,
			SenderName: "Me", SenderNumber: "+15550001111", Body: "ok", TimestampMS: sentTS,
			Status: "delivered", IsFromMe: true, SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", sentTS),
		}, ""); err != nil {
			t.Fatalf("RecordOutgoingMessage(conv2): %v", err)
		}
		rows, _ := store.GetMessagesByConversation(conv2, 20)
		if len(rows) != 4 {
			t.Fatalf("conv2 rows after multi-recipient replay = %d (%+v), want 4 (occupied, distinct, reply, verifiedSent)", len(rows), rows)
		}
		if gotVerified, _ := store.GetMessageByID(wantVerifiedID); gotVerified == nil || gotVerified.Status != "delivered" {
			t.Fatalf("verified multi-recipient row after RecordOutgoingMessage = %+v", gotVerified)
		}
	})

	t.Run("verified captionless Desktop [Photo] folds immediately on delayed v2 projection", func(t *testing.T) {
		store := newTestStore(t)

		const conv = "signal:+15556660003"
		const sentTS = int64(1700000340000)
		if err := store.UpsertConversation(&Conversation{
			ConversationID: conv, Name: "Peer", LastMessageTS: sentTS, SourcePlatform: "signal",
		}); err != nil {
			t.Fatalf("UpsertConversation: %v", err)
		}

		localID := signalLocalOutgoingMessageID(conv, sentTS)
		if _, _, err := store.ReconcileSignalDesktopMessage(&Message{
			MessageID: localID, ConversationID: conv, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "[Photo]", TimestampMS: sentTS, Status: "sent", IsFromMe: true,
			MediaID: "signallocal:/tmp/desktop-photo.jpg", MimeType: "image/jpeg",
			SourcePlatform: "signal", SourceID: strings.TrimPrefix(localID, "signal:"),
		}, true, &SignalSyncState{
			SentAtVerified:       true,
			BodySynthesized:      true,
			BodySynthesizedKnown: true,
		}, func(existing, canonical *Message, existingState, canonicalState, state *SignalSyncState, hasMessage func(string) bool) (bool, string, *SignalSyncState) {
			return true, "", state
		}); err != nil {
			t.Fatalf("seed verified captionless Desktop row: %v", err)
		}

		// Delayed v2wire projection projects empty caption "" with v2blob media ref.
		canonicalID := fmt.Sprintf("signal:%d", sentTS)
		if err := store.RecordOutgoingMessage(&Message{
			MessageID: canonicalID, ConversationID: conv, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "", TimestampMS: sentTS, Status: "sent", IsFromMe: true,
			MediaID: "v2blob:blobhash123", MimeType: "image/jpeg",
			SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", sentTS),
		}, ""); err != nil {
			t.Fatalf("RecordOutgoingMessage(v2 captionless): %v", err)
		}

		rows, _ := store.GetMessagesByConversation(conv, 10)
		if len(rows) != 1 || rows[0].MessageID != canonicalID || rows[0].Body != "[Photo]" || rows[0].MediaID != "v2blob:blobhash123" {
			t.Fatalf("rows after verified captionless fold = %+v, want single canonical row preserving [Photo] and v2blob", rows)
		}
	})

	t.Run("deleteMessages cleans up signal_sync_state rows", func(t *testing.T) {
		store := newTestStore(t)

		const conv1 = "signal:+15556660021"
		const conv2 = "signal:+15556660022"
		for _, c := range []string{conv1, conv2} {
			if err := store.UpsertConversation(&Conversation{
				ConversationID: c, Name: c, LastMessageTS: 1700000350000, SourcePlatform: "signal",
			}); err != nil {
				t.Fatalf("UpsertConversation(%s): %v", c, err)
			}
		}
		for _, id := range []string{"signal:1700000350001", "signal:1700000350002"} {
			conv := conv1
			if strings.HasSuffix(id, "2") {
				conv = conv2
			}
			if err := store.UpsertMessage(&Message{
				MessageID: id, ConversationID: conv, SenderName: "Me",
				Body: "hi", TimestampMS: 1700000350001, Status: "sent", IsFromMe: true, SourcePlatform: "signal",
			}); err != nil {
				t.Fatalf("UpsertMessage(%s): %v", id, err)
			}
			if err := store.SetSignalBodySynthesized(id, false); err != nil {
				t.Fatalf("SetSignalBodySynthesized(%s): %v", id, err)
			}
		}

		if err := store.DeleteMessageByID("signal:1700000350001"); err != nil {
			t.Fatalf("DeleteMessageByID: %v", err)
		}
		var count int
		if err := store.db.QueryRow(`SELECT count(*) FROM signal_sync_state`).Scan(&count); err != nil {
			t.Fatalf("count signal_sync_state after DeleteMessageByID: %v", err)
		}
		if count != 1 {
			t.Fatalf("signal_sync_state count after DeleteMessageByID = %d, want 1", count)
		}

		if err := store.DeleteConversation(conv2); err != nil {
			t.Fatalf("DeleteConversation: %v", err)
		}
		if err := store.db.QueryRow(`SELECT count(*) FROM signal_sync_state`).Scan(&count); err != nil {
			t.Fatalf("count signal_sync_state after DeleteConversation: %v", err)
		}
		if count != 0 {
			t.Fatalf("signal_sync_state count after DeleteConversation = %d, want 0", count)
		}
	})
}

func TestSignalRound5Regressions(t *testing.T) {
	t.Run("startup dedupe deletes verified signal:local duplicate from messages, search, and sync state", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "messages.db")
		store, err := New(dbPath)
		if err != nil {
			t.Fatalf("New(): %v", err)
		}

		const conv = "signal:+15557770001"
		const ts = int64(1700000400000)
		if err := store.UpsertConversation(&Conversation{
			ConversationID: conv, Name: "Peer", LastMessageTS: ts, SourcePlatform: "signal",
		}); err != nil {
			t.Fatalf("UpsertConversation: %v", err)
		}

		canonID := fmt.Sprintf("signal:%d", ts)
		localID := signalLocalOutgoingMessageID(conv, ts)
		for _, m := range []*Message{
			{
				MessageID: canonID, ConversationID: conv, SenderName: "Me", SenderNumber: "+15550001111",
				Body: "longer verified canonical duplicate", TimestampMS: ts, Status: "sent", IsFromMe: true,
				SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", ts),
			},
			{
				MessageID: localID, ConversationID: conv, SenderName: "Me", SenderNumber: "+15550001111",
				Body: "unique_local_duplicate_token", TimestampMS: ts, Status: "sent", IsFromMe: true,
				SourcePlatform: "signal", SourceID: strings.TrimPrefix(localID, "signal:"),
			},
		} {
			if err := store.UpsertMessage(m); err != nil {
				t.Fatalf("UpsertMessage(%s): %v", m.MessageID, err)
			}
		}
		if _, err := store.db.Exec(
			`INSERT INTO signal_sync_state (message_id, sent_at_verified) VALUES (?, 1)`,
			localID,
		); err != nil {
			t.Fatalf("seed verified sync state: %v", err)
		}
		if err := store.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		reopened, err := New(dbPath)
		if err != nil {
			t.Fatalf("reopen New(): %v", err)
		}
		defer reopened.Close()

		rows, err := reopened.GetMessagesByConversation(conv, 10)
		if err != nil || len(rows) != 1 || rows[0].MessageID != canonID {
			t.Fatalf("rows after startup dedupe = %+v, %v; want single canonical %q", rows, err, canonID)
		}
		var stateCount int
		if err := reopened.db.QueryRow(`SELECT count(*) FROM signal_sync_state WHERE message_id = ?`, localID).Scan(&stateCount); err != nil {
			t.Fatalf("count signal_sync_state: %v", err)
		}
		if stateCount != 0 {
			t.Fatalf("stale signal_sync_state survived startup dedupe: %d", stateCount)
		}
		if searchHits, err := reopened.SearchMessages("unique_local_duplicate_token", "", 10); err != nil || len(searchHits) != 0 {
			t.Fatalf("deleted duplicate still searchable: %+v, %v", searchHits, err)
		}
	})

	t.Run("delayed projection folds verified signal:sent row without duplicating", func(t *testing.T) {
		store := newTestStore(t)

		const conv = "signal:+15557770002"
		const ts = int64(1700000410000)
		if err := store.UpsertConversation(&Conversation{
			ConversationID: conv, Name: "Peer", LastMessageTS: ts, SourcePlatform: "signal",
		}); err != nil {
			t.Fatalf("UpsertConversation: %v", err)
		}

		// Legacy unverified row occupies signal:local:, so verified Desktop import promotes onto signal:sent:.
		legacyID := signalLocalOutgoingMessageID(conv, ts)
		if err := store.UpsertMessage(&Message{
			MessageID: legacyID, ConversationID: conv, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "legacy received-only", TimestampMS: ts, Status: "sent", IsFromMe: true,
			SourcePlatform: "signal", SourceID: strings.TrimPrefix(legacyID, "signal:"),
		}); err != nil {
			t.Fatalf("seed legacy row: %v", err)
		}
		if _, _, err := store.ReconcileSignalDesktopMessage(&Message{
			MessageID: legacyID, ConversationID: conv, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "[Photo]", TimestampMS: ts, Status: "sent", IsFromMe: true,
			MediaID: "signallocal:/tmp/promoted.jpg", MimeType: "image/jpeg",
			SourcePlatform: "signal", SourceID: strings.TrimPrefix(legacyID, "signal:"),
		}, true, &SignalSyncState{
			SentAtVerified: true, BodySynthesized: true, BodySynthesizedKnown: true,
		}, func(existing, canonical *Message, existingState, canonicalState, state *SignalSyncState, hasMessage func(string) bool) (bool, string, *SignalSyncState) {
			return true, "", state
		}); err != nil {
			t.Fatalf("ReconcileSignalDesktopMessage(promoted): %v", err)
		}
		verifiedID := signalVerifiedOutgoingMessageID(conv, ts)
		if gotPromoted, _ := store.GetMessageByID(verifiedID); gotPromoted == nil {
			t.Fatalf("expected promoted row at %q", verifiedID)
		}

		// Delayed v2wire projection now lands at signal:<ts> with empty caption.
		canonicalID := fmt.Sprintf("signal:%d", ts)
		if err := store.RecordOutgoingMessage(&Message{
			MessageID: canonicalID, ConversationID: conv, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "", TimestampMS: ts, Status: "sent", IsFromMe: true,
			MediaID: "v2blob:hash-promoted", MimeType: "image/jpeg",
			SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", ts),
		}, ""); err != nil {
			t.Fatalf("RecordOutgoingMessage: %v", err)
		}

		if gone, _ := store.GetMessageByID(verifiedID); gone != nil {
			t.Fatalf("signal:sent row duplicated canonical after delayed projection: %+v", gone)
		}
		gotLegacy, _ := store.GetMessageByID(legacyID)
		if gotLegacy == nil || gotLegacy.Body != "legacy received-only" {
			t.Fatalf("legacy unverified row damaged: %+v", gotLegacy)
		}
		gotCanon, _ := store.GetMessageByID(canonicalID)
		if gotCanon == nil || gotCanon.Body != "[Photo]" || gotCanon.MediaID != "v2blob:hash-promoted" {
			t.Fatalf("canonical after signal:sent fold = %+v, want [Photo] + v2blob", gotCanon)
		}
	})

	t.Run("folding synthesized alias does not taint unknown-provenance canonical [Photo]", func(t *testing.T) {
		store := newTestStore(t)

		const conv = "signal:+15557770003"
		const ts = int64(1700000420000)
		if err := store.UpsertConversation(&Conversation{
			ConversationID: conv, Name: "Peer", LastMessageTS: ts, SourcePlatform: "signal",
		}); err != nil {
			t.Fatalf("UpsertConversation: %v", err)
		}

		aliasID := signalLocalOutgoingMessageID(conv, ts)
		if _, _, err := store.ReconcileSignalDesktopMessage(&Message{
			MessageID: aliasID, ConversationID: conv, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "[Photo]", TimestampMS: ts, Status: "sent", IsFromMe: true,
			MediaID: "signallocal:/tmp/alias.jpg", MimeType: "image/jpeg",
			SourcePlatform: "signal", SourceID: strings.TrimPrefix(aliasID, "signal:"),
		}, true, &SignalSyncState{
			SentAtVerified: true, BodySynthesized: true, BodySynthesizedKnown: true,
		}, nil); err != nil {
			t.Fatalf("seed verified alias: %v", err)
		}
		var aliasSynth, aliasKnown bool
		if err := store.db.QueryRow(
			`SELECT body_synthesized, body_synthesized_known FROM signal_sync_state WHERE message_id = ?`,
			aliasID,
		).Scan(&aliasSynth, &aliasKnown); err != nil || !aliasSynth || !aliasKnown {
			t.Fatalf("seeded alias sync state = (synth=%v, known=%v), err=%v; want (true, true)", aliasSynth, aliasKnown, err)
		}

		canonID := fmt.Sprintf("signal:%d", ts)
		if err := store.UpsertMessage(&Message{
			MessageID: canonID, ConversationID: conv, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "[Photo]", TimestampMS: ts, Status: "sent", IsFromMe: true,
			MediaID: "signalatt:keep-unknown", MimeType: "image/jpeg",
			SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", ts),
		}); err != nil {
			t.Fatalf("seed canonical: %v", err)
		}

		isPlaceholder := func(body, mediaID, mimeType string) bool {
			return strings.TrimSpace(body) == "[Photo]" && (mediaID != "" || mimeType != "")
		}
		// Replay 1 folds aliasID (BodySynthesized=true) into canonID (unknown provenance).
		if _, err := store.RecordSignalSentSyncMessage(SignalSentSyncParams{
			ConversationID: conv, TimestampMS: ts, SentTimestampMS: ts,
			SenderName: "Me", SenderNumber: "+15550001111", Body: "[Photo]",
			BodyIsPlaceholder: true, MediaID: "signalatt:keep-unknown", MimeType: "image/jpeg",
			IsPlaceholderBody: isPlaceholder,
		}); err != nil {
			t.Fatalf("RecordSignalSentSyncMessage(fold): %v", err)
		}
		// Replay 2 with a non-placeholder caption must still respect canonID's unknown provenance.
		if _, err := store.RecordSignalSentSyncMessage(SignalSentSyncParams{
			ConversationID: conv, TimestampMS: ts, SentTimestampMS: ts,
			SenderName: "Me", SenderNumber: "+15550001111", Body: "should not overwrite",
			MediaID: "signalatt:keep-unknown", MimeType: "image/jpeg",
			IsPlaceholderBody: isPlaceholder,
		}); err != nil {
			t.Fatalf("RecordSignalSentSyncMessage(second): %v", err)
		}
		got, _ := store.GetMessageByID(canonID)
		if got == nil || got.Body != "[Photo]" {
			t.Fatalf("unknown-provenance [Photo] tainted after alias fold = %+v, want [Photo] preserved", got)
		}
	})
}

func TestSignalRound6Regressions(t *testing.T) {
	t.Run("delayed RecordOutgoingMessage fold preserves transcript, merges reactions, repairs dangling reply, and restores unknown provenance", func(t *testing.T) {
		store := newTestStore(t)

		const conv = "signal:+15557770010"
		const ts = int64(1700000510000)
		if err := store.UpsertConversation(&Conversation{
			ConversationID: conv, Name: "Peer", LastMessageTS: ts, SourcePlatform: "signal",
		}); err != nil {
			t.Fatalf("UpsertConversation: %v", err)
		}
		const liveReplyID = "signal:1700000500000"
		if err := store.UpsertMessage(&Message{
			MessageID: liveReplyID, ConversationID: conv, SenderName: "Peer", SenderNumber: "+15557770010",
			Body: "target", TimestampMS: 1700000500000, Status: "received", SourcePlatform: "signal", SourceID: "1700000500000",
		}); err != nil {
			t.Fatalf("seed reply target: %v", err)
		}

		aliasID := signalLocalOutgoingMessageID(conv, ts)
		if _, _, err := store.ReconcileSignalDesktopMessage(&Message{
			MessageID: aliasID, ConversationID: conv, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "[Photo]", TimestampMS: ts, Status: "sent", IsFromMe: true,
			MediaID: "signallocal:/tmp/memo.jpg", MimeType: "image/jpeg",
			Reactions:      `[{"emoji":"👍","count":1,"actors":["+15552220002"]}]`,
			ReplyToID:      liveReplyID,
			SourcePlatform: "signal", SourceID: strings.TrimPrefix(aliasID, "signal:"),
		}, true, &SignalSyncState{
			SentAtVerified: true, BodySynthesized: true, BodySynthesizedKnown: true,
		}, nil); err != nil {
			t.Fatalf("seed verified alias: %v", err)
		}
		model := "whisper-small"
		if err := store.SetMessageTranscript(aliasID, "hello from voice memo", &model); err != nil {
			t.Fatalf("SetMessageTranscript(alias): %v", err)
		}

		canonID := fmt.Sprintf("signal:%d", ts)
		if err := store.RecordOutgoingMessage(&Message{
			MessageID: canonID, ConversationID: conv, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "[Photo]", TimestampMS: ts, Status: "sent", IsFromMe: true,
			MediaID: "v2blob:projected", MimeType: "image/jpeg",
			Reactions:      `[{"emoji":"❤️","count":1,"actors":["+15551110001"]}]`,
			ReplyToID:      "signal:dangling-nonexistent",
			SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", ts),
		}, ""); err != nil {
			t.Fatalf("RecordOutgoingMessage: %v", err)
		}

		if aliasRow, _ := store.GetMessageByID(aliasID); aliasRow != nil {
			t.Fatalf("alias row still present after projection fold: %+v", aliasRow)
		}
		got, err := store.GetMessageByID(canonID)
		if err != nil || got == nil {
			t.Fatalf("GetMessageByID(%s) = %+v, %v", canonID, got, err)
		}
		if got.Transcript != "hello from voice memo" || got.TranscribedAtMS == 0 || got.TranscriptModel != model {
			t.Fatalf("transcript after projection fold = (%q, %d, %q), want (%q, >0, %q)", got.Transcript, got.TranscribedAtMS, got.TranscriptModel, "hello from voice memo", model)
		}
		if got.ReplyToID != liveReplyID {
			t.Fatalf("ReplyToID after projection fold = %q, want %q", got.ReplyToID, liveReplyID)
		}
		if !strings.Contains(got.Reactions, "❤️") || !strings.Contains(got.Reactions, "👍") {
			t.Fatalf("Reactions after projection fold = %q, want both actors merged", got.Reactions)
		}

		// Subsequent sent sync with a caption must still respect canonical's unknown provenance.
		isPlaceholder := func(body, mediaID, mimeType string) bool {
			return strings.TrimSpace(body) == "[Photo]" && (mediaID != "" || mimeType != "")
		}
		if _, err := store.RecordSignalSentSyncMessage(SignalSentSyncParams{
			ConversationID: conv, TimestampMS: ts, SentTimestampMS: ts,
			SenderName: "Me", SenderNumber: "+15550001111", Body: "should not overwrite",
			MediaID: "signalatt:unknown", MimeType: "image/jpeg",
			IsPlaceholderBody: isPlaceholder,
		}); err != nil {
			t.Fatalf("RecordSignalSentSyncMessage: %v", err)
		}
		afterReplay, _ := store.GetMessageByID(canonID)
		if afterReplay == nil || afterReplay.Body != "[Photo]" {
			t.Fatalf("unknown-provenance [Photo] overwritten after RecordOutgoingMessage fold = %+v", afterReplay)
		}
	})

	t.Run("ReconcileSignalDesktopMessage fold preserves transcript onto canonical", func(t *testing.T) {
		store := newTestStore(t)

		const conv = "signal:+15557770011"
		const ts = int64(1700000520000)
		if err := store.UpsertConversation(&Conversation{
			ConversationID: conv, Name: "Peer", LastMessageTS: ts, SourcePlatform: "signal",
		}); err != nil {
			t.Fatalf("UpsertConversation: %v", err)
		}

		localID := signalLocalOutgoingMessageID(conv, ts)
		if _, _, err := store.ReconcileSignalDesktopMessage(&Message{
			MessageID: localID, ConversationID: conv, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "[Audio]", TimestampMS: ts, Status: "sent", IsFromMe: true,
			MediaID: "signallocal:/tmp/voice.m4a", MimeType: "audio/mp4",
			SourcePlatform: "signal", SourceID: strings.TrimPrefix(localID, "signal:"),
		}, true, &SignalSyncState{SentAtVerified: true}, nil); err != nil {
			t.Fatalf("seed local: %v", err)
		}
		model := "whisper-tiny"
		if err := store.SetMessageTranscript(localID, "fold transcript", &model); err != nil {
			t.Fatalf("SetMessageTranscript(local): %v", err)
		}

		canonID := fmt.Sprintf("signal:%d", ts)
		if err := store.UpsertMessage(&Message{
			MessageID: canonID, ConversationID: conv, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "[Audio]", TimestampMS: ts, Status: "sent", IsFromMe: true,
			MediaID: "signalatt:canon-voice", MimeType: "audio/mp4",
			SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", ts),
		}); err != nil {
			t.Fatalf("seed canonical: %v", err)
		}

		desktopMsg := &Message{
			MessageID: localID, ConversationID: conv, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "[Audio]", TimestampMS: ts, Status: "sent", IsFromMe: true,
			MediaID: "signalatt:canon-voice", MimeType: "audio/mp4",
			SourcePlatform: "signal", SourceID: strings.TrimPrefix(localID, "signal:"),
		}
		if _, _, err := store.ReconcileSignalDesktopMessage(desktopMsg, true, &SignalSyncState{SentAtVerified: true}, func(existing, canonical *Message, existingState, canonicalState, state *SignalSyncState, hasMessage func(string) bool) (bool, string, *SignalSyncState) {
			desktopMsg.MessageID = canonical.MessageID
			desktopMsg.SourceID = canonical.SourceID
			return true, existing.MessageID, state
		}); err != nil {
			t.Fatalf("ReconcileSignalDesktopMessage(fold): %v", err)
		}
		got, _ := store.GetMessageByID(canonID)
		if got == nil || got.Transcript != "fold transcript" || got.TranscriptModel != model || got.TranscribedAtMS == 0 {
			t.Fatalf("canonical after Desktop fold = %+v, want transcript preserved", got)
		}
	})

	t.Run("RecordSignalSentSyncMessage fold preserves transcript, merges reactions, and repairs dangling reply", func(t *testing.T) {
		store := newTestStore(t)

		const conv = "signal:+15557770013"
		const ts = int64(1700000540000)
		if err := store.UpsertConversation(&Conversation{
			ConversationID: conv, Name: "Peer", LastMessageTS: ts, SourcePlatform: "signal",
		}); err != nil {
			t.Fatalf("UpsertConversation: %v", err)
		}
		const liveReplyID = "signal:1700000539000"
		if err := store.UpsertMessage(&Message{
			MessageID: liveReplyID, ConversationID: conv, SenderName: "Peer", SenderNumber: "+15557770013",
			Body: "target", TimestampMS: 1700000539000, Status: "received", SourcePlatform: "signal", SourceID: "1700000539000",
		}); err != nil {
			t.Fatalf("seed reply target: %v", err)
		}

		aliasID := signalLocalOutgoingMessageID(conv, ts)
		if _, _, err := store.ReconcileSignalDesktopMessage(&Message{
			MessageID: aliasID, ConversationID: conv, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "voice caption", TimestampMS: ts, Status: "sent", IsFromMe: true,
			MediaID: "signallocal:/tmp/sync-memo.m4a", MimeType: "audio/mp4",
			Reactions:      `[{"emoji":"👍","count":1,"actors":["+15552220002"]}]`,
			ReplyToID:      liveReplyID,
			SourcePlatform: "signal", SourceID: strings.TrimPrefix(aliasID, "signal:"),
		}, true, &SignalSyncState{SentAtVerified: true}, nil); err != nil {
			t.Fatalf("seed verified alias: %v", err)
		}
		model := "whisper-tiny"
		if err := store.SetMessageTranscript(aliasID, "synced memo", &model); err != nil {
			t.Fatalf("SetMessageTranscript(alias): %v", err)
		}

		canonID := fmt.Sprintf("signal:%d", ts)
		if err := store.UpsertMessage(&Message{
			MessageID: canonID, ConversationID: conv, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "voice caption", TimestampMS: ts, Status: "sent", IsFromMe: true,
			MediaID: "v2blob:canon-sync", MimeType: "audio/mp4",
			Reactions:      `[{"emoji":"❤️","count":1,"actors":["+15551110001"]}]`,
			ReplyToID:      "signal:dangling-sync",
			SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", ts),
		}); err != nil {
			t.Fatalf("seed canonical: %v", err)
		}

		if _, err := store.RecordSignalSentSyncMessage(SignalSentSyncParams{
			ConversationID: conv, TimestampMS: ts, SentTimestampMS: ts,
			SenderName: "Me", SenderNumber: "+15550001111", Body: "voice caption",
			MediaID: "signalatt:sync-audio", MimeType: "audio/mp4",
		}); err != nil {
			t.Fatalf("RecordSignalSentSyncMessage: %v", err)
		}
		got, _ := store.GetMessageByID(canonID)
		if got == nil {
			t.Fatalf("canonical %s missing after sent sync", canonID)
		}
		if got.Transcript != "synced memo" || got.TranscriptModel != model || got.TranscribedAtMS == 0 {
			t.Fatalf("transcript after sent sync fold = %+v, want synced memo preserved", got)
		}
		if got.ReplyToID != liveReplyID {
			t.Fatalf("ReplyToID after sent sync fold = %q, want %q", got.ReplyToID, liveReplyID)
		}
		if !strings.Contains(got.Reactions, "❤️") || !strings.Contains(got.Reactions, "👍") {
			t.Fatalf("Reactions after sent sync fold = %q, want both actors merged", got.Reactions)
		}
	})

	t.Run("startup dedupe ignores empty message_id rows consistently", func(t *testing.T) {
		store := newTestStore(t)

		const conv = "signal:+15557770012"
		const ts = int64(1700000530000)
		canonID := fmt.Sprintf("signal:%d", ts)
		for _, m := range []*Message{
			{
				MessageID: "", ConversationID: conv, SenderName: "Me", SenderNumber: "+15550001111",
				Body: "empty id", TimestampMS: ts, Status: "sent", IsFromMe: true,
				SourcePlatform: "signal", SourceID: "",
			},
			{
				MessageID: canonID, ConversationID: conv, SenderName: "Me", SenderNumber: "+15550001111",
				Body: "real", TimestampMS: ts, Status: "sent", IsFromMe: true,
				SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", ts),
			},
		} {
			if err := store.UpsertMessage(m); err != nil {
				t.Fatalf("seed %q: %v", m.MessageID, err)
			}
		}
		if err := store.dedupeSignalMessages(); err != nil {
			t.Fatalf("dedupeSignalMessages(): %v", err)
		}
		if kept, _ := store.GetMessageByID(canonID); kept == nil {
			t.Fatalf("canonical %s unexpectedly deleted because empty message_id ranked ahead", canonID)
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

	// Regression: shortened edited Signal message must outrank an unedited longer Signal Desktop duplicate.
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
	desktopDup := &Message{
		MessageID: "signal:zzzdifferenthash", ConversationID: "signal:+15551234567",
		SenderNumber: "+15550001111", Body: "very long unedited message before shortening",
		TimestampMS: 1700000100000, Status: "sent", IsFromMe: true, SourcePlatform: "signal", SourceID: "zzzdifferenthash",
	}
	dropped, err := store.SignalDuplicateWouldBeDropped(desktopDup)
	if err != nil {
		t.Fatalf("SignalDuplicateWouldBeDropped(): %v", err)
	}
	if !dropped {
		t.Fatal("SignalDuplicateWouldBeDropped(unedited longer desktop dup) = false, want true")
	}
	if err := store.UpsertMessage(desktopDup); err != nil {
		t.Fatalf("insert dup: %v", err)
	}
	if err := store.dedupeSignalMessages(); err != nil {
		t.Fatalf("dedupeSignalMessages(): %v", err)
	}
	kept, err := store.GetMessageByID("signal:1700000100000")
	if err != nil || kept == nil || !kept.Edited || kept.Body != "ok" {
		t.Fatalf("canonical edited row after dedupe = %+v, err=%v; want ok/edited=true", kept, err)
	}
}

func TestSignalRound7Regressions(t *testing.T) {
	t.Run("web-UI EditMessage records Signal sync state and survives projection and sent-sync replay without reverting body or valid ReplyToID", func(t *testing.T) {
		store := newTestStore(t)

		const conv = "signal:+15557770020"
		const ts = int64(1700000610000)
		if err := store.UpsertConversation(&Conversation{
			ConversationID: conv, Name: "Peer", LastMessageTS: ts, SourcePlatform: "signal",
		}); err != nil {
			t.Fatalf("UpsertConversation: %v", err)
		}
		const liveReplyID = "signal:1700000600000"
		if err := store.UpsertMessage(&Message{
			MessageID: liveReplyID, ConversationID: conv, SenderName: "Peer", SenderNumber: "+15557770020",
			Body: "reply target", TimestampMS: 1700000600000, Status: "received", SourcePlatform: "signal", SourceID: "1700000600000",
		}); err != nil {
			t.Fatalf("seed reply target: %v", err)
		}

		canonID := fmt.Sprintf("signal:%d", ts)
		// Initial outbox projection writes "original" with a repaired valid ReplyToID.
		if err := store.RecordOutgoingMessage(&Message{
			MessageID: canonID, ConversationID: conv, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "original", TimestampMS: ts, Status: "sent", IsFromMe: true,
			ReplyToID:      liveReplyID,
			SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", ts),
		}, ""); err != nil {
			t.Fatalf("initial RecordOutgoingMessage: %v", err)
		}
		// Web-UI / bridge edit changes body to "corrected".
		if err := store.EditMessage(canonID, "corrected"); err != nil {
			t.Fatalf("EditMessage: %v", err)
		}
		var editCount int
		var liveEditedAtMS int64
		var verified bool
		if err := store.db.QueryRow(
			`SELECT edit_count, live_edited_at_ms, sent_at_verified FROM signal_sync_state WHERE message_id = ?`,
			canonID,
		).Scan(&editCount, &liveEditedAtMS, &verified); err != nil || editCount != 1 || liveEditedAtMS <= 0 || !verified {
			t.Fatalf("signal_sync_state after EditMessage = (count=%d, editedAt=%d, verified=%v), err=%v", editCount, liveEditedAtMS, verified, err)
		}

		// Outbox replay after restart brings back stale "original" and dangling ReplyToID.
		if err := store.RecordOutgoingMessage(&Message{
			MessageID: canonID, ConversationID: conv, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "original", TimestampMS: ts, Status: "sent", IsFromMe: true,
			ReplyToID:      "signal:dangling-projection",
			SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", ts),
		}, ""); err != nil {
			t.Fatalf("replay RecordOutgoingMessage: %v", err)
		}
		got, _ := store.GetMessageByID(canonID)
		if got == nil || got.Body != "corrected" || !got.Edited || got.ReplyToID != liveReplyID {
			t.Fatalf("after projection replay = %+v, want body=%q edited=true reply=%q", got, "corrected", liveReplyID)
		}

		// Clear sync state edit counters to also verify the Edited && !incomingEdited fallback guard,
		// and replay sent sync with a dangling quote target.
		if _, err := store.db.Exec(`UPDATE signal_sync_state SET edit_count = 0, live_edited_at_ms = 0 WHERE message_id = ?`, canonID); err != nil {
			t.Fatalf("clear sync edit state: %v", err)
		}
		if err := store.RecordOutgoingMessage(&Message{
			MessageID: canonID, ConversationID: conv, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "original", TimestampMS: ts, Status: "sent", IsFromMe: true,
			ReplyToID:      "signal:dangling-projection-2",
			SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", ts),
		}, ""); err != nil {
			t.Fatalf("fallback guard RecordOutgoingMessage: %v", err)
		}
		gotFallback, _ := store.GetMessageByID(canonID)
		if gotFallback == nil || gotFallback.Body != "corrected" || !gotFallback.Edited || gotFallback.ReplyToID != liveReplyID {
			t.Fatalf("fallback Edited guard = %+v, want body=%q edited=true reply=%q", gotFallback, "corrected", liveReplyID)
		}

		if _, err := store.RecordSignalSentSyncMessage(SignalSentSyncParams{
			ConversationID: conv, TimestampMS: ts, SentTimestampMS: ts,
			SenderName: "Me", SenderNumber: "+15550001111", Body: "original",
			ReplyToID: "signal:dangling-sync",
		}); err != nil {
			t.Fatalf("RecordSignalSentSyncMessage: %v", err)
		}
		gotSync, _ := store.GetMessageByID(canonID)
		if gotSync == nil || gotSync.Body != "corrected" || gotSync.ReplyToID != liveReplyID {
			t.Fatalf("after sent-sync replay = %+v, want body=%q reply=%q", gotSync, "corrected", liveReplyID)
		}
	})

	t.Run("RecordSignalSentSyncMessage preserves unattributed excess reaction count and startup dedupe skips whitespace-only message_id", func(t *testing.T) {
		store := newTestStore(t)

		const conv = "signal:+15557770021"
		const ts1 = int64(1700000620000)
		const ts2 = int64(1700000630000)
		if err := store.UpsertConversation(&Conversation{
			ConversationID: conv, Name: "Peer", LastMessageTS: ts2, SourcePlatform: "signal",
		}); err != nil {
			t.Fatalf("UpsertConversation: %v", err)
		}

		canonID1 := fmt.Sprintf("signal:%d", ts1)
		if err := store.UpsertMessage(&Message{
			MessageID: canonID1, ConversationID: conv, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "reacted msg", TimestampMS: ts1, Status: "sent", IsFromMe: true,
			Reactions:      `[{"emoji":"❤️","count":2,"actors":["+15551110001"]}]`,
			SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", ts1),
		}); err != nil {
			t.Fatalf("seed partial-actor reactions: %v", err)
		}
		if _, err := store.RecordSignalSentSyncMessage(SignalSentSyncParams{
			ConversationID: conv, TimestampMS: ts1, SentTimestampMS: ts1,
			SenderName: "Me", SenderNumber: "+15550001111", Body: "reacted msg",
		}); err != nil {
			t.Fatalf("RecordSignalSentSyncMessage(reactions): %v", err)
		}
		gotReact, _ := store.GetMessageByID(canonID1)
		if gotReact == nil || !strings.Contains(gotReact.Reactions, `"count":2`) || !strings.Contains(gotReact.Reactions, "+15551110001") {
			t.Fatalf("reactions count lowered on replay: got %q, want count:2 with +15551110001", gotReact.Reactions)
		}

		wsDup := &Message{
			MessageID: "   ", ConversationID: conv, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "whitespace id", TimestampMS: ts2, Status: "sent", IsFromMe: true,
			SourcePlatform: "signal", SourceID: "   ",
		}
		canonID2 := fmt.Sprintf("signal:%d", ts2)
		if err := store.UpsertMessage(&Message{
			MessageID: canonID2, ConversationID: conv, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "real", TimestampMS: ts2, Status: "sent", IsFromMe: true,
			SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", ts2),
		}); err != nil {
			t.Fatalf("seed canonID2: %v", err)
		}
		predicted, err := store.SignalDuplicateWouldBeDropped(wsDup)
		if err != nil {
			t.Fatalf("SignalDuplicateWouldBeDropped(ws): %v", err)
		}
		if err := store.UpsertMessage(wsDup); err != nil {
			t.Fatalf("seed wsDup: %v", err)
		}
		if err := store.dedupeSignalMessages(); err != nil {
			t.Fatalf("dedupeSignalMessages(): %v", err)
		}
		keptWS, _ := store.GetMessageByID("   ")
		keptCanon, _ := store.GetMessageByID(canonID2)
		if predicted != (keptWS == nil) || keptCanon == nil {
			t.Fatalf("whitespace ID mismatch: predicted=%v keptWS=%+v keptCanon=%+v", predicted, keptWS, keptCanon)
		}

		// Form feeds and Unicode spaces must also be treated identically by both SQL cleanup and Go predictor.
		for _, wsID := range []string{"\f\v", "\u00a0\u2003\u3000"} {
			unicodeWSDup := &Message{
				MessageID: wsID, ConversationID: conv, SenderName: "Me", SenderNumber: "+15550001111",
				Body: "unicode ws", TimestampMS: ts2, Status: "sent", IsFromMe: true,
				SourcePlatform: "signal", SourceID: wsID,
			}
			predUnicode, err := store.SignalDuplicateWouldBeDropped(unicodeWSDup)
			if err != nil {
				t.Fatalf("SignalDuplicateWouldBeDropped(%q): %v", wsID, err)
			}
			if predUnicode {
				t.Fatalf("SignalDuplicateWouldBeDropped(%q) = true, want false", wsID)
			}
			if err := store.UpsertMessage(unicodeWSDup); err != nil {
				t.Fatalf("seed unicodeWSDup: %v", err)
			}
			if err := store.dedupeSignalMessages(); err != nil {
				t.Fatalf("dedupeSignalMessages(unicode): %v", err)
			}
			if gotWS, _ := store.GetMessageByID(wsID); gotWS == nil {
				t.Fatalf("unicode whitespace message_id %q was unexpectedly deleted by dedupe", wsID)
			}
		}
	})

	t.Run("EditMessageWithTimestamp, ApplySignalEdit replay guard, v2-edited projection, and folded ID resolution", func(t *testing.T) {
		store := newTestStore(t)

		const conv = "signal:+15557770022"
		const ts = int64(1700000640000)
		if err := store.UpsertConversation(&Conversation{
			ConversationID: conv, Name: "Peer", LastMessageTS: ts, SourcePlatform: "signal",
		}); err != nil {
			t.Fatalf("UpsertConversation: %v", err)
		}

		canonID := fmt.Sprintf("signal:%d", ts)
		if err := store.RecordOutgoingMessage(&Message{
			MessageID: canonID, ConversationID: conv, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "A", TimestampMS: ts, Status: "sent", IsFromMe: true,
			SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", ts),
		}, ""); err != nil {
			t.Fatalf("RecordOutgoingMessage(A): %v", err)
		}

		// Store Signal's returned edit timestamp rather than local wall time, and skip repeat count bump on same body.
		const editTS = ts + 1234
		if err := store.EditMessageWithTimestamp(canonID, "B", editTS); err != nil {
			t.Fatalf("EditMessageWithTimestamp(B): %v", err)
		}
		if err := store.EditMessageWithTimestamp(canonID, "B", editTS); err != nil {
			t.Fatalf("EditMessageWithTimestamp(repeat B): %v", err)
		}
		// WAL replay of the same ApplySignalEdit must not bump edit_count.
		if _, err := store.ApplySignalEdit(SignalEditParams{
			ConversationID: conv, TargetTimestamp: ts, TargetAuthor: "+15550001111",
			Body: "B", EditedAtMS: editTS, WindowMS: 1000,
			AddressesMatch: func(a, b string) bool { return a == b },
		}); err != nil {
			t.Fatalf("ApplySignalEdit(replay): %v", err)
		}
		// Stale out-of-order edit must be ignored.
		if _, err := store.ApplySignalEdit(SignalEditParams{
			ConversationID: conv, TargetTimestamp: ts, TargetAuthor: "+15550001111",
			Body: "stale", EditedAtMS: editTS - 10, WindowMS: 1000,
			AddressesMatch: func(a, b string) bool { return a == b },
		}); err != nil {
			t.Fatalf("ApplySignalEdit(stale): %v", err)
		}

		var editCount int
		var liveEditedAtMS int64
		if err := store.db.QueryRow(
			`SELECT edit_count, live_edited_at_ms FROM signal_sync_state WHERE message_id = ?`,
			canonID,
		).Scan(&editCount, &liveEditedAtMS); err != nil || editCount != 1 || liveEditedAtMS != editTS {
			t.Fatalf("sync state after repeat/replay = (count=%d, editedAt=%d), err=%v; want (1, %d)", editCount, liveEditedAtMS, err, editTS)
		}

		// v2-primary projector replay carrying Edited=true must advance legacy B -> C.
		if err := store.RecordOutgoingMessage(&Message{
			MessageID: canonID, ConversationID: conv, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "C", TimestampMS: ts, Status: "sent", IsFromMe: true, Edited: true,
			SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", ts),
		}, ""); err != nil {
			t.Fatalf("RecordOutgoingMessage(v2 edit C): %v", err)
		}
		gotC, _ := store.GetMessageByID(canonID)
		if gotC == nil || gotC.Body != "C" || !gotC.Edited {
			t.Fatalf("after v2-edited projection = %+v, want body=C edited=true", gotC)
		}

		// Folded alias ID resolves for lookups and reaction updates while preserving canonical reactions.
		const foldTS = ts + 5000
		foldLocalID := signalLocalOutgoingMessageID(conv, foldTS)
		foldCanonID := fmt.Sprintf("signal:%d", foldTS)
		if _, _, err := store.ReconcileSignalDesktopMessage(&Message{
			MessageID: foldLocalID, ConversationID: conv, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "[Photo]", TimestampMS: foldTS, Status: "sent", IsFromMe: true,
			MediaID: "signallocal:abc", SourcePlatform: "signal", SourceID: strings.TrimPrefix(foldLocalID, "signal:"),
		}, true, &SignalSyncState{SentAtVerified: true}, nil); err != nil {
			t.Fatalf("seed foldLocalID: %v", err)
		}
		if err := store.RecordOutgoingMessage(&Message{
			MessageID: foldCanonID, ConversationID: conv, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "[Photo]", TimestampMS: foldTS, Status: "sent", IsFromMe: true,
			MediaID: "v2blob:xyz", Reactions: `[{"emoji":"❤️","count":1,"actors":["+15559990000"]}]`,
			SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", foldTS),
		}, ""); err != nil {
			t.Fatalf("RecordOutgoingMessage(fold): %v", err)
		}
		resolved, err := store.ResolveSignalMessageByID(foldLocalID)
		if err != nil || resolved == nil || resolved.MessageID != foldCanonID {
			t.Fatalf("ResolveSignalMessageByID(%q) = %+v, %v; want %q", foldLocalID, resolved, err, foldCanonID)
		}
		if err := store.UpdateSignalMessageReactions(foldLocalID, `[{"emoji":"👍","count":1,"actors":["+15550001111"]}]`, "+15550001111", "👍", foldTS+100); err != nil {
			t.Fatalf("UpdateSignalMessageReactions(folded): %v", err)
		}
		gotReacted, _ := store.GetMessageByID(foldCanonID)
		if gotReacted == nil || !strings.Contains(gotReacted.Reactions, "❤️") || !strings.Contains(gotReacted.Reactions, "👍") {
			t.Fatalf("canonical reactions after folded update = %+v, want both ❤️ and 👍", gotReacted)
		}
		// Deleting canonical cleans up folded alias mapping.
		if err := store.DeleteMessageByID(foldCanonID); err != nil {
			t.Fatalf("DeleteMessageByID: %v", err)
		}
		if afterDel, err := store.ResolveSignalMessageByID(foldLocalID); err != nil || afterDel != nil {
			t.Fatalf("ResolveSignalMessageByID after canonical delete = %+v, %v; want nil", afterDel, err)
		}
	})
}

func TestSignalRound10Regressions(t *testing.T) {
	t.Run("startup dedupe copies media, transcript, reactions, reply, and mentions from duplicates before deleting", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "messages.db")
		store, err := New(dbPath)
		if err != nil {
			t.Fatalf("New(): %v", err)
		}

		const conv = "signal:+15558880001"
		const ts = int64(1700000800000)
		const replyTargetID = "signal:1700000790000"
		if err := store.UpsertConversation(&Conversation{
			ConversationID: conv, Name: "Peer", LastMessageTS: ts, SourcePlatform: "signal",
		}); err != nil {
			t.Fatalf("UpsertConversation: %v", err)
		}
		if err := store.UpsertMessage(&Message{
			MessageID: replyTargetID, ConversationID: conv, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "reply target", TimestampMS: 1700000790000, Status: "sent", IsFromMe: true,
			SourcePlatform: "signal", SourceID: "1700000790000",
		}); err != nil {
			t.Fatalf("seed reply target: %v", err)
		}

		// Legacy pre-v0.2.9 body-hashed unedited copy owns the photo, transcript, reaction, reply, and mention.
		oldPhotoID := "signal:legacy-bodyhash-photo"
		if err := store.UpsertMessage(&Message{
			MessageID: oldPhotoID, ConversationID: conv, SenderName: "Peer", SenderNumber: "+15558880001",
			Body: "old caption", TimestampMS: ts, Status: "received", Edited: false,
			MediaID: "signalatt:photo-keep", MimeType: "image/jpeg", DecryptionKey: "dek-keep",
			Reactions:      `[{"emoji":"❤️","count":1,"actors":["+15559990001"]}]`,
			ReplyToID:      replyTargetID,
			MentionsMe:     true,
			SourcePlatform: "signal", SourceID: "legacy-bodyhash-photo",
		}); err != nil {
			t.Fatalf("seed oldPhotoID: %v", err)
		}
		model := "whisper-small"
		if err := store.SetMessageTranscript(oldPhotoID, "photo voice note", &model); err != nil {
			t.Fatalf("SetMessageTranscript: %v", err)
		}

		// Newer edited Desktop copy (encrypted attachment -> no MediaID) ranks first because edited=1.
		newEditedID := "signal:new-hash-edited"
		if err := store.UpsertMessage(&Message{
			MessageID: newEditedID, ConversationID: conv, SenderName: "Peer", SenderNumber: "+15558880001",
			Body: "edited caption", TimestampMS: ts, Status: "received", Edited: true,
			SourcePlatform: "signal", SourceID: "new-hash-edited",
		}); err != nil {
			t.Fatalf("seed newEditedID: %v", err)
		}

		// Reply and scheduled message referencing the soon-to-be-deleted oldPhotoID.
		const followReplyID = "signal:1700000805000"
		if err := store.UpsertMessage(&Message{
			MessageID: followReplyID, ConversationID: conv, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "nice photo", TimestampMS: ts + 5000, Status: "sent", IsFromMe: true,
			ReplyToID: oldPhotoID, SourcePlatform: "signal", SourceID: "1700000805000",
		}); err != nil {
			t.Fatalf("seed followReplyID: %v", err)
		}
		if _, err := store.db.Exec(
			`INSERT INTO scheduled_messages (id, conversation_id, body, reply_to_id, send_at, status, sent_message_id) VALUES ('sched-1', ?, 'later', ?, ?, 'pending', ?)`,
			conv, oldPhotoID, ts+10000, oldPhotoID,
		); err != nil {
			t.Fatalf("seed scheduled_messages: %v", err)
		}
		if _, err := store.db.Exec(
			`INSERT INTO outgoing_send_keys (idempotency_key, conversation_id, message_id, status) VALUES ('key-1', ?, ?, 'sent')`,
			conv, oldPhotoID,
		); err != nil {
			t.Fatalf("seed outgoing_send_keys: %v", err)
		}
		if _, err := store.db.Exec(
			`INSERT INTO signal_folded_ids (old_id, canonical_id) VALUES ('signal:pre-folded-alias', ?)`,
			oldPhotoID,
		); err != nil {
			t.Fatalf("seed signal_folded_ids: %v", err)
		}

		// Second duplicate group in the same startup cleanup pass exercises batch CASE updates.
		const ts2 = ts + 20000
		dup2ID := "signal:legacy-dup-2"
		win2ID := fmt.Sprintf("signal:%d", ts2)
		for _, m := range []*Message{
			{
				MessageID: dup2ID, ConversationID: conv, SenderName: "Me", SenderNumber: "+15550001111",
				Body: "hi", TimestampMS: ts2, Status: "sent", IsFromMe: true,
				MediaID: "signalatt:second-photo", MimeType: "image/png",
				SourcePlatform: "signal", SourceID: "legacy-dup-2",
			},
			{
				MessageID: win2ID, ConversationID: conv, SenderName: "Me", SenderNumber: "+15550001111",
				Body: "hi edited", TimestampMS: ts2, Status: "sent", IsFromMe: true, Edited: true,
				SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", ts2),
			},
			{
				MessageID: "signal:follow-2", ConversationID: conv, SenderName: "Peer", SenderNumber: "+15558880001",
				Body: "reply 2", TimestampMS: ts2 + 1000, Status: "received",
				ReplyToID: dup2ID, SourcePlatform: "signal", SourceID: "follow-2",
			},
		} {
			if err := store.UpsertMessage(m); err != nil {
				t.Fatalf("seed %s: %v", m.MessageID, err)
			}
		}

		if err := store.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		reopened, err := New(dbPath)
		if err != nil {
			t.Fatalf("reopen New(): %v", err)
		}
		defer reopened.Close()

		if gone, _ := reopened.GetMessageByID(oldPhotoID); gone != nil {
			t.Fatalf("duplicate %s was not deleted: %+v", oldPhotoID, gone)
		}
		winner, err := reopened.GetMessageByID(newEditedID)
		if err != nil || winner == nil {
			t.Fatalf("GetMessageByID(%s) = %+v, %v", newEditedID, winner, err)
		}
		if winner.Body != "edited caption" || !winner.Edited ||
			winner.MediaID != "signalatt:photo-keep" || winner.MimeType != "image/jpeg" || winner.DecryptionKey != "dek-keep" ||
			winner.Transcript != "photo voice note" || winner.TranscriptModel != model || winner.TranscribedAtMS == 0 ||
			!strings.Contains(winner.Reactions, "❤️") || winner.ReplyToID != replyTargetID || !winner.MentionsMe {
			t.Fatalf("winner missing preserved metadata from deleted duplicate: %+v", winner)
		}

		if follow, _ := reopened.GetMessageByID(followReplyID); follow == nil || follow.ReplyToID != newEditedID {
			t.Fatalf("reply_to_id not retargeted to winner: %+v", follow)
		}
		var schedReply, schedSent, sendKeyMsg string
		if err := reopened.db.QueryRow(`SELECT reply_to_id, sent_message_id FROM scheduled_messages WHERE id = 'sched-1'`).Scan(&schedReply, &schedSent); err != nil {
			t.Fatalf("read scheduled_messages: %v", err)
		}
		if schedReply != newEditedID || schedSent != newEditedID {
			t.Fatalf("scheduled_messages = (%q, %q), want (%q, %q)", schedReply, schedSent, newEditedID, newEditedID)
		}
		if err := reopened.db.QueryRow(`SELECT message_id FROM outgoing_send_keys WHERE idempotency_key = 'key-1'`).Scan(&sendKeyMsg); err != nil {
			t.Fatalf("read outgoing_send_keys: %v", err)
		}
		if sendKeyMsg != newEditedID {
			t.Fatalf("outgoing_send_keys.message_id = %q, want %q", sendKeyMsg, newEditedID)
		}
		if resolved, err := reopened.ResolveSignalMessageByID(oldPhotoID); err != nil || resolved == nil || resolved.MessageID != newEditedID {
			t.Fatalf("ResolveSignalMessageByID(%s) = %+v, %v; want %q", oldPhotoID, resolved, err, newEditedID)
		}
		if resolvedPre, err := reopened.ResolveSignalMessageByID("signal:pre-folded-alias"); err != nil || resolvedPre == nil || resolvedPre.MessageID != newEditedID {
			t.Fatalf("ResolveSignalMessageByID(pre-folded-alias) = %+v, %v; want %q", resolvedPre, err, newEditedID)
		}
		if follow2, _ := reopened.GetMessageByID("signal:follow-2"); follow2 == nil || follow2.ReplyToID != win2ID {
			t.Fatalf("follow-2 reply_to_id not batch-retargeted to %s: %+v", win2ID, follow2)
		}
		if win2, _ := reopened.GetMessageByID(win2ID); win2 == nil || win2.MediaID != "signalatt:second-photo" || win2.MimeType != "image/png" {
			t.Fatalf("win2 missing copied media from dup2: %+v", win2)
		}

		// Verify SQLite uses idx_messages_reply_to for reply_to_id retargeting.
		planRows, err := reopened.db.Query(`EXPLAIN QUERY PLAN UPDATE messages SET reply_to_id = ? WHERE reply_to_id != '' AND reply_to_id = ?`, "x", "y")
		if err != nil {
			t.Fatalf("EXPLAIN QUERY PLAN: %v", err)
		}
		defer planRows.Close()
		var planDetails []string
		for planRows.Next() {
			var id, parent, notused int
			var detail string
			if err := planRows.Scan(&id, &parent, &notused, &detail); err == nil {
				planDetails = append(planDetails, detail)
			}
		}
		if !strings.Contains(strings.Join(planDetails, " "), "idx_messages_reply_to") {
			t.Fatalf("reply_to_id update did not use idx_messages_reply_to: %v", planDetails)
		}
	})

	t.Run("ApplySignalEdit ignores WAL replay at equal timestamp and RecordOutgoingMessageWithEditTimestamp tracks v2 timestamp", func(t *testing.T) {
		store := newTestStore(t)

		const conv = "signal:+15558880002"
		const ts = int64(1700000810000)
		const tsB = ts + 500
		if err := store.UpsertConversation(&Conversation{
			ConversationID: conv, Name: "Peer", LastMessageTS: ts, SourcePlatform: "signal",
		}); err != nil {
			t.Fatalf("UpsertConversation: %v", err)
		}

		canonID := fmt.Sprintf("signal:%d", ts)
		// Desktop imported C with editHistory [A@ts, B@tsB], so LiveEditedAtMS == tsB.
		if _, _, err := store.ReconcileSignalDesktopMessage(&Message{
			MessageID: canonID, ConversationID: conv, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "C", TimestampMS: ts, Status: "sent", IsFromMe: true, Edited: true,
			SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", ts),
		}, true, &SignalSyncState{
			SentAtVerified: true, EditCount: 2, LiveEditedAtMS: tsB, BodySynthesizedKnown: true,
		}, nil); err != nil {
			t.Fatalf("seed Desktop-imported C: %v", err)
		}

		// WAL replays older edit B whose EditedAtMS == tsB; must NOT overwrite C or bump EditCount.
		if _, err := store.ApplySignalEdit(SignalEditParams{
			ConversationID: conv, TargetTimestamp: ts, TargetAuthor: "+15550001111",
			Body: "B", EditedAtMS: tsB, WindowMS: 1000,
			AddressesMatch: func(a, b string) bool { return a == b },
		}); err != nil {
			t.Fatalf("ApplySignalEdit(WAL replay B): %v", err)
		}
		got, _ := store.GetMessageByID(canonID)
		if got == nil || got.Body != "C" || !got.Edited {
			t.Fatalf("after WAL replay B = %+v, want C preserved", got)
		}
		var count int
		var editedAt int64
		if err := store.db.QueryRow(`SELECT edit_count, live_edited_at_ms FROM signal_sync_state WHERE message_id = ?`, canonID).Scan(&count, &editedAt); err != nil || count != 2 || editedAt != tsB {
			t.Fatalf("sync state after WAL replay B = (count=%d, editedAt=%d), err=%v; want (2, %d)", count, editedAt, err, tsB)
		}

		// v2 projector timestamped edit C -> D -> C advances LiveEditedAtMS and blocks stale replay.
		const tsC2 = ts + 2000
		if err := store.RecordOutgoingMessageWithEditTimestamp(&Message{
			MessageID: canonID, ConversationID: conv, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "C2", TimestampMS: ts, Status: "sent", IsFromMe: true, Edited: true,
			SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", ts),
		}, "", tsC2); err != nil {
			t.Fatalf("RecordOutgoingMessageWithEditTimestamp(C2): %v", err)
		}
		if err := store.db.QueryRow(`SELECT edit_count, live_edited_at_ms FROM signal_sync_state WHERE message_id = ?`, canonID).Scan(&count, &editedAt); err != nil || count != 3 || editedAt != tsC2 {
			t.Fatalf("sync state after v2 edit = (count=%d, editedAt=%d), err=%v; want (3, %d)", count, editedAt, err, tsC2)
		}

		// Brand-new row projected with Edited=true also records EditCount >= 1 and LiveEditedAtMS.
		const tsNew = ts + 3000
		newID := fmt.Sprintf("signal:%d", tsNew)
		if err := store.RecordOutgoingMessageWithEditTimestamp(&Message{
			MessageID: newID, ConversationID: conv, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "new-edited-in-v2", TimestampMS: tsNew, Status: "sent", IsFromMe: true, Edited: true,
			SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", tsNew),
		}, "", tsNew+700); err != nil {
			t.Fatalf("RecordOutgoingMessageWithEditTimestamp(new): %v", err)
		}
		if err := store.db.QueryRow(`SELECT edit_count, live_edited_at_ms FROM signal_sync_state WHERE message_id = ?`, newID).Scan(&count, &editedAt); err != nil || count != 1 || editedAt != tsNew+700 {
			t.Fatalf("sync state for new v2-edited msg = (count=%d, editedAt=%d), err=%v; want (1, %d)", count, editedAt, err, tsNew+700)
		}
	})

	t.Run("UpdateSignalMessageReactions preserves concurrent reactions added before write", func(t *testing.T) {
		store := newTestStore(t)
		const conv = "signal:+15558880003"
		const ts = int64(1700000820000)
		if err := store.UpsertConversation(&Conversation{
			ConversationID: conv, Name: "Peer", LastMessageTS: ts, SourcePlatform: "signal",
		}); err != nil {
			t.Fatalf("UpsertConversation: %v", err)
		}
		msgID := fmt.Sprintf("signal:%d", ts)
		if err := store.UpsertMessage(&Message{
			MessageID: msgID, ConversationID: conv, SenderName: "Peer", SenderNumber: "+15558880003",
			Body: "msg", TimestampMS: ts, Status: "received",
			Reactions:      `[{"emoji":"🎉","count":1,"actors":["+15552223333"]}]`,
			SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", ts),
		}); err != nil {
			t.Fatalf("seed msg: %v", err)
		}

		// Simulate SendReaction passing stale pre-RPC JSON (only 👍) after concurrent rescan added 🎉.
		stalePreRPC := `[{"emoji":"👍","count":1,"actors":["+15550001111"]}]`
		if err := store.UpdateSignalMessageReactions(msgID, stalePreRPC, "+15550001111", "👍", ts+100); err != nil {
			t.Fatalf("UpdateSignalMessageReactions: %v", err)
		}
		got, _ := store.GetMessageByID(msgID)
		if got == nil || !strings.Contains(got.Reactions, "🎉") || !strings.Contains(got.Reactions, "👍") {
			t.Fatalf("concurrent reaction lost: got %+v, want both 🎉 and 👍", got)
		}
	})

	t.Run("migrate fails when signal_folded_ids schema migration fails", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "bad_folded_ids.db")
		seedStore, err := New(dbPath)
		if err != nil {
			t.Fatalf("seed New(): %v", err)
		}
		if _, err := seedStore.db.Exec(`DROP TABLE signal_folded_ids`); err != nil {
			t.Fatalf("drop signal_folded_ids: %v", err)
		}
		// Earlier migrations all succeed, and CREATE TABLE IF NOT EXISTS signal_folded_ids
		// is a no-op, isolating the new CREATE INDEX failure on missing canonical_id.
		if _, err := seedStore.db.Exec(`CREATE TABLE signal_folded_ids (old_id TEXT PRIMARY KEY)`); err != nil {
			t.Fatalf("create incompatible signal_folded_ids: %v", err)
		}
		if err := seedStore.Close(); err != nil {
			t.Fatalf("Close seedStore: %v", err)
		}

		blockedStore, err := New(dbPath)
		if err == nil {
			_ = blockedStore.Close()
			t.Fatal("New() succeeded despite signal_folded_ids index migration failure")
		}
		if !strings.Contains(err.Error(), "signal_folded_ids") {
			t.Fatalf("New() error = %v, want signal_folded_ids context", err)
		}
	})

	t.Run("ReconcileSignalDesktopMessageWithOptions keeps unrelated unverified empty-ref text", func(t *testing.T) {
		store := newTestStore(t)
		const conv = "signal:+15558880004"
		const ts = int64(1700000830000)
		if err := store.UpsertConversation(&Conversation{
			ConversationID: conv, Name: "Peer", LastMessageTS: ts, SourcePlatform: "signal",
		}); err != nil {
			t.Fatalf("UpsertConversation: %v", err)
		}
		localID := signalLocalOutgoingMessageID(conv, ts)
		canonID := fmt.Sprintf("signal:%d", ts)
		if err := store.UpsertMessage(&Message{
			MessageID: localID, ConversationID: conv, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "unrelated text A", TimestampMS: ts, Status: "sent", IsFromMe: true,
			SourcePlatform: "signal", SourceID: strings.TrimPrefix(localID, "signal:"),
		}); err != nil {
			t.Fatalf("seed local text A: %v", err)
		}
		if err := store.UpsertMessage(&Message{
			MessageID: canonID, ConversationID: conv, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "[Photo]", TimestampMS: ts, Status: "sent", IsFromMe: true,
			MediaID: "v2blob:photo-b", MimeType: "image/jpeg",
			SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", ts),
		}); err != nil {
			t.Fatalf("seed canonical photo B: %v", err)
		}
		desktopMsg := &Message{
			MessageID: localID, ConversationID: conv, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "[Photo]", TimestampMS: ts, Status: "sent", IsFromMe: true,
			SourcePlatform: "signal", SourceID: strings.TrimPrefix(localID, "signal:"),
		}
		_, _, err := store.ReconcileSignalDesktopMessageWithOptions(desktopMsg, SignalDesktopReconcileOptions{
			MatchMediaID:      "signallocal:photo-b",
			DesktopEditBodies: []string{""},
			HasSentAt:         true,
			InitialState:      &SignalSyncState{SentAtVerified: true, BodySynthesized: true, BodySynthesizedKnown: true},
		}, func(existing, canonical *Message, _, _, state *SignalSyncState, _ func(string) bool) (bool, string, *SignalSyncState) {
			if existing != nil && canonical != nil && existing.MessageID != canonical.MessageID {
				return true, existing.MessageID, state
			}
			return false, "", state
		})
		if err != nil {
			t.Fatalf("ReconcileSignalDesktopMessageWithOptions: %v", err)
		}
		keptA, err := store.GetMessageByID(localID)
		if err != nil || keptA == nil || keptA.Body != "unrelated text A" {
			t.Fatalf("unrelated local text A = %+v, %v; want preserved", keptA, err)
		}
	})

	t.Run("ApplySignalEdit on equal timestamp fills missing media, mime, and reply target without raising EditCount", func(t *testing.T) {
		store := newTestStore(t)
		const conv = "signal:+15558880005"
		const ts = int64(1700000840000)
		const editTS = ts + 500
		if err := store.UpsertConversation(&Conversation{
			ConversationID: conv, Name: "Peer", LastMessageTS: ts, SourcePlatform: "signal",
		}); err != nil {
			t.Fatalf("UpsertConversation: %v", err)
		}
		msgID := fmt.Sprintf("signal:%d", ts)
		if _, _, err := store.ReconcileSignalDesktopMessage(&Message{
			MessageID: msgID, ConversationID: conv, SenderName: "Peer", SenderNumber: "+15558880005",
			Body: "desktop edited caption", TimestampMS: ts, Status: "received", Edited: true,
			SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", ts),
		}, true, &SignalSyncState{
			EditCount:            2,
			LiveEditedAtMS:       editTS,
			SentAtVerified:       true,
			BodySynthesizedKnown: true,
		}, nil); err != nil {
			t.Fatalf("seed Desktop-imported edit: %v", err)
		}

		updated, err := store.ApplySignalEdit(SignalEditParams{
			ConversationID:  conv,
			TargetTimestamp: ts,
			TargetAuthor:    "+15558880005",
			Body:            "live body ignored at equal ts",
			MediaID:         "signalatt:live-1",
			MimeType:        "image/jpeg",
			ReplyToID:       "signal:reply-target",
			EditedAtMS:      editTS,
			WindowMS:        1000,
			AddressesMatch:  func(a, b string) bool { return a == b },
		})
		if err != nil {
			t.Fatalf("ApplySignalEdit(equal ts): %v", err)
		}
		if updated.Body != "desktop edited caption" || updated.MediaID != "signalatt:live-1" || updated.MimeType != "image/jpeg" || updated.ReplyToID != "signal:reply-target" {
			t.Fatalf("after equal-ts ApplySignalEdit = %+v", updated)
		}
		var editCount int
		if err := store.db.QueryRow(`SELECT edit_count FROM signal_sync_state WHERE message_id = ?`, msgID).Scan(&editCount); err != nil || editCount != 2 {
			t.Fatalf("edit_count = (%d, %v), want 2", editCount, err)
		}
	})

	t.Run("UpdateSignalMessageReactions skips stale removal when newer actor reaction exists", func(t *testing.T) {
		store := newTestStore(t)
		const conv = "signal:+15558880006"
		const ts = int64(1700000850000)
		if err := store.UpsertConversation(&Conversation{
			ConversationID: conv, Name: "Peer", LastMessageTS: ts, SourcePlatform: "signal",
		}); err != nil {
			t.Fatalf("UpsertConversation: %v", err)
		}
		msgID := fmt.Sprintf("signal:%d", ts)
		if err := store.UpsertMessage(&Message{
			MessageID: msgID, ConversationID: conv, SenderName: "Peer", SenderNumber: "+15558880006",
			Body: "msg", TimestampMS: ts, Status: "received",
			SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", ts),
		}); err != nil {
			t.Fatalf("seed msg: %v", err)
		}
		if err := store.UpdateSignalMessageReactions(msgID, "", "+15550001111", "❤️", ts+500); err != nil {
			t.Fatalf("UpdateSignalMessageReactions(newer add): %v", err)
		}
		// Stale removal from an earlier send (ts+200 < ts+500) must not delete ❤️.
		if err := store.UpdateSignalMessageReactions(msgID, "", "+15550001111", "", ts+200); err != nil {
			t.Fatalf("UpdateSignalMessageReactions(stale remove): %v", err)
		}
		got, _ := store.GetMessageByID(msgID)
		if got == nil || !strings.Contains(got.Reactions, "❤️") {
			t.Fatalf("newer reaction erased by stale removal: %+v", got)
		}
		st, err := store.GetSignalSyncState(msgID)
		if err != nil {
			t.Fatalf("GetSignalSyncState: %v", err)
		}
		if gotState := st.Reactions["+15550001111"]; gotState.Emoji != "❤️" || gotState.UpdatedAtMS != ts+500 {
			t.Fatalf("reaction sync state overwritten = %+v, want ❤️ @ %d", gotState, ts+500)
		}
	})

	t.Run("ReconcileSignalDesktopMessageWithOptions keeps edited or captioned empty-ref [Photo] aliases", func(t *testing.T) {
		store := newTestStore(t)
		const conv = "signal:+15558880007"
		const tsNoCanon = int64(1700000860000)
		const tsEditedWithCanon = int64(1700000865000)
		const tsEditedNoCanon = int64(1700000870000)
		if err := store.UpsertConversation(&Conversation{
			ConversationID: conv, Name: "Peer", LastMessageTS: tsEditedNoCanon, SourcePlatform: "signal",
		}); err != nil {
			t.Fatalf("UpsertConversation: %v", err)
		}

		// 1) Unedited literal "[Photo]" alias (no canonical row) + captioned Desktop photo B -> keep A and give B verified ID.
		local1 := signalLocalOutgoingMessageID(conv, tsNoCanon)
		if err := store.UpsertMessage(&Message{
			MessageID: local1, ConversationID: conv, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "[Photo]", TimestampMS: tsNoCanon, Status: "sent", IsFromMe: true,
			SourcePlatform: "signal", SourceID: strings.TrimPrefix(local1, "signal:"),
		}); err != nil {
			t.Fatalf("seed local1: %v", err)
		}
		b1 := &Message{
			MessageID: local1, ConversationID: conv, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "sunset caption", TimestampMS: tsNoCanon, Status: "sent", IsFromMe: true,
			MediaID: "signallocal:photo-b1", MimeType: "image/jpeg",
			SourcePlatform: "signal", SourceID: strings.TrimPrefix(local1, "signal:"),
		}
		if _, _, err := store.ReconcileSignalDesktopMessageWithOptions(b1, SignalDesktopReconcileOptions{
			MatchMediaID: "signallocal:photo-b1",
			HasSentAt:    true,
			InitialState: &SignalSyncState{SentAtVerified: true, BodySynthesized: false, BodySynthesizedKnown: true},
		}, nil); err != nil {
			t.Fatalf("reconcile b1: %v", err)
		}
		kept1, _ := store.GetMessageByID(local1)
		gotB1, _ := store.GetMessageByID(signalVerifiedOutgoingMessageID(conv, tsNoCanon))
		if kept1 == nil || kept1.Body != "[Photo]" || kept1.MediaID != "" {
			t.Fatalf("literal [Photo] alias altered = %+v, want preserved", kept1)
		}
		if gotB1 == nil || gotB1.Body != "sunset caption" || gotB1.MediaID != "signallocal:photo-b1" {
			t.Fatalf("captioned photo B1 = %+v, want verified row with caption", gotB1)
		}

		// 2) Edited literal "[Photo]" alias + canonical photo B -> do not delete edited alias A.
		local2 := signalLocalOutgoingMessageID(conv, tsEditedWithCanon)
		canon2 := fmt.Sprintf("signal:%d", tsEditedWithCanon)
		if err := store.UpsertMessage(&Message{
			MessageID: local2, ConversationID: conv, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "[Photo]", TimestampMS: tsEditedWithCanon, Status: "sent", IsFromMe: true, Edited: true,
			SourcePlatform: "signal", SourceID: strings.TrimPrefix(local2, "signal:"),
		}); err != nil {
			t.Fatalf("seed local2: %v", err)
		}
		if err := store.UpsertMessage(&Message{
			MessageID: canon2, ConversationID: conv, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "[Photo]", TimestampMS: tsEditedWithCanon, Status: "sent", IsFromMe: true,
			MediaID: "v2blob:canon2", MimeType: "image/jpeg",
			SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", tsEditedWithCanon),
		}); err != nil {
			t.Fatalf("seed canon2: %v", err)
		}
		if _, _, err := store.ReconcileSignalDesktopMessageWithOptions(&Message{
			MessageID: local2, ConversationID: conv, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "[Photo]", TimestampMS: tsEditedWithCanon, Status: "sent", IsFromMe: true,
			SourcePlatform: "signal", SourceID: strings.TrimPrefix(local2, "signal:"),
		}, SignalDesktopReconcileOptions{
			MatchMediaID: "signallocal:photo-b2",
			HasSentAt:    true,
			InitialState: &SignalSyncState{SentAtVerified: true, BodySynthesized: true, BodySynthesizedKnown: true},
		}, func(existing, canonical *Message, _, _, state *SignalSyncState, _ func(string) bool) (bool, string, *SignalSyncState) {
			if existing != nil && canonical != nil && existing.MessageID != canonical.MessageID {
				return true, existing.MessageID, state
			}
			return false, "", state
		}); err != nil {
			t.Fatalf("reconcile b2: %v", err)
		}
		if kept2, _ := store.GetMessageByID(local2); kept2 == nil || !kept2.Edited || kept2.Body != "[Photo]" {
			t.Fatalf("edited alias A2 = %+v, want preserved", kept2)
		}

		// 3) Edited literal "[Photo]" alias (no canonical row) + captionless photo B -> keep A and give B verified ID.
		local3 := signalLocalOutgoingMessageID(conv, tsEditedNoCanon)
		if err := store.UpsertMessage(&Message{
			MessageID: local3, ConversationID: conv, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "[Photo]", TimestampMS: tsEditedNoCanon, Status: "sent", IsFromMe: true, Edited: true,
			SourcePlatform: "signal", SourceID: strings.TrimPrefix(local3, "signal:"),
		}); err != nil {
			t.Fatalf("seed local3: %v", err)
		}
		if _, _, err := store.ReconcileSignalDesktopMessageWithOptions(&Message{
			MessageID: local3, ConversationID: conv, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "[Photo]", TimestampMS: tsEditedNoCanon, Status: "sent", IsFromMe: true,
			MediaID: "signallocal:photo-b3", MimeType: "image/jpeg",
			SourcePlatform: "signal", SourceID: strings.TrimPrefix(local3, "signal:"),
		}, SignalDesktopReconcileOptions{
			MatchMediaID: "signallocal:photo-b3",
			HasSentAt:    true,
			InitialState: &SignalSyncState{SentAtVerified: true, BodySynthesized: true, BodySynthesizedKnown: true},
		}, nil); err != nil {
			t.Fatalf("reconcile b3: %v", err)
		}
		kept3, _ := store.GetMessageByID(local3)
		gotB3, _ := store.GetMessageByID(signalVerifiedOutgoingMessageID(conv, tsEditedNoCanon))
		if kept3 == nil || !kept3.Edited || kept3.MediaID != "" {
			t.Fatalf("edited alias A3 = %+v, want preserved", kept3)
		}
		if gotB3 == nil || gotB3.MediaID != "signallocal:photo-b3" {
			t.Fatalf("captionless photo B3 = %+v, want verified ID", gotB3)
		}
	})

	t.Run("EditMessageWithTimestamp skips stale Signal body write while counting edit", func(t *testing.T) {
		store := newTestStore(t)
		const conv = "signal:+15558880008"
		const ts = int64(1700000880000)
		const tsB = ts + 500
		const tsC = ts + 1000
		if err := store.UpsertConversation(&Conversation{
			ConversationID: conv, Name: "Peer", LastMessageTS: ts, SourcePlatform: "signal",
		}); err != nil {
			t.Fatalf("UpsertConversation: %v", err)
		}
		msgID := fmt.Sprintf("signal:%d", ts)
		if err := store.RecordOutgoingMessage(&Message{
			MessageID: msgID, ConversationID: conv, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "A", TimestampMS: ts, Status: "sent", IsFromMe: true,
			SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", ts),
		}, ""); err != nil {
			t.Fatalf("seed A: %v", err)
		}
		if _, err := store.ApplySignalEdit(SignalEditParams{
			ConversationID: conv, TargetTimestamp: ts, TargetAuthor: "+15550001111",
			Body: "C", EditedAtMS: tsC, WindowMS: 1000,
			AddressesMatch: func(a, b string) bool { return a == b },
		}); err != nil {
			t.Fatalf("ApplySignalEdit(C): %v", err)
		}
		if err := store.EditMessageWithTimestamp(msgID, "B", tsB); err != nil {
			t.Fatalf("EditMessageWithTimestamp(stale B): %v", err)
		}
		got, _ := store.GetMessageByID(msgID)
		if got == nil || got.Body != "C" || !got.Edited {
			t.Fatalf("after stale web edit B = %+v, want newer body C preserved", got)
		}
		st, err := store.GetSignalSyncState(msgID)
		if err != nil || st.LiveEditedAtMS != tsC || st.EditCount != 2 {
			t.Fatalf("sync state after stale web edit = (%+v, %v), want LiveEditedAtMS=%d EditCount=2", st, err, tsC)
		}
	})

	t.Run("ApplySignalEdit on equal timestamp applies MentionsMe and repairs dead signallocal ref", func(t *testing.T) {
		store := newTestStore(t)
		const conv = "signal-group:grp-eq-repair"
		const ts = int64(1700000890000)
		const editTS = ts + 500
		if err := store.UpsertConversation(&Conversation{
			ConversationID: conv, Name: "Group", IsGroup: true, LastMessageTS: ts, SourcePlatform: "signal",
		}); err != nil {
			t.Fatalf("UpsertConversation: %v", err)
		}
		msgID := fmt.Sprintf("signal:%d", ts)
		if _, _, err := store.ReconcileSignalDesktopMessage(&Message{
			MessageID: msgID, ConversationID: conv, SenderName: "Peer", SenderNumber: "+15558880009",
			Body: "hey @me", TimestampMS: ts, Status: "received", Edited: true,
			MediaID: "signallocal:L25vbmV4aXN0ZW50L3BhdGguanBn", MimeType: "image/jpeg",
			SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", ts),
		}, true, &SignalSyncState{
			EditCount:            1,
			LiveEditedAtMS:       editTS,
			SentAtVerified:       true,
			BodySynthesizedKnown: true,
		}, nil); err != nil {
			t.Fatalf("seed Desktop edit: %v", err)
		}

		updated, err := store.ApplySignalEdit(SignalEditParams{
			ConversationID:  conv,
			TargetTimestamp: ts,
			TargetAuthor:    "+15558880009",
			Body:            "hey @me",
			MentionsMe:      true,
			MediaID:         "signalatt:live-repair",
			MimeType:        "image/png",
			EditedAtMS:      editTS,
			WindowMS:        1000,
			AddressesMatch:  func(a, b string) bool { return a == b },
		})
		if err != nil {
			t.Fatalf("ApplySignalEdit(equal ts repair): %v", err)
		}
		if !updated.MentionsMe || updated.MediaID != "signalatt:live-repair" || updated.MimeType != "image/png" {
			t.Fatalf("after equal-ts repair = %+v, want MentionsMe=true MediaID=signalatt:live-repair", updated)
		}
		st, err := store.GetSignalSyncState(msgID)
		if err != nil || st.EditCount != 1 {
			t.Fatalf("sync state after equal-ts repair = (%+v, %v), want EditCount=1", st, err)
		}

		// Equal-ts live copy removing mention must clear MentionsMe back to false.
		cleared, err := store.ApplySignalEdit(SignalEditParams{
			ConversationID:  conv,
			TargetTimestamp: ts,
			TargetAuthor:    "+15558880009",
			Body:            "hey @me",
			MentionsMe:      false,
			EditedAtMS:      editTS,
			WindowMS:        1000,
			AddressesMatch:  func(a, b string) bool { return a == b },
		})
		if err != nil {
			t.Fatalf("ApplySignalEdit(equal ts clear MentionsMe): %v", err)
		}
		if cleared.MentionsMe {
			t.Fatalf("after equal-ts clear MentionsMe = %+v, want MentionsMe=false", cleared)
		}
	})

	t.Run("emptyRefBodyMatchesDesktop constrains placeholders by type, edit times, and old revisions by canonical", func(t *testing.T) {
		const ts = int64(1700000900000)
		unverifiedPhoto := &Message{Body: "[Photo]", Edited: false}
		if !emptyRefBodyMatchesDesktop(unverifiedPhoto, nil, "first caption", ts, []SignalDesktopEditEntry{{Body: "", Timestamp: ts}}, false, "image/jpeg", true, false) {
			t.Fatal("expected pre-upgrade [Photo] without edit state to match pathless Desktop photo edit history containing empty original body at sent time")
		}
		if emptyRefBodyMatchesDesktop(unverifiedPhoto, nil, "[Photo]", ts, []SignalDesktopEditEntry{{Body: "old caption", Timestamp: ts}, {Body: "", Timestamp: ts + 500}}, true, "image/jpeg", true, true) {
			t.Fatal("expected caption removal after non-empty original NOT to match pre-upgrade [Photo] when canonical row exists (with path)")
		}
		if emptyRefBodyMatchesDesktop(unverifiedPhoto, nil, "[Photo]", ts, []SignalDesktopEditEntry{{Body: "old caption", Timestamp: ts}, {Body: "", Timestamp: ts + 500}}, true, "image/jpeg", true, false) {
			t.Fatal("expected caption removal after non-empty original NOT to match pre-upgrade [Photo] when canonical row exists (pathless)")
		}
		if !emptyRefBodyMatchesDesktop(unverifiedPhoto, nil, "[Photo]", ts, []SignalDesktopEditEntry{{Body: "old caption", Timestamp: ts}, {Body: "", Timestamp: ts + 500}}, true, "image/jpeg", false, true) {
			t.Fatal("expected caption removal without canonical row to keep in-place update")
		}
		unverifiedAudio := &Message{Body: "[Audio]", Edited: false}
		if emptyRefBodyMatchesDesktop(unverifiedAudio, nil, "first caption", ts, []SignalDesktopEditEntry{{Body: "", Timestamp: ts}}, false, "image/jpeg", true, false) {
			t.Fatal("expected [Audio] placeholder not to match Desktop image/jpeg attachment")
		}
		if !emptyRefBodyMatchesDesktop(unverifiedAudio, nil, "voice caption", ts, []SignalDesktopEditEntry{{Body: "", Timestamp: ts}}, false, "audio/ogg", true, false) {
			t.Fatal("expected [Audio] placeholder to match pathless Desktop audio/ogg attachment")
		}
		captionOnlyText := &Message{Body: "vacation", Edited: false}
		if emptyRefBodyMatchesDesktop(captionOnlyText, nil, "vacation", ts, nil, false, "image/jpeg", true, false) {
			t.Fatal("expected caption-only text alias not to match pathless Desktop attachment when canonical row exists")
		}
		if !emptyRefBodyMatchesDesktop(captionOnlyText, nil, "vacation", ts, nil, false, "image/jpeg", true, true) {
			t.Fatal("expected caption-only alias to match Desktop attachment with path when canonical row exists")
		}
		editedAlias := &Message{Body: "photo caption", Edited: true}
		if emptyRefBodyMatchesDesktop(editedAlias, nil, "photo caption", ts, nil, false, "image/jpeg", false, true) {
			t.Fatal("expected edited alias to be rejected when Desktop has no edit history")
		}
		if !emptyRefBodyMatchesDesktop(editedAlias, nil, "photo caption", ts, []SignalDesktopEditEntry{{Body: "old", Timestamp: ts}}, false, "image/jpeg", true, true) {
			t.Fatal("expected edited alias to match Desktop's current body when Desktop has path and was edited")
		}
		if emptyRefBodyMatchesDesktop(editedAlias, nil, "photo caption", ts, []SignalDesktopEditEntry{{Body: "old", Timestamp: ts}}, false, "image/jpeg", true, false) {
			t.Fatal("expected edited caption alias not to fold into canonical row on pathless Desktop attachment")
		}
		editedPriorRevAlias := &Message{Body: "B", Edited: true}
		if !emptyRefBodyMatchesDesktop(editedPriorRevAlias, nil, "C", ts, []SignalDesktopEditEntry{{Body: "C"}, {Body: "A"}, {Body: "B"}}, false, "image/jpeg", false, true) {
			t.Fatal("expected edited alias matching Desktop history without timestamps to update in place without canonical row")
		}
		editedTimedState := &SignalSyncState{LiveEditedAtMS: ts + 5000, EditCount: 1}
		editedTimedAlias := &Message{Body: "vacation", Edited: true}
		if emptyRefBodyMatchesDesktop(editedTimedAlias, editedTimedState, "beach", ts, []SignalDesktopEditEntry{{Body: "vacation", Timestamp: ts + 10000}, {Body: "beach", Timestamp: ts + 20000}}, false, "image/jpeg", false, true) {
			t.Fatal("expected unrelated edited alias at T+5s NOT to match Desktop history entry at T+10s")
		}
		if !emptyRefBodyMatchesDesktop(editedTimedAlias, editedTimedState, "beach", ts, []SignalDesktopEditEntry{{Body: "vacation", Timestamp: ts + 5000}, {Body: "beach", Timestamp: ts + 20000}}, false, "image/jpeg", false, true) {
			t.Fatal("expected edited alias at T+5s to match Desktop history entry at T+5s without canonical row")
		}
		if !emptyRefBodyMatchesDesktop(editedTimedAlias, editedTimedState, "beach", ts, []SignalDesktopEditEntry{{Body: "vacation"}, {Body: "beach"}}, false, "image/jpeg", false, true) {
			t.Fatal("expected body-only history match when Desktop entry lacks edit timestamp")
		}
		if emptyRefBodyMatchesDesktop(editedPriorRevAlias, nil, "C", ts, []SignalDesktopEditEntry{{Body: "C"}, {Body: "A"}, {Body: "B"}}, false, "image/jpeg", true, true) {
			t.Fatal("expected edited alias matching only older Desktop revision to be kept when canonical row exists")
		}
		oldRevAlias := &Message{Body: "old", Edited: false}
		if emptyRefBodyMatchesDesktop(oldRevAlias, nil, "photo caption", ts, []SignalDesktopEditEntry{{Body: "old"}}, false, "image/jpeg", true, true) {
			t.Fatal("expected alias matching only older Desktop revision to be kept when canonical row exists")
		}
		if !emptyRefBodyMatchesDesktop(oldRevAlias, nil, "photo caption", ts, []SignalDesktopEditEntry{{Body: "old"}}, false, "image/jpeg", false, true) {
			t.Fatal("expected unedited alias matching Desktop history to update in place without canonical row")
		}
		// P2 #1: literal "[Photo]" caption with Desktop path and canonical row must not fold a [Photo] alias.
		if emptyRefBodyMatchesDesktop(unverifiedPhoto, nil, "[Photo]", ts, nil, false, "image/jpeg", true, true) {
			t.Fatal("expected literal [Photo] caption with Desktop path and canonical row NOT to match [Photo] alias")
		}
		// Still folds when captionless without history or when empty original exists at sent time.
		if !emptyRefBodyMatchesDesktop(unverifiedPhoto, nil, "[Photo]", ts, nil, true, "image/jpeg", true, true) {
			t.Fatal("expected captionless [Photo] without history to match [Photo] alias when canonical row exists")
		}
		if !emptyRefBodyMatchesDesktop(unverifiedPhoto, nil, "[Photo]", ts, []SignalDesktopEditEntry{{Body: "", Timestamp: ts}, {Body: "[Photo]", Timestamp: ts + 500}}, false, "image/jpeg", true, true) {
			t.Fatal("expected [Photo] alias to match when Desktop has empty history entry at sent time")
		}
		// P2 #2: current body matching must reject mismatched edit times unless either side lacks one.
		if emptyRefBodyMatchesDesktop(editedTimedAlias, editedTimedState, "vacation", ts, []SignalDesktopEditEntry{{Body: "init", Timestamp: ts}, {Body: "vacation", Timestamp: ts + 10000}}, false, "image/jpeg", false, true) {
			t.Fatal("expected edited alias at T+5s NOT to match Desktop current body edited at T+10s")
		}
		if !emptyRefBodyMatchesDesktop(editedTimedAlias, editedTimedState, "vacation", ts, []SignalDesktopEditEntry{{Body: "init", Timestamp: ts}, {Body: "vacation", Timestamp: ts + 5000}}, false, "image/jpeg", false, true) {
			t.Fatal("expected edited alias at T+5s to match Desktop current body edited at T+5s")
		}
		if !emptyRefBodyMatchesDesktop(editedTimedAlias, editedTimedState, "vacation", ts, []SignalDesktopEditEntry{{Body: "init", Timestamp: ts}, {Body: "vacation"}}, false, "image/jpeg", false, true) {
			t.Fatal("expected edited alias at T+5s to match Desktop current body when Desktop entry lacks edit timestamp")
		}
	})

	t.Run("ReconcileSignalDesktopMessageWithOptions keeps different transcripts, supports pathless media, and folds edited photo alias without canonical", func(t *testing.T) {
		store := newTestStore(t)
		const conv = "signal:+15558880010"
		const tsAudio = int64(1700000910000)
		const tsPathless = int64(1700000920000)
		const tsEditedPath = int64(1700000930000)
		const tsEditedSignalAtt = int64(1700000940000)
		const tsCaptionCollide = int64(1700000950000)
		if err := store.UpsertConversation(&Conversation{
			ConversationID: conv, Name: "Peer", LastMessageTS: tsCaptionCollide, SourcePlatform: "signal",
		}); err != nil {
			t.Fatalf("UpsertConversation: %v", err)
		}

		// Same attachment type [Audio], but different non-empty transcripts -> keep local audio A.
		audioLocalID := signalLocalOutgoingMessageID(conv, tsAudio)
		audioCanonID := fmt.Sprintf("signal:%d", tsAudio)
		if err := store.UpsertMessage(&Message{
			MessageID: audioLocalID, ConversationID: conv, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "[Audio]", TimestampMS: tsAudio, Status: "sent", IsFromMe: true,
			SourcePlatform: "signal", SourceID: strings.TrimPrefix(audioLocalID, "signal:"),
		}); err != nil {
			t.Fatalf("seed audioLocalID: %v", err)
		}
		model := "whisper-tiny"
		if err := store.SetMessageTranscript(audioLocalID, "transcript A", &model); err != nil {
			t.Fatalf("SetMessageTranscript(local): %v", err)
		}
		if err := store.UpsertMessage(&Message{
			MessageID: audioCanonID, ConversationID: conv, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "[Audio]", TimestampMS: tsAudio, Status: "sent", IsFromMe: true,
			MediaID: "v2blob:audio-b", MimeType: "audio/ogg",
			SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", tsAudio),
		}); err != nil {
			t.Fatalf("seed audioCanonID: %v", err)
		}
		if err := store.SetMessageTranscript(audioCanonID, "transcript B", &model); err != nil {
			t.Fatalf("SetMessageTranscript(canon): %v", err)
		}
		if _, _, err := store.ReconcileSignalDesktopMessageWithOptions(&Message{
			MessageID: audioLocalID, ConversationID: conv, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "audio caption", TimestampMS: tsAudio, Status: "sent", IsFromMe: true,
			SourcePlatform: "signal", SourceID: strings.TrimPrefix(audioLocalID, "signal:"),
		}, SignalDesktopReconcileOptions{
			DesktopEditBodies:  []string{""},
			HasSentAt:          true,
			HasDesktopMedia:    true,
			DesktopContentType: "audio/ogg",
			InitialState:       &SignalSyncState{SentAtVerified: true, BodySynthesized: false, BodySynthesizedKnown: true},
		}, func(existing, canonical *Message, _, _, state *SignalSyncState, _ func(string) bool) (bool, string, *SignalSyncState) {
			if existing != nil && canonical != nil && existing.MessageID != canonical.MessageID {
				return true, existing.MessageID, state
			}
			return false, "", state
		}); err != nil {
			t.Fatalf("reconcile audio collision: %v", err)
		}
		keptAudio, _ := store.GetMessageByID(audioLocalID)
		keptCanon, _ := store.GetMessageByID(audioCanonID)
		if keptAudio == nil || keptAudio.Transcript != "transcript A" {
			t.Fatalf("audio alias lost or altered = %+v, want transcript A preserved", keptAudio)
		}
		if keptCanon == nil || keptCanon.Transcript != "transcript B" {
			t.Fatalf("audio canonical transcript altered = %+v, want transcript B preserved", keptCanon)
		}

		// Pathless Desktop media (ContentType only, no local file) updates [Photo] in place without duplicating.
		photoLocalID := signalLocalOutgoingMessageID(conv, tsPathless)
		if err := store.UpsertMessage(&Message{
			MessageID: photoLocalID, ConversationID: conv, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "[Photo]", TimestampMS: tsPathless, Status: "sent", IsFromMe: true,
			SourcePlatform: "signal", SourceID: strings.TrimPrefix(photoLocalID, "signal:"),
		}); err != nil {
			t.Fatalf("seed photoLocalID: %v", err)
		}
		if _, _, err := store.ReconcileSignalDesktopMessageWithOptions(&Message{
			MessageID: photoLocalID, ConversationID: conv, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "first caption", TimestampMS: tsPathless, Status: "sent", IsFromMe: true, Edited: true,
			SourcePlatform: "signal", SourceID: strings.TrimPrefix(photoLocalID, "signal:"),
		}, SignalDesktopReconcileOptions{
			DesktopEditBodies:  []string{""},
			HasSentAt:          true,
			HasDesktopMedia:    true,
			DesktopContentType: "image/jpeg",
			InitialState:       &SignalSyncState{SentAtVerified: true, BodySynthesized: false, BodySynthesizedKnown: true},
		}, func(existing, canonical *Message, _, _, state *SignalSyncState, _ func(string) bool) (bool, string, *SignalSyncState) {
			return true, "", state
		}); err != nil {
			t.Fatalf("reconcile pathless photo: %v", err)
		}
		if dup, _ := store.GetMessageByID(signalVerifiedOutgoingMessageID(conv, tsPathless)); dup != nil {
			t.Fatalf("unexpected duplicate verified row created for pathless photo: %+v", dup)
		}
		if updated, _ := store.GetMessageByID(photoLocalID); updated == nil || updated.Body != "first caption" || !updated.Edited {
			t.Fatalf("pathless photo after first caption = %+v, want first caption edited=true", updated)
		}

		// Edited empty-ref alias (no canonical row) whose body B is in Desktop edit history folds cleanly when Desktop exports C.
		editedNoRefID := signalLocalOutgoingMessageID(conv, tsEditedPath)
		if err := store.UpsertMessage(&Message{
			MessageID: editedNoRefID, ConversationID: conv, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "B", TimestampMS: tsEditedPath, Status: "sent", IsFromMe: true, Edited: true,
			SourcePlatform: "signal", SourceID: strings.TrimPrefix(editedNoRefID, "signal:"),
		}); err != nil {
			t.Fatalf("seed editedNoRefID: %v", err)
		}
		if _, _, err := store.ReconcileSignalDesktopMessageWithOptions(&Message{
			MessageID: editedNoRefID, ConversationID: conv, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "C", TimestampMS: tsEditedPath, Status: "sent", IsFromMe: true, Edited: true,
			MediaID: "signallocal:photo-c", MimeType: "image/jpeg",
			SourcePlatform: "signal", SourceID: strings.TrimPrefix(editedNoRefID, "signal:"),
		}, SignalDesktopReconcileOptions{
			MatchMediaID:       "signallocal:photo-c",
			DesktopEditBodies:  []string{"C", "A", "B"},
			HasSentAt:          true,
			HasDesktopMedia:    true,
			DesktopContentType: "image/jpeg",
			InitialState:       &SignalSyncState{SentAtVerified: true, EditCount: 2, LiveEditedAtMS: tsEditedPath + 1000, BodySynthesizedKnown: true},
		}, func(existing, canonical *Message, _, _, state *SignalSyncState, _ func(string) bool) (bool, string, *SignalSyncState) {
			return true, "", state
		}); err != nil {
			t.Fatalf("reconcile edited empty-ref photo: %v", err)
		}
		if dup, _ := store.GetMessageByID(signalVerifiedOutgoingMessageID(conv, tsEditedPath)); dup != nil {
			t.Fatalf("unexpected duplicate verified row for edited empty-ref photo: %+v", dup)
		}
		if updated, _ := store.GetMessageByID(editedNoRefID); updated == nil || updated.Body != "C" {
			t.Fatalf("edited empty-ref photo = %+v, want C", updated)
		}

		// Edited signalatt: alias (no canonical row) whose body B is in Desktop edit history folds cleanly when Desktop exports path + C.
		editedAttID := signalLocalOutgoingMessageID(conv, tsEditedSignalAtt)
		if err := store.UpsertMessage(&Message{
			MessageID: editedAttID, ConversationID: conv, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "B", TimestampMS: tsEditedSignalAtt, Status: "sent", IsFromMe: true, Edited: true,
			MediaID: "signalatt:live-b", MimeType: "image/jpeg",
			SourcePlatform: "signal", SourceID: strings.TrimPrefix(editedAttID, "signal:"),
		}); err != nil {
			t.Fatalf("seed editedAttID: %v", err)
		}
		if _, _, err := store.ReconcileSignalDesktopMessageWithOptions(&Message{
			MessageID: editedAttID, ConversationID: conv, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "C", TimestampMS: tsEditedSignalAtt, Status: "sent", IsFromMe: true, Edited: true,
			MediaID: "signallocal:photo-att-c", MimeType: "image/jpeg",
			SourcePlatform: "signal", SourceID: strings.TrimPrefix(editedAttID, "signal:"),
		}, SignalDesktopReconcileOptions{
			MatchMediaID:       "signallocal:photo-att-c",
			DesktopEditBodies:  []string{"C", "A", "B"},
			HasSentAt:          true,
			HasDesktopMedia:    true,
			DesktopContentType: "image/jpeg",
			InitialState:       &SignalSyncState{SentAtVerified: true, EditCount: 2, LiveEditedAtMS: tsEditedSignalAtt + 1000, BodySynthesizedKnown: true},
		}, func(existing, canonical *Message, _, _, state *SignalSyncState, _ func(string) bool) (bool, string, *SignalSyncState) {
			return true, "", state
		}); err != nil {
			t.Fatalf("reconcile edited signalatt photo: %v", err)
		}
		if dup, _ := store.GetMessageByID(signalVerifiedOutgoingMessageID(conv, tsEditedSignalAtt)); dup != nil {
			t.Fatalf("unexpected duplicate verified row for edited signalatt photo: %+v", dup)
		}
		if updated, _ := store.GetMessageByID(editedAttID); updated == nil || updated.Body != "C" {
			t.Fatalf("edited signalatt photo = %+v, want C", updated)
		}

		// Canonical row + pathless Desktop attachment matching only on caption text keeps the distinct local text row.
		textLocalID := signalLocalOutgoingMessageID(conv, tsCaptionCollide)
		photoCanonID := fmt.Sprintf("signal:%d", tsCaptionCollide)
		if err := store.UpsertMessage(&Message{
			MessageID: textLocalID, ConversationID: conv, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "vacation", TimestampMS: tsCaptionCollide, Status: "sent", IsFromMe: true,
			SourcePlatform: "signal", SourceID: strings.TrimPrefix(textLocalID, "signal:"),
		}); err != nil {
			t.Fatalf("seed textLocalID: %v", err)
		}
		if err := store.UpsertMessage(&Message{
			MessageID: photoCanonID, ConversationID: conv, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "vacation", TimestampMS: tsCaptionCollide, Status: "sent", IsFromMe: true,
			MediaID: "v2blob:photo-vac", MimeType: "image/jpeg",
			SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", tsCaptionCollide),
		}); err != nil {
			t.Fatalf("seed photoCanonID: %v", err)
		}
		if _, _, err := store.ReconcileSignalDesktopMessageWithOptions(&Message{
			MessageID: textLocalID, ConversationID: conv, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "vacation", TimestampMS: tsCaptionCollide, Status: "sent", IsFromMe: true,
			SourcePlatform: "signal", SourceID: strings.TrimPrefix(textLocalID, "signal:"),
		}, SignalDesktopReconcileOptions{
			HasSentAt:          true,
			HasDesktopMedia:    true,
			DesktopContentType: "image/jpeg",
			InitialState:       &SignalSyncState{SentAtVerified: true, BodySynthesized: false, BodySynthesizedKnown: true},
		}, func(existing, canonical *Message, _, _, state *SignalSyncState, _ func(string) bool) (bool, string, *SignalSyncState) {
			if existing != nil && canonical != nil && existing.MessageID != canonical.MessageID {
				return true, existing.MessageID, state
			}
			return false, "", state
		}); err != nil {
			t.Fatalf("reconcile caption collision with pathless media: %v", err)
		}
		if keptText, _ := store.GetMessageByID(textLocalID); keptText == nil || keptText.Body != "vacation" {
			t.Fatalf("distinct text row deleted on pathless caption match = %+v", keptText)
		}
	})

	t.Run("ApplySignalEdit prefers signal:sent and verified signal:local over unverified signal:local", func(t *testing.T) {
		store := newTestStore(t)
		const conv = "signal:+15558880011"
		const ts1 = int64(1700000960000)
		const ts2 = int64(1700000970000)
		if err := store.UpsertConversation(&Conversation{
			ConversationID: conv, Name: "Peer", LastMessageTS: ts2, SourcePlatform: "signal",
		}); err != nil {
			t.Fatalf("UpsertConversation: %v", err)
		}

		unverifiedID := signalLocalOutgoingMessageID(conv, ts1)
		sentID := signalVerifiedOutgoingMessageID(conv, ts1)
		for _, m := range []*Message{
			{
				MessageID: unverifiedID, ConversationID: conv, SenderName: "Me", SenderNumber: "+15550001111",
				Body: "text A", TimestampMS: ts1, Status: "sent", IsFromMe: true,
				SourcePlatform: "signal", SourceID: strings.TrimPrefix(unverifiedID, "signal:"),
			},
			{
				MessageID: sentID, ConversationID: conv, SenderName: "Me", SenderNumber: "+15550001111",
				Body: "[Photo]", TimestampMS: ts1, Status: "sent", IsFromMe: true,
				MediaID: "signallocal:photo-b", MimeType: "image/jpeg",
				SourcePlatform: "signal", SourceID: strings.TrimPrefix(sentID, "signal:"),
			},
		} {
			if err := store.UpsertMessage(m); err != nil {
				t.Fatalf("seed %s: %v", m.MessageID, err)
			}
		}

		updated, err := store.ApplySignalEdit(SignalEditParams{
			ConversationID:  conv,
			TargetTimestamp: ts1,
			TargetAuthor:    "+15550001111",
			Body:            "edited caption B",
			EditedAtMS:      ts1 + 500,
			WindowMS:        1000,
			AddressesMatch:  func(a, b string) bool { return a == b },
		})
		if err != nil {
			t.Fatalf("ApplySignalEdit(ts1): %v", err)
		}
		if updated == nil || updated.MessageID != sentID || updated.Body != "edited caption B" {
			t.Fatalf("ApplySignalEdit targeted %+v, want %s", updated, sentID)
		}
		if keptA, _ := store.GetMessageByID(unverifiedID); keptA == nil || keptA.Body != "text A" || keptA.Edited {
			t.Fatalf("unverified local text A overwritten = %+v, want preserved", keptA)
		}

		// Verified signal:local: outranks unverified signal:received: / signal:missing-edit:.
		verifiedLocalID := signalLocalOutgoingMessageID(conv, ts2)
		missingEditID := "signal:missing-edit:older"
		for _, m := range []*Message{
			{
				MessageID: missingEditID, ConversationID: conv, SenderName: "Me", SenderNumber: "+15550001111",
				Body: "placeholder", TimestampMS: ts2, Status: "sent", IsFromMe: true, Edited: true,
				SourcePlatform: "signal", SourceID: "missing-edit:older",
			},
			{
				MessageID: verifiedLocalID, ConversationID: conv, SenderName: "Me", SenderNumber: "+15550001111",
				Body: "verified local", TimestampMS: ts2, Status: "sent", IsFromMe: true,
				SourcePlatform: "signal", SourceID: strings.TrimPrefix(verifiedLocalID, "signal:"),
			},
		} {
			if err := store.UpsertMessage(m); err != nil {
				t.Fatalf("seed %s: %v", m.MessageID, err)
			}
		}
		if _, _, err := store.ReconcileSignalDesktopMessage(&Message{
			MessageID: verifiedLocalID, ConversationID: conv, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "verified local", TimestampMS: ts2, Status: "sent", IsFromMe: true,
			SourcePlatform: "signal", SourceID: strings.TrimPrefix(verifiedLocalID, "signal:"),
		}, true, &SignalSyncState{SentAtVerified: true, BodySynthesizedKnown: true}, func(_, _ *Message, _, _, state *SignalSyncState, _ func(string) bool) (bool, string, *SignalSyncState) {
			return false, "", state
		}); err != nil {
			t.Fatalf("verify local row: %v", err)
		}
		updated2, err := store.ApplySignalEdit(SignalEditParams{
			ConversationID:  conv,
			TargetTimestamp: ts2,
			TargetAuthor:    "+15550001111",
			Body:            "verified edited",
			EditedAtMS:      ts2 + 500,
			WindowMS:        1000,
			AddressesMatch:  func(a, b string) bool { return a == b },
		})
		if err != nil {
			t.Fatalf("ApplySignalEdit(ts2): %v", err)
		}
		if updated2 == nil || updated2.MessageID != verifiedLocalID || updated2.Body != "verified edited" {
			t.Fatalf("ApplySignalEdit(ts2) targeted %+v, want %s", updated2, verifiedLocalID)
		}
	})

	t.Run("late original keeps newer canonical edit over older missing-edit placeholder on sent-sync and incoming", func(t *testing.T) {
		store := newTestStore(t)
		const conv = "signal:+15558880012"
		const tsOut = int64(1700000980000)
		const tsIn = int64(1700000990000)
		if err := store.UpsertConversation(&Conversation{
			ConversationID: conv, Name: "Peer", LastMessageTS: tsIn, SourcePlatform: "signal",
		}); err != nil {
			t.Fatalf("UpsertConversation: %v", err)
		}

		// Sent-sync: older missing-edit placeholder B@tsOut+500 vs newer canonical C@tsOut+1000.
		outPlaceholderID := "signal:missing-edit:out-b"
		outCanonID := fmt.Sprintf("signal:%d", tsOut)
		if err := store.UpdateSignalEditedMessageWithSynthesized(&Message{
			MessageID: outPlaceholderID, ConversationID: conv, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "B", TimestampMS: tsOut, Status: "sent", IsFromMe: true, Edited: true,
			SourcePlatform: "signal", SourceID: "missing-edit:out-b",
		}, tsOut+500, false, true); err != nil {
			t.Fatalf("seed outgoing placeholder B: %v", err)
		}
		if _, _, err := store.ReconcileSignalDesktopMessage(&Message{
			MessageID: outCanonID, ConversationID: conv, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "C longer edit", TimestampMS: tsOut, Status: "sent", IsFromMe: true, Edited: true,
			SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", tsOut),
		}, true, &SignalSyncState{
			SentAtVerified: true, EditCount: 3, LiveEditedAtMS: tsOut + 1000, BodySynthesizedKnown: true,
		}, nil); err != nil {
			t.Fatalf("seed outgoing canonical C: %v", err)
		}
		if _, err := store.RecordSignalSentSyncMessage(SignalSentSyncParams{
			ConversationID:  conv,
			SenderName:      "Me",
			SenderNumber:    "+15550001111",
			Body:            "A",
			TimestampMS:     tsOut,
			SentTimestampMS: tsOut,
			BodyLocalID:     signalLocalOutgoingMessageID(conv, tsOut),
		}); err != nil {
			t.Fatalf("RecordSignalSentSyncMessage(late A): %v", err)
		}
		gotOut, _ := store.GetMessageByID(outCanonID)
		if gotOut == nil || gotOut.Body != "C longer edit" || !gotOut.Edited {
			t.Fatalf("outgoing canonical after late A with older placeholder = %+v, want C longer edit", gotOut)
		}
		if oldPH, _ := store.GetMessageByID(outPlaceholderID); oldPH != nil {
			t.Fatalf("outgoing older placeholder not deleted: %+v", oldPH)
		}
		outState, err := store.GetSignalSyncState(outCanonID)
		if err != nil || outState.LiveEditedAtMS != tsOut+1000 {
			t.Fatalf("outgoing sync state = %+v, %v; want LiveEditedAtMS=%d", outState, err, tsOut+1000)
		}

		// Incoming: older missing-edit placeholder B@tsIn+500 vs newer canonical C@tsIn+1000.
		inPlaceholderID := "signal:missing-edit:in-b"
		inCanonID := fmt.Sprintf("signal:%d", tsIn)
		if err := store.UpdateSignalEditedMessageWithSynthesized(&Message{
			MessageID: inPlaceholderID, ConversationID: conv, SenderName: "Peer", SenderNumber: "+15558880012",
			Body: "B", TimestampMS: tsIn, Status: "received", IsFromMe: false, Edited: true,
			SourcePlatform: "signal", SourceID: "missing-edit:in-b",
		}, tsIn+500, false, true); err != nil {
			t.Fatalf("seed incoming placeholder B: %v", err)
		}
		if _, _, err := store.ReconcileSignalDesktopMessage(&Message{
			MessageID: inCanonID, ConversationID: conv, SenderName: "Peer", SenderNumber: "+15558880012",
			Body: "C longer edit", TimestampMS: tsIn, Status: "received", IsFromMe: false, Edited: true,
			SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", tsIn),
		}, true, &SignalSyncState{
			SentAtVerified: true, EditCount: 3, LiveEditedAtMS: tsIn + 1000, BodySynthesizedKnown: true,
		}, nil); err != nil {
			t.Fatalf("seed incoming canonical C: %v", err)
		}
		if err := store.UpsertSignalIncomingMessage(&Message{
			MessageID: inCanonID, ConversationID: conv, SenderName: "Peer", SenderNumber: "+15558880012",
			Body: "B", TimestampMS: tsIn, Status: "received", IsFromMe: false, Edited: true,
			SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", tsIn),
		}, false, inPlaceholderID); err != nil {
			t.Fatalf("UpsertSignalIncomingMessage(late A merged with older placeholder): %v", err)
		}
		gotIn, _ := store.GetMessageByID(inCanonID)
		if gotIn == nil || gotIn.Body != "C longer edit" || !gotIn.Edited {
			t.Fatalf("incoming canonical after late A with older placeholder = %+v, want C longer edit", gotIn)
		}
		if oldPH, _ := store.GetMessageByID(inPlaceholderID); oldPH != nil {
			t.Fatalf("incoming older placeholder not deleted: %+v", oldPH)
		}
		inState, err := store.GetSignalSyncState(inCanonID)
		if err != nil || inState.LiveEditedAtMS != tsIn+1000 {
			t.Fatalf("incoming sync state = %+v, %v; want LiveEditedAtMS=%d", inState, err, tsIn+1000)
		}
	})

	t.Run("late original preserves removed reaction from missing-edit placeholder including removed last reaction", func(t *testing.T) {
		store := newTestStore(t)
		const conv = "signal:+15558880013"
		const tsInPartial = int64(1700001000000)
		const tsInLast = int64(1700001005000)
		const tsOutPartial = int64(1700001010000)
		const tsOutLast = int64(1700001015000)
		if err := store.UpsertConversation(&Conversation{
			ConversationID: conv, Name: "Peer", LastMessageTS: tsOutLast, SourcePlatform: "signal",
		}); err != nil {
			t.Fatalf("UpsertConversation: %v", err)
		}

		// 1) Incoming partial removal: Desktop edit has ❤️ (Alice) + 👍 (Bob); placeholder had Alice remove ❤️ leaving 👍.
		inPartialPH := "signal:missing-edit:in-partial"
		inPartialCanon := fmt.Sprintf("signal:%d", tsInPartial)
		if err := store.UpdateSignalEditedMessageWithSynthesized(&Message{
			MessageID: inPartialPH, ConversationID: conv, SenderName: "Peer", SenderNumber: "+15558880013",
			Body: "edited PH", TimestampMS: tsInPartial, Status: "received", IsFromMe: false, Edited: true,
			Reactions:      `[{"emoji":"👍","count":1,"actors":["+15557770001"]}]`,
			SourcePlatform: "signal", SourceID: "missing-edit:in-partial",
		}, tsInPartial+500, false, true); err != nil {
			t.Fatalf("seed inPartialPH: %v", err)
		}
		if err := store.UpdateSignalMessageReactions(inPartialPH, "", "+15559990001", "", tsInPartial+800); err != nil {
			t.Fatalf("tombstone Alice on inPartialPH: %v", err)
		}
		if _, _, err := store.ReconcileSignalDesktopMessage(&Message{
			MessageID: inPartialCanon, ConversationID: conv, SenderName: "Peer", SenderNumber: "+15558880013",
			Body: "edited Desktop", TimestampMS: tsInPartial, Status: "received", IsFromMe: false, Edited: true,
			Reactions:      `[{"emoji":"❤️","count":1,"actors":["+15559990001"]},{"emoji":"👍","count":1,"actors":["+15557770001"]}]`,
			SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", tsInPartial),
		}, true, &SignalSyncState{
			SentAtVerified: true, EditCount: 2, LiveEditedAtMS: tsInPartial + 1000, BodySynthesizedKnown: true,
			Reactions: map[string]SignalReactionState{
				"+15559990001": {Source: "desktop", Emoji: "❤️", UpdatedAtMS: tsInPartial + 600},
				"+15557770001": {Source: "desktop", Emoji: "👍", UpdatedAtMS: tsInPartial + 600},
			},
		}, nil); err != nil {
			t.Fatalf("seed inPartialCanon: %v", err)
		}
		if err := store.UpsertSignalIncomingMessage(&Message{
			MessageID: inPartialCanon, ConversationID: conv, SenderName: "Peer", SenderNumber: "+15558880013",
			Body: "edited PH", TimestampMS: tsInPartial, Status: "received", IsFromMe: false, Edited: true,
			Reactions:      `[{"emoji":"👍","count":1,"actors":["+15557770001"]}]`,
			SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", tsInPartial),
		}, false, inPartialPH); err != nil {
			t.Fatalf("UpsertSignalIncomingMessage(partial removal): %v", err)
		}
		gotInPartial, _ := store.GetMessageByID(inPartialCanon)
		if gotInPartial == nil || gotInPartial.Reactions != `[{"emoji":"👍","count":1,"actors":["+15557770001"]}]` {
			t.Fatalf("incoming partial removal reactions = %+v, want only 👍", gotInPartial)
		}

		// 2) Incoming removed last reaction: Desktop edit has Alice ❤️; placeholder removed Alice ❤️ (reactions="").
		inLastPH := "signal:missing-edit:in-last"
		inLastCanon := fmt.Sprintf("signal:%d", tsInLast)
		if err := store.UpdateSignalEditedMessageWithSynthesized(&Message{
			MessageID: inLastPH, ConversationID: conv, SenderName: "Peer", SenderNumber: "+15558880013",
			Body: "edited PH", TimestampMS: tsInLast, Status: "received", IsFromMe: false, Edited: true,
			SourcePlatform: "signal", SourceID: "missing-edit:in-last",
		}, tsInLast+500, false, true); err != nil {
			t.Fatalf("seed inLastPH: %v", err)
		}
		if err := store.UpdateSignalMessageReactions(inLastPH, "", "+15559990001", "", tsInLast+800); err != nil {
			t.Fatalf("tombstone Alice on inLastPH: %v", err)
		}
		if _, _, err := store.ReconcileSignalDesktopMessage(&Message{
			MessageID: inLastCanon, ConversationID: conv, SenderName: "Peer", SenderNumber: "+15558880013",
			Body: "edited Desktop", TimestampMS: tsInLast, Status: "received", IsFromMe: false, Edited: true,
			Reactions:      `[{"emoji":"❤️","count":1,"actors":["+15559990001"]}]`,
			SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", tsInLast),
		}, true, &SignalSyncState{
			SentAtVerified: true, EditCount: 2, LiveEditedAtMS: tsInLast + 1000, BodySynthesizedKnown: true,
			Reactions: map[string]SignalReactionState{
				"+15559990001": {Source: "desktop", Emoji: "❤️", UpdatedAtMS: tsInLast + 600},
			},
		}, nil); err != nil {
			t.Fatalf("seed inLastCanon: %v", err)
		}
		if err := store.UpsertSignalIncomingMessage(&Message{
			MessageID: inLastCanon, ConversationID: conv, SenderName: "Peer", SenderNumber: "+15558880013",
			Body: "edited PH", TimestampMS: tsInLast, Status: "received", IsFromMe: false, Edited: true,
			SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", tsInLast),
		}, false, inLastPH); err != nil {
			t.Fatalf("UpsertSignalIncomingMessage(removed last reaction): %v", err)
		}
		gotInLast, _ := store.GetMessageByID(inLastCanon)
		if gotInLast == nil || gotInLast.Reactions != "" {
			t.Fatalf("incoming removed last reaction = %+v, want empty reactions", gotInLast)
		}

		// 3) Sent-sync partial removal: Desktop edit has ❤️ (Alice) + 👍 (Bob); placeholder removed Alice ❤️ leaving 👍.
		outPartialPH := "signal:missing-edit:out-partial"
		outPartialCanon := fmt.Sprintf("signal:%d", tsOutPartial)
		if err := store.UpdateSignalEditedMessageWithSynthesized(&Message{
			MessageID: outPartialPH, ConversationID: conv, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "edited PH", TimestampMS: tsOutPartial, Status: "sent", IsFromMe: true, Edited: true,
			Reactions:      `[{"emoji":"👍","count":1,"actors":["+15557770001"]}]`,
			SourcePlatform: "signal", SourceID: "missing-edit:out-partial",
		}, tsOutPartial+500, false, true); err != nil {
			t.Fatalf("seed outPartialPH: %v", err)
		}
		if err := store.UpdateSignalMessageReactions(outPartialPH, "", "+15559990001", "", tsOutPartial+800); err != nil {
			t.Fatalf("tombstone Alice on outPartialPH: %v", err)
		}
		if _, _, err := store.ReconcileSignalDesktopMessage(&Message{
			MessageID: outPartialCanon, ConversationID: conv, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "edited Desktop", TimestampMS: tsOutPartial, Status: "sent", IsFromMe: true, Edited: true,
			Reactions:      `[{"emoji":"❤️","count":1,"actors":["+15559990001"]},{"emoji":"👍","count":1,"actors":["+15557770001"]}]`,
			SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", tsOutPartial),
		}, true, &SignalSyncState{
			SentAtVerified: true, EditCount: 2, LiveEditedAtMS: tsOutPartial + 1000, BodySynthesizedKnown: true,
			Reactions: map[string]SignalReactionState{
				"+15559990001": {Source: "desktop", Emoji: "❤️", UpdatedAtMS: tsOutPartial + 600},
				"+15557770001": {Source: "desktop", Emoji: "👍", UpdatedAtMS: tsOutPartial + 600},
			},
		}, nil); err != nil {
			t.Fatalf("seed outPartialCanon: %v", err)
		}
		if _, err := store.RecordSignalSentSyncMessage(SignalSentSyncParams{
			ConversationID:     conv,
			SenderName:         "Me",
			SenderNumber:       "+15550001111",
			Body:               "orig",
			TimestampMS:        tsOutPartial,
			SentTimestampMS:    tsOutPartial,
			BodyLocalID:        signalLocalOutgoingMessageID(conv, tsOutPartial),
			MissingEditAccount: "+15550001111",
			AddressesMatch:     func(a, b string) bool { return a == b },
		}); err != nil {
			t.Fatalf("RecordSignalSentSyncMessage(partial removal): %v", err)
		}
		gotOutPartial, _ := store.GetMessageByID(outPartialCanon)
		if gotOutPartial == nil || gotOutPartial.Reactions != `[{"emoji":"👍","count":1,"actors":["+15557770001"]}]` {
			t.Fatalf("sent-sync partial removal reactions = %+v, want only 👍", gotOutPartial)
		}

		// 4) Sent-sync removed last reaction: Desktop edit has Alice ❤️; placeholder removed Alice ❤️ (reactions="").
		outLastPH := "signal:missing-edit:out-last"
		outLastCanon := fmt.Sprintf("signal:%d", tsOutLast)
		if err := store.UpdateSignalEditedMessageWithSynthesized(&Message{
			MessageID: outLastPH, ConversationID: conv, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "edited PH", TimestampMS: tsOutLast, Status: "sent", IsFromMe: true, Edited: true,
			SourcePlatform: "signal", SourceID: "missing-edit:out-last",
		}, tsOutLast+500, false, true); err != nil {
			t.Fatalf("seed outLastPH: %v", err)
		}
		if err := store.UpdateSignalMessageReactions(outLastPH, "", "+15559990001", "", tsOutLast+800); err != nil {
			t.Fatalf("tombstone Alice on outLastPH: %v", err)
		}
		if _, _, err := store.ReconcileSignalDesktopMessage(&Message{
			MessageID: outLastCanon, ConversationID: conv, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "edited Desktop", TimestampMS: tsOutLast, Status: "sent", IsFromMe: true, Edited: true,
			Reactions:      `[{"emoji":"❤️","count":1,"actors":["+15559990001"]}]`,
			SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", tsOutLast),
		}, true, &SignalSyncState{
			SentAtVerified: true, EditCount: 2, LiveEditedAtMS: tsOutLast + 1000, BodySynthesizedKnown: true,
			Reactions: map[string]SignalReactionState{
				"+15559990001": {Source: "desktop", Emoji: "❤️", UpdatedAtMS: tsOutLast + 600},
			},
		}, nil); err != nil {
			t.Fatalf("seed outLastCanon: %v", err)
		}
		if _, err := store.RecordSignalSentSyncMessage(SignalSentSyncParams{
			ConversationID:     conv,
			SenderName:         "Me",
			SenderNumber:       "+15550001111",
			Body:               "orig",
			TimestampMS:        tsOutLast,
			SentTimestampMS:    tsOutLast,
			BodyLocalID:        signalLocalOutgoingMessageID(conv, tsOutLast),
			MissingEditAccount: "+15550001111",
			AddressesMatch:     func(a, b string) bool { return a == b },
		}); err != nil {
			t.Fatalf("RecordSignalSentSyncMessage(removed last reaction): %v", err)
		}
		gotOutLast, _ := store.GetMessageByID(outLastCanon)
		if gotOutLast == nil || gotOutLast.Reactions != "" {
			t.Fatalf("sent-sync removed last reaction = %+v, want empty reactions", gotOutLast)
		}
	})

	t.Run("dedupeSignalMessages on restart keeps newest edit body, placeholder flags, and FTS entry", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "messages.db")
		store, err := New(dbPath)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		const conv = "signal:+15558880014"
		const ts1 = int64(1700001020000)
		const ts2 = int64(1700001025000)
		if err := store.UpsertConversation(&Conversation{
			ConversationID: conv, Name: "Peer", LastMessageTS: ts2, SourcePlatform: "signal",
		}); err != nil {
			t.Fatalf("UpsertConversation: %v", err)
		}

		// Case 1: Bridge stored newest edit "[Photo]" (synthesized placeholder at T+2000) in missing-edit placeholder,
		// importer added longer, older edit "longer older edit B" (non-synthesized at T+1000) under winner ID.
		olderWinnerID := fmt.Sprintf("signal:%d", ts1)
		newerDupID := "signal:missing-edit:newest-c"
		if err := store.UpdateSignalEditedMessageWithSynthesized(&Message{
			MessageID: newerDupID, ConversationID: conv, SenderName: "Peer", SenderNumber: "+15558880014",
			Body: "newest C", TimestampMS: ts1, Status: "received", Edited: true,
			SourcePlatform: "signal", SourceID: "missing-edit:newest-c",
		}, ts1+2000, true, true); err != nil {
			t.Fatalf("seed newerDupID: %v", err)
		}
		if err := store.UpdateSignalEditedMessageWithSynthesized(&Message{
			MessageID: olderWinnerID, ConversationID: conv, SenderName: "Peer", SenderNumber: "+15558880014",
			Body: "longer older edit B", TimestampMS: ts1, Status: "received", Edited: true,
			SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", ts1),
		}, ts1+1000, false, true); err != nil {
			t.Fatalf("seed olderWinnerID: %v", err)
		}

		// Case 2: Winner already holds newer edit "longer newest edit C" (BodySynthesizedKnown=false), dup holds older synthesized "[Photo]".
		newerWinnerID := fmt.Sprintf("signal:%d", ts2)
		olderDupID := "signal:missing-edit:older-b"
		if err := store.UpdateSignalEditedMessageWithSynthesized(&Message{
			MessageID: newerWinnerID, ConversationID: conv, SenderName: "Peer", SenderNumber: "+15558880014",
			Body: "longer newest edit C", TimestampMS: ts2, Status: "received", Edited: true,
			SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", ts2),
		}, ts2+2000, false, false); err != nil {
			t.Fatalf("seed newerWinnerID: %v", err)
		}
		if err := store.UpdateSignalEditedMessageWithSynthesized(&Message{
			MessageID: olderDupID, ConversationID: conv, SenderName: "Peer", SenderNumber: "+15558880014",
			Body: "[Photo]", TimestampMS: ts2, Status: "received", Edited: true,
			SourcePlatform: "signal", SourceID: "missing-edit:older-b",
		}, ts2+1000, true, true); err != nil {
			t.Fatalf("seed olderDupID: %v", err)
		}

		if err := store.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		reopened, err := New(dbPath)
		if err != nil {
			t.Fatalf("reopen New: %v", err)
		}
		defer reopened.Close()

		got1, _ := reopened.GetMessageByID(olderWinnerID)
		if got1 == nil || got1.Body != "newest C" || !got1.Edited {
			t.Fatalf("winner after dedupe = %+v, want newest C", got1)
		}
		if gone, _ := reopened.GetMessageByID(newerDupID); gone != nil {
			t.Fatalf("dup placeholder still present: %+v", gone)
		}
		st1, err := reopened.GetSignalSyncState(olderWinnerID)
		if err != nil || st1.LiveEditedAtMS != ts1+2000 || !st1.BodySynthesized || !st1.BodySynthesizedKnown {
			t.Fatalf("winner sync state = (%+v, %v), want LiveEditedAtMS=%d BodySynthesized=true Known=true", st1, err, ts1+2000)
		}
		oldHits, err := reopened.SearchMessages("longer older edit B", "", 10)
		if err != nil || len(oldHits) != 0 {
			t.Fatalf("SearchMessages(old body) = (%+v, %v), want 0 hits", oldHits, err)
		}
		newHits, err := reopened.SearchMessages("newest C", "", 10)
		if err != nil || len(newHits) != 1 || newHits[0].MessageID != olderWinnerID {
			t.Fatalf("SearchMessages(newest C) = (%+v, %v), want [%s]", newHits, err, olderWinnerID)
		}

		got2, _ := reopened.GetMessageByID(newerWinnerID)
		if got2 == nil || got2.Body != "longer newest edit C" {
			t.Fatalf("newer winner2 = %+v, want longer newest edit C", got2)
		}
		st2, err := reopened.GetSignalSyncState(newerWinnerID)
		if err != nil || st2.LiveEditedAtMS != ts2+2000 || st2.BodySynthesized || st2.BodySynthesizedKnown {
			t.Fatalf("newer winner2 sync state = (%+v, %v), want LiveEditedAtMS=%d BodySynthesized=false Known=false", st2, err, ts2+2000)
		}
	})

	t.Run("ApplySignalEdit accepts senderless verified outgoing rows for own account and prefers uncertain window over different verified", func(t *testing.T) {
		store := newTestStore(t)
		const conv = "signal:+15558880015"
		const ts = int64(1700001030000)
		const tsWin = int64(1700001040000)
		if err := store.UpsertConversation(&Conversation{
			ConversationID: conv, Name: "Peer", LastMessageTS: tsWin, SourcePlatform: "signal",
		}); err != nil {
			t.Fatalf("UpsertConversation: %v", err)
		}

		// P2 #3: unverified text A with sender vs verified photo B without sender (CLI import without --account).
		unverifiedTextID := signalLocalOutgoingMessageID(conv, ts)
		verifiedPhotoID := signalVerifiedOutgoingMessageID(conv, ts)
		for _, m := range []*Message{
			{
				MessageID: unverifiedTextID, ConversationID: conv, SenderName: "Me", SenderNumber: "+15550001111",
				Body: "text A", TimestampMS: ts, Status: "sent", IsFromMe: true,
				SourcePlatform: "signal", SourceID: strings.TrimPrefix(unverifiedTextID, "signal:"),
			},
			{
				MessageID: verifiedPhotoID, ConversationID: conv, SenderName: "Me", SenderNumber: "",
				Body: "[Photo]", TimestampMS: ts, Status: "sent", IsFromMe: true,
				MediaID: "signallocal:photo-no-sender", MimeType: "image/jpeg",
				SourcePlatform: "signal", SourceID: strings.TrimPrefix(verifiedPhotoID, "signal:"),
			},
		} {
			if err := store.UpsertMessage(m); err != nil {
				t.Fatalf("seed %s: %v", m.MessageID, err)
			}
		}
		// Incoming edit (TargetIsFromMe=false) from another author must NOT pick senderless outgoing row.
		if _, err := store.ApplySignalEdit(SignalEditParams{
			ConversationID:  conv,
			TargetTimestamp: ts,
			TargetAuthor:    "+15558880015",
			TargetIsFromMe:  false,
			Body:            "wrong author edit",
			EditedAtMS:      ts + 400,
			WindowMS:        1000,
			AddressesMatch:  func(a, b string) bool { return a == b },
		}); !errors.Is(err, ErrSignalEditTargetNotFound) {
			t.Fatalf("ApplySignalEdit(other author) err = %v, want ErrSignalEditTargetNotFound", err)
		}
		// Own-account sent-sync edit (TargetIsFromMe=true) picks verified senderless photo B over unverified text A.
		updatedOwn, err := store.ApplySignalEdit(SignalEditParams{
			ConversationID:  conv,
			TargetTimestamp: ts,
			TargetAuthor:    "+15550001111",
			TargetIsFromMe:  true,
			Body:            "photo B edited",
			EditedAtMS:      ts + 500,
			WindowMS:        1000,
			AddressesMatch:  func(a, b string) bool { return a == b },
		})
		if err != nil {
			t.Fatalf("ApplySignalEdit(own account senderless): %v", err)
		}
		if updatedOwn == nil || updatedOwn.MessageID != verifiedPhotoID {
			t.Fatalf("ApplySignalEdit(own account) targeted %+v, want %s", updatedOwn, verifiedPhotoID)
		}
		if keptA, _ := store.GetMessageByID(unverifiedTextID); keptA == nil || keptA.Body != "text A" || keptA.Edited {
			t.Fatalf("unverified text A altered = %+v, want untouched", keptA)
		}

		// P2 #6: In 15s window, message A has uncertain received time tsWin-500 vs same author's message B with verified tsWin+500.
		uncertainAID := "signal:received:uncertain-a"
		verifiedBID := fmt.Sprintf("signal:%d", tsWin+500)
		for _, m := range []*Message{
			{
				MessageID: uncertainAID, ConversationID: conv, SenderName: "Peer", SenderNumber: "+15558880015",
				Body: "uncertain A", TimestampMS: tsWin - 500, Status: "received",
				SourcePlatform: "signal", SourceID: "received:uncertain-a",
			},
			{
				MessageID: verifiedBID, ConversationID: conv, SenderName: "Peer", SenderNumber: "+15558880015",
				Body: "verified B", TimestampMS: tsWin + 500, Status: "received",
				SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", tsWin+500),
			},
		} {
			if err := store.UpsertMessage(m); err != nil {
				t.Fatalf("seed %s: %v", m.MessageID, err)
			}
		}
		updatedWin, err := store.ApplySignalEdit(SignalEditParams{
			ConversationID:  conv,
			TargetTimestamp: tsWin,
			TargetAuthor:    "+15558880015",
			Body:            "uncertain A edited",
			EditedAtMS:      tsWin + 1500,
			WindowMS:        15000,
			AddressesMatch:  func(a, b string) bool { return a == b },
		})
		if err != nil {
			t.Fatalf("ApplySignalEdit(window): %v", err)
		}
		if updatedWin == nil || updatedWin.MessageID != uncertainAID {
			t.Fatalf("ApplySignalEdit(window) targeted %+v, want %s", updatedWin, uncertainAID)
		}
		if keptB, _ := store.GetMessageByID(verifiedBID); keptB == nil || keptB.Body != "verified B" || keptB.Edited {
			t.Fatalf("different verified message B altered = %+v, want untouched", keptB)
		}
	})
}
