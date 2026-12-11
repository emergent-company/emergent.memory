package extraction

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/uptrace/bun"
	"go.uber.org/fx"

	domainagents "github.com/emergent-company/emergent.memory/domain/agents"
	"github.com/emergent-company/emergent.memory/domain/branches"
	"github.com/emergent-company/emergent.memory/domain/chunking"
	"github.com/emergent-company/emergent.memory/domain/documents"
	"github.com/emergent-company/emergent.memory/domain/graph"
	"github.com/emergent-company/emergent.memory/domain/mcp"
	"github.com/emergent-company/emergent.memory/domain/modelconfig"
	"github.com/emergent-company/emergent.memory/domain/notifications"
	"github.com/emergent-company/emergent.memory/domain/pipeline"
	"github.com/emergent-company/emergent.memory/domain/projects"
	"github.com/emergent-company/emergent.memory/domain/provider"
	"github.com/emergent-company/emergent.memory/domain/scheduler"
	"github.com/emergent-company/emergent.memory/internal/config"
	"github.com/emergent-company/emergent.memory/internal/storage"
	"github.com/emergent-company/emergent.memory/pkg/adk"
	"github.com/emergent-company/emergent.memory/pkg/auth"
	"github.com/emergent-company/emergent.memory/pkg/embeddings"
	"github.com/emergent-company/emergent.memory/pkg/governor"
	"github.com/emergent-company/emergent.memory/pkg/syshealth"
	"github.com/emergent-company/emergent.memory/pkg/whisper"
	"github.com/emergent-company/emergent.memory/pkg/xberg"
)

// ParsingJobCreatorAdapter adapts DocumentParsingJobsService to documents.ParsingJobCreator
type ParsingJobCreatorAdapter struct {
	svc *DocumentParsingJobsService
}

func (a *ParsingJobCreatorAdapter) CreateJob(ctx context.Context, opts documents.ParsingJobOptions) error {
	var orgID *string
	if opts.OrganizationID != "" {
		orgID = &opts.OrganizationID
	}
	var metadata map[string]interface{}
	if opts.AutoExtract {
		metadata = map[string]interface{}{"auto_extract": true}
	}
	_, err := a.svc.CreateJob(ctx, CreateJobOptions{
		OrganizationID: orgID,
		ProjectID:      opts.ProjectID,
		DocumentID:     &opts.DocumentID,
		SourceType:     opts.SourceType,
		SourceFilename: opts.SourceFilename,
		MimeType:       opts.MimeType,
		FileSizeBytes:  opts.FileSizeBytes,
		StorageKey:     opts.StorageKey,
		Metadata:       metadata,
	})
	return err
}

func provideParsingJobCreator(svc *DocumentParsingJobsService) documents.ParsingJobCreator {
	return &ParsingJobCreatorAdapter{svc: svc}
}

func provideExtractionJobCreator(svc *ObjectExtractionJobsService) documents.ExtractionJobCreator {
	return svc
}

// projectAutoExtractReaderAdapter adapts projects.Repository to
// documents.ProjectAutoExtractReader so the document upload/create handlers can
// default per-request autoExtract to the project setting.
type projectAutoExtractReaderAdapter struct {
	repo *projects.Repository
}

func (a *projectAutoExtractReaderAdapter) AutoExtractObjectsForProject(ctx context.Context, projectID string) (bool, error) {
	p, err := a.repo.GetByID(ctx, projectID, false)
	if err != nil {
		return false, err
	}
	if p == nil {
		return false, nil
	}
	return p.AutoExtractObjects, nil
}

func provideProjectAutoExtractReader(repo *projects.Repository) documents.ProjectAutoExtractReader {
	return &projectAutoExtractReaderAdapter{repo: repo}
}

// NewProjectAutoExtractReader exposes the project auto-extract adapter to
// callers outside this package (notably tests that need the real DB-backed
// reader without triggering an import cycle through package extraction).
func NewProjectAutoExtractReader(repo *projects.Repository) documents.ProjectAutoExtractReader {
	return provideProjectAutoExtractReader(repo)
}

// chunkingServiceAdapter adapts chunking.Service to documents.ChunkingService.
type chunkingServiceAdapter struct {
	svc *chunking.Service
}

func (a *chunkingServiceAdapter) RecreateChunks(ctx context.Context, projectID, documentID string) error {
	_, err := a.svc.RecreateChunks(ctx, projectID, documentID, false)
	return err
}

func provideChunkingService(svc *chunking.Service) documents.ChunkingService {
	return &chunkingServiceAdapter{svc: svc}
}

// embeddingEnqueuerAdapter adapts GraphEmbeddingJobsService to graph.EmbeddingEnqueuer.
type embeddingEnqueuerAdapter struct {
	svc *GraphEmbeddingJobsService
}

func (a *embeddingEnqueuerAdapter) EnqueueEmbedding(ctx context.Context, objectID string) error {
	_, err := a.svc.Enqueue(ctx, EnqueueOptions{ObjectID: objectID})
	return err
}

