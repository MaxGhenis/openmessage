package signallive

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"
)

const (
	daemonAttachmentStderrWait = 50 * time.Millisecond
	daemonStderrRingCapacity   = 256
	daemonFailureMaxEntries    = 256
	daemonPIDFileName          = "signal-daemon.pid"
	signalConfigLockFileName   = "openmessage-signal.lock"
	receiveExceptionLimit      = 5
)

var (
	daemonStopGrace              = 5 * time.Second
	daemonStdinCloseGrace        = 2 * time.Second
	daemonFlushTimeout           = time.Second
	daemonPipeDrainGrace         = 250 * time.Millisecond
	daemonPipeAbortWait          = 25 * time.Millisecond
	daemonHeartbeatInterval      = 15 * time.Second
	daemonSubscriptionRenewEvery = 5 * time.Minute
	daemonHeartbeatTimeout       = 10 * time.Second
	daemonSubscribeTimeout       = 10 * time.Second
	walRetryInitialDelay         = 2 * time.Second

	startSignalDaemon = defaultStartSignalDaemon
)

type daemonReceiveNotification struct {
	Subscription     int
	HasSubscription  bool
	Line             []byte
	Exception        string
	AttachmentErrors map[string]string
}

// SignalDaemon abstracts one persistent signal-cli JSON-RPC session.
type SignalDaemon interface {
	Call(ctx context.Context, method string, params any) (json.RawMessage, error)
	ReceiveNotifications() <-chan daemonReceiveNotification
	FlushNotifications(ctx context.Context) error
	StderrText() string
	ConsumePoisonCount() int
	WaitError() error
	Close(ctx context.Context) error
}

type rpcTransport interface {
	io.ReadWriteCloser
	SetWriteDeadline(time.Time) error
}

type stdioTransport struct {
	r              *os.File
	w              *os.File
	closeWriteOnce sync.Once
	closeReadOnce  sync.Once
}

func newStdioTransport(r, w *os.File) *stdioTransport {
	return &stdioTransport{r: r, w: w}
}

func (t *stdioTransport) Read(p []byte) (int, error) {
	return t.r.Read(p)
}

func (t *stdioTransport) Write(p []byte) (int, error) {
	return t.w.Write(p)
}

func (t *stdioTransport) SetWriteDeadline(deadline time.Time) error {
	if t.w == nil {
		return nil
	}
	return t.w.SetWriteDeadline(deadline)
}

func (t *stdioTransport) CloseWrite() error {
	var err error
	t.closeWriteOnce.Do(func() {
		if t.w != nil {
			err = t.w.Close()
		}
	})
	return err
}

func (t *stdioTransport) CloseRead() error {
	var err error
	t.closeReadOnce.Do(func() {
		if t.r != nil {
			err = t.r.Close()
		}
	})
	return err
}

func (t *stdioTransport) Close() error {
	writeErr := t.CloseWrite()
	readErr := t.CloseRead()
	return errors.Join(writeErr, readErr)
}

type daemonPIDRecord struct {
	PID        int    `json:"pid"`
	BackendPID int    `json:"backendPid,omitempty"`
	ConfigDir  string `json:"configDir"`
	Executable string `json:"executable"`
}

type signalConfigLockCtxKey struct{}

func withSignalConfigLock(ctx context.Context, configDir string) context.Context {
	normalized := filepath.Clean(strings.TrimSpace(configDir))
	if normalized == "" || normalized == "." {
		return ctx
	}
	return context.WithValue(ctx, signalConfigLockCtxKey{}, normalized)
}

func hasSignalConfigLock(ctx context.Context, configDir string) bool {
	if ctx == nil {
		return false
	}
	held, _ := ctx.Value(signalConfigLockCtxKey{}).(string)
	normalized := filepath.Clean(strings.TrimSpace(configDir))
	return held != "" && held == normalized
}

func readDaemonPIDRecord(path string) (daemonPIDRecord, bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return daemonPIDRecord{}, false
	}
	var rec daemonPIDRecord
	if err := json.Unmarshal(raw, &rec); err != nil || rec.PID <= 0 {
		return daemonPIDRecord{}, false
	}
	return rec, true
}

func writeDaemonPIDRecord(path string, rec daemonPIDRecord) {
	raw, err := json.Marshal(rec)
	if err != nil || strings.TrimSpace(path) == "" {
		return
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return
	}
	_ = os.WriteFile(path, raw, 0o600)
}

func removeOwnedDaemonPIDFile(configDir string, pid int) {
	if strings.TrimSpace(configDir) == "" || pid <= 0 {
		return
	}
	path := filepath.Join(configDir, daemonPIDFileName)
	rec, ok := readDaemonPIDRecord(path)
	if !ok || rec.PID == pid {
		_ = os.Remove(path)
	}
}

func isVerifiedOrphanSignalDaemon(ctx context.Context, rec daemonPIDRecord, configDir, executable string) bool {
	if rec.PID <= 0 || rec.PID == os.Getpid() || !isProcessAlive(rec.PID) {
		return false
	}
	cmdline := readProcessCommandLine(ctx, rec.PID)
	if cmdline == "" {
		return false
	}
	targetConfig := firstNonEmpty(strings.TrimSpace(rec.ConfigDir), strings.TrimSpace(configDir))
	if targetConfig == "" || !strings.Contains(cmdline, targetConfig) {
		return false
	}
	if !strings.Contains(cmdline, "jsonRpc") && !strings.Contains(cmdline, "daemon") {
		return false
	}
	exeName := filepath.Base(firstNonEmpty(strings.TrimSpace(rec.Executable), strings.TrimSpace(executable)))
	return strings.Contains(cmdline, "signal-cli") || (exeName != "" && exeName != "." && strings.Contains(cmdline, exeName))
}

func reclaimOrphanSignalDaemon(ctx context.Context, configDir, executable string, logger zerolog.Logger) {
	if strings.TrimSpace(configDir) == "" {
		return
	}
	path := filepath.Join(configDir, daemonPIDFileName)
	rec, ok := readDaemonPIDRecord(path)
	if !ok {
		return
	}
	if isVerifiedOrphanSignalDaemon(ctx, rec, configDir, executable) {
		logger.Warn().Int("pid", rec.PID).Msg("Reclaiming orphaned signal-cli daemon process holding config lock")
		groupLeader := isProcessGroupLeader(rec.PID)
		killOrphanDaemonPID(rec.PID, groupLeader, false)
		deadline := time.Now().Add(daemonStopGrace)
		isStillAlive := func() bool {
			if groupLeader {
				return isProcessGroupAlive(rec.PID)
			}
			return isProcessAlive(rec.PID)
		}
		for isStillAlive() && time.Now().Before(deadline) {
			time.Sleep(25 * time.Millisecond)
		}
		if groupLeader {
			if isProcessGroupAlive(rec.PID) {
				killOrphanDaemonPID(rec.PID, true, true)
			}
		} else if isVerifiedOrphanSignalDaemon(ctx, rec, configDir, executable) {
			killOrphanDaemonPID(rec.PID, false, true)
		}
	}
	_ = os.Remove(path)
}

func defaultStartSignalDaemon(ctx context.Context, configDir string, logger zerolog.Logger) (SignalDaemon, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var ownedConfigLock io.Closer
	if strings.TrimSpace(configDir) != "" && !hasSignalConfigLock(ctx, configDir) {
		lock, lockErr := acquireSignalConfigLock(configDir)
		if lockErr != nil {
			return nil, lockErr
		}
		ownedConfigLock = lock
	}
	releaseLockOnStartErr := func() {
		if ownedConfigLock != nil {
			_ = ownedConfigLock.Close()
		}
	}

	executable := signalCLIExecutable()
	reclaimOrphanSignalDaemon(ctx, configDir, executable, logger)

	tmpDir, cleanupTmp, err := newSignalRunTmpDir()
	if err != nil {
		releaseLockOnStartErr()
		return nil, fmt.Errorf("create signal-cli daemon temp dir: %w", err)
	}
	activeDaemonPaths.Store(tmpDir, struct{}{})

	args := append(signalCLITmpDirArgs(executable, tmpDir),
		"--config", configDir, "jsonRpc", "--receive-mode=manual",
	)
	cmd := exec.Command(executable, args...)
	cmd.Env = signalCLIEnv(os.Environ(), tmpDir)
	configureDaemonCmdSysProcAttr(cmd)

	stdinR, stdinW, err := createDaemonStdinPipe()
	if err != nil {
		activeDaemonPaths.Delete(tmpDir)
		cleanupTmp()
		releaseLockOnStartErr()
		return nil, fmt.Errorf("create signal-cli stdin pipe: %w", err)
	}
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		_ = stdinR.Close()
		_ = stdinW.Close()
		activeDaemonPaths.Delete(tmpDir)
		cleanupTmp()
		releaseLockOnStartErr()
		return nil, fmt.Errorf("create signal-cli stdout pipe: %w", err)
	}
	stderrR, stderrW, err := os.Pipe()
	if err != nil {
		_ = stdinR.Close()
		_ = stdinW.Close()
		_ = stdoutR.Close()
		_ = stdoutW.Close()
		activeDaemonPaths.Delete(tmpDir)
		cleanupTmp()
		releaseLockOnStartErr()
		return nil, fmt.Errorf("create signal-cli stderr pipe: %w", err)
	}

	cmd.Stdin = stdinR
	cmd.Stdout = stdoutW
	cmd.Stderr = stderrW

	procTree := newDaemonProcessTree()
	if err := cmd.Start(); err != nil {
		_ = stdinR.Close()
		_ = stdinW.Close()
		_ = stdoutR.Close()
		_ = stdoutW.Close()
		_ = stderrR.Close()
		_ = stderrW.Close()
		procTree.close()
		activeDaemonPaths.Delete(tmpDir)
		cleanupTmp()
		releaseLockOnStartErr()
		return nil, fmt.Errorf("start signal-cli jsonRpc: %w", err)
	}
	if attachErr := procTree.attach(cmd); attachErr != nil {
		pid := 0
		if cmd.Process != nil {
			pid = cmd.Process.Pid
		}
		logger.Warn().Err(attachErr).Int("pid", pid).Msg("Failed to attach signal-cli daemon to process tree guard; grandchildren may survive forced termination")
	}

	_ = stdinR.Close()
	_ = stdoutW.Close()
	_ = stderrW.Close()

	childPID := 0
	if cmd.Process != nil {
		childPID = cmd.Process.Pid
		_ = os.WriteFile(filepath.Join(tmpDir, ".daemon.pid"), []byte(strconv.Itoa(childPID)+"\n"), 0o600)
		writeDaemonPIDRecord(filepath.Join(configDir, daemonPIDFileName), daemonPIDRecord{
			PID:        childPID,
			BackendPID: os.Getpid(),
			ConfigDir:  configDir,
			Executable: executable,
		})
	}

	cleanupAll := func() {
		removeOwnedDaemonPIDFile(configDir, childPID)
		activeDaemonPaths.Delete(tmpDir)
		cleanupTmp()
		if ownedConfigLock != nil {
			_ = ownedConfigLock.Close()
		}
	}

	tracker := newDaemonStderrTracker()
	stderrDone := make(chan struct{})
	go func() {
		defer close(stderrDone)
		tracker.consume(stderrR)
	}()

	waitDone := make(chan struct{})
	stdio := newStdioTransport(stdoutR, stdinW)
	proc := &processDaemon{
		cmd:         cmd,
		stdio:       stdio,
		procTree:    procTree,
		stderrR:     stderrR,
		stderrDone:  stderrDone,
		tracker:     tracker,
		waitDone:    waitDone,
		cleanupAll:  cleanupAll,
		jsonRPCConn: newJSONRPCConnWithLogger(stdio, configDir, tracker, logger),
	}
	go func() {
		proc.waitErr = cmd.Wait()
		close(waitDone)
	}()

	return proc, nil
}

