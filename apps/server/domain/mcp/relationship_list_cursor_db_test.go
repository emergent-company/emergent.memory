package mcp

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestListRelationshipsCursorPaginates pins #2031: relationship-list advertised
// a paginated result (has_more plus next_cursor) but had no cursor input, so
// every call returned the same first page. Walking the listing with the cursor
// the response returns must visit every relationship exactly once.
func TestListRelationshipsCursorPaginates(t *testing.T) {
	db := connectTestDB(t)
	_, projectID := seedProject(t, db)
	a := insertGraphObject(t, db, projectID, "Law", "law-a")
	b := insertGraphObject(t, db, projectID, "Law", "law-b")
	c := insertGraphObject(t, db, projectID, "Law", "law-c")
	d := insertGraphObject(t, db, projectID, "Law", "law-d")

	for _, dst := range []string{b, c, d} {
		insertRelationship(t, db, projectID, "CITES", a, dst)
	}

	svc := newEntityCreateDedupService(t, db)
	ctx := context.Background()

	seen := map[string]bool{}
	cursor := ""
	for page := 0; page < 10; page++ {
		args := map[string]any{"type": "CITES", "limit": float64(1)}
		if cursor != "" {
			args["cursor"] = cursor
		}

		res, err := svc.executeListRelationships(ctx, projectID, args)
		require.NoError(t, err)
		m := parseResultMap(t, res)

		items, ok := m["data"].([]any)
		require.True(t, ok, "data must be a list, got %T", m["data"])
		for _, raw := range items {
			item, ok := raw.(map[string]any)
			require.True(t, ok)
			id, _ := item["id"].(string)
			require.NotEmpty(t, id)
			require.False(t, seen[id], "relationship %s returned on two pages", id)
			seen[id] = true
		}

		next, _ := m["next_cursor"].(string)
		if next == "" {
			assert.Equal(t, false, m["has_more"], "a terminal page must not claim more results")
			break
		}
		// next_cursor is part of the pagination contract, not verbose metadata.
		assert.Equal(t, true, m["has_more"])
		cursor = next
	}

	assert.Len(t, seen, 3, "paging through the cursor must reach every relationship")
}

// TestListRelationshipsRejectsInvalidCursor proves the cursor is validated
// rather than silently ignored: a bogus token must fail the call instead of
// replaying the first page.
func TestListRelationshipsRejectsInvalidCursor(t *testing.T) {
	db := connectTestDB(t)
	_, projectID := seedProject(t, db)
	svc := newEntityCreateDedupService(t, db)

	_, err := svc.executeListRelationships(context.Background(), projectID, map[string]any{
		"cursor": "not-a-cursor",
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid cursor")
}