func (a *embeddingEnqueuerAdapter) EnqueueBatchEmbeddings(ctx context.Context, objectIDs []string) (int, error) {
	return a.svc.EnqueueBatch(ctx, objectIDs, 0)
}

func provideEmbeddingEnqueuer(svc *GraphEmbeddingJobsService) graph.EmbeddingEnqueuer {
	return &embeddingEnqueuerAdapter{svc: svc}
}

// NewEmbeddingEnqueuerAdapter wraps a GraphEmbeddingJobsService as a
// graph.EmbeddingEnqueuer. Used by test servers that build the graph service
// outside the fx container.
func NewEmbeddingEnqueuerAdapter(svc *GraphEmbeddingJobsService) graph.EmbeddingEnqueuer {
	return &embeddingEnqueuerAdapter{svc: svc}
}

// relEmbeddingEnqueuerAdapter adapts GraphRelationshipEmbeddingJobsService to graph.RelationshipEmbeddingEnqueuer.
type relEmbeddingEnqueuerAdapter struct {
	svc *GraphRelationshipEmbeddingJobsService
}

func (a *relEmbeddingEnqueuerAdapter) EnqueueRelationshipEmbedding(ctx context.Context, relationshipID string) error {
	_, err := a.svc.Enqueue(ctx, relationshipID)
	return err
}

func (a *relEmbeddingEnqueuerAdapter) EnqueueBatchRelationshipEmbeddings(ctx context.Context, relationshipIDs []string) (int, error) {
	return a.svc.EnqueueBatch(ctx, relationshipIDs)
}

func provideRelEmbeddingEnqueuer(svc *GraphRelationshipEmbeddingJobsService) graph.RelationshipEmbeddingEnqueuer {
	return &relEmbeddingEnqueuerAdapter{svc: svc}
}

// provideSysHealthMonitor creates system health monitor with fx. It reads DB
// pool utilization from the pgxpool directly (rather than the bun wrapper),
// because stdlib.OpenDBFromPool never sets MaxOpenConns and the bun-backed
// DB.Stats() would always report 0.
func provideSysHealthMonitor(pool *pgxpool.Pool, log *slog.Logger) syshealth.Monitor {
	cfg := syshealth.DefaultConfig()
	return syshealth.NewMonitor(cfg, pool, log)
}

// provideBackgroundPauser exposes the embedding control handler's PauseAll /
// ResumeAll as the governor's BackgroundPauser. The handler already pauses and
// resumes the object, relationship, and sweep embedding workers.
func provideBackgroundPauser(handler *EmbeddingControlHandler) governor.BackgroundPauser {
	return handler
}

// RegisterGovernorModeWatcherLifecycle starts a goroutine that pauses background
// embedding workers when the governor enters Shed and resumes them when it
// leaves Shed.
func RegisterGovernorModeWatcherLifecycle(lc fx.Lifecycle, gov *governor.Governor, pauser governor.BackgroundPauser, log *slog.Logger) {
	lc.Append(fx.Hook{
		OnStart: func(ctx context.Context) error {
			// Use context.Background() so the watcher is not bounded by fx's
			// 15-second startup timeout.
			go gov.RunModeWatcher(context.Background(), pauser, governorWatchInterval)
			return nil
		},
		OnStop: func(ctx context.Context) error {
			return nil
		},
	})
}

// RegisterSchemaParitySweepLifecycle runs the schema parity sweep once, shortly
// after startup.
//
// The sweep is log-only and deliberately cannot affect serving: OnStart starts
// it in a goroutine and returns immediately, so it is not bounded by fx's
// 15-second startup timeout and cannot fail startup. A divergence — the
// extraction view and the compiled view disagreeing for a project — is a
// read-path inconsistency to investigate, not a reason to refuse traffic. The
// assertion that refuses to serve on a broken tree is the startup type-tree
// reconciliation, which is a different check and stays as it is.
//
// The hook lives on the extraction module because that is where the provider
// and the comparison live, and because this is the "worker startup" the change
// names: it runs once per server process, before the HTTP server is listening,
// but off the startup path.
//
// The goroutine also recovers a panic that escapes the sweep for the same
// reason: a panic on any goroutine takes the whole process down, and this check
// must never be able to. A panic inside one project's check is recovered by the
// sweep's own worker instead, so it makes that project unverified and the rest
// of the sweep still runs; only a panic on the launching goroutine's own work
// (listing or aggregating) ends the sweep. Either way the panic is logged with
// SchemaParityAlertMarker rather than crashing a serving process.
func RegisterSchemaParitySweepLifecycle(lc fx.Lifecycle, db bun.IDB, log *slog.Logger) {
	// The sweep outlives OnStart, so its cancel is kept for OnStop: a server
	// shutting down must stop the sweep instead of letting it query a closed
	// pool. The mutex is belt-and-braces for the shared field; fx runs a hook's
	// OnStart to completion before its OnStop.
	var (
		mu     sync.Mutex
		cancel context.CancelFunc
	)
	lc.Append(fx.Hook{
		OnStart: func(ctx context.Context) error {
			sweepCtx, cancelSweep := context.WithTimeout(context.Background(), schemaParitySweepTimeout)
			mu.Lock()
			cancel = cancelSweep
			mu.Unlock()
			go func() {
				defer cancelSweep()
				// The contract is "log-only, cannot hurt the server", and a panic
				// in any goroutine takes the process down. Swallow one here and
				// log it with the same alert marker, so a bug in the check is
				// reported like a divergence instead of crashing a serving
				// process. This is the last line of defence for work on this
				// goroutine; the per-project workers recover their own panics.
				// The sweep ends; it is not retried.
				defer func() {
					if recovered := recover(); recovered != nil {
						if log != nil {
							log.Error("schema parity sweep panicked; sweep ended",
								slog.String("alert", SchemaParityAlertMarker),
								slog.Any("panic", recovered))
						}
					}
				}()
				RunSchemaParitySweep(sweepCtx, db, log)
			}()
			return nil
		},
		OnStop: func(ctx context.Context) error {
			mu.Lock()
			cancelSweep := cancel
			mu.Unlock()
			if cancelSweep != nil {
				cancelSweep()
			}
			return nil
		},
	})
}

