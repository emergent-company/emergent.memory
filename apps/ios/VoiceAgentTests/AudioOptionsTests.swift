import Combine
import Foundation
import LiveKit
@testable import Memory
import SwiftUI
import Testing
import UIKit

/// A microphone with no audio device behind it: it can reject any apply, which
/// is the one thing a real `LocalAudioTrack` cannot do in a test.
@MainActor
private final class FakeMicrophone: MicrophoneTrackApplying {
    var hasMicrophoneTrack = true
    var errorToThrow: Swift.Error?
    private(set) var appliedOptions: [AudioProcessingOptions] = []
    private let changes = PassthroughSubject<Void, Never>()

    var microphoneTrackChanges: AnyPublisher<Void, Never> {
        changes.eraseToAnyPublisher()
    }

    func applyAudioProcessingOptions(_ options: AudioProcessingOptions) throws {
        if let errorToThrow {
            throw errorToThrow
        }
        appliedOptions.append(options)
    }

    /// Simulates a microphone track appearing or being replaced, which is what
    /// `LocalMediaModel` publishes on refresh.
    func trackChanged() {
        changes.send(())
    }
}

private struct ProcessingUnavailable: LocalizedError {
    var errorDescription: String? {
        "Platform voice processing is unavailable on this device."
    }
}

/// Covers the audio-options apply-error path (P7.3, issue #1741).
///
/// A real `LocalAudioTrack` cannot be created without an audio device, so the
/// old code could never fail to apply in a test: `applyError` and the sheet's
/// error row were unreachable. `MicrophoneTrackApplying` is the seam that makes
/// the failure a value a test can produce.
@MainActor
struct AudioOptionsTests {
    /// The failure the sheet renders: the apply is reported, the sheet is told
    /// to stay open, and nothing was applied.
    @Test func applyFailureIsSurfacedAndKeepsTheSheetOpen() {
        let microphone = FakeMicrophone()
        microphone.errorToThrow = ProcessingUnavailable()
        let options = AudioOptions(tracks: microphone)

        let mayDismiss = options.apply(.platform)

        #expect(options.voiceProcessingMode == .platform)
        #expect(options.applyError != nil)
        #expect(!mayDismiss)
        #expect(microphone.appliedOptions.isEmpty)
    }

    /// A later successful apply clears the stale error, so the sheet closes and
    /// the error row does not linger.
    @Test func successfulApplyClearsAnEarlierErrorAndMayDismiss() {
        let microphone = FakeMicrophone()
        microphone.errorToThrow = ProcessingUnavailable()
        let options = AudioOptions(tracks: microphone)
        options.apply(.platform)

        microphone.errorToThrow = nil
        let mayDismiss = options.apply(.software)

        #expect(options.applyError == nil)
        #expect(mayDismiss)
        #expect(microphone.appliedOptions.count == 1)
    }

    /// Selecting a mode before the microphone is enabled stores it for the next
    /// publish; it is not an apply failure and the sheet may close.
    @Test func selectionWithoutATrackIsStoredNotFailed() {
        let microphone = FakeMicrophone()
        microphone.hasMicrophoneTrack = false
        let options = AudioOptions(tracks: microphone)

        let mayDismiss = options.apply(.software)

        #expect(options.voiceProcessingMode == .software)
        #expect(options.applyError == nil)
        #expect(mayDismiss)
        #expect(microphone.appliedOptions.isEmpty)
    }

    /// The stored selection is applied when a microphone track finally appears
    /// (pre-connect audio starting to capture), and a rejection there surfaces
    /// as the same apply error.
    @Test func anAppearingTrackAppliesTheStoredSelection() {
        let microphone = FakeMicrophone()
        microphone.hasMicrophoneTrack = false
        let options = AudioOptions(tracks: microphone)
        options.apply(.software)
        #expect(microphone.appliedOptions.isEmpty)

        microphone.hasMicrophoneTrack = true
        microphone.trackChanged()
        #expect(microphone.appliedOptions.count == 1)

        microphone.errorToThrow = ProcessingUnavailable()
        microphone.trackChanged()
        #expect(options.applyError != nil)
    }

    /// Automatic is the SDK default and is left alone when a track appears.
    @Test func automaticModeIsLeftToTheSDKWhenATrackAppears() {
        let microphone = FakeMicrophone()
        let options = AudioOptions(tracks: microphone)

        microphone.trackChanged()

        #expect(microphone.appliedOptions.isEmpty)
        #expect(options.applyError == nil)
    }

    /// The sheet must actually render the error: with the same mode and
    /// description, the row makes the laid-out popover taller. The app has no
    /// UI-test target, so this measures a real layout pass instead of grepping
    /// source.
    @Test func sheetRendersTheApplyError() {
        let microphone = FakeMicrophone()
        microphone.errorToThrow = ProcessingUnavailable()
        let options = AudioOptions(tracks: microphone)
        options.apply(.platform)
        #expect(options.applyError != nil)

        let failing = height(of: options)
        #expect(failing > 0)

        // Same mode and description, only the error row removed.
        microphone.errorToThrow = nil
        options.apply(.platform)
        #expect(options.applyError == nil)
        let withoutError = height(of: options)

        #expect(failing > withoutError + 10)
    }

    /// Runs a real SwiftUI layout pass over the sheet at a popover-like width.
    private func height(of options: AudioOptions) -> CGFloat {
        let host = UIHostingController(rootView: AudioOptionsSheet().environment(options))
        _ = host.view
        host.view.layoutIfNeeded()
        let fitted = host.sizeThatFits(in: CGSize(width: 390, height: CGFloat.greatestFiniteMagnitude))
        #expect(
            fitted.height > 0 && fitted.height < 10000,
            Comment(rawValue: "unexpected laid-out height \(fitted.height)")
        )
        return fitted.height
    }
}
