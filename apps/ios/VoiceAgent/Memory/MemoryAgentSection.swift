import LiveKit
import SwiftUI

#if !os(macOS)
    /// The Agent section inside Settings: an Audio row naming the current input
    /// device, which opens the input-device selector.
    ///
    /// The whole section is hidden — not disabled — when the active project has
    /// voice off, because the audio affordance belongs only where a call exists.
    /// The section is iOS/visionOS-only: on macOS the audio-device selector already
    /// lives in the in-call control bar (the `Menu` form of `AudioDeviceSelector`).
    struct MemoryAgentSection: View {
        @Environment(\.voiceEnabled) private var voiceEnabled
        @EnvironmentObject private var localMedia: LocalMediaModel

        @State private var deviceSelectorPresented = false

        var body: some View {
            if voiceEnabled {
                VStack(alignment: .leading, spacing: 3 * .grid) {
                    title
                    card
                }
                .sheet(isPresented: $deviceSelectorPresented) {
                    deviceSelectorSheet
                }
            }
        }

        // MARK: - Rows

        private var title: some View {
            Text("agent.section.title")
                .font(MemoryFont.metaEmphasis)
                .foregroundStyle(.fg3)
                .padding(.top, 2 * .grid)
        }

        private var card: some View {
            Button {
                deviceSelectorPresented = true
            } label: {
                HStack(spacing: 2 * .grid) {
                    Image(systemName: "speaker.wave.2")
                        .font(.body)
                        .foregroundStyle(.fg3)
                        .accessibilityHidden(true)
                    VStack(alignment: .leading, spacing: 0.5 * .grid) {
                        Text("agent.audio.title")
                            .font(MemoryFont.cardHeader)
                            .foregroundStyle(.fg0)
                        Text(verbatim: inputDeviceName)
                            .font(MemoryFont.meta)
                            .foregroundStyle(.fg3)
                            .lineLimit(1)
                    }
                    Spacer()
                    Image(systemName: "chevron.right")
                        .font(.subheadline)
                        .foregroundStyle(.fg3)
                }
                .padding(3 * .grid)
                .contentShape(Rectangle())
            }
            .buttonStyle(.plain)
            .frame(maxWidth: .infinity, alignment: .leading)
            .background(.bg2, in: RoundedRectangle(cornerRadius: .cornerRadiusSmall))
            .accessibilityLabel("agent.audio.title")
            .accessibilityValue(Text(verbatim: inputDeviceName))
        }

        /// The input-device selector, presented as a sheet: the list of devices with
        /// the selected one checked; tapping one applies it and dismisses.
        private var deviceSelectorSheet: some View {
            NavigationStack {
                VStack(alignment: .leading, spacing: 0) {
                    AudioDeviceSelector { deviceSelectorPresented = false }
                    Spacer()
                }
                .padding(4 * .grid)
                .background(.bg1)
                .navigationTitle("agent.audio.input.title")
                .navigationBarTitleDisplayMode(.inline)
                .toolbar {
                    ToolbarItem(placement: .cancellationAction) {
                        Button("settings.close") { deviceSelectorPresented = false }
                    }
                }
            }
            .presentationDetents([.medium])
        }

        // MARK: - Helpers

        /// "Input · iPhone Microphone" — the current device name, localized.
        private var inputDeviceName: String {
            String(localized: "agent.audio.input \(localMedia.selectedAudioDeviceName)")
        }
    }

    #Preview("Voice on") {
        ScrollView {
            MemoryAgentSection()
                .padding(4 * .grid)
        }
        .background(.bg1)
        .environment(\.voiceEnabled, true)
        .environmentObject(LocalMediaModel(room: Room()))
    }

    #Preview("Voice off for the project") {
        ScrollView {
            MemoryAgentSection()
                .padding(4 * .grid)
        }
        .background(.bg1)
        .environment(\.voiceEnabled, false)
        .environmentObject(LocalMediaModel(room: Room()))
    }
#endif
