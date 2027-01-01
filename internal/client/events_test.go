package client

import (
	"crypto/sha256"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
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

// Both saves read the cookies through SessionData, which takes libgm's cookie
// lock itself. Holding that lock around the call hangs the event handler as
// soon as a response is waiting to write new cookies.
func TestSavingSessionWhileCookiesChangeDoesNotDeadlock(t *testing.T) {
	for _, tc := range []struct {
		name  string
		event any
	}{
		{"token refresh", &events.AuthTokenRefreshed{}},
		{"rotated cookies", &events.ListenRecovered{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			authData := libgm.NewAuthData()
			authData.SetCookies(map[string]string{"SID": "initial"})
			authData.TachyonAuthToken = []byte("token")
			// A file where the session's directory belongs fails each save before
			// it reaches the disk, so many rounds stay fast.
			blocker := filepath.Join(t.TempDir(), "blocked")
			if err := os.WriteFile(blocker, nil, 0o600); err != nil {
				t.Fatalf("write blocker: %v", err)
			}
			now := time.Date(2026, time.December, 14, 12, 0, 0, 0, time.UTC)
			handler := &EventHandler{
				Logger:      zerolog.Nop(),
				SessionPath: filepath.Join(blocker, "session.json"),
				Client:      &Client{GM: libgm.NewClient(authData, nil, zerolog.Nop(), exhttp.ClientSettings{}), Logger: zerolog.Nop()},
				// Each event is past the last one's throttle window.
				Now: func() time.Time { now = now.Add(time.Hour); return now },
			}

			stop, stopped := make(chan struct{}), make(chan struct{})
			stopWriting := sync.OnceFunc(func() { close(stop) })
			defer stopWriting()
			go func() {
				defer close(stopped)
				for i := 0; ; i++ {
					select {
					case <-stop:
						return
					default:
						authData.SetCookies(map[string]string{"SID": strconv.Itoa(i)})
					}
				}
			}()

			done := make(chan struct{})
			go func() {
				defer close(done)
				for range 2000 {
					handler.Handle(tc.event)
				}
			}()
			select {
			case <-done:
			case <-time.After(30 * time.Second):
				t.Fatal("saving the session deadlocked with a cookie update")
			}

			// With nothing in the way, the same event saves the session. A second
			// one, with the same cookies, must not keep the lock either.
			stopWriting()
			<-stopped
			handler.SessionPath = filepath.Join(t.TempDir(), "session.json")
			handler.Handle(tc.event)
			handler.Handle(tc.event)
			if !authData.CookiesLock.TryLock() {
				t.Fatal("saving the session left the cookies locked")
			}
			authData.CookiesLock.Unlock()
			session, err := LoadSession(handler.SessionPath)
			if err != nil {
				t.Fatalf("the session wasn't saved: %v", err)
			}
			var saved libgm.AuthData
			if err := json.Unmarshal(session.AuthDataJSON, &saved); err != nil {
				t.Fatalf("unmarshal saved auth data: %v", err)
			}
			if string(saved.TachyonAuthToken) != "token" || saved.Cookies["SID"] != authData.Cookies["SID"] {
				t.Fatalf("saved token %q and SID %q, want %q and %q", saved.TachyonAuthToken, saved.Cookies["SID"], "token", authData.Cookies["SID"])
			}
		})
	}
}

// The next check compares the cookies with the ones it remembers. If those
// weren't the ones it saved, it could take a real change for no change.
func TestRotatedCookieSaveRemembersTheCookiesItSaved(t *testing.T) {
	authData := libgm.NewAuthData()
	authData.SetCookies(map[string]string{"SID": "initial"})
	now := time.Date(2026, time.December, 14, 12, 0, 0, 0, time.UTC)
	handler := &EventHandler{
		Logger:      zerolog.Nop(),
		SessionPath: filepath.Join(t.TempDir(), "session.json"),
		Client:      &Client{GM: libgm.NewClient(authData, nil, zerolog.Nop(), exhttp.ClientSettings{}), Logger: zerolog.Nop()},
		Now:         func() time.Time { now = now.Add(time.Hour); return now },
	}

	stop, stopped := make(chan struct{}), make(chan struct{})
	defer func() { close(stop); <-stopped }()
	go func() {
		defer close(stopped)
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
				authData.SetCookies(map[string]string{"SID": strconv.Itoa(i)})
			}
		}
	}()

	for range 50 {
		handler.Handle(&events.ListenRecovered{})
		session, err := LoadSession(handler.SessionPath)
		if err != nil {
			t.Fatalf("LoadSession(): %v", err)
		}
		var saved libgm.AuthData
		if err := json.Unmarshal(session.AuthDataJSON, &saved); err != nil {
			t.Fatalf("unmarshal saved auth data: %v", err)
		}
		cookies, err := json.Marshal(saved.Cookies)
		if err != nil {
			t.Fatalf("marshal saved cookies: %v", err)
		}
		if sha256.Sum256(cookies) != handler.lastCookieHash {
			t.Fatalf("saved %s but remembers other cookies", cookies)
		}
	}
}

