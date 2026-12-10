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

<<<<<<< HEAD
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

func TestHandleConversationSetsAndTransitionsDisplayProtocol(t *testing.T) {
	store, err := db.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	handler := &EventHandler{
		Store:  store,
		Logger: zerolog.Nop(),
	}

	handler.Handle(&events.ClientReady{
		SessionID: "sess-1",
		Conversations: []*gmproto.Conversation{
			{
				ConversationID:       "conv-rcs",
				Name:                 "Oliver",
				Type:                 gmproto.ConversationType_RCS,
				LastMessageTimestamp: 2000 * 1000,
			},
			{
				ConversationID:       "conv-sms",
				Name:                 "Bank",
				Type:                 gmproto.ConversationType_SMS,
				LastMessageTimestamp: 1000 * 1000,
			},
		},
	})

	rcsConv, err := store.GetConversation("conv-rcs")
	if err != nil {
		t.Fatalf("get conv-rcs: %v", err)
	}
	if rcsConv.DisplayProtocol != "RCS" {
		t.Fatalf("conv-rcs display_protocol = %q, want RCS", rcsConv.DisplayProtocol)
	}

	smsConv, err := store.GetConversation("conv-sms")
	if err != nil {
		t.Fatalf("get conv-sms: %v", err)
	}
	if smsConv.DisplayProtocol != "Text" {
		t.Fatalf("conv-sms display_protocol = %q, want Text", smsConv.DisplayProtocol)
	}

	// Explicit transition Text -> RCS -> Text, and unknown preserves existing.
	handler.Handle(&gmproto.Conversation{
		ConversationID:       "conv-sms",
		Name:                 "Bank",
		Type:                 gmproto.ConversationType_RCS,
		LastMessageTimestamp: 3000 * 1000,
	})
	smsConv, _ = store.GetConversation("conv-sms")
	if smsConv.DisplayProtocol != "RCS" {
		t.Fatalf("conv-sms after RCS event = %q, want RCS", smsConv.DisplayProtocol)
	}

	handler.Handle(&gmproto.Conversation{
		ConversationID:       "conv-sms",
		Name:                 "Bank",
		Type:                 gmproto.ConversationType_UNKNOWN_CONVERSATION_TYPE,
		LastMessageTimestamp: 4000 * 1000,
	})
	smsConv, _ = store.GetConversation("conv-sms")
	if smsConv.DisplayProtocol != "RCS" {
		t.Fatalf("conv-sms after unknown type event = %q, want RCS", smsConv.DisplayProtocol)
	}

	handler.Handle(&gmproto.Conversation{
		ConversationID:       "conv-sms",
		Name:                 "Bank",
		Type:                 gmproto.ConversationType_SMS,
		LastMessageTimestamp: 5000 * 1000,
	})
	smsConv, _ = store.GetConversation("conv-sms")
	if smsConv.DisplayProtocol != "Text" {
		t.Fatalf("conv-sms after SMS event = %q, want Text", smsConv.DisplayProtocol)
	}
}

