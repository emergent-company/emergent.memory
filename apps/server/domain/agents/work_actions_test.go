package agents

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	"github.com/emergent-company/emergent.memory/domain/extraction/agents"
	"github.com/emergent-company/emergent.memory/domain/graph"
	"github.com/emergent-company/emergent.memory/internal/config"
	"github.com/emergent-company/emergent.memory/internal/testdb"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
	"github.com/emergent-company/emergent.memory/pkg/auth"
)

// setupWorkActions returns a real agents Repository and graph Service wired to
// the same throwaway DB, plus the project ID, for the human-action tests.
func setupWorkActions(t *testing.T) (context.Context, *bun.DB, *Repository, *graph.Service, string) {
	return setupWorkActionsWithSchemas(t, nil)
}

// setupWorkActionsWithSchemas is setupWorkActions with an optional static schema
// provider, so set-status tests can exercise board-enabled types with a declared
// allowed-status set (otherwise the graph service's schema provider is nil and
// every type is unconfigured/unconstrained).
func setupWorkActionsWithSchemas(t *testing.T, objectSchemas map[string]agents.ObjectSchema) (context.Context, *bun.DB, *Repository, *graph.Service, string) {
	t.Helper()
	if testing.Short() {
		testdb.SkipOrFatal(t, "integration test requires database")
	}
	ctx := context.Background()
	tdb := testdb.SetupTestDBOrFail(t, ctx, "agents_work_actions")
	t.Cleanup(tdb.Close)
	_, projectID := insertOrgAndProject(t, tdb.DB, ctx)

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg := &config.Config{}
	cfg.Graph.MaxListLimit = 100_000
	gRepo := graph.NewRepository(tdb.DB, log, cfg)
	var sp graph.SchemaProvider
	if objectSchemas != nil {
		sp = &staticSchemaProvider{schemas: objectSchemas}
	}
	gSvc := graph.NewService(gRepo, log, sp, nil, nil, nil, nil, graph.NoopEventSink{}, nil, nil)

	return ctx, tdb.DB, NewRepository(tdb.DB), gSvc, projectID
}

// staticSchemaProvider is a minimal SchemaProvider returning a fixed set of
// object schemas, so the set-status tests can exercise per-type board-enabled
// config without a real schema pack.
type staticSchemaProvider struct {
	schemas map[string]agents.ObjectSchema
}

func (p *staticSchemaProvider) GetProjectSchemas(ctx context.Context, projectID string) (*graph.ExtractionSchemas, error) {
	return &graph.ExtractionSchemas{ObjectSchemas: p.schemas, RelationshipSchemas: map[string]agents.RelationshipSchema{}}, nil
}

func (p *staticSchemaProvider) InvalidateProjectCache(projectID string) {}

// newWorkActions builds the human-action service with a real graph store.
func newWorkActions(repo *Repository, gSvc *graph.Service) *WorkActionService {
	s := NewWorkActionService(repo, testAgentLogger())
	s.SetWorkObjectStore(gSvc)
	return s
}

// createWorkObject inserts a version-1 work object with a key and assignee and
// returns its canonical ID.
func createWorkObject(t *testing.T, ctx context.Context, gSvc *graph.Service, projectID, key, status, assignee string) string {
	t.Helper()
	obj, err := gSvc.Create(ctx, uuid.MustParse(projectID), &graph.CreateGraphObjectRequest{
		Type:       "ResearchRequest",
		Key:        &key,
		Status:     &status,
		Assignee:   &assignee,
		Properties: map[string]any{"topic": "new Gemini model"},
	}, nil)
	require.NoError(t, err)
	return obj.CanonicalID.String()
}

func workHeadStatus(t *testing.T, ctx context.Context, gSvc *graph.Service, projectID, canonicalID string) string {
	t.Helper()
	head, err := gSvc.GetHeadObject(ctx, projectID, canonicalID)
	require.NoError(t, err)
	require.NotNil(t, head)
	return head.Status
}

func countWorkFeedback(t *testing.T, ctx context.Context, repo *Repository, projectID, canonicalID string) int {
	t.Helper()
	fb, err := repo.ListWorkFeedback(ctx, projectID, canonicalID)
	require.NoError(t, err)
	return len(fb)
}

func countQueuedSubjectRuns(t *testing.T, ctx context.Context, repo *Repository, canonicalID string) int {
	t.Helper()
	var n int
	require.NoError(t, repo.db.NewRaw(
		`SELECT COUNT(*) FROM kb.agent_runs WHERE subject_object_id = ?::uuid AND status = ?`,
		canonicalID, string(RunStatusQueued),
	).Scan(ctx, &n))
	return n
}

// requireRunCarriesFeedback asserts the given run's trigger metadata carries the
// work_feedback key (the marker that makes it a rework run via isReworkRun).
func requireRunCarriesFeedback(t *testing.T, ctx context.Context, repo *Repository, runID string) {
	t.Helper()
	var n int
	require.NoError(t, repo.db.NewRaw(
		`SELECT COUNT(*) FROM kb.agent_runs WHERE id = ?::uuid AND jsonb_exists(trigger_metadata, 'work_feedback')`,
		runID,
	).Scan(ctx, &n))
	require.Equal(t, 1, n)
}

