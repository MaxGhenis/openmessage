package ingest

import (
	"context"
	"testing"
	"time"

	"go.mau.fi/mautrix-gmessages/pkg/libgm"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/freshness"
)

func TestGoogleDecoderFallsBackToAlternateIDFieldsForPreUpgradeFrames(t *testing.T) {
	now := time.UnixMilli(1796420000000)

	// Reproduce raw frames persisted by older builds (before libgm v0.2611
	// fillMissingIDs), where ConversationID and MessageID are empty on the wire
	// and live in SomeKindOfGroupID / AnotherMessageID instead.
	msg := &gmproto.Message{
		ConversationID: "",
		MessageID:      "",
		SomeKindOfGroupID: &gmproto.SomeKindOfGroupID{
			ConversationID: "2655",
		},
		AnotherMessageID: &gmproto.AnotherMessageID{
			MessageID: "msg-alt-9001",
		},
		Timestamp: now.UnixMicro(),
		MessageStatus: &gmproto.MessageStatus{
			Status: gmproto.MessageStatusType_INCOMING_COMPLETE,
		},
		MessageInfo: []*gmproto.MessageInfo{{
			Data: &gmproto.MessageInfo_MessageContent{
				MessageContent: &gmproto.MessageContent{Content: "Coffee Thursday?"},
			},
		}},
		Reactions: []*gmproto.ReactionEntry{{
			Data: &gmproto.ReactionData{Unicode: "👍"},
		}},
	}
	conv := &gmproto.Conversation{
		ConversationID: "",
		SomeKindOfGroupID: &gmproto.SomeKindOfGroupID{
			ConversationID: "2655",
		},
		Name: "Alex Rivera",
		Type: gmproto.ConversationType_RCS,
	}

	decoder := NewGoogleDecoder(nil)

	// 1. Live message frame
	msgRecord, err := GoogleMessageRecord("google-primary", 1, &libgm.WrappedMessage{Message: msg}, now)
	if err != nil {
		t.Fatalf("GoogleMessageRecord(): %v", err)
	}
	events, err := decoder.Decode(context.Background(), msgRecord)
	if err != nil {
		t.Fatalf("Decode(message): %v", err)
	}
	if len(events) < 2 {
		t.Fatalf("events = %d, want message + reaction", len(events))
	}
	if events[0].Kind != bridge.EventMessage || events[0].Message.RemoteConversationID != "2655" || events[0].Message.RemoteMessageID != "msg-alt-9001" {
		t.Fatalf("decoded message event = %+v, want conv=2655 msg=msg-alt-9001", events[0].Message)
	}
	if events[1].Kind != bridge.EventReaction || events[1].Reaction.RemoteConversationID != "2655" || events[1].Reaction.TargetRemoteMessageID != "msg-alt-9001" {
		t.Fatalf("decoded reaction event = %+v, want conv=2655 target=msg-alt-9001", events[1].Reaction)
	}

	// 2. Live conversation frame
	convRecord, err := GoogleConversationRecord("google-primary", 1, conv, now)
	if err != nil {
		t.Fatalf("GoogleConversationRecord(): %v", err)
	}
	convEvents, err := decoder.Decode(context.Background(), convRecord)
	if err != nil {
		t.Fatalf("Decode(conversation): %v", err)
	}
	if len(convEvents) != 1 || convEvents[0].Conversation.RemoteConversationID != "2655" {
		t.Fatalf("decoded conversation event = %+v, want conv=2655", convEvents)
	}

	// 3. History message frame carrying matching fallback-ID conversation snapshot
	histRecord, err := GoogleHistoryMessageRecord("google-primary", 1, "", conv, msg, now)
	if err != nil {
		t.Fatalf("GoogleHistoryMessageRecord(): %v", err)
	}
	histEvents, err := decoder.Decode(context.Background(), histRecord)
	if err != nil {
		t.Fatalf("Decode(history): %v", err)
	}
	if len(histEvents) < 2 || histEvents[0].Kind != bridge.EventConversation || histEvents[0].Conversation.RemoteConversationID != "2655" {
		t.Fatalf("decoded history conversation = %+v", histEvents)
	}
	if histEvents[1].Kind != bridge.EventMessage || histEvents[1].Message.RemoteConversationID != "2655" || histEvents[1].Message.RemoteMessageID != "msg-alt-9001" {
		t.Fatalf("decoded history message = %+v", histEvents[1].Message)
	}

	// 4. Transport summary / sms_path frame analyzer must also read fallback IDs
	transportEvents, stats := GoogleIncomingTransports([]GoogleInboxFrame{
		{ReceivedAt: now, Payload: convRecord.Payload},
		{ReceivedAt: now, Payload: msgRecord.Payload},
	})
	if stats.Conversations != 1 || stats.Messages != 1 {
		t.Fatalf("transport stats = %+v, want 1 conversation + 1 message", stats)
	}
	if len(transportEvents) != 1 || transportEvents[0].Transport != freshness.TransportRCS || stats.RCS != 1 {
		t.Fatalf("transport incoming events = %+v (stats=%+v), want 1 RCS event resolved via fallback conversation IDs", transportEvents, stats)
	}
}
