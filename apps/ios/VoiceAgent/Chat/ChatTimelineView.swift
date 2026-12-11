import SwiftUI

// MARK: - Rows

/// One drawn row of the timeline. Consecutive tool calls fold into one activity
/// group at render time, so the group's identity is the first call id (#433)
/// rather than a position.
enum ChatTimelineRow: Identifiable {
    case item(TimelineItem)
    case tools(id: String, tools: [ToolCallInfo])

    var id: String {
        switch self {
        case let .item(item):
            item.id
        case let .tools(id, _):
            "tools-\(id)"
        }
    }
}

/// Folds the ordered items into drawn rows: every run of adjacent `.tool`
/// items becomes one ``ToolActivityGroup``; a non-tool row closes the run.
enum ChatTimelineRows {
    static func rows(from items: [TimelineItem]) -> [ChatTimelineRow] {
        var rows: [ChatTimelineRow] = []
        var run: [ToolCallInfo] = []

        func flushTools() {
            guard let first = run.first else { return }
            rows.append(.tools(id: first.id, tools: run))
            run.removeAll()
        }

        for item in items {
            if case let .tool(info) = item.kind {
                run.append(info)
                continue
            }
            flushTools()
            rows.append(.item(item))
        }
        flushTools()
        return rows
    }
}

// MARK: - Timeline

/// Which row carries the streaming caret.
///
/// The caret belongs to the end of the reply being written, so it is the
/// **newest** row, and only while that row is a live assistant reply the run
/// is still producing. A tool call or a card emitted after a partial reply is
/// newer, and the caret then belongs to that step rather than to text that has
/// stopped growing; a recorded reply is finished text even if the live run
/// (another one) is still going.
enum StreamingReplyCaret {
    static func itemID(
        in items: [TimelineItem],
        isGenerating: Bool,
        isHistoryItem: (String) -> Bool
    ) -> String? {
        guard isGenerating,
              let last = items.last,
              case .assistantText = last.kind,
              !isHistoryItem(last.id)
        else { return nil }
        return last.id
    }
}

/// The one ordered chat timeline, shared by the text chat and the voice chat:
/// history and the live turn are the same list, walked in arrival order.
///
/// Tool runs fold into ``ToolActivityGroup`` here, reasoning rows draw with the
/// shared thinking block, and cards are the same views both sources use, so a
/// reloaded conversation looks like the live one instead of switching to a
/// different style with no thinking and no status.
struct ChatTimelineView: View {
    let store: ChatTimelineStore
    let onApproval: (ApprovalRequest, ApprovalDecision) -> Void
    let onQuestion: (QuestionRequest, String) -> Void
    let onSurfaceAction: (ChatUISurface, ChatUIAction) -> Void
    /// Recorded approvals are answered through the conversation endpoint, not
    /// the live room. Nil routes every card through `onApproval`.
    var onHistoryApproval: ((ApprovalRequest, ApprovalDecision) -> Void)?
    /// Recorded questions are answered through the question endpoint for the
    /// same reason: the run is parked server-side, not attached to this room.
    /// Nil routes every question through `onQuestion`.
    var onHistoryQuestion: ((QuestionRequest, String) -> Void)?
    /// True while the live run is still producing the current reply. Only the
    /// newest assistant row then draws the caret, and only that row waits for
    /// its copy row: every row above it is finished text.
    var isStreamingReply = false

    var body: some View {
        // One footer per ended run, on its last reply. The boundary rows below
        // draw nothing themselves; they only feed this map.
        let footers = TurnFooterPlacement.byAssistant(from: store.items)
        let caretID = StreamingReplyCaret.itemID(
            in: store.items,
            isGenerating: isStreamingReply,
            isHistoryItem: store.isHistoryItem
        )
        ForEach(ChatTimelineRows.rows(from: store.items)) { row in
            switch row {
            case let .item(item):
                itemRow(item, footers: footers, caretID: caretID)
            case let .tools(id, tools):
                ToolActivityGroup(tools: tools, groupID: id)
            }
        }
    }

    @ViewBuilder
    private func itemRow(
        _ item: TimelineItem,
        footers: [String: TurnRunInfo],
        caretID: String?
    ) -> some View {
        switch item.kind {
        case let .userMessage(text):
            ChatMessageBubble(message: ChatMessage(
                id: item.id,
                role: .user,
                text: text
            ))
        case let .assistantText(markdown, citations):
            ChatMessageBubble(message: ChatMessage(
                id: item.id,
                role: .assistant,
                text: markdown,
                citations: citations
            ), isStreaming: item.id == caretID)
            // `model · duration · end time`, only once this run's last reply is
            // known to belong to an ended run.
            if let run = footers[item.id] {
                TurnFooterView(run: run)
            }
        case let .reasoning(text, isLive, _):
            ThinkingBlockView(id: item.id, text: text, isLive: isLive)
        case .tool:
            // Folded into a ToolActivityGroup by the rows walker.
            EmptyView()
        case let .approval(request):
            ApprovalCardView(request: request) { decision in
                if store.isHistoryItem(item.id), let onHistoryApproval {
                    onHistoryApproval(request, decision)
                } else {
                    onApproval(request, decision)
                }
            }
        case let .question(request):
            QuestionCardView(request: request) { answer in
                questionHandler(for: item)(request, answer)
            }
        case let .surface(surface):
            surfaceCards(surface)
        case .runBoundary:
            // Feeds the turn footer through ``TurnFooterPlacement``, not a
            // transcript row — the web hides these rows too.
            EmptyView()
        }
    }

    /// The answer route for one question card: a recorded row belongs to a run
    /// parked server-side, so it answers over HTTP even in the voice surface
    /// where the live turn answers through the room.
    private func questionHandler(for item: TimelineItem) -> (QuestionRequest, String) -> Void {
        guard store.isHistoryItem(item.id), let onHistoryQuestion else { return onQuestion }
        return onHistoryQuestion
    }

    private func surfaceCards(_ surface: ChatUISurface) -> some View {
        ForEach(surface.components) { component in
            A2UIComponentCard(
                component: component,
                submittedResponse: surface.submittedActions[component.id]
            ) { action in
                onSurfaceAction(surface, action)
            }
        }
    }
}
