package graph

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// TestConsolidationSimilarityCursorUsesFloorForNull pins the band-3 cursor
// contract: a NULL similarity sorts at -1 by the SQL COALESCE, so the cursor
// must encode that same floor. Encoding a NULL score as "no cursor" ended a
// full page early and the caller read a truncated queue as drained.
func TestConsolidationSimilarityCursorUsesFloorForNull(t *testing.T) {
	at := time.Date(2025, 3, 4, 5, 6, 7, 0, time.UTC)
	id := uuid.MustParse("550e8400-e29b-41d4-a716-446655440000")

	require.Equal(t, float32(-1), consolidationSimilarityOrFloor(nil),
		"a NULL score must encode at the ordering floor")

	encoded := encodeConsolidationSimilarityCursor(consolidationSimilarityOrFloor(nil), at, id)
	require.NotEmpty(t, encoded)

	decoded, err := decodeConsolidationSimilarityCursor(encoded)
	require.NoError(t, err)
	require.Equal(t, consolidationSimilarityCursorOrder, decoded.Order)
	require.Equal(t, consolidationSimilarityFloor, decoded.Similarity)
	require.True(t, at.Equal(decoded.CreatedAt))
	require.Equal(t, id, decoded.ID)

	// A scored row keeps its own value; only NULL is mapped to the floor.
	score := float32(0.92)
	require.Equal(t, score, consolidationSimilarityOrFloor(&score))
}
