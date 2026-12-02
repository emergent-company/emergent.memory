package discoveryjobs

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func fakeComplete(resp string) func(context.Context, string) (string, error) {
	return func(context.Context, string) (string, error) { return resp, nil }
}

func TestClassifierTypeSimilarityResolve(t *testing.T) {
	m := NewClassifierTypeSimilarity(fakeComplete(
		`{"matches":[{"type":"Company","same_as":"Organization","confidence":0.95},{"type":"Location","same_as":null,"confidence":1.0}]}`),
		0.90, quietLogger())

	matches, err := m.Resolve(context.Background(),
		[]DiscoveredType{{TypeName: "Company"}, {TypeName: "Location"}},
		[]ExistingType{{Name: "Organization"}})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if matches["Company"] != "Organization" {
		t.Fatalf("Company match = %q, want Organization", matches["Company"])
	}
	if _, ok := matches["Location"]; ok {
		t.Fatalf("Location must not match (same_as null)")
	}
}

func TestClassifierTypeSimilarityBelowThreshold(t *testing.T) {
	m := NewClassifierTypeSimilarity(fakeComplete(
		`{"matches":[{"type":"Company","same_as":"Organization","confidence":0.7}]}`),
		0.90, quietLogger())

	matches, err := m.Resolve(context.Background(),
		[]DiscoveredType{{TypeName: "Company"}}, []ExistingType{{Name: "Organization"}})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if len(matches) != 0 {
		t.Fatalf("low confidence must not match, got %v", matches)
	}
}

func TestClassifierTypeSimilarityRejectsHallucinatedExisting(t *testing.T) {
	// The model returns an existing name that is not in the comparison set.
	m := NewClassifierTypeSimilarity(fakeComplete(
		`{"matches":[{"type":"Company","same_as":"Zorg","confidence":0.99}]}`),
		0.90, quietLogger())

	matches, err := m.Resolve(context.Background(),
		[]DiscoveredType{{TypeName: "Company"}}, []ExistingType{{Name: "Organization"}})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if len(matches) != 0 {
		t.Fatalf("hallucinated existing name must be ignored, got %v", matches)
	}
}

func TestBuildTypeClassificationPromptDeterministic(t *testing.T) {
	discovered := []DiscoveredType{
		{TypeName: "Location", Description: "a place"},
		{TypeName: "Character", Description: "a character"},
	}
	existing := []ExistingType{{Name: "Person", Description: "a person"}}
	a := buildTypeClassificationPrompt(discovered, existing)
	b := buildTypeClassificationPrompt(discovered, existing)
	if a != b {
		t.Fatal("prompt must be deterministic for the same inputs")
	}
}

// TestBuildTypeClassificationPromptKeepsCharacterAndPersonDistinct pins that
// the prompt keeps Character (fictional) and Person (real) distinct: the
// same-concept example must not cite them and the prompt must call the
// distinction out. A match adopts the canonical schema, so a bad example would
// collapse real people into fictional characters.
func TestBuildTypeClassificationPromptKeepsCharacterAndPersonDistinct(t *testing.T) {
	prompt := buildTypeClassificationPrompt(
		[]DiscoveredType{{TypeName: "Character", Description: "a fictional persona"}},
		[]ExistingType{{Name: "Person", Description: "a real human being"}})

	if strings.Contains(prompt, `"Character" and "Person" for a human`) {
		t.Fatal("prompt must not cite Character/Person as an example of the same concept")
	}
	if !strings.Contains(prompt, `"Company" and "Organization"`) {
		t.Fatal("prompt must keep a taxonomy-aligned same-concept example")
	}
	if !strings.Contains(prompt, "A fictional character is NOT a real human being") {
		t.Fatal("prompt must state that a fictional character is not a real human being")
	}
}

type fakeTypeSimilarity struct{ mapping map[string]string }

func (f *fakeTypeSimilarity) Resolve(_ context.Context, discovered []DiscoveredType, _ []ExistingType) (map[string]string, error) {
	out := map[string]string{}
	for _, d := range discovered {
		if m, ok := f.mapping[d.TypeName]; ok {
			out[d.TypeName] = m
		}
	}
	return out, nil
}

