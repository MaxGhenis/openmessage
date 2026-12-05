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
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/rs/zerolog"
)

const (
	// maxUnixSocketPathLen stays below macOS's 104-byte and Linux's 108-byte
	// sockaddr_un sun_path limits so long TMPDIR paths fall back to --tcp.
	maxUnixSocketPathLen = 96

	daemonStartTimeout         = 30 * time.Second
	daemonDialTimeout          = 2 * time.Second
	daemonSocketPollInterval   = 25 * time.Millisecond
	daemonAttachmentStderrWait = 50 * time.Millisecond
	daemonStderrRingCapacity   = 256
	daemonFailureMaxEntries    = 256
)

var (
	daemonStopGrace         = 5 * time.Second
	daemonFlushTimeout      = time.Second
	daemonHeartbeatInterval = 15 * time.Second
	daemonHeartbeatTimeout  = 10 * time.Second
	daemonSubscribeTimeout  = 10 * time.Second

	signalDaemonStartedPattern = regexp.MustCompile(`Started JSON-RPC server on\s+(.+)$`)

	startSignalDaemon = defaultStartSignalDaemon

	daemonSeq atomic.Uint64
)

type daemonReceiveNotification struct {
	Line             []byte
	Exception        string
	AttachmentErrors map[string]string
}

// SignalDaemon abstracts one persistent signal-cli JSON-RPC daemon session.
type SignalDaemon interface {
	Call(ctx context.Context, method string, params any) (json.RawMessage, error)
	ReceiveNotifications() <-chan daemonReceiveNotification
	FlushNotifications(ctx context.Context) error
	StderrText() string
	ConsumePoisonCount() int
	WaitError() error
	Close(ctx context.Context) error
}

type daemonEndpoint struct {
	network string
	address string
	flag    string
	flagArg string
}

func selectDaemonEndpoint(goos, tmpRoot string, pid int, seq uint64) daemonEndpoint {
	if goos != "windows" {
		sockPath := filepath.Join(tmpRoot, fmt.Sprintf("s-%d-%d.sock", pid, seq))
		if len(sockPath) <= maxUnixSocketPathLen {
			return daemonEndpoint{network: "unix", address: sockPath, flag: "--socket", flagArg: sockPath}
		}
	}
	return daemonEndpoint{network: "tcp", flag: "--tcp", flagArg: "127.0.0.1:0"}
}

func defaultStartSignalDaemon(ctx context.Context, configDir string, logger zerolog.Logger) (SignalDaemon, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	executable := signalCLIExecutable()
	tmpDir, cleanupTmp, err := newSignalRunTmpDir()
	if err != nil {
		return nil, fmt.Errorf("create signal-cli daemon temp dir: %w", err)
	}
	activeDaemonPaths.Store(tmpDir, struct{}{})

	endpoint := selectDaemonEndpoint(runtime.GOOS, signalTmpRoot(), os.Getpid(), daemonSeq.Add(1))
	if endpoint.network == "unix" {
		_ = os.Remove(endpoint.address)
		activeDaemonPaths.Store(endpoint.address, struct{}{})
	}

	cleanupAll := func() {
		if endpoint.network == "unix" && endpoint.address != "" {
			activeDaemonPaths.Delete(endpoint.address)
			_ = os.Remove(endpoint.address)
		}
		activeDaemonPaths.Delete(tmpDir)
		cleanupTmp()
	}

	args := append(signalCLITmpDirArgs(executable, tmpDir),
		"--config", configDir, "daemon", endpoint.flag, endpoint.flagArg,
		"--no-receive-stdout", "--receive-mode=manual",
	)
	cmd := exec.Command(executable, args...)
	cmd.Env = signalCLIEnv(os.Environ(), tmpDir)
	cmd.Stdout = io.Discard

	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		cleanupAll()
		return nil, fmt.Errorf("create signal-cli daemon stderr pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		cleanupAll()
		return nil, fmt.Errorf("start signal-cli daemon: %w", err)
	}

	tracker := newDaemonStderrTracker()
	waitDone := make(chan struct{})
	proc := &processDaemon{
		cmd:        cmd,
		endpoint:   endpoint,
		tracker:    tracker,
		waitDone:   waitDone,
		cleanupAll: cleanupAll,
	}
	go func() {
		tracker.consume(stderrPipe)
		proc.waitErr = cmd.Wait()
		close(waitDone)
	}()

	startCtx, startCancel := context.WithTimeout(ctx, daemonStartTimeout)
	defer startCancel()
	conn, err := proc.dialWhenReady(startCtx)
	if err != nil {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), daemonStopGrace)
		_ = proc.Close(closeCtx)
		closeCancel()
		return nil, err
	}
	proc.jsonRPCConn = newJSONRPCConn(conn, configDir, tracker)
	return proc, nil
}

