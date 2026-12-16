package extraction

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	"github.com/emergent-company/emergent.memory/domain/catalog"
	"github.com/emergent-company/emergent.memory/domain/extraction/agents"
	"github.com/emergent-company/emergent.memory/domain/graph"
	"github.com/emergent-company/emergent.memory/domain/pipeline"
	"github.com/emergent-company/emergent.memory/domain/projects"
	"github.com/emergent-company/emergent.memory/internal/testdb"
)

// These tests drive persistResults end to end for the three unknown-type
// fallbacks (design D12, extraction-settings "An object whose type is not in the
// effective schema follows the project's fallback policy"). They exist because
// the worker's fallback decision had no test of its own: 8.1 pinned the
// resolution table in domain/pipeline, not the branch it feeds.
//
// The graph service is built with a nil schema provider on purpose. That is the
// production shape for a project with no installed root and it is the reason the
// `thing` write has to validate its own properties: graph validation passes an
// unknown type straight through, so a test that saw validation here would be
// testing the provider, not the fallback.

const fallbackFixtureType = "Personnel" // deliberately absent from the schema set

type fallbackHarness struct {
	ctx       context.Context
	db        bun.IDB
	projectID string
	jobs      *ObjectExtractionJobsService
	graphRepo *graph.Repository
	worker    *ObjectExtractionWorker
	schemas   *ExtractionSchemas
	// policy is the extraction policy resolved from the seeded project, as
	// processJob resolves it once per run before the batch loop.
	policy extractionPolicy
}

// newFallbackHarness seeds a project whose stored pipeline policy selects the
// given unknown-type fallback and builds the worker persistResults needs.
func newFallbackHarness(t *testing.T, fallback string) *fallbackHarness {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping database integration test in short mode")
	}
	ctx := context.Background()
	tdb := testdb.SetupTestDBOrFail(t, ctx, "unknownfallback")
	t.Cleanup(tdb.Close)
	db := tdb.GetDB()

	projectID := seedEmbeddingProject(t, ctx, db)
	policy := pipeline.DefaultPolicy(pipeline.ModeSuggest)
	policy.Extract.UnknownTypeFallback = fallback
	raw, err := json.Marshal(policy)
	require.NoError(t, err)
	_, err = db.NewRaw(
		`UPDATE kb.projects SET pipeline_mode = ?, pipeline_policy = ?::jsonb WHERE id = ?`,
		policy.Mode, string(raw), projectID,
	).Exec(ctx)
	require.NoError(t, err)

	repo := graph.NewRepository(db, quietLogger(), tdb.Config)
	// nil schema provider: graph property validation is not an allowlist, so an
	// object of a type the provider does not know is written unvalidated.
	graphSvc := graph.NewService(repo, quietLogger(), nil, nil, nil, nil, nil, nil, nil, nil)
	jobs := NewObjectExtractionJobsService(db, quietLogger(), DefaultObjectExtractionConfig())

	return &fallbackHarness{
		ctx:       ctx,
		db:        db,
		projectID: projectID,
		jobs:      jobs,
		graphRepo: repo,
		worker: &ObjectExtractionWorker{
			jobsService:  jobs,
			graphWriter:  graphSvc,
			projectsRepo: projects.NewRepository(db, quietLogger()),
			log:          quietLogger(),
		},
		schemas: &ExtractionSchemas{
			ObjectSchemas: map[string]agents.ObjectSchema{
				"Person": {Name: "Person", Properties: map[string]agents.PropertyDef{"name": {Type: "string"}}},
			},
			RelationshipSchemas: map[string]agents.RelationshipSchema{
				"KNOWS": {Name: "KNOWS"},
			},
		},
		policy: extractionPolicy{
			StrictTypes:         policy.Extract.StrictTypes,
			UnknownTypeFallback: policy.Extract.ResolveUnknownTypeFallback(policy.Apply),
		},
	}
}

// setStoredFallback rewrites the project's stored pipeline policy to a different
// unknown-type fallback without touching the policy a run already resolved.
func (h *fallbackHarness) setStoredFallback(t *testing.T, fallback string) {
	t.Helper()
	updated := pipeline.DefaultPolicy(pipeline.ModeSuggest)
	updated.Extract.UnknownTypeFallback = fallback
	raw, err := json.Marshal(updated)
	require.NoError(t, err)
	_, err = h.db.NewRaw(
		`UPDATE kb.projects SET pipeline_mode = ?, pipeline_policy = ?::jsonb WHERE id = ?`,
		updated.Mode, string(raw), h.projectID,
	).Exec(h.ctx)
	require.NoError(t, err)
}

