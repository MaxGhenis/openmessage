package client

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/mautrix-gmessages/pkg/libgm"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/events"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"
	"go.mau.fi/util/exhttp"

	"github.com/maxghenis/openmessage/internal/db"
)

func TestSnapshotAndLiveUnarchiveEdgeCases(t *testing.T) {
	// Verify BuildConversationSnapshot FolderStatusKnown & RestrictedFolder classification.
	snapUnknown, _ := BuildConversationSnapshot(&gmproto.Conversation{
		ConversationID:       "c-unknown",
		Status:               gmproto.ConversationStatus_UNKNOWN_CONVERSATION_STATUS,
		LastMessageTimestamp: 100 * 1000,
	}, "live")
	if snapUnknown.FolderStatusKnown {
		t.Fatalf("expected UNKNOWN status snapshot FolderStatusKnown=false")
	}
	snapKeep, _ := BuildConversationSnapshot(&gmproto.Conversation{
		ConversationID:       "c-keep",
		Status:               gmproto.ConversationStatus_KEEP_ARCHIVED,
		LastMessageTimestamp: 100 * 1000,
	}, "live")
	if !snapKeep.FolderStatusKnown || !snapKeep.KeepArchived || snapKeep.RestrictedFolder {
		t.Fatalf("KEEP_ARCHIVED snapshot = %+v, want FolderStatusKnown=true KeepArchived=true RestrictedFolder=false", snapKeep)
	}
	snapSpam, _ := BuildConversationSnapshot(&gmproto.Conversation{
		ConversationID:       "c-spam",
		Status:               gmproto.ConversationStatus_SPAM_FOLDER,
		LastMessageTimestamp: 100 * 1000,
	}, "live")
	if !snapSpam.FolderStatusKnown || !snapSpam.KeepArchived || !snapSpam.RestrictedFolder {
		t.Fatalf("SPAM_FOLDER snapshot = %+v, want FolderStatusKnown=true KeepArchived=true RestrictedFolder=true", snapSpam)
	}

	store, err := db.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	handler := &EventHandler{
		Store:  store,
		Logger: zerolog.Nop(),
	}

	// Stale and UNKNOWN status snapshots must preserve Spam/RestrictedFolder lock.
	handler.handleConversation(&gmproto.Conversation{
		ConversationID:       "spam-live",
		Name:                 "Spam",
		Status:               gmproto.ConversationStatus_SPAM_FOLDER,
		LastMessageTimestamp: 200 * 1000,
	})
	handler.handleConversation(&gmproto.Conversation{
		ConversationID:       "spam-live",
		Name:                 "Spam",
		Status:               gmproto.ConversationStatus_ACTIVE,
		LastMessageTimestamp: 150 * 1000, // stale
	})
	handler.handleConversation(&gmproto.Conversation{
		ConversationID:       "spam-live",
		Name:                 "Spam",
		Status:               gmproto.ConversationStatus_UNKNOWN_CONVERSATION_STATUS,
		LastMessageTimestamp: 300 * 1000, // status omitted
	})
	if got, _ := store.GetConversation("spam-live"); !got.RestrictedFolder || !got.KeepArchived || got.Tab != db.TabArchive {
		t.Fatalf("spam-live after stale/unknown ACTIVE = %+v", got)
	}

	// Frame 1 "Image from phone" (Type=3) keeps archived; Frame 2 hydrated MMS unarchives; unresolved tapback keeps archived.
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: "mms-arch",
		Name:           "Archived",
		LastMessageTS:  100,
		Tab:            db.TabArchive,
	}); err != nil {
		t.Fatal(err)
	}
	handler.handleMessage(&libgm.WrappedMessage{
		IsOld: false,
		Message: &gmproto.Message{
			MessageID:      "mms-pending-1",
			ConversationID: "mms-arch",
			Timestamp:      200 * 1000,
			Type:           3,
			SenderParticipant: &gmproto.Participant{
				FullName: "Alice",
				ID:       &gmproto.SmallInfo{Number: "+15551112222"},
			},
			MessageInfo: []*gmproto.MessageInfo{{
				Data: &gmproto.MessageInfo_MessageContent{
					MessageContent: &gmproto.MessageContent{Content: "Image from phone"},
				},
			}},
		},
	})
	if got, _ := store.GetConversation("mms-arch"); got.Tab != db.TabArchive || got.QualifyingActivityTS != 0 {
		t.Fatalf("after Frame 1 Image from phone = %+v, want TabArchive QualifyingActivityTS=0", got)
	}
	handler.handleMessage(&libgm.WrappedMessage{
		IsOld: false,
		Message: &gmproto.Message{
			MessageID:      "mms-pending-1",
			ConversationID: "mms-arch",
			Timestamp:      200 * 1000,
			SenderParticipant: &gmproto.Participant{
				FullName: "Alice",
				ID:       &gmproto.SmallInfo{Number: "+15551112222"},
			},
			MessageInfo: []*gmproto.MessageInfo{{
				Data: &gmproto.MessageInfo_MediaContent{
					MediaContent: &gmproto.MediaContent{
						MediaID:  "media-1",
						MimeType: "image/jpeg",
					},
				},
			}},
		},
	})
	if got, _ := store.GetConversation("mms-arch"); got.Tab != db.TabInbox || got.QualifyingActivityTS != 200 {
		t.Fatalf("after Frame 2 hydration = %+v, want TabInbox QualifyingActivityTS=200", got)
	}

	if err := store.SetConversationTab("mms-arch", db.TabArchive); err != nil {
		t.Fatal(err)
	}
	handler.handleMessage(&libgm.WrappedMessage{
		IsOld: false,
		Message: &gmproto.Message{
			MessageID:      "tap-unresolved-live",
			ConversationID: "mms-arch",
			Timestamp:      300 * 1000,
			SenderParticipant: &gmproto.Participant{
				FullName: "Alice",
				ID:       &gmproto.SmallInfo{Number: "+15551112222"},
			},
			MessageInfo: []*gmproto.MessageInfo{{
				Data: &gmproto.MessageInfo_MessageContent{
					MessageContent: &gmproto.MessageContent{Content: `Loved "nonexistent target"`},
				},
			}},
		},
	})
	if got, _ := store.GetConversation("mms-arch"); got.Tab != db.TabArchive || got.QualifyingActivityTS != 200 {
		t.Fatalf("after unresolved live tapback = %+v, want TabArchive QualifyingActivityTS=200", got)
	}
	if tapMsg, _ := store.GetMessageByID("tap-unresolved-live"); tapMsg == nil {
		t.Fatal("expected unresolved live tapback stored as fallback message")
	}
}

