package bridge

import "testing"

// A caption's request ID maps back to its media send's, and nothing else
// does: not a plain request ID, and not the suffix with no parent before it.
func TestCaptionParentRequestID(t *testing.T) {
	for _, tc := range []struct {
		id     string
		parent string
		ok     bool
	}{
		{id: "media-request-id" + CaptionRequestIDSuffix, parent: "media-request-id", ok: true},
		{id: "media-request-id:caption", parent: "media-request-id", ok: true},
		{id: "media-request-id"},
		{id: "media-request-id:caption:x"},
		{id: CaptionRequestIDSuffix},
		{id: " \t" + CaptionRequestIDSuffix},
		{id: ""},
	} {
		parent, ok := CaptionParentRequestID(tc.id)
		if ok != tc.ok || (ok && parent != tc.parent) {
			t.Errorf("CaptionParentRequestID(%q) = %q, %v; want %q, %v", tc.id, parent, ok, tc.parent, tc.ok)
		}
	}
}
