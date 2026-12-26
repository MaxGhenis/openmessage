import WebKit
import XCTest
@testable import OpenMessage

/// Runs the page's own calls in a real web view, with the panels replaced.
@MainActor
final class WebPageDialogsTests: XCTestCase {
    private final class Loaded: NSObject, WKNavigationDelegate {
        let done = XCTestExpectation(description: "page loaded")
        func webView(_ webView: WKWebView, didFinish navigation: WKNavigation!) { done.fulfill() }
    }

    private var asked: [String] = []

    private func page(_ dialogs: WebPageDialogs?) async -> WKWebView {
        let webView = WKWebView(frame: NSRect(x: 0, y: 0, width: 300, height: 200))
        let loaded = Loaded()
        webView.navigationDelegate = loaded
        webView.uiDelegate = dialogs
        webView.loadHTMLString("""
            <input type="file" id="many" multiple style="display:none"><input type="file" id="one" style="display:none">
            <iframe id="inner" srcdoc="<p>inside</p>"></iframe>
            """, baseURL: URL(string: "http://127.0.0.1:7007"))
        await fulfillment(of: [loaded.done], timeout: 30)
        return webView
    }

    private func answering(confirm: Bool = false, prompt: String? = nil, files: [URL]? = nil) -> WebPageDialogs {
        WebPageDialogs(panels: .init(
            confirm: { message, _ in self.asked.append(message); return confirm },
            prompt: { message, text, _ in self.asked.append("\(message)|\(text)"); return prompt },
            chooseFiles: { multiple, _ in self.asked.append(multiple ? "many" : "one"); return files },
            openInBrowser: { self.asked.append($0.absoluteString) }
        ))
    }

    func testConfirmGetsTheUsersAnswer() async throws {
        for answer in [true, false] {
            asked = []
            let dialogs = answering(confirm: answer)
            let webView = await page(dialogs)
            let result = try await webView.evaluateJavaScript("confirm('Delete Work?')") as? Bool
            XCTAssertEqual(result, answer)
            XCTAssertEqual(asked, ["Delete Work?"])
        }
    }

    func testPromptStartsWithTheOldNameAndGetsTheNewOne() async throws {
        let dialogs = answering(prompt: "Family")
        let webView = await page(dialogs)
        let result = try await webView.evaluateJavaScript("prompt('Rename tab', 'Work')") as? String
        XCTAssertEqual(result, "Family")
        XCTAssertEqual(asked, ["Rename tab|Work"])
        let cancelled = answering()
        webView.uiDelegate = cancelled
        let isNull = try await webView.evaluateJavaScript("prompt('Rename tab', 'Work') === null") as? Bool
        XCTAssertEqual(isNull, true)
        XCTAssertEqual(asked, ["Rename tab|Work", "Rename tab|Work"])
    }

    func testAttachPutsTheChosenFilesInThePage() async throws {
        let file = FileManager.default.temporaryDirectory.appendingPathComponent("picked-\(UUID().uuidString).txt")
        try Data("hello".utf8).write(to: file)
        defer { try? FileManager.default.removeItem(at: file) }
        let dialogs = answering(files: [file])
        let webView = await page(dialogs)
        for input in ["many", "one"] {
            asked = []
            _ = try await webView.evaluateJavaScript("document.getElementById('\(input)').click(); true")
            var name: String?
            for _ in 0..<100 where name == nil {
                name = try await webView.evaluateJavaScript("document.getElementById('\(input)').files[0]?.name ?? null") as? String
                if name == nil { try await Task.sleep(for: .milliseconds(50)) }
            }
            XCTAssertEqual(name, file.lastPathComponent)
            XCTAssertEqual(asked, [input])
        }
    }

    func testANewWindowOpensInTheBrowser() async throws {
        let dialogs = answering()
        let webView = await page(dialogs)
        _ = try await webView.evaluateJavaScript("window.open('https://example.com/a', '_blank', 'noopener'); true")
        _ = try await webView.evaluateJavaScript("window.open('file:///etc/hosts', '_blank', 'noopener'); true")
        for _ in 0..<40 where asked.isEmpty { try await Task.sleep(for: .milliseconds(50)) }
        try await Task.sleep(for: .milliseconds(200))
        XCTAssertEqual(asked, ["https://example.com/a"])
    }

    func testAFrameInsideThePageCannotAsk() async throws {
        let dialogs = answering(confirm: true, prompt: "yes")
        let webView = await page(dialogs)
        let result = try await webView.evaluateJavaScript("""
            (() => { const inner = document.getElementById('inner').contentWindow; return `${inner.confirm('x')} ${inner.prompt('x')}`; })()
            """) as? String
        XCTAssertEqual(result, "false null")
        XCTAssertEqual(asked, [])
    }

    // What the app did before: WebKit cancels everything by itself.
    func testWithoutADelegateEverythingIsCancelled() async throws {
        let webView = await page(nil)
        let result = try await webView.evaluateJavaScript("`${confirm('x')} ${prompt('x', 'y')}`") as? String
        XCTAssertEqual(result, "false null")
    }
}
