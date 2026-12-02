package whatsapplive

import (
	"context"
	"encoding/json"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/whatsmeow"
	waE2E "go.mau.fi/whatsmeow/proto/waE2E"
	waHistorySync "go.mau.fi/whatsmeow/proto/waHistorySync"
	wastore "go.mau.fi/whatsmeow/store"
	watypes "go.mau.fi/whatsmeow/types"
	waevents "go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"

	"github.com/maxghenis/openmessage/internal/db"
)

type groupTestContacts struct {
	wastore.NoopStore
	byJID map[string]watypes.ContactInfo
}

func (c *groupTestContacts) GetContact(_ context.Context, jid watypes.JID) (watypes.ContactInfo, error) {
	if c == nil {
		return watypes.ContactInfo{}, nil
	}
	if info, ok := c.byJID[jid.ToNonAD().String()]; ok {
		return info, nil
	}
	return watypes.ContactInfo{}, nil
}

type groupTestLIDs struct {
	wastore.NoopStore
	lidToPN map[string]watypes.JID
}

func (l *groupTestLIDs) GetPNForLID(_ context.Context, lid watypes.JID) (watypes.JID, error) {
	if l == nil {
		return watypes.EmptyJID, nil
	}
	return l.lidToPN[lid.ToNonAD().String()], nil
}

func newGroupTestBridge(t *testing.T, ownPhone string) (*Bridge, *db.Store) {
	t.Helper()
	store, err := db.New(":memory:")
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	t.Cleanup(func() {
		_ = store.Close()
	})
	ownJID := watypes.NewJID(ownPhone, watypes.DefaultUserServer)
	bridge := &Bridge{
		store:                    store,
		logger:                   zerolog.Nop(),
		connected:                true,
		recentlyLeftGroups:       make(map[string]time.Time),
		groupEnrichInFlight:      make(map[string]bool),
		groupEnrichCooldownUntil: make(map[string]time.Time),
		joinedGroupsCache:        make(map[string]joinedGroupCacheEntry),
		client: &whatsmeow.Client{
			Store: &wastore.Device{
				ID:       &ownJID,
				PushName: "Lex Crane",
			},
		},
	}
	return bridge, store
}

func stubGroupTestSeams(t *testing.T) {
	t.Helper()
	origIsConnected := clientIsConnected
	origGetGroupInfo := getGroupInfo
	origGetJoinedGroups := getJoinedGroups
	origCooldown := groupEnrichCooldown
	origPermanentCooldown := permanentGroupEnrichCooldown
	origSpacing := groupEnrichMinSpacing
	t.Cleanup(func() {
		clientIsConnected = origIsConnected
		getGroupInfo = origGetGroupInfo
		getJoinedGroups = origGetJoinedGroups
		groupEnrichCooldown = origCooldown
		permanentGroupEnrichCooldown = origPermanentCooldown
		groupEnrichMinSpacing = origSpacing
	})
	clientIsConnected = func(_ *whatsmeow.Client) bool { return true }
	groupEnrichMinSpacing = 0
}

func TestEnrichGroupConversationDeduplicatesAppliesCooldownAndGlobal429Backoff(t *testing.T) {
	stubGroupTestSeams(t)
	bridge, _ := newGroupTestBridge(t, "12268088753")
	groupJID := watypes.NewJID("120363421977423583", watypes.GroupServer)
	otherGroupJID := watypes.NewJID("120363421977423599", watypes.GroupServer)

	entered := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	getGroupInfo = func(_ *whatsmeow.Client, _ context.Context, jid watypes.JID) (*watypes.GroupInfo, error) {
		n := calls.Add(1)
		if n == 1 {
			close(entered)
			<-release
		}
		return nil, whatsmeow.ErrIQRateOverLimit
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		bridge.enrichGroupConversation(groupJID)
	}()

	<-entered
	// While the first call is in flight, a synchronous acquire for the same group must be rejected.
	if _, ok := bridge.tryAcquireGroupEnrich(waConversationID(groupJID)); ok {
		t.Fatal("expected in-flight group enrichment to reject concurrent acquire")
	}
	for range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			bridge.enrichGroupConversation(groupJID)
		}()
	}
	close(release)
	wg.Wait()

	// Subsequent calls within cooldown — including to OTHER groups after a 429 — must be skipped.
	bridge.enrichGroupConversation(groupJID)
	bridge.enrichGroupConversation(otherGroupJID)

	if got := calls.Load(); got != 1 {
		t.Fatalf("getGroupInfo calls = %d, want 1", got)
	}
}

