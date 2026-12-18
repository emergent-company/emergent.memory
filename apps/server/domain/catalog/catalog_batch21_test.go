package catalog

import (
	"strings"
	"testing"
	"unicode"

	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/apps/server/pkg/sdk/schemaicon"
)

// batch21Types is the batch-21 expansion: the publication event family and the
// five concrete event kinds beside it, the three road-vehicle kinds, a batch of
// like products, and the three biomolecules under BioChemEntity.
var batch21Types = []string{
	// event.yaml — publication events
	"PublicationEvent", "BroadcastEvent", "OnDemandEvent",
	// event.yaml — concrete event kinds
	"ConferenceEvent", "DanceEvent", "DeliveryEvent", "PerformingArtsEvent", "SaleEvent",
	// transport.yaml — road vehicles
	"BusOrCoach", "Motorcycle", "MotorizedBicycle",
	// commerce.yaml — a batch of like products
	"SomeProducts",
	// biochem.yaml — biomolecules
	"Gene", "MolecularEntity", "Protein",
}

// batch21Parents pins each new type's anchor. Every class in this batch has
// exactly one rdfs:subClassOf upstream, so nothing here is a flattening: the
// catalogue repeats the vocabulary parent and TestBatch21Flattenings proves it
// against batch21SchemaParents.
//
// PublicationEvent is a same-batch parent: BroadcastEvent and OnDemandEvent hang
// off it rather than off Event, which is what schema.org says and what keeps the
// publication branch readable. ConferenceEvent and PerformingArtsEvent are
// schema.org **pending** classes -- they are in the vocabulary snapshot and
// resolve to Event upstream, so they are not catalogue inventions.
var batch21Parents = map[string]string{
	"PublicationEvent":    "Event",
	"BroadcastEvent":      "PublicationEvent",
	"OnDemandEvent":       "PublicationEvent",
	"ConferenceEvent":     "Event",
	"DanceEvent":          "Event",
	"DeliveryEvent":       "Event",
	"PerformingArtsEvent": "Event",
	"SaleEvent":           "Event",
	"BusOrCoach":          "Vehicle",
	"Motorcycle":          "Vehicle",
	"MotorizedBicycle":    "Vehicle",
	"SomeProducts":        "Product",
	"Gene":                "BioChemEntity",
	"MolecularEntity":     "BioChemEntity",
	"Protein":             "BioChemEntity",
}

// batch21SchemaParents is every rdfs:subClassOf each new type has in schema.org,
// read from the vocabulary snapshot (schemaorg-current.jsonld) rather than from
// this catalogue. All fifteen have exactly one, so the catalogue cannot be
// flattening any of them.
var batch21SchemaParents = map[string][]string{
	"PublicationEvent":    {"Event"},
	"BroadcastEvent":      {"PublicationEvent"},
	"OnDemandEvent":       {"PublicationEvent"},
	"ConferenceEvent":     {"Event"},
	"DanceEvent":          {"Event"},
	"DeliveryEvent":       {"Event"},
	"PerformingArtsEvent": {"Event"},
	"SaleEvent":           {"Event"},
	"BusOrCoach":          {"Vehicle"},
	"Motorcycle":          {"Vehicle"},
	"MotorizedBicycle":    {"Vehicle"},
	"SomeProducts":        {"Product"},
	"Gene":                {"BioChemEntity"},
	"MolecularEntity":     {"BioChemEntity"},
	"Protein":             {"BioChemEntity"},
}

// TestBatch21Flattenings holds the batch to the vocabulary: every new type's
// catalogue parent must be one of its schema.org parents, and no type in this
// batch may have more than one. The second half is the assertion that the batch
// added no flattening -- a type whose anchor dropped a second parent would show
// up here rather than being silently documented.
func TestBatch21Flattenings(t *testing.T) {
	cat := loadCat(t)

	var multiParent []string
	for _, name := range batch21Types {
		d, ok := Detail(cat, name)
		require.True(t, ok, "detail of %s", name)
		schemaParents := batch21SchemaParents[name]
		require.NotEmpty(t, schemaParents, "%s has no recorded schema.org parent", name)
		require.Contains(t, schemaParents, d.Type.Parent,
			"%s is anchored at %s, which is not one of its schema.org parents %v",
			name, d.Type.Parent, schemaParents)
		require.Equal(t, batch21Parents[name], d.Type.Parent,
			"%s must be anchored at %s", name, batch21Parents[name])
		if len(schemaParents) > 1 {
			multiParent = append(multiParent, name)
		}
	}

	require.Empty(t, multiParent,
		"no type in batch 21 is multi-parent upstream; these gained a parent: %v", multiParent)
}

