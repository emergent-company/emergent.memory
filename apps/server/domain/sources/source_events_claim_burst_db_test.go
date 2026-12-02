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
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/agents"
	"github.com/emergent-company/emergent.memory/domain/githubapp"
	"github.com/emergent-company/emergent.memory/domain/graph"
	"github.com/emergent-company/emergent.memory/internal/config"
	"github.com/emergent-company/emergent.memory/internal/testdb"
	cryptoutil "github.com/emergent-company/emergent.memory/pkg/crypto"
)

// fakeGitHubIssue is a mutable stand-in for the GitHub issue API. GetIssue
// snapshots the live state and then sleeps, which widens the pre-claim window
// that the real delivery burst exploits: without serialization every sibling
// delivery reads the state as it was before any claim write landed (issue
// #1378).
type fakeGitHubIssue struct {
	mu sync.Mutex

	labels    []string
	assignees []string

	gets         int
	labelWrites  int
	assignWrites int
	comments     int

	slowGet time.Duration
}

type issueSnapshot struct {
	gets, labelWrites, assignWrites, comments int
}

func (f *fakeGitHubIssue) snapshot() issueSnapshot {
	f.mu.Lock()
	defer f.mu.Unlock()
	return issueSnapshot{gets: f.gets, labelWrites: f.labelWrites, assignWrites: f.assignWrites, comments: f.comments}
}

func appendUnique(dst []string, extra ...string) []string {
	for _, item := range extra {
		found := false
		for _, have := range dst {
			if strings.EqualFold(have, item) {
				found = true
				break
			}
		}
		if !found {
			dst = append(dst, item)
		}
	}
	return dst
}

func (f *fakeGitHubIssue) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/app/installations/42/access_tokens":
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"token":"ghs_test","expires_at":"2099-01-01T00:00:00Z"}`))
	case r.Method == http.MethodGet && r.URL.Path == "/repos/owner/repo/issues/737":
		// Snapshot before the delay: every concurrent reader must observe the
		// state as of its own request, exactly like the real API.
		f.mu.Lock()
		f.gets++
		labels := append([]string(nil), f.labels...)
		assignees := append([]string(nil), f.assignees...)
		f.mu.Unlock()
		if f.slowGet > 0 {
			time.Sleep(f.slowGet)
		}
		type named struct {
			Name string `json:"name"`
		}
		type user struct {
			Login string `json:"login"`
		}
		out := struct {
			Number    int     `json:"number"`
			Title     string  `json:"title"`
			State     string  `json:"state"`
			Labels    []named `json:"labels"`
			Assignees []user  `json:"assignees"`
		}{Number: 737, Title: "fix it", State: "open"}
		for _, name := range labels {
			out.Labels = append(out.Labels, named{Name: name})
		}
		for _, login := range assignees {
			out.Assignees = append(out.Assignees, user{Login: login})
		}
		_ = json.NewEncoder(w).Encode(out)
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/repos/owner/repo/labels/"):
		_, _ = w.Write([]byte(`{}`))
	case r.Method == http.MethodPost && r.URL.Path == "/repos/owner/repo/labels":
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{}`))
	case r.Method == http.MethodPost && r.URL.Path == "/repos/owner/repo/issues/737/labels":
		var req struct {
			Labels []string `json:"labels"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		f.mu.Lock()
		f.labelWrites++
		f.labels = appendUnique(f.labels, req.Labels...)
		applied := append([]string(nil), f.labels...)
		f.mu.Unlock()
		out := make([]map[string]string, 0, len(applied))
		for _, name := range applied {
			out = append(out, map[string]string{"name": name})
		}
		_ = json.NewEncoder(w).Encode(out)
	case r.Method == http.MethodPost && r.URL.Path == "/repos/owner/repo/issues/737/assignees":
		var req struct {
			Assignees []string `json:"assignees"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		f.mu.Lock()
		f.assignWrites++
		f.assignees = appendUnique(f.assignees, req.Assignees...)
		f.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{}`))
	case r.Method == http.MethodPost && r.URL.Path == "/repos/owner/repo/issues/737/comments":
		f.mu.Lock()
		f.comments++
		f.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":1}`))
	default:
		http.NotFound(w, r)
	}
}

