import AppKit
import Darwin
import WebKit
import XCTest
@testable import OpenMessage

/// WebKit asks macOS which buttons are down. Sent events don't change that, so a
/// drag would look like a move with no button and the page would end it.
private enum HeldButtons {
    nonisolated(unsafe) static var mask = 0
    static let install: Void = {
        guard let method = class_getClassMethod(NSEvent.self, #selector(getter: NSEvent.pressedMouseButtons)) else { return }
        let block: @convention(block) (AnyObject) -> Int = { _ in mask }
        method_setImplementation(method, imp_implementationWithBlock(block))
    }()
}

@MainActor
final class NewFeaturesWebViewTests: XCTestCase {
    private struct Failure: Error, CustomStringConvertible {
        let description: String
        init(_ description: String) { self.description = description }
    }

    /// A test program can't become the active app on a CI Mac, so its window never
    /// becomes key and the page counts as unfocused. WebKit's own tests do the same.
    private final class ActiveWindow: NSWindow {
        override var isKeyWindow: Bool { true }
        override var isMainWindow: Bool { true }
        override var canBecomeKey: Bool { true }
    }

    @MainActor
    private final class Navigation: NSObject, WKNavigationDelegate {
        var loads = 0

        func webView(_ webView: WKWebView, didFinish navigation: WKNavigation!) {
            loads += 1
        }

        func webView(_ webView: WKWebView, decidePolicyFor action: WKNavigationAction,
                     decisionHandler: @escaping @MainActor @Sendable (WKNavigationActionPolicy) -> Void) {
            switch WebViewDownloadPolicy.decision(for: action, in: webView) {
            case .allow: decisionHandler(.allow)
            case .download: decisionHandler(.download)
            case .cancel, .openExternally: decisionHandler(.cancel)
            }
        }
    }

    private var folder: URL!
    private var backend: Process?
    private var baseURL: URL!
    private var window: NSWindow!
    private var webView: WKWebView!
    private let navigation = Navigation()
    private let dialogs = WebPageDialogs()
    private var nativeMenus: [[String]] = []
    private var lastReceipts = "not queried"
    private var eventNumber = 0
    private let session: URLSession = {
        let config = URLSessionConfiguration.ephemeral
        config.urlCredentialStorage = nil
        config.requestCachePolicy = .reloadIgnoringLocalCacheData
        config.timeoutIntervalForResource = 5
        return URLSession(configuration: config)
    }()

    override func setUp() async throws {
        guard let path = ProcessInfo.processInfo.environment["OPENMESSAGE_E2E_SERVER"], !path.isEmpty else {
            throw XCTSkip("Set OPENMESSAGE_E2E_SERVER to the built cmd/e2e-server")
        }

        folder = FileManager.default.temporaryDirectory.appendingPathComponent("webview-\(UUID())")
        try FileManager.default.createDirectory(at: folder, withIntermediateDirectories: true)
        let token = String(repeating: "e2e0", count: 16)
        try token.write(to: folder.appendingPathComponent(LocalControlAuth.tokenFileName), atomically: true, encoding: .utf8)
        let port = try freePort()
        baseURL = URL(string: "http://127.0.0.1:\(port)/")!
        let process = Process()
        process.executableURL = URL(fileURLWithPath: path)
        process.currentDirectoryURL = folder
        // The server creates its own data directory under TMPDIR.
        process.environment = [
            "TMPDIR": folder.path, "HOME": folder.path,
            "OPENMESSAGES_E2E_PORT": String(port),
            "OPENMESSAGES_E2E_CONTROL_TOKEN": token,
        ]
        try process.run()
        backend = process
        try await wait("fixture server ready on \(port)") {
            guard process.isRunning else {
                throw Failure("Expected a running server, got exit \(process.terminationStatus)")
            }
            return (try? await self.request("healthz")) == Data("ok".utf8)
        }

        _ = HeldButtons.install
        let app = NSApplication.shared
        app.setActivationPolicy(.regular)
        let config = WKWebViewConfiguration()
        // Match WebViewContainer without connecting to the user's accounts or contacts.
        config.websiteDataStore = .nonPersistent()
        config.preferences.setValue(true, forKey: "developerExtrasEnabled")
        config.userContentController.addUserScript(WKUserScript(
            source: Self.probe, injectionTime: .atDocumentStart, forMainFrameOnly: true
        ))
        let frame = NSRect(x: 0, y: 0, width: 1200, height: 800)
        webView = WKWebView(frame: frame, configuration: config)
        webView.setValue(false, forKey: "drawsBackground")
        webView.navigationDelegate = navigation
        webView.uiDelegate = dialogs
        window = ActiveWindow(contentRect: frame, styleMask: [.titled, .resizable], backing: .buffered, defer: false)
        window.isReleasedWhenClosed = false
        window.contentView = webView
        window.acceptsMouseMovedEvents = true
        window.center()
        window.makeKeyAndOrderFront(nil)
        app.activate(ignoringOtherApps: true)
        window.orderFrontRegardless()
        window.makeFirstResponder(webView)
        keepPageVisible()
        NotificationCenter.default.post(name: NSWindow.didBecomeKeyNotification, object: window)

        let url = await LocalControlAuth.authorizedUIURL(baseURL: baseURL, dataDirectory: folder.path, session: session)
        webView.load(URLRequest(url: url))
        try await pageReady(after: 0)
    }

