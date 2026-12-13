package extraction

import (
	"context"
	"iter"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/adk/v2/model"
	"google.golang.org/genai"
)

// promptRecordingLLM records the prompt a schema generator sends so the test
// can assert on the guidance without a real model call.
type promptRecordingLLM struct {
	response string
	prompt   string
}

func (m *promptRecordingLLM) Name() string { return "prompt-recorder" }

func (m *promptRecordingLLM) GenerateContent(_ context.Context, req *model.LLMRequest, _ bool) iter.Seq2[*model.LLMResponse, error] {
	return func(yield func(*model.LLMResponse, error) bool) {
		for _, content := range req.Contents {
			for _, part := range content.Parts {
				m.prompt += part.Text
			}
		}
		yield(&model.LLMResponse{
			Content: genai.NewContentFromText(m.response, "model"),
		}, nil)
	}
}

// TestGenerateSchemaFromDocumentDeclaresDecisionScopeFields pins the #2030 fix
// for auto-created packs: a type that models a decision must get slots for the
// qualifiers, otherwise extraction has nowhere to put who/when/which case/why.
func TestGenerateSchemaFromDocumentDeclaresDecisionScopeFields(t *testing.T) {
	llm := &promptRecordingLLM{response: `{"types":[{"name":"Decision","description":"A recorded decision","properties":{"scope":{"type":"string","description":"who and what it applies to"}},"required":["scope"]}]}`}
	_, err := GenerateSchemaFromDocument(context.Background(), "doc text", "test", llm)
	require.NoError(t, err)

	for _, want := range []string{
		"scope (who and what it applies to, and who/what it does not)",
		"decided_by",
		"applies_from",
		"reason",
		"exceptions",
	} {
		assert.Contains(t, llm.prompt, want)
	}
}

// TestGenerateSchemaWithRelationshipsDeclaresDecisionScopeFields covers the
// combined object-plus-edge generator used by the remember agent's
// create_rich_combined path.
func TestGenerateSchemaWithRelationshipsDeclaresDecisionScopeFields(t *testing.T) {
	llm := &promptRecordingLLM{response: `{"types":[{"name":"Decision","description":"A recorded decision","properties":{"scope":{"type":"string","description":"who and what it applies to"}},"required":["scope"]}],"relationships":[]}`}
	_, err := GenerateSchemaWithRelationships(context.Background(), "doc text", "test", llm)
	require.NoError(t, err)

	assert.True(t,
		strings.Contains(llm.prompt, "scope (who and what it applies to, and who/what it does not)") &&
			strings.Contains(llm.prompt, "decided_by") &&
			strings.Contains(llm.prompt, "applies_from") &&
			strings.Contains(llm.prompt, "reason") &&
			strings.Contains(llm.prompt, "exceptions"),
		"combined schema prompt must describe decision qualifier fields, got: %s", llm.prompt)
}

// TestEnrichSchemaPropertiesDeclaresDecisionScopeFields covers the enrich path,
// which fills property slots on an existing sparse pack.
func TestEnrichSchemaPropertiesDeclaresDecisionScopeFields(t *testing.T) {
	existing := map[string]any{
		"Decision": map[string]any{
			"type":       "object",
			"properties": nil,
		},
	}
	llm := &promptRecordingLLM{response: `{"Decision":{"description":"A recorded decision","properties":{"scope":{"type":"string","description":"who and what it applies to"}},"required":["scope"]}}`}
	_, err := EnrichSchemaProperties(context.Background(), "doc text", "test", existing, llm)
	require.NoError(t, err)

	for _, want := range []string{
		"scope (who and what it applies to, and who/what it does not)",
		"decided_by",
		"applies_from",
		"reason",
		"exceptions",
	} {
		assert.Contains(t, llm.prompt, want)
	}
}
