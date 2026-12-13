package db

import (
	"database/sql"
	"fmt"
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

func TestMergeConversationIDsPreservesTabAndKeepArchived(t *testing.T) {
	store := newTestStore(t)

	customTab, err := store.CreateTab("VIP")
	if err != nil {
		t.Fatalf("CreateTab: %v", err)
	}

	// 1) target == nil preserves source TabArchive and KeepArchived.
	if err := store.UpsertConversation(&Conversation{
		ConversationID: "src-nil",
		LastMessageTS:  5000,
		Tab:            TabArchive,
		KeepArchived:   true,
	}); err != nil {
		t.Fatalf("seed src-nil: %v", err)
	}
	if err := store.MergeConversationIDs("src-nil", "dst-nil"); err != nil {
		t.Fatalf("merge nil target: %v", err)
	}
	if got, _ := store.GetConversation("dst-nil"); got.Tab != TabArchive || !got.KeepArchived {
		t.Fatalf("dst-nil = %+v, want TabArchive keep=true", got)
	}

	// 2) target in TabInbox (older TS) + source in TabArchive (newer TS) -> preserves TabArchive.
	for _, c := range []*Conversation{
		{ConversationID: "src-arch", LastMessageTS: 5000, Tab: TabArchive},
		{ConversationID: "dst-inbox-old", LastMessageTS: 1000, Tab: TabInbox},
	} {
		if err := store.UpsertConversation(c); err != nil {
			t.Fatalf("seed %s: %v", c.ConversationID, err)
		}
	}
	if err := store.MergeConversationIDs("src-arch", "dst-inbox-old"); err != nil {
		t.Fatalf("merge src-arch -> dst-inbox-old: %v", err)
	}
	if got, _ := store.GetConversation("dst-inbox-old"); got.Tab != TabArchive {
		t.Fatalf("dst-inbox-old tab = %q, want %q", got.Tab, TabArchive)
	}

	// 3) target in TabInbox + source in custom tab -> preserves custom tab.
	for _, c := range []*Conversation{
		{ConversationID: "src-custom", LastMessageTS: 1000, Tab: customTab.TabID},
		{ConversationID: "dst-inbox-new", LastMessageTS: 5000, Tab: TabInbox},
	} {
		if err := store.UpsertConversation(c); err != nil {
			t.Fatalf("seed %s: %v", c.ConversationID, err)
		}
	}
	if err := store.MergeConversationIDs("src-custom", "dst-inbox-new"); err != nil {
		t.Fatalf("merge src-custom -> dst-inbox-new: %v", err)
	}
	if got, _ := store.GetConversation("dst-inbox-new"); got.Tab != customTab.TabID {
		t.Fatalf("dst-inbox-new tab = %q, want %q", got.Tab, customTab.TabID)
	}

	// 4) target in TabInbox + source KeepArchived -> preserves TabArchive and KeepArchived.
	for _, c := range []*Conversation{
		{ConversationID: "src-keep", LastMessageTS: 1000, Tab: TabArchive, KeepArchived: true},
		{ConversationID: "dst-keep", LastMessageTS: 5000, Tab: TabInbox},
	} {
		if err := store.UpsertConversation(c); err != nil {
			t.Fatalf("seed %s: %v", c.ConversationID, err)
		}
	}
	if err := store.MergeConversationIDs("src-keep", "dst-keep"); err != nil {
		t.Fatalf("merge src-keep -> dst-keep: %v", err)
	}
	if got, _ := store.GetConversation("dst-keep"); got.Tab != TabArchive || !got.KeepArchived {
		t.Fatalf("dst-keep = %+v, want TabArchive keep=true", got)
	}

	// 5) target in TabInbox (newer TS) + source in TabArchive (older TS, not KeepArchived) -> preserves TabArchive so merging archived LID/alias never unarchives.
	for _, c := range []*Conversation{
		{ConversationID: "src-old-arch", LastMessageTS: 1000, Tab: TabArchive},
		{ConversationID: "dst-newer-inbox", LastMessageTS: 5000, Tab: TabInbox},
	} {
		if err := store.UpsertConversation(c); err != nil {
			t.Fatalf("seed %s: %v", c.ConversationID, err)
		}
	}
	if err := store.MergeConversationIDs("src-old-arch", "dst-newer-inbox"); err != nil {
		t.Fatalf("merge src-old-arch -> dst-newer-inbox: %v", err)
	}
	if got, _ := store.GetConversation("dst-newer-inbox"); got.Tab != TabArchive {
		t.Fatalf("dst-newer-inbox tab = %q, want %q", got.Tab, TabArchive)
	}

	// 6) target in TabArchive (older TS) + source in TabInbox (newer TS, passive @lid) -> preserves TabArchive.
	for _, c := range []*Conversation{
		{ConversationID: "src-newer-inbox", LastMessageTS: 5000, Tab: TabInbox},
		{ConversationID: "dst-older-arch", LastMessageTS: 1000, Tab: TabArchive},
	} {
		if err := store.UpsertConversation(c); err != nil {
			t.Fatalf("seed %s: %v", c.ConversationID, err)
		}
	}
	if err := store.MergeConversationIDs("src-newer-inbox", "dst-older-arch"); err != nil {
		t.Fatalf("merge src-newer-inbox -> dst-older-arch: %v", err)
	}
	if got, _ := store.GetConversation("dst-older-arch"); got.Tab != TabArchive {
		t.Fatalf("dst-older-arch tab = %q, want %q", got.Tab, TabArchive)
	}

	// 7) target in custom tab + source KeepArchived -> preserves custom tab and records KeepArchived.
	for _, c := range []*Conversation{
		{ConversationID: "src-keep-custom", LastMessageTS: 5000, Tab: TabArchive, KeepArchived: true},
		{ConversationID: "dst-custom", LastMessageTS: 1000, Tab: customTab.TabID},
	} {
		if err := store.UpsertConversation(c); err != nil {
			t.Fatalf("seed %s: %v", c.ConversationID, err)
		}
	}
	if err := store.MergeConversationIDs("src-keep-custom", "dst-custom"); err != nil {
		t.Fatalf("merge src-keep-custom -> dst-custom: %v", err)
	}
	if got, _ := store.GetConversation("dst-custom"); got.Tab != customTab.TabID || !got.KeepArchived {
		t.Fatalf("dst-custom = %+v, want customTab keep=true", got)
	}

	// FindConversation returns (nil, nil) on missing row and the row when present.
	if missing, err := store.FindConversation("does-not-exist"); err != nil || missing != nil {
		t.Fatalf("FindConversation(missing) = (%+v, %v), want (nil, nil)", missing, err)
	}
	if present, err := store.FindConversation("dst-custom"); err != nil || present == nil {
		t.Fatalf("FindConversation(dst-custom) = (%+v, %v), want non-nil row", present, err)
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

func TestUnarchiveConversationAndSnapshotBehavior(t *testing.T) {
	store := newTestStore(t)

	customTab, err := store.CreateTab("Follow up")
	if err != nil {
		t.Fatalf("CreateTab: %v", err)
	}
	// UpsertConversation must persist Tab and KeepArchived directly on initial INSERT.
	for _, seed := range []*Conversation{
		{ConversationID: "arch", Name: "Archived", LastMessageTS: 5000, Tab: TabArchive},
		{ConversationID: "keep", Name: "Spam", LastMessageTS: 5000, Tab: TabArchive, KeepArchived: true},
		{ConversationID: "custom", Name: "Custom", LastMessageTS: 5000, Tab: customTab.TabID},
	} {
		if err := store.UpsertConversation(seed); err != nil {
			t.Fatalf("UpsertConversation(%s): %v", seed.ConversationID, err)
		}
	}
	if got, _ := store.GetConversation("arch"); got.Tab != TabArchive || got.KeepArchived {
		t.Fatalf("inserted arch = %+v, want TabArchive keep=false", got)
	}
	if got, _ := store.GetConversation("keep"); got.Tab != TabArchive || !got.KeepArchived {
		t.Fatalf("inserted keep = %+v, want TabArchive keep=true", got)
	}

	// ApplyConversationSnapshot must never unarchive a locally archived thread solely
	// from snapshotTS > existing.LastMessageTS.
	if err := store.ApplyConversationSnapshot(&Conversation{
		ConversationID: "arch",
		Name:           "Archived",
		LastMessageTS:  6000,
		UnreadCount:    1,
		Tab:            TabInbox,
	}); err != nil {
		t.Fatalf("newer active snapshot: %v", err)
	}
	if got, _ := store.GetConversation("arch"); got.Tab != TabArchive {
		t.Fatalf("newer active snapshot unarchived arch: tab = %q, want %q", got.Tab, TabArchive)
	}

	// UnarchiveConversation moves TabArchive -> TabInbox when KeepArchived is false,
	// leaves KeepArchived conversations archived, and preserves custom tabs.
	if err := store.UnarchiveConversation("keep"); err != nil {
		t.Fatalf("UnarchiveConversation(keep): %v", err)
	}
	if got, _ := store.GetConversation("keep"); got.Tab != TabArchive {
		t.Fatalf("UnarchiveConversation unlocked keep-archived thread: tab = %q", got.Tab)
	}
	if err := store.UnarchiveConversation("arch"); err != nil {
		t.Fatalf("UnarchiveConversation(arch): %v", err)
	}
	if got, _ := store.GetConversation("arch"); got.Tab != TabInbox {
		t.Fatalf("UnarchiveConversation(arch) tab = %q, want %q", got.Tab, TabInbox)
	}

	// Transitioning KeepArchived false -> true moves TabInbox -> TabArchive (and updates lock),
	// while preserving manual local unarchive on subsequent snapshots where KeepArchived stays true.
	if err := store.ApplyConversationSnapshot(&Conversation{
		ConversationID:    "arch",
		Name:              "Archived",
		LastMessageTS:     6500,
		Tab:               TabArchive,
		KeepArchived:      true,
		FolderStatusKnown: true,
	}); err != nil {
		t.Fatalf("transition to keep_archived: %v", err)
	}
	if got, _ := store.GetConversation("arch"); got.Tab != TabArchive || !got.KeepArchived {
		t.Fatalf("transition to keep_archived = %+v, want TabArchive keep=true", got)
	}
	if err := store.SetConversationTab("arch", TabInbox); err != nil {
		t.Fatalf("manual local unarchive: %v", err)
	}
	if err := store.ApplyConversationSnapshot(&Conversation{
		ConversationID:    "arch",
		Name:              "Archived",
		LastMessageTS:     6600,
		Tab:               TabArchive,
		KeepArchived:      true,
		FolderStatusKnown: true,
	}); err != nil {
		t.Fatalf("repeat keep_archived snapshot: %v", err)
	}
	if got, _ := store.GetConversation("arch"); got.Tab != TabInbox || !got.KeepArchived {
		t.Fatalf("repeat keep_archived hijacked manual unarchive: %+v", got)
	}
	// Stale snapshot (LastMessageTS < existing 6600) must not clear KeepArchived.
	if err := store.ApplyConversationSnapshot(&Conversation{
		ConversationID:    "arch",
		Name:              "Archived",
		LastMessageTS:     6550,
		Tab:               TabInbox,
		KeepArchived:      false,
		FolderStatusKnown: true,
	}); err != nil {
		t.Fatalf("stale ACTIVE snapshot: %v", err)
	}
	if got, _ := store.GetConversation("arch"); !got.KeepArchived || got.LastMessageTS != 6600 {
		t.Fatalf("stale ACTIVE snapshot mutated lock/ts: %+v", got)
	}
	// Status-omitted (UNKNOWN_CONVERSATION_STATUS -> FolderStatusKnown=false) newer snapshot must not clear KeepArchived.
	if err := store.ApplyConversationSnapshot(&Conversation{
		ConversationID:    "arch",
		Name:              "Archived",
		LastMessageTS:     6650,
		Tab:               TabInbox,
		KeepArchived:      false,
		FolderStatusKnown: false,
	}); err != nil {
		t.Fatalf("unknown-status snapshot: %v", err)
	}
	if got, _ := store.GetConversation("arch"); !got.KeepArchived {
		t.Fatalf("unknown-status snapshot cleared KeepArchived: %+v", got)
	}
	if err := store.ApplyConversationSnapshot(&Conversation{
		ConversationID:    "arch",
		Name:              "Archived",
		LastMessageTS:     6700,
		Tab:               TabInbox,
		KeepArchived:      false,
		FolderStatusKnown: true,
	}); err != nil {
		t.Fatalf("clear keep_archived: %v", err)
	}
	if got, _ := store.GetConversation("arch"); got.KeepArchived {
		t.Fatalf("expected KeepArchived cleared after ACTIVE snapshot, got %+v", got)
	}

	if err := store.ApplyConversationSnapshot(&Conversation{
		ConversationID:    "custom",
		Name:              "Custom",
		LastMessageTS:     7000,
		UnreadCount:       1,
		KeepArchived:      true,
		FolderStatusKnown: true,
	}); err != nil {
		t.Fatalf("newer custom-tab snapshot: %v", err)
	}
	if err := store.UnarchiveConversation("custom"); err != nil {
		t.Fatalf("UnarchiveConversation(custom): %v", err)
	}
	if got, _ := store.GetConversation("custom"); got.Tab != customTab.TabID {
		t.Fatalf("custom tab modified = %q, want %q", got.Tab, customTab.TabID)
	}
}

func TestUnarchiveGuardsMutedRestrictedAndMigrationArchivedTS(t *testing.T) {
	store := newTestStore(t)

	// Muted archived thread: passive UnarchiveConversation and StoreMessageAndMaybeUnarchive
	// must keep it archived, while explicit RecordOutgoingMessage unarchives it.
	if err := store.UpsertConversation(&Conversation{
		ConversationID:   "muted-arch",
		Name:             "Muted",
		LastMessageTS:    100,
		NotificationMode: NotificationModeMuted,
		Tab:              TabArchive,
	}); err != nil {
		t.Fatalf("seed muted-arch: %v", err)
	}
	if err := store.UnarchiveConversation("muted-arch"); err != nil {
		t.Fatalf("UnarchiveConversation(muted): %v", err)
	}
	if got, _ := store.GetConversation("muted-arch"); got.Tab != TabArchive {
		t.Fatalf("muted thread unarchived passively: tab = %q", got.Tab)
	}
	unarchived, err := store.StoreMessageAndMaybeUnarchive(&Message{
		MessageID:      "muted-in-1",
		ConversationID: "muted-arch",
		Body:           "ping",
		TimestampMS:    200,
		Status:         "INCOMING_COMPLETE",
	}, true, true, "")
	if err != nil || unarchived {
		t.Fatalf("StoreMessageAndMaybeUnarchive(muted) = (%v, %v), want (false, nil)", unarchived, err)
	}
	if got, _ := store.GetConversation("muted-arch"); got.Tab != TabArchive || got.LastMessageTS != 200 || got.QualifyingActivityTS != 200 {
		t.Fatalf("muted thread after incoming = %+v, want TabArchive ts=200", got)
	}
	if err := store.RecordOutgoingMessage(&Message{
		MessageID:      "muted-out-1",
		ConversationID: "muted-arch",
		Body:           "reply",
		IsFromMe:       true,
		TimestampMS:    300,
		Status:         "OUTGOING_SENDING",
	}, ""); err != nil {
		t.Fatalf("RecordOutgoingMessage(muted): %v", err)
	}
	if got, _ := store.GetConversation("muted-arch"); got.Tab != TabInbox {
		t.Fatalf("muted thread after explicit outgoing = %q, want TabInbox", got.Tab)
	}

	// SetConversationsTab to TabArchive latches archived_ts = max(last_message_ts, qualifying_activity_ts).
	if err := store.UpsertConversation(&Conversation{
		ConversationID: "batch-arch",
		Name:           "Batch",
		LastMessageTS:  450,
		Tab:            TabInbox,
	}); err != nil {
		t.Fatalf("seed batch-arch: %v", err)
	}
	if err := store.SetConversationsTab([]string{"batch-arch"}, TabArchive); err != nil {
		t.Fatalf("SetConversationsTab: %v", err)
	}
	if got, _ := store.GetConversation("batch-arch"); got.Tab != TabArchive || got.ArchivedTS != 450 {
		t.Fatalf("batch-arch = %+v, want TabArchive ArchivedTS=450", got)
	}

	// RestrictedFolder lock survives stale/status-omitted ACTIVE snapshots and preserves on merge.
	if err := store.ApplyConversationSnapshot(&Conversation{
		ConversationID:    "spam-conv",
		Name:              "Spam",
		LastMessageTS:     500,
		Tab:               TabArchive,
		KeepArchived:      true,
		RestrictedFolder:  true,
		FolderStatusKnown: true,
	}); err != nil {
		t.Fatalf("seed spam-conv: %v", err)
	}
	if err := store.ApplyConversationSnapshot(&Conversation{
		ConversationID:    "spam-conv",
		Name:              "Spam",
		LastMessageTS:     400, // stale
		Tab:               TabInbox,
		KeepArchived:      false,
		RestrictedFolder:  false,
		FolderStatusKnown: true,
	}); err != nil {
		t.Fatalf("stale ACTIVE on spam: %v", err)
	}
	if err := store.ApplyConversationSnapshot(&Conversation{
		ConversationID:    "spam-conv",
		Name:              "Spam",
		LastMessageTS:     600,
		Tab:               TabInbox,
		KeepArchived:      false,
		RestrictedFolder:  false,
		FolderStatusKnown: false, // status omitted
	}); err != nil {
		t.Fatalf("unknown status on spam: %v", err)
	}
	if got, _ := store.GetConversation("spam-conv"); !got.RestrictedFolder || !got.KeepArchived || got.Tab != TabArchive {
		t.Fatalf("spam-conv = %+v, want locked RestrictedFolder", got)
	}

	// DB migration initializes archived_ts for pre-existing archived rows once on upgrade.
	path := t.TempDir() + "/legacy.db"
	rawDB, err := New(path)
	if err != nil {
		t.Fatalf("New(legacy): %v", err)
	}
	if _, err := rawDB.db.Exec(`INSERT INTO conversations (conversation_id, name, last_message_ts, tab) VALUES ('pre-arch', 'Legacy', 900, 'archive')`); err != nil {
		t.Fatalf("insert pre-arch: %v", err)
	}
	// Simulate pre-upgrade schema by dropping archived_ts via SQLite if possible, or reset and verify New() migration.
	if _, err := rawDB.db.Exec(`ALTER TABLE conversations DROP COLUMN archived_ts`); err != nil {
		rawDB.Close()
		t.Fatalf("drop archived_ts for migration test: %v", err)
	}
	rawDB.Close()

	reopened, err := New(path)
	if err != nil {
		t.Fatalf("reopen migrated db: %v", err)
	}
	defer reopened.Close()
	if got, err := reopened.GetConversation("pre-arch"); err != nil || got.ArchivedTS != 900 || got.ArchivedUS != 900*1000+999 {
		t.Fatalf("migrated pre-arch = %+v (err=%v), want ArchivedTS=900 ArchivedUS=900999", got, err)
	}

	// DB migration backfills folder_lock_us for pre-existing locked conversations.
	lockPath := t.TempDir() + "/legacy_folder_lock.db"
	lockDB, err := New(lockPath)
	if err != nil {
		t.Fatalf("New(legacy_folder_lock): %v", err)
	}
	if _, err := lockDB.db.Exec(`
		INSERT INTO conversations (conversation_id, name, last_message_ts, last_message_us, tab, keep_archived, restricted_folder)
		VALUES
			('pre-spam', 'Spam', 900, 900250, 'archive', 1, 1),
			('pre-keep', 'Keep', 800, 0, 'archive', 1, 0),
			('pre-open', 'Open', 700, 700500, 'archive', 0, 0)
	`); err != nil {
		lockDB.Close()
		t.Fatalf("insert pre-upgrade folder lock rows: %v", err)
	}
	if _, err := lockDB.db.Exec(`ALTER TABLE conversations DROP COLUMN folder_lock_us`); err != nil {
		lockDB.Close()
		t.Fatalf("drop folder_lock_us for migration test: %v", err)
	}
	lockDB.Close()

	reopenedLockDB, err := New(lockPath)
	if err != nil {
		t.Fatalf("reopen migrated folder_lock_us db: %v", err)
	}
	defer reopenedLockDB.Close()
	if got, err := reopenedLockDB.GetConversation("pre-spam"); err != nil || got.FolderLockUS != 900250 {
		t.Fatalf("migrated pre-spam = %+v (err=%v), want FolderLockUS=900250", got, err)
	}
	if got, err := reopenedLockDB.GetConversation("pre-keep"); err != nil || got.FolderLockUS != 800*1000 {
		t.Fatalf("migrated pre-keep = %+v (err=%v), want FolderLockUS=800000", got, err)
	}
	if got, err := reopenedLockDB.GetConversation("pre-open"); err != nil || got.FolderLockUS != 0 {
		t.Fatalf("migrated pre-open = %+v (err=%v), want FolderLockUS=0", got, err)
	}

	// Equal-timestamp delayed ACTIVE snapshot must never clear existing Spam/Blocked
	// or KeepArchived locks, while an equal-timestamp stricter lock still applies.
	if err := store.ApplyConversationSnapshot(&Conversation{
		ConversationID:    "spam-eq",
		Name:              "SpamEq",
		LastMessageTS:     500,
		Tab:               TabArchive,
		KeepArchived:      true,
		RestrictedFolder:  true,
		FolderStatusKnown: true,
	}); err != nil {
		t.Fatalf("seed spam-eq: %v", err)
	}
	if err := store.ApplyConversationSnapshot(&Conversation{
		ConversationID:    "spam-eq",
		Name:              "SpamEq",
		LastMessageTS:     500, // equal timestamp delayed ACTIVE
		Tab:               TabInbox,
		KeepArchived:      false,
		RestrictedFolder:  false,
		FolderStatusKnown: true,
	}); err != nil {
		t.Fatalf("equal-ts ACTIVE on spam-eq: %v", err)
	}
	if got, _ := store.GetConversation("spam-eq"); !got.RestrictedFolder || !got.KeepArchived || got.Tab != TabArchive {
		t.Fatalf("equal-ts ACTIVE cleared RestrictedFolder lock: %+v", got)
	}

	if err := store.UpsertConversation(&Conversation{
		ConversationID: "inbox-eq",
		Name:           "InboxEq",
		LastMessageTS:  500,
		Tab:            TabInbox,
	}); err != nil {
		t.Fatalf("seed inbox-eq: %v", err)
	}
	if err := store.ApplyConversationSnapshot(&Conversation{
		ConversationID:    "inbox-eq",
		Name:              "InboxEq",
		LastMessageTS:     500, // equal-ts move into SPAM folder
		Tab:               TabArchive,
		KeepArchived:      true,
		RestrictedFolder:  true,
		FolderStatusKnown: true,
	}); err != nil {
		t.Fatalf("equal-ts SPAM on inbox-eq: %v", err)
	}
	if got, _ := store.GetConversation("inbox-eq"); !got.RestrictedFolder || !got.KeepArchived || got.Tab != TabArchive {
		t.Fatalf("equal-ts stricter SPAM snapshot not applied: %+v", got)
	}
}

func TestApplyConversationSnapshotFolderLockTracksMoveOutOfSpam(t *testing.T) {
	store := newTestStore(t)

	// 1) Spam snapshot at T=1000 sets RestrictedFolder + KeepArchived and records FolderLockUS=1000*1000.
	if err := store.ApplyConversationSnapshot(&Conversation{
		ConversationID:    "spam-unmark",
		Name:              "Not Spam",
		LastMessageTS:     1000,
		LastMessageUS:     1000 * 1000,
		Tab:               TabArchive,
		KeepArchived:      true,
		RestrictedFolder:  true,
		FolderStatusKnown: true,
	}); err != nil {
		t.Fatalf("seed spam snapshot: %v", err)
	}
	if got, _ := store.GetConversation("spam-unmark"); got.FolderLockUS != 1000*1000 || !got.RestrictedFolder || !got.KeepArchived {
		t.Fatalf("after spam snapshot = %+v, want FolderLockUS=1000000 locked", got)
	}

	// 2) User marks thread Not Spam on phone with no new message: ACTIVE snapshot at T=1000 ties lock time.
	if err := store.ApplyConversationSnapshot(&Conversation{
		ConversationID:    "spam-unmark",
		Name:              "Not Spam",
		LastMessageTS:     1000,
		LastMessageUS:     1000 * 1000,
		Tab:               TabInbox,
		KeepArchived:      false,
		RestrictedFolder:  false,
		FolderStatusKnown: true,
	}); err != nil {
		t.Fatalf("equal-ts ACTIVE snapshot: %v", err)
	}
	if got, _ := store.GetConversation("spam-unmark"); !got.RestrictedFolder || !got.KeepArchived || got.FolderLockUS != 1000*1000 {
		t.Fatalf("equal-ts ACTIVE cleared lock unexpectedly: %+v", got)
	}

	// 3) Next live message arrives at T=2000 BEFORE its ACTIVE snapshot, advancing last_message_us to 2000*1000.
	unarchived, err := store.StoreMessageAndMaybeUnarchive(&Message{
		MessageID:      "msg-2000",
		ConversationID: "spam-unmark",
		Body:           "follow up",
		TimestampMS:    2000,
		TimestampUS:    2000 * 1000,
		Status:         "INCOMING_COMPLETE",
	}, true, true, "")
	if err != nil || unarchived {
		t.Fatalf("msg-2000 unarchived = (%v, %v), want (false, nil)", unarchived, err)
	}

	// 4) Its ACTIVE snapshot arrives at T=2000 (tying last_message_us, but > FolderLockUS=1000*1000) -> clears lock!
	if err := store.ApplyConversationSnapshot(&Conversation{
		ConversationID:    "spam-unmark",
		Name:              "Not Spam",
		LastMessageTS:     2000,
		LastMessageUS:     2000 * 1000,
		Tab:               TabInbox,
		KeepArchived:      false,
		RestrictedFolder:  false,
		FolderStatusKnown: true,
	}); err != nil {
		t.Fatalf("newer-than-lock ACTIVE snapshot: %v", err)
	}
	if got, _ := store.GetConversation("spam-unmark"); got.RestrictedFolder || got.KeepArchived || got.FolderLockUS != 0 {
		t.Fatalf("ACTIVE snapshot newer than lock did not clear lock: %+v", got)
	}

	// 5) Subsequent live message at T=3000 now unarchives normally.
	unarchived, err = store.StoreMessageAndMaybeUnarchive(&Message{
		MessageID:      "msg-3000",
		ConversationID: "spam-unmark",
		Body:           "back in inbox",
		TimestampMS:    3000,
		TimestampUS:    3000 * 1000,
		Status:         "INCOMING_COMPLETE",
	}, true, true, "")
	if err != nil || !unarchived {
		t.Fatalf("msg-3000 unarchived = (%v, %v), want (true, nil)", unarchived, err)
	}
	if got, _ := store.GetConversation("spam-unmark"); got.Tab != TabInbox {
		t.Fatalf("after msg-3000 tab = %q, want %q", got.Tab, TabInbox)
	}

	// 6) Re-lock at T=4000, then live messages arrive at T=5000 and T=6000 BEFORE the
	// T=5000 ACTIVE snapshot arrives. Even though T=5000 < existing last_message_us (6000),
	// it is > FolderLockUS (4000) and must clear the lock.
	if err := store.ApplyConversationSnapshot(&Conversation{
		ConversationID:    "spam-unmark",
		Name:              "Not Spam",
		LastMessageTS:     4000,
		LastMessageUS:     4000 * 1000,
		Tab:               TabArchive,
		KeepArchived:      true,
		RestrictedFolder:  true,
		FolderStatusKnown: true,
	}); err != nil {
		t.Fatalf("re-lock at 4000: %v", err)
	}
	for _, ts := range []int64{5000, 6000} {
		unarchived, err := store.StoreMessageAndMaybeUnarchive(&Message{
			MessageID:      fmt.Sprintf("msg-%d", ts),
			ConversationID: "spam-unmark",
			Body:           fmt.Sprintf("msg %d", ts),
			TimestampMS:    ts,
			TimestampUS:    ts * 1000,
			Status:         "INCOMING_COMPLETE",
		}, true, true, "")
		if err != nil || unarchived {
			t.Fatalf("msg-%d while locked = (%v, %v), want (false, nil)", ts, unarchived, err)
		}
	}
	if err := store.ApplyConversationSnapshot(&Conversation{
		ConversationID:    "spam-unmark",
		Name:              "Not Spam",
		LastMessageTS:     5000, // trails existing last_message_us (6000), but > FolderLockUS (4000)
		LastMessageUS:     5000 * 1000,
		Tab:               TabInbox,
		KeepArchived:      false,
		RestrictedFolder:  false,
		FolderStatusKnown: true,
	}); err != nil {
		t.Fatalf("late ACTIVE snapshot at 5000: %v", err)
	}
	if got, _ := store.GetConversation("spam-unmark"); got.RestrictedFolder || got.KeepArchived || got.FolderLockUS != 0 || got.LastMessageTS != 6000 {
		t.Fatalf("late ACTIVE snapshot > lock did not clear lock (or regressed recency): %+v", got)
	}

	// 7) KEEP_ARCHIVED lock at T2, new message at T3, user moves to Inbox, then
	// delayed T1 SPAM snapshot arrives (< FolderLockUS T2) -> must NOT restrict or re-archive.
	if err := store.ApplyConversationSnapshot(&Conversation{
		ConversationID:    "keep-then-old-spam",
		Name:              "KeepThenOldSpam",
		LastMessageTS:     2000,
		LastMessageUS:     2000 * 1000,
		Tab:               TabArchive,
		KeepArchived:      true,
		FolderStatusKnown: true,
	}); err != nil {
		t.Fatalf("seed KEEP_ARCHIVED at T2: %v", err)
	}
	if _, err := store.StoreMessageAndMaybeUnarchive(&Message{
		MessageID:      "msg-keep-t3",
		ConversationID: "keep-then-old-spam",
		Body:           "t3",
		TimestampMS:    3000,
		TimestampUS:    3000 * 1000,
		Status:         "INCOMING_COMPLETE",
	}, true, true, ""); err != nil {
		t.Fatalf("store msg-keep-t3: %v", err)
	}
	if err := store.SetConversationTab("keep-then-old-spam", TabInbox); err != nil {
		t.Fatalf("SetConversationTab(TabInbox): %v", err)
	}
	if err := store.ApplyConversationSnapshot(&Conversation{
		ConversationID:    "keep-then-old-spam",
		Name:              "KeepThenOldSpam",
		LastMessageTS:     1000, // T1 < FolderLockUS (T2=2000)
		LastMessageUS:     1000 * 1000,
		Tab:               TabArchive,
		KeepArchived:      true,
		RestrictedFolder:  true,
		FolderStatusKnown: true,
	}); err != nil {
		t.Fatalf("delayed T1 SPAM snapshot: %v", err)
	}
	if got, _ := store.GetConversation("keep-then-old-spam"); got.Tab != TabInbox || got.RestrictedFolder || got.FolderLockUS != 2000*1000 {
		t.Fatalf("delayed T1 SPAM snapshot overrode T2 lock / moved Inbox to Archive: %+v", got)
	}
}

func TestApplyConversationSnapshotSpamMoveAfterHostClockProjector(t *testing.T) {
	store := newTestStore(t)

	// 1) Initial conversation in Inbox on phone clock at 1000 ms.
	if err := store.ApplyConversationSnapshot(&Conversation{
		ConversationID:    "spam-host-skew",
		Name:              "Skew",
		LastMessageTS:     1000,
		LastMessageUS:     1_000_000,
		Tab:               TabInbox,
		FolderStatusKnown: true,
	}); err != nil {
		t.Fatalf("seed inbox snapshot: %v", err)
	}

	// 2) Projector sets conversation recency from host clock (5000 ms > phone clock).
	if err := store.RecordProjectedOutgoingMessageAt(&Message{
		MessageID:      "proj-host-5000",
		ConversationID: "spam-host-skew",
		Body:           "projected",
		IsFromMe:       true,
		TimestampMS:    5000,
		Status:         "sent",
		SourcePlatform: "whatsapp",
	}, "outbox-host-skew", 4500, true); err != nil {
		t.Fatalf("RecordProjectedOutgoingMessageAt: %v", err)
	}

	// 3) Phone moves thread to Spam with phone timestamp 4000 ms (< host 5000 ms).
	// Folder ordering must use the phone-time watermark rather than host recency.
	if err := store.ApplyConversationSnapshot(&Conversation{
		ConversationID:    "spam-host-skew",
		Name:              "Skew",
		LastMessageTS:     4000,
		LastMessageUS:     4_000_000,
		Tab:               TabArchive,
		KeepArchived:      true,
		RestrictedFolder:  true,
		FolderStatusKnown: true,
	}); err != nil {
		t.Fatalf("ApplyConversationSnapshot(SPAM): %v", err)
	}

	got, err := store.GetConversation("spam-host-skew")
	if err != nil {
		t.Fatalf("GetConversation: %v", err)
	}
	if got.Tab != TabArchive || !got.KeepArchived || !got.RestrictedFolder || got.FolderLockUS != 4_000_000 {
		t.Fatalf("Spam snapshot ignored after host-clock projection: %+v", got)
	}
	if got.LastMessageTS != 5000 || got.LastMessageUS != 5_000_000 {
		t.Fatalf("LastMessageTS/US regressed = (%d, %d), want (5000, 5000000)", got.LastMessageTS, got.LastMessageUS)
	}
}

func TestApplyConversationSnapshotPhoneLastMessageUSAndStaleCheck(t *testing.T) {
	store := newTestStore(t)

	// Case 1: Pre-existing row with phone_last_message_us=0 compares against last_message_us
	// and does not raise phone_last_message_us from a rejected stale snapshot.
	if err := store.UpsertConversation(&Conversation{
		ConversationID:     "zero-phone-us",
		Name:               "ZeroPhoneUS",
		LastMessageTS:      3000,
		LastMessageUS:      3_000_000,
		PhoneLastMessageUS: 0,
		Tab:                TabInbox,
	}); err != nil {
		t.Fatalf("seed zero-phone-us: %v", err)
	}
	for _, snap := range []struct {
		ts         int64
		restricted bool
	}{
		{ts: 2000, restricted: false},
		{ts: 2500, restricted: true},
	} {
		if err := store.ApplyConversationSnapshot(&Conversation{
			ConversationID:    "zero-phone-us",
			Name:              "ZeroPhoneUS",
			LastMessageTS:     snap.ts,
			LastMessageUS:     snap.ts * 1000,
			Tab:               TabArchive,
			KeepArchived:      true,
			RestrictedFolder:  snap.restricted,
			FolderStatusKnown: true,
		}); err != nil {
			t.Fatalf("ApplyConversationSnapshot(%d): %v", snap.ts, err)
		}
		got, err := store.GetConversation("zero-phone-us")
		if err != nil {
			t.Fatalf("GetConversation: %v", err)
		}
		if got.Tab != TabInbox || got.KeepArchived || got.RestrictedFolder || got.PhoneLastMessageUS != 0 {
			t.Fatalf("stale snapshot %d modified zero-phone-us: %+v", snap.ts, got)
		}
	}

	// Case 2: Snapshot at 1000 followed by live Google message with content at 3000
	// raises phone_last_message_us to 3000000 so a late KEEP_ARCHIVED/Spam snapshot at 2000 is rejected.
	if err := store.ApplyConversationSnapshot(&Conversation{
		ConversationID:    "live-phone-us",
		Name:              "LivePhoneUS",
		LastMessageTS:     1000,
		LastMessageUS:     1_000_000,
		Tab:               TabInbox,
		FolderStatusKnown: true,
	}); err != nil {
		t.Fatalf("seed live-phone-us: %v", err)
	}
	// Contentless Google frame at 4000 must NOT raise phone_last_message_us.
	if _, err := store.StoreGoogleMessageAndReconcileWithOptions(&Message{
		MessageID:      "contentless-4000",
		ConversationID: "live-phone-us",
		Body:           "",
		TimestampMS:    4000,
		TimestampUS:    4_000_000,
		Status:         "INCOMING_COMPLETE",
		SourcePlatform: "sms",
	}, "", MessageStoreOptions{AdvanceRecency: true}); err != nil {
		t.Fatalf("store contentless: %v", err)
	}
	if got, _ := store.GetConversation("live-phone-us"); got.PhoneLastMessageUS != 1_000_000 {
		t.Fatalf("contentless message raised PhoneLastMessageUS = %d, want 1000000", got.PhoneLastMessageUS)
	}

	// Live Google message with content at 3000 raises phone_last_message_us to 3000000.
	if _, err := store.StoreGoogleMessageAndReconcileWithOptions(&Message{
		MessageID:      "content-3000",
		ConversationID: "live-phone-us",
		Body:           "hello from phone",
		TimestampMS:    3000,
		TimestampUS:    3_000_000,
		Status:         "INCOMING_COMPLETE",
		SourcePlatform: "sms",
	}, "", MessageStoreOptions{AdvanceRecency: true}); err != nil {
		t.Fatalf("store content 3000: %v", err)
	}
	if got, _ := store.GetConversation("live-phone-us"); got.PhoneLastMessageUS != 3_000_000 {
		t.Fatalf("PhoneLastMessageUS after content = %d, want 3000000", got.PhoneLastMessageUS)
	}

	// Late KEEP_ARCHIVED and Spam snapshots from 2000 (< 3000) are rejected.
	for _, restricted := range []bool{false, true} {
		if err := store.ApplyConversationSnapshot(&Conversation{
			ConversationID:    "live-phone-us",
			Name:              "LivePhoneUS",
			LastMessageTS:     2000,
			LastMessageUS:     2_000_000,
			Tab:               TabArchive,
			KeepArchived:      true,
			RestrictedFolder:  restricted,
			FolderStatusKnown: true,
		}); err != nil {
			t.Fatalf("late snapshot 2000 (restricted=%v): %v", restricted, err)
		}
		got, _ := store.GetConversation("live-phone-us")
		if got.Tab != TabInbox || got.KeepArchived || got.RestrictedFolder || got.PhoneLastMessageUS != 3_000_000 {
			t.Fatalf("late snapshot 2000 moved/mutated live-phone-us: %+v", got)
		}
	}

	// Newer snapshot at 3500 (>= 3000) is accepted and raises phone_last_message_us.
	if err := store.ApplyConversationSnapshot(&Conversation{
		ConversationID:    "live-phone-us",
		Name:              "LivePhoneUS",
		LastMessageTS:     3500,
		LastMessageUS:     3_500_000,
		Tab:               TabArchive,
		KeepArchived:      true,
		FolderStatusKnown: true,
	}); err != nil {
		t.Fatalf("newer snapshot 3500: %v", err)
	}
	if got, _ := store.GetConversation("live-phone-us"); got.Tab != TabArchive || !got.KeepArchived || got.PhoneLastMessageUS != 3_500_000 {
		t.Fatalf("newer snapshot 3500 = %+v, want TabArchive KeepArchived PhoneLastMessageUS=3500000", got)
	}
}