    /// Other windows can cover this one on a CI Mac, and WebKit then hides the page.
    private func keepPageVisible() {
        let selector = NSSelectorFromString("_setWindowOcclusionDetectionEnabled:")
        guard webView.responds(to: selector), let method = webView.method(for: selector) else {
            print("NOTE this WebKit has no switch for covered windows")
            return
        }
        typealias Setter = @convention(c) (AnyObject, Selector, Bool) -> Void
        unsafeBitCast(method, to: Setter.self)(webView, selector, false)
    }

    private func freePort() throws -> UInt16 {
        let fd = Darwin.socket(AF_INET, SOCK_STREAM, 0)
        guard fd >= 0 else { throw Failure("Expected a loopback socket, got errno \(errno)") }
        defer { Darwin.close(fd) }
        var address = sockaddr_in()
        var length = socklen_t(MemoryLayout<sockaddr_in>.size)
        address.sin_len = UInt8(length)
        address.sin_family = sa_family_t(AF_INET)
        address.sin_addr.s_addr = inet_addr("127.0.0.1")
        let bound = withUnsafeMutablePointer(to: &address) {
            $0.withMemoryRebound(to: sockaddr.self, capacity: 1) {
                Darwin.bind(fd, $0, length) == 0 && Darwin.getsockname(fd, $0, &length) == 0
            }
        }
        let port = UInt16(bigEndian: address.sin_port)
        guard bound, port > 0, port != 7007 else {
            throw Failure("Expected a free test port, got \(port) (errno \(errno))")
        }
        return port
    }

    private func request(_ path: String, body: [String: Any]? = nil) async throws -> Data {
        var request = LocalControlAuth.request(baseURL.appendingPathComponent(path),
                                              method: body == nil ? "GET" : "POST", dataDirectory: folder.path)
        if let body {
            request.setValue("application/json", forHTTPHeaderField: "Content-Type")
            request.httpBody = try JSONSerialization.data(withJSONObject: body)
        }
        let (data, response) = try await session.data(for: request)
        let status = (response as? HTTPURLResponse)?.statusCode ?? 0
        guard status == 200 else {
            throw Failure("Expected \(path) HTTP 200, got \(status) \(String(decoding: data, as: UTF8.self))")
        }
        return data
    }

    private func pageReady(after previousLoads: Int) async throws {
        try await wait("a new document in the key window") {
            self.navigation.loads > previousLoads && self.window.isKeyWindow && !self.webView.isLoading
        }
        try await expect("focused, visible chat list",
                         "document.hasFocus() && !document.hidden && visible(one('#conversation-list .convo-name'))")
    }

    override func tearDown() async throws {
        NotificationCenter.default.removeObserver(self, name: NSMenu.didBeginTrackingNotification, object: nil)
        if let run = testRun, run.failureCount + run.unexpectedExceptionCount > 0, webView != nil {
            await saveSnapshot()
        }
        webView?.stopLoading()
        window?.close()
        webView = nil
        window = nil
        session.invalidateAndCancel()
        if let process = backend, process.isRunning {
            process.terminate()
            let deadline = ContinuousClock.now + .seconds(3)
            while process.isRunning && ContinuousClock.now < deadline {
                try await Task.sleep(for: .milliseconds(25))
            }
            if process.isRunning { Darwin.kill(process.processIdentifier, SIGKILL) }
        }
        if let folder { try FileManager.default.removeItem(at: folder) }
    }

