package sqlite

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestMergeConversationDisplayProtocolMetadataPrecedence(t *testing.T) {
	t.Run("empty protocol keeps empty metadata exact", func(t *testing.T) {
		got, changed := MergeConversationDisplayProtocolMetadata("{}", "", 5000, true)
		if changed || got != "{}" {
			t.Fatalf("got (%q, %v), want ({}, false)", got, changed)
		}
	})

	t.Run("preserves existing keys and normalizes protocol", func(t *testing.T) {
		got, changed := MergeConversationDisplayProtocolMetadata(
			`{"wa_subject_provenance":"explicit","extra":42}`,
			"sms",
			-10,
			false,
		)
		if !changed {
			t.Fatal("expected metadata change")
		}
		proto, ts := ParseConversationDisplayProtocol(got)
		if proto != "Text" || ts != 0 {
			t.Fatalf("parsed (%q, %d), want (Text, 0)", proto, ts)
		}
		var raw map[string]any
		if err := json.Unmarshal([]byte(got), &raw); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if raw["wa_subject_provenance"] != "explicit" {
			t.Fatalf("lost existing key: %v", raw)
		}
	})

	t.Run("authoritative ts=0 switches Text<->RCS while non-authoritative ts=0 does not", func(t *testing.T) {
		base, changed := MergeConversationDisplayProtocolMetadata("{}", "RCS", 0, true)
		if !changed {
			t.Fatal("expected initial set")
		}
		sameNonAuth, changed := MergeConversationDisplayProtocolMetadata(base, "Text", 0, false)
		if changed || sameNonAuth != base {
			t.Fatalf("non-authoritative ts=0 overwrote RCS@0: (%q, %v)", sameNonAuth, changed)
		}

		flippedAuth, changed := MergeConversationDisplayProtocolMetadata(base, "Text", 0, true)
		if !changed {
			t.Fatal("expected authoritative ts=0 overwrite")
		}
		if proto, ts := ParseConversationDisplayProtocol(flippedAuth); proto != "Text" || ts != 0 {
			t.Fatalf("parsed (%q, %d), want (Text, 0)", proto, ts)
		}

		noopAuth, changed := MergeConversationDisplayProtocolMetadata(flippedAuth, "sms", 0, true)
		if changed || noopAuth != flippedAuth {
			t.Fatalf("equal protocol at same ts should be no-op: (%q, %v)", noopAuth, changed)
		}
	})

	t.Run("stale timestamps do not downgrade newer timestamped protocol", func(t *testing.T) {
		rcs8k, changed := MergeConversationDisplayProtocolMetadata("{}", "RCS", 8000, true)
		if !changed {
			t.Fatal("expected initial RCS@8000")
		}
		if _, changed := MergeConversationDisplayProtocolMetadata(rcs8k, "Text", 0, true); changed {
			t.Fatal("ts=0 must not overwrite ts=8000")
		}
		if _, changed := MergeConversationDisplayProtocolMetadata(rcs8k, "Text", 7999, true); changed {
			t.Fatal("older ts must not overwrite ts=8000")
		}
		if _, changed := MergeConversationDisplayProtocolMetadata(rcs8k, "Text", 8000, false); changed {
			t.Fatal("non-authoritative equal ts must not overwrite")
		}
		switched, changed := MergeConversationDisplayProtocolMetadata(rcs8k, "Text", 8000, true)
		if !changed {
			t.Fatal("authoritative equal ts should switch protocol")
		}
		if proto, ts := ParseConversationDisplayProtocol(switched); proto != "Text" || ts != 8000 {
			t.Fatalf("parsed (%q, %d), want (Text, 8000)", proto, ts)
		}
		advanced, changed := MergeConversationDisplayProtocolMetadata(switched, "Text", 9000, false)
		if !changed {
			t.Fatal("newer ts should advance protocol watermark")
		}
		if proto, ts := ParseConversationDisplayProtocol(advanced); proto != "Text" || ts != 9000 {
			t.Fatalf("parsed (%q, %d), want (Text, 9000)", proto, ts)
		}
	})
}

