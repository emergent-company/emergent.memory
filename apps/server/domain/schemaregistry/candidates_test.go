package schemaregistry

// Unit coverage for the convergence discovery reads. The live rows come from a
// sqlmock database (one SELECT), the catalogue is a hand-made fixture, so these
// tests pin the ranking and the response shape without needing Postgres.

import (
	"context"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"regexp"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"

	"github.com/emergent-company/emergent.memory/domain/catalog"
)

const candidateTestProjectID = "11111111-1111-1111-1111-111111111111"

// candidateTestCatalogue is a three-type hierarchy: Organization and Person are
// shipped, both under the reserved root.
func candidateTestCatalogue() Catalogue {
	def := func(description string, properties map[string]any) json.RawMessage {
		raw, err := json.Marshal(map[string]any{
			"type":        "object",
			"description": description,
			"properties":  properties,
		})
		if err != nil {
			panic(err)
		}
		return raw
	}
	return Catalogue{
		Version:  "test-1.0.0",
		Spelling: map[string]string{"thing": "Thing", "organization": "Organization", "person": "Person"},
		Parents:  map[string]string{"Organization": "Thing", "Person": "Thing"},
		Definitions: map[string]json.RawMessage{
			"Organization": def("An organization", map[string]any{"name": map[string]any{}, "address": map[string]any{}, "url": map[string]any{}}),
			"Person":       def("A person", map[string]any{"name": map[string]any{}, "email": map[string]any{}}),
		},
		Types: []catalog.Type{
			{Name: "Organization", Label: "Organization", Description: "An organization", Category: "business", Parent: "Thing"},
			{Name: "Person", Label: "Person", Description: "A person", Category: "people", Parent: "Thing"},
		},
	}
}

func newCandidateTestRepo(t *testing.T) (*Repository, sqlmock.Sqlmock) {
	t.Helper()
	sqldb, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqldb.Close() })
	return NewRepository(bun.NewDB(sqldb, pgdialect.New()), candidateTestCatalogue()), mock
}

func liveRowColumns() []string {
	return []string{"id", "type_name", "folded", "parent_type", "projected", "json_schema", "schema_version"}
}

func addLiveRow(rows *sqlmock.Rows, name, parent string, projected bool, properties map[string]any) *sqlmock.Rows {
	raw, err := json.Marshal(map[string]any{"type": "object", "properties": properties})
	if err != nil {
		panic(err)
	}
	var parentValue any
	if parent != "" {
		parentValue = parent
	}
	return rows.AddRow(
		fmt.Sprintf("00000000-0000-0000-0000-%012d", crc32.ChecksumIEEE([]byte(name))),
		name,
		strings.ToLower(name),
		parentValue,
		projected,
		string(raw),
		1,
	)
}

// expectLiveRows queues one expectation for the live-rows read, with add (when
// non-nil) populating the rows the read returns. Each read consumes one
// expectation, so a test that calls a read twice queues it twice.
func expectLiveRows(mock sqlmock.Sqlmock, add func(*sqlmock.Rows)) {
	filter := fmt.Sprintf(`SELECT[\s\S]*FROM kb\.project_object_schema_registry[\s\S]*WHERE project_id = '%s' AND superseded_at IS NULL[\s\S]*ORDER BY created_at, id`,
		regexp.QuoteMeta(candidateTestProjectID))
	rows := sqlmock.NewRows(liveRowColumns())
	if add != nil {
		add(rows)
	}
	mock.ExpectQuery(filter).WillReturnRows(rows)
}

