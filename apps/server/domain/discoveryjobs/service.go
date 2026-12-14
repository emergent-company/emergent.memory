package discoveryjobs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"google.golang.org/adk/v2/model"
	"google.golang.org/genai"

	"github.com/emergent-company/emergent.memory/domain/blueprints"
	"github.com/emergent-company/emergent.memory/domain/catalog"
	"github.com/emergent-company/emergent.memory/domain/documents"
	"github.com/emergent-company/emergent.memory/domain/extraction"
	"github.com/emergent-company/emergent.memory/domain/mcp"
	"github.com/emergent-company/emergent.memory/internal/config"
	"github.com/emergent-company/emergent.memory/pkg/adk"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
	"github.com/emergent-company/emergent.memory/pkg/auth"
	"github.com/emergent-company/emergent.memory/pkg/llmjson"
	"github.com/emergent-company/emergent.memory/pkg/logger"
	"github.com/emergent-company/emergent.memory/pkg/pgutils"
	"github.com/emergent-company/emergent.memory/pkg/tracing"
	"github.com/emergent-company/emergent.memory/pkg/typehygiene"
)

// discoveryMaxOutputTokens is the fallback output budget for one discovery
// model call when the resolved model's max_output_tokens is unknown. Schema
// discovery asks for rich per-type schemas plus examples, so 4k was regularly
// truncating mid-object and surfacing as "failed to parse LLM response:
// unexpected EOF". 8k matches the extraction default; when the provider model
// catalog knows the model's output limit, that larger budget is used instead so
// a long answer is not cut off by an arbitrary constant.
const discoveryMaxOutputTokens int32 = 8192

// Per-call type budgets. The budget is part of the prompt ("discover up to N
// types") and therefore bounds the response size: a single document that
// overflows the output limit is retried once at the reduced budget instead of
// failing outright (a 1-document batch cannot be split any further).
const (
	discoveryDefaultMaxTypes = 20
	discoveryReducedMaxTypes = 5
)

// DefaultDiscoveryBatchSize is how many documents one discovery model call
// reads when the request does not override batch_size. DISCOVERY_BATCH_SIZE
// overrides it.
const DefaultDiscoveryBatchSize = 5

// DefaultDiscoveryMaxInputChars bounds the document text one type-discovery
// prompt carries. Discovery sends document bodies whole, and the model behind
// it advertises a 32k-token input limit (~128k characters): a batch of five
// 30k-character documents already exceeds it, and a single 1 MB document is
// roughly 250k tokens, which fails outright. The budget is expressed in
// characters because that is what the prompt is assembled from, and it is per
// run rather than per document so one large document cannot starve the rest of
// its batch. DISCOVERY_MAX_INPUT_CHARS overrides it.
const DefaultDiscoveryMaxInputChars = 96_000

// discoveryMaxDocumentChars is the most one document may contribute to a
// prompt, so a single-document batch cannot spend the whole budget on itself.
const discoveryMaxDocumentChars = 48_000

// discoveryMinDocumentChars is the floor below which one document is not
// truncated further. It only binds when the instruction and context sections
// alone already fill DISCOVERY_MAX_INPUT_CHARS, which is a configuration error:
// the prompt then exceeds the model window and fails loudly, rather than
// silently sending one-character documents and discovering nothing.
const discoveryMinDocumentChars = 2_000

// Bounded retry for one LLM call. A transient gateway fault (EOF, timeout,
// 429/5xx) is worth another attempt, but not indefinitely: after the attempts
// below are spent the error surfaces and the batch is counted failed. The
// backoff is small so a healthy run is not delayed, and each whole call is
// additionally capped by discoveryLLMCallTimeout so a hung gateway cannot pin a
// worker slot.
const (
	// discoveryLLMMaxAttempts is the total number of tries one LLM call gets
	// (the first attempt plus two retries).
	discoveryLLMMaxAttempts = 3
	// discoveryLLMRetryBase is the first backoff before a retry; it doubles per
	// attempt (500ms, 1s, …) and is capped at discoveryLLMRetryMax.
	discoveryLLMRetryBase = 500 * time.Millisecond
	// discoveryLLMRetryMax is the longest backoff one retry accepts.
	discoveryLLMRetryMax = 2 * time.Second
	// discoveryLLMCallTimeout bounds one LLM call (the whole retry sequence) so
	// a hung gateway cannot block a run indefinitely.
	discoveryLLMCallTimeout = 90 * time.Second
	// discoveryEmptyMaxAttempts is how many times a batch that returned no types
	// at all is re-asked before the empty answer is accepted (a model blip, not
	// a failure).
	discoveryEmptyMaxAttempts = 3
)

// DefaultDiscoveryMaxDocuments bounds a project-wide discovery run. Each
// document costs model calls, so an unbounded "all documents" action would let
// one click spend arbitrarily; past the cap the caller narrows the scope, or
// starts another run for the rest. DISCOVERY_MAX_DOCUMENTS overrides it.
const DefaultDiscoveryMaxDocuments = 500

// DefaultStaleJobAfter is how long a non-terminal discovery job may report no
// progress before a new start supersedes it. A run is a goroutine, so a
// restart, deploy or crash leaves its row non-terminal forever; without a
// takeover the one-run-per-project guard would refuse every later start and the
// project could never discover again. Thirty minutes is far longer than a
// healthy run takes to report its next progress update.
const DefaultStaleJobAfter = 30 * time.Minute

// ErrOutputTruncated reports that the model stopped at the output-token limit.
// Callers can retry with a smaller document batch instead of treating it as a
// malformed response.
var ErrOutputTruncated = errors.New("model output truncated at the output token limit")

// ErrJobNoLongerActive reports that a running job reached a terminal status
// while it was still executing — cancelled by a member, or cancelled and
// superseded by the stale-job takeover. The worker stops at the next boundary
// and every write it makes is conditional on the job still being non-terminal,
// so a superseded run can neither advance its job nor create a second pack.
var ErrJobNoLongerActive = errors.New("discovery job is no longer active")

// errJobNotFinalisable refuses the manual finalize of a job that a cancel (or a
// failure) already ended. Completing it would install the pack it just built and
// present it as the run's result, which the run never reached.
var errJobNotFinalisable = apperror.ErrConflict.WithMessage("job cannot be finalised (it was cancelled or already failed)")

// modelFactory is the interface for creating LLM models.
// Implemented by *adk.ModelFactory in production; mocked in tests.
type modelFactory interface {
	CreateModel(ctx context.Context) (model.LLM, error)
}

// Service handles business logic for discovery jobs
type Service struct {
	repo         *Repository
	docSvc       *documents.Service
	cfg          *config.Config
	modelFactory modelFactory
	log          *slog.Logger
	// maxDocuments caps a project-wide run. Zero falls back to
	// DefaultDiscoveryMaxDocuments (tests build a Service literal).
	maxDocuments int
	// maxInputChars bounds the document text one type-discovery prompt carries
	// (DISCOVERY_MAX_INPUT_CHARS, default DefaultDiscoveryMaxInputChars). Zero
	// falls back to the default.
	maxInputChars int
	// defaultBatchSize is how many documents one model call reads when the
	// request does not set batch_size (DISCOVERY_BATCH_SIZE, default
	// DefaultDiscoveryBatchSize). Zero falls back to the default.
	defaultBatchSize int
	// maxTypes is the per-call type budget asked of the model
	// (DISCOVERY_MAX_TYPES, default discoveryDefaultMaxTypes). Zero falls back
	// to the default.
	maxTypes int
	// modelLimitResolver looks up the resolved model's max_output_tokens so the
	// output budget follows the model rather than a hard-coded constant. Nil
	// falls back to discoveryMaxOutputTokens.
	modelLimitResolver adk.ModelLimitResolver
	// staleAfter is how long a non-terminal job may report no progress before a
	// new start supersedes it. Zero disables takeover (every active job holds
	// its claim); the module wires DefaultStaleJobAfter.
	staleAfter time.Duration
	// llmRetryBackoff overrides the default retry backoff schedule (nil uses the
	// built-in 500ms/1s/2s). Tests set it to zero delays to avoid sleeping.
	llmRetryBackoff []time.Duration
	// policyReader enables auto-apply at completion; nil keeps the manual-only
	// finalize path (see SetPipelinePolicyReader).
	policyReader PipelinePolicyReader
	// backfill triggers re-extraction after an auto-apply; nil keeps auto-apply
	// apply-only (see SetBackfillTrigger).
	backfill BackfillTrigger
	// typeSimilarity merges semantically-similar discovered types onto existing
	// project types; nil keeps the spelling-only reconcile (see SetTypeSimilarity).
	typeSimilarity TypeSimilarity
	// taxonomy is the built-in common-entity taxonomy discovery aligns proposed
	// types against before inventing new ones (see SetTaxonomy).
	taxonomy []ExistingType
	// taxonomyTypes is the same taxonomy expressed as catalog.Type values, so
	// the catalog's deterministic lexical resolver can narrow the classifier's
	// candidate set before a run calls the model (see narrowTaxonomy). Populated
	// alongside taxonomy in SetTaxonomy.
	taxonomyTypes []catalog.Type
	// relationshipTaxonomy is the built-in catalog's relationship vocabulary,
	// offered to the relationship phase so a proposed edge reuses a canonical
	// name (works_for, located_at, home_location, …) instead of inventing a
	// synonym (see SetTaxonomy).
	relationshipTaxonomy []blueprints.RelationshipTypeDef
	// catalog is the loaded built-in reference catalog (nil when it failed to
	// load or a test does not wire it). The flattened taxonomy loses the
	// (source, target) pairs one relationship name can carry several of, and the
	// type-phase hints need the full type definitions; this keeps both. It is
	// assigned by wireTaxonomy in this package rather than through a setter: a
	// new exported SetXxx would grow the cross-domain setter ratchet for a value
	// the fx module owns.
	catalog *catalog.Catalog
	// catalogHints seeds the type-phase prompt with the catalog types the batch
	// lexically resembles, so the model reuses a canonical name instead of
	// inventing one that alignment has to undo (DISCOVERY_CATALOG_HINTS, on by
	// default — see catalogHintsFromEnv).
	catalogHints bool
}

// documentCap is the effective per-run document cap.
func (s *Service) documentCap() int {
	if s.maxDocuments > 0 {
		return s.maxDocuments
	}
	return DefaultDiscoveryMaxDocuments
}

// batchSize is the effective default batch size for a run.
func (s *Service) batchSize() int {
	if s.defaultBatchSize > 0 {
		return s.defaultBatchSize
	}
	return DefaultDiscoveryBatchSize
}

// defaultTypeBudget is the effective per-call type budget (DISCOVERY_MAX_TYPES).
func (s *Service) defaultTypeBudget() int {
	if s.maxTypes > 0 {
		return s.maxTypes
	}
	return discoveryDefaultMaxTypes
}

// reducedTypeBudget is the smaller ask used when a single document overflows the
// output limit. It never exceeds the configured budget, so setting
// DISCOVERY_MAX_TYPES below the reduced constant cannot make a retry ask for
// more types than the original call.
func (s *Service) reducedTypeBudget(configuredBudget int) int {
	if configuredBudget <= 0 {
		configuredBudget = s.defaultTypeBudget()
	}
	if configuredBudget < discoveryReducedMaxTypes {
		return configuredBudget
	}
	return discoveryReducedMaxTypes
}

// outputTokenBudget resolves the max_output_tokens for the active model from
// the provider model catalog, falling back to discoveryMaxOutputTokens when the
// limit is unknown or the resolver is not wired.
func (s *Service) outputTokenBudget(ctx context.Context) int32 {
	limit := 0
	if s.modelLimitResolver != nil {
		if resolved, err := s.modelLimitResolver.GetOutputLimit(ctx); err == nil && resolved > 0 {
			limit = resolved
		}
	}
	if limit <= 0 {
		return discoveryMaxOutputTokens
	}
	const maxInt32 = int(^uint32(0) >> 1)
	if limit > maxInt32 {
		limit = maxInt32
	}
	return int32(limit)
}

// discoveryRunContext seeds the background discovery goroutine with the tenant
// identity usage tracking needs. The tracking model skips a usage event when
// either project or org is absent, which left kb.llm_usage_events empty for
// discovery runs even though every model call reported token usage.
func discoveryRunContext(projectID, orgID uuid.UUID) context.Context {
	ctx := auth.ContextWithProjectID(context.Background(), projectID.String())
	return auth.ContextWithOrgID(ctx, orgID.String())
}

// completeWithLLM sends a text prompt and returns the text response.
// Uses the configured modelFactory to create a model per call.
//
// The call is bounded by a per-call timeout and retried on transient failures
// (network EOF, timeouts, 429/5xx). A permanent failure — a missing provider, a
// bad credential, an invalid request — fails fast, and a truncated response is
// surfaced unchanged so the caller can shrink the request instead of re-asking
// for the same answer.
func (s *Service) completeWithLLM(ctx context.Context, prompt string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, discoveryLLMCallTimeout)
	defer cancel()

	ctx, span := tracing.Start(ctx, "discovery.llm_complete",
		attribute.Int("memory.discovery.prompt_length", len(prompt)),
	)
	defer span.End()

	if s.modelFactory == nil {
		span.SetAttributes(attribute.String("error", "modelFactory is nil"))
		return "", fmt.Errorf("LLM provider not configured")
	}
	llmModel, err := s.modelFactory.CreateModel(ctx)
	if err != nil {
		span.SetAttributes(attribute.String("error", err.Error()))
		return "", fmt.Errorf("create model: %w", err)
	}
	// Ask for the JSON, not for an analysis of it: see adk.DisableThinking.
	adk.DisableThinking(llmModel)
	maxOutputTokens := s.outputTokenBudget(ctx)
	span.SetAttributes(attribute.Int("memory.discovery.max_output_tokens", int(maxOutputTokens)))
	req := &model.LLMRequest{
		Contents: []*genai.Content{
			genai.NewContentFromText(prompt, "user"),
		},
		Config: &genai.GenerateContentConfig{
			Temperature:      genai.Ptr[float32](0.0),
			MaxOutputTokens:  maxOutputTokens,
			ResponseMIMEType: "application/json",
		},
	}

	var (
		result    string
		truncated bool
		lastErr   error
	)
	for attempt := 0; attempt < discoveryLLMMaxAttempts; attempt++ {
		if attempt > 0 {
			if !sleepWithContext(ctx, s.llmBackoffFor(attempt)) {
				lastErr = fmt.Errorf("LLM call cancelled during retry backoff: %w", ctx.Err())
				break
			}
		}

		result, truncated, lastErr = s.generateContentOnce(ctx, llmModel, req)
		if lastErr == nil || errors.Is(lastErr, ErrOutputTruncated) || !isTransientLLMError(lastErr) {
			break
		}
		s.log.Warn("transient LLM failure; retrying",
			slog.Int("attempt", attempt+1),
			slog.Int("max_attempts", discoveryLLMMaxAttempts),
			logger.Error(lastErr))
	}

	if lastErr != nil && !errors.Is(lastErr, ErrOutputTruncated) {
		// A transient error here means every attempt failed: say so, so the
		// batch-level log and the job error name the exhaustion, not just the
		// last gateway fault.
		if isTransientLLMError(lastErr) {
			lastErr = fmt.Errorf("LLM call failed after %d attempts: %w", discoveryLLMMaxAttempts, lastErr)
		}
		span.SetAttributes(attribute.String("error", lastErr.Error()))
		span.RecordError(lastErr)
		span.SetStatus(codes.Error, lastErr.Error())
		return "", lastErr
	}

	span.SetAttributes(attribute.Int("memory.discovery.response_length", len(result)))
	span.SetAttributes(attribute.Bool("memory.discovery.output_truncated", truncated))
	preview := result
	if len(preview) > 2000 {
		preview = preview[:2000]
	}
	span.SetAttributes(attribute.String("memory.discovery.response_preview", preview))
	// Also store the tail for debugging truncated responses
	if len(result) > 2000 {
		tail := result[len(result)-500:]
		span.SetAttributes(attribute.String("memory.discovery.response_tail", tail))
	}
	s.log.Debug("LLM raw response", slog.String("preview", preview), slog.Int("length", len(result)), slog.Bool("truncated", truncated))
	if truncated {
		// Return the partial response with a typed error. The caller first tries
		// to parse it (a repaired partial is still useful) and otherwise splits
		// the batch before giving up.
		return result, fmt.Errorf("%w (max_output_tokens=%d)", ErrOutputTruncated, maxOutputTokens)
	}
	return result, nil
}

// generateContentOnce performs a single GenerateContent call and assembles the
// text from every returned part. It reports whether the response was cut off at
// the model's output limit so the caller can shrink the request rather than
// treat truncation as a transient fault.
func (s *Service) generateContentOnce(ctx context.Context, llmModel model.LLM, req *model.LLMRequest) (string, bool, error) {
	var sb strings.Builder
	truncated := false
	for resp, err := range llmModel.GenerateContent(ctx, req, false) {
		if err != nil {
			return sb.String(), truncated, fmt.Errorf("LLM call failed: %w", err)
		}
		if resp != nil {
			if resp.FinishReason == genai.FinishReasonMaxTokens {
				truncated = true
			}
			if resp.Content != nil {
				for _, part := range resp.Content.Parts {
					if part.Text != "" {
						sb.WriteString(part.Text)
					}
				}
			}
		}
	}
	return sb.String(), truncated, nil
}

// llmBackoffFor returns how long to wait before the given 1-based retry attempt.
// The default schedule is 500ms, then 1s, then 2s (capped); an injected schedule
// (used by tests) wins.
func (s *Service) llmBackoffFor(attempt int) time.Duration {
	if s.llmRetryBackoff != nil {
		if attempt-1 < len(s.llmRetryBackoff) {
			return s.llmRetryBackoff[attempt-1]
		}
		return s.llmRetryBackoff[len(s.llmRetryBackoff)-1]
	}
	d := discoveryLLMRetryBase << (attempt - 1)
	if d > discoveryLLMRetryMax {
		return discoveryLLMRetryMax
	}
	return d
}

// isTransientLLMError reports whether an error from the model layer is worth
// retrying. Network faults (EOF, connection reset), timeouts, deadline
// exhaustion and provider 429/5xx are transient; a cancelled context, output
// truncation, and a status the request itself caused (auth 401/403, invalid
// 400/404/422) are not. Ambiguous errors default to transient — but always
// bounded by discoveryLLMMaxAttempts, so a misclassified permanent error can
// only cost a small, finite backoff.
func isTransientLLMError(err error) bool {
	if err == nil {
		return false
	}
	// A cancelled context is a caller decision, not a fault to retry.
	if errors.Is(err, context.Canceled) {
		return false
	}
	// Truncation is not a transient fault: the caller shrinks the request rather
	// than re-asking for the same answer.
	if errors.Is(err, ErrOutputTruncated) {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	if ne, ok := errors.AsType[net.Error](err); ok && ne.Timeout() {
		return true
	}
	// A non-timeout net error can still be a connection reset/refusal/EPIPE
	// (surfaced as syscall errors through the net wrapping) — treat as transient.
	if errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.EPIPE) {
		return true
	}
	// Provider status codes surface as strings ("endpoint returned NNN",
	// "API error NNN"). 429 and 5xx are transient; a 4xx is not.
	if code, ok := providerStatusFromError(err); ok {
		return code == http.StatusTooManyRequests || code >= 500
	}
	return true
}

// providerStatusFromError extracts an HTTP status code from a provider error
// message of the form "...returned NNN..." or "...API error NNN...".
func providerStatusFromError(err error) (int, bool) {
	msg := err.Error()
	for _, marker := range []string{"returned ", "API error ", "status "} {
		i := strings.Index(msg, marker)
		if i < 0 {
			continue
		}
		rest := msg[i+len(marker):]
		n := 0
		for n < 3 && n < len(rest) && rest[n] >= '0' && rest[n] <= '9' {
			n++
		}
		if n == 0 {
			continue
		}
		if code, convErr := strconv.Atoi(rest[:n]); convErr == nil {
			return code, true
		}
	}
	return 0, false
}

