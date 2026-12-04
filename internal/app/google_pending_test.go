package app

import (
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
