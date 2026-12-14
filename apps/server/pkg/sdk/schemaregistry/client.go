// Package schemaregistry provides the Schema Registry service client for the Memory API SDK.
package schemaregistry

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/emergent-company/emergent.memory/apps/server/pkg/sdk/auth"
	sdkerrors "github.com/emergent-company/emergent.memory/apps/server/pkg/sdk/errors"
)

// Client provides access to the Schema Registry API.
type Client struct {
	http      *http.Client
	base      string
	auth      auth.Provider
	mu        sync.RWMutex
	orgID     string
	projectID string
}

// NewClient creates a new schema registry client.
func NewClient(httpClient *http.Client, baseURL string, authProvider auth.Provider, orgID, projectID string) *Client {
	return &Client{
		http:      httpClient,
		base:      baseURL,
		auth:      authProvider,
		orgID:     orgID,
		projectID: projectID,
	}
}

// SetContext sets the organization and project context.
func (c *Client) SetContext(orgID, projectID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.orgID = orgID
	c.projectID = projectID
}

// ProjectID returns the project the client is scoped to.
func (c *Client) ProjectID() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.projectID
}

// SchemaRegistryEntry is one registered object type as the API reports it.
type SchemaRegistryEntry struct {
	ID                  string                 `json:"id"`
	Type                string                 `json:"type"`
	Source              string                 `json:"source"`
	Namespace           *string                `json:"namespace,omitempty"`
	SchemaID            *string                `json:"schema_id,omitempty"`
	SchemaName          *string                `json:"schema_name,omitempty"`
	SchemaVersion       int                    `json:"schema_version"`
	JSONSchema          json.RawMessage        `json:"json_schema"`
	UIConfig            map[string]interface{} `json:"ui_config"`
	ExtractionConfig    map[string]interface{} `json:"extraction_config"`
	Enabled             bool                   `json:"enabled"`
	DiscoveryConfidence *float64               `json:"discovery_confidence,omitempty"`
	Description         *string                `json:"description,omitempty"`
	ObjectCount         int                    `json:"object_count,omitempty"`
	// ParentType is the type's immediate parent in the object-type tree; nil for
	// the reserved root and for a row the hierarchy reconciliation has not
	// parented yet. The key follows the server's registry entity (`parentType`),
	// so it is populated by CreateType/UpdateType as well as by the list and get
	// reads.
	ParentType *string `json:"parentType,omitempty"`
	// Projected marks a row that exists only to make a descendant's ancestor
	// chain resolvable. A projected row has no pack declaration, so extraction
	// is not offered it.
	Projected bool `json:"projected"`
	// ProjectedAncestors is set only on a create/update response: it names, in
	// chain order (deepest ancestor first), the catalogue types the write
	// installed on the caller's behalf to make the declared parent resolvable.
	// It is empty when nothing was projected. The list and get reads do not
	// report it.
	ProjectedAncestors    []string               `json:"projectedAncestors,omitempty"`
	CreatedAt             time.Time              `json:"created_at"`
	UpdatedAt             time.Time              `json:"updated_at"`
	OutgoingRelationships []RelationshipTypeInfo `json:"outgoing_relationships,omitempty"`
	IncomingRelationships []RelationshipTypeInfo `json:"incoming_relationships,omitempty"`
}

// RelationshipTypeInfo describes a relationship type for a specific object type.
type RelationshipTypeInfo struct {
	Type         string   `json:"type"`
	Label        *string  `json:"label,omitempty"`
	InverseLabel *string  `json:"inverse_label,omitempty"`
	Description  *string  `json:"description,omitempty"`
	TargetTypes  []string `json:"target_types,omitempty"`
	SourceTypes  []string `json:"source_types,omitempty"`
}

