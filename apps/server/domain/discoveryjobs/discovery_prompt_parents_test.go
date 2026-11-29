package discoveryjobs

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// parentPromptInput is the fixed input the golden test renders twice: a project
// with registered types that carry a parent, one that sits directly under the
// reserved root, and a pending pack contributing extra names through a map (the
// shape whose iteration order Go randomises).
func parentPromptInput() ([]RegisteredType, *DiscoveredSchemaSnapshot) {
	registered := []RegisteredType{
		{Name: "CreativeWork"},
		{Name: "Dataset", Parent: "CreativeWork"},
		{Name: "Movie", Parent: "CreativeWork"},
		{Name: "Organization", Parent: "Thing"},
		{Name: "Person", Parent: "Thing"},
	}
	current := &DiscoveredSchemaSnapshot{
		UIConfigs: JSONMap{
			"Episode":   map[string]any{"description": "One instalment of a series."},
			"Review":    map[string]any{"description": "A published critique."},
			"Animation": map[string]any{"description": "A filmed artwork."},
			"Screenplay": map[string]any{
				"description": "A script written for the screen.",
			},
			"Studio": map[string]any{"description": "A production company."},
		},
	}
	return registered, current
}

// TestTypeDiscoveryPromptNamesExistingTypeParents is the task 5.2 golden test:
// two runs over the same project state must produce a byte-identical prompt, and
// a registered type that has a parent must show it in the existing-types block
// in the same "(parent: X)" shape the catalogue-hints block uses.
func TestTypeDiscoveryPromptNamesExistingTypeParents(t *testing.T) {
	svc := &Service{log: quietLogger()}

	registered, current := parentPromptInput()
	docs := []DocumentContent{{Filename: "cast.md", Content: "A movie cast."}}

	first := svc.buildTypeDiscoveryPrompt(docs, "film production", 10,
		buildExistingTypes(registered, current), nil)
	second := svc.buildTypeDiscoveryPrompt(docs, "film production", 10,
		buildExistingTypes(registered, current), nil)

	require.Equal(t, first, second,
		"two runs over the same input must render the same prompt; a difference means something iterated a map")

	// The registered entries are rendered in the order the query returns
	// (type name ascending), each with its parent where it has one. A pack name
	// has no parent yet, so it is rendered bare.
	wantBlock := `The knowledge base already tracks these entity types. Reuse one of these names when the documents describe the same kind of entity; only propose a NEW type name for a genuinely new kind of entity:
- CreativeWork
- Dataset (parent: CreativeWork)
- Movie (parent: CreativeWork)
- Organization
- Person
- Animation: A filmed artwork.
- Episode: One instalment of a series.
- Review: A published critique.
- Screenplay: A script written for the screen.
- Studio: A production company.
`
	require.Contains(t, first, wantBlock,
		"the existing-types block must list each type with its parent, in name order")

	// The reserved root is implicit and never a registry row (design D3), so it
	// must not be offered as a parent the model can copy into a proposal.
	require.NotContains(t, first, "(parent: Thing)",
		"a type directly under the reserved root renders no parent")
	require.NotContains(t, first, "(parent: thing)",
		"the root is dropped in any spelling")
}

// TestExistingTypesCarryRegisteredParent pins the mapping itself without going
// through the prompt: a registered type keeps its parent, a NULL (or root) parent
// becomes the empty string, and a pack-only name gets neither description-less
// parent nor a parent invented for it.
func TestExistingTypesCarryRegisteredParent(t *testing.T) {
	existing := buildExistingTypes([]RegisteredType{
		{Name: "Movie", Parent: "CreativeWork"},
		{Name: "Person"},
		{Name: "Organization", Parent: "Thing"},
	}, &DiscoveredSchemaSnapshot{
		UIConfigs: JSONMap{"Trailer": map[string]any{"description": "A short promo."}},
	})

	byName := make(map[string]ExistingType, len(existing))
	for _, e := range existing {
		byName[e.Name] = e
	}
	require.Equal(t, "CreativeWork", byName["Movie"].Parent)
	require.Equal(t, "", byName["Person"].Parent, "a NULL parent is a child of the root")
	require.Equal(t, "", byName["Organization"].Parent, "the root is dropped, not named")
	require.Equal(t, "", byName["Trailer"].Parent, "a pack-only name has no edge yet")
	require.Equal(t, "A short promo.", byName["Trailer"].Description)
}

// TestTypeDiscoveryPromptParentDoesNotInviteAParentChoice pins the requirement
// bound: the prompt shows existing parents as context but never asks the model to
// choose one. The catalogue supplies a discovered type's edge
// (applyCatalogParents); the model's output shape has no parent field.
func TestTypeDiscoveryPromptParentDoesNotInviteAParentChoice(t *testing.T) {
	svc := &Service{log: quietLogger()}
	registered, current := parentPromptInput()
	prompt := svc.buildTypeDiscoveryPrompt(nil, "film production", 10,
		buildExistingTypes(registered, current), nil)

	require.NotContains(t, strings.ToLower(prompt), "choose a parent",
		"the prompt must not invite the model to pick a parent")
	require.NotContains(t, prompt, `"parent":`,
		"the model's output shape must not gain a parent field")
}