// TestWorkActionsApprove verifies the approve write path: review→done,
// reviewed_by/at set, needs_review cleared.
func TestWorkActionsApprove(t *testing.T) {
	ctx, db, repo, gSvc, projectID := setupWorkActions(t)
	defID := insertWorkDefinition(t, db, ctx, projectID, "researcher", `{}`)
	insertWorkAgent(t, db, ctx, projectID, "researcher", defID)

	canonicalID := createWorkObject(t, ctx, gSvc, projectID, "k-1", "review", "researcher")
	require.Equal(t, "review", workHeadStatus(t, ctx, gSvc, projectID, canonicalID))

	reviewer := uuid.NewString()
	res, err := newWorkActions(repo, gSvc).Approve(ctx, projectID, canonicalID, reviewer)
	require.NoError(t, err)
	require.NotNil(t, res.Head)
	require.Equal(t, "done", res.Head.Status)

	var needsReview bool
	var reviewedBy string
	var reviewedAt any
	require.NoError(t, repo.db.NewRaw(
		`SELECT needs_review, reviewed_by::text, reviewed_at FROM kb.graph_objects WHERE canonical_id = ?::uuid AND supersedes_id IS NULL`,
		canonicalID,
	).Scan(ctx, &needsReview, &reviewedBy, &reviewedAt))
	require.False(t, needsReview)
	require.Equal(t, reviewer, reviewedBy)
	require.NotNil(t, reviewedAt)
}

// TestWorkActionsApprove_NotReviewRejected verifies a non-review item cannot be
// approved.
func TestWorkActionsApprove_NotReviewRejected(t *testing.T) {
	ctx, _, repo, gSvc, projectID := setupWorkActions(t)
	canonicalID := createWorkObject(t, ctx, gSvc, projectID, "k-2", "in_progress", "researcher")

	_, err := newWorkActions(repo, gSvc).Approve(ctx, projectID, canonicalID, uuid.NewString())
	require.Error(t, err)
	require.Equal(t, "in_progress", workHeadStatus(t, ctx, gSvc, projectID, canonicalID))
}

// TestWorkActionsRequestChanges verifies request-changes records feedback and
// transitions review→revision, and enqueues exactly one rework run carrying the
// feedback history (so the worker recognizes it as a rework run and sees why it
// is re-running). The review→revision transition still emits a status_changed
// event for other consumers; the explicit rework enqueue is the source of truth
// for the rework run.
func TestWorkActionsRequestChanges(t *testing.T) {
	ctx, db, repo, gSvc, projectID := setupWorkActions(t)
	defID := insertWorkDefinition(t, db, ctx, projectID, "researcher", `{"requiresReview":true}`)
	insertWorkAgent(t, db, ctx, projectID, "researcher", defID)

	canonicalID := createWorkObject(t, ctx, gSvc, projectID, "k-3", "review", "researcher")

	res, err := newWorkActions(repo, gSvc).RequestChanges(ctx, projectID, canonicalID, "reviewer-1", "please fix the summary")
	require.NoError(t, err)
	require.Equal(t, "revision", res.Head.Status)
	require.Equal(t, 1, res.Round)
	require.False(t, res.Escalated)
	require.NotEmpty(t, res.RunID)

	// Exactly one rework run is enqueued and carries the feedback history.
	require.Equal(t, 1, countQueuedSubjectRuns(t, ctx, repo, canonicalID))
	requireRunCarriesFeedback(t, ctx, repo, res.RunID)

	// The feedback round persists the id of the rework run it produced.
	fb, err := repo.ListWorkFeedback(ctx, projectID, canonicalID)
	require.NoError(t, err)
	require.Len(t, fb, 1)
	require.NotNil(t, fb[0].RunID)
	require.Equal(t, res.RunID, *fb[0].RunID)
}

// TestWorkActionsRequestChanges_EmptyFeedbackRejected verifies empty feedback is
// rejected without transitioning or recording.
func TestWorkActionsRequestChanges_EmptyFeedbackRejected(t *testing.T) {
	ctx, db, repo, gSvc, projectID := setupWorkActions(t)
	defID := insertWorkDefinition(t, db, ctx, projectID, "researcher", `{}`)
	insertWorkAgent(t, db, ctx, projectID, "researcher", defID)

	canonicalID := createWorkObject(t, ctx, gSvc, projectID, "k-4", "review", "researcher")

	_, err := newWorkActions(repo, gSvc).RequestChanges(ctx, projectID, canonicalID, "reviewer-1", "")
	require.Error(t, err)
	require.Equal(t, "review", workHeadStatus(t, ctx, gSvc, projectID, canonicalID))
	require.Equal(t, 0, countWorkFeedback(t, ctx, repo, projectID, canonicalID))
}

