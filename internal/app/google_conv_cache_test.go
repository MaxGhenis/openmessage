package app

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/mautrix-gmessages/pkg/libgm"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/events"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"
	"google.golang.org/protobuf/proto"

	"github.com/maxghenis/openmessage/internal/client"
	"github.com/maxghenis/openmessage/internal/db"
)

func testGMConversation(convID, participantID string, simNumber int32, isRCS bool) *gmproto.Conversation {
	convType := gmproto.ConversationType_SMS
	if isRCS {
		convType = gmproto.ConversationType_RCS
	}
	return &gmproto.Conversation{
		ConversationID: convID,
		Type:           convType,
		Participants: []*gmproto.Participant{
			{
				ID:         &gmproto.SmallInfo{Number: participantID},
				IsMe:       true,
				SimPayload: &gmproto.SIMPayload{Two: 1, SIMNumber: simNumber},
			},
			{
				ID: &gmproto.SmallInfo{Number: "+15559990000"},
			},
		},
	}
}

func TestGoogleConversationCacheHitMissTTLAndEviction(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	cache := &GoogleConversationCache{
		ttl:        30 * time.Second,
		maxEntries: 2,
		now:        func() time.Time { return now },
	}

	var fetches int
	fetch := func(_ context.Context, id string) (*gmproto.Conversation, error) {
		fetches++
		return testGMConversation(id, "+15550001111", 1, true), nil
	}

	// Cold miss populates cache.
	meta1, err := cache.ResolveWith(context.Background(), "conv-1", fetch)
	if err != nil {
		t.Fatalf("ResolveWith(conv-1) cold: %v", err)
	}
	if meta1.FromCache || fetches != 1 || meta1.ParticipantID != "+15550001111" || meta1.SIMPayload.GetSIMNumber() != 1 || !meta1.IsRCS {
		t.Fatalf("cold meta = %+v, fetches = %d", meta1, fetches)
	}

	// Warm hit skips fetch and returns isolated clone.
	meta2, err := cache.ResolveWith(context.Background(), "conv-1", fetch)
	if err != nil {
		t.Fatalf("ResolveWith(conv-1) warm: %v", err)
	}
	if !meta2.FromCache || fetches != 1 || meta2.SIMPayload.GetSIMNumber() != 1 {
		t.Fatalf("warm meta = %+v, fetches = %d", meta2, fetches)
	}
	meta2.SIMPayload.SIMNumber = 99
	meta3, ok := cache.Lookup("conv-1")
	if !ok || meta3.SIMPayload.GetSIMNumber() != 1 {
		t.Fatalf("mutating returned SIMPayload corrupted cache: ok=%v sim=%v", ok, meta3.SIMPayload)
	}

	// TTL expiration triggers re-fetch.
	now = now.Add(30 * time.Second)
	meta4, err := cache.ResolveWith(context.Background(), "conv-1", fetch)
	if err != nil {
		t.Fatalf("ResolveWith(conv-1) after TTL: %v", err)
	}
	if meta4.FromCache || fetches != 2 {
		t.Fatalf("expected re-fetch after TTL: fromCache=%v fetches=%d", meta4.FromCache, fetches)
	}

	// Capacity eviction drops oldest entry when maxEntries is reached.
	now = now.Add(time.Second)
	if _, err := cache.ResolveWith(context.Background(), "conv-2", fetch); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Second)
	if _, err := cache.ResolveWith(context.Background(), "conv-3", fetch); err != nil {
		t.Fatal(err)
	}
	if _, ok := cache.Lookup("conv-1"); ok {
		t.Fatal("expected conv-1 (oldest) to be evicted when maxEntries=2")
	}
	if _, ok := cache.Lookup("conv-2"); !ok {
		t.Fatal("expected conv-2 to remain cached")
	}
	if _, ok := cache.Lookup("conv-3"); !ok {
		t.Fatal("expected conv-3 to remain cached")
	}
}

