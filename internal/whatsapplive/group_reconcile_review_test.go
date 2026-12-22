package whatsapplive

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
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
	"go.mau.fi/whatsmeow/store/sqlstore"
	watypes "go.mau.fi/whatsmeow/types"
	waevents "go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"

	"github.com/maxghenis/openmessage/internal/db"
)

func waitGroupSyncCondition(t *testing.T, desc string, check func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if check() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func waitPendingGroupTasks(b *Bridge) {
	b.mu.RLock()
	pending := b.snapshotGroupSyncTasks()
	b.mu.RUnlock()
	waitGroupSyncTasks(pending)
}

func TestHandleGroupInfoOwnLIDCollisionWithPeerPNDoesNotDeleteGroupOrMessages(t *testing.T) {
	stubGroupTestSeams(t)
	ownPN := watypes.NewJID("14155550100", watypes.DefaultUserServer)
	ownLID := watypes.NewJID("14155550199", watypes.HiddenUserServer)
	peerSameDigitsPN := watypes.NewJID("14155550199", watypes.DefaultUserServer)
	otherPeerPN := watypes.NewJID("14155550101", watypes.DefaultUserServer)
	groupJID := watypes.NewJID("120363421977423701", watypes.GroupServer)

	getGroupInfo = func(_ *whatsmeow.Client, _ context.Context, jid watypes.JID) (*watypes.GroupInfo, error) {
		return &watypes.GroupInfo{
			JID:       jid,
			GroupName: watypes.GroupName{Name: "Safety Group"},
			Participants: []watypes.GroupParticipant{
				{JID: ownPN},
				{JID: otherPeerPN},
			},
		}, nil
	}
	getJoinedGroups = func(_ *whatsmeow.Client, _ context.Context) ([]*watypes.GroupInfo, error) {
		return nil, nil
	}
	bridge, store := newGroupTestBridge(t, "14155550100")

	bridge.client.Store.LID = ownLID
	bridge.client.Store.LIDs = &groupTestLIDs{
		lidToPN: map[string]watypes.JID{ownLID.String(): ownPN},
		pnToLID: map[string]watypes.JID{ownPN.String(): ownLID},
	}

	if sameNormalizedWhatsAppJID(ownLID, peerSameDigitsPN) {
		t.Fatal("sameNormalizedWhatsAppJID must not equate own @lid with unmapped @s.whatsapp.net peer sharing digits")
	}
	if !sameNormalizedWhatsAppJID(watypes.NewJID("14155550199", watypes.HiddenUserServer), watypes.JID{User: "14155550199", Device: 4, Server: watypes.HiddenUserServer}) {
		t.Fatal("sameNormalizedWhatsAppJID must still equate AD variants sharing normalized user+server")
	}

	conversationID := waConversationID(groupJID)
	if err := bridge.upsertGroupConversation(groupJID, "Safety Group", []watypes.GroupParticipant{
		{JID: ownPN},
		{JID: peerSameDigitsPN},
		{JID: otherPeerPN},
	}); err != nil {
		t.Fatalf("upsertGroupConversation(): %v", err)
	}
	if err := store.UpsertMessage(&db.Message{
		MessageID:      "wa-p0-msg-1",
		ConversationID: conversationID,
		SenderName:     "Alice",
		SenderNumber:   "+14155550101",
		Body:           "Keep this history",
		TimestampMS:    time.Now().UnixMilli(),
		SourcePlatform: "whatsapp",
	}); err != nil {
		t.Fatalf("UpsertMessage(): %v", err)
	}
	if err := store.UpsertDraft(&db.Draft{
		DraftID:        "wa-p0-draft-1",
		ConversationID: conversationID,
		Body:           "Keep this draft",
		CreatedAt:      time.Now().UnixMilli(),
	}); err != nil {
		t.Fatalf("UpsertDraft(): %v", err)
	}

	// Removing peerSameDigitsPN must NOT treat the local user as removed.
	bridge.handleGroupInfo(&waevents.GroupInfo{
		JID:   groupJID,
		Leave: []watypes.JID{peerSameDigitsPN},
	})
	waitPendingGroupTasks(bridge)

	if bridge.shouldSuppressLeftGroup(conversationID) {
		t.Fatal("removing PN peer sharing LID digits must not mark group as left")
	}
	convo, err := store.GetConversation(conversationID)
	if err != nil || convo == nil {
		t.Fatalf("group conversation was deleted (%+v, %v); want preserved", convo, err)
	}
	msgs, err := store.GetMessagesByConversation(conversationID, 10)
	if err != nil || len(msgs) != 1 {
		t.Fatalf("messages = (%d, %v), want 1 preserved message", len(msgs), err)
	}
	draft, err := store.GetDraft("wa-p0-draft-1")
	if err != nil || draft == nil {
		t.Fatalf("draft = (%+v, %v), want preserved draft", draft, err)
	}
	var participants []participantJSON
	if err := json.Unmarshal([]byte(convo.Participants), &participants); err != nil {
		t.Fatalf("unmarshal participants: %v", err)
	}
	for _, p := range participants {
		if p.Number == "+14155550199" {
			t.Fatalf("expected removed peer +14155550199 pruned from participants: %+v", participants)
		}
	}
}

func TestLiveGroupBridgeEmitsV2ConversationIngressFrames(t *testing.T) {
	stubGroupTestSeams(t)
	getGroupInfo = func(_ *whatsmeow.Client, _ context.Context, _ watypes.JID) (*watypes.GroupInfo, error) {
		return nil, whatsmeow.ErrNotInGroup
	}
	getJoinedGroups = func(_ *whatsmeow.Client, _ context.Context) ([]*watypes.GroupInfo, error) {
		return nil, nil
	}
	bridge, _ := newGroupTestBridge(t, "14155550100")
	reconcileGroup := watypes.NewJID("120363421977423798", watypes.GroupServer)
	if err := bridge.upsertGroupConversation(reconcileGroup, reconcileGroup.String(), nil); err != nil {
		t.Fatalf("seed reconcileGroup: %v", err)
	}

	var mu sync.Mutex
	var envelopes []whatsappConversationIngressEnvelope
	unsub := bridge.ObserveIngress(func(frame IngressFrame) error {
		var probe struct {
			Kind string `json:"kind"`
		}
		if err := json.Unmarshal(frame.Payload, &probe); err != nil || probe.Kind != "conversation" {
			return nil
		}
		var env whatsappConversationIngressEnvelope
		if err := json.Unmarshal(frame.Payload, &env); err != nil {
			t.Fatalf("unmarshal conversation ingress frame: %v", err)
		}
		mu.Lock()
		envelopes = append(envelopes, env)
		mu.Unlock()
		return nil
	}, true)
	defer unsub()

	groupJID := watypes.NewJID("120363421977423702", watypes.GroupServer)

	// 1. HistorySync emits a group conversation frame with history provenance.
	bridge.handleHistorySync(&waevents.HistorySync{
		Data: &waHistorySync.HistorySync{
			SyncType: waHistorySync.HistorySync_INITIAL_BOOTSTRAP.Enum(),
			Pushnames: []*waHistorySync.Pushname{
				{ID: proto.String("14155550101@s.whatsapp.net"), Pushname: proto.String("Alice")},
			},
			Conversations: []*waHistorySync.Conversation{{
				ID:   proto.String(groupJID.String()),
				Name: proto.String("History Title"),
				Messages: []*waHistorySync.HistorySyncMsg{{
					Message: &waWeb.WebMessageInfo{
						Key: &waCommon.MessageKey{
							RemoteJID:   proto.String(groupJID.String()),
							ID:          proto.String("wa-v2-hist-1"),
							Participant: proto.String("14155550101@s.whatsapp.net"),
						},
						MessageTimestamp: proto.Uint64(1_700_000_300),
						Message:          &waE2E.Message{Conversation: proto.String("Hello")},
					},
				}},
			}},
		},
	})
	// Wait for HistorySync's asynchronous reconcile worker to finish before mutating test seams.
	waitPendingGroupTasks(bridge)

	// 2. Live rename emits explicit provenance and strictly higher RemoteRevision.
	bridge.handleGroupInfo(&waevents.GroupInfo{
		JID:  groupJID,
		Name: &watypes.GroupName{Name: "Live Renamed Group"},
	})

	// 3. Explicit subject clear emits cleared provenance.
	bridge.handleJoinedGroup(&waevents.JoinedGroup{
		GroupInfo: watypes.GroupInfo{
			JID: groupJID,
			Participants: []watypes.GroupParticipant{
				{JID: watypes.NewJID("14155550100", watypes.DefaultUserServer)},
				{JID: watypes.NewJID("14155550101", watypes.DefaultUserServer), DisplayName: "Alice"},
				{JID: watypes.NewJID("14155550102", watypes.DefaultUserServer), DisplayName: "Bob"},
			},
		},
	})
	bridge.handleGroupInfo(&waevents.GroupInfo{
		JID:  groupJID,
		Name: &watypes.GroupName{Name: ""},
	})

	// 4. Reconnect reconciliation (GetJoinedGroups) also emits a v2 conversation frame.
	bridge.resetGroupEnrichStateLocked(bridge.clientGeneration)
	getJoinedGroups = func(_ *whatsmeow.Client, _ context.Context) ([]*watypes.GroupInfo, error) {
		return []*watypes.GroupInfo{{
			JID:       reconcileGroup,
			GroupName: watypes.GroupName{Name: "Reconciled Crew"},
		}}, nil
	}
	bridge.reconcileStoredGroupChats()

	mu.Lock()
	defer mu.Unlock()
	prevRevByChat := make(map[string]string)
	for i, env := range envelopes {
		if prev, ok := prevRevByChat[env.ChatJID]; ok && env.RemoteRevision <= prev {
			t.Fatalf("RemoteRevision for %s did not advance monotonically: [%d]=%q <= %q", env.ChatJID, i, env.RemoteRevision, prev)
		}
		prevRevByChat[env.ChatJID] = env.RemoteRevision
	}
	// A refresh from step 1 can still be running after the reset, and then
	// reports the same group again.
	envelopes = slices.CompactFunc(envelopes, func(a, b whatsappConversationIngressEnvelope) bool {
		a.RemoteRevision, b.RemoteRevision = "", ""
		return reflect.DeepEqual(a, b)
	})
	if len(envelopes) != 5 {
		t.Fatalf("expected 5 v2 conversation frames, got %d (%+v)", len(envelopes), envelopes)
	}
	if envelopes[0].Title != "History Title" || envelopes[0].TitleProvenance != "history" {
		t.Fatalf("frame[0] = %+v, want History Title / history", envelopes[0])
	}
	if envelopes[1].Title != "Live Renamed Group" || envelopes[1].TitleProvenance != "explicit" {
		t.Fatalf("frame[1] = %+v, want Live Renamed Group / explicit", envelopes[1])
	}
	if envelopes[3].TitleProvenance != "cleared" || envelopes[3].Title != "Alice & Bob" {
		t.Fatalf("cleared frame = %+v, want cleared / Alice & Bob", envelopes[3])
	}
	if envelopes[4].ChatJID != reconcileGroup.String() || envelopes[4].Title != "Reconciled Crew" || envelopes[4].TitleProvenance != "explicit" {
		t.Fatalf("reconcile frame = %+v, want %s / Reconciled Crew / explicit", envelopes[4], reconcileGroup.String())
	}
}

func TestStaleInFlightGroupLookupsAfterLiveEventDoNotClobberCacheOrDB(t *testing.T) {
	t.Run("stale_joined_groups", func(t *testing.T) {
		stubGroupTestSeams(t)
		bridge, store := newGroupTestBridge(t, "14155550100")

		groupA := watypes.NewJID("120363421977423703", watypes.GroupServer)
		convA := waConversationID(groupA)
		if err := bridge.upsertGroupConversation(groupA, convA, nil); err != nil {
			t.Fatalf("seed groupA: %v", err)
		}

		bulkEntered := make(chan struct{})
		bulkRelease := make(chan struct{})
		getJoinedGroups = func(_ *whatsmeow.Client, _ context.Context) ([]*watypes.GroupInfo, error) {
			close(bulkEntered)
			<-bulkRelease
			return []*watypes.GroupInfo{{
				JID:       groupA,
				GroupName: watypes.GroupName{Name: "Stale Bulk Snapshot"},
			}}, nil
		}

		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			bridge.reconcileStoredGroupChats()
		}()
		<-bulkEntered

		bridge.handleGroupInfo(&waevents.GroupInfo{
			JID:  groupA,
			Name: &watypes.GroupName{Name: "Live Event Name A"},
		})

		close(bulkRelease)
		wg.Wait()

		gotA, _ := store.GetConversation(convA)
		if gotA == nil || gotA.Name != "Live Event Name A" {
			t.Fatalf("groupA after stale bulk snapshot = %+v, want Live Event Name A", gotA)
		}
		if cachedA := bridge.cachedJoinedGroup(convA); cachedA != nil {
			t.Fatalf("expected stale bulk snapshot not to cache %q after live revision bump, got %+v", cachedA.Name, cachedA)
		}
	})

	t.Run("stale_get_group_info", func(t *testing.T) {
		stubGroupTestSeams(t)
		bridge, store := newGroupTestBridge(t, "14155550100")

		groupB := watypes.NewJID("120363421977423704", watypes.GroupServer)
		convB := waConversationID(groupB)
		if err := bridge.upsertGroupConversation(groupB, convB, nil); err != nil {
			t.Fatalf("seed groupB: %v", err)
		}

		infoEntered := make(chan struct{})
		infoRelease := make(chan struct{})
		getGroupInfo = func(_ *whatsmeow.Client, _ context.Context, jid watypes.JID) (*watypes.GroupInfo, error) {
			close(infoEntered)
			<-infoRelease
			return &watypes.GroupInfo{
				JID:       jid,
				GroupName: watypes.GroupName{Name: "Stale Per-Group Snapshot"},
			}, nil
		}

		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			bridge.enrichGroupConversation(groupB)
		}()
		<-infoEntered

		bridge.handleGroupInfo(&waevents.GroupInfo{
			JID:  groupB,
			Name: &watypes.GroupName{Name: "Live Event Name B"},
		})

		close(infoRelease)
		wg.Wait()

		gotB, _ := store.GetConversation(convB)
		if gotB == nil || gotB.Name != "Live Event Name B" {
			t.Fatalf("groupB after stale GetGroupInfo = %+v, want Live Event Name B", gotB)
		}
		if cachedB := bridge.cachedJoinedGroup(convB); cachedB != nil {
			t.Fatalf("expected stale GetGroupInfo not to cache %q after live revision bump, got %+v", cachedB.Name, cachedB)
		}
	})
}

