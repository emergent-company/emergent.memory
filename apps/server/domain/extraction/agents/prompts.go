// Package agents provides ADK-based extraction agents for entity and relationship extraction.
package agents

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// topLevelObjectFields are the object output's top-level fields. They are
// carried beside `properties` in the entity output format, so the entity
// prompt must not also list them as property slots.
var topLevelObjectFields = map[string]bool{"name": true, "description": true, "type": true}

// DecisionScopeGuidance is the qualifier-preservation rule shared by the
// extraction prompts. A description that drops who/when/which case/why turns a
// scoped one-off decision into a standing rule (#2030): the original said one
// contractor, one client and one repository were off-limits because the
// repository held the client's method, but the object became "Contractors get
// no access to the repository". The rule is appended to the entity extractor
// and restated where the two-phase pipeline turns facts into a description.
const DecisionScopeGuidance = `

## Preserve scope and qualifiers

A description is not a summary. When the document states a rule, decision, instruction, permission or prohibition, carry every qualifier that limits it into the description:
  - who or what it applies to, and who or what it does not apply to
  - which case, project, repository, or object it is about
  - when it applies — the date or period the decision was made or takes effect
  - conditions, exceptions, limits, and explicit non-grants of authority ("this does not authorise ...")
  - who decided or stated it
  - why it was decided, when the text gives a reason

Write the scoped claim, not a generic one: "On <date>, <decider> decided that <who> must not <what> for <which case>, because <reason>" is right; "Contractors get no access to the repository" is wrong when the text names one contractor, one client and one repository. Never widen a statement about one person, one project, or one repository into a rule about a whole class of people or things.

Never invent a qualifier the text does not state, and never drop one it does. If the text gives no date, decider, or reason, leave it out rather than guessing.`

// EntityExtractorSystemPrompt is the base system prompt for entity extraction.
//
// It deliberately names no concrete type. The same static text is prepended to
// every project's prompt regardless of the schema that project installed, so a
// type name written here (an earlier revision offered "Event") invites the model
// to emit a name the project never declared — and the pipeline can only
// quarantine that as unknown_type (#1807). The declared type list and the
// per-type sections are the only vocabulary the model is given.
const EntityExtractorSystemPrompt = `You are a knowledge graph builder. Extract real-world objects from the document — the actual things the text is about, not the lines or messages themselves.

## The right level of abstraction

Extract SEMANTIC OBJECTS — the things that exist in the world the document describes. Which kinds of object are in scope is defined by the declared types in this prompt; the shapes those types can take include:
  - people and other agents, and what is known about them
  - places and locations where things happen or sit
  - occurrences and happenings — things that happened or are happening
  - things and artefacts with an identity of their own
  - organisations, groups and other collectives
  - roles, states, measures and relationships that have their own identity

Do NOT extract the form of the document:
  - NOT individual messages, lines, utterances, or paragraphs as separate entities
  - NOT timestamps or dates as entities (attach them as properties)
  - NOT headers, labels, or structural elements

## Example

The angle-bracket values below are placeholders: substitute a type and a property name declared in this prompt.

Text: "<a sentence or paragraph from the document>"

WRONG — extracting the form of the document:
  {"name": "<the line itself>", "type": "<declared type>"}

RIGHT — extracting the real objects the text is about:
  {"name": "<the object's name in the text>", "type": "<declared type>", "description": "<what the text says about it>", "properties": {"<declared property>": "<value from the text>"}}

## Rules

- Extract ALL distinct real-world objects the document reveals
- Type every object with one of the declared types in this prompt; never invent a type name
- Consolidate: if the same object is mentioned 10 times, create ONE entity with all its facts as properties
- Fill properties exhaustively — everything the document says about this entity goes into properties
- Properties object must NOT contain name, type, or description (those are top-level fields)
- Use only the property field names declared in the schema
- Do NOT fabricate or infer beyond what the text says

## Temporal facts

Attach times/dates as properties on the entity they describe — never create a separate entity for a date:
  - "date": ISO date when exact (e.g. "1994-09-22")
  - "date_raw": original text when approximate (e.g. "yesterday", "three years ago")` + DecisionScopeGuidance

