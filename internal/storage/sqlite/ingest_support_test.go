package sqlite

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/maxghenis/openmessage/internal/v2keys"
)

func TestMarkInboxProcessedIsIdempotentAndRetainsPayload(t *testing.T) {
	clock := newMessageTestClock(messageTestTimeMS)
	store, repository := openMessageTestRepository(t, clock.Now)
	seedMessageAccount(t, store, "account-a", "signal")

	record := messageTestInbox(
		"inbox-mark",
		"account-a",
		"frame-mark",
		[]byte("raw transport payload"),
	)
	if _, err := repository.AppendInbox(context.Background(), record); err != nil {
		t.Fatalf("AppendInbox(): %v", err)
	}

	clock.Set(messageTestTimeMS + 100)
	for _, test := range []struct {
		name      string
		inboxID   string
		accountID string
	}{
		{name: "missing row", inboxID: "missing", accountID: "account-a"},
		{name: "wrong account", inboxID: record.InboxID, accountID: "account-b"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := repository.MarkInboxProcessed(
				context.Background(),
				test.inboxID,
				test.accountID,
			); err != nil {
				t.Fatalf("MarkInboxProcessed(): %v", err)
			}
		})
	}
	assertInboxUnprocessed(t, store, record.InboxID)

	if err := repository.MarkInboxProcessed(
		context.Background(),
		record.InboxID,
		record.AccountID,
	); err != nil {
		t.Fatalf("MarkInboxProcessed(first): %v", err)
	}
	assertInboxProcessedAt(t, store, record.InboxID, messageTestTimeMS+100)

	clock.Set(messageTestTimeMS + 200)
	if err := repository.MarkInboxProcessed(
		context.Background(),
		record.InboxID,
		record.AccountID,
	); err != nil {
		t.Fatalf("MarkInboxProcessed(replay): %v", err)
	}
	assertInboxProcessedAt(t, store, record.InboxID, messageTestTimeMS+100)

	var payload []byte
	if err := store.db.QueryRow(`
		SELECT payload
		FROM inbox
		WHERE inbox_id = ?
	`, record.InboxID).Scan(&payload); err != nil {
		t.Fatalf("read retained inbox payload: %v", err)
	}
	if !bytes.Equal(payload, record.Payload) {
		t.Fatalf("retained payload = %q, want %q", payload, record.Payload)
	}
}

func TestApplyMessageMutationEditThenDelete(t *testing.T) {
	clock := newMessageTestClock(messageTestTimeMS)
	store, repository := openMessageTestRepository(t, clock.Now)
	seedMessageProjectionGraph(t, store)

	replyToRemoteID := "remote-parent"
	message := messageTestMessage(
		"message-a",
		"conversation-a",
		"account-a",
		"remote-message-a",
		pointer("identity-a"),
	)
	message.ReplyToRemoteID = &replyToRemoteID
	message.Body = "original body"
	source := messageTestInbox("inbox-message", "account-a", "message", []byte("message"))
	if _, err := repository.AppendInbox(context.Background(), source); err != nil {
		t.Fatalf("AppendInbox(message): %v", err)
	}
	if err := repository.ProjectMessage(context.Background(), MessageProjection{
		InboxID: source.InboxID,
		Message: message,
	}); err != nil {
		t.Fatalf("ProjectMessage(): %v", err)
	}

	clock.Set(messageTestTimeMS + 100)
	edit := messageTestInbox("inbox-edit", "account-a", "edit", []byte("edit"))
	if _, err := repository.AppendInbox(context.Background(), edit); err != nil {
		t.Fatalf("AppendInbox(edit): %v", err)
	}
	clock.Set(messageTestTimeMS + 200)
	updated, err := repository.ApplyMessageMutation(
		context.Background(),
		message.AccountID,
		message.ConversationID,
		message.RemoteMessageID,
		"edit",
		"edited body",
		edit.InboxID,
	)
	if err != nil {
		t.Fatalf("ApplyMessageMutation(edit): %v", err)
	}
	if !updated {
		t.Fatal("ApplyMessageMutation(edit) updated = false, want true")
	}
	got, err := repository.GetMessage(context.Background(), message.MessageID)
	if err != nil {
		t.Fatalf("GetMessage(after edit): %v", err)
	}
	assertMutationPreservedMessageShape(t, got, message)
	if got.Body != "edited body" || got.State != MessageStateEdited {
		t.Fatalf("edited message = %+v, want edited body/state", got)
	}
	if got.UpdatedAtMS != messageTestTimeMS+200 {
		t.Fatalf("edited updated_at_ms = %d, want %d", got.UpdatedAtMS, messageTestTimeMS+200)
	}
	assertInboxProcessedAt(t, store, edit.InboxID, messageTestTimeMS+200)

	clock.Set(messageTestTimeMS + 300)
	deleteFrame := messageTestInbox("inbox-delete", "account-a", "delete", []byte("delete"))
	if _, err := repository.AppendInbox(context.Background(), deleteFrame); err != nil {
		t.Fatalf("AppendInbox(delete): %v", err)
	}
	clock.Set(messageTestTimeMS + 400)
	updated, err = repository.ApplyMessageMutation(
		context.Background(),
		message.AccountID,
		message.ConversationID,
		message.RemoteMessageID,
		"delete",
		"must be ignored",
		deleteFrame.InboxID,
	)
	if err != nil {
		t.Fatalf("ApplyMessageMutation(delete): %v", err)
	}
	if !updated {
		t.Fatal("ApplyMessageMutation(delete) updated = false, want true")
	}
	got, err = repository.GetMessage(context.Background(), message.MessageID)
	if err != nil {
		t.Fatalf("GetMessage(after delete): %v", err)
	}
	assertMutationPreservedMessageShape(t, got, message)
	if got.Body != "edited body" {
		t.Fatalf("deleted body = %q, want edited body preserved", got.Body)
	}
	if got.State != MessageStateDeleted {
		t.Fatalf("deleted state = %q, want %q", got.State, MessageStateDeleted)
	}
	if got.UpdatedAtMS != messageTestTimeMS+400 {
		t.Fatalf("deleted updated_at_ms = %d, want %d", got.UpdatedAtMS, messageTestTimeMS+400)
	}
	assertInboxProcessedAt(t, store, deleteFrame.InboxID, messageTestTimeMS+400)

	if err := repository.ApplyOutboundEdit(
		context.Background(),
		message.AccountID,
		message.ConversationID,
		message.MessageID,
		"edited body",
		"resurrect attempt",
	); !errors.Is(err, ErrMessageDeleted) {
		t.Fatalf("ApplyOutboundEdit(deleted) err = %v, want ErrMessageDeleted", err)
	}
	afterDel, err := repository.GetMessage(context.Background(), message.MessageID)
	if err != nil || afterDel.State != MessageStateDeleted || afterDel.Body != "edited body" {
		t.Fatalf("deleted message after ApplyOutboundEdit = %+v, err=%v; want deleted/edited body", afterDel, err)
	}
}

func TestApplyMessageMutationMissingTargetIsBenignAndObservable(t *testing.T) {
	clock := newMessageTestClock(messageTestTimeMS)
	store, repository := openMessageTestRepository(t, clock.Now)
	seedMessageProjectionGraph(t, store)

	record := messageTestInbox("inbox-missing-edit", "account-a", "missing-edit", []byte("edit"))
	if _, err := repository.AppendInbox(context.Background(), record); err != nil {
		t.Fatalf("AppendInbox(): %v", err)
	}
	clock.Set(messageTestTimeMS + 100)
	updated, err := repository.ApplyMessageMutation(
		context.Background(),
		"account-a",
		"conversation-a",
		"missing-remote-message",
		"edit",
		"new body",
		record.InboxID,
	)
	if err != nil {
		t.Fatalf("ApplyMessageMutation(missing): %v", err)
	}
	if updated {
		t.Fatal("ApplyMessageMutation(missing) updated = true, want false")
	}
	assertInboxProcessedAt(t, store, record.InboxID, messageTestTimeMS+100)
	assertRowCount(t, store.db, "messages", 0)
}

func TestApplyMessageMutationRollsBackWhenInboxMarkFails(t *testing.T) {
	clock := newMessageTestClock(messageTestTimeMS)
	store, repository := openMessageTestRepository(t, clock.Now)
	seedMessageProjectionGraph(t, store)

	message := messageTestMessage(
		"message-a",
		"conversation-a",
		"account-a",
		"remote-message-a",
		pointer("identity-a"),
	)
	source := messageTestInbox("inbox-message", "account-a", "message", []byte("message"))
	if _, err := repository.AppendInbox(context.Background(), source); err != nil {
		t.Fatalf("AppendInbox(message): %v", err)
	}
	if err := repository.ProjectMessage(context.Background(), MessageProjection{
		InboxID: source.InboxID,
		Message: message,
	}); err != nil {
		t.Fatalf("ProjectMessage(): %v", err)
	}

	clock.Set(messageTestTimeMS + 300)
	edit := messageTestInbox("inbox-edit", "account-a", "edit", []byte("edit"))
	if _, err := repository.AppendInbox(context.Background(), edit); err != nil {
		t.Fatalf("AppendInbox(edit): %v", err)
	}
	clock.Set(messageTestTimeMS + 299)
	updated, err := repository.ApplyMessageMutation(
		context.Background(),
		message.AccountID,
		message.ConversationID,
		message.RemoteMessageID,
		"edit",
		"must roll back",
		edit.InboxID,
	)
	if updated {
		t.Fatal("ApplyMessageMutation() updated = true after rollback")
	}
	for _, want := range []error{ErrInvalidInboxRecord, ErrConstraintViolation} {
		if !errors.Is(err, want) {
			t.Fatalf("ApplyMessageMutation() error = %v, want %v", err, want)
		}
	}
	got, getErr := repository.GetMessage(context.Background(), message.MessageID)
	if getErr != nil {
		t.Fatalf("GetMessage(): %v", getErr)
	}
	if got.Body != message.Body || got.State != message.State || got.UpdatedAtMS != messageTestTimeMS {
		t.Fatalf("message after rollback = %+v, want original body/state/timestamp", got)
	}
	assertInboxUnprocessed(t, store, edit.InboxID)
}