type processDaemon struct {
	*jsonRPCConn
	cmd        *exec.Cmd
	endpoint   daemonEndpoint
	tracker    *daemonStderrTracker
	waitDone   chan struct{}
	waitErr    error
	cleanupAll func()
	closeOnce  sync.Once
}

func (d *processDaemon) dialWhenReady(ctx context.Context) (net.Conn, error) {
	var dialer net.Dialer
	if d.endpoint.network == "tcp" {
		select {
		case addr, ok := <-d.tracker.readyAddrCh:
			if !ok || strings.TrimSpace(addr) == "" {
				// Reap early exit errors when readyAddrCh closes at process EOF.
				select {
				case <-d.waitDone:
					return nil, daemonStartError(d.waitErr, d.tracker.stderrText())
				case <-time.After(100 * time.Millisecond):
					return nil, fmt.Errorf("signal-cli daemon did not report a TCP listen address (%s)", d.tracker.stderrText())
				}
			}
			dialCtx, cancel := context.WithTimeout(ctx, daemonDialTimeout)
			defer cancel()
			return dialer.DialContext(dialCtx, "tcp", normalizeBoundTCPAddr(addr))
		case <-d.waitDone:
			return nil, daemonStartError(d.waitErr, d.tracker.stderrText())
		case <-ctx.Done():
			return nil, fmt.Errorf("wait for signal-cli daemon TCP socket: %w", ctx.Err())
		}
	}

	ticker := time.NewTicker(daemonSocketPollInterval)
	defer ticker.Stop()
	for {
		if _, err := os.Stat(d.endpoint.address); err == nil {
			dialCtx, cancel := context.WithTimeout(ctx, daemonDialTimeout)
			conn, dialErr := dialer.DialContext(dialCtx, "unix", d.endpoint.address)
			cancel()
			if dialErr == nil {
				return conn, nil
			}
		}
		select {
		case <-d.waitDone:
			return nil, daemonStartError(d.waitErr, d.tracker.stderrText())
		case <-ctx.Done():
			return nil, daemonStartError(ctx.Err(), d.tracker.stderrText())
		case <-ticker.C:
		}
	}
}

func normalizeBoundTCPAddr(raw string) string {
	raw = strings.TrimSpace(raw)
	host, port, err := net.SplitHostPort(raw)
	if err != nil {
		return strings.TrimPrefix(raw, "/")
	}
	if slash := strings.LastIndexByte(host, '/'); slash >= 0 {
		host = host[slash+1:]
	}
	if host == "" || host == "0.0.0.0" || host == "::" || strings.EqualFold(host, "localhost") {
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, port)
}

func daemonStartError(waitErr error, stderr string) error {
	if msg := cleanSignalCommandOutput(waitErr, []byte(stderr)); msg != "" {
		return fmt.Errorf("signal-cli daemon failed: %s", msg)
	}
	return errors.New("signal-cli daemon exited before opening socket")
}

