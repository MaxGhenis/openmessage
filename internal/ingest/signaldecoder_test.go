package ingest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/maxghenis/openmessage/internal/bridge"
	legacydb "github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/messaging"
	"github.com/maxghenis/openmessage/internal/migration"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
	"github.com/maxghenis/openmessage/internal/v2keys"
	"github.com/rs/zerolog"
)

const (
	signalDecoderAccountID = "signal-primary"
	signalSelf             = "+15551230000"
)

var signalDecoderReceivedAt = time.Date(2026, time.July, 17, 15, 30, 0, 0, time.UTC)

func TestSignalDecoderGoldenEnvelopes(t *testing.T) {
	const sourceACI = "11111111-2222-3333-4444-555555555555"
	directConversation := "signal:+15551234567"
	rawACIConversation := "signal:" + sourceACI
	groupConversation := "signal-group:group-token"
	directTimestamp := int64(1_700_000_000_123)
	groupTimestamp := int64(1_700_000_001_123)
	editTargetTimestamp := int64(1_700_000_000_123)
	sentTimestamp := int64(1_700_000_002_123)
	reactionTimestamp := int64(1_700_000_003_123)
	targetTimestamp := int64(1_700_000_000_999)

	groupRemoteRef := mustSignalJSON(t, signalDownloadOpaqueV1{
		Version:        1,
		Kind:           "remote",
		AttachmentID:   "att-42",
		ConversationID: groupConversation,
	})
	sentRemoteRef := mustSignalJSON(t, signalDownloadOpaqueV1{
		Version:        1,
		Kind:           "remote",
		AttachmentID:   "sent-att-7",
		ConversationID: groupConversation,
	})
	directSentRemoteRef := mustSignalJSON(t, signalDownloadOpaqueV1{
		Version:        1,
		Kind:           "remote",
		AttachmentID:   "sent-att-direct",
		ConversationID: directConversation,
	})
	directInboundRemoteRef := mustSignalJSON(t, signalDownloadOpaqueV1{
		Version:        1,
		Kind:           "remote",
		AttachmentID:   "inbound-att-direct",
		ConversationID: directConversation,
	})

	tests := []struct {
		name                string
		line                string
		resolvedSource      string
		resolvedDestination string
		want                []bridge.Event
	}{
		{
			name: "inbound direct prefers e164 source and displays body",
			line: `{"account":"+15551230000","envelope":{"source":"11111111-2222-3333-4444-555555555555","sourceNumber":"+15551234567","sourceName":"Taylor","timestamp":1700000000123,"dataMessage":{"timestamp":1700000000123,"message":"  hello from Signal  "}}}`,
			want: []bridge.Event{{
				Kind: bridge.EventMessage,
				Message: &bridge.MessageEvent{
					RemoteConversationID: directConversation,
					RemoteMessageID: v2keys.SignalIncomingSourceID(
						directConversation,
						"+15551234567",
						directTimestamp,
					),
					Sender:      bridge.IdentityRef{Raw: "+15551234567", Name: "Taylor"},
					Direction:   "incoming",
					Body:        "hello from Signal",
					Attachments: []bridge.Attachment{},
					OccurredAt:  time.UnixMilli(directTimestamp),
				},
			}},
		},
		{
			name: "inbound ACI group attachment uses raw id and placeholder",
			line: `{"account":"+15551230000","envelope":{"sourceServiceId":"11111111-2222-3333-4444-555555555555","sourceName":"ACI Taylor","timestamp":1700000001123,"dataMessage":{"timestamp":1700000001123,"groupInfo":{"groupId":"group-token","groupName":"Friends"},"attachments":[{"contentType":"video/mp4","id":"att-42","filename":"clip.mp4"}]}}}`,
			want: []bridge.Event{{
				Kind: bridge.EventMessage,
				Message: &bridge.MessageEvent{
					RemoteConversationID: groupConversation,
					RemoteMessageID: v2keys.SignalIncomingSourceID(
						groupConversation,
						"11111111-2222-3333-4444-555555555555",
						groupTimestamp,
					),
					Sender: bridge.IdentityRef{
						Raw:  "11111111-2222-3333-4444-555555555555",
						Name: "ACI Taylor",
					},
					Direction: "incoming",
					Body:      "[Video]",
					Attachments: []bridge.Attachment{{
						RemoteID:  "att-42",
						RemoteRef: groupRemoteRef,
						Filename:  "clip.mp4",
						MIME:      "video/mp4",
					}},
					OccurredAt: time.UnixMilli(groupTimestamp),
				},
			}},
		},
		{
			name: "inbound direct ACI falls back to raw identity",
			line: `{"account":"+15551230000","envelope":{"sourceServiceId":"11111111-2222-3333-4444-555555555555","sourceName":"ACI Taylor","timestamp":1700000000123,"dataMessage":{"timestamp":1700000000123,"message":"raw fallback"}}}`,
			want: []bridge.Event{{
				Kind: bridge.EventMessage,
				Message: &bridge.MessageEvent{
					RemoteConversationID: rawACIConversation,
					RemoteMessageID: v2keys.SignalIncomingSourceID(
						rawACIConversation,
						sourceACI,
						directTimestamp,
					),
					Sender:      bridge.IdentityRef{Raw: sourceACI, Name: "ACI Taylor"},
					Direction:   "incoming",
					Body:        "raw fallback",
					Attachments: []bridge.Attachment{},
					OccurredAt:  time.UnixMilli(directTimestamp),
				},
			}},
		},
		{
			name:           "inbound direct ACI capture resolution matches legacy ids",
			line:           `{"account":"+15551230000","envelope":{"sourceServiceId":"11111111-2222-3333-4444-555555555555","sourceName":"ACI Taylor","timestamp":1700000000123,"dataMessage":{"timestamp":1700000000123,"message":"resolved convergence","attachments":[{"contentType":"image/png","id":"inbound-att-direct","filename":"resolved-inbound.png"}]}}}`,
			resolvedSource: "+15551234567",
			want: []bridge.Event{{
				Kind: bridge.EventMessage,
				Message: &bridge.MessageEvent{
					RemoteConversationID: directConversation,
					RemoteMessageID: v2keys.SignalIncomingSourceID(
						directConversation,
						"+15551234567",
						directTimestamp,
					),
					Sender:    bridge.IdentityRef{Raw: "+15551234567", Name: "ACI Taylor"},
					Direction: "incoming",
					Body:      "resolved convergence",
					Attachments: []bridge.Attachment{{
						RemoteID:  "inbound-att-direct",
						RemoteRef: directInboundRemoteRef,
						Filename:  "resolved-inbound.png",
						MIME:      "image/png",
					}},
					OccurredAt: time.UnixMilli(directTimestamp),
				},
			}},
		},
		{
			name:           "inbound ACI group attachment uses captured resolution",
			line:           `{"account":"+15551230000","envelope":{"sourceServiceId":"11111111-2222-3333-4444-555555555555","sourceName":"ACI Taylor","timestamp":1700000001123,"dataMessage":{"timestamp":1700000001123,"groupInfo":{"groupId":"group-token","groupName":"Friends"},"attachments":[{"contentType":"video/mp4","id":"att-42","filename":"clip.mp4"}]}}}`,
			resolvedSource: "+15551234567",
			want: []bridge.Event{{
				Kind: bridge.EventMessage,
				Message: &bridge.MessageEvent{
					RemoteConversationID: groupConversation,
					RemoteMessageID: v2keys.SignalIncomingSourceID(
						groupConversation,
						"+15551234567",
						groupTimestamp,
					),
					Sender: bridge.IdentityRef{
						Raw:  "+15551234567",
						Name: "ACI Taylor",
					},
					Direction: "incoming",
					Body:      "[Video]",
					Attachments: []bridge.Attachment{{
						RemoteID:  "att-42",
						RemoteRef: groupRemoteRef,
						Filename:  "clip.mp4",
						MIME:      "video/mp4",
					}},
					OccurredAt: time.UnixMilli(groupTimestamp),
				},
			}},
		},
		{
			name: "inbound reaction",
			line: `{"account":"+15551230000","envelope":{"sourceNumber":"+15551234567","sourceName":"Taylor","timestamp":1700000003123,"dataMessage":{"timestamp":1700000003123,"reaction":{"emoji":"👍","target":{"timestamp":1700000000999,"authorNumber":"+15557654321"},"isRemove":true}}}}`,
			want: []bridge.Event{{
				Kind: bridge.EventReaction,
				Reaction: &bridge.ReactionEvent{
					RemoteConversationID: directConversation,
					TargetRemoteMessageID: v2keys.SignalIncomingSourceID(
						directConversation,
						"+15557654321",
						targetTimestamp,
					),
					Actor:      bridge.IdentityRef{Raw: "+15551234567", Name: "Taylor"},
					Emoji:      "👍",
					Action:     bridge.ReactionRemove,
					OccurredAt: time.UnixMilli(reactionTimestamp),
				},
			}},
		},
		{
			name: "incoming edit targets incoming sha1 key",
			line: `{"account":"+15551230000","envelope":{"sourceNumber":"+15551234567","sourceName":"Taylor","timestamp":1700000004123,"editMessage":{"targetSentTimestamp":1700000000123,"dataMessage":{"timestamp":1700000004123,"message":"edited body"}}}}`,
			want: []bridge.Event{{
				Kind: bridge.EventMessageMutation,
				MessageMutation: &bridge.MessageMutationEvent{
					RemoteConversationID: directConversation,
					RemoteMessageID: v2keys.SignalIncomingSourceID(
						directConversation,
						"+15551234567",
						editTargetTimestamp,
					),
					Kind:       "edit",
					Body:       "edited body",
					OccurredAt: time.UnixMilli(1_700_000_004_123),
				},
			}},
		},
		{
			name: "outgoing group sync uses timestamp key and self sender",
			line: `{"account":"+15551230000","envelope":{"sourceNumber":"+15551230000","timestamp":1700000002123,"syncMessage":{"sentMessage":{"timestamp":1700000002123,"groupInfo":{"groupId":"group-token"},"message":"sent body","attachments":[{"contentType":"image/jpeg","id":"sent-att-7","filename":"photo.jpg"}]}}}}`,
			want: []bridge.Event{{
				Kind: bridge.EventMessage,
				Message: &bridge.MessageEvent{
					RemoteConversationID: groupConversation,
					RemoteMessageID:      "1700000002123",
					Sender:               bridge.IdentityRef{Raw: signalSelf, IsSelf: true},
					Direction:            "outgoing",
					Body:                 "sent body",
					Attachments: []bridge.Attachment{{
						RemoteID:  "sent-att-7",
						RemoteRef: sentRemoteRef,
						Filename:  "photo.jpg",
						MIME:      "image/jpeg",
					}},
					OccurredAt: time.UnixMilli(sentTimestamp),
				},
			}},
		},
		{
			name:                "outgoing direct ACI uses captured destination for conversation and media ref",
			line:                `{"account":"+15551230000","envelope":{"sourceNumber":"+15551230000","timestamp":1700000002123,"syncMessage":{"sentMessage":{"timestamp":1700000002123,"destinationServiceId":"11111111-2222-3333-4444-555555555555","message":"resolved destination","attachments":[{"contentType":"image/png","id":"sent-att-direct","filename":"resolved.png"}]}}}}`,
			resolvedDestination: "+15551234567",
			want: []bridge.Event{{
				Kind: bridge.EventMessage,
				Message: &bridge.MessageEvent{
					RemoteConversationID: directConversation,
					RemoteMessageID:      "1700000002123",
					Sender:               bridge.IdentityRef{Raw: signalSelf, IsSelf: true},
					Direction:            "outgoing",
					Body:                 "resolved destination",
					Attachments: []bridge.Attachment{{
						RemoteID:  "sent-att-direct",
						RemoteRef: directSentRemoteRef,
						Filename:  "resolved.png",
						MIME:      "image/png",
					}},
					OccurredAt: time.UnixMilli(sentTimestamp),
				},
			}},
		},
		{
			name: "outgoing reaction targets timestamp-native self message",
			line: `{"account":"+15551230000","envelope":{"sourceNumber":"+15551230000","timestamp":1700000003123,"syncMessage":{"sentMessage":{"destinationNumber":"+15551234567","reaction":{"emoji":"🔥","targetSentTimestamp":1700000000999,"targetAuthorNumber":"+15551230000"}}}}}`,
			want: []bridge.Event{{
				Kind: bridge.EventReaction,
				Reaction: &bridge.ReactionEvent{
					RemoteConversationID:  directConversation,
					TargetRemoteMessageID: "1700000000999",
					Actor:                 bridge.IdentityRef{Raw: signalSelf, IsSelf: true},
					Emoji:                 "🔥",
					Action:                bridge.ReactionAdd,
					OccurredAt:            time.UnixMilli(reactionTimestamp),
				},
			}},
		},
		{
			name: "result-wrapped inbound envelope",
			line: `{"result":{"account":"+15551230000","envelope":{"sourceNumber":"+15551234567","sourceName":"Taylor","timestamp":1700000000123,"dataMessage":{"timestamp":1700000000123,"message":"wrapped"}}}}`,
			want: []bridge.Event{{
				Kind: bridge.EventMessage,
				Message: &bridge.MessageEvent{
					RemoteConversationID: directConversation,
					RemoteMessageID: v2keys.SignalIncomingSourceID(
						directConversation,
						"+15551234567",
						directTimestamp,
					),
					Sender:      bridge.IdentityRef{Raw: "+15551234567", Name: "Taylor"},
					Direction:   "incoming",
					Body:        "wrapped",
					Attachments: []bridge.Attachment{},
					OccurredAt:  time.UnixMilli(directTimestamp),
				},
			}},
		},
	}

	decoder := &SignalDecoder{}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			record, ephemeral, err := BuildSignalIngress(
				signalDecoderAccountID,
				9,
				signalSelf,
				[]byte(test.line),
				test.resolvedSource,
				test.resolvedDestination,
				signalDecoderReceivedAt,
			)
			if err != nil {
				t.Fatalf("BuildSignalIngress(): %v", err)
			}
			if ephemeral != nil || record == nil {
				t.Fatalf("BuildSignalIngress() = (%v, %+v), want durable record", record, ephemeral)
			}
			got, err := decoder.Decode(context.Background(), *record)
			if err != nil {
				t.Fatalf("Decode(): %v", err)
			}
			if !reflect.DeepEqual(got, test.want) {
				t.Fatalf("Decode() =\n%#v\nwant\n%#v", got, test.want)
			}
		})
	}
}

