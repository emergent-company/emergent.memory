/// Stable accessibility identifiers for the chat surface.
///
/// The XCUITest suite (`VoiceAgentUITests`) drives the app through the real UI,
/// so its selectors must not depend on localized copy or view hierarchy. Each
/// identifier here is mirrored in `ChatUIIdentifier` on the test side.
enum ChatAccessibility {
    /// The composer text field (`ChatInputView`).
    static let composer = "chat.composer"
    /// The composer's send button.
    static let send = "chat.send"
    /// An assistant reply bubble, streaming or settled.
    static let reply = "chat.reply"
    /// The header subtitle slot while it carries the run status.
    static let runStatus = "chat.runStatus"
    /// The outright-failure card above the composer.
    static let failureBanner = "chat.failureBanner"
    /// The non-fatal interrupted/unanswered banner above the composer.
    static let interruptedBanner = "chat.interruptedBanner"
    /// A row in the level-1 agent picker.
    static func agentRow(_ name: String) -> String {
        "agent.row.\(name)"
    }

    /// The agent level's Chats tab.
    static let chatsTab = "agent.tab.chats"
    /// The new-chat action in the Chats header.
    static let newChat = "chats.new"
}
