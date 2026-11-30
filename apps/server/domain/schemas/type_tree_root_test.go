package schemas

// The reserved root's declaration is merged into a compiled type's effective set
// from the shipped catalogue (type_tree_root.go). #1515 stopped the catalogue
// install declaring the root, which is right — the root is implicit and has no
// row — but a compiled type's resolved set is built from the pack's declarations
// alone, so every catalogue type resolved as if the root declared nothing while
// Parent and Ancestors still named it.

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/emergent-company/emergent.memory/domain/catalog"
)

// compiledCatalogueTypes builds the compiled-type fixture a catalogue install
// produces: the projection's types minus the reserved root (#1515), in the shape
// the pack stores them.
func compiledCatalogueTypes(t *testing.T, requested ...string) []ObjectTypeSchema {
	t.Helper()
	cat, err := catalog.Load()
	if err != nil {
		t.Fatalf("catalog.Load: %v", err)
	}
	projection := catalog.Project(cat, requested)
	out := make([]ObjectTypeSchema, 0, len(projection.Types))
	for _, tp := range projection.Types {
		if tp.Name == RootTypeName {
			continue
		}
		var props json.RawMessage
		if len(tp.Properties) > 0 {
			raw, err := json.Marshal(tp.Properties)
			if err != nil {
				t.Fatalf("marshal %s properties: %v", tp.Name, err)
			}
			props = raw
		}
		out = append(out, ObjectTypeSchema{
			Name:       tp.Name,
			Parent:     tp.Parent,
			Properties: props,
			Required:   tp.Required,
		})
	}
	return out
}

// resolveCompiled applies the compiled path's inheritance merge and returns the
// types keyed by name.
func resolveCompiled(t *testing.T, types []ObjectTypeSchema) map[string]ObjectTypeSchema {
	t.Helper()
	if err := applyTypeInheritance(mustResolver(t, compileTypeNodes(types)...), types); err != nil {
		t.Fatalf("applyTypeInheritance: %v", err)
	}
	byName := make(map[string]ObjectTypeSchema, len(types))
	for _, tp := range types {
		byName[tp.Name] = tp
	}
	return byName
}

