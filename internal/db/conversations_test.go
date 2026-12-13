package db

import (
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
)

func TestUpsertConversation_InsertAndUpdate(t *testing.T) {
	store := newTestStore(t)

	t.Run("insert new conversation", func(t *testing.T) {
		conv := &Conversation{
			ConversationID: "conv-1",
			Name:           "Alice",
			IsGroup:        false,
			Participants:   `[{"name":"Alice","number":"+15551234567"}]`,
			LastMessageTS:  1000,
			UnreadCount:    3,
		}
		if err := store.UpsertConversation(conv); err != nil {
			t.Fatalf("upsert: %v", err)
		}

		got, err := store.GetConversation("conv-1")
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		if got.Name != "Alice" {
			t.Errorf("name: got %q, want %q", got.Name, "Alice")
		}
		if got.IsGroup {
			t.Error("is_group: got true, want false")
		}
		if got.Participants != `[{"name":"Alice","number":"+15551234567"}]` {
			t.Errorf("participants: got %q", got.Participants)
		}
		if got.LastMessageTS != 1000 {
			t.Errorf("last_message_ts: got %d, want 1000", got.LastMessageTS)
		}
		if got.UnreadCount != 3 {
			t.Errorf("unread_count: got %d, want 3", got.UnreadCount)
		}
	})

	t.Run("update existing conversation", func(t *testing.T) {
		conv := &Conversation{
			ConversationID: "conv-1",
			Name:           "Alice Smith",
			IsGroup:        false,
			Participants:   `[{"name":"Alice Smith","number":"+15551234567"}]`,
			LastMessageTS:  2000,
			UnreadCount:    0,
		}
		if err := store.UpsertConversation(conv); err != nil {
			t.Fatalf("upsert update: %v", err)
		}

		got, err := store.GetConversation("conv-1")
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		if got.Name != "Alice Smith" {
			t.Errorf("name after update: got %q, want %q", got.Name, "Alice Smith")
		}
		if got.LastMessageTS != 2000 {
			t.Errorf("last_message_ts after update: got %d, want 2000", got.LastMessageTS)
		}
		if got.UnreadCount != 0 {
			t.Errorf("unread_count after update: got %d, want 0", got.UnreadCount)
		}
	})

	t.Run("upsert group conversation", func(t *testing.T) {
		conv := &Conversation{
			ConversationID: "group-1",
			Name:           "Family Chat",
			IsGroup:        true,
			Participants:   `[{"name":"Alice"},{"name":"Bob"},{"name":"Charlie"}]`,
			LastMessageTS:  3000,
			UnreadCount:    5,
		}
		if err := store.UpsertConversation(conv); err != nil {
			t.Fatalf("upsert group: %v", err)
		}

		got, err := store.GetConversation("group-1")
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		if !got.IsGroup {
			t.Error("is_group: got false, want true")
		}
		if got.Name != "Family Chat" {
			t.Errorf("name: got %q, want %q", got.Name, "Family Chat")
		}
	})
}

func TestConversationNotificationModeLifecycle(t *testing.T) {
	store := newTestStore(t)

	if err := store.UpsertConversation(&Conversation{
		ConversationID:   "conv-muted",
		Name:             "Muted",
		LastMessageTS:    1000,
		NotificationMode: NotificationModeMentions,
	}); err != nil {
		t.Fatalf("upsert: %v", err)
	}

	got, err := store.GetConversation("conv-muted")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.NotificationMode != NotificationModeMentions {
		t.Fatalf("notification_mode = %q, want %q", got.NotificationMode, NotificationModeMentions)
	}

	if err := store.UpsertConversation(&Conversation{
		ConversationID: "conv-muted",
		Name:           "Muted renamed",
		LastMessageTS:  2000,
	}); err != nil {
		t.Fatalf("upsert update: %v", err)
	}

	got, err = store.GetConversation("conv-muted")
	if err != nil {
		t.Fatalf("get after update: %v", err)
	}
	if got.NotificationMode != NotificationModeMentions {
		t.Fatalf("notification_mode after update = %q, want %q", got.NotificationMode, NotificationModeMentions)
	}

	if err := store.SetConversationNotificationMode("conv-muted", NotificationModeMuted); err != nil {
		t.Fatalf("SetConversationNotificationMode(): %v", err)
	}
	got, err = store.GetConversation("conv-muted")
	if err != nil {
		t.Fatalf("get after set: %v", err)
	}
	if got.NotificationMode != NotificationModeMuted {
		t.Fatalf("notification_mode after set = %q, want %q", got.NotificationMode, NotificationModeMuted)
	}

	if err := store.SetConversationNotificationMode("conv-muted", "loud"); err == nil {
		t.Fatal("expected invalid notification mode error")
	}
}