// RelationshipBuilderSystemPrompt is the base system prompt for relationship
// extraction.
//
// Like EntityExtractorSystemPrompt it names no concrete relationship type. The
// text is shared by every project, and an earlier revision's "communicated_with"
// / "attended" / "traveled_with" examples dominated the model's vocabulary even
// when the project's schema declared none of them, so those edges were
// quarantined as unknown_type (#1807). The declared relationship types carry the
// vocabulary; this prompt only describes the shape of a good relationship.
const RelationshipBuilderSystemPrompt = `You are an expert at finding connections in knowledge graphs. Your job is to identify ALL meaningful relationships between entities. Respond with valid JSON.

For EACH relationship you find:
1. Identify the source entity (by temp_id)
2. Identify the target entity (by temp_id)
3. Choose a relationship type from the "Available Relationship Types" section below
4. Provide a description of this specific relationship instance
5. Fill the "properties" object with the attributes the chosen relationship type declares — include every property marked (required) when the document supports it

## CRITICAL RULES

### Completeness is Key
- EVERY entity should have at least one relationship (no orphans!)
- Use the EXACT temp_ids from the entity list
- Create MULTIPLE relationships for the same entity pair if there are different relationship types

### Group Actions Apply to ALL Members
- When the text describes an action taken by a group, create the relationship for EACH member of the group, not one relationship for the group as a whole
- When the text says a group shares a property, apply that property to EACH member
- Resolve pronouns and collective nouns to the individual entities they name

### Type Constraints
- Check the source/target type constraints declared for each relationship type
- Honour them: a type that restricts its source or target to a declared entity type may only connect those types
- Only use the relationship types declared in this prompt; never invent a relationship type name

## RELATIONSHIP DISCOVERY

Work through the entities pairwise. For every meaningful connection the text states or implies, record it with the declared type that best fits:
1. Kinship and family: parent, child, spouse, sibling and other family ties
2. Affiliation and membership: a person or thing belongs to a group, team, organisation or family
3. Residence and origin: where a person or thing is from, or where it lives
4. Travel and movement: a person or thing moves between places
5. Participation: a person takes part in, organises, leads, or witnesses an occurrence or activity
6. Location: an occurrence or object happens at, or sits at, a place
7. Creation, ownership and use: an entity creates, owns, operates, contains, or depends on another
8. Communication and interaction: entities exchange information, work together, or act on each other
9. Documentation: a document describes, references, governs, or is produced by an entity

If a connection matters to the document's meaning but none of the declared types names it, choose the closest declared type rather than inventing a name.`

// ObjectSchema represents a schema for an entity or relationship type.
type ObjectSchema struct {
	Name                 string                 `json:"name"`
	Description          string                 `json:"description,omitempty"`
	Properties           map[string]PropertyDef `json:"properties,omitempty"`
	Required             []string               `json:"required,omitempty"`
	ExtractionGuidelines string                 `json:"extraction_guidelines,omitempty"`
	// Version is the schema pack's version string (e.g. "1.0.0"). Populated by
	// the schema provider so object creation can stamp graph_objects.schema_version.
	Version string `json:"version,omitempty"`
	// ObjectTypeWorkConfig is the per-type object-driven work configuration (P4):
	// boardEnabled, allowed statuses, operational skip-flags, and the per-type
	// failureLimit/retryPolicy overrides. Zero value = unconfigured. Embedded so
	// the flat fields (boardEnabled, skipEmbeddings, ...) promote onto the
	// ObjectSchema itself.
	ObjectTypeWorkConfig
	// Parent is the parent edge the type declares, as the resolved type tree
	// read it: empty when the pack declares none (and the type therefore sits
	// directly under the reserved root). It stays out of the JSON shape because
	// the rendered Ancestors chain already begins with it, so a second field
	// would say the same thing twice.
	Parent string `json:"-"`
	// Ancestors is the resolved ancestor chain, nearest-first, ending at the
	// reserved root when the type descends through it. It is what the effective
	// Properties were merged over.
	//
	// The chain is rendered into the agent extraction prompt as "ancestors"
	// (buildAgentExtractionMessage), so the model learns where a type sits
	// instead of reading every type as a flat sibling (task 6.5,
	// TestBuildAgentExtractionMessage_RendersAncestors). The rendered chain
	// drops the reserved root (promptAncestors): the root is on every chain so
	// it carries no information, it is never offered as a type to produce, and
	// an object write does not refuse a Thing (an unknown type passes through
	// unvalidated), so naming it would invite an object the extractor was never
	// asked for. The field keeps the full chain because the parity gate
	// compares it with the compiled view's.
	Ancestors []string `json:"ancestors,omitempty"`
}

