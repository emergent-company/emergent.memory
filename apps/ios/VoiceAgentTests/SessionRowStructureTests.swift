import Foundation
@testable import Memory
import SwiftUI
import Testing

/// The chats row's shape, as `mockups/app-flows/screens/chats.html` draws it:
/// the agent's icon tile, then the title line, then a state line. The pixel
/// frame in the snapshot catalogue shows the rest; this pins the parts the
/// structural walk can name, so a change that drops the tile or the badge fails
/// here instead of only being seen on a phone.
@MainActor
struct SessionRowStructureTests {
    @Test func rowLeadsWithTheAgentTile() throws {
        let composition = try ChatRowView(
            summary: runningSession(),
            agent: memoryAgent(),
            agentName: "Memory"
        ).composition()
        #expect(composition.contains("AgentIconTile"))
        #expect(composition.firstIndex(of: "AgentIconTile") == 0)
    }

    /// A row whose agent record is not in the store falls back to the name
    /// monogram: the leading mark is never lost, it only loses its glyph.
    @Test func rowWithAnUnresolvedAgentDrawsTheMonogram() {
        let composition = ChatRowView(summary: runningSession(), agentName: "Memory").composition()
        #expect(composition.contains("AgentAvatar"))
        #expect(!composition.contains("AgentIconTile"))
    }

    @Test func rowWithoutAnAgentDrawsNoTile() {
        let composition = ChatRowView(summary: runningSession()).composition()
        #expect(!composition.contains("AgentIconTile"))
        #expect(!composition.contains("AgentAvatar"))
    }

    @Test func runningSessionDrawsTheBadgeAfterTheTile() throws {
        let composition = try ChatRowView(
            summary: runningSession(),
            agent: memoryAgent(),
            agentName: "Memory"
        ).composition()
        #expect(composition.contains("SessionRunBadge"))
        #expect(composition.precedes("AgentIconTile", "SessionRunBadge"))
    }

    /// A done session has no run state, so the row must not leave an empty
    /// badge slot under the preview.
    @Test func doneSessionDrawsNoRunBadge() throws {
        let composition = try ChatRowView(
            summary: doneSession(),
            agent: memoryAgent(),
            agentName: "Memory"
        ).composition()
        #expect(!composition.contains("SessionRunBadge"))
    }

    /// A nested sub-chat row is the mockup's `.childrow`: the same tile, plus
    /// the child's numeral in its corner. Without the badge the child reads as
    /// an unrelated chat.
    @Test func aSubChatRowDrawsTheNumeralBadgeAfterTheTile() throws {
        let composition = try ChatRowView(
            summary: childSession(),
            agent: memoryAgent(),
            agentName: "Memory",
            subChatIndex: 2
        ).composition()
        #expect(composition.contains("AgentIconTile"))
        #expect(composition.contains("SubChatNumeralBadge"))
    }

    /// The parent row has no position to draw: its badge slot must stay empty
    /// rather than show a stray "0" or "1".
    @Test func aParentRowDrawsNoNumeralBadge() throws {
        let composition = try ChatRowView(
            summary: runningSession(),
            agent: memoryAgent(),
            agentName: "Memory"
        ).composition()
        #expect(!composition.contains("SubChatNumeralBadge"))
    }

    /// The monogram fallback is the same mark for an unresolved agent, so a
    /// child row that cannot resolve its agent still gets the numeral.
    @Test func aSubChatRowWithAnUnresolvedAgentKeepsTheNumeral() {
        let composition = ChatRowView(
            summary: childSession(),
            agentName: "Memory",
            subChatIndex: 1
        ).composition()
        #expect(composition.contains("AgentAvatar"))
        #expect(composition.contains("SubChatNumeralBadge"))
    }

    /// The state line is for origins the mockup draws one for. A default chat —
    /// and a row whose origin the record does not carry — draws none, so the
    /// row cannot grow a "Chat" label under every settled session.
    @Test func onlyTheDrawnOriginsGetAStateLine() {
        #expect(SessionRowStateLine.showsOrigin("scheduled"))
        #expect(SessionRowStateLine.showsOrigin("board"))
        #expect(!SessionRowStateLine.showsOrigin("manual"))
        #expect(!SessionRowStateLine.showsOrigin(nil))
        #expect(!SessionRowStateLine.showsOrigin(""))
        #expect(!SessionRowStateLine.showsOrigin("somethingNew"))
    }

    /// The agent record behind these rows: Memory with no declared appearance,
    /// so the tile draws the default bot head.
    private func memoryAgent() throws -> Agent {
        let json = #"{"id":"agent-1","name":"Memory","isDefault":true,"enabled":true}"#
        return try JSONDecoder().decode(Agent.self, from: Data(json.utf8))
    }

    private func runningSession() -> SessionSummary {
        SessionSummary(
            room: "room-running",
            origin: "manual",
            startedAt: "2026-12-09T09:41:00Z",
            endedAt: nil,
            turns: 3,
            toolCalls: 1,
            preview: "Who owns Acme Ltd?",
            agentDefinitionID: "agent-1",
            title: "Acme ownership",
            parentConversationID: nil,
            bucket: "running"
        )
    }

    private func childSession() -> SessionSummary {
        SessionSummary(
            room: "room-child",
            origin: "manual",
            startedAt: "2026-12-09T09:35:00Z",
            endedAt: nil,
            turns: 1,
            toolCalls: 0,
            preview: "Pull the composer metrics",
            agentDefinitionID: "agent-1",
            title: "Pull the composer metrics",
            parentConversationID: "room-running",
            bucket: "done"
        )
    }

    private func doneSession() -> SessionSummary {
        SessionSummary(
            room: "room-done",
            origin: "manual",
            startedAt: "2026-12-09T08:00:00Z",
            endedAt: "2026-12-09T08:03:20Z",
            turns: 12,
            toolCalls: 9,
            preview: "Nightly retrieval quality review.",
            agentDefinitionID: "agent-1",
            title: "Nightly retrieval quality review",
            parentConversationID: nil,
            bucket: "done"
        )
    }
}