func TestApplyMessageMutationRejectsUnknownKindWithoutProcessingInbox(t *testing.T) {
	clock := newMessageTestClock(messageTestTimeMS)
	store, repository := openMessageTestRepository(t, clock.Now)
	seedMessageAccount(t, store, "account-a", "signal")
	record := messageTestInbox("inbox-unknown", "account-a", "unknown", []byte("unknown"))
	if _, err := repository.AppendInbox(context.Background(), record); err != nil {
		t.Fatalf("AppendInbox(): %v", err)
	}
	updated, err := repository.ApplyMessageMutation(
		context.Background(),
		"account-a",
		"conversation-a",
		"remote-message-a",
		"replace",
		"body",
		record.InboxID,
	)
	if updated || err == nil || !strings.Contains(err.Error(), "unsupported kind") {
		t.Fatalf("ApplyMessageMutation(unknown) = (%t, %v), want false and unsupported-kind error", updated, err)
	}
	assertInboxUnprocessed(t, store, record.InboxID)
}

func TestApplyMessageMutationRejectsMissingAndCrossAccountInbox(t *testing.T) {
	clock := newMessageTestClock(messageTestTimeMS)
	store, repository := openMessageTestRepository(t, clock.Now)
	seedMessageProjectionGraph(t, store)
	seedMessageAccount(t, store, "account-b", "signal")
	foreign := messageTestInbox("inbox-account-b", "account-b", "foreign", []byte("foreign"))
	if _, err := repository.AppendInbox(context.Background(), foreign); err != nil {
		t.Fatalf("AppendInbox(foreign): %v", err)
	}

	for _, test := range []struct {
		name    string
		inboxID string
		want    error
	}{
		{name: "missing", inboxID: "missing-inbox", want: ErrOrphanMessageInbox},
		{name: "cross account", inboxID: foreign.InboxID, want: ErrCrossAccountMessage},
	} {
		t.Run(test.name, func(t *testing.T) {
			updated, err := repository.ApplyMessageMutation(
				context.Background(),
				"account-a",
				"conversation-a",
				"missing-target",
				"edit",
				"body",
				test.inboxID,
			)
			if updated || !errors.Is(err, ErrInvalidMessage) || !errors.Is(err, test.want) {
				t.Fatalf("ApplyMessageMutation() = (%t, %v), want invalid message wrapping %v", updated, err, test.want)
			}
		})
	}
	assertInboxUnprocessed(t, store, foreign.InboxID)
}

func TestGetLocalInstallationDeviceUsesAccountScopedRole(t *testing.T) {
	store, _ := openMessageTestRepository(t, func() time.Time {
		return time.UnixMilli(messageTestTimeMS)
	})
	seedMessageAccount(t, store, "account-a", "signal")
	seedMessageAccount(t, store, "account-b", "whatsapp")

	devices := []Device{
		{
			DeviceID:    "remote-endpoint",
			AccountID:   "account-a",
			Kind:        DeviceKindRemoteEndpoint,
			State:       DeviceStateActive,
			CreatedAtMS: repositoryTestTimeMS,
			UpdatedAtMS: repositoryTestTimeMS,
		},
		{
			DeviceID:    "derived-local-id",
			AccountID:   "account-a",
			Kind:        DeviceKindLocalInstallation,
			State:       DeviceStateRevoked,
			CreatedAtMS: repositoryTestTimeMS,
			UpdatedAtMS: repositoryTestTimeMS,
		},
		{
			DeviceID:    "local-primary:account-a",
			AccountID:   "account-a",
			Kind:        DeviceKindLocalInstallation,
			State:       DeviceStateActive,
			IsCurrent:   true,
			CreatedAtMS: repositoryTestTimeMS,
			UpdatedAtMS: repositoryTestTimeMS,
		},
		{
			DeviceID:    "local-primary:account-b",
			AccountID:   "account-b",
			Kind:        DeviceKindLocalInstallation,
			State:       DeviceStateActive,
			IsCurrent:   true,
			CreatedAtMS: repositoryTestTimeMS,
			UpdatedAtMS: repositoryTestTimeMS,
		},
	}
	for _, device := range devices {
		if err := store.UpsertDevice(device); err != nil {
			t.Fatalf("UpsertDevice(%q): %v", device.DeviceID, err)
		}
	}

	got, err := store.GetLocalInstallationDevice(context.Background(), "account-a")
	if err != nil {
		t.Fatalf("GetLocalInstallationDevice(): %v", err)
	}
	if got.DeviceID != "local-primary:account-a" || got.AccountID != "account-a" ||
		got.Kind != DeviceKindLocalInstallation {
		t.Fatalf("GetLocalInstallationDevice() = %+v, want account-a current local device", got)
	}

	if _, err := store.GetLocalInstallationDevice(context.Background(), "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetLocalInstallationDevice(missing) error = %v, want ErrNotFound", err)
	}
}

func assertMutationPreservedMessageShape(t *testing.T, got, original Message) {
	t.Helper()
	if got.MessageID != original.MessageID ||
		got.ConversationID != original.ConversationID ||
		got.AccountID != original.AccountID ||
		got.RemoteMessageID != original.RemoteMessageID ||
		got.Direction != original.Direction ||
		got.OccurredAtMS != original.OccurredAtMS ||
		got.CreatedAtMS != messageTestTimeMS ||
		(got.SenderIdentityID == nil) != (original.SenderIdentityID == nil) ||
		(got.SenderIdentityID != nil && *got.SenderIdentityID != *original.SenderIdentityID) ||
		(got.ReplyToRemoteID == nil) != (original.ReplyToRemoteID == nil) ||
		(got.ReplyToRemoteID != nil && *got.ReplyToRemoteID != *original.ReplyToRemoteID) {
		t.Fatalf("mutated message shape = %+v, want immutable fields from %+v", got, original)
	}
}

func TestBumpConversationRecencyIsMonotoneAndMissingRowIsNoOp(t *testing.T) {
	clock := newMessageTestClock(messageTestTimeMS)
	store, _ := openMessageTestRepository(t, clock.Now)
	seedMessageAccount(t, store, "account-a", "google")
	seedMessageConversation(t, store, "conversation-a", "account-a")

	read := func() int64 {
		t.Helper()
		conversation, err := store.GetConversationByRemote("account-a", "remote-conversation-a")
		if err != nil {
			t.Fatalf("GetConversationByRemote(): %v", err)
		}
		return conversation.LastMessageAtMS
	}

	if err := store.BumpConversationRecency("conversation-a", messageTestTimeMS+5_000); err != nil {
		t.Fatalf("BumpConversationRecency(newer): %v", err)
	}
	if got := read(); got != messageTestTimeMS+5_000 {
		t.Fatalf("last_message_at_ms after newer bump = %d, want %d", got, messageTestTimeMS+5_000)
	}

	if err := store.BumpConversationRecency("conversation-a", messageTestTimeMS+1_000); err != nil {
		t.Fatalf("BumpConversationRecency(older): %v", err)
	}
	if got := read(); got != messageTestTimeMS+5_000 {
		t.Fatalf("last_message_at_ms after older bump = %d, want unchanged %d", got, messageTestTimeMS+5_000)
	}

	if err := store.BumpConversationRecency("conversation-missing", messageTestTimeMS+9_000); err != nil {
		t.Fatalf("BumpConversationRecency(missing) = %v, want no-op nil", err)
	}
	if err := store.BumpConversationRecency("conversation-a", 0); err == nil {
		t.Fatal("BumpConversationRecency(0) = nil, want error for non-positive time")
	}
}

