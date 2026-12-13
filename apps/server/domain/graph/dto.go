package graph

import (
	"encoding/json"
	"time"

	"github.com/google/uuid"

	"github.com/emergent-company/emergent.memory/pkg/branchorigin"
)

// CreateGraphObjectRequest is the request body for creating a graph object.
type CreateGraphObjectRequest struct {
	Type       string         `json:"type" validate:"required,max=64"`
	Name       *string        `json:"name,omitempty" validate:"omitempty,max=512"`
	Key        *string        `json:"key,omitempty" validate:"omitempty,max=128"`
	Status     *string        `json:"status,omitempty" validate:"omitempty,max=64"`
	Assignee   *string        `json:"assignee,omitempty" validate:"omitempty,max=255"`
	Properties map[string]any `json:"properties,omitempty"`
	Labels     []string       `json:"labels,omitempty" validate:"omitempty,max=32,dive,max=64"`
	BranchID   *uuid.UUID     `json:"branch_id,omitempty"`
	Namespace  *string        `json:"namespace,omitempty" validate:"omitempty,max=128"`

	// ExtractionJobID is internal-only provenance set programmatically by the
	// extraction worker. It is excluded from JSON binding (json:"-") so clients
	// cannot attach arbitrary provenance that the deletion resolver would trust.
	ExtractionJobID *uuid.UUID `json:"-"`

	// LenientProperties makes property-schema validation advisory for this write
	// (#1802). A value the declared type, enum or format cannot accept is dropped
	// and recorded under SchemaViolationsProperty instead of rejecting the whole
	// object, and a missing declared `required` field is recorded rather than
	// enforced. Internal-only and set by the extraction worker: the model's answer
	// is best-effort, so one malformed property must not delete the entity.
	LenientProperties bool `json:"-"`
}

// PatchGraphObjectRequest is the request body for patching a graph object.
// Patching creates a new version.
type PatchGraphObjectRequest struct {
	Name          *string        `json:"name,omitempty" validate:"omitempty,max=512"`
	Key           *string        `json:"key,omitempty"`
	Properties    map[string]any `json:"properties,omitempty"`
	Labels        []string       `json:"labels,omitempty"`
	ReplaceLabels bool           `json:"replaceLabels,omitempty"`
	Status        *string        `json:"status,omitempty"`
	Assignee      *string        `json:"assignee,omitempty"`
	BranchID      *uuid.UUID     `json:"branch_id,omitempty"`
}

// DerivedFromInput is one recorded input of a synthesized version.
type DerivedFromInput struct {
	Kind      string    `json:"kind"`
	ID        uuid.UUID `json:"id"`
	DerivedAt time.Time `json:"derived_at"`
}

// DerivedFromResponse answers "derived from what" for one version row.
//
// Known is false when the version has no recorded inputs: a row synthesized
// before input lineage existed reads as "unknown inputs" rather than failing.
// Source-owned rows are described by contributions instead and do not carry
// this block.
type DerivedFromResponse struct {
	Known  bool                `json:"known"`
	Inputs []*DerivedFromInput `json:"inputs"`
}

// GraphObjectResponse is the API response for a graph object.
//
// The JSON output includes both legacy field names (id, canonical_id) and new
// names (version_id, entity_id) via custom MarshalJSON, for backward compatibility.
type GraphObjectResponse struct {
	ID           uuid.UUID  `json:"id"`
	OrgID        *string    `json:"org_id,omitempty"`
	ProjectID    uuid.UUID  `json:"project_id"`
	BranchID     *uuid.UUID `json:"branch_id,omitempty"`
	CanonicalID  uuid.UUID  `json:"canonical_id"`
	SupersedesID *uuid.UUID `json:"supersedes_id,omitempty"`
	Version      int        `json:"version"`
	Type         string     `json:"type"`
	// Name is the human title; Ref is the display-only reference derived from
	// CanonicalID. Key is the internal dedup identity (deprecated for display).
	Name          *string        `json:"name,omitempty"`
	Ref           string         `json:"ref"`
	Key           *string        `json:"key,omitempty"`
	Status        *string        `json:"status,omitempty"`
	Assignee      *string        `json:"assignee,omitempty"`
	Namespace     *string        `json:"namespace,omitempty"`
	Properties    map[string]any `json:"properties"`
	Labels        []string       `json:"labels"`
	SchemaVersion *string        `json:"schema_version,omitempty"`

	// Actor tracking (provenance)
	ActorType *string    `json:"actor_type,omitempty"`
	ActorID   *uuid.UUID `json:"actor_id,omitempty"`

	// Write stamp (slice 1 of #2376): the credential and agent run that produced
	// this version, the class of data it is, and the content the writer observed.
	// Read-only — a client cannot set these; they are resolved from the
	// authenticated request/run context.
	CredentialKind string     `json:"credential_kind"`
	CredentialID   *uuid.UUID `json:"credential_id,omitempty"`
	RunID          *uuid.UUID `json:"run_id,omitempty"`
	RootRunID      *uuid.UUID `json:"root_run_id,omitempty"`
	DataClass      string     `json:"data_class"`
	OwnerSourceID  *uuid.UUID `json:"owner_source_id,omitempty"`
	InputHash      *string    `json:"input_hash,omitempty"`

	// Contributions are the sources backing this version, each with its own
	// external id, revision and state. They are keyed to the version row the
	// response describes (never to canonical_id + version, which is not unique
	// across branches) and are populated on the read paths — object detail and
	// version history — from one batched query per request. Absent on write
	// responses, which do not pay for the read-back.
	Contributions []*ProvenanceContribution `json:"contributions,omitempty"`

	// DerivedFrom names the inputs this synthesized version was derived from —
	// document, extraction job, and the version row it was derived from. Like
	// contributions it is keyed to the version row and populated on the read
	// paths from one batched query per request. Absent on write responses.
	DerivedFrom *DerivedFromResponse `json:"derived_from,omitempty"`

	DeletedAt     *time.Time     `json:"deleted_at,omitempty"`
	DeleteReason  *string        `json:"delete_reason,omitempty"`
	ChangeSummary map[string]any `json:"change_summary,omitempty"`
	ContentHash   *string        `json:"content_hash,omitempty"`
	// External source fields for data sync
	ExternalSource    *string    `json:"external_source,omitempty"`
	ExternalID        *string    `json:"external_id,omitempty"`
	ExternalURL       *string    `json:"external_url,omitempty"`
	ExternalParentID  *string    `json:"external_parent_id,omitempty"`
	SyncedAt          *time.Time `json:"synced_at,omitempty"`
	ExternalUpdatedAt *time.Time `json:"external_updated_at,omitempty"`
	CreatedAt         time.Time  `json:"created_at"`
	RevisionCount     *int       `json:"revision_count,omitempty"`
	RelationshipCount *int       `json:"relationship_count,omitempty"`

	// Embedding status (computed): embedded | pending | processing | failed | dead_letter | missing
	EmbeddingStatus    string     `json:"embedding_status,omitempty"`
	EmbeddingUpdatedAt *time.Time `json:"embedding_updated_at,omitempty"`
}

// MarshalJSON emits both legacy (id, canonical_id) and new (version_id, entity_id)
// field names in the JSON output for backward compatibility during the rename transition.
func (o GraphObjectResponse) MarshalJSON() ([]byte, error) {
	type Alias GraphObjectResponse
	return json.Marshal(struct {
		Alias
		VersionID uuid.UUID `json:"version_id"`
		EntityID  uuid.UUID `json:"entity_id"`
	}{
		Alias:     Alias(o),
		VersionID: o.ID,
		EntityID:  o.CanonicalID,
	})
}