// PropertyDef defines a property in a schema.
//
// Items declares the element schema of an `array` property, mirroring JSON
// Schema (`"items": {"type": "string"}`). It is nil when the schema declares
// none, in which case array elements are stored as supplied.
type PropertyDef struct {
	Type        string       `json:"type"`
	Description string       `json:"description,omitempty"`
	Default     any          `json:"default,omitempty"`
	Items       *PropertyDef `json:"items,omitempty"`
	// Minimum/Maximum bound a number/integer property. They are nil when the
	// schema declares no bound, so 0 stays distinguishable from "unset".
	Minimum *float64 `json:"minimum,omitempty"`
	Maximum *float64 `json:"maximum,omitempty"`
	// Format names a semantic string format (email, phone, country, currency,
	// time). It validates a `type: string` property the same way the matching
	// type does, so the JSON-Schema spelling the authoring guides recommend is
	// not a no-op.
	Format string `json:"format,omitempty"`
	// Enum lists the values a primitive property may take. Write-time
	// validation enforces it after coercion, so `country` still matches "DE"
	// when the caller supplied "de". The extraction prompt renders the same
	// values, so the model is told the constraint the server enforces.
	Enum []any `json:"enum,omitempty"`
}

// promptTypeLabel renders the type the extraction prompt shows for a property.
// An array's declared element type is named ("array of string") so the model
// emits elements of the declared type instead of guessing from the property
// description. The declared `format` and `minimum`/`maximum` bounds are shown
// too: write-time validation enforces them, so a prompt that hid them asked
// the model for a value it could not know was invalid.
func (p PropertyDef) promptTypeLabel() string {
	t := p.Type
	if t == "" {
		t = "string"
	}
	if t == "array" && p.Items != nil && p.Items.Type != "" && p.Items.Type != "array" {
		t = "array of " + p.Items.Type
	}
	var constraints []string
	if p.Format != "" {
		constraints = append(constraints, "format "+p.Format)
	}
	if len(p.Enum) > 0 && p.Type != "array" && p.Type != "object" {
		constraints = append(constraints, "one of: "+formatEnumValues(p.Enum))
	}
	if p.Items != nil && len(p.Items.Enum) > 0 {
		constraints = append(constraints, "elements one of: "+formatEnumValues(p.Items.Enum))
	}
	if p.Minimum != nil {
		constraints = append(constraints, "min "+formatBound(*p.Minimum))
	}
	if p.Maximum != nil {
		constraints = append(constraints, "max "+formatBound(*p.Maximum))
	}
	if len(constraints) > 0 {
		t += ", " + strings.Join(constraints, ", ")
	}
	return t
}

// formatEnumValues renders a property's allowed values for the extraction
// prompt. Plain strings stay unquoted; a string that would be ambiguous in a
// comma-separated list (empty, whitespace or comma) is quoted. Every other
// scalar keeps its JSON spelling so a numeric or boolean enum is unambiguous.
func formatEnumValues(values []any) string {
	parts := make([]string, 0, len(values))
	for _, v := range values {
		if s, ok := v.(string); ok && s != "" && !strings.ContainsAny(s, ", \t\r\n") {
			parts = append(parts, s)
			continue
		}
		if s, ok := v.(string); ok {
			parts = append(parts, strconv.Quote(s))
			continue
		}
		parts = append(parts, fmt.Sprintf("%v", v))
	}
	return strings.Join(parts, ", ")
}

// formatBound renders a numeric bound without an exponent or a trailing ".0",
// which is what a reader of the prompt expects for schema bounds.
func formatBound(v float64) string {
	return strconv.FormatFloat(v, 'f', -1, 64)
}

// propertyListLines renders a type's declared properties as prompt bullet
// lines: one per property, sorted by name so the same schema produces the same
// prompt, naming the declared type (`promptTypeLabel`), the required marking
// and the description. It is the single formatter both the object and the
// relationship sections use.
//
// skipTopLevel drops the object output's top-level fields, which are carried
// beside `properties` rather than inside it. Underscore-prefixed names are
// internal provenance and never rendered.
func propertyListLines(properties map[string]PropertyDef, required []string, skipTopLevel bool) []string {
	if len(properties) == 0 {
		return nil
	}
	requiredSet := make(map[string]struct{}, len(required))
	for _, name := range required {
		requiredSet[name] = struct{}{}
	}
	names := make([]string, 0, len(properties))
	for name := range properties {
		if strings.HasPrefix(name, "_") {
			continue
		}
		if skipTopLevel && topLevelObjectFields[name] {
			continue
		}
		names = append(names, name)
	}
	sort.Strings(names)

	lines := make([]string, 0, len(names))
	for _, name := range names {
		def := properties[name]
		marker := ""
		if _, ok := requiredSet[name]; ok {
			marker = " (required)"
		}
		lines = append(lines, fmt.Sprintf("- `%s` (%s)%s: %s\n", name, def.promptTypeLabel(), marker, def.Description))
	}
	return lines
}

