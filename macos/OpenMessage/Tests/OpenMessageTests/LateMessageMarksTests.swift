import XCTest
@testable import OpenMessage

final class LateMessageMarksTests: XCTestCase {
    func testAMessageThatArrivesAfterALaterSendIsStillRead() {
        var marks = LateMessageMarks()
        // The last message came at 10. You send at 20.
        XCTAssertEqual(marks.since("c1", chatTime: 20, seen: 10), 10)
        marks.read("c1", since: 10, page: [(time: 20, isMine: true)])

        // The chat's time stays at 20, and a message stamped 15 arrives.
        XCTAssertEqual(marks.since("c1", chatTime: 20, seen: 20), 10)
        marks.read("c1", since: 10, page: [(time: 15, isMine: false), (time: 20, isMine: true)])
        XCTAssertEqual(marks.since("c1", chatTime: 20, seen: 20), 15)
        XCTAssertEqual(marks.since("c2", chatTime: 20, seen: 20), 20, "another chat")

        // A second send reads only what is new, and keeps the mark.
        XCTAssertEqual(marks.since("c1", chatTime: 30, seen: 20), 20)
        marks.read("c1", since: 20, page: [(time: 30, isMine: true)])
        XCTAssertEqual(marks.since("c1", chatTime: 30, seen: 30), 15)

        // Once they answer and the chat is read from the mark, its time is enough again.
        marks.read("c1", since: 30, page: [(time: 40, isMine: false)])
        XCTAssertEqual(marks.since("c1", chatTime: 40, seen: 40), 15)
        marks.read("c1", since: 15, page: [(time: 20, isMine: true), (time: 30, isMine: true), (time: 40, isMine: false)])
        XCTAssertEqual(marks.since("c1", chatTime: 40, seen: 40), 40)
    }

    func testALateMessageIsReadWhenANewerOneCameInTheSameScan() {
        // You sent at 20. Messages stamped 15 and 25 arrive before the next scan,
        // which reads from 20. In the second case you have also sent again.
        for (chatTime, page) in [
            (Int64(25), [(time: Int64(25), isMine: false)]),
            (Int64(30), [(time: Int64(25), isMine: false), (time: Int64(30), isMine: true)]),
        ] {
            var marks = LateMessageMarks()
            marks.read("c1", since: 10, page: [(time: 20, isMine: true)])
            XCTAssertEqual(marks.since("c1", chatTime: chatTime, seen: 20), 20)
            marks.read("c1", since: 20, page: page)
            XCTAssertEqual(marks.since("c1", chatTime: chatTime, seen: chatTime), 10)
        }
    }

    func testAForgottenChatIsNotReadAgain() {
        var marks = LateMessageMarks()
        marks.read("c1", since: 10, page: [(time: 20, isMine: true)])
        marks.forget("c1")
        XCTAssertEqual(marks.since("c1", chatTime: 20, seen: 20), 20)
    }
}