// TestHasActiveRunForAgentObject_FindsQueuedWorkRun verifies the skip-concurrency
// checker matches object-driven queued runs: those record the subject object on
// the subject_object_id column (not on trigger_metadata, which only the inline
// reaction path stamps), so ConcurrencyStrategy=skip must find them there.
func TestHasActiveRunForAgentObject_FindsQueuedWorkRun(t *testing.T) {
	ctx, db, repo, gSvc, projectID := setupWorkActions(t)
	defID := insertWorkDefinition(t, db, ctx, projectID, "researcher", `{}`)
	insertWorkAgent(t, db, ctx, projectID, "researcher", defID)

	canonicalID := createWorkObject(t, ctx, gSvc, projectID, "k-hasactive", "ready", "researcher")
	svc := newWorkActions(repo, gSvc)
	head, agent, def, err := svc.resolveWorkContext(ctx, projectID, canonicalID)
	require.NoError(t, err)
	require.NotNil(t, agent)

	runID, err := svc.enqueueWorkRun(ctx, head, agent, def, nil, "")
	require.NoError(t, err)
	require.NotEmpty(t, runID)

	active, err := repo.HasActiveRunForAgentObject(ctx, agent.ID, canonicalID, head.Type)
	require.NoError(t, err)
	require.True(t, active)

	// A different object is not active for the same agent.
	active, err = repo.HasActiveRunForAgentObject(ctx, agent.ID, uuid.NewString(), head.Type)
	require.NoError(t, err)
	require.False(t, active)
}

// TestWorkActionsRequestChanges_RevisionCapEscalates verifies the revision cap
// escalates (task, no rework re-enqueue) instead of re-running.
func TestWorkActionsRequestChanges_RevisionCapEscalates(t *testing.T) {
	ctx, db, repo, gSvc, projectID := setupWorkActions(t)
	defID := insertWorkDefinition(t, db, ctx, projectID, "researcher", `{"revisionLimit":1}`)
	insertWorkAgent(t, db, ctx, projectID, "researcher", defID)

	canonicalID := createWorkObject(t, ctx, gSvc, projectID, "k-5", "review", "researcher")

	res, err := newWorkActions(repo, gSvc).RequestChanges(ctx, projectID, canonicalID, "reviewer-1", "still wrong")
	require.NoError(t, err)
	require.Equal(t, "revision", res.Head.Status)
	require.Equal(t, 1, res.Round)
	require.True(t, res.Escalated)
	require.Empty(t, res.RunID)

	require.Equal(t, 0, countQueuedSubjectRuns(t, ctx, repo, canonicalID))

	var taskCount int
	require.NoError(t, repo.db.NewRaw(
		`SELECT COUNT(*) FROM kb.tasks WHERE type = 'work-escalation' AND source_id = ?`,
		canonicalID,
	).Scan(ctx, &taskCount))
	require.Equal(t, 1, taskCount)
}

// TestWorkActionsRetry verifies retry moves blocked→ready, clears failure state,
// and enqueues.
func TestWorkActionsRetry(t *testing.T) {
	ctx, db, repo, gSvc, projectID := setupWorkActions(t)
	defID := insertWorkDefinition(t, db, ctx, projectID, "researcher", `{}`)
	insertWorkAgent(t, db, ctx, projectID, "researcher", defID)

	canonicalID := createWorkObject(t, ctx, gSvc, projectID, "k-6", "blocked", "researcher")
	// Seed a failure ledger so we can assert retry clears it.
	_, err := repo.IncrementWorkItemFailure(ctx, projectID, canonicalID, "deterministic", nil)
	require.NoError(t, err)

	res, err := newWorkActions(repo, gSvc).Retry(ctx, projectID, canonicalID)
	require.NoError(t, err)
	require.Equal(t, "ready", res.Head.Status)
	require.NotEmpty(t, res.RunID)

	st, err := repo.GetWorkItemState(ctx, projectID, canonicalID)
	require.NoError(t, err)
	require.Nil(t, st)
	require.Equal(t, 1, countQueuedSubjectRuns(t, ctx, repo, canonicalID))
}

// TestWorkActionsClearBlock verifies the durable block can be repaired without
// enqueueing another run, and the item keeps its current status.
func TestWorkActionsClearBlock(t *testing.T) {
	ctx, _, repo, gSvc, projectID := setupWorkActions(t)
	canonicalID := createWorkObject(t, ctx, gSvc, projectID, "k-clear", "done", "researcher")
	require.NoError(t, repo.UpsertWorkBlock(ctx, &WorkBlock{
		CanonicalID: canonicalID, ProjectID: projectID, Reason: "stale", FailureClass: strPtr("protocol"),
	}))
	_, err := repo.IncrementWorkItemFailure(ctx, projectID, canonicalID, "protocol", nil)
	require.NoError(t, err)

	res, err := newWorkActions(repo, gSvc).ClearBlock(ctx, projectID, canonicalID)
	require.NoError(t, err)
	require.Equal(t, "done", res.Head.Status)
	require.Empty(t, res.RunID)
	require.Equal(t, 0, countQueuedSubjectRuns(t, ctx, repo, canonicalID))

	blocked, err := repo.IsWorkBlocked(ctx, canonicalID)
	require.NoError(t, err)
	require.False(t, blocked)
	st, err := repo.GetWorkItemState(ctx, projectID, canonicalID)
	require.NoError(t, err)
	require.Nil(t, st)
}

// TestWorkActionsRetry_NotBlockedRejected verifies retry only applies to blocked
// items.
func TestWorkActionsRetry_NotBlockedRejected(t *testing.T) {
	ctx, _, repo, gSvc, projectID := setupWorkActions(t)
	canonicalID := createWorkObject(t, ctx, gSvc, projectID, "k-7", "ready", "researcher")

	_, err := newWorkActions(repo, gSvc).Retry(ctx, projectID, canonicalID)
	require.Error(t, err)
}

