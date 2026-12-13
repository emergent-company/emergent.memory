import SwiftUI

/// Semantic type ramp for the app's primary surfaces.
///
/// Each role maps to the system text style whose size and weight match the
/// mockup's point scale (`mockups/app-flows/src/app.css`), so the ramp scales
/// with Dynamic Type and the accessibility text-size behaviour the app relies
/// on is preserved. A few mockup sizes have no exact text-style match (21px →
/// title3 20, 14px → subheadline 15, 10.5px → caption2 11) and land a point
/// off rather than dropping the scaling. Prefer these over
/// `.font(.system(size:))`; the remaining fixed-size call sites are a known
/// migration backlog (see the P0 UI pass).
enum MemoryFont {
    /// Screen / page title in pushed-detail chrome — `.headtxt .h` (21 / 700);
    /// title3's 20pt is the nearest scaling style.
    static let screenTitle: Font = .system(.title3, weight: .bold)
    /// Chat bubble and session-timeline turn body copy — `.ub`/`.ab`/`.ai .md`
    /// (15 / 400).
    static let conversationBody: Font = .subheadline
    /// Card and row headers (tool names, question prompts, settings rows) —
    /// `.acard .hd .t` / `.setrow .n` (14 / 600); subheadline's 15pt is the
    /// nearest scaling style.
    static let cardHeader: Font = .system(.subheadline, weight: .semibold)
    /// Secondary descriptive copy under a header — `.a2v`/`.sugrow` (13 / 400).
    static let bodySmall: Font = .footnote
    /// Small label / chip (option rows, suggested-prompt chips) — (13 / 500).
    static let label: Font = .system(.footnote, weight: .medium)
    /// Emphasised small label (action buttons, outcome labels) — `.dbtn`
    /// (13 / 600).
    static let labelEmphasis: Font = .system(.footnote, weight: .semibold)
    /// A nested sub-chat row's title — `chats.html`'s child row sets the
    /// parent row's title to 13.5px; footnote's 13pt is the nearest scaling
    /// style.
    static let rowChildTitle: Font = .system(.footnote, weight: .semibold)
    /// Secondary meta / caption text (timestamps, helper copy) — `.row .time`
    /// (10.5 / 400); caption2's 11pt is the nearest scaling style.
    static let meta: Font = .caption2
    /// Emphasised meta (outcome labels, thinking header, the uppercase eyebrow
    /// section labels) — (10.5 / 600).
    static let metaEmphasis: Font = .system(.caption2, weight: .semibold)
    /// Monospaced meta (room ids, argument dumps, thinking text) — `.trd span`
    /// (11 / 400 mono).
    static let metaMono: Font = .system(.caption2, design: .monospaced)
    /// Uppercased prominent-button label — `.startcta` (15 / 600 mono).
    static let buttonLabel: Font = .system(.subheadline, design: .monospaced, weight: .semibold)
}

/// The two speakers in a conversation, shared by the live chat (`ChatView`) and
/// the session timeline (`SessionDetailView.TurnBubble`) so both surfaces use
/// the same alignment, fill, and role label.
enum ConversationRole {
    case user
    case assistant

    var isUser: Bool {
        self == .user
    }

    /// Logical horizontal alignment for this speaker's content. `leading` and
    /// `trailing` are layout-direction relative, so bubbles mirror under RTL.
    var horizontalAlignment: HorizontalAlignment {
        isUser ? .trailing : .leading
    }

    /// Logical frame alignment for this speaker's content (same mirroring).
    var frameAlignment: Alignment {
        isUser ? .trailing : .leading
    }

    /// Localization key for the role label. Reuses the session-detail keys so
    /// the label is already translated ("You" / "Agent").
    var labelKey: LocalizedStringKey {
        switch self {
        case .user: "sessions.detail.user"
        case .assistant: "sessions.detail.assistant"
        }
    }

    /// Bubble fill. The user tints with the accent; the assistant uses the
    /// raised card background so it reads clearly against the page background
    /// (`.bg1`) in both light and dark mode.
    var bubbleFill: Color {
        isUser ? .bgAccent : .bg2
    }

    /// Bubble boundary. The user bubble carries an accent border so its
    /// 15%-accent fill still reads as prominent against the black page in dark
    /// mode; the assistant bubble keeps a subtle separator hairline so its
    /// `bg2` fill is legible as a surface in both modes.
    var bubbleBorder: Color {
        isUser ? .separatorAccent : .separator1.opacity(0.5)
    }
}

/// Rounded bubble background shared by the chat bubbles and the activity
/// surfaces: the role fill plus its boundary, so every bubble reads as a
/// surface against `bg1` in both light and dark mode.
struct BubbleBackground: ViewModifier {
    let role: ConversationRole
    let cornerRadius: CGFloat

    func body(content: Content) -> some View {
        content.background(
            RoundedRectangle(cornerRadius: cornerRadius)
                .fill(role.bubbleFill)
                .overlay(
                    RoundedRectangle(cornerRadius: cornerRadius)
                        .stroke(role.bubbleBorder, lineWidth: 1)
                )
        )
    }
}