// governorWatchInterval is how often the watcher polls the governor's mode.
const governorWatchInterval = 5 * time.Second

// RegisterSysHealthMonitorLifecycle registers the monitor with fx lifecycle
func RegisterSysHealthMonitorLifecycle(lc fx.Lifecycle, monitor syshealth.Monitor) {
	lc.Append(fx.Hook{
		OnStart: func(ctx context.Context) error {
			return monitor.Start()
		},
		OnStop: func(ctx context.Context) error {
			return monitor.Stop()
		},
	})
}

// Module provides extraction functionality including job queues and workers
var Module = fx.Module("extraction",
	fx.Provide(
		NewExtractionConfig,
		provideSysHealthMonitor,
		provideGraphEmbeddingJobsService,
		provideGraphEmbeddingWorker,
		provideGraphRelationshipEmbeddingJobsService,
		provideGraphRelationshipEmbeddingWorker,
		provideChunkEmbeddingJobsService,
		provideChunkEmbeddingWorker,
		provideDocumentParsingJobsService,
		provideDocumentParsingWorker,
		provideObjectExtractionJobsService,
		NewRunRecorder,
		NewRememberExtractionJobFinder,
		NewRememberEmbeddingJobFinder,
		provideMemorySchemaProvider,
		provideCachedEmbeddingService,
		provideObjectExtractionWorker,
		provideAdminHandler,
		provideEmbeddingControlHandler,
		NewProjectEmbeddingHandler,
		provideParsingJobCreator,
		provideExtractionJobCreator,
		provideProjectAutoExtractReader,
		provideChunkingService,
		provideEmbeddingEnqueuer,
		provideRelEmbeddingEnqueuer,
		provideEmbeddingSweepWorker,
		provideBranchSweepWorker,
		provideBackgroundPauser,
		// Expose DomainClassifierHandler for chat handler to pre-classify documents.
		NewMCPDomainClassifierHandler,
		// Expose cross-domain tool adapters to mcp.Service via fx (no setter injection).
		provideEmbeddingControlHandlerForMCP,
		provideProjectBudgetUnparkerForProjects,
		provideSchemaIndexForMCP,
		provideReextractionQueuerForMCP,
		provideDocumentSignalsReaderForMCP,
	),
	fx.Invoke(
		RegisterSysHealthMonitorLifecycle,
		RegisterAdminRoutes,
		RegisterEmbeddingControlRoutes,
		RegisterProjectEmbeddingRoutes,
		RegisterGraphEmbeddingWorkerLifecycle,
		RegisterGraphRelationshipEmbeddingWorkerLifecycle,
		RegisterChunkEmbeddingWorkerLifecycle,
		RegisterDocumentParsingWorkerLifecycle,
		RegisterObjectExtractionWorkerLifecycle,
		RegisterEmbeddingSweepWorkerLifecycle,
		attachSweepImageStore,
		RegisterBranchSweepWorkerLifecycle,
		RegisterGovernorModeWatcherLifecycle,
		RegisterSchemaParitySweepLifecycle,
		wireConflictReconciler,
		wireMergeJudge,
	),
)

// provideProjectBudgetUnparkerForProjects exposes the chunk embedding worker as
// projects.IngestionBudgetUnparker, so a budget cap raised or cleared through the
// project update path makes budget-parked ingestion jobs runnable immediately
// instead of after their park backoff or the worker's cached verdict (issue
// #724). The wiring lives here because projects cannot import extraction —
// extraction imports projects — and projects takes the hook as an optional fx
// param, so a caller that builds the projects service alone simply gets nil.
func provideProjectBudgetUnparkerForProjects(worker *ChunkEmbeddingWorker) projects.IngestionBudgetUnparker {
	return worker
}

