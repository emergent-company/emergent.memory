package projects

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"regexp"
	"strings"
	"time"

	"go.uber.org/fx"

	"github.com/emergent-company/emergent.memory/domain/agents"
	"github.com/emergent-company/emergent.memory/domain/notifications"
	"github.com/emergent-company/emergent.memory/domain/pipeline"
	"github.com/emergent-company/emergent.memory/domain/skills"
	"github.com/emergent-company/emergent.memory/internal/budgetwindow"
	"github.com/emergent-company/emergent.memory/internal/database"
	"github.com/emergent-company/emergent.memory/pkg/activity"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
	"github.com/emergent-company/emergent.memory/pkg/auth"
	"github.com/emergent-company/emergent.memory/pkg/logger"
	"github.com/google/uuid"
)

const (
	// DefaultLimit of 0 means no limit — return all projects
	DefaultLimit = 0
	// MaxLimit caps explicit limit requests
	MaxLimit = 1000
	// DefaultDeletionGracePeriod is the default window between marking a project
	// pending deletion and hard-purging it. Callers can restore within this window.
	DefaultDeletionGracePeriod = time.Hour
)

var (
	// uuidRegex validates UUID format (36 chars with hyphens)
	uuidRegex = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
)

// TokenRevoker can revoke API tokens for a user scoped to a project.
// Satisfied by apitoken.Repository via fx injection.
type TokenRevoker interface {
	RevokeByProjectAndUser(ctx context.Context, projectID, userID string) error
}

// BranchReader can look up a project's main branch.
// Satisfied by branches.Store via fx injection.
type BranchReader interface {
	GetMainBranchID(ctx context.Context, projectID string) (*string, error)
}

// OrgMembershipReader returns a user's role in an organization, and resolves
// org-admin authority through the shared app-side entitlement check.
// Satisfied by orgs.Repository via fx injection.
type OrgMembershipReader interface {
	GetMembershipRole(ctx context.Context, orgID, userID string) (string, error)
	// IsOrgAdmin reports whether the user holds org-admin authority over the org
	// (orgs.Repository delegates to pkg/auth.CanAdministerOrg). Org-scoped
	// project decisions consume this single check rather than re-deriving the
	// role locally (issue #812 §4.5, issue #1162).
	IsOrgAdmin(ctx context.Context, orgID, userID string) (bool, error)
}

// notifier is the minimal notifications.Service surface the projects service
// needs for membership/role notifications. *notifications.Service satisfies it.
type notifier interface {
	Create(context.Context, notifications.CreateInput) (*notifications.Notification, error)
}

// IngestionBudgetUnparker makes a project's budget-blocked ingestion work
// runnable again and drops any cached over-budget verdict. It is called when a
// budget cap is raised or cleared, so the embedding queue recovers immediately
// instead of after the parked jobs' backoff or the worker's cache TTL (issue
// #724). Satisfied by extraction's chunk embedding worker, which the extraction
// module provides into this service's fx params; absent means the hook is off.
type IngestionBudgetUnparker interface {
	UnparkProjectBudget(ctx context.Context, projectID string) error
}

// deletionRepository abstracts the persistence operations used by the project
// deletion lifecycle (mark, inspect, cancel). *Repository satisfies it.
// Keeping it an interface allows the lifecycle to be unit-tested without a DB.
type deletionRepository interface {
	GetDeletionState(ctx context.Context, id string) (scheduledFor *time.Time, deletedAt *time.Time, found bool, err error)
	MarkPendingDeletion(ctx context.Context, id string, userID string, scheduleAt time.Time) (bool, error)
	CancelPendingDeletion(ctx context.Context, id string) (bool, error)
}

// AgentTriggerSyncer reconciles the in-memory trigger registrations of a
// project's agents with the project's current deletion state. Satisfied by
// *agents.TriggerService; nil disables the hook (tests, standalone wiring).
// Without it, deleting a project would leave its scheduled agents firing until
// the next process start (#1287).
//
// It is installed with SetAgentTriggerSyncer rather than a NewService
// parameter on purpose: *agents.TriggerService needs *mcp.Service, and
// *mcp.Service needs *projects.Service, so taking it as a constructor
// dependency makes the fx graph cyclic and the server refuses to start
// (fixed in the same change that introduced it, 18d3041e7).
type AgentTriggerSyncer interface {
	SyncProjectAgents(ctx context.Context, projectID string) error
}

// Service handles business logic for projects
type Service struct {
	repo                *Repository
	agentRepo           *agents.Repository
	tokenRevoker        TokenRevoker            // optional; nil is safe
	branchReader        BranchReader            // optional; nil is safe
	orgMembershipReader OrgMembershipReader     // optional; nil is safe
	deletionRepo        deletionRepository      // optional; nil is safe
	agentTriggerSyncer  AgentTriggerSyncer      // optional; nil is safe
	notificationsSvc    notifier                // optional; nil is safe
	ingestionUnparker   IngestionBudgetUnparker // optional; nil is safe
	gracePeriod         time.Duration
	log                 *slog.Logger
}

// ServiceParams bundles dependencies for NewService.
type ServiceParams struct {
	fx.In

	Repo      *Repository
	AgentRepo *agents.Repository
	Log       *slog.Logger

	// Optional cross-domain dependencies (nil-safe when not wired).
	TokenRevoker        TokenRevoker            `optional:"true"`
	BranchReader        BranchReader            `optional:"true"`
	OrgMembershipReader OrgMembershipReader     `optional:"true"`
	NotificationsSvc    *notifications.Service  `optional:"true"`
	IngestionUnparker   IngestionBudgetUnparker `optional:"true"`
}