func TestHandleMessage_RemovesOnlyMatchingTmpPlaceholder(t *testing.T) {
	store, err := db.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	if err := store.UpsertMessage(&db.Message{
		MessageID:      "tmp_match",
		ConversationID: "c1",
		Body:           "pending 1",
		IsFromMe:       true,
		TimestampMS:    1000,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertMessage(&db.Message{
		MessageID:      "tmp_other",
		ConversationID: "c1",
		Body:           "pending 2",
		IsFromMe:       true,
		TimestampMS:    1001,
	}); err != nil {
		t.Fatal(err)
	}

	var (
		conversationChanges int
		messagesChangedFor  string
	)
	handler := &EventHandler{
		Store:  store,
		Logger: zerolog.Nop(),
		OnConversationsChange: func() {
			conversationChanges++
		},
		OnMessagesChange: func(conversationID string) {
			messagesChangedFor = conversationID
		},
	}

	handler.handleMessage(&libgm.WrappedMessage{
		Message: &gmproto.Message{
			MessageID:      "real_msg_1",
			ConversationID: "c1",
			Timestamp:      2000 * 1000,
			TmpID:          "tmp_match",
			SenderParticipant: &gmproto.Participant{
				IsMe:     true,
				FullName: "Me",
				ID:       &gmproto.SmallInfo{Number: "+15551234567"},
			},
			MessageInfo: []*gmproto.MessageInfo{{
				Data: &gmproto.MessageInfo_MessageContent{
					MessageContent: &gmproto.MessageContent{Content: "delivered"},
				},
			}},
		},
	})

	if got, err := store.GetMessageByID("tmp_match"); err != nil {
		t.Fatalf("lookup tmp_match: %v", err)
	} else if got != nil {
		t.Fatalf("tmp_match should have been removed, got %+v", got)
	}

	if got, err := store.GetMessageByID("tmp_other"); err != nil {
		t.Fatalf("lookup tmp_other: %v", err)
	} else if got == nil {
		t.Fatal("tmp_other should remain in the store")
	}

	if got, err := store.GetMessageByID("real_msg_1"); err != nil {
		t.Fatalf("lookup real message: %v", err)
	} else if got == nil {
		t.Fatal("real echoed message should be stored")
	}
	if messagesChangedFor != "c1" {
		t.Fatalf("messages change callback conversation = %q, want c1", messagesChangedFor)
	}
	if conversationChanges != 1 {
		t.Fatalf("conversation change callback count = %d, want 1", conversationChanges)
	}
}

func TestHandleMessage_BumpsConversationTimestamp(t *testing.T) {
	store, err := db.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: "c1",
		Name:           "Alice",
		LastMessageTS:  1000,
	}); err != nil {
		t.Fatal(err)
	}

	handler := &EventHandler{
		Store:  store,
		Logger: zerolog.Nop(),
	}

	handler.handleMessage(&libgm.WrappedMessage{
		Message: &gmproto.Message{
			MessageID:      "m1",
			ConversationID: "c1",
			Timestamp:      3000 * 1000,
			SenderParticipant: &gmproto.Participant{
				IsMe:     false,
				FullName: "Alice",
				ID:       &gmproto.SmallInfo{Number: "+15551234567"},
			},
			MessageInfo: []*gmproto.MessageInfo{{
				Data: &gmproto.MessageInfo_MessageContent{
					MessageContent: &gmproto.MessageContent{Content: "latest"},
				},
			}},
		},
	})

	convo, err := store.GetConversation("c1")
	if err != nil {
		t.Fatalf("get conversation: %v", err)
	}
	if convo.LastMessageTS != 3000 {
		t.Fatalf("conversation last_message_ts = %d, want 3000", convo.LastMessageTS)
	}
}

func TestHandlePingFailed_EndsGenerationAfterThreeConsecutiveFailures(t *testing.T) {
	var connectionLost, sessionInvalid int
	handler := &EventHandler{
		Logger: zerolog.Nop(),
		OnConnectionLost: func() {
			connectionLost++
		},
		OnSessionInvalid: func() {
			sessionInvalid++
		},
	}

	// libgm supplies the consecutive count; guard the exact threshold before the
	// Wave 1 supervisor takes ownership of ending a connection generation.
	for _, errorCount := range []int{1, 2, 3} {
		handler.Handle(&events.PingFailed{ErrorCount: errorCount})
		wantConnectionLost := 0
		if errorCount == 3 {
			wantConnectionLost = 1
		}
		if connectionLost != wantConnectionLost {
			t.Fatalf("connection-lost callbacks after ErrorCount %d = %d, want %d", errorCount, connectionLost, wantConnectionLost)
		}
		if sessionInvalid != 0 {
			t.Fatalf("session-invalid callbacks after ErrorCount %d = %d, want 0", errorCount, sessionInvalid)
		}
	}
}

func TestHandleRecoveryEvents_TriggerRealtimeGapCallback(t *testing.T) {
	var reasons []string
	var phoneResponding []bool
	var sessionInvalid, connectionLost int
	handler := &EventHandler{
		Logger: zerolog.Nop(),
		OnRealtimeGapRecovered: func(reason string) {
			reasons = append(reasons, reason)
		},
		OnPhoneRespondingChange: func(responding bool) {
			phoneResponding = append(phoneResponding, responding)
		},
		OnSessionInvalid: func() {
			sessionInvalid++
		},
		OnConnectionLost: func() {
			connectionLost++
		},
	}

	handler.Handle(&events.PhoneNotResponding{})
	// Phone reachability is not credential validity. Keep this distinction when
	// the Wave 1 supervisor assumes connection-lifecycle ownership.
	if sessionInvalid != 0 {
		t.Fatalf("session-invalid callbacks after PhoneNotResponding = %d, want 0", sessionInvalid)
	}
	if connectionLost != 0 {
		t.Fatalf("connection-lost callbacks after PhoneNotResponding = %d, want 0", connectionLost)
	}
	handler.Handle(&events.ListenRecovered{})
	handler.Handle(&events.PhoneRespondingAgain{})

	if len(reasons) != 2 {
		t.Fatalf("recovery callback count = %d, want 2", len(reasons))
	}
	if reasons[0] != "listen_recovered" {
		t.Fatalf("first recovery reason = %q, want %q", reasons[0], "listen_recovered")
	}
	if reasons[1] != "phone_responding_again" {
		t.Fatalf("second recovery reason = %q, want %q", reasons[1], "phone_responding_again")
	}
	if len(phoneResponding) != 2 {
		t.Fatalf("phone responding callback count = %d, want 2", len(phoneResponding))
	}
	if phoneResponding[0] != false || phoneResponding[1] != true {
		t.Fatalf("phone responding callbacks = %v, want [false true]", phoneResponding)
	}
}