func TestEnrichGroupConversationDisconnectedDuringWaitDoesNotStampCooldown(t *testing.T) {
	stubGroupTestSeams(t)
	groupEnrichMinSpacing = 10 * time.Millisecond
	bridge, store := newGroupTestBridge(t, "12268088753")
	groupJID := watypes.NewJID("120363421977423583", watypes.GroupServer)

	// Force a spacing wait, and simulate disconnecting before the RPC executes.
	bridge.groupEnrichMu.Lock()
	bridge.groupEnrichNextAt = time.Now().Add(15 * time.Millisecond)
	bridge.groupEnrichMu.Unlock()

	var calls atomic.Int32
	getGroupInfo = func(_ *whatsmeow.Client, _ context.Context, jid watypes.JID) (*watypes.GroupInfo, error) {
		calls.Add(1)
		return &watypes.GroupInfo{
			JID:       jid,
			GroupName: watypes.GroupName{Name: "Reconnected Group"},
		}, nil
	}

	var checkCalls atomic.Int32
	clientIsConnected = func(_ *whatsmeow.Client) bool {
		return checkCalls.Add(1) == 1
	}
	bridge.enrichGroupConversation(groupJID)
	if calls.Load() != 0 {
		t.Fatalf("expected 0 RPC calls when disconnected before RPC, got %d", calls.Load())
	}

	// Reconnect immediately: must not be suppressed by cooldown from the unattempted call.
	clientIsConnected = func(_ *whatsmeow.Client) bool { return true }
	bridge.enrichGroupConversation(groupJID)
	if calls.Load() != 1 {
		t.Fatalf("expected immediate retry after reconnect to call getGroupInfo once, got %d", calls.Load())
	}
	convo, err := store.GetConversation(waConversationID(groupJID))
	if err != nil || convo == nil || convo.Name != "Reconnected Group" {
		t.Fatalf("conversation = %+v, %v; want Reconnected Group", convo, err)
	}
}

func TestEnrichGroupConversationPermanentErrorUsesLongerCooldown(t *testing.T) {
	stubGroupTestSeams(t)
	groupEnrichCooldown = 1 * time.Millisecond
	permanentGroupEnrichCooldown = 1 * time.Hour
	bridge, _ := newGroupTestBridge(t, "12268088753")
	groupJID := watypes.NewJID("120363421977423500", watypes.GroupServer)

	var calls atomic.Int32
	getGroupInfo = func(_ *whatsmeow.Client, _ context.Context, _ watypes.JID) (*watypes.GroupInfo, error) {
		calls.Add(1)
		return nil, whatsmeow.ErrNotInGroup
	}

	bridge.enrichGroupConversation(groupJID)
	time.Sleep(5 * time.Millisecond)
	bridge.enrichGroupConversation(groupJID)

	if got := calls.Load(); got != 1 {
		t.Fatalf("getGroupInfo calls = %d, want 1 after ErrNotInGroup permanent cooldown", got)
	}
}

