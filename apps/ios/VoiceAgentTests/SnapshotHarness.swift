@testable import Memory
import SwiftUI
import UIKit

/// Capture errors surfaced by the renderer and the capture test.
enum SnapshotError: Error {
    case renderFailed
    case pngEncodingFailed
}

/// Fixed capture metrics shared by the phone frame and the renderer.
///
/// The logical size is the iPhone Pro point size (402×874), which at the 3×
/// capture scale is the 1206×2622 the existing `simctl io booted screenshot`
/// PNGs already ship — so a SwiftUI-rendered frame drops in next to those
/// shots without resizing.
enum SnapshotMetrics {
    static let size = CGSize(width: 402, height: 874)
    static let scale: CGFloat = 3
    static let statusBarHeight: CGFloat = 54
    static let homeIndicatorHeight: CGFloat = 21
}

/// A phone canvas for snapshot capture: a status bar, the app content, and a
/// home indicator. The status bar is drawn (a fixed `9:41`) rather than left to
/// the system, so a rendered frame is deterministic and follows the mockup
/// drawings' convention instead of the simulator's live clock.
struct SnapshotPhoneFrame: View {
    let content: AnyView

    var body: some View {
        VStack(spacing: 0) {
            statusBar
                .frame(width: SnapshotMetrics.size.width, height: SnapshotMetrics.statusBarHeight)
            content
                .frame(
                    width: SnapshotMetrics.size.width,
                    height: SnapshotMetrics.size.height
                        - SnapshotMetrics.statusBarHeight
                        - SnapshotMetrics.homeIndicatorHeight
                )
            homeIndicator
                .frame(width: SnapshotMetrics.size.width, height: SnapshotMetrics.homeIndicatorHeight)
        }
        .frame(width: SnapshotMetrics.size.width, height: SnapshotMetrics.size.height)
        .background(.bg1)
    }

    private var statusBar: some View {
        HStack {
            Text("9:41")
                .font(.system(size: 15, weight: .semibold))
            Spacer()
            Text("5G")
                .font(.system(size: 15, weight: .semibold))
            Image(systemName: "battery.100")
                .font(.system(size: 15, weight: .semibold))
        }
        .foregroundStyle(.fg0)
        .padding(.horizontal, 30)
        .frame(height: SnapshotMetrics.statusBarHeight)
        .background(.bg1)
    }

    private var homeIndicator: some View {
        Capsule()
            .fill(.fg0)
            .frame(width: 134, height: 5)
            .padding(.bottom, 8)
            .frame(maxHeight: .infinity, alignment: .bottom)
    }
}

/// Renders a SwiftUI view into a `UIImage` at the phone's logical size and the
/// capture scale, with the colour scheme fixed so the adaptive brand tokens
/// resolve to the same palette in a test host as they do on the phone.
enum SnapshotRenderer {
    @MainActor
    static func render(
        _ content: some View,
        colorScheme: ColorScheme
    ) throws -> UIImage {
        let frame = SnapshotPhoneFrame(content: AnyView(content))
            .environment(\.colorScheme, colorScheme)
        let renderer = ImageRenderer(content: frame)
        renderer.scale = SnapshotMetrics.scale
        renderer.proposedSize = ProposedViewSize(SnapshotMetrics.size)
        guard let image = renderer.uiImage else {
            throw SnapshotError.renderFailed
        }
        return image
    }
}
