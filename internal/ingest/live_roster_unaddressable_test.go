package ingest

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"reflect"
	"sort"
	"strings"
	"testing"
	"testing/quick"
	"time"

	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"
	"google.golang.org/protobuf/proto"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
	"github.com/maxghenis/openmessage/internal/v2keys"
)

// The live path used to key every roster entry of a Google conversation
// snapshot and quarantine the whole frame when one had no number (libgm
// delivers these) or one IdentityKey rejects. The snapshot's kind, title and
// roster were then lost. A group v2 first saw through an incoming message
// stayed a direct thread with the sender as its peer, and history (#200)
// skipped every fetched message of it as contradicting that thread. Third
// review of #200, finding F1.

const lrLee = "Lee (no number)"

// lrNumberless is a roster entry the phone sent without a number: libgm
// fills the participant ID and the name, not the number.
func lrNumberless(name string, isMe bool, participantID string) *gmproto.Participant {
	return &gmproto.Participant{
		FullName: name,
		IsMe:     isMe,
		ID:       &gmproto.SmallInfo{ParticipantID: participantID},
	}
}

// lrUnkeyable is a roster entry whose number v2keys rejects (a "+" with no
// digits).
func lrUnkeyable(number string, isMe bool) *gmproto.Participant {
	return &gmproto.Participant{
		FullName: "Unknown",
		IsMe:     isMe,
		ID:       &gmproto.SmallInfo{Number: number},
	}
}

// lrWith returns a copy of conversation with extra roster entries appended.
func lrWith(conversation *gmproto.Conversation, extra ...*gmproto.Participant) *gmproto.Conversation {
	copied := proto.Clone(conversation).(*gmproto.Conversation)
	copied.Participants = append(copied.Participants, extra...)
	return copied
}

// lrParticipantRows renders every participant row, keyed by conversation and
// then identity.
func lrParticipantRows(t *testing.T, h *hwtHarness) map[string]map[string]string {
	t.Helper()
	database := i01OpenInspector(t, h.path)
	defer database.Close()
	rows, err := database.Query(`
		SELECT conversation_id, identity_id, role, display_name, is_active,
		       coalesce(joined_at_ms, -1), coalesce(left_at_ms, -1)
		FROM conversation_participants`)
	if err != nil {
		t.Fatalf("query participants: %v", err)
	}
	defer rows.Close()
	byConversation := make(map[string]map[string]string)
	for rows.Next() {
		var conversationID, identityID, role, name string
		var active bool
		var joined, left int64
		if err := rows.Scan(&conversationID, &identityID, &role, &name, &active, &joined, &left); err != nil {
			t.Fatalf("scan participant: %v", err)
		}
		if byConversation[conversationID] == nil {
			byConversation[conversationID] = make(map[string]string)
		}
		byConversation[conversationID][identityID] = fmt.Sprintf(
			"role=%s name=%q active=%v joined=%d left=%d", role, name, active, joined, left,
		)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("participant rows: %v", err)
	}
	return byConversation
}

func lrIdentityID(number string) string {
	key, err := v2keys.IdentityKey(i01AccountID, "google", number)
	if err != nil {
		panic(err)
	}
	return v2keys.DeriveID("identity", i01AccountID, key.Kind+"\x1f"+key.Canonical)
}

// lrSendRef is the ref the dispatcher would pass for a send to remoteID,
// built from what ingest stored (messaging.conversationRef): the thread's
// kind, its active peers and the account's own identities.
func lrSendRef(t *testing.T, h *hwtHarness, remoteID string) bridge.ConversationRef {
	t.Helper()
	conversation := h.conversation(t, remoteID)
	peers, err := h.store.ListConversationPeerIdentities(i01AccountID, conversation.ConversationID)
	if err != nil {
		t.Fatalf("ListConversationPeerIdentities(%q): %v", conversation.ConversationID, err)
	}
	self, err := h.store.ListSelfIdentities(i01AccountID)
	if err != nil {
		t.Fatalf("ListSelfIdentities: %v", err)
	}
	refs := func(identities []sqlite.Identity) []bridge.IdentityRef {
		out := make([]bridge.IdentityRef, 0, len(identities))
		for _, identity := range identities {
			out = append(out, bridge.IdentityRef{
				Kind:      string(identity.Kind),
				Canonical: identity.CanonicalValue,
				IsSelf:    identity.IsSelf,
			})
		}
		return out
	}
	return bridge.ConversationRef{
		RemoteID: conversation.RemoteConversationID,
		Kind:     string(conversation.Kind),
		Peers:    refs(peers),
		Self:     refs(self),
	}
}

// The reviewer's scenario. Karl's message is the first v2 sees of the group,
// so v2 stores a direct thread with Karl as its peer. The group's live
// snapshot lists a member with no number. It must correct that thread to
// the group, with every member that has a number, instead of being
// quarantined. History for the thread then imports: the frame fetched
// before the correction once it is fetched again, and new frames at once.
func TestLiveGroupSnapshotWithANumberlessMemberCorrectsAMessageMintedThread(t *testing.T) {
	h := newHWTHarness(t, false)
	h.liveMessage(t, hwtMessage{id: "lr-g-0", conversation: "lr-g", body: "first", from: hwtKarl, at: hwtStart.Add(-3 * time.Hour)}.proto())
	h.pump(t)
	minted := h.conversation(t, "lr-g")
	if minted.Kind != "direct" {
		t.Fatalf("fixture: message-minted thread kind = %q, want direct", minted.Kind)
	}
	if got := h.peers(t, minted.ConversationID); !reflect.DeepEqual(got, []string{hwtKarl}) {
		t.Fatalf("fixture: message-minted thread peers = %v, want Karl", got)
	}

	group := lrWith(hwtConversation("lr-g", "Weekend", true, hwtKarl, hwtShoshana), lrNumberless(lrLee, false, "7"))

	// Fetched before the live snapshot lands: the thread is still direct, so
	// history skips the frame (#200's stale-binding rule).
	early := h.historyMessage(t, group, hwtMessage{id: "lr-g-1", conversation: "lr-g", body: "fetched early", from: hwtShoshana, at: hwtStart.Add(-2 * time.Hour)}.proto())
	h.pump(t)
	if counts := h.counts(); counts.HistoryImported != 0 || counts.HistorySkipped != 2 {
		t.Fatalf("counters before the correction = %+v, want the frame skipped", counts)
	}

	h.liveConversation(t, group)
	h.pump(t)
	counts := h.counts()
	if counts.Quarantined != 0 {
		t.Fatalf("quarantined = %d, want the snapshot applied", counts.Quarantined)
	}
	if counts.RemoteRebinds != 0 {
		t.Fatalf("remote_rebinds = %d, want the thread corrected in place", counts.RemoteRebinds)
	}
	corrected := h.conversation(t, "lr-g")
	if corrected.ConversationID != minted.ConversationID {
		t.Fatalf("lr-g moved from %s to %s, want the same thread corrected", minted.ConversationID, corrected.ConversationID)
	}
	if corrected.Kind != "group" || corrected.Title != "Weekend" {
		t.Fatalf("thread = kind %q title %q, want group Weekend", corrected.Kind, corrected.Title)
	}
	if got := h.peers(t, corrected.ConversationID); !reflect.DeepEqual(got, []string{hwtKarl, hwtShoshana}) {
		t.Fatalf("peers = %v, want Karl and Shoshana", got)
	}
	if got := h.message(t, "lr-g", "lr-g-0").Body; got != "first" {
		t.Fatalf("Karl's message body = %q, want it still in the thread", got)
	}

	// The early frame, fetched again, now imports; so does a new one.
	early.ReceivedAt = h.tick()
	h.appendHistory(t, early)
	h.historyMessage(t, group, hwtMessage{id: "lr-g-2", conversation: "lr-g", body: "fetched later", at: hwtStart.Add(-time.Hour)}.proto())
	h.pump(t)
	counts = h.counts()
	if counts.HistoryImported != 2 {
		t.Fatalf("history_imported = %d, want both fetched messages (counters %+v)", counts.HistoryImported, counts)
	}
	for id, body := range map[string]string{"lr-g-1": "fetched early", "lr-g-2": "fetched later"} {
		message := h.message(t, "lr-g", id)
		if message.Body != body || message.ConversationID != corrected.ConversationID {
			t.Fatalf("%s = %q in %s, want %q in the group", id, message.Body, message.ConversationID, body)
		}
	}
	if counts.Quarantined != 0 {
		t.Fatalf("quarantined = %d after history", counts.Quarantined)
	}
}

