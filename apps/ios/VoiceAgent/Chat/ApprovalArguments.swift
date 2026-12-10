import Foundation

/// Turns an approval request's arguments into the lines the card draws.
///
/// `mockups/app-flows/screens/chat.html` prints a tool's arguments as
/// `path: …` / `mode: …` / `lines: …`, not the raw JSON the gateway sends. The
/// mockup is right that braces and quotes are noise before a decision: the
/// reader is checking *what will be done*, not reading a serialisation.
///
/// Order is the payload's own, because it is the order the tool wrote its
/// fields in. Only a flat object is reformatted; anything else returns no lines
/// so the card can show the argument string untouched rather than lose detail.
enum ApprovalArguments {
    /// One `key: value` line per top-level field, in declaration order. Empty
    /// when `raw` is not a flat JSON object.
    static func lines(from raw: String) -> [String] {
        guard let pairs = topLevelPairs(raw) else { return [] }
        return pairs.map { "\($0.key): \($0.value)" }
    }

    private struct Pair {
        let key: String
        let value: String
    }

    private static func topLevelPairs(_ raw: String) -> [Pair]? {
        let characters = Array(raw)
        var index = 0

        func skipWhitespace() {
            while index < characters.count, characters[index].isWhitespace {
                index += 1
            }
        }

        skipWhitespace()
        guard index < characters.count, characters[index] == "{" else { return nil }
        index += 1
        skipWhitespace()
        if index < characters.count, characters[index] == "}" {
            return []
        }

        var pairs: [Pair] = []
        while true {
            skipWhitespace()
            guard index < characters.count, characters[index] == "\"" else { return nil }
            guard let key = readString(characters, &index) else { return nil }
            skipWhitespace()
            guard index < characters.count, characters[index] == ":" else { return nil }
            index += 1
            skipWhitespace()
            guard let value = readValue(characters, &index) else { return nil }
            pairs.append(Pair(key: key, value: display(value)))
            skipWhitespace()
            guard index < characters.count else { return nil }
            if characters[index] == "," {
                index += 1
                continue
            }
            if characters[index] == "}" {
                return pairs
            }
            return nil
        }
    }

    /// Reads a quoted string at `index`, leaving `index` past the closing quote.
    private static func readString(_ characters: [Character], _ index: inout Int) -> String? {
        guard index < characters.count, characters[index] == "\"" else { return nil }
        index += 1
        let start = index
        var escaped = false
        while index < characters.count {
            let character = characters[index]
            if escaped {
                escaped = false
                index += 1
                continue
            }
            if character == "\\" {
                escaped = true
                index += 1
                continue
            }
            if character == "\"" {
                let inner = String(characters[start ..< index])
                index += 1
                return unescape(inner)
            }
            index += 1
        }
        return nil
    }

    /// Reads one value, keeping its raw slice, and leaves `index` past it.
    private static func readValue(_ characters: [Character], _ index: inout Int) -> String? {
        guard index < characters.count else { return nil }
        let start = index
        let first = characters[index]
        if first == "\"" {
            guard readString(characters, &index) != nil else { return nil }
            return String(characters[start ..< index])
        }
        if first == "{" || first == "[" {
            return readComposite(characters, &index, start: start)
        }
        while index < characters.count, characters[index] != ",", characters[index] != "}" {
            index += 1
        }
        return String(characters[start ..< index]).trimmingCharacters(in: .whitespaces)
    }

    /// Reads a nested object or array, matching braces while ignoring any that
    /// appear inside a string.
    private static func readComposite(
        _ characters: [Character],
        _ index: inout Int,
        start: Int
    ) -> String? {
        var depth = 0
        var inString = false
        var escaped = false
        while index < characters.count {
            let character = characters[index]
            if inString {
                if escaped {
                    escaped = false
                } else if character == "\\" {
                    escaped = true
                } else if character == "\"" {
                    inString = false
                }
            } else if character == "\"" {
                inString = true
            } else if character == "{" || character == "[" {
                depth += 1
            } else if character == "}" || character == "]" {
                depth -= 1
                if depth == 0 {
                    index += 1
                    return String(characters[start ..< index])
                }
            }
            index += 1
        }
        return nil
    }

    /// A quoted value loses its quotes and escapes; every other value is shown
    /// as written (`24`, `true`, a nested object).
    private static func display(_ raw: String) -> String {
        let trimmed = raw.trimmingCharacters(in: .whitespacesAndNewlines)
        guard trimmed.count >= 2, trimmed.hasPrefix("\""), trimmed.hasSuffix("\"") else {
            return trimmed
        }
        return unescape(String(trimmed.dropFirst().dropLast()))
    }

    private static func unescape(_ inner: String) -> String {
        let quoted = "\"\(inner)\""
        guard let data = quoted.data(using: .utf8),
              let decoded = try? JSONDecoder().decode(String.self, from: data)
        else { return inner }
        return decoded
    }
}
