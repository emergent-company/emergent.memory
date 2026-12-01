package extraction

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/extraction/agents"
	"github.com/emergent-company/emergent.memory/domain/pipeline"
)

// proposedBatch builds the result persistResults produces for one batch: the
// payload carries that batch's own proposed counts, which is exactly what the
// fold has to replace once a document runs in more than one batch (#1622).
func proposedBatch(entities, relationships, orphanEntities int) *ObjectExtractionResults {
	rate := 0.0
	if entities > 0 {
		rate = float64(orphanEntities) / float64(entities)
	}
	return &ObjectExtractionResults{
		TotalItems:            entities,
		ProcessedItems:        entities,
		ProposedRelationships: relationships,
		OrphanEntities:        orphanEntities,
		DebugInfo: JSON{
			"entity_count":       entities,
			"relationship_count": relationships,
			"orphan_rate":        rate,
		},
	}
}

// TestAccumulateBatchResultsFoldsProposedCounts pins the two new folded fields.
// Neither has a persisted column to rebuild from, so taking them from the first
// batch would leave debug_info.relationship_count and orphan_rate describing
// batch 1 for the rest of the run (#1622).
func TestAccumulateBatchResultsFoldsProposedCounts(t *testing.T) {
	total := proposedBatch(4, 1, 2)
	accumulateBatchResults(total, proposedBatch(6, 4, 1))
	accumulateBatchResults(total, proposedBatch(2, 1, 0))

	require.Equal(t, 6, total.ProposedRelationships, "proposed relationships are summed, not taken from the first batch")
	require.Equal(t, 3, total.OrphanEntities, "orphan entities are summed, so the run's ratio can be recomputed")
}

// TestSyncDebugInfoProposedTotalsRebuildsRunTotals is the #1622 regression: a
// two-batch run's stored payload must carry the run's relationship_count and
// orphan_rate, not the first batch's. Both mutations called out in the issue
// (keeping batch 1's count, keeping batch 1's ratio) and the third plausible
// one (averaging the rates) fail the assertions below.
func TestSyncDebugInfoProposedTotalsRebuildsRunTotals(t *testing.T) {
	// 4 entities, 1 relationship, 2 orphans (rate 0.5) in batch 1;
	// 6 entities, 4 relationships, 1 orphan (rate 1/6) in batch 2.
	total := proposedBatch(4, 1, 2)
	accumulateBatchResults(total, proposedBatch(6, 4, 1))

	syncDebugInfoProposedTotals(total)

	require.Equal(t, 5, total.DebugInfo["relationship_count"],
		"relationship_count is the sum of what every batch proposed")
	require.Equal(t, 3.0/10.0, total.DebugInfo["orphan_rate"],
		"orphan_rate is the ratio recomputed over the folded proposals")

	// The batch-1 and averaged values are distinct from the run's here, so a
	// sync that reverted to either one reds.
	require.NotEqual(t, 1, total.DebugInfo["relationship_count"],
		"batch 1's proposed count must not survive the fold")
	require.NotEqual(t, 0.5, total.DebugInfo["orphan_rate"],
		"batch 1's ratio must not survive the fold")
	require.NotEqual(t, (0.5+1.0/6.0)/2, total.DebugInfo["orphan_rate"],
		"orphan_rate is a ratio over the run's proposals, not a mean of batch rates")
}

// TestSyncDebugInfoProposedTotalsSingleBatchAndEmpty pins the boundaries: a
// single-batch payload is already the run's, and a result that never had a
// payload must not grow keys it never had.
func TestSyncDebugInfoProposedTotalsSingleBatchAndEmpty(t *testing.T) {
	single := proposedBatch(4, 2, 1)
	syncDebugInfoProposedTotals(single)
	require.Equal(t, 2, single.DebugInfo["relationship_count"])
	require.Equal(t, 0.25, single.DebugInfo["orphan_rate"])

	bare := &ObjectExtractionResults{}
	syncDebugInfoProposedTotals(bare)
	require.Nil(t, bare.DebugInfo, "sync must not invent a payload")
	require.Equal(t, 0.0, bare.OrphanRate())
	syncDebugInfoProposedTotals(nil) // must not panic

	var nilResults *ObjectExtractionResults
	require.Equal(t, 0.0, nilResults.OrphanRate())
}

