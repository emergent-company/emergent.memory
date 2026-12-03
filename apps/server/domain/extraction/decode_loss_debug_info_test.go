package extraction

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/extraction/agents"
)

// TestSyncDebugInfoRunTotalsFoldsDecodeLoss pins the run-total path for the
// counters #1826 wants visible on the job: a chunked document's debug_info must
// report the whole run's loss, not the last batch's (or nothing at all).
func TestSyncDebugInfoRunTotalsFoldsDecodeLoss(t *testing.T) {
	total := &ObjectExtractionResults{
		DecodeLoss: agents.DecodeLoss{
			EntityRepairedProperties:       2,
			RelationshipRepairedProperties: 1,
		},
		DebugInfo: JSON{
			"decode_loss": agents.DecodeLoss{EntityRepairedProperties: 2, RelationshipRepairedProperties: 1},
		},
	}
	batch := &ObjectExtractionResults{
		DecodeLoss: agents.DecodeLoss{
			EntityDroppedElements:       1,
			RelationshipDroppedElements: 3,
		},
	}

	accumulateBatchResults(total, batch)
	syncDebugInfoRunPayload(total)

	got, ok := total.DebugInfo["decode_loss"].(agents.DecodeLoss)
	require.True(t, ok, "decode_loss must be a DecodeLoss, got %T", total.DebugInfo["decode_loss"])
	require.Equal(t, agents.DecodeLoss{
		EntityRepairedProperties:       2,
		EntityDroppedElements:          1,
		RelationshipRepairedProperties: 1,
		RelationshipDroppedElements:    3,
	}, got)
}

// TestSyncDebugInfoRunTotalsDoesNotInventDecodeLoss pins the clean case: a run
// that lost nothing must not carry a decode_loss key, so its absence keeps its
// meaning ("nothing was lost").
func TestSyncDebugInfoRunTotalsDoesNotInventDecodeLoss(t *testing.T) {
	result := &ObjectExtractionResults{DebugInfo: JSON{}}

	syncDebugInfoRunPayload(result)

	_, present := result.DebugInfo["decode_loss"]
	require.False(t, present, "a clean run must not gain a decode_loss key")
}
