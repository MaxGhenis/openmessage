package sqlite

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"
)

const (
	retryTestClass = "reauth_required"
	retryTestCode  = "send_text"
)

// refusedSend is one refused text in conversation-a.
type refusedSend struct {
	*clockSkewFixture
	item     OutboxItem
	messages *MessageRepository
}

func newRefusedSend(t *testing.T, bridgeKey string, target *ExpectedTarget, people ...string) refusedSend {
	t.Helper()
	f := newClockSkewFixture(t)
	seedMessageAccount(t, f.store, "account-a", bridgeKey)
	for _, id := range []string{"identity-b", "identity-c"} {
		seedMessageIdentity(t, f.store, id, "account-a")
	}
	r := refusedSend{clockSkewFixture: f, messages: mustMessageRepository(t, f.store, outboxTestTimeMS)}
	r.setPeople(people...)
	send := outboxTestItem("refused")
	send.ExpectedTarget = target
	mustEnqueueOutgoingOutbox(t, f.outbox, send, "body")
	lease := mustLeaseOne(t, f.outbox, LeaseRequest{
		Owner: "dispatcher", Now: f.clock.Now(), Duration: time.Minute, Limit: 1,
	})
	mustRepositoryWrite(t, "Reject", f.outbox.Reject(
		f.ctx, lease.OutboxID, mustLeaseToken(t, lease), retryTestClass, retryTestCode, "raw detail"))
	r.item = f.row(lease.OutboxID)
	f.clock.Set(outboxTestTimeMS + 60_000)
	return r
}

func (r refusedSend) setPeople(ids ...string) {
	r.t.Helper()
	people := make([]ConversationParticipant, 0, len(ids))
	for _, id := range ids {
		people = append(people, ConversationParticipant{
			IdentityID: id, Role: ParticipantRoleMember, IsActive: true,
		})
	}
	mustRepositoryWrite(r.t, "ReplaceConversationParticipants",
		r.store.ReplaceConversationParticipants("conversation-a", people))
}

func (r refusedSend) message() Message {
	r.t.Helper()
	message, err := r.messages.GetMessage(r.ctx, *r.item.LocalMessageID)
	mustRepositoryRead(r.t, "GetMessage", err)
	return message
}

func (r refusedSend) chatTime() int64 {
	r.t.Helper()
	conversation, err := r.store.GetConversation("conversation-a")
	mustRepositoryRead(r.t, "GetConversation", err)
	return conversation.LastMessageAtMS
}

func TestRetryRejectedQueuesTheSameSendOnce(t *testing.T) {
	r := newRefusedSend(t, "whatsmeow", nil)
	if block, err := r.outbox.RetryBlocked(r.ctx, r.item.OutboxID); err != nil || block != "" {
		t.Fatalf("RetryBlocked() = %q, %v; want nothing", block, err)
	}
	if err := r.outbox.RetryRejected(r.ctx, r.item.OutboxID, retryTestClass, retryTestCode); err != nil {
		t.Fatalf("RetryRejected(): %v", err)
	}
	queued := r.row(r.item.OutboxID)
	if queued.State != OutboxQueued || queued.TransportRequestID != r.item.TransportRequestID ||
		*queued.LocalMessageID != *r.item.LocalMessageID ||
		queued.ErrorClass != nil || queued.ErrorCode != nil || queued.ErrorDetail != nil {
		t.Fatalf("retried row = %+v, want the same send queued with no error", queued)
	}
	if got := r.message().OccurredAtMS; got != outboxTestTimeMS+60_000 {
		t.Fatalf("message time = %d, want the time of the retry", got)
	}
	if got := r.chatTime(); got != outboxTestTimeMS+60_000 {
		t.Fatalf("chat time = %d, want the time of the retry", got)
	}

	r.clock.Set(outboxTestTimeMS + 120_000)
	err := r.outbox.RetryRejected(r.ctx, r.item.OutboxID, retryTestClass, retryTestCode)
	if !errors.Is(err, ErrInvalidOutboxState) {
		t.Fatalf("second RetryRejected() = %v, want ErrInvalidOutboxState", err)
	}
	if again := r.row(r.item.OutboxID); !reflect.DeepEqual(again, queued) {
		t.Fatalf("second retry changed the row:\n%+v\n%+v", queued, again)
	}
	if got := r.message().OccurredAtMS; got != outboxTestTimeMS+60_000 {
		t.Fatalf("second retry moved the message to %d", got)
	}
	if got := r.chatTime(); got != outboxTestTimeMS+60_000 {
		t.Fatalf("second retry moved the chat to %d", got)
	}
	lease := mustLeaseOne(t, r.outbox, LeaseRequest{
		Owner: "dispatcher", Now: r.clock.Now(), Duration: time.Minute, Limit: 8,
	})
	if lease.OutboxID != r.item.OutboxID {
		t.Fatalf("leased %q, want the retried send", lease.OutboxID)
	}
}