// SchemaRegistryStats contains statistics for a project's schema registry.
type SchemaRegistryStats struct {
	TotalTypes       int `json:"total_types"`
	EnabledTypes     int `json:"enabled_types"`
	TemplateTypes    int `json:"template_types"`
	CustomTypes      int `json:"custom_types"`
	DiscoveredTypes  int `json:"discovered_types"`
	TotalObjects     int `json:"total_objects"`
	TypesWithObjects int `json:"types_with_objects"`
}

// ListTypesOptions holds query parameters for listing types.
type ListTypesOptions struct {
	EnabledOnly *bool  // Filter enabled types only (default true on server)
	Source      string // Filter by source: "template", "custom", "discovered", "all"
	Search      string // Search in type names
	// Namespace filters by namespace. Empty = only NULL-namespace types (default).
	// Set to "all" to return all types regardless of namespace.
	// Set to a specific value to return types in that namespace.
	Namespace string
}

// CreateTypeRequest is the request to register a custom object type for a project.
type CreateTypeRequest struct {
	TypeName         string          `json:"type_name"`
	Namespace        *string         `json:"namespace,omitempty"`
	Description      *string         `json:"description,omitempty"`
	JSONSchema       json.RawMessage `json:"json_schema"`
	UIConfig         json.RawMessage `json:"ui_config,omitempty"`
	ExtractionConfig json.RawMessage `json:"extraction_config,omitempty"`
	Enabled          *bool           `json:"enabled,omitempty"` // defaults to true
	// Parent is the type's immediate parent in the object-type tree. Omitted or
	// empty means the reserved root, so a top-level type need not name it.
	// Naming a type the project has not installed projects that type's
	// catalogue ancestor chain, which the response reports as ProjectedAncestors.
	Parent *string `json:"parent,omitempty"`
}

// UpdateTypeRequest is the request to update a registered type.
type UpdateTypeRequest struct {
	Namespace        *string         `json:"namespace,omitempty"` // set to "" to clear namespace
	Description      *string         `json:"description,omitempty"`
	JSONSchema       json.RawMessage `json:"json_schema,omitempty"`
	UIConfig         json.RawMessage `json:"ui_config,omitempty"`
	ExtractionConfig json.RawMessage `json:"extraction_config,omitempty"`
	Enabled          *bool           `json:"enabled,omitempty"`
	// Parent is the type's immediate parent in the object-type tree. Omitted or
	// empty leaves the stored parent unchanged (it does not mean "no parent"),
	// which is the same distinction the server makes.
	Parent *string `json:"parent,omitempty"`
}

// setHeaders adds auth and context headers to the request.
func (c *Client) setHeaders(req *http.Request) error {
	if err := c.auth.Authenticate(req); err != nil {
		return fmt.Errorf("authentication failed: %w", err)
	}
	c.mu.RLock()
	orgID := c.orgID
	projectID := c.projectID
	c.mu.RUnlock()
	if orgID != "" {
		req.Header.Set("X-Org-ID", orgID)
	}
	if projectID != "" {
		req.Header.Set("X-Project-ID", projectID)
	}
	return nil
}

// GetProjectTypes returns all object types registered for a project.
func (c *Client) GetProjectTypes(ctx context.Context, projectID string, opts *ListTypesOptions) ([]SchemaRegistryEntry, error) {
	u, err := url.Parse(c.base + "/api/schema-registry/projects/" + url.PathEscape(projectID))
	if err != nil {
		return nil, fmt.Errorf("failed to parse URL: %w", err)
	}

	q := u.Query()
	if opts != nil {
		if opts.EnabledOnly != nil {
			q.Set("enabled_only", fmt.Sprintf("%t", *opts.EnabledOnly))
		}
		if opts.Source != "" {
			q.Set("source", opts.Source)
		}
		if opts.Search != "" {
			q.Set("search", opts.Search)
		}
		if opts.Namespace != "" {
			q.Set("namespace", opts.Namespace)
		}
	}
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, "GET", u.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	if err := c.setHeaders(req); err != nil {
		return nil, err
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		return nil, sdkerrors.ParseErrorResponse(resp)
	}

	var types []SchemaRegistryEntry
	if err := json.NewDecoder(resp.Body).Decode(&types); err != nil {
		return nil, fmt.Errorf("failed to decode response: %w", err)
	}

	return types, nil
}

