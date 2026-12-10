import SwiftUI

/// The tile's geometry, pinned as constants. A "small visual tweak" to the agent
/// mark should fail a test here rather than drift away from the surfaces the
/// app is supposed to match.
///
/// The side and the two opacities are identical on both sides of the product.
/// The radius and the glyph follow the mockup's `.av` (11 / 19 at 36), which is
/// the authored design for this screen: the web's `ui.IconTile` uses
/// `rounded-lg` (8) and `size-4.5` (18). The 3pt radius is the one deliberate
/// divergence, and it is the mockup's call rather than this file's.
enum AgentTileMetrics {
    /// The web's `size-9` and the mockup's `.av`: 36pt (9 grid units).
    static let side: CGFloat = 9 * .grid
    /// `.av` is 36 with an 11pt radius (`rounded-xl` is 12, `rounded-lg` 8).
    static let cornerRatio: CGFloat = 11.0 / 36.0
    /// `bg-primary/10` and `border-primary/15`, on both sides.
    static let fillOpacity: Double = 0.10
    static let borderOpacity: Double = 0.15
    /// `.av.tint .gi` is 19px inside a 36pt tile (the web's glyph is 18).
    static let glyphRatio: CGFloat = 19.0 / 36.0
}

/// The agent's identity tile: the web UI's `agentIconTile` recipe — the declared
/// glyph on a 10% tint of its own colour with a 15% border (`ui.IconTile`'s
/// `primary` tone) — on the mockup's `.av` geometry.
///
/// An agent with no declared icon (or one the table cannot map) draws the
/// Lucide bot head, which is what the web's `lucide--bot` default is. The
/// default used to be SF Symbols' `cpu`, a chip with pins, so the phone's
/// default agent did not read as the web's bot at all; see ``IconGlyph``.
///
/// Drawn at 36pt with an 11pt radius, the avatar slot both the agent picker's
/// rows and the chats rows lead with (`agents.html`, `chats.html`). Grows with
/// Dynamic Type so the glyph never outgrows its plate.
struct AgentIconTile: View {
    /// Lucide icon name from the agent's `uiConfig` (nil/empty → bot head).
    let icon: String?
    /// CSS colour from the agent's `uiConfig` (nil/undeclared → accent).
    let color: String?

    @ScaledMetric(relativeTo: .body) private var side: CGFloat = AgentTileMetrics.side

    var body: some View {
        let tint = ObjectTypeAppearance.color(css: color ?? "") ?? .fgAccent
        ZStack {
            RoundedRectangle(cornerRadius: side * AgentTileMetrics.cornerRatio)
                .fill(tint.opacity(AgentTileMetrics.fillOpacity))
            RoundedRectangle(cornerRadius: side * AgentTileMetrics.cornerRatio)
                .strokeBorder(tint.opacity(AgentTileMetrics.borderOpacity), lineWidth: 1)
            IconGlyphView(
                glyph: IconGlyph.resolve(icon: icon, fallback: .botHead),
                tint: tint,
                box: side * AgentTileMetrics.glyphRatio
            )
        }
        .frame(width: side, height: side)
        .accessibilityHidden(true)
    }
}
