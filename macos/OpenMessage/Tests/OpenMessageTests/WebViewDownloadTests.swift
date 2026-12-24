import WebKit
import XCTest
@testable import OpenMessage

/// Clicks a received file's link in a real web view, against a small server
/// that asks for the cookie the way the backend does.
@MainActor
final class WebViewDownloadTests: XCTestCase {
    private static let server = """
        import http.server
        class Handler(http.server.BaseHTTPRequestHandler):
            def log_message(self, *args): pass
            def do_GET(self):
                if self.path == '/':
                    links = ''.join(f'<a id="{i}" href="{h}" target="_blank" rel="noopener noreferrer">x</a>' for i, h in
                        [('file', '/api/media/file'), ('gone', '/api/media/gone'), ('cut', '/api/media/cut'), ('web', 'https://example.com/')])
                    return self.answer(200, 'text/html', links, [('Set-Cookie', 'om_control=yes; Path=/; HttpOnly; SameSite=Strict')])
                if 'om_control=yes' not in (self.headers.get('Cookie') or ''):
                    return self.answer(401, 'application/json', '{"error":"unauthorized"}')
                if self.path == '/api/media/file':
                    return self.answer(200, 'application/octet-stream', 'the document', [('Content-Disposition', 'attachment; filename="attachment.docx"')])
                if self.path == '/api/media/cut':
                    return self.answer(200, 'application/octet-stream', 'the doc', [('Content-Disposition', 'attachment; filename="attachment.docx"')], 100000)
                self.answer(502, 'application/json', '{"error":"not available"}')
            def answer(self, status, kind, body, headers=(), size=None):
                self.send_response(status)
                for name, value in [('Content-Type', kind), ('Content-Length', str(size or len(body))), *headers]: self.send_header(name, value)
                self.end_headers()
                self.wfile.write(body.encode())
        server = http.server.ThreadingHTTPServer(('127.0.0.1', 0), Handler)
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
    private var offeredNames: [String] = []
    private var failures = 0
    private var cancels = false

    override func setUp() async throws {
        folder = FileManager.default.temporaryDirectory.appendingPathComponent("saved-\(UUID().uuidString)")
        try FileManager.default.createDirectory(at: folder, withIntermediateDirectories: true)
        let process = Process(), output = Pipe()
        process.executableURL = URL(fileURLWithPath: "/usr/bin/python3")
        process.arguments = ["-I", "-c", Self.server]
        process.standardOutput = output
        try process.run()
        backend = process
        let line = String(decoding: output.fileHandleForReading.availableData, as: UTF8.self)
        let port = try XCTUnwrap(Int(line.trimmingCharacters(in: .whitespacesAndNewlines)))

        let downloads = WebViewDownloadDelegate(panels: .init(
            chooseDestination: { name, _ in self.offeredNames.append(name); return self.cancels ? nil : self.folder.appendingPathComponent(name) },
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
        try? FileManager.default.removeItem(at: folder)
    }

    private func click(_ link: String, until done: () -> Bool) async throws {
        _ = try await webView.evaluateJavaScript("document.getElementById('\(link)').click(); true")
        for _ in 0..<200 where !done() { try await Task.sleep(for: .milliseconds(50)) }
    }

    private func isMarkedAsReceived(_ file: URL) -> Bool {
        var fresh = file
        fresh.removeAllCachedResourceValues()
        let marks = try? fresh.resourceValues(forKeys: [.quarantinePropertiesKey]).quarantineProperties
        return marks?[kLSQuarantineAgentNameKey as String] as? String == "OpenMessage"
    }

    func testAReceivedDocumentIsSavedAndMarked() async throws {
        let file = folder.appendingPathComponent("attachment.docx")
        try await click("file") { self.isMarkedAsReceived(file) }
        XCTAssertEqual(offeredNames, ["attachment.docx"])
        XCTAssertEqual(try? String(contentsOf: file, encoding: .utf8), "the document")
        XCTAssertTrue(isMarkedAsReceived(file))
        XCTAssertEqual(navigation.openedExternally, [])
        XCTAssertEqual(failures, 0)
    }

    private func putAnOldFile() throws -> URL {
        var file = folder.appendingPathComponent("attachment.docx")
        try Data("my own file".utf8).write(to: file)
        var values = URLResourceValues()
        values.quarantineProperties = [kLSQuarantineAgentNameKey as String: "Another app"]
        try file.setResourceValues(values)
        return file
    }

    func testSavingOverAFileReplacesItAndMarksTheNewOne() async throws {
        let file = try putAnOldFile()
        try await click("file") { self.isMarkedAsReceived(file) }
        XCTAssertEqual(try? String(contentsOf: file, encoding: .utf8), "the document")
        XCTAssertTrue(isMarkedAsReceived(file))
        XCTAssertEqual(try FileManager.default.contentsOfDirectory(atPath: folder.path), ["attachment.docx"])
        XCTAssertEqual(failures, 0)
    }

    func testADownloadThatBreaksOffKeepsTheOldFileAndSaysSo() async throws {
        let file = try putAnOldFile()
        try await click("cut") { self.failures > 0 }
        XCTAssertEqual(offeredNames, ["attachment.docx"])
        XCTAssertEqual(try? String(contentsOf: file, encoding: .utf8), "my own file")
        XCTAssertEqual(try FileManager.default.contentsOfDirectory(atPath: folder.path), ["attachment.docx"])
        XCTAssertEqual(failures, 1)
    }

    func testCancellingTheSavePanelIsNotAFailure() async throws {
        cancels = true
        let file = try putAnOldFile()
        try await click("file") { !self.offeredNames.isEmpty }
        try await Task.sleep(for: .milliseconds(500))
        XCTAssertEqual(try? String(contentsOf: file, encoding: .utf8), "my own file")
        XCTAssertEqual(failures, 0)
    }

    func testAFileThatCannotBeFetchedSaysSoAndSavesNothing() async throws {
        try await click("gone") { self.failures > 0 || !self.offeredNames.isEmpty }
        XCTAssertEqual(failures, 1)
        XCTAssertEqual(offeredNames, [])
        XCTAssertEqual(try FileManager.default.contentsOfDirectory(atPath: folder.path), [])
    }

    func testAWebLinkStillOpensInTheBrowser() async throws {
        try await click("web") { !self.navigation.openedExternally.isEmpty }
        XCTAssertEqual(navigation.openedExternally.map(\.absoluteString), ["https://example.com/"])
        XCTAssertEqual(offeredNames, [])
    }
}