// GetObjectType returns a specific object type definition by name.
func (c *Client) GetObjectType(ctx context.Context, projectID, typeName string) (*SchemaRegistryEntry, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", c.base+"/api/schema-registry/projects/"+url.PathEscape(projectID)+"/types/"+url.PathEscape(typeName), nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	if err := c.setHeaders(req); err != nil {
		return nil, err
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		return nil, sdkerrors.ParseErrorResponse(resp)
	}

	var entry SchemaRegistryEntry
	if err := json.NewDecoder(resp.Body).Decode(&entry); err != nil {
		return nil, fmt.Errorf("failed to decode response: %w", err)
	}

	return &entry, nil
}

// GetTypeStats returns statistics about a project's schema registry.
func (c *Client) GetTypeStats(ctx context.Context, projectID string) (*SchemaRegistryStats, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", c.base+"/api/schema-registry/projects/"+url.PathEscape(projectID)+"/stats", nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	if err := c.setHeaders(req); err != nil {
		return nil, err
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		return nil, sdkerrors.ParseErrorResponse(resp)
	}

	var stats SchemaRegistryStats
	if err := json.NewDecoder(resp.Body).Decode(&stats); err != nil {
		return nil, fmt.Errorf("failed to decode response: %w", err)
	}

	return &stats, nil
}

// CreateType registers a new custom object type for a project.
// POST /api/schema-registry/projects/:projectId/types
func (c *Client) CreateType(ctx context.Context, projectID string, req *CreateTypeRequest) (*SchemaRegistryEntry, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, "POST", c.base+"/api/schema-registry/projects/"+url.PathEscape(projectID)+"/types", bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")

	if err := c.setHeaders(httpReq); err != nil {
		return nil, err
	}

	resp, err := c.http.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		return nil, sdkerrors.ParseErrorResponse(resp)
	}

	var entry SchemaRegistryEntry
	if err := json.NewDecoder(resp.Body).Decode(&entry); err != nil {
		return nil, fmt.Errorf("failed to decode response: %w", err)
	}

	return &entry, nil
}

// UpdateType updates an existing type in the project schema registry.
// PUT /api/schema-registry/projects/:projectId/types/:typeName
func (c *Client) UpdateType(ctx context.Context, projectID, typeName string, req *UpdateTypeRequest) (*SchemaRegistryEntry, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, "PUT", c.base+"/api/schema-registry/projects/"+url.PathEscape(projectID)+"/types/"+url.PathEscape(typeName), bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")

	if err := c.setHeaders(httpReq); err != nil {
		return nil, err
	}

	resp, err := c.http.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		return nil, sdkerrors.ParseErrorResponse(resp)
	}

	var entry SchemaRegistryEntry
	if err := json.NewDecoder(resp.Body).Decode(&entry); err != nil {
		return nil, fmt.Errorf("failed to decode response: %w", err)
	}

	return &entry, nil
}

// DeleteType removes a type from the project schema registry.
// DELETE /api/schema-registry/projects/:projectId/types/:typeName
func (c *Client) DeleteType(ctx context.Context, projectID, typeName string) error {
	httpReq, err := http.NewRequestWithContext(ctx, "DELETE", c.base+"/api/schema-registry/projects/"+url.PathEscape(projectID)+"/types/"+url.PathEscape(typeName), nil)
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}

	if err := c.setHeaders(httpReq); err != nil {
		return err
	}

	resp, err := c.http.Do(httpReq)
	if err != nil {
		return fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		return sdkerrors.ParseErrorResponse(resp)
	}

	_, _ = io.Copy(io.Discard, resp.Body)
	return nil
}

