package graph

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
	"golang.org/x/sync/errgroup"

	"github.com/emergent-company/emergent.memory/domain/events"
	"github.com/emergent-company/emergent.memory/domain/extraction/agents"
	"github.com/emergent-company/emergent.memory/domain/pipeline"

	"github.com/emergent-company/emergent.memory/internal/database"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
	"github.com/emergent-company/emergent.memory/pkg/branchorigin"
	"github.com/emergent-company/emergent.memory/pkg/embeddings"
	"github.com/emergent-company/emergent.memory/pkg/embeddingtext"
	"github.com/emergent-company/emergent.memory/pkg/logger"
	"github.com/emergent-company/emergent.memory/pkg/mathutil"
)

// ExtractionSchemas contains object and relationship schemas.
type ExtractionSchemas struct {
	ObjectSchemas       map[string]agents.ObjectSchema
	RelationshipSchemas map[string]agents.RelationshipSchema
}

// SchemaProvider provides access to template pack schemas for validation.
type SchemaProvider interface {
	GetProjectSchemas(ctx context.Context, projectID string) (*ExtractionSchemas, error)
	// InvalidateProjectCache evicts the cached schemas for a project so the next
	// call to GetProjectSchemas fetches fresh data from the database. Call this
	// after any schema install, update, or removal.
	InvalidateProjectCache(projectID string)
}

// InverseTypeProvider resolves inverse relationship types from template pack schemas.
// For a given project and relationship type (e.g. "PARENT_OF"), it returns the inverse
// type key (e.g. "CHILD_OF") if the template pack declares an inverseType field.
type InverseTypeProvider interface {
	GetInverseType(ctx context.Context, projectID string, relType string) (string, bool)
}

// EmbeddingService provides embedding generation for triplet text.
type EmbeddingService interface {
	EmbedQuery(ctx context.Context, query string) ([]float32, error)
	// EmbedDocument embeds *stored* text with the document task. Relationship
	// triplet text is corpus text, so it goes through this and not EmbedQuery:
	// the two formats produce different vectors, and writing a query-format
	// vector into kb.graph_relationships.embedding would make it incomparable
	// with the document-format vectors every search is compared against
	// (issue #615).
	EmbedDocument(ctx context.Context, text string) ([]float32, error)
}

// EmbeddingEnqueuer enqueues graph objects for asynchronous embedding generation.
// This is satisfied by extraction.GraphEmbeddingJobsService via an adapter in module.go
// to avoid a circular dependency (graph -> extraction -> graph).
type EmbeddingEnqueuer interface {
	EnqueueEmbedding(ctx context.Context, objectID string) error
	// EnqueueBatchEmbeddings enqueues multiple objects for embedding. Returns the count of
	// newly-inserted jobs and any error.
	EnqueueBatchEmbeddings(ctx context.Context, objectIDs []string) (int, error)
}

// RelationshipEmbeddingEnqueuer enqueues graph relationships for asynchronous embedding generation.
// This is satisfied by extraction.GraphRelationshipEmbeddingJobsService via an adapter in module.go.
type RelationshipEmbeddingEnqueuer interface {
	EnqueueRelationshipEmbedding(ctx context.Context, relationshipID string) error
	EnqueueBatchRelationshipEmbeddings(ctx context.Context, relationshipIDs []string) (int, error)
}

// branchStoreIface is a minimal interface for branch store operations needed by the graph service.
type branchStoreIface interface {
	SetMergedAt(ctx context.Context, branchID string, mergedAt time.Time) error
}

// Service handles business logic for graph operations.
type Service struct {
	repo                 *Repository
	log                  *slog.Logger
	schemaProvider       SchemaProvider
	inverseTypeProvider  InverseTypeProvider
	embeddings           EmbeddingService
	embeddingEnqueuer    EmbeddingEnqueuer
	relEmbeddingEnqueuer RelationshipEmbeddingEnqueuer
	eventSink            EventSink
	branchStore          branchStoreIface
	events               *events.Service

	// branchNotificationResolver marks review-ready notifications as resolved
	// when a staging branch is merged. Nil when not wired (no-op).
	branchNotificationResolver BranchNotificationResolver

	// conflictReconciler resolves residual conflicting property values under the
	// "reconcile" merge strategy. Nil makes a residual conflict fall back to
	// deterministic newest-wins instead (see SetConflictReconciler).
	conflictReconciler ConflictReconciler

	// mergeJudge is the optional decision-model judge for similarity-probe
	// pairs. Nil disables judging; the pairs are then left for review exactly
	// as the merge policy dictates (see WithMergeJudge).
	mergeJudge MergeJudge

	// mergeJudgePolicy resolves the project's stored merge-policy judge
	// settings. It is the authority a request is clamped to; nil disables the
	// judge because a request must never bypass project policy.
	mergeJudgePolicy MergeJudgePolicySource

	// bulkUpdateMaxItems caps the number of items accepted by a bulk-update
	// request (default 100, overridden from config).
	bulkUpdateMaxItems int
	// bulkUpdateMaxDuration bounds the detached context used by BulkUpdateObjects
	// so a client disconnect cannot leave a batch holding DB connections
	// indefinitely (default 60s, overridden from config).
	bulkUpdateMaxDuration time.Duration

	// reindexPageSize bounds how many ids/rows each ReindexEmbeddings arm
	// fetches and enqueues per page (default defaultReindexPageSize). A page
	// keeps the enqueue statement's bind-parameter count well under Postgres'
	// 65535 limit and caps peak memory (#677).
	reindexPageSize int

	// accessStamp debounces last_accessed_at writes (issue #1070).
	accessStamp *accessStampDebouncer

	// minVectorSimilarity is the cosine-similarity floor for the vector leg of
	// object search. Below it a candidate is dropped, so a nonsense query with no
	// lexical match returns nothing instead of weak, confident-looking noise
	// (#244). 0 disables the floor.
	minVectorSimilarity float32

	// Metrics
	metricsMu          sync.RWMutex
	validationSuccess  int64
	validationErrors   int64
	validationDuration time.Duration
}

// envFloatDefault reads a float32 env var, returning def on empty/parse error.
func envFloatDefault(key string, def float32) float32 {
	if v := os.Getenv(key); v != "" {
		if f, err := strconv.ParseFloat(v, 32); err == nil {
			return float32(f)
		}
	}
	return def
}

// resolveMaxDistance returns the max-distance to apply to a vector search. An
// explicit caller value always wins; otherwise the similarity floor, when
// enabled, is translated to its distance form (1 - floor); otherwise nil (no
// bound).
func resolveMaxDistance(explicit *float32, minSimilarity float32) *float32 {
	if explicit != nil {
		return explicit
	}
	if minSimilarity > 0 {
		d := 1.0 - minSimilarity
		return &d
	}
	return nil
}

// aboveSimilarityFloor reports whether a vector result's cosine similarity meets
// the configured floor. A floor <= 0 disables the check (no floor).
func aboveSimilarityFloor(distance, floor float32) bool {
	return floor <= 0 || (1.0-distance) >= floor
}

// fusedLess reports whether a fused candidate with the given attributes should
// sort before another: a lexical term match first (a result that actually
// contains the query term outranks one the vector leg matched on similarity
// alone), then higher fused score, then ascending id.
func fusedLess(aHasLexical, bHasLexical bool, aScore, bScore float32, aID, bID uuid.UUID) bool {
	if aHasLexical != bHasLexical {
		return aHasLexical
	}
	if aScore != bScore {
		return aScore > bScore
	}
	return slices.Compare(aID[:], bID[:]) < 0
}

// NewService creates a new graph service.
func NewService(repo *Repository, log *slog.Logger, schemaProvider SchemaProvider, inverseTypeProvider InverseTypeProvider, embeddings EmbeddingService, embeddingEnqueuer EmbeddingEnqueuer, relEmbeddingEnqueuer RelationshipEmbeddingEnqueuer, sink EventSink, branchStore branchStoreIface, eventsSvc *events.Service) *Service {
	if sink == nil {
		sink = NoopEventSink{}
	}
	return &Service{
		repo:                  repo,
		log:                   log.With(logger.Scope("graph.svc")),
		schemaProvider:        schemaProvider,
		inverseTypeProvider:   inverseTypeProvider,
		embeddings:            embeddings,
		embeddingEnqueuer:     embeddingEnqueuer,
		relEmbeddingEnqueuer:  relEmbeddingEnqueuer,
		eventSink:             sink,
		branchStore:           branchStore,
		events:                eventsSvc,
		bulkUpdateMaxItems:    100,
		bulkUpdateMaxDuration: 60 * time.Second,
		reindexPageSize:       defaultReindexPageSize,
		accessStamp:           newAccessStampDebouncer(),
		minVectorSimilarity:   envFloatDefault("SEARCH_MIN_VECTOR_SIMILARITY", 0.5),
	}
}

// rollbackTx aborts tx and logs a failure. It is the graph package's name for
// database.RollbackTx, kept so call sites read as this service's own cleanup;
// the interface argument accepts both *database.SafeTx and a plain bun.Tx from
// a repository BeginTx.
func (s *Service) rollbackTx(tx interface{ Rollback() error }) {
	database.RollbackTx(s.log, tx)
}

// logEvent records a graph mutation event, logging rather than returning a sink
// failure: the mutation is already committed, so a failed audit/journal write
// must not turn a successful write into an error for the caller — but it must
// not be dropped silently either.
func (s *Service) logEvent(ctx context.Context, params LogParams) {
	if err := s.eventSink.Log(ctx, params); err != nil {
		s.log.Warn("graph: event sink write failed",
			slog.String("event_type", params.EventType),
			slog.String("error", err.Error()),
		)
	}
}

// WithBulkUpdateLimits configures the bulk-update item cap and the bound on the
// detached context used by BulkUpdateObjects. Values <= 0 leave the current
// limit unchanged. Called by the fx provider from application config; returns
// the service for chaining.
func (s *Service) WithBulkUpdateLimits(maxItems int, maxDuration time.Duration) *Service {
	if maxItems > 0 {
		s.bulkUpdateMaxItems = maxItems
	}
	if maxDuration > 0 {
		s.bulkUpdateMaxDuration = maxDuration
	}
	return s
}

// WithReindexPageSize overrides the per-page bound used by ReindexEmbeddings'
// objects, relationships and chunks arms. Values <= 0 leave the default
// (defaultReindexPageSize). Exported so integration tests can force a page
// boundary without inserting thousands of rows.
func (s *Service) WithReindexPageSize(pageSize int) *Service {
	if pageSize > 0 {
		s.reindexPageSize = pageSize
	}
	return s
}

// WithBranchNotificationResolver wires the resolver that marks review-ready
// notifications resolved after a staging-branch merge. Nil is a valid no-op.
func (s *Service) WithBranchNotificationResolver(resolver BranchNotificationResolver) *Service {
	s.branchNotificationResolver = resolver
	return s
}

// SetConflictReconciler injects the "reconcile" conflict resolver. Nil-safe:
// without it, a "reconcile" merge falls back to deterministic newest-wins for
// residual conflicts instead of asking an LLM to combine them.
func (s *Service) SetConflictReconciler(r ConflictReconciler) {
	s.conflictReconciler = r
}

// WithMergeJudge injects the optional decision-model judge for
// similarity-probe pairs. Nil-safe: without it, a "similar" pair is resolved by
// the merge policy alone (under "partial" that means it is left for review).
// Returns the service so the wiring reads like the other optional graph hooks.
func (s *Service) WithMergeJudge(j MergeJudge) *Service {
	s.mergeJudge = j
	return s
}

// WithMergeJudgePolicySource supplies the project-policy authority for the
// optional judge. Without it a merge request can never enable the judge: the
// request fields are clamped to this policy, so a caller cannot turn judging on
// for a project whose policy leaves it off, lower its confidence floor, or
// raise its billed-call cap.
func (s *Service) WithMergeJudgePolicySource(p MergeJudgePolicySource) *Service {
	s.mergeJudgePolicy = p
	return s
}

// emitObjectCreated emits a graph_object entity.created event (no-op if events not wired).
func (s *Service) emitObjectCreated(ctx context.Context, obj *GraphObjectResponse) {
	if s.events == nil {
		return
	}
	s.events.EmitCreated(ctx, events.EntityGraphObject, obj.CanonicalID.String(), obj.ProjectID.String(), &events.EmitOptions{
		Version:    &obj.Version,
		ObjectType: obj.Type,
		Data:       workStatusData(obj),
	})
}

// emitObjectUpdated emits a graph_object entity.updated event (no-op if events not wired).
func (s *Service) emitObjectUpdated(ctx context.Context, obj *GraphObjectResponse) {
	if s.events == nil {
		return
	}
	s.events.EmitUpdated(ctx, events.EntityGraphObject, obj.CanonicalID.String(), obj.ProjectID.String(), &events.EmitOptions{
		Version:    &obj.Version,
		ObjectType: obj.Type,
		Data:       workUpdateData(obj),
	})
}

// emitObjectDeleted emits a graph_object entity.deleted event (no-op if events not wired).
func (s *Service) emitObjectDeleted(ctx context.Context, projectID, canonicalID, objType string) {
	if s.events == nil {
		return
	}
	s.events.EmitDeleted(ctx, events.EntityGraphObject, canonicalID, projectID, &events.EmitOptions{
		ObjectType: objType,
	})
}

// workStatusData builds the event payload's data map carrying the object's
// built-in status and assignee so reaction dispatch can route by assignee and
// record the work status without a second graph read.
func workStatusData(obj *GraphObjectResponse) map[string]any {
	data := make(map[string]any, 2)
	if obj.Status != nil {
		data["status"] = *obj.Status
	}
	if obj.Assignee != nil {
		data["assignee"] = *obj.Assignee
	}
	return data
}

// workUpdateData builds the `updated` event payload: the status/assignee fields
// plus the changed property paths (RFC 6901 JSON Pointers) drawn from the
// version's ChangeSummary, so a `properties`-filtered listener can match without
// a second graph read.
func workUpdateData(obj *GraphObjectResponse) map[string]any {
	data := workStatusData(obj)
	if obj.ChangeSummary != nil {
		if paths, ok := changeSummaryPaths(obj.ChangeSummary["paths"]); ok && len(paths) > 0 {
			data["properties"] = paths
		}
	}
	return data
}

// changeSummaryPaths extracts the changed property paths (RFC 6901 JSON
// Pointers) from a ChangeSummary["paths"] value. In-process that value is a
// []string (built by computeChangeSummary); a JSONB round-trip yields []any.
// Both shapes are accepted so a reloaded object does not silently drop the
// property filter for the emit path.
func changeSummaryPaths(v any) ([]string, bool) {
	switch paths := v.(type) {
	case []string:
		return paths, true
	case []any:
		out := make([]string, 0, len(paths))
		for _, p := range paths {
			if s, ok := p.(string); ok {
				out = append(out, s)
			}
		}
		return out, true
	default:
		return nil, false
	}
}

// labelsEqual returns true if two label slices contain the same set of strings (order-independent).
func labelsEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	set := make(map[string]bool, len(a))
	for _, l := range a {
		set[l] = true
	}
	for _, l := range b {
		if !set[l] {
			return false
		}
	}
	return true
}

