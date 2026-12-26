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

type GoogleReadMessage struct {
	ID          string
	TimestampUS int64
	FromMe      bool
	System      bool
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
