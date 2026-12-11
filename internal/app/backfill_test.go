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

func TestBackfillStoreMessageMarksFromHistorySyncAndPreservesLive(t *testing.T) {
	a := newTestApp(t, &mockGMClient{})
	if err := a.Store.UpsertConversation(&db.Conversation{
		ConversationID: "c-hist",
		SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}
	// Pre-existing live message must retain FromHistorySync=false when re-written by backfill.
	if err := a.Store.UpsertMessage(&db.Message{
		MessageID:      "m-live",
		ConversationID: "c-hist",
		SenderNumber:   "+15551110001",
		Body:           "live message",
		TimestampMS:    1000,
		SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}

	a.storeMessage(makeMsg("m-live", "c-hist", "live message", 1000))
	a.storeMessage(makeMsg("m-hist", "c-hist", "backfill message", 2000))

	liveGot, err := a.Store.GetMessageByID("m-live")
	if err != nil {
		t.Fatalf("GetMessageByID(m-live): %v", err)
	}
	if liveGot.FromHistorySync {
		t.Fatal("pre-existing live message was overwritten to FromHistorySync=true")
	}

	histGot, err := a.Store.GetMessageByID("m-hist")
	if err != nil {
		t.Fatalf("GetMessageByID(m-hist): %v", err)
	}
	if !histGot.FromHistorySync {
		t.Fatal("newly stored backfill message has FromHistorySync=false, want true")
	}
}

func makeOutgoingMsg(id, convID, body string, ts int64) *gmproto.Message {
	msg := makeMsg(id, convID, body, ts)
	msg.SenderParticipant = &gmproto.Participant{IsMe: true}
	return msg
}

func makeStubMsg(id, convID string, ts int64) *gmproto.Message {
	msg := makeMsg(id, convID, "", ts)
	msg.MessageStatus = &gmproto.MessageStatus{Status: gmproto.MessageStatusType_INCOMING_COMPLETE}
	return msg
}

func TestBackfillAndRecentReconcileHistoryFlags(t *testing.T) {
	t.Run("Backfill preserves offline arrivals on unread conversations only", func(t *testing.T) {
		convGap := makeConv("c-gap", "Gap")
		convGap.Unread = true
		convFresh := makeConv("c-fresh", "Fresh")
		convFresh.Unread = true
		convRead := makeConv("c-read", "Read")
		convRead.Unread = false

		mock := &mockGMClient{
			conversations: map[gmproto.ListConversationsRequest_Folder][][]*gmproto.Conversation{
				gmproto.ListConversationsRequest_INBOX: {{convGap, convFresh, convRead}},
			},
			messages: map[string][][]*gmproto.Message{
				// Returned newest-first like Google Messages API.
				"c-gap": {{
					makeMsg("gap-m2", "c-gap", "offline 2", 3000),
					makeMsg("gap-m1", "c-gap", "offline 1", 2000),
					makeMsg("gap-m0", "c-gap", "prior boundary", 1000),
				}},
				"c-fresh": {{
					makeStubMsg("fresh-stub", "c-fresh", 4500),
					makeMsg("fresh-new-2", "c-fresh", "newest live", 4000),
					makeMsg("fresh-new-1", "c-fresh", "earlier unread", 3000),
					makeOutgoingMsg("fresh-out", "c-fresh", "my reply", 2000),
					makeMsg("fresh-old", "c-fresh", "old pre-reply", 1000),
				}},
				"c-read": {{
					makeMsg("read-m1", "c-read", "already read", 5000),
				}},
			},
		}
		a := newTestApp(t, mock)
		if err := a.Store.UpsertConversation(&db.Conversation{ConversationID: "c-gap", SourcePlatform: "sms"}); err != nil {
			t.Fatal(err)
		}
		if err := a.Store.UpsertMessage(&db.Message{
			MessageID: "gap-m0", ConversationID: "c-gap", SenderNumber: "+15550001", Body: "prior boundary",
			TimestampMS: 1000, SourcePlatform: "sms", FromHistorySync: true,
		}); err != nil {
			t.Fatal(err)
		}

		if err := a.Backfill(); err != nil {
			t.Fatalf("Backfill(): %v", err)
		}

		wantHistory := map[string]bool{
			"gap-m0":      true,
			"gap-m1":      false,
			"gap-m2":      false,
			"fresh-old":   true,
			"fresh-out":   true,
			"fresh-new-1": true,
			"fresh-new-2": false,
			"read-m1":     true,
		}
		for id, want := range wantHistory {
			got, err := a.Store.GetMessageByID(id)
			if err != nil {
				t.Fatalf("GetMessageByID(%q): %v", id, err)
			}
			if got.FromHistorySync != want {
				t.Fatalf("message %q FromHistorySync = %v, want %v", id, got.FromHistorySync, want)
			}
		}
	})

	t.Run("reconcileRecentConversationMessages preserves offline arrivals above local boundary", func(t *testing.T) {
		convUnread := makeConv("c-rec-unread", "RecUnread")
		convUnread.Unread = true
		convRead := makeConv("c-rec-read", "RecRead")
		convRead.Unread = false

		mock := &mockGMClient{
			conversations: map[gmproto.ListConversationsRequest_Folder][][]*gmproto.Conversation{
				gmproto.ListConversationsRequest_INBOX: {{convUnread, convRead}},
			},
			messages: map[string][][]*gmproto.Message{
				"c-rec-unread": {{
					makeMsg("rec-u2", "c-rec-unread", "offline 2", 3000),
					makeMsg("rec-u1", "c-rec-unread", "offline 1", 2000),
					makeMsg("rec-u0", "c-rec-unread", "local tip", 1000),
				}},
				"c-rec-read": {{
					makeMsg("rec-r1", "c-rec-read", "already read", 2000),
					makeMsg("rec-r0", "c-rec-read", "local tip", 1000),
				}},
			},
		}
		a := newTestApp(t, mock)
		for _, pair := range []struct {
			convID string
			msgID  string
		}{
			{"c-rec-unread", "rec-u0"},
			{"c-rec-read", "rec-r0"},
		} {
			_ = a.Store.UpsertConversation(&db.Conversation{ConversationID: pair.convID, SourcePlatform: "sms"})
			_ = a.Store.UpsertMessage(&db.Message{
				MessageID: pair.msgID, ConversationID: pair.convID, SenderNumber: "+15550002", Body: "local tip",
				TimestampMS: 1000, SourcePlatform: "sms", FromHistorySync: true,
			})
		}

		a.reconcileRecentConversations("reconnect")

		wantHistory := map[string]bool{
			"rec-u0": true,
			"rec-u1": false,
			"rec-u2": false,
			"rec-r0": true,
			"rec-r1": true,
		}
		for id, want := range wantHistory {
			got, err := a.Store.GetMessageByID(id)
			if err != nil {
				t.Fatalf("GetMessageByID(%q): %v", id, err)
			}
			if got.FromHistorySync != want {
				t.Fatalf("reconciled message %q FromHistorySync = %v, want %v", id, got.FromHistorySync, want)
			}
		}
	})

	t.Run("backdated offline arrivals and outgoing empty stubs", func(t *testing.T) {
		convBackdatedOnly := makeConv("c-bd-only", "BackdatedOnly")
		convBackdatedOnly.Unread = true
		convSandwiched := makeConv("c-bd-sand", "BackdatedSandwiched")
		convSandwiched.Unread = true
		convOutStub := makeConv("c-out-stub", "OutStub")
		convOutStub.Unread = true

		outStub := makeStubMsg("stub-out", "c-out-stub", 2000)
		outStub.SenderParticipant = &gmproto.Participant{IsMe: true}

		mock := &mockGMClient{
			conversations: map[gmproto.ListConversationsRequest_Folder][][]*gmproto.Conversation{
				gmproto.ListConversationsRequest_INBOX: {{convBackdatedOnly, convSandwiched, convOutStub}},
			},
			messages: map[string][][]*gmproto.Message{
				"c-bd-only": {{
					makeMsg("bd-only-1000", "c-bd-only", "local at 1000", 1000),
					makeMsg("bd-only-900", "c-bd-only", "offline backdated at 900", 900),
				}},
				"c-bd-sand": {{
					makeMsg("bd-sand-1100", "c-bd-sand", "offline newer", 1100),
					makeMsg("bd-sand-1000", "c-bd-sand", "local 1000", 1000),
					makeMsg("bd-sand-900", "c-bd-sand", "offline sandwiched", 900),
					makeMsg("bd-sand-800", "c-bd-sand", "local 800", 800),
				}},
				"c-out-stub": {{
					outStub,
					makeMsg("stub-in-1", "c-out-stub", "real unread incoming", 1000),
				}},
			},
		}
		a := newTestApp(t, mock)
		for _, convID := range []string{"c-bd-only", "c-bd-sand", "c-out-stub"} {
			_ = a.Store.UpsertConversation(&db.Conversation{ConversationID: convID, SourcePlatform: "sms"})
		}
		for _, existing := range []*db.Message{
			{MessageID: "bd-only-1000", ConversationID: "c-bd-only", SenderNumber: "+15550001", Body: "local at 1000", TimestampMS: 1000, SourcePlatform: "sms", FromHistorySync: true},
			{MessageID: "bd-sand-800", ConversationID: "c-bd-sand", SenderNumber: "+15550002", Body: "local 800", TimestampMS: 800, SourcePlatform: "sms", FromHistorySync: true},
			{MessageID: "bd-sand-1000", ConversationID: "c-bd-sand", SenderNumber: "+15550002", Body: "local 1000", TimestampMS: 1000, SourcePlatform: "sms", FromHistorySync: true},
		} {
			if err := a.Store.UpsertMessage(existing); err != nil {
				t.Fatal(err)
			}
		}

		if err := a.Backfill(); err != nil {
			t.Fatalf("Backfill(): %v", err)
		}

		wantHistory := map[string]bool{
			"bd-only-1000": true,
			"bd-only-900":  false,
			"bd-sand-800":  true,
			"bd-sand-900":  false,
			"bd-sand-1000": true,
			"bd-sand-1100": false,
			"stub-in-1":    false,
		}
		for id, want := range wantHistory {
			got, err := a.Store.GetMessageByID(id)
			if err != nil {
				t.Fatalf("GetMessageByID(%q): %v", id, err)
			}
			if got.FromHistorySync != want {
				t.Fatalf("message %q FromHistorySync = %v, want %v", id, got.FromHistorySync, want)
			}
		}
	})

	t.Run("delayed incoming arrival with newer local outgoing reply is marked live", func(t *testing.T) {
		convLocalOut := makeConv("c-bd-out-local", "BackdatedAfterOutLocal")
		convLocalOut.Unread = true
		convColdOut := makeConv("c-bd-out-cold", "BackdatedAfterOutCold")
		convColdOut.Unread = true

		mock := &mockGMClient{
			conversations: map[gmproto.ListConversationsRequest_Folder][][]*gmproto.Conversation{
				gmproto.ListConversationsRequest_INBOX: {{convLocalOut, convColdOut}},
			},
			messages: map[string][][]*gmproto.Message{
				"c-bd-out-local": {{
					makeOutgoingMsg("bd-out-1000", "c-bd-out-local", "my reply at 1000", 1000),
					makeMsg("bd-in-900", "c-bd-out-local", "delayed incoming at 900", 900),
				}},
				"c-bd-out-cold": {{
					makeOutgoingMsg("bd-cold-out-1000", "c-bd-out-cold", "my reply at 1000", 1000),
					makeMsg("bd-cold-in-900", "c-bd-out-cold", "delayed incoming at 900", 900),
				}},
			},
		}
		a := newTestApp(t, mock)
		_ = a.Store.UpsertConversation(&db.Conversation{ConversationID: "c-bd-out-local", SourcePlatform: "sms"})
		if err := a.Store.UpsertMessage(&db.Message{
			MessageID: "bd-out-1000", ConversationID: "c-bd-out-local", IsFromMe: true,
			Body: "my reply at 1000", TimestampMS: 1000, SourcePlatform: "sms", FromHistorySync: true,
		}); err != nil {
			t.Fatal(err)
		}

		if err := a.Backfill(); err != nil {
			t.Fatalf("Backfill(): %v", err)
		}

		for _, id := range []string{"bd-in-900", "bd-cold-in-900"} {
			got, err := a.Store.GetMessageByID(id)
			if err != nil {
				t.Fatalf("GetMessageByID(%q): %v", id, err)
			}
			if got.FromHistorySync {
				t.Fatalf("message %q FromHistorySync = true, want false so MarkRead can acknowledge it", id)
			}
		}
	})

	t.Run("windowBackfill classifies delayed unread arrival before local reply as live", func(t *testing.T) {
		convWin := makeConv("c-win-unread", "WinUnread")
		convWin.Unread = true
		convWin.LastMessageTimestamp = 1000 * 1000

		mock := &mockGMClient{
			conversations: map[gmproto.ListConversationsRequest_Folder][][]*gmproto.Conversation{
				gmproto.ListConversationsRequest_INBOX: {{convWin}},
			},
			messages: map[string][][]*gmproto.Message{
				"c-win-unread": {{
					makeOutgoingMsg("win-out-1000", "c-win-unread", "my reply", 1000),
					makeMsg("win-in-900", "c-win-unread", "delayed unread", 900),
				}},
			},
		}
		a := newTestApp(t, mock)
		_ = a.Store.UpsertConversation(&db.Conversation{
			ConversationID: "c-win-unread", SourcePlatform: "sms", LastMessageTS: 1000,
		})
		if err := a.Store.UpsertMessage(&db.Message{
			MessageID: "win-out-1000", ConversationID: "c-win-unread", IsFromMe: true,
			Body: "my reply", TimestampMS: 1000, SourcePlatform: "sms", FromHistorySync: true,
		}); err != nil {
			t.Fatal(err)
		}

		if !a.beginBackfill() {
			t.Fatal("beginBackfill() returned false")
		}
		a.windowBackfill(time.UnixMilli(800))

		got, err := a.Store.GetMessageByID("win-in-900")
		if err != nil {
			t.Fatalf("GetMessageByID(win-in-900): %v", err)
		}
		if got.FromHistorySync {
			t.Fatal("win-in-900 FromHistorySync = true after windowBackfill, want false so MarkRead can acknowledge it")
		}
	})

	t.Run("windowBackfill preserves equal-timestamp newest-first order on cold unread thread", func(t *testing.T) {
		convTie := makeConv("c-win-tie", "WinTie")
		convTie.Unread = true
		convTie.LastMessageTimestamp = 1000 * 1000

		// Page arrives newest first: X (unread) and H (older read) share timestamp 1000.
		mock := &mockGMClient{
			conversations: map[gmproto.ListConversationsRequest_Folder][][]*gmproto.Conversation{
				gmproto.ListConversationsRequest_INBOX: {{convTie}},
			},
			messages: map[string][][]*gmproto.Message{
				"c-win-tie": {{
					makeMsg("tie-unread-x", "c-win-tie", "unread X", 1000),
					makeMsg("tie-read-h", "c-win-tie", "read H", 1000),
				}},
			},
		}
		a := newTestApp(t, mock)
		if !a.beginBackfill() {
			t.Fatal("beginBackfill() returned false")
		}
		a.windowBackfill(time.UnixMilli(800))

		gotX, err := a.Store.GetMessageByID("tie-unread-x")
		if err != nil {
			t.Fatalf("GetMessageByID(tie-unread-x): %v", err)
		}
		gotH, err := a.Store.GetMessageByID("tie-read-h")
		if err != nil {
			t.Fatalf("GetMessageByID(tie-read-h): %v", err)
		}
		if gotX.FromHistorySync {
			t.Fatal("tie-unread-x FromHistorySync = true, want false")
		}
		if !gotH.FromHistorySync {
			t.Fatal("tie-read-h FromHistorySync = false, want true")
		}
	})

	t.Run("windowBackfill flushes buffered unread pages on shouldAbort and auth expiry", func(t *testing.T) {
		t.Run("shouldAbort", func(t *testing.T) {
			conv := makeConv("c-win-abort", "WinAbort")
			conv.Unread = true
			conv.LastMessageTimestamp = 1000 * 1000

			var a *App
			mock := &mockGMClient{
				conversations: map[gmproto.ListConversationsRequest_Folder][][]*gmproto.Conversation{
					gmproto.ListConversationsRequest_INBOX: {{conv}},
				},
				messages: map[string][][]*gmproto.Message{
					"c-win-abort": {
						{makeMsg("abort-p0-in", "c-win-abort", "page 0", 1000)},
						{makeMsg("abort-p1-in", "c-win-abort", "page 1", 900)},
					},
				},
				afterFetchMessages: func(conversationID string, pageIdx int) {
					if conversationID == "c-win-abort" && pageIdx == 0 {
						// Changing gmClient causes catchUp.shouldAbort("messages") on page 1.
						a.gmClient = &mockGMClient{}
					}
				},
			}
			a = newTestApp(t, mock)
			catchUp := a.beginGoogleCatchUp("window")
			total, aborted, err := a.deepBackfillConversationWithTokenResult(catchUp, "c-win-abort", conv, 800)
			if !aborted || err != nil {
				t.Fatalf("deepBackfillConversationWithTokenResult = (%d, %v, %v), want aborted=true err=nil", total, aborted, err)
			}
			if total != 1 {
				t.Fatalf("flushed total = %d, want 1", total)
			}
			got, err := a.Store.GetMessageByID("abort-p0-in")
			if err != nil {
				t.Fatalf("GetMessageByID(abort-p0-in): %v", err)
			}
			if got.FromHistorySync {
				t.Fatal("abort-p0-in FromHistorySync = true, want false")
			}
		})

		t.Run("auth expiry", func(t *testing.T) {
			conv := makeConv("c-win-auth", "WinAuth")
			conv.Unread = true
			conv.LastMessageTimestamp = 1000 * 1000

			var mock *mockGMClient
			mock = &mockGMClient{
				conversations: map[gmproto.ListConversationsRequest_Folder][][]*gmproto.Conversation{
					gmproto.ListConversationsRequest_INBOX: {{conv}},
				},
				messages: map[string][][]*gmproto.Message{
					"c-win-auth": {
						{makeMsg("auth-p0-in", "c-win-auth", "page 0", 1000)},
						{makeMsg("auth-p1-in", "c-win-auth", "page 1", 900)},
					},
				},
				fetchMsgErrors: map[string]error{},
				afterFetchMessages: func(conversationID string, pageIdx int) {
					if conversationID == "c-win-auth" && pageIdx == 0 {
						mock.fetchMsgErrors["c-win-auth"] = fmt.Errorf("HTTP 401: SESSION_COOKIE_INVALID")
					}
				},
			}
			a := newTestApp(t, mock)
			a.Connected.Store(true)
			catchUp := a.beginGoogleCatchUp("window")
			total, aborted, err := a.deepBackfillConversationWithTokenResult(catchUp, "c-win-auth", conv, 800)
			if !aborted || err == nil {
				t.Fatalf("deepBackfillConversationWithTokenResult = (%d, %v, %v), want aborted=true and auth err", total, aborted, err)
			}
			if total != 1 {
				t.Fatalf("flushed total = %d, want 1", total)
			}
			got, err := a.Store.GetMessageByID("auth-p0-in")
			if err != nil {
				t.Fatalf("GetMessageByID(auth-p0-in): %v", err)
			}
			if got.FromHistorySync {
				t.Fatal("auth-p0-in FromHistorySync = true, want false")
			}
		})
	})

	t.Run("windowBackfill with admission-closing adapter preserves buffered pages on 401 and requeues on client change", func(t *testing.T) {
		type admissionRun struct {
			mu        sync.Mutex
			admitting bool
			liveIDs   []string
			histIDs   []string
			convIDs   []string
		}
		closeRun := func(r *admissionRun) {
			r.mu.Lock()
			r.admitting = false
			r.mu.Unlock()
		}
		admit := func(r *admissionRun) bool {
			r.mu.Lock()
			defer r.mu.Unlock()
			return r.admitting
		}
		appendMsg := func(r *admissionRun, msg *gmproto.Message, live bool) error {
			if !admit(r) {
				return ErrGoogleHistoryClosed
			}
			r.mu.Lock()
			if live {
				r.liveIDs = append(r.liveIDs, msg.GetMessageID())
			} else {
				r.histIDs = append(r.histIDs, msg.GetMessageID())
			}
			r.mu.Unlock()
			return nil
		}

		t.Run("page-two 401 flushes before ReportError closes admission", func(t *testing.T) {
			conv := makeConv("c-admit-401", "Admit401")
			conv.Unread = true
			conv.LastMessageTimestamp = 1000 * 1000

			var mock *mockGMClient
			mock = &mockGMClient{
				conversations: map[gmproto.ListConversationsRequest_Folder][][]*gmproto.Conversation{
					gmproto.ListConversationsRequest_INBOX: {{conv}},
				},
				messages: map[string][][]*gmproto.Message{
					"c-admit-401": {
						{makeMsg("admit-401-p0", "c-admit-401", "page 0", 1000)},
						{makeMsg("admit-401-p1", "c-admit-401", "page 1", 900)},
					},
				},
				fetchMsgErrors: map[string]error{},
				afterFetchMessages: func(conversationID string, pageIdx int) {
					if conversationID == "c-admit-401" && pageIdx == 0 {
						mock.fetchMsgErrors["c-admit-401"] = fmt.Errorf("HTTP 401: SESSION_COOKIE_INVALID")
					}
				},
			}
			a := newTestApp(t, mock)
			a.Connected.Store(true)

			run1 := &admissionRun{admitting: true}
			ingress := &testAdmissionIngress{
				admit: func() bool { return admit(run1) },
				onConv: func(c *gmproto.Conversation) {
					run1.mu.Lock()
					run1.convIDs = append(run1.convIDs, c.GetConversationID())
					run1.mu.Unlock()
				},
				onMsg: func(m *gmproto.Message, live bool) {
					_ = appendMsg(run1, m, live)
				},
			}
			notifier := &testAdmissionLifecycle{
				onReportError: func(error) bool {
					closeRun(run1)
					return true
				},
			}
			a.gmHistory = ingress
			a.SetGoogleLifecycleNotifier(notifier)

			if !a.StartGoogleWindowBackfill(time.UnixMilli(800)) {
				t.Fatal("StartGoogleWindowBackfill() returned false")
			}
			deadline := time.Now().Add(5 * time.Second)
			for a.IsDeepBackfillRunning() {
				if time.Now().After(deadline) {
					t.Fatal("windowBackfill did not finish after 401")
				}
				time.Sleep(2 * time.Millisecond)
			}

			run1.mu.Lock()
			liveIDs := append([]string(nil), run1.liveIDs...)
			stillAdmitting := run1.admitting
			run1.mu.Unlock()
			if stillAdmitting {
				t.Fatal("adapter admission was not closed by ReportError on 401")
			}
			if len(liveIDs) != 1 || liveIDs[0] != "admit-401-p0" {
				t.Fatalf("v2 live history accepted before close = %v, want [admit-401-p0]", liveIDs)
			}
			got, err := a.Store.GetMessageByID("admit-401-p0")
			if err != nil {
				t.Fatalf("GetMessageByID(admit-401-p0): %v", err)
			}
			if got.FromHistorySync {
				t.Fatal("admit-401-p0 FromHistorySync = true, want false")
			}
		})

		t.Run("client change closes old admission and requeues window backfill on new client", func(t *testing.T) {
			conv := makeConv("c-admit-cc", "AdmitCC")
			conv.Unread = true
			conv.LastMessageTimestamp = 1000 * 1000

			run1 := &admissionRun{admitting: true}
			run2 := &admissionRun{admitting: true}

			ingress1 := &testAdmissionIngress{
				admit: func() bool { return admit(run1) },
				onConv: func(c *gmproto.Conversation) {
					run1.mu.Lock()
					run1.convIDs = append(run1.convIDs, c.GetConversationID())
					run1.mu.Unlock()
				},
				onMsg: func(m *gmproto.Message, live bool) {
					_ = appendMsg(run1, m, live)
				},
			}
			ingress2 := &testAdmissionIngress{
				admit: func() bool { return admit(run2) },
				onConv: func(c *gmproto.Conversation) {
					run2.mu.Lock()
					run2.convIDs = append(run2.convIDs, c.GetConversationID())
					run2.mu.Unlock()
				},
				onMsg: func(m *gmproto.Message, live bool) {
					_ = appendMsg(run2, m, live)
				},
			}

			mock2 := &mockGMClient{
				conversations: map[gmproto.ListConversationsRequest_Folder][][]*gmproto.Conversation{
					gmproto.ListConversationsRequest_INBOX: {{conv}},
				},
				messages: map[string][][]*gmproto.Message{
					"c-admit-cc": {
						{makeMsg("cc-p0-in", "c-admit-cc", "page 0", 1000)},
						{makeMsg("cc-p1-in", "c-admit-cc", "page 1", 900)},
					},
				},
			}

			var a *App
			var gen2 *GoogleGeneration
			switched := make(chan struct{})
			mock1 := &mockGMClient{
				conversations: map[gmproto.ListConversationsRequest_Folder][][]*gmproto.Conversation{
					gmproto.ListConversationsRequest_INBOX: {{conv}},
				},
				messages: map[string][][]*gmproto.Message{
					"c-admit-cc": {
						{makeMsg("cc-p0-in", "c-admit-cc", "page 0", 1000)},
						{makeMsg("cc-p1-in", "c-admit-cc", "page 1", 900)},
					},
				},
				afterFetchMessages: func(conversationID string, pageIdx int) {
					if conversationID == "c-admit-cc" && pageIdx == 0 {
						closeRun(run1)
						a.gmClient = mock2
						a.gmHistory = ingress2
						gen2 = a.BeginGoogleGenerationWithHistory(&client.Client{}, ingress2)
						close(switched)
					}
				},
			}

			a = newTestApp(t, mock1)
			a.gmHistory = ingress1
			gen1 := a.BeginGoogleGenerationWithHistory(&client.Client{}, ingress1)
			if !gen1.Ready() {
				t.Fatal("gen1.Ready() returned false")
			}

			if !a.StartGoogleWindowBackfill(time.UnixMilli(800)) {
				t.Fatal("StartGoogleWindowBackfill() returned false")
			}
			select {
			case <-switched:
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for client switch during window backfill")
			}
			// Wait for the first run to finish, then become Ready on gen2 (simulating adapter reconnect).
			deadline := time.Now().Add(5 * time.Second)
			for a.IsDeepBackfillRunning() {
				if time.Now().After(deadline) {
					t.Fatal("first window backfill run did not stop after client switch")
				}
				time.Sleep(2 * time.Millisecond)
			}
			if !gen2.Ready() {
				t.Fatal("gen2.Ready() returned false")
			}

			// Wait for the automatically re-queued window backfill on gen2/mock2 to complete.
			deadline = time.Now().Add(5 * time.Second)
			for {
				run2.mu.Lock()
				gotCount := len(run2.liveIDs) + len(run2.histIDs)
				run2.mu.Unlock()
				if gotCount >= 2 && !a.IsDeepBackfillRunning() {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("timed out waiting for requeued window backfill on new client (gotCount=%d, running=%v)", gotCount, a.IsDeepBackfillRunning())
				}
				time.Sleep(2 * time.Millisecond)
			}

			run2.mu.Lock()
			gotV2Live := append([]string(nil), run2.liveIDs...)
			gotV2Hist := append([]string(nil), run2.histIDs...)
			run2.mu.Unlock()
			if len(gotV2Live) != 1 || gotV2Live[0] != "cc-p0-in" || len(gotV2Hist) != 1 || gotV2Hist[0] != "cc-p1-in" {
				t.Fatalf("gen2 v2 history = (live=%v, hist=%v), want ([cc-p0-in], [cc-p1-in])", gotV2Live, gotV2Hist)
			}
			if gotP0, err := a.Store.GetMessageByID("cc-p0-in"); err != nil || gotP0.FromHistorySync {
				t.Fatalf("legacy cc-p0-in = (%+v, %v), want FromHistorySync=false", gotP0, err)
			}
			if _, err := a.Store.GetMessageByID("cc-p1-in"); err != nil {
				t.Fatalf("legacy cc-p1-in err = %v", err)
			}
		})

		t.Run("client change becoming Ready before old run exits still requeues", func(t *testing.T) {
			conv := makeConv("c-admit-cc-race", "AdmitCCRace")
			conv.Unread = true
			conv.LastMessageTimestamp = 1000 * 1000

			run1 := &admissionRun{admitting: true}
			run2 := &admissionRun{admitting: true}
			ingress1 := &testAdmissionIngress{
				admit: func() bool { return admit(run1) },
				onMsg: func(m *gmproto.Message, live bool) { _ = appendMsg(run1, m, live) },
			}
			ingress2 := &testAdmissionIngress{
				admit: func() bool { return admit(run2) },
				onMsg: func(m *gmproto.Message, live bool) { _ = appendMsg(run2, m, live) },
			}

			mock2 := &mockGMClient{
				conversations: map[gmproto.ListConversationsRequest_Folder][][]*gmproto.Conversation{
					gmproto.ListConversationsRequest_INBOX: {{conv}},
				},
				messages: map[string][][]*gmproto.Message{
					"c-admit-cc-race": {
						{makeMsg("ccr-p0-in", "c-admit-cc-race", "page 0", 1000)},
						{makeMsg("ccr-p1-in", "c-admit-cc-race", "page 1", 900)},
					},
				},
			}

			var a *App
			mock1 := &mockGMClient{
				conversations: map[gmproto.ListConversationsRequest_Folder][][]*gmproto.Conversation{
					gmproto.ListConversationsRequest_INBOX: {{conv}},
				},
				messages: map[string][][]*gmproto.Message{
					"c-admit-cc-race": {
						{makeMsg("ccr-p0-in", "c-admit-cc-race", "page 0", 1000)},
						{makeMsg("ccr-p1-in", "c-admit-cc-race", "page 1", 900)},
					},
				},
				afterFetchMessages: func(conversationID string, pageIdx int) {
					if conversationID == "c-admit-cc-race" && pageIdx == 0 {
						closeRun(run1)
						a.gmClient = mock2
						a.gmHistory = ingress2
						gen2 := a.BeginGoogleGenerationWithHistory(&client.Client{}, ingress2)
						_ = gen2.Ready()
					}
				},
			}

			a = newTestApp(t, mock1)
			a.gmHistory = ingress1
			gen1 := a.BeginGoogleGenerationWithHistory(&client.Client{}, ingress1)
			_ = gen1.Ready()

			if !a.StartGoogleWindowBackfill(time.UnixMilli(800)) {
				t.Fatal("StartGoogleWindowBackfill() returned false")
			}

			deadline := time.Now().Add(5 * time.Second)
			for {
				run2.mu.Lock()
				gotCount := len(run2.liveIDs) + len(run2.histIDs)
				run2.mu.Unlock()
				if gotCount >= 2 && !a.IsDeepBackfillRunning() {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("timed out waiting for requeued window backfill after immediate Ready (gotCount=%d, running=%v)", gotCount, a.IsDeepBackfillRunning())
				}
				time.Sleep(2 * time.Millisecond)
			}
			if _, err := a.Store.GetMessageByID("ccr-p1-in"); err != nil {
				t.Fatalf("legacy ccr-p1-in err = %v", err)
			}
		})
	})
}

type testAdmissionIngress struct {
	admit  func() bool
	onConv func(*gmproto.Conversation)
	onMsg  func(*gmproto.Message, bool)
}

func (i *testAdmissionIngress) AppendHistoryConversation(_ context.Context, conv *gmproto.Conversation) error {
	if !i.admit() {
		return ErrGoogleHistoryClosed
	}
	if i.onConv != nil {
		i.onConv(conv)
	}
	return nil
}

func (i *testAdmissionIngress) AppendHistoryMessage(_ context.Context, _ string, _ *gmproto.Conversation, msg *gmproto.Message) error {
	if !i.admit() {
		return ErrGoogleHistoryClosed
	}
	if i.onMsg != nil {
		i.onMsg(msg, false)
	}
	return nil
}

func (i *testAdmissionIngress) AppendHistoryLiveMessage(_ context.Context, _ string, _ *gmproto.Conversation, msg *gmproto.Message) error {
	if !i.admit() {
		return ErrGoogleHistoryClosed
	}
	if i.onMsg != nil {
		i.onMsg(msg, true)
	}
	return nil
}

type testAdmissionLifecycle struct {
	onReportError func(error) bool
}

func (l *testAdmissionLifecycle) ReportError(err error) bool {
	if l.onReportError != nil {
		return l.onReportError(err)
	}
	return false
}

func (l *testAdmissionLifecycle) ParkCurrent(error) bool { return false }
