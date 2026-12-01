import Combine
import LiveKit
import SwiftUI

/// Selects which implementation handles microphone voice processing
/// (echo cancellation, noise suppression, and auto gain control).
enum VoiceProcessingMode: CaseIterable, Identifiable {
    /// Prefer Apple voice processing when available and fall back to
    /// WebRTC software processing. This is the SDK default.
    case automatic
    /// Use Apple voice processing only. Applying fails when it is not available.
    case platform
    /// Use WebRTC software processing. Turns off Apple voice processing
    /// for the microphone.
    case software

    var id: Self {
        self
    }
}

/// Stores the selected audio options and applies them to the local microphone.
///
/// A selection made before connecting is applied as soon as the microphone
/// track is created, so it takes effect when the microphone is published.
/// Changing the selection during a call updates the live track.
///
/// To guarantee that the very first captured frames already use custom
/// processing options, pass them as room defaults instead. See the comment
/// on `RoomOptions` in `VoiceAgentApp`.
@MainActor
@Observable
final class AudioOptions {
    private(set) var voiceProcessingMode: VoiceProcessingMode = .automatic

    /// The last error from applying the selection, if any.
    private(set) var applyError: Swift.Error?

    @ObservationIgnored private let tracks: any MicrophoneTrackApplying
    @ObservationIgnored private var cancellable: AnyCancellable?

    init(tracks: any MicrophoneTrackApplying) {
        self.tracks = tracks
        // Apply the stored selection whenever a new microphone track appears,
        // e.g. when pre-connect audio starts capturing.
        cancellable = tracks.microphoneTrackChanges
            .sink { [weak self] _ in
                guard let self, voiceProcessingMode != .automatic else { return }
                applyToCurrentTrack()
            }
    }

    /// The selected mode as SDK processing options.
    /// All processing components stay enabled, only the implementation changes.
    var processingOptions: AudioProcessingOptions {
        switch voiceProcessingMode {
        case .automatic:
            AudioProcessingOptions()
        case .platform:
            AudioProcessingOptions(
                echoCancellationMode: .platform,
                autoGainControlMode: .platform,
                noiseSuppressionMode: .platform
            )
        case .software:
            AudioProcessingOptions(
                echoCancellation: true,
                autoGainControl: true,
                noiseSuppression: true,
                highpassFilter: false,
                echoCancellationMode: .software,
                autoGainControlMode: .software,
                noiseSuppressionMode: .software
            )
        }
    }

    /// Applies the given mode to the local microphone.
    ///
    /// Without a track the selection is stored and applied on the next publish,
    /// which is not a failure.
    ///
    /// Returns whether the selection took effect, so the options sheet can stay
    /// open on failure: dismissing it would hide the only feedback the user
    /// gets about the rejected mode.
    @discardableResult
    func apply(_ mode: VoiceProcessingMode) -> Bool {
        voiceProcessingMode = mode
        applyError = nil
        guard tracks.hasMicrophoneTrack else { return true }
        applyToCurrentTrack()
        return applyError == nil
    }

    /// Applies the stored selection to the live track, recording any failure.
    private func applyToCurrentTrack() {
        do {
            try tracks.applyAudioProcessingOptions(processingOptions)
            applyError = nil
        } catch {
            applyError = error
        }
    }
}