func TestConversationFavoriteLifecycle(t *testing.T) {
	store := newTestStore(t)

	if err := store.UpsertConversation(&Conversation{
		ConversationID: "conv-favorite",
		Name:           "Favorite",
		LastMessageTS:  1000,
	}); err != nil {
		t.Fatalf("upsert: %v", err)
	}

	got, err := store.GetConversation("conv-favorite")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.IsFavorite {
		t.Fatal("new conversation should not be favorite by default")
	}

	if err := store.SetConversationFavorite("conv-favorite", true); err != nil {
		t.Fatalf("SetConversationFavorite(true): %v", err)
	}
	got, err = store.GetConversation("conv-favorite")
	if err != nil {
		t.Fatalf("get after favorite: %v", err)
	}
	if !got.IsFavorite {
		t.Fatal("conversation should be favorite after set")
	}

	if err := store.UpsertConversation(&Conversation{
		ConversationID: "conv-favorite",
		Name:           "Favorite renamed",
		LastMessageTS:  2000,
	}); err != nil {
		t.Fatalf("upsert update: %v", err)
	}
	got, err = store.GetConversation("conv-favorite")
	if err != nil {
		t.Fatalf("get after update: %v", err)
	}
	if !got.IsFavorite {
		t.Fatal("sync-style upsert should preserve favorite state")
	}

	if err := store.SetConversationFavorite("conv-favorite", false); err != nil {
		t.Fatalf("SetConversationFavorite(false): %v", err)
	}
	got, err = store.GetConversation("conv-favorite")
	if err != nil {
		t.Fatalf("get after unfavorite: %v", err)
	}
	if got.IsFavorite {
		t.Fatal("conversation should not be favorite after clearing")
	}

	if err := store.SetConversationFavorite("missing-favorite", true); err != sql.ErrNoRows {
		t.Fatalf("SetConversationFavorite missing = %v, want sql.ErrNoRows", err)
	}
}

func TestSetConversationTabValidatesTargets(t *testing.T) {
	store := newTestStore(t)
	for _, id := range []string{"conv-1", "conv-2"} {
		if err := store.UpsertConversation(&Conversation{
			ConversationID: id,
			Name:           id,
			LastMessageTS:  1000,
		}); err != nil {
			t.Fatalf("seed %s: %v", id, err)
		}
	}
	custom, err := store.CreateTab("Follow up")
	if err != nil {
		t.Fatalf("CreateTab: %v", err)
	}

	for _, tc := range []struct {
		name string
		tab  string
	}{
		{name: "inbox", tab: TabInbox},
		{name: "archive", tab: TabArchive},
		{name: "custom", tab: custom.TabID},
		{name: "trimmed custom", tab: "  " + custom.TabID + "  "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := store.SetConversationTab("conv-1", tc.tab); err != nil {
				t.Fatalf("SetConversationTab(%q): %v", tc.tab, err)
			}
		})
	}

	if err := store.SetConversationTab("conv-1", "missing-tab"); err == nil {
		t.Fatal("expected unknown single tab target error")
	}
	if err := store.SetConversationsTab([]string{"conv-1", "conv-2"}, "missing-tab"); err == nil {
		t.Fatal("expected unknown bulk tab target error")
	}
	if err := store.SetConversationsTab([]string{"conv-1", "conv-2"}, custom.TabID); err != nil {
		t.Fatalf("SetConversationsTab(custom): %v", err)
	}
}

func TestGetConversation_NotFound(t *testing.T) {
	store := newTestStore(t)

	_, err := store.GetConversation("nonexistent")
	if err == nil {
		t.Error("expected error for nonexistent conversation, got nil")
	}
}

func TestListConversations_Ordering(t *testing.T) {
	store := newTestStore(t)

	// Insert conversations with varying timestamps (out of order).
	conversations := []Conversation{
		{ConversationID: "c-old", Name: "Old", LastMessageTS: 1000},
		{ConversationID: "c-new", Name: "New", LastMessageTS: 5000},
		{ConversationID: "c-mid", Name: "Middle", LastMessageTS: 3000},
		{ConversationID: "c-newest", Name: "Newest", LastMessageTS: 8000},
		{ConversationID: "c-ancient", Name: "Ancient", LastMessageTS: 100},
	}
	for i := range conversations {
		if err := store.UpsertConversation(&conversations[i]); err != nil {
			t.Fatalf("upsert: %v", err)
		}
	}

	t.Run("returns all ordered by last_message_ts DESC", func(t *testing.T) {
		got, err := store.ListConversations(100)
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		if len(got) != 5 {
			t.Fatalf("count: got %d, want 5", len(got))
		}
		expectedOrder := []string{"Newest", "New", "Middle", "Old", "Ancient"}
		for i, name := range expectedOrder {
			if got[i].Name != name {
				t.Errorf("position %d: got %q, want %q", i, got[i].Name, name)
			}
		}
	})

	t.Run("limit constrains results", func(t *testing.T) {
		got, err := store.ListConversations(2)
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		if len(got) != 2 {
			t.Fatalf("count: got %d, want 2", len(got))
		}
		if got[0].Name != "Newest" {
			t.Errorf("first: got %q, want Newest", got[0].Name)
		}
		if got[1].Name != "New" {
			t.Errorf("second: got %q, want New", got[1].Name)
		}
	})

	t.Run("favorite outside limit is still returned", func(t *testing.T) {
		if err := store.SetConversationFavorite("c-ancient", true); err != nil {
			t.Fatalf("favorite ancient: %v", err)
		}
		got, err := store.ListConversations(2)
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		if len(got) != 3 {
			t.Fatalf("count: got %d, want 3", len(got))
		}
		if got[0].Name != "Newest" || got[1].Name != "New" || got[2].Name != "Ancient" {
			t.Fatalf("order = [%s %s %s], want [Newest New Ancient]", got[0].Name, got[1].Name, got[2].Name)
		}
	})

	t.Run("limit zero returns empty", func(t *testing.T) {
		got, err := store.ListConversations(0)
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		if len(got) != 0 {
			t.Errorf("count: got %d, want 0", len(got))
		}
	})
}