// ToResponse converts a GraphObject entity to API response.
func (o *GraphObject) ToResponse() *GraphObjectResponse {
	// Convert content hash to string if present
	var contentHash *string
	if len(o.ContentHash) > 0 {
		h := string(o.ContentHash)
		contentHash = &h
	}

	return &GraphObjectResponse{
		ID:                 o.ID,
		OrgID:              o.OrgID,
		ProjectID:          o.ProjectID,
		BranchID:           o.BranchID,
		CanonicalID:        o.CanonicalID,
		SupersedesID:       o.SupersedesID,
		Version:            o.Version,
		Type:               o.Type,
		Name:               o.Name,
		Ref:                ObjectRef(o.CanonicalID),
		Key:                o.Key,
		Status:             o.Status,
		Assignee:           o.Assignee,
		Namespace:          o.Namespace,
		Properties:         o.Properties,
		Labels:             o.Labels,
		SchemaVersion:      o.SchemaVersion,
		ActorType:          o.ActorType,
		ActorID:            o.ActorID,
		CredentialKind:     o.CredentialKind,
		CredentialID:       o.CredentialID,
		RunID:              o.RunID,
		RootRunID:          o.RootRunID,
		DataClass:          o.DataClass,
		OwnerSourceID:      o.OwnerSourceID,
		InputHash:          o.InputHash,
		DeletedAt:          o.DeletedAt,
		DeleteReason:       o.DeleteReason,
		ChangeSummary:      o.ChangeSummary,
		ContentHash:        contentHash,
		ExternalSource:     o.ExternalSource,
		ExternalID:         o.ExternalID,
		ExternalURL:        o.ExternalURL,
		ExternalParentID:   o.ExternalParentID,
		SyncedAt:           o.SyncedAt,
		ExternalUpdatedAt:  o.ExternalUpdatedAt,
		CreatedAt:          o.CreatedAt,
		RevisionCount:      o.RevisionCount,
		RelationshipCount:  o.RelationshipCount,
		EmbeddingStatus:    o.EmbeddingStatus,
		EmbeddingUpdatedAt: o.EmbeddingUpdatedAt,
	}
}

// AnalyticsObjectItem represents an object in analytics responses.
type AnalyticsObjectItem struct {
	ID              uuid.UUID      `json:"id"`
	CanonicalID     uuid.UUID      `json:"canonical_id"`
	Type            string         `json:"type"`
	Key             *string        `json:"key,omitempty"`
	Properties      map[string]any `json:"properties"`
	Labels          []string       `json:"labels"`
	LastAccessedAt  *time.Time     `json:"last_accessed_at,omitempty"`
	AccessCount     *int64         `json:"access_count,omitempty"`
	DaysSinceAccess *int           `json:"days_since_access,omitempty"`
	CreatedAt       time.Time      `json:"created_at"`
}

// MarshalJSON emits both legacy (id, canonical_id) and new (version_id, entity_id)
// field names for backward compatibility.
func (a AnalyticsObjectItem) MarshalJSON() ([]byte, error) {
	type Alias AnalyticsObjectItem
	return json.Marshal(struct {
		Alias
		VersionID uuid.UUID `json:"version_id"`
		EntityID  uuid.UUID `json:"entity_id"`
	}{
		Alias:     Alias(a),
		VersionID: a.ID,
		EntityID:  a.CanonicalID,
	})
}

// MostAccessedResponse is the response for most-accessed analytics.
type MostAccessedResponse struct {
	Items []AnalyticsObjectItem  `json:"items"`
	Total int                    `json:"total"`
	Meta  map[string]interface{} `json:"meta"`
}

// UnusedObjectsResponse is the response for unused objects analytics.
type UnusedObjectsResponse struct {
	Items []AnalyticsObjectItem  `json:"items"`
	Total int                    `json:"total"`
	Meta  map[string]interface{} `json:"meta"`
}

// SearchGraphObjectsRequest contains search/filter parameters.
type SearchGraphObjectsRequest struct {
	Type            *string          `query:"type"`   // Single type filter (also supports multi-type via "types")
	Types           []string         `query:"types"`  // Multiple type filters
	Label           *string          `query:"label"`  // Single label filter (also supports multi-label via "labels")
	Labels          []string         `query:"labels"` // Multiple label filters
	Status          *string          `query:"status"`
	Key             *string          `query:"key"`
	BranchID        *uuid.UUID       `query:"branch_id"`
	IncludeDeleted  bool             `query:"include_deleted"`
	Limit           int              `query:"limit"`
	Cursor          *string          `query:"cursor"`
	Order           *string          `query:"order"`             // "asc" or "desc"
	RelatedToID     *string          `query:"related_to_id"`     // Filter by related object
	IDs             []string         `query:"ids"`               // Comma-separated list
	ExtractionJobID *string          `query:"extraction_job_id"` // Filter by extraction job
	PropertyFilters []PropertyFilter `query:"-"`                 // Parsed from property_filters JSON param
}

// PropertyFilter defines a filter condition on the JSONB properties column.
// Passed as JSON-encoded array in the "property_filters" query parameter.
// Example: [{"path":"name","op":"eq","value":"Alice"},{"path":"age","op":"gte","value":21}]
type PropertyFilter struct {
	Path  string `json:"path"`            // Property path (dot-notation for nested, e.g. "address.city")
	Op    string `json:"op"`              // Operator: eq, neq, gt, gte, lt, lte, contains, exists, in
	Value any    `json:"value,omitempty"` // Filter value (omitted for "exists" operator)
}

// SearchGraphObjectsResponse is the paginated search response.
// Standard paginated response: items, next_cursor, total
//
// Total is a pointer so that the exact count can be skipped entirely when the
// caller passes include_total=false (issue #733). When skipped, the field is
// omitted from the JSON rather than emitted as a misleading 0; the default
// (include_total unset) always computes and returns the exact total, so the
// wire shape is unchanged for existing clients.
type SearchGraphObjectsResponse struct {
	Items      []*GraphObjectResponse `json:"items"`
	NextCursor *string                `json:"next_cursor,omitempty"`
	Total      *int                   `json:"total,omitempty"`
	// MergedFrom is set only by an ids lookup with include_merged=true: it maps
	// each requested id that has no live HEAD on the branch to the canonical it
	// was absorbed into, so a caller holding the old id can render the entity
	// that is actually live (a relationship row written before merge-time
	// endpoint resolution still carries the old id). Live ids are omitted.
	MergedFrom map[string]string `json:"merged_from,omitempty"`
	// UnrenderableIDs is set only by an ids lookup with include_merged=true: the
	// requested ids that name an object which exists in the project but has no
	// live HEAD on the requested branch — a soft-deleted object, an older
	// version, or a copy that lives only on another branch. An edge naming one
	// cannot be rendered, so a relationship list hides it instead of printing a
	// bare "#id" (#2050). An id with no object row at all is omitted: there is
	// nothing to hide behind, and the raw id is the only thing the edge carries.
	UnrenderableIDs []string `json:"unrenderable_ids,omitempty"`
}

// CreateGraphRelationshipRequest is the request body for creating a relationship.
type CreateGraphRelationshipRequest struct {
	Type       string         `json:"type" validate:"required,max=64"`
	Label      *string        `json:"label,omitempty" validate:"omitempty,max=256"`
	SrcID      uuid.UUID      `json:"src_id" validate:"required"`
	DstID      uuid.UUID      `json:"dst_id" validate:"required"`
	Properties map[string]any `json:"properties,omitempty"`
	Weight     *float32       `json:"weight,omitempty"`
	BranchID   *uuid.UUID     `json:"branch_id,omitempty"`
	// Upsert enables idempotent create-or-skip semantics: if a relationship with the
	// same (type, src_id, dst_id) already exists (and is not deleted), it is returned
	// as-is without modification. If the relationship was previously deleted, it is
	// restored. If properties differ, a new version is created.
	// Dedup key: (project_id, branch_id, type, src_id, dst_id).
	Upsert bool `json:"upsert,omitempty"`
}

// PatchGraphRelationshipRequest is the request body for patching a relationship.
type PatchGraphRelationshipRequest struct {
	Label      *string        `json:"label,omitempty" validate:"omitempty,max=256"`
	Properties map[string]any `json:"properties,omitempty"`
	Weight     *float32       `json:"weight,omitempty"`
}

