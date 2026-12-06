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
	waCommon "go.mau.fi/whatsmeow/proto/waCommon"
	waE2E "go.mau.fi/whatsmeow/proto/waE2E"
	waHistorySync "go.mau.fi/whatsmeow/proto/waHistorySync"
	waWeb "go.mau.fi/whatsmeow/proto/waWeb"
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
	mu      sync.RWMutex
	lidToPN map[string]watypes.JID
	pnToLID map[string]watypes.JID
}

func (l *groupTestLIDs) GetPNForLID(_ context.Context, lid watypes.JID) (watypes.JID, error) {
	if l == nil {
		return watypes.EmptyJID, nil
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.lidToPN[lid.ToNonAD().String()], nil
}

func (l *groupTestLIDs) GetLIDForPN(_ context.Context, pn watypes.JID) (watypes.JID, error) {
	if l == nil {
		return watypes.EmptyJID, nil
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.pnToLID[pn.ToNonAD().String()], nil
}

func (l *groupTestLIDs) PutManyLIDMappings(_ context.Context, mappings []wastore.LIDMapping) error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.lidToPN == nil {
		l.lidToPN = make(map[string]watypes.JID)
	}
	if l.pnToLID == nil {
		l.pnToLID = make(map[string]watypes.JID)
	}
	for _, m := range mappings {
		if m.LID.IsEmpty() || m.PN.IsEmpty() {
			continue
		}
		l.lidToPN[m.LID.ToNonAD().String()] = m.PN
		l.pnToLID[m.PN.ToNonAD().String()] = m.LID
	}
	return nil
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
		groupSyncTasks:           make(map[chan struct{}]struct{}),
		groupEnrichInFlight:      make(map[string]uint64),
		groupEnrichCooldownUntil: make(map[string]time.Time),
		joinedGroupsCache:        make(map[string]joinedGroupCacheEntry),
		emptyParticipantsSynced:  make(map[string]bool),
		client: &whatsmeow.Client{
			Store: &wastore.Device{
				ID:       &ownJID,
				PushName: "Self User",
				LIDs:     &groupTestLIDs{},
			},
		},
	}
	t.Cleanup(func() {
		bridge.mu.Lock()
		bridge.closed = true
		bridge.stopGroupSyncLocked()
		pending := bridge.snapshotGroupSyncTasks()
		bridge.mu.Unlock()
		waitGroupSyncTasks(pending)
	})
	return bridge, store
}

func stubGroupTestSeams(t *testing.T) {
	t.Helper()
	origIsConnected := clientIsConnected
	origGetGroupInfo := getGroupInfo
	origGetJoinedGroups := getJoinedGroups
	origWaitSpacing := waitGroupEnrichSpacing
	origCooldown := groupEnrichCooldown
	origPermanentCooldown := permanentGroupEnrichCooldown
	origSpacing := groupEnrichMinSpacing
	origMaxQueue := maxGroupEnrichQueueWait
	origReconcileCooldown := joinedGroupsReconcileCooldown
	t.Cleanup(func() {
		clientIsConnected = origIsConnected
		getGroupInfo = origGetGroupInfo
		getJoinedGroups = origGetJoinedGroups
		waitGroupEnrichSpacing = origWaitSpacing
		groupEnrichCooldown = origCooldown
		permanentGroupEnrichCooldown = origPermanentCooldown
		groupEnrichMinSpacing = origSpacing
		maxGroupEnrichQueueWait = origMaxQueue
		joinedGroupsReconcileCooldown = origReconcileCooldown
	})
	clientIsConnected = func(_ *whatsmeow.Client) bool { return true }
	groupEnrichMinSpacing = 0
}

