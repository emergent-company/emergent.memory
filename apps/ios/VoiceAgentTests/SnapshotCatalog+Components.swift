@testable import Memory
import SwiftUI

/// Component-level states in the snapshot catalogue: the pieces a screen is
/// built from, at the width and chrome the phone gives them.
///
/// ## What is here, and what is not
///
/// These states need no store: every input is a value the caller passes. The
/// screens that *are* store-bound (picker, chats list, objects, session detail)
/// load through a `@StateObject` whose state is `private(set)` and arrives over
/// the network, so rendering them populated needs either a seam in production
/// code or a row-level reconstruction. That is a separate decision for the
/// visual batch; this file deliberately stops at the boundary.
///
/// One function per entry keeps each frame reviewable on its own and keeps the
/// test target's function-length limit in reach. Every entry is deterministic:
/// fixed ids and dates, no network, no `UserDefaults` reads.
@MainActor
func componentSnapshots() -> [SnapshotEntry] {
    [
        chatEmptySnapshot(),
        chatFailureSnapshot(),
        chatQuestionSnapshot(),
        chatApprovalSnapshot(),
        chatStreamingSnapshot(),
        chatInterruptedSnapshot(),
        sessionRowsSnapshot(),
        sessionSubChatRowsSnapshot(),
        agentRowsSnapshot(),
        agentRowsLargeTextSnapshot(),
    ]
}

/// Empty chat: identity plus the suggested prompts that fill the composer.
@MainActor
private func chatEmptySnapshot() -> SnapshotEntry {
    SnapshotEntry(
        id: "chat/empty",
        screen: "chat",
        state: "empty",
        colorScheme: .dark,
        build: {
            page {
                ChatSessionEmptyState(
                    agentName: "Memory",
                    showsSuggestions: true,
                    onSuggestion: { _ in }
                )
            }
        }
    )
}

/// A failed turn: reason, Retry, Copy details.
@MainActor
private func chatFailureSnapshot() -> SnapshotEntry {
    SnapshotEntry(
        id: "chat/failure",
        screen: "chat",
        state: "failure",
        colorScheme: .dark,
        build: {
            page {
                FailureBannerView(
                    failed: HTTPChatTransport.FailedTurn(
                        messageText: "Who owns Acme Ltd?",
                        errorMessage: "The agent stopped before replying — a tool call returned an error."
                    ),
                    onRetry: {}
                )
            }
        }
    )
}

/// Paused on an `ask_user` question with two options.
@MainActor
private func chatQuestionSnapshot() -> SnapshotEntry {
    SnapshotEntry(
        id: "chat/question",
        screen: "chat",
        state: "question",
        colorScheme: .dark,
        build: {
            page {
                QuestionCardView(
                    request: QuestionRequest(
                        questionId: "q1",
                        question: "Which company record should I update?",
                        interactionType: .buttons,
                        options: [
                            ChatQuestionOption(label: "Acme Ltd", value: "acme", description: "Owned by Dana Reid"),
                            ChatQuestionOption(label: "Acme Holdings", value: "acme-holdings", description: "The parent company"),
                        ],
                        placeholder: nil,
                        maxLength: nil
                    ),
                    onAnswer: { _ in }
                )
            }
        }
    )
}

/// Paused on a tool approval: the call, its arguments, Approve / Reject.
@MainActor
private func chatApprovalSnapshot() -> SnapshotEntry {
    SnapshotEntry(
        id: "chat/approval",
        screen: "chat",
        state: "approval",
        colorScheme: .dark,
        build: {
            page {
                ApprovalCardView(
                    request: ApprovalRequest(
                        questionId: "ap1",
                        tool: "update_object",
                        arguments: "{\n  \"id\": \"obj-acme\",\n  \"field\": \"owner\",\n  \"value\": \"Dana Reid\"\n}"
                    ),
                    onDecide: { _ in }
                )
            }
        }
    )
}

/// Mid-reply: the person's turn, the live Thinking row, and part of the answer.
@MainActor
private func chatStreamingSnapshot() -> SnapshotEntry {
    SnapshotEntry(
        id: "chat/streaming",
        screen: "chat",
        state: "streaming",
        colorScheme: .dark,
        build: {
            page {
                VStack(alignment: .leading, spacing: 3 * .grid) {
                    MessageBubbleView(message: ChatMessage(
                        id: "u1",
                        role: .user,
                        text: "Who owns Acme Ltd?"
                    ))
                    ThinkingBlockView(
                        id: "r1",
                        text: "Looking up the company record and its ownership chain.",
                        isLive: true
                    )
                    MessageBubbleView(message: ChatMessage(
                        id: "a1",
                        role: .assistant,
                        text: "**Acme Ltd** is owned by Dana Reid, who has held it since"
                    ), isStreaming: true)
                }
            }
        }
    )
}

