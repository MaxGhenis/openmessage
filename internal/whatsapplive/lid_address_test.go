package whatsapplive

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	waCommon "go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	wastore "go.mau.fi/whatsmeow/store"
	watypes "go.mau.fi/whatsmeow/types"
	waevents "go.mau.fi/whatsmeow/types/events"

	"github.com/maxghenis/openmessage/internal/db"
)

// A LID ("<digits>@lid") has an all-digit user, like a phone number, a
// new-style group or a newsletter. Only the phone-number server names a
// phone number; storing a LID's digits as "+<digits>" made LID senders look
// like phone numbers in v2.

const (
	lidAddressTestLID   = "98765432109876"
	lidAddressTestPhone = "15557654321"
	lidAddressTestGroup = "120363019999999999"
)

// lidAddressLIDs is the account's LID map in these tests: the phone number
// each known LID stands for, by user part.
type lidAddressLIDs map[string]string

// lidAddressBridge is a connected bridge whose whatsmeow LID store knows lids.
func lidAddressBridge(lids lidAddressLIDs) *Bridge {
	lidToPN := map[string]watypes.JID{}
	for lid, pn := range lids {
		lidToPN[watypes.NewJID(lid, watypes.HiddenUserServer).String()] = watypes.NewJID(pn, watypes.DefaultUserServer)
	}
	bridge := connectedMediaTestBridge()
	bridge.client.Store.LIDs = &testLIDStore{lidToPN: lidToPN}
	return bridge
}

func TestJIDToPhoneNamesOnlyPhoneNumberJIDs(t *testing.T) {
	cases := []struct {
		jid  watypes.JID
		want string
	}{
		{watypes.NewJID(lidAddressTestPhone, watypes.DefaultUserServer), "+" + lidAddressTestPhone},
		{watypes.NewADJID(lidAddressTestPhone, 0, 12), "+" + lidAddressTestPhone},
		{watypes.NewJID(lidAddressTestLID, watypes.HiddenUserServer), ""},
		{watypes.NewJID(lidAddressTestGroup, watypes.GroupServer), ""},
		{watypes.NewJID("120363111111111111", watypes.NewsletterServer), ""},
		{watypes.NewJID(lidAddressTestPhone, watypes.HostedServer), ""},
		{watypes.NewJID(lidAddressTestLID, watypes.HostedLIDServer), ""},
		{watypes.NewJID("status", watypes.BroadcastServer), ""},
		{watypes.EmptyJID, ""},
	}
	for _, tc := range cases {
		if got := jidToPhone(tc.jid); got != tc.want {
			t.Errorf("jidToPhone(%q) = %q, want %q", tc.jid.String(), got, tc.want)
		}
	}
}

// An unnamed chat or person is named by something a real name replaces later
// (looksLikeRawIdentifier). A LID's or an all-digit group's user part alone
// would pass for a name and stick.
func TestFallbackChatNameStaysReplaceableForLIDsAndGroups(t *testing.T) {
	cases := []struct {
		jid  watypes.JID
		want string
	}{
		{watypes.NewJID(lidAddressTestPhone, watypes.DefaultUserServer), "+" + lidAddressTestPhone},
		{watypes.NewJID(lidAddressTestLID, watypes.HiddenUserServer), lidAddressTestLID + "@lid"},
		{watypes.NewJID(lidAddressTestGroup, watypes.GroupServer), lidAddressTestGroup + "@g.us"},
		{watypes.NewJID("15551234567-1585405251", watypes.GroupServer), "15551234567-1585405251@g.us"},
	}
	for _, tc := range cases {
		got := fallbackChatName(tc.jid)
		if got != tc.want {
			t.Errorf("fallbackChatName(%q) = %q, want %q", tc.jid.String(), got, tc.want)
		}
		if !looksLikeRawIdentifier(got) {
			t.Errorf("fallbackChatName(%q) = %q, which a real name would never replace", tc.jid.String(), got)
		}
		if !shouldReplaceConversationName(got, "Book club") {
			t.Errorf("a real name does not replace fallback name %q", got)
		}
	}
}

