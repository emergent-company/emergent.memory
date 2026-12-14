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

    /// The mockup's child row (`.childrow .av`, the nested sub-chat under its
    /// parent): the same identity tile at 28pt (7 grid units), a 9pt radius and
    /// a 15pt glyph.
    static let childSide: CGFloat = 7 * .grid
    static let childCornerRatio: CGFloat = 9.0 / 28.0
    static let childGlyphRatio: CGFloat = 15.0 / 28.0

    /// `.av.badge .n`: a primary pill at least 13pt wide, overhanging the
    /// tile's bottom-trailing corner by 4pt and ringed with the page surface so
    /// it reads as the tile's badge rather than a mark beside it.
    static let badgeMinWidth: CGFloat = 13
    static let badgeOverhang: CGFloat = 1 * .grid
    static let badgeRing: CGFloat = 2
}

/// The two drawn sizes of the identity mark: the row/picker tile, and the
/// compact variant a nested sub-chat row wears under its parent's disclosure.
///
/// A style rather than a caller-supplied size, because the two variants differ
/// in more than one number: the mockup's child tile is 28pt with a 9pt radius
/// and a 15pt glyph, which is not the row tile's ratios at 28 (they would give
/// 8.56 and 14.78). Dynamic Type still scales both, through the view's
/// `@ScaledMetric` multiplier.
enum AgentTileStyle {
    case row
    case child

    var side: CGFloat {
        switch self {
        case .row: AgentTileMetrics.side
        case .child: AgentTileMetrics.childSide
        }
    }

    var cornerRatio: CGFloat {
        switch self {
        case .row: AgentTileMetrics.cornerRatio
        case .child: AgentTileMetrics.childCornerRatio
        }
    }

    var glyphRatio: CGFloat {
        switch self {
        case .row: AgentTileMetrics.glyphRatio
        case .child: AgentTileMetrics.childGlyphRatio
        }
    }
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
/// rows and the chats rows lead with (`agents.html`, `chats.html`). A sub-chat
/// row nested under its parent passes `.child` for the mockup's 28pt variant.
/// Both grow with Dynamic Type so the glyph never outgrows its plate.
struct AgentIconTile: View {
    /// Lucide icon name from the agent's `uiConfig` (nil/empty → bot head).
    let icon: String?
    /// CSS colour from the agent's `uiConfig` (nil/undeclared → accent).
    let color: String?
    /// Which variant of the mark to draw. Row (36pt) unless a nested sub-chat
    /// row asks for the compact one.
    var style: AgentTileStyle = .row

    /// One multiplier for every dimension, so the radius and the glyph keep
    /// their ratio to the side at any Dynamic Type size.
    @ScaledMetric(relativeTo: .body) private var scale: CGFloat = 1

    private var side: CGFloat {
        style.side * scale
    }

    var body: some View {
        let tint = ObjectTypeAppearance.color(css: color ?? "") ?? .fgAccent
        ZStack {
            RoundedRectangle(cornerRadius: side * style.cornerRatio)
                .fill(tint.opacity(AgentTileMetrics.fillOpacity))
            RoundedRectangle(cornerRadius: side * style.cornerRatio)
                .strokeBorder(tint.opacity(AgentTileMetrics.borderOpacity), lineWidth: 1)
            IconGlyphView(
                glyph: IconGlyph.resolve(icon: icon, fallback: .botHead),
                tint: tint,
                box: side * style.glyphRatio
            )
        }
        .frame(width: side, height: side)
        .accessibilityHidden(true)
    }
}

/// The numeral a nested sub-chat row wears in its tile's corner: the mockup's
/// `.av.badge .n`, a primary pill carrying the child's 1-based position in the
/// parent's order.
///
/// The pill is ringed with `bg1` (the page surface the chats list draws on), as
/// the mockup rings it with `var(--surface-page)`: the ring cuts the 2pt of tile
/// it covers, so the badge sits on the tile instead of blending into its tint.
struct SubChatNumeralBadge: View {
    /// The child's 1-based position under its parent.
    let index: Int

    /// The pill's minimum side and the numeral size both follow the caption
    /// scale, so a large-text user does not get a 13pt badge on a 40pt tile.
    @ScaledMetric(relativeTo: .caption2) private var minWidth: CGFloat = AgentTileMetrics.badgeMinWidth
    @ScaledMetric(relativeTo: .caption2) private var numeralSize: CGFloat = 9

    var body: some View {
        Text(verbatim: "\(index)")
            .font(.system(size: numeralSize, weight: .bold))
            .foregroundStyle(.fgOnPrimary)
            .lineLimit(1)
            .padding(.horizontal, 1 * .grid)
            .frame(minWidth: minWidth, minHeight: minWidth)
            .background(.fgAccent, in: Capsule())
            .padding(AgentTileMetrics.badgeRing)
            .background(.bg1, in: Capsule())
            .accessibilityHidden(true)
    }
}
