import SwiftUI

/// How an icon value resolves to something drawable.
///
/// The app renders gateway icon names (Lucide and Tabler) as SF Symbols, which
/// works for most names and fails for one that matters: the web draws
/// `lucide:bot` as a robot head, and SF Symbols has no robot — the nearest
/// entry, `cpu`, is a chip with pins. The bots rendered as chips on the phone
/// while the web drew heads, so the bot is drawn here instead of substituted,
/// with the web's own geometry.
enum IconGlyph: Equatable {
    /// The Lucide bot head, drawn rather than approximated.
    case botHead
    /// An SF Symbol, for a name the mapping table knows.
    case system(String)

    /// The glyph a name draws, or `nil` when the app does not know it (an empty
    /// or absent value, or a name outside the table) — the caller decides what
    /// "no icon" looks like: an agent's is the bot head, an object type's box.
    ///
    /// The family prefix and letter case are ignored, as in the symbol table.
    /// `bot` maps to the drawn head; it is deliberately *not* in the SF Symbols
    /// table, because no symbol is a robot and `cpu` was the wrong mark.
    static func known(icon: String?) -> IconGlyph? {
        let bare = ObjectTypeAppearance.normalizedIconName(icon ?? "")
        guard !bare.isEmpty else { return nil }
        if bare == "bot" {
            return .botHead
        }
        guard let symbol = ObjectTypeAppearance.symbolIfKnown(forLucide: bare) else { return nil }
        return .system(symbol)
    }

    /// ``known(icon:)``, or `fallback` when the app has no glyph for the name.
    static func resolve(icon: String?, fallback: IconGlyph) -> IconGlyph {
        known(icon: icon) ?? fallback
    }
}

/// The Lucide `bot` glyph on a 24-unit grid, stroke 2, round caps and joins —
/// the same path the web loads for `lucide:bot`:
/// `M12 8V4H8`, head `4,8 16×12 r2`, ears `M2 14h2 M20 14h2`, eyes
/// `M9 13v2 M15 13v2`.
///
/// Returned as a filled stroke-expanded path so it can be tinted like any
/// other glyph (`.fill(tint)`), and scaled to whatever box the caller gives it.
///
/// `nonisolated`: the target defaults to main-actor isolation, and a `Shape`
/// conformance cannot be main-actor isolated — its witness must be callable
/// from wherever SwiftUI rasterises it.
nonisolated struct BotHead: Shape {
    func path(in rect: CGRect) -> Path {
        let scale = min(rect.width, rect.height) / Self.grid
        let originX = rect.midX - Self.grid / 2 * scale
        let originY = rect.midY - Self.grid / 2 * scale

        var path = Path()
        path.addRoundedRect(
            in: CGRect(x: 4, y: 8, width: 16, height: 12),
            cornerSize: CGSize(width: 2, height: 2)
        )
        // Antenna: up out of the head, then the hook to the left.
        path.move(to: CGPoint(x: 12, y: 8))
        path.addLine(to: CGPoint(x: 12, y: 4))
        path.addLine(to: CGPoint(x: 8, y: 4))
        // Ears.
        path.move(to: CGPoint(x: 2, y: 14))
        path.addLine(to: CGPoint(x: 4, y: 14))
        path.move(to: CGPoint(x: 20, y: 14))
        path.addLine(to: CGPoint(x: 22, y: 14))
        // Eyes.
        path.move(to: CGPoint(x: 9, y: 13))
        path.addLine(to: CGPoint(x: 9, y: 15))
        path.move(to: CGPoint(x: 15, y: 13))
        path.addLine(to: CGPoint(x: 15, y: 15))

        let stroked = path.strokedPath(StrokeStyle(
            lineWidth: Self.stroke,
            lineCap: .round,
            lineJoin: .round
        ))
        let transform = CGAffineTransform(scaleX: scale, y: scale)
            .concatenating(CGAffineTransform(translationX: originX, y: originY))
        return stroked.applying(transform)
    }

    /// The icon's view box and stroke width, in its own units.
    static let grid: CGFloat = 24
    static let stroke: CGFloat = 2
}

/// One glyph in a fixed box, tinted: the drawn bot head or an SF Symbol.
///
/// The box is a point size rather than a font size so the two kinds of glyph
/// line up: an agent tile draws both on the same 19pt square, and the tile's
/// own size (and with it this box) scales with Dynamic Type at the call site.
///
/// A symbol's font size is the box itself: a Lucide glyph inked across the
/// middle 20 of its 24-unit box covers 0.83 of it, and an SF Symbol at font
/// size *n* inks about 0.8 *n*, so equal numbers give equal optical size. This
/// is also the proportion the object cards already had (`.title3`, 20pt, in a
/// 44pt tile).
struct IconGlyphView: View {
    let glyph: IconGlyph
    var tint: Color = .fgAccent
    var box: CGFloat = 20

    var body: some View {
        switch glyph {
        case .botHead:
            BotHead()
                .fill(tint)
                .frame(width: box, height: box)
                .accessibilityHidden(true)
        case let .system(name):
            Image(systemName: name)
                .font(.system(size: box, weight: .medium))
                .foregroundStyle(tint)
                .frame(width: box, height: box)
                .accessibilityHidden(true)
        }
    }
}