// sameOptionalString reports whether two optional strings are both nil or equal.
func sameOptionalString(a, b *string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// validateObjectProperties validates and coerces object properties against the schema
// for the given project and type. If the schema provider is nil or has no schema for
// the type, the original properties are returned unchanged (unknown types are allowed).
// Returns the validated/coerced properties, or an error if validation fails.
//
// lenient is the extraction contract (#1802): a declared type/enum/format that
// cannot accept the model's value withholds that one property and records the
// violation under SchemaViolationsProperty, and a missing required field is
// recorded rather than enforced, so one malformed property cannot delete the
// entity. Strict writes (API, patch, reclassify) keep rejecting.
func (s *Service) validateObjectProperties(ctx context.Context, projectID uuid.UUID, objType string, props map[string]any, lenient bool) (map[string]any, error) {
	var (
		schema agents.ObjectSchema
		ok     bool
	)
	if IsRootType(objType) {
		resolved, err := rootObjectSchemaOrError()
		if err != nil {
			return nil, err
		}
		schema, ok = resolved, true
	} else {
		if s.schemaProvider == nil {
			return props, nil
		}
		schemas, err := s.schemaProvider.GetProjectSchemas(ctx, projectID.String())
		if err != nil {
			s.log.Warn("failed to load schemas, skipping validation",
				slog.String("project_id", projectID.String()),
				slog.String("error", err.Error()))
			return props, nil
		}
		if schemas.ObjectSchemas == nil {
			return props, nil
		}
		schema, ok = schemas.ObjectSchemas[objType]
		if !ok {
			// Unknown object types are allowed — the schema defines constraints for known
			// types but does not act as an allowlist.
			return props, nil
		}
	}
	start := time.Now()
	if lenient {
		// Apply declared defaults before validating so a required field with a
		// default is not reported as missing. The caller's map is not mutated:
		// the seeded copy is what gets coerced and returned.
		seeded := make(map[string]any, len(props)+len(schema.Properties))
		for k, v := range props {
			seeded[k] = v
		}
		applySchemaDefaults(seeded, schema)
		var (
			validated  map[string]any
			violations []string
		)
		if IsRootType(objType) {
			// The root's extraction fallback must not lose a malformed core
			// value: keep it top-level and record the violation.
			validated, violations = validatePropertiesLenientPreserving(seeded, schema)
		} else {
			validated, violations = validatePropertiesLenient(seeded, schema)
		}
		if len(violations) > 0 {
			validated[SchemaViolationsProperty] = violations
			s.log.Warn("property schema violations recorded, object kept",
				slog.String("project_id", projectID.String()),
				slog.String("type", objType),
				slog.Int("violations", len(violations)),
				slog.String("first_violation", violations[0]))
		}
		s.incrementValidationSuccess(time.Since(start))
		return validated, nil
	}
	validated, err := validateProperties(props, schema)
	duration := time.Since(start)
	if err != nil {
		s.incrementValidationError(duration)
		return nil, apperror.ErrBadRequest.WithMessage("property validation failed: " + err.Error())
	}
	s.incrementValidationSuccess(duration)
	applySchemaDefaults(validated, schema)
	return validated, nil
}

// resolveSchemaVersion returns the current schema pack version string for an
// object type (e.g. "1.0.0"), or empty string when unknown or unavailable.
// Used to stamp graph_objects.schema_version on create so the drift scan can
// compare against the compiled schema version instead of seeing NULL.
func (s *Service) resolveSchemaVersion(ctx context.Context, projectID uuid.UUID, objType string) string {
	if s.schemaProvider == nil {
		return ""
	}
	schemas, err := s.schemaProvider.GetProjectSchemas(ctx, projectID.String())
	if err != nil || schemas == nil {
		return ""
	}
	if schema, ok := schemas.ObjectSchemas[objType]; ok {
		return schema.Version
	}
	return ""
}

// objectTypeWorkConfig resolves the per-type object-driven work config for a
// project+type (P4), or (nil, nil) when the schema provider is absent or the
// type is unknown. Unknown types are unconfigured (never board-enabled). A
// schema-provider error is returned to the caller so mutation paths can fail
// closed rather than silently treating a board-enabled type as unconfigured
// during an outage.
func (s *Service) objectTypeWorkConfig(ctx context.Context, projectID uuid.UUID, objType string) (*agents.ObjectTypeWorkConfig, error) {
	if s.schemaProvider == nil {
		return nil, nil
	}
	schemas, err := s.schemaProvider.GetProjectSchemas(ctx, projectID.String())
	if err != nil {
		return nil, err
	}
	if schemas == nil {
		return nil, nil
	}
	schema, ok := schemas.ObjectSchemas[objType]
	if !ok {
		return nil, nil
	}
	return &schema.ObjectTypeWorkConfig, nil
}

// GetObjectTypeWorkConfig exposes the per-type object-driven work config for a
// project+type (P4). It is the graph surface the agents domain uses to apply
// per-type failureLimit/retryPolicy overrides (P4.3). Returns (nil, nil) when
// the type is unknown or unconfigured.
func (s *Service) GetObjectTypeWorkConfig(ctx context.Context, projectID, typeName string) (*agents.ObjectTypeWorkConfig, error) {
	pid, err := uuid.Parse(projectID)
	if err != nil {
		return nil, err
	}
	return s.objectTypeWorkConfig(ctx, pid, typeName)
}

// excludedSearchTypes returns the set of object type names flagged
// excludeFromSearch for the project (P4.2). Operational objects are excluded
// from default search. Empty when the schema provider is unavailable.
func (s *Service) excludedSearchTypes(ctx context.Context, projectID uuid.UUID) map[string]bool {
	out := make(map[string]bool)
	if s.schemaProvider == nil {
		return out
	}
	schemas, err := s.schemaProvider.GetProjectSchemas(ctx, projectID.String())
	if err != nil || schemas == nil {
		return out
	}
	for name, os := range schemas.ObjectSchemas {
		if os.ExcludeFromSearch {
			out[name] = true
		}
	}
	return out
}

// objectTitle reports the event metadata title. The first-class name is the
// only title: properties["name"] is an ordinary property and is never a
// fallback (#824).
func objectTitle(o *GraphObject) string {
	if o.Name != nil {
		return *o.Name
	}
	return ""
}

// entityTypeObject is the entity type constant for graph objects.
const entityTypeObject = EntityObject

// entityTypeRelationship is the entity type constant for graph relationships.
const entityTypeRelationship = EntityRelationship

// runBulkItems runs fn once for every index in [0,n) using at most
// `concurrency` goroutines. It is the bounded worker pool behind the bulk
// create/upsert/update endpoints (issue #1573): the per-item write path is
// I/O-bound (one HEAD read, a version INSERT and a supersedes UPDATE each), so
// overlapping independent items cuts wall time without changing semantics.
//
// Correctness/ordering contract:
//   - Each index is visited exactly once, so fn may write its own results[i]
//     slot with no mutex; the function returns only after every worker exits,
//     so the caller may read the whole slice.
//   - `concurrency` is clamped to [1,n]; the caller is responsible for the
//     pool-aware upper bound (Repository.BulkConcurrency).
//   - A cancelled ctx does not abort the pool: in-flight items observe ctx
//     themselves and new items are still attempted so each index gets a result
//     (per-item error isolation) rather than being silently left unset.
func runBulkItems(n, concurrency int, fn func(i int)) {
	if n <= 0 {
		return
	}
	if concurrency < 1 {
		concurrency = 1
	}
	if concurrency > n {
		concurrency = n
	}

	var next int64
	var wg sync.WaitGroup
	wg.Add(concurrency)
	for w := 0; w < concurrency; w++ {
		go func() {
			defer wg.Done()
			for {
				i := int(atomic.AddInt64(&next, 1)) - 1
				if i >= n {
					return
				}
				fn(i)
			}
		}()
	}
	wg.Wait()
}

// enqueueEmbedding enqueues a graph object for async embedding generation.
// Logs and swallows errors — embedding is best-effort and must never block CRUD.
func (s *Service) enqueueEmbedding(ctx context.Context, objectID string) {
	if s.embeddingEnqueuer == nil {
		return
	}
	if err := s.embeddingEnqueuer.EnqueueEmbedding(ctx, objectID); err != nil {
		s.log.Warn("failed to enqueue embedding job",
			slog.String("object_id", objectID),
			slog.String("error", err.Error()))
	}
}

// enqueueEmbeddingForType enqueues an embedding job for a graph object unless
// the object's type carries the per-type skipEmbeddings flag (P4.2). Board-
// enabled / operational objects churn versions on every status transition and
// must not enqueue embeddings.
func (s *Service) enqueueEmbeddingForType(ctx context.Context, projectID uuid.UUID, objType, objectID string) {
	cfg, err := s.objectTypeWorkConfig(ctx, projectID, objType)
	if err != nil {
		// Embedding enqueue is best-effort and must never block CRUD; a transient
		// schema-provider error fails open (enqueue) rather than silently
		// suppressing the job.
		s.log.Warn("failed to resolve work config for embedding enqueue",
			slog.String("project_id", projectID.String()),
			slog.String("type", objType),
			slog.String("error", err.Error()))
	} else if cfg != nil && cfg.SkipEmbeddings {
		return
	}
	s.enqueueEmbedding(ctx, objectID)
}

// embeddingTextUnchanged reports whether two object states produce byte-
// identical embedding text (type + stripped key + semantic properties). It uses
// the same builder as the extraction worker (pkg/embeddingtext), so a change
// the worker would notice can never be missed by the enqueue guard (#1478).
func embeddingTextUnchanged(prev, next *GraphObject) bool {
	// Normalize both states to their JSON representation first: `next` may hold
	// caller-supplied Go values (int, []string, …) that the worker — reading the
	// persisted JSONB back — would see as float64/[]any. Hashing the two views
	// without normalizing could miss a real change (Copilot #1488 review).
	return embeddingtext.Hash(prev.Type, prev.Name, prev.Key, embeddingtext.Normalize(prev.Properties)) ==
		embeddingtext.Hash(next.Type, next.Name, next.Key, embeddingtext.Normalize(next.Properties))
}

// carryEmbeddingIfUnchanged keeps a newly-created version's embedding in sync
// when the embedding-relevant text did not change: the previous vector is copied
// onto the new row (inside the caller's transaction) so the new HEAD stays
// searchable without a redundant re-embed. It returns wantEnqueue=true when the
// text DID change. The caller passes propsUnchanged so a write that did not touch
// properties can skip the Normalize+Text walk entirely (only `key` also affects
// embedding text). An unchanged row that was never embedded is left to the
// self-healing embedding sweep.
func (s *Service) carryEmbeddingIfUnchanged(ctx context.Context, tx bun.Tx, prev, next *GraphObject, propsUnchanged bool) (bool, error) {
	// Fast path only when properties, key AND name are unchanged: embedding text
	// is built from type + title (`name` column) + stripped key + properties, so
	// with all three provably identical the Normalize+Text walk can be skipped.
	// A raw key change may still be semantically identical (the builder strips
	// namespace prefixes and omits UUID keys), so fall back to the exact #1488
	// comparison rather than assuming any key change alters the text.
	if !propsUnchanged || !sameOptionalString(prev.Key, next.Key) || !sameOptionalString(prev.Name, next.Name) {
		if !embeddingTextUnchanged(prev, next) {
			return true, nil
		}
	}
	if _, err := s.repo.CopyEmbedding(ctx, tx, prev.ID, next.ID); err != nil {
		return false, err
	}
	return false, nil
}

// enqueueRelationshipEmbedding enqueues a graph relationship for async embedding generation.
// Logs and swallows errors — embedding is best-effort and must never block CRUD.
func (s *Service) enqueueRelationshipEmbedding(ctx context.Context, relationshipID string) {
	if s.relEmbeddingEnqueuer == nil {
		return
	}
	if err := s.relEmbeddingEnqueuer.EnqueueRelationshipEmbedding(ctx, relationshipID); err != nil {
		s.log.Warn("failed to enqueue relationship embedding job",
			slog.String("relationship_id", relationshipID),
			slog.String("error", err.Error()))
	}
}

// ReindexEmbeddingsResponse is the response for the ReindexEmbeddings operation.
type ReindexEmbeddingsResponse struct {
	// ObjectsEnqueued is the number of object embedding jobs newly inserted.
	ObjectsEnqueued int `json:"objects_enqueued"`
	// RelationshipsEnqueued is the number of relationship embedding jobs newly inserted.
	RelationshipsEnqueued int `json:"relationships_enqueued"`
	// ChunksEnqueued is the number of chunk embedding jobs newly inserted. Only
	// populated when Chunks was requested.
	ChunksEnqueued int `json:"chunks_enqueued"`
}

// ReindexEmbeddingsRequest holds options for the ReindexEmbeddings operation.
type ReindexEmbeddingsRequest struct {
	// Namespace filters to objects/relationships with keys prefixed by this namespace.
	// If empty, all objects/relationships in the project are considered.
	Namespace string
	// Force re-enqueues even objects/relationships that already have an embedding.
	// Default (false) only targets those with a NULL embedding.
	Force bool
	// Chunks also re-enqueues the project's document chunks. Chunks have no
	// other bulk re-embed path: the chunking pipeline is the only producer of
	// chunk embedding jobs, so a project that changes embedding model could not
	// move its chunk corpus otherwise (issue #624). Namespace does not apply —
	// chunks belong to documents, which carry no graph key.
	Chunks bool
}

// Reindex pagination bounds (issue #677). Every arm of ReindexEmbeddings walks
// the matching corpus one page at a time instead of collecting it into memory:
// the object/relationship arms used to build a single `WHERE id IN (…)` with one
// bind parameter per row, which Postgres rejects past 65535 rows, and the chunk
// arm used to insert the whole corpus in one statement.
const (
	// defaultReindexPageSize is the number of rows one page selects and enqueues.
	// Low thousands keeps each enqueue statement far below the bind-parameter
	// limit while amortising round trips on a large corpus.
	defaultReindexPageSize = 2000

	// reindexPageTimeout bounds one page's query plus enqueue round trip, so one
	// slow page cannot hold the HTTP request open indefinitely. The loop keeps
	// going after each page; a timeout surfaces as an error rather than a silent
	// truncation.
	reindexPageTimeout = 30 * time.Second
)

// reindexRow is one keyset-paginated row: the id to enqueue plus the cursor
// column used for the (created_at, id) tiebreak.
type reindexRow struct {
	ID        uuid.UUID `bun:"id"`
	CreatedAt time.Time `bun:"created_at"`
}

// reindexCursor is the last row of the previous page. Keyset pagination orders
// by (created_at, id) so rows sharing a created_at timestamp are neither
// duplicated nor skipped across pages.
type reindexCursor struct {
	createdAt time.Time
	id        uuid.UUID
}

// reindexPageLimit returns the configured per-page bound, falling back to the
// default for services constructed without one.
func (s *Service) reindexPageLimit() int {
	if s.reindexPageSize > 0 {
		return s.reindexPageSize
	}
	return defaultReindexPageSize
}

// enqueueReindexIDs drives one reindex arm: fetch a page from fetch (after the
// previous page's cursor, nil for the first page), hand its ids to enqueue, and
// repeat until a page comes back short. It returns the summed enqueue count.
//
// Fetch and enqueue share one bounded context per page, and the loop only stops
// on an exhausted corpus or an error — it never truncates the run.
func (s *Service) enqueueReindexIDs(
	ctx context.Context,
	fetch func(context.Context, *reindexCursor) ([]reindexRow, error),
	enqueue func(context.Context, []string) (int, error),
) (int, error) {
	pageSize := s.reindexPageLimit()
	total := 0
	var after *reindexCursor
	for {
		pageCtx, cancel := context.WithTimeout(ctx, reindexPageTimeout)
		rows, err := fetch(pageCtx, after)
		if err != nil {
			cancel()
			return total, err
		}
		if len(rows) == 0 {
			cancel()
			return total, nil
		}
		ids := make([]string, len(rows))
		for i, row := range rows {
			ids[i] = row.ID.String()
		}
		enqueued, err := enqueue(pageCtx, ids)
		cancel()
		if err != nil {
			return total, err
		}
		total += enqueued
		if len(rows) < pageSize {
			return total, nil
		}
		last := rows[len(rows)-1]
		after = &reindexCursor{createdAt: last.CreatedAt, id: last.ID}
	}
}

// fetchReindexObjectPage returns one keyset page of object ids that need an
// embedding job, preserving the force predicate, the namespace key prefix and
// the active-job exclusion on every page.
func (s *Service) fetchReindexObjectPage(ctx context.Context, projectID uuid.UUID, namespace string, force bool, pageSize int, after *reindexCursor) ([]reindexRow, error) {
	embeddingFilter := "AND o.embedding_v2 IS NULL"
	if force {
		embeddingFilter = ""
	}
	nsFilter := ""
	args := []any{projectID}
	if namespace != "" {
		nsFilter = "AND o.key LIKE ?"
		args = append(args, namespace+"%")
	}
	cursorFilter := ""
	if after != nil {
		cursorFilter = "AND (o.created_at, o.id) > (?, ?)"
		args = append(args, after.createdAt, after.id)
	}
	args = append(args, pageSize)

	query := fmt.Sprintf(`
		SELECT o.id, o.created_at
		FROM kb.graph_objects o
		WHERE o.project_id = ?
		  %s
		  AND o.deleted_at IS NULL
		  %s
		  AND NOT EXISTS (
		    SELECT 1 FROM kb.graph_embedding_jobs j
		    WHERE j.object_id = o.id
		      AND j.status IN ('pending', 'processing')
		  )
		  %s
		ORDER BY o.created_at ASC, o.id ASC
		LIMIT ?`, embeddingFilter, nsFilter, cursorFilter)

	var rows []reindexRow
	if err := s.repo.DB().NewRaw(query, args...).Scan(ctx, &rows); err != nil {
		return nil, fmt.Errorf("reindex: query objects: %w", err)
	}
	return rows, nil
}

// fetchReindexRelationshipPage returns one keyset page of relationship ids,
// preserving the force predicate, the src-object namespace prefix and the
// active-job exclusion on every page.
func (s *Service) fetchReindexRelationshipPage(ctx context.Context, projectID uuid.UUID, namespace string, force bool, pageSize int, after *reindexCursor) ([]reindexRow, error) {
	embeddingFilter := "AND r.embedding IS NULL"
	if force {
		embeddingFilter = ""
	}
	nsFilter := ""
	args := []any{projectID}
	if namespace != "" {
		// Filter by namespace via src object key prefix.
		nsFilter = `
			AND EXISTS (
			  SELECT 1 FROM kb.graph_objects o
			  WHERE o.id = r.src_id AND o.key LIKE ?
			)`
		args = append(args, namespace+"%")
	}
	cursorFilter := ""
	if after != nil {
		cursorFilter = "AND (r.created_at, r.id) > (?, ?)"
		args = append(args, after.createdAt, after.id)
	}
	args = append(args, pageSize)

	query := fmt.Sprintf(`
		SELECT r.id, r.created_at
		FROM kb.graph_relationships r
		WHERE r.project_id = ?
		  %s
		  AND r.deleted_at IS NULL
		  %s
		  AND NOT EXISTS (
		    SELECT 1 FROM kb.graph_relationship_embedding_jobs j
		    WHERE j.relationship_id = r.id
		      AND j.status IN ('pending', 'processing')
		  )
		  %s
		ORDER BY r.created_at ASC, r.id ASC
		LIMIT ?`, embeddingFilter, nsFilter, cursorFilter)

	var rows []reindexRow
	if err := s.repo.DB().NewRaw(query, args...).Scan(ctx, &rows); err != nil {
		return nil, fmt.Errorf("reindex: query relationships: %w", err)
	}
	return rows, nil
}

// ReindexEmbeddings enqueues objects and relationships in the project for embedding (re)generation.
// Supports namespace filtering, force-regeneration of existing embeddings, and
// opt-in re-embedding of document chunks.
func (s *Service) ReindexEmbeddings(ctx context.Context, projectID uuid.UUID, req ReindexEmbeddingsRequest) (*ReindexEmbeddingsResponse, error) {
	resp := &ReindexEmbeddingsResponse{}

	// --- Objects ---
	if s.embeddingEnqueuer != nil {
		pageSize := s.reindexPageLimit()
		enqueued, err := s.enqueueReindexIDs(ctx,
			func(ctx context.Context, after *reindexCursor) ([]reindexRow, error) {
				return s.fetchReindexObjectPage(ctx, projectID, req.Namespace, req.Force, pageSize, after)
			},
			func(ctx context.Context, ids []string) (int, error) {
				n, err := s.embeddingEnqueuer.EnqueueBatchEmbeddings(ctx, ids)
				if err != nil {
					return 0, fmt.Errorf("reindex: enqueue objects: %w", err)
				}
				return n, nil
			})
		if err != nil {
			return nil, err
		}
		resp.ObjectsEnqueued = enqueued
	}

	// --- Relationships ---
	if s.relEmbeddingEnqueuer != nil {
		pageSize := s.reindexPageLimit()
		enqueued, err := s.enqueueReindexIDs(ctx,
			func(ctx context.Context, after *reindexCursor) ([]reindexRow, error) {
				return s.fetchReindexRelationshipPage(ctx, projectID, req.Namespace, req.Force, pageSize, after)
			},
			func(ctx context.Context, ids []string) (int, error) {
				n, err := s.relEmbeddingEnqueuer.EnqueueBatchRelationshipEmbeddings(ctx, ids)
				if err != nil {
					return 0, fmt.Errorf("reindex: enqueue relationships: %w", err)
				}
				return n, nil
			})
		if err != nil {
			return nil, err
		}
		resp.RelationshipsEnqueued = enqueued
	}

	// --- Chunks ---
	if req.Chunks {
		enqueued, err := s.enqueueChunkEmbeddings(ctx, projectID, req.Force)
		if err != nil {
			return nil, err
		}
		resp.ChunksEnqueued = enqueued
	}

	s.log.Info("reindex embeddings completed",
		slog.String("project_id", projectID.String()),
		slog.String("namespace", req.Namespace),
		slog.Bool("force", req.Force),
		slog.Bool("chunks", req.Chunks),
		slog.Int("objects_enqueued", resp.ObjectsEnqueued),
		slog.Int("relationships_enqueued", resp.RelationshipsEnqueued),
		slog.Int("chunks_enqueued", resp.ChunksEnqueued))

	return resp, nil
}

// chunkReindexPageSQL queues one keyset page of the project's document chunks
// and returns its page/insert counts plus the cursor of its last row, in a
// single statement (#677). The ::int casts keep the count aggregates out of
// int64/pointer scanning ambiguity.
//
// Chunk embedding jobs are otherwise produced only by the chunking pipeline, so
// a project that switches embedding model has no way to move its chunk corpus —
// objects and relationships can be reindexed, chunks could not (issue #624).
//
// The insert lives here rather than calling
// extraction.ChunkEmbeddingJobsService.EnqueueBatch because the graph domain
// cannot import extraction (extraction imports graph), and the lint ratchet
// bars another cross-domain setter. It targets the same table and relies on the
// same partial unique index (uidx_chunk_embedding_jobs_active, migration 00126)
// for dedupe, so the two paths cannot disagree about what an active job is.
//
// Parent chunks are excluded: they are structural context and are never
// embedded, so enqueueing them would create jobs the worker skips.
const chunkReindexPageSQL = `
	WITH batch AS (
		SELECT c.id, c.created_at
		FROM kb.chunks c
		JOIN kb.documents d ON d.id = c.document_id
		WHERE d.project_id = ?
		  AND COALESCE((c.metadata->>'isParent')::boolean, false) = false
		  ##EMB##
		  AND NOT EXISTS (
		    SELECT 1 FROM kb.chunk_embedding_jobs j
		    WHERE j.chunk_id = c.id
		      AND j.status IN ('pending', 'processing')
		  )
		  ##CURSOR##
		ORDER BY c.created_at ASC, c.id ASC
		LIMIT ?
	), queued AS (
		INSERT INTO kb.chunk_embedding_jobs (chunk_id, status, priority, scheduled_at, created_at, updated_at)
		SELECT b.id, 'pending', 0, now(), now(), now()
		FROM batch b
		ON CONFLICT (chunk_id) WHERE status IN ('pending', 'processing') DO NOTHING
		RETURNING 1
	)
	SELECT
		(SELECT count(*) FROM batch)::int AS batch_count,
		(SELECT count(*) FROM queued)::int AS inserted,
		(SELECT created_at FROM batch ORDER BY created_at DESC, id DESC LIMIT 1) AS cursor_created_at,
		(SELECT id FROM batch ORDER BY created_at DESC, id DESC LIMIT 1) AS cursor_id`

// chunkReindexPage is one page's result from chunkReindexPageSQL. The cursor
// columns are NULL on an empty page.
type chunkReindexPage struct {
	BatchCount      int        `bun:"batch_count"`
	Inserted        int        `bun:"inserted"`
	CursorCreatedAt *time.Time `bun:"cursor_created_at"`
	CursorID        *uuid.UUID `bun:"cursor_id"`
}

// enqueueChunkEmbeddings queues the project's document chunks for (re-)embedding
// one page at a time and returns how many jobs were inserted across all pages.
func (s *Service) enqueueChunkEmbeddings(ctx context.Context, projectID uuid.UUID, force bool) (int, error) {
	embeddingFilter := "AND c.embedding IS NULL"
	if force {
		embeddingFilter = ""
	}
	pageSQL := strings.ReplaceAll(chunkReindexPageSQL, "##EMB##", embeddingFilter)

	pageSize := s.reindexPageLimit()
	total := 0
	var after *reindexCursor
	for {
		cursorFilter := ""
		args := []any{projectID}
		if after != nil {
			cursorFilter = "AND (c.created_at, c.id) > (?, ?)"
			args = append(args, after.createdAt, after.id)
		}
		args = append(args, pageSize)
		sql := strings.ReplaceAll(pageSQL, "##CURSOR##", cursorFilter)

		pageCtx, cancel := context.WithTimeout(ctx, reindexPageTimeout)
		var page chunkReindexPage
		err := s.repo.DB().NewRaw(sql, args...).Scan(pageCtx, &page)
		cancel()
		if err != nil {
			return total, fmt.Errorf("reindex: enqueue chunks: %w", err)
		}
		if page.BatchCount == 0 {
			return total, nil
		}
		total += page.Inserted
		// Stop on a short page, not on inserted < pageSize: a row lost to the
		// ON CONFLICT backstop must not end the walk while eligible rows remain
		// past the cursor.
		if page.BatchCount < pageSize {
			return total, nil
		}
		if page.CursorCreatedAt == nil || page.CursorID == nil {
			return total, nil
		}
		after = &reindexCursor{createdAt: *page.CursorCreatedAt, id: *page.CursorID}
	}
}

// UpdateAccessTimestamps updates last_accessed_at for the given object IDs,
// coalescing writes so any single object is written at most once per
// accessStampWindow (issue #1070). This is the single debounced write point:
// every access-stamp write funnels through it — the graph search fallback
// (FTSSearch/VectorSearch) via recordAccessTimestamps, and the unified search
// path (search.Service.executeGraphSearch) which calls this directly. Callers
// that want the write off their critical path invoke it from their own goroutine.
func (s *Service) UpdateAccessTimestamps(ctx context.Context, objectIDs []uuid.UUID) error {
	ids := s.accessStamp.filter(objectIDs)
	if len(ids) == 0 {
		return nil
	}
	return s.repo.UpdateAccessTimestamps(ctx, ids)
}

// recordAccessTimestamps asynchronously records last_accessed_at for the given
// object IDs without blocking the read path. The debounce itself lives in
// UpdateAccessTimestamps; this helper only adds the fire-and-forget goroutine
// with a short timeout (issue #1070).
func (s *Service) recordAccessTimestamps(objectIDs []uuid.UUID) {
	if len(objectIDs) == 0 {
		return
	}
	go func() {
		bgCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := s.UpdateAccessTimestamps(bgCtx, objectIDs); err != nil {
			s.log.Warn("failed to update access timestamps", logger.Error(err))
		}
	}()
}

// GetMostAccessed returns the most frequently accessed graph objects for analytics.
func (s *Service) GetMostAccessed(ctx context.Context, projectID uuid.UUID, limit int, minAccessCount int) (*MostAccessedResponse, error) {
	objects, err := s.repo.GetMostAccessed(ctx, projectID, limit, minAccessCount)
	if err != nil {
		return nil, err
	}

	items := make([]AnalyticsObjectItem, len(objects))
	for i, obj := range objects {
		items[i] = AnalyticsObjectItem{
			ID:             obj.ID,
			CanonicalID:    obj.CanonicalID,
			Type:           obj.Type,
			Key:            obj.Key,
			Properties:     s.NormaliseDatePropertyValues(ctx, projectID, obj.Type, obj.Properties),
			Labels:         obj.Labels,
			LastAccessedAt: obj.LastAccessedAt,
			CreatedAt:      obj.CreatedAt,
		}
	}

	return &MostAccessedResponse{
		Items: items,
		Total: len(items),
		Meta: map[string]interface{}{
			"limit":          limit,
			"minAccessCount": minAccessCount,
		},
	}, nil
}

// GetUnused returns graph objects that haven't been accessed recently.
func (s *Service) GetUnused(ctx context.Context, projectID uuid.UUID, limit int, daysThreshold int) (*UnusedObjectsResponse, error) {
	objects, err := s.repo.GetUnused(ctx, projectID, limit, daysThreshold)
	if err != nil {
		return nil, err
	}

	items := make([]AnalyticsObjectItem, len(objects))
	for i, obj := range objects {
		var daysSinceAccess *int
		if obj.LastAccessedAt != nil {
			days := int(time.Since(*obj.LastAccessedAt).Hours() / 24)
			daysSinceAccess = &days
		}

		items[i] = AnalyticsObjectItem{
			ID:              obj.ID,
			CanonicalID:     obj.CanonicalID,
			Type:            obj.Type,
			Key:             obj.Key,
			Properties:      s.NormaliseDatePropertyValues(ctx, projectID, obj.Type, obj.Properties),
			Labels:          obj.Labels,
			LastAccessedAt:  obj.LastAccessedAt,
			DaysSinceAccess: daysSinceAccess,
			CreatedAt:       obj.CreatedAt,
		}
	}

	return &UnusedObjectsResponse{
		Items: items,
		Total: len(items),
		Meta: map[string]interface{}{
			"limit":         limit,
			"daysThreshold": daysThreshold,
		},
	}, nil
}

// CountObjects returns the count of graph objects matching the given filters.
func (s *Service) CountObjects(ctx context.Context, params ListParams) (int, error) {
	return s.repo.Count(ctx, params)
}

// List returns graph objects matching the given parameters.
func (s *Service) List(ctx context.Context, params ListParams) (*SearchGraphObjectsResponse, error) {
	// Cap the limit so the service and repository agree on the effective page size.
	// Without this cap, the repository silently clamps params.Limit in its own stack
	// frame, causing hasMore to evaluate against the unclamped value and drop next_cursor.
	maxLimit := s.repo.MaxListLimit()
	if params.Limit <= 0 {
		params.Limit = 50
	}
	if params.Limit > maxLimit {
		params.Limit = maxLimit
	}

	// Run count and list queries in parallel — unless the caller opted out of
	// the exact total (params.SkipTotal), in which case the count is never
	// issued: it is the endpoint's latency floor on projects that dominate a
	// large kb.graph_objects table (see #733).
	var (
		total   *int
		objects []*GraphObject
	)
	{
		eg, egCtx := errgroup.WithContext(ctx)
		if !params.SkipTotal {
			eg.Go(func() error {
				t, err := s.repo.Count(egCtx, params)
				if err != nil {
					return err
				}
				total = &t
				return nil
			})
		}
		eg.Go(func() error {
			var err error
			objects, err = s.repo.List(egCtx, params)
			return err
		})
		if err := eg.Wait(); err != nil {
			return nil, err
		}
	}

	// Check if there are more results
	hasMore := len(objects) > params.Limit
	if hasMore {
		objects = objects[:params.Limit]
	}

	// Build paginated response. Date properties are normalised to YYYY-MM-DD on
	// read so rows written before the write path was fixed converge (issue #402).
	items := make([]*GraphObjectResponse, len(objects))
	for i, obj := range objects {
		items[i] = obj.ToResponse()
		items[i].Properties = s.NormaliseDatePropertyValues(ctx, params.ProjectID, items[i].Type, items[i].Properties)
	}

	// Apply property projection if requested: `fields` includes only the named
	// keys, `exclude_fields` drops the named keys (applied after include).
	// TODO: Push field projection down to the repository/DB layer to avoid fetching
	// full property maps when only a subset of keys is needed. This is an optimization
	// for large property sets — the current in-memory approach is correct but wasteful.
	if len(params.Fields) > 0 || len(params.ExcludeFields) > 0 {
		projection := &GraphExpandProjection{
			IncludeObjectProperties: params.Fields,
			ExcludeObjectProperties: params.ExcludeFields,
		}
		for _, item := range items {
			item.Properties = projectProperties(item.Properties, projection)
		}
	}

	// A listed row is a version row, so it reports the sources backing it just
	// like GetByID. fillObjectContributions fetches the whole page in one query,
	// keeping the cost at one extra read per page rather than one per row.
	if err := s.fillObjectContributions(ctx, params.ProjectID, items); err != nil {
		return nil, err
	}

	var nextCursor *string
	if hasMore && len(objects) > 0 {
		last := objects[len(objects)-1]
		cursor := encodeCursor(last.CreatedAt, last.ID)
		nextCursor = &cursor
	}

	// An include_merged ids lookup also classifies every requested id the HEAD
	// filter did not return. The repository already expanded the filter to the
	// survivors; this names (a) which survivor each live id resolves to, so a
	// caller holding an id a merge absorbed — a relationship row written before
	// merge-time endpoint resolution still carries it — can render the entity
	// that is actually live, and (b) which requested ids name an object that
	// exists but has no live HEAD on the branch, so a relationship list can hide
	// that edge instead of printing a bare "#id" (#2050). An id in neither list
	// has no object row at all: the edge keeps its bare-id fallback.
	var mergedFrom map[string]string
	var unrenderable []string
	if params.IncludeMerged && len(params.IDs) > 0 {
		resolved, err := s.repo.ResolveCanonicalIDs(ctx, params.ProjectID, params.BranchID, params.IDs)
		if err != nil {
			return nil, err
		}
		notLive := make([]uuid.UUID, 0, len(params.IDs))
		for _, id := range params.IDs {
			to, ok := resolved[id]
			if !ok {
				notLive = append(notLive, id)
				continue
			}
			if id == to {
				continue
			}
			if mergedFrom == nil {
				mergedFrom = make(map[string]string, len(resolved))
			}
			mergedFrom[id.String()] = to.String()
		}
		if len(notLive) > 0 {
			existence, err := s.repo.ObjectIDExistence(ctx, params.ProjectID, params.BranchID, notLive)
			if err != nil {
				return nil, err
			}
			for _, id := range notLive {
				// Rows but no live HEAD: an object that was deleted, or a copy
				// that exists only elsewhere. A live HEAD matched by the id
				// itself (a physical version row id) stays renderable.
				if existence.AnyRow[id] && !existence.LiveHead[id] {
					unrenderable = append(unrenderable, id.String())
				}
			}
		}
	}

	return &SearchGraphObjectsResponse{
		Items:           items,
		NextCursor:      nextCursor,
		Total:           total,
		MergedFrom:      mergedFrom,
		UnrenderableIDs: unrenderable,
	}, nil
}

// GetByID returns a graph object by its physical ID or canonical ID.
// The ID is resolved transparently — canonical IDs automatically return the HEAD version.
// If resolveHead is true and the ID refers to an older physical version, returns the HEAD version instead.
func (s *Service) GetByID(ctx context.Context, projectID, id uuid.UUID, resolveHead bool) (*GraphObjectResponse, error) {
	obj, err := s.repo.GetByID(ctx, projectID, id)
	if err != nil {
		return nil, err
	}

	// If resolveHead is requested and this isn't the HEAD version, fetch the HEAD.
	// Note: When a canonical_id is passed, the repo already returns HEAD. This only
	// matters when a physical ID of an old version is passed directly.
	if resolveHead && obj.SupersedesID != nil {
		headObj, err := s.repo.GetHeadByCanonicalID(ctx, s.repo.DB(), projectID, obj.CanonicalID, obj.BranchID)
		if err != nil {
			s.log.Warn("could not find HEAD version for resolveHead",
				slog.String("canonical_id", obj.CanonicalID.String()),
				slog.String("requested_id", id.String()))
		} else {
			obj = headObj
		}
	}

	resp := obj.ToResponse()
	// Date properties converge to YYYY-MM-DD on read (issue #402).
	resp.Properties = s.NormaliseDatePropertyValues(ctx, projectID, resp.Type, resp.Properties)
	if err := s.fillObjectContributions(ctx, projectID, []*GraphObjectResponse{resp}); err != nil {
		return nil, err
	}
	// "Derived from what" is answered beside the contributions, from the same
	// single-version read path (#153).
	if err := s.fillObjectSynthesisLineage(ctx, projectID, []*GraphObjectResponse{resp}); err != nil {
		return nil, err
	}
	return resp, nil
}

// GetByIDIncludingDeleted returns an object by physical id or canonical id,
// including a soft-deleted row. It mirrors GetByID but does not filter
// `deleted_at`, so a caller can read a soft-deleted object's type before
// restoring it (used by the MCP write-path type-scope gate).
func (s *Service) GetByIDIncludingDeleted(ctx context.Context, projectID, id uuid.UUID) (*GraphObjectResponse, error) {
	obj, err := s.repo.GetByIDIncludeDeleted(ctx, projectID, id)
	if err != nil {
		return nil, err
	}
	resp := obj.ToResponse()
	resp.Properties = s.NormaliseDatePropertyValues(ctx, projectID, resp.Type, resp.Properties)
	return resp, nil
}

// Create creates a new graph object.
// SpecialiseObjectRequest is the request body for the specialise endpoint: the
// installed concrete type a Thing object should become.
type SpecialiseObjectRequest struct {
	Type string `json:"type"`
}

// ValidateObjectRequest is the request body for the validate endpoint.
type ValidateObjectRequest struct {
	Type       string         `json:"type"`
	Properties map[string]any `json:"properties"`
}

// ValidateObjectResponse is the response from the validate endpoint.
type ValidateObjectResponse struct {
	Valid             bool           `json:"valid"`
	CoercedProperties map[string]any `json:"coercedProperties,omitempty"`
	Errors            []string       `json:"errors,omitempty"`
}

// ValidateObject checks whether the given type and properties would pass schema
// validation without creating any object. Returns coerced properties on success.
func (s *Service) ValidateObject(ctx context.Context, projectID uuid.UUID, req *ValidateObjectRequest) (*ValidateObjectResponse, error) {
	var (
		schema agents.ObjectSchema
		ok     bool
	)
	if IsRootType(req.Type) {
		resolved, err := rootObjectSchemaOrError()
		if err != nil {
			return nil, err
		}
		schema, ok = resolved, true
	} else {
		if s.schemaProvider == nil {
			return &ValidateObjectResponse{Valid: true, CoercedProperties: req.Properties}, nil
		}

		schemas, err := s.schemaProvider.GetProjectSchemas(ctx, projectID.String())
		if err != nil {
			return nil, apperror.ErrInternal.WithMessage("failed to load schemas")
		}

		// No schemas installed — everything is valid
		if schemas == nil || schemas.ObjectSchemas == nil {
			return &ValidateObjectResponse{Valid: true, CoercedProperties: req.Properties}, nil
		}

		schema, ok = schemas.ObjectSchemas[req.Type]
		if !ok {
			// Unknown object types are allowed — the schema defines constraints
			// for known types but does not act as an allowlist.
			return &ValidateObjectResponse{Valid: true, CoercedProperties: req.Properties}, nil
		}
	}

	coerced, err := validateProperties(req.Properties, schema)
	if err != nil {
		return &ValidateObjectResponse{
			Valid:  false,
			Errors: []string{err.Error()},
		}, nil
	}

	return &ValidateObjectResponse{Valid: true, CoercedProperties: coerced}, nil
}

// propertyStatus returns properties["status"] when it is a non-empty string.
// properties is the authoritative store for the status mirror (see #2241).
func propertyStatus(props map[string]any) *string {
	if st, ok := props["status"].(string); ok && st != "" {
		return &st
	}
	return nil
}

// statusForWrite resolves the status column a write should persist:
// properties["status"] wins over an explicit top-level status field, matching
// Create/Patch. Every write path must use it so the column and JSONB agree.
func statusForWrite(props map[string]any, explicit *string) *string {
	if st := propertyStatus(props); st != nil {
		return st
	}
	return explicit
}

func statusesEqual(a, b *string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func (s *Service) Create(ctx context.Context, projectID uuid.UUID, req *CreateGraphObjectRequest, actorID *uuid.UUID) (*GraphObjectResponse, error) {
	stamp := writeStampFromContext(ctx, actorID)
	actorType, actorID := stamp.ActorType, stamp.ActorID

	req.Type = canonicalTypeName(req.Type)
	workCfg, err := s.objectTypeWorkConfig(ctx, projectID, req.Type)
	if err != nil {
		return nil, apperror.ErrInternal.WithMessage("failed to load schemas")
	}
	if err := rejectAgentCreateWorkStatus(ctx, actorType, workCfg, req.Status, req.Properties); err != nil {
		return nil, err
	}
	if err := validateTypeStatus(workCfg, req.Status, req.Properties); err != nil {
		return nil, err
	}
	// Board-enabled items need a claimable key; mint an internal one when the
	// caller did not supply it (users only see name/ref).
	if isBoardEnabledConfig(workCfg) && (req.Key == nil || *req.Key == "") {
		k := autoWorkKey(req.Type, resolveObjectName(req.Name))
		req.Key = &k
	}
	if err := requireBoardEnabledKey(workCfg, req.Key); err != nil {
		return nil, err
	}

	validatedProps, err := s.validateObjectProperties(ctx, projectID, req.Type, req.Properties, req.LenientProperties)
	if err != nil {
		return nil, err
	}

	// A board-enabled type gets its resolved entry status when the caller
	// supplies none (#422). This is a default, not a status write, so it applies
	// to every actor.
	createStatus := applyInitialStatus(workCfg, req.Status, req.Properties)

	obj := &GraphObject{
		ProjectID:       projectID,
		BranchID:        req.BranchID,
		Type:            req.Type,
		Name:            resolveObjectName(req.Name),
		Key:             req.Key,
		Status:          createStatus,
		Assignee:        req.Assignee,
		Namespace:       req.Namespace,
		Properties:      validatedProps,
		Labels:          req.Labels,
		ExtractionJobID: req.ExtractionJobID,
	}
	stamp.applyObject(obj)

	// Sync status column from properties["status"] — properties is the
	// authoritative store, so it always wins over the req.Status field.
	obj.Status = statusForWrite(validatedProps, obj.Status)

	if v := s.resolveSchemaVersion(ctx, projectID, req.Type); v != "" {
		obj.SchemaVersion = &v
	}

	if err := s.repo.Create(ctx, obj); err != nil {
		return nil, err
	}

	s.enqueueEmbeddingForType(ctx, projectID, obj.Type, obj.ID.String())

	if obj.Key != nil {
		objType := obj.Type
		entityType := entityTypeObject
		s.logEvent(ctx, LogParams{
			ProjectID:  projectID,
			BranchID:   obj.BranchID,
			EventType:  EventTypeCreated,
			EntityType: &entityType,
			ObjectType: &objType,
			ActorType:  actorType,
			ActorID:    actorID,
			Metadata: map[string]any{
				"key":         *obj.Key,
				"name":        objectTitle(obj),
				"object_type": obj.Type,
			},
		})
	}

	resp := obj.ToResponse()
	s.emitObjectCreated(ctx, resp)
	return resp, nil
}

// CreateOrUpdate implements upsert semantics for graph objects identified by (type, key).
// If no existing HEAD object with the same (project_id, branch_id, type, key) is found, a new object is created.
// If an existing HEAD is found but was deleted, a new version is created to restore it with the new properties.
// If an existing HEAD is found and properties are identical, the existing object is returned (no-op).
// If an existing HEAD is found and properties differ, a new version is created with the updated properties.
// This follows the same pattern as CreateRelationship for relationships.
func (s *Service) CreateOrUpdate(ctx context.Context, projectID uuid.UUID, req *CreateGraphObjectRequest, actorID *uuid.UUID) (*GraphObjectResponse, bool, error) {
	if req.Key == nil || *req.Key == "" {
		return nil, false, apperror.ErrBadRequest.WithMessage("key is required for upsert")
	}
	key := *req.Key
	return s.upsertObject(ctx, projectID, req, actorID, upsertIdentity{
		find: func(db bun.IDB) (*GraphObject, error) {
			return s.repo.FindHeadByTypeAndKeyNS(ctx, db, projectID, req.BranchID, req.Namespace, req.Type, key)
		},
		lock: func(tx bun.Tx) error {
			return s.repo.AcquireObjectUpsertLock(ctx, tx, projectID, req.Type, key)
		},
	})
}

// CreateOrUpdateByExternalRef is CreateOrUpdate for an object that carries no
// internal key: the caller names the source-scoped external coordinate, the
// identity is stamped into properties, and the existing HEAD is resolved from
// those properties. Source-synced objects (GitHub issues, pull requests, review
// lanes) use it so they never need a user-visible or encoded key.
func (s *Service) CreateOrUpdateByExternalRef(ctx context.Context, projectID uuid.UUID, req *CreateGraphObjectRequest, actorID *uuid.UUID, ref ExternalRefIdentity) (*GraphObjectResponse, bool, error) {
	ref = ref.normalized()
	if !ref.Valid() {
		return nil, false, apperror.ErrBadRequest.WithMessage("external reference requires source_id and external_id")
	}
	// Stamp the identity into a copy: the caller's request and property map are
	// left untouched, so reusing either for another record cannot leak a stale
	// identity onto it.
	props := make(map[string]any, len(req.Properties)+3)
	for k, v := range req.Properties {
		props[k] = v
	}
	for k, v := range ref.Properties() {
		props[k] = v
	}
	reqCopy := *req
	reqCopy.Properties = props
	req = &reqCopy
	// The record's author is the source the reference names, not whichever
	// credential relayed the delivery (#1701). Stamping here covers every
	// external-ref writer — webhook dispatch, review lanes, backfills — with one
	// rule, and it is what lets the write-policy guard recognise the owner.
	if sourceID, err := uuid.Parse(ref.SourceID); err == nil {
		ctx = WithSourceActor(ctx, sourceID)
	}
	return s.upsertObject(ctx, projectID, req, actorID, upsertIdentity{
		find: func(db bun.IDB) (*GraphObject, error) {
			return s.repo.FindHeadByExternalRef(ctx, db, projectID, req.BranchID, req.Type, ref)
		},
		lock: func(tx bun.Tx) error {
			return s.repo.AcquireObjectUpsertLock(ctx, tx, projectID, req.Type, ref.LockKey())
		},
		// The record belongs to the source the reference names, and the push is
		// that source writing its own object, not a third party: it may version
		// an exclusive source-owned HEAD (#1701) and it is the one writer that
		// leaves fields a person pinned locally alone (#1750).
		sourceID:   &ref.SourceID,
		sourcePush: true,
	})
}

// upsertIdentity is how an upsert resolves the existing HEAD and serializes
// concurrent writers — by (type, key) or by external reference.
type upsertIdentity struct {
	find func(bun.IDB) (*GraphObject, error)
	lock func(bun.Tx) error
	// sourceID is the source the identity belongs to, when the identity is a
	// source record (external reference). It lets a source-owned HEAD be written
	// by its owner; it is nil for a key-based upsert, which names no source.
	sourceID *string
	// sourcePush marks an upsert driven by a registered source's sync. Only a
	// source push applies the local-edit overlay: an ordinary write is the
	// person editing, so it records pins instead of being held back by them
	// (#1750).
	sourcePush bool
}

// upsertObject is the shared body of the upserts. The identity decides which
// existing HEAD is updated and which advisory lock serializes the write.
func (s *Service) upsertObject(ctx context.Context, projectID uuid.UUID, req *CreateGraphObjectRequest, actorID *uuid.UUID, ident upsertIdentity) (*GraphObjectResponse, bool, error) {
	req.Type = canonicalTypeName(req.Type)
	// Validate properties against schema
	validatedProps, err := s.validateObjectProperties(ctx, projectID, req.Type, req.Properties, req.LenientProperties)
	if err != nil {
		return nil, false, err
	}

	schemaVersion := s.resolveSchemaVersion(ctx, projectID, req.Type)

	// Start transaction
	tx, err := s.repo.BeginTx(ctx)
	if err != nil {
		return nil, false, apperror.ErrDatabase.WithInternal(err)
	}
	defer s.rollbackTx(tx)

	// Serialize concurrent upserts on the same identity.
	if err := ident.lock(tx.Tx); err != nil {
		return nil, false, err
	}

	// Check if object already exists
	existing, err := ident.find(tx.Tx)
	if err != nil {
		return nil, false, err
	}

	// An upsert that lands on a source-owned object under the exclusive policy
	// is refused exactly like a PATCH unless the upsert is the owner writing its
	// own record: otherwise the edit is silently overwritten on the source's next
	// push (#1701).
	if err := s.repo.GuardSourceOwnedWriteForSource(ctx, tx.Tx, projectID, existing, ident.sourceID, actorID); err != nil {
		return nil, false, err
	}

	actorType, actorID := actorFromContext(ctx, actorID)

	workCfg, err := s.objectTypeWorkConfig(ctx, projectID, req.Type)
	if err != nil {
		return nil, false, apperror.ErrInternal.WithMessage("failed to load schemas")
	}
	// Create and update are different contracts for work status: a create may
	// name the type's entry status (#422), while an update may never move the
	// status (every later transition is platform-owned). The upsert only applies
	// the initial-status default when it actually creates a new object.
	if existing == nil {
		if err := rejectAgentCreateWorkStatus(ctx, actorType, workCfg, req.Status, req.Properties); err != nil {
			return nil, false, err
		}
	} else if err := rejectAgentWorkStatusWriteCtx(ctx, actorType, isBoardEnabledConfig(workCfg), writesStatus(req.Status, req.Properties)); err != nil {
		return nil, false, err
	}
	if err := validateTypeStatus(workCfg, req.Status, req.Properties); err != nil {
		return nil, false, err
	}

	if existing == nil {
		// Create new object
		createStatus := applyInitialStatus(workCfg, req.Status, req.Properties)
		obj := &GraphObject{
			ProjectID:       projectID,
			BranchID:        req.BranchID,
			Type:            req.Type,
			Name:            resolveObjectName(req.Name),
			Key:             req.Key,
			Status:          statusForWrite(validatedProps, createStatus),
			Assignee:        req.Assignee,
			Namespace:       req.Namespace,
			Properties:      validatedProps,
			Labels:          req.Labels,
			ActorType:       &actorType,
			ActorID:         actorID,
			ExtractionJobID: req.ExtractionJobID,
		}
		// A source-identity upsert creates source-owned content (#1701).
		applySourceOwnership(obj, ident.sourceID)
		if schemaVersion != "" {
			obj.SchemaVersion = &schemaVersion
		}

		if err := s.repo.CreateInTx(ctx, tx.Tx, obj); err != nil {
			return nil, false, err
		}

		if err := tx.Commit(); err != nil {
			return nil, false, apperror.ErrDatabase.WithInternal(err)
		}

		s.enqueueEmbeddingForType(ctx, projectID, obj.Type, obj.ID.String())

		resp := obj.ToResponse()
		s.emitObjectCreated(ctx, resp)
		return resp, true, nil
	}

	// Object exists - check if it was deleted
	if existing.DeletedAt != nil {
		// A merge-ledger tombstone is not an ordinary deletion: this identity was
		// absorbed into another object on purpose. Restoring it would resurrect
		// the duplicate the merge removed and would leave the ledger pointing at
		// a live object it no longer owns, so the ledger wins and the write is
		// refused with the survivor named. Branch merge reads the same pointer
		// the same way (classifyMergeObject): merged means merged.
		if err := objectMergedRefusal(existing); err != nil {
			return nil, false, err
		}
		// Was deleted, create new version to "restore" with new properties. The
		// restore keeps the tombstoned title unless the caller names it: the
		// name is not part of the property payload that triggered the upsert.
		restoreName := existing.Name
		if req.Name != nil {
			restoreName = trimName(*req.Name)
		}
		newVersion := &GraphObject{
			Type:      req.Type,
			Name:      restoreName,
			Key:       req.Key,
			Status:    statusForWrite(validatedProps, req.Status),
			Assignee:  req.Assignee,
			Namespace: existing.Namespace,
			// A restore must not erase what a person pinned while the row was
			// live; the source's push is still overlaid below.
			Properties:      carryLocalEdits(existing.Properties, validatedProps),
			Labels:          req.Labels,
			DeletedAt:       nil,
			ActorType:       &actorType,
			ActorID:         actorID,
			ExtractionJobID: req.ExtractionJobID,
		}
		// Restoring through a source identity restores source-owned content.
		applySourceOwnership(newVersion, ident.sourceID)
		newVersion.ChangeSummary = computeChangeSummary(existing.Properties, validatedProps)
		if schemaVersion != "" {
			newVersion.SchemaVersion = &schemaVersion
		}

		if err := s.repo.CreateVersion(ctx, tx.Tx, existing, newVersion); err != nil {
			return nil, false, err
		}

		if err := tx.Commit(); err != nil {
			return nil, false, apperror.ErrDatabase.WithInternal(err)
		}

		s.enqueueEmbeddingForType(ctx, projectID, newVersion.Type, newVersion.ID.String())

		resp := newVersion.ToResponse()
		s.emitObjectUpdated(ctx, resp)
		return resp, false, nil
	}

	// Build the merged state to compare - check if properties, status, and labels changed
	newProps := validatedProps
	if newProps == nil {
		newProps = make(map[string]any)
	}
	// Provenance is exempt from property policy: union `_sources` with the
	// existing object before diffing/versioning so a later source document does
	// not clobber the ones already recorded.
	newProps = mergeProvenanceProps(existing.Properties, newProps)

	// A source-mirrored record can be overwritten by its next sync, so record
	// what this write pinned — or, on a source push, leave the pinned fields
	// alone (#1750). The distinction matters: an ordinary write is the person
	// editing and records pins; a source push is the one that honours them.
	if sourceMirrored(existing) {
		if ident.sourcePush {
			newProps = preserveLocalEdits(existing.Properties, newProps)
		} else {
			newProps = carryLocalEdits(existing.Properties, newProps)
			newProps = recordLocalPropertyEdits(newProps, changedPropertyKeys(existing.Properties, newProps))
		}
	}

	// Check if status changed. properties["status"] is authoritative, so an
	// upsert that sets it must update the column even when the top-level field
	// is absent (#2241).
	newStatus := existing.Status
	if req.Status != nil {
		newStatus = req.Status
	}
	newStatus = statusForWrite(newProps, newStatus)
	statusChanged := !statusesEqual(newStatus, existing.Status)

	// Check if labels changed
	newLabels := existing.Labels
	labelsChanged := req.Labels != nil && !labelsEqual(existing.Labels, req.Labels)
	if labelsChanged {
		newLabels = req.Labels
	}

	// Check if assignee changed: req.Assignee applies, otherwise the current lane
	// is preserved (mirrors Patch). An unrelated upsert must not clear the lane,
	// and an assignee-only upsert must be detected and applied.
	newAssignee := existing.Assignee
	assigneeChanged := false
	if req.Assignee != nil {
		if existing.Assignee == nil || *existing.Assignee != *req.Assignee {
			assigneeChanged = true
			newAssignee = req.Assignee
		}
	}

	// Title: only an explicit name writes it. properties["name"]/["title"] are
	// ordinary properties, never a title, and an upsert that omits the name
	// preserves the current one.
	newName := existing.Name
	if req.Name != nil {
		newName = trimName(*req.Name)
	}
	nameChanged := !namesEqual(newName, existing.Name)
	if sourceMirrored(existing) {
		if ident.sourcePush && titleIsLocallyEdited(existing.Properties) {
			// The title is pinned: the source's push leaves the person's title.
			newName = existing.Name
			nameChanged = false
		} else if !ident.sourcePush && nameChanged {
			newProps = recordLocalTitleEdit(newProps)
		}
	}

	// Cheap property-change probe. When status and labels are unchanged the
	// stored ContentHash isolates the properties (it hashes props+status+key+
	// labels, and upsert's key is fixed): a matching hash proves the properties
	// are unchanged, so the full key-by-key diff can be skipped entirely.
	var diff map[string]any
	if !statusChanged && !labelsChanged && len(existing.ContentHash) > 0 {
		if bytesEqual(computeContentHash(newProps, existing.Status, existing.Key, existing.Labels), existing.ContentHash) {
			diff = nil
		} else {
			diff = computeChangeSummary(existing.Properties, newProps)
		}
	} else {
		diff = computeChangeSummary(existing.Properties, newProps)
	}

	if diff == nil && !statusChanged && !labelsChanged && !assigneeChanged && !nameChanged {
		// No change - return existing (no-op)
		if existing.ExtractionJobID == nil && req.ExtractionJobID != nil {
			if _, err := tx.NewUpdate().Model((*GraphObject)(nil)).
				Set("extraction_job_id = ?", *req.ExtractionJobID).
				Where("id = ?", existing.ID).Exec(ctx); err != nil {
				return nil, false, fmt.Errorf("backfill extraction job id: %w", err)
			}
			existing.ExtractionJobID = req.ExtractionJobID
		}
		// A synthesis write that re-produces identical content takes the no-op
		// path and mints no version. Record its inputs on the existing version
		// row anyway: the row was still derived from this job, and the
		// re-extraction's supersede rule must see it as re-produced rather than
		// stale (#153).
		if lineageAppliesTo(existing.DataClass) {
			if err := s.repo.insertSynthesisLineage(ctx, tx.Tx, projectID, ContributionSubjectObject,
				existing.ID, synthesisInputsFromContext(ctx)); err != nil {
				return nil, false, fmt.Errorf("write object synthesis lineage: %w", err)
			}
		}
		if err := tx.Commit(); err != nil {
			return nil, false, apperror.ErrDatabase.WithInternal(err)
		}
		// Re-enqueue for embedding if not yet embedded (e.g. after an API key recovery).
		if existing.EmbeddingUpdatedAt == nil {
			s.enqueueEmbeddingForType(ctx, projectID, existing.Type, existing.ID.String())
		}
		resp := existing.ToResponse()
		resp.Properties = s.NormaliseDatePropertyValues(ctx, projectID, resp.Type, resp.Properties)
		return resp, false, nil
	}

	// Properties, status, labels, or assignee differ - create new version
	newVersion := &GraphObject{
		Type:            existing.Type,
		Name:            newName,
		Key:             existing.Key,
		Status:          newStatus,
		Assignee:        newAssignee,
		Namespace:       existing.Namespace,
		Properties:      newProps,
		Labels:          newLabels,
		ActorType:       &actorType,
		ActorID:         actorID,
		ExtractionJobID: req.ExtractionJobID,
	}
	// Promote an unowned mirror to source-owned; never move an owner (#1701).
	applySourceOwnershipIfUnowned(newVersion, existing, ident.sourceID)
	newVersion.ChangeSummary = diff
	if schemaVersion != "" {
		newVersion.SchemaVersion = &schemaVersion
	}

	// If properties/status/labels are unchanged (only the assignee changed), the
	// stored content hash is still valid — reuse it instead of re-marshalling.
	if diff == nil && !statusChanged && !labelsChanged && !nameChanged {
		newVersion.ContentHash = existing.ContentHash
	}

	if err := s.repo.CreateVersion(ctx, tx.Tx, existing, newVersion); err != nil {
		return nil, false, err
	}

	// Only re-embed when the embedding-relevant text actually changed; otherwise
	// carry the previous vector onto the new version row (#1478).
	wantEnqueue, err := s.carryEmbeddingIfUnchanged(ctx, tx.Tx, existing, newVersion, diff == nil)
	if err != nil {
		return nil, false, err
	}

	if err := tx.Commit(); err != nil {
		return nil, false, apperror.ErrDatabase.WithInternal(err)
	}

	if wantEnqueue {
		s.enqueueEmbeddingForType(ctx, projectID, newVersion.Type, newVersion.ID.String())
	}

	s.emitObjectUpdated(ctx, newVersion.ToResponse())

	return newVersion.ToResponse(), false, nil
}

// Patch updates a graph object by creating a new version.
func (s *Service) Patch(ctx context.Context, projectID, id uuid.UUID, req *PatchGraphObjectRequest, actorID *uuid.UUID) (*GraphObjectResponse, error) {
	// Resolve the canonical identity WITHOUT loading the properties JSONB. The
	// in-tx GetHeadByCanonicalID below is the single authoritative full-row read.
	ident, err := s.repo.GetObjectIdentity(ctx, projectID, id)
	if err != nil {
		return nil, err
	}

	// Fetch schemas BEFORE transaction to avoid deadlock (unchanged).
	var schemas *ExtractionSchemas
	if s.schemaProvider != nil {
		schemas, err = s.schemaProvider.GetProjectSchemas(ctx, projectID.String())
		if err != nil {
			s.log.Warn("failed to load schemas, skipping validation",
				slog.String("project_id", projectID.String()),
				slog.String("error", err.Error()))
		}
	}

	// Start transaction
	tx, err := s.repo.BeginTx(ctx)
	if err != nil {
		return nil, apperror.ErrDatabase.WithInternal(err)
	}
	defer s.rollbackTx(tx)

	// Acquire advisory lock on the canonical ID (same lock identity as before).
	if err := s.repo.AcquireObjectLock(ctx, tx.Tx, ident.CanonicalID); err != nil {
		return nil, err
	}

	// Pick the target branch exactly as the old pre-tx resolution did: an
	// explicit req.BranchID wins, otherwise honor the branch of the resolved
	// object (a physical-id lookup may resolve a branch-local HEAD).
	targetBranch := ident.BranchID
	if req.BranchID != nil {
		targetBranch = req.BranchID
	}

	// Authoritative HEAD read after acquiring the lock.
	current, err := s.repo.GetHeadByCanonicalID(ctx, tx.Tx, projectID, ident.CanonicalID, targetBranch)
	if err != nil {
		return nil, err
	}

	// Reject a tombstoned HEAD (GetHeadByCanonicalID does not filter deleted_at;
	// this preserves the previous branch-scoped "cannot patch deleted object").
	if current.DeletedAt != nil {
		return nil, apperror.ErrBadRequest.WithMessage("cannot patch deleted object")
	}

	// A source-owned object whose owner opted into exclusive writes is a mirror
	// of the source, not a document this endpoint may version (#1701). The
	// refusal happens under the advisory lock so it cannot race a changeset.
	//
	// Work state is the exception: a patch that only moves status and/or assignee
	// writes platform-owned fields and is always allowed (#1701).
	if !sourceWorkLocalPatch(req) {
		if err := s.repo.GuardSourceOwnedWrite(ctx, tx.Tx, projectID, current, actorID); err != nil {
			return nil, err
		}
	}

	actorType, actorID := actorFromContext(ctx, actorID)
	workCfg, err := s.objectTypeWorkConfig(ctx, projectID, current.Type)
	if err != nil {
		return nil, apperror.ErrInternal.WithMessage("failed to load schemas")
	}
	if err := rejectAgentWorkStatusWriteCtx(ctx, actorType, isBoardEnabledConfig(workCfg), writesStatus(req.Status, req.Properties)); err != nil {
		return nil, err
	}
	if err := validateTypeStatus(workCfg, req.Status, req.Properties); err != nil {
		return nil, err
	}

	// Fast no-op: a patch that touches no property/status/label/key/assignee field
	// cannot produce a new version. Skip building the merged map and the diff.
	if len(req.Properties) == 0 && req.Status == nil && req.Name == nil && req.Key == nil && req.Assignee == nil && !req.ReplaceLabels && len(req.Labels) == 0 {
		if err := tx.Commit(); err != nil {
			return nil, apperror.ErrDatabase.WithInternal(err)
		}
		resp := current.ToResponse()
		resp.Properties = s.NormaliseDatePropertyValues(ctx, projectID, resp.Type, resp.Properties)
		return resp, nil
	}

	// Merge properties
	newProps := make(map[string]any)
	for k, v := range current.Properties {
		newProps[k] = v
	}
	for k, v := range req.Properties {
		if v == nil {
			delete(newProps, k) // null removes property
		} else {
			newProps[k] = v
		}
	}

	// Validate patch delta properties against current schema.
	// We only check the keys being added/changed by this patch — not the full merged set —
	// so that objects created under an older schema version (with now-removed properties) can
	// still be patched on unrelated fields. Required-field enforcement is intentionally skipped
	// here; it applies at Create time, not on subsequent patches. The reserved root is the
	// exception for its required name: a patch may not clear it.
	var (
		patchSchema agents.ObjectSchema
		hasSchema   bool
	)
	if IsRootType(current.Type) {
		resolved, err := rootObjectSchemaOrError()
		if err != nil {
			return nil, err
		}
		patchSchema, hasSchema = resolved, true
		if raw, touched := req.Properties["name"]; touched {
			if raw == nil {
				return nil, badRequest("property validation failed: missing required field: name")
			}
			if str, ok := raw.(string); ok && strings.TrimSpace(str) == "" {
				return nil, badRequest("property validation failed: missing required field: name")
			}
		}
	} else if schemas != nil {
		patchSchema, hasSchema = schemas.ObjectSchemas[current.Type]
	}
	if hasSchema {
		start := time.Now()
		// Build a delta of only the keys actually being set (non-nil patch entries).
		// Nil-valued entries mean "delete this property" and need no validation.
		patchDelta := make(map[string]any)
		for k, v := range req.Properties {
			if v != nil {
				patchDelta[k] = v
			}
		}
		validatedDelta, err := validatePatchProperties(patchDelta, patchSchema)
		duration := time.Since(start)

		if err != nil {
			s.incrementValidationError(duration)
			return nil, apperror.ErrBadRequest.WithMessage("property validation failed: " + err.Error())
		}
		s.incrementValidationSuccess(duration)
		// Merge coerced delta values back into newProps.
		for k, v := range validatedDelta {
			newProps[k] = v
		}
		// Normalise the merged map, not just the delta: a patch that touches
		// an unrelated field must still converge inherited legacy date
		// values to YYYY-MM-DD (issue #402).
		newProps = normaliseDateProperties(newProps, patchSchema)
	}

	// Handle labels
	var newLabels []string
	if req.ReplaceLabels {
		newLabels = req.Labels
	} else if len(req.Labels) > 0 {
		// Merge labels (add new, remove duplicates)
		labelSet := make(map[string]bool)
		for _, l := range current.Labels {
			labelSet[l] = true
		}
		for _, l := range req.Labels {
			labelSet[l] = true
		}
		newLabels = make([]string, 0, len(labelSet))
		for l := range labelSet {
			newLabels = append(newLabels, l)
		}
	} else {
		newLabels = current.Labels
	}

	// Handle status. A properties["status"] written by this patch is
	// authoritative, so update_entity(properties={"status":"complete"}) always
	// wins; otherwise an explicit status wins over the stored mirror, which
	// describes the previous version, not this write (#1506). patchStatus also
	// keeps the mirror in step with the column when an explicit status wins.
	newStatus, statusChanged := patchStatus(current, req.Status, req.Properties, newProps)

	// Handle key: use req.Key if provided, otherwise preserve current
	newKey := current.Key
	if req.Key != nil {
		newKey = req.Key
	}

	// Handle title: only an explicit name writes it. properties["name"] and
	// ["title"] are ordinary properties, never a title, and a patch that omits
	// the name preserves the current one.
	newName := current.Name
	if req.Name != nil {
		newName = trimName(*req.Name)
	}

	// Handle assignee: use req.Assignee if provided, otherwise preserve current.
	newAssignee := current.Assignee
	if req.Assignee != nil {
		newAssignee = req.Assignee
	}

	newVersion := &GraphObject{
		Type:       current.Type,
		Name:       newName,
		Key:        newKey,
		Status:     newStatus,
		Assignee:   newAssignee,
		Properties: newProps,
		Labels:     newLabels,
		ActorType:  &actorType,
		ActorID:    actorID,
	}

	// Build the summary from the small request delta instead of diffing the full
	// property maps (the merge already applied the delta to newProps). When
	// patchStatus synced the properties["status"] mirror to an explicit status,
	// that change is not in the request delta, so add it: the history must not
	// record a version whose only change is invisible.
	summaryDelta := req.Properties
	if req.Properties["status"] == nil && !jsonEqual(newProps["status"], current.Properties["status"]) {
		summaryDelta = make(map[string]any, len(req.Properties)+1)
		for k, v := range req.Properties {
			summaryDelta[k] = v
		}
		summaryDelta["status"] = newProps["status"]
	}
	newVersion.ChangeSummary = computeChangeSummaryFromDelta(current.Properties, summaryDelta, newProps)

	// Check if labels changed
	labelsChanged := !labelsEqual(current.Labels, newLabels)

	// Check if key changed
	keyChanged := false
	if req.Key != nil {
		if current.Key == nil || *current.Key != *req.Key {
			keyChanged = true
		}
	}

	// Check if assignee changed
	assigneeChanged := false
	if req.Assignee != nil {
		if current.Assignee == nil || *current.Assignee != *req.Assignee {
			assigneeChanged = true
		}
	}

	// Check if title changed
	nameChanged := !namesEqual(newName, current.Name)

	// No effective change — return existing version without creating a new one
	if newVersion.ChangeSummary == nil && !statusChanged && !labelsChanged && !keyChanged && !assigneeChanged && !nameChanged {
		if err := tx.Commit(); err != nil {
			return nil, apperror.ErrDatabase.WithInternal(err)
		}
		resp := current.ToResponse()
		resp.Properties = s.NormaliseDatePropertyValues(ctx, projectID, resp.Type, resp.Properties)
		return resp, nil
	}

	// A person's edit of a source-mirrored record is pinned before the version
	// is written: the next sync from the owning source leaves these fields
	// alone instead of silently replacing them (#1750). The change summary above
	// deliberately omits the pin — it records the content change, not the
	// bookkeeping that protects it.
	if sourceMirrored(current) {
		newProps = recordLocalPropertyEdits(newProps, changedPropertyKeys(current.Properties, newProps))
		if nameChanged {
			newProps = recordLocalTitleEdit(newProps)
		}
		newVersion.Properties = newProps
	}

	// Only the assignee changed (no props/status/labels/key) → the stored content
	// hash still describes this version; reuse it instead of re-marshalling.
	if newVersion.ChangeSummary == nil && !statusChanged && !labelsChanged && !keyChanged && !nameChanged {
		newVersion.ContentHash = current.ContentHash
	}

	if err := s.repo.CreateVersion(ctx, tx.Tx, current, newVersion); err != nil {
		return nil, err
	}

	// Only re-embed when the embedding-relevant text actually changed; otherwise
	// carry the previous vector onto the new version row (#1478).
	wantEnqueue, err := s.carryEmbeddingIfUnchanged(ctx, tx.Tx, current, newVersion, newVersion.ChangeSummary == nil)
	if err != nil {
		return nil, err
	}

	if err := tx.Commit(); err != nil {
		return nil, apperror.ErrDatabase.WithInternal(err)
	}

	if wantEnqueue {
		s.enqueueEmbeddingForType(ctx, projectID, newVersion.Type, newVersion.ID.String())
	}

	if newVersion.Key != nil {
		objType := newVersion.Type
		entityType := entityTypeObject
		var fieldsChanged []string
		if newVersion.ChangeSummary != nil {
			for k := range newVersion.ChangeSummary {
				fieldsChanged = append(fieldsChanged, k)
			}
		}
		s.logEvent(ctx, LogParams{
			ProjectID:  projectID,
			BranchID:   newVersion.BranchID,
			EventType:  EventTypeUpdated,
			EntityType: &entityType,
			ObjectType: &objType,
			ActorType:  actorType,
			ActorID:    actorID,
			Metadata: map[string]any{
				"key":            *newVersion.Key,
				"name":           objectTitle(newVersion),
				"object_type":    newVersion.Type,
				"fields_changed": fieldsChanged,
			},
		})
	}

	s.emitObjectUpdated(ctx, newVersion.ToResponse())

	return newVersion.ToResponse(), nil
}

// Delete soft-deletes a graph object by creating a tombstone version.
func (s *Service) Delete(ctx context.Context, projectID, id uuid.UUID, actorID *uuid.UUID, branchID *uuid.UUID, reason *string) error {
	actorType, actorID := actorFromContext(ctx, actorID)

	current, err := s.repo.GetByID(ctx, projectID, id)
	if err != nil {
		return err
	}

	if current.DeletedAt != nil {
		return apperror.ErrBadRequest.WithMessage("object already deleted")
	}

	tx, err := s.repo.BeginTx(ctx)
	if err != nil {
		return apperror.ErrDatabase.WithInternal(err)
	}
	defer s.rollbackTx(tx)

	if err := s.repo.AcquireObjectLock(ctx, tx.Tx, current.CanonicalID); err != nil {
		return err
	}

	// Tombstoning is a version write like any other, so an exclusive source's
	// object cannot be deleted by a non-source writer (#1701). The check runs
	// after the lock and against the HEAD that is actually tombstoned: reading it
	// before the lock would let a concurrent write change the head (and its
	// owner) under the decision.
	if branchID != nil {
		// Branch-scoped delete: try to get branch-local HEAD first.
		// If none exists, fall back to main HEAD and create a branch-local tombstone.
		branchHead, err := s.repo.GetHeadByCanonicalID(ctx, tx.Tx, projectID, current.CanonicalID, branchID)
		if err != nil {
			appErr, ok := errors.AsType[*apperror.Error](err)
			if !ok || appErr.HTTPStatus != 404 {
				return err
			}
			// No branch-local HEAD — fetch main HEAD and create tombstone directly on branch.
			mainHead, merr := s.repo.GetHeadByCanonicalID(ctx, tx.Tx, projectID, current.CanonicalID, nil)
			if merr != nil {
				return merr
			}
			if err := s.repo.GuardSourceOwnedWrite(ctx, tx.Tx, projectID, mainHead, actorID); err != nil {
				return err
			}
			if err := s.repo.SoftDeleteOnBranch(ctx, tx.Tx, mainHead, branchID, actorType, actorID, reason); err != nil {
				return err
			}
			current = mainHead
		} else {
			if err := s.repo.GuardSourceOwnedWrite(ctx, tx.Tx, projectID, branchHead, actorID); err != nil {
				return err
			}
			if err := s.repo.SoftDelete(ctx, tx.Tx, branchHead, actorType, actorID, reason); err != nil {
				return err
			}
			current = branchHead
		}
	} else {
		// Main branch delete: re-fetch HEAD after lock.
		current, err = s.repo.GetHeadByCanonicalID(ctx, tx.Tx, projectID, current.CanonicalID, nil)
		if err != nil {
			return err
		}
		if err := s.repo.GuardSourceOwnedWrite(ctx, tx.Tx, projectID, current, actorID); err != nil {
			return err
		}
		if err := s.repo.SoftDelete(ctx, tx.Tx, current, actorType, actorID, reason); err != nil {
			return err
		}
	}

	// Cascade: soft-delete all live relationships touching this canonical object.
	// This mirrors the expected behaviour: deleting a node orphans its edges.
	// IncludeAllBranches: the cascade must remove every live relationship touching
	// the object, including ones on branches the calling agent cannot read (#265).
	incoming, outgoing, err := s.repo.GetEdges(ctx, projectID, current.CanonicalID, GetEdgesParams{IncludeAllBranches: true})
	if err != nil {
		return apperror.ErrDatabase.WithInternal(fmt.Errorf("cascade delete edges: %w", err))
	}
	for _, rel := range append(incoming, outgoing...) {
		if err := s.repo.SoftDeleteRelationship(ctx, tx.Tx, rel, actorType, actorID, reason); err != nil {
			return apperror.ErrDatabase.WithInternal(fmt.Errorf("cascade delete relationship %s: %w", rel.CanonicalID, err))
		}
	}

	if err := tx.Commit(); err != nil {
		return err
	}

	if current.Key != nil {
		objType := current.Type
		entityType := entityTypeObject
		s.logEvent(ctx, LogParams{
			ProjectID:  projectID,
			BranchID:   current.BranchID,
			EventType:  EventTypeDeleted,
			EntityType: &entityType,
			ObjectType: &objType,
			ActorType:  actorType,
			ActorID:    actorID,
			Metadata: map[string]any{
				"key":         *current.Key,
				"name":        objectTitle(current),
				"object_type": current.Type,
			},
		})
	}

	s.emitObjectDeleted(ctx, current.ProjectID.String(), current.CanonicalID.String(), current.Type)

	return nil
}

// Restore restores a soft-deleted graph object.
func (s *Service) Restore(ctx context.Context, projectID, id uuid.UUID, actorID *uuid.UUID) (*GraphObjectResponse, error) {
	actorType, actorID := actorFromContext(ctx, actorID)

	current, err := s.repo.GetByIDIncludeDeleted(ctx, projectID, id)
	if err != nil {
		return nil, err
	}

	if current.DeletedAt == nil {
		return nil, apperror.ErrBadRequest.WithMessage("object is not deleted")
	}

	tx, err := s.repo.BeginTx(ctx)
	if err != nil {
		return nil, apperror.ErrDatabase.WithInternal(err)
	}
	defer s.rollbackTx(tx)

	if err := s.repo.AcquireObjectLock(ctx, tx.Tx, current.CanonicalID); err != nil {
		return nil, err
	}

	// Re-fetch HEAD after lock
	current, err = s.repo.GetHeadByCanonicalID(ctx, tx.Tx, projectID, current.CanonicalID, current.BranchID)
	if err != nil {
		return nil, err
	}

	// The explicit path agrees with the write path: a merge tombstone is not a
	// deletion to undo. Restoring it would resurrect the absorbed identity the
	// ledger says is gone and reopen the duplicate on the next discovery run, so
	// it is refused with the survivor named rather than treated as an unmerge.
	if err := objectMergedRefusal(current); err != nil {
		return nil, err
	}

	// Restoring versions the tombstoned row, so it is refused for an exclusive
	// source-owned object like any other non-source write (#1701).
	if err := s.repo.GuardSourceOwnedWrite(ctx, tx.Tx, projectID, current, actorID); err != nil {
		return nil, err
	}

	if err := s.repo.Restore(ctx, tx.Tx, current, actorType, actorID); err != nil {
		return nil, err
	}

	if err := tx.Commit(); err != nil {
		return nil, apperror.ErrDatabase.WithInternal(err)
	}

	// Re-fetch the new HEAD to return
	restored, err := s.repo.GetHeadByCanonicalID(ctx, s.repo.DB(), projectID, current.CanonicalID, current.BranchID)
	if err != nil {
		return nil, err
	}

	if restored.Key != nil {
		objType := restored.Type
		entityType := entityTypeObject
		s.logEvent(ctx, LogParams{
			ProjectID:  projectID,
			BranchID:   restored.BranchID,
			EventType:  EventTypeRestored,
			EntityType: &entityType,
			ObjectType: &objType,
			ActorType:  actorType,
			ActorID:    actorID,
			Metadata: map[string]any{
				"key":         *restored.Key,
				"name":        objectTitle(restored),
				"object_type": restored.Type,
			},
		})
	}

	s.emitObjectUpdated(ctx, restored.ToResponse())

	// Enqueue embedding — the restored version has a new physical row with NULL embedding_v2.
	s.enqueueEmbeddingForType(ctx, projectID, restored.Type, restored.ID.String())

	resp := restored.ToResponse()
	resp.Properties = s.NormaliseDatePropertyValues(ctx, projectID, resp.Type, resp.Properties)
	return resp, nil
}

// GetHistory returns version history for a graph object.
func (s *Service) GetHistory(ctx context.Context, projectID, id uuid.UUID) (*ObjectHistoryResponse, error) {
	// First get the object to find its canonical ID
	obj, err := s.repo.GetByID(ctx, projectID, id)
	if err != nil {
		return nil, err
	}

	versions, err := s.repo.GetHistory(ctx, projectID, obj.CanonicalID)
	if err != nil {
		return nil, err
	}

	data := make([]*GraphObjectResponse, len(versions))
	for i, v := range versions {
		data[i] = v.ToResponse()
		data[i].Properties = s.NormaliseDatePropertyValues(ctx, projectID, data[i].Type, data[i].Properties)
	}

	// Each version reports its own contributors, in one query for the whole
	// history — the version row is what the contributions are keyed to, so a
	// superseded version keeps the rows it arrived with.
	if err := s.fillObjectContributions(ctx, projectID, data); err != nil {
		return nil, err
	}
	// Each version also reports the inputs it was derived from, in the same one
	// query for the whole history (#153).
	if err := s.fillObjectSynthesisLineage(ctx, projectID, data); err != nil {
		return nil, err
	}

	return &ObjectHistoryResponse{Versions: data}, nil
}

// GetEdges returns incoming and outgoing relationships for an object.
// The objectID can be either a physical id or a canonical_id.
func (s *Service) GetEdges(ctx context.Context, projectID, objectID uuid.UUID, params GetEdgesParams) (*GetObjectEdgesResponse, error) {
	// Resolve the object to get its canonical_id, since relationships store canonical IDs.
	obj, err := s.repo.GetByID(ctx, projectID, objectID)
	if err != nil {
		return nil, err
	}

	incoming, outgoing, err := s.repo.GetEdges(ctx, projectID, obj.CanonicalID, params)
	if err != nil {
		return nil, err
	}

	incomingResp := make([]*GraphRelationshipResponse, len(incoming))
	for i, r := range incoming {
		incomingResp[i] = r.ToResponse()
	}

	outgoingResp := make([]*GraphRelationshipResponse, len(outgoing))
	for i, r := range outgoing {
		outgoingResp[i] = r.ToResponse()
	}

	// One contributions query covers both directions.
	edges := make([]*GraphRelationshipResponse, 0, len(incomingResp)+len(outgoingResp))
	edges = append(edges, incomingResp...)
	edges = append(edges, outgoingResp...)
	// Edge date properties converge on read as well. Only the queried object's
	// type is loaded here, so an endpoint-agnostic schema or one keyed on that
	// side matches; the other endpoint's type is unknown.
	s.normaliseRelationshipResponseDates(ctx, projectID, edges, map[uuid.UUID]string{obj.CanonicalID: obj.Type})
	if err := s.fillRelationshipContributions(ctx, projectID, edges); err != nil {
		return nil, err
	}

	return &GetObjectEdgesResponse{
		Incoming: incomingResp,
		Outgoing: outgoingResp,
	}, nil
}

// GetEdgesBatch returns incoming and outgoing relationships for multiple
// canonical IDs in a single batched query. It takes canonical IDs directly —
// the caller is expected to already hold canonical IDs (no resolution).
func (s *Service) GetEdgesBatch(ctx context.Context, projectID uuid.UUID, canonicalIDs []uuid.UUID, params GetEdgesParams) (map[uuid.UUID]*GetObjectEdgesResponse, error) {
	edgesByObject, err := s.repo.GetEdgesForObjects(ctx, projectID, canonicalIDs, params)
	if err != nil {
		return nil, err
	}

	resp := make(map[uuid.UUID]*GetObjectEdgesResponse, len(edgesByObject))
	all := make([]*GraphRelationshipResponse, 0)
	for canonicalID, edges := range edgesByObject {
		incoming := make([]*GraphRelationshipResponse, len(edges.Incoming))
		for i, r := range edges.Incoming {
			incoming[i] = r.ToResponse()
		}
		outgoing := make([]*GraphRelationshipResponse, len(edges.Outgoing))
		for i, r := range edges.Outgoing {
			outgoing[i] = r.ToResponse()
		}
		all = append(all, incoming...)
		all = append(all, outgoing...)
		resp[canonicalID] = &GetObjectEdgesResponse{
			Incoming: incoming,
			Outgoing: outgoing,
		}
	}

	// Endpoint object types are not loaded for a batch read, so only the
	// endpoint-agnostic relationship schema can normalise here — same as
	// ListRelationships. Without this, batch consumers would still see the
	// legacy date shape that GetEdges has already converged.
	s.normaliseRelationshipResponseDates(ctx, projectID, all, nil)

	// Every edge in the batch shares one contributions query.
	if err := s.fillRelationshipContributions(ctx, projectID, all); err != nil {
		return nil, err
	}

	return resp, nil
}

// computeChangeSummary creates an RFC 6901 JSON Pointer diff.
func computeChangeSummary(oldProps, newProps map[string]any) map[string]any {
	added := make(map[string]any)
	removed := make([]string, 0)
	updated := make(map[string]any)
	paths := make([]string, 0)

	// Find added and updated
	for k, newVal := range newProps {
		path := "/" + k
		if oldVal, exists := oldProps[k]; !exists {
			added[path] = newVal
			paths = append(paths, path)
		} else if !jsonEqual(oldVal, newVal) {
			updated[path] = map[string]any{
				"from": oldVal,
				"to":   newVal,
			}
			paths = append(paths, path)
		}
	}

	// Find removed
	for k := range oldProps {
		if _, exists := newProps[k]; !exists {
			path := "/" + k
			removed = append(removed, path)
			paths = append(paths, path)
		}
	}

	if len(added) == 0 && len(removed) == 0 && len(updated) == 0 {
		return nil
	}

	return map[string]any{
		"added":   added,
		"removed": removed,
		"updated": updated,
		"paths":   paths,
		"meta": map[string]any{
			"added":   len(added),
			"removed": len(removed),
			"updated": len(updated),
		},
	}
}

// computeChangeSummaryFromDelta builds the same RFC 6901 diff as
// computeChangeSummary(oldProps, merged), but visits only the keys present in
// delta. It is equivalent whenever merged differs from oldProps only at keys in
// delta (true for Patch: merged = oldProps overwritten at req.Properties keys),
// while costing O(len(delta)) instead of O(len(properties)) — so a small patch
// on a large object no longer diffs/marshals the whole JSONB (#1478).
func computeChangeSummaryFromDelta(oldProps map[string]any, delta map[string]any, merged map[string]any) map[string]any {
	added := make(map[string]any)
	removed := make([]string, 0)
	updated := make(map[string]any)
	paths := make([]string, 0)

	for k := range delta {
		path := "/" + k
		newVal, present := merged[k]
		if !present {
			// A nil delta value deletes the property; deleting an absent key is a no-op.
			if _, existed := oldProps[k]; existed {
				removed = append(removed, path)
				paths = append(paths, path)
			}
			continue
		}
		oldVal, existed := oldProps[k]
		if !existed {
			added[path] = newVal
			paths = append(paths, path)
		} else if !jsonEqual(oldVal, newVal) {
			updated[path] = map[string]any{"from": oldVal, "to": newVal}
			paths = append(paths, path)
		}
	}

	if len(added) == 0 && len(removed) == 0 && len(updated) == 0 {
		return nil
	}

	return map[string]any{
		"added":   added,
		"removed": removed,
		"updated": updated,
		"paths":   paths,
		"meta": map[string]any{
			"added":   len(added),
			"removed": len(removed),
			"updated": len(updated),
		},
	}
}

// jsonEqual compares two values for JSON equality.
func jsonEqual(a, b any) bool {
	aJSON, _ := json.Marshal(a)
	bJSON, _ := json.Marshal(b)
	return string(aJSON) == string(bJSON)
}

// =============================================================================
// Relationship Operations
// =============================================================================

// humanizeRelationType converts a relation type to a human-readable format.
// Example: WORKS_FOR -> "works for", FOUNDED_BY -> "founded by"
func humanizeRelationType(relType string) string {
	return strings.ToLower(strings.ReplaceAll(relType, "_", " "))
}

// normalizeRelationType converts any casing variant to lower_snake_case.
// Handles: PascalCase, camelCase, UPPER_SNAKE, spaces, mixed.
// Examples: "ParticipatedIn" -> "participated_in", "WORKS FOR" -> "works_for"
func normalizeRelationType(relType string) string {
	// First handle spaces -> underscore
	s := strings.ReplaceAll(relType, " ", "_")
	// Insert underscore before uppercase letters that follow lowercase (PascalCase/camelCase)
	var b strings.Builder
	runes := []rune(s)
	for i, r := range runes {
		if i > 0 && unicode.IsUpper(r) && unicode.IsLower(runes[i-1]) {
			b.WriteRune('_')
		}
		b.WriteRune(r)
	}
	return strings.ToLower(b.String())
}

// getDisplayName extracts a display name from a graph object for embedding text.
// The first-class name is the only title; a nameless object falls back to its
// key and then its id, never to properties["name"] (#824).
func getDisplayName(obj *GraphObject) string {
	if obj.Name != nil && *obj.Name != "" {
		return *obj.Name
	}
	if obj.Key != nil && *obj.Key != "" {
		return *obj.Key
	}
	return obj.ID.String()
}

// generateTripletText creates natural language triplet from a relationship.
// Format: "{source.name} {label_or_humanized_type} {target.name}"
// Example: "Elon Musk founded Tesla"
// If the relationship has an explicit label, it is used directly.
// Otherwise the type is humanized (e.g. WORKS_FOR -> "works for").
func generateTripletText(source, target *GraphObject, rel *GraphRelationship) string {
	sourceName := getDisplayName(source)
	targetName := getDisplayName(target)
	var predicate string
	if rel.Label != nil && *rel.Label != "" {
		predicate = *rel.Label
	} else {
		predicate = humanizeRelationType(rel.Type)
	}
	return fmt.Sprintf("%s %s %s", sourceName, predicate, targetName)
}

// embedTripletText generates an embedding vector for a relationship triplet.
// Returns the embedding vector and timestamp, or nil if embeddings are disabled.
func (s *Service) embedTripletText(ctx context.Context, tripletText string) ([]float32, *time.Time, error) {
	if s.embeddings == nil {
		return nil, nil, nil
	}

	embedding, err := s.embeddings.EmbedDocument(ctx, tripletText)
	if err != nil {
		return nil, nil, fmt.Errorf("embed triplet: %w", err)
	}

	if embedding == nil || len(embedding) == 0 {
		return nil, nil, nil
	}

	now := time.Now()
	return embedding, &now, nil
}

// vectorToString converts a float32 slice to a string representation for pgvector.
func vectorToString(v []float32) string {
	if len(v) == 0 {
		return "[]"
	}
	result := "["
	for i, val := range v {
		if i > 0 {
			result += ","
		}
		result += fmt.Sprintf("%f", val)
	}
	result += "]"
	return result
}

// SearchRelationshipsResponse is the paginated response for relationship searches.
// Standard field names: items, next_cursor, total (consistent with SearchGraphObjectsResponse)
type SearchRelationshipsResponse struct {
	Items      []*GraphRelationshipResponse `json:"items"`
	NextCursor *string                      `json:"next_cursor,omitempty"`
	Total      int                          `json:"total"`
}

// ListRelationships returns relationships matching the given parameters.
// CountRelationships returns the total count of relationships matching the given parameters.
func (s *Service) CountRelationships(ctx context.Context, params RelationshipListParams) (int, error) {
	// Resolve SrcID/DstID to canonical_id values, since relationships store canonical IDs.
	if params.SrcID != nil {
		obj, err := s.repo.GetByID(ctx, params.ProjectID, *params.SrcID)
		if err != nil {
			return 0, err
		}
		params.SrcID = &obj.CanonicalID
	}
	if params.DstID != nil {
		obj, err := s.repo.GetByID(ctx, params.ProjectID, *params.DstID)
		if err != nil {
			return 0, err
		}
		params.DstID = &obj.CanonicalID
	}

	return s.repo.CountRelationships(ctx, params)
}

func (s *Service) ListRelationships(ctx context.Context, params RelationshipListParams) (*SearchRelationshipsResponse, error) {
	// Cap the limit for the same reason as List — see Repository.MaxListLimit.
	if params.Limit <= 0 {
		params.Limit = 50
	}
	if params.Limit > s.repo.MaxListLimit() {
		params.Limit = s.repo.MaxListLimit()
	}

	// Resolve SrcID/DstID to canonical_id values, since relationships store canonical IDs.
	// The caller may pass either a physical id or a canonical_id.
	if params.SrcID != nil {
		obj, err := s.repo.GetByID(ctx, params.ProjectID, *params.SrcID)
		if err != nil {
			return nil, err
		}
		params.SrcID = &obj.CanonicalID
	}
	if params.DstID != nil {
		obj, err := s.repo.GetByID(ctx, params.ProjectID, *params.DstID)
		if err != nil {
			return nil, err
		}
		params.DstID = &obj.CanonicalID
	}

	// Run count and list queries
	total, err := s.repo.CountRelationships(ctx, params)
	if err != nil {
		return nil, err
	}

	rels, err := s.repo.ListRelationships(ctx, params)
	if err != nil {
		return nil, err
	}

	hasMore := len(rels) > params.Limit
	if hasMore {
		rels = rels[:params.Limit]
	}

	items := make([]*GraphRelationshipResponse, len(rels))
	for i, rel := range rels {
		items[i] = rel.ToResponse()
	}
	// Endpoint types are not loaded for a generic relationship list, so only an
	// endpoint-agnostic relationship schema can normalise here.
	s.normaliseRelationshipResponseDates(ctx, params.ProjectID, items, nil)

	// One query for the whole page, so a list response is not N+1.
	if err := s.fillRelationshipContributions(ctx, params.ProjectID, items); err != nil {
		return nil, err
	}

	var nextCursor *string
	if hasMore && len(rels) > 0 {
		last := rels[len(rels)-1]
		cursor := encodeCursor(last.CreatedAt, last.ID)
		nextCursor = &cursor
	}

	return &SearchRelationshipsResponse{
		Items:      items,
		NextCursor: nextCursor,
		Total:      total,
	}, nil
}

// GetRelationship returns a relationship by its ID.
func (s *Service) GetRelationship(ctx context.Context, projectID, id uuid.UUID) (*GraphRelationshipResponse, error) {
	rel, err := s.repo.GetRelationshipByID(ctx, projectID, id)
	if err != nil {
		return nil, err
	}

	// Only return non-deleted relationships
	if rel.DeletedAt != nil {
		return nil, apperror.ErrNotFound
	}

	resp := rel.ToResponse()
	// The endpoint types are not fetched for a single-edge read; normalise with
	// the endpoint-agnostic schema only.
	s.normaliseRelationshipResponseDates(ctx, projectID, []*GraphRelationshipResponse{resp}, nil)
	if err := s.fillRelationshipContributions(ctx, projectID, []*GraphRelationshipResponse{resp}); err != nil {
		return nil, err
	}
	return resp, nil
}

// createRelationship creates a new relationship or returns existing if properties match.
// The boolean return indicates whether a NEW head relationship was inserted.
func (s *Service) createRelationship(ctx context.Context, projectID uuid.UUID, req *CreateGraphRelationshipRequest, actorID *uuid.UUID) (*GraphRelationshipResponse, bool, error) {
	// Validate: no self-loops
	if req.SrcID == req.DstID {
		return nil, false, apperror.ErrBadRequest.WithMessage("self_loop_not_allowed")
	}

	actorType, actorID := actorFromContext(ctx, actorID)

	// Normalise once: the schema lookup, the inverse-type lookup, the advisory
	// lock and the stored row must all agree on the canonical type (#175/#176).
	relType := normalizeRelationType(req.Type)

	// Pre-load inverse map to avoid mutex deadlock with DB connection pool
	// If the cache is empty, this fetches from DB before we hold a transaction.
	if s.inverseTypeProvider != nil {
		_, _ = s.inverseTypeProvider.GetInverseType(ctx, projectID.String(), relType)
	}

	// Fetch schemas BEFORE transaction to avoid deadlock
	var schemas *ExtractionSchemas
	var schemaErr error
	if s.schemaProvider != nil {
		schemas, schemaErr = s.schemaProvider.GetProjectSchemas(ctx, projectID.String())
		if schemaErr != nil {
			s.log.Warn("failed to load schemas for relationship validation, skipping",
				slog.String("project_id", projectID.String()),
				slog.String("error", schemaErr.Error()))
		}
	}

	// Start transaction
	tx, err := s.repo.BeginTx(ctx)
	if err != nil {
		return nil, false, apperror.ErrDatabase.WithInternal(err)
	}
	defer s.rollbackTx(tx)

	// Validate endpoints exist and are not deleted
	srcObj, dstObj, err := s.repo.ValidateEndpoints(ctx, tx.Tx, projectID, req.SrcID, req.DstID)
	if err != nil {
		return nil, false, err
	}

	// Check branch consistency
	effectiveBranchID := req.BranchID
	if effectiveBranchID != nil {
		// Both endpoints must be on the same branch
		if (srcObj.BranchID == nil || *srcObj.BranchID != *effectiveBranchID) ||
			(dstObj.BranchID == nil || *dstObj.BranchID != *effectiveBranchID) {
			return nil, false, apperror.ErrBadRequest.WithMessage("relationship_branch_mismatch")
		}
	} else {
		// If no branch specified, endpoints must be on main branch (null) or same branch
		if !branchIDsEqual(srcObj.BranchID, dstObj.BranchID) {
			return nil, false, apperror.ErrBadRequest.WithMessage("relationship_branch_mismatch")
		}
		effectiveBranchID = srcObj.BranchID
	}

	// Attempt lock-free insert using ON CONFLICT DO NOTHING (protected by partial unique index).
	// No advisory lock needed for the common "create new" path.

	// Validate relationship type, endpoint types, and properties against schema.
	if schemas != nil {
		validated, err := validateRelationshipProperties(relType, srcObj.Type, dstObj.Type, req.Properties, schemas)
		if err != nil {
			return nil, false, apperror.ErrBadRequest.WithMessage(err.Error())
		}
		// Store the coerced values, not the caller's raw map (nil stays nil: the
		// store and API treat "no properties" as absent).
		if req.Properties != nil {
			req.Properties = validated
		}
	}

	rel := &GraphRelationship{
		ProjectID:  projectID,
		BranchID:   effectiveBranchID,
		Type:       relType,
		Label:      req.Label,
		SrcID:      srcObj.CanonicalID,
		DstID:      dstObj.CanonicalID,
		Properties: req.Properties,
		Weight:     req.Weight,
		Namespace:  srcObj.Namespace,
		ActorType:  &actorType,
		ActorID:    actorID,
	}
	rel.ChangeSummary = computeChangeSummary(nil, req.Properties)

	created, err := s.repo.CreateRelationship(ctx, tx.Tx, rel)
	if err != nil {
		return nil, false, err
	}

	if created {
		// New relationship was inserted — auto-create inverse if configured.
		var inverseResponse *GraphRelationshipResponse
		var inverseRelID string
		if s.inverseTypeProvider != nil {
			inverseResponse, inverseRelID = s.maybeCreateInverse(ctx, tx.Tx, projectID, effectiveBranchID, relType, srcObj, dstObj, req.Properties, req.Weight, actorType, actorID)
		}

		if err := tx.Commit(); err != nil {
			return nil, false, apperror.ErrDatabase.WithInternal(err)
		}

		// Enqueue async embeddings after commit — never block the response.
		s.enqueueRelationshipEmbedding(ctx, rel.ID.String())
		if inverseRelID != "" {
			s.enqueueRelationshipEmbedding(ctx, inverseRelID)
		}

		{
			var srcKey, dstKey string
			if srcObj.Key != nil {
				srcKey = *srcObj.Key
			}
			if dstObj.Key != nil {
				dstKey = *dstObj.Key
			}
			entityType := entityTypeRelationship
			s.logEvent(ctx, LogParams{
				ProjectID:  projectID,
				BranchID:   effectiveBranchID,
				EventType:  EventTypeRelated,
				EntityType: &entityType,
				ObjectType: &relType,
				ActorType:  actorType,
				ActorID:    actorID,
				Metadata: map[string]any{
					"src_key":  srcKey,
					"rel_type": relType,
					"dst_key":  dstKey,
				},
			})
		}

		resp := rel.ToResponse()
		resp.InverseRelationship = inverseResponse
		return resp, true, nil
	}

	// Conflict: relationship HEAD already exists (another concurrent goroutine inserted it).
	// Roll back the current tx — we don't need it for a read-only check.
	s.rollbackTx(tx)

	// Read HEAD outside any transaction (no lock needed — the row is stable).
	existing, err := s.repo.GetRelationshipHead(ctx, s.repo.DB(), projectID, effectiveBranchID, relType, srcObj.CanonicalID, dstObj.CanonicalID)
	if err != nil {
		return nil, false, err
	}
	if existing == nil {
		// Extremely rare race: HEAD was deleted between our failed insert and the read.
		// Treat as "not found" — the caller can retry.
		return nil, false, apperror.ErrNotFound.WithMessage("relationship_head_not_found_after_conflict")
	}

	// Fast path: no change needed (common during bulk seeding).
	if existing.DeletedAt == nil {
		diff := computeChangeSummary(existing.Properties, req.Properties)
		if diff == nil {
			return existing.ToResponse(), false, nil
		}
	}

	// Slow path: we need to create a new version (deleted restore or property change).
	// Open a fresh transaction, acquire advisory lock to prevent concurrent version racing.
	tx2, err := s.repo.BeginTx(ctx)
	if err != nil {
		return nil, false, apperror.ErrDatabase.WithInternal(err)
	}
	defer s.rollbackTx(tx2)

	if err := s.repo.AcquireRelationshipLock(ctx, tx2.Tx, projectID, relType, srcObj.CanonicalID, dstObj.CanonicalID); err != nil {
		return nil, false, err
	}

	// Re-fetch inside the locked tx to get the definitive current HEAD.
	existing, err = s.repo.GetRelationshipHead(ctx, tx2.Tx, projectID, effectiveBranchID, relType, srcObj.CanonicalID, dstObj.CanonicalID)
	if err != nil {
		return nil, false, err
	}
	if existing == nil {
		return nil, false, apperror.ErrNotFound.WithMessage("relationship_head_not_found_after_lock")
	}

	if existing.DeletedAt != nil {
		// Was deleted, restore with new properties.
		newVersion := &GraphRelationship{
			Label:      req.Label,
			Properties: req.Properties,
			Weight:     req.Weight,
			DeletedAt:  nil,
			ActorType:  &actorType,
			ActorID:    actorID,
		}
		newVersion.ChangeSummary = computeChangeSummary(existing.Properties, req.Properties)

		if err := s.repo.CreateRelationshipVersion(ctx, tx2.Tx, existing, newVersion); err != nil {
			return nil, false, err
		}

		if err := tx2.Commit(); err != nil {
			return nil, false, apperror.ErrDatabase.WithInternal(err)
		}

		s.enqueueRelationshipEmbedding(ctx, newVersion.ID.String())

		newHead, _ := s.repo.GetRelationshipHead(ctx, s.repo.DB(), projectID, effectiveBranchID, relType, srcObj.CanonicalID, dstObj.CanonicalID)
		if newHead == nil {
			return newVersion.ToResponse(), false, nil
		}
		return newHead.ToResponse(), false, nil
	}

	// Check if properties changed (re-read under lock).
	diff := computeChangeSummary(existing.Properties, req.Properties)
	if diff == nil {
		// No change - return existing (no commit needed).
		return existing.ToResponse(), false, nil
	}

	// Properties differ - create new version.
	newVersion := &GraphRelationship{
		Label:         req.Label,
		Properties:    req.Properties,
		Weight:        req.Weight,
		ChangeSummary: diff,
		ActorType:     &actorType,
		ActorID:       actorID,
	}

	if err := s.repo.CreateRelationshipVersion(ctx, tx2.Tx, existing, newVersion); err != nil {
		return nil, false, err
	}

	if err := tx2.Commit(); err != nil {
		return nil, false, apperror.ErrDatabase.WithInternal(err)
	}

	s.enqueueRelationshipEmbedding(ctx, newVersion.ID.String())

	newHead, _ := s.repo.GetRelationshipHead(ctx, s.repo.DB(), projectID, effectiveBranchID, relType, srcObj.CanonicalID, dstObj.CanonicalID)
	if newHead == nil {
		return newVersion.ToResponse(), false, nil
	}
	return newHead.ToResponse(), false, nil
}

// CreateRelationship creates a new relationship or returns existing if properties match.
func (s *Service) CreateRelationship(ctx context.Context, projectID uuid.UUID, req *CreateGraphRelationshipRequest, actorID *uuid.UUID) (*GraphRelationshipResponse, error) {
	resp, _, err := s.createRelationship(ctx, projectID, req, actorID)
	return resp, err
}

// UpsertRelationship provides idempotent create-or-skip semantics for relationships.
// Dedup key: (project_id, branch_id, type, src_id, dst_id).
// Returns (response, created=true) when a new relationship is inserted.
// Returns (response, created=false) when an existing relationship is returned or updated.
func (s *Service) UpsertRelationship(ctx context.Context, projectID uuid.UUID, req *CreateGraphRelationshipRequest, actorID *uuid.UUID) (*GraphRelationshipResponse, bool, error) {
	return s.createRelationship(ctx, projectID, req, actorID)
}

// maybeCreateInverse checks if the template pack declares an inverseType for the given
// relationship type, and if so, creates the inverse relationship (swapped src/dst) within
// the same transaction. Returns the inverse response (or nil) and the inverse relationship ID
// (empty string if none created). Errors are logged but do not fail the primary relationship creation.
func (s *Service) maybeCreateInverse(
	ctx context.Context,
	tx bun.Tx,
	projectID uuid.UUID,
	branchID *uuid.UUID,
	relType string,
	srcObj, dstObj *GraphObject,
	properties map[string]any,
	weight *float32,
	actorType string,
	actorID *uuid.UUID,
) (*GraphRelationshipResponse, string) {
	// The inverse map is keyed by canonical lower_snake_case type (see
	// inverseTypeProviderAdapter), so a caller-supplied "KNOWS" has to be
	// normalised before the lookup or the inverse is silently skipped (#176).
	relType = normalizeRelationType(relType)
	inverseType, ok := s.inverseTypeProvider.GetInverseType(ctx, projectID.String(), relType)
	if !ok || inverseType == "" {
		return nil, ""
	}
	inverseType = normalizeRelationType(inverseType)

	s.log.Debug("creating inverse relationship",
		slog.String("primary_type", relType),
		slog.String("inverse_type", inverseType),
		slog.String("src_id", dstObj.ID.String()),
		slog.String("dst_id", srcObj.ID.String()))

	// Guard: if the inverse type maps back to the original type, only create the inverse
	// from the lexicographically smaller type to prevent infinite loops.
	// e.g., PARENT_OF -> CHILD_OF -> PARENT_OF would be a loop.
	reverseInverse, revOk := s.inverseTypeProvider.GetInverseType(ctx, projectID.String(), inverseType)
	if revOk && reverseInverse == relType {
		// Both types point to each other. Only create inverse from the "first" type alphabetically.
		if relType > inverseType {
			s.log.Debug("skipping inverse creation: inverse type is primary side",
				slog.String("rel_type", relType),
				slog.String("inverse_type", inverseType))
			return nil, ""
		}
	}

	// Acquire advisory lock for the inverse relationship identity (swapped endpoints, using canonical IDs)
	if err := s.repo.AcquireRelationshipLock(ctx, tx, projectID, inverseType, dstObj.CanonicalID, srcObj.CanonicalID); err != nil {
		s.log.Warn("failed to acquire lock for inverse relationship, skipping",
			slog.String("inverse_type", inverseType),
			slog.String("error", err.Error()))
		return nil, ""
	}

	// Check if inverse already exists (using canonical IDs)
	existingInverse, err := s.repo.GetRelationshipHead(ctx, tx, projectID, branchID, inverseType, dstObj.CanonicalID, srcObj.CanonicalID)
	if err != nil {
		s.log.Warn("failed to check existing inverse relationship, skipping",
			slog.String("inverse_type", inverseType),
			slog.String("error", err.Error()))
		return nil, ""
	}

	if existingInverse != nil && existingInverse.DeletedAt == nil {
		// Inverse already exists and is not deleted — return it as-is (no new embedding needed)
		s.log.Debug("inverse relationship already exists",
			slog.String("inverse_id", existingInverse.ID.String()))
		return existingInverse.ToResponse(), ""
	}

	if existingInverse != nil && existingInverse.DeletedAt != nil {
		// Was deleted — restore it by creating a new version
		newVersion := &GraphRelationship{
			Properties: properties,
			Weight:     weight,
			DeletedAt:  nil,
			ActorType:  &actorType,
			ActorID:    actorID,
		}
		newVersion.ChangeSummary = computeChangeSummary(existingInverse.Properties, properties)

		if err := s.repo.CreateRelationshipVersion(ctx, tx, existingInverse, newVersion); err != nil {
			s.log.Warn("failed to restore inverse relationship, skipping",
				slog.String("inverse_type", inverseType),
				slog.String("error", err.Error()))
			return nil, ""
		}

		// Embedding will be enqueued async by caller after commit.
		return newVersion.ToResponse(), newVersion.ID.String()
	}

	// Create brand new inverse relationship (store canonical IDs).
	// Normalize inverseType to lower_snake_case — same contract as CreateRelationship.
	inverseRel := &GraphRelationship{
		ProjectID:  projectID,
		BranchID:   branchID,
		Type:       normalizeRelationType(inverseType),
		SrcID:      dstObj.CanonicalID, // swapped
		DstID:      srcObj.CanonicalID, // swapped
		Properties: properties,
		Weight:     weight,
		Namespace:  dstObj.Namespace,
		ActorType:  &actorType,
		ActorID:    actorID,
	}
	inverseRel.ChangeSummary = computeChangeSummary(nil, properties)

	if _, err := s.repo.CreateRelationship(ctx, tx, inverseRel); err != nil {
		s.log.Warn("failed to create inverse relationship, skipping",
			slog.String("inverse_type", inverseType),
			slog.String("error", err.Error()))
		return nil, ""
	}

	s.log.Info("auto-created inverse relationship",
		slog.String("primary_type", relType),
		slog.String("inverse_type", inverseType),
		slog.String("inverse_id", inverseRel.ID.String()))

	// Embedding will be enqueued async by caller after commit.
	return inverseRel.ToResponse(), inverseRel.ID.String()
}

// relationshipSchemaForEdge resolves the property schema that applies to an
// existing relationship from the project's registry, using the edge's own
// (name, source type, target type) identity — the same lookup the create path
// performs. The endpoint types come from the live source/destination objects.
//
// A project may declare `owns` Person→Vehicle (share_percent) in one pack and
// `owns` Person→Account (holder_role) in another, so a patch must validate
// against the schema for its endpoints rather than the name-wide default,
// which is merely the newest install's first declaration for the name (#361,
// follow-up to #322/#357).
//
// A dangling edge (an endpoint that no longer resolves) falls back to the
// name-wide default instead of failing the patch, which is the pre-#361
// behaviour.
func (s *Service) relationshipSchemaForEdge(ctx context.Context, projectID uuid.UUID, rel *GraphRelationship, schemas *ExtractionSchemas) (agents.RelationshipSchema, bool) {
	if schemas == nil || schemas.RelationshipSchemas == nil {
		return agents.RelationshipSchema{}, false
	}

	srcType, dstType := "", ""
	if src, err := s.repo.GetObjectIdentity(ctx, projectID, rel.SrcID); err != nil {
		s.log.Warn("failed to resolve relationship source for patch validation, using the name-wide schema default",
			slog.String("relationship_id", rel.ID.String()),
			slog.String("project_id", projectID.String()),
			slog.String("error", err.Error()))
	} else {
		srcType = src.Type
	}
	if dst, err := s.repo.GetObjectIdentity(ctx, projectID, rel.DstID); err != nil {
		s.log.Warn("failed to resolve relationship destination for patch validation, using the name-wide schema default",
			slog.String("relationship_id", rel.ID.String()),
			slog.String("project_id", projectID.String()),
			slog.String("error", err.Error()))
	} else {
		dstType = dst.Type
	}

	return relationshipSchemaFor(schemas.RelationshipSchemas, rel.Type, srcType, dstType)
}

// PatchRelationship updates a relationship by creating a new version.
func (s *Service) PatchRelationship(ctx context.Context, projectID, id uuid.UUID, req *PatchGraphRelationshipRequest, actorID *uuid.UUID) (*GraphRelationshipResponse, error) {
	actorType, actorID := actorFromContext(ctx, actorID)

	current, err := s.repo.GetRelationshipByID(ctx, projectID, id)
	if err != nil {
		return nil, err
	}

	if current.DeletedAt != nil {
		return nil, apperror.ErrBadRequest.WithMessage("cannot patch deleted relationship")
	}

	// Merge properties
	newProps := make(map[string]any)
	for k, v := range current.Properties {
		newProps[k] = v
	}
	for k, v := range req.Properties {
		if v == nil {
			delete(newProps, k)
		} else {
			newProps[k] = v
		}
	}

	// Check for actual changes
	diff := computeChangeSummary(current.Properties, newProps)
	if diff == nil && (req.Weight == nil || (current.Weight != nil && *req.Weight == *current.Weight)) {
		return nil, apperror.ErrBadRequest.WithMessage("no_effective_change")
	}

	// Fetch schemas BEFORE transaction to avoid deadlock
	var schemas *ExtractionSchemas
	var schemaErr error
	if s.schemaProvider != nil {
		schemas, schemaErr = s.schemaProvider.GetProjectSchemas(ctx, projectID.String())
		if schemaErr != nil {
			s.log.Warn("failed to load schemas for relationship patch validation, skipping",
				slog.String("project_id", projectID.String()),
				slog.String("error", schemaErr.Error()))
		}
	}

	tx, err := s.repo.BeginTx(ctx)
	if err != nil {
		return nil, apperror.ErrDatabase.WithInternal(err)
	}
	defer s.rollbackTx(tx)

	// Acquire lock
	if err := s.repo.AcquireRelationshipLock(ctx, tx.Tx, current.ProjectID, current.Type, current.SrcID, current.DstID); err != nil {
		return nil, err
	}

	// Re-fetch HEAD after lock
	head, err := s.repo.GetRelationshipHeadByCanonicalID(ctx, projectID, current.CanonicalID, nil)
	if err != nil {
		return nil, err
	}

	// Ensure we're patching the HEAD version
	if head.ID != current.ID {
		return nil, apperror.ErrBadRequest.WithMessage("cannot_patch_non_head_version")
	}

	// Validate patch delta properties against the schema for the edge's own
	// endpoints (soft-fail on schema load error). Required fields are enforced
	// against the merged result (existing properties + patch delta), so a patch
	// can neither clear nor omit a required property.
	if relSchema, ok := s.relationshipSchemaForEdge(ctx, projectID, current, schemas); ok && (len(relSchema.Properties) > 0 || len(relSchema.Required) > 0) {
		objSchema := agents.ObjectSchema{
			Properties: relSchema.Properties,
			Required:   relSchema.Required,
		}
		patchDelta := make(map[string]any)
		for k, v := range req.Properties {
			if v != nil {
				patchDelta[k] = v
			}
		}
		if validatedDelta, err := validateRelationshipPatchProperties(patchDelta, newProps, objSchema); err != nil {
			return nil, apperror.ErrBadRequest.WithMessage("property validation failed: " + err.Error())
		} else {
			for k, v := range validatedDelta {
				newProps[k] = v
			}
			// Converge inherited legacy date values as well as the delta (#402).
			newProps = normaliseDateProperties(newProps, objSchema)
		}
	}

	newVersion := &GraphRelationship{
		Label:         req.Label,
		Properties:    newProps,
		Weight:        req.Weight,
		ChangeSummary: diff,
		ActorType:     &actorType,
		ActorID:       actorID,
	}
	if newVersion.Weight == nil {
		newVersion.Weight = current.Weight
	}

	if err := s.repo.CreateRelationshipVersion(ctx, tx.Tx, current, newVersion); err != nil {
		return nil, err
	}

	// Determine whether the triplet text will change.
	// buildTripletText uses label as the predicate, so a label change produces a
	// different embedding. In that case we enqueue a fresh embedding job.
	// If label is unchanged, copy the previous embedding to avoid an unnecessary API call.
	labelChanged := (req.Label == nil) != (current.Label == nil) ||
		(req.Label != nil && current.Label != nil && *req.Label != *current.Label)

	if !labelChanged {
		// Copy embedding from previous version — triplet text is identical.
		// If the previous version had no embedding, the sweep worker will generate one.
		_, _ = tx.Tx.NewRaw(`UPDATE kb.graph_relationships
			SET embedding = prev.embedding, embedding_updated_at = prev.embedding_updated_at
			FROM kb.graph_relationships prev
			WHERE kb.graph_relationships.id = ? AND prev.id = ?
			  AND prev.embedding IS NOT NULL`,
			newVersion.ID, current.ID).Exec(ctx)
	}

	if err := tx.Commit(); err != nil {
		return nil, apperror.ErrDatabase.WithInternal(err)
	}

	// If the label changed the triplet text changed — enqueue a fresh embedding.
	if labelChanged {
		s.enqueueRelationshipEmbedding(ctx, newVersion.ID.String())
	}

	// Return the new version
	newHead, _ := s.repo.GetRelationshipHeadByCanonicalID(ctx, projectID, current.CanonicalID, nil)
	return newHead.ToResponse(), nil
}

// DeleteRelationship soft-deletes a relationship.
func (s *Service) DeleteRelationship(ctx context.Context, projectID, id uuid.UUID, branchID *uuid.UUID, reason *string, actorID *uuid.UUID) (*GraphRelationshipResponse, error) {
	actorType, actorID := actorFromContext(ctx, actorID)

	current, err := s.repo.GetRelationshipByID(ctx, projectID, id)
	if err != nil {
		return nil, err
	}

	tx, err := s.repo.BeginTx(ctx)
	if err != nil {
		return nil, apperror.ErrDatabase.WithInternal(err)
	}
	defer s.rollbackTx(tx)

	// Acquire lock
	if err := s.repo.AcquireRelationshipLock(ctx, tx.Tx, current.ProjectID, current.Type, current.SrcID, current.DstID); err != nil {
		return nil, err
	}

	// Get HEAD version — scoped to the requested branch when provided.
	head, err := s.repo.GetRelationshipHead(ctx, tx.Tx, projectID, branchID, current.Type, current.SrcID, current.DstID)
	if err != nil {
		return nil, err
	}
	if head == nil {
		return nil, apperror.ErrNotFound
	}

	if head.DeletedAt != nil {
		return nil, apperror.ErrBadRequest.WithMessage("already_deleted")
	}

	if err := s.repo.SoftDeleteRelationship(ctx, tx.Tx, head, actorType, actorID, reason); err != nil {
		return nil, err
	}

	if err := tx.Commit(); err != nil {
		return nil, apperror.ErrDatabase.WithInternal(err)
	}

	// Return the tombstone
	tombstone, _ := s.repo.GetRelationshipHead(ctx, s.repo.DB(), projectID, branchID, head.Type, head.SrcID, head.DstID)
	resp := head.ToResponse()
	if tombstone != nil {
		resp = tombstone.ToResponse()
	}
	s.normaliseRelationshipResponseDates(ctx, projectID, []*GraphRelationshipResponse{resp}, nil)
	return resp, nil
}

// RestoreRelationship restores a soft-deleted relationship.
func (s *Service) RestoreRelationship(ctx context.Context, projectID, id uuid.UUID, actorID *uuid.UUID) (*GraphRelationshipResponse, error) {
	actorType, actorID := actorFromContext(ctx, actorID)

	current, err := s.repo.GetRelationshipByID(ctx, projectID, id)
	if err != nil {
		return nil, err
	}

	tx, err := s.repo.BeginTx(ctx)
	if err != nil {
		return nil, apperror.ErrDatabase.WithInternal(err)
	}
	defer s.rollbackTx(tx)

	// Acquire lock
	if err := s.repo.AcquireRelationshipLock(ctx, tx.Tx, current.ProjectID, current.Type, current.SrcID, current.DstID); err != nil {
		return nil, err
	}

	// Get HEAD version
	head, err := s.repo.GetRelationshipHeadByCanonicalID(ctx, projectID, current.CanonicalID, nil)
	if err != nil {
		return nil, err
	}

	if head.DeletedAt == nil {
		return nil, apperror.ErrBadRequest.WithMessage("relationship_not_deleted")
	}

	if err := s.repo.RestoreRelationship(ctx, tx.Tx, head, actorType, actorID); err != nil {
		return nil, err
	}

	if err := tx.Commit(); err != nil {
		return nil, apperror.ErrDatabase.WithInternal(err)
	}

	// Return the restored version
	restored, err := s.repo.GetRelationshipHeadByCanonicalID(ctx, projectID, current.CanonicalID, nil)
	if err != nil {
		return nil, err
	}

	// Enqueue embedding — the restored version has a new physical row with NULL embedding.
	if restored != nil {
		s.enqueueRelationshipEmbedding(ctx, restored.ID.String())
	}
	if restored == nil {
		return nil, apperror.ErrNotFound
	}

	resp := restored.ToResponse()
	s.normaliseRelationshipResponseDates(ctx, projectID, []*GraphRelationshipResponse{resp}, nil)
	return resp, nil
}

// GetRelationshipHistory returns version history for a relationship.
func (s *Service) GetRelationshipHistory(ctx context.Context, projectID, id uuid.UUID) ([]*GraphRelationshipResponse, error) {
	// First get the relationship to find its canonical ID
	rel, err := s.repo.GetRelationshipByID(ctx, projectID, id)
	if err != nil {
		return nil, err
	}

	versions, err := s.repo.GetRelationshipHistory(ctx, projectID, rel.CanonicalID)
	if err != nil {
		return nil, err
	}

	data := make([]*GraphRelationshipResponse, len(versions))
	for i, v := range versions {
		data[i] = v.ToResponse()
	}
	s.normaliseRelationshipResponseDates(ctx, projectID, data, nil)

	// Each relationship version reports its own contributors, in one query.
	if err := s.fillRelationshipContributions(ctx, projectID, data); err != nil {
		return nil, err
	}

	return data, nil
}

// branchIDsEqual compares two optional branch IDs.
func branchIDsEqual(a, b *uuid.UUID) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

// =============================================================================
// Search Operations
// =============================================================================

// FTSSearch performs full-text search on graph objects.
func (s *Service) FTSSearch(ctx context.Context, projectID uuid.UUID, req *FTSSearchRequest) (*SearchResponse, error) {
	limit := req.Limit
	if limit <= 0 {
		limit = 20
	}
	if limit > 200 {
		limit = 200
	}

	params := FTSSearchParams{
		ProjectID:      projectID,
		Query:          req.Query,
		BranchID:       req.BranchID,
		Types:          req.Types,
		Labels:         req.Labels,
		Status:         req.Status,
		IncludeDeleted: req.IncludeDeleted,
		Limit:          limit + 1, // Fetch one extra to determine hasMore
		Offset:         req.Offset,
	}

	results, fellBack, err := s.repo.FTSSearchWithFallback(ctx, params)
	if err != nil {
		return nil, err
	}

	// Exclude operational object types from default search (P4.2).
	if excluded := s.excludedSearchTypes(ctx, projectID); len(excluded) > 0 {
		filtered := results[:0]
		for _, r := range results {
			if excluded[r.Object.Type] {
				continue
			}
			filtered = append(filtered, r)
		}
		results = filtered
	}

	// Truncate the "limit+1" extra row exactly as before, so page 1's documents
	// are unchanged. The Relax/Disjoin fallback is deliberately first-page-only
	// (see Repository.FTSSearchWithFallback), so when it produced the result set
	// the extra row is a disjoined-match overhang, not a real second page:
	// HasMore must be false in that case or the caller is shown a dead next page.
	exceeded := len(results) > limit
	if exceeded {
		results = results[:limit]
	}
	hasMore := exceeded && !fellBack

	data := make([]*SearchResultItem, len(results))
	objectIDs := make([]uuid.UUID, 0, len(results))

	for i, r := range results {
		obj := r.Object.ToResponse()
		obj.Properties = s.NormaliseDatePropertyValues(ctx, projectID, obj.Type, obj.Properties)
		data[i] = &SearchResultItem{
			Object:       obj,
			Score:        r.Rank,
			LexicalScore: &r.Rank,
		}
		objectIDs = append(objectIDs, r.Object.ID)
	}

	// Search rows are object version rows too: report their sources from the
	// same one-query page fill the list uses.
	if err := s.fillSearchResultContributions(ctx, projectID, data); err != nil {
		return nil, err
	}

	if len(objectIDs) > 0 {
		s.recordAccessTimestamps(objectIDs)
	}

	return &SearchResponse{
		Data:    data,
		Total:   len(data),
		HasMore: hasMore,
		Offset:  req.Offset,
	}, nil
}

// VectorSearch performs vector similarity search on graph objects.
func (s *Service) VectorSearch(ctx context.Context, projectID uuid.UUID, req *VectorSearchRequest) (*SearchResponse, error) {
	limit := req.Limit
	if limit <= 0 {
		limit = 20
	}
	if limit > 200 {
		limit = 200
	}

	// Relevance floor: when the caller did not set an explicit max distance,
	// apply the similarity floor so a weak semantic match is not surfaced (#244).
	maxDistance := resolveMaxDistance(req.MaxDistance, s.minVectorSimilarity)

	params := VectorSearchParams{
		ProjectID:      projectID,
		Vector:         req.Vector,
		BranchID:       req.BranchID,
		Types:          req.Types,
		Labels:         req.Labels,
		Status:         req.Status,
		IncludeDeleted: req.IncludeDeleted,
		MaxDistance:    maxDistance,
		Limit:          limit + 1, // Fetch one extra to determine hasMore
		Offset:         req.Offset,
	}

	results, err := s.repo.VectorSearch(ctx, params)
	if err != nil {
		return nil, err
	}

	// Exclude operational object types from default search (P4.2).
	if excluded := s.excludedSearchTypes(ctx, projectID); len(excluded) > 0 {
		filtered := results[:0]
		for _, r := range results {
			if excluded[r.Object.Type] {
				continue
			}
			filtered = append(filtered, r)
		}
		results = filtered
	}

	hasMore := len(results) > limit
	if hasMore {
		results = results[:limit]
	}

	data := make([]*SearchResultItem, len(results))
	objectIDs := make([]uuid.UUID, 0, len(results))

	for i, r := range results {
		similarity := 1.0 - r.Distance
		obj := r.Object.ToResponse()
		obj.Properties = s.NormaliseDatePropertyValues(ctx, projectID, obj.Type, obj.Properties)
		data[i] = &SearchResultItem{
			Object:      obj,
			Score:       similarity,
			VectorScore: &similarity,
			VectorDist:  &r.Distance,
		}
		objectIDs = append(objectIDs, r.Object.ID)
	}

	// Search rows are object version rows too: report their sources from the
	// same one-query page fill the list uses.
	if err := s.fillSearchResultContributions(ctx, projectID, data); err != nil {
		return nil, err
	}

	if len(objectIDs) > 0 {
		s.recordAccessTimestamps(objectIDs)
	}

	return &SearchResponse{
		Data:    data,
		Total:   len(data),
		HasMore: hasMore,
		Offset:  req.Offset,
	}, nil
}

// VectorSearchByText embeds a text query and runs vector similarity search over
// graph objects. Reuses VectorSearch so it inherits the same type/status/label/
// branch filters and returns Score = 1.0 - Distance per result.
func (s *Service) VectorSearchByText(ctx context.Context, projectID uuid.UUID, text string, req *VectorSearchRequest) (*SearchResponse, error) {
	if s.embeddings == nil {
		return &SearchResponse{Data: []*SearchResultItem{}, Total: 0, Offset: req.Offset}, nil
	}
	vec, err := s.embeddings.EmbedQuery(ctx, text)
	if err != nil {
		// No usable embedding configuration is a project setup problem, not a
		// search failure: degrade to an empty result set the way hybrid search
		// degrades to lexical-only, so callers that treat this as advisory (the
		// MCP similarity check) do not log a failure per operation.
		if embeddings.IsNotConfigured(err) {
			return &SearchResponse{Data: []*SearchResultItem{}, Total: 0, Offset: req.Offset}, nil
		}
		return nil, fmt.Errorf("embed query text: %w", err)
	}
	if len(vec) == 0 {
		return &SearchResponse{Data: []*SearchResultItem{}, Total: 0, Offset: req.Offset}, nil
	}
	req.Vector = vec
	return s.VectorSearch(ctx, projectID, req)
}

// HybridSearchOptions contains options for hybrid search.
type HybridSearchOptions struct {
	Debug bool // Include timing and statistics in response
}

// shouldAutoEmbedQuery reports whether HybridSearch must generate its own query
// embedding. It is false when the caller explicitly disabled auto-embedding
// (DisableAutoEmbed — unified search has already run its own bounded embedding
// attempts), when there is no query text, when a vector was supplied, or when
// the vector channel is disabled (vectorWeight == 0). The embedding-service
// availability check stays at the call site.
func shouldAutoEmbedQuery(req *HybridSearchRequest, hasVector bool, vectorWeight float32) bool {
	return !req.DisableAutoEmbed && req.Query != "" && !hasVector && vectorWeight > 0
}

// HybridSearch performs combined lexical and vector search with score fusion.
func (s *Service) HybridSearch(ctx context.Context, projectID uuid.UUID, req *HybridSearchRequest, opts *HybridSearchOptions) (*SearchResponse, error) {
	// Start total timing
	totalStart := time.Now()

	// Initialize debug tracking
	var lexicalMs, vectorMs, fusionMs float64
	debug := opts != nil && opts.Debug

	limit := req.Limit
	if limit <= 0 {
		limit = 20
	}
	if limit > 200 {
		limit = 200
	}

	// Default weights
	lexicalWeight := float32(0.5)
	vectorWeight := float32(0.5)
	if req.LexicalWeight != nil {
		lexicalWeight = *req.LexicalWeight
	}
	if req.VectorWeight != nil {
		vectorWeight = *req.VectorWeight
	}

	// Boost parameters — default RecencyHalfLife to 168h (7 days) when RecencyBoost > 0
	var recencyBoost, accessBoost, recencyHalfLife float32
	if req.RecencyBoost != nil {
		recencyBoost = *req.RecencyBoost
	}
	if req.AccessBoost != nil {
		accessBoost = *req.AccessBoost
	}
	if recencyBoost > 0 {
		if req.RecencyHalfLife != nil {
			recencyHalfLife = *req.RecencyHalfLife
		} else {
			recencyHalfLife = 168.0
		}
	}

	// Normalize weights
	totalWeight := lexicalWeight + vectorWeight
	if totalWeight > 0 {
		lexicalWeight /= totalWeight
		vectorWeight /= totalWeight
	}

	// Determine search strategies based on available inputs
	hasQuery := req.Query != ""
	hasVector := len(req.Vector) > 0

	// Auto-embed query when no vector is provided — mirrors unified search behavior
	// Skip when vectorWeight is 0 (lexical-only mode) to avoid unnecessary embedding calls,
	// and when the caller explicitly opted out (DisableAutoEmbed) because it already ran its
	// own bounded embedding attempts.
	if shouldAutoEmbedQuery(req, hasVector, vectorWeight) && s.embeddings != nil {
		vec, err := s.embeddings.EmbedQuery(ctx, req.Query)
		if err != nil {
			s.log.Warn("HybridSearch: failed to auto-embed query, continuing with lexical-only", logger.Error(err))
		} else if len(vec) > 0 {
			req.Vector = vec
			hasVector = true
		} else {
			s.log.Warn("HybridSearch: auto-embed returned empty vector, continuing with lexical-only")
		}
	}

	if !hasQuery && !hasVector {
		return &SearchResponse{
			Data:    []*SearchResultItem{},
			Total:   0,
			HasMore: false,
		}, nil
	}

	// Maps to collect results from both searches
	lexicalResults := make(map[uuid.UUID]*FTSSearchResult)
	vectorResults := make(map[uuid.UUID]*VectorSearchResult)

	// Run searches based on available inputs
	fetchLimit := limit * 3 // Fetch more for fusion

	if hasQuery {
		lexicalStart := time.Now()
		ftsParams := FTSSearchParams{
			ProjectID:      projectID,
			Query:          req.Query,
			BranchID:       req.BranchID,
			Types:          req.Types,
			Labels:         req.Labels,
			Namespace:      req.Namespace,
			Status:         req.Status,
			IncludeDeleted: req.IncludeDeleted,
			Limit:          fetchLimit,
		}
		ftsResults, err := s.repo.FTSSearch(ctx, ftsParams)
		lexicalMs = float64(time.Since(lexicalStart).Microseconds()) / 1000.0
		if err != nil {
			return nil, err
		}
		for _, r := range ftsResults {
			lexicalResults[r.Object.ID] = r
		}
	}

	if hasVector && vectorWeight > 0 {
		vectorStart := time.Now()
		vecParams := VectorSearchParams{
			ProjectID:      projectID,
			Vector:         req.Vector,
			BranchID:       req.BranchID,
			Types:          req.Types,
			Labels:         req.Labels,
			Namespace:      req.Namespace,
			Status:         req.Status,
			IncludeDeleted: req.IncludeDeleted,
			Limit:          fetchLimit,
		}
		vecResults, err := s.repo.VectorSearch(ctx, vecParams)
		vectorMs = float64(time.Since(vectorStart).Microseconds()) / 1000.0
		if err != nil {
			return nil, err
		}
		for _, r := range vecResults {
			// Relevance floor on the semantic leg (#244).
			if !aboveSimilarityFloor(r.Distance, s.minVectorSimilarity) {
				continue
			}
			vectorResults[r.Object.ID] = r
		}
	}

	// Collect all unique IDs
	allIDs := make(map[uuid.UUID]bool)
	for id := range lexicalResults {
		allIDs[id] = true
	}
	for id := range vectorResults {
		allIDs[id] = true
	}

	if len(allIDs) == 0 {
		totalMs := float64(time.Since(totalStart).Microseconds()) / 1000.0
		resp := &SearchResponse{
			Data:    []*SearchResultItem{},
			Total:   0,
			HasMore: false,
			Meta:    &SearchResponseMeta{ElapsedMs: totalMs},
		}
		if debug {
			resp.Meta.Timing = &SearchTimingDebug{
				LexicalMs: lexicalMs,
				VectorMs:  vectorMs,
				FusionMs:  0,
				TotalMs:   totalMs,
			}
			resp.Meta.ChannelStats = &SearchChannelStats{
				Lexical: &ChannelStat{Count: 0},
				Vector:  &ChannelStat{Count: 0},
			}
		}
		return resp, nil
	}

	// Start fusion timing
	fusionStart := time.Now()

	// Calculate score statistics for normalization
	var lexicalScores, vectorScores []float32
	for id := range allIDs {
		if lr, ok := lexicalResults[id]; ok {
			lexicalScores = append(lexicalScores, lr.Rank)
		}
		if vr, ok := vectorResults[id]; ok {
			// Convert distance to similarity for scoring
			similarity := 1.0 - vr.Distance
			vectorScores = append(vectorScores, similarity)
		}
	}

	lexicalMean, lexicalStd := mathutil.CalcMeanStd(lexicalScores)
	vectorMean, vectorStd := mathutil.CalcMeanStd(vectorScores)

	// Don't penalise the surviving channel when the other returned no scores.
	lexicalWeight, vectorWeight = mathutil.EffectiveFusionWeights(lexicalWeight, vectorWeight, len(lexicalScores) > 0, len(vectorScores) > 0)

	// Fuse scores
	type fusedResult struct {
		id           uuid.UUID
		object       *GraphObject
		fusedScore   float32
		lexicalScore *float32
		vectorScore  *float32
		vectorDist   *float32
	}

	var fusedResults []fusedResult
	for id := range allIDs {
		var normLexical, normVector float32
		var lexScore, vecScore *float32
		var vecDist *float32
		var obj *GraphObject

		if lr, ok := lexicalResults[id]; ok {
			normalized := zScoreNormalize(lr.Rank, lexicalMean, lexicalStd)
			normLexical = mathutil.Sigmoid(normalized)
			score := lr.Rank
			lexScore = &score
			obj = lr.Object
		}

		if vr, ok := vectorResults[id]; ok {
			similarity := float32(1.0) - vr.Distance
			normalized := zScoreNormalize(similarity, vectorMean, vectorStd)
			normVector = mathutil.Sigmoid(normalized)
			vecScore = &similarity
			dist := vr.Distance
			vecDist = &dist
			if obj == nil {
				obj = vr.Object
			}
		}

		// Weighted combination
		fusedScore := lexicalWeight*normLexical + vectorWeight*normVector

		// Apply recency boost if requested
		if recencyBoost > 0 && obj != nil {
			hoursOld := float32(time.Since(obj.CreatedAt).Hours())
			recencyScore := float32(1.0 / (1.0 + math.Exp(float64((hoursOld-recencyHalfLife)/(recencyHalfLife/4.0)))))
			fusedScore += recencyBoost * recencyScore
		}

		// Apply access boost if requested
		if accessBoost > 0 && obj != nil && obj.LastAccessedAt != nil {
			daysSinceAccess := float32(time.Since(*obj.LastAccessedAt).Hours() / 24)
			accessScore := float32(math.Max(0, float64(1.0-daysSinceAccess/365.0)))
			fusedScore += accessBoost * accessScore
		}

		fusedResults = append(fusedResults, fusedResult{
			id:           id,
			object:       obj,
			fusedScore:   fusedScore,
			lexicalScore: lexScore,
			vectorScore:  vecScore,
			vectorDist:   vecDist,
		})
	}

	// Sort: an object that matched the query lexically (contains the term)
	// outranks one the vector leg matched on similarity alone, then by fused
	// score descending. This keeps an object that actually contains the query
	// term above one it merely resembles (#244). Equal scores break by ascending
	// id so the order is total and reproducible regardless of upstream map
	// iteration order.
	sort.Slice(fusedResults, func(i, j int) bool {
		return fusedLess(
			fusedResults[i].lexicalScore != nil,
			fusedResults[j].lexicalScore != nil,
			fusedResults[i].fusedScore,
			fusedResults[j].fusedScore,
			fusedResults[i].id,
			fusedResults[j].id,
		)
	})

	// Exclude operational object types from default search (P4.2).
	if excluded := s.excludedSearchTypes(ctx, projectID); len(excluded) > 0 {
		filtered := fusedResults[:0]
		for _, fr := range fusedResults {
			if fr.object != nil && excluded[fr.object.Type] {
				continue
			}
			filtered = append(filtered, fr)
		}
		fusedResults = filtered
	}

	// Apply offset and limit
	offset := req.Offset
	if offset > len(fusedResults) {
		offset = len(fusedResults)
	}
	fusedResults = fusedResults[offset:]

	hasMore := len(fusedResults) > limit
	if hasMore {
		fusedResults = fusedResults[:limit]
	}

	fusionMs = float64(time.Since(fusionStart).Microseconds()) / 1000.0

	// Build response
	data := make([]*SearchResultItem, len(fusedResults))
	for i, fr := range fusedResults {
		obj := fr.object.ToResponse()
		obj.Properties = s.NormaliseDatePropertyValues(ctx, projectID, obj.Type, obj.Properties)
		data[i] = &SearchResultItem{
			Object:       obj,
			Score:        fr.fusedScore,
			LexicalScore: fr.lexicalScore,
			VectorScore:  fr.vectorScore,
			VectorDist:   fr.vectorDist,
		}
	}

	// Search rows are object version rows too: report their sources from the
	// same one-query page fill the list uses.
	if err := s.fillSearchResultContributions(ctx, projectID, data); err != nil {
		return nil, err
	}

	totalMs := float64(time.Since(totalStart).Microseconds()) / 1000.0
	resp := &SearchResponse{
		Data:    data,
		Total:   len(data),
		HasMore: hasMore,
		Offset:  req.Offset,
		Meta:    &SearchResponseMeta{ElapsedMs: totalMs},
	}

	// Add debug info if requested
	if debug {
		resp.Meta.Timing = &SearchTimingDebug{
			EmbeddingMs: 0, // No embedding generation in this endpoint (vector is passed in)
			LexicalMs:   lexicalMs,
			VectorMs:    vectorMs,
			FusionMs:    fusionMs,
			TotalMs:     totalMs,
		}
		resp.Meta.ChannelStats = &SearchChannelStats{
			Lexical: &ChannelStat{
				Mean:  float64(lexicalMean),
				Std:   float64(lexicalStd),
				Count: len(lexicalScores),
			},
			Vector: &ChannelStat{
				Mean:  float64(vectorMean),
				Std:   float64(vectorStd),
				Count: len(vectorScores),
			},
		}
	}

	return resp, nil
}

// zScoreNormalize applies z-score normalization.
func zScoreNormalize(score, mean, std float32) float32 {
	return (score - mean) / std
}

// GetTags returns all distinct tags (labels) used by objects in a project.
func (s *Service) GetTags(ctx context.Context, projectID uuid.UUID, params *GetDistinctTagsParams) ([]string, error) {
	return s.repo.GetDistinctTags(ctx, projectID, params)
}

// BulkUpdateStatus updates the status of multiple objects.
func (s *Service) BulkUpdateStatus(ctx context.Context, projectID uuid.UUID, req *BulkUpdateStatusRequest, actorID *uuid.UUID) (*BulkUpdateStatusResponse, error) {
	actorType, actorID := actorFromContext(ctx, actorID)

	results := make([]BulkUpdateStatusResult, len(req.IDs))

	// Parse UUIDs and track the request index of each valid id so per-object
	// results (especially board-enabled versioned transitions) map back correctly.
	validIDs := make([]uuid.UUID, 0, len(req.IDs))
	indexByID := make(map[uuid.UUID]int, len(req.IDs))
	for i, idStr := range req.IDs {
		id, err := uuid.Parse(idStr)
		if err != nil {
			errMsg := "invalid UUID"
			results[i] = BulkUpdateStatusResult{
				ID:      idStr,
				Success: false,
				Error:   &errMsg,
			}
		} else {
			validIDs = append(validIDs, id)
			indexByID[id] = i
			results[i] = BulkUpdateStatusResult{
				ID:      idStr,
				Success: true,
			}
		}
	}

	if len(validIDs) == 0 {
		return &BulkUpdateStatusResponse{
			Success: 0,
			Failed:  len(req.IDs),
			Results: results,
		}, nil
	}

	// Reject agent-originated bulk status writes on board-enabled objects: work
	// status is owned by the single-status writer only. Also validate the target
	// status against each board-enabled type's declared allowed set (P4.1), and
	// route board-enabled objects through the versioned transition path so the
	// status column and properties["status"] never diverge.
	refs, err := s.repo.listHeadObjectRefsByIDs(ctx, projectID, validIDs)
	if err != nil {
		return nil, err
	}
	refIndex := func(r objectHeadRef) int {
		if i, ok := indexByID[r.ID]; ok {
			return i
		}
		if i, ok := indexByID[r.CanonicalID]; ok {
			return i
		}
		return -1
	}
	// Bulk status writes are work-state writes: status is platform-owned, so the
	// source write policy does not apply, even to an exclusive source's objects
	// (#1701). The batch path below only moves the status column and its
	// properties mirror.
	boardObjects := make([]objectHeadRef, 0, len(refs))
	nonBoardIDs := make([]uuid.UUID, 0, len(refs))
	anyBoardEnabled := false
	for _, r := range refs {
		cfg, err := s.objectTypeWorkConfig(ctx, projectID, r.Type)
		if err != nil {
			return nil, apperror.ErrInternal.WithMessage("failed to load schemas")
		}
		if !isBoardEnabledConfig(cfg) {
			// An unresolved type (nil config, e.g. no schema provider) keeps
			// the previous fail-open behaviour.
			if cfg == nil {
				nonBoardIDs = append(nonBoardIDs, r.CanonicalID)
				continue
			}
			// A resolved type with no declared workflow has no work-status
			// vocabulary to write; reject that object instead of stamping an
			// arbitrary column value (#2242). A non-board type that declares
			// allowed statuses is validated against that set.
			if len(cfg.AllowedStatuses) == 0 {
				if idx := refIndex(r); idx >= 0 {
					errMsg := "type " + r.Type + " declares no workflow statuses; status cannot be set"
					results[idx].Success = false
					results[idx].Error = &errMsg
				}
				continue
			}
			if !slices.Contains(cfg.AllowedStatuses, req.Status) {
				if idx := refIndex(r); idx >= 0 {
					errMsg := workStatusNotAllowed(req.Status).Error()
					results[idx].Success = false
					results[idx].Error = &errMsg
				}
				continue
			}
			nonBoardIDs = append(nonBoardIDs, r.CanonicalID)
			continue
		}
		anyBoardEnabled = true
		if err := validateTypeStatus(cfg, &req.Status, nil); err != nil {
			return nil, err
		}
		boardObjects = append(boardObjects, r)
	}
	if actorType == ActorAgent && anyBoardEnabled {
		return nil, workStatusWriteForbidden()
	}

	// Non-board objects use the in-place bulk update (they have no single-status
	// writer invariant). Board-enabled objects transition through the versioned
	// single-status path so status and properties["status"] stay consistent.
	successCount := 0
	if len(nonBoardIDs) > 0 {
		updated, err := s.repo.BulkUpdateStatus(ctx, projectID, nonBoardIDs, req.Status, actorType, actorID)
		if err != nil {
			return nil, err
		}
		successCount += updated
	}
	for _, r := range boardObjects {
		idx := refIndex(r)
		transitioned, err := s.TransitionWorkObject(ctx, projectID.String(), r.CanonicalID.String(), WorkObjectTransition{
			ToStatus: req.Status,
		})
		if err != nil {
			if idx >= 0 {
				errMsg := err.Error()
				results[idx].Success = false
				results[idx].Error = &errMsg
			}
			continue
		}
		if !transitioned {
			if idx >= 0 {
				errMsg := "object not found or missing key"
				results[idx].Success = false
				results[idx].Error = &errMsg
			}
			continue
		}
		successCount++
	}

	failedCount := len(req.IDs) - successCount

	return &BulkUpdateStatusResponse{
		Success: successCount,
		Failed:  failedCount,
		Results: results,
	}, nil
}

// BulkCreateObjects creates multiple objects in a single batch.
// Each object is created independently and concurrently — failures do not roll back other successes.
func (s *Service) BulkCreateObjects(ctx context.Context, projectID uuid.UUID, req *BulkCreateObjectsRequest, actorID *uuid.UUID) (*BulkCreateObjectsResponse, error) {
	_, actorID = actorFromContext(ctx, actorID)

	results := make([]BulkCreateObjectResult, len(req.Items))

	workerCtx := s.repo.BulkContext(context.WithoutCancel(ctx))

	// Pre-warm schema cache for this project to avoid lock contention
	if s.schemaProvider != nil {
		_, _ = s.schemaProvider.GetProjectSchemas(workerCtx, projectID.String())
	}

	runBulkItems(len(req.Items), s.repo.BulkConcurrency(), func(i int) {
		item := req.Items[i]
		resp, err := s.Create(workerCtx, projectID, &item, actorID)
		if err != nil {
			errMsg := err.Error()
			results[i] = BulkCreateObjectResult{Index: i, Success: false, Error: &errMsg}
		} else {
			results[i] = BulkCreateObjectResult{Index: i, Success: true, Object: resp}
		}
	})

	successCount, failedCount := 0, 0
	for _, r := range results {
		if r.Success {
			successCount++
		} else {
			failedCount++
		}
	}

	return &BulkCreateObjectsResponse{
		Success: successCount,
		Failed:  failedCount,
		Results: results,
	}, nil
}

// BulkUpsertObjects creates or replaces multiple objects keyed by (type, key) in
// a single batch. Each object is upserted independently — one bad item does not
// fail the batch.
func (s *Service) BulkUpsertObjects(ctx context.Context, projectID uuid.UUID, req *BulkUpsertObjectsRequest, actorID *uuid.UUID) (*BulkUpsertObjectsResponse, error) {
	_, actorID = actorFromContext(ctx, actorID)

	results := make([]BulkUpsertObjectResult, len(req.Items))

	workerCtx := s.repo.BulkContext(context.WithoutCancel(ctx))

	// Pre-warm schema cache for this project to avoid lock contention
	if s.schemaProvider != nil {
		_, _ = s.schemaProvider.GetProjectSchemas(workerCtx, projectID.String())
	}

	runBulkItems(len(req.Items), s.repo.BulkConcurrency(), func(i int) {
		item := req.Items[i]
		if item.Type == "" || item.Key == nil || *item.Key == "" {
			errMsg := "type and key are required for upsert"
			results[i] = BulkUpsertObjectResult{Index: i, Success: false, Error: &errMsg}
			return
		}

		resp, created, err := s.CreateOrUpdate(workerCtx, projectID, &item, actorID)
		if err != nil {
			errMsg := err.Error()
			results[i] = BulkUpsertObjectResult{Index: i, Success: false, Error: &errMsg}
		} else {
			results[i] = BulkUpsertObjectResult{Index: i, Success: true, Created: created, Object: resp}
		}
	})

	successCount, failedCount := 0, 0
	for _, r := range results {
		if r.Success {
			successCount++
		} else {
			failedCount++
		}
	}

	return &BulkUpsertObjectsResponse{
		Success: successCount,
		Failed:  failedCount,
		Results: results,
	}, nil
}

// BulkUpdateObjects updates multiple objects in a single batch.
// Each object is updated independently and concurrently — failures do not roll back other successes.
func (s *Service) BulkUpdateObjects(ctx context.Context, projectID uuid.UUID, req *BulkUpdateObjectsRequest, actorID *uuid.UUID) (*BulkUpdateObjectsResponse, error) {
	_, actorID = actorFromContext(ctx, actorID)

	if len(req.Items) > s.bulkUpdateMaxItems {
		return nil, apperror.NewBadRequest(fmt.Sprintf("items must not exceed %d", s.bulkUpdateMaxItems))
	}

	results := make([]BulkUpdateObjectResult, len(req.Items))

	// Detach from client cancellation so a disconnect cannot abort the batch, but
	// bound the detached context so a large/slow batch cannot hold DB connections
	// forever. Short batches finish well within the bound.
	workerCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.bulkUpdateMaxDuration)
	defer cancel()
	// Bound each individual statement (default 10m, matching the request budget)
	// so one runaway statement fails the item instead of holding a pooled
	// connection for the whole request.
	workerCtx = s.repo.BulkContext(workerCtx)

	// Pre-warm schema cache for this project to avoid lock contention
	if s.schemaProvider != nil {
		_, _ = s.schemaProvider.GetProjectSchemas(workerCtx, projectID.String())
	}

	runBulkItems(len(req.Items), s.repo.BulkConcurrency(), func(i int) {
		item := req.Items[i]
		id, parseErr := uuid.Parse(item.ID)
		if parseErr != nil {
			errMsg := "invalid id: " + parseErr.Error()
			results[i] = BulkUpdateObjectResult{Index: i, ID: item.ID, Success: false, Error: &errMsg}
			return
		}

		patchReq := &PatchGraphObjectRequest{
			Key:           item.Key,
			Properties:    item.Properties,
			Labels:        item.Labels,
			ReplaceLabels: item.ReplaceLabels,
			Status:        item.Status,
			BranchID:      item.BranchID,
		}

		resp, err := s.Patch(workerCtx, projectID, id, patchReq, actorID)
		if err != nil {
			errMsg := err.Error()
			results[i] = BulkUpdateObjectResult{Index: i, ID: item.ID, Success: false, Error: &errMsg}
		} else {
			results[i] = BulkUpdateObjectResult{Index: i, ID: item.ID, Success: true, Object: resp}
		}
	})

	successCount, failedCount := 0, 0
	for _, r := range results {
		if r.Success {
			successCount++
		} else {
			failedCount++
		}
	}

	return &BulkUpdateObjectsResponse{
		Success: successCount,
		Failed:  failedCount,
		Results: results,
	}, nil
}

// BulkCreateRelationships creates multiple relationships in a single batch.
// Each relationship is created independently and concurrently — failures do not roll back other successes.
// Inverse relationships are auto-created per template pack inverseType declarations.
func (s *Service) BulkCreateRelationships(ctx context.Context, projectID uuid.UUID, req *BulkCreateRelationshipsRequest, actorID *uuid.UUID) (*BulkCreateRelationshipsResponse, error) {
	_, actorID = actorFromContext(ctx, actorID)

	results := make([]BulkCreateRelationshipResult, len(req.Items))

	workerCtx := s.repo.BulkContext(context.WithoutCancel(ctx))

	// Pre-warm inverse type cache for this project to avoid lock contention
	if s.inverseTypeProvider != nil {
		// Just querying an empty type is enough to populate the whole map for the project
		_, _ = s.inverseTypeProvider.GetInverseType(workerCtx, projectID.String(), "")
	}

	for i, item := range req.Items {
		resp, err := s.CreateRelationship(workerCtx, projectID, &item, actorID)
		if err != nil {
			errMsg := err.Error()
			s.log.Debug("bulk relationship creation failed",
				slog.String("type", item.Type),
				slog.String("src_id", item.SrcID.String()),
				slog.String("dst_id", item.DstID.String()),
				slog.String("error", errMsg))
			results[i] = BulkCreateRelationshipResult{Index: i, Success: false, Error: &errMsg}
		} else {
			results[i] = BulkCreateRelationshipResult{Index: i, Success: true, Relationship: resp}
		}
	}

	successCount, failedCount := 0, 0
	for _, r := range results {
		if r.Success {
			successCount++
		} else {
			failedCount++
		}
	}

	return &BulkCreateRelationshipsResponse{
		Success: successCount,
		Failed:  failedCount,
		Results: results,
	}, nil
}

// BulkUpsertRelationships creates or updates multiple relationships in a single
// batch. Each relationship is upserted independently — one bad item does not
// fail the batch.
func (s *Service) BulkUpsertRelationships(ctx context.Context, projectID uuid.UUID, req *BulkUpsertRelationshipsRequest, actorID *uuid.UUID) (*BulkUpsertRelationshipsResponse, error) {
	_, actorID = actorFromContext(ctx, actorID)

	results := make([]BulkUpsertRelationshipResult, len(req.Items))

	workerCtx := s.repo.BulkContext(context.WithoutCancel(ctx))

	// Pre-warm inverse type cache for this project to avoid lock contention
	if s.inverseTypeProvider != nil {
		// Just querying an empty type is enough to populate the whole map for the project
		_, _ = s.inverseTypeProvider.GetInverseType(workerCtx, projectID.String(), "")
	}

	for i, item := range req.Items {
		if item.Type == "" || item.SrcID == uuid.Nil || item.DstID == uuid.Nil {
			errMsg := "type, src_id and dst_id are required"
			results[i] = BulkUpsertRelationshipResult{Index: i, Success: false, Error: &errMsg}
			continue
		}

		resp, created, err := s.UpsertRelationship(workerCtx, projectID, &item, actorID)
		if err != nil {
			errMsg := err.Error()
			results[i] = BulkUpsertRelationshipResult{Index: i, Success: false, Error: &errMsg}
		} else {
			results[i] = BulkUpsertRelationshipResult{Index: i, Success: true, Created: created, Relationship: resp}
		}
	}

	successCount, failedCount := 0, 0
	for _, r := range results {
		if r.Success {
			successCount++
		} else {
			failedCount++
		}
	}

	return &BulkUpsertRelationshipsResponse{
		Success: successCount,
		Failed:  failedCount,
		Results: results,
	}, nil
}

// =============================================================================
// Search with Neighbors
// =============================================================================

// SearchWithNeighbors performs FTS search and optionally retrieves neighbors.
func (s *Service) SearchWithNeighbors(ctx context.Context, projectID uuid.UUID, req *SearchWithNeighborsRequest) (*SearchWithNeighborsResponse, error) {
	// Set defaults
	limit := req.Limit
	if limit <= 0 {
		limit = 10
	}
	if limit > 100 {
		limit = 100
	}

	maxNeighbors := req.MaxNeighbors
	if maxNeighbors <= 0 {
		maxNeighbors = 5
	}
	if maxNeighbors > 20 {
		maxNeighbors = 20
	}

	maxDistance := float32(0.5)
	if req.MaxDistance != nil {
		maxDistance = *req.MaxDistance
	}

	// Perform FTS search for primary results
	ftsParams := FTSSearchParams{
		ProjectID:      projectID,
		Query:          req.Query,
		BranchID:       req.BranchID,
		Types:          req.Types,
		Labels:         req.Labels,
		IncludeDeleted: false,
		Limit:          limit,
	}

	ftsResults, err := s.repo.FTSSearch(ctx, ftsParams)
	if err != nil {
		return nil, err
	}

	// Build primary results
	normaliseObject := func(resp *GraphObjectResponse) *GraphObjectResponse {
		if resp != nil {
			resp.Properties = s.NormaliseDatePropertyValues(ctx, projectID, resp.Type, resp.Properties)
		}
		return resp
	}
	primaryResults := make([]*SearchWithNeighborsResultItem, len(ftsResults))
	for i, r := range ftsResults {
		primaryResults[i] = &SearchWithNeighborsResultItem{
			Object: normaliseObject(r.Object.ToResponse()),
			Score:  r.Rank,
		}
	}

	response := &SearchWithNeighborsResponse{
		PrimaryResults: primaryResults,
	}

	// If neighbors requested, fetch them for each primary result
	if req.IncludeNeighbors && len(ftsResults) > 0 {
		neighbors := make(map[string][]*GraphObjectResponse)

		for _, r := range ftsResults {
			objectID := r.Object.ID
			objectNeighbors := make([]*GraphObjectResponse, 0)

			// Get semantically similar objects via vector search
			embedding, err := s.repo.GetObjectEmbedding(ctx, projectID, objectID)
			if err == nil && len(embedding) > 0 {
				vecParams := VectorSearchParams{
					ProjectID:      projectID,
					Vector:         embedding,
					BranchID:       req.BranchID,
					Types:          req.Types,
					Labels:         req.Labels,
					MaxDistance:    &maxDistance,
					IncludeDeleted: false,
					Limit:          maxNeighbors + 1, // +1 to exclude self
				}

				vecResults, err := s.repo.VectorSearch(ctx, vecParams)
				if err == nil {
					for _, vr := range vecResults {
						// Skip self
						if vr.Object.ID == objectID {
							continue
						}
						if len(objectNeighbors) >= maxNeighbors {
							break
						}
						objectNeighbors = append(objectNeighbors, normaliseObject(vr.Object.ToResponse()))
					}
				} else {
					s.log.Warn("vector search failed for neighbor expansion",
						slog.String("object_id", objectID.String()),
						logger.Error(err))
				}
			} else if err != nil {
				s.log.Warn("failed to get object embedding for neighbor expansion",
					slog.String("object_id", objectID.String()),
					logger.Error(err))
			}

			// Get relationship-connected neighbors
			relNeighbors, err := s.repo.GetNeighborObjects(ctx, projectID, objectID, req.BranchID, maxNeighbors)
			if err == nil {
				for _, n := range relNeighbors {
					if len(objectNeighbors) >= maxNeighbors {
						break
					}
					// Avoid duplicates
					duplicate := false
					for _, existing := range objectNeighbors {
						if existing.ID == n.ID {
							duplicate = true
							break
						}
					}
					if !duplicate {
						objectNeighbors = append(objectNeighbors, normaliseObject(n.ToResponse()))
					}
				}
			} else {
				s.log.Warn("failed to get relationship neighbors",
					slog.String("object_id", objectID.String()),
					logger.Error(err))
			}

			if len(objectNeighbors) > 0 {
				neighbors[objectID.String()] = objectNeighbors
			}
		}

		response.Neighbors = neighbors
	} else if req.IncludeNeighbors {
		s.log.Warn("FTS returned zero results, skipping neighbor expansion",
			slog.String("query", req.Query),
			slog.String("project_id", projectID.String()))
	}

	// The primary hits and their expanded neighbours are both object versions,
	// so fill them from one batched contribution read for the whole response.
	objects := make([]*GraphObjectResponse, 0, len(primaryResults))
	for _, item := range response.PrimaryResults {
		if item != nil && item.Object != nil {
			objects = append(objects, item.Object)
		}
	}
	for _, list := range response.Neighbors {
		objects = append(objects, list...)
	}
	if err := s.fillObjectContributions(ctx, projectID, objects); err != nil {
		return nil, err
	}

	return response, nil
}

// =============================================================================
// Similar Objects
// =============================================================================

// similarMaxDistance converts the two public bounds on a similar-objects
// request into the cosine DISTANCE bound the repository applies to
// embedding_v2 (0..2, lower = more similar).
//
// maxDistance is already a distance. minScore is a SIMILARITY (0..1, higher =
// more similar) — that is what every client calls it (OpenAPI annotation,
// `memory graph objects similar --min-score`, the CLI skill reference) — so it
// must be converted, not forwarded. Forwarding it as a distance is not merely
// off by an inversion: minScore=0.9 became "distance <= 0.9", which admits
// everything down to a 0.1 similarity, so the filter silently did nothing.
//
// maxDistance wins when both are supplied; a minScore of 0 (or less) means "no
// threshold", matching the CLI's "0 means no threshold".
func similarMaxDistance(req *SimilarObjectsRequest) *float32 {
	if req.MaxDistance != nil {
		return req.MaxDistance
	}
	if req.MinScore == nil || *req.MinScore <= 0 {
		return nil
	}
	d := 1 - *req.MinScore
	if d < 0 {
		d = 0
	}
	return &d
}

// FindSimilarObjects finds objects similar to a given object.
func (s *Service) FindSimilarObjects(ctx context.Context, projectID, objectID uuid.UUID, req *SimilarObjectsRequest) ([]*SimilarObjectResult, error) {
	// Set defaults
	limit := req.Limit
	if limit <= 0 {
		limit = 10
	}
	if limit > 100 {
		limit = 100
	}

	// Similarity bound parsing. maxDistance is a cosine DISTANCE bound (0..2,
	// lower = more similar); minScore is the public cosine SIMILARITY (0..1,
	// higher = more similar) that clients use — see similarMaxDistance.
	maxDistance := similarMaxDistance(req)

	params := SimilarSearchParams{
		ProjectID:   projectID,
		ObjectID:    objectID,
		BranchID:    req.BranchID,
		Type:        req.Type,
		KeyPrefix:   req.KeyPrefix,
		LabelsAll:   req.LabelsAll,
		LabelsAny:   req.LabelsAny,
		MaxDistance: maxDistance,
		Limit:       limit,
	}

	results, err := s.repo.FindSimilarObjects(ctx, params)
	if err != nil {
		return nil, err
	}

	// Convert to response type
	response := make([]*SimilarObjectResult, len(results))
	for i, r := range results {
		createdAt := r.CreatedAt
		response[i] = &SimilarObjectResult{
			ID:          r.ID,
			CanonicalID: &r.CanonicalID,
			Version:     &r.Version,
			Distance:    r.Distance,
			ProjectID:   &r.ProjectID,
			BranchID:    r.BranchID,
			Type:        r.Type,
			Name:        r.Name,
			Ref:         ObjectRef(r.CanonicalID),
			Key:         r.Key,
			Status:      r.Status,
			Properties:  s.NormaliseDatePropertyValues(ctx, projectID, r.Type, r.Properties),
			Labels:      r.Labels,
			CreatedAt:   &createdAt,
		}
	}

	return response, nil
}

// =============================================================================
// Graph Expand
// =============================================================================

// ExpandGraph performs bounded BFS graph expansion.
func (s *Service) ExpandGraph(ctx context.Context, projectID uuid.UUID, req *GraphExpandRequest) (*GraphExpandResponse, error) {
	startTime := time.Now()

	// Set defaults
	direction := req.Direction
	if direction == "" {
		direction = "both"
	}

	maxDepth := req.MaxDepth
	if maxDepth <= 0 {
		maxDepth = 2
	}
	if maxDepth > 8 {
		maxDepth = 8
	}

	maxNodes := req.MaxNodes
	if maxNodes <= 0 {
		maxNodes = 400
	}
	if maxNodes > 5000 {
		maxNodes = 5000
	}

	maxEdges := req.MaxEdges
	if maxEdges <= 0 {
		maxEdges = 800
	}
	if maxEdges > 15000 {
		maxEdges = 15000
	}

	// Perform expansion
	params := ExpandParams{
		ProjectID:         projectID,
		RootIDs:           req.RootIDs,
		Direction:         direction,
		MaxDepth:          maxDepth,
		MaxNodes:          maxNodes,
		MaxEdges:          maxEdges,
		RelationshipTypes: req.RelationshipTypes,
		ObjectTypes:       req.ObjectTypes,
		Labels:            req.Labels,
	}

	// If QueryContext is provided, generate embedding for query-aware edge ordering
	if req.QueryContext != "" {
		embedding, err := s.embeddings.EmbedQuery(ctx, req.QueryContext)
		if err != nil {
			// Log warning but continue with standard BFS order (graceful degradation)
			s.log.WarnContext(ctx, "failed to embed query context for graph expansion, falling back to standard BFS order",
				"error", err,
				"query_context", req.QueryContext,
			)
		} else if len(embedding) > 0 {
			params.QueryContext = req.QueryContext
			params.QueryVector = embedding
		}
	}

	result, err := s.repo.ExpandGraph(ctx, params)
	if err != nil {
		return nil, err
	}

	// Build response
	nodes := make([]*ExpandNode, 0, len(result.Nodes))
	for id, obj := range result.Nodes {
		node := &ExpandNode{
			ID:          id, // Use canonical_id so edges (which store canonical_id in src_id/dst_id) can reference nodes
			CanonicalID: id,
			Depth:       result.NodeDepths[id],
			Type:        obj.Type,
			Key:         obj.Key,
			Labels:      obj.Labels,
		}

		// Apply property projection
		if req.Projection != nil {
			node.Properties = projectProperties(obj.Properties, req.Projection)
		} else {
			node.Properties = obj.Properties
		}
		// Date properties converge on read like every other read path (issue #402).
		node.Properties = s.NormaliseDatePropertyValues(ctx, projectID, obj.Type, node.Properties)

		nodes = append(nodes, node)
	}

	// Endpoint types are needed to pick the type-specific relationship schema
	// for edge date properties.
	nodeTypes := make(map[uuid.UUID]string, len(result.Nodes))
	for id, obj := range result.Nodes {
		nodeTypes[id] = obj.Type
	}

	edges := make([]*ExpandEdge, 0, len(result.Edges))
	for _, rel := range result.Edges {
		edge := &ExpandEdge{
			ID:    rel.ID,
			Type:  rel.Type,
			SrcID: rel.SrcID,
			DstID: rel.DstID,
		}
		if req.IncludeRelationshipProperties {
			edge.Properties = s.NormaliseRelationshipDatePropertyValues(
				ctx, projectID, rel.Type, nodeTypes[rel.SrcID], nodeTypes[rel.DstID], rel.Properties)
		}
		edges = append(edges, edge)
	}

	elapsedMs := float64(time.Since(startTime).Microseconds()) / 1000.0

	// Build filters for meta
	var filters *GraphExpandFilters
	if len(req.RelationshipTypes) > 0 || len(req.ObjectTypes) > 0 || len(req.Labels) > 0 || req.Projection != nil || req.IncludeRelationshipProperties {
		filters = &GraphExpandFilters{
			RelationshipTypes:             req.RelationshipTypes,
			ObjectTypes:                   req.ObjectTypes,
			Labels:                        req.Labels,
			Projection:                    req.Projection,
			IncludeRelationshipProperties: req.IncludeRelationshipProperties,
		}
	}

	return &GraphExpandResponse{
		Roots:           req.RootIDs,
		Nodes:           nodes,
		Edges:           edges,
		Truncated:       result.Truncated,
		MaxDepthReached: result.MaxDepthReached,
		TotalNodes:      len(nodes),
		Meta: &GraphExpandMeta{
			Requested: GraphExpandRequested{
				MaxDepth:  maxDepth,
				MaxNodes:  maxNodes,
				MaxEdges:  maxEdges,
				Direction: direction,
			},
			NodeCount:       len(nodes),
			EdgeCount:       len(edges),
			Truncated:       result.Truncated,
			MaxDepthReached: result.MaxDepthReached,
			ElapsedMs:       elapsedMs,
			Filters:         filters,
		},
	}, nil
}

// projectProperties applies include/exclude projection to properties. Include is
// applied first (whitelist), then excluded keys are removed, so
// `fields=title,content&exclude_fields=content` yields title only. With neither
// set the input map is returned unchanged.
func projectProperties(props map[string]any, projection *GraphExpandProjection) map[string]any {
	if props == nil {
		return nil
	}
	if projection == nil ||
		(len(projection.IncludeObjectProperties) == 0 && len(projection.ExcludeObjectProperties) == 0) {
		return props
	}

	result := make(map[string]any, len(props))

	if len(projection.IncludeObjectProperties) > 0 {
		// Whitelist mode
		includeSet := make(map[string]bool, len(projection.IncludeObjectProperties))
		for _, k := range projection.IncludeObjectProperties {
			includeSet[k] = true
		}
		for k, v := range props {
			if includeSet[k] {
				result[k] = v
			}
		}
	} else {
		for k, v := range props {
			result[k] = v
		}
	}

	// Blacklist applied after include.
	for _, k := range projection.ExcludeObjectProperties {
		delete(result, k)
	}

	return result
}

// =============================================================================
// Graph Traverse
// =============================================================================

// TraverseGraph performs bounded BFS graph traversal with pagination.
func (s *Service) TraverseGraph(ctx context.Context, projectID uuid.UUID, req *TraverseGraphRequest) (*TraverseGraphResponse, error) {
	startTime := time.Now()

	// Set defaults
	direction := req.Direction
	if direction == "" {
		direction = "both"
	}

	maxDepth := req.MaxDepth
	if maxDepth <= 0 {
		maxDepth = 2
	}
	if maxDepth > 8 {
		maxDepth = 8
	}

	maxNodes := req.MaxNodes
	if maxNodes <= 0 {
		maxNodes = 200
	}
	if maxNodes > 5000 {
		maxNodes = 5000
	}

	maxEdges := req.MaxEdges
	if maxEdges <= 0 {
		maxEdges = 400
	}
	if maxEdges > 10000 {
		maxEdges = 10000
	}

	pageSize := req.Limit
	if pageSize <= 0 {
		pageSize = 50
	}
	if pageSize > 1000 {
		pageSize = 1000
	}

	pageDirection := req.PageDirection
	if pageDirection == "" {
		pageDirection = "forward"
	}

	// Use the same expansion logic as ExpandGraph for now
	// A more sophisticated implementation would handle phased traversal, filters, and pagination
	params := ExpandParams{
		ProjectID:         projectID,
		RootIDs:           req.RootIDs,
		Direction:         direction,
		MaxDepth:          maxDepth,
		MaxNodes:          maxNodes,
		MaxEdges:          maxEdges,
		RelationshipTypes: req.RelationshipTypes,
		ObjectTypes:       req.ObjectTypes,
		Labels:            req.Labels,
	}

	// If QueryContext is provided, generate embedding for query-aware edge ordering
	if req.QueryContext != "" {
		embedding, err := s.embeddings.EmbedQuery(ctx, req.QueryContext)
		if err != nil {
			// Log warning but continue with standard BFS order (graceful degradation)
			s.log.WarnContext(ctx, "failed to embed query context for graph traversal, falling back to standard BFS order",
				"error", err,
				"query_context", req.QueryContext,
			)
		} else if len(embedding) > 0 {
			params.QueryContext = req.QueryContext
			params.QueryVector = embedding
		}
	}

	result, err := s.repo.ExpandGraph(ctx, params)
	if err != nil {
		return nil, err
	}

	// Build response nodes
	nodes := make([]*TraverseNode, 0, len(result.Nodes))
	for id, obj := range result.Nodes {
		node := &TraverseNode{
			ID:          id, // Use canonical_id so edges (which store canonical_id in src_id/dst_id) can reference nodes
			CanonicalID: id,
			Depth:       result.NodeDepths[id],
			Type:        obj.Type,
			Name:        obj.Name,
			Key:         obj.Key,
			Labels:      obj.Labels,
			Properties:  s.NormaliseDatePropertyValues(ctx, projectID, obj.Type, obj.Properties),
		}
		nodes = append(nodes, node)
	}

	// Build response edges
	edges := make([]*TraverseEdge, 0, len(result.Edges))
	for _, rel := range result.Edges {
		edges = append(edges, &TraverseEdge{
			ID:    rel.ID,
			Type:  rel.Type,
			SrcID: rel.SrcID,
			DstID: rel.DstID,
		})
	}

	elapsedMs := float64(time.Since(startTime).Microseconds()) / 1000.0

	// Apply offset+pageSize pagination over the BFS result ordering.
	offset := req.Offset
	if offset < 0 {
		offset = 0
	}
	hasNext := offset+pageSize < len(nodes)

	// Slice nodes to the current page (guard offset beyond the result set).
	start := offset
	if start > len(nodes) {
		start = len(nodes)
	}
	end := start + pageSize
	if end > len(nodes) {
		end = len(nodes)
	}
	pagedNodes := nodes[start:end]

	// Keep only edges whose endpoints are in the current node page.
	pagedIDs := make(map[uuid.UUID]bool, len(pagedNodes))
	for _, n := range pagedNodes {
		pagedIDs[n.ID] = true
	}
	filteredEdges := make([]*TraverseEdge, 0, len(edges))
	for _, e := range edges {
		if pagedIDs[e.SrcID] || pagedIDs[e.DstID] {
			filteredEdges = append(filteredEdges, e)
		}
	}

	pagedCount := len(pagedNodes)
	var nextCursor *string
	if hasNext {
		cursor := strconv.Itoa(offset + pageSize)
		nextCursor = &cursor
	}

	return &TraverseGraphResponse{
		Roots:               req.RootIDs,
		Nodes:               pagedNodes,
		Edges:               filteredEdges,
		Truncated:           result.Truncated,
		MaxDepthReached:     result.MaxDepthReached,
		TotalNodes:          len(nodes),
		HasNextPage:         hasNext,
		HasPreviousPage:     offset > 0,
		NextCursor:          nextCursor,
		PreviousCursor:      nil,
		ApproxPositionStart: offset,
		ApproxPositionEnd:   offset + pagedCount,
		PageDirection:       pageDirection,
		QueryTimeMs:         &elapsedMs,
		ResultCount:         &pagedCount,
	}, nil
}

// =============================================================================
// Branch Merge
// =============================================================================

// BranchMergeReadiness returns how many objects in the branch are missing embeddings.
// A count of 0 means the branch is fully embedded and ready for similarity-aware merge.
func (s *Service) BranchMergeReadiness(ctx context.Context, projectID, branchID uuid.UUID) (total int, pending int, err error) {
	pending, err = s.repo.CountUnembeddedObjectsInBranch(ctx, projectID, branchID)
	if err != nil {
		return 0, 0, err
	}
	_ = s.repo.DB().NewRaw(`
		SELECT COUNT(*) FROM kb.graph_objects
		WHERE project_id = ? AND branch_id = ?
		  AND supersedes_id IS NULL AND deleted_at IS NULL`,
		projectID, branchID,
	).Scan(ctx, &total)
	return total, pending, nil
}

// Extraction backlog bounds. The branch list in the status response is capped
// so a project with thousands of staging branches still renders; the aggregate
// counts cover every branch regardless. A merge call processes a bounded slice
// so one HTTP request cannot hold a transaction for the whole backlog.
const (
	extractionBacklogBranchPageSize = 200
	// maxExtractionBacklogBranchPageSize bounds a single backlog page request.
	// The aggregate counts still cover every branch; only the listed rows are
	// capped.
	maxExtractionBacklogBranchPageSize = 500
	defaultExtractionBacklogMergeLimit = 25
	maxExtractionBacklogMergeLimit     = 100
)

// ExtractionBacklog reports extraction output that is invisible to default
// graph reads because it still lives on unmerged staging branches. Default reads
// resolve to the main graph (branch_id IS NULL), so a project whose extraction
// ran with auto-merge off appears empty even though the pipeline succeeded.
func (s *Service) ExtractionBacklog(ctx context.Context, projectID uuid.UUID) (*ExtractionBacklogResponse, error) {
	return s.ExtractionBacklogPage(ctx, projectID, ExtractionBacklogQuery{})
}

// ExtractionBacklogPage is ExtractionBacklog with page/cursor support. The
// pending list is read in full and ordered created_at ASC, so a cursor is an
// opaque offset into that deterministic order. It lives in next_cursor rather
// than a bare offset so a client need not know the ordering contract, and so
// the encoding can change without breaking callers (#1844).
func (s *Service) ExtractionBacklogPage(ctx context.Context, projectID uuid.UUID, q ExtractionBacklogQuery) (*ExtractionBacklogResponse, error) {
	branches, err := s.repo.PendingExtractionBranches(ctx, projectID)
	if err != nil {
		return nil, err
	}
	mainCount, err := s.repo.CountMainGraphObjects(ctx, projectID)
	if err != nil {
		return nil, err
	}

	pageSize := q.Limit
	if pageSize <= 0 {
		pageSize = extractionBacklogBranchPageSize
	}
	if pageSize > maxExtractionBacklogBranchPageSize {
		pageSize = maxExtractionBacklogBranchPageSize
	}
	offset, err := parseExtractionBacklogCursor(q.Cursor)
	if err != nil {
		return nil, err
	}
	return buildExtractionBacklogResponsePage(branches, mainCount, pageSize, offset), nil
}

// parseExtractionBacklogCursor decodes the opaque cursor a previous response
// returned. An unparseable cursor is a client error, not a silent restart from
// page 0 (a silent restart would loop over the same page forever).
func parseExtractionBacklogCursor(cursor string) (int, error) {
	if cursor == "" {
		return 0, nil
	}
	offset, err := strconv.Atoi(cursor)
	if err != nil || offset < 0 {
		return 0, apperror.NewBadRequest("invalid extraction backlog cursor: pass the next_cursor value from a previous page")
	}
	return offset, nil
}

// buildExtractionBacklogResponse folds per-branch rows into the first page of
// the response. It is pure so the aggregate/truncation contract is unit-testable
// without a database.
func buildExtractionBacklogResponse(branches []*PendingExtractionBranch, mainGraphObjectCount, pageSize int) *ExtractionBacklogResponse {
	return buildExtractionBacklogResponsePage(branches, mainGraphObjectCount, pageSize, 0)
}

// buildExtractionBacklogResponsePage is buildExtractionBacklogResponse with an
// offset into the oldest-first branch order. Aggregate counts cover every
// branch; only the Branches slice is windowed.
func buildExtractionBacklogResponsePage(branches []*PendingExtractionBranch, mainGraphObjectCount, pageSize, offset int) *ExtractionBacklogResponse {
	resp := &ExtractionBacklogResponse{
		Branches:             make([]*ExtractionBacklogBranch, 0),
		MainGraphObjectCount: mainGraphObjectCount,
	}
	for _, b := range branches {
		resp.BranchCount++
		resp.ObjectCount += b.ObjectCount
		resp.RelationshipCount += b.RelationshipCount
	}
	if offset < 0 {
		offset = 0
	}
	if offset > len(branches) {
		offset = len(branches)
	}
	end := len(branches)
	if pageSize > 0 && offset+pageSize < end {
		end = offset + pageSize
	}
	for _, b := range branches[offset:end] {
		resp.Branches = append(resp.Branches, &ExtractionBacklogBranch{
			ID:                b.ID,
			Name:              b.Name,
			OriginLabel:       b.OriginLabel,
			CreatedAt:         b.CreatedAt,
			ObjectCount:       b.ObjectCount,
			RelationshipCount: b.RelationshipCount,
		})
	}
	if end < len(branches) {
		resp.BranchesTruncated = true
		resp.NextCursor = strconv.Itoa(end)
	}
	// "Stranded" is the failure mode in issue #496: extraction produced objects
	// but every default read resolves to an empty main graph.
	resp.Stranded = resp.ObjectCount > 0 && mainGraphObjectCount == 0
	return resp
}

// MergeExtractionBacklog merges pending extraction branches into the main graph
// in bounded batches. It is an explicit, manual action: Execute defaults to
// false (dry run).
//
// The merge policy comes from the request. When the caller names none, the
// project's configured pipeline merge policy is used, falling back to "partial".
// It used to be hardcoded to "partial", the one preset that leaves every
// canonical conflict (and every similarity pair) for review and therefore never
// stamps a branch merged — so the recovery endpoint could not drain a backlog
// (#1844). Each result now also reports whether its branch was closed, and
// BranchesRemaining counts branches still pending rather than branches merely
// attempted, so a looping client can tell progress from a livelock.
func (s *Service) MergeExtractionBacklog(ctx context.Context, projectID uuid.UUID, req *ExtractionBacklogMergeRequest) (*ExtractionBacklogMergeResponse, error) {
	if req == nil {
		req = &ExtractionBacklogMergeRequest{}
	}

	policy, strategy := req.Policy, req.ConflictStrategy
	if policy == "" && strategy == "" {
		policy = s.backlogMergePolicy(ctx, projectID)
	}
	// Reject a typo'd policy up front instead of letting every branch in the
	// batch fail one at a time.
	if err := validateMergePolicy(policy, strategy); err != nil {
		return nil, err
	}

	branches, err := s.repo.PendingExtractionBranches(ctx, projectID)
	if err != nil {
		return nil, err
	}

	limit := req.Limit
	if limit <= 0 {
		limit = defaultExtractionBacklogMergeLimit
	}
	if limit > maxExtractionBacklogMergeLimit {
		limit = maxExtractionBacklogMergeLimit
	}

	process := branches
	if len(process) > limit {
		process = process[:limit]
	}

	resp := &ExtractionBacklogMergeResponse{
		DryRun:        !req.Execute,
		BranchesTotal: len(branches),
		Policy:        policy,
		Results:       make([]*ExtractionBacklogMergeItem, 0, len(process)),
	}
	for _, b := range process {
		item := &ExtractionBacklogMergeItem{BranchID: b.ID, Name: b.Name}
		result, mergeErr := s.MergeBranch(ctx, projectID, nil, &BranchMergeRequest{
			SourceBranchID:    b.ID,
			Execute:           req.Execute,
			Policy:            policy,
			ConflictStrategy:  strategy,
			WaitForEmbeddings: req.WaitForEmbeddings,
		})
		if mergeErr != nil {
			// One branch must not stop the backlog. Record the failure and keep
			// going; the branch stays pending for a later retry.
			item.Error = mergeErr.Error()
		} else {
			item.Result = result
			item.Closed = result != nil && result.SourceBranchMerged
			if item.Closed {
				resp.BranchesClosed++
			}
			resp.LeftForReviewCount += result.LeftForReviewCount
		}
		resp.Results = append(resp.Results, item)
	}

	resp.BranchesProcessed = len(process)
	// Remaining is what is still pending, not what was not attempted: a branch
	// that did not close is still backlog, and counting it out would hide a
	// livelock (#1844).
	resp.BranchesRemaining = len(branches) - resp.BranchesClosed
	return resp, nil
}

// backlogMergePolicy resolves the project's configured pipeline merge policy for
// a backlog merge that names none. It mirrors the extraction worker's
// autoMergePolicy and the convergence sweeper so the recovery endpoint uses the
// same policy the pipeline would have used. Any failure falls back to the safe
// "partial" preset, which never discards data.
func (s *Service) backlogMergePolicy(ctx context.Context, projectID uuid.UUID) string {
	mode, raw, err := s.repo.ProjectPipelinePolicy(ctx, projectID)
	if err != nil || len(raw) == 0 {
		return "partial"
	}
	pol, err := pipeline.Resolve(mode, raw)
	if err != nil {
		return "partial"
	}
	return resolveBacklogMergePolicy(pol.Merge.Policy)
}

// resolveBacklogMergePolicy maps a stored merge-policy enum to a value
// BranchMergeRequest accepts; anything unrecognised (including the empty
// string) falls back to partial. The named presets are the authority, so this
// cannot drift from validateMergePolicy.
func resolveBacklogMergePolicy(policy string) string {
	if policy != "" && validateMergePolicy(policy, "") == nil {
		return policy
	}
	return "partial"
}

// MergeBranch performs dry-run or actual merge of a source branch into target branch.
func (s *Service) MergeBranch(ctx context.Context, projectID uuid.UUID, targetBranchID *uuid.UUID, req *BranchMergeRequest) (*BranchMergeResponse, error) {
	// Reject a policy the caller could not have meant. Both Policy and the legacy
	// ConflictStrategy used to fall through to defaults, so a typo'd preset merged
	// the branch with "enrich" semantics — a destructive operation performed under
	// a policy nobody asked for (#2231).
	if err := validateMergePolicy(req.Policy, req.ConflictStrategy); err != nil {
		return nil, err
	}

	// Validate target branch exists (skip for main — it has no branch row)
	if targetBranchID != nil {
		_, err := s.repo.GetBranchByID(ctx, projectID, *targetBranchID)
		if err != nil {
			return nil, apperror.ErrNotFound.WithMessage("target branch not found")
		}
	}

	// Validate source branch exists
	_, err := s.repo.GetBranchByID(ctx, projectID, req.SourceBranchID)
	if err != nil {
		return nil, apperror.ErrNotFound.WithMessage("source branch not found")
	}

	// Get HEAD versions for both branches (nil targetBranchID = main graph)
	targetObjects, err := s.repo.GetBranchObjectHeads(ctx, projectID, targetBranchID)
	if err != nil {
		return nil, err
	}

	sourceObjects, err := s.repo.GetBranchObjectHeads(ctx, projectID, &req.SourceBranchID)
	if err != nil {
		return nil, err
	}

	targetRels, err := s.repo.GetBranchRelationshipHeads(ctx, projectID, targetBranchID)
	if err != nil {
		return nil, err
	}

	sourceRels, err := s.repo.GetBranchRelationshipHeads(ctx, projectID, &req.SourceBranchID)
	if err != nil {
		return nil, err
	}

	// Enumerate objects: classify each canonical_id
	objectSummaries := make([]*BranchMergeObjectSummary, 0)
	unchangedCount, addedCount, ffCount, conflictCount, deletedCount, mergedCount, similarCount := 0, 0, 0, 0, 0, 0, 0

	// Hard limit for enumeration
	hardLimit := 2000
	if req.Limit != nil && *req.Limit > 0 {
		hardLimit = *req.Limit
	}
	truncated := false

	// Collect all canonical IDs
	allCanonicalIDs := make(map[uuid.UUID]bool)
	for cid := range sourceObjects {
		allCanonicalIDs[cid] = true
	}
	for cid := range targetObjects {
		allCanonicalIDs[cid] = true
	}

	// Normalized type|key → head index built once per merge for the exact-key
	// same-entity path, so keys are not re-normalized per source pair.
	sameEntityIndex := buildSameEntityTargetIndex(targetObjects)

	for cid := range allCanonicalIDs {
		sourceHead := sourceObjects[cid]
		targetHead := targetObjects[cid]

		summary := &BranchMergeObjectSummary{
			CanonicalID: cid,
		}

		if sourceHead != nil {
			summary.SourceHeadID = &sourceHead.ID
		}
		if targetHead != nil {
			summary.TargetHeadID = &targetHead.ID
		}

		summary.Status, summary.Conflicts = classifyMergeObject(sourceHead, targetHead)

		// Deterministic same-entity detection (exact key). A source object that
		// would be "added" (new canonical ID) but shares a normalized
		// type+namespace+key with an existing target head is the same entity
		// re-extracted from a different document, not a distinct addition.
		// Classify it against that target head exactly like a canonical-matched
		// pair (fast_forward / conflict) and record the target canonical so the
		// merge resolves the target head across the canonical boundary and
		// remaps source-referencing relationships. This is independent of
		// embeddings: it runs before and regardless of the embedding-driven
		// similarity probe below.
		if summary.Status == "added" {
			if same := findSameEntityTargetInIndex(sourceHead, sameEntityIndex); same != nil {
				summary.Status, summary.Conflicts = classifySameEntity(sourceHead, same)
				targetCID := same.CanonicalID
				summary.SameEntityTargetID = &targetCID
				summary.TargetHeadID = &same.ID
			}
		}

		switch summary.Status {
		case "merged":
			mergedCount++
		case "unchanged":
			unchangedCount++
		case "added":
			addedCount++
		case "fast_forward":
			ffCount++
		case "conflict":
			conflictCount++
		case "similar":
			similarCount++
		case "deleted":
			// For now count as fast_forward (it's a change that needs to be applied)
			ffCount++
			deletedCount++
		}

		objectSummaries = append(objectSummaries, summary)
	}

	// Enumerate relationships
	relSummaries := make([]*BranchMergeRelationshipSummary, 0)
	relUnchanged, relAdded, relFF, relConflict := 0, 0, 0, 0

	allRelCanonicalIDs := make(map[uuid.UUID]bool)
	for cid := range sourceRels {
		allRelCanonicalIDs[cid] = true
	}
	for cid := range targetRels {
		allRelCanonicalIDs[cid] = true
	}

	for cid := range allRelCanonicalIDs {
		sourceHead := sourceRels[cid]
		targetHead := targetRels[cid]

		summary := &BranchMergeRelationshipSummary{
			CanonicalID: cid,
		}

		if sourceHead != nil {
			summary.SourceHeadID = &sourceHead.ID
			summary.SourceSrcID = &sourceHead.SrcID
			summary.SourceDstID = &sourceHead.DstID
		}
		if targetHead != nil {
			summary.TargetHeadID = &targetHead.ID
			summary.TargetSrcID = &targetHead.SrcID
			summary.TargetDstID = &targetHead.DstID
		}

		if sourceHead == nil && targetHead != nil {
			summary.Status = "unchanged"
			relUnchanged++
		} else if sourceHead != nil && targetHead == nil {
			summary.Status = "added"
			relAdded++
		} else if sourceHead != nil && targetHead != nil {
			if bytesEqual(sourceHead.ContentHash, targetHead.ContentHash) {
				summary.Status = "unchanged"
				relUnchanged++
			} else {
				conflicts := findConflictingPaths(sourceHead.Properties, targetHead.Properties)

				if len(conflicts) > 0 {
					summary.Status = "conflict"
					summary.Conflicts = conflicts
					relConflict++
				} else {
					summary.Status = "fast_forward"
					relFF++
				}
			}
		}

		relSummaries = append(relSummaries, summary)
	}

	// Sort summaries: conflict -> deleted -> fast_forward -> added -> unchanged
	// Sort BEFORE truncating so high-priority items always appear in the payload.
	sortMergeObjectSummaries(objectSummaries)
	sortMergeRelationshipSummaries(relSummaries)

	// Truncate payload to hardLimit (after sort, so non-unchanged items are first).
	responseObjectSummaries := objectSummaries
	responseRelSummaries := relSummaries
	if len(objectSummaries) > hardLimit {
		responseObjectSummaries = objectSummaries[:hardLimit]
		truncated = true
	}
	if len(relSummaries) > hardLimit {
		responseRelSummaries = relSummaries[:hardLimit]
		truncated = true
	}

	// Resolve the effective merge policy and settings.
	settings := resolveMergePolicy(req.Policy, req.ConflictStrategy, req.SimilarityThreshold)
	if req.ReconcileMaxPerRun > 0 {
		settings.ReconcileMaxPerRun = req.ReconcileMaxPerRun
	}
	strategy := settings.CanonicalConflictAction

	// ── Embedding readiness gate ───────────────────────────────────────────
	embeddingsPending := 0
	if settings.SimilarityEnabled || req.WaitForEmbeddings {
		pending, err := s.repo.CountUnembeddedObjectsInBranch(ctx, projectID, req.SourceBranchID)
		if err != nil {
			s.log.Warn("failed to count unembedded objects, skipping gate", logger.Error(err))
		} else {
			embeddingsPending = pending
			if pending > 0 && req.WaitForEmbeddings {
				return nil, apperror.ErrBadRequest.WithMessage(
					fmt.Sprintf("source branch has %d objects without embeddings; retry after embeddings settle", pending))
			}
		}
	}

	// ── Similarity probe for "added" objects ───────────────────────────────
	if settings.SimilarityEnabled && settings.SimilarityThreshold > 0 {
		maxDist := float32(1.0) - settings.SimilarityThreshold
		for _, sum := range objectSummaries {
			if sum.Status != "added" {
				continue
			}
			src := sourceObjects[sum.CanonicalID]
			if src == nil {
				continue
			}
			vec, err := s.repo.GetBranchObjectEmbedding(ctx, src.ID)
			if err != nil || len(vec) == 0 {
				continue // no embedding yet — stays "added"
			}
			similar, dist, err := s.repo.FindSimilarObjectInBranch(
				ctx, projectID, targetBranchID, src.Type, vec,
				[]uuid.UUID{sum.CanonicalID}, maxDist)
			if err != nil {
				s.log.Warn("similarity probe error, skipping", slog.String("canonical_id", sum.CanonicalID.String()), logger.Error(err))
				continue
			}
			if similar == nil {
				continue
			}
			sum.Status = "similar"
			sum.SimilarityScore = 1.0 - dist
			cid := similar.CanonicalID
			sum.SimilarTargetID = &cid
			if similar.Name != nil {
				sum.SimilarTargetName = *similar.Name
			}
			addedCount--
			similarCount++
		}

		// Relationship similarity probe — after entity remapping is known at apply time.
		// For the classification pass we just mark "added" rels for potential probing;
		// actual similarity detection happens in applyMerge where canonicalIDMap is live.
		// (Rels with remapped endpoints are checked there.)
	}

	// ── Optional decision-model judge for similarity pairs ─────────────────
	// The cosine probe only says "these two embed close together". A judge
	// answers the closed question the probe cannot: same real-world entity, or
	// two siblings? A confident "same" lets the pair be absorbed (no reviewer);
	// a confident "different" lets it through as an ordinary addition; an
	// uncertain answer keeps the preset's review behaviour. Off unless the
	// caller (or the project's pipeline policy) opts in.
	judgeEnabled, judgeThreshold, judgeMaxPerRun := s.effectiveMergeJudgeSettings(ctx, projectID, req)
	judgeCalls, judgeSame, judgeDistinct := 0, 0, 0
	if judgeEnabled {
		judgeCalls, judgeSame, judgeDistinct = s.judgeSimilarObjects(
			ctx, projectID, judgeThreshold, judgeMaxPerRun,
			objectSummaries, sourceObjects, targetObjects)
		if judgeDistinct > 0 {
			// The judge turned these parked "similar" pairs into ordinary
			// additions; keep the response counts consistent with the statuses
			// the caller will see.
			similarCount -= judgeDistinct
			addedCount += judgeDistinct
		}
	}

	// Pre-compute resolution labels for dry-run display.
	resolvedCount := 0
	skippedCount := 0
	leftForReview := 0
	leftForReviewObjs := make([]map[string]any, 0)
	for _, sum := range responseObjectSummaries {
		switch sum.Status {
		case "conflict":
			switch strategy {
			case "enrich":
				sum.Resolution = "enriched"
				resolvedCount++
			case "overwrite":
				sum.Resolution = "overwritten"
				resolvedCount++
			case "newest":
				// Mirror applyMerge exactly: recency decides the winner, and a
				// tie (or an undeterminable recency) is left for review.
				src := sourceObjects[sum.CanonicalID]
				var tgt *BranchObjectHead
				if sum.SameEntityTargetID != nil {
					tgt = targetObjects[*sum.SameEntityTargetID]
				} else {
					tgt = targetObjects[sum.CanonicalID]
				}
				if src != nil && tgt != nil {
					switch s.compareRecency(ctx, src.Properties, tgt.Properties, src.ExtractionJobID, tgt.ExtractionJobID) {
					case -1:
						sum.Resolution = "newest_source"
						resolvedCount++
					case 1:
						sum.Resolution = "newest_target"
						resolvedCount++
					default:
						sum.Resolution = "skipped"
						skippedCount++
						leftForReview++
					}
				} else {
					sum.Resolution = "skipped"
					skippedCount++
					leftForReview++
				}
			case "preserve_target":
				sum.Resolution = "skipped"
				skippedCount++
				leftForReview++
			case "reconcile":
				// Mirror applyMerge exactly: a conflict with no residual (after
				// case/whitespace normalisation) reconciles deterministically; a
				// genuine residual resolves via the wired reconciler, else falls
				// back to deterministic newest-wins. Only a residual conflict
				// with undeterminable recency and no successful reconciler is
				// left for review.
				src := sourceObjects[sum.CanonicalID]
				var tgt *BranchObjectHead
				if sum.SameEntityTargetID != nil {
					tgt = targetObjects[*sum.SameEntityTargetID]
				} else {
					tgt = targetObjects[sum.CanonicalID]
				}
				if src == nil || tgt == nil {
					sum.Resolution = "skipped"
					skippedCount++
					leftForReview++
					break
				}
				residual := findConflictingPaths(src.Properties, tgt.Properties)
				switch {
				case len(residual) == 0:
					sum.Resolution = "reconciled"
					resolvedCount++
				case s.compareRecency(ctx, src.Properties, tgt.Properties, src.ExtractionJobID, tgt.ExtractionJobID) != 0:
					// Deterministic newest-wins fallback guarantees resolution,
					// even if the reconciler is absent or later fails.
					sum.Resolution = "reconcile_fallback_newest"
					resolvedCount++
				case s.conflictReconciler != nil:
					// Only a wired reconciler can save an undeterminable-recency
					// residual; optimistic — corrected by applyMerge on error/cap.
					sum.Resolution = "reconciled"
					resolvedCount++
				default:
					sum.Resolution = "skipped"
					skippedCount++
					leftForReview++
				}
			}
		case "similar":
			switch similarityActionForSummary(sum, settings.SimilarityAction) {
			case "enrich", "theirs":
				sum.Resolution = "absorbed-enrich"
				resolvedCount++
			case "mine":
				sum.Resolution = "absorbed-mine"
				resolvedCount++
			case "suggest", "":
				// Empty action (presets "manual", "enrich_no_sim",
				// "mine_no_sim") means "no auto-action" — exactly like
				// "suggest": flag for review, nothing written. applyMerge
				// treats "" identically, so the dry-run/left-for-review
				// precompute must too, or an exact-key reclassified object
				// is silently skipped while leftForReview stays 0.
				sum.Resolution = "suggested"
				leftForReview++
			}
		}

		// Collect a compact breakdown of objects left for human review, written
		// into the merge journal event so reviewers can see what merged vs what
		// did not without re-running a dry-run diff.
		if sum.Resolution == "skipped" || sum.Resolution == "suggested" {
			entry := map[string]any{
				"canonical_id": sum.CanonicalID.String(),
				"status":       sum.Status,
				"resolution":   sum.Resolution,
			}
			if src := sourceObjects[sum.CanonicalID]; src != nil {
				entry["type"] = src.Type
				if src.Name != nil {
					entry["name"] = *src.Name
				}
			}
			if len(sum.Conflicts) > 0 {
				entry["conflicts"] = sum.Conflicts
			}
			if sum.SimilarTargetID != nil {
				entry["similarity_score"] = sum.SimilarityScore
				entry["similar_target_id"] = sum.SimilarTargetID.String()
				if sum.SimilarTargetName != "" {
					entry["similar_target_name"] = sum.SimilarTargetName
				}
			}
			leftForReviewObjs = append(leftForReviewObjs, entry)
		}
	}

	// Pre-compute resolution labels for relationship conflicts, mirroring the
	// object path above. A relationship conflict used to match no case in
	// applyMerge's status switch and be dropped without a trace, while the
	// response still counted it as merged (#2042). Labelling it here (and
	// counting the ones the strategy cannot resolve as left for review) keeps
	// the dry-run plan, the accounting and the merge journal honest.
	relLeftForReview := 0
	leftForReviewRels := make([]map[string]any, 0)
	for _, sum := range relSummaries {
		if sum.Status != "conflict" {
			continue
		}
		src := sourceRels[sum.CanonicalID]
		tgt := targetRels[sum.CanonicalID]
		if src == nil || tgt == nil {
			// Defensive: a conflict means both sides exist, but a missing side
			// cannot be resolved by any strategy.
			if strategy == "block" {
				continue
			}
			sum.Resolution = "skipped"
			relLeftForReview++
			continue
		}
		resolution, resolvable := s.relationshipConflictResolution(ctx, strategy, src.Properties, tgt.Properties)
		sum.Resolution = resolution
		if resolution == "" {
			continue
		}
		if resolvable {
			resolvedCount++
			continue
		}
		relLeftForReview++
		entry := map[string]any{
			"canonical_id": sum.CanonicalID.String(),
			"status":       sum.Status,
			"resolution":   resolution,
			"type":         src.Type,
			"src_id":       src.SrcID.String(),
			"dst_id":       src.DstID.String(),
		}
		if len(sum.Conflicts) > 0 {
			entry["conflicts"] = sum.Conflicts
		}
		leftForReviewRels = append(leftForReviewRels, entry)
	}
	if relLeftForReview > 0 {
		leftForReview += relLeftForReview
		skippedCount += relLeftForReview
	}

	relSimilarCount := 0

	response := &BranchMergeResponse{
		TargetBranchID:                targetBranchID,
		SourceBranchID:                req.SourceBranchID,
		DryRun:                        !req.Execute,
		Policy:                        req.Policy,
		ConflictStrategy:              strategy,
		SimilarityEnabled:             settings.SimilarityEnabled,
		SimilarityThreshold:           settings.SimilarityThreshold,
		EmbeddingsPending:             embeddingsPending,
		TotalObjects:                  len(allCanonicalIDs),
		UnchangedCount:                unchangedCount,
		AddedCount:                    addedCount,
		FastForwardCount:              ffCount,
		DeletedCount:                  &deletedCount,
		ConflictCount:                 conflictCount,
		MergedCount:                   mergedCount,
		ResolvedCount:                 resolvedCount,
		SkippedCount:                  skippedCount,
		SimilarCount:                  similarCount,
		JudgeEnabled:                  judgeEnabled,
		JudgeCalls:                    judgeCalls,
		JudgeSameEntityCount:          judgeSame,
		JudgeDistinctCount:            judgeDistinct,
		LeftForReviewCount:            leftForReview,
		Objects:                       responseObjectSummaries,
		Truncated:                     truncated,
		HardLimit:                     &hardLimit,
		RelationshipsTotal:            intPtr(len(allRelCanonicalIDs)),
		RelationshipsUnchangedCount:   &relUnchanged,
		RelationshipsAddedCount:       &relAdded,
		RelationshipsFastForwardCount: &relFF,
		RelationshipsConflictCount:    &relConflict,
		RelationshipsSimilarCount:     &relSimilarCount,
		Relationships:                 responseRelSummaries,
	}

	// A block merge with a conflict applies nothing at all — it answers with the
	// conflict report so a caller can choose a strategy. The write-policy guard
	// must agree, or it would turn that report into 409 source_owned over a
	// written-on-nothing merge (#1701).
	appliesMerge := conflictCount == 0 && relConflict == 0 || strategy != "block"

	// A merge that would version a target object owned by an exclusive source is
	// refused before anything is written (#1701). A dry run still reports the
	// plan — previewing is how a caller discovers the conflict.
	if req.Execute && appliesMerge {
		if err := s.RefuseMergeOverExclusiveSourceObjects(ctx, projectID, strategy, settings.SimilarityAction, objectSummaries, targetObjects); err != nil {
			return nil, err
		}
	}

	// If execute is requested, apply merge transactionally.
	if req.Execute && appliesMerge {
		var reconcileLeft int
		appliedCount, err := s.applyMerge(ctx, projectID, targetBranchID, settings, objectSummaries, relSummaries, sourceObjects, targetObjects, sourceRels, targetRels, &reconcileLeft) //nolint:staticcheck
		if err != nil {
			return nil, fmt.Errorf("apply merge: %w", err)
		}
		// The reconcile pre-compute is optimistic (it cannot know whether the
		// wired reconciler will succeed), so a wired reconciler that errored or
		// hit the cap leaves objects for review that the pre-compute counted as
		// resolved. Correct the accounting so the branch is NOT closed over
		// those unmerged objects.
		if reconcileLeft > 0 {
			leftForReview += reconcileLeft
			resolvedCount -= reconcileLeft
			if resolvedCount < 0 {
				resolvedCount = 0
			}
			skippedCount += reconcileLeft
			response.LeftForReviewCount = leftForReview
			response.ResolvedCount = resolvedCount
			response.SkippedCount = skippedCount
		}
		response.Applied = true
		response.AppliedObjects = &appliedCount

		// A merge that landed everything is the point where a re-extraction's
		// output is authoritative on the target: supersede the rows the same
		// documents previously produced, keeping what this extraction re-produced
		// (#153). Best-effort — the merge is already committed. Relationship
		// conflicts the strategy resolved were written above and no longer block
		// this; the unresolved ones are part of leftForReview (#2042).
		if leftForReview == 0 {
			if n, err := s.SupersedeStaleAfterBranchMerge(ctx, projectID, targetBranchID, &req.SourceBranchID); err != nil {
				s.log.Warn("supersede stale derived rows after merge failed",
					slog.String("source_branch_id", req.SourceBranchID.String()),
					logger.Error(err))
			} else if n > 0 {
				s.log.Info("superseded stale rows derived from merged documents",
					slog.String("source_branch_id", req.SourceBranchID.String()),
					slog.Int("superseded", n))
			}
		}

		{
			relsMerged := 0
			if response.RelationshipsTotal != nil {
				// A conflict the strategy could not resolve stays on the source
				// branch; reporting it as merged is what made #2042 invisible.
				relsMerged = *response.RelationshipsTotal - relUnchanged - relLeftForReview
				if relsMerged < 0 {
					relsMerged = 0
				}
			}
			targetID := "main"
			if targetBranchID != nil {
				targetID = targetBranchID.String()
			}
			// Attribute the merge to the source branch so the event appears in that
			// branch's own journal history, alongside the objects it contained.
			mergeActorType, mergeActorID := actorFromContext(ctx, nil)
			s.logEvent(ctx, LogParams{
				ProjectID: projectID,
				BranchID:  &req.SourceBranchID,
				EventType: EventTypeMerge,
				ActorType: mergeActorType,
				ActorID:   mergeActorID,
				Metadata: map[string]any{
					"source_branch_id":                    req.SourceBranchID.String(),
					"target_branch_id":                    targetID,
					"policy":                              req.Policy,
					"objects_merged":                      appliedCount,
					"relationships_merged":                relsMerged,
					"relationships_conflict":              relConflict,
					"relationships_left_for_review_count": relLeftForReview,
					"left_for_review_relationships":       leftForReviewRels,
					"objects_added":                       addedCount,
					"objects_fast_forward":                ffCount,
					"objects_conflict":                    conflictCount,
					"objects_similar":                     similarCount,
					"left_for_review_count":               leftForReview,
					"left_for_review_objects":             leftForReviewObjs,
				},
			})
		}

		// Stamp the source branch as merged only when nothing was left for review.
		// A partial merge (leftForReview > 0, including relationship conflicts the
		// strategy could not resolve) keeps the branch open for a follow-up manual
		// merge.
		if s.branchStore != nil && leftForReview == 0 {
			if err := s.branchStore.SetMergedAt(ctx, req.SourceBranchID.String(), time.Now().UTC()); err != nil {
				s.log.Warn("failed to stamp branch merged_at",
					slog.String("branch_id", req.SourceBranchID.String()),
					slog.String("error", err.Error()))
			} else {
				// Report the close so the backlog merge can distinguish a branch
				// that left the backlog from one that merely applied part of its
				// output (#1844).
				response.SourceBranchMerged = true
			}
		}

		// Resolve review-ready notifications tied to this staging branch only when
		// the merge actually closed it (nothing left for review). A partial merge
		// keeps the branch open, so its review-ready
		// notification must remain visible until a follow-up merge completes.
		// Nil resolver is a no-op; failures are logged and must not fail the merge.
		if leftForReview == 0 && s.branchNotificationResolver != nil {
			if err := s.branchNotificationResolver.ResolveByBranch(ctx, projectID.String(), req.SourceBranchID.String()); err != nil {
				s.log.Warn("failed to resolve branch notifications on merge",
					slog.String("branch_id", req.SourceBranchID.String()),
					slog.String("error", err.Error()))
			}
		}
	}

	return response, nil
}

// applyMerge executes the merge inside a single database transaction.
// It clones "added" objects/relationships onto the target branch, creates
// new versions for "fast_forward" objects, and absorbs "similar" objects
// into existing target entities per the similarity action in settings.
// Returns the total number of objects+relationships written. When reconcileLeft
// is non-nil, it is set to the number of "reconcile" conflicts that fell back
// all the way to preserve_target (a residual conflict with undeterminable
// recency after the reconciler was unavailable, errored or hit the per-run cap)
// but were NOT already counted as left-for-review by the pre-compute pass, so
// the caller can correct the left-for-review accounting.
func (s *Service) applyMerge(
	ctx context.Context,
	projectID uuid.UUID,
	targetBranchID *uuid.UUID,
	settings mergeSettings,
	objectSummaries []*BranchMergeObjectSummary,
	relSummaries []*BranchMergeRelationshipSummary,
	sourceObjects map[uuid.UUID]*BranchObjectHead,
	targetObjects map[uuid.UUID]*BranchObjectHead,
	sourceRels map[uuid.UUID]*BranchRelationshipHead,
	targetRels map[uuid.UUID]*BranchRelationshipHead,
	reconcileLeft *int,
) (int, error) {
	strategy := settings.CanonicalConflictAction
	tx, err := s.repo.BeginTx(ctx)
	if err != nil {
		return 0, fmt.Errorf("begin transaction: %w", err)
	}
	defer s.rollbackTx(tx)

	// canonicalIDMap maps source canonical IDs → target canonical IDs for
	// objects that are "added" (new on source, don't exist on target yet).
	// Used to remap relationship endpoints when both endpoints are new.
	canonicalIDMap := make(map[uuid.UUID]uuid.UUID)

	// Collect object IDs that need embedding after the transaction commits.
	// Using a slice instead of defer-in-loop avoids accumulating N deferred
	// calls and ensures embedding is only triggered on successful commit.
	var embeddingIDs []string
	// Collect relationship IDs for embedding enqueue after commit.
	var relEmbeddingIDs []string

	appliedCount := 0

	// Reconcile bookkeeping: the per-run cap on ConflictReconciler calls, and the
	// running count of calls made this merge. Conflicts past the cap fall back to
	// deterministic newest-wins (latest extraction survives) rather than being
	// parked for review.
	reconcileCap := settings.ReconcileMaxPerRun
	if reconcileCap <= 0 {
		reconcileCap = defaultReconcileMaxPerRun
	}
	reconcileCalls := 0
	reconcileLeftCount := 0

	// ── Objects ──────────────────────────────────────────────────────────────

	for _, summary := range objectSummaries {
		cid := summary.CanonicalID

		switch summary.Status {
		case "added":
			src := sourceObjects[cid]
			if src == nil {
				continue
			}
			labels := src.Labels
			if labels == nil {
				labels = []string{}
			}
			props := src.Properties
			if props == nil {
				props = map[string]any{}
			}
			newCanonicalID := uuid.New()
			clone := &GraphObject{
				ID:              uuid.New(),
				CanonicalID:     newCanonicalID,
				ProjectID:       projectID,
				BranchID:        targetBranchID,
				Version:         1,
				Type:            src.Type,
				Name:            src.Name,
				Key:             src.Key,
				Status:          src.Status,
				Namespace:       src.Namespace,
				Labels:          labels,
				Properties:      props,
				ExtractionJobID: src.ExtractionJobID,
				ActorType:       src.ActorType,
				ActorID:         src.ActorID,
				// A clone is a copy: keep the source's class and owner so a
				// merged object is not silently re-classed as synthesized.
				DataClass:     src.DataClass,
				OwnerSourceID: src.OwnerSourceID,
			}
			clone.ContentHash = computeContentHash(clone.Properties, clone.Status, clone.Key, clone.Labels)
			now := time.Now()
			clone.CreatedAt = now
			clone.UpdatedAt = now
			// This path inserts directly rather than through insertGraphObject, so
			// it has to stamp the row itself: the credential and run describe the
			// merge that produced it (#2376).
			applyWriteStampFromContext(ctx, clone)

			res, err := tx.NewInsert().Model(clone).On("CONFLICT DO NOTHING").Returning("id").Exec(ctx)
			if err != nil {
				return 0, fmt.Errorf("clone object %s: %w", cid, err)
			}
			// If the object already exists on the target (e.g. previously merged
			// under a different canonical ID), the insert is silently skipped.
			if n, _ := res.RowsAffected(); n > 0 {
				canonicalIDMap[cid] = newCanonicalID
				appliedCount++
				// Collect for batch embedding enqueue after commit (use physical version ID,
				// not canonical ID — graph_embedding_jobs.object_id FK references graph_objects.id).
				embeddingIDs = append(embeddingIDs, clone.ID.String())
				if err := s.unionMergeContributions(ctx, tx.Tx, projectID, ContributionSubjectObject,
					[]uuid.UUID{src.ID}, clone.ID, clone.BranchID); err != nil {
					return 0, fmt.Errorf("clone object %s: %w", cid, err)
				}
				if err := s.markMergedOutcomes(ctx, tx.Tx, projectID, ContributionSubjectObject, clone.ID, clone.CanonicalID); err != nil {
					return 0, fmt.Errorf("clone object %s: merged outcome: %w", cid, err)
				}

				// Stamp the merge ledger on the source object so future merges/diffs
				// recognize it as already merged instead of "added".
				if _, err := tx.NewUpdate().
					Model((*GraphObject)(nil)).
					Set("merged_to_canonical_id = ?", newCanonicalID).
					Where("id = ?", src.ID).
					Exec(ctx); err != nil {
					return 0, fmt.Errorf("stamp merged_to on object %s: %w", cid, err)
				}
			}

		case "merged":
			// A prior merge pass of this branch already cloned the object onto the
			// target and stamped the ledger pointer on the source row, so there is
			// nothing to write here. Record the mapping anyway: a relationship
			// cloned in THIS pass still carries the source row's branch-local
			// endpoint, and without a mapping it would land on the target pointing
			// at a canonical that branch cannot read (#2037).
			if src := sourceObjects[cid]; src != nil && src.MergedToCanonicalID != nil {
				canonicalIDMap[cid] = *src.MergedToCanonicalID
			}

		case "fast_forward":
			src := sourceObjects[cid]
			if src == nil {
				continue
			}
			// An exact-key same-entity fast-forward targets a DIFFERENT canonical
			// (the target's), not the source's. Resolve that canonical so the
			// target head is read across the canonical boundary.
			targetCanonical := cid
			if summary.SameEntityTargetID != nil {
				targetCanonical = *summary.SameEntityTargetID
			}
			// Fetch the current HEAD on the target branch to use as prevHead
			prevHead, err := s.repo.GetHeadByCanonicalID(ctx, tx, projectID, targetCanonical, targetBranchID)
			if err != nil {
				return 0, fmt.Errorf("get target head for fast-forward %s: %w", cid, err)
			}
			// An exact-key re-extraction that produced identical content is a pure
			// duplicate: record the canonical mapping and mark the source merged,
			// but do not mint a redundant version on the target.
			if summary.SameEntityTargetID != nil &&
				bytesEqual(src.ContentHash, prevHead.ContentHash) && namesEqual(src.Name, prevHead.Name) {
				if err := s.stampSourceMerged(ctx, tx.Tx, src.ID, targetCanonical); err != nil {
					return 0, fmt.Errorf("same-entity dedup object %s: %w", cid, err)
				}
				canonicalIDMap[cid] = targetCanonical
				continue
			}
			labels := src.Labels
			if summary.SameEntityTargetID != nil {
				// A re-extraction that matches an existing entity must not drop a
				// human-curated label: union the target's curated labels with the
				// source's. Ordinary fast-forwards keep replace semantics so a
				// branch's explicit label edits still apply.
				labels = unionLabels(prevHead.Labels, src.Labels)
			}
			if labels == nil {
				labels = []string{}
			}
			// Provenance is exempt from property policy: union the source's
			// provenance with the target head's so a fast-forward never drops
			// prior sources from other documents.
			props := mergeProvenanceProps(prevHead.Properties, src.Properties)
			// Description is non-conflicting and newest-wins (L3): a description-
			// only re-extraction fast-forwards here, so carry the newer side's
			// description rather than whichever side happened to overlay.
			s.applyNewestDescription(ctx, props, src.Properties, prevHead.Properties, src.ExtractionJobID, prevHead.ExtractionJobID)
			// Preserve target status unless overwrite strategy — fast_forward may
			// differ only in status (target has a user-set status we must not stomp).
			targetStatus := src.Status
			if strategy != "overwrite" && prevHead.Status != nil {
				targetStatus = prevHead.Status
			}
			mergedClass, mergedOwner, ownerErr := resolveMergedOwner(
				src.DataClass, src.OwnerSourceID, prevHead.DataClass, prevHead.OwnerSourceID)
			if ownerErr != nil {
				return 0, fmt.Errorf("fast-forward object %s: %w", cid, ownerErr)
			}
			newVersion := &GraphObject{
				Type:       prevHead.Type,
				Name:       src.Name,
				Key:        src.Key,
				Status:     targetStatus,
				Namespace:  src.Namespace,
				Labels:     labels,
				Properties: props,
				ProjectID:  projectID,
				BranchID:   targetBranchID,
				// Carry the staging source's provenance so the merged version stays
				// attributable to the source document (not the target head's job).
				ExtractionJobID: src.ExtractionJobID,
				// Carry the source row's actor so a fast-forward clone is not actor-less.
				ActorType: src.ActorType,
				ActorID:   src.ActorID,
				// Ownership resolves the same way it does for a conflict: a
				// fast-forward must not silently hand a target object owned by one
				// source to a different source (#2376).
				DataClass:     mergedClass,
				OwnerSourceID: mergedOwner,
			}
			if err := s.repo.CreateVersion(ctx, tx.Tx, prevHead, newVersion); err != nil {
				return 0, fmt.Errorf("fast-forward object %s: %w", cid, err)
			}
			if err := s.unionMergeContributions(ctx, tx.Tx, projectID, ContributionSubjectObject,
				[]uuid.UUID{src.ID, prevHead.ID}, newVersion.ID, newVersion.BranchID); err != nil {
				return 0, fmt.Errorf("fast-forward object %s: %w", cid, err)
			}
			if err := s.markMergedOutcomes(ctx, tx.Tx, projectID, ContributionSubjectObject, newVersion.ID, newVersion.CanonicalID); err != nil {
				return 0, fmt.Errorf("fast-forward object %s: merged outcome: %w", cid, err)
			}
			appliedCount++
			// Use physical version ID — graph_embedding_jobs.object_id FK references graph_objects.id.
			embeddingIDs = append(embeddingIDs, newVersion.ID.String())
			if summary.SameEntityTargetID != nil {
				if err := s.stampSourceMerged(ctx, tx.Tx, src.ID, targetCanonical); err != nil {
					return 0, fmt.Errorf("mark same-entity source merged %s: %w", cid, err)
				}
				canonicalIDMap[cid] = targetCanonical
			}

		case "conflict":
			if strategy == "preserve_target" {
				// Skip — target object is kept as-is, nothing to write. Identical to
				// a same-canonical conflict under preserve_target: the source's
				// conflicting changes are discarded and it is left for review, so no
				// duplicate canonical is created on the target.
				continue
			}
			src := sourceObjects[cid]
			if src == nil {
				continue
			}
			// An exact-key same-entity conflict targets a DIFFERENT canonical
			// (the target's), not the source's. Resolve that canonical so the
			// target head is read across the canonical boundary.
			targetCanonical := cid
			if summary.SameEntityTargetID != nil {
				targetCanonical = *summary.SameEntityTargetID
			}
			prevHead, err := s.repo.GetHeadByCanonicalID(ctx, tx, projectID, targetCanonical, targetBranchID)
			if err != nil {
				return 0, fmt.Errorf("get target head for conflict %s: %w", cid, err)
			}
			var mergedProps map[string]any
			var mergeResolution string
			var enrichedKeys []string
			var sourceWins bool
			// Reconcile audit marker: recorded in the change_summary when the
			// reconciler resolved this object.
			var reconcileModel string
			var reconcileKeys []string
			switch strategy {
			case "overwrite":
				// Source wins all conflicting keys.
				mergedProps = mergeProps(prevHead.Properties, src.Properties)
				mergeResolution = "overwritten"
				sourceWins = true
			case "newest":
				// Deterministic newest-wins resolution: whichever side's
				// extraction is more recent takes the conflicting keys. Recency
				// is the max `_sources[].extracted_at`; equal stamps fall back
				// to the producing jobs' enqueue time (created_at), and only a
				// still-undeterminable recency is left on the target for
				// review, exactly like preserve_target. L0/L3 have already
				// stripped provenance and description from the conflict set, so
				// what reaches here is a genuine value disagreement.
				switch s.compareRecency(ctx, src.Properties, prevHead.Properties, src.ExtractionJobID, prevHead.ExtractionJobID) {
				case -1: // source newer — source wins, like overwrite
					mergedProps = mergeProps(prevHead.Properties, src.Properties)
					mergeResolution = "newest_source"
					sourceWins = true
					enrichedKeys = append(enrichedKeys, summary.Conflicts...)
					summary.EnrichedKeys = enrichedKeys
				case 1: // target newer — target wins, like enrich
					mergedProps = mergeProps(src.Properties, prevHead.Properties)
					mergeResolution = "newest_target"
				default: // tie / undeterminable — leave for review
					continue
				}
			case "reconcile":
				// Deterministic-first: build the union of non-conflicting keys
				// (target wins on a tie). Provenance union (L0) and newest-wins
				// description (L3) are applied by the shared post-switch code
				// below, exactly like the other strategies. Only the residual
				// genuinely conflicting keys (after case/whitespace
				// normalisation) reach the reconciler.
				base := mergeProps(src.Properties, prevHead.Properties)

				residual := findConflictingPaths(src.Properties, prevHead.Properties)
				if len(residual) == 0 {
					// No genuine conflict after normalisation — write the
					// deterministic result, no model call.
					mergedProps = base
					mergeResolution = "reconciled"
					break
				}

				// A missing/failed reconciler or an exhausted per-run cap must not
				// strand the data: fall back to deterministic newest-wins (latest
				// extraction survives), so the branch still converges. Only when
				// recency is itself undeterminable (a tie or no timestamps) does
				// the object stay on the target for review.
				var useNewestFallback bool
				if s.conflictReconciler != nil && reconcileCalls < reconcileCap {
					// Count the attempt (success OR failure) toward the per-run
					// cap so repeated errored responses cannot exceed the
					// documented spend bound.
					reconcileCalls++
					reconciled, model, err := s.reconcileResidual(ctx, projectID, prevHead.Type, src.Properties, prevHead.Properties, residual)
					if err != nil {
						s.log.Warn("reconcile: reconciler failed, falling back to newest",
							slog.String("canonical_id", cid.String()),
							slog.String("type", prevHead.Type),
							logger.Error(err))
						useNewestFallback = true
					} else {
						for key, v := range reconciled {
							base[key] = v
						}
						mergedProps = base
						mergeResolution = "reconciled"
						reconcileModel = model
						for _, path := range residual {
							reconcileKeys = append(reconcileKeys, strings.TrimPrefix(path, "/"))
						}
						sort.Strings(reconcileKeys)
					}
				} else {
					useNewestFallback = true
				}

				if useNewestFallback {
					// Deterministic newest-wins, mirroring the "newest" strategy:
					// source-newer wins (like overwrite), target-newer wins (like
					// enrich). A tie is the last resort: preserve_target.
					switch s.compareRecency(ctx, src.Properties, prevHead.Properties, src.ExtractionJobID, prevHead.ExtractionJobID) {
					case -1: // source newer — source wins, like overwrite
						mergedProps = mergeProps(prevHead.Properties, src.Properties)
						mergeResolution = "reconcile_fallback_newest"
						sourceWins = true
						summary.Resolution = "reconcile_fallback_newest"
					case 1: // target newer — target wins, like enrich
						mergedProps = mergeProps(src.Properties, prevHead.Properties)
						mergeResolution = "reconcile_fallback_newest"
						summary.Resolution = "reconcile_fallback_newest"
					default: // tie / undeterminable — preserve_target (last resort)
						// Only a wired reconciler would have been optimistically
						// counted as resolved by the pre-compute pass; without one
						// the pre-compute already counted this as left-for-review.
						if s.conflictReconciler != nil {
							reconcileLeftCount++
						}
						summary.Resolution = "skipped"
						continue
					}
				}
			default: // "enrich"
				// Target wins same keys; source adds new keys only.
				mergedProps = mergeProps(src.Properties, prevHead.Properties)
				mergeResolution = "enriched"
				// Collect keys that came from source (keys in src not in target).
				for k := range src.Properties {
					if _, exists := prevHead.Properties[k]; !exists {
						enrichedKeys = append(enrichedKeys, k)
					}
				}
			}
			// Provenance is exempt from policy: union the target and source
			// provenance onto the merged result so conflict resolution never
			// drops sources from either side.
			mergedProps = applyProvenanceUnion(mergedProps, prevHead.Properties, src.Properties)
			// Description is non-conflicting and newest-wins (L3): the newer
			// side's description survives regardless of the conflict strategy.
			s.applyNewestDescription(ctx, mergedProps, src.Properties, prevHead.Properties, src.ExtractionJobID, prevHead.ExtractionJobID)
			// Status/name/labels come from the winning side.
			resolvedStatus := prevHead.Status
			resolvedName := prevHead.Name
			labels := prevHead.Labels
			if sourceWins {
				resolvedStatus = src.Status
				resolvedName = src.Name
				labels = src.Labels
			}
			if labels == nil {
				labels = []string{}
			}
			// Build change_summary provenance.
			changeSummary := map[string]any{
				"source":     "merge",
				"strategy":   strategy,
				"resolution": mergeResolution,
			}
			if len(enrichedKeys) > 0 {
				if strategy == "newest" {
					changeSummary["overwritten_keys"] = enrichedKeys
				} else {
					changeSummary["enriched_keys"] = enrichedKeys
				}
			}
			if mergeResolution == "reconciled" && len(reconcileKeys) > 0 {
				changeSummary["_reconciled"] = map[string]any{
					"model": reconcileModel,
					"keys":  reconcileKeys,
				}
			}
			mergedClass, mergedOwner, ownerErr := resolveMergedOwner(src.DataClass, src.OwnerSourceID, prevHead.DataClass, prevHead.OwnerSourceID)
			if ownerErr != nil {
				return 0, fmt.Errorf("conflict-resolve object %s: %w", cid, ownerErr)
			}
			namespace := src.Namespace
			if strategy == "newest" {
				// Namespace is part of the object's natural identity; a drift
				// resolution must not move the entity between namespaces.
				namespace = prevHead.Namespace
			}
			newVersion := &GraphObject{
				Type:          prevHead.Type,
				Name:          resolvedName,
				Key:           prevHead.Key,
				Status:        resolvedStatus,
				Namespace:     namespace,
				Labels:        labels,
				Properties:    mergedProps,
				ProjectID:     projectID,
				BranchID:      targetBranchID,
				ChangeSummary: changeSummary,
				// Carry the staging source's provenance so the merged version stays
				// attributable to the source document (not the target head's job).
				ExtractionJobID: src.ExtractionJobID,
				// Carry the source row's actor so a conflict-resolved version is
				// not silently downgraded to user+NULL.
				ActorType: src.ActorType,
				ActorID:   src.ActorID,
				// Owner survives the merge; two source-owned objects from
				// different sources are refused above.
				DataClass:     mergedClass,
				OwnerSourceID: mergedOwner,
			}
			if err := s.repo.CreateVersion(ctx, tx.Tx, prevHead, newVersion); err != nil {
				return 0, fmt.Errorf("conflict-resolve object %s: %w", cid, err)
			}
			if err := s.unionMergeContributions(ctx, tx.Tx, projectID, ContributionSubjectObject,
				[]uuid.UUID{src.ID, prevHead.ID}, newVersion.ID, newVersion.BranchID); err != nil {
				return 0, fmt.Errorf("conflict-resolve object %s: %w", cid, err)
			}
			if err := s.markMergedOutcomes(ctx, tx.Tx, projectID, ContributionSubjectObject, newVersion.ID, newVersion.CanonicalID); err != nil {
				return 0, fmt.Errorf("conflict-resolve object %s: merged outcome: %w", cid, err)
			}
			appliedCount++
			// Use physical version ID — graph_embedding_jobs.object_id FK references graph_objects.id.
			embeddingIDs = append(embeddingIDs, newVersion.ID.String())
			if summary.SameEntityTargetID != nil {
				if err := s.stampSourceMerged(ctx, tx.Tx, src.ID, targetCanonical); err != nil {
					return 0, fmt.Errorf("mark same-entity source merged %s: %w", cid, err)
				}
				canonicalIDMap[cid] = targetCanonical
			}

		case "deleted":
			// Soft delete on target branch
			targetHead, err := s.repo.GetHeadByCanonicalID(ctx, tx, projectID, summary.CanonicalID, targetBranchID)
			if err != nil {
				return 0, fmt.Errorf("get target head for delete %s: %w", summary.CanonicalID, err)
			}
			delActorType, delActorID := actorFromContext(ctx, nil)
			if err := s.repo.SoftDelete(ctx, tx.Tx, targetHead, delActorType, delActorID, nil); err != nil {
				return 0, fmt.Errorf("delete object %s: %w", summary.CanonicalID, err)
			}
			appliedCount++

		case "similar":
			// A semantically similar target object was found. A confident
			// same-entity judge verdict overrides the preset's action; otherwise
			// "suggest" policy leaves the object on the staging branch (no write
			// to target), and all other policies absorb the source object into
			// the existing target entity.
			similarityAction := similarityActionForSummary(summary, settings.SimilarityAction)
			if similarityAction == "suggest" || similarityAction == "" {
				// Flag for human review — no structural change.
				continue
			}
			if summary.SimilarTargetID == nil {
				continue // safety: no target ID recorded
			}
			src := sourceObjects[cid]
			if src == nil {
				continue
			}
			// Load the live target HEAD by canonical_id.
			existingTarget, err := s.repo.GetHeadByCanonicalID(ctx, tx, projectID, *summary.SimilarTargetID, targetBranchID)
			if err != nil {
				s.log.Warn("similar: cannot load target head, falling back to add",
					slog.String("target_canonical_id", summary.SimilarTargetID.String()),
					logger.Error(err))
				// Fall through to treat as added.
				continue
			}

			// Merge properties per policy.
			mergedProps, changedKeys := applyPropsPolicy(src.Properties, existingTarget.Properties, similarityAction)
			summary.EnrichedKeys = changedKeys
			summary.Resolution = "absorbed-" + similarityAction

			// Provenance is exempt from policy: union the target and source
			// provenance so absorbing a similar entity retains both documents'
			// sources, and force a version write when only provenance changed.
			provChanged := provenanceKeysChanged(existingTarget.Properties, existingTarget.Properties, src.Properties)
			mergedProps = applyProvenanceUnion(mergedProps, existingTarget.Properties, src.Properties)
			// Description is non-conflicting and newest-wins (L3), even when the
			// object was absorbed by similarity.
			s.applyNewestDescription(ctx, mergedProps, src.Properties, existingTarget.Properties, src.ExtractionJobID, existingTarget.ExtractionJobID)

			// Only write a new version if something actually changed.
			if len(changedKeys) > 0 || provChanged {
				absorbedClass, absorbedOwner, ownerErr := resolveMergedOwner(src.DataClass, src.OwnerSourceID, existingTarget.DataClass, existingTarget.OwnerSourceID)
				if ownerErr != nil {
					return 0, fmt.Errorf("absorb similar object %s: %w", cid, ownerErr)
				}
				changeSummary := map[string]any{
					"source":           "similarity-merge",
					"similarity_score": summary.SimilarityScore,
					"action":           similarityAction,
					"enriched_keys":    changedKeys,
				}
				if summary.JudgeVerdict != nil {
					changeSummary["judge"] = summary.JudgeVerdict
				}
				newVersion := &GraphObject{
					Type:          existingTarget.Type,
					Name:          existingTarget.Name,
					Key:           existingTarget.Key,
					Status:        existingTarget.Status,
					Namespace:     existingTarget.Namespace,
					Labels:        existingTarget.Labels,
					Properties:    mergedProps,
					ProjectID:     projectID,
					BranchID:      targetBranchID,
					ChangeSummary: changeSummary,
					// Carry the staging source's provenance so the absorbed version
					// stays attributable to the source document.
					ExtractionJobID: src.ExtractionJobID,
					// Carry the source row's actor so a similarity-absorbed version
					// is not silently downgraded to user+NULL.
					ActorType: src.ActorType,
					ActorID:   src.ActorID,
					// Absorbing keeps the owner decision consistent with the
					// conflict path: two source-owned objects from different
					// sources are refused rather than silently adopted.
					DataClass:     absorbedClass,
					OwnerSourceID: absorbedOwner,
				}
				if err := s.repo.CreateVersion(ctx, tx.Tx, existingTarget, newVersion); err != nil {
					return 0, fmt.Errorf("absorb similar object %s into %s: %w", cid, *summary.SimilarTargetID, err)
				}
				if err := s.unionMergeContributions(ctx, tx.Tx, projectID, ContributionSubjectObject,
					[]uuid.UUID{src.ID, existingTarget.ID}, newVersion.ID, newVersion.BranchID); err != nil {
					return 0, fmt.Errorf("absorb similar object %s into %s: %w", cid, *summary.SimilarTargetID, err)
				}
				if err := s.markMergedOutcomes(ctx, tx.Tx, projectID, ContributionSubjectObject, newVersion.ID, newVersion.CanonicalID); err != nil {
					return 0, fmt.Errorf("absorb similar object %s into %s: merged outcome: %w", cid, *summary.SimilarTargetID, err)
				}
				appliedCount++
				embeddingIDs = append(embeddingIDs, newVersion.ID.String())
			}

			// Map source canonical_id → existing target canonical_id so relationships
			// referencing the source entity are remapped to the merged target.
			canonicalIDMap[cid] = *summary.SimilarTargetID
		}
	}

	// ── Relationships ─────────────────────────────────────────────────────────
	//
	// Endpoints are canonical ids, and a re-merge of the same branch can carry an
	// endpoint a previous pass already absorbed into a target canonical — that
	// source object's status is then "merged", which writes no object, so
	// canonicalIDMap only covers this pass's own decisions. Resolve every
	// endpoint of a relationship this pass will clone against the target
	// branch's live canonicals, so the clone never lands pointing at an entity
	// the target cannot read (#2037).
	endpointIDs := make(map[uuid.UUID]struct{}, 2*len(relSummaries))
	addEndpoint := func(id uuid.UUID) {
		if id != uuid.Nil {
			endpointIDs[id] = struct{}{}
		}
	}
	for _, summary := range relSummaries {
		if summary.Status != "added" {
			continue
		}
		if src := sourceRels[summary.CanonicalID]; src != nil {
			addEndpoint(src.SrcID)
			addEndpoint(src.DstID)
		}
	}
	for _, mapped := range canonicalIDMap {
		addEndpoint(mapped)
	}
	endpointIDsList := make([]uuid.UUID, 0, len(endpointIDs))
	for id := range endpointIDs {
		endpointIDsList = append(endpointIDsList, id)
	}
	resolvedEndpoints, err := s.repo.ResolveCanonicalIDsOnBranch(ctx, tx.Tx, projectID, targetBranchID, endpointIDsList)
	if err != nil {
		return 0, fmt.Errorf("resolve relationship endpoints: %w", err)
	}
	resolveEndpoint := func(id uuid.UUID) uuid.UUID {
		if mapped, ok := canonicalIDMap[id]; ok {
			id = mapped
		}
		if resolved, ok := resolvedEndpoints[id]; ok {
			id = resolved
		}
		return id
	}

	for _, summary := range relSummaries {
		cid := summary.CanonicalID

		switch summary.Status {
		case "added":
			src := sourceRels[cid]
			if src == nil {
				continue
			}
			props := src.Properties
			if props == nil {
				props = map[string]any{}
			}
			// Remap src/dst canonical IDs if they were added or absorbed in this
			// merge, then follow the merge ledger for an endpoint that has no live
			// HEAD on the target branch (a prior merge pass of this branch, or a
			// later consolidation, may already have absorbed it).
			srcID := resolveEndpoint(src.SrcID)
			dstID := resolveEndpoint(src.DstID)

			// Similarity probe for relationships (when similarity is enabled).
			// After endpoint remapping, check if an equivalent relationship already
			// exists in the target with the same src/dst (possibly absorbed from source entities).
			if settings.SimilarityEnabled && settings.SimilarityAction != "suggest" {
				vec, vecErr := s.repo.GetBranchRelationshipEmbedding(ctx, src.ID)
				if vecErr == nil && len(vec) > 0 {
					maxDist := float32(1.0) - settings.SimilarityThreshold
					similarRel, dist, simErr := s.repo.FindSimilarRelationshipInBranch(
						ctx, projectID, targetBranchID, srcID, dstID, src.Type, vec, nil, maxDist)
					if simErr == nil && similarRel != nil {
						// Similar rel exists — merge properties into it instead of creating new.
						mergedRelProps, relChangedKeys := applyPropsPolicy(props, similarRel.Properties, settings.SimilarityAction)
						if len(relChangedKeys) > 0 {
							newRelVersion := &GraphRelationship{
								Properties: mergedRelProps,
								BranchID:   targetBranchID,
								ProjectID:  projectID,
								Label:      similarRel.Label,
								Weight:     similarRel.Weight,
								ChangeSummary: map[string]any{
									"source":           "similarity-merge",
									"similarity_score": 1.0 - dist,
								},
								// Carry the source row's actor so a similarity-merged
								// relationship is not actor-less.
								ActorType: src.ActorType,
								ActorID:   src.ActorID,
							}
							if err := s.repo.CreateRelationshipVersion(ctx, tx.Tx, similarRel, newRelVersion); err != nil {
								s.log.Warn("similar rel: failed to merge, will create new", logger.Error(err))
							} else {
								if err := s.unionMergeContributions(ctx, tx.Tx, projectID, ContributionSubjectRelationship,
									[]uuid.UUID{src.ID, similarRel.ID}, newRelVersion.ID, newRelVersion.BranchID); err != nil {
									s.log.Warn("similar rel: failed to copy contributions", logger.Error(err))
								} else {
									if err := s.markMergedOutcomes(ctx, tx.Tx, projectID, ContributionSubjectRelationship, newRelVersion.ID, similarRel.CanonicalID); err != nil {
										// Unlike the contribution copy above, this is
										// the decision record: commit the merge
										// without it and the source is never told
										// it moved. Fail the transaction, as every
										// other merge site does.
										return 0, fmt.Errorf("absorb similar relationship %s into %s: merged outcome: %w", cid, similarRel.CanonicalID, err)
									}
									appliedCount++
									relEmbeddingIDs = append(relEmbeddingIDs, newRelVersion.ID.String())
									continue // absorbed — skip create below
								}
							}
						} else {
							continue // identical — no-op
						}
					}
				}
			}

			rel := &GraphRelationship{
				ID:          uuid.New(),
				CanonicalID: uuid.New(),
				ProjectID:   projectID,
				BranchID:    targetBranchID,
				Version:     1,
				Type:        src.Type,
				SrcID:       srcID,
				DstID:       dstID,
				Properties:  props,
				Namespace:   src.Namespace,
				ActorType:   src.ActorType,
				ActorID:     src.ActorID,
			}
			rel.ContentHash = computeContentHash(rel.Properties, nil, nil, nil)
			rel.CreatedAt = time.Now()
			// Direct insert, so the merge's credential and run have to be stamped
			// here; every other merge path writes through the repository helpers.
			applyRelationshipWriteStampFromContext(ctx, rel)

			// A HEAD on the destination key — live or tombstoned — means the target
			// already has this edge and the clone must not be inserted. The relaxed
			// head indexes (00354) no longer make a tombstoned HEAD a conflict, so
			// without this probe the clone would resurrect an edge the target
			// deliberately deleted as a second version chain.
			occupied, err := s.repo.relationshipHeadExists(ctx, tx.Tx, projectID, targetBranchID, rel.Type, rel.SrcID, rel.DstID)
			if err != nil {
				return 0, fmt.Errorf("clone relationship %s: check head: %w", cid, err)
			}
			if occupied {
				continue
			}

			res, err := tx.NewInsert().Model(rel).On("CONFLICT DO NOTHING").Returning("").Exec(ctx)
			if err != nil {
				return 0, fmt.Errorf("clone relationship %s: %w", cid, err)
			}
			// As on the object path: a conflict means the relationship already
			// exists on the target (a concurrent insert won the race) and nothing
			// was inserted, so there is no new version row to attribute a
			// contribution to.
			if n, _ := res.RowsAffected(); n == 0 {
				continue
			}
			if err := s.unionMergeContributions(ctx, tx.Tx, projectID, ContributionSubjectRelationship,
				[]uuid.UUID{src.ID}, rel.ID, rel.BranchID); err != nil {
				return 0, fmt.Errorf("clone relationship %s: %w", cid, err)
			}
			if err := s.markMergedOutcomes(ctx, tx.Tx, projectID, ContributionSubjectRelationship, rel.ID, rel.CanonicalID); err != nil {
				return 0, fmt.Errorf("clone relationship %s: merged outcome: %w", cid, err)
			}
			appliedCount++
			relEmbeddingIDs = append(relEmbeddingIDs, rel.ID.String())

		case "conflict":
			// Mirror the object conflict path: resolve the conflicting edge
			// under the configured strategy and version it on the target, or
			// leave it on the source branch for review. It used to match no
			// case here and vanish while the response still reported it as
			// merged (#2042).
			src := sourceRels[cid]
			if src == nil {
				continue
			}
			prevHead, err := s.repo.GetRelationshipHeadByCanonicalID(ctx, projectID, cid, targetBranchID)
			if err != nil {
				return 0, fmt.Errorf("get target rel head for conflict %s: %w", cid, err)
			}
			mergedRelProps, resolution, ok := s.resolveRelationshipConflict(ctx, strategy, src.Properties, prevHead.Properties)
			if !ok {
				summary.Resolution = resolution
				continue
			}
			summary.Resolution = resolution
			// Provenance is exempt from policy on relationships too: union
			// the target and source provenance so resolution never drops
			// sources from either side.
			mergedRelProps = applyProvenanceUnion(mergedRelProps, prevHead.Properties, src.Properties)
			changeSummary := map[string]any{
				"source":     "merge",
				"strategy":   strategy,
				"resolution": resolution,
			}
			if len(summary.Conflicts) > 0 {
				changeSummary["conflicts"] = summary.Conflicts
			}
			newVersion := &GraphRelationship{
				Properties:    mergedRelProps,
				BranchID:      targetBranchID,
				ProjectID:     projectID,
				Label:         prevHead.Label,
				Weight:        prevHead.Weight,
				ChangeSummary: changeSummary,
				// Carry the source row's actor so a resolved relationship
				// version is not actor-less.
				ActorType: src.ActorType,
				ActorID:   src.ActorID,
			}
			if err := s.repo.CreateRelationshipVersion(ctx, tx.Tx, prevHead, newVersion); err != nil {
				return 0, fmt.Errorf("conflict-resolve relationship %s: %w", cid, err)
			}
			if err := s.unionMergeContributions(ctx, tx.Tx, projectID, ContributionSubjectRelationship,
				[]uuid.UUID{src.ID, prevHead.ID}, newVersion.ID, newVersion.BranchID); err != nil {
				return 0, fmt.Errorf("conflict-resolve relationship %s: %w", cid, err)
			}
			if err := s.markMergedOutcomes(ctx, tx.Tx, projectID, ContributionSubjectRelationship, newVersion.ID, prevHead.CanonicalID); err != nil {
				return 0, fmt.Errorf("conflict-resolve relationship %s: merged outcome: %w", cid, err)
			}
			appliedCount++
			relEmbeddingIDs = append(relEmbeddingIDs, newVersion.ID.String())

		case "fast_forward":
			src := sourceRels[cid]
			if src == nil {
				continue
			}
			// Resolve the target branch's own HEAD. A branch-less lookup is
			// main-preferring (#1247), so using it here would fast-forward the
			// main relationship even when the merge target is a named branch.
			prevHead, err := s.repo.GetRelationshipHeadByCanonicalID(ctx, projectID, cid, targetBranchID)
			if err != nil {
				return 0, fmt.Errorf("get target rel head for fast-forward %s: %w", cid, err)
			}
			props := src.Properties
			if props == nil {
				props = map[string]any{}
			}
			newVersion := &GraphRelationship{
				Properties: props,
				BranchID:   targetBranchID,
				ProjectID:  projectID,
				// Carry the source row's actor so a fast-forward relationship clone is not actor-less.
				ActorType: src.ActorType,
				ActorID:   src.ActorID,
			}
			if err := s.repo.CreateRelationshipVersion(ctx, tx.Tx, prevHead, newVersion); err != nil {
				return 0, fmt.Errorf("fast-forward relationship %s: %w", cid, err)
			}
			if err := s.unionMergeContributions(ctx, tx.Tx, projectID, ContributionSubjectRelationship,
				[]uuid.UUID{src.ID, prevHead.ID}, newVersion.ID, newVersion.BranchID); err != nil {
				return 0, fmt.Errorf("fast-forward relationship %s: %w", cid, err)
			}
			if err := s.markMergedOutcomes(ctx, tx.Tx, projectID, ContributionSubjectRelationship, newVersion.ID, prevHead.CanonicalID); err != nil {
				return 0, fmt.Errorf("fast-forward relationship %s: merged outcome: %w", cid, err)
			}
			appliedCount++
			relEmbeddingIDs = append(relEmbeddingIDs, newVersion.ID.String())
		}
	}

	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit merge: %w", err)
	}

	// Enqueue object embeddings in batch now that the transaction has committed.
	if len(embeddingIDs) > 0 && s.embeddingEnqueuer != nil {
		if _, err := s.embeddingEnqueuer.EnqueueBatchEmbeddings(ctx, embeddingIDs); err != nil {
			s.log.Warn("failed to enqueue batch embeddings after merge", logger.Error(err))
		}
	}

	// Enqueue relationship embeddings in batch now that the transaction has committed.
	if len(relEmbeddingIDs) > 0 && s.relEmbeddingEnqueuer != nil {
		if _, err := s.relEmbeddingEnqueuer.EnqueueBatchRelationshipEmbeddings(ctx, relEmbeddingIDs); err != nil {
			s.log.Warn("failed to enqueue batch relationship embeddings after merge", logger.Error(err))
		}
	}

	if reconcileLeft != nil {
		*reconcileLeft = reconcileLeftCount
	}
	return appliedCount, nil
}