// GraphRelationshipResponse is the API response for a relationship.
//
// The JSON output includes both legacy field names (id, canonical_id) and new
// names (version_id, entity_id) via custom MarshalJSON, for backward compatibility.
type GraphRelationshipResponse struct {
	ID            uuid.UUID      `json:"id"`
	ProjectID     uuid.UUID      `json:"project_id"`
	BranchID      *uuid.UUID     `json:"branch_id,omitempty"`
	CanonicalID   uuid.UUID      `json:"canonical_id"`
	SupersedesID  *uuid.UUID     `json:"supersedes_id,omitempty"`
	Version       int            `json:"version"`
	Type          string         `json:"type"`
	Label         *string        `json:"label,omitempty"`
	SrcID         uuid.UUID      `json:"src_id"`
	DstID         uuid.UUID      `json:"dst_id"`
	Properties    map[string]any `json:"properties"`
	Weight        *float32       `json:"weight,omitempty"`
	DeletedAt     *time.Time     `json:"deleted_at,omitempty"`
	DeleteReason  *string        `json:"delete_reason,omitempty"`
	ChangeSummary map[string]any `json:"change_summary,omitempty"`
	CreatedAt     time.Time      `json:"created_at"`

	// Actor tracking (provenance)
	ActorType *string    `json:"actor_type,omitempty"`
	ActorID   *uuid.UUID `json:"actor_id,omitempty"`

	// Write stamp (slice 1 of #2376): the credential and agent run that produced
	// this version. Read-only, resolved from the authenticated context.
	CredentialKind string     `json:"credential_kind"`
	CredentialID   *uuid.UUID `json:"credential_id,omitempty"`
	RunID          *uuid.UUID `json:"run_id,omitempty"`
	RootRunID      *uuid.UUID `json:"root_run_id,omitempty"`

	// Contributions are the sources backing this relationship version, keyed to
	// the version row (subject_kind = relationship). Populated on the read paths
	// — relationship detail and list — from one batched query per request.
	Contributions []*ProvenanceContribution `json:"contributions,omitempty"`

	// InverseRelationship is populated when an inverse relationship was auto-created
	// based on the template pack's inverseType declaration.
	InverseRelationship *GraphRelationshipResponse `json:"inverse_relationship,omitempty"`
}

// MarshalJSON emits both legacy (id, canonical_id) and new (version_id, entity_id)
// field names in the JSON output for backward compatibility during the rename transition.
func (r GraphRelationshipResponse) MarshalJSON() ([]byte, error) {
	type Alias GraphRelationshipResponse
	return json.Marshal(struct {
		Alias
		VersionID uuid.UUID `json:"version_id"`
		EntityID  uuid.UUID `json:"entity_id"`
	}{
		Alias:     Alias(r),
		VersionID: r.ID,
		EntityID:  r.CanonicalID,
	})
}

// ToResponse converts a GraphRelationship entity to API response.
func (r *GraphRelationship) ToResponse() *GraphRelationshipResponse {
	return &GraphRelationshipResponse{
		ID:             r.ID,
		ProjectID:      r.ProjectID,
		BranchID:       r.BranchID,
		CanonicalID:    r.CanonicalID,
		SupersedesID:   r.SupersedesID,
		Version:        r.Version,
		Type:           r.Type,
		Label:          r.Label,
		SrcID:          r.SrcID,
		DstID:          r.DstID,
		Properties:     r.Properties,
		Weight:         r.Weight,
		DeletedAt:      r.DeletedAt,
		DeleteReason:   r.DeleteReason,
		ChangeSummary:  r.ChangeSummary,
		CreatedAt:      r.CreatedAt,
		ActorType:      r.ActorType,
		ActorID:        r.ActorID,
		CredentialKind: r.CredentialKind,
		CredentialID:   r.CredentialID,
		RunID:          r.RunID,
		RootRunID:      r.RootRunID,
	}
}

// GetObjectEdgesResponse is the response for listing edges of an object.
type GetObjectEdgesResponse struct {
	Incoming []*GraphRelationshipResponse `json:"incoming"`
	Outgoing []*GraphRelationshipResponse `json:"outgoing"`
}

// GetEdgesParams holds optional filters for GetObjectEdges.
type GetEdgesParams struct {
	Type      string   // Single relationship type filter
	Types     []string // Multiple relationship type filters
	Direction string   // "incoming", "outgoing", or "" (both)
	Limit     int      // Max edges to return per direction; 0 = unbounded
	// IncludeAllBranches bypasses the run's branch read boundary. Only internal
	// mutating paths set it — the delete cascade must see every live relationship
	// touching the object, not just the ones the caller may read (#265). It is
	// never derived from a request or a tool argument.
	IncludeAllBranches bool
}

// ObjectHistoryResponse is the response for version history.
type ObjectHistoryResponse struct {
	Versions []*GraphObjectResponse `json:"versions"`
}

// BulkUpdateStatusRequest is the request for bulk status updates.
type BulkUpdateStatusRequest struct {
	IDs    []string `json:"ids" validate:"required,min=1,max=100"`
	Status string   `json:"status" validate:"required,max=64"`
}

// BulkUpdateStatusResponse is the response for bulk status updates.
type BulkUpdateStatusResponse struct {
	Success int                      `json:"success"`
	Failed  int                      `json:"failed"`
	Results []BulkUpdateStatusResult `json:"results"`
}

// BulkUpdateStatusResult is the result for a single object in bulk update.
type BulkUpdateStatusResult struct {
	ID      string  `json:"id"`
	Success bool    `json:"success"`
	Error   *string `json:"error,omitempty"`
}

// =============================================================================
// Bulk Create DTOs
// =============================================================================

// BulkCreateObjectsRequest is the request for bulk object creation.
type BulkCreateObjectsRequest struct {
	Items []CreateGraphObjectRequest `json:"items" validate:"required,min=1,max=100"`
}

// BulkCreateObjectsResponse is the response for bulk object creation.
type BulkCreateObjectsResponse struct {
	Success int                      `json:"success"`
	Failed  int                      `json:"failed"`
	Results []BulkCreateObjectResult `json:"results"`
}

// BulkCreateObjectResult is the result for a single object in bulk creation.
type BulkCreateObjectResult struct {
	Index   int                  `json:"index"`
	Success bool                 `json:"success"`
	Object  *GraphObjectResponse `json:"object,omitempty"`
	Error   *string              `json:"error,omitempty"`
}

// BulkUpsertObjectsRequest is the request for bulk create-or-replace by (type, key).
type BulkUpsertObjectsRequest struct {
	Items []CreateGraphObjectRequest `json:"items" validate:"required,min=1,max=100"`
}

// BulkUpsertObjectsResponse is the response for bulk object upserts.
type BulkUpsertObjectsResponse struct {
	Success int                      `json:"success"`
	Failed  int                      `json:"failed"`
	Results []BulkUpsertObjectResult `json:"results"`
}

// BulkUpsertObjectResult is the result for a single object in a bulk upsert.
type BulkUpsertObjectResult struct {
	Index   int                  `json:"index"`
	Success bool                 `json:"success"`
	Created bool                 `json:"created"`
	Object  *GraphObjectResponse `json:"object,omitempty"`
	Error   *string              `json:"error,omitempty"`
}

// =============================================================================
// Bulk Update DTOs
// =============================================================================

// BulkUpdateObjectsRequest is the request for bulk object updates.
type BulkUpdateObjectsRequest struct {
	Items []BulkUpdateObjectItem `json:"items" validate:"required,min=1,max=100"`
}

// BulkUpdateObjectItem represents a single object update in a bulk request.
type BulkUpdateObjectItem struct {
	ID            string         `json:"id" validate:"required"`
	Key           *string        `json:"key,omitempty"`
	Properties    map[string]any `json:"properties,omitempty"`
	Labels        []string       `json:"labels,omitempty"`
	ReplaceLabels bool           `json:"replaceLabels,omitempty"`
	Status        *string        `json:"status,omitempty"`
	BranchID      *uuid.UUID     `json:"branch_id,omitempty"`
}

// BulkUpdateObjectsResponse is the response for bulk object updates.
type BulkUpdateObjectsResponse struct {
	Success int                      `json:"success"`
	Failed  int                      `json:"failed"`
	Results []BulkUpdateObjectResult `json:"results"`
}

// BulkUpdateObjectResult is the result for a single object in bulk update.
type BulkUpdateObjectResult struct {
	Index   int                  `json:"index"`
	ID      string               `json:"id"`
	Success bool                 `json:"success"`
	Object  *GraphObjectResponse `json:"object,omitempty"`
	Error   *string              `json:"error,omitempty"`
}

// BulkCreateRelationshipsRequest is the request for bulk relationship creation.
type BulkCreateRelationshipsRequest struct {
	Items []CreateGraphRelationshipRequest `json:"items" validate:"required,min=1,max=100"`
}

// BulkCreateRelationshipsResponse is the response for bulk relationship creation.
type BulkCreateRelationshipsResponse struct {
	Success int                            `json:"success"`
	Failed  int                            `json:"failed"`
	Results []BulkCreateRelationshipResult `json:"results"`
}

// BulkCreateRelationshipResult is the result for a single relationship in bulk creation.
type BulkCreateRelationshipResult struct {
	Index        int                        `json:"index"`
	Success      bool                       `json:"success"`
	Relationship *GraphRelationshipResponse `json:"relationship,omitempty"`
	Error        *string                    `json:"error,omitempty"`
}

