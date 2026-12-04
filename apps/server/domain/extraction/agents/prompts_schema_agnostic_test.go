package agents

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// staticPromptVocabulary is the vocabulary a static, schema-independent prompt
// must never name. Every entry here was either emitted as an unknown_type on a
// real project (issue #1807 measured `Event`, `attended`, `communicated_with`,
// `Strategy`) or is demo/genealogy vocabulary an earlier revision wrote into
// both prompts. The declared type list is the only vocabulary the model may be
// offered, so a name that survives in the static text is a name the model can
// reach for when the project never declared it — and every such reach becomes a
// quarantine row rather than a graph row.
var staticPromptVocabulary = []string{
	"Event",
	"Strategy",
	"Character",
	"Message",
	"Person",
	"Place",
	"Organization",
	"communicated_with",
	"traveled_with",
	"takes_place_in",
	"TRAVELS_TO",
	"MEMBER_OF",
	"attended",
	"Ephrathites",
	"Monica",
	"Javu",
	"Bethlehem",
	"John the Apostle",
	"Jerusalem",
}

// TestStaticExtractionPromptsNameNoConcreteTypes pins the first half of the
// #1807 fix: the two prompts prepended to every project's schema are
// type-agnostic. Without this, a Friends/genealogy example in the static text
// overrides the declared type list ("Extract ONLY these types") and the model
// emits names the project does not have.
func TestStaticExtractionPromptsNameNoConcreteTypes(t *testing.T) {
	prompts := map[string]string{
		"EntityExtractorSystemPrompt":     EntityExtractorSystemPrompt,
		"RelationshipBuilderSystemPrompt": RelationshipBuilderSystemPrompt,
	}

	for name, prompt := range prompts {
		for _, banned := range staticPromptVocabulary {
			assert.NotContains(t, prompt, banned,
				"%s must not name %q: the project's declared schema is the only vocabulary", name, banned)
		}
	}
}

// neutralSchemas returns a schema whose type and relationship names have
// nothing to do with the demo corpora the static prompts used to describe, so
// the built prompt can be checked for leaked vocabulary.
func neutralSchemas() (map[string]ObjectSchema, map[string]RelationshipSchema) {
	objectSchemas := map[string]ObjectSchema{
		"Widget":  {Name: "Widget", Description: "A manufactured widget"},
		"Plant":   {Name: "Plant", Description: "A production plant"},
		"Process": {Name: "Process", Description: "A manufacturing process"},
	}
	relationshipSchemas := map[string]RelationshipSchema{
		"PRODUCED_AT": {Name: "PRODUCED_AT", Description: "A widget is produced at a plant"},
		"PART_OF":     {Name: "PART_OF", Description: "A process is part of a plant"},
	}
	return objectSchemas, relationshipSchemas
}

// TestBuiltExtractionPromptsCarryOnlyDeclaredVocabulary is the second half of
// the #1807 fix: with a schema that declares none of the old demo names, the
// built prompts contain the declared names and none of the banned ones.
func TestBuiltExtractionPromptsCarryOnlyDeclaredVocabulary(t *testing.T) {
	objectSchemas, relationshipSchemas := neutralSchemas()

	entityPrompt := BuildEntityExtractionPrompt(
		"The widget line runs at the north plant.",
		objectSchemas,
		nil,
		nil,
	)
	relationshipPrompt := BuildRelationshipPrompt(
		[]InternalEntity{
			{TempID: "widget_a", Name: "Widget A", Type: "Widget"},
			{TempID: "plant_north", Name: "North Plant", Type: "Plant"},
		},
		relationshipSchemas,
		"The widget line runs at the north plant.",
		nil,
		nil,
	)

	for _, typeName := range []string{"Widget", "Plant", "Process"} {
		assert.Contains(t, entityPrompt, typeName, "declared object type must be rendered")
	}
	for _, typeName := range []string{"PRODUCED_AT", "PART_OF"} {
		assert.Contains(t, relationshipPrompt, typeName, "declared relationship type must be rendered")
	}

	for name, prompt := range map[string]string{
		"entity":       entityPrompt,
		"relationship": relationshipPrompt,
	} {
		for _, banned := range staticPromptVocabulary {
			assert.NotContains(t, prompt, banned,
				"built %s prompt must not leak undeclared vocabulary %q", name, banned)
		}
	}
}

// TestBuiltExtractionPromptsCloseWithClosestDeclaredTypeRule pins the explicit
// closing rule from #1807: the prompt says "Extract ONLY these types" but then
// names shapes, so a document that genuinely needs something else must be told
// to map it onto the closest declared type rather than invent a name.
func TestBuiltExtractionPromptsCloseWithClosestDeclaredTypeRule(t *testing.T) {
	objectSchemas, relationshipSchemas := neutralSchemas()

	entityPrompt := BuildEntityExtractionPrompt("Document.", objectSchemas, nil, nil)
	relationshipPrompt := BuildRelationshipPrompt(
		[]InternalEntity{{TempID: "widget_a", Name: "Widget A", Type: "Widget"}},
		relationshipSchemas,
		"Document.",
		nil,
		nil,
	)

	const fallback = "closest declared type"
	require.Contains(t, entityPrompt, fallback)
	require.Contains(t, relationshipPrompt, fallback)

	// In the built entity prompt the rule follows the declared list, not
	// precedes it (a rule the model reads before the vocabulary is one the
	// vocabulary can still override).
	assert.Less(t, strings.Index(entityPrompt, "Extract ONLY these types:"),
		strings.Index(entityPrompt, "do not invent a type name"))

	// The relationship prompt ends its type section with the same instruction,
	// after every declared type has been rendered.
	assert.Less(t, strings.Index(relationshipPrompt, "PRODUCED_AT"),
		strings.Index(relationshipPrompt, "Use ONLY the relationship types listed above"))
	assert.Less(t, strings.Index(relationshipPrompt, "PART_OF"),
		strings.Index(relationshipPrompt, "Use ONLY the relationship types listed above"))

	assert.Contains(t, entityPrompt, "do not invent a type name")
	assert.Contains(t, relationshipPrompt, "do not invent a relationship type name")
}