func TestGoogleConversationCacheSeedAndSnapshotRules(t *testing.T) {
	cache := NewGoogleConversationCache()

	// Seed stores valid metadata and ignores partial snapshots without evicting.
	cache.Seed(testGMConversation("conv-1", "+15550001111", 1, false))
	cache.Seed(&gmproto.Conversation{ConversationID: "conv-1"})
	if meta, ok := cache.Lookup("conv-1"); !ok || meta.ParticipantID != "+15550001111" {
		t.Fatalf("Seed partial should not evict existing entry: ok=%v meta=%+v", ok, meta)
	}

	// HandleSnapshot (live DataEvent) updates valid snapshots and invalidates on partial ones.
	cache.HandleSnapshot(testGMConversation("conv-1", "+15550001111", 2, true))
	if meta, ok := cache.Lookup("conv-1"); !ok || meta.SIMPayload.GetSIMNumber() != 2 || !meta.IsRCS {
		t.Fatalf("HandleSnapshot update failed: ok=%v meta=%+v", ok, meta)
	}
	cache.HandleSnapshot(&gmproto.Conversation{ConversationID: "conv-1"})
	if _, ok := cache.Lookup("conv-1"); ok {
		t.Fatal("HandleSnapshot without routing metadata must invalidate existing entry")
	}
}

func TestGoogleConversationCacheVersionFenceBlocksStaleInflightStore(t *testing.T) {
	cache := NewGoogleConversationCache()
	inFetch := make(chan struct{})
	releaseFetch := make(chan struct{})

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _ = cache.ResolveWith(context.Background(), "conv-race", func(context.Context, string) (*gmproto.Conversation, error) {
			close(inFetch)
			<-releaseFetch
			return testGMConversation("conv-race", "+15550001111", 1, false), nil
		})
	}()

	<-inFetch
	cache.InvalidateAll()
	close(releaseFetch)
	wg.Wait()

	if _, ok := cache.Lookup("conv-race"); ok {
		t.Fatal("pre-invalidation in-flight lookup must not populate cache after InvalidateAll")
	}
}

func TestAppGoogleConversationCacheInvalidationLifecycle(t *testing.T) {
	a := testSendApp(t)
	seed := func() {
		a.SeedGoogleConversation(testGMConversation("conv-1", "+15550001111", 1, false))
		if _, ok := a.GoogleConversationCache().Lookup("conv-1"); !ok {
			t.Fatal("expected conv-1 to be cached")
		}
	}

	seed()
	a.setClient(&client.Client{})
	if _, ok := a.GoogleConversationCache().Lookup("conv-1"); ok {
		t.Fatal("setClient must invalidate cache")
	}

	seed()
	gen := a.BeginGoogleGeneration(&client.Client{})
	if _, ok := a.GoogleConversationCache().Lookup("conv-1"); ok {
		t.Fatal("BeginGoogleGeneration must invalidate cache")
	}

	seed()
	gen.ConnectionLost()
	if _, ok := a.GoogleConversationCache().Lookup("conv-1"); ok {
		t.Fatal("ConnectionLost must invalidate cache")
	}

	seed()
	gen.Release()
	if _, ok := a.GoogleConversationCache().Lookup("conv-1"); ok {
		t.Fatal("Release must invalidate cache")
	}

	seed()
	a.RecordGoogleSendError(&libgm.ResponsePayloadError{Action: gmproto.ActionType_GET_CONVERSATION, AccountSwitch: true})
	if _, ok := a.GoogleConversationCache().Lookup("conv-1"); ok {
		t.Fatal("AccountSwitch error must invalidate cache")
	}

	seed()
	a.HandleGoogleAuthExpiredError(errors.New("HTTP 401: session_cookie_invalid"))
	if _, ok := a.GoogleConversationCache().Lookup("conv-1"); ok {
		t.Fatal("HandleGoogleAuthExpiredError must invalidate cache")
	}
}

