package v2read

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/readsource"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
)

const sourceTestTimeMS int64 = 2_000_000_000_000

var _ readsource.ReadSource = (*Source)(nil)

func TestSourceMapsConversationAndMessagesToLegacyDTOs(t *testing.T) {
	store, messages, source := openSourceTestStore(t)
	seedSourceAccount(t, store, "google-account", "google_messages")
	seedSourceConversation(t, store, sqlite.Conversation{
		ConversationID:       "conversation-google",
		AccountID:            "google-account",
		RemoteConversationID: "remote-google",
		Kind:                 sqlite.ConversationKindGroup,
		Title:                "Byte-exact group",
		NotificationMode:     sqlite.NotificationModeMuted,
		IsFavorite:           true,
		LastMessageAtMS:      300,
	})
	identity := sqlite.Identity{
		IdentityID:     "identity-alice",
		AccountID:      "google-account",
		Kind:           sqlite.IdentityKind("e164"),
		CanonicalValue: "+15550000001",
		RawValue:       "+1 (555) 000-0001",
		DisplayName:    "Alice",
		MetadataJSON:   `{}`,
		CreatedAtMS:    sourceTestTimeMS,
		UpdatedAtMS:    sourceTestTimeMS,
	}
	if err := store.UpsertIdentity(identity); err != nil {
		t.Fatalf("UpsertIdentity(): %v", err)
	}
	if err := store.ReplaceConversationParticipants(
		"conversation-google",
		[]sqlite.ConversationParticipant{{
			AccountID:      "google-account",
			ConversationID: "conversation-google",
			IdentityID:     identity.IdentityID,
			Role:           sqlite.ParticipantRoleMember,
			DisplayName:    "Alice in group",
			IsActive:       true,
		}},
	); err != nil {
		t.Fatalf("ReplaceConversationParticipants(): %v", err)
	}

	replyRemoteID := "remote-parent"
	incoming := sqlite.Message{
		MessageID:        "message-incoming",
		ConversationID:   "conversation-google",
		AccountID:        "google-account",
		RemoteMessageID:  "remote-incoming",
		SenderIdentityID: stringPointer(identity.IdentityID),
		Direction:        sqlite.MessageDirectionIncoming,
		Body:             "body\x00kept byte-for-byte",
		ReplyToRemoteID:  &replyRemoteID,
		State:            sqlite.MessageStateEdited,
		OccurredAtMS:     200,
	}
	size := int64(123)
	importSourceMessage(t, messages, incoming, sqlite.MessageAttachment{
		Ordinal:   0,
		RemoteID:  "remote-media",
		RemoteRef: []byte("opaque"),
		Filename:  "photo.png",
		MIME:      "image/png",
		SizeBytes: &size,
	})
	outgoing := sqlite.Message{
		MessageID:       "message-outgoing",
		ConversationID:  "conversation-google",
		AccountID:       "google-account",
		RemoteMessageID: "remote-outgoing",
		Direction:       sqlite.MessageDirectionOutgoing,
		Body:            "sent by me",
		State:           sqlite.MessageStateActive,
		OccurredAtMS:    300,
	}
	importSourceMessage(t, messages, outgoing)
	reactions, err := sqlite.NewReactionRepository(store, func() time.Time { return time.UnixMilli(sourceTestTimeMS) })
	if err != nil {
		t.Fatalf("NewReactionRepository(): %v", err)
	}
	for _, reaction := range []sqlite.ReactionApply{
		{
			AccountID: "google-account", ConversationID: "conversation-google", MessageID: incoming.MessageID,
			ReactorKey: identity.IdentityID, ReactorIdentityID: stringPointer(identity.IdentityID),
			ReactorLabel: identity.RawValue, Emoji: "👍", Action: bridge.ReactionAdd, OccurredAtMS: 201,
		},
		{
			AccountID: "google-account", ConversationID: "conversation-google", MessageID: incoming.MessageID,
			ReactorKey: "self", ReactorIsSelf: true, ReactorLabel: "me",
			Emoji: "❤️", Action: bridge.ReactionAdd, OccurredAtMS: 202,
		},
		{
			AccountID: "google-account", ConversationID: "conversation-google", MessageID: incoming.MessageID,
			ReactorKey: "removed", ReactorLabel: "gone", Emoji: "😂", Action: bridge.ReactionAdd, OccurredAtMS: 203,
		},
		{
			AccountID: "google-account", ConversationID: "conversation-google", MessageID: incoming.MessageID,
			ReactorKey: "removed", ReactorLabel: "gone", Action: bridge.ReactionRemove, OccurredAtMS: 204,
		},
	} {
		if _, err := reactions.ApplyReaction(context.Background(), reaction); err != nil {
			t.Fatalf("ApplyReaction(%q): %v", reaction.ReactorKey, err)
		}
	}

	conversation, err := source.GetConversation("conversation-google")
	if err != nil {
		t.Fatalf("GetConversation(): %v", err)
	}
	if conversation.ConversationID != "conversation-google" ||
		conversation.Name != "Byte-exact group" ||
		!conversation.IsGroup ||
		conversation.LastMessageTS != 300 ||
		conversation.SourcePlatform != "sms" ||
		!conversation.IsFavorite ||
		conversation.NotificationMode != "muted" ||
		conversation.UnreadCount != 0 ||
		conversation.Tab != "" {
		t.Fatalf("mapped conversation = %+v", conversation)
	}
	if _, err := source.GetConversation("missing"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("GetConversation(missing) error = %v, want sql.ErrNoRows", err)
	}
	var participants []struct {
		Name   string `json:"name"`
		Number string `json:"number"`
	}
	if err := json.Unmarshal([]byte(conversation.Participants), &participants); err != nil {
		t.Fatalf("decode Participants %q: %v", conversation.Participants, err)
	}
	if got, want := participants, []struct {
		Name   string `json:"name"`
		Number string `json:"number"`
	}{{Name: "Alice in group", Number: "+15550000001"}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("participants = %+v, want %+v", got, want)
	}

	gotMessages, err := source.GetMessagesByConversation("conversation-google", 10)
	if err != nil {
		t.Fatalf("GetMessagesByConversation(): %v", err)
	}
	if len(gotMessages) != 2 {
		t.Fatalf("mapped messages = %d, want 2: %+v", len(gotMessages), gotMessages)
	}
	gotOutgoing := gotMessages[0]
	if gotOutgoing.MessageID != outgoing.MessageID ||
		!gotOutgoing.IsFromMe ||
		gotOutgoing.SenderName != "" ||
		gotOutgoing.SenderNumber != "" ||
		gotOutgoing.SourcePlatform != "sms" ||
		gotOutgoing.SourceID != outgoing.RemoteMessageID {
		t.Fatalf("mapped outgoing = %+v", gotOutgoing)
	}
	gotIncoming := gotMessages[1]
	if gotIncoming.MessageID != incoming.MessageID ||
		gotIncoming.ConversationID != incoming.ConversationID ||
		gotIncoming.Body != incoming.Body ||
		gotIncoming.TimestampMS != incoming.OccurredAtMS ||
		gotIncoming.IsFromMe ||
		gotIncoming.SenderName != identity.DisplayName ||
		gotIncoming.SenderNumber != identity.CanonicalValue ||
		gotIncoming.SourcePlatform != "sms" ||
		gotIncoming.SourceID != incoming.RemoteMessageID ||
		gotIncoming.ReplyToID != replyRemoteID ||
		gotIncoming.MediaID != "v2msg:message-incoming:0" ||
		gotIncoming.MimeType != "image/png" ||
		gotIncoming.Status != "" ||
		gotIncoming.Reactions != `[{"emoji":"👍","count":1,"actors":["+15550000001"]},{"emoji":"❤️","count":1,"actors":["me"]}]` {
		t.Fatalf("mapped incoming = %+v", gotIncoming)
	}
}