func TestMaybePersistRotatedCookies(t *testing.T) {
	authData := libgm.NewAuthData()
	authData.SetCookies(map[string]string{"SID": "initial"})
	gmClient := libgm.NewClient(authData, nil, zerolog.Nop(), exhttp.ClientSettings{})
	now := time.Date(2026, time.July, 20, 12, 0, 0, 0, time.UTC)
	sessionPath := filepath.Join(t.TempDir(), "session.json")
	handler := &EventHandler{
		Logger:              zerolog.Nop(),
		SessionPath:         sessionPath,
		Client:              &Client{GM: gmClient, Logger: zerolog.Nop()},
		Now:                 func() time.Time { return now },
		PersistCookiesEvery: 5 * time.Minute,
	}

	handler.Handle(&events.ListenRecovered{})
	assertSavedCookie := func(want string) {
		t.Helper()
		sessionData, err := LoadSession(sessionPath)
		if err != nil {
			t.Fatalf("LoadSession(): %v", err)
		}
		var savedAuth struct {
			Cookies map[string]string `json:"cookies"`
		}
		if err := json.Unmarshal(sessionData.AuthDataJSON, &savedAuth); err != nil {
			t.Fatalf("unmarshal saved auth data: %v", err)
		}
		if savedAuth.Cookies["SID"] != want {
			t.Fatalf("saved SID = %q, want %q", savedAuth.Cookies["SID"], want)
		}
	}
	assertSavedCookie("initial")

	firstSentinel := time.Unix(1, 0)
	if err := os.Chtimes(sessionPath, firstSentinel, firstSentinel); err != nil {
		t.Fatalf("set first sentinel mtime: %v", err)
	}
	now = now.Add(time.Minute)
	handler.Handle(&events.ListenRecovered{})
	info, err := os.Stat(sessionPath)
	if err != nil {
		t.Fatalf("stat throttled session: %v", err)
	}
	if !info.ModTime().Equal(firstSentinel) {
		t.Fatalf("throttled event rewrote session: mtime = %v, want %v", info.ModTime(), firstSentinel)
	}

	authData.SetCookies(map[string]string{"SID": "rotated"})
	now = now.Add(5 * time.Minute)
	handler.Handle(&events.ListenRecovered{})
	assertSavedCookie("rotated")
	info, err = os.Stat(sessionPath)
	if err != nil {
		t.Fatalf("stat rotated session: %v", err)
	}
	if info.ModTime().Equal(firstSentinel) {
		t.Fatal("changed cookies did not rewrite session after throttle window")
	}

	secondSentinel := time.Unix(2, 0)
	if err := os.Chtimes(sessionPath, secondSentinel, secondSentinel); err != nil {
		t.Fatalf("set second sentinel mtime: %v", err)
	}
	now = now.Add(6 * time.Minute)
	handler.Handle(&events.ListenRecovered{})
	info, err = os.Stat(sessionPath)
	if err != nil {
		t.Fatalf("stat unchanged session: %v", err)
	}
	if !info.ModTime().Equal(secondSentinel) {
		t.Fatalf("unchanged cookies rewrote session: mtime = %v, want %v", info.ModTime(), secondSentinel)
	}
}

// A failed cookie save must retry well before the full persist interval (a
// transient failure should not cost ~5 minutes of durability) while still
// being throttled, and must leave the change-detect hash alone so the pending
// rotation is not silently dropped.
func TestMaybePersistRotatedCookiesRetriesFailedSave(t *testing.T) {
	authData := libgm.NewAuthData()
	authData.SetCookies(map[string]string{"SID": "initial"})
	gmClient := libgm.NewClient(authData, nil, zerolog.Nop(), exhttp.ClientSettings{})
	now := time.Date(2026, time.July, 22, 12, 0, 0, 0, time.UTC)

	// A regular file where the session's parent directory belongs makes every
	// save fail with ENOTDIR, deterministically and without depending on file
	// permissions (which root would ignore). Removing it lets a retry succeed.
	dir := t.TempDir()
	blocker := filepath.Join(dir, "blocked")
	if err := os.WriteFile(blocker, []byte("not a directory"), 0o600); err != nil {
		t.Fatalf("write blocker: %v", err)
	}
	sessionPath := filepath.Join(blocker, "session.json")

	const interval = 5 * time.Minute
	retryAfter := interval / cookieSaveRetryDivisor
	var logs strings.Builder
	handler := &EventHandler{
		Logger:              zerolog.New(&logs),
		SessionPath:         sessionPath,
		Client:              &Client{GM: gmClient, Logger: zerolog.Nop()},
		Now:                 func() time.Time { return now },
		PersistCookiesEvery: interval,
	}
	saveAttempts := func() int {
		return strings.Count(logs.String(), "Failed to persist rotated Google cookies")
	}

	handler.Handle(&events.ListenRecovered{})
	if got := saveAttempts(); got != 1 {
		t.Fatalf("failed save attempts after first event = %d, want 1", got)
	}

	// Still inside the shortened window: a retry must not fire per event.
	now = now.Add(retryAfter / 2)
	handler.Handle(&events.ListenRecovered{})
	if got := saveAttempts(); got != 1 {
		t.Fatalf("failed save attempts inside retry window = %d, want 1", got)
	}

	// The shortened window has elapsed, far short of the full interval.
	now = now.Add(retryAfter / 2)
	handler.Handle(&events.ListenRecovered{})
	if got := saveAttempts(); got != 2 {
		t.Fatalf("failed save attempts after retry window = %d, want 2", got)
	}

	if err := os.Remove(blocker); err != nil {
		t.Fatalf("clear blocker: %v", err)
	}
	now = now.Add(retryAfter)
	handler.Handle(&events.ListenRecovered{})
	sessionData, err := LoadSession(sessionPath)
	if err != nil {
		t.Fatalf("LoadSession() after recovered save: %v", err)
	}
	var savedAuth struct {
		Cookies map[string]string `json:"cookies"`
	}
	if err := json.Unmarshal(sessionData.AuthDataJSON, &savedAuth); err != nil {
		t.Fatalf("unmarshal saved auth data: %v", err)
	}
	// The failures must not have recorded the cookie hash; otherwise this save
	// would have been skipped as "unchanged" and the rotation lost.
	if savedAuth.Cookies["SID"] != "initial" {
		t.Fatalf("saved SID = %q, want %q", savedAuth.Cookies["SID"], "initial")
	}
}