func TestAppSendTextWarmCacheAndStaleSIMFallback(t *testing.T) {
	a := testSendApp(t)
	if err := a.Store.UpsertConversation(&db.Conversation{
		ConversationID: "sms-warm-1",
		Name:           "Taylor",
		LastMessageTS:  time.Now().UnixMilli(),
	}); err != nil {
		t.Fatalf("seed conversation: %v", err)
	}

	var lookupCalls atomic.Int32
	var sendCalls atomic.Int32
	var currentSIM atomic.Int32
	currentSIM.Store(1)

	origGet := getGoogleConversationForSend
	origSend := sendGoogleTextPayload
	getGoogleConversationForSend = func(_ *App, conversationID string) (*gmproto.Conversation, error) {
		lookupCalls.Add(1)
		return testGMConversation(conversationID, "+15550001111", currentSIM.Load(), false), nil
	}
	sendGoogleTextPayload = func(_ *App, payload *gmproto.SendMessageRequest) (*gmproto.SendMessageResponse, error) {
		sendCalls.Add(1)
		if payload.GetSIMPayload().GetSIMNumber() != currentSIM.Load() {
			return &gmproto.SendMessageResponse{Status: gmproto.SendMessageResponse_FAILURE_2}, nil
		}
		return &gmproto.SendMessageResponse{Status: gmproto.SendMessageResponse_SUCCESS}, nil
	}
	t.Cleanup(func() {
		getGoogleConversationForSend = origGet
		sendGoogleTextPayload = origSend
	})

	// 1. Cold send fetches once.
	if _, _, err := a.SendTextToConversation("sms-warm-1", "first"); err != nil {
		t.Fatalf("first SendTextToConversation: %v", err)
	}
	if lookupCalls.Load() != 1 || sendCalls.Load() != 1 {
		t.Fatalf("after first send: lookups=%d sends=%d, want 1 and 1", lookupCalls.Load(), sendCalls.Load())
	}

	// 2. Warm send skips lookup.
	if _, _, err := a.SendTextToConversation("sms-warm-1", "second"); err != nil {
		t.Fatalf("second SendTextToConversation: %v", err)
	}
	if lookupCalls.Load() != 1 || sendCalls.Load() != 2 {
		t.Fatalf("after warm send: lookups=%d sends=%d, want 1 and 2", lookupCalls.Load(), sendCalls.Load())
	}

	// 3. Scheduler send reuses the same warm cache.
	if _, err := a.sendSMSText("sms-warm-1", "scheduled", ""); err != nil {
		t.Fatalf("sendSMSText: %v", err)
	}
	if lookupCalls.Load() != 1 || sendCalls.Load() != 3 {
		t.Fatalf("after scheduler send: lookups=%d sends=%d, want 1 and 3", lookupCalls.Load(), sendCalls.Load())
	}

	// 4. Phone switches SIM: cached send rejects, refreshes once, and retries once with SIM 2.
	currentSIM.Store(2)
	if _, _, err := a.SendTextToConversation("sms-warm-1", "after sim switch"); err != nil {
		t.Fatalf("SendTextToConversation after SIM switch: %v", err)
	}
	if lookupCalls.Load() != 2 || sendCalls.Load() != 5 {
		t.Fatalf("after stale-SIM fallback: lookups=%d sends=%d, want 2 and 5", lookupCalls.Load(), sendCalls.Load())
	}
	if a.googleSendFailures.Load() != 0 {
		t.Fatalf("googleSendFailures = %d, want 0 after successful fallback retry", a.googleSendFailures.Load())
	}

	// 5. Next send uses refreshed SIM 2 from cache without lookup.
	if _, _, err := a.SendTextToConversation("sms-warm-1", "now warm on sim 2"); err != nil {
		t.Fatalf("SendTextToConversation on refreshed cache: %v", err)
	}
	if lookupCalls.Load() != 2 || sendCalls.Load() != 6 {
		t.Fatalf("after refreshed warm send: lookups=%d sends=%d, want 2 and 6", lookupCalls.Load(), sendCalls.Load())
	}
}

