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

    /// The file carries the scheme: a state can be catalogued in both, and the
    /// pair is the point — a token whose light half is missing renders as the
    /// dark frame with light text and is invisible in a single capture.
    var fileName: String {
        "\(screen)-\(state)-\(colorScheme == .dark ? "dark" : "light").png"
    }

    /// The golden's file name. The device/OS key is part of the name (not a
    /// directory or a global baseline) so a runner upgrade surfaces as "no
    /// golden for this device" instead of flapping frame by frame. See
    /// `__Snapshots__/README.md`.
    func goldenFileName(deviceKey: String) -> String {
        "\(screen)-\(state)-\(colorScheme == .dark ? "dark" : "light")@\(deviceKey).png"
    }

    /// The same state, rendered in `scheme`. The build closure is the app's own
    /// view; the scheme is the renderer's, so this needs no second fixture.
    func inScheme(_ scheme: ColorScheme) -> SnapshotEntry {
        SnapshotEntry(id: id, screen: screen, state: state, colorScheme: scheme, build: build)
    }
}

/// The capture catalogue. Each entry reconstructs the app's own environment —
/// the `#Preview` macros in the app are the reference for what a surface needs
/// — so the view renders exactly as it does on the phone.
///
/// The store-free states live in `SnapshotCatalog+Components.swift` (chat cards,
/// rows); this file keeps the screen-level entries, which need the app shell's
/// environment.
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
        SnapshotEntry(
            id: "chat/turn-ended",
            screen: "chat",
            state: "turn-ended",
            colorScheme: .dark,
            build: {
                AnyView(ChatEndedTurnSnapshot())
            }
        ),
    ] + componentSnapshots()
}

/// Every catalogued state in both schemes: the brand's light palette is a
/// separate resolution of the same tokens (`MemoryBrand.Palette.adaptive`), and
/// a surface captured only in dark cannot distinguish a correct light value from
/// a missing one. Ids repeat across the pair — the id names the state — and the
/// file name carries the scheme.
@MainActor
func snapshotCatalogAllSchemes() -> [SnapshotEntry] {
    snapshotCatalog().flatMap { [$0, $0.inScheme(.light)] }
}

/// An ended turn as the transcript draws it: the person's bubble, the reply
/// with its Sources, and the run footer. The reply carries exactly one copy
/// action (the per-message row, between the text and Sources) — the footer
/// used to draw a second, identical "Copy turn" beside the model line, which
/// the web removed in #697.
private struct ChatEndedTurnSnapshot: View {
    private let started = Date(timeIntervalSince1970: 1_800_000_000)

    var body: some View {
        VStack(alignment: .leading, spacing: 2 * .grid) {
            MessageBubbleView(message: ChatMessage(
                id: "u1",
                role: .user,
                text: "Who owns Acme Ltd?"
            ))
            MessageBubbleView(message: ChatMessage(
                id: "a1",
                role: .assistant,
                text: "**Acme Ltd** is owned by Dana Reid, who has held it since 2019.",
                citations: [ChatCitation(
                    id: "obj-acme",
                    type: "company",
                    label: "Acme Ltd",
                    url: "/objects/obj-acme"
                )]
            ))
            TurnFooterView(run: TurnRunInfo(
                model: "deepseek-v4-flash",
                startedAt: started,
                endedAt: started.addingTimeInterval(12)
            ))
        }
        .padding(4 * .grid)
        .frame(maxWidth: .infinity, maxHeight: .infinity, alignment: .topLeading)
        .background(.bg1)
    }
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