// NewService creates a new project service
func NewService(p ServiceParams) *Service {
	var n notifier
	if p.NotificationsSvc != nil {
		n = p.NotificationsSvc
	}
	return &Service{
		repo:                p.Repo,
		agentRepo:           p.AgentRepo,
		tokenRevoker:        p.TokenRevoker,
		branchReader:        p.BranchReader,
		orgMembershipReader: p.OrgMembershipReader,
		deletionRepo:        p.Repo,
		notificationsSvc:    n,
		ingestionUnparker:   p.IngestionUnparker,
		gracePeriod:         DefaultDeletionGracePeriod,
		log:                 p.Log.With(logger.Scope("projects.svc")),
	}
}

// ConfigureDeletionGracePeriod overrides the window between marking a project
// pending deletion and hard-purging it. Non-positive values are ignored.
func (s *Service) ConfigureDeletionGracePeriod(d time.Duration) {
	if d <= 0 {
		return
	}
	s.gracePeriod = d
}

// SetAgentTriggerSyncer installs the agent-trigger reconciler after
// construction. fx wires it from cmd/server once the agents feature has built
// *agents.TriggerService; it is a setter and not a ServiceParams field because
// TriggerService (via *mcp.Service) depends on *projects.Service, so injecting
// it through the constructor closes a cycle in the fx graph (#1287).
//
// Nil is accepted and disables the hook. Called once during app construction,
// before any request is served, so no locking is needed.
func (s *Service) SetAgentTriggerSyncer(syncer AgentTriggerSyncer) {
	s.agentTriggerSyncer = syncer
}

// unparkIngestionAfterBudgetChange makes a project's budget-blocked ingestion
// work runnable again. It is best-effort: a queue hiccup must not fail the
// budget write that unblocked the customer, and the park delay is bounded as the
// fallback. The context is detached from the request so a client that disconnects
// between the save and the un-park does not leave the queue parked (issue #724).
func (s *Service) unparkIngestionAfterBudgetChange(ctx context.Context, projectID string) {
	if s.ingestionUnparker == nil {
		return
	}
	if err := s.ingestionUnparker.UnparkProjectBudget(context.WithoutCancel(ctx), projectID); err != nil {
		s.log.Warn("failed to unpark budget-blocked ingestion jobs after budget change",
			slog.String("projectID", projectID),
			logger.Error(err))
	}
}

// budgetCapRelaxed reports whether moving a cap from oldCap to newCap widens it
// in a way that can lift a block: the cap was cleared (nil or non-positive means
// unlimited, matching the enforcement gate) or raised. Introducing a cap where
// there was none, lowering one, or leaving it alone is not a relaxation.
func budgetCapRelaxed(oldCap, newCap *float64) bool {
	newUncapped := newCap == nil || *newCap <= 0
	oldUncapped := oldCap == nil || *oldCap <= 0
	switch {
	case newUncapped:
		return !oldUncapped
	case oldUncapped:
		return false
	default:
		return *newCap > *oldCap
	}
}

// ServiceListParams defines parameters for listing projects
type ServiceListParams struct {
	UserID         string
	OrgID          string
	ProjectID      string // If set, restrict results to this single project (for API token scope)
	IncludeStats   bool   // Whether to include aggregate statistics
	IncludePending bool   // Whether to include projects pending deletion
	Limit          int
}

// enrichWithMainBranch populates dto.MainBranchID from the branch store (best-effort; non-fatal).
func (s *Service) enrichWithMainBranch(ctx context.Context, dto *ProjectDTO) {
	if s.branchReader == nil {
		return
	}
	id, err := s.branchReader.GetMainBranchID(ctx, dto.ID)
	if err != nil {
		s.log.WarnContext(ctx, "failed to fetch main branch id", "project_id", dto.ID, "err", err)
		return
	}
	dto.MainBranchID = id
}

// List returns all projects the user is a member of
func (s *Service) List(ctx context.Context, params ServiceListParams) ([]ProjectDTO, error) {
	if params.UserID == "" {
		return []ProjectDTO{}, nil
	}

	// Validate and apply limits; 0 means no limit (return all)
	limit := params.Limit
	if limit < 0 {
		limit = 0
	}
	if limit > MaxLimit {
		limit = MaxLimit
	}

	// Validate orgID if provided - if invalid, return empty list (not an error)
	if params.OrgID != "" && !isValidUUID(params.OrgID) {
		return []ProjectDTO{}, nil
	}

	projects, err := s.repo.List(ctx, ListParams{
		UserID:         params.UserID,
		OrgID:          params.OrgID,
		ProjectID:      params.ProjectID,
		IncludeStats:   params.IncludeStats,
		IncludePending: params.IncludePending,
		Limit:          limit,
	})
	if err != nil {
		return nil, err
	}

	result := make([]ProjectDTO, len(projects))
	for i, p := range projects {
		dto := p.ToDTO()
		s.enrichWithMainBranch(ctx, &dto)
		result[i] = dto
	}
	return result, nil
}

// Policy returns the project's resolved knowledge-pipeline policy. It is the
// slice discovery's auto-apply path consumes (via discoveryjobs.
// PipelinePolicyReader).
func (s *Service) Policy(ctx context.Context, projectID uuid.UUID) (pipeline.Policy, error) {
	project, err := s.repo.GetByID(ctx, projectID.String(), false)
	if err != nil {
		return pipeline.Policy{}, err
	}
	if project == nil {
		return pipeline.Policy{}, apperror.ErrProjectNotFound
	}
	p, _, err := resolvePipeline(project.PipelineMode, project.PipelinePolicy)
	return p, err
}

// BumpSchemaGeneration increments the project's schema generation counter after
// an effective schema change (discovery auto-apply), so extraction backfill can
// detect which documents predate it.
func (s *Service) BumpSchemaGeneration(ctx context.Context, projectID uuid.UUID) error {
	if err := s.repo.BumpSchemaGeneration(ctx, projectID.String()); err != nil {
		return err
	}
	return nil
}