func TestMergeSemanticallySimilarTypes(t *testing.T) {
	svc := &Service{typeSimilarity: &fakeTypeSimilarity{mapping: map[string]string{"Company": "Organization"}}, log: quietLogger()}
	types := []DiscoveredType{
		{TypeName: "Company", Description: "a company in the story"},
		{TypeName: "Location", Description: "a place"},
	}
	out := svc.mergeSemanticallySimilarTypes(context.Background(), types, []string{"Organization"}, nil)
	if out[0].TypeName != "Organization" {
		t.Fatalf("Company was not merged onto Organization, got %q", out[0].TypeName)
	}
	if out[1].TypeName != "Location" {
		t.Fatalf("Location should stay, got %q", out[1].TypeName)
	}
}

func TestMergeSemanticallySimilarTypesSpellingWins(t *testing.T) {
	svc := &Service{typeSimilarity: &fakeTypeSimilarity{mapping: map[string]string{"Person": "Organization"}}, log: quietLogger()}
	out := svc.mergeSemanticallySimilarTypes(context.Background(),
		[]DiscoveredType{{TypeName: "Person"}}, []string{"Person"}, nil)
	if out[0].TypeName != "Person" {
		t.Fatalf("spelling match must stay, got %q", out[0].TypeName)
	}
}

func TestMergeSemanticallySimilarTypesNilResolver(t *testing.T) {
	svc := &Service{log: quietLogger()} // typeSimilarity nil
	out := svc.mergeSemanticallySimilarTypes(context.Background(),
		[]DiscoveredType{{TypeName: "Character"}}, []string{"Person"}, nil)
	if out[0].TypeName != "Character" {
		t.Fatalf("nil resolver must be a no-op, got %q", out[0].TypeName)
	}
}

func TestMergeSemanticallySimilarTypesAdoptsTaxonomySchema(t *testing.T) {
	svc := &Service{
		typeSimilarity: &fakeTypeSimilarity{mapping: map[string]string{"Company": "Organization"}},
		taxonomy: []ExistingType{{
			Name:        "Organization",
			Description: "A company, institution or other organized group named in the content",
			Tags:        []string{"organization", "company"},
			Properties:  map[string]any{"name": map[string]any{"type": "string"}},
			Required:    []string{"name"},
		}},
		log: quietLogger(),
	}

	out := svc.mergeSemanticallySimilarTypes(context.Background(),
		[]DiscoveredType{{TypeName: "Company", Description: "a company", Properties: map[string]any{"foo": "bar"}}},
		nil, nil)

	got := out[0]
	if got.TypeName != "Organization" {
		t.Fatalf("renamed to %q, want Organization", got.TypeName)
	}
	if got.Description != "A company, institution or other organized group named in the content" {
		t.Fatalf("description not adopted: %q", got.Description)
	}
	if _, ok := got.Properties["name"]; !ok {
		t.Fatalf("properties not adopted: %v", got.Properties)
	}
	if len(got.RequiredProperties) != 1 || got.RequiredProperties[0] != "name" {
		t.Fatalf("required not adopted: %v", got.RequiredProperties)
	}
}

// TestMergeSemanticallySimilarTypesInstalledTypeKeepsOwnSchema pins that a
// project type that is already installed under a taxonomy name is authoritative:
// the classifier match is a rename, so it must not replace the proposal's
// description/properties/required with the taxonomy schema. What happens to a
// property the project's declaration does not carry is reconcile's decision, not
// the classifier's: the follow-through assertions below show `founded` refused at
// the pack and reported as an extension of Organization (task 5.4).
func TestMergeSemanticallySimilarTypesInstalledTypeKeepsOwnSchema(t *testing.T) {
	svc := &Service{
		typeSimilarity: &fakeTypeSimilarity{mapping: map[string]string{"Studio": "Organization"}},
		taxonomy: []ExistingType{{
			Name:        "Organization",
			Description: "taxonomy description",
			Properties:  map[string]any{"name": map[string]any{"type": "string"}},
			Required:    []string{"name"},
		}},
		log: quietLogger(),
	}
	registeredRows := []RegisteredType{{
		Name:       "Organization",
		Definition: json.RawMessage(`{"type":"object","required":["name"],"properties":{"name":{"type":"string"}}}`),
	}}
	// The classifier is handed names only — its prompt has never carried a parent
	// hint — so the merge call takes the names and reconcile takes the rows.
	registeredNames := registeredTypeNames(registeredRows)

	out := svc.mergeSemanticallySimilarTypes(context.Background(),
		[]DiscoveredType{{
			TypeName:    "Studio",
			Description: "the project's own description",
			Properties:  map[string]any{"founded": map[string]any{"type": "number"}},
		}},
		registeredNames, nil)

	got := out[0]
	if got.TypeName != "Organization" {
		t.Fatalf("renamed to %q, want Organization", got.TypeName)
	}
	if got.Description != "the project's own description" {
		t.Fatalf("installed type must keep its description, got %q", got.Description)
	}
	if _, ok := got.Properties["name"]; ok {
		t.Fatalf("installed type must not inherit taxonomy properties: %v", got.Properties)
	}
	if _, ok := got.Properties["founded"]; !ok {
		t.Fatalf("the classifier keeps the proposal's payload for reconcile to judge: %v", got.Properties)
	}
	if len(got.RequiredProperties) != 0 {
		t.Fatalf("installed type must not inherit taxonomy required, got %v", got.RequiredProperties)
	}

	reconciled := svc.reconcileDiscoveredSchema(registeredRows, nil, out, nil)
	organization := reconciled.ObjectTypeSchemas["Organization"].(map[string]any)
	properties := organization["properties"].(map[string]any)
	if _, ok := properties["founded"]; ok {
		t.Fatalf("the pack must carry the registered definition, not the proposal's: %v", properties)
	}
	if _, ok := properties["name"]; !ok {
		t.Fatalf("the pack must carry the registered definition's name: %v", properties)
	}
	if len(reconciled.Extensions) != 1 {
		t.Fatalf("a redefinition must be reported once, got %d", len(reconciled.Extensions))
	}
	extension := reconciled.Extensions[0]
	if extension.ExtendsType != "Organization" || extension.ProposedName != "Studio" {
		t.Fatalf("extension = %+v, want Studio extending Organization", extension)
	}
	if len(extension.AddedProperties) != 1 || extension.AddedProperties[0] != "founded" {
		t.Fatalf("extension added properties = %v, want [founded]", extension.AddedProperties)
	}
}