func TestReconcileStoredGroupChatsUpdatesSubjectsUnnamedGroupsAndCache(t *testing.T) {
	stubGroupTestSeams(t)
	bridge, store := newGroupTestBridge(t, "12268088753")
	var convChanges atomic.Int32
	bridge.callbacks.OnConversationsChange = func() {
		convChanges.Add(1)
	}

	namedGroupID := "whatsapp:120363400000000001@g.us"
	unnamedGroupID := "whatsapp:120363421977423583@g.us"
	fallbackGroupID := "whatsapp:120363400000000002@g.us"
	broadcastID := "whatsapp:status@broadcast"

	for _, c := range []*db.Conversation{
		{
			ConversationID: namedGroupID,
			Name:           "120363400000000001@g.us",
			IsGroup:        true,
			Participants:   "[]",
			LastMessageTS:  5000,
			UnreadCount:    2,
			SourcePlatform: "whatsapp",
		},
		{
			ConversationID: unnamedGroupID,
			Name:           "120363421977423583@g.us",
			IsGroup:        true,
			Participants:   `[{"name":"Robyn Gaudet","number":"+17809039186"},{"name":"Jody Campeau","number":"+12507977590"},{"name":"Lex Crane","number":"+12268088753"}]`,
			SourcePlatform: "whatsapp",
		},
		{
			ConversationID: fallbackGroupID,
			Name:           "120363400000000002@g.us",
			IsGroup:        true,
			Participants:   "[]",
			SourcePlatform: "whatsapp",
		},
		{
			ConversationID: broadcastID,
			Name:           "status@broadcast",
			IsGroup:        true,
			Participants:   "[]",
			SourcePlatform: "whatsapp",
		},
	} {
		if err := store.UpsertConversation(c); err != nil {
			t.Fatalf("seed %s: %v", c.ConversationID, err)
		}
	}

	var joinedCalls, groupInfoCalls atomic.Int32
	getJoinedGroups = func(_ *whatsmeow.Client, _ context.Context) ([]*watypes.GroupInfo, error) {
		joinedCalls.Add(1)
		return []*watypes.GroupInfo{
			{
				JID:       watypes.NewJID("120363400000000001", watypes.GroupServer),
				GroupName: watypes.GroupName{Name: "Project Alpha"},
				Participants: []watypes.GroupParticipant{
					{JID: watypes.NewJID("15550001111", watypes.DefaultUserServer), DisplayName: "Alice"},
				},
			},
			{
				JID: watypes.NewJID("120363421977423583", watypes.GroupServer),
				// Realistic WhatsApp groups leave DisplayName empty and preserve prior resolved names.
				Participants: []watypes.GroupParticipant{
					{JID: watypes.NewJID("17809039186", watypes.DefaultUserServer)},
					{JID: watypes.NewJID("12507977590", watypes.DefaultUserServer)},
					{JID: watypes.NewJID("12268088753", watypes.DefaultUserServer)},
				},
			},
		}, nil
	}
	getGroupInfo = func(_ *whatsmeow.Client, _ context.Context, jid watypes.JID) (*watypes.GroupInfo, error) {
		groupInfoCalls.Add(1)
		if jid.User != "120363400000000002" {
			t.Fatalf("unexpected GetGroupInfo lookup for %s", jid.String())
		}
		return &watypes.GroupInfo{
			JID:       jid,
			GroupName: watypes.GroupName{Name: "Fallback Club"},
			Participants: []watypes.GroupParticipant{
				{JID: watypes.NewJID("15550002222", watypes.DefaultUserServer), DisplayName: "Bob"},
			},
		}, nil
	}

	bridge.reconcileStoredGroupChats()

	// Cached joined groups and @broadcast chats must never trigger per-group GetGroupInfo IQs.
	bridge.enrichGroupConversation(watypes.NewJID("120363400000000001", watypes.GroupServer))
	bridge.enrichGroupConversation(watypes.NewJID("status", watypes.BroadcastServer))

	if got := joinedCalls.Load(); got != 1 {
		t.Fatalf("getJoinedGroups calls = %d, want 1", got)
	}
	if got := groupInfoCalls.Load(); got != 1 {
		t.Fatalf("getGroupInfo calls = %d, want 1 (only fallback group)", got)
	}
	if convChanges.Load() == 0 {
		t.Fatal("expected OnConversationsChange callback after group reconciliation")
	}

	named, err := store.GetConversation(namedGroupID)
	if err != nil || named == nil || named.Name != "Project Alpha" {
		t.Fatalf("named group = %+v, %v; want Project Alpha", named, err)
	}
	if named.LastMessageTS != 5000 || named.UnreadCount != 2 {
		t.Fatalf("named group timestamps/unread clobbered: %+v", named)
	}

	unnamed, err := store.GetConversation(unnamedGroupID)
	if err != nil || unnamed == nil || unnamed.Name != "Jody Campeau & Robyn Gaudet" {
		t.Fatalf("unnamed group = %+v, %v; want Jody Campeau & Robyn Gaudet", unnamed, err)
	}
	var participants []participantJSON
	if err := json.Unmarshal([]byte(unnamed.Participants), &participants); err != nil {
		t.Fatalf("unmarshal unnamed participants: %v", err)
	}
	foundMe := false
	for _, p := range participants {
		if p.Number == "+12268088753" {
			foundMe = p.IsMe
		}
	}
	if !foundMe {
		t.Fatalf("expected own account participant to have is_me=true in %+v", participants)
	}

	fallback, err := store.GetConversation(fallbackGroupID)
	if err != nil || fallback == nil || fallback.Name != "Fallback Club" {
		t.Fatalf("fallback group = %+v, %v; want Fallback Club", fallback, err)
	}
}

