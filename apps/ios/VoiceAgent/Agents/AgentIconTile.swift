import SwiftUI

/// The agent's identity tile: the web UI's `agentAvatarBubble` recipe — the
/// declared Lucide glyph on a 12% tint of its own colour with a 20% border
/// (the same `typeColorStyle` treatment ``ObjectTypeIconTile`` gives object
/// types). An agent with no declared icon or colour falls back to the bot glyph
/// on the accent, matching the web's `lucide--bot` default.
///
/// Drawn at 40pt with a 12pt radius, the avatar slot the mockup's agent row
/// leads with (`agents.html`).
struct AgentIconTile: View {
    /// Lucide icon name from the agent's `uiConfig` (nil/empty → bot).
    let icon: String?
    /// CSS colour from the agent's `uiConfig` (nil/undeclared → accent).
    let color: String?
    var size: CGFloat = 10 * .grid
    var cornerRadius: CGFloat = 3 * .grid

    var body: some View {
        let tint = ObjectTypeAppearance.color(css: color ?? "") ?? .fgAccent
        let lucide = (icon?.isEmpty == false) ? icon! : "bot"
        ZStack {
            RoundedRectangle(cornerRadius: cornerRadius)
                .fill(tint.opacity(0.12))
            RoundedRectangle(cornerRadius: cornerRadius)
                .strokeBorder(tint.opacity(0.2), lineWidth: 1)
            Image(systemName: ObjectTypeAppearance.symbol(forLucide: lucide))
                .font(.title3.weight(.medium))
                .foregroundStyle(tint)
        }
        .frame(width: size, height: size)
        .accessibilityHidden(true)
    }
}
