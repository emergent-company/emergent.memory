@testable import Memory
import Testing

/// The default agent mark.
///
/// The web draws `lucide:bot` as a robot head; the phone resolved the same name
/// through the SF Symbols table, which has no robot and mapped it to `cpu` — a
/// chip with pins. These pin the resolution so the head cannot silently revert
/// to a chip, and the tile's geometry so it cannot drift from the web's
/// `size-9`/`bg-primary/10` recipe or the mockup's `.av`.
@MainActor
struct AgentGlyphTests {
    @Test func theBotNameResolvesToTheDrawnHead() {
        #expect(IconGlyph.resolve(icon: "bot", fallback: .system("shippingbox")) == .botHead)
        #expect(IconGlyph.resolve(icon: "lucide--bot", fallback: .system("shippingbox")) == .botHead)
        #expect(IconGlyph.resolve(icon: "lucide:bot", fallback: .system("shippingbox")) == .botHead)
        #expect(IconGlyph.resolve(icon: "BOT", fallback: .system("shippingbox")) == .botHead)
    }

    @Test func anAbsentIconTakesTheCallersFallback() {
        #expect(IconGlyph.resolve(icon: nil, fallback: .botHead) == .botHead)
        #expect(IconGlyph.resolve(icon: "", fallback: .botHead) == .botHead)
        #expect(IconGlyph.resolve(icon: "   ", fallback: .botHead) == .botHead)
        #expect(IconGlyph.resolve(icon: nil, fallback: .system("shippingbox")) == .system("shippingbox"))
    }

    @Test func aKnownNameKeepsItsSymbol() {
        #expect(IconGlyph.resolve(icon: "search", fallback: .botHead) == .system("magnifyingglass"))
        #expect(IconGlyph.resolve(icon: "pen", fallback: .botHead) == .system("pencil"))
        // `box` maps to the same symbol as the object-type fallback: a known
        // name must resolve to its symbol, not be mistaken for an unknown one.
        #expect(IconGlyph.resolve(icon: "box", fallback: .botHead) == .system("shippingbox"))
    }

    /// An agent whose declared icon the table does not know gets the agent
    /// fallback — the bot head — not the object-type box the symbol API returns.
    @Test func anUnknownNameFallsBackToTheAgentsHead() {
        #expect(IconGlyph.resolve(icon: "brand-new-icon", fallback: .botHead) == .botHead)
    }

    /// Object types keep the box for anything unknown: the bot change must not
    /// move their fallback.
    @Test func objectTypesKeepTheBoxFallback() {
        #expect(ObjectTypeAppearance.symbol(forLucide: "not-an-icon") == ObjectTypeAppearance.fallbackSymbol)
        #expect(
            IconGlyph.resolve(
                icon: "not-an-icon",
                fallback: .system(ObjectTypeAppearance.fallbackSymbol)
            ) == .system("shippingbox")
        )
    }

    /// `known` is the "does the app have a glyph for this?" query the web-icon
    /// coverage test asks, so it must answer nil — not a fallback — for names it
    /// cannot draw.
    @Test func knownGlyphsAreDistinguishableFromUnknownOnes() {
        #expect(IconGlyph.known(icon: "search") == .system("magnifyingglass"))
        #expect(IconGlyph.known(icon: "bot") == .botHead)
        #expect(IconGlyph.known(icon: nil) == nil)
        #expect(IconGlyph.known(icon: "") == nil)
        #expect(IconGlyph.known(icon: "brand-new-icon") == nil)
    }

    /// The symbol table no longer claims a bot: the head is drawn, not
    /// approximated, so leaving `bot: cpu` behind would be a trap for the next
    /// caller that reads the table directly.
    @Test func theSymbolTableDoesNotClaimTheBot() {
        #expect(ObjectTypeAppearance.symbolIfKnown(forLucide: "bot") == nil)
    }

    /// The tile is the web's size and tint — `size-9`, `bg-primary/10`,
    /// `border-primary/15` — on the mockup's radius and glyph (`.av`: 36pt,
    /// 11pt radius, 19pt glyph; the web's `ui.IconTile` is `rounded-lg` /
    /// `size-4.5`, i.e. 8 and 18).
    @Test func theTileMatchesTheWebRecipe() {
        #expect(AgentTileMetrics.side == 36)
        #expect(abs(AgentTileMetrics.cornerRatio * AgentTileMetrics.side - 11) < 0.001)
        #expect(AgentTileMetrics.fillOpacity == 0.10)
        #expect(AgentTileMetrics.borderOpacity == 0.15)
        #expect(abs(AgentTileMetrics.glyphRatio * AgentTileMetrics.side - 19) < 0.001)
    }

    /// A sub-chat row's tile is the mockup's compact variant, not the row tile
    /// shrunk: `.childrow .av` is 28pt with a 9pt radius and a 15pt glyph, and
    /// the numeral badge is a 13pt pill overhanging by 4pt under a 2pt page
    /// ring.
    @Test func theChildTileIsTheMockupsCompactVariant() {
        #expect(AgentTileMetrics.childSide == 28)
        #expect(abs(AgentTileMetrics.childCornerRatio * AgentTileMetrics.childSide - 9) < 0.001)
        #expect(abs(AgentTileMetrics.childGlyphRatio * AgentTileMetrics.childSide - 15) < 0.001)
        #expect(AgentTileMetrics.badgeMinWidth == 13)
        #expect(AgentTileMetrics.badgeOverhang == 4)
        #expect(AgentTileMetrics.badgeRing == 2)
    }

    /// The style carries the whole geometry, so a caller cannot pair the row
    /// side with the child radius.
    @Test func theTileStylesCarryTheirOwnGeometry() {
        #expect(AgentTileStyle.row.side == AgentTileMetrics.side)
        #expect(AgentTileStyle.row.cornerRatio == AgentTileMetrics.cornerRatio)
        #expect(AgentTileStyle.row.glyphRatio == AgentTileMetrics.glyphRatio)
        #expect(AgentTileStyle.child.side == AgentTileMetrics.childSide)
        #expect(AgentTileStyle.child.cornerRatio == AgentTileMetrics.childCornerRatio)
        #expect(AgentTileStyle.child.glyphRatio == AgentTileMetrics.childGlyphRatio)
    }
}