func (h *fallbackHarness) job() *ObjectExtractionJob {
	return &ObjectExtractionJob{ID: uuid.NewString(), ProjectID: h.projectID}
}

// objects returns the project's persisted objects' (type, properties) pairs.
func (h *fallbackHarness) objects(t *testing.T) []struct {
	Type       string         `bun:"type"`
	Properties map[string]any `bun:"properties"`
} {
	t.Helper()
	var rows []struct {
		Type       string         `bun:"type"`
		Properties map[string]any `bun:"properties"`
	}
	require.NoError(t, h.db.NewRaw(
		`SELECT type, properties FROM kb.graph_objects
		  WHERE project_id = ? AND deleted_at IS NULL ORDER BY created_at`,
		h.projectID,
	).Scan(h.ctx, &rows))
	return rows
}

func (h *fallbackHarness) quarantineRows(t *testing.T) []QuarantineEntry {
	t.Helper()
	rows, err := h.jobs.ListQuarantine(h.ctx, h.projectID, "all", 100)
	require.NoError(t, err)
	return rows
}

// processingJob inserts a job row in the state MarkCompleted writes over: it only
// updates a job that is still 'processing', so a run that must persist its
// result needs a real row and not the detached id h.job() returns.
func (h *fallbackHarness) processingJob(t *testing.T) *ObjectExtractionJob {
	t.Helper()
	var jobID string
	require.NoError(t, h.db.NewRaw(`INSERT INTO kb.object_extraction_jobs
		(id, project_id, status, created_at, updated_at)
		VALUES (gen_random_uuid(), ?, 'processing', now(), now())
		RETURNING id::text`, h.projectID).Scan(h.ctx, &jobID))
	return &ObjectExtractionJob{ID: jobID, ProjectID: h.projectID}
}

// TestPersistResultsReportsResolvedFallbackAndRejectedTypeCounts is task 8.6:
// the run result reports the fallback actually in force and a count per
// proposed type that was not accepted, for every one of the three policies.
//
// The count is per *entity*, not per type name: two Personnel mentions are two
// rejected entities, which is the information DroppedObjectTypes (deduped names)
// cannot carry. Under `thing` the entity is still written — as the root — so the
// count is the only place the run says three entities proposed a type outside the
// schema.
func TestPersistResultsReportsResolvedFallbackAndRejectedTypeCounts(t *testing.T) {
	// Two Personnel entities and one Aircraft: three rejected entities across two
	// proposed types.
	output := func() *agents.ExtractionPipelineOutput {
		return &agents.ExtractionPipelineOutput{Entities: []agents.InternalEntity{
			{TempID: "p1", Name: "Ada", Type: "Personnel", Properties: map[string]any{"role": "CEO"}},
			{TempID: "p2", Name: "Grace", Type: "Personnel", Properties: map[string]any{"role": "engineer"}},
			{TempID: "a1", Name: "Spruce Goose", Type: "Aircraft", Properties: map[string]any{"wingspan": "97m"}},
		}}
	}
	wantCounts := map[string]int{"Personnel": 2, "Aircraft": 1}

	for _, tc := range []struct {
		policy      string
		wantObjects int // quarantine/drop write none; thing writes all three
		wantDropped int
	}{
		{pipeline.UnknownTypeQuarantine, 0, 3},
		{pipeline.UnknownTypeDrop, 0, 3},
		{pipeline.UnknownTypeThing, 3, 0},
	} {
		t.Run(tc.policy, func(t *testing.T) {
			h := newFallbackHarness(t, tc.policy)

			result, err := h.worker.persistResults(h.ctx, h.job(), output(), nil, 0, nil, h.schemas, h.policy)
			require.NoError(t, err)

			require.Equal(t, tc.policy, result.ResolvedUnknownTypeFallback,
				"the run result must name the fallback actually in force")
			require.Equal(t, wantCounts, result.RejectedObjectTypeCounts,
				"one count per proposed type, counted per entity")
			require.ElementsMatch(t, []string{"Personnel", "Aircraft"}, result.DroppedObjectTypes,
				"the deduped name list keeps its existing meaning")

			require.Equal(t, tc.wantObjects, result.ObjectsCreated)
			require.Equal(t, tc.wantDropped, result.DroppedObjects)

			// The report reaches the persisted job through debug_info — the
			// surface the admin job API and `memory extraction jobs get --json`
			// read (see the PR body).
			require.Equal(t, tc.policy, result.DebugInfo["unknown_type_fallback"])
			require.Equal(t, wantCounts, result.DebugInfo["rejected_object_type_counts"])
		})
	}
}