    private func saveSnapshot() async {
        guard let path = ProcessInfo.processInfo.environment["OPENMESSAGE_SNAPSHOTS"], !path.isEmpty else { return }
        do {
            let directory = URL(fileURLWithPath: path, isDirectory: true)
            try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
            let image = try await webView.takeSnapshot(configuration: nil)
            guard let tiff = image.tiffRepresentation,
                  let png = NSBitmapImageRep(data: tiff)?.representation(using: .png, properties: [:]) else {
                throw Failure("Expected a PNG, got no image data")
            }
            try png.write(to: directory.appendingPathComponent("\(name).png"))
        } catch {
            XCTFail("Could not save \(name) snapshot: \(error)")
        }
    }

    // Count real requests, including duplicates that a single reaction pill could hide.
    private static let probe = """
        (() => {
          const p = window.featureProbe = { posts: [], pasted: false, events: [] };
          for (const type of ['mousedown', 'mouseup', 'click', 'contextmenu', 'keydown'])
            addEventListener(type, e => p.events.push([type, e.isTrusted, e.key || [e.clientX, e.clientY]].join(' ')), true);
          addEventListener('pointermove', e => {
            p.move = [e.isTrusted, e.clientX, e.clientY, e.buttons, e.target.className, e.target.dataset?.emoji].join(' ');
          }, true);
          let down;
          addEventListener('pointerdown', e => {
            if (!e.isTrusted) return;
            down = e;
            p.releasedOnSpot = null;
          }, true);
          addEventListener('pointerup', e => {
            // A tall menu can cover the tile before the button comes up.
            if (e.isTrusted && down && e.pointerId === down.pointerId &&
                e.clientX === down.clientX && e.clientY === down.clientY) {
              p.releasedOnSpot = down.target.closest('button')?.dataset.base;
            }
            down = null;
          }, true);
          addEventListener('contextmenu', e => { if (e.isTrusted) p.context = e; }, true);
          addEventListener('paste', e => { if (e.isTrusted) p.pasted = true; }, true);
          const send = window.fetch;
          window.fetch = function(url, options) {
            const result = send.apply(this, arguments);
            if (options?.method === 'POST') {
              const path = new URL(url, location.href).pathname;
              if (['/api/react', '/api/read-receipts', '/api/mark-read'].includes(path)) {
                const post = { path, body: JSON.parse(options.body), status: 'pending' };
                p.posts.push(post);
                result.then(r => post.status = r.status, () => post.status = 'failed');
              }
            }
            return result;
          };
        })()
        """

    private func read(_ expression: String) async throws -> Any {
        try await webView.evaluateJavaScript("""
            (() => {
              const one = s => document.querySelector(s);
              const all = s => Array.from(document.querySelectorAll(s));
              const visible = el => !!el?.getClientRects().length && getComputedStyle(el).visibility === 'visible';
              const active = document.activeElement;
              const panel = one('.emoji-full-panel.show');
              const search = panel?.querySelector('.emoji-search input');
              const tiles = () => all('.emoji-full-panel.show .emoji-grid button').filter(visible);
              const menu = panel?.querySelector('.emoji-variant-popover.show');
              const input = one('#compose-input')?.value;
              const p = window.featureProbe;
              const posts = path => p.posts.filter(r => r.path === path);
              const global = one('#read-receipts-btn')?.getAttribute('aria-pressed');
              const modes = all('#contact-popover .rr-segmented-btn').filter(visible);
              return (\(expression));
            })()
            """)
    }