type processDaemon struct {
	*jsonRPCConn
	cmd             *exec.Cmd
	stdio           *stdioTransport
	procTree        *daemonProcessTree
	stderrR         *os.File
	stderrDone      chan struct{}
	stderrCloseOnce sync.Once
	tracker         *daemonStderrTracker
	waitDone        chan struct{}
	waitErr         error
	cleanupAll      func()
	stopOnce        sync.Once
	closeOnce       sync.Once
}

func (d *processDaemon) closeStderrReader() {
	d.stderrCloseOnce.Do(func() {
		if d.stderrR != nil {
			_ = d.stderrR.Close()
		}
	})
}

func (d *processDaemon) closeTransportAndWaitReader(ctx context.Context) error {
	if d == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	d.stopOnce.Do(func() {
		alreadyExited := false
		if d.waitDone != nil {
			select {
			case <-d.waitDone:
				alreadyExited = true
			default:
			}
		}

		// Close stdin first on all platforms so signal-cli jsonRpc exits cleanly
		// on EOF after flushing in-flight writes; reserve process signals only
		// for escalation if the child ignores EOF. Run asynchronously with a brief
		// wait so a synchronous fallback pipe blocked inside WriteFile on a full
		// buffer cannot deadlock Stop before signal escalation kills the child.
		var shutdownDone <-chan struct{}
		if d.jsonRPCConn != nil {
			shutdownDone = d.jsonRPCConn.startWriteShutdown(d.stdio)
		} else if d.stdio != nil {
			done := make(chan struct{})
			shutdownDone = done
			go func() {
				_ = d.stdio.CloseWrite()
				close(done)
			}()
		}
		if shutdownDone != nil {
			waitClose := daemonPipeDrainGrace
			if deadline, ok := ctx.Deadline(); ok {
				if rem := time.Until(deadline); rem <= 0 {
					waitClose = 0
				} else if rem < waitClose {
					waitClose = rem
				}
			}
			if waitClose > 0 {
				closeTimer := time.NewTimer(waitClose)
				select {
				case <-shutdownDone:
					closeTimer.Stop()
				case <-closeTimer.C:
				}
			}
		}

		var stdinCloser io.Closer
		if d.stdio != nil {
			stdinCloser = d.stdio.w
		}

		if d.waitDone != nil && !alreadyExited {
			grace := daemonStopGrace
			timedOutImmediately := false
			if deadline, ok := ctx.Deadline(); ok {
				rem := time.Until(deadline)
				if rem <= 0 {
					timedOutImmediately = true
				} else if rem < grace {
					grace = rem
				}
			}
			if timedOutImmediately {
				_ = signalDaemonKill(d.cmd, d.procTree)
				<-d.waitDone
			} else {
				stdinWait := min(grace, daemonStdinCloseGrace)
				if grace < 2*daemonStdinCloseGrace {
					stdinWait = grace / 2
				}
				stdinTimer := time.NewTimer(stdinWait)
				select {
				case <-d.waitDone:
					stdinTimer.Stop()
				case <-stdinTimer.C:
					if d.cmd != nil && d.cmd.Process != nil {
						if sigErr := signalDaemonGraceful(d.cmd, stdinCloser); sigErr != nil && !errors.Is(sigErr, os.ErrProcessDone) {
							_ = signalDaemonKill(d.cmd, d.procTree)
						}
					}
					remGrace := grace - stdinWait
					if remGrace < 0 {
						remGrace = 0
					}
					killTimer := time.NewTimer(remGrace)
					select {
					case <-d.waitDone:
					case <-killTimer.C:
						_ = signalDaemonKill(d.cmd, d.procTree)
						<-d.waitDone
					}
					killTimer.Stop()
				}
			}
		}

		if d.procTree != nil {
			d.procTree.ensureCleaned(time.Now().Add(daemonPipeDrainGrace))
		}

		if d.waitDone != nil && shutdownDone != nil {
			drainWait := daemonPipeDrainGrace
			if deadline, ok := ctx.Deadline(); ok {
				if rem := time.Until(deadline); rem <= 0 {
					drainWait = 0
				} else if rem < drainWait {
					drainWait = rem
				}
			}
			if drainWait > 0 {
				closeDrainTimer := time.NewTimer(drainWait)
				select {
				case <-shutdownDone:
					closeDrainTimer.Stop()
				case <-closeDrainTimer.C:
				}
			}
		}

		// Reaping waitDone must never hang if a grandchild process inherited and
		// kept stderr open; allow a short drain after exit, then always close stderrR.
		if d.stderrDone != nil {
			timer := time.NewTimer(daemonPipeDrainGrace)
			select {
			case <-d.stderrDone:
			case <-timer.C:
				d.closeStderrReader()
				<-d.stderrDone
			}
			timer.Stop()
		}
		d.closeStderrReader()

		if d.jsonRPCConn != nil {
			drainCtx := ctx
			drainTimeout := daemonFlushTimeout
			if d.stdio != nil && d.waitDone != nil {
				// Child stdout should close immediately on exit; bound the guard
				// against a leaked grandchild holding stdout open.
				drainTimeout = max(daemonPipeDrainGrace, daemonFlushTimeout)
			}
			var cancelDrain context.CancelFunc
			if _, hasDeadline := ctx.Deadline(); !hasDeadline {
				drainCtx, cancelDrain = context.WithTimeout(ctx, drainTimeout)
			}
			d.jsonRPCConn.waitReaderAndClose(drainCtx, d.stdio)
			if cancelDrain != nil {
				cancelDrain()
			}
		}
	})
	return d.waitErr
}

func (d *processDaemon) WaitError() error {
	if d == nil || d.waitDone == nil {
		return nil
	}
	// If the pipe closed slightly ahead of cmd.Wait(), give the reaper
	// goroutine a brief moment so waitErr reflects the real exit status.
	timer := time.NewTimer(daemonPipeDrainGrace)
	defer timer.Stop()
	select {
	case <-d.waitDone:
		return d.waitErr
	case <-timer.C:
		return nil
	}
}

func (d *processDaemon) StderrText() string      { return d.tracker.stderrText() }
func (d *processDaemon) ConsumePoisonCount() int { return d.tracker.consumePoisonCount() }

func (d *processDaemon) Close(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	var closeErr error
	d.closeOnce.Do(func() {
		_ = d.closeTransportAndWaitReader(ctx)
		if d.jsonRPCConn != nil {
			drainCtx := ctx
			var cancelDrain context.CancelFunc
			if _, hasDeadline := ctx.Deadline(); !hasDeadline {
				drainCtx, cancelDrain = context.WithTimeout(ctx, max(daemonPipeDrainGrace, daemonFlushTimeout))
			}
			d.jsonRPCConn.finishForwardAndClose(drainCtx)
			if cancelDrain != nil {
				cancelDrain()
			}
		}
		if d.procTree != nil {
			d.procTree.close()
		}
		if d.cleanupAll != nil {
			d.cleanupAll()
		}
		closeErr = d.waitErr
	})
	return closeErr
}

// --- Bridge daemon lifecycle & CLI-to-RPC adapter --------------------------