// provideEmbeddingControlHandlerForMCP exposes the embedding control handler as
// mcp.EmbeddingControlHandler so MCP tools can pause/resume/inspect embedding workers.
func provideEmbeddingControlHandlerForMCP(handler *EmbeddingControlHandler) mcp.EmbeddingControlHandler {
	return handler
}

// provideSchemaIndexForMCP exposes the schema index adapter as mcp.SchemaIndexHandler.
func provideSchemaIndexForMCP(schemaProvider *MemorySchemaProvider) mcp.SchemaIndexHandler {
	return NewSchemaIndexMCPAdapter(schemaProvider)
}

// provideReextractionQueuerForMCP exposes the reextraction queuer as mcp.ReextractionQueuer.
func provideReextractionQueuerForMCP(objJobsSvc *ObjectExtractionJobsService) mcp.ReextractionQueuer {
	return NewReextractionQueuerMCPAdapter(objJobsSvc)
}

// provideDocumentSignalsReaderForMCP exposes documents.Service as mcp.DocumentSignalsReader.
func provideDocumentSignalsReaderForMCP(docService *documents.Service) mcp.DocumentSignalsReader {
	return docService
}

// wireConflictReconciler injects the agents-backed conflict reconciler into the
// graph service so the "reconcile" merge strategy can COMBINE residual
// conflicting property values. extraction imports graph (graph never imports
// extraction), so there is no cycle; fx resolves *graph.Service as part of the
// same application. Missing dependencies leave the graph reconciler nil, which
// makes "reconcile" fall back to deterministic newest-wins.
func wireConflictReconciler(graphSvc *graph.Service, modelFactory *adk.ModelFactory, modelCfg *modelconfig.Service, log *slog.Logger) {
	if graphSvc == nil || modelFactory == nil || modelCfg == nil {
		return
	}
	graphSvc.SetConflictReconciler(NewConflictReconciler(modelFactory, modelCfg, log))
}

// wireMergeJudge injects the optional decision-model judge into the graph
// service, so a merge can ask "same entity?" about a cosine-similar pair
// instead of always parking it for a human. It reuses the same generative
// model and resolver as the conflict reconciler. Missing dependencies leave
// the judge nil, which keeps the existing review behaviour.
//
// The same wiring supplies the project-policy source. Graph reads the judge
// settings from that source and clamps every merge request to it, so a caller
// that can set the wire DTO cannot enable judging on a project whose policy
// leaves it off, lower the confidence floor, or raise the billed-call cap.
func wireMergeJudge(graphSvc *graph.Service, modelFactory *adk.ModelFactory, modelCfg *modelconfig.Service, projectsRepo *projects.Repository, log *slog.Logger) {
	if graphSvc == nil || modelFactory == nil || modelCfg == nil {
		return
	}
	graphSvc.
		WithMergeJudge(NewMergeJudge(modelFactory, modelCfg, log)).
		WithMergeJudgePolicySource(&mergeJudgePolicyAdapter{projects: projectsRepo})
}

// mergeJudgePolicyAdapter reads the judge knobs from the project's stored
// knowledge-pipeline policy. It lives here because extraction may import both
// graph and projects; graph cannot import the pipeline package itself.
type mergeJudgePolicyAdapter struct {
	projects *projects.Repository
}

func (a *mergeJudgePolicyAdapter) MergeJudgePolicy(ctx context.Context, projectID uuid.UUID) (graph.MergeJudgePolicy, error) {
	if a.projects == nil {
		return graph.MergeJudgePolicy{}, fmt.Errorf("projects repository is not configured")
	}
	project, err := a.projects.GetByID(ctx, projectID.String(), false)
	if err != nil {
		return graph.MergeJudgePolicy{}, err
	}
	if project == nil {
		return graph.MergeJudgePolicy{}, fmt.Errorf("project %s not found", projectID)
	}
	pol, err := pipeline.Resolve(project.PipelineMode, project.PipelinePolicy)
	if err != nil {
		return graph.MergeJudgePolicy{}, err
	}
	return graph.MergeJudgePolicy{
		Enabled:   pol.Merge.SameEntityJudge,
		Threshold: pol.Merge.JudgeThreshold,
		MaxPerRun: pol.Merge.JudgeMaxPerRun,
	}, nil
}

// NewMCPDomainClassifierHandler creates a DomainClassifierHandler for injection into
// other handlers (e.g. chat handler) — same constructor used by registerDomainToolsWithMCP.
func NewMCPDomainClassifierHandler(
	modelFactory *adk.ModelFactory,
	cachedEmbeds *CachedEmbeddingService,
	schemaProvider *MemorySchemaProvider,
	docService *documents.Service,
	log *slog.Logger,
) mcp.DomainClassifierHandler {
	schemaProvider.WithEmbeddingService(cachedEmbeds)
	return NewDomainClassifierMCPAdapter(modelFactory, cachedEmbeds, schemaProvider, docService, log)
}