    private func observed() async -> String {
        guard webView != nil else { return "no web view" }
        let state = try? await read("""
            JSON.stringify({
              ready: document.readyState, visibility: document.visibilityState, focused: document.hasFocus(),
              chat: one('#chat-header-name')?.textContent, panel: panel?.id, search: search?.value, input,
              tiles: tiles().slice(0, 12).map(b => [b.dataset.base, b.dataset.emoji, b.textContent]),
              menu: menu && Array.from(menu.querySelectorAll('button'), b => b.textContent),
              expanded: one('.emoji-grid button[aria-expanded=true]')?.dataset.base,
              hover: menu?.querySelector('.drag-hover')?.textContent,
              focus: [active?.tagName, active?.id, active?.className, active?.dataset.emoji],
              contextPrevented: p?.context?.defaultPrevented, releasedOnSpot: p?.releasedOnSpot, pasted: p?.pasted,
              events: p?.events.slice(-8), move: p?.move,
              hovered: all(':hover').slice(-2).map(e => e.className || e.tagName), global, modes: modes.map(b => [b.textContent, b.ariaChecked, b.ariaDisabled]),
              messages: all('#messages-area .msg.received').slice(-3).map(m => [m.dataset.msgId, m.innerText]),
              reactions: all('.reaction-pill').map(b => [b.textContent, b.title]), posts: p?.posts,
              feedback: one('#thread-feedback')?.innerText,
              layout: (() => {
                const box = el => { if (!el) return null; const r = el.getBoundingClientRect(); return [r.left, r.top, r.right, r.bottom].map(Math.round).join(','); };
                const tile = tiles()[0], r = tile?.getBoundingClientRect();
                const hit = r && document.elementsFromPoint(r.left + r.width / 2, r.top + r.height / 2);
                return { page: [innerWidth, innerHeight], area: box(one('#messages-area')), panel: box(panel), grid: box(panel?.querySelector('.emoji-grid')),
                  search: box(search), tile: box(tile), style: panel?.getAttribute('style'), classes: panel?.className, compose: box(one('#compose-input')),
                  hit: hit?.slice(0, 5).map(e => e.tagName + '.' + e.className) };
              })()
            })
            """) as? String
        let place = "app active \(NSApp.isActive), window visible \(window.isVisible), uncovered \(window.occlusionState.contains(.visible)), first responder \(String(describing: window.firstResponder.map { type(of: $0) }))"
        return "\(state ?? "unavailable"), \(place), native menus \(nativeMenus), server receipts \(lastReceipts)"
    }

    private func wait(_ expected: String, until matches: () async throws -> Bool) async throws {
        let deadline = ContinuousClock.now + .seconds(12)
        do {
            repeat {
                if try await matches() {
                    print("PASS \(expected)")
                    return
                }
                try await Task.sleep(for: .milliseconds(30))
            } while ContinuousClock.now < deadline
        } catch {
            throw Failure("Expected \(expected), got \(error). Page had \(await observed())")
        }
        throw Failure("Expected \(expected). Page had \(await observed())")
    }

    private func expect(_ expected: String, _ condition: String) async throws {
        try await wait(expected) {
            try await self.read("Boolean(\(condition))") as? Bool == true
        }
    }

    // Hit test the center so a covered or clipped control cannot pass.
    private func point(_ selector: String, named name: String = "") async throws -> NSPoint {
        var point = NSPoint.zero
        try await wait("uncovered \(selector) \(name)") {
            let result = try await self.read("""
                (() => {
                  const el = all("\(selector)").find(el => visible(el) &&
                    (!'\(name)' || el.textContent.trim() === '\(name)'));
                  if (!el || el.disabled) return [];
                  if ('\(name)') el.scrollIntoView({block: 'nearest'});
                  const r = el.getBoundingClientRect();
                  const x = r.left + r.width / 2, y = r.top + r.height / 2;
                  return el.contains(document.elementFromPoint(x, y)) ? [x, y] : [];
                })()
                """)
            guard let xy = result as? [NSNumber], xy.count == 2 else { return false }
            let view = self.webView!
            let x = CGFloat(xy[0].doubleValue), y = CGFloat(xy[1].doubleValue)
            point = view.convert(NSPoint(x: x, y: view.isFlipped ? y : view.bounds.height - y), to: nil)
            return true
        }
        return point
    }

    private func mouse(_ type: NSEvent.EventType, at point: NSPoint) throws {
        let event = NSEvent.mouseEvent(
            with: type, location: point, modifierFlags: [], timestamp: ProcessInfo.processInfo.systemUptime,
            windowNumber: window.windowNumber, context: nil, eventNumber: nextEventNumber(),
            clickCount: type == .mouseMoved ? 0 : 1, pressure: type == .leftMouseDown || type == .leftMouseDragged ? 1 : 0
        )
        guard let event else { throw Failure("Expected mouse event \(type) at \(point), got nil") }
        // In an app that isn't active, NSWindow keeps the first click for itself.
        // Hand the event to the view, as NSWindow does in the active app.
        switch type {
        case .leftMouseDown, .leftMouseDragged: HeldButtons.mask = 1
        case .rightMouseDown: HeldButtons.mask = 2
        default: HeldButtons.mask = 0
        }
        switch type {
        case .mouseMoved: webView.mouseMoved(with: event)
        case .leftMouseDown: webView.mouseDown(with: event)
        case .leftMouseDragged: webView.mouseDragged(with: event)
        case .leftMouseUp: webView.mouseUp(with: event)
        case .rightMouseDown: webView.rightMouseDown(with: event)
        case .rightMouseUp: webView.rightMouseUp(with: event)
        default: throw Failure("Expected a mouse event, got \(type)")
        }
    }

