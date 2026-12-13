import Foundation
@testable import Memory
import Testing

/// Real-socket tests against `apps/ios/tools/chatsim.py`.
///
/// Off by default — a unit-test bundle must not need a running server to be
/// green. The dev loop turns them on:
///
///     tools/ios-debug-mac.sh test VoiceAgentTests/ChatSimIntegrationTests --chatsim
///
/// These are the only chat tests that can fail on a *socket*: a stream reset
/// mid-reply, a server-reported failure, and the events stream resyncing after
/// a drop. Everything else about these paths is covered hermetically by the
/// injected-stream tests beside them.
///
/// Serialized because the whole suite shares one server: two tests swapping
/// scenarios at once would each run under the other's — which is exactly how
/// this suite first reported four failures that were one race.
@Suite(.serialized, .enabled(if: ChatSim.enabled), .timeLimit(.minutes(2)))
@MainActor
struct ChatSimIntegrationTests {
    /// A healthy turn arrives in order and ends with `done`.
    @Test func turnStreamsTokensThenDone() async throws {
        try await ChatSim.use(.healthy)

        var payloads: [String] = []
        var events: [ChatStreamEvent] = []
        for try await payload in ChatSim.client().frames(ChatSim.turn) {
            payloads.append(payload)
            if let event = ChatStreamFrameDecoder.decode(payload, fallbackToolID: { "t" }) {
                events.append(event)
            }
        }

        let types = events.map(ChatSim.label)
        #expect(
            types.first == "meta",
            "the gateway opens with meta; decoded \(types) from \(payloads)"
        )
        #expect(types.contains("text"), "no token frames arrived; got \(payloads)")
        #expect(types.last == "done", "the turn did not close with done; got \(payloads)")
    }

    /// A close mid-reply must leave the frames it already delivered.
    ///
    /// There are two ways the socket dies and they reach the client
    /// differently: the server closing the body (a clean end of stream, no
    /// `done`) and the connection being killed (a `-1005` error). Both must
    /// keep the text that arrived, which is what lets the transport treat the
    /// drop as "worth waiting for" instead of "Run failed: network connection
    /// lost". `delay_ms` gives each frame its own write so this tests the
    /// client, not socket buffering.
    @Test func cleanCloseKeepsTheFramesItDelivered() async throws {
        try await ChatSim.use(
            #"{"chat": {"mode": "drop_after", "frames": 3, "delay_ms": 20}, "events": {"mode": "healthy"}}"#
        )

        var texts: [String] = []
        var failure: Error?
        do {
            for try await payload in ChatSim.client().frames(ChatSim.turn) {
                if case let .text(delta)? = ChatStreamFrameDecoder.decode(payload, fallbackToolID: { "t" }) {
                    texts.append(delta)
                }
            }
        } catch {
            failure = error
        }

        #expect(texts == ["Hello ", "from ", "chatsim. "], "expected the frames sent before the close, got \(texts)")
        // A body that simply ends is not a transport error. Treating "no done"
        // as nothing to do about it is the bug this pins.
        #expect(failure == nil, "a clean close is not a transport error, got \(String(describing: failure))")
        #expect(
            ChatTurnFailure.isWorthWaiting(for: failure, sawFrame: !texts.isEmpty),
            "a turn that received frames is worth waiting for; treating it as failed is the bug"
        )
    }

    /// The same drop, but the connection is killed outright — what a phone
    /// losing Wi-Fi produces. The error must surface *and* the delivered text
    /// must survive it.
    @Test func resetKeepsTheFramesItDelivered() async throws {
        try await ChatSim.use(
            #"{"chat": {"mode": "reset_after", "frames": 3, "delay_ms": 20}, "events": {"mode": "healthy"}}"#
        )

        var texts: [String] = []
        var failure: Error?
        do {
            for try await payload in ChatSim.client().frames(ChatSim.turn) {
                if case let .text(delta)? = ChatStreamFrameDecoder.decode(payload, fallbackToolID: { "t" }) {
                    texts.append(delta)
                }
            }
        } catch {
            failure = error
        }

        #expect(texts == ["Hello ", "from ", "chatsim. "], "expected the frames sent before the reset, got \(texts)")
        #expect(failure != nil, "the reset must surface as a stream error, not a clean finish")
        #expect(
            ChatTurnFailure.isWorthWaiting(for: failure, sawFrame: !texts.isEmpty),
            "a turn that received frames is worth waiting for; treating it as failed is the bug"
        )
    }

    /// An `error` frame is the server saying the run is over. Unlike a socket
    /// reset it must reach the UI as a failure.
    @Test func serverReportedFailureArrivesAsAFailureFrame() async throws {
        try await ChatSim.use(.serverFail)

        var messages: [String] = []
        for try await payload in ChatSim.client().frames(ChatSim.turn) {
            if case let .failure(message)? = ChatStreamFrameDecoder.decode(payload, fallbackToolID: { "t" }) {
                messages.append(message)
            }
        }

        #expect(messages == ["chatsim induced failure"], "expected the server's message, got \(messages)")
    }

    /// The events stream delivers the run facts on connect, survives a reset of
    /// its own, and delivers them again after reconnecting. Resync after a drop
    /// is the "chat stopped updating" path.
    @Test func eventsStreamResyncsAfterADrop() async throws {
        // `frames: 1` drops every connection the moment its connect frame is
        // out, so a second populated state can only come from a reconnect.
        try await ChatSim.use(
            #"{"chat": {"mode": "healthy", "delay_ms": 0}, "events": {"mode": "drop_after", "frames": 1, "facts": {"runStatus": "working", "bucket": "working"}}}"#
        )

        let client = ConversationEventsClient(config: ChatSim.config())
        var states: [ConversationRunState] = []
        // Breaking out terminates the stream, which cancels the client's
        // reconnect loop — the same path the view takes when it detaches.
        for try await event in client.events(conversationID: "conv-1") {
            if case let .refresh(state) = event, !state.isBare {
                states.append(state)
                if states.count >= 2 {
                    break
                }
            }
        }

        #expect(states.count >= 2, "the stream did not resync after the drop: \(states)")
    }

    // MARK: - The transport's verdict on a dropped turn

    /// The whole turn, through the real transport and a real socket: the reply
    /// the server sent is what the user sees.
    @Test func healthyTurnRendersTheWholeReply() async throws {
        try await ChatSim.use(.healthy)

        let transcript = ChatSessionTranscriptStore()
        let activity = ChatActivityStore()
        let transport = HTTPChatTransport(config: ChatSim.config())

        let task = try #require(transport.send(
            "hello",
            conversationID: nil,
            agentName: "alfred",
            transcript: transcript,
            activity: activity
        ))
        await task.value

        #expect(transcript.liveMessages.map(\.role) == [.user, .assistant])
        #expect(transcript.liveMessages.last?.text == "Hello from chatsim. This reply is deterministic.")
        #expect(transport.errorMessage == nil)
        #expect(transport.interruptedTurn == nil)
        #expect(transport.unansweredTurn == nil)
        #expect(activity.liveTurn?.didReplyStart == true)
    }

    /// A connection that dies mid-reply must keep what the user already read,
    /// and must hand the view an interrupted turn to recover — not a failure
    /// card, and not the raw transport error. "Run failed: the network
    /// connection was lost." over a half-finished answer is the bug.
    @Test func droppedTurnKeepsThePartialReplyAndIsRecoverable() async throws {
        try await ChatSim.use(
            #"{"chat": {"mode": "drop_after", "frames": 3, "delay_ms": 20}, "events": {"mode": "healthy"}}"#
        )

        let transcript = ChatSessionTranscriptStore()
        let activity = ChatActivityStore()
        let transport = HTTPChatTransport(config: ChatSim.config())

        let task = try #require(transport.send(
            "hello",
            conversationID: nil,
            agentName: "alfred",
            transcript: transcript,
            activity: activity
        ))
        await task.value

        // The three deltas that arrived before the close stay on screen.
        #expect(transcript.liveMessages.last?.text == "Hello from chatsim. ")
        #expect(transport.interruptedTurn?.partialText == "Hello from chatsim. ")
        // Recoverable, so it is an interruption rather than a failure the user
        // must resend — and the banner is the app's own words, not a
        // transport error string.
        #expect(transport.failedTurn == nil)
        #expect(transport.errorMessage == ChatTurnFailure.cutShort)
        #expect(transport.unansweredTurn == nil)
    }

    /// A turn dropped before any frame leaves nothing to show, so the recorded
    /// reply is the only copy: the view must be told to wait for it instead of
    /// reporting the turn as failed.
    @Test func droppedBeforeTheFirstFrameWaitsForTheRecord() async throws {
        try await ChatSim.use(
            #"{"chat": {"mode": "drop_before_first_frame"}, "events": {"mode": "healthy"}}"#
        )

        let transcript = ChatSessionTranscriptStore()
        let activity = ChatActivityStore()
        let transport = HTTPChatTransport(config: ChatSim.config())

        let task = try #require(transport.send(
            "hello",
            conversationID: nil,
            agentName: "alfred",
            transcript: transcript,
            activity: activity
        ))
        await task.value

        // Only the user's message: nothing arrived to render.
        #expect(transcript.liveMessages.map(\.role) == [.user])
        #expect(transport.unansweredTurn != nil)
        #expect(transport.failedTurn == nil)
        #expect(transport.errorMessage == ChatTurnFailure.noReply)
    }
}