func TestUpdateConversationDisplayProtocol(t *testing.T) {
	store := openRepositoryTestStore(t)
	ctx := context.Background()

	if err := store.UpsertAccount(Account{
		AccountID:   "acct-gm",
		BridgeKey:   "google_messages",
		DisplayName: "Google Messages",
		Mode:        AccountModeLive,
		Enabled:     true,
		ConfigJSON:  "{}",
		CreatedAtMS: repositoryTestTimeMS,
		UpdatedAtMS: repositoryTestTimeMS,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertConversation(Conversation{
		ConversationID:       "conv-200",
		AccountID:            "acct-gm",
		RemoteConversationID: "200",
		Kind:                 ConversationKindDirect,
		Title:                "Oliver",
		NotificationMode:     NotificationModeAll,
		LastMessageAtMS:      1000,
		MetadataJSON:         `{"custom":"keep"}`,
		CreatedAtMS:          repositoryTestTimeMS,
		UpdatedAtMS:          repositoryTestTimeMS,
	}); err != nil {
		t.Fatal(err)
	}

	changed, err := store.UpdateConversationDisplayProtocol(ctx, "missing-conv", "RCS", 5000, true)
	if err != nil || changed {
		t.Fatalf("missing conversation got (%v, %v), want (false, nil)", changed, err)
	}

	changed, err = store.UpdateConversationDisplayProtocol(ctx, "conv-200", "RCS", 5000, false)
	if err != nil || !changed {
		t.Fatalf("initial update got (%v, %v), want (true, nil)", changed, err)
	}

	conv, err := store.GetConversation("conv-200")
	if err != nil {
		t.Fatal(err)
	}
	if conv.LastMessageAtMS != 1000 {
		t.Fatalf("LastMessageAtMS = %d, want unchanged 1000", conv.LastMessageAtMS)
	}
	proto, ts := ParseConversationDisplayProtocol(conv.MetadataJSON)
	if proto != "RCS" || ts != 5000 {
		t.Fatalf("parsed (%q, %d), want (RCS, 5000)", proto, ts)
	}

	// Older Text update must be rejected without touching MetadataJSON.
	changed, err = store.UpdateConversationDisplayProtocol(ctx, "conv-200", "Text", 4000, true)
	if err != nil || changed {
		t.Fatalf("stale downgrade got (%v, %v), want (false, nil)", changed, err)
	}
}

func TestUpsertConversationMergingDisplayProtocolAtomic(t *testing.T) {
	store := openRepositoryTestStore(t)
	ctx := context.Background()

	if err := store.UpsertAccount(Account{
		AccountID:   "acct-gm",
		BridgeKey:   "google_messages",
		DisplayName: "Google Messages",
		Mode:        AccountModeLive,
		Enabled:     true,
		ConfigJSON:  "{}",
		CreatedAtMS: repositoryTestTimeMS,
		UpdatedAtMS: repositoryTestTimeMS,
	}); err != nil {
		t.Fatal(err)
	}

	baseConv := Conversation{
		ConversationID:       "conv-atomic",
		AccountID:            "acct-gm",
		RemoteConversationID: "200",
		Kind:                 ConversationKindDirect,
		Title:                "Oliver",
		NotificationMode:     NotificationModeAll,
		LastMessageAtMS:      100,
		MetadataJSON:         `{"custom":"keep"}`,
		CreatedAtMS:          repositoryTestTimeMS,
		UpdatedAtMS:          repositoryTestTimeMS,
	}
	if err := store.UpsertConversationMergingDisplayProtocol(ctx, baseConv, "Text", 100, true); err != nil {
		t.Fatalf("initial UpsertConversationMergingDisplayProtocol: %v", err)
	}

	// Simulate concurrent upgrade to RCS@200 committed before a stale mirror/refresh Text@100 upsert.
	if changed, err := store.UpdateConversationDisplayProtocol(ctx, "conv-atomic", "RCS", 200, true); err != nil || !changed {
		t.Fatalf("UpdateConversationDisplayProtocol(RCS@200) = (%v, %v)", changed, err)
	}

	staleUpsert := baseConv
	staleUpsert.Title = "Oliver Updated"
	staleUpsert.MetadataJSON = `{"wa_subject_provenance":"explicit"}`
	if err := store.UpsertConversationMergingDisplayProtocol(ctx, staleUpsert, "Text", 100, true); err != nil {
		t.Fatalf("stale UpsertConversationMergingDisplayProtocol: %v", err)
	}

	got, err := store.GetConversation("conv-atomic")
	if err != nil {
		t.Fatal(err)
	}
	if got.Title != "Oliver Updated" {
		t.Fatalf("Title = %q, want Oliver Updated", got.Title)
	}
	if proto, ts := ParseConversationDisplayProtocol(got.MetadataJSON); proto != "RCS" || ts != 200 {
		t.Fatalf("concurrent RCS@200 was overwritten by stale Text@100: (%q, %d)", proto, ts)
	}
	var rawMeta map[string]any
	if err := json.Unmarshal([]byte(got.MetadataJSON), &rawMeta); err != nil {
		t.Fatal(err)
	}
	if rawMeta["custom"] != "keep" || rawMeta["wa_subject_provenance"] != "explicit" {
		t.Fatalf("lost non-protocol metadata keys: %v", rawMeta)
	}

	// UpsertOwnedConversationMergingDisplayProtocol must enforce natural-key ownership.
	conflictConv := staleUpsert
	conflictConv.ConversationID = "other-id"
	if err := store.UpsertOwnedConversationMergingDisplayProtocol(ctx, conflictConv, "RCS", 300, true); !errors.Is(err, ErrConversationIdentityConflict) {
		t.Fatalf("owned upsert with mismatched ConversationID err = %v, want ErrConversationIdentityConflict", err)
	}
}

func TestProjectMessageAppliesDisplayProtocolAtomically(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	store, err := Open(filepath.Join(t.TempDir(), "proto-atomic.sqlite3"))
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	const accountID = "google-primary"
	const convID = "conv-oliver"
	if err := store.UpsertAccount(Account{
		AccountID:   accountID,
		BridgeKey:   "google_messages",
		DisplayName: "Google Messages",
		Mode:        AccountModeLive,
		Enabled:     true,
		ConfigJSON:  "{}",
		CreatedAtMS: 1000,
		UpdatedAtMS: 1000,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertConversation(Conversation{
		ConversationID:       convID,
		AccountID:            accountID,
		RemoteConversationID: "200",
		Kind:                 ConversationKindDirect,
		NotificationMode:     NotificationModeAll,
		MetadataJSON:         `{"display_protocol":"Text","display_protocol_ts":1000}`,
		CreatedAtMS:          1000,
		UpdatedAtMS:          1000,
	}); err != nil {
		t.Fatal(err)
	}

	tick := int64(2000)
	repo, err := NewMessageRepository(store, func() time.Time {
		tick += 10
		return time.UnixMilli(tick)
	})
	if err != nil {
		t.Fatal(err)
	}
	inboxOK, err := repo.AppendInbox(ctx, InboxRecord{
		InboxID:    "inbox-ok",
		AccountID:  accountID,
		Generation: 1,
		DedupeKey:  "dedupe-ok",
		Codec:      "google_gmessages_v1",
		Payload:    []byte("{}"),
	})
	if err != nil {
		t.Fatal(err)
	}
	inboxFail, err := repo.AppendInbox(ctx, InboxRecord{
		InboxID:    "inbox-fail",
		AccountID:  accountID,
		Generation: 1,
		DedupeKey:  "dedupe-fail",
		Codec:      "google_gmessages_v1",
		Payload:    []byte("{}"),
	})
	if err != nil {
		t.Fatal(err)
	}

	// Success case commits message, protocol update, and processed_at_ms together.
	if err := repo.ProjectMessage(ctx, MessageProjection{
		InboxID: inboxOK,
		Message: Message{
			MessageID:       "msg-ok",
			ConversationID:  convID,
			AccountID:       accountID,
			RemoteMessageID: "remote-ok",
			Direction:       MessageDirectionOutgoing,
			Body:            "hello",
			State:           MessageStateActive,
			OccurredAtMS:    2000,
		},
		DisplayProtocols: []DisplayProtocolUpdate{{
			Protocol:    "RCS",
			TimestampMS: 2000,
		}},
	}); err != nil {
		t.Fatalf("ProjectMessage(ok): %v", err)
	}
	convAfterOK, err := store.GetConversation(convID)
	if err != nil {
		t.Fatal(err)
	}
	if proto, ts := ParseConversationDisplayProtocol(convAfterOK.MetadataJSON); proto != "RCS" || ts != 2000 {
		t.Fatalf("after ProjectMessage ok protocol = (%q, %d), want (RCS, 2000)", proto, ts)
	}

	// Install a trigger simulating failure during protocol metadata update AFTER
	// inbox.processed_at_ms has already been executed in the same transaction;
	// SQLite must roll back both inbox.processed_at_ms and the message row.
	if _, err := store.db.ExecContext(ctx, `
		CREATE TRIGGER abort_conv_protocol_update
		BEFORE UPDATE ON conversations
		BEGIN
			SELECT RAISE(ABORT, 'simulated crash on protocol write');
		END
	`); err != nil {
		t.Fatal(err)
	}

	err = repo.ProjectMessage(ctx, MessageProjection{
		InboxID: inboxFail,
		Message: Message{
			MessageID:       "msg-fail",
			ConversationID:  convID,
			AccountID:       accountID,
			RemoteMessageID: "remote-fail",
			Direction:       MessageDirectionOutgoing,
			Body:            "rolled back",
			State:           MessageStateActive,
			OccurredAtMS:    3000,
		},
		DisplayProtocols: []DisplayProtocolUpdate{{
			Protocol:      "Text",
			TimestampMS:   3000,
			Authoritative: true,
		}},
	})
	if err == nil {
		t.Fatal("expected ProjectMessage to fail when conversation protocol update aborts")
	}

	if _, err := repo.GetMessage(ctx, "msg-fail"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetMessage(msg-fail) err = %v, want ErrNotFound after rollback", err)
	}
	unprocessed, err := repo.Unprocessed(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(unprocessed) != 1 || unprocessed[0].InboxID != inboxFail {
		t.Fatalf("unprocessed = %+v, want [inboxFail] still pending after rollback", unprocessed)
	}
	convAfterFail, err := store.GetConversation(convID)
	if err != nil {
		t.Fatal(err)
	}
	if proto, ts := ParseConversationDisplayProtocol(convAfterFail.MetadataJSON); proto != "RCS" || ts != 2000 {
		t.Fatalf("after rolled-back ProjectMessage protocol = (%q, %d), want (RCS, 2000)", proto, ts)
	}
}
