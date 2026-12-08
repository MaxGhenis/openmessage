package messaging

import (
	"testing"
	"time"

	"github.com/maxghenis/openmessage/internal/client"
)

// NewGMClient configures libgm's per-request phone wait timeout to
// client.RequestTimeout (35 s), and the Google send/read adapter enforces
// client.WholeCallTimeout (45 s) over the entire lookup or read RPC (HTTP relay
// POST plus phone wait). Both must stay strictly inside the dispatcher's
// defaultTransportCallTimeout (60 s) with margin so:
//   - normal silent-phone calls hit libgm.ErrPhoneNotResponding at 35 s;
//   - slow relay POST + silent phone still finishes at 45 s (< 60 s),
//     preserving DispatchNotCalled on lookups and DispatchUncertain +
//     phoneSilence on MarkRead/sends before the dispatcher abandons the call.
func TestLibgmGivesUpBeforeTheTransportBound(t *testing.T) {
	const margin = 10 * time.Second
	if client.RequestTimeout <= 0 || client.RequestTimeout >= client.WholeCallTimeout {
		t.Fatalf("client.RequestTimeout (%s) must be positive and strictly less than client.WholeCallTimeout (%s)",
			client.RequestTimeout, client.WholeCallTimeout)
	}
	if client.WholeCallTimeout+margin > defaultTransportCallTimeout {
		t.Fatalf("client.WholeCallTimeout (%s) must leave at least %s inside the %s transport bound",
			client.WholeCallTimeout, margin, defaultTransportCallTimeout)
	}
}
