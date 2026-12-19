package app

import (
	"errors"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"go.mau.fi/mautrix-gmessages/pkg/libgm"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"

	"github.com/maxghenis/openmessage/internal/client"
	"github.com/maxghenis/openmessage/internal/db"
)

type editCheckPhone struct {
	GMClient
	t      *testing.T
	calls  int
	answer func() (*gmproto.ListMessagesResponse, error)
}

func (p *editCheckPhone) FetchMessages(convID string, count int64, cursor *gmproto.Cursor) (*gmproto.ListMessagesResponse, error) {
	p.calls++
	if p.calls != 1 || convID != "c" || count != 30 || cursor != nil {
		p.t.Fatalf("FetchMessages call %d = (%q, %d, %v), want one call with (c, 30, nil)", p.calls, convID, count, cursor)
	}
	return p.answer()
}

func TestGoogleEditCheck(t *testing.T) {
	b := makeMsg("b", "c", "meet at seven", 1001)
	older := makeMsg("older", "c", "where?", 900)
	tie := makeMsg("tie", "c", "same millisecond", 1000)
	foreign := makeMsg("foreign", "other", "elsewhere", 950)
	// The phone may correct a timestamp. Presence is determined by ID alone.
	present := makeMsg("a", "c", "meet at six", 1100)
	second := makeMsg("x", "c", "also close", 998)
	for _, tc := range []struct {
		name       string
		page       []*gmproto.Message
		two        bool
		reconnect  bool
		changeBody bool
		wantLabel  bool
	}{
		{name: "edit", page: []*gmproto.Message{b, older}, wantLabel: true},
		{name: "out of order oldest positive", page: []*gmproto.Message{makeMsg("mid1", "c", "m1", 950), b, older, makeMsg("mid2", "c", "m2", 980)}, wantLabel: true},
		{name: "corrected trigger only older", page: []*gmproto.Message{makeMsg("b", "c", "meet at seven", 999)}},
		{name: "corrected trigger outside window", page: []*gmproto.Message{makeMsg("b", "c", "meet at seven", 1015), older}},
		{name: "mixed conversations", page: []*gmproto.Message{b, older, foreign}},
		{name: "no new ID", page: []*gmproto.Message{tie, older}},
		{name: "oldest ties original", page: []*gmproto.Message{b, tie}},
		{name: "no timestamp", page: []*gmproto.Message{b, makeMsg("undated", "c", "hi", 0)}},
		{name: "all undated", page: []*gmproto.Message{makeMsg("b", "c", "meet at seven", 0)}},
		{name: "original present", page: []*gmproto.Message{present, b, older}},
		{name: "both missing", page: []*gmproto.Message{b, older}, two: true},
		{name: "only one missing", page: []*gmproto.Message{b, second, older}, two: true, wantLabel: true},
		{name: "two missing but only one covered", page: []*gmproto.Message{b, makeMsg("mid", "c", "mid", 999)}, two: true},
		{name: "reconnected", page: []*gmproto.Message{b, older}, reconnect: true},
		{name: "changed while fetching", page: []*gmproto.Message{b, older}, changeBody: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newTestApp(t, &mockGMClient{})
			original := db.Message{MessageID: "a", ConversationID: "c", IsFromMe: true, Status: "OUTGOING_COMPLETE", Body: "meet at six", TimestampMS: 1000}
			if err := a.Store.UpsertMessage(&original); err != nil {
				t.Fatal(err)
			}
			wantCount := 2
			if tc.two {
				x := original
				x.MessageID, x.TimestampMS, x.Body = "x", 998, "also close"
				if err := a.Store.UpsertMessage(&x); err != nil {
					t.Fatal(err)
				}
				wantCount++
			}
			replacement := original
			replacement.MessageID, replacement.TimestampMS, replacement.Body = "b", 1001, "meet at seven"
			res, err := a.Store.StoreGoogleMessageAndReconcile(&replacement, "", true)
			if err != nil || len(res.EditCandidates) != wantCount-1 {
				t.Fatalf("candidates = %+v, %v", res, err)
			}
			var changes []string
			a.OnMessagesChange = func(id string) { changes = append(changes, id) }
			phone := &editCheckPhone{t: t, answer: func() (*gmproto.ListMessagesResponse, error) {
				if tc.reconnect {
					a.gmClient = &mockGMClient{}
				}
				if tc.changeBody {
					original.Body = "reused ID"
					if err := a.Store.UpsertMessage(&original); err != nil {
						t.Fatal(err)
					}
				}
				return &gmproto.ListMessagesResponse{Messages: tc.page, Cursor: &gmproto.Cursor{LastItemID: "next"}}, nil
			}}
			a.gmClient = phone
			a.beginGoogleCatchUp("test").checkGoogleEdit("c", "b", res.EditCandidates)
			if phone.calls != 1 {
				t.Fatalf("fetches = %d, want 1", phone.calls)
			}
			var wantChanges []string
			if tc.wantLabel {
				original.ReplacedBy = "b"
				wantChanges = []string{"c"}
			}
			if !slices.Equal(changes, wantChanges) {
				t.Errorf("announced %q, want %q", changes, wantChanges)
			}
			rows, err := a.Store.GetMessagesByConversation("c", 30)
			if err != nil || len(rows) != wantCount || *rows[0] != replacement || *rows[1] != original {
				t.Fatalf("stored thread = %+v, %v, want unchanged messages with original %+v", rows, err, original)
			}
			if tc.two && (rows[2].MessageID != "x" || rows[2].ReplacedBy != "") {
				t.Errorf("second candidate changed: %+v", rows[2])
			}
		})
	}
}