// sleepWithContext waits for d and reports whether the wait completed. A
// cancelled context ends it early so a shutdown is never delayed by a backoff.
func sleepWithContext(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// StartDiscovery starts a new discovery job.
//
// Scope decides what is analysed. "documents" (the default) uses the ids in
// the request; "project" resolves the project's own newest documents
// server-side, so the "all documents" action cannot be turned into an
// arbitrary-id request. Project runs are capped by documentCap() and the
// response reports the project total, so a caller can tell the user the run
// covered a subset rather than silently skipping documents.
func (s *Service) StartDiscovery(ctx context.Context, projectID uuid.UUID, req *StartDiscoveryRequest) (*StartDiscoveryResponse, error) {
	// Set defaults
	if req.BatchSize <= 0 {
		req.BatchSize = s.batchSize()
	}
	if req.MinConfidence <= 0 {
		req.MinConfidence = 0.5
	}
	if req.MaxIterations <= 0 {
		req.MaxIterations = 3
	}

	scope := req.Scope
	if scope == "" {
		scope = DiscoveryScopeDocuments
	}
	trigger := req.Trigger
	if trigger == "" {
		trigger = DiscoveryTriggerManual
	}

	totalDocuments := 0
	switch scope {
	case DiscoveryScopeDocuments:
		if len(req.DocumentIDs) == 0 {
			return nil, apperror.New(400, "validation-failed", "document_ids is required when scope is \"documents\"").WithDetails(map[string]any{
				"document_ids": []string{"must contain at least one document id"},
			})
		}
		totalDocuments = len(req.DocumentIDs)
	case DiscoveryScopeProject:
		cap := s.documentCap()
		limit := req.Limit
		if limit <= 0 || limit > cap {
			limit = cap
		}
		ids, err := s.repo.ProjectDocumentIDs(ctx, projectID, limit)
		if err != nil {
			return nil, err
		}
		if len(ids) == 0 {
			return nil, apperror.New(400, "no-documents", "this project has no documents with content to analyse; sync a source or add a document first")
		}
		total, err := s.repo.CountProjectDocuments(ctx, projectID)
		if err != nil {
			return nil, err
		}
		req.DocumentIDs = ids
		totalDocuments = total
	default:
		return nil, apperror.New(400, "validation-failed", "scope must be \"documents\" or \"project\"").WithDetails(map[string]any{
			"scope": []string{"must be one of: documents, project"},
		})
	}

	// One run per project at a time: a second job would double the model spend
	// and race this one to finalise a pack over the same documents.
	//
	// A run is a goroutine, so a restart, deploy or crash mid-run leaves a
	// non-terminal row that nothing will ever advance. Refusing forever on that
	// row would dead-end the project (the exact class of bug this feature
	// removes), so a run that has reported no progress inside the stale window
	// is cancelled here and superseded. Progress updates touch updated_at, so a
	// live run keeps its claim.
	active, err := s.repo.ActiveJobForProject(ctx, projectID)
	if err != nil {
		return nil, err
	}
	if active != nil {
		if s.staleAfter <= 0 || time.Since(active.UpdatedAt) <= s.staleAfter {
			return nil, apperror.New(409, "discovery-in-progress", fmt.Sprintf("discovery job %s is already running for this project", active.ID)).WithDetails(map[string]any{
				"job_id": active.ID.String(),
			})
		}
		s.log.Warn("superseding a stalled discovery job",
			slog.String("stalled_job_id", active.ID.String()),
			slog.String("project_id", projectID.String()),
			slog.Time("last_progress", active.UpdatedAt),
			slog.Duration("stale_after", s.staleAfter))
		if err := s.repo.CancelStalledJob(ctx, active.ID); err != nil {
			return nil, err
		}
	}

	// Resolve org from project.
	orgID, err := s.repo.GetProjectOrgID(ctx, projectID)
	if err != nil {
		return nil, fmt.Errorf("StartDiscovery: resolve org: %w", err)
	}

	// Get KB purpose from project
	projectInfo, err := s.repo.GetProjectInfo(ctx, projectID)
	if err != nil {
		return nil, err
	}

	// Convert document IDs to strings for config
	docIDStrings := make([]string, len(req.DocumentIDs))
	for i, id := range req.DocumentIDs {
		docIDStrings[i] = id.String()
	}

	// Calculate total steps for progress tracking
	numBatches := (len(req.DocumentIDs) + req.BatchSize - 1) / req.BatchSize
	totalSteps := numBatches + 2 // batches + refinement + pack creation

	// Create job
	job := &DiscoveryJob{
		ID:             uuid.New(),
		OrganizationID: orgID,
		ProjectID:      projectID,
		Status:         StatusPending,
		Progress: JSONMap{
			"current_step": 0,
			"total_steps":  totalSteps,
			"message":      "Discovery job created, waiting to start...",
		},
		Config: JSONMap{
			"document_ids":          docIDStrings,
			"batch_size":            req.BatchSize,
			"min_confidence":        req.MinConfidence,
			"include_relationships": includeRelationshipsRequested(req),
			"max_iterations":        req.MaxIterations,
			"scope":                 scope,
			"trigger":               trigger,
			"document_count":        len(req.DocumentIDs),
			"total_documents":       totalDocuments,
		},
		// AppliedReport is non-nil on creation so the NOT NULL jsonb column
		// never receives a NULL from a nil map on insert.
		AppliedReport:           JSONMap{},
		KBPurpose:               projectInfo,
		DiscoveredTypes:         JSONArray{},
		DiscoveredRelationships: JSONArray{},
		CreatedAt:               time.Now(),
		UpdatedAt:               time.Now(),
	}

	if err := s.repo.Create(ctx, job); err != nil {
		// The pre-check above cannot stop two concurrent starts (an HTTP start
		// racing a sync delegation, or a double-submitted form): the database
		// enforces one non-terminal job per project with
		// uq_discovery_jobs_one_active, so a lost race surfaces here as a
		// unique violation and is reported exactly like the pre-check.
		if pgutils.IsUniqueViolation(err) {
			details := map[string]any{}
			if winner, activeErr := s.repo.ActiveJobForProject(ctx, projectID); activeErr == nil && winner != nil {
				details["job_id"] = winner.ID.String()
			}
			return nil, apperror.New(409, "discovery-in-progress", "another discovery job started for this project at the same time").WithDetails(details)
		}
		return nil, err
	}

	// Start processing asynchronously with both tenant ids: the model wrapper
	// needs project and org to record llm usage events.
	go s.processDiscoveryJob(discoveryRunContext(projectID, orgID), job.ID, projectID)

	return &StartDiscoveryResponse{
		JobID:          job.ID,
		DocumentCount:  len(req.DocumentIDs),
		TotalDocuments: totalDocuments,
	}, nil
}

// includeRelationshipsRequested resolves a start request's relationship flag.
// An omitted field means "yes" (#234): discovery of a document that names
// entities is expected to propose how they relate, and the web UI's discovery
// actions never set the field. An explicit false opts out.
func includeRelationshipsRequested(req *StartDiscoveryRequest) bool {
	if req == nil || req.IncludeRelationships == nil {
		return true
	}
	return *req.IncludeRelationships
}

// relationshipDiscoveryEnabled is the pipeline gate for the relationship phase:
// the job must have asked for relationships and there must be at least two
// types to relate.
func relationshipDiscoveryEnabled(requested bool, typeCount int) bool {
	return requested && typeCount > 1
}

// RetryDiscovery re-runs a terminal job over the same documents. The stored
// config is the source of truth for the document set, so a retry can never
// silently widen the original run's scope; only the batch size may be
// overridden. The new job is recorded as trigger=manual.
func (s *Service) RetryDiscovery(ctx context.Context, jobID uuid.UUID, req *RetryDiscoveryRequest) (*StartDiscoveryResponse, error) {
	job, err := s.requireJobAccess(ctx, jobID)
	if err != nil {
		return nil, err
	}
	if !IsTerminalStatus(job.Status) {
		return nil, apperror.New(409, "discovery-in-progress", fmt.Sprintf("discovery job %s is still %s; wait for it to finish or cancel it first", job.ID, job.Status)).
			WithDetails(map[string]any{"job_id": job.ID.String(), "status": job.Status})
	}

	cfg := jobConfigOf(job)
	docIDs := make([]uuid.UUID, 0, len(cfg.DocumentIDs))
	for _, raw := range cfg.DocumentIDs {
		id, err := uuid.Parse(raw)
		if err != nil {
			return nil, fmt.Errorf("retry discovery: stored document id %q is not a uuid: %w", raw, err)
		}
		docIDs = append(docIDs, id)
	}
	if len(docIDs) == 0 {
		return nil, apperror.New(400, "invalid-job", "discovery job has no stored document list; start a new run instead").
			WithDetails(map[string]any{"job_id": job.ID.String()})
	}

	startReq := &StartDiscoveryRequest{
		DocumentIDs:   docIDs,
		Scope:         DiscoveryScopeDocuments,
		BatchSize:     cfg.BatchSize,
		MinConfidence: cfg.MinConfidence,
		// The stored config already holds the resolved decision, so a retry
		// repeats the original run rather than re-deriving a default.
		IncludeRelationships: &cfg.IncludeRelationships,
		MaxIterations:        cfg.MaxIterations,
		Trigger:              DiscoveryTriggerManual,
	}
	if req != nil && req.BatchSize > 0 {
		startReq.BatchSize = req.BatchSize
	}
	return s.StartDiscovery(ctx, job.ProjectID, startReq)
}

// AutoDiscoveryEnabled reports whether a source sync should start discovery for
// this project. It implements sources.DiscoveryStarter's optional gate.
func (s *Service) AutoDiscoveryEnabled(ctx context.Context, projectID uuid.UUID) (bool, error) {
	return s.repo.AutoDiscoveryEnabled(ctx, projectID)
}

// PipelineMode reports the project's stored knowledge-pipeline mode. It
// implements sources.DiscoveryStarter's second gate: mode off means the project
// turned the pipeline off, so a sync must not enqueue discovery (#1584).
func (s *Service) PipelineMode(ctx context.Context, projectID uuid.UUID) (string, error) {
	return s.repo.PipelineMode(ctx, projectID)
}

// GetJobStatus retrieves the status of a discovery job
func (s *Service) GetJobStatus(ctx context.Context, jobID uuid.UUID) (*JobStatusResponse, error) {
	job, err := s.requireJobAccess(ctx, jobID)
	if err != nil {
		return nil, err
	}

	return &JobStatusResponse{
		ID:                      job.ID,
		Status:                  job.Status,
		Progress:                job.Progress,
		CreatedAt:               job.CreatedAt,
		StartedAt:               job.StartedAt,
		CompletedAt:             job.CompletedAt,
		ErrorMessage:            job.ErrorMessage,
		DiscoveredTypes:         job.DiscoveredTypes,
		DiscoveredRelationships: job.DiscoveredRelationships,
		SchemaID:                job.SchemaID,
		TraceID:                 job.TraceID,
		AutoApplied:             job.AutoApplied,
		AppliedReport:           job.AppliedReport,
	}, nil
}

// ListJobsForProject retrieves discovery jobs for a project
func (s *Service) ListJobsForProject(ctx context.Context, projectID uuid.UUID) ([]*JobListItem, error) {
	jobs, err := s.repo.ListByProject(ctx, projectID, 20)
	if err != nil {
		return nil, err
	}

	result := make([]*JobListItem, len(jobs))
	for i, job := range jobs {
		cfg := jobConfigOf(job)
		result[i] = &JobListItem{
			ID:                      job.ID,
			Status:                  job.Status,
			Progress:                job.Progress,
			CreatedAt:               job.CreatedAt,
			CompletedAt:             job.CompletedAt,
			ErrorMessage:            job.ErrorMessage,
			DiscoveredTypes:         job.DiscoveredTypes,
			DiscoveredRelationships: job.DiscoveredRelationships,
			SchemaID:                job.SchemaID,
			AutoApplied:             job.AutoApplied,
			AppliedReport:           job.AppliedReport,
			Trigger:                 cfg.Trigger,
			DocumentCount:           cfg.DocumentCount,
			TotalDocuments:          cfg.TotalDocuments,
			Cancellable:             IsCancellableStatus(job.Status),
		}
	}
	return result, nil
}

// jobConfigOf decodes a job's stored config, tolerating a legacy job whose
// config predates the scope/trigger fields (decoding yields zero values).
func jobConfigOf(job *DiscoveryJob) JobConfig {
	cfg := JobConfig{}
	if len(job.Config) == 0 {
		return cfg
	}
	raw, err := json.Marshal(job.Config)
	if err != nil {
		return cfg
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return cfg
	}
	return cfg
}

// CancelJob cancels a discovery job
func (s *Service) CancelJob(ctx context.Context, jobID uuid.UUID) error {
	if _, err := s.requireJobAccess(ctx, jobID); err != nil {
		return err
	}
	return s.repo.CancelJob(ctx, jobID)
}

// requireJobAccess fetches the job and asserts the authenticated caller is a
// member of the org owning the job's project. The job's project is resolved
// server-side (kb.discovery_jobs), never from a client-supplied value, so a
// caller addressing another project's job id can never self-satisfy the check
// (issue #913). Returns 404 when the job does not exist and 403 when the
// caller is not a member.
func (s *Service) requireJobAccess(ctx context.Context, jobID uuid.UUID) (*DiscoveryJob, error) {
	job, err := s.repo.GetByID(ctx, jobID)
	if err != nil {
		return nil, err
	}
	if err := auth.RequireProjectMembership(ctx, s.repo.db, job.ProjectID.String()); err != nil {
		return nil, err
	}
	return job, nil
}

// requireDraftPack refuses an in-place rewrite of a pack that has already been
// applied (pending_review = false). An applied discovered pack is the record of
// what was installed: the discovery refresh proves it still owns a materialised
// type by comparing the live row against this pack's declarations, so mutating
// those declarations in place would make every row the pack materialised look
// project-curated and stop it refreshing forever — the #1336 drift in the other
// direction (#1386). A pack still under review is a working draft and may be
// extended or enriched in place. The mode names the refused operation.
func requireDraftPack(pack *MemorySchema, mode string) error {
	if pack.PendingReview {
		return nil
	}
	// A direct, self-describing refusal built with apperror.New, which keeps the
	// apperror "Style A" ratchet (apps/server/scripts/lint-ratchet.sh) at its
	// pinned count.
	return apperror.New(http.StatusConflict, "pack_applied", fmt.Sprintf(
		"memory schema pack %s is applied (pending_review=false) and cannot be %sed in place: "+
			"an applied pack records what was installed, and discovery proves it still owns a "+
			"materialised type against these declarations — create a new pack instead",
		pack.ID, mode))
}

// FinalizeDiscovery finalizes discovery and creates/extends a memory schema
func (s *Service) FinalizeDiscovery(ctx context.Context, jobID, projectID uuid.UUID, req *FinalizeDiscoveryRequest) (*FinalizeDiscoveryResponse, error) {
	s.log.Info("finalizing discovery",
		slog.String("job_id", jobID.String()),
		slog.String("mode", req.Mode),
		slog.Int("types_count", len(req.IncludedTypes)),
		slog.Int("relationships_count", len(req.IncludedRelationships)))

	// Fetch the job (asserting the caller can address it) before validating the
	// request against its discovered candidates.
	job, err := s.requireJobAccess(ctx, jobID)
	if err != nil {
		return nil, fmt.Errorf("finalize: fetch job: %w", err)
	}
	// A cancelled or failed run has nothing to finalize: a pack built here would
	// be installed as the run's result, and the job would flip back to completed.
	if IsTerminalStatus(job.Status) && job.Status != StatusCompleted {
		return nil, errJobNotFinalisable
	}
	// Converge the request onto what the project already holds before it is
	// validated or built. The auto apply path resolves each type through the
	// semantic classifier, then the spelling/plural/synonym reconciler, then the
	// catalogue parent; finalize used to run only the last one, so a manual
	// finalize could install a type the run itself would have reused (#1620).
	// Relationship endpoints are converged by the same helper, because a pack
	// whose edge names a type it no longer declares cannot install.
	if len(req.IncludedTypes) > 0 || len(req.IncludedRelationships) > 0 {
		registered, current, stateErr := s.projectSchemaState(ctx, projectID)
		if stateErr != nil {
			return nil, fmt.Errorf("finalize: %w", stateErr)
		}
		// The classifier calls the model, which resolves credentials by project;
		// carry the project the way the other finalize LLM calls do.
		resolveCtx := auth.ContextWithProjectID(ctx, projectID.String())
		req.IncludedTypes, req.IncludedRelationships = s.resolveIncludedTypes(
			resolveCtx, registeredTypeNames(registered), current, req.IncludedTypes, req.IncludedRelationships)
	}

	// Validate includedTypes against discovered candidates. Resolution runs
	// first, so a request that named a spelling variant of a candidate is checked
	// under the name that will actually be installed.
	if len(job.DiscoveredTypes) > 0 {
		candidateNames := make(map[string]bool)
		for _, raw := range job.DiscoveredTypes {
			if m, ok := raw.(map[string]any); ok {
				if name, ok := m["type_name"].(string); ok {
					candidateNames[name] = true
				}
			}
		}
		var unknown []string
		for _, t := range req.IncludedTypes {
			if !candidateNames[t.TypeName] {
				unknown = append(unknown, t.TypeName)
			}
		}
		if len(unknown) > 0 {
			s.log.Warn("finalize: included types not in discovered candidates",
				slog.Any("unknown_types", unknown),
				slog.String("job_id", jobID.String()))
		}
	}

	// Build memory schema schemas
	objectTypeSchemas, uiConfigs := s.buildIncludedTypeSchemas(req.IncludedTypes)

	relationshipTypeSchemas := make(JSONMap)
	for _, rel := range req.IncludedRelationships {
		relationshipTypeSchemas[rel.RelationType] = map[string]any{
			"sourceTypes": []string{rel.SourceType},
			"targetTypes": []string{rel.TargetType},
			"cardinality": rel.Cardinality,
			"description": rel.Description,
		}
	}

	var schemaID uuid.UUID
	var message string
	// blockedTypes are the generated types the create_rich* resolution
	// refused to place. They travel back in the response, not only in a
	// candidate row: the caller asked for them, and until this field
	// existed the refusal was unreachable from every API, page and
	// command.
	var blockedTypes []BlockedGeneratedType

	if req.Mode == "create" {
		// Create new memory schema
		packID, err := s.repo.CreateInstalledMemorySchema(ctx, CreateMemorySchemaParams{
			Name:                    req.PackName,
			Version:                 "1.0.0",
			Description:             fmt.Sprintf("Discovery pack with %d types and %d relationships", len(req.IncludedTypes), len(req.IncludedRelationships)),
			Author:                  "Auto-Discovery System",
			ObjectTypeSchemas:       objectTypeSchemas,
			RelationshipTypeSchemas: relationshipTypeSchemas,
			UIConfigs:               uiConfigs,
			Source:                  "discovered",
			DiscoveryJobID:          &jobID,
			PendingReview:           false,
			ProjectID:               &projectID,
		})
		if err != nil {
			return nil, err
		}
		schemaID = packID
		message = fmt.Sprintf("Created new memory schema \"%s\" with %d types", req.PackName, len(req.IncludedTypes))
		s.log.Info("created new memory schema", slog.String("pack_id", packID.String()))

		// The pack and its project assignment were written by the same transaction
		// that proved the pack's type tree, so a failed install leaves neither
		// behind and a retry is not blocked by a unique name.

		// Generate extraction prompts (keywords, domain description) and write back to schema.
		discoveredTypes := includedTypesToDiscovered(req.IncludedTypes)
		discoveredRels := make([]DiscoveredRelationship, len(req.IncludedRelationships))
		for i, r := range req.IncludedRelationships {
			discoveredRels[i] = DiscoveredRelationship{
				SourceType:   r.SourceType,
				TargetType:   r.TargetType,
				RelationType: r.RelationType,
				Description:  r.Description,
				Cardinality:  r.Cardinality,
			}
		}
		// Generate extraction prompts — use a detached context with a generous timeout
		// so a slow LLM call does not cause the finalize-discovery request context to
		// expire, making the tool call appear to fail (which causes the agent to retry
		// and hit a unique-name constraint on the second attempt).
		// context.WithoutCancel preserves the parent trace context so OTel spans
		// from generateExtractionPrompts appear as children of the MCP tool span.
		promptCtx, promptCancel := context.WithTimeout(
			auth.ContextWithProjectID(context.WithoutCancel(ctx), projectID.String()),
			3*time.Minute,
		)
		defer promptCancel()
		// Use real project description as kbPurpose so extraction hints are grounded
		// in the KB's actual domain. Falls back to the generic string when project_info
		// is NULL (see GetProjectInfo). Previously this passed req.PackName which is
		// just a short schema name like "Friends Transcript" — not useful context.
		kbPurpose, _ := s.repo.GetProjectInfo(promptCtx, projectID)
		if prompts, promptErr := s.generateExtractionPrompts(promptCtx, discoveredTypes, discoveredRels, kbPurpose); promptErr != nil {
			s.log.Warn("failed to generate extraction prompts", slog.Any("err", promptErr))
		} else if prompts != nil {
			raw, _ := json.Marshal(prompts)
			if updateErr := s.repo.UpdateSchemaExtractionPrompts(promptCtx, packID, raw); updateErr != nil {
				s.log.Warn("failed to update extraction prompts", slog.Any("err", updateErr))
			}
		}
	} else if req.Mode == "extend" {
		// Extend existing pack with new types (agent-supplied, may still have null properties).
		if req.ExistingPackID == nil {
			return nil, apperror.ErrBadRequest.WithMessage("existingPackId is required for extend mode")
		}

		existingPack, err := s.repo.GetMemorySchema(ctx, *req.ExistingPackID)
		if err != nil {
			return nil, err
		}
		if err := requireDraftPack(existingPack, "extend"); err != nil {
			return nil, err
		}

		// Merge schemas — new type wins over existing when keys collide.
		mergedObjectSchemas := existingPack.ObjectTypeSchemas
		for k, v := range objectTypeSchemas {
			mergedObjectSchemas[k] = v
		}
		mergedRelSchemas := existingPack.RelationshipTypeSchemas
		for k, v := range relationshipTypeSchemas {
			mergedRelSchemas[k] = v
		}
		mergedUIConfigs := existingPack.UIConfigs
		for k, v := range uiConfigs {
			mergedUIConfigs[k] = v
		}

		if err := s.repo.UpdateMemorySchema(ctx, *req.ExistingPackID, mergedObjectSchemas, mergedRelSchemas, mergedUIConfigs); err != nil {
			return nil, err
		}

		schemaID = *req.ExistingPackID
		message = fmt.Sprintf("Extended memory schema with %d additional types", len(req.IncludedTypes))
		s.log.Info("extended memory schema", slog.String("pack_id", schemaID.String()))

		// Re-run extraction prompts so TypeHints reflect the updated type set.
		discoveredTypes := make([]DiscoveredType, len(req.IncludedTypes))
		for i, t := range req.IncludedTypes {
			discoveredTypes[i] = DiscoveredType{TypeName: t.TypeName, Description: t.Description}
		}
		// Add existing types not already covered.
		coveredNames := make(map[string]bool, len(req.IncludedTypes))
		for _, t := range req.IncludedTypes {
			coveredNames[t.TypeName] = true
		}
		for typeName := range mergedObjectSchemas {
			if !coveredNames[typeName] {
				discoveredTypes = append(discoveredTypes, DiscoveredType{TypeName: typeName})
			}
		}
		promptCtx, promptCancel := context.WithTimeout(
			auth.ContextWithProjectID(context.WithoutCancel(ctx), projectID.String()),
			3*time.Minute,
		)
		defer promptCancel()
		kbPurpose, _ := s.repo.GetProjectInfo(promptCtx, projectID)
		if prompts, promptErr := s.generateExtractionPrompts(promptCtx, discoveredTypes, nil, kbPurpose); promptErr != nil {
			s.log.Warn("failed to generate extraction prompts for extend", slog.Any("err", promptErr))
		} else if prompts != nil {
			raw, _ := json.Marshal(prompts)
			if updateErr := s.repo.UpdateSchemaExtractionPrompts(promptCtx, schemaID, raw); updateErr != nil {
				s.log.Warn("failed to update extraction prompts for extend", slog.Any("err", updateErr))
			}
		}

	} else if req.Mode == "enrich" {
		// Enrich existing schema: fill null property maps using the document as source.
		// The agent passes empty included_types — server loads existing types and enriches them.
		if req.ExistingPackID == nil {
			return nil, apperror.ErrBadRequest.WithMessage("existingPackId is required for enrich mode")
		}

		existingPack, err := s.repo.GetMemorySchema(ctx, *req.ExistingPackID)
		if err != nil {
			return nil, err
		}
		if err := requireDraftPack(existingPack, "enrich"); err != nil {
			return nil, err
		}

		kbPurpose, _ := s.repo.GetProjectInfo(ctx, projectID)
		docText := s.loadDocumentText(ctx, req.DocumentID)

		llm, llmErr := s.modelFactory.CreateModel(auth.ContextWithProjectID(ctx, projectID.String()))
		if llmErr != nil {
			s.log.Warn("enrich: could not create LLM model, skipping property enrichment", slog.Any("err", llmErr))
		} else {
			// A closed schema answer, not an analysis of it: see
			// adk.DisableThinking. This path caps output at 4096 tokens, so a
			// reasoning pass would eat the schema itself.
			adk.DisableThinking(llm)
			enriched, enrichErr := extraction.EnrichSchemaProperties(ctx, docText, kbPurpose, existingPack.ObjectTypeSchemas, llm)
			if enrichErr != nil {
				s.log.Warn("enrich: property enrichment failed, using existing schema", slog.Any("err", enrichErr))
			} else {
				existingPack.ObjectTypeSchemas = enriched
			}
		}

		// Also merge any additional types the agent may have supplied.
		for k, v := range objectTypeSchemas {
			existingPack.ObjectTypeSchemas[k] = v
		}

		// Also generate relationship types if the existing schema has none.
		if len(existingPack.RelationshipTypeSchemas) == 0 && llmErr == nil {
			typeNames := make([]string, 0, len(existingPack.ObjectTypeSchemas))
			for k := range existingPack.ObjectTypeSchemas {
				typeNames = append(typeNames, k)
			}
			if relSchemas, relErr := extraction.GenerateRelationshipsFromSchema(ctx, docText, kbPurpose, typeNames, llm); relErr != nil {
				s.log.Warn("enrich: relationship generation failed, continuing without rels", slog.Any("err", relErr))
			} else {
				existingPack.RelationshipTypeSchemas = relSchemas
			}
		}

		if err := s.repo.UpdateMemorySchema(ctx, *req.ExistingPackID, existingPack.ObjectTypeSchemas,
			existingPack.RelationshipTypeSchemas, existingPack.UIConfigs); err != nil {
			return nil, err
		}
		schemaID = *req.ExistingPackID
		message = fmt.Sprintf("Enriched memory schema with property descriptions for %d types", len(existingPack.ObjectTypeSchemas))
		s.log.Info("enriched memory schema", slog.String("pack_id", schemaID.String()))

		// Re-run extraction prompts with full type context.
		discoveredTypes := make([]DiscoveredType, 0, len(existingPack.ObjectTypeSchemas))
		for typeName, raw := range existingPack.ObjectTypeSchemas {
			desc := ""
			if m, ok := raw.(map[string]any); ok {
				desc, _ = m["description"].(string)
			}
			discoveredTypes = append(discoveredTypes, DiscoveredType{TypeName: typeName, Description: desc})
		}
		promptCtx, promptCancel := context.WithTimeout(
			auth.ContextWithProjectID(context.WithoutCancel(ctx), projectID.String()),
			3*time.Minute,
		)
		defer promptCancel()
		kbPurposePrompt, _ := s.repo.GetProjectInfo(promptCtx, projectID)
		if prompts, promptErr := s.generateExtractionPrompts(promptCtx, discoveredTypes, nil, kbPurposePrompt); promptErr != nil {
			s.log.Warn("enrich: failed to generate extraction prompts", slog.Any("err", promptErr))
		} else if prompts != nil {
			raw, _ := json.Marshal(prompts)
			if updateErr := s.repo.UpdateSchemaExtractionPrompts(promptCtx, schemaID, raw); updateErr != nil {
				s.log.Warn("enrich: failed to update extraction prompts", slog.Any("err", updateErr))
			}
		}

	} else if req.Mode == "create_rich" {
		// Generate a fresh schema with full property descriptions from document content.
		// The agent passes empty included_types — server generates types+properties via LLM.
		kbPurpose, _ := s.repo.GetProjectInfo(ctx, projectID)
		docText := s.loadDocumentText(ctx, req.DocumentID)

		llm, llmErr := s.modelFactory.CreateModel(auth.ContextWithProjectID(ctx, projectID.String()))
		if llmErr != nil {
			return nil, fmt.Errorf("create_rich: could not create LLM model: %w", llmErr)
		}
		// A closed schema answer, not an analysis of it (#1833).
		adk.DisableThinking(llm)
		generated, genErr := extraction.GenerateSchemaFromDocument(ctx, docText, kbPurpose, llm)
		if genErr != nil {
			return nil, fmt.Errorf("create_rich: schema generation failed: %w", genErr)
		}
		// Also merge any types the agent explicitly supplied (optional).
		for k, v := range objectTypeSchemas {
			generated[k] = v
		}

		// Receive the project's existing types and resolve every generated type
		// through the discovery run's pass before the pack is written: a generated
		// name the project already holds reuses its stored edge, and a type that
		// cannot be placed is recorded instead of installed as a root child.
		resolution, resolveErr := s.resolveGeneratedPack(ctx, projectID, generated, uiConfigs)
		if resolveErr != nil {
			return nil, fmt.Errorf("create_rich: %w", resolveErr)
		}
		s.recordCandidateExtensions(ctx, jobID, resolution.Extensions)
		s.recordBlockedGeneratedTypes(ctx, jobID, resolution.Blocked)
		blockedTypes = resolution.Blocked
		generated, uiConfigs = resolution.ObjectTypeSchemas, resolution.UIConfigs
		relationshipTypeSchemas = resolveGeneratedRelationships(relationshipTypeSchemas, resolution.Renames)

		packID, err := s.repo.CreateInstalledMemorySchema(ctx, CreateMemorySchemaParams{
			Name:                    req.PackName,
			Version:                 "1.0.0",
			Description:             fmt.Sprintf("Enriched discovery pack with %d types", len(generated)),
			Author:                  "Auto-Discovery System",
			ObjectTypeSchemas:       generated,
			RelationshipTypeSchemas: relationshipTypeSchemas,
			UIConfigs:               uiConfigs,
			Source:                  "discovered",
			DiscoveryJobID:          &jobID,
			PendingReview:           richFinalizePendingReview,
			ProjectID:               &projectID,
		})
		if err != nil {
			return nil, err
		}
		schemaID = packID
		message = fmt.Sprintf("Created enriched schema \"%s\" with %d types", req.PackName, len(generated)) +
			blockedTypesMessageSuffix(blockedTypes)
		s.log.Info("created enriched memory schema", slog.String("pack_id", packID.String()))

		// Generate extraction prompts from the generated types.
		discoveredTypes := make([]DiscoveredType, 0, len(generated))
		for typeName, raw := range generated {
			desc := ""
			if m, ok := raw.(map[string]any); ok {
				desc, _ = m["description"].(string)
			}
			discoveredTypes = append(discoveredTypes, DiscoveredType{TypeName: typeName, Description: desc})
		}
		promptCtx, promptCancel := context.WithTimeout(
			auth.ContextWithProjectID(context.WithoutCancel(ctx), projectID.String()),
			3*time.Minute,
		)
		defer promptCancel()
		if prompts, promptErr := s.generateExtractionPrompts(promptCtx, discoveredTypes, nil, kbPurpose); promptErr != nil {
			s.log.Warn("create_rich: failed to generate extraction prompts", slog.Any("err", promptErr))
		} else if prompts != nil {
			raw, _ := json.Marshal(prompts)
			if updateErr := s.repo.UpdateSchemaExtractionPrompts(promptCtx, packID, raw); updateErr != nil {
				s.log.Warn("create_rich: failed to update extraction prompts", slog.Any("err", updateErr))
			}
		}

	} else if req.Mode == "create_rich_combined" {
		// Variant A: generate object types AND relationship types in ONE LLM call.
		// More efficient (single round-trip); LLM has full context to coherently design
		// both entity properties and edge types together.
		kbPurpose, _ := s.repo.GetProjectInfo(ctx, projectID)
		docText := s.loadDocumentText(ctx, req.DocumentID)

		llm, llmErr := s.modelFactory.CreateModel(auth.ContextWithProjectID(ctx, projectID.String()))
		if llmErr != nil {
			return nil, fmt.Errorf("create_rich_combined: could not create LLM model: %w", llmErr)
		}
		// One closed JSON answer for object and relationship types together
		// (#1833): this is exactly the prompt shape discovery lost its budget to.
		adk.DisableThinking(llm)
		generated, genErr := extraction.GenerateSchemaWithRelationships(ctx, docText, kbPurpose, llm)
		if genErr != nil {
			return nil, fmt.Errorf("create_rich_combined: schema generation failed: %w", genErr)
		}
		// Merge any explicitly supplied types from the agent.
		for k, v := range objectTypeSchemas {
			generated.ObjectTypes[k] = v
		}
		for k, v := range relationshipTypeSchemas {
			generated.RelationshipTypes[k] = v
		}

		// Same resolution pass as create_rich: reuse a type the project already
		// holds under its stored edge, and record what cannot be placed.
		resolution, resolveErr := s.resolveGeneratedPack(ctx, projectID, generated.ObjectTypes, uiConfigs)
		if resolveErr != nil {
			return nil, fmt.Errorf("create_rich_combined: %w", resolveErr)
		}
		s.recordCandidateExtensions(ctx, jobID, resolution.Extensions)
		s.recordBlockedGeneratedTypes(ctx, jobID, resolution.Blocked)
		blockedTypes = resolution.Blocked
		generated.ObjectTypes, uiConfigs = resolution.ObjectTypeSchemas, resolution.UIConfigs
		generated.RelationshipTypes = resolveGeneratedRelationships(generated.RelationshipTypes, resolution.Renames)

		packID, err := s.repo.CreateInstalledMemorySchema(ctx, CreateMemorySchemaParams{
			Name:                    req.PackName,
			Version:                 "1.0.0",
			Description:             fmt.Sprintf("Combined-enriched schema with %d types, %d rel types", len(generated.ObjectTypes), len(generated.RelationshipTypes)),
			Author:                  "Auto-Discovery System",
			ObjectTypeSchemas:       generated.ObjectTypes,
			RelationshipTypeSchemas: generated.RelationshipTypes,
			UIConfigs:               uiConfigs,
			Source:                  "discovered",
			DiscoveryJobID:          &jobID,
			PendingReview:           richFinalizePendingReview,
			ProjectID:               &projectID,
		})
		if err != nil {
			return nil, err
		}
		schemaID = packID
		message = fmt.Sprintf("Created combined-enriched schema \"%s\" with %d types, %d rel types",
			req.PackName, len(generated.ObjectTypes), len(generated.RelationshipTypes)) +
			blockedTypesMessageSuffix(blockedTypes)
		s.log.Info("created combined-enriched memory schema", slog.String("pack_id", packID.String()))

		discoveredTypes := make([]DiscoveredType, 0, len(generated.ObjectTypes))
		for typeName, raw := range generated.ObjectTypes {
			desc := ""
			if m, ok := raw.(map[string]any); ok {
				desc, _ = m["description"].(string)
			}
			discoveredTypes = append(discoveredTypes, DiscoveredType{TypeName: typeName, Description: desc})
		}
		promptCtx, promptCancel := context.WithTimeout(
			auth.ContextWithProjectID(context.WithoutCancel(ctx), projectID.String()),
			3*time.Minute,
		)
		defer promptCancel()
		if prompts, promptErr := s.generateExtractionPrompts(promptCtx, discoveredTypes, nil, kbPurpose); promptErr != nil {
			s.log.Warn("create_rich_combined: failed to generate extraction prompts", slog.Any("err", promptErr))
		} else if prompts != nil {
			raw, _ := json.Marshal(prompts)
			if updateErr := s.repo.UpdateSchemaExtractionPrompts(promptCtx, packID, raw); updateErr != nil {
				s.log.Warn("create_rich_combined: failed to update extraction prompts", slog.Any("err", updateErr))
			}
		}

	} else if req.Mode == "create_rich_sequential" {
		// Variant B: generate object types first, THEN relationship types in a second LLM call.
		// Second call uses actual type names so edges reference concrete types, not hypothetical ones.
		kbPurpose, _ := s.repo.GetProjectInfo(ctx, projectID)
		docText := s.loadDocumentText(ctx, req.DocumentID)

		llm, llmErr := s.modelFactory.CreateModel(auth.ContextWithProjectID(ctx, projectID.String()))
		if llmErr != nil {
			return nil, fmt.Errorf("create_rich_sequential: could not create LLM model: %w", llmErr)
		}
		// Both calls below ask for closed schema JSON on the same model
		// instance, so one opt-out covers them (#1833).
		adk.DisableThinking(llm)

		// Call 1: object types with properties.
		generatedObjects, genErr := extraction.GenerateSchemaFromDocument(ctx, docText, kbPurpose, llm)
		if genErr != nil {
			return nil, fmt.Errorf("create_rich_sequential: object schema generation failed: %w", genErr)
		}
		for k, v := range objectTypeSchemas {
			generatedObjects[k] = v
		}

		// Call 2: relationship types using the actual object type names as anchors.
		typeNames := make([]string, 0, len(generatedObjects))
		for k := range generatedObjects {
			typeNames = append(typeNames, k)
		}
		generatedRels, relErr := extraction.GenerateRelationshipsFromSchema(ctx, docText, kbPurpose, typeNames, llm)
		if relErr != nil {
			s.log.Warn("create_rich_sequential: relationship generation failed, continuing without rels", slog.Any("err", relErr))
			generatedRels = make(JSONMap)
		}
		for k, v := range relationshipTypeSchemas {
			generatedRels[k] = v
		}

		// Same resolution pass as create_rich: reuse a type the project already
		// holds under its stored edge, and record what cannot be placed.
		resolution, resolveErr := s.resolveGeneratedPack(ctx, projectID, generatedObjects, uiConfigs)
		if resolveErr != nil {
			return nil, fmt.Errorf("create_rich_sequential: %w", resolveErr)
		}
		s.recordCandidateExtensions(ctx, jobID, resolution.Extensions)
		s.recordBlockedGeneratedTypes(ctx, jobID, resolution.Blocked)
		blockedTypes = resolution.Blocked
		generatedObjects, uiConfigs = resolution.ObjectTypeSchemas, resolution.UIConfigs
		generatedRels = resolveGeneratedRelationships(generatedRels, resolution.Renames)

		packID, err := s.repo.CreateInstalledMemorySchema(ctx, CreateMemorySchemaParams{
			Name:                    req.PackName,
			Version:                 "1.0.0",
			Description:             fmt.Sprintf("Sequential-enriched schema with %d types, %d rel types", len(generatedObjects), len(generatedRels)),
			Author:                  "Auto-Discovery System",
			ObjectTypeSchemas:       generatedObjects,
			RelationshipTypeSchemas: generatedRels,
			UIConfigs:               uiConfigs,
			Source:                  "discovered",
			DiscoveryJobID:          &jobID,
			PendingReview:           richFinalizePendingReview,
			ProjectID:               &projectID,
		})
		if err != nil {
			return nil, err
		}
		schemaID = packID
		message = fmt.Sprintf("Created sequential-enriched schema \"%s\" with %d types, %d rel types",
			req.PackName, len(generatedObjects), len(generatedRels)) +
			blockedTypesMessageSuffix(blockedTypes)
		s.log.Info("created sequential-enriched memory schema", slog.String("pack_id", packID.String()))

		discoveredTypes := make([]DiscoveredType, 0, len(generatedObjects))
		for typeName, raw := range generatedObjects {
			desc := ""
			if m, ok := raw.(map[string]any); ok {
				desc, _ = m["description"].(string)
			}
			discoveredTypes = append(discoveredTypes, DiscoveredType{TypeName: typeName, Description: desc})
		}
		promptCtx, promptCancel := context.WithTimeout(
			auth.ContextWithProjectID(context.WithoutCancel(ctx), projectID.String()),
			3*time.Minute,
		)
		defer promptCancel()
		if prompts, promptErr := s.generateExtractionPrompts(promptCtx, discoveredTypes, nil, kbPurpose); promptErr != nil {
			s.log.Warn("create_rich_sequential: failed to generate extraction prompts", slog.Any("err", promptErr))
		} else if prompts != nil {
			raw, _ := json.Marshal(prompts)
			if updateErr := s.repo.UpdateSchemaExtractionPrompts(promptCtx, packID, raw); updateErr != nil {
				s.log.Warn("create_rich_sequential: failed to update extraction prompts", slog.Any("err", updateErr))
			}
		}

	} else {
		return nil, apperror.ErrBadRequest.WithMessage("mode must be one of: create, extend, enrich, create_rich, create_rich_combined, create_rich_sequential")
	}

	// Update discovery job. The write is fenced, so a job cancelled while this
	// call was building its pack keeps its cancelled status.
	if err := s.repo.SetJobMemorySchema(ctx, jobID, schemaID); err != nil {
		if errors.Is(err, ErrJobNoLongerActive) {
			return nil, errJobNotFinalisable
		}
		return nil, err
	}

	return &FinalizeDiscoveryResponse{
		SchemaID:     schemaID,
		Message:      message,
		BlockedTypes: blockedTypes,
	}, nil
}

// processDiscoveryJob runs the discovery job in the background
func (s *Service) processDiscoveryJob(ctx context.Context, jobID, projectID uuid.UUID) {
	// Root the whole run in one trace so every LLM call this job makes nests
	// under it and is retrievable by a single trace id. The goroutine was seeded
	// with context.Background(), so this span is the trace root; it is persisted
	// on the job row for the admin surface.
	ctx, span := tracing.Start(ctx, "discovery.run",
		attribute.String("memory.job.id", jobID.String()),
		attribute.String("memory.project.id", projectID.String()),
	)
	defer span.End()
	if sc := span.SpanContext(); sc.IsValid() && sc.TraceID().IsValid() {
		traceID := sc.TraceID().String()
		if err := s.repo.SetTraceID(ctx, jobID, traceID); err != nil {
			s.log.Warn("failed to persist trace id on discovery job",
				slog.String("job_id", jobID.String()), logger.Error(err))
		}
	}

	s.log.Info("starting discovery job", slog.String("job_id", jobID.String()), slog.String("project_id", projectID.String()))

	// Update status to analyzing. A job cancelled between the start request and
	// this goroutine running is already terminal, so the transition refuses and
	// the run stops without spending a model call.
	if !s.transitionStatus(ctx, jobID, StatusAnalyzingDocuments) {
		return
	}
	if err := s.repo.MarkStarted(ctx, jobID); err != nil {
		if errors.Is(err, ErrJobNoLongerActive) {
			s.log.Info("discovery job was cancelled before it started; nothing to do",
				slog.String("job_id", jobID.String()))
			return
		}
		s.log.Error("failed to mark job started", logger.Error(err))
		return
	}

	// Get job to access config
	job, err := s.repo.GetByID(ctx, jobID)
	if err != nil {
		s.handleJobError(ctx, jobID, err)
		return
	}

	// Parse config
	configBytes, _ := json.Marshal(job.Config)
	var config JobConfig
	if err := json.Unmarshal(configBytes, &config); err != nil {
		s.handleJobError(ctx, jobID, fmt.Errorf("invalid job config: %w", err))
		return
	}

	// Parse document IDs
	documentIDs := make([]uuid.UUID, 0, len(config.DocumentIDs))
	for _, idStr := range config.DocumentIDs {
		id, err := uuid.Parse(idStr)
		if err != nil {
			s.handleJobError(ctx, jobID, fmt.Errorf("invalid document ID: %s", idStr))
			return
		}
		documentIDs = append(documentIDs, id)
	}

	// Fetch the project's existing types up front so the discovery prompt can
	// tell the model to reuse a name for the same concept instead of minting a
	// near duplicate (e.g. "Person" beside "Character") that would split the
	// graph. The registered read carries each type's parent so the prompt can
	// show where an existing type already sits in the project's tree.
	existingTypes := []ExistingType{}
	if registered, err := s.repo.RegisteredTypes(ctx, projectID); err == nil {
		if current, err := s.repo.CurrentDiscoveredSchema(ctx, projectID); err == nil {
			existingTypes = buildExistingTypes(registered, current)
		}
	}

	// Step 1: Batch documents
	batches := s.batchDocuments(documentIDs, config.BatchSize)
	s.log.Info("processing batches", slog.Int("batch_count", len(batches)))

	// Step 2: Extract types from each batch
	if !s.transitionStatus(ctx, jobID, StatusExtractingTypes) {
		return
	}

	successfulBatches := 0
	failedBatches := 0
	var batchErrors []string
	truncationStats := &discoveryTruncationStats{}

	for i, batch := range batches {
		// A cancel (or a takeover after the process stalled) is only visible
		// between batches; stopping here is what makes the card's Cancel action
		// end the run instead of just freeing the slot.
		if !s.runIsActive(ctx, jobID) {
			return
		}
		batchNum := i + 1
		s.updateProgress(ctx, jobID, batchNum, len(batches)+2, fmt.Sprintf("Analyzing batch %d/%d...", batchNum, len(batches)))

		batchCtx, batchSpan := tracing.Start(ctx, "discovery.batch",
			attribute.Int("memory.batch.number", batchNum),
			attribute.Int("memory.batch.documents", len(batch)),
		)
		if err := s.extractTypesFromBatch(batchCtx, jobID, batch, batchNum, job.KBPurpose, s.defaultTypeBudget(), existingTypes, truncationStats); err != nil {
			failedBatches++
			batchErrors = append(batchErrors, fmt.Sprintf("Batch %d: %v", batchNum, err))
			s.log.Error("batch extraction failed", slog.Int("batch", batchNum), logger.Error(err))
			batchSpan.RecordError(err)
			batchSpan.SetStatus(codes.Error, err.Error())
			// Continue with other batches
		} else {
			successfulBatches++
		}
		batchSpan.End()
	}

	// If ALL batches failed, fail the entire job
	if failedBatches > 0 && successfulBatches == 0 {
		errorMsg := fmt.Sprintf("All %d batches failed. Errors: %s", failedBatches, strings.Join(batchErrors, "; "))
		s.handleJobError(ctx, jobID, fmt.Errorf("%s", errorMsg))
		return
	}

	// Step 3: Refine and merge types
	if !s.transitionStatus(ctx, jobID, StatusRefiningSchemas) {
		return
	}
	s.updateProgress(ctx, jobID, len(batches)+1, len(batches)+2, "Refining discovered types and merging duplicates...")

	refinedTypes, err := s.refineAndMergeTypes(ctx, jobID, config.MinConfidence)
	if err != nil {
		s.handleJobError(ctx, jobID, err)
		return
	}

	// Converge on the project's existing names before the relationship phase, not
	// after it: the relationship prompt lists the discovered types (their names,
	// descriptions and properties are the evidence that links two types) and the
	// edges it returns name those types, so a near-duplicate the classifier is
	// about to merge (Employee -> Person) would otherwise be offered as a distinct
	// type and installed as a distinct relationship endpoint.
	//
	// Reading the project's registered types and its current discovered pack is
	// also what the reconcile below needs, so one read serves both.
	registeredTypes, currentSchema, err := s.projectSchemaState(ctx, projectID)
	if err != nil {
		s.handleJobError(ctx, jobID, err)
		return
	}

	// Semantic merge: map discovered types onto existing project types by
	// embedding similarity, so discovery converges without a hardcoded synonym
	// table. Best-effort and nil-safe. It is handed names, not rows: the
	// classifier compares names, and its prompt has never carried a parent hint.
	// A partial alignment is collected into the job warning recorded below, so a
	// run that could not classify every type does not read as a clean success.
	var runWarnings []string
	refinedTypes, typeWarning := s.mergeSemanticallySimilarTypesWithWarning(ctx, refinedTypes, registeredTypeNames(registeredTypes), currentSchema)
	if typeWarning != "" {
		runWarnings = append(runWarnings, typeWarning)
	}

	// Step 4: Discover relationships (if enabled and we have types)
	var relationships []DiscoveredRelationship
	// relationshipWarning records a relationship phase that lost edges, so a run
	// that completed without them does not read as a clean success. It is
	// persisted on the job, because a log line is not visible to the person
	// reviewing the pack.
	var relationshipWarning string
	if relationshipDiscoveryEnabled(config.IncludeRelationships, len(refinedTypes)) {
		relationships, err = s.discoverRelationships(ctx, jobID, refinedTypes, job.KBPurpose)
		if err != nil {
			// Partial results are kept: the type list is the job's primary
			// output and a failed relationship group must not discard the edges
			// the other groups found. The error still names what was lost.
			//
			logMessage, warning := describeRelationshipFailure(err)
			s.log.Warn(logMessage, logger.Error(err), slog.Int("relationships", len(relationships)))
			relationshipWarning = warning
			err = nil
		}
		// Symmetric with refineAndMergeTypes: a relationship the model is not
		// confident about is not grounded enough to auto-apply, so it is left
		// out of the refined output rather than installed as fact.
		relationships = filterRelationshipsByConfidence(relationships, config.MinConfidence)
		// Snap invented edge names onto the catalog relationship vocabulary.
		relationships = s.normalizeRelationshipTypes(relationships)
	}

	// Step 5: Create memory schema
	if len(refinedTypes) == 0 {
		s.handleJobError(ctx, jobID, fmt.Errorf("no entity types were discovered in these documents; add documents with substantive entities or choose a different model"))
		return
	}

	// Entering creating_pack is the pack-creation gate: the transition is fenced
	// by the job's status, so a run that was cancelled or superseded can no
	// longer create a pack another run would then duplicate.
	if !s.transitionStatus(ctx, jobID, StatusCreatingPack) {
		return
	}
	s.updateProgress(ctx, jobID, len(batches)+2, len(batches)+2, "Creating memory schema from discovered types...")

	// Reconcile against the project's registered types and its current
	// discovered pack before writing: the same corpus (and case/plural/synonym
	// variants of the same type) must converge on one type set, not append a new
	// near-identical schema version every run.
	// Re-read immediately before the write. The pack upsert is a
	// read-modify-write and re-reads only the pending row's id, so a pack applied
	// while the relationship phase was running would otherwise be replaced from
	// the pre-apply snapshot taken above. A type installed in that window must
	// also stop discovery from declaring a parent for it.
	registeredTypes, currentSchema, err = s.projectSchemaState(ctx, projectID)
	if err != nil {
		s.handleJobError(ctx, jobID, err)
		return
	}

	reconciled := s.reconcileDiscoveredSchema(registeredTypes, currentSchema, refinedTypes, relationships)
	refinedTypes = reconciled.Types
	relationships = reconciled.Relationships

	// Convert reconciled types and relationships to JSONArray for storage
	typesArray := make(JSONArray, len(refinedTypes))
	for i, t := range refinedTypes {
		typesArray[i] = discoveredTypeJSON(t)
	}

	relsArray := make(JSONArray, len(relationships))
	for i, r := range relationships {
		relsArray[i] = map[string]any{
			"source_type":   r.SourceType,
			"target_type":   r.TargetType,
			"relation_type": r.RelationType,
			"description":   r.Description,
			"confidence":    r.Confidence,
			"cardinality":   r.Cardinality,
		}
	}

	// Create or update the project's ONE current discovered schema. On a repeat
	// run the existing pending pack is updated in place, so graph_schemas does
	// not grow a new "Discovered Types - <timestamp>" row per discovery.
	timestamp := time.Now().Format("2006-01-02-15-04-05")
	packName := fmt.Sprintf("Discovered Types - %s", timestamp)

	schemaID, createdSchema, err := s.repo.UpsertDiscoveredMemorySchema(ctx, CreateMemorySchemaParams{
		Name:                    packName,
		Version:                 "1.0.0",
		Description:             fmt.Sprintf("Auto-discovered types from %d entities", len(refinedTypes)),
		Author:                  "Auto-Discovery System",
		ObjectTypeSchemas:       reconciled.ObjectTypeSchemas,
		RelationshipTypeSchemas: reconciled.RelationshipTypeSchemas,
		UIConfigs:               reconciled.UIConfigs,
		Source:                  "discovered",
		DiscoveryJobID:          &jobID,
		PendingReview:           true,
		ProjectID:               &projectID,
	})
	if err != nil {
		s.handleJobError(ctx, jobID, err)
		return
	}
	// A proposal refused as a redefinition is reported as a candidate extension of
	// the registered type it resolved to. The pack still carries the registered
	// definition, so installing it is a refresh rather than a widening (task 5.4).
	s.recordCandidateExtensions(ctx, jobID, reconciled.Extensions)
	s.log.Info("reconciled discovered schema",
		slog.String("job_id", jobID.String()),
		slog.String("pack_id", schemaID.String()),
		slog.Bool("created", createdSchema),
		slog.Int("types_count", len(refinedTypes)))

	// Phase 7: Generate SchemaExtractionPrompts and write back to the schema.
	// Skip the LLM call when the stored hints already match this run's schema:
	// a repeat discovery over an unchanged type/relationship set would otherwise
	// pay for regenerating identical guidance.
	fingerprint := extractionPromptsFingerprint(refinedTypes, relationships, job.KBPurpose)
	reusePrompts := false
	if existing, readErr := s.repo.GetSchemaExtractionPrompts(ctx, schemaID); readErr == nil && len(existing) > 0 {
		var cached extractionPrompts
		if json.Unmarshal(existing, &cached) == nil && cached.Fingerprint == fingerprint {
			reusePrompts = true
		}
	}
	if reusePrompts {
		s.log.Info("reusing stored extraction prompts (schema unchanged)",
			slog.String("job_id", jobID.String()))
	} else if prompts, promptErr := s.generateExtractionPrompts(ctx, refinedTypes, relationships, job.KBPurpose); promptErr != nil {
		s.log.Warn("failed to generate extraction prompts, continuing", slog.String("error", promptErr.Error()))
	} else if prompts != nil {
		if raw, merr := json.Marshal(prompts); merr == nil {
			if updateErr := s.repo.UpdateSchemaExtractionPrompts(ctx, schemaID, raw); updateErr != nil {
				s.log.Warn("failed to save extraction prompts", slog.String("error", updateErr.Error()))
			}
		}
	}

	// Record what was lost before the job completes: the completion write is the
	// last one, so this is the only point where a warning survives on a finished
	// job. The types and the pack are still the run's result — failing the job
	// would discard them — but "completed" no longer implies nothing was lost.
	// Both a partial type alignment and a partial relationship phase land here;
	// one progress key carries them, so they are joined rather than overwriting
	// each other.
	if relationshipWarning != "" {
		runWarnings = append(runWarnings, relationshipWarning)
	}
	// A relationship the merge dropped to keep one type directional is reported
	// too: the reviewer is looking at a pack that does not carry every edge the
	// model proposed (#1797).
	runWarnings = append(runWarnings, reconciled.Warnings...)
	if truncationStats.hasTruncations() {
		s.log.Warn("discovery type calls were truncated",
			slog.String("job_id", jobID.String()),
			slog.Int("truncated_calls", truncationStats.TruncatedCalls),
			slog.Int("types_lost_to_repair", truncationStats.TypesLostToRepair))
	}
	if len(runWarnings) > 0 || truncationStats.hasTruncations() {
		s.recordJobOutcome(ctx, jobID, strings.Join(runWarnings, "; "), truncationStats.progressJSON())
	}

	// Step 6: Complete. This write is fenced too: if the job was cancelled while
	// the pack was being created, it stays cancelled and the pack stays in
	// pending review (inert — it grants no compiled types until installed).
	if err := s.repo.MarkCompleted(ctx, jobID, &schemaID, typesArray, relsArray); err != nil {
		if errors.Is(err, ErrJobNoLongerActive) {
			s.log.Warn("discovery job was cancelled while creating its pack; leaving the pack pending review",
				slog.String("job_id", jobID.String()),
				slog.String("pack_id", schemaID.String()))
			return
		}
		s.handleJobError(ctx, jobID, err)
		return
	}

	// Auto-apply (pipeline_mode=auto): gate and install the reconciled pack, or
	// record why it was declined. Best-effort; never fails the completed job.
	s.maybeAutoApply(ctx, projectID, jobID, schemaID, refinedTypes, registeredTypeNames(registeredTypes))

	// Auto-ingest (pipeline_mode=auto): extract any never-extracted documents so
	// a new document whose types all already exist still reaches the graph even
	// though auto-apply declines (no schema change → no backfill).
	s.maybeAutoIngest(ctx, projectID)

	s.log.Info("discovery job completed",
		slog.String("job_id", jobID.String()),
		slog.String("pack_id", schemaID.String()),
		slog.Int("types_count", len(refinedTypes)),
		slog.Int("relationships_count", len(relationships)))
}

// batchDocuments splits document IDs into batches
func (s *Service) batchDocuments(documentIDs []uuid.UUID, batchSize int) [][]uuid.UUID {
	var batches [][]uuid.UUID
	for i := 0; i < len(documentIDs); i += batchSize {
		end := i + batchSize
		if end > len(documentIDs) {
			end = len(documentIDs)
		}
		batches = append(batches, documentIDs[i:end])
	}
	return batches
}

// discoveryRetrySmaller reports whether a failed batch should be retried with
// fewer documents. Only truncation benefits from splitting; other parse
// failures would fail the same way on a smaller batch.
func discoveryRetrySmaller(callErr error, docCount, typeCount int) bool {
	return errors.Is(callErr, ErrOutputTruncated) && typeCount == 0 && docCount > 1
}

// discoveryBatchOutcome is the decision for one batch: store these types, retry
// the same documents split in half, retry a single document with a smaller type
// budget, or fail.
type discoveryBatchOutcome struct {
	Types        []DiscoveredType
	RetrySmaller bool
	// RetryReducedTypes asks for a retry of the same batch at the reduced type
	// budget. Splitting cannot help a one-document batch, but asking for fewer
	// types produces a shorter answer that can fit inside the output limit.
	RetryReducedTypes bool
	Err               error
}

// decideDiscoveryBatch distinguishes a complete answer that legitimately found
// no types from a response that was cut off before it could produce any. Only
// the latter should fail or trigger a retry; a complete empty answer is a valid
// batch (the job-level no-types check reports the outcome).
//
// When a batch is cut off at the output limit it is retried: a multi-document
// batch is split, and a single-document batch (which cannot be split) asks for
// fewer types instead. Any other parse failure is reported as-is.
func (s *Service) decideDiscoveryBatch(response string, callErr error, docCount int) discoveryBatchOutcome {
	types, truncated, parseErr := s.parseTypeDiscoveryResponse(response)

	truncationRetry := func(err error) discoveryBatchOutcome {
		if docCount > 1 {
			return discoveryBatchOutcome{RetrySmaller: true, Err: err}
		}
		return discoveryBatchOutcome{RetryReducedTypes: true, Err: err}
	}

	if parseErr != nil {
		if strings.TrimSpace(response) == "" && callErr == nil {
			// The model returned nothing at all. Try a smaller batch before
			// giving up; an empty body is not a usable answer. A single-document
			// batch has nothing to split, and an empty body is not an output
			// limit, so a reduced-budget retry would only repeat the failure.
			err := fmt.Errorf("model returned an empty response")
			if docCount > 1 {
				return discoveryBatchOutcome{RetrySmaller: true, Err: err}
			}
			return discoveryBatchOutcome{Err: err}
		}
		if discoveryRetrySmaller(callErr, docCount, len(types)) {
			return discoveryBatchOutcome{RetrySmaller: true, Err: parseErr}
		}
		if errors.Is(callErr, ErrOutputTruncated) || truncated {
			return truncationRetry(fmt.Errorf("schema discovery output was truncated at the model output limit; reduce the document size or switch model: %w", parseErr))
		}
		return discoveryBatchOutcome{Err: fmt.Errorf("failed to parse LLM response: %w", parseErr)}
	}

	if truncated && len(types) == 0 {
		return truncationRetry(fmt.Errorf("schema discovery output was truncated at the model output limit and contained no types; reduce the document size or switch model: %w", ErrOutputTruncated))
	}

	return discoveryBatchOutcome{Types: types}
}

// extractTypesFromBatch extracts types from a batch of documents using LLM and
// stores them as candidates.
//
// typeBudget is the number of types the prompt asks for (zero means the
// default). It is carried through the split so a batch that had to be split
// keeps the budget its caller chose, and the caller may lower it on a retry.
func (s *Service) extractTypesFromBatch(ctx context.Context, jobID uuid.UUID, documentIDs []uuid.UUID, batchNum int, kbPurpose string, typeBudget int, existingTypes []ExistingType, stats *discoveryTruncationStats) error {
	// Get document contents
	docs, err := s.repo.GetDocumentContents(ctx, documentIDs)
	if err != nil {
		return err
	}

	if len(docs) == 0 {
		s.log.Warn("no documents found for batch", slog.Int("batch", batchNum))
		return nil
	}

	groups, err := s.discoverBatchTypesObserved(ctx, docs, batchNum, kbPurpose, typeBudget, existingTypes, stats)
	if err != nil {
		return err
	}

	// Store candidates, attributed to the documents the answer actually covered:
	// a batch split on truncation is answered twice, and each half's types come
	// from its own documents.
	for _, group := range groups {
		for _, t := range group.Types {
			candidate := &DiscoveryTypeCandidate{
				ID:                 uuid.New(),
				JobID:              jobID,
				BatchNumber:        batchNum,
				TypeName:           t.TypeName,
				Description:        &t.Description,
				Confidence:         t.Confidence,
				InferredSchema:     t.Properties,
				RequiredProperties: toJSONStringArray(t.RequiredProperties),
				ExampleInstances:   toJSONArray(t.ExampleInstances),
				// Frequency is the example count on purpose: gateApplyTypes
				// declines a type with no grounding example (Frequency < 1).
				// The model's occurring-count estimate is dropped, which is the
				// known limitation tracked separately.
				Frequency:         len(t.ExampleInstances),
				SourceDocumentIDs: group.DocumentIDs,
				ExtractionContext: strPtr(fmt.Sprintf("Batch %d: Discovered from %d documents", batchNum, len(group.DocumentIDs))),
				Status:            CandidateStatusCandidate,
				CreatedAt:         time.Now(),
				UpdatedAt:         time.Now(),
			}
			if err := s.repo.CreateTypeCandidate(ctx, candidate); err != nil {
				s.log.Error("failed to store type candidate", logger.Error(err))
				// Continue with other candidates
			}
		}
	}

	return nil
}

// discoveredGroup is the types one model answer produced, together with the
// documents that answer covered. A batch split on truncation yields one group
// per half, so a stored candidate's provenance names the documents it came
// from rather than the whole original batch.
type discoveredGroup struct {
	Types       []DiscoveredType
	DocumentIDs []uuid.UUID
}

// truncationCounts is the per-batch counter shape stored in the job report.
type truncationCounts struct {
	TruncatedCalls    int `json:"truncated_calls"`
	TypesLostToRepair int `json:"types_lost_to_repair"`
}

// discoveryTruncationStats accumulates the truncation counters for one run.
// A truncated response that JSON repair salvaged still loses the types that
// were cut off or remained incomplete; the counter names that loss so a run
// that reports success with a thinned result is visible from the job report
// rather than only in traces. Batches are keyed by batch number (a split half
// counts against its parent batch).
type discoveryTruncationStats struct {
	TruncatedCalls    int
	TypesLostToRepair int
	byBatch           map[int]*truncationCounts
	order             []int
}

// countTypeEntries counts type objects present in a raw response (complete or
// cut off) by their type_name key. It is only used to size the loss on a
// truncated response, so a minor over-count in prose cannot affect a healthy
// run: non-truncated responses are never counted.
func countTypeEntries(raw string) int {
	return strings.Count(raw, `"type_name"`)
}

// record notes one truncated model response. rawEntries is the number of type
// entries present in the raw text and recovered is how many made it into the
// stored result; the difference is the types lost to truncation/repair.
func (t *discoveryTruncationStats) record(batchNum, rawEntries, recovered int) {
	if t == nil {
		return
	}
	lost := rawEntries - recovered
	if lost < 0 {
		lost = 0
	}
	t.TruncatedCalls++
	t.TypesLostToRepair += lost
	if t.byBatch == nil {
		t.byBatch = make(map[int]*truncationCounts)
	}
	b := t.byBatch[batchNum]
	if b == nil {
		b = &truncationCounts{}
		t.byBatch[batchNum] = b
		t.order = append(t.order, batchNum)
	}
	b.TruncatedCalls++
	b.TypesLostToRepair += lost
}

func (t *discoveryTruncationStats) hasTruncations() bool {
	return t != nil && t.TruncatedCalls > 0
}

// progressJSON renders the counters for the job's progress payload. Nil means
// there were no truncations and nothing should be written.
func (t *discoveryTruncationStats) progressJSON() JSONMap {
	if !t.hasTruncations() {
		return nil
	}
	batches := make(JSONArray, 0, len(t.order))
	for _, batchNum := range sortedBatchNumbers(t.order) {
		b := t.byBatch[batchNum]
		if b == nil {
			continue
		}
		batches = append(batches, JSONMap{
			"batch":                batchNum,
			"truncated_calls":      b.TruncatedCalls,
			"types_lost_to_repair": b.TypesLostToRepair,
		})
	}
	return JSONMap{
		"truncated_calls":      t.TruncatedCalls,
		"types_lost_to_repair": t.TypesLostToRepair,
		"batches":              batches,
	}
}

func sortedBatchNumbers(nums []int) []int {
	out := append([]int(nil), nums...)
	sort.Ints(out)
	return out
}

// documentIDs returns the ids of the documents a group covers.
func documentIDs(docs []DocumentContent) []uuid.UUID {
	ids := make([]uuid.UUID, len(docs))
	for i, doc := range docs {
		ids[i] = doc.ID
	}
	return ids
}

// discoverBatchTypes asks the model which types the already-loaded documents
// describe and returns them for storage.
//
// A response cut off at the model's output limit is retried in a smaller shape
// rather than failed: a multi-document batch is split in half, and a
// single-document batch — which cannot be split — is retried once asking for
// the reduced number of types, then fails with the output-limit message. A
// complete answer that legitimately found no types is a valid batch, not a
// failure. Taking loaded documents (rather than ids) keeps the retry
// decision-testable without a database.
func (s *Service) discoverBatchTypes(ctx context.Context, docs []DocumentContent, batchNum int, kbPurpose string, typeBudget int, existingTypes []ExistingType) ([]discoveredGroup, error) {
	return s.discoverBatchTypesObserved(ctx, docs, batchNum, kbPurpose, typeBudget, existingTypes, nil)
}

// discoverBatchTypesObserved is discoverBatchTypes with an optional truncation
// counter sink. The retry paths recurse through this method so every model call
// a split or reduced-budget retry makes is counted against the run.
func (s *Service) discoverBatchTypesObserved(ctx context.Context, docs []DocumentContent, batchNum int, kbPurpose string, typeBudget int, existingTypes []ExistingType, stats *discoveryTruncationStats) ([]discoveredGroup, error) {
	// Offer the canonical catalog names these documents resemble, so the model
	// reuses one instead of inventing a synonym the alignment phase has to undo.
	// Recomputed for a split half, so a smaller batch gets its own hints.
	hints := s.catalogHintsForBatch(docs, kbPurpose, existingTypes)
	prompt := s.buildTypeDiscoveryPrompt(docs, kbPurpose, typeBudget, existingTypes, hints)

	response, callErr := s.completeWithLLM(ctx, prompt)
	if callErr != nil && !errors.Is(callErr, ErrOutputTruncated) {
		return nil, fmt.Errorf("LLM call failed: %w", callErr)
	}

	// A model blip can answer nothing at all for a batch that does contain
	// entities. Re-ask the same prompt a couple of times before accepting zero
	// types, so a transient empty answer neither spuriously splits the batch
	// nor fails the run outright (a legitimately entity-free batch is still a
	// valid, empty result).
	if s.isEmptyDiscoveryResult(response, callErr) {
		response, callErr = s.retryEmptyDiscoveryObserved(ctx, prompt, response, callErr, stats, batchNum)
		if callErr != nil && !errors.Is(callErr, ErrOutputTruncated) {
			return nil, fmt.Errorf("LLM call failed: %w", callErr)
		}
	}

	// Decide what to do with the batch: store, split, retry with fewer types, or
	// fail. A complete response that found no types is not a failure; a
	// truncated one is.
	outcome := s.decideDiscoveryBatch(response, callErr, len(docs))
	if stats != nil && errors.Is(callErr, ErrOutputTruncated) {
		stats.record(batchNum, countTypeEntries(response), len(outcome.Types))
	}
	if outcome.RetryReducedTypes {
		budget := s.effectiveTypeBudget(typeBudget)
		reduced := s.reducedTypeBudget(budget)
		if budget <= reduced {
			return nil, outcome.Err
		}
		s.log.Warn("discovery response truncated on a single document; retrying with a smaller type budget",
			slog.Int("batch", batchNum),
			slog.Int("type_budget", budget),
			slog.Int("reduced_budget", reduced))
		return s.discoverBatchTypesObserved(ctx, docs, batchNum, kbPurpose, reduced, existingTypes, stats)
	}
	if outcome.RetrySmaller {
		mid := len(docs) / 2
		s.log.Warn("discovery response truncated; retrying with smaller document batches",
			slog.Int("batch", batchNum),
			slog.Int("documents", len(docs)),
			slog.Int("half", mid))
		left, err := s.discoverBatchTypesObserved(ctx, docs[:mid], batchNum, kbPurpose, typeBudget, existingTypes, stats)
		if err != nil {
			return nil, err
		}
		right, err := s.discoverBatchTypesObserved(ctx, docs[mid:], batchNum, kbPurpose, typeBudget, existingTypes, stats)
		if err != nil {
			return nil, err
		}
		return append(left, right...), nil
	}
	if outcome.Err != nil {
		return nil, outcome.Err
	}

	types := outcome.Types
	if errors.Is(callErr, ErrOutputTruncated) {
		s.log.Warn("discovery response was truncated but recovered after JSON repair",
			slog.Int("batch", batchNum),
			slog.Int("type_count", len(types)))
	}

	s.log.Info("LLM discovered types",
		slog.Int("batch", batchNum),
		slog.Int("type_count", len(types)))

	return []discoveredGroup{{Types: types, DocumentIDs: documentIDs(docs)}}, nil
}

// isEmptyDiscoveryResult reports whether a non-erroring call produced no usable
// types at all — either an empty body or a complete answer that found none. It
// is the "model blip" the empty-retry path re-asks, distinct from a truncated
// answer (which carries its own shrink-the-request retry).
func (s *Service) isEmptyDiscoveryResult(response string, callErr error) bool {
	if callErr != nil && !errors.Is(callErr, ErrOutputTruncated) {
		return false
	}
	if strings.TrimSpace(response) == "" {
		return true
	}
	types, _, parseErr := s.parseTypeDiscoveryResponse(response)
	return parseErr == nil && len(types) == 0
}

// retryEmptyDiscovery re-asks a prompt that came back with no types at all, up
// to discoveryEmptyMaxAttempts total attempts, before returning the last (still
// empty) answer. A batch that legitimately holds no entities is then accepted
// as zero types rather than failed.
func (s *Service) retryEmptyDiscovery(ctx context.Context, prompt, response string, callErr error) (string, error) {
	return s.retryEmptyDiscoveryObserved(ctx, prompt, response, callErr, nil, 0)
}

func (s *Service) retryEmptyDiscoveryObserved(ctx context.Context, prompt, response string, callErr error, stats *discoveryTruncationStats, batchNum int) (string, error) {
	for attempt := 1; attempt < discoveryEmptyMaxAttempts; attempt++ {
		// The current response is being discarded because it yielded no usable
		// types; a truncated one is a lost call with none recovered.
		if stats != nil && errors.Is(callErr, ErrOutputTruncated) {
			stats.record(batchNum, countTypeEntries(response), 0)
		}
		if !sleepWithContext(ctx, s.llmBackoffFor(attempt)) {
			return response, callErr
		}
		retryResp, retryErr := s.completeWithLLM(ctx, prompt)
		if retryErr != nil && !errors.Is(retryErr, ErrOutputTruncated) {
			return retryResp, retryErr
		}
		if !s.isEmptyDiscoveryResult(retryResp, retryErr) {
			return retryResp, retryErr
		}
		s.log.Warn("discovery returned no types; retrying the batch",
			slog.Int("attempt", attempt+1),
			slog.Int("max_attempts", discoveryEmptyMaxAttempts))
		response, callErr = retryResp, retryErr
	}
	return response, callErr
}

// effectiveTypeBudget resolves a prompt type budget (0 = configured default).
func (s *Service) effectiveTypeBudget(typeBudget int) int {
	if typeBudget > 0 {
		return typeBudget
	}
	return s.defaultTypeBudget()
}

// buildTypeDiscoveryPrompt builds the LLM prompt for type discovery. typeBudget
// bounds how many types the model is asked for; the reduced budget is used to
// retry a single document whose answer overflowed the output limit.
// existingTypes are the project's already-installed types: the prompt names them
// so the model reuses a name for the same concept instead of minting a near
// duplicate (e.g. "Person" beside "Character") that would split the graph, and
// shows each type's parent where it has one. Document text is truncated by
// documentCharBudget so one large document cannot push the prompt past the
// model's input limit.
func (s *Service) buildTypeDiscoveryPrompt(docs []DocumentContent, kbPurpose string, typeBudget int, existingTypes, hints []ExistingType) string {
	budget := s.effectiveTypeBudget(typeBudget)
	existingSection := buildExistingTypesSection(existingTypes)
	hintSection := buildTypeHintsSection(hints)
	// The budget bounds the whole prompt, not the documents alone: the
	// instruction block, the project's existing types and the catalogue hints
	// are input the model pays for too, and a project with a large registry can
	// fill the model's window before a single document is attached. Measuring
	// the shell with empty sections leaves exactly the remainder for document
	// text.
	shell := len(fmt.Sprintf(discoveryTypePromptTemplate, kbPurpose, budget, "", "", ""))
	perDoc := s.documentCharBudget(len(docs), shell+len(existingSection)+len(hintSection))

	var combinedContent strings.Builder
	for _, doc := range docs {
		fmt.Fprintf(&combinedContent, "=== %s ===\n%s\n\n", doc.Filename, truncateForPrompt(doc.Content, perDoc))
	}

	return fmt.Sprintf(discoveryTypePromptTemplate, kbPurpose, budget, existingSection, hintSection, combinedContent.String())
}

// discoveryTypePromptTemplate is the type-discovery instruction block, kept out
// of the builder so its own length can be measured against the input budget.
const discoveryTypePromptTemplate = `You are analyzing a knowledge base with the following purpose:

%s

Based on the documents provided, discover up to %d important entity types that should be tracked in this knowledge base.

Rules for type discovery:
- Only create entity types for THINGS (nouns that have identity), not for actions, events, or relationships between things. For example, "ReportingRelationship" or "FoundingEvent" are NOT entity types — they are relationships and should be captured in the relationship discovery phase instead.
- An attribute or descriptor OF another entity is a PROPERTY on that entity, not its own type — even when it has many values. A person's occupation/job title, gender, age, nationality and status are properties of the Person, NOT separate "Occupation"/"Gender"/"Age" entity types. Put them in the owning type's inferred_schema properties instead.
- Only create a separate type for a concept that has its own identity and properties (e.g. a Department, or a Product category that itself carries attributes). When in doubt, prefer a property on the owning entity.
- Prefer fewer, cleaner types over many overlapping types. Merge similar types (e.g., "Employee" and "Person" → just "Person").
- Do NOT create vague umbrella types such as "Object", "Item", "Group", "Entity", "Element", or "Misc" — they lump unrelated entities under one label and add no information. The catalog's "Thing" is the only acceptable generic; otherwise pick the most specific type the documents support.
- %s
%s
For each type, provide:
- type_name: A clear, singular name (e.g., "Customer", "Product", "Issue")
- description: One sentence, at most 20 words, saying what this type represents
- inferred_schema: A JSON schema describing the properties of this type. Properties that reference another entity type should use {"type": "string", "description": "reference to <TypeName>"} — do NOT embed the full object inline.
- example_instances: 2-3 example instances from the documents
- confidence: How confident you are about this type (0-1)

Documents:
%s

Answer with the JSON object only — no analysis, no prose before or after it.
Return ONLY a JSON object with this structure (no markdown, no code blocks):
{
  "discovered_types": [
    {
      "type_name": "...",
      "description": "...",
      "inferred_schema": {...},
      "example_instances": [...],
      "confidence": 0.9
    }
  ]
}`

// documentCharBudget is how many characters of each document a prompt may
// carry. fixedChars is everything the prompt already spends on instructions and
// context sections: the run budget is the whole prompt's, so only what is left
// may go to document text. The result is capped so a single document cannot
// spend the whole of it, and floored so a prompt is never built with unusable
// document stubs (a context section that alone fills the budget is a
// configuration error, and sending a one-character document hides it).
func (s *Service) documentCharBudget(docs, fixedChars int) int {
	budget := s.maxInputChars
	if budget <= 0 {
		budget = DefaultDiscoveryMaxInputChars
	}
	available := budget - fixedChars
	if available < discoveryMinDocumentChars*docs {
		available = discoveryMinDocumentChars * docs
	}
	if docs < 1 {
		return available
	}
	per := available / docs
	if per > discoveryMaxDocumentChars {
		per = discoveryMaxDocumentChars
	}
	if per < 1 {
		per = 1
	}
	return per
}

// buildExistingTypesSection renders the project's already-registered types as
// prompt context: the model is told which names it should reuse. The parent is
// context, not an instruction — the model still never chooses a parent for a
// type it proposes (the catalogue owns that edge — applyCatalogParents).
func buildExistingTypesSection(existingTypes []ExistingType) string {
	if len(existingTypes) == 0 {
		return ""
	}
	var eb strings.Builder
	eb.WriteString("The knowledge base already tracks these entity types. Reuse one of these names when the documents describe the same kind of entity; only propose a NEW type name for a genuinely new kind of entity:\n")
	for _, e := range existingTypes {
		switch {
		case e.Parent != "" && e.Description != "":
			fmt.Fprintf(&eb, "- %s (parent: %s): %s\n", e.Name, e.Parent, e.Description)
		case e.Parent != "":
			fmt.Fprintf(&eb, "- %s (parent: %s)\n", e.Name, e.Parent)
		case e.Description != "":
			fmt.Fprintf(&eb, "- %s: %s\n", e.Name, e.Description)
		default:
			fmt.Fprintf(&eb, "- %s\n", e.Name)
		}
	}
	return eb.String()
}

// buildTypeHintsSection renders the catalogue types whose names lexically match
// the batch, so the model reuses a canonical name instead of inventing a
// synonym for a type the catalogue already has.
func buildTypeHintsSection(hints []ExistingType) string {
	if len(hints) == 0 {
		return ""
	}
	var hb strings.Builder
	hb.WriteString("\nThese canonical types are available and lexically match these documents. When the documents describe one of them, reuse the exact name and do not invent a synonym; propose a new name only when none of them fits:\n")
	for _, h := range hints {
		switch {
		case h.Parent != "" && h.Description != "":
			fmt.Fprintf(&hb, "- %s (parent: %s): %s\n", h.Name, h.Parent, h.Description)
		case h.Parent != "":
			fmt.Fprintf(&hb, "- %s (parent: %s)\n", h.Name, h.Parent)
		case h.Description != "":
			fmt.Fprintf(&hb, "- %s: %s\n", h.Name, h.Description)
		default:
			fmt.Fprintf(&hb, "- %s\n", h.Name)
		}
	}
	return hb.String()
}

// truncateForPrompt cuts content to at most budget bytes, keeping the head and
// the tail (three quarters to one quarter) and marking what was dropped, so a
// document's opening and its conclusions both survive and the model can see
// that the text is incomplete. Content shorter than the budget is returned
// unchanged.
func truncateForPrompt(content string, budget int) string {
	if budget <= 0 || len(content) <= budget {
		return content
	}
	// markerReserve covers the omission marker itself, whose longest form
	// carries a 19-digit count, plus the newlines around it, so the returned
	// string never exceeds budget.
	const markerReserve = 64
	keep := budget - markerReserve
	if keep < 2 {
		// Too small for a marker and two bodies: return the head alone and let
		// the caller's floor (discoveryMinDocumentChars) prevent this in practice.
		return clipStart(content, budget)
	}
	head := keep * 3 / 4
	tail := keep - head
	omitted := len(content) - head - tail
	return clipStart(content, head) +
		fmt.Sprintf("\n\n[... %d characters omitted ...]\n\n", omitted) +
		clipEnd(content, tail)
}

// clipStart returns the first n bytes of s, backing off to a rune boundary so a
// multi-byte character is never split.
func clipStart(s string, n int) string {
	if n >= len(s) {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// clipEnd returns the last n bytes of s, advancing to a rune boundary for the
// same reason.
func clipEnd(s string, n int) string {
	if n >= len(s) {
		return s
	}
	start := len(s) - n
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:]
}

// extractJSON strips prose and markdown fences, returning the JSON object found.
// It preferentially finds an object containing the given key (e.g. "discovered_types").
// Falls back to finding the last top-level '{' if the key is not found.
func extractJSON(response, preferKey string) string {
	response = strings.TrimSpace(response)
	if strings.HasPrefix(response, "```json") {
		response = strings.TrimPrefix(response, "```json")
		if idx := strings.LastIndex(response, "```"); idx >= 0 {
			response = response[:idx]
		}
	} else if strings.HasPrefix(response, "```") {
		response = strings.TrimPrefix(response, "```")
		if idx := strings.LastIndex(response, "```"); idx >= 0 {
			response = response[:idx]
		}
	}
	response = strings.TrimSpace(response)

	// Prefer the last occurrence of preferKey — reasoning models often emit
	// JSON-like fragments in their CoT before the real answer at the end.
	if preferKey != "" {
		keyPattern := `"` + preferKey + `"`
		if idx := strings.LastIndex(response, keyPattern); idx >= 0 {
			// Walk back to find the enclosing '{'
			for i := idx - 1; i >= 0; i-- {
				if response[i] == '{' {
					candidate := strings.TrimSpace(response[i:])
					// Trim trailing prose after last '}'
					if end := strings.LastIndex(candidate, "}"); end >= 0 {
						candidate = candidate[:end+1]
					}
					return candidate
				}
			}
		}
	}

	// Fallback: find last '{' in response
	if idx := strings.LastIndex(response, "{"); idx >= 0 {
		candidate := strings.TrimSpace(response[idx:])
		if end := strings.LastIndex(candidate, "}"); end >= 0 {
			candidate = candidate[:end+1]
		}
		return candidate
	}
	return response
}

// parseTypeDiscoveryResponse parses the LLM response for type discovery. The
// truncated flag distinguishes a complete empty answer from a response that was
// cut off before any types were emitted.
func (s *Service) parseTypeDiscoveryResponse(response string) ([]DiscoveredType, bool, error) {
	response = extractJSON(response, "discovered_types")

	var result struct {
		DiscoveredTypes []struct {
			TypeName         string         `json:"type_name"`
			Description      string         `json:"description"`
			InferredSchema   map[string]any `json:"inferred_schema"`
			ExampleInstances []any          `json:"example_instances"`
			Confidence       float32        `json:"confidence"`
		} `json:"discovered_types"`
	}

	_, truncated, err := llmjson.DecodeWithMeta(response, &result)
	if err != nil {
		return nil, truncated, err
	}

	var types []DiscoveredType
	for _, t := range result.DiscoveredTypes {
		if isReifiedType(t.TypeName) {
			s.log.Warn("filtered reified type from discovery response",
				slog.String("type_name", t.TypeName),
			)
			continue
		}
		properties, required := normalizeInferredSchema(t.InferredSchema)
		types = append(types, DiscoveredType{
			TypeName:           t.TypeName,
			Description:        t.Description,
			Confidence:         t.Confidence,
			Properties:         properties,
			RequiredProperties: required,
			ExampleInstances:   t.ExampleInstances,
			// The model is no longer asked for an occurrence estimate: it was
			// requested and then discarded when the pack is written, and each
			// field it emits costs output budget the answer already overruns.
			// The example count is what the pack stores, so ranking by it here
			// keeps discovery's own ordering consistent with what it installs
			// (#1791).
			Frequency: len(t.ExampleInstances),
		})
	}

	return types, truncated, nil
}

// isReifiedType returns true for type names that are relational concepts
// masquerading as entity types (e.g. "ReportingRelationship", "EmployeeAssociation").
// Only suffix-matches on unambiguously relational nouns to avoid false positives.
func isReifiedType(name string) bool {
	return strings.HasSuffix(name, "Relationship") || strings.HasSuffix(name, "Association")
}

// normalizeInferredSchema reads the property schema a discovery model returned
// and returns the property map plus the required property names.
//
// The prompt asks for a flat map of property name → descriptor, but models
// routinely answer with a complete JSON Schema object instead:
//
//	{"type":"object","properties":{"name":{"type":"string"}},"required":["name"]}
//
// Taken literally that produced three properties named "type", "properties" and
// "required" and an empty required list — the schema the reporter saw (#234).
// The object form is unwrapped when present; the flat form passes through.
//
// A table is also sometimes described as an array of row objects
// ({"type":"array","items":{...columns...}}) or as a bare properties map with
// no type/required markers. Both wrappers are unwrapped too: the fields are the
// table columns, never the wrapper keywords.
func normalizeInferredSchema(schema map[string]any) (map[string]any, []string) {
	if schema == nil {
		return nil, []string{}
	}

	properties := schema
	var required []string
	unwrapped := false

	// Unwrap nested wrappers (at most a few: an array of row objects is two
	// layers). Nothing in the flat form can trigger this loop, because the flat
	// form names each entry with a descriptor object and has no scalar `type`.
	for depth := 0; depth < 4; depth++ {
		names, _ := requiredNames(properties)
		required = append(required, names...)
		if inner, ok := jsonSchemaObjectProperties(properties); ok {
			properties = inner
			unwrapped = true
			continue
		}
		if inner, ok := jsonSchemaArrayItems(properties); ok {
			properties = inner
			unwrapped = true
			continue
		}
		break
	}

	if !unwrapped && len(required) > 0 {
		// A wrapper that lists `required` but no nested `properties` map, e.g.
		// {"type":"object","title":{"type":"string"},"required":["title"]}.
		// Drop only the structural keywords; everything else is a property.
		properties = withoutSchemaKeywords(properties)
	}
	return normalizePropertyCrossRefs(properties), required
}

// withoutSchemaKeywords removes the JSON Schema structural keywords from a
// wrapper that declared `required` without a nested `properties` map, leaving
// the property descriptors behind. A keyword is removed only when its value has
// the keyword's shape: a genuine property named "type" or "description" holds a
// descriptor object, not the keyword's scalar value (see #258).
func withoutSchemaKeywords(schema map[string]any) map[string]any {
	out := make(map[string]any, len(schema))
	for key, value := range schema {
		if isSchemaKeyword(schema, key) {
			continue
		}
		out[key] = value
	}
	return out
}

// jsonSchemaObjectProperties reports whether schema is a JSON Schema object
// wrapper and returns its properties map.
//
// The wrapper is recognised by markers that cannot occur in the flat form the
// prompt defines: a top-level `type` of "object" (flat maps hold descriptors
// under each property name, never a scalar type at the top) or a `required`
// array. A wrapper that carries no marker at all is still recognised when the
// only siblings of `properties` are structural keywords and the map holds
// descriptors. A flat schema that happens to contain a property literally named
// "properties" or "type" therefore stays flat.
func jsonSchemaObjectProperties(schema map[string]any) (map[string]any, bool) {
	properties, ok := schema["properties"].(map[string]any)
	if !ok {
		return nil, false
	}
	if typeName, _ := schema["type"].(string); typeName == "object" {
		return properties, true
	}
	if _, ok := requiredNames(schema); ok {
		return properties, true
	}
	if looksLikePropertiesMap(properties) && onlySchemaKeywordSiblings(schema, "properties") {
		return properties, true
	}
	return nil, false
}

// jsonSchemaArrayItems unwraps an array-of-rows schema. Only a top-level
// `type: "array"` is decisive: the flat form never has a scalar type at the
// top, so a genuine property named "items" cannot be mistaken for a wrapper.
func jsonSchemaArrayItems(schema map[string]any) (map[string]any, bool) {
	typeName, _ := schema["type"].(string)
	if typeName != "array" {
		return nil, false
	}
	items, ok := schema["items"].(map[string]any)
	if !ok {
		return nil, false
	}
	return items, true
}

// looksLikePropertiesMap reports whether m has the shape of a JSON Schema
// `properties` map: every value is itself a schema/descriptor object.
func looksLikePropertiesMap(m map[string]any) bool {
	if len(m) == 0 {
		return false
	}
	for _, value := range m {
		if _, ok := value.(map[string]any); !ok {
			return false
		}
	}
	return true
}

// onlySchemaKeywordSiblings reports whether every key in schema except `except`
// is a structural keyword with the keyword's value shape.
func onlySchemaKeywordSiblings(schema map[string]any, except string) bool {
	for key := range schema {
		if key == except {
			continue
		}
		if !isSchemaKeyword(schema, key) {
			return false
		}
	}
	return true
}

// looksLikeSchemaKeyword reports whether key/value is a JSON Schema structural
// keyword. The value shape matters: the flat form maps every property name to a
// descriptor object, so a property genuinely named "type", "description" or
// "items" holds a map and is not stripped.
func looksLikeSchemaKeyword(key string, value any) bool {
	switch key {
	case "type", "$schema", "$id", "$ref", "title", "description", "format":
		_, ok := value.(string)
		return ok
	case "properties", "definitions", "$defs", "items":
		_, ok := value.(map[string]any)
		return ok
	case "additionalProperties":
		switch value.(type) {
		case bool, map[string]any:
			return true
		}
	}
	return false
}

// isSchemaKeyword reports whether key holds the JSON Schema keyword of that
// name rather than a property that happens to share it. The value must have the
// keyword's shape, and `required` must additionally name properties the schema
// defines, so {"required": "yes"} stays a property (#258).
func isSchemaKeyword(schema map[string]any, key string) bool {
	if key == "required" {
		_, ok := requiredNames(schema)
		return ok
	}
	value, ok := schema[key]
	if !ok {
		return false
	}
	return looksLikeSchemaKeyword(key, value)
}

// requiredNames reads a schema's `required` keyword. An array marks the keyword
// even when it yields no names: {"properties": {…}, "required": []} is still a
// wrapper. A model that answers with one comma-separated string is believed
// only when every name in it is a property the schema defines, so a property
// literally named "required" whose value is a string ({"required": "yes"}) is
// not read as a required list (#258). A one-name string is therefore accepted
// when the schema also defines that property; that ambiguity is inherent to
// reading the value's shape.
func requiredNames(schema map[string]any) ([]string, bool) {
	value, ok := schema["required"]
	if !ok {
		return nil, false
	}
	switch value.(type) {
	case []any, []string:
		return propertyNames(value), true
	}
	list, isString := value.(string)
	if !isString {
		return nil, false
	}
	defined := schemaPropertyKeys(schema)
	for _, part := range strings.Split(list, ",") {
		name := strings.TrimSpace(part)
		if _, known := defined[name]; name == "" || !known {
			return nil, false
		}
	}
	return propertyNames(list), true
}

// schemaPropertyKeys returns the names a `required` list could legitimately
// refer to: the keys of the nested `properties` map when the schema has one,
// otherwise the flat map's own keys.
func schemaPropertyKeys(schema map[string]any) map[string]struct{} {
	if properties, ok := schema["properties"].(map[string]any); ok {
		keys := make(map[string]struct{}, len(properties))
		for name := range properties {
			keys[name] = struct{}{}
		}
		return keys
	}
	keys := make(map[string]struct{}, len(schema))
	for name := range schema {
		keys[name] = struct{}{}
	}
	return keys
}

// propertyNames reads a JSON `required` array into names, dropping anything
// that is not a non-empty string.
func propertyNames(value any) []string {
	var items []any
	switch v := value.(type) {
	case []any:
		items = v
	case []string:
		items = make([]any, len(v))
		for i, name := range v {
			items[i] = name
		}
	case string:
		// Models sometimes answer with one comma-separated string.
		for _, part := range strings.Split(v, ",") {
			items = append(items, strings.TrimSpace(part))
		}
	default:
		return []string{}
	}

	names := make([]string, 0, len(items))
	for _, item := range items {
		if name, ok := item.(string); ok && name != "" {
			names = append(names, name)
		}
	}
	return names
}

// normalizePropertyCrossRefs walks an inferred_schema properties map and flattens
// any embedded-object property (a nested map lacking a scalar "type" field) into
// a string reference descriptor. This prevents downstream extraction failures caused
// by the LLM embedding sub-objects instead of using string ID references.
func normalizePropertyCrossRefs(properties map[string]any) map[string]any {
	if properties == nil {
		return nil
	}
	out := make(map[string]any, len(properties))
	for k, v := range properties {
		obj, ok := v.(map[string]any)
		if !ok {
			out[k] = v
			continue
		}
		// If the map has a scalar "type" string value it's a JSON Schema leaf — keep it.
		if typeVal, hasType := obj["type"]; hasType {
			if _, isString := typeVal.(string); isString {
				out[k] = v
				continue
			}
		}
		// Otherwise it's an embedded object — flatten to a string cross-reference.
		out[k] = map[string]any{
			"type":        "string",
			"description": fmt.Sprintf("reference to %s", k),
		}
	}
	return out
}

// refineAndMergeTypes refines and merges type candidates
func (s *Service) refineAndMergeTypes(ctx context.Context, jobID uuid.UUID, minConfidence float32) ([]DiscoveredType, error) {
	candidates, err := s.repo.GetCandidatesByJob(ctx, jobID, CandidateStatusCandidate)
	if err != nil {
		return nil, err
	}

	if len(candidates) == 0 {
		s.log.Warn("no type candidates found for job", slog.String("job_id", jobID.String()))
		return nil, nil
	}

	s.log.Info("refining type candidates", slog.Int("candidate_count", len(candidates)))

	// Group by similar names
	groups := s.groupSimilarTypes(candidates)

	var refinedTypes []DiscoveredType
	for _, group := range groups {
		merged := s.mergeTypeSchemas(group)
		if merged.Confidence >= minConfidence {
			refinedTypes = append(refinedTypes, merged)

			// Mark originals as merged
			for _, candidate := range group {
				_ = s.repo.UpdateCandidateStatus(ctx, candidate.ID, CandidateStatusMerged)
			}
		}
	}

	// Save refined types
	typesArray := make(JSONArray, len(refinedTypes))
	for i, t := range refinedTypes {
		typesArray[i] = discoveredTypeJSON(t)
	}
	if err := s.repo.SaveDiscoveredTypes(ctx, jobID, typesArray); err != nil {
		return nil, err
	}

	s.log.Info("refined types", slog.Int("count", len(refinedTypes)))
	return refinedTypes, nil
}

// groupSimilarTypes groups similar type candidates
func (s *Service) groupSimilarTypes(candidates []*DiscoveryTypeCandidate) [][]*DiscoveryTypeCandidate {
	var groups [][]*DiscoveryTypeCandidate
	used := make(map[uuid.UUID]bool)

	for _, candidate := range candidates {
		if used[candidate.ID] {
			continue
		}

		group := []*DiscoveryTypeCandidate{candidate}
		used[candidate.ID] = true

		for _, other := range candidates {
			if used[other.ID] {
				continue
			}

			similarity := s.calculateTypeSimilarity(candidate.TypeName, other.TypeName)
			if similarity > 0.8 {
				group = append(group, other)
				used[other.ID] = true
			}
		}

		groups = append(groups, group)
	}

	return groups
}

// calculateTypeSimilarity calculates similarity between two type names
func (s *Service) calculateTypeSimilarity(name1, name2 string) float64 {
	n1 := strings.ToLower(strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' {
			return r
		}
		return -1
	}, name1))
	n2 := strings.ToLower(strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' {
			return r
		}
		return -1
	}, name2))

	if n1 == n2 {
		return 1.0
	}

	maxLen := len(n1)
	if len(n2) > maxLen {
		maxLen = len(n2)
	}
	if maxLen == 0 {
		return 0.0
	}

	distance := levenshteinDistance(n1, n2)
	return 1 - float64(distance)/float64(maxLen)
}

