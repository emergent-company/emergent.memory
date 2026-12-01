import Foundation

/// Plain-text rendering of a conversation's recorded history for the
/// copy-transcript action on the session sheet.
///
/// Only `message` items whose role is a speaker become copy text; tool calls,
/// run boundaries and system rows are skipped. Each message is one line
/// prefixed by its speaker so the pasteboard reads like a transcript, not a
/// wall of text.
enum ChatTranscript {
    /// One copyable message turn.
    struct Turn: Equatable {
        let speaker: Speaker
        let text: String
    }

    /// The message turns in server order, tool/system rows and run boundaries
    /// dropped.
    static func turns(from history: ConversationHistory) -> [Turn] {
        history.items.compactMap { item in
            guard item.kind == "message",
                  let text = item.content?.text, !text.isEmpty,
                  let speaker = Speaker(role: item.role)
            else { return nil }
            return Turn(speaker: speaker, text: text)
        }
    }

    /// The pasteboard text: `"You: …"` / `"Agent: …"` per line, joined by
    /// newlines.
    static func text(from history: ConversationHistory) -> String {
        turns(from: history).map { turn in
            "\(turn.speaker.label): \(turn.text)"
        }.joined(separator: "\n")
    }

    /// How a recorded `role` classifies, mirroring the server's
    /// `IsAgentReplyRole` and `ChatTimelineHistory.roleKind`: an agent turn's
    /// role is the ADK author (the sanitised agent name, e.g. `coder`), not the
    /// literal `assistant`. Only the empty role, `user`, `tool`, `tool_result`
    /// and `system` are not a reply; every other author is one. Do not "tidy"
    /// this into `role == "assistant"` (see `emergent.memory#1832`).
    enum Speaker {
        case you
        case agent

        init?(role: String?) {
            switch role ?? "" {
            case "user":
                self = .you
            case "", "tool", "tool_result", "system":
                return nil
            default:
                self = .agent
            }
        }

        var label: String {
            switch self {
            case .you: String(localized: "chats.sheet.copy.you")
            case .agent: String(localized: "chats.sheet.copy.agent")
            }
        }
    }
}
