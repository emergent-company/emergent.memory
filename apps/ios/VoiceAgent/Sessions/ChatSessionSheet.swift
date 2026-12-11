import SwiftUI

/// The long-press session sheet: the conversation's facts (turns, tools,
/// timing, room) and the full set of actions. Swipe keeps only archive and
/// delete; everything else lives here where a mis-swipe cannot reach it.
///
/// Rename asks the server for a new title (`PATCH /api/conversations/:id`,
/// relayed to memory's member-scoped `PATCH /api/chat/:id`). Delete is last and
/// red and names the sub-chat blast radius before its confirmation.
struct ChatSessionSheet: View {
    let summary: SessionSummary
    let agentName: String
    /// The conversation's agent, when the caller resolved it: the sheet's header
    /// wears the same identity tile as its row. `nil` falls back to the monogram.
    var agent: Agent?
    /// Sub-chats that would be deleted with this conversation (0 = leaf row).
    let childCount: Int
    let onOpen: () -> Void
    let onArchive: () -> Void
    let onUnarchive: () -> Void
    /// Applies the typed conversation title.
    let onRename: (String) -> Void
    let onDelete: () -> Void

    @Environment(\.copyBoard) private var copyBoard
    @Environment(\.openURL) private var openURL
    @Environment(\.dismiss) private var dismiss

    @State private var isCopying = false
    @State private var isRenaming = false
    @State private var renameTitle = ""

    private var isArchived: Bool {
        summary.isArchived
    }

    private var displayTitle: String {
        if let title = summary.title, !title.isEmpty {
            return title
        }
        if let preview = summary.preview, !preview.isEmpty {
            return preview
        }
        return summary.room
    }

    var body: some View {
        VStack(spacing: 0) {
            header
            facts
            actions
            cancelButton
        }
        .padding(.horizontal, 4 * .grid)
        .padding(.top, 3 * .grid)
        .padding(.bottom, 3 * .grid)
        .background(.bg1)
        .modifier(ChatSessionRenameAlert(
            isPresented: $isRenaming,
            title: $renameTitle,
            confirm: onRename
        ))
    }

    // MARK: - Header

    private var header: some View {
        HStack(spacing: 3 * .grid) {
            if let agent {
                AgentIconTile(icon: agent.icon, color: agent.color)
            } else {
                AgentAvatar(name: agentName, size: AgentTileMetrics.side)
            }
            VStack(alignment: .leading, spacing: 0.5 * .grid) {
                Text(displayTitle)
                    .font(MemoryFont.cardHeader)
                    .foregroundStyle(.fg0)
                    .lineLimit(1)
                Text(subtitle)
                    .font(MemoryFont.meta)
                    .foregroundStyle(.fg3)
                    .lineLimit(1)
            }
            Spacer(minLength: 0)
        }
        .padding(.bottom, 3 * .grid)
    }

    private var subtitle: String {
        var parts = [agentName]
        if childCount > 0 {
            parts.append(String(localized: "chats.subchats.count \(childCount)"))
        }
        return parts.joined(separator: " · ")
    }

    // MARK: - Facts

    /// Turns, tools, timing and room. `Model` is absent from ``SessionSummary``
    /// (and the list endpoint), so it is not shown rather than invented.
    private var facts: some View {
        VStack(alignment: .leading, spacing: 0) {
            LazyVGrid(
                columns: Array(repeating: GridItem(.flexible(), spacing: 2 * .grid), count: 2),
                spacing: 3 * .grid
            ) {
                fact("chats.sheet.fact.turns", "\(summary.turns)")
                fact("chats.sheet.fact.tools", "\(summary.toolCalls)")
                fact("chats.sheet.fact.started", DateFormatting.formatSessionDate(summary.startedAt) ?? "—")
                fact("chats.sheet.fact.updated", DateFormatting.formatSessionDate(summary.endedAt ?? summary.startedAt) ?? "—")
            }
            .padding(.bottom, 3 * .grid)

            roomFact
        }
        .padding(.bottom, 2 * .grid)
    }

    private func fact(_ label: LocalizedStringKey, _ value: String) -> some View {
        VStack(alignment: .leading, spacing: 0.5 * .grid) {
            Text(label)
                .font(MemoryFont.meta)
                .foregroundStyle(.fg3)
            Text(value)
                .font(MemoryFont.bodySmall)
                .foregroundStyle(.fg0)
                .lineLimit(2)
        }
        .frame(maxWidth: .infinity, alignment: .leading)
    }

