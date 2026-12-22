import Foundation
import Combine
import AppKit
import UserNotifications
import os

/// Subscribes to backend invalidations and sends native macOS notifications.
@MainActor
final class NotificationManager: NSObject, ObservableObject, UNUserNotificationCenterDelegate {
    struct BridgeState: Encodable {
        let supported: Bool
        let enabled: Bool
        let permission: String
    }

    struct ConversationSummary: Decodable {
        let conversationID: String
        private let lastMessageTS: Int64
        private let lastIncomingTS: Int64?
        let name: String?
        let notificationMode: String?

        enum CodingKeys: String, CodingKey {
            case conversationID = "ConversationID"
            case lastMessageTS = "LastMessageTS"
            case lastIncomingTS = "last_incoming_ts"
            case name = "Name"
            case notificationMode = "notification_mode"
        }

        /// The time to watch for new messages. Your own send raises the chat's
        /// time, which would then hide a message written before yours that arrives
        /// after it. It is 0 when nobody has written to you lately. The older
        /// store doesn't say when a message last came in.
        var newestTS: Int64 { lastIncomingTS ?? lastMessageTS }

        /// The time to remember for this chat, where `previous` is the one from the
        /// last scan, or 0 without one. If nobody has written lately, the old time
        /// stays, so your own send can't hide a reply that is still on its way.
        func seenTS(after previous: Int64) -> Int64 {
            previous == 0 && newestTS == 0 ? lastMessageTS : max(previous, newestTS)
        }

        var isMuted: Bool { notificationMode == "muted" }
        var isMentionsOnly: Bool { notificationMode == "mentions" }

        /// The messages newer than `since` that this chat notifies for.
        func notifiable(_ messages: [MessageSummary], since: Int64, identityName: String) -> [MessageSummary] {
            guard !isMuted else { return [] }
            return messages.filter {
                !$0.isFromMe && $0.timestampMS > since && (!isMentionsOnly || $0.mentions(identityName: identityName))
            }
        }
    }

    struct MessageSummary: Decodable {
        let messageID: String
        let timestampMS: Int64
        let isFromMe: Bool
        let body: String?
        let senderName: String?
        let mentionsMe: Bool?

        enum CodingKeys: String, CodingKey {
            case messageID = "MessageID"
            case timestampMS = "TimestampMS"
            case isFromMe = "IsFromMe"
            case body = "Body"
            case senderName = "SenderName"
            case mentionsMe = "mentions_me"
        }

        /// Whether the message mentions you: the service said so, or the text has
        /// your full or first name as a word of its own. The page has the same
        /// rule, in messageMentionsIdentity (index.html).
        func mentions(identityName: String) -> Bool {
            if mentionsMe == true { return true }
            let words = identityName.split(whereSeparator: \.isWhitespace)
            guard let body, let first = words.first else { return false }
            let fullName = identityName.trimmingCharacters(in: .whitespacesAndNewlines)
            return [fullName, String(first)].contains { name in
                name.utf16.count >= 3 && body.range(
                    of: "(^|[^a-z0-9])\(NSRegularExpression.escapedPattern(for: name))([^a-z0-9]|$)",
                    options: [.regularExpression, .caseInsensitive]
                ) != nil
            }
        }
    }

    private struct IdentityStatus: Decodable {
        let identity_name: String?
    }

    /// Your name in the status route's answer, or nil when that is an error.
    nonisolated static func identityName(statusCode: Int?, data: Data) -> String? {
        guard statusCode == 200, let status = try? JSONDecoder().decode(IdentityStatus.self, from: data) else { return nil }
        return status.identity_name ?? ""
    }

    private struct PlatformStatus: Decodable {
        struct Google: Decodable {
            let connected: Bool?
            let paired: Bool?
            let needs_repair: Bool?
        }
        let google: Google?
    }

