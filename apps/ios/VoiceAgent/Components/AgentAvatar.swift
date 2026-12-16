import SwiftUI

/// A monogram avatar for an agent, drawn only when the agent's own record is
/// not available.
///
/// Agents carry an icon and a colour in `uiConfig`, so the surfaces that name a
/// conversation (`ChatRowView`, `AllAgentsChatsView`, `ChatSessionSheet`) draw the
/// agent's identity tile — the same mark the picker shows. The monogram is the
/// fallback for a session whose `agentDefinitionID` no longer resolves (the
/// agent was deleted, or the list has not loaded): the leading slot stays a
/// square of the right size instead of collapsing and shifting the row.
struct AgentAvatar: View {
    let name: String
    var size: CGFloat = AgentTileMetrics.side

    var body: some View {
        RoundedRectangle(cornerRadius: size / 3, style: .continuous)
            .fill(.bgAccent)
            .overlay(
                Text(initial)
                    .font(.system(.body, design: .rounded).weight(.semibold))
                    .foregroundStyle(.fgAccent)
            )
            .frame(width: size, height: size)
            .accessibilityHidden(true)
    }

    private var initial: String {
        guard let first = name.trimmingCharacters(in: .whitespaces).first else { return "•" }
        return String(first).uppercased()
    }
}