// TestWorkActionsReassign verifies reassign sets and clears the assignee without
// a status move.
func TestWorkActionsReassign(t *testing.T) {
	ctx, _, repo, gSvc, projectID := setupWorkActions(t)
	canonicalID := createWorkObject(t, ctx, gSvc, projectID, "k-8", "review", "researcher")

	svc := newWorkActions(repo, gSvc)
	newAssignee := "reviewer"
	res, err := svc.Reassign(ctx, projectID, canonicalID, &newAssignee)
	require.NoError(t, err)
	require.Equal(t, "review", res.Head.Status)
	require.Equal(t, "reviewer", res.Head.Assignee)

	empty := ""
	res, err = svc.Reassign(ctx, projectID, canonicalID, &empty)
	require.NoError(t, err)
	require.Equal(t, "", res.Head.Assignee)
}

// TestWorkActionsCancel verifies cancel closes the item in the terminal
// cancelled status (not blocked, so it does not count as backlog) and cancels an
// in-flight run.
func TestWorkActionsCancel(t *testing.T) {
	ctx, db, repo, gSvc, projectID := setupWorkActions(t)
	defID := insertWorkDefinition(t, db, ctx, projectID, "researcher", `{}`)
	agentID := insertWorkAgent(t, db, ctx, projectID, "researcher", defID)

	canonicalID := createWorkObject(t, ctx, gSvc, projectID, "k-9", "in_progress", "researcher")

	objType := "ResearchRequest"
	run, err := repo.CreateRunQueued(ctx, agentID, 1, CreateRunQueuedOptions{
		SubjectObjectID:   &canonicalID,
		SubjectObjectType: &objType,
	})
	require.NoError(t, err)

	res, err := newWorkActions(repo, gSvc).Cancel(ctx, projectID, canonicalID)
	require.NoError(t, err)
	require.Equal(t, "cancelled", res.Head.Status)

	var runStatus string
	require.NoError(t, repo.db.NewRaw(`SELECT status FROM kb.agent_runs WHERE id = ?`, run.ID).Scan(ctx, &runStatus))
	require.Equal(t, string(RunStatusCancelling), runStatus)
}

// boardAllowedStatuses is the allowed-status set used by the board-enabled
// set-status tests (matches the flagship task-board blueprint).
func boardAllowedStatuses() []string {
	return []string{"ready", "in_progress", "review", "revision", "blocked", "cancelled", "done"}
}

// boardSchemas returns a static schema provider map marking ResearchRequest as
// board-enabled with a declared allowed-status set.
func boardSchemas() map[string]agents.ObjectSchema {
	return map[string]agents.ObjectSchema{
		"ResearchRequest": {ObjectTypeWorkConfig: agents.ObjectTypeWorkConfig{
			BoardEnabled:    true,
			AllowedStatuses: boardAllowedStatuses(),
		}},
	}
}

// TestWorkActionsSetStatus verifies the set-status action moves an item to an
// exact status without enqueuing a run.
func TestWorkActionsSetStatus(t *testing.T) {
	ctx, _, repo, gSvc, projectID := setupWorkActions(t)

	canonicalID := createWorkObject(t, ctx, gSvc, projectID, "k-setstatus", "in_progress", "researcher")

	res, err := newWorkActions(repo, gSvc).SetStatus(ctx, projectID, canonicalID, "review")
	require.NoError(t, err)
	require.Equal(t, "review", res.Head.Status)

	// No run is enqueued by a plain status move.
	require.Equal(t, 0, countQueuedSubjectRuns(t, ctx, repo, canonicalID))
}

// TestWorkActionsSetStatus_EmptyRejected verifies an empty status is rejected.
func TestWorkActionsSetStatus_EmptyRejected(t *testing.T) {
	ctx, _, repo, gSvc, projectID := setupWorkActions(t)

	canonicalID := createWorkObject(t, ctx, gSvc, projectID, "k-setstatus-empty", "in_progress", "researcher")

	_, err := newWorkActions(repo, gSvc).SetStatus(ctx, projectID, canonicalID, "")
	require.Error(t, err)
	require.Equal(t, "in_progress", workHeadStatus(t, ctx, gSvc, projectID, canonicalID))
}

// TestWorkActionsSetStatus_DisallowedRejected verifies a status outside a
// board-enabled type's allowed set is rejected and leaves the item unchanged.
func TestWorkActionsSetStatus_DisallowedRejected(t *testing.T) {
	ctx, _, repo, gSvc, projectID := setupWorkActionsWithSchemas(t, boardSchemas())

	canonicalID := createWorkObject(t, ctx, gSvc, projectID, "k-setstatus-disallowed", "in_progress", "researcher")

	_, err := newWorkActions(repo, gSvc).SetStatus(ctx, projectID, canonicalID, "shipped")
	require.Error(t, err)
	require.Equal(t, "in_progress", workHeadStatus(t, ctx, gSvc, projectID, canonicalID))
}

