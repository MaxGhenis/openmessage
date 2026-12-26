import WebKit
import XCTest
@testable import OpenMessage

/// Clicks a received file's link in a real web view, against a small server
/// that asks for the cookie the way the backend does.
@MainActor
final class WebViewDownloadTests: XCTestCase {
    private static let server = """
        import http.server, threading
        released = threading.Event()
        class Handler(http.server.BaseHTTPRequestHandler):
            def log_message(self, *args): pass
            def do_GET(self):
                if self.path == '/':
                    links = ''.join(f'<a id="{i}" href="{h}" target="_blank" rel="noopener noreferrer">x</a>' for i, h in
                        [(name, '/api/media/' + name) for name in ('file', 'gone', 'dead', 'slow', 'cut')] + [('web', 'https://example.com/')])
                    return self.answer(200, 'text/html', links, [('Set-Cookie', 'om_control=yes; Path=/; HttpOnly; SameSite=Strict')])
                if 'om_control=yes' not in (self.headers.get('Cookie') or ''):
                    return self.answer(401, 'application/json', '{"error":"unauthorized"}')
                document = [('Content-Disposition', 'attachment; filename="attachment.docx"')]
                if self.path == '/release':
                    released.set()
                    self.answer(200, 'text/plain', 'ok')
                elif self.path == '/api/media/file':
                    self.answer(200, 'application/octet-stream', 'the document', document)
                elif self.path in ('/api/media/slow', '/api/media/cut'):
                    # Half the file, then nothing until the test says so.
                    self.answer(200, 'application/octet-stream', 'x' * 3000, document, 6000)
                    released.wait(60)
                    if self.path.endswith('slow'): self.wfile.write(b'x' * 3000)
                elif self.path != '/api/media/dead':
                    self.answer(502, 'application/json', '{"error":"not available"}')
            def answer(self, status, kind, body, headers=(), size=None):
                self.send_response(status)
                for name, value in [('Content-Type', kind), ('Content-Length', str(size or len(body))), *headers]: self.send_header(name, value)
                self.end_headers()
                self.wfile.write(body.encode())
                self.wfile.flush()
        server = http.server.ThreadingHTTPServer(('127.0.0.1', 0), Handler)
        server.daemon_threads = True
        print(server.server_port, flush=True)
        server.serve_forever()
        """

    /// Makes the same decisions as the app's own navigation delegate.
    private final class Navigation: NSObject, WKNavigationDelegate {
        let loaded = XCTestExpectation(description: "page loaded")
        let downloads: WebViewDownloadDelegate
        var openedExternally: [URL] = []
        init(_ downloads: WebViewDownloadDelegate) { self.downloads = downloads }

        func webView(_ webView: WKWebView, didFinish navigation: WKNavigation!) { loaded.fulfill() }
        func webView(_ webView: WKWebView, decidePolicyFor action: WKNavigationAction, decisionHandler: @escaping @MainActor @Sendable (WKNavigationActionPolicy) -> Void) {
            switch WebViewDownloadPolicy.decision(for: action, in: webView) {
            case .allow: decisionHandler(.allow)
            case .download: decisionHandler(.download)
            case .cancel: decisionHandler(.cancel)
            case .openExternally(let url): openedExternally.append(url); decisionHandler(.cancel)
            }
        }
        func webView(_ webView: WKWebView, navigationAction: WKNavigationAction, didBecome download: WKDownload) { download.delegate = downloads }
    }

    private var backend: Process?
    private var webView: WKWebView!
    private var navigation: Navigation!
    private var folder: URL!
    private var saved: URL { folder.appendingPathComponent("attachment.docx") }
    /// Where macOS puts the temporary folders for unfinished files.
    private var staging: URL!
    private var stagedBefore: Set<String> = []
    private var offeredNames: [String] = []
    private var failures = 0
    private var cancels = false
    private var hasTrash = true
    /// The name that the user types in the save panel, if not the offered one.
    private var rename: String?
    private var trashed: [URL] = []
    private var beforeMove: (URL) throws -> Void = { _ in }

