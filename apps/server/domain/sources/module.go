package sources

import (
	"context"
	"log/slog"

	"github.com/google/uuid"
	"go.uber.org/fx"

	"github.com/emergent-company/emergent.memory/domain/agents"
	"github.com/emergent-company/emergent.memory/domain/discoveryjobs"
	"github.com/emergent-company/emergent.memory/domain/graph"
	"github.com/emergent-company/emergent.memory/domain/mcp"
	"github.com/emergent-company/emergent.memory/domain/mcpregistry"
	"github.com/emergent-company/emergent.memory/domain/projects"
	"github.com/emergent-company/emergent.memory/domain/schemas"
	"github.com/emergent-company/emergent.memory/internal/config"
	"github.com/emergent-company/emergent.memory/internal/gdrive"
)

var Module = fx.Module("sources",
	fx.Provide(
		NewRepository,
		NewConfiguredRegistry,
		ProvideService,
		NewHandler,
		NewDiscoveryStarter,
		NewSourceExtractReader,
		NewSyncWorker,
		NewReviewToolHandler,
	),
	fx.Invoke(
		RegisterRoutes,
		RegisterSyncWorkerLifecycle,
		RegisterSyncSchedulerTask,
		RegisterSourceToolHandler,
		RegisterReviewToolHandler,
		WireReviewToolWorkObjectStore,
		RegisterSourceMCPBackfill,
		RegisterProbeSchedulerTask,
	),
)

// ProvideService builds the production source service. It wires the Drive
// account-email lookup used to label a source's credentials; unit tests build
// the service directly (NewService) and therefore never make the network call.
func ProvideService(repo *Repository, cfg *config.Config, log *slog.Logger, registry *Registry, publisher NotificationPublisher, graphSvc *graph.Service, schemasSvc *schemas.Service, mcpReg *mcpregistry.Service) *Service {
	return NewService(repo, cfg, log, registry,
		WithAccountEmailResolver(driveAccountEmailResolver),
		WithNotificationPublisher(publisher),
		WithGraphService(graphSvc),
		WithObjectTypeProvisioner(NewSchemaProvisioner(schemasSvc)),
		WithSourceMCPServers(mcpReg))
}

// RegisterSourceToolHandler exposes the sources domain as an mcp.Service tool
// handler, so Gmail tools appear on the official /api/mcp surface and in the
// agent tool pool.
func RegisterSourceToolHandler(mcpSvc *mcp.Service, svc *Service) {
	mcpSvc.RegisterSourceToolHandler(svc)
}

// RegisterReviewToolHandler exposes github-pr-diff / github-review-submit. It is
// unconditional: the sources module is always loaded, unlike the githubapp
// module it replaces, so the static catalog never advertises a tool without an
// executor (#579). mcp refuses a second provider claiming these names.
func RegisterReviewToolHandler(mcpSvc *mcp.Service, h *ReviewToolHandler) {
	mcpSvc.RegisterGitHubAppToolHandler(h)
}

// driveAccountEmailResolver reads the account email through a short-lived Drive
// client built from the exchange's access token.
func driveAccountEmailResolver(ctx context.Context, accessToken string) (string, error) {
	return gdrive.AccountEmailFromToken(ctx, accessToken)
}

// discoveryStarterAdapter adapts *discoveryjobs.Service to the DiscoveryStarter
// interface used by the sync worker, building a StartDiscoveryRequest from the
// newly ingested document ids.
type discoveryStarterAdapter struct {
	svc *discoveryjobs.Service
}

func (a *discoveryStarterAdapter) Enqueue(ctx context.Context, projectID uuid.UUID, documentIDs []uuid.UUID) error {
	if len(documentIDs) == 0 {
		return nil
	}
	return a.svc.Enqueue(ctx, projectID, documentIDs)
}

// AutoDiscoveryEnabled reports the project's auto-discovery setting, read
// through the discovery domain so the worker needs no project repository.
func (a *discoveryStarterAdapter) AutoDiscoveryEnabled(ctx context.Context, projectID uuid.UUID) (bool, error) {
	return a.svc.AutoDiscoveryEnabled(ctx, projectID)
}

// PipelineMode reports the project's knowledge-pipeline mode, read through the
// discovery domain so a project on mode off never has discovery enqueued after
// a source sync (#1584).
func (a *discoveryStarterAdapter) PipelineMode(ctx context.Context, projectID uuid.UUID) (string, error) {
	return a.svc.PipelineMode(ctx, projectID)
}

