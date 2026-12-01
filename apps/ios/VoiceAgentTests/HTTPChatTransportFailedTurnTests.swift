import Foundation
@testable import Memory
import Testing

// MARK: - Failed turn (the failure card's state)

/// The state an outright failure leaves behind for the failure card: the draft to
/// restore and the error to explain. These have no record to wait for — a refused
/// request, or a `serverFailed` frame — unlike the recoverable drops
/// `HTTPChatTransportFailureTests` covers.
///
/// Shares the `SequencedChatStream`/`StubTurn` and `StubChatStream` fixtures with
/// the other suites; nothing here touches the URLProtocol stub (`agentName: ""`
/// skips the agent lookup).
@MainActor
struct HTTPChatTransportFailedTurnTests {
    private func makeTransport(payloads: [String], error: Error? = nil) -> HTTPChatTransport {
        HTTPChatTransport(
            config: MemoryConfig(),
            stream: StubChatStream(payloads: payloads, error: error, recorder: nil),
            session: URLSession(configuration: .ephemeral)
        )
    }

    /// A refused request has no run to wait for, so it raises a failed turn that
    /// carries the draft the composer must restore, not an interrupted drop.
    @Test func aRefusedRequestRaisesAFailedTurnWithTheDraft() async throws {
        let transcript = ChatSessionTranscriptStore()
        let activity = ChatActivityStore()
        let transport = makeTransport(
            payloads: [],
            error: GatewayError.httpStatus(401, "Chat returned HTTP 401: session_required")
        )

        let task = try #require(transport.send(
            "hello",
            conversationID: "c1",
            agentName: "",
            transcript: transcript,
            activity: activity
        ))
        await task.value

        let failed = try #require(transport.failedTurn)
        #expect(failed.messageText == "hello")
        #expect(failed.errorMessage.contains("credential was rejected"))
        // An outright failure, not a drop: nothing is handed to the wait paths.
        #expect(transport.interruptedTurn == nil)
        #expect(transport.unansweredTurn == nil)
    }

    /// A `serverFailed` frame (the run failed server-side) is retryable the same
    /// way: it carries the draft and the server's message.
    @Test func aServerFailedFrameRaisesAFailedTurn() async throws {
        let transcript = ChatSessionTranscriptStore()
        let activity = ChatActivityStore()
        let transport = makeTransport(payloads: [ChatStreamFixtures.failure])

        let task = try #require(transport.send(
            "and again",
            conversationID: "c1",
            agentName: "",
            transcript: transcript,
            activity: activity
        ))
        await task.value

        let failed = try #require(transport.failedTurn)
        #expect(failed.messageText == "and again")
        #expect(failed.errorMessage == "The agent run was interrupted.")
        #expect(transport.interruptedTurn == nil)
        #expect(transport.unansweredTurn == nil)
    }

    /// A stream that drops mid-reply is a recoverable drop, not an outright
    /// failure: it must not raise a failed turn (no Retry, no draft restore).
    @Test func aCutOffStreamDoesNotRaiseAFailedTurn() async throws {
        let transcript = ChatSessionTranscriptStore()
        let activity = ChatActivityStore()
        let transport = makeTransport(
            payloads: [ChatStreamFixtures.meta, ChatStreamFixtures.tokenA],
            error: URLError(.networkConnectionLost)
        )

        let task = try #require(transport.send(
            "hello",
            conversationID: "c1",
            agentName: "",
            transcript: transcript,
            activity: activity
        ))
        await task.value

        #expect(transport.interruptedTurn != nil)
        #expect(transport.failedTurn == nil)
    }

    /// The next send owns the failure slot: starting a new turn clears a failed
    /// turn so a card cannot survive into the conversation that follows it.
    @Test func aNewSendClearsTheFailedTurn() async throws {
        let transcript = ChatSessionTranscriptStore()
        let activity = ChatActivityStore()
        let transport = HTTPChatTransport(
            config: MemoryConfig(),
            stream: SequencedChatStream(turns: [
                StubTurn(error: GatewayError.httpStatus(401, "Chat returned HTTP 401: session_required")),
                StubTurn(payloads: [ChatStreamFixtures.meta, ChatStreamFixtures.tokenA, ChatStreamFixtures.done]),
            ]),
            session: URLSession(configuration: .ephemeral)
        )

        let failed = try #require(transport.send(
            "hello",
            conversationID: "c1",
            agentName: "",
            transcript: transcript,
            activity: activity
        ))
        await failed.value
        #expect(transport.failedTurn != nil)

        let next = try #require(transport.send(
            "there",
            conversationID: "c1",
            agentName: "",
            transcript: transcript,
            activity: activity
        ))
        await next.value
        #expect(transport.failedTurn == nil)
    }

    /// Leaving the chat clears a failed turn, so reopening does not resurrect a
    /// stale card or its draft.
    @Test func resetClearsTheFailedTurn() async throws {
        let transcript = ChatSessionTranscriptStore()
        let activity = ChatActivityStore()
        let transport = makeTransport(
            payloads: [],
            error: GatewayError.httpStatus(401, "Chat returned HTTP 401: session_required")
        )

        let task = try #require(transport.send(
            "hello",
            conversationID: "c1",
            agentName: "",
            transcript: transcript,
            activity: activity
        ))
        await task.value
        #expect(transport.failedTurn != nil)

        transport.reset()
        #expect(transport.failedTurn == nil)
    }
}
