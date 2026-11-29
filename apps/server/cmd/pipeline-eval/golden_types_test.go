package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/emergent-company/emergent.memory/domain/catalog"
)

// corpusDir is the shipped eval corpus, relative to this package. The manifest's
// golden_types list is the eval's expectation of the vocabulary discovery should
// converge on; nothing keeps the shipped catalogue in step with it unless this
// test does.
const corpusDir = "../../testdata/synth-corpus"

// goldenTypeCatalogueExceptions is the intentional, documented set of golden
// types that have no catalogue type of the same name. An entry is not debt to be
// paid down: it records that the name cannot be modelled as its own type. It may
// only be added with a reason, and an entry whose type now exists — or whose
// name has left the manifest — is a failing test, so the exception cannot rot
// into a hiding place for a missing catalogue batch.
var goldenTypeCatalogueExceptions = map[string]string{
	"Site": "site is an alias owned by two existing types (TouristAttraction and WebSite); " +
		"a Site type would either shadow a word two types already own or be an abstract duplicate with no parent",
}

// TestGoldenTypesHaveCatalogueEntries enforces the one contract the eval corpus
// exists to state: every name in manifest.json's golden_types resolves to a
// catalogue type of that exact name, except the ones documented above. It is an
// inventory check, deliberately separate from the resolver contracts (#1390,
// #1398): it fails when the manifest asks for a type the catalogue never shipped
// (as FundingRound and Technology did), or when a golden type is renamed on one
// side only.
func TestGoldenTypesHaveCatalogueEntries(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(corpusDir, "manifest.json"))
	if err != nil {
		t.Fatalf("read eval corpus manifest: %v", err)
	}
	var m manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("parse eval corpus manifest: %v", err)
	}
	if len(m.GoldenTypes) == 0 {
		t.Fatal("eval corpus manifest declares no golden_types; the contract would be vacuous")
	}

	cat, err := catalog.Load()
	if err != nil {
		t.Fatalf("load catalogue: %v", err)
	}
	catalogueTypes := make(map[string]struct{}, len(cat.Types))
	for _, ty := range cat.Types {
		catalogueTypes[ty.Name] = struct{}{}
	}

	missingAllowed := make(map[string]bool, len(goldenTypeCatalogueExceptions))
	for _, golden := range m.GoldenTypes {
		if _, ok := catalogueTypes[golden]; ok {
			continue
		}
		if _, allowed := goldenTypeCatalogueExceptions[golden]; allowed {
			missingAllowed[golden] = true
			continue
		}
		t.Errorf("golden type %q has no catalogue type of that name; "+
			"add it to the catalogue, rename the manifest entry to the catalogue name, "+
			"or document the exception in goldenTypeCatalogueExceptions", golden)
	}

	for name, reason := range goldenTypeCatalogueExceptions {
		if !missingAllowed[name] {
			if _, exists := catalogueTypes[name]; exists {
				t.Errorf("golden type exception %q now has a catalogue type; remove the exception", name)
				continue
			}
			t.Errorf("golden type exception %q is not a golden type in the manifest; "+
				"remove the stale exception (reason: %s)", name, reason)
		}
	}
}