func TestOmittedOptionalSubjectPreservesTitleWhileExplicitEmptyClears(t *testing.T) {
	stubGroupTestSeams(t)
	getGroupInfo = func(_ *whatsmeow.Client, _ context.Context, _ watypes.JID) (*watypes.GroupInfo, error) {
		return nil, whatsmeow.ErrNotInGroup
	}
	bridge, store := newGroupTestBridge(t, "14155550100")

	groupJID := watypes.NewJID("120363421977423705", watypes.GroupServer)
	conversationID := waConversationID(groupJID)

	bridge.handleJoinedGroup(&waevents.JoinedGroup{
		GroupInfo: watypes.GroupInfo{
			JID:       groupJID,
			GroupName: watypes.GroupName{Name: "Project Alpha"},
			Participants: []watypes.GroupParticipant{
				{JID: watypes.NewJID("14155550100", watypes.DefaultUserServer)},
				{JID: watypes.NewJID("14155550101", watypes.DefaultUserServer), DisplayName: "Alice"},
				{JID: watypes.NewJID("14155550102", watypes.DefaultUserServer), DisplayName: "Bob"},
			},
		},
	})

	// Omitted optional subject in JoinedGroup / GetJoinedGroups (Name == "") must preserve explicit title.
	bridge.handleJoinedGroup(&waevents.JoinedGroup{
		GroupInfo: watypes.GroupInfo{
			JID:       groupJID,
			GroupName: watypes.GroupName{Name: ""},
			Participants: []watypes.GroupParticipant{
				{JID: watypes.NewJID("14155550100", watypes.DefaultUserServer)},
				{JID: watypes.NewJID("14155550101", watypes.DefaultUserServer), DisplayName: "Alice"},
				{JID: watypes.NewJID("14155550102", watypes.DefaultUserServer), DisplayName: "Bob"},
			},
		},
	})
	// Live GroupInfo without Name pointer (e.g., participant-only event) must also preserve explicit title.
	bridge.handleGroupInfo(&waevents.GroupInfo{
		JID:  groupJID,
		Name: nil,
		Join: []watypes.JID{watypes.NewJID("14155550103", watypes.DefaultUserServer)},
	})

	convo, _ := store.GetConversation(conversationID)
	if convo == nil || convo.Name != "Project Alpha" {
		t.Fatalf("after omitted subject updates, Name = %+v, want Project Alpha", convo)
	}

	// Explicit subject clear (Name != nil with empty Name) MUST clear and fall back to derived names.
	bridge.handleGroupInfo(&waevents.GroupInfo{
		JID:  groupJID,
		Name: &watypes.GroupName{Name: ""},
	})

	cleared, _ := store.GetConversation(conversationID)
	state, _ := store.GetConversationSubjectState(conversationID)
	if cleared == nil || cleared.Name == "Project Alpha" || cleared.Name == conversationID || state != "cleared" {
		t.Fatalf("after explicit clear: convo=%+v state=%q, want cleared derived fallback", cleared, state)
	}
}

func TestDelayedHistorySyncDoesNotOverwriteClearedOrExplicitEqualDerived(t *testing.T) {
	stubGroupTestSeams(t)
	getGroupInfo = func(_ *whatsmeow.Client, _ context.Context, _ watypes.JID) (*watypes.GroupInfo, error) {
		return nil, whatsmeow.ErrNotInGroup
	}
	bridge, store := newGroupTestBridge(t, "14155550100")

	clearedGroup := watypes.NewJID("120363421977423706", watypes.GroupServer)
	explicitDerivedNamedGroup := watypes.NewJID("120363421977423707", watypes.GroupServer)

	participants := []watypes.GroupParticipant{
		{JID: watypes.NewJID("14155550100", watypes.DefaultUserServer)},
		{JID: watypes.NewJID("14155550101", watypes.DefaultUserServer), DisplayName: "Alice"},
		{JID: watypes.NewJID("14155550102", watypes.DefaultUserServer), DisplayName: "Bob"},
	}

	// Group 1: explicitly set, then explicitly cleared -> derived "Alice & Bob" with state "cleared".
	bridge.handleJoinedGroup(&waevents.JoinedGroup{
		GroupInfo: watypes.GroupInfo{
			JID:          clearedGroup,
			GroupName:    watypes.GroupName{Name: "Temporary Name"},
			Participants: participants,
		},
	})
	bridge.handleGroupInfo(&waevents.GroupInfo{
		JID:  clearedGroup,
		Name: &watypes.GroupName{Name: ""},
	})

	// Group 2: explicitly given the literal subject "Alice & Bob" matching derived names.
	bridge.handleJoinedGroup(&waevents.JoinedGroup{
		GroupInfo: watypes.GroupInfo{
			JID:          explicitDerivedNamedGroup,
			GroupName:    watypes.GroupName{Name: "Alice & Bob"},
			Participants: participants,
		},
	})

	// Delayed HistorySync tries to apply old subjects to both groups.
	bridge.handleHistorySync(&waevents.HistorySync{
		Data: &waHistorySync.HistorySync{
			SyncType: waHistorySync.HistorySync_RECENT.Enum(),
			Conversations: []*waHistorySync.Conversation{
				{ID: proto.String(clearedGroup.String()), Name: proto.String("Resurrected Subject")},
				{ID: proto.String(explicitDerivedNamedGroup.String()), Name: proto.String("Stale Historical Name")},
			},
		},
	})

	gotCleared, _ := store.GetConversation(waConversationID(clearedGroup))
	if gotCleared == nil || gotCleared.Name != "Alice & Bob" {
		t.Fatalf("cleared group after delayed HistorySync = %+v, want Alice & Bob", gotCleared)
	}
	gotExplicit, _ := store.GetConversation(waConversationID(explicitDerivedNamedGroup))
	if gotExplicit == nil || gotExplicit.Name != "Alice & Bob" {
		t.Fatalf("explicit group named Alice & Bob after delayed HistorySync = %+v, want Alice & Bob", gotExplicit)
	}
}

func TestProductionGroupRPCSpacingGateAnd429CancelWithoutTestSeamStub(t *testing.T) {
	stubGroupTestSeams(t)
	bridge, _ := newGroupTestBridge(t, "14155550100")

	groupA := watypes.NewJID("120363421977423708", watypes.GroupServer)
	groupB := watypes.NewJID("120363421977423709", watypes.GroupServer)

	// Part 1: Enforce spacing across getJoinedGroups + getGroupInfo using the real production timer.
	groupEnrichMinSpacing = 45 * time.Millisecond
	var mu sync.Mutex
	var rpcTimes []time.Time
	getJoinedGroups = func(_ *whatsmeow.Client, _ context.Context) ([]*watypes.GroupInfo, error) {
		mu.Lock()
		rpcTimes = append(rpcTimes, time.Now())
		mu.Unlock()
		return nil, nil
	}
	getGroupInfo = func(_ *whatsmeow.Client, _ context.Context, jid watypes.JID) (*watypes.GroupInfo, error) {
		mu.Lock()
		rpcTimes = append(rpcTimes, time.Now())
		mu.Unlock()
		return &watypes.GroupInfo{JID: jid, GroupName: watypes.GroupName{Name: "Spaced"}}, nil
	}

	bridge.reconcileStoredGroupChats()
	bridge.enrichGroupConversation(groupA)

	mu.Lock()
	if len(rpcTimes) != 2 {
		mu.Unlock()
		t.Fatalf("recorded %d RPC timestamps, want 2", len(rpcTimes))
	}
	delta := rpcTimes[1].Sub(rpcTimes[0])
	mu.Unlock()
	if delta < 35*time.Millisecond {
		t.Fatalf("gap between bulk and per-group RPC = %v, want >= 35ms", delta)
	}

	// Part 2: When group 1 returns 429 while group 2 waits in the REAL production spacing wait,
	// closing groupEnrichBlockedCh wakes group 2 immediately instead of waiting for spacing timeout.
	bridge.resetGroupEnrichStateLocked(bridge.clientGeneration)
	groupEnrichMinSpacing = 4 * time.Second
	maxGroupEnrichQueueWait = 10 * time.Second
	groupEnrichCooldown = 1 * time.Hour

	rpcEntered := make(chan struct{})
	rpcRelease := make(chan struct{})
	var infoCalls atomic.Int32
	getGroupInfo = func(_ *whatsmeow.Client, _ context.Context, _ watypes.JID) (*watypes.GroupInfo, error) {
		n := infoCalls.Add(1)
		if n == 1 {
			close(rpcEntered)
			<-rpcRelease
		}
		return nil, whatsmeow.ErrIQRateOverLimit
	}

	realWait := waitGroupEnrichSpacing
	waitEntered := make(chan struct{})
	waitGroupEnrichSpacing = func(waitCtx context.Context, wait time.Duration, blockedCh <-chan struct{}) bool {
		close(waitEntered)
		return realWait(waitCtx, wait, blockedCh)
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		bridge.enrichGroupConversation(groupA)
	}()
	<-rpcEntered

	startWaiter := time.Now()
	wg.Add(1)
	go func() {
		defer wg.Done()
		bridge.enrichGroupConversation(groupB)
	}()
	<-waitEntered

	close(rpcRelease)
	wg.Wait()
	elapsed := time.Since(startWaiter)
	if elapsed >= 1*time.Second {
		t.Fatalf("waiting goroutine took %v to abort on 429; expected immediate wakeup", elapsed)
	}
	if got := infoCalls.Load(); got != 1 {
		t.Fatalf("expected 1 RPC call before global 429 abort, got %d", got)
	}
}

func TestForcedGroupRefreshCoalescesAcrossInFlightAnd429AndKeepsNeedsEnrichment(t *testing.T) {
	stubGroupTestSeams(t)
	bridge, store := newGroupTestBridge(t, "14155550100")

	groupEnrichCooldown = 40 * time.Millisecond
	groupJID := watypes.NewJID("120363421977423710", watypes.GroupServer)
	conversationID := waConversationID(groupJID)
	if err := bridge.upsertGroupConversation(groupJID, conversationID, nil); err != nil {
		t.Fatalf("seed group: %v", err)
	}

	entered := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	getGroupInfo = func(_ *whatsmeow.Client, _ context.Context, jid watypes.JID) (*watypes.GroupInfo, error) {
		n := calls.Add(1)
		if n == 1 {
			close(entered)
			<-release
			return nil, whatsmeow.ErrIQRateOverLimit
		}
		return &watypes.GroupInfo{
			JID:       jid,
			GroupName: watypes.GroupName{Name: "Fresh Coalesced Name"},
		}, nil
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		bridge.enrichGroupConversation(groupJID)
	}()
	<-entered

	// Trigger multiple forced refreshes while first lookup is in flight.
	bridge.spawnGroupEnrich(groupJID, true, true)
	bridge.spawnGroupEnrich(groupJID, true, true)

	convo, _ := store.GetConversation(conversationID)
	if !bridge.needsGroupEnrichment(groupJID, convo) {
		t.Fatal("expected needsGroupEnrichment=true while forced refresh is pending")
	}

	close(release)
	wg.Wait()
	waitPendingGroupTasks(bridge)

	waitGroupSyncCondition(t, "coalesced forced refresh updates group name after 429 backoff", func() bool {
		got, _ := store.GetConversation(conversationID)
		return got != nil && got.Name == "Fresh Coalesced Name"
	})
	if got := calls.Load(); got != 2 {
		t.Fatalf("getGroupInfo calls = %d, want 2 (initial 429 + 1 coalesced retry)", got)
	}
}

