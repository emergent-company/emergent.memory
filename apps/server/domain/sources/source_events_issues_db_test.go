package sources

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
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

type fakeIssueWorkStore struct {
	req  *graph.CreateGraphObjectRequest
	head *graph.GraphObject
}

func (f *fakeIssueWorkStore) CreateOrUpdateByExternalRef(_ context.Context, _ uuid.UUID, req *graph.CreateGraphObjectRequest, _ *uuid.UUID, _ graph.ExternalRefIdentity) (*graph.GraphObjectResponse, bool, error) {
	f.req = req
	return &graph.GraphObjectResponse{CanonicalID: uuid.New()}, true, nil
}

func (f *fakeIssueWorkStore) FindHeadObjectByExternalRef(context.Context, string, string, graph.ExternalRefIdentity) (*graph.GraphObject, error) {
	return f.head, nil
}

// insertIssueWorkRule backs a runtime agent with a definition whose GitHubIssue
// rule picks up `pickup`, and links the agent to it. Ingest only starts work on
// a lane the bound agent's rule declares (githubIssueStartAllowed), so a test
// that pins the claim/start path has to declare one. Naming the pack's initial
// lane (`backlog`) is the "auto-start on ingest" configuration; naming `ready`
// is the shipped one, where a human board move is the only start signal.
func insertIssueWorkRule(t *testing.T, ctx context.Context, db *testdb.TestDB, projectID, agentID uuid.UUID, pickup string) string {
	t.Helper()
	defID := uuid.New()
	workConfig := `{"objectRules":[{"objectType":"GitHubIssue","triggers":[{"status":"` + pickup + `"}]}]}`
	_, err := db.DB.ExecContext(ctx,
		`INSERT INTO kb.agent_definitions (id, project_id, name, visibility, work_config) VALUES (?, ?, 'Issue coding', 'project', ?::jsonb)`,
		defID, projectID, workConfig)
	require.NoError(t, err)
	_, err = db.DB.ExecContext(ctx, `UPDATE kb.agents SET agent_definition_id = ? WHERE id = ?`, defID, agentID)
	require.NoError(t, err)
	return defID.String()
}

