import AppKit
import WebKit

/// Shows the file picker, questions and name boxes that the page asks for, and
/// opens its new windows in the browser. Without a UI delegate, WebKit answers
/// each of them as if it was cancelled.
@MainActor
final class WebPageDialogs: NSObject, WKUIDelegate {
    /// What the user sees. Tests replace these.
    struct Panels {
        var confirm: @MainActor (String, NSWindow?) async -> Bool = WebPageDialogs.showConfirm
        var prompt: @MainActor (String, String, NSWindow?) async -> String? = WebPageDialogs.showPrompt
        var chooseFiles: @MainActor (Bool, NSWindow?) async -> [URL]? = WebPageDialogs.showFilePicker
        var openInBrowser: @MainActor (URL) -> Void = { NSWorkspace.shared.open($0) }
    }

    private let panels: Panels

    init(panels: Panels = Panels()) {
        self.panels = panels
        super.init()
    }

    // Only the app's own page may ask. A frame inside it gets the same answer
    // as before: cancelled.

    func webView(_ webView: WKWebView, runJavaScriptConfirmPanelWithMessage message: String, initiatedByFrame frame: WKFrameInfo, completionHandler: @escaping @MainActor @Sendable (Bool) -> Void) {
        guard frame.isMainFrame else { return completionHandler(false) }
        let window = webView.window
        Task { completionHandler(await panels.confirm(message, window)) }
    }

    func webView(_ webView: WKWebView, runJavaScriptTextInputPanelWithPrompt prompt: String, defaultText: String?, initiatedByFrame frame: WKFrameInfo, completionHandler: @escaping @MainActor @Sendable (String?) -> Void) {
        guard frame.isMainFrame else { return completionHandler(nil) }
        let window = webView.window
        Task { completionHandler(await panels.prompt(prompt, defaultText ?? "", window)) }
    }

    func webView(_ webView: WKWebView, runOpenPanelWith parameters: WKOpenPanelParameters, initiatedByFrame frame: WKFrameInfo, completionHandler: @escaping @MainActor @Sendable ([URL]?) -> Void) {
        guard frame.isMainFrame else { return completionHandler(nil) }
        let window = webView.window
        let multiple = parameters.allowsMultipleSelection
        Task { completionHandler(await panels.chooseFiles(multiple, window)) }
    }

    /// window.open. A clicked link never gets here: the navigation policy
    /// answers it first.
    func webView(_ webView: WKWebView, createWebViewWith configuration: WKWebViewConfiguration, for navigationAction: WKNavigationAction, windowFeatures: WKWindowFeatures) -> WKWebView? {
        if navigationAction.sourceFrame.isMainFrame, let url = navigationAction.request.url,
           ["http", "https"].contains(url.scheme?.lowercased()) {
            panels.openInBrowser(url)
        }
        return nil
    }

    private static func showConfirm(_ message: String, in window: NSWindow?) async -> Bool {
        await show(alert(message), in: window) == .alertFirstButtonReturn
    }

    private static func showPrompt(_ message: String, _ text: String, in window: NSWindow?) async -> String? {
        let alert = alert(message)
        let field = NSTextField(string: text)
        field.frame = NSRect(x: 0, y: 0, width: 260, height: 24)
        alert.accessoryView = field
        alert.window.initialFirstResponder = field
        return await show(alert, in: window) == .alertFirstButtonReturn ? field.stringValue : nil
    }

    private static func showFilePicker(_ multiple: Bool, in window: NSWindow?) async -> [URL]? {
        let panel = NSOpenPanel()
        panel.allowsMultipleSelection = multiple
        panel.canChooseDirectories = false
        let response = if let window { await panel.beginSheetModal(for: window) } else { panel.runModal() }
        return response == .OK ? panel.urls : nil
    }

    private static func alert(_ message: String) -> NSAlert {
        let alert = NSAlert()
        alert.messageText = message
        alert.addButton(withTitle: "OK")
        alert.addButton(withTitle: "Cancel")
        return alert
    }

    private static func show(_ alert: NSAlert, in window: NSWindow?) async -> NSApplication.ModalResponse {
        if let window { await alert.beginSheetModal(for: window) } else { alert.runModal() }
    }
}