func TestUnpairDrainsGroupTasksBeforeLogoutAndDeleteAndRejectsReplacedClient(t *testing.T) {
	stubGroupTestSeams(t)
	store, err := db.New(":memory:")
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer store.Close()

	bridge := newPairedBridgeForUnpairTest(t)
	bridge.mu.Lock()
	bridge.store = store
	bridge.connected = true
	bridge.mu.Unlock()

	groupJID := watypes.NewJID("120363421977423711", watypes.GroupServer)
	conversationID := waConversationID(groupJID)
	if err := bridge.upsertGroupConversation(groupJID, conversationID, nil); err != nil {
		t.Fatalf("seed group: %v", err)
	}

	var seqMu sync.Mutex
	var events []string
	record := func(ev string) {
		seqMu.Lock()
		events = append(events, ev)
		seqMu.Unlock()
	}

	entered := make(chan struct{})
	canReturn := make(chan struct{})
	getJoinedGroups = func(cli *whatsmeow.Client, ctx context.Context) ([]*watypes.GroupInfo, error) {
		close(entered)
		<-ctx.Done()
		<-canReturn
		record("joined_groups_exit")
		// Attempt to return stale info even after cancellation — token guard must reject DB write.
		return []*watypes.GroupInfo{{JID: groupJID, GroupName: watypes.GroupName{Name: "Should Not Write"}}}, nil
	}

	origLogout := logoutClient
	origDelete := deleteClientStore
	t.Cleanup(func() {
		logoutClient = origLogout
		deleteClientStore = origDelete
	})
	logoutClient = func(_ context.Context, _ *whatsmeow.Client) error {
		record("logout")
		// Leave cli.Store.ID populated (as when server logout fails) so the
		// fallback deleteClientStore path is also exercised after task draining.
		return errors.New("simulated logout failure")
	}
	deleteClientStore = func(_ context.Context, _ *whatsmeow.Client) error {
		record("delete_store")
		return nil
	}

	bridge.spawnReconcileStoredGroupChats()
	<-entered

	unpairDone := make(chan error, 1)
	go func() {
		unpairDone <- bridge.Unpair()
	}()

	// Even if worker has not exited yet after context cancellation, logout/delete must wait.
	time.Sleep(25 * time.Millisecond)
	seqMu.Lock()
	premature := len(events)
	seqMu.Unlock()
	if premature != 0 {
		t.Fatalf("Unpair called logout/delete before group task exited: events=%v", events)
	}

	close(canReturn)
	if err := <-unpairDone; err != nil {
		t.Fatalf("Unpair(): %v", err)
	}

	seqMu.Lock()
	gotEvents := append([]string(nil), events...)
	seqMu.Unlock()
	if len(gotEvents) != 3 || gotEvents[0] != "joined_groups_exit" || gotEvents[1] != "logout" || gotEvents[2] != "delete_store" {
		t.Fatalf("event order = %v, want [joined_groups_exit logout delete_store]", gotEvents)
	}

	convo, _ := store.GetConversation(conversationID)
	if convo == nil || convo.Name != groupJID.String() {
		t.Fatalf("retired task wrote through DB after Unpair: convo=%+v, want %q", convo, groupJID.String())
	}
}

func TestStaleTransportTokenRejectedBeforeDBWriteWhenClientReplaced(t *testing.T) {
	stubGroupTestSeams(t)
	bridge, store := newGroupTestBridge(t, "14155550100")

	staleGroup := watypes.NewJID("120363421977423719", watypes.GroupServer)
	staleConvID := waConversationID(staleGroup)
	if err := bridge.upsertGroupConversation(staleGroup, staleGroup.String(), nil); err != nil {
		t.Fatalf("seed staleGroup: %v", err)
	}
	staleEntered := make(chan struct{})
	staleRelease := make(chan struct{})
	getGroupInfo = func(_ *whatsmeow.Client, _ context.Context, jid watypes.JID) (*watypes.GroupInfo, error) {
		close(staleEntered)
		<-staleRelease
		return &watypes.GroupInfo{JID: jid, GroupName: watypes.GroupName{Name: "Stale Replaced Client Write"}}, nil
	}
	bridge.mu.RLock()
	staleToken := groupSyncToken{ctx: context.Background(), cli: bridge.client, gen: bridge.clientGeneration}
	bridge.mu.RUnlock()
	doneStale := make(chan struct{})
	go func() {
		defer close(doneStale)
		bridge.enrichGroupConversationForToken(staleToken, staleGroup, true, false)
	}()
	<-staleEntered

	bridge.mu.Lock()
	bridge.clientGeneration++
	bridge.client = &whatsmeow.Client{Store: bridge.client.Store}
	bridge.resetGroupEnrichStateLocked(bridge.clientGeneration)
	bridge.mu.Unlock()

	close(staleRelease)
	<-doneStale

	staleConvo, _ := store.GetConversation(staleConvID)
	if staleConvo == nil || staleConvo.Name != staleGroup.String() {
		t.Fatalf("replaced-client token wrote through DB: convo=%+v, want %q", staleConvo, staleGroup.String())
	}
}

func TestConcurrentPerGroupLookupCoalescesBehindInFlightBulkJoinedGroups(t *testing.T) {
	stubGroupTestSeams(t)
	bridge, store := newGroupTestBridge(t, "14155550100")

	groupJID := watypes.NewJID("120363421977423712", watypes.GroupServer)
	conversationID := waConversationID(groupJID)
	if err := bridge.upsertGroupConversation(groupJID, conversationID, nil); err != nil {
		t.Fatalf("seed group: %v", err)
	}

	bulkEntered := make(chan struct{})
	bulkRelease := make(chan struct{})
	getJoinedGroups = func(_ *whatsmeow.Client, _ context.Context) ([]*watypes.GroupInfo, error) {
		close(bulkEntered)
		<-bulkRelease
		return []*watypes.GroupInfo{{
			JID:       groupJID,
			GroupName: watypes.GroupName{Name: "Coalesced Bulk Name"},
		}}, nil
	}

	var perGroupCalls atomic.Int32
	getGroupInfo = func(_ *whatsmeow.Client, _ context.Context, _ watypes.JID) (*watypes.GroupInfo, error) {
		perGroupCalls.Add(1)
		return nil, nil
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		bridge.reconcileStoredGroupChats()
	}()
	<-bulkEntered

	wg.Add(1)
	go func() {
		defer wg.Done()
		bridge.enrichGroupConversation(groupJID)
	}()

	time.Sleep(20 * time.Millisecond)
	close(bulkRelease)
	wg.Wait()

	if got := perGroupCalls.Load(); got != 0 {
		t.Fatalf("expected 0 GetGroupInfo calls when in-flight GetJoinedGroups satisfies group, got %d", got)
	}
	convo, _ := store.GetConversation(conversationID)
	if convo == nil || convo.Name != "Coalesced Bulk Name" {
		t.Fatalf("convo = %+v, want Coalesced Bulk Name", convo)
	}
}

func TestEnrichGroupDisconnectedErrorOrCanceledTokenDoesNotStampCooldown(t *testing.T) {
	stubGroupTestSeams(t)
	groupEnrichCooldown = time.Hour
	bridge, store := newGroupTestBridge(t, "14155550100")
	groupJID := watypes.NewJID("120363421977423713", watypes.GroupServer)

	var calls atomic.Int32
	getGroupInfo = func(_ *whatsmeow.Client, _ context.Context, jid watypes.JID) (*watypes.GroupInfo, error) {
		if calls.Add(1) == 1 {
			bridge.mu.Lock()
			bridge.connected = false
			bridge.mu.Unlock()
			return nil, &whatsmeow.DisconnectedError{Action: "get group info"}
		}
		return &watypes.GroupInfo{
			JID:       jid,
			GroupName: watypes.GroupName{Name: "Recovered After Disconnect"},
		}, nil
	}

	bridge.enrichGroupConversation(groupJID)
	if bridge.isGroupEnrichGloballyBlocked() {
		t.Fatal("disconnected error must not trigger global rate-limit backoff")
	}
	bridge.mu.Lock()
	bridge.connected = true
	bridge.mu.Unlock()
	bridge.enrichGroupConversation(groupJID)

	if calls.Load() != 2 {
		t.Fatalf("expected immediate retry after disconnect without cooldown, got %d calls", calls.Load())
	}
	convo, _ := store.GetConversation(waConversationID(groupJID))
	if convo == nil || convo.Name != "Recovered After Disconnect" {
		t.Fatalf("convo = %+v, want Recovered After Disconnect", convo)
	}
}

func TestNamedGroupWithNonZeroParticipantCountRetriesEmptyListBounded(t *testing.T) {
	stubGroupTestSeams(t)
	bridge, store := newGroupTestBridge(t, "14155550100")

	retryableJID := watypes.NewJID("120363421977423714", watypes.GroupServer)
	emptyJID := watypes.NewJID("120363421977423715", watypes.GroupServer)

	if err := bridge.upsertGroupConversation(retryableJID, "Populated Group", nil); err != nil {
		t.Fatalf("seed retryable: %v", err)
	}
	if err := bridge.upsertGroupConversation(emptyJID, "Truly Empty Group", nil); err != nil {
		t.Fatalf("seed empty: %v", err)
	}

	var retryCalls atomic.Int32
	var emptyCalls atomic.Int32
	getGroupInfo = func(_ *whatsmeow.Client, _ context.Context, jid watypes.JID) (*watypes.GroupInfo, error) {
		if jid == retryableJID {
			n := retryCalls.Add(1)
			if n == 1 {
				return &watypes.GroupInfo{
					JID:              jid,
					GroupName:        watypes.GroupName{Name: "Populated Group"},
					ParticipantCount: 3,
					Participants:     nil,
				}, nil
			}
			return &watypes.GroupInfo{
				JID:              jid,
				GroupName:        watypes.GroupName{Name: "Populated Group"},
				ParticipantCount: 3,
				Participants:     []watypes.GroupParticipant{{JID: watypes.NewJID("14155550101", watypes.DefaultUserServer), DisplayName: "Alice"}},
			}, nil
		}
		emptyCalls.Add(1)
		return &watypes.GroupInfo{
			JID:              jid,
			GroupName:        watypes.GroupName{Name: "Truly Empty Group"},
			ParticipantCount: 0,
			Participants:     nil,
		}, nil
	}

	groupEnrichCooldown = 0
	bridge.enrichGroupConversation(retryableJID)
	bridge.enrichGroupConversation(emptyJID)

	retryConvo, _ := store.GetConversation(waConversationID(retryableJID))
	emptyConvo, _ := store.GetConversation(waConversationID(emptyJID))

	if !bridge.needsGroupEnrichment(retryableJID, retryConvo) {
		t.Fatal("expected named group with ParticipantCount=3 and empty Participants to allow 1 retry")
	}
	if bridge.needsGroupEnrichment(emptyJID, emptyConvo) {
		t.Fatal("expected named group with ParticipantCount=0 and empty Participants to stop after 1 attempt")
	}

	// Second attempt on retryable group populates participants cleanly.
	bridge.enrichGroupConversation(retryableJID)
	retryConvo2, _ := store.GetConversation(waConversationID(retryableJID))
	if retryCalls.Load() != 2 || bridge.needsGroupEnrichment(retryableJID, retryConvo2) {
		t.Fatalf("after 2nd attempt: calls=%d convo=%+v needsEnrich=%v", retryCalls.Load(), retryConvo2, bridge.needsGroupEnrichment(retryableJID, retryConvo2))
	}
}