// levenshteinDistance calculates the Levenshtein distance between two strings
func levenshteinDistance(a, b string) int {
	if len(a) == 0 {
		return len(b)
	}
	if len(b) == 0 {
		return len(a)
	}

	matrix := make([][]int, len(b)+1)
	for i := range matrix {
		matrix[i] = make([]int, len(a)+1)
		matrix[i][0] = i
	}
	for j := 0; j <= len(a); j++ {
		matrix[0][j] = j
	}

	for i := 1; i <= len(b); i++ {
		for j := 1; j <= len(a); j++ {
			if b[i-1] == a[j-1] {
				matrix[i][j] = matrix[i-1][j-1]
			} else {
				min := matrix[i-1][j-1]
				if matrix[i][j-1] < min {
					min = matrix[i][j-1]
				}
				if matrix[i-1][j] < min {
					min = matrix[i-1][j]
				}
				matrix[i][j] = min + 1
			}
		}
	}

	return matrix[len(b)][len(a)]
}

// mergeTypeSchemas merges multiple type candidates into one
func (s *Service) mergeTypeSchemas(candidates []*DiscoveryTypeCandidate) DiscoveredType {
	// Find best candidate
	best := candidates[0]
	for _, c := range candidates[1:] {
		if c.Confidence > best.Confidence {
			best = c
		}
	}

	// Merge properties. A required name only survives if the property itself
	// did: requiring a field the merged schema cannot offer would make the
	// extraction prompt demand a value nothing defines (#234).
	allProperties := make(map[string]any)
	allExamples := make([]any, 0)
	requiredUnion := make([]string, 0)

	for _, c := range candidates {
		for k, v := range c.InferredSchema {
			allProperties[k] = v
		}
		allExamples = append(allExamples, c.ExampleInstances...)
		requiredUnion = append(requiredUnion, propertyNames([]any(c.RequiredProperties))...)
	}
	required := make([]string, 0, len(requiredUnion))
	seenRequired := make(map[string]bool, len(requiredUnion))
	for _, name := range requiredUnion {
		if _, present := allProperties[name]; !present || seenRequired[name] {
			continue
		}
		seenRequired[name] = true
		required = append(required, name)
	}
	// The list is rendered into the extraction prompt, and the union order
	// follows the candidates (which can tie on confidence), so sort it to keep
	// the same document producing the same prompt (#258).
	sort.Strings(required)

	// Calculate average confidence
	var totalConfidence float32
	var totalFrequency int
	for _, c := range candidates {
		totalConfidence += c.Confidence
		totalFrequency += c.Frequency
	}
	avgConfidence := totalConfidence / float32(len(candidates))

	// Limit examples
	if len(allExamples) > 5 {
		allExamples = allExamples[:5]
	}

	description := ""
	if best.Description != nil {
		description = *best.Description
	}

	return DiscoveredType{
		TypeName:           best.TypeName,
		Description:        description,
		Confidence:         avgConfidence,
		Properties:         allProperties,
		RequiredProperties: required,
		ExampleInstances:   allExamples,
		Frequency:          totalFrequency,
	}
}

