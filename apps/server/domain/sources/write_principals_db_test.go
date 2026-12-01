package sources

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	"github.com/emergent-company/emergent.memory/domain/graph"
	"github.com/emergent-company/emergent.memory/internal/testdb"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
)

// write_principals_db_test.go covers the storage half of the source write-policy
// follow-up (#1701): the principal list survives a round trip, replace semantics
// really replace, and a source outside the project is not writable.

func seedWritePrincipalProject(t *testing.T, ctx context.Context, db bun.IDB, name string) (uuid.UUID, uuid.UUID) {
	t.Helper()
	orgID, projectID := uuid.New(), uuid.New()
	_, err := db.ExecContext(ctx, `INSERT INTO kb.orgs (id, name) VALUES (?, ?)`, orgID, name+"-org")
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `INSERT INTO kb.projects (id, organization_id, name) VALUES (?, ?, ?)`, projectID, orgID, name+"-project")
	require.NoError(t, err)
	return orgID, projectID
}

func newWritePrincipalSource(projectID uuid.UUID) *Source {
	return &Source{
		ID:          uuid.New(),
		ProjectID:   projectID,
		Provider:    ProviderTypeGitHubApp,
		DisplayName: "mirror",
		WritePolicy: WritePolicyExclusive,
	}
}

// listPrincipalKeys renders a list as a set of "kind[:id|:role]" strings so an
// assertion does not depend on row order.
func listPrincipalKeys(rows []graph.SourceWritePrincipal) map[string]bool {
	out := make(map[string]bool, len(rows))
	for _, row := range rows {
		key := row.Kind
		if row.PrincipalID != nil {
			key += ":" + row.PrincipalID.String()
		}
		if row.Role != nil {
			key += ":" + *row.Role
		}
		out[key] = true
	}
	return out
}

// TestWritePrincipalsRoundTripAndReplace pins the storage contract: the list
// created with the source is readable, a replace swaps the whole list rather
// than appending, and nil clears it.
func TestWritePrincipalsRoundTripAndReplace(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	ctx := context.Background()
	db := testdb.SetupTestDBOrFail(t, ctx, "source_write_principals")
	defer db.Close()
	repo := NewRepository(db.DB, slog.New(slog.NewTextHandler(io.Discard, nil)))

	_, projectID := seedWritePrincipalProject(t, ctx, db.DB, "write-principals")
	alice, agent := uuid.New(), uuid.New()

	src, err := repo.CreateWithGrant(ctx, newWritePrincipalSource(projectID), nil, []graph.SourceWritePrincipal{
		{Kind: graph.SourcePrincipalUser, PrincipalID: &alice},
		{Kind: graph.SourcePrincipalProject},
	})
	require.NoError(t, err)
	require.NotEqual(t, uuid.Nil, src.ID)

	got, err := repo.ListWritePrincipals(ctx, projectID, []uuid.UUID{src.ID})
	require.NoError(t, err)
	require.Len(t, got[src.ID], 2)
	require.Equal(t, map[string]bool{
		"user:" + alice.String(): true,
		"project":                true,
	}, listPrincipalKeys(got[src.ID]))
	for _, row := range got[src.ID] {
		require.Equal(t, graph.SourceCapabilityWrite, row.Capability,
			"a principal created through the API grants write, the only capability shipped")
	}

	// Replace swaps the list: the old entries are gone, not appended to.
	role := "project_user"
	require.NoError(t, repo.ReplaceWritePrincipals(ctx, projectID, src.ID, []graph.SourceWritePrincipal{
		{Kind: graph.SourcePrincipalAgent, PrincipalID: &agent},
		{Kind: graph.SourcePrincipalRole, Role: &role},
	}))
	got, err = repo.ListWritePrincipals(ctx, projectID, []uuid.UUID{src.ID})
	require.NoError(t, err)
	require.Equal(t, map[string]bool{
		"agent:" + agent.String(): true,
		"role:" + role:            true,
	}, listPrincipalKeys(got[src.ID]))

	// nil clears the list, which reads as owner-only.
	require.NoError(t, repo.ReplaceWritePrincipals(ctx, projectID, src.ID, nil))
	got, err = repo.ListWritePrincipals(ctx, projectID, []uuid.UUID{src.ID})
	require.NoError(t, err)
	require.Empty(t, got[src.ID])
}