func TestHandleMessage_NotifiesOnlyFreshIncomingMessages(t *testing.T) {
	store, err := db.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	handler := &EventHandler{
		Store:  store,
		Logger: zerolog.Nop(),
	}

	var notified []*db.Message
	handler.OnIncomingMessage = func(message *db.Message) {
		notified = append(notified, message)
	}

	handler.handleMessage(&libgm.WrappedMessage{
		Message: &gmproto.Message{
			MessageID:      "incoming-live",
			ConversationID: "c1",
			Timestamp:      1000 * 1000,
			SenderParticipant: &gmproto.Participant{
				IsMe:     false,
				FullName: "Alice",
				ID:       &gmproto.SmallInfo{Number: "+15551234567"},
			},
			MessageInfo: []*gmproto.MessageInfo{{
				Data: &gmproto.MessageInfo_MessageContent{
					MessageContent: &gmproto.MessageContent{Content: "live"},
				},
			}},
		},
	})

	handler.handleMessage(&libgm.WrappedMessage{
		IsOld: true,
		Message: &gmproto.Message{
			MessageID:      "incoming-old",
			ConversationID: "c1",
			Timestamp:      2000 * 1000,
			SenderParticipant: &gmproto.Participant{
				IsMe:     false,
				FullName: "Alice",
				ID:       &gmproto.SmallInfo{Number: "+15551234567"},
			},
			MessageInfo: []*gmproto.MessageInfo{{
				Data: &gmproto.MessageInfo_MessageContent{
					MessageContent: &gmproto.MessageContent{Content: "old"},
				},
			}},
		},
	})

	handler.handleMessage(&libgm.WrappedMessage{
		Message: &gmproto.Message{
			MessageID:      "outgoing-live",
			ConversationID: "c1",
			Timestamp:      3000 * 1000,
			SenderParticipant: &gmproto.Participant{
				IsMe:     true,
				FullName: "Me",
				ID:       &gmproto.SmallInfo{Number: "+15550001111"},
			},
			MessageInfo: []*gmproto.MessageInfo{{
				Data: &gmproto.MessageInfo_MessageContent{
					MessageContent: &gmproto.MessageContent{Content: "outgoing"},
				},
			}},
		},
	})

	if len(notified) != 1 {
		t.Fatalf("incoming notification count = %d, want 1", len(notified))
	}
	if notified[0].MessageID != "incoming-live" {
		t.Fatalf("incoming notification message_id = %q, want %q", notified[0].MessageID, "incoming-live")
	}
}

func TestHandleMessage_SchedulesPendingMediaRefreshForUndownloadedMMS(t *testing.T) {
	store, err := db.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	handler := &EventHandler{
		Store:  store,
		Logger: zerolog.Nop(),
	}

	var got struct {
		conversationID string
		messageID      string
	}
	handler.OnPendingMedia = func(conversationID, messageID string) {
		got.conversationID = conversationID
		got.messageID = messageID
	}

	handler.handleMessage(&libgm.WrappedMessage{
		Message: &gmproto.Message{
			MessageID:      "incoming-mms",
			ConversationID: "c1",
			Timestamp:      1000 * 1000,
			Type:           3,
			SenderParticipant: &gmproto.Participant{
				IsMe:     false,
				FullName: "Alice",
				ID:       &gmproto.SmallInfo{Number: "+15551234567"},
			},
			MessageInfo: []*gmproto.MessageInfo{{
				Data: &gmproto.MessageInfo_MessageContent{
					MessageContent: &gmproto.MessageContent{Content: "Image from phone"},
				},
			}},
		},
	})

	if got.conversationID != "c1" {
		t.Fatalf("conversationID = %q, want c1", got.conversationID)
	}
	if got.messageID != "incoming-mms" {
		t.Fatalf("messageID = %q, want incoming-mms", got.messageID)
	}
}

func TestHandleTyping_ResolvesParticipantName(t *testing.T) {
	store, err := db.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: "c1",
		Name:           "Weekend Hiking Group",
		IsGroup:        true,
		Participants:   `[{"name":"Alice","number":"+15551234567"},{"name":"Me","number":"+15550001111","is_me":true}]`,
		LastMessageTS:  1000,
	}); err != nil {
		t.Fatal(err)
	}

	handler := &EventHandler{
		Store:  store,
		Logger: zerolog.Nop(),
	}

	var got struct {
		conversationID string
		senderName     string
		senderNumber   string
		typing         bool
	}
	handler.OnTypingChange = func(conversationID, senderName, senderNumber string, typing bool) {
		got.conversationID = conversationID
		got.senderName = senderName
		got.senderNumber = senderNumber
		got.typing = typing
	}

	handler.Handle(&gmproto.TypingData{
		ConversationID: "c1",
		User:           &gmproto.User{Number: "+15551234567"},
		Type:           gmproto.TypingTypes_STARTED_TYPING,
	})

	if got.conversationID != "c1" {
		t.Fatalf("conversationID = %q, want c1", got.conversationID)
	}
	if got.senderName != "Alice" {
		t.Fatalf("senderName = %q, want Alice", got.senderName)
	}
	if got.senderNumber != "+15551234567" {
		t.Fatalf("senderNumber = %q, want +15551234567", got.senderNumber)
	}
	if !got.typing {
		t.Fatal("typing = false, want true")
	}
}

