import XCTest

/// App-level UI tests for the text chat loop: drive the real composer against
/// chatsim (`apps/ios/tools/chatsim.py`) and assert what a user sees.
///
/// Runs only when `CHATSIM_BASE` is set (CI forwards it through
/// `TEST_RUNNER_CHATSIM_BASE`), mirroring `ChatSimIntegrationTests`. Install the
/// app on a clean data container first (the workflow uninstalls it): the launch
/// arguments seed `alfred.apiBaseURL` / `alfred.apiKey` through the app's legacy
/// connection path, which only runs while no stored project list exists.
@MainActor
final class ChatLoopUITests: XCTestCase {
    private static let launchTimeout: TimeInterval = 30
    private static let elementTimeout: TimeInterval = 15
    private static let replyTimeout: TimeInterval = 20

    // MARK: - Scenarios

    func testDropAfterThreeKeepsPartialAndShowsInterruptedBanner() async throws {
        try XCTSkipUnless(ChatSimControl.enabled, "set CHATSIM_BASE to run the chatsim UI suite")
        try await ChatSimControl.use(.dropAfterThree)

        let app = launchApp()
        openNewChat(in: app)
        send("hello", in: app)

        let partial = "Hello from chatsim."
        let reply = element(app, ChatUIIdentifier.reply)
        XCTAssertTrue(reply.waitForExistence(timeout: Self.replyTimeout), "the streamed reply did not appear")
        let showedPartial = await waitFor(timeout: Self.replyTimeout) {
            replyText(reply).contains(partial)
        }
        XCTAssertTrue(showedPartial, "the partial reply never showed: \(replyText(reply))")

        let interrupted = element(app, ChatUIIdentifier.interruptedBanner)
        XCTAssertTrue(
            interrupted.waitForExistence(timeout: Self.elementTimeout),
            "the interrupted banner did not appear"
        )
        XCTAssertFalse(
            element(app, ChatUIIdentifier.failureBanner).exists,
            "an interrupted turn must not show the failure card"
        )
        let status = element(app, ChatUIIdentifier.runStatus)
        XCTAssertTrue(status.waitForExistence(timeout: Self.elementTimeout), "the run-status header did not appear")
        XCTAssertNotEqual(status.label, "Run failed", "an interrupted turn must not read Run failed")
        XCTAssertTrue(reply.exists, "the partial reply disappeared after the interruption")
        XCTAssertTrue(
            replyText(reply).contains(partial),
            "the partial reply changed after the interruption: \(replyText(reply))"
        )
    }

    func testEventsDropResyncClearsRunStatus() async throws {
        try XCTSkipUnless(ChatSimControl.enabled, "set CHATSIM_BASE to run the chatsim UI suite")
        try await ChatSimControl.use(.eventsDropBeforeComplete)

        let app = launchApp()
        openNewChat(in: app)
        send("hello", in: app)

        let status = element(app, ChatUIIdentifier.runStatus)
        XCTAssertTrue(status.waitForExistence(timeout: Self.elementTimeout), "the run-status header did not appear")
        let showedWorking = await waitFor(timeout: Self.elementTimeout) {
            status.exists && status.label == "Working…"
        }
        XCTAssertTrue(showedWorking, "the run status never showed Working…")

        let reply = element(app, ChatUIIdentifier.reply)
        XCTAssertTrue(reply.waitForExistence(timeout: Self.replyTimeout), "the healthy reply did not appear")
        let finished = await waitFor(timeout: Self.replyTimeout) {
            replyText(reply).contains("deterministic")
        }
        XCTAssertTrue(finished, "the healthy reply did not finish: \(replyText(reply))")

        let cleared = await waitFor(timeout: Self.replyTimeout) {
            status.exists && status.label != "Working…"
        }
        XCTAssertTrue(cleared, "run status stayed stuck on '\(status.label)' after the events stream dropped")
        XCTAssertNotEqual(status.label, "Run failed", "a healthy run must not read Run failed")
        XCTAssertFalse(
            element(app, ChatUIIdentifier.failureBanner).exists,
            "a healthy run must not show the failure card"
        )
    }

    func testServerFailureShowsFailureCard() async throws {
        try XCTSkipUnless(ChatSimControl.enabled, "set CHATSIM_BASE to run the chatsim UI suite")
        try await ChatSimControl.use(.serverFail)

        let app = launchApp()
        openNewChat(in: app)
        send("hello", in: app)

        let failure = element(app, ChatUIIdentifier.failureBanner)
        XCTAssertTrue(
            failure.waitForExistence(timeout: Self.elementTimeout),
            "the failure card did not appear for a server-reported error"
        )
        XCTAssertFalse(
            element(app, ChatUIIdentifier.interruptedBanner).exists,
            "an outright failure must not show the interrupted banner"
        )
    }

    // MARK: - Helpers

    private func launchApp() -> XCUIApplication {
        continueAfterFailure = false
        let app = XCUIApplication()
        app.launchArguments = ChatSimControl.launchArguments
        app.launch()
        return app
    }

    private func openNewChat(in app: XCUIApplication) {
        let agentRow = element(app, ChatUIIdentifier.agentRow("alfred"))
        XCTAssertTrue(agentRow.waitForExistence(timeout: Self.launchTimeout), "the agent picker did not load")
        agentRow.tap()

        let chatsTabButton = chatsTabButton(in: app)
        XCTAssertTrue(
            chatsTabButton.waitForExistence(timeout: Self.elementTimeout),
            "the Chats tab did not appear"
        )
        chatsTabButton.tap()

        let newChat = element(app, ChatUIIdentifier.newChat)
        XCTAssertTrue(newChat.waitForExistence(timeout: Self.elementTimeout), "the new-chat action did not appear")
        newChat.tap()

        let composer = element(app, ChatUIIdentifier.composer)
        XCTAssertTrue(composer.waitForExistence(timeout: Self.elementTimeout), "the chat composer did not appear")
    }

    private func chatsTabButton(in app: XCUIApplication) -> XCUIElement {
        let identified = element(app, ChatUIIdentifier.chatsTab)
        if identified.waitForExistence(timeout: 2) {
            return identified
        }
        return app.tabBars.buttons["Chats"]
    }

    private func send(_ text: String, in app: XCUIApplication) {
        let composer = element(app, ChatUIIdentifier.composer)
        composer.tap()
        composer.typeText(text)
        let sendButton = element(app, ChatUIIdentifier.send)
        XCTAssertTrue(
            sendButton.waitForExistence(timeout: Self.elementTimeout),
            "the send button did not appear"
        )
        sendButton.tap()
    }

    private func element(_ app: XCUIApplication, _ identifier: String) -> XCUIElement {
        app.descendants(matching: .any)[identifier].firstMatch
    }

    private func replyText(_ reply: XCUIElement) -> String {
        var parts = [reply.label]
        for text in reply.staticTexts.allElementsBoundByIndex {
            parts.append(text.label)
        }
        return parts.joined(separator: " ")
    }

    private func waitFor(
        timeout: TimeInterval,
        until condition: @MainActor () -> Bool
    ) async -> Bool {
        let deadline = Date().addingTimeInterval(timeout)
        while Date() < deadline {
            if condition() {
                return true
            }
            try? await Task.sleep(for: .milliseconds(150))
        }
        return condition()
    }
}
