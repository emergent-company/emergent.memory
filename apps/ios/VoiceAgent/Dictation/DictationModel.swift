#if os(iOS)
    import AVFAudio
    import Foundation
    import Speech

    /// The composer's on-device dictation: permission, audio-session handoff, and
    /// the recording state machine, driven by an injected transcription source.
    ///
    /// Dictation is offered only on text turns (the voice room holds the mic), so
    /// starting it never tears down a LiveKit session — it only reconfigures the
    /// `AVAudioSession` category, which the source restores on stop. Partial
    /// transcriptions append after the text present at start, into an editable
    /// composer binding, and are never sent.
    @MainActor
    @Observable
    final class DictationModel {
        /// Which permission the owner still needs to grant.
        enum Permission: Equatable, CustomStringConvertible {
            case speech
            case microphone

            var description: String {
                switch self {
                case .speech: "speech"
                case .microphone: "microphone"
                }
            }
        }

        /// The composer mic's three render states.
        enum State: Equatable, CustomStringConvertible {
            case idle
            case recording
            case denied(Permission)

            var description: String {
                switch self {
                case .idle: "idle"
                case .recording: "recording"
                case let .denied(permission): "denied(\(permission))"
                }
            }
        }

        private(set) var state: State = .idle

        /// Writes the transcription back to the composer binding. Set by the
        /// composer; the model never sends anything itself.
        @ObservationIgnored var onTranscription: ((String) -> Void)?

        @ObservationIgnored private let source: DictationSource
        @ObservationIgnored private let requestSpeechAuthorization: @MainActor () async -> Bool
        @ObservationIgnored private let requestRecordPermission: @MainActor () async -> Bool

        /// The composer text when dictation started; partials append after it.
        private var baseline = ""

        /// Set for the duration of `start()`. Across its two `await` permission
        /// checks the model is still `.idle`, so a fast double-tap that re-enters
        /// `start()` here would spin up a second source and orphan the first.
        /// The guard makes any concurrent second `start()` a no-op.
        @ObservationIgnored private var isStarting = false

        init(
            source: DictationSource,
            requestSpeechAuthorization: @escaping @MainActor () async -> Bool = {
                await withCheckedContinuation { continuation in
                    SFSpeechRecognizer.requestAuthorization { status in
                        continuation.resume(returning: status == .authorized)
                    }
                }
            },
            requestRecordPermission: @escaping @MainActor () async -> Bool = {
                await AVAudioApplication.requestRecordPermission()
            }
        ) {
            self.source = source
            self.requestSpeechAuthorization = requestSpeechAuthorization
            self.requestRecordPermission = requestRecordPermission
            source.onPartial = { [weak self] partial in
                self?.append(partial)
            }
            source.onEnded = { [weak self] in
                self?.recognitionEnded()
            }
        }

        convenience init() {
            self.init(source: SpeechRecognizerSource())
        }

        /// The mic button: stop while recording, otherwise (re)start. A denied
        /// tap re-requests, so a grant made in Settings resumes on return.
        func toggle(baseline: String) async {
            switch state {
            case .recording:
                stop()
            case .idle, .denied:
                await start(baseline: baseline)
            }
        }

        /// Requests speech + microphone permission (speech first — its denial is
        /// the headline in the hint), then starts the source.
        func start(baseline: String) async {
            guard !isStarting else { return }
            isStarting = true
            defer { isStarting = false }
            guard await requestSpeechAuthorization() else {
                state = .denied(.speech)
                return
            }
            guard await requestRecordPermission() else {
                state = .denied(.microphone)
                return
            }
            self.baseline = baseline
            do {
                try await source.start()
                state = .recording
            } catch {
                // A device without speech recognition reads as the speech case:
                // the same "needs Speech Recognition" hint names the way forward.
                state = .denied(.speech)
            }
        }

        /// Stops dictation, leaving whatever was transcribed in the composer.
        func stop() {
            guard state == .recording else { return }
            state = .idle
            source.stop()
        }

        /// Appends a partial (cumulative) transcription after the baseline text.
        private func append(_ partial: String) {
            guard state == .recording else { return }
            let combined = baseline.isEmpty ? partial : baseline + " " + partial
            onTranscription?(combined)
        }

        /// Recognition ended on its own (final result). The source has already
        /// cleaned up; the composer keeps the transcribed text.
        private func recognitionEnded() {
            guard state == .recording else { return }
            state = .idle
        }
    }
#endif
