import XCTest
@testable import OpenMessage

final class ChatTimesTests: XCTestCase {
    private func started() -> ChatTimes {
        var times = ChatTimes()
        times.start(at: 100)
        times.read("known", to: 90)
        return times
    }

    func testAKnownChatIsReadFromWhereItWasLeft() {
        var times = started()
        XCTAssertNil(times.unread("known", newest: 90))
        // It is new even when it was written before the app started.
        XCTAssertEqual(times.unread("known", newest: 95), 90)
        times.read("known", to: 95)
        XCTAssertNil(times.unread("known", newest: 95))
        // Deleting the newest message doesn't make the one before it new.
        times.read("known", to: 80)
        XCTAssertNil(times.unread("known", newest: 95))
    }

    func testTheFirstMessageOfANewChatIsNew() {
        XCTAssertEqual(started().unread("new", newest: 120), 100)
    }

    func testAnOldChatThatComesIntoTheListIsNotNew() {
        XCTAssertNil(started().unread("old", newest: 60))
    }

    func testALateMessageInAnOldChatIsNewOnceTheChatHasShownUp() {
        var times = started()
        times.meet("old", at: 60)
        XCTAssertEqual(times.unread("old", newest: 95), 60)
        // Seeing it again changes nothing.
        times.meet("old", at: 95)
        XCTAssertEqual(times.unread("old", newest: 95), 60)
    }

    func testYourOwnMessageInANewChatHidesNoReply() {
        var times = started()
        times.meet("yours", at: 120)
        XCTAssertEqual(times.unread("yours", newest: 110), 100)
    }

    func testOldMessagesThatComeIntoAnEmptyChatAreNotNew() {
        var times = started()
        times.read("empty", to: 0)
        times.meet("empty", at: 0)
        XCTAssertNil(times.unread("empty", newest: 60))
        XCTAssertEqual(times.unread("empty", newest: 120), 100)
    }

    func testAnotherStartCountsForChatsNotSeenYet() {
        var times = started()
        times.start(at: 300)
        XCTAssertNil(times.unread("new", newest: 250))
        XCTAssertEqual(times.unread("known", newest: 250), 90)
    }

    func testNothingIsNewBeforeTheStart() {
        XCTAssertNil(ChatTimes().unread("new", newest: 90))
    }
}