/// Access to a running chatsim: scenarios, a config aimed at it, and the turn
/// the tests drive.
enum ChatSim {
    /// A scenario the suite runs against, held in code so a test that needs to
    /// read the server's answer cannot drift from the one it set.
    enum Scenario: String {
        case healthy = #"{"chat": {"mode": "healthy", "delay_ms": 0}, "events": {"mode": "healthy"}}"#
        case serverFail = #"{"chat": {"mode": "fail", "delay_ms": 0}, "events": {"mode": "healthy"}}"#
    }

    nonisolated static var base: String? {
        ProcessInfo.processInfo.environment["CHATSIM_BASE"]
    }

    nonisolated static var enabled: Bool {
        base != nil
    }

    nonisolated static var baseURL: String {
        base ?? "http://127.0.0.1:8788"
    }

    static let turn = ChatTurnRequest(conversationID: "conv-1", message: "hello")

    static func client() -> HTTPChatStreamClient {
        // A config read through the app's own UserDefaults path, so the tests
        // exercise the same URL and credential resolution the app does.
        HTTPChatStreamClient(config: config())
    }

    /// A `MemoryConfig` aimed at chatsim, built through the same UserDefaults
    /// path the app uses. Non-throwing: a suite that cannot be allocated falls
    /// back to `.standard`, which is still the app's own resolution path.
    static func config() -> MemoryConfig {
        let name = "chatsim-\(UUID().uuidString)"
        let defaults = UserDefaults(suiteName: name) ?? .standard
        defaults.set(baseURL, forKey: MemoryConfig.apiBaseURLKey)
        defaults.set("\(baseURL)/api/token", forKey: MemoryConfig.tokenEndpointKey)
        defaults.set("emt_chatsim", forKey: MemoryConfig.apiKeyKey)
        return MemoryConfig(defaults: defaults)
    }

