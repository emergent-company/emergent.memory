package schemaregistry

import (
	"context"
	"fmt"
	"regexp"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"
)

func newVersionHistoryRepo(t *testing.T) (*Repository, sqlmock.Sqlmock) {
	t.Helper()
	sqldb, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqldb.Close() })
	return NewRepository(bun.NewDB(sqldb, pgdialect.New()), Catalogue{}), mock
}

// TestGetTypeVersionRowsSelectsByRegistryID pins the read-path fix from #1236:
// version rows are selected by registry_id, not type_name, so a version
// written under an earlier spelling of the type name (for example one carried
// onto the winning registry row by the operator repair) is still returned. The
// stored type_name travels with each row so a client can render the rename.
func TestGetTypeVersionRowsSelectsByRegistryID(t *testing.T) {
	repo, mock := newVersionHistoryRepo(t)

	const (
		projectID  = "11111111-1111-1111-1111-111111111111"
		registryID = "22222222-2222-2222-2222-222222222222"
	)

	createdAt := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	// bun.NewRaw inlines its arguments, so the expectation matches the resolved
	// filter: project_id AND registry_id — never type_name.
	filter := fmt.Sprintf(
		`SELECT[\s\S]*FROM kb\.project_object_schema_registry_versions[\s\S]*WHERE project_id = '%s' AND registry_id = '%s'[\s\S]*ORDER BY schema_version DESC`,
		regexp.QuoteMeta(projectID), regexp.QuoteMeta(registryID),
	)
	mock.ExpectQuery(filter).
		WillReturnRows(sqlmock.NewRows([]string{
			"registry_id", "type_name", "schema_version", "json_schema", "ui_config",
			"extraction_config", "enabled", "description", "namespace", "created_by",
			"created_at", "parent_type",
		}).
			AddRow(registryID, "Person", 4, `{"type":"object"}`, nil, nil, true, nil, nil, nil, createdAt, "Agent").
			AddRow(registryID, "person", 3, `{"type":"object"}`, nil, nil, true, nil, nil, nil, createdAt, nil))

	rows, err := repo.getTypeVersionRows(context.Background(), projectID, registryID)
	require.NoError(t, err)
	require.Len(t, rows, 2)
	require.Equal(t, 4, rows[0].SchemaVersion)
	require.Equal(t, "Person", rows[0].TypeName)
	require.Equal(t, 3, rows[1].SchemaVersion)
	require.Equal(t, "person", rows[1].TypeName, "a version written under the old spelling must stay in the history")
	require.NotNil(t, rows[0].ParentType, "each version carries the parent edge in force when it was written")
	require.Equal(t, "Agent", *rows[0].ParentType)
	require.Nil(t, rows[1].ParentType, "a snapshot written before the hierarchy column existed has no parent edge")
	require.NoError(t, mock.ExpectationsWereMet())
}

// TestGetRetiredTypeVersionSubjectReadsOnlyTheArchivedSpelling pins the #1319
// fallback at the query boundary: the archived name that addresses a retired
// type's history is matched by exact spelling against retired rows only, so the
// lookup can never resolve a live row through the archived path.
func TestGetRetiredTypeVersionSubjectReadsOnlyTheArchivedSpelling(t *testing.T) {
	repo, mock := newVersionHistoryRepo(t)

	const (
		projectID  = "11111111-1111-1111-1111-111111111111"
		registryID = "33333333-3333-3333-3333-333333333333"
		archived   = "Gadget~superseded-12345678"
	)

	filter := fmt.Sprintf(
		`SELECT[\s\S]*FROM kb\.project_object_schema_registry[\s\S]*WHERE project_id = '%s' AND type_name = '%s'[\s\S]*superseded_at IS NOT NULL`,
		regexp.QuoteMeta(projectID), regexp.QuoteMeta(archived),
	)
	mock.ExpectQuery(filter).
		WillReturnRows(sqlmock.NewRows([]string{"id", "schema_version"}).AddRow(registryID, 2))

	subject, err := repo.getRetiredTypeVersionSubject(context.Background(), projectID, archived)
	require.NoError(t, err)
	require.Equal(t, registryID, subject.ID)
	require.Equal(t, 2, subject.SchemaVersion)
	require.NoError(t, mock.ExpectationsWereMet())
}

// TestGetRetiredTypeVersionSubjectReportsAnUnknownArchivedSpellingAsNotFound:
// a spelling no retired row holds stays a not-found, so the handler keeps
// answering 404 rather than turning a miss into an empty history or a 500.
func TestGetRetiredTypeVersionSubjectReportsAnUnknownArchivedSpellingAsNotFound(t *testing.T) {
	repo, mock := newVersionHistoryRepo(t)

	const (
		projectID = "11111111-1111-1111-1111-111111111111"
		unknown   = "Nobody~superseded-00000000"
	)

	filter := fmt.Sprintf(
		`SELECT[\s\S]*FROM kb\.project_object_schema_registry[\s\S]*WHERE project_id = '%s' AND type_name = '%s'[\s\S]*superseded_at IS NOT NULL`,
		regexp.QuoteMeta(projectID), regexp.QuoteMeta(unknown),
	)
	mock.ExpectQuery(filter).
		WillReturnRows(sqlmock.NewRows([]string{"id", "schema_version"}))

	_, err := repo.getRetiredTypeVersionSubject(context.Background(), projectID, unknown)
	require.ErrorIs(t, err, errTypeNotFound)
	require.NoError(t, mock.ExpectationsWereMet())
}
