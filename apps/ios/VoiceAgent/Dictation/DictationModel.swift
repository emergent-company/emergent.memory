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

        /// Reads the composer's live text, so a partial splices over only the
        /// transcription the model owns instead of rewriting a frozen baseline.
        /// Set by the composer; nil (tests) falls back to ``baseline``.
        @ObservationIgnored var currentText: (() -> String)?

        @ObservationIgnored private let source: DictationSource
        @ObservationIgnored private let requestSpeechAuthorization: @MainActor () async -> Bool
        @ObservationIgnored private let requestRecordPermission: @MainActor () async -> Bool

        /// The composer text when dictation started; the splice anchor when no
        /// live `currentText` reader is wired (tests).
        private var baseline = ""

        /// The trailing transcription segment the model owns, so a new partial
        /// replaces only this suffix in the live text (preserving user edits)
        /// rather than rewriting the whole composer.
        private var lastTail = ""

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
            lastTail = ""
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

        /// Appends a partial (cumulative) transcription into the composer.
        ///
        /// The model owns only the trailing transcription segment (`lastTail`):
        /// it splices the new partial over the previous segment in the *live*
        /// composer text, so a mid-recording edit survives and text the user
        /// already sent is never re-inserted. When the previous segment is no
        /// longer at the end (the user edited the transcription or sent the
        /// message), the model appends instead of clobbering.
        private func append(_ partial: String) {
            guard state == .recording else { return }
            let current = currentText?() ?? baseline
            let base = lastTail.isEmpty || !current.hasSuffix(lastTail)
                ? current
                : String(current.dropLast(lastTail.count))
            lastTail = partial
            let separator = base.isEmpty || base.hasSuffix(" ") ? "" : " "
            onTranscription?(base + separator + partial)
        }

        /// Recognition ended on its own (final result). The source has already
        /// cleaned up; the composer keeps the transcribed text.
        private func recognitionEnded() {
            guard state == .recording else { return }
            state = .idle
        }
    }
#endif