// RetiredType is the archived form a retirement leaves behind.
type RetiredType struct {
	TypeName         string    `json:"typeName"`
	ArchivedTypeName string    `json:"archivedTypeName"`
	SupersededAt     time.Time `json:"supersededAt"`
}

// RetireType retires a type in place, preserving its definition history and
// freeing the original spelling for a new declaration.
// POST /api/schema-registry/projects/:projectId/types/:typeName/retire
func (c *Client) RetireType(ctx context.Context, projectID, typeName string) (*RetiredType, error) {
	httpReq, err := http.NewRequestWithContext(ctx, "POST", c.base+"/api/schema-registry/projects/"+url.PathEscape(projectID)+"/types/"+url.PathEscape(typeName)+"/retire", nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	if err := c.setHeaders(httpReq); err != nil {
		return nil, err
	}

	resp, err := c.http.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		return nil, sdkerrors.ParseErrorResponse(resp)
	}

	var retired RetiredType
	if err := json.NewDecoder(resp.Body).Decode(&retired); err != nil {
		return nil, fmt.Errorf("failed to decode response: %w", err)
	}

	return &retired, nil
}

// MergePropertyMapping is one declared source property's destination: To moves it
// (and its value on every object) to that name, Drop removes it.
type MergePropertyMapping struct {
	From string `json:"from"`
	To   string `json:"to,omitempty"`
	Drop bool   `json:"drop,omitempty"`
}

// MergeTypeRequest is the body of a type merge. The source type is the path
// parameter.
type MergeTypeRequest struct {
	Target          string                 `json:"target"`
	Properties      []MergePropertyMapping `json:"properties,omitempty"`
	Force           bool                   `json:"force,omitempty"`
	OnKeyConflict   string                 `json:"on_key_conflict,omitempty"`
	OnValueConflict string                 `json:"on_value_conflict,omitempty"`
	DryRun          bool                   `json:"dry_run,omitempty"`
}

// MergeKeyRewrite is one live source object whose key the merge renames.
type MergeKeyRewrite struct {
	Key      string  `json:"key"`
	NewKey   string  `json:"new_key"`
	BranchID *string `json:"branch_id,omitempty"`
}

// MergeKeyConflict is one key held live by both a source and a target object.
type MergeKeyConflict struct {
	Key      string  `json:"key"`
	BranchID *string `json:"branch_id,omitempty"`
}

// MergeValueConflict is one object that already holds a different value under a
// destination property.
type MergeValueConflict struct {
	ObjectID string  `json:"object_id"`
	Key      *string `json:"key,omitempty"`
	From     string  `json:"from"`
	To       string  `json:"to"`
}

// MergeTypeResult reports a merge, applied or planned (DryRun).
type MergeTypeResult struct {
	DryRun                   bool                   `json:"dry_run"`
	Source                   string                 `json:"source"`
	Target                   string                 `json:"target"`
	SourceRegistryID         string                 `json:"source_registry_id"`
	TargetRegistryID         string                 `json:"target_registry_id"`
	Mapping                  []MergePropertyMapping `json:"mapping"`
	SourceProperties         []string               `json:"source_properties,omitempty"`
	UnmappedSourceProperties []string               `json:"unmapped_source_properties,omitempty"`
	UnknownSourceProperties  []string               `json:"unknown_source_properties,omitempty"`
	UndeclaredOnTarget       []string               `json:"undeclared_on_target,omitempty"`
	ObjectCount              int                    `json:"object_count"`
	HistoryRowCount          int                    `json:"history_row_count"`
	KeyConflicts             []MergeKeyConflict     `json:"key_conflicts,omitempty"`
	KeyRewrites              []MergeKeyRewrite      `json:"key_rewrites,omitempty"`
	ValueConflicts           []MergeValueConflict   `json:"value_conflicts,omitempty"`
	ValueConflictCount       int                    `json:"value_conflict_count,omitempty"`
	ArchivedTypeName         string                 `json:"archived_type_name,omitempty"`
	SupersededAt             *time.Time             `json:"superseded_at,omitempty"`
	MergeID                  string                 `json:"merge_id,omitempty"`
	Reembedded               int                    `json:"reembedded,omitempty"`
	Warnings                 []string               `json:"warnings,omitempty"`
}

