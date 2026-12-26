package sqlite

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestReadCursorUpsertIsMonotone(t *testing.T) {
	store, _ := openOutboxTestRepository(t, func() time.Time {
		return time.UnixMilli(outboxTestTimeMS)
	})
	seedMessageConversation(t, store, "conversation-a", "account-a")
	seedOutboxTestDevice(t, store, "device-a", "account-a")
	for _, messageID := range []string{"message-first", "message-equal", "message-forward"} {
		seedOutboxTestMessage(t, store, messageID, "account-a", "conversation-a")
	}

	firstID := "message-first"
	first := ReadCursor{
		AccountID:         "account-a",
		DeviceID:          "device-a",
		ConversationID:    "conversation-a",
		LastReadMessageID: &firstID,
		LastReadAtMS:      100,
		UpdatedAtMS:       1_000,
	}
	if err := store.UpsertReadCursor(first); err != nil {
		t.Fatalf("UpsertReadCursor(first): %v", err)
	}
	assertReadCursor(t, store, first)

	backwardID := "message-equal"
	backward := first
	backward.LastReadMessageID = &backwardID
	backward.LastReadAtMS = 99
	backward.UpdatedAtMS = 2_000
	if err := store.UpsertReadCursor(backward); err != nil {
		t.Fatalf("UpsertReadCursor(backward): %v", err)
	}
	assertReadCursor(t, store, first)

	// At one time, the later message ID wins: "message-equal" sorts before
	// "message-first", which sorts before "message-forward".
	equal := backward
	equal.LastReadAtMS = 100
	equal.UpdatedAtMS = 3_000
	if err := store.UpsertReadCursor(equal); err != nil {
		t.Fatalf("UpsertReadCursor(equal): %v", err)
	}
	assertReadCursor(t, store, first)

	forwardID := "message-forward"
	forward := equal
	forward.LastReadMessageID = &forwardID
	forward.UpdatedAtMS = 4_000
	if err := store.UpsertReadCursor(forward); err != nil {
		t.Fatalf("UpsertReadCursor(forward): %v", err)
	}
	assertReadCursor(t, store, forward)

	later := equal
	later.LastReadAtMS = 101
	later.UpdatedAtMS = 5_000
	if err := store.UpsertReadCursor(later); err != nil {
		t.Fatalf("UpsertReadCursor(later): %v", err)
	}
	assertReadCursor(t, store, later)

	// A cursor with no message covers its whole millisecond.
	whole := later
	whole.LastReadMessageID = nil
	whole.UpdatedAtMS = 6_000
	if err := store.UpsertReadCursor(whole); err != nil {
		t.Fatalf("UpsertReadCursor(whole): %v", err)
	}
	assertReadCursor(t, store, whole)
	named := later
	named.LastReadMessageID = &forwardID
	named.UpdatedAtMS = 7_000
	if err := store.UpsertReadCursor(named); err != nil {
		t.Fatalf("UpsertReadCursor(named): %v", err)
	}
	assertReadCursor(t, store, whole)
}

func TestReadCursorAllowsNullMessageAtZero(t *testing.T) {
	store, _ := openOutboxTestRepository(t, func() time.Time {
		return time.UnixMilli(outboxTestTimeMS)
	})
	seedMessageConversation(t, store, "conversation-a", "account-a")
	seedOutboxTestDevice(t, store, "device-a", "account-a")
	sourceUpdatedAtMS := int64(500)
	cursor := ReadCursor{
		AccountID:         "account-a",
		DeviceID:          "device-a",
		ConversationID:    "conversation-a",
		LastReadAtMS:      0,
		SourceUpdatedAtMS: &sourceUpdatedAtMS,
		UpdatedAtMS:       1_000,
	}
	if err := store.UpsertReadCursor(cursor); err != nil {
		t.Fatalf("UpsertReadCursor(): %v", err)
	}
	got, err := store.GetReadCursor("device-a", "conversation-a")
	if err != nil {
		t.Fatalf("GetReadCursor(): %v", err)
	}
	if got.LastReadMessageID != nil || got.LastReadAtMS != 0 || got.SourceUpdatedAtMS != nil {
		t.Fatalf("GetReadCursor() = %+v, want null message/source and zero time", got)
	}
}