func TestHandleMessageInfersRCSFromMessageTypeWithoutClobberingFallback(t *testing.T) {
	store, err := db.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: "c-unknown",
		Name:           "Friend",
		LastMessageTS:  1000,
		SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID:    "c-text",
		Name:              "Fallback",
		LastMessageTS:     5000,
		SourcePlatform:    "sms",
		DisplayProtocol:   "Text",
		DisplayProtocolTS: 5000,
	}); err != nil {
		t.Fatal(err)
	}

	handler := &EventHandler{
		Store:  store,
		Logger: zerolog.Nop(),
	}

	// Message Type 4 (RCS) fills blank display_protocol even with INCOMING_COMPLETE status.
	handler.handleMessage(&libgm.WrappedMessage{
		Message: &gmproto.Message{
			MessageID:      "m-rcs-in",
			ConversationID: "c-unknown",
			Timestamp:      2000 * 1000,
			Type:           4,
			MessageStatus:  &gmproto.MessageStatus{Status: gmproto.MessageStatusType_INCOMING_COMPLETE},
			MessageInfo: []*gmproto.MessageInfo{{
				Data: &gmproto.MessageInfo_MessageContent{
					MessageContent: &gmproto.MessageContent{Content: "hello over rcs"},
				},
			}},
		},
	})
	cUnknown, _ := store.GetConversation("c-unknown")
	if cUnknown.DisplayProtocol != "RCS" {
		t.Fatalf("c-unknown display_protocol = %q, want RCS", cUnknown.DisplayProtocol)
	}

	// Single SMS fallback (Type 1) in an RCS thread does NOT downgrade RCS to Text.
	handler.handleMessage(&libgm.WrappedMessage{
		Message: &gmproto.Message{
			MessageID:      "m-sms-fallback",
			ConversationID: "c-unknown",
			Timestamp:      3000 * 1000,
			Type:           1,
			MessageStatus:  &gmproto.MessageStatus{Status: gmproto.MessageStatusType_OUTGOING_COMPLETE},
			MessageInfo: []*gmproto.MessageInfo{{
				Data: &gmproto.MessageInfo_MessageContent{
					MessageContent: &gmproto.MessageContent{Content: "sent as sms fallback"},
				},
			}},
		},
	})
	cUnknown, _ = store.GetConversation("c-unknown")
	if cUnknown.DisplayProtocol != "RCS" {
		t.Fatalf("c-unknown after SMS fallback = %q, want RCS", cUnknown.DisplayProtocol)
	}

	// Historical Type 4 message older than Text conversation's DisplayProtocolTS does not overwrite Text.
	handler.handleMessage(&libgm.WrappedMessage{
		IsOld: true,
		Message: &gmproto.Message{
			MessageID:      "m-old-rcs",
			ConversationID: "c-text",
			Timestamp:      1000 * 1000,
			Type:           4,
			MessageStatus:  &gmproto.MessageStatus{Status: gmproto.MessageStatusType_INCOMING_COMPLETE},
			MessageInfo: []*gmproto.MessageInfo{{
				Data: &gmproto.MessageInfo_MessageContent{
					MessageContent: &gmproto.MessageContent{Content: "older rcs"},
				},
			}},
		},
	})
	cText, _ := store.GetConversation("c-text")
	if cText.DisplayProtocol != "Text" {
		t.Fatalf("c-text after older Type 4 = %q, want Text", cText.DisplayProtocol)
	}

	// Type 4 with OUTGOING_FAILED_RECIPIENT_LOST_RCS must NOT promote blank or Text threads to RCS.
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: "c-lost-rcs",
		Name:           "LostRCS",
		LastMessageTS:  1000,
		SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		convID       string
		msgID        string
		ts           int64
		wantProtocol string
	}{
		{"c-lost-rcs", "m-lost-1", 6000, ""},
		{"c-text", "m-lost-2", 6000, "Text"},
	} {
		handler.handleMessage(&libgm.WrappedMessage{
			Message: &gmproto.Message{
				MessageID:      tc.msgID,
				ConversationID: tc.convID,
				Timestamp:      tc.ts * 1000,
				Type:           4,
				MessageStatus:  &gmproto.MessageStatus{Status: gmproto.MessageStatusType_OUTGOING_FAILED_RECIPIENT_LOST_RCS},
				MessageInfo: []*gmproto.MessageInfo{{
					Data: &gmproto.MessageInfo_MessageContent{
						MessageContent: &gmproto.MessageContent{Content: "failed rcs"},
					},
				}},
			},
		})
		conv, _ := store.GetConversation(tc.convID)
		if conv.DisplayProtocol != tc.wantProtocol {
			t.Fatalf("%s after RECIPIENT_LOST_RCS Type 4 = %q, want %q", tc.convID, conv.DisplayProtocol, tc.wantProtocol)
		}
	}
}

