/// Finds messages that arrive late in chats where you sent last. Your send
/// raises the chat's time, so a message stamped before it can't raise it again.
struct LateMessageMarks {
    private var marks: [String: Int64] = [:]

    /// The time to read a chat from. `seen` is the chat's time at the last
    /// scan. A chat that hasn't moved since is read again only from its mark.
    func since(_ chat: String, chatTime: Int64, seen: Int64) -> Int64 {
        chatTime > seen ? seen : marks[chat] ?? seen
    }

    /// Notes a page of the chat's messages after `since`, oldest first. A page
    /// that starts after the mark can lack a late message, so the mark stays for
    /// the next scan.
    mutating func read(_ chat: String, since: Int64, page: [(time: Int64, isMine: Bool)]) {
        guard let last = page.last, since <= (marks[chat] ?? since) else { return }
        marks[chat] = last.isMine ? page.last(where: { !$0.isMine })?.time ?? since : nil
    }

    mutating func forget(_ chat: String) {
        marks[chat] = nil
    }
}