    override func setUp() async throws {
        folder = FileManager.default.temporaryDirectory.appendingPathComponent("saved-\(UUID().uuidString)")
        try FileManager.default.createDirectory(at: folder, withIntermediateDirectories: true)
        let probe = try FileManager.default.url(for: .itemReplacementDirectory, in: .userDomainMask, appropriateFor: saved, create: true)
        staging = probe.deletingLastPathComponent()
        try FileManager.default.removeItem(at: probe)
        stagedBefore = staged
        let process = Process(), output = Pipe()
        process.executableURL = URL(fileURLWithPath: "/usr/bin/python3")
        process.arguments = ["-I", "-c", Self.server]
        process.standardOutput = output
        try process.run()
        backend = process
        let line = String(decoding: output.fileHandleForReading.availableData, as: UTF8.self)
        let port = try XCTUnwrap(Int(line.trimmingCharacters(in: .whitespacesAndNewlines)))

        let downloads = WebViewDownloadDelegate(panels: .init(
            moveToTrash: { file in
                guard self.hasTrash else { throw CocoaError(.featureUnsupported) }
                var place: NSURL?
                try FileManager.default.trashItem(at: file, resultingItemURL: &place)
                self.trashed.append(try XCTUnwrap(place as URL?))
            },
            moveFile: { from, to in
                try self.beforeMove(to)
                try FileManager.default.moveItem(at: from, to: to)
            },
            chooseDestination: { name, _ in self.offeredNames.append(name); return self.cancels ? nil : self.folder.appendingPathComponent(self.rename ?? name) },
            showFailure: { _ in self.failures += 1 }
        ))
        navigation = Navigation(downloads)
        webView = WKWebView(frame: NSRect(x: 0, y: 0, width: 300, height: 200))
        downloads.webView = webView
        webView.navigationDelegate = navigation
        webView.load(URLRequest(url: URL(string: "http://127.0.0.1:\(port)/")!))
        await fulfillment(of: [navigation.loaded], timeout: 30)
    }

    override func tearDown() async throws {
        backend?.terminate()
        for file in [folder!] + trashed { try? FileManager.default.removeItem(at: file) }
    }

    /// This process's own folders. Others use the same place.
    private var staged: Set<String> {
        let own = "_\(ProcessInfo.processInfo.processName)_"
        return Set(((try? FileManager.default.contentsOfDirectory(atPath: staging.path)) ?? []).filter { $0.contains(own) })
    }

    private func click(_ link: String) async throws {
        _ = try await webView.evaluateJavaScript("document.getElementById('\(link)').click(); true")
    }

    private func wait(for what: String, line: UInt = #line, until done: () -> Bool) async throws {
        for _ in 0..<400 where !done() { try await Task.sleep(for: .milliseconds(50)) }
        XCTAssertTrue(done(), "never happened: \(what)", line: line)
    }

    /// Starts a download that stops halfway, once it is really being written.
    private func startHalfway(_ link: String) async throws {
        try await click(link)
        try await wait(for: "an unfinished file") {
            self.staged.subtracting(self.stagedBefore).contains {
                FileManager.default.fileExists(atPath: self.staging.appendingPathComponent($0).appendingPathComponent("attachment.docx").path)
            }
        }
    }

    private func releaseTheRest() async throws {
        _ = try await webView.evaluateJavaScript("fetch('/release'); true")
    }

    private func text(_ file: URL) -> String? { try? String(contentsOf: file, encoding: .utf8) }
    private var savedNames: [String] { ((try? FileManager.default.contentsOfDirectory(atPath: folder.path)) ?? []).sorted() }

    private func putAnOldFile() throws {
        var file = saved
        try Data("my own file".utf8).write(to: file)
        var values = URLResourceValues()
        values.quarantineProperties = [kLSQuarantineAgentNameKey as String: "Another app"]
        try file.setResourceValues(values)
    }

    private func isMarkedAsReceived(_ file: URL) -> Bool {
        var fresh = file
        fresh.removeAllCachedResourceValues()
        let marks = try? fresh.resourceValues(forKeys: [.quarantinePropertiesKey]).quarantineProperties
        return marks?[kLSQuarantineAgentNameKey as String] as? String == "OpenMessage"
    }

    func testAReceivedDocumentIsSavedAndMarked() async throws {
        try await click("file")
        try await wait(for: "a marked file") { self.isMarkedAsReceived(self.saved) }
        XCTAssertEqual(offeredNames, ["attachment.docx"])
        XCTAssertEqual(text(saved), "the document")
        XCTAssertEqual(navigation.openedExternally, [])
        XCTAssertEqual(failures, 0)
        XCTAssertEqual(staged, stagedBefore)
    }

    func testSavingOverAFileReplacesItAndMarksTheNewOne() async throws {
        try putAnOldFile()
        try await click("file")
        try await wait(for: "a marked file") { self.isMarkedAsReceived(self.saved) }
        XCTAssertEqual(text(saved), "the document")
        XCTAssertEqual(trashed.map(text), ["my own file"])
        XCTAssertEqual(savedNames, ["attachment.docx"])
        XCTAssertEqual(failures, 0)
        XCTAssertEqual(staged, stagedBefore)
    }

    func testWithoutATrashTheOldFileStays() async throws {
        hasTrash = false
        try putAnOldFile()
        let other = folder.appendingPathComponent("attachment 2.docx")
        try await click("file")
        try await wait(for: "the download") { self.isMarkedAsReceived(other) }
        XCTAssertEqual(text(saved), "my own file")
        XCTAssertEqual(text(other), "the document")
        XCTAssertEqual(failures, 0)
    }