func TestSourceCrossAccountRecencyPaginationAndLIKEFilters(t *testing.T) {
	store, messages, source := openSourceTestStore(t)
	seedSourceAccount(t, store, "google-account", "google_messages")
	seedSourceAccount(t, store, "whatsapp-account", "whatsmeow")
	seedSourceConversation(t, store, sqlite.Conversation{
		ConversationID:       "conversation-google",
		AccountID:            "google-account",
		RemoteConversationID: "remote-google",
		Kind:                 sqlite.ConversationKindDirect,
		Title:                "Google",
		NotificationMode:     sqlite.NotificationModeAll,
		LastMessageAtMS:      500,
	})
	seedSourceConversation(t, store, sqlite.Conversation{
		ConversationID:       "conversation-whatsapp",
		AccountID:            "whatsapp-account",
		RemoteConversationID: "remote-whatsapp",
		Kind:                 sqlite.ConversationKindDirect,
		Title:                "WhatsApp",
		NotificationMode:     sqlite.NotificationModeAll,
		LastMessageAtMS:      500,
	})
	seedSourceConversation(t, store, sqlite.Conversation{
		ConversationID:       "conversation-old",
		AccountID:            "google-account",
		RemoteConversationID: "remote-old",
		Kind:                 sqlite.ConversationKindDirect,
		Title:                "Old",
		NotificationMode:     sqlite.NotificationModeAll,
		LastMessageAtMS:      100,
	})
	for _, identity := range []sqlite.Identity{
		{
			IdentityID:     "alice-google",
			AccountID:      "google-account",
			Kind:           sqlite.IdentityKind("e164"),
			CanonicalValue: "+15550000001",
			RawValue:       "+15550000001",
			DisplayName:    "Alice",
			MetadataJSON:   `{}`,
			CreatedAtMS:    sourceTestTimeMS,
			UpdatedAtMS:    sourceTestTimeMS,
		},
		{
			IdentityID:     "bob-google",
			AccountID:      "google-account",
			Kind:           sqlite.IdentityKind("e164"),
			CanonicalValue: "+15550000002",
			RawValue:       "+15550000002",
			DisplayName:    "Bob",
			MetadataJSON:   `{}`,
			CreatedAtMS:    sourceTestTimeMS,
			UpdatedAtMS:    sourceTestTimeMS,
		},
	} {
		if err := store.UpsertIdentity(identity); err != nil {
			t.Fatalf("UpsertIdentity(%q): %v", identity.IdentityID, err)
		}
	}

	for _, item := range []struct {
		id       string
		ts       int64
		body     string
		senderID string
	}{
		{id: "message-old", ts: 100, body: "Needle oldest", senderID: "alice-google"},
		{id: "message-tie-a", ts: 200, body: "needle from Bob", senderID: "bob-google"},
		{id: "message-tie-b", ts: 200, body: "NEEDLE from Alice", senderID: "alice-google"},
		{id: "message-new", ts: 300, body: "needle newest", senderID: "alice-google"},
	} {
		importSourceMessage(t, messages, sqlite.Message{
			MessageID:        item.id,
			ConversationID:   "conversation-google",
			AccountID:        "google-account",
			RemoteMessageID:  "remote-" + item.id,
			SenderIdentityID: stringPointer(item.senderID),
			Direction:        sqlite.MessageDirectionIncoming,
			Body:             item.body,
			State:            sqlite.MessageStateActive,
			OccurredAtMS:     item.ts,
		})
	}

	conversations, err := source.ListConversations(3)
	if err != nil {
		t.Fatalf("ListConversations(): %v", err)
	}
	assertConversationIDs(
		t,
		conversations,
		"conversation-google",
		"conversation-whatsapp",
		"conversation-old",
	)

	latest, err := source.GetMessagesByConversation("conversation-google", 3)
	if err != nil {
		t.Fatalf("GetMessagesByConversation(): %v", err)
	}
	assertMessageIDs(t, latest, "message-new", "message-tie-b", "message-tie-a")
	before, err := source.GetMessagesByConversationBefore(
		"conversation-google", 200, "message-tie-b", 10,
	)
	if err != nil {
		t.Fatalf("GetMessagesByConversationBefore(): %v", err)
	}
	assertMessageIDs(t, before, "message-tie-a", "message-old")
	after, err := source.GetMessagesByConversationAfter(
		"conversation-google", 200, "message-tie-a", 10,
	)
	if err != nil {
		t.Fatalf("GetMessagesByConversationAfter(): %v", err)
	}
	assertMessageIDs(t, after, "message-tie-b", "message-new")
	around, err := source.GetMessagesAroundMessage(
		"conversation-google", "message-tie-b", 2, 1,
	)
	if err != nil {
		t.Fatalf("GetMessagesAroundMessage(): %v", err)
	}
	assertMessageIDs(t, around, "message-old", "message-tie-a", "message-tie-b", "message-new")
	if _, err := source.GetMessagesAroundMessage(
		"conversation-whatsapp", "message-tie-b", 1, 1,
	); !errors.Is(err, db.ErrMessageNotFound) {
		t.Fatalf("wrong-conversation around error = %v, want db.ErrMessageNotFound", err)
	}

	searchResults, err := source.SearchMessagesFiltered("needle", db.SearchFilter{
		Phone:          "+15550000001",
		ConversationID: "conversation-google",
		SinceMS:        150,
		UntilMS:        350,
		Limit:          10,
	})
	if err != nil {
		t.Fatalf("SearchMessagesFiltered(): %v", err)
	}
	assertMessageIDs(t, searchResults, "message-new", "message-tie-b")
}