// batch21Aliases is every alias the batch introduces, mapped to its canonical
// type. Four words the batch deliberately does not take: "conference" belongs to
// BusinessEvent, "parcel delivery" and "shipment" belong to ParcelDelivery, and
// "publication" is the CreativeWork side of the relation, not a publication
// event.
var batch21Aliases = map[string]string{
	"publication event":     "PublicationEvent",
	"release event":         "PublicationEvent",
	"publishing event":      "PublicationEvent",
	"broadcast event":       "BroadcastEvent",
	"live broadcast":        "BroadcastEvent",
	"tv broadcast":          "BroadcastEvent",
	"on demand event":       "OnDemandEvent",
	"video on demand":       "OnDemandEvent",
	"streaming event":       "OnDemandEvent",
	"conference event":      "ConferenceEvent",
	"convention":            "ConferenceEvent",
	"symposium":             "ConferenceEvent",
	"dance event":           "DanceEvent",
	"dance performance":     "DanceEvent",
	"ballet":                "DanceEvent",
	"delivery event":        "DeliveryEvent",
	"goods delivery":        "DeliveryEvent",
	"home delivery":         "DeliveryEvent",
	"performing arts event": "PerformingArtsEvent",
	"performing arts":       "PerformingArtsEvent",
	"live performance":      "PerformingArtsEvent",
	"sale event":            "SaleEvent",
	"clearance sale":        "SaleEvent",
	"discount sale":         "SaleEvent",
	"bus":                   "BusOrCoach",
	"coach":                 "BusOrCoach",
	"coach bus":             "BusOrCoach",
	"minibus":               "BusOrCoach",
	"motorbike":             "Motorcycle",
	"motor cycle":           "Motorcycle",
	"moped":                 "MotorizedBicycle",
	"electric bike":         "MotorizedBicycle",
	"e-bike":                "MotorizedBicycle",
	"motorised bicycle":     "MotorizedBicycle",
	"some products":         "SomeProducts",
	"product batch":         "SomeProducts",
	"product lot":           "SomeProducts",
	"stock lot":             "SomeProducts",
	"genetic sequence":      "Gene",
	"gene locus":            "Gene",
	"allele":                "Gene",
	"molecule":              "MolecularEntity",
	"chemical entity":       "MolecularEntity",
	"molecular compound":    "MolecularEntity",
	"protein molecule":      "Protein",
	"polypeptide":           "Protein",
}

// batch21Categories pins the browse facet each row lands in. All eight event
// kinds browse under event, the three road vehicles under transport, the product
// batch under commerce, and the biomolecules under health -- BioChemEntity
// itself browses under knowledge, but a gene or a protein is looked for under
// health.
var batch21Categories = map[string]string{
	"PublicationEvent":    "event",
	"BroadcastEvent":      "event",
	"OnDemandEvent":       "event",
	"ConferenceEvent":     "event",
	"DanceEvent":          "event",
	"DeliveryEvent":       "event",
	"PerformingArtsEvent": "event",
	"SaleEvent":           "event",
	"BusOrCoach":          "transport",
	"Motorcycle":          "transport",
	"MotorizedBicycle":    "transport",
	"SomeProducts":        "commerce",
	"Gene":                "health",
	"MolecularEntity":     "health",
	"Protein":             "health",
}