// MergeType folds a type into another type the project declares, retyping its
// objects through an explicit property map and retiring the source type.
// POST /api/schema-registry/projects/:projectId/types/:typeName/merge
func (c *Client) MergeType(ctx context.Context, projectID, typeName string, req *MergeTypeRequest) (*MergeTypeResult, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, "POST", c.base+"/api/schema-registry/projects/"+url.PathEscape(projectID)+"/types/"+url.PathEscape(typeName)+"/merge", bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")

	if err := c.setHeaders(httpReq); err != nil {
		return nil, err
	}

	resp, err := c.http.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		return nil, sdkerrors.ParseErrorResponse(resp)
	}

	var result MergeTypeResult
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, fmt.Errorf("failed to decode response: %w", err)
	}

	return &result, nil
}

// CatalogueTypesQuery narrows a catalogue browse. Zero values mean "no filter";
// a zero Limit means "the whole matching catalogue".
type CatalogueTypesQuery struct {
	Query         string
	Category      string
	InstalledOnly bool
	Limit         int
}

// CatalogueType is one shipped catalogue type as it applies to a project.
type CatalogueType struct {
	Name        string   `json:"name"`
	Label       string   `json:"label,omitempty"`
	Description string   `json:"description,omitempty"`
	Category    string   `json:"category,omitempty"`
	Parent      string   `json:"parent,omitempty"`
	Origin      string   `json:"origin"`
	Installed   bool     `json:"installed"`
	Projected   bool     `json:"projected,omitempty"`
	Properties  []string `json:"properties"`
}

// CatalogueTypesResult is the shipped catalogue as it applies to one project.
type CatalogueTypesResult struct {
	Version string          `json:"version,omitempty"`
	Total   int             `json:"total"`
	Types   []CatalogueType `json:"types"`
}

// CatalogueTypes returns the shipped catalogue as it applies to a project,
// marking which types the project already holds.
// GET /api/schema-registry/projects/:projectId/catalog/types
func (c *Client) CatalogueTypes(ctx context.Context, projectID string, query CatalogueTypesQuery) (*CatalogueTypesResult, error) {
	params := url.Values{}
	if query.Query != "" {
		params.Set("query", query.Query)
	}
	if query.Category != "" {
		params.Set("category", query.Category)
	}
	if query.InstalledOnly {
		params.Set("installed", "true")
	}
	if query.Limit > 0 {
		params.Set("limit", fmt.Sprintf("%d", query.Limit))
	}
	endpoint := c.base + "/api/schema-registry/projects/" + url.PathEscape(projectID) + "/catalog/types"
	if encoded := params.Encode(); encoded != "" {
		endpoint += "?" + encoded
	}

	httpReq, err := http.NewRequestWithContext(ctx, "GET", endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	if err := c.setHeaders(httpReq); err != nil {
		return nil, err
	}

	resp, err := c.http.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		return nil, sdkerrors.ParseErrorResponse(resp)
	}

	var result CatalogueTypesResult
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, fmt.Errorf("failed to decode response: %w", err)
	}
	return &result, nil
}

// MergeCandidate is one plausible target for a source type, with the property
// overlap a merge onto it would have to cover.
type MergeCandidate struct {
	Name                     string   `json:"name"`
	Label                    string   `json:"label,omitempty"`
	Description              string   `json:"description,omitempty"`
	Category                 string   `json:"category,omitempty"`
	Parent                   string   `json:"parent,omitempty"`
	Origin                   string   `json:"origin"`
	Installed                bool     `json:"installed"`
	SharedProperties         []string `json:"shared_properties"`
	UnmappedSourceProperties []string `json:"unmapped_source_properties"`
	AdditionalProperties     []string `json:"additional_properties,omitempty"`
	PropertyOverlap          float64  `json:"property_overlap"`
}

