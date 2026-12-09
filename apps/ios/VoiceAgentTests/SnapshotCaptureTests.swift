@testable import Memory
import SwiftUI
import Testing
import UIKit

/// Captures the snapshot catalogue into PNGs under the app's data container.
///
/// The render is deterministic and cheap, so this runs as part of the normal
/// `ios-test` suite (each entry self-checks that dark mode resolved), while a
/// dedicated `ios-snapshots.yml` workflow copies the written PNGs off the
/// simulator and uploads them as an artifact.
struct SnapshotCaptureTests {
    /// The catalogue is addressed by `id` everywhere (the mockups, the review
    /// sheet, the diff baselines), so a duplicate or a mismatched
    /// screen/state/file name would silently overwrite a frame or point a
    /// reviewer at the wrong screen. `captureCatalog` would still pass, so this
    /// checks the addressing itself.
    @MainActor
    @Test func catalogueIdsAreUniqueAndAddressable() {
        let entries = snapshotCatalog()
        let ids = entries.map(\.id)

        #expect(Set(ids).count == ids.count, "duplicate catalogue ids: \(ids)")
        for entry in entries {
            #expect(entry.id == "\(entry.screen)/\(entry.state)", "id \(entry.id) disagrees with its screen/state")
            #expect(entry.fileName == "\(entry.screen)-\(entry.state)-dark.png")
        }
        // The frames a review leans on. Renaming one of these is fine; dropping
        // it silently is not.
        for id in ["chat/turn-ended", "chat/empty", "chat/failure", "sessions/rows", "agents/rows"] {
            #expect(ids.contains(id), "catalogue lost \(id)")
        }
    }

    @MainActor
    @Test func captureCatalog() throws {
        let entries = snapshotCatalog()
        let outDir = URL(fileURLWithPath: NSHomeDirectory())
            .appendingPathComponent("snapshots", isDirectory: true)
        try FileManager.default.createDirectory(at: outDir, withIntermediateDirectories: true)

        for entry in entries {
            let image = try SnapshotRenderer.render(entry.build(), colorScheme: entry.colorScheme)
            // Printed before the assertion so a failure is diagnosable from the
            // xcodebuild stdout alone (Swift Testing records the assertion
            // detail to the .xcresult, which the workflow log does not carry).
            let stats = brightnessStats(image)
            print("SNAPSHOT \(entry.id) \(Int(image.size.width))x\(Int(image.size.height)) avg=\(Int(stats.average)) min=\(Int(stats.minimum)) max=\(Int(stats.maximum))")
            #expect(stats.average < 80, "\(entry.id) rendered light (avg \(stats.average)) — dark mode did not resolve")
            // A correct dark render has bright text (fg0) over the dark page, so
            // the frame must contain both a dark floor and a light pixel. This
            // catches a blank/black frame that `drawHierarchy` can return when a
            // view is rasterised before it has drawn, which the avg check alone
            // would wrongly accept as "dark".
            #expect(stats.maximum > 120, "\(entry.id) has no light pixels (max \(stats.maximum)) — frame is blank or unrendered")
            guard let data = image.pngData() else {
                throw SnapshotError.pngEncodingFailed
            }
            let url = outDir.appendingPathComponent(entry.fileName)
            try data.write(to: url)
            print("SNAPSHOT wrote \(url.path)")
        }
    }

    /// Min/mean/max of the RGB channels over a pixel stride. The dark `bg1`
    /// page averages well under 80 while its `fg0` text pushes the max well
    /// over 120; a light-mode render averages ~245, and a blank frame has no
    /// light pixels at all.
    private struct BrightnessStats {
        let minimum: Double
        let maximum: Double
        let average: Double
    }

    private func brightnessStats(_ image: UIImage) -> BrightnessStats {
        guard let bitmap = image.cgImage,
              let data = bitmap.dataProvider?.data,
              let ptr = CFDataGetBytePtr(data) else { return BrightnessStats(minimum: 255, maximum: 255, average: 255) }
        let bpp = bitmap.bitsPerPixel / 8
        let bytesPerRow = bitmap.bytesPerRow
        var total: UInt64 = 0
        var count: UInt64 = 0
        var lowest = 255
        var highest = 0
        for row in stride(from: 0, to: bitmap.height, by: 16) {
            for column in stride(from: 0, to: bitmap.width, by: 16) {
                let offset = row * bytesPerRow + column * bpp
                let red = Int(ptr[offset])
                let green = Int(ptr[offset + 1])
                let blue = Int(ptr[offset + 2])
                let value = (red + green + blue) / 3
                lowest = min(lowest, value)
                highest = max(highest, value)
                total += UInt64(red) + UInt64(green) + UInt64(blue)
                count += 3
            }
        }
        guard count > 0 else { return BrightnessStats(minimum: 255, maximum: 255, average: 255) }
        return BrightnessStats(
            minimum: Double(lowest),
            maximum: Double(highest),
            average: Double(total) / Double(count)
        )
    }
}