// discoverRelationships discovers relationships between types using LLM
func (s *Service) discoverRelationships(ctx context.Context, jobID uuid.UUID, types []DiscoveredType, kbPurpose string) ([]DiscoveredRelationship, error) {
	ctx, span := tracing.Start(ctx, "discovery.discover_relationships",
		attribute.Int("type_count", len(types)),
		attribute.String("job_id", jobID.String()),
	)
	defer span.End()

	s.log.Info("discovering relationships", slog.Int("type_count", len(types)))

	if s.modelFactory == nil {
		span.SetAttributes(attribute.String("error", "modelFactory is nil"))
		return nil, fmt.Errorf("LLM provider not configured")
	}
	if len(types) == 0 {
		return nil, nil
	}

	// One call per group of types, not one call for the project. The answer must
	// name an edge for each related pair, so it grows with the square of the type
	// count while the output budget does not: a single call over 77 types
	// exceeded the 8k output budget, and because the whole call failed the job
	// completed with 77 types and zero relationships.
	//
	// Every call still names every type in the project, with properties only for
	// its own group. Groups partition the type set, so a call that only knew its
	// own group could never see an edge whose endpoints landed in different
	// groups — for 77 types that is three quarters of all pairs, lost silently.
	relationships, failures, promptChars, responseChars := s.discoverRelationshipEdges(ctx, types, kbPurpose)
	span.SetAttributes(
		attribute.Int("prompt_length", promptChars),
		attribute.Int("response_length", responseChars),
		attribute.Int("relationship_count_discovered", len(relationships)),
	)

	// Save what was found even when a group failed: the failed group's edges
	// are missing, but the others are real and the job report should show them.
	relsArray := make(JSONArray, len(relationships))
	for i, r := range relationships {
		relsArray[i] = map[string]any{
			"source_type":   r.SourceType,
			"target_type":   r.TargetType,
			"relation_type": r.RelationType,
			"description":   r.Description,
			"confidence":    r.Confidence,
			"cardinality":   r.Cardinality,
		}
	}
	if err := s.repo.SaveDiscoveredRelationships(ctx, jobID, relsArray); err != nil {
		return relationships, err
	}

	s.log.Info("discovered relationships", slog.Int("count", len(relationships)))
	if len(failures) > 0 {
		msg := relationshipIncompleteMessage(failures, len(chunkTypes(types, discoveryRelationshipTypesPerCall)))
		span.SetAttributes(attribute.String("error", msg))
		return relationships, &relationshipPhaseError{msg: msg}
	}
	return relationships, nil
}

