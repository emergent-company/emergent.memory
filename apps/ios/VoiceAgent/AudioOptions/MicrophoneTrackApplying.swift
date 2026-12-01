import Combine
import LiveKit

/// The live-microphone surface ``AudioOptions`` drives.
///
/// `LocalMediaModel` is the production conformance. The seam exists because a
/// real `LocalAudioTrack` cannot be created without an audio device: the
/// options could never fail to apply in a test, so ``AudioOptions/applyError``
/// and the sheet's error row stayed unreachable (issue #1741). With this
/// protocol a test can supply a microphone that rejects the options.
@MainActor
protocol MicrophoneTrackApplying: AnyObject {
    /// Whether a microphone track exists for the options to be applied to.
    ///
    /// Before the microphone is enabled there is none; the selection is then
    /// stored and applied when a track appears.
    var hasMicrophoneTrack: Bool { get }

    /// Emits whenever a microphone track becomes available (created or
    /// replaced). A track going away is not emitted: there is nothing to apply
    /// to until the next one appears.
    var microphoneTrackChanges: AnyPublisher<Void, Never> { get }

    /// Applies `options` to the live microphone track.
    ///
    /// Throws when the track rejects them, which is what populates
    /// ``AudioOptions/applyError`` and renders the sheet's error row.
    func applyAudioProcessingOptions(_ options: AudioProcessingOptions) throws
}

extension LocalMediaModel: MicrophoneTrackApplying {
    var hasMicrophoneTrack: Bool {
        microphoneTrack != nil
    }

    var microphoneTrackChanges: AnyPublisher<Void, Never> {
        $microphoneTrack
            .map { $0 as? LocalAudioTrack }
            .removeDuplicates { $0 === $1 }
            .compactMap(\.self)
            .map { _ in () }
            .eraseToAnyPublisher()
    }

    func applyAudioProcessingOptions(_ options: AudioProcessingOptions) throws {
        // Only a local track can carry local processing options; a remote or
        // non-audio publication is ignored, as before.
        guard let track = microphoneTrack as? LocalAudioTrack else { return }
        try track.setAudioProcessingOptions(options)
    }
}
