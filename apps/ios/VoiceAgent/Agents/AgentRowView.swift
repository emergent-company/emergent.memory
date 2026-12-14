import SwiftUI

/// One agent row in the level-1 picker: identity tile, name + default badge,
/// one-line description, trailing chevron. The selected agent's row is raised
/// so the current pick reads at a glance, mirroring the mockup's `.agentrow.on`.
struct AgentRowView: View {
    let agent: Agent
    var isSelected: Bool = false
    let onTap: () -> Void

    var body: some View {
        Button(action: onTap) {
            HStack(spacing: 3 * .grid) {
                AgentIconTile(icon: agent.icon, color: agent.color)

                VStack(alignment: .leading, spacing: 0.5 * .grid) {
                    HStack(spacing: 2 * .grid) {
                        Text(agent.name)
                            .font(MemoryFont.cardHeader)
                            .foregroundStyle(.fg0)
                            .lineLimit(1)
                        if agent.isDefault == true {
                            AgentDefaultBadge()
                        }
                    }
                    if let description = agent.description, !description.isEmpty {
                        Text(description)
                            .font(MemoryFont.meta)
                            .foregroundStyle(.fg3)
                            .lineLimit(1)
                    }
                }

                Spacer(minLength: 0)

                Image(systemName: "chevron.right")
                    .font(.footnote.weight(.semibold))
                    .foregroundStyle(.fg4)
            }
            .padding(.vertical, 2.75 * .grid)
            .padding(.horizontal, 2.5 * .grid)
            .background(
                isSelected ? Color.bg2 : Color.clear,
                in: RoundedRectangle(cornerRadius: 3.5 * .grid)
            )
            .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
        .accessibilityIdentifier(ChatAccessibility.agentRow(agent.name))
    }
}

/// The "default" pill on the project's default agent: a small uppercase capsule
/// in the accent, matching the mockup's `.pilldef`.
struct AgentDefaultBadge: View {
    var body: some View {
        Text("agents.badge.default")
            .font(.caption2.weight(.bold))
            .textCase(.uppercase)
            .foregroundStyle(.fgOnPrimary)
            .lineLimit(1)
            // One fixed word: at accessibility text sizes it must not wrap into
            // "DE-/FAULT" and spill out of its capsule. The agent's name
            // ellipsises instead — the reversible loss.
            .fixedSize()
            .padding(.horizontal, 1.5 * .grid)
            .padding(.vertical, 0.5 * .grid)
            .background(.fgAccent, in: Capsule())
            .accessibilityLabel(Text("agents.badge.default"))
    }
}
