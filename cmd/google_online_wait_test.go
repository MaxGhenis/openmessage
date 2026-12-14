package cmd

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/maxghenis/openmessage/internal/bridge"
)

type snapshotSequence struct {
	mu     sync.Mutex
	states []bridge.State
}

// Snapshot returns the next state, then repeats the last one.
func (s *snapshotSequence) Snapshot() bridge.Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.states[0]
	if len(s.states) > 1 {
		s.states = s.states[1:]
	}
	return bridge.Snapshot{State: state}
}

// A 401 queued while connecting starts a probe right after Ready, so startup
// can see Degraded without ever polling Online. That generation is up, and
// backfill must still start.
func TestWaitForGoogleOnlineAcceptsAProbeRightAfterReady(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	sequence := &snapshotSequence{states: []bridge.State{bridge.StateConnecting, bridge.StateDegraded}}
	if err := waitForGoogleOnline(ctx, sequence); err != nil {
		t.Fatalf("waitForGoogleOnline() = %v, want ready once the generation is probing", err)
	}
}
