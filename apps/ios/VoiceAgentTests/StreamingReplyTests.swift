@testable import Memory
import SwiftUI
import Testing

/// A reply that is still arriving: the caret marks where the text ends, the
/// copy row and the Sources disclosure are not offered yet, and only the row
/// that is actually growing is treated as streaming.
@MainActor
struct StreamingReplyTests {
    private let reply = ChatMessage(
        id: "a1",
        role: .assistant,
        text: "Everything else",
        citations: [ChatCitation(
            id: "obj-acme",
            type: "company",
            label: "Acme Ltd",
            url: "/objects/obj-acme"
        )]
    )

    private func item(_ id: String, _ kind: TimelineItem.Kind) -> TimelineItem {
        TimelineItem(id: id, runID: nil, createdAt: nil, kind: kind)
    }

    // MARK: - The bubble

    /// Half a reply is not copyable: the action row and Sources are drawn once
    /// the text has finished. The caret is inside the renderer, which stays.
    @Test func aStreamingReplyOffersNoCopyOrSources() {
        let live = ChatMessageBubble(message: reply, isStreaming: true).composition()

        #expect(!live.contains("CopyButton"), "copy offered mid-reply: \(live.leaves)")
        #expect(!live.contains("SourcesFooter"), "sources offered mid-reply: \(live.leaves)")
        #expect(live.contains("MarkdownRenderer"), "the reply text itself must stay: \(live.leaves)")
    }

    /// The default — a finished reply — keeps both, so the streaming state is
    /// opt-in and an ended turn is unchanged (`TurnStructureTests` pins the
    /// one-copy guarantee on top of this).
    @Test func aFinishedReplyKeepsItsChrome() {
        let ended = ChatMessageBubble(message: reply).composition()

        #expect(ended.contains("CopyButton"))
        #expect(ended.contains("SourcesFooter"))
    }

    // MARK: - Which row streams

    @Test func theNewestLiveAssistantRowCarriesTheCaret() {
        let items = [
            item("u1", .userMessage(text: "Who owns Acme Ltd?")),
            item("a1", .assistantText(markdown: "Acme Ltd is", citations: [])),
        ]

        #expect(StreamingReplyCaret.itemID(
            in: items,
            isGenerating: true,
            isHistoryItem: { _ in false }
        ) == "a1")
    }

    @Test func anEndedRunHasNoCaret() {
        let items = [item("a1", .assistantText(markdown: "Done.", citations: []))]

        #expect(StreamingReplyCaret.itemID(
            in: items,
            isGenerating: false,
            isHistoryItem: { _ in false }
        ) == nil)
    }

    /// A tool call after the partial reply is the newer row, so the text has
    /// stopped growing and the caret would mark the wrong end of the turn.
    @Test func aTrailingToolCallTakesTheCaretAway() {
        let items = [
            item("a1", .assistantText(markdown: "Let me check.", citations: [])),
            item("t1", .tool(Fixture.tool("t1"))),
        ]

        #expect(StreamingReplyCaret.itemID(
            in: items,
            isGenerating: true,
            isHistoryItem: { _ in false }
        ) == nil)
    }

    /// A recorded reply is finished text even while a live run — a later turn —
    /// is producing another one.
    @Test func aRecordedReplyNeverStreams() {
        let items = [item("h1", .assistantText(markdown: "From the record.", citations: []))]

        #expect(StreamingReplyCaret.itemID(
            in: items,
            isGenerating: true,
            isHistoryItem: { $0 == "h1" }
        ) == nil)
    }

    @Test func anEmptyTimelineHasNoCaret() {
        #expect(StreamingReplyCaret.itemID(
            in: [],
            isGenerating: true,
            isHistoryItem: { _ in false }
        ) == nil)
    }

    // MARK: - Where the caret sits

    @Test func theCaretEndsTheTrailingParagraph() {
        let caretted = MarkdownCaret.addingCaret(to: [.paragraph([.text("Everything else")])])

        #expect(caretted == [.paragraph([.text("Everything else"), .caret])])
    }

    /// Inside a list the caret belongs to the last item's own paragraph, not to
    /// a line under the list.
    @Test func theCaretEndsTheLastListItem() {
        let list: MarkdownBlock = .list(isOrdered: false, startIndex: 1, items: [
            .plain([.paragraph([.text("first")])]),
            .plain([.paragraph([.text("second")])]),
        ])

        #expect(MarkdownCaret.addingCaret(to: [list]) == [.list(isOrdered: false, startIndex: 1, items: [
            .plain([.paragraph([.text("first")])]),
            .plain([.paragraph([.text("second"), .caret])]),
        ])])
    }

    /// A fenced code block has no inline text to extend, so the caret gets its
    /// own paragraph below rather than being dropped.
    @Test func aTrailingCodeBlockGetsACaretParagraphBelow() {
        let caretted = MarkdownCaret.addingCaret(to: [.codeBlock(language: "swift", code: "let x = 1")])

        #expect(caretted == [
            .codeBlock(language: "swift", code: "let x = 1"),
            .paragraph([.caret]),
        ])
    }

    /// The tail is the block a delta is still extending, so that is where the
    /// caret goes; the committed part stays exactly as it was.
    @Test func theCaretGoesOnTheTailNotTheCommittedBlocks() {
        let snapshot = MarkdownRenderSnapshot(
            committed: [.paragraph([.text("first")])],
            tailBlocks: [.paragraph([.text("second")])]
        ).addingCaret()

        #expect(snapshot.committed == [.paragraph([.text("first")])])
        #expect(snapshot.tailBlocks == [.paragraph([.text("second"), .caret])])
    }

    /// The caret is a visible bar in the accent colour, not an empty run.
    @Test func theCaretRendersAsAccentBar() {
        let attributed = MarkdownInlineStyling.attributed([.text("done"), .caret])

        #expect(String(attributed.characters) == "done\u{258C}")
        let caretRun = attributed.runs.last
        #expect(caretRun?.foregroundColor == .fgAccent)
    }
}