func TestEnrichGroupConversationDeduplicatesAppliesCooldownAndGlobal429Backoff(t *testing.T) {
	stubGroupTestSeams(t)
	bridge, _ := newGroupTestBridge(t, "14155550100")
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
	tok := groupSyncToken{ctx: context.Background(), cli: bridge.client, gen: bridge.clientGeneration}
	if bridge.tryAcquireGroupEnrich(tok, waConversationID(groupJID), groupJID, true, false) {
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
	bridge, store := newGroupTestBridge(t, "14155550100")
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
	bridge, _ := newGroupTestBridge(t, "14155550100")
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
	bridge, store := newGroupTestBridge(t, "14155550100")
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
			Participants:   `[{"name":"Dana","number":"+14155550105"},{"name":"Claire","number":"+14155550106"},{"name":"Self User","number":"+14155550100"}]`,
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
					{JID: watypes.NewJID("14155550101", watypes.DefaultUserServer), DisplayName: "Alice"},
				},
			},
			{
				JID: watypes.NewJID("120363421977423583", watypes.GroupServer),
				// Realistic WhatsApp groups leave DisplayName empty and preserve prior resolved names.
				Participants: []watypes.GroupParticipant{
					{JID: watypes.NewJID("14155550105", watypes.DefaultUserServer)},
					{JID: watypes.NewJID("14155550106", watypes.DefaultUserServer)},
					{JID: watypes.NewJID("14155550100", watypes.DefaultUserServer)},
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
				{JID: watypes.NewJID("14155550102", watypes.DefaultUserServer), DisplayName: "Bob"},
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
	if err != nil || unnamed == nil || unnamed.Name != "Claire & Dana" {
		t.Fatalf("unnamed group = %+v, %v; want Claire & Dana", unnamed, err)
	}
	var participants []participantJSON
	if err := json.Unmarshal([]byte(unnamed.Participants), &participants); err != nil {
		t.Fatalf("unmarshal unnamed participants: %v", err)
	}
	foundMe := false
	for _, p := range participants {
		if p.Number == "+14155550100" {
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
	bridge, store := newGroupTestBridge(t, "14155550100")
	var convChanges atomic.Int32
	bridge.callbacks.OnConversationsChange = func() {
		convChanges.Add(1)
	}

	existingGroupID := "whatsapp:120363400000000099@g.us"
	nativeDerivedGroupID := "whatsapp:120363400000000098@g.us"
	emptyGhostGroupID := "whatsapp:120363400000000097@g.us"
	origParticipants := `[{"name":"Alice","number":"+14155550101"}]`
	nativeParticipants := `[{"name":"Alice","number":"+14155550101"},{"name":"Bob","number":"+14155550102"}]`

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
	bridge, store := newGroupTestBridge(t, "14155550100")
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
				{JID: watypes.NewJID("14155550101", watypes.DefaultUserServer), DisplayName: "Alice"},
				{JID: watypes.NewJID("14155550102", watypes.DefaultUserServer), DisplayName: "Bob"},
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
	bridge, store := newGroupTestBridge(t, "14155550100")
	groupJID := watypes.NewJID("120363400000000066", watypes.GroupServer)
	conversationID := waConversationID(groupJID)
	bridge.markLeftGroup(conversationID)

	var getInfoCalls atomic.Int32
	getGroupInfo = func(_ *whatsmeow.Client, _ context.Context, jid watypes.JID) (*watypes.GroupInfo, error) {
		getInfoCalls.Add(1)
		return &watypes.GroupInfo{
			JID: jid,
			Participants: []watypes.GroupParticipant{
				{JID: watypes.NewJID("14155550101", watypes.DefaultUserServer), DisplayName: "Alice"},
				{JID: watypes.NewJID("14155550102", watypes.DefaultUserServer), DisplayName: "Bob"},
				{JID: watypes.NewJID("14155550103", watypes.DefaultUserServer), DisplayName: "Charlie"},
			},
		}, nil
	}

	ok := bridge.applyEvent(&waevents.JoinedGroup{
		GroupInfo: watypes.GroupInfo{
			JID:       groupJID,
			GroupName: watypes.GroupName{Name: ""},
			Participants: []watypes.GroupParticipant{
				{JID: watypes.NewJID("14155550101", watypes.DefaultUserServer), DisplayName: "Alice"},
				{JID: watypes.NewJID("14155550102", watypes.DefaultUserServer), DisplayName: "Bob"},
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
		Join: []watypes.JID{watypes.NewJID("14155550103", watypes.DefaultUserServer)},
	})
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for member join refresh")
	}
	bridge.waitGroupSync()
	convo, _ = store.GetConversation(conversationID)
	if convo == nil || convo.Name != "Alice, Bob, Charlie" {
		t.Fatalf("after member join = %+v, want Alice, Bob, Charlie", convo)
	}
}

func TestUpsertGroupConversationPromotesSubjectMixedNamesAndNumberOnlyGroups(t *testing.T) {
	stubGroupTestSeams(t)
	bridge, store := newGroupTestBridge(t, "14155550100")

	lidUser := watypes.NewJID("98765432109876", watypes.HiddenUserServer)
	pnUser := watypes.NewJID("14155550101", watypes.DefaultUserServer)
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
		{JID: watypes.NewJID("14155550102", watypes.DefaultUserServer)},
		{JID: watypes.NewJID("14155550103", watypes.DefaultUserServer)},
		{JID: watypes.NewJID("14155550100", watypes.DefaultUserServer)},
	}); err != nil {
		t.Fatalf("mixed unnamed upsert: %v", err)
	}
	convo, _ := store.GetConversation(waConversationID(groupJID))
	if convo == nil || convo.Name != "Alice, +14155550102, +14155550103" {
		t.Fatalf("mixed unnamed group = %+v, want Alice, +14155550102, +14155550103", convo)
	}

	// A 1-other-member number-only unnamed group must not continuously trigger GetGroupInfo.
	numOnlyGroup := watypes.NewJID("120363400000000078", watypes.GroupServer)
	if err := bridge.upsertGroupConversation(numOnlyGroup, "", []watypes.GroupParticipant{
		{JID: watypes.NewJID("14155550102", watypes.DefaultUserServer)},
		{JID: watypes.NewJID("14155550100", watypes.DefaultUserServer)},
	}); err != nil {
		t.Fatalf("number-only unnamed upsert: %v", err)
	}
	numOnlyConvo, _ := store.GetConversation(waConversationID(numOnlyGroup))
	if numOnlyConvo == nil || numOnlyConvo.Name != "+14155550102" {
		t.Fatalf("number-only group = %+v, want +14155550102", numOnlyConvo)
	}
	if bridge.needsGroupEnrichment(numOnlyGroup, numOnlyConvo) {
		t.Fatal("number-only group with participants should not trigger repeated GetGroupInfo enrichment")
	}

	// Explicit subject promotes cleanly over derived names and sticks across empty-subject calls.
	if err := bridge.upsertGroupConversation(groupJID, "Weekend Trip", nil); err != nil {
		t.Fatalf("explicit subject upsert: %v", err)
	}
	if err := bridge.upsertGroupConversation(groupJID, "", []watypes.GroupParticipant{
		{JID: watypes.NewJID("14155550105", watypes.DefaultUserServer), DisplayName: "Dana"},
		{JID: watypes.NewJID("14155550106", watypes.DefaultUserServer), DisplayName: "Claire"},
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
	bridge, _ := newGroupTestBridge(t, "14155550100")

	var groupInfoCalls atomic.Int32
	getGroupInfo = func(_ *whatsmeow.Client, _ context.Context, _ watypes.JID) (*watypes.GroupInfo, error) {
		groupInfoCalls.Add(1)
		return &watypes.GroupInfo{}, nil
	}

	statusChat := watypes.NewJID("status", watypes.BroadcastServer)
	sender := watypes.NewJID("14155550101", watypes.DefaultUserServer)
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

func TestConcurrentMessageAndGroupMetadataUpdatesPreserveBoth(t *testing.T) {
	stubGroupTestSeams(t)
	bridge, store := newGroupTestBridge(t, "14155550100")
	groupJID := watypes.NewJID("120363400000000055", watypes.GroupServer)
	conversationID := waConversationID(groupJID)
	getGroupInfo = func(_ *whatsmeow.Client, _ context.Context, jid watypes.JID) (*watypes.GroupInfo, error) {
		return &watypes.GroupInfo{
			JID:       jid,
			GroupName: watypes.GroupName{Name: "Concurrent Crew"},
			Participants: []watypes.GroupParticipant{
				{JID: watypes.NewJID("14155550101", watypes.DefaultUserServer), DisplayName: "Alice"},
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
						Sender:  watypes.NewJID("14155550101", watypes.DefaultUserServer),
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
				{JID: watypes.NewJID("14155550101", watypes.DefaultUserServer), DisplayName: "Alice"},
			}, true)
		}()
	}
	wg.Wait()
	bridge.waitGroupSync()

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
	bridge.groupEnrichMu.Lock()
	remainingCooldowns := len(bridge.groupEnrichCooldownUntil)
	bridge.groupEnrichMu.Unlock()
	if remainingCooldowns != 0 {
		t.Fatalf("expected groupEnrichCooldownUntil cleared on Unpair, got %d entries", remainingCooldowns)
	}
}

func TestHistorySyncWithMessagesCoalescesThroughGetJoinedGroupsAndFallsBackToDisplayName(t *testing.T) {
	stubGroupTestSeams(t)
	bridge, store := newGroupTestBridge(t, "14155550100")

	groupJID := watypes.NewJID("120363400000000031", watypes.GroupServer)
	conversationID := waConversationID(groupJID)

	var joinedCalls, groupInfoCalls atomic.Int32
	reconcileDone := make(chan struct{})
	getJoinedGroups = func(_ *whatsmeow.Client, _ context.Context) ([]*watypes.GroupInfo, error) {
		joinedCalls.Add(1)
		defer func() {
			select {
			case <-reconcileDone:
			default:
				close(reconcileDone)
			}
		}()
		return []*watypes.GroupInfo{
			{
				JID:       groupJID,
				GroupName: watypes.GroupName{Name: "Book Club"},
				Participants: []watypes.GroupParticipant{
					{JID: watypes.NewJID("14155550101", watypes.DefaultUserServer), DisplayName: "Alice"},
				},
			},
		}, nil
	}
	getGroupInfo = func(_ *whatsmeow.Client, _ context.Context, _ watypes.JID) (*watypes.GroupInfo, error) {
		groupInfoCalls.Add(1)
		return &watypes.GroupInfo{}, nil
	}

	bridge.handleHistorySync(&waevents.HistorySync{
		Data: &waHistorySync.HistorySync{
			Conversations: []*waHistorySync.Conversation{
				{
					ID:          proto.String(groupJID.String()),
					Name:        proto.String(groupJID.String()), // raw JID should fall back to DisplayName
					DisplayName: proto.String("Display Fallback"),
					Messages: []*waHistorySync.HistorySyncMsg{
						{
							Message: &waWeb.WebMessageInfo{
								Key: &waCommon.MessageKey{
									RemoteJID:   proto.String(groupJID.String()),
									Participant: proto.String("14155550101@s.whatsapp.net"),
									ID:          proto.String("hs-msg-1"),
									FromMe:      proto.Bool(false),
								},
								MessageTimestamp: proto.Uint64(1700000001),
								Message:          &waE2E.Message{Conversation: proto.String("hello history")},
							},
						},
					},
				},
			},
		},
	})

	select {
	case <-reconcileDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for coalesced GetJoinedGroups reconciliation")
	}
	bridge.waitGroupSync()

	if got := groupInfoCalls.Load(); got != 0 {
		t.Fatalf("getGroupInfo calls during HistorySync = %d, want 0 (coalesced via GetJoinedGroups)", got)
	}
	if got := joinedCalls.Load(); got != 1 {
		t.Fatalf("getJoinedGroups calls = %d, want 1", got)
	}
	convo, err := store.GetConversation(conversationID)
	if err != nil || convo == nil || convo.Name != "Book Club" {
		t.Fatalf("conversation = %+v, %v; want Book Club", convo, err)
	}

	// Verify DisplayName fallback works when rawName is the raw group JID and GetJoinedGroups isn't populated.
	fallbackJID := watypes.NewJID("120363400000000032", watypes.GroupServer)
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: waConversationID(fallbackJID),
		Name:           fallbackJID.String(),
		IsGroup:        true,
		Participants:   "[]",
		SourcePlatform: "whatsapp",
	}); err != nil {
		t.Fatalf("seed fallbackJID: %v", err)
	}
	if !bridge.applyHistorySyncConversationMetadata(fallbackJID.String(), fallbackJID.String(), "Display Only Name", true) {
		t.Fatal("expected DisplayName fallback to apply when Name is raw group JID")
	}
	fb, _ := store.GetConversation(waConversationID(fallbackJID))
	if fb == nil || fb.Name != "Display Only Name" {
		t.Fatalf("fallback conversation = %+v, want Display Only Name", fb)
	}
}

func installGroupSpacingBarrier(t *testing.T, bridge *Bridge) (entered <-chan struct{}, release chan<- struct{}) {
	t.Helper()
	maxGroupEnrichQueueWait = 2 * time.Minute
	bridge.groupEnrichMu.Lock()
	bridge.groupEnrichNextAt = time.Now().Add(time.Minute)
	bridge.groupEnrichLastDispatchAt = time.Time{}
	bridge.groupEnrichMu.Unlock()

	enteredCh := make(chan struct{})
	releaseCh := make(chan struct{})
	waitGroupEnrichSpacing = func(waitCtx context.Context, gotWait time.Duration, blockedCh <-chan struct{}) bool {
		if gotWait <= 0 {
			t.Errorf("expected positive spacing wait, got %v", gotWait)
		}
		close(enteredCh)
		select {
		case <-releaseCh:
			return true
		case <-waitCtx.Done():
			return false
		case <-blockedCh:
			return false
		}
	}
	return enteredCh, releaseCh
}

func TestEnrichGroupConversationRechecksCacheLeftAndGenerationAfterWait(t *testing.T) {
	stubGroupTestSeams(t)
	groupEnrichMinSpacing = 50 * time.Millisecond
	bridge, store := newGroupTestBridge(t, "14155550100")

	cachedGroup := watypes.NewJID("120363400000000021", watypes.GroupServer)
	leftGroup := watypes.NewJID("120363400000000022", watypes.GroupServer)
	staleGenGroup := watypes.NewJID("120363400000000023", watypes.GroupServer)

	var rpcCalls atomic.Int32
	getGroupInfo = func(_ *whatsmeow.Client, _ context.Context, _ watypes.JID) (*watypes.GroupInfo, error) {
		rpcCalls.Add(1)
		return &watypes.GroupInfo{}, nil
	}

	// Case 1: Cache populated while waiting in spacing queue skips GetGroupInfo.
	entered, release := installGroupSpacingBarrier(t, bridge)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		bridge.enrichGroupConversation(cachedGroup)
	}()
	<-entered
	bridge.cacheJoinedGroups([]*watypes.GroupInfo{{
		JID:       cachedGroup,
		GroupName: watypes.GroupName{Name: "Cached While Waiting"},
	}})
	close(release)
	wg.Wait()

	if rpcCalls.Load() != 0 {
		t.Fatalf("expected 0 getGroupInfo calls when cache populated during wait, got %d", rpcCalls.Load())
	}
	c1, _ := store.GetConversation(waConversationID(cachedGroup))
	if c1 == nil || c1.Name != "Cached While Waiting" {
		t.Fatalf("cachedGroup = %+v, want Cached While Waiting", c1)
	}

	// Case 2: Group marked left while waiting in spacing queue must not be resurrected.
	entered, release = installGroupSpacingBarrier(t, bridge)
	wg.Add(1)
	go func() {
		defer wg.Done()
		bridge.enrichGroupConversation(leftGroup)
	}()
	<-entered
	bridge.markLeftGroup(waConversationID(leftGroup))
	_ = bridge.deleteConversationLocked(waConversationID(leftGroup))
	close(release)
	wg.Wait()

	if rpcCalls.Load() != 0 {
		t.Fatalf("expected 0 getGroupInfo calls when marked left during wait, got %d", rpcCalls.Load())
	}
	if got, err := store.GetConversation(waConversationID(leftGroup)); err == nil && got != nil {
		t.Fatalf("expected left group not to be resurrected, got %+v", got)
	}

	// Case 3: Client generation bump during wait aborts enrichment without touching new generation.
	entered, release = installGroupSpacingBarrier(t, bridge)
	wg.Add(1)
	go func() {
		defer wg.Done()
		bridge.enrichGroupConversation(staleGenGroup)
	}()
	<-entered
	bridge.mu.Lock()
	bridge.clientGeneration++
	bridge.mu.Unlock()
	close(release)
	wg.Wait()

	if rpcCalls.Load() != 0 {
		t.Fatalf("expected 0 getGroupInfo calls after generation change during wait, got %d", rpcCalls.Load())
	}
}

func TestEmptyParticipantsGroupSyncedOnceAndGroupInfoThirdPartyJoinNoGhostRow(t *testing.T) {
	stubGroupTestSeams(t)
	groupEnrichCooldown = 1 * time.Millisecond
	bridge, store := newGroupTestBridge(t, "14155550100")

	// Community parent group with explicit subject and empty participants.
	communityJID := watypes.NewJID("120363400000000011", watypes.GroupServer)
	var getInfoCalls atomic.Int32
	getGroupInfo = func(_ *whatsmeow.Client, _ context.Context, jid watypes.JID) (*watypes.GroupInfo, error) {
		getInfoCalls.Add(1)
		return &watypes.GroupInfo{
			JID:          jid,
			GroupName:    watypes.GroupName{Name: "Neighborhood Community"},
			Participants: nil,
		}, nil
	}

	bridge.enrichGroupConversation(communityJID)
	convo, _ := store.GetConversation(waConversationID(communityJID))
	if convo == nil || convo.Name != "Neighborhood Community" {
		t.Fatalf("community = %+v, want Neighborhood Community", convo)
	}
	if bridge.needsGroupEnrichment(communityJID, convo) {
		t.Fatal("expected named group whose sync returned empty participants not to require repeated enrichment")
	}

	// Subsequent message after cache expiry must not re-query GetGroupInfo.
	time.Sleep(5 * time.Millisecond)
	_, err := bridge.upsertConversationForMessage(&waevents.Message{
		Info: watypes.MessageInfo{
			MessageSource: watypes.MessageSource{
				Chat:    communityJID,
				Sender:  watypes.NewJID("14155550101", watypes.DefaultUserServer),
				IsGroup: true,
			},
			ID:        "comm-msg-1",
			Timestamp: time.UnixMilli(1700000005000),
		},
		Message: &waE2E.Message{Conversation: proto.String("announcement")},
	})
	if err != nil {
		t.Fatalf("upsertConversationForMessage: %v", err)
	}
	bridge.waitGroupSync()
	if got := getInfoCalls.Load(); got != 1 {
		t.Fatalf("getInfoCalls = %d, want 1 (no repeat queries for empty-participant named group)", got)
	}

	// Third-party Join on an unknown group must not create a LastMessageTS=0 ghost row.
	unknownGroup := watypes.NewJID("120363400000000012", watypes.GroupServer)
	bridge.handleGroupInfo(&waevents.GroupInfo{
		JID:  unknownGroup,
		Join: []watypes.JID{watypes.NewJID("14155550109", watypes.DefaultUserServer)},
	})
	bridge.waitGroupSync()
	if ghost, err := store.GetConversation(waConversationID(unknownGroup)); err == nil && ghost != nil {
		t.Fatalf("expected no ghost row from third-party Join on unknown group, got %+v", ghost)
	}

	// Clearing subject on an existing group with empty Participants triggers enrichment.
	clearedGroup := watypes.NewJID("120363400000000013", watypes.GroupServer)
	_ = store.UpsertConversation(&db.Conversation{
		ConversationID: waConversationID(clearedGroup),
		Name:           "Old Subject",
		IsGroup:        true,
		Participants:   "[]",
		LastMessageTS:  1000,
		SourcePlatform: "whatsapp",
	})
	clearedDone := make(chan struct{})
	getGroupInfo = func(_ *whatsmeow.Client, _ context.Context, jid watypes.JID) (*watypes.GroupInfo, error) {
		defer close(clearedDone)
		return &watypes.GroupInfo{
			JID: jid,
			Participants: []watypes.GroupParticipant{
				{JID: watypes.NewJID("14155550101", watypes.DefaultUserServer), DisplayName: "Alice"},
				{JID: watypes.NewJID("14155550102", watypes.DefaultUserServer), DisplayName: "Bob"},
			},
		}, nil
	}
	bridge.handleGroupInfo(&waevents.GroupInfo{
		JID:  clearedGroup,
		Name: &watypes.GroupName{Name: ""},
	})
	select {
	case <-clearedDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for enrichment after subject clear")
	}
	bridge.waitGroupSync()
	cleared, _ := store.GetConversation(waConversationID(clearedGroup))
	if cleared == nil || cleared.Name != "Alice & Bob" {
		t.Fatalf("clearedGroup = %+v, want Alice & Bob", cleared)
	}
}

func TestGroupParticipantsLIDFallbackAndDeduplication(t *testing.T) {
	stubGroupTestSeams(t)
	bridge, _ := newGroupTestBridge(t, "14155550100")
	lidOnly := watypes.NewJID("77777777777777", watypes.HiddenUserServer)
	pnUser := watypes.NewJID("14155550101", watypes.DefaultUserServer)

	serialized, err := bridge.groupParticipantsJSON([]watypes.GroupParticipant{
		{LID: lidOnly},
		{}, // all empty entry must be skipped
		{JID: pnUser, PhoneNumber: pnUser},
		{JID: pnUser, PhoneNumber: pnUser, DisplayName: "Alice"},
	})
	if err != nil {
		t.Fatalf("groupParticipantsJSON(): %v", err)
	}
	var participants []participantJSON
	if err := json.Unmarshal([]byte(serialized), &participants); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(participants) != 2 {
		t.Fatalf("participants len = %d (%+v), want 2", len(participants), participants)
	}
	if participants[0].Number != lidOnly.String() || participants[0].Name != lidOnly.String() {
		t.Fatalf("LID-only participant = %+v, want %s", participants[0], lidOnly.String())
	}
	if participants[1].Number != "+14155550101" || participants[1].Name != "Alice" {
		t.Fatalf("deduplicated PN participant = %+v, want Alice / +14155550101", participants[1])
	}
}

func TestCloseWaitsForInFlightGroupSync(t *testing.T) {
	stubGroupTestSeams(t)
	store, err := db.New(":memory:")
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	bridge := newPairedBridgeForUnpairTest(t)
	bridge.store = store
	bridge.connected = true

	entered := make(chan struct{})
	cancelled := make(chan struct{})
	getJoinedGroups = func(_ *whatsmeow.Client, ctx context.Context) ([]*watypes.GroupInfo, error) {
		close(entered)
		<-ctx.Done()
		close(cancelled)
		return nil, ctx.Err()
	}

	bridge.spawnReconcileStoredGroupChats()
	<-entered
	if err := bridge.Close(); err != nil {
		t.Fatalf("Close(): %v", err)
	}
	select {
	case <-cancelled:
	default:
		t.Fatal("expected Close() to cancel and wait for in-flight reconcileStoredGroupChats")
	}
}

func TestJoinedGroupDoesNotBypassFullReconcileAndHistoryPreservesLiveSubject(t *testing.T) {
	stubGroupTestSeams(t)
	bridge, store := newGroupTestBridge(t, "14155550100")

	joinedJID := watypes.NewJID("120363400000000005", watypes.GroupServer)
	existingJID := watypes.NewJID("120363400000000006", watypes.GroupServer)
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: waConversationID(existingJID),
		Name:           waConversationID(existingJID)[len("whatsapp:"):],
		IsGroup:        true,
		Participants:   "[]",
		SourcePlatform: "whatsapp",
	}); err != nil {
		t.Fatalf("seed existingJID: %v", err)
	}

	// Receiving a single JoinedGroup event must NOT satisfy joinedGroupsReconcileCooldown
	// or cause reconcileStoredGroupChats to skip GetJoinedGroups and hit GetGroupInfo.
	bridge.applyEvent(&waevents.JoinedGroup{
		GroupInfo: watypes.GroupInfo{
			JID:       joinedJID,
			GroupName: watypes.GroupName{Name: "Single Join"},
		},
	})

	var joinedCalls, infoCalls atomic.Int32
	getJoinedGroups = func(_ *whatsmeow.Client, _ context.Context) ([]*watypes.GroupInfo, error) {
		joinedCalls.Add(1)
		return []*watypes.GroupInfo{
			{
				JID:       joinedJID,
				GroupName: watypes.GroupName{Name: "Single Join"},
			},
			{
				JID:       existingJID,
				GroupName: watypes.GroupName{Name: "Live Subject"},
				Participants: []watypes.GroupParticipant{
					{JID: watypes.NewJID("14155550101", watypes.DefaultUserServer), DisplayName: "Alice"},
				},
			},
		}, nil
	}
	getGroupInfo = func(_ *whatsmeow.Client, _ context.Context, _ watypes.JID) (*watypes.GroupInfo, error) {
		infoCalls.Add(1)
		return &watypes.GroupInfo{}, nil
	}

	bridge.reconcileStoredGroupChats()
	if got := joinedCalls.Load(); got != 1 {
		t.Fatalf("getJoinedGroups calls = %d, want 1", got)
	}
	if got := infoCalls.Load(); got != 0 {
		t.Fatalf("getGroupInfo calls = %d, want 0", got)
	}

	// Stale HistorySync name must not overwrite Live Subject.
	if bridge.applyHistorySyncConversationMetadata(existingJID.String(), "Stale Subject", "", true) {
		t.Fatal("expected HistorySync not to overwrite existing live subject")
	}
	got, _ := store.GetConversation(waConversationID(existingJID))
	if got == nil || got.Name != "Live Subject" {
		t.Fatalf("existingJID = %+v, want Live Subject", got)
	}
}

