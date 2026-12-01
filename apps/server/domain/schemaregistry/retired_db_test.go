package schemaregistry_test

// DB-backed half of the retired-row discovery read (issue #1328): the route
// back to a row whose only other address is the archived spelling its
// retirement returned. Before this read an operator could not find the row at
// all once the response was gone, because the type list offers live rows only
// and the definition read resolves live types.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/emergent-company/emergent.memory/internal/echoresp"
	"github.com/labstack/echo/v5"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/schemaregistry"
	"github.com/emergent-company/emergent.memory/internal/testutil"
)

func TestListRetiredTypesFindsTheRowARetirementLeftBehind(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Retired Discovery")
	repo := newRegistryRepository(t, db)

	_, err := repo.CreateType(ctx, projectID, testutil.AdminUser.ID, &schemaregistry.CreateTypeRequest{
		TypeName:   "Gadget",
		JSONSchema: emptyTypeSchema(),
	})
	require.NoError(t, err)
	retired, err := repo.RetireType(ctx, projectID, "Gadget")
	require.NoError(t, err)

	// The retirement frees the spelling, and a new declaration can take it. That
	// is exactly why the archived spelling cannot be reconstructed from a live
	// read: the name in the operator's logs now answers a different row.
	_, err = repo.CreateType(ctx, projectID, testutil.AdminUser.ID, &schemaregistry.CreateTypeRequest{
		TypeName:   "Gadget",
		JSONSchema: emptyTypeSchema(),
	})
	require.NoError(t, err)

	rows, err := repo.ListRetiredTypes(ctx, projectID, "")
	require.NoError(t, err)
	require.Len(t, rows, 1, "only the retired row is reported")
	require.Equal(t, retired.ArchivedTypeName, rows[0].ArchivedTypeName)
	require.NotEmpty(t, rows[0].ID)
	require.WithinDuration(t, retired.SupersededAt, rows[0].SupersededAt, time.Millisecond)

	// The live list still offers exactly one Gadget: the new declaration, which
	// carries no archive marker.
	live, err := repo.GetProjectTypes(ctx, projectID, schemaregistry.ListTypesQuery{EnabledOnly: true})
	require.NoError(t, err)
	var liveGadgets int
	for _, entry := range live {
		if entry.Type == "Gadget" {
			liveGadgets++
		}
	}
	require.Equal(t, 1, liveGadgets)

	// Both strings work: the archived spelling this read returns, and the
	// declared name a retirement embeds, which is what an operator's logs hold.
	for _, search := range []string{"Gadget", "gadget", "superseded"} {
		found, err := repo.ListRetiredTypes(ctx, projectID, search)
		require.NoError(t, err)
		require.Len(t, found, 1, "search %q finds the archived spelling", search)
		require.Equal(t, retired.ArchivedTypeName, found[0].ArchivedTypeName)
	}
	none, err := repo.ListRetiredTypes(ctx, projectID, "Widget")
	require.NoError(t, err)
	require.Empty(t, none, "a live-only spelling must not match")

	// The returned spelling is the address #1319's read accepts, so discovery
	// leads straight back to the preserved definition history.
	history, err := repo.GetTypeVersionHistory(ctx, projectID, rows[0].ArchivedTypeName)
	require.NoError(t, err, "the archived spelling the discovery read returns must address the history")
	require.Equal(t, rows[0].ArchivedTypeName, history.TypeName)
	require.NotEmpty(t, history.Versions)
}

func TestListRetiredTypesIsScopedToTheProject(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Retired Discovery Scope")
	otherProjectID := createReconcileProject(t, ctx, db, "Retired Discovery Other")
	repo := newRegistryRepository(t, db)

	for _, id := range []string{projectID, otherProjectID} {
		_, err := repo.CreateType(ctx, id, testutil.AdminUser.ID, &schemaregistry.CreateTypeRequest{
			TypeName:   "Gadget",
			JSONSchema: emptyTypeSchema(),
		})
		require.NoError(t, err)
		_, err = repo.RetireType(ctx, id, "Gadget")
		require.NoError(t, err)
	}

	rows, err := repo.ListRetiredTypes(ctx, projectID, "")
	require.NoError(t, err)
	require.Len(t, rows, 1, "another project's retired rows are not this project's registry")
}

// retiredListContext builds the handler's request context for the discovery
// read, including the URL the search parameter is read from.
func retiredListContext(t *testing.T, projectID, search string) *echo.Context {
	t.Helper()
	target := "/api/schema-registry/projects/" + url.PathEscape(projectID) + "/retired-types"
	if search != "" {
		target += "?search=" + url.QueryEscape(search)
	}
	e := echo.New()
	c := e.NewContext(httptest.NewRequest(http.MethodGet, target, nil), httptest.NewRecorder())
	c.SetPathValues(echo.PathValues{{Name: "projectId", Value: projectID}})
	return c
}

func TestHandlerListRetiredTypesReturnsTheArchivedSpelling(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Retired Discovery Handler")
	repo := newRegistryRepository(t, db)

	_, err := repo.CreateType(ctx, projectID, testutil.AdminUser.ID, &schemaregistry.CreateTypeRequest{
		TypeName:   "Gadget",
		JSONSchema: emptyTypeSchema(),
	})
	require.NoError(t, err)
	retired, err := repo.RetireType(ctx, projectID, "Gadget")
	require.NoError(t, err)

	c := retiredListContext(t, projectID, "")
	require.NoError(t, schemaregistry.NewHandler(repo).ListRetiredTypes(c))

	rec, ok := echoresp.Of(c).ResponseWriter.(*httptest.ResponseRecorder)
	require.True(t, ok, "the test context owns the recorder")
	require.Equal(t, http.StatusOK, rec.Code)

	var rows []schemaregistry.RetiredTypeEntry
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &rows))
	require.Len(t, rows, 1)
	require.Equal(t, retired.ArchivedTypeName, rows[0].ArchivedTypeName)
	require.False(t, rows[0].SupersededAt.IsZero())
}

// TestHandlerListRetiredTypesRejectsAnUnknownProject pins the error mapping,
// which is the same bad-request answer the live type list gives.
func TestHandlerListRetiredTypesRejectsAnUnknownProject(t *testing.T) {
	db, _ := requireReconcileDatabase(t)
	handler := schemaregistry.NewHandler(newRegistryRepository(t, db))

	c := retiredListContext(t, "11111111-1111-4111-8111-111111111111", "")
	err := handler.ListRetiredTypes(c)
	require.Error(t, err)
	require.Contains(t, err.Error(), "Project not found")
}
