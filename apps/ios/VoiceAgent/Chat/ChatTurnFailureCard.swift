import SwiftUI

/// A failed text turn rendered as a card, not a toast: what failed, why, and two
/// actions — Retry (re-sends the draft the failure restored to the composer, so
/// edits are kept) and Copy details (the raw error message). Pinned above the
/// composer rather than in the transcript, so it stays visible while the reader
/// is scrolled back.
///
/// Only an outright failure gets this card: an interrupted or unanswered turn is
/// still running server-side and keeps the plain wait banner instead
/// (`HTTPChatTransport.FailedTurn` is only raised where there is no record to
/// wait for).
struct ChatTurnFailureCard: View {
    /// The raw failure message the card explains.
    let errorMessage: String
    /// Whether Retry is offered. A surface-action failure has no draft to
    /// re-send, so it shows only Copy details.
    let showsRetry: Bool
    /// Re-sends the draft in the composer.
    let onRetry: () -> Void

    /// Builds the card from the failed turn it reports: whether the turn
    /// carried text decides whether Retry is offered.
    init(failed: HTTPChatTransport.FailedTurn, onRetry: @escaping () -> Void) {
        errorMessage = failed.errorMessage
        showsRetry = !failed.messageText.isEmpty
        self.onRetry = onRetry
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 2 * .grid) {
            HStack(spacing: 2 * .grid) {
                Image(systemName: "exclamationmark.triangle.fill")
                    .font(.footnote)
                    .foregroundStyle(.fgSerious)
                Text("chat.failure.title")
                    .font(MemoryFont.labelEmphasis)
                    .foregroundStyle(.fg1)
            }
            Text(errorMessage)
                .font(MemoryFont.bodySmall)
                .foregroundStyle(.fg2)
                .lineLimit(2)
            HStack(spacing: 3 * .grid) {
                if showsRetry {
                    Button("chat.failure.retry", action: onRetry)
                        .font(MemoryFont.labelEmphasis)
                        .foregroundStyle(.fgAccent)
                        .buttonStyle(.plain)
                }
                CopyButton(
                    intent: { .failureDetails(errorMessage) },
                    label: "chat.failure.copy.details",
                    showsLabel: true
                )
            }
        }
        .padding(3 * .grid)
        .frame(maxWidth: .infinity, alignment: .leading)
        .background(.bg2, in: RoundedRectangle(cornerRadius: .cornerRadiusSmall))
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier(ChatAccessibility.failureBanner)
    }
}
