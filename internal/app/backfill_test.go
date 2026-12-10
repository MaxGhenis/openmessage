package app

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/mautrix-gmessages/pkg/libgm"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"

	"github.com/maxghenis/openmessage/internal/client"
	"github.com/maxghenis/openmessage/internal/db"
)

func TestRecentReconcileConcurrentArchiveRetryAndTapbackBackfill(t *testing.T) {
	t.Run("concurrent live newer message and re-archive during in-flight reconcile suppresses gap unarchive", func(t *testing.T) {
		convRace := makeConv("c-race", "Race")
		convRace.LastMessageTimestamp = 200 * 1000
		convRace.Status = gmproto.ConversationStatus_ACTIVE

		var a *App
		mock := &mockGMClient{
			conversations: map[gmproto.ListConversationsRequest_Folder][][]*gmproto.Conversation{
				gmproto.ListConversationsRequest_INBOX: {{convRace}},
			},
			messages: map[string][][]*gmproto.Message{
				"c-race": {{makeMsg("m-gap", "c-race", "gap msg", 150)}},
			},
		}
		mock.afterFetchMessages = func(convID string, pageIdx int) {
			if convID != "c-race" || pageIdx != 0 {
				return
			}
			// While FetchMessages was in flight, live sync delivers a newer message at 300
			// and the user immediately re-archives the thread.
			if _, err := a.Store.StoreMessageAndMaybeUnarchive(&db.Message{
				MessageID:      "m-live-300",
				ConversationID: "c-race",
				Body:           "live newer",
				TimestampMS:    300,
				Status:         "INCOMING_COMPLETE",
			}, true, true, ""); err != nil {
				t.Fatalf("inject live 300: %v", err)
			}
			if err := a.Store.SetConversationTab("c-race", db.TabArchive); err != nil {
				t.Fatalf("re-archive during reconcile: %v", err)
			}
		}

		a = newTestApp(t, mock)
		if err := a.Store.UpsertConversation(&db.Conversation{
			ConversationID: "c-race",
			Name:           "Race",
			LastMessageTS:  100,
			Tab:            db.TabArchive,
		}); err != nil {
			t.Fatal(err)
		}

		a.reconcileRecentConversations("concurrent_race")

		if gapMsg, err := a.Store.GetMessageByID("m-gap"); err != nil || gapMsg == nil {
			t.Fatalf("expected m-gap stored, got %+v (err=%v)", gapMsg, err)
		}
		if got, _ := a.Store.GetConversation("c-race"); got.Tab != db.TabArchive || got.QualifyingActivityTS != 300 || got.ArchivedTS != 300 {
			t.Fatalf("c-race = %+v, want TabArchive with ArchivedTS=300 QualifyingActivityTS=300", got)
		}
	})

	t.Run("failed FetchMessages after snapshot bump retries and unarchives cleanly", func(t *testing.T) {
		convRetry := makeConv("c-retry", "Retry")
		convRetry.LastMessageTimestamp = 200 * 1000
		convRetry.Status = gmproto.ConversationStatus_ACTIVE

		mock := &mockGMClient{
			conversations: map[gmproto.ListConversationsRequest_Folder][][]*gmproto.Conversation{
				gmproto.ListConversationsRequest_INBOX: {{convRetry}},
			},
			messages: map[string][][]*gmproto.Message{
				"c-retry": {{makeMsg("m-retry-new", "c-retry", "arrived during outage", 200)}},
			},
			fetchMsgErrors: map[string]error{
				"c-retry": fmt.Errorf("transient fetch error"),
			},
		}
		a := newTestApp(t, mock)
		if err := a.Store.UpsertConversation(&db.Conversation{
			ConversationID: "c-retry",
			Name:           "Retry",
			LastMessageTS:  100,
			Tab:            db.TabArchive,
		}); err != nil {
			t.Fatal(err)
		}

		// Pass 1: storeConversation bumps last_message_ts=200, then FetchMessages fails.
		a.reconcileRecentConversations("pass1_fail")
		if got, _ := a.Store.GetConversation("c-retry"); got.Tab != db.TabArchive || got.LastMessageTS != 200 || got.ArchivedTS != 100 {
			t.Fatalf("after Pass 1 c-retry = %+v, want TabArchive LastMessageTS=200 ArchivedTS=100", got)
		}

		// Pass 2: transient error clears, retry sees m-retry-new (200 > ArchivedTS 100) and unarchives.
		delete(mock.fetchMsgErrors, "c-retry")
		a.reconcileRecentConversations("pass2_retry")
		if got, _ := a.Store.GetConversation("c-retry"); got.Tab != db.TabInbox || got.QualifyingActivityTS != 200 {
			t.Fatalf("after Pass 2 c-retry = %+v, want TabInbox QualifyingActivityTS=200", got)
		}
	})

	t.Run("deep backfill never applies or resurrects tapback reactions", func(t *testing.T) {
		convArch := makeConv("c-hist-tap", "HistTap")
		convArch.LastMessageTimestamp = 500 * 1000
		convArch.Status = gmproto.ConversationStatus_ARCHIVED

		mock := &mockGMClient{
			conversations: map[gmproto.ListConversationsRequest_Folder][][]*gmproto.Conversation{
				gmproto.ListConversationsRequest_ARCHIVE: {{convArch}},
			},
			messages: map[string][][]*gmproto.Message{
				"c-hist-tap": {{makeMsg("old-tap-msg", "c-hist-tap", `Loved "hello"`, 200)}},
			},
		}
		a := newTestApp(t, mock)
		if err := a.Store.UpsertConversation(&db.Conversation{
			ConversationID: "c-hist-tap",
			Name:           "HistTap",
			LastMessageTS:  500,
			Tab:            db.TabArchive,
		}); err != nil {
			t.Fatal(err)
		}
		if err := a.Store.UpsertMessage(&db.Message{
			MessageID:      "target-1",
			ConversationID: "c-hist-tap",
			Body:           "hello",
			TimestampMS:    100,
			Status:         "INCOMING_COMPLETE",
			Reactions:      "",
		}); err != nil {
			t.Fatal(err)
		}

		a.DeepBackfill()

		if target, err := a.Store.GetMessageByID("target-1"); err != nil || target == nil || target.Reactions != "" {
			t.Fatalf("DeepBackfill mutated target reactions: got %+v (err=%v)", target, err)
		}
		if got, _ := a.Store.GetConversation("c-hist-tap"); got.Tab != db.TabArchive {
			t.Fatalf("c-hist-tap tab = %q, want %q", got.Tab, db.TabArchive)
		}
	})
}

// mockGMClient implements GMClient for testing.
type mockGMClient struct {
	// conversations maps folder -> pages of conversations (each page is a slice).
	// The outer slice is pages; each page is a slice of conversations.
	conversations map[gmproto.ListConversationsRequest_Folder][][]*gmproto.Conversation

	// messages maps conversationID -> pages of messages.
	messages map[string][][]*gmproto.Message

	// contacts returned by ListContacts
	contacts []*gmproto.Contact

	// getOrCreateResults maps phone number -> conversation
	getOrCreateResults map[string]*gmproto.Conversation

	// Error injection
	listConvErrors  map[gmproto.ListConversationsRequest_Folder]error // folder -> error
	fetchMsgErrors  map[string]error                                  // convID -> error
	listContactsErr error
	getOrCreateErrs map[string]error // phone -> error

	afterFetchMessages func(conversationID string, pageIdx int)
	fetchCalls         map[string]int

	mu                    sync.Mutex
	participantThumbnails map[string][]byte
	contactThumbnails     map[string][]byte
	participantThumbCalls map[string]int
	contactThumbCalls     map[string]int
}

func (m *mockGMClient) ListConversationsWithCursor(count int, folder gmproto.ListConversationsRequest_Folder, cursor *gmproto.Cursor) (*gmproto.ListConversationsResponse, error) {
	if err, ok := m.listConvErrors[folder]; ok && err != nil {
		return nil, err
	}

	pages := m.conversations[folder]
	if len(pages) == 0 {
		return &gmproto.ListConversationsResponse{}, nil
	}

	// Determine which page based on cursor
	pageIdx := 0
	if cursor != nil && cursor.LastItemID != "" {
		// Parse page index from cursor ID (format: "page_N")
		fmt.Sscanf(cursor.LastItemID, "page_%d", &pageIdx)
	}

	if pageIdx >= len(pages) {
		return &gmproto.ListConversationsResponse{}, nil
	}

	resp := &gmproto.ListConversationsResponse{
		Conversations: pages[pageIdx],
	}

	// Set cursor for next page if there are more pages
	if pageIdx+1 < len(pages) {
		resp.Cursor = &gmproto.Cursor{
			LastItemID: fmt.Sprintf("page_%d", pageIdx+1),
		}
	}

	return resp, nil
}

func (m *mockGMClient) FetchMessages(conversationID string, count int64, cursor *gmproto.Cursor) (*gmproto.ListMessagesResponse, error) {
	if err, ok := m.fetchMsgErrors[conversationID]; ok && err != nil {
		return nil, err
	}

	pages := m.messages[conversationID]
	if len(pages) == 0 {
		return &gmproto.ListMessagesResponse{}, nil
	}

	pageIdx := 0
	if cursor != nil && cursor.LastItemID != "" {
		fmt.Sscanf(cursor.LastItemID, "msgpage_%d", &pageIdx)
	}

	if pageIdx >= len(pages) {
		return &gmproto.ListMessagesResponse{}, nil
	}
	if m.fetchCalls != nil {
		m.fetchCalls[conversationID]++
	}

	resp := &gmproto.ListMessagesResponse{
		Messages: pages[pageIdx],
	}

	if pageIdx+1 < len(pages) {
		resp.Cursor = &gmproto.Cursor{
			LastItemID: fmt.Sprintf("msgpage_%d", pageIdx+1),
		}
	}
	if m.afterFetchMessages != nil {
		m.afterFetchMessages(conversationID, pageIdx)
	}

	return resp, nil
}

func (m *mockGMClient) GetOrCreateConversation(req *gmproto.GetOrCreateConversationRequest) (*gmproto.GetOrCreateConversationResponse, error) {
	if len(req.Numbers) == 0 {
		return nil, fmt.Errorf("no numbers provided")
	}
	phone := req.Numbers[0].Number

	if err, ok := m.getOrCreateErrs[phone]; ok && err != nil {
		return nil, err
	}

	if conv, ok := m.getOrCreateResults[phone]; ok {
		return &gmproto.GetOrCreateConversationResponse{
			Conversation: conv,
		}, nil
	}

	return &gmproto.GetOrCreateConversationResponse{}, nil
}

func (m *mockGMClient) ListContacts() (*gmproto.ListContactsResponse, error) {
	if m.listContactsErr != nil {
		return nil, m.listContactsErr
	}
	return &gmproto.ListContactsResponse{
		Contacts: m.contacts,
	}, nil
}

func (m *mockGMClient) GetParticipantThumbnail(participantIDs ...string) (*gmproto.GetThumbnailResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.participantThumbCalls == nil {
		m.participantThumbCalls = map[string]int{}
	}
	for _, id := range participantIDs {
		m.participantThumbCalls[id]++
	}
	return thumbnailResponseForIDs(participantIDs, m.participantThumbnails), nil
}

func (m *mockGMClient) GetContactThumbnail(contactIDs ...string) (*gmproto.GetThumbnailResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.contactThumbCalls == nil {
		m.contactThumbCalls = map[string]int{}
	}
	for _, id := range contactIDs {
		m.contactThumbCalls[id]++
	}
	return thumbnailResponseForIDs(contactIDs, m.contactThumbnails), nil
}

func thumbnailResponseForIDs(ids []string, images map[string][]byte) *gmproto.GetThumbnailResponse {
	resp := &gmproto.GetThumbnailResponse{}
	for _, id := range ids {
		if len(images[id]) == 0 {
			continue
		}
		resp.Thumbnail = append(resp.Thumbnail, &gmproto.GetThumbnailResponse_Thumbnail{
			Identifier: id,
			Data:       &gmproto.ThumbnailData{ImageBuffer: images[id]},
		})
	}
	return resp
}

// helper to make a proto conversation
func makeConv(id, name string) *gmproto.Conversation {
	return &gmproto.Conversation{
		ConversationID:       id,
		Name:                 name,
		LastMessageTimestamp: 1000000, // 1000ms
	}
}

// helper to make a proto message
func makeMsg(id, convID, body string, ts int64) *gmproto.Message {
	return &gmproto.Message{
		MessageID:      id,
		ConversationID: convID,
		Timestamp:      ts * 1000, // convert ms to µs
		MessageInfo: []*gmproto.MessageInfo{{
			Data: &gmproto.MessageInfo_MessageContent{
				MessageContent: &gmproto.MessageContent{Content: body},
			},
		}},
	}
}