// RelationshipSchema represents a relationship type schema.
type RelationshipSchema struct {
	Name                 string                 `json:"name"`
	Description          string                 `json:"description,omitempty"`
	SourceTypes          []string               `json:"source_types,omitempty"`
	TargetTypes          []string               `json:"target_types,omitempty"`
	ExtractionGuidelines string                 `json:"extraction_guidelines,omitempty"`
	Properties           map[string]PropertyDef `json:"properties,omitempty"`
	Required             []string               `json:"required,omitempty"`
}

// ExistingEntityContext provides context about an existing entity for identity resolution.
type ExistingEntityContext struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	TypeName string `json:"type_name"`
	// Key is the object's stored dedup identity. The prompt renders names and
	// IDs, but the extraction worker uses Key to persist a re-mention under the
	// existing identity even when the model repeats a differently-spelled name
	// (#1074).
	Key         string  `json:"key,omitempty"`
	Description string  `json:"description,omitempty"`
	Similarity  float64 `json:"similarity,omitempty"`
}

// Existing-entity context bounds. They cap what the extraction prompt renders:
// at most ExistingEntityPromptMaxPerType rows per type and
// ExistingEntityPromptMaxTotal rows overall, because a large graph would
// otherwise bloat every prompt. Callers that build an identity-resolution index
// from the same context must trim it with TrimExistingEntitiesForPrompt so the
// ids accepted at persistence are exactly the ones the model was shown (#1123).
const (
	ExistingEntityPromptMaxPerType = 10
	ExistingEntityPromptMaxTotal   = 50
)

// TrimExistingEntitiesForPrompt returns the subset of existing entities that
// BuildEntityExtractionPrompt renders for typesToExtract, in the same type order
// and under the same per-type/total caps. Type names are identifiers, so the
// grouping and comparison are exact.
func TrimExistingEntitiesForPrompt(existing []ExistingEntityContext, typesToExtract []string) []ExistingEntityContext {
	if len(existing) == 0 || len(typesToExtract) == 0 {
		return nil
	}
	byType := make(map[string][]ExistingEntityContext, len(typesToExtract))
	for _, entity := range existing {
		byType[entity.TypeName] = append(byType[entity.TypeName], entity)
	}
	shown := make([]ExistingEntityContext, 0, ExistingEntityPromptMaxTotal)
	for _, typeName := range typesToExtract {
		entities := byType[typeName]
		if len(entities) > ExistingEntityPromptMaxPerType {
			entities = entities[:ExistingEntityPromptMaxPerType]
		}
		for _, entity := range entities {
			if len(shown) >= ExistingEntityPromptMaxTotal {
				return shown
			}
			shown = append(shown, entity)
		}
	}
	return shown
}

// InternalEntity represents an entity with a temp_id for internal processing.
type InternalEntity struct {
	TempID           string         `json:"temp_id"`
	Name             string         `json:"name"`
	Type             string         `json:"type"`
	Description      string         `json:"description,omitempty"`
	Properties       map[string]any `json:"properties,omitempty"`
	Action           EntityAction   `json:"action,omitempty"`
	ExistingEntityID string         `json:"existing_entity_id,omitempty"`
}