// TestPersistResultsFoldsRejectedCountsIntoStoredDebugInfo is the two-batch test
// the single-call 8.6 test cannot be. A chunked document runs persistResults once
// per batch and accumulateBatchResults folds the run total; MarkCompleted then
// persists totalResult.DebugInfo verbatim. The report is therefore only correct
// if the fold reaches the payload, and the only place to prove that is the stored
// job record — asserting the in-memory struct would pass while the operator's row
// showed batch 1 (the defect this test was added for).
func TestPersistResultsFoldsRejectedCountsIntoStoredDebugInfo(t *testing.T) {
	h := newFallbackHarness(t, pipeline.UnknownTypeThing)
	job := h.processingJob(t)

	personnel := func(tempID, name string) agents.InternalEntity {
		return agents.InternalEntity{TempID: tempID, Name: name, Type: "Personnel"}
	}
	batchOne := &agents.ExtractionPipelineOutput{Entities: []agents.InternalEntity{
		personnel("p1", "Ada"), personnel("p2", "Grace"),
	}}
	batchTwo := &agents.ExtractionPipelineOutput{Entities: []agents.InternalEntity{
		personnel("p3", "Linus"), personnel("p4", "Barbara"),
		{TempID: "a1", Name: "Spruce Goose", Type: "Aircraft"},
	}}

	// The two batches exactly as processSingleJob drives them: persist one batch
	// at a time, fold each later batch into the first batch's result.
	total, err := h.worker.persistResults(h.ctx, job, batchOne, nil, 0, nil, h.schemas, h.policy)
	require.NoError(t, err)
	second, err := h.worker.persistResults(h.ctx, job, batchTwo, nil, 0, nil, h.schemas, h.policy)
	require.NoError(t, err)
	accumulateBatchResults(total, second)
	// The run's post-loop rewrites, exactly as processSingleJob calls them after
	// the batch loop.
	syncDebugInfoRunPayload(total)

	require.Equal(t, map[string]int{"Personnel": 4, "Aircraft": 1}, total.RejectedObjectTypeCounts,
		"the in-memory run total counts every entity across both batches")

	require.NoError(t, h.jobs.MarkCompleted(h.ctx, job.ID, *total))

	// Read the job back through the same model the admin DTO and the gateway's
	// document row are built from: this is what an operator actually sees.
	stored, err := h.jobs.FindByID(h.ctx, job.ID)
	require.NoError(t, err)
	require.NotNil(t, stored)

	require.Equal(t, "thing", stored.DebugInfo["unknown_type_fallback"],
		"the stored payload must name the resolved fallback")
	require.Equal(t, map[string]any{"Personnel": float64(4), "Aircraft": float64(1)},
		stored.DebugInfo["rejected_object_type_counts"],
		"the stored payload must carry the folded counts, not batch 1's {Personnel: 2}")
	require.Equal(t, float64(5), stored.DebugInfo["objects_created"],
		"every run-total key backed by a struct field is rebuilt from the fold")
	require.Equal(t, []any{"Personnel", "Aircraft"}, stored.DebugInfo["dropped_object_types"])
	require.Equal(t, float64(0), stored.DebugInfo["dropped_objects"],
		"thing writes each entity as the root, so nothing is dropped")
	require.Equal(t, float64(5), stored.DebugInfo["quarantined"],
		"thing records one quarantine row per rewritten entity")
	// All three proposed keys are run totals now. entity_count is what each batch
	// proposed (len(output.Entities)) and TotalItems is the column MarkCompleted
	// writes from that same expression, so the rebuild keeps them in step: the
	// payload reports the run's 5, not batch 1's 2. relationship_count and
	// orphan_rate were the same shape and are folded by dev (#1622, fixed by
	// #1625): ProposedRelationships and OrphanEntities accumulate, and
	// syncDebugInfoProposedTotals rewrites both keys from them. These two
	// entities have no relationships, so every entity is an orphan: 0 proposed
	// relationships and an orphan_rate of 5/5.
	require.Equal(t, float64(5), stored.DebugInfo["entity_count"],
		"entity_count is folded from TotalItems so it agrees with total_items in the same record")
	require.Equal(t, float64(0), stored.DebugInfo["relationship_count"],
		"relationship_count is the folded ProposedRelationships, not batch 1's")
	require.Equal(t, float64(1), stored.DebugInfo["orphan_rate"],
		"orphan_rate is re-derived over the folded totals, not batch 1's rate")
	require.Equal(t, 5, stored.TotalItems,
		"the persisted column the payload now agrees with (dev #1616 folds it)")
}