func newTestApp(t *testing.T, mock *mockGMClient) *App {
	t.Helper()
	store, err := db.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })

	a := &App{
		Store:    store,
		Logger:   zerolog.Nop(),
		gmClient: mock,
	}
	t.Cleanup(a.StopGoogleAvatarSync)
	return a
}

var testAvatarPNG = []byte{
	0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a,
	0x00, 0x00, 0x00, 0x0d, 0x49, 0x48, 0x44, 0x52,
	0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
	0x08, 0x06, 0x00, 0x00, 0x00, 0x1f, 0x15, 0xc4,
	0x89, 0x00, 0x00, 0x00, 0x0a, 0x49, 0x44, 0x41,
	0x54, 0x78, 0x9c, 0x63, 0x00, 0x01, 0x00, 0x00,
	0x05, 0x00, 0x01, 0x0d, 0x0a, 0x2d, 0xb4, 0x00,
	0x00, 0x00, 0x00, 0x49, 0x45, 0x4e, 0x44, 0xae,
	0x42, 0x60, 0x82,
}

func TestSyncGoogleContactsQueuesAvatarFetch(t *testing.T) {
	mock := &mockGMClient{
		contacts: []*gmproto.Contact{{
			ParticipantID: "participant-1",
			ContactID:     "contact-1",
			Name:          "Alice",
			Number:        &gmproto.ContactNumber{Number: "(615) 555-0100"},
		}},
		contactThumbnails: map[string][]byte{"contact-1": testAvatarPNG},
	}
	a := newTestApp(t, mock)

	count, err := a.SyncGoogleContacts()
	if err != nil {
		t.Fatalf("SyncGoogleContacts() error = %v", err)
	}
	if count != 1 {
		t.Fatalf("SyncGoogleContacts() count = %d, want 1", count)
	}

	var avatar *db.ContactAvatar
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		avatar, err = a.Store.GetContactAvatar("sms", "participant-1", "contact-1", "(615) 555-0100")
		if err != nil {
			t.Fatalf("GetContactAvatar() error = %v", err)
		}
		if avatar != nil && len(avatar.ImageData) > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if avatar == nil || len(avatar.ImageData) == 0 {
		t.Fatal("Google contact avatar was not cached")
	}
	if avatar.MimeType != "image/png" {
		t.Fatalf("avatar.MimeType = %q, want image/png", avatar.MimeType)
	}

	mock.mu.Lock()
	contactCalls := mock.contactThumbCalls["contact-1"]
	participantCalls := mock.participantThumbCalls["participant-1"]
	mock.mu.Unlock()
	if contactCalls == 0 {
		t.Fatal("GetContactThumbnail(contact-1) was not called")
	}
	if participantCalls != 0 {
		t.Fatalf("GetParticipantThumbnail(participant-1) calls = %d, want 0", participantCalls)
	}
}

func TestStopGoogleAvatarSyncPreventsLaterQueue(t *testing.T) {
	mock := &mockGMClient{
		contactThumbnails: map[string][]byte{"contact-1": testAvatarPNG},
	}
	a := newTestApp(t, mock)
	a.StopGoogleAvatarSync()

	a.QueueGoogleAvatarCandidates([]db.ContactAvatarCandidate{{
		SourcePlatform: "sms",
		ContactID:      "contact-1",
		PhoneNumber:    "6155550100",
		Source:         "contacts",
	}})
	time.Sleep(25 * time.Millisecond)

	mock.mu.Lock()
	contactCalls := mock.contactThumbCalls["contact-1"]
	mock.mu.Unlock()
	if contactCalls != 0 {
		t.Fatalf("GetContactThumbnail(contact-1) calls after stop = %d, want 0", contactCalls)
	}
}

// --- Tests ---

func TestDeepBackfillSinglePageSingleFolder(t *testing.T) {
	mock := &mockGMClient{
		conversations: map[gmproto.ListConversationsRequest_Folder][][]*gmproto.Conversation{
			gmproto.ListConversationsRequest_INBOX: {
				{makeConv("c1", "Alice"), makeConv("c2", "Bob"), makeConv("c3", "Charlie")},
			},
		},
		messages: map[string][][]*gmproto.Message{
			"c1": {{makeMsg("m1", "c1", "hi", 100)}},
			"c2": {{makeMsg("m2", "c2", "hey", 200)}},
			"c3": {{makeMsg("m3", "c3", "yo", 300)}},
		},
	}

	a := newTestApp(t, mock)
	a.DeepBackfill()

	convos, _ := a.Store.ListConversations(50)
	if len(convos) != 3 {
		t.Fatalf("got %d conversations, want 3", len(convos))
	}

	progress := a.GetBackfillProgress()
	if progress.ConversationsFound != 3 {
		t.Errorf("progress.ConversationsFound = %d, want 3", progress.ConversationsFound)
	}
	if progress.MessagesFound != 3 {
		t.Errorf("progress.MessagesFound = %d, want 3", progress.MessagesFound)
	}
	if progress.Phase != BackfillPhaseDone {
		t.Errorf("progress.Phase = %q, want %q", progress.Phase, BackfillPhaseDone)
	}
}

func TestDeepBackfillMultiPageSingleFolder(t *testing.T) {
	mock := &mockGMClient{
		conversations: map[gmproto.ListConversationsRequest_Folder][][]*gmproto.Conversation{
			gmproto.ListConversationsRequest_INBOX: {
				{makeConv("c1", "Alice"), makeConv("c2", "Bob")},     // page 0
				{makeConv("c3", "Charlie"), makeConv("c4", "Diana")}, // page 1
			},
		},
		messages: map[string][][]*gmproto.Message{
			"c1": {{makeMsg("m1", "c1", "hi", 100)}},
			"c2": {{makeMsg("m2", "c2", "hey", 200)}},
			"c3": {{makeMsg("m3", "c3", "yo", 300)}},
			"c4": {{makeMsg("m4", "c4", "sup", 400)}},
		},
	}

	a := newTestApp(t, mock)
	a.DeepBackfill()

	convos, _ := a.Store.ListConversations(50)
	if len(convos) != 4 {
		t.Fatalf("got %d conversations, want 4 (2 pages)", len(convos))
	}

	progress := a.GetBackfillProgress()
	if progress.ConversationsFound != 4 {
		t.Errorf("progress.ConversationsFound = %d, want 4", progress.ConversationsFound)
	}
}

func TestDeepBackfillMultiFolder(t *testing.T) {
	mock := &mockGMClient{
		conversations: map[gmproto.ListConversationsRequest_Folder][][]*gmproto.Conversation{
			gmproto.ListConversationsRequest_INBOX: {
				{makeConv("c1", "Alice")},
			},
			gmproto.ListConversationsRequest_ARCHIVE: {
				{makeConv("c2", "Bob")},
			},
			gmproto.ListConversationsRequest_SPAM_BLOCKED: {
				{makeConv("c3", "Charlie")},
			},
		},
		messages: map[string][][]*gmproto.Message{
			"c1": {{makeMsg("m1", "c1", "hi", 100)}},
			"c2": {{makeMsg("m2", "c2", "hey", 200)}},
			"c3": {{makeMsg("m3", "c3", "yo", 300)}},
		},
	}

	a := newTestApp(t, mock)
	a.DeepBackfill()

	convos, _ := a.Store.ListConversations(50)
	if len(convos) != 3 {
		t.Fatalf("got %d conversations, want 3 (one per folder)", len(convos))
	}

	progress := a.GetBackfillProgress()
	if progress.FoldersScanned != 3 {
		t.Errorf("progress.FoldersScanned = %d, want 3", progress.FoldersScanned)
	}
}

func TestDeepBackfillMultiPageMultiFolder(t *testing.T) {
	mock := &mockGMClient{
		conversations: map[gmproto.ListConversationsRequest_Folder][][]*gmproto.Conversation{
			gmproto.ListConversationsRequest_INBOX: {
				{makeConv("c1", "Alice")},
				{makeConv("c2", "Bob")},
			},
			gmproto.ListConversationsRequest_ARCHIVE: {
				{makeConv("c3", "Charlie")},
				{makeConv("c4", "Diana")},
			},
		},
		messages: map[string][][]*gmproto.Message{
			"c1": {{makeMsg("m1", "c1", "hi", 100)}},
			"c2": {{makeMsg("m2", "c2", "hey", 200)}},
			"c3": {{makeMsg("m3", "c3", "yo", 300)}},
			"c4": {{makeMsg("m4", "c4", "sup", 400)}},
		},
	}

	a := newTestApp(t, mock)
	a.DeepBackfill()

	convos, _ := a.Store.ListConversations(50)
	if len(convos) != 4 {
		t.Fatalf("got %d conversations, want 4", len(convos))
	}
}

func TestDeepBackfillMessagePagination(t *testing.T) {
	mock := &mockGMClient{
		conversations: map[gmproto.ListConversationsRequest_Folder][][]*gmproto.Conversation{
			gmproto.ListConversationsRequest_INBOX: {
				{makeConv("c1", "Alice")},
			},
		},
		messages: map[string][][]*gmproto.Message{
			"c1": {
				{makeMsg("m1", "c1", "page1-a", 100), makeMsg("m2", "c1", "page1-b", 200)},
				{makeMsg("m3", "c1", "page2-a", 300), makeMsg("m4", "c1", "page2-b", 400)},
				{makeMsg("m5", "c1", "page3-a", 500)},
			},
		},
	}

	a := newTestApp(t, mock)
	a.DeepBackfill()

	msgs, _ := a.Store.GetMessagesByConversation("c1", 100)
	if len(msgs) != 5 {
		t.Fatalf("got %d messages, want 5 (3 pages)", len(msgs))
	}

	progress := a.GetBackfillProgress()
	if progress.MessagesFound != 5 {
		t.Errorf("progress.MessagesFound = %d, want 5", progress.MessagesFound)
	}
}

func TestDeepBackfillContactDiscovery(t *testing.T) {
	t.Setenv("OPENMESSAGES_BACKFILL_DISCOVER_ORPHANS", "1")
	mock := &mockGMClient{
		conversations: map[gmproto.ListConversationsRequest_Folder][][]*gmproto.Conversation{
			gmproto.ListConversationsRequest_INBOX: {
				{makeConv("c1", "Alice")},
			},
		},
		messages: map[string][][]*gmproto.Message{
			"c1":     {{makeMsg("m1", "c1", "hi", 100)}},
			"c-mary": {{makeMsg("m2", "c-mary", "old msg", 50)}},
		},
		contacts: []*gmproto.Contact{
			{
				Name:   "Mary",
				Number: &gmproto.ContactNumber{Number: "+14157934268"},
			},
		},
		getOrCreateResults: map[string]*gmproto.Conversation{
			"+14157934268": makeConv("c-mary", "Mary MacLeod"),
		},
	}

	a := newTestApp(t, mock)
	a.DeepBackfill()

	convos, _ := a.Store.ListConversations(50)
	if len(convos) != 2 {
		t.Fatalf("got %d conversations, want 2 (1 inbox + 1 contact)", len(convos))
	}

	progress := a.GetBackfillProgress()
	if progress.ContactsChecked != 1 {
		t.Errorf("progress.ContactsChecked = %d, want 1", progress.ContactsChecked)
	}
}

func TestDeepBackfillContactDiscoverySkipsAlreadySeen(t *testing.T) {
	t.Setenv("OPENMESSAGES_BACKFILL_DISCOVER_ORPHANS", "1")
	// Contact's phone maps to a conversation already found in INBOX
	mock := &mockGMClient{
		conversations: map[gmproto.ListConversationsRequest_Folder][][]*gmproto.Conversation{
			gmproto.ListConversationsRequest_INBOX: {
				{makeConv("c1", "Alice")},
			},
		},
		messages: map[string][][]*gmproto.Message{
			"c1": {{makeMsg("m1", "c1", "hi", 100)}},
		},
		contacts: []*gmproto.Contact{
			{
				Name:   "Alice",
				Number: &gmproto.ContactNumber{Number: "+15551234567"},
			},
		},
		getOrCreateResults: map[string]*gmproto.Conversation{
			"+15551234567": makeConv("c1", "Alice"), // same conv ID as inbox
		},
	}

	a := newTestApp(t, mock)
	a.DeepBackfill()

	convos, _ := a.Store.ListConversations(50)
	if len(convos) != 1 {
		t.Fatalf("got %d conversations, want 1 (contact maps to existing)", len(convos))
	}
}

