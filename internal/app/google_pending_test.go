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
	echo.MessageStatus = &gmproto.MessageStatus{Status: gmproto.MessageStatusType_OUTGOING_COMPLETE}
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

// A second page that would fail must not be requested when page one already
// overlaps local history. The tagged echo can be safely placed in both stores.
func TestGooglePendingRecoveryStopsAtFirstPageBoundary(t *testing.T) {
	s, err := db.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Now().UnixMilli()
	const thread = "thread"
	if err := s.UpsertMessage(&db.Message{MessageID: "100", ConversationID: thread, Body: "boundary", TimestampMS: now - 5000}); err != nil {
		t.Fatal(err)
	}
	stageDueGoogleText(t, s, thread)
	echo := makeMsg("101", thread, "queued", now)
	echo.TmpID = "tmp_thread"
	echo.SenderParticipant = &gmproto.Participant{IsMe: true}
	client := &pendingSecondPageErrorClient{pendingSnapshotClient: pendingSnapshotClient{&mockGMClient{
		messages: map[string][][]*gmproto.Message{thread: {{echo, makeMsg("100", thread, "boundary", now-5000)}, {makeMsg("99", thread, "older", now-6000)}}},
	}}}
	history := &hcdIngress{}
	a := &App{Store: s, Logger: zerolog.Nop(), gmClient: client, gmHistory: history}
	a.Connected.Store(true)
	a.RecoverGooglePendingTexts()
	if client.extraCalls != 0 {
		t.Fatalf("requested pages below the known local boundary: %v", client.extraCalls)
	}
	if rows, err := s.GooglePendingTexts(thread); err != nil || len(rows) != 0 {
		t.Fatalf("echo on first page left behind: %+v, %v", rows, err)
	}
	if _, offers := history.snapshot(); len(offers) != 2 || offers[1].MessageID != "101" {
		t.Fatalf("expected echo offered with its first page: %+v", offers)
	}
}

type pendingSecondPageErrorClient struct {
	pendingSnapshotClient
	extraCalls int
}

func (c *pendingSecondPageErrorClient) FetchMessages(thread string, count int64, cursor *gmproto.Cursor) (*gmproto.ListMessagesResponse, error) {
	if cursor != nil {
		c.extraCalls++
		return nil, errors.New("fixture: page two unavailable")
	}
	return c.pendingSnapshotClient.FetchMessages(thread, count, cursor)
}

