package sources

import (
	"context"
	"encoding/hex"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/agents"
	"github.com/emergent-company/emergent.memory/domain/githubapp"
	"github.com/emergent-company/emergent.memory/internal/config"
	"github.com/emergent-company/emergent.memory/internal/testdb"
	cryptoutil "github.com/emergent-company/emergent.memory/pkg/crypto"
)

// TestClaimWorkIssueClaimsTheLiveIssueAtRunStart is the end-to-end half of
// issue #1729: given a board item a source trigger minted, the agents domain
// calls ClaimWorkIssue when the run starts, the source row supplies the
// installation and App, and the free issue is claimed then. A second run start
// observes the claim and writes nothing. A repo outside the source's allowlist
// is refused, because the board's repo property is writable.
func TestClaimWorkIssueClaimsTheLiveIssueAtRunStart(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	ctx := context.Background()
	db := testutilDB(t, ctx, "issue_run_start_claim")
	defer db.Close()
	repo := NewRepository(db.DB, slog.New(slog.NewTextHandler(io.Discard, nil)))

	orgID, projectID, sourceID := uuid.New(), uuid.New(), uuid.New()
	_, err := db.DB.ExecContext(ctx, `INSERT INTO kb.orgs (id, name) VALUES (?, ?)`, orgID, "run-start-org")
	require.NoError(t, err)
	_, err = db.DB.ExecContext(ctx, `INSERT INTO kb.projects (id, organization_id, name) VALUES (?, ?, ?)`, projectID, orgID, "run-start-project")
	require.NoError(t, err)

	keyHex, err := cryptoutil.GenerateKey()
	require.NoError(t, err)
	keyBytes, err := hex.DecodeString(keyHex)
	require.NoError(t, err)
	sealedKey, err := SealSourceBlob(keyBytes, testRSAKeyPEM(t))
	require.NoError(t, err)
	sealedSecret, err := SealSourceBlob(keyBytes, []byte("whsec-run-start"))
	require.NoError(t, err)
	app := &SourceApp{OrgID: orgID, Provider: "github", AppID: 99, Slug: "memory-coder", PrivateKeyEncrypted: sealedKey, WebhookSecretEncrypted: sealedSecret}
	require.NoError(t, repo.CreateSourceApp(ctx, app))
	_, err = db.DB.ExecContext(ctx, `INSERT INTO kb.sources (id, project_id, provider, display_name, app_id, external_account_id, config, status)
		VALUES (?, ?, 'github_app', 'issues', ?, '42', '{"repos":["owner/repo"],"assignee_login":"mkucharz"}'::jsonb, 'active')`, sourceID, projectID, app.ID)
	require.NoError(t, err)

	claimed := false
	writes := 0
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/app/installations/42/access_tokens":
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"token":"ghs_test","expires_at":"2099-01-01T00:00:00Z"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/owner/repo/issues/7":
			labels := `[]`
			assignees := `[]`
			if claimed {
				labels = `[{"name":"status: in-progress"},{"name":"manager: memory-coding"},{"name":"claimed-by: ` + sourceID.String() + `"}]`
				assignees = `[{"login":"mkucharz"}]`
			}
			_, _ = w.Write([]byte(`{"number":7,"title":"fix","state":"open","labels":` + labels + `,"assignees":` + assignees + `}`))
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/repos/owner/repo/labels/"):
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"Not Found"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/owner/repo/labels":
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{}`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/owner/repo/issues/7/labels":
			writes++
			claimed = true
			_, _ = w.Write([]byte(`[{"name":"status: in-progress"},{"name":"manager: memory-coding"},{"name":"claimed-by: ` + sourceID.String() + `"}]`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/owner/repo/issues/7/assignees":
			writes++
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{}`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/owner/repo/issues/7/comments":
			writes++
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":1}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer fake.Close()

	dispatcher := NewSourceEventDispatcher(repo, nil, &config.Config{
		LLMProvider:  config.LLMProviderConfig{EncryptionKey: keyHex},
		GitHubSource: config.GitHubSourceConfig{APIBaseURL: fake.URL},
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	dispatcher.minter = githubapp.NewTokenMinter(fake.URL, fake.Client())
	dispatcher.newClient = func(_, token string) *githubapp.Client {
		return githubapp.NewClient(fake.URL, token, fake.Client())
	}

	req := agents.WorkIssueClaimRequest{
		ProjectID: projectID.String(), SourceID: sourceID.String(), TriggerID: uuid.NewString(),
		AgentName: "coding-agent", Repo: "owner/repo", IssueNumber: 7,
	}
	claim, err := dispatcher.ClaimWorkIssue(ctx, req)
	require.NoError(t, err)
	require.NotNil(t, claim)
	require.True(t, claim.Configured)
	require.False(t, claim.Foreign)
	require.Empty(t, claim.Degraded)
	require.Equal(t, 3, writes, "the run-start claim must assign, label and post one receipt")

	// The second start of the same item observes the claim instead of re-claiming.
	claim, err = dispatcher.ClaimWorkIssue(ctx, req)
	require.NoError(t, err)
	require.NotNil(t, claim)
	require.True(t, claim.Claimed)
	require.Equal(t, 3, writes, "an already-claimed issue must not be written again")

	// The repo property is writable, so a claim outside the source's allowlist
	// must be refused rather than minting a token for another repository.
	_, err = dispatcher.ClaimWorkIssue(ctx, agents.WorkIssueClaimRequest{
		ProjectID: projectID.String(), SourceID: sourceID.String(), TriggerID: uuid.NewString(),
		AgentName: "coding-agent", Repo: "attacker/elsewhere", IssueNumber: 7,
	})
	require.Error(t, err)
	require.Equal(t, 3, writes)
}