func TestRetryRejectedTakesOnlyTheRefusalItsCallerRead(t *testing.T) {
	for _, state := range []OutboxState{OutboxQueued, OutboxNotDispatched, OutboxUncertain, OutboxConfirmed, OutboxStoreFailed, OutboxCanceled} {
		t.Run(string(state), func(t *testing.T) {
			r := newRefusedSend(t, "whatsmeow", nil)
			mustExec(t, r.store.db, `
				UPDATE outbox SET state = ?1, next_attempt_at_ms = CASE ?1 WHEN 'not_dispatched' THEN 1 END
			`, string(state))
			err := r.outbox.RetryRejected(r.ctx, r.item.OutboxID, retryTestClass, retryTestCode)
			if !errors.Is(err, ErrInvalidOutboxState) {
				t.Fatalf("RetryRejected(%s) = %v, want ErrInvalidOutboxState", state, err)
			}
			if got := r.row(r.item.OutboxID).State; got != state {
				t.Fatalf("state = %q, want %q", got, state)
			}
		})
	}
	for _, other := range [][2]string{{"unpaired", retryTestCode}, {retryTestClass, "send_media"}} {
		r := newRefusedSend(t, "whatsmeow", nil)
		err := r.outbox.RetryRejected(r.ctx, r.item.OutboxID, other[0], other[1])
		if !errors.Is(err, ErrInvalidOutboxState) {
			t.Fatalf("RetryRejected(%v) = %v, want ErrInvalidOutboxState", other, err)
		}
	}
}

func TestARefusedSendIsNotRetriedOnceItsMessageOrPeopleChanged(t *testing.T) {
	private := func(people ...string) *ExpectedTarget {
		return &ExpectedTarget{
			Kind: ConversationKindDirect, RemoteConversationID: "remote-conversation-a", PeerIdentityIDs: people,
		}
	}
	for _, test := range []struct {
		name        string
		bridgeKey   string
		target      *ExpectedTarget
		startsEmpty bool // nobody is on record when the message is written
		change      func(refusedSend)
		want        RetryBlock
	}{
		{name: "same people", bridgeKey: "google_messages", target: private("identity-b")},
		{name: "another platform needs no people", bridgeKey: "signal_cli"},
		{name: "nobody named", bridgeKey: "google_messages", target: private(), startsEmpty: true, want: RetryBlockedRecipients},
		{
			name: "nobody named and somebody since", bridgeKey: "google_messages", target: private(), startsEmpty: true,
			change: func(r refusedSend) { r.setPeople("identity-b") }, want: RetryBlockedRecipients,
		},
		{name: "no target stored", bridgeKey: "google_messages", want: RetryBlockedRecipients},
		{
			name: "someone else", bridgeKey: "google_messages", target: private("identity-b"),
			change: func(r refusedSend) { r.setPeople("identity-c") }, want: RetryBlockedRecipients,
		},
		{
			// A waiting send to a group allows this.
			name: "one more person in a group", bridgeKey: "google_messages",
			target: &ExpectedTarget{PeerIdentityIDs: []string{"identity-b"}},
			change: func(r refusedSend) {
				mustExec(r.t, r.store.db, `UPDATE conversations SET kind = 'group'`)
				r.setPeople("identity-b", "identity-c")
			},
			want: RetryBlockedRecipients,
		},
		{
			name: "same people in a new thread", bridgeKey: "google_messages", target: private("identity-b"),
			change: func(r refusedSend) {
				mustExec(r.t, r.store.db, `UPDATE conversations SET remote_conversation_id = 'remote-new'`)
			},
		},
		{
			name: "displaced chat", bridgeKey: "signal_cli",
			change: func(r refusedSend) {
				mustExec(r.t, r.store.db, `UPDATE conversations SET remote_conversation_id = ?`, DisplacedRemoteIDPrefix+"old")
			},
			want: RetryBlockedRecipients,
		},
		{
			name: "deleted message", bridgeKey: "signal_cli",
			change: func(r refusedSend) { mustExec(r.t, r.store.db, `UPDATE messages SET state = 'deleted'`) },
			want:   RetryBlockedMessage,
		},
		{
			name: "already sent again", bridgeKey: "signal_cli",
			change: func(r refusedSend) {
				again := outboxTestItem("again")
				again.SendAgainOfOutboxID = r.item.OutboxID
				again.SendAgainOfRejected = true
				mustEnqueueOutgoingOutbox(r.t, r.outbox, again, "body")
			},
			want: RetryBlockedMessage,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			people := []string{"identity-b"}
			if test.startsEmpty {
				people = nil
			}
			r := newRefusedSend(t, test.bridgeKey, test.target, people...)
			if test.change != nil {
				test.change(r)
			}
			if got, err := r.outbox.RetryBlocked(r.ctx, r.item.OutboxID); err != nil || got != test.want {
				t.Fatalf("RetryBlocked() = %q, %v; want %q", got, err, test.want)
			}
			err := r.outbox.RetryRejected(r.ctx, r.item.OutboxID, retryTestClass, retryTestCode)
			if test.want == "" && err != nil || test.want != "" && !errors.Is(err, ErrInvalidOutboxState) {
				t.Fatalf("RetryRejected() = %v with block %q", err, test.want)
			}
			wantState := OutboxQueued
			if test.want != "" {
				wantState = OutboxRejected
			}
			row := r.row(r.item.OutboxID)
			if row.State != wantState {
				t.Fatalf("state = %q, want %q", row.State, wantState)
			}
			if test.want != "" || test.target == nil {
				if !reflect.DeepEqual(row.ExpectedTargetJSON, r.item.ExpectedTargetJSON) {
					t.Fatalf("stored target changed: %v", row.ExpectedTargetJSON)
				}
				return
			}
			conversation, err := r.store.GetConversation("conversation-a")
			mustRepositoryRead(t, "GetConversation", err)
			want := *test.target
			want.ExactPeers, want.RemoteConversationID = true, conversation.RemoteConversationID
			if target, err := row.ExpectedTarget(); err != nil || !reflect.DeepEqual(target, &want) {
				t.Fatalf("stored target = %+v, %v; want %+v", target, err, want)
			}
		})
	}
}