func TestListConversations_Empty(t *testing.T) {
	store := newTestStore(t)

	got, err := store.ListConversations(100)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("count: got %d, want 0", len(got))
	}
}

func TestUpdateConversationTimestamp(t *testing.T) {
	store := newTestStore(t)

	store.UpsertConversation(&Conversation{
		ConversationID: "conv-ts",
		Name:           "Timestamp Test",
		LastMessageTS:  1000,
	})

	t.Run("updates timestamp", func(t *testing.T) {
		if err := store.UpdateConversationTimestamp("conv-ts", 9999); err != nil {
			t.Fatalf("update ts: %v", err)
		}

		got, err := store.GetConversation("conv-ts")
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		if got.LastMessageTS != 9999 {
			t.Errorf("last_message_ts: got %d, want 9999", got.LastMessageTS)
		}
	})

	t.Run("update on nonexistent conversation does not error", func(t *testing.T) {
		// SQLite UPDATE with no matching rows is not an error.
		if err := store.UpdateConversationTimestamp("no-such-id", 5000); err != nil {
			t.Fatalf("expected no error, got: %v", err)
		}
	})
}

func TestListConversations_AfterTimestampUpdate(t *testing.T) {
	store := newTestStore(t)

	// Insert two conversations.
	store.UpsertConversation(&Conversation{ConversationID: "c1", Name: "First", LastMessageTS: 1000})
	store.UpsertConversation(&Conversation{ConversationID: "c2", Name: "Second", LastMessageTS: 2000})

	// Verify initial ordering.
	got, _ := store.ListConversations(100)
	if got[0].Name != "Second" {
		t.Fatalf("initial first: got %q, want Second", got[0].Name)
	}

	// Update first conversation to have the latest timestamp.
	store.UpdateConversationTimestamp("c1", 5000)

	got, _ = store.ListConversations(100)
	if got[0].Name != "First" {
		t.Errorf("after update first: got %q, want First", got[0].Name)
	}
}

func TestUpsertConversation_DefaultValues(t *testing.T) {
	store := newTestStore(t)

	// Insert with minimal fields.
	conv := &Conversation{
		ConversationID: "minimal",
	}
	if err := store.UpsertConversation(conv); err != nil {
		t.Fatalf("upsert: %v", err)
	}

	got, err := store.GetConversation("minimal")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Name != "" {
		t.Errorf("name: got %q, want empty", got.Name)
	}
	if got.IsGroup {
		t.Error("is_group: got true, want false")
	}
	if got.LastMessageTS != 0 {
		t.Errorf("last_message_ts: got %d, want 0", got.LastMessageTS)
	}
	if got.UnreadCount != 0 {
		t.Errorf("unread_count: got %d, want 0", got.UnreadCount)
	}
}