// GetByID returns a project by ID
func (s *Service) GetByID(ctx context.Context, id string, includeStats bool) (*ProjectDTO, error) {
	if !isValidUUID(id) {
		return nil, apperror.New(400, "invalid-uuid", "id must be a valid UUID")
	}

	project, err := s.repo.GetByID(ctx, id, includeStats)
	if err != nil {
		return nil, err
	}
	if project == nil {
		return nil, apperror.ErrNotFound.WithMessage("Project not found")
	}

	dto := project.ToDTO()
	s.enrichWithMainBranch(ctx, &dto)
	return &dto, nil
}

// Create creates a new project
func (s *Service) Create(ctx context.Context, req CreateProjectRequest, userID string) (*ProjectDTO, error) {
	// Validate name
	name := strings.TrimSpace(req.Name)
	if name == "" {
		return nil, apperror.New(400, "validation-failed", "Name required").WithDetails(map[string]any{
			"name": []string{"must not be blank"},
		})
	}

	// Validate orgId is provided
	if req.OrgID == "" {
		return nil, apperror.New(400, "org-required", "Organization id (orgId) is required to create a project")
	}

	// Validate orgId format
	if !isValidUUID(req.OrgID) {
		return nil, apperror.New(400, "invalid-uuid", "orgId must be a valid UUID")
	}

	// Start transaction
	tx, err := s.repo.BeginTx(ctx)
	if err != nil {
		return nil, err
	}
	defer database.RollbackTx(s.log, tx) // no-op after a successful commit

	// Check org exists with pessimistic lock
	orgExists, err := s.repo.CheckOrgExistsWithLock(ctx, tx.Tx, req.OrgID)
	if err != nil {
		return nil, err
	}
	if !orgExists {
		return nil, apperror.New(400, "org-not-found", "Organization not found")
	}

	// The caller must be an org_admin of the target org (scope-authority:
	// org:project:create). Authority is resolved server-side from the membership
	// tables; req.OrgID only selects the resource and is never authorization
	// truth.
	if err := s.AuthorizeOrgAdmin(ctx, req.OrgID, userID); err != nil {
		return nil, err
	}

	// Check for duplicate name in org
	isDuplicate, err := s.repo.CheckDuplicateName(ctx, tx.Tx, req.OrgID, name, "")
	if err != nil {
		return nil, err
	}
	if isDuplicate {
		return nil, apperror.New(400, "duplicate", "Project with this name exists in org")
	}

	// Create the project — default monthly budget of $10 USD with the schema's
	// default 80% alert threshold. The threshold must be set explicitly: the
	// bun insert writes every field, so the zero Go value would otherwise
	// override the column's DEFAULT 0.80 and persist as 0 (issue #1343).
	//
	// The weekly cap defaults to a quarter of the monthly one so a runaway week
	// is caught while the month is still repairable. Existing projects are NOT
	// backfilled (migration 00298 leaves budget_weekly_usd NULL): retrofitting a
	// weekly cap would start blocking agent runs on day one for projects that
	// spend in bursts.
	defaultBudget := DefaultMonthlyBudgetUSD
	defaultAlertThreshold := DefaultBudgetAlertThreshold
	defaultWeeklyBudget := roundCurrency(defaultBudget / 4)
	project := &Project{
		OrganizationID:             req.OrgID,
		Name:                       name,
		BudgetUSD:                  &defaultBudget,
		BudgetAlertThreshold:       defaultAlertThreshold,
		BudgetWeeklyUSD:            &defaultWeeklyBudget,
		BudgetWeeklyAlertThreshold: defaultAlertThreshold,
		PipelineMode:               pipeline.ModeSuggest,
		PipelinePolicy:             pipeline.DefaultPolicy(pipeline.ModeSuggest).Marshal(),
	}
	if req.AutoMergeExtractionBranches != nil {
		project.AutoMergeExtractionBranches = *req.AutoMergeExtractionBranches
	}
	if err := s.repo.Create(ctx, tx.Tx, project); err != nil {
		return nil, err
	}

	// Create membership for the creator as project_admin
	if userID != "" {
		membership := &ProjectMembership{
			ProjectID: project.ID,
			UserID:    userID,
			Role:      RoleProjectAdmin,
		}
		if err := s.repo.CreateMembership(ctx, tx.Tx, membership); err != nil {
			return nil, err
		}
	}

	// Commit transaction
	if err := tx.Commit(); err != nil {
		s.log.Error("failed to commit transaction", logger.Error(err))
		return nil, apperror.ErrDatabase.WithInternal(err)
	}

	s.log.Info("project created",
		slog.String("projectID", project.ID),
		slog.String("name", project.Name),
		slog.String("orgID", project.OrganizationID),
		slog.String("userID", userID))

	// Eagerly provision the graph-query-agent for every new project so it is
	// ready immediately without a separate install step.
	if _, err := s.agentRepo.EnsureGraphQueryAgent(ctx, project.ID); err != nil {
		// Non-fatal: the agent will be created lazily on first /query call.
		s.log.Warn("failed to provision graph-query-agent for new project",
			slog.String("projectID", project.ID),
			slog.String("error", err.Error()))
	}

	dto := project.ToDTO()
	s.enrichWithMainBranch(ctx, &dto)
	return &dto, nil
}

