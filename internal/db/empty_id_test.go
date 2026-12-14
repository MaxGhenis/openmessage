package db

import (
	"errors"
	"testing"
)

func TestStoreRejectsEmptyIDs(t *testing.T) {
	store := newTestStore(t)

	for _, badID := range []string{"", "   ", "\t\n"} {
		if err := store.UpsertConversation(&Conversation{
			ConversationID: badID,
			Name:           "Mia Beveridge",
			LastMessageTS:  1797273584252,
		}); !errors.Is(err, ErrEmptyConversationID) {
			t.Fatalf("UpsertConversation(%q) err = %v, want ErrEmptyConversationID", badID, err)
		}
		if inserted, err := store.InsertConversationIfAbsent(&Conversation{
			ConversationID: badID,
			Name:           "Mia Beveridge",
		}); inserted || !errors.Is(err, ErrEmptyConversationID) {
			t.Fatalf("InsertConversationIfAbsent(%q) = (%v, %v), want (false, ErrEmptyConversationID)", badID, inserted, err)
		}
		if err := store.ApplyConversationSnapshot(&Conversation{
			ConversationID: badID,
			Name:           "Mia Beveridge",
			LastMessageTS:  1797273584252,
		}); !errors.Is(err, ErrEmptyConversationID) {
			t.Fatalf("ApplyConversationSnapshot(%q) err = %v, want ErrEmptyConversationID", badID, err)
		}

		if err := store.UpsertMessage(&Message{
			MessageID:      badID,
			ConversationID: "1",
			Body:           "photo",
			IsFromMe:       true,
			Status:         "OUTGOING_DELIVERED",
			TimestampMS:    1797273584252,
		}); !errors.Is(err, ErrEmptyMessageID) {
			t.Fatalf("UpsertMessage(msgID=%q) err = %v, want ErrEmptyMessageID", badID, err)
		}
		if err := store.UpsertMessage(&Message{
			MessageID:      "m1",
			ConversationID: badID,
			Body:           "photo",
			IsFromMe:       true,
			Status:         "OUTGOING_DELIVERED",
			TimestampMS:    1797273584252,
		}); !errors.Is(err, ErrEmptyConversationID) {
			t.Fatalf("UpsertMessage(convID=%q) err = %v, want ErrEmptyConversationID", badID, err)
		}

		if _, err := store.RecordOutgoingMessageForWireTmpID(&Message{
			MessageID:      badID,
			ConversationID: "1",
			Body:           "hi",
			IsFromMe:       true,
			Status:         "OUTGOING_SENDING",
			TimestampMS:    1797273584252,
		}, "tmp_1", ""); !errors.Is(err, ErrEmptyMessageID) {
			t.Fatalf("RecordOutgoingMessageForWireTmpID(msgID=%q) err = %v, want ErrEmptyMessageID", badID, err)
		}
		if _, err := store.RecordOutgoingMessageForWireTmpID(&Message{
			MessageID:      "tmp_1",
			ConversationID: badID,
			Body:           "hi",
			IsFromMe:       true,
			Status:         "OUTGOING_SENDING",
			TimestampMS:    1797273584252,
		}, "tmp_1", ""); !errors.Is(err, ErrEmptyConversationID) {
			t.Fatalf("RecordOutgoingMessageForWireTmpID(convID=%q) err = %v, want ErrEmptyConversationID", badID, err)
		}

		if _, err := store.StoreGoogleMessageAndReconcile(&Message{
			MessageID:      badID,
			ConversationID: "1",
			Body:           "photo",
			IsFromMe:       true,
			Status:         "OUTGOING_DELIVERED",
			TimestampMS:    1797273584252,
		}, "", true); !errors.Is(err, ErrEmptyMessageID) {
			t.Fatalf("StoreGoogleMessageAndReconcile(msgID=%q) err = %v, want ErrEmptyMessageID", badID, err)
		}
		if _, err := store.StoreGoogleMessageAndReconcile(&Message{
			MessageID:      "m1",
			ConversationID: badID,
			Body:           "photo",
			IsFromMe:       true,
			Status:         "OUTGOING_DELIVERED",
			TimestampMS:    1797273584252,
		}, "", true); !errors.Is(err, ErrEmptyConversationID) {
			t.Fatalf("StoreGoogleMessageAndReconcile(convID=%q) err = %v, want ErrEmptyConversationID", badID, err)
		}
	}

	convs, err := store.ListConversations(50)
	if err != nil {
		t.Fatalf("ListConversations: %v", err)
	}
	if len(convs) != 0 {
		t.Fatalf("expected 0 conversations, got %d", len(convs))
	}
	count, err := store.MessageCount("")
	if err != nil {
		t.Fatalf("MessageCount: %v", err)
	}
	if count != 0 {
		t.Fatalf("expected 0 messages, got %d", count)
	}
}

