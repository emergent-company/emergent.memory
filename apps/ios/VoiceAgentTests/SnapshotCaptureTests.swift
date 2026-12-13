@testable import Memory
import SwiftUI
import Testing
import UIKit

/// Captures the snapshot catalogue into PNGs under the app's data container,
/// and compares every frame with its committed golden.
///
/// The render is deterministic and cheap, so both halves run as part of the
/// normal `ios-test` suite (each entry self-checks that dark mode resolved and
/// that the frame still matches its baseline), while a dedicated
/// `ios-snapshots.yml` workflow copies the written PNGs — and any failure
/// diffs — off the simulator and uploads them as artifacts.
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
        // Both schemes are captured, so a state owns two files; those must not
        // collide either, or the light frame silently overwrites the dark one.
        let files = snapshotCatalogAllSchemes().map(\.fileName)
        #expect(Set(files).count == files.count, "two states write the same file: \(files)")
        #expect(files.filter { $0.hasSuffix("-light.png") }.count == entries.count)
        // The frames a review leans on. Renaming one of these is fine; dropping
        // it silently is not.
        for id in ["chat/turn-ended", "chat/empty", "chat/failure", "sessions/rows", "agents/rows"] {
            #expect(ids.contains(id), "catalogue lost \(id)")
        }
    }

    @MainActor
    @Test func captureCatalog() throws {
        let entries = snapshotCatalogAllSchemes()
        let outDir = URL(fileURLWithPath: NSHomeDirectory())
            .appendingPathComponent("snapshots", isDirectory: true)
        try FileManager.default.createDirectory(at: outDir, withIntermediateDirectories: true)
        // Printed so a run on a new simulator runtime reports the key its
        // baselines must be recorded under.
        print("SNAPSHOT device key \(SnapshotGolden.deviceKey()) goldens \(SnapshotGolden.directory.path)")

        for entry in entries {
            let image = try SnapshotRenderer.render(entry.build(), colorScheme: entry.colorScheme)
            // Printed before the assertion so a failure is diagnosable from the
            // xcodebuild stdout alone (Swift Testing records the assertion
            // detail to the .xcresult, which the workflow log does not carry).
            let stats = brightnessStats(image)
            print("SNAPSHOT \(entry.id) \(entry.fileName) \(Int(image.size.width))x\(Int(image.size.height)) avg=\(Int(stats.average)) min=\(Int(stats.minimum)) max=\(Int(stats.maximum))")
            switch entry.colorScheme {
            case .light:
                // A correct light render is a near-white page with dark text on
                // it; a frame that ignored the scheme keeps the dark page and
                // averages well under the floor.
                #expect(stats.average > 200, "\(entry.fileName) rendered dark (avg \(stats.average)) — light mode did not resolve")
                #expect(stats.minimum < 140, "\(entry.fileName) has no dark pixels (min \(stats.minimum)) — frame is blank")
            default:
                #expect(stats.average < 80, "\(entry.fileName) rendered light (avg \(stats.average)) — dark mode did not resolve")
                // A correct dark render has bright text (fg0) over the dark page,
                // so the frame must contain both a dark floor and a light pixel.
                // This catches a blank/black frame that `drawHierarchy` can
                // return when a view is rasterised before it has drawn, which
                // the avg check alone would wrongly accept as "dark".
                #expect(stats.maximum > 120, "\(entry.fileName) has no light pixels (max \(stats.maximum)) — frame is blank or unrendered")
            }
            guard let data = image.pngData() else {
                throw SnapshotError.pngEncodingFailed
            }
            let url = outDir.appendingPathComponent(entry.fileName)
            try data.write(to: url)
            print("SNAPSHOT wrote \(url.path)")
        }
    }

    /// Compares every catalogued frame with its committed golden.
    ///
    /// A golden is recorded, not generated: `SNAPSHOT_RECORD=1` rewrites the
    /// files on the pinned simulator (see `__Snapshots__/README.md`), and CI
    /// refuses that mode. Until the first baseline for the running device/OS is
    /// committed the test is skipped (visible in the report) instead of failing
    /// every iOS PR; once any baseline exists, a missing one fails and names the
    /// keys that are recorded, so a runtime is never compared across
    /// rasterisers. The brightness assertions above stay: they catch "rendered
    /// black", which a pixel comparison against a black baseline would happily
    /// accept.
    @MainActor
    @Test(.enabled(if: SnapshotGolden.goldenTestEnabled, "No golden baseline for this simulator yet; record one with SNAPSHOT_RECORD=1 — see __Snapshots__/README.md"))
    func goldenBaselines() throws {
        let deviceKey = SnapshotGolden.deviceKey()
        print("SNAPSHOT device key \(deviceKey) goldens \(SnapshotGolden.directory.path)")

        for entry in snapshotCatalogAllSchemes() {
            let image = try SnapshotRenderer.render(entry.build(), colorScheme: entry.colorScheme)
            let verdict = try SnapshotGolden.check(actual: image, for: entry, deviceKey: deviceKey)
            print("SNAPSHOT golden \(entry.goldenFileName(deviceKey: deviceKey)) \(verdict.message)")
            #expect(verdict.passed, "\(entry.id): \(verdict.message)")
        }
    }

    private struct BrightnessStats {
        let minimum: Double
        let maximum: Double
        let average: Double
    }

    /// Min/mean/max of the RGB channels over a pixel grid.
    ///
    /// The renderer's image is 16-bit extended-range, so reading its provider
    /// bytes as 8-bit channels samples half-float bit patterns, not colours: a
    /// light frame measured 100 while its PNG averaged 239. The image is
    /// redrawn once into a known 8-bit sRGB buffer instead of trusting the
    /// renderer's pixel format.
    ///
    /// Dark `bg1` averages well under 80 while its `fg0` text pushes the max
    /// well over 120; a light-mode render averages ~240 with dark text near 0.
    private func brightnessStats(_ image: UIImage) -> BrightnessStats {
        guard let bitmap = image.cgImage else { return BrightnessStats(minimum: 0, maximum: 0, average: 0) }
        let dimension = 128
        var pixels = [UInt8](repeating: 0, count: dimension * dimension * 4)
        guard let context = CGContext(
            data: &pixels,
            width: dimension,
            height: dimension,
            bitsPerComponent: 8,
            bytesPerRow: dimension * 4,
            space: CGColorSpaceCreateDeviceRGB(),
            bitmapInfo: CGImageAlphaInfo.premultipliedLast.rawValue
        ) else {
            return BrightnessStats(minimum: 0, maximum: 0, average: 0)
        }
        context.interpolationQuality = .high
        context.draw(bitmap, in: CGRect(x: 0, y: 0, width: dimension, height: dimension))

        var total: UInt64 = 0
        var count: UInt64 = 0
        var lowest = 255
        var highest = 0
        for offset in stride(from: 0, to: pixels.count, by: 4) {
            let red = Int(pixels[offset])
            let green = Int(pixels[offset + 1])
            let blue = Int(pixels[offset + 2])
            let value = (red + green + blue) / 3
            lowest = min(lowest, value)
            highest = max(highest, value)
            total += UInt64(red) + UInt64(green) + UInt64(blue)
            count += 3
        }
        guard count > 0 else { return BrightnessStats(minimum: 0, maximum: 0, average: 0) }
        return BrightnessStats(
            minimum: Double(lowest),
            maximum: Double(highest),
            average: Double(total) / Double(count)
        )
    }
}
