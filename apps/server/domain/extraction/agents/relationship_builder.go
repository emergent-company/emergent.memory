// Package agents provides ADK-based extraction agents for entity and relationship extraction.
package agents

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/agent/llmagent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"

	"github.com/emergent-company/emergent.memory/pkg/adk"
)

// emptyRelationshipOutput is the synthetic model answer used when a document
// produced no entities: a valid, empty relationship list. Returning it from a
// before-model callback skips the model call entirely, so an entity-free
// document is a deterministic no-op for the relationship phase (#1793) instead
// of a prompt the model has to answer (and can fail to answer).
const emptyRelationshipOutput = `{"relationships":[]}`

// RelationshipBuilderConfig holds configuration for the relationship builder agent.
type RelationshipBuilderConfig struct {
	Model          model.LLM
	GenerateConfig *genai.GenerateContentConfig
	OutputSchema   *genai.Schema // Optional: dynamic schema from template pack. Falls back to RelationshipExtractionSchema().
	OutputKey      string
	Logger         *slog.Logger
	TraceLogger    TraceLogger
}

// parseEntitiesFromState reads "extracted_entities" from session state in every
// shape it can hold: the processor stores []InternalEntity, while a session
// rehydrated from storage carries the generic []any form. A missing or
// unexpected value is an error (the pipeline cannot build relationships without
// knowing whether there were entities); an empty list is not.
func parseEntitiesFromState(state session.ReadonlyState) ([]InternalEntity, error) {
	entitiesRaw, err := state.Get("extracted_entities")
	if err != nil {
		return nil, fmt.Errorf("extracted_entities is required in session state: %w", err)
	}

	switch e := entitiesRaw.(type) {
	case []InternalEntity:
		return e, nil
	case []any:
		entities := make([]InternalEntity, 0, len(e))
		for _, item := range e {
			data, err := json.Marshal(item)
			if err != nil {
				continue
			}
			var entity InternalEntity
			if err := json.Unmarshal(data, &entity); err == nil {
				entities = append(entities, entity)
			}
		}
		return entities, nil
	default:
		return nil, fmt.Errorf("extracted_entities must be []InternalEntity, got %T", entitiesRaw)
	}
}

// skipModelCallWhenNoEntities is the before-model gate that turns the
// relationship phase into a no-op for an entity-free document (#1793). Zero
// entities is a legitimate extraction outcome — a page of links, a logo list —
// so the phase must complete with zero relationships rather than dead-letter
// the whole job. It returns a synthetic empty relationship list and never calls
// the model; with entities present it returns nil so the normal request runs.
//
// A state-read error deliberately falls through to the instruction provider,
// which reports it with the same message the phase used before this gate.
func skipModelCallWhenNoEntities(log *slog.Logger) llmagent.BeforeModelCallback {
	if log == nil {
		log = slog.Default()
	}
	return func(ctx agent.Context, _ *model.LLMRequest) (*model.LLMResponse, error) {
		entities, err := parseEntitiesFromState(ctx.ReadonlyState())
		if err != nil || len(entities) > 0 {
			return nil, nil
		}
		log.Info("relationship extraction skipped: the document produced no entities",
			slog.String("reason", "no_entities"))
		return &model.LLMResponse{
			Content: genai.NewContentFromText(emptyRelationshipOutput, "model"),
		}, nil
	}
}