// Helper functions for branch merge

// relationshipConflictResolution reports the label the relationship-conflict
// pre-compute shows for a merge plan and whether applyMerge will resolve it. An
// empty label means no strategy is being applied (block), so the conflict is
// neither resolved nor counted as left for review. The recency-based strategies
// read only the heads' properties: relationships carry no producing job id, so
// an undeterminable recency is a tie and is left on the source branch, exactly
// as an object conflict with a tie is.
func (s *Service) relationshipConflictResolution(ctx context.Context, strategy string, srcProps, tgtProps map[string]any) (string, bool) {
	if strategy == "block" {
		return "", false
	}
	if strategy == "preserve_target" {
		return "skipped", false
	}
	_, resolution, ok := s.resolveRelationshipConflict(ctx, strategy, srcProps, tgtProps)
	return resolution, ok
}

// resolveRelationshipConflict computes the property set a relationship conflict
// resolves to under strategy, mirroring the object conflict switch. ok is false
// when the conflict cannot be resolved deterministically and must stay on the
// source branch for review. Relationship conflicts resolve deterministically
// only — the LLM ConflictReconciler is object-only — so the "reconcile"
// strategy falls back to newest-wins and then to preserve_target.
func (s *Service) resolveRelationshipConflict(ctx context.Context, strategy string, srcProperties, tgtProperties map[string]any) (map[string]any, string, bool) {
	srcProps := srcProperties
	if srcProps == nil {
		srcProps = map[string]any{}
	}
	tgtProps := tgtProperties
	if tgtProps == nil {
		tgtProps = map[string]any{}
	}
	switch strategy {
	case "overwrite":
		// Source wins every shared key.
		return mergeProps(tgtProps, srcProps), "overwritten", true
	case "preserve_target":
		// Keep the target HEAD as-is: the source's conflicting changes are
		// discarded and the conflict stays on the source branch for review,
		// exactly as on the object path. Without this case the switch fell
		// through to the enrich default, which wrote the source's properties
		// onto the target head under a "partial" merge (#2090).
		return nil, "skipped", false
	case "block":
		// No strategy is applied. The caller's block guard normally keeps a
		// conflicted merge out of applyMerge, but the label must match
		// relationshipConflictResolution's, and neither branch may write.
		return nil, "", false
	case "newest":
		switch s.compareRecency(ctx, srcProps, tgtProps, nil, nil) {
		case -1: // source newer — source wins, like overwrite
			return mergeProps(tgtProps, srcProps), "newest_source", true
		case 1: // target newer — target wins, like enrich
			return mergeProps(srcProps, tgtProps), "newest_target", true
		default: // tie / undeterminable — leave for review
			return nil, "skipped", false
		}
	case "reconcile":
		base := mergeProps(srcProps, tgtProps)
		if len(findConflictingPaths(srcProps, tgtProps)) == 0 {
			// No genuine conflict after normalisation — write the deterministic
			// result, no model call.
			return base, "reconciled", true
		}
		switch s.compareRecency(ctx, srcProps, tgtProps, nil, nil) {
		case -1:
			return mergeProps(tgtProps, srcProps), "reconcile_fallback_newest", true
		case 1:
			return mergeProps(srcProps, tgtProps), "reconcile_fallback_newest", true
		default:
			return nil, "skipped", false
		}
	default: // "enrich" (and an empty strategy, which resolves to enrich)
		// Target wins shared keys; source adds new keys only.
		return mergeProps(srcProps, tgtProps), "enriched", true
	}
}