func TestAppUnchangedSIMRejectionDoesNotRetryDuplicateSend(t *testing.T) {
	a := testSendApp(t)
	if err := a.Store.UpsertConversation(&db.Conversation{
		ConversationID: "sms-reject-1",
		Name:           "Taylor",
		LastMessageTS:  time.Now().UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	a.SeedGoogleConversation(testGMConversation("sms-reject-1", "+15550001111", 1, false))

	var lookupCalls, sendCalls int
	origGet := getGoogleConversationForSend
	origSend := sendGoogleTextPayload
	getGoogleConversationForSend = func(_ *App, conversationID string) (*gmproto.Conversation, error) {
		lookupCalls++
		return testGMConversation(conversationID, "+15550001111", 1, false), nil
	}
	sendGoogleTextPayload = func(_ *App, _ *gmproto.SendMessageRequest) (*gmproto.SendMessageResponse, error) {
		sendCalls++
		return &gmproto.SendMessageResponse{Status: gmproto.SendMessageResponse_FAILURE_3}, nil
	}
	t.Cleanup(func() {
		getGoogleConversationForSend = origGet
		sendGoogleTextPayload = origSend
	})

	if _, _, err := a.SendTextToConversation("sms-reject-1", "fail"); err == nil {
		t.Fatal("expected rejection error")
	}
	if lookupCalls != 1 || sendCalls != 1 {
		t.Fatalf("lookups=%d sends=%d, want 1 refresh lookup and 1 send (no duplicate retry)", lookupCalls, sendCalls)
	}
	if _, ok := a.GoogleConversationCache().Lookup("sms-reject-1"); ok {
		t.Fatal("rejected conversation must not stay cached")
	}
}

func TestEventHandlerAndBackfillSeedGoogleConvCache(t *testing.T) {
	a := testSendApp(t)
	gen := a.BeginGoogleGeneration(&client.Client{Logger: zerolog.Nop()})
	defer gen.Release()

	// ClientReady seeds cache and resets old entries.
	a.SeedGoogleConversation(testGMConversation("old-conv", "+15550001111", 1, false))
	gen.Handler.Handle(&events.ClientReady{
		SessionID: "sess-1",
		Conversations: []*gmproto.Conversation{
			testGMConversation("ready-conv", "+15550002222", 2, true),
		},
	})
	if _, ok := a.GoogleConversationCache().Lookup("old-conv"); ok {
		t.Fatal("ClientReady should clear pre-ready cache entries")
	}
	if meta, ok := a.GoogleConversationCache().Lookup("ready-conv"); !ok || !proto.Equal(meta.SIMPayload, &gmproto.SIMPayload{Two: 1, SIMNumber: 2}) {
		t.Fatalf("ClientReady did not seed ready-conv: ok=%v meta=%+v", ok, meta)
	}

	// DataEvent conversation update refreshes cache.
	gen.Handler.Handle(testGMConversation("ready-conv", "+15550002222", 3, false))
	if meta, ok := a.GoogleConversationCache().Lookup("ready-conv"); !ok || meta.SIMPayload.GetSIMNumber() != 3 || meta.IsRCS {
		t.Fatalf("DataEvent did not update ready-conv: ok=%v meta=%+v", ok, meta)
	}

	// SeedListingIfAbsent (and catch-up Backfill/reconcileRecentConversations) must not clobber fresher live entries,
	// resurrect live-dropped entries, write across generations, or over-extend TTL past the listing request time.
	var clockMu sync.Mutex
	now := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	getNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advanceNow := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	catchUpApp := testSendApp(t)
	catchUpApp.avatarSyncClosed = true
	catchUpApp.googleConvCache.now = getNow
	if err := catchUpApp.Store.UpsertConversation(&db.Conversation{
		ConversationID: "ready-conv",
		Name:           "Ready",
		LastMessageTS:  getNow().UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	catchUpGen := catchUpApp.BeginGoogleGeneration(&client.Client{Logger: zerolog.Nop()})
	defer catchUpGen.Release()

	// Seed a fresher live entry before catch-up runs.
	catchUpGen.Handler.Handle(testGMConversation("ready-conv", "+15550002222", 3, false))

	var backfillHookRan bool
	listingMock := &mockGMClient{
		conversations: map[gmproto.ListConversationsRequest_Folder][][]*gmproto.Conversation{
			gmproto.ListConversationsRequest_INBOX: {{
				testGMConversation("ready-conv", "+15550002222", 1, false),
				testGMConversation("dropped-during-catchup", "+15550003333", 2, true),
				testGMConversation("cold-catchup-conv", "+15550004444", 4, false),
			}},
		},
		messages: map[string][][]*gmproto.Message{
			"ready-conv": {{
				{MessageID: "msg-ready-1", ConversationID: "ready-conv", Timestamp: getNow().UnixMicro()},
			}},
		},
	}
	// While Backfill fetches messages for ready-conv (before reaching dropped-during-catchup),
	// a live partial snapshot drops dropped-during-catchup and 4 minutes pass since the listing.
	listingMock.afterFetchMessages = func(convID string, _ int) {
		if convID == "ready-conv" && !backfillHookRan {
			backfillHookRan = true
			catchUpGen.Handler.Handle(&gmproto.Conversation{ConversationID: "dropped-during-catchup"})
			advanceNow(4 * time.Minute)
		}
	}
	catchUpApp.gmClient = listingMock
	if err := catchUpApp.Backfill(); err != nil {
		t.Fatalf("Backfill: %v", err)
	}
	if !backfillHookRan {
		t.Fatal("expected Backfill afterFetchMessages hook to run")
	}
	if meta, ok := catchUpApp.GoogleConversationCache().Lookup("ready-conv"); !ok || meta.SIMPayload.GetSIMNumber() != 3 {
		t.Fatalf("Backfill overwrote fresher live entry: ok=%v meta=%+v", ok, meta)
	}
	if _, ok := catchUpApp.GoogleConversationCache().Lookup("dropped-during-catchup"); ok {
		t.Fatal("Backfill restored entry dropped by live update during catch-up")
	}
	if meta, ok := catchUpApp.GoogleConversationCache().Lookup("cold-catchup-conv"); !ok || meta.SIMPayload.GetSIMNumber() != 4 {
		t.Fatalf("Backfill did not seed cold-catchup-conv: ok=%v meta=%+v", ok, meta)
	}
	// cold-catchup-conv was dated from the listing request (t0), not storeConversation (t0+4m),
	// so advancing 1 more minute reaches the 5m TTL and expires it.
	advanceNow(time.Minute)
	if _, ok := catchUpApp.GoogleConversationCache().Lookup("cold-catchup-conv"); ok {
		t.Fatal("cold-catchup-conv must expire 5m after listing request, not 5m after storeConversation")
	}
	// A listing already older than TTL before storeConversation is skipped.
	staleListing := catchUpApp.GoogleConversationCache().BeginListing()
	advanceNow(defaultGoogleConvCacheTTL)
	catchUpApp.GoogleConversationCache().SeedListingIfAbsent(testGMConversation("expired-listing-conv", "+15550005555", 1, false), staleListing)
	if _, ok := catchUpApp.GoogleConversationCache().Lookup("expired-listing-conv"); ok {
		t.Fatal("expired listing must not enter cache")
	}

	// Recent reconcile catch-up also preserves dropped entries and skips mismatched generations.
	advanceNow(time.Second)
	reconcileApp := testSendApp(t)
	reconcileApp.avatarSyncClosed = true
	reconcileApp.googleConvCache.now = getNow
	reconcileGen := reconcileApp.BeginGoogleGeneration(&client.Client{Logger: zerolog.Nop()})
	defer reconcileGen.Release()

	reconcileGen.Handler.Handle(testGMConversation("reconcile-drop", "+15550006666", 2, false))
	var reconcileHookRan bool
	reconcileMock := &mockGMClient{
		conversations: map[gmproto.ListConversationsRequest_Folder][][]*gmproto.Conversation{
			gmproto.ListConversationsRequest_INBOX: {{
				testGMConversation("reconcile-first", "+15550007777", 1, false),
				testGMConversation("reconcile-drop", "+15550006666", 1, false),
			}},
		},
		messages: map[string][][]*gmproto.Message{
			"reconcile-first": {{
				{MessageID: "msg-rec-1", ConversationID: "reconcile-first", Timestamp: getNow().UnixMicro()},
			}},
		},
	}
	reconcileMock.afterFetchMessages = func(convID string, _ int) {
		if convID == "reconcile-first" && !reconcileHookRan {
			reconcileHookRan = true
			reconcileGen.Handler.Handle(&gmproto.Conversation{ConversationID: "reconcile-drop"})
		}
	}
	reconcileApp.gmClient = reconcileMock
	reconcileApp.reconcileRunning.Store(true)
	reconcileApp.reconcileRecentConversations("test_gap")
	if !reconcileHookRan {
		t.Fatal("expected reconcile afterFetchMessages hook to run")
	}
	if _, ok := reconcileApp.GoogleConversationCache().Lookup("reconcile-drop"); ok {
		t.Fatal("reconcileRecentConversations restored entry dropped by live update")
	}
	badGenTok := GoogleConversationListingToken{
		version:  reconcileApp.GoogleConversationCache().Version() + 99,
		listedAt: getNow(),
	}
	reconcileApp.GoogleConversationCache().SeedListingIfAbsent(testGMConversation("cold-conv", "+15550003333", 4, false), badGenTok)
	if _, ok := reconcileApp.GoogleConversationCache().Lookup("cold-conv"); ok {
		t.Fatal("SeedListingIfAbsent must ignore mismatched generation version")
	}

	// Retired generation callbacks must not mutate the new generation's cache.
	gen2 := a.BeginGoogleGeneration(&client.Client{Logger: zerolog.Nop()})
	defer gen2.Release()
	a.SeedGoogleConversation(testGMConversation("new-gen-conv", "+15550004444", 5, true))
	gen.Handler.Handle(&events.ClientReady{
		SessionID: "stale-sess",
		Conversations: []*gmproto.Conversation{
			testGMConversation("stale-ready-conv", "+15550005555", 1, false),
		},
	})
	gen.Handler.Handle(testGMConversation("new-gen-conv", "+15550004444", 1, false))
	if meta, ok := a.GoogleConversationCache().Lookup("new-gen-conv"); !ok || meta.SIMPayload.GetSIMNumber() != 5 {
		t.Fatalf("retired generation mutated active cache: ok=%v meta=%+v", ok, meta)
	}
	if _, ok := a.GoogleConversationCache().Lookup("stale-ready-conv"); ok {
		t.Fatal("retired generation ClientReady seeded active cache")
	}
}

func TestGoogleConversationCacheConcurrentAccess(t *testing.T) {
	cache := NewGoogleConversationCache()
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				convID := "conv-concurrent"
				if i%5 == 0 {
					cache.Invalidate(convID)
				}
				if i%17 == 0 {
					cache.InvalidateAll()
				}
				_, _ = cache.ResolveWith(context.Background(), convID, func(_ context.Context, cid string) (*gmproto.Conversation, error) {
					return testGMConversation(cid, "+15550001111", int32(id%2+1), i%2 == 0), nil
				})
				cache.Seed(testGMConversation(convID, "+15550001111", int32(id%2+1), true))
				_, _ = cache.Lookup(convID)
			}
		}(g)
	}
	wg.Wait()
}

func TestResolveAndRefreshDoNotOverwriteNewerSnapshot(t *testing.T) {
	cache := NewGoogleConversationCache()
	_, err := cache.ResolveWith(context.Background(), "conv-race-4", func(_ context.Context, id string) (*gmproto.Conversation, error) {
		// While GetConversation is in flight with stale SIM 1, live DataEvent delivers SIM 2.
		cache.HandleSnapshot(testGMConversation(id, "+15550001111", 2, true))
		return testGMConversation(id, "+15550001111", 1, false), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if meta, ok := cache.Lookup("conv-race-4"); !ok || meta.SIMPayload.GetSIMNumber() != 2 {
		t.Fatalf("live HandleSnapshot SIM=2 overwritten by in-flight ResolveWith: ok=%v meta=%+v", ok, meta)
	}

	// Partial snapshot (lacking routing meta) invalidates during in-flight ResolveWith; must not resurrect.
	_, err = cache.ResolveWith(context.Background(), "conv-inval-4", func(_ context.Context, id string) (*gmproto.Conversation, error) {
		cache.HandleSnapshot(&gmproto.Conversation{ConversationID: id})
		return testGMConversation(id, "+15550001111", 1, false), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := cache.Lookup("conv-inval-4"); ok {
		t.Fatal("in-flight ResolveWith resurrected entry invalidated during fetch")
	}

	// RefreshOnStaleSend must likewise not overwrite a newer live snapshot delivered mid-fetch.
	prev := GoogleConversationSendMeta{ParticipantID: "+15550001111", SIMPayload: &gmproto.SIMPayload{Two: 1, SIMNumber: 1}, FromCache: true}
	_, changed, err := cache.RefreshOnStaleSend(context.Background(), "conv-refresh-4", prev, func(_ context.Context, id string) (*gmproto.Conversation, error) {
		cache.HandleSnapshot(testGMConversation(id, "+15550001111", 3, true))
		return testGMConversation(id, "+15550001111", 2, false), nil
	})
	if err != nil || !changed {
		t.Fatalf("RefreshOnStaleSend: changed=%v err=%v", changed, err)
	}
	if meta, ok := cache.Lookup("conv-refresh-4"); !ok || meta.SIMPayload.GetSIMNumber() != 3 {
		t.Fatalf("live HandleSnapshot SIM=3 overwritten by in-flight RefreshOnStaleSend: ok=%v meta=%+v", ok, meta)
	}
}

func TestGoogleGenerationConcurrentSnapshotAndReplacement(t *testing.T) {
	a := testSendApp(t)
	for i := 0; i < 40; i++ {
		gen1 := a.BeginGoogleGeneration(&client.Client{Logger: zerolog.Nop()})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			gen1.Handler.Handle(testGMConversation("conv-gen-race", "+15550001111", 1, false))
			gen1.Release()
		}()
		var gen2 *GoogleGeneration
		go func() {
			defer wg.Done()
			gen2 = a.BeginGoogleGeneration(&client.Client{Logger: zerolog.Nop()})
			a.SeedGoogleConversation(testGMConversation("conv-gen-race", "+15550001111", 2, true))
		}()
		wg.Wait()
		if meta, ok := a.GoogleConversationCache().Lookup("conv-gen-race"); ok && meta.SIMPayload.GetSIMNumber() == 1 {
			t.Fatalf("iteration %d: retired gen1 overwrote gen2 cache with SIM=1", i)
		}
		if gen2 != nil {
			gen2.Release()
		}
	}
}

func TestGoogleConversationCacheKeySeqEpochRollover(t *testing.T) {
	cache := &GoogleConversationCache{
		ttl:        5 * time.Minute,
		maxEntries: 2,
		now:        time.Now,
	}
	ver0, seq0 := cache.Token("conv-in-flight")
	// Churn > maxEntries*4 (8) distinct conversations to trigger bumpKeySeqLocked epoch rollover.
	for i := 0; i < 9; i++ {
		cache.Seed(testGMConversation(fmt.Sprintf("conv-churn-%d", i), "+15550001111", 1, false))
	}
	if cache.Version() <= ver0 {
		t.Fatalf("expected keySeq rollover to bump cache version past %d, got %d", ver0, cache.Version())
	}
	cache.StoreIfToken("conv-in-flight", testGMConversation("conv-in-flight", "+15550001111", 1, false), ver0, seq0)
	if _, ok := cache.Lookup("conv-in-flight"); ok {
		t.Fatal("stale pre-rollover token must not store into rolled-over epoch")
	}
}

func TestSeedIfUnchangedSkipsAfterLiveMutationOrDrop(t *testing.T) {
	cache := NewGoogleConversationCache()

	// 1. Live snapshot updates a conversation while GetOrCreateConversation is in flight.
	ver, changes := cache.WriteToken()
	cache.HandleSnapshot(testGMConversation("conv-create-race", "+15550001111", 2, true))
	cache.SeedIfUnchanged(testGMConversation("conv-create-race", "+15550001111", 1, false), ver, changes)
	if meta, ok := cache.Lookup("conv-create-race"); !ok || meta.SIMPayload.GetSIMNumber() != 2 || !meta.IsRCS {
		t.Fatalf("SeedIfUnchanged overwrote live update: ok=%v meta=%+v", ok, meta)
	}

	// 2. Live partial snapshot drops routing while GetOrCreateConversation is in flight.
	ver, changes = cache.WriteToken()
	cache.HandleSnapshot(&gmproto.Conversation{ConversationID: "conv-create-drop"})
	cache.SeedIfUnchanged(testGMConversation("conv-create-drop", "+15550001111", 1, false), ver, changes)
	if _, ok := cache.Lookup("conv-create-drop"); ok {
		t.Fatal("SeedIfUnchanged resurrected conversation dropped during create RPC")
	}

	// 3. Unchanged cache stores cleanly.
	ver, changes = cache.WriteToken()
	cache.SeedIfUnchanged(testGMConversation("conv-create-clean", "+15550001111", 4, true), ver, changes)
	if meta, ok := cache.Lookup("conv-create-clean"); !ok || meta.SIMPayload.GetSIMNumber() != 4 {
		t.Fatalf("SeedIfUnchanged skipped clean store: ok=%v meta=%+v", ok, meta)
	}
}

func TestAccountSwitchClearsWholeCacheInResolveRefreshAndScheduler(t *testing.T) {
	accountSwitchErr := &libgm.ResponsePayloadError{Action: gmproto.ActionType_GET_CONVERSATION, AccountSwitch: true}

	// 1. ResolveWith clears other warm entries on AccountSwitch.
	cache := NewGoogleConversationCache()
	cache.Seed(testGMConversation("conv-other", "+15550001111", 1, false))
	if _, err := cache.ResolveWith(context.Background(), "conv-cold", func(context.Context, string) (*gmproto.Conversation, error) {
		return nil, accountSwitchErr
	}); err == nil {
		t.Fatal("expected AccountSwitch error from ResolveWith")
	}
	if _, ok := cache.Lookup("conv-other"); ok {
		t.Fatal("ResolveWith must clear whole cache on AccountSwitch")
	}

	// 2. RefreshOnStaleSend clears other warm entries on AccountSwitch.
	cache.Seed(testGMConversation("conv-other", "+15550001111", 1, false))
	cache.Seed(testGMConversation("conv-stale", "+15550002222", 1, false))
	prev := GoogleConversationSendMeta{ParticipantID: "+15550002222", SIMPayload: &gmproto.SIMPayload{Two: 1, SIMNumber: 1}, FromCache: true}
	if _, _, err := cache.RefreshOnStaleSend(context.Background(), "conv-stale", prev, func(context.Context, string) (*gmproto.Conversation, error) {
		return nil, accountSwitchErr
	}); err == nil {
		t.Fatal("expected AccountSwitch error from RefreshOnStaleSend")
	}
	if _, ok := cache.Lookup("conv-other"); ok {
		t.Fatal("RefreshOnStaleSend must clear whole cache on AccountSwitch")
	}

	// 3. Scheduled send hitting AccountSwitch on lookup clears other warm entries.
	a := testSendApp(t)
	a.SeedGoogleConversation(testGMConversation("sched-other", "+15550001111", 1, false))
	origGet := getGoogleConversationForSend
	getGoogleConversationForSend = func(_ *App, _ string) (*gmproto.Conversation, error) {
		return nil, accountSwitchErr
	}
	t.Cleanup(func() { getGoogleConversationForSend = origGet })
	if _, err := a.sendSMSText("sched-cold", "hi", ""); err == nil {
		t.Fatal("expected scheduled send error on AccountSwitch")
	}
	if _, ok := a.GoogleConversationCache().Lookup("sched-other"); ok {
		t.Fatal("scheduled send AccountSwitch lookup error must clear whole cache")
	}
}

func TestRefreshOnStaleSendPrefersNewerLiveUpdateAndCancelsAfterFetch(t *testing.T) {
	cache := NewGoogleConversationCache()
	prev := GoogleConversationSendMeta{
		ParticipantID: "+15550001111",
		SIMPayload:    &gmproto.SIMPayload{Two: 1, SIMNumber: 1},
		FromCache:     true,
	}

	// P3: If a live HandleSnapshot delivers SIM 2 while fetch returns stale SIM 1,
	// RefreshOnStaleSend prefers SIM 2 and RetryOnStaleGoogleMeta retries with it.
	var retriedWithSIM int32
	res, err, aborted := RetryOnStaleGoogleMeta(
		context.Background(),
		cache,
		"conv-live-newer",
		prev,
		GoogleSendDispatchResult{Response: &gmproto.SendMessageResponse{Status: gmproto.SendMessageResponse_FAILURE_2}},
		nil,
		func(_ context.Context, id string) (*gmproto.Conversation, error) {
			cache.HandleSnapshot(testGMConversation(id, "+15550001111", 2, true))
			return testGMConversation(id, "+15550001111", 1, false), nil
		},
		func(r GoogleSendDispatchResult) bool {
			return r.Response != nil && r.Response.GetStatus() != gmproto.SendMessageResponse_SUCCESS
		},
		nil,
		func(m GoogleConversationSendMeta) (GoogleSendDispatchResult, error) {
			retriedWithSIM = m.SIMPayload.GetSIMNumber()
			return GoogleSendDispatchResult{Response: &gmproto.SendMessageResponse{Status: gmproto.SendMessageResponse_SUCCESS}}, nil
		},
		IsGoogleRefreshAbortError,
	)
	if aborted || err != nil || res.Response.GetStatus() != gmproto.SendMessageResponse_SUCCESS {
		t.Fatalf("expected retry with newer live snapshot to succeed: res=%+v err=%v aborted=%v", res, err, aborted)
	}
	if retriedWithSIM != 2 {
		t.Fatalf("retried with SIM %d, want 2 from newer live snapshot", retriedWithSIM)
	}

	// P3: Cancellation occurring AFTER fetch's own check completes aborts before retrySend.
	ctx, cancel := context.WithCancel(context.Background())
	var retryCalled bool
	_, abortErr, aborted := RetryOnStaleGoogleMeta(
		ctx,
		cache,
		"conv-cancel-after-fetch",
		prev,
		GoogleSendDispatchResult{Response: &gmproto.SendMessageResponse{Status: gmproto.SendMessageResponse_FAILURE_2}},
		nil,
		func(fetchCtx context.Context, id string) (*gmproto.Conversation, error) {
			if err := fetchCtx.Err(); err != nil {
				return nil, err
			}
			return testGMConversation(id, "+15550001111", 3, false), nil
		},
		func(r GoogleSendDispatchResult) bool {
			return r.Response != nil && r.Response.GetStatus() != gmproto.SendMessageResponse_SUCCESS
		},
		func(GoogleConversationSendMeta) error {
			cancel()
			return nil
		},
		func(GoogleConversationSendMeta) (GoogleSendDispatchResult, error) {
			retryCalled = true
			return GoogleSendDispatchResult{}, nil
		},
		IsGoogleRefreshAbortError,
	)
	if !aborted || !errors.Is(abortErr, context.Canceled) {
		t.Fatalf("expected context.Canceled abort after fetch, got aborted=%v err=%v", aborted, abortErr)
	}
	if retryCalled {
		t.Fatal("retrySend must not run when ctx cancels after fetch")
	}
}