// NewRelationshipBuilderAgent creates an ADK agent for relationship extraction.
//
// The agent uses structured output (OutputSchema) to ensure valid JSON.
// Extracted relationships are stored in session state under the OutputKey.
//
// Required session state:
// - extracted_entities: []InternalEntity - entities extracted in previous step
// - document_text: string - the document text for context
//
// Optional session state:
// - relationship_schemas: map[string]RelationshipSchema - relationship type definitions
// - orphan_temp_ids: []string - entity temp_ids that need relationships (for retry)
func NewRelationshipBuilderAgent(cfg RelationshipBuilderConfig) (agent.Agent, error) {
	if cfg.Model == nil {
		return nil, fmt.Errorf("model is required")
	}

	outputKey := cfg.OutputKey
	if outputKey == "" {
		outputKey = "extracted_relationships"
	}

	log := cfg.Logger
	if log == nil {
		log = slog.Default()
	}

	traceLogger := cfg.TraceLogger

	outputSchema := cfg.OutputSchema
	if outputSchema == nil {
		outputSchema = RelationshipExtractionSchema()
	}

	agentCfg := llmagent.Config{
		Name:        "RelationshipBuilder",
		Description: "Builds relationships between extracted entities based on document context",

		Model:                 cfg.Model,
		GenerateContentConfig: cfg.GenerateConfig,
		OutputSchema:          outputSchema,
		OutputKey:             outputKey,

		// Entity-free documents never reach the model: the phase completes with
		// an empty relationship list, which is the same result an answer would
		// produce but without a call that can fail and dead-letter the job.
		BeforeModelCallbacks: []llmagent.BeforeModelCallback{
			skipModelCallWhenNoEntities(log),
		},

		InstructionProvider: func(ctx agent.ReadonlyContext) (string, error) {
			state := ctx.ReadonlyState()

			// Get extracted entities (required)
			entities, err := parseEntitiesFromState(state)
			if err != nil {
				return "", err
			}

			if len(entities) == 0 {
				// Unreachable in the pipeline: the before-model gate returns the
				// empty relationship list first. Kept as an empty instruction so
				// this provider can never fail the phase on a zero-entity
				// document if the gate is ever bypassed (#1793).
				return "", nil
			}

			// Get document text (required)
			documentTextRaw, err := state.Get("document_text")
			if err != nil {
				return "", fmt.Errorf("document_text is required in session state: %w", err)
			}
			documentText, ok := documentTextRaw.(string)
			if !ok || documentText == "" {
				return "", fmt.Errorf("document_text must be a non-empty string")
			}

			// Get optional parameters
			relationshipSchemas := make(map[string]RelationshipSchema)
			if schemasRaw, err := state.Get("relationship_schemas"); err == nil {
				if schemas, ok := schemasRaw.(map[string]RelationshipSchema); ok {
					relationshipSchemas = schemas
				} else if schemasMap, ok := schemasRaw.(map[string]any); ok {
					// Convert from generic map
					for k, v := range schemasMap {
						if schemaMap, ok := v.(map[string]any); ok {
							relationshipSchemas[k] = convertToRelationshipSchema(schemaMap)
						}
					}
				}
			}

			var existingEntities []ExistingEntityContext
			if entitiesRaw, err := state.Get("existing_entities"); err == nil {
				if ents, ok := entitiesRaw.([]ExistingEntityContext); ok {
					existingEntities = ents
				}
			}

			var orphanTempIDs []string
			if orphansRaw, err := state.Get("orphan_temp_ids"); err == nil {
				if orphans, ok := orphansRaw.([]string); ok {
					orphanTempIDs = orphans
				}
			}

			// Build the relationship prompt
			prompt := BuildRelationshipPrompt(
				entities,
				relationshipSchemas,
				documentText,
				existingEntities,
				orphanTempIDs,
			)

			log.Debug("built relationship prompt",
				slog.Int("prompt_length", len(prompt)),
				slog.Int("entity_count", len(entities)),
				slog.Int("schema_count", len(relationshipSchemas)),
				slog.Int("orphan_count", len(orphanTempIDs)),
			)

			if traceLogger != nil {
				traceLogger.LogStageStart("RELATIONSHIP EXTRACTION")
				traceLogger.LogPrompt("RelationshipBuilder", prompt)
			}

			return prompt, nil
		},
	}

	return llmagent.New(agentCfg)
}

// RelationshipBuilderFactory creates relationship builder agents with a shared model factory.
type RelationshipBuilderFactory struct {
	modelFactory *adk.ModelFactory
	log          *slog.Logger
}

// NewRelationshipBuilderFactory creates a new factory for relationship builder agents.
func NewRelationshipBuilderFactory(modelFactory *adk.ModelFactory, log *slog.Logger) *RelationshipBuilderFactory {
	return &RelationshipBuilderFactory{
		modelFactory: modelFactory,
		log:          log,
	}
}

// CreateAgent creates a new relationship builder agent with default (static) schema.
func (f *RelationshipBuilderFactory) CreateAgent(ctx context.Context) (agent.Agent, error) {
	return f.CreateAgentWithSchema(ctx, nil)
}