// BulkUpsertRelationshipsRequest is the request for bulk relationship upserts.
type BulkUpsertRelationshipsRequest struct {
	Items []CreateGraphRelationshipRequest `json:"items" validate:"required,min=1,max=100"`
}

// BulkUpsertRelationshipsResponse is the response for bulk relationship upserts.
type BulkUpsertRelationshipsResponse struct {
	Success int                            `json:"success"`
	Failed  int                            `json:"failed"`
	Results []BulkUpsertRelationshipResult `json:"results"`
}

// BulkUpsertRelationshipResult is the result for a single relationship in a bulk upsert.
type BulkUpsertRelationshipResult struct {
	Index        int                        `json:"index"`
	Success      bool                       `json:"success"`
	Created      bool                       `json:"created"`
	Relationship *GraphRelationshipResponse `json:"relationship,omitempty"`
	Error        *string                    `json:"error,omitempty"`
}

// =============================================================================
// Search DTOs
// =============================================================================

// FTSSearchRequest is the request for full-text search.
type FTSSearchRequest struct {
	Query          string     `query:"q"`
	Types          []string   `query:"types"`
	Labels         []string   `query:"labels"`
	Status         *string    `query:"status"`
	BranchID       *uuid.UUID `query:"branch_id"`
	IncludeDeleted bool       `query:"include_deleted"`
	Limit          int        `query:"limit"`
	Offset         int        `query:"offset"`
}

// VectorSearchRequest is the request for vector similarity search.
type VectorSearchRequest struct {
	Vector         []float32  `json:"vector" validate:"required"`
	Types          []string   `json:"types,omitempty"`
	Labels         []string   `json:"labels,omitempty"`
	Status         *string    `json:"status,omitempty"`
	BranchID       *uuid.UUID `json:"branchId,omitempty"`
	IncludeDeleted bool       `json:"includeDeleted,omitempty"`
	MaxDistance    *float32   `json:"maxDistance,omitempty"`
	Limit          int        `json:"limit,omitempty"`
	Offset         int        `json:"offset,omitempty"`
}

// HybridSearchRequest is the request for hybrid (FTS + vector) search.
type HybridSearchRequest struct {
	Query           string     `json:"query" validate:"required"`
	Vector          []float32  `json:"vector,omitempty"`
	Types           []string   `json:"types,omitempty"`
	Labels          []string   `json:"labels,omitempty"`
	Namespace       *string    `json:"namespace,omitempty"`
	Status          *string    `json:"status,omitempty"`
	BranchID        *uuid.UUID `json:"branchId,omitempty"`
	IncludeDeleted  bool       `json:"includeDeleted,omitempty"`
	LexicalWeight   *float32   `json:"lexicalWeight,omitempty"`
	VectorWeight    *float32   `json:"vectorWeight,omitempty"`
	RecencyBoost    *float32   `json:"recencyBoost,omitempty"`
	RecencyHalfLife *float32   `json:"recencyHalfLife,omitempty"`
	AccessBoost     *float32   `json:"accessBoost,omitempty"`
	Limit           int        `json:"limit,omitempty"`
	Offset          int        `json:"offset,omitempty"`
	IncludeDebug    bool       `json:"includeDebug,omitempty"` // Can also use ?debug=true query param

	// DisableAutoEmbed suppresses the auto-embed of Query when no Vector was
	// supplied. Callers that have already run their own bounded embedding
	// attempts (notably unified search) set this so HybridSearch never issues a
	// further, unbounded embedding call. Defaults to false: all other callers
	// keep the existing auto-embed behaviour.
	DisableAutoEmbed bool `json:"disableAutoEmbed,omitempty"`
}

// SearchResultItem represents a single search result with scores.
type SearchResultItem struct {
	Object       *GraphObjectResponse `json:"object"`
	Score        float32              `json:"score"`
	LexicalScore *float32             `json:"lexicalScore,omitempty"`
	VectorScore  *float32             `json:"vectorScore,omitempty"`
	VectorDist   *float32             `json:"vectorDist,omitempty"`
	// Branch provenance, set only when the item was read from an unmerged branch
	// through an agent's branch scope (#265). Such a result is pending work, not
	// merged fact; consumers must not present it as settled.
	BranchID          *string `json:"branch_id,omitempty"`
	BranchName        *string `json:"branch_name,omitempty"`
	BranchOrigin      *string `json:"origin,omitempty"`
	BranchOriginLabel *string `json:"origin_label,omitempty"`
}

// SearchResponse is the response for all search types.
type SearchResponse struct {
	Data    []*SearchResultItem `json:"data"`
	Total   int                 `json:"total"`
	HasMore bool                `json:"hasMore"`
	Offset  int                 `json:"offset"`
	Meta    *SearchResponseMeta `json:"meta,omitempty"`
}

// SearchResponseMeta contains metadata about the search request.
type SearchResponseMeta struct {
	ElapsedMs    float64             `json:"elapsed_ms"`
	Timing       *SearchTimingDebug  `json:"timing,omitempty"`        // Only when debug=true
	ChannelStats *SearchChannelStats `json:"channel_stats,omitempty"` // Only when debug=true
	// BranchScopeNote, BranchesRead and BranchesOmitted describe a scoped search
	// that fanned out over unmerged branches (#265). Empty/zero means the search
	// read the main graph only.
	BranchScopeNote string   `json:"branch_scope_note,omitempty"`
	BranchesRead    []string `json:"branches_read,omitempty"`
	BranchesOmitted int      `json:"branches_omitted,omitempty"`
}

// SearchTimingDebug contains timing breakdown for debug mode.
type SearchTimingDebug struct {
	EmbeddingMs float64 `json:"embedding_ms"` // Time to generate query embedding (if vector needed)
	LexicalMs   float64 `json:"lexical_ms"`   // Time for FTS search
	VectorMs    float64 `json:"vector_ms"`    // Time for vector search
	FusionMs    float64 `json:"fusion_ms"`    // Time for result fusion
	TotalMs     float64 `json:"total_ms"`     // Total elapsed time
}

// SearchChannelStats contains per-channel statistics for debug mode.
type SearchChannelStats struct {
	Lexical *ChannelStat `json:"lexical,omitempty"`
	Vector  *ChannelStat `json:"vector,omitempty"`
}

// ChannelStat represents statistics for a single search channel.
type ChannelStat struct {
	Mean  float64 `json:"mean"`
	Std   float64 `json:"std"`
	Count int     `json:"count"`
}

// =============================================================================
// Search with Neighbors DTOs
// =============================================================================

// SearchWithNeighborsRequest is the request for search with neighbors endpoint.
type SearchWithNeighborsRequest struct {
	Query            string     `json:"query" validate:"required"`
	Limit            int        `json:"limit,omitempty"`
	IncludeNeighbors bool       `json:"includeNeighbors,omitempty"`
	MaxNeighbors     int        `json:"maxNeighbors,omitempty"`
	MaxDistance      *float32   `json:"maxDistance,omitempty"`
	BranchID         *uuid.UUID `json:"branchId,omitempty"`
	Types            []string   `json:"types,omitempty"`
	Labels           []string   `json:"labels,omitempty"`
}

// SearchWithNeighborsResponse is the response for search with neighbors endpoint.
type SearchWithNeighborsResponse struct {
	PrimaryResults []*SearchWithNeighborsResultItem  `json:"primaryResults"`
	Neighbors      map[string][]*GraphObjectResponse `json:"neighbors,omitempty"`
}

// SearchWithNeighborsResultItem wraps a primary result with its search score.
type SearchWithNeighborsResultItem struct {
	Object *GraphObjectResponse `json:"object"`
	Score  float32              `json:"score"`
}

// =============================================================================
// Similar Objects DTOs
// =============================================================================

// SimilarObjectsRequest contains query parameters for similar objects search.
type SimilarObjectsRequest struct {
	Limit       int        `query:"limit"`
	MaxDistance *float32   `query:"maxDistance"`
	MinScore    *float32   `query:"minScore"` // Cosine SIMILARITY (0..1, higher = more similar); converted to MaxDistance
	Type        *string    `query:"type"`
	BranchID    *uuid.UUID `query:"branchId"`
	KeyPrefix   *string    `query:"keyPrefix"`
	LabelsAll   []string   `query:"labelsAll"`
	LabelsAny   []string   `query:"labelsAny"`
}

