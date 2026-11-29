package mcp

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
)

// retiredTypeSpelling is the spelling migration 00330 gives a retired row. The
// reads below must never return it as if it were a live type.
const retiredTypeSpelling = "Person~superseded-aaaaaaaa"

// seedRegistryRow writes one registry row directly, so a test can control the
// columns that decide liveness (superseded_at, enabled, namespace, version).
func seedRegistryRow(t *testing.T, db bun.IDB, projectID, typeName string, namespace *string, description string, version int, retired bool) {
	t.Helper()
	schema := `{"type":"object","properties":{}}`
	if description != "" {
		schema = `{"type":"object","description":"` + description + `","properties":{}}`
	}
	supersededAt := "NULL"
	if retired {
		supersededAt = "NOW()"
	}
	_, err := db.NewRaw(`
		INSERT INTO kb.project_object_schema_registry
			(project_id, type_name, source, schema_version, json_schema, enabled, namespace, superseded_at)
		VALUES (?, ?, 'template', ?, ?::jsonb, true, ?, `+supersededAt+`)
	`, projectID, typeName, version, schema, namespace).Exec(context.Background())
	require.NoError(t, err, "seed %s", typeName)
}

// TestExecuteListEntityTypesExcludesRetiredRows: entity-type-list enumerates the
// registry, so a retired row must not appear as a live type with a count.
func TestExecuteListEntityTypesExcludesRetiredRows(t *testing.T) {
	db := connectTestDB(t)
	_, projectID := seedProject(t, db)
	seedRegistryRow(t, db, projectID, "Person", nil, "Live person", 1, false)
	seedRegistryRow(t, db, projectID, retiredTypeSpelling, nil, "Archived person", 2, true)

	svc := &Service{db: db}
	result := listEntityTypes(t, svc, projectID, map[string]any{"namespace": "all"})

	var names []string
	for _, et := range result.Types {
		names = append(names, et.Name)
	}
	assert.Contains(t, names, "Person")
	assert.NotContains(t, names, retiredTypeSpelling)
}

// TestGetTypesForNamespaceExcludesRetiredRows: the namespace type filter is a
// registry read; a retired row in the requested namespace must not grant that
// spelling a place in the allowed set.
func TestGetTypesForNamespaceExcludesRetiredRows(t *testing.T) {
	db := connectTestDB(t)
	_, projectID := seedProject(t, db)
	namespace := "docs"
	seedRegistryRow(t, db, projectID, "Doc", &namespace, "", 1, false)
	seedRegistryRow(t, db, projectID, retiredTypeSpelling, &namespace, "", 2, true)

	svc := &Service{db: db}
	allowed, err := svc.getTypesForNamespace(context.Background(), projectID, namespace)
	require.NoError(t, err)
	assert.Equal(t, map[string]bool{"Doc": true}, allowed,
		"only the live type may be allowed; the retired spelling must not be")
}

// TestGetMemoryGuidePromptExcludesRetiredRows: the guide's "what's in here"
// section describes the project's live types, so a retired row's description
// must not leak into the prompt.
func TestGetMemoryGuidePromptExcludesRetiredRows(t *testing.T) {
	db := connectTestDB(t)
	_, projectID := seedProject(t, db)
	seedRegistryRow(t, db, projectID, "Person", nil, "Live description", 1, false)
	seedRegistryRow(t, db, projectID, retiredTypeSpelling, nil, "ARCHIVED-ONLY-DESCRIPTION", 2, true)

	svc := &Service{db: db}
	prompt, err := svc.getMemoryGuidePrompt(context.Background(), projectID)
	require.NoError(t, err)
	require.NotEmpty(t, prompt.Messages)

	text := prompt.Messages[0].Content.Text
	assert.Contains(t, text, "**Person**")
	assert.NotContains(t, text, "ARCHIVED-ONLY-DESCRIPTION",
		"a retired row's definition must not be described as a live type")
	assert.NotContains(t, text, retiredTypeSpelling)
}

// TestEnforceEntityQueryScopeIgnoresRetiredRows: a retired row's scopeKey
// declaration must not govern a filtered query. The retired row is the only row
// carrying the spelling, so without the live-row predicate the lookup finds it
// and its declaration rejects the query.
func TestEnforceEntityQueryScopeIgnoresRetiredRows(t *testing.T) {
	db := connectTestDB(t)
	_, projectID := seedProject(t, db)

	// The only row spelled `LegalParagraph` is retired (a row normally renames
	// on retirement; this one keeps the spelling on purpose, the only way an
	// exact-name lookup could see it). Without the live-row predicate the read
	// returns it, and its scopeKey declaration rejects the filter.
	retired := `{"type":"object","properties":{"chapter_id":{"type":"string"},"law_ref_id":{"type":"string"}},"scopeKey":{"property":"law_ref_id"}}`
	if _, err := db.NewRaw(`
		INSERT INTO kb.project_object_schema_registry
			(project_id, type_name, source, schema_version, json_schema, enabled, superseded_at)
		VALUES (?, 'LegalParagraph', 'template', 99, ?::jsonb, true, NOW())
	`, projectID, retired).Exec(context.Background()); err != nil {
		t.Fatalf("seed retired type: %v", err)
	}

	svc := &Service{db: db}
	err := db.RunInTx(context.Background(), nil, func(ctx context.Context, tx bun.Tx) error {
		return svc.enforceEntityQueryScope(ctx, tx, projectID, "LegalParagraph",
			map[string]any{"chapter_id": "ch-1"}, "")
	})
	require.NoError(t, err,
		"the retired row's scopeKey must not be applied to a live type's query")
}
