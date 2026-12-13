package schemaregistry

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"time"

	sdkerrors "github.com/emergent-company/emergent.memory/apps/server/pkg/sdk/errors"
)

// UnmergeTypeRequest is the body of an unmerge. Everything the operation needs
// is on the merge's ledger row, so the body carries only the dry run.
type UnmergeTypeRequest struct {
	DryRun bool `json:"dry_run,omitempty"`
}

// UnmergeMemberRef names one member a merge the unmerge could not restore
// because it was written after the merge.
type UnmergeMemberRef struct {
	ObjectID string  `json:"object_id"`
	Key      *string `json:"key,omitempty"`
}

// UnmergeKeyRestore is one member whose key the unmerge puts back.
type UnmergeKeyRestore struct {
	ObjectID    string `json:"object_id"`
	PreviousKey string `json:"previous_key"`
	CurrentKey  string `json:"current_key"`
}

// UnmergeTypeResult reports an unmerge, applied or planned (DryRun).
type UnmergeTypeResult struct {
	DryRun                 bool                   `json:"dry_run"`
	MergeID                string                 `json:"merge_id"`
	Source                 string                 `json:"source"`
	Target                 string                 `json:"target"`
	SourceRegistryID       string                 `json:"source_registry_id"`
	TargetRegistryID       string                 `json:"target_registry_id"`
	ArchivedTypeName       string                 `json:"archived_type_name"`
	Mapping                []MergePropertyMapping `json:"mapping"`
	UnrestorableProperties []string               `json:"unrestorable_properties,omitempty"`
	ObjectCount            int                    `json:"object_count"`
	HistoryRowCount        int                    `json:"history_row_count"`
	KeyRestores            []UnmergeKeyRestore    `json:"key_restores,omitempty"`
	EditedObjects          []UnmergeMemberRef     `json:"edited_objects,omitempty"`
	UnmergedAt             *time.Time             `json:"unmerged_at,omitempty"`
	Reembedded             int                    `json:"reembedded,omitempty"`
	Warnings               []string               `json:"warnings,omitempty"`
}

// UnmergeType undoes the conversion a merge recorded, restoring the objects it
// retyped and the registry row it retired.
// POST /api/schema-registry/projects/:projectId/merges/:mergeId/unmerge
func (c *Client) UnmergeType(ctx context.Context, projectID, mergeID string, req *UnmergeTypeRequest) (*UnmergeTypeResult, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, "POST", c.base+"/api/schema-registry/projects/"+url.PathEscape(projectID)+"/merges/"+url.PathEscape(mergeID)+"/unmerge", bytes.NewReader(body))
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

	var result UnmergeTypeResult
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, fmt.Errorf("failed to decode response: %w", err)
	}

	return &result, nil
}