func (b *Bridge) runDaemonReceiveLoop(
	ctx context.Context,
	token uint64,
	account string,
	requestSync bool,
	canUnsubscribe bool,
	run *pollerRun,
) PollerExit {
	canceledExit := func() PollerExit {
		b.clearReceiveCanceled(token)
		return PollerExit{Err: ctx.Err()}
	}

	configLock, lockErr := acquireSignalConfigLock(b.configDir)
	if lockErr != nil {
		return b.failReceiveLoopTransient(token, commandError("acquire Signal config lock", lockErr, nil), lockErr.Error())
	}
	if configLock != nil {
		defer configLock.Close()
	}

	// Only reclaim orphaned signal-cli processes and sweep interrupted attachment
	// staging files after exclusive configDir ownership is established.
	reclaimOrphanSignalDaemon(ctx, b.configDir, signalCLIExecutable(), b.logger)
	sweepSignalAttachmentTemps(b.logger, b.configDir, signalRunTmpMaxAge)

	lockCtx := withSignalConfigLock(ctx, b.configDir)
	daemon, probedAccount, probeErr := b.probeDaemonWithRetry(lockCtx, account, run)
	if ctx.Err() != nil {
		if daemon != nil {
			b.closeDaemon(daemon)
		}
		return canceledExit()
	}
	if probeErr != nil || probedAccount == "" || daemon == nil {
		if daemon != nil {
			b.closeDaemon(daemon)
		}
		return b.classifyFailedAccountProbe(token, probeErr)
	}

	b.setDaemon(token, daemon)
	defer func() {
		b.clearDaemon(token, daemon)
		b.closeDaemon(daemon)
		sweepSignalAttachmentTemps(b.logger, b.configDir, signalRunTmpMaxAge)
	}()

	// Populate contact ACI -> phone and group-name caches synchronously over the
	// already-running daemon before draining WAL/recovery or subscribing so
	// cold-start envelopes never resolve to raw UUIDs. Fail transient rather than
	// replaying/subscribing with empty metadata if lookup still fails.
	if metaErr := b.refreshStartupMetadata(ctx, probedAccount); metaErr != nil {
		if ctx.Err() != nil {
			return canceledExit()
		}
		stderr := daemon.StderrText()
		return b.failReceiveLoopTransient(
			token,
			commandError("refresh Signal metadata", metaErr, []byte(stderr)),
			cleanSignalCommandOutput(metaErr, []byte(stderr)),
		)
	}
	b.drainReceiveWAL(probedAccount)
	b.replayReceiveRecoveryQueue(probedAccount)
	if ctx.Err() != nil {
		return canceledExit()
	}

	notifications := daemon.ReceiveNotifications()
	var subID int
	subscribed := false

	shutdownAndDrain := func(exitFn func() PollerExit, tryUnsubscribe bool) PollerExit {
		closeDone := make(chan struct{})
		go func() {
			defer close(closeDone)
			if tryUnsubscribe && canUnsubscribe {
				unsubCtx, unsubCancel := context.WithTimeout(context.Background(), daemonStopGrace)
				_, _ = daemon.Call(unsubCtx, "unsubscribeReceive", map[string]any{
					"subscription": subID,
					"account":      probedAccount,
				})
				unsubCancel()
			}
			b.closeDaemonForDrain(daemon)
		}()

		var pending []daemonReceiveNotification
		flushPending := func() {
			if len(pending) == 0 {
				return
			}
			active, hadIngressObserver := b.ingressObserverState()
			if ctx.Err() != nil && hadIngressObserver {
				b.walMu.Lock()
				wrote, err := appendReceiveWALNotificationsLocked(b.receiveWALPath(), probedAccount, pending, b.logger)
				if err != nil {
					b.logger.Warn().Err(err).Msg("Failed to persist shutdown-drained Signal batch to WAL")
					b.walMu.Unlock()
					if active {
						if batchErr := b.handleDaemonReceiveBatch(probedAccount, pending); batchErr != nil {
							b.logger.Debug().Err(batchErr).Msg("Failed fallback processing of shutdown-drained Signal batch")
						}
					} else {
						b.walMu.Lock()
						b.retainMemoryWALNotificationsLocked(probedAccount, pending)
						b.walRetained.Store(true)
						b.walMu.Unlock()
					}
				} else {
					if wrote {
						b.walRetained.Store(true)
					}
					b.walMu.Unlock()
				}
			} else if err := b.handleDaemonReceiveBatch(probedAccount, pending); err != nil {
				b.logger.Debug().Err(err).Msg("Failed to process Signal daemon receive batch during exit drain")
			}
			pending = pending[:0]
		}
		for notif := range notifications {
			pending = append(pending, notif)
			if len(pending) >= 32 {
				flushPending()
			}
		}
		flushPending()
		<-closeDone
		return exitFn()
	}

	subCtx, subCancel := context.WithTimeout(ctx, daemonSubscribeTimeout)
	subRes, subErr := daemon.Call(subCtx, "subscribeReceive", map[string]any{"account": probedAccount})
	subCancel()
	if subErr == nil {
		subErr = json.Unmarshal(subRes, &subID)
	}
	// If subscribeReceive was sent over the pipe (not confirmed pre-write),
	// drain notifications through EOF on cancel/error so nothing in flight drops.
	mayHaveSubscribed := !isDaemonPreWriteError(subErr)
	if subErr == nil {
		subscribed = true
	}
	if ctx.Err() != nil {
		if mayHaveSubscribed {
			return shutdownAndDrain(canceledExit, subscribed)
		}
		return canceledExit()
	}
	if subErr != nil {
		stderr := daemon.StderrText()
		failFn := func() PollerExit {
			return b.failReceiveLoopTransient(
				token,
				commandError("subscribe Signal receive", subErr, []byte(stderr)),
				cleanSignalCommandOutput(subErr, []byte(stderr)),
			)
		}
		if mayHaveSubscribed {
			return shutdownAndDrain(failFn, false)
		}
		return failFn()
	}

	subActive := true
	lastSubscribeAt := time.Now()
	b.markReceiveConnected(probedAccount, requestSync, run)

	heartbeatTicker := time.NewTicker(daemonHeartbeatInterval)
	defer heartbeatTicker.Stop()

	var walRetryTimer *time.Timer
	var walRetryC <-chan time.Time
	walRetryDelay := walRetryInitialDelay
	syncWALRetryTimer := func(reset bool) {
		if !b.walRetained.Load() {
			if walRetryTimer != nil {
				if !walRetryTimer.Stop() {
					select {
					case <-walRetryTimer.C:
					default:
					}
				}
				walRetryTimer = nil
			}
			walRetryC = nil
			walRetryDelay = walRetryInitialDelay
			return
		}
		if reset || walRetryTimer == nil {
			if walRetryTimer == nil {
				walRetryTimer = time.NewTimer(walRetryDelay)
			} else {
				if !walRetryTimer.Stop() {
					select {
					case <-walRetryTimer.C:
					default:
					}
				}
				walRetryTimer.Reset(walRetryDelay)
			}
			walRetryC = walRetryTimer.C
		}
	}
	defer func() {
		if walRetryTimer != nil {
			walRetryTimer.Stop()
		}
	}()
	syncWALRetryTimer(true)

	stderrPoisonStreak := 0
	notifPoisonStreak := 0
	consecutiveAccountInvalid := 0
	receiveExceptionStreak := 0
	var lastReceiveException error

	for {
		// Prioritize cancellation over buffered notifications so shutdown enters
		// shutdownAndDrain deterministically even when notifications is ready.
		if ctx.Err() != nil {
			return shutdownAndDrain(canceledExit, subActive)
		}
		select {
		case <-ctx.Done():
			return shutdownAndDrain(canceledExit, subActive)

		case notif, ok := <-notifications:
			if !ok {
				if ctx.Err() != nil {
					return canceledExit()
				}
				if delta := daemon.ConsumePoisonCount(); delta > 0 {
					stderrPoisonStreak += delta
				}
				if max(stderrPoisonStreak, notifPoisonStreak) >= receivePoisonLimit {
					return b.parkReceivePoison(token)
				}
				waitErr, stderr := daemon.WaitError(), daemon.StderrText()
				return b.failReceiveLoopTransient(token, commandError("Signal daemon exited", waitErr, []byte(stderr)), cleanSignalCommandOutput(waitErr, []byte(stderr)))
			}
			batch := drainReceiveNotifications(notif, notifications, 32)
			var parkPoison, parkInvalid, failReceiveStreak bool
			var invalidErr error
			stderrDelta := daemon.ConsumePoisonCount()
			lastHealthyIdx := -1
			lastPoisonIdx := -1
			for i, item := range batch {
				if item.Exception == "" {
					if len(bytes.TrimSpace(item.Line)) > 0 {
						lastHealthyIdx = i
						stderrPoisonStreak = 0
						notifPoisonStreak = 0
						consecutiveAccountInvalid = 0
						receiveExceptionStreak = 0
						lastReceiveException = nil
						parkPoison = false
						parkInvalid = false
						failReceiveStreak = false
						invalidErr = nil
					}
					continue
				}
				if item.HasSubscription && (!subActive || item.Subscription != subID) {
					b.logger.Debug().
						Int("subscription", item.Subscription).
						Int("active_subscription", subID).
						Bool("sub_active", subActive).
						Str("exception", item.Exception).
						Msg("Ignoring Signal daemon receive exception for non-active subscription")
					continue
				}
				excErr := errors.New(item.Exception)
				if signalReceivePoisonFingerprint(excErr, nil) == signalGetSenderPoisonFingerprint {
					lastPoisonIdx = i
					notifPoisonStreak++
					continue
				}
				if isSignalAccountInvalid(excErr, nil) {
					consecutiveAccountInvalid++
					invalidErr = excErr
					if consecutiveAccountInvalid >= receiveAccountInvalidLimit {
						parkInvalid = true
					}
					continue
				}
				receiveExceptionStreak++
				lastReceiveException = excErr
				b.logger.Warn().Err(excErr).Int("streak", receiveExceptionStreak).Msg("Signal daemon receive notification error")
				if receiveExceptionStreak >= receiveExceptionLimit {
					failReceiveStreak = true
				}
			}
			if stderrDelta > 0 && (lastHealthyIdx == -1 || lastPoisonIdx > lastHealthyIdx) {
				stderrPoisonStreak += stderrDelta
			}
			if max(stderrPoisonStreak, notifPoisonStreak) >= receivePoisonLimit {
				parkPoison = true
			}
			if err := b.handleDaemonReceiveBatch(probedAccount, batch); err != nil {
				b.logger.Debug().Err(err).Msg("Failed to process Signal daemon receive batch")
			}
			syncWALRetryTimer(false)
			if parkPoison {
				return shutdownAndDrain(func() PollerExit { return b.parkReceivePoison(token) }, false)
			}
			if parkInvalid {
				return shutdownAndDrain(func() PollerExit { return b.parkReceiveAccountInvalid(token, invalidErr, nil) }, false)
			}
			if failReceiveStreak {
				return shutdownAndDrain(func() PollerExit {
					return b.failReceiveLoopTransient(
						token,
						commandError("receive Signal messages", lastReceiveException, nil),
						lastReceiveException.Error(),
					)
				}, false)
			}
			if run != nil {
				run.beat("receive_batch")
			}

		case <-walRetryC:
			if active, _ := b.ingressObserverState(); active {
				b.drainReceiveWAL(probedAccount)
			}
			if b.walRetained.Load() {
				if walRetryDelay < daemonHeartbeatInterval {
					walRetryDelay = min(walRetryDelay*2, daemonHeartbeatInterval)
				}
				syncWALRetryTimer(true)
			} else {
				syncWALRetryTimer(false)
			}

		case <-heartbeatTicker.C:
			b.maybeSweepTmp()
			if delta := daemon.ConsumePoisonCount(); delta > 0 {
				stderrPoisonStreak += delta
				if max(stderrPoisonStreak, notifPoisonStreak) >= receivePoisonLimit {
					return shutdownAndDrain(func() PollerExit { return b.parkReceivePoison(token) }, false)
				}
			}
			hbCtx, hbCancel := context.WithTimeout(ctx, daemonHeartbeatTimeout)
			res, hbErr := daemon.Call(hbCtx, "listAccounts", nil)
			hbCancel()
			if ctx.Err() != nil {
				continue
			}
			if hbErr == nil && matchProbedAccount(parseSignalAccounts(res), probedAccount) == "" {
				hbErr = fmt.Errorf("Signal account %s is no longer active in daemon", probedAccount)
			}
			if hbErr == nil && canUnsubscribe && daemonSubscriptionRenewEvery > 0 && (!subActive || time.Since(lastSubscribeAt) >= daemonSubscriptionRenewEvery) {
				nextSubID, nextSubActive, renewed, channelClosed, renewErr := b.renewDaemonSubscription(ctx, daemon, subID, subActive, probedAccount, notifications, syncWALRetryTimer)
				if ctx.Err() != nil {
					continue
				}
				subActive = nextSubActive
				subscribed = nextSubActive
				if channelClosed {
					waitErr, stderr := daemon.WaitError(), daemon.StderrText()
					return b.failReceiveLoopTransient(
						token,
						commandError("Signal daemon exited", waitErr, []byte(stderr)),
						cleanSignalCommandOutput(waitErr, []byte(stderr)),
					)
				}
				if renewErr != nil {
					hbErr = renewErr
				} else if renewed {
					subID = nextSubID
					lastSubscribeAt = time.Now()
				}
			}
			if hbErr != nil {
				stderr := daemon.StderrText()
				return shutdownAndDrain(func() PollerExit {
					return b.failReceiveLoopTransient(
						token,
						commandError("Signal daemon heartbeat", hbErr, []byte(stderr)),
						cleanSignalCommandOutput(hbErr, []byte(stderr)),
					)
				}, false)
			}
			if run != nil {
				run.beat("daemon_heartbeat")
			}
		}
	}
}

