/// Stable accessibility identifiers the XCUITest suite queries.
///
/// Mirrors `ChatAccessibility` in the app target: UI tests run in a separate
/// process and cannot import the app module, so the strings live on both sides
/// and must be kept in sync.
nonisolated enum ChatUIIdentifier {
    static let composer = "chat.composer"
    static let send = "chat.send"
    static let reply = "chat.reply"
    static let runStatus = "chat.runStatus"
    static let failureBanner = "chat.failureBanner"
    static let interruptedBanner = "chat.interruptedBanner"
    static let chatsTab = "agent.tab.chats"
    static let newChat = "chats.new"

    static func agentRow(_ name: String) -> String {
        "agent.row.\(name)"
    }
}
