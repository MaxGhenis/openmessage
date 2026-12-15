package bridge

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

type terminalProbeLifecycle struct {
	run Run
}

func (l *terminalProbeLifecycle) Start(context.Context, StartRequest, ConnectionSink) (Run, error) {
	return l.run, nil
}

type terminalProbeRun struct {
	ready           chan struct{}
	done            chan error
	probeErr        error
	stopErr         error
	waitCancelFirst bool
	probeHit        chan struct{}
	probeCancel     chan struct{}
	releaseCh       chan struct{}
}

func (r *terminalProbeRun) Ready() <-chan struct{} { return r.ready }
func (r *terminalProbeRun) Done() <-chan error     { return r.done }
func (r *terminalProbeRun) Stop(context.Context) error {
	select {
	case r.done <- r.stopErr:
	default:
	}
	return nil
}
func (r *terminalProbeRun) Probe(ctx context.Context) (Liveness, error) {
	select {
	case r.probeHit <- struct{}{}:
	default:
	}
	if r.waitCancelFirst {
		// Wait until the supervisor actually fires ProbeTimeout and cancels ctx.
		<-ctx.Done()
		select {
		case r.probeCancel <- struct{}{}:
		default:
		}
		<-r.releaseCh
		return Liveness{}, r.probeErr
	}
	select {
	case <-r.releaseCh:
	case <-ctx.Done():
		select {
		case r.probeCancel <- struct{}{}:
		default:
		}
		return Liveness{}, ctx.Err()
	}
	if r.probeErr != nil {
		return Liveness{}, r.probeErr
	}
	return Liveness{AliveAt: supervisorTestEpoch, Detail: "ok"}, nil
}

// Regression for Sol round-2 P1 (internal/bridge/supervisor.go:928):
// if a probe returns FailureCredentialsExpired right after the supervisor's
// ProbeTimeout fires, handleProbeResult must preserve the delivered credential
// failure (and trigger credential repair) rather than overwriting it with
// probe_timeout.
func TestSupervisorPreservesDeliveredCredentialFailureAtProbeDeadline(t *testing.T) {
	clock := newSupervisorManualClock(supervisorTestEpoch)
	run := &terminalProbeRun{
		ready:           make(chan struct{}),
		done:            make(chan error, 1),
		waitCancelFirst: true,
		probeHit:        make(chan struct{}, 1),
		probeCancel:     make(chan struct{}, 1),
		releaseCh:       make(chan struct{}),
		probeErr: OpError{
			Class:       FailureCredentialsExpired,
			Operation:   "probe",
			Fingerprint: "google_auth_expired",
			Cause:       errors.New("401 Unauthorized"),
		},
	}
	close(run.ready)

	var repairCalls atomic.Int32
	repairEntered := make(chan struct{}, 1)
	policy := supervisorTestPolicy()
	sup := newTestSupervisor(
		t,
		&terminalProbeLifecycle{run: run},
		policy,
		clock,
		&supervisorScriptedRandom{values: []int64{int64(time.Second)}},
		WithCredentialRepairer(CredentialRepairFunc(func(context.Context, string, OpError) error {
			repairCalls.Add(1)
			select {
			case repairEntered <- struct{}{}:
			default:
			}
			return nil
		})),
	)

	if err := supervisorStart(t, sup, StartRequest{DeviceID: "device-1"}); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	awaitSupervisorSnapshot(t, sup, "online", func(s Snapshot) bool {
		return s.State == StateOnline
	})

	// Advance past LivenessTimeout to start a probe.
	clock.Advance(policy.LivenessTimeout)
	select {
	case <-run.probeHit:
	case <-time.After(supervisorTestTimeout):
		t.Fatal("supervisor never started liveness probe")
	}

	// Advance past ProbeTimeout and wait until the supervisor cancels the
	// probe's context (which happens only after l.probeTimedOut = true).
	clock.Advance(policy.ProbeTimeout)
	select {
	case <-run.probeCancel:
	case <-time.After(supervisorTestTimeout):
		t.Fatal("supervisor never canceled probe context at ProbeTimeout")
	}
	close(run.releaseCh)

	select {
	case <-repairEntered:
	case <-time.After(supervisorTestTimeout):
		snap := sup.Snapshot()
		t.Fatalf("credential repair was not triggered (snap=%+v); probe_timeout overwrote FailureCredentialsExpired", snap)
	}
	if repairCalls.Load() != 1 {
		t.Fatalf("repair calls = %d, want 1", repairCalls.Load())
	}
}

