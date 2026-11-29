package graph

import (
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"
)

// TestFindHeadByExternalRefQueryPinsIndexPredicate guards the predicate that
// made 00331's partial index usable: it was predicated on
// `properties ? 'external_id'`, and Postgres does not infer that from
// `properties->>'external_id' = ?`. 00334 replaced the index with a unique one
// predicated on the HEAD predicates, so the existence test is now redundant but
// still implied — keeping it means the lookup is index-usable on either index
// shape, and dropping it would silently reintroduce a sequential scan on a
// database where the swap has not run.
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