    private let logger = Logger(subsystem: "com.openmessage.app", category: "Notifications")
    private let defaults = UserDefaults.standard
    private let baseURL: URL
    private let dataDirectory: String
    private var streamTask: Task<Void, Never>?
    private var healthTask: Task<Void, Never>?
    private var bootstrapTask: Task<Void, Never>?
    private var silenceLatch: SilenceNotificationLatch
    private let silenceLatchKey = "silenceNotifiedEpisodes"
    private var smsLatch: SilenceNotificationLatch
    private let smsLatchKey = "smsStoppedNotifiedEpisodes"
    private var chatTimes = ChatTimes()
    private var seenMessageIDs = Set<String>()
    private var seenMessageOrder: [String] = []
    private var preferenceEnabled: Bool
    private var identityName = ""
    // Platform keys currently in a notified "needs attention" state, so we alert
    // on the rising edge only (once per outage) and re-arm after recovery. The
    // failure this guards against is a platform silently dying for days — the
    // 15-day Google staleness that motivated this.
    private var alertedBrokenPlatforms = Set<String>()

    private let recentConversationLimit = 50
    // The backend returns the oldest first, so a new message can come after many
    // that you sent or that don't notify.
    private let messageLimit = 1000
    private let reconnectDelay: Duration = .seconds(2)
    private let healthCheckInterval: Duration = .seconds(300)
    /// More than one read returns, or a second read could count a message again.
    private let seenMessageCap = 2000
    private let preferenceKey = "desktopNotificationsEnabled"

    init(baseURL: URL, dataDirectory: String) {
        self.baseURL = baseURL
        self.dataDirectory = dataDirectory
        if defaults.object(forKey: preferenceKey) == nil {
            defaults.set(true, forKey: preferenceKey)
        }
        self.preferenceEnabled = defaults.bool(forKey: preferenceKey)
        self.silenceLatch = SilenceNotificationLatch(storedValue: defaults.object(forKey: silenceLatchKey))
        self.smsLatch = SilenceNotificationLatch(storedValue: defaults.object(forKey: smsLatchKey))
        super.init()
        UNUserNotificationCenter.current().delegate = self
    }

    func start() {
        stop()
        bootstrapTask = Task {
            await startIfAllowed()
        }
    }

    func stop() {
        bootstrapTask?.cancel()
        bootstrapTask = nil
        streamTask?.cancel()
        streamTask = nil
        healthTask?.cancel()
        healthTask = nil
    }

    /// Helper that crosses the actor boundary returning only the Sendable
    /// auth status, not the full UNNotificationSettings (which is not Sendable).
    private nonisolated func currentAuthStatus() async -> UNAuthorizationStatus {
        let settings = await UNUserNotificationCenter.current().notificationSettings()
        return settings.authorizationStatus
    }

    func bridgeState() async -> BridgeState {
        let status = await currentAuthStatus()
        return BridgeState(
            supported: true,
            enabled: preferenceEnabled && isGranted(status),
            permission: permissionString(status)
        )
    }

    func setEnabled(_ enabled: Bool) async -> BridgeState {
        if !enabled {
            disablePreferenceAndStop()
            return await bridgeState()
        }

        preferenceEnabled = true
        defaults.set(true, forKey: preferenceKey)

        let status = await currentAuthStatus()
        if status == .notDetermined {
            let granted = await requestPermission()
            if !granted {
                disablePreferenceAndStop()
                return await bridgeState()
            }
        } else if !isGranted(status) {
            disablePreferenceAndStop()
            return await bridgeState()
        }

        await startIfAllowed()
        return await bridgeState()
    }

    func openSystemSettings() {
        let candidates = [
            "x-apple.systempreferences:com.apple.Notifications-Settings.extension",
            "x-apple.systempreferences:com.apple.preference.notifications",
        ]
        for raw in candidates {
            guard let url = URL(string: raw) else { continue }
            if NSWorkspace.shared.open(url) {
                return
            }
        }
    }