func TestHandleMessageAndConversationUnarchiveBehavior(t *testing.T) {
	store, err := db.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	customTab, err := store.CreateTab("Keep")
	if err != nil {
		t.Fatalf("CreateTab: %v", err)
	}
	handler := &EventHandler{Store: store, Logger: zerolog.Nop()}

	seedArchived := func(convID, msgID string, ts int64) {
		t.Helper()
		if err := store.UpsertConversation(&db.Conversation{
			ConversationID: convID,
			Name:           convID,
			LastMessageTS:  ts,
			SourcePlatform: "sms",
		}); err != nil {
			t.Fatalf("seed conv %s: %v", convID, err)
		}
		if msgID != "" {
			if err := store.UpsertMessage(&db.Message{
				MessageID:      msgID,
				ConversationID: convID,
				Body:           "seed",
				TimestampMS:    ts,
				Status:         "OUTGOING_SENDING",
				IsFromMe:       true,
			}); err != nil {
				t.Fatalf("seed msg %s: %v", msgID, err)
			}
		}
		if err := store.SetConversationTab(convID, db.TabArchive); err != nil {
			t.Fatalf("archive %s: %v", convID, err)
		}
	}

	incomingGM := func(msgID, convID, body string, tsMS int64) *gmproto.Message {
		return &gmproto.Message{
			MessageID:      msgID,
			ConversationID: convID,
			Timestamp:      tsMS * 1000,
			SenderParticipant: &gmproto.Participant{
				IsMe:     false,
				FullName: "Alice",
				ID:       &gmproto.SmallInfo{Number: "+15551234567"},
			},
			MessageInfo: []*gmproto.MessageInfo{{
				Data: &gmproto.MessageInfo_MessageContent{
					MessageContent: &gmproto.MessageContent{Content: body},
				},
			}},
		}
	}

	t.Run("old replay, status update, empty stub, tapback, and tmp echo keep archived", func(t *testing.T) {
		seedArchived("c-stay", "tmp_local_1", 1000)

		// 1) IsOld replay
		handler.Handle(&libgm.WrappedMessage{
			IsOld:   true,
			Message: incomingGM("m-old", "c-stay", "old replay", 2000),
		})
		// 2) Empty stub
		handler.Handle(&libgm.WrappedMessage{
			Message: &gmproto.Message{
				MessageID:      "m-stub",
				ConversationID: "c-stay",
				Timestamp:      2000 * 1000,
				MessageStatus:  &gmproto.MessageStatus{Status: gmproto.MessageStatusType_INCOMING_COMPLETE},
			},
		})
		// 3) Tapback reaction
		handler.Handle(&libgm.WrappedMessage{
			Message: incomingGM("m-tapback", "c-stay", `Loved "seed"`, 2000),
		})
		// 4) Echo of local tmp_ send
		handler.Handle(&libgm.WrappedMessage{
			Message: &gmproto.Message{
				MessageID:      "m-echo",
				TmpID:          "tmp_local_1",
				ConversationID: "c-stay",
				Timestamp:      2000 * 1000,
				SenderParticipant: &gmproto.Participant{
					IsMe: true,
				},
				MessageInfo: []*gmproto.MessageInfo{{
					Data: &gmproto.MessageInfo_MessageContent{
						MessageContent: &gmproto.MessageContent{Content: "seed"},
					},
				}},
			},
		})
		// 5) Status update on existing message
		handler.Handle(&libgm.WrappedMessage{
			Message: &gmproto.Message{
				MessageID:      "m-echo",
				ConversationID: "c-stay",
				Timestamp:      2000 * 1000,
				SenderParticipant: &gmproto.Participant{
					IsMe: true,
				},
				MessageStatus: &gmproto.MessageStatus{Status: gmproto.MessageStatusType_OUTGOING_DELIVERED},
				MessageInfo: []*gmproto.MessageInfo{{
					Data: &gmproto.MessageInfo_MessageContent{
						MessageContent: &gmproto.MessageContent{Content: "seed"},
					},
				}},
			},
		})
		// 6) Non-conversational TOMBSTONE and deleted message frames keep archived.
		for _, tc := range []struct {
			id     string
			status gmproto.MessageStatusType
			body   string
		}{
			{"m-tombstone", gmproto.MessageStatusType_TOMBSTONE_PROTOCOL_SWITCH_TO_TEXT, "Switched to SMS/MMS"},
			{"m-tombstone-prefixed", gmproto.MessageStatusType_MESSAGE_STATUS_TOMBSTONE_PARTICIPANT_REMOVED_FROM_GROUP, "Participant removed"},
			{"m-deleted", gmproto.MessageStatusType_MESSAGE_DELETED, "Deleted message"},
			{"m-incoming-deleted", gmproto.MessageStatusType_INCOMING_DELETED, "Deleted incoming message"},
			{"m-outgoing-deleted", gmproto.MessageStatusType_OUTGOING_DELETED, "Deleted outgoing message"},
		} {
			m := incomingGM(tc.id, "c-stay", tc.body, 2500)
			m.MessageStatus = &gmproto.MessageStatus{Status: tc.status}
			handler.Handle(&libgm.WrappedMessage{Message: m})
		}
		// 7) Remote KEEP_ARCHIVED / ARCHIVED conversation snapshot
		handler.Handle(&gmproto.Conversation{
			ConversationID:       "c-stay",
			Name:                 "c-stay",
			LastMessageTimestamp: 3000 * 1000,
			Status:               gmproto.ConversationStatus_KEEP_ARCHIVED,
		})
		// 7) Locally archived ACTIVE conversation receiving snapshot alone (or tapback/stub) stays archived.
		seedArchived("c-local-active", "", 1000)
		handler.Handle(&gmproto.Conversation{
			ConversationID:       "c-local-active",
			Name:                 "c-local-active",
			LastMessageTimestamp: 3000 * 1000,
			Status:               gmproto.ConversationStatus_ACTIVE,
		})

		got, err := store.GetConversation("c-stay")
		if err != nil {
			t.Fatalf("get c-stay: %v", err)
		}
		if got.Tab != db.TabArchive {
			t.Fatalf("c-stay tab = %q, want %q", got.Tab, db.TabArchive)
		}
		if localGot, err := store.GetConversation("c-local-active"); err != nil || localGot.Tab != db.TabArchive {
			t.Fatalf("c-local-active tab = %q (err=%v), want %q", localGot.Tab, err, db.TabArchive)
		}
	})

	t.Run("SPAM_FOLDER and KEEP_ARCHIVED suppress unarchive in both event orders", func(t *testing.T) {
		// Order A: Conversation snapshot inserts directly as SPAM_FOLDER, then live message arrives.
		handler.Handle(&gmproto.Conversation{
			ConversationID:       "c-spam-first",
			Name:                 "Spammer",
			LastMessageTimestamp: 1000 * 1000,
			Status:               gmproto.ConversationStatus_SPAM_FOLDER,
		})
		if got, err := store.GetConversation("c-spam-first"); err != nil || got.Tab != db.TabArchive || !got.KeepArchived {
			t.Fatalf("inserted spam conv = %+v, err=%v; want TabArchive keep=true", got, err)
		}
		handler.Handle(&libgm.WrappedMessage{
			Message: incomingGM("m-spam-1", "c-spam-first", "Free prize", 2000),
		})
		if got, _ := store.GetConversation("c-spam-first"); got.Tab != db.TabArchive {
			t.Fatalf("spam message unarchived c-spam-first: tab = %q", got.Tab)
		}

		// Order B: Pre-archived thread gets live message before KEEP_ARCHIVED / SPAM_FOLDER snapshot.
		seedArchived("c-spam-race", "", 1000)
		handler.Handle(&libgm.WrappedMessage{
			Message: incomingGM("m-spam-2", "c-spam-race", "Spam arrives first", 2000),
		})
		handler.Handle(&gmproto.Conversation{
			ConversationID:       "c-spam-race",
			Name:                 "Spammer 2",
			LastMessageTimestamp: 2000 * 1000,
			Status:               gmproto.ConversationStatus_SPAM_FOLDER,
		})
		if got, _ := store.GetConversation("c-spam-race"); got.Tab != db.TabArchive || !got.KeepArchived {
			t.Fatalf("out-of-order spam conv = %+v, want TabArchive keep=true", got)
		}
	})

	t.Run("two-phase Google media placeholder keeps archived on Frame 1 and unarchives on Frame 2", func(t *testing.T) {
		seedArchived("c-media-2phase", "", 1000)

		// Frame 1: contentless INCOMING_AUTO_DOWNLOADING placeholder.
		handler.Handle(&libgm.WrappedMessage{
			Message: &gmproto.Message{
				MessageID:      "m-mms-1",
				ConversationID: "c-media-2phase",
				Timestamp:      2000 * 1000,
				MessageStatus:  &gmproto.MessageStatus{Status: gmproto.MessageStatusType_INCOMING_AUTO_DOWNLOADING},
				SenderParticipant: &gmproto.Participant{
					FullName: "Alice",
					ID:       &gmproto.SmallInfo{Number: "+15551234567"},
				},
			},
		})
		if got, _ := store.GetConversation("c-media-2phase"); got.Tab != db.TabArchive {
			t.Fatalf("frame 1 pending placeholder tab = %q, want %q", got.Tab, db.TabArchive)
		}

		// Frame 2: same MessageID arrives hydrated with media.
		handler.Handle(&libgm.WrappedMessage{
			Message: &gmproto.Message{
				MessageID:      "m-mms-1",
				ConversationID: "c-media-2phase",
				Timestamp:      2000 * 1000,
				MessageStatus:  &gmproto.MessageStatus{Status: gmproto.MessageStatusType_INCOMING_COMPLETE},
				SenderParticipant: &gmproto.Participant{
					FullName: "Alice",
					ID:       &gmproto.SmallInfo{Number: "+15551234567"},
				},
				MessageInfo: []*gmproto.MessageInfo{{
					Data: &gmproto.MessageInfo_MediaContent{
						MediaContent: &gmproto.MediaContent{
							MediaID:       "mms-media-1",
							MimeType:      "image/jpeg",
							DecryptionKey: []byte{0x01, 0x02},
						},
					},
				}},
			},
		})
		if got, _ := store.GetConversation("c-media-2phase"); got.Tab != db.TabInbox {
			t.Fatalf("frame 2 hydrated media tab = %q, want %q", got.Tab, db.TabInbox)
		}
	})

	t.Run("live incoming message unarchives even when snapshot ran first", func(t *testing.T) {
		seedArchived("c-unarch-snap-first", "", 1000)

		handler.Handle(&gmproto.Conversation{
			ConversationID:       "c-unarch-snap-first",
			Name:                 "75226",
			LastMessageTimestamp: 2000 * 1000,
			Unread:               true,
			Status:               gmproto.ConversationStatus_ACTIVE,
		})
		handler.Handle(&libgm.WrappedMessage{
			Message: incomingGM("m-otp", "c-unarch-snap-first", "Your code is 840711", 2000),
		})
		got, err := store.GetConversation("c-unarch-snap-first")
		if err != nil {
			t.Fatalf("get conv: %v", err)
		}
		if got.Tab != db.TabInbox {
			t.Fatalf("tab = %q, want %q", got.Tab, db.TabInbox)
		}
	})

	t.Run("live incoming message without snapshot unarchives", func(t *testing.T) {
		seedArchived("c-unarch-msg-only", "", 1000)

		handler.Handle(&libgm.WrappedMessage{
			Message: incomingGM("m-live", "c-unarch-msg-only", "New SMS", 2000),
		})
		got, err := store.GetConversation("c-unarch-msg-only")
		if err != nil {
			t.Fatalf("get conv: %v", err)
		}
		if got.Tab != db.TabInbox {
			t.Fatalf("tab = %q, want %q", got.Tab, db.TabInbox)
		}
	})

	t.Run("live incoming message preserves custom tabs", func(t *testing.T) {
		if err := store.UpsertConversation(&db.Conversation{
			ConversationID: "c-custom",
			Name:           "Custom",
			LastMessageTS:  1000,
			SourcePlatform: "sms",
		}); err != nil {
			t.Fatalf("seed c-custom: %v", err)
		}
		if err := store.SetConversationTab("c-custom", customTab.TabID); err != nil {
			t.Fatalf("set custom tab: %v", err)
		}
		handler.Handle(&gmproto.Conversation{
			ConversationID:       "c-custom",
			Name:                 "Custom",
			LastMessageTimestamp: 2000 * 1000,
			Unread:               true,
			Status:               gmproto.ConversationStatus_ACTIVE,
		})
		handler.Handle(&libgm.WrappedMessage{
			Message: incomingGM("m-custom", "c-custom", "Hello", 2000),
		})
		got, err := store.GetConversation("c-custom")
		if err != nil {
			t.Fatalf("get c-custom: %v", err)
		}
		if got.Tab != customTab.TabID {
			t.Fatalf("custom tab = %q, want %q", got.Tab, customTab.TabID)
		}
	})
}

