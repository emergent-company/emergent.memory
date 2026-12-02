@testable import Memory
import SwiftUI
import Testing

// MARK: - Chats row routing (Bug 1: tapping a row must open the room)

/// The route a row tap takes. Tapping a conversation row pushes `open(_:)`'s
/// route programmatically (the row's tap gesture), so this suite pins the
/// decision that gesture depends on: a manual conversation opens the full chat
/// room, a scheduled/board session opens the read-only transcript, and the
/// title falls back to the preview.
@MainActor
struct ChatsViewRouteTests {
    /// A `ChatsView` whose environments are never touched by `route(for:)` /
    /// `open(_:)`, so it can be built without the app's environment objects.
    private func view(agentName: String = "alfred", path: Binding<[AppRoute]> = .constant([])) -> ChatsView {
        ChatsView(agentName: agentName, agentID: "", path: path)
    }

    private func summary(room: String, origin: String?, title: String?, preview: String? = "hello") -> SessionSummary {
        SessionSummary(
            room: room,
            origin: origin,
            startedAt: nil,
            endedAt: nil,
            turns: 1,
            toolCalls: 0,
            preview: preview,
            title: title
        )
    }

    @Test func aManualConversationRoutesToTheChatRoom() {
        let route = view().route(for: summary(room: "c1", origin: "manual", title: "My chat"))
        #expect(route == .chat(ChatRoute(agentName: "alfred", conversationID: "c1", title: "My chat")))
    }

    @Test func aConversationWithoutAnOriginRoutesToTheChatRoom() {
        // Older sessions predate `origin`; they default to the open chat room
        // so the user can keep talking.
        let route = view().route(for: summary(room: "c1", origin: nil, title: nil))
        #expect(route == .chat(ChatRoute(agentName: "alfred", conversationID: "c1", title: "hello")))
    }

    @Test func aScheduledSessionRoutesToTheReadOnlyTranscript() {
        let route = view().route(for: summary(room: "s1", origin: "scheduled", title: "Board run"))
        #expect(route == .session(SessionRoute(room: "s1")))
    }

    @Test func aBoardSessionRoutesToTheReadOnlyTranscript() {
        let route = view().route(for: summary(room: "b1", origin: "board", title: nil))
        #expect(route == .session(SessionRoute(room: "b1")))
    }

    @Test func theTitleFallsBackToThePreview() {
        let route = view().route(for: summary(room: "c1", origin: "manual", title: nil, preview: "first words"))
        #expect(route == .chat(ChatRoute(agentName: "alfred", conversationID: "c1", title: "first words")))
    }

    @Test func openAppendsTheRoutedDestination() {
        var path: [AppRoute] = []
        let binding = Binding<[AppRoute]>(
            get: { path },
            set: { path = $0 }
        )
        view(path: binding).open(summary(room: "c1", origin: "manual", title: "T"))

        #expect(path == [.chat(ChatRoute(agentName: "alfred", conversationID: "c1", title: "T"))])
    }
}
