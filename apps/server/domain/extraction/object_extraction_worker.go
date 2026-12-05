// Package extraction provides object extraction job processing.
package extraction

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"

	domainagents "github.com/emergent-company/emergent.memory/domain/agents"
	"github.com/emergent-company/emergent.memory/domain/branches"
	"github.com/emergent-company/emergent.memory/domain/catalog"
	"github.com/emergent-company/emergent.memory/domain/documents"
	"github.com/emergent-company/emergent.memory/domain/extraction/agents"
	"github.com/emergent-company/emergent.memory/domain/graph"
	"github.com/emergent-company/emergent.memory/domain/notifications"
	"github.com/emergent-company/emergent.memory/domain/pipeline"
	"github.com/emergent-company/emergent.memory/domain/projects"
	"github.com/emergent-company/emergent.memory/pkg/adk"
	"github.com/emergent-company/emergent.memory/pkg/auth"
	"github.com/emergent-company/emergent.memory/pkg/branchorigin"
	"github.com/emergent-company/emergent.memory/pkg/logger"
	"github.com/emergent-company/emergent.memory/pkg/runstatus"
	"github.com/emergent-company/emergent.memory/pkg/syshealth"
	"github.com/emergent-company/emergent.memory/pkg/textsplitter"
	"github.com/emergent-company/emergent.memory/pkg/tracing"
)

// ObjectExtractionWorkerConfig holds configuration for the extraction worker.
type ObjectExtractionWorkerConfig struct {
	// PollInterval is how often to check for new jobs. Default: 5 seconds.
	PollInterval time.Duration

	// Concurrency is the maximum number of jobs to process concurrently
	Concurrency int

	// OrphanThreshold is the max acceptable orphan rate (0.0-1.0). Default: 0.3.
	OrphanThreshold float64

	// MaxRetries is the max number of relationship extraction retries. Default: 3.
	MaxRetries uint

	// SkipStagingBranch disables per-job staging branches.
	// When true, extracted objects are written directly to the main graph.
	SkipStagingBranch bool
}

// DefaultObjectExtractionWorkerConfig returns default worker configuration.
func DefaultObjectExtractionWorkerConfig() *ObjectExtractionWorkerConfig {
	return &ObjectExtractionWorkerConfig{
		PollInterval:    5 * time.Second,
		Concurrency:     5,
		OrphanThreshold: 0.3,
		MaxRetries:      3,
	}
}

// PipelineInputModifier is an optional hook called just before each batch is
// passed to the extraction pipeline. It receives the input and returns a
// (possibly modified) copy. Used in tests to inject TypeHints or NegativeExamples
// without changing production code paths.
type PipelineInputModifier func(agents.ExtractionPipelineInput) agents.ExtractionPipelineInput

// SchemaProvider provides object and relationship schemas for extraction.
// This interface allows different implementations (e.g., from database, config, etc.).
type SchemaProvider interface {
	// GetProjectSchemas returns object and relationship schemas for a project.
	GetProjectSchemas(ctx context.Context, projectID string) (*ExtractionSchemas, error)
	// GetInstalledSchemaSummaries returns lightweight schema-pack summaries for domain classification.
	// Implementations may return nil without error if classification is not supported.
	GetInstalledSchemaSummaries(ctx context.Context, projectID string) ([]InstalledSchemaSummary, error)
}

// ExtractionSchemas holds the schemas needed for extraction.
type ExtractionSchemas struct {
	ObjectSchemas       map[string]agents.ObjectSchema
	RelationshipSchemas map[string]agents.RelationshipSchema
	// SkippedTypes names the object types loadSchemas removed because their
	// installed schema sets skipExtraction, sorted so output is deterministic.
	// The skip itself is intended; recording the names is what makes a run that
	// omitted whole types distinguishable from one that found nothing (#233).
	SkippedTypes []string
}

// previousRunFinder looks up the most recent comparable completed run for a
// job. *ObjectExtractionJobsService implements it; tests use a fake so the
// variance warning path is verifiable without a database.
type previousRunFinder interface {
	PreviousCompletedRunForDocument(ctx context.Context, job *ObjectExtractionJob) (*RunCountSnapshot, error)
}

// objectWriteStore is the graph write surface persistResults needs. *graph.Service
// implements it; tests inject a fake so the identity-resolution wiring through
// persistence can be pinned without a database (#1123).
type objectWriteStore interface {
	Create(ctx context.Context, projectID uuid.UUID, req *graph.CreateGraphObjectRequest, actorID *uuid.UUID) (*graph.GraphObjectResponse, error)
	CreateOrUpdate(ctx context.Context, projectID uuid.UUID, req *graph.CreateGraphObjectRequest, actorID *uuid.UUID) (*graph.GraphObjectResponse, bool, error)
	CreateRelationship(ctx context.Context, projectID uuid.UUID, req *graph.CreateGraphRelationshipRequest, actorID *uuid.UUID) (*graph.GraphRelationshipResponse, error)
}

// ObjectExtractionWorker processes object extraction jobs.
type ObjectExtractionWorker struct {
	jobsService           *ObjectExtractionJobsService
	previousRuns          previousRunFinder
	graphService          *graph.Service
	graphWriter           objectWriteStore // graphService, or a test fake for persistResults
	branchService         *branches.Service
	docService            *documents.Service
	projectsRepo          *projects.Repository
	schemaProvider        SchemaProvider
	modelFactory          *adk.ModelFactory
	classifier            *DocumentClassifier
	limitResolver         adk.ModelLimitResolver // optional; nil → no truncation
	pipelineInputModifier PipelineInputModifier  // optional; nil → no modification
	notificationsSvc      projectNotifier        // optional; nil → no review-ready/lifecycle notifications
	runRecorder           *RunRecorder           // optional; nil → extraction transcripts are not recorded
	agentsRepo            extractionAgentStore   // optional; nil → agent-run extraction unavailable
	agentRunner           extractionAgentRunner  // optional; nil → agent-run extraction unavailable
	config                *ObjectExtractionWorkerConfig
	log                   *slog.Logger
	scaler                *syshealth.ConcurrencyScaler

	stopCh chan struct{}
	wg     sync.WaitGroup
}

// NewObjectExtractionWorker creates a new extraction worker.
func NewObjectExtractionWorker(
	jobsService *ObjectExtractionJobsService,
	graphService *graph.Service,
	branchService *branches.Service,
	docService *documents.Service,
	projectsRepo *projects.Repository,
	schemaProvider SchemaProvider,
	modelFactory *adk.ModelFactory,
	embeddingService EmbeddingService,
	config *ObjectExtractionWorkerConfig,
	log *slog.Logger,
	scaler *syshealth.ConcurrencyScaler,
) *ObjectExtractionWorker {
	if config == nil {
		config = DefaultObjectExtractionWorkerConfig()
	}
	return &ObjectExtractionWorker{
		jobsService:    jobsService,
		previousRuns:   jobsService,
		graphService:   graphService,
		graphWriter:    graphService,
		branchService:  branchService,
		docService:     docService,
		projectsRepo:   projectsRepo,
		schemaProvider: schemaProvider,
		modelFactory:   modelFactory,
		classifier:     NewDocumentClassifier(modelFactory, embeddingService, log),
		config:         config,
		log:            log.With(logger.Scope("object-extraction-worker")),
		scaler:         scaler,
		stopCh:         make(chan struct{}),
	}
}

// extractionAgentRunner is the executor subset agent-run extraction needs.
// *domainagents.AgentExecutor satisfies it; tests inject a fake.
type extractionAgentRunner interface {
	Execute(ctx context.Context, req domainagents.ExecuteRequest) (*domainagents.ExecuteResult, error)
}

// extractionAgentStore is the repository subset agent-run extraction reads: the
// project setting that selects the definition, the definition itself, and the
// runtime agent row a run needs. Implemented by *domainagents.Repository.
type extractionAgentStore interface {
	GetProjectSetting(ctx context.Context, projectID, category, key string) (*domainagents.ProjectSetting, error)
	FindDefinitionByID(ctx context.Context, id string, projectID *string) (*domainagents.AgentDefinition, error)
	FindByID(ctx context.Context, id string, projectID *string) (*domainagents.Agent, error)
}

// WithAgentExtraction wires the agent definition repository and executor used
// when a project selects a custom agent for extraction. Nil (the default) keeps
// every job on the built-in pipeline.
func (w *ObjectExtractionWorker) WithAgentExtraction(repo extractionAgentStore, runner extractionAgentRunner) *ObjectExtractionWorker {
	w.agentsRepo = repo
	w.agentRunner = runner
	return w
}

// WithLimitResolver sets an optional ModelLimitResolver on the worker.
// When set, document text is truncated to the model's max_input_tokens before
// being sent to the extraction pipeline.
func (w *ObjectExtractionWorker) WithLimitResolver(r adk.ModelLimitResolver) *ObjectExtractionWorker {
	w.limitResolver = r
	return w
}

// SetPipelineInputModifier sets an optional hook that mutates ExtractionPipelineInput
// just before each batch is processed. Intended for testing only — allows injecting
// TypeHints, NegativeExamples, or other fields without wiring the full classifier.
func (w *ObjectExtractionWorker) SetPipelineInputModifier(m PipelineInputModifier) {
	w.pipelineInputModifier = m
}

// WithNotifications sets the notifications service used to emit review-ready
// alerts after extraction completes. Nil (the default) disables notifications,
// so callers that never wire it — including tests — are unaffected.
func (w *ObjectExtractionWorker) WithNotifications(svc *notifications.Service) *ObjectExtractionWorker {
	// Assign only a real service: storing a typed nil in the interface field
	// would make the `== nil` guard below pass and then panic on use.
	if svc == nil {
		w.notificationsSvc = nil
		return w
	}
	w.notificationsSvc = svc
	return w
}

// WithRunRecorder sets the recorder that persists each job's pipeline transcript
// as an agent run, so an extraction is debuggable as a chat session (the chat
// workspace opens the run and renders its messages). Nil (the default) disables
// recording, which every test and any host without the agents surface can do
// without behaviour change beyond the missing transcript.
func (w *ObjectExtractionWorker) WithRunRecorder(r *RunRecorder) *ObjectExtractionWorker {
	w.runRecorder = r
	return w
}

// WithPreviousRunFinder overrides the lookup the run-variance check uses. The
// worker defaults to its jobs service; tests inject a fake so the warning path
// is verifiable without a database.
func (w *ObjectExtractionWorker) WithPreviousRunFinder(f previousRunFinder) *ObjectExtractionWorker {
	w.previousRuns = f
	return w
}

// applyRunVariance compares this run's object count with the most recent
// completed run over the same document and schema configuration and, when the
// deviation is strong, records a warning on the run (summary jsonb + transcript
// message), on the job result (debug_info) and in the structured log. It never
// fails the extraction: a missing comparison is not a job error.
func (w *ObjectExtractionWorker) applyRunVariance(ctx context.Context, job *ObjectExtractionJob, runID string, result *ObjectExtractionResults) *RunVarianceWarning {
	if w == nil || job == nil || result == nil || w.previousRuns == nil {
		return nil
	}
	previous, err := w.previousRuns.PreviousCompletedRunForDocument(ctx, job)
	if err != nil {
		w.log.Warn("could not compare this extraction run with the previous one",
			slog.String("job_id", job.ID),
			logger.Error(err))
		return nil
	}
	warning := planRunVariance(previous, result.ObjectsCreated)
	if warning == nil {
		return nil
	}
	result.VarianceWarning = warning
	if result.DebugInfo == nil {
		result.DebugInfo = JSON{}
	}
	result.DebugInfo["variance_warning"] = map[string]any{
		"previous_job_id":   warning.PreviousJobID,
		"previous_objects":  warning.PreviousObjects,
		"objects":           warning.Objects,
		"ratio":             warning.Ratio,
		"direction":         warning.Direction,
		"message":           warning.Message,
		"threshold_factor":  runVarianceRatioFactor,
		"min_objects_floor": runVarianceMinObjects,
	}
	w.log.Warn("extraction run object count deviates strongly from the previous run over the same document",
		slog.String("job_id", job.ID),
		slog.String("document_id", stringValue(job.DocumentID)),
		slog.Int("objects", warning.Objects),
		slog.Int("previous_objects", warning.PreviousObjects),
		slog.String("previous_job_id", warning.PreviousJobID),
		slog.Float64("ratio", warning.Ratio),
		slog.String("direction", warning.Direction))
	if runID != "" && w.runRecorder != nil {
		if err := w.runRecorder.RecordVariance(ctx, runID, warning); err != nil {
			w.log.Warn("failed to record run variance warning",
				slog.String("run_id", runID),
				logger.Error(err))
		}
	}
	return warning
}