// TestPersistResultsReportsResolvedFallbackWithoutRejections pins the other half
// of the report: a run that rejected nothing still says which policy was in
// force, so a run's result is self-describing rather than silent about the rule
// it applied.
func TestPersistResultsReportsResolvedFallbackWithoutRejections(t *testing.T) {
	h := newFallbackHarness(t, pipeline.UnknownTypeThing)
	output := &agents.ExtractionPipelineOutput{Entities: []agents.InternalEntity{
		{TempID: "p1", Name: "Ada", Type: "Person"}, // installed, so nothing is rejected
	}}

	result, err := h.worker.persistResults(h.ctx, h.job(), output, nil, 0, nil, h.schemas, h.policy)
	require.NoError(t, err)

	require.Equal(t, pipeline.UnknownTypeThing, result.ResolvedUnknownTypeFallback)
	require.Empty(t, result.RejectedObjectTypeCounts, "nothing was rejected, so there is no count to report")
	require.Equal(t, 1, result.ObjectsCreated)
	require.Equal(t, 0, result.DroppedObjects)
}

// TestPersistResultsUnknownTypeQuarantine pins the default branch: an object
// whose type is outside the effective schema is not written, and exactly one
// quarantine row retains its payload.
func TestPersistResultsUnknownTypeQuarantine(t *testing.T) {
	h := newFallbackHarness(t, pipeline.UnknownTypeQuarantine)
	output := &agents.ExtractionPipelineOutput{Entities: []agents.InternalEntity{{
		TempID: "p1", Name: "Ada", Type: fallbackFixtureType,
		Description: "an invented type",
		Properties:  map[string]any{"role": "CEO"},
	}}}

	result, err := h.worker.persistResults(h.ctx, h.job(), output, nil, 0, nil, h.schemas, h.policy)
	require.NoError(t, err)

	require.Empty(t, h.objects(t), "quarantine must write no graph object")
	rows := h.quarantineRows(t)
	require.Len(t, rows, 1, "one quarantine row per rejected object")
	require.Equal(t, "object", rows[0].Kind)
	require.Equal(t, fallbackFixtureType, rows[0].TypeName)
	require.Equal(t, QuarantineReasonUnknownType, rows[0].Reason)
	require.Nil(t, rows[0].ObjectID, "a payload that was not written has no object to point at")
	require.Equal(t, "Ada", rows[0].Payload["name"])

	require.Equal(t, 0, result.ObjectsCreated)
	require.Equal(t, 1, result.DroppedObjects)
	require.Equal(t, 1, result.Quarantined)
	require.Equal(t, []string{fallbackFixtureType}, result.DroppedObjectTypes)
}

// TestPersistResultsTwoBatchesUseTheRunPolicy is the #1624 regression on a
// chunked document: the fallback is resolved once per run, so a policy edited
// while the job is in flight must not change the batches that follow. The
// harness seeds quarantine and the run's policy is resolved from it; the stored
// policy then flips to thing, which is what a per-batch read would have applied
// to the second batch.
func TestPersistResultsTwoBatchesUseTheRunPolicy(t *testing.T) {
	h := newFallbackHarness(t, pipeline.UnknownTypeQuarantine)
	runPolicy := h.policy
	h.setStoredFallback(t, pipeline.UnknownTypeThing)

	for batch := 1; batch <= 2; batch++ {
		output := &agents.ExtractionPipelineOutput{Entities: []agents.InternalEntity{{
			TempID: fmt.Sprintf("p%d", batch),
			Name:   fmt.Sprintf("Ada %d", batch),
			Type:   fallbackFixtureType,
		}}}
		_, err := h.worker.persistResults(h.ctx, h.job(), output, nil, 0, nil, h.schemas, runPolicy)
		require.NoError(t, err)
	}

	require.Empty(t, h.objects(t),
		"the run's quarantine policy applies to every batch, not only the first")
	rows := h.quarantineRows(t)
	require.Len(t, rows, 2, "both batches' rejected objects are retained for review")
}