// MergeCandidatesResult is the ranked shortlist for one source type.
type MergeCandidatesResult struct {
	Source           string           `json:"source"`
	SourceOrigin     string           `json:"source_origin"`
	SourceProperties []string         `json:"source_properties"`
	Candidates       []MergeCandidate `json:"candidates"`
}

// MergeCandidates ranks the types a source type could be folded into.
// GET /api/schema-registry/projects/:projectId/types/:typeName/merge/candidates
func (c *Client) MergeCandidates(ctx context.Context, projectID, typeName string, limit int) (*MergeCandidatesResult, error) {
	endpoint := c.base + "/api/schema-registry/projects/" + url.PathEscape(projectID) + "/types/" + url.PathEscape(typeName) + "/merge/candidates"
	if limit > 0 {
		endpoint += "?limit=" + url.QueryEscape(fmt.Sprintf("%d", limit))
	}

	httpReq, err := http.NewRequestWithContext(ctx, "GET", endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	if err := c.setHeaders(httpReq); err != nil {
		return nil, err
	}

	resp, err := c.http.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		return nil, sdkerrors.ParseErrorResponse(resp)
	}

	var result MergeCandidatesResult
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, fmt.Errorf("failed to decode response: %w", err)
	}
	return &result, nil
}

// MergeEdgePairConflict is one live (source, target) endpoint pair held on the
// same branch by both the source and the target relationship type.
type MergeEdgePairConflict struct {
	SrcID    string  `json:"src_id"`
	DstID    string  `json:"dst_id"`
	BranchID *string `json:"branch_id,omitempty"`
}

// MergeRelationshipValueConflict is one relationship that already holds a
// different value under a destination property.
type MergeRelationshipValueConflict struct {
	RelationshipID string `json:"relationship_id"`
	From           string `json:"from"`
	To             string `json:"to"`
}

// MergeEdgeTypeResult reports a relationship-type merge, applied or planned.
type MergeEdgeTypeResult struct {
	DryRun                   bool                             `json:"dry_run"`
	Source                   string                           `json:"source"`
	Target                   string                           `json:"target"`
	SourceRegistryIDs        []string                         `json:"source_registry_ids"`
	TargetRegistryIDs        []string                         `json:"target_registry_ids"`
	Mapping                  []MergePropertyMapping           `json:"mapping"`
	SourceProperties         []string                         `json:"source_properties,omitempty"`
	UnmappedSourceProperties []string                         `json:"unmapped_source_properties,omitempty"`
	UnknownSourceProperties  []string                         `json:"unknown_source_properties,omitempty"`
	UndeclaredOnTarget       []string                         `json:"undeclared_on_target,omitempty"`
	RelationshipCount        int                              `json:"relationship_count"`
	HistoryRowCount          int                              `json:"history_row_count"`
	PairConflicts            []MergeEdgePairConflict          `json:"pair_conflicts,omitempty"`
	ValueConflicts           []MergeRelationshipValueConflict `json:"value_conflicts,omitempty"`
	ValueConflictCount       int                              `json:"value_conflict_count,omitempty"`
	ArchivedTypeNames        []string                         `json:"archived_type_names,omitempty"`
	SupersededAt             *time.Time                       `json:"superseded_at,omitempty"`
	MergeID                  string                           `json:"merge_id,omitempty"`
	Reembedded               int                              `json:"reembedded,omitempty"`
	Warnings                 []string                         `json:"warnings,omitempty"`
}