// applyRunOutcomeWarning makes the things an ordinary "Completed" run would
// otherwise hide visible: object types removed by skipExtraction and runs that
// produced no objects at all (#233). It always names skipped types on the
// result (debug_info), warns when nothing was written, records the transcript
// message and appends the structured log line. It rides the same fields and
// notification helpers as the variance warning and never fails the extraction.
func (w *ObjectExtractionWorker) applyRunOutcomeWarning(ctx context.Context, job *ObjectExtractionJob, runID string, result *ObjectExtractionResults, skippedTypes []string) *RunOutcomeWarning {
	if w == nil || result == nil {
		return nil
	}
	if result.DebugInfo == nil {
		result.DebugInfo = JSON{}
	}
	if len(skippedTypes) > 0 {
		sorted := append([]string(nil), skippedTypes...)
		sort.Strings(sorted)
		result.SkippedTypes = sorted
		result.DebugInfo["skipped_types"] = sorted
	}
	// ObjectsCreated counts new rows; ObjectsMerged counts updates to existing
	// ones. A re-run that only merges still produced the requested objects, so
	// both count towards "the run produced something".
	produced := result.ObjectsCreated + result.ObjectsMerged
	warning := planRunOutcomeWarning(result.SkippedTypes, produced)
	if warning == nil {
		return nil
	}
	result.OutcomeWarning = warning
	result.DebugInfo["outcome_warning"] = map[string]any{
		"kind":          warning.Kind,
		"skipped_types": warning.SkippedTypes,
		"objects":       warning.Objects,
		"severity":      warning.Severity,
		"message":       warning.Message,
	}
	level := slog.LevelInfo
	if warning.Severity == "warning" {
		level = slog.LevelWarn
	}
	w.log.Log(ctx, level, "extraction run outcome is not a bare Completed",
		slog.String("job_id", job.ID),
		slog.String("document_id", stringValue(job.DocumentID)),
		slog.String("kind", warning.Kind),
		slog.Int("objects", warning.Objects),
		slog.Int("objects_created", result.ObjectsCreated),
		slog.Int("objects_merged", result.ObjectsMerged),
		slog.String("message", warning.Message))
	if runID != "" && w.runRecorder != nil {
		if err := w.runRecorder.RecordOutcomeWarning(ctx, runID, warning); err != nil {
			w.log.Warn("failed to record extraction outcome warning",
				slog.String("run_id", runID),
				logger.Error(err))
		}
	}
	return warning
}

// stringValue dereferences an optional string for logging, returning "" when it
// is nil.
func stringValue(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// startExtractionRun opens the job's transcript run and records the header
// message. Failures degrade to "no transcript": the job itself is unaffected.
func (w *ObjectExtractionWorker) startExtractionRun(ctx context.Context, job *ObjectExtractionJob) (string, string) {
	if w.runRecorder == nil {
		return "", ""
	}
	runID, err := w.runRecorder.StartRun(ctx, job)
	if err != nil {
		w.log.Warn("failed to open extraction transcript run, continuing without it",
			slog.String("job_id", job.ID),
			logger.Error(err))
		return "", ""
	}
	docID := "manual input"
	if job.DocumentID != nil && *job.DocumentID != "" {
		docID = "document " + *job.DocumentID
	}
	header := fmt.Sprintf("Extraction of %s · job `%s`", docID, job.ID)
	return runID, header
}

// finishExtractionRun closes the transcript run with the job's terminal status
// and, on failure, appends the error as a final message so an opened transcript
// explains itself. Uses a non-cancelled context: the worker's context may be
// dying at shutdown and the terminal status still has to be written.
func (w *ObjectExtractionWorker) finishExtractionRun(ctx context.Context, runID, errMessage string) {
	if w.runRecorder == nil || runID == "" {
		return
	}
	status := string(runstatus.Success)
	if errMessage != "" {
		status = string(runstatus.Error)
	}
	if err := w.runRecorder.FinishRun(ctx, runID, status, errMessage); err != nil {
		w.log.Warn("failed to close extraction transcript run",
			slog.String("run_id", runID),
			logger.Error(err))
	}
}

// Start begins processing jobs in the background.
func (w *ObjectExtractionWorker) Start(ctx context.Context) {
	w.wg.Add(1)
	go w.run(ctx)
	w.log.Info("object extraction worker started",
		slog.Duration("poll_interval", w.config.PollInterval))
}

// Stop gracefully stops the worker.
func (w *ObjectExtractionWorker) Stop() {
	close(w.stopCh)
	w.wg.Wait()
	w.log.Info("object extraction worker stopped")
}

// run is the main worker loop.
func (w *ObjectExtractionWorker) run(ctx context.Context) {
	defer w.wg.Done()

	ticker := time.NewTicker(w.config.PollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-w.stopCh:
			return
		case <-ticker.C:
			// Just fetch jobs and launch goroutines up to concurrency
			jobs, err := w.jobsService.DequeueBatch(ctx, w.config.Concurrency)
			if err != nil {
				w.log.Error("error dequeuing jobs", logger.Error(err))
				continue
			}
			if len(jobs) == 0 {
				continue
			}

			w.log.Info("processing extraction jobs", slog.Int("count", len(jobs)))

			concurrency := w.config.Concurrency
			if w.scaler != nil {
				concurrency = w.scaler.GetConcurrency(w.config.Concurrency)
			}
			if concurrency <= 0 {
				concurrency = 5
			}
			sem := make(chan struct{}, concurrency)
			var batchWg sync.WaitGroup

			for _, job := range jobs {
				sem <- struct{}{}
				batchWg.Add(1)
				go func(j *ObjectExtractionJob) {
					defer batchWg.Done()
					defer func() { <-sem }()
					if err := w.processSingleJob(ctx, j); err != nil {
						w.log.Error("job failed",
							slog.String("job_id", j.ID),
							logger.Error(err))
					}
				}(job)
			}
			batchWg.Wait()
		}
	}
}

// processSingleJob processes a single job after it's dequeued
// ProcessJobSync processes a single extraction job synchronously.
// Used by tests to run extraction in-process without the background poll loop.
func (w *ObjectExtractionWorker) ProcessJobSync(ctx context.Context, job *ObjectExtractionJob) (*ObjectExtractionResults, error) {
	return w.processJob(ctx, job)
}

func (w *ObjectExtractionWorker) processSingleJob(ctx context.Context, job *ObjectExtractionJob) error {
	docID := ""
	if job.DocumentID != nil {
		docID = *job.DocumentID
	}
	ctx, span := tracing.Start(ctx, "extraction.object_extraction",
		attribute.String("memory.job.id", job.ID),
		attribute.String("memory.project.id", job.ProjectID),
		attribute.String("memory.document.id", docID),
	)
	defer span.End()

	// Persist the trace id so the admin job-detail endpoint can fetch the span
	// tree from Tempo. With tracing disabled the span context is invalid and the
	// write is a no-op (NULL). Failure here must never fail the job.
	if sc := span.SpanContext(); sc.IsValid() && sc.TraceID().IsValid() {
		traceID := sc.TraceID().String()
		if err := w.jobsService.SetTraceID(ctx, job.ID, traceID); err != nil {
			w.log.Warn("failed to persist trace id on extraction job",
				slog.String("job_id", job.ID),
				logger.Error(err))
		} else if job.TraceID == nil {
			job.TraceID = &traceID
		}
	}

	// Inject project ID into context so the credential resolver can look up
	// per-project LLM provider configuration (e.g. Vertex AI credentials).
	if job.ProjectID != "" {
		ctx = auth.ContextWithProjectID(ctx, job.ProjectID)
		// Also inject org ID so usage tracking can record cost against the correct org.
		if orgID, err := w.jobsService.GetProjectOrgID(ctx, job.ProjectID); err == nil && orgID != "" {
			ctx = auth.ContextWithOrgID(ctx, orgID)
		}
	}

	w.log.Info("processing extraction job",
		slog.String("job_id", job.ID),
		slog.String("project_id", job.ProjectID),
		slog.String("job_type", string(job.JobType)))

	// Process the job
	result, err := w.processJob(ctx, job)
	if err != nil {
		w.log.Error("job failed",
			slog.String("job_id", job.ID),
			logger.Error(err))

		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())

		details := JSON{"error_type": "processing_error"}
		if w.modelFactory != nil {
			if name := w.modelFactory.ModelName(); name != "" {
				details["model"] = name
			}
		}
		if batchErr, ok := errors.AsType[*extractionBatchError](err); ok {
			details["batch"] = batchErr.Batch
			details["total_batches"] = batchErr.Total
		}
		if job.TraceID != nil {
			details["trace_id"] = *job.TraceID
		}

		deadLettered, markErr := w.jobsService.MarkFailed(ctx, job.ID, err.Error(), details)
		if markErr != nil {
			return markErr
		}
		// Only the final failure is announced: a retry is an internal detail and
		// announcing each attempt would notify the same people up to
		// max_retries times for one run.
		if deadLettered {
			w.emitProcessingFailedNotification(ctx, job, err)
		}
		return nil
	}

	span.SetAttributes(
		attribute.Int("memory.extraction.entity_count", result.ObjectsCreated),
		attribute.Int("memory.extraction.relationship_count", result.RelationshipsCreated),
	)
	span.SetStatus(codes.Ok, "")

	// Mark completed
	return w.jobsService.MarkCompleted(ctx, job.ID, *result)
}

// extractionBatchError carries the failing batch position so the job's
// error_details can explain where extraction stopped.
type extractionBatchError struct {
	Batch int
	Total int
	Err   error
}

func (e *extractionBatchError) Error() string {
	return fmt.Sprintf("run pipeline (batch %d/%d): %v", e.Batch, e.Total, e.Err)
}

func (e *extractionBatchError) Unwrap() error { return e.Err }

// extractionPolicy is the extraction behaviour a run applies, resolved once
// from the project's pipeline policy before the batch loop. Every batch of a
// chunked document and the run's result therefore describe the same policy
// (extraction-settings: "resolved once per run"), so a policy edited while a
// job is in flight applies to the next run instead of splitting one run's
// batches across two policies.
type extractionPolicy struct {
	// StrictTypes is extract.strict_types: only the effective schema's types
	// may be persisted.
	StrictTypes bool
	// UnknownTypeFallback is the resolved three-way policy (quarantine | thing |
	// drop) for an object whose type is outside the effective schema.
	UnknownTypeFallback string
}

// defaultExtractionPolicy is the behaviour when the project's policy cannot be
// read: strict typing on and unknown types quarantined, which was the only
// behaviour before the policy existed.
func defaultExtractionPolicy() extractionPolicy {
	return extractionPolicy{
		StrictTypes:         true,
		UnknownTypeFallback: pipeline.UnknownTypeQuarantine,
	}
}

// resolveExtractionPolicy reads the project's policy and resolves the fields
// persistence applies. It must be called once per run, before the batch loop:
// persistResults no longer reads the project, so no batch can see a policy a
// sibling batch did not.
func (w *ObjectExtractionWorker) resolveExtractionPolicy(ctx context.Context, projectID string) extractionPolicy {
	resolvedPolicy := defaultExtractionPolicy()
	if w.projectsRepo == nil {
		return resolvedPolicy
	}
	project, err := w.projectsRepo.GetByID(ctx, projectID, false)
	if err != nil || project == nil {
		return resolvedPolicy
	}
	pol, err := pipeline.Resolve(project.PipelineMode, project.PipelinePolicy)
	if err != nil {
		return resolvedPolicy
	}
	resolvedPolicy.StrictTypes = pol.Extract.StrictTypes
	// The resolved fallback, not the legacy flag directly: an unset fallback
	// resolves through apply.quarantine_unknown_types, so this is the same
	// answer for every policy stored before extract.unknown_type_fallback
	// existed.
	resolvedPolicy.UnknownTypeFallback = pol.Extract.ResolveUnknownTypeFallback(pol.Apply)
	return resolvedPolicy
}