// TestPersistResultsUnknownTypeDrop pins the drop branch: neither an object nor a
// quarantine row is written, and the run reports the type as dropped.
func TestPersistResultsUnknownTypeDrop(t *testing.T) {
	h := newFallbackHarness(t, pipeline.UnknownTypeDrop)
	output := &agents.ExtractionPipelineOutput{Entities: []agents.InternalEntity{{
		TempID: "p1", Name: "Ada", Type: fallbackFixtureType,
	}}}

	result, err := h.worker.persistResults(h.ctx, h.job(), output, nil, 0, nil, h.schemas, h.policy)
	require.NoError(t, err)

	require.Empty(t, h.objects(t), "drop must write no graph object")
	require.Empty(t, h.quarantineRows(t), "drop must write no quarantine row")

	require.Equal(t, 0, result.ObjectsCreated)
	require.Equal(t, 1, result.DroppedObjects)
	require.Equal(t, 0, result.Quarantined)
	require.Equal(t, []string{fallbackFixtureType}, result.DroppedObjectTypes)
}

// TestPersistResultsUnknownTypeThing pins the fallback branch end to end: the
// object is written as the reserved root, every proposed property — core and
// free alike — stays top-level, the `_unclassified` marker carries only
// review/provenance metadata, the quarantine row keeps the proposed type and
// points at the persisted object, and the type list the extractor is asked to
// produce is unchanged.
func TestPersistResultsUnknownTypeThing(t *testing.T) {
	h := newFallbackHarness(t, pipeline.UnknownTypeThing)
	job := h.job()
	docID := "11111111-1111-4111-8111-111111111111"
	job.DocumentID = &docID
	output := &agents.ExtractionPipelineOutput{Entities: []agents.InternalEntity{{
		TempID: "p1", Name: "Ada", Type: fallbackFixtureType,
		Description: "an invented type",
		Properties: map[string]any{
			"role": "CEO",                     // not declared by the root
			"url":  "https://example.com/ada", // declared by the root
		},
	}}}

	result, err := h.worker.persistResults(h.ctx, job, output, nil, 0, nil, h.schemas, h.policy)
	require.NoError(t, err)

	objects := h.objects(t)
	require.Len(t, objects, 1, "thing must write one graph object")
	require.Equal(t, catalog.RootTypeName, objects[0].Type)

	props := objects[0].Properties
	require.Equal(t, "Ada", props["name"])
	require.Equal(t, "an invented type", props["description"])
	require.Equal(t, "https://example.com/ada", props["url"], "a root-declared property the entity proposed stays top level")
	require.Equal(t, "CEO", props["role"], "an arbitrary free property stays top level on the Thing object")

	marker, ok := props[unclassifiedMarkerKey].(map[string]any)
	require.True(t, ok, "_unclassified marker must be present")
	require.Equal(t, fallbackFixtureType, marker["proposed_type"])
	require.Equal(t, QuarantineReasonUnknownType, marker["reason"])
	require.Equal(t, job.ID, marker["job_id"])
	require.Equal(t, docID, marker["document_id"], "the marker names the document that proposed the type")
	require.NotContains(t, marker, "proposed_properties",
		"new fallback writes keep proposed content top-level; the marker is metadata only")

	rows := h.quarantineRows(t)
	require.Len(t, rows, 1, "the proposed type is still recorded once per object")
	require.Equal(t, fallbackFixtureType, rows[0].TypeName)
	require.NotNil(t, rows[0].ObjectID, "the row must point at the persisted object")
	require.NotEqual(t, uuid.Nil.String(), *rows[0].ObjectID)

	var objectID string
	require.NoError(t, h.db.NewRaw(
		`SELECT id::text FROM kb.graph_objects WHERE project_id = ? AND deleted_at IS NULL`,
		h.projectID,
	).Scan(h.ctx, &objectID))
	require.Equal(t, objectID, *rows[0].ObjectID, "object_id must be the written object's id")

	require.Equal(t, 1, result.ObjectsCreated)
	require.Equal(t, 0, result.DroppedObjects, "a persisted fallback is not a dropped object")
	require.Equal(t, 1, result.Quarantined)

	// The root is injected for that write only: the caller's schema set — which
	// is both the allowlist and the type list rendered into the extraction
	// prompt — is unchanged.
	require.NotContains(t, h.schemas.ObjectSchemas, catalog.RootTypeName)
	prompt := agents.BuildEntityExtractionPrompt("Ada works at Javu.", h.schemas.ObjectSchemas, nil, nil)
	require.Contains(t, prompt, "Extract ONLY these types: Person")
	require.NotContains(t, prompt, catalog.RootTypeName, "the fallback type must not be offered to the extractor")
}

