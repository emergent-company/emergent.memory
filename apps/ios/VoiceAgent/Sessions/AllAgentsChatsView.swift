import SwiftUI

/// Project-level Chats: every conversation for every agent in one list, scoped
/// by filter chips. Lives above ``AgentLevelView`` (the agent level is scoped by
/// definition), so it is pushed as its own route on the level-1 stack.
///
/// Reached from a single-agent empty list's "See every agent's chats" action.
/// The sessions endpoint already supports a nil agent filter, so "All agents"
/// is just ``SessionsStore/load(agentID:)`` with nil.
struct AllAgentsChatsView: View {
    @Environment(AgentStore.self) private var agentStore
    @Environment(\.dismiss) private var dismiss

    @StateObject var store = SessionsStore()
    /// Nil = every agent; otherwise the agent definition to scope the list to.
    @State var selectedAgentID: String?

    private var sessionCount: Int {
        store.sessions.count
    }

    var body: some View {
        VStack(spacing: 0) {
            header
            filterChips
            content
        }
        .background(.bg1)
        .task(id: selectedAgentID) {
            await store.load(agentID: selectedAgentID)
        }
    }

    // MARK: - Header + filter

    private var header: some View {
        ScreenHeaderView(
            title: Text("chats.title"),
            subtitle: Text("chats.allAgents.subtitle \(sessionCount)")
        ) {
            dismiss()
        }
    }

    private var filterChips: some View {
        ScrollView(.horizontal, showsIndicators: false) {
            HStack(spacing: 2 * .grid) {
                chip(Text("chats.filter.all"), isSelected: selectedAgentID == nil) {
                    selectedAgentID = nil
                }
                ForEach(agentStore.agents) { agent in
                    chip(Text(agent.name), isSelected: selectedAgentID == agent.id) {
                        selectedAgentID = agent.id
                    }
                }
            }
            .padding(.horizontal, 4 * .grid)
            .padding(.vertical, 2 * .grid)
        }
    }

    private func chip(_ title: Text, isSelected: Bool, action: @escaping () -> Void) -> some View {
        Button(action: action) {
            title
                .font(MemoryFont.label)
                .foregroundStyle(isSelected ? .bg1 : .fg2)
                .padding(.horizontal, 3 * .grid)
                .padding(.vertical, 1.5 * .grid)
                .background(isSelected ? .fgAccent : .bg2, in: Capsule())
        }
        .buttonStyle(.plain)
        .accessibilityAddTraits(isSelected ? .isSelected : [])
    }

    // MARK: - Content

    @ViewBuilder
    private var content: some View {
        if case let .failed(message) = store.loadState {
            ErrorStateView(
                title: "chats.error",
                description: "chats.error.description",
                message: message,
                retryLabel: "sessions.retry",
                retry: { Task { await store.load(agentID: selectedAgentID) } }
            )
        } else if store.sessions.isEmpty {
            if store.loadState == .loading || store.loadState == .idle {
                LoadingStateView(title: "chats.loading")
            } else {
                EmptyStateView(
                    title: "chats.empty",
                    description: "chats.empty.description",
                    systemImage: "bubble.left.and.bubble.right"
                )
            }
        } else {
            list
        }
    }

    private var list: some View {
        List {
            ForEach(store.sessions) { summary in
                NavigationLink(value: route(for: summary)) {
                    AllAgentsChatRow(
                        summary: summary,
                        agent: agent(for: summary),
                        agentName: agentName(for: summary)
                    )
                }
                .listRowBackground(Color.clear)
            }
        }
        .listStyle(.plain)
        .scrollContentBackground(.hidden)
        .refreshable {
            await store.load(agentID: selectedAgentID)
        }
    }

    // MARK: - Route / agent name

    private func route(for summary: SessionSummary) -> AppRoute {
        switch summary.origin {
        case "scheduled", "board":
            .session(SessionRoute(room: summary.room))
        default:
            .chat(ChatRoute(
                agentName: agentName(for: summary),
                conversationID: summary.room,
                title: summary.title ?? summary.preview
            ))
        }
    }

    private func agentName(for summary: SessionSummary) -> String {
        agent(for: summary)?.name ?? summary.agentDefinitionID ?? ""
    }

    /// The row's agent, when the store has its record: the source of the identity
    /// tile, so a row and its agent look like the same thing.
    private func agent(for summary: SessionSummary) -> Agent? {
        guard let id = summary.agentDefinitionID else { return nil }
        return agentStore.agents.first { $0.id == id }
    }
}

/// One all-agents row: the agent avatar is the only thing distinguishing rows,
/// so it leads, and the agent name sits in the meta line alongside the run
/// badge.
private struct AllAgentsChatRow: View {
    let summary: SessionSummary
    /// The conversation's agent record, when the store has it — the identity tile
    /// is the only thing distinguishing rows, so it has to be the agent's own mark.
    var agent: Agent?
    let agentName: String

    private var displayTitle: String {
        if let title = summary.title, !title.isEmpty {
            return title
        }
        if let preview = summary.preview, !preview.isEmpty {
            return preview
        }
        return String(localized: "chats.preview.placeholder")
    }

    /// The preview is a second line only when it is not already the title.
    private var showsSeparatePreview: Bool {
        guard let title = summary.title, !title.isEmpty else { return false }
        return title != summary.preview
    }

    var body: some View {
        HStack(alignment: .top, spacing: 2 * .grid) {
            if let agent {
                AgentIconTile(icon: agent.icon, color: agent.color)
            } else if !agentName.isEmpty {
                AgentAvatar(name: agentName, size: AgentTileMetrics.side)
            }
            VStack(alignment: .leading, spacing: 1 * .grid) {
                HStack(spacing: 2 * .grid) {
                    Text(displayTitle)
                        .font(MemoryFont.cardHeader)
                        .foregroundStyle(.fg0)
                        .lineLimit(1)
                    Spacer(minLength: 0)
                    if let startedAt = summary.startedAt,
                       let formatted = DateFormatting.formatSessionRowTime(startedAt)
                    {
                        Text(formatted)
                            .font(MemoryFont.meta)
                            .foregroundStyle(.fg3)
                    }
                }
                if showsSeparatePreview, let preview = summary.preview, !preview.isEmpty {
                    Text(preview)
                        .font(MemoryFont.bodySmall)
                        .foregroundStyle(.fg2)
                        .lineLimit(2)
                }
                HStack(spacing: 2 * .grid) {
                    Text(agentName.isEmpty ? "—" : agentName)
                        .font(MemoryFont.meta)
                        .foregroundStyle(.fg3)
                        .lineLimit(1)
                    if summary.isArchived {
                        Label("chats.archived", systemImage: "archivebox")
                            .font(MemoryFont.meta)
                            .foregroundStyle(.fg3)
                    }
                    SessionRunBadge(summary: summary)
                }
            }
        }
        .padding(.vertical, 1 * .grid)
    }
}