// A refresh changes the token and often nothing else.
func TestAuthRefreshSavesTheTokenWhenCookiesAreUnchanged(t *testing.T) {
	authData := libgm.NewAuthData()
	authData.SetCookies(map[string]string{"SID": "unchanged"})
	handler := &EventHandler{
		Logger:      zerolog.Nop(),
		SessionPath: filepath.Join(t.TempDir(), "session.json"),
		Client:      &Client{GM: libgm.NewClient(authData, nil, zerolog.Nop(), exhttp.ClientSettings{}), Logger: zerolog.Nop()},
	}
	for _, token := range []string{"first", "second"} {
		authData.TachyonAuthToken = []byte(token)
		handler.Handle(&events.AuthTokenRefreshed{})
		session, err := LoadSession(handler.SessionPath)
		if err != nil {
			t.Fatalf("LoadSession(): %v", err)
		}
		var saved libgm.AuthData
		if err := json.Unmarshal(session.AuthDataJSON, &saved); err != nil {
			t.Fatalf("unmarshal saved auth data: %v", err)
		}
		if string(saved.TachyonAuthToken) != token {
			t.Fatalf("saved token = %q, want %q", saved.TachyonAuthToken, token)
		}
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

func TestHandleMessage_SavedReplayIsSilent(t *testing.T) {
	store, err := db.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	old := &libgm.WrappedMessage{Message: &gmproto.Message{
		MessageID: "700", ConversationID: "2916", Timestamp: 1000 * 1000, Type: 3,
		MessageInfo: []*gmproto.MessageInfo{{
			Data: &gmproto.MessageInfo_MessageContent{MessageContent: &gmproto.MessageContent{Content: "Image from phone"}},
		}},
	}}
	h := &EventHandler{Store: store, Logger: zerolog.Nop()}
	h.handleMessage(old)
	if err := store.UpsertMessage(&db.Message{
		MessageID: "700", ConversationID: "4100", TimestampMS: 86400000, Body: "new message",
	}); err != nil {
		t.Fatal(err)
	}

	h.OnIncomingMessage = func(*db.Message) { t.Error("replay notified as incoming") }
	h.OnPhoneRespondingChange = func(bool) { t.Error("replay changed phone state") }
	h.OnPendingMedia = func(string, string) { t.Error("replay scheduled media refresh") }
	h.OnMessagesChange = func(string) { t.Error("replay announced message change") }
	h.OnConversationsChange = func() { t.Error("replay announced conversation change") }
	h.handleMessage(old)
}

func TestHandleMessageChecksEditsOnlyOnFirstLiveDelivery(t *testing.T) {
	store, err := db.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	var checks []string
	h := &EventHandler{Store: store, Logger: zerolog.Nop()}
	h.OnGoogleEditCandidates = func(convID, id string, candidates []*db.Message) {
		if convID != "c" || len(candidates) != 1 || candidates[0].MessageID != "a" {
			t.Fatalf("check %s/%s with candidates %v", convID, id, candidates)
		}
		checks = append(checks, id)
	}
	deliver := func(id string, ms int64, old bool) {
		h.handleMessage(&libgm.WrappedMessage{IsOld: old, Message: &gmproto.Message{
			MessageID: id, ConversationID: "c", Timestamp: ms * 1000,
			MessageStatus: &gmproto.MessageStatus{Status: gmproto.MessageStatusType_OUTGOING_COMPLETE},
			MessageInfo: []*gmproto.MessageInfo{{
				Data: &gmproto.MessageInfo_MessageContent{MessageContent: &gmproto.MessageContent{Content: id}},
			}},
		}})
	}
	deliver("a", 1000, false)
	deliver("history", 1001, true)
	deliver("history", 1001, false)
	deliver("b", 1001, false)
	deliver("b", 1001, false)
	if !slices.Equal(checks, []string{"b"}) {
		t.Fatalf("edit checks = %v, want only b once", checks)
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

func TestHandleTyping_SkipsExactSelfInDirectThread(t *testing.T) {
	store, err := db.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: "d1",
		Name:           "Dana",
		Participants: `[
			{"name":"Dana","number":"+15550102"},
			{"name":"Me","number":"+14793456789","is_me":true}
		]`,
	}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, number string
		want         int
	}{
		{"exact self", "+14793456789", 0},
		{"peer", "+15550102", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			handler := &EventHandler{Store: store, Logger: zerolog.Nop()}
			handler.OnTypingChange = func(string, string, string, bool) { calls++ }
			handler.Handle(&gmproto.TypingData{
				ConversationID: "d1",
				User:           &gmproto.User{Number: tc.number},
				Type:           gmproto.TypingTypes_STARTED_TYPING,
			})
			if calls != tc.want {
				t.Fatalf("typing callbacks = %d, want %d", calls, tc.want)
			}
		})
	}
}

func TestHandleTyping_SkipsSelfByNormalizedNumber(t *testing.T) {
	store, err := db.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: "c1",
		Name:           "Weekend Hiking Group",
		IsGroup:        true,
		// Eve shares self's normalized number after the self entry: self still wins.
		Participants: `[
			{"name":"Me","number":"(479) 345-6789","is_me":true},
			{"name":"Eve","number":"4793456789"},
			{"name":"Alice","number":"+4793456789"},
			{"name":"Bob","number":"\u00a0+15550100"},
			{"name":"Carol","number":"+1 555-0100"},
			{"name":"Dana","number":"+1 (479) 345-6789"},
			{"name":"Me","number":"+14793456789","is_me":true}
		]`,
	}); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name, number string
		wantNames    []string
	}{
		{"self", "479.345.6789", nil},
		{"Norwegian peer with same digits as US self", "+4793456789", []string{"Alice"}},
		{"first match wins over a padded stored number", "+15550100", []string{"Bob"}},
		{"padded sender", " +15550100\t", []string{"Bob"}},
		// An exact raw match on the later self entry must not win over Dana's earlier normalized match.
		{"later self does not hide peer", "+14793456789", []string{"Dana"}},
		{"unknown group sender", "+15559999", []string{""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var names []string
			handler := &EventHandler{Store: store, Logger: zerolog.Nop()}
			handler.OnTypingChange = func(conversationID, name, number string, typing bool) {
				if conversationID != "c1" || !typing {
					t.Errorf("typing callback = %q typing=%v, want c1 typing=true", conversationID, typing)
				}
				if want := strings.TrimSpace(tc.number); number != want {
					t.Errorf("sender number = %q, want %q", number, want)
				}
				names = append(names, name)
			}
			handler.Handle(&gmproto.TypingData{
				ConversationID: "c1",
				User:           &gmproto.User{Number: tc.number},
				Type:           gmproto.TypingTypes_STARTED_TYPING,
			})
			if !slices.Equal(names, tc.wantNames) {
				t.Fatalf("typing senders = %q, want %q", names, tc.wantNames)
			}
		})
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

func TestHandleMessage_ReconcilesContentlessOutgoingStatusAndDropsEmptyStubs(t *testing.T) {
	store, err := db.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: "c-stub", Name: "Stub Test", SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}

	h := &EventHandler{Store: store, Logger: zerolog.Nop()}
	mkMsg := func(id, wireTmpID, body string, isMe bool, status gmproto.MessageStatusType, ts int64) *libgm.WrappedMessage {
		var info []*gmproto.MessageInfo
		if body != "" {
			info = []*gmproto.MessageInfo{{
				Data: &gmproto.MessageInfo_MessageContent{MessageContent: &gmproto.MessageContent{Content: body}},
			}}
		}
		return &libgm.WrappedMessage{
			Message: &gmproto.Message{
				MessageID: id, ConversationID: "c-stub", Timestamp: ts * 1000, TmpID: wireTmpID,
				SenderParticipant: &gmproto.Participant{IsMe: isMe, FullName: "P", ID: &gmproto.SmallInfo{Number: "+15550000"}},
				MessageStatus:     &gmproto.MessageStatus{Status: status},
				MessageInfo:       info,
			},
		}
	}

	// 1. Existing message receives contentless OUTGOING_DELIVERED, OUTGOING_FAILED_GENERIC, OUTGOING_AWAITING_RETRY, OUTGOING_COMPLETE.
	if _, _, err := store.ClaimOutgoingSendKey("k_live_stub", "c-stub"); err != nil {
		t.Fatal(err)
	}
	localLive, err := store.ReserveGoogleTmpAliasForSendKey("wire-live-stub", "k_live_stub", "k_live_stub", "c-stub")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CompleteOutgoingSendKeyForWire("k_live_stub", "wire-live-stub", localLive, db.OutgoingSendStatusSent); err != nil {
		t.Fatal(err)
	}
	h.handleMessage(mkMsg("canon-live-1", "wire-live-stub", "hello live", true, gmproto.MessageStatusType_OUTGOING_SENDING, 1000))

	h.handleMessage(mkMsg("canon-live-1", "", "", true, gmproto.MessageStatusType_OUTGOING_FAILED_GENERIC, 1100))
	if k, err := store.GetOutgoingSendKey("k_live_stub"); err != nil || k.DeliveryStatus != db.OutgoingSendDeliveryFailed {
		t.Fatalf("after contentless OUTGOING_FAILED_GENERIC: (%+v, %v), want failed", k, err)
	}

	h.handleMessage(mkMsg("canon-live-1", "", "", true, gmproto.MessageStatusType_OUTGOING_AWAITING_RETRY, 1200))
	if k, err := store.GetOutgoingSendKey("k_live_stub"); err != nil || k.DeliveryStatus != db.OutgoingSendDeliveryRetrying {
		t.Fatalf("after contentless OUTGOING_AWAITING_RETRY: (%+v, %v), want retrying", k, err)
	}

	h.handleMessage(mkMsg("canon-live-1", "", "", true, gmproto.MessageStatusType_OUTGOING_DELIVERED, 1300))
	if k, err := store.GetOutgoingSendKey("k_live_stub"); err != nil || k.DeliveryStatus != db.OutgoingSendDeliveryDelivered {
		t.Fatalf("after contentless OUTGOING_DELIVERED: (%+v, %v), want delivered", k, err)
	}
	if m, err := store.GetMessageByID("canon-live-1"); err != nil || m == nil || m.Body != "hello live" || m.Status != "OUTGOING_DELIVERED" {
		t.Fatalf("canon-live-1 after contentless updates = (%+v, %v)", m, err)
	}

	// 2. Tagged contentless OUTGOING_FAILED_GENERIC before any canonical body frame updates delivery_status without creating an empty stub row.
	if _, _, err := store.ClaimOutgoingSendKey("k_live_early", "c-stub"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ReserveGoogleTmpAliasForSendKey("wire-live-early", "k_live_early", "k_live_early", "c-stub"); err != nil {
		t.Fatal(err)
	}
	h.handleMessage(mkMsg("canon-live-early", "wire-live-early", "", true, gmproto.MessageStatusType_OUTGOING_FAILED_GENERIC, 2000))
	if k, err := store.GetOutgoingSendKey("k_live_early"); err != nil || k.DeliveryStatus != db.OutgoingSendDeliveryFailed {
		t.Fatalf("tagged contentless failure before body = (%+v, %v), want failed", k, err)
	}
	if m, err := store.GetMessageByID("canon-live-early"); err != nil || m != nil {
		t.Fatalf("tagged contentless frame should not insert empty row, got (%+v, %v)", m, err)
	}

	// 3. Unrelated empty stub (unknown message ID, no alias) is still dropped.
	h.handleMessage(mkMsg("canon-unrelated-stub", "", "", true, gmproto.MessageStatusType_OUTGOING_COMPLETE, 3000))
	if m, err := store.GetMessageByID("canon-unrelated-stub"); err != nil || m != nil {
		t.Fatalf("unrelated empty stub should be skipped, got (%+v, %v)", m, err)
	}
}

func TestHandleMessage_LiveIncomingUnreadOrderingAndGuards(t *testing.T) {
	mkIncoming := func(convID, msgID, body string, tsMS int64, isOld bool, status gmproto.MessageStatusType) *libgm.WrappedMessage {
		var info []*gmproto.MessageInfo
		if body != "" {
			info = []*gmproto.MessageInfo{{
				Data: &gmproto.MessageInfo_MessageContent{MessageContent: &gmproto.MessageContent{Content: body}},
			}}
		}
		return &libgm.WrappedMessage{
			IsOld: isOld,
			Message: &gmproto.Message{
				MessageID:      msgID,
				ConversationID: convID,
				Timestamp:      tsMS * 1000,
				SenderParticipant: &gmproto.Participant{
					IsMe:     false,
					FullName: "Lisa Marino",
					ID:       &gmproto.SmallInfo{Number: "+15551234567"},
				},
				MessageStatus: &gmproto.MessageStatus{Status: status},
				MessageInfo:   info,
			},
		}
	}
	mkConv := func(convID string, tsMS int64, unread bool) *gmproto.Conversation {
		return &gmproto.Conversation{
			ConversationID:       convID,
			Name:                 "Lisa Marino",
			LastMessageTimestamp: tsMS * 1000,
			Unread:               unread,
			Participants: []*gmproto.Participant{{
				FullName: "Lisa Marino",
				ID:       &gmproto.SmallInfo{Number: "+15551234567"},
			}},
		}
	}

	t.Run("message before unread conversation snapshot keeps unread=1", func(t *testing.T) {
		store, err := db.New(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()

		const convID = "423"
		const tsMS int64 = 1798756047318
		if err := store.UpsertConversation(&db.Conversation{
			ConversationID: convID,
			Name:           "Lisa Marino",
			LastMessageTS:  tsMS - 5000,
			UnreadCount:    0,
		}); err != nil {
			t.Fatal(err)
		}

		convChanges := 0
		h := &EventHandler{
			Store:                 store,
			Logger:                zerolog.Nop(),
			OnConversationsChange: func() { convChanges++ },
		}

		h.Handle(mkIncoming(convID, "18842", "On my way", tsMS, false, gmproto.MessageStatusType_INCOMING_COMPLETE))
		convo, err := store.GetConversation(convID)
		if err != nil {
			t.Fatal(err)
		}
		if convo.UnreadCount != 1 || convo.LastMessageTS != tsMS {
			t.Fatalf("after message: UnreadCount=%d LastMessageTS=%d, want 1/%d", convo.UnreadCount, convo.LastMessageTS, tsMS)
		}
		if convChanges != 1 {
			t.Fatalf("OnConversationsChange count after message = %d, want 1", convChanges)
		}

		h.Handle(mkConv(convID, tsMS, true))
		convo, err = store.GetConversation(convID)
		if err != nil {
			t.Fatal(err)
		}
		if convo.UnreadCount != 1 || convo.LastMessageTS != tsMS {
			t.Fatalf("after conversation snapshot: UnreadCount=%d LastMessageTS=%d, want 1/%d", convo.UnreadCount, convo.LastMessageTS, tsMS)
		}
	})

	t.Run("message before new conversation creation preserves snapshot unread=1", func(t *testing.T) {
		store, err := db.New(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()

		const convID = "new-conv-1"
		const tsMS int64 = 1798756047500
		h := &EventHandler{Store: store, Logger: zerolog.Nop()}

		h.Handle(mkIncoming(convID, "18843", "Hello!", tsMS, false, gmproto.MessageStatusType_INCOMING_COMPLETE))
		h.Handle(mkConv(convID, tsMS, true))

		convo, err := store.GetConversation(convID)
		if err != nil {
			t.Fatal(err)
		}
		if convo.UnreadCount != 1 || convo.LastMessageTS != tsMS {
			t.Fatalf("new conversation: UnreadCount=%d LastMessageTS=%d, want 1/%d", convo.UnreadCount, convo.LastMessageTS, tsMS)
		}
	})

	t.Run("message followed by phone-read snapshot clears unread=0", func(t *testing.T) {
		store, err := db.New(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()

		const convID = "423"
		const tsMS int64 = 1798756047318
		if err := store.UpsertConversation(&db.Conversation{
			ConversationID: convID,
			Name:           "Lisa Marino",
			LastMessageTS:  tsMS - 5000,
			UnreadCount:    0,
		}); err != nil {
			t.Fatal(err)
		}

		h := &EventHandler{Store: store, Logger: zerolog.Nop()}
		h.Handle(mkIncoming(convID, "18842", "On my way", tsMS, false, gmproto.MessageStatusType_INCOMING_COMPLETE))
		h.Handle(mkConv(convID, tsMS, false))

		convo, err := store.GetConversation(convID)
		if err != nil {
			t.Fatal(err)
		}
		if convo.UnreadCount != 0 {
			t.Fatalf("after phone-read snapshot: UnreadCount=%d, want 0", convo.UnreadCount)
		}
	})

	t.Run("phone-read snapshot before same-ts live message stays read", func(t *testing.T) {
		store, err := db.New(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()

		const convID = "423"
		const tsMS int64 = 1798756047318
		if err := store.UpsertConversation(&db.Conversation{
			ConversationID: convID,
			Name:           "Lisa Marino",
			LastMessageTS:  tsMS - 5000,
			UnreadCount:    1,
		}); err != nil {
			t.Fatal(err)
		}

		h := &EventHandler{Store: store, Logger: zerolog.Nop()}
		h.Handle(mkConv(convID, tsMS, false))
		h.Handle(mkIncoming(convID, "18842", "On my way", tsMS, false, gmproto.MessageStatusType_INCOMING_COMPLETE))

		convo, err := store.GetConversation(convID)
		if err != nil {
			t.Fatal(err)
		}
		if convo.UnreadCount != 0 || convo.LastMessageTS != tsMS {
			t.Fatalf("after phone-read snapshot then same-ts message: UnreadCount=%d LastMessageTS=%d, want 0/%d", convo.UnreadCount, convo.LastMessageTS, tsMS)
		}
	})

	t.Run("local mark read blocks stale snapshot, old replay, and duplicate replay", func(t *testing.T) {
		store, err := db.New(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()

		const convID = "423"
		const tsMS int64 = 1798756047318
		if err := store.UpsertConversation(&db.Conversation{
			ConversationID: convID,
			Name:           "Lisa Marino",
			LastMessageTS:  tsMS - 5000,
			UnreadCount:    0,
		}); err != nil {
			t.Fatal(err)
		}

		h := &EventHandler{Store: store, Logger: zerolog.Nop()}
		h.Handle(mkIncoming(convID, "18842", "On my way", tsMS, false, gmproto.MessageStatusType_INCOMING_COMPLETE))
		if err := store.MarkConversationRead(convID); err != nil {
			t.Fatal(err)
		}

		// Stale unread conversation snapshot at same timestamp must stay read.
		h.Handle(mkConv(convID, tsMS, true))
		// Replayed message with IsOld=true (same or new ID) must stay read.
		h.Handle(mkIncoming(convID, "18842", "On my way", tsMS, true, gmproto.MessageStatusType_INCOMING_COMPLETE))
		h.Handle(mkIncoming(convID, "18842-old-newid", "Recovered gap msg", tsMS+1000, true, gmproto.MessageStatusType_INCOMING_COMPLETE))
		// Duplicate live replay of already-stored message at same timestamp must stay read.
		h.Handle(mkIncoming(convID, "18842", "On my way", tsMS, false, gmproto.MessageStatusType_INCOMING_COMPLETE))
		// Replay of already-stored read message in the same chat with same ID and later timestamp
		// must advance last_message_ts while keeping UnreadCount at 0.
		h.Handle(mkIncoming(convID, "18842", "On my way", tsMS+2000, false, gmproto.MessageStatusType_INCOMING_COMPLETE))

		convo, err := store.GetConversation(convID)
		if err != nil {
			t.Fatal(err)
		}
		if convo.UnreadCount != 0 || convo.LastMessageTS != tsMS+2000 {
			t.Fatalf("after stale snapshot and replays: UnreadCount=%d LastMessageTS=%d, want 0/%d", convo.UnreadCount, convo.LastMessageTS, tsMS+2000)
		}
	})

	t.Run("outgoing messages, protocol notices, empty stubs, and tapbacks do not mark unread", func(t *testing.T) {
		store, err := db.New(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()

		const convID = "423"
		if err := store.UpsertConversation(&db.Conversation{
			ConversationID: convID,
			Name:           "Lisa Marino",
			LastMessageTS:  1000,
			UnreadCount:    0,
		}); err != nil {
			t.Fatal(err)
		}
		if err := store.UpsertMessage(&db.Message{
			MessageID:      "orig-1",
			ConversationID: convID,
			Body:           "see you at 5",
			IsFromMe:       true,
			TimestampMS:    1000,
			SourcePlatform: "sms",
		}); err != nil {
			t.Fatal(err)
		}

		h := &EventHandler{Store: store, Logger: zerolog.Nop()}

		// Outgoing live message
		h.Handle(&libgm.WrappedMessage{
			Message: &gmproto.Message{
				MessageID:      "out-1",
				ConversationID: convID,
				Timestamp:      2000 * 1000,
				SenderParticipant: &gmproto.Participant{
					IsMe:     true,
					FullName: "Me",
					ID:       &gmproto.SmallInfo{Number: "+15550001111"},
				},
				MessageStatus: &gmproto.MessageStatus{Status: gmproto.MessageStatusType_OUTGOING_COMPLETE},
				MessageInfo: []*gmproto.MessageInfo{{
					Data: &gmproto.MessageInfo_MessageContent{MessageContent: &gmproto.MessageContent{Content: "sent from phone"}},
				}},
			},
		})
		// Protocol notice tombstones (both TOMBSTONE_* and MESSAGE_STATUS_TOMBSTONE_*)
		h.Handle(mkIncoming(convID, "tomb-1", "Switched to RCS", 3000, false, gmproto.MessageStatusType_TOMBSTONE_PROTOCOL_SWITCH_TO_RCS))
		h.Handle(mkIncoming(convID, "tomb-2", "Switched to Text", 4000, false, gmproto.MessageStatusType_MESSAGE_STATUS_TOMBSTONE_PROTOCOL_SWITCH_E2EE_TO_TEXT))
		// Empty stub
		h.Handle(mkIncoming(convID, "stub-1", "", 5000, false, gmproto.MessageStatusType_INCOMING_COMPLETE))
		// Tapback-only message
		h.Handle(mkIncoming(convID, "tap-1", `Loved "see you at 5"`, 6000, false, gmproto.MessageStatusType_INCOMING_COMPLETE))

		convo, err := store.GetConversation(convID)
		if err != nil {
			t.Fatal(err)
		}
		if convo.UnreadCount != 0 {
			t.Fatalf("after non-unread events: UnreadCount=%d, want 0", convo.UnreadCount)
		}
	})
}