func (b *Bridge) probeDaemonWithRetry(
	ctx context.Context,
	account string,
	run *pollerRun,
) (SignalDaemon, string, error) {
	var lastErr error
	for attempt := 0; ; attempt++ {
		if ctx.Err() != nil {
			return nil, "", ctx.Err()
		}
		daemon, err := startSignalDaemon(ctx, b.configDir, b.logger)
		if err == nil {
			attemptCtx, cancelAttempt := context.WithTimeout(ctx, accountProbeAttemptTimeout)
			res, listErr := daemon.Call(attemptCtx, "listAccounts", nil)
			cancelAttempt()
			if ctx.Err() != nil {
				b.closeDaemon(daemon)
				return nil, "", ctx.Err()
			}
			if listErr == nil {
				if probed := matchProbedAccount(parseSignalAccounts(res), account); probed != "" {
					return daemon, probed, nil
				}
			}
			stderr := daemon.StderrText()
			if listErr != nil {
				lastErr = commandError("list Signal accounts", listErr, []byte(stderr))
			} else if isSignalAccountInvalid(nil, []byte(stderr)) {
				lastErr = commandError("list Signal accounts", nil, []byte(stderr))
			} else {
				lastErr = nil
			}
			b.closeDaemon(daemon)
		} else {
			if ctx.Err() != nil {
				return nil, "", ctx.Err()
			}
			lastErr = err
		}

		if attempt >= len(accountProbeRetryDelays) {
			return nil, "", lastErr
		}
		event := b.logger.Warn().Int("attempt", attempt+1)
		if lastErr != nil {
			event = event.Err(lastErr)
		}
		event.Msg("Signal daemon account probe came up empty; retrying before classifying")
		if run != nil {
			run.beat("account_probe_retry")
		}
		timer := time.NewTimer(accountProbeRetryDelays[attempt])
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, "", ctx.Err()
		case <-timer.C:
		}
	}
}

func isDaemonTimeoutError(err error) bool {
	return err != nil && !isDaemonPreWriteError(err) && !errors.Is(err, net.ErrClosed) &&
		(errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded))
}

func isUnknownSubscriptionError(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "unknown subscription id")
}

func (b *Bridge) renewDaemonSubscription(
	ctx context.Context,
	daemon SignalDaemon,
	subID int,
	subActive bool,
	probedAccount string,
	notifications <-chan daemonReceiveNotification,
	syncWALRetryTimer func(bool),
) (int, bool, bool, bool, error) {
	if subActive {
		unsubCtx, unsubCancel := context.WithTimeout(ctx, daemonHeartbeatTimeout)
		_, unsubErr := daemon.Call(unsubCtx, "unsubscribeReceive", map[string]any{
			"subscription": subID,
			"account":      probedAccount,
		})
		unsubCancel()
		if ctx.Err() != nil {
			return subID, subActive, false, false, ctx.Err()
		}
		if unsubErr != nil {
			switch {
			case isDaemonTimeoutError(unsubErr):
				// signal-cli removes subID immediately upon receiving unsubscribeReceive
				// before waiting for an in-hand handler to finish, so treat subID as
				// ended rather than retrying unsubscribeReceive(subID).
				b.logger.Warn().Err(unsubErr).Int("subscription", subID).Msg("Signal daemon subscription renewal timed out on unsubscribeReceive; treating old subscription as ended and re-subscribing")
				subActive = false
			case isUnknownSubscriptionError(unsubErr):
				b.logger.Debug().Err(unsubErr).Int("subscription", subID).Msg("Signal daemon subscription already inactive on unsubscribeReceive; re-subscribing")
				subActive = false
			default:
				return subID, subActive, false, false, unsubErr
			}
		} else {
			subActive = false
		}
	}

	flushErrCh := make(chan error, 1)
	flushCtx, flushCancel := context.WithTimeout(ctx, daemonFlushTimeout)
	defer flushCancel()
	go func() {
		flushErrCh <- daemon.FlushNotifications(flushCtx)
	}()

	var drained []daemonReceiveNotification
	var renewErr error
	for flushing := true; flushing; {
		select {
		case notif, ok := <-notifications:
			if !ok {
				flushCancel()
				<-flushErrCh
				if len(drained) > 0 {
					_ = b.handleDaemonReceiveBatch(probedAccount, drained)
					syncWALRetryTimer(false)
				}
				return subID, false, false, true, nil
			}
			drained = append(drained, notif)
			if len(drained) >= 32 {
				_ = b.handleDaemonReceiveBatch(probedAccount, drained)
				syncWALRetryTimer(false)
				drained = drained[:0]
			}
		case flushErr := <-flushErrCh:
			flushing = false
			if flushErr != nil && ctx.Err() == nil {
				if isDaemonTimeoutError(flushErr) {
					b.logger.Warn().Err(flushErr).Int("subscription", subID).Msg("Timed out flushing queued notifications during Signal subscription renewal; continuing to re-subscribe")
				} else {
					renewErr = flushErr
				}
			}
		}
	}
	if len(drained) > 0 {
		_ = b.handleDaemonReceiveBatch(probedAccount, drained)
		syncWALRetryTimer(false)
	}
	if renewErr != nil || ctx.Err() != nil {
		if ctx.Err() != nil {
			return subID, false, false, false, ctx.Err()
		}
		return subID, false, false, false, renewErr
	}

	subRenewCtx, subRenewCancel := context.WithTimeout(ctx, daemonSubscribeTimeout)
	newRes, newSubErr := daemon.Call(subRenewCtx, "subscribeReceive", map[string]any{"account": probedAccount})
	subRenewCancel()
	if ctx.Err() != nil {
		return subID, false, false, false, ctx.Err()
	}
	var nextSubID int
	if newSubErr == nil {
		newSubErr = json.Unmarshal(newRes, &nextSubID)
	}
	if newSubErr != nil {
		return subID, false, false, false, newSubErr
	}
	return nextSubID, true, true, false, nil
}

