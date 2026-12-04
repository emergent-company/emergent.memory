package agents

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/emergent-company/emergent.memory/domain/extraction/agents"
	"github.com/emergent-company/emergent.memory/domain/graph"
)

// WorkObjectStore is the minimal graph surface the agents domain needs to
// dispatch to, and correctly claim and transition, work objects under the
// versioned write model. It is implemented by the graph service and injected
// via fx.
type WorkObjectStore interface {
	// GetHeadObject returns the HEAD version of the object identified by its
	// canonical ID (project-scoped). Returns (nil, nil) when not found.
	GetHeadObject(ctx context.Context, projectID, canonicalID string) (*graph.WorkObjectHead, error)
	// FindHeadByTypeAndKey returns the HEAD version of an object identified by
	// (project, type, key), or (nil, nil) when not found. It resolves a declared
	// work-contract deliverable to an existing object (P6).
	FindHeadByTypeAndKey(ctx context.Context, projectID, objType, key string) (*graph.WorkObjectHead, error)
	// ClaimWorkObject atomically transitions a work object from readyStatus to
	// inProgressStatus under the object's advisory identity lock, creating a new
	// version. It returns claimed=false (and a nil error) when the object's
	// current status is not readyStatus or when the object is not found — the
	// caller must then skip the run without consuming any failure budget. A key
	// is not required: a keyless object is locked by its external reference or
	// its canonical ID.
	ClaimWorkObject(ctx context.Context, projectID, canonicalID, readyStatus, inProgressStatus string) (claimed bool, err error)
	// TransitionWorkObject is the single-work-status write path (advisory lock +
	// CreateVersion, status and properties["status"] kept consistent). It returns
	// transitioned=false when the object is missing or is not in the from status.
	// It does not require a key.
	TransitionWorkObject(ctx context.Context, projectID, canonicalID string, t graph.WorkObjectTransition) (bool, error)
	// CompleteWorkObject finalizes a work object: → doneStatus, or → reviewStatus
	// with needs_review=true when requiresReview.
	CompleteWorkObject(ctx context.Context, projectID, canonicalID, inProgressStatus, doneStatus, reviewStatus string, requiresReview bool) (bool, error)
	// BlockWorkObject transitions a work object to the blocked status.
	BlockWorkObject(ctx context.Context, projectID, canonicalID, inProgressStatus, blockedStatus string) (bool, error)
	// UnassignWorkObject clears the assignee and returns the object to ready.
	UnassignWorkObject(ctx context.Context, projectID, canonicalID, inProgressStatus, readyStatus string) (bool, error)
	// ApproveWorkObject finalizes a review: review→done, sets reviewed_by/at,
	// clears needs_review.
	ApproveWorkObject(ctx context.Context, projectID, canonicalID, reviewStatus, doneStatus, reviewerID string) (bool, error)
	// RequestChangesWorkObject sends a review back for rework: review→revision.
	// reworkAgentID, when non-nil, marks the agent that owns the rework dispatch
	// so the emitted status_changed event can suppress that agent's re-dispatch.
	RequestChangesWorkObject(ctx context.Context, projectID, canonicalID, reviewStatus, revisionStatus string, reworkAgentID *uuid.UUID) (bool, error)
	// ReassignWorkObject sets/clears the assignee without a status move.
	ReassignWorkObject(ctx context.Context, projectID, canonicalID string, assignee *string) (bool, error)
	// UpdateWorkObjectStatus sets a work object to an exact status (the human
	// set-status action). needs_review is set when the target is the review
	// status; reviewed_by/reviewed_at are untouched.
	UpdateWorkObjectStatus(ctx context.Context, projectID, canonicalID, status, reviewStatus string) (bool, error)
	// CancelWorkObject closes a work item: any→cancelled. The cancelled status
	// is terminal and distinct from blocked, so a cancelled item is not counted
	// as backlog (issue #1816).
	CancelWorkObject(ctx context.Context, projectID, canonicalID, cancelledStatus string) (bool, error)
	// ListWorkObjectsByStatus returns the HEAD projections of board-enabled work
	// objects currently in the given status (projectID empty = all projects;
	// olderThan non-zero restricts to objects last written before olderThan).
	ListWorkObjectsByStatus(ctx context.Context, projectID, status string, olderThan time.Time, limit int) ([]*graph.WorkObjectHead, error)
	// ListWorkItems returns the board projection of board-enabled work objects
	// joined to their latest run, newest first and capped per (project, type)
	// (status empty = all statuses; typeName empty = all board-enabled types).
	ListWorkItems(ctx context.Context, projectID, status, typeName string, limit int) ([]*graph.WorkItem, error)
	// ListWorkItemsWorkingOn returns the board projection of the items an agent
	// definition is executing right now: board-enabled objects with a live run
	// attributed to the definition, newest first, limit a plain cap.
	ListWorkItemsWorkingOn(ctx context.Context, projectID, agentDefinitionID string, limit int) ([]*graph.WorkItem, error)
	// GetObjectTypeWorkConfig resolves the per-type object-driven work config for
	// a project+type (P4). Returns (nil, nil) for unknown/unconfigured types. It
	// is the surface used to apply per-type failureLimit/retryPolicy overrides
	// (P4.3).
	GetObjectTypeWorkConfig(ctx context.Context, projectID, typeName string) (*agents.ObjectTypeWorkConfig, error)
	// ListWorkItemVersions returns every non-deleted version of board-enabled
	// work objects in a project whose canonical id is relevant to a stats
	// window: currently open (HEAD status != doneStatus) or last written at/after
	// since. Ordered by canonical id then version ascending, so a caller can
	// reconstruct each item's history in one pass. It returns the narrow
	// graph.WorkItemVersion projection (identity, version, status, created_at)
	// rather than full GraphObject rows: the read scans every version in the
	// project (issue #1817). It backs the work-insights stats endpoint (#1811).
	ListWorkItemVersions(ctx context.Context, projectID, doneStatus string, since time.Time) ([]*graph.WorkItemVersion, error)
}
