package githubapp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	defaultAPIBase = "https://api.github.com"
	// A commit payload for a merge commit can exceed 1 MiB once the PR has
	// merged the current base and the commit carries hundreds of files. The
	// review diff tool decodes the full JSON before truncating the rendered
	// patch, so the response buffer must be larger than the raw body.
	maxAPIResponse    = 8 << 20
	githubAPIVersion  = "2022-11-28"
	checkNameReviewed = "reviewed"

	// pullRequestFilesPerPage and maxPullRequestFilesPages bound the paginated
	// pull-request files read. GitHub caps a pull request at 3000 files, which
	// is exactly 30 pages at 100 per page, so the loop covers every file the
	// API will report without an unbounded request chain.
	pullRequestFilesPerPage  = 100
	maxPullRequestFilesPages = 30

	// checkRunsPerPage and maxSupersedeSweeps bound the stale-check sweep. Each
	// sweep re-reads the first page because completing a run removes it from the
	// in_progress filter; the cap is a safety net, not a page count.
	checkRunsPerPage   = 100
	maxSupersedeSweeps = 10

	// supersededCheckTitle and supersededCheckSummary are the recorded reason a
	// superseded check run is completed with, so the PR UI says why it will
	// never carry a verdict instead of leaving a bare "neutral".
	supersededCheckTitle   = "reviewed: superseded"
	supersededCheckSummary = "Superseded by a newer delivery for this head; this run recorded no verdict."
)

// PullRequestState is the live PR state read just before reviewing or posting.
type PullRequestState struct {
	Number    int      `json:"number"`
	Title     string   `json:"title"`
	State     string   `json:"state"`
	Draft     bool     `json:"draft"`
	Merged    bool     `json:"merged"`
	Labels    []string `json:"-"`
	UserLogin string   `json:"-"`
	UserType  string   `json:"-"`
	HeadSHA   string   `json:"-"`
	HeadRef   string   `json:"-"`
	BaseRef   string   `json:"-"`
	// BaseSHA is the live tip of the base branch. It identifies the commit an
	// ancestry-only merge-back is compared against: such a head adds no content
	// to the base, so its tree must be byte-identical to this commit's tree.
	BaseSHA string `json:"-"`
	// ChangedFiles sizes a review lane's step budget (#1078): a review that
	// reads every changed file needs steps roughly proportional to the number
	// of files, so dispatch raises the definition's base budget by this count.
	ChangedFiles int `json:"-"`
}

// APIError is a GitHub REST error carrying the API message only (never a token
// or a raw body that could contain one).
type APIError struct {
	Status  int
	Message string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("githubapp: github api status %d: %s", e.Status, e.Message)
}

// Client is a minimal GitHub REST client scoped to one installation token.
type Client struct {
	baseURL string
	token   string
	http    *http.Client
}

// NewClient builds a client for token. Empty baseURL means github.com.
func NewClient(baseURL, token string, httpClient *http.Client) *Client {
	if strings.TrimSpace(baseURL) == "" {
		baseURL = defaultAPIBase
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 20 * time.Second}
	}
	return &Client{baseURL: strings.TrimRight(baseURL, "/"), token: token, http: httpClient}
}

func (c *Client) do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return fmt.Errorf("githubapp: marshal request: %w", err)
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, body)
	if err != nil {
		return fmt.Errorf("githubapp: build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", githubAPIVersion)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("githubapp: github request: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxAPIResponse))
	if err != nil {
		return fmt.Errorf("githubapp: read response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		var apiErr struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(raw, &apiErr)
		return &APIError{Status: resp.StatusCode, Message: truncate([]byte(apiErr.Message), 300)}
	}
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			return fmt.Errorf("githubapp: decode response: %w", err)
		}
	}
	return nil
}

// IssueState is the issue subset used by the coding workflow and backfill.
type IssueState struct {
	Number    int    `json:"number"`
	Title     string `json:"title"`
	Body      string `json:"body"`
	State     string `json:"state"`
	HTMLURL   string `json:"html_url"`
	UpdatedAt string `json:"updated_at"`
	Labels    []struct {
		Name string `json:"name"`
	} `json:"labels"`
	Assignees []struct {
		Login string `json:"login"`
	} `json:"assignees"`
	User struct {
		Login string `json:"login"`
		Type  string `json:"type"`
	} `json:"user"`
	PullRequest *struct{} `json:"pull_request,omitempty"`
}

