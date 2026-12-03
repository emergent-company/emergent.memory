// Package agents provides ADK-based extraction agents for entity and relationship extraction.
package agents

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/agent/llmagent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/genai"

	"github.com/emergent-company/emergent.memory/pkg/adk"
)

// EntityExtractorConfig holds configuration for the entity extractor agent.
type EntityExtractorConfig struct {
	Model          model.LLM
	GenerateConfig *genai.GenerateContentConfig
	OutputSchema   *genai.Schema // Optional: dynamic schema from template pack. Falls back to EntityExtractionSchema().
	OutputKey      string
	Logger         *slog.Logger
	TraceLogger    TraceLogger
}

// NewEntityExtractorAgent creates an ADK agent for entity extraction.
//
// The agent uses structured output (OutputSchema) to ensure valid JSON.
// Extracted entities are stored in session state under the OutputKey.
func NewEntityExtractorAgent(cfg EntityExtractorConfig) (agent.Agent, error) {
	if cfg.Model == nil {
		return nil, fmt.Errorf("model is required")
	}

	outputKey := cfg.OutputKey
	if outputKey == "" {
		outputKey = "extracted_entities"
	}

	log := cfg.Logger
	if log == nil {
		log = slog.Default()
	}

	traceLogger := cfg.TraceLogger

	outputSchema := cfg.OutputSchema
	if outputSchema == nil {
		outputSchema = EntityExtractionSchema()
	}

	agentCfg := llmagent.Config{
		Name:        "EntityExtractor",
		Description: "Extracts entities from document text with type-specific properties",

		Model:                 cfg.Model,
		GenerateContentConfig: cfg.GenerateConfig,
		OutputSchema:          outputSchema,
		OutputKey:             outputKey,

		InstructionProvider: func(ctx agent.ReadonlyContext) (string, error) {
			state := ctx.ReadonlyState()

			documentTextRaw, err := state.Get("document_text")
			if err != nil {
				return "", fmt.Errorf("document_text is required in session state: %w", err)
			}
			documentText, ok := documentTextRaw.(string)
			if !ok || documentText == "" {
				return "", fmt.Errorf("document_text must be a non-empty string")
			}

			// Get optional parameters
			objectSchemas := make(map[string]ObjectSchema)
			if schemasRaw, err := state.Get("object_schemas"); err == nil {
				if schemas, ok := schemasRaw.(map[string]ObjectSchema); ok {
					objectSchemas = schemas
				} else if schemasMap, ok := schemasRaw.(map[string]any); ok {
					// Convert from generic map
					for k, v := range schemasMap {
						if schemaMap, ok := v.(map[string]any); ok {
							objectSchemas[k] = convertToObjectSchema(schemaMap)
						}
					}
				}
			}

			var allowedTypes []string
			if typesRaw, err := state.Get("allowed_types"); err == nil {
				if types, ok := typesRaw.([]string); ok {
					allowedTypes = types
				}
			}

			var existingEntities []ExistingEntityContext
			if entitiesRaw, err := state.Get("existing_entities"); err == nil {
				if entities, ok := entitiesRaw.([]ExistingEntityContext); ok {
					existingEntities = entities
				}
			}

			// Build the extraction prompt
			prompt := BuildEntityExtractionPrompt(
				documentText,
				objectSchemas,
				allowedTypes,
				existingEntities,
			)

			// Inject per-type hints and negative examples before the document section.
			// These come from SchemaExtractionPrompts.TypeHints / NegativeExamples and
			// give the LLM precise per-type guidance in the high-attention middle zone.
			typeHints, _ := func() (map[string]string, bool) {
				if v, err := state.Get("type_hints"); err == nil {
					if m, ok := v.(map[string]string); ok {
						return m, true
					}
				}
				return nil, false
			}()
			negativeExamples, _ := func() ([]string, bool) {
				if v, err := state.Get("negative_examples"); err == nil {
					if s, ok := v.([]string); ok {
						return s, true
					}
				}
				return nil, false
			}()
			if section := BuildTypeHintsSection(typeHints, negativeExamples); section != "" {
				// Insert before "## Document" so hints appear before the raw text.
				const docMarker = "\n## Document\n"
				if idx := strings.Index(prompt, docMarker); idx >= 0 {
					prompt = prompt[:idx] + section + prompt[idx:]
				} else {
					prompt = prompt + section
				}
			}

			// Append domain guidance if available
			projectContext, _ := func() (string, bool) {
				if v, err := state.Get("project_context"); err == nil {
					if s, ok := v.(string); ok {
						return s, true
					}
				}
				return "", false
			}()
			domainGuidance, _ := func() (string, bool) {
				if v, err := state.Get("domain_guidance"); err == nil {
					if s, ok := v.(string); ok {
						return s, true
					}
				}
				return "", false
			}()
			if section := BuildDomainSection(projectContext, domainGuidance); section != "" {
				prompt = prompt + section
			}

			log.Debug("built entity extraction prompt",
				slog.Int("prompt_length", len(prompt)),
				slog.Int("document_length", len(documentText)),
				slog.Int("schema_count", len(objectSchemas)),
				slog.Int("existing_entity_count", len(existingEntities)),
			)

			if traceLogger != nil {
				traceLogger.LogStageStart("ENTITY EXTRACTION")
				traceLogger.LogPrompt("EntityExtractor", prompt)
			}

			return prompt, nil
		},
	}

	return llmagent.New(agentCfg)
}

