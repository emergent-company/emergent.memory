package sources

import (
	"context"
	"io"
	"log/slog"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/extraction/agents"
	"github.com/emergent-company/emergent.memory/domain/githubapp"
	"github.com/emergent-company/emergent.memory/domain/graph"
	"github.com/emergent-company/emergent.memory/internal/config"
	"github.com/emergent-company/emergent.memory/internal/testdb"
)

// backfillIssueSchemaProvider serves the GitHubIssue type the backfill writes,
// with the pack's board vocabulary, so the real graph guard is active in the
// test rather than bypassed by a fake store.
type backfillIssueSchemaProvider struct{}

func (backfillIssueSchemaProvider) GetProjectSchemas(context.Context, string) (*graph.ExtractionSchemas, error) {
	return &graph.ExtractionSchemas{
		ObjectSchemas: map[string]agents.ObjectSchema{
			"GitHubIssue": {
				Name: "GitHubIssue",
				ObjectTypeWorkConfig: agents.ObjectTypeWorkConfig{
					BoardEnabled: true,
					AllowedStatuses: []string{
						GitHubIssueInitialStatus, GitHubIssueReadyStatus,
						"review", "revision", "blocked", "done", "cancelled",
					},
				},
			},
		},
	}, nil
}

func (backfillIssueSchemaProvider) InvalidateProjectCache(string) {}

// TestUpsertBackfilledIssueKeepsRecordedReporter pins the re-import
// carry-forward end to end. The property bag is replaced on upsert, so the
// second import — whose GitHub response omits `user`, as a deleted or withheld
// account is returned — must keep the reporter the first import recorded rather
// than erasing it. This is the path the helper's unit test cannot see: the
// backfill has to pass the previously read object through.
func TestUpsertBackfilledIssueKeepsRecordedReporter(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	ctx := context.Background()
	db := testutilDB(t, ctx, "issue_backfill")
	defer db.Close()

	orgID, projectID, sourceID := uuid.New(), uuid.New(), uuid.New()
	_, err := db.DB.ExecContext(ctx, `INSERT INTO kb.orgs (id, name) VALUES (?, ?)`, orgID, "backfill-org")
	require.NoError(t, err)
	_, err = db.DB.ExecContext(ctx, `INSERT INTO kb.projects (id, organization_id, name) VALUES (?, ?, ?)`, projectID, orgID, "backfill-project")
	require.NoError(t, err)
	// The graph writer stamps the source the external ref names as the record's
	// owner, and graph_objects enforces that with a foreign key.
	_, err = db.DB.ExecContext(ctx, `INSERT INTO kb.sources (id, project_id, provider, display_name, status)
		VALUES (?, ?, 'github_app', 'backfill', 'active')`, sourceID, projectID)
	require.NoError(t, err)

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg := &config.Config{}
	cfg.Graph.MaxListLimit = 100_000
	graphSvc := graph.NewService(
		graph.NewRepository(db.DB, log, cfg), log,
		backfillIssueSchemaProvider{}, nil, nil, nil, nil, nil, nil, nil,
	)
	svc := &Service{graph: graphSvc}
	ref := graph.NewExternalRef(sourceID, "owner/repo#7", "")

	issue := githubapp.IssueState{
		Number: 7, Title: "fix it", Body: "details", State: "open",
		HTMLURL: "https://github.com/owner/repo/issues/7",
	}
	issue.User.Login, issue.User.Type = "octocat", "User"
	require.NoError(t, svc.upsertBackfilledIssue(ctx, projectID, sourceID, "owner/repo", issue))

	head, err := graphSvc.FindHeadObjectByExternalRef(ctx, projectID.String(), "GitHubIssue", ref)
	require.NoError(t, err)
	require.NotNil(t, head)
	require.Equal(t, "octocat", head.Properties["reporter"])
	require.Equal(t, "User", head.Properties["reporter_type"])

	// The re-import's response carries no user, so it can keep the identity only
	// by reading the object it already fetched. The retitle is what proves this
	// second write landed: without it a no-op import would leave the first
	// write's reporter in place and pass for the wrong reason.
	issue.User.Login, issue.User.Type = "", ""
	issue.Title = "fix it again"
	require.NoError(t, svc.upsertBackfilledIssue(ctx, projectID, sourceID, "owner/repo", issue))

	head, err = graphSvc.FindHeadObjectByExternalRef(ctx, projectID.String(), "GitHubIssue", ref)
	require.NoError(t, err)
	require.NotNil(t, head)
	require.Equal(t, "octocat", head.Properties["reporter"],
		"a response without a user must keep the recorded reporter")
	require.Equal(t, "User", head.Properties["reporter_type"])
	require.Equal(t, "fix it again", head.Properties["title"],
		"the re-import wrote, so the surviving reporter is a carried value")
}