func TestSupervisorProbeFailureYieldsOnlyToConcurrentLogout(t *testing.T) {
	logoutErr := OpError{
		Class:       FailureReauthRequired,
		Operation:   "listen",
		Fingerprint: "google_gaia_logged_out",
		Cause:       errors.New("Google account logged out server-side"),
	}
	authErr := OpError{
		Class:       FailureCredentialsExpired,
		Operation:   "probe",
		Fingerprint: "google_auth_expired",
		Cause:       errors.New("HTTP 401"),
	}
	parkErr := OpError{
		Class:       FailureUpgradeRequired,
		Operation:   "repair",
		Fingerprint: "google_manual_repair_required",
		Cause:       errors.New("3 sends failed"),
	}

	cases := []struct {
		name            string
		probeErr        error
		stopErr         error
		timeOut         bool
		waitCancelFirst bool
		preFill         bool
		wantRepair      bool
	}{
		{name: "probe 401 while logout buffered", probeErr: authErr, stopErr: logoutErr, preFill: true},
		{name: "probe 401 while logout finishes in Stop", probeErr: authErr, stopErr: logoutErr},
		{name: "probe timeout while logout finishes in Stop", stopErr: logoutErr, timeOut: true},
		{name: "probe 401 at deadline while logout finishes in Stop", probeErr: authErr, stopErr: logoutErr, timeOut: true, waitCancelFirst: true},
		{name: "passing probe while logout buffered", stopErr: logoutErr, preFill: true},
		{name: "probe 401 still repairs when run also parked", probeErr: authErr, stopErr: parkErr, wantRepair: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clock := newSupervisorManualClock(supervisorTestEpoch)
			run := &terminalProbeRun{
				ready:           make(chan struct{}),
				done:            make(chan error, 1),
				waitCancelFirst: tc.waitCancelFirst,
				probeHit:        make(chan struct{}, 1),
				probeCancel:     make(chan struct{}, 1),
				releaseCh:       make(chan struct{}),
				probeErr:        tc.probeErr,
				stopErr:         tc.stopErr,
			}
			close(run.ready)

			var repairCalls atomic.Int32
			repairEntered := make(chan struct{}, 1)
			policy := supervisorTestPolicy()
			sup := newTestSupervisor(
				t,
				&terminalProbeLifecycle{run: run},
				policy,
				clock,
				&supervisorScriptedRandom{values: []int64{int64(time.Second)}},
				WithCredentialRepairer(CredentialRepairFunc(func(context.Context, string, OpError) error {
					repairCalls.Add(1)
					select {
					case repairEntered <- struct{}{}:
					default:
					}
					return nil
				})),
			)

			if err := supervisorStart(t, sup, StartRequest{DeviceID: "device-1"}); err != nil {
				t.Fatalf("Start() error = %v", err)
			}
			awaitSupervisorSnapshot(t, sup, "online", func(s Snapshot) bool { return s.State == StateOnline })

			clock.Advance(policy.LivenessTimeout)
			select {
			case <-run.probeHit:
			case <-time.After(supervisorTestTimeout):
				t.Fatal("supervisor never started liveness probe")
			}
			awaitSupervisorSnapshot(t, sup, "degraded", func(s Snapshot) bool { return s.State == StateDegraded })

			if tc.preFill {
				run.done <- tc.stopErr
			}
			if tc.timeOut {
				clock.Advance(policy.ProbeTimeout)
				select {
				case <-run.probeCancel:
				case <-time.After(supervisorTestTimeout):
					t.Fatal("supervisor never canceled probe context at ProbeTimeout")
				}
				if tc.waitCancelFirst {
					close(run.releaseCh)
				}
			} else {
				close(run.releaseCh)
			}

			if tc.wantRepair {
				select {
				case <-repairEntered:
				case <-time.After(supervisorTestTimeout):
					t.Fatalf("credential repair was not triggered (snap=%+v)", sup.Snapshot())
				}
				return
			}
			blocked := awaitSupervisorSnapshot(t, sup, "blocked on logout", func(s Snapshot) bool {
				return s.State == StateBlocked
			})
			if blocked.ErrorClass != FailureReauthRequired || blocked.ErrorFingerprint != "google_gaia_logged_out" ||
				blocked.BlockReason != BlockReasonTerminalFailure {
				t.Fatalf("blocked snapshot = %+v, want reauth_required/google_gaia_logged_out/terminal_failure", blocked)
			}
			if got := repairCalls.Load(); got != 0 {
				t.Fatalf("repair calls = %d, want 0", got)
			}
		})
	}
}
