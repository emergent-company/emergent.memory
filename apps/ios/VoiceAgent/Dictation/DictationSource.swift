#if os(iOS)
    import Foundation

    /// A source of on-device speech transcriptions for the composer's dictation.
    ///
    /// The real implementation drives `SFSpeechRecognizer` + `AVAudioEngine` on
    /// the microphone (``SpeechRecognizerSource``); tests inject a fake that
    /// emits partial strings with no audio, so the append/state machine runs
    /// hermetically without a recognizer or a microphone.
    @MainActor
    protocol DictationSource: AnyObject {
        /// Starts capturing and transcribing, calling `onPartial` as words
        /// arrive. Throws ``DictationError/unavailable`` when the device cannot
        /// transcribe.
        func start() async throws
        /// Stops capturing and transcribing, restoring the prior audio session.
        func stop()
        /// Called with each partial (cumulative) transcription. Main-actor
        /// isolated, so a source hops its SDK callback before invoking it.
        var onPartial: ((String) -> Void)? { get set }
        /// Called when recognition ends on its own (final result or failure).
        var onEnded: (() -> Void)? { get set }
    }

    /// Why dictation could not start, beyond a permission denial.
    enum DictationError: Error {
        /// Speech recognition is not available on this device/locale.
        case unavailable
    }
#endif
