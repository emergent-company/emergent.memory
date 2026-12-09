import Foundation

/// Splits an SSE byte stream into lines, **keeping the empty line** that
/// terminates an event.
///
/// `AsyncSequence.lines` looks like the obvious tool and is not: its iterator
/// returns `nil` from an empty buffer, so an empty line is either swallowed or
/// ends the sequence. A body of `data: {"type":"meta"}\n\n` therefore yields one
/// line and `SSEFrameParser` never dispatches — every chat token and every
/// conversation `refresh` was dropped before it reached the UI, with no error
/// to show for it (verified on iOS 26.5 / Xcode 27.2 for `\n`, `\r\n` and a
/// chunked body; `ChatSimIntegrationTests` pins the behaviour against a real
/// socket so a future Foundation fix cannot regress us back).
///
/// Handles `\n`, `\r\n` and a lone `\r`, per the event-stream grammar.
enum SSELineReader {
    static func lines<S: AsyncSequence>(_ bytes: S) -> AsyncThrowingStream<String, Error>
        where S.Element == UInt8
    {
        AsyncThrowingStream { continuation in
            let task = Task {
                var buffer: [UInt8] = []
                var sawCarriageReturn = false

                func flush() {
                    // Failable, not `String(decoding:)`: the bytes are the
                    // server's UTF-8 and a malformed line should not trap.
                    continuation.yield(String(bytes: buffer, encoding: .utf8) ?? "")
                    buffer.removeAll(keepingCapacity: true)
                }

                do {
                    for try await byte in bytes {
                        if Task.isCancelled {
                            break
                        }
                        // A CRLF is one terminator, not two: the CR already
                        // closed the line.
                        if sawCarriageReturn {
                            sawCarriageReturn = false
                            if byte == 0x0A {
                                continue
                            }
                        }
                        switch byte {
                        case 0x0D: // CR
                            sawCarriageReturn = true
                            flush()
                        case 0x0A: // LF
                            flush()
                        default:
                            buffer.append(byte)
                        }
                    }
                    // A final line the server never terminated still counts.
                    if !buffer.isEmpty {
                        flush()
                    }
                    continuation.finish()
                } catch {
                    continuation.finish(throwing: error)
                }
            }
            continuation.onTermination = { _ in task.cancel() }
        }
    }
}
