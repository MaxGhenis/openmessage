package bridge

import "testing"

func TestDescribeSendFailure(t *testing.T) {
	const (
		google, whatsApp, signal = "google_messages", "whatsmeow", "signal_cli"

		unanswered  = "Not sent. Your phone didn't answer for this chat."
		ffmpeg      = "Not sent. The app needs ffmpeg to convert this file. Install it, then retry."
		cannotSend  = "Not sent. This file can't be sent here."
		noFile      = "Not sent. The app no longer has this file. Attach it again."
		noReply     = "Not sent. The app couldn't find the message you replied to. Write it again without the reply."
		maybeSent   = "This may have been sent. Check your phone."
		unexplained = "Not sent."
	)
	signedOut := func(platform string) string {
		return "Not sent. The app was signed out of " + platform + ". Reconnect it, then retry."
	}
	for _, test := range []struct {
		bridgeKey, class, code, detail string
		words                          string
		retry                          bool
	}{
		{google, "recipient_mismatch", "google_roster_changed", "", SendRecipientsUnclear, false},
		{google, "recipient_mismatch", "google_missing_peer_roster", "", SendRecipientsUnclear, false},
		{google, "recipient_mismatch", "send_text", "", SendRecipientsUnclear, false},
		{signal, "recipient_mismatch", "displaced_remote_conversation", "", SendRecipientsUnclear, false},

		{google, "unsupported", "send_text", "", unanswered, true},
		{google, "unsupported", "send_media", "", unanswered, true},
		{"google", "unsupported", "send_text", "", unanswered, true},
		{signal, "unsupported", "send_text", "", unexplained, false},
		{google, "unsupported", "send_reaction", "", unexplained, false},

		{google, "upgrade_required", "send_text", "send_text: upgrade_required: get Google conversation: HTTP 401", signedOut("Google Messages"), true},
		{google, "upgrade_required", "send_media", "send_media: upgrade_required: upload Google media: HTTP 401", signedOut("Google Messages"), true},
		{google, "upgrade_required", "send_text", "send_text: upgrade_required: send Google text: HTTP 401", maybeSent, false},
		{google, "reauth_required", "send_media", "send_media: reauth_required: send Google media: no auth token", maybeSent, false},
		{google, "upgrade_required", "send_media", "send_media: upgrade_required: send Google media caption: HTTP 401", maybeSent, false},
		{whatsApp, "reauth_required", "send_text", "", signedOut("WhatsApp"), true},
		{signal, "unpaired", "send_media", "", signedOut("Signal"), true},
		{whatsApp, "reauth_required", "operation", "", unexplained, false},
		{"other", "reauth_required", "send_text", "", unexplained, false},

		{whatsApp, "misconfigured", "send_media", "send_media: misconfigured: WhatsApp GIF transcoder (ffmpeg) unavailable: not found", ffmpeg, true},
		{whatsApp, "misconfigured", "send_media", "send_media: misconfigured: something else", unexplained, false},
		{whatsApp, "misconfigured", "send_text", "", unexplained, false},
		{google, "misconfigured", "send_media", "", unexplained, false},
		{whatsApp, "unsupported", "send_media", "", cannotSend, false},
		{google, "unsupported", "media_send_unsupported", "", cannotSend, false},
		{google, "misconfigured", "blob_missing", "", noFile, false},
		{whatsApp, "unsupported", "reply_target_unreconciled", "", noReply, false},

		{google, "", "", "", unexplained, false},
		{google, "a_new_class", "send_text", "", unexplained, false},
		{whatsApp, "unsupported", "a_new_code", "", unexplained, false},
	} {
		words, retry := DescribeSendFailure(test.bridgeKey, test.class, test.code, test.detail)
		if words != test.words || retry != test.retry {
			t.Errorf("DescribeSendFailure(%q, %q, %q, %q) = %q, %t, want %q, %t",
				test.bridgeKey, test.class, test.code, test.detail, words, retry, test.words, test.retry)
		}
	}
}
