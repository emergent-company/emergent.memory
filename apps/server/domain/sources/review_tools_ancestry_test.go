package sources

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/githubapp"
	"github.com/emergent-company/emergent.memory/domain/mcp"
)

// ancestryGateRecorder is the review aggregator reduced to the two terminal
// transitions a zero-diff head can take. It lets the ancestry-only decision be
// pinned without a database, like fakeReviewGate does for the verdict branches
// (#1406).
type ancestryGateRecorder struct {
	ancestry         []string
	ancestryEvidence []ReviewAncestryEvidence
	unapprovable     []string
}

func (f *ancestryGateRecorder) RecordVerdict(context.Context, uuid.UUID, string, string, string, string, string, string, string) (*ReviewGate, error) {
	return nil, ErrReviewGateNotFound
}

func (f *ancestryGateRecorder) MarkUnapprovable(_ context.Context, _ uuid.UUID, _, _, _, reason string) (*ReviewGate, error) {
	f.unapprovable = append(f.unapprovable, reason)
	return &ReviewGate{Status: ReviewGateUnapprovable, StatusReason: reason}, nil
}

func (f *ancestryGateRecorder) MarkAncestryOnly(_ context.Context, _ uuid.UUID, _, _, _ string, evidence ReviewAncestryEvidence, reason string) (*ReviewGate, error) {
	f.ancestry = append(f.ancestry, reason)
	f.ancestryEvidence = append(f.ancestryEvidence, evidence)
	return &ReviewGate{
		Status: ReviewGateAncestryOnly, StatusReason: reason,
		AncestryBaseSHA: evidence.BaseSHA, AncestryHeadTreeSHA: evidence.HeadTreeSHA,
	}, nil
}

// ancestryCommit describes the tree and parents of one commit in the fake API.
type ancestryCommit struct {
	tree    string
	parents []string
}

// newAncestryAPI serves one zero-file pull request and the commit ancestry the
// handler reads to decide whether the head is an ancestry-only merge-back.
func newAncestryAPI(t *testing.T, head, baseSHA string, commits map[string]ancestryCommit, checkBody *map[string]any) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/repos/owner/repo/pulls/7":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"number": 7, "title": "merge main back into dev", "state": "open",
				"head": map[string]any{"sha": head, "ref": "merge-back"},
				"base": map[string]any{"ref": "dev", "sha": baseSHA},
			})
		case r.URL.Path == "/repos/owner/repo/pulls/7/files":
			_ = json.NewEncoder(w).Encode([]map[string]any{})
		case strings.HasPrefix(r.URL.Path, "/repos/owner/repo/commits/"):
			sha := strings.TrimPrefix(r.URL.Path, "/repos/owner/repo/commits/")
			commit, ok := commits[sha]
			if !ok {
				http.NotFound(w, r)
				return
			}
			parents := make([]map[string]any, 0, len(commit.parents))
			for _, parent := range commit.parents {
				parents = append(parents, map[string]any{"sha": parent})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"sha":     sha,
				"commit":  map[string]any{"tree": map[string]any{"sha": commit.tree}},
				"parents": parents,
			})
		case r.URL.Path == "/repos/owner/repo/check-runs":
			if checkBody != nil {
				_ = json.NewDecoder(r.Body).Decode(checkBody)
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":1}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestPRDiffAncestryOnlyMergeBackApprovesHead pins option 2 of #1910: a head
// with no changed files whose only content is the ancestry edge (a merge-back
// whose tree is byte-identical to the base tip) is approved with the reason
// recorded instead of being marked unapprovable. That is exactly the documented
// repair for a squashed promotion, which could not otherwise land as a PR.
func TestPRDiffAncestryOnlyMergeBackApprovesHead(t *testing.T) {
	head := strings.Repeat("a", 40)
	base := strings.Repeat("b", 40)
	upstream := strings.Repeat("c", 40)

	var checkBody map[string]any
	srv := newAncestryAPI(t, head, base, map[string]ancestryCommit{
		head:     {tree: "tree-dev", parents: []string{base, upstream}},
		base:     {tree: "tree-dev"},
		upstream: {tree: "tree-dev"},
	}, &checkBody)

	gate := &ancestryGateRecorder{}
	h := &ReviewToolHandler{reviewGates: gate}
	client := githubapp.NewClient(srv.URL, "ghs_test", srv.Client())

	res, err := h.executePullRequestDiff(context.Background(), client, uuid.New().String(), "owner/repo", nil,
		7, head, nil, false, 0, contentRange{})
	require.NoError(t, err, "an ancestry-only merge-back is not a review failure")
	require.NotNil(t, res)
	require.Contains(t, res.Content[0].Text, "ancestry-only merge-back")
	require.Contains(t, res.Content[0].Text, "published as approved")
	require.Equal(t, true, res.StructuredContent["ancestryOnly"])
	require.Equal(t, ReviewGateAncestryOnly, res.StructuredContent["reviewed"])

	require.Len(t, gate.ancestry, 1, "the gate must record the ancestry-only approval")
	require.Empty(t, gate.unapprovable)
	require.Contains(t, gate.ancestry[0], "byte-identical to the base tip's tree")
	require.Len(t, gate.ancestryEvidence, 1, "the approval must carry the verified evidence")
	require.Equal(t, base, gate.ancestryEvidence[0].BaseSHA,
		"the approval is bound to the base tip it was verified against")
	require.Equal(t, "tree-dev", gate.ancestryEvidence[0].HeadTreeSHA)

	output := checkBody["output"].(map[string]any)
	require.Equal(t, "success", checkBody["conclusion"], "the required reviewed check is green")
	require.Equal(t, "reviewed: approved", output["title"])
	require.Contains(t, output["summary"], "ancestry-only merge-back",
		"the green check records why there was nothing to review")
}

// TestPRDiffZeroFileHeadStillUnapprovable pins the fail-closed half: a head with
// no changed files that is not the ancestry-only repair keeps the terminal
// unapprovable state. A non-merge commit, a different first parent, a different
// tree, or a missing base sha must never be approved.
func TestPRDiffZeroFileHeadStillUnapprovable(t *testing.T) {
	head := strings.Repeat("a", 40)
	base := strings.Repeat("b", 40)
	other := strings.Repeat("c", 40)

	cases := []struct {
		name    string
		baseSHA string
		commits map[string]ancestryCommit
	}{
		{
			name:    "single-parent commit",
			baseSHA: base,
			commits: map[string]ancestryCommit{head: {tree: "tree-dev", parents: []string{base}}, base: {tree: "tree-dev"}},
		},
		{
			name:    "first parent is not the base tip",
			baseSHA: base,
			commits: map[string]ancestryCommit{head: {tree: "tree-dev", parents: []string{other, base}}, base: {tree: "tree-dev"}, other: {tree: "tree-dev"}},
		},
		{
			name:    "head tree differs from the base tree",
			baseSHA: base,
			commits: map[string]ancestryCommit{head: {tree: "tree-head", parents: []string{base, other}}, base: {tree: "tree-dev"}},
		},
		{
			name:    "base sha is missing",
			baseSHA: "",
			commits: map[string]ancestryCommit{head: {tree: "tree-dev", parents: []string{base, other}}, base: {tree: "tree-dev"}},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var checkBody map[string]any
			srv := newAncestryAPI(t, head, tc.baseSHA, tc.commits, &checkBody)
			gate := &ancestryGateRecorder{}
			h := &ReviewToolHandler{reviewGates: gate}
			client := githubapp.NewClient(srv.URL, "ghs_test", srv.Client())

			_, err := h.executePullRequestDiff(context.Background(), client, uuid.New().String(), "owner/repo", nil,
				7, head, nil, false, 0, contentRange{})
			require.Error(t, err)
			require.Contains(t, err.Error(), "no changed files")
			require.Empty(t, gate.ancestry, "this head is not an ancestry-only merge-back")
			require.Len(t, gate.unapprovable, 1)

			output := checkBody["output"].(map[string]any)
			require.Equal(t, "failure", checkBody["conclusion"])
			require.Equal(t, "reviewed: unapprovable", output["title"])
		})
	}
}