func TestColdGoogleSnapshotPreservesMicrosecondWatermark(t *testing.T) {
	store, err := db.New(":memory:")
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer store.Close()

	handler := &EventHandler{
		Store:  store,
		Logger: zerolog.Nop(),
	}

	incomingUS := func(id, convID, body string, tsUS int64) *gmproto.Message {
		return &gmproto.Message{
			MessageID:      id,
			ConversationID: convID,
			Timestamp:      tsUS,
			MessageStatus:  &gmproto.MessageStatus{Status: gmproto.MessageStatusType_INCOMING_COMPLETE},
			SenderParticipant: &gmproto.Participant{
				FullName: "Alice",
				ID:       &gmproto.SmallInfo{Number: "+15551234567"},
			},
			MessageInfo: []*gmproto.MessageInfo{{
				Data: &gmproto.MessageInfo_MessageContent{
					MessageContent: &gmproto.MessageContent{Content: body},
				},
			}},
		}
	}

	// Cold snapshot at 200500us (200ms + 500us) in archive before messages are fetched.
	handler.Handle(&gmproto.Conversation{
		ConversationID:       "cold-us",
		Name:                 "Cold Microsecond",
		LastMessageTimestamp: 200500,
		Status:               gmproto.ConversationStatus_ARCHIVED,
	})
	convo, err := store.GetConversation("cold-us")
	if err != nil {
		t.Fatalf("GetConversation(cold-us): %v", err)
	}
	if convo.Tab != db.TabArchive || convo.LastMessageTS != 200 || convo.LastMessageUS != 200500 || convo.ArchivedUS != 200500 {
		t.Fatalf("cold-us = %+v, want TabArchive LastMessageTS=200 LastMessageUS=200500 ArchivedUS=200500", convo)
	}

	// Earlier message within the same millisecond (200100us < 200500us) must stay archived even on IsOld=false.
	handler.Handle(&libgm.WrappedMessage{
		IsOld:   false,
		Message: incomingUS("m-200100", "cold-us", "older same ms", 200100),
	})
	if got, _ := store.GetConversation("cold-us"); got.Tab != db.TabArchive {
		t.Fatalf("after older same-ms message tab = %q, want %q", got.Tab, db.TabArchive)
	}

	// Newer message within the same millisecond (200900us > 200500us) must unarchive.
	handler.Handle(&libgm.WrappedMessage{
		IsOld:   false,
		Message: incomingUS("m-200900", "cold-us", "newer same ms", 200900),
	})
	if got, _ := store.GetConversation("cold-us"); got.Tab != db.TabInbox || got.QualifyingActivityUS != 200900 || got.LastMessageUS != 200900 {
		t.Fatalf("after newer same-ms message convo = %+v, want TabInbox QualifyingActivityUS=200900 LastMessageUS=200900", got)
	}
}

