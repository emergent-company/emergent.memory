@testable import Memory
import Testing

/// The approval card draws a tool's arguments as `key: value` lines. These pin
/// the reformatting and, just as importantly, the fallback: a payload the
/// parser does not understand must come back empty so the card shows it raw
/// instead of dropping a field.
struct ApprovalArgumentsTests {
    @Test func rendersOrderedKeyValueLines() {
        let lines = ApprovalArguments.lines(from: #"{"id":"obj-acme","field":"owner","value":"Dana Reid"}"#)
        #expect(lines == ["id: obj-acme", "field: owner", "value: Dana Reid"])
    }

    @Test func keepsScalarTypesAsWritten() {
        let lines = ApprovalArguments.lines(from: #"{"lines":24,"dry":true,"ratio":0.5}"#)
        #expect(lines == ["lines: 24", "dry: true", "ratio: 0.5"])
    }

    @Test func toleratesWhitespaceAndNewlines() {
        let raw = """
        {
          "path": "docs/release-notes/0.4.md",
          "mode": "create-or-replace",
          "lines": 24
        }
        """
        #expect(ApprovalArguments.lines(from: raw) == [
            "path: docs/release-notes/0.4.md",
            "mode: create-or-replace",
            "lines: 24",
        ])
    }

    @Test func unescapesQuotedValues() {
        let lines = ApprovalArguments.lines(from: #"{"note":"say \"hi\"\nnow"}"#)
        #expect(lines == ["note: say \"hi\"\nnow"])
    }

    @Test func nestedValueStaysWhole() {
        let lines = ApprovalArguments.lines(from: #"{"filter":{"a":1,"b":2},"after":3}"#)
        #expect(lines == [#"filter: {"a":1,"b":2}"#, "after: 3"])
    }

    @Test func nonObjectReturnsNoLines() {
        #expect(ApprovalArguments.lines(from: "[1,2,3]").isEmpty)
        #expect(ApprovalArguments.lines(from: "not json").isEmpty)
        #expect(ApprovalArguments.lines(from: "{}").isEmpty)
        #expect(ApprovalArguments.lines(from: "").isEmpty)
    }
}
