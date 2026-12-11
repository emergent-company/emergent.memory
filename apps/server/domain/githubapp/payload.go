package githubapp

import (
	"encoding/json"
	"strings"
)

// WebhookRef is a base/head ref with its SHA.
type WebhookRef struct {
	Ref string `json:"ref"`
	SHA string `json:"sha"`
}

// WebhookRepo is the repository subset used for allowlist matching.
type WebhookRepo struct {
	FullName string `json:"full_name"`
	HTMLURL  string `json:"html_url"`
}

// WebhookUser identifies an actor so App-authored PRs can be skipped.
type WebhookUser struct {
	Login string `json:"login"`
	Type  string `json:"type"`
}

// WebhookPullRequest is the pull_request subset the producer reads.
type WebhookPullRequest struct {
	Number  int            `json:"number"`
	Title   string         `json:"title"`
	Body    string         `json:"body"`
	HTMLURL string         `json:"html_url"`
	Draft   bool           `json:"draft"`
	Merged  bool           `json:"merged"`
	State   string         `json:"state"`
	Labels  []WebhookLabel `json:"labels"`
	User    WebhookUser    `json:"user"`
	Base    WebhookRef     `json:"base"`
	Head    WebhookRef     `json:"head"`
	// ChangedFiles is the pull request's changed-file count from the delivery
	// payload. It sizes a review lane's step budget (#1078); the live
	// PullRequestState read at dispatch is preferred when it is available.
	ChangedFiles int `json:"changed_files"`
}

// WebhookIssue is the issue subset the producer reads. The pull_request marker
// is present on issues that are actually pull requests; those must never enter
// the issue-coding workflow.
type WebhookIssue struct {
	Number      int            `json:"number"`
	Title       string         `json:"title"`
	Body        string         `json:"body"`
	State       string         `json:"state"`
	HTMLURL     string         `json:"html_url"`
	UpdatedAt   string         `json:"updated_at"`
	Labels      []WebhookLabel `json:"labels"`
	User        WebhookUser    `json:"user"`
	PullRequest *struct{}      `json:"pull_request,omitempty"`
}

type WebhookLabel struct {
	Name string `json:"name"`
}

// WebhookApp identifies the App that produced a check suite or check run.
// sender logins are present on a check delivery, but not on every synthetic or
// relayed payload, so the App slug is the reliable discriminator between
// GitHub Actions and Memory's own `reviewed` check.
type WebhookApp struct {
	Slug string `json:"slug"`
}

// WebhookCheckPullRequest is the pull-request reference embedded in a check
// suite or check run. Only the number is consumed; the join back to the board
// is always our server-owned issue/PR link.
type WebhookCheckPullRequest struct {
	Number int        `json:"number"`
	Head   WebhookRef `json:"head"`
}

// WebhookCheckSuite is the check_suite subset the board mirrors. The suite
// conclusion is authoritative for the whole commit: a matrix of check runs can
// complete in any order, so only the suite drives a rework dispatch.
type WebhookCheckSuite struct {
	ID           int64                     `json:"id"`
	HeadSHA      string                    `json:"head_sha"`
	HeadBranch   string                    `json:"head_branch"`
	Status       string                    `json:"status"`
	Conclusion   string                    `json:"conclusion"`
	App          WebhookApp                `json:"app"`
	PullRequests []WebhookCheckPullRequest `json:"pull_requests"`
}

// WebhookCheckRun is the check_run subset the board mirrors. Individual runs
// contribute their names to checks_failed; they never dispatch rework.
type WebhookCheckRun struct {
	ID         int64      `json:"id"`
	Name       string     `json:"name"`
	HeadSHA    string     `json:"head_sha"`
	Status     string     `json:"status"`
	Conclusion string     `json:"conclusion"`
	App        WebhookApp `json:"app"`
	CheckSuite struct {
		ID int64 `json:"id"`
	} `json:"check_suite"`
	PullRequests []WebhookCheckPullRequest `json:"pull_requests"`
}

