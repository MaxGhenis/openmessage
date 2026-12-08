package app

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"

	"github.com/maxghenis/openmessage/internal/db"
)

func TestRecoverGooglePendingTextAcrossDisconnectAndReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.sqlite")
	store, err := db.New(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.StageGoogleText("tmp_fixture", "thread", "queued", ""); err != nil {
		t.Fatal(err)
	}
	if err := store.AcknowledgeGoogleText("tmp_fixture", "", ""); err != nil {
		t.Fatal(err)
	}
	if err := store.DeferGooglePendingPull("thread", time.Now().Add(time.Minute), time.Now().Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = db.New(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	now := time.Now().UnixMilli()
	echo := makeMsg("123", "thread", "queued", now)
	echo.SenderParticipant = &gmproto.Participant{IsMe: true}
	first := makeMsg("124", "thread", "another message", now+1)
	mock := &mockGMClient{
		messages: map[string][][]*gmproto.Message{
			"thread": {{first}, {echo}},
			"other":  {{makeMsg("555", "other", "not requested", now)}},
		},
		fetchCalls: make(map[string]int),
	}
	a := &App{Store: store, Logger: zerolog.Nop(), gmClient: mock}
	a.RecoverGooglePendingTexts() // Disconnected: no pull or retry.
	if len(mock.fetchCalls) != 0 {
		t.Fatalf("pulled while disconnected: %v", mock.fetchCalls)
	}
	if rows, err := store.GooglePendingTexts("thread"); err != nil || len(rows) != 1 || rows[0].Body != "queued" {
		t.Fatalf("acknowledged body lost during restart: %v, %v", rows, err)
	}
	a.Connected.Store(true)
	a.RecoverGooglePendingTexts()
	a.RecoverGooglePendingTexts() // Matched: no additional pull.
	if len(mock.fetchCalls) != 1 || mock.fetchCalls["thread"] != 2 {
		t.Fatalf("recovery did not pull exactly the two bounded pages: %v", mock.fetchCalls)
	}
	if rows, err := store.GooglePendingTexts("thread"); err != nil || len(rows) != 0 {
		t.Fatalf("echo did not reconcile pending item: %v, %v", rows, err)
	}
	if row, err := store.GetMessageByID("123"); err != nil || row == nil || row.Body != "queued" {
		t.Fatalf("canonical echo missing: %v, %v", row, err)
	}
}

func TestRecoverGooglePendingTextRetainsMatchWhenHistoryExceedsBudget(t *testing.T) {
	s, err := db.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Now().UnixMilli()
	if err := s.UpsertConversation(&db.Conversation{ConversationID: "thread", LastMessageTS: now - 10000}); err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertMessage(&db.Message{MessageID: "100", ConversationID: "thread", Body: "old boundary", TimestampMS: now - 10000}); err != nil {
		t.Fatal(err)
	}
	stageDueGoogleText(t, s, "thread")
	echo := makeMsg("103", "thread", "queued", now+1)
	echo.TmpID = "tmp_thread"
	echo.MessageStatus = &gmproto.MessageStatus{Status: gmproto.MessageStatusType_OUTGOING_COMPLETE}
	echo.SenderParticipant = &gmproto.Participant{IsMe: true}
	mock := &mockGMClient{messages: map[string][][]*gmproto.Message{
		"thread": {{echo}, {makeMsg("102", "thread", "outside gap", now)}, {makeMsg("100", "thread", "old boundary", now-10000)}},
	}, fetchCalls: make(map[string]int)}
	v2 := hcdNewV2(t)
	defer v2.stop()
	ingress := &hcdIngress{sink: v2.sink}
	a := &App{Store: s, Logger: zerolog.Nop(), gmClient: mock, gmHistory: ingress}
	a.Connected.Store(true)
	a.RecoverGooglePendingTexts()
	if rows, err := s.GooglePendingTexts("thread"); err != nil || len(rows) != 1 {
		t.Fatalf("settled without a conversation snapshot: %v %v", rows, err)
	}
	if row, err := s.GetMessageByID("103"); err != nil || row != nil {
		t.Fatalf("saved an echo that could not be placed: %v %v", row, err)
	}
	if err := s.DeferGooglePendingPull("thread", time.Now().Add(2*time.Minute), time.Now().Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	mock.fetchCalls = make(map[string]int)
	a.gmClient = &pendingSnapshotClient{mock}
	a.RecoverGooglePendingTexts()
	v2.drain(t)
	if rows := hcdV2Messages(t, v2.inspect); len(rows) != 1 || rows["103"].Body != "queued" {
		t.Fatalf("partial recovery did not write only the matched text to v2: %+v", rows)
	}
	if row, err := s.GetMessageByID("103"); err != nil || row == nil || row.Body != "queued" {
		t.Fatalf("canonical echo missing from legacy: %v, %v", row, err)
	}
	if mock.fetchCalls["thread"] != googlePendingPageLimit {
		t.Fatalf("unexpected fetch count: %v", mock.fetchCalls)
	}
	if rows, err := s.GooglePendingTexts("thread"); err != nil || len(rows) != 0 {
		t.Fatalf("could not settle proven match: %v %v", rows, err)
	}
	if rows, err := s.GoogleHistoryBoundary("thread"); err != nil || len(rows) != 1 || rows[0].MessageID != "100" {
		t.Fatalf("skipped history gap: %v %v", rows, err)
	}
	if row, err := s.GetConversation("thread"); err != nil || row == nil || row.LastMessageTS != now+1 {
		t.Fatalf("recency not advanced: %v %v", row, err)
	}
	if row, err := s.GetMessageByID("102"); err != nil || row != nil {
		t.Fatalf("stored unrelated row despite gap: %v %v", row, err)
	}
}

func TestGooglePendingPullBacksOffFailedThreadBeforeTryingAnother(t *testing.T) {
	s, err := db.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	stageDueGoogleText(t, s, "a")
	stageDueGoogleText(t, s, "b")
	msg := makeMsg("123", "b", "queued", time.Now().UnixMilli())
	msg.TmpID = "tmp_b"
	msg.SenderParticipant = &gmproto.Participant{IsMe: true}
	mock := &mockGMClient{messages: map[string][][]*gmproto.Message{"b": {{msg}}},
		fetchMsgErrors: map[string]error{"a": errors.New("fixture fetch failure")}, fetchCalls: make(map[string]int)}
	a := &App{Store: s, Logger: zerolog.Nop(), gmClient: mock}
	a.Connected.Store(true)
	a.RecoverGooglePendingTexts()
	if mock.fetchCalls["b"] != 0 {
		t.Fatal("issued another query on a failed client")
	}
	due, err := s.DueGooglePendingThreads(time.Now(), 10)
	if err != nil || len(due) != 1 || due[0] != "b" {
		t.Fatalf("failed thread was not backed off: %v %v", due, err)
	}
	a.RecoverGooglePendingTexts()
	if mock.fetchCalls["b"] != 1 {
		t.Fatalf("later thread starved: %v", mock.fetchCalls)
	}
}
func stageDueGoogleText(t *testing.T, s *db.Store, thread string) {
	t.Helper()
	tmp := "tmp_" + thread
	if err := s.StageGoogleText(tmp, thread, "queued", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.AcknowledgeGoogleText(tmp, "", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.DeferGooglePendingPull(thread, time.Now().Add(time.Minute), time.Now().Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
}

// This fixture starts with no v2 binding: only the recovered echo's snapshot
// can make the raw history frame placeable.
type pendingSnapshotClient struct{ *mockGMClient }

func (c *pendingSnapshotClient) getHistoryConversation(id string) (*gmproto.Conversation, error) {
	return makeConv(id, "Test thread"), nil
}