// Send again reads the refused row before it writes, so a Retry can get in
// between.
func TestSendAgainLosesToARetryOfTheSameSend(t *testing.T) {
	r := newRefusedSend(t, "whatsmeow", nil)
	mustRepositoryWrite(t, "RetryRejected",
		r.outbox.RetryRejected(r.ctx, r.item.OutboxID, retryTestClass, retryTestCode))
	again := outboxTestItem("again")
	again.SendAgainOfOutboxID = r.item.OutboxID
	again.SendAgainOfRejected = true
	_, _, err := r.outbox.EnqueueOutgoingMessage(context.Background(), again, outboxTestOutgoingMessage(again, "body"))
	if !errors.Is(err, ErrInvalidOutboxState) {
		t.Fatalf("send again after a retry = %v, want ErrInvalidOutboxState", err)
	}
	if _, err := r.outbox.FindByID(r.ctx, again.OutboxID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("FindByID(second send) = %v, want ErrNotFound", err)
	}
}

// A retried message answers what came in before Retry was pressed, once it is
// sent, and nothing that came in later.
func TestARetriedMessageLeavesLaterMessagesUnread(t *testing.T) {
	r := newRefusedSend(t, "whatsmeow", nil)
	seedOutboxTestDevice(t, r.store, "device-a", "account-a")
	mustRepositoryWrite(t, "UpsertReadCursor", r.store.UpsertReadCursor(ReadCursor{
		AccountID: "account-a", DeviceID: "device-a", ConversationID: "conversation-a", UpdatedAtMS: 1,
	}))
	for id, atMS := range map[string]int64{
		"message-before": outboxTestTimeMS + 30_000, "message-after": outboxTestTimeMS + 90_000,
	} {
		seedOutboxTestMessage(t, r.store, id, "account-a", "conversation-a")
		mustExec(t, r.store.db, `UPDATE messages SET occurred_at_ms = ? WHERE message_id = ?`, atMS, id)
	}
	unread := func(step string, want int) {
		t.Helper()
		counts, err := r.store.UnreadCounts([]string{"conversation-a"})
		mustRepositoryRead(t, "UnreadCounts", err)
		if got := counts["conversation-a"]; got != want {
			t.Fatalf("%s: %d unread, want %d", step, got, want)
		}
	}
	unread("refused", 2)
	mustRepositoryWrite(t, "RetryRejected",
		r.outbox.RetryRejected(r.ctx, r.item.OutboxID, retryTestClass, retryTestCode))
	unread("queued", 2)
	mustExec(t, r.store.db, `UPDATE outbox SET state = 'confirmed'`)
	unread("sent", 1)
}
