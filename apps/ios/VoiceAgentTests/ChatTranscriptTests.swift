import Foundation
@testable import Memory
import Testing

// MARK: - Copy-transcript (chats-sheet)

/// The sheet's "Copy transcript" renders the recorded history as a readable
/// plain-text transcript: only `message` items whose role is a speaker become
/// lines, agent replies use the ADK-author role (not the literal `assistant`),
/// and tool/system/empty roles are dropped.
struct ChatTranscriptTests {
    private func decode(_ json: String) throws -> ConversationHistory {
        try JSONDecoder().decode(ConversationHistory.self, from: Data(json.utf8))
    }

    @Test func transcriptKeepsOnlySpeakersInServerOrder() throws {
        let json = #"""
        {"items": [
          {"kind": "message", "role": "user", "content": {"text": "hi"}},
          {"kind": "message", "role": "coder", "content": {"text": "Let me check…"}},
          {"kind": "message", "role": "tool", "content": {"text": "{}"}},
          {"kind": "message", "role": "system", "content": {"text": "prompt"}},
          {"kind": "message", "role": "", "content": {"text": "empty role"}},
          {"kind": "message", "role": "Norwegian_Law_Assistant", "content": {"text": "Done."}}
        ]}
        """#
        let history = try decode(json)

        let turns = ChatTranscript.turns(from: history)

        #expect(turns.map(\.speaker) == [.you, .agent, .agent])
        #expect(turns.map(\.text) == ["hi", "Let me check…", "Done."])
    }

    @Test func transcriptSkipsToolCallsAndRunBoundaries() throws {
        let json = #"""
        {"items": [
          {"kind": "run_start", "role": "", "content": {"text": "start"}},
          {"kind": "message", "role": "user", "content": {"text": "hi"}},
          {"kind": "tool_call", "role": "", "content": {"text": "tool"},
           "tool_name": "entity_search", "tool_status": "completed"},
          {"kind": "run_end", "role": "", "content": {"text": "end"}}
        ]}
        """#
        let history = try decode(json)

        let turns = ChatTranscript.turns(from: history)

        #expect(turns.map(\.text) == ["hi"])
    }

    @Test func transcriptTextPrefixesEachLineWithItsSpeaker() throws {
        let json = #"""
        {"items": [
          {"kind": "message", "role": "user", "content": {"text": "hi"}},
          {"kind": "message", "role": "coder", "content": {"text": "hello"}}
        ]}
        """#
        let history = try decode(json)

        let text = ChatTranscript.text(from: history)

        #expect(text == "You: hi\nAgent: hello")
    }

    @Test func emptyHistoryRendersEmptyTranscript() {
        #expect(ChatTranscript.text(from: ConversationHistory(items: [])).isEmpty)
        #expect(ChatTranscript.turns(from: ConversationHistory(items: [])).isEmpty)
    }
}
