import Darwin
import XCTest
@testable import OpenMessage

final class AdoptedBackendProcessTests: XCTestCase {
    private let adopted = AdoptedBackendIdentity(
        pid: 4242,
        startTimeSec: 1_700_000_000,
        startTimeUsec: 123_456,
        command: "/Applications/OpenMessage.app/Contents/Resources/openmessage serve --web"
    )

    func testTerminateSignalsMatchingLiveProcess() {
        var signaled: [(pid_t, Int32)] = []
        let controller = AdoptedBackendController(
            inspect: { _ in self.adopted },
            sendSignal: { pid, sig in
                signaled.append((pid, sig))
                return (0, 0)
            },
            matchesCommand: { $0.contains("openmessage serve") }
        )

        XCTAssertTrue(controller.isSameProcessRunning(adopted))
        XCTAssertEqual(controller.terminate(adopted), .terminated)
        XCTAssertEqual(signaled.count, 1)
        XCTAssertEqual(signaled[0].0, 4242)
        XCTAssertEqual(signaled[0].1, SIGTERM)
    }

    func testPIDReuseWithDifferentStartTimeSkipsSignalAndReportsDead() {
        var signaled = false
        let reused = AdoptedBackendIdentity(
            pid: 4242,
            startTimeSec: 1_700_000_999,
            startTimeUsec: 0,
            command: "/Applications/OpenMessage.app/Contents/Resources/openmessage serve --web"
        )
        let controller = AdoptedBackendController(
            inspect: { _ in reused },
            sendSignal: { _, _ in
                signaled = true
                return (0, 0)
            },
            matchesCommand: { _ in true }
        )

        XCTAssertFalse(controller.isSameProcessRunning(adopted))
        XCTAssertEqual(controller.terminate(adopted), .alreadyExited)
        XCTAssertFalse(signaled, "must not signal a reused PID with a different start time")
    }

    func testPIDReuseWithUnrelatedCommandSkipsSignalAndReportsDead() {
        var signaled = false
        let reused = AdoptedBackendIdentity(
            pid: 4242,
            startTimeSec: adopted.startTimeSec,
            startTimeUsec: adopted.startTimeUsec,
            command: "/usr/bin/python3 unrelated.py"
        )
        let controller = AdoptedBackendController(
            inspect: { _ in reused },
            sendSignal: { _, _ in
                signaled = true
                return (0, 0)
            },
            matchesCommand: { $0.contains("openmessage serve") }
        )

        XCTAssertFalse(controller.isSameProcessRunning(adopted))
        XCTAssertEqual(controller.terminate(adopted), .alreadyExited)
        XCTAssertFalse(signaled, "must not signal a PID whose command no longer matches")
    }

    func testExitedProcessReturnsAlreadyExitedWithoutSignaling() {
        var signaled = false
        let controller = AdoptedBackendController(
            inspect: { _ in nil },
            sendSignal: { _, _ in
                signaled = true
                return (-1, ESRCH)
            },
            matchesCommand: { _ in true }
        )

        XCTAssertFalse(controller.isSameProcessRunning(adopted))
        XCTAssertEqual(controller.terminate(adopted), .alreadyExited)
        XCTAssertFalse(signaled)
    }

    func testPermissionDeniedOnSignalIsReportedExplicitly() {
        let controller = AdoptedBackendController(
            inspect: { _ in self.adopted },
            sendSignal: { _, _ in (-1, EPERM) },
            matchesCommand: { $0.contains("openmessage serve") }
        )

        XCTAssertEqual(controller.terminate(adopted), .permissionDenied)
    }

    func testPIDReuseBetweenInspectAndSignalIsRejected() {
        var signaled = false
        let controller = AdoptedBackendController(
            inspect: { _ in self.adopted },
            verifyStartTime: { _ in (sec: 1_700_000_999, usec: 0) },
            sendSignal: { _, _ in
                signaled = true
                return (0, 0)
            },
            matchesCommand: { $0.contains("openmessage serve") }
        )

        XCTAssertEqual(controller.terminate(adopted), .alreadyExited)
        XCTAssertFalse(signaled, "must not signal if kernel start time changed after command inspection")
    }

    func testTransientCommandInspectionFailureKeepsProcessAliveWhenStartTimeMatches() {
        var signaled = false
        let controller = AdoptedBackendController(
            inspect: { _ in nil },
            verifyStartTime: { _ in (sec: self.adopted.startTimeSec, usec: self.adopted.startTimeUsec) },
            sendSignal: { _, _ in
                signaled = true
                return (0, 0)
            },
            matchesCommand: { $0.contains("openmessage serve") }
        )

        XCTAssertTrue(controller.isSameProcessRunning(adopted))
        XCTAssertEqual(controller.terminate(adopted), .terminated)
        XCTAssertTrue(signaled)
    }

    func testLiveProcessStartTimeReadsCurrentProcess() {
        let start = AdoptedBackendController.processStartTime(for: getpid())
        XCTAssertNotNil(start)
        XCTAssertGreaterThan(start?.sec ?? 0, 0)
    }
}
