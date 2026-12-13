package sources

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/emergent-company/emergent.memory/pkg/apperror"
)

// githubAppRepoPattern validates an owner/name allowlist entry.
var githubAppRepoPattern = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)

// githubInstallationIDPattern matches GitHub's numeric installation id.
var githubInstallationIDPattern = regexp.MustCompile(`^[0-9]+$`)

// normalizeInstallationID canonicalises an installation id as decimal digits.
//
// Form clients submit it as a string, but GitHub's install redirect and
// JSON.stringify hand back a number, which decodes to float64; fmt.Sprint of
// that is "1.2345678e+07" instead of the "12345678" the dispatcher compares
// against (strconv.FormatInt of the webhook's installation id), so the source
// would store cleanly and silently never dispatch. Normalise in one place and
// reject a non-integral value instead of stringifying it.
func normalizeInstallationID(v any) (string, error) {
	var digits string
	switch t := v.(type) {
	case string:
		digits = strings.TrimSpace(t)
	case json.Number:
		digits = t.String()
	case int:
		digits = strconv.Itoa(t)
	case int64:
		digits = strconv.FormatInt(t, 10)
	case uint64:
		digits = strconv.FormatUint(t, 10)
	case float64:
		if t != math.Trunc(t) || t < 0 || t > math.MaxInt64 {
			return "", apperror.NewValidationf("installation_id must be a whole number, got %v", t)
		}
		digits = strconv.FormatInt(int64(t), 10)
	case float32:
		f := float64(t)
		if f != math.Trunc(f) || f < 0 || f > math.MaxInt64 {
			return "", apperror.NewValidationf("installation_id must be a whole number, got %v", t)
		}
		digits = strconv.FormatInt(int64(f), 10)
	case nil:
		return "", apperror.NewValidation("installation_id is required")
	default:
		return "", apperror.NewValidationf("installation_id must be a string or a number, got %T", v)
	}
	if digits == "" || digits == "<nil>" {
		return "", apperror.NewValidation("installation_id is required")
	}
	if !githubInstallationIDPattern.MatchString(digits) {
		return "", apperror.NewValidationf("installation_id must be numeric, got %q", digits)
	}
	return digits, nil
}

// githubAppProvider is the trigger-backed GitHub App bot. It has no doc sync:
// webhooks dispatch agent runs through source_triggers.
type githubAppProvider struct{}

func newGitHubAppProvider() SourceProvider {
	return &githubAppProvider{}
}

func (p *githubAppProvider) Catalog() Provider {
	return Provider{
		Type:        ProviderTypeGitHubApp,
		Name:        "GitHub App / Bot",
		Description: "Connect a GitHub App installation and trigger an agent on pull-request or issue events.",
		SourceType:  SourceTypeApp,
		Vendor:      "github",
		VendorName:  "GitHub",
		Available:   true,
		// The pack this provider installs, so the Schema UI can group it under
		// Data Sources and link it to the installed apps.
		SchemaPack:        "github-app-workflow",
		SchemaPackVersion: "1.10.0",
	}
}

func (p *githubAppProvider) ConfigSchema() ProviderSchema {
	return ProviderSchema{
		Type: ProviderTypeGitHubApp,
		Properties: map[string]any{
			"app_id": map[string]any{
				"type":        "string",
				"description": "Registered org source App id (POST /api/orgs/:orgId/source-apps).",
			},
			"installation_id": map[string]any{
				"type": "string",
				// An operator cannot guess this number, and it is not the App id,
				// the client id or the slug (#723): name the URL that shows it.
				"description": "The number in github.com/settings/installations/<id> after installing the App on the repositories to sync.",
			},
			"repos": map[string]any{
				"type":        "array",
				"items":       map[string]any{"type": "string"},
				"description": "Repository allowlist (owner/name). Webhooks outside it are ignored.",
			},
			"assignee_login": map[string]any{
				"type":        "string",
				"description": "GitHub login to assign as the responsible owner when this source auto-starts an issue. The coding agent claims separately with manager/status labels.",
			},
		},
		Required: []string{"app_id", "installation_id", "repos"},
	}
}

