import Foundation
@testable import Memory
import Testing

/// The compose card's two lines. A text capture's title is the text itself, so
/// it must never grow a second line repeating it.
struct SharePreviewTests {
    @Test func aTextSelectionWithTrailingWhitespaceDrawsOneLine() {
        let payload = SharedPayload(kind: .text, text: "Remember the plumber.\n")

        #expect(payload.previewTitle == "Remember the plumber.")
        #expect(payload.previewDetail.isEmpty)
    }

    @Test func aTextSelectionWithLeadingWhitespaceDrawsOneLine() {
        let payload = SharedPayload(kind: .text, text: "  Remember the plumber.")

        #expect(payload.previewTitle == "Remember the plumber.")
        #expect(payload.previewDetail.isEmpty)
    }

    /// The title keeps the whole selection (the view clamps it to three lines);
    /// the detail used to be its first 160 characters plus an ellipsis, which is
    /// still a second line saying the same thing.
    ///
    /// The fixture joins words rather than repeating `"Remember "`: a repeated
    /// trailing separator ends the selection in whitespace, which the title is
    /// required to trim (the two tests above), so the equality below could never
    /// hold. The length assertion is what keeps this test about a *long*
    /// selection instead of merely a trimmed one.
    @Test func aLongTextSelectionDrawsOneLine() {
        let text = Array(repeating: "Remember", count: 40).joined(separator: " ")
        let payload = SharedPayload(kind: .text, text: text)

        #expect(payload.previewTitle.count > 160)
        #expect(payload.previewTitle == text)
        #expect(payload.previewDetail.isEmpty)
    }

    /// The detail exists for a link: the host, and the selected text when the
    /// share carried some.
    @Test func aLinkKeepsItsHostAndSelection() {
        let payload = SharedPayload(
            kind: .link,
            url: URL(string: "https://example.com/article"),
            title: "An article",
            text: "The quoted paragraph"
        )

        #expect(payload.previewTitle == "An article")
        #expect(payload.previewDetail == "example.com · The quoted paragraph")
    }

    /// A file still shows its type and size, which the filename does not say.
    @Test func aFileKeepsItsTypeAndSize() {
        let payload = SharedPayload(
            kind: .file,
            fileData: Data(repeating: 0, count: 4096),
            fileName: "scan.pdf",
            contentType: "application/pdf"
        )

        #expect(payload.previewTitle == "scan.pdf")
        #expect(payload.previewDetail.hasPrefix("application/pdf · "))
        #expect(payload.previewDetail != payload.previewTitle)
    }
}