// The shape seen on the live inbox (4 of 3,810 snapshots, 2026-08-08 to
// 2026-10-09): a 1:1 thread whose snapshot lists the account itself five
// times, four of them without a number. It must apply exactly as the same
// snapshot without those four entries does.
func TestLiveSnapshotListingSelfWithoutANumberAppliesLikeTheCleanOne(t *testing.T) {
	clean := hwtConversation("lr-obs", "Ada Lovelace", false, hwtAda)
	observed := &gmproto.Conversation{
		ConversationID: "lr-obs",
		Name:           "Ada Lovelace",
		Participants: []*gmproto.Participant{
			lrNumberless(hwtNames[hwtSelf], true, "1234"),
			lrNumberless(hwtNames[hwtSelf], true, "1"),
			lrNumberless(hwtNames[hwtSelf], true, "5678"),
			hwtParticipant(hwtSelf),
			lrNumberless(hwtNames[hwtSelf], true, "1"),
			hwtParticipant(hwtAda),
		},
	}
	run := func(snapshot *gmproto.Conversation) *hwtHarness {
		h := newHWTHarness(t, false)
		h.liveConversation(t, hwtConversation("lr-obs", "Ada", false, hwtAda))
		h.liveMessage(t, hwtMessage{id: "lr-obs-0", conversation: "lr-obs", body: "hi", from: hwtAda, at: hwtStart.Add(-time.Hour)}.proto())
		h.liveConversation(t, snapshot)
		h.pump(t)
		return h
	}
	want, got := run(clean), run(observed)
	if counts := got.counts(); counts.Quarantined != 0 {
		t.Fatalf("quarantined = %d, want the observed snapshot applied", counts.Quarantined)
	}
	if title := got.conversation(t, "lr-obs").Title; title != "Ada Lovelace" {
		t.Fatalf("title = %q, want the snapshot's", title)
	}
	for _, table := range []string{"conversations", "conversation_participants", "identities", "messages"} {
		order := map[string]string{
			"conversations":             "conversation_id",
			"conversation_participants": "conversation_id, identity_id",
			"identities":                "identity_id",
			"messages":                  "message_id",
		}[table]
		query := "SELECT * FROM " + table + " ORDER BY " + order
		if a, b := want.rows(t, query), got.rows(t, query); !sameRows(a, b) {
			t.Fatalf("%s differs from the clean snapshot's:\n clean    %v\n observed %v", table, a, b)
		}
	}
}

