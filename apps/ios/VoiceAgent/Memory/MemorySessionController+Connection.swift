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
    func syncVoiceConnection() {
        let roomState = session.room.connectionState
        let next = VoiceConnectionState.resolved(
            phase: phase,
            roomState: roomState,
            latched: voiceConnection
        )
        if next == .dropped, phase == .connected {
            // The room is gone and the controller would otherwise just go
            // idle. Latch the notice before the idle transition so the voice
            // bar can explain it.
            TraceLog.log(
                "connection_dropped",
                ["state": String(describing: roomState)],
                room: session.room.name ?? ""
            )
            Log.session.error("voice connection dropped")
            phase = .idle
        }
        guard next != voiceConnection else { return }
        if next == .reconnecting {
            TraceLog.log("connection_reconnecting", room: session.room.name ?? "")
        }
        voiceConnection = next
    }
}
