package typehygiene

import "testing"

func TestNormalizeKey(t *testing.T) {
	cases := map[string]string{
		"Organization":     "organization",
		"organisation":     "organization",
		"Organisations":    "organization",
		"organizations":    "organization",
		"Location":         "place",
		"Locations":        "place",
		"Place":            "place",
		"places":           "place",
		"Person":           "person",
		"People":           "person",
		"Character":        "character",
		"Characters":       "character",
		"Episode":          "episode",
		"TVEpisode":        "tvepisode",
		"Series":           "series",
		"TelevisionSeries": "televisionseries",
		"Species":          "species",
		"Company":          "company",
		"Companies":        "company",
		"Film":             "film",
		"Films":            "film",
		"Status":           "status",
		"Statuses":         "status",
		"Address":          "address",
		"Addresses":        "address",
		"Meeting Note":     "meetingnote",
	}
	for input, want := range cases {
		if got := NormalizeKey(input); got != want {
			t.Errorf("NormalizeKey(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestResolverPrefersExistingName(t *testing.T) {
	resolver := NewResolver("Organization", "Location")

	if got, ok := resolver.Resolve("Organisation"); !ok || got != "Organization" {
		t.Fatalf("Resolve(Organisation) = %q, %v; want Organization, true", got, ok)
	}
	if got, ok := resolver.Resolve("Organizations"); !ok || got != "Organization" {
		t.Fatalf("Resolve(Organizations) = %q, %v; want Organization, true", got, ok)
	}
	if got, ok := resolver.Resolve("Place"); !ok || got != "Location" {
		t.Fatalf("Resolve(Place) = %q, %v; want Location, true", got, ok)
	}
	if _, ok := resolver.Resolve("Gadget"); ok {
		t.Fatal("Gadget must not resolve against existing names")
	}
}

func TestResolverResolveOrAddKeepsFirstSpelling(t *testing.T) {
	resolver := NewResolver()
	first := resolver.ResolveOrAdd("Projects")
	if first != "Project" {
		t.Fatalf("first new name = %q, want Project", first)
	}
	if second := resolver.ResolveOrAdd("project"); second != "Project" {
		t.Fatalf("case variant = %q, want Project", second)
	}
}

func TestDisplaySingular(t *testing.T) {
	cases := map[string]string{
		"Organizations": "Organization",
		"people":        "person",
		"Meeting Notes": "Meeting Note",
		"Movie":         "Movie",
		"Films":         "Film",
		"Organization":  "Organization",
	}
	for input, want := range cases {
		if got := DisplaySingular(input); got != want {
			t.Errorf("DisplaySingular(%q) = %q, want %q", input, got, want)
		}
	}
}

// TestResolveOrAddSingularizesANewName pins the other half of DisplaySingular
// (typehygiene.go:75): the resolver's new-name path (ResolveOrAdd at :143) turns
// a plural that matches nothing already registered into its singular display
// form, so the singular and the plural in one batch converge on one type instead
// of adding two. The case only exercises the new-name branch — the resolver has
// nothing to match against — which is why ResolveOrAdd has to singularize at all.
func TestResolveOrAddSingularizesANewName(t *testing.T) {
	resolver := NewResolver()

	if got := resolver.ResolveOrAdd("Films"); got != "Film" {
		t.Fatalf("a new plural name = %q, want Film", got)
	}
	if got := resolver.ResolveOrAdd("film"); got != "Film" {
		t.Fatalf("the singular arriving second = %q, want the registered Film", got)
	}
	if got := resolver.ResolveOrAdd("Films"); got != "Film" {
		t.Fatalf("the plural arriving again = %q, want Film", got)
	}
}