// resolvedPropertyNames decodes a compiled type's resolved property keys.
func resolvedPropertyNames(t *testing.T, tp ObjectTypeSchema) []string {
	t.Helper()
	props := parsePropertyMap(tp.ResolvedProperties)
	names := make([]string, 0, len(props))
	for name := range props {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// TestCompiledCatalogueTypeInheritsRootProperties is the regression: an install
// of Movie compiled the projection without the root, and Movie lost the
// properties Thing declares.
func TestCompiledCatalogueTypeInheritsRootProperties(t *testing.T) {
	byName := resolveCompiled(t, compiledCatalogueTypes(t, "Movie"))

	if _, hasRoot := byName[RootTypeName]; hasRoot {
		t.Fatalf("the reserved root must stay out of the compiled types")
	}
	for _, name := range []string{"Movie", "CreativeWork"} {
		tp, ok := byName[name]
		if !ok {
			t.Fatalf("%s missing from the compiled set", name)
		}
		if want := []string{"CreativeWork", RootTypeName}; name == "Movie" && !slices.Equal(tp.Ancestors, want) {
			t.Fatalf("Movie ancestors = %v, want %v", tp.Ancestors, want)
		}
		got := resolvedPropertyNames(t, tp)
		for _, inherited := range []string{"name", "description", "url", "same_as", "identifier"} {
			if !slices.Contains(got, inherited) {
				t.Errorf("%s resolved properties = %v, missing the root's %q", name, got, inherited)
			}
		}
	}
}

// TestCompiledCatalogueTypeInheritsRootRequired covers the required half: the
// eleven types that lost a required `name` (Offer among them) resolved their
// required set without it.
func TestCompiledCatalogueTypeInheritsRootRequired(t *testing.T) {
	byName := resolveCompiled(t, compiledCatalogueTypes(t, "Offer"))
	offer, ok := byName["Offer"]
	if !ok {
		t.Fatal("Offer missing from the compiled set")
	}
	if !slices.Contains(offer.ResolvedRequired, "name") {
		t.Fatalf("Offer resolved required = %v, want it to contain the root's %q",
			offer.ResolvedRequired, "name")
	}
	// The type's own declarations stay first; the root is the farthest ancestor.
	if len(offer.ResolvedRequired) == 0 || offer.ResolvedRequired[0] != "price" {
		t.Fatalf("Offer resolved required = %v, want its own %q first", offer.ResolvedRequired, "price")
	}
}

// TestCompiledTypeOwnDeclarationWinsOverRoot pins the precedence: the merge is
// additive and child-first, so a type that declares its own `name` keeps its
// declaration and gets no duplicate.
func TestCompiledTypeOwnDeclarationWinsOverRoot(t *testing.T) {
	byName := resolveCompiled(t, compiledCatalogueTypes(t, "Person"))
	person, ok := byName["Person"]
	if !ok {
		t.Fatal("Person missing from the compiled set")
	}
	own := parsePropertyMap(person.Properties)
	props := parsePropertyMap(person.ResolvedProperties)
	var name map[string]any
	if err := json.Unmarshal(props["name"], &name); err != nil {
		t.Fatalf("decode resolved name: %v", err)
	}
	if name["description"] != "The person's full name." {
		t.Fatalf("resolved name = %v, want Person's own declaration to win over the root's", name)
	}
	// The resolved set is exactly the union: every own key, plus each of the
	// root's declarations the type does not make itself.
	root, ok := shippedCatalogueRoot()
	if !ok {
		t.Fatal("the shipped catalogue's root declaration must load")
	}
	want := make([]string, 0, len(own)+len(root.node.Properties))
	for key := range own {
		want = append(want, key)
	}
	for key := range root.node.Properties {
		if _, declared := own[key]; !declared {
			want = append(want, key)
		}
	}
	slices.Sort(want)
	if got := resolvedPropertyNames(t, person); !slices.Equal(got, want) {
		t.Fatalf("resolved properties = %v, want %v", got, want)
	}
	if !slices.Contains(person.ResolvedRequired, "name") {
		t.Fatalf("Person resolved required = %v, want its own required plus the root's name",
			person.ResolvedRequired)
	}
}

// TestCompiledTypeOutsideCatalogueTreeInheritsNothing guards the scope: a
// project's own types are adopted by the reserved root by name, but the root's
// catalogue declarations were never theirs, and the fix must not add them.
func TestCompiledTypeOutsideCatalogueTreeInheritsNothing(t *testing.T) {
	types := []ObjectTypeSchema{
		{Name: "Widget", Properties: json.RawMessage(`{"serial":{"type":"string"}}`)},
		{Name: "Gadget", Parent: "Widget", Properties: json.RawMessage(`{"firmware":{"type":"string"}}`)},
	}
	byName := resolveCompiled(t, types)

	widget := byName["Widget"]
	if !slices.Equal(widget.Ancestors, []string{RootTypeName}) {
		t.Fatalf("Widget ancestors = %v, want the reserved root as its terminal ancestor", widget.Ancestors)
	}
	if got, want := resolvedPropertyNames(t, widget), []string{"serial"}; !slices.Equal(got, want) {
		t.Fatalf("Widget resolved properties = %v, want only its own %v", got, want)
	}
	if len(widget.ResolvedRequired) != 0 {
		t.Fatalf("Widget resolved required = %v, want none", widget.ResolvedRequired)
	}
	if got, want := resolvedPropertyNames(t, byName["Gadget"]), []string{"firmware", "serial"}; !slices.Equal(got, want) {
		t.Fatalf("Gadget resolved properties = %v, want %v", got, want)
	}
	if len(byName["Gadget"].ResolvedRequired) != 0 {
		t.Fatalf("Gadget resolved required = %v, want none", byName["Gadget"].ResolvedRequired)
	}
}

// TestCompiledTypeNamedACatalogueTypeInheritsRoot covers the positive half of the
// scope rule, which is the catalogue's spellings rather than provenance: a type
// whose own name the catalogue defines belongs to the catalogue's tree even when
// no catalogue pack is in the set. A project type named `Movie`, with no pack
// installed, therefore inherits the root's declaration exactly as an installed
// Movie does.
//
// The negative half is the sibling below (a project-only name inherits nothing),
// and the two together pin the gate: granting on ancestry alone adds the root to
// the sibling's Widget, and granting only through a catalogue ancestor drops it
// from this Movie.
func TestCompiledTypeNamedACatalogueTypeInheritsRoot(t *testing.T) {
	byName := resolveCompiled(t, []ObjectTypeSchema{
		{Name: "Movie", Properties: json.RawMessage(`{"runtime":{"type":"integer"}}`)},
	})
	movie := byName["Movie"]
	if !slices.Equal(movie.Ancestors, []string{RootTypeName}) {
		t.Fatalf("Movie ancestors = %v, want the reserved root as its terminal ancestor", movie.Ancestors)
	}
	want := []string{"description", "identifier", "name", "runtime", "same_as", "url"}
	if got := resolvedPropertyNames(t, movie); !slices.Equal(got, want) {
		t.Fatalf("Movie resolved properties = %v, want its own runtime plus the root's %v", got, want)
	}
	if got, wantRequired := movie.ResolvedRequired, []string{"name"}; !slices.Equal(got, wantRequired) {
		t.Fatalf("Movie resolved required = %v, want the root's %v", got, wantRequired)
	}
}

// TestCompiledTypeNamedACatalogueTypeStoppingBelowRootInheritsNothing is the
// third cell of the scope rule: a catalogue spelling is not enough on its own.
// The chain must also end at the reserved root, so a `Movie` under a parent the
// set does not define inherits nothing even though the catalogue defines the
// name. The same decision applies under a catalogue spelling with no catalogue
// in the set — the chain stops at the undefined parent and never reaches the
// root — which is the shape the earlier sentence missed: own name catalogue and
// no inheritance at once.
func TestCompiledTypeNamedACatalogueTypeStoppingBelowRootInheritsNothing(t *testing.T) {
	own := json.RawMessage(`{"runtime":{"type":"integer"}}`)
	for _, tc := range []struct {
		label string
		tp    ObjectTypeSchema
	}{
		{"under an undefined parent", resolveCompiled(t, []ObjectTypeSchema{
			{Name: "Movie", Parent: "Foo", Properties: own},
		})["Movie"]},
		{"under an uninstalled catalogue parent", resolveCompiled(t, []ObjectTypeSchema{
			{Name: "Movie", Parent: "CreativeWork", Properties: own},
		})["Movie"]},
	} {
		label, tp := tc.label, tc.tp
		if got := tp.Ancestors; len(got) == 0 || got[len(got)-1] == RootTypeName {
			t.Errorf("%s: Movie ancestors = %v, want a chain that stops below the root", label, got)
		}
		if got, want := resolvedPropertyNames(t, tp), []string{"runtime"}; !slices.Equal(got, want) {
			t.Errorf("%s: Movie resolved properties = %v, want only its own %v", label, got, want)
		}
		if len(tp.ResolvedRequired) != 0 {
			t.Errorf("%s: Movie resolved required = %v, want none", label, tp.ResolvedRequired)
		}
	}
}

// TestCompiledTypeProjectOnlyNameInheritsNothingEitherWay is the negative half of
// the scope rule: a name the catalogue does not define, whose chain passes through
// no catalogue type, inherits none of the root's catalogue declarations — whether
// it is adopted by the root or names the root as its parent. Both resolve exactly
// as an unparented project type did before #1515.
func TestCompiledTypeProjectOnlyNameInheritsNothingEitherWay(t *testing.T) {
	own := json.RawMessage(`{"serial":{"type":"string"}}`)
	unparented := resolveCompiled(t, []ObjectTypeSchema{{Name: "Widget", Properties: own}})
	parented := resolveCompiled(t, []ObjectTypeSchema{
		{Name: "Widget", Parent: RootTypeName, Properties: own},
	})

	for _, tc := range []struct {
		label string
		tp    ObjectTypeSchema
	}{
		{"adopted by the root", unparented["Widget"]},
		{"parenting the root", parented["Widget"]},
	} {
		label, tp := tc.label, tc.tp
		if !slices.Equal(tp.Ancestors, []string{RootTypeName}) {
			t.Errorf("%s: Widget ancestors = %v, want the reserved root as its terminal ancestor", label, tp.Ancestors)
		}
		if got, want := resolvedPropertyNames(t, tp), []string{"serial"}; !slices.Equal(got, want) {
			t.Errorf("%s: Widget resolved properties = %v, want only its own %v", label, got, want)
		}
		if len(tp.ResolvedRequired) != 0 {
			t.Errorf("%s: Widget resolved required = %v, want none", label, tp.ResolvedRequired)
		}
	}

	// The only difference the declared parent makes is the parent it reports.
	if got := unparented["Widget"].Parent; got != "" {
		t.Fatalf("unparented Widget parent = %q, want empty", got)
	}
	if got := parented["Widget"].Parent; got != RootTypeName {
		t.Fatalf("parented Widget parent = %q, want %q", got, RootTypeName)
	}
}

// TestCompiledTypeUnderCatalogueAnchorInheritsRoot covers the intended chain: a
// project type under a catalogue type resolves consistently with that ancestor.
// With the catalogue compiled, Widget's chain runs through CreativeWork and the
// root's declaration is merged; the same declaration with no catalogue in the set
// ends at the undefined CreativeWork, which contributes nothing and does not reach
// the root, so nothing is merged there either.
func TestCompiledTypeUnderCatalogueAnchorInheritsRoot(t *testing.T) {
	withCatalogue := resolveCompiled(t, append(compiledCatalogueTypes(t, "Movie"),
		ObjectTypeSchema{Name: "Widget", Parent: "CreativeWork"}))
	widget := withCatalogue["Widget"]
	if want := []string{"CreativeWork", RootTypeName}; !slices.Equal(widget.Ancestors, want) {
		t.Fatalf("Widget ancestors = %v, want %v", widget.Ancestors, want)
	}
	got := resolvedPropertyNames(t, widget)
	for _, inherited := range []string{"name", "description", "url", "same_as", "identifier"} {
		if !slices.Contains(got, inherited) {
			t.Errorf("Widget resolved properties = %v, missing the root's %q through CreativeWork", got, inherited)
		}
	}
	if !slices.Contains(widget.ResolvedRequired, "name") {
		t.Errorf("Widget resolved required = %v, want the root's %q", widget.ResolvedRequired, "name")
	}

	alone := resolveCompiled(t, []ObjectTypeSchema{
		{Name: "Widget", Parent: "CreativeWork", Properties: json.RawMessage(`{"serial":{"type":"string"}}`)},
	})["Widget"]
	if !slices.Equal(alone.Ancestors, []string{"CreativeWork"}) {
		t.Fatalf("Widget ancestors without the catalogue = %v, want the undefined [CreativeWork]", alone.Ancestors)
	}
	if propertyNames, want := resolvedPropertyNames(t, alone), []string{"serial"}; !slices.Equal(propertyNames, want) {
		t.Fatalf("Widget resolved properties without the catalogue = %v, want only its own %v", propertyNames, want)
	}
	if len(alone.ResolvedRequired) != 0 {
		t.Fatalf("Widget resolved required without the catalogue = %v, want none", alone.ResolvedRequired)
	}
}

// TestCompiledTypeDescendingThroughCatalogueInheritsRoot covers the anchor rule
// on the other side: a project type that descends through a catalogue type
// resolves consistently with that ancestor.
func TestCompiledTypeDescendingThroughCatalogueInheritsRoot(t *testing.T) {
	types := append(compiledCatalogueTypes(t, "Movie"),
		ObjectTypeSchema{Name: "Screening", Parent: "Movie"})
	byName := resolveCompiled(t, types)

	screening := byName["Screening"]
	if _, hasRoot := byName[RootTypeName]; hasRoot {
		t.Fatal("the reserved root must stay out of the compiled types")
	}
	if got := resolvedPropertyNames(t, screening); !slices.Contains(got, "identifier") {
		t.Fatalf("Screening resolved properties = %v, want the root's identifier through Movie", got)
	}
}

// TestCompiledTypeWithUndefinedAncestorInheritsNothing keeps the merge consistent
// with the ancestry the response reports: a chain that ends at a parent the set
// does not define reports no root, so it inherits nothing.
func TestCompiledTypeWithUndefinedAncestorInheritsNothing(t *testing.T) {
	byName := resolveCompiled(t, []ObjectTypeSchema{
		{Name: "Screening", Parent: "Movie", Properties: json.RawMessage(`{"venue":{"type":"string"}}`)},
	})
	screening := byName["Screening"]
	if !slices.Equal(screening.Ancestors, []string{"Movie"}) {
		t.Fatalf("Screening ancestors = %v, want [Movie]", screening.Ancestors)
	}
	if got, want := resolvedPropertyNames(t, screening), []string{"venue"}; !slices.Equal(got, want) {
		t.Fatalf("Screening resolved properties = %v, want only its own %v", got, want)
	}
}

// TestCompiledSetDeclaringTheRootKeepsItsOwnDeclaration pins that a set which
// does declare the root is untouched: its own declaration is the answer, as it
// was before #1515.
func TestCompiledSetDeclaringTheRootKeepsItsOwnDeclaration(t *testing.T) {
	types := []ObjectTypeSchema{
		{Name: RootTypeName, Properties: json.RawMessage(`{"label":{"type":"string"}}`)},
		{Name: "Widget", Parent: RootTypeName},
	}
	byName := resolveCompiled(t, types)
	if got, want := resolvedPropertyNames(t, byName["Widget"]), []string{"label"}; !slices.Equal(got, want) {
		t.Fatalf("Widget resolved properties = %v, want the set's own root declaration %v", got, want)
	}
}

// TestTypeParityReportNamesTheRootAsInherited keeps the parity tool honest: it
// resolves through the same path, so the keys the compiled view adds from the
// root are reported as inherited rather than silently absent.
func TestTypeParityReportNamesTheRootAsInherited(t *testing.T) {
	types := compiledCatalogueTypes(t, "Movie")
	report, err := TypeParityReport(types)
	if err != nil {
		t.Fatalf("TypeParityReport: %v", err)
	}
	var movie *TypeParityDiff
	for i := range report {
		if report[i].Name == "Movie" {
			movie = &report[i]
			break
		}
	}
	if movie == nil {
		t.Fatalf("report = %+v, want an entry for Movie", report)
	}
	if !slices.Contains(movie.Inherited, "identifier") || !slices.Contains(movie.Inherited, "same_as") {
		t.Fatalf("Movie inherited = %v, want the root's identifier and same_as", movie.Inherited)
	}
	if len(movie.Missing) != 0 {
		t.Fatalf("Movie missing = %v, want none", movie.Missing)
	}
}
