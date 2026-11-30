package schemas_test

// #1645: a type authored in the project's own registry (source 'custom', no
// schema_id) is declared by no pack, so the pack walk in
// GetCompiledTypesByProject never reached it while extraction already offered it
// (#1588). The two reads disagreed about the project's offered set, so object
// forms, type pickers and citation metadata could not resolve a custom type's
// properties, and the schema parity gate reported every project holding one as a
// divergence.
//
// These tests pin the compiled read's half of the fix: the authored row is
// served with its definition and parent edge, a child of an authored parent
// resolves through it, a disabled authored type is not offered, and a pack
// declaration still wins over a registry copy of the same name.
//
// The extraction half — that both reads now agree for the same project — is
// asserted in domain/extraction/schema_provider_authored_parity_db_test.go.

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/schemaregistry"
	"github.com/emergent-company/emergent.memory/internal/testutil"
)

// TestCompiledTypesServesAProjectAuthoredType is the reported defect: a pack
// declaring Movie plus one authored registry row Lighthouse. Both must be
// offered, and the authored entry must carry its own definition and the parent
// edge the resolver walks.
func TestCompiledTypesServesAProjectAuthoredType(t *testing.T) {
	ctx, repo, db, projectID := setupTypeRegistryTest(t)
	installPackDeclaring(t, ctx, repo, projectID,
		`[{"name":"Movie","properties":{"name":{"type":"string"}}}]`)

	_, err := newPackRetirer(t, db).CreateType(ctx, projectID, testutil.AdminUser.ID, &schemaregistry.CreateTypeRequest{
		TypeName:   "Lighthouse",
		Parent:     stringPtr("Thing"),
		JSONSchema: json.RawMessage(`{"type":"object","properties":{"height":{"type":"number"}},"required":["height"]}`),
	})
	require.NoError(t, err)

	assert.ElementsMatch(t, []string{"Lighthouse", "Movie"}, compiledTypeNames(t, repo, ctx, projectID),
		"the compiled view must offer the authored type extraction already offers")

	lighthouse := compiledObjectType(t, repo, ctx, projectID, "Lighthouse")
	require.NotNil(t, lighthouse, "a project-authored type must be compiled")
	assert.False(t, lighthouse.Projected, "an authored type is a declaration, not projected scaffolding")
	assert.Equal(t, "Thing", lighthouse.Parent, "the entry carries the registry row's parent edge")
	assert.Equal(t, []string{"Thing"}, lighthouse.Ancestors)
	assert.Empty(t, lighthouse.SchemaID, "an authored row has no pack, so the compiled entry names none")
	assert.Equal(t, []string{"height"}, lighthouse.Required)

	var own map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(lighthouse.Properties, &own))
	assert.Contains(t, own, "height", "the authored definition's own properties must be served")

	var resolved map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(lighthouse.ResolvedProperties, &resolved))
	assert.Contains(t, resolved, "height", "the resolved set must include the authored property")
}

// TestCompiledTypesResolvesAPackChildOfAnAuthoredParent proves the authored row
// is not merely listed: a pack-declared child resolves its parent, ancestors and
// inherited properties through it, exactly as it would through a pack
// declaration.
func TestCompiledTypesResolvesAPackChildOfAnAuthoredParent(t *testing.T) {
	ctx, repo, db, projectID := setupTypeRegistryTest(t)
	_, err := newPackRetirer(t, db).CreateType(ctx, projectID, testutil.AdminUser.ID, &schemaregistry.CreateTypeRequest{
		TypeName:   "Agreement",
		Parent:     stringPtr("Thing"),
		JSONSchema: json.RawMessage(`{"type":"object","properties":{"signed_on":{"type":"string"}},"required":["signed_on"]}`),
	})
	require.NoError(t, err)

	installPackDeclaring(t, ctx, repo, projectID,
		`[{"name":"Contract","parent":"Agreement","properties":{"value":{"type":"number"}}}]`)

	contract := compiledObjectType(t, repo, ctx, projectID, "Contract")
	require.NotNil(t, contract)
	assert.Equal(t, "Agreement", contract.Parent)
	assert.Equal(t, []string{"Agreement", "Thing"}, contract.Ancestors,
		"the chain must walk through the authored parent to the reserved root")

	var resolved map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(contract.ResolvedProperties, &resolved))
	assert.Contains(t, resolved, "signed_on", "the child inherits the authored parent's property")
	assert.Contains(t, resolved, "value", "the child keeps its own property")

	agreement := compiledObjectType(t, repo, ctx, projectID, "Agreement")
	require.NotNil(t, agreement, "the authored parent has a compiled entry of its own")
	assert.False(t, agreement.Projected)
}

// TestCompiledTypesOmitsADisabledAuthoredType pins the `enabled` predicate: a
// type an operator switched off is offered by neither read, so the compiled view
// must not offer it either. The enabled sibling proves the read still works.
func TestCompiledTypesOmitsADisabledAuthoredType(t *testing.T) {
	ctx, repo, db, projectID := setupTypeRegistryTest(t)
	registry := newPackRetirer(t, db)

	disabled := false
	_, err := registry.CreateType(ctx, projectID, testutil.AdminUser.ID, &schemaregistry.CreateTypeRequest{
		TypeName:   "SwitchedOff",
		Parent:     stringPtr("Thing"),
		JSONSchema: json.RawMessage(`{"type":"object","properties":{"note":{"type":"string"}}}`),
		Enabled:    &disabled,
	})
	require.NoError(t, err)
	_, err = registry.CreateType(ctx, projectID, testutil.AdminUser.ID, &schemaregistry.CreateTypeRequest{
		TypeName:   "SwitchedOn",
		Parent:     stringPtr("Thing"),
		JSONSchema: json.RawMessage(`{"type":"object","properties":{"note":{"type":"string"}}}`),
	})
	require.NoError(t, err)

	assert.Nil(t, compiledObjectType(t, repo, ctx, projectID, "SwitchedOff"),
		"a disabled authored type is not offered to extraction, so it must not be compiled either")
	assert.NotNil(t, compiledObjectType(t, repo, ctx, projectID, "SwitchedOn"))
}

// TestCompiledTypesPackDeclarationWinsOverAnAuthoredRow proves the dedupe rule
// the spec asks for: a name a pack declares keeps the pack's definition and is
// appended once. The API cannot produce this state (CreateType refuses a name a
// live pack row holds), but a direct write or a re-registration can, so the read
// must prefer the declaration.
func TestCompiledTypesPackDeclarationWinsOverAnAuthoredRow(t *testing.T) {
	ctx, repo, db, projectID := setupTypeRegistryTest(t)
	packID := installPackDeclaring(t, ctx, repo, projectID,
		`[{"name":"Widget","properties":{"name":{"type":"string"}}}]`)

	// Give the pack's live row the authored shape without changing its definition.
	_, err := db.NewRaw(`
		UPDATE kb.project_object_schema_registry
		SET source = 'custom', schema_id = NULL
		WHERE project_id = ? AND type_name = 'Widget' AND superseded_at IS NULL
	`, projectID).Exec(ctx)
	require.NoError(t, err)

	widgets := compiledEntriesNamed(t, repo, ctx, projectID, "Widget")
	require.Len(t, widgets, 1, "the authored copy must be skipped, not appended beside the declaration")
	assert.Equal(t, packID, widgets[0].SchemaID, "the pack's definition wins, so the entry still names its pack")
	assert.False(t, widgets[0].Projected, "a pack-declared type is never marked projected")
}
