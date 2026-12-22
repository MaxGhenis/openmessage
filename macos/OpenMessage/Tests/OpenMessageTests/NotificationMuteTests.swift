import Foundation
import XCTest
@testable import OpenMessage

final class NotificationMuteTests: XCTestCase {
    private func isMuted(_ json: String) throws -> Bool {
        try JSONDecoder().decode(NotificationManager.ConversationSummary.self, from: Data(json.utf8)).isMuted
    }

    // The app notified for chats the user had muted, because it never read the
    // mode the backend sends with each chat.
    func testOnlyAMutedChatIsMuted() throws {
        XCTAssertTrue(try isMuted(#"{"ConversationID":"c1","LastMessageTS":5,"Name":"Alice","notification_mode":"muted"}"#))
        XCTAssertFalse(try isMuted(#"{"ConversationID":"c1","LastMessageTS":5,"Name":"Alice","notification_mode":"all"}"#))
        XCTAssertFalse(try isMuted(#"{"ConversationID":"c1","LastMessageTS":5,"Name":"Alice","notification_mode":"mentions"}"#))
        // The backend leaves the field out when it's empty.
        XCTAssertFalse(try isMuted(#"{"ConversationID":"c1","LastMessageTS":5}"#))
    }
}
