package bridge

import (
	"context"
	"sync"
)

type readReceiptProgressKey struct{}

// ReadReceiptProgress tracks per-recipient batch outcomes across a multi-RPC
// read receipt request so outer transport timeouts retain partial certainty.
type ReadReceiptProgress struct {
	mu          sync.Mutex
	tracked     bool
	sealed      bool
	dispatched  []string
	uncertain   []string
	unsupported []string
	inFlight    []string
}

// PartialReadReceiptError wraps an outer transport abandonment error with the
// per-target read receipt progress reached before abandonment.
type PartialReadReceiptError struct {
	Cause          error
	DispatchedIDs  []string
	UncertainIDs   []string
	UnsupportedIDs []string
	Tracked        bool
}

func (e *PartialReadReceiptError) Error() string {
	if e == nil || e.Cause == nil {
		return ""
	}
	return e.Cause.Error()
}

func (e *PartialReadReceiptError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// DispatchedReadTargetIDs returns remote target IDs already dispatched before abandonment.
func (e *PartialReadReceiptError) DispatchedReadTargetIDs() []string {
	if e == nil || len(e.DispatchedIDs) == 0 {
		return nil
	}
	return append([]string(nil), e.DispatchedIDs...)
}

// UncertainReadTargetIDs returns remote target IDs from the in-flight or ambiguous batch.
func (e *PartialReadReceiptError) UncertainReadTargetIDs() []string {
	if e == nil || len(e.UncertainIDs) == 0 {
		return nil
	}
	return append([]string(nil), e.UncertainIDs...)
}

// UnsupportedReadTargetIDs returns remote target IDs already found unsupported.
func (e *PartialReadReceiptError) UnsupportedReadTargetIDs() []string {
	if e == nil || len(e.UnsupportedIDs) == 0 {
		return nil
	}
	return append([]string(nil), e.UnsupportedIDs...)
}

// TrackedReadReceiptProgress reports whether the transport began tracking
// per-batch progress before failure or abandonment.
func (e *PartialReadReceiptError) TrackedReadReceiptProgress() bool {
	return e != nil && (e.Tracked || len(e.DispatchedIDs) > 0 || len(e.UncertainIDs) > 0 || len(e.UnsupportedIDs) > 0)
}

// WithReadReceiptProgress attaches progress to ctx for multi-batch read receipt transports.
func WithReadReceiptProgress(ctx context.Context, progress *ReadReceiptProgress) context.Context {
	if ctx == nil || progress == nil {
		return ctx
	}
	return context.WithValue(ctx, readReceiptProgressKey{}, progress)
}

// ReadReceiptProgressFromContext returns the ReadReceiptProgress attached to ctx, or nil.
func ReadReceiptProgressFromContext(ctx context.Context) *ReadReceiptProgress {
	if ctx == nil {
		return nil
	}
	progress, _ := ctx.Value(readReceiptProgressKey{}).(*ReadReceiptProgress)
	return progress
}

// BeginTracking records that the transport began preparing/tracking read
// receipt batches. It returns false if progress has already been sealed.
func (p *ReadReceiptProgress) BeginTracking() bool {
	if p == nil {
		return true
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.sealed {
		return false
	}
	p.tracked = true
	return true
}

// Tracked reports whether BeginTracking or batch tracking has started.
func (p *ReadReceiptProgress) Tracked() bool {
	if p == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.tracked
}

// MarkUnsupported records remote target IDs known to be permanently unsupported.
func (p *ReadReceiptProgress) MarkUnsupported(ids []string) {
	if p == nil || len(ids) == 0 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.sealed {
		return
	}
	p.tracked = true
	p.unsupported = append(p.unsupported, ids...)
}

// BeginBatch marks ids as the currently in-flight recipient batch. It returns
// false if progress has already been sealed so callers must not start a new RPC.
func (p *ReadReceiptProgress) BeginBatch(ids []string) bool {
	if p == nil {
		return true
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.sealed {
		return false
	}
	p.tracked = true
	p.inFlight = append([]string(nil), ids...)
	return true
}

// FinishBatchDispatched promotes the current in-flight batch to dispatched.
func (p *ReadReceiptProgress) FinishBatchDispatched() {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.sealed {
		return
	}
	if len(p.inFlight) > 0 {
		p.dispatched = append(p.dispatched, p.inFlight...)
		p.inFlight = nil
	}
}

// FinishBatchUnsupported promotes the current in-flight batch to unsupported.
func (p *ReadReceiptProgress) FinishBatchUnsupported() {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.sealed {
		return
	}
	if len(p.inFlight) > 0 {
		p.unsupported = append(p.unsupported, p.inFlight...)
		p.inFlight = nil
	}
}

// FinishBatchUncertain promotes the current in-flight batch to uncertain.
func (p *ReadReceiptProgress) FinishBatchUncertain() {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.sealed {
		return
	}
	if len(p.inFlight) > 0 {
		p.uncertain = append(p.uncertain, p.inFlight...)
		p.inFlight = nil
	}
}

// FinishBatchNotDispatched clears the in-flight batch without marking it uncertain.
func (p *ReadReceiptProgress) FinishBatchNotDispatched() {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.sealed {
		return
	}
	p.inFlight = nil
}

// SealAndWrapError seals progress against new batches and wraps cause with the
// recorded tracking state and partial batch outcomes.
func (p *ReadReceiptProgress) SealAndWrapError(cause error) error {
	if p == nil || cause == nil {
		return cause
	}
	p.mu.Lock()
	p.sealed = true
	tracked := p.tracked
	dispatched := append([]string(nil), p.dispatched...)
	uncertain := make([]string, 0, len(p.uncertain)+len(p.inFlight))
	uncertain = append(uncertain, p.uncertain...)
	uncertain = append(uncertain, p.inFlight...)
	unsupported := append([]string(nil), p.unsupported...)
	p.mu.Unlock()
	if !tracked && len(dispatched) == 0 && len(uncertain) == 0 && len(unsupported) == 0 {
		return cause
	}
	return &PartialReadReceiptError{
		Cause:          cause,
		DispatchedIDs:  dispatched,
		UncertainIDs:   uncertain,
		UnsupportedIDs: unsupported,
		Tracked:        tracked,
	}
}

// WrapError seals progress and wraps cause with recorded partial progress when
// tracking started or any target was dispatched, in-flight/uncertain, or unsupported.
func (p *ReadReceiptProgress) WrapError(cause error) error {
	return p.SealAndWrapError(cause)
}
