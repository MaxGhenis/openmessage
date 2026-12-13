package db

import "testing"

func TestOutgoingSendKeyClaimCompleteRelease(t *testing.T) {
	store, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	claimed, item, err := store.ClaimOutgoingSendKey("tmp_key_1", "conv1")
	if err != nil {
		t.Fatal(err)
	}
	if !claimed {
		t.Fatal("first claim was not granted")
	}
	if item == nil || item.Status != OutgoingSendStatusSending || item.ConversationID != "conv1" {
		t.Fatalf("unexpected first claim: %#v", item)
	}

	claimed, item, err = store.ClaimOutgoingSendKey("tmp_key_1", "conv1")
	if err != nil {
		t.Fatal(err)
	}
	if claimed {
		t.Fatal("duplicate claim was granted")
	}
	if item == nil || item.Status != OutgoingSendStatusSending {
		t.Fatalf("unexpected duplicate item: %#v", item)
	}

	if err := store.CompleteOutgoingSendKey("tmp_key_1", "msg1", OutgoingSendStatusSent); err != nil {
		t.Fatal(err)
	}
	item, err = store.GetOutgoingSendKey("tmp_key_1")
	if err != nil {
		t.Fatal(err)
	}
	if item == nil || item.MessageID != "msg1" || item.Status != OutgoingSendStatusSent {
		t.Fatalf("unexpected completed item: %#v", item)
	}

	if err := store.ReleaseOutgoingSendKey("tmp_key_1"); err != nil {
		t.Fatal(err)
	}
	item, err = store.GetOutgoingSendKey("tmp_key_1")
	if err != nil {
		t.Fatal(err)
	}
	if item != nil {
		t.Fatalf("released key still exists: %#v", item)
	}
}

// TestOutgoingSendKeyFailedClaimBlocksResend locks in the invariant the Google
// ambiguous-send handling relies on: when a send errors ambiguously (the request
// may have reached the platform), the claim is COMPLETED as failed — and a
// retry with the same key must still be deduped, never re-granted, or it would
// re-dispatch and deliver a duplicate. A key that was RELEASED (the send
// provably did not dispatch, e.g. auth rejection) can be claimed again.
func TestOutgoingSendKeyFailedClaimBlocksResend(t *testing.T) {
	store, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	if claimed, _, err := store.ClaimOutgoingSendKey("tmp_ambig", "conv1"); err != nil || !claimed {
		t.Fatalf("first claim: claimed=%v err=%v", claimed, err)
	}
	// Ambiguous send error → keep the claim as failed.
	if err := store.CompleteOutgoingSendKey("tmp_ambig", "", OutgoingSendStatusFailed); err != nil {
		t.Fatal(err)
	}
	claimed, item, err := store.ClaimOutgoingSendKey("tmp_ambig", "conv1")
	if err != nil {
		t.Fatal(err)
	}
	if claimed {
		t.Fatal("a retained (failed) claim must dedup a retry, not re-grant the claim")
	}
	if item == nil || item.Status != OutgoingSendStatusFailed {
		t.Fatalf("expected retained failed claim, got %#v", item)
	}

	// A released key (provably-not-dispatched path) can be claimed again so a
	// post-re-pair retry sends the message exactly once.
	if err := store.ReleaseOutgoingSendKey("tmp_ambig"); err != nil {
		t.Fatal(err)
	}
	if claimed, _, err := store.ClaimOutgoingSendKey("tmp_ambig", "conv1"); err != nil || !claimed {
		t.Fatalf("post-release re-claim: claimed=%v err=%v", claimed, err)
	}
}

