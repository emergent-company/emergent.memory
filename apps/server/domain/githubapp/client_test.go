package githubapp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
)

func TestClientPullRequestAndReview(t *testing.T) {
	var seenAuth, seenReview string
	var reviewBody map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAuth = r.Header.Get("Authorization")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/owner/repo/pulls/7":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"number": 7, "title": "fix", "state": "open", "draft": false, "merged": false,
				"user": map[string]any{"login": "mkucharz", "type": "User"},
				"head": map[string]any{"sha": "head-sha", "ref": "fix/x"},
				"base": map[string]any{"ref": "dev"},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/repos/owner/repo/pulls/7/reviews":
			seenReview = r.URL.Path
			_ = json.NewDecoder(r.Body).Decode(&reviewBody)
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":1}`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/owner/repo/check-runs":
			_ = json.NewDecoder(r.Body).Decode(&reviewBody)
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":2}`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/owner/repo/issues/7/comments":
			_ = json.NewDecoder(r.Body).Decode(&reviewBody)
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":3}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	c := NewClient(server.URL, "ghs_test", server.Client())

	pr, err := c.GetPullRequest(context.Background(), "owner/repo", 7)
	if err != nil {
		t.Fatalf("GetPullRequest: %v", err)
	}
	if pr.HeadSHA != "head-sha" || pr.BaseRef != "dev" || pr.UserLogin != "mkucharz" || pr.Draft {
		t.Fatalf("pull request = %#v", pr)
	}
	if seenAuth != "Bearer ghs_test" {
		t.Fatalf("authorization = %q", seenAuth)
	}

	if err := c.CreateReview(context.Background(), "owner/repo", 7, "head-sha", "REQUEST_CHANGES", "no"); err != nil {
		t.Fatalf("CreateReview: %v", err)
	}
	if seenReview != "/repos/owner/repo/pulls/7/reviews" {
		t.Fatalf("review path = %q", seenReview)
	}
	if reviewBody["commit_id"] != "head-sha" || reviewBody["event"] != "REQUEST_CHANGES" {
		t.Fatalf("review body = %#v", reviewBody)
	}

	if err := c.CreateReviewedCheck(context.Background(), "owner/repo", "head-sha", "failure", "blocked", "details"); err != nil {
		t.Fatalf("CreateReviewedCheck: %v", err)
	}
	if reviewBody["head_sha"] != "head-sha" || reviewBody["conclusion"] != "failure" || reviewBody["name"] != "reviewed" {
		t.Fatalf("check body = %#v", reviewBody)
	}

	if err := c.CreateIssueComment(context.Background(), "owner/repo", 7, "Reviewed-SHA: head-sha"); err != nil {
		t.Fatalf("CreateIssueComment: %v", err)
	}
	if reviewBody["body"] != "Reviewed-SHA: head-sha" {
		t.Fatalf("comment body = %#v", reviewBody)
	}
}

func TestClientSurfacesAPIErrorWithoutToken(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = w.Write([]byte(`{"message":"commit_id is not part of the pull request"}`))
	}))
	defer server.Close()

	c := NewClient(server.URL, "ghs_secret", server.Client())
	err := c.CreateReview(context.Background(), "owner/repo", 7, "old-sha", "APPROVE", "ok")
	if err == nil {
		t.Fatal("expected an API error")
	}
	apiErr, ok := err.(*APIError)
	if !ok || apiErr.Status != http.StatusUnprocessableEntity {
		t.Fatalf("error = %#v", err)
	}
	if apiErr.Message == "" {
		t.Fatal("expected a message")
	}
}

