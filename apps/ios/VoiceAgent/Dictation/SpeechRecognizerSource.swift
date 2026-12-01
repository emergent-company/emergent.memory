#if os(iOS)
    import AVFAudio
    import Foundation
    import Speech

    /// Real on-device dictation: a `SFSpeechRecognizer` fed by an `AVAudioEngine`
    /// tap on the microphone, streaming partial transcriptions to the model.
    ///
    /// The source owns the audio-session handoff. Starting saves the prior
    /// category and takes `.record` (never touching the LiveKit `Session`, so a
    /// text turn cannot tear a call down); stopping restores it.
    @MainActor
    final class SpeechRecognizerSource: DictationSource {
        var onPartial: ((String) -> Void)?
        var onEnded: (() -> Void)?

        private let recognizer: SFSpeechRecognizer?

        /// Whether the recognizer can transcribe on-device. Injectable so a
        /// test can assert the "on-device only" contract without a real
        /// recognizer; defaults to the recognizer's own capability.
        private let supportsOnDevice: () -> Bool

        /// Fed from the audio thread (`installTap`) and torn down on the main
        /// actor. `SFSpeechAudioBufferRecognitionRequest.append(_:)` is
        /// documented thread-safe, and the lifecycle (set before the engine
        /// starts, cleared after the tap is removed and the engine stopped)
        /// orders the access. That cross-thread handoff is the one
        /// `nonisolated(unsafe)` boundary the AVFoundation API requires.
        private nonisolated(unsafe) var request: SFSpeechAudioBufferRecognitionRequest?

        private var engine: AVAudioEngine?
        private var task: SFSpeechRecognitionTask?
        /// Whether the input tap was installed; `removeTap` on a tap that never
        /// ran is not a no-op in AVFAudio, so teardown removes it only when set.
        private var tapInstalled = false

        private var priorCategory: AVAudioSession.Category?
        private var priorMode: AVAudioSession.Mode?
        private var priorOptions: AVAudioSession.CategoryOptions?

        init(supportsOnDevice: (() -> Bool)? = nil) {
            let recognizer = SFSpeechRecognizer()
            self.recognizer = recognizer
            self.supportsOnDevice = supportsOnDevice ?? { recognizer?.supportsOnDeviceRecognition ?? false }
        }

        func start() async throws {
            guard let recognizer, recognizer.isAvailable else {
                throw DictationError.unavailable
            }
            // Dictation must stay on-device: refuse before touching the mic or
            // the audio session if the recognizer would transcribe server-side.
            guard supportsOnDevice() else {
                throw DictationError.unavailable
            }

            let session = AVAudioSession.sharedInstance()
            priorCategory = session.category
            priorMode = session.mode
            priorOptions = session.categoryOptions

            let audioEngine = AVAudioEngine()
            let request = SFSpeechAudioBufferRecognitionRequest()
            request.shouldReportPartialResults = true
            request.requiresOnDeviceRecognition = true
            // Publish both before the engine starts: the tap reads `request` off
            // the audio thread, so it must be non-nil before the first buffer.
            engine = audioEngine
            self.request = request

            do {
                try session.setCategory(.record, mode: .measurement, options: .duckOthers)
                try session.setActive(true, options: .notifyOthersOnDeactivation)

                let inputNode = audioEngine.inputNode
                let recordingFormat = inputNode.outputFormat(forBus: 0)
                inputNode.installTap(onBus: 0, bufferSize: 1024, format: recordingFormat) { [weak self] buffer, _ in
                    self?.request?.append(buffer)
                }
                tapInstalled = true
                audioEngine.prepare()
                try audioEngine.start()
            } catch {
                if tapInstalled {
                    audioEngine.inputNode.removeTap(onBus: 0)
                    tapInstalled = false
                }
                engine = nil
                self.request = nil
                deactivateSession()
                throw error
            }

            task = recognizer.recognitionTask(with: request) { [weak self] result, error in
                let text = result?.bestTranscription.formattedString ?? ""
                let isFinal = result?.isFinal ?? false
                Task { @MainActor [weak self] in
                    guard let self else { return }
                    if !text.isEmpty {
                        onPartial?(text)
                    }
                    if isFinal || error != nil {
                        finish()
                    }
                }
            }
        }

        func stop() {
            finish()
        }

        /// Idempotent teardown: end the task, remove the tap, stop the engine,
        /// and restore the prior audio-session category. A final result and a
        /// subsequent user stop both route here, so a second pass is a no-op.
        private func finish() {
            guard task != nil || engine != nil else { return }
            task?.finish()
            task = nil
            if tapInstalled {
                engine?.inputNode.removeTap(onBus: 0)
                tapInstalled = false
            }
            engine?.stop()
            engine = nil
            request = nil
            deactivateSession()
            onEnded?()
        }

        private func deactivateSession() {
            let session = AVAudioSession.sharedInstance()
            // A live voice call owns the session (.playAndRecord): leaving
            // dictation must not take it inactive or restore over the call.
            // Guard on real session state, not the mic-button heuristic, so a
            // surface that supplies both callbacks while a room is connected
            // can't tear the call's category down.
            if session.category != .playAndRecord {
                try? session.setActive(false, options: .notifyOthersOnDeactivation)
                if let priorCategory {
                    try? session.setCategory(priorCategory, mode: priorMode ?? .default, options: priorOptions ?? [])
                }
            }
            priorCategory = nil
            priorMode = nil
            priorOptions = nil
        }
    }
#endif
