import LiveKit
import SwiftUI

#if os(macOS)
    /// A platform-specific view that shows a list of available audio devices.
    struct AudioDeviceSelector: View {
        @EnvironmentObject private var localMedia: LocalMediaModel

        @State private var audioOptionsPresented = false

        var body: some View {
            Menu {
                ForEach(localMedia.audioDevices, id: \.deviceId) { device in
                    Button {
                        localMedia.select(audioDevice: device)
                    } label: {
                        HStack {
                            Text(device.name)
                            if device.deviceId == localMedia.selectedAudioDeviceID {
                                Image(systemName: "checkmark")
                            }
                        }
                    }
                }
                Divider()
                Button("audio.title") { audioOptionsPresented = true }
            } label: {
                Image(systemName: "chevron.down")
                    .frame(height: 11 * .grid)
                    .font(MemoryFont.metaEmphasis)
                    .contentShape(Rectangle())
            }
            .popover(isPresented: $audioOptionsPresented) {
                AudioOptionsSheet()
            }
        }
    }
#else
    /// The input-device list on touch platforms: each row names a device and
    /// checks the selected one, and tapping a row applies it.
    ///
    /// Presented as a sheet from the Settings → Agent → Audio row (the in-call
    /// control bar uses ``AudioOptionsSheet`` on these platforms instead).
    struct AudioDeviceSelector: View {
        @EnvironmentObject private var localMedia: LocalMediaModel

        /// Called after a device is selected, so the presenting sheet can
        /// dismiss itself.
        var onSelect: () -> Void = {}

        var body: some View {
            ForEach(localMedia.audioDevices, id: \.deviceId) { device in
                Button {
                    localMedia.select(audioDevice: device)
                    onSelect()
                } label: {
                    HStack(spacing: 2 * .grid) {
                        Image(systemName: device.deviceId == localMedia.selectedAudioDeviceID
                            ? "checkmark.circle.fill"
                            : "circle")
                            .font(.body)
                            .foregroundStyle(device.deviceId == localMedia.selectedAudioDeviceID ? .fgAccent : .fg3)
                        Text(device.name)
                            .font(MemoryFont.cardHeader)
                            .foregroundStyle(.fg0)
                            .lineLimit(1)
                        Spacer()
                    }
                    .contentShape(Rectangle())
                }
                .buttonStyle(.plain)
                .accessibilityLabel(device.name)
                .accessibilityAddTraits(device.deviceId == localMedia.selectedAudioDeviceID ? .isSelected : [])
            }
        }
    }
#endif