// TestMergeSemanticallySimilarTypesDeepCopiesTaxonomySchema pins that adopting a
// taxonomy schema copies it: mutating the per-run discovered type must never
// corrupt the process-lived canonical taxonomy for later runs.
func TestMergeSemanticallySimilarTypesDeepCopiesTaxonomySchema(t *testing.T) {
	taxonomyProps := map[string]any{
		"name": map[string]any{"type": "string"},
		"tags": []any{"organization", "company"},
	}
	svc := &Service{
		typeSimilarity: &fakeTypeSimilarity{mapping: map[string]string{"Studio": "Organization"}},
		taxonomy: []ExistingType{{
			Name:       "Organization",
			Properties: taxonomyProps,
			Required:   []string{"name"},
		}},
		log: quietLogger(),
	}

	out := svc.mergeSemanticallySimilarTypes(context.Background(),
		[]DiscoveredType{{TypeName: "Studio"}}, nil, nil)

	out[0].Properties["name"].(map[string]any)["type"] = "number"
	out[0].Properties["tags"].([]any)[0] = "mutated"
	out[0].Properties["extra"] = true
	out[0].RequiredProperties[0] = "mutated"

	if got := taxonomyProps["name"].(map[string]any)["type"]; got != "string" {
		t.Fatalf("nested taxonomy property was aliased, got %v", got)
	}
	if got := taxonomyProps["tags"].([]any)[0]; got != "organization" {
		t.Fatalf("nested taxonomy slice was aliased, got %v", got)
	}
	if _, ok := taxonomyProps["extra"]; ok {
		t.Fatal("taxonomy map gained a key through the adopted copy")
	}
	if got := svc.taxonomy[0].Required[0]; got != "name" {
		t.Fatalf("taxonomy required slice was aliased, got %q", got)
	}
}

// TestTaxonomyUIStyle pins the curated taxonomy UI accent lookup used when a
// discovered type adopts a canonical taxonomy type.
func TestTaxonomyUIStyle(t *testing.T) {
	s := &Service{taxonomy: []ExistingType{
		{Name: "Movie", Icon: "tabler--movie", Color: "#DB2777"},
	}}
	icon, color, ok := s.taxonomyUIStyle("Movie")
	if !ok || icon != "tabler--movie" || color != "#DB2777" {
		t.Fatalf("taxonomyUIStyle(Movie) = %q, %q, %v", icon, color, ok)
	}
	if _, _, ok := s.taxonomyUIStyle("Nope"); ok {
		t.Fatal("taxonomyUIStyle(Nope) = ok, want not ok")
	}
}

// recordingTypeSimilarity records the candidate set the classifier is offered,
// so a test can assert the catalog resolution narrowed it.
type recordingTypeSimilarity struct {
	mapping     map[string]string
	gotExisting []string
}