// processJob processes a single extraction job.
func (w *ObjectExtractionWorker) processJob(ctx context.Context, job *ObjectExtractionJob) (result *ObjectExtractionResults, err error) {
	// Resolve the project's extraction agent before opening the transcript run:
	// agent-run mode gets a real agent run from the executor, so the synthetic
	// pipeline transcript (and its run) must not be created for it.
	selection := w.selectedExtractionAgent(ctx, job)

	// Open the job's transcript run first, so even a job that fails while loading
	// its document leaves a run with a failure message rather than nothing.
	runID, transcriptHeader := "", ""
	if selection == nil {
		runID, transcriptHeader = w.startExtractionRun(ctx, job)
	}
	if runID != "" {
		defer func() {
			finishCtx := context.WithoutCancel(ctx)
			errMessage := ""
			if err != nil {
				errMessage = err.Error()
				// A high step keeps the reason last even when the message shares a
				// timestamp with the last recorded stage (the timeline sorts by
				// time, then step).
				if recErr := w.runRecorder.RecordMessage(finishCtx, runID, RunMessage{
					Role:      "assistant",
					Step:      failureMessageStep,
					Text:      err.Error(),
					Stage:     extractionRunAgentName,
					StageKind: stageKindError,
				}); recErr != nil {
					w.log.Warn("failed to record extraction failure message",
						slog.String("run_id", runID),
						logger.Error(recErr))
				}
			}
			w.finishExtractionRun(finishCtx, runID, errMessage)
		}()
	}

	// Load document text
	documentText, err := w.loadDocumentText(ctx, job)
	if err != nil {
		return nil, fmt.Errorf("load document text: %w", err)
	}

	if documentText == "" {
		return nil, fmt.Errorf("no document text to extract from")
	}

	// Split into extraction-sized batches that fit the model context window.
	// Each batch is a semantically-split window (paragraph → sentence → word
	// boundaries) large enough for good relationship detection (~4000 tokens)
	// with 20% overlap to capture entities that span chunk boundaries.
	batches := w.splitIntoExtractionBatches(ctx, documentText)

	// Load schemas
	schemas, err := w.loadSchemas(ctx, job)
	if err != nil {
		return nil, fmt.Errorf("load schemas: %w", err)
	}

	// Classify document domain for schema-guided extraction.
	var classificationResult ClassificationResult
	if w.classifier != nil && w.schemaProvider != nil {
		summaries, sumErr := w.schemaProvider.GetInstalledSchemaSummaries(ctx, job.ProjectID)
		if sumErr != nil {
			w.log.Warn("failed to load schema summaries for classification, continuing without domain guidance",
				logger.Error(sumErr))
		} else if len(summaries) == 0 {
			// No schemas installed — do NOT write domain_name here; leave it NULL so
			// finalize-discovery (or a future classify-document call after schemas are installed)
			// can set the correct value without racing.
			w.log.Info("no schemas installed, skipping domain classification write")
		} else {
			cr, classErr := w.classifier.Classify(ctx, batches[0], summaries)
			if classErr != nil {
				w.log.Warn("document classification failed, continuing without domain guidance",
					logger.Error(classErr))
			} else {
				classificationResult = cr
				// Write domain fields back to document asynchronously (best-effort).
				// Only write when we have a real schema match (DomainName != "").
				// Do NOT write "new_domain" placeholder — leave domain_name NULL so
				// finalize-discovery owns that transition and there is no race condition.
				if job.DocumentID != nil && w.docService != nil {
					if cr.DomainName != "" {
						w.log.Info("document classified",
							slog.String("domain", cr.DomainName),
							slog.Float64("confidence", float64(cr.Confidence)),
						)
						go w.writeDomainClassification(ctx, *job.DocumentID, cr)
					} else {
						w.log.Info("document classified as new domain (no schema match), skipping domain_name write")
					}
				}
			}
		}
	}

	// Create a staging branch so extracted objects are isolated from the main
	// graph until a reviewer explicitly merges them.
	var stagingBranchID *uuid.UUID
	if w.branchService != nil && !w.config.SkipStagingBranch {
		branch, err := w.branchService.Create(ctx,
			extractionBranchRequest(job, w.stagingBranchName(job), w.stagingBranchLabel(ctx, job)))
		if err != nil {
			// Non-fatal: fall back to writing on main graph rather than blocking extraction.
			w.log.Warn("failed to create staging branch, writing to main graph",
				slog.String("job_id", job.ID),
				logger.Error(err))
		} else {
			id, parseErr := uuid.Parse(branch.ID)
			if parseErr == nil {
				stagingBranchID = &id
				// Persist branch reference on the job immediately so it's visible
				// even if a crash occurs mid-extraction.
				if updateErr := w.jobsService.UpdateStagingBranchID(ctx, job.ID, branch.ID); updateErr != nil {
					w.log.Warn("failed to record staging_branch_id on job",
						slog.String("job_id", job.ID),
						logger.Error(updateErr))
				}
			}
		}
	}

	// Resolve the source document's version once per job (not per batch) so the
	// provenance stamp is consistent across all batches of this job.
	documentVersion := w.resolveDocumentVersion(ctx, job)

	// Identity resolution: pass the project's existing entities (main graph, of
	// the installed schema's types) so the model reuses them across documents
	// instead of minting name variants the (project,type,name) dedup cannot
	// merge.
	var existingEntities []agents.ExistingEntityContext
	if pid, err := uuid.Parse(job.ProjectID); err == nil {
		existingEntities = w.existingEntitiesForTypes(ctx, pid, sortedObjectSchemaNames(schemas.ObjectSchemas))
	}

	var totalResult *ObjectExtractionResults
	if selection != nil {
		// A project-selected agent runs the job as a real agent run, writing into
		// the same staging branch with the same provenance the pipeline uses.
		totalResult, err = w.runAgentExtraction(ctx, job, selection, stagingBranchID, schemas, batches, documentVersion)
		if err != nil {
			w.deleteStagingBranch(ctx, job, stagingBranchID)
			return nil, err
		}
	} else {
		var traceLogger agents.TraceLogger
		documentID := ""
		if job.DocumentID != nil {
			documentID = *job.DocumentID
		}
		if tl, err := agents.NewExtractionTraceLogger(agents.TraceLoggerConfig{
			JobID:      job.ID,
			DocumentID: documentID,
			ProjectID:  job.ProjectID,
		}); err != nil {
			w.log.Warn("failed to create trace logger, continuing without tracing",
				slog.String("error", err.Error()),
			)
			traceLogger = &agents.NullTraceLogger{}
		} else {
			traceLogger = tl
			defer tl.Close()
		}
		// Bridge the pipeline's stage callbacks to the job's run so the prompts and
		// model responses render as a chat transcript. The file logger above stays
		// the full-fidelity record; the transcript stores the prompt and answer
		// whole (only a runaway-output guard cuts one).
		if runID != "" {
			traceLogger = newRunTraceLogger(w.runRecorder, runID, traceLogger, transcriptHeader, w.log)
		}

		// Identity-resolution index: the graph-native context filled above is
		// keyed by canonical ID so persistence stores a re-mention under the
		// existing object's identity instead of relying on cosine similarity
		// alone (#1074). Trim it to what the prompt renders, so an id the model
		// was never shown is not honoured either (#1123).
		promptTypes := job.EnabledTypes
		if len(promptTypes) == 0 {
			promptTypes = sortedObjectSchemaNames(schemas.ObjectSchemas)
		}
		existingByIdentityID := indexExistingEntities(agents.TrimExistingEntitiesForPrompt(existingEntities, promptTypes))

		// Create extraction pipeline (shared across all batches).
		pipeline, err := agents.NewExtractionPipeline(agents.ExtractionPipelineConfig{
			ModelFactory:        w.modelFactory,
			ObjectSchemas:       schemas.ObjectSchemas,
			RelationshipSchemas: schemas.RelationshipSchemas,
			OrphanThreshold:     w.config.OrphanThreshold,
			MaxRetries:          w.config.MaxRetries,
			Logger:              w.log,
			TraceLogger:         traceLogger,
		})
		if err != nil {
			// Pipeline creation failed — delete the (empty) staging branch to avoid clutter.
			w.deleteStagingBranch(ctx, job, stagingBranchID)
			return nil, fmt.Errorf("create pipeline: %w", err)
		}

		// Resolve the extraction policy once for the whole run, before the batch
		// loop. persistResults applies this value for every batch, so a policy
		// edited while the job is in flight cannot make batch 1 and batch 2 of
		// the same document follow different rules (or report a value only one
		// of them used).
		runPolicy := w.resolveExtractionPolicy(ctx, job.ProjectID)

		// Run extraction over each batch, accumulating results.
		// persistResults upserts by (project_id, type, name) so duplicate entities
		// across overlapping batches are merged naturally.

		for i, batch := range batches {
			if len(batches) > 1 {
				w.log.Info("processing extraction batch",
					slog.Int("batch", i+1),
					slog.Int("total_batches", len(batches)),
					slog.Int("chars", len(batch)),
				)
			}

			pipelineInput := agents.ExtractionPipelineInput{
				DocumentText:        batch,
				ObjectSchemas:       schemas.ObjectSchemas,
				RelationshipSchemas: schemas.RelationshipSchemas,
				AllowedTypes:        job.EnabledTypes,
				ExistingEntities:    existingEntities,
				DomainGuidance:      classificationResult.DomainGuidance,
			}
			if w.pipelineInputModifier != nil {
				pipelineInput = w.pipelineInputModifier(pipelineInput)
			}
			pipelineOutput, err := pipeline.Run(ctx, pipelineInput)
			if err != nil {
				w.deleteStagingBranch(ctx, job, stagingBranchID)
				return nil, &extractionBatchError{Batch: i + 1, Total: len(batches), Err: err}
			}

			result, err := w.persistResults(ctx, job, pipelineOutput, stagingBranchID, documentVersion, existingByIdentityID, schemas, runPolicy)
			if err != nil {
				w.deleteStagingBranch(ctx, job, stagingBranchID)
				return nil, fmt.Errorf("persist results (batch %d/%d): %w", i+1, len(batches), err)
			}

			if totalResult == nil {
				totalResult = result
			} else {
				accumulateBatchResults(totalResult, result)
			}
		}
	}

	if totalResult == nil {
		totalResult = &ObjectExtractionResults{}
	}
	// The payload MarkCompleted persists is the run's, not the last batch's:
	// one post-loop step, two rewrites over disjoint keys (8.6; #1622/#1625).
	syncDebugInfoRunPayload(totalResult)

	// Auto-merge the staging branch into main when the project opts in.
	// Best-effort: failures are logged and the branch is left for manual review.
	mergedToMain := stagingBranchID == nil
	if stagingBranchID != nil && w.autoMergeEnabled(ctx, job.ProjectID) {
		mergedToMain = w.autoMergeExtractionBranch(ctx, job, *stagingBranchID)
	}

	// A re-extraction replaces what the same document previously produced. Once
	// its output is on main, find those earlier rows through recorded lineage and
	// supersede exactly the ones this job did not re-produce (#153). A manual
	// merge later runs the same rule at merge completion.
	if mergedToMain {
		w.supersedeStaleExtractionOutput(ctx, job, totalResult)
	}

	// A skipExtraction type and a run that produced nothing are both legitimate
	// outcomes, but presenting them as a bare "Completed" hides them (#233).
	// Name the skipped types and warn when the run wrote no objects.
	w.applyRunOutcomeWarning(ctx, job, runID, totalResult, schemas.SkippedTypes)

	// A model in the loop cannot promise the same count twice; the run can still
	// say when this result is wildly off the previous run over the same document
	// before a reviewer merges it (#240).
	w.applyRunVariance(ctx, job, runID, totalResult)

	w.maybeWarnPendingExtractionBacklog(ctx, job, stagingBranchID, totalResult)
	w.emitExtractionOutcome(ctx, job, stagingBranchID, totalResult)

	return totalResult, nil
}

// existingEntitiesMax caps how many existing entities are fetched as
// identity-resolution context. The prompt renders at most
// agents.ExistingEntityPromptMaxTotal of them, and the persistence index is
// trimmed to that same rendered set (#1123); the wider fetch keeps a usable
// candidate pool without letting a large graph bloat the prompt.
const existingEntitiesMax = 200

