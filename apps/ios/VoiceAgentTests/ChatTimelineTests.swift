import Foundation
@testable import Memory
import Testing

/// The one ordered chat timeline: history and the live stream must produce the
/// same rows in the same order, and a reload must replace the turn it now holds
/// instead of stacking a second copy under the reply (`emergent.memory#435`).
///
/// These are static checks: there is no Swift toolchain on this host, so the
/// suite was written and reviewed but not run locally (see the PR body).
@MainActor
struct ChatTimelineTests {
    // MARK: - 1. History conversion

    @Test func historyRendersThinkToolTextToolTextInArrivalOrder() throws {
        let items = try Fixture.recorded()

        #expect(Fixture.labels(items) == [
            "user", "run", "reasoning", "tool", "assistant", "tool", "assistant", "run",
        ])
        #expect(Fixture.reasoningTexts(items) == ["thinking one"])
        #expect(Fixture.assistantTexts(items) == ["Let me check…", "Here is the answer."])
        #expect(Fixture.toolIDs(items) == ["t1", "t2"])
        // The tools keep their recorded facts, not a re-derived summary.
        let firstTool = try #require(items.first { $0.id == "t1" })
        guard case let .tool(info) = firstTool.kind else {
            Issue.record("t1 is not a tool row")
            return
        }
        #expect(info.name == "entity_search")
        #expect(info.isRunning == false)
        #expect(info.isError == false)
        #expect(info.duration == 1.2)
    }

    @Test func runBoundariesCarryTheRunFactsWithoutBecomingRows() throws {
        let boundaries = try Fixture.recorded().compactMap { item -> RunWindow? in
            guard case let .runBoundary(window) = item.kind else { return nil }
            return window
        }

        #expect(boundaries.count == 2)
        #expect(boundaries.first?.id == "r1")
        #expect(boundaries.last?.status == "completed")
        // `run_end.created_at` is the run's start; the length comes from
        // `completed_at`, which is what the web's runDurationMs reads too.
        #expect(boundaries.last?.duration == 10)
        #expect(boundaries.last?.completedAt != nil)
        // The model is announced on `run_start`; the end window borrows it.
        #expect(boundaries.last?.model == "test-model")
    }

    /// The reply role is the ADK author, not `"assistant"` (`#1832`): the
    /// fixture's two replies are authored by `coder` and a Norwegian agent.
    @Test func anyAuthorOtherThanUserOrToolIsAReply() throws {
        let items = try Fixture.recorded()

        #expect(Fixture.assistantTexts(items) == ["Let me check…", "Here is the answer."])
        // `user` stays a user row; nothing is dropped for want of a literal
        // "assistant" role.
        #expect(Fixture.labels(items).first == "user")
    }

    /// Stored rows (the synthesised, run-less transcript) carry no `id`, an
    /// empty `run_id` and `step_number: 0`; their identities must still be
    /// distinct or `ForEach` sees duplicates and `historyIDs` collapses.
    @Test func storedRowsWithoutIDsGetDistinctIdentities() throws {
        let json = """
        {"conversation_id": "conv-2", "items": [
          {"kind": "message", "run_id": "", "step_number": 0,
           "created_at": "2026-01-01T00:00:00Z", "role": "user", "content": {"text": "hi"}},
          {"kind": "message", "run_id": "", "step_number": 0,
           "created_at": "2026-01-01T00:00:01Z", "role": "assistant", "content": {"text": "hello"}},
          {"kind": "message", "run_id": "", "step_number": 0,
           "created_at": "2026-01-01T00:00:02Z", "role": "system", "content": {"text": "prompt"}},
          {"kind": "message", "run_id": "", "step_number": 0,
           "created_at": "2026-01-01T00:00:03Z", "role": "tool", "content": {"text": "{}"}}
        ]}
        """
        let history = try JSONDecoder().decode(ConversationHistory.self, from: Data(json.utf8))
        let items = ChatTimelineHistory.items(from: history)

        #expect(Set(items.map(\.id)).count == items.count)
        // `system`/`tool` rows carry no chat text: they are skipped, the stored
        // literal `assistant` row is the reply.
        #expect(Fixture.labels(items) == ["user", "assistant"])
        #expect(Fixture.assistantTexts(items) == ["hello"])
    }

    /// Go marshals times as RFC 3339 with a variable-length fraction; the record
    /// reader has to accept all of them or `created_at`/`completed_at` are nil.
    @Test func recordTimestampsWithAnyFractionPrecisionParse() {
        #expect(TimelineDate.parse("2026-01-01T00:00:01.2Z") != nil)
        #expect(TimelineDate.parse("2026-01-01T00:00:01.500000Z") != nil)
        #expect(TimelineDate.parse("2026-01-01T00:00:01.123456789Z") != nil)
        #expect(TimelineDate.parse(nil) == nil)
    }

    @Test func answeredAskUserBecomesAQuestionCardWithItsAnswer() throws {
        let json = """
        {"items": [
          {"kind": "tool_call", "id": "call-1", "run_id": "r1", "tool_name": "ask_user",
           "tool_input": {"question": "Which one?", "interaction_type": "buttons",
                          "options": [{"label": "A", "value": "a"}]},
           "tool_output": {"question_id": "q1", "status": "pausing", "response": "a"},
           "tool_status": "completed"}
        ]}
        """
        let history = try JSONDecoder().decode(ConversationHistory.self, from: Data(json.utf8))
        let items = ChatTimelineHistory.items(from: history)

        #expect(Fixture.labels(items) == ["question"])
        guard case let .question(request) = try #require(items.first?.kind) else {
            Issue.record("answered ask_user is not a question row")
            return
        }
        // The card answers the agent question, not the tool-call row.
        #expect(request.questionId == "q1")
        #expect(request.question == "Which one?")
        #expect(request.options.map(\.value) == ["a"])
        #expect(request.submittedAnswer == "a")
        #expect(request.isAnswered)
    }

    /// A run parked on a question records its `ask_user` call before anyone
    /// answers, so the transcript read back has a `question_id` and no
    /// `response`. It must draw the interactive card, not a tool chip — the
    /// reload after the question arrives is what used to collapse it.
    @Test func pendingAskUserBecomesAnInteractiveQuestionCard() throws {
        let json = """
        {"items": [
          {"kind": "tool_call", "id": "call-1", "run_id": "r1", "tool_name": "ask_user",
           "tool_input": {"question": "Which one?", "interaction_type": "buttons",
                          "options": [{"label": "A", "value": "a"}, {"label": "B", "value": "b"}]},
           "tool_output": {"question_id": "q1", "status": "pausing"},
           "tool_status": "completed"}
        ]}
        """
        let history = try JSONDecoder().decode(ConversationHistory.self, from: Data(json.utf8))
        let items = ChatTimelineHistory.items(from: history)

        #expect(Fixture.labels(items) == ["question"])
        guard case let .question(request) = try #require(items.first?.kind) else {
            Issue.record("pending ask_user is not a question row")
            return
        }
        #expect(request.questionId == "q1")
        #expect(request.question == "Which one?")
        #expect(request.options.map(\.value) == ["a", "b"])
        #expect(request.submittedAnswer == nil)
        #expect(!request.isAnswered)
    }

    /// A question cancelled or expired elsewhere has no response, so the old
    /// signal ("no answer yet") cannot tell it from a pending one. The gateway
    /// injects `question_status`; the card must then render as a static record
    /// instead of offering an answer the server rejects with 409 (#2097).
    @Test func cancelledAskUserBecomesAStaticQuestionCard() throws {
        let json = """
        {"items": [
          {"kind": "tool_call", "id": "call-1", "run_id": "r1", "tool_name": "ask_user",
           "tool_input": {"question": "Which one?", "interaction_type": "buttons",
                          "options": [{"label": "A", "value": "a"}]},
           "tool_output": {"question_id": "q1", "status": "pausing", "question_status": "cancelled"},
           "tool_status": "completed"}
        ]}
        """
        let history = try JSONDecoder().decode(ConversationHistory.self, from: Data(json.utf8))
        let items = ChatTimelineHistory.items(from: history)

        #expect(Fixture.labels(items) == ["question"])
        guard case let .question(request) = try #require(items.first?.kind) else {
            Issue.record("cancelled ask_user is not a question row")
            return
        }
        #expect(request.questionId == "q1")
        #expect(request.lifecycleStatus == "cancelled")
        #expect(request.isInactive)
        #expect(!request.isAnswerable)
        #expect(!request.isAnswered)
        #expect(request.submittedAnswer == nil)
    }

    /// An `ask_user` call that never produced a question (a validation error, an
    /// old record with no `question_id`) stays a plain tool chip: a card with no
    /// question id cannot resume anything.
    @Test func askUserWithoutAQuestionIDStaysAToolChip() throws {
        let json = """
        {"items": [
          {"kind": "tool_call", "id": "call-1", "run_id": "r1", "tool_name": "ask_user",
           "tool_input": {"question": "Which one?"},
           "tool_output": {"error": "invalid options"}, "tool_status": "error"}
        ]}
        """
        let history = try JSONDecoder().decode(ConversationHistory.self, from: Data(json.utf8))
        let items = ChatTimelineHistory.items(from: history)

        #expect(Fixture.labels(items) == ["tool"])
    }

    // MARK: - 2. Reload without duplication

    @Test func reloadAfterALiveTurnReplacesTheTurnInsteadOfStackingIt() throws {
        let store = ChatTimelineStore()
        store.apply(.meta(conversationID: "conv-1", runID: "r1"))
        store.appendUserMessage(id: "u-live", text: "hi")
        store.apply(.activity(.thinking(id: "live-think", delta: "thinking one")))
        store.apply(.activity(.toolCall(ChatToolCallEvent(id: "t1", tool: "entity_search", arguments: "{}"))))
        store.apply(.text("Let me check"))

        let recorded = try Fixture.recorded()
        store.replaceHistory(recorded)

        // The recorded turn is the whole list: the optimistic user message, the
        // partial reply and the live tool row were superseded, not appended.
        #expect(store.items.map(\.id) == recorded.map(\.id))
        #expect(Fixture.labels(store.items) == Fixture.labels(recorded))
        #expect(Fixture.assistantTexts(store.items) == ["Let me check…", "Here is the answer."])
        #expect(store.items.filter { $0.id == "t1" }.count == 1)
        #expect(Fixture.reasoningTexts(store.items) == ["thinking one"])
    }

    @Test func openReasoningStaysOpenAcrossAReload() throws {
        let store = ChatTimelineStore()
        store.apply(.meta(conversationID: "conv-1", runID: "r1"))
        store.apply(.activity(.thinking(id: "live-think", delta: "thinking one")))

        let recorded = try Fixture.recorded()
        store.replaceHistory(recorded)

        let reasoning = try #require(store.items.first { item in
            if case .reasoning = item.kind {
                return true
            }
            return false
        })
        #expect(reasoning.kind == .reasoning(text: "thinking one", isLive: false, isOpen: true))
    }

    @Test func reloadKeepsARowTheRecordDoesNotContainYet() throws {
        let store = ChatTimelineStore()
        store.apply(.meta(conversationID: "conv-1", runID: "r2"))
        store.apply(.text("A newer turn the record has not written yet."))

        let recorded = try Fixture.recorded()
        store.replaceHistory(recorded)

        // Run r2 is not in the record, so its row stays: the newest turn is on
        // screen while the record catches up.
        #expect(Fixture.assistantTexts(store.items).last == "A newer turn the record has not written yet.")
    }
}

