package schemas

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/emergent-company/emergent.memory/domain/catalog"
)

// tn builds a resolver node whose properties are the given JSON snippets.
func tn(name, parent string, props map[string]string, required ...string) TypeNode {
	node := TypeNode{Name: name, Parent: parent, Required: required}
	if props != nil {
		node.Properties = make(map[string]json.RawMessage, len(props))
		for key, raw := range props {
			node.Properties[key] = json.RawMessage(raw)
		}
	}
	return node
}

func mustResolver(t *testing.T, nodes ...TypeNode) *TypeTreeResolver {
	t.Helper()
	resolver, err := NewTypeTreeResolver(nodes)
	if err != nil {
		t.Fatalf("NewTypeTreeResolver: %v", err)
	}
	return resolver
}

// TestRootConstantMatchesCatalogueRoot is task 1.2's assertion: the constant the
// type model compares against is the shipped vocabulary's single root.
func TestRootConstantMatchesCatalogueRoot(t *testing.T) {
	cat, err := catalog.Load()
	if err != nil {
		t.Fatalf("catalog.Load: %v", err)
	}
	var roots []string
	for _, ty := range cat.Types {
		if ty.Parent == "" {
			roots = append(roots, ty.Name)
		}
	}
	if len(roots) != 1 {
		t.Fatalf("catalogue must have exactly one root, got %v", roots)
	}
	if roots[0] != RootTypeName {
		t.Fatalf("catalogue root = %q, type-model constant = %q", roots[0], RootTypeName)
	}
	if RootTypeName != catalog.RootTypeName {
		t.Fatalf("schemas.RootTypeName = %q, catalog.RootTypeName = %q", RootTypeName, catalog.RootTypeName)
	}
}

func TestTypeTreeResolverAncestors(t *testing.T) {
	tests := []struct {
		name  string
		nodes []TypeNode
		query string
		want  []string
	}{
		{
			name: "four-level chain nearest-first ending at the root",
			nodes: []TypeNode{
				tn("Episode", "TVSeries", nil),
				tn("TVSeries", "CreativeWork", nil),
				tn("CreativeWork", "Thing", nil),
			},
			query: "Episode",
			want:  []string{"TVSeries", "CreativeWork", "Thing"},
		},
		{
			name:  "an unparented legacy type resolves under the reserved root",
			nodes: []TypeNode{tn("Note", "", nil)},
			query: "Note",
			want:  []string{"Thing"},
		},
		{
			name:  "a parent the set does not define is a terminal ancestor",
			nodes: []TypeNode{tn("Movie", "CreativeWork", nil)},
			query: "Movie",
			want:  []string{"CreativeWork"},
		},
		{
			name:  "the root itself has no ancestors",
			nodes: []TypeNode{tn("Thing", "", nil), tn("Note", "Thing", nil)},
			query: "Thing",
			want:  nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := mustResolver(t, tt.nodes...).Ancestors(tt.query)
			if err != nil {
				t.Fatalf("Ancestors: %v", err)
			}
			if !slices.Equal(got, tt.want) {
				t.Fatalf("Ancestors(%q) = %v, want %v", tt.query, got, tt.want)
			}
		})
	}
}

func TestTypeTreeResolverDescendants(t *testing.T) {
	resolver := mustResolver(t,
		tn("Thing", "", nil),
		tn("CreativeWork", "Thing", nil),
		tn("Movie", "CreativeWork", nil),
		tn("TVSeries", "CreativeWork", nil),
		tn("Person", "Thing", nil),
	)
	if got, want := resolver.Descendants("CreativeWork"), []string{"Movie", "TVSeries"}; !slices.Equal(got, want) {
		t.Fatalf("Descendants(CreativeWork) = %v, want %v", got, want)
	}
	if got, want := resolver.Descendants("Thing"), []string{"CreativeWork", "Movie", "Person", "TVSeries"}; !slices.Equal(got, want) {
		t.Fatalf("Descendants(Thing) = %v, want %v", got, want)
	}
	if got := resolver.Descendants("Person"); len(got) != 0 {
		t.Fatalf("Descendants(Person) = %v, want none", got)
	}
}