func TestOnConversationsChangeCallingCloseDoesNotDeadlockGroupSyncWorkers(t *testing.T) {
	stubGroupTestSeams(t)
	store, err := db.New(":memory:")
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer store.Close()

	bridge := newPairedBridgeForUnpairTest(t)
	bridge.mu.Lock()
	bridge.store = store
	bridge.connected = true
	bridge.mu.Unlock()

	groupJID := watypes.NewJID("120363421977423716", watypes.GroupServer)
	if err := bridge.upsertGroupConversation(groupJID, waConversationID(groupJID), nil); err != nil {
		t.Fatalf("seed group: %v", err)
	}

	getJoinedGroups = func(_ *whatsmeow.Client, _ context.Context) ([]*watypes.GroupInfo, error) {
		return []*watypes.GroupInfo{{
			JID:       groupJID,
			GroupName: watypes.GroupName{Name: "Callback Close Bulk"},
		}}, nil
	}

	cbDone := make(chan error, 1)
	bridge.callbacks.OnConversationsChange = func() {
		select {
		case cbDone <- bridge.Close():
		default:
		}
	}

	bridge.spawnReconcileStoredGroupChats()
	select {
	case err := <-cbDone:
		if err != nil {
			t.Fatalf("Close() inside OnConversationsChange returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("OnConversationsChange calling Close() deadlocked waiting for group sync worker")
	}
}

func TestPrePRUnannotatedRealSubjectOmittedResponseDoesNotTagDerived(t *testing.T) {
	stubGroupTestSeams(t)
	bridge, store := newGroupTestBridge(t, "14155550100")

	groupJID := watypes.NewJID("120363421977423717", watypes.GroupServer)
	convID := waConversationID(groupJID)
	// Legacy row written before subject_state existed (subject_state == "").
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: convID,
		Name:           "Project Alpha",
		IsGroup:        true,
		Participants:   `[{"name":"Alice","number":"+14155550101"}]`,
		SourcePlatform: "whatsapp",
	}); err != nil {
		t.Fatalf("seed legacy group: %v", err)
	}

	var mu sync.Mutex
	var frames []whatsappConversationIngressEnvelope
	unsub := bridge.ObserveIngress(func(frame IngressFrame) error {
		var env whatsappConversationIngressEnvelope
		if err := json.Unmarshal(frame.Payload, &env); err == nil && env.Kind == "conversation" {
			mu.Lock()
			frames = append(frames, env)
			mu.Unlock()
		}
		return nil
	}, true)
	defer unsub()

	bridge.handleJoinedGroup(&waevents.JoinedGroup{
		GroupInfo: watypes.GroupInfo{
			JID:       groupJID,
			GroupName: watypes.GroupName{Name: ""},
			Participants: []watypes.GroupParticipant{
				{JID: watypes.NewJID("14155550100", watypes.DefaultUserServer)},
				{JID: watypes.NewJID("14155550101", watypes.DefaultUserServer), DisplayName: "Alice"},
				{JID: watypes.NewJID("14155550102", watypes.DefaultUserServer), DisplayName: "Bob"},
			},
		},
	})

	mu.Lock()
	defer mu.Unlock()
	if len(frames) != 1 {
		t.Fatalf("expected 1 conversation frame, got %d (%+v)", len(frames), frames)
	}
	if frames[0].Title != "Project Alpha" || frames[0].TitleProvenance != "explicit" {
		t.Fatalf("frame = %+v, want Title=%q TitleProvenance=%q", frames[0], "Project Alpha", "explicit")
	}
}

func TestForcedRefreshDefersToTimerOnQueueSaturationAndReschedulesOnConcurrent429(t *testing.T) {
	t.Run("queue_wait_saturation_defers_to_timer", func(t *testing.T) {
		stubGroupTestSeams(t)
		bridge, store := newGroupTestBridge(t, "14155550100")

		groupJID := watypes.NewJID("120363421977423718", watypes.GroupServer)
		convID := waConversationID(groupJID)
		if err := bridge.upsertGroupConversation(groupJID, convID, nil); err != nil {
			t.Fatalf("seed group: %v", err)
		}

		maxGroupEnrichQueueWait = 20 * time.Millisecond
		groupEnrichMinSpacing = 25 * time.Millisecond
		// Simulate heavily backlogged spacing queue exceeding maxGroupEnrichQueueWait temporarily.
		bridge.groupEnrichMu.Lock()
		bridge.groupEnrichNextAt = time.Now().Add(time.Minute)
		bridge.groupEnrichMu.Unlock()

		var calls atomic.Int32
		getGroupInfo = func(_ *whatsmeow.Client, _ context.Context, jid watypes.JID) (*watypes.GroupInfo, error) {
			calls.Add(1)
			return &watypes.GroupInfo{JID: jid, GroupName: watypes.GroupName{Name: "Timer Rescued Name"}}, nil
		}

		// Trigger forceRefresh synchronously — waitForGroupRPCSlot must defer once to timer instead of
		// spinning 4 immediate passes and losing the pending refresh.
		bridge.enrichGroupConversationWithOptions(groupJID, true, true)
		if !bridge.hasPendingGroupRefresh(convID) {
			t.Fatal("expected pending refresh retained for timer after queue saturation")
		}
		if calls.Load() != 0 {
			t.Fatalf("expected 0 immediate RPC calls during queue saturation, got %d", calls.Load())
		}

		// Clear artificial queue saturation before timer fires cleanly.
		bridge.groupEnrichMu.Lock()
		bridge.groupEnrichNextAt = time.Time{}
		bridge.groupEnrichMu.Unlock()

		waitGroupSyncCondition(t, "timer runs deferred forced refresh", func() bool {
			convo, _ := store.GetConversation(convID)
			return convo != nil && convo.Name == "Timer Rescued Name"
		})
		if calls.Load() != 1 {
			t.Fatalf("expected exactly 1 RPC call after timer retry, got %d", calls.Load())
		}
	})

	t.Run("concurrent_429_reschedules_pending_timer_for_other_group", func(t *testing.T) {
		stubGroupTestSeams(t)
		bridge, store := newGroupTestBridge(t, "14155550100")

		groupA := watypes.NewJID("120363421977423720", watypes.GroupServer)
		groupB := watypes.NewJID("120363421977423721", watypes.GroupServer)
		convA := waConversationID(groupA)
		if err := bridge.upsertGroupConversation(groupA, convA, nil); err != nil {
			t.Fatalf("seed groupA: %v", err)
		}

		groupEnrichCooldown = 80 * time.Millisecond
		groupEnrichMinSpacing = 25 * time.Millisecond
		maxGroupEnrichQueueWait = 20 * time.Millisecond

		// Queue Group A onto the timer via queue saturation, then clear nextAt.
		bridge.groupEnrichMu.Lock()
		bridge.groupEnrichNextAt = time.Now().Add(time.Minute)
		bridge.groupEnrichMu.Unlock()
		bridge.enrichGroupConversationWithOptions(groupA, true, true)
		bridge.groupEnrichMu.Lock()
		bridge.groupEnrichNextAt = time.Time{}
		bridge.groupEnrichMu.Unlock()

		// Immediately before Group A's 25ms timer fires, Group B hits a 429 extending blockedUntil by 80ms.
		var groupBCalls atomic.Int32
		var groupACalls atomic.Int32
		getGroupInfo = func(_ *whatsmeow.Client, _ context.Context, jid watypes.JID) (*watypes.GroupInfo, error) {
			if jid == groupB {
				groupBCalls.Add(1)
				return nil, whatsmeow.ErrIQRateOverLimit
			}
			groupACalls.Add(1)
			return &watypes.GroupInfo{JID: jid, GroupName: watypes.GroupName{Name: "Rescheduled Group A"}}, nil
		}
		bridge.enrichGroupConversation(groupB)
		if groupBCalls.Load() != 1 {
			t.Fatalf("groupBCalls = %d, want 1", groupBCalls.Load())
		}

		waitGroupSyncCondition(t, "Group A executes after concurrent 429 backoff ends", func() bool {
			convo, _ := store.GetConversation(convA)
			return convo != nil && convo.Name == "Rescheduled Group A"
		})
		if groupACalls.Load() != 1 {
			t.Fatalf("groupACalls = %d, want 1", groupACalls.Load())
		}
	})
}

func TestCachedEmptyParticipantsDoesNotBurnSecondRetryWithoutRPC(t *testing.T) {
	stubGroupTestSeams(t)
	groupEnrichCooldown = 2 * time.Minute
	bridge, store := newGroupTestBridge(t, "14155550100")

	groupJID := watypes.NewJID("120363421977423722", watypes.GroupServer)
	convID := waConversationID(groupJID)
	if err := bridge.upsertGroupConversation(groupJID, convID, nil); err != nil {
		t.Fatalf("seed group: %v", err)
	}

	getJoinedGroups = func(_ *whatsmeow.Client, _ context.Context) ([]*watypes.GroupInfo, error) {
		return []*watypes.GroupInfo{{
			JID:              groupJID,
			GroupName:        watypes.GroupName{Name: "Large Group"},
			ParticipantCount: 4,
			Participants:     nil,
		}}, nil
	}
	var infoCalls atomic.Int32
	getGroupInfo = func(_ *whatsmeow.Client, _ context.Context, jid watypes.JID) (*watypes.GroupInfo, error) {
		infoCalls.Add(1)
		return &watypes.GroupInfo{
			JID:              jid,
			GroupName:        watypes.GroupName{Name: "Large Group"},
			ParticipantCount: 4,
			Participants: []watypes.GroupParticipant{
				{JID: watypes.NewJID("14155550101", watypes.DefaultUserServer), DisplayName: "Alice"},
			},
		}, nil
	}

	// Bulk connect reconciliation caches Name="Large Group" with empty participants + ParticipantCount=4.
	bridge.reconcileStoredGroupChats()
	convo, _ := store.GetConversation(convID)
	if convo == nil || convo.Name != "Large Group" || !bridge.needsGroupEnrichment(groupJID, convo) {
		t.Fatalf("after bulk sync: convo=%+v, needsEnrichment=%v", convo, bridge.needsGroupEnrichment(groupJID, convo))
	}

	// Within cache TTL, per-group enrichment must still issue 1 real GetGroupInfo RPC instead of
	// burning the retry budget on the cached empty-participant entry.
	bridge.enrichGroupConversation(groupJID)
	if infoCalls.Load() != 1 {
		t.Fatalf("getGroupInfo calls = %d, want 1", infoCalls.Load())
	}
	convo2, _ := store.GetConversation(convID)
	if convo2 == nil || convo2.Participants == "[]" || bridge.needsGroupEnrichment(groupJID, convo2) {
		t.Fatalf("after retry: convo=%+v needsEnrichment=%v", convo2, bridge.needsGroupEnrichment(groupJID, convo2))
	}
}

func TestConversationIngressFrameStripsRawParticipantNames(t *testing.T) {
	stubGroupTestSeams(t)
	bridge, _ := newGroupTestBridge(t, "14155550100")

	var mu sync.Mutex
	var frames []whatsappConversationIngressEnvelope
	unsub := bridge.ObserveIngress(func(frame IngressFrame) error {
		var env whatsappConversationIngressEnvelope
		if err := json.Unmarshal(frame.Payload, &env); err == nil && env.Kind == "conversation" {
			mu.Lock()
			frames = append(frames, env)
			mu.Unlock()
		}
		return nil
	}, true)
	defer unsub()

	groupJID := watypes.NewJID("120363421977423723", watypes.GroupServer)
	bridge.handleJoinedGroup(&waevents.JoinedGroup{
		GroupInfo: watypes.GroupInfo{
			JID:       groupJID,
			GroupName: watypes.GroupName{Name: "Raw Name Filter"},
			Participants: []watypes.GroupParticipant{
				{JID: watypes.NewJID("14155550105", watypes.DefaultUserServer)},
				{JID: watypes.NewJID("14155550101", watypes.DefaultUserServer), DisplayName: "Alice"},
			},
		},
	})

	mu.Lock()
	defer mu.Unlock()
	if len(frames) != 1 || len(frames[0].Participants) != 2 {
		t.Fatalf("frames = %+v, want 1 frame with 2 participants", frames)
	}
	for _, p := range frames[0].Participants {
		if p.Raw == "+14155550105" && p.Name != "" {
			t.Fatalf("raw phone fallback leaked into v2 participant Name: %+v", p)
		}
		if p.Raw == "+14155550101" && p.Name != "Alice" {
			t.Fatalf("Alice Name = %q, want Alice", p.Name)
		}
	}
}

func TestMessageMentionsOwnAccountMatchesUnmappedLID(t *testing.T) {
	stubGroupTestSeams(t)
	bridge, _ := newGroupTestBridge(t, "14155550100")
	ownLID := watypes.NewJID("14155550198", watypes.HiddenUserServer)
	peerSameDigitsPN := watypes.NewJID("14155550198", watypes.DefaultUserServer)
	bridge.client.Store.LID = ownLID

	ownMentionMsg := &waE2E.Message{
		ExtendedTextMessage: &waE2E.ExtendedTextMessage{
			Text:        proto.String("hi @me"),
			ContextInfo: &waE2E.ContextInfo{MentionedJID: []string{ownLID.String()}},
		},
	}
	if !bridge.messageMentionsOwnAccount(ownMentionMsg) {
		t.Fatal("expected messageMentionsOwnAccount=true for unmapped own @lid")
	}

	peerMentionMsg := &waE2E.Message{
		ExtendedTextMessage: &waE2E.ExtendedTextMessage{
			Text:        proto.String("hi @peer"),
			ContextInfo: &waE2E.ContextInfo{MentionedJID: []string{peerSameDigitsPN.String()}},
		},
	}
	if bridge.messageMentionsOwnAccount(peerMentionMsg) {
		t.Fatal("expected messageMentionsOwnAccount=false for peer @s.whatsapp.net sharing LID digits")
	}
}

