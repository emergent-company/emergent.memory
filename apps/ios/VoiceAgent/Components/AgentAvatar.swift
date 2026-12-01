import SwiftUI

/// A monogram avatar for an agent. The phone's read-only agent list carries no
/// icon or colour, so the initial is the native way to distinguish one agent
/// from another where the name is not already on screen (the all-agents list,
/// the session sheet header).
struct AgentAvatar: View {
    let name: String
    var size: CGFloat = 40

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