func TestTypeTreeResolverEffective(t *testing.T) {
	t.Run("local declaration wins a property collision", func(t *testing.T) {
		resolver := mustResolver(t,
			tn("CreativeWork", "Thing", map[string]string{
				"name":  `{"type":"string"}`,
				"about": `{"type":"string"}`,
			}),
			tn("Movie", "CreativeWork", map[string]string{
				"name":     `{"type":"string","description":"the film title"}`,
				"duration": `{"type":"string"}`,
			}),
		)
		eff, err := resolver.Effective("Movie")
		if err != nil {
			t.Fatalf("Effective: %v", err)
		}
		var name map[string]any
		if err := json.Unmarshal(eff.Properties["name"], &name); err != nil {
			t.Fatalf("decode name: %v", err)
		}
		if name["description"] != "the film title" {
			t.Fatalf("nearest declaration must win, got %v", name)
		}
		if string(eff.Properties["about"]) != `{"type":"string"}` {
			t.Fatalf("inherited property missing, got %v", eff.Properties)
		}
		if string(eff.Properties["duration"]) != `{"type":"string"}` {
			t.Fatalf("own property missing, got %v", eff.Properties)
		}
	})

	t.Run("required is the union of the chain", func(t *testing.T) {
		resolver := mustResolver(t,
			tn("CreativeWork", "Thing", nil, "name"),
			tn("Movie", "CreativeWork", nil, "title", "name"),
		)
		eff, err := resolver.Effective("Movie")
		if err != nil {
			t.Fatalf("Effective: %v", err)
		}
		if !slices.Equal(eff.Required, []string{"title", "name"}) {
			t.Fatalf("required = %v, want [title name]", eff.Required)
		}
	})

	t.Run("farthest ancestor is applied first", func(t *testing.T) {
		resolver := mustResolver(t,
			tn("Thing", "", map[string]string{"name": `{"type":"string","description":"root"}`}),
			tn("CreativeWork", "Thing", map[string]string{"name": `{"type":"string","description":"creative"}`}),
			tn("Movie", "CreativeWork", nil),
		)
		eff, err := resolver.Effective("Movie")
		if err != nil {
			t.Fatalf("Effective: %v", err)
		}
		if string(eff.Properties["name"]) != `{"type":"string","description":"creative"}` {
			t.Fatalf("nearest ancestor must win over the root, got %s", eff.Properties["name"])
		}
	})
}

func TestTypeTreeResolverRefusals(t *testing.T) {
	tests := []struct {
		name  string
		nodes []TypeNode
	}{
		{
			name:  "duplicate name",
			nodes: []TypeNode{tn("Person", "", nil), tn("Person", "Thing", nil)},
		},
		{
			name:  "reserved root declares a parent",
			nodes: []TypeNode{tn("Thing", "Person", nil)},
		},
		{
			name:  "cycle",
			nodes: []TypeNode{tn("A", "B", nil), tn("B", "A", nil)},
		},
		{
			name:  "self-cycle",
			nodes: []TypeNode{tn("A", "A", nil)},
		},
		{
			name:  "chain deeper than the bound",
			nodes: deepChain(MaxTypeTreeDepth + 1),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := NewTypeTreeResolver(tt.nodes); err == nil {
				t.Fatal("expected the resolver to refuse this set")
			}
		})
	}

	t.Run("chain at the bound is accepted", func(t *testing.T) {
		if _, err := NewTypeTreeResolver(deepChain(MaxTypeTreeDepth)); err != nil {
			t.Fatalf("chain of %d must resolve: %v", MaxTypeTreeDepth, err)
		}
	})
}

// deepChain builds n types naming each other in a line; the last declares no
// parent, so it sits under the reserved root.
func deepChain(n int) []TypeNode {
	nodes := make([]TypeNode, 0, n)
	for i := 0; i < n; i++ {
		parent := ""
		if i < n-1 {
			parent = fmt.Sprintf("T%d", i+1)
		}
		nodes = append(nodes, tn(fmt.Sprintf("T%d", i), parent, nil))
	}
	return nodes
}

func TestTypeTreeResolverIgnoresShadowedTypes(t *testing.T) {
	types := []ObjectTypeSchema{
		{Name: "Movie", Parent: "CreativeWork"},
		{Name: "CreativeWork"},
		{Name: "Movie", Parent: "Event", Shadowed: true},
		{Name: "Event"},
	}
	if err := applyTypeInheritance(mustResolver(t, compileTypeNodes(types)...), types); err != nil {
		t.Fatalf("applyTypeInheritance: %v", err)
	}
	if !slices.Equal(types[0].Ancestors, []string{"CreativeWork", "Thing"}) {
		t.Fatalf("winner ancestors = %v", types[0].Ancestors)
	}
	if types[2].Ancestors != nil || types[2].ResolvedProperties != nil {
		t.Fatalf("shadowed declaration must stay unresolved, got %+v", types[2])
	}
}