extension View {
    func bubbleBackground(_ role: ConversationRole, cornerRadius: CGFloat = .cornerRadiusMedium) -> some View {
        modifier(BubbleBackground(role: role, cornerRadius: cornerRadius))
    }
}

extension CGFloat {
    /// The grid spacing used as a design unit — the brand's 4pt base (`Space.s1`),
    /// so every `N * .grid` spacing in the app follows the brand scale.
    static let grid: Self = MemoryBrand.Space.s1

    #if os(visionOS)
        /// The corner radius for the platform-specific UI elements.
        static let cornerRadiusPerPlatform: Self = 11.5 * grid
    #else
        /// The corner radius for the platform-specific UI elements.
        static let cornerRadiusPerPlatform: Self = MemoryBrand.Radius.box
    #endif

    /// The corner radius for the small UI elements (cards, chips, buttons).
    static let cornerRadiusSmall: Self = MemoryBrand.Radius.box

    /// The corner radius for the medium UI elements (bubbles, tool cards).
    static let cornerRadiusMedium: Self = MemoryBrand.Radius.selector

    /// The corner radius for the large UI elements (the composer). The mockup's
    /// `.box` is a `selector`-radius surface, so the composer matches.
    static let cornerRadiusLarge: Self = MemoryBrand.Radius.selector
}

struct ProminentButtonStyle: ButtonStyle {
    func makeBody(configuration: Configuration) -> some View {
        configuration.label
            .textCase(.uppercase)
            .font(MemoryFont.buttonLabel)
            .tracking(0.3) // `.startcta`/`.dbtn` letter-spacing +0.02em
            .foregroundStyle(.fgOnPrimary)
            .background(.fgAccent.opacity(configuration.isPressed ? 0.75 : 1))
            .cornerRadius(.cornerRadiusSmall)
    }
}

struct RoundButtonStyle: ButtonStyle {
    @Environment(\.isEnabled) var isEnabled

    func makeBody(configuration: Configuration) -> some View {
        configuration.label
            .font(.system(.caption, weight: .semibold))
            .foregroundStyle(isEnabled ? .fgOnPrimary : .fgDisabled)
            .background(isEnabled ? .fgAccent.opacity(configuration.isPressed ? 0.75 : 1) : .bgDisabled)
            .clipShape(Circle())
            // Expand the hit target to 44pt without growing the 32pt circle.
            .frame(minWidth: 44, minHeight: 44)
            .contentShape(Rectangle())
    }
}

struct ControlBarButtonStyle: ButtonStyle {
    @Environment(\.isEnabled) var isEnabled

    var isToggled: Bool = false
    let foregroundColor: Color
    let backgroundColor: Color
    let borderColor: Color
    /// Always fill the chip with `backgroundColor` (and hint its edge with
    /// `borderColor`). Used for the destructive hang-up control, which is not a
    /// toggle.
    var isDestructive: Bool = false

    func makeBody(configuration: Configuration) -> some View {
        configuration.label
            .font(.body.weight(.medium))
            .foregroundStyle(isEnabled ? foregroundColor.opacity(configuration.isPressed ? 0.75 : 1) : .fgDisabled)
            .background(
                RoundedRectangle(cornerRadius: .cornerRadiusPerPlatform)
                    .fill(isToggled || isDestructive ? backgroundColor : .clear)
                    .overlay(
                        RoundedRectangle(cornerRadius: .cornerRadiusPerPlatform)
                            .strokeBorder(isDestructive ? borderColor : .clear, lineWidth: 1)
                    )
            )
    }
}

struct BlurredTop: ViewModifier {
    func body(content: Content) -> some View {
        content.mask(
            LinearGradient(
                gradient: Gradient(colors: [.clear, .black, .black]),
                startPoint: .top,
                endPoint: .init(x: 0.5, y: 0.2)
            )
        )
    }
}

struct Shimmering: ViewModifier {
    @Environment(\.accessibilityReduceMotion) private var reduceMotion
    @State private var isShimmering = false

    func body(content: Content) -> some View {
        if reduceMotion {
            // No sweeping highlight when Reduce Motion is on: show the content
            // as-is rather than a continuously moving mask.
            content
        } else {
            content
                .mask(
                    LinearGradient(
                        colors: [
                            .black.opacity(0.4),
                            .black,
                            .black,
                            .black.opacity(0.4),
                        ],
                        startPoint: isShimmering ? UnitPoint(x: 1, y: 0) : UnitPoint(x: -1, y: 0),
                        endPoint: isShimmering ? UnitPoint(x: 2, y: 0) : UnitPoint(x: 0, y: 0)
                    )
                    .animation(.linear(duration: 2).repeatForever(autoreverses: false), value: isShimmering)
                )
                .onAppear {
                    isShimmering = true
                }
        }
    }
}

extension View {
    func blurredTop() -> some View {
        modifier(BlurredTop())
    }

    func shimmering() -> some View {
        modifier(Shimmering())
    }
}
