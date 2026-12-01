import SwiftUI

/// A Chats row that reveals trailing archive/delete actions on a left swipe.
///
/// `.swipeActions` cannot round its pills or hide the archive action while a
/// run is in flight, so the row is a custom `DragGesture` view: the foreground
/// content slides left over rounded action pills. Archive is hidden while a run
/// is in flight (a live row must not be archived by a stray thumb), delete keeps
/// its confirmation, and a full swipe only opens the pills — it never fires an
/// action (the pills are tapped, not triggered by distance).
///
/// The gesture is a `simultaneousGesture` with a horizontal-dominance gate, so
/// the `List`'s vertical scroll keeps working: a vertical drag is ignored, a
/// horizontal drag moves the row.
struct ChatsSwipeRow<Content: View>: View {
    let summary: SessionSummary
    let onArchive: () -> Void
    let onUnarchive: () -> Void
    let onDelete: () -> Void
    private let content: () -> Content

    init(
        summary: SessionSummary,
        onArchive: @escaping () -> Void,
        onUnarchive: @escaping () -> Void,
        onDelete: @escaping () -> Void,
        @ViewBuilder content: @escaping () -> Content
    ) {
        self.summary = summary
        self.onArchive = onArchive
        self.onUnarchive = onUnarchive
        self.onDelete = onDelete
        self.content = content
    }

    /// Horizontal offset of the foreground content (0 = closed, negative open).
    @State private var offset: CGFloat = 0
    /// Offset at the moment the current drag was recognised as horizontal.
    @State private var dragStartOffset: CGFloat = 0
    /// Nil until the drag declares a direction; `.horizontal` moves the row.
    @State private var dragAxis: Axis?

    private let pillWidth: CGFloat = 18 * .grid

    /// Whether a run is in flight: archive is hidden so a live conversation is
    /// never archived by accident.
    private var isRunInFlight: Bool {
        summary.bucket == "running"
    }

    private var isArchived: Bool {
        summary.isArchived
    }

    private var actionCount: Int {
        isRunInFlight ? 1 : 2
    }

    private var openWidth: CGFloat {
        CGFloat(actionCount) * pillWidth
    }

    var body: some View {
        ZStack(alignment: .trailing) {
            HStack(spacing: 0) {
                if !isRunInFlight {
                    pill(
                        label: isArchived ? "chats.unarchive" : "chats.archive",
                        systemImage: isArchived ? "tray.and.arrow.up" : "archivebox",
                        tint: .fg2,
                        fill: .bg2
                    ) {
                        close()
                        isArchived ? onUnarchive() : onArchive()
                    }
                }
                pill(
                    label: "chats.delete",
                    systemImage: "trash",
                    tint: .fgSerious,
                    fill: .bgSerious
                ) {
                    close()
                    onDelete()
                }
            }

            content()
                .background(.bg1)
                .offset(x: offset)
                .contentShape(Rectangle())
                .simultaneousGesture(dragGesture)
        }
        .clipped()
        .animation(.spring(response: 0.3, dampingFraction: 0.8), value: offset)
    }

    // MARK: - Gesture

    private var dragGesture: some Gesture {
        DragGesture(minimumDistance: 15)
            .onChanged { value in
                if dragAxis == nil {
                    let deltaX = value.translation.width
                    let deltaY = value.translation.height
                    guard abs(deltaX) > abs(deltaY), abs(deltaX) > 10 else { return }
                    dragAxis = .horizontal
                    dragStartOffset = offset
                }
                guard dragAxis == .horizontal else { return }
                offset = max(-openWidth, min(0, dragStartOffset + value.translation.width))
            }
            .onEnded { _ in
                defer { dragAxis = nil }
                guard dragAxis == .horizontal else { return }
                // Snap to the nearest resting state. A full swipe only opens
                // the pills — it never triggers an action.
                offset = offset < -openWidth / 2 ? -openWidth : 0
            }
    }

    private func close() {
        offset = 0
    }

    // MARK: - Pills

    private func pill(
        label: LocalizedStringKey,
        systemImage: String,
        tint: Color,
        fill: Color,
        action: @escaping () -> Void
    ) -> some View {
        Button(action: action) {
            VStack(spacing: 1 * .grid) {
                Image(systemName: systemImage)
                    .font(.body.weight(.medium))
                Text(label)
                    .font(MemoryFont.meta)
                    .lineLimit(1)
            }
            .foregroundStyle(tint)
            .frame(width: pillWidth)
            .frame(maxHeight: .infinity)
            // A rounded, edge-inset pill (the mockup's `border-radius` +
            // `inset`), not a full-height square slab. The capsule matches the
            // `SessionRunBadge` `in: Capsule()` idiom.
            .background {
                Capsule()
                    .fill(fill)
                    .padding(.vertical, 1 * .grid)
            }
            .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
    }
}