func TestSignalDecoderSkipsNonProjectingEnvelopes(t *testing.T) {
	tests := []struct {
		name           string
		line           string
		resolvedSource string
		wantEvents     int
	}{
		{
			name: "from-me data",
			line: `{"account":"+15551230000","envelope":{"sourceNumber":"+15551230000","timestamp":1700000000123,"dataMessage":{"timestamp":1700000000123,"message":"duplicate sync path"}}}`,
		},
		{
			name:           "from-me ACI data resolved to account",
			line:           `{"account":"+15551230000","envelope":{"sourceServiceId":"aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee","timestamp":1700000000123,"dataMessage":{"timestamp":1700000000123,"message":"duplicate ACI sync path"}}}`,
			resolvedSource: signalSelf,
		},
		{
			name: "receipt only",
			line: `{"account":"+15551230000","envelope":{"sourceNumber":"+15551234567","timestamp":1700000000123,"receiptMessage":{"when":1700000000123}}}`,
		},
		{
			name: "all nil",
			line: `{"account":"+15551230000","envelope":{"sourceNumber":"+15551234567","timestamp":1700000000123}}`,
		},
		{
			name: "empty emoji non-remove reaction",
			line: `{"account":"+15551230000","envelope":{"sourceNumber":"+15551234567","timestamp":1700000000123,"dataMessage":{"reaction":{"emoji":"","targetSentTimestamp":1700000000999,"targetAuthorNumber":"+15551230000"}}}}`,
		},
		{
			name: "missing inbound source",
			line: `{"account":"+15551230000","envelope":{"timestamp":1700000000123,"dataMessage":{"timestamp":1700000000123,"message":"quarantined by legacy"}}}`,
		},
		{
			name: "missing sent target",
			line: `{"account":"+15551230000","envelope":{"sourceNumber":"+15551230000","timestamp":1700000000123,"syncMessage":{"sentMessage":{"timestamp":1700000000123,"message":"no destination"}}}}`,
		},
		{
			name:       "incoming projection control",
			line:       `{"account":"+15551230000","envelope":{"sourceNumber":"+15551234567","timestamp":1700000000123,"dataMessage":{"timestamp":1700000000123,"message":"decoder is active"}}}`,
			wantEvents: 1,
		},
	}
	decoder := NewSignalDecoder()
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			record, ephemeral, err := BuildSignalIngress(
				signalDecoderAccountID,
				1,
				signalSelf,
				[]byte(test.line),
				test.resolvedSource,
				"",
				signalDecoderReceivedAt,
			)
			if err != nil {
				t.Fatalf("BuildSignalIngress(): %v", err)
			}
			if ephemeral != nil || record == nil {
				t.Fatalf("classification = (%v, %+v), want durable non-projecting record", record, ephemeral)
			}
			events, err := decoder.Decode(context.Background(), *record)
			if err != nil {
				t.Fatalf("Decode(): %v", err)
			}
			if len(events) != test.wantEvents {
				t.Fatalf("Decode() = %+v, want %d events", events, test.wantEvents)
			}
		})
	}
}

func TestSignalWorkerDoesNotQuarantineEmptyEmojiNonRemoveReaction(t *testing.T) {
	harness := newSignalWorkerHarness(t, "empty-reaction.sqlite3")
	harness.start(t)
	record := mustBuildSignalRecord(t, []byte(`{"account":"+15551230000","envelope":{"sourceNumber":"+15551234567","timestamp":1700000000123,"dataMessage":{"reaction":{"emoji":"   ","targetSentTimestamp":1700000000999,"targetAuthorNumber":"+15551230000"}}}}`))
	if err := harness.sink.AppendIngress(context.Background(), record); err != nil {
		t.Fatalf("AppendIngress(): %v", err)
	}
	waitSignalCondition(t, "Signal empty-emoji reaction processed", func() bool {
		pending, err := harness.messages.Unprocessed(context.Background())
		return err == nil && len(pending) == 0
	})
	snapshot := harness.counters.Snapshot(signalDecoderAccountID)
	if snapshot.Quarantined != 0 || snapshot.ReactionsApplied != 0 || snapshot.ReactionsRemoved != 0 {
		t.Fatalf("Signal empty-emoji reaction counters = %+v, want no quarantine or reaction changes", snapshot)
	}
}

