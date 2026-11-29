package sources

import (
	"context"
	"encoding/hex"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/agents"
	"github.com/emergent-company/emergent.memory/domain/githubapp"
	"github.com/emergent-company/emergent.memory/domain/graph"
	"github.com/emergent-company/emergent.memory/internal/config"
	"github.com/emergent-company/emergent.memory/internal/testdb"
	cryptoutil "github.com/emergent-company/emergent.memory/pkg/crypto"
)

// TestSourceEventDispatcherMergedPRRetiresClaimLabels pins the claim-label
// retirement on a merged PR that closes its issue. The labels are a projection
// of the item's lifecycle, so leaving "status: in-progress" and "manager: …"
// behind makes a closed item look claimed and active for ever. Nothing else in
// the package exercises this path, so a refactor could silently drop the
// deletes.
func TestSourceEventDispatcherMergedPRRetiresClaimLabels(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	ctx := context.Background()
	db := testutilDB(t, ctx, "source_events_merged_claim")
	defer db.Close()
	repo := NewRepository(db.DB, slog.New(slog.NewTextHandler(io.Discard, nil)))

	orgID, projectID, agentID, sourceID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	_, err := db.DB.ExecContext(ctx, `INSERT INTO kb.orgs (id, name) VALUES (?, ?)`, orgID, "merged-claim-org")
	require.NoError(t, err)
	_, err = db.DB.ExecContext(ctx, `INSERT INTO kb.projects (id, organization_id, name) VALUES (?, ?, ?)`, projectID, orgID, "merged-claim-project")
	require.NoError(t, err)
	_, err = db.DB.ExecContext(ctx, `INSERT INTO kb.agents (id, name, strategy_type, cron_schedule, project_id) VALUES (?, ?, 'definition', '', ?)`, agentID, "coding-agent", projectID)
	require.NoError(t, err)

	keyHex, err := cryptoutil.GenerateKey()
	require.NoError(t, err)
	keyBytes, err := hex.DecodeString(keyHex)
	require.NoError(t, err)
	const webhookSecret = "whsec-merged"
	sealedKey, err := SealSourceBlob(keyBytes, rsaPEM(t))
	require.NoError(t, err)
	sealedSecret, err := SealSourceBlob(keyBytes, []byte(webhookSecret))
	require.NoError(t, err)
	app := &SourceApp{OrgID: orgID, Provider: "github", AppID: 99, Slug: "memory-coder", PrivateKeyEncrypted: sealedKey, WebhookSecretEncrypted: sealedSecret}
	require.NoError(t, repo.CreateSourceApp(ctx, app))

	_, err = db.DB.ExecContext(ctx, `INSERT INTO kb.sources (id, project_id, provider, display_name, app_id, external_account_id, config, status)
		VALUES (?, ?, 'github_app', 'coding', ?, '42', '{"repos":["owner/repo"]}'::jsonb, 'active')`, sourceID, projectID, app.ID)
	require.NoError(t, err)

	var mu sync.Mutex
	var calls []string
	record := func(r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, r.Method+" "+r.URL.Path)
	}
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/app/installations/42/access_tokens":
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"token":"ghs_test","expires_at":"2099-01-01T00:00:00Z"}`))
		case r.Method == http.MethodPatch && r.URL.Path == "/repos/owner/repo/issues/7":
			record(r)
			_, _ = w.Write([]byte(`{"number":7,"state":"closed"}`))
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/repos/owner/repo/issues/7/labels/"):
			record(r)
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer fake.Close()

	dispatcher := NewSourceEventDispatcher(repo, agents.NewRepository(db.DB), &config.Config{
		LLMProvider:  config.LLMProviderConfig{EncryptionKey: keyHex},
		GitHubSource: config.GitHubSourceConfig{APIBaseURL: fake.URL},
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	dispatcher.minter = githubapp.NewTokenMinter(fake.URL, fake.Client())
	dispatcher.newClient = func(_, token string) *githubapp.Client {
		return githubapp.NewClient(fake.URL, token, fake.Client())
	}
	// The linked issue must resolve so the dispatcher records a merged,
	// closing link and takes the close+retire path.
	dispatcher.workObjects = &fakePRLinkStore{issue: &graph.GraphObject{
		CanonicalID: uuid.New(), Type: "GitHubIssue", Status: ptr("in_progress"),
		Properties: map[string]any{"repo": "owner/repo", "issue_number": 7, "source_id": sourceID.String()},
	}}

	body := []byte(`{"action":"closed","installation":{"id":42},"repository":{"full_name":"owner/repo"},"pull_request":{"number":7,"title":"fix","body":"Closes #7","state":"closed","merged":true,"draft":false,"user":{"login":"mkucharz","type":"User"},"base":{"ref":"dev","sha":"b0"},"head":{"ref":"feat/x","sha":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}}}`)
	require.NoError(t, dispatcher.HandleWebhook(ctx, app.WebhookKey, "pull_request", "d-merged", signWebhook(webhookSecret, body), body))

	mu.Lock()
	got := append([]string(nil), calls...)
	mu.Unlock()

	require.Contains(t, got, "PATCH /repos/owner/repo/issues/7", "a merged closing PR must close its issue")
	for _, label := range []string{issueClaimStatusLabel, issueClaimBlockedLabel, issueClaimManagerLabel} {
		require.Contains(t, got, "DELETE /repos/owner/repo/issues/7/labels/"+label,
			"a closed item must not keep advertising %q", label)
	}

	link, err := repo.FindSourceIssuePRLink(ctx, projectID, "owner/repo", 7)
	require.NoError(t, err)
	require.Equal(t, "merged", link.State)
	require.True(t, link.ClosesIssue)
}