func TestHandleHistorySyncAppliesGroupMetadataWithoutGhostRows(t *testing.T) {
	stubGroupTestSeams(t)
	bridge, store := newGroupTestBridge(t, "12268088753")
	var convChanges atomic.Int32
	bridge.callbacks.OnConversationsChange = func() {
		convChanges.Add(1)
	}

	existingGroupID := "whatsapp:120363400000000099@g.us"
	nativeDerivedGroupID := "whatsapp:120363400000000098@g.us"
	emptyGhostGroupID := "whatsapp:120363400000000097@g.us"
	origParticipants := `[{"name":"Alice","number":"+15550001111"}]`
	nativeParticipants := `[{"name":"Alice","number":"+15550001111"},{"name":"Bob","number":"+15550002222"}]`

	for _, c := range []*db.Conversation{
		{
			ConversationID: existingGroupID,
			Name:           "120363400000000099@g.us",
			IsGroup:        true,
			Participants:   origParticipants,
			SourcePlatform: "whatsapp",
		},
		{
			ConversationID: nativeDerivedGroupID,
			Name:           "Alice, Bob",
			IsGroup:        true,
			Participants:   nativeParticipants,
			SourcePlatform: "whatsapp",
		},
	} {
		if err := store.UpsertConversation(c); err != nil {
			t.Fatalf("seed group: %v", err)
		}
	}

	bridge.handleHistorySync(&waevents.HistorySync{
		Data: &waHistorySync.HistorySync{
			Conversations: []*waHistorySync.Conversation{
				{
					ID:   proto.String("120363400000000099@g.us"),
					Name: proto.String("Saturday Coffee @ Joe's"),
				},
				{
					ID:   proto.String("120363400000000098@g.us"),
					Name: proto.String("+1 Coffee Club"),
				},
				{
					// No existing row and no messages: must NOT create a LastMessageTS=0 ghost row.
					ID:   proto.String("120363400000000097@g.us"),
					Name: proto.String("Archived Empty Group"),
				},
			},
		},
	})

	convo, err := store.GetConversation(existingGroupID)
	if err != nil || convo == nil {
		t.Fatalf("GetConversation(): %+v, %v", convo, err)
	}
	if convo.Name != "Saturday Coffee @ Joe's" {
		t.Fatalf("Name = %q, want Saturday Coffee @ Joe's", convo.Name)
	}
	if convo.Participants != origParticipants {
		t.Fatalf("Participants = %q, want preserved %q", convo.Participants, origParticipants)
	}

	nativeConvo, err := store.GetConversation(nativeDerivedGroupID)
	if err != nil || nativeConvo == nil || nativeConvo.Name != "+1 Coffee Club" {
		t.Fatalf("native-derived group = %+v, %v; want +1 Coffee Club", nativeConvo, err)
	}

	if ghost, err := store.GetConversation(emptyGhostGroupID); err == nil && ghost != nil {
		t.Fatalf("expected no ghost row for empty HistorySync conversation, got %+v", ghost)
	}
	if convChanges.Load() == 0 {
		t.Fatal("expected OnConversationsChange callback when HistorySync updates existing group metadata")
	}
}

