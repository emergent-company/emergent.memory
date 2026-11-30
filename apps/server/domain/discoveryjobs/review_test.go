package discoveryjobs

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestExtensionReviewSplitsAddedAndChanged pins the review's split rule: the
// candidate row stores only the parts of a proposal the registered type does not
// carry, so each proposed property is compared with the registered declaration —
// absent means "would add", present with a different definition means "would
// change", and an identical one appears on neither side.
func TestExtensionReviewSplitsAddedAndChanged(t *testing.T) {
	registered := []RegisteredType{{
		Name: "Organization",
		Definition: json.RawMessage(`{"type":"object","properties":{
			"name":{"type":"string"},
			"title":{"type":"string"}
		}}`),
	}}
	candidates := []*DiscoveryTypeCandidate{{
		TypeName: "Organization",
		InferredSchema: JSONMap{
			// Absent from the declaration.
			"founded": JSONMap{"type": "number"},
			// Declared, but narrower here.
			"name": JSONMap{"type": "string", "maxLength": float64(80)},
			// Declared identically: neither added nor changed.
			"title": JSONMap{"type": "string"},
		},
		RequiredProperties: JSONArray{"email"},
		Confidence:         0.9,
		ExtractionContext:  strPtr(`Candidate extension of Organization: proposal "Organisation" differs from the registered definition: adds properties founded`),
	}}

	out := extensionReview(candidates, registered)
	require.Len(t, out, 1)
	require.Equal(t, "Organization", out[0].TypeName)
	require.Equal(t, []string{"founded"}, out[0].Added)
	require.Equal(t, []string{"name"}, out[0].Changed)
	require.Equal(t, []string{"email"}, out[0].Required)
	require.False(t, out[0].DefinitionOnly)
	require.Equal(t, float32(0.9), out[0].Confidence)
	require.Equal(t, []string{`Candidate extension of Organization: proposal "Organisation" differs from the registered definition: adds properties founded`}, out[0].Reasons)
}

// TestExtensionReviewMergesTheSameTypeAcrossRows pins one row per extended type:
// a type can be proposed more than once (one row per proposal), and a reviewer
// reading the page wants the union of what those rows would change, not the same
// type repeated.
func TestExtensionReviewMergesTheSameTypeAcrossRows(t *testing.T) {
	registered := []RegisteredType{{
		Name:       "Organization",
		Definition: json.RawMessage(`{"properties":{"name":{"type":"string"}}}`),
	}}
	candidates := []*DiscoveryTypeCandidate{
		{
			// A different spelling of the same type: the rows merge by folded name.
			TypeName:       "organization ",
			InferredSchema: JSONMap{"founded": JSONMap{"type": "number"}},
			Confidence:     0.4,
		},
		{
			TypeName:       "Organization",
			InferredSchema: JSONMap{"headcount": JSONMap{"type": "integer"}},
			Confidence:     0.8,
		},
	}

	out := extensionReview(candidates, registered)
	require.Len(t, out, 1)
	require.Equal(t, "organization", out[0].TypeName, "the first row's spelling names the merged entry")
	require.Equal(t, []string{"founded", "headcount"}, out[0].Added)
	require.Equal(t, float32(0.8), out[0].Confidence, "the strongest row's confidence is kept")
}

// TestExtensionReviewMarksADefinitionOnlyProposal pins the honest fallback: a
// row with no property difference at all describes a type-level change, and the
// page says so instead of rendering an empty extension.
func TestExtensionReviewMarksADefinitionOnlyProposal(t *testing.T) {
	out := extensionReview(
		[]*DiscoveryTypeCandidate{{
			TypeName:       "Organization",
			InferredSchema: JSONMap{},
			Confidence:     0.5,
		}},
		[]RegisteredType{{Name: "Organization", Definition: json.RawMessage(`{"properties":{}}`)}},
	)
	require.Len(t, out, 1)
	require.True(t, out[0].DefinitionOnly)
	require.Empty(t, out[0].Added)
	require.Empty(t, out[0].Changed)
	require.Empty(t, out[0].Required)
}

// TestExtensionReviewUnreadableDeclarationReadsAsAdded pins the fail-loud
// direction: a registered definition this read cannot parse yields no known
// properties, so every proposed property reads as added. The reviewer sees a
// proposal in full rather than a silently empty one.
func TestExtensionReviewUnreadableDeclarationReadsAsAdded(t *testing.T) {
	out := extensionReview(
		[]*DiscoveryTypeCandidate{{
			TypeName:       "Organization",
			InferredSchema: JSONMap{"name": JSONMap{"type": "string"}},
			Confidence:     0.5,
		}},
		[]RegisteredType{{Name: "Organization", Definition: json.RawMessage(`not json`)}},
	)
	require.Len(t, out, 1)
	require.Equal(t, []string{"name"}, out[0].Added)
	require.Empty(t, out[0].Changed)
}

// TestExtensionReviewOrdersByTypeName pins a stable read: the page lists
// extended types by name, so two reads of the same rows render the same page.
func TestExtensionReviewOrdersByTypeName(t *testing.T) {
	out := extensionReview(
		[]*DiscoveryTypeCandidate{
			{TypeName: "Zebra", InferredSchema: JSONMap{"a": JSONMap{"type": "string"}}},
			{TypeName: "Account", InferredSchema: JSONMap{"b": JSONMap{"type": "string"}}},
		},
		nil,
	)
	require.Len(t, out, 2)
	require.Equal(t, "Account", out[0].TypeName)
	require.Equal(t, "Zebra", out[1].TypeName)
}
