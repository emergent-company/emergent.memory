package githubapp

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"testing"

	"github.com/stretchr/testify/require"
)

func signed(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func TestVerifyWebhook(t *testing.T) {
	body := []byte(`{"action":"opened"}`)
	header := signed("s3cret", body)

	if !VerifyWebhook("s3cret", body, header) {
		t.Fatal("valid signature rejected")
	}
	if VerifyWebhook("other", body, header) {
		t.Fatal("wrong secret accepted")
	}
	if VerifyWebhook("", body, header) {
		t.Fatal("empty secret must fail closed")
	}
	if VerifyWebhook("s3cret", body, "sha1=abc") {
		t.Fatal("wrong algorithm accepted")
	}
	if VerifyWebhook("s3cret", body, "sha256=zz") {
		t.Fatal("non-hex signature accepted")
	}
	if VerifyWebhook("s3cret", append(body, ' '), header) {
		t.Fatal("modified body accepted")
	}
}

func TestParseWebhook(t *testing.T) {
	body := []byte(`{
		"action": "synchronize",
		"installation": {"id": 99},
		"repository": {"full_name": "owner/repo", "html_url": "https://github.com/owner/repo"},
		"pull_request": {
			"number": 531,
			"title": "feat: x",
			"draft": false,
			"merged": false,
			"state": "open",
			"user": {"login": "mkucharz", "type": "User"},
			"base": {"ref": "dev", "sha": "base-sha"},
			"head": {"ref": "feat/x", "sha": "head-sha"},
			"changed_files": 56
		}
	}`)

	p, err := ParseWebhook(body)
	if err != nil {
		t.Fatalf("ParseWebhook: %v", err)
	}
	if p.Installation.ID != 99 {
		t.Fatalf("installation = %d", p.Installation.ID)
	}
	if p.Repository.FullName != "owner/repo" {
		t.Fatalf("repo = %q", p.Repository.FullName)
	}
	if p.PullNumber() != 531 || p.PullRequest.Head.SHA != "head-sha" || p.PullRequest.Base.Ref != "dev" {
		t.Fatalf("payload = %#v", p.PullRequest)
	}
	if p.PullRequest.ChangedFiles != 56 {
		t.Fatalf("changed_files = %d, want 56 (needed to size a review lane's step budget)", p.PullRequest.ChangedFiles)
	}
	if !p.IsRelevantPullRequestAction() {
		t.Fatal("synchronize should be relevant")
	}
	if p.ShouldSkipPullRequest() {
		t.Fatal("open non-draft user PR should not be skipped")
	}
}

func TestShouldSkipPullRequest(t *testing.T) {
	cases := map[string]WebhookPullRequest{
		"draft":  {Draft: true},
		"merged": {Merged: true},
		"closed": {State: "closed"},
		// Other bots must still be reviewed; only the integration's own bot is
		// skipped by the producer via AuthoredBy.
		"other-bot": {State: "open", User: WebhookUser{Login: "dependabot[bot]", Type: "Bot"}},
	}
	for name, pr := range cases {
		p := &WebhookPayload{Action: "opened", PullRequest: pr}
		if name == "other-bot" {
			if p.ShouldSkipPullRequest() {
				t.Error("other-bot: must not be skipped")
			}
			continue
		}
		if !p.ShouldSkipPullRequest() {
			t.Errorf("%s: expected skip", name)
		}
	}
}

func TestAuthoredBy(t *testing.T) {
	p := &WebhookPayload{PullRequest: WebhookPullRequest{User: WebhookUser{Login: "memory-reviewer[bot]"}}}
	if !p.AuthoredBy("memory-reviewer") {
		t.Fatal("App bot form must match")
	}
	if p.AuthoredBy("dependabot") {
		t.Fatal("a different bot must not match")
	}
	if p.AuthoredBy("") {
		t.Fatal("empty login must not match")
	}
}

func TestParseIssueWebhook(t *testing.T) {
	body := []byte(`{
		"action":"opened",
		"installation":{"id":42},
		"repository":{"full_name":"owner/repo"},
		"issue":{"number":737,"title":"fix","body":"details","state":"open","html_url":"https://github.com/owner/repo/issues/737","labels":[{"name":"bug"}],"user":{"login":"mkucharz","type":"User"}}
	}`)
	p, err := ParseWebhook(body)
	require.NoError(t, err)
	require.True(t, p.IsIssue())
	require.Equal(t, 737, p.Issue.Number)
	require.True(t, p.IsRelevantIssueAction())
	require.False(t, p.AuthoredByIssue("memory-coder"))
	require.True(t, (&WebhookPayload{Issue: WebhookIssue{User: WebhookUser{Login: "memory-coder[bot]"}}}).AuthoredByIssue("memory-coder"))
}

func TestIssueWebhookSkipsPullRequest(t *testing.T) {
	p := &WebhookPayload{Issue: WebhookIssue{Number: 7, PullRequest: &struct{}{}}}
	require.False(t, p.IsIssue())
}

// TestParsePushWebhook pins the push payload the review gate needs: a base
// branch move arrives as a push delivery, and the previous/next tip are what
// identify an ancestry-only approval that no longer holds (#1929).
func TestParsePushWebhook(t *testing.T) {
	body := []byte(`{
		"ref": "refs/heads/dev",
		"before": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		"after": "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		"forced": true,
		"deleted": false,
		"installation": {"id": 42},
		"repository": {"full_name": "owner/repo"},
		"sender": {"login": "mkucharz", "type": "User"}
	}`)
	p, err := ParseWebhook(body)
	require.NoError(t, err)
	require.Equal(t, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", p.Before)
	require.Equal(t, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", p.After)
	require.True(t, p.Forced)
	branch, ok := p.PushedBranch()
	require.True(t, ok)
	require.Equal(t, "dev", branch)
	require.Equal(t, int64(42), p.Installation.ID)
	require.Equal(t, "owner/repo", p.Repository.FullName)
}

// TestPushedBranchRejectsNonBranchRefs pins the cases a push delivery must not
// treat as a pull request base.
func TestPushedBranchRejectsNonBranchRefs(t *testing.T) {
	cases := map[string]*WebhookPayload{
		"tag":     {Ref: "refs/tags/v1.0.0"},
		"other":   {Ref: "refs/notes/commits"},
		"empty":   {Ref: "refs/heads/"},
		"deleted": {Ref: "refs/heads/dev", Deleted: true},
		"nil":     nil,
	}
	for name, p := range cases {
		if _, ok := p.PushedBranch(); ok {
			t.Errorf("%s: must not be treated as a pushed branch", name)
		}
	}
}