func TestBuildSignalIngressTypingOnlyIsEphemeral(t *testing.T) {
	line := []byte(`{"account":"+15551230000","envelope":{"sourceNumber":"+15551234567","sourceName":"Taylor","timestamp":1700000000123,"typingMessage":{"action":"started","groupInfo":{"groupId":"typing-group"}}}}`)
	record, ephemeral, err := BuildSignalIngress(
		signalDecoderAccountID,
		77,
		signalSelf,
		line,
		"",
		"",
		signalDecoderReceivedAt,
	)
	if err != nil {
		t.Fatalf("BuildSignalIngress(): %v", err)
	}
	if record != nil || ephemeral == nil || ephemeral.Typing == nil {
		t.Fatalf("classification = (%+v, %+v), want typing-only ephemeral", record, ephemeral)
	}
	if ephemeral.AccountID != signalDecoderAccountID || ephemeral.Generation != 77 ||
		ephemeral.Typing.RemoteConversationID != "signal-group:typing-group" ||
		ephemeral.Typing.Actor.Raw != "+15551234567" ||
		ephemeral.Typing.Actor.Name != "Taylor" || !ephemeral.Typing.Typing ||
		!ephemeral.Typing.ExpiresAt.Equal(signalDecoderReceivedAt.Add(signalTypingLifetime)) {
		t.Fatalf("ephemeral = %+v, want fully mapped typing event", ephemeral)
	}
}

func TestSignalJSONRPCCodecPreservesLineBytesAndDedupeKeys(t *testing.T) {
	line := []byte(`{ "account" : "+15551230000", "envelope" : { "source" : "+15551234567", "timestamp" : 1700000000123 } }`)
	record, ephemeral, err := BuildSignalIngress(
		signalDecoderAccountID,
		3,
		signalSelf,
		line,
		"+15551234567",
		"+15550009999",
		signalDecoderReceivedAt,
	)
	if err != nil {
		t.Fatalf("BuildSignalIngress(): %v", err)
	}
	if ephemeral != nil || record == nil {
		t.Fatalf("classification = (%+v, %+v), want durable", record, ephemeral)
	}
	var frame signalJSONRPCFrame
	if err := json.Unmarshal(record.Payload, &frame); err != nil {
		t.Fatalf("json.Unmarshal(codec frame): %v", err)
	}
	if frame.Account != signalSelf || !reflect.DeepEqual([]byte(frame.Line), line) {
		t.Fatalf("codec frame = account %q line %q, want byte-preserved %q", frame.Account, frame.Line, line)
	}
	if frame.ResolvedSource != "+15551234567" || frame.ResolvedDestination != "+15550009999" {
		t.Fatalf("codec resolutions = (%q, %q), want capture-time values", frame.ResolvedSource, frame.ResolvedDestination)
	}
	if record.DedupeKey != "env:+15551234567:1700000000123" {
		t.Fatalf("DedupeKey = %q, want envelope source/timestamp", record.DedupeKey)
	}
	resultWrapped := []byte(`{"result":{"account":"+15551230000","envelope":{"source":"+15557654321","timestamp":1700000000456}}}`)
	if got := signalDedupeKey(resultWrapped); got != "env:+15557654321:1700000000456" {
		t.Fatalf("signalDedupeKey(result wrapper) = %q, want result envelope key", got)
	}
	aciOnly := []byte(`{"account":"+15551230000","envelope":{"sourceServiceId":"11111111-2222-3333-4444-555555555555","timestamp":1700000000789}}`)
	if got := signalDedupeKey(aciOnly); got != "env:11111111-2222-3333-4444-555555555555:1700000000789" {
		t.Fatalf("signalDedupeKey(ACI-only) = %q, want raw envelope key", got)
	}

	malformed := []byte("not-json with exact bytes")
	sum := sha256.Sum256(malformed)
	wantFallback := "line:" + hex.EncodeToString(sum[:8])
	if got := signalDedupeKey(malformed); got != wantFallback {
		t.Fatalf("signalDedupeKey(malformed) = %q, want %q", got, wantFallback)
	}
	sourceless := []byte(`{"envelope":{"timestamp":1700000000123}}`)
	sourcelessSum := sha256.Sum256(sourceless)
	sourcelessFallback := "line:" + hex.EncodeToString(sourcelessSum[:8])
	if got := signalDedupeKey(sourceless); got != sourcelessFallback {
		t.Fatalf("signalDedupeKey(sourceless) = %q, want %q", got, sourcelessFallback)
	}
}

func TestNewSignalDecoder(t *testing.T) {
	if decoder := NewSignalDecoder(); decoder == nil {
		t.Fatal("NewSignalDecoder() returned nil")
	}
}

func TestSignalWALReplayDedupeThroughRealWorker(t *testing.T) {
	harness := newSignalWorkerHarness(t, "dedupe.sqlite3")
	line := []byte(`{"account":"+15551230000","envelope":{"sourceNumber":"+15551234567","source":"+15551234567","sourceName":"Taylor","timestamp":1700000000123,"dataMessage":{"timestamp":1700000000123,"message":"live then WAL replay"}}}`)
	record := mustBuildSignalRecord(t, line)
	if err := harness.sink.AppendIngress(context.Background(), record); err != nil {
		t.Fatalf("AppendIngress(live): %v", err)
	}
	if err := harness.sink.AppendIngress(context.Background(), record); err != nil {
		t.Fatalf("AppendIngress(WAL replay): %v", err)
	}
	harness.start(t)

	conversationID := v2keys.DeriveID("conversation", signalDecoderAccountID, "signal:+15551234567")
	remoteMessageID := v2keys.SignalIncomingSourceID(
		"signal:+15551234567",
		"+15551234567",
		1_700_000_000_123,
	)
	waitSignalCondition(t, "deduplicated Signal projection", func() bool {
		message, err := harness.messages.GetMessageByRemote(
			context.Background(),
			signalDecoderAccountID,
			conversationID,
			remoteMessageID,
		)
		return err == nil && message.Body == "live then WAL replay" &&
			harness.counters.Snapshot(signalDecoderAccountID).Deduped == 1
	})
	if got := countSignalRows(t, harness.path, "inbox"); got != 1 {
		t.Fatalf("inbox rows = %d, want one exact replay frame", got)
	}
	if got := countSignalRows(t, harness.path, "messages"); got != 1 {
		t.Fatalf("message rows = %d, want one projected message", got)
	}
}

func TestSignalResolutionDriftReplayDedupeThroughRealWorker(t *testing.T) {
	harness := newSignalWorkerHarness(t, "resolution-drift.sqlite3")
	line := []byte(`{"account":"+15551230000","envelope":{"sourceServiceId":"11111111-2222-3333-4444-555555555555","timestamp":1700000000123,"dataMessage":{"timestamp":1700000000123,"message":"stable raw replay"}}}`)
	first, firstEphemeral, err := BuildSignalIngress(
		signalDecoderAccountID,
		1,
		signalSelf,
		line,
		"+15551234567",
		"",
		signalDecoderReceivedAt,
	)
	if err != nil || first == nil || firstEphemeral != nil {
		t.Fatalf("BuildSignalIngress(first resolution) = (%+v, %+v, %v), want durable", first, firstEphemeral, err)
	}
	second, secondEphemeral, err := BuildSignalIngress(
		signalDecoderAccountID,
		1,
		signalSelf,
		line,
		"+15557654321",
		"",
		signalDecoderReceivedAt,
	)
	if err != nil || second == nil || secondEphemeral != nil {
		t.Fatalf("BuildSignalIngress(drifted resolution) = (%+v, %+v, %v), want durable", second, secondEphemeral, err)
	}
	if first.DedupeKey != second.DedupeKey || reflect.DeepEqual(first.Payload, second.Payload) {
		t.Fatalf("drifted records = keys (%q, %q), payload equality %v; want stable raw key and distinct frames", first.DedupeKey, second.DedupeKey, reflect.DeepEqual(first.Payload, second.Payload))
	}
	if err := harness.sink.AppendIngress(context.Background(), *first); err != nil {
		t.Fatalf("AppendIngress(first): %v", err)
	}
	if err := harness.sink.AppendIngress(context.Background(), *second); err != nil {
		t.Fatalf("AppendIngress(drifted replay): %v", err)
	}
	if got := countSignalRows(t, harness.path, "inbox"); got != 1 {
		t.Fatalf("inbox rows = %d, want one raw-keyed frame after resolution drift", got)
	}
}

func TestSignalRecoveryGuardFrameRemainsDurableThroughRealWorker(t *testing.T) {
	harness := newSignalWorkerHarness(t, "recovery-guard.sqlite3")
	harness.start(t)
	line := []byte(`{"account":"+15551230000","envelope":{"timestamp":1700000000123,"dataMessage":{"timestamp":1700000000123,"message":"legacy quarantines missing source"}}}`)
	record := mustBuildSignalRecord(t, line)
	if err := harness.sink.AppendIngress(context.Background(), record); err != nil {
		t.Fatalf("AppendIngress(): %v", err)
	}
	waitSignalCondition(t, "non-projecting recovery frame processing", func() bool {
		unprocessed, err := harness.messages.Unprocessed(context.Background())
		return err == nil && len(unprocessed) == 0
	})
	if got := countSignalRows(t, harness.path, "inbox"); got != 1 {
		t.Fatalf("inbox rows = %d, want one durable recovery-guard frame", got)
	}
	if got := countSignalRows(t, harness.path, "messages"); got != 0 {
		t.Fatalf("message rows = %d, want no projection for missing source", got)
	}
	snapshot := harness.counters.Snapshot(signalDecoderAccountID)
	if snapshot.Appended != 1 || snapshot.DecodedEvents != 0 ||
		snapshot.Projected != 0 || snapshot.Quarantined != 0 {
		t.Fatalf("recovery frame counters = %+v, want durable no-event processing", snapshot)
	}
}