func TestClientIssueClaimOperations(t *testing.T) {
	var calls []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.Method+" "+r.URL.Path)
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/owner/repo/issues/8":
			_, _ = w.Write([]byte(`{"number":8,"title":"fix","state":"open","labels":[{"name":"bug"}],"assignees":[{"login":"mkucharz"}]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/owner/repo/labels/manager: memory-coding":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"Not Found"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/owner/repo/labels":
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"name":"manager: memory-coding"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/owner/repo/issues/8/labels":
			_, _ = w.Write([]byte(`[{"name":"status: in-progress"}]`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/owner/repo/issues/8/assignees":
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{}`))
		case r.Method == http.MethodDelete && r.URL.Path == "/repos/owner/repo/issues/8/labels/status: in-progress":
			_, _ = w.Write([]byte(`[]`))
		case r.Method == http.MethodDelete && r.URL.Path == "/repos/owner/repo/issues/8/assignees":
			_, _ = w.Write([]byte(`{}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	c := NewClient(server.URL, "ghs_test", server.Client())
	issue, err := c.GetIssue(context.Background(), "owner/repo", 8)
	if err != nil {
		t.Fatalf("GetIssue: %v", err)
	}
	if len(issue.Labels) != 1 || issue.Labels[0].Name != "bug" {
		t.Fatalf("labels = %#v", issue.Labels)
	}
	if len(issue.Assignees) != 1 || issue.Assignees[0].Login != "mkucharz" {
		t.Fatalf("assignees = %#v", issue.Assignees)
	}
	if err := c.EnsureIssueLabel(context.Background(), "owner/repo", "manager: memory-coding", "5319e7", "Memory coding issue claim manager"); err != nil {
		t.Fatalf("EnsureIssueLabel: %v", err)
	}
	if _, err := c.AddIssueLabels(context.Background(), "owner/repo", 8, []string{"status: in-progress"}); err != nil {
		t.Fatalf("AddIssueLabels: %v", err)
	}
	if err := c.AddIssueAssignees(context.Background(), "owner/repo", 8, []string{"mkucharz"}); err != nil {
		t.Fatalf("AddIssueAssignees: %v", err)
	}
	if err := c.RemoveIssueLabel(context.Background(), "owner/repo", 8, "status: in-progress"); err != nil {
		t.Fatalf("RemoveIssueLabel: %v", err)
	}
	if err := c.RemoveIssueAssignees(context.Background(), "owner/repo", 8, []string{"mkucharz"}); err != nil {
		t.Fatalf("RemoveIssueAssignees: %v", err)
	}
	if len(calls) != 7 {
		t.Fatalf("calls = %#v", calls)
	}
}

func TestGetCommitAllowsLargeCommitPayload(t *testing.T) {
	patch := strings.Repeat("x", (1<<20)+4096)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"sha":    "head-sha",
			"commit": map[string]any{"message": "merge"},
			"files":  []map[string]any{{"filename": "big.go", "status": "modified", "additions": 1, "deletions": 0, "patch": patch}},
		})
	}))
	defer server.Close()

	diff, err := NewClient(server.URL, "ghs_test", server.Client()).GetCommit(context.Background(), "owner/repo", "head-sha")
	if err != nil {
		t.Fatalf("GetCommit large payload: %v", err)
	}
	if len(diff.Files) != 1 || diff.Files[0].Filename != "big.go" {
		t.Fatalf("diff = %#v", diff)
	}
}

// TestClientListPullRequestFilesPaginates pins that the pull-request diff read
// follows every page. A reviewed PR routinely has more than 100 changed files
// (the #1014 reproduction had 132); stopping after the first page would weaken
// the review evidence and truncate the diff the agent reads (#1022).
func TestClientListPullRequestFilesPaginates(t *testing.T) {
	pageCalls := []string{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/owner/repo/pulls/7/files" {
			http.NotFound(w, r)
			return
		}
		page := r.URL.Query().Get("page")
		pageCalls = append(pageCalls, page+"?per_page="+r.URL.Query().Get("per_page"))
		files := make([]map[string]any, 0)
		switch page {
		case "1":
			for i := 0; i < pullRequestFilesPerPage; i++ {
				files = append(files, map[string]any{"filename": "file-" + strconv.Itoa(i) + ".go"})
			}
		case "2":
			files = append(files, map[string]any{"filename": "last-a.go"}, map[string]any{"filename": "last-b.go"})
		default:
			t.Fatalf("unexpected page %q", page)
		}
		_ = json.NewEncoder(w).Encode(files)
	}))
	defer server.Close()

	c := NewClient(server.URL, "ghs_test", server.Client())
	files, err := c.ListPullRequestFiles(context.Background(), "owner/repo", 7)
	if err != nil {
		t.Fatalf("ListPullRequestFiles: %v", err)
	}
	if len(files) != pullRequestFilesPerPage+2 {
		t.Fatalf("files = %d, want %d", len(files), pullRequestFilesPerPage+2)
	}
	want := []string{"1?per_page=" + strconv.Itoa(pullRequestFilesPerPage), "2?per_page=" + strconv.Itoa(pullRequestFilesPerPage)}
	if strings.Join(pageCalls, ",") != strings.Join(want, ",") {
		t.Fatalf("pages = %v, want %v", pageCalls, want)
	}
}

func TestClientListCheckSuiteRuns(t *testing.T) {
	var seenPath, seenAuth string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenPath = r.URL.Path
		seenAuth = r.Header.Get("Authorization")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"total_count": 2,
			"check_runs": []map[string]any{
				{"name": "build", "status": "completed", "conclusion": "failure"},
				{"name": "test", "status": "completed", "conclusion": "success"},
			},
		})
	}))
	defer server.Close()

	c := NewClient(server.URL, "ghs_test", server.Client())
	runs, err := c.ListCheckSuiteRuns(context.Background(), "owner/repo", 9001)
	if err != nil {
		t.Fatalf("ListCheckSuiteRuns: %v", err)
	}
	if seenPath != "/repos/owner/repo/check-suites/9001/check-runs" {
		t.Fatalf("path = %q", seenPath)
	}
	if seenAuth != "Bearer ghs_test" {
		t.Fatalf("authorization = %q", seenAuth)
	}
	if len(runs) != 2 || runs[0].Name != "build" || runs[0].Conclusion != "failure" {
		t.Fatalf("runs = %#v", runs)
	}
}

// TestClientCompletesSupersededCheckRuns pins #1534: publishing a new check run
// for a head must complete any older run of the same name still in_progress,
// with the recorded superseded reason, and leave the new run alone.
func TestClientCompletesSupersededCheckRuns(t *testing.T) {
	var mu sync.Mutex
	statuses := map[int64]string{3: "in_progress", 4: "completed", 7: "in_progress"}
	patches := map[int64]map[string]any{}
	var listQuery url.Values

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/repos/owner/repo/check-runs":
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":7}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/owner/repo/commits/head-sha/check-runs":
			mu.Lock()
			listQuery = r.URL.Query()
			runs := make([]map[string]any, 0, len(statuses))
			for id, status := range statuses {
				runs = append(runs, map[string]any{"id": id, "name": "reviewed", "status": status})
			}
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"total_count": len(runs), "check_runs": runs})
		case r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, "/repos/owner/repo/check-runs/"):
			var id int64
			_, _ = fmt.Sscanf(r.URL.Path, "/repos/owner/repo/check-runs/%d", &id)
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			patches[id] = body
			statuses[id] = "completed"
			mu.Unlock()
			_, _ = w.Write([]byte(`{}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	c := NewClient(server.URL, "ghs_test", server.Client())
	if err := c.CreateCheck(context.Background(), "owner/repo", "head-sha", "reviewed", "in_progress", "", "reviewed: pending", "waiting"); err != nil {
		t.Fatalf("CreateCheck: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(patches) != 1 {
		t.Fatalf("patched runs = %#v, want only the stale run", patches)
	}
	stale, ok := patches[3]
	if !ok {
		t.Fatalf("patched runs = %#v, want stale run 3", patches)
	}
	if stale["status"] != "completed" || stale["conclusion"] != "neutral" {
		t.Fatalf("superseded body = %#v, want completed/neutral", stale)
	}
	out, _ := stale["output"].(map[string]any)
	if out["title"] != supersededCheckTitle || out["summary"] != supersededCheckSummary {
		t.Fatalf("superseded output = %#v, want the recorded reason", stale["output"])
	}
	if _, ok := patches[7]; ok {
		t.Fatal("the run just published must not be completed by its own sweep")
	}
	if _, ok := patches[4]; ok {
		t.Fatal("an already completed run must not be patched")
	}
	if listQuery.Get("check_name") != "reviewed" || listQuery.Get("status") != "in_progress" || listQuery.Get("filter") != "all" {
		t.Fatalf("list query = %q, want check_name=reviewed&status=in_progress&filter=all", listQuery.Encode())
	}
}