func TestGoogleEditCheckAuthExpiry(t *testing.T) {
	for _, tc := range []struct {
		name      string
		reconnect bool
	}{
		{"current 401", false},
		{"401 after reconnect", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newTestApp(t, &mockGMClient{})
			a.Connected.Store(true)
			notifier := &recordingGoogleLifecycleNotifier{}
			a.SetGoogleLifecycleNotifier(notifier)
			phone := &editCheckPhone{t: t, answer: func() (*gmproto.ListMessagesResponse, error) {
				if tc.reconnect {
					a.gmClient = &mockGMClient{}
				}
				return nil, errors.New("HTTP 401")
			}}
			a.gmClient = phone
			a.beginGoogleCatchUp("test").checkGoogleEdit("c", "b", []*db.Message{{MessageID: "a"}})
			if phone.calls != 1 || !a.Connected.Load() || len(notifier.reported) != 0 {
				t.Fatalf("fetches=%d connected=%t reports=%v, want fetches=1 connected=true reports=[]", phone.calls, a.Connected.Load(), notifier.reported)
			}
		})
	}
}

func TestGoogleHandlersCheckPhoneEdits(t *testing.T) {
	for _, mode := range []string{"serve", "command"} {
		t.Run(mode, func(t *testing.T) {
			b := makeMsg("b", "c", "meet at seven", 1001)
			b.MessageStatus = &gmproto.MessageStatus{Status: gmproto.MessageStatusType_OUTGOING_COMPLETE}
			a := newTestApp(t, &mockGMClient{messages: map[string][][]*gmproto.Message{
				"c": {{b, makeMsg("older", "c", "where?", 900)}},
			}})
			original := &db.Message{MessageID: "a", ConversationID: "c", Body: "meet at six", TimestampMS: 1000, IsFromMe: true, Status: "OUTGOING_COMPLETE"}
			if err := a.Store.UpsertMessage(original); err != nil {
				t.Fatal(err)
			}
			changes := make(chan string, 2)
			a.OnMessagesChange = func(id string) { changes <- id }
			var h *client.EventHandler
			if mode == "serve" {
				h = a.BeginGoogleGeneration(&client.Client{}).Handler
			} else {
				a.SessionPath = filepath.Join(t.TempDir(), "session.json")
				if err := client.SaveSession(a.SessionPath, &client.SessionData{AuthDataJSON: []byte(`{}`)}); err != nil {
					t.Fatalf("SaveSession(): %v", err)
				}
				_ = a.LoadAndConnect()
				h = a.EventHandler
			}
			a.Connected.Store(true)
			if h == nil || h.OnGoogleEditCandidates == nil {
				t.Fatal("missing Google edit callback")
			}
			h.Handle(&libgm.WrappedMessage{Message: b})
			for range 2 {
				select {
				case id := <-changes:
					if id != "c" {
						t.Fatalf("announced %q, want c", id)
					}
				case <-time.After(2 * time.Second):
					t.Fatal("expected a notification for the delivery and one for the label")
				}
			}
			if got, err := a.Store.GetMessageByID("a"); err != nil || got == nil || got.ReplacedBy != "b" {
				t.Fatalf("original = %+v, %v", got, err)
			}
		})
	}
}

type blockingEditPhone struct {
	GMClient
	mu      sync.Mutex
	calls   int
	entered chan struct{}
	release chan struct{}
}

func (p *blockingEditPhone) FetchMessages(convID string, count int64, cursor *gmproto.Cursor) (*gmproto.ListMessagesResponse, error) {
	p.mu.Lock()
	p.calls++
	p.mu.Unlock()
	if p.entered != nil {
		p.entered <- struct{}{}
	}
	if p.release != nil {
		<-p.release
	}
	return &gmproto.ListMessagesResponse{}, nil
}

func (p *blockingEditPhone) callCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

func TestGoogleEditCheckConcurrencyAndConnectionGuard(t *testing.T) {
	t.Run("no check starts while disconnected", func(t *testing.T) {
		phone := &blockingEditPhone{}
		a := newTestApp(t, &mockGMClient{})
		a.gmClient = phone
		a.Connected.Store(false)

		a.startGoogleEditCheck("c", "b", []*db.Message{{MessageID: "a", ConversationID: "c", TimestampMS: 1000}})
		time.Sleep(50 * time.Millisecond)

		if got := phone.callCount(); got != 0 {
			t.Fatalf("fetches while disconnected = %d, want 0", got)
		}
	})

	t.Run("skips second check for same conversation while one runs", func(t *testing.T) {
		phone := &blockingEditPhone{
			entered: make(chan struct{}, 2),
			release: make(chan struct{}),
		}
		a := newTestApp(t, &mockGMClient{})
		a.gmClient = phone
		a.Connected.Store(true)

		cand := []*db.Message{{MessageID: "a", ConversationID: "c", TimestampMS: 1000}}
		a.startGoogleEditCheck("c", "b1", cand)
		select {
		case <-phone.entered:
		case <-time.After(2 * time.Second):
			t.Fatal("first edit check did not start")
		}

		// Second check for same conversation must be skipped while first runs.
		a.startGoogleEditCheck("c", "b2", cand)
		time.Sleep(50 * time.Millisecond)
		if got := phone.callCount(); got != 1 {
			t.Fatalf("concurrent fetches for same conversation = %d, want 1", got)
		}
		close(phone.release)
	})
}