func TestCancelledGroupInfoDoesNotStampCooldown(t *testing.T) {
	stubGroupTestSeams(t)
	bridge, store := newGroupTestBridge(t, "14155550100")
	groupJID := watypes.NewJID("120363400000000009", watypes.GroupServer)

	var calls atomic.Int32
	getGroupInfo = func(_ *whatsmeow.Client, _ context.Context, jid watypes.JID) (*watypes.GroupInfo, error) {
		if calls.Add(1) == 1 {
			return nil, context.Canceled
		}
		return &watypes.GroupInfo{
			JID:       jid,
			GroupName: watypes.GroupName{Name: "Recovered After Cancel"},
		}, nil
	}

	bridge.enrichGroupConversation(groupJID)
	bridge.enrichGroupConversation(groupJID)

	if got := calls.Load(); got != 2 {
		t.Fatalf("getGroupInfo calls = %d, want 2 (context.Canceled must not stamp cooldown)", got)
	}
	convo, _ := store.GetConversation(waConversationID(groupJID))
	if convo == nil || convo.Name != "Recovered After Cancel" {
		t.Fatalf("convo = %+v, want Recovered After Cancel", convo)
	}
}

func TestForceRefreshBypassesJoinedGroupsCachePopulatedDuringWait(t *testing.T) {
	stubGroupTestSeams(t)
	groupEnrichMinSpacing = 50 * time.Millisecond
	bridge, store := newGroupTestBridge(t, "14155550100")
	groupJID := watypes.NewJID("120363400000000061", watypes.GroupServer)
	conversationID := waConversationID(groupJID)

	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: conversationID,
		Name:           "Old Subject",
		IsGroup:        true,
		Participants:   "[]",
		SourcePlatform: "whatsapp",
	}); err != nil {
		t.Fatalf("UpsertConversation(): %v", err)
	}

	var calls atomic.Int32
	getGroupInfo = func(_ *whatsmeow.Client, _ context.Context, jid watypes.JID) (*watypes.GroupInfo, error) {
		calls.Add(1)
		return &watypes.GroupInfo{
			JID:       jid,
			GroupName: watypes.GroupName{Name: "Fresh Live Subject"},
		}, nil
	}

	entered, release := installGroupSpacingBarrier(t, bridge)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		bridge.enrichGroupConversationWithOptions(groupJID, false, true)
	}()
	<-entered
	// Simulate concurrent GetJoinedGroups completing with stale metadata while waiting.
	bridge.cacheJoinedGroups([]*watypes.GroupInfo{{
		JID:       groupJID,
		GroupName: watypes.GroupName{Name: "Stale Cache Name"},
	}})
	close(release)
	wg.Wait()

	if got := calls.Load(); got != 1 {
		t.Fatalf("getGroupInfo calls = %d, want 1 (forceRefresh must bypass cache)", got)
	}
	convo, _ := store.GetConversation(conversationID)
	if convo == nil || convo.Name != "Fresh Live Subject" {
		t.Fatalf("conversation = %+v, want Fresh Live Subject", convo)
	}
	if cached := bridge.cachedJoinedGroup(conversationID); cached == nil || cached.Name != "Fresh Live Subject" {
		t.Fatalf("cached group = %+v, want Fresh Live Subject", cached)
	}
}