// TestDeepBackfillSkipsPhaseCWhenOptOut confirms Phase C does NOT run when
// the env var is unset. The mock has a contact whose phone would map to a
// brand-new conversation; without orphan discovery enabled, that contact
// must not be queried via GetOrCreateConversation, so the conversation
// must not appear in the store.
func TestDeepBackfillSkipsPhaseCWhenOptOut(t *testing.T) {
	// Explicitly empty (default behavior).
	t.Setenv("OPENMESSAGES_BACKFILL_DISCOVER_ORPHANS", "")
	mock := &mockGMClient{
		conversations: map[gmproto.ListConversationsRequest_Folder][][]*gmproto.Conversation{
			gmproto.ListConversationsRequest_INBOX: {
				{makeConv("c1", "Alice")},
			},
		},
		messages: map[string][][]*gmproto.Message{
			"c1":     {{makeMsg("m1", "c1", "hi", 100)}},
			"c-mary": {{makeMsg("m2", "c-mary", "old msg", 50)}},
		},
		contacts: []*gmproto.Contact{
			{
				Name:   "Mary",
				Number: &gmproto.ContactNumber{Number: "+15555555555"},
			},
		},
		getOrCreateResults: map[string]*gmproto.Conversation{
			"+15555555555": makeConv("c-mary", "Mary"),
		},
	}

	a := newTestApp(t, mock)
	a.DeepBackfill()

	convos, _ := a.Store.ListConversations(50)
	if len(convos) != 1 {
		t.Fatalf("got %d conversations, want 1 (Phase C should be skipped)", len(convos))
	}
	progress := a.BackfillProgress.snapshot()
	if progress.ContactsChecked != 0 {
		t.Fatalf("got %d contacts checked, want 0 (Phase C should be skipped)", progress.ContactsChecked)
	}
}

func TestDeepBackfillFolderListError(t *testing.T) {
	mock := &mockGMClient{
		conversations: map[gmproto.ListConversationsRequest_Folder][][]*gmproto.Conversation{
			gmproto.ListConversationsRequest_INBOX: {
				{makeConv("c1", "Alice")},
			},
			// ARCHIVE will error
		},
		messages: map[string][][]*gmproto.Message{
			"c1": {{makeMsg("m1", "c1", "hi", 100)}},
		},
		listConvErrors: map[gmproto.ListConversationsRequest_Folder]error{
			gmproto.ListConversationsRequest_ARCHIVE: fmt.Errorf("server error"),
		},
	}

	a := newTestApp(t, mock)
	a.DeepBackfill()

	// INBOX should still work despite ARCHIVE failing
	convos, _ := a.Store.ListConversations(50)
	if len(convos) != 1 {
		t.Fatalf("got %d conversations, want 1 (INBOX should succeed despite ARCHIVE error)", len(convos))
	}

	progress := a.GetBackfillProgress()
	if progress.Errors < 1 {
		t.Errorf("expected at least 1 error, got %d", progress.Errors)
	}
}

func TestDeepBackfillMessageFetchError(t *testing.T) {
	mock := &mockGMClient{
		conversations: map[gmproto.ListConversationsRequest_Folder][][]*gmproto.Conversation{
			gmproto.ListConversationsRequest_INBOX: {
				{makeConv("c1", "Alice"), makeConv("c2", "Bob")},
			},
		},
		messages: map[string][][]*gmproto.Message{
			"c2": {{makeMsg("m2", "c2", "hey", 200)}},
		},
		fetchMsgErrors: map[string]error{
			"c1": fmt.Errorf("timeout"),
		},
	}

	a := newTestApp(t, mock)
	a.DeepBackfill()

	// c2's messages should still be fetched despite c1 error
	msgs, _ := a.Store.GetMessagesByConversation("c2", 100)
	if len(msgs) != 1 {
		t.Fatalf("got %d messages for c2, want 1", len(msgs))
	}

	progress := a.GetBackfillProgress()
	if progress.Errors < 1 {
		t.Errorf("expected at least 1 error, got %d", progress.Errors)
	}
}

func TestDeepBackfillGetOrCreateError(t *testing.T) {
	t.Setenv("OPENMESSAGES_BACKFILL_DISCOVER_ORPHANS", "1")
	mock := &mockGMClient{
		contacts: []*gmproto.Contact{
			{
				Name:   "Bad Contact",
				Number: &gmproto.ContactNumber{Number: "+10000000000"},
			},
		},
		getOrCreateErrs: map[string]error{
			"+10000000000": fmt.Errorf("not found"),
		},
	}

	a := newTestApp(t, mock)
	a.DeepBackfill()

	progress := a.GetBackfillProgress()
	if progress.Errors < 1 {
		t.Errorf("expected at least 1 error for failed GetOrCreate, got %d", progress.Errors)
	}
	if progress.ContactsChecked != 1 {
		t.Errorf("expected 1 contact checked, got %d", progress.ContactsChecked)
	}
}

func TestDeepBackfillDedupSameConvoInMultipleFolders(t *testing.T) {
	// Same conversation appears in both INBOX and ARCHIVE
	mock := &mockGMClient{
		conversations: map[gmproto.ListConversationsRequest_Folder][][]*gmproto.Conversation{
			gmproto.ListConversationsRequest_INBOX: {
				{makeConv("c1", "Alice")},
			},
			gmproto.ListConversationsRequest_ARCHIVE: {
				{makeConv("c1", "Alice")}, // same ID
			},
		},
		messages: map[string][][]*gmproto.Message{
			"c1": {{makeMsg("m1", "c1", "hi", 100)}},
		},
	}

	a := newTestApp(t, mock)
	a.DeepBackfill()

	convos, _ := a.Store.ListConversations(50)
	if len(convos) != 1 {
		t.Fatalf("got %d conversations, want 1 (dedup same conv in INBOX+ARCHIVE)", len(convos))
	}

	// Messages should only be fetched once
	progress := a.GetBackfillProgress()
	if progress.MessagesFound != 1 {
		t.Errorf("messages fetched %d times, want 1 (dedup)", progress.MessagesFound)
	}
}

func TestDeepBackfillProgressCallback(t *testing.T) {
	mock := &mockGMClient{
		conversations: map[gmproto.ListConversationsRequest_Folder][][]*gmproto.Conversation{
			gmproto.ListConversationsRequest_INBOX: {
				{makeConv("c1", "Alice")},
			},
		},
		messages: map[string][][]*gmproto.Message{
			"c1": {{makeMsg("m1", "c1", "hi", 100)}},
		},
	}

	a := newTestApp(t, mock)
	a.DeepBackfill()

	progress := a.GetBackfillProgress()
	if !progress.Running && progress.Phase != BackfillPhaseDone {
		t.Errorf("expected phase=%q after completion, got %q", BackfillPhaseDone, progress.Phase)
	}
	if progress.FoldersScanned != 3 { // always scans 3 folders
		t.Errorf("FoldersScanned = %d, want 3", progress.FoldersScanned)
	}
	if progress.ConversationsFound != 1 {
		t.Errorf("ConversationsFound = %d, want 1", progress.ConversationsFound)
	}
	if progress.MessagesFound != 1 {
		t.Errorf("MessagesFound = %d, want 1", progress.MessagesFound)
	}
}

func TestDeepBackfillEmptyFolders(t *testing.T) {
	mock := &mockGMClient{
		conversations: map[gmproto.ListConversationsRequest_Folder][][]*gmproto.Conversation{},
	}

	a := newTestApp(t, mock)
	a.DeepBackfill() // should not panic or error

	progress := a.GetBackfillProgress()
	if progress.ConversationsFound != 0 {
		t.Errorf("ConversationsFound = %d, want 0", progress.ConversationsFound)
	}
	if progress.Phase != BackfillPhaseDone {
		t.Errorf("Phase = %q, want %q", progress.Phase, BackfillPhaseDone)
	}
}

func TestDeepBackfillPublishesChangeNotifications(t *testing.T) {
	mock := &mockGMClient{
		conversations: map[gmproto.ListConversationsRequest_Folder][][]*gmproto.Conversation{
			gmproto.ListConversationsRequest_INBOX: {
				{makeConv("c1", "Alice")},
			},
		},
		messages: map[string][][]*gmproto.Message{
			"c1": {
				{makeMsg("m1", "c1", "hello", 100)},
			},
		},
	}

	a := newTestApp(t, mock)
	var (
		conversationChanges int
		messagesChangedFor  string
	)
	a.OnConversationsChange = func() {
		conversationChanges++
	}
	a.OnMessagesChange = func(conversationID string) {
		messagesChangedFor = conversationID
	}

	a.DeepBackfill()

	if conversationChanges != 1 {
		t.Fatalf("conversation change callback count = %d, want 1", conversationChanges)
	}
	if messagesChangedFor != "" {
		t.Fatalf("messages change callback conversation = %q, want global refresh", messagesChangedFor)
	}
}

func TestDeepBackfillTargetedPhoneBackfill(t *testing.T) {
	mock := &mockGMClient{
		getOrCreateResults: map[string]*gmproto.Conversation{
			"+14157934268": makeConv("c-mary", "Mary MacLeod"),
		},
		messages: map[string][][]*gmproto.Message{
			"c-mary": {
				{makeMsg("m1", "c-mary", "old msg 1", 50), makeMsg("m2", "c-mary", "old msg 2", 60)},
				{makeMsg("m3", "c-mary", "old msg 3", 70)},
			},
		},
	}

	a := newTestApp(t, mock)
	var (
		conversationChanges int
		messagesChangedFor  string
	)
	a.OnConversationsChange = func() {
		conversationChanges++
	}
	a.OnMessagesChange = func(conversationID string) {
		messagesChangedFor = conversationID
	}
	err := a.BackfillConversationByPhone("+14157934268")
	if err != nil {
		t.Fatalf("BackfillConversationByPhone: %v", err)
	}

	convos, _ := a.Store.ListConversations(50)
	if len(convos) != 1 {
		t.Fatalf("got %d conversations, want 1", len(convos))
	}
	if convos[0].Name != "Mary MacLeod" {
		t.Errorf("conversation name = %q, want Mary MacLeod", convos[0].Name)
	}

	msgs, _ := a.Store.GetMessagesByConversation("c-mary", 100)
	if len(msgs) != 3 {
		t.Fatalf("got %d messages, want 3 (2 pages)", len(msgs))
	}
	if conversationChanges != 1 {
		t.Fatalf("conversation change callback count = %d, want 1", conversationChanges)
	}
	if messagesChangedFor != "c-mary" {
		t.Fatalf("messages change callback conversation = %q, want c-mary", messagesChangedFor)
	}
}

func TestDeepBackfillNilClient(t *testing.T) {
	store, err := db.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	a := &App{
		Store:  store,
		Logger: zerolog.Nop(),
		// No Client or gmClient — both nil
	}

	// Should not panic
	a.DeepBackfill()

	progress := a.GetBackfillProgress()
	if progress.Phase == BackfillPhaseDone {
		t.Errorf("expected early return (not phase=%q) when client is nil", BackfillPhaseDone)
	}
}

func TestBackfillConversationByPhoneNilClient(t *testing.T) {
	store, err := db.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	a := &App{
		Store:  store,
		Logger: zerolog.Nop(),
	}

	err = a.BackfillConversationByPhone("+14157934268")
	if err == nil {
		t.Fatal("expected error when client is nil")
	}
}

func TestBackfillStoresConversationsAndMessages(t *testing.T) {
	store, err := db.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	a := &App{
		Store:  store,
		Logger: zerolog.Nop(),
	}

	// Without a real client, Backfill should return an error
	err = a.Backfill()
	if err == nil {
		t.Fatal("expected error when client is nil")
	}
}

func TestBackfillReturnsBusyWhenAnotherBackfillIsRunning(t *testing.T) {
	a := &App{}
	if !a.beginBackfill() {
		t.Fatal("expected to acquire backfill guard")
	}
	defer a.endBackfill()

	err := a.Backfill()
	if err == nil {
		t.Fatal("expected backfill to fail while another run is active")
	}
	if err.Error() != "backfill already running" {
		t.Fatalf("backfill error = %q, want %q", err.Error(), "backfill already running")
	}
}

func TestStartDeepBackfillReturnsFalseWhenBackfillIsRunning(t *testing.T) {
	a := &App{}
	if !a.beginBackfill() {
		t.Fatal("expected to acquire backfill guard")
	}
	defer a.endBackfill()

	if a.StartDeepBackfill() {
		t.Fatal("deep backfill should not start while another backfill is active")
	}
}

func TestStartRecentReconcileReturnsFalseWhenBackfillIsRunning(t *testing.T) {
	a := &App{}
	a.backfillRunning.Store(true)
	defer a.backfillRunning.Store(false)

	if a.StartRecentReconcile("listen_recovered") {
		t.Fatal("recent reconcile should not start while another backfill is active")
	}
}