func TestMergeConversationIDs(t *testing.T) {
	store := newTestStore(t)

	if err := store.UpsertConversation(&Conversation{
		ConversationID: "whatsapp:raw@lid",
		Name:           "Max Ghenis",
		Participants:   `[{"name":"Jenn","number":"+134149377675278"}]`,
		LastMessageTS:  3000,
		UnreadCount:    2,
		SourcePlatform: "whatsapp",
		IsFavorite:     true,
	}); err != nil {
		t.Fatalf("seed raw conversation: %v", err)
	}
	if err := store.UpsertConversation(&Conversation{
		ConversationID: "whatsapp:14695550142@s.whatsapp.net",
		Name:           "Jamie Rivera",
		Participants:   `[{"name":"Jamie Rivera","number":"+14695550142"}]`,
		LastMessageTS:  2000,
		UnreadCount:    0,
		SourcePlatform: "whatsapp",
	}); err != nil {
		t.Fatalf("seed canonical conversation: %v", err)
	}
	if err := store.UpsertMessage(&Message{
		MessageID:      "whatsapp:m1",
		ConversationID: "whatsapp:raw@lid",
		Body:           "hello",
		TimestampMS:    3000,
		SourcePlatform: "whatsapp",
		SourceID:       "m1",
	}); err != nil {
		t.Fatalf("seed raw message: %v", err)
	}
	if err := store.UpsertDraft(&Draft{
		DraftID:        "d1",
		ConversationID: "whatsapp:raw@lid",
		Body:           "draft",
		CreatedAt:      1,
	}); err != nil {
		t.Fatalf("seed raw draft: %v", err)
	}

	if err := store.MergeConversationIDs("whatsapp:raw@lid", "whatsapp:14695550142@s.whatsapp.net"); err != nil {
		t.Fatalf("MergeConversationIDs(): %v", err)
	}

	if _, err := store.GetConversation("whatsapp:raw@lid"); err == nil {
		t.Fatal("expected raw conversation to be deleted")
	}
	convo, err := store.GetConversation("whatsapp:14695550142@s.whatsapp.net")
	if err != nil {
		t.Fatalf("GetConversation(): %v", err)
	}
	if convo.Name != "Jamie Rivera" {
		t.Fatalf("name = %q, want canonical name", convo.Name)
	}
	if convo.LastMessageTS != 3000 {
		t.Fatalf("last message ts = %d, want 3000", convo.LastMessageTS)
	}
	if convo.UnreadCount != 2 {
		t.Fatalf("unread count = %d, want 2", convo.UnreadCount)
	}
	if !convo.IsFavorite {
		t.Fatal("favorite state should survive conversation merge")
	}

	msgs, err := store.GetMessagesByConversation("whatsapp:14695550142@s.whatsapp.net", 10)
	if err != nil {
		t.Fatalf("GetMessagesByConversation(): %v", err)
	}
	if len(msgs) != 1 || msgs[0].ConversationID != "whatsapp:14695550142@s.whatsapp.net" {
		t.Fatalf("messages after merge = %#v", msgs)
	}
	drafts, err := store.ListDrafts("whatsapp:14695550142@s.whatsapp.net")
	if err != nil {
		t.Fatalf("ListDrafts(): %v", err)
	}
	if len(drafts) != 1 || drafts[0].ConversationID != "whatsapp:14695550142@s.whatsapp.net" {
		t.Fatalf("drafts after merge = %#v", drafts)
	}
}

func TestDeleteConversationRemovesConversationMessagesAndDrafts(t *testing.T) {
	store := newTestStore(t)

	if err := store.UpsertConversation(&Conversation{
		ConversationID: "wa-group",
		Name:           "Spam Group",
		IsGroup:        true,
		LastMessageTS:  1234,
		SourcePlatform: "whatsapp",
	}); err != nil {
		t.Fatalf("seed conversation: %v", err)
	}
	if err := store.UpsertMessage(&Message{
		MessageID:      "m1",
		ConversationID: "wa-group",
		Body:           "hi",
		TimestampMS:    1234,
		SourcePlatform: "whatsapp",
	}); err != nil {
		t.Fatalf("seed message: %v", err)
	}
	if err := store.UpsertDraft(&Draft{
		DraftID:        "d1",
		ConversationID: "wa-group",
		Body:           "draft",
		CreatedAt:      1,
	}); err != nil {
		t.Fatalf("seed draft: %v", err)
	}

	if err := store.DeleteConversation("wa-group"); err != nil {
		t.Fatalf("DeleteConversation(): %v", err)
	}

	if _, err := store.GetConversation("wa-group"); err == nil {
		t.Fatal("expected conversation to be deleted")
	}
	msgs, err := store.GetMessagesByConversation("wa-group", 10)
	if err != nil {
		t.Fatalf("GetMessagesByConversation(): %v", err)
	}
	if len(msgs) != 0 {
		t.Fatalf("expected messages to be deleted, got %d", len(msgs))
	}
	drafts, err := store.ListDrafts("wa-group")
	if err != nil {
		t.Fatalf("ListDrafts(): %v", err)
	}
	if len(drafts) != 0 {
		t.Fatalf("expected drafts to be deleted, got %d", len(drafts))
	}
}

func TestListConversations_ManyEntries(t *testing.T) {
	store := newTestStore(t)

	// Insert many conversations.
	for i := 0; i < 50; i++ {
		store.UpsertConversation(&Conversation{
			ConversationID: fmt.Sprintf("conv-%03d", i),
			Name:           fmt.Sprintf("Conv %d", i),
			LastMessageTS:  int64(i * 100),
		})
	}

	t.Run("limit 10 returns 10", func(t *testing.T) {
		got, err := store.ListConversations(10)
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		if len(got) != 10 {
			t.Errorf("count: got %d, want 10", len(got))
		}
	})

	t.Run("all 50 returned with high limit", func(t *testing.T) {
		got, err := store.ListConversations(1000)
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		if len(got) != 50 {
			t.Errorf("count: got %d, want 50", len(got))
		}
	})
}

