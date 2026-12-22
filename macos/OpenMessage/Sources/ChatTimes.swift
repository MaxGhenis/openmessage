/// How far each chat has been read for notifications. Times are in milliseconds.
struct ChatTimes {
    private(set) var readTo: [String: Int64] = [:]
    private var startedAt = Int64.max

    /// From now on, a chat that hasn't been seen yet is new from this time.
    mutating func start(at now: Int64) {
        startedAt = now
    }

    /// The time to read a chat from, or nil when nothing in it is newer. The list
    /// has only the recent chats, so one that is missing here can still be old.
    func unread(_ chat: String, newest: Int64) -> Int64? {
        let since = readTo[chat] ?? startedAt
        return newest > since ? since : nil
    }

    /// Remembers a chat that had nothing new when it first showed up, so that a
    /// message that arrives late counts even when it was written before the start.
    mutating func meet(_ chat: String, at time: Int64) {
        if readTo[chat] == nil { read(chat, to: min(time, startedAt)) }
    }

    /// A chat with no messages has time 0 and stays unseen, as old ones may still come in.
    mutating func read(_ chat: String, to newest: Int64) {
        if newest > 0 { readTo[chat] = max(readTo[chat] ?? 0, newest) }
    }
}
