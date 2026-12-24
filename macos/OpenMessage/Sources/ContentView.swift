import AppKit
import SwiftUI
import WebKit

struct ContentView: View {
    @ObservedObject var backend: BackendManager
    @ObservedObject var notifications: NotificationManager
    @ObservedObject var contacts: ContactsManager

    var body: some View {
        ZStack {
            switch backend.state {
            case .stopped, .starting:
                LaunchView(backend: backend)
            case .needsPairing:
                PairingView(backend: backend)
            case .running:
                WebViewContainer(url: backend.baseURL, backend: backend, notifications: notifications, contacts: contacts)
            case .error(let message):
                ErrorView(message: message, backend: backend)
            }
        }
        .background(Color(nsColor: .windowBackgroundColor))
        .onAppear {
            backend.start()
            notifications.start()
        }
        .onChange(of: backend.state) { _, newState in
            switch newState {
            case .running:
                notifications.start()
            case .stopped, .needsPairing, .error:
                notifications.stop()
            case .starting:
                break
            }
        }
    }
}

// MARK: - Launch screen

struct LaunchView: View {
    @ObservedObject var backend: BackendManager

    var body: some View {
        VStack(spacing: 20) {
            ProgressView()
                .scaleEffect(1.5)
            Text("Starting OpenMessage...")
                .font(.title3)
                .foregroundStyle(.secondary)
        }
        .frame(maxWidth: .infinity, maxHeight: .infinity)
    }
}

// MARK: - Error screen

struct ErrorView: View {
    let message: String
    @ObservedObject var backend: BackendManager

    var body: some View {
        VStack(spacing: 16) {
            Image(systemName: "exclamationmark.triangle")
                .font(.system(size: 48))
                .foregroundStyle(.orange)
            Text("Something went wrong")
                .font(.title2)
            Text(message)
                .font(.body)
                .foregroundStyle(.secondary)
                .multilineTextAlignment(.center)
                .padding(.horizontal, 40)
            Button("Try again") {
                backend.stop()
                backend.start()
            }
            .buttonStyle(.borderedProminent)
            .controlSize(.large)
        }
        .frame(maxWidth: .infinity, maxHeight: .infinity)
    }
}

// MARK: - WebView wrapper

struct WebViewContainer: NSViewRepresentable {
    let url: URL
    @ObservedObject var backend: BackendManager
    @ObservedObject var notifications: NotificationManager
    @ObservedObject var contacts: ContactsManager

    func makeCoordinator() -> Coordinator {
        Coordinator(backend: backend, notifications: notifications, contacts: contacts)
    }

    func makeNSView(context: Context) -> WKWebView {
        let config = WKWebViewConfiguration()
        config.preferences.setValue(true, forKey: "developerExtrasEnabled")
        config.userContentController.addUserScript(WKUserScript(
            source: Self.notificationBridgeScript,
            injectionTime: .atDocumentStart,
            forMainFrameOnly: true
        ))
        config.userContentController.add(context.coordinator, name: Coordinator.handlerName)

        let webView = WKWebView(frame: .zero, configuration: config)
        webView.setValue(false, forKey: "drawsBackground") // Transparent during load
        context.coordinator.webView = webView
        WebViewBridge.shared.webView = webView
        webView.navigationDelegate = context.coordinator
        webView.uiDelegate = context.coordinator.dialogs
        context.coordinator.pageLoader.show(url)
        return webView
    }

    func updateNSView(_ webView: WKWebView, context: Context) {
        context.coordinator.backend = backend
        context.coordinator.notifications = notifications
        context.coordinator.contacts = contacts
        // Loads only for a new backend address, never because the page
        // changed its own URL (see BackendPageLoadPolicy).
        context.coordinator.pageLoader.show(url)
    }

    private static let notificationBridgeScript = """
    (() => {
      if (window.OpenMessageNativeNotifications && window.OpenMessageNativeContacts && window.OpenMessageNativeApp) return;
      const pending = new Map();
      function request(type, extra = {}) {
        return new Promise((resolve, reject) => {
          const requestId = `${Date.now()}-${Math.random().toString(36).slice(2)}`;
          pending.set(requestId, { resolve, reject });
          window.webkit.messageHandlers.openmessageNotifications.postMessage({ type, requestId, ...extra });
        });
      }
      window.__openMessageResolveNativeNotifications = function(requestId, payload) {
        const pendingRequest = pending.get(requestId);
        if (!pendingRequest) return;
        pending.delete(requestId);
        pendingRequest.resolve(payload);
      };
      window.__openMessageRejectNativeNotifications = function(requestId, message) {
        const pendingRequest = pending.get(requestId);
        if (!pendingRequest) return;
        pending.delete(requestId);
        pendingRequest.reject(new Error(message || 'Notification bridge request failed'));
      };
        window.OpenMessageNativeNotifications = {
        isNative: true,
        getState() {
          return request('getState');
        },
        setEnabled(enabled) {
          return request('setEnabled', { enabled: !!enabled });
        },
        openSettings() {
          return request('openSettings');
        },
      };
      window.OpenMessageNativeContacts = {
        isNative: true,
        getAvatar(name, numbers = []) {
          return request('getAvatar', {
            name: typeof name === 'string' ? name : '',
            numbers: Array.isArray(numbers) ? numbers : [],
          });
        },
      };
      window.OpenMessageNativeApp = {
        isNative: true,
        startGooglePairing() {
          return request('startGooglePairing');
        },
      };
    })();
    """