func TestAddressForJIDKeepsUnmappedLIDsAsLIDs(t *testing.T) {
	lid := watypes.NewJID(lidAddressTestLID, watypes.HiddenUserServer)
	unmapped := lidAddressBridge(nil)
	mapped := lidAddressBridge(lidAddressLIDs{lidAddressTestLID: lidAddressTestPhone})
	cases := []struct {
		name   string
		bridge *Bridge
		jid    watypes.JID
		want   string
	}{
		{"unmapped LID", unmapped, lid, lidAddressTestLID + "@lid"},
		{"unmapped LID device", unmapped, watypes.NewADJID(lidAddressTestLID, watypes.LIDDomain, 3), lidAddressTestLID + "@lid"},
		{"mapped LID", mapped, lid, "+" + lidAddressTestPhone},
		{"phone number", unmapped, watypes.NewJID(lidAddressTestPhone, watypes.DefaultUserServer), "+" + lidAddressTestPhone},
		{"hosted LID", unmapped, watypes.NewJID(lidAddressTestLID, watypes.HostedLIDServer), lidAddressTestLID + "@hosted.lid"},
		{"bot", unmapped, watypes.NewJID("867051314767696", watypes.BotServer), "867051314767696@bot"},
		{"group", unmapped, watypes.NewJID(lidAddressTestGroup, watypes.GroupServer), ""},
		{"newsletter", unmapped, watypes.NewJID("120363111111111111", watypes.NewsletterServer), "120363111111111111@newsletter"},
		{"broadcast", unmapped, watypes.NewJID("status", watypes.BroadcastServer), ""},
		{"empty", unmapped, watypes.EmptyJID, ""},
	}
	for _, tc := range cases {
		if got := tc.bridge.addressForJID(tc.jid); got != tc.want {
			t.Errorf("%s: addressForJID(%q) = %q, want %q", tc.name, tc.jid.String(), got, tc.want)
		}
	}
}

// redactedPhoneContacts returns a contact whose only identifier is the masked
// number a LID group shows a non-contact by.
type redactedPhoneContacts struct {
	wastore.NoopStore
	redacted string
}

func (c *redactedPhoneContacts) GetContact(context.Context, watypes.JID) (watypes.ContactInfo, error) {
	return watypes.ContactInfo{Found: true, RedactedPhone: c.redacted}, nil
}

// A RedactedPhone ("+1 ••• ••21") is a display name, not a number. Once
// jidToPhone gives a LID no number, phoneForJID would reach the contact
// lookup, and the mask's digits ("+121") would be stored as one.
func TestRedactedPhoneIsANameNotANumber(t *testing.T) {
	bridge := lidAddressBridge(nil)
	bridge.client.Store.Contacts = &redactedPhoneContacts{redacted: "+1 ••• ••21"}
	lid := watypes.NewJID(lidAddressTestLID, watypes.HiddenUserServer)

	if got := bridge.phoneForJID(lid); got != "" {
		t.Fatalf("phoneForJID(LID) = %q, want none: a redacted phone is no number", got)
	}
	if got := bridge.addressForJID(lid); got != lidAddressTestLID+"@lid" {
		t.Fatalf("addressForJID(LID) = %q, want the LID", got)
	}
	if got := bridge.contactDisplayName(lid, ""); got != "+1 ••• ••21" {
		t.Fatalf("contactDisplayName(LID) = %q, want the redacted phone as a name", got)
	}
}

func lidAddressTestMessage(chat, sender watypes.JID, id, pushName string, isGroup bool) *waevents.Message {
	return &waevents.Message{
		Info: watypes.MessageInfo{
			MessageSource: watypes.MessageSource{Chat: chat, Sender: sender, IsGroup: isGroup},
			ID:            watypes.MessageID(id),
			PushName:      pushName,
			Timestamp:     time.UnixMilli(1700000000000),
		},
		Message: &waE2E.Message{Conversation: strPtr("hello")},
	}
}

func lidAddressTestStoreBridge(t *testing.T, lids lidAddressLIDs) (*Bridge, *db.Store) {
	t.Helper()
	store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	t.Cleanup(func() { store.Close() })
	bridge := lidAddressBridge(lids)
	bridge.store = store
	// The bridge is not connected, so the group enrichment it starts for a
	// new group returns without a network call.
	bridge.connected = false
	return bridge, store
}