// TestWritePrincipalsScopedToProject pins the tenancy boundary: the list is read
// and replaced by (project, source), so one project cannot read or rewrite
// another project's grants by naming a source id.
func TestWritePrincipalsScopedToProject(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	ctx := context.Background()
	db := testdb.SetupTestDBOrFail(t, ctx, "source_write_principals_scope")
	defer db.Close()
	repo := NewRepository(db.DB, slog.New(slog.NewTextHandler(io.Discard, nil)))

	_, projectA := seedWritePrincipalProject(t, ctx, db.DB, "write-principals-a")
	_, projectB := seedWritePrincipalProject(t, ctx, db.DB, "write-principals-b")

	alice := uuid.New()
	srcA, err := repo.CreateWithGrant(ctx, newWritePrincipalSource(projectA), nil, []graph.SourceWritePrincipal{
		{Kind: graph.SourcePrincipalUser, PrincipalID: &alice},
	})
	require.NoError(t, err)

	// Project B cannot list project A's principal under A's source id.
	other, err := repo.ListWritePrincipals(ctx, projectB, []uuid.UUID{srcA.ID})
	require.NoError(t, err)
	require.Empty(t, other[srcA.ID])

	// Project B cannot replace it either, and the row survives the attempt.
	err = repo.ReplaceWritePrincipals(ctx, projectB, srcA.ID, nil)
	require.True(t, errors.Is(err, apperror.ErrNotFound), "want not-found, got %v", err)
	got, err := repo.ListWritePrincipals(ctx, projectA, []uuid.UUID{srcA.ID})
	require.NoError(t, err)
	require.Len(t, got[srcA.ID], 1)

	// A source that does not exist is not-found rather than an orphan insert.
	err = repo.ReplaceWritePrincipals(ctx, projectA, uuid.New(), []graph.SourceWritePrincipal{
		{Kind: graph.SourcePrincipalProject},
	})
	require.True(t, errors.Is(err, apperror.ErrNotFound), "want not-found, got %v", err)
}

// TestUpdateWithWritePrincipalsSavesPolicyAndListTogether pins the atomicity the
// service relies on (#1701): the settings save that switches a source to
// exclusive also stores the people it invites, in one write. A nil list means
// "leave it alone", which is what a partial edit sends.
func TestUpdateWithWritePrincipalsSavesPolicyAndListTogether(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	ctx := context.Background()
	db := testdb.SetupTestDBOrFail(t, ctx, "source_write_principals_update")
	defer db.Close()
	repo := NewRepository(db.DB, slog.New(slog.NewTextHandler(io.Discard, nil)))

	_, projectID := seedWritePrincipalProject(t, ctx, db.DB, "write-principals-update")
	src := newWritePrincipalSource(projectID)
	src.WritePolicy = WritePolicyShared
	_, err := repo.CreateWithGrant(ctx, src, nil, nil)
	require.NoError(t, err)

	alice := uuid.New()
	src.WritePolicy = WritePolicyExclusive
	rows := []graph.SourceWritePrincipal{{Kind: graph.SourcePrincipalUser, PrincipalID: &alice}}
	updated, err := repo.UpdateWithWritePrincipals(ctx, src, &rows)
	require.NoError(t, err)
	require.Equal(t, WritePolicyExclusive, updated.WritePolicy)

	got, err := repo.ListWritePrincipals(ctx, projectID, []uuid.UUID{src.ID})
	require.NoError(t, err)
	require.Equal(t, map[string]bool{"user:" + alice.String(): true}, listPrincipalKeys(got[src.ID]))

	// A nil list leaves the stored principals alone.
	src.DisplayName = "renamed"
	_, err = repo.UpdateWithWritePrincipals(ctx, src, nil)
	require.NoError(t, err)
	got, err = repo.ListWritePrincipals(ctx, projectID, []uuid.UUID{src.ID})
	require.NoError(t, err)
	require.Len(t, got[src.ID], 1)

	// An empty list clears them.
	empty := []graph.SourceWritePrincipal{}
	_, err = repo.UpdateWithWritePrincipals(ctx, src, &empty)
	require.NoError(t, err)
	got, err = repo.ListWritePrincipals(ctx, projectID, []uuid.UUID{src.ID})
	require.NoError(t, err)
	require.Empty(t, got[src.ID])
}