// TestReviewSubmitAncestryOnlyDoesNotPostVerdict pins the submit half: a run
// that tries to record a verdict for an ancestry-only head is refused (there is
// nothing to review) but the head still ends approved, so the required check is
// not stranded by the refusal.
func TestReviewSubmitAncestryOnlyDoesNotPostVerdict(t *testing.T) {
	head := strings.Repeat("a", 40)
	base := strings.Repeat("b", 40)
	upstream := strings.Repeat("c", 40)

	var checkBody map[string]any
	srv := newAncestryAPI(t, head, base, map[string]ancestryCommit{
		head:     {tree: "tree-dev", parents: []string{base, upstream}},
		base:     {tree: "tree-dev"},
		upstream: {tree: "tree-dev"},
	}, &checkBody)

	gate := &ancestryGateRecorder{}
	h := &ReviewToolHandler{reviewGates: gate}
	client := githubapp.NewClient(srv.URL, "ghs_test", srv.Client())
	ctx := mcp.ContextWithNewToolResultCache(context.Background())

	_, err := h.executeReviewSubmit(ctx, client, uuid.New().String(), "owner/repo", &resolvedReviewSource{}, map[string]any{
		"repo": "owner/repo", "number": float64(7), "head_sha": head,
		"verdict": "MERGE", "summary": "nothing to review",
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "ancestry-only merge-back")
	require.Contains(t, err.Error(), "reviewed check is approved")
	require.Len(t, gate.ancestry, 1)

	output := checkBody["output"].(map[string]any)
	require.Equal(t, "success", checkBody["conclusion"])
	require.Equal(t, "reviewed: approved", output["title"])
}

// TestPublishReviewGateAncestryOnlyIsGreen pins the check payload every path
// shares: an ancestry-only gate publishes a green reviewed check whose summary
// is the recorded reason, never the generic all-reviewers-approved text.
func TestPublishReviewGateAncestryOnlyIsGreen(t *testing.T) {
	head := strings.Repeat("a", 40)
	var checkBody map[string]any
	srv := newAncestryAPI(t, head, "", nil, &checkBody)
	h := &ReviewToolHandler{}
	client := githubapp.NewClient(srv.URL, "ghs_test", srv.Client())

	reason := "ancestry-only merge-back: tree byte-identical to the base tip"
	require.NoError(t, h.publishReviewGate(context.Background(), client, "owner/repo", head,
		&ReviewGate{Status: ReviewGateAncestryOnly, StatusReason: reason}, reason))

	output := checkBody["output"].(map[string]any)
	require.Equal(t, "success", checkBody["conclusion"])
	require.Equal(t, "reviewed: approved", output["title"])
	require.Equal(t, reason, output["summary"])
}