func TestSubjectWithAtOrPlusAndGroupInfoEvents(t *testing.T) {
	stubGroupTestSeams(t)
	bridge, store := newGroupTestBridge(t, "12268088753")
	groupJID := watypes.NewJID("120363400000000088", watypes.GroupServer)
	conversationID := waConversationID(groupJID)

	// Seed joinedGroupsCache with an old name to verify live GroupInfo invalidates cache.
	oldInfo := &watypes.GroupInfo{
		JID:       groupJID,
		GroupName: watypes.GroupName{Name: "Old Cached Name"},
	}
	bridge.cacheJoinedGroups([]*watypes.GroupInfo{oldInfo})

	// Explicit subject containing '@' must be applied and never overwritten by derived member names.
	bridge.handleGroupInfo(&waevents.GroupInfo{
		JID:  groupJID,
		Name: &watypes.GroupName{Name: "Dinner @ Joe's"},
	})
	convo, _ := store.GetConversation(conversationID)
	if convo == nil || convo.Name != "Dinner @ Joe's" {
		t.Fatalf("after rename with @ = %+v, want Dinner @ Joe's", convo)
	}

	// Cache must have been invalidated so enrichGroupConversation does NOT revert to Old Cached Name.
	getGroupInfo = func(_ *whatsmeow.Client, _ context.Context, jid watypes.JID) (*watypes.GroupInfo, error) {
		return &watypes.GroupInfo{
			JID:       jid,
			GroupName: watypes.GroupName{Name: "Dinner @ Joe's"},
			Participants: []watypes.GroupParticipant{
				{JID: watypes.NewJID("15550001111", watypes.DefaultUserServer), DisplayName: "Alice"},
				{JID: watypes.NewJID("15550002222", watypes.DefaultUserServer), DisplayName: "Bob"},
			},
		}, nil
	}
	bridge.enrichGroupConversation(groupJID)
	convo, _ = store.GetConversation(conversationID)
	if convo == nil || convo.Name != "Dinner @ Joe's" {
		t.Fatalf("after enrich = %+v, want Dinner @ Joe's preserved", convo)
	}

	// Non-name/non-member GroupInfo update must keep "Dinner @ Joe's" and not overwrite with derived names.
	var convChanges atomic.Int32
	bridge.callbacks.OnConversationsChange = func() {
		convChanges.Add(1)
	}
	bridge.handleGroupInfo(&waevents.GroupInfo{
		JID:    groupJID,
		Locked: &watypes.GroupLocked{IsLocked: true},
	})
	if convChanges.Load() != 0 {
		t.Fatalf("expected 0 OnConversationsChange calls for no-op lock update, got %d", convChanges.Load())
	}
	convo, _ = store.GetConversation(conversationID)
	if convo == nil || convo.Name != "Dinner @ Joe's" {
		t.Fatalf("after lock event = %+v, want Dinner @ Joe's preserved", convo)
	}

	// Explicitly clearing the subject (evt.Name != nil, Name == "") falls back to participant-derived title.
	bridge.handleGroupInfo(&waevents.GroupInfo{
		JID:  groupJID,
		Name: &watypes.GroupName{Name: ""},
	})
	convo, _ = store.GetConversation(conversationID)
	if convo == nil || convo.Name != "Alice & Bob" {
		t.Fatalf("after subject cleared = %+v, want Alice & Bob", convo)
	}
}

