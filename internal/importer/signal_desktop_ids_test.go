package importer

import "testing"

// The live Signal bridge finds a message of mine from this import by its ID.
// TestSignalImportedMessageIDOfMine in internal/signallive pins the same ID.
func TestSignalDesktopIDOfMyMessage(t *testing.T) {
	const want = "signal:local:ff9f0accc4bd325d662c082170f55eea5c1f550d"
	id, source := signalDesktopMessageIDs("signal:+15551234567", "+15551230000", 1700000000123, "[Photo]", true)
	if id != want || "signal:"+source != want {
		t.Fatalf("IDs = %q, %q; want %q", id, source, want)
	}
}
