import Foundation
@testable import Memory
import Testing

/// The declaration-driven object-card payload (`view` and `entity`), pinned to
/// what the gateway's `GET /api/objects/:id/card` returns for a type that
/// declares a `ui.view.layout` (`object_card.go`, and its
/// `TestObjectCardCarriesDeclarationDrivenView` fixture).
struct ObjectCardDeclarationDecodingTests {
    @Test func mediaViewDecodesItsSlots() throws {
        let card = try JSONDecoder().decode(ObjectCard.self, from: Data(#"""
        {"id":"o1","title":"Dana Whitfield","type":{"name":"person","label":"Person","icon":"user","color":"#3b82f6"},
         "view":{
           "kind":"media",
           "subtitle":{"label":"Role","value":"Director of Platform"},
           "facts":[
             {"label":"Email","value":"dana.whitfield@acme.dev"},
             {"label":"Born","value":"1984-03-11"}
           ]
         }}
        """#.utf8))
        let view = try #require(card.view)
        #expect(view.kind == "media")
        #expect(view.layoutKind == .media)
        #expect(view.subtitle == ObjectCardField(label: "Role", value: "Director of Platform"))
        #expect(view.facts == [
            ObjectCardField(label: "Email", value: "dana.whitfield@acme.dev"),
            ObjectCardField(label: "Born", value: "1984-03-11"),
        ])
        // Slots the media layout does not use are absent, not empty.
        #expect(view.status == nil)
        #expect(view.date == nil)
        #expect(view.text == nil)
        #expect(view.number == nil)
        #expect(view.unit == nil)
    }

    @Test func teaserViewDecodesItsSlots() throws {
        let card = try JSONDecoder().decode(ObjectCard.self, from: Data(#"""
        {"id":"o1","title":"Move dev deployments to Railway","type":{"name":"decision"},
         "view":{
           "kind":"teaser",
           "status":{"value":"active","label":"Accepted","tone":"success"},
           "date":{"label":"Decided","value":"2026-11-18"},
           "text":{"label":"Summary","value":"Deploy on Railway."}
         }}
        """#.utf8))
        let view = try #require(card.view)
        #expect(view.kind == "teaser")
        #expect(view.layoutKind == .teaser)
        #expect(view.status == ObjectCardStatus(value: "active", label: "Accepted", tone: "success"))
        #expect(view.date == ObjectCardField(label: "Decided", value: "2026-11-18"))
        #expect(view.text == ObjectCardField(label: "Summary", value: "Deploy on Railway."))
        #expect(view.subtitle == nil)
        #expect(view.facts.isEmpty)
        #expect(view.number == nil)
    }

    @Test func statViewDecodesItsSlots() throws {
        let card = try JSONDecoder().decode(ObjectCard.self, from: Data(#"""
        {"id":"o1","title":"Västmanland BESS","type":{"name":"storage"},
         "view":{
           "kind":"stat",
           "number":{"label":"Capacity","value":"100"},
           "unit":{"label":"Capacity unit","value":"MWh"},
           "subtitle":{"label":"Technology","value":"molten iron"}
         }}
        """#.utf8))
        let view = try #require(card.view)
        #expect(view.kind == "stat")
        #expect(view.layoutKind == .stat)
        #expect(view.number == ObjectCardField(label: "Capacity", value: "100"))
        #expect(view.unit == ObjectCardField(label: "Capacity unit", value: "MWh"))
        #expect(view.subtitle == ObjectCardField(label: "Technology", value: "molten iron"))
        #expect(view.facts.isEmpty)
        #expect(view.status == nil)
    }

    @Test func entityFallbackDecodesTypeTitleAndFacts() throws {
        let card = try JSONDecoder().decode(ObjectCard.self, from: Data(#"""
        {"id":"o1","type":{"name":"person","label":"Person","icon":"user","color":"#3b82f6"},
         "entity":{
           "type":{"name":"person","label":"Person","icon":"user","color":"#3b82f6"},
           "title":"Dana Whitfield",
           "facts":[
             {"label":"Email","value":"dana.whitfield@acme.dev"},
             {"label":"Born","value":"1984-03-11"}
           ]
         }}
        """#.utf8))
        #expect(card.view == nil)
        let entity = try #require(card.entity)
        #expect(entity.type == ObjectCardType(name: "person", label: "Person", icon: "user", color: "#3b82f6"))
        #expect(entity.title == "Dana Whitfield")
        #expect(entity.facts == [
            ObjectCardField(label: "Email", value: "dana.whitfield@acme.dev"),
            ObjectCardField(label: "Born", value: "1984-03-11"),
        ])
    }

    @Test func absentViewAndEntityDecodeToNil() throws {
        // A type that declares no layout still carries the `entity` fallback on
        // every card, but no `view`.
        let withEntity = try JSONDecoder().decode(ObjectCard.self, from: Data(#"""
        {"id":"o1","entity":{"type":{"name":"person"},"title":"sam","facts":[]}}
        """#.utf8))
        #expect(withEntity.view == nil)
        #expect(withEntity.entity != nil)

        // Backward compat: an older payload carries neither key, and decodes to
        // nil rather than throwing.
        let bare = try JSONDecoder().decode(ObjectCard.self, from: Data(#"{"id":"o1"}"#.utf8))
        #expect(bare.view == nil)
        #expect(bare.entity == nil)
    }
}