// A stored member the snapshot doesn't name stays when it may be one of the
// entries the snapshot left out: any member when a left-out entry isn't
// flagged as the account, only the account's own rows when every left-out
// entry is. A complete snapshot still replaces the roster.
func TestLiveSnapshotWithUnaddressableEntriesKeepsTheMembersTheyMayBe(t *testing.T) {
	t.Run("1:1 whose peer has no number keeps its peer", func(t *testing.T) {
		h := newHWTHarness(t, false)
		h.liveConversation(t, hwtConversation("lr-d", "Ada", false, hwtAda))
		h.pump(t)
		thread := h.conversation(t, "lr-d")

		h.liveConversation(t, &gmproto.Conversation{
			ConversationID: "lr-d",
			Name:           "Ada L.",
			Participants:   []*gmproto.Participant{hwtParticipant(hwtSelf), lrNumberless("Ada L.", false, "9")},
		})
		h.pump(t)
		if counts := h.counts(); counts.Quarantined != 0 || counts.RemoteRebinds != 0 {
			t.Fatalf("counters = %+v, want the snapshot applied in place", counts)
		}
		after := h.conversation(t, "lr-d")
		if after.ConversationID != thread.ConversationID || after.Title != "Ada L." {
			t.Fatalf("thread = %s %q, want %s retitled", after.ConversationID, after.Title, thread.ConversationID)
		}
		if got := h.peers(t, after.ConversationID); !reflect.DeepEqual(got, []string{hwtAda}) {
			t.Fatalf("peers = %v, want Ada kept", got)
		}
	})

	t.Run("group keeps an unnamed member until a complete snapshot", func(t *testing.T) {
		h := newHWTHarness(t, false)
		h.liveConversation(t, hwtConversation("lr-fam", "Family", true, hwtKarl, hwtShoshana, hwtBea))
		h.pump(t)
		family := h.conversation(t, "lr-fam").ConversationID

		renamed := hwtConversation("lr-fam", "Family", true, hwtKarl, hwtShoshana)
		renamed.Participants[1].FullName = "Karl K."
		h.liveConversation(t, lrWith(renamed, lrUnkeyable("+", false), lrNumberless(lrLee, false, "7")))
		h.pump(t)
		if got := h.peers(t, family); !reflect.DeepEqual(got, []string{hwtKarl, hwtBea, hwtShoshana}) {
			t.Fatalf("peers after an incomplete snapshot = %v, want Bea kept", got)
		}
		rows := lrParticipantRows(t, h)[family]
		if row := rows[lrIdentityID(hwtKarl)]; !strings.Contains(row, `name="Karl K."`) {
			t.Fatalf("Karl's row = %s, want the snapshot's name", row)
		}

		h.liveConversation(t, hwtConversation("lr-fam", "Family", true, hwtKarl, hwtShoshana))
		h.pump(t)
		if got := h.peers(t, family); !reflect.DeepEqual(got, []string{hwtKarl, hwtShoshana}) {
			t.Fatalf("peers after a complete snapshot = %v, want Bea removed", got)
		}
		if counts := h.counts(); counts.Quarantined != 0 {
			t.Fatalf("quarantined = %d", counts.Quarantined)
		}
	})

	t.Run("left-out entries flagged as the account say nothing about peers", func(t *testing.T) {
		h := newHWTHarness(t, false)
		h.liveConversation(t, hwtConversation("lr-club", "Club", true, hwtKarl, hwtShoshana, hwtBea))
		h.pump(t)
		club := h.conversation(t, "lr-club").ConversationID

		h.liveConversation(t, lrWith(
			hwtConversation("lr-club", "Club", true, hwtKarl, hwtShoshana),
			lrNumberless(hwtNames[hwtSelf], true, "1234"),
			lrNumberless(hwtNames[hwtSelf], true, "1"),
		))
		h.pump(t)
		if got := h.peers(t, club); !reflect.DeepEqual(got, []string{hwtKarl, hwtShoshana}) {
			t.Fatalf("peers = %v, want Bea removed: only the account's entries were left out", got)
		}
		if _, ok := lrParticipantRows(t, h)[club][lrIdentityID(hwtSelf)]; !ok {
			t.Fatalf("the account's own row is gone, want it kept")
		}
	})

	t.Run("the account's own row stays when its only entry has no number", func(t *testing.T) {
		h := newHWTHarness(t, false)
		h.liveConversation(t, hwtConversation("lr-s", "Ada", false, hwtAda))
		h.pump(t)
		thread := h.conversation(t, "lr-s").ConversationID

		h.liveConversation(t, &gmproto.Conversation{
			ConversationID: "lr-s",
			Name:           "Ada",
			Participants:   []*gmproto.Participant{lrNumberless(hwtNames[hwtSelf], true, "1"), hwtParticipant(hwtAda)},
		})
		h.pump(t)
		rows := lrParticipantRows(t, h)[thread]
		if _, ok := rows[lrIdentityID(hwtSelf)]; !ok || len(rows) != 2 {
			t.Fatalf("roster = %v, want the account and Ada", rows)
		}
	})

	t.Run("incomplete group snapshot does not displace message-minted thread or pollute its roster", func(t *testing.T) {
		h := newHWTHarness(t, false)
		// Alice's first message mints a direct thread bound to lr-g1.
		h.liveMessage(t, hwtMessage{id: "m-alice-1", conversation: "lr-g1", body: "hi", from: hwtAda, at: hwtStart.Add(-time.Hour)}.proto())
		h.pump(t)
		minted := h.conversation(t, "lr-g1")

		// Next group snapshot lists Alice without a number alongside addressable Karl.
		// Because Alice is unaddressable and Karl has no overlap with {Ada}, the
		// incomplete snapshot must neither displace the thread nor add unconfirmed
		// Karl to its roster.
		h.liveConversation(t, lrWith(
			hwtConversation("lr-g1", "Alice & Karl", true, hwtKarl),
			lrNumberless("Ada", false, "9"),
		))
		h.pump(t)
		if counts := h.counts(); counts.Quarantined != 0 || counts.RemoteRebinds != 0 {
			t.Fatalf("counters = %+v, want 0 quarantined and 0 rebinds", counts)
		}
		after := h.conversation(t, "lr-g1")
		if after.ConversationID != minted.ConversationID {
			t.Fatalf("thread = %s, want %s kept without displacement", after.ConversationID, minted.ConversationID)
		}
		if got := h.peers(t, after.ConversationID); !reflect.DeepEqual(got, []string{hwtAda}) {
			t.Fatalf("peers after disjoint incomplete snapshot = %v, want only Ada until confirmed", got)
		}

		// Once a complete snapshot arrives naming both Ada and Karl, the overlap on
		// Ada confirms the thread, updates it to group, and fills in the full roster.
		h.liveConversation(t, hwtConversation("lr-g1", "Alice & Karl", true, hwtAda, hwtKarl))
		h.pump(t)
		confirmed := h.conversation(t, "lr-g1")
		if confirmed.ConversationID != minted.ConversationID || confirmed.Kind != "group" {
			t.Fatalf("confirmed thread = %s (%s), want %s (group)", confirmed.ConversationID, confirmed.Kind, minted.ConversationID)
		}
		if got := h.peers(t, confirmed.ConversationID); !reflect.DeepEqual(got, []string{hwtKarl, hwtAda}) {
			t.Fatalf("peers after complete snapshot = %v, want Karl and Ada", got)
		}
	})

	t.Run("phone-restore wire reuse with incomplete group snapshot blocks wrong-group send and displaces on complete snapshot", func(t *testing.T) {
		h := newHWTHarness(t, false)
		// Existing group {Karl, Shoshana} bound to wire lr-reused.
		h.liveConversation(t, hwtConversation("lr-reused", "Karl & Shoshana", true, hwtKarl, hwtShoshana))
		h.liveMessage(t, hwtMessage{id: "m-old-1", conversation: "lr-reused", body: "old group", from: hwtKarl, at: hwtStart.Add(-2 * time.Hour)}.proto())
		h.pump(t)
		oldGroup := h.conversation(t, "lr-reused")

		// Phone restore reuses wire lr-reused for {Ada, Bea}, first arriving with Bea numberless.
		incomplete := lrWith(
			hwtConversation("lr-reused", "Ada & Bea", true, hwtAda),
			lrNumberless("Bea", false, "8"),
		)
		h.liveConversation(t, incomplete)
		h.pump(t)
		if counts := h.counts(); counts.Quarantined != 0 || counts.RemoteRebinds != 0 {
			t.Fatalf("counters = %+v, want 0 quarantined and 0 rebinds", counts)
		}
		// Must not add Ada into {Karl, Shoshana}'s roster.
		if got := h.peers(t, oldGroup.ConversationID); !reflect.DeepEqual(got, []string{hwtKarl, hwtShoshana}) {
			t.Fatalf("old group peers after disjoint incomplete snapshot = %v, want {Karl, Shoshana} untouched", got)
		}
		// The send ref comes from what ingest stored after the incomplete
		// snapshot, and the phone's lookup at send time returns that same
		// incomplete snapshot: the check must contradict and block the send.
		if check := CheckGoogleSendTarget(i01AccountID, lrSendRef(t, h, "lr-reused"), incomplete); !check.Contradicts {
			t.Fatalf("CheckGoogleSendTarget = %+v, want Contradicts=true to prevent wrong-group send", check)
		}

		// Later complete {Ada, Bea} snapshot cleanly displaces {Karl, Shoshana} without mixing histories.
		h.liveConversation(t, hwtConversation("lr-reused", "Ada & Bea", true, hwtAda, hwtBea))
		h.pump(t)
		newGroup := h.conversation(t, "lr-reused")
		if newGroup.ConversationID == oldGroup.ConversationID {
			t.Fatalf("complete {Ada, Bea} snapshot failed to displace old {Karl, Shoshana} group %s", oldGroup.ConversationID)
		}
		if got := h.peers(t, oldGroup.ConversationID); !reflect.DeepEqual(got, []string{hwtKarl, hwtShoshana}) {
			t.Fatalf("displaced old group peers = %v, want {Karl, Shoshana}", got)
		}
		if got := h.peers(t, newGroup.ConversationID); !reflect.DeepEqual(got, []string{hwtBea, hwtAda}) {
			t.Fatalf("new group peers = %v, want {Bea, Ada}", got)
		}
		if _, err := h.messages.GetMessageByRemote(context.Background(), i01AccountID, oldGroup.ConversationID, "m-old-1"); err != nil {
			t.Fatalf("m-old-1 not in the displaced old group %s: %v", oldGroup.ConversationID, err)
		}
		if _, err := h.messages.GetMessageByRemote(context.Background(), i01AccountID, newGroup.ConversationID, "m-old-1"); !errors.Is(err, sqlite.ErrNotFound) {
			t.Fatalf("GetMessageByRemote(new group, m-old-1) error = %v, want ErrNotFound", err)
		}
	})

	t.Run("reverse arrival order: complete subset group does not steal incomplete superset group", func(t *testing.T) {
		h := newHWTHarness(t, false)
		// First: {Karl, Shoshana, Lee} arrives on lr-superset with Lee numberless,
		// so its stored peers look like {Karl, Shoshana} but roster_incomplete is persisted.
		h.liveConversation(t, lrWith(
			hwtConversation("lr-superset", "Karl, Shoshana & Lee", true, hwtKarl, hwtShoshana),
			lrNumberless(lrLee, false, "7"),
		))
		h.pump(t)
		superset := h.conversation(t, "lr-superset")
		if !sqlite.ConversationRosterIncomplete(superset.MetadataJSON) {
			t.Fatalf("superset metadata = %q, want roster_incomplete=true", superset.MetadataJSON)
		}

		// Second: a complete {Karl, Shoshana} snapshot arrives on a different unbound wire lr-subset.
		// It must NOT take over lr-superset's row.
		h.liveConversation(t, hwtConversation("lr-subset", "Karl & Shoshana", true, hwtKarl, hwtShoshana))
		h.pump(t)
		if counts := h.counts(); counts.Quarantined != 0 || counts.RemoteRebinds != 0 {
			t.Fatalf("counters = %+v, want 0 quarantined and 0 rebinds", counts)
		}
		subset := h.conversation(t, "lr-subset")
		if subset.ConversationID == superset.ConversationID {
			t.Fatalf("complete subset group stole incomplete superset conversation %s", superset.ConversationID)
		}
		if got := h.conversation(t, "lr-superset").ConversationID; got != superset.ConversationID {
			t.Fatalf("superset binding displaced: got %s, want %s", got, superset.ConversationID)
		}

		// Third: once a complete {Karl, Shoshana, Ada} snapshot arrives on lr-superset,
		// roster_incomplete is cleared.
		h.liveConversation(t, hwtConversation("lr-superset", "Karl, Shoshana & Ada", true, hwtKarl, hwtShoshana, hwtAda))
		h.pump(t)
		completed := h.conversation(t, "lr-superset")
		if sqlite.ConversationRosterIncomplete(completed.MetadataJSON) {
			t.Fatalf("completed metadata = %q, want roster_incomplete cleared", completed.MetadataJSON)
		}
	})

	t.Run("unbound wire with incomplete peer roster does not claim another group matching visible subset", func(t *testing.T) {
		h := newHWTHarness(t, false)
		// Existing group thread holds {Karl, Shoshana}.
		h.liveConversation(t, hwtConversation("lr-existing", "Karl & Shoshana", true, hwtKarl, hwtShoshana))
		h.pump(t)
		existing := h.conversation(t, "lr-existing")

		// Unbound wire lr-new arrives as a group with {Karl, Shoshana, unaddressable Lee}.
		// It must mint its own conversation instead of stealing lr-existing's row.
		h.liveConversation(t, lrWith(
			hwtConversation("lr-new", "Karl, Shoshana & Lee", true, hwtKarl, hwtShoshana),
			lrNumberless(lrLee, false, "7"),
		))
		h.pump(t)
		if counts := h.counts(); counts.Quarantined != 0 || counts.RemoteRebinds != 0 {
			t.Fatalf("counters = %+v, want 0 quarantined and 0 rebinds", counts)
		}
		newConv := h.conversation(t, "lr-new")
		if newConv.ConversationID == existing.ConversationID {
			t.Fatalf("unbound incomplete group snapshot stole existing conversation %s", existing.ConversationID)
		}
		stillExisting := h.conversation(t, "lr-existing")
		if stillExisting.ConversationID != existing.ConversationID {
			t.Fatalf("existing binding displaced: got %s, want %s", stillExisting.ConversationID, existing.ConversationID)
		}
	})

	t.Run("incomplete snapshot naming no addressable peer cannot change a thread's kind", func(t *testing.T) {
		h := newHWTHarness(t, false)
		h.liveConversation(t, hwtConversation("lr-k", "Ada", false, hwtAda))
		h.pump(t)
		thread := h.conversation(t, "lr-k")

		// A phone restore reuses lr-k for a group whose other members all
		// arrive without a number: nothing in the snapshot confirms the
		// binding, so the 1:1 must stay a 1:1 and the send check must refuse.
		incomplete := &gmproto.Conversation{
			ConversationID: "lr-k",
			Name:           "Strangers",
			IsGroupChat:    true,
			Participants: []*gmproto.Participant{
				hwtParticipant(hwtSelf),
				lrNumberless("X", false, "5"),
				lrNumberless("Y", false, "6"),
			},
		}
		h.liveConversation(t, incomplete)
		h.pump(t)
		if counts := h.counts(); counts.Quarantined != 0 || counts.RemoteRebinds != 0 {
			t.Fatalf("counters = %+v, want 0 quarantined and 0 rebinds", counts)
		}
		after := h.conversation(t, "lr-k")
		if after.ConversationID != thread.ConversationID || after.Kind != "direct" || after.Title != thread.Title {
			t.Fatalf("thread = %s %s %q, want %s direct %q unchanged",
				after.ConversationID, after.Kind, after.Title, thread.ConversationID, thread.Title)
		}
		if sqlite.ConversationRosterIncomplete(after.MetadataJSON) {
			t.Fatalf("metadata = %q, want no roster_incomplete marker on the held thread", after.MetadataJSON)
		}
		if got := h.peers(t, after.ConversationID); !reflect.DeepEqual(got, []string{hwtAda}) {
			t.Fatalf("peers = %v, want only Ada", got)
		}
		if check := CheckGoogleSendTarget(i01AccountID, lrSendRef(t, h, "lr-k"), incomplete); !check.Contradicts {
			t.Fatalf("CheckGoogleSendTarget = %+v, want Contradicts=true so the send does not reach the reused wire", check)
		}
	})

	t.Run("incomplete group snapshot naming no addressable peer leaves a bound group untouched", func(t *testing.T) {
		h := newHWTHarness(t, false)
		h.liveConversation(t, hwtConversation("lr-kg", "Karl & Shoshana", true, hwtKarl, hwtShoshana))
		h.pump(t)
		before := h.conversation(t, "lr-kg")

		h.liveConversation(t, &gmproto.Conversation{
			ConversationID: "lr-kg",
			Name:           "Strangers",
			IsGroupChat:    true,
			Participants: []*gmproto.Participant{
				hwtParticipant(hwtSelf),
				lrNumberless("X", false, "5"),
				lrNumberless("Y", false, "6"),
			},
		})
		h.pump(t)
		if counts := h.counts(); counts.Quarantined != 0 || counts.RemoteRebinds != 0 {
			t.Fatalf("counters = %+v, want 0 quarantined and 0 rebinds", counts)
		}
		after := h.conversation(t, "lr-kg")
		if after.ConversationID != before.ConversationID || after.Kind != "group" || after.Title != before.Title ||
			after.MetadataJSON != before.MetadataJSON {
			t.Fatalf("thread = %s %s %q %s, want %s group %q %s unchanged",
				after.ConversationID, after.Kind, after.Title, after.MetadataJSON,
				before.ConversationID, before.Title, before.MetadataJSON)
		}
		if got := h.peers(t, after.ConversationID); !reflect.DeepEqual(got, []string{hwtKarl, hwtShoshana}) {
			t.Fatalf("peers = %v, want Karl and Shoshana", got)
		}
	})

	t.Run("incomplete direct snapshot naming no addressable peer cannot turn a group direct", func(t *testing.T) {
		h := newHWTHarness(t, false)
		h.liveConversation(t, hwtConversation("lr-kd", "Karl & Shoshana", true, hwtKarl, hwtShoshana))
		h.liveMessage(t, hwtMessage{id: "lr-kd-0", conversation: "lr-kd", body: "group message", from: hwtKarl, at: hwtStart.Add(-2 * time.Hour)}.proto())
		h.pump(t)
		group := h.conversation(t, "lr-kd")

		// A phone restore reuses lr-kd for a 1:1 whose peer arrives without a
		// number: nothing in the snapshot confirms the binding, so the group
		// must stay a group with its peers and the send check must refuse.
		// Applied, the row would turn direct and keep Karl and Shoshana (a
		// left-out entry may be either), and the check would see direct
		// against direct with no keyable remote peer and let the send through.
		incomplete := &gmproto.Conversation{
			ConversationID: "lr-kd",
			Name:           "Stranger",
			Participants: []*gmproto.Participant{
				hwtParticipant(hwtSelf),
				lrNumberless("Stranger", false, "5"),
			},
		}
		h.liveConversation(t, incomplete)
		h.pump(t)
		if counts := h.counts(); counts.Quarantined != 0 || counts.RemoteRebinds != 0 {
			t.Fatalf("counters = %+v, want 0 quarantined and 0 rebinds", counts)
		}
		after := h.conversation(t, "lr-kd")
		if after.ConversationID != group.ConversationID || after.Kind != sqlite.ConversationKindGroup ||
			after.Title != group.Title || after.MetadataJSON != group.MetadataJSON {
			t.Fatalf("thread = %s %s %q %s, want %s group %q %s unchanged",
				after.ConversationID, after.Kind, after.Title, after.MetadataJSON,
				group.ConversationID, group.Title, group.MetadataJSON)
		}
		if got := h.peers(t, after.ConversationID); !reflect.DeepEqual(got, []string{hwtKarl, hwtShoshana}) {
			t.Fatalf("peers = %v, want Karl and Shoshana", got)
		}
		if check := CheckGoogleSendTarget(i01AccountID, lrSendRef(t, h, "lr-kd"), incomplete); !check.Contradicts {
			t.Fatalf("CheckGoogleSendTarget = %+v, want Contradicts=true so the send does not reach the reused wire", check)
		}

		// A complete 1:1 snapshot naming Ada still moves the wire: Ada gets
		// a direct thread of her own, and the group keeps its peers and its
		// message.
		h.liveConversation(t, hwtConversation("lr-kd", "Ada", false, hwtAda))
		h.pump(t)
		direct := h.conversation(t, "lr-kd")
		if direct.ConversationID == group.ConversationID {
			t.Fatalf("complete direct snapshot took over the group %s (now %s)", group.ConversationID, direct.Kind)
		}
		if counts := h.counts(); counts.Quarantined != 0 || counts.RemoteRebinds != 1 {
			t.Fatalf("counters = %+v, want 0 quarantined and the binding moved once", counts)
		}
		if direct.Kind != sqlite.ConversationKindDirect {
			t.Fatalf("lr-kd kind = %q, want direct", direct.Kind)
		}
		if got := h.peers(t, direct.ConversationID); !reflect.DeepEqual(got, []string{hwtAda}) {
			t.Fatalf("direct peers = %v, want only Ada", got)
		}
		old, err := h.store.GetConversation(group.ConversationID)
		if err != nil {
			t.Fatalf("GetConversation(%q): %v", group.ConversationID, err)
		}
		if old.Kind != sqlite.ConversationKindGroup || old.Title != group.Title {
			t.Fatalf("displaced group = %s %q, want group %q", old.Kind, old.Title, group.Title)
		}
		if got := h.peers(t, old.ConversationID); !reflect.DeepEqual(got, []string{hwtKarl, hwtShoshana}) {
			t.Fatalf("displaced group peers = %v, want Karl and Shoshana", got)
		}
		if _, err := h.messages.GetMessageByRemote(context.Background(), i01AccountID, old.ConversationID, "lr-kd-0"); err != nil {
			t.Fatalf("lr-kd-0 not in the displaced group %s: %v", old.ConversationID, err)
		}
	})

	t.Run("an entry flagged as the account elsewhere in the snapshot cannot prove overlap", func(t *testing.T) {
		h := newHWTHarness(t, false)
		// Ada's number is stored as an ordinary member (is_self=0) of the
		// old group; no frame has flagged it as the account yet.
		h.liveConversation(t, hwtConversation("lr-dup", "Old", true, hwtKarl, hwtShoshana, hwtAda))
		h.pump(t)
		old := h.conversation(t, "lr-dup")
		if got := h.peers(t, old.ConversationID); !reflect.DeepEqual(got, []string{hwtKarl, hwtAda, hwtShoshana}) {
			t.Fatalf("fixture: peers = %v, want Karl, Ada and Shoshana", got)
		}

		// The reused wire's incomplete snapshot lists Ada's number twice,
		// once flagged as the account. The fold makes that entry the account,
		// so its unflagged copy must not count as a shared member: the only
		// other addressable member, Bea, shares nothing with the old group.
		h.liveConversation(t, &gmproto.Conversation{
			ConversationID: "lr-dup",
			Name:           "New",
			IsGroupChat:    true,
			Participants: []*gmproto.Participant{
				hwtParticipant(hwtSelf),
				{FullName: "Ada", IsMe: true, ID: &gmproto.SmallInfo{Number: hwtAda}},
				{FullName: "Ada", ID: &gmproto.SmallInfo{Number: hwtAda}},
				hwtParticipant(hwtBea),
				lrNumberless(lrLee, false, "7"),
			},
		})
		h.pump(t)
		if counts := h.counts(); counts.Quarantined != 0 || counts.RemoteRebinds != 0 {
			t.Fatalf("counters = %+v, want 0 quarantined and 0 rebinds", counts)
		}
		after := h.conversation(t, "lr-dup")
		if after.ConversationID != old.ConversationID || after.Title != "Old" {
			t.Fatalf("thread = %s %q, want %s \"Old\" held", after.ConversationID, after.Title, old.ConversationID)
		}
		if got := h.peers(t, after.ConversationID); !reflect.DeepEqual(got, []string{hwtKarl, hwtAda, hwtShoshana}) {
			t.Fatalf("peers = %v, want Karl, Ada and Shoshana unchanged (Bea not added)", got)
		}
	})

	t.Run("a complete snapshot that fails before its roster keeps the marker", func(t *testing.T) {
		h := newHWTHarness(t, false)
		h.liveConversation(t, lrWith(
			hwtConversation("lr-sup", "Karl, Shoshana & Lee", true, hwtKarl, hwtShoshana),
			lrNumberless(lrLee, false, "7"),
		))
		h.pump(t)
		superset := h.conversation(t, "lr-sup")
		if !sqlite.ConversationRosterIncomplete(superset.MetadataJSON) {
			t.Fatalf("fixture: metadata = %q, want roster_incomplete", superset.MetadataJSON)
		}

		// The complete snapshot fails after its row write and before its
		// roster write. The stored roster is still the partial {Karl,
		// Shoshana}, so the row must still say so.
		fired := failOnce(h, "conversation-upserted", errors.New("injected failure before the roster write"))
		complete := hwtConversation("lr-sup", "Karl, Shoshana & Ada", true, hwtKarl, hwtShoshana, hwtAda)
		h.liveConversation(t, complete)
		h.pump(t)
		if *fired != 1 {
			t.Fatalf("fault fired %d times, want 1", *fired)
		}
		if counts := h.counts(); counts.Quarantined != 1 || counts.RemoteRebinds != 0 {
			t.Fatalf("counters = %+v, want the failed frame quarantined and 0 rebinds", counts)
		}
		failed := h.conversation(t, "lr-sup")
		if failed.ConversationID != superset.ConversationID {
			t.Fatalf("lr-sup = %s, want %s", failed.ConversationID, superset.ConversationID)
		}
		if got := h.peers(t, failed.ConversationID); !reflect.DeepEqual(got, []string{hwtKarl, hwtShoshana}) {
			t.Fatalf("peers after the failed roster write = %v, want the old {Karl, Shoshana}", got)
		}
		if !sqlite.ConversationRosterIncomplete(failed.MetadataJSON) {
			t.Fatalf("metadata after the failed roster write = %q, want roster_incomplete kept with the old partial roster", failed.MetadataJSON)
		}

		// A complete {Karl, Shoshana} snapshot on another unbound wire must
		// still get its own thread, not the partial row.
		h.liveConversation(t, hwtConversation("lr-sub", "Karl & Shoshana", true, hwtKarl, hwtShoshana))
		h.pump(t)
		if counts := h.counts(); counts.Quarantined != 1 || counts.RemoteRebinds != 0 {
			t.Fatalf("counters = %+v, want no new quarantine and 0 rebinds", counts)
		}
		if got := h.conversation(t, "lr-sub").ConversationID; got == superset.ConversationID {
			t.Fatalf("complete subset snapshot claimed the partial row %s", superset.ConversationID)
		}
		if got := h.conversation(t, "lr-sup").ConversationID; got != superset.ConversationID {
			t.Fatalf("lr-sup binding displaced: got %s, want %s", got, superset.ConversationID)
		}

		// The next complete snapshot writes the roster and clears the marker.
		h.liveConversation(t, complete)
		h.pump(t)
		completed := h.conversation(t, "lr-sup")
		if completed.ConversationID != superset.ConversationID {
			t.Fatalf("lr-sup = %s, want %s", completed.ConversationID, superset.ConversationID)
		}
		if sqlite.ConversationRosterIncomplete(completed.MetadataJSON) {
			t.Fatalf("metadata after the complete roster = %q, want roster_incomplete cleared", completed.MetadataJSON)
		}
		if got := h.peers(t, completed.ConversationID); !reflect.DeepEqual(got, []string{hwtKarl, hwtAda, hwtShoshana}) {
			t.Fatalf("peers after the complete roster = %v, want Karl, Ada and Shoshana", got)
		}
	})

	t.Run("a stored JSON null metadata takes the marker instead of quarantining", func(t *testing.T) {
		h := newHWTHarness(t, false)
		h.liveConversation(t, hwtConversation("lr-null", "Karl & Shoshana", true, hwtKarl, hwtShoshana))
		h.pump(t)
		group := h.conversation(t, "lr-null")
		// The column's json_valid check accepts null, though no writer
		// emits it today.
		h.exec(t, `UPDATE conversations SET metadata_json = 'null' WHERE conversation_id = ?`, group.ConversationID)

		h.liveConversation(t, lrWith(
			hwtConversation("lr-null", "Karl, Shoshana & Lee", true, hwtKarl, hwtShoshana),
			lrNumberless(lrLee, false, "7"),
		))
		h.pump(t)
		if counts := h.counts(); counts.Quarantined != 0 {
			t.Fatalf("counters = %+v, want 0 quarantined", counts)
		}
		after := h.conversation(t, "lr-null")
		if after.Title != "Karl, Shoshana & Lee" || !sqlite.ConversationRosterIncomplete(after.MetadataJSON) {
			t.Fatalf("thread = %q %q, want the snapshot's title with roster_incomplete", after.Title, after.MetadataJSON)
		}
		if got := h.peers(t, after.ConversationID); !reflect.DeepEqual(got, []string{hwtKarl, hwtShoshana}) {
			t.Fatalf("peers = %v, want Karl and Shoshana", got)
		}
	})

	t.Run("history-first incomplete group is not claimed by a complete subset", func(t *testing.T) {
		h := newHWTHarness(t, false)
		// After a re-pair every wire is unbound, so a fetched frame can be
		// the first v2 sees of {Karl, Shoshana, Lee}, with Lee numberless.
		// The group it mints must be marked like a live mint.
		h.historyMessage(t, lrWith(
			hwtConversation("lr-hist", "Karl, Shoshana & Lee", true, hwtKarl, hwtShoshana),
			lrNumberless(lrLee, false, "7"),
		), hwtMessage{id: "lr-hist-1", conversation: "lr-hist", body: "fetched", from: hwtKarl, at: hwtStart.Add(-2 * time.Hour)}.proto())
		h.pump(t)
		if counts := h.counts(); counts.Quarantined != 0 || counts.HistoryConversations != 1 || counts.HistoryImported != 1 {
			t.Fatalf("counters = %+v, want the thread minted and its message imported", counts)
		}
		hist := h.conversation(t, "lr-hist")
		if hist.Kind != sqlite.ConversationKindGroup {
			t.Fatalf("fixture: kind = %q, want group", hist.Kind)
		}
		if got := h.peers(t, hist.ConversationID); !reflect.DeepEqual(got, []string{hwtKarl, hwtShoshana}) {
			t.Fatalf("fixture: peers = %v, want Karl and Shoshana", got)
		}
		if !sqlite.ConversationRosterIncomplete(hist.MetadataJSON) {
			t.Errorf("history-minted metadata = %q, want roster_incomplete", hist.MetadataJSON)
		}

		// A complete {Karl, Shoshana} snapshot on another unbound wire is a
		// different group: it must not take the history row or its message.
		h.liveConversation(t, hwtConversation("lr-hsub", "Karl & Shoshana", true, hwtKarl, hwtShoshana))
		h.pump(t)
		if got := h.conversation(t, "lr-hsub").ConversationID; got == hist.ConversationID {
			t.Fatalf("complete subset snapshot claimed the history-minted group %s", hist.ConversationID)
		}
		if counts := h.counts(); counts.Quarantined != 0 || counts.RemoteRebinds != 0 {
			t.Fatalf("counters = %+v, want 0 quarantined and 0 rebinds", counts)
		}
		if got := h.conversation(t, "lr-hist").ConversationID; got != hist.ConversationID {
			t.Fatalf("lr-hist binding displaced: got %s, want %s", got, hist.ConversationID)
		}
		if got := h.message(t, "lr-hist", "lr-hist-1"); got.ConversationID != hist.ConversationID {
			t.Fatalf("lr-hist-1 filed in %s, want the history-minted group %s", got.ConversationID, hist.ConversationID)
		}
	})

	t.Run("complete direct snapshot does not take over an incomplete group", func(t *testing.T) {
		h := newHWTHarness(t, false)
		h.liveConversation(t, lrWith(
			hwtConversation("lr-gd", "Karl & Lee", true, hwtKarl),
			lrNumberless(lrLee, false, "7"),
		))
		h.liveMessage(t, hwtMessage{id: "lr-gd-0", conversation: "lr-gd", body: "group message", from: hwtKarl, at: hwtStart.Add(-2 * time.Hour)}.proto())
		h.pump(t)
		group := h.conversation(t, "lr-gd")
		if group.Kind != sqlite.ConversationKindGroup || !sqlite.ConversationRosterIncomplete(group.MetadataJSON) {
			t.Fatalf("fixture: thread = %s %q, want an incomplete group", group.Kind, group.MetadataJSON)
		}
		if got := h.peers(t, group.ConversationID); !reflect.DeepEqual(got, []string{hwtKarl}) {
			t.Fatalf("fixture: peers = %v, want only Karl", got)
		}

		// A phone restore reuses lr-gd for the 1:1 with Karl. The group's
		// stored peers equal that roster only because Lee has no number, so
		// the 1:1 must get its own thread and the group keep its history.
		h.liveConversation(t, hwtConversation("lr-gd", "Karl", false, hwtKarl))
		h.pump(t)
		direct := h.conversation(t, "lr-gd")
		if direct.ConversationID == group.ConversationID {
			t.Fatalf("complete direct snapshot took over the incomplete group %s (now %s, metadata %q)",
				group.ConversationID, direct.Kind, direct.MetadataJSON)
		}
		if counts := h.counts(); counts.Quarantined != 0 || counts.RemoteRebinds != 1 {
			t.Fatalf("counters = %+v, want 0 quarantined and the binding moved once", counts)
		}
		if direct.Kind != sqlite.ConversationKindDirect {
			t.Fatalf("lr-gd kind = %q, want direct", direct.Kind)
		}
		if got := h.peers(t, direct.ConversationID); !reflect.DeepEqual(got, []string{hwtKarl}) {
			t.Fatalf("direct peers = %v, want only Karl", got)
		}
		old, err := h.store.GetConversation(group.ConversationID)
		if err != nil {
			t.Fatalf("GetConversation(%q): %v", group.ConversationID, err)
		}
		if old.Kind != sqlite.ConversationKindGroup || !sqlite.ConversationRosterIncomplete(old.MetadataJSON) {
			t.Fatalf("displaced group = %s %q, want the incomplete group kept", old.Kind, old.MetadataJSON)
		}
		if got := h.peers(t, old.ConversationID); !reflect.DeepEqual(got, []string{hwtKarl}) {
			t.Fatalf("displaced group peers = %v, want only Karl", got)
		}
		if _, err := h.messages.GetMessageByRemote(context.Background(), i01AccountID, old.ConversationID, "lr-gd-0"); err != nil {
			t.Fatalf("lr-gd-0 not in the displaced group %s: %v", old.ConversationID, err)
		}
	})
}