    final class Coordinator: NSObject, WKScriptMessageHandler, WKNavigationDelegate {
        static let handlerName = "openmessageNotifications"

        var backend: BackendManager
        var notifications: NotificationManager
        var contacts: ContactsManager
        weak var webView: WKWebView?
        var loadTask: Task<Void, Never>?
        @MainActor private var downloadDelegate: WebViewDownloadDelegate?
        // The web view doesn't keep its UI delegate alive.
        @MainActor lazy var dialogs = WebPageDialogs()
        lazy var pageLoader = BackendPageLoader { [weak self] request in
            guard let self, let baseURL = request.url else { return }
            self.loadUI(baseURL)
        }

        @MainActor
        private func activeDownloadDelegate(for webView: WKWebView) -> WebViewDownloadDelegate {
            let delegate = downloadDelegate ?? WebViewDownloadDelegate()
            delegate.webView = webView
            downloadDelegate = delegate
            return delegate
        }

        init(backend: BackendManager, notifications: NotificationManager, contacts: ContactsManager) {
            self.backend = backend
            self.notifications = notifications
            self.contacts = contacts
            super.init()
        }

        func userContentController(_ userContentController: WKUserContentController, didReceive message: WKScriptMessage) {
            guard message.name == Self.handlerName else { return }
            guard let body = message.body as? [String: Any] else { return }
            let type = body["type"] as? String ?? ""
            let requestID = body["requestId"] as? String ?? ""

            Task { @MainActor in
                do {
                    switch type {
                    case "getState":
                        let state = await notifications.bridgeState()
                        resolve(requestID: requestID, payload: state)
                    case "setEnabled":
                        let enabled = (body["enabled"] as? NSNumber)?.boolValue ?? false
                        let state = await notifications.setEnabled(enabled)
                        resolve(requestID: requestID, payload: state)
                    case "openSettings":
                        notifications.openSystemSettings()
                        resolveEmpty(requestID: requestID)
                    case "startGooglePairing":
                        backend.beginGooglePairing()
                        resolveEmpty(requestID: requestID)
                    case "getAvatar":
                        let name = body["name"] as? String ?? ""
                        let numbers = (body["numbers"] as? [String]) ?? ((body["numbers"] as? [Any])?.compactMap { $0 as? String } ?? [])
                        let dataURL = await contacts.avatarDataURL(name: name, numbers: numbers)
                        resolve(requestID: requestID, payload: ContactsManager.AvatarPayload(data_url: dataURL))
                    default:
                        reject(requestID: requestID, message: "Unknown notification bridge request")
                    }
                }
            }
        }

        /// Loads the UI through a single-use bootstrap link minted with the
        /// control token, so the backend sets the cookie that the page's own
        /// /api/ requests need (see LocalControlAuth). If minting fails the
        /// UI loads anyway and explains how to authorize.
        @MainActor
        func loadUI(_ baseURL: URL) {
            loadTask?.cancel()
            let dataDirectory = backend.dataDir
            loadTask = Task { @MainActor [weak self] in
                let url = await LocalControlAuth.authorizedUIURL(baseURL: baseURL, dataDirectory: dataDirectory)
                guard !Task.isCancelled, let self, let webView = self.webView else { return }
                webView.load(URLRequest(url: url))
            }
        }

        @MainActor
        func webView(_ webView: WKWebView, decidePolicyFor navigationAction: WKNavigationAction, decisionHandler: @escaping @MainActor @Sendable (WKNavigationActionPolicy) -> Void) {
            switch WebViewDownloadPolicy.decision(for: navigationAction, in: webView) {
            case .download:
                decisionHandler(.download)
            case .openExternally(let targetURL):
                NSWorkspace.shared.open(targetURL)
                decisionHandler(.cancel)
            case .cancel:
                decisionHandler(.cancel)
            case .allow:
                decisionHandler(.allow)
            }
        }

