import SwiftUI

/// One reusable presentation for every failure the app shows: the dismissible
/// media-error snackbar, the centered connection-failure card, the failed-turn
/// card above the composer, and the non-fatal history error banner.
///
/// Each variant keeps its own established layout and copy keys, so moving a
/// failure between contexts changes only the initializer at the call site.
struct FailureBannerView: View {
    /// The failure context and the actions it offers.
    enum Kind {
        /// Dismissible serious snackbar for a media error.
        case error(message: String, onDismiss: () -> Void)
        /// Centered connection-failure card; Retry appears only when the
        /// failure is retryable.
        case connection(MemoryFailure, onRetry: () -> Void)
        /// Failed text turn card: Retry when the turn carried text, plus
        /// Copy details.
        case failedTurn(errorMessage: String, showsRetry: Bool, onRetry: () -> Void)
        /// Non-fatal history failure: a banner with Retry.
        case history(message: String, onRetry: () -> Void)
    }

    private let kind: Kind

    /// Dismissible snackbar for a media error.
    init(error: Error, onDismiss: @escaping () -> Void) {
        kind = .error(message: error.localizedDescription, onDismiss: onDismiss)
    }

    /// Centered connection-failure card with Retry for retryable failures.
    init(failure: MemoryFailure, onRetry: @escaping () -> Void) {
        kind = .connection(failure, onRetry: onRetry)
    }

    /// Failed-turn card built from the failed turn it reports: whether the turn
    /// carried text decides whether Retry is offered.
    init(failed: HTTPChatTransport.FailedTurn, onRetry: @escaping () -> Void) {
        kind = .failedTurn(
            errorMessage: failed.errorMessage,
            showsRetry: !failed.messageText.isEmpty,
            onRetry: onRetry
        )
    }

    /// Non-fatal history failure banner with Retry.
    init(historyMessage: String, onRetry: @escaping () -> Void) {
        kind = .history(message: historyMessage, onRetry: onRetry)
    }

    var body: some View {
        switch kind {
        case let .error(message, onDismiss):
            mediaErrorSnackbar(message: message, onDismiss: onDismiss)
        case let .connection(failure, onRetry):
            connectionFailureCard(failure: failure, onRetry: onRetry)
        case let .failedTurn(errorMessage, showsRetry, onRetry):
            failedTurnCard(errorMessage: errorMessage, showsRetry: showsRetry, onRetry: onRetry)
        case let .history(message, onRetry):
            historyErrorBanner(message: message, onRetry: onRetry)
        }
    }

    // MARK: - Media error snackbar

    private func mediaErrorSnackbar(message: String, onDismiss: @escaping () -> Void) -> some View {
        VStack(spacing: 2 * .grid) {
            HStack(spacing: 2 * .grid) {
                Image(systemName: "exclamationmark.triangle")
                Text("error.title")
                Spacer()
                Button {
                    onDismiss()
                } label: {
                    Image(systemName: "xmark")
                }
                .buttonStyle(.plain)
            }
            .font(MemoryFont.cardHeader)

            Text(message)
                .font(MemoryFont.bodySmall)
                .frame(maxWidth: .infinity, alignment: .leading)
        }
        .padding(3 * .grid)
        .background(.bgSerious)
        .foregroundStyle(.fgSerious)
        .clipShape(RoundedRectangle(cornerRadius: .cornerRadiusSmall))
        .overlay(
            RoundedRectangle(cornerRadius: .cornerRadiusSmall)
                .stroke(.separatorSerious, lineWidth: 1)
        )
        .safeAreaPadding(4 * .grid)
    }

    // MARK: - Connection failure card

