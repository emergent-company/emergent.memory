import SwiftUI

// Adaptive design-token palette, backed by the generated `MemoryBrand` tokens.
//
// Defined as `ShapeStyle where Self == Color` (the same pattern SwiftUI uses
// for `.red`, `.primary`, …) so the tokens resolve both as `Color.fg1` and in
// `ShapeStyle` contexts like `.foregroundStyle(.fg1)` / `.background(.bg2)`.
//
// Every brand value lives in `DesignSystem/MemoryBrand.swift` (generated from
// `design-system/tokens/memory.tokens.json`); this file only maps the app's
// semantic surface names onto those roles. Nothing here types a colour: the
// foreground ramp (`fg0`…`fg4`) is the brand's content/muted ladder, the
// background ramp (`bg1`…`bg3`) the brand's surface scale, and the accent is
// the brand's brass `interactive.primary` instead of the old system blue.
//
// `MemoryBrand.Palette` resolves light/dark through the platform colour class
// (a `UIColor` dynamic provider on iOS, an `NSColor` appearance provider on
// macOS), so the whole palette adapts on every platform the shared `Memory`
// module advertises — the shape the #1713 regression guarded.

extension ShapeStyle where Self == Color {
    // MARK: Text / foreground

    /// Primary — titles and the strongest text.
    static var fg0: Color {
        MemoryBrand.Palette.contentStrong
    }

    /// Body copy — primary, one step softer than `fg0`.
    static var fg1: Color {
        MemoryBrand.Palette.contentBody
    }

    /// Secondary labels — the brand's `muted-strong` step.
    static var fg2: Color {
        MemoryBrand.Palette.contentBody.opacity(0.79)
    }

    /// Tertiary / meta captions (timestamps, helper copy) — `muted`.
    static var fg3: Color {
        MemoryBrand.Palette.contentBody.opacity(0.62)
    }

    /// Quaternary — disabled / faintest — `muted-faint`.
    static var fg4: Color {
        MemoryBrand.Palette.contentBody.opacity(0.42)
    }

    /// Disabled control foreground. Kept distinct from `fg4` (which is too faint
    /// to read a disabled icon reliably) so disabled states stay legible.
    static var fgDisabled: Color {
        MemoryBrand.Palette.contentBody.opacity(0.5)
    }

    /// The app accent: the brand's brass `interactive.primary`.
    static var fgAccent: Color {
        MemoryBrand.Palette.interactivePrimary
    }

    /// Ink on a filled accent control (buttons, badges): the brand's
    /// `interactive.onPrimary`, dark ink in dark mode, light ink in light mode.
    static var fgOnPrimary: Color {
        MemoryBrand.Palette.interactiveOnPrimary
    }

    static var fgModerate: Color {
        MemoryBrand.Palette.statusWarning
    }

    static var fgSerious: Color {
        MemoryBrand.Palette.statusError
    }

    static var fgSuccess: Color {
        MemoryBrand.Palette.statusSuccess
    }

    static var fgInfo: Color {
        MemoryBrand.Palette.statusInfo
    }

    // MARK: Backgrounds

    /// Page background.
    static var bg1: Color {
        MemoryBrand.Palette.surfacePage
    }

    /// Raised surface — cards, bubbles, fields.
    static var bg2: Color {
        MemoryBrand.Palette.surfaceBase
    }

    /// Inset / recessed surface — one step past `bg2` (wells, toasts).
    static var bg3: Color {
        MemoryBrand.Palette.surfaceDeep
    }

    /// Code surface (fenced blocks and inline spans). The mockup draws these as
    /// the recessed well, which is the brand's `surface.deep`.
    static var codeBackground: Color {
        MemoryBrand.Palette.surfaceDeep
    }

    /// Disabled control fill (e.g. the send button with an empty composer).
    static var bgDisabled: Color {
        MemoryBrand.Palette.surfaceRaised
    }

    static var bgAccent: Color {
        MemoryBrand.Palette.interactivePrimary.opacity(0.15)
    }

    static var bgModerate: Color {
        MemoryBrand.Palette.statusWarning.opacity(0.15)
    }

    static var bgSerious: Color {
        MemoryBrand.Palette.statusError.opacity(0.15)
    }

    static var bgSuccess: Color {
        MemoryBrand.Palette.statusSuccess.opacity(0.15)
    }

    // MARK: Separators / borders

    static var separator1: Color {
        MemoryBrand.Palette.borderLine
    }

    static var separator2: Color {
        MemoryBrand.Palette.borderLine.opacity(0.5)
    }

    static var separatorAccent: Color {
        MemoryBrand.Palette.interactivePrimary.opacity(0.4)
    }

    static var separatorModerate: Color {
        MemoryBrand.Palette.statusWarning.opacity(0.4)
    }

    static var separatorSerious: Color {
        MemoryBrand.Palette.statusError.opacity(0.4)
    }

    static var separatorSuccess: Color {
        MemoryBrand.Palette.statusSuccess.opacity(0.4)
    }
}