// WebhookPayload is the subset of the delivery body the producer consumes.
type WebhookPayload struct {
	Action       string `json:"action"`
	Number       int    `json:"number"`
	Installation struct {
		ID int64 `json:"id"`
	} `json:"installation"`
	// Push fields. A move of a pull request's base branch (a normal push or a
	// force-push/history rewrite) arrives as a push delivery and no
	// pull_request delivery, so the review gate has to be invalidated here
	// (#1929). Before and After are the branch tip either side of the push.
	Ref         string             `json:"ref"`
	Before      string             `json:"before"`
	After       string             `json:"after"`
	Forced      bool               `json:"forced"`
	Deleted     bool               `json:"deleted"`
	Repository  WebhookRepo        `json:"repository"`
	PullRequest WebhookPullRequest `json:"pull_request"`
	Issue       WebhookIssue       `json:"issue"`
	CheckSuite  *WebhookCheckSuite `json:"check_suite,omitempty"`
	CheckRun    *WebhookCheckRun   `json:"check_run,omitempty"`
	Sender      WebhookUser        `json:"sender"`
	// Repositories is the full selection on an installation event.
	Repositories []WebhookRepo `json:"repositories"`
	// installation_repositories deltas are top-level in that payload.
	RepositoriesAdded   []WebhookRepo `json:"repositories_added"`
	RepositoriesRemoved []WebhookRepo `json:"repositories_removed"`
}

// ParseWebhook unmarshals a verified delivery body.
func ParseWebhook(body []byte) (*WebhookPayload, error) {
	p := new(WebhookPayload)
	if err := json.Unmarshal(body, p); err != nil {
		return nil, err
	}
	return p, nil
}

// PullNumber returns the PR number, preferring pull_request.number.
func (p *WebhookPayload) PullNumber() int {
	if p.PullRequest.Number > 0 {
		return p.PullRequest.Number
	}
	return p.Number
}

// PushedBranch returns the branch a push delivery targets. It is ok only for a
// branch ref (refs/heads/…), never for a tag, and never for a branch deletion:
// a deleted branch has no pull request left to re-check.
func (p *WebhookPayload) PushedBranch() (string, bool) {
	if p == nil || p.Deleted {
		return "", false
	}
	const prefix = "refs/heads/"
	if !strings.HasPrefix(p.Ref, prefix) {
		return "", false
	}
	branch := strings.TrimSpace(strings.TrimPrefix(p.Ref, prefix))
	if branch == "" {
		return "", false
	}
	return branch, true
}

// IsRelevantIssueAction reports the issue actions that may auto-start work.
// Only new/reopened issues auto-start by default; later edits update the board
// item without launching another run.
func (p *WebhookPayload) IsRelevantIssueAction() bool {
	switch p.Action {
	case "opened", "reopened":
		return true
	default:
		return false
	}
}

// IsIssue reports whether the delivery is an issue rather than a PR in the
// shared issues webhook.
func (p *WebhookPayload) IsIssue() bool {
	return p.Issue.Number > 0 && p.Issue.PullRequest == nil
}

// AuthoredByIssue reports whether the issue was authored by login or its App
// bot form.
func (p *WebhookPayload) AuthoredByIssue(login string) bool {
	if login == "" {
		return false
	}
	author := p.Issue.User.Login
	return strings.EqualFold(author, login) || strings.EqualFold(author, login+"[bot]")
}

// AuthoredBySender reports whether the delivery actor is login or its App bot
// form. Issue-claim writes (labels, assignment, receipt comments) are authored
// by the integration's own App and must not re-enter the source dispatcher.
func (p *WebhookPayload) AuthoredBySender(login string) bool {
	if login == "" {
		return false
	}
	return strings.EqualFold(p.Sender.Login, login) || strings.EqualFold(p.Sender.Login, login+"[bot]")
}

// IsRelevantPullRequestAction reports the actions that should enqueue a review.
func (p *WebhookPayload) IsRelevantPullRequestAction() bool {
	switch p.Action {
	case "opened", "synchronize", "reopened", "ready_for_review":
		return true
	default:
		return false
	}
}

// ShouldSkipPullRequest reports PR states that must not produce a review.
// Bot-authored PRs are not skipped here: only the integration's own bot must be
// skipped, which the producer checks with AuthoredBy.
func (p *WebhookPayload) ShouldSkipPullRequest() bool {
	if p.PullRequest.Draft || p.PullRequest.Merged {
		return true
	}
	return p.PullRequest.State != "" && p.PullRequest.State != "open"
}

// AuthoredBy reports whether the PR was authored by login or its App bot form
// ("<login>[bot]").
func (p *WebhookPayload) AuthoredBy(login string) bool {
	if login == "" {
		return false
	}
	author := p.PullRequest.User.Login
	return strings.EqualFold(author, login) || strings.EqualFold(author, login+"[bot]")
}
