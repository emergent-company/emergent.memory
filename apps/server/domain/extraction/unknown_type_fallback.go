package extraction

import (
	"fmt"
	"strings"

	"github.com/emergent-company/emergent.memory/domain/extraction/agents"
	"github.com/emergent-company/emergent.memory/domain/graph"
)

// unclassifiedMarkerKey is the property a `thing`-fallback object carries to
// record what the extractor proposed and why it was not accepted. The shape is
// owned by the graph package, where the reclassify and specialise actions read
// it back (#1681); extraction imports graph, so the marker is spelled once.
const (
	unclassifiedMarkerKey             = graph.UnclassifiedMarkerKey
	unclassifiedProposedTypeKey       = graph.UnclassifiedProposedTypeKey
	unclassifiedProposedPropertiesKey = graph.UnclassifiedProposedPropertiesKey
)

// unclassifiedMarker builds the `_unclassified` marker recorded on a root-typed
// fallback object. It is review/provenance metadata only: it names the proposed
// type and why it was not accepted, plus the job and document that proposed it.
// The proposed content itself lives top-level on the Thing object; the legacy
// proposed_properties key is read by graph specialisation/reclassify for objects
// written before the marker became metadata-only, but is no longer written.
func unclassifiedMarker(entity agents.InternalEntity, job *ObjectExtractionJob) map[string]any {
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
		unclassifiedProposedTypeKey: entity.Type,
		"reason":                    QuarantineReasonUnknownType,
		"job_id":                    jobID,
		"document_id":               documentID,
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
// reserved root: every proposed property — core fields and arbitrary free
// properties alike — stays top-level, and the `_unclassified` marker carries
// only review/provenance metadata. Root validation happens on the graph write
// path in lenient mode: valid core fields are coerced, malformed core values are
// preserved and recorded under `_schema_violations`, and the payload is never
// rejected or quarantined merely for a malformed core field.
func applyUnclassifiedFallback(
	entity agents.InternalEntity,
	props map[string]any,
	job *ObjectExtractionJob,
) map[string]any {
	fallback := make(map[string]any, len(props)+1)
	for key, value := range props {
		fallback[key] = value
	}
	fallback[unclassifiedMarkerKey] = unclassifiedMarker(entity, job)
	return fallback
}
