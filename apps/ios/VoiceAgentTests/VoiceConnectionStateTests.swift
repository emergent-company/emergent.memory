import LiveKit
@testable import Memory
import Testing

/// The voice bar's reconnect/dropped state (`emergent-company/emergent.memory#1740`).
///
/// The design asked for a spike before inventing a signal. LiveKit
/// client-sdk-swift 2.16.0 — the version this app pins — does expose one:
/// `Room.connectionState` has a `.reconnecting` case, so the reconnect window is
/// read from the SDK. The drop that never recovers has no separate signal, so it
/// comes from the controller returning to idle. These tests pin both halves, and
/// that an explicit hang-up never reads as a drop.
@MainActor
struct VoiceConnectionStateTests {
    private func resolved(
        _ phase: MemorySessionController.Phase,
        room: ConnectionState,
        latched: VoiceConnectionState = .live
    ) -> VoiceConnectionState {
        VoiceConnectionState.resolved(phase: phase, roomState: room, latched: latched)
    }

    @Test func aReconnectingRoomShowsTheReconnectState() {
        #expect(resolved(.connected, room: .reconnecting) == .reconnecting)
        #expect(VoiceConnectionState.reconnecting.isVisible)
    }

    @Test func aRecoveredRoomGoesBackToLive() {
        #expect(resolved(.connected, room: .connected, latched: .reconnecting) == .live)
    }

    @Test func aFullReconnectKeepsTheStripWhileItNegotiates() {
        #expect(resolved(.connected, room: .connecting, latched: .reconnecting) == .reconnecting)
        #expect(resolved(.connected, room: .connecting) == .live)
    }

    @Test func aDisconnectedRoomIsADrop() {
        #expect(resolved(.connected, room: .disconnected) == .dropped)
        #expect(resolved(.connected, room: .disconnecting) == .dropped)
        #expect(VoiceConnectionState.dropped.isVisible)
    }

    @Test func aDropStaysVisibleAfterTheControllerReturnsToIdle() {
        #expect(resolved(.idle, room: .disconnected, latched: .dropped) == .dropped)
    }

    @Test func anExplicitHangUpDoesNotLookLikeADrop() {
        // `endSession()` clears the latch before the room's own disconnect
        // events arrive, so the idle transition after a hang-up stays quiet.
        #expect(resolved(.idle, room: .disconnected, latched: .live) == .live)
        #expect(VoiceConnectionState.live.isVisible == false)
    }

    @Test func connectingAndFailedSayNothingAboutADrop() {
        #expect(resolved(.connecting, room: .connecting, latched: .reconnecting) == .live)
        #expect(resolved(.failed(.unknown(message: "boom")), room: .disconnected) == .live)
    }

    @Test func aFreshControllerIsLive() {
        let controller = MemorySessionController(config: MemoryConfig())
        #expect(controller.voiceConnection == .live)
    }

    @Test func aLatchedDropSurvivesSyncUntilTheSessionIsRestarted() {
        let controller = MemorySessionController(config: MemoryConfig())
        controller.voiceConnection = .dropped
        controller.syncVoiceConnection()
        #expect(controller.voiceConnection == .dropped)
    }
}