func TestAttachMessageIdempotencyKeysTracksDirectAndReplacedGoogleIDs(t *testing.T) {
	store, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	if err := store.UpsertConversation(&Conversation{ConversationID: "conv-keys", Name: "Sarah", SourcePlatform: "sms"}); err != nil {
		t.Fatal(err)
	}

	// 1. Direct exact Google send promoted to canonical ID.
	if claimed, _, err := store.ClaimOutgoingSendKey("tmp_key_exact", "conv-keys"); err != nil || !claimed {
		t.Fatalf("claim exact: %v %v", claimed, err)
	}
	if _, err := store.ReserveGoogleTmpAlias("wire-exact", "tmp_key_exact", "conv-keys"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RecordOutgoingMessageForWireTmpID(&Message{
		MessageID: "tmp_key_exact", ConversationID: "conv-keys", Body: "ok", IsFromMe: true, TimestampMS: 1000, Status: "OUTGOING_SENDING", SourcePlatform: "sms",
	}, "wire-exact", ""); err != nil {
		t.Fatal(err)
	}
	if err := store.CompleteOutgoingSendKey("tmp_key_exact", "tmp_key_exact", OutgoingSendStatusSent); err != nil {
		t.Fatal(err)
	}
	if _, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-exact-1", ConversationID: "conv-keys", Body: "ok", IsFromMe: true, TimestampMS: 1001, Status: "OUTGOING_DELIVERED", SourcePlatform: "sms",
	}, "wire-exact", true); err != nil {
		t.Fatal(err)
	}

	// 2. Provisional (untagged) Google echo replacing tmp_ placeholder without updating outgoing_send_keys directly.
	if claimed, _, err := store.ClaimOutgoingSendKey("tmp_key_prov", "conv-keys"); err != nil || !claimed {
		t.Fatalf("claim prov: %v %v", claimed, err)
	}
	if _, err := store.RecordOutgoingMessageForWireTmpID(&Message{
		MessageID: "tmp_key_prov", ConversationID: "conv-keys", Body: "ok", IsFromMe: true, TimestampMS: 2000, Status: "OUTGOING_SENDING", SourcePlatform: "sms",
	}, "", ""); err != nil {
		t.Fatal(err)
	}
	if err := store.CompleteOutgoingSendKey("tmp_key_prov", "tmp_key_prov", OutgoingSendStatusSent); err != nil {
		t.Fatal(err)
	}
	if _, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "canon-prov-2", ConversationID: "conv-keys", Body: "ok", IsFromMe: true, TimestampMS: 2005, Status: "OUTGOING_DELIVERED", SourcePlatform: "sms",
	}, "", true); err != nil {
		t.Fatal(err)
	}

	// 3. Internal draft claim must not be exposed.
	if claimed, _, err := store.ClaimOutgoingSendKey("internal/draft/d1", "conv-keys"); err != nil || !claimed {
		t.Fatalf("claim internal draft: %v %v", claimed, err)
	}
	if err := store.RecordOutgoingMessage(&Message{
		MessageID: "tmp_draft_3", ConversationID: "conv-keys", Body: "draft", IsFromMe: true, TimestampMS: 3000, Status: "OUTGOING_SENDING", SourcePlatform: "sms",
	}, ""); err != nil {
		t.Fatal(err)
	}
	if err := store.CompleteOutgoingSendKey("internal/draft/d1", "tmp_draft_3", OutgoingSendStatusSent); err != nil {
		t.Fatal(err)
	}

	msgs, err := store.GetMessagesByConversation("conv-keys", 20)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, m := range msgs {
		got[m.MessageID] = m.IdempotencyKey
	}
	if got["canon-exact-1"] != "tmp_key_exact" {
		t.Fatalf("canon-exact-1 IdempotencyKey = %q, want tmp_key_exact", got["canon-exact-1"])
	}
	if got["canon-prov-2"] != "tmp_key_prov" {
		t.Fatalf("canon-prov-2 IdempotencyKey = %q, want tmp_key_prov", got["canon-prov-2"])
	}
	if got["tmp_draft_3"] != "" {
		t.Fatalf("tmp_draft_3 IdempotencyKey = %q, want empty for internal draft claim", got["tmp_draft_3"])
	}
}