func TestSyncConversationDisplayProtocol(t *testing.T) {
	store, err := db.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	if err := store.UpsertConversation(&db.Conversation{
		ConversationID:    "c-sync",
		Name:              "Oliver",
		LastMessageTS:     4000,
		SourcePlatform:    "sms",
		DisplayProtocol:   "Text",
		DisplayProtocolTS: 2000,
	}); err != nil {
		t.Fatal(err)
	}

	// Stale snapshot (1500 < 2000) is ignored.
	if changed := SyncConversationDisplayProtocol(store, zerolog.Nop(), &gmproto.Conversation{
		ConversationID:       "c-sync",
		Type:                 gmproto.ConversationType_RCS,
		LastMessageTimestamp: 1500 * 1000,
	}); changed {
		t.Fatal("stale sync reported changed = true")
	}
	got, _ := store.GetConversation("c-sync")
	if got.DisplayProtocol != "Text" {
		t.Fatalf("stale sync changed protocol = %q, want Text", got.DisplayProtocol)
	}

	// Unknown type does not overwrite existing protocol.
	if changed := SyncConversationDisplayProtocol(store, zerolog.Nop(), &gmproto.Conversation{
		ConversationID:       "c-sync",
		Type:                 gmproto.ConversationType_UNKNOWN_CONVERSATION_TYPE,
		LastMessageTimestamp: 5000 * 1000,
	}); changed {
		t.Fatal("unknown type sync reported changed = true")
	}
	got, _ = store.GetConversation("c-sync")
	if got.DisplayProtocol != "Text" {
		t.Fatalf("unknown type sync changed protocol = %q, want Text", got.DisplayProtocol)
	}

	// Newer RCS conversation upgrades Text -> RCS even when LastMessageTS is higher.
	if changed := SyncConversationDisplayProtocol(store, zerolog.Nop(), &gmproto.Conversation{
		ConversationID:       "c-sync",
		Type:                 gmproto.ConversationType_RCS,
		LastMessageTimestamp: 3000 * 1000,
	}); !changed {
		t.Fatal("newer RCS sync reported changed = false")
	}
	got, _ = store.GetConversation("c-sync")
	if got.DisplayProtocol != "RCS" || got.DisplayProtocolTS != 3000 {
		t.Fatalf("after RCS sync = %+v, want RCS@3000", got)
	}
	// Repeating exact same snapshot reports changed = false.
	if changed := SyncConversationDisplayProtocol(store, zerolog.Nop(), &gmproto.Conversation{
		ConversationID:       "c-sync",
		Type:                 gmproto.ConversationType_RCS,
		LastMessageTimestamp: 3000 * 1000,
	}); changed {
		t.Fatal("idempotent repeat sync reported changed = true")
	}
}

