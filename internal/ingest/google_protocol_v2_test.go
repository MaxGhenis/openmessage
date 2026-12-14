package ingest

import (
	"testing"

	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"

	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/v2read"
)

func TestGoogleProtocolV2PeerBoundStorageAndSwapGuards(t *testing.T) {
	h := newHWTHarness(t, false)
	reads := v2read.New(h.store)

	readProtocol := func(remoteID string) string {
		t.Helper()
		conv := h.conversation(t, remoteID)
		dto, err := reads.GetConversation(conv.ConversationID)
		if err != nil {
			t.Fatalf("reads.GetConversation(%q): %v", conv.ConversationID, err)
		}
		return dto.EffectiveDisplayProtocol()
	}

	// 1. Live 1:1 RCS -> Text -> RCS and identifiable group RCS.
	karlConv := hwtConversation("gp-1", "Karl", false, hwtKarl)
	karlConv.Type = gmproto.ConversationType_RCS
	h.liveConversation(t, karlConv)
	h.pump(t)
	if got := readProtocol("gp-1"); got != "RCS" {
		t.Fatalf("gp-1 initial protocol = %q, want RCS", got)
	}

	karlConv.Type = gmproto.ConversationType_SMS
	h.liveConversation(t, karlConv)
	h.pump(t)
	if got := readProtocol("gp-1"); got != "Text" {
		t.Fatalf("gp-1 after switch = %q, want Text", got)
	}

	karlConv.Type = gmproto.ConversationType_UNKNOWN_CONVERSATION_TYPE
	h.liveConversation(t, karlConv)
	h.pump(t)
	if got := readProtocol("gp-1"); got != "Text" {
		t.Fatalf("gp-1 after unknown type = %q, want preserved Text", got)
	}

	groupConv := hwtConversation("gp-group", "Crew", true, hwtKarl, hwtShoshana)
	groupConv.Type = gmproto.ConversationType_RCS
	h.liveConversation(t, groupConv)
	h.pump(t)
	if got := readProtocol("gp-group"); got != "RCS" {
		t.Fatalf("gp-group protocol = %q, want RCS", got)
	}

	// 2. Group sharing 1 participant via history must NOT change bound group's protocol.
	partialGroup := hwtConversation("gp-group", "Other Crew", true, hwtKarl, hwtAda)
	partialGroup.Type = gmproto.ConversationType_SMS
	h.historyConversation(t, partialGroup)
	h.pump(t)
	if got := readProtocol("gp-group"); got != "RCS" {
		t.Fatalf("gp-group after partial-overlap history = %q, want RCS", got)
	}

	// 3. Message-created thread gets filled by exact-roster history, but never overwritten once set.
	h.liveMessage(t, hwtMessage{
		id: "msg-ada-1", conversation: "gp-ada", body: "hi", from: hwtAda, at: hwtStart,
	}.proto())
	h.pump(t)
	if got := readProtocol("gp-ada"); got != "" {
		t.Fatalf("gp-ada before history = %q, want empty", got)
	}
	adaHist := hwtConversation("gp-ada", "Ada", false, hwtAda)
	adaHist.Type = gmproto.ConversationType_RCS
	h.historyConversation(t, adaHist)
	h.pump(t)
	if got := readProtocol("gp-ada"); got != "RCS" {
		t.Fatalf("gp-ada after matching history = %q, want RCS", got)
	}
	adaHist.Type = gmproto.ConversationType_SMS
	h.historyConversation(t, adaHist)
	h.pump(t)
	if got := readProtocol("gp-ada"); got != "RCS" {
		t.Fatalf("gp-ada history overwrote existing RCS = %q, want RCS", got)
	}

	// 3b. History fills protocol even when self appears twice (one IsMe: true, one IsMe: false)
	// before self has been persisted into the identities table.
	h.liveMessage(t, hwtMessage{
		id: "msg-cam-1", conversation: "gp-cam", body: "hey", from: "+15550000099", at: hwtStart,
	}.proto())
	h.pump(t)
	camHist := &gmproto.Conversation{
		ConversationID: "gp-cam",
		Name:           "Cam",
		Type:           gmproto.ConversationType_RCS,
		Participants: []*gmproto.Participant{
			{FullName: "Me", IsMe: true, ID: &gmproto.SmallInfo{Number: "+15550008888"}},
			{FullName: "Me", IsMe: false, ID: &gmproto.SmallInfo{Number: "+15550008888"}},
			{FullName: "Cam", IsMe: false, ID: &gmproto.SmallInfo{Number: "+15550000099"}},
		},
	}
	h.historyConversation(t, camHist)
	h.pump(t)
	if got := readProtocol("gp-cam"); got != "RCS" {
		t.Fatalf("gp-cam duplicate-self history = %q, want RCS", got)
	}

	// 4. Phone swap: remote ID "gp-1" (Karl, Text) is reassigned to Bea (RCS or UNKNOWN).
	// Karl's displaced row retains Karl's Text; Bea's row starts clean or takes Bea's own report.
	karlBefore := h.conversation(t, "gp-1")
	beaSwap := hwtConversation("gp-1", "Bea", false, hwtBea)
	beaSwap.Type = gmproto.ConversationType_UNKNOWN_CONVERSATION_TYPE
	h.liveConversation(t, beaSwap)
	h.pump(t)
	if got := readProtocol("gp-1"); got != "" {
		t.Fatalf("Bea after taking over gp-1 with UNKNOWN = %q, want empty", got)
	}
	karlDTO, err := reads.GetConversation(karlBefore.ConversationID)
	if err != nil {
		t.Fatalf("reads.GetConversation(displaced Karl): %v", err)
	}
	if karlDTO.EffectiveDisplayProtocol() != "Text" {
		t.Fatalf("displaced Karl protocol = %q, want Text", karlDTO.EffectiveDisplayProtocol())
	}

	// 5. Unidentifiable rosters (empty or self-only) never store phone_protocol in MetadataJSON.
	emptyConv := &gmproto.Conversation{
		ConversationID: "gp-empty",
		Name:           "Unknown",
		Type:           gmproto.ConversationType_RCS,
	}
	h.liveConversation(t, emptyConv)
	h.pump(t)
	storedEmpty := h.conversation(t, "gp-empty")
	if proto, peer := db.ParsePhoneProtocolMetadata(storedEmpty.MetadataJSON); proto != "" || peer != "" {
		t.Fatalf("empty roster stored protocol=(%q, %q), want empty", proto, peer)
	}
	if got := readProtocol("gp-empty"); got != "" {
		t.Fatalf("empty roster emitted protocol = %q, want empty", got)
	}

	selfOnly := &gmproto.Conversation{
		ConversationID: "gp-self",
		Name:           "Self Only",
		Type:           gmproto.ConversationType_RCS,
		Participants: []*gmproto.Participant{{
			FullName: "Max", IsMe: true, ID: &gmproto.SmallInfo{Number: hwtSelf},
		}},
	}
	h.liveConversation(t, selfOnly)
	h.pump(t)
	storedSelf := h.conversation(t, "gp-self")
	if proto, peer := db.ParsePhoneProtocolMetadata(storedSelf.MetadataJSON); proto != "" || peer != "" {
		t.Fatalf("self-only roster stored protocol=(%q, %q), want empty", proto, peer)
	}
	if got := readProtocol("gp-self"); got != "" {
		t.Fatalf("self-only roster emitted protocol = %q, want empty", got)
	}
}
