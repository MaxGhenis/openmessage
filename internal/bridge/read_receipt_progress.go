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

// MarkUnsupported records remote target IDs known to be permanently unsupported.
func (p *ReadReceiptProgress) MarkUnsupported(ids []string) {
	if p == nil || len(ids) == 0 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.unsupported = append(p.unsupported, ids...)
}

// BeginBatch marks ids as the currently in-flight recipient batch.
func (p *ReadReceiptProgress) BeginBatch(ids []string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.inFlight = append([]string(nil), ids...)
}

// FinishBatchDispatched promotes the current in-flight batch to dispatched.
func (p *ReadReceiptProgress) FinishBatchDispatched() {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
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
	p.inFlight = nil
}

// WrapError wraps cause with recorded partial progress when any target was
// dispatched, in-flight/uncertain, or unsupported.
func (p *ReadReceiptProgress) WrapError(cause error) error {
	if p == nil || cause == nil {
		return cause
	}
	p.mu.Lock()
	dispatched := append([]string(nil), p.dispatched...)
	uncertain := make([]string, 0, len(p.uncertain)+len(p.inFlight))
	uncertain = append(uncertain, p.uncertain...)
	uncertain = append(uncertain, p.inFlight...)
	unsupported := append([]string(nil), p.unsupported...)
	p.mu.Unlock()
	if len(dispatched) == 0 && len(uncertain) == 0 && len(unsupported) == 0 {
		return cause
	}
	return &PartialReadReceiptError{
		Cause:          cause,
		DispatchedIDs:  dispatched,
		UncertainIDs:   uncertain,
		UnsupportedIDs: unsupported,
	}
}
