import SwiftUI

/// Shared centered spinner + caption loading state. Replaces the four
/// hand-rolled `SpinnerView`/`Text` loading views across the app.
struct LoadingStateView: View {
    let title: LocalizedStringKey
    /// Caption font. The picker and session detail use `.footnote`; the object
    /// and session browsers use a fixed 13pt caption.
    var font: Font = .footnote
    /// When true the view expands to fill the available height (full-content
    /// loading states); when false it is a minimum-height block with the
    /// spinner vertically centered (the picker's compact loading state).
    var fillsHeight: Bool = true

    var body: some View {
        let maxHeight: CGFloat? = fillsHeight ? CGFloat.infinity : nil
        let minHeight: CGFloat? = fillsHeight ? nil : 32 * .grid
        return VStack(spacing: 3 * .grid) {
            if !fillsHeight {
                Spacer()
            }
            SpinnerView()
            Text(title)
                .font(font)
                .foregroundStyle(.fg3)
            if !fillsHeight {
                Spacer()
            }
        }
        .frame(maxWidth: .infinity)
        .frame(maxHeight: maxHeight)
        .frame(minHeight: minHeight)
    }
}

/// Shared error state: a `ContentUnavailableView` with an optional leading
/// action (the picker's scan-QR) followed by a retry button.
struct ErrorStateView: View {
    let title: LocalizedStringKey
    let description: LocalizedStringKey
    let message: String
    let retryLabel: LocalizedStringKey
    let retry: () -> Void
    var systemImage: String = "wifi.exclamationmark"
    var leadingActionLabel: LocalizedStringKey?
    var leadingActionImage: String?
    var leadingAction: (() -> Void)?

    var body: some View {
        ContentUnavailableView {
            Label(title, systemImage: systemImage)
        } description: {
            VStack(spacing: 1 * .grid) {
                Text(description)
                Text(message)
                    .font(MemoryFont.meta)
                    .foregroundStyle(.fg3)
            }
        } actions: {
            if let leadingAction, let leadingActionLabel {
                Button(action: leadingAction) {
                    HStack(spacing: 1 * .grid) {
                        if let leadingActionImage {
                            Image(systemName: leadingActionImage)
                        }
                        Text(leadingActionLabel)
                    }
                    .font(MemoryFont.labelEmphasis)
                    .foregroundStyle(.fgAccent)
                    .contentShape(Rectangle())
                }
                .buttonStyle(.plain)
                .padding(.top, 2 * .grid)
            }
            Button(action: retry) {
                Text(retryLabel)
                    .font(MemoryFont.labelEmphasis)
                    .foregroundStyle(.fgAccent)
                    .contentShape(Rectangle())
            }
            .buttonStyle(.plain)
            .padding(.top, leadingAction == nil ? 2 * .grid : 1 * .grid)
        }
    }
}

/// Shared read-only empty state.
///
/// The optional action turns it into a call to action (the first-run
/// connect-a-project prompt), so an empty screen is never a dead end.
struct EmptyStateView: View {
    let title: LocalizedStringKey
    let description: LocalizedStringKey
    let systemImage: String
    /// Optional secondary message (the session detail's soft-failure text).
    var message: String?
    /// Optional extra top padding (the picker's empty state).
    var topPadding: CGFloat = 0
    /// Optional call-to-action button under the description.
    var actionLabel: LocalizedStringKey?
    var actionImage: String?
    var action: (() -> Void)?

    var body: some View {
        ContentUnavailableView {
            Label(title, systemImage: systemImage)
        } description: {
            VStack(spacing: 1 * .grid) {
                Text(description)
                if let message {
                    Text(message)
                        .font(MemoryFont.meta)
                        .foregroundStyle(.fg3)
                }
            }
        } actions: {
            if let action, let actionLabel {
                Button(action: action) {
                    HStack(spacing: 1 * .grid) {
                        if let actionImage {
                            Image(systemName: actionImage)
                        }
                        Text(actionLabel)
                    }
                    .font(MemoryFont.labelEmphasis)
                    .foregroundStyle(.fgAccent)
                    .contentShape(Rectangle())
                }
                .buttonStyle(.plain)
                .padding(.top, 2 * .grid)
            }
        }
        .padding(.top, topPadding)
    }
}

/// First-run empty state: the app's onboarding screen (no project connected).
///
/// Drawn to the mockup's `.tx.center` state rather than the stock
/// `ContentUnavailableView` (`EmptyStateView`, which serves the read-only empty
/// states): a 72pt circular chip — a raised surface with a hairline border
/// around a brass glyph — then a 17/600 title, a 12.5px muted description
/// (max-width 262), and the accent-label action.
struct OnboardingEmptyStateView: View {
    /// Opens the setup-QR scanner.
    let onScan: () -> Void

    var body: some View {
        VStack(spacing: 3 * .grid) {
            Spacer(minLength: 0)
            Image(systemName: "qrcode.viewfinder")
                .font(.system(size: 30))
                .foregroundStyle(.fgAccent)
                .frame(width: 72, height: 72)
                .background(.bg2, in: Circle())
                .overlay(Circle().stroke(.separator1.opacity(0.4), lineWidth: 1)) // `--border-hair`
                .accessibilityHidden(true)
            VStack(spacing: 1.5 * .grid) {
                Text("projects.onboarding.title")
                    .font(.system(.body, weight: .semibold)) // 17 / 600
                    .foregroundStyle(.fg0)
                Text("projects.onboarding.description")
                    .font(.footnote) // 12.5px
                    .foregroundStyle(.fg3)
                    .multilineTextAlignment(.center)
                    .frame(maxWidth: 262)
            }
            Button(action: onScan) {
                HStack(spacing: 1.5 * .grid) {
                    Image(systemName: "qrcode.viewfinder")
                        .font(.system(size: 17))
                    Text("projects.onboarding.action")
                }
                .font(MemoryFont.labelEmphasis)
                .foregroundStyle(.fgAccent)
                .contentShape(Rectangle())
            }
            .buttonStyle(.plain)
            Spacer(minLength: 0)
        }
        .padding(.horizontal, 26)
        .padding(.bottom, 4 * .grid)
        .frame(maxWidth: .infinity, maxHeight: .infinity)
    }
}