func TestSourceStatsCountsLatestAndPreviewsPageAllMessages(t *testing.T) {
	store, messages, source := openSourceTestStore(t)
	seedSourceAccount(t, store, "google-account", "google_messages")
	seedSourceAccount(t, store, "whatsapp-account", "whatsmeow")
	seedSourceConversation(t, store, sqlite.Conversation{
		ConversationID:       "conversation-google",
		AccountID:            "google-account",
		RemoteConversationID: "remote-google",
		Kind:                 sqlite.ConversationKindDirect,
		Title:                "Google",
		NotificationMode:     sqlite.NotificationModeAll,
		LastMessageAtMS:      1_000,
	})
	seedSourceConversation(t, store, sqlite.Conversation{
		ConversationID:       "conversation-google-empty",
		AccountID:            "google-account",
		RemoteConversationID: "remote-google-empty",
		Kind:                 sqlite.ConversationKindDirect,
		Title:                "Empty",
		NotificationMode:     sqlite.NotificationModeAll,
	})
	seedSourceConversation(t, store, sqlite.Conversation{
		ConversationID:       "conversation-whatsapp",
		AccountID:            "whatsapp-account",
		RemoteConversationID: "remote-whatsapp",
		Kind:                 sqlite.ConversationKindDirect,
		Title:                "WhatsApp",
		NotificationMode:     sqlite.NotificationModeAll,
		LastMessageAtMS:      2_000,
	})

	for index := 0; index < sourceMessagePageSize+1; index++ {
		direction := sqlite.MessageDirectionIncoming
		if index == sourceMessagePageSize {
			direction = sqlite.MessageDirectionOutgoing
		}
		body := fmt.Sprintf("message %03d", index)
		if index == sourceMessagePageSize {
			body = "  Latest\n  outgoing   preview  "
		}
		importSourceMessage(t, messages, sqlite.Message{
			MessageID:       fmt.Sprintf("google-message-%03d", index),
			ConversationID:  "conversation-google",
			AccountID:       "google-account",
			RemoteMessageID: fmt.Sprintf("remote-google-%03d", index),
			Direction:       direction,
			Body:            body,
			State:           sqlite.MessageStateActive,
			OccurredAtMS:    int64(index + 1),
		})
	}
	whatsapp := sqlite.Message{
		MessageID:       "whatsapp-message",
		ConversationID:  "conversation-whatsapp",
		AccountID:       "whatsapp-account",
		RemoteMessageID: "remote-whatsapp-message",
		Direction:       sqlite.MessageDirectionIncoming,
		State:           sqlite.MessageStateActive,
		OccurredAtMS:    2_000,
	}
	importSourceMessage(t, messages, whatsapp, sqlite.MessageAttachment{
		Ordinal:   0,
		RemoteID:  "remote-video",
		RemoteRef: []byte("video-ref"),
		Filename:  "clip.mp4",
		MIME:      "video/mp4",
	})

	wantSMSMessages := sourceMessagePageSize + 1
	for _, test := range []struct {
		platform string
		want     int
	}{
		{platform: "", want: wantSMSMessages + 1},
		{platform: "sms", want: wantSMSMessages},
		{platform: "whatsapp", want: 1},
		{platform: "signal", want: 0},
	} {
		got, err := source.MessageCount(test.platform)
		if err != nil {
			t.Fatalf("MessageCount(%q): %v", test.platform, err)
		}
		if got != test.want {
			t.Fatalf("MessageCount(%q) = %d, want %d", test.platform, got, test.want)
		}
	}
	for _, test := range []struct {
		platform string
		want     int
	}{
		{platform: "", want: 3},
		{platform: "sms", want: 2},
		{platform: "whatsapp", want: 1},
		{platform: "signal", want: 0},
	} {
		got, err := source.ConversationCount(test.platform)
		if err != nil {
			t.Fatalf("ConversationCount(%q): %v", test.platform, err)
		}
		if got != test.want {
			t.Fatalf("ConversationCount(%q) = %d, want %d", test.platform, got, test.want)
		}
	}
	latestSMS, err := source.LatestTimestamp("sms")
	if err != nil {
		t.Fatalf("LatestTimestamp(sms): %v", err)
	}
	if latestSMS != int64(sourceMessagePageSize+1) {
		t.Fatalf("LatestTimestamp(sms) = %d, want %d", latestSMS, sourceMessagePageSize+1)
	}
	latestMissing, err := source.LatestTimestamp("signal")
	if err != nil {
		t.Fatalf("LatestTimestamp(signal): %v", err)
	}
	if latestMissing != 0 {
		t.Fatalf("LatestTimestamp(signal) = %d, want 0", latestMissing)
	}

	stats, err := source.PlatformStats()
	if err != nil {
		t.Fatalf("PlatformStats(): %v", err)
	}
	wantStats := []db.PlatformStat{
		{Platform: "whatsapp", Count: 1, LatestMS: 2_000, LatestRecvMS: 2_000},
		{
			Platform:     "sms",
			Count:        wantSMSMessages,
			LatestMS:     int64(sourceMessagePageSize + 1),
			LatestRecvMS: int64(sourceMessagePageSize),
		},
	}
	if !reflect.DeepEqual(stats, wantStats) {
		t.Fatalf("PlatformStats() = %+v, want %+v", stats, wantStats)
	}

	previews, err := source.LatestConversationPreviews([]string{
		" conversation-google ",
		"conversation-whatsapp",
		"conversation-google-empty",
		"conversation-google",
		"",
	})
	if err != nil {
		t.Fatalf("LatestConversationPreviews(): %v", err)
	}
	wantPreviews := map[string]string{
		"conversation-google":   "You: Latest outgoing preview",
		"conversation-whatsapp": "Video",
	}
	if !reflect.DeepEqual(previews, wantPreviews) {
		t.Fatalf("LatestConversationPreviews() = %#v, want %#v", previews, wantPreviews)
	}
}