func TestSearchConversationsByMetadata(t *testing.T) {
	store := newTestStore(t)

	if err := store.UpsertConversation(&Conversation{
		ConversationID: "c1",
		Name:           "+1 (267) 555-0100",
		Participants:   `[{"name":"","number":"+12675550100"}]`,
		LastMessageTS:  2000,
		SourcePlatform: "sms",
	}); err != nil {
		t.Fatalf("seed conversation: %v", err)
	}
	if err := store.UpsertMessage(&Message{
		MessageID:      "m1",
		ConversationID: "c1",
		SenderName:     "Nathan",
		SenderNumber:   "+12675550100",
		Body:           "See you soon",
		TimestampMS:    2000,
		SourcePlatform: "sms",
	}); err != nil {
		t.Fatalf("seed message: %v", err)
	}
	if err := store.UpsertContact(&Contact{
		ContactID: "contact-1",
		Name:      "Nathan",
		Number:    "+12675550100",
	}); err != nil {
		t.Fatalf("seed contact: %v", err)
	}

	got, err := store.SearchConversationsByMetadata("Nathan", 10)
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("got %d results, want 1", len(got))
	}
	if got[0].ConversationID != "c1" {
		t.Fatalf("got conversation %q, want c1", got[0].ConversationID)
	}
}

func TestApplyConversationSnapshotGuardsStaleState(t *testing.T) {
	store := newTestStore(t)

	seed := &Conversation{
		ConversationID: "conv-snap",
		Name:           "Alice",
		Participants:   `[{"name":"Alice","number":"+15551234567"}]`,
		LastMessageTS:  5000,
		UnreadCount:    1,
	}
	if err := store.UpsertConversation(seed); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if err := store.MarkConversationRead("conv-snap"); err != nil {
		t.Fatalf("mark read: %v", err)
	}

	t.Run("stale snapshot cannot resurrect unread or regress recency", func(t *testing.T) {
		stale := &Conversation{
			ConversationID: "conv-snap",
			Name:           "Alice",
			Participants:   seed.Participants,
			LastMessageTS:  4000, // older than stored 5000
			UnreadCount:    1,
		}
		if err := store.ApplyConversationSnapshot(stale); err != nil {
			t.Fatalf("apply: %v", err)
		}
		got, _ := store.GetConversation("conv-snap")
		if got.UnreadCount != 0 {
			t.Errorf("unread resurrected by stale snapshot: got %d, want 0", got.UnreadCount)
		}
		if got.LastMessageTS != 5000 {
			t.Errorf("recency regressed: got %d, want 5000", got.LastMessageTS)
		}
	})

	t.Run("equal-timestamp snapshot cannot resurrect unread", func(t *testing.T) {
		same := &Conversation{
			ConversationID: "conv-snap",
			Participants:   seed.Participants,
			LastMessageTS:  5000,
			UnreadCount:    1,
		}
		if err := store.ApplyConversationSnapshot(same); err != nil {
			t.Fatalf("apply: %v", err)
		}
		got, _ := store.GetConversation("conv-snap")
		if got.UnreadCount != 0 {
			t.Errorf("unread resurrected by same-age snapshot: got %d, want 0", got.UnreadCount)
		}
	})

	t.Run("newer snapshot sets unread and advances recency", func(t *testing.T) {
		newer := &Conversation{
			ConversationID: "conv-snap",
			Participants:   seed.Participants,
			LastMessageTS:  6000,
			UnreadCount:    1,
		}
		if err := store.ApplyConversationSnapshot(newer); err != nil {
			t.Fatalf("apply: %v", err)
		}
		got, _ := store.GetConversation("conv-snap")
		if got.UnreadCount != 1 || got.LastMessageTS != 6000 {
			t.Errorf("newer snapshot not applied: unread=%d ts=%d, want 1/6000", got.UnreadCount, got.LastMessageTS)
		}
	})

	t.Run("phone-side read always clears unread", func(t *testing.T) {
		read := &Conversation{
			ConversationID: "conv-snap",
			Participants:   seed.Participants,
			LastMessageTS:  6000,
			UnreadCount:    0,
		}
		if err := store.ApplyConversationSnapshot(read); err != nil {
			t.Fatalf("apply: %v", err)
		}
		got, _ := store.GetConversation("conv-snap")
		if got.UnreadCount != 0 {
			t.Errorf("phone read not honored: got %d, want 0", got.UnreadCount)
		}
	})

	t.Run("new conversation inserts as-is", func(t *testing.T) {
		fresh := &Conversation{
			ConversationID: "conv-new",
			Name:           "Bob",
			LastMessageTS:  100,
			UnreadCount:    1,
		}
		if err := store.ApplyConversationSnapshot(fresh); err != nil {
			t.Fatalf("apply: %v", err)
		}
		got, _ := store.GetConversation("conv-new")
		if got == nil || got.UnreadCount != 1 {
			t.Fatalf("fresh insert wrong: %+v", got)
		}
	})
}

