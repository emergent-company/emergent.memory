import Foundation
@testable import Memory
import Testing

/// Regression coverage for #1713: the design-token palette lived entirely
/// behind `#if canImport(UIKit)`, so the shared `Memory` module — which
/// advertises `macosx` in `SUPPORTED_PLATFORMS` — failed its macOS build with
/// `type 'Color' has no member 'fg1'` / `type 'ShapeStyle' has no member 'bg1'`.
///
/// The fix keeps one token inventory for every platform and moves the platform
/// split into the generated brand file: `Color.swift` is now an unguarded
/// mapping onto `MemoryBrand.Palette`, and that palette resolves each role
/// through a `UIColor` dynamic provider on UIKit or an `NSColor` appearance
/// provider on macOS. These checks pin that structure from the source, because
/// the iOS simulator destination that runs this suite is exactly the destination
/// that cannot see the macOS regression: it would stay green while the macOS
/// build broke again.
struct ColorTokenPlatformTests {
    /// Every token the surfaces style with. One `static var` on the
    /// `ShapeStyle where Self == Color` extension per name; adding or removing
    /// one is a deliberate change, so the inventory is asserted, not sampled.
    private static let tokenNames = [
        "fg0", "fg1", "fg2", "fg3", "fg4", "fgDisabled",
        "fgAccent", "fgOnPrimary", "fgModerate", "fgSerious", "fgSuccess", "fgInfo",
        "bg1", "bg2", "bg3", "codeBackground", "bgDisabled",
        "bgAccent", "bgModerate", "bgSerious", "bgSuccess",
        "separator1", "separator2", "separatorAccent", "separatorModerate",
        "separatorSerious", "separatorSuccess",
    ]

    /// No token may sit inside a UIKit-only `#if` region: that is the shape of
    /// the bug, and the whole platform list (iphoneos iphonesimulator macosx
    /// xros xrsimulator) must see the same inventory.
    @Test func everyTokenIsDeclaredOutsideTheUIKitGate() throws {
        let source = try Self.paletteSource()
        var regions = ConditionalRegions()
        var declared: [String] = []

        for rawLine in source.split(separator: "\n", omittingEmptySubsequences: false) {
            let line = String(rawLine).trimmingCharacters(in: .whitespaces)
            regions.consume(line)
            guard let name = Self.tokenName(in: line) else { continue }
            #expect(
                !regions.isUIKitOnly,
                Comment(rawValue: "token \(name) is behind #if canImport(UIKit), so macOS loses it")
            )
            declared.append(name)
        }

        #expect(Set(declared) == Set(Self.tokenNames))
    }

    /// The platform split now lives in the generated brand file: a UIKit dynamic
    /// provider and the matching AppKit appearance provider, so light/dark
    /// adaptivity survives on both. The generated file is part of the shared
    /// `Memory` module, so its split is the same shape the #1713 gate protects.
    @Test func adaptiveRampsLiveInTheGeneratedBrandFile() throws {
        let source = try Self.brandSource()
        #expect(source.contains("import UIKit"))
        #expect(source.contains("import AppKit"))
        #expect(source.contains("#if canImport(UIKit)"))
        #expect(source.contains("#elseif canImport(AppKit)"))
        #expect(source.contains("Color(uiColor: UIColor { traits in"))
        #expect(source.contains("Color(nsColor: NSColor(name: nil) { appearance in"))
        // The app defaults to main-actor isolation, so the provider closures
        // must be built off a nonisolated function: SwiftUI resolves dynamic
        // colours on its async renderer, where a main-actor closure traps.
        #expect(source.contains("private nonisolated static func adaptive("))
        // The roles `Color.swift` re-points at are all emitted as adaptive
        // accessors, not just the fixed `darkX`/`lightX` halves.
        for role in [
            "surfacePage", "surfaceBase", "surfaceDeep",
            "contentBody", "contentStrong",
            "interactivePrimary", "interactiveOnPrimary",
            "statusWarning", "statusError", "statusSuccess", "statusInfo",
            "borderLine",
        ] {
            #expect(
                source.contains("public static let \(role) = adaptive("),
                Comment(rawValue: "missing adaptive \(role)")
            )
        }
    }

    // MARK: - Helpers

    /// Locates `Helpers/Color.swift` from the test file's own path (the tests
    /// and app sources live side by side in the checkout).
    private static func paletteSource() throws -> String {
        let sourceURL = URL(fileURLWithPath: #filePath)
            .deletingLastPathComponent() // VoiceAgentTests
            .deletingLastPathComponent() // apps/ios
            .appendingPathComponent("VoiceAgent/Helpers/Color.swift")
        return try String(contentsOf: sourceURL, encoding: .utf8)
    }

    /// Locates the generated `DesignSystem/MemoryBrand.swift` the same way.
    private static func brandSource() throws -> String {
        let sourceURL = URL(fileURLWithPath: #filePath)
            .deletingLastPathComponent() // VoiceAgentTests
            .deletingLastPathComponent() // apps/ios
            .appendingPathComponent("VoiceAgent/DesignSystem/MemoryBrand.swift")
        return try String(contentsOf: sourceURL, encoding: .utf8)
    }

    /// Parses a `static var <name>: Color {` token declaration.
    private static func tokenName(in line: String) -> String? {
        let prefix = "static var "
        let suffix = ": Color {"
        guard line.hasPrefix(prefix), line.hasSuffix(suffix) else { return nil }
        let name = line.dropFirst(prefix.count).dropLast(suffix.count)
        return name.isEmpty ? nil : String(name)
    }
}

/// Tracks `#if` / `#elseif` / `#else` / `#endif` nesting while walking a source
/// file, so a declaration inside a platform-only branch can be reported.
private struct ConditionalRegions {
    private var stack: [(condition: String, inElse: Bool)] = []

    /// True when the innermost open region can only compile where UIKit exists.
    var isUIKitOnly: Bool {
        guard let top = stack.last, !top.inElse else { return false }
        return top.condition.contains("canImport(UIKit)")
    }

    mutating func consume(_ line: String) {
        if line.hasPrefix("#if ") {
            stack.append((condition: String(line.dropFirst(4)), inElse: false))
        } else if line.hasPrefix("#elseif ") {
            guard !stack.isEmpty else { return }
            stack[stack.count - 1] = (condition: String(line.dropFirst(8)), inElse: false)
        } else if line == "#else" {
            guard let top = stack.last else { return }
            stack[stack.count - 1] = (condition: top.condition, inElse: true)
        } else if line == "#endif" {
            _ = stack.popLast()
        }
    }
}