func TestApplyEventJoinedGroupAndMemberRefresh(t *testing.T) {
	stubGroupTestSeams(t)
	bridge, store := newGroupTestBridge(t, "12268088753")
	groupJID := watypes.NewJID("120363400000000066", watypes.GroupServer)
	conversationID := waConversationID(groupJID)
	bridge.markLeftGroup(conversationID)

	var getInfoCalls atomic.Int32
	getGroupInfo = func(_ *whatsmeow.Client, _ context.Context, jid watypes.JID) (*watypes.GroupInfo, error) {
		getInfoCalls.Add(1)
		return &watypes.GroupInfo{
			JID: jid,
			Participants: []watypes.GroupParticipant{
				{JID: watypes.NewJID("15550001111", watypes.DefaultUserServer), DisplayName: "Alice"},
				{JID: watypes.NewJID("15550002222", watypes.DefaultUserServer), DisplayName: "Bob"},
				{JID: watypes.NewJID("15550003333", watypes.DefaultUserServer), DisplayName: "Charlie"},
			},
		}, nil
	}

	ok := bridge.applyEvent(&waevents.JoinedGroup{
		GroupInfo: watypes.GroupInfo{
			JID:       groupJID,
			GroupName: watypes.GroupName{Name: ""},
			Participants: []watypes.GroupParticipant{
				{JID: watypes.NewJID("15550001111", watypes.DefaultUserServer), DisplayName: "Alice"},
				{JID: watypes.NewJID("15550002222", watypes.DefaultUserServer), DisplayName: "Bob"},
			},
		},
	})
	if !ok {
		t.Fatal("applyEvent(JoinedGroup) returned false")
	}
	if bridge.shouldSuppressLeftGroup(conversationID) {
		t.Fatal("expected JoinedGroup to clear left-group suppression")
	}
	convo, _ := store.GetConversation(conversationID)
	if convo == nil || convo.Name != "Alice & Bob" {
		t.Fatalf("after JoinedGroup = %+v, want Alice & Bob", convo)
	}

	// Subsequent enrichGroupConversation hits cache from JoinedGroup (0 GetGroupInfo calls).
	bridge.enrichGroupConversation(groupJID)
	if getInfoCalls.Load() != 0 {
		t.Fatalf("expected 0 GetGroupInfo calls via JoinedGroup cache, got %d", getInfoCalls.Load())
	}

	// Member Join invalidates cache and refreshes participants asynchronously.
	done := make(chan struct{})
	bridge.callbacks.OnConversationsChange = func() {
		select {
		case <-done:
		default:
			close(done)
		}
	}
	bridge.handleGroupInfo(&waevents.GroupInfo{
		JID:  groupJID,
		Join: []watypes.JID{watypes.NewJID("15550003333", watypes.DefaultUserServer)},
	})
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for member join refresh")
	}
	waitGroupEnrichIdle(bridge, conversationID)
	convo, _ = store.GetConversation(conversationID)
	if convo == nil || convo.Name != "Alice, Bob, Charlie" {
		t.Fatalf("after member join = %+v, want Alice, Bob, Charlie", convo)
	}
}