func TestTransientIngressFailureOnGroupSyncOrRenameAllowsRetryInSameGen(t *testing.T) {
	stubGroupTestSeams(t)
	bridge, store := newGroupTestBridge(t, "14155550100")

	groupJID := watypes.NewJID("120363421977423801", watypes.GroupServer)
	conversationID := waConversationID(groupJID)
	if err := bridge.upsertGroupConversation(groupJID, "Synced Group", []watypes.GroupParticipant{
		{JID: watypes.NewJID("14155550101", watypes.DefaultUserServer), DisplayName: "Alice"},
	}); err != nil {
		t.Fatalf("seed group: %v", err)
	}

	var failNext atomic.Bool
	failNext.Store(true)
	var mu sync.Mutex
	var emitted []whatsappConversationIngressEnvelope
	unsub := bridge.ObserveIngress(func(frame IngressFrame) error {
		if failNext.Swap(false) {
			return errors.New("transient ingress failure")
		}
		var env whatsappConversationIngressEnvelope
		if err := json.Unmarshal(frame.Payload, &env); err == nil && env.Kind == "conversation" {
			mu.Lock()
			emitted = append(emitted, env)
			mu.Unlock()
		}
		return nil
	}, true)
	defer unsub()

	getJoinedGroups = func(_ *whatsmeow.Client, _ context.Context) ([]*watypes.GroupInfo, error) {
		return []*watypes.GroupInfo{{
			JID:       groupJID,
			GroupName: watypes.GroupName{Name: "Synced Group"},
			Participants: []watypes.GroupParticipant{
				{JID: watypes.NewJID("14155550101", watypes.DefaultUserServer), DisplayName: "Alice"},
			},
		}}, nil
	}

	// Part A: Initial forced emission fails transiently; claim must NOT be consumed.
	bridge.reconcileStoredGroupChats()
	mu.Lock()
	initialCount := len(emitted)
	mu.Unlock()
	if initialCount != 0 {
		t.Fatalf("expected 0 committed frames on failed emitIngress, got %d", initialCount)
	}

	// Bypass reconcile cooldown to re-run same generation after transient error clears.
	bridge.groupEnrichMu.Lock()
	bridge.lastJoinedGroupsSyncAt = time.Time{}
	bridge.groupEnrichMu.Unlock()
	bridge.reconcileStoredGroupChats()

	mu.Lock()
	afterRetryCount := len(emitted)
	mu.Unlock()
	if afterRetryCount != 1 || emitted[0].Title != "Synced Group" {
		t.Fatalf("emitted after initial retry = %+v, want 1 frame with Synced Group", emitted)
	}

	// Part B: Now initial sync succeeded for this gen. Simulate rename whose emitIngress fails.
	failNext.Store(true)
	bridge.handleGroupInfo(&waevents.GroupInfo{
		JID:  groupJID,
		Name: &watypes.GroupName{Name: "Renamed Group"},
	})
	convo, _ := store.GetConversation(conversationID)
	if convo == nil || convo.Name != "Renamed Group" {
		t.Fatalf("expected legacy store to hold Renamed Group, got %+v", convo)
	}
	mu.Lock()
	afterFailedRename := len(emitted)
	mu.Unlock()
	if afterFailedRename != 1 {
		t.Fatalf("expected no second committed frame when rename emit failed, got %d", afterFailedRename)
	}

	// Subsequent reconcile sees changed==false in SQLite, yet still retries because v2 emit had failed.
	bridge.groupEnrichMu.Lock()
	bridge.lastJoinedGroupsSyncAt = time.Time{}
	bridge.groupEnrichMu.Unlock()
	getJoinedGroups = func(_ *whatsmeow.Client, _ context.Context) ([]*watypes.GroupInfo, error) {
		return []*watypes.GroupInfo{{
			JID:       groupJID,
			GroupName: watypes.GroupName{Name: "Renamed Group"},
			Participants: []watypes.GroupParticipant{
				{JID: watypes.NewJID("14155550101", watypes.DefaultUserServer), DisplayName: "Alice"},
			},
		}}, nil
	}
	bridge.reconcileStoredGroupChats()

	mu.Lock()
	defer mu.Unlock()
	if len(emitted) != 2 || emitted[1].Title != "Renamed Group" {
		t.Fatalf("expected rename frame to re-emit on next reconcile, got %+v", emitted)
	}
}

func TestProvenanceOnlyGroupUpdateEmitsV2FrameWhenTitleUnchanged(t *testing.T) {
	stubGroupTestSeams(t)
	bridge, _ := newGroupTestBridge(t, "14155550100")

	groupJID := watypes.NewJID("120363421977423802", watypes.GroupServer)
	conversationID := waConversationID(groupJID)
	if err := bridge.upsertGroupConversation(groupJID, "Alice & Bob", []watypes.GroupParticipant{
		{JID: watypes.NewJID("14155550101", watypes.DefaultUserServer), DisplayName: "Alice"},
		{JID: watypes.NewJID("14155550102", watypes.DefaultUserServer), DisplayName: "Bob"},
	}); err != nil {
		t.Fatalf("seed derived group: %v", err)
	}
	// Mark existing subject_state explicitly as derived so v2/SQLite start aligned on derived.
	if err := bridge.store.SetConversationSubjectState(conversationID, "derived"); err != nil {
		t.Fatalf("SetConversationSubjectState: %v", err)
	}

	var mu sync.Mutex
	var emitted []whatsappConversationIngressEnvelope
	unsub := bridge.ObserveIngress(func(frame IngressFrame) error {
		var env whatsappConversationIngressEnvelope
		if err := json.Unmarshal(frame.Payload, &env); err == nil && env.Kind == "conversation" {
			mu.Lock()
			emitted = append(emitted, env)
			mu.Unlock()
		}
		return nil
	}, true)
	defer unsub()

	// Consume one-time per-gen v2 emission while title is still derived.
	getJoinedGroups = func(_ *whatsmeow.Client, _ context.Context) ([]*watypes.GroupInfo, error) {
		return []*watypes.GroupInfo{{
			JID: groupJID,
			Participants: []watypes.GroupParticipant{
				{JID: watypes.NewJID("14155550101", watypes.DefaultUserServer), DisplayName: "Alice"},
				{JID: watypes.NewJID("14155550102", watypes.DefaultUserServer), DisplayName: "Bob"},
			},
		}}, nil
	}
	bridge.reconcileStoredGroupChats()

	// Now explicit subject arrives matching the derived string ("Alice & Bob"): changed==false, stateChanged==true.
	bridge.handleGroupInfo(&waevents.GroupInfo{
		JID:  groupJID,
		Name: &watypes.GroupName{Name: "Alice & Bob"},
	})

	mu.Lock()
	defer mu.Unlock()
	if len(emitted) != 2 {
		t.Fatalf("emitted = %+v, want 2 frames (initial derived + provenance-only explicit)", emitted)
	}
	if emitted[0].TitleProvenance != "derived" || emitted[1].TitleProvenance != "explicit" || emitted[1].Title != "Alice & Bob" {
		t.Fatalf("unexpected emitted provenances: %+v", emitted)
	}
}

func TestBulkJoinedGroupsDoesNotOverwriteWhatsmeowLiveJoinCacheOnRevisionChange(t *testing.T) {
	stubGroupTestSeams(t)
	store, err := db.New(":memory:")
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer store.Close()

	container, err := sqlstore.New(context.Background(), "sqlite", sessionStoreDSN(filepath.Join(t.TempDir(), "wa.db")), waLog.Noop)
	if err != nil {
		t.Fatalf("sqlstore.New(): %v", err)
	}
	defer container.Close()
	dev, err := container.GetFirstDevice(context.Background())
	if err != nil {
		t.Fatalf("GetFirstDevice(): %v", err)
	}
	ownPN := watypes.NewJID("14155550100", watypes.DefaultUserServer)
	dev.ID = &ownPN
	dev.LIDs = &groupTestLIDs{}
	dev.Contacts = &groupTestContacts{}
	cli := whatsmeow.NewClient(dev, waLog.Noop)

	bridge := &Bridge{
		store:                     store,
		logger:                    zerolog.Nop(),
		connected:                 true,
		client:                    cli,
		recentlyLeftGroups:        make(map[string]time.Time),
		groupSyncTasks:            make(map[chan struct{}]struct{}),
		groupEnrichInFlight:       make(map[string]uint64),
		groupEnrichPendingRefresh: make(map[string]groupPendingRefresh),
		groupEnrichCooldownUntil:  make(map[string]time.Time),
		groupRevision:             make(map[string]uint64),
		joinedGroupsCache:         make(map[string]joinedGroupCacheEntry),
		emptyParticipantsSynced:   make(map[string]bool),
		emptyParticipantsAttempts: make(map[string]int),
		v2GroupSyncedGen:          make(map[string]uint64),
		v2GroupEmitSeq:            make(map[string]uint64),
		v2GroupLastSuccessSeq:     make(map[string]uint64),
		v2GroupNeedsEmit:          make(map[string]bool),
	}
	t.Cleanup(func() {
		bridge.mu.Lock()
		bridge.closed = true
		bridge.stopGroupSyncLocked()
		pending := bridge.snapshotGroupSyncTasks()
		bridge.mu.Unlock()
		waitGroupSyncTasks(pending)
	})

	alice := watypes.NewJID("14155550101", watypes.DefaultUserServer)
	bob := watypes.NewJID("14155550102", watypes.DefaultUserServer)
	bobLID := watypes.NewJID("14155550192", watypes.HiddenUserServer)
	carol := watypes.NewJID("14155550103", watypes.DefaultUserServer)
	dana := watypes.NewJID("14155550104", watypes.DefaultUserServer)
	danaLID := watypes.NewJID("14155550194", watypes.HiddenUserServer)

	groupLive := watypes.NewJID("120363421977423803", watypes.GroupServer)
	groupLivePreBump := watypes.NewJID("120363421977423816", watypes.GroupServer)
	groupStable := watypes.NewJID("120363421977423804", watypes.GroupServer)
	if err := bridge.upsertGroupConversation(groupLive, waConversationID(groupLive), []watypes.GroupParticipant{{JID: alice}}); err != nil {
		t.Fatalf("seed groupLive: %v", err)
	}
	if err := bridge.upsertGroupConversation(groupLivePreBump, waConversationID(groupLivePreBump), []watypes.GroupParticipant{{JID: alice}}); err != nil {
		t.Fatalf("seed groupLivePreBump: %v", err)
	}
	if err := bridge.upsertGroupConversation(groupStable, waConversationID(groupStable), nil); err != nil {
		t.Fatalf("seed groupStable: %v", err)
	}
	cli.DangerousInternals().CacheGroupInfo(&watypes.GroupInfo{
		JID:          groupLive,
		Participants: []watypes.GroupParticipant{{JID: alice, PhoneNumber: alice}},
	}, true)
	cli.DangerousInternals().CacheGroupInfo(&watypes.GroupInfo{
		JID:          groupLivePreBump,
		Participants: []watypes.GroupParticipant{{JID: alice, PhoneNumber: alice}},
	}, true)

	bulkStarted := make(chan struct{})
	releaseBulk := make(chan struct{})
	getJoinedGroups = func(_ *whatsmeow.Client, _ context.Context) ([]*watypes.GroupInfo, error) {
		close(bulkStarted)
		<-releaseBulk
		return []*watypes.GroupInfo{
			{
				JID:          groupLive,
				GroupName:    watypes.GroupName{Name: "Stale Bulk Live Group"},
				Participants: []watypes.GroupParticipant{{JID: alice, PhoneNumber: alice}, {JID: bob, PhoneNumber: bob, LID: bobLID}},
			},
			{
				JID:          groupLivePreBump,
				GroupName:    watypes.GroupName{Name: "Stale Bulk Pre-Bump"},
				Participants: []watypes.GroupParticipant{{JID: alice, PhoneNumber: alice}, {JID: bob, PhoneNumber: bob}},
			},
			{
				JID:          groupStable,
				GroupName:    watypes.GroupName{Name: "Stable Group"},
				Participants: []watypes.GroupParticipant{{JID: dana, PhoneNumber: dana, LID: danaLID}},
			},
		}, nil
	}
	// Stub per-group follow-up to return full live roster only if triggered after live Join.
	getGroupInfo = func(_ *whatsmeow.Client, _ context.Context, jid watypes.JID) (*watypes.GroupInfo, error) {
		return &watypes.GroupInfo{
			JID:          jid,
			GroupName:    watypes.GroupName{Name: "Updated Live Group"},
			Participants: []watypes.GroupParticipant{{JID: alice}, {JID: carol}},
		}, nil
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		bridge.reconcileStoredGroupChats()
	}()
	<-bulkStarted

	// Live join adds Carol to whatsmeow's internal group cache on both groups:
	// groupLive ALSO bumps groupRevision, whereas groupLivePreBump models the
	// 2a->2b race before handleGroupInfo bumps groupRevision.
	cli.DangerousInternals().UpdateGroupParticipantCache(&waevents.GroupInfo{
		JID:  groupLive,
		Join: []watypes.JID{carol},
	})
	cli.DangerousInternals().UpdateGroupParticipantCache(&waevents.GroupInfo{
		JID:  groupLivePreBump,
		Join: []watypes.JID{carol},
	})
	bridge.invalidateGroupCacheAndBumpRevision(waConversationID(groupLive))

	close(releaseBulk)
	wg.Wait()

	for _, g := range []watypes.JID{groupLive, groupLivePreBump} {
		cached, cacheErr := cli.DangerousInternals().GetCachedGroupData(context.Background(), g)
		if cacheErr != nil {
			t.Fatalf("GetCachedGroupData(%s): %v", g, cacheErr)
		}
		hasCarol := false
		for _, member := range cached.Members {
			if member == carol {
				hasCarol = true
				break
			}
		}
		if !hasCarol {
			t.Fatalf("stale bulk snapshot overwrote live Carol join in whatsmeow cache for %s: members=%+v", g, cached.Members)
		}
	}

	// Non-stale groupStable persisted its metadata and LID mapping cleanly without polluting whatsmeow cache.
	if gotLID, lidErr := cli.Store.LIDs.GetLIDForPN(context.Background(), dana); lidErr != nil || gotLID != danaLID {
		t.Fatalf("groupStable LID mapping = (%v, %v), want %v", gotLID, lidErr, danaLID)
	}
	if staleLID, _ := cli.Store.LIDs.GetLIDForPN(context.Background(), bob); !staleLID.IsEmpty() {
		t.Fatalf("stale groupLive LID mapping should be skipped, got %v", staleLID)
	}
	convoStable, _ := store.GetConversation(waConversationID(groupStable))
	if convoStable == nil || convoStable.Name != "Stable Group" {
		t.Fatalf("groupStable convo = %+v, want Stable Group", convoStable)
	}
}