func TestDeepBackfillAbortsOnFolderAuthExpired(t *testing.T) {
	mock := &mockGMClient{
		listConvErrors: map[gmproto.ListConversationsRequest_Folder]error{
			gmproto.ListConversationsRequest_INBOX: fmt.Errorf("HTTP 401: SESSION_COOKIE_INVALID"),
		},
	}
	a := newTestApp(t, mock)
	a.Connected.Store(true)

	var statusChanges int
	a.OnStatusChange = func(connected bool) {
		statusChanges++
		if connected {
			t.Fatal("auth-expired backfill should mark Google disconnected")
		}
	}

	a.DeepBackfill()

	if a.Connected.Load() {
		t.Fatal("Google connection should be marked disconnected")
	}
	if statusChanges != 1 {
		t.Fatalf("status change callbacks = %d, want 1", statusChanges)
	}
	if got := a.GoogleStatus().LastError; !strings.Contains(got, "session cookie expired") {
		t.Fatalf("last error = %q, want session cookie expired message", got)
	}
	progress := a.GetBackfillProgress()
	if progress.Errors != 1 {
		t.Fatalf("errors = %d, want 1", progress.Errors)
	}
	if progress.ConversationsFound != 0 {
		t.Fatalf("conversations found = %d, want 0", progress.ConversationsFound)
	}
}

func TestDeepBackfillAbortsOnMessageAuthExpired(t *testing.T) {
	mock := &mockGMClient{
		conversations: map[gmproto.ListConversationsRequest_Folder][][]*gmproto.Conversation{
			gmproto.ListConversationsRequest_INBOX: {
				{makeConv("c1", "Alice")},
			},
		},
		fetchMsgErrors: map[string]error{
			"c1": fmt.Errorf("Request had invalid authentication credentials"),
		},
	}
	a := newTestApp(t, mock)
	a.Connected.Store(true)

	a.DeepBackfill()

	if a.Connected.Load() {
		t.Fatal("Google connection should be marked disconnected")
	}
	if got := a.GoogleStatus().LastError; !strings.Contains(got, "session cookie expired") {
		t.Fatalf("last error = %q, want session cookie expired message", got)
	}
	progress := a.GetBackfillProgress()
	if progress.Errors != 1 {
		t.Fatalf("errors = %d, want 1", progress.Errors)
	}
	if progress.MessagesFound != 0 {
		t.Fatalf("messages found = %d, want 0", progress.MessagesFound)
	}
}

func TestRecentReconcileStoresRecentMessagesAndPublishesChanges(t *testing.T) {
	mock := &mockGMClient{
		conversations: map[gmproto.ListConversationsRequest_Folder][][]*gmproto.Conversation{
			gmproto.ListConversationsRequest_INBOX: {
				{makeConv("c1", "Alice")},
			},
		},
		messages: map[string][][]*gmproto.Message{
			"c1": {
				{makeMsg("m1", "c1", "newer hello", 100), makeMsg("m2", "c1", "newer follow-up", 200)},
			},
		},
	}

	a := newTestApp(t, mock)
	var (
		conversationChanges int
		messagesChangedFor  string
	)
	a.OnConversationsChange = func() {
		conversationChanges++
	}
	a.OnMessagesChange = func(conversationID string) {
		messagesChangedFor = conversationID
	}

	a.reconcileRecentConversations("listen_recovered")

	convos, err := a.Store.ListConversations(10)
	if err != nil {
		t.Fatalf("list conversations: %v", err)
	}
	if len(convos) != 1 {
		t.Fatalf("stored conversations = %d, want 1", len(convos))
	}

	msgs, err := a.Store.GetMessagesByConversation("c1", 10)
	if err != nil {
		t.Fatalf("get messages: %v", err)
	}
	if len(msgs) != 2 {
		t.Fatalf("stored messages = %d, want 2", len(msgs))
	}
	if conversationChanges != 1 {
		t.Fatalf("conversation change callback count = %d, want 1", conversationChanges)
	}
	if messagesChangedFor != "" {
		t.Fatalf("messages change callback conversation = %q, want global refresh", messagesChangedFor)
	}
}

func TestRecentReconcilePagesUntilItCrossesLocalBoundary(t *testing.T) {
	mock := &mockGMClient{
		conversations: map[gmproto.ListConversationsRequest_Folder][][]*gmproto.Conversation{
			gmproto.ListConversationsRequest_INBOX: {
				{makeConv("c1", "Alice")},
			},
		},
		messages: map[string][][]*gmproto.Message{
			"c1": {
				{makeMsg("m5", "c1", "latest", 500), makeMsg("m4", "c1", "newer", 400)},
				{makeMsg("m3", "c1", "middle", 300), makeMsg("m2", "c1", "older", 200), makeMsg("m1", "c1", "existing", 100)},
			},
		},
		fetchCalls: map[string]int{},
	}

	a := newTestApp(t, mock)
	if err := a.Store.UpsertConversation(&db.Conversation{
		ConversationID: "c1",
		Name:           "Alice",
		LastMessageTS:  100,
	}); err != nil {
		t.Fatalf("seed conversation: %v", err)
	}
	if err := a.Store.UpsertMessage(&db.Message{
		MessageID:      "m1",
		ConversationID: "c1",
		Body:           "existing",
		TimestampMS:    100,
	}); err != nil {
		t.Fatalf("seed boundary message: %v", err)
	}

	a.reconcileRecentConversations("listen_recovered")

	if mock.fetchCalls["c1"] != 2 {
		t.Fatalf("fetch call count = %d, want 2 pages to cross the local boundary", mock.fetchCalls["c1"])
	}

	msgs, err := a.Store.GetMessagesByConversation("c1", 10)
	if err != nil {
		t.Fatalf("get messages: %v", err)
	}
	if len(msgs) != 5 {
		t.Fatalf("stored messages = %d, want 5 after paging recovery", len(msgs))
	}
	if msgs[0].MessageID != "m5" {
		t.Fatalf("most recent message = %q, want m5", msgs[0].MessageID)
	}
}

func TestPendingMediaRefreshRetriesUntilMMSHydrates(t *testing.T) {
	placeholder := &gmproto.Message{
		MessageID:      "m1",
		ConversationID: "c1",
		Timestamp:      500 * 1000,
		Type:           3,
		MessageInfo: []*gmproto.MessageInfo{{
			Data: &gmproto.MessageInfo_MessageContent{
				MessageContent: &gmproto.MessageContent{Content: "Image from phone"},
			},
		}},
	}
	hydrated := &gmproto.Message{
		MessageID:      "m1",
		ConversationID: "c1",
		Timestamp:      500 * 1000,
		Type:           2,
		MessageInfo: []*gmproto.MessageInfo{{
			Data: &gmproto.MessageInfo_MediaContent{
				MediaContent: &gmproto.MediaContent{
					MediaID:       "media-123",
					MimeType:      "image/jpeg",
					DecryptionKey: []byte{0x01, 0x02},
				},
			},
		}},
	}

	mock := &mockGMClient{
		messages: map[string][][]*gmproto.Message{
			"c1": {{placeholder}},
		},
		fetchCalls: map[string]int{},
	}
	mock.afterFetchMessages = func(conversationID string, pageIdx int) {
		if conversationID == "c1" && pageIdx == 0 && mock.fetchCalls[conversationID] == 1 {
			mock.messages[conversationID] = [][]*gmproto.Message{{hydrated}}
		}
	}

	a := newTestApp(t, mock)
	var changed []string
	a.OnMessagesChange = func(conversationID string) {
		changed = append(changed, conversationID)
	}

	a.refreshPendingMediaMessageWithSchedule("c1", "m1", []time.Duration{0, 0})

	msg, err := a.Store.GetMessageByID("m1")
	if err != nil {
		t.Fatalf("GetMessageByID(): %v", err)
	}
	if msg == nil {
		t.Fatal("expected stored message")
	}
	if msg.MediaID != "media-123" {
		t.Fatalf("media_id = %q, want media-123", msg.MediaID)
	}
	if msg.MimeType != "image/jpeg" {
		t.Fatalf("mime_type = %q, want image/jpeg", msg.MimeType)
	}
	if len(changed) != 2 {
		t.Fatalf("messages change callbacks = %d, want 2 attempts", len(changed))
	}
	if mock.fetchCalls["c1"] != 2 {
		t.Fatalf("fetch call count = %d, want 2", mock.fetchCalls["c1"])
	}
}

func TestDeepBackfillStopsWhenClientChanges(t *testing.T) {
	replacement := &mockGMClient{}
	mock := &mockGMClient{
		conversations: map[gmproto.ListConversationsRequest_Folder][][]*gmproto.Conversation{
			gmproto.ListConversationsRequest_INBOX: {
				{makeConv("c1", "Alice")},
			},
		},
		messages: map[string][][]*gmproto.Message{
			"c1": {
				{makeMsg("m1", "c1", "page1-a", 100), makeMsg("m2", "c1", "page1-b", 200)},
				{makeMsg("m3", "c1", "page2-a", 300)},
			},
		},
		fetchCalls: map[string]int{},
	}

	a := newTestApp(t, mock)
	mock.afterFetchMessages = func(conversationID string, pageIdx int) {
		if conversationID == "c1" && pageIdx == 0 {
			a.gmClient = replacement
		}
	}

	a.DeepBackfill()

	msgs, err := a.Store.GetMessagesByConversation("c1", 100)
	if err != nil {
		t.Fatalf("get messages: %v", err)
	}
	if len(msgs) != 2 {
		t.Fatalf("got %d stored messages, want 2 from the first page only", len(msgs))
	}
	if mock.fetchCalls["c1"] != 1 {
		t.Fatalf("fetch call count = %d, want 1 before abort", mock.fetchCalls["c1"])
	}

	progress := a.GetBackfillProgress()
	if progress.MessagesFound != 2 {
		t.Fatalf("messages found = %d, want 2 before abort", progress.MessagesFound)
	}
	if progress.Phase != BackfillPhaseDone {
		t.Fatalf("phase = %q, want %q", progress.Phase, BackfillPhaseDone)
	}
}

func TestBackfillPopulatesDB(t *testing.T) {
	// Verify that after backfill stores conversations, they're queryable
	store, err := db.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	// Manually insert a conversation as if backfill ran
	store.UpsertConversation(&db.Conversation{
		ConversationID: "c1",
		Name:           "Alice",
		LastMessageTS:  1000,
	})
	store.UpsertMessage(&db.Message{
		MessageID:      "m1",
		ConversationID: "c1",
		Body:           "Hello from backfill",
		TimestampMS:    1000,
		SenderName:     "Alice",
	})

	convos, err := store.ListConversations(50)
	if err != nil {
		t.Fatal(err)
	}
	if len(convos) != 1 {
		t.Fatalf("got %d conversations, want 1", len(convos))
	}
	if convos[0].Name != "Alice" {
		t.Fatalf("got name %q, want Alice", convos[0].Name)
	}

	msgs, err := store.GetMessagesByConversation("c1", 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 1 {
		t.Fatalf("got %d messages, want 1", len(msgs))
	}
	if msgs[0].Body != "Hello from backfill" {
		t.Fatalf("got body %q", msgs[0].Body)
	}
}

func TestOrphanContactDiscoveryEnabled(t *testing.T) {
	cases := []struct {
		name string
		env  string
		want bool
	}{
		{"unset", "", false},
		{"empty", "", false},
		{"explicit zero", "0", false},
		{"explicit false", "false", false},
		{"no", "no", false},
		{"off", "off", false},
		{"one", "1", true},
		{"true", "true", true},
		{"True mixed case", "True", true},
		{"YES upper", "YES", true},
		{"on padded", "  on  ", true},
		{"unrecognized", "maybe", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("OPENMESSAGES_BACKFILL_DISCOVER_ORPHANS", tc.env)
			if got := orphanContactDiscoveryEnabled(); got != tc.want {
				t.Fatalf("orphanContactDiscoveryEnabled() = %v with env=%q, want %v", got, tc.env, tc.want)
			}
		})
	}
}

func singleInboxMock(convID, name string) *mockGMClient {
	return &mockGMClient{
		conversations: map[gmproto.ListConversationsRequest_Folder][][]*gmproto.Conversation{
			gmproto.ListConversationsRequest_INBOX: {{makeConv(convID, name)}},
		},
	}
}

func phoneLookupMock(phone, convID, name string) *mockGMClient {
	return &mockGMClient{
		getOrCreateResults: map[string]*gmproto.Conversation{
			phone: makeConv(convID, name),
		},
	}
}

func runScriptedDeepBackfill(t *testing.T, fetchFn func(call int, cursor *gmproto.Cursor) (*gmproto.ListMessagesResponse, error)) (*App, *scriptedCursorGM) {
	t.Helper()
	mock := singleInboxMock("c1", "Lisa")
	gm := &scriptedCursorGM{mockGMClient: mock, fetchFn: fetchFn}
	a := newTestApp(t, mock)
	a.gmClient = gm
	a.DeepBackfill()
	return a, gm
}

// scriptedCursorGM records every FetchMessages cursor and delegates paging to a
// caller-provided callback so tests can simulate mixed explicit/omitted cursors
// and buggy server pagination responses.
type scriptedCursorGM struct {
	*mockGMClient
	fetchFn func(call int, cursor *gmproto.Cursor) (*gmproto.ListMessagesResponse, error)

	mu      sync.Mutex
	calls   int
	cursors []string
}