// TestParseObjectTypeSchemasParentRoundTrip is task 1.1: a pack that declares a
// parent round-trips it into the DTO, and one that does not stays empty.
func TestParseObjectTypeSchemasParentRoundTrip(t *testing.T) {
	data := json.RawMessage(`[
		{"name":"Movie","parent":"CreativeWork","properties":{"title":{"type":"string"}},"required":["title"]},
		{"name":"Person","properties":{"name":{"type":"string"}}}
	]`)
	got := parseObjectTypeSchemas(data, "pack-1", "media", "1.0.0")
	if len(got) != 2 {
		t.Fatalf("parsed %d types, want 2", len(got))
	}
	byName := map[string]ObjectTypeSchema{}
	for _, ty := range got {
		byName[ty.Name] = ty
	}
	if byName["Movie"].Parent != "CreativeWork" {
		t.Fatalf("Movie parent = %q, want CreativeWork", byName["Movie"].Parent)
	}
	if !slices.Equal(byName["Movie"].Required, []string{"title"}) {
		t.Fatalf("Movie required = %v", byName["Movie"].Required)
	}
	if byName["Person"].Parent != "" {
		t.Fatalf("Person parent = %q, want empty", byName["Person"].Parent)
	}
	if len(byName["Person"].Required) != 0 {
		t.Fatalf("Person required = %v, want empty", byName["Person"].Required)
	}

	mapFormat := json.RawMessage(`{"Movie":{"parent":"CreativeWork","properties":{}}}`)
	if got := parseObjectTypeSchemas(mapFormat, "pack-1", "media", "1.0.0"); len(got) != 1 || got[0].Parent != "CreativeWork" {
		t.Fatalf("map format parent did not round-trip: %+v", got)
	}
}

func TestTypeParityReport(t *testing.T) {
	t.Run("no ancestors means no difference", func(t *testing.T) {
		// Project-defined names: a catalogue type also inherits the reserved
		// root's declarations, which is a difference and is covered below.
		types := []ObjectTypeSchema{
			{Name: "Widget", Properties: json.RawMessage(`{"serial":{"type":"string"}}`)},
			{Name: "Gadget", Properties: json.RawMessage(`{"firmware":{"type":"string"}}`)},
		}
		report, err := TypeParityReport(types)
		if err != nil {
			t.Fatalf("TypeParityReport: %v", err)
		}
		if len(report) != 0 {
			t.Fatalf("report = %+v, want empty", report)
		}
	})

	t.Run("difference is exactly the inherited keys", func(t *testing.T) {
		types := []ObjectTypeSchema{
			{Name: "Widget", Properties: json.RawMessage(`{"name":{"type":"string"},"about":{"type":"string"}}`)},
			{Name: "Gadget", Parent: "Widget", Properties: json.RawMessage(`{"title":{"type":"string"}}`), Required: []string{"title"}},
		}
		report, err := TypeParityReport(types)
		if err != nil {
			t.Fatalf("TypeParityReport: %v", err)
		}
		if len(report) != 1 {
			t.Fatalf("report = %+v, want one entry", report)
		}
		if report[0].Name != "Gadget" {
			t.Fatalf("report names %q, want Gadget", report[0].Name)
		}
		if !slices.Equal(report[0].Inherited, []string{"about", "name"}) {
			t.Fatalf("inherited = %v, want [about name]", report[0].Inherited)
		}
		if len(report[0].Missing) != 0 {
			t.Fatalf("missing = %v, want none", report[0].Missing)
		}
	})
}