// TestPersistResultsUnknownTypeThingKeepsSameNameProposalsApart is the #1594
// regression: one run can propose the same name under two different types (a
// document that says Acme is a Vendor and another that says Acme is a Customer).
// Those are two entities, so the fallback must write two root objects. A
// name-only key upserts the second onto the first and replaces its
// `_unclassified` marker, leaving a later reclassification pass with a record of
// only the last proposal.
func TestPersistResultsUnknownTypeThingKeepsSameNameProposalsApart(t *testing.T) {
	h := newFallbackHarness(t, pipeline.UnknownTypeThing)
	output := &agents.ExtractionPipelineOutput{Entities: []agents.InternalEntity{
		{TempID: "v", Name: "Acme", Type: "Vendor", Properties: map[string]any{"role": "supplier"}},
		{TempID: "c", Name: "Acme", Type: "Customer", Properties: map[string]any{"role": "buyer"}},
	}}

	result, err := h.worker.persistResults(h.ctx, h.job(), output, nil, 0, nil, h.schemas, h.policy)
	require.NoError(t, err)

	objects := h.objects(t)
	require.Len(t, objects, 2, "two proposed types sharing a name must not collapse onto one root object")

	proposed := make(map[string]string, len(objects))
	for _, obj := range objects {
		require.Equal(t, catalog.RootTypeName, obj.Type)
		require.Equal(t, "Acme", obj.Properties["name"], "both objects keep the shared display name")
		marker, ok := obj.Properties[unclassifiedMarkerKey].(map[string]any)
		require.True(t, ok, "each proposal carries its own marker")
		proposedType, ok := marker["proposed_type"].(string)
		require.True(t, ok)
		role, _ := obj.Properties["role"].(string)
		proposed[proposedType] = role
	}
	require.Equal(t, map[string]string{"Vendor": "supplier", "Customer": "buyer"}, proposed,
		"each object keeps its own top-level proposal content, not the last write's")

	rows := h.quarantineRows(t)
	require.Len(t, rows, 2, "each proposal keeps its own quarantine row")
	objectIDs := make(map[string]bool, len(rows))
	for _, row := range rows {
		require.NotNil(t, row.ObjectID, "each row points at the object carrying its proposal")
		objectIDs[*row.ObjectID] = true
	}
	require.Len(t, objectIDs, 2, "the two rows point at two distinct objects")

	require.Equal(t, 2, result.ObjectsCreated)
	require.Equal(t, 0, result.DroppedObjects)
}

// TestPersistResultsUnknownTypeThingStillCollapsesRepeatedMention pins the other
// half of #1594: scoping the key to the proposed type must not turn a repeated
// mention of one entity into duplicate root objects.
func TestPersistResultsUnknownTypeThingStillCollapsesRepeatedMention(t *testing.T) {
	h := newFallbackHarness(t, pipeline.UnknownTypeThing)
	output := &agents.ExtractionPipelineOutput{Entities: []agents.InternalEntity{
		{TempID: "a", Name: "Acme", Type: "Vendor"},
		{TempID: "b", Name: "Acme", Type: "Vendor"},
	}}

	result, err := h.worker.persistResults(h.ctx, h.job(), output, nil, 0, nil, h.schemas, h.policy)
	require.NoError(t, err)

	require.Len(t, h.objects(t), 1, "the same (name, proposed type) mention still dedupes")
	require.Equal(t, 1, result.ObjectsCreated)
	require.Equal(t, 1, result.ObjectsMerged)
}

// TestPersistResultsUnknownTypeThingPreservesMalformedRootProperty pins the
// lenient fallback contract: a Thing object whose declared core property does
// not satisfy the catalogue root definition is still written, the raw malformed
// value stays top-level, and the violation is recorded under
// `_schema_violations` instead of quarantining or losing the payload.
func TestPersistResultsUnknownTypeThingPreservesMalformedRootProperty(t *testing.T) {
	h := newFallbackHarness(t, pipeline.UnknownTypeThing)
	output := &agents.ExtractionPipelineOutput{Entities: []agents.InternalEntity{{
		TempID: "p1", Name: "Ada", Type: fallbackFixtureType,
		Properties: map[string]any{"url": "not a url"},
	}}}

	result, err := h.worker.persistResults(h.ctx, h.job(), output, nil, 0, nil, h.schemas, h.policy)
	require.NoError(t, err)

	objects := h.objects(t)
	require.Len(t, objects, 1, "a malformed core value must not drop the fallback payload")
	require.Equal(t, catalog.RootTypeName, objects[0].Type)
	require.Equal(t, "Ada", objects[0].Properties["name"])
	require.Equal(t, "not a url", objects[0].Properties["url"],
		"the malformed core value is preserved verbatim at its top-level key")
	require.Equal(t, 1, graph.SchemaViolationCount(objects[0].Properties),
		"the violation must be recorded under _schema_violations")
	violations, ok := objects[0].Properties[graph.SchemaViolationsProperty].([]any)
	require.True(t, ok, "the violation list survives the JSON round-trip")
	require.Contains(t, violations[0], "url")
	require.Equal(t, 1, result.ObjectsCreated)
	require.Equal(t, 0, result.DroppedObjects)
	require.Equal(t, 1, result.Quarantined, "the row points at the persisted object")
}