// provideCachedEmbeddingService creates a shared cached embedding service used by the
// object extraction worker, the graph/chunk embedding workers, and the MCP domain
// classifier for vector classification. A per-request model resolver keys the cache
// on the embedding model actually used for the call (project overrides included),
// so the cache never returns vectors generated by a different model. There is no
// static fallback model — an unresolved model bypasses the cache and the inner
// service reports that the project has no embedding model configured.
func provideCachedEmbeddingService(embeds *embeddings.Service, db bun.IDB, modelCfg *modelconfig.Service, log *slog.Logger) *CachedEmbeddingService {
	svc := NewCachedEmbeddingService(embeds, db, log)
	svc.WithModelResolver(func(ctx context.Context) string {
		projectIDStr := auth.ProjectIDFromContext(ctx)
		if projectIDStr == "" {
			return ""
		}
		projectID, err := uuid.Parse(projectIDStr)
		if err != nil {
			return ""
		}
		model, _, err := modelCfg.ResolveEmbeddingModel(ctx, projectID)
		if err != nil {
			return ""
		}
		return model
	})
	return svc
}

// provideAdminHandler creates the extraction jobs admin handler. The 409
// no_generative_model contract is enforced by the shared jobs service's
// job-creation chokepoint (issue #1555). Trace preview (spans + estimated cost)
// is wired only when tracing is enabled and a provider repo is available;
// otherwise the handler degrades to no enrichment.
func provideAdminHandler(jobsService *ObjectExtractionJobsService, parsingJobs *DocumentParsingJobsService, cfg *config.Config, providerRepo *provider.Repository) *AdminHandler {
	tempoURL := ""
	if cfg.Otel.Enabled() {
		tempoURL = cfg.Otel.InternalTempoQueryURL()
	}
	// Left as a nil interface (not a typed-nil adapter) when no provider repo is
	// wired, so enrichTrace's nil check actually fires instead of dereferencing
	// a nil repository.
	var pricing modelPricing
	if providerRepo != nil {
		pricing = &extractionPricingAdapter{repo: providerRepo}
	}
	return NewAdminHandler(jobsService, parsingJobs, tempoURL, pricing)
}

// extractionPricingAdapter wraps *provider.Repository to satisfy the modelPricing
// interface without importing the provider package from admin_handler.go.
type extractionPricingAdapter struct {
	repo *provider.Repository
}

func (a *extractionPricingAdapter) LookupModelPricing(ctx context.Context, model string) (textIn, out float64, found bool) {
	p, err := a.repo.GetPricingByModel(ctx, model)
	if err != nil || p == nil {
		return 0, 0, false
	}
	return p.TextInputPrice, p.OutputPrice, true
}

// ExtractionConfig contains configuration for all extraction services
type ExtractionConfig struct {
	GraphEmbedding   *GraphEmbeddingConfig
	ChunkEmbedding   *ChunkEmbeddingConfig
	DocumentParsing  *DocumentParsingConfig
	ObjectExtraction *ObjectExtractionConfig
	EmbeddingSweep   *EmbeddingSweepConfig
	BranchSweep      *BranchSweepConfig
}

// NewExtractionConfig creates extraction configuration from app config
func NewExtractionConfig(cfg *config.Config) *ExtractionConfig {
	objCfg := DefaultObjectExtractionConfig()
	objCfg.SkipStagingBranch = cfg.ExtractionSkipStagingBranch

	// Override embedding worker concurrency/batch/adaptive-scaling from env-driven
	// app config. GraphRelationshipEmbeddingJobsService reuses GraphEmbeddingConfig,
	// so the graph override applies to relationship embedding as well.
	graphCfg := DefaultGraphEmbeddingConfig()
	graphCfg.WorkerConcurrency = cfg.EmbeddingQueue.GraphConcurrency
	graphCfg.WorkerBatchSize = cfg.EmbeddingQueue.GraphBatchSize
	graphCfg.EmbeddingRequestBatchSize = cfg.EmbeddingQueue.GraphRequestBatchSize
	graphCfg.EnableAdaptiveScaling = cfg.EmbeddingQueue.AdaptiveScaling

	chunkCfg := DefaultChunkEmbeddingConfig()
	chunkCfg.WorkerConcurrency = cfg.EmbeddingQueue.ChunkConcurrency
	chunkCfg.WorkerBatchSize = cfg.EmbeddingQueue.ChunkBatchSize
	chunkCfg.EnableAdaptiveScaling = cfg.EmbeddingQueue.AdaptiveScaling

	return &ExtractionConfig{
		GraphEmbedding:   graphCfg,
		ChunkEmbedding:   chunkCfg,
		DocumentParsing:  DefaultDocumentParsingConfig(),
		ObjectExtraction: objCfg,
		EmbeddingSweep:   DefaultEmbeddingSweepConfig(),
		BranchSweep:      DefaultBranchSweepConfig(),
	}
}