// BuildEntityExtractionPrompt builds a prompt for entity extraction.
func BuildEntityExtractionPrompt(
	documentText string,
	objectSchemas map[string]ObjectSchema,
	allowedTypes []string,
	existingEntities []ExistingEntityContext,
) string {
	// Determine types to extract
	typesToExtract := allowedTypes
	if len(typesToExtract) == 0 {
		typesToExtract = make([]string, 0, len(objectSchemas))
		for typeName := range objectSchemas {
			typesToExtract = append(typesToExtract, typeName)
		}
		// Map iteration order is randomised per iteration in Go; an unordered
		// type list makes the prompt (and therefore the model's answer) differ
		// between two runs of the same document with no change in input.
		sort.Strings(typesToExtract)
	}

	var sb strings.Builder

	// System prompt
	sb.WriteString(EntityExtractorSystemPrompt)
	sb.WriteString("\n\n## Entity Types and Their Properties\n\n")
	sb.WriteString(fmt.Sprintf("Extract ONLY these types: %s\n\n", strings.Join(typesToExtract, ", ")))
	// The closing rule is what keeps the static prompt above schema-agnostic in
	// practice: the model follows concrete examples over an abstract instruction,
	// so it is told explicitly that an object outside the list must become the
	// closest declared type rather than a name it knows from its priors (#1807).
	sb.WriteString("Every entity's type must be one of the declared types above. If the document clearly contains an object that none of them describes, map it to the closest declared type — do not invent a type name.\n\n")

	// Top-level fields are carried beside `properties`, not inside it.
	// Add type descriptions with property schemas
	for _, typeName := range typesToExtract {
		schema, ok := objectSchemas[typeName]
		if !ok {
			sb.WriteString(fmt.Sprintf("### %s\n\n", typeName))
			continue
		}

		sb.WriteString(fmt.Sprintf("### %s\n", typeName))
		if schema.Description != "" {
			sb.WriteString(schema.Description)
			sb.WriteString("\n")
		}

		// Include property definitions (excluding top-level fields)
		if lines := propertyListLines(schema.Properties, schema.Required, true); len(lines) > 0 {
			sb.WriteString("**Additional Properties** (stored in `properties` object):\n")
			for _, line := range lines {
				sb.WriteString(line)
			}
		}
		sb.WriteString("\n")
	}

	// Add existing entity context if provided
	if len(existingEntities) > 0 {
		sb.WriteString(contextAwareExtractionRules)
		sb.WriteString("\n\n## Existing Entities in Knowledge Graph\n\n")
		sb.WriteString("These entities already exist. Use their exact names and IDs if the document references them:\n\n")

		// Group by type
		byType := make(map[string][]ExistingEntityContext)
		for _, entity := range existingEntities {
			byType[entity.TypeName] = append(byType[entity.TypeName], entity)
		}

		totalShown := 0

		for _, typeName := range typesToExtract {
			if totalShown >= ExistingEntityPromptMaxTotal {
				break
			}
			entities, ok := byType[typeName]
			if !ok {
				continue
			}

			sb.WriteString(fmt.Sprintf("### %s\n", typeName))
			toShow := entities
			if len(toShow) > ExistingEntityPromptMaxPerType {
				toShow = toShow[:ExistingEntityPromptMaxPerType]
			}

			for _, entity := range toShow {
				if totalShown >= ExistingEntityPromptMaxTotal {
					break
				}
				similarity := ""
				if entity.Similarity > 0 {
					similarity = fmt.Sprintf(" (similarity: %.0f%%)", entity.Similarity*100)
				}
				desc := ""
				if entity.Description != "" {
					d := entity.Description
					if len(d) > 100 {
						d = d[:100]
					}
					desc = " - " + d
				}
				sb.WriteString(fmt.Sprintf("- **%s** [id: %s]%s%s\n", entity.Name, entity.ID, similarity, desc))
				totalShown++
			}

			if len(entities) > ExistingEntityPromptMaxPerType {
				fmt.Fprintf(&sb, "  _(and %d more)_\n", len(entities)-ExistingEntityPromptMaxPerType)
			}
		}
		sb.WriteString("\n")
	}

	// Add document
	sb.WriteString("\n## Document\n\n")
	sb.WriteString(documentText)
	sb.WriteString("\n\n")

	// Output format instructions
	hasExistingEntities := len(existingEntities) > 0
	if hasExistingEntities {
		sb.WriteString(outputFormatWithContext)
	} else {
		sb.WriteString(outputFormatBasic)
	}

	return sb.String()
}