    /// Styled on the shared token system: a serious-tinted warning badge, the
    /// card background, the medium corner radius, and the prominent button
    /// style. The state is a plain `MemoryFailure` enum, so switching
    /// presentation requires no changes outside this view.
    private func connectionFailureCard(
        failure: MemoryFailure,
        onRetry: @escaping () -> Void
    ) -> some View {
        VStack(spacing: 3 * .grid) {
            Image(systemName: "exclamationmark.triangle.fill")
                .font(.title2)
                .foregroundStyle(.fgSerious)
                .padding(3 * .grid)
                .background(.bgSerious, in: Circle())

            Text(connectionTitle(for: failure))
                .font(MemoryFont.cardHeader)
                .foregroundStyle(.fg0)
                .multilineTextAlignment(.center)

            connectionDescription(for: failure)
                .font(MemoryFont.bodySmall)
                // `.secondary` on `bg2` is ~3.1:1 in light; a primary tint
                // clears 4.5:1 while staying visually secondary.
                .foregroundStyle(.fg1.opacity(0.8))
                .multilineTextAlignment(.center)
                .fixedSize(horizontal: false, vertical: true)

            // A permanent condition gets no retry: the same tap would fail the
            // same way (`MemoryFailure.isRetryable`).
            if failure.isRetryable {
                Button(action: onRetry) {
                    Text("memory.failure.retry")
                        .padding(.horizontal, 6 * .grid)
                        .padding(.vertical, 2 * .grid)
                }
                .buttonStyle(ProminentButtonStyle())
                .padding(.top, 1 * .grid)
            }
        }
        .padding(6 * .grid)
        .frame(maxWidth: 84 * .grid)
        .background(.bg2, in: RoundedRectangle(cornerRadius: .cornerRadiusMedium))
        .overlay(
            RoundedRectangle(cornerRadius: .cornerRadiusMedium)
                .stroke(.separatorSerious, lineWidth: 1)
        )
        .shadow(color: .black.opacity(0.18), radius: 12, y: 4)
        .padding(4 * .grid)
    }

    /// Keyed headline for the failure kind (see `memory.failure.*`).
    private func connectionTitle(for failure: MemoryFailure) -> LocalizedStringKey {
        switch failure {
        case .voiceNotConfigured:
            "memory.failure.voiceNotConfigured"
        case .tokenFetch:
            "memory.failure.tokenFetch"
        case .serverUnreachable:
            "memory.failure.serverUnreachable"
        case .agentNotJoined:
            "memory.failure.agentNotJoined"
        case .micPermissionDenied:
            "memory.failure.micPermissionDenied"
        case .unknown:
            "memory.failure.unknown"
        }
    }

    /// Runtime detail from the failure, or a keyed generic when absent. The
    /// runtime message is rendered verbatim (not as a localization key) so it is
    /// never reinterpreted as markdown or a lookup key.
    private func connectionDescription(for failure: MemoryFailure) -> Text {
        if let message = failure.errorDescription {
            return Text(verbatim: message)
        }
        return Text("memory.failure.description")
    }

    // MARK: - Failed-turn card

    /// A failed text turn rendered as a card, not a toast: what failed, why, and
    /// two actions — Retry (re-sends the draft the failure restored to the
    /// composer, so edits are kept) and Copy details (the raw error message).
    /// Pinned above the composer rather than in the transcript, so it stays
    /// visible while the reader is scrolled back.
    ///
    /// Only an outright failure gets this card: an interrupted or unanswered
    /// turn is still running server-side and keeps the plain wait banner instead
    /// (`HTTPChatTransport.FailedTurn` is only raised where there is no record
    /// to wait for).
    private func failedTurnCard(
        errorMessage: String,
        showsRetry: Bool,
        onRetry: @escaping () -> Void
    ) -> some View {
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

    // MARK: - History error banner

    /// Non-fatal history failure: the live room still works, so this stays a
    /// banner with a retry instead of taking over the screen.
    private func historyErrorBanner(message: String, onRetry: @escaping () -> Void) -> some View {
        HStack(alignment: .top, spacing: 2 * .grid) {
            Image(systemName: "exclamationmark.triangle.fill")
                .font(.caption)
                .foregroundStyle(.fgSerious)
            VStack(alignment: .leading, spacing: 0.5 * .grid) {
                Text("chats.history.error")
                    .font(MemoryFont.label)
                    .foregroundStyle(.fg1)
                Text(message)
                    .font(MemoryFont.meta)
                    .foregroundStyle(.fg3)
                    .lineLimit(2)
            }
            Spacer(minLength: 2 * .grid)
            Button("chats.history.retry") {
                onRetry()
            }
            .font(MemoryFont.labelEmphasis)
            .foregroundStyle(.fgAccent)
            .buttonStyle(.plain)
        }
        .padding(2 * .grid)
        .frame(maxWidth: .infinity, alignment: .leading)
        .background(.bg2, in: RoundedRectangle(cornerRadius: .cornerRadiusSmall))
    }
}

#Preview("Media error") {
    FailureBannerView(
        error: NSError(domain: "", code: 0, userInfo: [NSLocalizedDescriptionKey: "Sample error message"]),
        onDismiss: {}
    )
}

#Preview("Connection failure") {
    FailureBannerView(failure: .serverUnreachable(message: "Timed out"), onRetry: {})
}