// discoverRelationshipEdges runs the per-group relationship calls and returns
// every edge discovered plus one failure description per group that did not
// answer. It is separate from discoverRelationships so the partial-outcome
// behaviour (keep the edges, name what was lost) is testable without a database:
// the caller persists, and turns a non-empty failure list into an error without
// discarding the edges.
func (s *Service) discoverRelationshipEdges(ctx context.Context, types []DiscoveredType, kbPurpose string) (edges []DiscoveredRelationship, failures []string, promptChars, responseChars int) {
	groups := chunkTypes(types, discoveryRelationshipTypesPerCall)
	known := make([]string, 0, len(types))
	for _, t := range types {
		known = append(known, t.TypeName)
	}
	s.log.Info("discovering relationships in groups", slog.Int("groups", len(groups)))

	relationships := make([]DiscoveredRelationship, 0, len(types))
	seen := make(map[string]struct{}, len(types))
	for i, group := range groups {
		// The prompt names each type's properties: they are the evidence that
		// links two types. A table whose Episode rows carry a Guest column is
		// what makes "a guest appears in an episode" inferable from a prompt
		// that never sees the document text (#234).
		prompt := s.buildRelationshipDiscoveryPrompt(group, known, kbPurpose)
		promptChars += len(prompt)
		response, err := s.completeWithLLM(ctx, prompt)
		if err != nil {
			// A failed group must not discard the edges the others found: the
			// type list comes from an earlier step and is already saved.
			failures = append(failures, fmt.Sprintf("group %d/%d (%d types): %v", i+1, len(groups), len(group), err))
			continue
		}
		responseChars += len(response)
		parsed, err := s.parseRelationshipDiscoveryResponse(response)
		if err != nil {
			failures = append(failures, fmt.Sprintf("group %d/%d (%d types): parse: %v", i+1, len(groups), len(group), err))
			continue
		}
		relationships = mergeDiscoveredRelationships(relationships, seen, parsed)
	}
	return relationships, failures, promptChars, responseChars
}

