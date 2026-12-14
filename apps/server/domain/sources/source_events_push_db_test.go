package sources

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/agents"
	"github.com/emergent-company/emergent.memory/domain/githubapp"
	"github.com/emergent-company/emergent.memory/internal/config"
	"github.com/emergent-company/emergent.memory/internal/testdb"
	cryptoutil "github.com/emergent-company/emergent.memory/pkg/crypto"
)

// TestSourceEventDispatcherPushInvalidatesAncestryOnlyApproval is the end-to-end
// half of #1929: a base force-push emits only a push delivery, and the stale
// ancestry-only green must be replaced with a red required check for that head.
func TestSourceEventDispatcherPushInvalidatesAncestryOnlyApproval(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	ctx := context.Background()
	db := testutilDB(t, ctx, "source_events_push")
	defer db.Close()
	repo := NewRepository(db.DB, slog.New(slog.NewTextHandler(io.Discard, nil)))
	agentsRepo := agents.NewRepository(db.DB)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	orgID, projectID, agentID, sourceID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	_, err := db.DB.ExecContext(ctx, `INSERT INTO kb.orgs (id, name) VALUES (?, ?)`, orgID, "push-org")
	require.NoError(t, err)
	_, err = db.DB.ExecContext(ctx, `INSERT INTO kb.projects (id, organization_id, name) VALUES (?, ?, ?)`, projectID, orgID, "push-project")
	require.NoError(t, err)
	_, err = db.DB.ExecContext(ctx, `INSERT INTO kb.agents (id, name, strategy_type, cron_schedule, project_id) VALUES (?, ?, 'definition', '', ?)`, agentID, "review-agent", projectID)
	require.NoError(t, err)

	keyHex, err := cryptoutil.GenerateKey()
	require.NoError(t, err)
	keyBytes, err := hex.DecodeString(keyHex)
	require.NoError(t, err)
	const webhookSecret = "whsec"
	sealedKey, err := SealSourceBlob(keyBytes, rsaPEM(t))
	require.NoError(t, err)
	sealedSecret, err := SealSourceBlob(keyBytes, []byte(webhookSecret))
	require.NoError(t, err)
	app := &SourceApp{OrgID: orgID, Provider: "github", AppID: 99, Slug: "memory-reviewer", PrivateKeyEncrypted: sealedKey, WebhookSecretEncrypted: sealedSecret}
	require.NoError(t, repo.CreateSourceApp(ctx, app))

	_, err = db.DB.ExecContext(ctx, `INSERT INTO kb.sources (id, project_id, provider, display_name, app_id, external_account_id, config, status)
		VALUES (?, ?, 'github_app', 'bot', ?, '42', '{"repos":["owner/repo"]}'::jsonb, 'active')`, sourceID, projectID, app.ID)
	require.NoError(t, err)
	// A pull_request trigger is what makes the source own review gates.
	require.NoError(t, repo.CreateSourceTrigger(ctx, &SourceTrigger{
		ProjectID: projectID, SourceID: sourceID, EventType: "pull_request",
		AgentID: agentID, Queue: "review", EventFilter: map[string]any{}, Enabled: true,
	}))

	const (
		headSHA = "head-1"
		oldBase = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		newBase = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	)
	required := `[{"agentId":"` + uuid.NewString() + `","name":"review"}]`
	_, err = db.DB.ExecContext(ctx, `INSERT INTO kb.review_gates
		(project_id, subject_type, subject_ref, head_sha, required_reviewers, status)
		VALUES (?, 'GitHubPullRequest', 'owner/repo#7', ?, ?::jsonb, 'pending')`, projectID, headSHA, required)
	require.NoError(t, err)
	gates := NewReviewGateService(repo, agentsRepo, log)
	_, err = gates.MarkAncestryOnly(ctx, projectID, "GitHubPullRequest", "owner/repo#7", headSHA,
		ReviewAncestryEvidence{BaseSHA: oldBase, HeadTreeSHA: "tree-dev"},
		"ancestry-only merge-back: the head tree is byte-identical to the base tip's tree")
	require.NoError(t, err)

	type postedCheck struct {
		Name       string `json:"name"`
		HeadSHA    string `json:"head_sha"`
		Status     string `json:"status"`
		Conclusion string `json:"conclusion"`
		Output     struct {
			Title   string `json:"title"`
			Summary string `json:"summary"`
		} `json:"output"`
	}
	var (
		mu      sync.Mutex
		checks  []postedCheck
		fakeURL string
	)
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/app/installations/42/access_tokens":
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"token":"ghs_test","expires_at":"` + time.Now().Add(time.Hour).UTC().Format(time.RFC3339) + `"}`))
		case r.URL.Path == "/repos/owner/repo/check-runs" && r.Method == http.MethodPost:
			var body postedCheck
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode published check: %v", err)
			}
			mu.Lock()
			checks = append(checks, body)
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			// id 0 skips the supersede sweep: this test asserts the published
			// failure payload, not the pending-run cleanup.
			_, _ = w.Write([]byte(`{"id":0}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer fake.Close()
	fakeURL = fake.URL

	dispatcher := NewSourceEventDispatcher(repo, agentsRepo, &config.Config{
		LLMProvider:  config.LLMProviderConfig{EncryptionKey: keyHex},
		GitHubSource: config.GitHubSourceConfig{APIBaseURL: fakeURL},
	}, log)
	dispatcher.minter = githubapp.NewTokenMinter(fakeURL, fake.Client())
	dispatcher.newClient = func(_, token string) *githubapp.Client {
		return githubapp.NewClient(fakeURL, token, fake.Client())
	}
	dispatcher.reviewGates = gates

	push := func(delivery, before, after string) error {
		body := []byte(fmt.Sprintf(`{"ref":"refs/heads/dev","before":%q,"after":%q,"forced":true,"deleted":false,
			"installation":{"id":42},"repository":{"full_name":"owner/repo"},
			"sender":{"login":"mkucharz","type":"User"}}`, before, after))
		return dispatcher.HandleWebhook(ctx, app.WebhookKey, "push", delivery, signWebhook(webhookSecret, body), body)
	}

	require.NoError(t, push("p1", oldBase, newBase))

	gate, err := gates.Get(ctx, projectID, "GitHubPullRequest", "owner/repo#7", headSHA)
	require.NoError(t, err)
	require.Equal(t, ReviewGatePending, gate.Status,
		"a base push must reopen the ancestry-only approval")
	require.Contains(t, gate.StatusReason, reviewGateAncestryInvalidatedPrefix)

	mu.Lock()
	require.Len(t, checks, 1, "the required reviewed check must be republished red")
	published := checks[0]
	mu.Unlock()
	require.Equal(t, "reviewed", published.Name)
	require.Equal(t, headSHA, published.HeadSHA)
	require.Equal(t, "completed", published.Status)
	require.Equal(t, "failure", published.Conclusion)
	require.Equal(t, "reviewed: unapprovable", published.Output.Title)
	require.Contains(t, published.Output.Summary, oldBase)
	require.Contains(t, published.Output.Summary, newBase)

	// A redelivery of the same push republishes the red check rather than
	// leaving the gate silently invalidated with an unknown check state.
	require.NoError(t, push("p1", oldBase, newBase))
	mu.Lock()
	require.Len(t, checks, 2)
	mu.Unlock()

	// A push whose previous tip is not the verified base belongs to another
	// branch; it must not touch this gate.
	require.NoError(t, push("p2", strings.Repeat("c", 40), strings.Repeat("d", 40)))
	mu.Lock()
	require.Len(t, checks, 2)
	mu.Unlock()
}