// NewDiscoveryStarter provides DiscoveryStarter backed by the discovery module.
func NewDiscoveryStarter(svc *discoveryjobs.Service) DiscoveryStarter {
	return &discoveryStarterAdapter{svc: svc}
}

// sourceExtractAdapter adapts *projects.Repository to SourceExtractReader so the
// sync worker can honour the project's extraction switch without importing the
// projects domain itself.
type sourceExtractAdapter struct {
	repo *projects.Repository
}

func (a *sourceExtractAdapter) AutoExtractSourceSyncs(ctx context.Context, projectID uuid.UUID) (bool, error) {
	return a.repo.AutoExtractSourceSyncs(ctx, projectID.String())
}

// NewSourceExtractReader provides SourceExtractReader backed by projects.
func NewSourceExtractReader(repo *projects.Repository) SourceExtractReader {
	return &sourceExtractAdapter{repo: repo}
}

// RegisterSyncWorkerLifecycle registers the sync worker with the fx lifecycle.
func RegisterSyncWorkerLifecycle(lc fx.Lifecycle, worker *SyncWorker) {
	lc.Append(fx.Hook{
		OnStart: func(ctx context.Context) error {
			// Background context: the fx lifecycle context has a short timeout
			// and would cancel the worker goroutine after startup completes.
			return worker.Start(context.Background())
		},
		OnStop: func(ctx context.Context) error {
			return worker.Stop(ctx)
		},
	})
}

// RegisterSourceMCPBackfill provisions source-backed MCP servers for rows that
// predate the feature. Runs in the background so startup is not blocked.
func RegisterSourceMCPBackfill(lc fx.Lifecycle, svc *Service) {
	lc.Append(fx.Hook{OnStart: func(context.Context) error {
		go svc.BackfillSourceMCP(context.Background())
		return nil
	}})
}

// SourceEventsModule provides the App-scoped webhook ingress and the source
// event dispatcher. It depends on the agents repository (enqueue) so it is
// loaded only when FEATURE_AGENTS is on.
var SourceEventsModule = fx.Module("source-events",
	fx.Provide(
		provideSourceWorkObjectStore,
		NewSourceEventDispatcher,
		NewSourceEventHandler,
		NewSourceTriggerInvocationResolver,
		NewSchemaProvisioner,
		NewReviewGateService,
	),
	fx.Invoke(RegisterSourceEventRoutes, WireAgentRepository, WireSourceWorkObjectStore, WireSourceCredentialMinter, WireWorkInvocationResolver, WireWorkIssueClaimer, WireSourceObjectTypes, WireSourceReviewGates, WireReviewToolReviewGates, WireReviewToolAgentRuns, WireReviewToolReworker, WireSourceEventReworker, WireWorkBudgetParkListener, WireWorkBlockedListener, WireAgentDisabledSkipListener, WireRunTerminalListener, RegisterFailedCheckSchedulerTask),
)

// WireSourceCredentialMinter lets the executor mint a source-scoped GitHub App
// token at run start. The source module owns the App key; the executor only
// names the source and requested permissions.
func WireSourceCredentialMinter(ae *agents.AgentExecutor, h *ReviewToolHandler) {
	if ae != nil && h != nil {
		ae.SetSourceCredentialMinter(h)
	}
}

// WireSourceObjectTypes gives the issue dispatcher the schema provisioner so
// pre-existing github_app sources get the GitHubIssue board type before the
// first issue item is written.
func WireSourceObjectTypes(d *SourceEventDispatcher, p ObjectTypeProvisioner) {
	if d != nil && p != nil {
		d.SetObjectTypes(p)
	}
}

// WireWorkBudgetParkListener makes a review lane parked by the project spending
// gate publish a visible `reviewed` check instead of leaving the required check
// in_progress with no reviewer ever scheduled (#1032).
func WireWorkBudgetParkListener(r *agents.Repository, d *SourceEventDispatcher) {
	if r != nil && d != nil {
		r.AddWorkBudgetParkListener(d.OnWorkBudgetParked)
	}
}

// WireWorkBlockedListener makes a review lane that acquires a durable work block
// publish a visible `reviewed` check instead of leaving the required check
// in_progress with no cause (#1822).
func WireWorkBlockedListener(r *agents.Repository, d *SourceEventDispatcher) {
	if r != nil && d != nil {
		r.AddWorkBlockedListener(d.OnWorkBlocked)
	}
}