func TestSignalOutgoingAliasConvergesThroughRealDecoderAndWorker(t *testing.T) {
	const (
		remoteConversationID = "signal:+16505550100"
		conversationID       = "migrated-signal-conversation"
		timestamp            = int64(1_700_000_006_000)
		migratedMessageID    = "migrated-signal-message"
	)
	harness := newSignalWorkerHarness(t, "alias.sqlite3")
	seedSignalConversation(t, harness.store, conversationID, remoteConversationID)
	alias := v2keys.SignalLocalAlias(remoteConversationID, timestamp)
	seedSignalMessage(
		t,
		harness.messages,
		migratedMessageID,
		conversationID,
		alias,
		"migrated body",
		timestamp,
	)
	harness.start(t)

	line := []byte(`{"account":"+15551230000","envelope":{"sourceNumber":"+15551230000","timestamp":1700000006000,"syncMessage":{"sentMessage":{"timestamp":1700000006000,"destinationServiceId":"7a81fd95-20f1-4437-86e2-d5c93ba18851","message":"outgoing sync replay"}}}}`)
	record := mustBuildSignalRecordWithResolutions(t, line, "", "+16505550100")
	if err := harness.sink.AppendIngress(context.Background(), record); err != nil {
		t.Fatalf("AppendIngress(): %v", err)
	}
	waitSignalCondition(t, "Signal outgoing alias convergence", func() bool {
		message, err := harness.messages.GetMessageByRemote(
			context.Background(), signalDecoderAccountID, conversationID, alias,
		)
		return err == nil && message.Body == "outgoing sync replay"
	})

	message, err := harness.messages.GetMessageByRemote(
		context.Background(), signalDecoderAccountID, conversationID, alias,
	)
	if err != nil {
		t.Fatalf("GetMessageByRemote(alias): %v", err)
	}
	if message.MessageID != migratedMessageID || message.RemoteMessageID != alias {
		t.Fatalf("converged message = %+v, want migrated PK and alias", message)
	}
	if _, err := harness.messages.GetMessageByRemote(
		context.Background(), signalDecoderAccountID, conversationID, "1700000006000",
	); !errors.Is(err, sqlite.ErrNotFound) {
		t.Fatalf("timestamp lookup error = %v, want ErrNotFound", err)
	}
	if got := countSignalRows(t, harness.path, "messages"); got != 1 {
		t.Fatalf("message rows = %d, want one converged alias row", got)
	}
}

func TestSignalReactionDeltasResolveLocalAliasAndSelfEchoIdempotently(t *testing.T) {
	const (
		remoteConversationID = "signal:+15551234567"
		conversationID       = "signal-reaction-conversation"
		targetTimestamp      = int64(1_700_000_000_999)
		targetMessageID      = "signal-reaction-target"
	)
	harness := newSignalWorkerHarness(t, "reaction-alias.sqlite3")
	seedSignalConversation(t, harness.store, conversationID, remoteConversationID)
	alias := v2keys.SignalLocalAlias(remoteConversationID, targetTimestamp)
	seedSignalMessage(
		t,
		harness.messages,
		targetMessageID,
		conversationID,
		alias,
		"migrated local target",
		targetTimestamp,
	)
	harness.start(t)

	appendLine := func(label, line string) bridge.RawIngressRecord {
		t.Helper()
		record := mustBuildSignalRecord(t, []byte(line))
		if err := harness.sink.AppendIngress(context.Background(), record); err != nil {
			t.Fatalf("AppendIngress(%s): %v", label, err)
		}
		return record
	}

	appendLine("inbound add", `{"account":"+15551230000","envelope":{"sourceNumber":"+15551234567","sourceName":"Taylor","timestamp":1700000003123,"dataMessage":{"timestamp":1700000003123,"reaction":{"emoji":"👍","target":{"timestamp":1700000000999,"authorNumber":"+15551230000"}}}}}`)
	waitSignalCondition(t, "Signal inbound reaction add through local alias", func() bool {
		return harness.counters.Snapshot(signalDecoderAccountID).ReactionsApplied == 1
	})
	assertSingleActiveReaction(t, harness.reactions, targetMessageID, "👍", "+15551234567", false)

	appendLine("inbound remove", `{"account":"+15551230000","envelope":{"sourceNumber":"+15551234567","sourceName":"Taylor","timestamp":1700000004123,"dataMessage":{"timestamp":1700000004123,"reaction":{"emoji":"👍","target":{"timestamp":1700000000999,"authorNumber":"+15551230000"},"isRemove":true}}}}`)
	waitSignalCondition(t, "Signal inbound reaction remove", func() bool {
		return harness.counters.Snapshot(signalDecoderAccountID).ReactionsRemoved == 1
	})
	assertNoActiveReactions(t, harness.reactions, targetMessageID)

	selfRecord := appendLine("sent self add", `{"account":"+15551230000","envelope":{"sourceNumber":"+15551230000","timestamp":1700000005123,"syncMessage":{"sentMessage":{"timestamp":1700000005123,"destinationNumber":"+15551234567","reaction":{"emoji":"🔥","targetSentTimestamp":1700000000999,"targetAuthorNumber":"+15551230000"}}}}}`)
	waitSignalCondition(t, "Signal sent self-reaction echo", func() bool {
		return harness.counters.Snapshot(signalDecoderAccountID).ReactionsApplied == 2
	})
	assertSingleActiveReaction(t, harness.reactions, targetMessageID, "🔥", "", true)

	// Replaying the same durable echo must converge on the same self row.
	if err := harness.sink.AppendIngress(context.Background(), selfRecord); err != nil {
		t.Fatalf("AppendIngress(sent self replay): %v", err)
	}
	waitSignalCondition(t, "Signal sent self-reaction replay", func() bool {
		snapshot := harness.counters.Snapshot(signalDecoderAccountID)
		return snapshot.Deduped == 1 && snapshot.DecodedEvents == 4
	})
	assertSingleActiveReaction(t, harness.reactions, targetMessageID, "🔥", "", true)

	appendLine("orphan", `{"account":"+15551230000","envelope":{"sourceNumber":"+15551234567","sourceName":"Taylor","timestamp":1700000006123,"dataMessage":{"timestamp":1700000006123,"reaction":{"emoji":"😂","target":{"timestamp":1700000000888,"authorNumber":"+15551230000"}}}}}`)
	waitSignalCondition(t, "Signal orphan reaction", func() bool {
		return harness.counters.Snapshot(signalDecoderAccountID).ReactionsOrphaned == 1
	})
	snapshot := harness.counters.Snapshot(signalDecoderAccountID)
	if snapshot.ReactionsApplied != 2 || snapshot.ReactionsRemoved != 1 ||
		snapshot.ReactionsOrphaned != 1 || snapshot.Quarantined != 0 {
		t.Fatalf("Signal reaction counters = %+v", snapshot)
	}
	if got := countSignalReactionRows(t, harness.path, targetMessageID); got != 2 {
		t.Fatalf("Signal reaction rows = %d, want one actor tombstone plus one self row", got)
	}
}