func TestPlatformForBridgeKey(t *testing.T) {
	for _, test := range []struct {
		bridgeKey string
		want      string
	}{
		{bridgeKey: "google_messages", want: "sms"},
		{bridgeKey: "whatsmeow", want: "whatsapp"},
		{bridgeKey: "signal_cli", want: "signal"},
		{bridgeKey: "gchat", want: "gchat"},
		{bridgeKey: "imessage", want: "imessage"},
		{bridgeKey: "custom_bridge", want: "custom_bridge"},
	} {
		t.Run(test.bridgeKey, func(t *testing.T) {
			if got := platformForBridgeKey(test.bridgeKey); got != test.want {
				t.Fatalf("platformForBridgeKey(%q) = %q, want %q", test.bridgeKey, got, test.want)
			}
		})
	}
}

func openSourceTestStore(t *testing.T) (*sqlite.Store, *sqlite.MessageRepository, *Source) {
	t.Helper()
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "store.sqlite3"))
	if err != nil {
		t.Fatalf("sqlite.Open(): %v", err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("store.Close(): %v", err)
		}
	})
	messages, err := sqlite.NewMessageRepository(
		store,
		func() time.Time { return time.UnixMilli(sourceTestTimeMS) },
	)
	if err != nil {
		t.Fatalf("NewMessageRepository(): %v", err)
	}
	return store, messages, New(store)
}