        @MainActor
        func webView(_ webView: WKWebView, decidePolicyFor navigationResponse: WKNavigationResponse, decisionHandler: @escaping @MainActor @Sendable (WKNavigationResponsePolicy) -> Void) {
            if WebViewDownloadPolicy.shouldDownloadResponse(
                isForMainFrame: navigationResponse.isForMainFrame,
                canShowMIMEType: navigationResponse.canShowMIMEType,
                response: navigationResponse.response
            ) {
                decisionHandler(.download)
                return
            }
            decisionHandler(.allow)
        }

        @MainActor
        func webView(_ webView: WKWebView, navigationAction: WKNavigationAction, didBecome download: WKDownload) {
            download.delegate = activeDownloadDelegate(for: webView)
        }

        @MainActor
        func webView(_ webView: WKWebView, navigationResponse: WKNavigationResponse, didBecome download: WKDownload) {
            download.delegate = activeDownloadDelegate(for: webView)
        }

        @MainActor
        func webView(_ webView: WKWebView, didFailProvisionalNavigation navigation: WKNavigation!, withError error: Error) {
            pageLoader.navigationFailed(error)
        }

        @MainActor
        func webView(_ webView: WKWebView, didFinish navigation: WKNavigation!) {
            // Deliver any Platforms-overlay request that arrived while no
            // interactive page existed (window closed, pairing screen, or
            // mid-load) — the bridge holds the pending flag.
            WebViewBridge.shared.webViewDidFinishLoad()
        }

        private func resolve<T: Encodable>(requestID: String, payload: T) {
            guard let webView else { return }
            let encoder = JSONEncoder()
            guard
                let requestData = try? encoder.encode(requestID),
                let requestJSON = String(data: requestData, encoding: .utf8),
                let payloadData = try? encoder.encode(payload),
                let payloadJSON = String(data: payloadData, encoding: .utf8)
            else {
                reject(requestID: requestID, message: "Failed to encode native bridge payload")
                return
            }
            webView.evaluateJavaScript("window.__openMessageResolveNativeNotifications(\(requestJSON), \(payloadJSON));")
        }

        private func reject(requestID: String, message: String) {
            guard let webView else { return }
            let encoder = JSONEncoder()
            guard
                let requestData = try? encoder.encode(requestID),
                let requestJSON = String(data: requestData, encoding: .utf8),
                let messageData = try? encoder.encode(message),
                let messageJSON = String(data: messageData, encoding: .utf8)
            else {
                return
            }
            webView.evaluateJavaScript("window.__openMessageRejectNativeNotifications(\(requestJSON), \(messageJSON));")
        }

        private func resolveEmpty(requestID: String) {
            guard let webView else { return }
            let encoder = JSONEncoder()
            guard
                let requestData = try? encoder.encode(requestID),
                let requestJSON = String(data: requestData, encoding: .utf8)
            else {
                return
            }
            webView.evaluateJavaScript("window.__openMessageResolveNativeNotifications(\(requestJSON), null);")
        }

    }
}

@MainActor
final class WebViewDownloadDelegate: NSObject, WKDownloadDelegate {
    /// What reaches the user. Tests replace these.
    struct Panels {
        var moveToTrash: @MainActor (URL) throws -> Void = { try FileManager.default.trashItem(at: $0, resultingItemURL: nil) }
        var moveFile: @MainActor (URL, URL) throws -> Void = { try FileManager.default.moveItem(at: $0, to: $1) }
        var chooseDestination: @MainActor (String, NSWindow?) async -> URL? = WebViewDownloadDelegate.showSavePanel
        var showFailure: @MainActor (NSWindow?) -> Void = WebViewDownloadDelegate.showFailureAlert
    }

    weak var webView: WKWebView?
    private let panels: Panels
    private struct Running {
        /// Where the download is written until it is complete.
        let partial: URL
        let chosen: URL
        /// The file at `chosen` when the user agreed to replace it, if any.
        let replaced: FileVersion?
    }

    private struct FileVersion: Equatable {
        let number: Int?, size: Int?, modified: Date?

        init?(_ url: URL) {
            guard let found = try? FileManager.default.attributesOfItem(atPath: url.path) else { return nil }
            number = found[.systemFileNumber] as? Int
            size = found[.size] as? Int
            modified = found[.modificationDate] as? Date
        }
    }

    private var running: [ObjectIdentifier: Running] = [:]

    init(panels: Panels = Panels()) {
        self.panels = panels
        super.init()
    }