// Update updates a project
func (s *Service) Update(ctx context.Context, id string, req UpdateProjectRequest) (*ProjectDTO, error) {
	if !isValidUUID(id) {
		return nil, apperror.New(400, "invalid-uuid", "id must be a valid UUID")
	}

	// Get existing project
	project, err := s.repo.GetByID(ctx, id, false)
	if err != nil {
		return nil, err
	}
	if project == nil {
		return nil, apperror.ErrNotFound.WithMessage("Project not found")
	}

	// Check if there are any updates to apply
	hasUpdates := false

	// A budget cap that is raised or cleared must un-park the project's
	// budget-blocked ingestion work (issue #724), so keep the pre-update values.
	oldBudgetUSD, oldBudgetWeeklyUSD := project.BudgetUSD, project.BudgetWeeklyUSD

	if req.Name != nil {
		name := strings.TrimSpace(*req.Name)
		if name == "" {
			return nil, apperror.New(400, "validation-failed", "Name cannot be empty").WithDetails(map[string]any{
				"name": []string{"must not be blank"},
			})
		}
		if name != project.Name {
			// Check for duplicate name in org
			isDuplicate, err := s.repo.CheckDuplicateName(ctx, nil, project.OrganizationID, name, id)
			if err != nil {
				return nil, err
			}
			if isDuplicate {
				return nil, apperror.New(400, "duplicate", "Project with this name already exists in the organization")
			}
			project.Name = name
			hasUpdates = true
		}
	}

	if req.ProjectInfo != nil {
		project.ProjectInfo = req.ProjectInfo
		hasUpdates = true
	}

	if req.ChatPromptTemplate != nil {
		project.ChatPromptTemplate = req.ChatPromptTemplate
		hasUpdates = true
	}

	if req.AutoExtractObjects != nil {
		project.AutoExtractObjects = *req.AutoExtractObjects
		hasUpdates = true
	}

	if req.AutoMergeExtractionBranches != nil {
		project.AutoMergeExtractionBranches = *req.AutoMergeExtractionBranches
		hasUpdates = true
	}

	if req.AutoDiscoveryEnabled != nil {
		project.AutoDiscoveryEnabled = *req.AutoDiscoveryEnabled
		hasUpdates = true
	}

	if req.AutoExtractSourceSyncs != nil {
		project.AutoExtractSourceSyncs = *req.AutoExtractSourceSyncs
		hasUpdates = true
	}

	if req.PipelineMode != nil || req.PipelinePolicy != nil {
		if err := applyPipelineUpdate(project, req); err != nil {
			return nil, err
		}
		hasUpdates = true
	}

	if req.AutoExtractConfig != nil {
		project.AutoExtractConfig = req.AutoExtractConfig
		hasUpdates = true
	}

	if req.SkillCapture != nil {
		if err := skills.ValidateProjectSkillCapture(req.SkillCapture); err != nil {
			return nil, err
		}
		project.SkillCapture = req.SkillCapture.Normalized()
		hasUpdates = true
	}

	if req.BudgetUSD != nil {
		project.BudgetUSD = req.BudgetUSD
		hasUpdates = true
	}

	if req.BudgetAlertThreshold != nil {
		if err := validateBudgetAlertThreshold(*req.BudgetAlertThreshold); err != nil {
			return nil, err
		}
		project.BudgetAlertThreshold = *req.BudgetAlertThreshold
		hasUpdates = true
	}

	if req.BudgetWeeklyUSD != nil {
		project.BudgetWeeklyUSD = req.BudgetWeeklyUSD
		hasUpdates = true
	}

	if req.BudgetWeeklyAlertThreshold != nil {
		if err := validateBudgetWeeklyAlertThreshold(*req.BudgetWeeklyAlertThreshold); err != nil {
			return nil, err
		}
		project.BudgetWeeklyAlertThreshold = *req.BudgetWeeklyAlertThreshold
		hasUpdates = true
	}

	// If no updates, return current project
	if !hasUpdates {
		dto := project.ToDTO()
		s.enrichWithMainBranch(ctx, &dto)
		return &dto, nil
	}

	// Update the project
	if err := s.repo.Update(ctx, project); err != nil {
		return nil, err
	}

	s.log.Info("project updated",
		slog.String("projectID", project.ID),
		slog.String("name", project.Name))

	// Raising or clearing either cap lifts (or can lift) the project's budget
	// block, so un-park its embedding jobs and drop the worker's cached verdict
	// now rather than after the park backoff or the cache TTL (issue #724).
	if budgetCapRelaxed(oldBudgetUSD, project.BudgetUSD) ||
		budgetCapRelaxed(oldBudgetWeeklyUSD, project.BudgetWeeklyUSD) {
		s.unparkIngestionAfterBudgetChange(ctx, project.ID)
	}

	dto := project.ToDTO()
	s.enrichWithMainBranch(ctx, &dto)
	return &dto, nil
}

// Transfer reparents a project to another organization.
func (s *Service) Transfer(ctx context.Context, projectID, destOrgID, userID string) (*ProjectDTO, error) {
	if !isValidUUID(projectID) {
		return nil, apperror.New(400, "invalid-uuid", "id must be a valid UUID")
	}
	if !isValidUUID(destOrgID) {
		return nil, apperror.New(400, "invalid-uuid", "orgId must be a valid UUID")
	}

	// Get existing project
	project, err := s.repo.GetByID(ctx, projectID, false)
	if err != nil {
		return nil, err
	}
	if project == nil {
		return nil, apperror.ErrNotFound.WithMessage("Project not found")
	}

	sourceOrg := project.OrganizationID
	if sourceOrg == destOrgID {
		return nil, apperror.New(400, "bad_request", "Project already belongs to the destination organization")
	}

	if s.orgMembershipReader == nil {
		return nil, apperror.ErrInternal.WithInternal(errors.New("org membership reader not configured"))
	}

	// Requester must be org_admin of the project's current org. The decision is
	// the shared app-side org-administration check, not a locally re-derived
	// role comparison (issue #812 §4.5, issue #1162).
	isSourceOrgAdmin, err := s.orgMembershipReader.IsOrgAdmin(ctx, sourceOrg, userID)
	if err != nil {
		return nil, err
	}
	if !isSourceOrgAdmin {
		return nil, apperror.ErrForbidden.WithMessage("Only an org_admin of the project's current organization can transfer it")
	}

	// Requester must be a member of the destination org.
	role, err := s.orgMembershipReader.GetMembershipRole(ctx, destOrgID, userID)
	if err != nil {
		return nil, err
	}
	if role == "" {
		return nil, apperror.ErrForbidden.WithMessage("You must be a member of the destination organization")
	}

	if err := s.repo.TransferProject(ctx, projectID, destOrgID); err != nil {
		return nil, err
	}

	project.OrganizationID = destOrgID

	s.log.Info("project transferred",
		slog.String("projectID", project.ID),
		slog.String("fromOrg", sourceOrg),
		slog.String("toOrg", destOrgID),
		slog.String("userID", userID))

	dto := project.ToDTO()
	s.enrichWithMainBranch(ctx, &dto)
	return &dto, nil
}