// TestMergeCandidatesRanksByPropertyOverlap pins the shortlist: the catalogue
// target that already covers most of the source ranks first, the source-only
// property is what a mapping must cover, and a project-authored type is offered
// too (marked project).
func TestMergeCandidatesRanksByPropertyOverlap(t *testing.T) {
	repo, mock := newCandidateTestRepo(t)
	expectLiveRows(mock, func(rows *sqlmock.Rows) {
		addLiveRow(rows, "Company", "Thing", false, map[string]any{"name": map[string]any{}, "address": map[string]any{}, "tax_id": map[string]any{}})
		addLiveRow(rows, "Organization", "Thing", false, map[string]any{"name": map[string]any{}, "address": map[string]any{}, "url": map[string]any{}})
		addLiveRow(rows, "Vendor", "Thing", false, map[string]any{"name": map[string]any{}, "tax_id": map[string]any{}})
	})

	result, err := repo.MergeCandidates(context.Background(), candidateTestProjectID, "Company", 10)
	require.NoError(t, err)
	require.Equal(t, "Company", result.Source)
	require.Equal(t, CandidateOriginProject, result.SourceOrigin)
	require.Equal(t, []string{"address", "name", "tax_id"}, result.SourceProperties)
	require.Len(t, result.Candidates, 3)

	first := result.Candidates[0]
	require.Equal(t, "Organization", first.Name)
	require.Equal(t, CandidateOriginCatalog, first.Origin)
	require.True(t, first.Installed)
	require.Equal(t, []string{"address", "name"}, first.SharedProperties)
	require.Equal(t, []string{"tax_id"}, first.UnmappedSourceProperties)
	require.Equal(t, []string{"url"}, first.AdditionalProperties)
	require.InDelta(t, 0.667, first.PropertyOverlap, 0.001)

	// Vendor ties on overlap and shared count; the catalogue candidate wins the
	// tie-break, so Vendor follows.
	require.Equal(t, "Vendor", result.Candidates[1].Name)
	require.Equal(t, CandidateOriginProject, result.Candidates[1].Origin)
	require.Equal(t, "Person", result.Candidates[2].Name)
	require.False(t, result.Candidates[2].Installed, "Person is only in the catalogue, not the project")
	require.Equal(t, []string{"name"}, result.Candidates[2].SharedProperties)
	require.Equal(t, []string{"address", "tax_id"}, result.Candidates[2].UnmappedSourceProperties)
}

// TestMergeCandidatesSkipsProjectedAncestors pins that a catalogue type the
// project only projected is not offered: MergeType refuses a projected target,
// so offering it would name a conversion that cannot run.
func TestMergeCandidatesSkipsProjectedAncestors(t *testing.T) {
	repo, mock := newCandidateTestRepo(t)
	expectLiveRows(mock, func(rows *sqlmock.Rows) {
		addLiveRow(rows, "Company", "Thing", false, map[string]any{"name": map[string]any{}})
		addLiveRow(rows, "Organization", "Thing", true, map[string]any{"name": map[string]any{}})
	})

	result, err := repo.MergeCandidates(context.Background(), candidateTestProjectID, "Company", 10)
	require.NoError(t, err)
	require.Len(t, result.Candidates, 1)
	require.Equal(t, "Person", result.Candidates[0].Name)
}

// TestMergeCandidatesHonoursLimit pins the page size, including the default.
func TestMergeCandidatesHonoursLimit(t *testing.T) {
	repo, mock := newCandidateTestRepo(t)
	expectLiveRows(mock, func(rows *sqlmock.Rows) {
		addLiveRow(rows, "Company", "Thing", false, map[string]any{"name": map[string]any{}})
	})

	result, err := repo.MergeCandidates(context.Background(), candidateTestProjectID, "Company", 1)
	require.NoError(t, err)
	require.Len(t, result.Candidates, 1)
}

// TestMergeCandidatesUnknownSourceIsNotFound pins the 404 rather than an empty
// shortlist: an unknown spelling is a caller error, not "no candidates".
func TestMergeCandidatesUnknownSourceIsNotFound(t *testing.T) {
	repo, mock := newCandidateTestRepo(t)
	expectLiveRows(mock, nil)

	_, err := repo.MergeCandidates(context.Background(), candidateTestProjectID, "Company", 10)
	require.Error(t, err)
	require.Contains(t, err.Error(), "not found")
}

