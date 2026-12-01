package extraction

import (
	"errors"
	"fmt"
	"strings"

	"github.com/emergent-company/emergent.memory/domain/catalog"
	"github.com/emergent-company/emergent.memory/domain/extraction/agents"
	"github.com/emergent-company/emergent.memory/domain/graph"
)

// unclassifiedMarkerKey is the property a `thing`-fallback object carries to
// record what the extractor proposed and why it was not accepted. The shape is
// owned by the graph package, where the reclassify action reads it back (#1681);
// extraction imports graph, so the marker is spelled once.
const (
	unclassifiedMarkerKey             = graph.UnclassifiedMarkerKey
	unclassifiedProposedTypeKey       = graph.UnclassifiedProposedTypeKey
	unclassifiedProposedPropertiesKey = graph.UnclassifiedProposedPropertiesKey
)

// loadRootObjectSchema resolves the catalogue's reserved root definition as the
// object schema the `thing` fallback validates a write against.
//
// The root is implicit — it is never installed, so a project's effective schema
// set does not carry it — and graph property validation is not an allowlist: a
// type the provider does not know passes through unvalidated. Injecting this
// definition for the fallback write is what makes that write obey the root's
// declared properties instead of storing anything.
//
// It is deliberately read from the catalogue rather than from the project's
// installed set: the fallback has to work on a project with no installed root
// (the requirement's "thing works without an installed root" scenario), and the
// catalogue is the only place the definition is guaranteed to exist.
func loadRootObjectSchema() (agents.ObjectSchema, error) {
	cat, err := catalog.Load()
	if err != nil {
		return agents.ObjectSchema{}, fmt.Errorf("load catalogue: %w", err)
	}
	for _, t := range cat.Types {
		if t.Name != catalog.RootTypeName {
			continue
		}
		schema := agents.ObjectSchema{
			Name:        t.Name,
			Description: t.Description,
			Required:    append([]string(nil), t.Required...),
		}
		if len(t.Properties) > 0 {
			schema.Properties = make(map[string]agents.PropertyDef, len(t.Properties))
			for name, raw := range t.Properties {
				def, ok := raw.(map[string]any)
				if !ok {
					continue
				}
				schema.Properties[name] = agents.PropertyDefFromMap(def)
			}
		}
		return schema, nil
	}
	return agents.ObjectSchema{}, fmt.Errorf("catalogue declares no %q root type", catalog.RootTypeName)
}

// unclassifiedMarker builds the `_unclassified` marker recorded on a root-typed
// fallback object. It names the proposed type and why it was not accepted, the
// job and document that proposed it, and the raw proposed properties, so the
// object is self-describing for a reviewer and a later reclassification pass.
func unclassifiedMarker(entity agents.InternalEntity, job *ObjectExtractionJob) map[string]any {
	proposed := entity.Properties
	if proposed == nil {
		proposed = map[string]any{}
	}
	var documentID any
	if job != nil {
		if job.DocumentID != nil {
			documentID = *job.DocumentID
		} else if isDocumentSource(job) {
			// A document job records its source as the document; the marker names
			// the same document the run's provenance does.
			documentID = *job.SourceID
		}
	}
	jobID := ""
	if job != nil {
		jobID = job.ID
	}
	return map[string]any{
		unclassifiedProposedTypeKey:       entity.Type,
		"reason":                          QuarantineReasonUnknownType,
		"job_id":                          jobID,
		"document_id":                     documentID,
		unclassifiedProposedPropertiesKey: proposed,
	}
}

// unclassifiedObjectKey scopes a `thing`-fallback object's dedup key to the
// proposed type. Two proposals that share a name but not a type — {"name":
// "Acme", "type": "Vendor"} and {"name": "Acme", "type": "Customer"} — are
// different entities, and a name-only key would make the second write upsert
// onto the first root object, replacing its `_unclassified` marker so the first
// proposal is lost (#1594). A repeated mention of the same (name, proposed type)
// still resolves to one key and collapses as before.
//
// An empty name stays empty: the caller then takes the no-key path, which
// creates a fresh object anyway and has nothing to collide with. An empty
// proposed type keeps the bare name — there is no proposal to disambiguate.
func unclassifiedObjectKey(name, proposedType string) string {
	name = strings.TrimSpace(name)
	proposedType = strings.TrimSpace(proposedType)
	if name == "" || proposedType == "" {
		return name
	}
	return fmt.Sprintf("%s [%s]", name, proposedType)
}

// unknownTypeQuarantineItem builds the quarantine row for an entity whose type
// is outside the effective schema. objectID is set only by the `thing` fallback,
// where the payload was persisted as a root-typed object and the row points at
// it; it is nil when the payload was retained without being written, including
// when the fallback's graph write itself failed.
func unknownTypeQuarantineItem(entity agents.InternalEntity, objectID *string) QuarantineItem {
	return QuarantineItem{
		Kind:     "object",
		TypeName: entity.Type,
		Reason:   QuarantineReasonUnknownType,
		ObjectID: objectID,
		Payload: map[string]any{
			"type":        entity.Type,
			"name":        entity.Name,
			"description": entity.Description,
			"properties":  entity.Properties,
		},
	}
}

// applyUnclassifiedFallback rewrites an unknown-type entity's write into the
// reserved root: the type becomes the root, the root's own declared properties
// the entity proposed are kept beside `name`/`description`, every other proposed
// key moves under the `_unclassified` marker, and the result is validated
// against the catalogue's root definition.
//
// `props` is the already-built persist property map (name, description, the
// entity's properties and the extraction provenance). Internal `_`-prefixed
// keys stay at the top level in both the input and the output: they are the
// run's provenance, not something the extractor proposed.
//
// An error means the object does not satisfy the root's definition and must not
// be written. Callers fail closed to quarantine, which retains the payload.
func applyUnclassifiedFallback(
	entity agents.InternalEntity,
	props map[string]any,
	root agents.ObjectSchema,
	job *ObjectExtractionJob,
) (map[string]any, error) {
	if root.Name == "" {
		return nil, errors.New("root definition is empty")
	}

	fallback := make(map[string]any, len(props)+1)
	for key, value := range props {
		// Provenance the extraction run stamps, plus the display fields the root
		// declares, stay where they were.
		if strings.HasPrefix(key, "_") {
			fallback[key] = value
			continue
		}
		if _, declared := root.Properties[key]; declared {
			fallback[key] = value
		}
		// An undeclared proposed key is not dropped: it rides under the marker
		// as part of proposed_properties below.
	}
	fallback[unclassifiedMarkerKey] = unclassifiedMarker(entity, job)

	validated, err := graph.ValidateAndCoerceProperties(fallback, root)
	if err != nil {
		return nil, fmt.Errorf("root definition refused the fallback write: %w", err)
	}
	return validated, nil
}
