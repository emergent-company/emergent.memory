@testable import Memory
import SwiftUI
import Testing
import UIKit

/// Regression coverage for #1284: the setup-QR scanner draws its chrome over a
/// live camera feed, so it must present the dark palette whatever the device
/// appearance. On a light device it inherited light mode, so the status bar,
/// the home indicator and the close glyph all drew dark over the feed.
@MainActor
struct MemoryQRScannerChromeTests {
    /// A modern phone width, so the close control is hosted with room to spare.
    private let probeWidth: CGFloat = 200

    /// The presentation scheme is fixed rather than inherited from the device;
    /// returning to the device scheme is exactly what made the chrome
    /// disappear into the feed on a light device.
    @Test func scannerChromeIsDarkOnEveryDevice() {
        #expect(MemoryQRScannerView.chromeColorScheme == .dark)
    }

    /// The close control is drawn over the feed rather than in a bar, but it
    /// still keeps a full 44pt hit target at default and accessibility text
    /// sizes (the scrim, not the glyph, carries the target).
    @Test func closeControlKeepsItsHitTarget() {
        for size in [DynamicTypeSize.large, .accessibility5] {
            let host = UIHostingController(
                rootView: MemoryQRScannerView().closeButton()
                    .preferredColorScheme(MemoryQRScannerView.chromeColorScheme)
                    .environment(\.dynamicTypeSize, size)
            )
            _ = host.view
            let fitted = host.sizeThatFits(in: CGSize(width: probeWidth, height: .greatestFiniteMagnitude))
            #expect(fitted.width >= 44, "close control width at \(size)")
            #expect(fitted.height >= 44, "close control height at \(size)")
        }
    }
}
