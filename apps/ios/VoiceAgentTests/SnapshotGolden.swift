import Foundation
import UIKit

/// The outcome of one catalogue entry's golden check, as the capture tests
/// report it.
struct GoldenVerdict {
    let passed: Bool
    let message: String
}

/// How a golden comparison judges pixels.
struct SnapshotTolerance {
    /// The largest per-channel difference a pixel may carry and still count as
    /// unchanged. A render is produced at 16 bits and encoded to an 8-bit PNG,
    /// so the two round independently and an identical frame can differ by a
    /// unit; a brand token change moves tens.
    var channel = 3
    /// How many pixels may differ beyond `channel`. Zero on purpose: a moved
    /// caret is a few hundred pixels, and any budget large enough to absorb
    /// raster noise is large enough to hide it. Rounding noise stays under
    /// `channel`, so it never reaches this budget.
    var differingPixels = 0
}

/// A frame as a plain sRGB RGBA8 buffer, so two renders can be compared channel
/// by channel however each was produced.
struct SnapshotFramebuffer {
    let width: Int
    let height: Int
    let pixels: [UInt8]

    init?(image: UIImage) {
        guard let cgImage = image.cgImage, cgImage.width > 0, cgImage.height > 0 else { return nil }
        let width = cgImage.width
        let height = cgImage.height
        var pixels = [UInt8](repeating: 0, count: width * height * 4)
        guard let context = CGContext(
            data: &pixels,
            width: width,
            height: height,
            bitsPerComponent: 8,
            bytesPerRow: width * 4,
            space: CGColorSpaceCreateDeviceRGB(),
            bitmapInfo: CGImageAlphaInfo.premultipliedLast.rawValue
        ) else { return nil }
        context.interpolationQuality = .none
        context.draw(cgImage, in: CGRect(x: 0, y: 0, width: width, height: height))
        self.width = width
        self.height = height
        self.pixels = pixels
    }

    /// The largest absolute difference over one pixel's RGB channels.
    static func channelDelta(_ first: [UInt8], _ second: [UInt8], offset: Int) -> Int {
        var delta = 0
        for channel in 0 ..< 3 {
            delta = max(delta, abs(Int(first[offset + channel]) - Int(second[offset + channel])))
        }
        return delta
    }
}

/// A per-pixel comparison of one render with its golden.
struct SnapshotComparison {
    let passed: Bool
    let message: String
    /// A red-on-greyscale map of the differing pixels, produced only on a
    /// mismatch so a failure can be reviewed without re-running the render.
    let diff: UIImage?
}

