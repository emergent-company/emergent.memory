import LiveKitComponents
import SwiftUI

/// The voice bar's reconnect/dropped strip (`emergent-company/emergent.memory#1740`).
///
/// `MemorySessionController` resolves ``VoiceConnectionState`` from the LiveKit
/// room, so this view only owns the copy and the retry affordance. It renders
/// nothing while the call is healthy, so both voice surfaces look unchanged then.
struct VoiceConnectionBar: View {
    let state: VoiceConnectionState

    /// Retry action for the dropped state. Nil hides the button on a surface
    /// that only reports the drop.
    var onReconnect: (() async -> Void)?

    var body: some View {
        if state.isVisible {
            content
        }
    }

    private var content: some View {
        HStack(alignment: .top, spacing: 2 * .grid) {
            icon
            VStack(alignment: .leading, spacing: 0.5 * .grid) {
                Text(titleKey)
                    .font(MemoryFont.label)
                    .foregroundStyle(.fg1)
                Text(detailKey)
                    .font(MemoryFont.meta)
                    .foregroundStyle(.fg3)
                    .fixedSize(horizontal: false, vertical: true)
            }
            Spacer(minLength: 2 * .grid)
            reconnectButton
        }
        .padding(2 * .grid)
        .frame(maxWidth: .infinity, alignment: .leading)
        .background(.bg2, in: RoundedRectangle(cornerRadius: .cornerRadiusSmall))
        .accessibilityElement(children: .contain)
    }

    @ViewBuilder
    private var icon: some View {
        if state == .reconnecting {
            Spinner(tint: .fgModerate)
                .frame(width: 3 * .grid, height: 3 * .grid)
                .accessibilityHidden(true)
        } else {
            Image(systemName: "phone.down.fill")
                .font(.caption)
                .foregroundStyle(.fgSerious)
                .accessibilityHidden(true)
        }
    }

    private var titleKey: LocalizedStringKey {
        state == .reconnecting ? "warning.reconnecting" : "warning.dropped.title"
    }

    private var detailKey: LocalizedStringKey {
        state == .reconnecting ? "warning.reconnecting.detail" : "warning.dropped.detail"
    }

    @ViewBuilder
    private var reconnectButton: some View {
        if let onReconnect, state == .dropped {
            AsyncButton(action: onReconnect) {
                Text("warning.dropped.reconnect")
                    .font(MemoryFont.labelEmphasis)
                    .foregroundStyle(.fgAccent)
            }
            .buttonStyle(.plain)
        }
    }
}

#Preview("Reconnecting") {
    VoiceConnectionBar(state: .reconnecting)
        .padding()
        .background(.bg1)
}

#Preview("Dropped") {
    VoiceConnectionBar(state: .dropped, onReconnect: {})
        .padding()
        .background(.bg1)
}
