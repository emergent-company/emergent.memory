import Foundation

/// Reading a failed chat turn: what to tell the user.
///
/// A pure function over `Error` so ``HTTPChatTransport`` stays a transport and
/// the wording is testable without opening a stream.
enum ChatTurnFailure {
    /// Message for a turn whose stream ended without a single token, when
    /// nothing else explains it.
    ///
    /// The turn is still with Memory: it records the reply when the run ends,
    /// and the view loads it from there (`emergent.memory#445`).
    static let noReply = "The reply did not arrive. Memory records it when the run ends, so it will appear here shortly."

    /// Message for a reply the stream stopped delivering before the turn ended —
    /// no error, no `done`, just no more frames.
    ///
    /// The same wait recovers it: what is on screen is a prefix of the reply
    /// Memory is recording.
    static let cutShort = "The reply stopped before it finished. Memory records it when the run ends, so it will appear here shortly."

    /// Whether Memory may still record a reply for this turn end.
    ///
    /// A reply can only exist if the gateway accepted the turn. One decoded
    /// frame proves it did, and so does a stream that got as far as a 2xx and
    /// then died (``GatewayError/streamInterrupted``) — a phone locking or
    /// losing Wi-Fi sends nothing that says the run stopped, and Memory is still
    /// working on it. A connection that never opened, a refused request or a
    /// body that could not be read leaves nothing to wait for: the banner is the
    /// whole answer, and polling would spend the window on a reply that is not
    /// coming.
    static func isWorthWaiting(for error: Error?, sawFrame: Bool) -> Bool {
        sawFrame || error == nil || mayHaveBeenAccepted(error)
    }

    /// The gateway took the turn before the connection died: nothing arrived to
    /// show, but a reply is being recorded and resending would run it twice.
    static func mayHaveBeenAccepted(_ error: Error?) -> Bool {
        if let gateway = error as? GatewayError {
            if case .streamInterrupted = gateway {
                return true
            }
            return false
        }
        // A connection that was established and *then* lost — which is what the
        // system reports when a socket dies under a request, and what a phone
        // locking or leaving Wi-Fi produces — may have delivered the turn
        // first. A host that never answered is a different code and stays out.
        if let url = error as? URLError {
            return url.code == .networkConnectionLost
        }
        return false
    }

    /// Message for a failed turn. A misconfigured deployment is reported as
    /// configuration, never as an unreachable server.
    static func message(for error: Error) -> String {
        guard let gateway = error as? GatewayError else {
            return error.localizedDescription
        }
        switch gateway {
        case let .httpStatus(code, message):
            switch code {
            case 401, 403:
                return "This device's credential was rejected. Re-scan the setup code from the web app."
            case 502, 503:
                return "The Memory service is not reachable right now. Your message was not sent."
            default:
                return message ?? "Chat failed with HTTP \(code)."
            }
        case .streamInterrupted:
            // The turn is with Memory; the honest message is the wait, not the
            // socket error that interrupted the stream.
            return noReply
        case .invalidConfiguration, .transport, .decode:
            return gateway.localizedDescription
        }
    }
}
