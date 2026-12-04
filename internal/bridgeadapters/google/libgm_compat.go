package google

import (
	"context"

	"go.mau.fi/mautrix-gmessages/pkg/libgm"
)

// gmTransport adapts *libgm.Client to transportClient. Upstream libgm keeps
// notifyDittoActivity private, so Probe performs a request-ID-correlated
// IsBugleDefault phone round trip instead.
type gmTransport struct{ *libgm.Client }

// Probe verifies relay and phone reachability with an IsBugleDefault round
// trip. Any decoded response (including Success == false) proves reachability.
// Underlying RPC errors (including HTTP 401) are returned intact so run.Probe's
// classifier can trigger credential repair, and ctx cancellation cancels the
// in-flight RPC and waiter. It intentionally does not precheck IsConnected(),
// because libgm briefly clears longPollingConn while reopening the stream; if
// the poll reopens within ctx's window, the response still completes normally.
func (c gmTransport) Probe(ctx context.Context) error {
	return c.ProbeWithRelayHook(ctx, nil)
}

func (c gmTransport) ProbeWithRelayHook(ctx context.Context, onRelayAccepted func()) error {
	if c.Client == nil {
		return libgm.ErrClientIsNil
	}
	if onRelayAccepted != nil {
		ctx = libgm.WithRelayAcceptedHook(ctx, onRelayAccepted)
	}
	_, err := c.Client.IsBugleDefault(ctx)
	return err
}