func TestProjectAndImportPreserveEditedState(t *testing.T) {
	clock := newMessageTestClock(messageTestTimeMS)
	store, repository := openMessageTestRepository(t, clock.Now)
	seedMessageProjectionGraph(t, store)

	initialInbox := messageTestInbox("inbox-initial", "account-a", "event-initial", []byte("init"))
	if _, err := repository.AppendInbox(context.Background(), initialInbox); err != nil {
		t.Fatalf("AppendInbox(initial): %v", err)
	}
	original := messageTestMessage("message-preserved", "conversation-a", "account-a", "remote-preserved", pointer("identity-a"))
	original.Direction = MessageDirectionOutgoing
	original.Body = "original text"
	if err := repository.ProjectMessage(context.Background(), MessageProjection{
		InboxID: initialInbox.InboxID,
		Message: original,
	}); err != nil {
		t.Fatalf("ProjectMessage(initial): %v", err)
	}

	clock.Set(messageTestTimeMS + 100)
	if err := repository.ApplyOutboundEditWithTimestamp(
		context.Background(),
		original.AccountID,
		original.ConversationID,
		original.MessageID,
		"original text",
		"edited text",
		messageTestTimeMS+100,
	); err != nil {
		t.Fatalf("ApplyOutboundEditWithTimestamp(): %v", err)
	}

	// Compare-and-set mismatch (e.g. concurrent phone edit changed body during
	// outbound dispatch) must reject with ErrEditConflict without overwriting.
	clock.Set(messageTestTimeMS + 150)
	if err := repository.ApplyOutboundEdit(
		context.Background(),
		original.AccountID,
		original.ConversationID,
		original.MessageID,
		"stale pre-edit body",
		"must not overwrite",
	); !errors.Is(err, ErrEditConflict) {
		t.Fatalf("ApplyOutboundEdit(stale body) err = %v, want ErrEditConflict", err)
	}
	afterConflict, err := repository.GetMessage(context.Background(), original.MessageID)
	if err != nil || afterConflict.Body != "edited text" {
		t.Fatalf("after CAS conflict = %+v, err=%v; want \"edited text\" preserved", afterConflict, err)
	}

	// Late active frame via ProjectMessage or ImportMessage must not revert edited body/state.
	echoInbox := messageTestInbox("inbox-echo-active", "account-a", "event-echo-active", []byte("echo"))
	if _, err := repository.AppendInbox(context.Background(), echoInbox); err != nil {
		t.Fatalf("AppendInbox(echo): %v", err)
	}
	lateEcho := original
	lateEcho.MessageID = "message-echo-ignored"
	clock.Set(messageTestTimeMS + 200)
	if err := repository.ProjectMessage(context.Background(), MessageProjection{
		InboxID: echoInbox.InboxID,
		Message: lateEcho,
	}); err != nil {
		t.Fatalf("ProjectMessage(late active echo): %v", err)
	}
	assertInboxProcessedAt(t, store, echoInbox.InboxID, messageTestTimeMS+200)

	clock.Set(messageTestTimeMS + 300)
	if err := repository.ImportMessage(context.Background(), MessageProjection{
		Message: lateEcho,
	}); err != nil {
		t.Fatalf("ImportMessage(late active echo): %v", err)
	}
	got, err := repository.GetMessage(context.Background(), original.MessageID)
	if err != nil {
		t.Fatalf("GetMessage(after active echoes): %v", err)
	}
	if got.Body != "edited text" || got.State != MessageStateEdited {
		t.Fatalf("after active echoes = %+v, want body=\"edited text\" state=%q", got, MessageStateEdited)
	}

	// Newer edit still supersedes an earlier edit cleanly.
	newerEdit := lateEcho
	newerEdit.State = MessageStateEdited
	newerEdit.Body = "newer edited text"
	editMS := int64(messageTestTimeMS + 400)
	newerEdit.SignalLastEditAtMS = &editMS
	clock.Set(messageTestTimeMS + 400)
	if err := repository.ImportMessage(context.Background(), MessageProjection{
		Message: newerEdit,
	}); err != nil {
		t.Fatalf("ImportMessage(newer edit): %v", err)
	}
	afterNewer, err := repository.GetMessage(context.Background(), original.MessageID)
	if err != nil {
		t.Fatalf("GetMessage(after newer edit): %v", err)
	}
	if afterNewer.State != MessageStateEdited || afterNewer.Body != "newer edited text" {
		t.Fatalf("after newer edit = %+v, want state=%q body=\"newer edited text\"", afterNewer, MessageStateEdited)
	}
}