func TestTypeTreeCache(t *testing.T) {
	cache := &typeTreeCache{}
	resolver := mustResolver(t, tn("Note", "", nil))

	if _, ok := cache.get("p1", 1, "fp"); ok {
		t.Fatal("empty cache must miss")
	}
	cache.put("p1", 1, "fp", resolver)
	if got, ok := cache.get("p1", 1, "fp"); !ok || got != resolver {
		t.Fatal("same generation and fingerprint must hit")
	}
	// A schema-generation bump invalidates the entry even when the type set is
	// unchanged (task 1.4).
	if _, ok := cache.get("p1", 2, "fp"); ok {
		t.Fatal("a new generation must miss")
	}
	// A type-set change is invalidating too: the generation counter is not
	// bumped by every write path today, so the fingerprint carries correctness.
	if _, ok := cache.get("p1", 1, "other"); ok {
		t.Fatal("a changed type set must miss")
	}
	if cache.built() != 1 {
		t.Fatalf("cache built %d resolvers, want 1", cache.built())
	}
}

func TestTypeSetFingerprintIsOrderIndependent(t *testing.T) {
	a := []TypeNode{{Name: "A", Parent: "Thing"}, {Name: "B", Parent: "A"}}
	b := []TypeNode{{Name: "B", Parent: "A"}, {Name: "A", Parent: "Thing"}}
	if typeSetFingerprint(a) != typeSetFingerprint(b) {
		t.Fatal("fingerprint must not depend on compiled order")
	}
	if typeSetFingerprint(a) == typeSetFingerprint([]TypeNode{{Name: "A", Parent: "B"}, {Name: "B", Parent: "A"}}) {
		t.Fatal("fingerprint must change when a parent changes")
	}

	// A property-only change moves nothing else, so without properties in the
	// fingerprint the cached resolver would keep serving the previous resolved
	// set: the schema generation is not bumped by a pack update.
	withProperty := []TypeNode{{
		Name:       "A",
		Parent:     "Thing",
		Properties: map[string]json.RawMessage{"name": json.RawMessage(`{"type":"string"}`)},
	}}
	changedProperty := []TypeNode{{
		Name:       "A",
		Parent:     "Thing",
		Properties: map[string]json.RawMessage{"name": json.RawMessage(`{"type":"number"}`)},
	}}
	if typeSetFingerprint(withProperty) == typeSetFingerprint(changedProperty) {
		t.Fatal("fingerprint must change when a property declaration changes")
	}
	withRequired := []TypeNode{{Name: "A", Parent: "Thing", Required: []string{"name"}}}
	if typeSetFingerprint(withRequired) == typeSetFingerprint([]TypeNode{{Name: "A", Parent: "Thing"}}) {
		t.Fatal("fingerprint must change when the required list changes")
	}
}

// TestPreparePackTypeTreeClassifiesARefusedDeclaration pins the distinction the
// discovery apply relies on: a declaration the row writer cannot store faithfully
// is a *TypeTreeRefusal — a decision the caller reports — while a failed read or
// lock stays an error the caller retries. The name check runs before any database
// work, so a nil handle is enough to exercise it.
func TestPreparePackTypeTreeClassifiesARefusedDeclaration(t *testing.T) {
	_, err := PreparePackTypeTree(context.Background(), nil, "project", map[string]json.RawMessage{
		" Movie": json.RawMessage(`{"type":"object"}`),
	})
	refusal, ok := errors.AsType[*TypeTreeRefusal](err)
	if !ok {
		t.Fatalf("error = %v, want *TypeTreeRefusal", err)
	}
	if !strings.Contains(refusal.Error(), "whitespace") {
		t.Fatalf("refusal = %q, want it to name the padding", refusal.Error())
	}
}

// TestValidatePackTypeTreeClassifiesARefusedDeclaration is the validation-only
// sibling of the test above: the discovery finalize's gate must make the same
// refusal decision the apply path makes. The name check runs before any database
// work, so a nil handle is enough to exercise it.
func TestValidatePackTypeTreeClassifiesARefusedDeclaration(t *testing.T) {
	err := ValidatePackTypeTree(context.Background(), nil, "project", map[string]json.RawMessage{
		" Movie": json.RawMessage(`{"type":"object"}`),
	})
	refusal, ok := errors.AsType[*TypeTreeRefusal](err)
	if !ok {
		t.Fatalf("error = %v, want *TypeTreeRefusal", err)
	}
	if !strings.Contains(refusal.Error(), "whitespace") {
		t.Fatalf("refusal = %q, want it to name the padding", refusal.Error())
	}
}

