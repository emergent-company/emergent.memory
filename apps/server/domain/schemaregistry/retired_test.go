package schemaregistry

// The retired-row discovery read is the only place a retired row is reachable
// by anything other than the archived spelling its retirement returned
// (issue #1328). These tests pin the two properties the route depends on:
// the statement names the deliberate `superseded_at IS NOT NULL` complement
// (never a loosened live-row predicate), and the wire keys match the
// retirement response a client already reads.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"

	"github.com/emergent-company/emergent.memory/pkg/apperror"
)

func newRetiredRepo(t *testing.T) (*Repository, sqlmock.Sqlmock) {
	t.Helper()
	sqldb, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqldb.Close() })
	return NewRepository(bun.NewDB(sqldb, pgdialect.New()), Catalogue{}), mock
}

const retiredTestProjectID = "11111111-1111-4111-8111-111111111111"

// expectProjectSelect mirrors the validation read the live type list also
// performs: the project must exist before the registry is queried.
func expectProjectSelect(mock sqlmock.Sqlmock) {
	mock.ExpectQuery(`SELECT[\s\S]*FROM "kb"\."projects" AS "p"[\s\S]*WHERE \(id = '` + regexp.QuoteMeta(retiredTestProjectID) + `'\)`).
		WillReturnRows(sqlmock.NewRows([]string{"id", "organization_id"}).
			AddRow(retiredTestProjectID, "22222222-2222-4222-8222-222222222222"))
}

func TestListRetiredTypesReadsTheRetiredComplement(t *testing.T) {
	repo, mock := newRetiredRepo(t)
	expectProjectSelect(mock)

	retiredAt := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	archivedID := "33333333-3333-4333-8333-333333333333"
	mock.ExpectQuery(`SELECT[\s\S]*FROM kb\.project_object_schema_registry[\s\S]*WHERE project_id = '` + regexp.QuoteMeta(retiredTestProjectID) + `'[\s\S]*superseded_at IS NOT NULL[\s\S]*ORDER BY superseded_at DESC, type_name`).
		WillReturnRows(sqlmock.NewRows([]string{"id", "archived_type_name", "superseded_at"}).
			AddRow(archivedID, "Gadget~superseded-33333333", retiredAt))

	rows, err := repo.ListRetiredTypes(context.Background(), retiredTestProjectID, "")
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, archivedID, rows[0].ID)
	require.Equal(t, "Gadget~superseded-33333333", rows[0].ArchivedTypeName)
	require.True(t, retiredAt.Equal(rows[0].SupersededAt))
	require.NoError(t, mock.ExpectationsWereMet())
}

// TestListRetiredTypesReportsTheArchivedSpellingOnTheWire pins the JSON keys:
// they are the same names RetireType's response uses, so a client that just
// retired a type can match the row in this list without a second mapping.
func TestListRetiredTypesReportsTheArchivedSpellingOnTheWire(t *testing.T) {
	body, err := json.Marshal(RetiredTypeEntry{
		ID:               "33333333-3333-4333-8333-333333333333",
		ArchivedTypeName: "Gadget~superseded-33333333",
		SupersededAt:     time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC),
	})
	require.NoError(t, err)
	require.JSONEq(t, `{
		"id": "33333333-3333-4333-8333-333333333333",
		"archivedTypeName": "Gadget~superseded-33333333",
		"supersededAt": "2026-03-01T12:00:00Z"
	}`, string(body))
}

// TestListRetiredTypesSearchesTheStoredSpelling is the operator's route back
// from the name in their logs: the search narrows the archived spellings by
// substring, and a retirement embeds the declared name in that spelling.
func TestListRetiredTypesSearchesTheStoredSpelling(t *testing.T) {
	repo, mock := newRetiredRepo(t)
	expectProjectSelect(mock)

	mock.ExpectQuery(`SELECT[\s\S]*FROM kb\.project_object_schema_registry[\s\S]*superseded_at IS NOT NULL[\s\S]*type_name ILIKE '%Gadget%'[\s\S]*ORDER BY superseded_at DESC, type_name`).
		WillReturnRows(sqlmock.NewRows([]string{"id", "archived_type_name", "superseded_at"}))

	rows, err := repo.ListRetiredTypes(context.Background(), retiredTestProjectID, "Gadget")
	require.NoError(t, err)
	require.NotNil(t, rows, "an empty result is an empty list, not null")
	require.Empty(t, rows)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestListRetiredTypesReportsAnUnknownProject(t *testing.T) {
	repo, mock := newRetiredRepo(t)
	mock.ExpectQuery(`SELECT[\s\S]*FROM "kb"\."projects" AS "p"[\s\S]*WHERE \(id = '` + regexp.QuoteMeta(retiredTestProjectID) + `'\)`).
		WillReturnRows(sqlmock.NewRows([]string{"id", "organization_id"}))

	_, err := repo.ListRetiredTypes(context.Background(), retiredTestProjectID, "")
	require.ErrorContains(t, err, "project not found",
		"an unknown project is a bad request, not an empty list")
	require.NoError(t, mock.ExpectationsWereMet())
}

// TestHandlerListRetiredTypesRequiresAProject covers the handler's
// request-validation arm without a database: everything before the repository
// call.
func TestHandlerListRetiredTypesRequiresAProject(t *testing.T) {
	h := NewHandler(nil)

	e := echo.New()
	c := e.NewContext(httptest.NewRequest(http.MethodGet, "/api/schema-registry/projects//retired-types", nil), httptest.NewRecorder())

	err := h.ListRetiredTypes(c)
	require.Error(t, err)
	appErr, ok := err.(*apperror.Error)
	require.True(t, ok, "expected *apperror.Error, got %T: %v", err, err)
	require.Equal(t, http.StatusBadRequest, appErr.HTTPStatus)
}
