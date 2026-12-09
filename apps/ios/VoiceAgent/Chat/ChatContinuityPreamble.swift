import Foundation

/// A transcript record's chat continuity preamble, and how a client recovers
/// the person's turn from it.
///
/// The server builds a multi-turn chat's model input as:
///
///     ## Prior conversation context
///     user: …
///     assistant: …
///     ## Current user message
///     <the typed turn>
///
/// The executor now records the typed turn separately, and the history read
/// normalizes older records, so a current server never sends this. The web has
/// stripped it at render for the same reason (`stripContextPreamble`,
/// `chat-stream.js`); this is the phone's own guard for a build talking to a
/// server that has not caught up. Only text that starts with the prefix is
/// touched, so a person's own `## …` heading is left alone.
enum ChatContinuityPreamble {
    static let historyPrefix = "## Prior conversation context\n"
    static let currentMarker = "## Current user message\n"

    /// The typed turn from a record that carries the preamble, else the text
    /// unchanged. The marker is searched from the end: any occurrence inside a
    /// summarised prior turn is not the boundary.
    static func strip(_ text: String) -> String {
        guard text.hasPrefix(historyPrefix) else { return text }
        guard let marker = text.range(of: currentMarker, options: .backwards) else {
            return text
        }
        return String(text[marker.upperBound...])
    }
}
