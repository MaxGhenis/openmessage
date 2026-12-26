package bridge

import "strings"

// SendRecipientsUnclear is the reason shown for a refused send whose chat may
// no longer hold the people it was written to.
const SendRecipientsUnclear = "Not sent. The app couldn't confirm this chat still has the same people. Check who is in it, then write it again."

// DescribeSendFailure turns why a text or media send was refused into words
// for the person who wrote it, and says whether sending the same message again
// is safe and could work. A failure not listed here gets no retry. detail can
// hold raw transport errors, so it is only inspected, never shown.
func DescribeSendFailure(bridgeKey, class, code, detail string) (words string, retry bool) {
	platform := map[string]string{
		"google_messages": "Google Messages",
		"google":          "Google Messages",
		"whatsmeow":       "WhatsApp",
		"signal_cli":      "Signal",
	}[bridgeKey]
	google, whatsApp := platform == "Google Messages", platform == "WhatsApp"
	fromSend := platform != "" && (code == "send_text" || code == "send_media")

	switch FailureClass(class) {
	case FailureRecipientMismatch:
		return SendRecipientsUnclear, false
	case FailureReauthRequired, FailureUnpaired, FailureUpgradeRequired:
		// The Google adapter now leaves a sign-in error from the send call
		// itself uncertain. Rows refused before it did can be of messages that
		// went out.
		if google && strings.Contains(detail, ": send Google ") {
			return "This may have been sent. Check your phone.", false
		}
		// WhatsApp's library returns these errors only before it sends.
		if fromSend {
			return "Not sent. The app was signed out of " + platform + ". Reconnect it, then retry.", true
		}
	case FailureUnsupported:
		switch {
		case google && fromSend:
			// Only a chat whose lookup the phone keeps leaving unanswered, or
			// keeps answering without data.
			return "Not sent. Your phone didn't answer for this chat.", true
		case whatsApp && code == "send_media", code == "media_send_unsupported":
			return "Not sent. This file can't be sent here.", false
		case code == "reply_target_unreconciled":
			return "Not sent. The app couldn't find the message you replied to. Write it again without the reply.", false
		}
	case FailureMisconfigured:
		switch {
		case whatsApp && code == "send_media" && strings.Contains(detail, "(ffmpeg) unavailable"):
			return "Not sent. The app needs ffmpeg to convert this file. Install it, then retry.", true
		case code == "blob_missing":
			return "Not sent. The app no longer has this file. Attach it again.", false
		}
	}
	return "Not sent.", false
}