// describeRelationshipFailure words a relationship-phase error for the log and
// for the job's warning. A lost group is a result the person reviewing the pack
// has to judge; a failed write is a storage error, and calling it "discovery
// incomplete" would send the reader looking for model output that was never
// lost.
func describeRelationshipFailure(err error) (logMessage, warning string) {
	if _, isPhaseError := errors.AsType[*relationshipPhaseError](err); isPhaseError {
		return "relationship discovery incomplete", err.Error()
	}
	return "failed to persist discovered relationships", "discovered relationships could not be saved: " + err.Error()
}

// relationshipPhaseError reports a relationship phase that lost edges — a group
// that did not answer, or answered with a truncated response — as opposed to a
// storage failure. The caller records its message as the job's warning, so the
// distinction decides what the Schema page tells the reviewer.
type relationshipPhaseError struct{ msg string }

func (e *relationshipPhaseError) Error() string { return e.msg }

// relationshipIncompleteMessage names how much of the relationship phase was
// lost. It is the text a completed-but-warned job carries, so it says both the
// count and which groups failed rather than only "incomplete".
func relationshipIncompleteMessage(failures []string, groups int) string {
	return fmt.Sprintf("relationship discovery incomplete (%d of %d groups failed): %s",
		len(failures), groups, strings.Join(failures, "; "))
}

// discoveryRelationshipTypesPerCall bounds how many entity types one
// relationship-discovery call is asked about. It is a bound on the *answer*:
// every type pair is a candidate edge, so the response grows with the type
// count while the output budget does not.
const discoveryRelationshipTypesPerCall = 20

// chunkTypes splits types into consecutive groups of at most size.
func chunkTypes(types []DiscoveredType, size int) [][]DiscoveredType {
	if size < 1 {
		size = 1
	}
	groups := make([][]DiscoveredType, 0, (len(types)+size-1)/size)
	for start := 0; start < len(types); start += size {
		end := start + size
		if end > len(types) {
			end = len(types)
		}
		groups = append(groups, types[start:end])
	}
	return groups
}

// mergeDiscoveredRelationships appends the edges a group returned, dropping a
// repeat of one already discovered. Groups partition the types but an edge
// between two types in the same group can be proposed from either end, and an
// edge whose endpoint is in another group can be found by that group's own call
// too, so the key is the full triple rather than the pair.
func mergeDiscoveredRelationships(dst []DiscoveredRelationship, seen map[string]struct{}, incoming []DiscoveredRelationship) []DiscoveredRelationship {
	for _, r := range incoming {
		key := strings.ToLower(strings.TrimSpace(r.SourceType)) + "\x00" +
			strings.ToLower(strings.TrimSpace(r.RelationType)) + "\x00" +
			strings.ToLower(strings.TrimSpace(r.TargetType))
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		dst = append(dst, r)
	}
	return dst
}

// relationshipTypeAliases maps common invented/legacy edge names onto the
// catalog's canonical relationship vocabulary. The relationship prompt already
// asks the model to reuse canonical names; this deterministic pass is the safety
// net for the synonyms it still emits. Aliases are only applied when the target
// exists in the loaded vocabulary, so this never invents an unknown edge.
//
// (The object-type "same concept" classifier is deliberately not reused here: it
// is tuned for entity kinds and does not reliably judge edge synonyms.)
var relationshipTypeAliases = map[string]string{
	"employed_by":       "works_for",
	"works_at":          "works_for",
	"located_in":        "located_at",
	"resides_at":        "home_location",
	"residence_at":      "home_location",
	"set_in":            "content_location",
	"features_location": "content_location",
	"appears_in":        "featured_actor",
	"features_person":   "featured_actor",
	"acted_in":          "featured_actor",
	"parent_location":   "contained_in_place",
	"part_of":           "part_of_series",
}

// normalizeRelationshipTypes deterministically renames invented edge names onto
// the catalog vocabulary (located_in → located_at, employed_by → works_for, …).
// No-op without the vocabulary.
//
// A rename is only applied when the catalog also declares the canonical name for
// the discovered endpoint pair: `appears_in` between an episode and a person is
// the catalog's featured_actor, but the same invented name between two types the
// catalog does not relate that way must keep its own name, or the pack would
// assert an edge the catalog never declared.
func (s *Service) normalizeRelationshipTypes(rels []DiscoveredRelationship) []DiscoveredRelationship {
	if len(rels) == 0 || len(s.relationshipTaxonomy) == 0 {
		return rels
	}
	known := make(map[string]bool, len(s.relationshipTaxonomy))
	for _, r := range s.relationshipTaxonomy {
		known[r.Name] = true
	}
	pairs := s.catalogRelationshipPairs()
	for i := range rels {
		name := strings.TrimSpace(rels[i].RelationType)
		if name == "" || known[name] {
			continue
		}
		canonical, ok := relationshipTypeAliases[strings.ToLower(name)]
		if !ok || !known[canonical] {
			continue
		}
		if !relationshipPairMatches(pairs[canonical], rels[i].SourceType, rels[i].TargetType) {
			s.log.Debug("keeping invented relationship name: the catalog does not declare it for this endpoint pair",
				slog.String("relation", name),
				slog.String("canonical", canonical),
				slog.String("source", rels[i].SourceType),
				slog.String("target", rels[i].TargetType))
			continue
		}
		rels[i].RelationType = canonical
	}
	return rels
}

// buildRelationshipDiscoveryPrompt asks the model to relate the discovered
// types. The type list includes property names because they are the evidence
// that links two types: the document text is not part of this prompt, so a
// table whose Episode rows carry a Guest column only reads as "a guest appears
// in an episode" when the column is visible here (#234).
// SetTaxonomy injects the built-in catalog's relationship vocabulary that the
// relationship phase prefers, so a proposed edge converges on a canonical
// catalog name instead of an invented synonym. Nil-safe.
func (s *Service) buildRelationshipVocabulary() string {
	if len(s.relationshipTaxonomy) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\nPrefer these canonical relationship names when they fit the source and target types — reuse the exact name instead of inventing a synonym:\n")
	for _, r := range s.relationshipTaxonomy {
		b.WriteString("- ")
		b.WriteString(r.Name)
		if r.SourceType != "" && r.TargetType != "" {
			b.WriteString(" (")
			b.WriteString(r.SourceType)
			b.WriteString(" -> ")
			b.WriteString(r.TargetType)
			b.WriteString(")")
		}
		b.WriteString("\n")
	}
	return b.String()
}

func (s *Service) buildRelationshipDiscoveryPrompt(types []DiscoveredType, known []string, kbPurpose string) string {
	return fmt.Sprintf(`You are analyzing a knowledge base with the following purpose:

%s

We have discovered the following entity types, with their properties:
%s
%s
%s

Discover important relationships involving the types detailed above. Treat a
property that names another type (for example an Episode's "guest" property) as
evidence of a relationship rather than a plain attribute.

For each relationship, provide ONLY:
- from_type: A type detailed above, or one of the known types listed
- to_type: A type detailed above, or one of the known types listed
- At least one of from_type and to_type must be a type detailed above
- relationship_name: A clear name for the relationship (reuse a canonical relationship name above when one fits)
- description: At most 8 words describing the relationship
- confidence: How confident you are about this relationship (0-1)

Return ONLY a JSON object with this structure (no markdown, no code blocks):
{
  "discovered_relationships": [
    {
      "from_type": "...",
      "to_type": "...",
      "relationship_name": "...",
      "description": "...",
      "confidence": 0.9
    }
  ]
}

Do not include cardinality. Keep each description to at most 8 words.
Focus on the most important relationships.`, kbPurpose, s.buildRelationshipDiscoveryTypes(types), s.buildRelationshipKnownTypes(types, known), s.buildRelationshipVocabulary())
}

// buildRelationshipKnownTypes renders the type names outside this call's detailed
// group, so a group's answer can still name the type at the other end of an edge.
//
// Without it the calls partition the type set, and a relationship between two
// types that land in different groups is unreachable: for 77 types only the
// within-group quarter of pairs would ever be considered. The properties stay
// with the detailed group; names are what the other endpoint needs.
func (s *Service) buildRelationshipKnownTypes(group []DiscoveredType, known []string) string {
	if len(known) == 0 {
		return ""
	}
	detailed := make(map[string]bool, len(group))
	for _, t := range group {
		detailed[strings.ToLower(strings.TrimSpace(t.TypeName))] = true
	}
	var others []string
	for _, name := range known {
		if name == "" || detailed[strings.ToLower(strings.TrimSpace(name))] {
			continue
		}
		others = append(others, name)
	}
	if len(others) == 0 {
		return ""
	}
	sort.Strings(others)
	return "Other types in this knowledge base (no properties listed here, but they are valid endpoints):\n" +
		strings.Join(others, ", ")
}

// buildRelationshipDiscoveryTypes renders one bullet per type: its name, its
// description, and its property names in deterministic order.
func (s *Service) buildRelationshipDiscoveryTypes(types []DiscoveredType) string {
	var typesList strings.Builder
	for _, t := range types {
		typesList.WriteString("- ")
		typesList.WriteString(t.TypeName)
		if t.Description != "" {
			typesList.WriteString(": ")
			typesList.WriteString(t.Description)
		}
		if names := sortedPropertyNames(t.Properties); len(names) > 0 {
			typesList.WriteString(" (properties: ")
			typesList.WriteString(strings.Join(names, ", "))
			typesList.WriteString(")")
		}
		typesList.WriteString("\n")
	}
	return typesList.String()
}

