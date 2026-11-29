package graph

import (
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"
)

// TestFindHeadByExternalRefQueryPinsIndexPredicate guards the one predicate that
// makes idx_graph_objects_external_ref usable. The partial index is predicated on
// `properties ? 'external_id'`, and Postgres's predicate prover does not infer
// that from `properties->>'external_id' = ?`; without the explicit existence test
// every GitHub webhook sequentially scans kb.graph_objects.
func TestFindHeadByExternalRefQueryPinsIndexPredicate(t *testing.T) {
	db := bun.NewDB(nil, pgdialect.New())
	var obj GraphObject

	q := newFindHeadByExternalRefQuery(
		db, &obj, uuid.New(), nil, "GitHubReviewLane",
		NewExternalRef(uuid.New(), "acme/repo#7", "security"),
	)
	sql := fmt.Sprint(q)

	assert.Contains(t, sql, "properties ? 'external_id'",
		"the query must repeat the index's jsonb existence predicate")
	assert.Contains(t, sql, "properties->>'source_id' =",
		"the query must still scope by source registration")
	assert.Contains(t, sql, "properties->>'external_id' = ",
		"the query must still match the external coordinate")
	assert.Contains(t, sql, "supersedes_id IS NULL")
	assert.Contains(t, sql, "branch_id IS NULL")
	assert.Contains(t, sql, "version DESC")
}
