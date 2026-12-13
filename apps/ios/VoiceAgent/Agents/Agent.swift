import Foundation

/// An agent configured on the Memory control plane.
///
/// Mirrors the gateway's Memory-backed `AgentDefinition` (see
/// `gateway/memory.go`): the list endpoint returns summaries
/// `{ id, name, toolCount, isDefault, description, uiConfig, ... }`. The app is
/// read-only, so only the summary fields it displays are modeled.
///
/// Only the fields the app needs are modeled. Decoding is defensive: unknown
/// or extra JSON fields are ignored, and every field that the server might
/// omit or return as `null` falls back to a default so a single odd record
/// never breaks the whole list.
struct Agent: Identifiable, Codable, Equatable, Sendable {
    let id: String
    let name: String
    /// Number of tools the agent exposes (may be absent).
    let toolCount: Int?
    /// Whether this is the project's default agent (may be absent).
    let isDefault: Bool?
    /// Whether the agent is enabled (accepts conversations). Defaults to true
    /// when absent so a missing flag never breaks the list.
    let enabled: Bool
    /// One-line description shown under the name in the picker (may be absent).
    let description: String?
    /// The agent's Lucide icon name from `uiConfig` (may be absent).
    let icon: String?
    /// The agent's CSS colour from `uiConfig` (may be absent).
    let color: String?

    enum CodingKeys: String, CodingKey {
        case id, name, toolCount, isDefault, enabled, description, uiConfig
    }

    init(from decoder: Decoder) throws {
        let container = try decoder.container(keyedBy: CodingKeys.self)
        id = (try? container.decodeIfPresent(String.self, forKey: .id)) ?? ""
        name = (try? container.decodeIfPresent(String.self, forKey: .name)) ?? ""
        toolCount = (try? container.decodeIfPresent(Int.self, forKey: .toolCount)) ?? nil
        isDefault = (try? container.decodeIfPresent(Bool.self, forKey: .isDefault)) ?? nil
        enabled = (try? container.decodeIfPresent(Bool.self, forKey: .enabled)) ?? true
        description = (try? container.decodeIfPresent(String.self, forKey: .description)) ?? nil
        // `uiConfig` is an arbitrary JSON object the web UI writes as
        // `{ icon, color }`; anything else in it is ignored.
        let appearance = (try? container.decodeIfPresent(Appearance.self, forKey: .uiConfig)) ?? Appearance()
        icon = appearance.icon
        color = appearance.color
    }

    func encode(to encoder: Encoder) throws {
        var container = encoder.container(keyedBy: CodingKeys.self)
        try container.encode(id, forKey: .id)
        try container.encode(name, forKey: .name)
        try container.encodeIfPresent(toolCount, forKey: .toolCount)
        try container.encodeIfPresent(isDefault, forKey: .isDefault)
        try container.encode(enabled, forKey: .enabled)
        try container.encodeIfPresent(description, forKey: .description)
        // Round-trip the appearance through the nested `uiConfig` object.
        if icon != nil || color != nil {
            try container.encode(Appearance(icon: icon, color: color), forKey: .uiConfig)
        }
    }

    /// The appearance slice of `uiConfig`: the icon and colour the web UI lets
    /// the user pick per agent (defaults to the bot glyph and no colour).
    private struct Appearance: Codable {
        let icon: String?
        let color: String?

        init(icon: String? = nil, color: String? = nil) {
            self.icon = icon
            self.color = color
        }
    }
}
