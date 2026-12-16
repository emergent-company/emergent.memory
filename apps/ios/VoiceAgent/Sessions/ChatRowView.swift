import SwiftUI

/// Route to one recorded session's read-only detail (pushed from Chats for
/// scheduled and board sessions).
struct SessionRoute: Hashable {
    let room: String
}

// MARK: - Row

/// One conversation row, drawn the way `mockups/app-flows` draws it: the
/// agent's icon tile, the title with the clock time at the trailing edge, the
/// last message underneath, and one run-state line.
///
/// Turns, tool calls and the started date are facts of the session sheet, not
/// the row: at row width they pushed the title into an ellipsis and repeated
/// what the preview already said.
///
/// A row nested under its parent (`subChatIndex`) is the mockup's `.childrow`:
/// the same mark at the compact 28pt size, the child's numeral in its corner,
/// and the title a step down from the parent's.
struct ChatRowView: View {
    let summary: SessionSummary
    /// The agent the conversation belongs to, when the caller could resolve it
    /// from the store. Its identity tile leads the row, as the mockup's `av`
    /// does — the same mark the agent picker draws for that agent.
    var agent: Agent?
    /// The agent's display name, for the monogram fallback when the record is
    /// not in the store (or was deleted). `nil` draws no tile at all.
    var agentName: String?
    /// The conversation's 1-based position among its parent's sub-chats, when
    /// this row is nested under that parent's disclosure. Non-nil draws the
    /// compact tile with the numeral badge; a top-level row leaves it nil and
    /// keeps the full-size mark.
    var subChatIndex: Int?

    var body: some View {
        HStack(alignment: .top, spacing: 2 * .grid) {
            identityTile
            VStack(alignment: .leading, spacing: 1 * .grid) {
                HStack(spacing: 2 * .grid) {
                    title
                    Spacer(minLength: 0)
                    time
                }
                if showsSeparatePreview, let preview = summary.preview, !preview.isEmpty {
                    Text(preview)
                        .font(MemoryFont.bodySmall)
                        .foregroundStyle(.fg2)
                        .lineLimit(2)
                        .multilineTextAlignment(.leading)
                }
                if hasMeta {
                    metaLine
                }
            }
        }
        .padding(.vertical, 1 * .grid)
    }

    /// The leading mark: the agent's identity tile (or the name monogram) at
    /// row size, or — when the row is a sub-chat — the compact variant with the
    /// child's numeral badge in its bottom-trailing corner.
    private var identityTile: some View {
        Group {
            if let agent {
                AgentIconTile(icon: agent.icon, color: agent.color, style: tileStyle)
            } else if let agentName, !agentName.isEmpty {
                AgentAvatar(name: agentName, size: tileSide)
            }
        }
        .overlay(alignment: .bottomTrailing) {
            if let subChatIndex {
                SubChatNumeralBadge(index: subChatIndex)
                    .offset(x: AgentTileMetrics.badgeOverhang, y: AgentTileMetrics.badgeOverhang)
            }
        }
    }

    private var tileStyle: AgentTileStyle {
        subChatIndex == nil ? .row : .child
    }

    /// The monogram fallback follows the same size as the tile it stands in for.
    private var tileSide: CGFloat {
        tileStyle.side
    }

    /// The title line: the conversation title when there is one, otherwise the
    /// first message, otherwise a neutral placeholder.
    @ViewBuilder
    private var title: some View {
        if let title = summary.title, !title.isEmpty {
            Text(title)
                .font(titleFont)
                .foregroundStyle(.fg0)
                .lineLimit(1)
        } else if let preview = summary.preview, !preview.isEmpty {
            Text(preview)
                .font(titleFont)
                .foregroundStyle(.fg0)
                .lineLimit(1)
        } else {
            Text("chats.preview.placeholder")
                .font(titleFont)
                .foregroundStyle(.fg3)
                .lineLimit(1)
        }
    }

    /// A child row's title is the mockup's 13.5px variant; the parent keeps the
    /// row header size.
    private var titleFont: Font {
        subChatIndex == nil ? MemoryFont.cardHeader : MemoryFont.rowChildTitle
    }