// CreateAgentWithSchema creates a relationship builder agent with a dynamic schema from template pack.
// If relationshipSchemas is nil or empty, falls back to the static RelationshipExtractionSchema().
func (f *RelationshipBuilderFactory) CreateAgentWithSchema(ctx context.Context, relationshipSchemas map[string]RelationshipSchema) (agent.Agent, error) {
	llm, err := createExtractionModel(ctx, f.modelFactory)
	if err != nil {
		return nil, fmt.Errorf("failed to create LLM model: %w", err)
	}

	var outputSchema *genai.Schema
	if len(relationshipSchemas) > 0 {
		outputSchema = BuildRelationshipSchemaFromMemorySchema(relationshipSchemas)
	}

	return NewRelationshipBuilderAgent(RelationshipBuilderConfig{
		Model:          llm,
		GenerateConfig: f.modelFactory.ExtractionGenerateConfig(),
		OutputSchema:   outputSchema,
		Logger:         f.log,
	})
}

// ParseRelationshipExtractionOutput parses the relationship extraction output from session state.
func ParseRelationshipExtractionOutput(output any) (*RelationshipExtractionOutput, error) {
	result, _, err := ParseRelationshipExtractionOutputWithStats(output)
	return result, err
}

// ParseRelationshipExtractionOutputWithStats is
// ParseRelationshipExtractionOutput plus what a lenient decode had to repair or
// drop. Relationships are best-effort, so a bad element is skipped and counted
// instead of emptying the document's relationship set silently (#1826).
func ParseRelationshipExtractionOutputWithStats(output any) (*RelationshipExtractionOutput, tolerantDecodeStats, error) {
	if output == nil {
		return nil, tolerantDecodeStats{}, fmt.Errorf("output is nil")
	}

	// If it's already the right type, return it
	if result, ok := output.(*RelationshipExtractionOutput); ok {
		return result, tolerantDecodeStats{}, nil
	}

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

	relationships, stats, err := decodeElementArray[ExtractedRelationship](raw, "relationships")
	if err != nil {
		if fromModelString {
			return nil, stats, fmt.Errorf("failed to parse JSON: %w (response=%q)", err, previewModelOutput(raw, 240))
		}
		// Kept distinct from the model-string path: a Go value that marshalled
		// cleanly but does not have the shape of the output type.
		return nil, stats, fmt.Errorf("failed to unmarshal output: %w", err)
	}

	// Zero usable relationships from a non-empty response is a parse failure the
	// caller must see, not a clean empty set: it degrades to no relationships
	// either way, but the warn and the span attribute are the difference between
	// "this document had none" and "we lost them" (#1826).
	if len(relationships) == 0 && stats.Dropped > 0 {
		return nil, stats, fmt.Errorf("model output had %d unusable relationships and no usable ones (response=%q)",
			stats.Dropped, previewModelOutput(raw, 240))
	}

	return &RelationshipExtractionOutput{Relationships: relationships}, stats, nil
}

// convertToRelationshipSchema converts a generic map to RelationshipSchema.
func convertToRelationshipSchema(m map[string]any) RelationshipSchema {
	schema := RelationshipSchema{}

	if name, ok := m["name"].(string); ok {
		schema.Name = name
	}
	if desc, ok := m["description"].(string); ok {
		schema.Description = desc
	}
	if st, ok := m["source_types"].([]any); ok {
		for _, t := range st {
			if s, ok := t.(string); ok {
				schema.SourceTypes = append(schema.SourceTypes, s)
			}
		}
	}
	if tt, ok := m["target_types"].([]any); ok {
		for _, t := range tt {
			if s, ok := t.(string); ok {
				schema.TargetTypes = append(schema.TargetTypes, s)
			}
		}
	}
	if g, ok := m["extraction_guidelines"].(string); ok {
		schema.ExtractionGuidelines = g
	}
	if props, ok := m["properties"].(map[string]any); ok && len(props) > 0 {
		schema.Properties = make(map[string]PropertyDef, len(props))
		for propName, raw := range props {
			if pm, ok := raw.(map[string]any); ok {
				schema.Properties[propName] = PropertyDefFromMap(pm)
			}
		}
	}
	if required, ok := m["required"].([]any); ok {
		for _, item := range required {
			if s, ok := item.(string); ok {
				schema.Required = append(schema.Required, s)
			}
		}
	}

	return schema
}