func TestStaleGenerationGroupCacheAndRateLimitIgnored(t *testing.T) {
	stubGroupTestSeams(t)
	bridge, _ := newGroupTestBridge(t, "14155550100")
	groupJID := watypes.NewJID("120363400000000062", watypes.GroupServer)
	conversationID := waConversationID(groupJID)

	bridge.cacheJoinedGroupsForGen([]*watypes.GroupInfo{{
		JID:       groupJID,
		GroupName: watypes.GroupName{Name: "Gen 2 Group"},
	}}, 2, true)
	// Stale generation 1 must not clobber generation 2's cache or snapshot.
	bridge.cacheJoinedGroupsForGen([]*watypes.GroupInfo{{
		JID:       groupJID,
		GroupName: watypes.GroupName{Name: "Stale Gen 1 Group"},
	}}, 1, true)

	if cached := bridge.cachedJoinedGroupForGen(conversationID, 2); cached == nil || cached.Name != "Gen 2 Group" {
		t.Fatalf("gen 2 cached group = %+v, want Gen 2 Group", cached)
	}
	snap, reuse := bridge.reusableJoinedGroupsSnapshot(2)
	if !reuse || snap[conversationID].info == nil || snap[conversationID].info.Name != "Gen 2 Group" {
		t.Fatalf("reusableJoinedGroupsSnapshot(2) = (%+v, %v), want Gen 2 Group", snap, reuse)
	}

	// Raising groupEnrichGen to 3 invalidates stale gen 2 cache/cooldown/rate-limit updates
	// without clearing active gen 3 in-flight tracking.
	bridge.resetGroupEnrichStateLocked(3)
	bridge.groupEnrichMu.Lock()
	bridge.groupEnrichInFlight[conversationID] = 3
	bridge.groupEnrichMu.Unlock()

	bridge.cacheJoinedGroupsForGen([]*watypes.GroupInfo{{
		JID:       groupJID,
		GroupName: watypes.GroupName{Name: "Stale Gen 2 Group"},
	}}, 2, true)
	bridge.recordGroupRateLimitBackoffForGen(2)
	bridge.finishGroupEnrich(groupSyncToken{ctx: context.Background(), cli: bridge.client, gen: 2}, conversationID, true, whatsmeow.ErrIQRateOverLimit)

	if cached := bridge.cachedJoinedGroupForGen(conversationID, 2); cached != nil {
		t.Fatalf("expected gen 2 cache ignored after reset to gen 3, got %+v", cached)
	}
	if bridge.isGroupEnrichGloballyBlocked() {
		t.Fatal("expected stale gen 2 rate limit not to block gen 3")
	}
	bridge.groupEnrichMu.Lock()
	inFlightGen := bridge.groupEnrichInFlight[conversationID]
	cooldownCount := len(bridge.groupEnrichCooldownUntil)
	bridge.groupEnrichMu.Unlock()
	if inFlightGen != 3 || cooldownCount != 0 {
		t.Fatalf("inFlightGen=%d cooldownCount=%d, want 3 and 0", inFlightGen, cooldownCount)
	}
}

