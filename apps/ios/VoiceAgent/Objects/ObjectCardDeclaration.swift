import Foundation

// The declaration-driven payload the gateway adds to the object card
// (`GET /api/objects/:id/card`, `apps/web-ui/gateway/object_card.go`): the
// type's resolved `ui.view` layout plus the flattened `entity` fallback. They
// live beside `ObjectCard` (whose `view`/`entity` fields they fill) but in
// their own file so neither `ObjectCard.swift` nor its test suite crosses the
// 400-line lint ceiling.

/// The type-declared object-card layout resolved for one object: the payload the
/// iOS renderer draws its three layouts (`media`, `teaser`, `stat`) from. `kind`
/// names the layout; the remaining fields are the resolved slots, each the
/// object's value for the property the declaration names. A slot whose property
/// the object does not store decodes to nil, so the renderer shows the slot
/// absent rather than empty. Only the slots a layout uses are populated.
struct ObjectCardLayout: Decodable, Equatable, Sendable {
    /// The layout the declaration names. Unknown kinds fall back to the entity.
    enum Kind: String, Sendable {
        case media, teaser, stat
    }

    var kind: String
    /// The media/stat subtitle: one property value.
    var subtitle: ObjectCardField?
    /// The media facts: the type's declared `inline` selection.
    var facts: [ObjectCardField]
    /// The teaser's status badge (the object's workflow status).
    var status: ObjectCardStatus?
    /// The teaser's date line: one property value.
    var date: ObjectCardField?
    /// The teaser's three-line-clamped prose: one property value.
    var text: ObjectCardField?
    /// The stat's value and unit: two property values.
    var number: ObjectCardField?
    var unit: ObjectCardField?

    /// The named layout, or nil when the kind string is absent or unknown (the
    /// renderer then falls back to the entity, exactly as an absent declaration).
    var layoutKind: Kind? {
        Kind(rawValue: kind)
    }

    init(
        kind: String = "",
        subtitle: ObjectCardField? = nil,
        facts: [ObjectCardField] = [],
        status: ObjectCardStatus? = nil,
        date: ObjectCardField? = nil,
        text: ObjectCardField? = nil,
        number: ObjectCardField? = nil,
        unit: ObjectCardField? = nil
    ) {
        self.kind = kind
        self.subtitle = subtitle
        self.facts = facts
        self.status = status
        self.date = date
        self.text = text
        self.number = number
        self.unit = unit
    }

    private enum CodingKeys: String, CodingKey {
        case kind, subtitle, facts, status, date, text, number, unit
    }

    init(from decoder: Decoder) throws {
        let container = try decoder.container(keyedBy: CodingKeys.self)
        kind = (try? container.decodeIfPresent(String.self, forKey: .kind)) ?? ""
        subtitle = (try? container.decodeIfPresent(ObjectCardField.self, forKey: .subtitle)) ?? nil
        facts = (try? container.decodeIfPresent([ObjectCardField].self, forKey: .facts)) ?? []
        status = (try? container.decodeIfPresent(ObjectCardStatus.self, forKey: .status)) ?? nil
        date = (try? container.decodeIfPresent(ObjectCardField.self, forKey: .date)) ?? nil
        text = (try? container.decodeIfPresent(ObjectCardField.self, forKey: .text)) ?? nil
        number = (try? container.decodeIfPresent(ObjectCardField.self, forKey: .number)) ?? nil
        unit = (try? container.decodeIfPresent(ObjectCardField.self, forKey: .unit)) ?? nil
    }
}

/// The flattened fallback row a client that only understands the basic catalog
/// renders: the type identity, the object's title, and the declared facts as a
/// label/value list (the same selection the media layout's facts use).
struct ObjectCardEntity: Decodable, Equatable, Sendable {
    var type: ObjectCardType
    var title: String
    var facts: [ObjectCardField]

    init(type: ObjectCardType, title: String, facts: [ObjectCardField] = []) {
        self.type = type
        self.title = title
        self.facts = facts
    }

    private enum CodingKeys: String, CodingKey {
        case type, title, facts
    }

    init(from decoder: Decoder) throws {
        let container = try decoder.container(keyedBy: CodingKeys.self)
        type = (try? container.decodeIfPresent(ObjectCardType.self, forKey: .type)) ?? ObjectCardType()
        title = (try? container.decodeIfPresent(String.self, forKey: .title)) ?? ""
        facts = (try? container.decodeIfPresent([ObjectCardField].self, forKey: .facts)) ?? []
    }
}