// SimilarObjectResult represents a single similar object with distance.
type SimilarObjectResult struct {
	ID          uuid.UUID      `json:"id"`
	CanonicalID *uuid.UUID     `json:"canonical_id,omitempty"`
	Version     *int           `json:"version,omitempty"`
	Distance    float32        `json:"distance"`
	ProjectID   *uuid.UUID     `json:"project_id,omitempty"`
	BranchID    *uuid.UUID     `json:"branch_id,omitempty"`
	Type        string         `json:"type"`
	Name        *string        `json:"name,omitempty"`
	Ref         string         `json:"ref"`
	Key         *string        `json:"key,omitempty"`
	Status      *string        `json:"status,omitempty"`
	Properties  map[string]any `json:"properties,omitempty"`
	Labels      []string       `json:"labels,omitempty"`
	CreatedAt   *time.Time     `json:"created_at,omitempty"`
}

// MarshalJSON emits both legacy (id, canonical_id) and new (version_id, entity_id)
// field names for backward compatibility.
func (s SimilarObjectResult) MarshalJSON() ([]byte, error) {
	type Alias SimilarObjectResult
	aux := struct {
		Alias
		VersionID uuid.UUID  `json:"version_id"`
		EntityID  *uuid.UUID `json:"entity_id,omitempty"`
	}{
		Alias:     Alias(s),
		VersionID: s.ID,
		EntityID:  s.CanonicalID,
	}
	return json.Marshal(aux)
}

// =============================================================================
// Graph Expand DTOs
// =============================================================================

// GraphExpandRequest is the request for graph expand endpoint.
type GraphExpandRequest struct {
	RootIDs                       []uuid.UUID            `json:"root_ids" validate:"required,max=50"`
	Direction                     string                 `json:"direction,omitempty"` // "out", "in", "both" (default: "both")
	MaxDepth                      int                    `json:"max_depth,omitempty"` // default: 2, max: 8
	MaxNodes                      int                    `json:"max_nodes,omitempty"` // default: 400, max: 5000
	MaxEdges                      int                    `json:"max_edges,omitempty"` // default: 800, max: 15000
	RelationshipTypes             []string               `json:"relationship_types,omitempty"`
	ObjectTypes                   []string               `json:"object_types,omitempty"`
	Labels                        []string               `json:"labels,omitempty"`
	Projection                    *GraphExpandProjection `json:"projection,omitempty"`
	IncludeRelationshipProperties bool                   `json:"include_relationship_properties,omitempty"`
	QueryContext                  string                 `json:"query_context,omitempty"` // Optional query for relevance-based edge ordering during expansion
}

// GraphExpandProjection specifies property projection options.
type GraphExpandProjection struct {
	IncludeObjectProperties []string `json:"include_object_properties,omitempty"`
	ExcludeObjectProperties []string `json:"exclude_object_properties,omitempty"`
}

// GraphExpandResponse is the response for graph expand endpoint.
type GraphExpandResponse struct {
	Roots           []uuid.UUID      `json:"roots"`
	Nodes           []*ExpandNode    `json:"nodes"`
	Edges           []*ExpandEdge    `json:"edges"`
	Truncated       bool             `json:"truncated"`
	MaxDepthReached int              `json:"max_depth_reached"`
	TotalNodes      int              `json:"total_nodes"`
	Meta            *GraphExpandMeta `json:"meta"`
}

// ExpandNode represents a node in the expand response.
type ExpandNode struct {
	ID          uuid.UUID      `json:"id"`
	CanonicalID uuid.UUID      `json:"canonical_id"`
	Depth       int            `json:"depth"`
	Type        string         `json:"type"`
	Key         *string        `json:"key,omitempty"`
	Labels      []string       `json:"labels"`
	Properties  map[string]any `json:"properties,omitempty"`
}

// MarshalJSON emits both legacy (id, canonical_id) and new (version_id, entity_id)
// field names for backward compatibility.
func (n ExpandNode) MarshalJSON() ([]byte, error) {
	type Alias ExpandNode
	return json.Marshal(struct {
		Alias
		VersionID uuid.UUID `json:"version_id"`
		EntityID  uuid.UUID `json:"entity_id"`
	}{
		Alias:     Alias(n),
		VersionID: n.ID,
		EntityID:  n.CanonicalID,
	})
}

// ExpandEdge represents an edge in the expand response.
type ExpandEdge struct {
	ID         uuid.UUID      `json:"id"`
	Type       string         `json:"type"`
	SrcID      uuid.UUID      `json:"src_id"`
	DstID      uuid.UUID      `json:"dst_id"`
	Properties map[string]any `json:"properties,omitempty"`
}

// GraphExpandMeta contains metadata about the expand request.
type GraphExpandMeta struct {
	Requested       GraphExpandRequested `json:"requested"`
	NodeCount       int                  `json:"node_count"`
	EdgeCount       int                  `json:"edge_count"`
	Truncated       bool                 `json:"truncated"`
	MaxDepthReached int                  `json:"max_depth_reached"`
	ElapsedMs       float64              `json:"elapsed_ms"`
	Filters         *GraphExpandFilters  `json:"filters,omitempty"`
}

// GraphExpandRequested contains the original request parameters.
type GraphExpandRequested struct {
	MaxDepth  int    `json:"max_depth"`
	MaxNodes  int    `json:"max_nodes"`
	MaxEdges  int    `json:"max_edges"`
	Direction string `json:"direction"`
}

// GraphExpandFilters contains the filters applied to the expand.
type GraphExpandFilters struct {
	RelationshipTypes             []string               `json:"relationship_types,omitempty"`
	ObjectTypes                   []string               `json:"object_types,omitempty"`
	Labels                        []string               `json:"labels,omitempty"`
	Projection                    *GraphExpandProjection `json:"projection,omitempty"`
	IncludeRelationshipProperties bool                   `json:"include_relationship_properties,omitempty"`
}

// =============================================================================
// Graph Traverse DTOs
// =============================================================================

// TraverseGraphRequest is the request for graph traverse endpoint.
type TraverseGraphRequest struct {
	RootIDs           []uuid.UUID     `json:"root_ids" validate:"required,max=50"`
	Direction         string          `json:"direction,omitempty"` // "out", "in", "both" (default: "both")
	MaxDepth          int             `json:"max_depth,omitempty"` // default: 2, max: 8
	MaxNodes          int             `json:"max_nodes,omitempty"` // default: 200, max: 5000
	MaxEdges          int             `json:"max_edges,omitempty"` // default: 400, max: 10000
	RelationshipTypes []string        `json:"relationship_types,omitempty"`
	ObjectTypes       []string        `json:"object_types,omitempty"`
	Labels            []string        `json:"labels,omitempty"`
	Limit             int             `json:"limit,omitempty"`          // page size, default: 50, max: 1000
	Offset            int             `json:"offset,omitempty"`         // number of nodes to skip before returning the page
	PageDirection     string          `json:"page_direction,omitempty"` // "forward" or "backward"
	Cursor            *string         `json:"cursor,omitempty"`
	EdgePhases        []EdgePhase     `json:"edgePhases,omitempty"`
	NodeFilter        *Predicate      `json:"nodeFilter,omitempty"`
	EdgeFilter        *Predicate      `json:"edgeFilter,omitempty"`
	ReturnPaths       bool            `json:"returnPaths,omitempty"`
	MaxPathsPerNode   int             `json:"maxPathsPerNode,omitempty"`
	TemporalFilter    *TemporalFilter `json:"temporalFilter,omitempty"`
	FieldStrategy     string          `json:"fieldStrategy,omitempty"` // "full", "compact", "minimal"
	QueryContext      string          `json:"query_context,omitempty"` // Optional: query text for relevance-based edge ordering during BFS
}

// EdgePhase defines a phase in multi-phase traversal.
type EdgePhase struct {
	RelationshipTypes []string `json:"relationshipTypes,omitempty"`
	Direction         string   `json:"direction" validate:"required,oneof=out in both"`
	MaxDepth          int      `json:"maxDepth" validate:"required,min=1,max=8"`
	ObjectTypes       []string `json:"objectTypes,omitempty"`
	Labels            []string `json:"labels,omitempty"`
}

// Predicate defines a filter condition for nodes or edges.
type Predicate struct {
	Path     string `json:"path" validate:"required"` // JSON Pointer path
	Operator string `json:"operator" validate:"required,oneof=equals notEquals contains greaterThan lessThan greaterThanOrEqual lessThanOrEqual in notIn matches exists notExists"`
	Value    any    `json:"value,omitempty"`
}