// #176's rebinding (googleConversationEventTarget) must judge the same
// entries the roster write keeps. zz-7 is bound to Ada's thread; on the phone
// it is now Bea's. Bea's snapshot also lists a "+" entry and a number-less
// one. It must move the binding exactly as Bea's clean snapshot does, instead
// of being quarantined and leaving the stale binding in place.
func TestLiveRebindJudgesTheAddressableRoster(t *testing.T) {
	run := func(snapshot *gmproto.Conversation) *hwtHarness {
		h := newHWTHarness(t, false)
		h.liveConversation(t, hwtConversation("lr-7", "Ada", false, hwtAda))
		h.liveConversation(t, hwtConversation("lr-bea", "Bea", false, hwtBea))
		h.liveMessage(t, hwtMessage{id: "lr-7-0", conversation: "lr-7", body: "from Ada", from: hwtAda, at: hwtStart.Add(-time.Hour)}.proto())
		h.liveConversation(t, snapshot)
		h.pump(t)
		return h
	}
	clean := hwtConversation("lr-7", "Bea", false, hwtBea)
	want := run(clean)
	got := run(lrWith(clean, lrUnkeyable("+", false), lrNumberless("Bea", false, "4")))

	if counts := got.counts(); counts.Quarantined != 0 {
		t.Fatalf("quarantined = %d, want the snapshot applied", counts.Quarantined)
	}
	if a, b := want.counts().RemoteRebinds, got.counts().RemoteRebinds; a != b {
		t.Fatalf("remote_rebinds = %d, want %d (the clean snapshot's)", b, a)
	}
	if peers := got.peers(t, got.conversation(t, "lr-7").ConversationID); !reflect.DeepEqual(peers, []string{hwtBea}) {
		t.Fatalf("lr-7 now resolves to a thread with peers %v, want Bea's", peers)
	}
	for _, query := range []string{
		"SELECT * FROM conversations ORDER BY conversation_id",
		"SELECT * FROM conversation_participants ORDER BY conversation_id, identity_id",
		"SELECT * FROM messages ORDER BY message_id",
	} {
		if a, b := want.rows(t, query), got.rows(t, query); !sameRows(a, b) {
			t.Fatalf("%q differs from the clean snapshot's:\n clean %v\n got   %v", query, a, b)
		}
	}
}