func TestSignalMigratedReactionsConvergeWithLiveDecoderAndWorker(t *testing.T) {
	const (
		e164Actor  = "+15551234567"
		aciActor   = "11111111-2222-3333-4444-555555555555"
		e164Target = "1700000000999"
		aciTarget  = "1700000001999"
	)
	root := t.TempDir()
	legacyPath := filepath.Join(root, "legacy.sqlite3")
	legacy, err := legacydb.New(legacyPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, conversation := range []*legacydb.Conversation{
		{ConversationID: "signal:" + e164Actor, Name: "E164", Participants: `[]`, LastMessageTS: 1_700_000_001_999, SourcePlatform: "signal"},
		{ConversationID: "signal:" + aciActor, Name: "ACI", Participants: `[]`, LastMessageTS: 1_700_000_002_999, SourcePlatform: "signal"},
	} {
		if err := legacy.UpsertConversation(conversation); err != nil {
			t.Fatal(err)
		}
	}
	for _, message := range []*legacydb.Message{
		{MessageID: "signal:" + e164Target, ConversationID: "signal:" + e164Actor, SenderName: "Me", SenderNumber: signalSelf, Body: "E164 target", TimestampMS: 1_700_000_000_999, IsFromMe: true, SourcePlatform: "signal", Reactions: `[{"emoji":"👍","count":1,"actors":["` + e164Actor + `"]}]`},
		{MessageID: "signal:" + aciTarget, ConversationID: "signal:" + aciActor, SenderName: "Me", SenderNumber: signalSelf, Body: "ACI target", TimestampMS: 1_700_000_001_999, IsFromMe: true, SourcePlatform: "signal", Reactions: `[{"emoji":"🔥","count":1,"actors":["` + aciActor + `"]}]`},
	} {
		if err := legacy.UpsertMessage(message); err != nil {
			t.Fatal(err)
		}
	}
	if err := legacy.Close(); err != nil {
		t.Fatal(err)
	}

	staged := filepath.Join(root, "staged.sqlite3")
	report, err := migration.Transform(context.Background(), migration.Options{SourcePath: legacyPath, TempStorePath: staged, TempBlobPath: filepath.Join(root, "blobs"), TargetPath: filepath.Join(root, "target"), TargetStorePath: filepath.Join(root, "target", "store.sqlite3"), Check: true})
	if err != nil {
		t.Fatalf("migration.Transform(): %v (report=%+v)", err, report)
	}
	store, err := sqlite.Open(staged)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})
	messages, err := sqlite.NewMessageRepository(store, func() time.Time { return signalDecoderReceivedAt })
	if err != nil {
		t.Fatal(err)
	}
	harness := newSignalWorkerHarnessForStore(t, staged, store, messages)
	harness.start(t)

	keyFor := func(kind, canonical string) string {
		return v2keys.DeriveID("identity", signalDecoderAccountID, kind+"\x1f"+canonical)
	}
	e164Key, aciKey := keyFor("e164", e164Actor), keyFor("signal_aci", aciActor)
	messageID := func(conversation, remote string) string {
		return v2keys.DeriveID("message", signalDecoderAccountID, conversation+"\x1f"+remote)
	}
	aciMessageID := messageID("signal:"+aciActor, aciTarget)
	assertReactionDBRow(t, staged, messageID("signal:"+e164Actor, e164Target), e164Key, 0, "", "👍", 1)
	assertReactionDBRow(t, staged, aciMessageID, aciKey, 0, "", "🔥", 1)

	for label, line := range map[string]string{
		"e164": `{"account":"+15551230000","envelope":{"sourceNumber":"+15551234567","sourceName":"Taylor","timestamp":1700000003123,"dataMessage":{"timestamp":1700000003123,"reaction":{"emoji":"❤️","target":{"timestamp":1700000000999,"authorNumber":"+15551230000"}}}}}`,
		"aci":  `{"account":"+15551230000","envelope":{"sourceServiceId":"11111111-2222-3333-4444-555555555555","sourceName":"ACI Taylor","timestamp":1700000004123,"dataMessage":{"timestamp":1700000004123,"reaction":{"emoji":"😂","target":{"timestamp":1700000001999,"authorNumber":"+15551230000"}}}}}`,
	} {
		if err := harness.sink.AppendIngress(context.Background(), mustBuildSignalRecord(t, []byte(line))); err != nil {
			t.Fatalf("AppendIngress(%s): %v", label, err)
		}
	}
	waitSignalCondition(t, "migrated Signal reactions applied", func() bool { return harness.counters.Snapshot(signalDecoderAccountID).ReactionsApplied == 2 })
	assertReactionDBRow(t, staged, messageID("signal:"+e164Actor, e164Target), e164Key, 0, "", "❤️", 1)
	assertReactionDBRow(t, staged, aciMessageID, aciKey, 0, "", "😂", 1)
}

func TestSignalMigrationOutputConvergesWithLiveDecoder(t *testing.T) {
	const (
		remoteConversationID = "signal:+16505550100"
		timestamp            = int64(1_700_000_006_000)
		legacyMessageID      = "signal:local:053fa0da59a9c2dee79cc0a2b18e4599ad080bf8"
	)
	root := t.TempDir()
	legacyPath := filepath.Join(root, "legacy.sqlite3")
	legacy, err := legacydb.New(legacyPath)
	if err != nil {
		t.Fatalf("legacydb.New(): %v", err)
	}
	if err := legacy.UpsertConversation(&legacydb.Conversation{
		ConversationID: remoteConversationID,
		Name:           "Signal fixture",
		Participants:   `[]`,
		LastMessageTS:  timestamp,
		SourcePlatform: "signal",
	}); err != nil {
		t.Fatalf("UpsertConversation(): %v", err)
	}
	if err := legacy.UpsertMessage(&legacydb.Message{
		MessageID:      legacyMessageID,
		ConversationID: remoteConversationID,
		SenderName:     "Me",
		Body:           "migration output seed",
		TimestampMS:    timestamp,
		Status:         "sent",
		IsFromMe:       true,
		SourcePlatform: "signal",
	}); err != nil {
		t.Fatalf("UpsertMessage(): %v", err)
	}
	if err := legacy.Close(); err != nil {
		t.Fatalf("legacy.Close(): %v", err)
	}

	stagedPath := filepath.Join(root, "staged.sqlite3")
	report, err := migration.Transform(context.Background(), migration.Options{
		SourcePath:      legacyPath,
		TempStorePath:   stagedPath,
		TempBlobPath:    filepath.Join(root, "staged-blobs"),
		TargetPath:      filepath.Join(root, "canonical"),
		TargetStorePath: filepath.Join(root, "canonical", "store.sqlite3"),
		Check:           true,
	})
	if err != nil {
		t.Fatalf("migration.Transform(): %v (report=%+v)", err, report)
	}
	if !report.OK || report.SignalLocalRows != 1 {
		t.Fatalf("migration report = %+v, want one Signal local row", report)
	}

	store, err := sqlite.Open(stagedPath)
	if err != nil {
		t.Fatalf("sqlite.Open(staged): %v", err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("close staged store: %v", err)
		}
	})
	conversation, err := store.GetConversationByRemote(signalDecoderAccountID, remoteConversationID)
	if err != nil {
		t.Fatalf("GetConversationByRemote(migrated): %v", err)
	}
	messages, err := sqlite.NewMessageRepository(store, func() time.Time { return signalDecoderReceivedAt })
	if err != nil {
		t.Fatalf("NewMessageRepository(): %v", err)
	}
	migratedRemoteID, migratedMessageID := migratedSignalMessageKeys(
		t,
		stagedPath,
		conversation.ConversationID,
	)
	if !strings.HasPrefix(migratedRemoteID, "local:") {
		t.Fatalf("migration remote_message_id = %q, want local alias", migratedRemoteID)
	}

	harness := newSignalWorkerHarnessForStore(t, stagedPath, store, messages)
	harness.start(t)
	line := []byte(`{"account":"+15551230000","envelope":{"sourceNumber":"+15551230000","timestamp":1700000006000,"syncMessage":{"sentMessage":{"timestamp":1700000006000,"destinationNumber":"+16505550100","message":"live decoder replay"}}}}`)
	record := mustBuildSignalRecord(t, line)
	if err := harness.sink.AppendIngress(context.Background(), record); err != nil {
		t.Fatalf("AppendIngress(live replay): %v", err)
	}
	waitSignalCondition(t, "migration-to-live convergence", func() bool {
		message, err := messages.GetMessageByRemote(
			context.Background(),
			signalDecoderAccountID,
			conversation.ConversationID,
			migratedRemoteID,
		)
		return err == nil && message.Body == "live decoder replay"
	})

	message, err := messages.GetMessageByRemote(
		context.Background(),
		signalDecoderAccountID,
		conversation.ConversationID,
		migratedRemoteID,
	)
	if err != nil {
		t.Fatalf("GetMessageByRemote(migration alias): %v", err)
	}
	if message.MessageID != migratedMessageID {
		t.Fatalf("message PK = %q, want migration output PK %q", message.MessageID, migratedMessageID)
	}
	if _, err := messages.GetMessageByRemote(
		context.Background(),
		signalDecoderAccountID,
		conversation.ConversationID,
		"1700000006000",
	); !errors.Is(err, sqlite.ErrNotFound) {
		t.Fatalf("timestamp lookup error = %v, want ErrNotFound", err)
	}
	if got := countSignalRows(t, stagedPath, "messages"); got != 1 {
		t.Fatalf("migrated store message rows = %d, want exactly one", got)
	}
}

type signalWorkerHarness struct {
	path      string
	store     *sqlite.Store
	messages  *sqlite.MessageRepository
	reactions *sqlite.ReactionRepository
	counters  *Counters
	worker    *Worker
	sink      *Sink
	started   bool
}

func newSignalWorkerHarness(t *testing.T, filename string) *signalWorkerHarness {
	t.Helper()
	path := filepath.Join(t.TempDir(), filename)
	store, err := sqlite.Open(path)
	if err != nil {
		t.Fatalf("sqlite.Open(): %v", err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("Store.Close(): %v", err)
		}
	})
	if err := store.UpsertAccount(sqlite.Account{
		AccountID:   signalDecoderAccountID,
		BridgeKey:   "signal_cli",
		DisplayName: "Signal",
		Mode:        sqlite.AccountModeLive,
		Enabled:     true,
		ConfigJSON:  `{}`,
		CreatedAtMS: signalDecoderReceivedAt.UnixMilli(),
		UpdatedAtMS: signalDecoderReceivedAt.UnixMilli(),
	}); err != nil {
		t.Fatalf("UpsertAccount(): %v", err)
	}
	messages, err := sqlite.NewMessageRepository(store, func() time.Time { return signalDecoderReceivedAt })
	if err != nil {
		t.Fatalf("NewMessageRepository(): %v", err)
	}
	return newSignalWorkerHarnessForStore(t, path, store, messages)
}

