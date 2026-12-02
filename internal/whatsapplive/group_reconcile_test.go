package whatsapplive

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/whatsmeow"
	waHistorySync "go.mau.fi/whatsmeow/proto/waHistorySync"
	wastore "go.mau.fi/whatsmeow/store"
	watypes "go.mau.fi/whatsmeow/types"
	waevents "go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"

	"github.com/maxghenis/openmessage/internal/db"
)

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
		store:     store,
		logger:    zerolog.Nop(),
		connected: true,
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
	origSpacing := groupEnrichMinSpacing
	t.Cleanup(func() {
		clientIsConnected = origIsConnected
		getGroupInfo = origGetGroupInfo
		getJoinedGroups = origGetJoinedGroups
		groupEnrichCooldown = origCooldown
		groupEnrichMinSpacing = origSpacing
	})
	clientIsConnected = func(_ *whatsmeow.Client) bool { return true }
	groupEnrichMinSpacing = 0
}

func TestEnrichGroupConversationDeduplicatesAndAppliesCooldown(t *testing.T) {
	stubGroupTestSeams(t)
	bridge, _ := newGroupTestBridge(t, "12268088753")
	groupJID := watypes.NewJID("120363421977423583", watypes.GroupServer)

	entered := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	getGroupInfo = func(_ *whatsmeow.Client, _ context.Context, jid watypes.JID) (*watypes.GroupInfo, error) {
		n := calls.Add(1)
		if n == 1 {
			close(entered)
			<-release
		}
		return nil, errors.New("info query returned status 429: rate-overlimit")
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		bridge.enrichGroupConversation(groupJID)
	}()

	<-entered
	for range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			bridge.enrichGroupConversation(groupJID)
		}()
	}
	// Let concurrent waiters attempt acquisition while the first call is in flight.
	time.Sleep(15 * time.Millisecond)
	close(release)
	wg.Wait()

	// Subsequent call within cooldown after a 429 must also be skipped.
	bridge.enrichGroupConversation(groupJID)

	if got := calls.Load(); got != 1 {
		t.Fatalf("getGroupInfo calls = %d, want 1", got)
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

	for _, c := range []*db.Conversation{
		{
			ConversationID: namedGroupID,
			Name:           "120363400000000001@g.us",
			IsGroup:        true,
			Participants:   "[]",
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
				Participants: []watypes.GroupParticipant{
					{JID: watypes.NewJID("17809039186", watypes.DefaultUserServer), DisplayName: "Robyn Gaudet"},
					{JID: watypes.NewJID("12507977590", watypes.DefaultUserServer), DisplayName: "Jody Campeau"},
					{JID: watypes.NewJID("12268088753", watypes.DefaultUserServer), DisplayName: "Lex Crane"},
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

	// Cached joined groups must also avoid triggering per-group GetGroupInfo IQs.
	bridge.enrichGroupConversation(watypes.NewJID("120363400000000001", watypes.GroupServer))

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

func TestHandleHistorySyncAppliesGroupMetadataAndPreservesParticipants(t *testing.T) {
	stubGroupTestSeams(t)
	bridge, store := newGroupTestBridge(t, "12268088753")

	groupID := "whatsapp:120363400000000099@g.us"
	origParticipants := `[{"name":"Alice","number":"+15550001111"}]`
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: groupID,
		Name:           "120363400000000099@g.us",
		IsGroup:        true,
		Participants:   origParticipants,
		SourcePlatform: "whatsapp",
	}); err != nil {
		t.Fatalf("seed group: %v", err)
	}

	bridge.handleHistorySync(&waevents.HistorySync{
		Data: &waHistorySync.HistorySync{
			Conversations: []*waHistorySync.Conversation{
				{
					ID:   proto.String("120363400000000099@g.us"),
					Name: proto.String("Saturday Coffee"),
				},
			},
		},
	})

	convo, err := store.GetConversation(groupID)
	if err != nil || convo == nil {
		t.Fatalf("GetConversation(): %+v, %v", convo, err)
	}
	if convo.Name != "Saturday Coffee" {
		t.Fatalf("Name = %q, want Saturday Coffee", convo.Name)
	}
	if convo.Participants != origParticipants {
		t.Fatalf("Participants = %q, want preserved %q", convo.Participants, origParticipants)
	}
}

func TestUpsertGroupConversationPromotesSubjectAndUpdatesDerivedMembers(t *testing.T) {
	stubGroupTestSeams(t)
	bridge, store := newGroupTestBridge(t, "12268088753")
	groupJID := watypes.NewJID("120363400000000077", watypes.GroupServer)

	if err := bridge.upsertGroupConversation(groupJID, "", []watypes.GroupParticipant{
		{JID: watypes.NewJID("17809039186", watypes.DefaultUserServer), DisplayName: "Robyn Gaudet"},
		{JID: watypes.NewJID("12507977590", watypes.DefaultUserServer), DisplayName: "Jody Campeau"},
		{JID: watypes.NewJID("12268088753", watypes.DefaultUserServer), DisplayName: "Lex Crane"},
	}); err != nil {
		t.Fatalf("initial unnamed upsert: %v", err)
	}
	convo, _ := store.GetConversation(waConversationID(groupJID))
	if convo == nil || convo.Name != "Jody Campeau & Robyn Gaudet" {
		t.Fatalf("after initial unnamed upsert = %+v, want Jody Campeau & Robyn Gaudet", convo)
	}

	// Adding a third non-self participant updates the participant-derived title.
	if err := bridge.upsertGroupConversation(groupJID, "", []watypes.GroupParticipant{
		{JID: watypes.NewJID("17809039186", watypes.DefaultUserServer), DisplayName: "Robyn Gaudet"},
		{JID: watypes.NewJID("12507977590", watypes.DefaultUserServer), DisplayName: "Jody Campeau"},
		{JID: watypes.NewJID("15550001111", watypes.DefaultUserServer), DisplayName: "Alice"},
		{JID: watypes.NewJID("12268088753", watypes.DefaultUserServer), DisplayName: "Lex Crane"},
	}); err != nil {
		t.Fatalf("member add upsert: %v", err)
	}
	convo, _ = store.GetConversation(waConversationID(groupJID))
	if convo == nil || convo.Name != "Alice, Jody Campeau, Robyn Gaudet" {
		t.Fatalf("after member add = %+v, want Alice, Jody Campeau, Robyn Gaudet", convo)
	}

	// Setting an explicit group subject promotes it over the derived title and
	// prevents later empty-subject calls from reverting it.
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
