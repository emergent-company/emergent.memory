import SwiftUI

// MARK: - Thinking block

/// A collapsible thinking/reasoning block. Each contiguous reasoning segment
/// is its own block; deltas accumulate into the block's `text` store-side. The
/// block starts collapsed so a long reasoning trace does not push the reply off
/// the screen.
///
/// The open state lives in the chat's ``ChatDisclosure``, keyed by the block's
/// stable id: a `LazyVStack` rebuilds a row that scrolls off screen, so a
/// block's own `@State` would fold an opened trace shut under the reader.
struct ThinkingBlockView: View {
    /// The block's stable id (`ThinkingBlock.id`), the key its open state is
    /// kept under.
    let id: String
    let text: String
    var isLive: Bool = false

    @Environment(\.chatDisclosure) private var disclosure
    @Environment(\.accessibilityReduceMotion) private var reduceMotion
    /// Used only outside a chat list, where no disclosure store is provided.
    @State private var localExpanded = false

    private var expanded: Bool {
        disclosure?.isThinkingExpanded(id) ?? localExpanded
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 1 * .grid) {
            Button {
                withAnimation(reduceMotion ? nil : .snappy) {
                    if let disclosure {
                        disclosure.toggleThinking(id)
                    } else {
                        localExpanded.toggle()
                    }
                }
            } label: {
                HStack(spacing: 2 * .grid) {
                    Image(systemName: "chevron.right")
                        .font(.caption2.weight(.semibold))
                        .rotationEffect(.degrees(reduceMotion ? 0 : (expanded ? 90 : 0)))
                        .foregroundStyle(.fg3)
                    Image(systemName: "brain")
                        .font(.caption)
                        .foregroundStyle(.fg3)
                    Text("chat.thinking")
                        .font(MemoryFont.metaEmphasis)
                        .foregroundStyle(.fg2)
                    if isLive {
                        ProgressView()
                            .controlSize(.mini)
                            .accessibilityHidden(true)
                    }
                    Spacer()
                }
                .contentShape(Rectangle())
            }
            .buttonStyle(.plain)
            .accessibilityLabel("chat.thinking")
            .accessibilityValue(disclosureKey)
            if expanded {
                Text(text)
                    .font(MemoryFont.metaMono)
                    .foregroundStyle(.fg2)
                    .textSelection(.enabled)
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .padding(2 * .grid)
                    .background(.bg1, in: RoundedRectangle(cornerRadius: .cornerRadiusSmall))
                    .transition(reduceMotion ? .opacity : .opacity.combined(with: .move(edge: .top)))
            }
        }
        .padding(2 * .grid)
        .bubbleBackground(.assistant, cornerRadius: .cornerRadiusSmall)
    }

    private var disclosureKey: LocalizedStringKey {
        expanded ? "chat.tool.group.a11y.expanded" : "chat.tool.group.a11y.collapsed"
    }
}