// MARK: - Fixtures

/// One recorded turn (think → tool → text → tool → text) and the small readers
/// each assertion uses. Shared with the live-parity suite.
///
/// The payload mirrors what memory's `GET /api/chat/:id/history` actually sends
/// (`chat.Handler.GetConversationHistory` marshals `ConversationHistoryItem`
/// directly): `run_id` is always present (empty for a stored row),
/// `step_number` is always present, agent messages carry the **ADK author**
/// (`coder`, `Norwegian_Law_Assistant`) rather than `"assistant"`, message rows
/// carry no `id` (only tool calls do), and `run_end.created_at` is the run's
/// *start* with the end time in `completed_at`.
@MainActor
enum Fixture {
    static let historyJSON = """
    {
      "conversation_id": "conv-1",
      "session_id": "sess-1",
      "items": [
        {"kind": "message", "run_id": "", "step_number": 0,
         "created_at": "2025-12-31T23:59:59.500000Z", "role": "user",
         "content": {"text": "hi"}},
        {"kind": "run_start", "run_id": "r1", "step_number": 0,
         "created_at": "2026-01-01T00:00:00Z", "run_status": "completed",
         "run_model": "test-model"},
        {"kind": "message", "run_id": "r1", "step_number": 1,
         "created_at": "2026-01-01T00:00:01.200000Z", "role": "coder",
         "content": {"reasoning": "thinking one"}},
        {"kind": "tool_call", "run_id": "r1", "step_number": 2,
         "created_at": "2026-01-01T00:00:02Z", "id": "t1",
         "tool_name": "entity_search", "tool_input": {"query": "a"},
         "tool_output": {"items": []}, "tool_status": "completed",
         "duration_ms": 1200},
        {"kind": "message", "run_id": "r1", "step_number": 3,
         "created_at": "2026-01-01T00:00:03.400000Z", "role": "coder",
         "content": {"text": "Let me check…"}},
        {"kind": "tool_call", "run_id": "r1", "step_number": 4,
         "created_at": "2026-01-01T00:00:04Z", "id": "t2",
         "tool_name": "entity_search", "tool_input": {"query": "b"},
         "tool_output": {"items": []}, "tool_status": "completed",
         "duration_ms": 800},
        {"kind": "message", "run_id": "r1", "step_number": 5,
         "created_at": "2026-01-01T00:00:05.900000Z", "role": "Norwegian_Law_Assistant",
         "content": {"text": "Here is the answer."}},
        {"kind": "run_end", "run_id": "r1", "step_number": 0,
         "created_at": "2026-01-01T00:00:00Z", "run_status": "completed",
         "completed_at": "2026-01-01T00:00:10Z"}
      ],
      "pending_approvals": []
    }
    """