// TestWorkActionsSetStatus_AgentActorRejected verifies an agent-originated
// status write on a board-enabled item is rejected by the graph guard.
func TestWorkActionsSetStatus_AgentActorRejected(t *testing.T) {
	ctx, _, repo, gSvc, projectID := setupWorkActionsWithSchemas(t, boardSchemas())

	canonicalID := createWorkObject(t, ctx, gSvc, projectID, "k-setstatus-agent", "in_progress", "researcher")

	agentID := uuid.New()
	agentCtx := auth.WithActor(ctx, graph.ActorAgent, &agentID)

	_, err := newWorkActions(repo, gSvc).SetStatus(agentCtx, projectID, canonicalID, "review")
	require.Error(t, err)
	require.Equal(t, "in_progress", workHeadStatus(t, ctx, gSvc, projectID, canonicalID))
}

// TestWorkActionsSetStatus_NeedsReviewOnReview verifies setting the review
// status sets needs_review, and a non-review status clears it.
func TestWorkActionsSetStatus_NeedsReviewOnReview(t *testing.T) {
	ctx, _, repo, gSvc, projectID := setupWorkActions(t)

	canonicalID := createWorkObject(t, ctx, gSvc, projectID, "k-setstatus-review", "in_progress", "researcher")

	_, err := newWorkActions(repo, gSvc).SetStatus(ctx, projectID, canonicalID, "review")
	require.NoError(t, err)

	var needsReview bool
	require.NoError(t, repo.db.NewRaw(
		`SELECT needs_review FROM kb.graph_objects WHERE canonical_id = ?::uuid AND supersedes_id IS NULL`,
		canonicalID,
	).Scan(ctx, &needsReview))
	require.True(t, needsReview)

	// Moving it off review clears needs_review.
	_, err = newWorkActions(repo, gSvc).SetStatus(ctx, projectID, canonicalID, "done")
	require.NoError(t, err)
	require.NoError(t, repo.db.NewRaw(
		`SELECT needs_review FROM kb.graph_objects WHERE canonical_id = ?::uuid AND supersedes_id IS NULL`,
		canonicalID,
	).Scan(ctx, &needsReview))
	require.False(t, needsReview)
}

// createGitHubIssueWorkObject inserts a GitHubIssue work object carrying the
// mirrored issue labels the claim guard reads from properties.
func createGitHubIssueWorkObject(t *testing.T, ctx context.Context, gSvc *graph.Service, projectID, key, status, assignee string, labels []string) string {
	t.Helper()
	obj, err := gSvc.Create(ctx, uuid.MustParse(projectID), &graph.CreateGraphObjectRequest{
		Type:       "GitHubIssue",
		Key:        &key,
		Status:     &status,
		Assignee:   &assignee,
		Properties: map[string]any{"labels": labels},
	}, nil)
	require.NoError(t, err)
	return obj.CanonicalID.String()
}

// TestWorkActionsUnblock_SkipsForeignClaimedIssue is the #999 regression: an
// item blocked after our run failed is offered Unblock on the board, but the
// issue has since been claimed by a peer lane. Unblocking must refuse with a
// 409 instead of clearing the block and starting a run over the peer's claim.
func TestWorkActionsUnblock_SkipsForeignClaimedIssue(t *testing.T) {
	ctx, db, repo, gSvc, projectID := setupWorkActions(t)
	defID := insertWorkDefinition(t, db, ctx, projectID, "coder", `{}`)
	insertWorkAgent(t, db, ctx, projectID, "coder", defID)

	canonicalID := createGitHubIssueWorkObject(t, ctx, gSvc, projectID, "k-issue-claimed", "blocked", "coder",
		[]string{"status: in-progress", "manager: lane-5d320db5"})
	require.NoError(t, repo.UpsertWorkBlock(ctx, &WorkBlock{
		CanonicalID: canonicalID,
		ProjectID:   projectID,
		Reason:      "our run failed",
	}))

	_, err := newWorkActions(repo, gSvc).Unblock(ctx, projectID, canonicalID, "try again")
	require.Error(t, err)
	var appErr *apperror.Error
	require.ErrorAs(t, err, &appErr)
	require.Equal(t, http.StatusConflict, appErr.HTTPStatus)

	require.Equal(t, 0, countQueuedSubjectRuns(t, ctx, repo, canonicalID),
		"a peer-claimed issue must not start a run")
	blocked, err := repo.IsWorkBlocked(ctx, canonicalID)
	require.NoError(t, err)
	require.True(t, blocked, "a refused unblock must leave the durable block intact")
	require.Equal(t, "blocked", workHeadStatus(t, ctx, gSvc, projectID, canonicalID))
}

// TestWorkActionsUnblock_AllowsOwnClaim verifies the guard is scoped to peer
// claims: our own mirrored claim still unblocks and re-enqueues.
func TestWorkActionsUnblock_AllowsOwnClaim(t *testing.T) {
	ctx, db, repo, gSvc, projectID := setupWorkActions(t)
	defID := insertWorkDefinition(t, db, ctx, projectID, "coder", `{}`)
	insertWorkAgent(t, db, ctx, projectID, "coder", defID)

	canonicalID := createGitHubIssueWorkObject(t, ctx, gSvc, projectID, "k-issue-ours", "blocked", "coder",
		[]string{"status: in-progress", "manager: memory-coding"})
	require.NoError(t, repo.UpsertWorkBlock(ctx, &WorkBlock{
		CanonicalID: canonicalID,
		ProjectID:   projectID,
		Reason:      "our run failed",
	}))

	res, err := newWorkActions(repo, gSvc).Unblock(ctx, projectID, canonicalID, "try again")
	require.NoError(t, err)
	require.NotEmpty(t, res.RunID)
	require.Equal(t, 1, countQueuedSubjectRuns(t, ctx, repo, canonicalID))
	blocked, err := repo.IsWorkBlocked(ctx, canonicalID)
	require.NoError(t, err)
	require.False(t, blocked)
}