func TestUnpairClosedBridgeAndSingleLockResetPreventContainerLeak(t *testing.T) {
	stubGroupTestSeams(t)

	closedBridge := newPairedBridgeForUnpairTest(t)
	if err := closedBridge.Close(); err != nil {
		t.Fatalf("Close(): %v", err)
	}
	if err := closedBridge.Unpair(); err == nil {
		t.Fatal("expected Unpair on closed bridge to return error")
	}
	closedBridge.mu.RLock()
	leakedContainer := closedBridge.container
	leakedClient := closedBridge.client
	closedBridge.mu.RUnlock()
	if leakedContainer != nil || leakedClient != nil {
		t.Fatalf("expected nil container/client after closed Unpair, got container=%v client=%v", leakedContainer, leakedClient)
	}
	if err := closedBridge.ConnectIfPaired(); err == nil {
		t.Fatal("expected ConnectIfPaired on closed bridge to return error")
	}

	store, err := db.New(":memory:")
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer store.Close()

	bridge := newPairedBridgeForUnpairTest(t)
	bridge.mu.Lock()
	bridge.store = store
	bridge.connected = true
	oldClient := bridge.client
	oldGen := bridge.clientGeneration
	bridge.mu.Unlock()

	entered := make(chan struct{})
	cancelled := make(chan struct{})
	getJoinedGroups = func(_ *whatsmeow.Client, ctx context.Context) ([]*watypes.GroupInfo, error) {
		close(entered)
		<-ctx.Done()
		close(cancelled)
		return nil, ctx.Err()
	}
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

	bridge.spawnReconcileStoredGroupChats()
	<-entered
	if err := bridge.Unpair(); err != nil {
		t.Fatalf("Unpair(): %v", err)
	}
	select {
	case <-cancelled:
	default:
		t.Fatal("expected Unpair to cancel and wait for in-flight reconcileStoredGroupChats")
	}
	bridge.mu.RLock()
	newClient := bridge.client
	newContainer := bridge.container
	newGen := bridge.clientGeneration
	bridge.mu.RUnlock()
	if newClient == nil || newClient == oldClient || newContainer == nil || newGen <= oldGen {
		t.Fatalf("expected atomic new client/container and bumped generation, got sameClient=%v hasContainer=%v gen=%d->%d", newClient == oldClient, newContainer != nil, oldGen, newGen)
	}
	bridge.groupEnrichMu.Lock()
	enrichGen := bridge.groupEnrichGen
	bridge.groupEnrichMu.Unlock()
	if enrichGen != newGen {
		t.Fatalf("groupEnrichGen = %d, want %d", enrichGen, newGen)
	}
}

