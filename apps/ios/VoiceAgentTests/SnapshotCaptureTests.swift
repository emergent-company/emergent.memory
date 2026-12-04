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
    @MainActor
    @Test func captureCatalog() throws {
        let entries = snapshotCatalog()
        let outDir = URL(fileURLWithPath: NSHomeDirectory())
            .appendingPathComponent("snapshots", isDirectory: true)
        try FileManager.default.createDirectory(at: outDir, withIntermediateDirectories: true)

        for entry in entries {
            let image = try SnapshotRenderer.render(entry.build(), colorScheme: entry.colorScheme)
            #expect(isDark(image), "\(entry.id) rendered light — dark mode did not resolve")
            guard let data = image.pngData() else {
                throw SnapshotError.pngEncodingFailed
            }
            let url = outDir.appendingPathComponent(entry.fileName)
            try data.write(to: url)
            print("SNAPSHOT wrote \(url.path)")
        }
    }

    /// Whether a render resolved to the dark palette. Averages the RGB channels
    /// over a pixel stride; the dark `bg1` page averages well under 80, while a
    /// light-mode render (page ~245) fails the threshold.
    private func isDark(_ image: UIImage) -> Bool {
        guard let bitmap = image.cgImage,
              let data = bitmap.dataProvider?.data,
              let ptr = CFDataGetBytePtr(data) else { return false }
        let bpp = bitmap.bitsPerPixel / 8
        let bytesPerRow = bitmap.bytesPerRow
        var total: UInt64 = 0
        var count: UInt64 = 0
        for row in stride(from: 0, to: bitmap.height, by: 16) {
            for col in stride(from: 0, to: bitmap.width, by: 16) {
                let offset = row * bytesPerRow + col * bpp
                total += UInt64(ptr[offset]) + UInt64(ptr[offset + 1]) + UInt64(ptr[offset + 2])
                count += 3
            }
        }
        guard count > 0 else { return false }
        return Double(total) / Double(count) < 80
    }
}