// TestBatch21TypesAndFacets holds every new type to the browse shape the UI reads
// and pins the facet counts the batch produces.
func TestBatch21TypesAndFacets(t *testing.T) {
	cat := loadCat(t)
	require.Len(t, batch21Types, 15)

	names := make(map[string]bool, len(cat.Types))
	// lowerNames answers the alias check the way the resolver does: the loader
	// folds case, so an alias that differs from a type name only in case is still
	// the same word.
	lowerNames := make(map[string]bool, len(cat.Types))
	for _, ty := range cat.Types {
		names[ty.Name] = true
		lowerNames[strings.ToLower(ty.Name)] = true
	}

	byName := make(map[string]Type, len(cat.Types))
	for _, ty := range cat.Types {
		byName[ty.Name] = ty
	}

	wantCategory := map[string]bool{
		"event": true, "transport": true, "commerce": true, "health": true,
	}
	facets := map[string]int{}
	for _, name := range batch21Types {
		ty, ok := byName[name]
		require.True(t, ok, "missing batch-21 type %s", name)

		require.Equal(t, batch21Parents[name], ty.Parent, "%s parent", name)
		require.True(t, names[ty.Parent], "type %s has unresolved parent %s", name, ty.Parent)

		require.Equal(t, batch21Categories[name], ty.Category, "%s category", name)
		require.True(t, wantCategory[ty.Category], "%s has unexpected category %q", name, ty.Category)

		require.NotEmpty(t, ty.Label, "%s has no label", name)

		desc := strings.TrimSpace(ty.Description)
		require.NotEmpty(t, desc, "%s has no description", name)
		require.True(t, strings.HasSuffix(desc, "."),
			"%s description must end in '.': %q", name, desc)
		require.NotContains(t, desc, ". ",
			"%s description must be one sentence: %q", name, desc)

		require.NotEmpty(t, ty.Labels, "%s has no aliases", name)
		require.LessOrEqual(t, len(ty.Labels), 4, "%s has too many aliases", name)
		for _, alias := range ty.Labels {
			require.Equal(t, strings.ToLower(alias), alias,
				"%s alias %q must be lowercase", name, alias)
			lowered := strings.ToLower(alias)
			// An alias identical to its own type's name is redundant but harmless
			// (the exact type name wins in the resolver anyway); the hazard is an
			// alias that takes a word *another* installed type answers to.
			require.False(t, lowerNames[lowered] && lowered != strings.ToLower(name),
				"%s alias %q is also a type name; that word needs a migration", name, alias)
		}

		icon, _ := ty.UI["icon"].(string)
		require.NotEmpty(t, icon, "%s has no ui.icon", name)
		require.True(t, schemaicon.IsRenderable(icon),
			"%s ships unrenderable icon %q", name, icon)
		color, _ := ty.UI["color"].(string)
		require.True(t, IsTypePaletteColor(color),
			"%s ships colour %q outside TypePalette", name, color)

		require.NotEmpty(t, ty.Properties, "%s has no properties", name)
		require.NotEmpty(t, ty.Required, "%s declares no required property", name)
		for _, field := range ty.Required {
			require.Contains(t, ty.Properties, field,
				"%s requires %q but does not declare it", name, field)
		}
		require.Contains(t, ty.Properties, "name", "%s must declare the name property", name)
		require.Equal(t, []string{"name"}, ty.Required, "%s must require exactly name", name)

		facets[ty.Category]++
	}

	// The facet counts these 15 rows produce.
	require.Equal(t, 8, facets["event"], "event facet contribution")
	require.Equal(t, 3, facets["transport"], "transport facet contribution")
	require.Equal(t, 1, facets["commerce"], "commerce facet contribution")
	require.Equal(t, 3, facets["health"], "health facet contribution")

	got := List(cat, ListFilter{Limit: maxListLimit})
	catalogue := make(map[string]int, len(got.Categories))
	for _, c := range got.Categories {
		catalogue[c.Key] = c.Count
	}
	for category, want := range facets {
		require.GreaterOrEqual(t, catalogue[category], want,
			"%s facet lost types", category)
	}
}

// TestBatch21ProjectionChains pins the hops the new anchors add, so projecting a
// leaf carries every intermediate ancestor up to Thing. The publication children
// are the same-batch case: BroadcastEvent -> PublicationEvent -> Event -> Thing.
func TestBatch21ProjectionChains(t *testing.T) {
	cat := loadCat(t)
	cases := map[string][]string{
		"PublicationEvent":    {"Event", "Thing"},
		"BroadcastEvent":      {"PublicationEvent", "Event", "Thing"},
		"OnDemandEvent":       {"PublicationEvent", "Event", "Thing"},
		"ConferenceEvent":     {"Event", "Thing"},
		"DanceEvent":          {"Event", "Thing"},
		"DeliveryEvent":       {"Event", "Thing"},
		"PerformingArtsEvent": {"Event", "Thing"},
		"SaleEvent":           {"Event", "Thing"},
		"BusOrCoach":          {"Vehicle", "Product", "Thing"},
		"Motorcycle":          {"Vehicle", "Product", "Thing"},
		"MotorizedBicycle":    {"Vehicle", "Product", "Thing"},
		"SomeProducts":        {"Product", "Thing"},
		"Gene":                {"BioChemEntity", "Thing"},
		"MolecularEntity":     {"BioChemEntity", "Thing"},
		"Protein":             {"BioChemEntity", "Thing"},
	}
	for name, wantAncestors := range cases {
		d, ok := Detail(cat, name)
		require.True(t, ok, "detail of %s", name)
		require.Equal(t, wantAncestors, d.Ancestors, "ancestors of %s", name)
	}
}

