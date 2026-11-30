package catalog

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/apps/server/pkg/sdk/schemaicon"
)

// batch12Types is the batch-12 expansion: the reservation family schema.org hangs
// off Intangible, the trip subtypes plus the tourist itinerary, and the two
// transport-side types (a taxi service and a tracked parcel delivery).
var batch12Types = []string{
	"Reservation", "ReservationPackage",
	"FlightReservation", "LodgingReservation", "RentalCarReservation",
	"TaxiReservation", "TrainReservation", "BusReservation", "BoatReservation",
	"EventReservation", "FoodEstablishmentReservation",
	"TouristTrip", "BoatTrip", "BusTrip", "TrainTrip",
	"TaxiService", "ParcelDelivery",
}

// batch12Parents pins each new type's anchor. Intangible and Service already
// exist, so the batch adds no root; Trip stays where batch 4 put it.
var batch12Parents = map[string]string{
	"Reservation":                  "Intangible",
	"ReservationPackage":           "Reservation",
	"FlightReservation":            "Reservation",
	"LodgingReservation":           "Reservation",
	"RentalCarReservation":         "Reservation",
	"TaxiReservation":              "Reservation",
	"TrainReservation":             "Reservation",
	"BusReservation":               "Reservation",
	"BoatReservation":              "Reservation",
	"EventReservation":             "Reservation",
	"FoodEstablishmentReservation": "Reservation",
	"TouristTrip":                  "Trip",
	"BoatTrip":                     "Trip",
	"BusTrip":                      "Trip",
	"TrainTrip":                    "Trip",
	"TaxiService":                  "Service",
	"ParcelDelivery":               "Intangible",
}

// TestBatch12TypesAndFacets holds every new type to the browse shape the UI reads
// (icon, colour, category, aliases, one-sentence description, identifier
// property) and pins the two browse facets the batch spreads across.
func TestBatch12TypesAndFacets(t *testing.T) {
	cat := loadCat(t)
	require.Len(t, batch12Types, 17)

	names := make(map[string]bool, len(cat.Types))
	for _, ty := range cat.Types {
		names[ty.Name] = true
	}
	for name, wantParent := range batch12Parents {
		require.True(t, hasType(cat.Types, name), "missing batch-12 type %s", name)
		require.True(t, names[wantParent], "type %s has unresolved parent %s", name, wantParent)
	}

	byName := make(map[string]Type, len(batch12Types))
	for _, ty := range cat.Types {
		byName[ty.Name] = ty
	}

	travel, transport := 0, 0
	for _, name := range batch12Types {
		ty, ok := byName[name]
		require.True(t, ok, "missing batch-12 type %s", name)

		require.Equal(t, batch12Parents[name], ty.Parent, "%s parent", name)
		require.NotEmpty(t, ty.Label, "%s has no label", name)

		// Discovery reads the description as prose, so it is one sentence.
		require.True(t, strings.HasSuffix(ty.Description, "."),
			"%s description must end in '.': %q", name, ty.Description)
		require.NotContains(t, ty.Description, ". ",
			"%s description must be one sentence: %q", name, ty.Description)

		// Aliases are the words a document uses; 0-2 keeps them meaningful.
		require.NotEmpty(t, ty.Labels, "%s has no aliases", name)
		require.LessOrEqual(t, len(ty.Labels), 2, "%s has too many aliases", name)
		for _, alias := range ty.Labels {
			require.Equal(t, strings.ToLower(alias), alias,
				"%s alias %q must be lowercase", name, alias)
			require.False(t, names[alias],
				"%s alias %q is also a type name; that word needs a migration", name, alias)
		}

		icon, _ := ty.UI["icon"].(string)
		require.NotEmpty(t, icon, "%s has no ui.icon", name)
		color, _ := ty.UI["color"].(string)
		require.True(t, IsTypePaletteColor(color),
			"%s ships colour %q outside TypePalette", name, color)

		// No property inheritance: every type repeats its own fields.
		require.NotEmpty(t, ty.Properties, "%s has no properties", name)
		require.LessOrEqual(t, len(ty.Properties), 3, "%s has more than three properties", name)
		require.Contains(t, ty.Properties, "name", "%s must declare the name property", name)
		require.Equal(t, []string{"name"}, ty.Required, "%s must require exactly name", name)

		switch ty.Category {
		case "travel":
			travel++
		case "transport":
			transport++
		default:
			t.Fatalf("%s has unexpected category %q", name, ty.Category)
		}
	}
	// The browse facet, not the file name: the reservation and trip rows are
	// travel, the taxi service and the parcel delivery are transport.
	require.Equal(t, 15, travel)
	require.Equal(t, 2, transport)

	got := List(cat, ListFilter{Limit: maxListLimit})
	facets := make(map[string]int, len(got.Categories))
	for _, c := range got.Categories {
		facets[c.Key] = c.Count
	}
	require.GreaterOrEqual(t, facets["travel"], travel, "travel facet")
	require.GreaterOrEqual(t, facets["transport"], transport, "transport facet")
}

