import Foundation
import Observation
import SwiftUI

/// The three-way appearance choice for the app: follow the device, or force a
/// light or dark scheme.
///
/// The override is expressed as a `ColorScheme` switch, never as a colour: the
/// adaptive token palette (`.fg0`, `.bg1`, …) already renders correctly in both
/// schemes, so forcing the scheme is all a screen needs to follow the override.
enum AppearanceSetting: String, CaseIterable, Identifiable, Hashable, Sendable {
    /// Follow the device's light/dark setting.
    case system
    /// Always render in dark mode.
    case dark
    /// Always render in light mode.
    case light

    var id: Self {
        self
    }

    /// The `ColorScheme` override to apply at the shell, or `nil` when the app
    /// follows the device.
    var colorScheme: ColorScheme? {
        switch self {
        case .system: nil
        case .dark: .dark
        case .light: .light
        }
    }
}

/// Persists the in-app appearance override across launches.
///
/// Defaults to `.system` (follow the device), so a fresh install never forces a
/// scheme. The value is a single `UserDefaults` key; the running scheme is
/// applied at the app shell (see `VoiceAgentApp`) via `.preferredColorScheme`.
@MainActor
@Observable
final class AppearanceStore {
    /// UserDefaults key holding the selected appearance.
    static let key = "alfred.appearance"

    @ObservationIgnored private let defaults: UserDefaults

    /// The current setting. Writing it persists immediately.
    var setting: AppearanceSetting {
        didSet {
            defaults.set(setting.rawValue, forKey: Self.key)
        }
    }

    init(defaults: UserDefaults = .standard) {
        self.defaults = defaults
        if let raw = defaults.string(forKey: Self.key), let stored = AppearanceSetting(rawValue: raw) {
            setting = stored
        } else {
            setting = .system
        }
    }
}