func TestHandleMessageStoresAGroupLIDSenderByItsJIDOrNumber(t *testing.T) {
	group := watypes.NewJID(lidAddressTestGroup, watypes.GroupServer)
	lid := watypes.NewJID(lidAddressTestLID, watypes.HiddenUserServer)
	cases := []struct {
		name       string
		lids       lidAddressLIDs
		pushName   string
		wantNumber string
		wantName   string
	}{
		{"unmapped, named", nil, "Ana", lidAddressTestLID + "@lid", "Ana"},
		{"unmapped, unnamed", nil, "", lidAddressTestLID + "@lid", lidAddressTestLID + "@lid"},
		{"mapped", lidAddressLIDs{lidAddressTestLID: lidAddressTestPhone}, "Ana", "+" + lidAddressTestPhone, "Ana"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bridge, store := lidAddressTestStoreBridge(t, tc.lids)
			bridge.handleMessage(lidAddressTestMessage(group, lid, "group-msg", tc.pushName, true))

			msg, err := store.GetMessageByID("whatsapp:group-msg")
			if err != nil || msg == nil {
				t.Fatalf("GetMessageByID(): %v, %v", msg, err)
			}
			if msg.SenderNumber != tc.wantNumber {
				t.Fatalf("sender number = %q, want %q", msg.SenderNumber, tc.wantNumber)
			}
			if msg.SenderName != tc.wantName {
				t.Fatalf("sender name = %q, want %q", msg.SenderName, tc.wantName)
			}
			convo, err := store.GetConversation(waConversationID(group))
			if err != nil || convo == nil {
				t.Fatalf("GetConversation(): %v, %v", convo, err)
			}
			if convo.Name != lidAddressTestGroup+"@g.us" {
				t.Fatalf("group fallback name = %q, want the group JID", convo.Name)
			}
		})
	}
}

func TestHandleMessageStoresAnUnmappedLIDPeerByItsJID(t *testing.T) {
	bridge, store := lidAddressTestStoreBridge(t, nil)
	lid := watypes.NewJID(lidAddressTestLID, watypes.HiddenUserServer)
	bridge.handleMessage(lidAddressTestMessage(lid, lid, "direct-msg", "", false))

	msg, err := store.GetMessageByID("whatsapp:direct-msg")
	if err != nil || msg == nil {
		t.Fatalf("GetMessageByID(): %v, %v", msg, err)
	}
	if msg.SenderNumber != lidAddressTestLID+"@lid" {
		t.Fatalf("sender number = %q, want the LID", msg.SenderNumber)
	}
	convo, err := store.GetConversation("whatsapp:" + lidAddressTestLID + "@lid")
	if err != nil || convo == nil {
		t.Fatalf("GetConversation(): %v, %v", convo, err)
	}
	var participants []participantJSON
	if err := json.Unmarshal([]byte(convo.Participants), &participants); err != nil {
		t.Fatalf("participants %q: %v", convo.Participants, err)
	}
	if len(participants) != 1 || participants[0].Number != lidAddressTestLID+"@lid" {
		t.Fatalf("participants = %#v, want the LID as the peer's number", participants)
	}
	if strings.Contains(convo.Participants+msg.SenderNumber+msg.SenderName+convo.Name, "+"+lidAddressTestLID) {
		t.Fatalf("the LID was stored as a phone number: %q / %q / %q / %q", convo.Participants, msg.SenderNumber, msg.SenderName, convo.Name)
	}
	// With no number, contact or push name the chat is named by its JID, so
	// it lists under something and a real name replaces it later.
	if convo.Name != lidAddressTestLID+"@lid" {
		t.Fatalf("unnamed LID chat name = %q, want its JID", convo.Name)
	}
	bridge.handleMessage(lidAddressTestMessage(lid, lid, "direct-msg-2", "Ana", false))
	if convo, err = store.GetConversation("whatsapp:" + lidAddressTestLID + "@lid"); err != nil || convo == nil || convo.Name != "Ana" {
		t.Fatalf("chat after a push name = %+v, %v; want it renamed Ana", convo, err)
	}
}