func (p *githubAppProvider) CredentialFields() []ProviderField { return nil }
func (p *githubAppProvider) AuthMethods() []AuthMethod         { return []AuthMethod{AuthMethodConfig} }
func (p *githubAppProvider) OAuth() (OAuthStrategy, bool)      { return nil, false }
func (p *githubAppProvider) CredentialKeys() []string          { return nil }

// TriggerOnly marks the provider as event-driven: it never syncs documents, so
// the Service refuses a scheduled sync mode for its sources.
func (p *githubAppProvider) TriggerOnly() bool { return true }

func (p *githubAppProvider) NormalizeConfig(cfg map[string]any) {
	if v, ok := cfg["installation_id"]; ok {
		// Canonical digits: a JSON number must not be stored as 1.2e+07, which
		// the dispatcher (strconv.FormatInt of the webhook's installation id)
		// would never match. Keep an unparseable value visible for ValidateConfig.
		digits, err := normalizeInstallationID(v)
		if err != nil {
			digits = strings.TrimSpace(fmt.Sprint(v))
			if digits == "<nil>" {
				digits = ""
			}
		}
		cfg["installation_id"] = digits
	}
	if v, ok := cfg["repos"]; ok {
		cfg["repos"] = appRepoList(v)
	}
	if v, ok := cfg["assignee_login"]; ok {
		if v == nil {
			cfg["assignee_login"] = ""
		} else {
			cfg["assignee_login"] = strings.TrimSpace(fmt.Sprint(v))
		}
	}
}

func (p *githubAppProvider) ValidateConfig(cfg map[string]any) error {
	appID := strings.TrimSpace(fmt.Sprint(cfg["app_id"]))
	if appID == "" || appID == "<nil>" {
		return apperror.NewValidation("github_app: app_id is required")
	}
	if _, err := uuid.Parse(appID); err != nil {
		return apperror.NewValidation("github_app: app_id must be a UUID")
	}
	if _, err := normalizeInstallationID(cfg["installation_id"]); err != nil {
		// PublicMessage, not %w: normalizeInstallationID already returns a
		// validation app error, and formatting it with %w would print the code
		// inside the user-facing sentence ("validation_error: installation_id is
		// required"). Only the message is wanted here, prefixed with the field.
		return apperror.NewValidation("github_app: " + apperror.PublicMessage(err))
	}
	repos := appRepoList(cfg["repos"])
	if len(repos) == 0 {
		return apperror.NewValidation("github_app: repos must not be empty")
	}
	for _, repo := range repos {
		if !githubAppRepoPattern.MatchString(repo) {
			return apperror.NewValidationf("github_app: %q is not owner/name", repo)
		}
	}
	return nil
}

func (p *githubAppProvider) ExtractCredentials(map[string]any) (Credentials, error) {
	return Credentials{}, nil
}

func (p *githubAppProvider) ListResources(context.Context, Credentials, map[string]any, string, ConnectorDeps) ([]Resource, bool, error) {
	return nil, false, nil
}

func (p *githubAppProvider) NewConnector(context.Context, Credentials, ConnectorDeps) (Connector, error) {
	return triggerOnlyConnector{}, nil
}

// triggerOnlyConnector refuses sync: the provider is event-driven, not polled.
type triggerOnlyConnector struct{}

var errTriggerOnlySource = fmt.Errorf("github_app is a trigger source; it does not sync documents")

// errTriggerOnlyTest is the connection-test answer. A github_app source holds no
// callable credential of its own: the App key and secret live in kb.source_apps
// and are exercised per delivery, so there is nothing to poll here. Reporting
// success would show a green check for a deleted or revoked installation, which
// is exactly what the test endpoint exists to catch.
var errTriggerOnlyTest = fmt.Errorf("connection testing is not supported for trigger sources; the App credentials are verified on every webhook delivery")

