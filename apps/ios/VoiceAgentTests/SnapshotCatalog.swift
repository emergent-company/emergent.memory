import LiveKit
@testable import Memory
import SwiftUI

/// One screen/state in the snapshot catalogue: the id the mockups use
/// (`<screen>/<state>`), the colour scheme, and a builder that returns the
/// fully-environmented view for that state.
struct SnapshotEntry: Identifiable {
    let id: String
    let screen: String
    let state: String
    let colorScheme: ColorScheme
    let build: @MainActor () -> AnyView

    var fileName: String {
        "\(screen)-\(state)-dark.png"
    }
}

/// The capture catalogue. Each entry reconstructs the app's own environment —
/// the `#Preview` macros in the app are the reference for what a surface needs
/// — so the view renders exactly as it does on the phone.
///
/// The list starts with the two states the `simctl` path already captured,
/// which is how a rendered frame is verified against a known-good reference.
@MainActor
func snapshotCatalog() -> [SnapshotEntry] {
    [
        SnapshotEntry(
            id: "onboarding/no-project",
            screen: "onboarding",
            state: "no-project",
            colorScheme: .dark,
            build: {
                AnyView(
                    AppShellView(path: .constant([]))
                        .environment(AgentStore())
                        .environment(ActiveSessionStore())
                        .environmentObject(emptyProjectStore())
                        .environmentObject(ShareInbox())
                )
            }
        ),
        SnapshotEntry(
            id: "settings/empty",
            screen: "settings",
            state: "empty",
            colorScheme: .dark,
            build: {
                AnyView(
                    MemorySettingsView()
                        .environment(AgentStore())
                        .environment(AppearanceStore())
                        .environmentObject(emptyProjectStore())
                        .environmentObject(LocalMediaModel(room: Room()))
                )
            }
        ),
    ]
}

/// A `MemoryProjectStore` with no connections, so the onboarding / no-project
/// states are deterministic regardless of what a previous run persisted.
@MainActor
private func emptyProjectStore() -> MemoryProjectStore {
    let suite = "memory.snapshot.empty"
    UserDefaults.standard.removePersistentDomain(forName: suite)
    let defaults = UserDefaults(suiteName: suite) ?? .standard
    return MemoryProjectStore(defaults: defaults)
}