func (f *recordingTypeSimilarity) Resolve(_ context.Context, discovered []DiscoveredType, existing []ExistingType) (map[string]string, error) {
	f.gotExisting = f.gotExisting[:0]
	for _, e := range existing {
		f.gotExisting = append(f.gotExisting, e.Name)
	}
	out := map[string]string{}
	for _, d := range discovered {
		if m, ok := f.mapping[d.TypeName]; ok {
			out[d.TypeName] = m
		}
	}
	return out, nil
}

// TestMergeSemanticallySimilarTypesNarrowsCatalogCandidates pins that the
// catalog's lexical resolution narrows the taxonomy offered to the classifier to
// the types that actually resemble a discovered name, instead of the whole
// catalog.
func TestMergeSemanticallySimilarTypesNarrowsCatalogCandidates(t *testing.T) {
	rec := &recordingTypeSimilarity{mapping: map[string]string{"Company": "Organization"}}
	svc := &Service{typeSimilarity: rec, log: quietLogger()}
	svc.SetTaxonomy([]ExistingType{
		{Name: "Organization", Tags: []string{"company", "business"}},
		{Name: "Person", Tags: []string{"human"}},
		{Name: "Recipe", Tags: []string{"food"}},
	}, nil)

	out := svc.mergeSemanticallySimilarTypes(context.Background(),
		[]DiscoveredType{{TypeName: "Company"}}, nil, nil)

	if out[0].TypeName != "Organization" {
		t.Fatalf("Company -> %q, want Organization", out[0].TypeName)
	}
	if len(rec.gotExisting) != 1 || rec.gotExisting[0] != "Organization" {
		t.Fatalf("classifier candidates = %v, want only [Organization]", rec.gotExisting)
	}
}

// TestMergeSemanticallySimilarTypesFallsBackToFullTaxonomy pins that a discovered
// type with no lexical catalog match still sees the full taxonomy, so narrowing
// never costs recall for names the lexical resolver cannot place.
func TestMergeSemanticallySimilarTypesFallsBackToFullTaxonomy(t *testing.T) {
	rec := &recordingTypeSimilarity{}
	svc := &Service{typeSimilarity: rec, log: quietLogger()}
	svc.SetTaxonomy([]ExistingType{
		{Name: "Organization", Tags: []string{"company"}},
		{Name: "Person", Tags: []string{"human"}},
		{Name: "Recipe", Tags: []string{"food"}},
	}, nil)

	svc.mergeSemanticallySimilarTypes(context.Background(),
		[]DiscoveredType{{TypeName: "Zzz"}}, nil, nil)

	if len(rec.gotExisting) != 3 {
		t.Fatalf("classifier candidates = %v, want all 3 taxonomy types (fallback)", rec.gotExisting)
	}
}

// TestRelationshipPhaseSeesCanonicalTypeNames pins the ordering contract the run
// follows: the semantic merge runs before the relationship prompt is built, so
// the relationship phase is offered the canonical type names (and the catalog
// properties a canonical name adopts) instead of the invented near-duplicates
// the type phase started with.
func TestRelationshipPhaseSeesCanonicalTypeNames(t *testing.T) {
	svc := &Service{
		typeSimilarity: &fakeTypeSimilarity{mapping: map[string]string{
			"Company": "Organization",
			"Film":    "Movie",
		}},
		log: quietLogger(),
	}
	svc.SetTaxonomy([]ExistingType{
		{Name: "Organization", Description: "An organization."},
		{
			Name:        "Movie",
			Description: "A film.",
			Properties:  map[string]any{"title": map[string]any{"type": "string"}},
		},
	}, nil)

	merged := svc.mergeSemanticallySimilarTypes(context.Background(),
		[]DiscoveredType{
			{TypeName: "Company", Description: "a company in the story"},
			{TypeName: "Film", Description: "a film in the corpus"},
		},
		[]string{"Organization"}, nil)

	prompt := svc.buildRelationshipDiscoveryPrompt(merged, nil, "test purpose")
	// The installed canonical name stays the endpoint...
	for _, want := range []string{"Organization", "Movie", "properties: title"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("relationship prompt missing %q: %s", want, prompt)
		}
	}
	// ...and the invented names the merge replaced are gone.
	for _, unwanted := range []string{"Company", "Film"} {
		if strings.Contains(prompt, unwanted) {
			t.Fatalf("relationship prompt still offers the invented name %q: %s", unwanted, prompt)
		}
	}
}