// stampSourceMerged records that a source-branch object was collapsed into a
// target canonical during a merge, so a later compare/diff sees it as merged
// rather than "added" again.
func (s *Service) stampSourceMerged(ctx context.Context, db bun.IDB, sourceHeadID, targetCanonicalID uuid.UUID) error {
	if _, err := db.NewUpdate().
		Model((*GraphObject)(nil)).
		Set("merged_to_canonical_id = ?", targetCanonicalID).
		Where("id = ?", sourceHeadID).
		Exec(ctx); err != nil {
		return fmt.Errorf("stamp merged_to on object %s: %w", sourceHeadID, err)
	}
	return nil
}

// mergeProps merges two property maps: base is the starting set, overlay wins on
// same keys. Returns a new map (does not mutate inputs).
// Use mergeProps(source, target) for enrich (target wins same keys, source adds new).
// Use mergeProps(target, source) for overwrite (source wins same keys).
func mergeProps(base, overlay map[string]any) map[string]any {
	merged := make(map[string]any, len(base)+len(overlay))
	for k, v := range base {
		merged[k] = v
	}
	for k, v := range overlay {
		merged[k] = v
	}
	return merged
}

// mergeSettings is the resolved configuration for a merge operation.
type mergeSettings struct {
	// SimilarityEnabled controls whether the similarity probe runs for "added" objects.
	SimilarityEnabled bool
	// SimilarityThreshold is the minimum cosine similarity (0–1) to classify two
	// objects as "the same entity". Objects below this are treated as new additions.
	SimilarityThreshold float32
	// SimilarityAction controls what happens when a similar object is found:
	// "enrich"  – fill empty target fields from source, target wins conflicts
	// "theirs"  – target wins all conflicts
	// "mine"    – source wins all conflicts
	// "suggest" – flag only, no auto-action (dry-run output for human review)
	SimilarityAction string
	// CanonicalConflictAction is the strategy for canonical-id-matched conflicting objects.
	// Mirrors the legacy ConflictStrategy: "enrich", "overwrite", "preserve_target", "block".
	// The additional "newest" action resolves a conflict deterministically in
	// favour of the newer side (max `_sources[].extracted_at`, with equal stamps
	// broken by the producing jobs' enqueue time, created_at); only a tie in
	// both is left for review. The "reconcile"
	// action deterministically merges non-conflicting keys and asks the wired
	// ConflictReconciler to COMBINE only the residual conflicting values.
	CanonicalConflictAction string
	// ReconcileMaxPerRun caps how many ConflictReconciler calls a single merge
	// may make before subsequent conflicts fall back to deterministic
	// newest-wins. Only consulted under the "reconcile" action; zero uses the
	// default.
	ReconcileMaxPerRun int
}

