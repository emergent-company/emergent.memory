package discoveryjobs

import (
	"fmt"
	"strings"
	"testing"

	"github.com/emergent-company/emergent.memory/domain/catalog"
)

// hintCatalog is a two-domain catalog fixture: media types under CreativeWork
// and a Person under Thing, which is enough to exercise name/alias matching,
// the installed-type dedupe and the parent carry.
func hintCatalog() *catalog.Catalog {
	return &catalog.Catalog{
		Version: "test",
		Types: []catalog.Type{
			{Name: "Thing", Label: "Thing", Description: "The base type.", Category: "core"},
			{Name: "Person", Label: "Person", Description: "A person.", Category: "core", Parent: "Thing"},
			{Name: "Organization", Label: "Organization", Description: "An organization.", Category: "organization", Parent: "Thing"},
			{Name: "Movie", Label: "Movie", Description: "A film.", Category: "media", Parent: "CreativeWork", Labels: []string{"film"}},
			{Name: "CreativeWork", Label: "Creative work", Description: "A work.", Category: "creative", Parent: "Thing"},
			{Name: "Dataset", Label: "Dataset", Description: "A structured data set.", Category: "media", Parent: "CreativeWork"},
		},
	}
}

func TestCatalogHintsOfferResemblingTypes(t *testing.T) {
	svc := &Service{log: quietLogger(), catalogHints: true}
	svc.catalog = hintCatalog()

	docs := []DocumentContent{{
		Filename: "cast.md",
		Content:  "The movie cast includes a person who works for an organization.",
	}}
	hints := svc.catalogHintsForBatch(docs, "film production", nil)

	byName := make(map[string]ExistingType, len(hints))
	for _, h := range hints {
		byName[h.Name] = h
	}
	for _, want := range []string{"Movie", "Person", "Organization"} {
		if _, ok := byName[want]; !ok {
			t.Fatalf("hints missing %q: %+v", want, hints)
		}
	}
	if _, ok := byName["Dataset"]; ok {
		t.Fatalf("hints offered an unrelated type: %+v", hints)
	}
	if byName["Movie"].Parent != "CreativeWork" {
		t.Fatalf("hint parent = %q, want CreativeWork", byName["Movie"].Parent)
	}
}

func TestCatalogHintsSkipInstalledTypes(t *testing.T) {
	svc := &Service{log: quietLogger(), catalogHints: true}
	svc.catalog = hintCatalog()

	docs := []DocumentContent{{Filename: "cast.md", Content: "A movie about a person."}}
	hints := svc.catalogHintsForBatch(docs, "film", []ExistingType{{Name: "Person"}})
	for _, h := range hints {
		if h.Name == "Person" {
			t.Fatalf("hints re-offered an installed type: %+v", hints)
		}
	}
}

func TestCatalogHintsDisabled(t *testing.T) {
	svc := &Service{log: quietLogger(), catalogHints: false}
	svc.catalog = hintCatalog()
	if got := svc.catalogHintsForBatch([]DocumentContent{{Filename: "a.md", Content: "A person."}}, "film", nil); got != nil {
		t.Fatalf("disabled hints returned %+v", got)
	}
}

func TestCatalogHintsCap(t *testing.T) {
	cat := &catalog.Catalog{}
	for i := 0; i < 40; i++ {
		cat.Types = append(cat.Types, catalog.Type{
			Name:        fmt.Sprintf("Widget%d", i),
			Label:       "Widget variant",
			Description: "A widget.",
			Parent:      "Thing",
		})
	}
	svc := &Service{log: quietLogger(), catalogHints: true}
	svc.catalog = cat

	hints := svc.catalogHintsForBatch([]DocumentContent{{Filename: "w.md", Content: "widget widget widget"}}, "widgets", nil)
	if len(hints) == 0 || len(hints) > catalogHintLimit {
		t.Fatalf("hint count = %d, want 1..%d", len(hints), catalogHintLimit)
	}
}

// TestCatalogHintsOfferBeyondTheOldCeiling pins that the mint-time hint ceiling
// is high enough to expose more than the previous fifteen canonical types: a
// name the prompt never carries is a name the model has to invent, and the
// alignment pass then has to rename it.
func TestCatalogHintsOfferBeyondTheOldCeiling(t *testing.T) {
	cat := &catalog.Catalog{}
	for i := 0; i < 20; i++ {
		cat.Types = append(cat.Types, catalog.Type{
			Name:        fmt.Sprintf("WidgetType%02d", i),
			Label:       "Widget type",
			Description: "A widget.",
			Labels:      []string{"widget"},
			Parent:      "Thing",
		})
	}
	svc := &Service{log: quietLogger(), catalogHints: true}
	svc.catalog = cat

	hints := svc.catalogHintsForBatch([]DocumentContent{{Filename: "w.md", Content: "widget widget widget"}}, "widgets", nil)
	if len(hints) <= 15 {
		t.Fatalf("hint count = %d, want more than the old ceiling of 15", len(hints))
	}
	if len(hints) > catalogHintLimit {
		t.Fatalf("hint count = %d, want <= %d", len(hints), catalogHintLimit)
	}
}

func TestCatalogHintQueryIsBounded(t *testing.T) {
	docs := make([]DocumentContent, 0, 20)
	long := strings.Repeat("entity ", 5000)
	for i := 0; i < 20; i++ {
		docs = append(docs, DocumentContent{Filename: fmt.Sprintf("d%d.md", i), Content: long})
	}
	query := catalogHintQuery(docs, "purpose")
	if got := len([]rune(query)); got > catalogHintTextCap {
		t.Fatalf("query length = %d, want <= %d", got, catalogHintTextCap)
	}
}