// TestWorkActionsRetry_SkipsForeignClaimedIssue is the #1507 regression: Retry
// used to clear the durable block, move blocked→ready, swallow the peer-claim
// 409 from the enqueue and report success, leaving the item ready with no run.
// It must refuse like Unblock: 409, blocked status and block intact, no run.
func TestWorkActionsRetry_SkipsForeignClaimedIssue(t *testing.T) {
	ctx, db, repo, gSvc, projectID := setupWorkActions(t)
	defID := insertWorkDefinition(t, db, ctx, projectID, "coder", `{}`)
	insertWorkAgent(t, db, ctx, projectID, "coder", defID)

	cases := []struct {
		name   string
		key    string
		labels []string
	}{
		{name: "blocked label", key: "k-retry-issue-blocked", labels: []string{"status: blocked", "manager: memory-coding"}},
		{name: "peer manager", key: "k-retry-issue-peer", labels: []string{"status: in-progress", "manager: lane-5d320db5"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			canonicalID := createGitHubIssueWorkObject(t, ctx, gSvc, projectID, tc.key, "blocked", "coder", tc.labels)
			require.NoError(t, repo.UpsertWorkBlock(ctx, &WorkBlock{
				CanonicalID: canonicalID,
				ProjectID:   projectID,
				Reason:      "our run failed",
			}))

			_, err := newWorkActions(repo, gSvc).Retry(ctx, projectID, canonicalID)
			require.Error(t, err)
			var appErr *apperror.Error
			require.ErrorAs(t, err, &appErr)
			require.Equal(t, http.StatusConflict, appErr.HTTPStatus)

			require.Equal(t, "blocked", workHeadStatus(t, ctx, gSvc, projectID, canonicalID),
				"a refused retry must leave the status untouched")
			blocked, err := repo.IsWorkBlocked(ctx, canonicalID)
			require.NoError(t, err)
			require.True(t, blocked, "a refused retry must leave the durable block intact")
			require.Equal(t, 0, countQueuedSubjectRuns(t, ctx, repo, canonicalID),
				"a peer-claimed issue must not start a run")
		})
	}
}

// TestWorkActionsRetry_SurfacesEnqueueFailure pins the other half of #1507: an
// enqueue failure after the block was cleared (here the subject's single live
// run slot is already held) must be returned, not logged and swallowed, and the
// item must be restored to blocked with its durable block.
func TestWorkActionsRetry_SurfacesEnqueueFailure(t *testing.T) {
	ctx, db, repo, gSvc, projectID := setupWorkActions(t)
	defID := insertWorkDefinition(t, db, ctx, projectID, "researcher", `{}`)
	agentID := insertWorkAgent(t, db, ctx, projectID, "researcher", defID)

	canonicalID := createWorkObject(t, ctx, gSvc, projectID, "k-retry-live", "blocked", "researcher")
	require.NoError(t, repo.UpsertWorkBlock(ctx, &WorkBlock{
		CanonicalID: canonicalID,
		ProjectID:   projectID,
		Reason:      "our run failed",
	}))
	objType := "ResearchRequest"
	_, err := repo.CreateRunQueued(ctx, agentID, 1, CreateRunQueuedOptions{
		SubjectObjectID:   &canonicalID,
		SubjectObjectType: &objType,
	})
	require.NoError(t, err)

	_, err = newWorkActions(repo, gSvc).Retry(ctx, projectID, canonicalID)
	require.Error(t, err)
	var appErr *apperror.Error
	require.ErrorAs(t, err, &appErr)
	require.Equal(t, http.StatusConflict, appErr.HTTPStatus)

	require.Equal(t, "blocked", workHeadStatus(t, ctx, gSvc, projectID, canonicalID),
		"a failed enqueue must restore the blocked status")
	blocked, err := repo.IsWorkBlocked(ctx, canonicalID)
	require.NoError(t, err)
	require.True(t, blocked, "a failed enqueue must restore the durable block")
	require.Equal(t, 1, countQueuedSubjectRuns(t, ctx, repo, canonicalID),
		"no second run is enqueued when the subject already has a live run")
}