// ---------------------------------------------------------------------------
// Property: a live snapshot with unaddressable entries applies as the same
// snapshot without them, except that it removes no stored member.

var lrPool = []string{hwtKarl, hwtShoshana, hwtAda, hwtBea}

// lrEntry is one roster entry of a generated snapshot.
type lrEntry struct {
	// Peer indexes lrPool; -1 is the account itself.
	Peer int
	// Bad, when not lrAddressable, makes the entry unaddressable.
	Bad int
	// Formatted sends the number only as the formatted number (addressable;
	// the decoder falls back to it).
	Formatted bool
	Renamed   bool
	// Unflagged lists the account's own number without the self flag (seen
	// live on 2026-08-01, PR #160).
	Unflagged bool
}

const (
	lrAddressable = iota
	lrBadNoNumber
	lrBadPlusOnly
	lrBadBlank
	lrBadKinds
)

type lrCase struct {
	// Setup is how v2 first knew wire lr-w: 0 unknown, 1 an incoming live
	// message from SetupPeers[0], 2 a clean 1:1 snapshot with
	// SetupPeers[0], 3 a clean group snapshot with SetupPeers, 4 an
	// outgoing live message.
	Setup      int
	SetupPeers []int
	// Others seeds a 1:1 thread for each pool peer under its own wire, so a
	// snapshot can rebind lr-w to one of them.
	Others  bool
	Group   bool
	Title   int
	Entries []lrEntry
}

