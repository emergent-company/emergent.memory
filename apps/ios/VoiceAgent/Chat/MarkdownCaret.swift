import Foundation

/// Places the streaming caret at the end of a reply that is still arriving.
///
/// `mockups/app-flows/screens/chat.html` draws it *inside* the last line
/// (`<p>Everything else<span class="caret"></span></p>`), not as a row of its
/// own, so it is appended as an inline element to the deepest trailing text
/// rather than to the document. A trailing block with no inline text of its own
/// (a fenced code block, a table, a rule) gets a caret paragraph after it.
///
/// This file must not `import SwiftUI`: it stays pure model so the placement is
/// testable without rendering.
enum MarkdownCaret {
    /// The blocks with the caret on their last line.
    static func addingCaret(to blocks: [MarkdownBlock]) -> [MarkdownBlock] {
        guard let last = blocks.last else { return [.paragraph([.caret])] }
        guard let caretted = addingCaret(to: last) else {
            return blocks + [.paragraph([.caret])]
        }
        return Array(blocks.dropLast()) + [caretted]
    }

    /// The block with the caret appended to its trailing text; nil when the
    /// block cannot carry inline text.
    private static func addingCaret(to block: MarkdownBlock) -> MarkdownBlock? {
        switch block {
        case let .paragraph(inlines):
            .paragraph(inlines + [.caret])
        case let .heading(level, inlines):
            .heading(level: level, inlines: inlines + [.caret])
        case let .blockQuote(blocks):
            .blockQuote(addingCaret(to: blocks))
        case let .list(isOrdered, startIndex, items):
            .list(isOrdered: isOrdered, startIndex: startIndex, items: addingCaret(to: items))
        case .codeBlock, .table, .image, .thematicBreak:
            nil
        }
    }

    /// A list item always hosts the caret: if its own blocks end in a code
    /// fence, ``addingCaret(to:)`` appends a paragraph under that item.
    private static func addingCaret(to items: [MarkdownListItem]) -> [MarkdownListItem] {
        guard let last = items.last else { return [.plain([.paragraph([.caret])])] }
        let caretted: MarkdownListItem =
            switch last {
            case let .plain(blocks):
                .plain(addingCaret(to: blocks))
            case let .task(isChecked, blocks):
                .task(isChecked: isChecked, blocks: addingCaret(to: blocks))
            }
        return Array(items.dropLast()) + [caretted]
    }
}