func TestConversationDisplayProtocolPersistsFromMessages(t *testing.T) {
	store := newTestStore(t)

	if err := store.UpsertConversation(&Conversation{
		ConversationID: "c1",
		Name:           "Alice",
		LastMessageTS:  100,
		SourcePlatform: "sms",
	}); err != nil {
		t.Fatalf("seed conversation: %v", err)
	}
	if err := store.UpsertMessage(&Message{
		MessageID:      "m1",
		ConversationID: "c1",
		Body:           "hello",
		TimestampMS:    100,
		Status:         "TOMBSTONE_RCS",
	}); err != nil {
		t.Fatalf("seed message: %v", err)
	}
	got, err := store.GetConversation("c1")
	if err != nil {
		t.Fatalf("get conversation: %v", err)
	}
	if got.DisplayProtocol != "RCS" {
		t.Fatalf("display protocol = %q, want RCS", got.DisplayProtocol)
	}

	if err := store.UpsertConversation(&Conversation{
		ConversationID: "c1",
		Name:           "Alice Updated",
		LastMessageTS:  200,
		SourcePlatform: "sms",
	}); err != nil {
		t.Fatalf("update conversation without protocol: %v", err)
	}
	got, err = store.GetConversation("c1")
	if err != nil {
		t.Fatalf("get updated conversation: %v", err)
	}
	if got.DisplayProtocol != "RCS" {
		t.Fatalf("display protocol after empty update = %q, want RCS", got.DisplayProtocol)
	}
}

func TestUpdateConversationMetadataPreservesStateAndTimestamps(t *testing.T) {
	store := newTestStore(t)

	if err := store.UpsertConversation(&Conversation{
		ConversationID:   "whatsapp:120363000000000001@g.us",
		Name:             "120363000000000001@g.us",
		IsGroup:          true,
		Participants:     "[]",
		LastMessageTS:    987654321,
		UnreadCount:      4,
		SourcePlatform:   "whatsapp",
		DisplayProtocol:  "WHATSAPP",
		IsFavorite:       true,
		NotificationMode: NotificationModeMentions,
	}); err != nil {
		t.Fatalf("seed conversation: %v", err)
	}

	if err := store.UpdateConversationMetadata(
		"whatsapp:120363000000000001@g.us",
		"Weekend Crew",
		true,
		`[{"name":"Alice","number":"+14155550101"}]`,
		"whatsapp",
	); err != nil {
		t.Fatalf("UpdateConversationMetadata(): %v", err)
	}

	got, err := store.GetConversation("whatsapp:120363000000000001@g.us")
	if err != nil {
		t.Fatalf("GetConversation(): %v", err)
	}
	if got.Name != "Weekend Crew" {
		t.Fatalf("Name = %q, want Weekend Crew", got.Name)
	}
	if got.Participants != `[{"name":"Alice","number":"+14155550101"}]` {
		t.Fatalf("Participants = %q", got.Participants)
	}
	if got.LastMessageTS != 987654321 {
		t.Fatalf("LastMessageTS = %d, want preserved 987654321", got.LastMessageTS)
	}
	if got.UnreadCount != 4 {
		t.Fatalf("UnreadCount = %d, want preserved 4", got.UnreadCount)
	}
	if !got.IsFavorite || got.NotificationMode != NotificationModeMentions {
		t.Fatalf("user preferences lost: %+v", got)
	}

	if err := store.UpdateConversationMetadataWithSubjectState(
		"whatsapp:120363000000000001@g.us",
		"Alice",
		true,
		`[{"name":"Alice","number":"+14155550101"}]`,
		"whatsapp",
		"cleared",
	); err != nil {
		t.Fatalf("UpdateConversationMetadataWithSubjectState(): %v", err)
	}
	state, err := store.GetConversationSubjectState("whatsapp:120363000000000001@g.us")
	if err != nil || state != "cleared" {
		t.Fatalf("GetConversationSubjectState() = (%q, %v), want (cleared, nil)", state, err)
	}
}

func TestUpsertImportedConversationPreservesNewerTimestampAndUnread(t *testing.T) {
	store := newTestStore(t)

	if err := store.UpsertImportedConversation(&Conversation{
		ConversationID: "signal:+15551234567",
		Name:           "Alice",
		Participants:   `[{"name":"Alice","number":"+15551234567"}]`,
		LastMessageTS:  2000,
		UnreadCount:    0,
		SourcePlatform: "signal",
	}); err != nil {
		t.Fatalf("initial UpsertImportedConversation(): %v", err)
	}

	// Simulate newer live traffic advancing recency and unread count.
	if err := store.UpsertConversation(&Conversation{
		ConversationID: "signal:+15551234567",
		Name:           "Alice",
		Participants:   `[{"name":"Alice","number":"+15551234567"}]`,
		LastMessageTS:  5000,
		UnreadCount:    2,
		SourcePlatform: "signal",
	}); err != nil {
		t.Fatalf("live UpsertConversation(): %v", err)
	}

	// Stale snapshot import must not regress last_message_ts or clear unread_count.
	if err := store.UpsertImportedConversation(&Conversation{
		ConversationID: "signal:+15551234567",
		Name:           "Alice Updated",
		Participants:   `[{"name":"Alice Updated","number":"+15551234567"}]`,
		LastMessageTS:  3000,
		UnreadCount:    0,
		SourcePlatform: "signal",
	}); err != nil {
		t.Fatalf("stale UpsertImportedConversation(): %v", err)
	}

	got, err := store.GetConversation("signal:+15551234567")
	if err != nil {
		t.Fatalf("GetConversation(): %v", err)
	}
	if got.LastMessageTS != 5000 {
		t.Fatalf("LastMessageTS = %d, want preserved 5000", got.LastMessageTS)
	}
	if got.UnreadCount != 2 {
		t.Fatalf("UnreadCount = %d, want preserved 2", got.UnreadCount)
	}
	if got.Name != "Alice Updated" {
		t.Fatalf("Name = %q, want Alice Updated", got.Name)
	}

	// Newer snapshot import advances last_message_ts while preserving unread_count.
	if err := store.UpsertImportedConversation(&Conversation{
		ConversationID: "signal:+15551234567",
		Name:           "Alice Updated",
		Participants:   `[{"name":"Alice Updated","number":"+15551234567"}]`,
		LastMessageTS:  7000,
		UnreadCount:    0,
		SourcePlatform: "signal",
	}); err != nil {
		t.Fatalf("newer UpsertImportedConversation(): %v", err)
	}

	got, err = store.GetConversation("signal:+15551234567")
	if err != nil {
		t.Fatalf("GetConversation(): %v", err)
	}
	if got.LastMessageTS != 7000 {
		t.Fatalf("LastMessageTS = %d, want 7000", got.LastMessageTS)
	}
	if got.UnreadCount != 2 {
		t.Fatalf("UnreadCount = %d, want preserved 2", got.UnreadCount)
	}
}