// DeletionInfo describes the outcome of a project deletion request.
type DeletionInfo struct {
	// ScheduledFor is the time at which the project will be hard-purged.
	ScheduledFor time.Time
	// AlreadyPending is true when the project was already pending deletion and
	// no new schedule was created (idempotent repeat request).
	AlreadyPending bool
}

// syncAgentTriggersAfterDeletionStateChange reconciles the project's agent
// trigger registrations after deleted_at changed. The row write is already
// committed when this runs, so a reconciliation failure is logged rather than
// returned: reporting an error would tell the caller the deletion did not
// happen even though it did. The startup sync (which filters deleted projects)
// and a retry of the same request are the backstops.
func (s *Service) syncAgentTriggersAfterDeletionStateChange(ctx context.Context, projectID string) {
	if s.agentTriggerSyncer == nil {
		return
	}
	if err := s.agentTriggerSyncer.SyncProjectAgents(ctx, projectID); err != nil {
		s.log.Error("failed to reconcile agent triggers after project deletion state change",
			slog.String("projectID", projectID),
			slog.String("error", err.Error()))
	}
}

// RequestDeletion synchronously marks a project as pending deletion and schedules
// it for hard purge after the configured grace period. It is idempotent: if the
// project is already pending deletion the existing schedule is returned with
// AlreadyPending=true and no error.
func (s *Service) RequestDeletion(ctx context.Context, id string, userID string) (*DeletionInfo, error) {
	if !isValidUUID(id) {
		return nil, apperror.New(400, "invalid-uuid", "id must be a valid UUID")
	}
	if s.deletionRepo == nil {
		return nil, apperror.NewDatabase("Deletion repository not configured", nil)
	}

	scheduledFor, _, found, err := s.deletionRepo.GetDeletionState(ctx, id)
	if err != nil {
		return nil, err
	}
	if found && scheduledFor != nil {
		// Reconcile even on the idempotent path: a previous request whose
		// trigger teardown failed heals on retry.
		s.syncAgentTriggersAfterDeletionStateChange(ctx, id)
		return &DeletionInfo{ScheduledFor: *scheduledFor, AlreadyPending: true}, nil
	}

	grace := s.gracePeriod
	if grace <= 0 {
		grace = DefaultDeletionGracePeriod
	}
	scheduleAt := time.Now().Add(grace)

	marked, err := s.deletionRepo.MarkPendingDeletion(ctx, id, userID, scheduleAt)
	if err != nil {
		return nil, err
	}
	if !marked {
		// Another request may have marked it between our read and update, or the
		// project does not exist. Re-read to distinguish those cases.
		scheduledFor, _, found, rerr := s.deletionRepo.GetDeletionState(ctx, id)
		if rerr != nil {
			return nil, rerr
		}
		if found && scheduledFor != nil {
			s.syncAgentTriggersAfterDeletionStateChange(ctx, id)
			return &DeletionInfo{ScheduledFor: *scheduledFor, AlreadyPending: true}, nil
		}
		return nil, apperror.ErrNotFound.WithMessage("Project not found")
	}

	// The project is now soft-deleted: stop its enabled agents in the same
	// request, otherwise their cron and reaction registrations keep firing
	// until the next process start (#1287).
	s.syncAgentTriggersAfterDeletionStateChange(ctx, id)

	s.log.Info("project marked pending deletion",
		slog.String("projectID", id),
		slog.String("initiatedBy", userID),
		slog.Time("scheduledFor", scheduleAt))

	return &DeletionInfo{ScheduledFor: scheduleAt}, nil
}

// CancelDeletion restores a project that is within its deletion grace period.
func (s *Service) CancelDeletion(ctx context.Context, id string) error {
	if !isValidUUID(id) {
		return apperror.New(400, "invalid-uuid", "id must be a valid UUID")
	}
	if s.deletionRepo == nil {
		return apperror.NewDatabase("Deletion repository not configured", nil)
	}

	cancelled, err := s.deletionRepo.CancelPendingDeletion(ctx, id)
	if err != nil {
		return err
	}
	if !cancelled {
		return apperror.ErrNotFound.WithMessage("Project not pending deletion")
	}

	// The project is active again: re-register the agents the delete stopped.
	// Symmetry matters — a restore that leaves agents dormant would be the same
	// silent failure in reverse.
	s.syncAgentTriggersAfterDeletionStateChange(ctx, id)

	s.log.Info("project deletion cancelled, project restored", slog.String("projectID", id))
	return nil
}