func TestGroupParticipantsJSONStoresAnUnmappedLIDMemberByItsJID(t *testing.T) {
	bridge := lidAddressBridge(nil)
	serialized, err := bridge.groupParticipantsJSON([]watypes.GroupParticipant{
		{JID: watypes.NewJID(lidAddressTestLID, watypes.HiddenUserServer), DisplayName: "+1 ••• ••21"},
		{JID: watypes.NewJID("11111111111111", watypes.HiddenUserServer), PhoneNumber: watypes.NewJID(lidAddressTestPhone, watypes.DefaultUserServer)},
	})
	if err != nil {
		t.Fatalf("groupParticipantsJSON(): %v", err)
	}
	var participants []participantJSON
	if err := json.Unmarshal([]byte(serialized), &participants); err != nil {
		t.Fatalf("participants %q: %v", serialized, err)
	}
	if len(participants) != 2 {
		t.Fatalf("participants = %#v, want 2", participants)
	}
	if participants[0].Number != lidAddressTestLID+"@lid" || participants[0].Name != "+1 ••• ••21" {
		t.Fatalf("LID member = %#v, want its LID as number and its display name as name", participants[0])
	}
	if participants[1].Number != "+"+lidAddressTestPhone {
		t.Fatalf("member with a number = %#v, want its number", participants[1])
	}
}

// The legacy reaction path reads the stored sender back. A LID stored as its
// JID must go out as that LID, not "<digits>@lid@s.whatsapp.net".
func TestLegacySendReactionNamesAStoredLIDSenderByItsLID(t *testing.T) {
	bridge, store := lidAddressTestStoreBridge(t, nil)
	bridge.connected = true
	group := "whatsapp:" + lidAddressTestGroup + "@g.us"
	if err := store.UpsertMessage(&db.Message{
		MessageID:      "whatsapp:lid-target",
		ConversationID: group,
		SenderName:     "Ana",
		SenderNumber:   lidAddressTestLID + "@lid",
		Body:           "group hello",
		TimestampMS:    1700000000001,
		SourcePlatform: "whatsapp",
		SourceID:       "lid-target",
	}); err != nil {
		t.Fatalf("UpsertMessage(): %v", err)
	}

	originalSend := sendTextMessage
	originalIsConnected := clientIsConnected
	defer func() {
		sendTextMessage = originalSend
		clientIsConnected = originalIsConnected
	}()
	clientIsConnected = func(*whatsmeow.Client) bool { return true }
	var captured *waE2E.Message
	sendTextMessage = func(_ *whatsmeow.Client, _ context.Context, _ watypes.JID, message *waE2E.Message, _ ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
		captured = message
		return whatsmeow.SendResponse{}, nil
	}

	if err := bridge.SendReaction(group, "whatsapp:lid-target", "🔥", "add"); err != nil {
		t.Fatalf("SendReaction(): %v", err)
	}
	reaction := extractReactionMessage(captured)
	if reaction == nil {
		t.Fatal("expected an outgoing reaction")
	}
	if got := reaction.GetKey().GetParticipant(); got != lidAddressTestLID+"@lid" {
		t.Fatalf("participant = %q, want the stored LID", got)
	}
}