// defaultMergeSimilarityThreshold is the cosine cutoff used by the presets that
// enable the similarity probe.
const defaultMergeSimilarityThreshold float32 = 0.92

// defaultReconcileMaxPerRun caps how many ConflictReconciler calls one merge
// may make before it falls back to deterministic newest-wins. A project can
// override it via pipeline.MergePolicy.reconcile_max_per_run.
const defaultReconcileMaxPerRun = 50

// mergePolicyPresets are the named policies BranchMergeRequest.Policy accepts.
// resolveMergePolicy reads this table and validateMergePolicy rejects anything
// that is not in it, so the two can never disagree about what is valid.
var mergePolicyPresets = map[string]mergeSettings{
	"manual":        {false, 0, "", "", 0},
	"enrich":        {true, defaultMergeSimilarityThreshold, "enrich", "enrich", 0},
	"enrich_no_sim": {false, 0, "", "enrich", 0},
	"theirs":        {true, defaultMergeSimilarityThreshold, "theirs", "preserve_target", 0},
	"mine":          {true, defaultMergeSimilarityThreshold, "mine", "overwrite", 0},
	"mine_no_sim":   {false, 0, "", "overwrite", 0},
	"suggest":       {true, defaultMergeSimilarityThreshold, "suggest", "block", 0},
	// "partial" merges clean changes (added/fast_forward/deleted) into the
	// target but leaves ambiguous items — canonical conflicts and
	// semantically-similar duplicates — on the source branch for review.
	"partial": {true, defaultMergeSimilarityThreshold, "suggest", "preserve_target", 0},
	// "newest" resolves every canonical conflict deterministically in favour of
	// the newer side (max `_sources[].extracted_at`, with equal stamps broken by
	// the producing jobs' enqueue time, created_at); only a tie in both is left
	// for review. It does not run the similarity probe, so semantically-similar
	// (but non-matching) duplicates are simply added.
	"newest": {false, 0, "", "newest", 0},
	// "partial_newest" is "partial" plus the deterministic newest-wins
	// canonical-conflict resolution: when a source object matches a target HEAD
	// by its natural (type, namespace, key) identity, a conflicting property
	// takes the newer side's value instead of being parked for review. Ordinary
	// canonical conflicts are resolved the same way; a tie in both
	// extracted_at and job enqueue time is still left for review, and
	// semantically-similar duplicates still need a reviewer. This
	// drains the re-extraction backlog without a human in the loop (#1222).
	"partial_newest": {true, defaultMergeSimilarityThreshold, "suggest", "newest", 0},
	// "reconcile" resolves every canonical conflict deterministically-first,
	// then asks the wired ConflictReconciler (an LLM) to COMBINE only the
	// residual conflicting values (prefer the richer/union of detail). It does
	// not run the similarity probe; when no reconciler is wired, the reconciler
	// errors, or the per-run cap is exceeded, each conflicting object falls back
	// to deterministic newest-wins (only an undeterminable-recency residual is
	// left for review). Opt-in — the default "partial" policy is unchanged.
	"reconcile": {false, 0, "", "reconcile", defaultReconcileMaxPerRun},
}