func TestUpsertGroupConversationPromotesSubjectMixedNamesAndNumberOnlyGroups(t *testing.T) {
	stubGroupTestSeams(t)
	bridge, store := newGroupTestBridge(t, "12268088753")

	lidUser := watypes.NewJID("98765432109876", watypes.HiddenUserServer)
	pnUser := watypes.NewJID("15550001111", watypes.DefaultUserServer)
	bridge.client.Store.LIDs = &groupTestLIDs{
		lidToPN: map[string]watypes.JID{lidUser.String(): pnUser},
	}
	bridge.client.Store.Contacts = &groupTestContacts{
		byJID: map[string]watypes.ContactInfo{
			lidUser.String(): {Found: true, PushName: "Alice"},
		},
	}

	groupJID := watypes.NewJID("120363400000000077", watypes.GroupServer)
	if err := bridge.upsertGroupConversation(groupJID, "", []watypes.GroupParticipant{
		{JID: lidUser, PhoneNumber: pnUser, LID: lidUser},
		{JID: watypes.NewJID("15550002222", watypes.DefaultUserServer)},
		{JID: watypes.NewJID("15550003333", watypes.DefaultUserServer)},
		{JID: watypes.NewJID("12268088753", watypes.DefaultUserServer)},
	}); err != nil {
		t.Fatalf("mixed unnamed upsert: %v", err)
	}
	convo, _ := store.GetConversation(waConversationID(groupJID))
	if convo == nil || convo.Name != "Alice, +15550002222, +15550003333" {
		t.Fatalf("mixed unnamed group = %+v, want Alice, +15550002222, +15550003333", convo)
	}

	// A 1-other-member number-only unnamed group must not continuously trigger GetGroupInfo.
	numOnlyGroup := watypes.NewJID("120363400000000078", watypes.GroupServer)
	if err := bridge.upsertGroupConversation(numOnlyGroup, "", []watypes.GroupParticipant{
		{JID: watypes.NewJID("15550002222", watypes.DefaultUserServer)},
		{JID: watypes.NewJID("12268088753", watypes.DefaultUserServer)},
	}); err != nil {
		t.Fatalf("number-only unnamed upsert: %v", err)
	}
	numOnlyConvo, _ := store.GetConversation(waConversationID(numOnlyGroup))
	if numOnlyConvo == nil || numOnlyConvo.Name != "+15550002222" {
		t.Fatalf("number-only group = %+v, want +15550002222", numOnlyConvo)
	}
	if needsGroupEnrichment(numOnlyGroup, numOnlyConvo) {
		t.Fatal("number-only group with participants should not trigger repeated GetGroupInfo enrichment")
	}

	// Explicit subject promotes cleanly over derived names and sticks across empty-subject calls.
	if err := bridge.upsertGroupConversation(groupJID, "Weekend Trip", nil); err != nil {
		t.Fatalf("explicit subject upsert: %v", err)
	}
	if err := bridge.upsertGroupConversation(groupJID, "", []watypes.GroupParticipant{
		{JID: watypes.NewJID("17809039186", watypes.DefaultUserServer), DisplayName: "Robyn Gaudet"},
		{JID: watypes.NewJID("12507977590", watypes.DefaultUserServer), DisplayName: "Jody Campeau"},
	}); err != nil {
		t.Fatalf("post-subject upsert: %v", err)
	}
	convo, _ = store.GetConversation(waConversationID(groupJID))
	if convo == nil || convo.Name != "Weekend Trip" {
		t.Fatalf("after explicit subject = %+v, want Weekend Trip", convo)
	}
}

func TestBroadcastChatsNeverTriggerGroupEnrichment(t *testing.T) {
	stubGroupTestSeams(t)
	bridge, _ := newGroupTestBridge(t, "12268088753")

	var groupInfoCalls atomic.Int32
	getGroupInfo = func(_ *whatsmeow.Client, _ context.Context, _ watypes.JID) (*watypes.GroupInfo, error) {
		groupInfoCalls.Add(1)
		return &watypes.GroupInfo{}, nil
	}

	statusChat := watypes.NewJID("status", watypes.BroadcastServer)
	sender := watypes.NewJID("15550001111", watypes.DefaultUserServer)
	_, err := bridge.upsertConversationForMessage(&waevents.Message{
		Info: watypes.MessageInfo{
			MessageSource: watypes.MessageSource{Chat: statusChat, Sender: sender, IsGroup: true},
			ID:            "status-1",
			Timestamp:     time.UnixMilli(1700000000000),
		},
		Message: &waE2E.Message{Conversation: proto.String("hi")},
	})
	if err != nil {
		t.Fatalf("upsertConversationForMessage(status@broadcast): %v", err)
	}
	bridge.enrichGroupConversation(statusChat)

	if got := groupInfoCalls.Load(); got != 0 {
		t.Fatalf("getGroupInfo calls for broadcast = %d, want 0", got)
	}
}

func waitGroupEnrichIdle(bridge *Bridge, conversationID string) {
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		bridge.groupEnrichMu.Lock()
		inFlight := bridge.groupEnrichInFlight[conversationID]
		bridge.groupEnrichMu.Unlock()
		if !inFlight {
			return
		}
		time.Sleep(time.Millisecond)
	}
}