func (g *scriptedCursorGM) FetchMessages(_ string, _ int64, cursor *gmproto.Cursor) (*gmproto.ListMessagesResponse, error) {
	g.mu.Lock()
	g.calls++
	call := g.calls
	if cursor == nil {
		g.cursors = append(g.cursors, "")
	} else {
		g.cursors = append(g.cursors, fmt.Sprintf("%s@%d", cursor.GetLastItemID(), cursor.GetLastItemTimestamp()))
	}
	g.mu.Unlock()
	return g.fetchFn(call, cursor)
}

func TestDeepBackfillSynthesizesCursorAfterExplicitCursorsStop(t *testing.T) {
	a, gm := runScriptedDeepBackfill(t, func(call int, cursor *gmproto.Cursor) (*gmproto.ListMessagesResponse, error) {
		switch call {
		case 1:
			return &gmproto.ListMessagesResponse{
				Messages: []*gmproto.Message{makeMsg("m7", "c1", "7", 700), makeMsg("m6", "c1", "6", 600)},
				Cursor:   &gmproto.Cursor{LastItemID: "explicit_1"},
			}, nil
		case 2:
			// Explicit cursor page whose own Cursor is omitted, mimicking Google
			// Messages dropping resp.Cursor after the first few pages.
			return &gmproto.ListMessagesResponse{
				Messages: []*gmproto.Message{makeMsg("m5", "c1", "5", 500), makeMsg("m4", "c1", "4", 400)},
			}, nil
		case 3:
			if cursor.GetLastItemID() != "m4" || cursor.GetLastItemTimestamp() != 400 {
				return nil, fmt.Errorf("unexpected cursor on call 3: %+v", cursor)
			}
			return &gmproto.ListMessagesResponse{
				Messages: []*gmproto.Message{makeMsg("m3", "c1", "3", 300), makeMsg("m2", "c1", "2", 200)},
			}, nil
		case 4:
			if cursor.GetLastItemID() != "m2" || cursor.GetLastItemTimestamp() != 200 {
				return nil, fmt.Errorf("unexpected cursor on call 4: %+v", cursor)
			}
			return &gmproto.ListMessagesResponse{
				Messages: []*gmproto.Message{makeMsg("m1", "c1", "1", 100)},
			}, nil
		default:
			return &gmproto.ListMessagesResponse{}, nil
		}
	})

	wantCursors := []string{"", "explicit_1@0", "m4@400", "m2@200", "m1@100"}
	if strings.Join(gm.cursors, ",") != strings.Join(wantCursors, ",") {
		t.Fatalf("request cursors = %v, want %v", gm.cursors, wantCursors)
	}
	if got := legacyIDs(t, a, "c1"); got != "m1,m2,m3,m4,m5,m6,m7" {
		t.Fatalf("stored IDs = %q, want m1..m7", got)
	}
	progress := a.GetBackfillProgress()
	if progress.Errors != 0 || progress.MessagesFound != 7 {
		t.Fatalf("progress = %+v, want 7 messages and 0 errors", progress)
	}
}

func TestBackfillConversationByPhoneSynthesizesCursorWhenOmitted(t *testing.T) {
	mock := phoneLookupMock("+14157934268", "c1", "Lisa")
	gm := &idCursorGM{
		mockGMClient: mock,
		pageSize:     2,
		all: []*gmproto.Message{
			makeMsg("m4", "c1", "4", 300),
			makeMsg("m3", "c1", "3", 200),
			makeMsg("m2", "c1", "2", 200),
			makeMsg("m1", "c1", "1", 100),
		},
	}

	a := newTestApp(t, mock)
	a.gmClient = gm
	if err := a.BackfillConversationByPhone("+14157934268"); err != nil {
		t.Fatalf("BackfillConversationByPhone: %v", err)
	}

	if want := []string{"", "m3", "m1"}; strings.Join(gm.cursors, ",") != strings.Join(want, ",") {
		t.Fatalf("request cursors = %v, want %v", gm.cursors, want)
	}
	if got := legacyIDs(t, a, "c1"); got != "m1,m2,m3,m4" {
		t.Fatalf("stored IDs = %q, want m1,m2,m3,m4 (including same-ms tie m2)", got)
	}
}

func TestDeepBackfillAndPhoneBackfillTerminateWithoutLooping(t *testing.T) {
	t.Run("ignored cursor repeats oldest page", func(t *testing.T) {
		for _, mode := range []string{"deep", "phone"} {
			t.Run(mode, func(t *testing.T) {
				mock := singleInboxMock("c1", "Lisa")
				mock.getOrCreateResults = map[string]*gmproto.Conversation{
					"+14157934268": makeConv("c1", "Lisa"),
				}
				mock.messages = map[string][][]*gmproto.Message{
					"c1": {{makeMsg("m2", "c1", "2", 200), makeMsg("m1", "c1", "1", 100)}},
				}
				mock.fetchCalls = map[string]int{}

				a := newTestApp(t, mock)
				if mode == "deep" {
					a.DeepBackfill()
					progress := a.GetBackfillProgress()
					if progress.Errors != 0 || progress.MessagesFound != 2 {
						t.Fatalf("progress = %+v, want 2 messages and 0 errors", progress)
					}
				} else if err := a.BackfillConversationByPhone("+14157934268"); err != nil {
					t.Fatalf("BackfillConversationByPhone: %v", err)
				}
				if got := mock.fetchCalls["c1"]; got != 2 {
					t.Fatalf("FetchMessages calls = %d, want 2 (initial page + 1 probe)", got)
				}
				if got := legacyIDs(t, a, "c1"); got != "m1,m2" {
					t.Fatalf("stored IDs = %q, want m1,m2", got)
				}
			})
		}
	})

	t.Run("no positive timestamp stops after first page", func(t *testing.T) {
		mock := singleInboxMock("c1", "Lisa")
		mock.messages = map[string][][]*gmproto.Message{
			"c1": {{makeMsg("m0", "c1", "no ts", 0)}},
		}
		mock.fetchCalls = map[string]int{}
		a := newTestApp(t, mock)
		a.DeepBackfill()

		if got := mock.fetchCalls["c1"]; got != 1 {
			t.Fatalf("FetchMessages calls = %d, want 1", got)
		}
		if got := legacyIDs(t, a, "c1"); got != "m0" {
			t.Fatalf("stored IDs = %q, want m0", got)
		}
		progress := a.GetBackfillProgress()
		if progress.Errors != 0 || progress.MessagesFound != 1 {
			t.Fatalf("progress = %+v, want 1 message and 0 errors", progress)
		}
	})

	t.Run("empty non-nil cursor treated as missing cursor", func(t *testing.T) {
		a, gm := runScriptedDeepBackfill(t, func(call int, _ *gmproto.Cursor) (*gmproto.ListMessagesResponse, error) {
			if call == 1 {
				return &gmproto.ListMessagesResponse{
					Messages: []*gmproto.Message{makeMsg("m2", "c1", "2", 200)},
					Cursor:   &gmproto.Cursor{},
				}, nil
			}
			if call == 2 {
				return &gmproto.ListMessagesResponse{
					Messages: []*gmproto.Message{makeMsg("m1", "c1", "1", 100)},
					Cursor:   &gmproto.Cursor{},
				}, nil
			}
			return &gmproto.ListMessagesResponse{}, nil
		})

		if want := []string{"", "m2@200", "m1@100"}; strings.Join(gm.cursors, ",") != strings.Join(want, ",") {
			t.Fatalf("request cursors = %v, want %v", gm.cursors, want)
		}
		if got := legacyIDs(t, a, "c1"); got != "m1,m2" {
			t.Fatalf("stored IDs = %q, want m1,m2", got)
		}
		if progress := a.GetBackfillProgress(); progress.Errors != 0 || progress.MessagesFound != 2 {
			t.Fatalf("progress = %+v, want 2 messages and 0 errors", progress)
		}
	})

	t.Run("repeated explicit cursor stops immediately", func(t *testing.T) {
		for _, mode := range []string{"deep", "phone"} {
			t.Run(mode, func(t *testing.T) {
				mock := singleInboxMock("c1", "Lisa")
				mock.getOrCreateResults = map[string]*gmproto.Conversation{
					"+14157934268": makeConv("c1", "Lisa"),
				}
				gm := &scriptedCursorGM{
					mockGMClient: mock,
					fetchFn: func(call int, _ *gmproto.Cursor) (*gmproto.ListMessagesResponse, error) {
						id := fmt.Sprintf("m%d", call)
						return &gmproto.ListMessagesResponse{
							Messages: []*gmproto.Message{makeMsg(id, "c1", id, int64(1000-call))},
							Cursor:   &gmproto.Cursor{LastItemID: "stuck", LastItemTimestamp: 999},
						}, nil
					},
				}
				a := newTestApp(t, mock)
				a.gmClient = gm
				if mode == "deep" {
					a.DeepBackfill()
					progress := a.GetBackfillProgress()
					if progress.Errors != 0 || progress.MessagesFound != 2 {
						t.Fatalf("progress = %+v, want 2 messages and 0 errors", progress)
					}
				} else if err := a.BackfillConversationByPhone("+14157934268"); err != nil {
					t.Fatalf("BackfillConversationByPhone: %v", err)
				}
				if want := []string{"", "stuck@999"}; strings.Join(gm.cursors, ",") != strings.Join(want, ",") {
					t.Fatalf("request cursors = %v, want %v", gm.cursors, want)
				}
				if got := legacyIDs(t, a, "c1"); got != "m1,m2" {
					t.Fatalf("stored IDs = %q, want m1,m2", got)
				}
			})
		}
	})

	t.Run("repeated synthesized cursor stops cleanly", func(t *testing.T) {
		a, gm := runScriptedDeepBackfill(t, func(call int, _ *gmproto.Cursor) (*gmproto.ListMessagesResponse, error) {
			if call == 1 {
				return &gmproto.ListMessagesResponse{
					Messages: []*gmproto.Message{makeMsg("m2", "c1", "2", 200)},
				}, nil
			}
			// Page 2 ignores synthesized cursor m2@200 and overlaps m2 while
			// returning a newer clock-skewed message; oldestCursorAnchor must keep
			// m2@200, which seenCursors catches immediately without looping.
			return &gmproto.ListMessagesResponse{
				Messages: []*gmproto.Message{
					makeMsg("m_skew", "c1", "skew", 500),
					makeMsg("m2", "c1", "2", 200),
				},
			}, nil
		})

		if want := []string{"", "m2@200"}; strings.Join(gm.cursors, ",") != strings.Join(want, ",") {
			t.Fatalf("request cursors = %v, want %v", gm.cursors, want)
		}
		if got := legacyIDs(t, a, "c1"); got != "m2,m_skew" {
			t.Fatalf("stored IDs = %q, want m2,m_skew", got)
		}
		if progress := a.GetBackfillProgress(); progress.Errors != 0 || progress.MessagesFound != 2 {
			t.Fatalf("progress = %+v, want 2 messages and 0 errors", progress)
		}
	})

	t.Run("overlapping page with unseen zero-timestamp message anchors on raw page", func(t *testing.T) {
		a, gm := runScriptedDeepBackfill(t, func(call int, cursor *gmproto.Cursor) (*gmproto.ListMessagesResponse, error) {
			switch call {
			case 1:
				return &gmproto.ListMessagesResponse{
					Messages: []*gmproto.Message{
						makeMsg("m5", "c1", "5", 500),
						makeMsg("m4", "c1", "4", 400),
						makeMsg("m3", "c1", "3", 300),
					},
					Cursor: &gmproto.Cursor{LastItemID: "explicit_1"},
				}, nil
			case 2:
				return &gmproto.ListMessagesResponse{
					Messages: []*gmproto.Message{
						makeMsg("m4", "c1", "4", 400),
						makeMsg("m3", "c1", "3", 300),
						makeMsg("m2_zero", "c1", "2-zero", 0),
					},
				}, nil
			case 3:
				if cursor.GetLastItemID() != "m3" || cursor.GetLastItemTimestamp() != 300 {
					return nil, fmt.Errorf("unexpected cursor on call 3: %+v", cursor)
				}
				return &gmproto.ListMessagesResponse{
					Messages: []*gmproto.Message{makeMsg("m1", "c1", "1", 100)},
				}, nil
			default:
				return &gmproto.ListMessagesResponse{}, nil
			}
		})

		if want := []string{"", "explicit_1@0", "m3@300", "m1@100"}; strings.Join(gm.cursors, ",") != strings.Join(want, ",") {
			t.Fatalf("request cursors = %v, want %v", gm.cursors, want)
		}
		if got := legacyIDs(t, a, "c1"); got != "m1,m2_zero,m3,m4,m5" {
			t.Fatalf("stored IDs = %q, want m1,m2_zero,m3,m4,m5", got)
		}
		if progress := a.GetBackfillProgress(); progress.Errors != 0 || progress.MessagesFound != 5 {
			t.Fatalf("progress = %+v, want 5 messages and 0 errors", progress)
		}
	})

	t.Run("overlapping page with newer clock-skewed message avoids jumping backwards", func(t *testing.T) {
		a, gm := runScriptedDeepBackfill(t, func(call int, cursor *gmproto.Cursor) (*gmproto.ListMessagesResponse, error) {
			switch call {
			case 1:
				return &gmproto.ListMessagesResponse{
					Messages: []*gmproto.Message{
						makeMsg("m3", "c1", "3", 300),
						makeMsg("m2", "c1", "2", 200),
					},
					Cursor: &gmproto.Cursor{LastItemID: "explicit_1"},
				}, nil
			case 2:
				return &gmproto.ListMessagesResponse{
					Messages: []*gmproto.Message{
						makeMsg("m_skew", "c1", "skew", 500),
						makeMsg("m3", "c1", "3", 300),
						makeMsg("m2", "c1", "2", 200),
					},
				}, nil
			case 3:
				if cursor.GetLastItemID() != "m2" || cursor.GetLastItemTimestamp() != 200 {
					return nil, fmt.Errorf("unexpected cursor on call 3: %+v", cursor)
				}
				return &gmproto.ListMessagesResponse{
					Messages: []*gmproto.Message{makeMsg("m1", "c1", "1", 100)},
				}, nil
			default:
				return &gmproto.ListMessagesResponse{}, nil
			}
		})

		if want := []string{"", "explicit_1@0", "m2@200", "m1@100"}; strings.Join(gm.cursors, ",") != strings.Join(want, ",") {
			t.Fatalf("request cursors = %v, want %v", gm.cursors, want)
		}
		if got := legacyIDs(t, a, "c1"); got != "m1,m2,m3,m_skew" {
			t.Fatalf("stored IDs = %q, want m1,m2,m3,m_skew", got)
		}
		if progress := a.GetBackfillProgress(); progress.Errors != 0 || progress.MessagesFound != 4 {
			t.Fatalf("progress = %+v, want 4 messages and 0 errors", progress)
		}
	})

	t.Run("overlapping unseen non-empty tie beats seen tie at page bottom", func(t *testing.T) {
		a, gm := runScriptedDeepBackfill(t, func(call int, cursor *gmproto.Cursor) (*gmproto.ListMessagesResponse, error) {
			switch call {
			case 1:
				return &gmproto.ListMessagesResponse{
					Messages: []*gmproto.Message{
						makeMsg("m3", "c1", "3", 300),
						makeMsg("m2", "c1", "2", 200),
					},
					Cursor: &gmproto.Cursor{LastItemID: "explicit_1"},
				}, nil
			case 2:
				// Unseen tie m1_tie appears before seen m2 on the raw page; fallback
				// anchor must prefer unseen m1_tie@200 over already-seen m2@200.
				return &gmproto.ListMessagesResponse{
					Messages: []*gmproto.Message{
						makeMsg("m1_tie", "c1", "1-tie", 200),
						makeMsg("m2", "c1", "2", 200),
					},
				}, nil
			case 3:
				if cursor.GetLastItemID() != "m1_tie" || cursor.GetLastItemTimestamp() != 200 {
					return nil, fmt.Errorf("expected unseen tie anchor m1_tie@200, got %+v", cursor)
				}
				return &gmproto.ListMessagesResponse{
					Messages: []*gmproto.Message{makeMsg("m0", "c1", "0", 100)},
				}, nil
			default:
				return &gmproto.ListMessagesResponse{}, nil
			}
		})

		if want := []string{"", "explicit_1@0", "m1_tie@200", "m0@100"}; strings.Join(gm.cursors, ",") != strings.Join(want, ",") {
			t.Fatalf("request cursors = %v, want %v", gm.cursors, want)
		}
		if got := legacyIDs(t, a, "c1"); got != "m0,m1_tie,m2,m3" {
			t.Fatalf("stored IDs = %q, want m0,m1_tie,m2,m3", got)
		}
		if progress := a.GetBackfillProgress(); progress.Errors != 0 || progress.MessagesFound != 4 {
			t.Fatalf("progress = %+v, want 4 messages and 0 errors", progress)
		}
	})

	t.Run("overlapping unseen empty-ID tie does not displace seen non-empty anchor", func(t *testing.T) {
		a, gm := runScriptedDeepBackfill(t, func(call int, cursor *gmproto.Cursor) (*gmproto.ListMessagesResponse, error) {
			switch call {
			case 1:
				return &gmproto.ListMessagesResponse{
					Messages: []*gmproto.Message{
						makeMsg("m3", "c1", "3", 300),
						makeMsg("m2", "c1", "2", 200),
					},
					Cursor: &gmproto.Cursor{LastItemID: "explicit_1"},
				}, nil
			case 2:
				// Unseen message has empty MessageID at 200ms; seen m2@200 on raw page
				// must stay the fallback anchor rather than emitting LastItemID: "".
				return &gmproto.ListMessagesResponse{
					Messages: []*gmproto.Message{
						makeMsg("m2", "c1", "2", 200),
						makeMsg("", "c1", "empty-tie", 200),
					},
				}, nil
			case 3:
				if cursor.GetLastItemID() != "m2" || cursor.GetLastItemTimestamp() != 200 {
					return nil, fmt.Errorf("expected non-empty anchor m2@200, got %+v", cursor)
				}
				return &gmproto.ListMessagesResponse{
					Messages: []*gmproto.Message{makeMsg("m1", "c1", "1", 100)},
				}, nil
			default:
				return &gmproto.ListMessagesResponse{}, nil
			}
		})

		if want := []string{"", "explicit_1@0", "m2@200", "m1@100"}; strings.Join(gm.cursors, ",") != strings.Join(want, ",") {
			t.Fatalf("request cursors = %v, want %v", gm.cursors, want)
		}
		if got := legacyIDs(t, a, "c1"); got != ",m1,m2,m3" {
			t.Fatalf("stored IDs = %q, want ,m1,m2,m3", got)
		}
		if progress := a.GetBackfillProgress(); progress.Errors != 0 || progress.MessagesFound != 4 {
			t.Fatalf("progress = %+v, want 4 messages and 0 errors", progress)
		}
	})

	t.Run("same-page duplicate IDs and empty IDs", func(t *testing.T) {
		a, gm := runScriptedDeepBackfill(t, func(call int, cursor *gmproto.Cursor) (*gmproto.ListMessagesResponse, error) {
			switch call {
			case 1:
				// Nil entry, duplicate m2, and empty-ID messages both before and after m2 at 200ms.
				return &gmproto.ListMessagesResponse{
					Messages: []*gmproto.Message{
						nil,
						makeMsg("", "c1", "empty-before", 200),
						makeMsg("m2", "c1", "2", 200),
						makeMsg("m2", "c1", "2-dup", 200),
						makeMsg("", "c1", "empty-after", 200),
					},
				}, nil
			case 2:
				if cursor.GetLastItemID() != "m2" || cursor.GetLastItemTimestamp() != 200 {
					return nil, fmt.Errorf("expected non-empty anchor m2@200, got %+v", cursor)
				}
				return &gmproto.ListMessagesResponse{
					Messages: []*gmproto.Message{makeMsg("m1", "c1", "1", 100)},
				}, nil
			default:
				return &gmproto.ListMessagesResponse{}, nil
			}
		})

		if want := []string{"", "m2@200", "m1@100"}; strings.Join(gm.cursors, ",") != strings.Join(want, ",") {
			t.Fatalf("request cursors = %v, want %v", gm.cursors, want)
		}
		if got := legacyIDs(t, a, "c1"); got != ",m1,m2" {
			t.Fatalf("stored IDs = %q, want ,m1,m2", got)
		}
		m2, err := a.Store.GetMessageByID("m2")
		if err != nil || m2 == nil || m2.Body != "2" {
			t.Fatalf("stored m2 = %+v (err=%v), want body %q without overwriting with duplicate", m2, err, "2")
		}
		progress := a.GetBackfillProgress()
		if progress.Errors != 0 || progress.MessagesFound != 4 {
			t.Fatalf("progress = %+v, want 4 messages (m2 once + 2 empty-ID + m1) and 0 errors", progress)
		}
	})
}