func newSignalWorkerHarnessForStore(
	t *testing.T,
	path string,
	store *sqlite.Store,
	messages *sqlite.MessageRepository,
) *signalWorkerHarness {
	t.Helper()
	counters := &Counters{}
	reactions, err := sqlite.NewReactionRepository(
		store,
		func() time.Time { return signalDecoderReceivedAt },
	)
	if err != nil {
		t.Fatalf("NewReactionRepository(): %v", err)
	}
	worker, err := NewWorker(WorkerConfig{
		Store:     store,
		Messages:  messages,
		Reactions: reactions,
		Counters:  counters,
		Logger:    zerolog.Nop(),
		Now:       func() time.Time { return signalDecoderReceivedAt },
		Decoders: []DecoderRegistration{{
			Codec:    SignalJSONRPCCodec,
			Platform: bridge.PlatformSignal,
			Decoder:  NewSignalDecoder(),
		}},
	})
	if err != nil {
		t.Fatalf("NewWorker(): %v", err)
	}
	var nextID atomic.Uint64
	sink, err := NewSink(SinkConfig{
		Messages: messages,
		Worker:   worker,
		Counters: counters,
		IDs: messaging.IDSourceFunc(func() (string, error) {
			return fmt.Sprintf("signal-inbox-%04d", nextID.Add(1)), nil
		}),
	})
	if err != nil {
		t.Fatalf("NewSink(): %v", err)
	}
	return &signalWorkerHarness{
		path: path, store: store, messages: messages,
		reactions: reactions,
		counters:  counters, worker: worker, sink: sink,
	}
}

func (h *signalWorkerHarness) start(t *testing.T) {
	t.Helper()
	if h.started {
		t.Fatal("signal worker harness started twice")
	}
	h.started = true
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- h.worker.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("Worker.Run(): %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Error("Worker.Run() did not stop")
		}
	})
}

func mustBuildSignalRecord(t *testing.T, line []byte) bridge.RawIngressRecord {
	t.Helper()
	return mustBuildSignalRecordWithResolutions(t, line, "", "")
}

func mustBuildSignalRecordWithResolutions(
	t *testing.T,
	line []byte,
	resolvedSource string,
	resolvedDestination string,
) bridge.RawIngressRecord {
	t.Helper()
	record, ephemeral, err := BuildSignalIngress(
		signalDecoderAccountID,
		1,
		signalSelf,
		line,
		resolvedSource,
		resolvedDestination,
		signalDecoderReceivedAt,
	)
	if err != nil {
		t.Fatalf("BuildSignalIngress(): %v", err)
	}
	if record == nil || ephemeral != nil {
		t.Fatalf("BuildSignalIngress() = (%+v, %+v), want durable", record, ephemeral)
	}
	return *record
}

func mustSignalJSON(t *testing.T, value any) []byte {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("json.Marshal(): %v", err)
	}
	return raw
}

func seedSignalConversation(
	t *testing.T,
	store *sqlite.Store,
	conversationID string,
	remoteConversationID string,
) {
	t.Helper()
	if err := store.UpsertConversation(sqlite.Conversation{
		ConversationID:       conversationID,
		AccountID:            signalDecoderAccountID,
		RemoteConversationID: remoteConversationID,
		Kind:                 sqlite.ConversationKindDirect,
		Title:                "Signal fixture",
		NotificationMode:     sqlite.NotificationModeAll,
		LastMessageAtMS:      signalDecoderReceivedAt.UnixMilli(),
		MetadataJSON:         `{}`,
		CreatedAtMS:          signalDecoderReceivedAt.UnixMilli(),
		UpdatedAtMS:          signalDecoderReceivedAt.UnixMilli(),
	}); err != nil {
		t.Fatalf("UpsertConversation(): %v", err)
	}
}

func seedSignalMessage(
	t *testing.T,
	messages *sqlite.MessageRepository,
	messageID string,
	conversationID string,
	remoteMessageID string,
	body string,
	occurredAtMS int64,
) {
	t.Helper()
	if err := messages.ImportMessage(context.Background(), sqlite.MessageProjection{
		Message: sqlite.Message{
			MessageID:       messageID,
			ConversationID:  conversationID,
			AccountID:       signalDecoderAccountID,
			RemoteMessageID: remoteMessageID,
			Direction:       sqlite.MessageDirectionOutgoing,
			Body:            body,
			State:           sqlite.MessageStateActive,
			OccurredAtMS:    occurredAtMS,
		},
	}); err != nil {
		t.Fatalf("ImportMessage(): %v", err)
	}
}

func waitSignalCondition(t *testing.T, description string, ready func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !ready() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", description)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func countSignalRows(t *testing.T, path, table string) int {
	t.Helper()
	if table != "inbox" && table != "messages" {
		t.Fatalf("unsupported count table %q", table)
	}
	database := openSQLiteInspector(t, path)
	defer database.Close()
	var count int
	query := "SELECT COUNT(*) FROM " + table + " WHERE account_id = ?"
	if err := database.QueryRow(query, signalDecoderAccountID).Scan(&count); err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return count
}

func countSignalReactionRows(t *testing.T, path, messageID string) int {
	t.Helper()
	database := openSQLiteInspector(t, path)
	defer database.Close()
	var count int
	if err := database.QueryRow(`
		SELECT COUNT(*)
		FROM reactions
		WHERE message_id = ?
	`, messageID).Scan(&count); err != nil {
		t.Fatalf("count reactions: %v", err)
	}
	return count
}

func migratedSignalMessageKeys(
	t *testing.T,
	path string,
	conversationID string,
) (remoteMessageID string, messageID string) {
	t.Helper()
	database := openSQLiteInspector(t, path)
	defer database.Close()
	if err := database.QueryRow(`
		SELECT remote_message_id, message_id
		FROM messages
		WHERE account_id = ? AND conversation_id = ?
	`, signalDecoderAccountID, conversationID).Scan(&remoteMessageID, &messageID); err != nil {
		t.Fatalf("query migrated Signal message: %v", err)
	}
	return remoteMessageID, messageID
}

