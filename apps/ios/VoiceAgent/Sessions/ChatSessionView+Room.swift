import SwiftUI

extension ChatSessionView {
    /// The in-call surface, clipped under the header and controls, with the
    /// connecting line over it while the room joins and the reconnect/drop strip
    /// on top once the room starts failing (`emergent-company/emergent.memory#1740`).
    var voiceRoom: some View {
        ZStack {
            VoiceInteractionView()
            if controller.phase == .connecting {
                LoadingStateView(title: "chat.connecting")
                    .frame(maxWidth: .infinity, maxHeight: .infinity)
                    .background(.bg1)
            }
            VStack(spacing: 0) {
                VoiceConnectionBar(state: controller.voiceConnection) {
                    await controller.retry()
                }
                .padding(.horizontal, 4 * .grid)
                .padding(.top, 2 * .grid)
                Spacer(minLength: 0)
            }
            .animation(.default, value: controller.voiceConnection)
        }
        .frame(maxWidth: .infinity, maxHeight: .infinity)
        // The in-call surface ignores the safe area: clip it under header/controls.
        .clipped()
    }
}