func TestBulk429ArmsTimerForAlreadyQueuedForcedRefreshAndFinalPassPreservesPending(t *testing.T) {
	stubGroupTestSeams(t)
	groupEnrichCooldown = 35 * time.Millisecond

	// Part A: Active lookup holds in-flight; forced refresh queues (no timer yet); bulk 429 must arm retry timer.
	bridgeA, storeA := newGroupTestBridge(t, "14155550100")
	groupA := watypes.NewJID("120363421977423805", watypes.GroupServer)
	convA := waConversationID(groupA)
	if err := bridgeA.upsertGroupConversation(groupA, convA, nil); err != nil {
		t.Fatalf("seed groupA: %v", err)
	}

	rpc1Entered := make(chan struct{})
	rpc1Release := make(chan struct{})
	var callsA atomic.Int32
	getGroupInfo = func(_ *whatsmeow.Client, _ context.Context, jid watypes.JID) (*watypes.GroupInfo, error) {
		n := callsA.Add(1)
		if n == 1 {
			close(rpc1Entered)
			<-rpc1Release
			return &watypes.GroupInfo{JID: jid, GroupName: watypes.GroupName{Name: "Initial Stale"}}, nil
		}
		return &watypes.GroupInfo{JID: jid, GroupName: watypes.GroupName{Name: "Forced After Bulk 429"}}, nil
	}
	getJoinedGroups = func(_ *whatsmeow.Client, _ context.Context) ([]*watypes.GroupInfo, error) {
		return nil, whatsmeow.ErrIQRateOverLimit
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		bridgeA.enrichGroupConversation(groupA)
	}()
	<-rpc1Entered

	// Queue forced refresh while lookup 1 is active (pending map populated, retryDelay==0).
	bridgeA.spawnGroupEnrich(groupA, true, true)
	waitGroupSyncCondition(t, "forced refresh queued behind in-flight lookup", func() bool {
		return bridgeA.hasPendingGroupRefresh(convA)
	})

	// Bulk lookup hits 429 BEFORE lookup 1 releases -> records global 429 and must arm retry timer.
	bridgeA.reconcileStoredGroupChats()
	close(rpc1Release)
	wg.Wait()

	waitGroupSyncCondition(t, "queued forced refresh executed after bulk 429 timer", func() bool {
		c, _ := storeA.GetConversation(convA)
		return c != nil && c.Name == "Forced After Bulk 429"
	})

	// Part B: Reaching maxFollowUpPasses (4) must leave pass-5 queued pending refresh intact for timer rather than popping and dropping it.
	bridgeB, storeB := newGroupTestBridge(t, "14155550100")
	groupB := watypes.NewJID("120363421977423806", watypes.GroupServer)
	convB := waConversationID(groupB)
	if err := bridgeB.upsertGroupConversation(groupB, convB, nil); err != nil {
		t.Fatalf("seed groupB: %v", err)
	}

	var callsB atomic.Int32
	passGate := make(chan struct{})
	getGroupInfo = func(_ *whatsmeow.Client, _ context.Context, jid watypes.JID) (*watypes.GroupInfo, error) {
		n := callsB.Add(1)
		if n <= 4 {
			bridgeB.spawnGroupEnrich(jid, true, true)
			waitGroupSyncCondition(t, fmt.Sprintf("pass %d queued next forced refresh", n), func() bool {
				return bridgeB.hasPendingGroupRefresh(convB)
			})
			<-passGate
		}
		return &watypes.GroupInfo{JID: jid, GroupName: watypes.GroupName{Name: fmt.Sprintf("Pass-%d", n)}}, nil
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		bridgeB.enrichGroupConversationWithOptions(groupB, true, true)
	}()
	for i := 1; i <= 4; i++ {
		passGate <- struct{}{}
	}
	wg.Wait()
	waitPendingGroupTasks(bridgeB)

	waitGroupSyncCondition(t, "5th queued forced refresh beyond maxFollowUpPasses ran via timer", func() bool {
		c, _ := storeB.GetConversation(convB)
		return c != nil && c.Name == "Pass-5" && callsB.Load() >= 5
	})
}

func TestRPCRevisionAndBackoffCheckedAtomicallyWithDispatchClaim(t *testing.T) {
	stubGroupTestSeams(t)
	bridge, store := newGroupTestBridge(t, "14155550100")
	groupEnrichMinSpacing = 50 * time.Millisecond
	groupEnrichCooldown = 1 * time.Hour

	groupA := watypes.NewJID("120363421977423807", watypes.GroupServer)
	groupB := watypes.NewJID("120363421977423808", watypes.GroupServer)
	convB := waConversationID(groupB)
	if err := bridge.upsertGroupConversation(groupA, waConversationID(groupA), nil); err != nil {
		t.Fatalf("seed groupA: %v", err)
	}
	if err := bridge.upsertGroupConversation(groupB, convB, nil); err != nil {
		t.Fatalf("seed groupB: %v", err)
	}

	// Subtest 1: Bulk reconcile bumps revision during spacing wait; claimBulkGroupRPCDispatch captures
	// the post-wait revision atomically with dispatch claim so the bulk response is NOT falsely discarded as stale.
	realWait := waitGroupEnrichSpacing
	spacingEntered := make(chan struct{})
	releaseSpacing := make(chan struct{})
	var waiterOnce sync.Once
	waitGroupEnrichSpacing = func(waitCtx context.Context, wait time.Duration, blockedCh <-chan struct{}) bool {
		waiterOnce.Do(func() {
			close(spacingEntered)
			<-releaseSpacing
		})
		return realWait(waitCtx, 1*time.Millisecond, blockedCh)
	}

	getGroupInfo = func(_ *whatsmeow.Client, _ context.Context, jid watypes.JID) (*watypes.GroupInfo, error) {
		return &watypes.GroupInfo{JID: jid, GroupName: watypes.GroupName{Name: "Group A Done"}}, nil
	}
	getJoinedGroups = func(_ *whatsmeow.Client, _ context.Context) ([]*watypes.GroupInfo, error) {
		return []*watypes.GroupInfo{{
			JID:       groupB,
			GroupName: watypes.GroupName{Name: "Post-Wait Bulk B"},
			Participants: []watypes.GroupParticipant{
				{JID: watypes.NewJID("14155550101", watypes.DefaultUserServer), DisplayName: "Alice"},
			},
		}}, nil
	}

	// Set groupEnrichLastDispatchAt via groupA so reconcile must wait in spacing.
	bridge.enrichGroupConversation(groupA)

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		bridge.reconcileStoredGroupChats()
	}()
	<-spacingEntered

	// Bump groupB revision during spacing wait before dispatch claim runs.
	bridge.invalidateGroupCacheAndBumpRevision(convB)
	close(releaseSpacing)
	wg.Wait()

	got, _ := store.GetConversation(convB)
	if got == nil || got.Name != "Post-Wait Bulk B" {
		t.Fatalf("groupB = %+v, want Post-Wait Bulk B (post-wait revision must be captured at claim)", got)
	}

	// Subtest 2: If a 429 is recorded right as spacing wait ends, claimGroupRPCDispatchWithState rejects
	// dispatch under the slot lock instead of launching getGroupInfo during backoff.
	bridge2, _ := newGroupTestBridge(t, "14155550100")
	tok, ok := bridge2.admitGroupSyncToken()
	if !ok {
		t.Fatal("admitGroupSyncToken failed")
	}
	bridge2.recordGroupRateLimitBackoffForToken(tok)
	if _, claimed := bridge2.claimGroupRPCDispatchForGroup(tok, convB); claimed {
		t.Fatal("expected claimGroupRPCDispatchForGroup=false while global 429 backoff active")
	}
}

func TestCanceledTokenBlockedFromCacheInsertionAndCooldownUnderLock(t *testing.T) {
	stubGroupTestSeams(t)
	bridge, _ := newGroupTestBridge(t, "14155550100")
	groupEnrichCooldown = 1 * time.Hour

	groupCacheTest := watypes.NewJID("120363421977423809", watypes.GroupServer)
	group429Test := watypes.NewJID("120363421977423810", watypes.GroupServer)
	convCache := waConversationID(groupCacheTest)
	conv429 := waConversationID(group429Test)
	if err := bridge.upsertGroupConversation(groupCacheTest, convCache, nil); err != nil {
		t.Fatalf("seed groupCacheTest: %v", err)
	}
	if err := bridge.upsertGroupConversation(group429Test, conv429, nil); err != nil {
		t.Fatalf("seed group429Test: %v", err)
	}

	tok, ok := bridge.admitGroupSyncToken()
	if !ok {
		t.Fatal("admitGroupSyncToken failed")
	}

	rpcEntered := make(chan struct{})
	releaseRPC := make(chan struct{})
	getGroupInfo = func(_ *whatsmeow.Client, _ context.Context, jid watypes.JID) (*watypes.GroupInfo, error) {
		close(rpcEntered)
		<-releaseRPC
		return nil, whatsmeow.ErrIQRateOverLimit
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		bridge.enrichGroupConversationForToken(tok, group429Test, true, false)
	}()
	<-rpcEntered

	// Simulate disconnect canceling sync context without incrementing clientGeneration.
	bridge.mu.Lock()
	bridge.stopGroupSyncLocked()
	bridge.mu.Unlock()
	close(releaseRPC)
	wg.Wait()

	// Directly invoke cache insertion with canceled token on same generation: must be rejected under lock.
	accepted := bridge.cacheJoinedGroupsForTokenRev([]*watypes.GroupInfo{{
		JID:       groupCacheTest,
		GroupName: watypes.GroupName{Name: "Should Not Cache"},
	}}, &tok, tok.gen, nil, false)
	if len(accepted) != 0 || bridge.cachedJoinedGroupForGen(convCache, tok.gen) != nil {
		t.Fatalf("expected canceled token cache insert to be fenced under lock, accepted=%+v", accepted)
	}

	bridge.groupEnrichMu.Lock()
	hasCooldown := !bridge.groupEnrichCooldownUntil[conv429].IsZero()
	globallyBlocked := !bridge.groupEnrichBlockedUntil.IsZero()
	bridge.groupEnrichMu.Unlock()
	if hasCooldown || globallyBlocked {
		t.Fatalf("expected canceled token cooldown/429 stamping to be fenced: cooldown=%v blocked=%v", hasCooldown, globallyBlocked)
	}
}

func TestOrdinaryLookupCoalescesWithBulkLookupStartedDuringSpacingWait(t *testing.T) {
	stubGroupTestSeams(t)
	bridge, store := newGroupTestBridge(t, "14155550100")
	groupEnrichMinSpacing = 50 * time.Millisecond

	groupA := watypes.NewJID("120363421977423811", watypes.GroupServer)
	groupB := watypes.NewJID("120363421977423812", watypes.GroupServer)
	convB := waConversationID(groupB)
	if err := bridge.upsertGroupConversation(groupA, waConversationID(groupA), nil); err != nil {
		t.Fatalf("seed groupA: %v", err)
	}
	if err := bridge.upsertGroupConversation(groupB, convB, nil); err != nil {
		t.Fatalf("seed groupB: %v", err)
	}

	realWait := waitGroupEnrichSpacing
	spacingEntered := make(chan struct{})
	releaseSpacing := make(chan struct{})
	var bWaitOnce sync.Once
	waitGroupEnrichSpacing = func(waitCtx context.Context, wait time.Duration, blockedCh <-chan struct{}) bool {
		bWaitOnce.Do(func() {
			close(spacingEntered)
			<-releaseSpacing
		})
		return realWait(waitCtx, 1*time.Millisecond, blockedCh)
	}

	var bInfoCalls atomic.Int32
	getGroupInfo = func(_ *whatsmeow.Client, _ context.Context, jid watypes.JID) (*watypes.GroupInfo, error) {
		if jid == groupB {
			bInfoCalls.Add(1)
		}
		return &watypes.GroupInfo{JID: jid, GroupName: watypes.GroupName{Name: "Per-Group Name"}}, nil
	}
	getJoinedGroups = func(_ *whatsmeow.Client, _ context.Context) ([]*watypes.GroupInfo, error) {
		return []*watypes.GroupInfo{{
			JID:       groupB,
			GroupName: watypes.GroupName{Name: "Bulk Coalesced B"},
			Participants: []watypes.GroupParticipant{
				{JID: watypes.NewJID("14155550101", watypes.DefaultUserServer), DisplayName: "Alice"},
			},
		}}, nil
	}

	// Consume slot with groupA so groupB must wait for spacing.
	bridge.enrichGroupConversation(groupA)

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		bridge.enrichGroupConversation(groupB)
	}()
	<-spacingEntered

	// While groupB sits in spacing wait, start bulk lookup in-flight and let groupB wake to coalesce.
	bridge.beginBulkGroupLookup()
	close(releaseSpacing)
	time.Sleep(25 * time.Millisecond)

	tok, _ := bridge.admitGroupSyncToken()
	accepted := bridge.cacheJoinedGroupsForTokenRev([]*watypes.GroupInfo{{
		JID:       groupB,
		GroupName: watypes.GroupName{Name: "Bulk Coalesced B"},
		Participants: []watypes.GroupParticipant{
			{JID: watypes.NewJID("14155550101", watypes.DefaultUserServer), DisplayName: "Alice"},
		},
	}}, &tok, tok.gen, nil, true)
	_ = accepted
	bridge.endBulkGroupLookup()
	wg.Wait()

	if got := bInfoCalls.Load(); got != 0 {
		t.Fatalf("getGroupInfo(groupB) = %d, want 0 (should coalesce behind bulk lookup started during spacing wait)", got)
	}
	convo, _ := store.GetConversation(convB)
	if convo == nil || convo.Name != "Bulk Coalesced B" {
		t.Fatalf("groupB = %+v, want Bulk Coalesced B", convo)
	}
}