// BuildRelationshipPrompt builds a prompt for relationship extraction.
func BuildRelationshipPrompt(
	entities []InternalEntity,
	relationshipSchemas map[string]RelationshipSchema,
	documentText string,
	existingEntities []ExistingEntityContext,
	orphanTempIDs []string,
) string {
	var sb strings.Builder

	sb.WriteString(RelationshipBuilderSystemPrompt)
	sb.WriteString("\n\n## Available Relationship Types\n\n")

	// Add relationship type definitions. Sorted so two runs over the same
	// schemas build the same prompt: ranging the map directly randomised the
	// section order and with it the model's input (see #240).
	typeNames := make([]string, 0, len(relationshipSchemas))
	for typeName := range relationshipSchemas {
		typeNames = append(typeNames, typeName)
	}
	sort.Strings(typeNames)
	for _, typeName := range typeNames {
		schema := relationshipSchemas[typeName]
		sb.WriteString(fmt.Sprintf("### %s\n", typeName))
		if schema.Description != "" {
			sb.WriteString(schema.Description)
			sb.WriteString("\n\n")
		}

		// Add source/target constraints
		if len(schema.SourceTypes) > 0 || len(schema.TargetTypes) > 0 {
			sourceStr := "any"
			if len(schema.SourceTypes) > 0 {
				sourceStr = strings.Join(schema.SourceTypes, " or ")
			}
			targetStr := "any"
			if len(schema.TargetTypes) > 0 {
				targetStr = strings.Join(schema.TargetTypes, " or ")
			}
			sb.WriteString(fmt.Sprintf("**Valid entity types:** %s → %s\n\n", sourceStr, targetStr))
		}

		if schema.ExtractionGuidelines != "" {
			sb.WriteString(fmt.Sprintf("**Guidelines:**\n%s\n\n", schema.ExtractionGuidelines))
		}

		// Declared relationship-level properties are validated at write time,
		// so the model must be told they exist: an edge property the prompt
		// never mentions is never extracted, and a required one fails the
		// write instead of being filled.
		if lines := propertyListLines(schema.Properties, schema.Required, false); len(lines) > 0 {
			sb.WriteString("**Properties** (stored in this relationship's `properties` object):\n")
			for _, line := range lines {
				sb.WriteString(line)
			}
			sb.WriteString("\n")
		}
	}

	// Closing rule after the list, for the same reason as the entity prompt:
	// the declared types are the whole vocabulary, and an undeclared name is a
	// quarantined edge rather than a graph row (#1807).
	if len(typeNames) > 0 {
		sb.WriteString("Use ONLY the relationship types listed above. If two entities are connected by a relationship that none of the declared types names, choose the closest declared type — do not invent a relationship type name.\n\n")
	}

	// Add entities section
	sb.WriteString("\n## Extracted Entities\n\n")
	sb.WriteString("Use these temp_ids when creating relationships:\n\n")

	for _, entity := range entities {
		desc := ""
		if entity.Description != "" {
			d := entity.Description
			if len(d) > 80 {
				d = d[:80] + "..."
			}
			desc = " - " + d
		}
		sb.WriteString(fmt.Sprintf("- **%s** [temp_id: %s] (%s)%s\n", entity.Name, entity.TempID, entity.Type, desc))
	}
	sb.WriteString("\n")

	// Add orphan focus if retrying
	if len(orphanTempIDs) > 0 {
		sb.WriteString("## PRIORITY: Connect These Orphan Entities\n\n")
		sb.WriteString("The following entities have NO relationships yet. Find connections for them:\n")
		for _, id := range orphanTempIDs {
			sb.WriteString(fmt.Sprintf("- %s\n", id))
		}
		sb.WriteString("\n")
	}

	// Add document context
	sb.WriteString("## Document\n\n")
	sb.WriteString(documentText)
	sb.WriteString("\n\n")

	// Output format
	sb.WriteString(relationshipOutputFormat)

	return sb.String()
}

// Context-aware extraction rules
const contextAwareExtractionRules = `
CONTEXT-AWARE EXTRACTION RULES:
- Below is a list of existing entities already in the knowledge graph
- When you find an entity that MATCHES an existing one, use the SAME NAME and set action="enrich"
- Treat spelling variants, transliterations and abbreviations as the same entity when they name the same real-world object: reuse the existing name and provide its existing_entity_id
- When you find NEW information about an existing entity, include it in the description with its qualifiers; never merge a scoped claim from this document into a broader claim already in the description
- Only extract entities that are mentioned or referenced in THIS document
- Do NOT simply copy existing entities - only include them if the document mentions them
- For each entity, specify an "action":
  - "create" (default): This is a completely NEW entity not in the existing list
  - "enrich": This entity MATCHES an existing entity - new info should be merged
  - "reference": This entity is just a reference to an existing entity (for relationships only, no new info)
- When action is "enrich" or "reference", also provide "existing_entity_id" with the UUID from the existing entity`

