#if os(iOS)
    import SwiftUI

    /// The composer's dictation mic affordance: a plain glyph (not the filled
    /// send round, so the two controls read as distinct) with a full 44pt hit
    /// target. The glyph follows the model state — mic (idle), stop (recording),
    /// mic-off (denied).
    struct DictationMicButton: View {
        let state: DictationModel.State
        let action: () -> Void

        var body: some View {
            Button(action: action) {
                Image(systemName: symbolName)
                    .font(.body.weight(.medium))
                    .foregroundStyle(foreground)
                    .frame(minWidth: 44, minHeight: 44)
                    .contentShape(Rectangle())
            }
            .buttonStyle(.plain)
            .accessibilityLabel(labelKey)
            .accessibilityHint(hintKey)
        }

        private var symbolName: String {
            switch state {
            case .idle: "mic"
            case .recording: "stop.fill"
            case .denied: "mic.slash"
            }
        }

        private var foreground: Color {
            switch state {
            case .idle: .fg1
            case .recording: .fgSerious
            case .denied: .fg3
            }
        }

        private var labelKey: LocalizedStringKey {
            state == .recording ? "chat.dictation.stop" : "chat.mic"
        }

        private var hintKey: LocalizedStringKey {
            state == .recording ? "chat.dictation.stop.hint" : "chat.mic.hint"
        }
    }

    /// The composer's dictation hint line, drawn under the box only while
    /// dictation is recording or denied. The denied state carries the
    /// "Open Settings" way-forward; the recording state shows a live dot and
    /// the stop/send guidance.
    struct DictationHint: View {
        let state: DictationModel.State
        let onOpenSettings: () -> Void

        var body: some View {
            switch state {
            case .idle:
                EmptyView()
            case .recording:
                recordingHint
            case let .denied(permission):
                deniedHint(permission)
            }
        }

        private var recordingHint: some View {
            HStack(alignment: .center, spacing: 2 * .grid) {
                Circle()
                    .fill(.fgAccent)
                    .frame(width: 6, height: 6)
                Text("chat.dictation.listening")
                    .font(MemoryFont.meta)
                    .foregroundStyle(.fg3)
            }
            .frame(maxWidth: .infinity, alignment: .leading)
        }

        private func deniedHint(_ permission: DictationModel.Permission) -> some View {
            VStack(alignment: .leading, spacing: 1 * .grid) {
                HStack(alignment: .top, spacing: 2 * .grid) {
                    Image(systemName: "mic.slash")
                        .font(.caption)
                        .foregroundStyle(.fgSerious)
                    Text(permission.messageKey)
                        .font(MemoryFont.meta)
                        .foregroundStyle(.fg3)
                        .frame(maxWidth: .infinity, alignment: .leading)
                }
                HStack(spacing: 2 * .grid) {
                    Button(action: onOpenSettings) {
                        Text("chat.denied.openSettings")
                            .font(MemoryFont.metaEmphasis)
                            .foregroundStyle(.fgAccent)
                            .contentShape(Rectangle())
                    }
                    .buttonStyle(.plain)
                    Text("chat.denied.keepTyping")
                        .font(MemoryFont.meta)
                        .foregroundStyle(.fg3)
                }
            }
            .frame(maxWidth: .infinity, alignment: .leading)
        }
    }

    extension DictationModel.Permission {
        /// The hint line's lead sentence, keyed per denied permission.
        var messageKey: LocalizedStringKey {
            switch self {
            case .speech: "chat.denied.speech"
            case .microphone: "chat.denied.microphone"
            }
        }
    }
#endif
