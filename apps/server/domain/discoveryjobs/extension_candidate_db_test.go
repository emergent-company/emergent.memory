package discoveryjobs

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/internal/testdb"
)

// TestRecordCandidateExtensionsStoresOneRowPerRefusal pins that a refused
// redefinition reaches the review surface as a candidate row naming the
// registered type — not as a proposal for a second type (task 5.4).
func TestRecordCandidateExtensionsStoresOneRowPerRefusal(t *testing.T) {
	ctx := context.Background()
	testDB := testdb.SetupTestDBOrFail(t, ctx, "discoveryjobs_extension")
	t.Cleanup(testDB.Close)

	orgID := uuid.NewString()
	projectID := uuid.New()
	_, err := testDB.DB.NewRaw(
		`INSERT INTO kb.orgs (id, name, created_at, updated_at) VALUES (?, 'T', now(), now())`, orgID).Exec(ctx)
	require.NoError(t, err)
	_, err = testDB.DB.NewRaw(
		`INSERT INTO kb.projects (id, name, organization_id, created_at, updated_at) VALUES (?, 'T', ?, now(), now())`,
		projectID, orgID).Exec(ctx)
	require.NoError(t, err)

	repo := NewRepository(testDB.DB, quietLogger())
	svc := &Service{repo: repo, log: quietLogger()}

	job := &DiscoveryJob{
		ID:             uuid.New(),
		OrganizationID: uuid.MustParse(orgID),
		ProjectID:      projectID,
		Status:         StatusCompleted,
	}
	require.NoError(t, repo.Create(ctx, job))

	svc.recordCandidateExtensions(ctx, job.ID, []TypeExtension{{
		ProposedName: "Studio",
		ExtendsType:  "Organization",
		ProposedProperties: map[string]any{
			"founded": map[string]any{"type": "number"},
		},
		AddedProperties: []string{"founded"},
		MissingRequired: []string{"email"},
		Confidence:      0.8,
	}})

	rows, err := repo.GetCandidatesByJob(ctx, job.ID, CandidateStatusExtension)
	require.NoError(t, err)
	require.Len(t, rows, 1, "one refused proposal is one extension row")
	row := rows[0]
	require.Equal(t, "Organization", row.TypeName,
		"the row names the registered type it would have extended, so no second type is proposed")
	require.Equal(t, CandidateStatusExtension, row.Status)
	require.Equal(t, float32(0.8), row.Confidence)
	require.Contains(t, row.InferredSchema, "founded")
	require.Equal(t, JSONArray{"email"}, row.RequiredProperties)
	require.NotNil(t, row.ExtractionContext)
	require.Contains(t, *row.ExtractionContext, "Studio")
	require.Contains(t, *row.ExtractionContext, "adds properties founded")
}

// TestReconcileKeepsRegisteredDefinitionAndApplyIsANoOp is the end-to-end half of
// task 5.4: a discovery-owned type installed earlier is not widened by a later
// run that proposes extra properties. The pack carries the registered definition,
// the apply refreshes nothing (no new property, no version bump), and the earlier
// silent union — refreshMaterialisedType writing the union back — is what this
// prevents (spec "A redefinition is reported, not written").
func TestReconcileKeepsRegisteredDefinitionAndApplyIsANoOp(t *testing.T) {
	h := newTreeHarness(t, "discoveryjobs_extension_apply")

	first := h.pendingPack(t, JSONMap{
		"Person": map[string]any{
			"type":       "object",
			"required":   []string{"name"},
			"properties": map[string]any{"name": map[string]any{"type": "string"}},
		},
	})
	h.apply(t, first, "Person")
	before := h.refreshedRow(t, "Person")

	registered, err := h.repo.RegisteredTypes(h.ctx, h.projectID)
	require.NoError(t, err)
	require.Len(t, registered, 1)

	reconciled := h.svc.reconcileDiscoveredSchema(registered, nil, []DiscoveredType{{
		TypeName: "Person",
		Properties: map[string]any{
			"name":  map[string]any{"type": "string"},
			"email": map[string]any{"type": "string"},
		},
		RequiredProperties: []string{"name", "email"},
	}}, nil)
	require.Len(t, reconciled.Extensions, 1, "the extra property is reported, not written")
	require.Equal(t, "Person", reconciled.Extensions[0].ExtendsType)

	packed := asPropertyMap(reconciled.ObjectTypeSchemas["Person"].(map[string]any)["properties"])
	require.NotContains(t, packed, "email", "the pack carries the registered definition")
	require.Contains(t, packed, "name")

	second := h.pendingPack(t, reconciled.ObjectTypeSchemas)
	h.apply(t, second, "Person")

	after := h.refreshedRow(t, "Person")
	require.Equal(t, string(before.JSONSchema), string(after.JSONSchema),
		"the apply must not widen the registered type with the refused property")
	require.NotContains(t, string(after.JSONSchema), `"email"`)
	require.NotContains(t, string(after.JSONSchema), `"name","email"`)
	require.Equal(t, before.SchemaVersion, after.SchemaVersion,
		"an identical definition is not a version bump")
}