// TestBatch12ProjectionChains pins the hops the new anchors add, so projecting a
// leaf carries every intermediate ancestor up to Thing.
func TestBatch12ProjectionChains(t *testing.T) {
	cat := loadCat(t)
	cases := map[string][]string{
		"Reservation":                  {"Intangible", "Thing"},
		"ReservationPackage":           {"Reservation", "Intangible", "Thing"},
		"FlightReservation":            {"Reservation", "Intangible", "Thing"},
		"LodgingReservation":           {"Reservation", "Intangible", "Thing"},
		"RentalCarReservation":         {"Reservation", "Intangible", "Thing"},
		"TaxiReservation":              {"Reservation", "Intangible", "Thing"},
		"TrainReservation":             {"Reservation", "Intangible", "Thing"},
		"BusReservation":               {"Reservation", "Intangible", "Thing"},
		"BoatReservation":              {"Reservation", "Intangible", "Thing"},
		"EventReservation":             {"Reservation", "Intangible", "Thing"},
		"FoodEstablishmentReservation": {"Reservation", "Intangible", "Thing"},
		"TouristTrip":                  {"Trip", "Thing"},
		"BoatTrip":                     {"Trip", "Thing"},
		"BusTrip":                      {"Trip", "Thing"},
		"TrainTrip":                    {"Trip", "Thing"},
		"TaxiService":                  {"Service", "Thing"},
		"ParcelDelivery":               {"Intangible", "Thing"},
	}
	for name, wantAncestors := range cases {
		d, ok := Detail(cat, name)
		require.True(t, ok, "detail of %s", name)
		require.Equal(t, wantAncestors, d.Ancestors, "ancestors of %s", name)
	}
}

// TestBatch12TripStaysRootAnchored pins the inherited deviation: batch 4 anchored
// Trip at Thing because the catalogue had no Intangible, and batch 12 must not
// re-parent it now that Intangible exists — that would move the projection of
// every installed trip.
func TestBatch12TripStaysRootAnchored(t *testing.T) {
	cat := loadCat(t)
	d, ok := Detail(cat, "Trip")
	require.True(t, ok)
	require.Equal(t, "Thing", d.Type.Parent)
	require.Equal(t, []string{"Thing"}, d.Ancestors)

	for _, name := range []string{"TouristTrip", "BoatTrip", "BusTrip", "TrainTrip"} {
		child, ok := Detail(cat, name)
		require.True(t, ok, "detail of %s", name)
		require.Equal(t, "Trip", child.Type.Parent, "%s must stay under Trip", name)
	}
}

// TestBatch12AliasesResolve pins every alias the batch introduces, and asserts the
// batch needed no migration: none of these words was owned by an existing type,
// so the shadowed-field allowlist must stay unchanged.
func TestBatch12AliasesResolve(t *testing.T) {
	cat := loadCat(t)

	// No existing type (outside the batch) claims any batch alias. If this fails,
	// the alias must be migrated (remove from the old owner, pin both directions)
	// rather than left shadowed.
	inBatch := make(map[string]bool, len(batch12Types))
	for _, name := range batch12Types {
		inBatch[name] = true
	}
	existing := make(map[string]string)
	for _, ty := range cat.Types {
		if inBatch[ty.Name] {
			continue
		}
		for _, alias := range ty.Labels {
			existing[alias] = ty.Name
		}
	}

	cases := make(map[string]string, len(batch12Types)*2)
	for _, name := range batch12Types {
		d, ok := Detail(cat, name)
		require.True(t, ok, "detail of %s", name)
		for _, alias := range d.Type.Labels {
			owner, taken := existing[alias]
			require.False(t, taken,
				"batch-12 alias %q on %s is already owned by %s; migrate it instead",
				alias, name, owner)
			cases[alias] = name
		}
	}
	require.NotEmpty(t, cases)

	for q, want := range cases {
		got := ResolveTypes(cat, q, 5)
		require.NotEmpty(t, got, "no match for %q", q)
		require.Equal(t, want, got[0].Name, "query %q resolved to %s, want %s", q, got[0].Name, want)
	}

	// The generic words stay with the general types: "reservation" is new to the
	// catalogue, while "trip" and "service" keep their batch-4 owners, and the
	// lodging word stays on Accommodation rather than the lodging reservation.
	for q, want := range map[string]string{
		"reservation": "Reservation",
		"booking":     "Reservation",
		"trip":        "Trip",
		"service":     "Service",
		"lodging":     "Accommodation",
	} {
		got := ResolveTypes(cat, q, 5)
		require.NotEmpty(t, got, "no match for %q", q)
		require.Equal(t, want, got[0].Name, "query %q resolved to %s, want %s", q, got[0].Name, want)
	}

	admin, ok := Detail(cat, "Accommodation")
	require.True(t, ok)
	require.NotContains(t, admin.Type.Labels, "hotel booking",
		"the hotel booking alias belongs to LodgingReservation")
}