func TestBackfillConversationByPhoneErrorPropagationAndProgressIsolation(t *testing.T) {
	t.Run("non-auth fetch error on later page preserves earlier pages and isolates progress", func(t *testing.T) {
		mock := phoneLookupMock("+14157934268", "c1", "Lisa")
		gm := &scriptedCursorGM{
			mockGMClient: mock,
			fetchFn: func(call int, _ *gmproto.Cursor) (*gmproto.ListMessagesResponse, error) {
				if call == 1 {
					return &gmproto.ListMessagesResponse{
						Messages: []*gmproto.Message{makeMsg("m2", "c1", "2", 200)},
					}, nil
				}
				return nil, fmt.Errorf("boom")
			},
		}
		a := newTestApp(t, mock)
		a.gmClient = gm
		var convChanges int
		var msgConv string
		a.OnConversationsChange = func() { convChanges++ }
		a.OnMessagesChange = func(id string) { msgConv = id }

		err := a.BackfillConversationByPhone("+14157934268")
		if err == nil || !strings.Contains(err.Error(), "fetch messages c1: boom") {
			t.Fatalf("BackfillConversationByPhone() error = %v, want wrapped fetch error", err)
		}
		if got := legacyIDs(t, a, "c1"); got != "m2" {
			t.Fatalf("stored IDs = %q, want m2 from page 1", got)
		}
		if convChanges != 1 || msgConv != "c1" {
			t.Fatalf("change callbacks = (%d, %q), want (1, c1)", convChanges, msgConv)
		}
		if progress := a.GetBackfillProgress(); progress.Errors != 0 {
			t.Fatalf("phone backfill mutated App.BackfillProgress: %+v", progress)
		}
	})

	t.Run("auth error marks disconnected without mutating App.BackfillProgress", func(t *testing.T) {
		mock := phoneLookupMock("+14157934268", "c1", "Lisa")
		gm := &scriptedCursorGM{
			mockGMClient: mock,
			fetchFn: func(_ int, _ *gmproto.Cursor) (*gmproto.ListMessagesResponse, error) {
				return nil, fmt.Errorf("HTTP 401: SESSION_COOKIE_INVALID")
			},
		}
		a := newTestApp(t, mock)
		a.gmClient = gm
		a.Connected.Store(true)

		err := a.BackfillConversationByPhone("+14157934268")
		if err == nil || !strings.Contains(err.Error(), "SESSION_COOKIE_INVALID") {
			t.Fatalf("BackfillConversationByPhone() error = %v, want auth error", err)
		}
		if a.Connected.Load() {
			t.Fatal("Google connection should be marked disconnected on 401")
		}
		if got := a.GoogleStatus().LastError; !strings.Contains(got, "session cookie expired") {
			t.Fatalf("last error = %q, want session cookie expired message", got)
		}
		if progress := a.GetBackfillProgress(); progress.Errors != 0 {
			t.Fatalf("phone backfill mutated App.BackfillProgress: %+v", progress)
		}
	})
}

func TestDeepBackfillAndPhoneBackfillStopAtPageLimit(t *testing.T) {
	saved := deepBackfillMaxPages
	if saved != 2000 {
		t.Fatalf("deepBackfillMaxPages = %d, want 2000", saved)
	}
	// Lower deepBackfillMaxPages from 2000 to 8 to keep -race runs fast; this
	// exercises the cutoff against the var rather than proving paging runs all
	// 2,000 production pages.
	deepBackfillMaxPages = 8
	t.Cleanup(func() { deepBackfillMaxPages = saved })

	for _, mode := range []string{"deep", "phone"} {
		t.Run(mode, func(t *testing.T) {
			mock := singleInboxMock("c1", "Lisa")
			mock.getOrCreateResults = map[string]*gmproto.Conversation{
				"+14157934268": makeConv("c1", "Lisa"),
			}
			gm := &endlessGM{
				mockGMClient:     mock,
				convID:           "c1",
				maxPages:         deepBackfillMaxPages + 10,
				baseTS:           1_000_000,
				includeTimestamp: true,
			}
			a := newTestApp(t, mock)
			a.gmClient = gm

			if mode == "deep" {
				a.DeepBackfill()
				progress := a.GetBackfillProgress()
				if progress.Errors != 1 || !strings.Contains(strings.Join(progress.ErrorDetails, " "), "page limit") {
					t.Fatalf("progress = %+v, want one page-limit error", progress)
				}
				if progress.MessagesFound != deepBackfillMaxPages {
					t.Fatalf("messages found = %d, want %d", progress.MessagesFound, deepBackfillMaxPages)
				}
			} else {
				err := a.BackfillConversationByPhone("+14157934268")
				if err == nil || !strings.Contains(err.Error(), "page limit") {
					t.Fatalf("BackfillConversationByPhone() error = %v, want page limit error", err)
				}
				if progress := a.GetBackfillProgress(); progress.Errors != 0 {
					t.Fatalf("phone backfill polluted App.BackfillProgress: %+v", progress)
				}
			}
			if gm.pages != deepBackfillMaxPages {
				t.Fatalf("pages fetched = %d, want %d", gm.pages, deepBackfillMaxPages)
			}
			msgs, err := a.Store.GetMessagesByConversation("c1", deepBackfillMaxPages+10)
			if err != nil {
				t.Fatalf("GetMessagesByConversation: %v", err)
			}
			if len(msgs) != deepBackfillMaxPages {
				t.Fatalf("stored messages = %d, want %d", len(msgs), deepBackfillMaxPages)
			}
		})
	}
}