// raceWorkStore mirrors the graph upsert's no-op contract: an upsert whose
// status, assignee and properties match the current head mints no version and
// emits no event, so the board dispatches one run per real change.
type raceWorkStore struct {
	mu sync.Mutex

	head    *graph.GraphObject
	created int
	changed int
}

func sameStringPtr(a, b *string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func (f *raceWorkStore) CreateOrUpdateByExternalRef(_ context.Context, _ uuid.UUID, req *graph.CreateGraphObjectRequest, _ *uuid.UUID, _ graph.ExternalRefIdentity) (*graph.GraphObjectResponse, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.head != nil &&
		sameStringPtr(f.head.Status, req.Status) &&
		sameStringPtr(f.head.Assignee, req.Assignee) &&
		reflect.DeepEqual(f.head.Properties, req.Properties) {
		return &graph.GraphObjectResponse{CanonicalID: f.head.CanonicalID}, false, nil
	}
	created := f.head == nil
	f.changed++
	if created {
		f.created++
	}
	next := &graph.GraphObject{
		CanonicalID: uuid.New(), Type: req.Type, Status: req.Status,
		Assignee: req.Assignee, Properties: req.Properties, Version: 1,
	}
	if f.head != nil {
		next.CanonicalID = f.head.CanonicalID
		next.Version = f.head.Version + 1
	}
	f.head = next
	return &graph.GraphObjectResponse{CanonicalID: next.CanonicalID}, created, nil
}

func (f *raceWorkStore) FindHeadObjectByExternalRef(context.Context, string, string, graph.ExternalRefIdentity) (*graph.GraphObject, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.head == nil {
		return nil, nil
	}
	cp := *f.head
	return &cp, nil
}

func (f *raceWorkStore) headCopy() *graph.GraphObject {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.head == nil {
		return nil
	}
	cp := *f.head
	return &cp
}

// TestIssueClaimBurstIsSerialized is the acceptance test for issue #1378: four
// deliveries for one issue are processed concurrently, and the per-subject lock
// must make them behave as one claim.
//
// It deliberately configures the *opt-in* auto-start rule (pickup lane
// `backlog`, the lane a delivery lands in), because the claim write only happens
// when ingest starts work. The shipped `coding` rule picks up `ready` and leaves
// ingest idle; that path is pinned by TestSourceEventDispatcherIssueLandsInBacklog.
func TestIssueClaimBurstIsSerialized(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	ctx := context.Background()
	db := testutilDB(t, ctx, "issue_claim_burst")
	defer db.Close()
	repo := NewRepository(db.DB, slog.New(slog.NewTextHandler(io.Discard, nil)))
	agentsRepo := agents.NewRepository(db.DB)

	orgID, projectID, agentID, sourceID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	_, err := db.DB.ExecContext(ctx, `INSERT INTO kb.orgs (id, name) VALUES (?, ?)`, orgID, "burst-org")
	require.NoError(t, err)
	_, err = db.DB.ExecContext(ctx, `INSERT INTO kb.projects (id, organization_id, name) VALUES (?, ?, ?)`, projectID, orgID, "burst-project")
	require.NoError(t, err)
	_, err = db.DB.ExecContext(ctx, `INSERT INTO kb.agents (id, name, strategy_type, cron_schedule, project_id) VALUES (?, ?, 'definition', '', ?)`, agentID, "coding-agent", projectID)
	require.NoError(t, err)
	// The claim burst only exists when ingest starts work, which needs a rule
	// that picks up the lane the issue lands in.
	insertIssueWorkRule(t, ctx, db, projectID, agentID, GitHubIssueInitialStatus)

	keyHex, err := cryptoutil.GenerateKey()
	require.NoError(t, err)
	keyBytes, err := hex.DecodeString(keyHex)
	require.NoError(t, err)
	const webhookSecret = "whsec-burst"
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

	live := &fakeGitHubIssue{slowGet: 150 * time.Millisecond}
	fake := httptest.NewServer(live)
	defer fake.Close()

	dispatcher := NewSourceEventDispatcher(repo, agentsRepo, &config.Config{
		LLMProvider:  config.LLMProviderConfig{EncryptionKey: keyHex},
		GitHubSource: config.GitHubSourceConfig{APIBaseURL: fake.URL},
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	dispatcher.minter = githubapp.NewTokenMinter(fake.URL, fake.Client())
	dispatcher.newClient = func(_, token string) *githubapp.Client {
		return githubapp.NewClient(fake.URL, token, fake.Client())
	}
	store := &raceWorkStore{}
	dispatcher.workObjects = store

	payload := func(action string) []byte {
		return []byte(fmt.Sprintf(`{"action":%q,"installation":{"id":42},"repository":{"full_name":"owner/repo"},"issue":{"number":737,"title":"fix it","body":"details","state":"open","html_url":"https://github.com/owner/repo/issues/737","labels":[{"name":"bug"}],"user":{"login":"mkucharz","type":"User"}}}`, action))
	}
	deliver := func(action, delivery string) error {
		body := payload(action)
		return dispatcher.HandleWebhook(ctx, app.WebhookKey, "issues", delivery, signWebhook(webhookSecret, body), body)
	}

	// Four deliveries for the same issue, released together. Each is a distinct
	// delivery (so the insert dedupe does not swallow any) and each is an
	// `opened`: exactly one may claim and post a receipt, and the siblings see an
	// item that is already on the board and does not start again.
	const burst = 4
	var wg sync.WaitGroup
	start := make(chan struct{})
	errs := make(chan error, burst)
	for i := 0; i < burst; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			errs <- deliver("opened", fmt.Sprintf("burst-%d", i))
		}(i)
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}

	snap := live.snapshot()
	require.Equal(t, 1, snap.comments, "one claim must produce exactly one receipt comment")
	require.Equal(t, 1, snap.labelWrites, "only the winning delivery may write the claim labels")
	require.Equal(t, 1, snap.assignWrites, "only the winning delivery may assign the issue")

	require.Equal(t, 1, store.created, "one issue must create exactly one board item")
	require.LessOrEqual(t, store.changed, burst, "each delivery may write at most one board version")
	head := store.headCopy()
	require.NotNil(t, head)
	require.Equal(t, GitHubIssueInitialStatus, *head.Status)
	require.Equal(t, "coding-agent", *head.Assignee)
	require.Equal(t, trigger.ID.String(), head.Properties["source_trigger_id"],
		"the version that starts the run must carry the source trigger, never the definition fallback")
	// The board mirror of the labels is the last payload's list, not the claimed
	// one: a sibling that does not start the item never reads GitHub, so its
	// payload (which predates the claim) is the mirror it writes. The claim labels
	// themselves are on the issue — `snap.labelWrites == 1` above — and the next
	// real delivery (GitHub's own `labeled` events) carries them.
	labels, ok := head.Properties["labels"].([]any)
	require.True(t, ok)
	require.Contains(t, labels, "bug")

	dispatched := 0
	for i := 0; i < burst; i++ {
		ev, err := repo.FindSourceEventByDelivery(ctx, projectID, sourceID, fmt.Sprintf("burst-%d", i))
		require.NoError(t, err)
		if ev.State == SourceEventDispatched {
			dispatched++
		} else {
			// A sibling that lost the race sees the item already on the board,
			// in a lane already picked up, and must report that it started
			// nothing rather than a second dispatch.
			require.Equal(t, SourceEventSkipped, ev.State)
		}
	}
	require.Equal(t, 1, dispatched, "exactly one delivery of the burst may report a dispatch")

	// A labelled/status_changed delivery on the now-claimed item must neither
	// comment, re-claim, nor start another run. It does rewrite the mirrored
	// labels from its own payload — a non-start delivery reads no live state —
	// but a mirror is not a claim: nothing is written to the issue, and the
	// dispatch provenance stays put.
	before := live.snapshot()
	require.NoError(t, deliver("labeled", "after-claim-labeled"))
	after := live.snapshot()
	require.Equal(t, before.comments, after.comments)
	require.Equal(t, before.labelWrites, after.labelWrites)
	require.Equal(t, before.assignWrites, after.assignWrites)
	head = store.headCopy()
	require.Equal(t, trigger.ID.String(), head.Properties["source_trigger_id"],
		"a later non-start delivery must preserve the dispatch provenance")
	require.Equal(t, "coding-agent", *head.Assignee)
	ev, err := repo.FindSourceEventByDelivery(ctx, projectID, sourceID, "after-claim-labeled")
	require.NoError(t, err)
	require.Equal(t, SourceEventSkipped, ev.State, "a label change must not start a second run")
}
