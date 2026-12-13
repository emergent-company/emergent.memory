package agents

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestEntityExtractorPromptPreservesScopeAndQualifiers pins the #2030 fix: the
// extractor must be told that a description carries the qualifiers that limit a
// claim (who/when/which case/why), not a shortened version that reads as a
// broader rule.
func TestEntityExtractorPromptPreservesScopeAndQualifiers(t *testing.T) {
	for _, want := range []string{
		"Preserve scope and qualifiers",
		"who or what it applies to, and who or what it does not apply to",
		"when it applies",
		"conditions, exceptions, limits",
		"who decided or stated it",
		"why it was decided",
		"Never widen a statement about one person",
		"Never invent a qualifier the text does not state",
	} {
		assert.Contains(t, EntityExtractorSystemPrompt, want)
	}
}

// TestBuiltEntityPromptDescriptionKeepsQualifiers pins the output-format half of
// the fix. An extraction model follows the field contract it is given, so a
// "brief description" slot invites it to drop everything except the bare rule.
func TestBuiltEntityPromptDescriptionKeepsQualifiers(t *testing.T) {
	prompt := BuildEntityExtractionPrompt(
		"On 2026-12-03 the owner decided the client's repository stays private because it holds the client's method.",
		map[string]ObjectSchema{
			"Decision": {Name: "Decision", Description: "A decision the document records"},
		},
		[]string{"Decision"},
		nil,
	)

	assert.Contains(t, prompt, "keeping scope and qualifiers")
	assert.NotContains(t, prompt, "Brief description")
}

// TestEntityUnpackerPromptKeepsQualifiers pins the first phase of the
// two-phase pipeline: if the unpacker strips the qualifier from a fact, the
// normalizer has nothing left to preserve.
func TestEntityUnpackerPromptKeepsQualifiers(t *testing.T) {
	assert.Contains(t, EntityUnpackerSystemPrompt, "Keep each fact's qualifiers")
	assert.Contains(t, EntityUnpackerSystemPrompt, "must stay scoped")
}

// TestEntityNormalizationPromptKeepsQualifiers pins the second phase, where
// facts are mapped onto declared slots. "Fill what fits, ignore the rest" used
// to read as permission to discard a condition or reason that had no slot.
func TestEntityNormalizationPromptKeepsQualifiers(t *testing.T) {
	prompt := BuildEntityNormalizationPrompt(
		nil,
		map[string]ObjectSchema{
			"Decision": {Name: "Decision", Description: "A decision the document records"},
		},
		[]string{"Decision"},
		nil,
		nil,
	)

	require.Contains(t, prompt, "scoped claim")
	assert.Contains(t, prompt, "keep those qualifiers in the description")
	assert.Contains(t, prompt, "Never widen a scoped fact into a standing rule")
	assert.NotContains(t, prompt, "brief description")
}