    nonisolated func userNotificationCenter(
        _ center: UNUserNotificationCenter,
        willPresent notification: UNNotification
    ) async -> UNNotificationPresentationOptions {
        let conversationID = notification.request.content.userInfo["conversationID"] as? String ?? ""
        // Suppress the banner and sound when the user is literally looking
        // at this conversation — keep it in Notification Center's list only.
        // On any uncertainty (webview not ready, JS error), fall back to
        // showing the banner; silently dropping a notification is the worse
        // failure.
        if !conversationID.isEmpty {
            let appActive = await MainActor.run { NSApp.isActive }
            if appActive {
                let active = await WebViewBridge.shared.activeConversationID()
                if active == conversationID {
                    return [.list]
                }
            }
        }
        if #available(macOS 11.0, *) {
            return [.banner, .list, .sound, .badge]
        } else {
            return [.alert, .sound, .badge]
        }
    }

    nonisolated func userNotificationCenter(
        _ center: UNUserNotificationCenter,
        didReceive response: UNNotificationResponse
    ) async {
        let conversationID = response.notification.request.content.userInfo["conversationID"] as? String ?? ""
        await MainActor.run {
            NSApp.activate(ignoringOtherApps: true)
            if !conversationID.isEmpty {
                WebViewBridge.shared.openConversation(conversationID)
            }
        }
    }

    private func startIfAllowed() async {
        guard preferenceEnabled else { return }
        let status = await currentAuthStatus()
        if status == .notDetermined {
            let granted = await requestPermission()
            guard granted else {
                disablePreferenceAndStop()
                return
            }
        } else if !isGranted(status) {
            return
        }

        // stop() or a newer start() may have run while permission was pending.
        guard !Task.isCancelled else { return }
        streamTask?.cancel()
        healthTask?.cancel()
        streamTask = Task {
            await primeBaseline()
            await runEventLoop()
        }
        // A platform going silent changes no connection state, so no "status"
        // event announces it. Re-check health on a timer as well.
        healthTask = Task {
            while !Task.isCancelled {
                try? await Task.sleep(for: healthCheckInterval)
                if Task.isCancelled { return }
                await checkPlatformHealth()
            }
        }
    }

    private func requestPermission() async -> Bool {
        await withCheckedContinuation { continuation in
            UNUserNotificationCenter.current().requestAuthorization(options: [.alert, .sound, .badge]) { granted, error in
                if let error {
                    self.logger.error("Notification permission error: \(error)")
                }
                self.logger.info("Notification permission granted: \(granted)")
                continuation.resume(returning: granted)
            }
        }
    }

    private func isGranted(_ status: UNAuthorizationStatus) -> Bool {
        switch status {
        case .authorized, .ephemeral, .provisional:
            return true
        default:
            return false
        }
    }

    private func permissionString(_ status: UNAuthorizationStatus) -> String {
        switch status {
        case .authorized, .ephemeral, .provisional:
            return "granted"
        case .denied:
            return "denied"
        case .notDetermined:
            return "default"
        @unknown default:
            return "default"
        }
    }

    private func runEventLoop() async {
        while !Task.isCancelled {
            do {
                try await streamEvents()
            } catch {
                logger.debug("Notification stream error: \(error)")
            }

            if Task.isCancelled {
                return
            }

            // Catch up after any reconnect or transport failure.
            await scanRecentConversations(notify: true)
            // Safety net: also re-check platform health here, so a needs-repair
            // flag that flips while our SSE stream is down isn't missed.
            await checkPlatformHealth()
            try? await Task.sleep(for: reconnectDelay)
        }
    }

    private func primeBaseline() async {
        await scanRecentConversations(notify: false)
    }

    private func streamEvents() async throws {
        let request = LocalControlAuth.request(apiURL(pathComponents: ["api", "events"]), dataDirectory: dataDirectory)
        let (bytes, response) = try await URLSession.shared.bytes(for: request)
        guard let http = response as? HTTPURLResponse, http.statusCode == 200 else {
            throw URLError(.badServerResponse)
        }

        logger.info("Notification event stream connected")

        var eventName = ""
        var dataLines: [String] = []

        for try await rawLine in bytes.lines {
            if Task.isCancelled {
                return
            }

            let line = String(rawLine)
            if line.isEmpty {
                await handleEvent(named: eventName, data: dataLines.joined(separator: "\n"))
                eventName = ""
                dataLines.removeAll(keepingCapacity: true)
                continue
            }
            if line.hasPrefix(":") {
                continue
            }
            if line.hasPrefix("event: ") {
                eventName = String(line.dropFirst("event: ".count))
                continue
            }
            if line.hasPrefix("data: ") {
                dataLines.append(String(line.dropFirst("data: ".count)))
            }
        }
    }

    private func handleEvent(named eventName: String, data: String) async {
        switch eventName {
        case "messages", "conversations":
            await scanRecentConversations(notify: true)
        case "status":
            await checkPlatformHealth()
        default:
            break
        }
    }

    /// Alerts the user once when a messaging platform enters a state that needs
    /// manual intervention (Google Messages flagged for re-pair, WhatsApp
    /// logged out, a paired platform silent for longer than its own traffic
    /// explains, or a phone that stopped receiving SMS while RCS flows) and
    /// won't self-heal. Re-arms after the platform recovers so a
    /// later outage alerts again. Without this a platform can go dark for days
    /// with no signal beyond a subtle in-app badge.
    private func checkPlatformHealth() async {
        guard preferenceEnabled else { return }
        let status: PlatformStatus
        let attention: [PlatformAttention]
        do {
            let (data, _) = try await URLSession.shared.data(for: LocalControlAuth.request(apiURL(pathComponents: ["api", "status"]), dataDirectory: dataDirectory))
            status = try JSONDecoder().decode(PlatformStatus.self, from: data)
            attention = PlatformAttention.evaluate(statusData: data) ?? []
        } catch {
            logger.debug("Health check fetch error: \(error)")
            return
        }

        evaluatePlatformHealth(
            key: "google",
            broken: (status.google?.paired ?? false) && (status.google?.needs_repair ?? false),
            title: "Google Messages needs attention",
            body: "SMS/RCS sync stopped and couldn't recover on its own. Open OpenMessage to see what it needs."
        )
        let loggedOut = attention.first { $0.key == "whatsapp" }.flatMap(PlatformAttention.loggedOutNotificationBody)
        evaluatePlatformHealth(
            key: "whatsapp",
            broken: loggedOut != nil,
            title: "WhatsApp needs attention",
            body: loggedOut ?? ""
        )
        let newlySilent = silenceLatch.newlySilent(attention)
        if !newlySilent.isEmpty {
            defaults.set(silenceLatch.storedValue, forKey: silenceLatchKey)
        }
        for item in newlySilent {
            guard let body = PlatformAttention.silentNotificationBody(item) else { continue }
            sendHealthNotification(key: "\(item.key)-silent", title: "\(item.name) has gone quiet", body: body)
        }
        let newlyStoppedSMS = smsLatch.newlyStoppedSMS(attention)
        if !newlyStoppedSMS.isEmpty {
            defaults.set(smsLatch.storedValue, forKey: smsLatchKey)
        }
        for item in newlyStoppedSMS {
            guard let body = PlatformAttention.smsStoppedNotificationBody(item) else { continue }
            sendHealthNotification(key: "\(item.key)-sms", title: "Your phone stopped receiving SMS", body: body)
        }
    }

    private func evaluatePlatformHealth(key: String, broken: Bool, title: String, body: String) {
        if broken {
            guard !alertedBrokenPlatforms.contains(key) else { return }
            alertedBrokenPlatforms.insert(key)
            sendHealthNotification(key: key, title: title, body: body)
        } else {
            alertedBrokenPlatforms.remove(key)
        }
    }

    private func sendHealthNotification(key: String, title: String, body: String) {
        let content = UNMutableNotificationContent()
        content.title = title
        content.body = body
        content.sound = .default
        content.userInfo = ["healthAlert": key]

        let request = UNNotificationRequest(
            identifier: "health-\(key)",
            content: content,
            trigger: nil
        )
        UNUserNotificationCenter.current().add(request) { error in
            if let error {
                self.logger.error("Failed to send health notification: \(error)")
            }
        }
    }

    private func scanRecentConversations(notify: Bool) async {
        do {
            // Before the list, so that it counts even when the list can't be read.
            if !notify { chatTimes.start(at: Int64(Date().timeIntervalSince1970 * 1000)) }
            let conversations = try await fetchRecentConversations()
            guard notify else {
                for conversation in conversations {
                    let previous = chatTimes.readTo[conversation.conversationID] ?? 0
                    chatTimes.read(conversation.conversationID, to: conversation.seenTS(after: previous))
                }
                return
            }
            var askedForName = false
            for conversation in conversations {
                guard let since = chatTimes.unread(conversation.conversationID, newest: conversation.newestTS) else {
                    chatTimes.meet(conversation.conversationID, at: conversation.seenTS(after: 0))
                    continue
                }
                if !conversation.isMuted {
                    if conversation.isMentionsOnly && !askedForName {
                        askedForName = true
                        await refreshIdentityName()
                    }
                    // If the messages can't be read, the next scan tries again.
                    guard await fetchAndNotify(conversation, since: since) else { continue }
                }
                chatTimes.read(conversation.conversationID, to: conversation.newestTS)
            }
        } catch {
            logger.debug("Notification scan error: \(error)")
        }
    }

    private func fetchRecentConversations() async throws -> [ConversationSummary] {
        let url = apiURL(
            pathComponents: ["api", "conversations"],
            queryItems: [URLQueryItem(name: "limit", value: String(recentConversationLimit))]
        )
        let (data, _) = try await URLSession.shared.data(for: LocalControlAuth.request(url, dataDirectory: dataDirectory))
        return try JSONDecoder().decode([ConversationSummary].self, from: data)
    }

    /// The name to look for in messages. If it can't be read, the last one stays.
    private func refreshIdentityName() async {
        var request = LocalControlAuth.request(apiURL(pathComponents: ["api", "status"]), dataDirectory: dataDirectory)
        request.timeoutInterval = 5 // the other chats wait for this
        guard let (data, response) = try? await URLSession.shared.data(for: request),
              let name = Self.identityName(statusCode: (response as? HTTPURLResponse)?.statusCode, data: data) else { return }
        identityName = name
    }

    /// Returns false when the messages couldn't be read.
    private func fetchAndNotify(_ conversation: ConversationSummary, since: Int64) async -> Bool {
        let conversationID = conversation.conversationID
        let name = conversation.name ?? "OpenMessage"
        do {
            let url = apiURL(
                pathComponents: ["api", "conversations", conversationID, "messages"],
                queryItems: [
                    URLQueryItem(name: "after", value: String(since)),
                    URLQueryItem(name: "limit", value: String(messageLimit)),
                ]
            )
            let (data, _) = try await URLSession.shared.data(for: LocalControlAuth.request(url, dataDirectory: dataDirectory))
            let messages = try JSONDecoder().decode([MessageSummary].self, from: data)

            let incoming = conversation.notifiable(messages, since: since, identityName: identityName)
                .filter { rememberMessage(id: $0.messageID) }
                .sorted { lhs, rhs in
                    if lhs.timestampMS != rhs.timestampMS {
                        return lhs.timestampMS < rhs.timestampMS
                    }
                    return lhs.messageID < rhs.messageID
                }

            guard !incoming.isEmpty else {
                return true
            }

            if incoming.count == 1, let latest = incoming.last {
                sendNotification(
                    title: latest.senderName ?? name,
                    body: latest.body ?? "New message",
                    conversationID: conversationID
                )
                return true
            }

            sendNotification(
                title: name,
                body: "\(incoming.count) new messages",
                conversationID: conversationID
            )
            return true
        } catch {
            logger.debug("Notification fetch error: \(error)")
            return false
        }
    }

    private func rememberMessage(id: String) -> Bool {
        guard !id.isEmpty else { return false }
        if seenMessageIDs.contains(id) {
            return false
        }
        seenMessageIDs.insert(id)
        seenMessageOrder.append(id)
        if seenMessageOrder.count > seenMessageCap {
            let evicted = seenMessageOrder.removeFirst()
            seenMessageIDs.remove(evicted)
        }
        return true
    }

    private func sendNotification(title: String, body: String, conversationID: String) {
        let content = UNMutableNotificationContent()
        content.title = title
        content.body = body
        content.sound = .default
        content.userInfo = ["conversationID": conversationID]

        let request = UNNotificationRequest(
            identifier: "msg-\(conversationID)-\(Date().timeIntervalSince1970)",
            content: content,
            trigger: nil
        )

        UNUserNotificationCenter.current().add(request) { error in
            if let error {
                self.logger.error("Failed to send notification: \(error)")
            }
        }
    }

    private func apiURL(pathComponents: [String], queryItems: [URLQueryItem] = []) -> URL {
        let url = pathComponents.reduce(baseURL) { partial, component in
            partial.appendingPathComponent(component)
        }
        guard !queryItems.isEmpty else {
            return url
        }
        return url.appending(queryItems: queryItems)
    }

    private func disablePreference() {
        preferenceEnabled = false
        defaults.set(false, forKey: preferenceKey)
    }

    private func disablePreferenceAndStop() {
        disablePreference()
        stop()
    }
}