    func testTwoDownloadsThatReplaceOneFileBothSurvive() async throws {
        try putAnOldFile()
        try await twoDownloadsWithOneNameBothSurvive()
        XCTAssertEqual(trashed.map(text), ["my own file"])
    }

    func testTwoDownloadsWithOneNameBothSurvive() async throws {
        try await twoDownloadsWithOneNameBothSurvive()
        XCTAssertEqual(trashed, [])
    }

    private func twoDownloadsWithOneNameBothSurvive() async throws {
        try await startHalfway("slow")
        try await click("file")
        try await wait(for: "the second download") { self.isMarkedAsReceived(self.saved) }
        try await releaseTheRest()
        let other = folder.appendingPathComponent("attachment 2.docx")
        try await wait(for: "the first download") { self.isMarkedAsReceived(other) || self.text(self.saved) != "the document" }
        XCTAssertEqual(offeredNames, ["attachment.docx", "attachment.docx"])
        XCTAssertEqual(text(saved), "the document")
        XCTAssertEqual(text(other)?.count, 6000)
        XCTAssertEqual(failures, 0)
        XCTAssertEqual(staged, stagedBefore)
    }

    func testAFileEditedDuringTheDownloadIsNotReplaced() async throws {
        try putAnOldFile()
        try await startHalfway("slow")
        // The same size, so only the time tells them apart.
        try Data("my new file".utf8).write(to: saved)
        try await releaseTheRest()
        let other = folder.appendingPathComponent("attachment 2.docx")
        try await wait(for: "the download") { self.isMarkedAsReceived(other) || self.text(self.saved) != "my new file" }
        XCTAssertEqual(text(saved), "my new file")
        XCTAssertEqual(savedNames, ["attachment 2.docx", "attachment.docx"])
    }

    func testANameTakenAtTheLastMomentIsLeftAlone() async throws {
        beforeMove = { place in
            self.beforeMove = { _ in }
            try Data("someone else's file".utf8).write(to: place)
        }
        let other = folder.appendingPathComponent("attachment 2.docx")
        try await click("file")
        try await wait(for: "the download") { self.isMarkedAsReceived(other) || self.failures > 0 }
        XCTAssertEqual(text(saved), "someone else's file")
        XCTAssertEqual(text(other), "the document")
        XCTAssertEqual(failures, 0)
    }

    func testAFileThatCannotBePutInPlaceSaysSo() async throws {
        beforeMove = { _ in throw CocoaError(.fileWriteOutOfSpace) }
        try await click("file")
        try await wait(for: "the alert") { self.failures > 0 }
        XCTAssertEqual(failures, 1)
        XCTAssertEqual(savedNames, [])
        XCTAssertEqual(staged, stagedBefore)
    }

    func testALongNameStillGetsANumber() async throws {
        let long = String(repeating: "a", count: 250) + ".docx"
        rename = long
        try Data("my own file".utf8).write(to: folder.appendingPathComponent(long))
        hasTrash = false
        try await click("file")
        try await wait(for: "the download") { self.savedNames.count == 2 }
        XCTAssertEqual(savedNames, [String(repeating: "a", count: 60) + " 2.docx", long])
        XCTAssertEqual(failures, 0)
    }

    func testADownloadThatBreaksOffKeepsTheOldFileAndSaysSo() async throws {
        try putAnOldFile()
        try await startHalfway("cut")
        XCTAssertEqual(text(saved), "my own file")
        try await releaseTheRest()
        try await wait(for: "the alert") { self.failures > 0 }
        XCTAssertEqual(text(saved), "my own file")
        XCTAssertEqual(savedNames, ["attachment.docx"])
        XCTAssertEqual(failures, 1)
        XCTAssertEqual(staged, stagedBefore)
    }

    func testCancellingTheSavePanelIsNotAFailure() async throws {
        cancels = true
        try putAnOldFile()
        try await click("file")
        try await wait(for: "the save panel") { !self.offeredNames.isEmpty }
        try await Task.sleep(for: .milliseconds(500))
        XCTAssertEqual(text(saved), "my own file")
        XCTAssertEqual(failures, 0)
        XCTAssertEqual(staged, stagedBefore)
    }

    func testAFileThatCannotBeFetchedSaysSoAndSavesNothing() async throws {
        for (count, link) in ["gone", "dead"].enumerated() {
            try await click(link)
            try await wait(for: "the alert for \(link)") { self.failures > count }
            try await Task.sleep(for: .milliseconds(500))
            XCTAssertEqual(failures, count + 1, link)
        }
        XCTAssertEqual(offeredNames, [])
        XCTAssertEqual(savedNames, [])
    }

    func testAWebLinkStillOpensInTheBrowser() async throws {
        try await click("web")
        try await wait(for: "the browser") { !self.navigation.openedExternally.isEmpty }
        XCTAssertEqual(navigation.openedExternally.map(\.absoluteString), ["https://example.com/"])
        XCTAssertEqual(offeredNames, [])
    }
}