    private var roomFact: some View {
        VStack(alignment: .leading, spacing: 0.5 * .grid) {
            Text("chats.sheet.fact.room")
                .font(MemoryFont.meta)
                .foregroundStyle(.fg3)
            Text(summary.room)
                .font(MemoryFont.metaMono)
                .foregroundStyle(.fg0)
                .lineLimit(1)
                .truncationMode(.middle)
        }
        .frame(maxWidth: .infinity, alignment: .leading)
    }

    // MARK: - Actions

    private var actions: some View {
        VStack(spacing: 0) {
            actionRow(
                label: "chats.sheet.open",
                subtitle: String(localized: "chats.sheet.open.subtitle"),
                systemImage: "bubble.left.and.bubble.right"
            ) {
                dismiss()
                onOpen()
            }

            actionRow(
                label: "chats.sheet.copy",
                systemImage: isCopying ? nil : "doc.on.doc",
                showsProgress: isCopying
            ) {
                copyTranscript()
            }

            actionRow(
                label: "chats.sheet.openWeb",
                systemImage: "arrow.up.right.square"
            ) {
                dismiss()
                openOnWeb()
            }

            actionRow(label: "chats.rename", systemImage: "pencil") {
                renameTitle = displayTitle
                isRenaming = true
            }

            actionRow(
                label: isArchived ? "chats.unarchive" : "chats.archive",
                subtitle: isArchived ? nil : String(localized: "chats.sheet.archive.subtitle"),
                systemImage: isArchived ? "tray.and.arrow.up" : "archivebox"
            ) {
                dismiss()
                isArchived ? onUnarchive() : onArchive()
            }

            actionRow(
                label: "chats.delete",
                subtitle: childCount > 0
                    ? String(localized: "chats.sheet.delete.subchats \(childCount)")
                    : nil,
                systemImage: "trash",
                tint: .fgSerious
            ) {
                dismiss()
                onDelete()
            }
        }
    }

    private func actionRow(
        label: LocalizedStringKey,
        subtitle: String? = nil,
        systemImage: String?,
        tint: Color = .fg0,
        showsProgress: Bool = false,
        action: @escaping () -> Void
    ) -> some View {
        Button(action: action) {
            HStack(spacing: 3 * .grid) {
                Group {
                    if showsProgress {
                        ProgressView()
                    } else if let systemImage {
                        Image(systemName: systemImage)
                            .font(.body.weight(.medium))
                    }
                }
                .foregroundStyle(tint)
                .frame(width: 24, height: 24)

                VStack(alignment: .leading, spacing: 0.5 * .grid) {
                    Text(label)
                        .font(MemoryFont.cardHeader)
                        .foregroundStyle(tint)
                    if let subtitle {
                        Text(subtitle)
                            .font(MemoryFont.meta)
                            .foregroundStyle(.fg3)
                    }
                }
                Spacer(minLength: 0)
            }
            .padding(.vertical, 2 * .grid)
            .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
        .disabled(showsProgress)
    }

    private var cancelButton: some View {
        Button("chats.sheet.cancel") {
            dismiss()
        }
        .font(MemoryFont.cardHeader)
        .foregroundStyle(.fg2)
        .frame(maxWidth: .infinity)
        .padding(.vertical, 2 * .grid)
        .contentShape(Rectangle())
    }

    // MARK: - Copy / web

    private func copyTranscript() {
        guard !isCopying else { return }
        isCopying = true
        Task {
            defer { isCopying = false }
            let client = SessionLogClient(config: MemoryConfig())
            guard let history = try? await client.history(conversationID: summary.room) else { return }
            let text = ChatTranscript.text(from: history)
            guard !text.isEmpty else { return }
            copyBoard.write(text)
        }
    }

    private func openOnWeb() {
        guard let url = webChatURL else { return }
        openURL(url)
    }

    /// The web chat deep link for this conversation (`/chat?c=<room>`).
    private var webChatURL: URL? {
        guard let base = MemoryConfig().gatewayBaseURL else { return nil }
        var components = URLComponents(url: base.appending(path: "chat"), resolvingAgainstBaseURL: false)
        components?.queryItems = [URLQueryItem(name: "c", value: summary.room)]
        return components?.url
    }
}

/// The rename alert, presented over the session sheet. A modifier rather than
/// an inline `.alert` keeps ``ChatSessionSheet``'s body inside its SwiftLint
/// type-body budget.
struct ChatSessionRenameAlert: ViewModifier {
    @Binding var isPresented: Bool
    @Binding var title: String
    let confirm: (String) -> Void

    func body(content: Content) -> some View {
        content.alert("chats.rename.title", isPresented: $isPresented) {
            TextField("chats.rename.placeholder", text: $title)
            Button("chats.rename") { confirm(title) }
            Button("settings.cancel", role: .cancel) {}
        }
    }
}
