import Foundation
@testable import Memory
import SwiftUI
import Testing
import UIKit

// MARK: - Appearance model

/// The three-way appearance setting is a scheme switch, never a colour: forcing
/// dark/light re-renders the adaptive token palette rather than hand-picking a
/// colour per theme.
@MainActor
struct AppearanceSettingTests {
    /// A fresh store defaults to System (follow the device).
    @Test func defaultsToSystem() {
        let store = AppearanceStore(defaults: isolatedDefaults("defaults"))
        #expect(store.setting == .system)
    }

    /// Each case maps to the `ColorScheme` override applied at the shell —
    /// `nil` for System so the device decides, `.dark`/`.light` for an override.
    @Test func mapsToColorSchemeOverride() {
        #expect(AppearanceSetting.system.colorScheme == nil)
        #expect(AppearanceSetting.dark.colorScheme == .dark)
        #expect(AppearanceSetting.light.colorScheme == .light)
    }

    /// The picker is exactly three-way, matching the mockup.
    @Test func hasThreeCases() {
        #expect(AppearanceSetting.allCases == [.system, .dark, .light])
    }

    /// The override is expressed as a `ColorScheme?`, not a `Color` — the
    /// property's type is the guarantee that no screen hard-codes a colour for
    /// either theme.
    @Test func overrideIsASchemeNotAColour() {
        // If this ever becomes a `Color`, a screen is hand-picking a theme
        // colour and this compile-time assertion breaks.
        let override: ColorScheme? = AppearanceSetting.dark.colorScheme
        #expect(override == .dark)
    }
}

// MARK: - Persistence

@MainActor
struct AppearanceStoreTests {
    /// The selection survives a relaunch: a second store over the same defaults
    /// reads back the persisted choice.
    @Test func selectionRoundTrips() {
        let suiteName = "MemorySettingsTests.roundtrip"
        defer { UserDefaults.standard.removePersistentDomain(forName: suiteName) }

        let store = AppearanceStore(defaults: isolatedDefaults(suiteName))
        #expect(store.setting == .system)

        store.setting = .dark
        let reloaded = AppearanceStore(defaults: isolatedDefaults(suiteName))
        #expect(reloaded.setting == .dark)
    }

    /// An unrecognised persisted raw value (e.g. from a future build) must not
    /// crash the store — it falls back to System.
    @Test func unknownRawValueFallsBackToSystem() {
        let suiteName = "MemorySettingsTests.unknown"
        defer { UserDefaults.standard.removePersistentDomain(forName: suiteName) }

        let defaults = isolatedDefaults(suiteName)
        defaults.set("sunset", forKey: AppearanceStore.key)
        #expect(AppearanceStore(defaults: defaults).setting == .system)
    }
}

// MARK: - Rendering

@MainActor
struct MemorySettingsRenderTests {
    private let phoneWidth: CGFloat = 390

    /// The appearance card renders to a real, non-zero height in all three
    /// states — the token palette draws identically whether the override is
    /// System, Dark or Light.
    @Test func appearanceSectionRendersInAllThreeStates() {
        let suiteName = "MemorySettingsTests.render"
        defer { UserDefaults.standard.removePersistentDomain(forName: suiteName) }

        for setting in AppearanceSetting.allCases {
            let store = AppearanceStore(defaults: isolatedDefaults(suiteName))
            store.setting = setting
            let height = laidOutHeight(MemoryAppearanceSection().environment(store))
            #expect(height > 0, "appearance section did not lay out in \(setting.rawValue)")
        }
    }

    /// The About section renders with a non-zero height (it reads the live
    /// bundle version/build at render time).
    @Test func aboutSectionRenders() {
        let height = laidOutHeight(MemoryAboutSection())
        #expect(height > 0)
    }

    private func laidOutHeight(_ view: some View) -> CGFloat {
        let host = UIHostingController(rootView: view)
        _ = host.view
        let fitted = host.sizeThatFits(in: CGSize(width: phoneWidth, height: .greatestFiniteMagnitude))
        #expect(
            fitted.height > 0 && fitted.height < 10000,
            Comment(rawValue: "unexpected laid-out height \(fitted.height)")
        )
        return fitted.height
    }
}