// TestWorkActionsRequestChanges_SkipsForeignClaimedIssue verifies the related
// #999 defect: request-changes on a peer-claimed issue must return the 409
// before the review→revision transition, so the item is not stranded in
// revision with the feedback dropped.
func TestWorkActionsRequestChanges_SkipsForeignClaimedIssue(t *testing.T) {
	ctx, db, repo, gSvc, projectID := setupWorkActions(t)
	defID := insertWorkDefinition(t, db, ctx, projectID, "coder", `{"requiresReview":true}`)
	insertWorkAgent(t, db, ctx, projectID, "coder", defID)

	canonicalID := createGitHubIssueWorkObject(t, ctx, gSvc, projectID, "k-issue-review", "review", "coder",
		[]string{"status: in-progress", "manager: lane-5d320db5"})

	_, err := newWorkActions(repo, gSvc).RequestChanges(ctx, projectID, canonicalID, "reviewer-1", "please fix")
	require.Error(t, err)
	var appErr *apperror.Error
	require.ErrorAs(t, err, &appErr)
	require.Equal(t, http.StatusConflict, appErr.HTTPStatus)

	require.Equal(t, "review", workHeadStatus(t, ctx, gSvc, projectID, canonicalID),
		"a refused request-changes must not move the item to revision")
	require.Equal(t, 0, countWorkFeedback(t, ctx, repo, projectID, canonicalID))
	require.Equal(t, 0, countQueuedSubjectRuns(t, ctx, repo, canonicalID))
}

// TestWorkActionsRequestChanges_SupersedesPausedRun is the #1359 regression: the
// item's most recent run is parked in input-required (the step-budget park), so
// it holds the subject's single live-run claim. request-changes must supersede
// that parked run and enqueue the rework run, instead of committing
// review→revision and then failing to record the feedback against an empty run
// id (which stranded the item in revision with no run and no feedback).
func TestWorkActionsRequestChanges_SupersedesPausedRun(t *testing.T) {
	ctx, db, repo, gSvc, projectID := setupWorkActions(t)
	defID := insertWorkDefinition(t, db, ctx, projectID, "researcher", `{"requiresReview":true}`)
	agentID := insertWorkAgent(t, db, ctx, projectID, "researcher", defID)

	canonicalID := createWorkObject(t, ctx, gSvc, projectID, "k-paused-rework", "review", "researcher")
	pausedRunID := seedWorkRun(t, ctx, db, agentID, canonicalID, RunStatusPaused, 120, 120, string(SuspendReasonStepLimit))

	res, err := newWorkActions(repo, gSvc).RequestChanges(ctx, projectID, canonicalID, "reviewer-1", "please fix the summary")
	require.NoError(t, err)
	require.Equal(t, "revision", res.Head.Status)
	require.NotEmpty(t, res.RunID)

	// The parked run is cancelled, freeing the subject's claim.
	var pausedStatus string
	require.NoError(t, repo.db.NewRaw(`SELECT status FROM kb.agent_runs WHERE id = ?`, pausedRunID).Scan(ctx, &pausedStatus))
	require.Equal(t, string(RunStatusCancelled), pausedStatus)

	// runCount +1: the item now has the superseded run plus the rework run.
	var runCount int
	require.NoError(t, repo.db.NewRaw(`SELECT COUNT(*) FROM kb.agent_runs WHERE subject_object_id = ?::uuid`, canonicalID).Scan(ctx, &runCount))
	require.Equal(t, 2, runCount)
	require.Equal(t, 1, countQueuedSubjectRuns(t, ctx, repo, canonicalID))
	requireRunCarriesFeedback(t, ctx, repo, res.RunID)

	// One feedback row, bound to the enqueued run (never an empty id).
	fb, err := repo.ListWorkFeedback(ctx, projectID, canonicalID)
	require.NoError(t, err)
	require.Len(t, fb, 1)
	require.NotNil(t, fb[0].RunID)
	require.Equal(t, res.RunID, *fb[0].RunID)
}

// TestWorkActionsRequestChanges_LiveRunConflictLeavesReview pins the safe half
// of #1359: when a genuinely live (queued/working) run owns the subject, the
// action returns 409 *before* the review→revision transition, so the item is not
// stranded in revision.
func TestWorkActionsRequestChanges_LiveRunConflictLeavesReview(t *testing.T) {
	ctx, db, repo, gSvc, projectID := setupWorkActions(t)
	defID := insertWorkDefinition(t, db, ctx, projectID, "researcher", `{"requiresReview":true}`)
	agentID := insertWorkAgent(t, db, ctx, projectID, "researcher", defID)

	canonicalID := createWorkObject(t, ctx, gSvc, projectID, "k-live-rework", "review", "researcher")
	objType := "ResearchRequest"
	live, err := repo.CreateRunQueued(ctx, agentID, 1, CreateRunQueuedOptions{
		SubjectObjectID:   &canonicalID,
		SubjectObjectType: &objType,
	})
	require.NoError(t, err)

	_, err = newWorkActions(repo, gSvc).RequestChanges(ctx, projectID, canonicalID, "reviewer-1", "please fix")
	require.Error(t, err)
	var appErr *apperror.Error
	require.ErrorAs(t, err, &appErr)
	require.Equal(t, http.StatusConflict, appErr.HTTPStatus)

	require.Equal(t, "review", workHeadStatus(t, ctx, gSvc, projectID, canonicalID))
	require.Equal(t, 0, countWorkFeedback(t, ctx, repo, projectID, canonicalID))
	var liveStatus string
	require.NoError(t, repo.db.NewRaw(`SELECT status FROM kb.agent_runs WHERE id = ?`, live.ID).Scan(ctx, &liveStatus))
	require.Equal(t, string(RunStatusQueued), liveStatus)
	require.Equal(t, 1, countQueuedSubjectRuns(t, ctx, repo, canonicalID))
}