// ListOpenIssues reads one page of open issues. GitHub's issues endpoint also
// returns pull requests; callers must skip entries with PullRequest set.
func (c *Client) ListOpenIssues(ctx context.Context, repo string, page int) ([]IssueState, error) {
	if page < 1 {
		page = 1
	}
	q := url.Values{}
	q.Set("state", "open")
	q.Set("per_page", "30")
	q.Set("page", fmt.Sprintf("%d", page))
	var out []IssueState
	if err := c.do(ctx, http.MethodGet, fmt.Sprintf("/repos/%s/issues?%s", repo, q.Encode()), nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// GetIssue reads one issue's live state.
func (c *Client) GetIssue(ctx context.Context, repo string, number int) (*IssueState, error) {
	var out IssueState
	if err := c.do(ctx, http.MethodGet, fmt.Sprintf("/repos/%s/issues/%d", repo, number), nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// EnsureIssueLabel creates a repository label when it does not exist. GitHub
// silently ignores unknown labels on an issue write, so claim labels must be
// created explicitly first.
func (c *Client) EnsureIssueLabel(ctx context.Context, repo, name, color, description string) error {
	labelPath := fmt.Sprintf("/repos/%s/labels/%s", repo, url.PathEscape(name))
	err := c.do(ctx, http.MethodGet, labelPath, nil, nil)
	if err == nil {
		return nil
	}
	apiErr, ok := err.(*APIError)
	if !ok || apiErr.Status != http.StatusNotFound {
		return err
	}
	createErr := c.do(ctx, http.MethodPost, fmt.Sprintf("/repos/%s/labels", repo), map[string]any{
		"name": name, "color": color, "description": description,
	}, nil)
	if createErr == nil {
		return nil
	}
	if createAPIErr, ok := createErr.(*APIError); ok && createAPIErr.Status == http.StatusUnprocessableEntity {
		// Another writer won the create race; only treat it as success when the
		// label is now readable.
		if getErr := c.do(ctx, http.MethodGet, labelPath, nil, nil); getErr == nil {
			return nil
		}
	}
	return createErr
}

// AddIssueLabels adds labels to an issue and returns the label names GitHub
// reports on the issue after the write. The response is authoritative: a label
// that does not exist is not added, so callers can detect a partial write.
func (c *Client) AddIssueLabels(ctx context.Context, repo string, number int, labels []string) ([]string, error) {
	var out []struct {
		Name string `json:"name"`
	}
	if err := c.do(ctx, http.MethodPost, fmt.Sprintf("/repos/%s/issues/%d/labels", repo, number), map[string]any{
		"labels": labels,
	}, &out); err != nil {
		return nil, err
	}
	names := make([]string, 0, len(out))
	for _, label := range out {
		if name := strings.TrimSpace(label.Name); name != "" {
			names = append(names, name)
		}
	}
	return names, nil
}

// RemoveIssueLabel removes one label from an issue. A missing label is a
// successful no-op on GitHub.
func (c *Client) RemoveIssueLabel(ctx context.Context, repo string, number int, label string) error {
	return c.do(ctx, http.MethodDelete, fmt.Sprintf("/repos/%s/issues/%d/labels/%s", repo, number, url.PathEscape(label)), nil, nil)
}

// AddIssueAssignees assigns users to an issue.
func (c *Client) AddIssueAssignees(ctx context.Context, repo string, number int, assignees []string) error {
	return c.do(ctx, http.MethodPost, fmt.Sprintf("/repos/%s/issues/%d/assignees", repo, number), map[string]any{
		"assignees": assignees,
	}, nil)
}

// RemoveIssueAssignees unassigns users from an issue.
func (c *Client) RemoveIssueAssignees(ctx context.Context, repo string, number int, assignees []string) error {
	return c.do(ctx, http.MethodDelete, fmt.Sprintf("/repos/%s/issues/%d/assignees", repo, number), map[string]any{
		"assignees": assignees,
	}, nil)
}

// GetPullRequest reads the live PR state.
func (c *Client) GetPullRequest(ctx context.Context, repo string, number int) (*PullRequestState, error) {
	var raw struct {
		Number int    `json:"number"`
		Title  string `json:"title"`
		State  string `json:"state"`
		Draft  bool   `json:"draft"`
		Merged bool   `json:"merged"`
		Labels []struct {
			Name string `json:"name"`
		} `json:"labels"`
		User struct {
			Login string `json:"login"`
			Type  string `json:"type"`
		} `json:"user"`
		Head struct {
			SHA string `json:"sha"`
			Ref string `json:"ref"`
		} `json:"head"`
		Base struct {
			SHA string `json:"sha"`
			Ref string `json:"ref"`
		} `json:"base"`
		ChangedFiles int `json:"changed_files"`
	}
	if err := c.do(ctx, http.MethodGet, fmt.Sprintf("/repos/%s/pulls/%d", repo, number), nil, &raw); err != nil {
		return nil, err
	}
	labels := make([]string, 0, len(raw.Labels))
	for _, label := range raw.Labels {
		if name := strings.TrimSpace(label.Name); name != "" {
			labels = append(labels, name)
		}
	}
	return &PullRequestState{
		Number:       raw.Number,
		Title:        raw.Title,
		State:        raw.State,
		Draft:        raw.Draft,
		Merged:       raw.Merged,
		Labels:       labels,
		UserLogin:    raw.User.Login,
		UserType:     raw.User.Type,
		HeadSHA:      raw.Head.SHA,
		HeadRef:      raw.Head.Ref,
		BaseRef:      raw.Base.Ref,
		BaseSHA:      raw.Base.SHA,
		ChangedFiles: raw.ChangedFiles,
	}, nil
}

// CommitFile is one changed file in a commit or pull request diff.
type CommitFile struct {
	Filename  string `json:"filename"`
	Status    string `json:"status"`
	Additions int    `json:"additions"`
	Deletions int    `json:"deletions"`
	Patch     string `json:"patch"`
}

// CommitDiff is the diff and metadata for one commit SHA.
type CommitDiff struct {
	SHA     string       `json:"sha"`
	Message string       `json:"-"`
	Files   []CommitFile `json:"files"`
}

// GetCommit reads the diff for a specific commit. Reviewing a commit (not the
// moving PR head) keeps the diff aligned with the reviewed SHA. The SHA is
// validated at the tool boundary and path-escaped here so a crafted value cannot
// retarget the request (e.g. at a branch name).
//
// The commit endpoint reports the commit's difference from its first parent.
// For a merge commit whose tree matches its first parent (a merge of the base
// branch into a feature branch) that diff is empty even though the pull request
// changes many files (#1022). Use ListPullRequestFiles when the reviewed object
// is the pull request, not the single commit.
func (c *Client) GetCommit(ctx context.Context, repo, sha string) (*CommitDiff, error) {
	var raw struct {
		SHA    string `json:"sha"`
		Commit struct {
			Message string `json:"message"`
		} `json:"commit"`
		Files []CommitFile `json:"files"`
	}
	if err := c.do(ctx, http.MethodGet, fmt.Sprintf("/repos/%s/commits/%s", repo, url.PathEscape(sha)), nil, &raw); err != nil {
		return nil, err
	}
	return &CommitDiff{SHA: raw.SHA, Message: raw.Commit.Message, Files: raw.Files}, nil
}

// CommitAncestry is a commit's identity: its tree and its parents.
//
// A pull request whose head only adds an ancestry edge reports no changed
// files, so the commit diff says nothing about what merging it would do. The
// tree comparison is what makes such a head safe to approve: the head's tree is
// byte-identical to the base tip's tree, so the merge adds no content.
type CommitAncestry struct {
	SHA     string
	TreeSHA string
	Parents []string
}

// GetCommitAncestry reads a commit's tree and parents. It is separate from
// GetCommit because it answers "what does this commit add to history", not
// "what does its first-parent diff contain".
func (c *Client) GetCommitAncestry(ctx context.Context, repo, sha string) (*CommitAncestry, error) {
	var raw struct {
		SHA    string `json:"sha"`
		Commit struct {
			Tree struct {
				SHA string `json:"sha"`
			} `json:"tree"`
		} `json:"commit"`
		Parents []struct {
			SHA string `json:"sha"`
		} `json:"parents"`
	}
	if err := c.do(ctx, http.MethodGet, fmt.Sprintf("/repos/%s/commits/%s", repo, url.PathEscape(sha)), nil, &raw); err != nil {
		return nil, err
	}
	parents := make([]string, 0, len(raw.Parents))
	for _, parent := range raw.Parents {
		if parent.SHA != "" {
			parents = append(parents, parent.SHA)
		}
	}
	return &CommitAncestry{SHA: raw.SHA, TreeSHA: raw.Commit.Tree.SHA, Parents: parents}, nil
}

// ListPullRequestFiles reads every changed file of a pull request across all
// result pages. This is the diff of the reviewed object (repo#number at its
// current head) rather than one commit's first-parent diff, so a merge commit
// that does not change its first parent's tree cannot hide the PR's changes
// (#1022).
//
// The caller must bind the result to the reviewed head: files are read for the
// pull request's live head, so read GetPullRequest and compare HeadSHA before
// treating them as evidence for a specific SHA.
func (c *Client) ListPullRequestFiles(ctx context.Context, repo string, number int) ([]CommitFile, error) {
	files := make([]CommitFile, 0)
	for page := 1; page <= maxPullRequestFilesPages; page++ {
		q := url.Values{}
		q.Set("per_page", strconv.Itoa(pullRequestFilesPerPage))
		q.Set("page", strconv.Itoa(page))
		var pageFiles []CommitFile
		if err := c.do(ctx, http.MethodGet,
			fmt.Sprintf("/repos/%s/pulls/%d/files?%s", repo, number, q.Encode()), nil, &pageFiles); err != nil {
			return nil, err
		}
		files = append(files, pageFiles...)
		if len(pageFiles) < pullRequestFilesPerPage {
			break
		}
	}
	return files, nil
}

// maxRawFileBytes bounds one file read through the contents API. A reviewer
// reads a file's whole body; a body above this bound cannot be returned within
// one tool run, so the read reports it as too large instead of silently cutting
// it (a cut body must never be certified as read).
const maxRawFileBytes = 16 << 20

// FileContent is one repository file's bytes at a commit SHA, read through the
// contents API with the raw media type.
//
// It exists because GitHub omits the `patch` of a pull request file whose diff is
// over its patch-size limit: a large generated artifact or a long document has no
// patch at all, so the diff tool cannot show a reviewer its content. The contents
// API still returns the file body, which is what makes such a file reviewable
// (#1821).
type FileContent struct {
	Path string
	Ref  string
	Data []byte
	// Size is len(Data) when the body was returned. For an oversized file Data is
	// nil and TooLarge is set; Size is then unknown.
	Size int
	// TooLarge reports that the file body exceeded maxRawFileBytes. No part of
	// such a file may be treated as read.
	TooLarge bool
}

// GetFileContent reads a repository file's body at ref. path is a changed-file
// path from the diff listing; it is escaped segment by segment so a crafted path
// cannot retarget the request.
func (c *Client) GetFileContent(ctx context.Context, repo, path, ref string) (*FileContent, error) {
	escaped, err := escapeRepoFilePath(path)
	if err != nil {
		return nil, err
	}
	q := url.Values{}
	if ref != "" {
		q.Set("ref", ref)
	}
	body, tooLarge, err := c.getRaw(ctx, fmt.Sprintf("/repos/%s/contents/%s?%s", repo, escaped, q.Encode()))
	if err != nil {
		return nil, err
	}
	if tooLarge {
		return &FileContent{Path: path, Ref: ref, TooLarge: true}, nil
	}
	return &FileContent{Path: path, Ref: ref, Data: body, Size: len(body)}, nil
}

// escapeRepoFilePath escapes each segment of a repository-relative path. An
// empty result, or a segment that cannot name a real file (. or ..), is refused
// instead of being sent to the API.
func escapeRepoFilePath(path string) (string, error) {
	trimmed := strings.TrimPrefix(strings.TrimSpace(path), "/")
	if trimmed == "" {
		return "", fmt.Errorf("githubapp: file path is empty")
	}
	// modelref:allow — this splits a repository path into segments, not a
	// routed model name.
	segments := strings.Split(trimmed, "/")
	for i, segment := range segments {
		if segment == "" || segment == "." || segment == ".." {
			return "", fmt.Errorf("githubapp: file path %q is not a repository path", path)
		}
		segments[i] = url.PathEscape(segment)
	}
	return strings.Join(segments, "/"), nil
}

// getRaw performs a GET for the raw media type and returns the response body.
// The body is read through a limiter one byte past maxRawFileBytes so an
// oversized file is reported as such rather than being cut into a payload that
// looks complete.
func (c *Client) getRaw(ctx context.Context, path string) ([]byte, bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+path, nil)
	if err != nil {
		return nil, false, fmt.Errorf("githubapp: build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/vnd.github.raw")
	req.Header.Set("X-GitHub-Api-Version", githubAPIVersion)

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, false, fmt.Errorf("githubapp: github request: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxRawFileBytes+1))
	if err != nil {
		return nil, false, fmt.Errorf("githubapp: read response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		var apiErr struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(raw, &apiErr)
		return nil, false, &APIError{Status: resp.StatusCode, Message: truncate([]byte(apiErr.Message), 300)}
	}
	if len(raw) > maxRawFileBytes {
		return nil, true, nil
	}
	return raw, false, nil
}

// CreateReview posts an APPROVE or REQUEST_CHANGES review bound to headSHA.
func (c *Client) CreateReview(ctx context.Context, repo string, number int, headSHA, event, body string) error {
	return c.do(ctx, http.MethodPost, fmt.Sprintf("/repos/%s/pulls/%d/reviews", repo, number), map[string]any{
		"commit_id": headSHA,
		"event":     event,
		"body":      body,
	}, nil)
}

// CreateCheck publishes a head-bound check run and completes any other run of the
// same name still in_progress on the same head as neutral.
//
// GitHub creates a new run for every POST, so a head that receives several
// deliveries accumulates pending rows; when a later delivery supersedes an
// unanswered one, nothing ever completes the older run. GitHub evaluates the
// newest run per context, so the merge itself is not blocked, but anything that
// reads the check list as a set (the PR UI, `gh pr checks`, the merge-reviewed
// script) sees a row that will never move (#1534). The sweep runs after the new
// run is published and skips its id, so a failed sweep can never leave a head
// with no pending run at all.
//
// Best effort: the caller's check is already published, and a listing or update
// failure must not turn a posted verdict into an error.
func (c *Client) CreateCheck(ctx context.Context, repo, headSHA, name, status, conclusion, title, summary string) error {
	body := map[string]any{
		"name":     name,
		"head_sha": headSHA,
		"status":   status,
		"output": map[string]string{
			"title":   title,
			"summary": summary,
		},
	}
	if conclusion != "" {
		body["conclusion"] = conclusion
	}
	var created struct {
		ID int64 `json:"id"`
	}
	if err := c.do(ctx, http.MethodPost, fmt.Sprintf("/repos/%s/check-runs", repo), body, &created); err != nil {
		return err
	}
	if created.ID != 0 {
		if _, err := c.supersedeOtherPendingCheckRuns(ctx, repo, headSHA, name, created.ID); err != nil {
			slog.Warn("githubapp: could not complete superseded check runs",
				"repo", repo, "head_sha", headSHA, "name", name, "error", err)
		}
	}
	return nil
}

// checkRunRef is the check-run subset the supersede sweep reads.
type checkRunRef struct {
	ID     int64  `json:"id"`
	Name   string `json:"name"`
	Status string `json:"status"`
}

// supersedeOtherPendingCheckRuns completes every still-running check run of name
// on headSHA, except keepID (the run just published), as neutral with the
// superseded reason. It returns how many runs it completed.
//
// filter=all is load-bearing: the GitHub default (latest) returns only the newest
// run per name, which is exactly the run that must be kept. Each sweep re-reads
// the first page because completing a run removes it from the in_progress filter,
// so advancing the page number would skip the next batch.
func (c *Client) supersedeOtherPendingCheckRuns(ctx context.Context, repo, headSHA, name string, keepID int64) (int, error) {
	completed := 0
	for sweep := 0; sweep < maxSupersedeSweeps; sweep++ {
		q := url.Values{}
		q.Set("check_name", name)
		q.Set("status", "in_progress")
		q.Set("filter", "all")
		q.Set("per_page", strconv.Itoa(checkRunsPerPage))
		var out struct {
			CheckRuns []checkRunRef `json:"check_runs"`
		}
		if err := c.do(ctx, http.MethodGet,
			fmt.Sprintf("/repos/%s/commits/%s/check-runs?%s", repo, url.PathEscape(headSHA), q.Encode()), nil, &out); err != nil {
			return completed, err
		}
		swept := 0
		for _, run := range out.CheckRuns {
			if run.ID == 0 || run.ID == keepID || run.Status != "in_progress" {
				continue
			}
			if err := c.completeCheckRunNeutral(ctx, repo, run.ID); err != nil {
				return completed, err
			}
			completed++
			swept++
		}
		if swept == 0 || len(out.CheckRuns) < checkRunsPerPage {
			break
		}
	}
	return completed, nil
}

// completeCheckRunNeutral closes a check run with the recorded superseded reason.
func (c *Client) completeCheckRunNeutral(ctx context.Context, repo string, id int64) error {
	return c.do(ctx, http.MethodPatch, fmt.Sprintf("/repos/%s/check-runs/%d", repo, id), map[string]any{
		"status":     "completed",
		"conclusion": "neutral",
		"output": map[string]string{
			"title":   supersededCheckTitle,
			"summary": supersededCheckSummary,
		},
	}, nil)
}

// CreateReviewedCheck publishes the head-bound "reviewed" check run.
func (c *Client) CreateReviewedCheck(ctx context.Context, repo, headSHA, conclusion, title, summary string) error {
	return c.CreateCheck(ctx, repo, headSHA, checkNameReviewed, "completed", conclusion, title, summary)
}

// CheckRunSummary is the check-run subset the board mirrors from a suite.
type CheckRunSummary struct {
	Name       string `json:"name"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
}

// ListCheckSuiteRuns lists the check runs belonging to one suite. A check_suite
// webhook carries the aggregate conclusion but not the job names, so the board
// reads them here to report which checks failed.
func (c *Client) ListCheckSuiteRuns(ctx context.Context, repo string, suiteID int64) ([]CheckRunSummary, error) {
	var out struct {
		TotalCount int               `json:"total_count"`
		CheckRuns  []CheckRunSummary `json:"check_runs"`
	}
	q := url.Values{}
	q.Set("per_page", "100")
	if err := c.do(ctx, http.MethodGet,
		fmt.Sprintf("/repos/%s/check-suites/%d/check-runs?%s", repo, suiteID, q.Encode()), nil, &out); err != nil {
		return nil, err
	}
	return out.CheckRuns, nil
}

// CreateIssueComment posts the merge-guard marker as a PR conversation comment.
func (c *Client) CreateIssueComment(ctx context.Context, repo string, number int, body string) error {
	return c.do(ctx, http.MethodPost, fmt.Sprintf("/repos/%s/issues/%d/comments", repo, number), map[string]any{
		"body": body,
	}, nil)
}

// CloseIssue closes an issue as completed after its linked coding PR merges.
func (c *Client) CloseIssue(ctx context.Context, repo string, number int) error {
	return c.do(ctx, http.MethodPatch, fmt.Sprintf("/repos/%s/issues/%d", repo, number), map[string]any{
		"state": "closed",
	}, nil)
}
