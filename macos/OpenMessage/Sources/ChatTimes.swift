/// How far each chat has been read for notifications. Times are in milliseconds.
struct ChatTimes {
    private(set) var readTo: [String: Int64] = [:]
    private var startedAt: Int64?

    var hasStarted: Bool { startedAt != nil }

    /// A chat that shows up later is new from this time on.
    mutating func start(at now: Int64) {
        startedAt = now
    }

    /// The time to read a chat from, or nil when nothing in it is newer. The list
    /// has only the recent chats, so one that is missing here can still be old.
    func unread(_ chat: String, newest: Int64) -> Int64? {
        guard let since = readTo[chat] ?? startedAt, newest > since else { return nil }
        return since
    }

    mutating func read(_ chat: String, to newest: Int64) {
        readTo[chat] = max(readTo[chat] ?? 0, newest)
    }
}