func (lrCase) Generate(r *rand.Rand, _ int) reflect.Value {
	c := lrCase{
		// Threads v2 already knows with a roster (setups 2 and 3) are where
		// the keep rule matters, so they get half the cases.
		Setup:  []int{0, 1, 2, 2, 3, 3, 3, 4}[r.Intn(8)],
		Others: r.Intn(2) == 0,
		Group:  r.Intn(2) == 0,
		Title:  r.Intn(3),
	}
	peers := r.Perm(len(lrPool))
	c.SetupPeers = peers[:2+r.Intn(len(lrPool)-1)]
	if c.Setup != 3 {
		c.SetupPeers = c.SetupPeers[:1]
	}
	if r.Intn(3) != 0 {
		c.Entries = append(c.Entries, lrEntry{Peer: -1})
	}
	named := 1 + r.Intn(3)
	if !c.Group {
		named = r.Intn(2) + r.Intn(2)*r.Intn(2) // mostly 0 or 1, sometimes 2
	}
	order := r.Perm(len(lrPool))
	for _, index := range order[:min(named, len(order))] {
		c.Entries = append(c.Entries, lrEntry{Peer: index, Formatted: r.Intn(5) == 0, Renamed: r.Intn(2) == 0})
	}
	// Consistent duplicates: an entry listed twice, the account's number
	// listed again without the self flag.
	if len(c.Entries) > 0 && r.Intn(3) == 0 {
		c.Entries = append(c.Entries, c.Entries[r.Intn(len(c.Entries))])
	}
	if r.Intn(4) == 0 {
		c.Entries = append(c.Entries, lrEntry{Peer: -1, Unflagged: true})
	}
	// Left-out entries: in a third of the cases all flagged as the account
	// (the only shape seen live), otherwise each one is the account or a
	// peer with equal odds.
	selfOnly := r.Intn(3) == 0
	for bad := r.Intn(4); bad > 0; bad-- {
		entry := lrEntry{Peer: -1, Bad: 1 + r.Intn(lrBadKinds-1)}
		if !selfOnly && r.Intn(2) == 0 {
			entry.Peer = r.Intn(len(lrPool))
		}
		c.Entries = append(c.Entries, entry)
	}
	r.Shuffle(len(c.Entries), func(i, j int) { c.Entries[i], c.Entries[j] = c.Entries[j], c.Entries[i] })
	return reflect.ValueOf(c)
}

