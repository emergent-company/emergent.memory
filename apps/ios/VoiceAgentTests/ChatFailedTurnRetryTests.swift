import Foundation
@testable import Memory
import Testing

/// Retry on a failed-turn card: the edited draft is what leaves, and the
/// composer is cleared only when the send was actually taken (`#1742`).
@MainActor
struct ChatFailedTurnRetryTests {
    private func failed(_ text: String) -> HTTPChatTransport.FailedTurn {
        HTTPChatTransport.FailedTurn(messageText: text, errorMessage: "request failed")
    }

    @Test func sendsTheEditedDraftRatherThanTheFrozenTurn() {
        var sent: [String] = []
        let remaining = ChatFailedTurnRetry.run(
            composerText: "hello, edited",
            failedTurn: failed("hello"),
            send: {
                sent.append($0)
                return true
            }
        )

        #expect(sent == ["hello, edited"])
        #expect(remaining.isEmpty)
    }

    @Test func clearsTheComposerOnceTheSendIsTaken() {
        let remaining = ChatFailedTurnRetry.run(
            composerText: "hello again",
            failedTurn: failed("hello"),
            send: { _ in true }
        )

        #expect(remaining.isEmpty)
    }

    @Test func keepsTheDraftWhenTheSendIsRefused() {
        let remaining = ChatFailedTurnRetry.run(
            composerText: "hello, edited",
            failedTurn: failed("hello"),
            send: { _ in false }
        )

        #expect(remaining == "hello, edited")
    }

    @Test func fallsBackToTheFailedTurnWhenTheComposerIsEmpty() {
        var sent: [String] = []
        let remaining = ChatFailedTurnRetry.run(
            composerText: " \n ",
            failedTurn: failed("hello"),
            send: {
                sent.append($0)
                return true
            }
        )

        #expect(sent == ["hello"])
        #expect(remaining.isEmpty)
    }

    @Test func sendsNothingWhenNeitherCarriesText() {
        var sends = 0
        let remaining = ChatFailedTurnRetry.run(
            composerText: "  ",
            failedTurn: failed(""),
            send: { _ in
                sends += 1
                return true
            }
        )

        #expect(sends == 0)
        #expect(remaining == "  ")
    }

    @Test func doesNothingWithoutAFailedTurn() {
        var sends = 0
        let remaining = ChatFailedTurnRetry.run(
            composerText: "typed after the card went",
            failedTurn: nil,
            send: { _ in
                sends += 1
                return true
            }
        )

        #expect(sends == 0)
        #expect(remaining == "typed after the card went")
    }
}