func TestIsBusyError(t *testing.T) {
	if IsBusyError(nil) {
		t.Fatal("IsBusyError(nil) = true, want false")
	}
	if IsBusyError(errors.New("some unrelated error")) {
		t.Fatal("IsBusyError(unrelated) = true, want false")
	}
	if !IsBusyError(fmt.Errorf("wrapped: %w", errors.New("database is locked (SQLITE_BUSY)"))) {
		t.Fatal("IsBusyError(wrapped database is locked) = false, want true")
	}

	dbPath := filepath.Join(t.TempDir(), "busy.db")
	store, err := New(dbPath)
	if err != nil {
		t.Fatalf("New(%s): %v", dbPath, err)
	}
	defer store.Close()
	ext, err := sql.Open("sqlite", "file:"+dbPath+"?_pragma=busy_timeout(0)")
	if err != nil {
		t.Fatalf("open ext sqlite: %v", err)
	}
	defer ext.Close()

	tx, err := store.db.Begin()
	if err != nil {
		t.Fatalf("begin writer tx: %v", err)
	}
	if _, err := tx.Exec(`INSERT INTO conversations (conversation_id, name) VALUES ('c1', 'Alice')`); err != nil {
		_ = tx.Rollback()
		t.Fatalf("writer insert: %v", err)
	}
	_, busyErr := ext.Exec(`INSERT INTO conversations (conversation_id, name) VALUES ('c2', 'Bob')`)
	_ = tx.Rollback()
	if busyErr == nil {
		t.Fatal("expected SQLITE_BUSY error from concurrent writer")
	}
	if !IsBusyError(busyErr) {
		t.Fatalf("IsBusyError(%v) = false, want true", busyErr)
	}
}

