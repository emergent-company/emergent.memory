import SwiftUI
#if canImport(UIKit)
    import UIKit
#elseif canImport(AppKit)
    import AppKit
#endif

// Adaptive design-token palette.
//
// Defined as `ShapeStyle where Self == Color` (the same pattern SwiftUI uses
// for `.red`, `.primary`, …) so the tokens resolve both as `Color.fg1` and in
// `ShapeStyle` contexts like `.foregroundStyle(.fg1)` / `.background(.bg2)`.
//
// The foreground ramp (`fg0`…`fg4`) is a real five-step hierarchy and the
// background ramp (`bg1`…`bg3`) a real three-step surface scale, each backed by
// a platform dynamic colour so light and dark mode are both correct.
//
// The shared `Memory` module advertises `macosx` in `SUPPORTED_PLATFORMS`, so
// the token inventory below must compile on every platform in that list. It
// used to sit entirely behind `#if canImport(UIKit)`, which took the macOS
// destination down with `type 'Color' has no member 'fg1'` /
// `type 'ShapeStyle' has no member 'bg1'` (issue #1713, the gap left by #1709).
// The platform split now lives in the two helpers instead: the tokens are one
// unguarded inventory, `adaptive` picks a `UIColor` dynamic provider or an
// `NSColor` appearance provider, and `rgb` builds the fixed steps in sRGB.

/// The platform's native colour class backing the adaptive ramps: `UIColor`
/// where UIKit exists (iOS, iPadOS, visionOS) and `NSColor` on macOS.
#if canImport(UIKit)
    private typealias PlatformColor = UIColor
#elseif canImport(AppKit)
    private typealias PlatformColor = NSColor
#endif

extension ShapeStyle where Self == Color {
    // MARK: - Ramp helpers

    /// A light/dark adaptive color backing the ramps.
    ///
    /// UIKit resolves the pair through a `UIColor` dynamic provider; macOS
    /// resolves the same pair through an `NSColor` appearance provider, so both
    /// platforms track light and dark mode without a separate token set.
    private static func adaptive(light: PlatformColor, dark: PlatformColor) -> Color {
        #if canImport(UIKit)
            return Color(uiColor: UIColor { traits in
                traits.userInterfaceStyle == .dark ? dark : light
            })
        #else
            return Color(nsColor: NSColor(name: nil) { appearance in
                appearance.bestMatch(from: [.aqua, .darkAqua]) == .darkAqua ? dark : light
            })
        #endif
    }

    /// A fixed sRGB colour from 0…1 components — the platform split for the
    /// literal background steps that are not derived from black/white.
    private static func rgb(_ red: CGFloat, _ green: CGFloat, _ blue: CGFloat) -> PlatformColor {
        #if canImport(UIKit)
            return UIColor(red: red, green: green, blue: blue, alpha: 1)
        #else
            return NSColor(srgbRed: red, green: green, blue: blue, alpha: 1)
        #endif
    }

    /// One step of the five-step foreground ramp: a black-on-white step in
    /// light mode and a white-on-black step in dark mode, matched so the
    /// hierarchy reads the same in both.
    private static func labelRamp(_ lightAlpha: CGFloat, _ darkAlpha: CGFloat) -> Color {
        adaptive(
            light: PlatformColor.black.withAlphaComponent(lightAlpha),
            dark: PlatformColor.white.withAlphaComponent(darkAlpha)
        )
    }

    // MARK: Text / foreground

    /// Primary — titles and the strongest text.
    static var fg0: Color {
        labelRamp(1.00, 1.00)
    }

    /// Body copy — primary, one step softer than `fg0`.
    static var fg1: Color {
        labelRamp(0.86, 0.90)
    }

    /// Secondary labels.
    static var fg2: Color {
        labelRamp(0.70, 0.72)
    }

    /// Tertiary / meta captions (timestamps, helper copy).
    static var fg3: Color {
        labelRamp(0.54, 0.56)
    }

    /// Quaternary — disabled / faintest.
    static var fg4: Color {
        labelRamp(0.40, 0.42)
    }

    /// Disabled control foreground. Kept distinct from `fg4` (which is too faint
    /// to read a disabled icon reliably) so disabled states stay legible.
    static var fgDisabled: Color {
        labelRamp(0.45, 0.50)
    }

    static var fgAccent: Color {
        Color.accentColor
    }

    static var fgModerate: Color {
        Color.orange
    }

    static var fgSerious: Color {
        Color.red
    }

    static var fgSuccess: Color {
        Color.green
    }

    // MARK: Backgrounds

    /// Page background.
    static var bg1: Color {
        adaptive(light: .white, dark: .black)
    }

    /// Raised surface — cards, bubbles, fields.
    static var bg2: Color {
        adaptive(
            light: rgb(0.949, 0.949, 0.969), // #F2F2F7
            dark: rgb(0.110, 0.110, 0.118) // #1C1C1E
        )
    }

    /// Inset / tertiary surface — one step past `bg2` in each mode.
    static var bg3: Color {
        adaptive(
            light: rgb(0.898, 0.898, 0.918), // #E5E5EA
            dark: rgb(0.173, 0.173, 0.180) // #2C2C2E
        )
    }

    /// Code surface (fenced blocks and inline spans). A step darker than `bg2`
    /// in light mode and a step lighter in dark mode, so code reads as a surface
    /// on both the page and the bubble backgrounds.
    static var codeBackground: Color {
        adaptive(
            light: rgb(0.851, 0.851, 0.878), // #D9D9E0
            dark: rgb(0.227, 0.227, 0.235) // #3A3A3C
        )
    }

    /// Disabled control fill (e.g. the send button with an empty composer).
    static var bgDisabled: Color {
        adaptive(
            light: rgb(0.820, 0.820, 0.839), // #D1D1D6
            dark: rgb(0.227, 0.227, 0.235) // #3A3A3C
        )
    }

    static var bgAccent: Color {
        Color.accentColor.opacity(0.15)
    }

    static var bgModerate: Color {
        Color.orange.opacity(0.15)
    }

    static var bgSerious: Color {
        Color.red.opacity(0.15)
    }

    static var bgSuccess: Color {
        Color.green.opacity(0.15)
    }

    // MARK: Separators / borders

    static var separator1: Color {
        #if canImport(UIKit)
            return Color(uiColor: .separator)
        #else
            return Color(nsColor: .separatorColor)
        #endif
    }

    static var separator2: Color {
        separator1.opacity(0.5)
    }

    static var separatorAccent: Color {
        Color.accentColor.opacity(0.4)
    }

    static var separatorModerate: Color {
        Color.orange.opacity(0.4)
    }

    static var separatorSerious: Color {
        Color.red.opacity(0.4)
    }

    static var separatorSuccess: Color {
        Color.green.opacity(0.4)
    }
}