// WireAgentDisabledSkipListener releases the source state a run held when its
// agent was disabled before the run could execute. Without it the claim stays
// pending (every later delivery is suppressed as a duplicate) and the required
// `reviewed` check stays in_progress for ever (#1699).
func WireAgentDisabledSkipListener(r *agents.Repository, d *SourceEventDispatcher) {
	if r != nil && d != nil {
		r.AddAgentDisabledSkipListener(d.OnAgentDisabledSkip)
	}
}

// WireRunTerminalListener lets a run that reaches a terminal status release the
// source-event claim it bound and settle a required `reviewed` check a review run
// left waiting for a verdict. Without it a cancelled review run suppressed every
// later delivery for its subject and the head's required check stayed
// in_progress for ever (issue #1768).
func WireRunTerminalListener(r *agents.Repository, d *SourceEventDispatcher) {
	if r != nil && d != nil {
		r.AddRunTerminalListener(d.OnRunTerminal)
	}
}

// WireSourceReviewGates installs the server-owned review aggregation service.
func WireSourceReviewGates(d *SourceEventDispatcher, g *ReviewGateService) {
	if d != nil && g != nil {
		d.SetReviewGateService(g)
	}
}

// WireWorkIssueClaimer gives the two fresh-dispatch paths the live GitHub issue
// claim: the trigger service (a board move into a lane the work rule picks up)
// and the reconciler (a ready item whose event dispatch was interrupted).
// Without it an issue a run owns can stay free on GitHub for the life of the
// work whenever the run did not start at ingest (issue #1729).
func WireWorkIssueClaimer(ts *agents.TriggerService, rc *agents.WorkReconciler, d *SourceEventDispatcher) {
	if ts != nil && d != nil {
		ts.SetWorkIssueClaimer(d)
	}
	if rc != nil && d != nil {
		rc.SetWorkIssueClaimer(d)
	}
}

// WireWorkInvocationResolver lets the board re-resolve a source trigger's
// invocation from its server-owned row instead of trusting graph properties.
// The worker pool needs it too: a requeued item re-resolves its budget and
// credential the way a fresh dispatch would, from the configuration in force now.
func WireWorkInvocationResolver(ts *agents.TriggerService, rc *agents.WorkReconciler, wa *agents.WorkActionService, pool *agents.WorkerPool, r *SourceTriggerInvocationResolver) {
	if ts != nil && r != nil {
		ts.SetWorkInvocationResolver(r)
	}
	if rc != nil && r != nil {
		rc.SetWorkInvocationResolver(r)
	}
	if wa != nil && r != nil {
		wa.SetWorkInvocationResolver(r)
	}
	if pool != nil && r != nil {
		pool.SetWorkInvocationResolver(r)
	}
}

// provideSourceWorkObjectStore binds the graph service to the narrow interface
// the source workflow dispatcher consumes.
func provideSourceWorkObjectStore(svc *graph.Service) SourceWorkObjectStore { return svc }

// WireReviewToolWorkObjectStore lets the review tool finalize a board lane from
// the submitted verdict and store the verdict itself as a fact on the
// pull-request object.
func WireReviewToolWorkObjectStore(h *ReviewToolHandler, svc *graph.Service) {
	if h != nil && svc != nil {
		h.SetWorkItemStatusWriter(svc)
		h.SetWorkItemFactWriter(svc)
	}
}

// WireReviewToolReviewGates lets a reviewer record its verdict in the
// server-owned review gate.
func WireReviewToolReviewGates(h *ReviewToolHandler, g *ReviewGateService) {
	if h != nil && g != nil {
		h.SetReviewGateService(g)
	}
}

// WireReviewToolAgentRuns lets the review tool identify the reviewer agent from
// the run context.
func WireReviewToolAgentRuns(h *ReviewToolHandler, r *agents.Repository) {
	if h != nil && r != nil {
		h.SetAgentRuns(r)
	}
}

// WireReviewToolReworker lets a CHANGES_REQUESTED verdict transition the linked
// issue to revision and enqueue its coding agent with the review feedback.
func WireReviewToolReworker(h *ReviewToolHandler, wa *agents.WorkActionService) {
	if h != nil && wa != nil {
		h.SetWorkItemReworker(wa)
	}
}

// WireSourceEventReworker lets a failing PR check suite transition the linked
// issue review→revision through the same rework path (and revision cap) as a
// reviewer requesting changes.
func WireSourceEventReworker(d *SourceEventDispatcher, wa *agents.WorkActionService) {
	if d != nil && wa != nil {
		d.SetWorkItemReworker(wa)
	}
}