func TestSpawnReconcileWithNilStoreDoesNotStickQueuedFlag(t *testing.T) {
	stubGroupTestSeams(t)
	bridge := &Bridge{
		connected:          true,
		client:             &whatsmeow.Client{},
		recentlyLeftGroups: make(map[string]time.Time),
	}
	groupJID := watypes.NewJID("120363400000000063", watypes.GroupServer)
	bridge.spawnReconcileStoredGroupChats()
	bridge.spawnGroupEnrich(groupJID, true, false)

	bridge.groupEnrichMu.Lock()
	queued := bridge.groupReconcileQueued
	bridge.groupEnrichMu.Unlock()
	if queued {
		t.Fatal("expected groupReconcileQueued to remain false when store is nil")
	}

	// Nil store in live event handlers must also be safe without panicking.
	group := &watypes.GroupInfo{
		JID:       groupJID,
		GroupName: watypes.GroupName{Name: "Nil Store Safe"},
	}
	bridge.handleJoinedGroup(&waevents.JoinedGroup{GroupInfo: *group})
	bridge.handleGroupInfo(&waevents.GroupInfo{
		JID:  groupJID,
		Name: &watypes.GroupName{Name: "Nil Store Safe"},
	})
}

func TestRecoverDeletedSessionResetsGroupEnrichStateAndCooldowns(t *testing.T) {
	stubGroupTestSeams(t)
	bridge := newPairedBridgeForUnpairTest(t)
	groupJID := watypes.NewJID("120363400000000070", watypes.GroupServer)
	conversationID := waConversationID(groupJID)

	bridge.cacheJoinedGroups([]*watypes.GroupInfo{{
		JID:       groupJID,
		GroupName: watypes.GroupName{Name: "Old Account Group"},
	}})
	bridge.groupEnrichMu.Lock()
	bridge.groupEnrichCooldownUntil[conversationID] = time.Now().Add(time.Hour)
	bridge.groupEnrichBlockedUntil = time.Now().Add(time.Hour)
	bridge.emptyParticipantsSynced[conversationID] = true
	oldGen := bridge.clientGeneration
	bridge.groupEnrichMu.Unlock()
	bridge.markLeftGroup(conversationID)

	bridge.mu.Lock()
	bridge.client.Store.Deleted = true
	err := bridge.recoverPersistedSessionLocked()
	newGen := bridge.clientGeneration
	leftCount := len(bridge.recentlyLeftGroups)
	bridge.mu.Unlock()
	if err != nil {
		t.Fatalf("recoverPersistedSessionLocked(): %v", err)
	}
	if newGen <= oldGen {
		t.Fatalf("clientGeneration did not advance: %d -> %d", oldGen, newGen)
	}
	if leftCount != 0 {
		t.Fatalf("expected recentlyLeftGroups cleared, got %d", leftCount)
	}

	// Retired generation updates must not pollute the fresh generation.
	bridge.recordGroupRateLimitBackoffForGen(oldGen)
	bridge.finishGroupEnrich(groupSyncToken{ctx: context.Background(), cli: bridge.client, gen: oldGen}, conversationID, true, whatsmeow.ErrIQRateOverLimit)

	if bridge.isGroupEnrichGloballyBlocked() {
		t.Fatal("expected groupEnrichBlockedUntil cleared and immune to stale generation")
	}
	if bridge.cachedJoinedGroup(conversationID) != nil {
		t.Fatal("expected joinedGroupsCache cleared on deleted-session reset")
	}
	if bridge.hasEmptyParticipantsSynced(conversationID) {
		t.Fatal("expected emptyParticipantsSynced cleared on deleted-session reset")
	}
	bridge.groupEnrichMu.Lock()
	enrichGen := bridge.groupEnrichGen
	cooldowns := len(bridge.groupEnrichCooldownUntil)
	bridge.groupEnrichMu.Unlock()
	if enrichGen != newGen || cooldowns != 0 {
		t.Fatalf("enrichGen=%d (want %d), cooldowns=%d (want 0)", enrichGen, newGen, cooldowns)
	}
}