// mergeConflictStrategies are the legacy ConflictStrategy values, consulted only
// when Policy is empty.
var mergeConflictStrategies = map[string]struct{}{
	"enrich":          {},
	"overwrite":       {},
	"preserve_target": {},
	"block":           {},
	"newest":          {},
	"reconcile":       {},
}

// MergeConflictStrategyNames lists the accepted legacy conflict strategies in a
// stable order. Error messages use it, and the MCP catalogue derives
// graph-branch-merge's conflict_strategy enum from it, so the advertised values
// and the enforced ones cannot drift apart.
func MergeConflictStrategyNames() []string {
	names := make([]string, 0, len(mergeConflictStrategies))
	for name := range mergeConflictStrategies {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// MergePolicyNames lists the accepted merge policies in a stable order. Error
// messages use it, and the MCP catalogue derives graph-branch-merge's enum from
// it, so the advertised values and the enforced ones cannot drift apart.
func MergePolicyNames() []string {
	names := make([]string, 0, len(mergePolicyPresets))
	for name := range mergePolicyPresets {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// validateMergePolicy rejects a Policy or legacy ConflictStrategy that is not one
// of the documented values. Callers reach this through both the REST handler and
// the MCP graph-branch-merge tool, so neither surface can quietly substitute a
// default for a value the caller mistyped.
func validateMergePolicy(policy, legacyConflictStrategy string) error {
	if policy != "" {
		if _, ok := mergePolicyPresets[policy]; !ok {
			return apperror.NewBadRequest(fmt.Sprintf(
				"unknown merge policy %q: valid policies are %s",
				policy, strings.Join(MergePolicyNames(), ", ")))
		}
		// Policy takes precedence; a legacy value alongside it is ignored.
		return nil
	}
	if _, ok := mergeConflictStrategies[legacyConflictStrategy]; !ok && legacyConflictStrategy != "" {
		return apperror.NewBadRequest(fmt.Sprintf(
			"unknown conflict_strategy %q: valid strategies are %s",
			legacyConflictStrategy, strings.Join(MergeConflictStrategyNames(), ", ")))
	}
	return nil
}

// resolveMergePolicy translates a named Policy (or legacy ConflictStrategy) into
// the internal mergeSettings struct. Policy takes precedence over ConflictStrategy.
// If both are empty, defaults to Policy="enrich". Callers must have validated the
// inputs first — see validateMergePolicy.
func resolveMergePolicy(policy, legacyConflictStrategy string, thresholdOverride float32) mergeSettings {
	if policy == "" && legacyConflictStrategy == "" {
		policy = "enrich"
	}

	s, ok := mergePolicyPresets[policy]
	if !ok {
		// Empty policy with a legacy strategy: honour it as the conflict action.
		s = mergeSettings{
			SimilarityEnabled:       false,
			CanonicalConflictAction: legacyConflictStrategy,
		}
		if s.CanonicalConflictAction == "" {
			s.CanonicalConflictAction = "enrich"
		}
	}

	// The reconcile action always gets the per-run reconciler cap; the preset
	// already carries it, and the legacy-strategy path is defaulted here so a
	// "reconcile" conflict_strategy is not unbounded.
	if s.CanonicalConflictAction == "reconcile" && s.ReconcileMaxPerRun <= 0 {
		s.ReconcileMaxPerRun = defaultReconcileMaxPerRun
	}

	// Caller can override the threshold regardless of policy.
	if thresholdOverride > 0 && thresholdOverride <= 1 {
		s.SimilarityThreshold = thresholdOverride
	}

	return s
}

// applyPropsPolicy merges srcProps into tgtProps according to the similarity action.
// Returns the merged property map and the list of keys that changed.
//
//   - "enrich": fill empty target fields from source; target wins on conflicts
//   - "theirs": same as enrich (target wins)
//   - "mine":   source wins all keys
func applyPropsPolicy(srcProps, tgtProps map[string]any, action string) (merged map[string]any, changedKeys []string) {
	merged = make(map[string]any, len(tgtProps)+len(srcProps))
	// Start from target.
	for k, v := range tgtProps {
		merged[k] = v
	}

	for k, sv := range srcProps {
		if k == "" {
			continue
		}
		tv, tgtHas := tgtProps[k]
		switch action {
		case "mine":
			// Source always wins.
			if !tgtHas || fmt.Sprint(tv) != fmt.Sprint(sv) {
				merged[k] = sv
				changedKeys = append(changedKeys, k)
			}
		default: // "enrich", "theirs"
			// Only fill when target has no value (nil, empty string, or missing).
			tgtEmpty := !tgtHas || tv == nil || tv == ""
			if tgtEmpty && sv != nil && sv != "" {
				merged[k] = sv
				changedKeys = append(changedKeys, k)
			}
		}
	}
	return merged, changedKeys
}

func bytesEqual(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// findConflictingPaths returns the property keys that differ between source and
// target. A key is a conflict only when both branches have it AND the values
// differ (case/whitespace-normalised for strings, JSON deep-equal otherwise).
// Keys present on only one side are not conflicts — they are additive changes
// that merge cleanly.
func findConflictingPaths(sourceProps, targetProps map[string]any) []string {
	conflicts := []string{}
	for k, sv := range sourceProps {
		// Provenance / internal keys (leading underscore: `_sources`,
		// `_extraction_job_id`, `_source_id`, `_document_version`, …) are never
		// conflicts — they differ on every re-extraction by design and are
		// unioned during merge (applyProvenanceUnion), not compared.
		// The top-level `description` is likewise non-conflicting: it is reworded
		// on every re-extraction and is resolved newest-wins during merge (L3),
		// so treating it as a conflict would park the branch forever.
		if strings.HasPrefix(k, "_") || k == "description" {
			continue
		}
		tv, exists := targetProps[k]
		if !exists {
			continue // only on source — not a conflict
		}
		if !valuesEqual(sv, tv) {
			conflicts = append(conflicts, "/"+k)
		}
	}
	sort.Strings(conflicts)
	return conflicts
}

// valuesEqual reports whether two property values are equal for conflict
// detection. Two strings match when they agree after case-fold, trim and
// internal-whitespace collapse, so a case-only or whitespace-only drift (e.g.
// "Data processor" vs "data processor") is not a conflict. Non-strings keep
// JSON deep equality, so genuinely different values (e.g. "Masseuse" vs
// "Masseuse and musician") still conflict.
func valuesEqual(a, b any) bool {
	as, aIsStr := a.(string)
	bs, bIsStr := b.(string)
	if aIsStr && bIsStr {
		return normalizeStringValue(as) == normalizeStringValue(bs)
	}
	aj, errA := json.Marshal(a)
	bj, errB := json.Marshal(b)
	if errA != nil || errB != nil {
		return false
	}
	return string(aj) == string(bj)
}

// normalizeStringValue case-folds, trims and collapses internal whitespace so a
// purely presentational difference in a string value does not count as a
// conflict. strings.Fields both trims leading/trailing whitespace and collapses
// every internal run to a single space.
func normalizeStringValue(s string) string {
	return strings.ToLower(strings.Join(strings.Fields(s), " "))
}

// sideRecency returns the best available monotonic timestamp for one side of a
// merge: the max `_sources[].extracted_at` on its properties, falling back to
// the producing extraction job's created_at. ok is false when neither is
// available, which callers treat as "undeterminable".
func (s *Service) sideRecency(ctx context.Context, props map[string]any, jobID *uuid.UUID) (time.Time, bool) {
	if t, ok := newestExtractedAt(props); ok {
		return t, true
	}
	return s.sideJobRecency(ctx, jobID)
}

// sideJobRecency returns the producing extraction job's created_at, i.e. the
// moment the job was enqueued. It is the merge-recency fallback when a head
// carries no `_sources[].extracted_at`, and the tiebreak when two heads were
// stamped in the same instant (#1838). ok is false when the job is unknown or
// the lookup fails, which callers treat as "undeterminable".
func (s *Service) sideJobRecency(ctx context.Context, jobID *uuid.UUID) (time.Time, bool) {
	if jobID == nil || s.repo == nil {
		return time.Time{}, false
	}
	if t, err := s.repo.GetExtractionJobCreatedAt(ctx, *jobID); err == nil {
		return t, true
	}
	return time.Time{}, false
}

// compareTimestamp orders two recency stamps the way compareRecency's callers
// expect: -1 when a is newer, 1 when b is newer, 0 on a tie.
func compareTimestamp(a, b time.Time) int {
	switch {
	case a.After(b):
		return -1
	case b.After(a):
		return 1
	default:
		return 0
	}
}

// compareRecency reports which of two merge sides is more recent: -1 when src
// is newer, 1 when tgt is newer, and 0 on a tie or when either side has no
// determinable recency. The newest strategy treats 0 as preserve_target (leave).
//
// Recency is primarily the max `_sources[].extracted_at`. Extractions before
// #1838 stamped that at second granularity, and a backfill enqueues a whole
// slice at once, so many jobs share one second and the stamps tie. When they
// do, the producing jobs' created_at breaks the tie before the object is
// declared a tie and left for review. Both stages are enqueue order (the job's
// created_at is when it was queued, not when the document was extracted), which
// is monotonic and deterministic rather than dependent on worker scheduling.
func (s *Service) compareRecency(ctx context.Context, srcProps, tgtProps map[string]any, srcJobID, tgtJobID *uuid.UUID) int {
	srcT, srcOK := s.sideRecency(ctx, srcProps, srcJobID)
	tgtT, tgtOK := s.sideRecency(ctx, tgtProps, tgtJobID)
	if !srcOK || !tgtOK {
		return 0 // undeterminable — treat as a tie
	}
	if c := compareTimestamp(srcT, tgtT); c != 0 {
		return c
	}
	// Equal `extracted_at`: fall back to how the producing jobs were ordered in
	// the queue. Undeterminable job times keep the historical tie behaviour.
	srcJobT, srcJobOK := s.sideJobRecency(ctx, srcJobID)
	tgtJobT, tgtJobOK := s.sideJobRecency(ctx, tgtJobID)
	if !srcJobOK || !tgtJobOK {
		return 0
	}
	return compareTimestamp(srcJobT, tgtJobT)
}

// applyNewestDescription overwrites merged["description"] with the newer side's
// value (L3). When only one side has a description it is kept; when both do,
// recency decides, defaulting to the source when it is undeterminable — the
// merging (staging) branch is typically the newer extraction. It never drops a
// description that is only present on one side.
func (s *Service) applyNewestDescription(ctx context.Context, merged, srcProps, tgtProps map[string]any, srcJobID, tgtJobID *uuid.UUID) {
	srcDesc, srcHas := srcProps["description"]
	tgtDesc, tgtHas := tgtProps["description"]
	switch {
	case srcHas && tgtHas:
		if s.compareRecency(ctx, srcProps, tgtProps, srcJobID, tgtJobID) > 0 {
			merged["description"] = tgtDesc
		} else {
			merged["description"] = srcDesc
		}
	case srcHas:
		merged["description"] = srcDesc
	case tgtHas:
		merged["description"] = tgtDesc
	}
}

// effectivePropertyDefs returns the property schema the service's provider
// serves for one object type, or nil when the project has no schema provider or
// the type is unknown. The reconcile path uses it to validate the reconciler's
// answers before applying them; a nil result means "accept values as supplied".
//
// The name is deliberate. Production wires the provider with an
// EffectiveTypeResolver (graph/module.go applyEffectiveTypes), which replaces
// each type's own properties and required list with the merge over every
// ancestor, so this map is the effective set and an inherited bound, enum or
// required entry is enforced here exactly as it is on the write path. A provider
// built without a resolver serves declarations instead; that is a declared-only
// caller's choice (e.g. a unit test asserting a declaration), not something this
// function can recover from the resolved map — read the raw pack declaration if
// a declared answer is genuinely wanted.
func (s *Service) effectivePropertyDefs(ctx context.Context, projectID uuid.UUID, typeName string) map[string]agents.PropertyDef {
	if s.schemaProvider == nil {
		return nil
	}
	schemas, err := s.schemaProvider.GetProjectSchemas(ctx, projectID.String())
	if err != nil || schemas == nil {
		return nil
	}
	obj, ok := schemas.ObjectSchemas[typeName]
	if !ok {
		return nil
	}
	return obj.Properties
}

// reconcileResidual asks the wired ConflictReconciler to COMBINE the residual
// conflicting keys of one object and returns the reconciled values keyed by
// bare property name, plus the model name used (for the audit marker). Every
// returned value is validated against the type's effective property schema, and
// the reconciler must answer every conflicting key; any failure returns an
// error, which the caller maps to the deterministic newest-wins fallback.
func (s *Service) reconcileResidual(ctx context.Context, projectID uuid.UUID, typeName string, srcProps, tgtProps map[string]any, residual []string) (map[string]any, string, error) {
	conflicts := make(map[string]ConflictValue, len(residual))
	for _, path := range residual {
		key := strings.TrimPrefix(path, "/")
		conflicts[key] = ConflictValue{Source: srcProps[key], Target: tgtProps[key]}
	}

	defs := s.effectivePropertyDefs(ctx, projectID, typeName)
	resolved, model, err := s.conflictReconciler.Reconcile(ctx, ConflictReconcileRequest{
		ProjectID:    projectID,
		TypeName:     typeName,
		PropertyDefs: defs,
		Conflicts:    conflicts,
	})
	if err != nil {
		return nil, "", fmt.Errorf("reconciler: %w", err)
	}

	out := make(map[string]any, len(conflicts))
	for key, v := range resolved {
		if _, asked := conflicts[key]; !asked {
			continue // ignore keys the reconciler invented
		}
		def := agents.PropertyDef{}
		if defs != nil {
			def = defs[key]
		}
		coerced, err := coercePropertyValue(v, def)
		if err != nil {
			return nil, "", fmt.Errorf("reconciled value for %q violates schema: %w", key, err)
		}
		out[key] = coerced
	}
	// The reconciler must resolve every conflicting key; a partial answer is a
	// failure (fall back) rather than silently keeping the target for a key the
	// model should have combined.
	for key := range conflicts {
		if _, ok := out[key]; !ok {
			return nil, "", fmt.Errorf("reconciler did not resolve conflicting key %q", key)
		}
	}
	return out, model, nil
}

// classifyMergeObject classifies a single object for a branch merge.
// Returns the merge status ("merged", "unchanged", "added", "fast_forward",
// "conflict", "deleted") and, for conflicts, the conflicting property paths.
func classifyMergeObject(sourceHead, targetHead *BranchObjectHead) (status string, conflicts []string) {
	if sourceHead != nil && sourceHead.MergedToCanonicalID != nil {
		// Already cloned to a target branch by a prior merge (merge ledger).
		return "merged", nil
	}

	switch {
	case sourceHead == nil && targetHead != nil:
		// Exists only on target — unchanged (nothing to merge from source).
		return "unchanged", nil
	case sourceHead != nil && sourceHead.DeletedAt != nil && targetHead != nil:
		// Deleted on source branch, exists on target.
		return "deleted", nil
	case sourceHead != nil && sourceHead.DeletedAt != nil && targetHead == nil:
		// Deleted on source, doesn't exist on target — nothing to do.
		return "unchanged", nil
	case sourceHead != nil && targetHead == nil:
		// Exists only on source — added.
		return "added", nil
	case sourceHead != nil && targetHead != nil:
		// Exists on both — compare content hash (covers properties, status, key,
		// labels) and the title (the hash predates `name`, so it does not cover it).
		if bytesEqual(sourceHead.ContentHash, targetHead.ContentHash) && namesEqual(sourceHead.Name, targetHead.Name) {
			return "unchanged", nil
		}
		// Content differs — find which property keys have conflicting values.
		conflicts := findConflictingPaths(sourceHead.Properties, targetHead.Properties)
		if len(conflicts) > 0 {
			return "conflict", conflicts
		}
		return "fast_forward", nil
	}

	return "unchanged", nil
}

// sameEntityIdentityProperty reports whether a conflicting property path is an
// identity property for a same-entity re-extraction. Extraction keys an entity
// on its name, and properties["name"] mirrors that natural identity; a change
// there is a rename rather than a newer fact, so a drift-resolution policy must
// never apply it silently. (The top-level key/name/type/namespace identity is
// preserved separately by the write path.) Paths arrive as "/name" from
// findConflictingPaths.
func sameEntityIdentityProperty(path string) bool {
	return strings.EqualFold(strings.TrimPrefix(path, "/"), "name")
}

// hasSameEntityIdentityConflict reports whether any conflict path is an
// identity property, in which case the whole object must be left for review
// rather than partially auto-resolved.
func hasSameEntityIdentityConflict(conflicts []string) bool {
	for _, path := range conflicts {
		if sameEntityIdentityProperty(path) {
			return true
		}
	}
	return false
}

// classifySameEntity classifies a source object that matches a target HEAD by
// its natural (type, key) identity but carries a DIFFERENT canonical ID — a
// re-extraction of an entity that already exists on the target. It mirrors
// classifyMergeObject's "both present" branch with one deliberate difference:
// identical content is "fast_forward", not "unchanged", because the merge still
// has to record the cross-canonical mapping and collapse the source canonical
// into the target's; "unchanged" would leave the duplicate dangling.
func classifySameEntity(sourceHead, targetHead *BranchObjectHead) (status string, conflicts []string) {
	if bytesEqual(sourceHead.ContentHash, targetHead.ContentHash) && namesEqual(sourceHead.Name, targetHead.Name) {
		return "fast_forward", nil
	}
	conflicts = findConflictingPaths(sourceHead.Properties, targetHead.Properties)
	if len(conflicts) > 0 {
		return "conflict", conflicts
	}
	return "fast_forward", nil
}

// unionLabels returns the labels from both sides with duplicates removed,
// preserving first-seen order. A same-entity merge keeps the target's curated
// labels and adds the source's new ones; an ordinary fast-forward keeps its
// existing replace semantics.
func unionLabels(a, b []string) []string {
	seen := make(map[string]struct{}, len(a)+len(b))
	out := make([]string, 0, len(a)+len(b))
	for _, list := range [][]string{a, b} {
		for _, label := range list {
			if _, ok := seen[label]; ok {
				continue
			}
			seen[label] = struct{}{}
			out = append(out, label)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func sortMergeObjectSummaries(summaries []*BranchMergeObjectSummary) {
	statusOrder := map[string]int{
		"conflict":     0,
		"deleted":      1,
		"fast_forward": 2,
		"added":        3,
		"unchanged":    4,
		"merged":       5,
	}
	sort.Slice(summaries, func(i, j int) bool {
		if statusOrder[summaries[i].Status] != statusOrder[summaries[j].Status] {
			return statusOrder[summaries[i].Status] < statusOrder[summaries[j].Status]
		}
		return slices.Compare(summaries[i].CanonicalID[:], summaries[j].CanonicalID[:]) < 0
	})
}

func sortMergeRelationshipSummaries(summaries []*BranchMergeRelationshipSummary) {
	statusOrder := map[string]int{
		"conflict":     0,
		"deleted":      1,
		"fast_forward": 2,
		"added":        3,
		"unchanged":    4,
	}
	sort.Slice(summaries, func(i, j int) bool {
		if statusOrder[summaries[i].Status] != statusOrder[summaries[j].Status] {
			return statusOrder[summaries[i].Status] < statusOrder[summaries[j].Status]
		}
		return slices.Compare(summaries[i].CanonicalID[:], summaries[j].CanonicalID[:]) < 0
	})
}

func intPtr(i int) *int {
	return &i
}

func (s *Service) incrementValidationSuccess(duration time.Duration) {
	s.metricsMu.Lock()
	s.validationSuccess++
	s.validationDuration += duration
	s.metricsMu.Unlock()
}

func (s *Service) incrementValidationError(duration time.Duration) {
	s.metricsMu.Lock()
	s.validationErrors++
	s.validationDuration += duration
	s.metricsMu.Unlock()
}

func (s *Service) Metrics() ValidationMetrics {
	s.metricsMu.RLock()
	defer s.metricsMu.RUnlock()
	return ValidationMetrics{
		Success:       s.validationSuccess,
		Errors:        s.validationErrors,
		TotalDuration: s.validationDuration,
	}
}

type ValidationMetrics struct {
	Success       int64
	Errors        int64
	TotalDuration time.Duration
}

// InvalidateSchemaCache evicts the cached schemas for a project so the next
// graph operation fetches fresh schema data from the database. Call this after
// any schema install, update, or removal to avoid stale validation.
func (s *Service) InvalidateSchemaCache(projectID string) {
	s.schemaProvider.InvalidateProjectCache(projectID)
}

// =============================================================================
// Atomic Subgraph Creation
// =============================================================================

// CreateSubgraph atomically creates a set of objects and relationships in a single transaction.
// Objects are referenced by client-side placeholder refs (_ref), which are resolved to server-assigned
// IDs before relationship creation. If any step fails, the entire operation is rolled back.
func (s *Service) CreateSubgraph(ctx context.Context, projectID uuid.UUID, req *CreateSubgraphRequest, actorID *uuid.UUID) (*CreateSubgraphResponse, error) {
	// Validate: check for duplicate refs (only for objects that have a _ref)
	refSet := make(map[string]bool, len(req.Objects))
	for i, obj := range req.Objects {
		if obj.Ref == "" {
			continue // _ref is optional; object will be created but not referenceable by relationships
		}
		if refSet[obj.Ref] {
			return nil, apperror.ErrBadRequest.WithMessage(fmt.Sprintf("objects[%d]: duplicate _ref %q", i, obj.Ref))
		}
		refSet[obj.Ref] = true
	}

	// Validate: check that all relationship endpoints are resolvable
	for i, rel := range req.Relationships {
		// src: must have either src_ref (pointing to an object in this call) or src_id (existing UUID)
		if rel.SrcRef != "" {
			if !refSet[rel.SrcRef] {
				return nil, apperror.ErrBadRequest.WithMessage(fmt.Sprintf("relationships[%d]: src_ref %q not found in objects", i, rel.SrcRef))
			}
		} else if rel.SrcID == nil {
			return nil, apperror.ErrBadRequest.WithMessage(fmt.Sprintf("relationships[%d]: must specify either src_ref or src_id", i))
		}
		// dst: must have either dst_ref (pointing to an object in this call) or dst_id (existing UUID)
		if rel.DstRef != "" {
			if !refSet[rel.DstRef] {
				return nil, apperror.ErrBadRequest.WithMessage(fmt.Sprintf("relationships[%d]: dst_ref %q not found in objects", i, rel.DstRef))
			}
		} else if rel.DstID == nil {
			return nil, apperror.ErrBadRequest.WithMessage(fmt.Sprintf("relationships[%d]: must specify either dst_ref or dst_id", i))
		}
		// self-loop check (only possible when both endpoints are refs)
		if rel.SrcRef != "" && rel.DstRef != "" && rel.SrcRef == rel.DstRef {
			return nil, apperror.ErrBadRequest.WithMessage(fmt.Sprintf("relationships[%d]: self-loop not allowed (src_ref == dst_ref == %q)", i, rel.SrcRef))
		}
		if rel.SrcID != nil && rel.DstID != nil && *rel.SrcID == *rel.DstID {
			return nil, apperror.ErrBadRequest.WithMessage(fmt.Sprintf("relationships[%d]: self-loop not allowed (src_id == dst_id == %q)", i, rel.SrcID))
		}
	}

	// Load schemas once for property validation
	var schemas *ExtractionSchemas
	if s.schemaProvider != nil {
		var err error
		schemas, err = s.schemaProvider.GetProjectSchemas(ctx, projectID.String())
		if err != nil {
			s.log.Warn("failed to load schemas for subgraph creation, skipping validation",
				slog.String("project_id", projectID.String()),
				slog.String("error", err.Error()))
		}
	}

	// Guard: board-enabled object types require a stable key, matching the
	// single-create path (issue #1655). Batch/subgraph callers are programmatic
	// and supply keys; the UI's single-create path mints one automatically.
	// Validate every object up front, before the transaction, so a keyless
	// board-enabled object rejects the whole batch atomically with no partial
	// writes.
	if err := validateSubgraphObjectKeys(schemas, req.Objects); err != nil {
		return nil, err
	}

	// Guard: the per-type work-status vocabulary and the agent-write rule apply
	// to the subgraph create path exactly as they do to the single-object create
	// path (issue #1851) — otherwise this endpoint is a second door that can
	// create a board-enabled object in a status the board does not offer. Validate
	// the whole batch up front, before the transaction, so a rejected status
	// fails atomically with no partial writes.
	actorType, actorID := actorFromContext(ctx, actorID)
	if err := validateSubgraphWorkStatus(actorType, schemas, req.Objects); err != nil {
		return nil, err
	}

	// Start transaction
	tx, err := s.repo.BeginTx(ctx)
	if err != nil {
		return nil, apperror.ErrDatabase.WithInternal(err)
	}
	defer s.rollbackTx(tx)

	refMap := make(map[string]uuid.UUID, len(req.Objects))
	objResponses := make([]*GraphObjectResponse, 0, len(req.Objects))
	objByRef := make(map[string]*GraphObject, len(req.Objects))
	objEmbedIDs := make([]string, 0, len(req.Objects)) // IDs to enqueue for embedding after commit

	// Phase 1: Create all objects
	for i, objReq := range req.Objects {
		// Validate type is non-empty
		if objReq.Type == "" {
			return nil, apperror.ErrBadRequest.WithMessage(fmt.Sprintf("objects[%d] (%s): type is required and must not be empty", i, objReq.Ref))
		}

		// Validate properties against schema
		typeName := canonicalTypeName(objReq.Type)
		validatedProps := objReq.Properties
		schemaVersion := ""
		var workCfg *agents.ObjectTypeWorkConfig
		if schema, ok := objectSchema(schemas, typeName); ok {
			schemaVersion = schema.Version
			if !IsRootType(typeName) {
				workCfg = &schema.ObjectTypeWorkConfig
			}
			start := time.Now()
			validated, err := validateProperties(objReq.Properties, schema)
			duration := time.Since(start)

			if err != nil {
				s.incrementValidationError(duration)
				return nil, apperror.ErrBadRequest.WithMessage(fmt.Sprintf("objects[%d] (%s): property validation failed: %s", i, objReq.Ref, err.Error()))
			}
			s.incrementValidationSuccess(duration)
			validatedProps = validated
		}

		// A board-enabled type gets its resolved entry status when the batch
		// object supplies none (#422), matching the single-object create path.
		createStatus := applyInitialStatus(workCfg, objReq.Status, validatedProps)
		obj := &GraphObject{
			ProjectID:  projectID,
			BranchID:   objReq.BranchID,
			Type:       typeName,
			Name:       resolveObjectName(objReq.Name),
			Key:        objReq.Key,
			Status:     statusForWrite(validatedProps, createStatus),
			Properties: validatedProps,
			Labels:     objReq.Labels,
			ActorType:  &actorType,
			ActorID:    actorID,
		}
		if schemaVersion != "" {
			obj.SchemaVersion = &schemaVersion
		}

		if err := s.repo.CreateInTx(ctx, tx.Tx, obj); err != nil {
			return nil, apperror.ErrDatabase.WithMessage(fmt.Sprintf("objects[%d] (%s): %s", i, objReq.Ref, err.Error()))
		}

		refMap[objReq.Ref] = obj.ID
		objByRef[objReq.Ref] = obj
		objResponses = append(objResponses, obj.ToResponse())
		objEmbedIDs = append(objEmbedIDs, obj.ID.String())
	}

	// Phase 2: Create all relationships
	relResponses := make([]*GraphRelationshipResponse, 0, len(req.Relationships))
	relEmbedIDs := make([]string, 0, len(req.Relationships)*2) // IDs to enqueue for embedding after commit
	for i, relReq := range req.Relationships {
		// Validate type is non-empty
		if relReq.Type == "" {
			return nil, apperror.ErrBadRequest.WithMessage(fmt.Sprintf("relationships[%d]: type is required and must not be empty", i))
		}

		// Normalise once and use it for the insert, the inverse lookup and the
		// advisory lock — the same contract every ordinary write follows (#176).
		relType := normalizeRelationType(relReq.Type)

		// Resolve src: prefer src_ref (new object in this call), fall back to src_id (existing object)
		var srcObj *GraphObject
		if relReq.SrcRef != "" {
			srcObj = objByRef[relReq.SrcRef]
		} else {
			existing, err := s.repo.GetByID(ctx, projectID, *relReq.SrcID)
			if err != nil {
				return nil, apperror.ErrBadRequest.WithMessage(fmt.Sprintf("relationships[%d]: src_id %q not found: %s", i, relReq.SrcID, err.Error()))
			}
			srcObj = existing
		}

		// Resolve dst: prefer dst_ref (new object in this call), fall back to dst_id (existing object)
		var dstObj *GraphObject
		if relReq.DstRef != "" {
			dstObj = objByRef[relReq.DstRef]
		} else {
			existing, err := s.repo.GetByID(ctx, projectID, *relReq.DstID)
			if err != nil {
				return nil, apperror.ErrBadRequest.WithMessage(fmt.Sprintf("relationships[%d]: dst_id %q not found: %s", i, relReq.DstID, err.Error()))
			}
			dstObj = existing
		}

		// Validate branch consistency: src and dst must be on the same branch
		if !branchIDsEqual(srcObj.BranchID, dstObj.BranchID) {
			srcLabel := relReq.SrcRef
			if srcLabel == "" {
				srcLabel = relReq.SrcID.String()
			}
			dstLabel := relReq.DstRef
			if dstLabel == "" {
				dstLabel = relReq.DstID.String()
			}
			return nil, apperror.ErrBadRequest.WithMessage(fmt.Sprintf("relationships[%d]: branch mismatch between src %q and dst %q", i, srcLabel, dstLabel))
		}

		validatedProps := relReq.Properties
		if schemas != nil {
			validated, err := validateRelationshipProperties(relType, srcObj.Type, dstObj.Type, relReq.Properties, schemas)
			if err != nil {
				return nil, apperror.ErrBadRequest.WithMessage(fmt.Sprintf("relationships[%d] (%s->%s): %s", i, relReq.SrcRef, relReq.DstRef, err.Error()))
			}
			if relReq.Properties != nil {
				validatedProps = validated
			}
		}

		rel := &GraphRelationship{
			ProjectID:  projectID,
			BranchID:   srcObj.BranchID,
			Type:       relType,
			SrcID:      srcObj.CanonicalID,
			DstID:      dstObj.CanonicalID,
			Properties: validatedProps,
			Weight:     relReq.Weight,
			Namespace:  srcObj.Namespace,
			ActorType:  &actorType,
			ActorID:    actorID,
		}

		// Compute change summary
		rel.ChangeSummary = computeChangeSummary(nil, validatedProps)

		if _, err := s.repo.CreateRelationship(ctx, tx.Tx, rel); err != nil {
			return nil, apperror.ErrDatabase.WithMessage(fmt.Sprintf("relationships[%d] (%s->%s): %s", i, relReq.SrcRef, relReq.DstRef, err.Error()))
		}

		// Auto-create inverse relationship if template pack declares inverseType
		var inverseResponse *GraphRelationshipResponse
		var inverseRelID string
		if s.inverseTypeProvider != nil {
			inverseResponse, inverseRelID = s.maybeCreateInverse(ctx, tx.Tx, projectID, srcObj.BranchID, relType, srcObj, dstObj, validatedProps, relReq.Weight, actorType, actorID)
		}

		resp := rel.ToResponse()
		resp.InverseRelationship = inverseResponse
		relResponses = append(relResponses, resp)

		// Collect IDs for async embedding enqueue after commit.
		relEmbedIDs = append(relEmbedIDs, rel.ID.String())
		if inverseRelID != "" {
			relEmbedIDs = append(relEmbedIDs, inverseRelID)
		}
	}

	// Commit the transaction
	if err := tx.Commit(); err != nil {
		return nil, apperror.ErrDatabase.WithInternal(err)
	}

	// Enqueue async embeddings for all created/updated objects.
	if len(objEmbedIDs) > 0 && s.embeddingEnqueuer != nil {
		if _, err := s.embeddingEnqueuer.EnqueueBatchEmbeddings(ctx, objEmbedIDs); err != nil {
			s.log.Warn("failed to enqueue batch object embeddings after subgraph creation", logger.Error(err))
		}
	}

	// Enqueue async embeddings for all created/updated relationships.
	for _, relID := range relEmbedIDs {
		s.enqueueRelationshipEmbedding(ctx, relID)
	}

	return &CreateSubgraphResponse{
		Objects:       objResponses,
		Relationships: relResponses,
		RefMap:        refMap,
	}, nil
}

// branchLabel returns a human-readable label for a branch ID pointer.
func branchLabel(id *uuid.UUID) string {
	if id == nil {
		return "main"
	}
	return id.String()
}

// MoveObject moves a graph object (and its same-branch relationships) from its
// current branch to a target branch. The operation:
//  1. Validates the object exists and is not deleted
//  2. Checks source != target
//  3. Checks for type+key conflicts on the target branch
//  4. Finds all relationships on the source branch touching this object
//  5. Fails if any relationship connects to an object NOT being moved
//  6. Moves the object version chain + relationship version chains in one transaction
//  7. Re-queues embeddings and logs journal entry
func (s *Service) MoveObject(ctx context.Context, projectID, objectID uuid.UUID, req *MoveObjectRequest, actorID *uuid.UUID) (*MoveObjectResponse, error) {
	actorType, actorID := actorFromContext(ctx, actorID)

	// 1. Fetch the object (resolve HEAD by any ID — version_id or entity_id)
	current, err := s.repo.GetByID(ctx, projectID, objectID)
	if err != nil {
		return nil, err
	}

	if current.DeletedAt != nil {
		return nil, apperror.ErrBadRequest.WithMessage("cannot move a deleted object; restore it first")
	}

	sourceBranchID := current.BranchID
	targetBranchID := req.TargetBranchID

	// 2. Check source != target
	if branchIDsEqual(sourceBranchID, targetBranchID) {
		return nil, apperror.ErrBadRequest.WithMessage(fmt.Sprintf("object is already on branch %s", branchLabel(sourceBranchID)))
	}

	// 3. Begin transaction with advisory lock
	tx, err := s.repo.BeginTx(ctx)
	if err != nil {
		return nil, apperror.ErrDatabase.WithInternal(err)
	}
	defer s.rollbackTx(tx)

	if err := s.repo.AcquireObjectLock(ctx, tx.Tx, current.CanonicalID); err != nil {
		return nil, err
	}

	// Re-fetch HEAD after lock to prevent races
	current, err = s.repo.GetHeadByCanonicalID(ctx, tx.Tx, projectID, current.CanonicalID, sourceBranchID)
	if err != nil {
		return nil, err
	}

	// 4. Check for type+key conflict on target branch
	if current.Key != nil && *current.Key != "" {
		conflict, err := s.repo.CheckObjectExistsOnBranch(ctx, tx.Tx, projectID, targetBranchID, current.Type, *current.Key)
		if err != nil {
			return nil, err
		}
		if conflict != nil {
			return nil, apperror.ErrConflict.WithMessage(fmt.Sprintf(
				"object with type=%q key=%q already exists on branch %s (entity_id: %s)",
				current.Type, *current.Key, branchLabel(targetBranchID), conflict.CanonicalID.String(),
			))
		}
	}

	// 5. Find all same-branch relationships touching this object
	rels, err := s.repo.GetRelationshipsByEndpoint(ctx, tx.Tx, projectID, current.CanonicalID, sourceBranchID)
	if err != nil {
		return nil, err
	}

	// Check that all relationship endpoints are this object (both sides same canonical).
	// If a relationship connects to a different object, fail — user must move that object
	// first, or delete the relationship.
	for _, rel := range rels {
		otherID := rel.DstID
		if rel.DstID == current.CanonicalID {
			otherID = rel.SrcID
		}
		if otherID != current.CanonicalID {
			// The other endpoint is a different object still on the source branch.
			return nil, apperror.ErrBadRequest.WithMessage(fmt.Sprintf(
				"cannot move: relationship %s (type=%q) connects to object %s which is on branch %s; "+
					"move or delete that object/relationship first",
				rel.CanonicalID.String(), rel.Type, otherID.String(), branchLabel(sourceBranchID),
			))
		}
	}

	// 6. Move the object version chain
	_, err = s.repo.MoveObjectVersionChain(ctx, tx.Tx, projectID, current.CanonicalID, targetBranchID)
	if err != nil {
		return nil, err
	}

	// Move associated relationship version chains (self-referencing relationships)
	movedRels := 0
	for _, rel := range rels {
		n, err := s.repo.MoveRelationshipVersionChain(ctx, tx.Tx, projectID, rel.CanonicalID, targetBranchID)
		if err != nil {
			return nil, err
		}
		if n > 0 {
			movedRels++
		}
	}

	// 7. Commit
	if err := tx.Commit(); err != nil {
		return nil, apperror.ErrDatabase.WithInternal(err)
	}

	// A branch move does not change the object's embedding-relevant text, so the
	// existing vector stays valid. Only enqueue when the moved row has no
	// embedding yet (#1478).
	if current.EmbeddingUpdatedAt == nil {
		s.enqueueEmbeddingForType(ctx, projectID, current.Type, current.ID.String())
	}
	for _, rel := range rels {
		s.enqueueRelationshipEmbedding(ctx, rel.ID.String())
	}

	// Journal entry
	if current.Key != nil {
		objType := current.Type
		entityType := entityTypeObject
		s.logEvent(ctx, LogParams{
			ProjectID:  projectID,
			BranchID:   targetBranchID,
			EventType:  EventTypeMoved,
			EntityType: &entityType,
			ObjectType: &objType,
			ActorType:  actorType,
			ActorID:    actorID,
			Metadata: map[string]any{
				"key":                 *current.Key,
				"name":                objectTitle(current),
				"object_type":         current.Type,
				"source_branch":       branchLabel(sourceBranchID),
				"target_branch":       branchLabel(targetBranchID),
				"moved_relationships": movedRels,
			},
		})
	}

	// Build response with updated branch_id
	current.BranchID = targetBranchID
	return &MoveObjectResponse{
		Object:             current.ToResponse(),
		MovedRelationships: movedRels,
		SourceBranchID:     sourceBranchID,
		TargetBranchID:     targetBranchID,
	}, nil
}

// ForkBranch creates a new branch from a source branch and copies all HEAD objects
// and their relationships. This is the "copy-on-fork" semantics requested by
// `branches create --parent --copy-objects`.
// applyAttribution stamps a normalised, server-derived attribution onto a
// branch. Resolve guarantees the id parses, so the typed form is used directly.
func applyAttribution(b *Branch, a *branchorigin.Attribution) {
	b.Origin = a.Origin
	if a.ID != nil {
		id := a.ParsedID
		b.OriginID = &id
	}
	b.OriginLabel = a.Label
}

func (s *Service) ForkBranch(ctx context.Context, projectID uuid.UUID, sourceBranchID *uuid.UUID, req *ForkBranchRequest) (*ForkBranchResponse, error) {
	// Validate source branch exists (nil = main, no row to check)
	if sourceBranchID != nil {
		if _, err := s.repo.GetBranchByID(ctx, projectID, *sourceBranchID); err != nil {
			return nil, apperror.ErrNotFound.WithMessage("source branch not found")
		}
	}

	// Check target name uniqueness
	existing, err := s.repo.GetBranchByNameAndProject(ctx, req.Name, projectID)
	if err != nil {
		return nil, err
	}
	if existing != nil {
		return nil, apperror.ErrConflict.WithMessage("a branch with that name already exists")
	}

	attribution, err := branchorigin.Resolve(req.Attribution)
	if err != nil {
		return nil, apperror.ErrBadRequest.WithMessage(err.Error())
	}

	// Create the new branch
	newBranch := &Branch{
		ID:          uuid.New(),
		ProjectID:   projectID,
		Name:        req.Name,
		Description: req.Description,
	}
	applyAttribution(newBranch, attribution)
	if sourceBranchID != nil {
		newBranch.ParentBranchID = sourceBranchID
	}

	if err := s.repo.CreateBranch(ctx, newBranch); err != nil {
		return nil, fmt.Errorf("create branch: %w", err)
	}

	// Populate lineage closure table
	s.repo.EnsureBranchLineage(ctx, newBranch.ID, sourceBranchID)

	// Copy HEAD objects
	targetBranchID := newBranch.ID
	copiedCanonicals, copiedObjects, err := s.repo.BulkCopyObjectsToBranch(ctx, projectID, sourceBranchID, &targetBranchID, req.FilterTypes)
	if err != nil {
		return nil, fmt.Errorf("copy objects: %w", err)
	}

	// Copy relationships where both endpoints were copied
	copiedRels, skippedRels, err := s.repo.BulkCopyRelationshipsToBranch(ctx, projectID, sourceBranchID, &targetBranchID, copiedCanonicals)
	if err != nil {
		return nil, fmt.Errorf("copy relationships: %w", err)
	}

	// Journal log
	{
		forkActorType, forkActorID := actorFromContext(ctx, nil)
		s.logEvent(ctx, LogParams{
			ProjectID: projectID,
			BranchID:  &targetBranchID,
			EventType: EventTypeBatch,
			ActorType: forkActorType,
			ActorID:   forkActorID,
			Metadata: map[string]any{
				"action":                "fork",
				"source_branch_id":      sourceBranchID,
				"copied_objects":        copiedObjects,
				"copied_relationships":  copiedRels,
				"skipped_relationships": skippedRels,
			},
		})
	}

	sourceID := "main"
	if sourceBranchID != nil {
		sourceID = sourceBranchID.String()
	}

	return &ForkBranchResponse{
		BranchID:             newBranch.ID.String(),
		BranchName:           newBranch.Name,
		SourceBranchID:       sourceID,
		CopiedObjects:        copiedObjects,
		CopiedRelationships:  copiedRels,
		SkippedRelationships: skippedRels,
	}, nil
}

// GetRepository exposes the underlying Repository for use by cross-domain orchestrators.
func (s *Service) GetRepository() *Repository {
	return s.repo
}

// =============================================================================
// Bulk Action by Filter
// =============================================================================

const (
	bulkActionDefaultLimit = 1000
	bulkActionMaxLimit     = 100_000
)

// BulkAction executes a filter-then-action bulk operation on graph objects.
// Validates limits, applies defaults, calls the repository, and logs a journal entry.
func (s *Service) BulkAction(ctx context.Context, projectID uuid.UUID, req *BulkActionRequest, actorID *uuid.UUID) (*BulkActionResponse, error) {
	// Validate action
	switch req.Action {
	case BulkActionUpdateStatus, BulkActionSoftDelete, BulkActionHardDelete,
		BulkActionMergeProperties, BulkActionReplaceProperties,
		BulkActionSetLabels, BulkActionAddLabels, BulkActionRemoveLabels:
		// valid
	default:
		return nil, apperror.ErrBadRequest.WithMessage("unknown action: " + req.Action)
	}

	// Apply default and max limit
	limit := req.Limit
	if limit <= 0 {
		limit = bulkActionDefaultLimit
	}
	if limit > bulkActionMaxLimit {
		return nil, apperror.ErrBadRequest.WithMessage(fmt.Sprintf("limit exceeds maximum of %d", bulkActionMaxLimit))
	}

	actorType, actorID := actorFromContext(ctx, actorID)

	// Reject agent-originated status-setting bulk actions. work status is owned
	// by the single-status writer; a bulk update_status or a merge/replace that
	// smuggles properties["status"] would diverge the two status copies.
	if actorType == ActorAgent {
		if req.Action == BulkActionUpdateStatus {
			return nil, workStatusWriteForbidden()
		}
		if (req.Action == BulkActionMergeProperties || req.Action == BulkActionReplaceProperties) && req.Properties != nil {
			if _, ok := req.Properties["status"]; ok {
				return nil, workStatusWriteForbidden()
			}
		}
	}

	// Date properties in merge/replace are written as supplied: the action
	// applies one JSONB object to every matched row, and those rows may span
	// several types whose schemas disagree about the same key, so per-type
	// coercion cannot be done safely in this single UPDATE. Reads normalise, so
	// these values still present as YYYY-MM-DD (issue #402; write-side gap
	// tracked separately).
	matched, affected, err := s.repo.BulkActionByFilter(ctx, BulkActionParams{
		ProjectID:  projectID,
		Filter:     req.Filter,
		Action:     req.Action,
		Value:      req.Value,
		Properties: req.Properties,
		Labels:     req.Labels,
		Limit:      limit,
		DryRun:     req.DryRun,
		ActorType:  actorType,
		ActorID:    actorID,
	})
	if err != nil {
		return nil, err
	}

	resp := &BulkActionResponse{
		Matched:  matched,
		Affected: affected,
		DryRun:   req.DryRun,
	}

	// Write journal entry for non-dry-run operations
	if !req.DryRun {
		entityType := entityTypeObject
		s.logEvent(ctx, LogParams{
			ProjectID:  projectID,
			EventType:  EventTypeBatch,
			EntityType: &entityType,
			ActorType:  actorType,
			ActorID:    actorID,
			Metadata: map[string]any{
				"action":   req.Action,
				"filter":   req.Filter,
				"matched":  matched,
				"affected": affected,
				"limit":    limit,
			},
		})
	}

	return resp, nil
}

// PatchGraphObjectTitle sets the graph object's `name` column to title.
// Implements mcp.GraphObjectPatcher. `name` is the only title carrier (#824), so
// this is what makes a session title visible to every graph API reader; writing
// properties.title would be a write no read path consults. Best-effort: returns
// an error only if the object exists and the patch fails; a missing object is
// silently ignored.
func (s *Service) PatchGraphObjectTitle(ctx context.Context, projectID, objectID, title string) error {
	pid, err := uuid.Parse(projectID)
	if err != nil {
		return fmt.Errorf("PatchGraphObjectTitle: invalid project_id %q: %w", projectID, err)
	}
	oid, err := uuid.Parse(objectID)
	if err != nil {
		return fmt.Errorf("PatchGraphObjectTitle: invalid object_id %q: %w", objectID, err)
	}

	name := title
	_, err = s.Patch(ctx, pid, oid, &PatchGraphObjectRequest{
		Name: &name,
	}, nil)
	if err != nil {
		// Object not found is non-fatal — session may not yet exist as a graph object.
		appErr, ok := errors.AsType[*apperror.Error](err)
		if ok && appErr.HTTPStatus == 404 {
			return nil
		}
		return fmt.Errorf("PatchGraphObjectTitle: %w", err)
	}
	return nil
}