    /// The time at the trailing edge: the clock today, a short date before that,
    /// so the title keeps the width it needs.
    @ViewBuilder
    private var time: some View {
        if let startedAt = summary.startedAt,
           let formatted = DateFormatting.formatSessionRowTime(startedAt)
        {
            Text(formatted)
                .font(MemoryFont.meta)
                .foregroundStyle(.fg3)
                .lineLimit(1)
        }
    }

    /// The preview becomes a second line only when the title is not already the
    /// first message.
    private var showsSeparatePreview: Bool {
        guard let title = summary.title, !title.isEmpty else { return false }
        return title != summary.preview
    }

    /// The run-state line under the preview: archived, then the run badge, and
    /// for a settled scheduled/board session its origin in place of the badge.
    private var metaLine: some View {
        HStack(spacing: 1 * .grid) {
            if summary.isArchived {
                archivedBadge
            }
            if runBadge.hasContent {
                runBadge
            } else if showsOrigin {
                Text(originKey)
                    .font(MemoryFont.meta)
                    .foregroundStyle(.fg3)
            }
        }
    }

    private var runBadge: SessionRunBadge {
        SessionRunBadge(summary: summary)
    }

    /// A settled session still says where it came from, as the mockup's
    /// "Scheduled · read-only" line does.
    private var showsOrigin: Bool {
        !runBadge.hasContent && SessionRowStateLine.showsOrigin(summary.origin)
    }

    private var hasMeta: Bool {
        summary.isArchived || runBadge.hasContent || showsOrigin
    }

    private var originKey: LocalizedStringKey {
        switch summary.origin {
        case "scheduled":
            "chats.origin.scheduled"
        case "board":
            "chats.origin.board"
        default:
            "chats.origin.chat"
        }
    }

    private var archivedBadge: some View {
        Label("chats.archived", systemImage: "archivebox")
            .font(MemoryFont.meta)
            .foregroundStyle(.fg3)
            .labelStyle(.titleAndIcon)
    }
}

/// Whether a settled row's state line names where the session came from.
///
/// `mockups/app-flows/screens/chats.html` gives a line only to the origins that
/// are not the default chat: `Scheduled · read-only`, `Board`. A `manual`
/// session — and one whose origin the record does not carry — is a plain chat
/// and draws no line, so the row does not grow a "Chat" label nobody asked for.
enum SessionRowStateLine {
    static func showsOrigin(_ origin: String?) -> Bool {
        switch origin {
        case "scheduled", "board":
            true
        default:
            false
        }
    }
}

/// The row's run-state badge. It mirrors the web rail's three states from the
/// gateway `bucket` field: Working, Waiting on you (with the combined pending
/// decision count), and Failed. A done/absent bucket renders nothing.
struct SessionRunBadge: View {
    let summary: SessionSummary

    private var pendingCount: Int {
        summary.pendingApprovals + summary.pendingQuestions
    }

    /// Whether the badge draws anything, so a row can omit the empty slot
    /// instead of leaving a gap.
    var hasContent: Bool {
        label != nil
    }

    var body: some View {
        if let label {
            Text(label)
                .font(.caption2.weight(.semibold))
                .foregroundStyle(tint)
                .padding(.horizontal, 2 * .grid)
                .padding(.vertical, 1)
                .background(tint.opacity(0.12), in: Capsule())
        }
    }

    /// `nil` for done or an unknown/absent bucket, so no empty badge is drawn.
    private var label: String? {
        switch summary.bucket {
        case "needs_input":
            pendingCount > 0
                ? String(localized: "chats.badge.waiting.count \(pendingCount)")
                : String(localized: "chats.badge.waiting")
        case "running":
            String(localized: "chats.badge.working")
        case "failed":
            String(localized: "chats.badge.failed")
        default:
            nil
        }
    }

    private var tint: Color {
        switch summary.bucket {
        case "failed": .fgSerious
        case "needs_input": .fgModerate
        case "running": .fgAccent
        default: .fg3
        }
    }
}