func TestHandleMessage_RemovesAliasedAndUntaggedTmpPlaceholdersSafely(t *testing.T) {
	store, err := db.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	// 1. Web UI placeholder mapped to a wire UUID via outgoing_tmp_aliases.
	const wireUUID = "22222222-3333-4444-8555-666666666666"
	if err := store.RegisterOutgoingTmpAlias(wireUUID, "tmp_mx_aliased"); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertMessage(&db.Message{
		MessageID:      "tmp_mx_aliased",
		ConversationID: "c1",
		Body:           "via web ui",
		Status:         "OUTGOING_SENDING",
		IsFromMe:       true,
		TimestampMS:    1000,
	}); err != nil {
		t.Fatal(err)
	}

	// 2. Two identical untagged sends ("ok"); second must survive a status update on the first canonical echo.
	for _, m := range []*db.Message{
		{MessageID: "tmp_ok_1", ConversationID: "c1", Body: "ok", Status: "OUTGOING_SENDING", IsFromMe: true, TimestampMS: 2000},
		{MessageID: "tmp_ok_2", ConversationID: "c1", Body: "ok", Status: "OUTGOING_SENDING", IsFromMe: true, TimestampMS: 2500},
	} {
		if err := store.UpsertMessage(m); err != nil {
			t.Fatal(err)
		}
	}

	handler := &EventHandler{Store: store, Logger: zerolog.Nop()}

	// Echo with wireUUID removes tmp_mx_aliased.
	handler.handleMessage(&libgm.WrappedMessage{
		Message: &gmproto.Message{
			MessageID:      "17790",
			ConversationID: "c1",
			Timestamp:      1500 * 1000,
			TmpID:          wireUUID,
			SenderParticipant: &gmproto.Participant{
				IsMe: true, FullName: "Me", ID: &gmproto.SmallInfo{Number: "+15551234567"},
			},
			MessageStatus: &gmproto.MessageStatus{Status: gmproto.MessageStatusType_OUTGOING_DELIVERED},
			MessageInfo: []*gmproto.MessageInfo{{
				Data: &gmproto.MessageInfo_MessageContent{MessageContent: &gmproto.MessageContent{Content: "via web ui"}},
			}},
		},
	})
	if m, _ := store.GetMessageByID("tmp_mx_aliased"); m != nil {
		t.Fatalf("tmp_mx_aliased should have been removed via UUID alias, got %+v", m)
	}

	// First untagged echo removes tmp_ok_1 only.
	handler.handleMessage(&libgm.WrappedMessage{
		Message: &gmproto.Message{
			MessageID:      "17791",
			ConversationID: "c1",
			Timestamp:      2200 * 1000,
			SenderParticipant: &gmproto.Participant{
				IsMe: true, FullName: "Me", ID: &gmproto.SmallInfo{Number: "+15551234567"},
			},
			MessageStatus: &gmproto.MessageStatus{Status: gmproto.MessageStatusType_OUTGOING_DELIVERED},
			MessageInfo: []*gmproto.MessageInfo{{
				Data: &gmproto.MessageInfo_MessageContent{MessageContent: &gmproto.MessageContent{Content: "ok"}},
			}},
		},
	})
	if m, _ := store.GetMessageByID("tmp_ok_1"); m != nil {
		t.Fatalf("tmp_ok_1 should have been removed by fallback, got %+v", m)
	}
	if m, _ := store.GetMessageByID("tmp_ok_2"); m == nil {
		t.Fatal("tmp_ok_2 should remain until its own echo arrives")
	}

	// A read-receipt status update for 17791 (without TmpID) must NOT consume tmp_ok_2.
	handler.handleMessage(&libgm.WrappedMessage{
		Message: &gmproto.Message{
			MessageID:      "17791",
			ConversationID: "c1",
			Timestamp:      2200 * 1000,
			SenderParticipant: &gmproto.Participant{
				IsMe: true, FullName: "Me", ID: &gmproto.SmallInfo{Number: "+15551234567"},
			},
			MessageStatus: &gmproto.MessageStatus{Status: gmproto.MessageStatusType_OUTGOING_DISPLAYED},
			MessageInfo: []*gmproto.MessageInfo{{
				Data: &gmproto.MessageInfo_MessageContent{MessageContent: &gmproto.MessageContent{Content: "ok"}},
			}},
		},
	})
	if m, _ := store.GetMessageByID("tmp_ok_2"); m == nil {
		t.Fatal("status update on 17791 must not delete tmp_ok_2")
	}

	// Self-echoed TmpID == MessageID should be treated as uncorrelated on fresh arrival.
	handler.handleMessage(&libgm.WrappedMessage{
		Message: &gmproto.Message{
			MessageID:      "17792",
			ConversationID: "c1",
			Timestamp:      2600 * 1000,
			TmpID:          "17792",
			SenderParticipant: &gmproto.Participant{
				IsMe: true, FullName: "Me", ID: &gmproto.SmallInfo{Number: "+15551234567"},
			},
			MessageStatus: &gmproto.MessageStatus{Status: gmproto.MessageStatusType_OUTGOING_DELIVERED},
			MessageInfo: []*gmproto.MessageInfo{{
				Data: &gmproto.MessageInfo_MessageContent{MessageContent: &gmproto.MessageContent{Content: "ok"}},
			}},
		},
	})
	if m, _ := store.GetMessageByID("tmp_ok_2"); m != nil {
		t.Fatalf("tmp_ok_2 should have been removed when self-echoed TmpID==MessageID, got %+v", m)
	}
}

