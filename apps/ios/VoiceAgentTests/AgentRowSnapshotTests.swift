@testable import Memory
import SwiftUI
import Testing

/// Renders the agent picker's avatar-led rows to PNG (light and dark) so the
/// design can be reviewed and diffed without a live control plane.
///
/// The render is a full-device frame — status bar, header with the project
/// pill, the rows, the tab bar and the home indicator — so it matches the
/// mockup's `screenshot:` convention of a whole-phone capture (the `-serve` /
/// `-build` renderer draws it under the authored markup with the phone's rim
/// and corner radius). The images are written to the app's Documents directory;
/// the printed `SNAPSHOT_WROTE` paths are the simulator sandbox paths to pull
/// back for review.
@MainActor
struct AgentRowSnapshotTests {
    /// The model has no memberwise initializer (it decodes defensively), so
    /// sample agents are built from JSON — the same summary shape the gateway
    /// returns.
    private static func agent(_ json: String) -> Agent {
        guard let data = json.data(using: .utf8),
              let decoded = try? JSONDecoder().decode(Agent.self, from: data)
        else {
            fatalError("malformed agent fixture")
        }
        return decoded
    }

    private static var sampleAgents: [Agent] {
        [
            agent(##"{"id":"1","name":"Memory","isDefault":true,"enabled":true,"description":"Answers with this project's model and tools.","uiConfig":{"icon":"bot"}}"##),
            agent(##"{"id":"2","name":"code-researcher","isDefault":false,"enabled":true,"description":"Clones a repo, reads the source, returns findings.","uiConfig":{"icon":"search","color":"#2563EB"}}"##),
            agent(##"{"id":"3","name":"designer","isDefault":false,"enabled":true,"description":"Draws architecture, API and UI designs as artifacts.","uiConfig":{"icon":"pen","color":"#7C3AED"}}"##),
            agent(##"{"id":"4","name":"coder","isDefault":false,"enabled":true,"description":"Writes code that satisfies well-defined criteria.","uiConfig":{"icon":"code","color":"#0EA5E9"}}"##),
            agent(##"{"id":"5","name":"review-manager","isDefault":false,"enabled":true,"description":"Picks a reviewer and enforces the verdict.","uiConfig":{"icon":"check-circle","color":"#10B981"}}"##),
        ]
    }

    @Test func renderAgentsListSnapshot() throws {
        let documents = try FileManager.default.url(
            for: .documentDirectory, in: .userDomainMask, appropriateFor: nil, create: true
        )
        for scheme in [ColorScheme.light, .dark] {
            let renderer = ImageRenderer(content: snapshotView(colorScheme: scheme))
            renderer.scale = 2
            renderer.proposedSize = ProposedViewSize(width: 390, height: 844)
            let image = try #require(renderer.uiImage)
            let data = try #require(image.pngData())
            let name = scheme == .light ? "agents-default-light.png" : "agents-default-dark.png"
            let url = documents.appendingPathComponent(name)
            try data.write(to: url)
            print("SNAPSHOT_WROTE \(url.path)")
        }
    }

    // MARK: - Full-device frame

    private func snapshotView(colorScheme: ColorScheme) -> some View {
        VStack(spacing: 0) {
            statusBar
            header
            rows
            Spacer(minLength: 0)
            tabBar
        }
        .background(.bg1)
        .frame(width: 390, height: 844)
        .overlay(alignment: .bottom) { homeIndicator }
        .environment(\.colorScheme, colorScheme)
    }

    private var statusBar: some View {
        HStack {
            Text("9:41")
                .font(.system(size: 15, weight: .semibold))
                .foregroundStyle(.fg0)
            Spacer()
            Text("5G")
                .font(.system(size: 13, weight: .semibold))
                .foregroundStyle(.fg0)
            Image(systemName: "battery.100")
                .font(.system(size: 13, weight: .semibold))
                .foregroundStyle(.fg0)
        }
        .padding(.horizontal, 24)
        .padding(.top, 14)
        .padding(.bottom, 8)
    }

    private var header: some View {
        HStack(alignment: .center) {
            VStack(alignment: .leading, spacing: 2) {
                Text("Agents")
                    .font(.largeTitle.bold())
                    .foregroundStyle(.fg0)
                Text("Pick an agent to talk to")
                    .font(.subheadline)
                    .foregroundStyle(.fg3)
            }
            Spacer()
            projectPill
        }
        .padding(.horizontal, 16)
        .padding(.bottom, 12)
    }

    /// Mirrors `MemoryProjectSwitcher`'s pill: the project glyph, the active
    /// name, and the menu chevron on a `.bg2` capsule.
    private var projectPill: some View {
        HStack(spacing: 4) {
            Image(systemName: "square.stack.3d.up")
                .font(.footnote)
                .foregroundStyle(.fgAccent)
            Text("Memory · dev")
                .font(.subheadline.weight(.semibold))
                .foregroundStyle(.fg0)
                .lineLimit(1)
            Image(systemName: "chevron.up.chevron.down")
                .font(.caption2.weight(.semibold))
                .foregroundStyle(.fg3)
        }
        .padding(.horizontal, 12)
        .padding(.vertical, 8)
        .background(.bg2, in: Capsule())
    }

    private var rows: some View {
        VStack(spacing: 4) {
            ForEach(Self.sampleAgents) { agent in
                AgentRowView(agent: agent, isSelected: agent.isDefault == true) {}
                    .padding(.horizontal, 12)
            }
        }
    }

    private var tabBar: some View {
        HStack {
            Spacer()
            tabItem(systemImage: "person.2", label: "Agents", selected: true)
            Spacer()
            tabItem(systemImage: "gearshape", label: "Settings", selected: false)
            Spacer()
        }
        .padding(.top, 10)
        .padding(.bottom, 8)
        .background(.bg1)
        .overlay(alignment: .top) {
            Rectangle()
                .fill(.fg3.opacity(0.25))
                .frame(height: 1)
        }
    }

    private func tabItem(systemImage: String, label: String, selected: Bool) -> some View {
        VStack(spacing: 3) {
            Image(systemName: systemImage)
                .font(.system(size: 20, weight: .regular))
                .foregroundStyle(selected ? AnyShapeStyle(.fgAccent) : AnyShapeStyle(.fg3))
            Text(label)
                .font(.system(size: 10, weight: selected ? .semibold : .regular))
                .foregroundStyle(selected ? AnyShapeStyle(.fgAccent) : AnyShapeStyle(.fg3))
        }
    }

    private var homeIndicator: some View {
        RoundedRectangle(cornerRadius: 2.5)
            .fill(.fg0)
            .frame(width: 134, height: 5)
            .padding(.bottom, 8)
    }
}