// sortedObjectSchemaNames returns the schema's object type names in a stable
// order, so the same schema produces the same prompt on every run.
func sortedObjectSchemaNames(schemas map[string]agents.ObjectSchema) []string {
	names := make([]string, 0, len(schemas))
	for name := range schemas {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// existingEntitiesForTypes fetches the project's existing objects on the main
// graph (for the given types) as identity-resolution context. The model sees
// the canonical id, name, type and description of each, so a later document
// reuses "Monica Geller" instead of minting "Monica" as a separate entity.
// Best-effort: a failure returns nil and extraction proceeds without the hint.
func (w *ObjectExtractionWorker) existingEntitiesForTypes(ctx context.Context, projectID uuid.UUID, types []string) []agents.ExistingEntityContext {
	if w.graphService == nil || len(types) == 0 {
		return nil
	}
	resp, err := w.graphService.List(ctx, graph.ListParams{
		ProjectID: projectID,
		Types:     types,
		Limit:     existingEntitiesMax,
		SkipTotal: true,
	})
	if err != nil {
		w.log.Warn("failed to load existing entities for identity resolution", logger.Error(err))
		return nil
	}
	out := make([]agents.ExistingEntityContext, 0, len(resp.Items))
	for _, obj := range resp.Items {
		name := ""
		if obj.Name != nil {
			name = *obj.Name
		} else if obj.Key != nil {
			name = *obj.Key
		}
		if name == "" {
			continue
		}
		// Key is the object's stored dedup identity. Persistence uses it so a
		// re-mention lands on the same identity even when the model repeats a
		// differently-spelled variant (#1074).
		key := ""
		if obj.Key != nil {
			key = *obj.Key
		}
		desc := ""
		if d, ok := obj.Properties["description"].(string); ok {
			desc = d
		}
		out = append(out, agents.ExistingEntityContext{
			ID:          obj.CanonicalID.String(),
			Name:        name,
			TypeName:    obj.Type,
			Key:         key,
			Description: desc,
		})
	}
	return out
}

// accumulateBatchResults folds one extraction batch's results into the run
// total. Every value MarkCompleted persists must be folded here: the item
// counts are sums, and the type lists are dedupe-unions. Taking them from the
// first batch alone under-reports any document the chunker splits into more
// than one batch (#1614).
//
// It must add ObjectsMerged: persistResults upserts by (project, type, name),
// so a later batch can merge what an earlier one created, and the zero-object
// warning judges "produced" on created+merged (#233).
func accumulateBatchResults(total, batch *ObjectExtractionResults) {
	total.ObjectsCreated += batch.ObjectsCreated
	total.ObjectsMerged += batch.ObjectsMerged
	total.RelationshipsCreated += batch.RelationshipsCreated
	total.TotalItems += batch.TotalItems
	total.ProcessedItems += batch.ProcessedItems
	total.SuccessfulItems += batch.SuccessfulItems
	total.FailedItems += batch.FailedItems
	total.CreatedObjectIDs = append(total.CreatedObjectIDs, batch.CreatedObjectIDs...)
	total.DroppedObjects += batch.DroppedObjects
	total.DroppedRelationships += batch.DroppedRelationships
	// Quarantined is a count of rows written, so it adds — and it has to be
	// folded rather than left at the first batch's value, because
	// syncDebugInfoRunTotals rebuilds the payload's `quarantined` key from it.
	total.Quarantined += batch.Quarantined
	total.SchemaViolations += batch.SchemaViolations
	// Proposed counts add: each batch is its own pipeline run over its own text,
	// so the same real-world edge proposed in two batches is two proposals and
	// its temp_ids are batch-local (#1622, folded from #1625).
	total.ProposedRelationships += batch.ProposedRelationships
	total.OrphanEntities += batch.OrphanEntities
	// Decode loss is summed per batch: each batch is its own decode of its own
	// text, so one repaired entity in two batches is two repaired entities. The
	// run-total payload is rebuilt from this field in syncDebugInfoRunTotals.
	total.DecodeLoss = total.DecodeLoss.Add(batch.DecodeLoss)
	// The type lists are dedupe-unions (dev #1616): a type found in several
	// overlapping batches is one type, in first-seen order.
	total.DroppedObjectTypes = unionUnique(total.DroppedObjectTypes, batch.DroppedObjectTypes)
	total.DiscoveredTypes = unionUnique(total.DiscoveredTypes, batch.DiscoveredTypes)
	// The fallback is a per-run constant (#1626 resolves the policy once in
	// processJob and threads it into persistResults), so this fold only carries
	// that one value onto the total; first-wins is kept as the fold's rule so a
	// total that already carries a value cannot be overwritten. Pinned by
	// TestAccumulateBatchResultsFirstResolvedFallbackWins.
	if total.ResolvedUnknownTypeFallback == "" {
		total.ResolvedUnknownTypeFallback = batch.ResolvedUnknownTypeFallback
	}
	// Counts add across batches — the same type proposed in two batches is two
	// rejected entities, unlike DroppedObjectTypes which dedupes names.
	for typeName, count := range batch.RejectedObjectTypeCounts {
		if total.RejectedObjectTypeCounts == nil {
			total.RejectedObjectTypeCounts = make(map[string]int, len(batch.RejectedObjectTypeCounts))
		}
		total.RejectedObjectTypeCounts[typeName] += count
	}
	// The payload rebuild is NOT done here: MarkCompleted persists total.DebugInfo
	// verbatim, and persistResults built that map for the batch it just persisted,
	// so a fold that stopped at the struct fields would store batch 1's numbers for
	// any chunked document. The run does it once after the loop, through both
	// syncDebugInfoRunTotals and syncDebugInfoProposedTotals (they touch disjoint
	// keys); rebuilding per fold would run the same rewrite N-1 times.
}

// syncDebugInfoRunTotals rebuilds the run-total keys of result.DebugInfo from the
// struct fields accumulateBatchResults folds, so the payload MarkCompleted
// persists is the whole run's and not the last batch's (8.6). persistResults
// builds a fresh DebugInfo per batch; only the struct survives the fold, and this
// function is one of the two rewrites the run applies once, after the loop.
//
// It is deliberately not a generic "fold every key" pass: a generic fold has to
// pick a rule per key, and a ratio does not add. Two other keys had exactly this
// shape — a proposed measurement left at batch 1's value for want of an
// accumulated counterpart: relationship_count (additive in intent, like
// entity_count) and orphan_rate (a ratio, so re-derived rather than summed). That
// was #1622, and it is fixed by #1625 (dae98abc1): ObjectExtractionResults now
// carries ProposedRelationships and OrphanEntities, accumulateBatchResults folds
// both, and syncDebugInfoProposedTotals rewrites relationship_count and
// orphan_rate from them — this function's sibling, over disjoint keys, run from
// the same post-loop point.
//
// What is left here is entity_count: a count of what the batch PROPOSED
// (len(output.Entities)) whose accumulated counterpart is TotalItems, which
// MarkCompleted writes from that same expression (dev #1616). So it is rebuilt
// below from TotalItems; leaving it at batch 1's value would put it in the same
// record as a folded total_items and disagree with it. The three post-loop keys
// therefore now agree: entity_count from TotalItems, relationship_count from
// ProposedRelationships, orphan_rate from OrphanEntities over TotalItems.
//
// The keys rebuilt below are exactly the ones whose debug value is the same
// variable the struct field is built from: sums (objects_created, objects_merged,
// dropped_objects, dropped_relationships, quarantined), entity_count from
// TotalItems, the deduped type names, and the two 8.6 keys — the counted
// rejections (sum per proposed type) and the run's resolved fallback (first-wins,
// see accumulateBatchResults).
func syncDebugInfoRunTotals(result *ObjectExtractionResults) {
	if result == nil || result.DebugInfo == nil {
		return
	}
	result.DebugInfo["objects_created"] = result.ObjectsCreated
	result.DebugInfo["objects_merged"] = result.ObjectsMerged
	// entity_count is what the batch proposed (len(output.Entities)) and TotalItems
	// is the column MarkCompleted writes from that same expression, so a payload
	// that kept batch 1's entity_count would contradict the folded total_items of
	// its own record. No reader distinguishes the two meanings: the only
	// `entity_count` field on the wire is ObjectExtractionLog's step column
	// (dto.go:193), which is not built from debug_info.
	result.DebugInfo["entity_count"] = result.TotalItems
	result.DebugInfo["dropped_objects"] = result.DroppedObjects
	result.DebugInfo["dropped_object_types"] = result.DroppedObjectTypes
	result.DebugInfo["dropped_relationships"] = result.DroppedRelationships
	result.DebugInfo["quarantined"] = result.Quarantined
	result.DebugInfo["unknown_type_fallback"] = result.ResolvedUnknownTypeFallback
	result.DebugInfo["rejected_object_type_counts"] = result.RejectedObjectTypeCounts
	// A constraint withheld from an entity is not a failed item: the entity is
	// written and only the offending property is missing (#1802). Report the
	// count separately so the supersede gate is not tripped by it.
	result.DebugInfo["schema_violations"] = result.SchemaViolations
	if !result.DecodeLoss.Empty() {
		result.DebugInfo["decode_loss"] = result.DecodeLoss
	}
}

// syncDebugInfoRunPayload applies the run's post-loop payload rewrites to the
// folded result. They are one step over disjoint keys: syncDebugInfoRunTotals
// rebuilds entity_count and its neighbours from the folded fields (8.6), and
// syncDebugInfoProposedTotals rewrites relationship_count and orphan_rate from
// the folded ProposedRelationships / OrphanEntities (#1622, fixed by #1625).
// Naming the pair is what let the tests pin that both run — each rewrite alone
// leaves a run-total key at the last batch's value.
func syncDebugInfoRunPayload(result *ObjectExtractionResults) {
	syncDebugInfoRunTotals(result)
	syncDebugInfoProposedTotals(result)
}

// syncDebugInfoProposedTotals rewrites the two payload keys that describe what
// the run proposed, from the totals accumulateBatchResults folds (#1622).
//
// persistResults builds DebugInfo for the batch it just persisted and
// MarkCompleted writes that map verbatim, so on a chunked document the payload
// would otherwise carry batch 1's proposed counts next to run-total neighbours
// (total_items, objects_created, ...). Neither key has a persisted column to be
// rebuilt from: relationship_count has no proposed-relationship counterpart
// (RelationshipsCreated counts rows written, not proposals), and orphan_rate is
// a ratio of the batch's own two counts, which neither adds nor averages. The
// fold carries ProposedRelationships and OrphanEntities for exactly this.
//
// A single-batch run's payload is already built from the same locals as its
// fields, so rewriting is a no-op there; like its neighbours, the rewrite skips
// a result that never had a payload.
func syncDebugInfoProposedTotals(result *ObjectExtractionResults) {
	if result == nil || result.DebugInfo == nil {
		return
	}
	result.DebugInfo["relationship_count"] = result.ProposedRelationships
	result.DebugInfo["orphan_rate"] = result.OrphanRate()
}

// unionUnique appends src's values that dst does not already hold, preserving
// first-seen order. The run-total type lists are unions rather than
// concatenations: a type found in several overlapping batches is one type.
func unionUnique[T comparable](dst, src []T) []T {
	if len(src) == 0 {
		return dst
	}
	seen := make(map[T]bool, len(dst)+len(src))
	for _, v := range dst {
		seen[v] = true
	}
	for _, v := range src {
		if !seen[v] {
			seen[v] = true
			dst = append(dst, v)
		}
	}
	return dst
}

// autoMergeEnabled reports whether the project has auto-merge enabled: the
// legacy per-project toggle, or a knowledge-pipeline running in auto mode (which
// implies auto-merge under its configured merge policy).
func (w *ObjectExtractionWorker) autoMergeEnabled(ctx context.Context, projectID string) bool {
	if w.projectsRepo == nil {
		return false
	}
	project, err := w.projectsRepo.GetByID(ctx, projectID, false)
	if err != nil {
		w.log.Warn("could not read project auto-merge setting", logger.Error(err))
		return false
	}
	if project == nil {
		return false
	}
	if project.AutoMergeExtractionBranches {
		return true
	}
	pol, err := pipeline.Resolve(project.PipelineMode, project.PipelinePolicy)
	if err != nil {
		return false
	}
	return pol.Mode == pipeline.ModeAuto
}

// autoMergePolicy resolves the branch-merge policy for extraction branches from
// the project's knowledge-pipeline policy. It falls back to "partial" when the
// policy is absent, unparseable or does not name a merge policy.
func (w *ObjectExtractionWorker) autoMergePolicy(ctx context.Context, projectID uuid.UUID) string {
	const fallback = "partial"
	if w.projectsRepo == nil {
		return fallback
	}
	project, err := w.projectsRepo.GetByID(ctx, projectID.String(), false)
	if err != nil || project == nil {
		return fallback
	}
	pol, err := pipeline.Resolve(project.PipelineMode, project.PipelinePolicy)
	if err != nil {
		return fallback
	}
	return resolveAutoMergePolicy(pol.Merge.Policy)
}

// resolveAutoMergePolicy maps a stored merge-policy enum to a value
// BranchMergeRequest accepts; anything unrecognised falls back to partial.
func resolveAutoMergePolicy(policy string) string {
	switch policy {
	case "partial", "enrich", "partial_newest", "newest", "reconcile":
		return policy
	default:
		return "partial"
	}
}

// resolveAutoMergeThreshold returns the pipeline's similarity cutoff for the
// auto-merge, or 0 when the policy leaves it unset (0 = the graph preset's
// default). It is a pure function so the mapping is testable without a database.
func resolveAutoMergeThreshold(threshold float32) float32 {
	if threshold > 0 && threshold <= 1 {
		return threshold
	}
	return 0
}

// autoMergeSimilarityThreshold resolves the project's pipeline similarity
// cutoff for the auto-merge. 0 means "use the graph preset default".
func (w *ObjectExtractionWorker) autoMergeSimilarityThreshold(ctx context.Context, projectID uuid.UUID) float32 {
	if w.projectsRepo == nil {
		return 0
	}
	project, err := w.projectsRepo.GetByID(ctx, projectID.String(), false)
	if err != nil || project == nil {
		return 0
	}
	pol, err := pipeline.Resolve(project.PipelineMode, project.PipelinePolicy)
	if err != nil {
		return 0
	}
	return resolveAutoMergeThreshold(pol.Merge.SimilarityThreshold)
}

// autoMergeJudgeSettings resolves the project's optional decision-model judge
// configuration for the auto-merge. The judge is off unless the project's
// knowledge-pipeline policy opts in. A zero threshold or cap means "use the
// graph default", matching the request contract.
func (w *ObjectExtractionWorker) autoMergeJudgeSettings(ctx context.Context, projectID uuid.UUID) (enabled bool, threshold float32, maxPerRun int) {
	if w.projectsRepo == nil {
		return false, 0, 0
	}
	project, err := w.projectsRepo.GetByID(ctx, projectID.String(), false)
	if err != nil || project == nil {
		return false, 0, 0
	}
	pol, err := pipeline.Resolve(project.PipelineMode, project.PipelinePolicy)
	if err != nil {
		return false, 0, 0
	}
	return pol.Merge.SameEntityJudge, pol.Merge.JudgeThreshold, pol.Merge.JudgeMaxPerRun
}

// autoMergeReconcileMaxPerRun resolves the project's per-run reconciler cap for
// the auto-merge. 0 means "use the graph preset default" (the graph merge reads
// a zero cap as the defaultReconcileMaxPerRun).
func (w *ObjectExtractionWorker) autoMergeReconcileMaxPerRun(ctx context.Context, projectID uuid.UUID) int {
	if w.projectsRepo == nil {
		return 0
	}
	project, err := w.projectsRepo.GetByID(ctx, projectID.String(), false)
	if err != nil || project == nil {
		return 0
	}
	pol, err := pipeline.Resolve(project.PipelineMode, project.PipelinePolicy)
	if err != nil {
		return 0
	}
	return pol.Merge.ReconcileMaxPerRun
}

// autoMergeExtractionBranch waits for the staging branch to be fully embedded,
// then performs a partial merge into the main graph: clean additions and
// fast-forwards are applied, while conflicting/similar objects are left on the
// branch for human review. It is best-effort — failures never block extraction.
func (w *ObjectExtractionWorker) autoMergeExtractionBranch(ctx context.Context, job *ObjectExtractionJob, branchID uuid.UUID) bool {
	projectID, err := uuid.Parse(job.ProjectID)
	if err != nil {
		w.log.Warn("auto-merge skipped: invalid project id",
			slog.String("job_id", job.ID), logger.Error(err))
		return false
	}

	if err := w.waitForEmbeddings(ctx, projectID, branchID); err != nil {
		w.log.Warn("auto-merge skipped: embeddings not settled",
			slog.String("job_id", job.ID),
			slog.String("branch_id", branchID.String()),
			logger.Error(err))
		return false
	}

	judgeEnabled, judgeThreshold, judgeMaxPerRun := w.autoMergeJudgeSettings(ctx, projectID)
	req := &graph.BranchMergeRequest{
		SourceBranchID:      branchID,
		Execute:             true,
		Policy:              w.autoMergePolicy(ctx, projectID),
		WaitForEmbeddings:   true,
		SimilarityThreshold: w.autoMergeSimilarityThreshold(ctx, projectID),
		ReconcileMaxPerRun:  w.autoMergeReconcileMaxPerRun(ctx, projectID),
		SameEntityJudge:     judgeEnabled,
		JudgeThreshold:      judgeThreshold,
		JudgeMaxPerRun:      judgeMaxPerRun,
	}
	result, err := w.graphService.MergeBranch(ctx, projectID, nil, req)
	if err != nil {
		w.log.Warn("auto-merge failed, branch left for manual merge",
			slog.String("job_id", job.ID),
			slog.String("branch_id", branchID.String()),
			logger.Error(err))
		return false
	}

	w.log.Info("extraction branch auto-merged",
		slog.String("job_id", job.ID),
		slog.String("branch_id", branchID.String()),
		slog.Int("added", result.AddedCount),
		slog.Int("fast_forward", result.FastForwardCount),
		slog.Int("conflicts", result.ConflictCount),
		slog.Int("similar", result.SimilarCount),
		slog.Int("judge_calls", result.JudgeCalls),
		slog.Int("judge_same_entity", result.JudgeSameEntityCount),
		slog.Int("judge_distinct", result.JudgeDistinctCount),
		slog.Int("left_for_review", result.LeftForReviewCount))

	// A partial merge that left objects for review did not fully replace the
	// document's previous output; superseding the unmatched rows would delete
	// the old content while its replacement is still awaiting a decision.
	if result.LeftForReviewCount > 0 {
		return false
	}
	return true
}

// supersedeStaleExtractionOutput is the supersede-by-lineage half of a
// re-extraction (#153). The rows this job produced are known from the lineage
// input extraction_job; the rows the document produced earlier are known from
// input document. Everything in the second set that the job did not re-produce
// is superseded; rows derived from a different document never name this input.
func (w *ObjectExtractionWorker) supersedeStaleExtractionOutput(ctx context.Context, job *ObjectExtractionJob, results *ObjectExtractionResults) {
	if job.DocumentID == nil {
		return
	}
	// Additive re-extraction (the schema-change backfill path) must never
	// supersede: its job is to find new entities of newly-installed types, not
	// to replace what a previous run produced. Superseding here is what turns
	// ordinary LLM variance into recall wobble.
	if additive, ok := job.SourceMetadata["additive"].(bool); ok && additive {
		return
	}
	// Only a complete run may supersede: a job that failed to persist some
	// entities, or produced nothing at all, has not replaced the document's
	// previous output. Deleting the old rows in that state would remove content
	// whose successor was never written.
	if results == nil || results.SuccessfulItems == 0 || results.FailedItems != 0 {
		return
	}
	projectID, err := uuid.Parse(job.ProjectID)
	if err != nil {
		w.log.Warn("stale-output supersede skipped: invalid project id",
			slog.String("job_id", job.ID), logger.Error(err))
		return
	}
	documentID, err := uuid.Parse(*job.DocumentID)
	if err != nil {
		w.log.Warn("stale-output supersede skipped: invalid document id",
			slog.String("job_id", job.ID), logger.Error(err))
		return
	}
	jobID, err := uuid.Parse(job.ID)
	if err != nil {
		w.log.Warn("stale-output supersede skipped: invalid job id",
			slog.String("job_id", job.ID), logger.Error(err))
		return
	}

	// The extraction worker writes as system, including the tombstone versions.
	ctx = auth.WithActor(ctx, graph.ActorSystem, nil)

	keep, err := w.graphService.CanonicalIDsDerivedFromInput(ctx, projectID, graph.LineageInputExtractionJob, jobID, nil)
	if err != nil {
		w.log.Warn("stale-output supersede skipped: read job lineage",
			slog.String("job_id", job.ID), logger.Error(err))
		return
	}
	// No row on main names this job, so its output did not land (still on a
	// staging branch, or nothing was created). Nothing is authoritative yet.
	if len(keep) == 0 {
		w.log.Info("stale-output supersede skipped: job output not on main",
			slog.String("job_id", job.ID))
		return
	}
	reason := "superseded by re-extraction of document " + documentID.String()
	n, err := w.graphService.SupersedeStaleDerivedVersions(ctx, projectID, graph.LineageInputDocument, documentID, nil, keep, job.EnabledTypes, reason)
	if err != nil {
		w.log.Warn("stale-output supersede failed",
			slog.String("job_id", job.ID),
			slog.String("document_id", documentID.String()),
			logger.Error(err))
		return
	}
	if n > 0 {
		w.log.Info("superseded stale rows derived from document",
			slog.String("job_id", job.ID),
			slog.String("document_id", documentID.String()),
			slog.Int("superseded", n))
	}
}

// maybeWarnPendingExtractionBacklog logs the project-level extraction backlog
// after a run that left objects on a staging branch. The per-run review-ready
// notification tells a member about one branch; the aggregate says how much of
// the project's graph is invisible to default reads, which is the signal that
// was missing when a production project stranded 29k objects across 556
// branches (#496). The review-ready notification already names the branch, so
// this is a log line for operators and the HTTP status surface, not a second
// notification.
func (w *ObjectExtractionWorker) maybeWarnPendingExtractionBacklog(ctx context.Context, job *ObjectExtractionJob, stagingBranchID *uuid.UUID, result *ObjectExtractionResults) {
	if stagingBranchID == nil || result == nil || w.graphService == nil || job == nil {
		return
	}
	if result.ObjectsCreated+result.ObjectsMerged == 0 {
		return
	}
	projectID, err := uuid.Parse(job.ProjectID)
	if err != nil {
		return
	}
	backlog, err := w.graphService.ExtractionBacklog(ctx, projectID)
	if err != nil {
		w.log.Debug("could not read extraction backlog",
			slog.String("job_id", job.ID),
			logger.Error(err))
		return
	}
	if backlog == nil || backlog.BranchCount == 0 {
		return
	}
	w.log.Warn("extraction output awaiting merge is invisible to default graph reads",
		slog.String("job_id", job.ID),
		slog.String("branch_id", stagingBranchID.String()),
		slog.Int("objects_created", result.ObjectsCreated),
		slog.Int("pending_branches", backlog.BranchCount),
		slog.Int("pending_objects", backlog.ObjectCount),
		slog.Int("pending_relationships", backlog.RelationshipCount),
		slog.Bool("main_graph_empty", backlog.Stranded),
	)
}

// waitForEmbeddings polls merge readiness until every object on the branch has
// an embedding (or a timeout elapses), so similarity classification has full
// coverage before the partial merge runs.
func (w *ObjectExtractionWorker) waitForEmbeddings(ctx context.Context, projectID, branchID uuid.UUID) error {
	const (
		timeout  = 2 * time.Minute
		interval = 5 * time.Second
	)
	deadline := time.Now().Add(timeout)
	for {
		_, pending, err := w.graphService.BranchMergeReadiness(ctx, projectID, branchID)
		if err != nil {
			return fmt.Errorf("readiness check: %w", err)
		}
		if pending == 0 {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out waiting for %d embeddings", pending)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(interval):
		}
	}
}

// truncateToInputLimit caps documentText to the model's max_input_tokens.
// Uses a 4 chars-per-token estimate and reserves 20% for system prompts and
// schema descriptions. If the limit is unknown (0) or the resolver is nil,
// the text is returned unchanged.
// splitIntoExtractionBatches splits documentText into context-window-sized
// batches ready to pass to the extraction pipeline.
//
// Algorithm:
//  1. Split text using extraction-tuned config (16K chars / 3.2K overlap) —
//     respects paragraph → sentence → word boundaries, never cuts mid-word.
//  2. Compute maxBatchChars from the model's input limit (80% of token budget
//     at 4 chars/token to leave headroom for system prompt + schemas).
//  3. Greedily pack consecutive extraction chunks (joined with "\n\n") into
//     batches until the next chunk would exceed maxBatchChars.
//
// If limitResolver is nil or returns 0, all chunks are packed into one batch
// (equivalent to the previous single-shot behaviour).
func (w *ObjectExtractionWorker) splitIntoExtractionBatches(ctx context.Context, text string) []string {
	// Step 1: split into extraction-sized semantic chunks.
	chunks := textsplitter.Split(text, textsplitter.ExtractionConfig())
	if len(chunks) == 0 {
		return []string{text}
	}

	// Step 2: determine per-batch character budget.
	const (
		charsPerToken  = 4
		promptOverhead = 0.20
	)
	maxBatchChars := 0
	if w.limitResolver != nil {
		inputLimit, err := w.limitResolver.GetInputLimit(ctx)
		if err != nil {
			w.log.Warn("could not resolve model input limit, using single batch", logger.Error(err))
		} else if inputLimit > 0 {
			maxBatchChars = int(float64(inputLimit) * (1 - promptOverhead) * charsPerToken)
		}
	}

	// Step 3: greedy packing.
	// If no limit known, one batch = all chunks.
	if maxBatchChars <= 0 {
		return []string{strings.Join(chunks, "\n\n")}
	}

	var batches []string
	var current strings.Builder
	for _, chunk := range chunks {
		// +2 for the "\n\n" separator we'd prepend
		needed := len(chunk)
		if current.Len() > 0 {
			needed += 2
		}
		if current.Len() > 0 && current.Len()+needed > maxBatchChars {
			batches = append(batches, current.String())
			current.Reset()
		}
		if current.Len() > 0 {
			current.WriteString("\n\n")
		}
		current.WriteString(chunk)
	}
	if current.Len() > 0 {
		batches = append(batches, current.String())
	}

	if len(batches) > 1 {
		w.log.Info("document split into extraction batches",
			slog.Int("batches", len(batches)),
			slog.Int("total_chars", len(text)),
			slog.Int("max_batch_chars", maxBatchChars),
		)
	}
	return batches
}

// loadDocumentText loads the text content for extraction.
func (w *ObjectExtractionWorker) loadDocumentText(ctx context.Context, job *ObjectExtractionJob) (string, error) {
	// Check source type
	sourceType := ""
	if job.SourceType != nil {
		sourceType = *job.SourceType
	}

	switch sourceType {
	case "manual":
		// Get text from source metadata
		if job.SourceMetadata != nil {
			if text, ok := job.SourceMetadata["text"].(string); ok {
				return text, nil
			}
		}
		return "", fmt.Errorf("manual source type requires text in source_metadata")

	case "document", "":
		// Load from document
		if job.DocumentID == nil {
			return "", fmt.Errorf("document source type requires document_id")
		}
		doc, err := w.docService.GetContentByID(ctx, job.ProjectID, *job.DocumentID)
		if err != nil {
			return "", fmt.Errorf("get document: %w", err)
		}
		if doc.Content == nil || *doc.Content == "" {
			return "", fmt.Errorf("document has no content")
		}
		return *doc.Content, nil

	default:
		return "", fmt.Errorf("unsupported source type: %s", sourceType)
	}
}

// loadSchemas loads object and relationship schemas for the project.
// Inline schemas from job.ExtractionConfig take precedence over installed schemas.
func (w *ObjectExtractionWorker) loadSchemas(ctx context.Context, job *ObjectExtractionJob) (*ExtractionSchemas, error) {
	schemas := &ExtractionSchemas{
		ObjectSchemas:       make(map[string]agents.ObjectSchema),
		RelationshipSchemas: make(map[string]agents.RelationshipSchema),
	}

	// Load installed project schemas first (base layer)
	if w.schemaProvider != nil {
		installed, err := w.schemaProvider.GetProjectSchemas(ctx, job.ProjectID)
		if err != nil {
			return nil, err
		}
		if installed != nil {
			for k, v := range installed.ObjectSchemas {
				schemas.ObjectSchemas[k] = v
			}
			for k, v := range installed.RelationshipSchemas {
				schemas.RelationshipSchemas[k] = v
			}
		}
	}

	// Merge inline schemas from extraction_config (override installed schemas)
	if job.ExtractionConfig != nil {
		if objSchemas, ok := job.ExtractionConfig["object_schemas"].(map[string]any); ok {
			for name, schema := range objSchemas {
				if schemaMap, ok := schema.(map[string]any); ok {
					schemas.ObjectSchemas[name] = convertToObjectSchema(schemaMap)
				}
			}
		}
		if relSchemas, ok := job.ExtractionConfig["relationship_schemas"].(map[string]any); ok {
			for name, schema := range relSchemas {
				if schemaMap, ok := schema.(map[string]any); ok {
					schemas.RelationshipSchemas[name] = convertToRelationshipSchema(schemaMap)
				}
			}
		}
	}

	// Per-type operational flag (P4.2): board-enabled / operational types marked
	// skipExtraction are never produced by the extraction pipeline. Explicit
	// inline schemas (converted above) carry no flag, so they are not skipped.
	//
	// Deleting silently made "0 <Type> objects, Completed" indistinguishable from
	// a run that genuinely found nothing (#233). The skip stays, but it is named:
	// the sorted list rides onto the run result (debug_info + notification) and a
	// structured log line records it here.
	var skippedTypes []string
	for name, schema := range schemas.ObjectSchemas {
		if schema.SkipExtraction {
			skippedTypes = append(skippedTypes, name)
			delete(schemas.ObjectSchemas, name)
		}
	}
	if len(skippedTypes) > 0 {
		sort.Strings(skippedTypes)
		schemas.SkippedTypes = skippedTypes
		w.log.Warn("object types skipped by skipExtraction",
			slog.String("job_id", job.ID),
			slog.String("project_id", job.ProjectID),
			slog.Int("skipped_type_count", len(skippedTypes)),
			slog.String("skipped_types", strings.Join(skippedTypes, ", ")))
	}

	return schemas, nil
}

// resolveExtractionIdentity returns the dedup key and display name to persist
// for one extracted entity. Without an existing-entity reference it is the
// trimmed extracted name (the historical behaviour). When the model named an
// existing object, the stored key wins so a differently-spelled re-mention lands
// on the same identity; the existing display name is kept so a variant spelling
// does not rename the object. A reference whose type disagrees is ignored — the
// model pointed at the wrong kind of object. Type names are schema identifiers,
// so the comparison is exact: the merge's own identity key is case-sensitive,
// and accepting "person" for "Person" would persist under a type that does not
// exist in the schema (#1123).
func resolveExtractionIdentity(entity agents.InternalEntity, existingByIdentityID map[string]agents.ExistingEntityContext) (key, name string) {
	key = strings.TrimSpace(entity.Name)
	name = key
	if len(existingByIdentityID) == 0 || strings.TrimSpace(entity.ExistingEntityID) == "" {
		return key, name
	}
	existing, ok := existingByIdentityID[strings.TrimSpace(entity.ExistingEntityID)]
	if !ok {
		return key, name
	}
	if existing.TypeName != "" && entity.Type != "" && existing.TypeName != entity.Type {
		return key, name
	}
	existingKey := strings.TrimSpace(existing.Key)
	existingName := strings.TrimSpace(existing.Name)
	if existingKey != "" {
		key = existingKey
	} else if existingName != "" {
		// Objects created before keys were systematic may have a name but no
		// key; the name is then the identity the merge index normalizes.
		key = existingName
	}
	if existingName != "" {
		name = existingName
	}
	return key, name
}

// indexExistingEntities keys the prompt context by canonical ID so persistResults
// can resolve an entity's existing_entity_id without another round-trip.
func indexExistingEntities(existing []agents.ExistingEntityContext) map[string]agents.ExistingEntityContext {
	if len(existing) == 0 {
		return nil
	}
	index := make(map[string]agents.ExistingEntityContext, len(existing))
	for _, entity := range existing {
		id := strings.TrimSpace(entity.ID)
		if id == "" {
			continue
		}
		index[id] = entity
	}
	return index
}

// persistResults creates graph objects and relationships from extraction results.
// stagingBranchID, when non-nil, routes all created objects to the staging branch
// so they are invisible to main-graph searches until merged by a reviewer.
func (w *ObjectExtractionWorker) persistResults(
	ctx context.Context,
	job *ObjectExtractionJob,
	output *agents.ExtractionPipelineOutput,
	stagingBranchID *uuid.UUID,
	documentVersion int,
	existingByIdentityID map[string]agents.ExistingEntityContext,
	schemas *ExtractionSchemas,
	runPolicy extractionPolicy,
) (*ObjectExtractionResults, error) {
	projectID, err := uuid.Parse(job.ProjectID)
	if err != nil {
		return nil, fmt.Errorf("parse project_id: %w", err)
	}

	// Strict typing: only the effective installed schema's object/relationship
	// types may be persisted. The model can emit types outside it (spelling
	// variants, invented types); those are dropped here and counted so the run
	// reports the leak instead of polluting the graph.
	//
	// Strictness is skipped when no schema is installed (the bootstrap/open
	// path relies on the static EntityExtractionSchema fallback and must not be
	// zeroed) and can be turned off per project via extract.strict_types.
	//
	// The policy is the run's, resolved once by the caller before the batch
	// loop: reading the project here again would let a policy edited while a
	// chunked job is in flight apply to some batches and not others, while the
	// run result can describe only one value. A mid-flight edit therefore takes
	// effect on the next run, not on the remaining batches of this one.
	strict := runPolicy.StrictTypes
	// unknownTypeFallback is the run's resolved three-way policy: what an object
	// whose type is outside the effective schema becomes.
	unknownTypeFallback := runPolicy.UnknownTypeFallback
	filterObjects := strict && schemas != nil && len(schemas.ObjectSchemas) > 0
	allowedObjects := map[string]bool{}
	if filterObjects {
		for name := range schemas.ObjectSchemas {
			allowedObjects[name] = true
		}
	}
	filterRelationships := strict && schemas != nil && len(schemas.RelationshipSchemas) > 0
	allowedRelationships := map[string]bool{}
	if filterRelationships {
		for name := range schemas.RelationshipSchemas {
			allowedRelationships[name] = true
		}
	}

	jobUUID, err := uuid.Parse(job.ID)
	if err != nil {
		return nil, fmt.Errorf("parse job id: %w", err)
	}

	// Extraction writes are system-originated: stamp the system actor so the
	// objects/relationships this job persists are attributed to `system` (NULL
	// actor_id) rather than any HTTP principal (issue #1193).
	ctx = auth.WithActor(ctx, graph.ActorSystem, nil)

	// Declare this job's synthesis inputs once. Every version written below
	// records them beside the version row (#153), so an object or relationship
	// cannot be created without saying which document and job produced it.
	lineageInputs := []graph.SynthesisInput{
		{Kind: graph.LineageInputExtractionJob, ID: jobUUID},
	}
	if job.DocumentID != nil {
		if docID, parseErr := uuid.Parse(*job.DocumentID); parseErr == nil {
			lineageInputs = append([]graph.SynthesisInput{
				{Kind: graph.LineageInputDocument, ID: docID},
			}, lineageInputs...)
		}
	}
	ctx = graph.WithSynthesisInputs(ctx, lineageInputs...)

	// Map temp_id -> created object ID
	tempIDToObjectID := make(map[string]uuid.UUID)
	createdObjectIDs := make([]string, 0)

	// Create graph objects, deduplicating by (project_id, type, name).
	// CreateOrUpdate upserts by key so that duplicate entities extracted from
	// overlapping batches (or repeated extraction jobs on the same document)
	// merge into a single graph object instead of creating duplicate rows.
	// objectsCreated counts only genuinely new graph rows (created=true).
	objectsCreated := 0
	objectsMerged := 0
	// schemaViolations counts the property-schema constraints a lenient write
	// withheld instead of rejecting the entity (#1802). The entity is kept, so
	// this is a report of questionable values, not a loss.
	schemaViolations := 0
	droppedObjects := 0
	droppedObjectTypes := []string{}
	seenDroppedObjectTypes := map[string]bool{}
	// rejectedObjectTypeCounts counts every entity that took the unknown-type
	// branch below, per proposed type. The count is taken at the branch entry,
	// before the policy switch, because the proposed type was rejected whichever
	// branch runs: `thing` still writes the entity (as the root), and `drop`
	// discards it, but in all three cases the type it proposed was not accepted.
	rejectedObjectTypeCounts := map[string]int{}
	var quarantined []QuarantineItem
	// quarantineFailedFallback retains a `thing` payload whose graph write failed.
	// `thing` promises an unknown type is never lost; a writer error is one of the
	// ways that write can end, so it fails closed to quarantine with no object to
	// point at, exactly as a write the root definition refuses does.
	quarantineFailedFallback := func(entity agents.InternalEntity) {
		droppedObjects++
		quarantined = append(quarantined, unknownTypeQuarantineItem(entity, nil))
	}
	// rootSchema is the catalogue's root definition, resolved once per persist
	// pass — that is, once per batch, because persistResults is called once per
	// batch (not once per run) — and used only to validate a `thing` fallback
	// write. It is never added to `schemas.ObjectSchemas`, so the type list the
	// extractor is asked to produce is unchanged by the fallback (design D12).
	var rootSchema *agents.ObjectSchema
	for _, entity := range output.Entities {
		// unclassified is set when this entity's type is outside the schema and
		// the policy persists it under the reserved root instead of discarding it.
		unclassified := false
		if filterObjects && !allowedObjects[entity.Type] {
			// The proposed type is recorded whichever branch runs: this list is
			// the run's report of what the extractor proposed outside the schema.
			if !seenDroppedObjectTypes[entity.Type] {
				seenDroppedObjectTypes[entity.Type] = true
				droppedObjectTypes = append(droppedObjectTypes, entity.Type)
			}
			rejectedObjectTypeCounts[entity.Type]++
			switch unknownTypeFallback {
			case pipeline.UnknownTypeDrop:
				// Drop writes neither an object nor a quarantine row.
				droppedObjects++
				continue
			case pipeline.UnknownTypeThing:
				// Persisted under the root below, so it is not discarded and not
				// counted as a dropped object.
				unclassified = true
				if rootSchema == nil {
					resolved, serr := loadRootObjectSchema()
					if serr != nil {
						// No root definition means the fallback cannot validate its
						// write. Fail closed to quarantine rather than storing an
						// unvalidated object or losing the payload.
						w.log.Warn("unclassified fallback: catalogue root unavailable, quarantining instead",
							logger.Error(serr))
						droppedObjects++
						quarantined = append(quarantined, unknownTypeQuarantineItem(entity, nil))
						continue
					}
					rootSchema = &resolved
				}
			default: // pipeline.UnknownTypeQuarantine
				droppedObjects++
				quarantined = append(quarantined, unknownTypeQuarantineItem(entity, nil))
				continue
			}
		}
		// Identity resolution: when the extractor referenced an existing
		// object (prompt context from the project's main graph), persist the
		// re-mention under that object's stored key even if the model used a
		// different spelling. The merge then matches the existing identity
		// deterministically instead of relying on cosine similarity (#1074).
		key, name := resolveExtractionIdentity(entity, existingByIdentityID)
		properties := map[string]any{
			"name":        name,
			"description": entity.Description,
		}
		for k, v := range entity.Properties {
			properties[k] = v
		}
		// A binding replaces the mention's spelling with the existing object's
		// stored name. Keep the model's spelling on the staging object so a
		// wrong binding is visible in review (and in the left-for-review
		// journal entry) instead of only in the run trace (#1075, #1123).
		if mention := strings.TrimSpace(entity.Name); mention != "" && mention != name {
			properties["_extraction_mention"] = mention
		}

		// Add extraction metadata
		properties["_extraction_job_id"] = job.ID
		if isDocumentSource(job) {
			// Provenance is only meaningful for document-sourced extractions.
			// `_source_id` seeds the legacy scalar on merge, while `_sources`
			// stamps this job as the initial multi-source entry (with the source
			// document's version) so later merges union sources across documents
			// rather than overwrite a single scalar. All three keys are gated
			// together so a chunk/manual job never leaves a bogus scalar that a
			// later merge would backfill into `_sources`.
			properties["_source_id"] = *job.SourceID
			properties["_sources"] = buildSourcesArray(job, documentVersion)
			if documentVersion > 0 {
				properties["_document_version"] = documentVersion
			}
		}
		if job.SourceType != nil {
			properties["_extraction_source"] = *job.SourceType
		}

		objectType := entity.Type
		if unclassified {
			// Rewrite the write into the reserved root and validate it against the
			// catalogue's root definition — the project's schema set need not carry
			// the root, and graph validation would pass the type through unvalidated.
			validated, fallbackErr := applyUnclassifiedFallback(entity, properties, *rootSchema, job)
			if fallbackErr != nil {
				// Refused: the payload does not satisfy the root's definition, so it
				// is not written as a root object. Quarantine it instead of losing
				// it, which is also the pre-policy behaviour for an unknown type.
				w.log.Warn("unclassified fallback refused, quarantining instead",
					slog.String("name", entity.Name),
					slog.String("type", entity.Type),
					logger.Error(fallbackErr))
				droppedObjects++
				quarantined = append(quarantined, unknownTypeQuarantineItem(entity, nil))
				continue
			}
			properties = validated
			objectType = catalog.RootTypeName
			// Scope the dedup key to the proposed type: two proposals that share
			// a name but not a type are different entities, and a name-only key
			// would merge the second onto the first root object and replace its
			// `_unclassified` marker, losing the first proposal (#1594). A
			// repeated mention of the same (name, proposed type) still collapses.
			key = unclassifiedObjectKey(key, entity.Type)
		}

		var persistedObjectID uuid.UUID
		if key != "" {
			// Upsert: merge into existing object when (project_id, type, key) matches.
			graphObj, created, err := w.graphWriter.CreateOrUpdate(ctx, projectID, &graph.CreateGraphObjectRequest{
				Type:            objectType,
				Key:             &key,
				Name:            &name,
				Properties:      properties,
				Status:          stringPtr("suggested"),
				BranchID:        stagingBranchID,
				ExtractionJobID: &jobUUID,
				// The model's answer is best-effort: a declared constraint it cannot
				// satisfy withholds that property, not the entity (#1802).
				LenientProperties: true,
			}, nil)
			if err != nil {
				w.log.Warn("failed to persist graph object",
					slog.String("name", entity.Name),
					slog.String("type", entity.Type),
					logger.Error(err))
				if unclassified {
					quarantineFailedFallback(entity)
				}
				continue
			}
			persistedObjectID = graphObj.ID
			tempIDToObjectID[entity.TempID] = graphObj.ID
			createdObjectIDs = append(createdObjectIDs, graphObj.ID.String())
			if created {
				objectsCreated++
			} else {
				objectsMerged++
			}
			schemaViolations += graph.SchemaViolationCount(graphObj.Properties)
		} else {
			// No name → cannot key for dedup, fall back to plain Create.
			graphObj, err := w.graphWriter.Create(ctx, projectID, &graph.CreateGraphObjectRequest{
				Type:            objectType,
				Properties:      properties,
				Status:          stringPtr("suggested"),
				BranchID:        stagingBranchID,
				ExtractionJobID: &jobUUID,
				// Same best-effort contract as the keyed upsert above.
				LenientProperties: true,
			}, nil)
			if err != nil {
				w.log.Warn("failed to create graph object (no name)",
					slog.String("type", entity.Type),
					logger.Error(err))
				if unclassified {
					quarantineFailedFallback(entity)
				}
				continue
			}
			persistedObjectID = graphObj.ID
			tempIDToObjectID[entity.TempID] = graphObj.ID
			createdObjectIDs = append(createdObjectIDs, graphObj.ID.String())
			objectsCreated++
			schemaViolations += graph.SchemaViolationCount(graphObj.Properties)
		}

		if unclassified {
			// The row records the proposed type while pointing at the object that
			// now carries the content, so a reviewer can find and reclassify it.
			id := persistedObjectID.String()
			quarantined = append(quarantined, unknownTypeQuarantineItem(entity, &id))
		}
	}

	// Create relationships
	relationshipsCreated := 0
	droppedRelationships := 0
	for _, rel := range output.Relationships {
		if filterRelationships && !allowedRelationships[rel.Type] {
			droppedRelationships++
			// A relationship type has no root fallback: rewriting an edge to the
			// object root would invent a relationship type out of an object type
			// namespace. So `drop` discards it and both `quarantine` and `thing`
			// retain it for review — the fallback that says "keep the leak" keeps
			// this one too, and only `drop` (which writes nothing at all) loses it.
			if unknownTypeFallback != pipeline.UnknownTypeDrop {
				quarantined = append(quarantined, QuarantineItem{
					Kind:     "relationship",
					TypeName: rel.Type,
					Payload: map[string]any{
						"type":        rel.Type,
						"source_ref":  rel.SourceRef,
						"target_ref":  rel.TargetRef,
						"description": rel.Description,
						"properties":  rel.Properties,
					},
				})
			}
			continue
		}
		srcID, srcOK := tempIDToObjectID[rel.SourceRef]
		dstID, dstOK := tempIDToObjectID[rel.TargetRef]

		if !srcOK || !dstOK {
			w.log.Warn("relationship references unknown temp_id",
				slog.String("source_ref", rel.SourceRef),
				slog.String("target_ref", rel.TargetRef),
				slog.Bool("src_found", srcOK),
				slog.Bool("dst_found", dstOK))
			continue
		}

		properties := relationshipPersistProperties(rel, job.ID)

		_, err := w.graphWriter.CreateRelationship(ctx, projectID, &graph.CreateGraphRelationshipRequest{
			Type:       rel.Type,
			SrcID:      srcID,
			DstID:      dstID,
			Properties: properties,
			BranchID:   stagingBranchID,
		}, nil)
		if err != nil {
			w.log.Warn("failed to create relationship",
				slog.String("type", rel.Type),
				logger.Error(err))
			continue
		}
		relationshipsCreated++
	}

	// Quarantine the dropped unknown-type results so a reviewer can see what
	// this run leaked. Best-effort: a failure is logged and the drop count still
	// reports the leak; the persisted objects/relationships are unaffected.
	quarantinedCount := 0
	if len(quarantined) > 0 {
		n, err := w.jobsService.QuarantineDropped(ctx, job.ProjectID, job.DocumentID, &job.ID, quarantined)
		if err != nil {
			w.log.Warn("quarantine: failed to record dropped results", logger.Error(err))
		} else {
			quarantinedCount = n
		}
	}

	// Calculate discovered types
	discoveredTypes := make([]any, 0)
	typeSet := make(map[string]bool)
	for _, entity := range output.Entities {
		if !typeSet[entity.Type] {
			typeSet[entity.Type] = true
			discoveredTypes = append(discoveredTypes, entity.Type)
		}
	}

	successfulItems := objectsCreated + objectsMerged
	// Counted from the same per-batch inputs CalculateOrphanRate uses, so the
	// payload's ratio and the fold's numerator describe the same proposals.
	orphanEntities := len(agents.GetOrphanTempIDs(output.Entities, output.Relationships))
	debugInfo := JSON{
		"entity_count":                len(output.Entities),
		"objects_created":             objectsCreated,
		"objects_merged":              objectsMerged,
		"relationship_count":          len(output.Relationships),
		"orphan_rate":                 agents.CalculateOrphanRate(output.Entities, output.Relationships),
		"dropped_objects":             droppedObjects,
		"dropped_object_types":        droppedObjectTypes,
		"dropped_relationships":       droppedRelationships,
		"unknown_type_fallback":       unknownTypeFallback,
		"rejected_object_type_counts": rejectedObjectTypeCounts,
		"quarantined":                 quarantinedCount,
		"schema_violations":           schemaViolations,
	}
	// A clean response adds no key: absence already means "nothing was lost",
	// while a present decode_loss names exactly how much and of what (#1826).
	if !output.DecodeLoss.Empty() {
		debugInfo["decode_loss"] = output.DecodeLoss
	}

	return &ObjectExtractionResults{
		ObjectsCreated:        objectsCreated,
		ObjectsMerged:         objectsMerged,
		RelationshipsCreated:  relationshipsCreated,
		ProposedRelationships: len(output.Relationships),
		OrphanEntities:        orphanEntities,
		TotalItems:            len(output.Entities),
		ProcessedItems:        len(output.Entities),
		SuccessfulItems:       successfulItems,
		FailedItems:           len(output.Entities) - successfulItems,
		DiscoveredTypes:       discoveredTypes,
		CreatedObjectIDs:      createdObjectIDs,
		DroppedObjects:        droppedObjects,
		DroppedObjectTypes:    droppedObjectTypes,
		DroppedRelationships:  droppedRelationships,
		// The resolved policy is reported even when nothing was rejected: it is
		// the run result's own record of the rule that was applied, which is what
		// makes rejected_object_type_counts readable after the fact (8.6). It is
		// read from runPolicy directly rather than from the local copy the
		// switch uses below, so the record is provably the run's resolved rule
		// (#1626).
		ResolvedUnknownTypeFallback: runPolicy.UnknownTypeFallback,
		RejectedObjectTypeCounts:    rejectedObjectTypeCounts,
		Quarantined:                 quarantinedCount,
		SchemaViolations:            schemaViolations,
		DecodeLoss:                  output.DecodeLoss,
		DebugInfo:                   debugInfo,
	}, nil
}

// extractionBranchRequest builds the staging-branch create request for a job.
// Isolated as a pure function so the attribution — the extraction origin, the
// job id and the source document's label — is testable without a database: the
// UI labels this branch with its source document rather than the opaque
// extraction/<doc>/<job> name (#242), and the id is what cleanup uses to find a
// deleted document's branches (#246).
func extractionBranchRequest(job *ObjectExtractionJob, name string, label *string) *branches.CreateBranchRequest {
	desc := fmt.Sprintf("Extraction job %s", job.ID)
	if job.DocumentID != nil {
		desc = fmt.Sprintf("Extraction job %s (doc %s)", job.ID, *job.DocumentID)
	}
	jobID := job.ID
	return &branches.CreateBranchRequest{
		ProjectID:   &job.ProjectID,
		Name:        name,
		Description: &desc,
		Attribution: &branchorigin.Attribution{
			Origin: branchorigin.Extraction,
			ID:     &jobID,
			Label:  label,
		},
	}
}

// stagingBranchName builds a human-readable branch name for an extraction job.
// Format: extraction/<doc-shortid>/<job-shortid>  (or extraction/<job-shortid> if no doc).
func (w *ObjectExtractionWorker) stagingBranchName(job *ObjectExtractionJob) string {
	jobShort := job.ID
	if len(jobShort) > 8 {
		jobShort = jobShort[:8]
	}
	if job.DocumentID != nil {
		docShort := *job.DocumentID
		if len(docShort) > 8 {
			docShort = docShort[:8]
		}
		return fmt.Sprintf("extraction/%s/%s", docShort, jobShort)
	}
	return fmt.Sprintf("extraction/%s", jobShort)
}

// stagingBranchLabel names the branch's source document for its origin label,
// so the UI can show "Invoice.pdf" instead of extraction/<doc>/<job>. Best
// effort: a missing document, filename or document service yields nil, and the
// UI falls back to the branch name.
func (w *ObjectExtractionWorker) stagingBranchLabel(ctx context.Context, job *ObjectExtractionJob) *string {
	if w.docService == nil || job.DocumentID == nil {
		return nil
	}
	doc, err := w.docService.GetByID(ctx, job.ProjectID, *job.DocumentID)
	if err != nil || doc == nil || doc.Filename == nil {
		return nil
	}
	name := strings.TrimSpace(*doc.Filename)
	if name == "" {
		return nil
	}
	return &name
}

// resolveDocumentVersion returns the source document's current version for
// provenance stamping. A nil SourceID (e.g. manual source), a nil docService,
// or a failed lookup yields 0, which omits the version field from provenance.
func (w *ObjectExtractionWorker) resolveDocumentVersion(ctx context.Context, job *ObjectExtractionJob) int {
	if w.docService == nil || job.SourceID == nil {
		return 0
	}
	doc, err := w.docService.GetByID(ctx, job.ProjectID, *job.SourceID)
	if err != nil {
		w.log.Warn("failed to resolve document version for provenance",
			slog.String("document_id", *job.SourceID),
			logger.Error(err))
		return 0
	}
	if doc == nil {
		return 0
	}
	return doc.Version
}

// isDocumentSource reports whether a job carries a document source: an explicit
// "document" source type plus a resolved source document ID. Only these jobs
// stamp provenance, since a chunk/manual job has no meaningful source document.
func isDocumentSource(job *ObjectExtractionJob) bool {
	return job != nil &&
		job.SourceType != nil && *job.SourceType == string(SourceTypeDocument) &&
		job.SourceID != nil
}

// buildSourcesArray builds the initial `_sources` provenance array for a graph
// object stamped by this extraction job. It mirrors the canonical entry shape
// read by graph.mergeProvenanceProps: {"document_id", "document_version",
// "job_id", "extracted_at"}.
//
// `extracted_at` is the job's **enqueue** time (created_at), not its completion
// time: that keeps the stamp deterministic and monotonic rather than depending
// on when the worker happens to persist the object, but recency derived from it
// means enqueue order. It is written with nanosecond precision (#1838) because a
// backfill enqueues a whole slice at once, and second-granularity stamps made
// every job in a slice tie, which stranded the merge on the branch. RFC 3339
// readers still parse the fractional-second form.
func buildSourcesArray(job *ObjectExtractionJob, documentVersion int) []any {
	if job.SourceID == nil {
		return nil
	}
	extractedAt := job.CreatedAt
	if extractedAt.IsZero() {
		extractedAt = time.Now().UTC()
	}
	entry := map[string]any{
		"document_id":  *job.SourceID,
		"job_id":       job.ID,
		"extracted_at": extractedAt.UTC().Format(time.RFC3339Nano),
	}
	if documentVersion > 0 {
		entry["document_version"] = documentVersion
	}
	return []any{entry}
}

// emitReviewReadyNotification fans a review-ready notification out to project
// members when extraction left a staging branch open for manual review: objects
// were created and the branch was not auto-merged. It reports whether it emitted,
// which suppresses the completion notification for the same run.
//
// Unlike the informational lifecycle events, this one is NOT actor-excluded: it
// carries a required action (merging the branch), and in a solo project the
// triggerer is the only person who can perform it.
//
// It is best-effort — failures are logged and never fail the extraction job.
func (w *ObjectExtractionWorker) emitReviewReadyNotification(ctx context.Context, job *ObjectExtractionJob, stagingBranchID *uuid.UUID, result *ObjectExtractionResults) bool {
	if w.notificationsSvc == nil || stagingBranchID == nil || result == nil || result.ObjectsCreated == 0 {
		return false
	}

	branchID := stagingBranchID.String()

	// Skip only when the branch has actually been merged (e.g. auto-merge ran
	// before we emitted). An open — or even not-found — branch still needs a
	// human reviewer, so it proceeds to notify. The old `autoMergeEnabled` gate
	// is deliberately dropped: an opted-in project whose auto-merge failed still
	// leaves the branch open and must alert.
	if w.branchService != nil {
		branch, err := w.branchService.GetByID(ctx, branchID, job.ProjectID)
		if err == nil && branch != nil && branch.MergedAt != nil {
			return false
		}
	}

	// Resolve the source document once to derive the display filename, version,
	// and the review action URL. Only document-sourced jobs carry a document, so
	// a manual/chunk job notifies with no action URL and a job-id message.
	filename := ""
	documentVersion := 0
	var actionURL *string
	if job.DocumentID != nil {
		docID := *job.DocumentID
		u := fmt.Sprintf("/documents/%s/extractions", docID)
		actionURL = &u
		if w.docService != nil {
			if doc, err := w.docService.GetByID(ctx, job.ProjectID, docID); err == nil && doc != nil {
				if doc.Filename != nil {
					filename = *doc.Filename
				}
				documentVersion = doc.Version
			}
		}
	}

	groupKey := "extraction.review:" + job.ID
	actionLabel := "Review merge"

	detail := map[string]any{
		"job_id":                job.ID,
		"branch_id":             branchID,
		"objects":               result.ObjectsCreated,
		"relationships":         result.RelationshipsCreated,
		"objects_created":       result.ObjectsCreated,
		"relationships_created": result.RelationshipsCreated,
		"document_version":      documentVersion,
	}
	if job.DocumentID != nil {
		detail["document_id"] = *job.DocumentID
	}

	relatedType := "graph_branch"
	relatedID := branchID
	sourceType := "extraction_job"

	title := fmt.Sprintf("Extraction ready for review (%d objects)", result.ObjectsCreated)
	message := fmt.Sprintf("Extraction job %s produced %d objects and %d relationships, staged on a branch awaiting your review.",
		job.ID, result.ObjectsCreated, result.RelationshipsCreated)
	if filename != "" {
		message = fmt.Sprintf("%s · %d objects, %d relationships", filename, result.ObjectsCreated, result.RelationshipsCreated)
	}
	severity := "info"
	message, severity = withVarianceWarning(message, severity, detail, result.VarianceWarning)
	message, severity = withOutcomeWarning(message, severity, detail, result.OutcomeWarning)
	if result.VarianceWarning != nil {
		title = fmt.Sprintf("Extraction ready for review (%d objects, %s than the previous run's %d)",
			result.ObjectsCreated, result.VarianceWarning.Direction, result.VarianceWarning.PreviousObjects)
	} else if result.OutcomeWarning != nil && len(result.OutcomeWarning.SkippedTypes) > 0 {
		title = fmt.Sprintf("Extraction ready for review (%d objects, %d type(s) skipped)",
			result.ObjectsCreated, len(result.OutcomeWarning.SkippedTypes))
	}
	details, _ := json.Marshal(detail)

	if err := w.notificationsSvc.CreateForProjectMembers(ctx, job.ProjectID, notifications.CreateInput{
		EventKey:            "extraction.review_ready",
		Title:               title,
		Message:             message,
		Severity:            severity,
		Importance:          "important",
		SourceType:          &sourceType,
		SourceID:            &job.ID,
		RelatedResourceType: &relatedType,
		RelatedResourceID:   &relatedID,
		ActionURL:           actionURL,
		ActionLabel:         &actionLabel,
		GroupKey:            &groupKey,
		Details:             details,
	}); err != nil {
		w.log.Warn("failed to emit review-ready notification",
			slog.String("job_id", job.ID),
			slog.String("branch_id", branchID),
			logger.Error(err))
		return false
	}
	return true
}

// deleteStagingBranch removes a staging branch that was created for a job that
// subsequently failed. This keeps the branch list clean — partial extractions
// should not be left for reviewers to discover.
func (w *ObjectExtractionWorker) deleteStagingBranch(ctx context.Context, job *ObjectExtractionJob, branchID *uuid.UUID) {
	if w.branchService == nil || branchID == nil {
		return
	}
	if err := w.branchService.Delete(ctx, branchID.String(), job.ProjectID); err != nil {
		w.log.Warn("failed to delete staging branch after job failure",
			slog.String("job_id", job.ID),
			slog.String("branch_id", branchID.String()),
			logger.Error(err))
	}
}

// convertToObjectSchema converts a generic map to ObjectSchema.
func convertToObjectSchema(m map[string]any) agents.ObjectSchema {
	schema := agents.ObjectSchema{}

	if name, ok := m["name"].(string); ok {
		schema.Name = name
	}
	if desc, ok := m["description"].(string); ok {
		schema.Description = desc
	}
	if props, ok := m["properties"].(map[string]any); ok {
		schema.Properties = make(map[string]agents.PropertyDef)
		for k, v := range props {
			if propMap, ok := v.(map[string]any); ok {
				schema.Properties[k] = agents.PropertyDefFromMap(propMap)
			}
		}
	}
	if req, ok := m["required"].([]any); ok {
		for _, r := range req {
			if s, ok := r.(string); ok {
				schema.Required = append(schema.Required, s)
			}
		}
	}

	return schema
}

// convertToRelationshipSchema converts a generic map to RelationshipSchema.
func convertToRelationshipSchema(m map[string]any) agents.RelationshipSchema {
	schema := agents.RelationshipSchema{}

	if name, ok := m["name"].(string); ok {
		schema.Name = name
	}
	if desc, ok := m["description"].(string); ok {
		schema.Description = desc
	}
	if st, ok := m["source_types"].([]any); ok {
		for _, t := range st {
			if s, ok := t.(string); ok {
				schema.SourceTypes = append(schema.SourceTypes, s)
			}
		}
	}
	if tt, ok := m["target_types"].([]any); ok {
		for _, t := range tt {
			if s, ok := t.(string); ok {
				schema.TargetTypes = append(schema.TargetTypes, s)
			}
		}
	}
	if g, ok := m["extraction_guidelines"].(string); ok {
		schema.ExtractionGuidelines = g
	}
	if props, ok := m["properties"].(map[string]any); ok && len(props) > 0 {
		schema.Properties = make(map[string]agents.PropertyDef, len(props))
		for propName, raw := range props {
			if pm, ok := raw.(map[string]any); ok {
				schema.Properties[propName] = agents.PropertyDefFromMap(pm)
			}
		}
	}
	if required, ok := m["required"].([]any); ok {
		for _, item := range required {
			if s, ok := item.(string); ok {
				schema.Required = append(schema.Required, s)
			}
		}
	}

	return schema
}

// relationshipPersistProperties assembles the properties map written for one
// extracted relationship: its description, every relationship-level property the
// model emitted, and finally extraction provenance. The emitted properties are
// merged over the derived description so a declared property named
// `description` wins, mirroring the object-side loop in persistResults. The
// provenance key is stamped last, as that loop does, because it is server-owned:
// a model-emitted `_extraction_job_id` must not overwrite it (issue #310).
// graph.CreateRelationship's schema validation (validateRelationshipProperties)
// then coerces and enforces the emitted ones.
func relationshipPersistProperties(rel agents.ExtractedRelationship, jobID string) map[string]any {
	properties := map[string]any{
		"description": rel.Description,
	}
	for name, value := range rel.Properties {
		properties[name] = value
	}
	properties["_extraction_job_id"] = jobID
	return properties
}

// stringPtr returns a pointer to a string.
func stringPtr(s string) *string {
	return &s
}

// writeDomainClassification writes classification results to the document table (best-effort).
func (w *ObjectExtractionWorker) writeDomainClassification(ctx context.Context, documentID string, cr ClassificationResult) {
	var domainName *string
	var confidence *float32
	if cr.DomainName != "" {
		domainName = &cr.DomainName
		confidence = &cr.Confidence
	}
	signals := map[string]any{
		"matchedSchemaId":   cr.Signals.MatchedSchemaID,
		"matchedSchemaName": cr.Signals.MatchedSchemaName,
		"heuristicKeywords": cr.Signals.HeuristicKeywords,
		"llmReason":         cr.Signals.LLMReason,
		"classifiedAt":      cr.Signals.ClassifiedAt,
	}
	if err := w.docService.UpdateDomainClassification(ctx, documentID, domainName, confidence, signals, false); err != nil {
		w.log.Warn("failed to write domain classification to document",
			slog.String("document_id", documentID),
			logger.Error(err),
		)
	}
}
