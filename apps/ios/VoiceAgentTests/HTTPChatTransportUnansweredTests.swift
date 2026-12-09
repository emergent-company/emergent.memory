import Foundation
@testable import Memory
import Testing

// MARK: - A turn that never showed a reply

/// What a turn leaves behind when the stream ends without a reply this client
/// could show, and what the view does with it (`emergent.memory#445`).
///
/// Split from `HTTPChatTransportFailureTests`, which owns the mid-stream drop:
/// this suite is about the turn that never started a reply at all. Every turn
/// uses `agentName: ""`, which skips the agent lookup, so no URLProtocol stub is
/// involved and the suites share no state.
@MainActor
struct HTTPChatTransportUnansweredTests {
    private func makeTransport(payloads: [String], error: Error? = nil) -> HTTPChatTransport {
        HTTPChatTransport(
            config: MemoryConfig(),
            stream: StubChatStream(payloads: payloads, error: error, recorder: nil),
            session: URLSession(configuration: .ephemeral)
        )
    }

    /// The reported bug: a stream that yields nothing leaves the working line
    /// spinning forever, because nothing ever starts the reply the finishing
    /// guard waits for. The turn has to settle, and the reply has to come from
    /// the record.
    @Test func aStreamThatEndsWithoutATokenSettlesAndIsHandedToTheView() async throws {
        let transcript = ChatSessionTranscriptStore()
        let activity = ChatActivityStore()
        let transport = makeTransport(payloads: [])

        let task = try #require(transport.send(
            "hello",
            conversationID: "c1",
            agentName: "",
            transcript: transcript,
            activity: activity
        ))
        await task.value

        // Settled: no working line, no busy composer.
        #expect(activity.isAwaitingFirstReply == false)
        #expect(activity.isGeneratingReply == false)
        #expect(transport.isStreaming == false)

        // Reported once, and waiting on the record for the answer.
        let unanswered = try #require(transport.unansweredTurn)
        #expect(transport.errorMessage == ChatTurnFailure.noReply)
        #expect(unanswered.failureMessage == ChatTurnFailure.noReply)
        #expect(unanswered.anchorMessageID == transcript.liveMessages.first?.id)
    }

    /// A `done` frame before any token is the same hole: the turn is over, and
    /// whatever it answered with exists only in the record.
    @Test func aDoneFrameBeforeAnyTokenIsAlsoRecoverable() async throws {
        let transcript = ChatSessionTranscriptStore()
        let activity = ChatActivityStore()
        let transport = makeTransport(payloads: [ChatStreamFixtures.meta, ChatStreamFixtures.done])

        let task = try #require(transport.send(
            "hello",
            conversationID: "c1",
            agentName: "",
            transcript: transcript,
            activity: activity
        ))
        await task.value

        #expect(activity.isAwaitingFirstReply == false)
        #expect(transport.unansweredTurn != nil)
    }

    /// A card-only answer is a finished turn, not a dropped one: it settles
    /// without a failure banner and without a pointless wait.
    @Test func aCardOnlyAnswerIsNotReportedAsADroppedTurn() async throws {
        let transcript = ChatSessionTranscriptStore()
        let activity = ChatActivityStore()
        let transport = makeTransport(payloads: [
            ChatStreamFixtures.meta,
            ChatStreamFixtures.surface,
            ChatStreamFixtures.done,
        ])

        let task = try #require(transport.send(
            "show me",
            conversationID: "c1",
            agentName: "",
            transcript: transcript,
            activity: activity
        ))
        await task.value

        #expect(activity.isAwaitingFirstReply == false)
        #expect(activity.isGeneratingReply == false)
        #expect(transport.unansweredTurn == nil)
        #expect(transport.errorMessage == nil)
    }

    /// A stream the server itself reported as failed is over: waiting on the
    /// record would spend the window on a reply that is never coming.
    @Test func aServerReportedFailureDoesNotWaitOnTheRecord() async throws {
        let transcript = ChatSessionTranscriptStore()
        let activity = ChatActivityStore()
        let transport = makeTransport(payloads: [ChatStreamFixtures.meta, ChatStreamFixtures.failure])

        let task = try #require(transport.send(
            "hello",
            conversationID: "c1",
            agentName: "",
            transcript: transcript,
            activity: activity
        ))
        await task.value

        #expect(activity.isAwaitingFirstReply == false)
        #expect(transport.unansweredTurn == nil)
        #expect(transport.errorMessage == "The agent run was interrupted.")
    }

    /// A request that never reached the gateway cannot have started a run, so
    /// the turn settles with its banner and no wait on the record.
    @Test func aRequestThatNeverReachedTheGatewayDoesNotWait() async throws {
        let transcript = ChatSessionTranscriptStore()
        let activity = ChatActivityStore()
        let transport = makeTransport(payloads: [], error: URLError(.cannotConnectToHost))

        let task = try #require(transport.send(
            "hello",
            conversationID: "c1",
            agentName: "",
            transcript: transcript,
            activity: activity
        ))
        await task.value

        #expect(activity.isAwaitingFirstReply == false)
        #expect(activity.isGeneratingReply == false)
        #expect(transport.unansweredTurn == nil)
        #expect(transport.errorMessage != nil)
    }

    /// Settling an unanswered turn removes the live half the record now covers,
    /// and clears only this turn's banner.
    @Test func settlingAnUnansweredTurnDropsItsLiveCopyAndBanner() async throws {
        let transcript = ChatSessionTranscriptStore()
        let activity = ChatActivityStore()
        let transport = makeTransport(payloads: [])

        let task = try #require(transport.send(
            "hello",
            conversationID: "c1",
            agentName: "",
            transcript: transcript,
            activity: activity
        ))
        await task.value
        #expect(transport.unansweredTurn != nil)
        #expect(activity.liveTurn != nil)

        transport.settleUnansweredTurn(in: transcript, activity: activity)

        #expect(transport.unansweredTurn == nil)
        #expect(transport.errorMessage == nil)
        // The record supplies the user turn now, and the empty live turn is gone.
        #expect(transcript.liveMessages.isEmpty)
        #expect(activity.liveTurn == nil)
    }
}