// TestEnqueueWorkRun_LiveRunReturnsBusyNotEmptyID is the #1359 unit guard: an
// enqueue blocked by the subject's live-run claim returns ErrWorkItemBusy and an
// empty id, so a caller can never persist that empty id as a successful run.
func TestEnqueueWorkRun_LiveRunReturnsBusyNotEmptyID(t *testing.T) {
	ctx, db, repo, gSvc, projectID := setupWorkActions(t)
	defID := insertWorkDefinition(t, db, ctx, projectID, "researcher", `{}`)
	agentID := insertWorkAgent(t, db, ctx, projectID, "researcher", defID)

	canonicalID := createWorkObject(t, ctx, gSvc, projectID, "k-enqueue-busy", "ready", "researcher")
	objType := "ResearchRequest"
	_, err := repo.CreateRunQueued(ctx, agentID, 1, CreateRunQueuedOptions{
		SubjectObjectID:   &canonicalID,
		SubjectObjectType: &objType,
	})
	require.NoError(t, err)

	svc := newWorkActions(repo, gSvc)
	head, agent, def, err := svc.resolveWorkContext(ctx, projectID, canonicalID)
	require.NoError(t, err)
	require.NotNil(t, agent)

	runID, err := svc.enqueueWorkRun(ctx, head, agent, def, nil, "")
	require.ErrorIs(t, err, ErrWorkItemBusy)
	require.Empty(t, runID)
}

// alwaysExceededBudgetGate reports the project over its spending budget, so an
// enqueue is rejected with a plain (non-busy) error after the review→revision
// transition has already committed.
type alwaysExceededBudgetGate struct{}

func (alwaysExceededBudgetGate) CheckBudgetExceeded(context.Context, string) (bool, error) {
	return true, nil
}

// TestWorkActionsRequestChanges_RevertsReviewOnAnyEnqueueError pins the failure
// half of #1359: any enqueue error after review→revision committed — not just the
// ErrWorkItemBusy race — must restore the review status (with needs_review) and
// leave no feedback row behind, so the caller's error does not strand the item in
// revision with no rework run and no feedback.
func TestWorkActionsRequestChanges_RevertsReviewOnAnyEnqueueError(t *testing.T) {
	ctx, db, repo, gSvc, projectID := setupWorkActions(t)
	defID := insertWorkDefinition(t, db, ctx, projectID, "researcher", `{"requiresReview":true}`)
	insertWorkAgent(t, db, ctx, projectID, "researcher", defID)

	canonicalID := createWorkObject(t, ctx, gSvc, projectID, "k-enqueue-fails", "review", "researcher")
	repo.SetBudgetGate(alwaysExceededBudgetGate{}, true)

	_, err := newWorkActions(repo, gSvc).RequestChanges(ctx, projectID, canonicalID, "reviewer-1", "please fix")
	require.Error(t, err)

	require.Equal(t, "review", workHeadStatus(t, ctx, gSvc, projectID, canonicalID),
		"a failed enqueue must restore the review status")
	var needsReview bool
	require.NoError(t, repo.db.NewRaw(
		`SELECT needs_review FROM kb.graph_objects WHERE canonical_id = ?::uuid AND supersedes_id IS NULL`,
		canonicalID,
	).Scan(ctx, &needsReview))
	require.True(t, needsReview, "the restored review HEAD must await review")
	require.Equal(t, 0, countQueuedSubjectRuns(t, ctx, repo, canonicalID))
	require.Equal(t, 0, countWorkFeedback(t, ctx, repo, projectID, canonicalID))
}

// TestWorkActionsRevertRequestChanges_OnlyMovesFromRevision verifies the revert
// is a revision→review CAS: it restores review (with needs_review) while the item
// is still in revision, and never overwrites a status another actor set in the
// meantime.
func TestWorkActionsRevertRequestChanges_OnlyMovesFromRevision(t *testing.T) {
	ctx, _, repo, gSvc, projectID := setupWorkActions(t)
	canonicalID := createWorkObject(t, ctx, gSvc, projectID, "k-revert", "review", "researcher")
	svc := newWorkActions(repo, gSvc)

	_, err := svc.SetStatus(ctx, projectID, canonicalID, "revision")
	require.NoError(t, err)

	svc.revertRequestChanges(ctx, projectID, canonicalID, "revision", "review")
	require.Equal(t, "review", workHeadStatus(t, ctx, gSvc, projectID, canonicalID))
	var needsReview bool
	require.NoError(t, repo.db.NewRaw(
		`SELECT needs_review FROM kb.graph_objects WHERE canonical_id = ?::uuid AND supersedes_id IS NULL`,
		canonicalID,
	).Scan(ctx, &needsReview))
	require.True(t, needsReview)

	// A concurrent legitimate transition wins: the revert must leave it alone.
	_, err = svc.SetStatus(ctx, projectID, canonicalID, "revision")
	require.NoError(t, err)
	_, err = svc.SetStatus(ctx, projectID, canonicalID, "done")
	require.NoError(t, err)
	svc.revertRequestChanges(ctx, projectID, canonicalID, "revision", "review")
	require.Equal(t, "done", workHeadStatus(t, ctx, gSvc, projectID, canonicalID),
		"the revert must not overwrite a status another actor set")
}