func TestReconcileStoredGroupChatsRespectsGlobalRateLimitAndStillRepairsLocally(t *testing.T) {
	stubGroupTestSeams(t)
	bridge, store := newGroupTestBridge(t, "14155550100")

	repairableJID := watypes.NewJID("120363400000000071", watypes.GroupServer)
	pendingJID := watypes.NewJID("120363400000000072", watypes.GroupServer)
	for _, seed := range []struct {
		jid          watypes.JID
		participants string
	}{
		{repairableJID, `[{"name":"Alice","number":"+14155550101"}]`},
		{pendingJID, `[]`},
	} {
		if err := store.UpsertConversation(&db.Conversation{
			ConversationID: waConversationID(seed.jid),
			Name:           seed.jid.String(),
			IsGroup:        true,
			Participants:   seed.participants,
			SourcePlatform: "whatsapp",
		}); err != nil {
			t.Fatalf("seed %s: %v", seed.jid, err)
		}
	}

	var joinedCalls, infoCalls atomic.Int32
	getJoinedGroups = func(_ *whatsmeow.Client, _ context.Context) ([]*watypes.GroupInfo, error) {
		joinedCalls.Add(1)
		return nil, whatsmeow.ErrIQRateOverLimit
	}
	getGroupInfo = func(_ *whatsmeow.Client, _ context.Context, _ watypes.JID) (*watypes.GroupInfo, error) {
		infoCalls.Add(1)
		return &watypes.GroupInfo{}, nil
	}

	// First reconcile hits 429 on GetJoinedGroups, arms global backoff, and still repairs local title.
	bridge.reconcileStoredGroupChats()
	// Second reconcile (e.g. from follow-up HistorySync chunk) must skip GetJoinedGroups while globally blocked.
	bridge.reconcileStoredGroupChats()

	if got := joinedCalls.Load(); got != 1 {
		t.Fatalf("getJoinedGroups calls = %d, want 1 (2nd call must honor global 429 backoff)", got)
	}
	if got := infoCalls.Load(); got != 0 {
		t.Fatalf("getGroupInfo calls = %d, want 0", got)
	}
	repaired, _ := store.GetConversation(waConversationID(repairableJID))
	if repaired == nil || repaired.Name != "Alice" {
		t.Fatalf("repairable group = %+v, want local repair to Alice", repaired)
	}
}