func TestTypePromptRendersCatalogHints(t *testing.T) {
	svc := &Service{log: quietLogger()}
	prompt := svc.buildTypeDiscoveryPrompt(nil, "film", 10, nil, []ExistingType{
		{Name: "Movie", Description: "A film.", Parent: "CreativeWork"},
		{Name: "Person"},
	})
	for _, want := range []string{"canonical types", "- Movie (parent: CreativeWork): A film.", "- Person"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("prompt missing %q", want)
		}
	}
}

func TestTypePromptOmitsHintSectionWithoutHints(t *testing.T) {
	svc := &Service{log: quietLogger()}
	prompt := svc.buildTypeDiscoveryPrompt(nil, "film", 10, nil, nil)
	if strings.Contains(prompt, "canonical types") {
		t.Fatalf("prompt has a hint section with no hints")
	}
}

func TestApplyCatalogParents(t *testing.T) {
	svc := &Service{log: quietLogger()}
	svc.SetTaxonomy([]ExistingType{
		{Name: "Movie", Parent: "CreativeWork", Tags: []string{"film"}},
		{Name: "Person", Parent: "Thing"},
		{Name: "Rootless"},
	}, nil)

	got := svc.applyCatalogParents([]DiscoveredType{
		{TypeName: "Movie"},
		{TypeName: "Film"},    // alias of Movie
		{TypeName: "Person"},  // installed — keeps the project's edge
		{TypeName: "Unknown"}, // not in the catalog
	}, []string{"Person"})

	if got[0].Parent != "CreativeWork" {
		t.Fatalf("Movie parent = %q, want CreativeWork", got[0].Parent)
	}
	if got[1].Parent != "CreativeWork" {
		t.Fatalf("alias Film parent = %q, want CreativeWork", got[1].Parent)
	}
	if got[2].Parent != "" {
		t.Fatalf("installed Person must keep its edge, got parent %q", got[2].Parent)
	}
	if got[3].Parent != "" {
		t.Fatalf("unknown type must stay a root child, got parent %q", got[3].Parent)
	}
}

// TestReconcileWritesCatalogParent pins that the parent reaches the installed
// pack definition, which is where the install tree gate reads a declared edge.
func TestReconcileWritesCatalogParent(t *testing.T) {
	svc := &Service{log: quietLogger()}
	svc.SetTaxonomy([]ExistingType{{Name: "Movie", Parent: "CreativeWork", Tags: []string{"film"}}}, nil)

	reconciled := svc.reconcileDiscoveredSchema(nil, nil, []DiscoveredType{{TypeName: "Movie"}}, nil)
	schema, ok := reconciled.ObjectTypeSchemas["Movie"].(map[string]any)
	if !ok {
		t.Fatalf("Movie schema missing from %+v", reconciled.ObjectTypeSchemas)
	}
	if schema["parent"] != "CreativeWork" {
		t.Fatalf("schema parent = %v, want CreativeWork", schema["parent"])
	}
}

// TestReconcilePreservesPriorRelationshipEndpoints pins the cross-run union: the
// pack is keyed by relationship name, so a run that rediscovers only one of a
// name's pairs must not drop an endpoint an earlier run contributed. The prior
// definition arrives as stored JSONB ([]any), not as a typed slice.
func TestReconcilePreservesPriorRelationshipEndpoints(t *testing.T) {
	svc := &Service{log: quietLogger()}
	prior := &DiscoveredSchemaSnapshot{
		RelationshipTypeSchemas: JSONMap{
			"featured_actor": map[string]any{
				"sourceTypes": []any{"Movie", "TVSeries"},
				"targetTypes": []any{"Person"},
				"cardinality": "many_to_many",
				"description": "prior run",
			},
		},
	}

	reconciled := svc.reconcileDiscoveredSchema(nil, prior, nil, []DiscoveredRelationship{
		{SourceType: "Episode", TargetType: "Person", RelationType: "featured_actor", Description: "this run"},
	})

	raw, ok := reconciled.RelationshipTypeSchemas["featured_actor"].(map[string]any)
	if !ok {
		t.Fatalf("featured_actor missing from %+v", reconciled.RelationshipTypeSchemas)
	}
	sources := endpointNames(raw["sourceTypes"])
	want := map[string]bool{"Movie": true, "TVSeries": true, "Episode": true}
	if len(sources) != len(want) {
		t.Fatalf("sourceTypes = %v, want %d entries", sources, len(want))
	}
	for _, name := range sources {
		if !want[name] {
			t.Fatalf("sourceTypes = %v, want %v", sources, want)
		}
	}
	if raw["description"] != "this run" {
		t.Fatalf("description = %v, want the fresh run's", raw["description"])
	}
}

// TestRelationshipPairMatchesToleratesEndpointlessDeclaration pins the
// documented fallback: a declaration with no endpoints is no evidence either way,
// so the rename still applies on the name alone.
func TestRelationshipPairMatchesToleratesEndpointlessDeclaration(t *testing.T) {
	if !relationshipPairMatches([]catalog.Relationship{{Name: "works_for"}}, "Person", "Organization") {
		t.Fatal("an endpoint-less declaration must fall back to name-only matching")
	}
	if relationshipPairMatches([]catalog.Relationship{
		{Name: "works_for", SourceType: "Person", TargetType: "Organization"},
	}, "Genre", "Person") {
		t.Fatal("a declaration with endpoints must reject a pair it does not cover")
	}
}