// TemporalFilter defines point-in-time query parameters.
type TemporalFilter struct {
	AsOf  string `json:"asOf" validate:"required"` // ISO 8601 timestamp
	Field string `json:"field,omitempty"`          // "valid_from", "created_at", "updated_at" (default: "valid_from")
}

// TraverseGraphResponse is the response for graph traverse endpoint.
type TraverseGraphResponse struct {
	Roots               []uuid.UUID     `json:"roots"`
	Nodes               []*TraverseNode `json:"nodes"`
	Edges               []*TraverseEdge `json:"edges"`
	Truncated           bool            `json:"truncated"`
	MaxDepthReached     int             `json:"max_depth_reached"`
	TotalNodes          int             `json:"total_nodes"`
	HasNextPage         bool            `json:"has_next_page"`
	HasPreviousPage     bool            `json:"has_previous_page"`
	NextCursor          *string         `json:"next_cursor,omitempty"`
	PreviousCursor      *string         `json:"previous_cursor,omitempty"`
	ApproxPositionStart int             `json:"approx_position_start"`
	ApproxPositionEnd   int             `json:"approx_position_end"`
	PageDirection       string          `json:"page_direction"`
	QueryTimeMs         *float64        `json:"query_time_ms,omitempty"`
	ResultCount         *int            `json:"result_count,omitempty"`
}

// TraverseNode represents a node in the traverse response.
type TraverseNode struct {
	ID          uuid.UUID      `json:"id"`
	CanonicalID uuid.UUID      `json:"canonical_id"`
	Depth       int            `json:"depth"`
	Type        string         `json:"type"`
	Name        *string        `json:"name,omitempty"`
	Key         *string        `json:"key,omitempty"`
	Labels      []string       `json:"labels"`
	Properties  map[string]any `json:"properties,omitempty"`
	PhaseIndex  *int           `json:"phaseIndex,omitempty"`
	Paths       [][]string     `json:"paths,omitempty"`
}

// MarshalJSON emits both legacy (id, canonical_id) and new (version_id, entity_id)
// field names for backward compatibility.
func (n TraverseNode) MarshalJSON() ([]byte, error) {
	type Alias TraverseNode
	return json.Marshal(struct {
		Alias
		VersionID uuid.UUID `json:"version_id"`
		EntityID  uuid.UUID `json:"entity_id"`
	}{
		Alias:     Alias(n),
		VersionID: n.ID,
		EntityID:  n.CanonicalID,
	})
}

// TraverseEdge represents an edge in the traverse response.
type TraverseEdge struct {
	ID    uuid.UUID `json:"id"`
	Type  string    `json:"type"`
	SrcID uuid.UUID `json:"src_id"`
	DstID uuid.UUID `json:"dst_id"`
}

// =============================================================================
// Branch Merge DTOs
// =============================================================================

// BranchMergeRequest is the request for branch merge endpoint.
//
// Policy controls the overall merge behaviour. When set it overrides ConflictStrategy.
// Valid values:
//
//	"manual"        – classify only, no auto-action, no similarity probe
//	"enrich"        – (default) similarity on (threshold 0.92), fill empty fields, target wins conflicts
//	"enrich_no_sim" – same as enrich but similarity probe disabled
//	"theirs"        – similarity on, target always wins on conflicts
//	"mine"          – similarity on, source always wins on conflicts
//	"mine_no_sim"   – source wins, no similarity probe
//	"partial"       – apply clean changes; leave canonical conflicts and similar pairs for review
//	"newest"        – resolve canonical conflicts deterministically in favour of the newer side
//	                  (no similarity probe); ties are left for review
//	"partial_newest" – partial, plus the deterministic newest-wins canonical-conflict resolution
//	"suggest"       – similarity on, flag similar pairs for human review; block on conflicts
type BranchMergeRequest struct {
	SourceBranchID uuid.UUID `json:"source_branch_id" validate:"required"`
	Execute        bool      `json:"execute,omitempty"`
	Limit          *int      `json:"limit,omitempty"` // Override enumeration limit (testing)

	// Policy is a named preset that bundles similarity + conflict resolution behaviour.
	// Takes precedence over ConflictStrategy when non-empty.
	Policy string `json:"policy,omitempty"`

	// SimilarityThreshold overrides the policy default (0–1). Values closer to 1 are stricter.
	// Only used when the resolved policy enables similarity.
	SimilarityThreshold float32 `json:"similarity_threshold,omitempty"`

	// WaitForEmbeddings returns an error instead of proceeding when the source branch
	// has objects that have not yet been embedded. Useful when the caller wants to ensure
	// full similarity coverage before merging.
	WaitForEmbeddings bool `json:"wait_for_embeddings,omitempty"`

	// ConflictStrategy is the legacy field, used when Policy is empty.
	// "enrich" (default), "overwrite", "preserve_target", "block", "newest"
	ConflictStrategy string `json:"conflict_strategy,omitempty"`

	// ReconcileMaxPerRun caps how many ConflictReconciler calls a single merge
	// may make before subsequent "reconcile" conflicts fall back to
	// deterministic newest-wins. 0 uses the default (50). Only consulted when
	// the resolved conflict action is "reconcile".
	ReconcileMaxPerRun int `json:"reconcile_max_per_run,omitempty"`

	// SameEntityJudge requests the optional decision-model judge over objects
	// the cosine similarity probe classified as "similar". A confident verdict
	// absorbs a duplicate or lets a distinct sibling through as an addition;
	// an uncertain one leaves the pair for review. This is a request, not an
	// override: the project's knowledge-pipeline policy must also enable the
	// judge, and these fields are clamped to it.
	SameEntityJudge bool `json:"same_entity_judge,omitempty"`
	// JudgeThreshold is the minimum calibrated confidence for acting on a
	// judge verdict (0–1). 0 inherits the project policy (default 0.85). A
	// request may raise the floor but never lower it.
	JudgeThreshold float32 `json:"judge_threshold,omitempty"`
	// JudgeMaxPerRun caps judge calls per merge. 0 inherits the project policy
	// (default 50, hard ceiling 1000). A request may lower the cap but never
	// raise it above the policy value. Only consulted when SameEntityJudge is
	// set and the project policy enables the judge.
	JudgeMaxPerRun int `json:"judge_max_per_run,omitempty"`
}

// BranchMergeResponse is the response for branch merge endpoint.
type BranchMergeResponse struct {
	TargetBranchID   *uuid.UUID `json:"target_branch_id,omitempty"` // nil = main graph
	SourceBranchID   uuid.UUID  `json:"source_branch_id"`
	DryRun           bool       `json:"dryRun"`
	Policy           string     `json:"policy,omitempty"`
	ConflictStrategy string     `json:"conflict_strategy,omitempty"`
	// Similarity settings used for this merge
	SimilarityEnabled   bool    `json:"similarity_enabled"`
	SimilarityThreshold float32 `json:"similarity_threshold,omitempty"`
	EmbeddingsPending   int     `json:"embeddings_pending,omitempty"` // source objects without embedding
	TotalObjects        int     `json:"total_objects"`
	UnchangedCount      int     `json:"unchanged_count"`
	AddedCount          int     `json:"added_count"`
	FastForwardCount    int     `json:"fast_forward_count"`
	ConflictCount       int     `json:"conflict_count"`
	// MergedCount is the number of source objects already cloned to the target
	// by a prior merge (merge ledger) and therefore not re-applied.
	MergedCount   int `json:"merged_count,omitempty"`
	ResolvedCount int `json:"resolved_count,omitempty"`
	SkippedCount  int `json:"skipped_count,omitempty"`
	SimilarCount  int `json:"similar_count,omitempty"` // objects matched by similarity
	// JudgeEnabled reports whether the optional decision-model judge ran for
	// this merge. JudgeCalls is how many similarity pairs it judged;
	// JudgeSameEntityCount and JudgeDistinctCount split the confident verdicts
	// into absorbed duplicates and distinct additions. Pairs below the
	// confidence threshold appear in JudgeCalls only.
	JudgeEnabled         bool `json:"judge_enabled,omitempty"`
	JudgeCalls           int  `json:"judge_calls,omitempty"`
	JudgeSameEntityCount int  `json:"judge_same_entity_count,omitempty"`
	JudgeDistinctCount   int  `json:"judge_distinct_count,omitempty"`
	// LeftForReviewCount is the number of source objects that were NOT merged and
	// remain on the source branch for human decision (conflicts preserved and
	// similarity "suggest" matches). Non-zero implies a partial merge.
	LeftForReviewCount int                         `json:"left_for_review_count,omitempty"`
	DeletedCount       *int                        `json:"deleted_count,omitempty"`
	Objects            []*BranchMergeObjectSummary `json:"objects"`
	Truncated          bool                        `json:"truncated,omitempty"`
	HardLimit          *int                        `json:"hard_limit,omitempty"`
	Applied            bool                        `json:"applied,omitempty"`
	AppliedObjects     *int                        `json:"applied_objects,omitempty"`
	// SourceBranchMerged reports whether the source branch row was stamped
	// merged_at by this call. It is the authoritative "did this branch leave the
	// pending backlog" signal; a partial merge applies what it can but leaves the
	// branch open, so Applied alone cannot tell a caller whether to retry (#1844).
	SourceBranchMerged bool `json:"source_branch_merged,omitempty"`
	// Relationship merge info
	RelationshipsTotal            *int                              `json:"relationships_total,omitempty"`
	RelationshipsUnchangedCount   *int                              `json:"relationships_unchanged_count,omitempty"`
	RelationshipsAddedCount       *int                              `json:"relationships_added_count,omitempty"`
	RelationshipsFastForwardCount *int                              `json:"relationships_fast_forward_count,omitempty"`
	RelationshipsConflictCount    *int                              `json:"relationships_conflict_count,omitempty"`
	RelationshipsSimilarCount     *int                              `json:"relationships_similar_count,omitempty"`
	Relationships                 []*BranchMergeRelationshipSummary `json:"relationships,omitempty"`
}