// MARK: - Version formatting

/// `DeviceInfo.versionDisplay` is MainActor-isolated (the app target defaults
/// new declarations to MainActor), so the suite mirrors `DeviceInfoTests`.
@MainActor
struct DeviceInfoVersionDisplayTests {
    @Test func combinesVersionAndBuild() {
        #expect(DeviceInfo.versionDisplay(version: "0.105.0", build: "1050") == "0.105.0 · build 1050")
    }

    @Test func handlesMissingParts() {
        #expect(DeviceInfo.versionDisplay(version: "1.0", build: nil) == "1.0")
        #expect(DeviceInfo.versionDisplay(version: nil, build: "1050") == "1050")
        #expect(DeviceInfo.versionDisplay(version: nil, build: nil) == "")
        #expect(DeviceInfo.versionDisplay(version: "   ", build: "  ") == "")
    }
}

// MARK: - No per-theme colour (source guard)

/// The Settings screens must style with the adaptive token palette, never a
/// hand-picked colour: the appearance override is a `ColorScheme`, so a screen
/// that hard-codes a colour for either theme would break the override. This
/// guards the sources directly, the same way the QR-scanner chrome test pins a
/// scheme rather than grepping at runtime.
struct SettingsAppearanceSourceTests {
    @Test func settingsScreensUseTokensNotHardcodedColours() throws {
        let files = try settingsSourceFiles()
        #expect(!files.isEmpty)
        for (name, source) in files {
            assertNoHardcodedColour(in: source, file: name)
        }
    }

    private func assertNoHardcodedColour(in source: String, file: String) {
        // Deprecated colour API: token-based `.foregroundStyle` is the norm.
        #expect(!source.contains(".foregroundColor("), Comment(rawValue: "\(file) uses .foregroundColor"))

        // No hex or oklch literals in a screen.
        let forbidden = [
            "#[0-9a-fA-F]{3,8}",
            "0x[0-9a-fA-F]{3,8}",
            "oklch\\(",
            "Color\\(red:",
            "UIColor\\(",
        ]
        for pattern in forbidden {
            let hit = source.range(of: pattern, options: .regularExpression) != nil
            #expect(!hit, Comment(rawValue: "\(file) hard-codes a colour (\(pattern))"))
        }

        // No SwiftUI system colours: screens draw through `.fg*` / `.bg*` tokens.
        let systemColours = [
            "red", "green", "blue", "orange", "yellow", "purple", "pink",
            "mint", "teal", "indigo", "cyan", "brown", "gray", "grey",
            "white", "black",
        ]
        let pattern = "\\.(\(systemColours.joined(separator: "|")))\\b"
        let hit = source.range(of: pattern, options: .regularExpression) != nil
        #expect(!hit, Comment(rawValue: "\(file) hard-codes a system colour"))
    }

    /// Locates the Settings source files from the test file's own path (the
    /// tests and app sources live side by side in the checkout).
    private func settingsSourceFiles() throws -> [(name: String, source: String)] {
        let sourceDir = URL(fileURLWithPath: #filePath)
            .deletingLastPathComponent() // VoiceAgentTests
            .deletingLastPathComponent() // apps/ios (client/ios on the Mac build host)
            .appendingPathComponent("VoiceAgent/Memory")
        let names = [
            "AppearanceStore.swift",
            "MemoryAppearanceSection.swift",
            "MemoryAgentSection.swift",
            "MemoryAboutSection.swift",
            "MemorySettingsView.swift",
        ]
        return try names.map { name in
            let source = try String(contentsOf: sourceDir.appendingPathComponent(name), encoding: .utf8)
            return (name, source)
        }
    }
}

/// A throwaway `UserDefaults` suite, so the store's persistence never touches
/// the device's real defaults during a test.
private func isolatedDefaults(_ suiteName: String) -> UserDefaults {
    // swiftlint:disable:next force_unwrapping
    UserDefaults(suiteName: suiteName)!
}