func TestGooglePendingRecoveryDoesNotWriteAboveFailedV2Offer(t *testing.T) {
	s, err := db.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Now().UnixMilli()
	const thread = "thread"
	if err := s.UpsertMessage(&db.Message{MessageID: "100", ConversationID: thread, Body: "boundary", TimestampMS: now - 5000}); err != nil {
		t.Fatal(err)
	}
	stageDueGoogleText(t, s, thread)
	echo := makeMsg("103", thread, "queued", now+2)
	echo.TmpID = "tmp_thread"
	echo.SenderParticipant = &gmproto.Participant{IsMe: true}
	client := &pendingSnapshotClient{&mockGMClient{
		messages: map[string][][]*gmproto.Message{thread: {{
			echo, makeMsg("102", thread, "missing", now+1),
			makeMsg("101", thread, "below gap", now), makeMsg("100", thread, "boundary", now-5000),
		}}},
	}}
	history := &hcdIngress{script: func(call int) error {
		if call == 3 {
			return errors.New("fixture: v2 write failed")
		}
		return nil
	}}
	a := &App{Store: s, Logger: zerolog.Nop(), gmClient: client, gmHistory: history}
	a.Connected.Store(true)
	a.RecoverGooglePendingTexts()
	if _, offers := history.snapshot(); len(offers) != 3 || offers[2].MessageID != "102" {
		t.Fatalf("offered rows above the interrupted write: %+v", offers)
	}
	if rows, err := s.GoogleHistoryBoundary(thread); err != nil || len(rows) != 1 || rows[0].MessageID != "101" {
		t.Fatalf("advanced legacy history past the gap: %+v, %v", rows, err)
	}
	if rows, err := s.GooglePendingTexts(thread); err != nil || len(rows) != 1 {
		t.Fatalf("lost the unrecovered receipt: %+v, %v", rows, err)
	}
	if err := s.DeferGooglePendingPull(thread, time.Now().Add(2*time.Minute), time.Now().Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	a.RecoverGooglePendingTexts()
	for _, id := range []string{"102", "103"} {
		if row, err := s.GetMessageByID(id); err != nil || row == nil {
			t.Fatalf("did not recover %s after writes resumed: %+v, %v", id, row, err)
		}
	}
	if rows, err := s.GooglePendingTexts(thread); err != nil || len(rows) != 0 {
		t.Fatalf("retry left an already recovered receipt: %+v, %v", rows, err)
	}
}

// A newer live row can sit at the local boundary on page one while the echo is
// still on page two. Recovery must keep paging until it reaches the receipt.
func TestGooglePendingRecoveryFindsEchoOnSecondPageBehindLocalBoundary(t *testing.T) {
	s, err := db.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Now().UnixMilli()
	const thread = "thread"
	if err := s.UpsertMessage(&db.Message{MessageID: "200", ConversationID: thread, Body: "live", TimestampMS: now + 5000}); err != nil {
		t.Fatal(err)
	}
	stageDueGoogleText(t, s, thread)
	echo := makeMsg("150", thread, "queued", now-1000)
	echo.TmpID = "tmp_thread"
	echo.SenderParticipant = &gmproto.Participant{IsMe: true}
	client := &pendingSnapshotClient{&mockGMClient{
		messages: map[string][][]*gmproto.Message{thread: {
			{makeMsg("200", thread, "live", now+5000)},
			{echo},
		}},
	}}
	a := &App{Store: s, Logger: zerolog.Nop(), gmClient: client, gmHistory: &hcdIngress{}}
	a.Connected.Store(true)
	a.RecoverGooglePendingTexts()
	if rows, err := s.GooglePendingTexts(thread); err != nil || len(rows) != 0 {
		t.Fatalf("echo on page two left stranded: %+v, %v", rows, err)
	}
	if row, err := s.GetMessageByID("150"); err != nil || row == nil {
		t.Fatalf("page-two echo not stored: %+v, %v", row, err)
	}
}

// A write failure after the only receipt settles must still leave the thread
// due, and a clean retry must drop the retry row.
func TestGooglePendingRecoveryRetriesThreadAfterWriteFailure(t *testing.T) {
	s, err := db.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Now().UnixMilli()
	const thread = "thread"
	if err := s.UpsertMessage(&db.Message{MessageID: "100", ConversationID: thread, Body: "boundary", TimestampMS: now - 5000}); err != nil {
		t.Fatal(err)
	}
	stageDueGoogleText(t, s, thread)
	echo := makeMsg("101", thread, "queued", now)
	echo.TmpID = "tmp_thread"
	echo.SenderParticipant = &gmproto.Participant{IsMe: true}
	client := &pendingSnapshotClient{&mockGMClient{
		messages: map[string][][]*gmproto.Message{thread: {{
			makeMsg("102", thread, "newer", now+1), echo, makeMsg("100", thread, "boundary", now-5000),
		}}},
	}}
	history := &hcdIngress{script: func(call int) error {
		if call == 3 {
			return errors.New("fixture: v2 write failed")
		}
		return nil
	}}
	a := &App{Store: s, Logger: zerolog.Nop(), gmClient: client, gmHistory: history}
	a.Connected.Store(true)
	a.RecoverGooglePendingTexts()
	if rows, _ := s.GooglePendingTexts(thread); len(rows) != 0 {
		t.Fatalf("receipt should have settled before the failure: %+v", rows)
	}
	if due, err := s.DueGooglePendingThreads(time.Now().Add(2*time.Minute), 10); err != nil || len(due) != 1 || due[0] != thread {
		t.Fatalf("thread stranded after write failure: %v, %v", due, err)
	}
	if err := s.ScheduleGooglePendingRetry(thread, time.Now(), time.Now().Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	a.RecoverGooglePendingTexts()
	if row, err := s.GetMessageByID("102"); err != nil || row == nil {
		t.Fatalf("newer row not recovered on retry: %+v, %v", row, err)
	}
	if due, _ := s.DueGooglePendingThreads(time.Now().Add(24*time.Hour), 10); len(due) != 0 {
		t.Fatalf("retry row not cleared after clean recovery: %v", due)
	}
}

func TestGooglePendingRecoveryPagesPastTwoMinuteSlowPhoneClock(t *testing.T) {
	s, err := db.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Now().UnixMilli()
	const thread = "thread-slow-clock"
	// Local boundary is 5s before staging (<= oldestReceiptTS, but within the 2m skew window).
	if err := s.UpsertMessage(&db.Message{MessageID: "200", ConversationID: thread, Body: "recent", TimestampMS: now - 5000}); err != nil {
		t.Fatal(err)
	}
	stageDueGoogleText(t, s, thread)
	echo := makeMsg("150", thread, "queued", now-90_000)
	echo.MessageStatus = &gmproto.MessageStatus{Status: gmproto.MessageStatusType_OUTGOING_COMPLETE}
	echo.SenderParticipant = &gmproto.Participant{IsMe: true}
	mock := &mockGMClient{
		messages: map[string][][]*gmproto.Message{thread: {
			{makeMsg("200", thread, "recent", now-5000)},
			{echo},
		}},
		fetchCalls: make(map[string]int),
	}
	a := &App{Store: s, Logger: zerolog.Nop(), gmClient: &pendingSnapshotClient{mock}, gmHistory: &hcdIngress{}}
	a.Connected.Store(true)
	a.RecoverGooglePendingTexts()
	if mock.fetchCalls[thread] != 2 {
		t.Fatalf("expected recovery to fetch page 2 past 2m skew window, fetchCalls=%v", mock.fetchCalls)
	}
	if rows, err := s.GooglePendingTexts(thread); err != nil || len(rows) != 0 {
		t.Fatalf("slow-clock echo on page 2 left receipt open: %+v, err=%v", rows, err)
	}
	if row, err := s.GetMessageByID("150"); err != nil || row == nil {
		t.Fatalf("slow-clock echo not stored: %+v, err=%v", row, err)
	}
}

func TestGooglePendingRecoveryStopsWhenPageOneHasAllTaggedEchoes(t *testing.T) {
	s, err := db.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Now().UnixMilli()
	const thread = "thread-tagged-p1"
	if err := s.UpsertMessage(&db.Message{MessageID: "200", ConversationID: thread, Body: "live", TimestampMS: now + 5000}); err != nil {
		t.Fatal(err)
	}
	stageDueGoogleText(t, s, thread)
	// Every message on page 1 postdates staging, but page 1 holds the tagged echo for the only open receipt.
	echo := makeMsg("201", thread, "queued", now+10_000)
	echo.TmpID = "tmp_" + thread
	echo.MessageStatus = &gmproto.MessageStatus{Status: gmproto.MessageStatusType_OUTGOING_COMPLETE}
	echo.SenderParticipant = &gmproto.Participant{IsMe: true}
	client := &pendingSecondPageErrorClient{pendingSnapshotClient: pendingSnapshotClient{&mockGMClient{
		messages: map[string][][]*gmproto.Message{thread: {
			{echo, makeMsg("200", thread, "live", now+5000)},
			{makeMsg("199", thread, "older", now-5000)},
		}},
	}}}
	a := &App{Store: s, Logger: zerolog.Nop(), gmClient: client, gmHistory: &hcdIngress{}}
	a.Connected.Store(true)
	a.RecoverGooglePendingTexts()
	if client.extraCalls != 0 {
		t.Fatalf("fetched page 2 even though page 1 held every open receipt's tagged echo: extraCalls=%d", client.extraCalls)
	}
	if rows, err := s.GooglePendingTexts(thread); err != nil || len(rows) != 0 {
		t.Fatalf("page-one tagged echo did not settle receipt: %+v, err=%v", rows, err)
	}
}

func TestGooglePendingRecoveryProcessesPageOneEchoWhenPageTwoFails(t *testing.T) {
	s, err := db.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Now().UnixMilli()
	const thread = "thread-p2-fail"
	if err := s.UpsertMessage(&db.Message{MessageID: "100", ConversationID: thread, Body: "old", TimestampMS: now - 5000}); err != nil {
		t.Fatal(err)
	}
	stageDueGoogleText(t, s, thread)
	echo := makeMsg("201", thread, "queued", now+10_000)
	echo.TmpID = "tmp_" + thread
	echo.MessageStatus = &gmproto.MessageStatus{Status: gmproto.MessageStatusType_OUTGOING_COMPLETE}
	echo.SenderParticipant = &gmproto.Participant{IsMe: true}
	client := &pendingSecondPageErrorClient{pendingSnapshotClient: pendingSnapshotClient{&mockGMClient{
		messages: map[string][][]*gmproto.Message{thread: {
			{echo},
			{makeMsg("100", thread, "old", now-5000)},
		}},
	}}}
	v2 := hcdNewV2(t)
	defer v2.stop()
	a := &App{Store: s, Logger: zerolog.Nop(), gmClient: client, gmHistory: &hcdIngress{sink: v2.sink}}
	a.Connected.Store(true)
	a.RecoverGooglePendingTexts()
	v2.drain(t)
	if client.extraCalls != 1 {
		t.Fatalf("expected page 2 fetch attempt that failed, extraCalls=%d", client.extraCalls)
	}
	if rows, err := s.GooglePendingTexts(thread); err != nil || len(rows) != 0 {
		t.Fatalf("page-one echo discarded after page-two failure: %+v, err=%v", rows, err)
	}
	if rows := hcdV2Messages(t, v2.inspect); len(rows) != 1 || rows["201"].Body != "queued" {
		t.Fatalf("page-one echo not written to v2 using pre-page-two snapshot: %+v", rows)
	}
	if row, err := s.GetMessageByID("201"); err != nil || row == nil || row.Body != "queued" {
		t.Fatalf("page-one echo missing from legacy store: %+v, err=%v", row, err)
	}
}

type disabledHistoryIngress struct {
	hcdIngress
}

func (*disabledHistoryIngress) HistoryIngressEnabled() bool { return false }

type failingSnapshotClient struct {
	*mockGMClient
	lookupCalls int
}

func (c *failingSnapshotClient) getHistoryConversation(string) (*gmproto.Conversation, error) {
	c.lookupCalls++
	return nil, errors.New("fixture: lookup must not be called when v2 is off")
}

func TestGooglePendingRecoverySkipsConversationLookupWhenV2Disabled(t *testing.T) {
	s, err := db.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Now().UnixMilli()
	const thread = "thread-v2-off"
	stageDueGoogleText(t, s, thread)
	echo := makeMsg("301", thread, "queued", now+1000)
	echo.TmpID = "tmp_" + thread
	echo.MessageStatus = &gmproto.MessageStatus{Status: gmproto.MessageStatusType_OUTGOING_COMPLETE}
	echo.SenderParticipant = &gmproto.Participant{IsMe: true}
	client := &failingSnapshotClient{mockGMClient: &mockGMClient{
		messages: map[string][][]*gmproto.Message{thread: {{echo}}},
	}}
	a := &App{Store: s, Logger: zerolog.Nop(), gmClient: client, gmHistory: &disabledHistoryIngress{}}
	a.Connected.Store(true)
	a.RecoverGooglePendingTexts()
	if client.lookupCalls != 0 {
		t.Fatalf("called getHistoryConversation %d times when v2 is off", client.lookupCalls)
	}
	if rows, err := s.GooglePendingTexts(thread); err != nil || len(rows) != 0 {
		t.Fatalf("receipt left open when v2 is off: %+v, err=%v", rows, err)
	}
	if row, err := s.GetMessageByID("301"); err != nil || row == nil || row.Body != "queued" {
		t.Fatalf("echo not stored when v2 is off: %+v, err=%v", row, err)
	}
}

func TestGooglePendingRecoveryReportsReactionChangeAndIgnoresEmptyStub(t *testing.T) {
	s, err := db.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Now().UnixMilli()
	const thread = "thread-reaction-stub"
	if err := s.UpsertMessage(&db.Message{MessageID: "100", ConversationID: thread, Body: "hello", TimestampMS: now - 5000}); err != nil {
		t.Fatal(err)
	}
	if err := s.ScheduleGooglePendingRetry(thread, time.Now(), time.Now().Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	reacted := makeMsg("100", thread, "hello", now-5000)
	reacted.Reactions = []*gmproto.ReactionEntry{{
		Data:           &gmproto.ReactionData{Unicode: "👍"},
		ParticipantIDs: []string{"p1"},
	}}
	emptyStub := &gmproto.Message{
		MessageID:      "101",
		ConversationID: thread,
		Timestamp:      (now - 1000) * 1000,
	}
	var notified []string
	a := &App{
		Store:    s,
		Logger:   zerolog.Nop(),
		gmClient: &mockGMClient{messages: map[string][][]*gmproto.Message{thread: {{emptyStub, reacted}}}},
		OnMessagesChange: func(convID string) {
			notified = append(notified, convID)
		},
	}
	a.Connected.Store(true)
	a.RecoverGooglePendingTexts()
	if row, err := s.GetMessageByID("101"); err != nil || row != nil {
		t.Fatalf("empty stub should not be stored: %+v, err=%v", row, err)
	}
	if len(notified) != 1 || notified[0] != thread {
		t.Fatalf("expected reaction change to trigger OnMessagesChange, got %v", notified)
	}
}