// TestResolveTypeSetMatchesApplyTypeInheritance pins task 6.1's shared-resolution
// contract at the pure layer: the extraction schema provider resolves a declared
// set through ResolveTypeSet, and the compiled read fills its fields through
// applyTypeInheritance. Both must answer with the same ancestors, required list
// and effective properties for every non-shadowed name — that equality is what
// lets the two read paths agree without the extraction side re-implementing the
// walk (design D10).
func TestResolveTypeSetMatchesApplyTypeInheritance(t *testing.T) {
	declared := func() []ObjectTypeSchema {
		return []ObjectTypeSchema{
			{
				Name:       "CreativeWork",
				Parent:     "",
				Properties: json.RawMessage(`{"headline":{"type":"string"}}`),
				Required:   []string{"name"},
			},
			{
				Name:       "Movie",
				Parent:     "CreativeWork",
				Properties: json.RawMessage(`{"duration":{"type":"integer"}}`),
				Required:   []string{"name"},
			},
			{
				Name:       "Widget",
				Parent:     "CreativeWork",
				Properties: json.RawMessage(`{"widget_only":{"type":"string"}}`),
			},
			{
				// The losing declaration of a shadowed name: the compiled read
				// keeps it in the response marked Shadowed, and neither entry
				// point may resolve it.
				Name:       "Movie",
				Shadowed:   true,
				Properties: json.RawMessage(`{"loser_only":{"type":"string"}}`),
			},
		}
	}

	resolved, err := ResolveTypeSet(declared())
	if err != nil {
		t.Fatalf("ResolveTypeSet: %v", err)
	}
	if len(resolved) != 3 {
		t.Fatalf("resolved %d names, want 3 (shadowed declaration must be skipped): %v", len(resolved), keysOf(resolved))
	}

	types := declared()
	if err := applyTypeInheritanceFromSet(t, types); err != nil {
		t.Fatalf("applyTypeInheritance: %v", err)
	}

	for _, ty := range types {
		if ty.Shadowed {
			if ty.ResolvedProperties != nil || len(ty.Ancestors) != 0 {
				t.Fatalf("shadowed %q resolved: %+v", ty.Name, ty)
			}
			continue
		}
		eff, ok := resolved[ty.Name]
		if !ok {
			t.Fatalf("%q missing from ResolveTypeSet", ty.Name)
		}
		if !slices.Equal(eff.Ancestors, ty.Ancestors) {
			t.Fatalf("%q ancestors: ResolveTypeSet %v, applyTypeInheritance %v", ty.Name, eff.Ancestors, ty.Ancestors)
		}
		if !slices.Equal(eff.Required, ty.ResolvedRequired) {
			t.Fatalf("%q required: ResolveTypeSet %v, applyTypeInheritance %v", ty.Name, eff.Required, ty.ResolvedRequired)
		}
		wantRaw, err := json.Marshal(eff.Properties)
		if err != nil {
			t.Fatalf("marshal effective properties: %v", err)
		}
		if len(eff.Properties) == 0 {
			wantRaw = nil
		}
		if !bytes.Equal(wantRaw, ty.ResolvedProperties) {
			t.Fatalf("%q effective properties: ResolveTypeSet %s, applyTypeInheritance %s",
				ty.Name, wantRaw, ty.ResolvedProperties)
		}
	}

	// The resolution is not vacuous: Movie carries its own declaration, its
	// declared ancestor's, and the reserved root's — including the root's
	// required name, which the pack set does not declare.
	movie := resolved["Movie"]
	if !slices.Equal(movie.Ancestors, []string{"CreativeWork", "Thing"}) {
		t.Fatalf("Movie ancestors = %v", movie.Ancestors)
	}
	for _, key := range []string{"duration", "headline", "url", "identifier"} {
		if _, ok := movie.Properties[key]; !ok {
			t.Fatalf("Movie effective properties missing %q: %v", key, keysOf(movie.Properties))
		}
	}
	if !slices.Contains(movie.Required, "name") {
		t.Fatalf("Movie effective required = %v, want the root's name", movie.Required)
	}
}

// applyTypeInheritanceFromSet runs the compiled read's own entry point over a
// declared set, so the test compares the two exported paths rather than a
// re-implementation of either.
func applyTypeInheritanceFromSet(t *testing.T, types []ObjectTypeSchema) error {
	t.Helper()
	resolver, err := NewTypeTreeResolver(compileTypeNodes(types))
	if err != nil {
		return err
	}
	return applyTypeInheritance(resolver, types)
}

// keysOf lists a map's keys sorted, for failure messages.
func keysOf[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