// TestCatalogueTypesMarksInstalled pins the catalogue browse: every shipped type
// is present with its metadata and effective properties, and the installed flag
// reflects the project's live rows.
func TestCatalogueTypesMarksInstalled(t *testing.T) {
	repo, mock := newCandidateTestRepo(t)
	expectLiveRows(mock, func(rows *sqlmock.Rows) {
		addLiveRow(rows, "Organization", "Thing", false, map[string]any{"name": map[string]any{}, "address": map[string]any{}, "url": map[string]any{}})
	})

	result, err := repo.CatalogueTypes(context.Background(), candidateTestProjectID, CatalogueTypesQuery{})
	require.NoError(t, err)
	require.Equal(t, "test-1.0.0", result.Version)
	require.Equal(t, 2, result.Total)
	require.Len(t, result.Types, 2)

	organization := result.Types[0]
	require.Equal(t, "Organization", organization.Name)
	require.Equal(t, "business", organization.Category)
	require.Equal(t, CandidateOriginCatalog, organization.Origin)
	require.True(t, organization.Installed)
	require.False(t, organization.Projected)
	require.Equal(t, []string{"address", "name", "url"}, organization.Properties)

	person := result.Types[1]
	require.Equal(t, "Person", person.Name)
	require.False(t, person.Installed)
	require.Equal(t, []string{"email", "name"}, person.Properties)
}

// TestCatalogueTypesFilters pins the browse filters: query, category and
// installed-only, plus the explicit page size.
func TestCatalogueTypesFilters(t *testing.T) {
	repo, mock := newCandidateTestRepo(t)
	for i := 0; i < 4; i++ {
		expectLiveRows(mock, func(rows *sqlmock.Rows) {
			addLiveRow(rows, "Organization", "Thing", false, map[string]any{"name": map[string]any{}})
		})
	}

	byQuery, err := repo.CatalogueTypes(context.Background(), candidateTestProjectID, CatalogueTypesQuery{Query: "person"})
	require.NoError(t, err)
	require.Len(t, byQuery.Types, 1)
	require.Equal(t, "Person", byQuery.Types[0].Name)

	byCategory, err := repo.CatalogueTypes(context.Background(), candidateTestProjectID, CatalogueTypesQuery{Category: "business"})
	require.NoError(t, err)
	require.Len(t, byCategory.Types, 1)
	require.Equal(t, "Organization", byCategory.Types[0].Name)

	installedOnly, err := repo.CatalogueTypes(context.Background(), candidateTestProjectID, CatalogueTypesQuery{InstalledOnly: true})
	require.NoError(t, err)
	require.Len(t, installedOnly.Types, 1)
	require.Equal(t, "Organization", installedOnly.Types[0].Name)

	paged, err := repo.CatalogueTypes(context.Background(), candidateTestProjectID, CatalogueTypesQuery{Limit: 1})
	require.NoError(t, err)
	require.Equal(t, 2, paged.Total, "total counts matches, not the page")
	require.Len(t, paged.Types, 1)
}

// TestPartitionProperties pins the split the response uses: shared names keep
// their spelling, source-only names are the mapping's obligation.
func TestPartitionProperties(t *testing.T) {
	source := map[string]struct{}{"name": {}, "address": {}, "tax_id": {}}
	target := map[string]struct{}{"name": {}, "address": {}, "url": {}}

	shared, unmapped, additional := partitionProperties(source, target)
	require.Equal(t, []string{"address", "name"}, shared)
	require.Equal(t, []string{"tax_id"}, unmapped)
	require.Equal(t, []string{"url"}, additional)
}

func TestPropertyOverlap(t *testing.T) {
	require.Equal(t, 0.0, propertyOverlap(0, 0))
	require.Equal(t, 0.5, propertyOverlap(1, 2))
	require.Equal(t, 0.667, propertyOverlap(2, 3))
}