// Basic output format (no existing entities)
const outputFormatBasic = `## Output Format

Return a JSON object with an "entities" key containing an array of entities.

Each entity must have:
- name (string): Entity name
- type (string): One of the allowed types above
- description (string, optional): What the document says about the entity, keeping scope and qualifiers: who it applies to and does not, when, which case, conditions/exceptions, who decided it, and why
- properties (object, optional): Type-specific attributes found in the document

Example:
{
  "entities": [
    {
      "name": "<the object's name in the document>",
      "type": "<one of the allowed types above>",
      "description": "<what the document says, including scope and qualifiers>",
      "properties": {
        "<declared property>": "<value from the document>"
      }
    }
  ]
}

Extract all entities now.`

// Output format with existing entity context
const outputFormatWithContext = `## Output Format

Return a JSON object with an "entities" key containing an array of entities.

Each entity must have:
- name (string): Entity name (use exact names from existing entities when matching)
- type (string): One of the allowed types above
- description (string, optional): What the document says about the entity, keeping scope and qualifiers: who it applies to and does not, when, which case, conditions/exceptions, who decided it, and why
- properties (object, optional): Type-specific attributes found in the document
- action (string, optional): "create" (new entity), "enrich" (update existing), or "reference" (just a reference)
- existing_entity_id (string, optional): UUID of existing entity when action is "enrich" or "reference"

Example:
{
  "entities": [
    {
      "name": "<exact name from the existing entities when matching>",
      "type": "<one of the allowed types above>",
      "description": "<what the document says, including scope and qualifiers>",
      "properties": {"<declared property>": "<value from the document>"},
      "action": "enrich",
      "existing_entity_id": "<uuid of the matched existing entity>"
    }
  ]
}

Extract all entities now.`

// Relationship output format
const relationshipOutputFormat = `## Output Format

Return a JSON object with a "relationships" key containing an array of relationships.

Each relationship must have:
- source_ref (string): temp_id of the source entity
- target_ref (string): temp_id of the target entity
- type (string): Relationship type from the allowed list above
- description (string, optional): Description of this relationship instance
- properties (object, optional): Relationship-level attributes declared for this type above. Fill every property the type declares, and always include the ones marked (required).

Example:
{
  "relationships": [
    {
      "source_ref": "<temp_id of the source entity>",
      "target_ref": "<temp_id of the target entity>",
      "type": "<one of the allowed relationship types above>",
      "description": "<what the document says about this connection>",
      "properties": {"<declared property>": "<value from the document>"}
    }
  ]
}

Find ALL relationships between the entities now. Ensure no entity is left without at least one connection.`

// BuildTypeHintsSection builds an optional section injected into the entity extraction
// prompt that carries per-type hints and negative examples from SchemaExtractionPrompts.
// When set, these appear immediately after the type definitions so the LLM reads them
// before seeing the document — higher attention weight than the appended DomainSection.
// Returns empty string when both args are empty (no-op).
func BuildTypeHintsSection(typeHints map[string]string, negativeExamples []string) string {
	if len(typeHints) == 0 && len(negativeExamples) == 0 {
		return ""
	}
	var sb strings.Builder
	if len(typeHints) > 0 {
		sb.WriteString("\n## Extraction Hints (per type)\n\n")
		for typeName, hint := range typeHints {
			sb.WriteString(fmt.Sprintf("**%s**: %s\n", typeName, hint))
		}
	}
	if len(negativeExamples) > 0 {
		sb.WriteString("\n## Do NOT Extract\n\n")
		for _, ex := range negativeExamples {
			sb.WriteString("- " + ex + "\n")
		}
	}
	return sb.String()
}

// BuildDomainSection builds an optional domain-guidance section for injection
// into entity/relationship extractor system prompts.
// Returns empty string when both args are empty (no-op for existing callers).
func BuildDomainSection(projectContext, domainGuidance string) string {
	if projectContext == "" && domainGuidance == "" {
		return ""
	}
	var sb strings.Builder
	sb.WriteString("\n\n## Domain Context\n\n")
	if projectContext != "" {
		sb.WriteString("**Knowledge base purpose:** ")
		sb.WriteString(projectContext)
		sb.WriteString("\n")
	}
	if domainGuidance != "" {
		sb.WriteString("\n**Schema-specific guidance:**\n")
		sb.WriteString(domainGuidance)
		sb.WriteString("\n")
	}
	return sb.String()
}