    private func nextEventNumber() -> Int {
        eventNumber += 1
        return eventNumber
    }

    private func click(_ selector: String, named name: String = "") async throws {
        let target = try await point(selector, named: name)
        try mouse(.mouseMoved, at: target)
        try mouse(.leftMouseDown, at: target)
        try mouse(.leftMouseUp, at: target)
    }

    private func key(_ characters: String, _ code: UInt16, _ flags: NSEvent.ModifierFlags = []) throws {
        for type in [NSEvent.EventType.keyDown, .keyUp] {
            let event = NSEvent.keyEvent(
                with: type, location: .zero, modifierFlags: flags, timestamp: ProcessInfo.processInfo.systemUptime,
                windowNumber: window.windowNumber, context: nil, characters: characters,
                charactersIgnoringModifiers: characters, isARepeat: false, keyCode: code
            )
            guard let event else { throw Failure("Expected key event \(type) for code \(code), got nil") }
            window.sendEvent(event)
        }
    }

    private func typeSearch(_ query: String) async throws {
        try await expect("empty picker search with keyboard focus", "search && active === search && !search.value")
        let codes: [Character: UInt16] = [
            "a": 0, "s": 1, "f": 3, "h": 4, "g": 5, "c": 8, "b": 11, "e": 14, "r": 15,
            "t": 17, "o": 31, "u": 32, "p": 35, "l": 37, "n": 45, "m": 46, " ": 49,
        ]
        for letter in query {
            guard let code = codes[letter] else { throw Failure("Missing key code for \(letter)") }
            try key(String(letter), code)
        }
        try await expect("search text '\(query)'", "search.value === '\(query)'")
    }

    private func openChat(_ name: String) async throws {
        try await click("#conversation-list .convo-name", named: name)
        try await expect("\(name) open with messages", """
            one('#chat-header-name')?.textContent === '\(name)' &&
            visible(one('#messages-area .msg')) && visible(one('#compose-emoji-btn'))
            """)
    }

    private let thumbs = "#compose-emoji-grid button[data-base='👍']"
    private let menu = ".emoji-full-panel.show .emoji-variant-popover.show"

    private func openComposer(search: String = "thumbs up") async throws {
        try await openChat("Sarah Chen")
        try await click("#compose-emoji-btn")
        try await expect("open emoji picker and empty composer", "panel?.id === 'compose-emoji-panel' && input === ''")
        if !search.isEmpty { try await typeSearch(search) }
        if search == "thumbs up" { try await checkThumb("👍") }
    }

    private func checkThumb(_ emoji: String) async throws {
        try await expect("one 👍 tile displaying \(emoji)", """
            tiles().length === 1 && tiles()[0].matches("\(thumbs)") &&
            tiles()[0].dataset.emoji === '\(emoji)' && tiles()[0].textContent === '\(emoji)'
            """)
    }

    private func checkThumbMenu() async throws {
        try await expect("open six-tone menu with no insertion", """
            input === '' && visible(menu) && one("\(thumbs)")?.getAttribute('aria-expanded') === 'true' &&
            menu.querySelectorAll('button').length === 6 &&
            ['👍','👍🏻','👍🏼','👍🏽','👍🏾','👍🏿'].every(tone =>
              Array.from(menu.querySelectorAll('button')).some(b => visible(b) && b.textContent === tone))
            """)
    }

    private func checkInsertion(_ emoji: String) async throws {
        try await expect("exactly \(emoji) in the composer and menu closed", "input === '\(emoji)' && !menu")
    }

