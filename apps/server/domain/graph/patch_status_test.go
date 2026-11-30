package graph

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestPatchStatus pins the status precedence a patch applies (#1506):
//
//   - a properties["status"] the patch writes stays authoritative, matching
//     create/upsert;
//   - an explicit status beats a stored properties["status"] mirror, which
//     describes the previous version rather than this write, and the mirror is
//     rewritten so the column and the JSONB copy cannot diverge;
//   - a patch that names no status leaves both copies untouched.
func TestPatchStatus(t *testing.T) {
	t.Run("explicit status beats the stored mirror and syncs it", func(t *testing.T) {
		current := &GraphObject{
			Status:     strPtr("blocked"),
			Properties: map[string]any{"status": "blocked", "issue_number": 1506},
		}
		merged := map[string]any{"status": "blocked", "issue_number": 1506}

		status, changed := patchStatus(current, strPtr("ready"), nil, merged)

		require.NotNil(t, status)
		require.Equal(t, "ready", *status)
		require.True(t, changed)
		require.Equal(t, "ready", merged["status"], "the JSONB mirror must follow the explicit status")
	})

	t.Run("choosing the effective status changes nothing", func(t *testing.T) {
		current := &GraphObject{
			Status:     strPtr("ready"),
			Properties: map[string]any{"status": "ready"},
		}
		merged := map[string]any{"status": "ready"}

		status, changed := patchStatus(current, strPtr("ready"), nil, merged)

		require.NotNil(t, status)
		require.Equal(t, "ready", *status)
		require.False(t, changed, "a redundant status write must not create a version")
		require.Equal(t, "ready", merged["status"])
	})

	t.Run("a stale mirror is repaired even when the column is unchanged", func(t *testing.T) {
		current := &GraphObject{
			Status:     strPtr("ready"),
			Properties: map[string]any{"status": "blocked"},
		}
		merged := map[string]any{"status": "blocked"}

		status, changed := patchStatus(current, strPtr("ready"), nil, merged)

		require.Equal(t, "ready", *status)
		require.True(t, changed, "the diverged mirror must be rewritten")
		require.Equal(t, "ready", merged["status"])
	})

	t.Run("properties status written by the patch wins", func(t *testing.T) {
		current := &GraphObject{
			Status:     strPtr("blocked"),
			Properties: map[string]any{"status": "blocked"},
		}
		merged := map[string]any{"status": "done"}

		status, changed := patchStatus(current, strPtr("ready"), map[string]any{"status": "done"}, merged)

		require.Equal(t, "done", *status)
		require.True(t, changed)
	})

	t.Run("no status input keeps the current status", func(t *testing.T) {
		current := &GraphObject{
			Status:     strPtr("blocked"),
			Properties: map[string]any{"status": "blocked"},
		}
		merged := map[string]any{"status": "blocked", "issue_number": 1506}

		status, changed := patchStatus(current, nil, map[string]any{"issue_number": 1506}, merged)

		require.Equal(t, "blocked", *status)
		require.False(t, changed)
		require.Equal(t, "blocked", merged["status"])
	})

	t.Run("a deleted mirror is not resurrected", func(t *testing.T) {
		current := &GraphObject{
			Status:     strPtr("blocked"),
			Properties: map[string]any{"status": "blocked"},
		}
		merged := map[string]any{}

		status, changed := patchStatus(current, strPtr("ready"), map[string]any{"status": nil}, merged)

		require.Equal(t, "ready", *status)
		require.True(t, changed)
		require.NotContains(t, merged, "status", "the patch deleted the mirror; it must stay deleted")
	})

	t.Run("an object without a mirror gains none", func(t *testing.T) {
		current := &GraphObject{Status: nil, Properties: map[string]any{"note": "x"}}
		merged := map[string]any{"note": "x"}

		status, changed := patchStatus(current, strPtr("ready"), nil, merged)

		require.Equal(t, "ready", *status)
		require.True(t, changed)
		require.NotContains(t, merged, "status")
	})
}