func TestAppStoreMessageReconcilesTmpPlaceholders(t *testing.T) {
	a := newTestApp(t, &mockGMClient{})
	if err := a.Store.UpsertConversation(&db.Conversation{
		ConversationID: "c1",
		Name:           "Alice",
		SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}

	const wireUUID = "33333333-4444-4555-8666-777777777777"
	if err := a.Store.RegisterOutgoingTmpAlias(wireUUID, "tmp_backfill_alias"); err != nil {
		t.Fatal(err)
	}
	for _, m := range []*db.Message{
		{MessageID: "tmp_backfill_alias", ConversationID: "c1", Body: "via alias", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: 1000},
		{MessageID: "tmp_backfill_untagged_1", ConversationID: "c1", Body: "same", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: 2000},
		{MessageID: "tmp_backfill_untagged_2", ConversationID: "c1", Body: "same", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: 2500},
	} {
		if err := a.Store.UpsertMessage(m); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Backfill / reconcile receives echo carrying wireUUID.
	a.storeMessage(&gmproto.Message{
		MessageID:      "19001",
		ConversationID: "c1",
		Timestamp:      1500 * 1000,
		TmpID:          wireUUID,
		SenderParticipant: &gmproto.Participant{
			IsMe: true, FullName: "Me", ID: &gmproto.SmallInfo{Number: "+15550001111"},
		},
		MessageStatus: &gmproto.MessageStatus{Status: gmproto.MessageStatusType_OUTGOING_DELIVERED},
		MessageInfo: []*gmproto.MessageInfo{{
			Data: &gmproto.MessageInfo_MessageContent{MessageContent: &gmproto.MessageContent{Content: "via alias"}},
		}},
	})
	if m, _ := a.Store.GetMessageByID("tmp_backfill_alias"); m != nil {
		t.Fatalf("tmp_backfill_alias should be removed by storeMessage: %+v", m)
	}

	// 2. Backfill / reconcile receives untagged fresh echo -> removes only tmp_backfill_untagged_1.
	a.storeMessage(&gmproto.Message{
		MessageID:      "19002",
		ConversationID: "c1",
		Timestamp:      2200 * 1000,
		SenderParticipant: &gmproto.Participant{
			IsMe: true, FullName: "Me", ID: &gmproto.SmallInfo{Number: "+15550001111"},
		},
		MessageStatus: &gmproto.MessageStatus{Status: gmproto.MessageStatusType_OUTGOING_DELIVERED},
		MessageInfo: []*gmproto.MessageInfo{{
			Data: &gmproto.MessageInfo_MessageContent{MessageContent: &gmproto.MessageContent{Content: "same"}},
		}},
	})
	if m, _ := a.Store.GetMessageByID("tmp_backfill_untagged_1"); m != nil {
		t.Fatalf("tmp_backfill_untagged_1 should be removed: %+v", m)
	}
	if m, _ := a.Store.GetMessageByID("tmp_backfill_untagged_2"); m == nil {
		t.Fatal("tmp_backfill_untagged_2 should remain until its own echo arrives")
	}

	// 3. Re-fetching 19002 (already existed) must NOT consume tmp_backfill_untagged_2.
	a.storeMessage(&gmproto.Message{
		MessageID:      "19002",
		ConversationID: "c1",
		Timestamp:      2200 * 1000,
		SenderParticipant: &gmproto.Participant{
			IsMe: true, FullName: "Me", ID: &gmproto.SmallInfo{Number: "+15550001111"},
		},
		MessageStatus: &gmproto.MessageStatus{Status: gmproto.MessageStatusType_OUTGOING_DISPLAYED},
		MessageInfo: []*gmproto.MessageInfo{{
			Data: &gmproto.MessageInfo_MessageContent{MessageContent: &gmproto.MessageContent{Content: "same"}},
		}},
	})
	if m, _ := a.Store.GetMessageByID("tmp_backfill_untagged_2"); m == nil {
		t.Fatal("re-fetched 19002 must not delete tmp_backfill_untagged_2")
	}
}

func TestUntaggedEchoDuringDispatchDoesNotCreateDuplicate(t *testing.T) {
	store, err := db.New(filepath.Join(t.TempDir(), "untagged-race.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	const convID = "conv-untagged-race"
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: convID, Name: "Alice", SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}

	handler := &client.EventHandler{Store: store, Logger: zerolog.Nop()}
	nowMS := time.Now().UnixMilli()

	// Pre-existing phone-sent identical body MUST NOT consume the upcoming dispatch.
	handler.Handle(&libgm.WrappedMessage{
		Message: &gmproto.Message{
			MessageID:      "phone-preexisting",
			ConversationID: convID,
			Timestamp:      (nowMS - 1500) * 1000,
			MessageStatus:  &gmproto.MessageStatus{Status: gmproto.MessageStatusType_OUTGOING_DELIVERED},
			MessageInfo: []*gmproto.MessageInfo{{
				Data: &gmproto.MessageInfo_MessageContent{MessageContent: &gmproto.MessageContent{Content: "hello"}},
			}},
		},
	})

	dispatch, resp, err := DispatchGoogleWithTmpAlias(store, zerolog.Nop(), convID, "tmp_mx_race4", func(wireTmpID string) (*gmproto.SendMessageResponse, error) {
		handler.Handle(&libgm.WrappedMessage{
			Message: &gmproto.Message{
				MessageID:      "canon-race4",
				ConversationID: convID,
				TmpID:          "",
				Timestamp:      (nowMS + 300) * 1000,
				MessageStatus:  &gmproto.MessageStatus{Status: gmproto.MessageStatusType_OUTGOING_COMPLETE},
				MessageInfo: []*gmproto.MessageInfo{{
					Data: &gmproto.MessageInfo_MessageContent{MessageContent: &gmproto.MessageContent{Content: "hello"}},
				}},
			},
		})
		return &gmproto.SendMessageResponse{Status: gmproto.SendMessageResponse_SUCCESS}, nil
	})
	if err != nil || resp == nil {
		t.Fatalf("dispatch failed: %v", err)
	}

	resolvedID, err := store.RecordOutgoingMessageForWireTmpID(&db.Message{
		MessageID:      dispatch.LocalMessageID,
		ConversationID: convID,
		Body:           "hello",
		IsFromMe:       true,
		TimestampMS:    nowMS,
		Status:         "OUTGOING_SENDING",
		SourcePlatform: "sms",
	}, dispatch.WireTmpID, "")
	if err != nil {
		t.Fatal(err)
	}
	msgs, err := store.GetMessagesByConversation(convID, 10)
	if err != nil {
		t.Fatal(err)
	}
	if resolvedID != dispatch.LocalMessageID || len(msgs) != 2 {
		t.Fatalf("resolvedID=%q, want %q (stable provisional local ID) with 2 messages (phone-preexisting + canon-race4), got %+v", resolvedID, dispatch.LocalMessageID, msgs)
	}
}

func TestConcurrentStoreMessageAndEventHandlerAtomicExistence(t *testing.T) {
	store, err := db.New(filepath.Join(t.TempDir(), "atomic-race.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	const convID = "conv-atomic-race"
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: convID, Name: "Bob", SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}

	baseTS := time.Now().UnixMilli()
	handler := &client.EventHandler{Store: store, Logger: zerolog.Nop()}
	a := &App{Store: store, Logger: zerolog.Nop()}

	for i := 0; i < 10; i++ {
		ts := baseTS + int64(i)*60_000
		phoneMsg := &gmproto.Message{
			MessageID:      fmt.Sprintf("phone-atom-%d", i),
			ConversationID: convID,
			Timestamp:      ts * 1000,
			MessageStatus:  &gmproto.MessageStatus{Status: gmproto.MessageStatusType_OUTGOING_DELIVERED},
			MessageInfo: []*gmproto.MessageInfo{{
				Data: &gmproto.MessageInfo_MessageContent{MessageContent: &gmproto.MessageContent{Content: "ok"}},
			}},
		}
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			handler.Handle(&libgm.WrappedMessage{Message: phoneMsg})
		}()
		go func() {
			defer wg.Done()
			a.storeMessage(phoneMsg)
		}()
		wg.Wait()

		tmpID := fmt.Sprintf("tmp_ok_atom_%d", i)
		if err := store.RecordOutgoingMessage(&db.Message{
			MessageID: tmpID, ConversationID: convID, Body: "ok", IsFromMe: true, TimestampMS: ts + 2000, Status: "OUTGOING_SENDING", SourcePlatform: "sms",
		}, ""); err != nil {
			t.Fatal(err)
		}
		a.storeMessage(phoneMsg)
		if row, err := store.GetMessageByID(tmpID); err != nil || row == nil {
			t.Fatalf("iter %d: pending %s falsely deleted (row=%+v err=%v)", i, tmpID, row, err)
		}
	}
}

func TestRecentReconcileUnarchivesOnNewMessage_DeepBackfillDoesNot(t *testing.T) {
	t.Run("recent reconcile unarchives on newer message and 0ms tie, but not cold snapshot or tapback", func(t *testing.T) {
		c1 := makeConv("c1", "Alice")
		c1.LastMessageTimestamp = 200 * 1000
		c1.Status = gmproto.ConversationStatus_ACTIVE
		c2 := makeConv("c2", "Bob")
		c2.LastMessageTimestamp = 100 * 1000
		c2.Status = gmproto.ConversationStatus_ACTIVE
		cCold := makeConv("c-cold", "Cold")
		cCold.LastMessageTimestamp = 100 * 1000
		cCold.Status = gmproto.ConversationStatus_ACTIVE
		cTap := makeConv("c-tap", "Tapback")
		cTap.LastMessageTimestamp = 200 * 1000
		cTap.Status = gmproto.ConversationStatus_ACTIVE
		cStub := makeConv("c-stub", "Stub")
		cStub.LastMessageTimestamp = 200 * 1000
		cStub.Status = gmproto.ConversationStatus_ACTIVE
		cTomb := makeConv("c-tomb", "Tombstone")
		cTomb.LastMessageTimestamp = 200 * 1000
		cTomb.Status = gmproto.ConversationStatus_ACTIVE

		mock := &mockGMClient{
			conversations: map[gmproto.ListConversationsRequest_Folder][][]*gmproto.Conversation{
				gmproto.ListConversationsRequest_INBOX: {{c1, c2, cCold, cTap, cStub, cTomb}},
			},
			messages: map[string][][]*gmproto.Message{
				"c1":     {{makeMsg("m-new", "c1", "gap message", 200)}},
				"c2":     {{makeMsg("m-tie", "c2", "same ms message", 100)}},
				"c-cold": {{makeMsg("m-cold", "c-cold", "already known snapshot msg", 100)}},
				"c-tap":  {{makeMsg("m-tap", "c-tap", `Loved "seed"`, 200)}},
				"c-stub": {{&gmproto.Message{
					MessageID:      "m-stub",
					ConversationID: "c-stub",
					Timestamp:      200 * 1000,
					MessageStatus:  &gmproto.MessageStatus{Status: gmproto.MessageStatusType_INCOMING_COMPLETE},
				}}},
				"c-tomb": {{&gmproto.Message{
					MessageID:      "m-tomb",
					ConversationID: "c-tomb",
					Timestamp:      200 * 1000,
					MessageStatus:  &gmproto.MessageStatus{Status: gmproto.MessageStatusType_TOMBSTONE_PROTOCOL_SWITCH_TO_TEXT},
					MessageInfo: []*gmproto.MessageInfo{{
						Data: &gmproto.MessageInfo_MessageContent{
							MessageContent: &gmproto.MessageContent{Content: "Switched to text"},
						},
					}},
				}}},
			},
		}
		a := newTestApp(t, mock)
		for _, id := range []string{"c1", "c2", "c-cold", "c-tap", "c-stub", "c-tomb"} {
			if err := a.Store.UpsertConversation(&db.Conversation{
				ConversationID: id,
				Name:           id,
				LastMessageTS:  100,
				Tab:            db.TabArchive,
			}); err != nil {
				t.Fatalf("seed %s: %v", id, err)
			}
		}
		// Seed a prior local message on c2 (proving a genuine 0ms tie with localLatestTS > 0)
		// and on c-tap (target of the tapback reaction), while leaving c-cold without local rows.
		for _, msg := range []*db.Message{
			{MessageID: "seed-c2", ConversationID: "c2", Body: "seed", TimestampMS: 100, Status: "INCOMING_COMPLETE"},
			{MessageID: "seed-tap", ConversationID: "c-tap", Body: "seed", TimestampMS: 100, Status: "INCOMING_COMPLETE"},
		} {
			if err := a.Store.UpsertMessage(msg); err != nil {
				t.Fatalf("seed msg %s: %v", msg.MessageID, err)
			}
		}

		a.reconcileRecentConversations("listen_recovered")

		for _, tc := range []struct {
			id      string
			wantTab string
		}{
			{"c1", db.TabInbox},
			{"c2", db.TabInbox},
			{"c-cold", db.TabArchive},
			{"c-tap", db.TabArchive},
			{"c-stub", db.TabArchive},
			{"c-tomb", db.TabArchive},
		} {
			got, err := a.Store.GetConversation(tc.id)
			if err != nil {
				t.Fatalf("get %s: %v", tc.id, err)
			}
			if got.Tab != tc.wantTab {
				t.Fatalf("%s tab = %q, want %q", tc.id, got.Tab, tc.wantTab)
			}
		}
		if tapMsg, err := a.Store.GetMessageByID("m-tap"); err != nil || tapMsg == nil {
			t.Fatalf("expected backfill tapback stored as fallback message, got %+v (err=%v)", tapMsg, err)
		}
		if seedTap, err := a.Store.GetMessageByID("seed-tap"); err != nil || seedTap == nil || seedTap.Reactions != "" {
			t.Fatalf("expected backfill not to mutate seed reactions via ApplyTapback, got %+v (err=%v)", seedTap, err)
		}
	})

	t.Run("deep backfill and shallow backfill keep locally archived ACTIVE threads archived", func(t *testing.T) {
		archConv := makeConv("c-arch", "Archived")
		archConv.LastMessageTimestamp = 500 * 1000
		archConv.Status = gmproto.ConversationStatus_ARCHIVED
		localArchActive := makeConv("c-local-arch", "LocallyArchived")
		localArchActive.LastMessageTimestamp = 500 * 1000
		localArchActive.Status = gmproto.ConversationStatus_ACTIVE

		mock := &mockGMClient{
			conversations: map[gmproto.ListConversationsRequest_Folder][][]*gmproto.Conversation{
				gmproto.ListConversationsRequest_INBOX:   {{localArchActive}},
				gmproto.ListConversationsRequest_ARCHIVE: {{archConv}},
			},
			messages: map[string][][]*gmproto.Message{
				"c-arch":       {{makeMsg("m-old", "c-arch", "archived msg", 500)}},
				"c-local-arch": {{makeMsg("m-hist", "c-local-arch", "old msg ahead of repaired ts", 500)}},
			},
		}
		a := newTestApp(t, mock)
		for _, id := range []string{"c-arch", "c-local-arch"} {
			if err := a.Store.UpsertConversation(&db.Conversation{
				ConversationID: id,
				Name:           id,
				LastMessageTS:  100,
				Tab:            db.TabArchive,
			}); err != nil {
				t.Fatalf("seed %s: %v", id, err)
			}
		}

		if err := a.Backfill(); err != nil {
			t.Fatalf("Backfill(): %v", err)
		}
		a.DeepBackfill()

		for _, id := range []string{"c-arch", "c-local-arch"} {
			got, err := a.Store.GetConversation(id)
			if err != nil {
				t.Fatalf("get %s: %v", id, err)
			}
			if got.Tab != db.TabArchive {
				t.Fatalf("%s tab after backfills = %q, want %q", id, got.Tab, db.TabArchive)
			}
		}
	})

	t.Run("refreshPendingMediaMessageAttempt unarchives when pending attachment hydrates", func(t *testing.T) {
		hydratedMsg := &gmproto.Message{
			MessageID:      "m-pending-1",
			ConversationID: "c-pending",
			Timestamp:      200 * 1000,
			MessageStatus:  &gmproto.MessageStatus{Status: gmproto.MessageStatusType_INCOMING_COMPLETE},
			MessageInfo: []*gmproto.MessageInfo{{
				Data: &gmproto.MessageInfo_MediaContent{
					MediaContent: &gmproto.MediaContent{
						MediaID:       "hydrated-media",
						MimeType:      "image/png",
						DecryptionKey: []byte{0x01},
					},
				},
			}},
		}
		mock := &mockGMClient{
			messages: map[string][][]*gmproto.Message{
				"c-pending": {{hydratedMsg}},
			},
		}
		a := newTestApp(t, mock)
		if err := a.Store.UpsertConversation(&db.Conversation{
			ConversationID: "c-pending",
			Name:           "Pending",
			LastMessageTS:  100,
			Tab:            db.TabArchive,
		}); err != nil {
			t.Fatalf("seed conv: %v", err)
		}
		if err := a.Store.UpsertMessage(&db.Message{
			MessageID:      "m-pending-1",
			ConversationID: "c-pending",
			TimestampMS:    200,
			Status:         "INCOMING_DOWNLOADING",
		}); err != nil {
			t.Fatalf("seed pending msg: %v", err)
		}

		refreshed, resolved := a.refreshPendingMediaMessageAttempt("c-pending", "m-pending-1")
		if !refreshed || !resolved {
			t.Fatalf("refreshPendingMediaMessageAttempt = (%v, %v), want (true, true)", refreshed, resolved)
		}
		if got, _ := a.Store.GetConversation("c-pending"); got.Tab != db.TabInbox || got.LastMessageTS != 200 {
			t.Fatalf("hydrated pending media conv = %+v, want TabInbox LastMessageTS=200", got)
		}
	})
}

type raceHookHistory struct {
	onAppendMessage func()
}

func (h *raceHookHistory) AppendHistoryConversation(context.Context, *gmproto.Conversation) error {
	return nil
}

func (h *raceHookHistory) AppendHistoryMessage(context.Context, string, *gmproto.Conversation, *gmproto.Message) error {
	if h.onAppendMessage != nil {
		h.onAppendMessage()
	}
	return nil
}

func TestPendingMediaRefreshDoesNotReUnarchiveAfterConcurrentHydrateAndArchive(t *testing.T) {
	hydratedMsg := &gmproto.Message{
		MessageID:      "m-pending-race",
		ConversationID: "c-pending-race",
		Timestamp:      200 * 1000,
		MessageStatus:  &gmproto.MessageStatus{Status: gmproto.MessageStatusType_INCOMING_COMPLETE},
		MessageInfo: []*gmproto.MessageInfo{{
			Data: &gmproto.MessageInfo_MediaContent{
				MediaContent: &gmproto.MediaContent{
					MediaID:       "hydrated-media-race",
					MimeType:      "image/png",
					DecryptionKey: []byte{0x01},
				},
			},
		}},
	}
	mock := &mockGMClient{
		messages: map[string][][]*gmproto.Message{
			"c-pending-race": {{hydratedMsg}},
		},
	}
	a := newTestApp(t, mock)
	if err := a.Store.UpsertConversation(&db.Conversation{
		ConversationID: "c-pending-race",
		Name:           "PendingRace",
		LastMessageTS:  100,
		Tab:            db.TabArchive,
	}); err != nil {
		t.Fatalf("seed conv: %v", err)
	}
	if err := a.Store.UpsertMessage(&db.Message{
		MessageID:      "m-pending-race",
		ConversationID: "c-pending-race",
		TimestampMS:    200,
		Status:         "INCOMING_AUTO_DOWNLOADING",
	}); err != nil {
		t.Fatalf("seed pending msg: %v", err)
	}

	handler := &client.EventHandler{Store: a.Store, Logger: zerolog.Nop()}
	a.gmHistory = &raceHookHistory{
		onAppendMessage: func() {
			// Concurrent live Frame 2 arrives and hydrates the message, unarchiving the thread,
			// and the user archives it before refreshPendingMediaMessageAttempt writes to legacy DB.
			handler.Handle(&libgm.WrappedMessage{Message: hydratedMsg})
			if err := a.Store.SetConversationTab("c-pending-race", db.TabArchive); err != nil {
				t.Errorf("SetConversationTab(TabArchive): %v", err)
			}
		},
	}

	refreshed, resolved := a.refreshPendingMediaMessageAttempt("c-pending-race", "m-pending-race")
	if !refreshed || !resolved {
		t.Fatalf("refreshPendingMediaMessageAttempt = (%v, %v), want (true, true)", refreshed, resolved)
	}
	if got, _ := a.Store.GetConversation("c-pending-race"); got.Tab != db.TabArchive {
		t.Fatalf("concurrent live hydrate + user archive was overwritten by refreshPendingMediaMessageAttempt: tab = %q, want %q", got.Tab, db.TabArchive)
	}
}

func TestRecentReconcileSameMillisecondMicrosecondAndArchiveRaceGuards(t *testing.T) {
	t.Run("sub-millisecond older fetched message does not undo archive after newer live message", func(t *testing.T) {
		conv := makeConv("c-subms", "SubMS")
		conv.LastMessageTimestamp = 200*1000 + 999
		conv.Status = gmproto.ConversationStatus_ACTIVE

		olderSameMS := makeMsg("m-older-subms", "c-subms", "older 200001us", 200)
		olderSameMS.Timestamp = 200*1000 + 1

		mock := &mockGMClient{
			conversations: map[gmproto.ListConversationsRequest_Folder][][]*gmproto.Conversation{
				gmproto.ListConversationsRequest_INBOX: {{conv}},
			},
			messages: map[string][][]*gmproto.Message{
				"c-subms": {{olderSameMS}},
			},
		}
		a := newTestApp(t, mock)
		if err := a.Store.UpsertConversation(&db.Conversation{
			ConversationID: "c-subms",
			Name:           "SubMS",
			LastMessageTS:  100,
			Tab:            db.TabArchive,
		}); err != nil {
			t.Fatal(err)
		}
		handler := &client.EventHandler{Store: a.Store, Logger: zerolog.Nop()}
		newerLive := makeMsg("m-newer-live", "c-subms", "newer 200999us", 200)
		newerLive.Timestamp = 200*1000 + 999
		handler.Handle(&libgm.WrappedMessage{Message: newerLive})
		if err := a.Store.SetConversationTab("c-subms", db.TabArchive); err != nil {
			t.Fatal(err)
		}

		a.reconcileRecentConversations("subms_guard")

		if got, _ := a.Store.GetConversation("c-subms"); got.Tab != db.TabArchive {
			t.Fatalf("older sub-ms backfill message reopened thread: tab = %q, want %q", got.Tab, db.TabArchive)
		}
	})

	t.Run("exact microsecond live plus manual archive during fetch suppresses backfill tie", func(t *testing.T) {
		conv := makeConv("c-eq-us", "EqUS")
		conv.LastMessageTimestamp = 200 * 1000
		conv.Status = gmproto.ConversationStatus_ACTIVE

		var a *App
		clock := time.UnixMilli(1_900_000_000_000)
		mock := &mockGMClient{
			conversations: map[gmproto.ListConversationsRequest_Folder][][]*gmproto.Conversation{
				gmproto.ListConversationsRequest_INBOX: {{conv}},
			},
			messages: map[string][][]*gmproto.Message{
				"c-eq-us": {{makeMsg("m-older-same-us", "c-eq-us", "fetched same us", 200)}},
			},
		}
		mock.afterFetchMessages = func(convID string, pageIdx int) {
			if convID != "c-eq-us" || pageIdx != 0 {
				return
			}
			handler := &client.EventHandler{Store: a.Store, Logger: zerolog.Nop()}
			handler.Handle(&libgm.WrappedMessage{Message: makeMsg("m-live-same-us", "c-eq-us", "live same us", 200)})
			clock = clock.Add(5 * time.Millisecond)
			if err := a.Store.SetConversationTab("c-eq-us", db.TabArchive); err != nil {
				t.Errorf("SetConversationTab: %v", err)
			}
		}

		a = newTestApp(t, mock)
		a.Store.SetNow(func() time.Time { return clock })
		if err := a.Store.UpsertConversation(&db.Conversation{
			ConversationID: "c-eq-us",
			Name:           "EqUS",
			LastMessageTS:  100,
			Tab:            db.TabArchive,
		}); err != nil {
			t.Fatal(err)
		}

		a.reconcileRecentConversations("eq_us_race")

		if got, _ := a.Store.GetConversation("c-eq-us"); got.Tab != db.TabArchive {
			t.Fatalf("concurrent exact-us archive was undone by backfill tie: tab = %q, want %q", got.Tab, db.TabArchive)
		}
	})
}