// MergeEdgeType folds a relationship type into another type the project
// declares, retyping its edges through an explicit property map and retiring the
// source type. It takes the same request body as MergeType.
// POST /api/schema-registry/projects/:projectId/edge-types/:typeName/merge
func (c *Client) MergeEdgeType(ctx context.Context, projectID, typeName string, req *MergeTypeRequest) (*MergeEdgeTypeResult, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, "POST", c.base+"/api/schema-registry/projects/"+url.PathEscape(projectID)+"/edge-types/"+url.PathEscape(typeName)+"/merge", bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")

	if err := c.setHeaders(httpReq); err != nil {
		return nil, err
	}

	resp, err := c.http.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		return nil, sdkerrors.ParseErrorResponse(resp)
	}

	var result MergeEdgeTypeResult
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, fmt.Errorf("failed to decode response: %w", err)
	}

	return &result, nil
}

// CreateRelationshipTypeRequest is the request to create or update a relationship type.
type CreateRelationshipTypeRequest struct {
	Name         string `json:"name"`
	Label        string `json:"label,omitempty"`
	InverseLabel string `json:"inverse_label,omitempty"`
	Description  string `json:"description,omitempty"`
	SourceType   string `json:"source_type,omitempty"`
	TargetType   string `json:"target_type,omitempty"`
}

// ListRelationshipTypes returns all relationship types for a project.
// GET /api/schema-registry/projects/:projectId/relationship-types
func (c *Client) ListRelationshipTypes(ctx context.Context, projectID string) ([]RelationshipTypeInfo, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", c.base+"/api/schema-registry/projects/"+url.PathEscape(projectID)+"/relationship-types", nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	if err := c.setHeaders(req); err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil, sdkerrors.ParseErrorResponse(resp)
	}
	var types []RelationshipTypeInfo
	if err := json.NewDecoder(resp.Body).Decode(&types); err != nil {
		return nil, fmt.Errorf("failed to decode response: %w", err)
	}
	return types, nil
}

// CreateRelationshipType registers a new relationship type for a project.
// POST /api/schema-registry/projects/:projectId/relationship-types
func (c *Client) CreateRelationshipType(ctx context.Context, projectID string, req *CreateRelationshipTypeRequest) (*RelationshipTypeInfo, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, "POST", c.base+"/api/schema-registry/projects/"+url.PathEscape(projectID)+"/relationship-types", bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if err := c.setHeaders(httpReq); err != nil {
		return nil, err
	}
	resp, err := c.http.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil, sdkerrors.ParseErrorResponse(resp)
	}
	var info RelationshipTypeInfo
	if err := json.NewDecoder(resp.Body).Decode(&info); err != nil {
		return nil, fmt.Errorf("failed to decode response: %w", err)
	}
	return &info, nil
}

// UpdateRelationshipType updates an existing relationship type for a project.
// PUT /api/schema-registry/projects/:projectId/relationship-types/:name
func (c *Client) UpdateRelationshipType(ctx context.Context, projectID, name string, req *CreateRelationshipTypeRequest) (*RelationshipTypeInfo, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, "PUT", c.base+"/api/schema-registry/projects/"+url.PathEscape(projectID)+"/relationship-types/"+url.PathEscape(name), bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if err := c.setHeaders(httpReq); err != nil {
		return nil, err
	}
	resp, err := c.http.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil, sdkerrors.ParseErrorResponse(resp)
	}
	var info RelationshipTypeInfo
	if err := json.NewDecoder(resp.Body).Decode(&info); err != nil {
		return nil, fmt.Errorf("failed to decode response: %w", err)
	}
	return &info, nil
}

// DeleteRelationshipType removes a relationship type from a project.
// DELETE /api/schema-registry/projects/:projectId/relationship-types/:name
func (c *Client) DeleteRelationshipType(ctx context.Context, projectID, name string) error {
	httpReq, err := http.NewRequestWithContext(ctx, "DELETE", c.base+"/api/schema-registry/projects/"+url.PathEscape(projectID)+"/relationship-types/"+url.PathEscape(name), nil)
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}
	if err := c.setHeaders(httpReq); err != nil {
		return err
	}
	resp, err := c.http.Do(httpReq)
	if err != nil {
		return fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return sdkerrors.ParseErrorResponse(resp)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	return nil
}
