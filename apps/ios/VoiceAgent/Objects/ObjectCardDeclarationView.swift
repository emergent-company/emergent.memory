import SwiftUI

/// The declaration-driven body of an object card: the three layouts a type's
/// `ui.view` declares (`media`, `teaser`, `stat`) drawn in a host-owned fixed
/// 176pt frame, plus the flattened `entity` row a basic-catalog host renders
/// when the declaration is absent.
///
/// The identity line above and the sections below are host-owned; only this
/// body comes from the declaration, so the two surfaces cannot drift. Every
/// value is agent-written and untrusted, so each is shown through plain
/// `Text(verbatim:)` — nothing is interpreted as markup or a link. The frame
/// clips rather than scrolls: a long value truncates on its line instead of
/// growing the card.
struct ObjectCardDeclarationBody: View {
    let card: ObjectCard

    /// The host-owned fixed frame height (176pt): the web card's 11rem. The
    /// body clips to it; the card never scrolls inside itself.
    static let frameHeight: CGFloat = 44 * .grid

    var body: some View {
        Group {
            if let view = card.view, let kind = view.layoutKind {
                layout(view, kind: kind)
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .frame(height: Self.frameHeight, alignment: .top)
                    .clipped()
            } else if let entity = card.entity {
                entityBody(entity)
            }
        }
        .frame(maxWidth: .infinity, alignment: .leading)
    }

    // MARK: - Layouts

    @ViewBuilder
    private func layout(_ view: ObjectCardLayout, kind: ObjectCardLayout.Kind) -> some View {
        switch kind {
        case .media: mediaBody(view)
        case .teaser: teaserBody(view)
        case .stat: statBody(view)
        }
    }

    /// `media`: a subtitle (one property value) and the declared `inline` facts.
    private func mediaBody(_ view: ObjectCardLayout) -> some View {
        VStack(alignment: .leading, spacing: 2 * .grid) {
            if let subtitle = view.subtitle, !subtitle.value.isEmpty {
                Text(verbatim: subtitle.value)
                    .font(MemoryFont.bodySmall)
                    .foregroundStyle(.fg1)
                    .lineLimit(2)
            }
            ForEach(Array(view.facts.enumerated()), id: \.offset) { _, fact in
                ObjectCardFieldRow(field: fact)
            }
        }
    }

    /// `teaser`: a status badge, a date (one property value), and a
    /// three-line-clamped text (one property value).
    private func teaserBody(_ view: ObjectCardLayout) -> some View {
        VStack(alignment: .leading, spacing: 2 * .grid) {
            HStack(spacing: 2 * .grid) {
                if let status = view.status {
                    ObjectStatusBadge(status: status)
                }
                if let date = view.date, !date.value.isEmpty {
                    Text(verbatim: date.value)
                        .font(MemoryFont.meta)
                        .foregroundStyle(.fg3)
                }
                Spacer(minLength: 0)
            }
            if let text = view.text, !text.value.isEmpty {
                Text(verbatim: text.value)
                    .font(MemoryFont.bodySmall)
                    .foregroundStyle(.fg1)
                    .lineLimit(3)
                    .frame(maxWidth: .infinity, alignment: .leading)
            }
        }
    }

    /// `stat`: one number with its unit (two property values), and a subtitle
    /// (one property value).
    private func statBody(_ view: ObjectCardLayout) -> some View {
        VStack(alignment: .leading, spacing: 2 * .grid) {
            HStack(alignment: .firstTextBaseline, spacing: 1 * .grid) {
                if let number = view.number, !number.value.isEmpty {
                    Text(verbatim: number.value)
                        .font(.system(.title, weight: .semibold))
                        .foregroundStyle(.fg0)
                }
                if let unit = view.unit, !unit.value.isEmpty {
                    Text(verbatim: unit.value)
                        .font(MemoryFont.bodySmall)
                        .foregroundStyle(.fg3)
                }
            }
            if let subtitle = view.subtitle, !subtitle.value.isEmpty {
                Text(verbatim: subtitle.value)
                    .font(MemoryFont.bodySmall)
                    .foregroundStyle(.fg1)
                    .lineLimit(2)
            }
        }
    }

    // MARK: - Fallback

    /// `entity`: the type, the title, and the declared facts as a label/value
    /// list — what a host that only knows the basic catalog renders.
    private func entityBody(_ entity: ObjectCardEntity) -> some View {
        VStack(alignment: .leading, spacing: 2 * .grid) {
            Text(verbatim: entity.type.label)
                .font(MemoryFont.metaEmphasis)
                .foregroundStyle(.fg3)
            if !entity.title.isEmpty {
                Text(verbatim: entity.title)
                    .font(.headline)
                    .foregroundStyle(.fg0)
            }
            ForEach(Array(entity.facts.enumerated()), id: \.offset) { _, fact in
                ObjectCardFieldRow(field: fact)
            }
        }
    }
}