    private func hold(_ selector: String, dragTo emoji: String? = nil) async throws {
        var spot = try await point(selector)
        try mouse(.mouseMoved, at: spot)
        try mouse(.leftMouseDown, at: spot)
        var released = false
        defer { if !released { try? mouse(.leftMouseUp, at: spot) } }
        try await Task.sleep(for: .milliseconds(700))
        if let emoji {
            let target = "\(menu) button[data-emoji='\(emoji)']"
            spot = try await point(target)
            try mouse(.leftMouseDragged, at: spot)
            try await expect("drag highlights \(emoji) before release without inserting",
                             "input === '' && one(\"\(target)\")?.classList.contains('drag-hover')")
        }
        try mouse(.leftMouseUp, at: spot)
        released = true
    }

    func testHoldAndChooseThumb() async throws {
        try await openComposer()
        try await hold(thumbs)
        try await expect("release on the original thumb", "p.releasedOnSpot === '👍'")
        try await checkThumbMenu()
        try await click("\(menu) button[data-emoji='👍🏽']")
        try await checkInsertion("👍🏽")
        try await checkThumb("👍🏽")
    }

    @objc private func menuBegan(_ notification: Notification) {
        guard let menu = notification.object as? NSMenu else { return }
        nativeMenus.append(menu.items.map(\.title))
        // Unblock the runner, but fail the check even if the web menu also opened.
        menu.cancelTracking()
    }

    func testRightClickAndChooseThumb() async throws {
        try await openComposer()
        NotificationCenter.default.addObserver(self, selector: #selector(menuBegan(_:)),
                                               name: NSMenu.didBeginTrackingNotification, object: nil)
        let spot = try await point(thumbs)
        try mouse(.mouseMoved, at: spot)
        try mouse(.rightMouseDown, at: spot)
        try mouse(.rightMouseUp, at: spot)
        try await expect("the page handled the trusted context menu event", "p.context?.defaultPrevented")
        try await checkThumbMenu()
        try await click("\(menu) button[data-emoji='👍🏼']")
        try await checkInsertion("👍🏼")
        guard nativeMenus.isEmpty else {
            throw Failure("Expected no native context menu. Page had \(await observed())")
        }
        print("PASS no native context menu")
    }

    func testDragToThumbVariant() async throws {
        try await openComposer()
        try await hold(thumbs, dragTo: "👍🏾")
        try await checkInsertion("👍🏾")
        try await checkThumb("👍🏾")
    }

    func testSearchThenEnter() async throws {
        try await openComposer()
        try key("\r", 36)
        try await checkInsertion("👍")
    }

    func testPasteThumbVariant() async throws {
        try await openComposer(search: "")
        try await expect("focused search", "active === search")
        let board = NSPasteboard.general
        board.clearContents()
        guard board.setString("👍🏿", forType: .string) else {
            throw Failure("Expected 👍🏿 on the pasteboard, write failed")
        }
        let change = board.changeCount
        defer { if board.changeCount == change { board.clearContents() } }
        // Command-V reaches the web view as this action, through the app's Edit menu.
        guard NSApp.sendAction(#selector(NSText.paste(_:)), to: webView, from: nil) else {
            throw Failure("Expected the web view to accept Paste")
        }
        try await expect("trusted paste of 👍🏿 into search", "p.pasted && search.value === '👍🏿'")
        try await checkThumb("👍🏿")
        try await click(thumbs)
        try await checkInsertion("👍🏿")
    }

    func testHoldAndChooseReaction() async throws {
        try await openChat("Sarah Chen")
        let last = "all('#messages-area .msg.received').at(-1)"
        try await expect("an incoming message to react to", "\(last)?.dataset.msgId")
        guard let id = try await read("\(last)?.dataset.msgId") as? String else {
            throw Failure("Expected a received message ID. Page had \(await observed())")
        }
        let message = "#messages-area .msg[data-msg-id='\(id)']"
        // WebKit drops a sent move with no button down, so a click puts the mouse on the message.
        try await click("\(message) > .msg-body")
        try await expect("reaction button under the mouse", "visible(one(\"\(message) .action-react\"))")
        try await click("\(message) .action-react")
        try await click("\(message) .emoji-picker.show .emoji-plus")
        try await typeSearch("shrug")
        let tile = "\(message) .emoji-full-panel.show .emoji-grid button[data-base='🤷']"
        try await expect("one shrug tile on message \(id)", "tiles().length === 1 && tiles()[0].matches(\"\(tile)\")")
        try await hold(tile)
        try await expect("18 shrug variants after release and no reaction yet", """
            p.releasedOnSpot === '🤷' && visible(menu) && menu.querySelectorAll('button').length === 18 &&
            posts('/api/react').length === 0
            """)
        try await click("\(menu) button[data-emoji='🤷🏾‍♀️']")
        try await expect("one accepted 🤷🏾‍♀️ reaction on \(id), confirmed on the message", """
            (() => {
              const reactions = posts('/api/react');
              const [sent] = reactions;
              const pills = all("\(message) .reaction-pill").filter(b => b.title.includes('You'));
              return !panel && reactions.length === 1 && sent.status === 200 && sent.body.action === 'add' &&
                sent.body.message_id === '\(id)' && sent.body.emoji === '🤷🏾‍♀️' &&
                pills.length === 1 && !pills[0].classList.contains('reaction-pill-pending') &&
                pills[0].textContent.trim() === '🤷🏾‍♀️';
            })()
            """)
    }

