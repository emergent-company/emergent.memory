import SwiftUI

/// A finished turn's footer: model, wall-clock duration, and end time — drawn
/// only when the turn's run carries an end boundary.
///
/// `ChatTimelineView` places it on the last reply of each ended run, the same
/// one-footer-per-turn rule as the web's `attachTurnFooters`; the run-boundary
/// rows themselves are never drawn. A run with no end boundary (still going, or
/// never recorded one) has no footer.
///
/// The footer carries run metadata only. The last reply already has its
/// per-message copy button, so a second "Copy turn" action here would render
/// two identical icons on that bubble — the web's `attachTurnFooters` omits
/// one for the same reason (`chat.js`, #697).
struct TurnFooterView: View {
    /// The turn's run, once its record has both boundaries.
    let run: TurnRunInfo?
    var timeZone: TimeZone = .current
    var locale: Locale = .current

    var body: some View {
        if let run,
           let line = TurnFooterModel(run: run, timeZone: timeZone, locale: locale).line
        {
            HStack(alignment: .firstTextBaseline, spacing: 2 * .grid) {
                Text(verbatim: line)
                    .font(MemoryFont.meta)
                    .foregroundStyle(.fg3)
                    .textSelection(.enabled)
                Spacer(minLength: 0)
            }
            .padding(.leading, 1 * .grid)
        }
    }
}

#Preview {
    VStack(alignment: .leading, spacing: 4 * .grid) {
        // Renders: a complete run.
        TurnFooterView(
            run: TurnRunInfo(
                model: "deepseek-v4-flash",
                startedAt: Date(timeIntervalSince1970: 1_800_000_000),
                endedAt: Date(timeIntervalSince1970: 1_800_000_123)
            )
        )
        // Renders nothing: this turn has no run window.
        TurnFooterView(run: nil)
    }
    .padding()
    .background(.bg1)
}
