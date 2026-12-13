package discoveryjobs

import (
	"strings"
	"testing"

	"github.com/emergent-company/emergent.memory/domain/blueprints"
	"github.com/emergent-company/emergent.memory/domain/catalog"
)

func TestRelationshipPromptIncludesCatalogVocabulary(t *testing.T) {
	svc := &Service{log: quietLogger()}
	svc.SetTaxonomy(nil, []blueprints.RelationshipTypeDef{
		{Name: "works_for", Label: "Works for", SourceType: "Person", TargetType: "Organization"},
		{Name: "home_location", Label: "Home location", SourceType: "Person", TargetType: "Place"},
	})
	prompt := svc.buildRelationshipDiscoveryPrompt([]DiscoveredType{{TypeName: "Person"}}, nil, "test")
	for _, want := range []string{"works_for", "home_location", "Person -> Organization", "reuse the exact name"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("relationship prompt missing %q", want)
		}
	}
}

func TestRelationshipVocabularyEmptyWithoutTaxonomy(t *testing.T) {
	svc := &Service{log: quietLogger()}
	if got := svc.buildRelationshipVocabulary(); got != "" {
		t.Fatalf("empty taxonomy must yield empty vocabulary, got %q", got)
	}
}

// TestNormalizeRelationshipTypes pins the deterministic alias pass: invented
// edge names snap to the catalog vocabulary, an already-canonical name is left
// alone, and an unknown name is untouched.
func TestNormalizeRelationshipTypes(t *testing.T) {
	svc := &Service{log: quietLogger()}
	svc.SetTaxonomy(nil, []blueprints.RelationshipTypeDef{
		{Name: "works_for"}, {Name: "located_at"}, {Name: "home_location"}, {Name: "featured_actor"},
	})
	rels := []DiscoveredRelationship{
		{RelationType: "employed_by"},
		{RelationType: "located_in"},
		{RelationType: "resides_at"},
		{RelationType: "appears_in"},
		{RelationType: "works_for"},
		{RelationType: "random_thing"},
	}
	out := svc.normalizeRelationshipTypes(rels)
	want := []string{"works_for", "located_at", "home_location", "featured_actor", "works_for", "random_thing"}
	for i := range want {
		if out[i].RelationType != want[i] {
			t.Fatalf("rel[%d] = %q, want %q", i, out[i].RelationType, want[i])
		}
	}
}

// TestNormalizeRelationshipTypesSkipsUnknownTarget pins that an alias whose
// canonical target is not in the loaded vocabulary is never applied.
func TestNormalizeRelationshipTypesSkipsUnknownTarget(t *testing.T) {
	svc := &Service{log: quietLogger()}
	svc.SetTaxonomy(nil, []blueprints.RelationshipTypeDef{{Name: "works_for"}})
	out := svc.normalizeRelationshipTypes([]DiscoveredRelationship{{RelationType: "located_in"}})
	if out[0].RelationType != "located_in" {
		t.Fatalf("alias to a missing canonical target must not apply, got %q", out[0].RelationType)
	}
}

// TestNormalizeRelationshipTypesRequiresMatchingPair pins the endpoint check: the
// catalog's relationship vocabulary is unique by name, so a name can be declared
// for one pair and not another. Renaming an invented edge onto it for a pair the
// catalog never declared would install an edge the catalog does not have.
func TestNormalizeRelationshipTypesRequiresMatchingPair(t *testing.T) {
	svc := &Service{log: quietLogger()}
	svc.SetTaxonomy(nil, []blueprints.RelationshipTypeDef{
		{Name: "featured_actor"}, {Name: "works_for"},
	})
	svc.catalog = &catalog.Catalog{Relationships: []catalog.Relationship{
		{Name: "featured_actor", SourceType: "Movie", TargetType: "Person"},
		{Name: "works_for", SourceType: "Person", TargetType: "Organization"},
	}}

	out := svc.normalizeRelationshipTypes([]DiscoveredRelationship{
		{SourceType: "Movie", TargetType: "Person", RelationType: "appears_in"},
		{SourceType: "Genre", TargetType: "Person", RelationType: "features_person"},
		{SourceType: "Person", TargetType: "Organization", RelationType: "employed_by"},
	})
	want := []string{"featured_actor", "features_person", "works_for"}
	for i := range want {
		if out[i].RelationType != want[i] {
			t.Fatalf("rel[%d] = %q, want %q", i, out[i].RelationType, want[i])
		}
	}
}

// TestNormalizeRelationshipTypesMatchesPluralEndpoints pins that a catalog
// declaration with plural endpoint lists matches a concrete discovered pair.
func TestNormalizeRelationshipTypesMatchesPluralEndpoints(t *testing.T) {
	svc := &Service{log: quietLogger()}
	svc.SetTaxonomy(nil, []blueprints.RelationshipTypeDef{{Name: "located_at"}})
	svc.catalog = &catalog.Catalog{Relationships: []catalog.Relationship{{
		Name:        "located_at",
		SourceTypes: []string{"Organization", "Event"},
		TargetTypes: []string{"Place"},
	}}}

	out := svc.normalizeRelationshipTypes([]DiscoveredRelationship{
		{SourceType: "Event", TargetType: "Place", RelationType: "located_in"},
	})
	if out[0].RelationType != "located_at" {
		t.Fatalf("plural-endpoint catalog declaration did not match: got %q", out[0].RelationType)
	}
}

// TestRelationshipsToSchemasUnionsCollidingPairs pins the pack-keying rule: the
// relationship map is keyed by name, so two discovered pairs that normalise onto
// one catalog name must union their endpoints instead of the later pair
// silently overwriting the earlier one.
func TestRelationshipsToSchemasUnionsCollidingPairs(t *testing.T) {
	svc := &Service{log: quietLogger()}
	schemas, _ := svc.relationshipsToSchemas([]DiscoveredRelationship{
		{SourceType: "Movie", TargetType: "Person", RelationType: "featured_actor", Description: "actor in film"},
		{SourceType: "TVSeries", TargetType: "Person", RelationType: "featured_actor", Description: "ignored"},
		{SourceType: "Movie", TargetType: "Person", RelationType: "featured_actor"},
	})

	raw, ok := schemas["featured_actor"].(map[string]any)
	if !ok {
		t.Fatalf("featured_actor missing from %+v", schemas)
	}
	sources := raw["sourceTypes"].([]string)
	if len(sources) != 2 || sources[0] != "Movie" || sources[1] != "TVSeries" {
		t.Fatalf("sourceTypes = %v, want [Movie TVSeries]", sources)
	}
	targets := raw["targetTypes"].([]string)
	if len(targets) != 1 || targets[0] != "Person" {
		t.Fatalf("targetTypes = %v, want [Person]", targets)
	}
	if raw["description"] != "actor in film" {
		t.Fatalf("description = %v, want the first definition's", raw["description"])
	}
}