func (d *processDaemon) WaitError() error {
	if d == nil || d.waitDone == nil {
		return nil
	}
	// If the socket closed slightly ahead of cmd.Wait(), give the reaper
	// goroutine a brief moment so waitErr reflects the real exit status.
	timer := time.NewTimer(250 * time.Millisecond)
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
		alreadyExited := false
		if d.waitDone != nil {
			select {
			case <-d.waitDone:
				alreadyExited = true
			default:
			}
		}
		if !alreadyExited && d.cmd != nil && d.cmd.Process != nil {
			if sigErr := d.cmd.Process.Signal(syscall.SIGTERM); sigErr != nil && !errors.Is(sigErr, os.ErrProcessDone) {
				_ = d.cmd.Process.Kill()
			}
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
				if d.cmd != nil && d.cmd.Process != nil {
					_ = d.cmd.Process.Kill()
				}
				<-d.waitDone
			} else {
				timer := time.NewTimer(grace)
				select {
				case <-d.waitDone:
				case <-timer.C:
					if d.cmd != nil && d.cmd.Process != nil {
						_ = d.cmd.Process.Kill()
					}
					<-d.waitDone
				}
				timer.Stop()
			}
		}
		if d.jsonRPCConn != nil {
			_ = d.jsonRPCConn.Close()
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
	run *pollerRun,
) PollerExit {
	canceledExit := func() PollerExit {
		b.clearReceiveCanceled(token)
		return PollerExit{Err: ctx.Err()}
	}
	daemon, probedAccount, probeErr := b.probeDaemonWithRetry(ctx, account, run)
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
	}()

	// Drain any crash-leftover WAL entries synchronously before subscribing so
	// recovery never races with live handleDaemonReceiveBatch on the WAL path.
	b.drainReceiveWAL(probedAccount)
	if ctx.Err() != nil {
		return canceledExit()
	}

	subCtx, subCancel := context.WithTimeout(ctx, daemonSubscribeTimeout)
	subRes, subErr := daemon.Call(subCtx, "subscribeReceive", map[string]any{"account": probedAccount})
	subCancel()
	var subID int
	if subErr == nil {
		subErr = json.Unmarshal(subRes, &subID)
	}
	if ctx.Err() != nil {
		return canceledExit()
	}
	if subErr != nil {
		stderr := daemon.StderrText()
		return b.failReceiveLoopTransient(token, commandError("subscribe Signal receive", subErr, []byte(stderr)), cleanSignalCommandOutput(subErr, []byte(stderr)))
	}

	b.markReceiveConnected(probedAccount, requestSync, run)

	heartbeatTicker := time.NewTicker(daemonHeartbeatInterval)
	defer heartbeatTicker.Stop()
	notifications := daemon.ReceiveNotifications()
	stderrPoisonStreak := 0
	notifPoisonStreak := 0
	consecutiveAccountInvalid := 0

	drainOnShutdown := func() PollerExit {
		drainDone := make(chan struct{})
		go func() {
			defer close(drainDone)
			unsubCtx, unsubCancel := context.WithTimeout(context.Background(), daemonStopGrace)
			_, _ = daemon.Call(unsubCtx, "unsubscribeReceive", map[string]any{
				"subscription": subID,
				"account":      probedAccount,
			})
			unsubCancel()
			// Flush with a fresh budget so a timed-out unsubscribeReceive does
			// not bypass the barrier for notifications already queued in rawQueue.
			flushCtx, flushCancel := context.WithTimeout(context.Background(), daemonFlushTimeout)
			_ = daemon.FlushNotifications(flushCtx)
			flushCancel()
		}()

		var pending []daemonReceiveNotification
		flushPending := func() {
			if len(pending) == 0 {
				return
			}
			_, hadIngressObserver := b.ingressObserverState()
			if hadIngressObserver {
				// Shutdown runs after v2's generationFence deactivation / observer
				// unregister, so leave drained envelopes in the WAL for the next
				// generation's synchronous drainReceiveWAL rather than dropping v2.
				if wrote, err := appendReceiveWALNotifications(b.receiveWALPath(), probedAccount, pending); err != nil {
					b.walRetained.Store(true)
					b.logger.Warn().Err(err).Msg("Failed to persist shutdown-drained Signal batch to WAL")
				} else if wrote {
					b.walRetained.Store(true)
				}
			} else if err := b.handleDaemonReceiveBatch(probedAccount, pending); err != nil {
				b.logger.Debug().Err(err).Msg("Failed to process Signal daemon receive batch during shutdown")
			}
			pending = pending[:0]
		}
		enqueuePending := func(notif daemonReceiveNotification) {
			pending = append(pending, notif)
			if len(pending) >= 32 {
				flushPending()
			}
		}
		drainAvailable := func() PollerExit {
			for {
				select {
				case notif, ok := <-notifications:
					if !ok {
						flushPending()
						return canceledExit()
					}
					enqueuePending(notif)
				default:
					flushPending()
					return canceledExit()
				}
			}
		}

		stopWait := time.NewTimer(daemonStopGrace + daemonFlushTimeout + time.Second)
		defer stopWait.Stop()
		for {
			select {
			case notif, ok := <-notifications:
				if !ok {
					flushPending()
					return canceledExit()
				}
				enqueuePending(notif)
			case <-drainDone:
				return drainAvailable()
			case <-stopWait.C:
				return drainAvailable()
			}
		}
	}

	for {
		// Prioritize cancellation over buffered notifications so shutdown enters
		// drainOnShutdown deterministically even when notifications is ready.
		if ctx.Err() != nil {
			return drainOnShutdown()
		}
		select {
		case <-ctx.Done():
			return drainOnShutdown()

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
			var parkPoison, parkInvalid bool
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
						parkPoison = false
						parkInvalid = false
						invalidErr = nil
					}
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
			if parkPoison {
				return b.parkReceivePoison(token)
			}
			if parkInvalid {
				return b.parkReceiveAccountInvalid(token, invalidErr, nil)
			}
			if run != nil {
				run.beat("receive_batch")
			}

		case <-heartbeatTicker.C:
			b.maybeSweepTmp()
			if delta := daemon.ConsumePoisonCount(); delta > 0 {
				stderrPoisonStreak += delta
				if max(stderrPoisonStreak, notifPoisonStreak) >= receivePoisonLimit {
					return b.parkReceivePoison(token)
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
			if hbErr != nil {
				stderr := daemon.StderrText()
				return b.failReceiveLoopTransient(token, commandError("Signal daemon heartbeat", hbErr, []byte(stderr)), cleanSignalCommandOutput(hbErr, []byte(stderr)))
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

func (b *Bridge) closeDaemon(daemon SignalDaemon) {
	ctx, cancel := context.WithTimeout(context.Background(), daemonStopGrace)
	_ = daemon.Close(ctx)
	cancel()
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
	walPath := b.receiveWALPath()
	wrote, err := appendReceiveWALNotifications(walPath, account, batch)
	if err != nil {
		b.logger.Warn().Err(err).Msg("Failed to persist signal-cli daemon batch to WAL — continuing with best-effort processing")
	}
	if !wrote {
		return nil
	}
	// If a durable v2 observer was detached ahead of poller Stop (e.g.
	// run.coordinate unregistering or Supervisor retiring a generation), keep
	// the batch in the WAL instead of dropping v2 ingress and deleting WAL.
	if active, hadObserver := b.ingressObserverState(); hadObserver && !active {
		b.walRetained.Store(true)
		return nil
	}
	rejectBefore := b.ingressRejected.Load()
	for _, item := range batch {
		if line := bytes.TrimSpace(item.Line); len(line) > 0 {
			if _, err := b.processReceiveLineWithFailures(account, line, true, item.AttachmentErrors); err != nil {
				b.logger.Debug().Err(err).Msg("Failed to process Signal daemon receive payload")
			}
		}
	}
	if b.shouldPreserveWAL(rejectBefore) {
		b.walRetained.Store(true)
	} else if !b.walRetained.Load() {
		_ = os.Remove(walPath)
	}
	return nil
}

// --- JSON-RPC 2.0 NDJSON client --------------------------------------------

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

type rpcCallResult struct {
	result json.RawMessage
	err    error
}

type queuedNotification struct {
	params  json.RawMessage
	barrier chan struct{}
}

type jsonRPCConn struct {
	conn      net.Conn
	configDir string
	tracker   *daemonStderrTracker

	writeSem  chan struct{}
	nextID    atomic.Uint64
	pendingMu sync.Mutex
	pending   map[string]chan rpcCallResult

	// Decouple socket reading from receiveCh/stderr waits so bursty receive
	// traffic never blocks concurrent RPC responses on readLoop.
	queueMu      sync.Mutex
	rawQueue     []queuedNotification
	readClosed   bool
	queueWake    chan struct{}
	receiveCh    chan daemonReceiveNotification
	readerDoneCh chan struct{}
	forwardDone  chan struct{}
	closedCh     chan struct{}
	closeOnce    sync.Once
}

func newJSONRPCConn(conn net.Conn, configDir string, tracker *daemonStderrTracker) *jsonRPCConn {
	c := &jsonRPCConn{
		conn:         conn,
		configDir:    configDir,
		tracker:      tracker,
		writeSem:     make(chan struct{}, 1),
		pending:      make(map[string]chan rpcCallResult),
		queueWake:    make(chan struct{}, 1),
		receiveCh:    make(chan daemonReceiveNotification, 64),
		readerDoneCh: make(chan struct{}),
		forwardDone:  make(chan struct{}),
		closedCh:     make(chan struct{}),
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
	for _, ch := range pending {
		ch <- rpcCallResult{err: err}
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

func (c *jsonRPCConn) abortIO() {
	if c.conn != nil {
		_ = c.conn.Close()
	}
	c.failPending(net.ErrClosed)
}

func (c *jsonRPCConn) Close() error {
	var err error
	c.closeOnce.Do(func() {
		close(c.closedCh)
		if c.conn != nil {
			err = c.conn.Close()
		}
		c.failPending(net.ErrClosed)
		c.wakeForwarder()
	})
	return err
}

func (c *jsonRPCConn) Call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	id := strconv.FormatUint(c.nextID.Add(1), 10)
	respCh := make(chan rpcCallResult, 1)
	c.pendingMu.Lock()
	if c.pending == nil {
		c.pendingMu.Unlock()
		return nil, net.ErrClosed
	}
	c.pending[id] = respCh
	c.pendingMu.Unlock()

	removePending := func() {
		c.pendingMu.Lock()
		if c.pending != nil {
			delete(c.pending, id)
		}
		c.pendingMu.Unlock()
	}

	reqBytes, err := json.Marshal(jsonRPCRequest{JSONRPC: "2.0", Method: method, Params: params, ID: id})
	if err != nil {
		removePending()
		return nil, err
	}
	if writeErr := c.writeRequest(ctx, reqBytes); writeErr != nil {
		removePending()
		return nil, writeErr
	}

	select {
	case res := <-respCh:
		return res.result, res.err
	case <-ctx.Done():
		removePending()
		return nil, ctx.Err()
	case <-c.readerDoneCh:
		removePending()
		return nil, net.ErrClosed
	case <-c.closedCh:
		removePending()
		return nil, net.ErrClosed
	}
}

func (c *jsonRPCConn) writeRequest(ctx context.Context, reqBytes []byte) error {
	payload := append(bytes.Clone(reqBytes), '\n')
	select {
	case c.writeSem <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	case <-c.readerDoneCh:
		return net.ErrClosed
	case <-c.closedCh:
		return net.ErrClosed
	}
	defer func() { <-c.writeSem }()

	if err := ctx.Err(); err != nil {
		return err
	}
	deadline, hasDeadline := ctx.Deadline()
	if !hasDeadline {
		deadline = time.Now().Add(daemonHeartbeatTimeout)
	}
	// Set the initial deadline BEFORE registering AfterFunc so a concurrent
	// cancel callback setting time.Now() can never be overwritten by deadline.
	_ = c.conn.SetWriteDeadline(deadline)
	var armed atomic.Bool
	armed.Store(true)
	afterDone := make(chan struct{})
	stopAfter := context.AfterFunc(ctx, func() {
		if armed.Swap(false) {
			_ = c.conn.SetWriteDeadline(time.Now())
		}
		close(afterDone)
	})
	_, writeErr := c.conn.Write(payload)
	if !stopAfter() {
		<-afterDone
	} else {
		armed.Store(false)
	}
	if writeErr != nil {
		// Abort socket I/O so partial NDJSON framing cannot linger, while letting
		// readLoop exit and forwardLoop drain already-received rawQueue items.
		c.abortIO()
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if hasDeadline && errors.Is(writeErr, os.ErrDeadlineExceeded) {
			return context.DeadlineExceeded
		}
		return writeErr
	}
	_ = c.conn.SetWriteDeadline(time.Time{})
	return nil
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
		select {
		case <-c.closedCh:
			return queuedNotification{}, true
		default:
		}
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
		var respCh chan rpcCallResult
		if c.pending != nil {
			respCh = c.pending[id]
			delete(c.pending, id)
		}
		c.pendingMu.Unlock()
		if respCh == nil {
			return
		}
		if msg.Error != nil {
			respCh <- rpcCallResult{err: msg.Error}
			return
		}
		respCh <- rpcCallResult{result: msg.Result}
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

func (c *jsonRPCConn) buildReceiveNotification(params json.RawMessage) daemonReceiveNotification {
	var wrapper struct {
		Result    json.RawMessage `json:"result"`
		Exception json.RawMessage `json:"exception"`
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
	if c.tracker != nil && len(line) > 0 {
		if _, env, err := ParseReceiveEnvelope("", line); err == nil {
			if missing := c.missingAttachmentIDs(envelopeAttachmentIDs(&env)); len(missing) > 0 {
				notif.AttachmentErrors = c.tracker.waitAndTakeForEnvelope(&env, len(missing), daemonAttachmentStderrWait, c.closedCh)
			}
		}
	}
	return notif
}

func (c *jsonRPCConn) missingAttachmentIDs(ids []string) []string {
	if len(ids) == 0 || c.configDir == "" {
		return ids
	}
	attachmentsDir := filepath.Join(c.configDir, "attachments")
	var missing []string
	for _, id := range ids {
		if _, err := os.Stat(filepath.Join(attachmentsDir, id)); err != nil {
			missing = append(missing, id)
		}
	}
	return missing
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
	readyOnce    sync.Once
	readyAddrCh  chan string
	failures     attachmentDownloadFailures
	failureOrder []string
	failureEvent chan struct{}
	sawGetSender bool
	poisonCount  int
}

func newDaemonStderrTracker() *daemonStderrTracker {
	return &daemonStderrTracker{
		readyAddrCh:  make(chan string, 1),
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
			t.readyOnce.Do(func() { close(t.readyAddrCh) })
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

	if line != "" {
		t.lines = append(t.lines, line)
		if len(t.lines) > daemonStderrRingCapacity {
			copy(t.lines, t.lines[len(t.lines)-daemonStderrRingCapacity:])
			t.lines = t.lines[:daemonStderrRingCapacity]
		}
	}
	if match := signalDaemonStartedPattern.FindStringSubmatch(line); match != nil {
		addr := strings.TrimSpace(match[1])
		t.readyOnce.Do(func() {
			t.readyAddrCh <- addr
			close(t.readyAddrCh)
		})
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