// ListMembers returns all members of a project.
// When includeStats is true, each member includes lastActiveAt from their API tokens.
func (s *Service) ListMembers(ctx context.Context, projectID string, includeStats bool, actorID string) ([]ProjectMemberDTO, error) {
	if !isValidUUID(projectID) {
		return nil, apperror.New(400, "invalid-uuid", "projectId must be a valid UUID")
	}

	// Check project exists
	project, err := s.repo.GetByID(ctx, projectID, false)
	if err != nil {
		return nil, err
	}
	if project == nil {
		return nil, apperror.ErrNotFound.WithMessage("Project not found")
	}

	// Cross-member activity is admin-only. A plain member still gets the list,
	// just without the activity columns (member-activity capability).
	if includeStats && !s.canSeeMemberActivity(ctx, project, actorID) {
		includeStats = false
	}

	members, err := s.repo.ListMembers(ctx, projectID, includeStats)
	if err != nil {
		return nil, err
	}
	if includeStats {
		now := time.Now().UTC()
		for i := range members {
			members[i].ActivityTier = activity.TierFor(members[i].LastActiveAt, false, now)
			members[i].ActivityScore = activity.Score(members[i].RequestCount, members[i].ActionCount, members[i].ActiveDays)
		}
	}
	return members, nil
}

// canSeeMemberActivity reports whether actorID is a project admin or an admin
// of the project's owning organization.
func (s *Service) canSeeMemberActivity(ctx context.Context, project *Project, actorID string) bool {
	if project == nil || actorID == "" {
		return false
	}
	ok, err := auth.CanAdministerProject(ctx, s.repo.db, project.ID, actorID)
	if err != nil {
		return false
	}
	if ok {
		return true
	}
	if project.OrganizationID == "" {
		return false
	}
	ok, err = auth.CanAdministerOrg(ctx, s.repo.db, project.OrganizationID, actorID)
	return err == nil && ok
}

// RemoveMember removes a member from a project
func (s *Service) RemoveMember(ctx context.Context, projectID, userID string) error {
	if !isValidUUID(projectID) {
		return apperror.New(400, "invalid-uuid", "projectId must be a valid UUID")
	}
	if !isValidUUID(userID) {
		return apperror.New(400, "invalid-uuid", "userId must be a valid UUID")
	}

	// Check project exists
	project, err := s.repo.GetByID(ctx, projectID, false)
	if err != nil {
		return err
	}
	if project == nil {
		return apperror.ErrNotFound.WithMessage("Project not found")
	}

	// Get the membership to check role
	membership, err := s.repo.GetMembership(ctx, projectID, userID)
	if err != nil {
		return err
	}
	if membership == nil {
		return apperror.ErrNotFound.WithMessage("Member not found")
	}

	// If removing an admin, check if they're the last admin
	if membership.Role == RoleProjectAdmin {
		adminCount, err := s.repo.CountAdmins(ctx, projectID)
		if err != nil {
			return err
		}
		if adminCount <= 1 {
			return apperror.New(403, "last-admin", "Cannot remove the last admin from the project. Assign another admin first.")
		}
	}

	// Remove the member
	removed, err := s.repo.RemoveMember(ctx, projectID, userID)
	if err != nil {
		return err
	}
	if !removed {
		return apperror.ErrNotFound.WithMessage("Member not found")
	}

	// Revoke all project-scoped tokens for the removed member
	if s.tokenRevoker != nil {
		if revokeErr := s.tokenRevoker.RevokeByProjectAndUser(ctx, projectID, userID); revokeErr != nil {
			// Non-fatal: log and continue — membership is already removed
			s.log.Warn("failed to revoke member tokens on removal",
				slog.String("projectID", projectID),
				slog.String("userID", userID),
				slog.String("error", revokeErr.Error()))
		}
	}

	s.log.Info("project member removed",
		slog.String("projectID", projectID),
		slog.String("userID", userID))

	s.emitAccountNotification(ctx, userID, projectID, "project.member.removed", "membership",
		"Removed from project",
		fmt.Sprintf("You were removed from project %s.", project.Name))

	return nil
}

// roleRank orders project roles so downgrades can be detected: higher rank
// means more authority. Unknown roles rank -1.
func roleRank(role string) int {
	switch role {
	case RoleProjectAdmin:
		return 2
	case RoleProjectUser:
		return 1
	case RoleProjectViewer:
		return 0
	default:
		return -1
	}
}

// UpdateMemberRole changes a project member's role.
func (s *Service) UpdateMemberRole(ctx context.Context, projectID, userID, role string) error {
	if !isValidUUID(projectID) {
		return apperror.New(400, "invalid-uuid", "projectId must be a valid UUID")
	}
	if !isValidUUID(userID) {
		return apperror.New(400, "invalid-uuid", "userId must be a valid UUID")
	}
	if roleRank(role) < 0 {
		return apperror.New(400, "invalid-role", "role must be one of project_admin, project_user, project_viewer")
	}

	// Check project exists
	project, err := s.repo.GetByID(ctx, projectID, false)
	if err != nil {
		return err
	}
	if project == nil {
		return apperror.NewNotFound("project", projectID)
	}

	// Get the current membership to check role
	membership, err := s.repo.GetMembership(ctx, projectID, userID)
	if err != nil {
		return err
	}
	if membership == nil {
		return apperror.NewNotFound("member", userID)
	}

	// Guard against demoting the last admin: a project must always retain at
	// least one project_admin.
	if membership.Role == RoleProjectAdmin && role != RoleProjectAdmin {
		adminCount, err := s.repo.CountAdmins(ctx, projectID)
		if err != nil {
			return err
		}
		if adminCount <= 1 {
			return apperror.New(403, "last-admin", "Cannot remove the last admin from the project. Assign another admin first.")
		}
	}

	// Persist the role change.
	updated, err := s.repo.UpdateMemberRole(ctx, projectID, userID, role)
	if err != nil {
		return err
	}
	if !updated {
		return apperror.NewNotFound("member", userID)
	}

	// On downgrade (admin → user/viewer or user → viewer) revoke the member's
	// project-scoped tokens so stale privileges cannot outlive the role change.
	// No revoke on upgrade or no-op.
	if roleRank(role) < roleRank(membership.Role) {
		if s.tokenRevoker != nil {
			if revokeErr := s.tokenRevoker.RevokeByProjectAndUser(ctx, projectID, userID); revokeErr != nil {
				// Non-fatal: log and continue — role is already updated
				s.log.Warn("failed to revoke member tokens on role change",
					slog.String("projectID", projectID),
					slog.String("userID", userID),
					slog.String("error", revokeErr.Error()))
			}
		}
	}

	s.log.Info("project member role updated",
		slog.String("projectID", projectID),
		slog.String("userID", userID),
		slog.String("role", role))

	s.emitAccountNotification(ctx, userID, projectID, "user.role.changed", "permissions",
		"Role changed",
		fmt.Sprintf("Your role in project %s is now %s.", project.Name, role))

	return nil
}