func seedSourceAccount(t *testing.T, store *sqlite.Store, accountID, bridgeKey string) {
	t.Helper()
	if err := store.UpsertAccount(sqlite.Account{
		AccountID:   accountID,
		BridgeKey:   bridgeKey,
		DisplayName: accountID,
		Mode:        sqlite.AccountModeLive,
		Enabled:     true,
		ConfigJSON:  `{}`,
		CreatedAtMS: sourceTestTimeMS,
		UpdatedAtMS: sourceTestTimeMS,
	}); err != nil {
		t.Fatalf("UpsertAccount(%q): %v", accountID, err)
	}
}

func seedSourceConversation(t *testing.T, store *sqlite.Store, conversation sqlite.Conversation) {
	t.Helper()
	if conversation.MetadataJSON == "" {
		conversation.MetadataJSON = `{}`
	}
	if conversation.CreatedAtMS == 0 {
		conversation.CreatedAtMS = sourceTestTimeMS
	}
	if conversation.UpdatedAtMS == 0 {
		conversation.UpdatedAtMS = sourceTestTimeMS
	}
	if err := store.UpsertConversation(conversation); err != nil {
		t.Fatalf("UpsertConversation(%q): %v", conversation.ConversationID, err)
	}
}

func importSourceMessage(
	t *testing.T,
	repository *sqlite.MessageRepository,
	message sqlite.Message,
	attachments ...sqlite.MessageAttachment,
) {
	t.Helper()
	if err := repository.ImportMessage(context.Background(), sqlite.MessageProjection{
		Message:     message,
		Attachments: attachments,
	}); err != nil {
		t.Fatalf("ImportMessage(%q): %v", message.MessageID, err)
	}
}

func assertConversationIDs(t *testing.T, conversations []*db.Conversation, want ...string) {
	t.Helper()
	if len(conversations) != len(want) {
		t.Fatalf("conversation IDs = %d rows %+v, want %d %v", len(conversations), conversations, len(want), want)
	}
	for i, wantID := range want {
		if conversations[i].ConversationID != wantID {
			t.Fatalf("conversation ID %d = %q, want %q", i, conversations[i].ConversationID, wantID)
		}
	}
}

func assertMessageIDs(t *testing.T, messages []*db.Message, want ...string) {
	t.Helper()
	if len(messages) != len(want) {
		t.Fatalf("message IDs = %d rows %+v, want %d %v", len(messages), messages, len(want), want)
	}
	for i, wantID := range want {
		if messages[i].MessageID != wantID {
			t.Fatalf("message ID %d = %q, want %q", i, messages[i].MessageID, wantID)
		}
	}
}

func stringPointer(value string) *string {
	return &value
}

func TestFormatLastMessagePreviewMatchesLegacyRules(t *testing.T) {
	long := strings.Repeat("界", 130)
	got := formatLastMessagePreview(long, "", "", false)
	if runes := []rune(got); len(runes) != 120 || runes[len(runes)-1] != '…' {
		t.Fatalf("long preview = %q (%d runes), want 120 runes ending ellipsis", got, len([]rune(got)))
	}
	if got := formatLastMessagePreview("", "v2msg:m:0", "audio/ogg", true); got != "You: Audio" {
		t.Fatalf("audio preview = %q, want %q", got, "You: Audio")
	}
}