    func download(
        _ download: WKDownload,
        decideDestinationUsing response: URLResponse,
        suggestedFilename: String
    ) async -> URL? {
        let window = webView?.window ?? NSApp?.keyWindow
        if let status = (response as? HTTPURLResponse)?.statusCode, !(200..<300).contains(status) {
            // The body is the backend's error text, not the file.
            panels.showFailure(window)
            return nil
        }
        let resolvedName = WebViewDownloadPolicy.sanitizedFilename(
            suggestedFilename: suggestedFilename,
            mimeType: response.mimeType
        )
        guard let chosen = await panels.chooseDestination(resolvedName, window) else { return nil }
        do {
            // A download can still fail, so a file it replaces stays until the
            // new one is complete. This folder is on the same disk.
            let folder = try FileManager.default.url(for: .itemReplacementDirectory, in: .userDomainMask, appropriateFor: chosen, create: true)
            let partial = folder.appendingPathComponent(chosen.lastPathComponent)
            running[ObjectIdentifier(download)] = Running(partial: partial, chosen: chosen, replaced: FileVersion(chosen))
            return partial
        } catch {
            NSLog("OpenMessage could not prepare a download: %@", error.localizedDescription)
            panels.showFailure(window)
            return nil
        }
    }

    func downloadDidFinish(_ download: WKDownload) {
        guard let file = running.removeValue(forKey: ObjectIdentifier(download)) else { return }
        defer { try? FileManager.default.removeItem(at: file.partial.deletingLastPathComponent()) }
        do {
            try Self.markAsReceived(file.partial)
            if let replaced = file.replaced, replaced == FileVersion(file.chosen) {
                do {
                    try panels.moveToTrash(file.chosen)
                } catch {
                    // Not every disk has a Trash. The new file gets another name.
                    NSLog("OpenMessage could not move a replaced file to the Trash: %@", error.localizedDescription)
                }
            }
            try move(file.partial, to: file.chosen)
        } catch {
            NSLog("OpenMessage could not save a download: %@", error.localizedDescription)
            panels.showFailure(webView?.window ?? NSApp?.keyWindow)
        }
    }

    /// Moves to `chosen` or, if something is there by now, to the next free
    /// name. moveItem never replaces a file.
    private func move(_ partial: URL, to chosen: URL, tries: Int = 5) throws {
        do {
            try panels.moveFile(partial, Self.unusedName(chosen))
        } catch let error as CocoaError where error.code == .fileWriteFileExists && tries > 1 {
            try move(partial, to: chosen, tries: tries - 1)
        }
    }

    private static func unusedName(_ chosen: URL) -> URL {
        let folder = chosen.deletingLastPathComponent()
        // Shortened, so the number fits in the 255 that a file name may have.
        let name = chosen.deletingPathExtension().lastPathComponent.prefix(60)
        let ending = chosen.pathExtension.isEmpty ? "" : ".\(chosen.pathExtension)"
        var candidate = chosen, number = 2
        while FileVersion(candidate) != nil {
            candidate = folder.appendingPathComponent("\(name) \(number)\(ending)")
            number += 1
        }
        return candidate
    }

    /// Marks the file as coming from someone else, so macOS checks it before
    /// it runs, as it does for a browser's downloads.
    private static func markAsReceived(_ url: URL) throws {
        var file = url
        var values = URLResourceValues()
        values.quarantineProperties = [
            kLSQuarantineAgentNameKey as String: "OpenMessage",
            kLSQuarantineTypeKey as String: kLSQuarantineTypeInstantMessageAttachment as String,
        ]
        try file.setResourceValues(values)
    }

    private static func showFailureAlert(in window: NSWindow?) {
        let alert = NSAlert()
        alert.messageText = "Couldn't save this file"
        alert.informativeText = "Check that the account is connected and the disk has room, then try again. If it still fails, ask the sender to send it again."
        if let window { alert.beginSheetModal(for: window) } else { alert.runModal() }
    }

    private static func showSavePanel(_ name: String, in window: NSWindow?) async -> URL? {
        let panel = NSSavePanel()
        panel.nameFieldStringValue = name
        panel.canCreateDirectories = true
        panel.isExtensionHidden = false
        if let downloadsURL = FileManager.default.urls(for: .downloadsDirectory, in: .userDomainMask).first {
            panel.directoryURL = downloadsURL
        }
        let modalResponse: NSApplication.ModalResponse = await withCheckedContinuation { continuation in
            if let window {
                panel.beginSheetModal(for: window) { result in
                    continuation.resume(returning: result)
                }
            } else {
                panel.begin { result in
                    continuation.resume(returning: result)
                }
            }
        }
        return modalResponse == .OK ? panel.url : nil
    }

    func download(_ download: WKDownload, didFailWithError error: Error, resumeData: Data?) {
        NSLog("OpenMessage download failed: %@", error.localizedDescription)
        if let file = running.removeValue(forKey: ObjectIdentifier(download)) {
            try? FileManager.default.removeItem(at: file.partial.deletingLastPathComponent())
        } else if (error as? URLError)?.code == .cancelled {
            // No destination was given: the user closed the save panel, or
            // already saw why it failed.
            return
        }
        panels.showFailure(webView?.window ?? NSApp?.keyWindow)
    }
}
