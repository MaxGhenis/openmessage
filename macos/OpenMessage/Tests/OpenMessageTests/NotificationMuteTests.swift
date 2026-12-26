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

    func testYourOwnSendDoesNotHideAMessage() throws {
        func chat(_ json: String) throws -> NotificationManager.ConversationSummary {
            try JSONDecoder().decode(NotificationManager.ConversationSummary.self, from: Data(json.utf8))
        }
        // They wrote at 10, you sent at 20, and then their message from 15 arrives.
        let answered = try chat(#"{"ConversationID":"c1","LastMessageTS":20,"last_incoming_ts":10}"#)
        XCTAssertEqual(answered.newestTS, 10)
        XCTAssertEqual(answered.seenTS(after: 10), 10)
        let late = try chat(#"{"ConversationID":"c1","LastMessageTS":20,"last_incoming_ts":15}"#)
        XCTAssertEqual(late.newestTS, 15)
        XCTAssertEqual(late.seenTS(after: 10), 15)
        // Nobody has written to you, and you send at 20. The first reply is from 15.
        let onlyYou = try chat(#"{"ConversationID":"c1","LastMessageTS":20,"last_incoming_ts":0}"#)
        XCTAssertEqual(onlyYou.newestTS, 0)
        XCTAssertEqual(onlyYou.seenTS(after: 10), 10)
        XCTAssertEqual(onlyYou.seenTS(after: 0), 20)
        // The older store doesn't say when a message came in.
        let older = try chat(#"{"ConversationID":"c1","LastMessageTS":20}"#)
        XCTAssertEqual(older.newestTS, 20)
        XCTAssertEqual(older.seenTS(after: 10), 20)
    }

    func testWhichMessagesNotify() throws {
        let messages = try JSONDecoder().decode([NotificationManager.MessageSummary].self, from: Data(#"""
        [{"MessageID":"old","TimestampMS":5,"IsFromMe":false,"Body":"hi Jamie"},
         {"MessageID":"plain","TimestampMS":6,"IsFromMe":false,"Body":"lunch?"},
         {"MessageID":"flag","TimestampMS":7,"IsFromMe":false,"Body":"lunch?","mentions_me":true},
         {"MessageID":"name","TimestampMS":8,"IsFromMe":false,"Body":"hi Jamie"},
         {"MessageID":"mine","TimestampMS":9,"IsFromMe":true,"Body":"Jamie here"}]
        """#.utf8))
        for (mode, want) in [
            (#""all""#, ["plain", "flag", "name"]),
            (#""mentions""#, ["flag", "name"]),
            (#""muted""#, []),
            ("null", ["plain", "flag", "name"]),
        ] {
            let json = #"{"ConversationID":"c1","LastMessageTS":9,"notification_mode":\#(mode)}"#
            let chat = try JSONDecoder().decode(NotificationManager.ConversationSummary.self, from: Data(json.utf8))
            XCTAssertEqual(chat.notifiable(messages, since: 5, identityName: "Jamie Rivera").map(\.messageID), want, mode)
        }
    }

    func testWhichMessagesMentionYou() throws {
        func mentions(_ body: String, flag: String = "", name: String = "Jamie Rivera") throws -> Bool {
            let encoded = try XCTUnwrap(String(data: JSONEncoder().encode(body), encoding: .utf8))
            let json = #"{"MessageID":"m1","TimestampMS":5,"IsFromMe":false,"Body":\#(encoded)\#(flag)}"#
            return try JSONDecoder().decode(NotificationManager.MessageSummary.self, from: Data(json.utf8)).mentions(identityName: name)
        }
        // The backend leaves the flag out when it's false.
        XCTAssertTrue(try mentions("see you there", flag: #","mentions_me":true"#))
        XCTAssertTrue(try mentions("see you there", flag: #","mentions_me":true"#, name: ""))
        XCTAssertFalse(try mentions("see you there"))
        XCTAssertFalse(try mentions(""))

        XCTAssertTrue(try mentions("Jamie Rivera is in"))
        XCTAssertTrue(try mentions("thanks JAMIE!"))
        XCTAssertTrue(try mentions("first line\njamie, second line"))
        XCTAssertTrue(try mentions("thanks jamie", name: "  Jamie   Rivera "))
        XCTAssertFalse(try mentions("the jamies are here"))
        XCTAssertFalse(try mentions("Rivera is a last name"))

        // Without a name, or with a very short one, only the flag counts.
        XCTAssertFalse(try mentions("hello", name: ""))
        XCTAssertFalse(try mentions("hello", name: "   "))
        XCTAssertFalse(try mentions("al is here", name: "Al"))
        XCTAssertTrue(try mentions("al b. is here", name: "Al B."))
        // The page counts UTF-16 units, and this name has four in two characters.
        XCTAssertTrue(try mentions("पूजा!", name: "पूजा"))
        // A name can have characters that mean something in a pattern.
        XCTAssertFalse(try mentions("jamiex", name: "Jamie."))
        XCTAssertTrue(try mentions("hi J.R. Smith", name: "J.R. Smith"))
    }

    func testAnErrorIsNotAnAnswerWithoutAName() {
        func name(_ code: Int?, _ json: String) -> String? {
            NotificationManager.identityName(statusCode: code, data: Data(json.utf8))
        }
        XCTAssertEqual(name(200, #"{"identity_name":"Jamie"}"#), "Jamie")
        XCTAssertEqual(name(200, "{}"), "")
        XCTAssertNil(name(500, #"{"error":"unavailable"}"#))
        XCTAssertNil(name(200, "not JSON"))
        XCTAssertNil(name(nil, "{}"))
    }
}