// emitAccountNotification sends a mandatory account-scope notification to the
// given user via the central producer. Best-effort: a nil service or a Create
// error is logged, never returned, so a notification failure cannot fail the
// membership/role mutation it accompanies.
func (s *Service) emitAccountNotification(ctx context.Context, userID, projectID, eventKey, category, title, message string) {
	if s.notificationsSvc == nil {
		return
	}
	if _, err := s.notificationsSvc.Create(ctx, notifications.CreateInput{
		UserID:    userID,
		ProjectID: &projectID,
		Scope:     notifications.ScopeAccount,
		EventKey:  eventKey,
		Title:     title,
		Message:   message,
		Severity:  "info",
		Category:  &category,
	}); err != nil {
		s.log.Warn("failed to emit account notification",
			slog.String("event_key", eventKey),
			slog.String("userID", userID),
			slog.String("error", err.Error()))
	}
}

// IsUserMember checks if a user is a member of a project
func (s *Service) IsUserMember(ctx context.Context, projectID, userID string) (bool, error) {
	return s.repo.IsUserMember(ctx, projectID, userID)
}

// projectAccessLevel is the minimum authority a caller must hold over an
// addressed project for a project-addressed route.
type projectAccessLevel int

const (
	// accessProjectMember permits any project member or any member of the
	// project's owning organization (project-metadata read surfaces).
	accessProjectMember projectAccessLevel = iota
	// accessProjectMemberOrOrgAdmin permits any project member or an org_admin of
	// the owning org (member-PII read surface — see accessOrgAdmin note).
	accessProjectMemberOrOrgAdmin
	// accessProjectAdmin permits a project_admin or an org_admin of the owning org.
	accessProjectAdmin
	// accessOrgAdmin permits only an org_admin of the owning org (destructive
	// org-level surfaces: delete, restore).
	accessOrgAdmin
)

// authorizeProject authorizes a caller (userID) against the addressed project.
// The owning org is resolved server-side from the project id — never from caller
// input — so a client-supplied project id at most selects the resource, and the
// caller's authority over THAT resource is always verified. Refusals follow the
// domain convention: a foreign or unknown project returns 404 (no existence
// oracle), while a recognised caller without sufficient authority returns 403.
func (s *Service) authorizeProject(ctx context.Context, projectID, userID string, level projectAccessLevel) error {
	// Validate before any query so a malformed id returns 400 invalid-uuid
	// rather than a PostgreSQL cast error surfacing as 500.
	if !isValidUUID(projectID) {
		return apperror.New(400, "invalid-uuid", "id must be a valid UUID")
	}

	orgID, found, err := s.repo.GetOrganizationID(ctx, projectID)
	if err != nil {
		return err
	}
	if !found {
		return apperror.ErrProjectNotFound
	}

	projectRole, orgRole, err := s.callerRoles(ctx, projectID, orgID, userID)
	if err != nil {
		return err
	}

	isProjectMember := projectRole != ""
	isOrgMember := orgRole != ""
	isProjectAdmin := projectRole == RoleProjectAdmin

	// Org-admin authority is the single shared app-side decision
	// (pkg/auth.CanAdministerOrg, via OrgMembershipReader.IsOrgAdmin), never a
	// locally re-derived role comparison (issue #812 §4.5, issue #1162). Only an
	// existing org member can be org_admin, so the extra read is skipped for
	// non-members and only performed for the levels that consult it.
	isOrgAdmin := false
	if isOrgMember && level != accessProjectMember {
		if s.orgMembershipReader == nil {
			return apperror.ErrInternal
		}
		isOrgAdmin, err = s.orgMembershipReader.IsOrgAdmin(ctx, orgID, userID)
		if err != nil {
			return err
		}
	}

	allowed := false
	switch level {
	case accessProjectMember:
		allowed = isProjectMember || isOrgMember
	case accessProjectMemberOrOrgAdmin:
		allowed = isProjectMember || isOrgAdmin
	case accessProjectAdmin:
		allowed = isProjectAdmin || isOrgAdmin
	case accessOrgAdmin:
		allowed = isOrgAdmin
	}
	if allowed {
		return nil
	}

	// Refusals: a caller who can see the project (project member or any org
	// member) but lacks the required authority gets 403; a foreign caller gets
	// 404 (no existence oracle).
	if isProjectMember || isOrgMember {
		return apperror.ErrForbidden
	}
	return apperror.ErrProjectNotFound
}