func TestCachedIncompleteRosterReplayInReconcileAndHistoryDoesNotExhaustRetries(t *testing.T) {
	stubGroupTestSeams(t)
	bridge, store := newGroupTestBridge(t, "14155550100")

	groupJID := watypes.NewJID("120363421977423813", watypes.GroupServer)
	convID := waConversationID(groupJID)
	if err := bridge.upsertGroupConversation(groupJID, convID, nil); err != nil {
		t.Fatalf("seed group: %v", err)
	}

	getJoinedGroups = func(_ *whatsmeow.Client, _ context.Context) ([]*watypes.GroupInfo, error) {
		return []*watypes.GroupInfo{{
			JID:              groupJID,
			GroupName:        watypes.GroupName{Name: "Named Partial Roster"},
			ParticipantCount: 4,
			Participants:     nil,
		}}, nil
	}
	var rpcCalls atomic.Int32
	getGroupInfo = func(_ *whatsmeow.Client, _ context.Context, jid watypes.JID) (*watypes.GroupInfo, error) {
		n := rpcCalls.Add(1)
		if n == 1 {
			return &watypes.GroupInfo{
				JID:       jid,
				GroupName: watypes.GroupName{Name: "Named Partial Roster"},
				Participants: []watypes.GroupParticipant{
					{JID: watypes.NewJID("14155550101", watypes.DefaultUserServer), DisplayName: "Alice"},
				},
			}, nil
		}
		return &watypes.GroupInfo{JID: jid, GroupName: watypes.GroupName{Name: "Named Partial Roster"}}, nil
	}

	// First bulk sync records 1 live empty-participant attempt (threshold is 2).
	bridge.reconcileStoredGroupChats()
	// Second reconcile within cooldown replays cached entry (reuse == true): must NOT burn attempt 2.
	bridge.reconcileStoredGroupChats()
	// HistorySync also replays cachedJoinedGroupEntryForGen: must NOT burn attempt 2 either.
	bridge.handleHistorySync(&waevents.HistorySync{
		Data: &waHistorySync.HistorySync{
			Conversations: []*waHistorySync.Conversation{{
				ID:   proto.String(groupJID.String()),
				Name: proto.String("Named Partial Roster"),
				Messages: []*waHistorySync.HistorySyncMsg{{
					Message: &waWeb.WebMessageInfo{
						Key: &waCommon.MessageKey{
							RemoteJID:   proto.String(groupJID.String()),
							ID:          proto.String("hist-replay-1"),
							Participant: proto.String("14155550101@s.whatsapp.net"),
						},
						MessageTimestamp: proto.Uint64(1_700_000_300),
						Message:          &waE2E.Message{Conversation: proto.String("hi")},
					},
				}},
			}},
		},
	})

	if bridge.hasEmptyParticipantsSynced(convID) {
		t.Fatal("cached replay exhausted empty-participant retry budget prematurely")
	}

	// Clear reconcile/enrich cooldown so explicit enrich fetches real full roster via RPC.
	bridge.groupEnrichMu.Lock()
	delete(bridge.groupEnrichCooldownUntil, convID)
	bridge.groupEnrichMu.Unlock()
	bridge.enrichGroupConversation(groupJID)

	if got := rpcCalls.Load(); got != 1 {
		t.Fatalf("getGroupInfo calls = %d, want 1", got)
	}
	convo, _ := store.GetConversation(convID)
	if convo == nil || convo.Participants == "[]" {
		t.Fatalf("expected populated participants after retry, got %+v", convo)
	}
}

func TestIngressObserverCallingCloseAndUnpairFromGroupSyncDoesNotDeadlock(t *testing.T) {
	stubGroupTestSeams(t)
	origLogout := logoutClient
	origDelete := deleteClientStore
	t.Cleanup(func() {
		logoutClient = origLogout
		deleteClientStore = origDelete
	})
	logoutClient = func(_ context.Context, _ *whatsmeow.Client) error { return nil }
	deleteClientStore = func(_ context.Context, _ *whatsmeow.Client) error { return nil }

	for _, action := range []string{"close", "unpair"} {
		t.Run(action, func(t *testing.T) {
			bridge := newPairedBridgeForUnpairTest(t)
			own := watypes.NewJID("14155550100", watypes.DefaultUserServer)
			store, err := db.New(":memory:")
			if err != nil {
				t.Fatalf("db.New(): %v", err)
			}
			t.Cleanup(func() { _ = store.Close() })
			bridge.mu.Lock()
			bridge.client.Store.ID = &own
			bridge.store = store
			bridge.connected = true
			bridge.mu.Unlock()

			groupJID := watypes.NewJID("120363421977423814", watypes.GroupServer)
			if err := bridge.upsertGroupConversation(groupJID, waConversationID(groupJID), nil); err != nil {
				t.Fatalf("seed group: %v", err)
			}

			done := make(chan struct{})
			var once sync.Once
			unsub := bridge.ObserveIngress(func(frame IngressFrame) error {
				var env whatsappConversationIngressEnvelope
				if err := json.Unmarshal(frame.Payload, &env); err == nil && env.Kind == "conversation" {
					once.Do(func() {
						if action == "unpair" {
							if err := bridge.Unpair(); err != nil {
								t.Errorf("Unpair() inside emitIngress returned error: %v", err)
							}
						} else {
							if err := bridge.Close(); err != nil {
								t.Errorf("Close() inside emitIngress returned error: %v", err)
							}
						}
						close(done)
					})
				}
				return nil
			}, true)
			defer unsub()

			getGroupInfo = func(_ *whatsmeow.Client, _ context.Context, jid watypes.JID) (*watypes.GroupInfo, error) {
				return &watypes.GroupInfo{JID: jid, GroupName: watypes.GroupName{Name: "Async Ingress Group"}}, nil
			}
			getJoinedGroups = func(_ *whatsmeow.Client, _ context.Context) ([]*watypes.GroupInfo, error) {
				return []*watypes.GroupInfo{{
					JID:       groupJID,
					GroupName: watypes.GroupName{Name: "Async Reconcile Group"},
				}}, nil
			}
			if action == "unpair" {
				bridge.spawnReconcileStoredGroupChats()
			} else {
				bridge.spawnGroupEnrich(groupJID, true, true)
			}

			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Fatalf("emitIngress callback calling %s deadlocked", action)
			}
		})
	}
}

func TestHistorySyncPromotesOverExplicitlyMarkedDerivedGroupTitle(t *testing.T) {
	stubGroupTestSeams(t)
	bridge, store := newGroupTestBridge(t, "14155550100")

	groupJID := watypes.NewJID("120363421977423815", watypes.GroupServer)
	convID := waConversationID(groupJID)
	bridge.handleJoinedGroup(&waevents.JoinedGroup{
		GroupInfo: watypes.GroupInfo{
			JID: groupJID,
			Participants: []watypes.GroupParticipant{
				{JID: watypes.NewJID("14155550101", watypes.DefaultUserServer), DisplayName: "Alice"},
				{JID: watypes.NewJID("14155550102", watypes.DefaultUserServer), DisplayName: "Bob"},
			},
		},
	})

	stateBefore, _ := store.GetConversationSubjectState(convID)
	convoBefore, _ := store.GetConversation(convID)
	if convoBefore == nil || convoBefore.Name != "Alice & Bob" || stateBefore != "derived" {
		t.Fatalf("before = (%+v, state=%q), want Name=%q state=derived", convoBefore, stateBefore, "Alice & Bob")
	}

	if !bridge.applyHistorySyncConversationMetadata(groupJID.String(), "Historic Hiking Group", "", true) {
		t.Fatal("expected applyHistorySyncConversationMetadata to return changed=true")
	}

	stateAfter, _ := store.GetConversationSubjectState(convID)
	convoAfter, _ := store.GetConversation(convID)
	if convoAfter == nil || convoAfter.Name != "Historic Hiking Group" || stateAfter != "history" {
		t.Fatalf("after = (%+v, state=%q), want Name=%q state=history", convoAfter, stateAfter, "Historic Hiking Group")
	}
}

func TestUnpairedGenerationDropsPendingGroupIngressBeforeReplacementObserver(t *testing.T) {
	stubGroupTestSeams(t)
	origLogout := logoutClient
	origDelete := deleteClientStore
	t.Cleanup(func() {
		logoutClient = origLogout
		deleteClientStore = origDelete
	})
	logoutClient = func(_ context.Context, _ *whatsmeow.Client) error { return nil }
	deleteClientStore = func(_ context.Context, _ *whatsmeow.Client) error { return nil }

	bridge := newPairedBridgeForUnpairTest(t)
	own := watypes.NewJID("14155550100", watypes.DefaultUserServer)
	store, err := db.New(":memory:")
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	bridge.mu.Lock()
	bridge.client.Store.ID = &own
	bridge.store = store
	bridge.connected = true
	bridge.mu.Unlock()

	groupJID := watypes.NewJID("120363421977423817", watypes.GroupServer)
	if err := bridge.upsertGroupConversation(groupJID, waConversationID(groupJID), nil); err != nil {
		t.Fatalf("seed group: %v", err)
	}

	var firstObsCalls atomic.Int32
	unsubFirst := bridge.ObserveIngress(func(_ IngressFrame) error {
		firstObsCalls.Add(1)
		return nil
	}, true)

	token, ok := bridge.admitGroupSyncToken()
	if !ok {
		t.Fatal("admitGroupSyncToken failed")
	}
	getJoinedGroups = func(_ *whatsmeow.Client, _ context.Context) ([]*watypes.GroupInfo, error) {
		return []*watypes.GroupInfo{{
			JID:       groupJID,
			GroupName: watypes.GroupName{Name: "Account A Stale Title"},
		}}, nil
	}
	_, pendingFrames, _ := bridge.reconcileStoredGroupChatsPhase(token)
	if len(pendingFrames) != 1 {
		t.Fatalf("pendingFrames = %d, want 1", len(pendingFrames))
	}

	// Simulate Unpair() completing after worker built pendingFrames and released finishGroupSync(done),
	// followed by installing a replacement observer on the new generation.
	if err := bridge.Unpair(); err != nil {
		t.Fatalf("Unpair(): %v", err)
	}
	unsubFirst()

	var replacementObsCalls atomic.Int32
	unsubReplacement := bridge.ObserveIngress(func(_ IngressFrame) error {
		replacementObsCalls.Add(1)
		return nil
	}, true)
	defer unsubReplacement()

	bridge.deliverGroupConversationIngressFrames(pendingFrames)

	if firstObsCalls.Load() != 0 || replacementObsCalls.Load() != 0 {
		t.Fatalf("stale generation leaked frames: first=%d replacement=%d", firstObsCalls.Load(), replacementObsCalls.Load())
	}
}