// TestBatch21AliasOwnership pins every alias the batch introduces, proves the
// YAML and the list above agree, and proves no existing type lost a word.
func TestBatch21AliasOwnership(t *testing.T) {
	cat := loadCat(t)

	inBatch := make(map[string]bool, len(batch21Types))
	for _, name := range batch21Types {
		inBatch[name] = true
	}
	existing := make(map[string]string)
	byName := make(map[string]Type, len(cat.Types))
	for _, ty := range cat.Types {
		byName[ty.Name] = ty
		if inBatch[ty.Name] {
			continue
		}
		for _, alias := range ty.Labels {
			existing[alias] = ty.Name
		}
	}

	// The hardcoded map is the documented contract; the YAML is what ships. They
	// must name the same aliases, or one of the two is stale.
	declared := make(map[string][]string)
	for alias, name := range batch21Aliases {
		declared[name] = append(declared[name], alias)
	}
	for _, name := range batch21Types {
		ty, ok := byName[name]
		require.True(t, ok, "missing batch-21 type %s", name)
		require.ElementsMatch(t, declared[name], ty.Labels,
			"%s ships aliases %v but the batch test declares %v", name, ty.Labels, declared[name])
	}

	for alias, name := range batch21Aliases {
		owner, taken := existing[alias]
		require.False(t, taken,
			"batch-21 alias %q on %s is already owned by %s; migrate it instead",
			alias, name, owner)
	}

	for query, want := range batch21Aliases {
		got := ResolveTypes(cat, query, 3)
		require.NotEmpty(t, got, "no match for %q", query)
		require.Equal(t, want, got[0].Name, "query %q resolved to %s, want %s", query, got[0].Name, want)
	}

	// The words the existing owners already had are still theirs -- including the
	// four this batch deliberately did not take.
	for query, want := range map[string]string{
		"conference":      "BusinessEvent",
		"parcel delivery": "ParcelDelivery",
		"shipment":        "ParcelDelivery",
		"vehicle":         "Vehicle",
		"biomolecule":     "BioChemEntity",
		"product":         "Product",
		"event":           "Event",
	} {
		got := ResolveTypes(cat, query, 3)
		require.NotEmpty(t, got, "no match for %q", query)
		require.Equal(t, want, got[0].Name, "query %q resolved to %s, want %s", query, got[0].Name, want)
	}
}

// batch21CredentialWords is the closed set of words that make a property name a
// credential capture surface. A catalogue property is not a comment: discovery
// aligns extracted facts against these types, and the loader turns every
// declared property into a field a record may carry, so anything named here
// becomes full-text and vector indexed, returned by entity reads and pulled into
// LLM prompts. The platform has no sensitive-field mechanism yet -- nothing
// marks a field sensitive, keeps it out of extraction, search, embeddings or
// exports, or masks it on read -- so a credential-shaped property cannot be
// shipped at all.
//
// This is an exposure rule, not a fidelity rule. schema.org does define
// accessCode with DeliveryEvent in its domain, and batch 21 shipped it as a
// plain string before review caught it; it was removed because of what a
// catalogue property *does*, not because the vocabulary lacked it.
var batch21CredentialWords = []string{
	"access", "accesscode", "code", "passcode", "pincode",
	"pin", "password", "passphrase", "passwd", "secret",
	"token", "otp", "totp", "cvv", "cvc", "card", "cardnumber",
	"credential", "unlock", "key",
}

// batch21NonCredentialCodeFields is the allowlist of names that contain one of
// the words above without being a credential. The shape is genuinely ambiguous
// -- "postal_code" is an address, "gate_code" is a credential -- and only a
// human can tell the two apart, so an entry here is a conscious edit and the
// guard fails closed without one.
var batch21NonCredentialCodeFields = map[string]bool{
	"postal_code":   true,
	"country_code":  true,
	"currency_code": true,
	"language_code": true,
	"area_code":     true,
	"iso_code":      true,
	"error_code":    true,
}