func TestUpsertMessageAndInsertConversationIfAbsent(t *testing.T) {
	store := newTestStore(t)

	// New conversation is inserted atomically with the first message.
	created, err := store.UpsertMessageAndInsertConversationIfAbsent(
		&Message{
			MessageID:      "sig-1",
			ConversationID: "signal:+15551234567",
			SenderName:     "Alice",
			SenderNumber:   "+15551234567",
			Body:           "hello",
			TimestampMS:    1000,
			SourcePlatform: "signal",
		},
		&Conversation{
			ConversationID: "signal:+15551234567",
			Name:           "Alice",
			Participants:   `[{"name":"Alice","number":"+15551234567"}]`,
			LastMessageTS:  1000,
			SourcePlatform: "signal",
		},
	)
	if err != nil {
		t.Fatalf("UpsertMessageAndInsertConversationIfAbsent(new): %v", err)
	}
	if !created {
		t.Fatal("created = false, want true for new conversation")
	}
	convo, err := store.GetConversation("signal:+15551234567")
	if err != nil || convo == nil || convo.LastMessageTS != 1000 {
		t.Fatalf("unexpected conversation after insert: convo=%+v err=%v", convo, err)
	}
	if msg, err := store.GetMessageByID("sig-1"); err != nil || msg == nil || msg.Body != "hello" {
		t.Fatalf("unexpected message after insert: msg=%+v err=%v", msg, err)
	}

	// Existing conversation keeps its higher recency and unread count untouched.
	if err := store.UpsertConversation(&Conversation{
		ConversationID: "signal:+15557654321",
		Name:           "Bob",
		LastMessageTS:  9000,
		UnreadCount:    3,
		SourcePlatform: "signal",
	}); err != nil {
		t.Fatalf("seed existing conversation: %v", err)
	}
	created, err = store.UpsertMessageAndInsertConversationIfAbsent(
		&Message{
			MessageID:      "sig-2",
			ConversationID: "signal:+15557654321",
			SenderName:     "Bob",
			SenderNumber:   "+15557654321",
			Body:           "earlier",
			TimestampMS:    2000,
			SourcePlatform: "signal",
		},
		&Conversation{
			ConversationID: "signal:+15557654321",
			Name:           "Bob Updated",
			LastMessageTS:  2000,
			SourcePlatform: "signal",
		},
	)
	if err != nil {
		t.Fatalf("UpsertMessageAndInsertConversationIfAbsent(existing): %v", err)
	}
	if created {
		t.Fatal("created = true, want false for existing conversation")
	}
	existing, err := store.GetConversation("signal:+15557654321")
	if err != nil {
		t.Fatalf("GetConversation(existing): %v", err)
	}
	if existing.LastMessageTS != 9000 || existing.UnreadCount != 3 || existing.Name != "Bob" {
		t.Fatalf("existing conversation overwritten: %+v", existing)
	}

	// Subsequent UpsertMessageAndAdvanceRecency raises recency forward only and ignores contentless messages.
	if err := store.UpsertMessageAndAdvanceRecency(&Message{
		MessageID:      "sig-1b",
		ConversationID: "signal:+15551234567",
		SenderName:     "Alice",
		SenderNumber:   "+15551234567",
		Body:           "newer",
		TimestampMS:    5000,
		SourcePlatform: "signal",
	}); err != nil {
		t.Fatalf("UpsertMessageAndAdvanceRecency(newer): %v", err)
	}
	if err := store.UpsertMessageAndAdvanceRecency(&Message{
		MessageID:      "sig-1c",
		ConversationID: "signal:+15551234567",
		SenderName:     "Alice",
		SenderNumber:   "+15551234567",
		Body:           "older",
		TimestampMS:    1500,
		SourcePlatform: "signal",
	}); err != nil {
		t.Fatalf("UpsertMessageAndAdvanceRecency(older): %v", err)
	}
	if err := store.UpsertMessageAndAdvanceRecency(&Message{
		MessageID:      "sig-1d",
		ConversationID: "signal:+15551234567",
		SenderName:     "Alice",
		SenderNumber:   "+15551234567",
		Body:           "   ",
		TimestampMS:    9500,
		SourcePlatform: "signal",
	}); err != nil {
		t.Fatalf("UpsertMessageAndAdvanceRecency(contentless): %v", err)
	}
	convo, err = store.GetConversation("signal:+15551234567")
	if err != nil {
		t.Fatalf("GetConversation after recency updates: %v", err)
	}
	if convo.LastMessageTS != 5000 {
		t.Fatalf("LastMessageTS = %d, want 5000", convo.LastMessageTS)
	}

	// If the conversation insert fails, the entire transaction rolls back:
	// neither the message nor its search index entry survives.
	if _, err := store.db.Exec(`
		CREATE TRIGGER fail_convo_insert
		BEFORE INSERT ON conversations
		WHEN NEW.conversation_id = 'signal:+15559998888'
		BEGIN
			SELECT RAISE(ABORT, 'injected conversation insert failure');
		END;
	`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}
	created, err = store.UpsertMessageAndInsertConversationIfAbsent(
		&Message{
			MessageID:      "sig-rollback",
			ConversationID: "signal:+15559998888",
			SenderName:     "Carol",
			SenderNumber:   "+15559998888",
			Body:           "rollbacksearchtoken",
			TimestampMS:    3000,
			SourcePlatform: "signal",
		},
		&Conversation{
			ConversationID: "signal:+15559998888",
			Name:           "Carol",
			LastMessageTS:  3000,
			SourcePlatform: "signal",
		},
	)
	if err == nil {
		t.Fatal("expected error when conversation insert fails")
	}
	if created {
		t.Fatal("created = true on failed transaction, want false")
	}
	if _, err := store.GetConversation("signal:+15559998888"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expected sql.ErrNoRows for rolled-back conversation, got %v", err)
	}
	if msg, err := store.GetMessageByID("sig-rollback"); err != nil || msg != nil {
		t.Fatalf("expected rolled-back message to be absent, got msg=%+v err=%v", msg, err)
	}
	hits, err := store.SearchMessages("rollbacksearchtoken", "", 10)
	if err != nil {
		t.Fatalf("SearchMessages after rollback: %v", err)
	}
	if len(hits) != 0 {
		t.Fatalf("expected 0 SearchMessages hits after rollback, got %d", len(hits))
	}
	var ftsCount int
	if err := store.db.QueryRow(`SELECT count(*) FROM messages_fts_v2 WHERE messages_fts_v2 MATCH '"rollbacksearchtoken"'`).Scan(&ftsCount); err != nil {
		t.Fatalf("query messages_fts_v2 after rollback: %v", err)
	}
	if ftsCount != 0 {
		t.Fatalf("expected 0 messages_fts_v2 entries after rollback, got %d", ftsCount)
	}
}
