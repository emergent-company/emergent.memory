import Foundation
@testable import Memory
import Testing

// MARK: - A non-streaming model's single all-at-once answer (Bug 2)

/// The text-chat "thinking forever" report traces to the server's
/// OpenAI-compatible model adapter, which ignores `stream` and returns the whole
/// answer as one delta at the end of the run (`apps/server/pkg/adk/openai_model.go`).
/// There is no token-by-token feed, so the client shows the working line for the
/// entire run and then receives the full reply in a single `token` before `done`.
///
/// The client is already correct for that signature; these tests pin it so the
/// behaviour cannot regress while the server-side streaming gap is outstanding.
/// A single all-at-once delta must render the answer and dismiss the working line
/// exactly as a multi-delta stream would.
@MainActor
struct HTTPChatTransportSingleDeltaTests {
    private func makeTransport(payloads: [String]) -> HTTPChatTransport {
        HTTPChatTransport(
            config: MemoryConfig(),
            stream: StubChatStream(payloads: payloads, error: nil, recorder: nil),
            session: URLSession(configuration: .ephemeral)
        )
    }

    /// The reported shape: the entire answer arrives as one `token`, then `done`.
    /// The reply must be on screen and the working line must be gone — never left
    /// spinning until the chat is reopened.
    @Test func aSingleAllAtOnceDeltaRendersAndSettles() async throws {
        let transcript = ChatSessionTranscriptStore()
        let activity = ChatActivityStore()
        let transport = makeTransport(payloads: [
            ChatStreamFixtures.meta,
            ChatStreamFixtures.tokenA,
            ChatStreamFixtures.done,
        ])

        let task = try #require(transport.send(
            "hello",
            conversationID: "c1",
            agentName: "",
            transcript: transcript,
            activity: activity
        ))
        await task.value

        // The answer is on screen (not just persisted server-side).
        #expect(transcript.liveMessages.map(\.role) == [.user, .assistant])
        #expect(transcript.liveMessages.last?.text == "Hello")

        // The working line and the composer's busy gate are both dismissed.
        #expect(activity.isAwaitingFirstReply == false)
        #expect(activity.isGeneratingReply == false)
        #expect(transport.isStreaming == false)

        // A turn that did show its reply is not a dropped/unanswered one.
        #expect(transport.unansweredTurn == nil)
        #expect(transport.errorMessage == nil)
    }
}
