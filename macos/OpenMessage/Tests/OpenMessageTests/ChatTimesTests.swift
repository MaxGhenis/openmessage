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

    func testNothingIsNewBeforeTheFirstList() {
        let times = ChatTimes()
        XCTAssertFalse(times.hasStarted)
        XCTAssertNil(times.unread("known", newest: 90))
        XCTAssertTrue(started().hasStarted)
    }
}
