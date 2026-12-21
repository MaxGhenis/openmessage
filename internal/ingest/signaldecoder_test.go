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
	"strconv"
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
					TargetAuthor:      "+15557654321",
					TargetTimestampMS: targetTimestamp,
					Actor:             bridge.IdentityRef{Raw: "+15551234567", Name: "Taylor"},
					Emoji:             "👍",
					Action:            bridge.ReactionRemove,
					OccurredAt:        time.UnixMilli(reactionTimestamp),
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
					TargetAuthor:          signalSelf,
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
	// Combined phone + ACI envelopes must derive immutable dedupe keys
	// independent of mutable contact resolution while keeping distinct ACIs
	// sharing the same phone separate.
	combA := []byte(`{"account":"+15551230000","envelope":{"sourceNumber":"+15559998888","sourceUuid":"aaaaaaaa-1111-2222-3333-444444444444","timestamp":1700000000800,"dataMessage":{"timestamp":1700000000800,"message":"from A"}}}`)
	combB := []byte(`{"account":"+15551230000","envelope":{"sourceNumber":"+15559998888","sourceUuid":"bbbbbbbb-1111-2222-3333-444444444444","timestamp":1700000000800,"dataMessage":{"timestamp":1700000000800,"message":"from B"}}}`)
	recA1, _, err := BuildSignalIngress(signalDecoderAccountID, 3, signalSelf, combA, "", "", signalDecoderReceivedAt)
	if err != nil {
		t.Fatalf("BuildSignalIngress(combA unresolved): %v", err)
	}
	recA2, _, err := BuildSignalIngress(signalDecoderAccountID, 3, signalSelf, combA, "aaaaaaaa-1111-2222-3333-444444444444", "", signalDecoderReceivedAt)
	if err != nil {
		t.Fatalf("BuildSignalIngress(combA resolved): %v", err)
	}
	recB, _, err := BuildSignalIngress(signalDecoderAccountID, 3, signalSelf, combB, "bbbbbbbb-1111-2222-3333-444444444444", "", signalDecoderReceivedAt)
	if err != nil {
		t.Fatalf("BuildSignalIngress(combB): %v", err)
	}
	if recA1.DedupeKey != recA2.DedupeKey {
		t.Fatalf("combined phone+ACI dedupe key drifted across resolution states: %q vs %q", recA1.DedupeKey, recA2.DedupeKey)
	}
	if recA1.DedupeKey == recB.DedupeKey {
		t.Fatalf("distinct ACIs sharing a phone collided on dedupe key %q", recA1.DedupeKey)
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

func TestSignalOutgoingCollisionFallbackResolvesReplayAndInboundReactions(t *testing.T) {
	const (
		remoteConversationID = "signal:+16505550100"
		conversationID       = "signal-fallback-conversation"
		timestamp            = int64(1_700_000_006_000)
		displacedMessageID   = "migrated-displaced-numeric"
		migratedMessageID    = "migrated-signal-fallback"
		displacedIdentityID  = "signal-old-me-identity"
	)
	harness := newSignalWorkerHarness(t, "fallback-alias.sqlite3")
	seedSignalConversation(t, harness.store, conversationID, remoteConversationID)
	if err := harness.store.UpsertIdentity(sqlite.Identity{
		IdentityID:     displacedIdentityID,
		AccountID:      signalDecoderAccountID,
		Kind:           sqlite.IdentityKind("e164"),
		CanonicalValue: "+15559990000",
		RawValue:       "+15559990000",
		DisplayName:    "Old Me",
		IsSelf:         false,
		MetadataJSON:   `{}`,
		CreatedAtMS:    signalDecoderReceivedAt.UnixMilli(),
		UpdatedAtMS:    signalDecoderReceivedAt.UnixMilli(),
	}); err != nil {
		t.Fatalf("UpsertIdentity(displaced): %v", err)
	}
	displacedSender := displacedIdentityID
	if err := harness.messages.ImportMessage(context.Background(), sqlite.MessageProjection{
		Message: sqlite.Message{
			MessageID:        displacedMessageID,
			ConversationID:   conversationID,
			AccountID:        signalDecoderAccountID,
			RemoteMessageID:  "1700000006000",
			SenderIdentityID: &displacedSender,
			Direction:        sqlite.MessageDirectionOutgoing,
			Body:             "previous account message",
			State:            sqlite.MessageStateActive,
			OccurredAtMS:     timestamp,
		},
	}); err != nil {
		t.Fatalf("ImportMessage(displaced numeric): %v", err)
	}
	fallbackRemoteID := "1700000006000:" + v2keys.SignalIncomingSourceID(remoteConversationID, "+15551230000", timestamp)
	replyTarget := "parent-remote-id"
	if err := harness.messages.ImportMessage(context.Background(), sqlite.MessageProjection{
		Message: sqlite.Message{
			MessageID:       migratedMessageID,
			ConversationID:  conversationID,
			AccountID:       signalDecoderAccountID,
			RemoteMessageID: fallbackRemoteID,
			Direction:       sqlite.MessageDirectionOutgoing,
			Body:            "migrated fallback body",
			ReplyToRemoteID: &replyTarget,
			State:           sqlite.MessageStateActive,
			OccurredAtMS:    timestamp,
		},
	}); err != nil {
		t.Fatalf("ImportMessage(fallback): %v", err)
	}
	harness.start(t)

	// Inbound reaction before replay must resolve the current account's fallback row,
	// not the displaced previous account's numeric row at the same timestamp.
	reactLine := []byte(`{"account":"+15551230000","envelope":{"sourceNumber":"+16505550100","sourceName":"Peer","timestamp":1700000006500,"dataMessage":{"timestamp":1700000006500,"reaction":{"emoji":"🔥","target":{"timestamp":1700000006000,"authorNumber":"+15551230000"}}}}}`)
	if err := harness.sink.AppendIngress(context.Background(), mustBuildSignalRecord(t, reactLine)); err != nil {
		t.Fatalf("AppendIngress(reaction): %v", err)
	}
	waitSignalCondition(t, "Signal inbound reaction through fallback alias", func() bool {
		return harness.counters.Snapshot(signalDecoderAccountID).ReactionsApplied == 1
	})
	assertSingleActiveReaction(t, harness.reactions, migratedMessageID, "🔥", "+16505550100", false)

	// Outgoing sync replay must converge onto the current account's fallback row,
	// preserve its reply_to_remote_id, and leave the previous account's row untouched.
	syncLine := []byte(`{"account":"+15551230000","envelope":{"sourceNumber":"+15551230000","timestamp":1700000006000,"syncMessage":{"sentMessage":{"timestamp":1700000006000,"destinationServiceId":"7a81fd95-20f1-4437-86e2-d5c93ba18851","message":"outgoing sync replay"}}}}`)
	record := mustBuildSignalRecordWithResolutions(t, syncLine, "", "+16505550100")
	if err := harness.sink.AppendIngress(context.Background(), record); err != nil {
		t.Fatalf("AppendIngress(sync): %v", err)
	}
	waitSignalCondition(t, "Signal outgoing fallback alias convergence", func() bool {
		message, err := harness.messages.GetMessageByRemote(
			context.Background(), signalDecoderAccountID, conversationID, fallbackRemoteID,
		)
		return err == nil && message.Body == "outgoing sync replay"
	})
	if got := countSignalRows(t, harness.path, "messages"); got != 2 {
		t.Fatalf("message rows = %d, want two rows (displaced numeric + converged fallback)", got)
	}
	fallbackMsg, err := harness.messages.GetMessageByRemote(
		context.Background(), signalDecoderAccountID, conversationID, fallbackRemoteID,
	)
	if err != nil {
		t.Fatalf("GetMessageByRemote(fallback): %v", err)
	}
	if fallbackMsg.ReplyToRemoteID == nil || *fallbackMsg.ReplyToRemoteID != replyTarget {
		t.Fatalf("fallback reply_to_remote_id = %v, want %q", fallbackMsg.ReplyToRemoteID, replyTarget)
	}
	displacedMsg, err := harness.messages.GetMessageByRemote(
		context.Background(), signalDecoderAccountID, conversationID, "1700000006000",
	)
	if err != nil {
		t.Fatalf("GetMessageByRemote(displaced): %v", err)
	}
	if displacedMsg.Body != "previous account message" || displacedMsg.SenderIdentityID == nil || *displacedMsg.SenderIdentityID != displacedIdentityID {
		t.Fatalf("displaced previous-account row was mutated: %+v", displacedMsg)
	}

	// Switching back to the previous account must resolve its own numeric row
	// for both reactions and replay, leaving the other account's fallback intact.
	oldReactLine := []byte(`{"account":"+15559990000","envelope":{"sourceNumber":"+16505550100","sourceName":"Peer","timestamp":1700000006600,"dataMessage":{"timestamp":1700000006600,"reaction":{"emoji":"🎉","target":{"timestamp":1700000006000,"authorNumber":"+15559990000"}}}}}`)
	if err := harness.sink.AppendIngress(context.Background(), mustBuildSignalRecord(t, oldReactLine)); err != nil {
		t.Fatalf("AppendIngress(oldMe reaction): %v", err)
	}
	waitSignalCondition(t, "Signal inbound reaction after switching back to oldMe", func() bool {
		return harness.counters.Snapshot(signalDecoderAccountID).ReactionsApplied == 2
	})
	assertSingleActiveReaction(t, harness.reactions, displacedMessageID, "🎉", "+16505550100", false)

	oldSyncLine := []byte(`{"account":"+15559990000","envelope":{"sourceNumber":"+15559990000","timestamp":1700000006000,"syncMessage":{"sentMessage":{"timestamp":1700000006000,"destinationServiceId":"7a81fd95-20f1-4437-86e2-d5c93ba18851","message":"old account replay"}}}}`)
	oldRecord := mustBuildSignalRecordWithResolutions(t, oldSyncLine, "", "+16505550100")
	if err := harness.sink.AppendIngress(context.Background(), oldRecord); err != nil {
		t.Fatalf("AppendIngress(oldMe sync): %v", err)
	}
	waitSignalCondition(t, "Signal oldMe numeric row convergence", func() bool {
		message, err := harness.messages.GetMessageByRemote(
			context.Background(), signalDecoderAccountID, conversationID, "1700000006000",
		)
		return err == nil && message.Body == "old account replay"
	})
	if got := countSignalRows(t, harness.path, "messages"); got != 2 {
		t.Fatalf("message rows after oldMe replay = %d, want 2", got)
	}
	fallbackAfter, err := harness.messages.GetMessageByRemote(
		context.Background(), signalDecoderAccountID, conversationID, fallbackRemoteID,
	)
	if err != nil {
		t.Fatalf("GetMessageByRemote(fallback after oldMe replay): %v", err)
	}
	if fallbackAfter.Body != "outgoing sync replay" || fallbackAfter.ReplyToRemoteID == nil || *fallbackAfter.ReplyToRemoteID != replyTarget {
		t.Fatalf("other account fallback was overwritten by oldMe replay: %+v", fallbackAfter)
	}
	displacedAfter, err := harness.messages.GetMessageByRemote(
		context.Background(), signalDecoderAccountID, conversationID, "1700000006000",
	)
	if err != nil {
		t.Fatalf("GetMessageByRemote(displaced after oldMe replay): %v", err)
	}
	if displacedAfter.SenderIdentityID == nil || *displacedAfter.SenderIdentityID != displacedIdentityID {
		t.Fatalf("displaced row lost sender_identity_id after oldMe replay: %+v", displacedAfter)
	}
	// Switching back to oldMe and replaying a verified outgoing transcript must
	// promote oldMe's identity to IsSelf=true so EditMessageV2 allows edits.
	reconnectedIdent, err := harness.store.GetIdentity(displacedIdentityID)
	if err != nil || !reconnectedIdent.IsSelf {
		t.Fatalf("reconnected oldMe identity after verified outgoing transcript = (%+v, %v), want IsSelf=true", reconnectedIdent, err)
	}

	// While account B (+15550001111) is connected, a peer reaction naming
	// displaced account A (+15559990000) by E.164 phone number must resolve A's
	// migrated outgoing numeric row rather than being dropped as orphaned.
	displacedPhoneReactLine := []byte(`{"account":"+15550001111","envelope":{"sourceNumber":"+16505550100","sourceName":"Peer","timestamp":1700000006700,"dataMessage":{"timestamp":1700000006700,"reaction":{"emoji":"🔥","target":{"timestamp":1700000006000,"authorNumber":"+15559990000"}}}}}`)
	if err := harness.sink.AppendIngress(context.Background(), mustBuildSignalRecord(t, displacedPhoneReactLine)); err != nil {
		t.Fatalf("AppendIngress(displaced E.164 reaction while other account active): %v", err)
	}
	waitSignalCondition(t, "Signal reaction naming displaced account by E.164", func() bool {
		return harness.counters.Snapshot(signalDecoderAccountID).ReactionsApplied == 3
	})
	assertSingleActiveReaction(t, harness.reactions, displacedMessageID, "🔥", "+16505550100", false)

	// Switching back to account B (+15551230000) via a verified live outgoing
	// transcript must demote account A (+15559990000) back to IsSelf=false so
	// (a) A's historical messages are dispatched as DisplacedOutgoing rather
	// than Outgoing=true, and (b) a peer reaction naming A cannot match B's
	// senderless outgoing numeric row.
	switchBackBSync := []byte(`{"account":"+15551230000","envelope":{"sourceNumber":"+15551230000","timestamp":1700000006800,"syncMessage":{"sentMessage":{"timestamp":1700000006800,"destinationServiceId":"7a81fd95-20f1-4437-86e2-d5c93ba18851","message":"back to account B"}}}}`)
	if err := harness.sink.AppendIngress(context.Background(), mustBuildSignalRecordWithResolutions(t, switchBackBSync, "", "+16505550100")); err != nil {
		t.Fatalf("AppendIngress(switchBackB): %v", err)
	}
	waitSignalCondition(t, "Signal switch back to account B", func() bool {
		msg, err := harness.messages.GetMessageByRemote(context.Background(), signalDecoderAccountID, conversationID, "1700000006800")
		return err == nil && msg.Body == "back to account B"
	})
	demotedOldMe, err := harness.store.GetIdentity(displacedIdentityID)
	if err != nil || demotedOldMe.IsSelf {
		t.Fatalf("oldMe identity after switching back to B = (%+v, %v), want IsSelf=false", demotedOldMe, err)
	}
	// Seed a senderless outgoing numeric row owned by B at 1700000006900; a
	// peer reaction naming A (+15559990000) while B is active must NOT attach
	// to B's senderless row.
	if err := harness.messages.ImportMessage(context.Background(), sqlite.MessageProjection{
		Message: sqlite.Message{
			MessageID:       "b-senderless-numeric",
			ConversationID:  conversationID,
			AccountID:       signalDecoderAccountID,
			RemoteMessageID: "1700000006900",
			Direction:       sqlite.MessageDirectionOutgoing,
			Body:            "B senderless numeric",
			State:           sqlite.MessageStateActive,
			OccurredAtMS:    1_700_000_006_900,
		},
	}); err != nil {
		t.Fatalf("ImportMessage(b-senderless-numeric): %v", err)
	}
	beforeWrongOwnerOrphans := harness.counters.Snapshot(signalDecoderAccountID).ReactionsOrphaned
	wrongOwnerReact := []byte(`{"account":"+15551230000","envelope":{"sourceNumber":"+16505550100","sourceName":"Peer","timestamp":1700000006950,"dataMessage":{"timestamp":1700000006950,"reaction":{"emoji":"😮","target":{"timestamp":1700000006900,"authorNumber":"+15559990000"}}}}}`)
	if err := harness.sink.AppendIngress(context.Background(), mustBuildSignalRecord(t, wrongOwnerReact)); err != nil {
		t.Fatalf("AppendIngress(wrongOwnerReact): %v", err)
	}
	waitSignalCondition(t, "Signal non-current E.164 reaction orphaned instead of hitting B senderless row", func() bool {
		return harness.counters.Snapshot(signalDecoderAccountID).ReactionsOrphaned == beforeWrongOwnerOrphans+1
	})
	assertNoActiveReactions(t, harness.reactions, "b-senderless-numeric")

	// Account-switch BEFORE any outgoing transcript from the new account:
	// mark +15559990000 IsSelf=true, then deliver a live peer reaction captured
	// under +15551230000 targeting +15559990000 at a senderless outgoing row.
	// The live frame's captured account must immediately demote +15559990000
	// and orphan the reaction instead of hitting the senderless row.
	if oldIdent, gErr := harness.store.GetIdentity(displacedIdentityID); gErr == nil {
		oldIdent.IsSelf = true
		if uErr := harness.store.UpsertIdentity(oldIdent); uErr != nil {
			t.Fatalf("UpsertIdentity(re-mark old self): %v", uErr)
		}
	} else {
		t.Fatalf("GetIdentity(displacedIdentityID): %v", gErr)
	}
	beforeSwitchOrphans := harness.counters.Snapshot(signalDecoderAccountID).ReactionsOrphaned
	switchPeerReact := []byte(`{"account":"+15551230000","envelope":{"sourceNumber":"+16505550100","sourceName":"Peer","timestamp":1700000006960,"dataMessage":{"timestamp":1700000006960,"reaction":{"emoji":"😢","target":{"timestamp":1700000006900,"authorNumber":"+15559990000"}}}}}`)
	if err := harness.sink.AppendIngress(context.Background(), mustBuildSignalRecord(t, switchPeerReact)); err != nil {
		t.Fatalf("AppendIngress(switchPeerReact): %v", err)
	}
	waitSignalCondition(t, "Signal pre-sync peer reaction demotes previous account and orphans", func() bool {
		return harness.counters.Snapshot(signalDecoderAccountID).ReactionsOrphaned == beforeSwitchOrphans+1
	})
	assertNoActiveReactions(t, harness.reactions, "b-senderless-numeric")
	if oldAfter, gErr := harness.store.GetIdentity(displacedIdentityID); gErr != nil || oldAfter.IsSelf {
		t.Fatalf("previous Signal account remained IsSelf=true after live frame on new account: %+v, %v", oldAfter, gErr)
	}

	// A displaced previous-account local:<hash> row must never be overwritten
	// by the current account's replay at the same timestamp.
	const aliasTS = int64(1_700_000_007_000)
	localAlias := v2keys.SignalLocalAlias(remoteConversationID, aliasTS)
	if err := harness.messages.ImportMessage(context.Background(), sqlite.MessageProjection{
		Message: sqlite.Message{
			MessageID:        "migrated-displaced-local",
			ConversationID:   conversationID,
			AccountID:        signalDecoderAccountID,
			RemoteMessageID:  localAlias,
			SenderIdentityID: &displacedSender,
			Direction:        sqlite.MessageDirectionOutgoing,
			Body:             "oldMe desktop local row",
			State:            sqlite.MessageStateActive,
			OccurredAtMS:     aliasTS,
		},
	}); err != nil {
		t.Fatalf("ImportMessage(displaced local): %v", err)
	}
	newAliasSync := []byte(`{"account":"+15551230000","envelope":{"sourceNumber":"+15551230000","timestamp":1700000007000,"syncMessage":{"sentMessage":{"timestamp":1700000007000,"destinationServiceId":"7a81fd95-20f1-4437-86e2-d5c93ba18851","message":"current account at alias ts"}}}}`)
	if err := harness.sink.AppendIngress(context.Background(), mustBuildSignalRecordWithResolutions(t, newAliasSync, "", "+16505550100")); err != nil {
		t.Fatalf("AppendIngress(alias collision sync): %v", err)
	}
	wantNewFallback := "1700000007000:" + v2keys.SignalIncomingSourceID(remoteConversationID, "+15551230000", aliasTS)
	waitSignalCondition(t, "Signal current account creates fallback instead of overwriting displaced local alias", func() bool {
		msg, err := harness.messages.GetMessageByRemote(context.Background(), signalDecoderAccountID, conversationID, wantNewFallback)
		return err == nil && msg.Body == "current account at alias ts"
	})
	oldLocalAfter, err := harness.messages.GetMessageByRemote(context.Background(), signalDecoderAccountID, conversationID, localAlias)
	if err != nil {
		t.Fatalf("GetMessageByRemote(displaced local): %v", err)
	}
	if oldLocalAfter.Body != "oldMe desktop local row" || oldLocalAfter.SenderIdentityID == nil || *oldLocalAfter.SenderIdentityID != displacedIdentityID {
		t.Fatalf("displaced local alias was overwritten: %+v", oldLocalAfter)
	}

	// Reverse alias replay: previous account's numeric row was stored under its
	// ACI while the current account's Desktop local row preserves its explicit
	// self sender identity (+15551230000). Replaying the previous account via its
	// phone number (+15559990000) must NOT overwrite the current account's local row.
	const reverseTS = int64(1_700_000_008_000)
	const oldACIIdentityID = "signal-old-me-aci-identity"
	const selfIdentityID = "signal-current-me-identity"
	if err := harness.store.UpsertIdentity(sqlite.Identity{
		IdentityID:     oldACIIdentityID,
		AccountID:      signalDecoderAccountID,
		Kind:           sqlite.IdentityKind("signal_aci"),
		CanonicalValue: "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee",
		RawValue:       "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee",
		DisplayName:    "Old Me ACI",
		IsSelf:         false,
		MetadataJSON:   `{}`,
		CreatedAtMS:    signalDecoderReceivedAt.UnixMilli(),
		UpdatedAtMS:    signalDecoderReceivedAt.UnixMilli(),
	}); err != nil {
		t.Fatalf("UpsertIdentity(oldACI): %v", err)
	}
	if err := harness.store.UpsertIdentity(sqlite.Identity{
		IdentityID:     selfIdentityID,
		AccountID:      signalDecoderAccountID,
		Kind:           sqlite.IdentityKind("e164"),
		CanonicalValue: "+15551230000",
		RawValue:       "+15551230000",
		DisplayName:    "Current Me",
		IsSelf:         true,
		MetadataJSON:   `{}`,
		CreatedAtMS:    signalDecoderReceivedAt.UnixMilli(),
		UpdatedAtMS:    signalDecoderReceivedAt.UnixMilli(),
	}); err != nil {
		t.Fatalf("UpsertIdentity(self): %v", err)
	}
	storedSelfIdentity, err := harness.store.GetIdentityByCanonical(signalDecoderAccountID, sqlite.IdentityKind("e164"), "+15551230000")
	if err != nil {
		t.Fatalf("GetIdentityByCanonical(self): %v", err)
	}
	resolvedSelfIdentityID := storedSelfIdentity.IdentityID
	oldACISender := oldACIIdentityID
	currentSelfSender := resolvedSelfIdentityID
	reverseAlias := v2keys.SignalLocalAlias(remoteConversationID, reverseTS)
	if err := harness.messages.ImportMessage(context.Background(), sqlite.MessageProjection{
		Message: sqlite.Message{
			MessageID:        "migrated-old-aci-numeric",
			ConversationID:   conversationID,
			AccountID:        signalDecoderAccountID,
			RemoteMessageID:  "1700000008000",
			SenderIdentityID: &oldACISender,
			Direction:        sqlite.MessageDirectionOutgoing,
			Body:             "oldMe ACI numeric row",
			State:            sqlite.MessageStateActive,
			OccurredAtMS:     reverseTS,
		},
	}); err != nil {
		t.Fatalf("ImportMessage(old ACI numeric): %v", err)
	}
	if err := harness.messages.ImportMessage(context.Background(), sqlite.MessageProjection{
		Message: sqlite.Message{
			MessageID:        "migrated-current-me-local",
			ConversationID:   conversationID,
			AccountID:        signalDecoderAccountID,
			RemoteMessageID:  reverseAlias,
			SenderIdentityID: &currentSelfSender,
			Direction:        sqlite.MessageDirectionOutgoing,
			Body:             "currentMe desktop local row",
			State:            sqlite.MessageStateActive,
			OccurredAtMS:     reverseTS,
		},
	}); err != nil {
		t.Fatalf("ImportMessage(currentMe local): %v", err)
	}
	reverseOldSync := []byte(`{"account":"+15559990000","envelope":{"sourceNumber":"+15559990000","timestamp":1700000008000,"syncMessage":{"sentMessage":{"timestamp":1700000008000,"destinationServiceId":"7a81fd95-20f1-4437-86e2-d5c93ba18851","message":"oldMe phone replay"}}}}`)
	if err := harness.sink.AppendIngress(context.Background(), mustBuildSignalRecordWithResolutions(t, reverseOldSync, "", "+16505550100")); err != nil {
		t.Fatalf("AppendIngress(reverse old sync): %v", err)
	}
	wantReverseFallback := "1700000008000:" + v2keys.SignalIncomingSourceID(remoteConversationID, "+15559990000", reverseTS)
	waitSignalCondition(t, "Signal reverse alias replay creates fallback without overwriting currentMe local row", func() bool {
		msg, err := harness.messages.GetMessageByRemote(context.Background(), signalDecoderAccountID, conversationID, wantReverseFallback)
		return err == nil && msg.Body == "oldMe phone replay"
	})
	currentLocalAfter, err := harness.messages.GetMessageByRemote(context.Background(), signalDecoderAccountID, conversationID, reverseAlias)
	if err != nil {
		t.Fatalf("GetMessageByRemote(currentMe local): %v", err)
	}
	if currentLocalAfter.Body != "currentMe desktop local row" || currentLocalAfter.SenderIdentityID == nil || *currentLocalAfter.SenderIdentityID != resolvedSelfIdentityID {
		t.Fatalf("currentMe local row was overwritten by reverse-alias replay: %+v", currentLocalAfter)
	}

	// Even when the local alias row is completely senderless (SenderIdentityID==nil),
	// a conflict on the numeric row at the same timestamp must block adopting the
	// senderless local alias on replay or inbound reaction.
	const senderlessTS = int64(1_700_000_009_000)
	senderlessAlias := v2keys.SignalLocalAlias(remoteConversationID, senderlessTS)
	if err := harness.messages.ImportMessage(context.Background(), sqlite.MessageProjection{
		Message: sqlite.Message{
			MessageID:        "migrated-old-aci-numeric-2",
			ConversationID:   conversationID,
			AccountID:        signalDecoderAccountID,
			RemoteMessageID:  "1700000009000",
			SenderIdentityID: &oldACISender,
			Direction:        sqlite.MessageDirectionOutgoing,
			Body:             "oldMe ACI numeric row 2",
			State:            sqlite.MessageStateActive,
			OccurredAtMS:     senderlessTS,
		},
	}); err != nil {
		t.Fatalf("ImportMessage(old ACI numeric 2): %v", err)
	}
	if err := harness.messages.ImportMessage(context.Background(), sqlite.MessageProjection{
		Message: sqlite.Message{
			MessageID:       "migrated-senderless-local",
			ConversationID:  conversationID,
			AccountID:       signalDecoderAccountID,
			RemoteMessageID: senderlessAlias,
			Direction:       sqlite.MessageDirectionOutgoing,
			Body:            "senderless desktop local row",
			State:           sqlite.MessageStateActive,
			OccurredAtMS:    senderlessTS,
		},
	}); err != nil {
		t.Fatalf("ImportMessage(senderless local): %v", err)
	}
	// Inbound reaction before fallback exists must orphan rather than attach to
	// either the conflicting ACI numeric row or the senderless local alias.
	beforeSenderlessOrphans := harness.counters.Snapshot(signalDecoderAccountID).ReactionsOrphaned
	senderlessReact := []byte(`{"account":"+15559990000","envelope":{"sourceNumber":"+16505550100","sourceName":"Peer","timestamp":1700000009100,"dataMessage":{"timestamp":1700000009100,"reaction":{"emoji":"😮","target":{"timestamp":1700000009000,"authorNumber":"+15559990000"}}}}}`)
	if err := harness.sink.AppendIngress(context.Background(), mustBuildSignalRecord(t, senderlessReact)); err != nil {
		t.Fatalf("AppendIngress(senderless collision reaction): %v", err)
	}
	waitSignalCondition(t, "Signal inbound reaction orphans instead of hitting senderless local alias", func() bool {
		return harness.counters.Snapshot(signalDecoderAccountID).ReactionsOrphaned == beforeSenderlessOrphans+1
	})
	assertNoActiveReactions(t, harness.reactions, "migrated-old-aci-numeric-2")
	assertNoActiveReactions(t, harness.reactions, "migrated-senderless-local")

	senderlessOldSync := []byte(`{"account":"+15559990000","envelope":{"sourceNumber":"+15559990000","timestamp":1700000009000,"syncMessage":{"sentMessage":{"timestamp":1700000009000,"destinationServiceId":"7a81fd95-20f1-4437-86e2-d5c93ba18851","message":"oldMe phone replay 2"}}}}`)
	if err := harness.sink.AppendIngress(context.Background(), mustBuildSignalRecordWithResolutions(t, senderlessOldSync, "", "+16505550100")); err != nil {
		t.Fatalf("AppendIngress(senderless collision sync): %v", err)
	}
	wantSenderlessFallback := "1700000009000:" + v2keys.SignalIncomingSourceID(remoteConversationID, "+15559990000", senderlessTS)
	waitSignalCondition(t, "Signal replay avoids senderless local alias on numeric conflict", func() bool {
		msg, err := harness.messages.GetMessageByRemote(context.Background(), signalDecoderAccountID, conversationID, wantSenderlessFallback)
		return err == nil && msg.Body == "oldMe phone replay 2"
	})
	senderlessAfter, err := harness.messages.GetMessageByRemote(context.Background(), signalDecoderAccountID, conversationID, senderlessAlias)
	if err != nil {
		t.Fatalf("GetMessageByRemote(senderless local): %v", err)
	}
	if senderlessAfter.Body != "senderless desktop local row" {
		t.Fatalf("senderless local row was overwritten: %+v", senderlessAfter)
	}

	// Active migrated incoming Signal message replayed without quote metadata
	// must preserve its existing reply_to_remote_id.
	const inReplayTS = int64(1_700_000_009_500)
	inReplayRemoteID := v2keys.SignalIncomingSourceID(remoteConversationID, "+16505550100", inReplayTS)
	inReplyParent := "1700000006000"
	if err := harness.messages.ImportMessage(context.Background(), sqlite.MessageProjection{
		Message: sqlite.Message{
			MessageID:       "migrated-incoming-with-reply",
			ConversationID:  conversationID,
			AccountID:       signalDecoderAccountID,
			RemoteMessageID: inReplayRemoteID,
			Direction:       sqlite.MessageDirectionIncoming,
			Body:            "migrated incoming reply",
			ReplyToRemoteID: &inReplyParent,
			State:           sqlite.MessageStateActive,
			OccurredAtMS:    inReplayTS,
		},
	}); err != nil {
		t.Fatalf("ImportMessage(migrated incoming reply): %v", err)
	}
	inReplayLine := []byte(`{"account":"+15551230000","envelope":{"sourceNumber":"+16505550100","sourceName":"Peer","timestamp":1700000009500,"dataMessage":{"timestamp":1700000009500,"message":"replayed incoming without quote"}}}`)
	if err := harness.sink.AppendIngress(context.Background(), mustBuildSignalRecord(t, inReplayLine)); err != nil {
		t.Fatalf("AppendIngress(incoming replay without quote): %v", err)
	}
	waitSignalCondition(t, "Signal incoming replay preserves migrated reply_to_remote_id", func() bool {
		msg, err := harness.messages.GetMessageByRemote(context.Background(), signalDecoderAccountID, conversationID, inReplayRemoteID)
		return err == nil && msg.Body == "replayed incoming without quote"
	})
	inAfter, err := harness.messages.GetMessageByRemote(context.Background(), signalDecoderAccountID, conversationID, inReplayRemoteID)
	if err != nil {
		t.Fatalf("GetMessageByRemote(incoming replay): %v", err)
	}
	if inAfter.ReplyToRemoteID == nil || *inAfter.ReplyToRemoteID != inReplyParent {
		t.Fatalf("incoming replay erased migrated reply_to_remote_id: %+v, want %q", inAfter, inReplyParent)
	}

	// Verified self ACI alias equivalence: a migrated numeric row attributed to
	// a self ACI identity with explicit verified signal_aliases metadata must
	// match a live phone replay from that E.164 in place without creating a
	// fallback.
	const selfAliasTS = int64(1_700_000_009_800)
	if err := harness.store.UpsertIdentity(sqlite.Identity{
		IdentityID:     "self-aci-identity",
		AccountID:      signalDecoderAccountID,
		Kind:           sqlite.IdentityKind("signal_aci"),
		CanonicalValue: "88888888-7777-6666-5555-444444444444",
		RawValue:       "88888888-7777-6666-5555-444444444444",
		IsSelf:         true,
		MetadataJSON:   `{"signal_aliases":["+15551230000"]}`,
		CreatedAtMS:    selfAliasTS,
		UpdatedAtMS:    selfAliasTS,
	}); err != nil {
		t.Fatalf("UpsertIdentity(self ACI): %v", err)
	}
	selfACIRec, err := harness.store.GetIdentityByCanonical(signalDecoderAccountID, sqlite.IdentityKind("signal_aci"), "88888888-7777-6666-5555-444444444444")
	if err != nil {
		t.Fatalf("GetIdentityByCanonical(self ACI): %v", err)
	}
	selfACIID := selfACIRec.IdentityID
	if err := harness.messages.ImportMessage(context.Background(), sqlite.MessageProjection{
		Message: sqlite.Message{
			MessageID:        "migrated-self-aci-numeric",
			ConversationID:   conversationID,
			AccountID:        signalDecoderAccountID,
			RemoteMessageID:  "1700000009800",
			SenderIdentityID: &selfACIID,
			Direction:        sqlite.MessageDirectionOutgoing,
			Body:             "self ACI original",
			State:            sqlite.MessageStateActive,
			OccurredAtMS:     selfAliasTS,
		},
	}); err != nil {
		t.Fatalf("ImportMessage(self ACI numeric): %v", err)
	}
	selfAliasReplay := []byte(`{"account":"+15551230000","envelope":{"sourceNumber":"+15551230000","timestamp":1700000009800,"syncMessage":{"sentMessage":{"timestamp":1700000009800,"destinationServiceId":"7a81fd95-20f1-4437-86e2-d5c93ba18851","message":"self phone replay"}}}}`)
	if err := harness.sink.AppendIngress(context.Background(), mustBuildSignalRecordWithResolutions(t, selfAliasReplay, "", "+16505550100")); err != nil {
		t.Fatalf("AppendIngress(self alias replay): %v", err)
	}
	waitSignalCondition(t, "Signal self phone replay matches self ACI numeric row in place", func() bool {
		msg, err := harness.messages.GetMessageByRemote(context.Background(), signalDecoderAccountID, conversationID, "1700000009800")
		return err == nil && msg.Body == "self phone replay"
	})
	dupSelfFallback := "1700000009800:" + v2keys.SignalIncomingSourceID(remoteConversationID, "+15551230000", selfAliasTS)
	if dup, err := harness.messages.GetMessageByRemote(context.Background(), signalDecoderAccountID, conversationID, dupSelfFallback); err == nil {
		t.Fatalf("self phone replay duplicated verified self ACI row into fallback %q: %+v", dupSelfFallback, dup)
	}

	// Freshly projected outgoing Signal sync transcripts (even when both
	// distinct E.164 phone identities were previously marked IsSelf=true) must
	// never equate two separate phone numbers; the second account's transcript
	// at the same (conversation, timestamp) lands under its composite fallback
	// rather than overwriting the first account's numeric row.
	const freshTS = int64(1_700_000_012_000)
	for _, selfPhone := range []struct {
		id  string
		num string
	}{
		{"prior-self-phone-a", "+15551110000"},
		{"prior-self-phone-b", "+15552220000"},
	} {
		if err := harness.store.UpsertIdentity(sqlite.Identity{
			IdentityID:     selfPhone.id,
			AccountID:      signalDecoderAccountID,
			Kind:           sqlite.IdentityKind("e164"),
			CanonicalValue: selfPhone.num,
			RawValue:       selfPhone.num,
			IsSelf:         true,
			MetadataJSON:   "{}",
			CreatedAtMS:    freshTS,
			UpdatedAtMS:    freshTS,
		}); err != nil {
			t.Fatalf("UpsertIdentity(%s): %v", selfPhone.num, err)
		}
	}
	firstFresh := []byte(`{"account":"+15551110000","envelope":{"sourceNumber":"+15551110000","timestamp":1700000012000,"syncMessage":{"sentMessage":{"timestamp":1700000012000,"destinationServiceId":"7a81fd95-20f1-4437-86e2-d5c93ba18851","message":"first account fresh sync"}}}}`)
	if err := harness.sink.AppendIngress(context.Background(), mustBuildSignalRecordWithResolutions(t, firstFresh, "", "+16505550100")); err != nil {
		t.Fatalf("AppendIngress(first fresh sync): %v", err)
	}
	waitSignalCondition(t, "first fresh Signal sync persists sender ownership", func() bool {
		msg, err := harness.messages.GetMessageByRemote(context.Background(), signalDecoderAccountID, conversationID, "1700000012000")
		return err == nil && msg.Body == "first account fresh sync" && msg.SenderIdentityID != nil
	})
	secondFresh := []byte(`{"account":"+15552220000","envelope":{"sourceNumber":"+15552220000","timestamp":1700000012000,"syncMessage":{"sentMessage":{"timestamp":1700000012000,"destinationServiceId":"7a81fd95-20f1-4437-86e2-d5c93ba18851","message":"second account fresh sync"}}}}`)
	if err := harness.sink.AppendIngress(context.Background(), mustBuildSignalRecordWithResolutions(t, secondFresh, "", "+16505550100")); err != nil {
		t.Fatalf("AppendIngress(second fresh sync): %v", err)
	}
	wantSecondFallback := "1700000012000:" + v2keys.SignalIncomingSourceID(remoteConversationID, "+15552220000", freshTS)
	waitSignalCondition(t, "second fresh Signal sync uses composite fallback", func() bool {
		msg, err := harness.messages.GetMessageByRemote(context.Background(), signalDecoderAccountID, conversationID, wantSecondFallback)
		return err == nil && msg.Body == "second account fresh sync" && msg.SenderIdentityID != nil
	})
	firstAfter, err := harness.messages.GetMessageByRemote(context.Background(), signalDecoderAccountID, conversationID, "1700000012000")
	if err != nil || firstAfter.Body != "first account fresh sync" {
		t.Fatalf("first fresh Signal sync row was overwritten: %+v, %v", firstAfter, err)
	}
	// Switching from +15551230000 (with verified ACI alias 88888888-...) to
	// +15552220000 must have demoted BOTH +15551230000 and its ACI alias.
	if demotedPhone, gErr := harness.store.GetIdentity(resolvedSelfIdentityID); gErr != nil || demotedPhone.IsSelf {
		t.Fatalf("+15551230000 remained IsSelf=true after switching to +15552220000: %+v, %v", demotedPhone, gErr)
	}
	if demotedACI, gErr := harness.store.GetIdentity(selfACIID); gErr != nil || demotedACI.IsSelf {
		t.Fatalf("verified ACI alias remained IsSelf=true after switching to +15552220000: %+v, %v", demotedACI, gErr)
	}

	// Mismatched-author composite fallback (hashed under +15551230000 but owned
	// by oldMe +15559990000) must NOT be selected ahead of +15551230000's
	// legitimate numeric row for either sync replay or inbound reactions.
	const mmIngestTS = int64(1_700_000_015_000)
	mmFallbackID := "1700000015000:" + v2keys.SignalIncomingSourceID(remoteConversationID, "+15551230000", mmIngestTS)
	if err := harness.messages.ImportMessage(context.Background(), sqlite.MessageProjection{
		Message: sqlite.Message{
			MessageID:        "migrated-legit-me-numeric",
			ConversationID:   conversationID,
			AccountID:        signalDecoderAccountID,
			RemoteMessageID:  "1700000015000",
			SenderIdentityID: &currentSelfSender,
			Direction:        sqlite.MessageDirectionOutgoing,
			Body:             "legit me numeric",
			State:            sqlite.MessageStateActive,
			OccurredAtMS:     mmIngestTS,
		},
	}); err != nil {
		t.Fatalf("ImportMessage(legit me numeric): %v", err)
	}
	if err := harness.messages.ImportMessage(context.Background(), sqlite.MessageProjection{
		Message: sqlite.Message{
			MessageID:        "migrated-mismatched-oldme-fb",
			ConversationID:   conversationID,
			AccountID:        signalDecoderAccountID,
			RemoteMessageID:  mmFallbackID,
			SenderIdentityID: &displacedSender,
			Direction:        sqlite.MessageDirectionOutgoing,
			Body:             "mismatched oldMe fallback",
			State:            sqlite.MessageStateActive,
			OccurredAtMS:     mmIngestTS,
		},
	}); err != nil {
		t.Fatalf("ImportMessage(mismatched oldMe fallback): %v", err)
	}
	mmSync := []byte(`{"account":"+15551230000","envelope":{"sourceNumber":"+15551230000","timestamp":1700000015000,"syncMessage":{"sentMessage":{"timestamp":1700000015000,"destinationServiceId":"7a81fd95-20f1-4437-86e2-d5c93ba18851","message":"legit me replay"}}}}`)
	if err := harness.sink.AppendIngress(context.Background(), mustBuildSignalRecordWithResolutions(t, mmSync, "", "+16505550100")); err != nil {
		t.Fatalf("AppendIngress(mmSync): %v", err)
	}
	waitSignalCondition(t, "Signal replay updates legit numeric row instead of mismatched composite", func() bool {
		msg, err := harness.messages.GetMessageByRemote(context.Background(), signalDecoderAccountID, conversationID, "1700000015000")
		return err == nil && msg.Body == "legit me replay"
	})
	// Reconnecting back to +15551230000 (phone -> +15552220000 -> phone) must
	// restore IsSelf=true on BOTH +15551230000 AND its verified ACI alias
	// (88888888-...) so historical ACI-owned messages remain editable.
	if restoredPhone, gErr := harness.store.GetIdentity(resolvedSelfIdentityID); gErr != nil || !restoredPhone.IsSelf {
		t.Fatalf("reconnecting to +15551230000 did not restore phone IsSelf=true: %+v, %v", restoredPhone, gErr)
	}
	if restoredACI, gErr := harness.store.GetIdentity(selfACIID); gErr != nil || !restoredACI.IsSelf {
		t.Fatalf("reconnecting to +15551230000 did not restore verified ACI alias IsSelf=true: %+v, %v", restoredACI, gErr)
	}

	// Pinning connected account +15551230000 via SetActiveSignalAccount must
	// prevent a stale replay from old account +15552220000 from demoting
	// +15551230000 or promoting +15552220000.
	harness.worker.SetActiveSignalAccount(signalDecoderAccountID, "+15551230000")
	staleReplay := []byte(`{"account":"+15552220000","envelope":{"sourceNumber":"+16505550100","sourceName":"Peer","timestamp":1700000015100,"dataMessage":{"timestamp":1700000015100,"message":"stale frame from old account"}}}`)
	if err := harness.sink.AppendIngress(context.Background(), mustBuildSignalRecord(t, staleReplay)); err != nil {
		t.Fatalf("AppendIngress(staleReplay): %v", err)
	}
	staleRemoteID := v2keys.SignalIncomingSourceID(remoteConversationID, "+16505550100", 1_700_000_015_100)
	waitSignalCondition(t, "stale replay frame processed", func() bool {
		_, err := harness.messages.GetMessageByRemote(context.Background(), signalDecoderAccountID, conversationID, staleRemoteID)
		return err == nil
	})
	if stillSelf, gErr := harness.store.GetIdentity(resolvedSelfIdentityID); gErr != nil || !stillSelf.IsSelf {
		t.Fatalf("stale replay demoted pinned connected account +15551230000: %+v, %v", stillSelf, gErr)
	}
	if oldBIdent, gErr := harness.store.GetIdentityByCanonical(signalDecoderAccountID, sqlite.IdentityKind("e164"), "+15552220000"); gErr != nil || oldBIdent.IsSelf {
		t.Fatalf("stale replay promoted old account +15552220000: %+v, %v", oldBIdent, gErr)
	}
	// Replaying an unseen stale outgoing transcript AND a stale sent-reaction
	// removal from another account (+15554440000) while +15551230000 is pinned
	// must NOT promote +15554440000 to IsSelf=true and must NOT remove
	// +15551230000's active self reaction.
	staleOut := []byte(`{"account":"+15554440000","envelope":{"sourceNumber":"+15554440000","timestamp":1700000015200,"syncMessage":{"sentMessage":{"timestamp":1700000015200,"destinationServiceId":"7a81fd95-20f1-4437-86e2-d5c93ba18851","message":"stale unseen outgoing"}}}}`)
	if err := harness.sink.AppendIngress(context.Background(), mustBuildSignalRecordWithResolutions(t, staleOut, "", "+16505550100")); err != nil {
		t.Fatalf("AppendIngress(staleOut): %v", err)
	}
	waitSignalCondition(t, "stale unseen outgoing transcript projected", func() bool {
		_, err := harness.messages.GetMessageByRemote(context.Background(), signalDecoderAccountID, conversationID, "1700000015200")
		return err == nil
	})
	if staleIdent, gErr := harness.store.GetIdentityByCanonical(signalDecoderAccountID, sqlite.IdentityKind("e164"), "+15554440000"); gErr != nil || staleIdent.IsSelf {
		t.Fatalf("stale outgoing replay promoted unseen previous account +15554440000: %+v, %v", staleIdent, gErr)
	}
	beforePinnedRx := harness.counters.Snapshot(signalDecoderAccountID).ReactionsApplied
	activeSelfRx := []byte(`{"account":"+15551230000","envelope":{"sourceNumber":"+15551230000","timestamp":1700000015300,"syncMessage":{"sentMessage":{"timestamp":1700000015300,"destinationServiceId":"7a81fd95-20f1-4437-86e2-d5c93ba18851","reaction":{"emoji":"🔥","target":{"timestamp":1700000015100,"authorNumber":"+16505550100"}}}}}}`)
	if err := harness.sink.AppendIngress(context.Background(), mustBuildSignalRecordWithResolutions(t, activeSelfRx, "", "+16505550100")); err != nil {
		t.Fatalf("AppendIngress(activeSelfRx): %v", err)
	}
	waitSignalCondition(t, "connected self reaction applied", func() bool {
		return harness.counters.Snapshot(signalDecoderAccountID).ReactionsApplied == beforePinnedRx+1
	})
	beforePinnedRemoved := harness.counters.Snapshot(signalDecoderAccountID).ReactionsRemoved
	staleSelfRemove := []byte(`{"account":"+15554440000","envelope":{"sourceNumber":"+15554440000","timestamp":1700000015400,"syncMessage":{"sentMessage":{"timestamp":1700000015400,"destinationServiceId":"7a81fd95-20f1-4437-86e2-d5c93ba18851","reaction":{"emoji":"🔥","isRemove":true,"target":{"timestamp":1700000015100,"authorNumber":"+16505550100"}}}}}}`)
	if err := harness.sink.AppendIngress(context.Background(), mustBuildSignalRecordWithResolutions(t, staleSelfRemove, "", "+16505550100")); err != nil {
		t.Fatalf("AppendIngress(staleSelfRemove): %v", err)
	}
	waitSignalCondition(t, "stale sent reaction remove processed", func() bool {
		return harness.counters.Snapshot(signalDecoderAccountID).ReactionsRemoved == beforePinnedRemoved+1
	})
	staleMsg, err := harness.messages.GetMessageByRemote(context.Background(), signalDecoderAccountID, conversationID, staleRemoteID)
	if err != nil {
		t.Fatalf("GetMessageByRemote(staleRemoteID): %v", err)
	}
	assertSingleActiveReaction(t, harness.reactions, staleMsg.MessageID, "🔥", "+15551230000", true)
	// Upgrade WAL dedupe compatibility: a pre-upgrade inbox row keyed by
	// legacy "env:<phone>:<ts>" must deduplicate a replayed combined-field
	// envelope ("env:<phone>:<aci>:<ts>") for the SAME ACI, while allowing a
	// distinct ACI sharing that phone at the same timestamp.
	const upgPhone = "+15559997777"
	const upgACIA = "cccccccc-1111-2222-3333-444444444444"
	const upgACIB = "dddddddd-1111-2222-3333-444444444444"
	const upgTS = int64(1_700_000_015_450)
	upgLineA := []byte(`{"account":"+15551230000","envelope":{"sourceNumber":"+15559997777","sourceUuid":"cccccccc-1111-2222-3333-444444444444","timestamp":1700000015450,"dataMessage":{"timestamp":1700000015450,"message":"upgrade same ACI"}}}`)
	upgLineB := []byte(`{"account":"+15551230000","envelope":{"sourceNumber":"+15559997777","sourceUuid":"dddddddd-1111-2222-3333-444444444444","timestamp":1700000015450,"dataMessage":{"timestamp":1700000015450,"message":"upgrade other ACI"}}}`)
	recUpgA, _, err := BuildSignalIngress(signalDecoderAccountID, 1, signalSelf, upgLineA, upgACIA, "", signalDecoderReceivedAt)
	if err != nil {
		t.Fatalf("BuildSignalIngress(upgLineA): %v", err)
	}
	legacyInboxID, err := harness.messages.AppendInbox(context.Background(), sqlite.InboxRecord{
		InboxID:      "legacy-upg-a",
		AccountID:    signalDecoderAccountID,
		Generation:   1,
		DedupeKey:    fmt.Sprintf("env:%s:%d", upgPhone, upgTS),
		Codec:        SignalJSONRPCCodec,
		CodecVersion: int64(SignalJSONRPCCodecVersion),
		Payload:      recUpgA.Payload,
	})
	if err != nil || legacyInboxID != "legacy-upg-a" {
		t.Fatalf("AppendInbox(legacy A) = (%q, %v), want legacy-upg-a", legacyInboxID, err)
	}
	replayedID, err := harness.messages.AppendInbox(context.Background(), sqlite.InboxRecord{
		InboxID:      "upgraded-replay-a",
		AccountID:    signalDecoderAccountID,
		Generation:   1,
		DedupeKey:    recUpgA.DedupeKey,
		Codec:        SignalJSONRPCCodec,
		CodecVersion: int64(SignalJSONRPCCodecVersion),
		Payload:      recUpgA.Payload,
	})
	if err != nil || replayedID != "legacy-upg-a" {
		t.Fatalf("AppendInbox(upgraded replay A) = (%q, %v), want dedupe to legacy-upg-a", replayedID, err)
	}
	recUpgB, _, err := BuildSignalIngress(signalDecoderAccountID, 1, signalSelf, upgLineB, upgACIB, "", signalDecoderReceivedAt)
	if err != nil {
		t.Fatalf("BuildSignalIngress(upgLineB): %v", err)
	}
	distinctID, err := harness.messages.AppendInbox(context.Background(), sqlite.InboxRecord{
		InboxID:      "upgraded-distinct-b",
		AccountID:    signalDecoderAccountID,
		Generation:   1,
		DedupeKey:    recUpgB.DedupeKey,
		Codec:        SignalJSONRPCCodec,
		CodecVersion: int64(SignalJSONRPCCodecVersion),
		Payload:      recUpgB.Payload,
	})
	if err != nil || distinctID != "upgraded-distinct-b" {
		t.Fatalf("AppendInbox(distinct ACI B) = (%q, %v), want new inbox row upgraded-distinct-b", distinctID, err)
	}

	// End-to-end sink-to-worker WAL compatibility replay: a previously processed
	// reaction stored under legacy env:<phone>:<ts> with ResolvedSource=P must
	// replay the durable stored capture (not drifted ResolvedSource=A) so it
	// cannot create a second reaction row under A.
	const walGroupID = "d2FsLXJlcGxheS1ncm91cA=="
	const walGroupRemote = "signal-group:" + walGroupID
	const walGroupConvID = "signal-wal-group-conv"
	const walMsgTS = int64(1_700_000_015_460)
	const walReactTS = int64(1_700_000_015_470)
	seedSignalConversation(t, harness.store, walGroupConvID, walGroupRemote)
	walTargetRemoteID := v2keys.SignalIncomingSourceID(walGroupRemote, "+16505550100", walMsgTS)
	if err := harness.messages.ImportMessage(context.Background(), sqlite.MessageProjection{
		Message: sqlite.Message{
			MessageID:       "wal-group-target",
			ConversationID:  walGroupConvID,
			AccountID:       signalDecoderAccountID,
			RemoteMessageID: walTargetRemoteID,
			Direction:       sqlite.MessageDirectionIncoming,
			Body:            "wal group target",
			State:           sqlite.MessageStateActive,
			OccurredAtMS:    walMsgTS,
		},
	}); err != nil {
		t.Fatalf("ImportMessage(wal-group-target): %v", err)
	}
	walReactLine := []byte(`{"account":"+15551230000","envelope":{"sourceNumber":"+15559997777","sourceUuid":"cccccccc-1111-2222-3333-444444444444","timestamp":1700000015470,"dataMessage":{"timestamp":1700000015470,"groupInfo":{"groupId":"d2FsLXJlcGxheS1ncm91cA=="},"reaction":{"emoji":"❤️","target":{"timestamp":1700000015460,"authorNumber":"+16505550100"}}}}}`)
	recWalOrig, _, err := BuildSignalIngress(signalDecoderAccountID, 1, signalSelf, walReactLine, upgPhone, "", signalDecoderReceivedAt)
	if err != nil {
		t.Fatalf("BuildSignalIngress(walReact orig): %v", err)
	}
	if _, err := harness.messages.AppendInbox(context.Background(), sqlite.InboxRecord{
		InboxID:      "legacy-wal-react-a",
		AccountID:    signalDecoderAccountID,
		Generation:   1,
		DedupeKey:    fmt.Sprintf("env:%s:%d", upgPhone, walReactTS),
		Codec:        SignalJSONRPCCodec,
		CodecVersion: int64(SignalJSONRPCCodecVersion),
		Payload:      recWalOrig.Payload,
	}); err != nil {
		t.Fatalf("AppendInbox(legacy-wal-react-a): %v", err)
	}
	if err := harness.worker.Sync(context.Background()); err != nil {
		t.Fatalf("Sync(after legacy wal react): %v", err)
	}
	assertSingleActiveReaction(t, harness.reactions, "wal-group-target", "❤️", upgPhone, false)
	recWalReplay, _, err := BuildSignalIngress(signalDecoderAccountID, 1, signalSelf, walReactLine, upgACIA, "", signalDecoderReceivedAt)
	if err != nil {
		t.Fatalf("BuildSignalIngress(walReact replay): %v", err)
	}
	if err := harness.sink.AppendIngress(context.Background(), *recWalReplay); err != nil {
		t.Fatalf("AppendIngress(walReact replay): %v", err)
	}
	if err := harness.worker.Sync(context.Background()); err != nil {
		t.Fatalf("Sync(after walReact replay): %v", err)
	}
	if gotCount := countSignalReactionRows(t, harness.path, "wal-group-target"); gotCount != 1 {
		t.Fatalf("reaction rows on wal-group-target after WAL replay = %d, want 1 (no duplicate under ACI)", gotCount)
	}
	assertSingleActiveReaction(t, harness.reactions, "wal-group-target", "❤️", upgPhone, false)

	// ACI-only reaction target resolved to phone at capture must hit the
	// incoming group message stored under that phone (not orphan).
	const aciOnlyTargetTS = int64(1_700_000_015_480)
	aciOnlyTargetRemote := v2keys.SignalIncomingSourceID(walGroupRemote, "+16505550100", aciOnlyTargetTS)
	if err := harness.messages.ImportMessage(context.Background(), sqlite.MessageProjection{
		Message: sqlite.Message{
			MessageID:       "wal-aci-target-msg",
			ConversationID:  walGroupConvID,
			AccountID:       signalDecoderAccountID,
			RemoteMessageID: aciOnlyTargetRemote,
			Direction:       sqlite.MessageDirectionIncoming,
			Body:            "incoming stored under phone",
			State:           sqlite.MessageStateActive,
			OccurredAtMS:    aciOnlyTargetTS,
		},
	}); err != nil {
		t.Fatalf("ImportMessage(wal-aci-target-msg): %v", err)
	}
	aciOnlyReactLine := []byte(`{"account":"+15551230000","envelope":{"sourceNumber":"+15559997777","timestamp":1700000015485,"dataMessage":{"timestamp":1700000015485,"groupInfo":{"groupId":"d2FsLXJlcGxheS1ncm91cA=="},"reaction":{"emoji":"🎯","target":{"timestamp":1700000015480,"authorUuid":"7a81fd95-20f1-4437-86e2-d5c93ba18851"}}}}}`)
	recACIOnlyReact, _, err := BuildSignalIngressWithMetadata(signalDecoderAccountID, 1, signalSelf, aciOnlyReactLine, "", "", "+16505550100", nil, signalDecoderReceivedAt)
	if err != nil {
		t.Fatalf("BuildSignalIngressWithMetadata(aci-only): %v", err)
	}
	if err := harness.sink.AppendIngress(context.Background(), *recACIOnlyReact); err != nil {
		t.Fatalf("AppendIngress(aci-only react): %v", err)
	}
	if err := harness.worker.Sync(context.Background()); err != nil {
		t.Fatalf("Sync(aci-only react): %v", err)
	}
	assertSingleActiveReaction(t, harness.reactions, "wal-aci-target-msg", "🎯", upgPhone, false)

	// Incremental ambiguity v2 reaction targeting: incoming group message
	// originally ingested from (P, A) with ResolvedSource=P (stored under phone
	// hash) must still be reachable by an ACI-specific reaction targeting A
	// after ambiguity develops, while a reaction targeting B must orphan.
	const incV2MsgTS = int64(1_700_000_015_486)
	incV2MsgLine := []byte(`{"account":"+15551230000","envelope":{"sourceNumber":"+15559997777","sourceUuid":"cccccccc-1111-2222-3333-444444444444","timestamp":1700000015486,"dataMessage":{"timestamp":1700000015486,"groupInfo":{"groupId":"d2FsLXJlcGxheS1ncm91cA=="},"message":"from A before ambiguity"}}}`)
	recIncV2Msg, _, err := BuildSignalIngress(signalDecoderAccountID, 1, signalSelf, incV2MsgLine, upgPhone, "", signalDecoderReceivedAt)
	if err != nil {
		t.Fatalf("BuildSignalIngress(incV2Msg): %v", err)
	}
	if err := harness.sink.AppendIngress(context.Background(), *recIncV2Msg); err != nil {
		t.Fatalf("AppendIngress(incV2Msg): %v", err)
	}
	if err := harness.worker.Sync(context.Background()); err != nil {
		t.Fatalf("Sync(incV2Msg): %v", err)
	}
	incV2Msg, err := harness.messages.GetMessageByRemote(
		context.Background(),
		signalDecoderAccountID,
		walGroupConvID,
		v2keys.SignalIncomingSourceID(walGroupRemote, upgPhone, incV2MsgTS),
	)
	if err != nil {
		t.Fatalf("GetMessageByRemote(incV2Msg): %v", err)
	}
	incV2ReactALine := []byte(`{"account":"+15551230000","envelope":{"sourceNumber":"+16505550100","timestamp":1700000015487,"dataMessage":{"timestamp":1700000015487,"groupInfo":{"groupId":"d2FsLXJlcGxheS1ncm91cA=="},"reaction":{"emoji":"👏","target":{"timestamp":1700000015486,"authorNumber":"+15559997777","authorUuid":"cccccccc-1111-2222-3333-444444444444"}}}}}`)
	recIncV2ReactA, _, err := BuildSignalIngressWithMetadata(signalDecoderAccountID, 1, signalSelf, incV2ReactALine, "", "", upgACIA, nil, signalDecoderReceivedAt)
	if err != nil {
		t.Fatalf("BuildSignalIngressWithMetadata(incV2ReactA): %v", err)
	}
	if err := harness.sink.AppendIngress(context.Background(), *recIncV2ReactA); err != nil {
		t.Fatalf("AppendIngress(incV2ReactA): %v", err)
	}
	if err := harness.worker.Sync(context.Background()); err != nil {
		t.Fatalf("Sync(incV2ReactA): %v", err)
	}
	assertSingleActiveReaction(t, harness.reactions, incV2Msg.MessageID, "👏", "+16505550100", false)
	beforeIncBOrphans := harness.counters.Snapshot(signalDecoderAccountID).ReactionsOrphaned
	incV2ReactBLine := []byte(`{"account":"+15551230000","envelope":{"sourceNumber":"+16505550100","timestamp":1700000015488,"dataMessage":{"timestamp":1700000015488,"groupInfo":{"groupId":"d2FsLXJlcGxheS1ncm91cA=="},"reaction":{"emoji":"🚫","target":{"timestamp":1700000015486,"authorNumber":"+15559997777","authorUuid":"dddddddd-1111-2222-3333-444444444444"}}}}}`)
	recIncV2ReactB, _, err := BuildSignalIngressWithMetadata(signalDecoderAccountID, 1, signalSelf, incV2ReactBLine, "", "", upgACIB, nil, signalDecoderReceivedAt)
	if err != nil {
		t.Fatalf("BuildSignalIngressWithMetadata(incV2ReactB): %v", err)
	}
	if err := harness.sink.AppendIngress(context.Background(), *recIncV2ReactB); err != nil {
		t.Fatalf("AppendIngress(incV2ReactB): %v", err)
	}
	if err := harness.worker.Sync(context.Background()); err != nil {
		t.Fatalf("Sync(incV2ReactB): %v", err)
	}
	if got := harness.counters.Snapshot(signalDecoderAccountID).ReactionsOrphaned; got != beforeIncBOrphans+1 {
		t.Fatalf("B-specific reaction on A's phone-keyed message did not orphan: got %d, want %d", got, beforeIncBOrphans+1)
	}
	assertSingleActiveReaction(t, harness.reactions, incV2Msg.MessageID, "👏", "+16505550100", false)

	// Cross-conversation provenance guard: a same-phone, same-timestamp
	// incoming message from B in a DIFFERENT group (walGroup2) must NOT let a
	// B-targeted reaction in walGroup1 match A's phone-keyed message in walGroup1.
	const walGroup2ID = "d2FsLXJlcGxheS1ncm91cC0y"
	const walGroup2Remote = "signal-group:" + walGroup2ID
	const walGroup2ConvID = "signal-wal-group-conv-2"
	seedSignalConversation(t, harness.store, walGroup2ConvID, walGroup2Remote)
	crossGroupBMsgLine := []byte(`{"account":"+15551230000","envelope":{"sourceNumber":"+15559997777","sourceUuid":"dddddddd-1111-2222-3333-444444444444","timestamp":1700000015486,"dataMessage":{"timestamp":1700000015486,"groupInfo":{"groupId":"d2FsLXJlcGxheS1ncm91cC0y"},"message":"from B in group 2"}}}`)
	recCrossGroupB, _, err := BuildSignalIngress(signalDecoderAccountID, 1, signalSelf, crossGroupBMsgLine, upgACIB, "", signalDecoderReceivedAt)
	if err != nil {
		t.Fatalf("BuildSignalIngress(crossGroupBMsg): %v", err)
	}
	if err := harness.sink.AppendIngress(context.Background(), *recCrossGroupB); err != nil {
		t.Fatalf("AppendIngress(crossGroupBMsg): %v", err)
	}
	if err := harness.worker.Sync(context.Background()); err != nil {
		t.Fatalf("Sync(crossGroupBMsg): %v", err)
	}
	beforeCrossOrphans := harness.counters.Snapshot(signalDecoderAccountID).ReactionsOrphaned
	crossGroupReactBInG1 := []byte(`{"account":"+15551230000","envelope":{"sourceNumber":"+16505550100","timestamp":1700000015489,"dataMessage":{"timestamp":1700000015489,"groupInfo":{"groupId":"d2FsLXJlcGxheS1ncm91cA=="},"reaction":{"emoji":"❌","target":{"timestamp":1700000015486,"authorNumber":"+15559997777","authorUuid":"dddddddd-1111-2222-3333-444444444444"}}}}}`)
	recCrossReactB, _, err := BuildSignalIngressWithMetadata(signalDecoderAccountID, 1, signalSelf, crossGroupReactBInG1, "", "", upgACIB, nil, signalDecoderReceivedAt)
	if err != nil {
		t.Fatalf("BuildSignalIngressWithMetadata(crossGroupReactBInG1): %v", err)
	}
	if err := harness.sink.AppendIngress(context.Background(), *recCrossReactB); err != nil {
		t.Fatalf("AppendIngress(crossGroupReactBInG1): %v", err)
	}
	if err := harness.worker.Sync(context.Background()); err != nil {
		t.Fatalf("Sync(crossGroupReactBInG1): %v", err)
	}
	if got := harness.counters.Snapshot(signalDecoderAccountID).ReactionsOrphaned; got != beforeCrossOrphans+1 {
		t.Fatalf("cross-group B reaction in group 1 did not orphan: got %d, want %d", got, beforeCrossOrphans+1)
	}
	assertSingleActiveReaction(t, harness.reactions, incV2Msg.MessageID, "👏", "+16505550100", false)

	// Direct-message provenance guard: when (P, A) was projected into signal:P
	// (ResolvedSource=P) and (P, B) at the same timestamp was projected into
	// signal:B (ResolvedSource=B), a B-targeted reaction in signal:P must NOT
	// use B's ACI-resolved inbox envelope to match A's message in signal:P.
	const dmProvTS = int64(1_700_000_015_495)
	const dmProvConvP = "signal-dm-prov-p"
	const dmProvRemoteP = "signal:" + upgPhone
	const dmProvConvB = "signal-dm-prov-b"
	const dmProvRemoteB = "signal:" + upgACIB
	seedSignalConversation(t, harness.store, dmProvConvP, dmProvRemoteP)
	seedSignalConversation(t, harness.store, dmProvConvB, dmProvRemoteB)
	dmProvLineA := []byte(`{"account":"+15551230000","envelope":{"sourceNumber":"+15559997777","sourceUuid":"cccccccc-1111-2222-3333-444444444444","timestamp":1700000015495,"dataMessage":{"timestamp":1700000015495,"message":"dm from A under phone"}}}`)
	recDMProvA, _, err := BuildSignalIngress(signalDecoderAccountID, 1, signalSelf, dmProvLineA, upgPhone, "", signalDecoderReceivedAt)
	if err != nil {
		t.Fatalf("BuildSignalIngress(dmProvLineA): %v", err)
	}
	if err := harness.sink.AppendIngress(context.Background(), *recDMProvA); err != nil {
		t.Fatalf("AppendIngress(dmProvLineA): %v", err)
	}
	dmProvLineB := []byte(`{"account":"+15551230000","envelope":{"sourceNumber":"+15559997777","sourceUuid":"dddddddd-1111-2222-3333-444444444444","timestamp":1700000015495,"dataMessage":{"timestamp":1700000015495,"message":"dm from B under ACI"}}}`)
	recDMProvB, _, err := BuildSignalIngress(signalDecoderAccountID, 1, signalSelf, dmProvLineB, upgACIB, "", signalDecoderReceivedAt)
	if err != nil {
		t.Fatalf("BuildSignalIngress(dmProvLineB): %v", err)
	}
	if err := harness.sink.AppendIngress(context.Background(), *recDMProvB); err != nil {
		t.Fatalf("AppendIngress(dmProvLineB): %v", err)
	}
	if err := harness.worker.Sync(context.Background()); err != nil {
		t.Fatalf("Sync(dmProv A & B): %v", err)
	}
	dmProvMsgA, err := harness.messages.GetMessageByRemote(
		context.Background(),
		signalDecoderAccountID,
		dmProvConvP,
		v2keys.SignalIncomingSourceID(dmProvRemoteP, upgPhone, dmProvTS),
	)
	if err != nil {
		t.Fatalf("GetMessageByRemote(dmProvMsgA): %v", err)
	}
	beforeDMProvOrphans := harness.counters.Snapshot(signalDecoderAccountID).ReactionsOrphaned
	dmProvReactBInP := []byte(`{"account":"+15551230000","envelope":{"sourceNumber":"+15559997777","timestamp":1700000015496,"dataMessage":{"timestamp":1700000015496,"reaction":{"emoji":"🚫","target":{"timestamp":1700000015495,"authorNumber":"+15559997777","authorUuid":"dddddddd-1111-2222-3333-444444444444"}}}}}`)
	recDMProvReactB, _, err := BuildSignalIngressWithMetadata(signalDecoderAccountID, 1, signalSelf, dmProvReactBInP, upgPhone, "", upgACIB, nil, signalDecoderReceivedAt)
	if err != nil {
		t.Fatalf("BuildSignalIngressWithMetadata(dmProvReactBInP): %v", err)
	}
	if err := harness.sink.AppendIngress(context.Background(), *recDMProvReactB); err != nil {
		t.Fatalf("AppendIngress(dmProvReactBInP): %v", err)
	}
	if err := harness.worker.Sync(context.Background()); err != nil {
		t.Fatalf("Sync(dmProvReactBInP): %v", err)
	}
	if got := harness.counters.Snapshot(signalDecoderAccountID).ReactionsOrphaned; got != beforeDMProvOrphans+1 {
		t.Fatalf("direct-message B-targeted reaction in signal:P did not orphan: got %d, want %d", got, beforeDMProvOrphans+1)
	}
	assertNoActiveReactions(t, harness.reactions, dmProvMsgA.MessageID)

	// Durable v2 ingress carrying ResolvedConversationID="signal:<phone>" with
	// ResolvedSource=A and ResolvedQuoteAuthor=A must project A's post-reuse DM
	// reply into signal:<phone> AND resolve ReplyToRemoteID to A's original
	// phone-keyed DM row (not split into signal:<aciA> and not lose the quote
	// link). Likewise, a v2 edit targeting A's original phone-keyed DM must
	// resolve via FindSignalIncomingTargetByAuthorACI and update the row in place.
	const dmUnifiedTS = int64(1_700_000_015_501)
	dmUnifiedLine := []byte(`{"account":"+15551230000","envelope":{"sourceNumber":"+15559997777","sourceUuid":"cccccccc-1111-2222-3333-444444444444","timestamp":1700000015501,"dataMessage":{"timestamp":1700000015501,"message":"v2 unified DM reply from A","quote":{"id":1700000015495,"author":"+15559997777","authorNumber":"+15559997777","authorUuid":"cccccccc-1111-2222-3333-444444444444"}}}}`)
	recDMUnified, _, err := BuildSignalIngressWithQuoteAndConversation(signalDecoderAccountID, 1, signalSelf, dmUnifiedLine, upgACIA, "", "", upgACIA, dmProvRemoteP, nil, signalDecoderReceivedAt)
	if err != nil {
		t.Fatalf("BuildSignalIngressWithQuoteAndConversation(dmUnifiedLine): %v", err)
	}
	if err := harness.sink.AppendIngress(context.Background(), *recDMUnified); err != nil {
		t.Fatalf("AppendIngress(dmUnifiedLine): %v", err)
	}
	if err := harness.worker.Sync(context.Background()); err != nil {
		t.Fatalf("Sync(dmUnifiedLine): %v", err)
	}
	wantDMUnifiedRemote := v2keys.SignalIncomingSourceID(dmProvRemoteP, upgACIA, dmUnifiedTS)
	if gotUnified, err := harness.messages.GetMessageByRemote(context.Background(), signalDecoderAccountID, dmProvConvP, wantDMUnifiedRemote); err != nil || gotUnified.Body != "v2 unified DM reply from A" || gotUnified.ReplyToRemoteID == nil || *gotUnified.ReplyToRemoteID != dmProvMsgA.RemoteMessageID {
		t.Fatalf("v2 unified DM reply = (%+v, %v), want Body=%q ReplyToRemoteID=%q", gotUnified, err, "v2 unified DM reply from A", dmProvMsgA.RemoteMessageID)
	}
	dmEditLine := []byte(`{"account":"+15551230000","envelope":{"sourceNumber":"+15559997777","sourceUuid":"cccccccc-1111-2222-3333-444444444444","timestamp":1700000015502,"editMessage":{"targetSentTimestamp":1700000015495,"dataMessage":{"timestamp":1700000015502,"message":"v2 edited phone-keyed DM"}}}}`)
	recDMEdit, _, err := BuildSignalIngressWithQuoteAndConversation(signalDecoderAccountID, 1, signalSelf, dmEditLine, upgACIA, "", "", "", dmProvRemoteP, nil, signalDecoderReceivedAt)
	if err != nil {
		t.Fatalf("BuildSignalIngressWithQuoteAndConversation(dmEditLine): %v", err)
	}
	if err := harness.sink.AppendIngress(context.Background(), *recDMEdit); err != nil {
		t.Fatalf("AppendIngress(dmEditLine): %v", err)
	}
	if err := harness.worker.Sync(context.Background()); err != nil {
		t.Fatalf("Sync(dmEditLine): %v", err)
	}
	if gotEditedDM, err := harness.messages.GetMessageByRemote(context.Background(), signalDecoderAccountID, dmProvConvP, dmProvMsgA.RemoteMessageID); err != nil || gotEditedDM.Body != "v2 edited phone-keyed DM" {
		t.Fatalf("v2 edit on phone-keyed DM after reuse = (%+v, %v), want Body=%q", gotEditedDM, err, "v2 edited phone-keyed DM")
	}

	// Chained v2 edit targeting Edit #1's timestamp (1700000015502) must update
	// the original phone-keyed row; replaying older Edit #1 afterwards must NOT
	// revert the newer body; and a v2 reply quoting Edit #2's timestamp
	// (1700000015503) must link back to the original phone-keyed row.
	dmEdit2Line := []byte(`{"account":"+15551230000","envelope":{"sourceNumber":"+15559997777","sourceUuid":"cccccccc-1111-2222-3333-444444444444","timestamp":1700000015503,"editMessage":{"targetSentTimestamp":1700000015502,"dataMessage":{"timestamp":1700000015503,"message":"v2 chained edit 2 on phone-keyed DM"}}}}`)
	recDMEdit2, _, err := BuildSignalIngressWithQuoteAndConversation(signalDecoderAccountID, 1, signalSelf, dmEdit2Line, upgACIA, "", "", "", dmProvRemoteP, nil, signalDecoderReceivedAt)
	if err != nil {
		t.Fatalf("BuildSignalIngressWithQuoteAndConversation(dmEdit2Line): %v", err)
	}
	if err := harness.sink.AppendIngress(context.Background(), *recDMEdit2); err != nil {
		t.Fatalf("AppendIngress(dmEdit2Line): %v", err)
	}
	if err := harness.worker.Sync(context.Background()); err != nil {
		t.Fatalf("Sync(dmEdit2Line): %v", err)
	}
	if gotEditedDM2, err := harness.messages.GetMessageByRemote(context.Background(), signalDecoderAccountID, dmProvConvP, dmProvMsgA.RemoteMessageID); err != nil || gotEditedDM2.Body != "v2 chained edit 2 on phone-keyed DM" {
		t.Fatalf("v2 chained edit 2 = (%+v, %v), want Body=%q", gotEditedDM2, err, "v2 chained edit 2 on phone-keyed DM")
	}
	// Replaying older Edit #1 (same dedupe key reprocessed through worker) must
	// keep Edit #2's body.
	if err := harness.sink.AppendIngress(context.Background(), *recDMEdit); err != nil {
		t.Fatalf("AppendIngress(replay dmEditLine): %v", err)
	}
	if err := harness.worker.Sync(context.Background()); err != nil {
		t.Fatalf("Sync(replay dmEditLine): %v", err)
	}
	if gotAfterReplay, err := harness.messages.GetMessageByRemote(context.Background(), signalDecoderAccountID, dmProvConvP, dmProvMsgA.RemoteMessageID); err != nil || gotAfterReplay.Body != "v2 chained edit 2 on phone-keyed DM" {
		t.Fatalf("v2 older edit replay overwrote newer body: (%+v, %v)", gotAfterReplay, err)
	}
	// A reply quoting Edit #2's timestamp (1700000015503) must resolve to the
	// original phone-keyed DM row.
	const dmReplyEditTS = int64(1_700_000_015_504)
	dmReplyEditLine := []byte(`{"account":"+15551230000","envelope":{"sourceNumber":"+15559997777","sourceUuid":"cccccccc-1111-2222-3333-444444444444","timestamp":1700000015504,"dataMessage":{"timestamp":1700000015504,"message":"v2 reply quoting edit 2","quote":{"id":1700000015503,"author":"+15559997777","authorNumber":"+15559997777","authorUuid":"cccccccc-1111-2222-3333-444444444444"}}}}`)
	recDMReplyEdit, _, err := BuildSignalIngressWithQuoteAndConversation(signalDecoderAccountID, 1, signalSelf, dmReplyEditLine, upgACIA, "", "", upgACIA, dmProvRemoteP, nil, signalDecoderReceivedAt)
	if err != nil {
		t.Fatalf("BuildSignalIngressWithQuoteAndConversation(dmReplyEditLine): %v", err)
	}
	if err := harness.sink.AppendIngress(context.Background(), *recDMReplyEdit); err != nil {
		t.Fatalf("AppendIngress(dmReplyEditLine): %v", err)
	}
	if err := harness.worker.Sync(context.Background()); err != nil {
		t.Fatalf("Sync(dmReplyEditLine): %v", err)
	}
	wantDMReplyEditRemote := v2keys.SignalIncomingSourceID(dmProvRemoteP, upgACIA, dmReplyEditTS)
	if gotReplyEdit, err := harness.messages.GetMessageByRemote(context.Background(), signalDecoderAccountID, dmProvConvP, wantDMReplyEditRemote); err != nil || gotReplyEdit.ReplyToRemoteID == nil || *gotReplyEdit.ReplyToRemoteID != dmProvMsgA.RemoteMessageID {
		t.Fatalf("v2 reply quoting edit 2 = (%+v, %v), want ReplyToRemoteID=%q", gotReplyEdit, err, dmProvMsgA.RemoteMessageID)
	}
	// Quoting an absent self outgoing numeric timestamp must leave
	// ReplyToRemoteID unset rather than persisting a bare timestamp that a
	// different account could later claim.
	const missingSelfQuoteTS = int64(1_700_000_015_505)
	dmMissingSelfQuoteLine := []byte(`{"account":"+15551230000","envelope":{"sourceNumber":"+15559997777","sourceUuid":"cccccccc-1111-2222-3333-444444444444","timestamp":1700000015505,"dataMessage":{"timestamp":1700000015505,"message":"quote absent self send","quote":{"id":1700000015599,"author":"+15551230000","authorNumber":"+15551230000"}}}}`)
	recDMMissingSelfQuote, _, err := BuildSignalIngressWithQuoteAndConversation(signalDecoderAccountID, 1, signalSelf, dmMissingSelfQuoteLine, upgACIA, "", "", "", dmProvRemoteP, nil, signalDecoderReceivedAt)
	if err != nil {
		t.Fatalf("BuildSignalIngressWithQuoteAndConversation(dmMissingSelfQuoteLine): %v", err)
	}
	if err := harness.sink.AppendIngress(context.Background(), *recDMMissingSelfQuote); err != nil {
		t.Fatalf("AppendIngress(dmMissingSelfQuoteLine): %v", err)
	}
	if err := harness.worker.Sync(context.Background()); err != nil {
		t.Fatalf("Sync(dmMissingSelfQuoteLine): %v", err)
	}
	wantMissingSelfQuoteRemote := v2keys.SignalIncomingSourceID(dmProvRemoteP, upgACIA, missingSelfQuoteTS)
	if gotMissingSelf, err := harness.messages.GetMessageByRemote(context.Background(), signalDecoderAccountID, dmProvConvP, wantMissingSelfQuoteRemote); err != nil || gotMissingSelf.ReplyToRemoteID != nil {
		t.Fatalf("v2 quote to absent self send = (%+v, %v), want ReplyToRemoteID=nil", gotMissingSelf, err)
	}

	// Formerly ACI-only group author who later acquires a phone mapping:
	// an edit and a quote resolved to the new phone number must still find the
	// earlier ACI-keyed parent using the explicit sourceServiceId/authorUuid.
	const (
		aciThenPhoneTS    = int64(1_700_000_015_510)
		aciThenPhoneACI   = "eeeeeeee-5555-4444-8888-555555555555"
		aciThenPhoneNum   = "+15556664321"
		aciThenPhoneEdTS  = int64(1_700_000_015_511)
		aciThenPhoneRepTS = int64(1_700_000_015_512)
	)
	aciOnlySvcLine := []byte(`{"account":"+15551230000","envelope":{"sourceServiceId":"eeeeeeee-5555-4444-8888-555555555555","timestamp":1700000015510,"dataMessage":{"timestamp":1700000015510,"groupInfo":{"groupId":"d2FsLXJlcGxheS1ncm91cA=="},"message":"initial ACI-only group msg"}}}`)
	recACIOnlySvc, _, err := BuildSignalIngress(signalDecoderAccountID, 1, signalSelf, aciOnlySvcLine, "", "", signalDecoderReceivedAt)
	if err != nil {
		t.Fatalf("BuildSignalIngress(aciOnlySvcLine): %v", err)
	}
	if err := harness.sink.AppendIngress(context.Background(), *recACIOnlySvc); err != nil {
		t.Fatalf("AppendIngress(aciOnlySvcLine): %v", err)
	}
	if err := harness.worker.Sync(context.Background()); err != nil {
		t.Fatalf("Sync(aciOnlySvcLine): %v", err)
	}
	aciOnlyOrigRemote := v2keys.SignalIncomingSourceID(walGroupRemote, aciThenPhoneACI, aciThenPhoneTS)
	// Now the author gains a phone number and edits the original ACI-keyed message.
	aciGainedPhoneEditLine := []byte(`{"account":"+15551230000","envelope":{"sourceNumber":"+15556664321","sourceServiceId":"eeeeeeee-5555-4444-8888-555555555555","timestamp":1700000015511,"editMessage":{"targetSentTimestamp":1700000015510,"dataMessage":{"timestamp":1700000015511,"groupInfo":{"groupId":"d2FsLXJlcGxheS1ncm91cA=="},"message":"edited after gaining phone"}}}}`)
	recACIGainedEdit, _, err := BuildSignalIngress(signalDecoderAccountID, 1, signalSelf, aciGainedPhoneEditLine, aciThenPhoneNum, "", signalDecoderReceivedAt)
	if err != nil {
		t.Fatalf("BuildSignalIngress(aciGainedPhoneEditLine): %v", err)
	}
	if err := harness.sink.AppendIngress(context.Background(), *recACIGainedEdit); err != nil {
		t.Fatalf("AppendIngress(aciGainedPhoneEditLine): %v", err)
	}
	if err := harness.worker.Sync(context.Background()); err != nil {
		t.Fatalf("Sync(aciGainedPhoneEditLine): %v", err)
	}
	if gotACIGained, err := harness.messages.GetMessageByRemote(context.Background(), signalDecoderAccountID, walGroupConvID, aciOnlyOrigRemote); err != nil || gotACIGained.Body != "edited after gaining phone" {
		t.Fatalf("ACI-keyed group row after author gained phone = (%+v, %v), want Body=%q", gotACIGained, err, "edited after gaining phone")
	}
	// A reply resolved to the new phone quoting the original ACI-keyed timestamp
	// must also link back to the ACI-keyed parent.
	aciGainedPhoneQuoteLine := []byte(`{"account":"+15551230000","envelope":{"sourceNumber":"+16505550100","timestamp":1700000015512,"dataMessage":{"timestamp":1700000015512,"groupInfo":{"groupId":"d2FsLXJlcGxheS1ncm91cA=="},"message":"reply after phone mapping","quote":{"id":1700000015510,"author":"+15556664321","authorNumber":"+15556664321","authorUuid":"eeeeeeee-5555-4444-8888-555555555555"}}}}`)
	recACIGainedQuote, _, err := BuildSignalIngress(signalDecoderAccountID, 1, signalSelf, aciGainedPhoneQuoteLine, "", "", signalDecoderReceivedAt)
	if err != nil {
		t.Fatalf("BuildSignalIngress(aciGainedPhoneQuoteLine): %v", err)
	}
	if err := harness.sink.AppendIngress(context.Background(), *recACIGainedQuote); err != nil {
		t.Fatalf("AppendIngress(aciGainedPhoneQuoteLine): %v", err)
	}
	if err := harness.worker.Sync(context.Background()); err != nil {
		t.Fatalf("Sync(aciGainedPhoneQuoteLine): %v", err)
	}
	wantACIGainedQuoteRemote := v2keys.SignalIncomingSourceID(walGroupRemote, "+16505550100", aciThenPhoneRepTS)
	if gotACIGainedQuote, err := harness.messages.GetMessageByRemote(context.Background(), signalDecoderAccountID, walGroupConvID, wantACIGainedQuoteRemote); err != nil || gotACIGainedQuote.ReplyToRemoteID == nil || *gotACIGainedQuote.ReplyToRemoteID != aciOnlyOrigRemote {
		t.Fatalf("reply quoting ACI-keyed parent after phone mapping = (%+v, %v), want ReplyToRemoteID=%q", gotACIGainedQuote, err, aciOnlyOrigRemote)
	}
	// Synced outgoing edit from another Signal device must update the outgoing
	// row and record its edit timestamp so a reply quoting that edit timestamp
	// resolves to the outgoing parent.
	const (
		syncOutTS      = int64(1_700_000_015_520)
		syncOutEditTS  = int64(1_700_000_015_521)
		syncOutQuoteTS = int64(1_700_000_015_522)
	)
	syncOutLine := []byte(`{"account":"+15551230000","envelope":{"sourceNumber":"+15551230000","timestamp":1700000015520,"syncMessage":{"sentMessage":{"destinationNumber":"+15559997777","timestamp":1700000015520,"message":"outgoing before sync edit"}}}}`)
	recSyncOut, _, err := BuildSignalIngressWithQuoteAndConversation(signalDecoderAccountID, 1, signalSelf, syncOutLine, "", upgPhone, "", "", dmProvRemoteP, nil, signalDecoderReceivedAt)
	if err != nil {
		t.Fatalf("BuildSignalIngressWithQuoteAndConversation(syncOutLine): %v", err)
	}
	if err := harness.sink.AppendIngress(context.Background(), *recSyncOut); err != nil {
		t.Fatalf("AppendIngress(syncOutLine): %v", err)
	}
	if err := harness.worker.Sync(context.Background()); err != nil {
		t.Fatalf("Sync(syncOutLine): %v", err)
	}
	syncOutEditLine := []byte(`{"account":"+15551230000","envelope":{"sourceNumber":"+15551230000","timestamp":1700000015521,"syncMessage":{"sentMessage":{"destinationNumber":"+15559997777","timestamp":1700000015521,"editMessage":{"targetSentTimestamp":1700000015520,"dataMessage":{"timestamp":1700000015521,"message":"outgoing after sync edit"}}}}}}`)
	recSyncOutEdit, _, err := BuildSignalIngressWithQuoteAndConversation(signalDecoderAccountID, 1, signalSelf, syncOutEditLine, "", upgPhone, "", "", dmProvRemoteP, nil, signalDecoderReceivedAt)
	if err != nil {
		t.Fatalf("BuildSignalIngressWithQuoteAndConversation(syncOutEditLine): %v", err)
	}
	if err := harness.sink.AppendIngress(context.Background(), *recSyncOutEdit); err != nil {
		t.Fatalf("AppendIngress(syncOutEditLine): %v", err)
	}
	if err := harness.worker.Sync(context.Background()); err != nil {
		t.Fatalf("Sync(syncOutEditLine): %v", err)
	}
	syncOutRemote := strconv.FormatInt(syncOutTS, 10)
	if gotSyncOut, err := harness.messages.GetMessageByRemote(context.Background(), signalDecoderAccountID, dmProvConvP, syncOutRemote); err != nil || gotSyncOut.Body != "outgoing after sync edit" {
		t.Fatalf("synced outgoing edit = (%+v, %v), want Body=%q", gotSyncOut, err, "outgoing after sync edit")
	}
	syncOutQuoteLine := []byte(`{"account":"+15551230000","envelope":{"sourceNumber":"+15559997777","sourceUuid":"cccccccc-1111-2222-3333-444444444444","timestamp":1700000015522,"dataMessage":{"timestamp":1700000015522,"message":"reply quoting synced outgoing edit","quote":{"id":1700000015521,"author":"+15551230000","authorNumber":"+15551230000"}}}}`)
	recSyncOutQuote, _, err := BuildSignalIngressWithQuoteAndConversation(signalDecoderAccountID, 1, signalSelf, syncOutQuoteLine, upgACIA, "", "", "", dmProvRemoteP, nil, signalDecoderReceivedAt)
	if err != nil {
		t.Fatalf("BuildSignalIngressWithQuoteAndConversation(syncOutQuoteLine): %v", err)
	}
	if err := harness.sink.AppendIngress(context.Background(), *recSyncOutQuote); err != nil {
		t.Fatalf("AppendIngress(syncOutQuoteLine): %v", err)
	}
	if err := harness.worker.Sync(context.Background()); err != nil {
		t.Fatalf("Sync(syncOutQuoteLine): %v", err)
	}
	wantSyncOutQuoteRemote := v2keys.SignalIncomingSourceID(dmProvRemoteP, upgACIA, syncOutQuoteTS)
	if gotSyncOutQuote, err := harness.messages.GetMessageByRemote(context.Background(), signalDecoderAccountID, dmProvConvP, wantSyncOutQuoteRemote); err != nil || gotSyncOutQuote.ReplyToRemoteID == nil || *gotSyncOutQuote.ReplyToRemoteID != syncOutRemote {
		t.Fatalf("reply quoting synced outgoing edit = (%+v, %v), want ReplyToRemoteID=%q", gotSyncOutQuote, err, syncOutRemote)
	}

	// ACI-only incoming message resolved to phone P at capture (stored in inbox
	// under key "env:<aci>:<ts>" and in messages under phone hash) must still
	// be reachable by a later ACI-specific group reaction after ambiguity.
	const aciOnlyMsgTS = int64(1_700_000_015_497)
	aciOnlyGroupMsgLine := []byte(`{"account":"+15551230000","envelope":{"sourceUuid":"cccccccc-1111-2222-3333-444444444444","timestamp":1700000015497,"dataMessage":{"timestamp":1700000015497,"groupInfo":{"groupId":"d2FsLXJlcGxheS1ncm91cA=="},"message":"aci-only resolved to phone"}}}`)
	recACIOnlyGroupMsg, _, err := BuildSignalIngress(signalDecoderAccountID, 1, signalSelf, aciOnlyGroupMsgLine, upgPhone, "", signalDecoderReceivedAt)
	if err != nil {
		t.Fatalf("BuildSignalIngress(aciOnlyGroupMsgLine): %v", err)
	}
	if err := harness.sink.AppendIngress(context.Background(), *recACIOnlyGroupMsg); err != nil {
		t.Fatalf("AppendIngress(aciOnlyGroupMsgLine): %v", err)
	}
	if err := harness.worker.Sync(context.Background()); err != nil {
		t.Fatalf("Sync(aciOnlyGroupMsgLine): %v", err)
	}
	aciOnlyGroupMsg, err := harness.messages.GetMessageByRemote(
		context.Background(),
		signalDecoderAccountID,
		walGroupConvID,
		v2keys.SignalIncomingSourceID(walGroupRemote, upgPhone, aciOnlyMsgTS),
	)
	if err != nil {
		t.Fatalf("GetMessageByRemote(aciOnlyGroupMsg): %v", err)
	}
	aciOnlyGroupReactLine := []byte(`{"account":"+15551230000","envelope":{"sourceNumber":"+16505550100","timestamp":1700000015498,"dataMessage":{"timestamp":1700000015498,"groupInfo":{"groupId":"d2FsLXJlcGxheS1ncm91cA=="},"reaction":{"emoji":"🎉","target":{"timestamp":1700000015497,"authorUuid":"cccccccc-1111-2222-3333-444444444444"}}}}}`)
	recACIOnlyGroupReact, _, err := BuildSignalIngressWithMetadata(signalDecoderAccountID, 1, signalSelf, aciOnlyGroupReactLine, "", "", upgACIA, nil, signalDecoderReceivedAt)
	if err != nil {
		t.Fatalf("BuildSignalIngressWithMetadata(aciOnlyGroupReactLine): %v", err)
	}
	if err := harness.sink.AppendIngress(context.Background(), *recACIOnlyGroupReact); err != nil {
		t.Fatalf("AppendIngress(aciOnlyGroupReactLine): %v", err)
	}
	if err := harness.worker.Sync(context.Background()); err != nil {
		t.Fatalf("Sync(aciOnlyGroupReactLine): %v", err)
	}
	assertSingleActiveReaction(t, harness.reactions, aciOnlyGroupMsg.MessageID, "🎉", "+16505550100", false)

	// Stale outgoing sync from displaced account A must NOT overwrite a
	// senderless outgoing outbox row owned by currently connected account B.
	const senderlessOutTS = int64(1_700_000_015_490)
	if err := harness.messages.ImportMessage(context.Background(), sqlite.MessageProjection{
		Message: sqlite.Message{
			MessageID:       "b-senderless-outbox-row",
			ConversationID:  conversationID,
			AccountID:       signalDecoderAccountID,
			RemoteMessageID: strconv.FormatInt(senderlessOutTS, 10),
			Direction:       sqlite.MessageDirectionOutgoing,
			Body:            "From B",
			State:           sqlite.MessageStateActive,
			OccurredAtMS:    senderlessOutTS,
		},
	}); err != nil {
		t.Fatalf("ImportMessage(b-senderless-outbox-row): %v", err)
	}
	staleASync := []byte(`{"account":"+15557778888","envelope":{"sourceNumber":"+15557778888","timestamp":1700000015490,"syncMessage":{"sentMessage":{"timestamp":1700000015490,"destinationNumber":"+16505550100","message":"From A"}}}}`)
	recStaleASync, _, err := BuildSignalIngress(signalDecoderAccountID, 1, "+15557778888", staleASync, "", "", signalDecoderReceivedAt)
	if err != nil {
		t.Fatalf("BuildSignalIngress(staleASync): %v", err)
	}
	if err := harness.sink.AppendIngress(context.Background(), *recStaleASync); err != nil {
		t.Fatalf("AppendIngress(staleASync): %v", err)
	}
	if err := harness.worker.Sync(context.Background()); err != nil {
		t.Fatalf("Sync(staleASync): %v", err)
	}
	bRowAfter, err := harness.messages.GetMessageByRemote(context.Background(), signalDecoderAccountID, conversationID, strconv.FormatInt(senderlessOutTS, 10))
	if err != nil || bRowAfter.Body != "From B" || bRowAfter.SenderIdentityID != nil {
		t.Fatalf("senderless B outbox row overwritten by stale A sync: %+v, %v", bRowAfter, err)
	}
	wantStaleAFB := strconv.FormatInt(senderlessOutTS, 10) + ":" + v2keys.SignalIncomingSourceID(remoteConversationID, "+15557778888", senderlessOutTS)
	if aRowFB, err := harness.messages.GetMessageByRemote(context.Background(), signalDecoderAccountID, conversationID, wantStaleAFB); err != nil || aRowFB.Body != "From A" {
		t.Fatalf("stale A sync did not route to composite fallback %q: %+v, %v", wantStaleAFB, aRowFB, err)
	}
	// While +15551230000 IS STILL PINNED, an inbound ACI-only reaction naming
	// its verified self ACI alias (88888888-7777-6666-5555-444444444444) must
	// still match B's senderless outgoing row (not be rejected as displaced).
	pinnedAliasReactLine := []byte(`{"account":"+15551230000","envelope":{"sourceNumber":"+16505550100","sourceName":"Peer","timestamp":1700000015499,"dataMessage":{"timestamp":1700000015499,"reaction":{"emoji":"🙌","target":{"timestamp":1700000015490,"authorUuid":"88888888-7777-6666-5555-444444444444"}}}}}`)
	if err := harness.sink.AppendIngress(context.Background(), mustBuildSignalRecord(t, pinnedAliasReactLine)); err != nil {
		t.Fatalf("AppendIngress(pinnedAliasReactLine): %v", err)
	}
	if err := harness.worker.Sync(context.Background()); err != nil {
		t.Fatalf("Sync(pinnedAliasReactLine): %v", err)
	}
	assertSingleActiveReaction(t, harness.reactions, "b-senderless-outbox-row", "🙌", "+16505550100", false)
	// Reset connected pin so subsequent legacy multi-account test sections
	// exercising revPhone (+15557778888) continue freely.
	harness.worker.SetActiveSignalAccount(signalDecoderAccountID, "")
	if mmAfter, err := harness.messages.GetMessageByRemote(context.Background(), signalDecoderAccountID, conversationID, mmFallbackID); err != nil || mmAfter.Body != "mismatched oldMe fallback" {
		t.Fatalf("mismatched composite row was overwritten by replay: %+v, %v", mmAfter, err)
	}
	beforeReactCount := harness.counters.Snapshot(signalDecoderAccountID).ReactionsApplied
	mmReact := []byte(`{"account":"+15551230000","envelope":{"sourceNumber":"+16505550100","sourceName":"Peer","timestamp":1700000015500,"dataMessage":{"timestamp":1700000015500,"reaction":{"emoji":"🚀","target":{"timestamp":1700000015000,"authorNumber":"+15551230000"}}}}}`)
	if err := harness.sink.AppendIngress(context.Background(), mustBuildSignalRecord(t, mmReact)); err != nil {
		t.Fatalf("AppendIngress(mmReact): %v", err)
	}
	waitSignalCondition(t, "Signal inbound reaction targets legit numeric row", func() bool {
		return harness.counters.Snapshot(signalDecoderAccountID).ReactionsApplied == beforeReactCount+1
	})
	assertSingleActiveReaction(t, harness.reactions, "migrated-legit-me-numeric", "🚀", "+16505550100", false)
	assertNoActiveReactions(t, harness.reactions, "migrated-mismatched-oldme-fb")

	// Inbound ACI-only reaction targeting the phone account's verified self ACI
	// alias (88888888-7777-6666-5555-444444444444 -> +15551230000) must resolve
	// onto the phone-owned outgoing numeric row, while an unrelated peer ACI at
	// a senderless outgoing timestamp must orphan rather than attach.
	aciReact := []byte(`{"account":"+15551230000","envelope":{"sourceNumber":"+16505550100","sourceName":"Peer","timestamp":1700000015600,"dataMessage":{"timestamp":1700000015600,"reaction":{"emoji":"🎯","target":{"timestamp":1700000015000,"authorUuid":"88888888-7777-6666-5555-444444444444"}}}}}`)
	if err := harness.sink.AppendIngress(context.Background(), mustBuildSignalRecord(t, aciReact)); err != nil {
		t.Fatalf("AppendIngress(aciReact): %v", err)
	}
	waitSignalCondition(t, "Signal inbound ACI-only reaction resolves via verified self alias", func() bool {
		return harness.counters.Snapshot(signalDecoderAccountID).ReactionsApplied == beforeReactCount+2
	})
	assertSingleActiveReaction(t, harness.reactions, "migrated-legit-me-numeric", "🎯", "+16505550100", false)

	const peerACITS = int64(1_700_000_016_000)
	if err := harness.messages.ImportMessage(context.Background(), sqlite.MessageProjection{
		Message: sqlite.Message{
			MessageID:       "migrated-senderless-outgoing-16000",
			ConversationID:  conversationID,
			AccountID:       signalDecoderAccountID,
			RemoteMessageID: "1700000016000",
			Direction:       sqlite.MessageDirectionOutgoing,
			Body:            "senderless outgoing at 16000",
			State:           sqlite.MessageStateActive,
			OccurredAtMS:    peerACITS,
		},
	}); err != nil {
		t.Fatalf("ImportMessage(senderless outgoing 16000): %v", err)
	}
	beforeOrphanCount := harness.counters.Snapshot(signalDecoderAccountID).ReactionsOrphaned
	peerACIReact := []byte(`{"account":"+15551230000","envelope":{"sourceNumber":"+16505550100","sourceName":"Peer","timestamp":1700000016500,"dataMessage":{"timestamp":1700000016500,"reaction":{"emoji":"🤷","target":{"timestamp":1700000016000,"authorUuid":"99999999-8888-7777-6666-555555555555"}}}}}`)
	if err := harness.sink.AppendIngress(context.Background(), mustBuildSignalRecord(t, peerACIReact)); err != nil {
		t.Fatalf("AppendIngress(peerACIReact): %v", err)
	}
	waitSignalCondition(t, "Signal unknown peer ACI reaction orphans instead of hitting senderless outgoing row", func() bool {
		return harness.counters.Snapshot(signalDecoderAccountID).ReactionsOrphaned == beforeOrphanCount+1
	})
	assertNoActiveReactions(t, harness.reactions, "migrated-senderless-outgoing-16000")

	// Verified ACI-owned composite fallback must be matched in place when a
	// phone-number sync replay arrives for the same verified account (symmetric
	// signal_aliases metadata as written by migration), without creating a
	// duplicate phone-hashed composite fallback.
	const aciCompTS = int64(1_700_000_017_000)
	if err := harness.store.UpsertIdentity(sqlite.Identity{
		IdentityID:     currentSelfSender,
		AccountID:      signalDecoderAccountID,
		Kind:           sqlite.IdentityKind("e164"),
		CanonicalValue: "+15551230000",
		RawValue:       "+15551230000",
		IsSelf:         true,
		MetadataJSON:   `{"signal_aliases":["88888888-7777-6666-5555-444444444444"]}`,
		CreatedAtMS:    aciCompTS,
		UpdatedAtMS:    aciCompTS,
	}); err != nil {
		t.Fatalf("UpsertIdentity(current self with ACI alias): %v", err)
	}
	aciCompRemoteID := "1700000017000:" + v2keys.SignalIncomingSourceID(remoteConversationID, "88888888-7777-6666-5555-444444444444", aciCompTS)
	if err := harness.messages.ImportMessage(context.Background(), sqlite.MessageProjection{
		Message: sqlite.Message{
			MessageID:        "migrated-other-numeric-17000",
			ConversationID:   conversationID,
			AccountID:        signalDecoderAccountID,
			RemoteMessageID:  "1700000017000",
			SenderIdentityID: &displacedSender,
			Direction:        sqlite.MessageDirectionOutgoing,
			Body:             "oldMe numeric at 17000",
			State:            sqlite.MessageStateActive,
			OccurredAtMS:     aciCompTS,
		},
	}); err != nil {
		t.Fatalf("ImportMessage(oldMe numeric 17000): %v", err)
	}
	if err := harness.messages.ImportMessage(context.Background(), sqlite.MessageProjection{
		Message: sqlite.Message{
			MessageID:        "migrated-self-aci-composite-17000",
			ConversationID:   conversationID,
			AccountID:        signalDecoderAccountID,
			RemoteMessageID:  aciCompRemoteID,
			SenderIdentityID: &selfACIID,
			Direction:        sqlite.MessageDirectionOutgoing,
			Body:             "migrated ACI composite original",
			State:            sqlite.MessageStateActive,
			OccurredAtMS:     aciCompTS,
		},
	}); err != nil {
		t.Fatalf("ImportMessage(self ACI composite 17000): %v", err)
	}
	aciCompReplay := []byte(`{"account":"+15551230000","envelope":{"sourceNumber":"+15551230000","timestamp":1700000017000,"syncMessage":{"sentMessage":{"timestamp":1700000017000,"destinationServiceId":"7a81fd95-20f1-4437-86e2-d5c93ba18851","message":"phone replay converged on ACI composite"}}}}`)
	if err := harness.sink.AppendIngress(context.Background(), mustBuildSignalRecordWithResolutions(t, aciCompReplay, "", "+16505550100")); err != nil {
		t.Fatalf("AppendIngress(aciCompReplay): %v", err)
	}
	waitSignalCondition(t, "Signal phone replay converges onto verified ACI composite fallback", func() bool {
		msg, err := harness.messages.GetMessageByRemote(context.Background(), signalDecoderAccountID, conversationID, aciCompRemoteID)
		return err == nil && msg.Body == "phone replay converged on ACI composite"
	})
	dupPhoneComp := "1700000017000:" + v2keys.SignalIncomingSourceID(remoteConversationID, "+15551230000", aciCompTS)
	if dup, err := harness.messages.GetMessageByRemote(context.Background(), signalDecoderAccountID, conversationID, dupPhoneComp); err == nil {
		t.Fatalf("phone replay duplicated verified ACI composite into %q: %+v", dupPhoneComp, dup)
	}

	// Reverse-alias lookup: even when ONLY the self ACI identity exists in the
	// v2 store (no separate phone identity seeded for +15557778888), a phone-
	// number replay for +15557778888 must still discover and converge onto the
	// ACI-owned composite fallback via ListSelfIdentities reverse alias lookup.
	const revACITS = int64(1_700_000_018_000)
	const revACIVal = "77777777-6666-5555-4444-333333333333"
	const revPhone = "+15557778888"
	if err := harness.store.UpsertIdentity(sqlite.Identity{
		IdentityID:     "self-aci-only-reverse",
		AccountID:      signalDecoderAccountID,
		Kind:           sqlite.IdentityKind("signal_aci"),
		CanonicalValue: revACIVal,
		RawValue:       revACIVal,
		IsSelf:         true,
		MetadataJSON:   `{"signal_aliases":["` + revPhone + `"]}`,
		CreatedAtMS:    revACITS,
		UpdatedAtMS:    revACITS,
	}); err != nil {
		t.Fatalf("UpsertIdentity(rev ACI): %v", err)
	}
	revACIRec, err := harness.store.GetIdentityByCanonical(signalDecoderAccountID, sqlite.IdentityKind("signal_aci"), revACIVal)
	if err != nil {
		t.Fatalf("GetIdentityByCanonical(rev ACI): %v", err)
	}
	revACIID := revACIRec.IdentityID
	revACICompID := "1700000018000:" + v2keys.SignalIncomingSourceID(remoteConversationID, revACIVal, revACITS)
	if err := harness.messages.ImportMessage(context.Background(), sqlite.MessageProjection{
		Message: sqlite.Message{
			MessageID:        "migrated-other-numeric-18000",
			ConversationID:   conversationID,
			AccountID:        signalDecoderAccountID,
			RemoteMessageID:  "1700000018000",
			SenderIdentityID: &displacedSender,
			Direction:        sqlite.MessageDirectionOutgoing,
			Body:             "oldMe numeric at 18000",
			State:            sqlite.MessageStateActive,
			OccurredAtMS:     revACITS,
		},
	}); err != nil {
		t.Fatalf("ImportMessage(oldMe numeric 18000): %v", err)
	}
	if err := harness.messages.ImportMessage(context.Background(), sqlite.MessageProjection{
		Message: sqlite.Message{
			MessageID:        "migrated-rev-aci-comp-18000",
			ConversationID:   conversationID,
			AccountID:        signalDecoderAccountID,
			RemoteMessageID:  revACICompID,
			SenderIdentityID: &revACIID,
			Direction:        sqlite.MessageDirectionOutgoing,
			Body:             "aci-only composite before phone replay",
			State:            sqlite.MessageStateActive,
			OccurredAtMS:     revACITS,
		},
	}); err != nil {
		t.Fatalf("ImportMessage(rev ACI comp 18000): %v", err)
	}
	revReplay := []byte(`{"account":"+15557778888","envelope":{"sourceNumber":"+15557778888","timestamp":1700000018000,"syncMessage":{"sentMessage":{"timestamp":1700000018000,"destinationServiceId":"7a81fd95-20f1-4437-86e2-d5c93ba18851","message":"reverse alias replay converged"}}}}`)
	if err := harness.sink.AppendIngress(context.Background(), mustBuildSignalRecordWithResolutions(t, revReplay, "", "+16505550100")); err != nil {
		t.Fatalf("AppendIngress(revReplay): %v", err)
	}
	waitSignalCondition(t, "Signal phone replay converges via reverse self-alias lookup", func() bool {
		msg, err := harness.messages.GetMessageByRemote(context.Background(), signalDecoderAccountID, conversationID, revACICompID)
		return err == nil && msg.Body == "reverse alias replay converged"
	})
	dupRevPhone := "1700000018000:" + v2keys.SignalIncomingSourceID(remoteConversationID, revPhone, revACITS)
	if dup, err := harness.messages.GetMessageByRemote(context.Background(), signalDecoderAccountID, conversationID, dupRevPhone); err == nil {
		t.Fatalf("reverse alias replay duplicated ACI composite into %q: %+v", dupRevPhone, dup)
	}

	// A senderless incoming numeric row at T must NEVER be overwritten by an
	// outgoing sync replay at T (must route to composite fallback) and must
	// never capture a reaction targeting the outgoing message at T.
	const incomingNumTS = int64(1_700_000_019_000)
	if err := harness.messages.ImportMessage(context.Background(), sqlite.MessageProjection{
		Message: sqlite.Message{
			MessageID:       "migrated-senderless-incoming-19000",
			ConversationID:  conversationID,
			AccountID:       signalDecoderAccountID,
			RemoteMessageID: "1700000019000",
			Direction:       sqlite.MessageDirectionIncoming,
			Body:            "senderless incoming numeric row",
			State:           sqlite.MessageStateActive,
			OccurredAtMS:    incomingNumTS,
		},
	}); err != nil {
		t.Fatalf("ImportMessage(senderless incoming 19000): %v", err)
	}
	inNumReplay := []byte(`{"account":"+15551230000","envelope":{"sourceNumber":"+15551230000","timestamp":1700000019000,"syncMessage":{"sentMessage":{"timestamp":1700000019000,"destinationServiceId":"7a81fd95-20f1-4437-86e2-d5c93ba18851","message":"outgoing at incoming numeric ts"}}}}`)
	if err := harness.sink.AppendIngress(context.Background(), mustBuildSignalRecordWithResolutions(t, inNumReplay, "", "+16505550100")); err != nil {
		t.Fatalf("AppendIngress(inNumReplay): %v", err)
	}
	wantInNumFB := "1700000019000:" + v2keys.SignalIncomingSourceID(remoteConversationID, "+15551230000", incomingNumTS)
	waitSignalCondition(t, "Signal outgoing replay routes to fallback instead of overwriting senderless incoming numeric row", func() bool {
		msg, err := harness.messages.GetMessageByRemote(context.Background(), signalDecoderAccountID, conversationID, wantInNumFB)
		return err == nil && msg.Body == "outgoing at incoming numeric ts"
	})
	if keptIn, err := harness.messages.GetMessageByRemote(context.Background(), signalDecoderAccountID, conversationID, "1700000019000"); err != nil || keptIn.Direction != sqlite.MessageDirectionIncoming || keptIn.Body != "senderless incoming numeric row" {
		t.Fatalf("senderless incoming numeric row was overwritten by outgoing replay: %+v, %v", keptIn, err)
	}
	beforeInNumRx := harness.counters.Snapshot(signalDecoderAccountID).ReactionsApplied
	inNumReact := []byte(`{"account":"+15551230000","envelope":{"sourceNumber":"+16505550100","sourceName":"Peer","timestamp":1700000019500,"dataMessage":{"timestamp":1700000019500,"reaction":{"emoji":"⭐","target":{"timestamp":1700000019000,"authorNumber":"+15551230000"}}}}}`)
	if err := harness.sink.AppendIngress(context.Background(), mustBuildSignalRecord(t, inNumReact)); err != nil {
		t.Fatalf("AppendIngress(inNumReact): %v", err)
	}
	waitSignalCondition(t, "Signal reaction targets outgoing fallback rather than senderless incoming numeric row", func() bool {
		return harness.counters.Snapshot(signalDecoderAccountID).ReactionsApplied == beforeInNumRx+1
	})
	fbRow, err := harness.messages.GetMessageByRemote(context.Background(), signalDecoderAccountID, conversationID, wantInNumFB)
	if err != nil {
		t.Fatalf("GetMessageByRemote(wantInNumFB): %v", err)
	}
	assertSingleActiveReaction(t, harness.reactions, fbRow.MessageID, "⭐", "+16505550100", false)
	assertNoActiveReactions(t, harness.reactions, "migrated-senderless-incoming-19000")
}

func TestSignalStartupRecoveryDoesNotPromoteStaleAccountOverSenderlessRow(t *testing.T) {
	const (
		remoteConversationID = "signal:+16505550100"
		conversationID       = "signal-startup-recovery-conv"
		targetTS             = int64(1_700_000_030_000)
		acctA                = "+15551110000"
		acctB                = "+15552220000"
	)
	harness := newSignalWorkerHarness(t, "startup-recovery.sqlite3")
	seedSignalConversation(t, harness.store, conversationID, remoteConversationID)
	// Account B is the established active self account with a senderless
	// outgoing outbox row at targetTS; an unprocessed old-account A sync sits
	// in inbox from before restart.
	if err := harness.store.ReconcileActiveSignalSelf(signalDecoderAccountID, acctB); err != nil {
		t.Fatalf("ReconcileActiveSignalSelf(B): %v", err)
	}
	if err := harness.messages.ImportMessage(context.Background(), sqlite.MessageProjection{
		Message: sqlite.Message{
			MessageID:       "startup-b-senderless",
			ConversationID:  conversationID,
			AccountID:       signalDecoderAccountID,
			RemoteMessageID: strconv.FormatInt(targetTS, 10),
			Direction:       sqlite.MessageDirectionOutgoing,
			Body:            "From B before restart",
			State:           sqlite.MessageStateActive,
			OccurredAtMS:    targetTS,
		},
	}); err != nil {
		t.Fatalf("ImportMessage(startup-b-senderless): %v", err)
	}
	staleALine := []byte(`{"account":"+15551110000","envelope":{"sourceNumber":"+15551110000","timestamp":1700000030000,"syncMessage":{"sentMessage":{"timestamp":1700000030000,"destinationNumber":"+16505550100","message":"Stale A from before restart"}}}}`)
	recStaleA, _, err := BuildSignalIngress(signalDecoderAccountID, 1, acctA, staleALine, "", "", signalDecoderReceivedAt)
	if err != nil {
		t.Fatalf("BuildSignalIngress(staleALine): %v", err)
	}
	if _, err := harness.messages.AppendInbox(context.Background(), sqlite.InboxRecord{
		InboxID:      "startup-unprocessed-stale-a",
		AccountID:    signalDecoderAccountID,
		Generation:   1,
		DedupeKey:    recStaleA.DedupeKey,
		Codec:        SignalJSONRPCCodec,
		CodecVersion: int64(SignalJSONRPCCodecVersion),
		Payload:      recStaleA.Payload,
	}); err != nil {
		t.Fatalf("AppendInbox(startup-unprocessed-stale-a): %v", err)
	}
	// Also seed a pre-startup unprocessed stale A reaction targeting a second
	// senderless outgoing B row (targetTS+500) where A has NO transcript yet:
	// the stale A reaction must orphan instead of attaching to B's senderless
	// outgoing row.
	const staleReactTargetTS = targetTS + 500
	if err := harness.messages.ImportMessage(context.Background(), sqlite.MessageProjection{
		Message: sqlite.Message{
			MessageID:       "startup-b-senderless-react-target",
			ConversationID:  conversationID,
			AccountID:       signalDecoderAccountID,
			RemoteMessageID: strconv.FormatInt(staleReactTargetTS, 10),
			Direction:       sqlite.MessageDirectionOutgoing,
			Body:            "From B no A transcript",
			State:           sqlite.MessageStateActive,
			OccurredAtMS:    staleReactTargetTS,
		},
	}); err != nil {
		t.Fatalf("ImportMessage(startup-b-senderless-react-target): %v", err)
	}
	staleAReactLine := []byte(`{"account":"+15551110000","envelope":{"sourceNumber":"+16505550100","sourceName":"Peer","timestamp":1700000030600,"dataMessage":{"timestamp":1700000030600,"reaction":{"emoji":"🔥","target":{"timestamp":1700000030500,"authorNumber":"+15551110000"}}}}}`)
	recStaleAReact, _, err := BuildSignalIngress(signalDecoderAccountID, 1, acctA, staleAReactLine, "", "", signalDecoderReceivedAt)
	if err != nil {
		t.Fatalf("BuildSignalIngress(staleAReactLine): %v", err)
	}
	if _, err := harness.messages.AppendInbox(context.Background(), sqlite.InboxRecord{
		InboxID:      "startup-unprocessed-stale-a-react",
		AccountID:    signalDecoderAccountID,
		Generation:   1,
		DedupeKey:    recStaleAReact.DedupeKey,
		Codec:        SignalJSONRPCCodec,
		CodecVersion: int64(SignalJSONRPCCodecVersion),
		Payload:      recStaleAReact.Payload,
	}); err != nil {
		t.Fatalf("AppendInbox(startup-unprocessed-stale-a-react): %v", err)
	}
	// Also seed a newer already-processed Signal frame (generation 2) AND an
	// older pending same-account B transcript (generation 1) at targetTS+1000
	// targeting B's own senderless numeric outbox row: same-account startup
	// recovery must still converge onto B's senderless row without creating a
	// composite fallback duplicate.
	const sameAcctTS = targetTS + 1_000
	if err := harness.messages.ImportMessage(context.Background(), sqlite.MessageProjection{
		Message: sqlite.Message{
			MessageID:       "startup-b-same-acct-senderless",
			ConversationID:  conversationID,
			AccountID:       signalDecoderAccountID,
			RemoteMessageID: strconv.FormatInt(sameAcctTS, 10),
			Direction:       sqlite.MessageDirectionOutgoing,
			Body:            "From B awaiting own sync",
			State:           sqlite.MessageStateActive,
			OccurredAtMS:    sameAcctTS,
		},
	}); err != nil {
		t.Fatalf("ImportMessage(startup-b-same-acct-senderless): %v", err)
	}
	newerBLine := []byte(`{"account":"+15552220000","envelope":{"sourceNumber":"+16505550100","timestamp":1700000032000,"dataMessage":{"timestamp":1700000032000,"message":"newer processed B frame"}}}`)
	recNewerB, _, err := BuildSignalIngress(signalDecoderAccountID, 2, acctB, newerBLine, "", "", signalDecoderReceivedAt)
	if err != nil {
		t.Fatalf("BuildSignalIngress(newerBLine): %v", err)
	}
	if _, err := harness.messages.AppendInbox(context.Background(), sqlite.InboxRecord{
		InboxID:      "startup-newer-processed-b",
		AccountID:    signalDecoderAccountID,
		Generation:   2,
		DedupeKey:    recNewerB.DedupeKey,
		Codec:        SignalJSONRPCCodec,
		CodecVersion: int64(SignalJSONRPCCodecVersion),
		Payload:      recNewerB.Payload,
	}); err != nil {
		t.Fatalf("AppendInbox(startup-newer-processed-b): %v", err)
	}
	if err := harness.messages.MarkInboxProcessed(context.Background(), "startup-newer-processed-b", signalDecoderAccountID); err != nil {
		t.Fatalf("MarkInboxProcessed(startup-newer-processed-b): %v", err)
	}
	olderBSyncLine := []byte(`{"account":"+15552220000","envelope":{"sourceNumber":"+15552220000","timestamp":1700000031000,"syncMessage":{"sentMessage":{"timestamp":1700000031000,"destinationNumber":"+16505550100","message":"B own recovered sync"}}}}`)
	recOlderBSync, _, err := BuildSignalIngress(signalDecoderAccountID, 1, acctB, olderBSyncLine, "", "", signalDecoderReceivedAt)
	if err != nil {
		t.Fatalf("BuildSignalIngress(olderBSyncLine): %v", err)
	}
	if _, err := harness.messages.AppendInbox(context.Background(), sqlite.InboxRecord{
		InboxID:      "startup-unprocessed-older-b",
		AccountID:    signalDecoderAccountID,
		Generation:   1,
		DedupeKey:    recOlderBSync.DedupeKey,
		Codec:        SignalJSONRPCCodec,
		CodecVersion: int64(SignalJSONRPCCodecVersion),
		Payload:      recOlderBSync.Payload,
	}); err != nil {
		t.Fatalf("AppendInbox(startup-unprocessed-older-b): %v", err)
	}
	// Start Worker WITHOUT pinning SetActiveSignalAccount yet (simulating
	// startup drain racing ahead of Signal adapter connection).
	harness.start(t)
	waitSignalCondition(t, "startup recovery worker running", func() bool {
		return harness.worker.Running()
	})
	if err := harness.worker.Sync(context.Background()); err != nil {
		t.Fatalf("Sync(): %v", err)
	}
	bIdent, err := harness.store.GetIdentityByCanonical(signalDecoderAccountID, sqlite.IdentityKind("e164"), acctB)
	if err != nil || !bIdent.IsSelf {
		t.Fatalf("account B lost IsSelf during startup drain: %+v, %v", bIdent, err)
	}
	if aIdent, aErr := harness.store.GetIdentityByCanonical(signalDecoderAccountID, sqlite.IdentityKind("e164"), acctA); aErr == nil && aIdent.IsSelf {
		t.Fatalf("stale account A self-promoted during startup drain: %+v", aIdent)
	}
	bRow, err := harness.messages.GetMessageByRemote(context.Background(), signalDecoderAccountID, conversationID, strconv.FormatInt(targetTS, 10))
	if err != nil || bRow.Body != "From B before restart" || bRow.SenderIdentityID != nil {
		t.Fatalf("B senderless row overwritten during startup drain: %+v, %v", bRow, err)
	}
	wantAFB := strconv.FormatInt(targetTS, 10) + ":" + v2keys.SignalIncomingSourceID(remoteConversationID, acctA, targetTS)
	if aFB, err := harness.messages.GetMessageByRemote(context.Background(), signalDecoderAccountID, conversationID, wantAFB); err != nil || aFB.Body != "Stale A from before restart" {
		t.Fatalf("stale A sync did not route to composite fallback %q: %+v, %v", wantAFB, aFB, err)
	}
	bOwnRow, err := harness.messages.GetMessageByRemote(context.Background(), signalDecoderAccountID, conversationID, strconv.FormatInt(sameAcctTS, 10))
	if err != nil || bOwnRow.Body != "B own recovered sync" {
		t.Fatalf("same-account B startup recovery did not update B's own senderless row: %+v, %v", bOwnRow, err)
	}
	dupBFB := strconv.FormatInt(sameAcctTS, 10) + ":" + v2keys.SignalIncomingSourceID(remoteConversationID, acctB, sameAcctTS)
	if dupB, err := harness.messages.GetMessageByRemote(context.Background(), signalDecoderAccountID, conversationID, dupBFB); err == nil {
		t.Fatalf("same-account B startup recovery created duplicate composite fallback %q: %+v", dupBFB, dupB)
	}
	assertNoActiveReactions(t, harness.reactions, "startup-b-senderless-react-target")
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
	assertSingleActiveReaction(t, harness.reactions, targetMessageID, "🔥", "+15551230000", true)

	// Replaying the same durable echo must converge on the same self row.
	if err := harness.sink.AppendIngress(context.Background(), selfRecord); err != nil {
		t.Fatalf("AppendIngress(sent self replay): %v", err)
	}
	waitSignalCondition(t, "Signal sent self-reaction replay", func() bool {
		snapshot := harness.counters.Snapshot(signalDecoderAccountID)
		return snapshot.Deduped == 1 && snapshot.DecodedEvents == 4
	})
	assertSingleActiveReaction(t, harness.reactions, targetMessageID, "🔥", "+15551230000", true)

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

// TestSignalExplicitACIQuoteClearsRejectedParentHash verifies Round 75 P2-8:
// when a quote names explicit ACI A and a row already exists at A's derived
// remote hash with contradictory durable ACI B, ReplyToRemoteID is cleared
// rather than pointing at the rejected row; when no row exists yet, the
// unresolved ACI hash is preserved for out-of-order parent delivery.
func TestSignalExplicitACIQuoteClearsRejectedParentHash(t *testing.T) {
	h := newSignalWorkerHarness(t, "explicit-aci-rejected-hash.db")
	h.start(t)

	const (
		convID       = "conv-aci-rejected-hash"
		remoteConvID = "signal-group:aci-rejected-hash-group"
		aciA         = "aaaaaaaa-1111-4111-8111-111111111111"
		aciB         = "bbbbbbbb-2222-4222-8222-222222222222"
		senderC      = "+15550003333"
		conflictTS   = int64(1_700_000_500_000)
		absentTS     = int64(1_700_000_510_000)
	)
	seedSignalConversation(t, h.store, convID, remoteConvID)

	// Seed an existing row at ACI A's derived hash that carries contradictory
	// durable ACI B.
	conflictHash := v2keys.SignalIncomingSourceID(remoteConvID, aciA, conflictTS)
	aciBVal := aciB
	if err := h.messages.ImportMessage(context.Background(), sqlite.MessageProjection{
		Message: sqlite.Message{
			MessageID:       "msg-contradictory-aci-b",
			ConversationID:  convID,
			AccountID:       signalDecoderAccountID,
			RemoteMessageID: conflictHash,
			Direction:       sqlite.MessageDirectionIncoming,
			Body:            "actually sent by B",
			SignalAuthorACI: &aciBVal,
			State:           sqlite.MessageStateActive,
			OccurredAtMS:    conflictTS,
		},
	}); err != nil {
		t.Fatalf("ImportMessage(contradictory ACI B): %v", err)
	}

	replyConflictTS := conflictTS + 1_000
	replyConflictLine := mustSignalJSON(t, map[string]any{
		"account": signalSelf,
		"envelope": map[string]any{
			"source":       senderC,
			"sourceNumber": senderC,
			"timestamp":    replyConflictTS,
			"dataMessage": map[string]any{
				"timestamp": replyConflictTS,
				"message":   "quoting rejected parent",
				"groupInfo": map[string]any{"groupId": "aci-rejected-hash-group"},
				"quote": map[string]any{
					"id":         conflictTS,
					"authorUuid": aciA,
					"text":       "from A",
				},
			},
		},
	})
	if err := h.sink.AppendIngress(context.Background(), mustBuildSignalRecord(t, replyConflictLine)); err != nil {
		t.Fatalf("AppendIngress(replyConflict): %v", err)
	}

	replyAbsentTS := absentTS + 1_000
	replyAbsentLine := mustSignalJSON(t, map[string]any{
		"account": signalSelf,
		"envelope": map[string]any{
			"source":       senderC,
			"sourceNumber": senderC,
			"timestamp":    replyAbsentTS,
			"dataMessage": map[string]any{
				"timestamp": replyAbsentTS,
				"message":   "quoting genuinely absent parent",
				"groupInfo": map[string]any{"groupId": "aci-rejected-hash-group"},
				"quote": map[string]any{
					"id":         absentTS,
					"authorUuid": aciA,
					"text":       "absent from A",
				},
			},
		},
	})
	if err := h.sink.AppendIngress(context.Background(), mustBuildSignalRecord(t, replyAbsentLine)); err != nil {
		t.Fatalf("AppendIngress(replyAbsent): %v", err)
	}

	waitSignalCondition(t, "both explicit-ACI quote replies projected", func() bool {
		return countSignalRows(t, h.path, "messages") >= 3
	})

	conflictReplyRID := v2keys.SignalIncomingSourceID(remoteConvID, senderC, replyConflictTS)
	gotConflict, err := h.messages.GetMessageByRemote(context.Background(), signalDecoderAccountID, convID, conflictReplyRID)
	if err != nil {
		t.Fatalf("GetMessageByRemote(conflictReply): %v", err)
	}
	if gotConflict.ReplyToRemoteID != nil {
		t.Fatalf("quote against contradictory durable ACI B kept ReplyToRemoteID=%q, want nil", *gotConflict.ReplyToRemoteID)
	}

	absentReplyRID := v2keys.SignalIncomingSourceID(remoteConvID, senderC, replyAbsentTS)
	gotAbsent, err := h.messages.GetMessageByRemote(context.Background(), signalDecoderAccountID, convID, absentReplyRID)
	if err != nil {
		t.Fatalf("GetMessageByRemote(absentReply): %v", err)
	}
	wantPendingToken := sqlite.FormatSignalPendingACIReply(aciA, absentTS)
	if gotAbsent.ReplyToRemoteID == nil || *gotAbsent.ReplyToRemoteID != wantPendingToken {
		t.Fatalf("quote against genuinely absent parent ReplyToRemoteID=%v, want %q", gotAbsent.ReplyToRemoteID, wantPendingToken)
	}

	// P2-9 (R76): Late contradictory parent arriving at A's hash carrying
	// durable ACI B must NOT match the pending ACI-A reply; a legitimate late
	// parent arriving under a phone-derived hash with durable ACI A MUST match.
	lateContradictoryHash := v2keys.SignalIncomingSourceID(remoteConvID, aciA, absentTS)
	if err := h.messages.ImportMessage(context.Background(), sqlite.MessageProjection{
		Message: sqlite.Message{
			MessageID:       "msg-late-contradictory-b",
			ConversationID:  convID,
			AccountID:       signalDecoderAccountID,
			RemoteMessageID: lateContradictoryHash,
			Direction:       sqlite.MessageDirectionIncoming,
			Body:            "late spoofed by B",
			SignalAuthorACI: &aciBVal,
			State:           sqlite.MessageStateActive,
			OccurredAtMS:    absentTS,
		},
	}); err != nil {
		t.Fatalf("ImportMessage(late contradictory B): %v", err)
	}
	if _, found, err := h.messages.ResolveSignalPendingACIParent(context.Background(), signalDecoderAccountID, convID, aciA, absentTS, ""); err != nil || found {
		t.Fatalf("ResolveSignalPendingACIParent(only contradictory B) = (found=%v, err=%v), want false", found, err)
	}
	aciAVal := aciA
	phoneHashA := v2keys.SignalIncomingSourceID(remoteConvID, "+15557778888", absentTS)
	if err := h.messages.ImportMessage(context.Background(), sqlite.MessageProjection{
		Message: sqlite.Message{
			MessageID:       "msg-late-legit-phone-a",
			ConversationID:  convID,
			AccountID:       signalDecoderAccountID,
			RemoteMessageID: phoneHashA,
			Direction:       sqlite.MessageDirectionIncoming,
			Body:            "late legitimate A via phone hash",
			SignalAuthorACI: &aciAVal,
			State:           sqlite.MessageStateActive,
			OccurredAtMS:    absentTS,
		},
	}); err != nil {
		t.Fatalf("ImportMessage(late legit A): %v", err)
	}
	if parent, found, err := h.messages.ResolveSignalPendingACIParent(context.Background(), signalDecoderAccountID, convID, aciA, absentTS, ""); err != nil || !found || parent.MessageID != "msg-late-legit-phone-a" {
		t.Fatalf("ResolveSignalPendingACIParent(legit A phone hash) = (%+v, found=%v, err=%v), want msg-late-legit-phone-a", parent, found, err)
	}

	// P2-10 (R76): V2 incoming edit carrying a nested validated quote must
	// establish ReplyToRemoteID on an existing unlinked message.
	editTargetTS := absentTS + 5_000
	origNoQuoteLine := mustSignalJSON(t, map[string]any{
		"account": signalSelf,
		"envelope": map[string]any{
			"source":       senderC,
			"sourceNumber": senderC,
			"timestamp":    editTargetTS,
			"dataMessage": map[string]any{
				"timestamp": editTargetTS,
				"message":   "original without quote",
				"groupInfo": map[string]any{"groupId": "aci-rejected-hash-group"},
			},
		},
	})
	if err := h.sink.AppendIngress(context.Background(), mustBuildSignalRecord(t, origNoQuoteLine)); err != nil {
		t.Fatalf("AppendIngress(origNoQuote): %v", err)
	}
	editTargetRID := v2keys.SignalIncomingSourceID(remoteConvID, senderC, editTargetTS)
	waitSignalCondition(t, "original unlinked message projected", func() bool {
		_, gErr := h.messages.GetMessageByRemote(context.Background(), signalDecoderAccountID, convID, editTargetRID)
		return gErr == nil
	})
	editWithQuoteTS := editTargetTS + 1_000
	editWithQuoteLine := mustSignalJSON(t, map[string]any{
		"account": signalSelf,
		"envelope": map[string]any{
			"source":       senderC,
			"sourceNumber": senderC,
			"timestamp":    editWithQuoteTS,
			"editMessage": map[string]any{
				"targetSentTimestamp": editTargetTS,
				"dataMessage": map[string]any{
					"timestamp": editWithQuoteTS,
					"message":   "edited with validated quote",
					"groupInfo": map[string]any{"groupId": "aci-rejected-hash-group"},
					"quote": map[string]any{
						"id":         absentTS,
						"authorUuid": aciA,
						"text":       "late legitimate A via phone hash",
					},
				},
			},
		},
	})
	if err := h.sink.AppendIngress(context.Background(), mustBuildSignalRecord(t, editWithQuoteLine)); err != nil {
		t.Fatalf("AppendIngress(editWithQuote): %v", err)
	}
	waitSignalCondition(t, "edit with nested quote applied", func() bool {
		got, gErr := h.messages.GetMessageByRemote(context.Background(), signalDecoderAccountID, convID, editTargetRID)
		return gErr == nil && got.Body == "edited with validated quote"
	})
	gotEdited, err := h.messages.GetMessageByRemote(context.Background(), signalDecoderAccountID, convID, editTargetRID)
	if err != nil {
		t.Fatalf("GetMessageByRemote(edited): %v", err)
	}
	if gotEdited.ReplyToRemoteID == nil || *gotEdited.ReplyToRemoteID != phoneHashA {
		t.Fatalf("edited message ReplyToRemoteID = %v, want %q", gotEdited.ReplyToRemoteID, phoneHashA)
	}

	// Round 77 P2-1 + P2-6:
	// 1) Phone-only incoming edit quoting its own original sender + timestamp
	//    must NOT establish a self-reply (reply_to_remote_id == remote_message_id).
	// 2) Equal-watermark reply-only edit enrichment must notify worker.Changes().
	selfQuoteTargetTS := editTargetTS + 20_000
	origSelfQuoteLine := mustSignalJSON(t, map[string]any{
		"account": signalSelf,
		"envelope": map[string]any{
			"source":       senderC,
			"sourceNumber": senderC,
			"timestamp":    selfQuoteTargetTS,
			"dataMessage": map[string]any{
				"timestamp": selfQuoteTargetTS,
				"message":   "phone-only original",
				"groupInfo": map[string]any{"groupId": "aci-rejected-hash-group"},
			},
		},
	})
	if err := h.sink.AppendIngress(context.Background(), mustBuildSignalRecord(t, origSelfQuoteLine)); err != nil {
		t.Fatalf("AppendIngress(origSelfQuote): %v", err)
	}
	selfQuoteRID := v2keys.SignalIncomingSourceID(remoteConvID, senderC, selfQuoteTargetTS)
	waitSignalCondition(t, "phone-only original projected", func() bool {
		_, gErr := h.messages.GetMessageByRemote(context.Background(), signalDecoderAccountID, convID, selfQuoteRID)
		return gErr == nil
	})
	selfEditTS := selfQuoteTargetTS + 1_000
	selfEditLine := mustSignalJSON(t, map[string]any{
		"account": signalSelf,
		"envelope": map[string]any{
			"source":       senderC,
			"sourceNumber": senderC,
			"timestamp":    selfEditTS,
			"editMessage": map[string]any{
				"targetSentTimestamp": selfQuoteTargetTS,
				"dataMessage": map[string]any{
					"timestamp": selfEditTS,
					"message":   "edited with self quote",
					"groupInfo": map[string]any{"groupId": "aci-rejected-hash-group"},
					"quote": map[string]any{
						"id":     selfQuoteTargetTS,
						"author": senderC,
						"text":   "phone-only original",
					},
				},
			},
		},
	})
	if err := h.sink.AppendIngress(context.Background(), mustBuildSignalRecord(t, selfEditLine)); err != nil {
		t.Fatalf("AppendIngress(selfEdit): %v", err)
	}
	waitSignalCondition(t, "phone-only self-quote edit applied", func() bool {
		got, gErr := h.messages.GetMessageByRemote(context.Background(), signalDecoderAccountID, convID, selfQuoteRID)
		return gErr == nil && got.Body == "edited with self quote"
	})
	gotSelfEdit, err := h.messages.GetMessageByRemote(context.Background(), signalDecoderAccountID, convID, selfQuoteRID)
	if err != nil {
		t.Fatalf("GetMessageByRemote(selfEdit): %v", err)
	}
	if gotSelfEdit.ReplyToRemoteID != nil {
		t.Fatalf("phone-only edit established self-reply ReplyToRemoteID=%q, want nil", *gotSelfEdit.ReplyToRemoteID)
	}
	// Synchronize prior worker activity and capture the broadcast channel
	// BEFORE appending the replay (Round 78 P2-4) so the test cannot miss its
	// own notification.
	if err := h.worker.Sync(context.Background()); err != nil {
		t.Fatalf("worker.Sync(before incoming enrich): %v", err)
	}
	incomingChanges := h.worker.Changes()
	enrichEditLine := mustSignalJSON(t, map[string]any{
		"account": signalSelf,
		"envelope": map[string]any{
			"source":       senderC,
			"sourceNumber": senderC,
			"timestamp":    selfEditTS + 1,
			"editMessage": map[string]any{
				"targetSentTimestamp": selfQuoteTargetTS,
				"dataMessage": map[string]any{
					"timestamp": selfEditTS,
					"message":   "conflicting replay text ignored",
					"groupInfo": map[string]any{"groupId": "aci-rejected-hash-group"},
					"quote": map[string]any{
						"id":         absentTS,
						"authorUuid": aciA,
						"text":       "late legitimate A via phone hash",
					},
				},
			},
		},
	})
	if err := h.sink.AppendIngress(context.Background(), mustBuildSignalRecord(t, enrichEditLine)); err != nil {
		t.Fatalf("AppendIngress(enrichEdit): %v", err)
	}
	select {
	case <-incomingChanges:
	case <-time.After(3 * time.Second):
		t.Fatalf("equal-watermark reply-only edit enrichment did not notify worker.Changes()")
	}
	gotEnriched, err := h.messages.GetMessageByRemote(context.Background(), signalDecoderAccountID, convID, selfQuoteRID)
	if err != nil {
		t.Fatalf("GetMessageByRemote(enriched): %v", err)
	}
	if gotEnriched.Body != "edited with self quote" || gotEnriched.ReplyToRemoteID == nil || *gotEnriched.ReplyToRemoteID != phoneHashA {
		t.Fatalf("equal-watermark enrichment state = %+v, want body='edited with self quote' reply=%q", gotEnriched, phoneHashA)
	}

	// Synced outgoing equal-watermark reply-only enrichment must also notify worker.Changes().
	selfIdent, selfErr := h.store.GetIdentityByCanonical(signalDecoderAccountID, sqlite.IdentityKind("e164"), signalSelf)
	if errors.Is(selfErr, sqlite.ErrNotFound) {
		selfIdent = sqlite.Identity{
			IdentityID:     "ident-r77-signal-self",
			AccountID:      signalDecoderAccountID,
			Kind:           sqlite.IdentityKind("e164"),
			CanonicalValue: signalSelf,
			RawValue:       signalSelf,
			DisplayName:    "Me",
			IsSelf:         true,
			MetadataJSON:   "{}",
			CreatedAtMS:    signalDecoderReceivedAt.UnixMilli(),
			UpdatedAtMS:    signalDecoderReceivedAt.UnixMilli(),
		}
		if err := h.store.UpsertIdentity(selfIdent); err != nil {
			t.Fatalf("UpsertIdentity(signalSelf): %v", err)
		}
		selfIdent, selfErr = h.store.GetIdentityByCanonical(signalDecoderAccountID, sqlite.IdentityKind("e164"), signalSelf)
	}
	if selfErr != nil {
		t.Fatalf("GetIdentityByCanonical(signalSelf): %v", selfErr)
	}
	selfIdentID := selfIdent.IdentityID
	sentOrigTS := selfQuoteTargetTS + 30_000
	sentOrigRID := strconv.FormatInt(sentOrigTS, 10)
	if err := h.messages.ImportMessage(context.Background(), sqlite.MessageProjection{
		Message: sqlite.Message{
			MessageID:        "msg-r77-sent-orig",
			ConversationID:   convID,
			AccountID:        signalDecoderAccountID,
			RemoteMessageID:  sentOrigRID,
			SenderIdentityID: &selfIdentID,
			Direction:        sqlite.MessageDirectionOutgoing,
			Body:             "outgoing original",
			State:            sqlite.MessageStateActive,
			OccurredAtMS:     sentOrigTS,
		},
	}); err != nil {
		t.Fatalf("ImportMessage(sentOrig): %v", err)
	}
	sentEditTS := sentOrigTS + 1_000
	sentEdit1 := mustSignalJSON(t, map[string]any{
		"account": signalSelf,
		"envelope": map[string]any{
			"source":       signalSelf,
			"sourceNumber": signalSelf,
			"timestamp":    sentEditTS,
			"syncMessage": map[string]any{
				"sentMessage": map[string]any{
					"timestamp": sentEditTS,
					"groupInfo": map[string]any{"groupId": "aci-rejected-hash-group"},
					"editMessage": map[string]any{
						"targetSentTimestamp": sentOrigTS,
						"dataMessage": map[string]any{
							"timestamp": sentEditTS,
							"message":   "synced outgoing edit v1",
							"groupInfo": map[string]any{"groupId": "aci-rejected-hash-group"},
						},
					},
				},
			},
		},
	})
	if err := h.sink.AppendIngress(context.Background(), mustBuildSignalRecord(t, sentEdit1)); err != nil {
		t.Fatalf("AppendIngress(sentEdit1): %v", err)
	}
	waitSignalCondition(t, "synced outgoing edit v1 applied", func() bool {
		got, gErr := h.messages.GetMessageByRemote(context.Background(), signalDecoderAccountID, convID, sentOrigRID)
		return gErr == nil && got.Body == "synced outgoing edit v1"
	})
	if err := h.worker.Sync(context.Background()); err != nil {
		t.Fatalf("worker.Sync(before outgoing enrich): %v", err)
	}
	outgoingChanges := h.worker.Changes()
	sentEdit2 := mustSignalJSON(t, map[string]any{
		"account": signalSelf,
		"envelope": map[string]any{
			"source":       signalSelf,
			"sourceNumber": signalSelf,
			"timestamp":    sentEditTS + 1,
			"syncMessage": map[string]any{
				"sentMessage": map[string]any{
					"timestamp": sentEditTS + 1,
					"groupInfo": map[string]any{"groupId": "aci-rejected-hash-group"},
					"editMessage": map[string]any{
						"targetSentTimestamp": sentOrigTS,
						"dataMessage": map[string]any{
							"timestamp": sentEditTS,
							"message":   "conflicting synced replay ignored",
							"groupInfo": map[string]any{"groupId": "aci-rejected-hash-group"},
							"quote": map[string]any{
								"id":         absentTS,
								"authorUuid": aciA,
								"text":       "late legitimate A via phone hash",
							},
						},
					},
				},
			},
		},
	})
	if err := h.sink.AppendIngress(context.Background(), mustBuildSignalRecord(t, sentEdit2)); err != nil {
		t.Fatalf("AppendIngress(sentEdit2): %v", err)
	}
	select {
	case <-outgoingChanges:
	case <-time.After(3 * time.Second):
		t.Fatalf("synced outgoing equal-watermark reply-only enrichment did not notify worker.Changes()")
	}
	gotSentEnriched, err := h.messages.GetMessageByRemote(context.Background(), signalDecoderAccountID, convID, sentOrigRID)
	if err != nil {
		t.Fatalf("GetMessageByRemote(sentEnriched): %v", err)
	}
	if gotSentEnriched.Body != "synced outgoing edit v1" || gotSentEnriched.ReplyToRemoteID == nil || *gotSentEnriched.ReplyToRemoteID != phoneHashA {
		t.Fatalf("synced outgoing enrichment state = %+v, want body='synced outgoing edit v1' reply=%q", gotSentEnriched, phoneHashA)
	}
}

func TestSignalImmediateQuoteRequiresUniqueSelfClassForSenderlessRows(t *testing.T) {
	h := newSignalWorkerHarness(t, "r80-p21-unique-self-class.sqlite")
	ctx := context.Background()

	const (
		groupID      = "r80-p21-multi-self-group"
		remoteConvID = "signal-group:" + groupID
		aciA         = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
		aciB         = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
		otherAcct    = "+15550007777"
		peerPhone    = "+15550008888"
		peerACI      = "cccccccc-cccc-4ccc-8ccc-cccccccccccc"
	)
	nowMS := signalDecoderReceivedAt.UnixMilli()
	convID := v2keys.DeriveID("conversation", signalDecoderAccountID, remoteConvID)
	if err := h.store.UpsertConversation(sqlite.Conversation{
		ConversationID:       convID,
		AccountID:            signalDecoderAccountID,
		RemoteConversationID: remoteConvID,
		Kind:                 sqlite.ConversationKindGroup,
		Title:                "R80 P2-1 Multi Self",
		NotificationMode:     sqlite.NotificationModeAll,
		MetadataJSON:         "{}",
		CreatedAtMS:          nowMS,
		UpdatedAtMS:          nowMS,
	}); err != nil {
		t.Fatalf("UpsertConversation(): %v", err)
	}
	// Seed two unrelated active self ACIs A and B (no alias linking them).
	for _, ident := range []sqlite.Identity{
		{
			IdentityID:     "ident-r80-p21-a",
			AccountID:      signalDecoderAccountID,
			Kind:           sqlite.IdentityKind("signal_aci"),
			CanonicalValue: aciA,
			RawValue:       aciA,
			DisplayName:    "Self A",
			IsSelf:         true,
			MetadataJSON:   "{}",
			CreatedAtMS:    nowMS,
			UpdatedAtMS:    nowMS,
		},
		{
			IdentityID:     "ident-r80-p21-b",
			AccountID:      signalDecoderAccountID,
			Kind:           sqlite.IdentityKind("signal_aci"),
			CanonicalValue: aciB,
			RawValue:       aciB,
			DisplayName:    "Self B",
			IsSelf:         true,
			MetadataJSON:   "{}",
			CreatedAtMS:    nowMS,
			UpdatedAtMS:    nowMS,
		},
	} {
		if err := h.store.UpsertIdentity(ident); err != nil {
			t.Fatalf("UpsertIdentity(%s): %v", ident.IdentityID, err)
		}
	}

	// Seed (1) a senderless outgoing numeric row with an edit timestamp, and
	// (2) a senderless outgoing composite row affirmatively hashed for A.
	const numTS = int64(1_700_000_100_000)
	numEditTS := numTS + 1_000
	const compTS = int64(1_700_000_200_000)
	compRemoteA := strconv.FormatInt(compTS, 10) + ":" + v2keys.SignalIncomingSourceID(remoteConvID, aciA, compTS)
	if err := h.messages.ImportMessage(ctx, sqlite.MessageProjection{
		Message: sqlite.Message{
			MessageID:          "msg-r80-p21-num",
			ConversationID:     convID,
			AccountID:          signalDecoderAccountID,
			RemoteMessageID:    strconv.FormatInt(numTS, 10),
			Direction:          sqlite.MessageDirectionOutgoing,
			Body:               "senderless numeric",
			State:              sqlite.MessageStateEdited,
			SignalLastEditAtMS: &numEditTS,
			OccurredAtMS:       numTS,
		},
		SignalEditTimesMS: []int64{numEditTS},
	}); err != nil {
		t.Fatalf("ImportMessage(senderless numeric): %v", err)
	}
	if err := h.messages.ImportMessage(ctx, sqlite.MessageProjection{
		Message: sqlite.Message{
			MessageID:       "msg-r80-p21-comp-a",
			ConversationID:  convID,
			AccountID:       signalDecoderAccountID,
			RemoteMessageID: compRemoteA,
			Direction:       sqlite.MessageDirectionOutgoing,
			Body:            "senderless composite A",
			State:           sqlite.MessageStateActive,
			OccurredAtMS:    compTS,
		},
	}); err != nil {
		t.Fatalf("ImportMessage(senderless composite A): %v", err)
	}

	// Append explicit-ACI quote frames from another account BEFORE starting the
	// worker so they drain as unpinned startup recovery (where
	// canReconcileSignalSelf preserves the existing multi-self roster).
	appendQuote := func(msgTS, quoteTS int64, quoteACI, body string) string {
		t.Helper()
		line := mustSignalJSON(t, map[string]any{
			"account": otherAcct,
			"envelope": map[string]any{
				"source":       peerPhone,
				"sourceNumber": peerPhone,
				"sourceUuid":   peerACI,
				"timestamp":    msgTS,
				"dataMessage": map[string]any{
					"timestamp": msgTS,
					"message":   body,
					"groupInfo": map[string]any{"groupId": groupID},
					"quote": map[string]any{
						"id":         quoteTS,
						"authorUuid": quoteACI,
						"text":       "quoted",
					},
				},
			},
		})
		if err := h.sink.AppendIngress(ctx, mustBuildSignalRecord(t, line)); err != nil {
			t.Fatalf("AppendIngress(%s): %v", body, err)
		}
		return v2keys.SignalIncomingSourceID(remoteConvID, peerPhone, msgTS)
	}

	ridNumA := appendQuote(numTS+5_000, numTS, aciA, "quote num A")
	ridNumB := appendQuote(numTS+6_000, numTS, aciB, "quote num B")
	ridEditA := appendQuote(numTS+7_000, numEditTS, aciA, "quote edit A")
	ridCompA := appendQuote(compTS+5_000, compTS, aciA, "quote comp A")
	ridCompB := appendQuote(compTS+6_000, compTS, aciB, "quote comp B")

	h.start(t)
	waitSignalCondition(t, "startup recovery quote frames projected", func() bool {
		_, gErr := h.messages.GetMessageByRemote(ctx, signalDecoderAccountID, convID, ridCompB)
		return gErr == nil
	})
	if err := h.worker.Sync(ctx); err != nil {
		t.Fatalf("worker.Sync(): %v", err)
	}

	mustGet := func(rid, label string) sqlite.Message {
		t.Helper()
		got, err := h.messages.GetMessageByRemote(ctx, signalDecoderAccountID, convID, rid)
		if err != nil {
			t.Fatalf("GetMessageByRemote(%s): %v", label, err)
		}
		return got
	}

	// Unproven senderless numeric & its edit must NOT resolve to either A or B.
	gotNumA := mustGet(ridNumA, "quote num A")
	wantNumA := sqlite.FormatSignalPendingACIReply(aciA, numTS)
	if gotNumA.ReplyToRemoteID == nil || *gotNumA.ReplyToRemoteID != wantNumA {
		t.Fatalf("quote senderless numeric as A = %v, want pending %q", gotNumA.ReplyToRemoteID, wantNumA)
	}
	gotNumB := mustGet(ridNumB, "quote num B")
	wantNumB := sqlite.FormatSignalPendingACIReply(aciB, numTS)
	if gotNumB.ReplyToRemoteID == nil || *gotNumB.ReplyToRemoteID != wantNumB {
		t.Fatalf("quote senderless numeric as B = %v, want pending %q", gotNumB.ReplyToRemoteID, wantNumB)
	}
	gotEditA := mustGet(ridEditA, "quote edit A")
	wantEditA := sqlite.FormatSignalPendingACIReply(aciA, numEditTS)
	if gotEditA.ReplyToRemoteID == nil || *gotEditA.ReplyToRemoteID != wantEditA {
		t.Fatalf("quote senderless numeric edit as A = %v, want pending %q", gotEditA.ReplyToRemoteID, wantEditA)
	}

	// Affirmative composite hash for A must still resolve for A, and NOT for B.
	gotCompA := mustGet(ridCompA, "quote comp A")
	if gotCompA.ReplyToRemoteID == nil || *gotCompA.ReplyToRemoteID != compRemoteA {
		t.Fatalf("quote verified composite A = %v, want %q", gotCompA.ReplyToRemoteID, compRemoteA)
	}
	gotCompB := mustGet(ridCompB, "quote comp B")
	wantCompB := sqlite.FormatSignalPendingACIReply(aciB, compTS)
	if gotCompB.ReplyToRemoteID == nil || *gotCompB.ReplyToRemoteID != wantCompB {
		t.Fatalf("quote A's composite as B = %v, want pending %q", gotCompB.ReplyToRemoteID, wantCompB)
	}
}

func TestSignalConflictingAliasesAndOutOfOrderSelfACIQuote(t *testing.T) {
	h := newSignalWorkerHarness(t, "r81-p11-p23.sqlite")
	ctx := context.Background()

	const (
		groupID      = "r81-p11-p23-group"
		remoteConvID = "signal-group:" + groupID
		aciA         = "dddddddd-1111-4111-8111-111111111111"
		aciB         = "eeeeeeee-2222-4222-8222-222222222222"
		peerPhone    = "+15550009111"
		peerACI      = "ffffffff-3333-4333-8333-333333333333"
	)
	nowMS := signalDecoderReceivedAt.UnixMilli()
	convID := v2keys.DeriveID("conversation", signalDecoderAccountID, remoteConvID)
	if err := h.store.UpsertConversation(sqlite.Conversation{
		ConversationID:       convID,
		AccountID:            signalDecoderAccountID,
		RemoteConversationID: remoteConvID,
		Kind:                 sqlite.ConversationKindGroup,
		Title:                "R81 Group",
		NotificationMode:     sqlite.NotificationModeAll,
		MetadataJSON:         "{}",
		CreatedAtMS:          nowMS,
		UpdatedAtMS:          nowMS,
	}); err != nil {
		t.Fatalf("UpsertConversation(): %v", err)
	}
	// Round 81 P1-1: Sole active self phone P has conflicting signal_aliases=[A, B].
	if err := h.store.UpsertIdentity(sqlite.Identity{
		IdentityID:     "ident-r81-p-conflict",
		AccountID:      signalDecoderAccountID,
		Kind:           sqlite.IdentityKind("e164"),
		CanonicalValue: signalSelf,
		RawValue:       signalSelf,
		DisplayName:    "Self P",
		IsSelf:         true,
		MetadataJSON:   fmt.Sprintf(`{"signal_aliases":[%q,%q]}`, aciA, aciB),
		CreatedAtMS:    nowMS,
		UpdatedAtMS:    nowMS,
	}); err != nil {
		t.Fatalf("UpsertIdentity(Self P): %v", err)
	}
	// Insert senderless outgoing composite hashed with B.
	const syncTS = int64(1_700_000_300_000)
	compB := strconv.FormatInt(syncTS, 10) + ":" + v2keys.SignalIncomingSourceID(remoteConvID, aciB, syncTS)
	if err := h.messages.ImportMessage(ctx, sqlite.MessageProjection{
		Message: sqlite.Message{
			MessageID:       "msg-r81-comp-b",
			ConversationID:  convID,
			AccountID:       signalDecoderAccountID,
			RemoteMessageID: compB,
			Direction:       sqlite.MessageDirectionOutgoing,
			Body:            "B original composite body",
			State:           sqlite.MessageStateActive,
			OccurredAtMS:    syncTS,
		},
	}); err != nil {
		t.Fatalf("ImportMessage(comp B): %v", err)
	}

	h.start(t)
	syncLine := mustSignalJSON(t, map[string]any{
		"account": signalSelf,
		"envelope": map[string]any{
			"source":       signalSelf,
			"sourceNumber": signalSelf,
			"timestamp":    syncTS,
			"syncMessage": map[string]any{
				"sentMessage": map[string]any{
					"timestamp": syncTS,
					"message":   "P synced message body",
					"groupInfo": map[string]any{"groupId": groupID},
				},
			},
		},
	})
	if err := h.sink.AppendIngress(ctx, mustBuildSignalRecord(t, syncLine)); err != nil {
		t.Fatalf("AppendIngress(P sync): %v", err)
	}
	waitSignalCondition(t, "P synced message projected at numeric ID", func() bool {
		got, gErr := h.messages.GetMessageByRemote(ctx, signalDecoderAccountID, convID, strconv.FormatInt(syncTS, 10))
		return gErr == nil && got.Body == "P synced message body"
	})
	gotCompB, err := h.messages.GetMessage(ctx, "msg-r81-comp-b")
	if err != nil || gotCompB.Body != "B original composite body" || gotCompB.SenderIdentityID != nil {
		t.Fatalf("R81 P1-1 B composite overwritten: (%+v, %v), want untouched body and nil sender", gotCompB, err)
	}

	// Round 81 P2-3: Out-of-order group reply quoting {authorNumber: P, authorUuid: A, id: T}
	// before the outgoing parent arrives must preserve signal-pending-aci:A:T.
	const missingParentTS = int64(1_700_000_400_000)
	replyTS := missingParentTS + 5_000
	quoteLine := mustSignalJSON(t, map[string]any{
		"account": signalSelf,
		"envelope": map[string]any{
			"source":       peerPhone,
			"sourceNumber": peerPhone,
			"sourceUuid":   peerACI,
			"timestamp":    replyTS,
			"dataMessage": map[string]any{
				"timestamp": replyTS,
				"message":   "out of order self quote",
				"groupInfo": map[string]any{"groupId": groupID},
				"quote": map[string]any{
					"id":           missingParentTS,
					"authorNumber": signalSelf,
					"authorUuid":   aciA,
					"text":         "future self parent",
				},
			},
		},
	})
	if err := h.sink.AppendIngress(ctx, mustBuildSignalRecord(t, quoteLine)); err != nil {
		t.Fatalf("AppendIngress(out-of-order quote): %v", err)
	}
	quoteRID := v2keys.SignalIncomingSourceID(remoteConvID, peerPhone, replyTS)
	waitSignalCondition(t, "out-of-order self quote projected", func() bool {
		_, gErr := h.messages.GetMessageByRemote(ctx, signalDecoderAccountID, convID, quoteRID)
		return gErr == nil
	})
	gotQuote, err := h.messages.GetMessageByRemote(ctx, signalDecoderAccountID, convID, quoteRID)
	if err != nil {
		t.Fatalf("GetMessageByRemote(quote): %v", err)
	}
	wantPending := sqlite.FormatSignalPendingACIReply(aciA, missingParentTS)
	if gotQuote.ReplyToRemoteID == nil || *gotQuote.ReplyToRemoteID != wantPending {
		t.Fatalf("R81 P2-3 out-of-order self quote ReplyToRemoteID = %v, want %q", gotQuote.ReplyToRemoteID, wantPending)
	}
}