    /// Option-Tab reaches buttons when Mac keyboard navigation is off.
    private var tabToButtons: NSEvent.ModifierFlags { NSApp.isFullKeyboardAccessEnabled ? [] : .option }

    private func down() throws { try key("\u{f701}", 125, [.numericPad, .function]) }

    func testDownInFacepalmMenu() async throws {
        try await openComposer(search: "facepalm")
        try await expect("one facepalm tile", "tiles().length === 1 && tiles()[0].dataset.base === '🤦'")
        try key("\t", 48, tabToButtons)
        try await expect("Tab from search focuses 🤦", "active === tiles()[0]")
        try down()
        try await expect("Down opens the menu with focus on 🤦",
                         "menu?.contains(active) && active.dataset.emoji === '🤦'")
        try key("\u{f703}", 124, [.numericPad, .function])
        try await expect("Right focuses 🤦🏻", "menu?.contains(active) && active.dataset.emoji === '🤦🏻'")
        try down()
        try await expect("Down moves focus one row to 🤦🏻‍♂️",
                         "menu?.contains(active) && active.dataset.emoji === '🤦🏻‍♂️'")
    }

    func testTabLeavesFacepalmMenuForShrug() async throws {
        // Keep both adjacent tiles in the results while tabbing in from search.
        try await openComposer(search: "person")
        let index = "tiles().findIndex(b => b.dataset.base === '🤦')"
        try await expect("🤦 followed by 🤷", "\(index) >= 0 && tiles()[\(index) + 1]?.dataset.base === '🤷'")
        let facepalm = "#compose-emoji-grid button[data-base='🤦']"
        try await hold(facepalm)
        try await expect("facepalm menu after release", "p.releasedOnSpot === '🤦' && visible(menu)")
        try await click("\(menu) button[data-emoji='🤦🏻‍♀️']")
        try await checkInsertion("🤦🏻‍♀️")
        try await click("#compose-emoji-search")
        try await expect("search focused again", "active === search")
        guard let steps = try await read(index) as? Int, steps >= 0 else {
            throw Failure("Expected a facepalm tile. Page had \(await observed())")
        }
        for i in 0...steps {
            try key("\t", 48, tabToButtons)
            try await expect("keyboard focus on tile \(i + 1)", "active === tiles()[\(i)]")
        }
        try down()
        try await expect("Down expands 🤦 and focuses its saved variant 🤦🏻‍♀️", """
            menu?.contains(active) && active.dataset.emoji === '🤦🏻‍♀️' &&
            one('#compose-emoji-grid [data-base="🤦"]').getAttribute('aria-expanded') === 'true'
            """)
        try key("\t", 48)
        // With keyboard navigation off, plain Tab skips all buttons on a Mac.
        let next = NSApp.isFullKeyboardAccessEnabled ? "active === one('#compose-emoji-grid [data-base=\"🤷\"]')" : "!active.closest('.emoji-grid')"
        try await expect("Tab closes the menu and moves on as Tab does on this Mac", """
            !menu && one('#compose-emoji-grid [data-base="🤦"]').getAttribute('aria-expanded') === 'false' && \(next)
            """)
    }

    private struct Message: Decodable {
        let v2_message_id: String
        let source_id: String
        let conversation_id: String
    }

    private struct Receipt: Decodable {
        let platform: String
        let message_ids: [String]
    }

