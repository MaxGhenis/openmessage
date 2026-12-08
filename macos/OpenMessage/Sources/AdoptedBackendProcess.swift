import Darwin
import Foundation

/// Kernel-verified identity of an adopted backend process (one the app reused
/// rather than spawned). Tracking start time alongside PID and command prevents
/// signaling or waiting on an unrelated process if macOS reuses the PID after
/// the original backend exits.
struct AdoptedBackendIdentity: Equatable {
    let pid: pid_t
    let startTimeSec: UInt64
    let startTimeUsec: UInt64
    let command: String
}

enum AdoptedBackendStopResult: Equatable {
    case terminated
    case alreadyExited
    case permissionDenied
    case signalFailed(Int32)
}

struct AdoptedBackendController {
    typealias InspectProcess = (_ pid: pid_t) -> AdoptedBackendIdentity?
    typealias VerifyStartTime = (_ pid: pid_t) -> (sec: UInt64, usec: UInt64)?
    typealias SendSignal = (_ pid: pid_t, _ sig: Int32) -> (rc: Int32, err: Int32)
    typealias MatchesCommand = (_ command: String) -> Bool

    let inspect: InspectProcess
    let verifyStartTime: VerifyStartTime
    let sendSignal: SendSignal
    let matchesCommand: MatchesCommand

    init(
        inspect: @escaping InspectProcess,
        verifyStartTime: VerifyStartTime? = nil,
        sendSignal: @escaping SendSignal,
        matchesCommand: @escaping MatchesCommand
    ) {
        self.inspect = inspect
        self.verifyStartTime = verifyStartTime ?? { pid in
            guard let current = inspect(pid) else { return nil }
            return (current.startTimeSec, current.startTimeUsec)
        }
        self.sendSignal = sendSignal
        self.matchesCommand = matchesCommand
    }

    /// Returns true when the exact adopted process is still running.
    /// Once a process has been adopted with a verified command and kernel start
    /// timestamp, a transient `/bin/ps` inspection failure while the kernel start
    /// timestamp still matches is treated as inconclusive (still running) so a
    /// restart does not prematurely spawn a competing daemon.
    func isSameProcessRunning(_ adopted: AdoptedBackendIdentity) -> Bool {
        if let current = inspect(adopted.pid) {
            return current.pid == adopted.pid
                && current.startTimeSec == adopted.startTimeSec
                && current.startTimeUsec == adopted.startTimeUsec
                && matchesCommand(current.command)
        }
        guard let latestStart = verifyStartTime(adopted.pid) else {
            return false
        }
        return latestStart.sec == adopted.startTimeSec
            && latestStart.usec == adopted.startTimeUsec
    }

    /// Revalidates process identity and performs a final direct-kernel start-time
    /// check (no subprocess fork) immediately before sending SIGTERM. Darwin lacks
    /// an atomic pidfd-signal syscall, so the fast kernel re-check minimizes the
    /// PID-reuse window to microseconds. Reports EPERM explicitly so callers don't
    /// mistake permission failure for a shutdown timeout.
    func terminate(_ adopted: AdoptedBackendIdentity) -> AdoptedBackendStopResult {
        guard isSameProcessRunning(adopted) else {
            return .alreadyExited
        }
        guard let latestStart = verifyStartTime(adopted.pid),
              latestStart.sec == adopted.startTimeSec,
              latestStart.usec == adopted.startTimeUsec
        else {
            return .alreadyExited
        }
        let result = sendSignal(adopted.pid, SIGTERM)
        if result.rc == 0 {
            return .terminated
        }
        switch result.err {
        case ESRCH:
            return .alreadyExited
        case EPERM:
            return .permissionDenied
        default:
            return .signalFailed(result.err)
        }
    }

    /// Reads the kernel BSD start time for `pid` via `proc_pidinfo`. Returns nil
    /// if the process does not exist or cannot be inspected.
    static func processStartTime(for pid: pid_t) -> (sec: UInt64, usec: UInt64)? {
        guard pid > 0 else { return nil }
        var info = proc_bsdinfo()
        let expectedSize = Int32(MemoryLayout<proc_bsdinfo>.stride)
        let actualSize = proc_pidinfo(pid, PROC_PIDTBSDINFO, 0, &info, expectedSize)
        guard actualSize == expectedSize else { return nil }
        return (UInt64(info.pbi_start_tvsec), UInt64(info.pbi_start_tvusec))
    }

    static func live(
        commandLine: @escaping (_ pid: pid_t) -> String?,
        matchesCommand: @escaping MatchesCommand
    ) -> AdoptedBackendController {
        AdoptedBackendController(
            inspect: { pid in
                guard let start = processStartTime(for: pid),
                      let command = commandLine(pid),
                      !command.isEmpty,
                      let confirmedStart = processStartTime(for: pid),
                      confirmedStart == start
                else {
                    return nil
                }
                return AdoptedBackendIdentity(
                    pid: pid,
                    startTimeSec: start.sec,
                    startTimeUsec: start.usec,
                    command: command
                )
            },
            verifyStartTime: { pid in
                processStartTime(for: pid)
            },
            sendSignal: { pid, sig in
                errno = 0
                let rc = Darwin.kill(pid, sig)
                return (rc, errno)
            },
            matchesCommand: matchesCommand
        )
    }
}