func TestRound77SignalPendingResolutionMergeAndConfirm(t *testing.T) {
	ctx := context.Background()
	clock := newMessageTestClock(messageTestTimeMS)
	store, repo := openMessageTestRepository(t, clock.Now)
	seedMessageAccount(t, store, "sig-acct", "signal_cli")
	if err := store.UpsertConversation(Conversation{
		ConversationID:       "conv-sig",
		AccountID:            "sig-acct",
		RemoteConversationID: "signal-group:r77",
		Kind:                 ConversationKindGroup,
		Title:                "R77",
		NotificationMode:     NotificationModeAll,
		MetadataJSON:         "{}",
		CreatedAtMS:          messageTestTimeMS,
		UpdatedAtMS:          messageTestTimeMS,
	}); err != nil {
		t.Fatalf("UpsertConversation(): %v", err)
	}
	const aciA = "11111111-1111-4111-8111-111111111111"
	const aciSelf = "22222222-2222-4222-8222-222222222222"
	if err := store.UpsertIdentity(Identity{
		IdentityID:     "ident-a",
		AccountID:      "sig-acct",
		Kind:           IdentityKind("signal_aci"),
		CanonicalValue: aciA,
		RawValue:       aciA,
		DisplayName:    "Alice",
		MetadataJSON:   "{}",
		CreatedAtMS:    messageTestTimeMS,
		UpdatedAtMS:    messageTestTimeMS,
	}); err != nil {
		t.Fatalf("UpsertIdentity(Alice): %v", err)
	}
	if err := store.UpsertIdentity(Identity{
		IdentityID:     "ident-self",
		AccountID:      "sig-acct",
		Kind:           IdentityKind("signal_aci"),
		CanonicalValue: aciSelf,
		RawValue:       aciSelf,
		DisplayName:    "Me",
		IsSelf:         true,
		MetadataJSON:   "{}",
		CreatedAtMS:    messageTestTimeMS,
		UpdatedAtMS:    messageTestTimeMS,
	}); err != nil {
		t.Fatalf("UpsertIdentity(Self): %v", err)
	}

	// P2-2: Placeholders (received: and missing-edit:) with matching canonical
	// ACI and NULL signal_author_aci must be excluded from pending resolution.
	identA := "ident-a"
	for _, ph := range []struct {
		id  string
		rid string
	}{
		{"msg-ph-received", "received:r77-1"},
		{"msg-ph-missing", "missing-edit:r77-1"},
	} {
		if err := repo.ImportMessage(ctx, MessageProjection{
			Message: Message{
				MessageID:        ph.id,
				ConversationID:   "conv-sig",
				AccountID:        "sig-acct",
				RemoteMessageID:  ph.rid,
				SenderIdentityID: &identA,
				Direction:        MessageDirectionIncoming,
				Body:             "placeholder",
				State:            MessageStateActive,
				OccurredAtMS:     1_700_000_010_000,
			},
		}); err != nil {
			t.Fatalf("ImportMessage(%s): %v", ph.id, err)
		}
	}
	if _, found, err := repo.ResolveSignalPendingACIParent(ctx, "sig-acct", "conv-sig", aciA, 1_700_000_010_000, ""); err != nil || found {
		t.Fatalf("ResolveSignalPendingACIParent(placeholders only) = (found=%v, err=%v), want false", found, err)
	}

	// P2-3 + P2-1: Incoming original takes precedence over another message's
	// edit at the same timestamp, and excludeRemoteID rejects self-references.
	aciAVal := aciA
	const sharedTS = int64(1_700_000_020_000)
	if err := repo.ImportMessage(ctx, MessageProjection{
		Message: Message{
			MessageID:        "msg-a-orig",
			ConversationID:   "conv-sig",
			AccountID:        "sig-acct",
			RemoteMessageID:  "remote-a-orig",
			SenderIdentityID: &identA,
			Direction:        MessageDirectionIncoming,
			Body:             "original at T",
			SignalAuthorACI:  &aciAVal,
			State:            MessageStateActive,
			OccurredAtMS:     sharedTS,
		},
	}); err != nil {
		t.Fatalf("ImportMessage(msg-a-orig): %v", err)
	}
	if err := repo.ImportMessage(ctx, MessageProjection{
		Message: Message{
			MessageID:        "msg-a-edited-at-t",
			ConversationID:   "conv-sig",
			AccountID:        "sig-acct",
			RemoteMessageID:  "remote-a-edited",
			SenderIdentityID: &identA,
			Direction:        MessageDirectionIncoming,
			Body:             "edited at T",
			SignalAuthorACI:  &aciAVal,
			State:            MessageStateEdited,
			OccurredAtMS:     sharedTS - 5000,
		},
		SignalEditTimesMS: []int64{sharedTS},
	}); err != nil {
		t.Fatalf("ImportMessage(msg-a-edited-at-t): %v", err)
	}
	parent, found, err := repo.ResolveSignalPendingACIParent(ctx, "sig-acct", "conv-sig", aciA, sharedTS, "")
	if err != nil || !found || parent.MessageID != "msg-a-orig" {
		t.Fatalf("ResolveSignalPendingACIParent(orig vs edit tie) = (%+v, found=%v, err=%v), want msg-a-orig", parent, found, err)
	}
	// Excluding msg-a-orig's remote ID prevents self-reference and resolves to
	// the next eligible tier (or not found when none exists).
	if gotSelf, okSelf, err := repo.ResolveSignalPendingACIParent(ctx, "sig-acct", "conv-sig", aciA, sharedTS, "remote-a-orig"); err != nil || (okSelf && gotSelf.RemoteMessageID == "remote-a-orig") {
		t.Fatalf("ResolveSignalPendingACIParent(exclude self) returned self: (%+v, %v, %v)", gotSelf, okSelf, err)
	}

	// P2-3 + Round 78 P2-1 (outgoing): Late confirmed outgoing parent whose
	// occurred_at_ms retains enqueue time (outTS - 1) while remote_message_id
	// holds the confirmed Signal timestamp (outTS) resolves in Tier 3 ahead of
	// another outgoing message edited at outTS.
	identSelf := "ident-self"
	const outTS = int64(1_700_000_030_000)
	if err := repo.ImportMessage(ctx, MessageProjection{
		Message: Message{
			MessageID:        "msg-out-self",
			ConversationID:   "conv-sig",
			AccountID:        "sig-acct",
			RemoteMessageID:  "1700000030000",
			SenderIdentityID: &identSelf,
			Direction:        MessageDirectionOutgoing,
			Body:             "my late outgoing parent",
			State:            MessageStateActive,
			OccurredAtMS:     outTS - 1,
		},
	}); err != nil {
		t.Fatalf("ImportMessage(msg-out-self): %v", err)
	}
	if err := repo.ImportMessage(ctx, MessageProjection{
		Message: Message{
			MessageID:        "msg-out-edited-at-t",
			ConversationID:   "conv-sig",
			AccountID:        "sig-acct",
			RemoteMessageID:  "1700000029000",
			SenderIdentityID: &identSelf,
			Direction:        MessageDirectionOutgoing,
			Body:             "other outgoing edited at outTS",
			State:            MessageStateEdited,
			OccurredAtMS:     outTS - 1000,
		},
		SignalEditTimesMS: []int64{outTS},
	}); err != nil {
		t.Fatalf("ImportMessage(msg-out-edited-at-t): %v", err)
	}
	outParent, outFound, err := repo.ResolveSignalPendingACIParent(ctx, "sig-acct", "conv-sig", aciSelf, outTS, "")
	if err != nil || !outFound || outParent.MessageID != "msg-out-self" {
		t.Fatalf("ResolveSignalPendingACIParent(late confirmed outgoing self) = (%+v, found=%v, err=%v), want msg-out-self", outParent, outFound, err)
	}

	// P2-5: Verify EXPLAIN QUERY PLAN uses messages_conversation_time_idx after ANALYZE.
	if _, err := store.db.ExecContext(ctx, `ANALYZE`); err != nil {
		t.Fatalf("ANALYZE: %v", err)
	}
	var planDetail string
	rows, err := store.db.QueryContext(ctx, `
		EXPLAIN QUERY PLAN
		SELECT m.message_id
		FROM messages AS m
		LEFT JOIN identities AS i ON i.identity_id = m.sender_identity_id AND i.account_id = m.account_id
		WHERE m.conversation_id = ? AND m.occurred_at_ms = ? AND m.account_id = ?
		  AND m.state != 'deleted'
		  AND m.remote_message_id NOT LIKE 'missing-edit:%'
		  AND trim(m.remote_message_id) NOT LIKE 'received:%'
		ORDER BY m.message_id ASC
	`, "conv-sig", outTS, "sig-acct")
	if err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN: %v", err)
	}
	for rows.Next() {
		var id, parentID, notUsed int
		var detail string
		if err := rows.Scan(&id, &parentID, &notUsed, &detail); err != nil {
			rows.Close()
			t.Fatalf("scan plan: %v", err)
		}
		planDetail += detail + "\n"
	}
	rows.Close()
	if !strings.Contains(planDetail, "messages_conversation_time_idx") || strings.Contains(planDetail, "SCAN m") {
		t.Fatalf("pending-parent query plan = %q, want messages_conversation_time_idx without SCAN m", planDetail)
	}

	// P2-6 + P2-1: Equal-watermark reply-only edit enrichment returns updated=true
	// and rejects self-references.
	inbox1 := messageTestInbox("inbox-r77-eq1", "sig-acct", "frame-r77-eq1", []byte("e1"))
	if _, err := repo.AppendInbox(ctx, inbox1); err != nil {
		t.Fatalf("AppendInbox(eq1): %v", err)
	}
	updated, err := repo.ApplySignalEditMutationWithReply(
		ctx, "sig-acct", "conv-sig", "remote-a-orig",
		MessageDirectionIncoming, "msg-a-orig", identA, true, aciA,
		"edited v1", "", inbox1.InboxID, sharedTS+1000,
	)
	if err != nil || !updated {
		t.Fatalf("ApplySignalEditMutationWithReply(v1) = (%v, %v), want (true, nil)", updated, err)
	}
	inbox2 := messageTestInbox("inbox-r77-eq2", "sig-acct", "frame-r77-eq2", []byte("e2"))
	if _, err := repo.AppendInbox(ctx, inbox2); err != nil {
		t.Fatalf("AppendInbox(eq2): %v", err)
	}
	// Self-reply must be ignored (updated=false).
	updatedSelf, err := repo.ApplySignalEditMutationWithReply(
		ctx, "sig-acct", "conv-sig", "remote-a-orig",
		MessageDirectionIncoming, "msg-a-orig", identA, true, aciA,
		"edited v1", "remote-a-orig", inbox2.InboxID, sharedTS+1000,
	)
	if err != nil || updatedSelf {
		t.Fatalf("ApplySignalEditMutationWithReply(self reply) = (%v, %v), want (false, nil)", updatedSelf, err)
	}
	inbox3 := messageTestInbox("inbox-r77-eq3", "sig-acct", "frame-r77-eq3", []byte("e3"))
	if _, err := repo.AppendInbox(ctx, inbox3); err != nil {
		t.Fatalf("AppendInbox(eq3): %v", err)
	}
	updatedEnrich, err := repo.ApplySignalEditMutationWithReply(
		ctx, "sig-acct", "conv-sig", "remote-a-orig",
		MessageDirectionIncoming, "msg-a-orig", identA, true, aciA,
		"conflicting text ignored", "1700000030000", inbox3.InboxID, sharedTS+1000,
	)
	if err != nil || !updatedEnrich {
		t.Fatalf("ApplySignalEditMutationWithReply(equal-ts reply enrich) = (%v, %v), want (true, nil)", updatedEnrich, err)
	}
	enriched, err := repo.GetMessage(ctx, "msg-a-orig")
	if err != nil {
		t.Fatalf("GetMessage(msg-a-orig): %v", err)
	}
	if enriched.Body != "edited v1" || enriched.ReplyToRemoteID == nil || *enriched.ReplyToRemoteID != "1700000030000" {
		t.Fatalf("after equal-ts enrich = %+v, want body='edited v1' reply='1700000030000'", enriched)
	}

	// P2-8: Equal-watermark duplicate merge must NOT mix incompatible attachment
	// sets even when captions match.
	eqWM := int64(1_700_000_040_500)
	if err := repo.ImportMessage(ctx, MessageProjection{
		Message: Message{
			MessageID:          "msg-att-surv",
			ConversationID:     "conv-sig",
			AccountID:          "sig-acct",
			RemoteMessageID:    "att-surv-remote",
			SenderIdentityID:   &identSelf,
			Direction:          MessageDirectionOutgoing,
			Body:               "same caption",
			State:              MessageStateEdited,
			SignalLastEditAtMS: &eqWM,
			OccurredAtMS:       1_700_000_040_000,
		},
		Attachments: []MessageAttachment{{
			Ordinal:  0,
			RemoteID: "old-att",
			Filename: "old.jpg",
			MIME:     "image/jpeg",
			State:    "pending",
		}},
	}); err != nil {
		t.Fatalf("ImportMessage(msg-att-surv): %v", err)
	}
	if err := repo.ImportMessage(ctx, MessageProjection{
		Message: Message{
			MessageID:          "msg-att-dup",
			ConversationID:     "conv-sig",
			AccountID:          "sig-acct",
			RemoteMessageID:    "att-dup-remote",
			SenderIdentityID:   &identSelf,
			Direction:          MessageDirectionOutgoing,
			Body:               "same caption",
			State:              MessageStateEdited,
			SignalLastEditAtMS: &eqWM,
			OccurredAtMS:       1_700_000_040_000,
		},
		Attachments: []MessageAttachment{
			{Ordinal: 0, RemoteID: "new-att", Filename: "new.jpg", MIME: "image/jpeg", State: "pending"},
			{Ordinal: 1, RemoteID: "extra-att", Filename: "extra.jpg", MIME: "image/jpeg", State: "pending"},
		},
	}); err != nil {
		t.Fatalf("ImportMessage(msg-att-dup): %v", err)
	}
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("BeginTx(P2-8): %v", err)
	}
	if err := mergeDuplicateMessage(ctx, tx, "msg-att-dup", "msg-att-surv", clock.Now().UnixMilli()); err != nil {
		tx.Rollback()
		t.Fatalf("mergeDuplicateMessage(P2-8): %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("Commit(P2-8): %v", err)
	}
	var survAttCount int
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM message_attachments WHERE message_id = 'msg-att-surv'`).Scan(&survAttCount); err != nil || survAttCount != 1 {
		t.Fatalf("survivor attachment count after equal-watermark merge = (%d, %v), want 1 (no extra ordinal mixed in)", survAttCount, err)
	}

	// P2-9 + P2-10 + Round 78 P2-5 + P2-6: Confirmation with BOTH a compatible
	// numeric echo (901) referencing its own composite self-alias AND holding
	// active attachments [N0, N1], plus a compatible verified composite echo
	// (901:<hash>) carrying a validated external reply and attachment [C0],
	// must reconcile both into the single confirmed local row, ignore the
	// self-alias to preserve reply120, keep [N0, N1] intact without mixing in
	// C0, and leave ZERO duplicate remote representations.
	outboxRepo, err := NewOutboxRepository(store, clock.Now)
	if err != nil {
		t.Fatalf("NewOutboxRepository(): %v", err)
	}
	const confirmTS = int64(1_700_000_050_000)
	const confirmRealID = "1700000050000"
	compRemoteID := confirmRealID + ":" + v2keys.SignalIncomingSourceID("signal-group:r77", aciSelf, confirmTS)
	reply120 := "1700000030000"
	selfAliasReply := compRemoteID
	if err := repo.ImportMessage(ctx, MessageProjection{
		Message: Message{
			MessageID:        "msg-num-echo",
			ConversationID:   "conv-sig",
			AccountID:        "sig-acct",
			RemoteMessageID:  confirmRealID,
			SenderIdentityID: &identSelf,
			Direction:        MessageDirectionOutgoing,
			Body:             "echo body",
			ReplyToRemoteID:  &selfAliasReply,
			State:            MessageStateActive,
			OccurredAtMS:     confirmTS,
		},
		Attachments: []MessageAttachment{
			{Ordinal: 0, RemoteID: "n0", Filename: "n0.jpg", MIME: "image/jpeg", State: "pending"},
			{Ordinal: 1, RemoteID: "n1", Filename: "n1.jpg", MIME: "image/jpeg", State: "pending"},
		},
	}); err != nil {
		t.Fatalf("ImportMessage(numeric echo): %v", err)
	}
	if err := repo.ImportMessage(ctx, MessageProjection{
		Message: Message{
			MessageID:        "msg-comp-echo",
			ConversationID:   "conv-sig",
			AccountID:        "sig-acct",
			RemoteMessageID:  compRemoteID,
			SenderIdentityID: &identSelf,
			Direction:        MessageDirectionOutgoing,
			Body:             "echo body",
			ReplyToRemoteID:  &reply120,
			State:            MessageStateActive,
			OccurredAtMS:     confirmTS,
		},
		Attachments: []MessageAttachment{
			{Ordinal: 0, RemoteID: "c0", Filename: "c0.jpg", MIME: "image/jpeg", State: "pending"},
		},
	}); err != nil {
		t.Fatalf("ImportMessage(composite echo): %v", err)
	}
	if _, _, err := outboxRepo.EnqueueOutgoingMessage(ctx, NewOutboxItem{
		OutboxID:           "ob-r77-confirm",
		AccountID:          "sig-acct",
		ConversationID:     "conv-sig",
		Kind:               OutboxKindText,
		IdempotencyKey:     "idem-r77-confirm",
		PayloadHash:        "hash-r77-confirm",
		Operation:          "send_text",
		LocalMessageID:     "msg-local-confirm",
		TransportRequestID: "req-r77-confirm",
	}, Message{
		MessageID:        "msg-local-confirm",
		ConversationID:   "conv-sig",
		AccountID:        "sig-acct",
		RemoteMessageID:  "req-r77-confirm",
		SenderIdentityID: &identSelf,
		Direction:        MessageDirectionOutgoing,
		Body:             "echo body",
		State:            MessageStateActive,
		OccurredAtMS:     confirmTS,
	}); err != nil {
		t.Fatalf("EnqueueOutgoingMessage(): %v", err)
	}
	leases, err := outboxRepo.LeaseDue(ctx, LeaseRequest{
		Owner:    "test",
		Now:      clock.Now(),
		Duration: time.Minute,
		Limit:    1,
	})
	if err != nil || len(leases) != 1 || leases[0].LeaseToken == nil {
		t.Fatalf("LeaseDue() = (%+v, %v), want 1 leased item", leases, err)
	}
	if err := outboxRepo.MarkTransportCalled(ctx, Attempt{
		OutboxID:   "ob-r77-confirm",
		LeaseToken: *leases[0].LeaseToken,
	}); err != nil {
		t.Fatalf("MarkTransportCalled(): %v", err)
	}
	if err := outboxRepo.Confirm(ctx, Confirmation{
		OutboxID:       "ob-r77-confirm",
		LeaseToken:     *leases[0].LeaseToken,
		ResultRemoteID: confirmRealID,
	}); err != nil {
		t.Fatalf("Confirm(numeric+composite): %v", err)
	}
	confirmed, err := repo.GetMessage(ctx, "msg-local-confirm")
	if err != nil {
		t.Fatalf("GetMessage(msg-local-confirm): %v", err)
	}
	if confirmed.RemoteMessageID != confirmRealID {
		t.Fatalf("confirmed RemoteMessageID = %q, want %q", confirmed.RemoteMessageID, confirmRealID)
	}
	if confirmed.ReplyToRemoteID == nil || *confirmed.ReplyToRemoteID != reply120 {
		t.Fatalf("confirmed ReplyToRemoteID = %v, want %q", confirmed.ReplyToRemoteID, reply120)
	}
	if _, err := repo.GetMessageByRemote(ctx, "sig-acct", "conv-sig", compRemoteID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("composite duplicate %q still exists after confirmation: err=%v", compRemoteID, err)
	}
	var att0Remote string
	if err := store.db.QueryRowContext(ctx, `SELECT remote_id FROM message_attachments WHERE message_id = 'msg-local-confirm' AND ordinal = 0`).Scan(&att0Remote); err != nil || att0Remote != "n0" {
		t.Fatalf("confirmed ordinal-0 attachment = (%q, %v), want 'n0' (no mixed [c0, n1] set)", att0Remote, err)
	}

	// Round 79 P2-2: A pending self-reference on the numeric echo must NOT
	// block a valid external reply from the composite echo during 3-way
	// confirmation.
	const confirmTS2 = int64(1_700_000_060_000)
	const confirmRealID2 = "1700000060000"
	compRemoteID2 := confirmRealID2 + ":" + v2keys.SignalIncomingSourceID("signal-group:r77", aciSelf, confirmTS2)
	pendingSelfRef := FormatSignalPendingACIReply(aciSelf, confirmTS2)
	if err := repo.ImportMessage(ctx, MessageProjection{
		Message: Message{
			MessageID:        "msg-num-echo-p22",
			ConversationID:   "conv-sig",
			AccountID:        "sig-acct",
			RemoteMessageID:  confirmRealID2,
			SenderIdentityID: &identSelf,
			Direction:        MessageDirectionOutgoing,
			Body:             "echo p22",
			ReplyToRemoteID:  &pendingSelfRef,
			State:            MessageStateActive,
			OccurredAtMS:     confirmTS2,
		},
	}); err != nil {
		t.Fatalf("ImportMessage(numeric echo p22): %v", err)
	}
	if err := repo.ImportMessage(ctx, MessageProjection{
		Message: Message{
			MessageID:        "msg-comp-echo-p22",
			ConversationID:   "conv-sig",
			AccountID:        "sig-acct",
			RemoteMessageID:  compRemoteID2,
			SenderIdentityID: &identSelf,
			Direction:        MessageDirectionOutgoing,
			Body:             "echo p22",
			ReplyToRemoteID:  &reply120,
			State:            MessageStateActive,
			OccurredAtMS:     confirmTS2,
		},
	}); err != nil {
		t.Fatalf("ImportMessage(composite echo p22): %v", err)
	}
	if _, _, err := outboxRepo.EnqueueOutgoingMessage(ctx, NewOutboxItem{
		OutboxID:           "ob-r79-p22",
		AccountID:          "sig-acct",
		ConversationID:     "conv-sig",
		Kind:               OutboxKindText,
		IdempotencyKey:     "idem-r79-p22",
		PayloadHash:        "hash-r79-p22",
		Operation:          "send_text",
		LocalMessageID:     "msg-local-p22",
		TransportRequestID: "req-r79-p22",
	}, Message{
		MessageID:        "msg-local-p22",
		ConversationID:   "conv-sig",
		AccountID:        "sig-acct",
		RemoteMessageID:  "req-r79-p22",
		SenderIdentityID: &identSelf,
		Direction:        MessageDirectionOutgoing,
		Body:             "echo p22",
		State:            MessageStateActive,
		OccurredAtMS:     confirmTS2,
	}); err != nil {
		t.Fatalf("EnqueueOutgoingMessage(p22): %v", err)
	}
	leases2, err := outboxRepo.LeaseDue(ctx, LeaseRequest{
		Owner:    "test",
		Now:      clock.Now(),
		Duration: time.Minute,
		Limit:    1,
	})
	if err != nil || len(leases2) != 1 || leases2[0].LeaseToken == nil {
		t.Fatalf("LeaseDue(p22) = (%+v, %v), want 1 leased item", leases2, err)
	}
	if err := outboxRepo.MarkTransportCalled(ctx, Attempt{
		OutboxID:   "ob-r79-p22",
		LeaseToken: *leases2[0].LeaseToken,
	}); err != nil {
		t.Fatalf("MarkTransportCalled(p22): %v", err)
	}
	if err := outboxRepo.Confirm(ctx, Confirmation{
		OutboxID:       "ob-r79-p22",
		LeaseToken:     *leases2[0].LeaseToken,
		ResultRemoteID: confirmRealID2,
	}); err != nil {
		t.Fatalf("Confirm(p22): %v", err)
	}
	confirmed2, err := repo.GetMessage(ctx, "msg-local-p22")
	if err != nil {
		t.Fatalf("GetMessage(msg-local-p22): %v", err)
	}
	if confirmed2.ReplyToRemoteID == nil || *confirmed2.ReplyToRemoteID != reply120 {
		t.Fatalf("confirmed p22 ReplyToRemoteID = %v, want %q (pending self-ref suppressed external reply)", confirmed2.ReplyToRemoteID, reply120)
	}

	// Round 79 P2-1: When two unrelated ACIs are both marked is_self = 1, a
	// senderless numeric outgoing message and its edit must NOT resolve to
	// either ACI.
	const aciSelf2 = "33333333-3333-4333-8333-333333333333"
	if err := store.UpsertIdentity(Identity{
		IdentityID:     "ident-self-2",
		AccountID:      "sig-acct",
		Kind:           IdentityKind("signal_aci"),
		CanonicalValue: aciSelf2,
		RawValue:       aciSelf2,
		DisplayName:    "Second Self",
		IsSelf:         true,
		MetadataJSON:   "{}",
		CreatedAtMS:    messageTestTimeMS,
		UpdatedAtMS:    messageTestTimeMS,
	}); err != nil {
		t.Fatalf("UpsertIdentity(Second Self): %v", err)
	}
	const multiSelfTS = int64(1_700_000_070_000)
	if err := repo.ImportMessage(ctx, MessageProjection{
		Message: Message{
			MessageID:       "msg-senderless-multi-self",
			ConversationID:  "conv-sig",
			AccountID:       "sig-acct",
			RemoteMessageID: "1700000070000",
			Direction:       MessageDirectionOutgoing,
			Body:            "senderless numeric",
			State:           MessageStateEdited,
			OccurredAtMS:    multiSelfTS - 1,
		},
		SignalEditTimesMS: []int64{multiSelfTS + 1},
	}); err != nil {
		t.Fatalf("ImportMessage(msg-senderless-multi-self): %v", err)
	}
	for _, aci := range []string{aciSelf, aciSelf2} {
		if _, found, err := repo.ResolveSignalPendingACIParent(ctx, "sig-acct", "conv-sig", aci, multiSelfTS, ""); err != nil || found {
			t.Fatalf("ResolveSignalPendingACIParent(multi-self numeric %s) = (found=%v, err=%v), want false", aci, found, err)
		}
		if _, found, err := repo.ResolveSignalPendingACIParent(ctx, "sig-acct", "conv-sig", aci, multiSelfTS+1, ""); err != nil || found {
			t.Fatalf("ResolveSignalPendingACIParent(multi-self edit %s) = (found=%v, err=%v), want false", aci, found, err)
		}
	}

	// Round 80 P1-1: With two unrelated active self ACIs A and B, confirming
	// A's send at T must NEVER merge or delete B's edited composite echo at
	// T:hash(conv, B, T), nor suppress a valid pending reference to B.
	const p11TS = int64(1_700_000_075_000)
	const p11RealID = "1700000075000"
	identSelf2 := "ident-self-2"
	compBRemote := p11RealID + ":" + v2keys.SignalIncomingSourceID("signal-group:r77", aciSelf2, p11TS)
	pendingRefToB := FormatSignalPendingACIReply(aciSelf2, p11TS)
	p11EditTS := p11TS + 500
	if err := repo.ImportMessage(ctx, MessageProjection{
		Message: Message{
			MessageID:        "msg-p11-num-a",
			ConversationID:   "conv-sig",
			AccountID:        "sig-acct",
			RemoteMessageID:  p11RealID,
			SenderIdentityID: &identSelf,
			Direction:        MessageDirectionOutgoing,
			Body:             "A numeric echo",
			ReplyToRemoteID:  &pendingRefToB,
			State:            MessageStateActive,
			OccurredAtMS:     p11TS,
		},
	}); err != nil {
		t.Fatalf("ImportMessage(p11 num A): %v", err)
	}
	if err := repo.ImportMessage(ctx, MessageProjection{
		Message: Message{
			MessageID:          "msg-p11-comp-b",
			ConversationID:     "conv-sig",
			AccountID:          "sig-acct",
			RemoteMessageID:    compBRemote,
			SenderIdentityID:   &identSelf2,
			Direction:          MessageDirectionOutgoing,
			Body:               "B edited composite body",
			State:              MessageStateEdited,
			SignalLastEditAtMS: &p11EditTS,
			OccurredAtMS:       p11TS,
		},
		SignalEditTimesMS: []int64{p11EditTS},
	}); err != nil {
		t.Fatalf("ImportMessage(p11 comp B): %v", err)
	}
	if _, _, err := outboxRepo.EnqueueOutgoingMessage(ctx, NewOutboxItem{
		OutboxID:           "ob-r80-p11",
		AccountID:          "sig-acct",
		ConversationID:     "conv-sig",
		Kind:               OutboxKindText,
		IdempotencyKey:     "idem-r80-p11",
		PayloadHash:        "hash-r80-p11",
		Operation:          "send_text",
		LocalMessageID:     "msg-local-p11",
		TransportRequestID: "req-r80-p11",
	}, Message{
		MessageID:        "msg-local-p11",
		ConversationID:   "conv-sig",
		AccountID:        "sig-acct",
		RemoteMessageID:  "req-r80-p11",
		SenderIdentityID: &identSelf,
		Direction:        MessageDirectionOutgoing,
		Body:             "A local body",
		State:            MessageStateActive,
		OccurredAtMS:     p11TS,
	}); err != nil {
		t.Fatalf("EnqueueOutgoingMessage(p11): %v", err)
	}
	leasesP11, err := outboxRepo.LeaseDue(ctx, LeaseRequest{
		Owner:    "test",
		Now:      clock.Now(),
		Duration: time.Minute,
		Limit:    1,
	})
	if err != nil || len(leasesP11) != 1 || leasesP11[0].LeaseToken == nil {
		t.Fatalf("LeaseDue(p11) = (%+v, %v), want 1 leased item", leasesP11, err)
	}
	if err := outboxRepo.MarkTransportCalled(ctx, Attempt{
		OutboxID:   "ob-r80-p11",
		LeaseToken: *leasesP11[0].LeaseToken,
	}); err != nil {
		t.Fatalf("MarkTransportCalled(p11): %v", err)
	}
	if err := outboxRepo.Confirm(ctx, Confirmation{
		OutboxID:       "ob-r80-p11",
		LeaseToken:     *leasesP11[0].LeaseToken,
		ResultRemoteID: p11RealID,
	}); err != nil {
		t.Fatalf("Confirm(p11): %v", err)
	}
	gotP11A, err := repo.GetMessage(ctx, "msg-local-p11")
	if err != nil {
		t.Fatalf("GetMessage(msg-local-p11): %v", err)
	}
	if gotP11A.Body != "A local body" && gotP11A.Body != "A numeric echo" {
		t.Fatalf("P1-1 confirmed A body = %q, must not be overwritten by B's composite", gotP11A.Body)
	}
	if gotP11A.ReplyToRemoteID == nil || *gotP11A.ReplyToRemoteID != pendingRefToB {
		t.Fatalf("P1-1 confirmed A ReplyToRemoteID = %v, want preserved %q", gotP11A.ReplyToRemoteID, pendingRefToB)
	}
	gotP11B, err := repo.GetMessage(ctx, "msg-p11-comp-b")
	if err != nil || gotP11B.Body != "B edited composite body" {
		t.Fatalf("P1-1 B composite row = (%+v, %v), must survive A's confirmation", gotP11B, err)
	}

	// Round 80 P2-3: Optimistic enqueue occurred_at_ms colliding with an
	// earlier parent's wire timestamp must NOT suppress a valid pending ACI
	// reference to that earlier parent during confirmation at a different wire TS.
	const p23ParentTS = int64(1_700_000_080_000)
	const p23WireTS = int64(1_700_000_081_000)
	const p23WireID = "1700000081000"
	pendingParentRef := FormatSignalPendingACIReply(aciSelf, p23ParentTS)
	if err := repo.ImportMessage(ctx, MessageProjection{
		Message: Message{
			MessageID:        "msg-p23-parent",
			ConversationID:   "conv-sig",
			AccountID:        "sig-acct",
			RemoteMessageID:  "1700000080000",
			SenderIdentityID: &identSelf,
			Direction:        MessageDirectionOutgoing,
			Body:             "earlier parent at 80000",
			State:            MessageStateActive,
			OccurredAtMS:     p23ParentTS,
		},
	}); err != nil {
		t.Fatalf("ImportMessage(p23 parent): %v", err)
	}
	if err := repo.ImportMessage(ctx, MessageProjection{
		Message: Message{
			MessageID:        "msg-p23-echo",
			ConversationID:   "conv-sig",
			AccountID:        "sig-acct",
			RemoteMessageID:  p23WireID,
			SenderIdentityID: &identSelf,
			Direction:        MessageDirectionOutgoing,
			Body:             "reply to earlier parent",
			ReplyToRemoteID:  &pendingParentRef,
			State:            MessageStateActive,
			OccurredAtMS:     p23WireTS,
		},
	}); err != nil {
		t.Fatalf("ImportMessage(p23 echo): %v", err)
	}
	if _, _, err := outboxRepo.EnqueueOutgoingMessage(ctx, NewOutboxItem{
		OutboxID:           "ob-r80-p23",
		AccountID:          "sig-acct",
		ConversationID:     "conv-sig",
		Kind:               OutboxKindText,
		IdempotencyKey:     "idem-r80-p23",
		PayloadHash:        "hash-r80-p23",
		Operation:          "send_text",
		LocalMessageID:     "msg-local-p23",
		TransportRequestID: "req-r80-p23",
	}, Message{
		MessageID:        "msg-local-p23",
		ConversationID:   "conv-sig",
		AccountID:        "sig-acct",
		RemoteMessageID:  "req-r80-p23",
		SenderIdentityID: &identSelf,
		Direction:        MessageDirectionOutgoing,
		Body:             "reply to earlier parent",
		State:            MessageStateActive,
		OccurredAtMS:     p23ParentTS, // optimistic enqueue TS equals parent wire TS
	}); err != nil {
		t.Fatalf("EnqueueOutgoingMessage(p23): %v", err)
	}
	leasesP23, err := outboxRepo.LeaseDue(ctx, LeaseRequest{
		Owner:    "test",
		Now:      clock.Now(),
		Duration: time.Minute,
		Limit:    1,
	})
	if err != nil || len(leasesP23) != 1 || leasesP23[0].LeaseToken == nil {
		t.Fatalf("LeaseDue(p23) = (%+v, %v), want 1 leased item", leasesP23, err)
	}
	if err := outboxRepo.MarkTransportCalled(ctx, Attempt{
		OutboxID:   "ob-r80-p23",
		LeaseToken: *leasesP23[0].LeaseToken,
	}); err != nil {
		t.Fatalf("MarkTransportCalled(p23): %v", err)
	}
	if err := outboxRepo.Confirm(ctx, Confirmation{
		OutboxID:       "ob-r80-p23",
		LeaseToken:     *leasesP23[0].LeaseToken,
		ResultRemoteID: p23WireID,
	}); err != nil {
		t.Fatalf("Confirm(p23): %v", err)
	}
	gotP23, err := repo.GetMessage(ctx, "msg-local-p23")
	if err != nil {
		t.Fatalf("GetMessage(msg-local-p23): %v", err)
	}
	if gotP23.ReplyToRemoteID == nil || *gotP23.ReplyToRemoteID != pendingParentRef {
		t.Fatalf("P2-3 confirmed ReplyToRemoteID = %v, want preserved %q", gotP23.ReplyToRemoteID, pendingParentRef)
	}

	// Round 80 P2-2: Phone-only active self identity with verified 1:1 metadata
	// signal_aliases=[A] must still derive A during senderless 3-way
	// confirmation so a numeric pending self-ref is suppressed and the verified
	// composite's external reply survives.
	seedMessageAccount(t, store, "sig-p22-phone", "signal_cli")
	if err := store.UpsertConversation(Conversation{
		ConversationID:       "conv-sig-p22",
		AccountID:            "sig-p22-phone",
		RemoteConversationID: "signal-group:r80p22",
		Kind:                 ConversationKindGroup,
		Title:                "R80 P2-2 Group",
		NotificationMode:     NotificationModeAll,
		MetadataJSON:         "{}",
		CreatedAtMS:          messageTestTimeMS,
		UpdatedAtMS:          messageTestTimeMS,
	}); err != nil {
		t.Fatalf("UpsertConversation(p22): %v", err)
	}
	const p22Phone = "+15550008888"
	const p22ACI = "44444444-4444-4444-8444-444444444444"
	if err := store.UpsertIdentity(Identity{
		IdentityID:     "ident-p22-phone",
		AccountID:      "sig-p22-phone",
		Kind:           IdentityKind("e164"),
		CanonicalValue: p22Phone,
		RawValue:       p22Phone,
		DisplayName:    "Phone Only Self",
		IsSelf:         true,
		MetadataJSON:   `{"signal_aliases":["` + p22ACI + `"]}`,
		CreatedAtMS:    messageTestTimeMS,
		UpdatedAtMS:    messageTestTimeMS,
	}); err != nil {
		t.Fatalf("UpsertIdentity(p22 phone): %v", err)
	}
	const p22TS = int64(1_700_000_090_000)
	const p22RealID = "1700000090000"
	p22CompID := p22RealID + ":" + v2keys.SignalIncomingSourceID("signal-group:r80p22", p22ACI, p22TS)
	p22SelfPending := FormatSignalPendingACIReply(p22ACI, p22TS)
	p22ExternalReply := "external-parent-r80-p22"
	if err := repo.ImportMessage(ctx, MessageProjection{
		Message: Message{
			MessageID:       "msg-p22-num",
			ConversationID:  "conv-sig-p22",
			AccountID:       "sig-p22-phone",
			RemoteMessageID: p22RealID,
			Direction:       MessageDirectionOutgoing,
			Body:            "phone-only senderless",
			ReplyToRemoteID: &p22SelfPending,
			State:           MessageStateActive,
			OccurredAtMS:    p22TS,
		},
	}); err != nil {
		t.Fatalf("ImportMessage(p22 num): %v", err)
	}
	if err := repo.ImportMessage(ctx, MessageProjection{
		Message: Message{
			MessageID:       "msg-p22-comp",
			ConversationID:  "conv-sig-p22",
			AccountID:       "sig-p22-phone",
			RemoteMessageID: p22CompID,
			Direction:       MessageDirectionOutgoing,
			Body:            "phone-only senderless",
			ReplyToRemoteID: &p22ExternalReply,
			State:           MessageStateActive,
			OccurredAtMS:    p22TS,
		},
	}); err != nil {
		t.Fatalf("ImportMessage(p22 comp): %v", err)
	}
	if _, _, err := outboxRepo.EnqueueOutgoingMessage(ctx, NewOutboxItem{
		OutboxID:           "ob-r80-p22",
		AccountID:          "sig-p22-phone",
		ConversationID:     "conv-sig-p22",
		Kind:               OutboxKindText,
		IdempotencyKey:     "idem-r80-p22",
		PayloadHash:        "hash-r80-p22",
		Operation:          "send_text",
		LocalMessageID:     "msg-local-p22-phone",
		TransportRequestID: "req-r80-p22",
	}, Message{
		MessageID:       "msg-local-p22-phone",
		ConversationID:  "conv-sig-p22",
		AccountID:       "sig-p22-phone",
		RemoteMessageID: "req-r80-p22",
		Direction:       MessageDirectionOutgoing,
		Body:            "phone-only senderless",
		State:           MessageStateActive,
		OccurredAtMS:    p22TS,
	}); err != nil {
		t.Fatalf("EnqueueOutgoingMessage(p22 phone): %v", err)
	}
	leasesP22, err := outboxRepo.LeaseDue(ctx, LeaseRequest{
		Owner:    "test",
		Now:      clock.Now(),
		Duration: time.Minute,
		Limit:    1,
	})
	if err != nil || len(leasesP22) != 1 || leasesP22[0].LeaseToken == nil {
		t.Fatalf("LeaseDue(p22 phone) = (%+v, %v), want 1 leased item", leasesP22, err)
	}
	if err := outboxRepo.MarkTransportCalled(ctx, Attempt{
		OutboxID:   "ob-r80-p22",
		LeaseToken: *leasesP22[0].LeaseToken,
	}); err != nil {
		t.Fatalf("MarkTransportCalled(p22 phone): %v", err)
	}
	if err := outboxRepo.Confirm(ctx, Confirmation{
		OutboxID:       "ob-r80-p22",
		LeaseToken:     *leasesP22[0].LeaseToken,
		ResultRemoteID: p22RealID,
	}); err != nil {
		t.Fatalf("Confirm(p22 phone): %v", err)
	}
	gotP22, err := repo.GetMessage(ctx, "msg-local-p22-phone")
	if err != nil {
		t.Fatalf("GetMessage(msg-local-p22-phone): %v", err)
	}
	if gotP22.ReplyToRemoteID == nil || *gotP22.ReplyToRemoteID != p22ExternalReply {
		t.Fatalf("P2-2 phone-only confirmed ReplyToRemoteID = %v, want %q", gotP22.ReplyToRemoteID, p22ExternalReply)
	}

	// Round 81 P1-3: When unrelated active selves A and B coexist on sig-acct,
	// confirming a senderless local outgoing message at T must NOT merge or
	// delete an existing senderless edited numeric row at T.
	const p13TS = int64(1_700_000_095_000)
	const p13RealID = "1700000095000"
	p13EditTS := p13TS + 200
	if err := repo.ImportMessage(ctx, MessageProjection{
		Message: Message{
			MessageID:          "msg-r81-p13-existing",
			ConversationID:     "conv-sig",
			AccountID:          "sig-acct",
			RemoteMessageID:    p13RealID,
			Direction:          MessageDirectionOutgoing,
			Body:               "unrelated senderless edited row",
			State:              MessageStateEdited,
			SignalLastEditAtMS: &p13EditTS,
			OccurredAtMS:       p13TS,
		},
		SignalEditTimesMS: []int64{p13EditTS},
	}); err != nil {
		t.Fatalf("ImportMessage(r81 p13 existing): %v", err)
	}
	if _, _, err := outboxRepo.EnqueueOutgoingMessage(ctx, NewOutboxItem{
		OutboxID:           "ob-r81-p13",
		AccountID:          "sig-acct",
		ConversationID:     "conv-sig",
		Kind:               OutboxKindText,
		IdempotencyKey:     "idem-r81-p13",
		PayloadHash:        "hash-r81-p13",
		Operation:          "send_text",
		LocalMessageID:     "msg-r81-p13-local",
		TransportRequestID: "req-r81-p13",
	}, Message{
		MessageID:       "msg-r81-p13-local",
		ConversationID:  "conv-sig",
		AccountID:       "sig-acct",
		RemoteMessageID: "req-r81-p13",
		Direction:       MessageDirectionOutgoing,
		Body:            "local senderless send",
		State:           MessageStateActive,
		OccurredAtMS:    p13TS,
	}); err != nil {
		t.Fatalf("EnqueueOutgoingMessage(r81 p13): %v", err)
	}
	leasesP13, err := outboxRepo.LeaseDue(ctx, LeaseRequest{
		Owner:    "test",
		Now:      clock.Now(),
		Duration: time.Minute,
		Limit:    1,
	})
	if err != nil || len(leasesP13) != 1 || leasesP13[0].LeaseToken == nil {
		t.Fatalf("LeaseDue(r81 p13) = (%+v, %v), want 1 leased item", leasesP13, err)
	}
	if err := outboxRepo.MarkTransportCalled(ctx, Attempt{
		OutboxID:   "ob-r81-p13",
		LeaseToken: *leasesP13[0].LeaseToken,
	}); err != nil {
		t.Fatalf("MarkTransportCalled(r81 p13): %v", err)
	}
	if err := outboxRepo.Confirm(ctx, Confirmation{
		OutboxID:       "ob-r81-p13",
		LeaseToken:     *leasesP13[0].LeaseToken,
		ResultRemoteID: p13RealID,
	}); err == nil {
		t.Fatalf("Confirm(r81 p13 both-null with multi-self) = nil, want error refusing merge")
	}
	if gotEx, err := repo.GetMessage(ctx, "msg-r81-p13-existing"); err != nil || gotEx.Body != "unrelated senderless edited row" {
		t.Fatalf("R81 P1-3 existing row = (%+v, %v), must survive unmerged", gotEx, err)
	}
	// Clean up leased ob-r81-p13 so subsequent tests lease cleanly.
	mustExec(t, store.db, `DELETE FROM outbox WHERE outbox_id = 'ob-r81-p13'`)

	// Round 81 P2-2: With unrelated active selves A and B on sig-acct, a
	// senderless outgoing composite affirmatively hashed for A must still
	// accept an edit mutation and an echo upsert from A.
	const p22CompTS = int64(1_700_000_096_000)
	p22CompRID := "1700000096000:" + v2keys.SignalIncomingSourceID("signal-group:r77", aciSelf, p22CompTS)
	if err := repo.ImportMessage(ctx, MessageProjection{
		Message: Message{
			MessageID:       "msg-r81-p22-comp",
			ConversationID:  "conv-sig",
			AccountID:       "sig-acct",
			RemoteMessageID: p22CompRID,
			Direction:       MessageDirectionOutgoing,
			Body:            "original composite",
			State:           MessageStateActive,
			OccurredAtMS:    p22CompTS,
		},
	}); err != nil {
		t.Fatalf("ImportMessage(r81 p22 comp): %v", err)
	}
	if err := repo.ImportMessage(ctx, MessageProjection{
		Message: Message{
			MessageID:        "msg-r81-p22-comp-echo",
			ConversationID:   "conv-sig",
			AccountID:        "sig-acct",
			RemoteMessageID:  p22CompRID,
			SenderIdentityID: &identSelf,
			Direction:        MessageDirectionOutgoing,
			Body:             "echo from A",
			State:            MessageStateActive,
			OccurredAtMS:     p22CompTS,
		},
	}); err != nil {
		t.Fatalf("ImportMessage(r81 p22 echo): %v", err)
	}
	if gotCompEcho, err := repo.GetMessage(ctx, "msg-r81-p22-comp"); err != nil || gotCompEcho.Body != "echo from A" {
		t.Fatalf("R81 P2-2 composite after A echo = (%+v, %v), want body='echo from A'", gotCompEcho, err)
	}
	mustExec(t, store.db, `UPDATE messages SET sender_identity_id = NULL WHERE message_id = 'msg-r81-p22-comp'`)
	mustExec(t, store.db, `
		INSERT INTO inbox (inbox_id, account_id, generation, dedupe_key, codec, codec_version, received_at_ms, payload)
		VALUES ('inbox-r81-p22-edit', 'sig-acct', 1, 'dedupe-r81-p22-edit', 'signal_cli', 1, ?, ?)
	`, p22CompTS+300, []byte(`{}`))
	appliedR81, err := repo.ApplySignalEditMutationWithReply(
		ctx,
		"sig-acct",
		"conv-sig",
		p22CompRID,
		MessageDirectionOutgoing,
		"msg-r81-p22-comp",
		"",
		true,
		aciSelf,
		"edited composite by A",
		"",
		"inbox-r81-p22-edit",
		p22CompTS+200,
	)
	if err != nil || !appliedR81 {
		t.Fatalf("ApplySignalEditMutationWithReply(r81 p22 proven composite) = (%v, %v), want (true, nil)", appliedR81, err)
	}
	if gotCompEdit, err := repo.GetMessage(ctx, "msg-r81-p22-comp"); err != nil || gotCompEdit.Body != "edited composite by A" {
		t.Fatalf("R81 P2-2 composite after A edit = (%+v, %v), want body='edited composite by A'", gotCompEdit, err)
	}

	// Round 81 P2-1: Delayed confirmation of an explicit phone-only sender P
	// (no ACI) after switching to unrelated active self B must NOT add B to
	// excludedSelfACIs or discard P's legitimate signal-pending-aci:B:T reply.
	seedMessageAccount(t, store, "sig-r81-p21", "signal_cli")
	if err := store.UpsertConversation(Conversation{
		ConversationID:       "conv-r81-p21",
		AccountID:            "sig-r81-p21",
		RemoteConversationID: "signal-group:r81p21",
		Kind:                 ConversationKindGroup,
		Title:                "R81 P2-1 Group",
		NotificationMode:     NotificationModeAll,
		MetadataJSON:         "{}",
		CreatedAtMS:          messageTestTimeMS,
		UpdatedAtMS:          messageTestTimeMS,
	}); err != nil {
		t.Fatalf("UpsertConversation(r81 p21): %v", err)
	}
	const (
		r81PhoneP = "+15550007771"
		r81ACIB   = "55555555-5555-4555-8555-555555555555"
		r81P21TS  = int64(1_700_000_098_000)
		r81P21ID  = "1700000098000"
	)
	identR81P := "ident-r81-p21-p"
	identR81B := "ident-r81-p21-b"
	for _, ident := range []Identity{
		{
			IdentityID:     identR81P,
			AccountID:      "sig-r81-p21",
			Kind:           IdentityKind("e164"),
			CanonicalValue: r81PhoneP,
			RawValue:       r81PhoneP,
			DisplayName:    "Displaced Phone P",
			IsSelf:         false,
			MetadataJSON:   "{}",
			CreatedAtMS:    messageTestTimeMS,
			UpdatedAtMS:    messageTestTimeMS,
		},
		{
			IdentityID:     identR81B,
			AccountID:      "sig-r81-p21",
			Kind:           IdentityKind("signal_aci"),
			CanonicalValue: r81ACIB,
			RawValue:       r81ACIB,
			DisplayName:    "Current Self B",
			IsSelf:         true,
			MetadataJSON:   "{}",
			CreatedAtMS:    messageTestTimeMS,
			UpdatedAtMS:    messageTestTimeMS,
		},
	} {
		if err := store.UpsertIdentity(ident); err != nil {
			t.Fatalf("UpsertIdentity(%s): %v", ident.IdentityID, err)
		}
	}
	r81PCompID := r81P21ID + ":" + v2keys.SignalIncomingSourceID("signal-group:r81p21", r81PhoneP, r81P21TS)
	r81ReplyToB := FormatSignalPendingACIReply(r81ACIB, r81P21TS)
	if err := repo.ImportMessage(ctx, MessageProjection{
		Message: Message{
			MessageID:        "msg-r81-p21-b-num",
			ConversationID:   "conv-r81-p21",
			AccountID:        "sig-r81-p21",
			RemoteMessageID:  r81P21ID,
			SenderIdentityID: &identR81B,
			Direction:        MessageDirectionOutgoing,
			Body:             "B numeric message",
			State:            MessageStateActive,
			OccurredAtMS:     r81P21TS,
		},
	}); err != nil {
		t.Fatalf("ImportMessage(r81 p21 B num): %v", err)
	}
	if err := repo.ImportMessage(ctx, MessageProjection{
		Message: Message{
			MessageID:        "msg-r81-p21-p-comp",
			ConversationID:   "conv-r81-p21",
			AccountID:        "sig-r81-p21",
			RemoteMessageID:  r81PCompID,
			SenderIdentityID: &identR81P,
			Direction:        MessageDirectionOutgoing,
			Body:             "P composite message",
			ReplyToRemoteID:  &r81ReplyToB,
			State:            MessageStateActive,
			OccurredAtMS:     r81P21TS,
		},
	}); err != nil {
		t.Fatalf("ImportMessage(r81 p21 P comp): %v", err)
	}
	if _, _, err := outboxRepo.EnqueueOutgoingMessage(ctx, NewOutboxItem{
		OutboxID:           "ob-r81-p21",
		AccountID:          "sig-r81-p21",
		ConversationID:     "conv-r81-p21",
		Kind:               OutboxKindText,
		IdempotencyKey:     "idem-r81-p21",
		PayloadHash:        "hash-r81-p21",
		Operation:          "send_text",
		LocalMessageID:     "msg-r81-p21-local",
		TransportRequestID: "req-r81-p21",
	}, Message{
		MessageID:        "msg-r81-p21-local",
		ConversationID:   "conv-r81-p21",
		AccountID:        "sig-r81-p21",
		RemoteMessageID:  "req-r81-p21",
		SenderIdentityID: &identR81P,
		Direction:        MessageDirectionOutgoing,
		Body:             "P composite message",
		State:            MessageStateActive,
		OccurredAtMS:     r81P21TS,
	}); err != nil {
		t.Fatalf("EnqueueOutgoingMessage(r81 p21): %v", err)
	}
	leasesR81P21, err := outboxRepo.LeaseDue(ctx, LeaseRequest{
		Owner:    "test",
		Now:      clock.Now(),
		Duration: time.Minute,
		Limit:    1,
	})
	if err != nil || len(leasesR81P21) != 1 || leasesR81P21[0].LeaseToken == nil {
		t.Fatalf("LeaseDue(r81 p21) = (%+v, %v), want 1 leased item", leasesR81P21, err)
	}
	if err := outboxRepo.MarkTransportCalled(ctx, Attempt{
		OutboxID:   "ob-r81-p21",
		LeaseToken: *leasesR81P21[0].LeaseToken,
	}); err != nil {
		t.Fatalf("MarkTransportCalled(r81 p21): %v", err)
	}
	if err := outboxRepo.Confirm(ctx, Confirmation{
		OutboxID:       "ob-r81-p21",
		LeaseToken:     *leasesR81P21[0].LeaseToken,
		ResultRemoteID: r81P21ID,
	}); err != nil {
		t.Fatalf("Confirm(r81 p21): %v", err)
	}
	gotR81P21, err := repo.GetMessage(ctx, "msg-r81-p21-local")
	if err != nil {
		t.Fatalf("GetMessage(msg-r81-p21-local): %v", err)
	}
	if gotR81P21.ReplyToRemoteID == nil || *gotR81P21.ReplyToRemoteID != r81ReplyToB {
		t.Fatalf("R81 P2-1 confirmed P ReplyToRemoteID = %v, want preserved %q", gotR81P21.ReplyToRemoteID, r81ReplyToB)
	}
}
