package db

import (
	"path/filepath"
	"testing"
)

func TestUpdateStoredReactionsEdgeCases(t *testing.T) {
	// Malformed JSON fails cleanly without overwriting.
	if _, changed, err := UpdateStoredReactions("{not-json", "actor-1", "👍"); err == nil || changed {
		t.Fatalf("UpdateStoredReactions(malformed) = (changed=%v, err=%v), want error and changed=false", changed, err)
	}

	// Idempotent re-apply of same actor + emoji is a no-op (changed=false).
	existing := `[{"emoji":"👍","count":2,"actors":["other","actor-1"]}]`
	next, changed, err := UpdateStoredReactions(existing, "actor-1", "👍")
	if err != nil || changed || next != existing {
		t.Fatalf("idempotent re-apply = (%q, %v, %v), want unchanged", next, changed, err)
	}

	// Replacing alias actor on the same emoji strips alias and persists canonical actor.
	withAlias := `[{"emoji":"👍","count":1,"actors":["me"]}]`
	next, changed, err = UpdateStoredReactions(withAlias, "224", "👍", "me")
	if err != nil || !changed {
		t.Fatalf("alias replace = (%q, %v, %v), want changed=true", next, changed, err)
	}
	parsed, err := ParseStoredReactions(next)
	if err != nil || len(parsed) != 1 || parsed[0].Count != 1 || len(parsed[0].Actors) != 1 || parsed[0].Actors[0] != "224" {
		t.Fatalf("parsed after alias replace = %+v, %v", parsed, err)
	}

	// Empty actorID still increments count without appending empty actor.
	next, changed, err = UpdateStoredReactions("", "", "🔥")
	if err != nil || !changed {
		t.Fatalf("empty actor add = (%q, %v, %v)", next, changed, err)
	}
	parsed, err = ParseStoredReactions(next)
	if err != nil || len(parsed) != 1 || parsed[0].Emoji != "🔥" || parsed[0].Count != 1 || len(parsed[0].Actors) != 0 {
		t.Fatalf("parsed empty actor add = %+v, %v", parsed, err)
	}

	// Compacts blank emojis / count <= 0 and sorts deterministically by emoji.
	dirty := `[{"emoji":" ","count":2},{"emoji":"🎉","count":0},{"emoji":"❤️","count":1,"actors":["a"]},{"emoji":"😀","count":1,"actors":["b"]}]`
	next, changed, err = UpdateStoredReactions(dirty, "c", "👍")
	if err != nil || !changed {
		t.Fatalf("compaction add = (%q, %v, %v)", next, changed, err)
	}
	parsed, err = ParseStoredReactions(next)
	if err != nil || len(parsed) != 3 {
		t.Fatalf("compacted len = %d (%+v), err = %v, want 3", len(parsed), parsed, err)
	}
	for i := 1; i < len(parsed); i++ {
		if parsed[i-1].Emoji >= parsed[i].Emoji {
			t.Fatalf("reactions not sorted: %+v", parsed)
		}
	}
}

func TestApplyMessageReactionMissingAndNoOp(t *testing.T) {
	store, err := New(filepath.Join(t.TempDir(), "reactions.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	// Missing message returns changed=false, err=nil.
	if changed, err := store.ApplyMessageReaction("missing-msg", "actor-1", "👍"); err != nil || changed {
		t.Fatalf("ApplyMessageReaction(missing) = (%v, %v), want (false, nil)", changed, err)
	}

	if err := store.UpsertMessage(&Message{
		MessageID:      "msg-1",
		ConversationID: "conv-1",
		Body:           "hello",
		TimestampMS:    1000,
		Reactions:      `[{"emoji":"👍","count":1,"actors":["actor-1"]}]`,
	}); err != nil {
		t.Fatal(err)
	}

	// Re-applying same emoji for same actor is a no-op.
	if changed, err := store.ApplyMessageReaction("msg-1", "actor-1", "👍"); err != nil || changed {
		t.Fatalf("ApplyMessageReaction(noop) = (%v, %v), want (false, nil)", changed, err)
	}

	// Removing non-existent actor reaction is a no-op.
	if changed, err := store.ApplyMessageReaction("msg-1", "actor-2", ""); err != nil || changed {
		t.Fatalf("ApplyMessageReaction(remove missing actor) = (%v, %v), want (false, nil)", changed, err)
	}

	// ApplyMessageReactionAtVersion skips when expectedVersion is stale (including ABA reverts) and applies when current.
	_, version0, found, err := store.GetMessageReactionState("msg-1")
	if err != nil || !found {
		t.Fatalf("GetMessageReactionState = (%v, %v, %v)", version0, found, err)
	}
	if err := store.UpsertMessage(&Message{
		MessageID:      "msg-1",
		ConversationID: "conv-1",
		Body:           "hello",
		TimestampMS:    1000,
		Reactions:      `[{"emoji":"👍","count":1,"actors":["actor-1"]}]`,
	}); err != nil {
		t.Fatal(err)
	}
	if changed, err := store.ApplyMessageReactionAtVersion("msg-1", version0, "actor-1", "❤️"); err != nil || changed {
		t.Fatalf("ApplyMessageReactionAtVersion(stale after ABA upsert) = (%v, %v), want (false, nil)", changed, err)
	}
	_, version1, found, err := store.GetMessageReactionState("msg-1")
	if err != nil || !found || version1 <= version0 {
		t.Fatalf("GetMessageReactionState after upsert = (%d, %v, %v), want > %d", version1, found, err, version0)
	}
	if changed, err := store.ApplyMessageReactionAtVersion("msg-1", version1, "actor-1", "❤️"); err != nil || !changed {
		t.Fatalf("ApplyMessageReactionAtVersion(current) = (%v, %v), want (true, nil)", changed, err)
	}
	_, version2, found, err := store.GetMessageReactionState("msg-1")
	if err != nil || !found || version2 <= version1 {
		t.Fatalf("GetMessageReactionState after apply = (%d, %v, %v), want > %d", version2, found, err, version1)
	}
	if err := store.UpdateMessageReactions("msg-1", `[{"emoji":"🔥","count":1,"actors":["actor-1"]}]`); err != nil {
		t.Fatal(err)
	}
	_, version3, found, err := store.GetMessageReactionState("msg-1")
	if err != nil || !found || version3 <= version2 {
		t.Fatalf("GetMessageReactionState after UpdateMessageReactions = (%d, %v, %v), want > %d", version3, found, err, version2)
	}
	if changed, err := store.ApplyMessageReactionAtVersion("msg-1", version2, "actor-1", "👍"); err != nil || changed {
		t.Fatalf("ApplyMessageReactionAtVersion(stale after UpdateMessageReactions) = (%v, %v), want (false, nil)", changed, err)
	}
	msg, err := store.GetMessageByID("msg-1")
	if err != nil || msg == nil || msg.Reactions != `[{"emoji":"🔥","count":1,"actors":["actor-1"]}]` {
		t.Fatalf("after ApplyMessageReactionAtVersion = (%+v, %v), want 🔥", msg, err)
	}
}