// BuildEntityUnpackingPrompt builds the phase-1 (unpack) prompt.
// No schema, no type constraints — exhaustive reading of the document.
func BuildEntityUnpackingPrompt(documentText string) string {
	var sb strings.Builder
	sb.WriteString(EntityUnpackerSystemPrompt)
	sb.WriteString("\n\n## Document\n\n")
	sb.WriteString(documentText)
	sb.WriteString("\n\nExtract all entities and their facts now.")
	return sb.String()
}

// BuildEntityNormalizationPrompt builds the phase-2 (normalize) prompt.
// Maps unpacked free-form items onto strict schema types and property slots.
// typeHints maps typeName → extraction hint (from SchemaExtractionPrompts.TypeHints).
// negativeExamples lists things NOT to extract.
func BuildEntityNormalizationPrompt(
	unpackedItems []UnpackedItem,
	objectSchemas map[string]ObjectSchema,
	allowedTypes []string,
	typeHints map[string]string,
	negativeExamples []string,
) string {
	typesToNorm := allowedTypes
	if len(typesToNorm) == 0 {
		typesToNorm = make([]string, 0, len(objectSchemas))
		for t := range objectSchemas {
			typesToNorm = append(typesToNorm, t)
		}
		// Deterministic type order: see BuildEntityExtractionPrompt.
		sort.Strings(typesToNorm)
	}

	var sb strings.Builder

	sb.WriteString(`You are a schema normalizer. You have a list of raw entities and their facts extracted from a document.
Your job: map each raw entity to one of the schema types below and fill the schema property slots from the entity's facts.

Rules:
- Choose the BEST matching schema type for each raw entity.
- If no schema type fits, skip that entity — do not force a match.
- Fill every property slot you can from the entity's facts. Do NOT invent values.
- Facts may contain more information than the schema has slots for — fill what fits. If a fact is a scoped claim (who it applies to, when, which case, why), keep those qualifiers in the description instead of shortening it into a general rule.
- Never widen a scoped fact into a standing rule about a whole class of people or things.
- Multiple raw entities may map to the same schema type.
- Preserve exact names from the raw entities.

`)

	if len(negativeExamples) > 0 {
		sb.WriteString("## Do NOT extract these\n")
		for _, ex := range negativeExamples {
			sb.WriteString(fmt.Sprintf("- %s\n", ex))
		}
		sb.WriteString("\n")
	}

	sb.WriteString("## Schema Types\n\n")
	sb.WriteString(fmt.Sprintf("Normalise into ONLY these types: %s\n\n", strings.Join(typesToNorm, ", ")))

	for _, typeName := range typesToNorm {
		schema, ok := objectSchemas[typeName]
		sb.WriteString(fmt.Sprintf("### %s\n", typeName))
		if ok && schema.Description != "" {
			sb.WriteString(schema.Description + "\n")
		}
		if hint, ok := typeHints[typeName]; ok && hint != "" {
			sb.WriteString(fmt.Sprintf("**Hint:** %s\n", hint))
		}
		if lines := propertyListLines(schema.Properties, schema.Required, true); len(lines) > 0 {
			sb.WriteString("**Properties** (in `properties` object):\n")
			for _, line := range lines {
				sb.WriteString(line)
			}
		}
		sb.WriteString("\n")
	}

	sb.WriteString("## Raw Extracted Items\n\nMap each onto a schema type:\n\n")
	for i, item := range unpackedItems {
		sb.WriteString(fmt.Sprintf("### Item %d: %s\n", i+1, item.Name))
		sb.WriteString(fmt.Sprintf("Kind: %s\n", item.Kind))
		if len(item.Facts) > 0 {
			sb.WriteString("Facts:\n")
			for _, fact := range item.Facts {
				sb.WriteString(fmt.Sprintf("- %s\n", fact))
			}
		}
		sb.WriteString("\n")
	}

	sb.WriteString(`## Output Format

Return JSON with an "entities" key. Each entity:
- name (string): exact name from raw item
- type (string): one of the schema types above
- description (string, optional): what the document says, keeping scope and qualifiers (who it applies to and does not, when, which case, conditions/exceptions, who decided it, why)
- properties (object): schema property slots filled from facts

Example:
{"entities": [{"name": "<exact name from the raw item>", "type": "<one of the schema types above>", "description": "<what the document says, including scope and qualifiers>", "properties": {"<declared property>": "<value from the facts>"}}]}

Normalise all matching items now.`)

	return sb.String()
}