// markableJob inserts the 'processing' row MarkCompleted writes over: that
// update only applies while the job is processing, so the stored-payload test
// needs a real row and not a detached id.
func (h *fallbackHarness) markableJob(t *testing.T) *ObjectExtractionJob {
	t.Helper()
	var jobID string
	require.NoError(t, h.db.NewRaw(`INSERT INTO kb.object_extraction_jobs
		(id, project_id, status, created_at, updated_at)
		VALUES (gen_random_uuid(), ?, 'processing', now(), now())
		RETURNING id::text`, h.projectID).Scan(h.ctx, &jobID))
	return &ObjectExtractionJob{ID: jobID, ProjectID: h.projectID}
}

// TestMarkCompletedStoresRunProposedTotalsFromEveryBatch is the stored-payload
// half of #1622: drive two real persistResults batches, fold them the way the
// worker does, and read the payload back from the job row MarkCompleted writes.
func TestMarkCompletedStoresRunProposedTotalsFromEveryBatch(t *testing.T) {
	h := newFallbackHarness(t, pipeline.UnknownTypeQuarantine)
	job := h.markableJob(t)

	// Batch 1: 4 entities, one edge, so c and d are orphans (rate 0.5).
	batch1 := &agents.ExtractionPipelineOutput{
		Entities: []agents.InternalEntity{
			{TempID: "a", Name: "Ada", Type: "Person"},
			{TempID: "b", Name: "Grace", Type: "Person"},
			{TempID: "c", Name: "Edsger", Type: "Person"},
			{TempID: "d", Name: "Barbara", Type: "Person"},
		},
		Relationships: []agents.ExtractedRelationship{
			{SourceRef: "a", TargetRef: "b", Type: "KNOWS"},
		},
	}
	// Batch 2: 6 entities and 4 edges; j is the only entity without one.
	batch2 := &agents.ExtractionPipelineOutput{
		Entities: []agents.InternalEntity{
			{TempID: "e", Name: "Alan", Type: "Person"},
			{TempID: "f", Name: "Frances", Type: "Person"},
			{TempID: "g", Name: "Jean", Type: "Person"},
			{TempID: "h", Name: "Margaret", Type: "Person"},
			{TempID: "i", Name: "Ken", Type: "Person"},
			{TempID: "j", Name: "Linus", Type: "Person"},
		},
		Relationships: []agents.ExtractedRelationship{
			{SourceRef: "e", TargetRef: "f", Type: "KNOWS"},
			{SourceRef: "e", TargetRef: "g", Type: "KNOWS"},
			{SourceRef: "f", TargetRef: "g", Type: "KNOWS"},
			{SourceRef: "h", TargetRef: "i", Type: "KNOWS"},
		},
	}

	first, err := h.worker.persistResults(h.ctx, job, batch1, nil, 0, nil, h.schemas, h.policy)
	require.NoError(t, err)
	second, err := h.worker.persistResults(h.ctx, job, batch2, nil, 0, nil, h.schemas, h.policy)
	require.NoError(t, err)

	accumulateBatchResults(first, second)
	syncDebugInfoProposedTotals(first)
	require.NoError(t, h.jobs.MarkCompleted(h.ctx, job.ID, *first))

	stored := new(ObjectExtractionJob)
	require.NoError(t, h.db.NewSelect().Model(stored).Where("id = ?", job.ID).Scan(h.ctx))

	require.Equal(t, 10, stored.TotalItems, "the folded proposed entity count")
	require.Equal(t, float64(5), stored.DebugInfo["relationship_count"],
		"the stored payload carries both batches' proposed relationships")
	require.Equal(t, 0.3, stored.DebugInfo["orphan_rate"],
		"the stored payload's ratio is over the run's proposals")
	require.NotEqual(t, float64(1), stored.DebugInfo["relationship_count"],
		"batch 1's proposed count must not survive the fold")
	require.NotEqual(t, 0.5, stored.DebugInfo["orphan_rate"],
		"batch 1's ratio must not survive the fold")
}