// TestBatch12IconsRenderable guards #1353 for the new types: an icon outside the
// closed UI sets renders as a generic box with no error.
func TestBatch12IconsRenderable(t *testing.T) {
	cat := loadCat(t)
	byName := make(map[string]Type, len(cat.Types))
	for _, ty := range cat.Types {
		byName[ty.Name] = ty
	}
	for _, name := range batch12Types {
		ty, ok := byName[name]
		require.True(t, ok, "missing batch-12 type %s", name)
		icon, ok := ty.UI["icon"].(string)
		require.True(t, ok, "%s has no ui.icon", name)
		require.True(t, schemaicon.IsRenderable(icon),
			"%s ships unrenderable icon %q", name, icon)
	}

	// The family matters: there is no Tabler boat or train in the curated set, so
	// the mode reservations use the calendar family for the booking itself.
	for _, icon := range []string{"tabler--receipt", "tabler--bed", "tabler--plane", "tabler--car", "tabler--chef-hat", "tabler--box"} {
		require.True(t, schemaicon.IsRenderable(icon), "icon %q", icon)
	}
}

// TestBatch12Relationships pins the edges the batch gains through ancestry: the
// trip subtypes inherit the place endpoints declared on Trip, the taxi service
// inherits Service's provider endpoint, and the reservation family — which has no
// declared edge — stays unconnected rather than borrowing a neighbour's.
func TestBatch12Relationships(t *testing.T) {
	cat := loadCat(t)
	for _, pair := range []struct{ name, source, target string }{
		{"trip_origin", "TouristTrip", "Place"},
		{"trip_destination", "TouristTrip", "Place"},
		{"trip_origin", "BoatTrip", "Place"},
		{"trip_destination", "BoatTrip", "Place"},
		{"trip_origin", "BusTrip", "Place"},
		{"trip_destination", "BusTrip", "Place"},
		{"trip_origin", "TrainTrip", "Place"},
		{"trip_destination", "TrainTrip", "Place"},
		{"provided_by", "TaxiService", "Person"},
		{"provided_by", "TaxiService", "Organization"},
	} {
		require.True(t, hasPair(cat.Relationships, pair.name, pair.source, pair.target),
			"missing relationship %s %s -> %s", pair.name, pair.source, pair.target)
	}

	// A subtype inherits from its own chain only. Reservations sit under
	// Intangible, which declares no edge, and neither does Reservation.
	reservationSources := 0
	for _, r := range cat.Relationships {
		switch r.SourceType {
		case "Reservation", "ReservationPackage", "FlightReservation",
			"LodgingReservation", "RentalCarReservation", "TaxiReservation",
			"TrainReservation", "BusReservation", "BoatReservation",
			"EventReservation", "FoodEstablishmentReservation":
			reservationSources++
		}
	}
	require.Zero(t, reservationSources,
		"the reservation family declares no edge; an edge here means an ancestor gained one")

	for _, edge := range []struct{ name, source, target string }{
		{"authored_by", "FlightReservation", "Person"},
		{"content_location", "LodgingReservation", "Place"},
		{"made_by", "TaxiService", "Organization"},
		{"has_offer", "TaxiService", "Offer"},
		{"contained_in_place", "ParcelDelivery", "Place"},
		{"located_at", "TouristTrip", "Place"},
	} {
		require.False(t, hasPair(cat.Relationships, edge.name, edge.source, edge.target),
			"%s must not inherit the %s edge", edge.source, edge.name)
	}
}