func (c lrCase) participant(entry lrEntry) *gmproto.Participant {
	number, isMe := hwtSelf, !entry.Unflagged
	if entry.Peer >= 0 {
		number, isMe = lrPool[entry.Peer], false
	}
	name := hwtNames[number]
	if entry.Renamed {
		name += " (renamed)"
	}
	participant := &gmproto.Participant{FullName: name, IsMe: isMe, ID: &gmproto.SmallInfo{ParticipantID: fmt.Sprint(entry.Peer + 2)}}
	switch entry.Bad {
	case lrBadNoNumber:
	case lrBadPlusOnly:
		participant.ID.Number = "+"
	case lrBadBlank:
		participant.ID.Number = "   "
	default:
		if entry.Formatted {
			participant.FormattedNumber = number
		} else {
			participant.ID.Number = number
		}
	}
	return participant
}

// snapshot builds the generated snapshot, with or without its unaddressable
// entries.
func (c lrCase) snapshot(withBad bool) *gmproto.Conversation {
	conversation := &gmproto.Conversation{
		ConversationID: "lr-w",
		Name:           []string{"Weekend", "Ada", ""}[c.Title],
		IsGroupChat:    c.Group,
	}
	for _, entry := range c.Entries {
		if entry.Bad != lrAddressable && !withBad {
			continue
		}
		conversation.Participants = append(conversation.Participants, c.participant(entry))
	}
	return conversation
}

// badSelf counts the unaddressable entries flagged as the account.
func (c lrCase) badSelf() int {
	count := 0
	for _, entry := range c.Entries {
		if entry.Bad != lrAddressable && entry.Peer < 0 && !entry.Unflagged {
			count++
		}
	}
	return count
}

func (c lrCase) bad() int {
	count := 0
	for _, entry := range c.Entries {
		if entry.Bad != lrAddressable {
			count++
		}
	}
	return count
}

// namedPeers counts the addressable entries that name a pool peer.
func (c lrCase) namedPeers() int {
	count := 0
	for _, entry := range c.Entries {
		if entry.Bad == lrAddressable && entry.Peer >= 0 {
			count++
		}
	}
	return count
}

// setUp gives a harness the state the case starts from.
func (c lrCase) setUp(t *testing.T, h *hwtHarness) {
	t.Helper()
	if c.Others {
		for index, number := range lrPool {
			h.liveConversation(t, hwtConversation(fmt.Sprintf("lr-other-%d", index), hwtNames[number], false, number))
		}
	}
	first := lrPool[c.SetupPeers[0]]
	switch c.Setup {
	case 1:
		h.liveMessage(t, hwtMessage{id: "lr-w-0", conversation: "lr-w", body: "first", from: first, at: hwtStart.Add(-3 * time.Hour)}.proto())
	case 2:
		h.liveConversation(t, hwtConversation("lr-w", hwtNames[first], false, first))
	case 3:
		numbers := make([]string, 0, len(c.SetupPeers))
		for _, index := range c.SetupPeers {
			numbers = append(numbers, lrPool[index])
		}
		h.liveConversation(t, hwtConversation("lr-w", "Old group", true, numbers...))
	case 4:
		h.liveMessage(t, hwtMessage{id: "lr-w-0", conversation: "lr-w", body: "first", at: hwtStart.Add(-3 * time.Hour)}.proto())
	}
	h.pump(t)
}

// For random rosters mixing addressable entries (some only as a formatted
// number, some renamed, some listed twice) with entries that have no
// number, a "+" with no digits or a blank number, applied to a wire v2
// didn't know, knew from an incoming or outgoing message, or knew as a 1:1
// or a group (with or without other 1:1 threads it could rebind to):
//
//   - P1: nothing is quarantined.
//   - P2: the binding, every conversation row, every identity, every message
//     and the rebind count equal those of the same snapshot without the
//     unaddressable entries.
//   - P3: the roster of the thread the snapshot lands on is that snapshot's
//     roster plus each member stored before that it doesn't name and that a
//     left-out entry may be (any member when a left-out entry isn't flagged
//     as the account, the account's own row otherwise); every other
//     thread's roster is unchanged.
//   - P4: a complete snapshot's roster is exactly its addressable entries.
//   - P5: a history frame fetched afterwards with the snapshot imports its
//     message.
func TestLiveRosterPropertyUnaddressableEntriesChangeNothingElse(t *testing.T) {
	covered := make(map[string]int)
	property := func(c lrCase) bool {
		if err := lrCheck(t, c, covered); err != nil {
			t.Logf("counterexample %+v:\n%v", c, err)
			return false
		}
		return true
	}
	if err := quick.Check(property, &quick.Config{MaxCount: 120, Rand: rand.New(rand.NewSource(20261009))}); err != nil {
		t.Fatal(err)
	}
	// The generator must keep reaching the cases the keep rule is about.
	for _, class := range []string{
		"self-only left out, unnamed stored peer removed",
		"peer left out, unnamed stored member kept",
		"left out, unnamed stored self row kept",
		"complete, unnamed stored member removed",
		"rebound",
		"direct corrected to group",
		"direct naming no peer held on a group",
	} {
		if covered[class] == 0 {
			t.Errorf("no generated case covered %q (coverage %v)", class, covered)
		}
	}
	t.Logf("coverage: %v", covered)
}

