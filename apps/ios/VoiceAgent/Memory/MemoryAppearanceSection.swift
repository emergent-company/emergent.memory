import SwiftUI

/// The Appearance section inside Settings: a three-way System / Dark / Light
/// picker backed by ``AppearanceStore``.
///
/// The override is applied at the app shell (`.preferredColorScheme`), so this
/// section only writes the selection; it never colours a screen per theme.
struct MemoryAppearanceSection: View {
    @Environment(AppearanceStore.self) private var appearanceStore

    var body: some View {
        VStack(alignment: .leading, spacing: 3 * .grid) {
            title
            card()
        }
    }

    // MARK: - Rows

    private var title: some View {
        Text("appearance.section.title")
            .font(MemoryFont.metaEmphasis)
            .foregroundStyle(.fg3)
            .padding(.top, 2 * .grid)
    }

    private func card() -> some View {
        @Bindable var appearanceStore = appearanceStore
        return VStack(alignment: .leading, spacing: 3 * .grid) {
            HStack(spacing: 2 * .grid) {
                Image(systemName: "sun.max")
                    .font(.body)
                    .foregroundStyle(.fg3)
                    .accessibilityHidden(true)
                VStack(alignment: .leading, spacing: 0.5 * .grid) {
                    Text("appearance.theme.title")
                        .font(MemoryFont.cardHeader)
                        .foregroundStyle(.fg0)
                    Text(subtitle)
                        .font(MemoryFont.meta)
                        .foregroundStyle(.fg3)
                }
                Spacer()
            }
            Picker("appearance.theme.title", selection: $appearanceStore.setting) {
                ForEach(AppearanceSetting.allCases) { setting in
                    Text(label(for: setting)).tag(setting)
                }
            }
            .pickerStyle(.segmented)
            .labelsHidden()
        }
        .padding(3 * .grid)
        .frame(maxWidth: .infinity, alignment: .leading)
        .background(.bg2, in: RoundedRectangle(cornerRadius: .cornerRadiusSmall))
    }

    // MARK: - Helpers

    private var subtitle: LocalizedStringKey {
        switch appearanceStore.setting {
        case .system: "appearance.theme.system.subtitle"
        case .dark: "appearance.theme.dark.subtitle"
        case .light: "appearance.theme.light.subtitle"
        }
    }

    private func label(for setting: AppearanceSetting) -> LocalizedStringKey {
        switch setting {
        case .system: "appearance.theme.system"
        case .dark: "appearance.theme.dark"
        case .light: "appearance.theme.light"
        }
    }
}

#Preview {
    ScrollView {
        MemoryAppearanceSection()
            .padding(4 * .grid)
    }
    .background(.bg1)
    .environment(AppearanceStore())
}