func TestHandleMessageStubsInferProtocolWithoutEmptyStubOrIncomingNotify(t *testing.T) {
	store, err := db.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	for _, id := range []string{"c-stub-tombstone", "c-stub-displayed", "c-sms-inc-disp"} {
		if err := store.UpsertConversation(&db.Conversation{
			ConversationID: id,
			Name:           id,
			LastMessageTS:  1000,
			SourcePlatform: "sms",
		}); err != nil {
			t.Fatal(err)
		}
	}

	incomingCalls := 0
	convChanges := 0
	handler := &EventHandler{
		Store:  store,
		Logger: zerolog.Nop(),
		OnIncomingMessage: func(*db.Message) {
			incomingCalls++
		},
		OnConversationsChange: func() {
			convChanges++
		},
	}

	// Empty incoming RCS protocol tombstone infers RCS and fires conversation
	// change, without storing an "Empty message" stub or firing OnIncomingMessage.
	handler.handleMessage(&libgm.WrappedMessage{
		Message: &gmproto.Message{
			MessageID:      "m-tombstone-rcs",
			ConversationID: "c-stub-tombstone",
			Timestamp:      2000 * 1000,
			MessageStatus:  &gmproto.MessageStatus{Status: gmproto.MessageStatusType_MESSAGE_STATUS_TOMBSTONE_RCS_NORM_PARTICIPANT_UPGRADED},
		},
	})
	if msgs, err := store.GetMessagesByConversation("c-stub-tombstone", 10); err != nil || len(msgs) != 0 {
		t.Fatalf("tombstone stub stored messages = (%+v, %v), want 0", msgs, err)
	}
	convTomb, _ := store.GetConversation("c-stub-tombstone")
	if convTomb.DisplayProtocol != "RCS" {
		t.Fatalf("tombstone stub protocol = %q, want RCS", convTomb.DisplayProtocol)
	}
	if incomingCalls != 0 {
		t.Fatalf("OnIncomingMessage calls = %d, want 0", incomingCalls)
	}
	if convChanges != 1 {
		t.Fatalf("OnConversationsChange calls = %d, want 1", convChanges)
	}

	// Contentless non-tombstone OUTGOING_DISPLAYED stub is skipped without
	// inferring DisplayProtocol or storing a stub row.
	handler.handleMessage(&libgm.WrappedMessage{
		Message: &gmproto.Message{
			MessageID:      "m-out-disp-empty",
			ConversationID: "c-stub-displayed",
			Timestamp:      2500 * 1000,
			MessageStatus:  &gmproto.MessageStatus{Status: gmproto.MessageStatusType_OUTGOING_DISPLAYED},
			SenderParticipant: &gmproto.Participant{
				IsMe: true,
			},
		},
	})
	if msgs, err := store.GetMessagesByConversation("c-stub-displayed", 10); err != nil || len(msgs) != 0 {
		t.Fatalf("OUTGOING_DISPLAYED stub stored messages = (%+v, %v), want 0", msgs, err)
	}
	convDisp, _ := store.GetConversation("c-stub-displayed")
	if convDisp.DisplayProtocol != "" {
		t.Fatalf("OUTGOING_DISPLAYED non-tombstone stub protocol = %q, want empty", convDisp.DisplayProtocol)
	}
	if convChanges != 1 {
		t.Fatalf("OnConversationsChange calls = %d, want 1", convChanges)
	}

	// INCOMING_DISPLAYED alone on Type == 1 SMS must NOT infer RCS.
	handler.handleMessage(&libgm.WrappedMessage{
		Message: &gmproto.Message{
			MessageID:      "m-in-disp-sms",
			ConversationID: "c-sms-inc-disp",
			Timestamp:      3000 * 1000,
			Type:           1,
			MessageStatus:  &gmproto.MessageStatus{Status: gmproto.MessageStatusType_INCOMING_DISPLAYED},
			MessageInfo: []*gmproto.MessageInfo{{
				Data: &gmproto.MessageInfo_MessageContent{
					MessageContent: &gmproto.MessageContent{Content: "sms body"},
				},
			}},
		},
	})
	convSMS, _ := store.GetConversation("c-sms-inc-disp")
	if convSMS.DisplayProtocol != "" {
		t.Fatalf("Type=1 INCOMING_DISPLAYED protocol = %q, want empty", convSMS.DisplayProtocol)
	}

	// Type == 4 with INCOMING_DISPLAYED infers RCS.
	handler.handleMessage(&libgm.WrappedMessage{
		Message: &gmproto.Message{
			MessageID:      "m-in-disp-rcs",
			ConversationID: "c-sms-inc-disp",
			Timestamp:      3500 * 1000,
			Type:           4,
			MessageStatus:  &gmproto.MessageStatus{Status: gmproto.MessageStatusType_INCOMING_DISPLAYED},
			MessageInfo: []*gmproto.MessageInfo{{
				Data: &gmproto.MessageInfo_MessageContent{
					MessageContent: &gmproto.MessageContent{Content: "rcs body"},
				},
			}},
		},
	})
	convSMS, _ = store.GetConversation("c-sms-inc-disp")
	if convSMS.DisplayProtocol != "RCS" {
		t.Fatalf("Type=4 INCOMING_DISPLAYED protocol = %q, want RCS", convSMS.DisplayProtocol)
	}
}