func TestReadCursorForeignKeysAndChecksMapConstraintErrors(t *testing.T) {
	tests := []struct {
		name   string
		cursor func(*testing.T, *Store) ReadCursor
	}{
		{
			name: "unknown device",
			cursor: func(_ *testing.T, _ *Store) ReadCursor {
				messageID := "message-a"
				return ReadCursor{
					AccountID: "account-a", DeviceID: "missing", ConversationID: "conversation-a",
					LastReadMessageID: &messageID, LastReadAtMS: 100, UpdatedAtMS: 1_000,
				}
			},
		},
		{
			name: "cross-account device",
			cursor: func(t *testing.T, store *Store) ReadCursor {
				seedMessageAccount(t, store, "account-b", "test-b")
				seedOutboxTestDevice(t, store, "device-b", "account-b")
				messageID := "message-a"
				return ReadCursor{
					AccountID: "account-a", DeviceID: "device-b", ConversationID: "conversation-a",
					LastReadMessageID: &messageID, LastReadAtMS: 100, UpdatedAtMS: 1_000,
				}
			},
		},
		{
			name: "cross-account conversation",
			cursor: func(t *testing.T, store *Store) ReadCursor {
				seedMessageAccount(t, store, "account-b", "test-b")
				seedMessageConversation(t, store, "conversation-b", "account-b")
				seedOutboxTestMessage(t, store, "message-b", "account-b", "conversation-b")
				messageID := "message-b"
				return ReadCursor{
					AccountID: "account-a", DeviceID: "device-a", ConversationID: "conversation-b",
					LastReadMessageID: &messageID, LastReadAtMS: 100, UpdatedAtMS: 1_000,
				}
			},
		},
		{
			name: "cross-conversation message",
			cursor: func(t *testing.T, store *Store) ReadCursor {
				seedMessageConversation(t, store, "conversation-b", "account-a")
				seedOutboxTestMessage(t, store, "message-b", "account-a", "conversation-b")
				messageID := "message-b"
				return ReadCursor{
					AccountID: "account-a", DeviceID: "device-a", ConversationID: "conversation-a",
					LastReadMessageID: &messageID, LastReadAtMS: 100, UpdatedAtMS: 1_000,
				}
			},
		},
		{
			name: "message requires positive read time",
			cursor: func(_ *testing.T, _ *Store) ReadCursor {
				messageID := "message-a"
				return ReadCursor{
					AccountID: "account-a", DeviceID: "device-a", ConversationID: "conversation-a",
					LastReadMessageID: &messageID, LastReadAtMS: 0, UpdatedAtMS: 1_000,
				}
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			store, _ := openOutboxTestRepository(t, func() time.Time {
				return time.UnixMilli(outboxTestTimeMS)
			})
			seedMessageConversation(t, store, "conversation-a", "account-a")
			seedOutboxTestDevice(t, store, "device-a", "account-a")
			seedOutboxTestMessage(t, store, "message-a", "account-a", "conversation-a")
			if err := store.UpsertReadCursor(test.cursor(t, store)); !errors.Is(err, ErrConstraintViolation) {
				t.Fatalf("UpsertReadCursor() error = %v, want ErrConstraintViolation", err)
			}
			assertRowCount(t, store.db, "read_cursors", 0)
		})
	}
}

func TestGetReadCursorMissingReturnsNotFound(t *testing.T) {
	store, _ := openOutboxTestRepository(t, func() time.Time {
		return time.UnixMilli(outboxTestTimeMS)
	})
	if _, err := store.GetReadCursor("missing-device", "missing-conversation"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetReadCursor(missing) error = %v, want ErrNotFound", err)
	}
}