// batch21PropertyTokens folds a property name into lowercase words, splitting on
// '_', '-', '.' and camelCase, so "accessCode", "access_code" and "gateCode" all
// expose the word "code".
func batch21PropertyTokens(name string) []string {
	runes := []rune(name)
	var tokens []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			tokens = append(tokens, strings.ToLower(cur.String()))
			cur.Reset()
		}
	}
	for i, r := range runes {
		switch {
		case r == '_' || r == '-' || r == '.' || r == ' ':
			flush()
		case unicode.IsUpper(r):
			// Split before a capital that follows a lower-case letter or digit,
			// so "accessCode" splits while an acronym run such as "OTP" stays one
			// token.
			if i > 0 {
				prev := runes[i-1]
				if unicode.IsLower(prev) || unicode.IsDigit(prev) {
					flush()
				}
			}
			cur.WriteRune(r)
		default:
			cur.WriteRune(r)
		}
	}
	flush()
	return tokens
}

// TestBatch21NoCredentialProperties is the guard for the DeliveryEvent
// access_code removal. It walks every property of every batch-21 row, so the
// same shape cannot come back through this batch quietly -- and the next batch
// is expected to carry the same test over its own rows.
//
// DeliveryEvent is pinned separately because it is the row that shipped the
// field: a reader looking for the history finds the assertion here rather than
// having to search the diff.
func TestBatch21NoCredentialProperties(t *testing.T) {
	cat := loadCat(t)
	byName := make(map[string]Type, len(cat.Types))
	for _, ty := range cat.Types {
		byName[ty.Name] = ty
	}

	const why = "a catalogue property is an extraction target, so it becomes " +
		"searchable, embedded and prompt-visible, and the platform has no " +
		"sensitive-field mechanism to exclude it"

	delivery, ok := byName["DeliveryEvent"]
	require.True(t, ok, "missing batch-21 type DeliveryEvent")
	require.NotContains(t, delivery.Properties, "access_code",
		"DeliveryEvent must not declare access_code: %s", why)
	require.Contains(t, delivery.Properties, "delivery_method",
		"DeliveryEvent must keep its non-credential properties")
	require.Contains(t, delivery.Properties, "start_date",
		"DeliveryEvent must keep its non-credential properties")

	words := make(map[string]bool, len(batch21CredentialWords))
	for _, word := range batch21CredentialWords {
		words[word] = true
	}

	for _, name := range batch21Types {
		ty, ok := byName[name]
		require.True(t, ok, "missing batch-21 type %s", name)
		for property := range ty.Properties {
			if batch21NonCredentialCodeFields[property] {
				continue
			}
			for _, token := range batch21PropertyTokens(property) {
				require.False(t, words[token],
					"%s declares credential-shaped property %q (word %q): %s",
					name, property, token, why)
			}
		}
	}
}

// TestBatch21IconsRenderable guards #1353 for the new types.
func TestBatch21IconsRenderable(t *testing.T) {
	cat := loadCat(t)
	byName := make(map[string]Type, len(cat.Types))
	for _, ty := range cat.Types {
		byName[ty.Name] = ty
	}
	for _, name := range batch21Types {
		ty, ok := byName[name]
		require.True(t, ok, "missing batch-21 type %s", name)
		icon, ok := ty.UI["icon"].(string)
		require.True(t, ok, "%s has no ui.icon", name)
		require.True(t, schemaicon.IsRenderable(icon),
			"%s ships unrenderable icon %q", name, icon)
	}
}

