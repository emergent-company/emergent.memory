@testable import Memory
import SwiftUI
import Testing
import UIKit

/// The golden comparison's own rules: naming, tolerance, a size change, and the
/// diff artifact. Everything here renders a synthetic frame, so it needs no
/// committed baseline and no simulator state.
@MainActor
struct SnapshotGoldenTests {
    @Test func goldenFileNameCarriesTheDeviceKey() {
        let entry = SnapshotEntry(
            id: "chat/empty",
            screen: "chat",
            state: "empty",
            colorScheme: .dark,
            build: { AnyView(EmptyView()) }
        )
        #expect(entry.goldenFileName(deviceKey: "iPhone-17-Pro-iOS-27.2") == "chat-empty-dark@iPhone-17-Pro-iOS-27.2.png")
        #expect(entry.inScheme(.light).goldenFileName(deviceKey: "iPhone-17-Pro-iOS-27.2") == "chat-empty-light@iPhone-17-Pro-iOS-27.2.png")
    }

    @Test func deviceKeyIsFileNameSafe() {
        let key = SnapshotGolden.deviceKey(deviceName: "iPhone 17 Pro", systemVersion: "27.2 Beta")
        #expect(key == "iPhone-17-Pro-iOS-27.2-Beta")
        #expect(!key.contains(" "))
        #expect(!key.contains("/"))
    }

    @Test func aParallelTestingCloneMapsToTheBaseDevice() {
        #expect(SnapshotGolden.withoutClonePrefix("Clone 1 of iPhone 17 Pro") == "iPhone 17 Pro")
        #expect(SnapshotGolden.withoutClonePrefix("Clone 12 of iPhone 17 Pro") == "iPhone 17 Pro")
        #expect(SnapshotGolden.withoutClonePrefix("iPhone 17 Pro") == "iPhone 17 Pro")
    }

    @Test func identicalFramesMatch() {
        let comparison = SnapshotGolden.compare(actual: frame(.black), golden: frame(.black))
        #expect(comparison.passed, "\(comparison.message)")
        #expect(comparison.diff == nil)
    }

    @Test func aChangedColourFailsAndProducesARedDiff() throws {
        let comparison = SnapshotGolden.compare(actual: frame(.white), golden: frame(.black))
        #expect(!comparison.passed)
        #expect(comparison.message.contains("pixels differ"), "\(comparison.message)")

        let diff = try #require(comparison.diff)
        let pixels = try #require(SnapshotFramebuffer(image: diff))
        #expect(pixels.pixels[0] > 200, "differing pixel is not red")
        #expect(pixels.pixels[1] < 60, "differing pixel is not red")
    }

    @Test func aFrameSizeChangeFails() {
        let comparison = SnapshotGolden.compare(
            actual: frame(.black, width: 8, height: 8),
            golden: frame(.black, width: 4, height: 4)
        )
        #expect(!comparison.passed)
        #expect(comparison.message.contains("frame size changed"), "\(comparison.message)")
    }

    @Test func aColourDifferenceUnderTheChannelToleranceMatches() {
        let tolerance = SnapshotTolerance(channel: 40, differingPixels: 0)
        let comparison = SnapshotGolden.compare(
            actual: frame(.white),
            golden: frame(grey: 0.85),
            tolerance: tolerance
        )
        #expect(comparison.passed, "\(comparison.message)")
    }

    private func frame(_ color: UIColor, width: Int = 8, height: Int = 8) -> UIImage {
        let format = UIGraphicsImageRendererFormat()
        format.scale = 1
        format.opaque = true
        return UIGraphicsImageRenderer(size: CGSize(width: width, height: height), format: format)
            .image { context in
                context.cgContext.setFillColor(color.cgColor)
                context.cgContext.fill(CGRect(x: 0, y: 0, width: width, height: height))
            }
    }

    private func frame(grey: CGFloat, width: Int = 8, height: Int = 8) -> UIImage {
        frame(UIColor(white: grey, alpha: 1), width: width, height: height)
    }
}