// provideGraphEmbeddingJobsService creates graph embedding jobs service with fx
func provideGraphEmbeddingJobsService(db bun.IDB, log *slog.Logger, cfg *ExtractionConfig) *GraphEmbeddingJobsService {
	return NewGraphEmbeddingJobsService(db, log, cfg.GraphEmbedding)
}

// provideGraphEmbeddingWorker creates graph embedding worker with fx
func provideGraphEmbeddingWorker(
	jobs *GraphEmbeddingJobsService,
	cachedEmbeds *CachedEmbeddingService,
	db bun.IDB,
	cfg *ExtractionConfig,
	log *slog.Logger,
	monitor syshealth.Monitor,
	usageSvc *provider.UsageService,
	appCfg *config.Config,
) *GraphEmbeddingWorker {
	scaler := syshealth.NewConcurrencyScaler(
		monitor,
		"graph_embedding",
		cfg.GraphEmbedding.EnableAdaptiveScaling,
		cfg.GraphEmbedding.MinConcurrency,
		cfg.GraphEmbedding.MaxConcurrency,
	)
	return NewGraphEmbeddingWorker(jobs, cachedEmbeds, db, cfg.GraphEmbedding, log, scaler, usageSvc, usageSvc, appCfg.AgentSafeguards.BudgetEnforcementEnabled)
}

// RegisterGraphEmbeddingWorkerLifecycle registers the worker with fx lifecycle.
func RegisterGraphEmbeddingWorkerLifecycle(lc fx.Lifecycle, worker *GraphEmbeddingWorker) {
	RegisterWorkerLifecycle(lc, worker)
}

// provideChunkEmbeddingJobsService creates chunk embedding jobs service with fx
func provideChunkEmbeddingJobsService(db bun.IDB, log *slog.Logger, cfg *ExtractionConfig) *ChunkEmbeddingJobsService {
	return NewChunkEmbeddingJobsService(db, log, cfg.ChunkEmbedding)
}

// provideChunkEmbeddingWorker creates chunk embedding worker with fx
func provideChunkEmbeddingWorker(
	jobs *ChunkEmbeddingJobsService,
	cachedEmbeds *CachedEmbeddingService,
	db bun.IDB,
	cfg *ExtractionConfig,
	log *slog.Logger,
	monitor syshealth.Monitor,
	usageSvc *provider.UsageService,
	appCfg *config.Config,
) *ChunkEmbeddingWorker {
	scaler := syshealth.NewConcurrencyScaler(
		monitor,
		"chunk_embedding",
		cfg.ChunkEmbedding.EnableAdaptiveScaling,
		cfg.ChunkEmbedding.MinConcurrency,
		cfg.ChunkEmbedding.MaxConcurrency,
	)
	return NewChunkEmbeddingWorker(jobs, cachedEmbeds, db, cfg.ChunkEmbedding, log, scaler, usageSvc, usageSvc, appCfg.AgentSafeguards.BudgetEnforcementEnabled)
}

// RegisterChunkEmbeddingWorkerLifecycle registers the chunk embedding worker with fx lifecycle.
func RegisterChunkEmbeddingWorkerLifecycle(lc fx.Lifecycle, worker *ChunkEmbeddingWorker) {
	RegisterWorkerLifecycle(lc, worker)
}

// provideDocumentParsingJobsService creates document parsing jobs service with fx
func provideDocumentParsingJobsService(db bun.IDB, log *slog.Logger, cfg *ExtractionConfig) *DocumentParsingJobsService {
	return NewDocumentParsingJobsService(db, log, cfg.DocumentParsing)
}

// provideObjectExtractionJobsService creates object extraction jobs service with fx.
// The modelconfig service supplies the generative-model gate at the job-creation
// chokepoint: CreateJob rejects (ErrNoGenerativeModel) when the project has no
// resolvable generative model, covering admin API, MCP queue-reextraction and
// document auto-extract paths (issue #1555). The scheduler's stale-job task
// supplies the "stuck" threshold the retry guard shares with the sweep, so a
// live run is never requeued out from under its worker.
func provideObjectExtractionJobsService(
	db bun.IDB,
	log *slog.Logger,
	cfg *ExtractionConfig,
	modelCfg *modelconfig.Service,
	staleTask *scheduler.StaleJobCleanupTask,
	graphSvc *graph.Service,
	schemaProvider *MemorySchemaProvider,
) *ObjectExtractionJobsService {
	return NewObjectExtractionJobsService(db, log, cfg.ObjectExtraction).
		WithGenerativeModelResolver(modelCfg).
		WithStaleMinutesResolver(staleTask.GetStaleMinutes).
		// The quarantine accept action (#1587) writes through the graph service
		// so the payload is validated against the type's effective schema and a
		// version row is recorded, and reads the same effective schema the
		// extraction allowlist used to decide whether the proposed type is now
		// installed.
		WithQuarantineAccept(graphSvc, schemaProvider)
}

