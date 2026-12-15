package bridge

import "strings"

// ReadReceiptCandidate records one live incoming message eligible for an
// outbound read receipt, pinned to the transport client that received it.
type ReadReceiptCandidate struct {
	Platform             string
	RemoteConversationID string
	RemoteMessageID      string
	SenderID             string
	TimestampMS          int64
	Client               any
}

// GoogleConversationBoundary records a Google Messages conversation snapshot
// used to establish or invalidate a phone-confirmed read boundary.
type GoogleConversationBoundary struct {
	Client               any
	RemoteConversationID string
	Unread               bool
	LatestMessageID      string
	LastMessageTS        int64
	GapSeq               uint64
}

// GoogleLiveMessageCandidate records one live incoming Google Messages
// message received on a connected transport client.
type GoogleLiveMessageCandidate struct {
	Client               any
	RemoteConversationID string
	RemoteMessageID      string
	TimestampMS          int64
	PendingMedia         bool
}

// GoogleConversationGap records an incoming message or history fetch that
// could not join a conversation's live contiguous chain.
type GoogleConversationGap struct {
	Client               any
	RemoteConversationID string
	RemoteMessageID      string
	TimestampMS          int64
	Reason               string
	FromHistory          bool
}

// GoogleReadCursorObserver tracks phone-confirmed Google Messages read
// boundaries and contiguous live incoming messages per connection generation.
type GoogleReadCursorObserver interface {
	GapSeq() uint64
	ObserveClientReady(client any, conversations []GoogleConversationBoundary)
	ObserveConversationSnapshot(snapshot GoogleConversationBoundary)
	ObserveLiveMessage(msg GoogleLiveMessageCandidate)
	ObservePendingMediaResolved(client any, remoteConversationID, remoteMessageID string)
	ObserveConversationGap(gap GoogleConversationGap)
	ObserveRealtimeGap(client any, reason string)
}

var readReceiptPlaceholderBodies = map[string]struct{}{
	"[photo]":                         {},
	"[video]":                         {},
	"[gif]":                           {},
	"[audio]":                         {},
	"[voice note]":                    {},
	"[sticker]":                       {},
	"[sticker pack]":                  {},
	"[attachment]":                    {},
	"[document]":                      {},
	"[media]":                         {},
	"[contact]":                       {},
	"[payment]":                       {},
	"[poll]":                          {},
	"[poll vote]":                     {},
	"[poll closed]":                   {},
	"[deleted message]":               {},
	"[deleted by admin]":              {},
	"[pinned message]":                {},
	"[unpinned message]":              {},
	"[group updated]":                 {},
	"[story reply]":                   {},
	"[disappearing messages updated]": {},
	"[view-once message]":             {},
	"[link preview]":                  {},
	"[album]":                         {},
	"[location]":                      {},
	"[live location]":                 {},
	"[event]":                         {},
	"[event invite]":                  {},
	"[group invite]":                  {},
	"[video call]":                    {},
	"[voice call]":                    {},
	"[comment]":                       {},
	"[interactive message]":           {},
	"[interactive response]":          {},
	"[buttons message]":               {},
	"[buttons response]":              {},
	"[list message]":                  {},
	"[list response]":                 {},
	"[template message]":              {},
	"[template reply]":                {},
	"[structured message]":            {},
	"[kept message]":                  {},
	"[product]":                       {},
	"[order]":                         {},
	"[invoice]":                       {},
	"[phone number request]":          {},
	"[newsletter admin invite]":       {},
	"[scheduled call]":                {},
	"[scheduled call update]":         {},
	"[unsupported message]":           {},
	"[unsupported signal message]":    {},
}

var readReceiptPlaceholderPrefixes = []string{
	"[sticker pack:",
	"[location:",
	"[poll:",
	"[event:",
	"[event canceled:",
	"[group invite:",
	"[newsletter admin invite:",
	"[scheduled call:",
}

// IsReadReceiptPlaceholderBody reports whether body is empty or one of the
// synthetic placeholder markers used when a message has no visible text/caption.
func IsReadReceiptPlaceholderBody(body string) bool {
	lower := strings.ToLower(strings.TrimSpace(body))
	if lower == "" {
		return true
	}
	if _, ok := readReceiptPlaceholderBodies[lower]; ok {
		return true
	}
	for _, prefix := range readReceiptPlaceholderPrefixes {
		if strings.HasPrefix(lower, prefix) && strings.HasSuffix(lower, "]") {
			return true
		}
	}
	return false
}