// callerRoles resolves the caller's project membership role and their role in the
// project's owning organization. A nil orgMembershipReader yields no org role
// (fail-closed for org_admin-dependent checks; project-member reads are
// unaffected). The project's owning org (orgID) is passed in already resolved
// server-side by authorizeProject.
func (s *Service) callerRoles(ctx context.Context, projectID, orgID, userID string) (projectRole, orgRole string, err error) {
	if userID == "" {
		return "", "", nil
	}

	m, err := s.repo.GetMembership(ctx, projectID, userID)
	if err != nil {
		return "", "", err
	}
	if m != nil {
		projectRole = m.Role
	}

	if s.orgMembershipReader != nil {
		role, oerr := s.orgMembershipReader.GetMembershipRole(ctx, orgID, userID)
		if oerr != nil {
			return "", "", oerr
		}
		orgRole = role
	}

	return projectRole, orgRole, nil
}

// AuthorizeOrgAdmin requires the caller to be an org_admin of the addressed
// organization. It is the shared authority seam for org-addressed mutations
// (project creation) where the org id may be client-supplied and must never be
// trusted as authorization truth: the caller's org_admin authority is resolved
// server-side through the single app-side org-administration check
// (pkg/auth.CanAdministerOrg, via OrgMembershipReader.IsOrgAdmin). Both the REST
// Create path and the MCP project-create tool call this helper so the two
// entrypoints cannot drift (issue #1041; issue #812 §4.5, issue #1162).
func (s *Service) AuthorizeOrgAdmin(ctx context.Context, orgID, userID string) error {
	if s.orgMembershipReader == nil {
		return apperror.ErrInternal
	}
	isAdmin, err := s.orgMembershipReader.IsOrgAdmin(ctx, orgID, userID)
	if err != nil {
		return err
	}
	if !isAdmin {
		return apperror.ErrForbidden
	}
	return nil
}

// Helper to validate UUID format
func isValidUUID(id string) bool {
	return uuidRegex.MatchString(id)
}

// validateBudgetAlertThreshold rejects thresholds that are not fractions in
// (0, 1]. A threshold of 0 means "alert at $0 spend" (the #1347 regression);
// >1 would only alert after the spend cap is already breached, and the
// NUMERIC(3,2) column cannot store >9.99 anyway.
func validateBudgetAlertThreshold(threshold float64) error {
	return validateAlertThreshold(threshold, "budget_alert_threshold")
}

// validateBudgetWeeklyAlertThreshold is validateBudgetAlertThreshold for the
// weekly window; the two thresholds are validated identically so a value the UI
// accepts for one can never be rejected for the other.
func validateBudgetWeeklyAlertThreshold(threshold float64) error {
	return validateAlertThreshold(threshold, "budget_weekly_alert_threshold")
}

func validateAlertThreshold(threshold float64, field string) error {
	if threshold <= 0 || threshold > 1 {
		return apperror.New(400, "validation-failed", "budget alert threshold must be greater than 0 and at most 1 (1-100%)").WithDetails(map[string]any{
			field: []string{"must be greater than 0 and at most 1"},
		})
	}
	return nil
}

// roundCurrency rounds a USD amount to cents, so a derived default such as
// monthly/4 lands on 2.75 rather than 2.7500000000000004.
func roundCurrency(v float64) float64 {
	return math.Round(v*100) / 100
}

// ResetBudgetPeriod restarts one budget window from now, by moving that
// window's cycle anchor. The other window (and every usage row) is untouched:
// resetting the week must not erase what has been spent this month, and the
// usage ledger is never rewritten — only the accounting window moves.
//
// Authorization is accessProjectAdmin, the same level the budget PATCH
// requires. This is a mutation that can unblock agent runs, so it must never be
// reachable through a member-level read guard.
func (s *Service) ResetBudgetPeriod(ctx context.Context, projectID string, window BudgetWindow, userID string) (*BudgetPeriod, error) {
	var bw budgetwindow.Window
	switch window {
	case BudgetWindowWeek:
		bw = budgetwindow.Week
	case BudgetWindowMonth:
		bw = budgetwindow.Month
	default:
		return nil, apperror.New(400, "validation-failed", "window must be week or month")
	}

	if err := s.authorizeProject(ctx, projectID, userID, accessProjectAdmin); err != nil {
		return nil, err
	}

	now := time.Now().UTC()
	if err := s.repo.ResetBudgetWindowAnchor(ctx, projectID, bw, now); err != nil {
		return nil, err
	}

	// The reset restarts this window's spend, so a project blocked by it is no
	// longer over budget: wake its parked ingestion like a cap change does
	// (issue #724). Without this, the documents keep reporting "budget exceeded"
	// for up to the park delay after the admin's fix.
	s.unparkIngestionAfterBudgetChange(ctx, projectID)

	// Report the window the caller now sees, computed by the same package the
	// provider uses for spend and alerts.
	p := budgetwindow.PeriodFor(now, &now, bw)
	return &BudgetPeriod{Window: window, PeriodStart: p.Start, PeriodEnd: p.End}, nil
}

// SkillCaptureConfigForProject returns the project's skill-capture policy.
// It implements skills.ProjectSkillCaptureReader so the capture loop can read
// the master switch without importing the projects domain.
func (s *Service) SkillCaptureConfigForProject(ctx context.Context, projectID string) (*skills.ProjectSkillCaptureConfig, error) {
	project, err := s.repo.GetByID(ctx, projectID, false)
	if err != nil {
		return nil, err
	}
	if project == nil {
		return nil, apperror.ErrNotFound.WithMessage("Project not found")
	}
	cfg := project.SkillCapture
	return &cfg, nil
}

// ListSkillCaptureProjects returns the ids of live projects that have opted in.
func (s *Service) ListSkillCaptureProjects(ctx context.Context) ([]string, error) {
	return s.repo.ListSkillCaptureProjectIDs(ctx)
}
