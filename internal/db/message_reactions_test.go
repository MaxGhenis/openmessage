package db

import (
	"errors"
	"testing"
)

func TestUpdateMessageReactions(t *testing.T) {
	store := newTestStore(t)
	if err := store.UpsertMessage(&Message{MessageID: "m1", ConversationID: "c1", Body: "hello", Reactions: "before"}); err != nil {
		t.Fatalf("UpsertMessage(): %v", err)
	}
	stored := func() string {
		t.Helper()
		msg, err := store.GetMessageByID("m1")
		if err != nil || msg == nil {
			t.Fatalf("GetMessageByID() = %v, %v", msg, err)
		}
		return msg.Reactions
	}
	errChange := errors.New("bad reactions")
	tests := []struct {
		name        string
		id          string
		next        string
		changed     bool
		err         error
		wantRead    string
		wantChanged bool
		wantStored  string
	}{
		{name: "an error leaves them", id: "m1", next: "after", changed: true, err: errChange, wantRead: "before", wantStored: "before"},
		{name: "no change leaves them", id: "m1", next: "after", wantRead: "before", wantStored: "before"},
		{name: "a change replaces them", id: "m1", next: "after", changed: true, wantRead: "before", wantChanged: true, wantStored: "after"},
		{name: "the last one can go", id: "m1", changed: true, wantRead: "after", wantChanged: true},
		{name: "an unknown message", id: "m2", next: "after", changed: true, wantRead: "not called"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			read := "not called"
			changed, err := store.UpdateMessageReactions(tt.id, func(stored string) (string, bool, error) {
				read = stored
				return tt.next, tt.changed, tt.err
			})
			if !errors.Is(err, tt.err) || changed != tt.wantChanged || read != tt.wantRead {
				t.Fatalf("read %q, changed = %v, err = %v; want %q, %v, %v", read, changed, err, tt.wantRead, tt.wantChanged, tt.err)
			}
			if got := stored(); got != tt.wantStored {
				t.Fatalf("stored = %q, want %q", got, tt.wantStored)
			}
		})
	}
}
