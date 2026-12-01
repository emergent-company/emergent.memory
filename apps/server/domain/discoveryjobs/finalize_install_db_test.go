package discoveryjobs

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/internal/testdb"
	"github.com/emergent-company/emergent.memory/pkg/auth"
)

// TestFinalizeCreateReportsInstallFailure pins #1665: a create-mode finalize
// whose auto-install fails must report the failure instead of returning the
// success payload. Left swallowed, the caller is told the pack was created and
// installed while the project holds no such install, and the pack row that does
// exist makes a retry fail on the unique name.
//
// The install is made to fail with a trigger on kb.project_schemas. The pack
// insert and the assignment now share one transaction, so the failure must roll
// the pack row back as well and a retry is not blocked by the unique name that
// stranded the original bug's caller.
func TestFinalizeCreateReportsInstallFailure(t *testing.T) {
	ctx := context.Background()
	testDB := testdb.SetupTestDBOrFail(t, ctx, "discoveryjobs_finalize_install")
	t.Cleanup(testDB.Close)
	db := testDB.DB

	orgID := uuid.NewString()
	projectID := uuid.New()
	_, err := db.NewRaw(
		`INSERT INTO kb.orgs (id, name, created_at, updated_at) VALUES (?, 'T', now(), now())`, orgID).Exec(ctx)
	require.NoError(t, err)
	_, err = db.NewRaw(
		`INSERT INTO kb.projects (id, name, organization_id, created_at, updated_at) VALUES (?, 'T', ?, now(), now())`,
		projectID, orgID).Exec(ctx)
	require.NoError(t, err)

	_, err = db.NewRaw(`
		CREATE FUNCTION test_refuse_project_schema_install() RETURNS trigger
		LANGUAGE plpgsql AS $$
		BEGIN
			RAISE EXCEPTION 'project schema install refused by test';
		END;
		$$`).Exec(ctx)
	require.NoError(t, err)
	_, err = db.NewRaw(`
		CREATE TRIGGER test_refuse_project_schema_install
		BEFORE INSERT ON kb.project_schemas
		FOR EACH ROW EXECUTE FUNCTION test_refuse_project_schema_install()`).Exec(ctx)
	require.NoError(t, err)

	repo := NewRepository(db, quietLogger())
	job := &DiscoveryJob{
		ID:             uuid.New(),
		OrganizationID: uuid.MustParse(orgID),
		ProjectID:      projectID,
		Status:         StatusCompleted,
		Progress:       JSONMap{"message": "stub"},
	}
	require.NoError(t, repo.Create(ctx, job))

	svc := &Service{repo: repo, log: quietLogger()}
	// A project-bound token satisfies requireJobAccess without seeding org
	// membership rows.
	authCtx := auth.ContextWithUser(ctx, &auth.AuthUser{
		ID:                uuid.NewString(),
		APITokenID:        "tok-install-failure",
		APITokenProjectID: projectID.String(),
	})

	resp, err := svc.FinalizeDiscovery(authCtx, job.ID, projectID, &FinalizeDiscoveryRequest{
		Mode:          "create",
		PackName:      "Pinned Install Failure",
		IncludedTypes: []IncludedType{{TypeName: "Widget", Description: "A widget."}},
	})

	require.Error(t, err, "an install failure must reach the caller, not a success payload")
	require.Nil(t, resp)
	require.Contains(t, err.Error(), "install the generated schema",
		"the error must name the failed step so the caller knows the pack is not installed")

	// The pack insert and the assignment share the transaction the install
	// failed in, so neither row survives: the caller can retry the same request
	// instead of tripping over a pack that was created but never installed.
	var packCount int
	packCount, err = db.NewSelect().TableExpr("kb.graph_schemas").
		Where("project_id = ?", projectID).Count(ctx)
	require.NoError(t, err)
	require.Equal(t, 0, packCount, "a failed install must roll the pack row back")

	var installedCount int
	installedCount, err = db.NewSelect().TableExpr("kb.project_schemas").
		Where("project_id = ?", projectID).Count(ctx)
	require.NoError(t, err)
	require.Equal(t, 0, installedCount, "no install must be recorded for the failed call")
}