    static func history() throws -> ConversationHistory {
        try JSONDecoder().decode(ConversationHistory.self, from: Data(historyJSON.utf8))
    }

    static func recorded() throws -> [TimelineItem] {
        try ChatTimelineHistory.items(from: history())
    }

    static func labels(_ items: [TimelineItem]) -> [String] {
        items.map { item in
            switch item.kind {
            case .userMessage: "user"
            case .assistantText: "assistant"
            case .reasoning: "reasoning"
            case .tool: "tool"
            case .approval: "approval"
            case .question: "question"
            case .surface: "surface"
            case .runBoundary: "run"
            }
        }
    }

    /// The rows a chat actually draws: run boundaries feed the footer, not the
    /// transcript, so parity is compared without them.
    static func drawn(_ items: [TimelineItem]) -> [TimelineItem] {
        items.filter { item in
            if case .runBoundary = item.kind {
                return false
            }
            return true
        }
    }

    static func assistantTexts(_ items: [TimelineItem]) -> [String] {
        items.compactMap { item in
            guard case let .assistantText(markdown, _) = item.kind else { return nil }
            return markdown
        }
    }

    static func reasoningTexts(_ items: [TimelineItem]) -> [String] {
        items.compactMap { item in
            guard case let .reasoning(text, _, _) = item.kind else { return nil }
            return text
        }
    }

    static func toolIDs(_ items: [TimelineItem]) -> [String] {
        items.compactMap { item in
            guard case let .tool(info) = item.kind else { return nil }
            return info.id
        }
    }

    static func record(_ text: String) -> SessionRecord {
        SessionRecord(kind: "turn", role: "user", text: text)
    }

    static func tool(_ id: String) -> ToolCallInfo {
        ToolCallInfo(id: id, name: "entity_search", arguments: "{}", result: "{}", isError: false)
    }
}