    /// Replaces the server's scenario in place, and fails if the server did not
    /// take it: a scenario that silently became something else is the difference
    /// between a real bug and a test running against the wrong behaviour.
    static func use(_ scenario: Scenario) async throws {
        try await use(scenario.rawValue)
    }

    static func use(_ json: String) async throws {
        guard let url = URL(string: "\(baseURL)/__scenario") else {
            throw ChatSimError("bad chatsim URL")
        }
        var request = URLRequest(url: url)
        request.httpMethod = "POST"
        request.setValue("application/json", forHTTPHeaderField: "Content-Type")
        request.httpBody = Data(json.utf8)
        let (data, response) = try await URLSession.shared.data(for: request)
        guard (response as? HTTPURLResponse)?.statusCode == 200 else {
            let reason = String(bytes: data, encoding: .utf8) ?? ""
            throw ChatSimError("chatsim rejected the scenario (\(reason)): \(json)")
        }
    }

    /// A stable name for a decoded event, for readable expectations.
    static func label(_ event: ChatStreamEvent) -> String {
        switch event {
        case .meta: "meta"
        case .text: "text"
        case .activity: "activity"
        case .citations: "citations"
        case .failure: "failure"
        case .done: "done"
        case .refresh: "refresh"
        case .replay: "replay"
        }
    }
}

struct ChatSimError: Error, CustomStringConvertible {
    let description: String
    init(_ description: String) {
        self.description = description
    }
}
