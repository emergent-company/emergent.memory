import SwiftUI

/// The About section inside Settings: a Version row naming the app version and
/// build number read from the main bundle.
struct MemoryAboutSection: View {
    /// Injectable for tests; `nil` reads the live bundle.
    var version: String?
    var build: String?

    var body: some View {
        VStack(alignment: .leading, spacing: 3 * .grid) {
            title
            card
        }
    }

    // MARK: - Rows

    private var title: some View {
        Text("about.section.title")
            .font(MemoryFont.metaEmphasis)
            .foregroundStyle(.fg3)
            .padding(.top, 2 * .grid)
    }

    private var card: some View {
        HStack(spacing: 2 * .grid) {
            Image(systemName: "doc.text")
                .font(.body)
                .foregroundStyle(.fg3)
                .accessibilityHidden(true)
            VStack(alignment: .leading, spacing: 0.5 * .grid) {
                Text("about.version.title")
                    .font(MemoryFont.cardHeader)
                    .foregroundStyle(.fg0)
                Text(verbatim: versionText)
                    .font(MemoryFont.meta)
                    .foregroundStyle(.fg3)
            }
            Spacer()
        }
        .padding(3 * .grid)
        .frame(maxWidth: .infinity, alignment: .leading)
        .background(.bg2, in: RoundedRectangle(cornerRadius: .cornerRadiusSmall))
    }

    // MARK: - Version

    /// The "0.105.0 · build 1050" string, from the injected values or the bundle.
    private var versionText: String {
        let resolvedVersion = version ?? Bundle.main.object(forInfoDictionaryKey: "CFBundleShortVersionString") as? String
        let resolvedBuild = build ?? Bundle.main.object(forInfoDictionaryKey: "CFBundleVersion") as? String
        return DeviceInfo.versionDisplay(version: resolvedVersion, build: resolvedBuild)
    }
}

#Preview {
    ScrollView {
        MemoryAboutSection()
            .padding(4 * .grid)
    }
    .background(.bg1)
}