func TestLIDReactionsEditsAndRevokesMergeAliasConversation(t *testing.T) {
	lid := watypes.NewJID(lidAddressTestLID, watypes.HiddenUserServer)
	phone := watypes.NewJID(lidAddressTestPhone, watypes.DefaultUserServer)
	lidConvID := waConversationID(lid)
	canonicalConvID := waConversationID(phone)

	seedAliasMessage := func(t *testing.T, msgID string) (*Bridge, *db.Store) {
		t.Helper()
		bridge, store := lidAddressTestStoreBridge(t, lidAddressLIDs{lidAddressTestLID: lidAddressTestPhone})
		if err := store.UpsertConversation(&db.Conversation{
			ConversationID: lidConvID,
			Name:           "Ana",
			LastMessageTS:  1000,
			SourcePlatform: "whatsapp",
		}); err != nil {
			t.Fatalf("seed LID conversation: %v", err)
		}
		if err := store.UpsertMessage(&db.Message{
			MessageID:      "whatsapp:" + msgID,
			ConversationID: lidConvID,
			SenderName:     "Ana",
			SenderNumber:   "+" + lidAddressTestPhone,
			Body:           "original body",
			TimestampMS:    1000,
			SourcePlatform: "whatsapp",
			SourceID:       msgID,
		}); err != nil {
			t.Fatalf("seed LID message: %v", err)
		}
		return bridge, store
	}

	t.Run("reaction merges mapped LID thread", func(t *testing.T) {
		bridge, store := seedAliasMessage(t, "react-target")
		bridge.handleMessage(&waevents.Message{
			Info: watypes.MessageInfo{
				MessageSource: watypes.MessageSource{Chat: lid, Sender: lid},
				ID:            "react-evt",
				Timestamp:     time.UnixMilli(2000),
			},
			Message: &waE2E.Message{
				ReactionMessage: &waE2E.ReactionMessage{
					Key:  &waCommon.MessageKey{ID: strPtr("react-target")},
					Text: strPtr("👍"),
				},
			},
		})
		if alias, err := store.GetConversation(lidConvID); err == nil && alias != nil {
			t.Fatalf("LID alias conversation survived reaction: %+v", alias)
		}
		msg, err := store.GetMessageByID("whatsapp:react-target")
		if err != nil || msg == nil {
			t.Fatalf("GetMessageByID: %+v, %v", msg, err)
		}
		if msg.ConversationID != canonicalConvID || !strings.Contains(msg.Reactions, "👍") {
			t.Fatalf("after LID reaction msg = %+v, want canonical %s and reaction", msg, canonicalConvID)
		}
	})

	t.Run("edit merges mapped LID thread", func(t *testing.T) {
		bridge, store := seedAliasMessage(t, "edit-target")
		bridge.handleMessage(&waevents.Message{
			Info: watypes.MessageInfo{
				MessageSource: watypes.MessageSource{Chat: lid, Sender: lid},
				ID:            "edit-evt",
				Timestamp:     time.UnixMilli(2000),
			},
			Message: &waE2E.Message{
				ProtocolMessage: &waE2E.ProtocolMessage{
					Type:          waE2E.ProtocolMessage_MESSAGE_EDIT.Enum(),
					Key:           &waCommon.MessageKey{ID: strPtr("edit-target")},
					EditedMessage: &waE2E.Message{Conversation: strPtr("edited body")},
				},
			},
		})
		if alias, err := store.GetConversation(lidConvID); err == nil && alias != nil {
			t.Fatalf("LID alias conversation survived edit: %+v", alias)
		}
		msg, err := store.GetMessageByID("whatsapp:edit-target")
		if err != nil || msg == nil {
			t.Fatalf("GetMessageByID: %+v, %v", msg, err)
		}
		if msg.ConversationID != canonicalConvID || msg.Body != "edited body" {
			t.Fatalf("after LID edit msg = %+v, want canonical %s and edited body", msg, canonicalConvID)
		}
	})

	t.Run("revoke merges mapped LID thread", func(t *testing.T) {
		bridge, store := seedAliasMessage(t, "revoke-target")
		bridge.handleMessage(&waevents.Message{
			Info: watypes.MessageInfo{
				MessageSource: watypes.MessageSource{Chat: lid, Sender: lid},
				ID:            "revoke-evt",
				Timestamp:     time.UnixMilli(2000),
			},
			Message: &waE2E.Message{
				ProtocolMessage: &waE2E.ProtocolMessage{
					Type: waE2E.ProtocolMessage_REVOKE.Enum(),
					Key:  &waCommon.MessageKey{ID: strPtr("revoke-target")},
				},
			},
		})
		if alias, err := store.GetConversation(lidConvID); err == nil && alias != nil {
			t.Fatalf("LID alias conversation survived revoke: %+v", alias)
		}
		if msg, err := store.GetMessageByID("whatsapp:revoke-target"); err != nil || msg != nil {
			t.Fatalf("revoked message still present: %+v, %v", msg, err)
		}
	})
}