    private func checkMode(_ mode: String, global: Bool) async throws {
        let label = global ? "Default (On)" : "Default (Off)"
        try await expect("only \(mode) selected for Lisa, global \(global)", """
            global === '\(global)' && modes.length === 3 &&
            modes.map(b => b.textContent).join('|') === '\(label)|Always on|Always off' &&
            modes.every(b => b.getAttribute('aria-disabled') === 'false' &&
              b.getAttribute('aria-checked') === String(b.dataset.rrMode === '\(mode)')) &&
            modes.some(b => b.dataset.rrMode === '\(mode)')
            """)
    }

    private func checkAfterReload(_ mode: String, global: Bool) async throws {
        let loads = navigation.loads
        webView.reload()
        try await pageReady(after: loads)
        try await openChat("Lisa Rodriguez")
        try await click("#chat-header-name")
        try await checkMode(mode, global: global)
    }

    private func receiveWhatsAppMessage() async throws -> Message {
        let time = Int64(Date().timeIntervalSince1970 * 1000)
        let body = "WebKit receipt \(time)"
        let data = try await request("_e2e/messages", body: [
            "conversation_id": "conv5", "body": body, "timestamp_ms": time,
            "sender_name": "Lisa Rodriguez", "sender_number": "+12025550109",
        ])
        let message = try JSONDecoder().decode(Message.self, from: data)
        let selector = "#messages-area .msg.received[data-msg-id='\(message.v2_message_id)'] > .msg-body"
        try await expect("incoming \(body) visible in the focused WhatsApp chat", """
            document.hasFocus() && !document.hidden && one("\(selector)")?.innerText.includes('\(body)')
            """)
        _ = try await point(selector)
        // The page schedules the local read and the receipt check together.
        try await expect("local read through \(time) for the new message", """
            posts('/api/mark-read').some(r => r.status === 200 && r.body.up_to_ms === \(time) &&
              r.body.conversation_id === '\(message.conversation_id)')
            """)
        return message
    }

    private func receipts() async throws -> [Receipt] {
        let data = try await request("_e2e/read-receipts")
        lastReceipts = String(decoding: data, as: UTF8.self)
        return try JSONDecoder().decode([Receipt].self, from: data)
    }

    private func expectNone(for message: Message) async throws {
        try await expect("no page request for \(message.v2_message_id)", """
            !posts('/api/read-receipts').some(r => r.body.messages.some(m =>
              m.message_id === '\(message.v2_message_id)' || m.source_id === '\(message.source_id)'))
            """)
        guard try await receipts().isEmpty else {
            throw Failure("Expected no server receipts for \(message.source_id). Page had \(await observed())")
        }
        print("PASS no server receipts for \(message.source_id)")
    }

    private func expectReceipt(for message: Message) async throws {
        try await wait("WhatsApp receipt for \(message.source_id)") {
            let calls = try await self.receipts()
            return calls.contains { $0.platform == "whatsapp" && $0.message_ids.contains(message.source_id) }
        }
    }

    func testAlwaysOnWithGlobalOff() async throws {
        try await openChat("Lisa Rodriguez")
        try await click("#chat-header-name")
        try await checkMode("default", global: false)
        try await click("#chat-header-name")
        let message = try await receiveWhatsAppMessage()
        try await expectNone(for: message)
        try await click("#chat-header-name")
        try await click("#contact-popover [data-rr-mode='on']")
        try await checkMode("on", global: false)
        try await expectReceipt(for: message)
        try await checkAfterReload("on", global: false)
    }

    func testAlwaysOffWithGlobalOn() async throws {
        try await openChat("Lisa Rodriguez")
        try await click("#chat-header-name")
        try await checkMode("default", global: false)
        try await click("#contact-popover [data-rr-mode='off']")
        try await checkMode("off", global: false)
        try await click("#read-receipts-btn")
        try await expect("global receipts enabled and contact panel dismissed",
                         "global === 'true' && one('#contact-popover').hidden")
        let message = try await receiveWhatsAppMessage()
        try await expectNone(for: message)
        try await checkAfterReload("off", global: true)
        try await expectNone(for: message)

        // Prove that the same message was eligible once the override is removed.
        try await click("#contact-popover [data-rr-mode='default']")
        try await checkMode("default", global: true)
        try await expectReceipt(for: message)
    }
}