// provideMemorySchemaProvider creates template pack schema provider with fx
func provideMemorySchemaProvider(db bun.IDB, log *slog.Logger) *MemorySchemaProvider {
	return NewMemorySchemaProvider(db, log)
}

// provideObjectExtractionWorker creates object extraction worker with fx
func provideObjectExtractionWorker(
	jobs *ObjectExtractionJobsService,
	graphService *graph.Service,
	branchService *branches.Service,
	docService *documents.Service,
	projectsRepo *projects.Repository,
	schemaProvider *MemorySchemaProvider,
	modelFactory *adk.ModelFactory,
	embeds *embeddings.Service,
	cachedEmbeds *CachedEmbeddingService,
	cfg *ExtractionConfig,
	log *slog.Logger,
	monitor syshealth.Monitor,
	limitResolver adk.ModelLimitResolver,
	notificationsSvc *notifications.Service,
	runRecorder *RunRecorder,
	agentsRepo *domainagents.Repository,
	agentExecutor *domainagents.AgentExecutor,
) *ObjectExtractionWorker {
	workerConfig := &ObjectExtractionWorkerConfig{
		PollInterval:      time.Duration(cfg.ObjectExtraction.WorkerIntervalMs) * time.Millisecond,
		Concurrency:       cfg.ObjectExtraction.WorkerConcurrency,
		OrphanThreshold:   0.3,
		MaxRetries:        uint(cfg.ObjectExtraction.DefaultMaxRetries),
		SkipStagingBranch: cfg.ObjectExtraction.SkipStagingBranch,
	}
	scaler := syshealth.NewConcurrencyScaler(
		monitor,
		"object_extraction",
		cfg.ObjectExtraction.EnableAdaptiveScaling,
		cfg.ObjectExtraction.MinConcurrency,
		cfg.ObjectExtraction.MaxConcurrency,
	)
	// Wire shared cached embedding service into schema provider (for vector classification).
	schemaProvider.WithEmbeddingService(cachedEmbeds)
	return NewObjectExtractionWorker(jobs, graphService, branchService, docService, projectsRepo, schemaProvider, modelFactory, embeds, workerConfig, log, scaler).
		WithLimitResolver(limitResolver).
		WithNotifications(notificationsSvc).
		WithRunRecorder(runRecorder).
		WithAgentExtraction(agentsRepo, agentExecutor)
}

// RegisterObjectExtractionWorkerLifecycle registers the object extraction worker with fx lifecycle
func RegisterObjectExtractionWorkerLifecycle(lc fx.Lifecycle, worker *ObjectExtractionWorker) {
	lc.Append(fx.Hook{
		OnStart: func(ctx context.Context) error {
			// Use context.Background() for long-running worker - the fx lifecycle context
			// has a 15-second timeout which would cause all worker operations to fail.
			// The worker has its own stop mechanism via stopCh.
			worker.Start(context.Background())
			return nil
		},
		OnStop: func(ctx context.Context) error {
			worker.Stop()
			return nil
		},
	})
}

// provideDocumentParsingWorker creates document parsing worker with fx
func provideDocumentParsingWorker(
	jobs *DocumentParsingJobsService,
	documentsRepo *documents.Repository,
	projectsRepo *projects.Repository,
	chunkingService *chunking.Service,
	xbergClient *xberg.Client,
	whisperClient *whisper.Client,
	registry *provider.Registry,
	storageService *storage.Service,
	cfg *ExtractionConfig,
	log *slog.Logger,
	monitor syshealth.Monitor,
	extractionJobsSvc *ObjectExtractionJobsService,
	notificationsSvc *notifications.Service,
	imagesSvc *documents.ImageService,
) *DocumentParsingWorker {
	workerConfig := &DocumentParsingWorkerConfig{
		Interval:    time.Duration(cfg.DocumentParsing.WorkerIntervalMs) * time.Millisecond,
		BatchSize:   cfg.DocumentParsing.WorkerBatchSize,
		Concurrency: cfg.DocumentParsing.WorkerConcurrency,
	}
	scaler := syshealth.NewConcurrencyScaler(
		monitor,
		"document_parsing",
		cfg.DocumentParsing.EnableAdaptiveScaling,
		cfg.DocumentParsing.MinConcurrency,
		cfg.DocumentParsing.MaxConcurrency,
	)
	// Opt-in vendor speech-to-text (ASR_PROVIDER). Nil (the default) keeps the
	// in-house Whisper client as the audio transcription path.
	vendorASRTranscriber := vendorTranscriberFromEnv(registry, log)
	return NewDocumentParsingWorker(jobs, documentsRepo, projectsRepo, chunkingService, xbergClient, whisperClient, vendorASRTranscriber, storageService, workerConfig, log, scaler, extractionJobsSvc).
		WithNotifications(notificationsSvc).
		WithImageService(imagesSvc)
}