func TestFailedV2AppendReEmitsOnCachedReconcileEvenWhenEvictedFromCache(t *testing.T) {
	stubGroupTestSeams(t)
	bridge, store := newGroupTestBridge(t, "14155550100")

	groupJID := watypes.NewJID("120363421977423818", watypes.GroupServer)
	convID := waConversationID(groupJID)
	if err := bridge.upsertGroupConversation(groupJID, "Old Name", []watypes.GroupParticipant{
		{JID: watypes.NewJID("14155550101", watypes.DefaultUserServer), DisplayName: "Alice"},
	}); err != nil {
		t.Fatalf("seed group: %v", err)
	}

	var failNext atomic.Bool
	var mu sync.Mutex
	var emitted []whatsappConversationIngressEnvelope
	unsub := bridge.ObserveIngress(func(frame IngressFrame) error {
		if failNext.Swap(false) {
			return errors.New("transient v2 append failure")
		}
		var env whatsappConversationIngressEnvelope
		if err := json.Unmarshal(frame.Payload, &env); err == nil && env.Kind == "conversation" {
			mu.Lock()
			emitted = append(emitted, env)
			mu.Unlock()
		}
		return nil
	}, true)
	defer unsub()

	var bulkCalls atomic.Int32
	var infoCalls atomic.Int32
	getJoinedGroups = func(_ *whatsmeow.Client, _ context.Context) ([]*watypes.GroupInfo, error) {
		bulkCalls.Add(1)
		return []*watypes.GroupInfo{{
			JID:       groupJID,
			GroupName: watypes.GroupName{Name: "Old Name"},
			Participants: []watypes.GroupParticipant{
				{JID: watypes.NewJID("14155550101", watypes.DefaultUserServer), DisplayName: "Alice"},
			},
		}}, nil
	}
	getGroupInfo = func(_ *whatsmeow.Client, _ context.Context, _ watypes.JID) (*watypes.GroupInfo, error) {
		infoCalls.Add(1)
		return nil, errors.New("unexpected fallback RPC")
	}

	// Step 1: Initial reconcile populates joinedGroupsCache (cooldown active) and emits initial v2 frame.
	bridge.reconcileStoredGroupChats()

	// Step 2: Live rename evicts group from joinedGroupsCache while emitIngress fails transiently.
	failNext.Store(true)
	bridge.handleGroupInfo(&waevents.GroupInfo{
		JID:  groupJID,
		Name: &watypes.GroupName{Name: "Evicted Live Rename"},
	})
	convo, _ := store.GetConversation(convID)
	if convo == nil || convo.Name != "Evicted Live Rename" {
		t.Fatalf("legacy store = %+v, want Evicted Live Rename", convo)
	}

	// Step 3: Next reconcile reuses the still-fresh bulk snapshot (group missing from joinedByID!).
	// v2 must still receive "Evicted Live Rename" immediately with zero additional RPCs.
	bridge.reconcileStoredGroupChats()

	mu.Lock()
	defer mu.Unlock()
	if len(emitted) != 2 || emitted[1].Title != "Evicted Live Rename" {
		t.Fatalf("emitted = %+v, want 2 frames with Evicted Live Rename recovered from v2GroupNeedsEmit", emitted)
	}
	if bulkCalls.Load() != 1 || infoCalls.Load() != 0 {
		t.Fatalf("RPC counts = (bulk=%d, info=%d), want (1, 0)", bulkCalls.Load(), infoCalls.Load())
	}
}

func TestDispatchSpacingSamplesTimeUnderLockAfterContention(t *testing.T) {
	stubGroupTestSeams(t)
	bridge, _ := newGroupTestBridge(t, "14155550100")
	groupEnrichMinSpacing = 60 * time.Millisecond

	tok, ok := bridge.admitGroupSyncToken()
	if !ok {
		t.Fatal("admitGroupSyncToken failed")
	}

	// Hold groupEnrichMu longer than groupEnrichMinSpacing while caller 1 enters claimGroupRPCDispatch.
	// If claimGroupRPCDispatch sampled now before locking, caller 1 would record an already-expired
	// timestamp and caller 2 would dispatch immediately after caller 1 with ~0ms spacing.
	type claimResult struct {
		ok bool
		at time.Time
	}
	caller1Entered := make(chan struct{})
	caller1Done := make(chan claimResult, 1)
	bridge.groupEnrichMu.Lock()
	go func() {
		close(caller1Entered)
		resOK := bridge.claimGroupRPCDispatch(tok)
		caller1Done <- claimResult{ok: resOK, at: time.Now()}
	}()
	select {
	case <-caller1Entered:
	case <-time.After(2 * time.Second):
		bridge.groupEnrichMu.Unlock()
		t.Fatal("timed out waiting for caller 1 goroutine to start")
	}
	time.Sleep(80 * time.Millisecond)
	bridge.groupEnrichMu.Unlock()

	var caller1Res claimResult
	select {
	case caller1Res = <-caller1Done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for caller 1 claimGroupRPCDispatch")
	}
	if !caller1Res.ok {
		t.Fatal("caller 1 claimGroupRPCDispatch failed")
	}
	caller1At := caller1Res.at
	if !bridge.claimGroupRPCDispatch(tok) {
		t.Fatal("caller 2 claimGroupRPCDispatch failed")
	}
	caller2At := time.Now()

	if gap := caller2At.Sub(caller1At); gap < groupEnrichMinSpacing-10*time.Millisecond {
		t.Fatalf("caller2 - caller1 dispatch gap = %v, want >= ~%v", gap, groupEnrichMinSpacing)
	}
}

func TestReconcileDeliversReadyBulkV2UpdatesBeforeSerialFallbackLookups(t *testing.T) {
	stubGroupTestSeams(t)
	bridge, _ := newGroupTestBridge(t, "14155550100")

	groupBulk := watypes.NewJID("120363421977423819", watypes.GroupServer)
	groupFallback := watypes.NewJID("120363421977423820", watypes.GroupServer)
	if err := bridge.upsertGroupConversation(groupBulk, waConversationID(groupBulk), nil); err != nil {
		t.Fatalf("seed groupBulk: %v", err)
	}
	if err := bridge.upsertGroupConversation(groupFallback, waConversationID(groupFallback), nil); err != nil {
		t.Fatalf("seed groupFallback: %v", err)
	}

	bulkReadyDelivered := make(chan string, 2)
	fallbackEntered := make(chan struct{})
	releaseFallback := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-releaseFallback:
		default:
			close(releaseFallback)
		}
	})

	unsub := bridge.ObserveIngress(func(frame IngressFrame) error {
		var env whatsappConversationIngressEnvelope
		if err := json.Unmarshal(frame.Payload, &env); err == nil && env.Kind == "conversation" {
			bulkReadyDelivered <- env.Title
		}
		return nil
	}, true)
	defer unsub()

	getJoinedGroups = func(_ *whatsmeow.Client, _ context.Context) ([]*watypes.GroupInfo, error) {
		return []*watypes.GroupInfo{{
			JID:       groupBulk,
			GroupName: watypes.GroupName{Name: "Ready Bulk Title"},
			Participants: []watypes.GroupParticipant{
				{JID: watypes.NewJID("14155550101", watypes.DefaultUserServer), DisplayName: "Alice"},
			},
		}}, nil
	}
	getGroupInfo = func(_ *whatsmeow.Client, _ context.Context, jid watypes.JID) (*watypes.GroupInfo, error) {
		close(fallbackEntered)
		<-releaseFallback
		return &watypes.GroupInfo{
			JID:       jid,
			GroupName: watypes.GroupName{Name: "Slow Fallback Title"},
		}, nil
	}

	bridge.spawnReconcileStoredGroupChats()

	// Ready bulk group update must reach v2 while fallback GetGroupInfo is still blocked.
	select {
	case got := <-bulkReadyDelivered:
		if got != "Ready Bulk Title" {
			t.Fatalf("first delivered frame title = %q, want %q", got, "Ready Bulk Title")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for ready bulk v2 frame before fallback RPC completed")
	}

	select {
	case <-fallbackEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for fallback GetGroupInfo to start")
	}
	close(releaseFallback)

	select {
	case got := <-bulkReadyDelivered:
		if got != "Slow Fallback Title" {
			t.Fatalf("second delivered frame title = %q, want %q", got, "Slow Fallback Title")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for fallback v2 frame")
	}
}

func TestSameGenObserverDetachMarksPendingV2RetryAcrossReconnect(t *testing.T) {
	stubGroupTestSeams(t)

	for _, immediateSwap := range []bool{false, true} {
		name := "detach_before_reattach"
		if immediateSwap {
			name = "swap_before_deliver"
		}
		t.Run(name, func(t *testing.T) {
			bridge, store := newGroupTestBridge(t, "14155550100")
			groupJID := watypes.NewJID("120363421977423821", watypes.GroupServer)
			convID := waConversationID(groupJID)
			if err := bridge.upsertGroupConversation(groupJID, "Old Name", []watypes.GroupParticipant{
				{JID: watypes.NewJID("14155550101", watypes.DefaultUserServer), DisplayName: "Alice"},
			}); err != nil {
				t.Fatalf("seed group: %v", err)
			}

			var bulkCalls atomic.Int32
			var infoCalls atomic.Int32
			getJoinedGroups = func(_ *whatsmeow.Client, _ context.Context) ([]*watypes.GroupInfo, error) {
				bulkCalls.Add(1)
				return []*watypes.GroupInfo{{
					JID:       groupJID,
					GroupName: watypes.GroupName{Name: "Old Name"},
					Participants: []watypes.GroupParticipant{
						{JID: watypes.NewJID("14155550101", watypes.DefaultUserServer), DisplayName: "Alice"},
					},
				}}, nil
			}
			getGroupInfo = func(_ *whatsmeow.Client, _ context.Context, _ watypes.JID) (*watypes.GroupInfo, error) {
				infoCalls.Add(1)
				return nil, errors.New("unexpected fallback RPC")
			}

			var mu sync.Mutex
			var obs1Frames, obs2Frames []whatsappConversationIngressEnvelope
			record := func(dst *[]whatsappConversationIngressEnvelope, frame IngressFrame) error {
				var env whatsappConversationIngressEnvelope
				if err := json.Unmarshal(frame.Payload, &env); err == nil && env.Kind == "conversation" {
					mu.Lock()
					*dst = append(*dst, env)
					mu.Unlock()
				}
				return nil
			}

			unsub1 := bridge.ObserveIngress(func(frame IngressFrame) error {
				return record(&obs1Frames, frame)
			}, true)

			// Step 1: Populate joinedGroupsCache and consume v2GroupSyncedGen under obs1.
			bridge.reconcileStoredGroupChats()

			// Step 2: Simulate live rename (evicting group from joinedGroupsCache) where pending frame
			// is built under obs1 before adapter retirement unregisters obs1.
			rev := bridge.invalidateGroupCacheAndBumpRevision(convID)
			changed, pendingFrame, err := bridge.upsertGroupConversationWithIngress(groupJID, "Renamed During Retire", groupUpsertOptions{
				subjectMode: subjectModeExplicit,
				expectedRev: rev,
				checkRev:    true,
				forceEmitV2: true,
			}, bridge.clientGeneration)
			if err != nil || !changed || pendingFrame == nil {
				t.Fatalf("upsert rename = (changed=%v, frame=%v, err=%v)", changed, pendingFrame != nil, err)
			}
			convo, _ := store.GetConversation(convID)
			if convo == nil || convo.Name != "Renamed During Retire" {
				t.Fatalf("legacy store = %+v, want Renamed During Retire", convo)
			}

			// Step 3: Ordinary adapter retirement unregisters obs1 on same clientGeneration.
			unsub1()
			var unsub2 func()
			if immediateSwap {
				unsub2 = bridge.ObserveIngress(func(frame IngressFrame) error {
					return record(&obs2Frames, frame)
				}, true)
			}

			// Deliver obs1's in-flight frame after retirement: must NOT call obs1 or obs2,
			// and MUST mark v2GroupNeedsEmit[convID]=true for recovery on next reconcile.
			if ok := bridge.deliverGroupConversationIngressFrames([]*groupConversationIngressFrame{pendingFrame}); !ok {
				t.Fatal("expected same-generation observer detach not to mark retired generation")
			}
			if !bridge.hasPendingV2GroupEmit(convID, bridge.clientGeneration) {
				t.Fatal("expected v2GroupNeedsEmit=true after same-generation observer detach")
			}

			mu.Lock()
			obs1CountAfterDetach := len(obs1Frames)
			obs2CountBeforeReconcile := len(obs2Frames)
			mu.Unlock()
			if obs1CountAfterDetach != 1 || obs2CountBeforeReconcile != 0 {
				t.Fatalf("unexpected delivery on detach/swap: obs1=%d obs2=%d", obs1CountAfterDetach, obs2CountBeforeReconcile)
			}

			// Step 4: New adapter attaches obs2 (if not already attached) and reconnects within bulk cache TTL.
			if !immediateSwap {
				unsub2 = bridge.ObserveIngress(func(frame IngressFrame) error {
					return record(&obs2Frames, frame)
				}, true)
			}
			defer unsub2()

			bridge.reconcileStoredGroupChats()

			mu.Lock()
			defer mu.Unlock()
			if len(obs2Frames) != 1 || obs2Frames[0].Title != "Renamed During Retire" {
				t.Fatalf("obs2Frames = %+v, want 1 recovered frame with Renamed During Retire", obs2Frames)
			}
			if bridge.hasPendingV2GroupEmit(convID, bridge.clientGeneration) {
				t.Fatal("expected v2GroupNeedsEmit cleared after obs2 received recovered frame")
			}
			if bulkCalls.Load() != 1 || infoCalls.Load() != 0 {
				t.Fatalf("RPC counts = (bulk=%d, info=%d), want (1, 0)", bulkCalls.Load(), infoCalls.Load())
			}
		})
	}
}
