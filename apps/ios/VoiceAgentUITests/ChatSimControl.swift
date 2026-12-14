import Foundation

/// The chatsim scenarios the UI suite runs against.
///
/// Kept in code (not fetched from the server's `/__scenario`) so a test that
/// asserts a drop cannot pass because the server was still on `healthy`.
nonisolated enum ChatSimScenario: String {
    case dropAfterThree = #"{"chat": {"mode": "drop_after", "frames": 3}, "events": {"mode": "healthy"}}"#
    /// Follows the built-in `events-drop-2` drop path, but closes the stream
    /// right after its connect frame (the run is still working) so only the
    /// reconnect's `refresh` frame can clear the header.
    case eventsDropBeforeComplete = #"{"chat": {"mode": "healthy", "delay_ms": 250}, "events": {"mode": "drop_after", "frames": 1}}"#
    case serverFail = #"{"chat": {"mode": "fail"}, "events": {"mode": "healthy"}}"#
}

/// Access to a running chatsim from the UI-test runner, plus the launch
/// contract the app already understands (`-alfred.*` UserDefaults arguments).
nonisolated enum ChatSimControl {
    /// Forwarded into the runner from `TEST_RUNNER_CHATSIM_BASE` in CI. Unset
    /// means no chatsim is running, so the UI suite skips instead of failing on
    /// a developer's bare simulator.
    static var base: String? {
        ProcessInfo.processInfo.environment["CHATSIM_BASE"]
    }

    static var enabled: Bool {
        base != nil
    }

    static var baseURL: String {
        base ?? "http://127.0.0.1:8788"
    }

    /// The same connection seed `ios-debug-mac.sh sim` passes: a device
    /// credential in `alfred.apiKey` with no stored project list makes
    /// `MemoryProjectStore` synthesize the connection on first launch.
    static var launchArguments: [String] {
        [
            "-alfred.apiBaseURL", baseURL,
            "-alfred.tokenEndpoint", "\(baseURL)/api/token",
            "-alfred.apiKey", "emt_chatsim",
            "-alfred.serverURL", "ws://127.0.0.1:7880",
        ]
    }

    static func use(_ scenario: ChatSimScenario) async throws {
        guard let url = URL(string: "\(baseURL)/__scenario") else {
            throw ChatSimControlError("bad chatsim URL: \(baseURL)")
        }
        var request = URLRequest(url: url)
        request.httpMethod = "POST"
        request.setValue("application/json", forHTTPHeaderField: "Content-Type")
        request.httpBody = Data(scenario.rawValue.utf8)
        let (data, response) = try await URLSession.shared.data(for: request)
        guard let http = response as? HTTPURLResponse else {
            throw ChatSimControlError("chatsim returned no HTTP response")
        }
        guard http.statusCode == 200 else {
            let reason = String(bytes: data, encoding: .utf8) ?? ""
            throw ChatSimControlError("chatsim rejected the scenario (\(http.statusCode)): \(reason)")
        }
    }
}

nonisolated struct ChatSimControlError: Error, CustomStringConvertible {
    let description: String

    init(_ description: String) {
        self.description = description
    }
}