func (triggerOnlyConnector) Enumerate(context.Context, map[string]any) ([]SourceItem, error) {
	return nil, errTriggerOnlySource
}

func (triggerOnlyConnector) Fetch(context.Context, SourceItem) (string, string, error) {
	return "", "", errTriggerOnlySource
}

func (triggerOnlyConnector) TestConnection(context.Context, map[string]any) error {
	return errTriggerOnlyTest
}

func appRepoList(v any) []string {
	var raw []string
	switch t := v.(type) {
	case []string:
		raw = t
	case []any:
		raw = make([]string, 0, len(t))
		for _, item := range t {
			raw = append(raw, fmt.Sprint(item))
		}
	default:
		return nil
	}
	out := make([]string, 0, len(raw))
	seen := map[string]struct{}{}
	for _, repo := range raw {
		repo = strings.TrimSpace(repo)
		if repo == "" {
			continue
		}
		key := strings.ToLower(repo)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, repo)
	}
	return out
}

// GitHub issue work lanes. A delivery lands a new issue in the initial lane and
// only a lane the bound agent's work rule triggers on starts a run, so the
// board's human move — Backlog → Ready — is the start signal. They are the
// single source of truth shared by the pack declaration, the ingest path and
// the tests.
const (
	GitHubIssueInitialStatus = "backlog"
	GitHubIssueReadyStatus   = "ready"
)

