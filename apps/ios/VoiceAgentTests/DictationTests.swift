import Foundation
@testable import Memory
import SwiftUI
import Testing
import UIKit

#if os(iOS)

    /// A mutable permission flag captured by reference, so a test can flip a
    /// permission between two `start` calls without the compiler flagging the
    /// captured `var` as "mutated after capture" by the `@Sendable` closure.
    @MainActor
    private final class PermissionFlag {
        var authorized = false
    }

    /// A hermetic transcription source: no recognizer, no microphone, no audio
    /// session — just the partials a test emits by hand.
    @MainActor
    private final class FakeDictationSource: DictationSource {
        var onPartial: ((String) -> Void)?
        var onEnded: (() -> Void)?

        private(set) var didStart = false
        private(set) var startCount = 0
        private(set) var didStop = false
        var errorToThrow: DictationError?

        func start() async throws {
            didStart = true
            startCount += 1
            if let errorToThrow {
                throw errorToThrow
            }
        }

        func stop() {
            didStop = true
        }

        func emit(_ partial: String) {
            onPartial?(partial)
        }

        func end() {
            onEnded?()
        }
    }

    /// Dictation is stream-into-text, never auto-send: the model feeds partial
    /// transcriptions back to the composer binding and owns no send surface.
    @MainActor
    struct DictationModelTests {
        @Test func appendsPartialsAfterBaselineWithoutSending() async {
            let source = FakeDictationSource()
            let model = DictationModel(
                source: source,
                requestSpeechAuthorization: { true },
                requestRecordPermission: { true }
            )
            var received: [String] = []
            model.onTranscription = { received.append($0) }

            await model.start(baseline: "Draft")
            #expect(model.state == .recording)
            #expect(source.didStart)

            source.emit("the release")
            source.emit("the release note")
            #expect(received == ["Draft the release", "Draft the release note"])

            // The only output is the composer text; nothing is sent or stopped.
            #expect(source.didStop == false)
            #expect(model.state == .recording)
        }

        @Test func emptyBaselineAppendsPartialVerbatim() async {
            let source = FakeDictationSource()
            let model = DictationModel(
                source: source,
                requestSpeechAuthorization: { true },
                requestRecordPermission: { true }
            )
            var received: String?
            model.onTranscription = { received = $0 }

            await model.start(baseline: "")
            source.emit("hello")
            #expect(received == "hello")
        }

        @Test func refusesSpeechDenialFirst() async {
            let source = FakeDictationSource()
            let model = DictationModel(
                source: source,
                requestSpeechAuthorization: { false },
                requestRecordPermission: { true }
            )
            await model.start(baseline: "")
            #expect(model.state == .denied(.speech))
            #expect(source.didStart == false)
        }

        @Test func refusesMicrophoneDenialAfterSpeech() async {
            let source = FakeDictationSource()
            let model = DictationModel(
                source: source,
                requestSpeechAuthorization: { true },
                requestRecordPermission: { false }
            )
            await model.start(baseline: "")
            #expect(model.state == .denied(.microphone))
        }

        @Test func unavailableSourceReadsAsSpeechDenial() async {
            let source = FakeDictationSource()
            source.errorToThrow = .unavailable
            let model = DictationModel(
                source: source,
                requestSpeechAuthorization: { true },
                requestRecordPermission: { true }
            )
            await model.start(baseline: "")
            #expect(model.state == .denied(.speech))
        }

        @Test func stopRestoresIdleAndStopsSource() async {
            let source = FakeDictationSource()
            let model = DictationModel(
                source: source,
                requestSpeechAuthorization: { true },
                requestRecordPermission: { true }
            )
            await model.start(baseline: "")
            model.stop()
            #expect(model.state == .idle)
            #expect(source.didStop)
        }

        /// The lifecycle path (composer `.onDisappear` and `scenePhase != .active`)
        /// tears the mic down via `stop()`, and a second pass is a no-op so a late
        /// disappear/background is safe.
        @Test func lifecycleStopTearsDownAndIsIdempotent() async {
            let source = FakeDictationSource()
            let model = DictationModel(
                source: source,
                requestSpeechAuthorization: { true },
                requestRecordPermission: { true }
            )
            await model.start(baseline: "")
            #expect(model.state == .recording)

            model.stop()
            #expect(model.state == .idle)
            #expect(source.didStop)

            model.stop()
            #expect(model.state == .idle)
            #expect(source.didStop)
        }

        /// A sent message clears the composer binding; the next partial must not
        /// resurrect the already-sent text (the model splices over the live text,
        /// not a frozen baseline).
        @Test func doesNotReinsertSentText() async {
            let source = FakeDictationSource()
            let model = DictationModel(
                source: source,
                requestSpeechAuthorization: { true },
                requestRecordPermission: { true }
            )
            var current = "Draft"
            var received: String?
            model.currentText = { current }
            model.onTranscription = { received = $0 }

            await model.start(baseline: "Draft")
            source.emit("the release")
            #expect(received == "Draft the release")

            // The user sends; the binding clears.
            current = ""
            source.emit("a follow-up")
            #expect(received == "a follow-up")
        }

        /// An edit the user makes while the mic is live (to the text *before*
        /// the transcription tail) survives the next partial.
        @Test func preservesEditsToTheBaseline() async {
            let source = FakeDictationSource()
            let model = DictationModel(
                source: source,
                requestSpeechAuthorization: { true },
                requestRecordPermission: { true }
            )
            var current = "Draft"
            var received: String?
            model.currentText = { current }
            model.onTranscription = { received = $0 }

            await model.start(baseline: "Draft")
            source.emit("the release")
            #expect(received == "Draft the release")
            current = received ?? ""

            // The user retypes the leading word while still recording.
            current = "Notes the release"
            source.emit("the release note")
            #expect(received == "Notes the release note")
        }

        @Test func recognitionEndingRestoresIdle() async {
            let source = FakeDictationSource()
            let model = DictationModel(
                source: source,
                requestSpeechAuthorization: { true },
                requestRecordPermission: { true }
            )
            await model.start(baseline: "")
            source.end()
            #expect(model.state == .idle)
        }

        @Test func deniedTapReRequestsAfterGrant() async {
            let source = FakeDictationSource()
            let flag = PermissionFlag()
            let model = DictationModel(
                source: source,
                requestSpeechAuthorization: { flag.authorized },
                requestRecordPermission: { true }
            )
            await model.start(baseline: "")
            #expect(model.state == .denied(.speech))

            // Granting in Settings and returning re-requests on the next tap.
            flag.authorized = true
            await model.toggle(baseline: "")
            #expect(model.state == .recording)
        }

        /// A fast double-tap re-enters `start()` while the first is still parked
        /// on a permission `await` (state is `.idle`). The single-flight guard
        /// must make the second call a no-op instead of starting a second source.
        @Test func concurrentSecondStartIsANoOp() async {
            let source = FakeDictationSource()
            let model = DictationModel(
                source: source,
                requestSpeechAuthorization: {
                    await Task.yield()
                    return true
                },
                requestRecordPermission: { true }
            )
            async let first: Void = model.start(baseline: "")
            async let second: Void = model.start(baseline: "")
            _ = await (first, second)
            #expect(source.startCount == 1)
            #expect(model.state == .recording)
        }
    }

    /// The real source must refuse to start when the recognizer cannot transcribe
    /// on-device, so private audio never leaves the device.
    @MainActor
    struct SpeechRecognizerSourceTests {
        @Test func unavailableOnDeviceSupportThrows() async {
            let source = SpeechRecognizerSource(supportsOnDevice: { false })
            await #expect(throws: DictationError.self) {
                try await source.start()
            }
        }
    }

    /// Render smoke tests for the standalone dictation chrome, which (unlike the
    /// full composer) needs no LiveKit session or controller to host.
    @MainActor
    struct DictationViewTests {
        private let probeWidth: CGFloat = 200

        @Test func micButtonKeepsItsHitTarget() {
            let states: [DictationModel.State] = [.idle, .recording, .denied(.speech)]
            for state in states {
                let host = UIHostingController(
                    rootView: DictationMicButton(state: state, action: {})
                )
                _ = host.view
                let fitted = host.sizeThatFits(
                    in: CGSize(width: probeWidth, height: .greatestFiniteMagnitude)
                )
                #expect(fitted.width >= 44, "mic width at \(state)")
                #expect(fitted.height >= 44, "mic height at \(state)")
            }
        }

        @Test func recordingHintRenders() {
            let host = UIHostingController(
                rootView: DictationHint(state: .recording, onOpenSettings: {})
            )
            _ = host.view
            let fitted = host.sizeThatFits(
                in: CGSize(width: probeWidth, height: .greatestFiniteMagnitude)
            )
            #expect(fitted.height > 0)
        }

        /// The denied hint is the way-forward: it renders for both permission
        /// denials and carries the inline "Open Settings" action.
        @Test func deniedHintRendersForBothPermissions() {
            let permissions: [DictationModel.Permission] = [.speech, .microphone]
            for permission in permissions {
                let host = UIHostingController(
                    rootView: DictationHint(state: .denied(permission), onOpenSettings: {})
                )
                _ = host.view
                let fitted = host.sizeThatFits(
                    in: CGSize(width: probeWidth, height: .greatestFiniteMagnitude)
                )
                #expect(fitted.height > 0, "denied hint height for \(permission)")
            }
        }
    }

#endif