func TestConcurrentMessageAndGroupMetadataUpdatesPreserveBoth(t *testing.T) {
	stubGroupTestSeams(t)
	bridge, store := newGroupTestBridge(t, "12268088753")
	groupJID := watypes.NewJID("120363400000000055", watypes.GroupServer)
	conversationID := waConversationID(groupJID)
	getGroupInfo = func(_ *whatsmeow.Client, _ context.Context, jid watypes.JID) (*watypes.GroupInfo, error) {
		return &watypes.GroupInfo{
			JID:       jid,
			GroupName: watypes.GroupName{Name: "Concurrent Crew"},
			Participants: []watypes.GroupParticipant{
				{JID: watypes.NewJID("15550001111", watypes.DefaultUserServer), DisplayName: "Alice"},
			},
		}, nil
	}

	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: conversationID,
		Name:           "120363400000000055@g.us",
		IsGroup:        true,
		Participants:   "[]",
		LastMessageTS:  1000,
		UnreadCount:    1,
		SourcePlatform: "whatsapp",
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	var wg sync.WaitGroup
	for i := range 20 {
		ts := int64(2000 + i)
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, _ = bridge.upsertConversationForMessage(&waevents.Message{
				Info: watypes.MessageInfo{
					MessageSource: watypes.MessageSource{
						Chat:    groupJID,
						Sender:  watypes.NewJID("15550001111", watypes.DefaultUserServer),
						IsGroup: true,
					},
					ID:        watypes.MessageID("m-" + string(rune('a'+i))),
					Timestamp: time.UnixMilli(ts),
				},
				Message: &waE2E.Message{Conversation: proto.String("hello")},
			})
		}()
		go func() {
			defer wg.Done()
			_, _ = bridge.upsertGroupConversationState(groupJID, "Concurrent Crew", true, []watypes.GroupParticipant{
				{JID: watypes.NewJID("15550001111", watypes.DefaultUserServer), DisplayName: "Alice"},
			}, true)
		}()
	}
	wg.Wait()
	waitGroupEnrichIdle(bridge, conversationID)

	convo, err := store.GetConversation(conversationID)
	if err != nil || convo == nil {
		t.Fatalf("GetConversation(): %+v, %v", convo, err)
	}
	if convo.Name != "Concurrent Crew" {
		t.Fatalf("Name = %q, want Concurrent Crew", convo.Name)
	}
	if convo.LastMessageTS != 2019 {
		t.Fatalf("LastMessageTS = %d, want 2019", convo.LastMessageTS)
	}
	if convo.UnreadCount != 1 {
		t.Fatalf("UnreadCount = %d, want preserved 1", convo.UnreadCount)
	}
}

func TestUnpairClearsGroupCacheAndEnrichCooldownState(t *testing.T) {
	stubGroupTestSeams(t)
	bridge := newPairedBridgeForUnpairTest(t)
	groupJID := watypes.NewJID("120363400000000044", watypes.GroupServer)
	conversationID := waConversationID(groupJID)

	bridge.cacheJoinedGroups([]*watypes.GroupInfo{{
		JID:       groupJID,
		GroupName: watypes.GroupName{Name: "Stale Account Group"},
	}})
	bridge.groupEnrichMu.Lock()
	bridge.groupEnrichCooldownUntil[conversationID] = time.Now().Add(time.Hour)
	bridge.groupEnrichBlockedUntil = time.Now().Add(time.Hour)
	bridge.groupEnrichMu.Unlock()
	bridge.markLeftGroup(conversationID)

	origLogout := logoutClient
	origDeleteStore := deleteClientStore
	t.Cleanup(func() {
		logoutClient = origLogout
		deleteClientStore = origDeleteStore
	})
	logoutClient = func(_ context.Context, cli *whatsmeow.Client) error {
		cli.Store.ID = nil
		return nil
	}
	deleteClientStore = func(_ context.Context, _ *whatsmeow.Client) error { return nil }

	if err := bridge.Unpair(); err != nil {
		t.Fatalf("Unpair(): %v", err)
	}

	if cached := bridge.cachedJoinedGroup(conversationID); cached != nil {
		t.Fatalf("expected joinedGroupsCache cleared on Unpair, got %+v", cached)
	}
	if bridge.isGroupEnrichGloballyBlocked() {
		t.Fatal("expected groupEnrichBlockedUntil cleared on Unpair")
	}
	if bridge.shouldSuppressLeftGroup(conversationID) {
		t.Fatal("expected recentlyLeftGroups cleared on Unpair")
	}
}