// MergeReadinessResponse is the response for the merge-readiness endpoint.
type MergeReadinessResponse struct {
	Ready             bool `json:"ready"`
	TotalObjects      int  `json:"total_objects"`
	PendingEmbeddings int  `json:"pending_embeddings"`
}

// ExtractionBacklogBranch is one unmerged extraction staging branch that still
// holds objects or relationships not present on the main graph.
type ExtractionBacklogBranch struct {
	ID                uuid.UUID `json:"id"`
	Name              string    `json:"name"`
	OriginLabel       *string   `json:"origin_label,omitempty"`
	CreatedAt         time.Time `json:"created_at"`
	ObjectCount       int       `json:"object_count"`
	RelationshipCount int       `json:"relationship_count"`
}

// ExtractionBacklogResponse is the project-level view of extraction output that
// is still stranded on unmerged staging branches. Default graph reads fall back
// to the main graph (branch_id IS NULL), so this is the objects a reader will not
// see until the branches are merged.
type ExtractionBacklogResponse struct {
	// BranchCount is the number of unmerged extraction branches that still hold
	// at least one live HEAD object or relationship.
	BranchCount int `json:"branch_count"`
	// ObjectCount and RelationshipCount are live HEAD rows on those branches that
	// have not already been cloned to the main graph (the merge ledger is
	// excluded, so the count shrinks as branches are merged).
	ObjectCount       int `json:"object_count"`
	RelationshipCount int `json:"relationship_count"`
	// MainGraphObjectCount is the number of live HEAD objects visible to a
	// default read (branch_id IS NULL).
	MainGraphObjectCount int `json:"main_graph_object_count"`
	// Stranded is true when extraction produced objects but the main graph is
	// empty, i.e. every default read reports an empty knowledge base.
	Stranded bool `json:"stranded"`
	// Branches is one page of the backlog, ordered oldest first; the aggregate
	// counts above always cover every branch.
	Branches          []*ExtractionBacklogBranch `json:"branches"`
	BranchesTruncated bool                       `json:"branches_truncated,omitempty"`
	// NextCursor is the opaque value to pass back as ?cursor= to read the next
	// page. Empty when this page reached the end of the backlog. It exists so a
	// backlog larger than one page can actually be drained: the branch list is
	// capped, and without a way to continue a client could only ever see the
	// oldest page (#1844).
	NextCursor string `json:"next_cursor,omitempty"`
}

// ExtractionBacklogQuery pages the backlog read. Cursor is the NextCursor from
// a previous page; empty starts from the oldest branch. Limit bounds the
// returned branch list (default extractionBacklogBranchPageSize, max
// maxExtractionBacklogBranchPageSize); the aggregate counts always cover every
// pending branch regardless of the page.
type ExtractionBacklogQuery struct {
	Cursor string
	Limit  int
}

// ExtractionBacklogMergeRequest is the request for the one-click backlog merge.
// Execute must be set explicitly: an unset request performs a dry run.
type ExtractionBacklogMergeRequest struct {
	Execute bool `json:"execute"`
	// Limit bounds how many branches one call merges (default 25, max 100).
	// Callers repeat the request while BranchesRemaining is non-zero.
	Limit int `json:"limit,omitempty"`
	// WaitForEmbeddings refuses to merge a branch whose objects are not fully
	// embedded, so similarity classification has full coverage.
	WaitForEmbeddings bool `json:"wait_for_embeddings,omitempty"`
	// Policy is the named merge preset applied to every branch. When both Policy
	// and ConflictStrategy are empty the project's configured pipeline merge
	// policy is used, falling back to "partial". "partial" leaves every conflict
	// for review and therefore never closes a branch, so a caller draining a
	// backlog should pick a resolving policy (e.g. "newest" or "mine_no_sim")
	// when the project policy is "partial" (#1844).
	Policy string `json:"policy,omitempty"`
	// ConflictStrategy is the legacy conflict strategy, passed through to the
	// per-branch merge when Policy is empty.
	ConflictStrategy string `json:"conflict_strategy,omitempty"`
}

// ExtractionBacklogMergeItem is the outcome for one branch in a backlog merge.
type ExtractionBacklogMergeItem struct {
	BranchID uuid.UUID `json:"branch_id"`
	Name     string    `json:"name"`
	// Result is the normal merge response for a successful (or dry-run) merge.
	Result *BranchMergeResponse `json:"result,omitempty"`
	// Error is set when this branch could not be merged; other branches still run.
	Error string `json:"error,omitempty"`
	// Closed reports whether the merge stamped the branch as merged, i.e. it is
	// no longer part of the pending backlog. A branch that was processed but
	// left conflicts for review is not closed and will be returned by the next
	// backlog read, so a client can distinguish progress from a livelock.
	Closed bool `json:"closed"`
}

// ExtractionBacklogMergeResponse is the response for the backlog merge action.
type ExtractionBacklogMergeResponse struct {
	DryRun            bool `json:"dry_run"`
	BranchesTotal     int  `json:"branches_total"`
	BranchesProcessed int  `json:"branches_processed"`
	// BranchesClosed is how many processed branches were stamped merged and so
	// left the backlog. It is 0 for a dry run.
	BranchesClosed int `json:"branches_closed"`
	// BranchesRemaining is the number of branches still pending after this call
	// (total minus closed), not merely total minus processed. A branch that was
	// tried and stayed open still counts, so a caller looping until this is 0
	// can see a livelock instead of a shrinking number that never drains (#1844).
	BranchesRemaining int `json:"branches_remaining"`
	// Policy is the merge policy applied to every branch in this call.
	Policy  string                        `json:"policy"`
	Results []*ExtractionBacklogMergeItem `json:"results"`
	// LeftForReviewCount aggregates the objects the partial policy deliberately
	// left on their branch, so a caller can tell a complete merge from a
	// merge that needs human review.
	LeftForReviewCount int `json:"left_for_review_count"`
}

// BranchMergeObjectSummary represents merge status for a single object.
type BranchMergeObjectSummary struct {
	CanonicalID uuid.UUID `json:"canonical_id"`
	// Status values: "unchanged", "added", "fast_forward", "conflict", "deleted", "similar"
	// "similar" means no canonical_id match was found but a semantically similar object
	// exists in the target above the similarity threshold. The policy determines the action.
	Status       string     `json:"status"`
	Resolution   string     `json:"resolution,omitempty"` // "enriched", "overwritten", "newest_source", "newest_target", "skipped", "absorbed"
	SourceHeadID *uuid.UUID `json:"source_head_id,omitempty"`
	TargetHeadID *uuid.UUID `json:"target_head_id,omitempty"`
	SourcePaths  []string   `json:"source_paths,omitempty"`
	TargetPaths  []string   `json:"target_paths,omitempty"`
	Conflicts    []string   `json:"conflicts,omitempty"`
	EnrichedKeys []string   `json:"enriched_keys,omitempty"` // keys added/updated from source
	// Similarity fields — populated for a similarity-probe candidate. They stay
	// set on an "added" object the judge ruled a distinct entity, as the reason
	// it was probed.
	SimilarityScore   float32    `json:"similarity_score,omitempty"`    // 0–1, higher = more similar
	SimilarTargetID   *uuid.UUID `json:"similar_target_id,omitempty"`   // canonical_id of matched target
	SimilarTargetName string     `json:"similar_target_name,omitempty"` // display name of matched target
	// JudgeVerdict is the optional decision-model answer for this pair, when a
	// judge ran. Decided is false when the answer was below the threshold.
	JudgeVerdict *MergeJudgeRecord `json:"judge_verdict,omitempty"`
	// SameEntityTargetID is the target-branch canonical_id an exact (type,key)
	// same-entity source collapses into. Non-nil when Status is "fast_forward" or
	// "conflict" but the source carried a different canonical ID (a re-extraction
	// of an entity that already exists on the target). The merge resolves the
	// target head across this canonical boundary and remaps source-referencing
	// relationships onto it.
	SameEntityTargetID *uuid.UUID `json:"same_entity_target_id,omitempty"`
}