func TestSourceMarksAttachmentsThePlatformNeverDelivered(t *testing.T) {
	store, messages, source := openSourceTestStore(t)
	seedSourceAccount(t, store, "signal-account", "signal_cli")
	seedSourceConversation(t, store, sqlite.Conversation{
		ConversationID:       "conversation-signal",
		AccountID:            "signal-account",
		RemoteConversationID: "signal:+15550000002",
		Kind:                 sqlite.ConversationKindDirect,
		Title:                "Sam",
		NotificationMode:     sqlite.NotificationModeAll,
	})
	text := func(value string) *string { return &value }
	for index, lastError := range []*string{
		nil,
		text("download_media: transient: Signal is not connected"),
		text(sqlite.ReceiveAttachmentErrorPrefix + "java.io.IOException: Connection reset"),
		text(sqlite.UnavailableAttachmentErrorPrefix + "media gone"),
	} {
		importSourceMessage(t, messages, sqlite.Message{
			MessageID:       fmt.Sprintf("message-%d", index),
			ConversationID:  "conversation-signal",
			AccountID:       "signal-account",
			RemoteMessageID: fmt.Sprintf("remote-%d", index),
			Direction:       sqlite.MessageDirectionIncoming,
			State:           sqlite.MessageStateActive,
			OccurredAtMS:    int64(100 + index),
		}, sqlite.MessageAttachment{Ordinal: 0, RemoteID: fmt.Sprintf("att-%d.html", index), MIME: "text/html", LastError: lastError})
	}

	read := func() map[string]string {
		t.Helper()
		rows, err := source.GetMessagesByConversation("conversation-signal", 10)
		if err != nil {
			t.Fatalf("GetMessagesByConversation(): %v", err)
		}
		got := map[string]string{}
		for _, row := range rows {
			if row.MediaID == "" {
				t.Fatalf("message %s lost its MediaID", row.MessageID)
			}
			got[row.MessageID] = row.MediaUnavailable
		}
		return got
	}

	// The rows were written at sourceTestTimeMS; within the hour the mark
	// stands.
	source.now = func() time.Time { return time.UnixMilli(sourceTestTimeMS).Add(30 * time.Minute) }
	want := map[string]string{
		"message-0": "",
		"message-1": "",
		"message-2": "", // a receive-time report alone does not mark it
		"message-3": "media gone",
	}
	if got := read(); !reflect.DeepEqual(got, want) {
		t.Fatalf("MediaUnavailable by message = %#v, want %#v", got, want)
	}
	// Past it, the attachment reads as downloadable again, so the UI fetches
	// it and that fetch re-checks the transport.
	source.now = func() time.Time {
		return time.UnixMilli(sourceTestTimeMS).Add(sqlite.UnavailableAttachmentRecheckAfter)
	}
	want["message-3"] = ""
	if got := read(); !reflect.DeepEqual(got, want) {
		t.Fatalf("MediaUnavailable after the mark's window = %#v, want %#v", got, want)
	}
}

