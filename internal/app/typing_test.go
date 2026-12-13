package app

import "testing"

func TestEmitTypingStatePrefersMediaCallbackAndFallsBack(t *testing.T) {
	a := &App{}
	var gotLegacy bool
	a.OnTypingChange = func(conversationID, senderName, senderNumber string, typing bool) {
		gotLegacy = true
		if conversationID != "conv-1" || senderName != "Alice" || senderNumber != "+15551234567" || !typing {
			t.Fatalf("unexpected legacy args: %q %q %q %v", conversationID, senderName, senderNumber, typing)
		}
	}
	a.emitTypingState("conv-1", "Alice", "+15551234567", true, "audio")
	if !gotLegacy {
		t.Fatal("expected fallback to OnTypingChange")
	}

	gotLegacy = false
	var gotStateMedia string
	a.OnTypingState = func(conversationID, senderName, senderNumber string, typing bool, media string) {
		gotStateMedia = media
	}
	a.emitTypingState("whatsapp:123@s.whatsapp.net", "Bob", "+15550001111", true, "audio")
	if gotStateMedia != "audio" {
		t.Fatalf("OnTypingState media = %q, want audio", gotStateMedia)
	}
	if gotLegacy {
		t.Fatal("OnTypingChange should not fire when OnTypingState is set")
	}
}
