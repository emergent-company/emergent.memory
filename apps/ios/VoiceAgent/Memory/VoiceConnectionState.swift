import LiveKit

/// What the voice bar says about a dropped or recovering room
/// (`emergent-company/emergent.memory#1740`).
///
/// The design asked for a spike before inventing a signal. LiveKit
/// client-sdk-swift 2.16.0 (the version this app pins) does expose one:
/// ``Room/connectionState`` has a `.reconnecting` case, so the reconnect window
/// is read from the SDK. A drop that never recovers has no separate signal —
/// the room goes `.disconnected` and `MemorySessionController` returns to
/// `.idle` — so that transition is what marks the drop.
enum VoiceConnectionState: Equatable {
    /// No call is running, or the room is connected and healthy.
    case live
    /// The SDK is re-negotiating after a transient drop
    /// (`Room.connectionState == .reconnecting`).
    case reconnecting
    /// The room dropped and did not come back: the controller is idle again, so
    /// the voice bar has to explain the return to the connect screen.
    case dropped

    /// Whether the voice bar has anything to say.
    var isVisible: Bool {
        self != .live
    }

    /// Resolves the state the voice bar should show.
    ///
    /// `latched` is the state already on screen. A `dropped` latch survives the
    /// idle phase it was detected in, so the notice stays up until `start()` or
    /// an explicit `endSession()` clears it; a hang-up therefore never looks
    /// like a drop, because `endSession()` clears the latch before the room's
    /// own disconnect events arrive.
    static func resolved(
        phase: MemorySessionController.Phase,
        roomState: ConnectionState,
        latched: VoiceConnectionState
    ) -> VoiceConnectionState {
        switch phase {
        case .idle, .failed:
            return latched == .dropped ? .dropped : .live
        case .connecting:
            return .live
        case .connected:
            switch roomState {
            case .reconnecting:
                return .reconnecting
            case .connecting:
                // A full reconnect re-enters `.connecting` before it is back:
                // keep the strip instead of blinking it away.
                return latched == .reconnecting ? .reconnecting : .live
            case .disconnected, .disconnecting:
                return .dropped
            case .connected:
                return .live
            }
        }
    }
}
