import Foundation
@testable import Memory
import SwiftUI
import Testing

// MARK: - 6.1 / 6.2 — A2UI surface decode, store merge, render

/// The checked-in copy of the server's `BasicCatalog.IDs()`.
///
/// `TestIOSCatalogFixtureMatchesBasicCatalog` in `apps/server/pkg/a2ui` fails
/// when the live catalog and this file disagree, so a component added on the
/// server cannot be silently unrendered here: the fixture test goes red first
/// and the parity test below then pins the renderer to the same ids (#1706).
enum A2UICatalogFixture {
    enum FixtureError: Error {
        case malformed
    }

    static func componentIDs() throws -> [String] {
        let url = URL(fileURLWithPath: #filePath)
            .deletingLastPathComponent()
            .appendingPathComponent("Fixtures/a2ui-basic-catalog.json")
        let object = try JSONSerialization.jsonObject(with: Data(contentsOf: url))
        guard
            let root = object as? [String: Any],
            let ids = root["components"] as? [String]
        else {
            throw FixtureError.malformed
        }
        return ids
    }
}

struct ChatUISurfaceTests {
    @Test func decodesSurfaceMessages() throws {
        let json = #"""
        {"type":"ui","surfaceId":"s1","messages":[
          {"createSurface":{"surfaceId":"s1","catalogId":"memory-basic"}},
          {"updateComponents":{"surfaceId":"s1","components":[{"id":"root","component":"todo","items":[{"label":"a","done":false}]}]}}
        ]}
        """#
        guard case let .ui(surface)? = decodeChatEvent(json) else {
            Issue.record("expected a ui event")
            return
        }
        #expect(surface.surfaceId == "s1")
        try #require(surface.messages.count == 2)
        #expect(surface.messages[0].createSurface?.catalogId == "memory-basic")
        let component = surface.messages[1].updateComponents?.components.first
        #expect(component?.id == "root")
        #expect(component?.component == "todo")
    }

    @Test func decodesSurfaceWithUnknownComponentForFallback() {
        let json = #"{"type":"ui","surfaceId":"s1","messages":[{"updateComponents":{"surfaceId":"s1","components":[{"id":"x","component":"future-card","foo":"bar"}]}}]}"#
        guard case let .ui(surface)? = decodeChatEvent(json) else {
            Issue.record("expected a ui event")
            return
        }
        #expect(surface.messages.first?.updateComponents?.components.first?.component == "future-card")
        #expect(surface.messages.first?.updateComponents?.components.first?.text("foo") == "bar")
    }

    @Test func ignoresMalformedUISurface() {
        #expect(decodeChatEvent(#"{"type":"ui"}"#) == nil)
        #expect(decodeChatEvent(#"{"type":"ui","messages":[]}"#) == nil)
    }

    @MainActor
    @Test func mergesUpdatesAndDeletesSurface() throws {
        let store = ChatActivityStore()
        func apply(_ json: String) {
            guard let event = decodeChatEvent(json) else {
                Issue.record("failed to decode \(json)")
                return
            }
            store.apply(event)
        }

        apply(#"{"type":"ui","surfaceId":"s1","messages":[{"createSurface":{"surfaceId":"s1","catalogId":"memory-basic"}}]}"#)
        apply(#"{"type":"ui","surfaceId":"s1","messages":[{"updateComponents":{"surfaceId":"s1","components":[{"id":"root","component":"code","code":"x"}]}}]}"#)
        try #require(store.surfaces.count == 1)
        #expect(store.surfaces[0].catalogId == "memory-basic")
        #expect(store.surfaces[0].components.count == 1)

        // Same component id updates in place rather than appending.
        apply(#"{"type":"ui","surfaceId":"s1","messages":[{"updateComponents":{"surfaceId":"s1","components":[{"id":"root","component":"code","code":"y"}]}}]}"#)
        try #require(store.surfaces.count == 1)
        try #require(store.surfaces[0].components.count == 1)
        #expect(store.surfaces[0].components[0].text("code") == "y")

        apply(#"{"type":"ui","surfaceId":"s1","messages":[{"deleteSurface":{"surfaceId":"s1"}}]}"#)
        #expect(store.surfaces.isEmpty)
    }

    @MainActor
    @Test func submittedActionMarksCardAnswered() throws {
        let store = ChatActivityStore()
        let json = #"{"type":"ui","surfaceId":"s1","messages":[{"updateComponents":{"surfaceId":"s1","components":[{"id":"root","component":"proposal","kind":"change","summary":"hi"}]}}]}"#
        let event = try #require(decodeChatEvent(json), "failed to decode")
        store.apply(event)
        try #require(store.surfaces.count == 1)
        #expect(store.surfaces[0].submittedActions["root"] == nil)

        store.submitSurfaceAction(surfaceId: "s1", componentId: "root", response: .string("accept"))
        #expect(store.surfaces[0].submittedActions["root"] == .string("accept"))

        store.reset()
        #expect(store.surfaces.isEmpty)
    }

    /// Parity with the server and web renderer: a `ui` event carrying only
    /// `updateComponents` (no `createSurface`) must still open the surface
    /// rather than being dropped.
    @MainActor
    @Test func updateComponentsWithoutCreateSurfaceOpensSurface() throws {
        let store = ChatActivityStore()
        let json = #"{"type":"ui","surfaceId":"s1","messages":[{"updateComponents":{"surfaceId":"s1","components":[{"id":"root","component":"proposal","kind":"change","summary":"hi"}]}}]}"#
        let event = try #require(decodeChatEvent(json), "failed to decode")
        store.apply(event)

        try #require(store.surfaces.count == 1)
        #expect(store.surfaces[0].id == "s1")
        #expect(store.surfaces[0].components.map(\.id) == ["root"])
    }

    /// The renderer must know every component the server advertises. The ids
    /// are not typed here: they are the checked-in copy of `BasicCatalog.IDs()`
    /// that a Go test in `apps/server/pkg/a2ui` keeps equal to the live catalog,
    /// and the second expectation pins the renderer's own case list to the same
    /// set. A new server component therefore fails the fixture test, this test,
    /// or both — it cannot reach the phone as a raw prop dump (#1706).
    @MainActor
    @Test func rendersEveryCatalogCardAndFallback() throws {
        let catalogIDs = try A2UICatalogFixture.componentIDs()
        #expect(!catalogIDs.isEmpty)
        #expect(
            Set(catalogIDs) == Set(A2UICardKind.allCases.map(\.rawValue)),
            "A2UICardKind and the server catalog disagree; a catalog card has no native renderer"
        )
        for id in catalogIDs {
            let component = ChatUIComponent(id: id, component: id, props: [:])
            _ = A2UIComponentCard(component: component, submittedResponse: nil) { _ in }
        }

        // A component outside the catalog (the RenderCatalog superset's
        // `object-card`) keeps resolving to the summary fallback, never crashes.
        let fallback = ChatUIComponent(id: "mystery", component: "mystery", props: [:])
        _ = A2UIComponentCard(component: fallback, submittedResponse: nil) { _ in }
    }

    /// The `sources` card resolves its items like the reply footer resolves a
    /// citation: name from `label`, then `title`/`key`/`id`, and a link when the
    /// row names an object. Nameless items are skipped, as on the web.
    @Test func sourcesCardItemsResolveAsSourceCitations() throws {
        let objectID = "11111111-1111-1111-1111-111111111111"
        let items = ChatUIPropValue.array([
            .object([
                "id": .string(objectID),
                "type": .string("document"),
                "label": .string("Deploy runbook"),
                "url": .string("/objects/\(objectID)"),
            ]),
            .object(["title": .string("Release policy")]),
            .object(["type": .string("document")]),
            .string("not an item object"),
        ])

        let citations = A2UISourceItems.citations(items)
        #expect(citations.map(\.displayName) == ["Deploy runbook", "Release policy"])
        #expect(citations[0].type == "document")
        #expect(citations[0].objectReference?.ref == objectID)
        #expect(citations[1].objectReference == nil)
        #expect(A2UISourceItems.citations(nil).isEmpty)
        #expect(A2UISourceItems.citations(.string("nope")).isEmpty)
    }

    @Test func encodesSurfaceAction() {
        let action = ChatUIAction(componentId: "root", response: .string("accept"))
        guard
            let json = try? encodeChatDecision(.surfaceAction(surfaceId: "s1", action: action)),
            let data = json.data(using: .utf8),
            let object = try? JSONSerialization.jsonObject(with: data) as? [String: Any]
        else {
            Issue.record("surface action did not encode")
            return
        }
        #expect(object["type"] as? String == "surfaceAction")
        #expect(object["surfaceId"] as? String == "s1")
        #expect(object["questionId"] == nil)
        let inner = object["action"] as? [String: Any]
        #expect(inner?["componentId"] as? String == "root")
        #expect(inner?["response"] as? String == "accept")
    }
}

// MARK: - Question interaction shapes (#1705)

/// Pins the A2UI `question` → native card mapping. The catalog advertises an
/// `interactionType` of text|choice|multi|bool; each must reach the control
/// ``QuestionCardView`` draws, and a question with no usable shape must degrade
/// to free text rather than an unanswerable card.
struct A2UIQuestionShapeTests {
    private func component(
        interactionType: String?,
        options: ChatUIPropValue? = nil
    ) -> ChatUIComponent {
        var props: [String: ChatUIPropValue] = ["prompt": .string("PROMPT")]
        if let interactionType {
            props["interactionType"] = .string(interactionType)
        }
        if let options {
            props["options"] = options
        }
        return ChatUIComponent(id: "q1", component: "question", props: props)
    }

    @Test func textQuestionMapsToFreeTextField() {
        let request = component(interactionType: "text").questionRequest(submittedResponse: nil)
        #expect(request.interactionType == .freeText)
        #expect(request.options.isEmpty)
        #expect(request.question == "PROMPT")
    }

    @Test func choiceQuestionMapsToOptionRows() {
        let request = component(
            interactionType: "choice",
            options: .array([
                .object(["label": .string("Alpha"), "value": .string("alpha")]),
                .string("beta"),
            ])
        ).questionRequest(submittedResponse: nil)
        #expect(request.interactionType == .buttons)
        #expect(request.options.map(\.value) == ["alpha", "beta"])
        #expect(request.options.first?.label == "Alpha")
    }

    @Test func multiQuestionMapsToMultiSelect() {
        let request = component(
            interactionType: "multi",
            options: .array([
                .object(["label": .string("One"), "value": .string("one")]),
                .object(["label": .string("Two"), "value": .string("two")]),
            ])
        ).questionRequest(submittedResponse: nil)
        #expect(request.interactionType == .multiSelect)
        #expect(request.options.map(\.value) == ["one", "two"])
    }

    @Test func boolQuestionMapsToYesNo() {
        let request = component(interactionType: "bool").questionRequest(submittedResponse: nil)
        #expect(request.interactionType == .buttons)
        #expect(request.options.map(\.value) == ["yes", "no"])
    }

    @Test func omittedInteractionTypeUsesOptionsOrFreeText() {
        let withOptions = component(
            interactionType: nil,
            options: .array([.string("a")])
        ).questionRequest(submittedResponse: nil)
        #expect(withOptions.interactionType == .buttons)
        #expect(withOptions.options.map(\.value) == ["a"])

        let promptOnly = component(interactionType: nil).questionRequest(submittedResponse: nil)
        #expect(promptOnly.interactionType == .freeText)
    }

    @Test func choiceWithoutOptionsDegradesToFreeText() {
        let request = component(interactionType: "choice").questionRequest(submittedResponse: nil)
        #expect(request.interactionType == .freeText)
    }

    @Test func submittedResponseRendersAnsweredState() {
        let request = component(interactionType: "text")
            .questionRequest(submittedResponse: .string("release/2.0"))
        #expect(request.submittedAnswer == "release/2.0")
        #expect(request.isAnswered)
    }
}