// BranchMergeRelationshipSummary represents merge status for a single relationship.
type BranchMergeRelationshipSummary struct {
	CanonicalID uuid.UUID `json:"canonical_id"`
	// Status values: "unchanged", "added", "fast_forward", "conflict", "similar"
	Status       string     `json:"status"`
	Resolution   string     `json:"resolution,omitempty"`
	SourceHeadID *uuid.UUID `json:"source_head_id,omitempty"`
	TargetHeadID *uuid.UUID `json:"target_head_id,omitempty"`
	SourceSrcID  *uuid.UUID `json:"source_src_id,omitempty"`
	SourceDstID  *uuid.UUID `json:"source_dst_id,omitempty"`
	TargetSrcID  *uuid.UUID `json:"target_src_id,omitempty"`
	TargetDstID  *uuid.UUID `json:"target_dst_id,omitempty"`
	SourcePaths  []string   `json:"source_paths,omitempty"`
	TargetPaths  []string   `json:"target_paths,omitempty"`
	Conflicts    []string   `json:"conflicts,omitempty"`
	EnrichedKeys []string   `json:"enriched_keys,omitempty"`
	// Similarity fields — populated when Status == "similar"
	SimilarityScore float32    `json:"similarity_score,omitempty"`
	SimilarTargetID *uuid.UUID `json:"similar_target_id,omitempty"`
}

// =============================================================================
// Subgraph Create DTOs
// =============================================================================

// SubgraphObjectRequest is a single object in a subgraph creation request.
// It extends CreateGraphObjectRequest with a client-side placeholder reference (_ref).
// _ref is optional when the object is not referenced by any relationship in the same call.
type SubgraphObjectRequest struct {
	Ref        string         `json:"_ref" validate:"omitempty,max=128"`
	Type       string         `json:"type" validate:"required,max=64"`
	Name       *string        `json:"name,omitempty" validate:"omitempty,max=512"`
	Key        *string        `json:"key,omitempty" validate:"omitempty,max=128"`
	Status     *string        `json:"status,omitempty" validate:"omitempty,max=64"`
	Properties map[string]any `json:"properties,omitempty"`
	Labels     []string       `json:"labels,omitempty" validate:"omitempty,max=32,dive,max=64"`
	BranchID   *uuid.UUID     `json:"branch_id,omitempty"`
}

// SubgraphRelationshipRequest is a single relationship in a subgraph creation request.
// Endpoints may be specified as _ref placeholders (src_ref/dst_ref) for objects defined
// in the same request, or as real UUIDs (src_id/dst_id) for pre-existing objects.
// src_ref takes precedence over src_id; dst_ref takes precedence over dst_id.
type SubgraphRelationshipRequest struct {
	Type       string         `json:"type" validate:"required,max=64"`
	SrcRef     string         `json:"src_ref,omitempty" validate:"omitempty,max=128"`
	DstRef     string         `json:"dst_ref,omitempty" validate:"omitempty,max=128"`
	SrcID      *uuid.UUID     `json:"src_id,omitempty"`
	DstID      *uuid.UUID     `json:"dst_id,omitempty"`
	Properties map[string]any `json:"properties,omitempty"`
	Weight     *float32       `json:"weight,omitempty"`
}

// CreateSubgraphRequest is the request body for atomic subgraph creation.
type CreateSubgraphRequest struct {
	Objects       []SubgraphObjectRequest       `json:"objects" validate:"required,min=1,max=500"`
	Relationships []SubgraphRelationshipRequest `json:"relationships,omitempty" validate:"omitempty,max=500"`
}

// CreateSubgraphResponse is the response for atomic subgraph creation.
type CreateSubgraphResponse struct {
	Objects       []*GraphObjectResponse       `json:"objects"`
	Relationships []*GraphRelationshipResponse `json:"relationships"`
	RefMap        map[string]uuid.UUID         `json:"ref_map"`
}

// =============================================================================
// Move Object DTOs
// =============================================================================

// MoveObjectRequest is the request body for moving an object to a different branch.
// TargetBranchID is the destination branch UUID. Use nil (JSON null) to move to main.
type MoveObjectRequest struct {
	TargetBranchID *uuid.UUID `json:"target_branch_id"`
}

// MoveObjectResponse is the response for a move object operation.
type MoveObjectResponse struct {
	Object             *GraphObjectResponse `json:"object"`
	MovedRelationships int                  `json:"moved_relationships"`
	SourceBranchID     *uuid.UUID           `json:"source_branch_id,omitempty"`
	TargetBranchID     *uuid.UUID           `json:"target_branch_id,omitempty"`
}

// =============================================================================
// Fork Branch DTOs
// =============================================================================

// ForkBranchRequest is the request body for forking a branch.
// Creates a new branch and copies objects (and their relationships) from the source.
type ForkBranchRequest struct {
	Name        string   `json:"name" validate:"required"`
	Description *string  `json:"description,omitempty"`
	FilterTypes []string `json:"filter_types,omitempty"` // If set, only copy objects of these types
	// Attribution is who or what created the fork. Server-derived and never
	// bound from a request body (json:"-"), so an API or MCP caller cannot claim
	// to be another source. Nil means manual.
	Attribution *branchorigin.Attribution `json:"-"`
}

// ForkBranchResponse is the response for a fork branch operation.
type ForkBranchResponse struct {
	BranchID             string `json:"branch_id"`
	BranchName           string `json:"branch_name"`
	SourceBranchID       string `json:"source_branch_id"`
	CopiedObjects        int    `json:"copied_objects"`
	CopiedRelationships  int    `json:"copied_relationships"`
	SkippedRelationships int    `json:"skipped_relationships"` // Relationships where one end was filtered out
}

// =============================================================================
// Bulk Action by Filter DTOs
// =============================================================================

// BulkAction constants define the supported bulk operation types.
const (
	BulkActionUpdateStatus      = "update_status"
	BulkActionSoftDelete        = "soft_delete"
	BulkActionHardDelete        = "hard_delete"
	BulkActionMergeProperties   = "merge_properties"
	BulkActionReplaceProperties = "replace_properties"
	BulkActionSetLabels         = "set_labels"
	BulkActionAddLabels         = "add_labels"
	BulkActionRemoveLabels      = "remove_labels"
)

// BulkActionFilter defines what objects to target in a bulk operation.
type BulkActionFilter struct {
	Types           []string         `json:"types,omitempty"`
	PropertyFilters []PropertyFilter `json:"property_filters,omitempty"`
	Labels          []string         `json:"labels,omitempty"`
	CreatedAfter    *time.Time       `json:"created_after,omitempty"`
	Namespace       *string          `json:"namespace,omitempty"`
}

// BulkActionRequest is the request body for a filter-then-action bulk operation.
type BulkActionRequest struct {
	Filter     BulkActionFilter `json:"filter" validate:"required"`
	Action     string           `json:"action" validate:"required"`
	Value      string           `json:"value,omitempty"`      // For update_status
	Properties map[string]any   `json:"properties,omitempty"` // For merge/replace_properties
	Labels     []string         `json:"labels,omitempty"`     // For add/remove/set_labels
	Limit      int              `json:"limit,omitempty"`      // Default 1000, max 100000
	DryRun     bool             `json:"dry_run,omitempty"`
}

// BulkActionResponse is the response from a bulk action operation.
type BulkActionResponse struct {
	Matched  int  `json:"matched"`
	Affected int  `json:"affected"`
	Errors   int  `json:"errors"`
	DryRun   bool `json:"dry_run"`
}