// A receipt from the phone that names one of two messages at the newest time
// must not bring the other back as unread.
func TestMarkConversationReadCoversItsWholeMillisecond(t *testing.T) {
	store, _ := openOutboxTestRepository(t, time.Now)
	seedMessageConversation(t, store, "conversation-a", "account-a")
	seedOutboxTestDevice(t, store, "device-a", "account-a")
	mustRepositoryWrite(t, "UpsertReadCursor", store.UpsertReadCursor(ReadCursor{
		AccountID: "account-a", DeviceID: "device-a", ConversationID: "conversation-a", UpdatedAtMS: 1,
	}))
	for id, atMS := range map[string]int64{"message-1": 1000, "message-2": 2000, "message-3": 2000} {
		mustExec(t, store.db, `
			INSERT INTO messages (
				message_id, conversation_id, account_id, remote_message_id,
				direction, occurred_at_ms, created_at_ms, updated_at_ms
			) VALUES (?, 'conversation-a', 'account-a', ?, 'incoming', ?, 1, 1)
		`, id, id, atMS)
	}
	receipt := func(atMS int64) {
		t.Helper()
		id := "message-2"
		mustRepositoryWrite(t, "AdvanceReadCursor", store.AdvanceReadCursor(context.Background(), ReadCursor{
			AccountID: "account-a", DeviceID: "device-a", ConversationID: "conversation-a",
			LastReadMessageID: &id, LastReadAtMS: atMS, UpdatedAtMS: 2,
		}))
	}
	check := func(step string, unread int, atMS int64, named bool) {
		t.Helper()
		counts, err := store.UnreadCounts([]string{"conversation-a"})
		mustRepositoryRead(t, "UnreadCounts", err)
		cursor, err := store.GetReadCursor("device-a", "conversation-a")
		mustRepositoryRead(t, "GetReadCursor", err)
		if counts["conversation-a"] != unread || cursor.LastReadAtMS != atMS || (cursor.LastReadMessageID != nil) != named {
			t.Fatalf("%s: %d unread, cursor %+v; want %d at %d, named %v", step, counts["conversation-a"], cursor, unread, atMS, named)
		}
	}

	check("at first", 3, 0, false)
	receipt(2000)
	check("receipt before the chat is opened", 1, 2000, true)
	mustRepositoryWrite(t, "MarkConversationRead", store.MarkConversationRead("conversation-a"))
	check("opened", 0, 2000, false)
	receipt(2000)
	check("receipt at the same time", 0, 2000, false)
	receipt(3000)
	check("later receipt", 0, 3000, true)
	mustRepositoryWrite(t, "MarkConversationRead", store.MarkConversationRead("conversation-a"))
	check("opened again", 0, 3000, true)
}

func TestMarkConversationReadUpTo(t *testing.T) {
	store, _ := openOutboxTestRepository(t, time.Now)
	seedMessageConversation(t, store, "conversation-a", "account-a")
	seedOutboxTestDevice(t, store, "device-a", "account-a")
	mustRepositoryWrite(t, "UpsertReadCursor", store.UpsertReadCursor(ReadCursor{
		AccountID: "account-a", DeviceID: "device-a", ConversationID: "conversation-a", UpdatedAtMS: 1,
	}))
	for id, atMS := range map[string]int64{"message-1": 1000, "message-2": 2000, "message-3": 2000, "message-4": 3000} {
		mustExec(t, store.db, `
			INSERT INTO messages (
				message_id, conversation_id, account_id, remote_message_id,
				direction, occurred_at_ms, created_at_ms, updated_at_ms
			) VALUES (?, 'conversation-a', 'account-a', ?, 'incoming', ?, 1, 1)
		`, id, id, atMS)
	}
	for _, step := range []struct {
		upToMS, cursorMS int64
		unread           int
	}{
		{999, 0, 4},
		{1500, 1000, 3},
		{2000, 2000, 1},
		{9999, 3000, 0},
		{1000, 3000, 0},
	} {
		mustRepositoryWrite(t, "MarkConversationReadUpTo", store.MarkConversationReadUpTo("conversation-a", step.upToMS))
		counts, err := store.UnreadCounts([]string{"conversation-a"})
		mustRepositoryRead(t, "UnreadCounts", err)
		cursor, err := store.GetReadCursor("device-a", "conversation-a")
		mustRepositoryRead(t, "GetReadCursor", err)
		if counts["conversation-a"] != step.unread || cursor.LastReadAtMS != step.cursorMS || cursor.LastReadMessageID != nil {
			t.Fatalf("up to %d: %d unread, cursor %+v; want %d at %d and no message", step.upToMS, counts["conversation-a"], cursor, step.unread, step.cursorMS)
		}
	}
}

