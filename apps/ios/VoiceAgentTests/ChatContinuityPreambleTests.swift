import Foundation
@testable import Memory
import Testing

/// The phone's own guard against a transcript record written before the server
/// kept the chat continuity preamble out of the persisted user turn. The web
/// has done the same at render for years (`stripContextPreamble`).
@MainActor
struct ChatContinuityPreambleTests {
    private static func augmented(_ typed: String, prior: String = "user: first\n\nassistant: reply") -> String {
        ChatContinuityPreamble.historyPrefix + prior + "\n\n" +
            ChatContinuityPreamble.currentMarker + typed
    }

    @Test func stripsAnOlderRecordsPreamble() {
        #expect(ChatContinuityPreamble.strip(Self.augmented("hello")) == "hello")
    }

    @Test func leavesAFirstTurnAlone() {
        #expect(ChatContinuityPreamble.strip("hello") == "hello")
    }

    @Test func leavesAMarkerWithoutThePrefixAlone() {
        let text = ChatContinuityPreamble.currentMarker + "not-augmented"
        #expect(ChatContinuityPreamble.strip(text) == text)
    }

    /// A summarised prior turn can contain the marker itself; only the last one
    /// is the boundary the builder wrote.
    @Test func usesTheLastMarker() {
        let text = Self.augmented(
            "the real answer",
            prior: "user: " + ChatContinuityPreamble.currentMarker + "quoted"
        )
        #expect(ChatContinuityPreamble.strip(text) == "the real answer")
    }

    @Test func historyMappingShowsOnlyTheTypedTurn() throws {
        let json = """
        {"conversation_id":"c1","items":[
          {"kind":"message","role":"user","id":"u1",
           "created_at":"2026-01-01T00:00:00Z",
           "content":{"text":"\(Self.augmented("hello").replacingOccurrences(of: "\n", with: "\\n"))"}}
        ],"pending_approvals":[]}
        """
        let history = try JSONDecoder().decode(ConversationHistory.self, from: Data(json.utf8))
        let items = ChatTimelineHistory.items(from: history)

        let user = try #require(items.first { item in
            if case .userMessage = item.kind {
                return true
            }
            return false
        })
        guard case let .userMessage(text) = user.kind else {
            Issue.record("first row is not the user turn")
            return
        }
        #expect(text == "hello")
    }
}