// TestMergeSemanticallySimilarTypesKeepsANearNameBelowThreshold pins the
// conservative side of the classifier's threshold through the path a run takes,
// not just the classifier on its own: "Company" is lexically near "Country", the
// classifier answers 0.89 (below the 0.90 line), and the discovered type keeps
// its own name all the way into the pack instead of being quietly re-typed onto
// a curated type it does not mean.
func TestMergeSemanticallySimilarTypesKeepsANearNameBelowThreshold(t *testing.T) {
	svc := &Service{
		typeSimilarity: NewClassifierTypeSimilarity(fakeComplete(
			`{"matches":[{"type":"Company","same_as":"Country","confidence":0.89}]}`),
			0.90, quietLogger()),
		log: quietLogger(),
	}
	registered := []string{"Country"}
	types := []DiscoveredType{{
		TypeName:   "Company",
		Properties: map[string]any{"name": map[string]any{"type": "string"}},
	}}

	merged := svc.mergeSemanticallySimilarTypes(context.Background(), types, registered, nil)
	if len(merged) != 1 || merged[0].TypeName != "Company" {
		t.Fatalf("a sub-threshold match must keep the discovered name, got %+v", typeNames(merged))
	}

	reconciled := svc.reconcileDiscoveredSchema(registeredTypesFromNames(registered), nil, merged, nil)
	if got := typeNames(reconciled.Types); len(got) != 1 || got[0] != "Company" {
		t.Fatalf("the near-name must stay its own type, got %v", got)
	}
	if _, ok := reconciled.ObjectTypeSchemas["Country"]; ok {
		t.Fatalf("the near-name must not be written under the registered type: %v",
			schemaKeys(reconciled.ObjectTypeSchemas))
	}
	definition, ok := reconciled.ObjectTypeSchemas["Company"].(map[string]any)
	if !ok {
		t.Fatalf("Company missing from the pack: %v", schemaKeys(reconciled.ObjectTypeSchemas))
	}
	if _, ok := definition["properties"].(map[string]any)["name"]; !ok {
		t.Fatalf("Company kept its own property: %v", definition["properties"])
	}
}

// capturingTypeSimilarity records the comparison set the classifier is handed, so
// a test can assert on what the production path actually offers the model.
type capturingTypeSimilarity struct{ existing []ExistingType }

func (c *capturingTypeSimilarity) Resolve(_ context.Context, _ []DiscoveredType, existing []ExistingType) (map[string]string, error) {
	c.existing = existing
	return map[string]string{}, nil
}

// TestSemanticClassifierPromptCarriesNoParentHint pins the input the semantic
// classifier is given: names only, exactly as before definitions were threaded
// through the reconcile. A registered type WITH a parent must reach the classifier
// with no parent, and the rendered classification prompt must be byte-identical to
// the one a parent-less entry produces — otherwise threading `[]RegisteredType`
// through this path would silently change model input (and so what merges) for
// discovery runs and for manual finalize.
func TestSemanticClassifierPromptCarriesNoParentHint(t *testing.T) {
	capture := &capturingTypeSimilarity{}
	svc := &Service{typeSimilarity: capture, log: quietLogger()}
	rows := []RegisteredType{{Name: "Movie", Parent: "CreativeWork"}}

	svc.mergeSemanticallySimilarTypes(context.Background(),
		[]DiscoveredType{{TypeName: "Film", Description: "a film"}}, registeredTypeNames(rows), nil)

	if len(capture.existing) != 1 || capture.existing[0].Name != "Movie" {
		t.Fatalf("classifier candidates = %+v, want just Movie", capture.existing)
	}
	if capture.existing[0].Parent != "" {
		t.Fatalf("classifier candidate carries a parent hint it never had: %+v", capture.existing[0])
	}

	discovered := []DiscoveredType{{TypeName: "Film", Description: "a film"}}
	got := buildTypeClassificationPrompt(discovered, capture.existing)
	want := buildTypeClassificationPrompt(discovered, []ExistingType{{Name: "Movie"}})
	if got != want {
		t.Fatalf("classification prompt differs from the parent-less rendering:\n--- got ---\n%s\n--- want ---\n%s", got, want)
	}
	if strings.Contains(got, "[parent:") {
		t.Fatalf("classification prompt must not render a parent hint:\n%s", got)
	}

	// And the entry builder the classifier uses leaves the parent empty even when
	// handed a row that has one through registeredTypesFromNames.
	existing := buildExistingTypes(registeredTypesFromNames([]string{"Movie"}), nil)
	if existing[0].Parent != "" {
		t.Fatalf("buildExistingTypes over names produced a parent: %+v", existing[0])
	}
}