// A scheduled message is stored when it is written, but it answers the chat only
// once it goes out.
func TestAnUnsentMessageLeavesTheChatUnread(t *testing.T) {
	for state, want := range map[OutboxState]int{
		OutboxQueued: 1, OutboxNotDispatched: 1, OutboxCanceled: 1, OutboxRejected: 1,
		OutboxDispatching: 0, OutboxUncertain: 0, OutboxConfirmed: 0, OutboxStoreFailed: 0,
	} {
		t.Run(string(state), func(t *testing.T) {
			store, outbox := openOutboxTestRepository(t, func() time.Time { return time.UnixMilli(outboxTestTimeMS) })
			seedMessageIdentity(t, store, "identity-a", "account-a")
			seedMessageConversation(t, store, "conversation-a", "account-a")
			seedOutboxTestDevice(t, store, "device-a", "account-a")
			mustRepositoryWrite(t, "UpsertReadCursor", store.UpsertReadCursor(ReadCursor{
				AccountID: "account-a", DeviceID: "device-a", ConversationID: "conversation-a", UpdatedAtMS: 1,
			}))
			seedOutboxTestMessage(t, store, "message-unread", "account-a", "conversation-a")
			item := outboxTestItem("scheduled")
			item.ScheduledForMS = outboxTestTimeMS + 86_400_000
			mustEnqueueOutgoingOutbox(t, outbox, item, "tomorrow")
			mustExec(t, store.db, `
				UPDATE outbox
				SET state = ?1,
					next_attempt_at_ms  = CASE ?1 WHEN 'not_dispatched' THEN 1 END,
					lease_owner         = CASE ?1 WHEN 'dispatching' THEN 'owner' END,
					lease_token         = CASE ?1 WHEN 'dispatching' THEN 'token' END,
					lease_expires_at_ms = CASE ?1 WHEN 'dispatching' THEN 1 END
			`, string(state))
			counts, err := store.UnreadCounts([]string{"conversation-a"})
			mustRepositoryRead(t, "UnreadCounts", err)
			if counts["conversation-a"] != want {
				t.Fatalf("unread with the reply %s = %d, want %d", state, counts["conversation-a"], want)
			}
		})
	}
}

func assertReadCursor(t *testing.T, store *Store, want ReadCursor) {
	t.Helper()
	got, err := store.GetReadCursor(want.DeviceID, want.ConversationID)
	if err != nil {
		t.Fatalf("GetReadCursor(): %v", err)
	}
	if got.AccountID != want.AccountID || got.DeviceID != want.DeviceID ||
		got.ConversationID != want.ConversationID || got.LastReadAtMS != want.LastReadAtMS ||
		got.UpdatedAtMS != want.UpdatedAtMS || got.SourceUpdatedAtMS != nil ||
		(got.LastReadMessageID == nil) != (want.LastReadMessageID == nil) ||
		(got.LastReadMessageID != nil && *got.LastReadMessageID != *want.LastReadMessageID) {
		t.Fatalf("GetReadCursor() = %+v, want %+v", got, want)
	}
}