func lrCheck(t *testing.T, c lrCase, covered map[string]int) error {
	full := openHWTHarness(t, t.TempDir(), false)
	defer full.stop()
	clean := openHWTHarness(t, t.TempDir(), false)
	defer clean.stop()
	c.setUp(t, full)
	c.setUp(t, clean)
	before := lrParticipantRows(t, full)
	beforeRebinds := full.counts().RemoteRebinds
	prior, priorErr := full.store.GetConversationByRemote(i01AccountID, "lr-w")
	// The one shape whose full and clean results differ on purpose: a direct
	// snapshot that names no peer and leaves one out, on a wire bound to a
	// group with stored peers. refreshConversation holds it, because applied
	// it would turn the group into a 1:1 that still holds the old peers (a
	// left-out entry may be any of them), and the send check would then let
	// a send through to whoever holds the wire now. Its clean twin, a direct
	// snapshot naming no peer, still turns the group direct, as on main. For
	// this shape P2 and P3 expect nothing changed instead of the clean
	// results, and P5 expects the fetched frame, which carries the same
	// snapshot, refused as contradicting the group. (The group-snapshot
	// counterpart, which the guard also holds, is never generated: every
	// generated group snapshot names at least one pool peer.)
	heldDirect := false
	var heldConversations []string
	if !c.Group && c.bad() > c.badSelf() && c.namedPeers() == 0 &&
		priorErr == nil && prior.Kind == sqlite.ConversationKindGroup {
		for id := range before[prior.ConversationID] {
			if id != lrIdentityID(hwtSelf) {
				heldDirect = true
			}
		}
		heldConversations = full.rows(t, "SELECT * FROM conversations ORDER BY conversation_id")
	}

	full.liveConversation(t, c.snapshot(true))
	clean.liveConversation(t, c.snapshot(false))
	full.pump(t)
	clean.pump(t)

	var problems []string
	fail := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }

	// P1
	if q := full.counts().Quarantined; q != 0 {
		fail("P1: quarantined = %d", q)
	}
	if q := clean.counts().Quarantined; q != 0 {
		fail("P1: the clean snapshot was quarantined (%d)", q)
	}
	// P2
	peerLeftOut := c.bad() > c.badSelf()
	incompleteGroup := c.Group && peerLeftOut
	if heldDirect {
		covered["direct naming no peer held on a group"]++
		if delta := full.counts().RemoteRebinds - beforeRebinds; delta != 0 {
			fail("P2: held direct snapshot triggered %d remote_rebinds, want 0", delta)
		}
		if after := full.rows(t, "SELECT * FROM conversations ORDER BY conversation_id"); !sameRows(heldConversations, after) {
			fail("P2: held direct snapshot changed conversation rows:\n  before %v\n  after  %v", heldConversations, after)
		}
	} else if !incompleteGroup {
		if a, b := clean.counts().RemoteRebinds, full.counts().RemoteRebinds; a != b {
			fail("P2: remote_rebinds = %d, clean %d", b, a)
		}
		for _, query := range []string{
			"SELECT * FROM conversations ORDER BY conversation_id",
			"SELECT * FROM identities ORDER BY identity_id",
			"SELECT * FROM messages ORDER BY message_id",
		} {
			if a, b := clean.rows(t, query), full.rows(t, query); !sameRows(a, b) {
				fail("P2: %q differs:\n  clean %v\n  full  %v", query, a, b)
			}
		}
	} else {
		// Incomplete group roster must neither displace an existing binding nor
		// rebind an unbound wire onto another group matching only the visible subset.
		if delta := full.counts().RemoteRebinds - beforeRebinds; delta != 0 {
			fail("P2: incomplete group snapshot triggered %d remote_rebinds, want 0", delta)
		}
	}
	target, err := full.store.GetConversationByRemote(i01AccountID, "lr-w")
	if err != nil {
		fail("P2: lr-w is unbound after its snapshot: %v", err)
		return errors.New(strings.Join(problems, "\n"))
	}
	if incompleteGroup && priorErr == nil && target.ConversationID != prior.ConversationID {
		fail("P2: incomplete group snapshot displaced bound thread %s -> %s", prior.ConversationID, target.ConversationID)
	}
	if full.counts().RemoteRebinds > 0 {
		covered["rebound"]++
	}
	if priorErr == nil && prior.Kind == "direct" && target.ConversationID == prior.ConversationID && target.Kind == "group" {
		covered["direct corrected to group"]++
	}
	// P3
	cleanRows, fullRows := lrParticipantRows(t, clean), lrParticipantRows(t, full)
	cleanTarget, cleanTargetErr := clean.store.GetConversationByRemote(i01AccountID, "lr-w")
	if cleanTargetErr != nil {
		fail("P4: clean lr-w is unbound after its snapshot: %v", cleanTargetErr)
		return errors.New(strings.Join(problems, "\n"))
	}
	conversations := make(map[string]struct{})
	for id := range before {
		conversations[id] = struct{}{}
	}
	for id := range cleanRows {
		conversations[id] = struct{}{}
	}
	for id := range fullRows {
		conversations[id] = struct{}{}
	}
	// Determine whether an incomplete group snapshot was disjoint from prior's
	// stored peers (in which case prior's roster must stay completely unchanged).
	disjointIncomplete := false
	if incompleteGroup && priorErr == nil {
		selfID := lrIdentityID(hwtSelf)
		priorPeers := make(map[string]struct{})
		for id := range before[prior.ConversationID] {
			if id != selfID {
				priorPeers[id] = struct{}{}
			}
		}
		if len(priorPeers) > 0 {
			hasNamedPeer := false
			overlaps := false
			for _, entry := range c.Entries {
				if entry.Bad != lrAddressable || entry.Peer < 0 {
					continue
				}
				hasNamedPeer = true
				if _, ok := priorPeers[lrIdentityID(lrPool[entry.Peer])]; ok {
					overlaps = true
					break
				}
			}
			disjointIncomplete = hasNamedPeer && !overlaps
		}
	}
	for id := range conversations {
		if heldDirect {
			if !reflect.DeepEqual(before[id], fullRows[id]) && !(len(before[id]) == 0 && len(fullRows[id]) == 0) {
				fail("P3: held direct snapshot modified roster %s: got %v, want %v", id, fullRows[id], before[id])
			}
			continue
		}
		if incompleteGroup {
			if id != target.ConversationID {
				if !reflect.DeepEqual(before[id], fullRows[id]) && !(len(before[id]) == 0 && len(fullRows[id]) == 0) {
					fail("P3: incomplete group snapshot modified unrelated roster %s: got %v, want %v", id, fullRows[id], before[id])
				}
				continue
			}
			if disjointIncomplete {
				if !reflect.DeepEqual(before[id], fullRows[id]) && !(len(before[id]) == 0 && len(fullRows[id]) == 0) {
					fail("P3: disjoint incomplete group snapshot modified bound roster %s: got %v, want %v", id, fullRows[id], before[id])
				}
				continue
			}
			// Overlapping or newly-minted incomplete group: exact union of newly
			// named entries (matching clean's rows) plus every unnamed prior row
			// preserved verbatim.
			want := make(map[string]string, len(cleanRows[cleanTarget.ConversationID])+len(before[id]))
			for identity, row := range cleanRows[cleanTarget.ConversationID] {
				want[identity] = row
			}
			for identity, row := range before[id] {
				if _, named := want[identity]; named {
					continue
				}
				covered["peer left out, unnamed stored member kept"]++
				if identity == lrIdentityID(hwtSelf) {
					covered["left out, unnamed stored self row kept"]++
				}
				want[identity] = row
			}
			if !reflect.DeepEqual(want, fullRows[id]) && !(len(want) == 0 && len(fullRows[id]) == 0) {
				fail("P3: incomplete group roster of %s = %v, want %v", id, fullRows[id], want)
			}
			continue
		}
		want := make(map[string]string, len(cleanRows[id]))
		for identity, row := range cleanRows[id] {
			want[identity] = row
		}
		if id == target.ConversationID {
			for identity, row := range before[id] {
				if _, named := want[identity]; named {
					continue
				}
				self := identity == lrIdentityID(hwtSelf)
				switch {
				case c.bad() == 0:
					covered["complete, unnamed stored member removed"]++
				case peerLeftOut:
					covered["peer left out, unnamed stored member kept"]++
					want[identity] = row
				case self:
					covered["left out, unnamed stored self row kept"]++
					want[identity] = row
				default:
					covered["self-only left out, unnamed stored peer removed"]++
				}
			}
		}
		if !reflect.DeepEqual(want, fullRows[id]) && !(len(want) == 0 && len(fullRows[id]) == 0) {
			fail("P3: roster of %s (target %v) = %v, want %v", id, id == target.ConversationID, fullRows[id], want)
		}
	}
	// P4
	wantIDs := make([]string, 0)
	seen := make(map[string]bool)
	for _, entry := range c.Entries {
		if entry.Bad != lrAddressable {
			continue
		}
		number := hwtSelf
		if entry.Peer >= 0 {
			number = lrPool[entry.Peer]
		}
		if id := lrIdentityID(number); !seen[id] {
			seen[id] = true
			wantIDs = append(wantIDs, id)
		}
	}
	gotIDs := make([]string, 0, len(cleanRows[cleanTarget.ConversationID]))
	for identity := range cleanRows[cleanTarget.ConversationID] {
		gotIDs = append(gotIDs, identity)
	}
	sort.Strings(wantIDs)
	sort.Strings(gotIDs)
	if !reflect.DeepEqual(wantIDs, gotIDs) && !(len(wantIDs) == 0 && len(gotIDs) == 0) {
		fail("P4: the complete snapshot's roster = %v, want exactly %v", gotIDs, wantIDs)
	}
	// P5
	from := ""
	for _, entry := range c.Entries {
		if entry.Bad == lrAddressable && entry.Peer >= 0 {
			from = lrPool[entry.Peer]
			break
		}
	}
	fetched := hwtMessage{id: "lr-w-h", conversation: "lr-w", body: "fetched", from: from, at: hwtStart.Add(-time.Hour)}.proto()
	full.historyMessage(t, c.snapshot(true), fetched)
	clean.historyMessage(t, c.snapshot(false), fetched)
	full.pump(t)
	clean.pump(t)
	wantFullHistory := uint64(1)
	if disjointIncomplete || heldDirect {
		// Disjoint incomplete snapshots leave the bound roster untouched, so a
		// history frame carrying that same unconfirmed disjoint snapshot must
		// be refused rather than mixing histories. A held direct snapshot
		// leaves the bound group in place, and the same snapshot in a fetched
		// frame contradicts it the same way.
		wantFullHistory = 0
	}
	if a, b := clean.counts().HistoryImported, full.counts().HistoryImported; a != 1 || b != wantFullHistory {
		fail("P5: history_imported = %d (want %d), clean %d (want 1)", b, wantFullHistory, a)
	}
	if !incompleteGroup && !heldDirect {
		if a, b := clean.rows(t, "SELECT * FROM messages ORDER BY message_id"), full.rows(t, "SELECT * FROM messages ORDER BY message_id"); !sameRows(a, b) {
			fail("P5: messages differ after history:\n  clean %v\n  full  %v", a, b)
		}
	}
	if len(problems) > 0 {
		return errors.New(strings.Join(problems, "\n"))
	}
	return nil
}
