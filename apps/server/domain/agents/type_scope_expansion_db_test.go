package agents

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/internal/testdb"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
)

// TestUpdateDefinition_ReservedRootObjectTypeReturns400 drives the real update
// handler against a real repository: a PATCH naming the reserved root is refused
// with a 400 before the write, and nothing is persisted. This is the update half
// of the save-time refusal (the create half runs against a nil-repo handler in
// type_scope_expansion_test.go).
func TestUpdateDefinition_ReservedRootObjectTypeReturns400(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	tdb := testdb.SetupTestDBOrFail(t, context.Background(), "agents_scope_root_update")
	t.Cleanup(tdb.Close)
	ctx := context.Background()

	_, projectID := insertOrgAndProject(t, tdb.DB, ctx)
	defID := insertAgentDefinition(t, tdb.DB, ctx, projectID, "scope-agent", string(VisibilityProject))

	repo := NewRepository(tdb.DB)
	h := &Handler{repo: repo}

	c := newAgentDefWriteContext(http.MethodPatch, "/api/projects/"+projectID+"/agent-definitions/"+defID, projectID,
		[]string{"id"}, []string{defID},
		`{"objectTypes":["Person","Thing"]}`)
	err := h.UpdateDefinition(c)
	require.Error(t, err)
	var appErr *apperror.Error
	require.ErrorAs(t, err, &appErr, "expected *apperror.Error, got %T: %v", err, err)
	require.Equal(t, http.StatusBadRequest, appErr.HTTPStatus)
	require.True(t, strings.Contains(appErr.Message, "reserved root"),
		"refusal must explain the root, got %q", appErr.Message)

	def, err := repo.FindDefinitionByID(ctx, defID, &projectID)
	require.NoError(t, err)
	require.NotNil(t, def)
	require.Empty(t, def.ObjectTypes(), "a refused update must not persist the root allowlist")
}

// TestUpdateDefinition_LegacyRootMustBeCleared pins the migration consequence of
// validating the effective list: a definition that already stores the root cannot
// be PATCHed for an unrelated field until objectTypes is cleared in the same
// request. The refusal is the migration signal, so this behaviour is intentional
// rather than a regression.
func TestUpdateDefinition_LegacyRootMustBeCleared(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	tdb := testdb.SetupTestDBOrFail(t, context.Background(), "agents_scope_root_legacy")
	t.Cleanup(tdb.Close)
	ctx := context.Background()

	_, projectID := insertOrgAndProject(t, tdb.DB, ctx)
	defID := insertAgentDefinition(t, tdb.DB, ctx, projectID, "legacy-scope-agent", string(VisibilityProject))

	repo := NewRepository(tdb.DB)
	def, err := repo.FindDefinitionByID(ctx, defID, &projectID)
	require.NoError(t, err)
	require.NotNil(t, def)
	def.SetObjectTypes([]string{"Thing"})
	require.NoError(t, repo.UpdateDefinition(ctx, def))

	h := &Handler{repo: repo}

	t.Run("an unrelated patch is refused while the root is stored", func(t *testing.T) {
		c := newAgentDefWriteContext(http.MethodPatch, "/api/projects/"+projectID+"/agent-definitions/"+defID, projectID,
			[]string{"id"}, []string{defID},
			`{"description":"still needs migrating"}`)
		err := h.UpdateDefinition(c)
		require.Error(t, err)
		var appErr *apperror.Error
		require.ErrorAs(t, err, &appErr)
		require.Equal(t, http.StatusBadRequest, appErr.HTTPStatus)
	})

	t.Run("clearing objectTypes in the same patch migrates it", func(t *testing.T) {
		c := newAgentDefWriteContext(http.MethodPatch, "/api/projects/"+projectID+"/agent-definitions/"+defID, projectID,
			[]string{"id"}, []string{defID},
			`{"objectTypes":[],"description":"migrated"}`)
		require.NoError(t, h.UpdateDefinition(c))

		def, err := repo.FindDefinitionByID(ctx, defID, &projectID)
		require.NoError(t, err)
		require.NotNil(t, def)
		require.Empty(t, def.ObjectTypes(), "clearing objectTypes removes the root allowlist")
	})
}