func (b *Bridge) refreshStartupMetadata(ctx context.Context, account string) error {
	var contactsErr, groupsErr error
	contactsOK, groupsOK := false, false
	for attempt := 0; attempt < 2; attempt++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !contactsOK {
			contactsErr = b.refreshContactsContext(ctx, account)
			contactsOK = contactsErr == nil
		}
		if !groupsOK {
			groupsErr = b.refreshGroupNamesContext(ctx, account)
			groupsOK = groupsErr == nil
		}
		if contactsOK && groupsOK {
			return nil
		}
		if attempt == 0 && ctx.Err() == nil {
			timer := time.NewTimer(100 * time.Millisecond)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	b.mu.RLock()
	hasWarmContacts := b.contactsLoaded
	hasWarmGroups := b.groupsLoaded
	b.mu.RUnlock()
	if (contactsOK || hasWarmContacts) && (groupsOK || b.store == nil || hasWarmGroups) {
		lastErr := groupsErr
		if contactsErr != nil {
			lastErr = contactsErr
		}
		b.logger.Warn().Err(lastErr).Msg("Failed to refresh Signal metadata; continuing with warm cached contacts/groups")
		return nil
	}
	if contactsErr != nil {
		return contactsErr
	}
	return groupsErr
}

func (b *Bridge) closeDaemon(daemon SignalDaemon) {
	ctx, cancel := context.WithTimeout(context.Background(), daemonStopGrace+daemonFlushTimeout)
	_ = daemon.Close(ctx)
	cancel()
}

func (b *Bridge) closeDaemonForDrain(daemon SignalDaemon) {
	ctx, cancel := context.WithTimeout(context.Background(), daemonStopGrace+daemonFlushTimeout)
	defer cancel()
	if drainer, ok := daemon.(interface{ closeTransportAndWaitReader(context.Context) error }); ok {
		_ = drainer.closeTransportAndWaitReader(ctx)
		return
	}
	_ = daemon.Close(ctx)
}

func drainReceiveNotifications(first daemonReceiveNotification, ch <-chan daemonReceiveNotification, limit int) []daemonReceiveNotification {
	batch := []daemonReceiveNotification{first}
	for len(batch) < limit {
		select {
		case extra, ok := <-ch:
			if !ok {
				return batch
			}
			batch = append(batch, extra)
		default:
			return batch
		}
	}
	return batch
}

func (b *Bridge) handleDaemonReceiveBatch(account string, batch []daemonReceiveNotification) error {
	if len(batch) == 0 {
		return nil
	}
	b.walMu.Lock()
	defer b.walMu.Unlock()

	walPath := b.receiveWALPath()
	wrote, appendErr := appendReceiveWALNotificationsLocked(walPath, account, batch, b.logger)
	if appendErr != nil {
		b.logger.Warn().Err(appendErr).Msg("Failed to persist signal-cli daemon batch to WAL — trying direct ingress with in-memory fallback")
	}
	if !wrote {
		return nil
	}
	// If a durable v2 observer was detached ahead of poller Stop (e.g.
	// run.coordinate unregistering or Supervisor retiring a generation), keep
	// the batch in the WAL (or in-memory fallback if disk WAL append failed).
	if active, hadObserver := b.ingressObserverState(); hadObserver && !active {
		if appendErr != nil {
			b.retainMemoryWALNotificationsLocked(account, batch)
		}
		b.walRetained.Store(true)
		return nil
	}
	hadPriorRetained := b.walRetained.Load() || len(b.walMemory) > 0
	batchRejected := false
	var unpersisted []daemonReceiveNotification
	for _, item := range batch {
		line := bytes.TrimSpace(item.Line)
		if len(line) == 0 {
			continue
		}
		rejectBefore := b.ingressRejected.Load()
		if _, err := b.processReceiveLineWithFailures(account, line, true, item.AttachmentErrors); err != nil {
			b.logger.Debug().Err(err).Msg("Failed to process Signal daemon receive payload")
		}
		if b.shouldPreserveWAL(rejectBefore) {
			batchRejected = true
			if appendErr != nil {
				unpersisted = append(unpersisted, item)
			}
		}
	}
	if len(unpersisted) > 0 {
		b.retainMemoryWALNotificationsLocked(account, unpersisted)
	}
	if batchRejected || hadPriorRetained || len(b.walMemory) > 0 {
		b.walRetained.Store(true)
	} else if appendErr == nil {
		_ = os.Remove(walPath)
	}
	return nil
}

// --- JSON-RPC 2.0 NDJSON client --------------------------------------------

type daemonPreWriteError struct {
	err error
}

func (e daemonPreWriteError) Error() string { return e.err.Error() }
func (e daemonPreWriteError) Unwrap() error { return e.err }

func wrapDaemonPreWriteError(err error) error {
	if err == nil {
		return nil
	}
	var existing daemonPreWriteError
	if errors.As(err, &existing) {
		return err
	}
	return daemonPreWriteError{err: err}
}

func isDaemonPreWriteError(err error) bool {
	var pre daemonPreWriteError
	return errors.As(err, &pre)
}

type jsonRPCRequest struct {
	JSONRPC string `json:"jsonrpc"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
	ID      string `json:"id"`
}

type jsonRPCMessage struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *jsonRPCError   `json:"error,omitempty"`
}

type jsonRPCError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *jsonRPCError) Error() string {
	if msg := strings.TrimSpace(e.Message); msg != "" {
		return msg
	}
	return fmt.Sprintf("signal-cli JSON-RPC error %d", e.Code)
}

type pendingRPCCall struct {
	ch   chan rpcCallResult
	done chan struct{}
}

type rpcCallResult struct {
	result json.RawMessage
	err    error
}

type queuedNotification struct {
	params  json.RawMessage
	barrier chan struct{}
}

type jsonRPCConn struct {
	conn      rpcTransport
	configDir string
	tracker   *daemonStderrTracker
	logger    zerolog.Logger

	writeSem    chan struct{}
	writeClosed atomic.Bool
	nextID      atomic.Uint64
	pendingMu   sync.Mutex
	pending     map[string]*pendingRPCCall

	// Decouple reading from receiveCh/stderr waits so bursty receive traffic
	// never blocks concurrent RPC responses on readLoop.
	queueMu      sync.Mutex
	rawQueue     []queuedNotification
	readClosed   bool
	queueWake    chan struct{}
	receiveCh    chan daemonReceiveNotification
	readerDoneCh chan struct{}
	forwardDone  chan struct{}
	closedCh     chan struct{}
	closeOnce    sync.Once

	writeShutdownOnce sync.Once
	writeShutdownDone chan struct{}
}

func newJSONRPCConn(conn rpcTransport, configDir string, tracker *daemonStderrTracker) *jsonRPCConn {
	return newJSONRPCConnWithLogger(conn, configDir, tracker, zerolog.Nop())
}

func newJSONRPCConnWithLogger(conn rpcTransport, configDir string, tracker *daemonStderrTracker, logger zerolog.Logger) *jsonRPCConn {
	c := &jsonRPCConn{
		conn:              conn,
		configDir:         configDir,
		tracker:           tracker,
		logger:            logger,
		writeSem:          make(chan struct{}, 1),
		pending:           make(map[string]*pendingRPCCall),
		queueWake:         make(chan struct{}, 1),
		receiveCh:         make(chan daemonReceiveNotification, 64),
		readerDoneCh:      make(chan struct{}),
		forwardDone:       make(chan struct{}),
		closedCh:          make(chan struct{}),
		writeShutdownDone: make(chan struct{}),
	}
	go c.readLoop()
	go c.forwardLoop()
	return c
}

func (c *jsonRPCConn) ReceiveNotifications() <-chan daemonReceiveNotification { return c.receiveCh }

func (c *jsonRPCConn) failPending(err error) {
	c.pendingMu.Lock()
	pending := c.pending
	c.pending = nil
	c.pendingMu.Unlock()
	for _, p := range pending {
		p.ch <- rpcCallResult{err: err}
		close(p.done)
	}
}

func (c *jsonRPCConn) wakeForwarder() {
	select {
	case c.queueWake <- struct{}{}:
	default:
	}
}

func (c *jsonRPCConn) markReadClosed() {
	c.queueMu.Lock()
	c.readClosed = true
	c.queueMu.Unlock()
	c.wakeForwarder()
}

func (c *jsonRPCConn) FlushNotifications(ctx context.Context) error {
	if c == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	barrier := make(chan struct{})
	c.queueMu.Lock()
	select {
	case <-c.closedCh:
		c.queueMu.Unlock()
		return net.ErrClosed
	default:
	}
	c.rawQueue = append(c.rawQueue, queuedNotification{barrier: barrier})
	c.queueMu.Unlock()
	c.wakeForwarder()
	select {
	case <-barrier:
		return nil
	case <-c.forwardDone:
		return nil
	case <-c.closedCh:
		return net.ErrClosed
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *jsonRPCConn) beginWriteShutdown(stdio *stdioTransport) {
	c.writeClosed.Store(true)
	if stdio != nil {
		_ = stdio.CloseWrite()
		return
	}
	if cw, ok := c.conn.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
		return
	}
	if c.conn != nil {
		_ = c.conn.Close()
	}
}

func (c *jsonRPCConn) startWriteShutdown(stdio *stdioTransport) <-chan struct{} {
	c.writeClosed.Store(true)
	c.writeShutdownOnce.Do(func() {
		done := c.writeShutdownDone
		if done == nil {
			done = make(chan struct{})
			c.writeShutdownDone = done
		}
		go func() {
			c.beginWriteShutdown(stdio)
			close(done)
		}()
	})
	return c.writeShutdownDone
}

func (c *jsonRPCConn) abortWriteStream() {
	c.startWriteShutdown(nil)
}

// waitReaderAndClose stops accepting writes and waits for readLoop to hit EOF
// so in-flight RPC responses and buffered notifications flush completely
// before any forced read close (reserved only if ctx expires).
func (c *jsonRPCConn) waitReaderAndClose(ctx context.Context, stdio *stdioTransport) {
	c.startWriteShutdown(stdio)
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case <-c.readerDoneCh:
	case <-ctx.Done():
		if stdio != nil {
			_ = stdio.CloseRead()
		} else if cr, ok := c.conn.(interface{ CloseRead() error }); ok {
			_ = cr.CloseRead()
		} else if c.conn != nil {
			go func() { _ = c.conn.Close() }()
		}
		<-c.readerDoneCh
	}
}

func (c *jsonRPCConn) finishForwardAndClose(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case <-c.forwardDone:
	case <-ctx.Done():
	}
	_ = c.Close()
}

func (c *jsonRPCConn) Close() error {
	var err error
	c.closeOnce.Do(func() {
		c.writeClosed.Store(true)
		close(c.closedCh)
		if cr, ok := c.conn.(interface{ CloseRead() error }); ok {
			err = cr.CloseRead()
		}
		if c.conn != nil {
			closeErrCh := make(chan error, 1)
			go func() {
				closeErrCh <- c.conn.Close()
			}()
			closeTimer := time.NewTimer(daemonPipeDrainGrace)
			select {
			case closeErr := <-closeErrCh:
				closeTimer.Stop()
				err = errors.Join(err, closeErr)
			case <-closeTimer.C:
				c.logger.Warn().Str("config_dir", c.configDir).Msg("Timed out waiting for Signal JSON-RPC transport Close; blocked pipe write or stdin handle may outlive restart")
			}
		}
		c.failPending(net.ErrClosed)
		c.wakeForwarder()
	})
	return err
}

func (c *jsonRPCConn) removePending(id string) {
	c.pendingMu.Lock()
	var p *pendingRPCCall
	if c.pending != nil {
		p = c.pending[id]
		delete(c.pending, id)
	}
	c.pendingMu.Unlock()
	if p != nil {
		close(p.done)
	}
}

func (c *jsonRPCConn) removePendingWithError(id string, err error) {
	c.pendingMu.Lock()
	var p *pendingRPCCall
	if c.pending != nil {
		p = c.pending[id]
		delete(c.pending, id)
	}
	c.pendingMu.Unlock()
	if p != nil {
		p.ch <- rpcCallResult{err: err}
		close(p.done)
	}
}

func (c *jsonRPCConn) Call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	res, _, err := c.callInternal(ctx, method, params, false)
	return res, err
}

// CallTracked behaves like Call, except when ctx expires/cancels after the
// request write has started (or remains in flight on a non-deadline pipe): it
// keeps the pending reply waiter registered and returns a done channel that
// closes once the JSON-RPC reply arrives, the write fails, or the connection
// closes.
func (c *jsonRPCConn) CallTracked(ctx context.Context, method string, params any) (json.RawMessage, <-chan struct{}, error) {
	return c.callInternal(ctx, method, params, true)
}

func (c *jsonRPCConn) callInternal(ctx context.Context, method string, params any, keepWaiterOnTimeout bool) (json.RawMessage, <-chan struct{}, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, wrapDaemonPreWriteError(err)
	}
	if c.writeClosed.Load() {
		return nil, nil, wrapDaemonPreWriteError(net.ErrClosed)
	}

	id := strconv.FormatUint(c.nextID.Add(1), 10)
	entry := &pendingRPCCall{
		ch:   make(chan rpcCallResult, 1),
		done: make(chan struct{}),
	}
	c.pendingMu.Lock()
	if c.pending == nil || c.writeClosed.Load() {
		c.pendingMu.Unlock()
		return nil, nil, wrapDaemonPreWriteError(net.ErrClosed)
	}
	c.pending[id] = entry
	c.pendingMu.Unlock()

	reqBytes, err := json.Marshal(jsonRPCRequest{JSONRPC: "2.0", Method: method, Params: params, ID: id})
	if err != nil {
		c.removePending(id)
		return nil, nil, wrapDaemonPreWriteError(err)
	}
	keepOpenOnZeroTimeout := method == "sendTyping"
	var onAsyncWriteErr func(error)
	if keepWaiterOnTimeout {
		onAsyncWriteErr = func(werr error) {
			c.removePendingWithError(id, werr)
		}
	}
	writeInFlight, writeErr := c.writeRequest(ctx, reqBytes, keepOpenOnZeroTimeout, onAsyncWriteErr)
	if writeErr != nil {
		if writeInFlight && keepWaiterOnTimeout {
			return nil, entry.done, writeErr
		}
		c.removePending(id)
		return nil, nil, writeErr
	}

	select {
	case res := <-entry.ch:
		return res.result, nil, res.err
	case <-ctx.Done():
		select {
		case res := <-entry.ch:
			return res.result, nil, res.err
		default:
		}
		if keepWaiterOnTimeout {
			return nil, entry.done, ctx.Err()
		}
		c.removePending(id)
		return nil, nil, ctx.Err()
	case <-c.readerDoneCh:
		select {
		case res := <-entry.ch:
			return res.result, nil, res.err
		default:
		}
		c.removePending(id)
		return nil, nil, net.ErrClosed
	case <-c.closedCh:
		select {
		case res := <-entry.ch:
			return res.result, nil, res.err
		default:
		}
		c.removePending(id)
		return nil, nil, net.ErrClosed
	}
}

func isWriteDeadlineError(err error) bool {
	return errors.Is(err, os.ErrDeadlineExceeded) || errors.Is(err, context.DeadlineExceeded)
}

func resolveWriteRequestError(ctx context.Context, timedOut, hasDeadline bool, writeErr error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if timedOut {
		if hasDeadline {
			return context.DeadlineExceeded
		}
		return os.ErrDeadlineExceeded
	}
	if hasDeadline && errors.Is(writeErr, os.ErrDeadlineExceeded) {
		return context.DeadlineExceeded
	}
	return writeErr
}

func (c *jsonRPCConn) writeRequest(ctx context.Context, reqBytes []byte, keepOpenOnZeroTimeout bool, onAsyncWriteErr func(error)) (bool, error) {
	if c.writeClosed.Load() {
		return false, wrapDaemonPreWriteError(net.ErrClosed)
	}
	payload := append(bytes.Clone(reqBytes), '\n')
	select {
	case c.writeSem <- struct{}{}:
	case <-ctx.Done():
		return false, wrapDaemonPreWriteError(ctx.Err())
	case <-c.readerDoneCh:
		return false, wrapDaemonPreWriteError(net.ErrClosed)
	case <-c.closedCh:
		return false, wrapDaemonPreWriteError(net.ErrClosed)
	}
	var semOnce sync.Once
	semHeld := true
	releaseSem := func() {
		semOnce.Do(func() {
			<-c.writeSem
		})
	}
	defer func() {
		if semHeld {
			releaseSem()
		}
	}()

	if c.writeClosed.Load() {
		return false, wrapDaemonPreWriteError(net.ErrClosed)
	}
	if err := ctx.Err(); err != nil {
		return false, wrapDaemonPreWriteError(err)
	}
	deadline, hasDeadline := ctx.Deadline()
	if !hasDeadline {
		deadline = time.Now().Add(daemonHeartbeatTimeout)
	}
	// Set the initial deadline BEFORE registering AfterFunc so a concurrent
	// cancel callback setting time.Now() can never be overwritten by deadline.
	deadlineErr := c.conn.SetWriteDeadline(deadline)
	var n int
	var writeErr error
	skipAbort := false
	timedOut := false
	if deadlineErr == nil {
		var armed atomic.Bool
		armed.Store(true)
		afterDone := make(chan struct{})
		stopAfter := context.AfterFunc(ctx, func() {
			if armed.Swap(false) {
				_ = c.conn.SetWriteDeadline(time.Now())
			}
			close(afterDone)
		})
		n, writeErr = c.conn.Write(payload)
		if !stopAfter() {
			<-afterDone
		} else {
			armed.Store(false)
		}
		if writeErr == nil {
			_ = c.conn.SetWriteDeadline(time.Time{})
			return false, nil
		}
		// Best-effort typing requests time out or cancel often when signal-cli falls behind;
		// if nothing was written before the deadline/cancel, keep shared stdin open so ordinary sends survive.
		if n == 0 && keepOpenOnZeroTimeout && isWriteDeadlineError(writeErr) {
			_ = c.conn.SetWriteDeadline(time.Time{})
			return false, wrapDaemonPreWriteError(resolveWriteRequestError(ctx, false, hasDeadline, writeErr))
		}
	} else {
		type writeRes struct {
			n   int
			err error
		}
		writeCh := make(chan writeRes, 1)
		var asyncMu sync.Mutex
		asyncErrArmed := false
		go func() {
			wn, werr := c.conn.Write(payload)
			releaseSem()
			asyncMu.Lock()
			armed := asyncErrArmed
			writeCh <- writeRes{n: wn, err: werr}
			asyncMu.Unlock()
			if armed && werr != nil && onAsyncWriteErr != nil {
				onAsyncWriteErr(werr)
			}
		}()
		var timer *time.Timer
		var timerC <-chan time.Time
		if !hasDeadline {
			rem := time.Until(deadline)
			if rem < 0 {
				rem = 0
			}
			timer = time.NewTimer(rem)
			timerC = timer.C
		}
		stopTimer := func() {
			if timer != nil {
				timer.Stop()
			}
		}
		canceled := false
		select {
		case res := <-writeCh:
			stopTimer()
			n, writeErr = res.n, res.err
			if writeErr == nil {
				return false, nil
			}
		case <-ctx.Done():
			stopTimer()
			canceled = true
		case <-timerC:
			timedOut = true
		}
		if canceled || timedOut {
			// Check whether Write finished right as timeout/cancel fired before
			// tearing down the write stream, and release writeSem before closing
			// so a synchronous pipe blocked on a full buffer cannot stall callers.
			select {
			case res := <-writeCh:
				n, writeErr = res.n, res.err
				if writeErr == nil {
					if !timedOut || hasDeadline {
						return false, nil
					}
					writeErr = os.ErrDeadlineExceeded
				}
			default:
				if keepOpenOnZeroTimeout {
					// On transports without write deadlines (e.g. Windows os.Pipe fallback),
					// let a typing write finish rather than closing daemon stdin; keep writeSem
					// held by the writer goroutine until Write returns so framing stays intact.
					asyncMu.Lock()
					select {
					case res := <-writeCh:
						asyncMu.Unlock()
						n, writeErr = res.n, res.err
						if writeErr == nil {
							if !timedOut || hasDeadline {
								return false, nil
							}
							writeErr = os.ErrDeadlineExceeded
						}
					default:
						asyncErrArmed = true
						semHeld = false
						asyncMu.Unlock()
						return true, resolveWriteRequestError(ctx, timedOut, hasDeadline, nil)
					}
				} else {
					c.writeClosed.Store(true)
					semHeld = false
					releaseSem()
					skipAbort = true
					c.abortWriteStream()
					abortWait := time.NewTimer(daemonPipeAbortWait)
					select {
					case res := <-writeCh:
						abortWait.Stop()
						n, writeErr = res.n, res.err
						if writeErr == nil && (!timedOut || hasDeadline) && ctx.Err() == nil {
							return false, nil
						}
					case <-abortWait.C:
						// Blocked synchronous pipe WriteFile: unknown bytes in flight
						// must not be reported as pre-write.
						n = -1
					}
				}
			}
		}
	}

	// Close only the write side so readLoop keeps draining unread stdout frames
	// and responses through EOF instead of discarding buffered data.
	if !skipAbort {
		c.abortWriteStream()
	}
	resolvedErr := resolveWriteRequestError(ctx, timedOut, hasDeadline, writeErr)
	if n == 0 {
		return false, wrapDaemonPreWriteError(resolvedErr)
	}
	return false, resolvedErr
}

func (c *jsonRPCConn) readLoop() {
	defer func() {
		c.failPending(net.ErrClosed)
		c.markReadClosed()
		close(c.readerDoneCh)
	}()
	reader := bufio.NewReaderSize(c.conn, 64*1024)
	for {
		line, err := reader.ReadBytes('\n')
		if trimmed := bytes.TrimSpace(line); len(trimmed) > 0 {
			c.dispatchLine(trimmed)
		}
		if err != nil {
			return
		}
	}
}

func (c *jsonRPCConn) nextQueuedItem() (queuedNotification, bool) {
	for {
		c.queueMu.Lock()
		if len(c.rawQueue) > 0 {
			item := c.rawQueue[0]
			c.rawQueue[0] = queuedNotification{}
			c.rawQueue = c.rawQueue[1:]
			if len(c.rawQueue) == 0 && cap(c.rawQueue) > 64 {
				c.rawQueue = nil
			}
			c.queueMu.Unlock()
			return item, false
		}
		readClosed := c.readClosed
		c.queueMu.Unlock()
		if readClosed {
			return queuedNotification{}, true
		}
		select {
		case <-c.queueWake:
		case <-c.closedCh:
			return queuedNotification{}, true
		}
	}
}

func (c *jsonRPCConn) forwardLoop() {
	defer func() {
		c.queueMu.Lock()
		for _, item := range c.rawQueue {
			if item.barrier != nil {
				close(item.barrier)
			}
		}
		c.rawQueue = nil
		c.queueMu.Unlock()
		close(c.receiveCh)
		close(c.forwardDone)
	}()
	for {
		item, done := c.nextQueuedItem()
		if done {
			return
		}
		if item.barrier != nil {
			close(item.barrier)
			continue
		}
		notif := c.buildReceiveNotification(item.params)
		select {
		case c.receiveCh <- notif:
		case <-c.closedCh:
			return
		}
	}
}

func (c *jsonRPCConn) dispatchLine(line []byte) {
	var msg jsonRPCMessage
	if err := json.Unmarshal(line, &msg); err != nil {
		return
	}
	if id, ok := decodeJSONRPCID(msg.ID); ok {
		c.pendingMu.Lock()
		var p *pendingRPCCall
		if c.pending != nil {
			p = c.pending[id]
			delete(c.pending, id)
		}
		c.pendingMu.Unlock()
		if p == nil {
			return
		}
		if msg.Error != nil {
			p.ch <- rpcCallResult{err: msg.Error}
		} else {
			p.ch <- rpcCallResult{result: msg.Result}
		}
		close(p.done)
		return
	}
	if msg.Method == "receive" && len(msg.Params) > 0 {
		c.queueMu.Lock()
		c.rawQueue = append(c.rawQueue, queuedNotification{params: json.RawMessage(bytes.Clone(msg.Params))})
		c.queueMu.Unlock()
		c.wakeForwarder()
	}
}

func decodeJSONRPCID(raw json.RawMessage) (string, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", false
	}
	var s string
	if json.Unmarshal(trimmed, &s) == nil {
		return s, s != ""
	}
	return string(trimmed), true
}

func hasJSONValue(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null"))
}

func decodeRPCExceptionString(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	var s string
	if json.Unmarshal(trimmed, &s) == nil {
		return strings.TrimSpace(s)
	}
	var obj struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	}
	if json.Unmarshal(trimmed, &obj) == nil {
		typ, msg := strings.TrimSpace(obj.Type), strings.TrimSpace(obj.Message)
		switch {
		case typ != "" && msg != "":
			return typ + ": " + msg
		case msg != "":
			return msg
		case typ != "":
			return typ
		}
	}
	return string(trimmed)
}

func parseRPCSubscriptionID(raw json.RawMessage) (int, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return 0, false
	}
	var n int
	if json.Unmarshal(trimmed, &n) == nil {
		return n, true
	}
	var s string
	if json.Unmarshal(trimmed, &s) == nil {
		s = strings.TrimSpace(s)
		if s != "" {
			if parsed, err := strconv.Atoi(s); err == nil {
				return parsed, true
			}
		}
	}
	return 0, false
}

func (c *jsonRPCConn) buildReceiveNotification(params json.RawMessage) daemonReceiveNotification {
	var wrapper struct {
		Subscription json.RawMessage `json:"subscription"`
		Result       json.RawMessage `json:"result"`
		Exception    json.RawMessage `json:"exception"`
	}
	var line []byte
	var exceptionRaw json.RawMessage
	if json.Unmarshal(params, &wrapper) == nil {
		switch {
		case hasJSONValue(wrapper.Result):
			var inner struct {
				Envelope  json.RawMessage `json:"envelope"`
				Exception json.RawMessage `json:"exception"`
			}
			if json.Unmarshal(wrapper.Result, &inner) == nil {
				if hasJSONValue(inner.Exception) {
					exceptionRaw = inner.Exception
				}
				if hasJSONValue(inner.Envelope) {
					line = bytes.TrimSpace(wrapper.Result)
				}
			}
		case hasJSONValue(wrapper.Exception):
			exceptionRaw = wrapper.Exception
		default:
			var bare struct {
				Envelope json.RawMessage `json:"envelope"`
			}
			if json.Unmarshal(params, &bare) == nil && hasJSONValue(bare.Envelope) {
				line = bytes.TrimSpace(params)
			}
		}
	}
	exc := decodeRPCExceptionString(exceptionRaw)
	notif := daemonReceiveNotification{Line: bytes.Clone(line), Exception: exc}
	if sub, ok := parseRPCSubscriptionID(wrapper.Subscription); ok {
		notif.Subscription = sub
		notif.HasSubscription = true
	}
	if c.tracker != nil && len(line) > 0 {
		if _, env, err := ParseReceiveEnvelope("", line); err == nil {
			if missing := c.missingOrIncompleteAttachments(envelopeAttachments(&env)); len(missing) > 0 {
				notif.AttachmentErrors = c.tracker.waitAndTakeForEnvelope(&env, len(missing), daemonAttachmentStderrWait, c.closedCh)
			} else if len(envelopeAttachments(&env)) > 0 {
				notif.AttachmentErrors = c.tracker.takeRecordedForEnvelope(&env)
			}
		}
	}
	return notif
}

func (c *jsonRPCConn) missingAttachmentIDs(ids []string) []string {
	atts := make([]signalAttachment, 0, len(ids))
	for _, id := range ids {
		atts = append(atts, signalAttachment{ID: id})
	}
	return c.missingOrIncompleteAttachments(atts)
}

func (c *jsonRPCConn) missingOrIncompleteAttachments(atts []signalAttachment) []string {
	if len(atts) == 0 {
		return nil
	}
	if c.configDir == "" {
		return envelopeAttachmentIDs(&signalEnvelope{DataMessage: &signalDataMessage{Attachments: atts}})
	}
	attachmentsDir := filepath.Join(c.configDir, "attachments")
	var missing []string
	for _, att := range atts {
		id := strings.TrimSpace(att.ID)
		if id == "" {
			continue
		}
		complete := false
		for _, candidate := range []string{id, sanitizeSignalAttachmentID(id)} {
			base := filepath.Base(candidate)
			if base == "." || base == ".." || base == string(filepath.Separator) || base != candidate {
				continue
			}
			info, err := os.Stat(filepath.Join(attachmentsDir, base))
			if err == nil && info.Mode().IsRegular() && info.Size() > 0 && att.Size != nil && *att.Size > 0 && info.Size() >= *att.Size {
				complete = true
				break
			}
		}
		if !complete {
			missing = append(missing, id)
		}
	}
	return slices.Clip(missing)
}

func extractRPCResponseData(err error) []byte {
	var rpcErr *jsonRPCError
	if !errors.As(err, &rpcErr) || len(bytes.TrimSpace(rpcErr.Data)) == 0 {
		return nil
	}
	var wrapper struct {
		Response json.RawMessage `json:"response"`
	}
	if json.Unmarshal(rpcErr.Data, &wrapper) == nil && len(bytes.TrimSpace(wrapper.Response)) > 0 {
		return wrapper.Response
	}
	return nil
}

func isDaemonPreDispatchRPCError(err error) bool {
	var rpcErr *jsonRPCError
	if !errors.As(err, &rpcErr) {
		return false
	}
	return rpcErr.Code == -32602 || rpcErr.Code == -32601 || rpcErr.Code == -32600
}

// --- Daemon stderr tracker -------------------------------------------------

type daemonStderrTracker struct {
	mu           sync.Mutex
	lines        []string
	attLines     []string
	attActive    bool
	attID        string
	eof          bool
	failures     attachmentDownloadFailures
	failureOrder []string
	failureEvent chan struct{}
	sawGetSender bool
	poisonCount  int
}

func newDaemonStderrTracker() *daemonStderrTracker {
	return &daemonStderrTracker{
		failures:     attachmentDownloadFailures{},
		failureEvent: make(chan struct{}, 1),
	}
}

func (t *daemonStderrTracker) consume(r io.Reader) {
	reader := bufio.NewReaderSize(r, 16*1024)
	for {
		rawLine, err := reader.ReadString('\n')
		if len(rawLine) > 0 {
			t.ingestLine(rawLine)
		}
		if err != nil {
			t.mu.Lock()
			t.finalizeAttLocked()
			t.eof = true
			t.mu.Unlock()
			t.notifyFailureEvent()
			return
		}
	}
}

func (t *daemonStderrTracker) notifyFailureEvent() {
	select {
	case t.failureEvent <- struct{}{}:
	default:
	}
}

func (t *daemonStderrTracker) compactFailureOrderLocked() {
	if len(t.failures) == 0 {
		t.failureOrder = nil
		return
	}
	if len(t.failureOrder) <= max(daemonFailureMaxEntries, len(t.failures)*2) {
		return
	}
	compacted := make([]string, 0, len(t.failures))
	for _, id := range t.failureOrder {
		if _, ok := t.failures[id]; ok {
			compacted = append(compacted, id)
		}
	}
	t.failureOrder = compacted
}

func (t *daemonStderrTracker) recordFailureLocked(id, cause string) {
	if _, exists := t.failures[id]; !exists {
		t.compactFailureOrderLocked()
		for len(t.failures) >= daemonFailureMaxEntries && len(t.failureOrder) > 0 {
			oldest := t.failureOrder[0]
			t.failureOrder[0] = ""
			t.failureOrder = t.failureOrder[1:]
			delete(t.failures, oldest)
		}
		if cap(t.failureOrder) > daemonFailureMaxEntries*2 && len(t.failureOrder) <= daemonFailureMaxEntries {
			compacted := make([]string, len(t.failureOrder))
			copy(compacted, t.failureOrder)
			t.failureOrder = compacted
		}
		t.failureOrder = append(t.failureOrder, id)
	}
	t.failures[id] = cause
}

func (t *daemonStderrTracker) finalizeAttLocked() {
	if len(t.attLines) > 0 {
		for id, cause := range parseAttachmentDownloadFailures([]byte(strings.Join(t.attLines, "\n"))) {
			t.recordFailureLocked(id, cause)
		}
		t.attLines = nil
	}
	t.attActive = false
	t.attID = ""
}

func envMatchesAttachmentID(env *signalEnvelope, remoteID string) bool {
	if remoteID == "" {
		return true
	}
	return len(attachmentDownloadFailures{remoteID: "1"}.forEnvelope(env)) > 0
}

func (t *daemonStderrTracker) ingestLine(rawLine string) {
	line := sanitizeSignalOutput(rawLine)

	t.mu.Lock()

	if line != "" && !strings.HasPrefix(line, "{") {
		t.lines = append(t.lines, line)
		if len(t.lines) > daemonStderrRingCapacity {
			copy(t.lines, t.lines[len(t.lines)-daemonStderrRingCapacity:])
			t.lines = t.lines[:daemonStderrRingCapacity]
		}
	}

	lower := strings.ToLower(strings.NewReplacer(`"`, "", `'`, "").Replace(line))
	trimmedLower := strings.TrimSpace(lower)
	isStackFrame := strings.HasPrefix(trimmedLower, "at ") || strings.HasPrefix(trimmedLower, "...")
	if strings.Contains(lower, "content is null") && (t.sawGetSender || strings.Contains(lower, "getsender")) {
		t.poisonCount++
		t.sawGetSender = false
	} else if !isStackFrame && strings.Contains(lower, "getsender") {
		t.sawGetSender = true
	} else if signalLogLevelPrefix.MatchString(line) && !strings.Contains(lower, "getsender") {
		t.sawGetSender = false
	}

	finalized := false
	if strings.Contains(line, "Failed to download attachment (") {
		if t.attActive {
			t.finalizeAttLocked()
			finalized = true
		}
		t.attActive = true
		if match := signalAttachmentDownloadFailure.FindStringSubmatch(line); match != nil {
			t.attID = sanitizeSignalAttachmentID(strings.TrimSpace(match[1]))
		}
	} else if t.attActive && (strings.HasPrefix(line, "{") || signalLogLevelPrefix.MatchString(line)) {
		t.finalizeAttLocked()
		finalized = true
	}
	if t.attActive && !isStackFrame {
		// Preserve attLines[0] (the attachment failure header) and skip stack
		// frames so multi-thousand-line traces cannot evict the header.
		if len(t.attLines) < 64 {
			t.attLines = append(t.attLines, line)
		}
	}
	t.mu.Unlock()
	if finalized {
		t.notifyFailureEvent()
	}
}

func (t *daemonStderrTracker) waitAndTakeForEnvelope(
	env *signalEnvelope,
	wantCount int,
	wait time.Duration,
	cancelCh <-chan struct{},
) map[string]string {
	if matched, done := t.tryTakeForEnvelope(env, wantCount, false); done {
		return matched
	}
	if wait <= 0 {
		matched, _ := t.tryTakeForEnvelope(env, wantCount, true)
		return matched
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	for {
		select {
		case <-t.failureEvent:
			if matched, done := t.tryTakeForEnvelope(env, wantCount, false); done {
				return matched
			}
		case <-timer.C:
			matched, _ := t.tryTakeForEnvelope(env, wantCount, true)
			return matched
		case <-cancelCh:
			matched, _ := t.tryTakeForEnvelope(env, wantCount, true)
			return matched
		}
	}
}

func (t *daemonStderrTracker) takeRecordedForEnvelope(env *signalEnvelope) map[string]string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.attActive && envMatchesAttachmentID(env, t.attID) {
		t.finalizeAttLocked()
	}
	matched := t.failures.forEnvelope(env)
	if len(matched) == 0 {
		return nil
	}
	for id := range matched {
		delete(t.failures, id)
		if dot := strings.LastIndexByte(id, '.'); dot > 0 {
			delete(t.failures, id[:dot])
		}
	}
	t.compactFailureOrderLocked()
	return matched
}

func (t *daemonStderrTracker) tryTakeForEnvelope(
	env *signalEnvelope,
	wantCount int,
	finalizeOpenBlock bool,
) (map[string]string, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if finalizeOpenBlock && t.attActive && envMatchesAttachmentID(env, t.attID) {
		t.finalizeAttLocked()
	}
	matched := t.failures.forEnvelope(env)
	openForEnv := t.attActive && envMatchesAttachmentID(env, t.attID)
	done := finalizeOpenBlock || (!openForEnv && (len(matched) >= wantCount || t.eof))
	if !done {
		return nil, false
	}
	for id := range matched {
		delete(t.failures, id)
		if dot := strings.LastIndexByte(id, '.'); dot > 0 {
			delete(t.failures, id[:dot])
		}
	}
	t.compactFailureOrderLocked()
	return matched, true
}

func (t *daemonStderrTracker) stderrText() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.Join(t.lines, "\n")
}

func (t *daemonStderrTracker) consumePoisonCount() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	c := t.poisonCount
	t.poisonCount = 0
	return c
}