func TestHandleMessage_UncorrelatedWireTmpIDFallsThroughAndRecordsEarlyEcho(t *testing.T) {
	store, err := db.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: "c1", Name: "Test", SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}
	// Placeholder exists, but its outgoing_tmp_aliases row failed to register / expired.
	if err := store.UpsertMessage(&db.Message{
		MessageID: "tmp_unaliased", ConversationID: "c1", Body: "fallback text", Status: "OUTGOING_SENDING", IsFromMe: true, TimestampMS: 1000,
	}); err != nil {
		t.Fatal(err)
	}

	h := &EventHandler{Store: store, Logger: zerolog.Nop()}
	h.handleMessage(&libgm.WrappedMessage{
		Message: &gmproto.Message{
			MessageID:      "18010",
			ConversationID: "c1",
			Timestamp:      1500 * 1000,
			TmpID:          "99999999-9999-4999-8999-999999999999",
			SenderParticipant: &gmproto.Participant{
				IsMe: true, FullName: "Me", ID: &gmproto.SmallInfo{Number: "+15550000"},
			},
			MessageStatus: &gmproto.MessageStatus{Status: gmproto.MessageStatusType_OUTGOING_DELIVERED},
			MessageInfo: []*gmproto.MessageInfo{{
				Data: &gmproto.MessageInfo_MessageContent{MessageContent: &gmproto.MessageContent{Content: "fallback text"}},
			}},
		},
	})
	if m, err := store.GetMessageByID("tmp_unaliased"); err != nil || m == nil {
		t.Fatalf("expected uncorrelated tagged echo NOT to fall through to heuristic deletion of tmp_unaliased, got m=%+v err=%v", m, err)
	}
	// Whereas an untagged echo still reconciles tmp_unaliased via heuristic fallback.
	h.handleMessage(&libgm.WrappedMessage{
		Message: &gmproto.Message{
			MessageID:      "18010-untagged",
			ConversationID: "c1",
			Timestamp:      1550 * 1000,
			TmpID:          "",
			SenderParticipant: &gmproto.Participant{
				IsMe: true, FullName: "Me", ID: &gmproto.SmallInfo{Number: "+15550000"},
			},
			MessageStatus: &gmproto.MessageStatus{Status: gmproto.MessageStatusType_OUTGOING_DELIVERED},
			MessageInfo: []*gmproto.MessageInfo{{
				Data: &gmproto.MessageInfo_MessageContent{MessageContent: &gmproto.MessageContent{Content: "fallback text"}},
			}},
		},
	})
	if m, err := store.GetMessageByID("tmp_unaliased"); err != nil || m != nil {
		t.Fatalf("expected untagged echo to reconcile tmp_unaliased via fallback, got m=%+v err=%v", m, err)
	}

	// Early tagged echo arriving before placeholder insertion records wireTmpID -> canonicalID.
	const earlyWireID = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	h.handleMessage(&libgm.WrappedMessage{
		Message: &gmproto.Message{
			MessageID:      "18011",
			ConversationID: "c1",
			Timestamp:      2500 * 1000,
			TmpID:          earlyWireID,
			SenderParticipant: &gmproto.Participant{
				IsMe: true, FullName: "Me", ID: &gmproto.SmallInfo{Number: "+15550000"},
			},
			MessageStatus: &gmproto.MessageStatus{Status: gmproto.MessageStatusType_OUTGOING_DELIVERED},
			MessageInfo: []*gmproto.MessageInfo{{
				Data: &gmproto.MessageInfo_MessageContent{MessageContent: &gmproto.MessageContent{Content: "early tagged"}},
			}},
		},
	})
	resolved, err := store.RecordOutgoingMessageForWireTmpID(&db.Message{
		MessageID: "v2-early-req", ConversationID: "c1", Body: "early tagged", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: 2400,
	}, earlyWireID, "")
	if err != nil || resolved != "18011" {
		t.Fatalf("RecordOutgoingMessageForWireTmpID after early tagged echo = (%q, %v), want 18011", resolved, err)
	}
	if m, _ := store.GetMessageByID("v2-early-req"); m != nil {
		t.Fatalf("stale placeholder v2-early-req should not be inserted: %+v", m)
	}
}

func TestStoreAndReconcileGoogleMessage_AtomicProvisionalReassignment(t *testing.T) {
	store, err := db.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: "c1", Name: "Test", SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}

	const wireA = "11111111-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	const wireB = "22222222-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	if err := store.RegisterOutgoingTmpAlias(wireA, "tmp_om_A"); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertMessage(&db.Message{
		MessageID: "tmp_om_A", ConversationID: "c1", Body: "dup", Status: "OUTGOING_SENDING", IsFromMe: true, TimestampMS: 1000, SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.RegisterOutgoingTmpAlias(wireB, "tmp_om_B"); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertMessage(&db.Message{
		MessageID: "tmp_om_B", ConversationID: "c1", Body: "dup", Status: "OUTGOING_SENDING", IsFromMe: true, TimestampMS: 1100, SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}

	h := &EventHandler{Store: store, Logger: zerolog.Nop()}
	mkMsg := func(id, wireTmpID, body string, status gmproto.MessageStatusType, ts int64) *libgm.WrappedMessage {
		var info []*gmproto.MessageInfo
		if body != "" {
			info = []*gmproto.MessageInfo{{
				Data: &gmproto.MessageInfo_MessageContent{MessageContent: &gmproto.MessageContent{Content: body}},
			}}
		}
		return &libgm.WrappedMessage{
			Message: &gmproto.Message{
				MessageID: id, ConversationID: "c1", Timestamp: ts * 1000, TmpID: wireTmpID,
				SenderParticipant: &gmproto.Participant{IsMe: true, FullName: "Me", ID: &gmproto.SmallInfo{Number: "+15550000"}},
				MessageStatus:     &gmproto.MessageStatus{Status: status},
				MessageInfo:       info,
			},
		}
	}

	// Failed untagged event must not touch pending placeholders.
	h.handleMessage(mkMsg("18900", "", "dup", gmproto.MessageStatusType_OUTGOING_FAILED_GENERIC, 1150))
	if m, _ := store.GetMessageByID("tmp_om_A"); m == nil {
		t.Fatal("failed untagged event deleted tmp_om_A")
	}

	// Untagged arrival for B reaches contentless first, then hydrates body -> provisionally claims tmp_om_A.
	h.handleMessage(mkMsg("18901", "", "", gmproto.MessageStatusType_OUTGOING_COMPLETE, 1200))
	if m, _ := store.GetMessageByID("tmp_om_A"); m == nil {
		t.Fatal("contentless 18901 deleted tmp_om_A")
	}
	h.handleMessage(mkMsg("18901", "", "dup", gmproto.MessageStatusType_OUTGOING_COMPLETE, 1200))
	if m, _ := store.GetMessageByID("tmp_om_A"); m != nil {
		t.Fatalf("hydrated 18901 should provisionally consume tmp_om_A, got %+v", m)
	}

	// Tagged status update for B restores tmp_om_A and deletes tmp_om_B.
	h.handleMessage(mkMsg("18901", wireB, "dup", gmproto.MessageStatusType_OUTGOING_DELIVERED, 1200))
	if m, _ := store.GetMessageByID("tmp_om_A"); m == nil {
		t.Fatal("tagged update for B did not restore displaced tmp_om_A")
	}
	if m, _ := store.GetMessageByID("tmp_om_B"); m != nil {
		t.Fatalf("tagged update for B left tmp_om_B: %+v", m)
	}

	// Untagged arrival for A now cleans up restored tmp_om_A.
	h.handleMessage(mkMsg("18902", "", "dup", gmproto.MessageStatusType_OUTGOING_DELIVERED, 1300))
	if m, _ := store.GetMessageByID("tmp_om_A"); m != nil {
		t.Fatalf("tmp_om_A should be deleted when 18902 arrives, got %+v", m)
	}
}
