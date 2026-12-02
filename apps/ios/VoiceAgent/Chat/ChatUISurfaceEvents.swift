import Foundation

/// The four A2UI envelopes. A message carries at most one; unknown members are
/// ignored so newer envelope kinds degrade safely.
struct ChatUIMessage: Equatable, Decodable {
    let createSurface: ChatUICreateSurface?
    let updateComponents: ChatUIUpdateComponents?
    let updateDataModel: ChatUIUpdateDataModel?
    let deleteSurface: ChatUIDeleteSurface?
}

struct ChatUICreateSurface: Equatable, Decodable {
    let surfaceId: String
    let catalogId: String?
}

struct ChatUIUpdateComponents: Equatable, Decodable {
    let surfaceId: String
    let components: [ChatUIComponent]
}

struct ChatUIUpdateDataModel: Equatable, Decodable {
    let surfaceId: String
    let path: String?
    let value: ChatUIPropValue?
}

struct ChatUIDeleteSurface: Equatable, Decodable {
    let surfaceId: String
}

/// A `ui` event: one surface update carrying catalog-validated A2UI messages.
struct ChatUISurfaceEvent: Equatable, Decodable {
    let surfaceId: String
    let messages: [ChatUIMessage]
}

// MARK: - Client → server surface action

/// A user action on a surface component, sent back to the worker. Mirrors the
/// web renderer's `{ componentId, response }` action payload.
struct ChatUIAction: Equatable, Encodable {
    let componentId: String
    let response: ChatUIPropValue

    init(componentId: String, response: ChatUIPropValue) {
        self.componentId = componentId
        self.response = response
    }

    init(componentId: String, response: String) {
        self.init(componentId: componentId, response: .string(response))
    }
}

// MARK: - Accumulated surface state (store)

/// A live A2UI surface: components merged from `updateComponents` in arrival
/// order, plus the actions the user already submitted (rendered answered).
struct ChatUISurface: Identifiable, Equatable {
    let id: String
    var catalogId: String?
    var components: [ChatUIComponent]
    var submittedActions: [String: ChatUIPropValue]

    init(id: String, catalogId: String?, components: [ChatUIComponent] = [], submittedActions: [String: ChatUIPropValue] = [:]) {
        self.id = id
        self.catalogId = catalogId
        self.components = components
        self.submittedActions = submittedActions
    }

    var hasContent: Bool {
        !components.isEmpty
    }
}