func TestResolveGroupParticipantNameUsesMappedLIDPhoneFallback(t *testing.T) {
	stubGroupTestSeams(t)
	bridge, store := newGroupTestBridge(t, "14155550100")
	mappedLID := watypes.NewJID("778899", watypes.HiddenUserServer)
	unmappedLID := watypes.NewJID("991122", watypes.HiddenUserServer)
	mappedPN := watypes.NewJID("14155550104", watypes.DefaultUserServer)
	bridge.client.Store.LIDs = &groupTestLIDs{
		lidToPN: map[string]watypes.JID{
			mappedLID.String(): mappedPN,
		},
	}

	groupJID := watypes.NewJID("120363400000000073", watypes.GroupServer)
	changed, err := bridge.upsertGroupConversationState(groupJID, "", true, []watypes.GroupParticipant{
		{JID: mappedLID},
		{JID: unmappedLID},
	}, true)
	if err != nil || !changed {
		t.Fatalf("upsertGroupConversationState = (%v, %v), want (true, nil)", changed, err)
	}
	convo, _ := store.GetConversation(waConversationID(groupJID))
	if convo == nil {
		t.Fatal("expected group conversation created")
	}
	if convo.Name != "+14155550104 & 991122@lid" {
		t.Fatalf("derived Name = %q, want %q", convo.Name, "+14155550104 & 991122@lid")
	}
}