// RegisterDocumentParsingWorkerLifecycle registers the document parsing worker with fx lifecycle
func RegisterDocumentParsingWorkerLifecycle(lc fx.Lifecycle, worker *DocumentParsingWorker) {
	lc.Append(fx.Hook{
		OnStart: func(ctx context.Context) error {
			go worker.Start()
			return nil
		},
		OnStop: func(ctx context.Context) error {
			worker.Stop()
			return nil
		},
	})
}

// provideEmbeddingSweepWorker creates the embedding sweep worker with fx
func provideEmbeddingSweepWorker(
	jobs *GraphEmbeddingJobsService,
	embeds *embeddings.Service,
	db bun.IDB,
	cfg *ExtractionConfig,
	log *slog.Logger,
	usageSvc *provider.UsageService,
	appCfg *config.Config,
	gov *governor.Governor,
) *EmbeddingSweepWorker {
	return NewEmbeddingSweepWorker(jobs, embeds, db, cfg.EmbeddingSweep, log, usageSvc, usageSvc, appCfg.AgentSafeguards.BudgetEnforcementEnabled).WithGovernor(gov)
}

// attachSweepImageStore gives the embedding sweep worker the object store the
// image leg reads from. The dependency is optional (fx.In with optional:"true")
// so hosts that wire no storage — including module tests — still build, with the
// image leg inert.
func attachSweepImageStore(worker *EmbeddingSweepWorker, p sweepImageStoreParams) {
	if p.Store != nil {
		worker.WithImageSource(p.Store)
	}
}

// sweepImageStoreParams makes the object store optional for the sweep worker.
type sweepImageStoreParams struct {
	fx.In

	Store *storage.Service `optional:"true"`
}

// RegisterEmbeddingSweepWorkerLifecycle registers the sweep worker with fx lifecycle.
func RegisterEmbeddingSweepWorkerLifecycle(lc fx.Lifecycle, worker *EmbeddingSweepWorker) {
	RegisterWorkerLifecycle(lc, worker)
}

// provideBranchSweepWorker creates the extraction-branch retention sweep worker.
// The notifications service is attached so a reaped branch resolves its
// review-ready rows in the same transaction, rather than leaving them to demand
// action for a branch nobody can review.
func provideBranchSweepWorker(db bun.IDB, log *slog.Logger, cfg *ExtractionConfig, notif *notifications.Service) *BranchSweepWorker {
	w := NewBranchSweepWorker(db, log, cfg.BranchSweep)
	w.notifications = notif
	return w
}

// RegisterBranchSweepWorkerLifecycle registers the branch sweep worker with fx.
func RegisterBranchSweepWorkerLifecycle(lc fx.Lifecycle, worker *BranchSweepWorker) {
	RegisterWorkerLifecycle(lc, worker)
}

// provideGraphRelationshipEmbeddingJobsService creates the relationship embedding jobs service.
func provideGraphRelationshipEmbeddingJobsService(db bun.IDB, log *slog.Logger, cfg *ExtractionConfig) *GraphRelationshipEmbeddingJobsService {
	return NewGraphRelationshipEmbeddingJobsService(db, log, cfg.GraphEmbedding)
}

// provideGraphRelationshipEmbeddingWorker creates the relationship embedding worker.
func provideGraphRelationshipEmbeddingWorker(
	jobs *GraphRelationshipEmbeddingJobsService,
	embeds *embeddings.Service,
	db bun.IDB,
	cfg *ExtractionConfig,
	monitor syshealth.Monitor,
	log *slog.Logger,
	usageSvc *provider.UsageService,
	appCfg *config.Config,
) *GraphRelationshipEmbeddingWorker {
	return NewGraphRelationshipEmbeddingWorker(jobs, embeds, db, cfg.GraphEmbedding, monitor, log, usageSvc, usageSvc, appCfg.AgentSafeguards.BudgetEnforcementEnabled)
}

// RegisterGraphRelationshipEmbeddingWorkerLifecycle registers the relationship embedding worker with fx lifecycle.
func RegisterGraphRelationshipEmbeddingWorkerLifecycle(lc fx.Lifecycle, worker *GraphRelationshipEmbeddingWorker) {
	RegisterWorkerLifecycle(lc, worker)
}

// provideEmbeddingControlHandler creates the embedding control handler.
func provideEmbeddingControlHandler(
	objectWorker *GraphEmbeddingWorker,
	relWorker *GraphRelationshipEmbeddingWorker,
	sweepWorker *EmbeddingSweepWorker,
	staleTask *scheduler.StaleJobCleanupTask,
	objectJobsSvc *GraphEmbeddingJobsService,
	relJobsSvc *GraphRelationshipEmbeddingJobsService,
	chunkJobsSvc *ChunkEmbeddingJobsService,
) *EmbeddingControlHandler {
	return NewEmbeddingControlHandler(objectWorker, relWorker, sweepWorker, staleTask, objectJobsSvc, relJobsSvc, chunkJobsSvc)
}