// TestPersistResultsUnknownTypeThingLeavesRelationshipsQuarantined pins the
// stated bound: a relationship type has no root fallback, so `thing` retains an
// unknown relationship in quarantine (as `quarantine` does) instead of inventing
// a relationship type, and `drop` discards it.
func TestPersistResultsUnknownTypeThingLeavesRelationshipsQuarantined(t *testing.T) {
	h := newFallbackHarness(t, pipeline.UnknownTypeThing)
	output := &agents.ExtractionPipelineOutput{
		Entities: []agents.InternalEntity{
			{TempID: "a", Name: "Ada", Type: "Person"},
			{TempID: "b", Name: "Grace", Type: "Person"},
		},
		Relationships: []agents.ExtractedRelationship{
			{SourceRef: "a", TargetRef: "b", Type: "REPORTS_TO"},
		},
	}

	result, err := h.worker.persistResults(h.ctx, h.job(), output, nil, 0, nil, h.schemas, h.policy)
	require.NoError(t, err)

	require.Equal(t, 2, result.ObjectsCreated, "known types are unaffected")
	require.Equal(t, 0, result.RelationshipsCreated, "an unknown relationship type is not written")

	rows := h.quarantineRows(t)
	require.Len(t, rows, 1)
	require.Equal(t, "relationship", rows[0].Kind)
	require.Equal(t, "REPORTS_TO", rows[0].TypeName)
	require.Nil(t, rows[0].ObjectID)
}

// TestPersistResultsUnknownTypeDropDiscardsRelationships is the other half of the
// relationship bound: `drop` writes nothing, including an unknown relationship.
func TestPersistResultsUnknownTypeDropDiscardsRelationships(t *testing.T) {
	h := newFallbackHarness(t, pipeline.UnknownTypeDrop)
	output := &agents.ExtractionPipelineOutput{
		Entities: []agents.InternalEntity{
			{TempID: "a", Name: "Ada", Type: "Person"},
			{TempID: "b", Name: "Grace", Type: "Person"},
		},
		Relationships: []agents.ExtractedRelationship{
			{SourceRef: "a", TargetRef: "b", Type: "REPORTS_TO"},
		},
	}

	result, err := h.worker.persistResults(h.ctx, h.job(), output, nil, 0, nil, h.schemas, h.policy)
	require.NoError(t, err)

	require.Equal(t, 0, result.RelationshipsCreated)
	require.Empty(t, h.quarantineRows(t))
	require.Equal(t, 1, result.DroppedRelationships)
}

// TestPersistResultsUnknownTypeThingMarkerIsSearchable pins the searchability
// half of 8.4: the proposed type a `thing` object records is queryable through
// the graph's property filters.
//
// It uses the property-filter path on purpose and not full-text search:
// kb.graph_object_fts indexes key, name, type, canonical_id and
// properties->>'title'|'name'|'description', so the marker is invisible to FTS
// and a test written against it would pass for the wrong reason.
func TestPersistResultsUnknownTypeThingMarkerIsSearchable(t *testing.T) {
	h := newFallbackHarness(t, pipeline.UnknownTypeThing)
	output := &agents.ExtractionPipelineOutput{Entities: []agents.InternalEntity{
		{TempID: "a", Name: "Ada", Type: "Personnel", Properties: map[string]any{"role": "CEO"}},
		{TempID: "b", Name: "Spruce Goose", Type: "Aircraft", Properties: map[string]any{"wingspan": "97m"}},
	}}

	_, err := h.worker.persistResults(h.ctx, h.job(), output, nil, 0, nil, h.schemas, h.policy)
	require.NoError(t, err)
	require.Len(t, h.objects(t), 2, "both unknown types are persisted under the root")

	projectID, err := uuid.Parse(h.projectID)
	require.NoError(t, err)

	// A filter on the nested marker path returns only the object whose proposed
	// type matches — proving the value is stored where a filter can reach it.
	matches, err := h.graphRepo.List(h.ctx, graph.ListParams{
		ProjectID: projectID,
		PropertyFilters: []graph.PropertyFilter{
			{Path: unclassifiedMarkerKey + ".proposed_type", Op: "eq", Value: "Personnel"},
		},
	})
	require.NoError(t, err)
	require.Len(t, matches, 1, "property filter must select exactly the Personnel proposal")
	require.Equal(t, "Ada", *matches[0].Name)
	require.Equal(t, catalog.RootTypeName, matches[0].Type)

	// And the reason recorded beside it is filterable too, so a review surface
	// can select every fallback write without knowing the proposed types.
	byReason, err := h.graphRepo.List(h.ctx, graph.ListParams{
		ProjectID: projectID,
		PropertyFilters: []graph.PropertyFilter{
			{Path: unclassifiedMarkerKey + ".reason", Op: "eq", Value: QuarantineReasonUnknownType},
		},
	})
	require.NoError(t, err)
	require.Len(t, byReason, 2, "both fallback writes carry the rejection reason")
}

