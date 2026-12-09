@testable import Memory
import SwiftUI
import Testing

/// Structural regressions for the chat turn's chrome.
///
/// A turn used to draw **two** copy icons: the per-message action row, and a
/// second "Copy turn" in the run footer. The web removed the footer's in #697;
/// the phone kept it until #2066. A snapshot cannot see that — the frame is
/// dark, has light text and looks plausible either way — so these assert on the
/// composition: how many copy affordances a turn builds, and where the action
/// row sits relative to Sources.
///
/// The views are the production ones; only the arrangement mirrors
/// `ChatTimelineView.itemRow`'s ended-turn branch (reply, then footer), the
/// same arrangement the snapshot catalogue draws.
@MainActor
struct TurnStructureTests {
    private let started = Date(timeIntervalSince1970: 1_800_000_000)

    private var run: TurnRunInfo {
        TurnRunInfo(model: "deepseek-v4-flash", startedAt: started, endedAt: started.addingTimeInterval(12))
    }

    private var assistantMessage: ChatMessage {
        ChatMessage(
            id: "a1",
            role: .assistant,
            text: "**Acme Ltd** is owned by Dana Reid, who has held it since 2019.",
            citations: [ChatCitation(
                id: "obj-acme",
                type: "company",
                label: "Acme Ltd",
                url: "/objects/obj-acme"
            )]
        )
    }

    /// An ended assistant turn: the reply, then its footer.
    private var endedTurn: some View {
        VStack(alignment: .leading, spacing: 2 * .grid) {
            ChatMessageBubble(message: assistantMessage)
            TurnFooterView(run: run)
        }
    }

    @Test func anEndedTurnBuildsExactlyOneCopyAffordance() {
        let turn = endedTurn.composition()

        #expect(turn.count("CopyButton") == 1, "expected one copy affordance, got \(turn.leaves)")
        #expect(turn.contains("TurnFooterView"))
    }

    /// The footer is `model · duration · end time` and nothing else. Re-adding a
    /// copy action here is what #697 called clutter on the web and #2066 removed
    /// from the phone.
    @Test func theTurnFooterCarriesMetadataOnly() {
        let footer = TurnFooterView(run: run).composition()

        #expect(footer.nodes > 3, "the footer reflected as a bare value — the walk found no body")
        #expect(!footer.contains("CopyButton"), "the footer grew a copy action: \(footer.leaves)")
        // The metadata line is still drawn; the fix removed the action, not the line.
        #expect(footer.contains("Text"))
    }

    /// The reply's action row is between the reply text and its Sources — the
    /// order #697 gave the web transcript.
    @Test func theReplysActionRowSitsAboveItsSources() {
        let reply = ChatMessageBubble(message: assistantMessage).composition()

        #expect(reply.contains("CopyButton"))
        #expect(reply.precedes("CopyButton", "SourcesFooter"), "action row must sit above Sources: \(reply.leaves)")
        #expect(reply.precedes("MarkdownRenderer", "CopyButton"), "action row must sit below the reply text: \(reply.leaves)")
    }

    /// A person's own bubble has no reply chrome: no action row, no Sources.
    /// Its copy lives on the standard iOS context menu.
    @Test func aUserTurnAddsNoReplyChrome() {
        let turn = ChatMessageBubble(message: ChatMessage(id: "u1", role: .user, text: "Who owns Acme Ltd?"))
            .composition()

        #expect(!turn.contains("CopyButton"))
        #expect(!turn.contains("SourcesFooter"))
        #expect(!turn.contains("MarkdownRenderer"))
        #expect(turn.contains("Text"))
    }
}