/// Where a catalogued state's golden PNG lives, and how a render is compared
/// with it.
///
/// ## Why the device key is in the file name
///
/// Text is rasterised per OS runtime, and the pinned runner's simulator runtime
/// moves independently of this repo. A single global baseline would fail every
/// state the day the runner updates, hiding the regression it exists to catch;
/// and a baseline silently reused across runtimes would accept a font change.
/// The key is therefore part of the file name: a render on an unrecorded
/// runtime reports "no golden for this device" instead of flapping pixel by
/// pixel.
///
/// ## Where the goldens live
///
/// `#filePath` is the absolute source path the test target was built from. A
/// simulator test process runs on the build host's filesystem, so it reads —
/// and, in record mode, writes — the checkout directly. No bundle resources,
/// and a recorded golden lands where it is committed.
enum SnapshotGolden {
    /// The committed golden directory: next to this file, inside the test
    /// target's source folder.
    nonisolated static var directory: URL {
        URL(fileURLWithPath: #filePath)
            .deletingLastPathComponent()
            .appendingPathComponent("__Snapshots__", isDirectory: true)
    }

    /// Failure artifacts (the actual frame and a red diff) are written outside
    /// the checkout: `NSHomeDirectory()/snapshot-diffs` inside the app
    /// container.
    static var artifactDirectory: URL {
        URL(fileURLWithPath: NSHomeDirectory())
            .appendingPathComponent("snapshot-diffs", isDirectory: true)
    }

    /// `SNAPSHOT_RECORD=1` rewrites the goldens instead of comparing. Refused
    /// under CI: a pipeline that records its own expected pixels cannot fail.
    nonisolated static var isRecording: Bool {
        ProcessInfo.processInfo.environment["SNAPSHOT_RECORD"] == "1"
    }

    nonisolated static var isCI: Bool {
        ProcessInfo.processInfo.environment["CI"] != nil
    }

    /// Whether `goldenBaselines` runs at all.
    ///
    /// Recording must run on a fresh tree; otherwise the comparison is skipped
    /// until the first baseline for the running device/OS is committed, so an
    /// unrecorded runtime does not fail every PR that touches iOS. The skip is
    /// visible in the test report, and `no golden … for device <key>` names the
    /// recorded keys once any baseline exists (a half-recorded catalogue
    /// fails).
    nonisolated static var goldenTestEnabled: Bool {
        isRecording || hasGoldenForThisDevice
    }

    /// Whether any committed golden belongs to the simulator this test process
    /// is running on. Computed from the environment only (no `UIDevice`), so
    /// the test's `enabled(if:)` trait can evaluate it at discovery time.
    nonisolated static var hasGoldenForThisDevice: Bool {
        guard let key = environmentDeviceKey() else { return true }
        let names = (try? FileManager.default.contentsOfDirectory(atPath: directory.path)) ?? []
        return names.contains { $0.hasSuffix("@\(key).png") }
    }

    /// The device/OS pair a baseline belongs to, e.g. `iPhone-17-Pro-iOS-27.2`.
    ///
    /// The device name and the runtime version are both visible in the runner
    /// log (`Clone 1 of iPhone 17 Pro`, `iOS SDK 27.2`), so an operator can name
    /// a baseline without opening Xcode. The parameters exist for the unit test.
    @MainActor
    static func deviceKey(deviceName: String? = nil, systemVersion: String? = nil) -> String {
        let environment = ProcessInfo.processInfo.environment
        let name = deviceName ?? environment["SIMULATOR_DEVICE_NAME"] ?? UIDevice.current.name
        let version = systemVersion ?? environment["SIMULATOR_RUNTIME_VERSION"] ?? UIDevice.current.systemVersion
        return fileNameSafe("\(withoutClonePrefix(name)) iOS \(version)")
    }

    /// The key from the process environment alone, so the `enabled(if:)` trait
    /// can compute it outside the main actor. Nil when the process is not a
    /// simulator.
    nonisolated static func environmentDeviceKey() -> String? {
        let environment = ProcessInfo.processInfo.environment
        guard let name = environment["SIMULATOR_DEVICE_NAME"],
              let version = environment["SIMULATOR_RUNTIME_VERSION"]
        else { return nil }
        return fileNameSafe("\(withoutClonePrefix(name)) iOS \(version)")
    }

    /// Parallel testing runs the suite on a clone whose name — in `UIDevice` and
    /// in `SIMULATOR_DEVICE_NAME` — is `Clone 1 of iPhone 17 Pro`. A clone
    /// rasterises text identically, so it maps to the base device's key.
    nonisolated static func withoutClonePrefix(_ name: String) -> String {
        guard let range = name.range(of: #"^Clone [0-9]+ of "#, options: .regularExpression) else { return name }
        return String(name[range.upperBound...])
    }

    /// Hyphen-separated, no spaces or path separators: the key is a path
    /// component.
    nonisolated static func fileNameSafe(_ raw: String) -> String {
        var result = ""
        var pendingSeparator = false
        for character in raw {
            if character.isLetter || character.isNumber || character == "." {
                result.append(character)
                pendingSeparator = false
            } else if !result.isEmpty, !pendingSeparator {
                result.append("-")
                pendingSeparator = true
            }
        }
        while result.hasSuffix("-") {
            result.removeLast()
        }
        return result
    }
}

// MARK: - Golden storage

extension SnapshotGolden {
    static func goldenURL(for entry: SnapshotEntry, deviceKey: String) -> URL {
        directory.appendingPathComponent(entry.goldenFileName(deviceKey: deviceKey))
    }

    /// The device keys that have at least one committed golden, so a run on an
    /// unrecorded runtime can say which keys are recorded.
    static func recordedDeviceKeys() -> [String] {
        let names = (try? FileManager.default.contentsOfDirectory(atPath: directory.path)) ?? []
        var keys = Set<String>()
        for name in names {
            guard name.hasSuffix(".png"), let separator = name.lastIndex(of: "@") else { continue }
            let key = name[name.index(after: separator)...]
            keys.insert(String(key.dropLast(".png".count)))
        }
        return keys.sorted()
    }

    /// Compares one rendered catalogue entry with its golden, or records it.
    ///
    /// A mismatch is returned rather than thrown so the caller can report every
    /// differing frame in one run (Swift Testing's `#expect` does not stop the
    /// loop); a write failure still throws.
    @MainActor
    static func check(
        actual: UIImage,
        for entry: SnapshotEntry,
        deviceKey: String,
        record: Bool = isRecording
    ) throws -> GoldenVerdict {
        let name = entry.goldenFileName(deviceKey: deviceKey)
        let url = directory.appendingPathComponent(name)

        if record {
            guard !isCI else {
                return GoldenVerdict(
                    passed: false,
                    message: "SNAPSHOT_RECORD=1 is refused on CI: a pipeline cannot record the pixels it is meant to verify (\(name))"
                )
            }
            guard let data = actual.pngData() else { throw SnapshotError.pngEncodingFailed }
            try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
            try data.write(to: url)
            return GoldenVerdict(passed: true, message: "recorded \(name)")
        }

        guard let data = try? Data(contentsOf: url), let golden = UIImage(data: data) else {
            return GoldenVerdict(passed: false, message: missingBaselineMessage(name: name, deviceKey: deviceKey))
        }

        let comparison = compare(actual: actual, golden: golden)
        guard !comparison.passed else {
            return GoldenVerdict(passed: true, message: comparison.message)
        }
        let artifacts = try writeArtifacts(actual: actual, name: name, comparison: comparison)
        return GoldenVerdict(passed: false, message: "\(comparison.message); wrote \(artifacts)")
    }

    private static func missingBaselineMessage(name: String, deviceKey: String) -> String {
        let recorded = recordedDeviceKeys()
        let known = recorded.isEmpty ? "no baselines are committed yet" : "recorded device key(s): \(recorded.joined(separator: ", "))"
        return "no golden \(name) for device \(deviceKey) (\(known)); record on the pinned iPhone 17 Pro simulator with SNAPSHOT_RECORD=1 and commit the PNGs — see apps/ios/VoiceAgentTests/__Snapshots__/README.md"
    }

    @MainActor
    private static func writeArtifacts(
        actual: UIImage,
        name: String,
        comparison: SnapshotComparison
    ) throws -> String {
        try FileManager.default.createDirectory(at: artifactDirectory, withIntermediateDirectories: true)
        let base = URL(fileURLWithPath: name).deletingPathExtension().lastPathComponent
        var written: [String] = []
        if let data = actual.pngData() {
            let url = artifactDirectory.appendingPathComponent("\(base)-actual.png")
            try data.write(to: url)
            written.append(url.path)
        }
        if let diff = comparison.diff, let data = diff.pngData() {
            let url = artifactDirectory.appendingPathComponent("\(base)-diff.png")
            try data.write(to: url)
            written.append(url.path)
        }
        return written.isEmpty ? artifactDirectory.path : written.joined(separator: ", ")
    }
}

// MARK: - Comparison

extension SnapshotGolden {
    /// The comparison rules, with no file system access so the unit test can
    /// drive every branch with synthetic frames.
    @MainActor
    static func compare(
        actual: UIImage,
        golden: UIImage,
        tolerance: SnapshotTolerance = SnapshotTolerance()
    ) -> SnapshotComparison {
        guard let actualFrame = SnapshotFramebuffer(image: actual),
              let goldenFrame = SnapshotFramebuffer(image: golden)
        else {
            return SnapshotComparison(passed: false, message: "could not decode a frame to compare", diff: nil)
        }
        guard actualFrame.width == goldenFrame.width, actualFrame.height == goldenFrame.height else {
            let message = "frame size changed: actual \(actualFrame.width)x\(actualFrame.height), golden \(goldenFrame.width)x\(goldenFrame.height)"
            return SnapshotComparison(passed: false, message: message, diff: nil)
        }

        var differing = 0
        var largestDelta = 0
        for offset in stride(from: 0, to: actualFrame.pixels.count, by: 4) {
            let delta = SnapshotFramebuffer.channelDelta(actualFrame.pixels, goldenFrame.pixels, offset: offset)
            largestDelta = max(largestDelta, delta)
            if delta > tolerance.channel {
                differing += 1
            }
        }
        let total = actualFrame.width * actualFrame.height
        let passed = differing <= tolerance.differingPixels
        let message = if passed {
            "matches golden (largest channel delta \(largestDelta), tolerance \(tolerance.channel))"
        } else {
            "\(differing) of \(total) pixels differ (largest channel delta \(largestDelta), tolerance \(tolerance.channel))"
        }
        return SnapshotComparison(
            passed: passed,
            message: message,
            diff: passed ? nil : diffImage(actual: actualFrame, golden: goldenFrame, tolerance: tolerance)
        )
    }

    /// A dim greyscale copy of the golden with every differing pixel painted
    /// red, so a reviewer sees where the frames diverge.
    @MainActor
    private static func diffImage(
        actual: SnapshotFramebuffer,
        golden: SnapshotFramebuffer,
        tolerance: SnapshotTolerance
    ) -> UIImage? {
        var output = [UInt8](repeating: 0, count: actual.pixels.count)
        for offset in stride(from: 0, to: actual.pixels.count, by: 4) {
            let delta = SnapshotFramebuffer.channelDelta(actual.pixels, golden.pixels, offset: offset)
            if delta > tolerance.channel {
                output[offset] = 255
                output[offset + 1] = 0
                output[offset + 2] = 0
            } else {
                let grey = (Int(golden.pixels[offset]) + Int(golden.pixels[offset + 1]) + Int(golden.pixels[offset + 2])) / 6
                let value = UInt8(grey)
                output[offset] = value
                output[offset + 1] = value
                output[offset + 2] = value
            }
            output[offset + 3] = 255
        }
        guard let context = CGContext(
            data: &output,
            width: actual.width,
            height: actual.height,
            bitsPerComponent: 8,
            bytesPerRow: actual.width * 4,
            space: CGColorSpaceCreateDeviceRGB(),
            bitmapInfo: CGImageAlphaInfo.premultipliedLast.rawValue
        ), let cgImage = context.makeImage() else { return nil }
        return UIImage(cgImage: cgImage)
    }
}