/// A turn that stopped before it finished: partial reply, no footer, no card.
@MainActor
private func chatInterruptedSnapshot() -> SnapshotEntry {
    SnapshotEntry(
        id: "chat/turn-interrupted",
        screen: "chat",
        state: "turn-interrupted",
        colorScheme: .dark,
        build: {
            page {
                VStack(alignment: .leading, spacing: 3 * .grid) {
                    MessageBubbleView(message: ChatMessage(
                        id: "u1",
                        role: .user,
                        text: "Summarise the board pack."
                    ))
                    MessageBubbleView(message: ChatMessage(
                        id: "a1",
                        role: .assistant,
                        text: "The pack covers three approvals, two of which"
                    ))
                    // An unfinished run has no footer: this draws nothing.
                    TurnFooterView(run: TurnRunInfo())
                }
            }
        }
    )
}

/// The three shapes a session row draws: live/working, scheduled/waiting, done.
@MainActor
private func sessionRowsSnapshot() -> SnapshotEntry {
    SnapshotEntry(
        id: "sessions/rows",
        screen: "sessions",
        state: "rows",
        colorScheme: .dark,
        build: {
            page {
                VStack(alignment: .leading, spacing: 0) {
                    ChatRowView(summary: liveSessionRow(), agent: memoryAgentFixture(), agentName: "Memory")
                    Divider().overlay(.separator1)
                    ChatRowView(summary: waitingSessionRow(), agent: memoryAgentFixture(), agentName: "Memory")
                    Divider().overlay(.separator1)
                    ChatRowView(summary: doneSessionRow(), agent: memoryAgentFixture(), agentName: "Memory")
                }
            }
        }
    )
}

/// A parent conversation with its two sub-chats open: the mockup's `.childrow`
/// pair, each on the compact tile with its numeral badge in the corner.
@MainActor
private func sessionSubChatRowsSnapshot() -> SnapshotEntry {
    SnapshotEntry(
        id: "sessions/subchat-rows",
        screen: "sessions",
        state: "subchat-rows",
        colorScheme: .dark,
        build: {
            page {
                VStack(alignment: .leading, spacing: 0) {
                    ChatRowView(summary: doneSessionRow(), agent: memoryAgentFixture(), agentName: "Memory")
                    DisclosureGroup(isExpanded: .constant(true)) {
                        ChatRowView(
                            summary: subChatRow(room: "room-child-1", title: "Pull the composer metrics"),
                            agent: memoryAgentFixture(),
                            agentName: "Memory",
                            subChatIndex: 1
                        )
                        .padding(.leading, 3 * .grid)
                        ChatRowView(
                            summary: subChatRow(room: "room-child-2", title: "Recheck the schedule"),
                            agent: memoryAgentFixture(),
                            agentName: "Memory",
                            subChatIndex: 2
                        )
                        .padding(.leading, 3 * .grid)
                    } label: {
                        Text("chats.subchats.count \(2)")
                            .font(MemoryFont.meta)
                            .foregroundStyle(.fg3)
                    }
                }
            }
        }
    )
}

/// A running manual chat: live dot, working badge, no end time.
private func liveSessionRow() -> SessionSummary {
    SessionSummary(
        room: "room-live",
        origin: "manual",
        startedAt: "14:02:11.000",
        endedAt: nil,
        turns: 4,
        toolCalls: 1,
        preview: "Who owns Acme Ltd?",
        agentDefinitionID: "agent-1",
        title: nil,
        parentConversationID: nil,
        bucket: "running"
    )
}

/// A sub-chat nested under a parent: the compact-tile fixture.
private func subChatRow(room: String, title: String) -> SessionSummary {
    SessionSummary(
        room: room,
        origin: "manual",
        startedAt: "10:12:00.000",
        endedAt: nil,
        turns: 2,
        toolCalls: 0,
        preview: title,
        agentDefinitionID: "agent-1",
        title: title,
        parentConversationID: "room-done",
        bucket: "done"
    )
}