// TestSourceEventDispatcherIssueLandsInBacklog pins the start gate for a newly
// ingested issue: with a rule that picks up `ready` (the shipped `coding`
// agent), the delivery lands the issue in the `backlog` lane, claims nothing on
// GitHub, assigns nothing and starts no run. The dispatch provenance is still
// stamped, because the human board move that starts the work needs it: the
// reconciler's unassigned-backfill guard skips an issue with neither an assignee
// nor a provable source_trigger_id.
func TestSourceEventDispatcherIssueLandsInBacklog(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	ctx := context.Background()
	db := testutilDB(t, ctx, "source_issues")
	defer db.Close()
	repo := NewRepository(db.DB, slog.New(slog.NewTextHandler(io.Discard, nil)))
	agentsRepo := agents.NewRepository(db.DB)

	orgID, projectID, agentID, sourceID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	_, err := db.DB.ExecContext(ctx, `INSERT INTO kb.orgs (id, name) VALUES (?, ?)`, orgID, "issues-org")
	require.NoError(t, err)
	_, err = db.DB.ExecContext(ctx, `INSERT INTO kb.projects (id, organization_id, name) VALUES (?, ?, ?)`, projectID, orgID, "issues-project")
	require.NoError(t, err)
	_, err = db.DB.ExecContext(ctx, `INSERT INTO kb.agents (id, name, strategy_type, cron_schedule, project_id) VALUES (?, ?, 'definition', '', ?)`, agentID, "coding-agent", projectID)
	require.NoError(t, err)
	insertIssueWorkRule(t, ctx, db, projectID, agentID, GitHubIssueReadyStatus)

	keyHex, err := cryptoutil.GenerateKey()
	require.NoError(t, err)
	keyBytes, err := hex.DecodeString(keyHex)
	require.NoError(t, err)
	const webhookSecret = "whsec-issues"
	sealedKey, err := SealSourceBlob(keyBytes, testRSAKeyPEM(t))
	require.NoError(t, err)
	sealedSecret, err := SealSourceBlob(keyBytes, []byte(webhookSecret))
	require.NoError(t, err)
	app := &SourceApp{OrgID: orgID, Provider: "github", AppID: 99, Slug: "memory-coder", PrivateKeyEncrypted: sealedKey, WebhookSecretEncrypted: sealedSecret}
	require.NoError(t, repo.CreateSourceApp(ctx, app))

	_, err = db.DB.ExecContext(ctx, `INSERT INTO kb.sources (id, project_id, provider, display_name, app_id, external_account_id, config, status)
		VALUES (?, ?, 'github_app', 'issues', ?, '42', '{"repos":["owner/repo"],"assignee_login":"mkucharz"}'::jsonb, 'active')`, sourceID, projectID, app.ID)
	require.NoError(t, err)
	trigger := &SourceTrigger{
		ProjectID: projectID, SourceID: sourceID, EventType: "issues", AgentID: agentID,
		Queue: "coding", EventFilter: map[string]any{}, Enabled: true,
		Invocation: &agents.AgentInvocation{
			Model:      "provider/coding",
			Credential: &agents.AgentCredentialRef{Kind: "github_app", Permissions: map[string]string{"contents": "write"}},
		},
	}
	require.NoError(t, repo.CreateSourceTrigger(ctx, trigger))

	liveLabels := "[]"
	var assignedPath, labelsPath, commentPath string
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/app/installations/42/access_tokens":
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"token":"ghs_test","expires_at":"2099-01-01T00:00:00Z"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/owner/repo/issues/737":
			_, _ = w.Write([]byte(`{"number":737,"title":"fix it","body":"details","state":"open","labels":` + liveLabels + `,"assignees":[]}`))
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/repos/owner/repo/labels/"):
			_, _ = w.Write([]byte(`{}`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/owner/repo/labels":
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{}`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/owner/repo/issues/737/assignees":
			assignedPath = r.URL.Path
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{}`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/owner/repo/issues/737/labels":
			labelsPath = r.URL.Path
			_, _ = w.Write([]byte(`[{"name":"status: in-progress"},{"name":"manager: memory-coding"},{"name":"claimed-by: ` + sourceID.String() + `"}]`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/owner/repo/issues/737/comments":
			commentPath = r.URL.Path
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":1}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer fake.Close()

	dispatcher := NewSourceEventDispatcher(repo, agentsRepo, &config.Config{
		LLMProvider:  config.LLMProviderConfig{EncryptionKey: keyHex},
		GitHubSource: config.GitHubSourceConfig{APIBaseURL: fake.URL},
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	dispatcher.minter = githubapp.NewTokenMinter(fake.URL, fake.Client())
	dispatcher.newClient = func(_, token string) *githubapp.Client {
		return githubapp.NewClient(fake.URL, token, fake.Client())
	}
	store := &fakeIssueWorkStore{}
	dispatcher.workObjects = store

	body := []byte(`{"action":"opened","installation":{"id":42},"repository":{"full_name":"owner/repo"},"issue":{"number":737,"title":"fix it","body":"details","state":"open","html_url":"https://github.com/owner/repo/issues/737","labels":[{"name":"bug"}],"user":{"login":"mkucharz","type":"User"}}}`)
	require.NoError(t, dispatcher.HandleWebhook(ctx, app.WebhookKey, "issues", "d-issue", signWebhook(webhookSecret, body), body))

	require.NotNil(t, store.req)
	require.Equal(t, "GitHubIssue", store.req.Type)
	require.Nil(t, store.req.Assignee, "a new issue is not routed to the agent until a human starts it")
	require.Equal(t, GitHubIssueInitialStatus, *store.req.Status,
		"a new issue lands in the backlog lane, never in the rule's pickup lane")
	require.Equal(t, trigger.ID.String(), store.req.Properties["source_trigger_id"],
		"the provenance a human board move needs is stamped on ingest")
	require.Equal(t, "coding-agent", store.req.Properties[agents.SourceDispatchedByProperty])
	require.Equal(t, "mkucharz", store.req.Properties["reporter"],
		"the board carries who reported the issue, distinct from the agent assignee")
	require.Equal(t, "User", store.req.Properties["reporter_type"])
	_, hasInvocation := store.req.Properties["run_invocation"]
	require.False(t, hasInvocation, "invocation must not be trusted from graph properties")

	resolver := NewSourceTriggerInvocationResolver(repo, agentsRepo)
	resolved, err := resolver.ResolveSourceTriggerInvocation(ctx, projectID.String(), sourceID.String(), trigger.ID.String())
	require.NoError(t, err)
	require.Equal(t, "provider/coding", resolved.Model)
	row, err := resolver.ResolveSourceTriggerRow(ctx, projectID.String(), sourceID.String(), trigger.ID.String())
	require.NoError(t, err)
	require.Equal(t, trigger.ID.String(), row.TriggerID)
	require.Equal(t, "coding-agent", row.AgentName)
	// The proof must name the source: a bare trigger id only shows some trigger
	// in the project exists, which a property writer can satisfy (issue #1438).
	_, err = resolver.ResolveSourceTriggerRow(ctx, projectID.String(), "", trigger.ID.String())
	require.Error(t, err, "a trigger pointer with no source must not prove a dispatch")

	ev, err := repo.FindSourceEventByDelivery(ctx, projectID, sourceID, "d-issue")
	require.NoError(t, err)
	require.Equal(t, SourceEventSkipped, ev.State, "landing an issue in the backlog starts no work")
	// Nothing was written to GitHub: no claim labels, no assignee, no receipt.
	// The issue stays free for the human and for a peer lane until a human
	// starts it on the board.
	require.Empty(t, assignedPath, "ingest must not assign the GitHub issue")
	require.Empty(t, labelsPath, "ingest must not write claim labels")
	require.Empty(t, commentPath, "ingest must not post a claim receipt")
	labels, ok := store.req.Properties["labels"].([]any)
	require.True(t, ok)
	require.Contains(t, labels, "bug", "the board mirrors the issue's labels without writing any")

	// A peer claim is mirrored, not adjudicated: ingest cannot see it without a
	// GitHub read, and it does not need to. The item still lands in the backlog
	// with the peer's labels on it, so the board move into the pickup lane is
	// refused by the agents-side foreign-claim guard (skipForeignIssueClaim).
	liveLabels = `[{"name":"status: in-progress"},{"name":"manager: peer-lane"}]`
	store.req = nil
	peerBody := []byte(`{"action":"opened","installation":{"id":42},"repository":{"full_name":"owner/repo"},"issue":{"number":737,"title":"fix it","body":"details","state":"open","html_url":"https://github.com/owner/repo/issues/737","labels":[{"name":"status: in-progress"},{"name":"manager: peer-lane"}],"user":{"login":"mkucharz","type":"User"}}}`)
	require.NoError(t, dispatcher.HandleWebhook(ctx, app.WebhookKey, "issues", "d-issue-peer", signWebhook(webhookSecret, peerBody), peerBody))
	require.NotNil(t, store.req, "a peer claim still lands the issue in the backlog")
	require.Equal(t, GitHubIssueInitialStatus, *store.req.Status)
	require.Nil(t, store.req.Assignee)
	peerLabels, ok := store.req.Properties["labels"].([]any)
	require.True(t, ok)
	require.Contains(t, peerLabels, "manager: peer-lane")
	ev, err = repo.FindSourceEventByDelivery(ctx, projectID, sourceID, "d-issue-peer")
	require.NoError(t, err)
	require.Equal(t, SourceEventSkipped, ev.State)

	// If the board item already exists and becomes peer-owned, it is blocked
	// rather than started.
	store.req = nil
	store.head = &graph.GraphObject{CanonicalID: uuid.New(), Type: "GitHubIssue", Status: ptr("ready"), Assignee: ptr("coding-agent"), Properties: map[string]any{}}
	peerExisting := []byte(`{"action":"labeled","installation":{"id":42},"repository":{"full_name":"owner/repo"},"issue":{"number":737,"title":"fix it","body":"details","state":"open","html_url":"https://github.com/owner/repo/issues/737","labels":[{"name":"status: in-progress"},{"name":"manager: peer-lane"}],"user":{"login":"mkucharz","type":"User"}}}`)
	require.NoError(t, dispatcher.HandleWebhook(ctx, app.WebhookKey, "issues", "d-issue-peer-existing", signWebhook(webhookSecret, peerExisting), peerExisting))
	require.NotNil(t, store.req)
	require.Equal(t, "blocked", *store.req.Status)
	require.Nil(t, store.req.Assignee)
	require.Equal(t, true, store.req.Properties["claim_conflict"])

	// A delivery that cannot start work must not stamp the dispatch markers on
	// an item that is already ready and unassigned (the bulk-backfill shape).
	// The reconciler treats a stamped item as source-dispatched and starts a
	// run, so a `labeled`/`edited` delivery on a backfilled issue must leave it
	// unstamped and idle (issue #1438). The claim check still runs (write=false)
	// to mirror labels and refuse a peer claim; here the issue is unclaimed.
	liveLabels = `[]`
	for _, action := range []string{"labeled", "edited"} {
		store.req = nil
		store.head = &graph.GraphObject{
			CanonicalID: uuid.New(), Type: "GitHubIssue", Status: ptr("ready"), Assignee: ptr(""),
			Properties: map[string]any{},
		}
		delivery := "d-issue-backfill-" + action
		nonStart := []byte(`{"action":"` + action + `","installation":{"id":42},"repository":{"full_name":"owner/repo"},"issue":{"number":737,"title":"fix it","body":"details","state":"open","html_url":"https://github.com/owner/repo/issues/737","labels":[],"user":{"login":"mkucharz","type":"User"}}}`)
		require.NoError(t, dispatcher.HandleWebhook(ctx, app.WebhookKey, "issues", delivery, signWebhook(webhookSecret, nonStart), nonStart))
		require.NotNil(t, store.req, "a non-start delivery still mirrors the board item")
		_, stamped := store.req.Properties["source_trigger_id"]
		require.False(t, stamped, "a %s delivery must not mark the item source-dispatched", action)
		_, stampedLane := store.req.Properties[agents.SourceDispatchedByProperty]
		require.False(t, stampedLane, "a %s delivery must not stamp dispatched_by", action)
		require.Nil(t, store.req.Assignee, "a non-start delivery must not assign the item")
		require.Equal(t, "ready", *store.req.Status)
		ev, err = repo.FindSourceEventByDelivery(ctx, projectID, sourceID, delivery)
		require.NoError(t, err)
		require.Equal(t, SourceEventSkipped, ev.State)
	}

	// A delivery whose payload omits the author must not erase the reporter an
	// earlier delivery recorded: the upsert replaces the property bag, and a
	// relayed or synthetic payload can arrive without `issue.user`.
	store.req = nil
	store.head = &graph.GraphObject{
		CanonicalID: uuid.New(), Type: "GitHubIssue", Status: ptr("ready"), Assignee: ptr(""),
		Properties: map[string]any{"reporter": "mkucharz", "reporter_type": "User"},
	}
	noUser := []byte(`{"action":"labeled","installation":{"id":42},"repository":{"full_name":"owner/repo"},"issue":{"number":737,"title":"fix it","body":"details","state":"open","html_url":"https://github.com/owner/repo/issues/737","labels":[]}}`)
	require.NoError(t, dispatcher.HandleWebhook(ctx, app.WebhookKey, "issues", "d-issue-no-user", signWebhook(webhookSecret, noUser), noUser))
	require.NotNil(t, store.req)
	require.Equal(t, "mkucharz", store.req.Properties["reporter"], "a payload without a user keeps the recorded reporter")
	require.Equal(t, "User", store.req.Properties["reporter_type"])

	// Reopening an item a human closed puts it back in Backlog, unassigned, with
	// its provenance restamped: the item (re)enters the board, so it takes a
	// fresh move. Inheriting the old agent would leave an item sitting in the
	// entry lane looking already routed, and the board item's agent column is a
	// human's start signal — reopening is not one. Both lanes a close can leave
	// behind are covered: `done` (a merged PR closed the issue) and `cancelled`
	// (a plain close).
	beforeAssigned, beforeLabels, beforeComment := assignedPath, labelsPath, commentPath
	liveLabels = `[]`
	reopen := []byte(`{"action":"reopened","installation":{"id":42},"repository":{"full_name":"owner/repo"},"issue":{"number":737,"title":"fix it","body":"details","state":"open","html_url":"https://github.com/owner/repo/issues/737","labels":[],"user":{"login":"mkucharz","type":"User"}}}`)
	for _, closedLane := range []string{"done", "cancelled"} {
		store.req = nil
		store.head = &graph.GraphObject{
			CanonicalID: uuid.New(), Type: "GitHubIssue", Status: ptr(closedLane), Assignee: ptr("coding-agent"),
			Properties: map[string]any{"repo": "owner/repo", "issue_number": 737, "source_id": sourceID.String()},
		}
		delivery := "d-issue-reopened-" + closedLane
		require.NoError(t, dispatcher.HandleWebhook(ctx, app.WebhookKey, "issues", delivery, signWebhook(webhookSecret, reopen), reopen))
		require.NotNil(t, store.req)
		require.Equal(t, GitHubIssueInitialStatus, *store.req.Status, "a reopen from %s lands in Backlog, not the pickup lane", closedLane)
		require.Nil(t, store.req.Assignee, "a reopen from %s clears the old agent: the item takes a fresh move", closedLane)
		require.Equal(t, trigger.ID.String(), store.req.Properties["source_trigger_id"], "a reopen restamps the provenance")
		require.Equal(t, "coding-agent", store.req.Properties[agents.SourceDispatchedByProperty])
		require.Equal(t, beforeAssigned, assignedPath, "a reopen must not assign the GitHub issue")
		require.Equal(t, beforeLabels, labelsPath, "a reopen must not write claim labels")
		require.Equal(t, beforeComment, commentPath, "a reopen must not post a receipt")
		ev, err = repo.FindSourceEventByDelivery(ctx, projectID, sourceID, delivery)
		require.NoError(t, err)
		require.Equal(t, SourceEventSkipped, ev.State, "a reopen starts no work")
	}
}

// TestSourceEventDispatcherIssueUnresolvableAgentFails pins the delivery outcome
// for a trigger whose agent cannot be resolved in this project. The item can
// neither start work nor be routed to a lane (the board resolves the lane from
// the trigger row's agent), so the delivery is recorded failed instead of being
// mirrored into the backlog as a cause-less skip — where the only symptom would
// be an issue that never starts. Closing is exempt: cancelling runs must not
// depend on the agent row.
func TestSourceEventDispatcherIssueUnresolvableAgentFails(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	ctx := context.Background()
	db := testutilDB(t, ctx, "source_issue_missing_agent")
	defer db.Close()
	repo := NewRepository(db.DB, slog.New(slog.NewTextHandler(io.Discard, nil)))
	agentsRepo := agents.NewRepository(db.DB)

	orgID, projectID, foreignProjectID := uuid.New(), uuid.New(), uuid.New()
	agentID, sourceID := uuid.New(), uuid.New()
	_, err := db.DB.ExecContext(ctx, `INSERT INTO kb.orgs (id, name) VALUES (?, ?)`, orgID, "missing-agent-org")
	require.NoError(t, err)
	_, err = db.DB.ExecContext(ctx, `INSERT INTO kb.projects (id, organization_id, name) VALUES (?, ?, ?)`, projectID, orgID, "missing-agent-project")
	require.NoError(t, err)
	_, err = db.DB.ExecContext(ctx, `INSERT INTO kb.projects (id, organization_id, name) VALUES (?, ?, ?)`, foreignProjectID, orgID, "foreign-project")
	require.NoError(t, err)
	// The agent row exists, so the trigger's foreign key holds, but the lookup is
	// scoped to the source's project and cannot see it.
	_, err = db.DB.ExecContext(ctx, `INSERT INTO kb.agents (id, name, strategy_type, cron_schedule, project_id) VALUES (?, ?, 'definition', '', ?)`, agentID, "coding-agent", foreignProjectID)
	require.NoError(t, err)

	keyHex, err := cryptoutil.GenerateKey()
	require.NoError(t, err)
	keyBytes, err := hex.DecodeString(keyHex)
	require.NoError(t, err)
	const webhookSecret = "whsec-missing-agent"
	sealedKey, err := SealSourceBlob(keyBytes, testRSAKeyPEM(t))
	require.NoError(t, err)
	sealedSecret, err := SealSourceBlob(keyBytes, []byte(webhookSecret))
	require.NoError(t, err)
	app := &SourceApp{OrgID: orgID, Provider: "github", AppID: 99, Slug: "memory-coder", PrivateKeyEncrypted: sealedKey, WebhookSecretEncrypted: sealedSecret}
	require.NoError(t, repo.CreateSourceApp(ctx, app))

	_, err = db.DB.ExecContext(ctx, `INSERT INTO kb.sources (id, project_id, provider, display_name, app_id, external_account_id, config, status)
		VALUES (?, ?, 'github_app', 'issues', ?, '42', '{"repos":["owner/repo"],"assignee_login":"mkucharz"}'::jsonb, 'active')`, sourceID, projectID, app.ID)
	require.NoError(t, err)
	trigger := &SourceTrigger{
		ProjectID: projectID, SourceID: sourceID, EventType: "issues", AgentID: agentID,
		Queue: "coding", EventFilter: map[string]any{}, Enabled: true,
	}
	require.NoError(t, repo.CreateSourceTrigger(ctx, trigger))

	// No GitHub endpoint is needed: the delivery fails before it can claim.
	dispatcher := NewSourceEventDispatcher(repo, agentsRepo, &config.Config{
		LLMProvider: config.LLMProviderConfig{EncryptionKey: keyHex},
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	store := &fakeIssueWorkStore{}
	dispatcher.workObjects = store

	body := []byte(`{"action":"opened","installation":{"id":42},"repository":{"full_name":"owner/repo"},"issue":{"number":737,"title":"fix it","body":"details","state":"open","html_url":"https://github.com/owner/repo/issues/737","labels":[{"name":"bug"}],"user":{"login":"mkucharz","type":"User"}}}`)
	err = dispatcher.HandleWebhook(ctx, app.WebhookKey, "issues", "d-missing-agent", signWebhook(webhookSecret, body), body)
	require.Error(t, err, "a delivery whose trigger names an unresolvable agent must fail")
	require.Contains(t, err.Error(), "cannot be resolved")
	require.Nil(t, store.req, "a delivery that cannot route must not mirror the issue")

	ev, err := repo.FindSourceEventByDelivery(ctx, projectID, sourceID, "d-missing-agent")
	require.NoError(t, err)
	require.Equal(t, SourceEventFailed, ev.State)
}

// TestSourceEventDispatcherIssueClaimDegradesAndDispatches is the regression
// test for issue #1438. A claim-label write GitHub drops (the add response omits
// a label, which the retry cannot fix) must not cancel the dispatch: the item is
// still created with the source trigger id, the dispatched lane and the
// degradation reason, and the delivery reports dispatched. The second scenario
// pins the post-condition: a start delivery whose persisted board item has no
// assignee and no trigger id is recorded failed, never a healthy `dispatched`.
func TestSourceEventDispatcherIssueClaimDegradesAndDispatches(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	ctx := context.Background()
	db := testutilDB(t, ctx, "source_issue_claim_degraded")
	defer db.Close()
	repo := NewRepository(db.DB, slog.New(slog.NewTextHandler(io.Discard, nil)))
	agentsRepo := agents.NewRepository(db.DB)

	orgID, projectID, agentID, sourceID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	_, err := db.DB.ExecContext(ctx, `INSERT INTO kb.orgs (id, name) VALUES (?, ?)`, orgID, "degraded-org")
	require.NoError(t, err)
	_, err = db.DB.ExecContext(ctx, `INSERT INTO kb.projects (id, organization_id, name) VALUES (?, ?, ?)`, projectID, orgID, "degraded-project")
	require.NoError(t, err)
	_, err = db.DB.ExecContext(ctx, `INSERT INTO kb.agents (id, name, strategy_type, cron_schedule, project_id) VALUES (?, ?, 'definition', '', ?)`, agentID, "coding-agent", projectID)
	require.NoError(t, err)
	// This test pins the claim-write path, which only runs when ingest starts
	// work. A rule that picks up the initial lane is the auto-start-on-ingest
	// configuration; the shipped rule picks up `ready` and leaves ingest idle.
	insertIssueWorkRule(t, ctx, db, projectID, agentID, GitHubIssueInitialStatus)

	keyHex, err := cryptoutil.GenerateKey()
	require.NoError(t, err)
	keyBytes, err := hex.DecodeString(keyHex)
	require.NoError(t, err)
	const webhookSecret = "whsec-degraded"
	sealedKey, err := SealSourceBlob(keyBytes, testRSAKeyPEM(t))
	require.NoError(t, err)
	sealedSecret, err := SealSourceBlob(keyBytes, []byte(webhookSecret))
	require.NoError(t, err)
	app := &SourceApp{OrgID: orgID, Provider: "github", AppID: 99, Slug: "memory-coder", PrivateKeyEncrypted: sealedKey, WebhookSecretEncrypted: sealedSecret}
	require.NoError(t, repo.CreateSourceApp(ctx, app))
	_, err = db.DB.ExecContext(ctx, `INSERT INTO kb.sources (id, project_id, provider, display_name, app_id, external_account_id, config, status)
		VALUES (?, ?, 'github_app', 'issues', ?, '42', '{"repos":["owner/repo"],"assignee_login":"mkucharz"}'::jsonb, 'active')`, sourceID, projectID, app.ID)
	require.NoError(t, err)
	trigger := &SourceTrigger{
		ProjectID: projectID, SourceID: sourceID, EventType: "issues", AgentID: agentID,
		Queue: "coding", EventFilter: map[string]any{}, Enabled: true,
	}
	require.NoError(t, repo.CreateSourceTrigger(ctx, trigger))

	var mu sync.Mutex
	dropClaimLabels := true
	liveLabels := []string{"bug"}
	claimLabelAdds := 0
	issueJSON := func() string {
		quoted := make([]string, 0, len(liveLabels))
		for _, label := range liveLabels {
			quoted = append(quoted, `{"name":"`+label+`"}`)
		}
		return `{"number":737,"title":"fix it","body":"details","state":"open","labels":[` + strings.Join(quoted, ",") + `],"assignees":[]}`
	}
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/app/installations/42/access_tokens":
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"token":"ghs_test","expires_at":"2099-01-01T00:00:00Z"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/owner/repo/issues/737":
			_, _ = w.Write([]byte(issueJSON()))
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/repos/owner/repo/labels/"):
			_, _ = w.Write([]byte(`{}`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/owner/repo/labels":
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{}`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/owner/repo/issues/737/assignees":
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{}`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/owner/repo/issues/737/labels":
			claimLabelAdds++
			if dropClaimLabels {
				// GitHub silently drops the labels it did not have yet.
				_, _ = w.Write([]byte(`[{"name":"status: in-progress"}]`))
				return
			}
			var req struct {
				Labels []string `json:"labels"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			liveLabels = appendUnique(liveLabels, req.Labels...)
			out := make([]map[string]string, 0, len(liveLabels))
			for _, name := range liveLabels {
				out = append(out, map[string]string{"name": name})
			}
			_ = json.NewEncoder(w).Encode(out)
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/repos/owner/repo/issues/737/labels/"):
			_, _ = w.Write([]byte(`[]`))
		case r.Method == http.MethodDelete && r.URL.Path == "/repos/owner/repo/issues/737/assignees":
			_, _ = w.Write([]byte(`{}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer fake.Close()

	dispatcher := NewSourceEventDispatcher(repo, agentsRepo, &config.Config{
		LLMProvider:  config.LLMProviderConfig{EncryptionKey: keyHex},
		GitHubSource: config.GitHubSourceConfig{APIBaseURL: fake.URL},
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	dispatcher.minter = githubapp.NewTokenMinter(fake.URL, fake.Client())
	dispatcher.newClient = func(_, token string) *githubapp.Client {
		return githubapp.NewClient(fake.URL, token, fake.Client())
	}
	store := &fakeIssueWorkStore{}
	dispatcher.workObjects = store

	body := []byte(`{"action":"opened","installation":{"id":42},"repository":{"full_name":"owner/repo"},"issue":{"number":737,"title":"fix it","body":"details","state":"open","html_url":"https://github.com/owner/repo/issues/737","labels":[{"name":"bug"}],"user":{"login":"mkucharz","type":"User"}}}`)
	require.NoError(t, dispatcher.HandleWebhook(ctx, app.WebhookKey, "issues", "d-degraded", signWebhook(webhookSecret, body), body))

	require.NotNil(t, store.req, "a dropped claim label must not cancel the board item")
	require.Equal(t, "coding-agent", *store.req.Assignee)
	require.Equal(t, GitHubIssueInitialStatus, *store.req.Status)
	require.Equal(t, trigger.ID.String(), store.req.Properties["source_trigger_id"],
		"the trigger id must not depend on the mirrored assignee")
	require.Equal(t, "coding-agent", store.req.Properties[agents.SourceDispatchedByProperty])
	degraded, _ := store.req.Properties["claim_degraded"].(string)
	require.NotEmpty(t, degraded, "a degraded claim must be visible on the item")
	require.Contains(t, degraded, "add issue claim labels")
	require.Equal(t, 2, claimLabelAdds, "the claim is retried once before it degrades")

	ev, err := repo.FindSourceEventByDelivery(ctx, projectID, sourceID, "d-degraded")
	require.NoError(t, err)
	require.Equal(t, SourceEventDispatched, ev.State)
	require.Nil(t, ev.Error)

	// Post-condition: the persisted item cannot dispatch, so the delivery must
	// be recorded failed with the reason rather than a healthy `dispatched`.
	// The head has no status, so the delivery still enters the board (as a new
	// item does) and therefore still starts work — that is what makes this an
	// assertion about the write, not about the gate.
	dropClaimLabels = false
	store.req = nil
	store.head = &graph.GraphObject{
		CanonicalID: uuid.New(), Type: "GitHubIssue", Assignee: ptr(""),
		Properties: map[string]any{},
	}
	err = dispatcher.HandleWebhook(ctx, app.WebhookKey, "issues", "d-no-assignee", signWebhook(webhookSecret, body), body)
	require.Error(t, err)
	require.Contains(t, err.Error(), "cannot dispatch")
	ev, err = repo.FindSourceEventByDelivery(ctx, projectID, sourceID, "d-no-assignee")
	require.NoError(t, err)
	require.Equal(t, SourceEventFailed, ev.State)
	require.NotNil(t, ev.Error)
	require.Contains(t, *ev.Error, "cannot dispatch")
}

func testRSAKeyPEM(t *testing.T) []byte {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
}

type fakePRLinkStore struct {
	issue    *graph.GraphObject
	issueReq *graph.CreateGraphObjectRequest
}

func (f *fakePRLinkStore) CreateOrUpdateByExternalRef(_ context.Context, _ uuid.UUID, req *graph.CreateGraphObjectRequest, _ *uuid.UUID, _ graph.ExternalRefIdentity) (*graph.GraphObjectResponse, bool, error) {
	if req.Type == "GitHubIssue" {
		f.issueReq = req
	}
	return &graph.GraphObjectResponse{CanonicalID: uuid.New()}, true, nil
}

func (f *fakePRLinkStore) FindHeadObjectByExternalRef(context.Context, string, string, graph.ExternalRefIdentity) (*graph.GraphObject, error) {
	return f.issue, nil
}

func TestEnsureIssuePRLink(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	ctx := context.Background()
	db := testutilDB(t, ctx, "issue_pr_link")
	defer db.Close()
	repo := NewRepository(db.DB, slog.New(slog.NewTextHandler(io.Discard, nil)))
	orgID, projectID, sourceID, appID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	_, err := db.DB.ExecContext(ctx, `INSERT INTO kb.orgs (id, name) VALUES (?, ?)`, orgID, "link-org")
	require.NoError(t, err)
	_, err = db.DB.ExecContext(ctx, `INSERT INTO kb.projects (id, organization_id, name) VALUES (?, ?, ?)`, projectID, orgID, "link-project")
	require.NoError(t, err)
	_, err = db.DB.ExecContext(ctx, `INSERT INTO kb.source_apps (id, org_id, provider, app_id, slug, private_key_encrypted, webhook_secret_encrypted)
		VALUES (?, ?, 'github', 99, 'link-app', '\x00'::bytea, '\x00'::bytea)`, appID, orgID)
	require.NoError(t, err)
	_, err = db.DB.ExecContext(ctx, `INSERT INTO kb.sources (id, project_id, provider, display_name, app_id, external_account_id, config, status)
		VALUES (?, ?, 'github_app', 'coding', ?, '42', '{"repos":["owner/repo"]}'::jsonb, 'active')`, sourceID, projectID, appID)
	require.NoError(t, err)
	src, err := repo.GetByID(ctx, sourceID, projectID)
	require.NoError(t, err)

	issueCanonical := uuid.New()
	store := &fakePRLinkStore{issue: &graph.GraphObject{CanonicalID: issueCanonical, Type: "GitHubIssue", Status: ptr("in_progress"), Properties: map[string]any{
		"repo": "emergent-company/emergent.memory", "issue_number": 7, "source_id": sourceID.String(), "title": "fix",
	}}}
	d := NewSourceEventDispatcher(repo, nil, &config.Config{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	d.workObjects = store
	p := &githubapp.WebhookPayload{
		Action:     "opened",
		Repository: githubapp.WebhookRepo{FullName: "owner/repo"},
		PullRequest: githubapp.WebhookPullRequest{
			Number: 42, Title: "fix", Body: "Closes #7", State: "open",
			Head: githubapp.WebhookRef{Ref: "fix/7-fix", SHA: strings.Repeat("a", 40)},
		},
	}
	_, err = d.ensureIssuePRLink(ctx, src, p, &githubapp.PullRequestState{State: "open", HeadSHA: strings.Repeat("a", 40)}, "owner/repo#42")
	require.NoError(t, err)
	link, err := repo.FindSourceIssuePRLink(ctx, projectID, "owner/repo", 42)
	require.NoError(t, err)
	require.Equal(t, issueCanonical, link.IssueCanonicalID)
	require.True(t, link.ClosesIssue)
	require.NotNil(t, store.issueReq)
	require.Equal(t, "review", *store.issueReq.Status)
	require.Equal(t, "review", store.issueReq.Properties["status"])
	require.Equal(t, "emergent-company/emergent.memory", store.issueReq.Properties["repo"])

	// A draft conversion must not cancel the issue.
	p.Action = "converted_to_draft"
	p.PullRequest.State = "open"
	_, err = d.ensureIssuePRLink(ctx, src, p, &githubapp.PullRequestState{State: "draft", HeadSHA: strings.Repeat("a", 40)}, "owner/repo#42")
	require.NoError(t, err)
	require.Equal(t, "review", *store.issueReq.Status)
	link, err = repo.FindSourceIssuePRLink(ctx, projectID, "owner/repo", 42)
	require.NoError(t, err)
	require.Equal(t, "draft", link.State)

	// Refs-only is a link but not a closing keyword.
	p.Action = "synchronize"
	p.PullRequest.State = "open"
	p.PullRequest.Body = "Refs #7"
	_, err = d.ensureIssuePRLink(ctx, src, p, &githubapp.PullRequestState{State: "open", HeadSHA: strings.Repeat("a", 40)}, "owner/repo#42")
	require.NoError(t, err)
	link, err = repo.FindSourceIssuePRLink(ctx, projectID, "owner/repo", 42)
	require.NoError(t, err)
	require.False(t, link.ClosesIssue)

	// A body-only `Refs #M` must not bind the pull request to issue M: no link
	// row and no write to M's board item (#1382).
	store.issueReq = nil
	refsOnly := &githubapp.WebhookPayload{
		Action:     "opened",
		Repository: githubapp.WebhookRepo{FullName: "owner/repo"},
		PullRequest: githubapp.WebhookPullRequest{
			Number: 43, Title: "feat(agents): agent profiles", Body: "Refs #7", State: "open",
			Head: githubapp.WebhookRef{Ref: "feat/agent-profiles", SHA: strings.Repeat("b", 40)},
		},
	}
	link, err = d.ensureIssuePRLink(ctx, src, refsOnly, &githubapp.PullRequestState{State: "open", HeadSHA: strings.Repeat("b", 40)}, "owner/repo#43")
	require.NoError(t, err)
	require.Nil(t, link)
	require.Nil(t, store.issueReq, "a Refs mention must not write the referenced issue's properties")
	_, err = repo.FindSourceIssuePRLink(ctx, projectID, "owner/repo", 43)
	require.ErrorIs(t, err, sql.ErrNoRows)

	// A settled item is never resurrected: a branch that names it links the PR
	// but leaves the status alone.
	store.issue.Status = ptr("done")
	store.issueReq = nil
	settled := &githubapp.WebhookPayload{
		Action:     "opened",
		Repository: githubapp.WebhookRepo{FullName: "owner/repo"},
		PullRequest: githubapp.WebhookPullRequest{
			Number: 44, Title: "fix: padded type", Body: "Refs #9", State: "open",
			Head: githubapp.WebhookRef{Ref: "fix/7-padded-type", SHA: strings.Repeat("c", 40)},
		},
	}
	link, err = d.ensureIssuePRLink(ctx, src, settled, &githubapp.PullRequestState{State: "open", HeadSHA: strings.Repeat("c", 40)}, "owner/repo#44")
	require.NoError(t, err)
	require.NotNil(t, link)
	require.Equal(t, 7, link.IssueNumber)
	require.NotNil(t, store.issueReq)
	require.Equal(t, "done", *store.issueReq.Status)
	require.Equal(t, "done", store.issueReq.Properties["status"])

	// A merged PR that closes the issue is the only signal the issue is
	// closed: GitHub closes it on merge, and the dispatcher's own CloseIssue
	// is bot-authored so its `issues` closed webhook is filtered. The PR path
	// must mirror state=closed so the board item never advertises a closed
	// issue as open.
	store.issue.Status = ptr("in_progress")
	store.issue.Properties = map[string]any{
		"repo": "emergent-company/emergent.memory", "issue_number": 7,
		"source_id": sourceID.String(), "title": "fix", "state": "open",
	}
	store.issueReq = nil
	mergedClose := &githubapp.WebhookPayload{
		Action:     "closed",
		Repository: githubapp.WebhookRepo{FullName: "owner/repo"},
		PullRequest: githubapp.WebhookPullRequest{
			Number: 45, Title: "fix", Body: "Closes #7", State: "closed", Merged: true,
			Head: githubapp.WebhookRef{Ref: "fix/7-fix", SHA: strings.Repeat("d", 40)},
		},
	}
	_, err = d.ensureIssuePRLink(ctx, src, mergedClose, &githubapp.PullRequestState{State: "closed", HeadSHA: strings.Repeat("d", 40)}, "owner/repo#45")
	require.NoError(t, err)
	require.NotNil(t, store.issueReq)
	require.Equal(t, "done", *store.issueReq.Status)
	require.Equal(t, "done", store.issueReq.Properties["status"])
	require.Equal(t, "closed", store.issueReq.Properties["state"])
}

func ptr(s string) *string { return &s }

// TestSourceEventDispatcherIssueDisabledAgentDoesNotClaim is the regression test
// for issue #1478. A new-issue delivery bound to a disabled agent used to claim
// the live GitHub issue — status label, manager label, claimed-by label,
// assignee and a receipt promising a PR — and only then discover the executor
// refuses the run with "agent is disabled". That claim made the issue read as
// "taken" while nobody owned it, and `claim-issue.sh --scan` skipped it. The
// delivery must instead touch nothing on GitHub, mirror the board item without an
// assignee, and record the skip with the reason. The item keeps its dispatch
// provenance so a human board move can start it later. Re-enabling the agent
// starts nothing on a redelivery — a delivery to an item already on the board is
// not an entry — but this branch is only reachable when the rule picks up the
// landing lane, so the reconciler dispatches the item from that lane once the
// agent is enabled again.
func TestSourceEventDispatcherIssueDisabledAgentDoesNotClaim(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	ctx := context.Background()
	db := testutilDB(t, ctx, "source_issue_disabled_agent")
	defer db.Close()
	repo := NewRepository(db.DB, slog.New(slog.NewTextHandler(io.Discard, nil)))
	agentsRepo := agents.NewRepository(db.DB)

	orgID, projectID, agentID, sourceID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	_, err := db.DB.ExecContext(ctx, `INSERT INTO kb.orgs (id, name) VALUES (?, ?)`, orgID, "disabled-org")
	require.NoError(t, err)
	_, err = db.DB.ExecContext(ctx, `INSERT INTO kb.projects (id, organization_id, name) VALUES (?, ?, ?)`, projectID, orgID, "disabled-project")
	require.NoError(t, err)
	_, err = db.DB.ExecContext(ctx, `INSERT INTO kb.agents (id, name, strategy_type, cron_schedule, project_id, enabled)
		VALUES (?, ?, 'definition', '', ?, false)`, agentID, "coding-agent", projectID)
	require.NoError(t, err)
	insertIssueWorkRule(t, ctx, db, projectID, agentID, GitHubIssueInitialStatus)

	keyHex, err := cryptoutil.GenerateKey()
	require.NoError(t, err)
	keyBytes, err := hex.DecodeString(keyHex)
	require.NoError(t, err)
	const webhookSecret = "whsec-disabled"
	sealedKey, err := SealSourceBlob(keyBytes, testRSAKeyPEM(t))
	require.NoError(t, err)
	sealedSecret, err := SealSourceBlob(keyBytes, []byte(webhookSecret))
	require.NoError(t, err)
	app := &SourceApp{OrgID: orgID, Provider: "github", AppID: 99, Slug: "memory-coder", PrivateKeyEncrypted: sealedKey, WebhookSecretEncrypted: sealedSecret}
	require.NoError(t, repo.CreateSourceApp(ctx, app))
	_, err = db.DB.ExecContext(ctx, `INSERT INTO kb.sources (id, project_id, provider, display_name, app_id, external_account_id, config, status)
		VALUES (?, ?, 'github_app', 'issues', ?, '42', '{"repos":["owner/repo"],"assignee_login":"mkucharz"}'::jsonb, 'active')`, sourceID, projectID, app.ID)
	require.NoError(t, err)
	trigger := &SourceTrigger{
		ProjectID: projectID, SourceID: sourceID, EventType: "issues", AgentID: agentID,
		Queue: "coding", EventFilter: map[string]any{}, Enabled: true,
	}
	require.NoError(t, repo.CreateSourceTrigger(ctx, trigger))

	var mints int
	var writes []string
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/app/installations/42/access_tokens":
			mints++
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"token":"ghs_test","expires_at":"2099-01-01T00:00:00Z"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/owner/repo/issues/737":
			_, _ = w.Write([]byte(`{"number":737,"title":"fix it","body":"details","state":"open","labels":[],"assignees":[]}`))
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/repos/owner/repo/labels/"):
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"Not Found"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/owner/repo/labels":
			_, _ = w.Write([]byte(`{}`))
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/repos/owner/repo/issues/737"):
			writes = append(writes, r.URL.Path)
			w.WriteHeader(http.StatusCreated)
			if strings.HasSuffix(r.URL.Path, "/labels") {
				_, _ = w.Write([]byte(`[{"name":"status: in-progress"},{"name":"manager: memory-coding"},{"name":"claimed-by: ` + sourceID.String() + `"}]`))
				return
			}
			_, _ = w.Write([]byte(`{}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer fake.Close()

	dispatcher := NewSourceEventDispatcher(repo, agentsRepo, &config.Config{
		LLMProvider:  config.LLMProviderConfig{EncryptionKey: keyHex},
		GitHubSource: config.GitHubSourceConfig{APIBaseURL: fake.URL},
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	dispatcher.minter = githubapp.NewTokenMinter(fake.URL, fake.Client())
	dispatcher.newClient = func(_, token string) *githubapp.Client {
		return githubapp.NewClient(fake.URL, token, fake.Client())
	}
	store := &fakeIssueWorkStore{}
	dispatcher.workObjects = store

	body := []byte(`{"action":"opened","installation":{"id":42},"repository":{"full_name":"owner/repo"},"issue":{"number":737,"title":"fix it","body":"details","state":"open","html_url":"https://github.com/owner/repo/issues/737","labels":[{"name":"bug"}],"user":{"login":"mkucharz","type":"User"}}}`)

	// Disabled agent: no claim, no assignee, no receipt, no token, no run.
	require.NoError(t, dispatcher.HandleWebhook(ctx, app.WebhookKey, "issues", "d-disabled", signWebhook(webhookSecret, body), body))
	require.Empty(t, writes, "a disabled agent must not write a claim label, assignee or receipt")
	require.Zero(t, mints, "a disabled agent must not even mint a token for a claim it cannot use")
	require.Equal(t, 0, countSourceRuns(t, db, agentID), "a disabled agent must not start a run")
	require.NotNil(t, store.req, "the issue is still mirrored onto the board")
	require.Nil(t, store.req.Assignee, "a disabled agent must not assign the board item")
	require.Equal(t, GitHubIssueInitialStatus, *store.req.Status)
	// The provenance is not a claim: it names the trigger row the board re-reads
	// its invocation from, and it is what lets a human board move start the item
	// later (an unassigned issue with no provable trigger is treated as a backfill
	// and skipped). Nothing on GitHub is touched either way.
	require.Equal(t, trigger.ID.String(), store.req.Properties["source_trigger_id"])
	require.Equal(t, "coding-agent", store.req.Properties[agents.SourceDispatchedByProperty])
	ev, err := repo.FindSourceEventByDelivery(ctx, projectID, sourceID, "d-disabled")
	require.NoError(t, err)
	require.Equal(t, SourceEventSkipped, ev.State)
	require.NotNil(t, ev.Error)
	require.Contains(t, *ev.Error, "disabled agent")

	// Re-enabling the agent starts nothing on this redelivery: the item is
	// already on the board, so the delivery is not an entry. It is not stranded —
	// this branch is reachable only when the rule picks up the landing lane, so
	// the reconciler dispatches the item from `backlog` once the agent is enabled
	// again.
	_, err = db.DB.ExecContext(ctx, `UPDATE kb.agents SET enabled = true WHERE id = ?`, agentID)
	require.NoError(t, err)
	store.req = nil
	store.head = &graph.GraphObject{
		CanonicalID: uuid.New(), ProjectID: projectID, Version: 1,
		Status:   ptr(GitHubIssueInitialStatus),
		Assignee: nil,
		Properties: map[string]any{
			"repo": "owner/repo", "issue_number": 737,
			"source_id":                       sourceID.String(),
			"source_trigger_id":               trigger.ID.String(),
			agents.SourceDispatchedByProperty: "coding-agent",
		},
	}
	require.NoError(t, dispatcher.HandleWebhook(ctx, app.WebhookKey, "issues", "d-enabled", signWebhook(webhookSecret, body), body))
	require.Empty(t, writes, "a redelivery to a backlog item must not claim it on GitHub")
	require.Zero(t, mints, "a delivery that cannot start anything must not mint a token")
	require.Equal(t, 0, countSourceRuns(t, db, agentID), "a redelivery is not an entry and must not start a run")
	require.NotNil(t, store.req)
	require.Nil(t, store.req.Assignee, "the backlog item stays unassigned until the reconciler starts it")
	require.Equal(t, GitHubIssueInitialStatus, *store.req.Status, "a redelivery must not move the item out of Backlog")
	require.Equal(t, trigger.ID.String(), store.req.Properties["source_trigger_id"], "provenance survives a non-start delivery")
	ev, err = repo.FindSourceEventByDelivery(ctx, projectID, sourceID, "d-enabled")
	require.NoError(t, err)
	require.Equal(t, SourceEventSkipped, ev.State)
}
