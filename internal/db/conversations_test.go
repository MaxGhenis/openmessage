package db

import (
	"database/sql"
	"fmt"
	"sync"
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

func TestDisplayProtocolFromStatus(t *testing.T) {
	cases := []struct {
		status string
		want   string
	}{
		{"TOMBSTONE_ONE_ON_ONE_RCS_CREATED", "RCS"},
		{"TOMBSTONE_PROTOCOL_SWITCH_TO_RCS", "RCS"},
		{"MESSAGE_STATUS_TOMBSTONE_PROTOCOL_SWITCH_TEXT_TO_E2EE", "RCS"},
		{"MESSAGE_STATUS_TOMBSTONE_RBM_INCOMING_CONVERSATION_CREATED", "RCS"},
		{"MESSAGE_STATUS_TOMBSTONE_ENCRYPTED_GROUP_CREATED", "RCS"},
		{"OUTGOING_DISPLAYED", "RCS"},
		{"INCOMING_DISPLAYED", ""},
		{"TOMBSTONE_ONE_ON_ONE_SMS_CREATED", "Text"},
		{"TOMBSTONE_PROTOCOL_SWITCH_TO_TEXT", "Text"},
		{"MESSAGE_STATUS_TOMBSTONE_PROTOCOL_SWITCH_E2EE_TO_TEXT", "Text"},
		{"TOMBSTONE_MMS_GROUP_CREATED", "Text"},
		{"MESSAGE_STATUS_TOMBSTONE_GROUP_PROTOCOL_SWITCH_E2EE_TO_MMS", "Text"},
		{"INCOMING_FAILED_TO_DECRYPT", "RCS"},
		{"INCOMING_DECRYPTION_ABORTED", "RCS"},
		{"OUTGOING_FAILED_RECIPIENT_LOST_RCS", ""},
		{"OUTGOING_DELIVERED", ""},
		{"OUTGOING_COMPLETE", ""},
		{"INCOMING_COMPLETE", ""},
		{"TOMBSTONE_SHOW_LINK_PREVIEWS", ""},
		{"", ""},
	}
	for _, tc := range cases {
		if got := DisplayProtocolFromStatus(tc.status); got != tc.want {
			t.Errorf("DisplayProtocolFromStatus(%q) = %q, want %q", tc.status, got, tc.want)
		}
	}
}

func TestDisplayProtocolPrecedenceAndBackfillProtection(t *testing.T) {
	store := newTestStore(t)

	if err := store.ApplyConversationSnapshot(&Conversation{
		ConversationID:  "c-rcs",
		Name:            "Oliver",
		LastMessageTS:   500,
		SourcePlatform:  "sms",
		DisplayProtocol: "Text",
	}); err != nil {
		t.Fatalf("seed Text snapshot: %v", err)
	}

	// Explicit RCS snapshot overrides Text.
	if err := store.ApplyConversationSnapshot(&Conversation{
		ConversationID:  "c-rcs",
		Name:            "Oliver",
		LastMessageTS:   500,
		SourcePlatform:  "sms",
		DisplayProtocol: "RCS",
	}); err != nil {
		t.Fatalf("upgrade to RCS: %v", err)
	}
	got, err := store.GetConversation("c-rcs")
	if err != nil {
		t.Fatalf("GetConversation: %v", err)
	}
	if got.DisplayProtocol != "RCS" {
		t.Fatalf("after RCS snapshot = %q, want RCS", got.DisplayProtocol)
	}

	// Historical SMS tombstone older than last_message_ts must not clobber RCS.
	if err := store.UpsertMessage(&Message{
		MessageID:      "m-old-sms-tombstone",
		ConversationID: "c-rcs",
		TimestampMS:    100,
		Status:         "TOMBSTONE_ONE_ON_ONE_SMS_CREATED",
	}); err != nil {
		t.Fatalf("upsert old SMS tombstone: %v", err)
	}
	got, _ = store.GetConversation("c-rcs")
	if got.DisplayProtocol != "RCS" {
		t.Fatalf("old tombstone clobbered display protocol = %q, want RCS", got.DisplayProtocol)
	}

	// Empty snapshot preserves existing RCS.
	if err := store.ApplyConversationSnapshot(&Conversation{
		ConversationID: "c-rcs",
		Name:           "Oliver",
		LastMessageTS:  500,
		SourcePlatform: "sms",
	}); err != nil {
		t.Fatalf("empty snapshot: %v", err)
	}
	got, _ = store.GetConversation("c-rcs")
	if got.DisplayProtocol != "RCS" {
		t.Fatalf("empty snapshot clobbered display protocol = %q, want RCS", got.DisplayProtocol)
	}

	// Newer live switch tombstone transitions RCS -> Text, and explicit Text snapshot also works.
	if err := store.UpsertMessage(&Message{
		MessageID:      "m-new-text-switch",
		ConversationID: "c-rcs",
		TimestampMS:    600,
		Status:         "TOMBSTONE_PROTOCOL_SWITCH_TO_TEXT",
	}); err != nil {
		t.Fatalf("upsert newer switch tombstone: %v", err)
	}
	got, _ = store.GetConversation("c-rcs")
	if got.DisplayProtocol != "Text" {
		t.Fatalf("newer Text switch = %q, want Text", got.DisplayProtocol)
	}

	// Non-SMS conversation protocol must never be touched by status inference.
	if err := store.UpsertConversation(&Conversation{
		ConversationID: "whatsapp:123@s.whatsapp.net",
		Name:           "WA",
		LastMessageTS:  100,
		SourcePlatform: "whatsapp",
	}); err != nil {
		t.Fatalf("seed wa: %v", err)
	}
	if err := store.UpsertMessage(&Message{
		MessageID:      "wa-m1",
		ConversationID: "whatsapp:123@s.whatsapp.net",
		TimestampMS:    200,
		Status:         "OUTGOING_DISPLAYED",
		SourcePlatform: "whatsapp",
	}); err != nil {
		t.Fatalf("upsert wa msg: %v", err)
	}
	wa, _ := store.GetConversation("whatsapp:123@s.whatsapp.net")
	if wa.DisplayProtocol != "" {
		t.Fatalf("whatsapp display_protocol = %q, want empty", wa.DisplayProtocol)
	}
}

func TestDisplayProtocolTimestampPrecedenceAndHostClockIsolation(t *testing.T) {
	store := newTestStore(t)

	// Seed a Text conversation at phone timestamp 1000.
	if err := store.ApplyConversationSnapshot(&Conversation{
		ConversationID:  "c-host",
		Name:            "Oliver",
		LastMessageTS:   1000,
		SourcePlatform:  "sms",
		DisplayProtocol: "Text",
	}); err != nil {
		t.Fatalf("seed Text snapshot: %v", err)
	}

	// Host-clock outgoing send bumps last_message_ts far ahead of phone clock,
	// leaving display_protocol_ts at 1000.
	if err := store.RecordOutgoingMessage(&Message{
		MessageID:      "tmp_out_1",
		ConversationID: "c-host",
		Body:           "hi",
		TimestampMS:    9999,
		Status:         "OUTGOING_SENDING",
		IsFromMe:       true,
		SourcePlatform: "sms",
	}, ""); err != nil {
		t.Fatalf("RecordOutgoingMessage: %v", err)
	}

	// Phone-clock RCS inference at 2000 must still upgrade Text -> RCS even though
	// host-clock last_message_ts is 9999.
	if err := store.InferConversationDisplayProtocol("c-host", "RCS", 2000); err != nil {
		t.Fatalf("InferConversationDisplayProtocol: %v", err)
	}
	got, err := store.GetConversation("c-host")
	if err != nil {
		t.Fatalf("GetConversation: %v", err)
	}
	if got.DisplayProtocol != "RCS" || got.DisplayProtocolTS != 2000 || got.LastMessageTS != 9999 {
		t.Fatalf("after upgrade = %+v, want DisplayProtocol=RCS DisplayProtocolTS=2000 LastMessageTS=9999", got)
	}

	// Stale Text snapshot at 1500 (< DisplayProtocolTS 2000) must not clobber RCS.
	if err := store.ApplyConversationSnapshot(&Conversation{
		ConversationID:  "c-host",
		Name:            "Oliver",
		LastMessageTS:   1500,
		SourcePlatform:  "sms",
		DisplayProtocol: "Text",
	}); err != nil {
		t.Fatalf("stale snapshot: %v", err)
	}
	got, _ = store.GetConversation("c-host")
	if got.DisplayProtocol != "RCS" || got.DisplayProtocolTS != 2000 {
		t.Fatalf("after stale snapshot = %+v, want RCS@2000", got)
	}

	// Same-millisecond message-level SMS tombstone (allowEqual=false) must NOT
	// overwrite an authoritative RCS snapshot at timestamp 3000.
	if err := store.ApplyConversationSnapshot(&Conversation{
		ConversationID:  "c-host",
		Name:            "Oliver",
		LastMessageTS:   3000,
		SourcePlatform:  "sms",
		DisplayProtocol: "RCS",
	}); err != nil {
		t.Fatalf("RCS snapshot at 3000: %v", err)
	}
	if err := store.UpsertMessage(&Message{
		MessageID:      "m-same-ms-sms-tombstone",
		ConversationID: "c-host",
		TimestampMS:    3000,
		Status:         "TOMBSTONE_ONE_ON_ONE_SMS_CREATED",
	}); err != nil {
		t.Fatalf("same-ms SMS tombstone: %v", err)
	}
	got, _ = store.GetConversation("c-host")
	if got.DisplayProtocol != "RCS" || got.DisplayProtocolTS != 3000 {
		t.Fatalf("same-ms tombstone clobbered RCS: %+v", got)
	}

	// Pre-migration non-blank row (DisplayProtocol="Text", DisplayProtocolTS=0,
	// host LastMessageTS=9999) is not trapped by host-clock LastMessageTS.
	if err := store.UpsertConversation(&Conversation{
		ConversationID:  "c-premig",
		Name:            "PreMig",
		LastMessageTS:   9999,
		SourcePlatform:  "sms",
		DisplayProtocol: "Text",
	}); err != nil {
		t.Fatalf("seed pre-migration row: %v", err)
	}
	if err := store.InferConversationDisplayProtocol("c-premig", "RCS", 2000); err != nil {
		t.Fatalf("upgrade pre-migration row: %v", err)
	}
	preMig, _ := store.GetConversation("c-premig")
	if preMig.DisplayProtocol != "RCS" || preMig.DisplayProtocolTS != 2000 {
		t.Fatalf("pre-migration upgrade = %+v, want RCS@2000", preMig)
	}

	// Explicit authoritative snapshot / UpdateConversationDisplayProtocolIfNewer
	// (allowEqual=true) still honors same-millisecond protocol updates, and rejects older.
	updated, err := store.UpdateConversationDisplayProtocolIfNewer("c-host", "Text", 3000)
	if err != nil {
		t.Fatalf("UpdateConversationDisplayProtocolIfNewer(equal): %v", err)
	}
	if !updated {
		t.Fatalf("expected UpdateConversationDisplayProtocolIfNewer(equal) to report updated")
	}
	got, _ = store.GetConversation("c-host")
	if got.DisplayProtocol != "Text" {
		t.Fatalf("after equal authoritative update = %q, want Text", got.DisplayProtocol)
	}
	updatedNoop, err := store.UpdateConversationDisplayProtocolIfNewer("c-host", "Text", 3000)
	if err != nil || updatedNoop {
		t.Fatalf("expected idempotent repeat to return (false, nil), got (%v, %v)", updatedNoop, err)
	}
	updatedStale, err := store.UpdateConversationDisplayProtocolIfNewer("c-host", "RCS", 2500)
	if err != nil {
		t.Fatalf("UpdateConversationDisplayProtocolIfNewer(stale): %v", err)
	}
	if updatedStale {
		t.Fatalf("expected stale update to return false")
	}
	got, _ = store.GetConversation("c-host")
	if got.DisplayProtocol != "Text" {
		t.Fatalf("stale authoritative update overwrote Text: %+v", got)
	}

	// SetConversationDisplayProtocol records DisplayProtocolTS = LastMessageTS.
	if err := store.UpsertConversation(&Conversation{
		ConversationID: "c-set",
		Name:           "SetProto",
		LastMessageTS:  7000,
		SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.SetConversationDisplayProtocol("c-set", "RCS"); err != nil {
		t.Fatal(err)
	}
	setConv, _ := store.GetConversation("c-set")
	if setConv.DisplayProtocol != "RCS" || setConv.DisplayProtocolTS != 7000 {
		t.Fatalf("SetConversationDisplayProtocol = %+v, want RCS@7000", setConv)
	}

	// New threads with LastMessageTS == 0 (DisplayProtocolTS == 0) allow authoritative
	// protocol transitions (Text@0 -> RCS@0 and back) before the first message arrives,
	// while non-authoritative message inference (ts == 0) cannot overwrite existing protocol
	// and ts == 0 never overwrites a timestamped thread (DisplayProtocolTS > 0).
	if err := store.ApplyConversationSnapshot(&Conversation{
		ConversationID:    "c-zero-guard",
		Name:              "ZeroGuard",
		LastMessageTS:     0,
		SourcePlatform:    "sms",
		DisplayProtocol:   "Text",
		DisplayProtocolTS: 0,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.ApplyConversationSnapshot(&Conversation{
		ConversationID:    "c-zero-guard",
		Name:              "ZeroGuard",
		LastMessageTS:     0,
		SourcePlatform:    "sms",
		DisplayProtocol:   "RCS",
		DisplayProtocolTS: 0,
	}); err != nil {
		t.Fatal(err)
	}
	zeroGuard, _ := store.GetConversation("c-zero-guard")
	if zeroGuard.DisplayProtocol != "RCS" || zeroGuard.DisplayProtocolTS != 0 {
		t.Fatalf("authoritative snapshot Text@0 -> RCS@0 failed: %+v", zeroGuard)
	}
	if updatedZero, err := store.UpdateConversationDisplayProtocolIfNewer("c-zero-guard", "Text", 0); err != nil || !updatedZero {
		t.Fatalf("authoritative UpdateConversationDisplayProtocolIfNewer RCS@0 -> Text@0 = (%v, %v), want (true, nil)", updatedZero, err)
	}
	if updatedZeroRCS, err := store.UpdateConversationDisplayProtocolIfNewer("c-zero-guard", "RCS", 0); err != nil || !updatedZeroRCS {
		t.Fatalf("authoritative UpdateConversationDisplayProtocolIfNewer Text@0 -> RCS@0 = (%v, %v), want (true, nil)", updatedZeroRCS, err)
	}
	if err := store.InferConversationDisplayProtocol("c-zero-guard", "Text", 0); err != nil {
		t.Fatal(err)
	}
	zeroGuard, _ = store.GetConversation("c-zero-guard")
	if zeroGuard.DisplayProtocol != "RCS" {
		t.Fatalf("non-authoritative InferConversationDisplayProtocol(0) overwrote RCS@0: %+v", zeroGuard)
	}
	if updatedTS, err := store.UpdateConversationDisplayProtocolIfNewer("c-zero-guard", "RCS", 8000); err != nil || !updatedTS {
		t.Fatalf("UpdateConversationDisplayProtocolIfNewer(8000) = (%v, %v), want (true, nil)", updatedTS, err)
	}
	if updatedZero, err := store.UpdateConversationDisplayProtocolIfNewer("c-zero-guard", "Text", 0); err != nil || updatedZero {
		t.Fatalf("untimestamped UpdateConversationDisplayProtocolIfNewer(0) overwrote RCS@8000: (%v, %v)", updatedZero, err)
	}
	if err := store.ApplyConversationSnapshot(&Conversation{
		ConversationID:    "c-zero-guard",
		Name:              "ZeroGuard",
		LastMessageTS:     0,
		SourcePlatform:    "sms",
		DisplayProtocol:   "Text",
		DisplayProtocolTS: 0,
	}); err != nil {
		t.Fatal(err)
	}
	zeroGuard, _ = store.GetConversation("c-zero-guard")
	if zeroGuard.DisplayProtocol != "RCS" || zeroGuard.DisplayProtocolTS != 8000 {
		t.Fatalf("untimestamped ApplyConversationSnapshot clobbered RCS@8000: %+v", zeroGuard)
	}
}

func TestMergeConversationIDsDisplayProtocolTS(t *testing.T) {
	store := newTestStore(t)

	// Target has higher host-clock LastMessageTS (5000) but older Text protocol (1000);
	// source has newer RCS protocol (2000).
	if err := store.UpsertConversation(&Conversation{
		ConversationID:    "target",
		Name:              "Target",
		LastMessageTS:     5000,
		SourcePlatform:    "sms",
		DisplayProtocol:   "Text",
		DisplayProtocolTS: 1000,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertConversation(&Conversation{
		ConversationID:    "source",
		Name:              "Source",
		LastMessageTS:     2000,
		SourcePlatform:    "sms",
		DisplayProtocol:   "RCS",
		DisplayProtocolTS: 2000,
	}); err != nil {
		t.Fatal(err)
	}

	if err := store.MergeConversationIDs("source", "target"); err != nil {
		t.Fatalf("MergeConversationIDs: %v", err)
	}
	merged, err := store.GetConversation("target")
	if err != nil {
		t.Fatal(err)
	}
	if merged.DisplayProtocol != "RCS" || merged.DisplayProtocolTS != 2000 || merged.LastMessageTS != 5000 {
		t.Fatalf("merged = %+v, want RCS@2000 LastMessageTS=5000", merged)
	}

	// Merge an older source Text (1500) into newer target RCS (2000) -> keeps RCS.
	if err := store.UpsertConversation(&Conversation{
		ConversationID:    "older-source",
		Name:              "Older",
		LastMessageTS:     1500,
		SourcePlatform:    "sms",
		DisplayProtocol:   "Text",
		DisplayProtocolTS: 1500,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.MergeConversationIDs("older-source", "target"); err != nil {
		t.Fatalf("MergeConversationIDs(older): %v", err)
	}
	merged, _ = store.GetConversation("target")
	if merged.DisplayProtocol != "RCS" || merged.DisplayProtocolTS != 2000 {
		t.Fatalf("older source overwrote target protocol: %+v", merged)
	}

	// Merge an un-timestamped (DisplayProtocolTS=0) protocol with another thread's high
	// LastMessageTS must not inflate DisplayProtocolTS to the other thread's LastMessageTS.
	if err := store.UpsertConversation(&Conversation{
		ConversationID:    "zero-proto-source",
		Name:              "ZeroProto",
		LastMessageTS:     100,
		SourcePlatform:    "sms",
		DisplayProtocol:   "RCS",
		DisplayProtocolTS: 0,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertConversation(&Conversation{
		ConversationID:  "blank-proto-target",
		Name:            "BlankTarget",
		LastMessageTS:   9000,
		SourcePlatform:  "sms",
		DisplayProtocol: "",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.MergeConversationIDs("zero-proto-source", "blank-proto-target"); err != nil {
		t.Fatalf("MergeConversationIDs(zero-proto): %v", err)
	}
	mergedZero, _ := store.GetConversation("blank-proto-target")
	if mergedZero.DisplayProtocol != "RCS" || mergedZero.DisplayProtocolTS != 0 || mergedZero.LastMessageTS != 9000 {
		t.Fatalf("zero-proto merge = %+v, want RCS@0 LastMessageTS=9000", mergedZero)
	}
}

func TestApplyConversationSnapshotConcurrentNoTOCTOU(t *testing.T) {
	store := newTestStore(t)
	if err := store.ApplyConversationSnapshot(&Conversation{
		ConversationID:    "race-conv",
		Name:              "Oliver",
		LastMessageTS:     2000,
		UnreadCount:       0,
		SourcePlatform:    "sms",
		DisplayProtocol:   "RCS",
		DisplayProtocolTS: 2000,
	}); err != nil {
		t.Fatal(err)
	}

	callerStale := &Conversation{
		ConversationID:    "race-conv",
		Name:              "Oliver",
		LastMessageTS:     1000,
		UnreadCount:       3,
		SourcePlatform:    "sms",
		DisplayProtocol:   "Text",
		DisplayProtocolTS: 1000,
	}

	var wg sync.WaitGroup
	errs := make(chan error, 80)
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 15; i++ {
				staleCopy := *callerStale
				if err := store.ApplyConversationSnapshot(&staleCopy); err != nil {
					errs <- err
					return
				}
				if err := store.ApplyConversationSnapshot(&Conversation{
					ConversationID: "race-conv",
					Name:           "Oliver",
					LastMessageTS:  1500,
					SourcePlatform: "sms",
				}); err != nil {
					errs <- err
					return
				}
				if err := store.InferConversationDisplayProtocol("race-conv", "Text", 1500); err != nil {
					errs <- err
					return
				}
				if err := store.MarkConversationRead("race-conv"); err != nil {
					errs <- err
					return
				}
			}
		}(g)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent error: %v", err)
	}

	got, err := store.GetConversation("race-conv")
	if err != nil {
		t.Fatal(err)
	}
	if got.DisplayProtocol != "RCS" || got.DisplayProtocolTS != 2000 {
		t.Fatalf("concurrent stale snapshots clobbered RCS@2000: %+v", got)
	}
	if got.LastMessageTS != 2000 || got.UnreadCount != 0 {
		t.Fatalf("concurrent stale snapshots regressed recency/unread: %+v", got)
	}

	// Verify caller input struct was not mutated by ApplyConversationSnapshot.
	noMut := &Conversation{
		ConversationID:  "race-conv",
		Name:            "Oliver",
		LastMessageTS:   500,
		UnreadCount:     5,
		SourcePlatform:  "sms",
		DisplayProtocol: "text",
	}
	if err := store.ApplyConversationSnapshot(noMut); err != nil {
		t.Fatal(err)
	}
	if noMut.LastMessageTS != 500 || noMut.UnreadCount != 5 || noMut.DisplayProtocol != "text" || noMut.DisplayProtocolTS != 0 {
		t.Fatalf("ApplyConversationSnapshot mutated caller struct: %+v", noMut)
	}
}