// MARK: - Whether to wait on the record

/// Which turn endings can leave a reply in Memory (`emergent.memory#445`).
/// Waiting on the ones that cannot is a bounded poll spent on nothing.
struct ChatTurnFailureWaitingTests {
    @Test func aTurnThatStreamedAFrameIsWaitable() {
        #expect(ChatTurnFailure.isWorthWaiting(for: nil, sawFrame: true))
        // The connection existed and broke: the detached run may still be going.
        #expect(ChatTurnFailure.isWorthWaiting(for: URLError(.networkConnectionLost), sawFrame: true))
        #expect(ChatTurnFailure.isWorthWaiting(for: GatewayError.transport("dropped"), sawFrame: true))
    }

    /// An accepted turn whose events were all empty: the reported case, and the
    /// stream ended, so there is a record to wait for.
    @Test func aCleanEndWithoutAFrameIsWaitable() {
        #expect(ChatTurnFailure.isWorthWaiting(for: nil, sawFrame: false))
    }

    /// The gateway answered 2xx and then the socket died before any frame — a
    /// phone locking or losing Wi-Fi a second into the turn. The run is with
    /// Memory, so this waits for the record instead of asking for a resend
    /// (which would run the turn twice).
    @Test func anAcceptedStreamThatDiedBeforeAFrameIsWaitable() {
        let interrupted = GatewayError.streamInterrupted("The network connection was lost.")
        #expect(ChatTurnFailure.isWorthWaiting(for: interrupted, sawFrame: false))
        #expect(ChatTurnFailure.mayHaveBeenAccepted(interrupted))
        // ...and it is reported as the wait, not as the socket error.
        #expect(ChatTurnFailure.message(for: interrupted) == ChatTurnFailure.noReply)

        // The same loss can surface as a URL error when the socket dies before
        // the response head is read: there is no frame and no GatewayError, but
        // the turn may still be with Memory.
        let lost = URLError(.networkConnectionLost)
        #expect(ChatTurnFailure.isWorthWaiting(for: lost, sawFrame: false))
        #expect(ChatTurnFailure.mayHaveBeenAccepted(lost))
    }

    /// Nothing reached the gateway, so no run exists and no reply is recorded.
    @Test func aConnectionThatNeverOpenedIsNotWaitable() {
        #expect(ChatTurnFailure.isWorthWaiting(for: URLError(.cannotConnectToHost), sawFrame: false) == false)
        #expect(ChatTurnFailure.isWorthWaiting(for: URLError(.notConnectedToInternet), sawFrame: false) == false)
        #expect(ChatTurnFailure.isWorthWaiting(for: GatewayError.transport("unreachable"), sawFrame: false) == false)
    }

    @Test func aRefusedOrUnreadableResponseIsNotWaitable() {
        #expect(ChatTurnFailure.isWorthWaiting(for: GatewayError.httpStatus(401, nil), sawFrame: false) == false)
        #expect(ChatTurnFailure.isWorthWaiting(for: GatewayError.invalidConfiguration("no URL"), sawFrame: false) == false)
        #expect(ChatTurnFailure.isWorthWaiting(for: GatewayError.decode("bad body"), sawFrame: false) == false)
    }
}