func TestSourceResolvesReplyToLocalMessageID(t *testing.T) {
	store, messages, source := openSourceTestStore(t)
	seedSourceAccount(t, store, "signal-account", "signal_cli")
	seedSourceConversation(t, store, sqlite.Conversation{
		ConversationID:       "conv-signal-dm",
		AccountID:            "signal-account",
		RemoteConversationID: "signal:+15559997777",
		Kind:                 sqlite.ConversationKindDirect,
		Title:                "Peer",
		NotificationMode:     sqlite.NotificationModeAll,
		LastMessageAtMS:      400,
	})
	outbox, err := sqlite.NewOutboxRepository(store, func() time.Time { return time.UnixMilli(sourceTestTimeMS) })
	if err != nil {
		t.Fatalf("NewOutboxRepository(): %v", err)
	}
	parent := sqlite.Message{
		MessageID:       "msg-local-parent",
		ConversationID:  "conv-signal-dm",
		AccountID:       "signal-account",
		RemoteMessageID: "remote-hash-parent",
		Direction:       sqlite.MessageDirectionIncoming,
		Body:            "original parent body",
		State:           sqlite.MessageStateActive,
		OccurredAtMS:    100,
	}
	replyRemote := parent.RemoteMessageID
	reply := sqlite.Message{
		MessageID:       "msg-local-reply",
		ConversationID:  "conv-signal-dm",
		AccountID:       "signal-account",
		RemoteMessageID: "remote-hash-reply",
		Direction:       sqlite.MessageDirectionIncoming,
		Body:            "reply referencing parent",
		ReplyToRemoteID: &replyRemote,
		State:           sqlite.MessageStateActive,
		OccurredAtMS:    200,
	}
	missingRemote := "remote-parent-not-stored"
	dangling := sqlite.Message{
		MessageID:       "msg-local-dangling",
		ConversationID:  "conv-signal-dm",
		AccountID:       "signal-account",
		RemoteMessageID: "remote-hash-dangling",
		Direction:       sqlite.MessageDirectionIncoming,
		Body:            "reply whose parent is absent",
		ReplyToRemoteID: &missingRemote,
		State:           sqlite.MessageStateActive,
		OccurredAtMS:    300,
	}
	importSourceMessage(t, messages, parent)
	importSourceMessage(t, messages, reply)
	importSourceMessage(t, messages, dangling)

	// Pending outgoing parent enqueued under provisional transport_request_id
	// "req-pending-parent", then renamed to its final platform remote ID after
	// confirmation while a reply still references the provisional ID.
	const provisionalReqID = "req-pending-parent"
	if _, _, err := outbox.EnqueueOutgoingMessage(context.Background(), sqlite.NewOutboxItem{
		OutboxID:           "outbox-pending-parent",
		AccountID:          "signal-account",
		ConversationID:     "conv-signal-dm",
		Kind:               sqlite.OutboxKindText,
		IdempotencyKey:     "key-pending-parent",
		PayloadHash:        "hash-pending-parent",
		Operation:          "send_text",
		LocalMessageID:     "msg-local-pending-parent",
		TransportRequestID: provisionalReqID,
	}, sqlite.Message{
		MessageID:       "msg-local-pending-parent",
		ConversationID:  "conv-signal-dm",
		AccountID:       "signal-account",
		RemoteMessageID: provisionalReqID,
		Direction:       sqlite.MessageDirectionOutgoing,
		Body:            "pending parent now confirmed",
		State:           sqlite.MessageStateActive,
		OccurredAtMS:    350,
	}); err != nil {
		t.Fatalf("EnqueueOutgoingMessage(): %v", err)
	}
	// Confirm the outbox item so transport confirmation replaces
	// remote_message_id on the parent row while the reply keeps the provisional
	// transport request ID.
	leases, err := outbox.LeaseDue(context.Background(), sqlite.LeaseRequest{
		Owner:    "test",
		Now:      time.UnixMilli(sourceTestTimeMS),
		Duration: time.Minute,
		Limit:    10,
	})
	if err != nil || len(leases) != 1 || leases[0].LeaseToken == nil {
		t.Fatalf("LeaseDue(): (%+v, %v)", leases, err)
	}
	if err := outbox.MarkTransportCalled(context.Background(), sqlite.Attempt{
		OutboxID:   "outbox-pending-parent",
		LeaseToken: *leases[0].LeaseToken,
	}); err != nil {
		t.Fatalf("MarkTransportCalled(): %v", err)
	}
	if err := outbox.Confirm(context.Background(), sqlite.Confirmation{
		OutboxID:       "outbox-pending-parent",
		LeaseToken:     *leases[0].LeaseToken,
		ResultRemoteID: "1700000099999",
	}); err != nil {
		t.Fatalf("Confirm(): %v", err)
	}
	provisionalRef := provisionalReqID
	replyToPending := sqlite.Message{
		MessageID:       "msg-local-reply-pending",
		ConversationID:  "conv-signal-dm",
		AccountID:       "signal-account",
		RemoteMessageID: "remote-hash-reply-pending",
		Direction:       sqlite.MessageDirectionOutgoing,
		Body:            "reply referencing provisional parent",
		ReplyToRemoteID: &provisionalRef,
		State:           sqlite.MessageStateActive,
		OccurredAtMS:    400,
	}
	importSourceMessage(t, messages, replyToPending)

	// Full page: batch map resolves ReplyToID to the parent's local MessageID,
	// and the outbox alias fallback resolves the confirmed pending parent.
	rows, err := source.GetMessagesByConversation("conv-signal-dm", 10)
	if err != nil {
		t.Fatalf("GetMessagesByConversation(): %v", err)
	}
	byID := map[string]*db.Message{}
	for _, row := range rows {
		byID[row.MessageID] = row
	}
	if got := byID[reply.MessageID].ReplyToID; got != parent.MessageID {
		t.Fatalf("batch ReplyToID = %q, want parent local MessageID %q", got, parent.MessageID)
	}
	if got := byID[dangling.MessageID].ReplyToID; got != missingRemote {
		t.Fatalf("dangling ReplyToID = %q, want raw remote %q", got, missingRemote)
	}
	if got := byID[replyToPending.MessageID].ReplyToID; got != "msg-local-pending-parent" {
		t.Fatalf("confirmed pending-parent ReplyToID = %q, want %q", got, "msg-local-pending-parent")
	}

	// Narrow window excluding the parent: DB fallback still resolves ReplyToID
	// to the parent's local MessageID.
	window, err := source.GetMessagesByConversationsRange([]string{"conv-signal-dm"}, 190, 210, 5)
	if err != nil {
		t.Fatalf("GetMessagesByConversationsRange(): %v", err)
	}
	if len(window) != 1 || window[0].ReplyToID != parent.MessageID {
		t.Fatalf("narrow-window ReplyToID = %+v, want %q", window, parent.MessageID)
	}

	// Round 77 P2-4: A message whose raw remote ID equals a Signal pending-ACI
	// token must NOT poison the validated pending-reference cache, and non-Signal
	// accounts must treat that string as an ordinary remote ID.
	const aciA = "11111111-1111-4111-8111-111111111111"
	const aciB = "22222222-2222-4222-8222-222222222222"
	aciBVal := aciB
	pendingToken := sqlite.FormatSignalPendingACIReply(aciA, 777)
	importSourceMessage(t, messages, sqlite.Message{
		MessageID:       "msg-spoof-literal-token",
		ConversationID:  "conv-signal-dm",
		AccountID:       "signal-account",
		RemoteMessageID: pendingToken,
		Direction:       sqlite.MessageDirectionIncoming,
		Body:            "contradictory author B under literal token",
		SignalAuthorACI: &aciBVal,
		State:           sqlite.MessageStateActive,
		OccurredAtMS:    777,
	})
	importSourceMessage(t, messages, sqlite.Message{
		MessageID:       "msg-pending-aci-reply",
		ConversationID:  "conv-signal-dm",
		AccountID:       "signal-account",
		RemoteMessageID: "remote-pending-reply",
		Direction:       sqlite.MessageDirectionIncoming,
		Body:            "replying to pending ACI A",
		ReplyToRemoteID: &pendingToken,
		State:           sqlite.MessageStateActive,
		OccurredAtMS:    778,
	})
	rowsAfterToken, err := source.GetMessagesByConversation("conv-signal-dm", 20)
	if err != nil {
		t.Fatalf("GetMessagesByConversation(pending token collision): %v", err)
	}
	for _, r := range rowsAfterToken {
		if r.MessageID == "msg-pending-aci-reply" && r.ReplyToID != "" {
			t.Fatalf("pending-ACI reply bypassed validation via raw remote-ID cache: ReplyToID = %q, want \"\"", r.ReplyToID)
		}
	}

	// Round 78 P2-2: Pending-parent cache must key by excludeRemoteID so a
	// message X whose self-exclusion yields a miss never poisons a subsequent
	// message R quoting the same pending token in the same batch.
	const aciOrder = "33333333-3333-4333-8333-333333333333"
	aciOrderVal := aciOrder
	orderToken := sqlite.FormatSignalPendingACIReply(aciOrder, 850)
	importSourceMessage(t, messages, sqlite.Message{
		MessageID:       "msg-order-x",
		ConversationID:  "conv-signal-dm",
		AccountID:       "signal-account",
		RemoteMessageID: "remote-order-x",
		Direction:       sqlite.MessageDirectionIncoming,
		Body:            "X edited at 850 and self-referencing pending token",
		ReplyToRemoteID: &orderToken,
		SignalAuthorACI: &aciOrderVal,
		State:           sqlite.MessageStateEdited,
		OccurredAtMS:    800,
	})
	if err := messages.ImportMessage(context.Background(), sqlite.MessageProjection{
		Message: sqlite.Message{
			MessageID:       "msg-order-x",
			ConversationID:  "conv-signal-dm",
			AccountID:       "signal-account",
			RemoteMessageID: "remote-order-x",
			Direction:       sqlite.MessageDirectionIncoming,
			Body:            "X edited at 850 and self-referencing pending token",
			ReplyToRemoteID: &orderToken,
			SignalAuthorACI: &aciOrderVal,
			State:           sqlite.MessageStateEdited,
			OccurredAtMS:    800,
		},
		SignalEditTimesMS: []int64{850},
	}); err != nil {
		t.Fatalf("ImportMessage(msg-order-x edit time): %v", err)
	}
	importSourceMessage(t, messages, sqlite.Message{
		MessageID:       "msg-order-r",
		ConversationID:  "conv-signal-dm",
		AccountID:       "signal-account",
		RemoteMessageID: "remote-order-r",
		Direction:       sqlite.MessageDirectionIncoming,
		Body:            "R quoting pending token after X",
		ReplyToRemoteID: &orderToken,
		State:           sqlite.MessageStateActive,
		OccurredAtMS:    860,
	})
	rowsOrder, err := source.GetMessagesByConversation("conv-signal-dm", 30)
	if err != nil {
		t.Fatalf("GetMessagesByConversation(order-independence): %v", err)
	}
	orderByID := map[string]*db.Message{}
	for _, r := range rowsOrder {
		orderByID[r.MessageID] = r
	}
	if got := orderByID["msg-order-x"].ReplyToID; got != "" {
		t.Fatalf("self-quoting msg-order-x ReplyToID = %q, want \"\"", got)
	}
	if got := orderByID["msg-order-r"].ReplyToID; got != "msg-order-x" {
		t.Fatalf("msg-order-r ReplyToID = %q, want msg-order-x (cache contaminated by X's exclusion)", got)
	}
}