func TestWhatsAppPollVoteAndPreUpgradeLiteralPhotoUnarchiveBehavior(t *testing.T) {
	t.Run("poll vote does not advance LastMessageTS or suppress earlier unarchive on zero watermark", func(t *testing.T) {
		bridge, store := lidAddressTestStoreBridge(t, nil)
		peer := watypes.NewJID("15551230001", watypes.DefaultUserServer)
		convID := waConversationID(peer)
		if err := store.UpsertConversation(&db.Conversation{
			ConversationID: convID,
			Name:           "Poll Thread",
			LastMessageTS:  100,
			Tab:            db.TabArchive,
			SourcePlatform: "whatsapp",
		}); err != nil {
			t.Fatalf("UpsertConversation: %v", err)
		}
		// Ensure zero archive watermark to exercise baselineUS == 0 fallback.
		bridge.handleMessage(&waevents.Message{
			Info: watypes.MessageInfo{
				MessageSource: watypes.MessageSource{Chat: peer, Sender: peer},
				ID:            "poll-vote-1",
				Timestamp:     time.UnixMilli(500),
			},
			Message: &waE2E.Message{PollUpdateMessage: &waE2E.PollUpdateMessage{}},
		})
		convo, err := store.GetConversation(convID)
		if err != nil {
			t.Fatalf("GetConversation: %v", err)
		}
		if convo.Tab != db.TabArchive || convo.LastMessageTS != 100 {
			t.Fatalf("after poll vote convo = %+v, want TabArchive and LastMessageTS=100", convo)
		}

		// Real message at t=450 (earlier than poll vote) still unarchives cleanly.
		bridge.handleMessage(&waevents.Message{
			Info: watypes.MessageInfo{
				MessageSource: watypes.MessageSource{Chat: peer, Sender: peer},
				ID:            "real-msg-450",
				Timestamp:     time.UnixMilli(450),
			},
			Message: &waE2E.Message{Conversation: strPtr("real reply")},
		})
		convo, err = store.GetConversation(convID)
		if err != nil {
			t.Fatalf("GetConversation(after real): %v", err)
		}
		if convo.Tab != db.TabInbox || convo.LastMessageTS != 450 {
			t.Fatalf("after real message convo = %+v, want TabInbox and LastMessageTS=450", convo)
		}
	})

	t.Run("post-upgrade literal [Photo] text survives real image arrival and unarchives", func(t *testing.T) {
		bridge, store := lidAddressTestStoreBridge(t, nil)
		peer := watypes.NewJID("15551230002", watypes.DefaultUserServer)
		convID := waConversationID(peer)
		if err := store.UpsertConversation(&db.Conversation{
			ConversationID: convID,
			Name:           "Literal Photo",
			LastMessageTS:  100,
			Tab:            db.TabArchive,
			ArchivedTS:     100,
			SourcePlatform: "whatsapp",
		}); err != nil {
			t.Fatalf("UpsertConversation: %v", err)
		}
		if err := store.UpsertMessage(&db.Message{
			MessageID:      "whatsapp:postupgrade-lit-photo",
			ConversationID: convID,
			SenderName:     "Peer",
			SenderNumber:   "+" + peer.User,
			Body:           "[Photo]",
			TimestampMS:    200,
			SourcePlatform: "whatsapp",
			SourceID:       "postupgrade-lit-photo",
			LiteralText:    true,
		}); err != nil {
			t.Fatalf("UpsertMessage: %v", err)
		}

		bridge.handleMessage(&waevents.Message{
			Info: watypes.MessageInfo{
				MessageSource: watypes.MessageSource{Chat: peer, Sender: peer},
				ID:            "real-image-200",
				Timestamp:     time.UnixMilli(200),
			},
			Message: &waE2E.Message{
				ImageMessage: &waE2E.ImageMessage{
					Mimetype:      strPtr("image/jpeg"),
					URL:           strPtr("https://cdn.example.test/image"),
					DirectPath:    strPtr("/mms/image"),
					MediaKey:      []byte{0x01, 0x02},
					FileEncSHA256: []byte{0x03, 0x04},
					FileSHA256:    []byte{0x05, 0x06},
					FileLength:    uint64Ptr(9),
				},
			},
		})
		if preserved, err := store.GetMessageByID("whatsapp:postupgrade-lit-photo"); err != nil || preserved == nil {
			t.Fatalf("post-upgrade literal [Photo] deleted: %+v, %v", preserved, err)
		}
		if convo, err := store.GetConversation(convID); err != nil || convo.Tab != db.TabInbox {
			t.Fatalf("after real image convo = %+v, %v; want TabInbox", convo, err)
		}
	})

	t.Run("seeded unmarked pre-upgrade placeholder merges without duplicate or reopening archive", func(t *testing.T) {
		bridge, store := lidAddressTestStoreBridge(t, nil)
		peer := watypes.NewJID("15551230003", watypes.DefaultUserServer)
		convID := waConversationID(peer)
		if err := store.UpsertConversation(&db.Conversation{
			ConversationID: convID,
			Name:           "Legacy Placeholder",
			LastMessageTS:  100,
			Tab:            db.TabArchive,
			ArchivedTS:     100,
			SourcePlatform: "whatsapp",
		}); err != nil {
			t.Fatalf("UpsertConversation: %v", err)
		}
		// Seed unmarked pre-upgrade placeholder (MediaPlaceholder=false, LiteralText=false).
		if err := store.UpsertMessage(&db.Message{
			MessageID:      "whatsapp:legacy-unmarked-placeholder",
			ConversationID: convID,
			SenderName:     "Peer",
			SenderNumber:   "+" + peer.User,
			Body:           "[Photo]",
			TimestampMS:    200,
			SourcePlatform: "whatsapp",
			SourceID:       "legacy-unmarked-placeholder",
		}); err != nil {
			t.Fatalf("UpsertMessage: %v", err)
		}

		bridge.handleMessage(&waevents.Message{
			Info: watypes.MessageInfo{
				MessageSource: watypes.MessageSource{Chat: peer, Sender: peer},
				ID:            "hydrated-image-200",
				Timestamp:     time.UnixMilli(200),
			},
			Message: &waE2E.Message{
				ImageMessage: &waE2E.ImageMessage{
					Mimetype:      strPtr("image/jpeg"),
					URL:           strPtr("https://cdn.example.test/image"),
					DirectPath:    strPtr("/mms/image"),
					MediaKey:      []byte{0x01, 0x02},
					FileEncSHA256: []byte{0x03, 0x04},
					FileSHA256:    []byte{0x05, 0x06},
					FileLength:    uint64Ptr(9),
				},
			},
		})
		if oldPlaceholder, err := store.GetMessageByID("whatsapp:legacy-unmarked-placeholder"); err != nil || oldPlaceholder != nil {
			t.Fatalf("unmarked placeholder still present: %+v, err=%v", oldPlaceholder, err)
		}
		if hydrated, err := store.GetMessageByID("whatsapp:hydrated-image-200"); err != nil || hydrated == nil || hydrated.MediaID == "" {
			t.Fatalf("hydrated media row = %+v, err=%v; want stored media", hydrated, err)
		}
		if convo, err := store.GetConversation(convID); err != nil || convo.Tab != db.TabArchive {
			t.Fatalf("after hydrated placeholder convo = %+v, err=%v; want TabArchive", convo, err)
		}
	})
	t.Run("pre-upgrade unmarked literal [Photo] text without LiteralText marker is merged and suppresses unarchive (pins main trade-off)", func(t *testing.T) {
		bridge, store := lidAddressTestStoreBridge(t, nil)
		peer := watypes.NewJID("15551230004", watypes.DefaultUserServer)
		convID := waConversationID(peer)
		if err := store.UpsertConversation(&db.Conversation{
			ConversationID: convID,
			Name:           "Pre-Upgrade Unmarked Literal Text",
			LastMessageTS:  100,
			Tab:            db.TabArchive,
			ArchivedTS:     100,
			SourcePlatform: "whatsapp",
		}); err != nil {
			t.Fatalf("UpsertConversation: %v", err)
		}
		// Pre-upgrade rows have identical DB columns whether they came from literal
		// "[Photo]" text or an unavailable media placeholder (MediaPlaceholder=false,
		// LiteralText=false). Pinning main's unmarked-alias trade-off: a captionless
		// same-ms/same-sender image deletes the unmarked row and keeps it archived.
		if err := store.UpsertMessage(&db.Message{
			MessageID:      "whatsapp:preupgrade-literal-no-flag",
			ConversationID: convID,
			SenderName:     "Peer",
			SenderNumber:   "+" + peer.User,
			Body:           "[Photo]",
			TimestampMS:    200,
			Status:         "delivered",
			SourcePlatform: "whatsapp",
			SourceID:       "preupgrade-literal-no-flag",
		}); err != nil {
			t.Fatalf("UpsertMessage: %v", err)
		}

		bridge.handleMessage(&waevents.Message{
			Info: watypes.MessageInfo{
				MessageSource: watypes.MessageSource{Chat: peer, Sender: peer},
				ID:            "captionless-image-200",
				Timestamp:     time.UnixMilli(200),
			},
			Message: &waE2E.Message{
				ImageMessage: &waE2E.ImageMessage{
					Mimetype:      strPtr("image/jpeg"),
					URL:           strPtr("https://cdn.example.test/image"),
					DirectPath:    strPtr("/mms/image"),
					MediaKey:      []byte{0x01, 0x02},
					FileEncSHA256: []byte{0x03, 0x04},
					FileSHA256:    []byte{0x05, 0x06},
					FileLength:    uint64Ptr(9),
				},
			},
		})
		if oldLit, err := store.GetMessageByID("whatsapp:preupgrade-literal-no-flag"); err != nil || oldLit != nil {
			t.Fatalf("unmarked pre-upgrade literal row still present: %+v, err=%v", oldLit, err)
		}
		if img, err := store.GetMessageByID("whatsapp:captionless-image-200"); err != nil || img == nil || img.MediaID == "" {
			t.Fatalf("captionless image row = %+v, err=%v; want stored media", img, err)
		}
		if convo, err := store.GetConversation(convID); err != nil || convo.Tab != db.TabArchive {
			t.Fatalf("after unmarked same-ms image convo = %+v, err=%v; want TabArchive", convo, err)
		}
	})
}