// ObjectTypes declares the board item types a GitHub App workflow emits.
func (p *githubAppProvider) ObjectTypes() *ObjectTypePack {
	statusProps := map[string]any{
		"repo":      map[string]any{"type": "string"},
		"pr_number": map[string]any{"type": "number"},
		"head_sha":  map[string]any{"type": "string"},
		"base_sha":  map[string]any{"type": "string"},
		"title":     map[string]any{"type": "string"},
		"state":     map[string]any{"type": "string"},
		"labels":    map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
		"status":    map[string]any{"type": "string"},
		"author":    map[string]any{"type": "string"},
		// author_type is "Bot" for a source-trigger-authored pull request; the
		// review gate uses it to require a second independent reviewer (#1005).
		"author_type": map[string]any{"type": "string"},
		// The provider identity: the source registration that owns the record
		// and its coordinate inside that source (`owner/repo#123`). These are
		// what a re-sync resolves the object by; the internal key is unused.
		"source_id":   map[string]any{"type": "string"},
		"external_id": map[string]any{"type": "string"},
		// The review verdict is a fact about the pull request, bound to the
		// head it reviewed. The object's status carries the same verdict
		// (approved / changes_requested) so a work rule can pick the repair
		// up; these properties keep the durable fact and its evidence.
		"review_verdict": map[string]any{"type": "string"},
		"reviewed_sha":   map[string]any{"type": "string"},
		"reviewed_at":    map[string]any{"type": "string"},
		"review_summary": map[string]any{"type": "string"},
		// draft mirrors GitHub's draft flag so a reviewer's ordinary rule can
		// condition on it (a draft head is bookkept but not reviewed, #1822).
		"draft": map[string]any{"type": "boolean"},
	}
	return &ObjectTypePack{
		Name:          "github-app-workflow",
		Version:       "1.10.0",
		Description:   "GitHub App issue and pull-request workflow objects.",
		Source:        "provider:github_app",
		SkipDiscovery: true,
		ObjectTypes: []ObjectTypeDefinition{
			{
				Name: "GitHubPullRequest", Label: "GitHub pull request",
				Description:    "Parent object for one GitHub pull request.",
				UI:             map[string]any{"icon": "git-pull-request", "color": "#4F46E5"},
				Properties:     statusProps,
				SkipExtraction: true,
			},
			{
				Name: "GitHubIssue", Label: "GitHub issue",
				Description:  "One GitHub issue available for manual or automatic coding work.",
				UI:           map[string]any{"icon": "circle", "color": "#10B981"},
				BoardEnabled: true,
				// The board enters in `backlog` and the pickup lane is `ready`: an
				// ingested issue lands in the backlog lane and nothing runs until a
				// human moves it into a lane the agent's work rule triggers on. A
				// rule that names `backlog` restores auto-start on ingest.
				AllowedStatuses: []string{
					GitHubIssueInitialStatus, GitHubIssueReadyStatus,
					"review", "revision", "blocked", "done", "cancelled",
				},
				InitialStatus: GitHubIssueInitialStatus,
				// A property named like one the catalogue root declares must
				// keep the root's type: every project type inherits from the
				// root and a child may not narrow an inherited property. A
				// `url` declared as string here made EnsureObjectTypes refuse
				// this pack, which stopped every pull_request webhook before
				// dispatch — no review run, no `reviewed` check (2026-11-29).
				Properties: map[string]any{
					"repo":         map[string]any{"type": "string"},
					"issue_number": map[string]any{"type": "number"},
					"title":        map[string]any{"type": "string"},
					"body":         map[string]any{"type": "string"},
					"state":        map[string]any{"type": "string"},
					// reporter is who opened the issue on GitHub — the login in
					// the payload's `issue.user`, distinct from `assignee`,
					// which is the agent that claimed the item. reporter_type
					// is GitHub's "User"/"Bot", so a work rule can tell a
					// bot-filed issue from one a person reported.
					"reporter":          map[string]any{"type": "string"},
					"reporter_type":     map[string]any{"type": "string"},
					"labels":            map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"url":               map[string]any{"type": "url"},
					"source_id":         map[string]any{"type": "string"},
					"external_id":       map[string]any{"type": "string"},
					"status":            map[string]any{"type": "string"},
					"claim_conflict":    map[string]any{"type": "boolean"},
					"source_trigger_id": map[string]any{"type": "string"},
					"pr_number":         map[string]any{"type": "number"},
					"pr_url":            map[string]any{"type": "string"},
					"pr_branch":         map[string]any{"type": "string"},
					"pr_head_sha":       map[string]any{"type": "string"},
					"checks_state":      map[string]any{"type": "string"},
					"checks_conclusion": map[string]any{"type": "string"},
					"checks_head_sha":   map[string]any{"type": "string"},
					"checks_failed":     map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"checks_updated_at": map[string]any{"type": "string"},
				},
				SkipExtraction: true,
			},
			{
				Name: "GitHubReviewLane", Label: "GitHub review lane",
				Description:     "One reviewer lane on a GitHub pull request.",
				UI:              map[string]any{"icon": "users", "color": "#7C3AED"},
				BoardEnabled:    true,
				AllowedStatuses: []string{"ready", "review", "revision", "blocked", "done", "cancelled"},
				InitialStatus:   "ready",
				Properties: map[string]any{
					"lane":      map[string]any{"type": "string"},
					"agent":     map[string]any{"type": "string"},
					"repo":      map[string]any{"type": "string"},
					"pr_number": map[string]any{"type": "number"},
					"head_sha":  map[string]any{"type": "string"},
					"base_sha":  map[string]any{"type": "string"},
					"title":     map[string]any{"type": "string"},
					"state":     map[string]any{"type": "string"},
					// reporter is the pull request's author (`pull_request.user`),
					// mirrored here so a reviewer's lane carries whose work it
					// reviews without a join back to the parent object. It is the
					// same identity GitHubPullRequest stores as author/author_type.
					"reporter":      map[string]any{"type": "string"},
					"reporter_type": map[string]any{"type": "string"},
					"status":        map[string]any{"type": "string"},
					"source_id":     map[string]any{"type": "string"},
					"external_id":   map[string]any{"type": "string"},
					// labels and draft mirror the pull request so a reviewer's
					// ordinary rule is evaluated against the lane it takes, with
					// the same values the gate offers at selection time.
					"labels": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"draft":  map[string]any{"type": "boolean"},
				},
				SkipExtraction: true,
			},
		},
	}
}