// TestBatch21Relationships pins the edges the batch gains through ancestry. No
// relationship is declared by the batch: every pair below is a consequence of the
// new types sitting under Event, Vehicle/Product or BioChemEntity.
//
// Measured on pack 1.13.0 (465 types, 36,155 pre-dedup / 34,755 deduped pairs)
// this batch moves the tip by +1,120 pairs, to 480 types and 37,275 / 35,875:
// organized_by +448 (eight event rows x 56 providers), located_at +328 (eight
// event rows x 41 places), made_by +212 (four Product descendants x 53 makers),
// reviews +32, has_offer and has_certification +16 each, governed_by +12,
// owned_by +9, ticket_for and part_of_event_series +8 each, the seven Product
// edges +4 each (has_brand, for_item, specified_by, made_of, uses_carrier,
// observed_on, failure_mode_of) and insured_by +3. The three BioChemEntity rows
// gain nothing: no declaration has a BioChemEntity endpoint.
func TestBatch21Relationships(t *testing.T) {
	cat := loadCat(t)
	for _, pair := range []struct{ name, source, target string }{
		// organized_by: Event -> Person / Organization.
		{"organized_by", "PublicationEvent", "Organization"},
		{"organized_by", "BroadcastEvent", "Person"},
		{"organized_by", "OnDemandEvent", "Organization"},
		{"organized_by", "ConferenceEvent", "Person"},
		{"organized_by", "DanceEvent", "Organization"},
		{"organized_by", "DeliveryEvent", "Person"},
		{"organized_by", "PerformingArtsEvent", "Organization"},
		{"organized_by", "SaleEvent", "Person"},
		// located_at: Event -> Place.
		{"located_at", "BroadcastEvent", "Place"},
		{"located_at", "SaleEvent", "Place"},
		// ticket_for and part_of_event_series point at Event, so a new event kind
		// is a new target for both.
		{"ticket_for", "Ticket", "SaleEvent"},
		{"part_of_event_series", "DanceEvent", "EventSeries"},
		// The Product branch: made_by, has_offer, has_brand, reviews, governed_by,
		// has_certification, for_item, made_of, uses_carrier, specified_by,
		// observed_on and failure_mode_of all name Product, so every new
		// Vehicle/Product row gains them.
		{"made_by", "BusOrCoach", "Organization"},
		{"made_by", "Motorcycle", "Organization"},
		{"made_by", "SomeProducts", "Organization"},
		{"has_offer", "SomeProducts", "Offer"},
		{"has_offer", "Motorcycle", "Offer"},
		{"has_brand", "BusOrCoach", "Brand"},
		{"reviews", "Review", "SomeProducts"},
		{"reviews", "Review", "MotorizedBicycle"},
		{"governed_by", "SomeProducts", "Legislation"},
		{"has_certification", "Motorcycle", "Certification"},
		{"for_item", "OrderItem", "BusOrCoach"},
		{"made_of", "SomeProducts", "Material"},
		{"uses_carrier", "MotorizedBicycle", "EnergyCarrier"},
		{"specified_by", "SomeProducts", "PropertyValueSpecification"},
		{"observed_on", "Observation", "Motorcycle"},
		{"failure_mode_of", "FailureMode", "BusOrCoach"},
		// owned_by and insured_by name Vehicle, so the three vehicle kinds gain
		// both.
		{"owned_by", "BusOrCoach", "Person"},
		{"insured_by", "Motorcycle", "InsurancePolicy"},
	} {
		require.True(t, hasPair(cat.Relationships, pair.name, pair.source, pair.target),
			"missing relationship %s %s -> %s", pair.name, pair.source, pair.target)
	}

	perSource := func(name string) map[string]int {
		out := map[string]int{}
		for _, r := range cat.Relationships {
			if r.Name == name {
				out[r.SourceType]++
			}
		}
		return out
	}

	events := []string{
		"PublicationEvent", "BroadcastEvent", "OnDemandEvent", "ConferenceEvent",
		"DanceEvent", "DeliveryEvent", "PerformingArtsEvent", "SaleEvent",
	}
	organizedBy := perSource("organized_by")
	locatedAt := perSource("located_at")
	for _, source := range events {
		// 56 = every Person and Organization descendant; 41 = every Place
		// descendant. Floors, not equalities: a later batch that adds a provider
		// or a place raises them by design.
		require.GreaterOrEqual(t, organizedBy[source], 56,
			"organized_by lost %s's provider pairs", source)
		require.GreaterOrEqual(t, locatedAt[source], 41,
			"located_at lost %s's place pairs", source)
	}

	madeBy := perSource("made_by")
	products := []string{"BusOrCoach", "Motorcycle", "MotorizedBicycle", "SomeProducts"}
	for _, source := range products {
		// 53 = every Organization descendant.
		require.GreaterOrEqual(t, madeBy[source], 53,
			"made_by lost %s's maker pairs", source)
	}

	// An event is not a product: the Product edges must not reach the eight event
	// rows, or the anchor has drifted off Event.
	for _, source := range events {
		require.Zero(t, madeBy[source], "%s must not be a made_by source", source)
	}

	// The biomolecules are sources and targets of nothing: no declaration has a
	// BioChemEntity endpoint, and the batch declares no relationship of its own.
	biochem := map[string]bool{"Gene": true, "MolecularEntity": true, "Protein": true}
	for _, r := range cat.Relationships {
		require.False(t, biochem[r.SourceType],
			"%s is a source of %s; no declaration has a BioChemEntity endpoint", r.SourceType, r.Name)
		require.False(t, biochem[r.TargetType],
			"%s is a target of %s; no declaration has a BioChemEntity endpoint", r.TargetType, r.Name)
	}

	t.Logf("catalog total pairs: %d", len(cat.Relationships))
	require.Less(t, len(cat.Relationships), maxAncestryPairs)
}
