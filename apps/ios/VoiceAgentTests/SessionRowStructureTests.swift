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
    @Test func rowLeadsWithTheAgentTile() {
        let composition = ChatRow(summary: runningSession(), agentName: "Memory").composition()
        #expect(composition.contains("AgentAvatar"))
        #expect(composition.firstIndex(of: "AgentAvatar") == 0)
    }

    @Test func rowWithoutAnAgentDrawsNoTile() {
        let composition = ChatRow(summary: runningSession()).composition()
        #expect(!composition.contains("AgentAvatar"))
    }

    @Test func runningSessionDrawsTheBadgeAfterTheTile() {
        let composition = ChatRow(summary: runningSession(), agentName: "Memory").composition()
        #expect(composition.contains("SessionRunBadge"))
        #expect(composition.precedes("AgentAvatar", "SessionRunBadge"))
    }

    /// A done session has no run state, so the row must not leave an empty
    /// badge slot under the preview.
    @Test func doneSessionDrawsNoRunBadge() {
        let composition = ChatRow(summary: doneSession(), agentName: "Memory").composition()
        #expect(!composition.contains("SessionRunBadge"))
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