func TestSignalSyncReadMessagesDecodedAndAdvancingGroupAndDirectCursors(t *testing.T) {
	line := mustSignalJSON(t, map[string]any{
		"account": signalSelf,
		"envelope": map[string]any{
			"source":        signalSelf,
			"timestamp":     1700000005000,
			"typingMessage": map[string]any{"action": "STARTED", "timestamp": 1700000005000},
			"syncMessage": map[string]any{
				"readMessages": []map[string]any{
					{"senderNumber": "+15551112222", "senderUuid": "uuid-peer-1", "timestamp": 1700000001000},
					{"senderNumber": "+15553334444", "timestamp": 1700000002000},
				},
			},
		},
	})

	// Envelope carrying typingMessage + syncMessage.readMessages must stay durable.
	record := mustBuildSignalRecord(t, line)
	events, err := NewSignalDecoder().Decode(context.Background(), record)
	if err != nil {
		t.Fatalf("Decode(readMessages): %v", err)
	}
	if len(events) != 2 || events[0].Kind != bridge.EventReceipt || !events[0].Receipt.Actor.IsSelf || events[0].Receipt.Status != "read" {
		t.Fatalf("events = %+v, want 2 self read ReceiptEvents", events)
	}

	// End-to-end Worker advance for both a 1:1 thread and a Signal group thread.
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "v2-sig-read.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	now := time.UnixMilli(1700000005000)
	if err := store.UpsertAccount(sqlite.Account{
		AccountID:   signalDecoderAccountID,
		BridgeKey:   "signal_cli",
		DisplayName: "Signal",
		Mode:        sqlite.AccountModeLive,
		Enabled:     true,
		ConfigJSON:  "{}",
		CreatedAtMS: now.UnixMilli(),
		UpdatedAtMS: now.UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertDevice(sqlite.Device{
		DeviceID:    v2keys.LocalInstallationDeviceID(signalDecoderAccountID),
		AccountID:   signalDecoderAccountID,
		Kind:        sqlite.DeviceKindLocalInstallation,
		State:       sqlite.DeviceStateActive,
		IsCurrent:   true,
		CreatedAtMS: now.UnixMilli(),
		UpdatedAtMS: now.UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	seedSignalConversation(t, store, "conv-sig-dm", "signal:+15551112222")
	seedSignalConversation(t, store, "conv-sig-grp", "signal-group:group-abc")
	if err := store.UpsertIdentity(sqlite.Identity{
		IdentityID:     "id-grp-sender",
		AccountID:      signalDecoderAccountID,
		Kind:           sqlite.IdentityKind("e164"),
		RawValue:       "+15553334444",
		CanonicalValue: "+15553334444",
		MetadataJSON:   "{}",
		CreatedAtMS:    now.UnixMilli(),
		UpdatedAtMS:    now.UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	msgRepo, err := sqlite.NewMessageRepository(store, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	dmRemote := v2keys.SignalIncomingSourceID("signal:+15551112222", "+15551112222", 1700000001000)
	grpRemote := v2keys.SignalIncomingSourceID("signal-group:group-abc", "+15553334444", 1700000002000)
	senderID := "id-grp-sender"
	for _, msg := range []sqlite.Message{
		{MessageID: "msg-sig-dm", ConversationID: "conv-sig-dm", AccountID: signalDecoderAccountID, RemoteMessageID: dmRemote, Direction: sqlite.MessageDirectionIncoming, Body: "dm", State: sqlite.MessageStateActive, OccurredAtMS: 1700000001000},
		{MessageID: "msg-sig-grp", ConversationID: "conv-sig-grp", AccountID: signalDecoderAccountID, RemoteMessageID: grpRemote, SenderIdentityID: &senderID, Direction: sqlite.MessageDirectionIncoming, Body: "grp", State: sqlite.MessageStateActive, OccurredAtMS: 1700000002000},
	} {
		if err := msgRepo.ImportMessage(context.Background(), sqlite.MessageProjection{Message: msg}); err != nil {
			t.Fatal(err)
		}
	}

	reactRepo, err := sqlite.NewReactionRepository(store, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	worker, err := NewWorker(WorkerConfig{
		Store:     store,
		Messages:  msgRepo,
		Reactions: reactRepo,
		Logger:    zerolog.Nop(),
		Now:       func() time.Time { return now },
		Decoders: []DecoderRegistration{{
			Codec:    SignalJSONRPCCodec,
			Platform: bridge.PlatformSignal,
			Decoder:  NewSignalDecoder(),
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	const inboxID = "inbox-sig-read-1"
	if _, err := msgRepo.AppendInbox(context.Background(), sqlite.InboxRecord{
		InboxID:      inboxID,
		AccountID:    record.AccountID,
		Generation:   int64(record.Generation),
		DedupeKey:    record.DedupeKey,
		Codec:        record.Codec,
		CodecVersion: int64(record.CodecVersion),
		Payload:      record.Payload,
	}); err != nil {
		t.Fatal(err)
	}
	if err := worker.processRecord(context.Background(), inboxID, record); err != nil {
		t.Fatalf("processRecord(): %v", err)
	}
	devID := v2keys.LocalInstallationDeviceID(signalDecoderAccountID)
	dmCursor, err := store.GetReadCursor(devID, "conv-sig-dm")
	if err != nil || dmCursor.LastReadAtMS != 1700000001000 || dmCursor.LastReadMessageID == nil || *dmCursor.LastReadMessageID != "msg-sig-dm" {
		t.Fatalf("dmCursor = %+v, err=%v; want 1700000001000 / msg-sig-dm", dmCursor, err)
	}
	grpCursor, err := store.GetReadCursor(devID, "conv-sig-grp")
	if err != nil || grpCursor.LastReadAtMS != 1700000002000 || grpCursor.LastReadMessageID == nil || *grpCursor.LastReadMessageID != "msg-sig-grp" {
		t.Fatalf("grpCursor = %+v, err=%v; want 1700000002000 / msg-sig-grp", grpCursor, err)
	}
}

func TestSignalSelfReadOlderBehindEarlierNewerLiveMessageClampsPrefix(t *testing.T) {
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "v2-sig-prefix.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	now := time.UnixMilli(1700000005000)
	if err := store.UpsertAccount(sqlite.Account{
		AccountID: signalDecoderAccountID, BridgeKey: "signal_cli", DisplayName: "Signal",
		Mode: sqlite.AccountModeLive, Enabled: true, ConfigJSON: "{}", CreatedAtMS: now.UnixMilli(), UpdatedAtMS: now.UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertDevice(sqlite.Device{
		DeviceID: v2keys.LocalInstallationDeviceID(signalDecoderAccountID), AccountID: signalDecoderAccountID,
		Kind: sqlite.DeviceKindLocalInstallation, State: sqlite.DeviceStateActive, IsCurrent: true,
		CreatedAtMS: now.UnixMilli(), UpdatedAtMS: now.UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	seedSignalConversation(t, store, "conv-sig-skew", "signal:+15551119999")
	msgRepo, err := sqlite.NewMessageRepository(store, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	// Newer timestamp inserted FIRST (lower rowid), older timestamp inserted SECOND (higher rowid).
	for _, msg := range []sqlite.Message{
		{
			MessageID: "msg-newer-first", ConversationID: "conv-sig-skew", AccountID: signalDecoderAccountID,
			RemoteMessageID: v2keys.SignalIncomingSourceID("signal:+15551119999", "+15551119999", 1700000002000),
			Direction:       sqlite.MessageDirectionIncoming, Body: "newer first", State: sqlite.MessageStateActive, OccurredAtMS: 1700000002000,
		},
		{
			MessageID: "msg-older-second", ConversationID: "conv-sig-skew", AccountID: signalDecoderAccountID,
			RemoteMessageID: v2keys.SignalIncomingSourceID("signal:+15551119999", "+15551119999", 1700000001000),
			Direction:       sqlite.MessageDirectionIncoming, Body: "older second", State: sqlite.MessageStateActive, OccurredAtMS: 1700000001000,
		},
	} {
		if err := msgRepo.ImportMessage(context.Background(), sqlite.MessageProjection{Message: msg}); err != nil {
			t.Fatal(err)
		}
	}
	reactRepo, err := sqlite.NewReactionRepository(store, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	worker, err := NewWorker(WorkerConfig{
		Store: store, Messages: msgRepo, Reactions: reactRepo, Logger: zerolog.Nop(),
		Now:      func() time.Time { return now },
		Decoders: []DecoderRegistration{{Codec: SignalJSONRPCCodec, Platform: bridge.PlatformSignal, Decoder: NewSignalDecoder()}},
	})
	if err != nil {
		t.Fatal(err)
	}
	line := mustSignalJSON(t, map[string]any{
		"account": signalSelf,
		"envelope": map[string]any{
			"source":    signalSelf,
			"timestamp": 1700000005000,
			"syncMessage": map[string]any{
				"readMessages": []map[string]any{
					{"senderNumber": "+15551119999", "timestamp": 1700000001000},
				},
			},
		},
	})
	rec := mustBuildSignalRecord(t, line)
	const inboxID = "inbox-sig-prefix"
	if _, err := msgRepo.AppendInbox(context.Background(), sqlite.InboxRecord{
		InboxID: inboxID, AccountID: rec.AccountID, Generation: int64(rec.Generation),
		DedupeKey: rec.DedupeKey, Codec: rec.Codec, CodecVersion: int64(rec.CodecVersion), Payload: rec.Payload,
	}); err != nil {
		t.Fatal(err)
	}
	if err := worker.processRecord(context.Background(), inboxID, rec); err != nil {
		t.Fatal(err)
	}
	devID := v2keys.LocalInstallationDeviceID(signalDecoderAccountID)
	cur, err := store.GetReadCursor(devID, "conv-sig-skew")
	if err != nil {
		t.Fatal(err)
	}
	rowIDs, err := msgRepo.GetMessageRowIDs(context.Background(), []string{"msg-newer-first"})
	if err != nil {
		t.Fatal(err)
	}
	newerSeq := rowIDs["msg-newer-first"]
	if newerSeq <= 0 {
		t.Fatalf("newerSeq = %d, want > 0", newerSeq)
	}
	if cur.LastReadAtMS != 1700000001000 || cur.LastReadRowID >= newerSeq || cur.LastReadMessageID == nil || *cur.LastReadMessageID != "msg-older-second" {
		t.Fatalf("clamped prefix cursor = %+v (newerSeq=%d), want LastReadAtMS=1700000001000, LastReadRowID < %d, LastReadMessageID=msg-older-second", cur, newerSeq, newerSeq)
	}
}

func TestSignalSelfReadBackdatedGapAndMultipleClampedIDs(t *testing.T) {
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "v2-sig-r5.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	now := time.UnixMilli(1700000006000)
	if err := store.UpsertAccount(sqlite.Account{
		AccountID: signalDecoderAccountID, BridgeKey: "signal_cli", DisplayName: "Signal",
		Mode: sqlite.AccountModeLive, Enabled: true, ConfigJSON: "{}", CreatedAtMS: now.UnixMilli(), UpdatedAtMS: now.UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	devID := v2keys.LocalInstallationDeviceID(signalDecoderAccountID)
	if err := store.UpsertDevice(sqlite.Device{
		DeviceID: devID, AccountID: signalDecoderAccountID,
		Kind: sqlite.DeviceKindLocalInstallation, State: sqlite.DeviceStateActive, IsCurrent: true,
		CreatedAtMS: now.UnixMilli(), UpdatedAtMS: now.UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	const convID = "conv-sig-r5"
	seedSignalConversation(t, store, convID, "signal:+15551118888")
	msgRepo, err := sqlite.NewMessageRepository(store, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	for _, msg := range []sqlite.Message{
		{
			MessageID: "msg-r5-anchor", ConversationID: convID, AccountID: signalDecoderAccountID,
			RemoteMessageID: v2keys.SignalIncomingSourceID("signal:+15551118888", "+15551118888", 1700000005000),
			Direction:       sqlite.MessageDirectionIncoming, Body: "anchor", State: sqlite.MessageStateActive, OccurredAtMS: 1700000005000,
		},
		{
			MessageID: "msg-r5-gap", ConversationID: convID, AccountID: signalDecoderAccountID,
			RemoteMessageID: v2keys.SignalIncomingSourceID("signal:+15551118888", "+15551118888", 1700000003000),
			Direction:       sqlite.MessageDirectionIncoming, Body: "backdated unread gap", State: sqlite.MessageStateActive, OccurredAtMS: 1700000003000,
		},
		{
			MessageID: "msg-r5-clamp-1", ConversationID: convID, AccountID: signalDecoderAccountID,
			RemoteMessageID: v2keys.SignalIncomingSourceID("signal:+15551118888", "+15551118888", 1700000002000),
			Direction:       sqlite.MessageDirectionIncoming, Body: "clamp 1", State: sqlite.MessageStateActive, OccurredAtMS: 1700000002000,
		},
		{
			MessageID: "msg-r5-clamp-2", ConversationID: convID, AccountID: signalDecoderAccountID,
			RemoteMessageID: v2keys.SignalIncomingSourceID("signal:+15551118888", "+15551118888", 1700000001500),
			Direction:       sqlite.MessageDirectionIncoming, Body: "clamp 2", State: sqlite.MessageStateActive, OccurredAtMS: 1700000001500,
		},
	} {
		if err := msgRepo.ImportMessage(context.Background(), sqlite.MessageProjection{Message: msg}); err != nil {
			t.Fatal(err)
		}
	}
	seqs, err := msgRepo.GetMessageRowIDs(context.Background(), []string{"msg-r5-anchor", "msg-r5-gap"})
	if err != nil {
		t.Fatal(err)
	}
	anchorID := "msg-r5-anchor"
	if err := store.UpsertReadCursor(sqlite.ReadCursor{
		AccountID: signalDecoderAccountID, DeviceID: devID, ConversationID: convID,
		LastReadMessageID: &anchorID, LastReadAtMS: 1700000005000, LastReadRowID: seqs["msg-r5-anchor"],
		UpdatedAtMS: now.UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}

	reactRepo, err := sqlite.NewReactionRepository(store, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	worker, err := NewWorker(WorkerConfig{
		Store: store, Messages: msgRepo, Reactions: reactRepo, Logger: zerolog.Nop(),
		Now:      func() time.Time { return now },
		Decoders: []DecoderRegistration{{Codec: SignalJSONRPCCodec, Platform: bridge.PlatformSignal, Decoder: NewSignalDecoder()}},
	})
	if err != nil {
		t.Fatal(err)
	}

	sendSelfRead := func(inboxID string, targetTS int64) {
		t.Helper()
		line := mustSignalJSON(t, map[string]any{
			"account": signalSelf,
			"envelope": map[string]any{
				"source":    signalSelf,
				"timestamp": now.UnixMilli(),
				"syncMessage": map[string]any{
					"readMessages": []map[string]any{
						{"senderNumber": "+15551118888", "timestamp": targetTS},
					},
				},
			},
		})
		rec := mustBuildSignalRecord(t, line)
		if _, err := msgRepo.AppendInbox(context.Background(), sqlite.InboxRecord{
			InboxID: inboxID, AccountID: rec.AccountID, Generation: int64(rec.Generation),
			DedupeKey: rec.DedupeKey + "-" + inboxID, Codec: rec.Codec, CodecVersion: int64(rec.CodecVersion), Payload: rec.Payload,
		}); err != nil {
			t.Fatal(err)
		}
		if err := worker.processRecord(context.Background(), inboxID, rec); err != nil {
			t.Fatal(err)
		}
	}

	// Self-read 1 (ts=2000 < existing cursor ts=5000) still detects backdated msg-r5-gap (ts=3000 > 2000).
	sendSelfRead("inbox-r5-1", 1700000002000)
	cur1, err := store.GetReadCursor(devID, convID)
	if err != nil {
		t.Fatal(err)
	}
	if cur1.LastReadAtMS != 1700000005000 || cur1.LastReadRowID >= seqs["msg-r5-gap"] ||
		!reflect.DeepEqual(cur1.ClampedMessageIDs, []string{"msg-r5-clamp-1"}) {
		t.Fatalf("after self-read 1 cursor = %+v (gapSeq=%d), want LastReadAtMS=5000, LastReadRowID<%d, ClampedMessageIDs=[msg-r5-clamp-1]", cur1, seqs["msg-r5-gap"], seqs["msg-r5-gap"])
	}

	// Second clamped self-read preserves both msg-r5-clamp-1 and msg-r5-clamp-2 in ClampedMessageIDs.
	sendSelfRead("inbox-r5-2", 1700000001500)
	cur2, err := store.GetReadCursor(devID, convID)
	if err != nil {
		t.Fatal(err)
	}
	if cur2.LastReadAtMS != 1700000005000 || cur2.LastReadRowID >= seqs["msg-r5-gap"] ||
		!reflect.DeepEqual(cur2.ClampedMessageIDs, []string{"msg-r5-clamp-1", "msg-r5-clamp-2"}) {
		t.Fatalf("after self-read 2 cursor = %+v, want both clamped IDs preserved", cur2)
	}
}

func TestSignalSelfReadSameMillisecondOtherSenderRemainsUncovered(t *testing.T) {
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "v2-sig-same-ms.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	now := time.UnixMilli(1700000006000)
	if err := store.UpsertAccount(sqlite.Account{
		AccountID: signalDecoderAccountID, BridgeKey: "signal_cli", DisplayName: "Signal",
		Mode: sqlite.AccountModeLive, Enabled: true, ConfigJSON: "{}", CreatedAtMS: now.UnixMilli(), UpdatedAtMS: now.UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	devID := v2keys.LocalInstallationDeviceID(signalDecoderAccountID)
	if err := store.UpsertDevice(sqlite.Device{
		DeviceID: devID, AccountID: signalDecoderAccountID,
		Kind: sqlite.DeviceKindLocalInstallation, State: sqlite.DeviceStateActive, IsCurrent: true,
		CreatedAtMS: now.UnixMilli(), UpdatedAtMS: now.UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	const convID = "conv-sig-grp-tie"
	if err := store.UpsertConversation(sqlite.Conversation{
		ConversationID: convID, AccountID: signalDecoderAccountID, RemoteConversationID: "signal:group:grp-tie",
		Kind: sqlite.ConversationKindGroup, NotificationMode: sqlite.NotificationModeAll, MetadataJSON: "{}",
		CreatedAtMS: now.UnixMilli(), UpdatedAtMS: now.UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	for _, sender := range []struct {
		id, raw, norm string
	}{
		{"id-alice", "+15551110001", "+15551110001"},
		{"id-bob", "+15551110002", "+15551110002"},
	} {
		if err := store.UpsertIdentity(sqlite.Identity{
			IdentityID: sender.id, AccountID: signalDecoderAccountID, RawValue: sender.raw, CanonicalValue: sender.norm,
			Kind: sqlite.IdentityKind("e164"), MetadataJSON: "{}", CreatedAtMS: now.UnixMilli(), UpdatedAtMS: now.UnixMilli(),
		}); err != nil {
			t.Fatal(err)
		}
	}
	msgRepo, err := sqlite.NewMessageRepository(store, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	const sharedTS = 1700000005000
	aliceID, bobID := "id-alice", "id-bob"
	for _, msg := range []sqlite.Message{
		{
			MessageID: "msg-alice-tie", ConversationID: convID, AccountID: signalDecoderAccountID,
			SenderIdentityID: &aliceID,
			RemoteMessageID:  v2keys.SignalIncomingSourceID("signal:group:grp-tie", "+15551110001", sharedTS),
			Direction:        sqlite.MessageDirectionIncoming, Body: "from alice", State: sqlite.MessageStateActive, OccurredAtMS: sharedTS,
		},
		{
			MessageID: "msg-bob-tie", ConversationID: convID, AccountID: signalDecoderAccountID,
			SenderIdentityID: &bobID,
			RemoteMessageID:  v2keys.SignalIncomingSourceID("signal:group:grp-tie", "+15551110002", sharedTS),
			Direction:        sqlite.MessageDirectionIncoming, Body: "from bob", State: sqlite.MessageStateActive, OccurredAtMS: sharedTS,
		},
	} {
		if err := msgRepo.ImportMessage(context.Background(), sqlite.MessageProjection{Message: msg}); err != nil {
			t.Fatal(err)
		}
	}
	seqs, err := msgRepo.GetMessageRowIDs(context.Background(), []string{"msg-alice-tie", "msg-bob-tie"})
	if err != nil {
		t.Fatal(err)
	}
	if seqs["msg-alice-tie"] >= seqs["msg-bob-tie"] {
		t.Fatalf("unexpected seq order: %+v", seqs)
	}

	reactRepo, err := sqlite.NewReactionRepository(store, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	worker, err := NewWorker(WorkerConfig{
		Store: store, Messages: msgRepo, Reactions: reactRepo, Logger: zerolog.Nop(),
		Now:      func() time.Time { return now },
		Decoders: []DecoderRegistration{{Codec: SignalJSONRPCCodec, Platform: bridge.PlatformSignal, Decoder: NewSignalDecoder()}},
	})
	if err != nil {
		t.Fatal(err)
	}
	line := mustSignalJSON(t, map[string]any{
		"account": signalSelf,
		"envelope": map[string]any{
			"source":    signalSelf,
			"timestamp": now.UnixMilli(),
			"syncMessage": map[string]any{
				"readMessages": []map[string]any{
					{"senderNumber": "+15551110002", "timestamp": sharedTS},
				},
			},
		},
	})
	rec := mustBuildSignalRecord(t, line)
	const inboxID = "inbox-r6-tie"
	if _, err := msgRepo.AppendInbox(context.Background(), sqlite.InboxRecord{
		InboxID: inboxID, AccountID: rec.AccountID, Generation: int64(rec.Generation),
		DedupeKey: rec.DedupeKey, Codec: rec.Codec, CodecVersion: int64(rec.CodecVersion), Payload: rec.Payload,
	}); err != nil {
		t.Fatal(err)
	}
	if err := worker.processRecord(context.Background(), inboxID, rec); err != nil {
		t.Fatal(err)
	}
	cur, err := store.GetReadCursor(devID, convID)
	if err != nil {
		t.Fatal(err)
	}
	if cur.LastReadRowID >= seqs["msg-alice-tie"] || !reflect.DeepEqual(cur.ClampedMessageIDs, []string{"msg-bob-tie"}) {
		t.Fatalf("cursor = %+v (aliceSeq=%d, bobSeq=%d), want LastReadRowID < %d and ClampedMessageIDs=[msg-bob-tie]", cur, seqs["msg-alice-tie"], seqs["msg-bob-tie"], seqs["msg-alice-tie"])
	}
}