// sortedPropertyNames returns the keys of a properties map in a stable order,
// so the same discovered types render the same prompt on every run.
func sortedPropertyNames(properties map[string]any) []string {
	if len(properties) == 0 {
		return nil
	}
	names := make([]string, 0, len(properties))
	for name := range properties {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// parseRelationshipDiscoveryResponse parses the LLM response for relationship discovery
func (s *Service) parseRelationshipDiscoveryResponse(response string) ([]DiscoveredRelationship, error) {
	response = extractJSON(response, "discovered_relationships")

	var result struct {
		DiscoveredRelationships []struct {
			FromType         string  `json:"from_type"`
			ToType           string  `json:"to_type"`
			RelationshipName string  `json:"relationship_name"`
			Description      string  `json:"description"`
			Cardinality      string  `json:"cardinality"`
			Confidence       float32 `json:"confidence"`
		} `json:"discovered_relationships"`
	}

	if err := llmjson.Decode(response, &result); err != nil {
		return nil, err
	}

	relationships := make([]DiscoveredRelationship, len(result.DiscoveredRelationships))
	for i, r := range result.DiscoveredRelationships {
		relationships[i] = DiscoveredRelationship{
			SourceType:   r.FromType,
			TargetType:   r.ToType,
			RelationType: r.RelationshipName,
			Description:  r.Description,
			Confidence:   r.Confidence,
			Cardinality:  r.Cardinality,
		}
	}

	return relationships, nil
}

// Helper functions

// transitionStatus applies a pipeline status change and reports whether the run
// may continue. A job that reached a terminal status while the run was working
// (cancelled by a member, or superseded by the stale-job takeover) is no longer
// ours to advance: the run stops instead of finishing into a second pack.
func (s *Service) transitionStatus(ctx context.Context, jobID uuid.UUID, status string) bool {
	err := s.repo.UpdateStatus(ctx, jobID, status, nil)
	switch {
	case err == nil:
		return true
	case errors.Is(err, ErrJobNoLongerActive):
		s.log.Info("discovery job is no longer active; stopping the run",
			slog.String("job_id", jobID.String()),
			slog.String("next_status", status))
		return false
	default:
		s.handleJobError(ctx, jobID, err)
		return false
	}
}

// runIsActive reports whether the job can still be advanced. The worker calls
// it between batches so a cancel does not pay for the rest of the run. A read
// failure is not treated as a cancel — the next write is fenced by the same
// status predicate, so a stale read cannot resurrect a finished job.
func (s *Service) runIsActive(ctx context.Context, jobID uuid.UUID) bool {
	status, err := s.repo.JobStatus(ctx, jobID)
	if err != nil {
		s.log.Warn("could not read discovery job status; continuing to the next fenced write",
			slog.String("job_id", jobID.String()), logger.Error(err))
		return true
	}
	if IsTerminalStatus(status) {
		s.log.Info("discovery job is no longer active; stopping the run",
			slog.String("job_id", jobID.String()), slog.String("status", status))
		return false
	}
	return true
}

func (s *Service) handleJobError(ctx context.Context, jobID uuid.UUID, err error) {
	errMsg := err.Error()
	s.log.Error("discovery job failed", slog.String("job_id", jobID.String()), logger.Error(err))
	_ = s.repo.UpdateStatus(ctx, jobID, StatusFailed, &errMsg)
}

func (s *Service) updateProgress(ctx context.Context, jobID uuid.UUID, current, total int, message string) {
	progress := JSONMap{
		"current_step": current,
		"total_steps":  total,
		"message":      message,
	}
	_ = s.repo.UpdateProgress(ctx, jobID, progress)
}

// recordJobWarning stores a non-fatal outcome on the job's progress, so a run
// that finished with a lost step is visible in the discovery card instead of
// reading as a clean completion. The key is separate from "message" because the
// card shows the message only while the run is in flight.
func (s *Service) recordJobWarning(ctx context.Context, jobID uuid.UUID, warning string) {
	s.recordJobOutcome(ctx, jobID, warning, nil)
}

// recordJobOutcome writes the run's final non-fatal outcome on the job's
// progress: warnings, truncation counters, or both. It is called before the
// completion write, the last write in the run, so the report survives on a
// completed job.
func (s *Service) recordJobOutcome(ctx context.Context, jobID uuid.UUID, warning string, truncation JSONMap) {
	if warning == "" && len(truncation) == 0 {
		return
	}
	progress := JSONMap{
		"current_step": 0,
		"total_steps":  0,
		"message":      "Discovery finished.",
	}
	if warning != "" {
		progress["message"] = "Discovery finished with a warning."
		progress["warning"] = warning
	}
	if len(truncation) > 0 {
		progress["truncation_stats"] = truncation
	}
	if err := s.repo.UpdateProgress(ctx, jobID, progress); err != nil {
		s.log.Warn("failed to record discovery outcome", slog.String("error", err.Error()))
	}
}

// reconciledDiscoveredSchema is the converged shape discovery writes back to
// the project's single pending discovered pack.
type reconciledDiscoveredSchema struct {
	Types                   []DiscoveredType
	Relationships           []DiscoveredRelationship
	ObjectTypeSchemas       JSONMap
	RelationshipTypeSchemas JSONMap
	UIConfigs               JSONMap
	// Extensions are the proposals this run refused as a redefinition of a
	// registered type. They are reported, never written into the pack (spec
	// "A redefinition is reported, not written").
	Extensions []TypeExtension
	// Warnings name relationship proposals this run dropped or refused while
	// keeping a relationship type directional (#1797). The caller records them
	// on the job, the way a failed relationship group is recorded, because a
	// log line is not visible to the person reviewing the pack.
	Warnings []string
}

// projectSchemaState reads what discovery must converge onto: the project's
// registered types (with their declared definitions), and its current pending
// discovered pack. One helper so the pre-relationship read (which the semantic
// merge needs) and the pre-write re-read (which closes the pack upsert's
// read-modify-write race) cannot drift.
func (s *Service) projectSchemaState(ctx context.Context, projectID uuid.UUID) ([]RegisteredType, *DiscoveredSchemaSnapshot, error) {
	registered, err := s.repo.RegisteredTypes(ctx, projectID)
	if err != nil {
		return nil, nil, fmt.Errorf("read registered types: %w", err)
	}
	current, err := s.repo.CurrentDiscoveredSchema(ctx, projectID)
	if err != nil {
		return nil, nil, fmt.Errorf("read current discovered schema: %w", err)
	}
	return registered, current, nil
}

// registeredTypeNames returns the names of registered types in the read's own
// order. Callers that only key on names (the spelling resolver, the catalogue
// parent pass, the auto-apply gate) use this rather than a second query, so
// nothing can order or filter the same rows differently.
func registeredTypeNames(registered []RegisteredType) []string {
	names := make([]string, 0, len(registered))
	for _, t := range registered {
		names = append(names, t.Name)
	}
	return names
}

// TypeExtension records a proposal that would have redefined a registered type:
// the registered type it resolved to, the name the run proposed, and the parts
// of the proposal the registered declaration does not carry. The pack keeps the
// registered definition; the differing part is reported as a candidate extension
// instead of being written into the type (spec "A redefinition is reported, not
// written", design D4).
type TypeExtension struct {
	// ProposedName is the name the run proposed, before the spelling resolver or
	// the semantic classifier converged it onto ExtendsType.
	ProposedName string
	// ExtendsType is the registered type the proposal would have redefined.
	ExtendsType string
	// ProposedProperties holds the proposal's property definitions that the
	// registered type does not declare under the same type, keyed by name. It is
	// what the candidate row stores as its inferred schema.
	ProposedProperties map[string]any
	// AddedProperties lists, sorted, the proposed property names the registered
	// type does not declare.
	AddedProperties []string
	// ChangedProperties lists, sorted, the shared property names whose definition
	// differs from the registered type's in any facet — `type`, `enum`, `format`,
	// a numeric or length bound, `pattern`, `items`, `additionalProperties`,
	// `oneOf`/`anyOf`/`$ref`/`const`, or an annotation such as `description`.
	ChangedProperties []string
	// ChangedDefinition lists, sorted, the type-level schema keys the proposal
	// declares with a value the registered declaration does not carry (`type`,
	// `additionalProperties`, `oneOf`, …). `parent`, `properties` and `required`
	// are excluded: the edge is not discovery's, and the other two are compared on
	// their own.
	ChangedDefinition []string
	// MissingRequired lists, sorted, the required entries the proposal declares
	// that the registered type's own `required` list does not.
	MissingRequired []string
	// Confidence is the proposing type's own confidence, carried so the
	// extension row reads as a candidate rather than a fabricated one.
	Confidence float32
}

// Conflict renders the reason the proposal was refused, for the candidate row's
// extraction context.
func (e TypeExtension) Conflict() string {
	var parts []string
	if len(e.AddedProperties) > 0 {
		parts = append(parts, "adds properties "+strings.Join(e.AddedProperties, ", "))
	}
	if len(e.ChangedProperties) > 0 {
		parts = append(parts, "changes properties "+strings.Join(e.ChangedProperties, ", "))
	}
	if len(e.ChangedDefinition) > 0 {
		parts = append(parts, "changes the definition of "+strings.Join(e.ChangedDefinition, ", "))
	}
	if len(e.MissingRequired) > 0 {
		parts = append(parts, "requires "+strings.Join(e.MissingRequired, ", "))
	}
	if len(parts) == 0 {
		return "differs from the registered definition"
	}
	return "differs from the registered definition: " + strings.Join(parts, "; ")
}

// reconcileDiscoveredSchema collapses newly discovered types onto the names the
// project already uses (registered types first, then the current discovered
// pack) and merges every duplicate into one type. Existing pack entries are
// carried forward, so a run converges instead of dropping types another run
// found; only near-duplicate keys are normalized, and no graph object rows are
// touched.
//
// A name a registered type owns is judged against that type's declared
// definition (design D4). A proposal the declaration already covers is a reuse:
// the pack carries the registered definition, so applying it is a refresh rather
// than a widening. A proposal that adds a property, changes a shared property's
// definition (any facet, including `enum` or a bound), or requires an entry the
// declaration lacks is a redefinition: the pack still carries the registered
// definition and the differing part is returned as a
// TypeExtension for the caller to record (spec "A redefinition is reported, not
// written"). There is no ownership carve-out: this holds for a type discovery
// itself installed earlier, which is the silent widening this replaces.
func (s *Service) reconcileDiscoveredSchema(
	registered []RegisteredType,
	current *DiscoveredSchemaSnapshot,
	types []DiscoveredType,
	relationships []DiscoveredRelationship,
) reconciledDiscoveredSchema {
	resolver := typehygiene.NewResolver()
	for _, reg := range registered {
		resolver.Add(reg.Name)
	}
	var currentObjects, currentRelationships, currentUI JSONMap
	if current != nil {
		currentObjects = current.ObjectTypeSchemas
		currentRelationships = current.RelationshipTypeSchemas
		currentUI = current.UIConfigs
		for _, name := range sortedMapKeys(currentObjects) {
			resolver.ResolveOrAdd(name)
		}
	}

	canonicalTypes := make([]DiscoveredType, 0, len(types))
	for _, t := range types {
		proposed := t.TypeName
		t.TypeName = resolver.ResolveOrAdd(t.TypeName)
		if t.ProposedName == "" {
			t.ProposedName = proposed
		}
		canonicalTypes = append(canonicalTypes, t)
	}
	mergedTypes := mergeDiscoveredTypes(canonicalTypes)
	// Install an aligned type under the catalog's own parent, so the tree the
	// registry stores is the catalog's tree rather than a flat set of roots. The
	// model never chooses a parent; a type the project already owns keeps its edge.
	mergedTypes = s.applyCatalogParents(mergedTypes, registeredTypeNames(registered))

	canonicalRelationships := make([]DiscoveredRelationship, 0, len(relationships))
	for _, rel := range relationships {
		rel.SourceType = resolver.ResolveOrAdd(rel.SourceType)
		rel.TargetType = resolver.ResolveOrAdd(rel.TargetType)
		canonicalRelationships = append(canonicalRelationships, rel)
	}
	// One relationship name may carry only one direction. Two groups (or two
	// batches) proposing (A part_of B) and (B part_of A) are distinct triples but
	// one pack entry, so the inverse is dropped here and reported below.
	canonicalRelationships, inverseWarnings := dedupeDiscoveredRelationships(canonicalRelationships)
	var warnings []string
	warnings = append(warnings, inverseWarnings...)

	registeredDefs := registeredDefinitions(registered)
	objectSchemas := rekeyObjectSchemas(currentObjects, resolver)
	var extensions []TypeExtension
	generated := s.typesToObjectSchemas(mergedTypes)
	for _, name := range sortedMapKeys(generated) {
		schema := generated[name]
		def, isRegistered := registeredDefs[strings.ToLower(name)]
		if isRegistered {
			// A registered name never takes the proposal's definition, whether the
			// proposal is compatible (a reuse: carry the declared definition) or a
			// redefinition (refuse the difference, carry the declared definition and
			// report the extension below).
			objectSchemas[name] = declaredDefinition(def)
			proposal := mergedTypeFor(mergedTypes, name)
			if extension, different := extensionFor(name, schema, def, proposal); different {
				extensions = append(extensions, extension)
				if s.log != nil {
					s.log.Info("discovery proposal refused as a redefinition; recorded as a candidate extension",
						slog.String("proposed", extension.ProposedName),
						slog.String("registered", extension.ExtendsType),
						slog.String("conflict", extension.Conflict()))
				}
			}
			continue
		}
		if existing, ok := objectSchemas[name]; ok {
			objectSchemas[name] = mergeObjectSchemaValues(existing, schema)
			continue
		}
		objectSchemas[name] = schema
	}
	// The pack is carried forward across runs (one row, upserted in place), so an
	// entry for a registered name can predate this run. It is normalized too: the
	// row's declaration is the only definition discovery may put in the pack for
	// that name, so a union an earlier run wrote is replaced rather than reaching
	// apply. No extension is recorded here — the proposal that produced it was
	// reported by the run that made it.
	for _, name := range sortedMapKeys(objectSchemas) {
		def, ok := registeredDefs[strings.ToLower(name)]
		if !ok {
			continue
		}
		objectSchemas[name] = declaredDefinition(def)
	}
	uiConfigs := rekeyFlatMap(currentUI, resolver)
	for name, config := range s.typesToUIConfigs(mergedTypes) {
		uiConfigs[name] = config
	}
	relationshipSchemas := rekeyRelationshipSchemas(currentRelationships, resolver)
	// The stored pack may already say which way this edge runs. Merging the
	// reverse would union the endpoints into one symmetric type, so the stored
	// orientation wins and the opposite proposal is dropped and reported.
	canonicalRelationships, opposedWarnings := dropOpposedRelationshipOrientations(canonicalRelationships, relationshipSchemas)
	warnings = append(warnings, opposedWarnings...)
	freshRelationshipSchemas, schemaWarnings := s.relationshipsToSchemas(canonicalRelationships)
	warnings = append(warnings, schemaWarnings...)
	for name, schema := range freshRelationshipSchemas {
		if prior, ok := relationshipSchemas[name]; ok {
			// The pack is keyed by name: never let this run's narrower pair set
			// drop an endpoint an earlier run already contributed.
			relationshipSchemas[name] = mergeRelationshipSchemas(prior, schema)
			continue
		}
		relationshipSchemas[name] = schema
	}

	// A catalogue parent is assigned after the model has written a type's
	// properties, so a child can contradict an inherited declaration. The install
	// gate refuses such a pack as a whole, so reconcile the pack here instead of
	// handing the user an install that cannot succeed.
	s.reconcileInheritedDeclarations(objectSchemas, registeredAncestryFrom(registered))

	return reconciledDiscoveredSchema{
		Types:                   mergedTypes,
		Relationships:           canonicalRelationships,
		ObjectTypeSchemas:       objectSchemas,
		RelationshipTypeSchemas: relationshipSchemas,
		UIConfigs:               uiConfigs,
		Extensions:              extensions,
		Warnings:                warnings,
	}
}

// registeredDefinitions decodes each registered type's declared definition into
// a pack-shaped map, keyed by folded name. A row whose definition cannot be read
// is absent, so the caller falls back to carrying the proposal rather than
// refusing a type on an unreadable declaration. An empty object is a declaration
// that declares nothing — a real, if bare, definition — and is compared as such.
func registeredDefinitions(registered []RegisteredType) map[string]JSONMap {
	out := make(map[string]JSONMap, len(registered))
	for _, reg := range registered {
		if len(reg.Definition) == 0 {
			continue
		}
		def := JSONMap{}
		if err := json.Unmarshal(reg.Definition, &def); err != nil {
			continue
		}
		if def == nil {
			def = JSONMap{}
		}
		out[strings.ToLower(strings.TrimSpace(reg.Name))] = def
	}
	return out
}

// declaredDefinition copies a registered type's declared definition for the pack.
// It is deliberately verbatim: discoveryOwnedTypes classifies a row by exact jsonb
// equality between the pack declaration and the registry row's json_schema, so an
// entry that injected or dropped a key (a "parent" the row does not carry, say)
// would read as a project edit: the apply files it under curated_types and never
// rewrites it, instead of refreshing it. (preserved_types is the different class of
// a row the pack does not own — schema_id NULL or foreign — not this one.)
func declaredDefinition(def JSONMap) map[string]any {
	out := make(map[string]any, len(def))
	for key, value := range def {
		out[key] = value
	}
	return out
}

// mergedTypeFor returns the merged type a canonical name resolves to, so an
// extension record can name the run's own proposal spelling and carry its
// confidence.
func mergedTypeFor(types []DiscoveredType, canonicalName string) DiscoveredType {
	for _, t := range types {
		if strings.EqualFold(t.TypeName, canonicalName) {
			return t
		}
	}
	return DiscoveredType{TypeName: canonicalName}
}

// proposedNameOf returns the name the run proposed before it was converged onto
// canonicalName, falling back to the canonical spelling when the run proposed it
// under that name already.
func proposedNameOf(proposal DiscoveredType) string {
	if proposal.ProposedName != "" {
		return proposal.ProposedName
	}
	return proposal.TypeName
}

// extensionFor compares a proposal's pack-shaped definition against a registered
// type's declared definition. It reports different=true and an extension when the
// proposal would redefine the type. The rule is exactly this list:
//
//   - a proposed property the declaration does not declare;
//   - a shared property whose whole definition differs. Every facet is compared —
//     `type`, `enum`, `format`, a numeric or length bound, `pattern`, `items`,
//     `additionalProperties`, `oneOf`/`anyOf`/`$ref`/`const`, and an annotation
//     such as `description` or `title`. There is deliberately no "semantic facets
//     only" carve-out: a closed list of facets that count is a list that silently
//     misses the next keyword, and this record is what a reviewer reads before
//     deciding whether the extension is wanted;
//   - a proposed `required` entry the declaration's own `required` list lacks;
//   - a type-level schema key the proposal declares with a value the declaration
//     does not carry, excluding `parent` (the edge is not discovery's),
//     `properties` and `required` (compared above). The top-level `type` is the one
//     exception: a declaration that omits it is read as the `"object"` schema the
//     pack builder always emits, so a compatible reuse of a row stored without a
//     top-level `type` is not recorded as a redefinition on every run.
//
// A proposal that OMITS a declared property or a declared type-level key is a
// subset, not a redefinition: nothing is added or changed, so nothing is
// recorded. A narrowed `required` list is therefore not an extension either.
func extensionFor(canonicalName string, proposed any, declared JSONMap, proposal DiscoveredType) (TypeExtension, bool) {
	proposedDefinition := asPropertyMap(proposed)
	proposedProps := asPropertyMap(proposedDefinition["properties"])
	declaredProps := asPropertyMap(declared["properties"])
	declaredRequired := stringListSet(declared["required"])

	extension := TypeExtension{
		ProposedName:       proposedNameOf(proposal),
		ExtendsType:        canonicalName,
		ProposedProperties: make(map[string]any),
		Confidence:         proposal.Confidence,
	}
	for _, name := range sortedMapKeys(proposedProps) {
		proposedProp := proposedProps[name]
		declaredProp, ok := declaredProps[name]
		if !ok {
			extension.AddedProperties = append(extension.AddedProperties, name)
			extension.ProposedProperties[name] = proposedProp
			continue
		}
		if !jsonValueEqual(proposedProp, declaredProp) {
			extension.ChangedProperties = append(extension.ChangedProperties, name)
			extension.ProposedProperties[name] = proposedProp
		}
	}
	for _, name := range stringList(proposedDefinition["required"]) {
		if !declaredRequired[name] {
			extension.MissingRequired = append(extension.MissingRequired, name)
		}
	}
	extension.ChangedDefinition = changedTypeLevelKeys(proposedDefinition, declared)
	if len(extension.AddedProperties) == 0 && len(extension.ChangedProperties) == 0 &&
		len(extension.ChangedDefinition) == 0 && len(extension.MissingRequired) == 0 {
		return TypeExtension{}, false
	}
	return extension, true
}

// changedTypeLevelKeys returns, sorted, the keys the proposal declares at the type
// level with a value the declaration does not carry. `parent` is excluded because
// discovery does not own that edge (applyCatalogParents does), and `properties`
// and `required` because extensionFor compares them on their own. A key the
// proposal omits is not a change: it is a subset.
//
// The proposal side is the pack builder's shape (typesToObjectSchemas emits
// `type`, `description`, `required`, `properties` and an optional `parent`), while
// the declared side is the registry row's stored json_schema and may carry any
// type-level key.
// In a live run this branch therefore only reaches the declaration's own `type`:
// the pipeline proposes `"object"`, so a row declared with a different top-level
// type (or, before typeLevelKeysAgree, with none at all) is the only thing it can
// report. A type-level `title`/`description` the row carries is never compared
// because the proposal does not carry one; that is the stored-declaration shape
// this branch is written for, not the pipeline's. The direct unit test
// TestExtensionForComparesTypeLevelKeys exercises that fuller shape.
//
// `description` is excluded too: it is prose about the type, not part of its
// structural declaration, so a run that phrases the same type differently must
// not read as a redefinition of a registered name.
func changedTypeLevelKeys(proposed, declared map[string]any) []string {
	var changed []string
	for _, key := range sortedMapKeys(proposed) {
		switch key {
		case "parent", "properties", "required", "description":
			continue
		}
		declaredValue, declaredHas := declared[key]
		if typeLevelKeysAgree(key, proposed[key], declaredValue, declaredHas) {
			continue
		}
		changed = append(changed, key)
	}
	return changed
}

// typeLevelKeysAgree reports whether a proposed type-level key matches the
// declaration's. A declaration that omits the top-level `type` is read as
// `"object"`: that is what the pack builder always emits, and JSON Schema's
// implicit root type for a `properties`-bearing schema is `object`, so a
// `source='custom'` row written by an older path without a `type` is not a
// redefinition on every compatible reuse. Every other type-level key keeps the
// strict rule — a value the declaration does not carry is a change.
func typeLevelKeysAgree(key string, proposed, declared any, declaredHas bool) bool {
	if declaredHas {
		return jsonValueEqual(proposed, declared)
	}
	if key != "type" {
		return false
	}
	proposedType, ok := proposed.(string)
	return ok && proposedType == "object"
}

// asPropertyMap reads a `properties` value whatever map spelling decoded JSON
// into. JSONMap and map[string]any are distinct types, so both are accepted.
func asPropertyMap(value any) map[string]any {
	switch m := value.(type) {
	case map[string]any:
		return m
	case JSONMap:
		return map[string]any(m)
	}
	return nil
}

// jsonValueEqual compares two decoded JSON values by their canonical encoding, so
// a scalar and the equivalent []any spelling agree, and two maps that decoded in
// a different key order agree. `encoding/json` sorts map keys, so the encoding is
// canonical for the shapes a schema stores.
func jsonValueEqual(a, b any) bool {
	aJSON, aErr := json.Marshal(a)
	bJSON, bErr := json.Marshal(b)
	if aErr != nil || bErr != nil {
		return false
	}
	return string(aJSON) == string(bJSON)
}

// stringList reads a required-style list whatever slice spelling decoded JSON
// into.
func stringList(value any) []string {
	switch list := value.(type) {
	case []string:
		return list
	case JSONArray:
		// JSONArray is a named type over []any, so a `case []any` does not match
		// it: a caller that hands over a candidate row's required_properties
		// would silently get nil. Converting here keeps the helper honest for
		// both spellings.
		return stringList([]any(list))
	case []any:
		out := make([]string, 0, len(list))
		for _, item := range list {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

// stringListSet returns a set of a required-style list's entries.
func stringListSet(value any) map[string]bool {
	list := stringList(value)
	out := make(map[string]bool, len(list))
	for _, item := range list {
		out[item] = true
	}
	return out
}

// recordCandidateExtensions stores one candidate row per proposal this run
// refused as a redefinition. The row's TypeName is the registered type the
// proposal resolved to, its InferredSchema is the part of the proposal that type
// does not declare, and its status is CandidateStatusExtension, so a reviewer can
// tell a refused extension from a proposal for a new type. Best-effort: a failed
// insert is logged and never fails the run, exactly as the extraction candidates
// are.
func (s *Service) recordCandidateExtensions(ctx context.Context, jobID uuid.UUID, extensions []TypeExtension) {
	if len(extensions) == 0 {
		return
	}
	now := time.Now()
	for _, extension := range extensions {
		inferred := make(JSONMap, len(extension.ProposedProperties))
		for name, schema := range extension.ProposedProperties {
			inferred[name] = schema
		}
		candidate := &DiscoveryTypeCandidate{
			ID:                 uuid.New(),
			JobID:              jobID,
			TypeName:           extension.ExtendsType,
			Confidence:         extension.Confidence,
			InferredSchema:     inferred,
			RequiredProperties: toJSONStringArray(extension.MissingRequired),
			ExampleInstances:   JSONArray{},
			ExtractionContext: strPtr(fmt.Sprintf(
				"Candidate extension of %s: proposal %q %s",
				extension.ExtendsType, extension.ProposedName, extension.Conflict())),
			Status:    CandidateStatusExtension,
			CreatedAt: now,
			UpdatedAt: now,
		}
		if err := s.repo.CreateTypeCandidate(ctx, candidate); err != nil {
			s.log.Error("failed to store candidate extension",
				slog.String("job_id", jobID.String()),
				slog.String("type_name", extension.ExtendsType),
				logger.Error(err))
		}
	}
}

// mergeDiscoveredTypes groups types by normalized name and merges each group
// into one deterministic type. The highest-confidence member supplies the
// description and wins property conflicts; properties, required fields and
// examples are unioned.
func mergeDiscoveredTypes(types []DiscoveredType) []DiscoveredType {
	groups := make(map[string][]DiscoveredType, len(types))
	keys := make([]string, 0, len(types))
	for _, t := range types {
		key := typehygiene.NormalizeKey(t.TypeName)
		if key == "" {
			continue
		}
		if _, ok := groups[key]; !ok {
			keys = append(keys, key)
		}
		groups[key] = append(groups[key], t)
	}
	sort.Strings(keys)

	merged := make([]DiscoveredType, 0, len(keys))
	for _, key := range keys {
		group := groups[key]
		sort.SliceStable(group, func(i, j int) bool {
			if group[i].Confidence != group[j].Confidence {
				return group[i].Confidence > group[j].Confidence
			}
			if group[i].Frequency != group[j].Frequency {
				return group[i].Frequency > group[j].Frequency
			}
			return group[i].TypeName < group[j].TypeName
		})
		best := group[0]

		properties := make(map[string]any)
		requiredSet := make(map[string]bool)
		var required []string
		var examples []any
		exampleKeys := make(map[string]bool)
		totalFrequency := 0
		for _, member := range group {
			totalFrequency += member.Frequency
			for name, schema := range member.Properties {
				if _, exists := properties[name]; !exists {
					properties[name] = schema
				}
			}
			for _, name := range member.RequiredProperties {
				requiredSet[name] = true
			}
			for _, example := range member.ExampleInstances {
				key := fmt.Sprintf("%v", example)
				if exampleKeys[key] {
					continue
				}
				exampleKeys[key] = true
				examples = append(examples, example)
			}
		}
		for name := range requiredSet {
			if _, present := properties[name]; present {
				required = append(required, name)
			}
		}
		sort.Strings(required)
		if len(examples) > 5 {
			examples = examples[:5]
		}
		// The proposal name is the run's own spelling, recorded by the classifier
		// or the reconcile resolver before it converged this type onto one name.
		// The highest-confidence member supplies it, falling back to the first
		// member that carries one.
		proposedName := best.ProposedName
		if proposedName == "" {
			for _, member := range group {
				if member.ProposedName != "" {
					proposedName = member.ProposedName
					break
				}
			}
		}

		merged = append(merged, DiscoveredType{
			TypeName:           best.TypeName,
			ProposedName:       proposedName,
			Description:        best.Description,
			Confidence:         best.Confidence,
			Parent:             best.Parent,
			Properties:         properties,
			RequiredProperties: required,
			ExampleInstances:   examples,
			Frequency:          totalFrequency,
		})
	}
	sort.Slice(merged, func(i, j int) bool { return merged[i].TypeName < merged[j].TypeName })
	return merged
}

// filterRelationshipsByConfidence drops relationships whose confidence is below
// the discovery threshold, mirroring refineAndMergeTypes for types. A
// relationship the model is not confident about is not grounded enough to treat
// as fact, so it is left out of the refined pack rather than auto-applied.
func filterRelationshipsByConfidence(relationships []DiscoveredRelationship, minConfidence float32) []DiscoveredRelationship {
	out := make([]DiscoveredRelationship, 0, len(relationships))
	for _, r := range relationships {
		if r.Confidence >= minConfidence {
			out = append(out, r)
		}
	}
	return out
}

// dedupeDiscoveredRelationships keeps one relationship per source/relation/
// target triple, preferring the more confident proposal, and collapses the two
// orientations of one relationship name — (A part_of B) and (B part_of A) — into
// a single directional edge. The pack is keyed by relationship name, so keeping
// both would union their endpoints into a type whose source and target sets
// overlap: a symmetric declaration that installs the inverted edge, which
// extraction then follows (#1797).
//
// Within one run the higher-confidence orientation wins; a confidence tie falls
// back to the lexicographically smaller triple so the same proposals always
// produce the same pack. Each dropped inverse is returned as a warning, reported
// the way a failed relationship group is.
func dedupeDiscoveredRelationships(relationships []DiscoveredRelationship) ([]DiscoveredRelationship, []string) {
	byPair := make(map[string]DiscoveredRelationship, len(relationships))
	pairKeys := make([]string, 0, len(relationships))
	var warnings []string
	for _, rel := range relationships {
		pairKey := relationshipPairKey(rel)
		existing, ok := byPair[pairKey]
		if !ok {
			pairKeys = append(pairKeys, pairKey)
			byPair[pairKey] = rel
			continue
		}
		if relationshipTripleKey(rel) == relationshipTripleKey(existing) {
			// The same orientation again: keep the more confident copy.
			if rel.Confidence > existing.Confidence {
				byPair[pairKey] = rel
			}
			continue
		}
		if preferRelationshipOrientation(rel, existing) {
			byPair[pairKey] = rel
			warnings = append(warnings, inverseRelationshipWarning(existing, rel))
			continue
		}
		warnings = append(warnings, inverseRelationshipWarning(rel, existing))
	}
	sort.Strings(pairKeys)
	out := make([]DiscoveredRelationship, 0, len(pairKeys))
	for _, key := range pairKeys {
		out = append(out, byPair[key])
	}
	return out, warnings
}

// relationshipTripleKey identifies one directed edge: source, name, target.
func relationshipTripleKey(rel DiscoveredRelationship) string {
	return strings.ToLower(strings.TrimSpace(rel.SourceType)) + "\x00" +
		strings.ToLower(strings.TrimSpace(rel.RelationType)) + "\x00" +
		strings.ToLower(strings.TrimSpace(rel.TargetType))
}

// relationshipPairKey identifies an edge without its direction, so the two
// orientations of one name share a key.
func relationshipPairKey(rel DiscoveredRelationship) string {
	source := strings.ToLower(strings.TrimSpace(rel.SourceType))
	target := strings.ToLower(strings.TrimSpace(rel.TargetType))
	if target < source {
		source, target = target, source
	}
	return strings.ToLower(strings.TrimSpace(rel.RelationType)) + "\x00" + source + "\x00" + target
}

// preferRelationshipOrientation reports whether candidate should replace
// existing for the same name and pair. The more confident direction wins; a tie
// keeps the lexicographically smaller triple, so the choice does not depend on
// the order the groups answered in.
func preferRelationshipOrientation(candidate, existing DiscoveredRelationship) bool {
	if candidate.Confidence != existing.Confidence {
		return candidate.Confidence > existing.Confidence
	}
	return relationshipTripleKey(candidate) < relationshipTripleKey(existing)
}

// inverseRelationshipWarning names the orientation dedupe dropped, so the
// reviewer can see the model proposed the edge both ways.
func inverseRelationshipWarning(dropped, kept DiscoveredRelationship) string {
	return fmt.Sprintf("relationship %q proposed in both directions (%s/%s); kept %s -> %s (confidence %.2f), dropped %s -> %s (confidence %.2f)",
		kept.RelationType, kept.SourceType, kept.TargetType,
		kept.SourceType, kept.TargetType, kept.Confidence,
		dropped.SourceType, dropped.TargetType, dropped.Confidence)
}

// dropOpposedRelationshipOrientations removes an edge whose direction is the
// exact reverse of the orientation the project's stored pack already declares
// for that relationship name. The pack is keyed by name, so merging the two
// would union their endpoints into one symmetric declaration (#1797). The stored
// orientation wins because the pack carries no confidence to compare, and the
// dropped edge is reported so the reviewer sees the disagreement.
func dropOpposedRelationshipOrientations(relationships []DiscoveredRelationship, prior JSONMap) ([]DiscoveredRelationship, []string) {
	if len(relationships) == 0 || len(prior) == 0 {
		return relationships, nil
	}
	kept := make([]DiscoveredRelationship, 0, len(relationships))
	var warnings []string
	for _, rel := range relationships {
		priorMap, isMap := prior[rel.RelationType].(map[string]any)
		if isMap {
			incoming := map[string]any{
				"sourceTypes": []string{rel.SourceType},
				"targetTypes": []string{rel.TargetType},
			}
			if relationshipDefinitionOpposes(priorMap, incoming) {
				warnings = append(warnings, invertedRelationshipWarning(rel.RelationType, incoming, priorMap))
				continue
			}
		}
		kept = append(kept, rel)
	}
	return kept, warnings
}

// rekeyObjectSchemas normalizes existing pack keys onto canonical names. Two
// old keys that collapse (Organization/Organisation) have their schemas merged
// so neither property set is lost.
func rekeyObjectSchemas(schemas JSONMap, resolver *typehygiene.Resolver) JSONMap {
	out := make(JSONMap, len(schemas))
	for _, key := range sortedMapKeys(schemas) {
		canonical := resolver.ResolveOrAdd(key)
		if existing, ok := out[canonical]; ok {
			out[canonical] = mergeObjectSchemaValues(existing, schemas[key])
			continue
		}
		out[canonical] = schemas[key]
	}
	return out
}

// rekeyFlatMap normalizes map keys (UI configs) onto canonical names. Values
// are not type-bearing; last key in sorted order wins on collision.
func rekeyFlatMap(values JSONMap, resolver *typehygiene.Resolver) JSONMap {
	out := make(JSONMap, len(values))
	for _, key := range sortedMapKeys(values) {
		out[resolver.ResolveOrAdd(key)] = values[key]
	}
	return out
}

// rekeyRelationshipSchemas normalizes the type references inside existing
// relationship definitions so they match the reconciled object type names.
func rekeyRelationshipSchemas(schemas JSONMap, resolver *typehygiene.Resolver) JSONMap {
	out := make(JSONMap, len(schemas))
	for _, key := range sortedMapKeys(schemas) {
		out[key] = rekeyRelationshipValue(schemas[key], resolver)
	}
	return out
}

func rekeyRelationshipValue(value any, resolver *typehygiene.Resolver) any {
	definition, ok := value.(map[string]any)
	if !ok {
		return value
	}
	out := make(map[string]any, len(definition))
	for field, fieldValue := range definition {
		out[field] = fieldValue
	}
	for _, field := range []string{"sourceTypes", "targetTypes"} {
		switch names := definition[field].(type) {
		case []string:
			rewritten := make([]string, len(names))
			for i, name := range names {
				rewritten[i] = resolver.ResolveOrAdd(name)
			}
			out[field] = rewritten
		case []any:
			rewritten := make([]any, len(names))
			for i, name := range names {
				if s, ok := name.(string); ok {
					rewritten[i] = resolver.ResolveOrAdd(s)
				} else {
					rewritten[i] = name
				}
			}
			out[field] = rewritten
		}
	}
	return out
}

func mergeObjectSchemaValues(existing, incoming any) any {
	existingMap, ok := existing.(map[string]any)
	if !ok {
		return incoming
	}
	incomingMap, ok := incoming.(map[string]any)
	if !ok {
		return incoming
	}
	out := make(map[string]any, len(existingMap)+len(incomingMap))
	for key, value := range existingMap {
		out[key] = value
	}
	for key, value := range incomingMap {
		if key == "properties" {
			out[key] = mergePropertyMaps(existingMap[key], value)
			continue
		}
		if key == "required" {
			out[key] = mergeStringLists(existingMap[key], value)
			continue
		}
		out[key] = value
	}
	return out
}

func mergePropertyMaps(existing, incoming any) any {
	existingMap, ok := existing.(map[string]any)
	if !ok {
		return incoming
	}
	incomingMap, ok := incoming.(map[string]any)
	if !ok {
		return incoming
	}
	out := make(map[string]any, len(existingMap)+len(incomingMap))
	for key, value := range existingMap {
		out[key] = value
	}
	for key, value := range incomingMap {
		if _, exists := out[key]; !exists {
			out[key] = value
		}
	}
	return out
}

func mergeStringLists(existing, incoming any) any {
	seen := make(map[string]bool)
	var out []string
	add := func(value any) {
		switch list := value.(type) {
		case []string:
			for _, item := range list {
				if !seen[item] {
					seen[item] = true
					out = append(out, item)
				}
			}
		case []any:
			for _, item := range list {
				if s, ok := item.(string); ok && !seen[s] {
					seen[s] = true
					out = append(out, s)
				}
			}
		}
	}
	add(existing)
	add(incoming)
	sort.Strings(out)
	return out
}

func sortedMapKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// discoveredTypeJSON is the stored shape of one discovered type in the job's
// refined-types array. The parent is omitted when the catalog declared none, so
// the stored job does not carry an empty edge.
func discoveredTypeJSON(t DiscoveredType) map[string]any {
	entry := map[string]any{
		"type_name":           t.TypeName,
		"description":         t.Description,
		"confidence":          t.Confidence,
		"properties":          t.Properties,
		"required_properties": t.RequiredProperties,
		"example_instances":   t.ExampleInstances,
		"frequency":           t.Frequency,
	}
	if t.Parent != "" {
		entry["parent"] = t.Parent
	}
	return entry
}

// buildIncludedTypeSchemas turns a finalize request's types into the object
// definitions and UI configs the pack stores. Relationship-like types are graph
// edges, not entities, so they are filtered out here rather than installed as an
// empty object type.
func (s *Service) buildIncludedTypeSchemas(types []IncludedType) (JSONMap, JSONMap) {
	objectTypeSchemas := make(JSONMap)
	uiConfigs := make(JSONMap)
	for _, t := range types {
		// Skip types that should be graph edges, not entity objects
		// (e.g. "Relationship", "CharacterRelationship", "Friendship").
		if extraction.IsRelationshipObjectType(t.TypeName) {
			s.log.Debug("filtering relationship-like type from object schemas",
				slog.String("type_name", t.TypeName))
			continue
		}
		definition := map[string]any{
			"type":        "object",
			"description": t.Description,
			"required":    t.RequiredProperties,
			"properties":  t.Properties,
		}
		// The description travels inside the definition, which is where
		// BuildEntityExtractionPrompt reads it; ui_configs is for the UI (#1806).
		// A type the catalog placed under a canonical supertype carries that edge
		// into the installed pack, exactly as the reconciler's own schemas do;
		// the install tree gate validates and projects it.
		if t.Parent != "" {
			definition["parent"] = t.Parent
		}
		objectTypeSchemas[t.TypeName] = definition
		icon := s.suggestIconForType(t.TypeName)
		color := s.generateColorForType(t.TypeName)
		// A type aligned onto a canonical taxonomy entry inherits its curated UI
		// accent, so the taxonomy's Tabler icon reaches the installed schema
		// instead of the name-guessed fallback.
		if taxIcon, taxColor, ok := s.taxonomyUIStyle(t.TypeName); ok {
			if taxIcon != "" {
				icon = taxIcon
			}
			if taxColor != "" {
				color = taxColor
			}
		}
		uiConfigs[t.TypeName] = map[string]any{
			"icon":        icon,
			"color":       color,
			"displayName": t.TypeName,
			"description": t.Description,
		}
		if cat, ok := s.taxonomyCategory(t.TypeName); ok && cat != "" {
			// Category is a free-form ui_configs key the UI reads for grouping.
			uiConfigs[t.TypeName].(map[string]any)["category"] = cat
		}
	}
	return objectTypeSchemas, uiConfigs
}

func (s *Service) typesToObjectSchemas(types []DiscoveredType) JSONMap {
	schemas := make(JSONMap)
	for _, t := range types {
		definition := map[string]any{
			"type":        "object",
			"description": t.Description,
			"required":    t.RequiredProperties,
			"properties":  t.Properties,
		}
		// The description must travel inside the object definition: it is the
		// only place BuildEntityExtractionPrompt reads it from, and a pack that
		// omits it hands extraction a bare list of type names (#1806). The
		// relationship half already carries it; this is the object half.
		// The catalog parent is written into the definition, which is where the
		// install tree gate reads a declared edge (schemas.TypeNodeFromDefinition).
		if t.Parent != "" {
			definition["parent"] = t.Parent
		}
		schemas[t.TypeName] = definition
	}
	return schemas
}

func (s *Service) relationshipsToSchemas(relationships []DiscoveredRelationship) (JSONMap, []string) {
	schemas := make(JSONMap)
	var warnings []string
	for _, r := range relationships {
		incoming := map[string]any{
			"sourceTypes": []string{r.SourceType},
			"targetTypes": []string{r.TargetType},
			"cardinality": r.Cardinality,
			"description": r.Description,
		}
		existing, ok := schemas[r.RelationType]
		if !ok {
			schemas[r.RelationType] = incoming
			continue
		}
		if existingMap, isMap := existing.(map[string]any); isMap && relationshipDefinitionOpposes(existingMap, incoming) {
			// Two names can normalise onto one catalog name with opposite
			// directions. Unioning them would make the type symmetric, so the
			// first orientation stays and the other is reported (#1797).
			warnings = append(warnings, invertedRelationshipWarning(r.RelationType, incoming, existingMap))
			continue
		}
		// The pack keys relationships by name, so two discovered pairs that
		// normalise onto one catalog name (an invented episode→person edge and a
		// movie→person one both becoming featured_actor) must union their
		// endpoints. Letting the later pair win would silently drop the earlier
		// edge from the installed pack.
		schemas[r.RelationType] = mergeRelationshipEndpoints(existing, incoming)
	}
	return schemas, warnings
}

// mergeRelationshipEndpoints unions the endpoint lists of two relationship
// definitions that share one name, keeping the first definition's description
// and cardinality. Empty endpoint names are dropped, and duplicates collapse, so
// the result is deterministic for a given input order.
func mergeRelationshipEndpoints(existing, incoming any) any {
	existingMap, ok := existing.(map[string]any)
	if !ok {
		return incoming
	}
	incomingMap, ok := incoming.(map[string]any)
	if !ok {
		return existing
	}
	out := make(map[string]any, len(existingMap))
	for key, value := range existingMap {
		out[key] = value
	}
	for _, key := range []string{"sourceTypes", "targetTypes"} {
		out[key] = unionEndpoints(existingMap[key], incomingMap[key])
	}
	return out
}

// mergeRelationshipSchemas folds a prior pack's relationship definition into the
// one this run discovered. The endpoint lists are unioned (the pack is keyed by
// name, so a run that rediscovers only one of a name's pairs must not drop the
// pairs an earlier run contributed), while the description and cardinality stay
// the fresh run's.
//
// A prior definition whose source and target sets overlap cannot say which way
// the edge runs: it is the product of an earlier union of both orientations
// (#1797). This run's directional definition replaces it instead of inheriting
// the overlap, so a stored symmetric entry heals on the next run.
func mergeRelationshipSchemas(prior, current any) any {
	priorMap, ok := prior.(map[string]any)
	if !ok {
		return current
	}
	currentMap, ok := current.(map[string]any)
	if !ok {
		return prior
	}
	if relationshipEndpointsOverlap(priorMap) {
		return current
	}
	out := make(map[string]any, len(currentMap))
	for key, value := range currentMap {
		out[key] = value
	}
	for _, key := range []string{"sourceTypes", "targetTypes"} {
		out[key] = unionEndpoints(priorMap[key], currentMap[key])
	}
	return out
}

// unionEndpoints appends the incoming endpoint names that are not already in the
// existing list, preserving order and dropping blank names. Values from a stored
// JSONB pack are []any, so every shape a definition can carry is accepted.
func unionEndpoints(existing, incoming any) []string {
	out := make([]string, 0, 4)
	seen := make(map[string]bool, 4)
	for _, list := range []any{existing, incoming} {
		for _, name := range endpointNames(list) {
			trimmed := strings.TrimSpace(name)
			if trimmed == "" || seen[strings.ToLower(trimmed)] {
				continue
			}
			seen[strings.ToLower(trimmed)] = true
			out = append(out, trimmed)
		}
	}
	return out
}

// endpointSet folds an endpoint list into a lowercase set.
func endpointSet(value any) map[string]bool {
	names := endpointNames(value)
	set := make(map[string]bool, len(names))
	for _, name := range names {
		trimmed := strings.ToLower(strings.TrimSpace(name))
		if trimmed != "" {
			set[trimmed] = true
		}
	}
	return set
}

// definitionCovers reports whether a relationship definition declares the
// source -> target pair, case-insensitively.
func definitionCovers(def map[string]any, source, target string) bool {
	sources := endpointSet(def["sourceTypes"])
	targets := endpointSet(def["targetTypes"])
	return sources[strings.ToLower(strings.TrimSpace(source))] &&
		targets[strings.ToLower(strings.TrimSpace(target))]
}

// relationshipDefinitionOpposes reports whether incoming declares the reverse of
// a pair existing already declares. Only a single-pair incoming definition is
// judged: relationshipsToSchemas builds every incoming entry from one
// discovered edge. A pair existing already covers in the same direction is not
// opposing — that is a duplicate, and a symmetric stored entry covers both.
func relationshipDefinitionOpposes(existing, incoming map[string]any) bool {
	sources := endpointNames(incoming["sourceTypes"])
	targets := endpointNames(incoming["targetTypes"])
	if len(sources) != 1 || len(targets) != 1 {
		return false
	}
	source, target := strings.TrimSpace(sources[0]), strings.TrimSpace(targets[0])
	if source == "" || target == "" || strings.EqualFold(source, target) {
		return false
	}
	return !definitionCovers(existing, source, target) && definitionCovers(existing, target, source)
}

// relationshipEndpointsOverlap reports whether a relationship definition's
// source and target sets share a name. A directional definition's sets are
// disjoint (several sources may share one target — featured_actor's
// Movie/TVSeries -> Person — but no target is also a source). A single
// self-loop pair (A -> A) has identical singleton sets and is still directional.
func relationshipEndpointsOverlap(def map[string]any) bool {
	sources := endpointSet(def["sourceTypes"])
	targets := endpointSet(def["targetTypes"])
	if len(sources) == 0 || len(targets) == 0 || (len(sources) == 1 && len(targets) == 1) {
		return false
	}
	for name := range sources {
		if targets[name] {
			return true
		}
	}
	return false
}

// endpointPair reads the first source and target name of a definition, for a
// warning that names what was dropped.
func endpointPair(def map[string]any) (source, target string) {
	sources := endpointNames(def["sourceTypes"])
	targets := endpointNames(def["targetTypes"])
	if len(sources) > 0 {
		source = sources[0]
	}
	if len(targets) > 0 {
		target = targets[0]
	}
	return source, target
}

// invertedRelationshipWarning names an orientation dropped to keep one
// relationship name directional.
func invertedRelationshipWarning(name string, dropped, kept map[string]any) string {
	droppedSource, droppedTarget := endpointPair(dropped)
	keptSource, keptTarget := endpointPair(kept)
	return fmt.Sprintf("relationship %q proposed in the opposite direction (%s -> %s); kept the stored orientation %s -> %s",
		name, droppedSource, droppedTarget, keptSource, keptTarget)
}

// endpointNames reads an endpoint value in any of the shapes a relationship
// definition uses: a plural []string, a JSONB []any, or a single name.
func endpointNames(value any) []string {
	switch t := value.(type) {
	case []string:
		return t
	case []any:
		out := make([]string, 0, len(t))
		for _, e := range t {
			if s, ok := e.(string); ok {
				out = append(out, s)
			}
		}
		return out
	case string:
		if strings.TrimSpace(t) == "" {
			return nil
		}
		return []string{t}
	}
	return nil
}

func (s *Service) typesToUIConfigs(types []DiscoveredType) JSONMap {
	configs := make(JSONMap)
	for _, t := range types {
		icon := s.suggestIconForType(t.TypeName)
		color := s.generateColorForType(t.TypeName)
		if taxIcon, taxColor, ok := s.taxonomyUIStyle(t.TypeName); ok {
			if taxIcon != "" {
				icon = taxIcon
			}
			if taxColor != "" {
				color = taxColor
			}
		}
		cfg := map[string]any{
			"icon":        icon,
			"color":       color,
			"displayName": t.TypeName,
			"description": t.Description,
		}
		if cat, ok := s.taxonomyCategory(t.TypeName); ok && cat != "" {
			cfg["category"] = cat
		}
		configs[t.TypeName] = cfg
	}
	return configs
}

func (s *Service) suggestIconForType(typeName string) string {
	lower := strings.ToLower(typeName)
	switch {
	case strings.Contains(lower, "decision"):
		return "check-circle"
	case strings.Contains(lower, "requirement"):
		return "file-text"
	case strings.Contains(lower, "task"):
		return "list"
	case strings.Contains(lower, "issue"):
		return "alert-triangle"
	case strings.Contains(lower, "risk"):
		return "alert-triangle"
	case strings.Contains(lower, "person"), strings.Contains(lower, "user"):
		return "user"
	case strings.Contains(lower, "team"), strings.Contains(lower, "group"):
		return "users"
	case strings.Contains(lower, "component"), strings.Contains(lower, "system"):
		return "box"
	case strings.Contains(lower, "document"):
		return "file"
	case strings.Contains(lower, "meeting"):
		return "calendar"
	default:
		return "circle"
	}
}

func (s *Service) generateColorForType(typeName string) string {
	colors := []string{
		"#3B82F6", // Blue
		"#10B981", // Green
		"#F59E0B", // Amber
		"#EF4444", // Red
		"#8B5CF6", // Purple
		"#EC4899", // Pink
		"#06B6D4", // Cyan
		"#84CC16", // Lime
	}

	var hash int
	for _, c := range typeName {
		hash = int(c) + ((hash << 5) - hash)
	}
	if hash < 0 {
		hash = -hash
	}

	return colors[hash%len(colors)]
}

// blockedTypesForMCP converts the domain's refusal report into the shape the
// MCP adapter's response marshals. BlockedTypes is carried through so the agent
// that called finalize-discovery — the caller that asked for the types — can
// report which generated names were refused and why, instead of only seeing a
// smaller installed count.
func blockedTypesForMCP(blocked []BlockedGeneratedType) []mcp.DiscoveryBlockedType {
	if len(blocked) == 0 {
		return nil
	}
	out := make([]mcp.DiscoveryBlockedType, 0, len(blocked))
	for _, entry := range blocked {
		out = append(out, mcp.DiscoveryBlockedType{TypeName: entry.TypeName, Reason: entry.Reason})
	}
	return out
}

// FinalizeDiscoveryFromMCP is the mcp.DiscoveryFinalizer interface implementation.
// It adapts the loosely-typed MCP request into the typed FinalizeDiscovery call.
func (s *Service) FinalizeDiscoveryFromMCP(ctx context.Context, req interface{}) (interface{}, error) {
	// req is mcp.DiscoveryFinalizeRequest passed as interface{} — re-marshal to decode.
	b, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("FinalizeDiscoveryFromMCP marshal: %w", err)
	}
	var r mcp.DiscoveryFinalizeRequest
	if err := json.Unmarshal(b, &r); err != nil {
		return nil, fmt.Errorf("FinalizeDiscoveryFromMCP unmarshal: %w", err)
	}

	projectUUID, err := uuid.Parse(r.ProjectID)
	if err != nil {
		return nil, apperror.ErrBadRequest.WithMessage("invalid project_id")
	}

	// Resolve org from project
	orgID, err := s.repo.GetProjectOrgID(ctx, projectUUID)
	if err != nil {
		return nil, fmt.Errorf("resolve org from project: %w", err)
	}

	// Resolve job ID: use explicit job_id, or create a minimal stub job from document_id.
	// We do NOT call StartDiscovery here because that launches a background goroutine
	// that runs full LLM-based discovery — producing an orphaned schema whose result
	// is immediately discarded. Instead, create a pre-completed stub job so
	// FinalizeDiscovery can link the schema to a valid job row without side effects.
	jobID, err := uuid.Parse(r.JobID)
	if err != nil {
		// No valid job_id — create stub from document_id if provided.
		if r.DocumentID == "" {
			return nil, apperror.ErrBadRequest.WithMessage("either job_id or document_id is required")
		}
		if _, parseErr := uuid.Parse(r.DocumentID); parseErr != nil {
			return nil, apperror.ErrBadRequest.WithMessage("invalid document_id")
		}
		kbPurpose, _ := s.repo.GetProjectInfo(ctx, projectUUID)
		stub := &DiscoveryJob{
			ID:             uuid.New(),
			OrganizationID: orgID,
			ProjectID:      projectUUID,
			Status:         StatusCompleted,
			KBPurpose:      kbPurpose,
			Progress:       JSONMap{"message": "stub job created by MCP finalize"},
			Config:         JSONMap{"document_ids": []string{r.DocumentID}},
			AppliedReport:  JSONMap{},
		}
		if createErr := s.repo.Create(ctx, stub); createErr != nil {
			return nil, fmt.Errorf("create stub discovery job: %w", createErr)
		}
		jobID = stub.ID
	}

	inReq := &FinalizeDiscoveryRequest{
		Mode:       r.Mode,
		PackName:   r.PackName,
		DocumentID: r.DocumentID,
	}
	if r.ExistingPackID != "" {
		ep, err := uuid.Parse(r.ExistingPackID)
		if err != nil {
			return nil, apperror.ErrBadRequest.WithMessage("invalid existing_pack_id")
		}
		inReq.ExistingPackID = &ep
	}

	// Convert included types
	for _, t := range r.IncludedTypes {
		it := IncludedType{}
		if v, ok := t["type_name"].(string); ok {
			it.TypeName = v
		}
		if v, ok := t["description"].(string); ok {
			it.Description = v
		}
		// The catalog parent travels with the type so an MCP-finalized pack keeps
		// the tree edge the reconciler declared.
		if v, ok := t["parent"].(string); ok {
			it.Parent = v
		}
		if v, ok := t["properties"].(map[string]any); ok {
			it.Properties = v
		}
		if v, ok := t["frequency"].(float64); ok {
			it.Frequency = int(v)
		}
		inReq.IncludedTypes = append(inReq.IncludedTypes, it)
	}

	// Convert included relationships
	for _, rel := range r.IncludedRels {
		ir := IncludedRelationship{}
		if v, ok := rel["source_type"].(string); ok {
			ir.SourceType = v
		}
		if v, ok := rel["target_type"].(string); ok {
			ir.TargetType = v
		}
		if v, ok := rel["relation_type"].(string); ok {
			ir.RelationType = v
		}
		if v, ok := rel["description"].(string); ok {
			ir.Description = v
		}
		if v, ok := rel["cardinality"].(string); ok {
			ir.Cardinality = v
		}
		inReq.IncludedRelationships = append(inReq.IncludedRelationships, ir)
	}

	resp, err := s.FinalizeDiscovery(ctx, jobID, projectUUID, inReq)
	if err != nil {
		return nil, err
	}

	// Update domain_name on the source document so classifiers and tests can read it.
	if r.DocumentID != "" && s.docSvc != nil {
		domainLabel := "new_domain"
		if r.Mode == "extend" {
			domainLabel = "existing_domain"
		}
		// Agent explicitly confirmed the schema — confidence is 1.0.
		conf := float32(1.0)
		schemaIDStr := resp.SchemaID.String()
		// Only pass pack_name when it is non-empty (extend mode omits it).
		// Passing an empty string would overwrite the document's existing domain name.
		var packNamePtr *string
		if r.PackName != "" {
			packNamePtr = &r.PackName
		}
		if updateErr := s.docSvc.UpdateDomainClassification(ctx, r.DocumentID, packNamePtr, &conf, map[string]any{
			"stage":           domainLabel,
			"matchedSchemaId": schemaIDStr,
		}, true); updateErr != nil {
			s.log.Warn("failed to update document domain classification", slog.String("doc_id", r.DocumentID), slog.Any("err", updateErr))
		}
	}

	return mcp.DiscoveryFinalizeResponse{
		SchemaID:     resp.SchemaID.String(),
		Message:      resp.Message,
		BlockedTypes: blockedTypesForMCP(resp.BlockedTypes),
	}, nil
}

func toJSONArray(items []any) JSONArray {
	if items == nil {
		return JSONArray{}
	}
	return JSONArray(items)
}

// toJSONStringArray converts names into the jsonb array a candidate row stores.
func toJSONStringArray(names []string) JSONArray {
	if len(names) == 0 {
		return JSONArray{}
	}
	out := make(JSONArray, len(names))
	for i, name := range names {
		out[i] = name
	}
	return out
}

// extractionPrompts is a local mirror of extraction.SchemaExtractionPrompts
// used to avoid an import cycle between discoveryjobs and extraction packages.
// Fingerprint is not part of the extraction surface: it is written into the
// stored JSON as `__fingerprint` so a later discovery run can skip regenerating
// identical hints, and the extraction worker ignores it.
type extractionPrompts struct {
	DomainContext     string            `json:"domainContext,omitempty"`
	TypeHints         map[string]string `json:"typeHints,omitempty"`
	RelationshipHints map[string]string `json:"relationshipHints,omitempty"`
	NegativeExamples  []string          `json:"negativeExamples,omitempty"`
	Fingerprint       string            `json:"__fingerprint,omitempty"`
}

// generateExtractionPrompts calls the LLM to produce per-schema extraction hints
// based on the discovered types and relationships from a discovery job.
func (s *Service) generateExtractionPrompts(
	ctx context.Context,
	types []DiscoveredType,
	relationships []DiscoveredRelationship,
	kbPurpose string,
) (*extractionPrompts, error) {
	ctx, span := tracing.Start(ctx, "discovery.generate_prompts",
		attribute.Int("memory.discovery.type_count", len(types)),
		attribute.Int("memory.discovery.relationship_count", len(relationships)),
	)
	defer span.End()

	if s.modelFactory == nil {
		span.SetAttributes(attribute.String("error", "modelFactory is nil"))
		s.log.Warn("generateExtractionPrompts: modelFactory is nil, cannot generate extraction prompts")
		return nil, nil
	}

	// Build a compact type summary for the prompt.
	var sb strings.Builder
	sb.WriteString("Knowledge base purpose: ")
	sb.WriteString(kbPurpose)
	sb.WriteString("\n\nDiscovered entity types:\n")
	for _, t := range types {
		fmt.Fprintf(&sb, "- %s: %s\n", t.TypeName, t.Description)
	}
	if len(relationships) > 0 {
		sb.WriteString("\nDiscovered relationships:\n")
		for _, r := range relationships {
			fmt.Fprintf(&sb, "- %s -[%s]-> %s\n", r.SourceType, r.RelationType, r.TargetType)
		}
	}

	prompt := fmt.Sprintf(`You are an expert knowledge extraction system. Given the schema below, generate concise extraction guidance.

%s

Return ONLY valid JSON with this exact structure:
{
  "domainContext": "<1-2 sentence domain description to guide entity extraction>",
  "typeHints": {
    "<TypeName>": "<short extraction hint for this type>"
  },
  "relationshipHints": {
    "<RelationType>": "<short hint for extracting this relationship>"
  },
  "negativeExamples": [
    "<example of what NOT to extract>"
  ]
}`, sb.String())

	// Pass span ctx so discovery.llm_complete is a child of discovery.generate_prompts.
	response, err := s.completeWithLLM(ctx, prompt)
	if err != nil {
		span.SetAttributes(attribute.String("error", err.Error()))
		return nil, fmt.Errorf("generateExtractionPrompts LLM call: %w", err)
	}
	span.SetAttributes(
		attribute.Int("memory.discovery.raw_response_length", len(response)),
		attribute.Int("memory.discovery.prompt_length", len(prompt)),
	)

	clean := extractJSON(response, "domainContext")
	var prompts extractionPrompts
	if err := json.NewDecoder(strings.NewReader(clean)).Decode(&prompts); err != nil {
		span.SetAttributes(attribute.String("error", fmt.Sprintf("parse: %s", err.Error())))
		return nil, fmt.Errorf("generateExtractionPrompts parse response: %w", err)
	}
	span.SetAttributes(
		attribute.Int("memory.discovery.domain_context_length", len(prompts.DomainContext)),
		attribute.Int("memory.discovery.type_hints_count", len(prompts.TypeHints)),
		attribute.Int("memory.discovery.relationship_hints_count", len(prompts.RelationshipHints)),
		attribute.Int("memory.discovery.negative_examples_count", len(prompts.NegativeExamples)),
	)
	prompts.Fingerprint = extractionPromptsFingerprint(types, relationships, kbPurpose)
	return &prompts, nil
}

// extractionPromptsFingerprint hashes the inputs that fully determine the
// generated extraction hints, so a later discovery run over an unchanged schema
// can reuse the stored hints instead of paying for another LLM call. It is a
// content hash, not an identity: any change to a type name/description, a
// relationship triple, or the project purpose changes the fingerprint.
func extractionPromptsFingerprint(types []DiscoveredType, relationships []DiscoveredRelationship, kbPurpose string) string {
	h := sha256.New()
	_, _ = io.WriteString(h, kbPurpose)
	_, _ = io.WriteString(h, "\x00")
	typeNames := make([]string, 0, len(types))
	byType := make(map[string]DiscoveredType, len(types))
	for _, t := range types {
		typeNames = append(typeNames, t.TypeName)
		byType[t.TypeName] = t
	}
	sort.Strings(typeNames)
	for _, name := range typeNames {
		_, _ = io.WriteString(h, name)
		_, _ = io.WriteString(h, "\x00")
		_, _ = io.WriteString(h, byType[name].Description)
		_, _ = io.WriteString(h, "\x00")
	}
	relKeys := make([]string, 0, len(relationships))
	for _, r := range relationships {
		relKeys = append(relKeys, r.SourceType+"\x00"+r.RelationType+"\x00"+r.TargetType)
	}
	sort.Strings(relKeys)
	for _, k := range relKeys {
		_, _ = io.WriteString(h, k)
		_, _ = io.WriteString(h, "\x00")
	}
	return hex.EncodeToString(h.Sum(nil))
}

// strPtr returns a pointer to the given string value.
func strPtr(s string) *string { return &s }

// loadDocumentText fetches the raw text content of a document by ID.
// Returns empty string on any error (enrichment is best-effort).
// Tries context project ID first (MCP/handler path), then falls back to
// an unscoped query by document ID alone (direct service call path).
func (s *Service) loadDocumentText(ctx context.Context, documentID string) string {
	if documentID == "" || s.docSvc == nil {
		return ""
	}
	projectID := auth.ProjectIDFromContext(ctx)
	if projectID != "" {
		doc, err := s.docSvc.GetContentByID(ctx, projectID, documentID)
		if err == nil && doc != nil && doc.Content != nil {
			return *doc.Content
		}
	}
	// Fallback: load directly from DB without project scope (direct service call path).
	return s.repo.GetDocumentContent(ctx, documentID)
}