func TestHandleMessageAndUpsertGroupConversationWithIngressPreservesRecency(t *testing.T) {
	const msgTSMS = int64(1700000000000)
	group := watypes.NewJID("120363099988877766", watypes.GroupServer)
	peer := watypes.NewJID("15551239999", watypes.DefaultUserServer)
	convID := waConversationID(group)

	for iter := 0; iter < 8; iter++ {
		bridge, store := lidAddressTestStoreBridge(t, nil)
		id := watypes.MessageID("group-race-" + string(rune('a'+iter)))
		evt := &waevents.Message{
			Info: watypes.MessageInfo{
				MessageSource: watypes.MessageSource{Chat: group, Sender: peer, IsGroup: true},
				ID:            id,
				PushName:      "Peer",
				Timestamp:     time.UnixMilli(msgTSMS),
			},
			Message: &waE2E.Message{Conversation: strPtr("hello group")},
		}

		var wg sync.WaitGroup
		start := make(chan struct{})
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			bridge.handleMessage(evt)
		}()
		go func() {
			defer wg.Done()
			<-start
			_, _, _ = bridge.upsertGroupConversationWithIngress(group, "Weekend Plans", groupUpsertOptions{
				subjectMode:     subjectModeHistory,
				createIfMissing: true,
			}, 0)
		}()
		close(start)
		wg.Wait()

		convo, err := store.GetConversation(convID)
		if err != nil || convo == nil {
			t.Fatalf("iter %d GetConversation(): (%+v, %v)", iter, convo, err)
		}
		if convo.LastMessageTS != msgTSMS || convo.LastMessageUS != msgTSMS*1000 {
			t.Fatalf("iter %d lost recency after concurrent group upsert: LastMessageTS=%d LastMessageUS=%d, want %d/%d", iter, convo.LastMessageTS, convo.LastMessageUS, msgTSMS, msgTSMS*1000)
		}
	}
}