// EntityExtractorFactory creates entity extractor agents with a shared model factory.
type EntityExtractorFactory struct {
	modelFactory *adk.ModelFactory
	log          *slog.Logger
}

// NewEntityExtractorFactory creates a new factory for entity extractor agents.
func NewEntityExtractorFactory(modelFactory *adk.ModelFactory, log *slog.Logger) *EntityExtractorFactory {
	return &EntityExtractorFactory{
		modelFactory: modelFactory,
		log:          log,
	}
}

// CreateAgent creates a new entity extractor agent with default (static) schema.
func (f *EntityExtractorFactory) CreateAgent(ctx context.Context) (agent.Agent, error) {
	return f.CreateAgentWithSchema(ctx, nil)
}

// CreateAgentWithSchema creates an entity extractor agent with a dynamic schema from template pack.
// If objectSchemas is nil or empty, falls back to the static EntityExtractionSchema().
func (f *EntityExtractorFactory) CreateAgentWithSchema(ctx context.Context, objectSchemas map[string]ObjectSchema) (agent.Agent, error) {
	llm, err := createExtractionModel(ctx, f.modelFactory)
	if err != nil {
		return nil, fmt.Errorf("failed to create LLM model: %w", err)
	}

	var outputSchema *genai.Schema
	if len(objectSchemas) > 0 {
		outputSchema = BuildEntitySchemaFromMemorySchema(objectSchemas)
	}

	return NewEntityExtractorAgent(EntityExtractorConfig{
		Model:          llm,
		GenerateConfig: f.modelFactory.ExtractionGenerateConfig(),
		OutputSchema:   outputSchema,
		Logger:         f.log,
	})
}

// ParseEntityExtractionOutput parses the entity extraction output from session state.
func ParseEntityExtractionOutput(output any) (*EntityExtractionOutput, error) {
	result, _, err := ParseEntityExtractionOutputWithStats(output)
	return result, err
}

// ParseEntityExtractionOutputWithStats is ParseEntityExtractionOutput plus what a
// lenient decode had to repair or drop. The pipeline logs those counts: without
// them a document that lost one entity looks identical to one that lost them all
// (#1826).
func ParseEntityExtractionOutputWithStats(output any) (*EntityExtractionOutput, tolerantDecodeStats, error) {
	if output == nil {
		return nil, tolerantDecodeStats{}, fmt.Errorf("output is nil")
	}

	// If it's already the right type, return it
	if result, ok := output.(*EntityExtractionOutput); ok {
		return result, tolerantDecodeStats{}, nil
	}

	// A raw model string and a re-marshalled value are decoded the same way —
	// element by element — so one malformed entity costs itself, not the
	// document.
	var raw string
	fromModelString := false
	switch v := output.(type) {
	case string:
		raw = v
		fromModelString = true
	default:
		data, err := json.Marshal(output)
		if err != nil {
			return nil, tolerantDecodeStats{}, fmt.Errorf("failed to marshal output: %w", err)
		}
		raw = string(data)
	}

	entities, stats, err := decodeElementArray[ExtractedEntity](raw, "entities")
	if err != nil {
		if fromModelString {
			return nil, stats, fmt.Errorf("failed to parse JSON: %w (response=%q)", err, previewModelOutput(raw, 240))
		}
		// Kept distinct from the model-string path: this is a Go value that
		// marshalled cleanly but does not have the shape of the output type.
		return nil, stats, fmt.Errorf("failed to unmarshal output: %w", err)
	}

	// A response that yields no usable entity is a failure the job must retry,
	// never a document to index empty. Two ways to get here with nothing:
	// the model stopped mid-value (truncation), or every element was malformed
	// and skipped. Both previously failed — the second one dead-lettered — and
	// returning an empty success instead would mark the document complete with
	// total_items=0 and no retry.
	if len(entities) == 0 && (stats.Truncated || stats.Dropped > 0) {
		if stats.Dropped > 0 {
			return nil, stats, fmt.Errorf("model output had %d unusable entities and no usable ones (truncated=%t) (response=%q)",
				stats.Dropped, stats.Truncated, previewModelOutput(raw, 240))
		}
		return nil, stats, fmt.Errorf("model output was truncated before any entities were parsed (response=%q)", previewModelOutput(raw, 240))
	}

	return &EntityExtractionOutput{Entities: entities}, stats, nil
}

// convertToObjectSchema converts a generic map to ObjectSchema.
func convertToObjectSchema(m map[string]any) ObjectSchema {
	schema := ObjectSchema{}

	if name, ok := m["name"].(string); ok {
		schema.Name = name
	}
	if desc, ok := m["description"].(string); ok {
		schema.Description = desc
	}
	if props, ok := m["properties"].(map[string]any); ok {
		schema.Properties = make(map[string]PropertyDef)
		for k, v := range props {
			if propMap, ok := v.(map[string]any); ok {
				schema.Properties[k] = PropertyDefFromMap(propMap)
			}
		}
	}
	if req, ok := m["required"].([]any); ok {
		schema.Required = make([]string, 0, len(req))
		for _, r := range req {
			if s, ok := r.(string); ok {
				schema.Required = append(schema.Required, s)
			}
		}
	}

	return schema
}
