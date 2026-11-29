package catalog

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/apps/server/pkg/sdk/schemaicon"
)

// batch5Types is the batch-5 expansion: event subtypes, commerce and payment
// kinds, financial products, menus and the remaining lodging kinds.
var batch5Types = []string{
	"Festival", "SportsEvent", "SocialEvent", "ScreeningEvent", "TheaterEvent",
	"ComedyEvent", "ExhibitionEvent", "Hackathon", "FoodEvent", "LiteraryEvent",
	"VisualArtsEvent", "ChildrensEvent",
	"ProductModel", "IndividualProduct", "ProductGroup", "AggregateOffer", "Ticket",
	"FinancialProduct", "LoanOrCredit", "InvestmentFund", "PaymentCard", "BankAccount",
	"Grant", "FundingRound",
	"Menu", "MenuSection",
	"BedAndBreakfast", "Hostel", "Motel", "Resort", "Campground",
}

func TestBatch5TypesAndFacets(t *testing.T) {
	cat := loadCat(t)
	require.Len(t, batch5Types, 31)
	for _, want := range batch5Types {
		require.True(t, hasType(cat.Types, want), "missing batch-5 type %s", want)
	}

	names := map[string]bool{}
	for _, ty := range cat.Types {
		names[ty.Name] = true
	}
	for _, ty := range cat.Types {
		if ty.Parent != "" {
			require.True(t, names[ty.Parent], "type %s has unresolved parent %s", ty.Name, ty.Parent)
		}
	}

	// Every new type carries the full browse shape: a one-sentence description,
	// aliases, a color and the properties it needs. No property inheritance
	// means a subtype repeats what it relies on, so properties must be non-empty.
	for _, name := range batch5Types {
		d, ok := Detail(cat, name)
		require.True(t, ok, "detail of %s", name)
		ty := d.Type
		require.NotEmpty(t, ty.Label, "%s must declare a label", name)
		desc := strings.TrimSpace(ty.Description)
		require.True(t, strings.HasSuffix(desc, "."), "%s description must end in a period", name)
		require.NotContains(t, strings.TrimSuffix(desc, "."), ". ",
			"%s description must be a single sentence, not a run of them", name)
		require.NotEmpty(t, ty.Labels, "%s must declare labels", name)
		require.NotEmpty(t, ty.Category, "%s must declare a category", name)
		require.NotEmpty(t, ty.Properties, "%s must declare its own properties", name)
		require.NotEmpty(t, ty.Required, "%s must require an identifying property", name)
		require.NotEmpty(t, ty.UI["color"], "%s must declare a ui.color", name)
	}

	got := List(cat, ListFilter{Limit: maxListLimit})
	cats := map[string]bool{}
	for _, c := range got.Categories {
		cats[c.Key] = true
	}
	for _, want := range []string{"event", "commerce", "finance", "food", "travel"} {
		require.True(t, cats[want], "missing category facet %s", want)
	}
}

// TestBatch5ProjectionChains pins the ancestry of the types whose parent chain
// is new, so a projection of the leaf carries every intermediate ancestor up to
// Thing. Festival and Hackathon cover the single Event hop the catalog-event-types
// delta spec requires.
func TestBatch5ProjectionChains(t *testing.T) {
	cat := loadCat(t)
	cases := map[string][]string{
		"LoanOrCredit": {"FinancialProduct", "Service", "Thing"},
		"MenuSection":  {"CreativeWork", "Thing"},
		"Hostel":       {"Accommodation", "Place", "Thing"},
		"Festival":     {"Event", "Thing"},
		"Hackathon":    {"Event", "Thing"},
	}
	for name, wantAncestors := range cases {
		d, ok := Detail(cat, name)
		require.True(t, ok, "detail of %s", name)
		require.Equal(t, wantAncestors, d.Ancestors, "ancestors of %s", name)
	}
}

// TestBatch5MenuOwnsMenu pins that the new Menu type wins the bare "menu" query
// and that the long-standing MenuItem stays reachable through its own alias.
// Since #1390 the win is on merit — an exact type name outranks a partial match
// that saturates the score cap — not on the alphabetical tie-break it used to
// depend on.
func TestBatch5MenuOwnsMenu(t *testing.T) {
	cat := loadCat(t)
	got := ResolveTypes(cat, "menu", 5)
	require.NotEmpty(t, got)
	require.Equal(t, "Menu", got[0].Name)

	d, ok := Detail(cat, "MenuItem")
	require.True(t, ok)
	require.Contains(t, d.Type.Labels, "menu_item")

	got = ResolveTypes(cat, "menu_item", 5)
	require.NotEmpty(t, got)
	require.Equal(t, "MenuItem", got[0].Name)
}

// TestBatch5IconsRenderable is the #1353 guard: every shipped type icon must be
// in the shared renderable set, or the UI silently draws a generic box. Six
// types shipped unrenderable icons before that fix.
func TestBatch5IconsRenderable(t *testing.T) {
	cat := loadCat(t)
	for _, name := range batch5Types {
		d, ok := Detail(cat, name)
		require.True(t, ok, "detail of %s", name)
		icon, ok := d.Type.UI["icon"].(string)
		require.True(t, ok, "%s must declare a ui.icon", name)
		require.True(t, schemaicon.IsRenderable(icon), "%s icon %q is not renderable by the UI", name, icon)
	}
}

func TestBatch5Relationships(t *testing.T) {
	cat := loadCat(t)
	pairs := [][3]string{
		{"has_menu", "Restaurant", "Menu"},
		{"menu_section", "Menu", "MenuSection"},
		{"ticket_for", "Ticket", "Event"},
		{"ticket_for", "Ticket", "MusicEvent"}, // Event edge expands to its subtypes
		{"funding_round_of", "FundingRound", "Organization"},
		{"funding_round_of", "FundingRound", "Project"},
		{"grant_to", "Grant", "Organization"},
		{"grant_to", "Grant", "Person"},
	}
	for _, p := range pairs {
		require.True(t, hasPair(cat.Relationships, p[0], p[1], p[2]), "missing batch-5 relationship %v", p)
	}
}