func TestRepairLegacyArtifactsRemovesEmptyIDPhantomRows(t *testing.T) {
	store := newTestStore(t)

	// Seed a real conversation + message alongside phantom empty-ID rows written
	// by older builds before empty-ID guards existed.
	if err := store.UpsertConversation(&Conversation{
		ConversationID:  "1",
		Name:            "Mia Beveridge",
		SourcePlatform:  "sms",
		DisplayProtocol: "RCS",
		LastMessageTS:   1797273584252,
	}); err != nil {
		t.Fatalf("UpsertConversation real: %v", err)
	}
	if err := store.UpsertMessage(&Message{
		MessageID:      "41208",
		ConversationID: "1",
		Body:           "real message",
		IsFromMe:       true,
		Status:         "OUTGOING_DELIVERED",
		TimestampMS:    1797273584252,
	}); err != nil {
		t.Fatalf("UpsertMessage real: %v", err)
	}

	if _, err := store.db.Exec(`
		INSERT INTO conversations (conversation_id, name, is_group, participants, last_message_ts, unread_count, source_platform, display_protocol)
		VALUES ('', 'Mia Beveridge', 0, '[]', 1797273584252, 0, 'sms', '')
	`); err != nil {
		t.Fatalf("seed phantom conversation: %v", err)
	}
	if _, err := store.db.Exec(`
		INSERT INTO messages (message_id, conversation_id, body, timestamp_ms, status, is_from_me, source_platform)
		VALUES ('', '', 'phantom photo', 1797273584252, 'OUTGOING_DELIVERED', 1, 'sms')
	`); err != nil {
		t.Fatalf("seed phantom message: %v", err)
	}
	if _, err := store.db.Exec(`
		INSERT INTO drafts (draft_id, conversation_id, body, created_at)
		VALUES ('d-empty', '', 'orphan draft', 1797273584252)
	`); err != nil {
		t.Fatalf("seed phantom draft: %v", err)
	}

	report, err := store.RepairLegacyArtifacts()
	if err != nil {
		t.Fatalf("RepairLegacyArtifacts: %v", err)
	}
	if report.DeletedEmptyIDConversations != 1 {
		t.Fatalf("DeletedEmptyIDConversations = %d, want 1", report.DeletedEmptyIDConversations)
	}
	if report.DeletedEmptyIDMessages != 1 {
		t.Fatalf("DeletedEmptyIDMessages = %d, want 1", report.DeletedEmptyIDMessages)
	}

	convs, err := store.ListConversations(50)
	if err != nil {
		t.Fatalf("ListConversations: %v", err)
	}
	if len(convs) != 1 || convs[0].ConversationID != "1" {
		t.Fatalf("remaining conversations = %+v, want only conversation_id=1", convs)
	}

	msgs, err := store.SearchMessages("real", "", 10)
	if err != nil {
		t.Fatalf("SearchMessages: %v", err)
	}
	if len(msgs) != 1 || msgs[0].MessageID != "41208" {
		t.Fatalf("FTS search after repair = %+v, want only 41208", msgs)
	}
}