// failingGraphWriter fails every object write, so the fallback's writer-error
// path can be driven without injecting a database fault.
type failingGraphWriter struct{ err error }

func (f *failingGraphWriter) Create(_ context.Context, _ uuid.UUID, _ *graph.CreateGraphObjectRequest, _ *uuid.UUID) (*graph.GraphObjectResponse, error) {
	return nil, f.err
}

func (f *failingGraphWriter) CreateOrUpdate(_ context.Context, _ uuid.UUID, _ *graph.CreateGraphObjectRequest, _ *uuid.UUID) (*graph.GraphObjectResponse, bool, error) {
	return nil, false, f.err
}

func (f *failingGraphWriter) CreateRelationship(_ context.Context, _ uuid.UUID, _ *graph.CreateGraphRelationshipRequest, _ *uuid.UUID) (*graph.GraphRelationshipResponse, error) {
	return nil, f.err
}

// TestPersistResultsUnknownTypeThingQuarantinesFailedWrite pins the third way a
// `thing` write can end: a graph writer error must not drop the extraction. The
// payload is retained in quarantine with the proposed type, exactly as a write
// the root definition refuses is. Both writer paths are covered — the named
// entity upsert and the unnamed entity create.
func TestPersistResultsUnknownTypeThingQuarantinesFailedWrite(t *testing.T) {
	for _, tc := range []struct {
		name   string
		entity agents.InternalEntity
	}{
		{
			name: "upsert path",
			entity: agents.InternalEntity{
				TempID: "p1", Name: "Ada", Type: fallbackFixtureType,
				Description: "an invented type",
				Properties:  map[string]any{"role": "CEO"},
			},
		},
		{
			name: "create path (no name)",
			entity: agents.InternalEntity{
				TempID: "p1", Type: fallbackFixtureType,
				Description: "an invented type",
				Properties:  map[string]any{"role": "CEO"},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newFallbackHarness(t, pipeline.UnknownTypeThing)
			h.worker.graphWriter = &failingGraphWriter{err: errors.New("simulated graph write failure")}

			result, err := h.worker.persistResults(
				h.ctx,
				h.job(),
				&agents.ExtractionPipelineOutput{Entities: []agents.InternalEntity{tc.entity}},
				nil, 0, nil, h.schemas, h.policy,
			)
			require.NoError(t, err)

			require.Empty(t, h.objects(t), "a failed fallback write must not persist an object")

			rows := h.quarantineRows(t)
			require.Len(t, rows, 1, "the failed fallback payload is retained for review")
			require.Equal(t, "object", rows[0].Kind)
			require.Equal(t, fallbackFixtureType, rows[0].TypeName, "the row keeps the proposed type")
			require.Equal(t, QuarantineReasonUnknownType, rows[0].Reason)
			require.Nil(t, rows[0].ObjectID, "no object was written to point at")
			require.Equal(t, tc.entity.Name, rows[0].Payload["name"])
			props, ok := rows[0].Payload["properties"].(map[string]any)
			require.True(t, ok, "the proposed properties are retained")
			require.Equal(t, "CEO", props["role"])

			require.Equal(t, 0, result.ObjectsCreated)
			require.Equal(t, 0, result.ObjectsMerged)
			require.Equal(t, 1, result.DroppedObjects, "an unwritten fallback is a dropped object")
			require.Equal(t, 1, result.Quarantined)
		})
	}
}