/// A scheduled chat paused on one approval: the longest badge case.
private func waitingSessionRow() -> SessionSummary {
    SessionSummary(
        room: "room-waiting",
        origin: "scheduled",
        startedAt: "09:15:02.000",
        endedAt: "09:15:48.000",
        turns: 6,
        toolCalls: 3,
        preview: "Update the owner field for Acme Ltd.",
        agentDefinitionID: "agent-1",
        title: "Acme ownership cleanup",
        parentConversationID: nil,
        bucket: "needs_input",
        pendingApprovals: 1
    )
}

/// A board session that finished: title, separate preview, no badge.
private func doneSessionRow() -> SessionSummary {
    SessionSummary(
        room: "room-done",
        origin: "board",
        startedAt: "08:00:00.000",
        endedAt: "08:03:20.000",
        turns: 12,
        toolCalls: 9,
        preview: "Twelve turns, one regression in the reranker; nothing else moved.",
        agentDefinitionID: "agent-1",
        title: "Nightly retrieval quality review",
        parentConversationID: nil,
        bucket: "done"
    )
}

/// The picker's row shapes: default agent, the selected row, a plain agent.
@MainActor
private func agentRowsSnapshot() -> SnapshotEntry {
    SnapshotEntry(
        id: "agents/rows",
        screen: "agents",
        state: "rows",
        colorScheme: .dark,
        build: {
            page {
                VStack(alignment: .leading, spacing: 0) {
                    AgentRowView(agent: agent(##"{"id":"1","name":"Memory","isDefault":true,"enabled":true,"description":"Answers with this project's model and tools.","uiConfig":{"icon":"bot"}}"##), onTap: {})
                    AgentRowView(agent: agent(##"{"id":"2","name":"code-researcher","isDefault":false,"enabled":true,"description":"Clones a repo, reads the source, returns findings.","uiConfig":{"icon":"search","color":"#2563EB"}}"##), isSelected: true, onTap: {})
                    AgentRowView(agent: agent(##"{"id":"3","name":"designer","isDefault":false,"enabled":true,"description":"Draws architecture, API and UI designs as artifacts.","uiConfig":{"icon":"pen","color":"#7C3AED"}}"##), onTap: {})
                }
            }
        }
    )
}

/// The picker at an accessibility text size. The identity tile is a scaled
/// metric, so the plate grows with its glyph; this frame proves the 36pt tile
/// and the 19pt glyph scale together instead of the glyph outgrowing the tile.
@MainActor
private func agentRowsLargeTextSnapshot() -> SnapshotEntry {
    SnapshotEntry(
        id: "agents/rows-large-text",
        screen: "agents",
        state: "rows-large-text",
        colorScheme: .dark,
        build: {
            AnyView(
                page {
                    VStack(alignment: .leading, spacing: 0) {
                        AgentRowView(
                            agent: agent(##"{"id":"1","name":"Memory","isDefault":true,"enabled":true,"description":"Answers with this project's model and tools.","uiConfig":{"icon":"bot"}}"##),
                            onTap: {}
                        )
                        AgentRowView(
                            agent: agent(##"{"id":"3","name":"designer","isDefault":false,"enabled":true,"description":"Draws architecture, API and UI designs as artifacts.","uiConfig":{"icon":"pen","color":"#7C3AED"}}"##),
                            onTap: {}
                        )
                    }
                }
                .environment(\.dynamicTypeSize, .accessibility2)
            )
        }
    )
}

// MARK: - Fixtures

/// The agent every session row in this catalogue belongs to: Memory with no
/// declared appearance, so the row draws the default bot head.
private func memoryAgentFixture() -> Agent {
    agent(##"{"id":"agent-1","name":"Memory","isDefault":true,"enabled":true,"description":"Answers with this project's model and tools."}"##)
}

/// A catalogue page: content at the top of the phone, brand background, so a
/// component renders at the width and margins the app gives it.
private func page(@ViewBuilder _ content: () -> some View) -> AnyView {
    AnyView(
        VStack(alignment: .leading, spacing: 3 * .grid) {
            content()
        }
        .padding(4 * .grid)
        .frame(maxWidth: .infinity, maxHeight: .infinity, alignment: .topLeading)
        .background(.bg1)
    )
}

/// `Agent` decodes defensively and has no memberwise initialiser, so the
/// fixture is the gateway's own JSON shape — the same one the picker receives.
private func agent(_ json: String) -> Agent {
    guard let data = json.data(using: .utf8),
          let decoded = try? JSONDecoder().decode(Agent.self, from: data)
    else { fatalError("malformed agent fixture") }
    return decoded
}
