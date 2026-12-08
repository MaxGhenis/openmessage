package bridge

import (
	"context"
	"time"
)

type transportDeadlineKey struct{}

// WithTransportTimeout records the dispatcher's effective call deadline on ctx
// without installing a wall-clock cancel timer on ctx itself, so dispatchers
// with injectable clocks retain timer control while multi-step adapters (such
// as SendMedia) can reserve tail budget for the final send RPC.
func WithTransportTimeout(ctx context.Context, timeout time.Duration) context.Context {
	if ctx == nil || timeout <= 0 {
		return ctx
	}
	deadline := time.Now().Add(timeout)
	if existing, ok := TransportDeadline(ctx); ok && existing.Before(deadline) {
		return ctx
	}
	return context.WithValue(ctx, transportDeadlineKey{}, deadline)
}

// TransportDeadline returns the earliest effective deadline for ctx, checking
// both ctx.Deadline() and any dispatcher timeout recorded via
// WithTransportTimeout.
func TransportDeadline(ctx context.Context) (time.Time, bool) {
	if ctx == nil {
		return time.Time{}, false
	}
	deadline, hasDeadline := ctx.Deadline()
	if budget, ok := ctx.Value(transportDeadlineKey{}).(time.Time); ok && !budget.IsZero() {
		if !hasDeadline || budget.Before(deadline) {
			return budget, true
		}
	}
	return deadline, hasDeadline
}
