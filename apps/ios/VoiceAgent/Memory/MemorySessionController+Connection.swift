import Foundation
import LiveKit

extension MemorySessionController {
    /// Applies the LiveKit room's connection state to the voice bar.
    ///
    /// `Session.isConnected` deliberately counts `.reconnecting` as connected,
    /// so the controller never saw a transient drop; it only noticed the final
    /// `.disconnected` and silently returned to idle. Reading the room directly
    /// keeps the reconnect window visible and turns a room that never came back
    /// into a `dropped` notice instead of a silent jump to the connect screen.
    ///
    /// Returns the resolved state so the caller (which owns the private `phase`
    /// setter) can return to idle when the room dropped for good.
    @discardableResult
    func syncVoiceConnection() -> VoiceConnectionState {
        let roomState = session.room.connectionState
        let next = VoiceConnectionState.resolved(
            phase: phase,
            roomState: roomState,
            latched: voiceConnection
        )
        guard next != voiceConnection else { return next }
        if next == .reconnecting {
            TraceLog.log("connection_reconnecting", room: session.room.name ?? "")
        } else if next == .dropped {
            TraceLog.log(
                "connection_dropped",
                ["state": String(describing: roomState)],
                room: session.room.name ?? ""
            )
            Log.session.error("voice connection dropped")
        }
        voiceConnection = next
        return next
    }
}
