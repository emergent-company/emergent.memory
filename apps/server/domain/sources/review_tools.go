package sources

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/emergent-company/emergent.memory/domain/agents"
	"github.com/emergent-company/emergent.memory/domain/githubapp"
	"github.com/emergent-company/emergent.memory/domain/graph"
	"github.com/emergent-company/emergent.memory/domain/mcp"
	"github.com/emergent-company/emergent.memory/domain/provider"
	"github.com/emergent-company/emergent.memory/internal/config"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
	"github.com/emergent-company/emergent.memory/pkg/auth"
)

const (
	// toolPRDiff and toolReviewSubmit are agent-facing names pinned by the
	// static catalog, agentcompat's tool namer and the security-review
	// blueprint. They must not change when the executor moves (#579).
	toolPRDiff       = "github-pr-diff"
	toolReviewSubmit = "github-review-submit"

	// maxPatchBytes bounds each file patch; maxDiffBytes bounds the whole diff
	// result so a large commit cannot blow up the agent context.
	maxPatchBytes = 6000
	maxDiffBytes  = 200000

	// maxResultEnvelopeBytes is the slack kept free for the JSON envelope (sha,
	// file count, truncation flags) around the rendered text, so measuring the
	// text alone cannot overshoot the executor's per-result bound.
	maxResultEnvelopeBytes = 512

	// diffTruncationHintReserve is the byte budget held back for the in-band
	// truncation trailer (see diffTruncationHint) when no executor bound is known
	// to measure against: it is deducted before a diff is rendered so appending
	// the trailer cannot push the payload past maxDiffBytes. It bounds the names
	// echoed from a PR-controlled filename.
	diffTruncationHintReserve = 1600

	// maxListedPathBytes bounds one path in a changed-file listing. A path is
	// PR-controlled and can be thousands of bytes; the listing has to fit many of
	// them plus the resume line in one result. A path cut here is marked with …
	// so it is never mistaken for a usable path argument.
	maxListedPathBytes = 512

	// maxExactListedPathBytes bounds the exact-name escape a listing carries in
	// structuredContent for a path too long for its text line. GitHub's own path
	// limit is far below it; it only guards a hostile API response.
	maxExactListedPathBytes = 4096

	// maxListResumeBytes is the room a listing page keeps for its resume line, so
	// the offset that continues a cut page is never itself cut.
	maxListResumeBytes = 192

	// maxDiffMessageBytes bounds the commit message that commit mode carries in
	// its result header. The message is attacker-controlled on a fork pull
	// request and is charged against the same text budget as the patch, so an
	// unbounded message is rendered in full while the change itself is cut --
	// the reader would see only the message and none of the diff (#1037).
	maxDiffMessageBytes = 2000

	// maxDiffTitleBytes bounds the pull request title carried in the diff header.
	// The title is author-controlled and charged against the same text budget as
	// the patch (#1037 review).
	maxDiffTitleBytes = 300

	// githubCommitFileListCap is the maximum number of changed files GitHub's
	// commit endpoint lists; a commit at the cap may hide more files.
	githubCommitFileListCap = 300
	// githubPRFileListCap mirrors githubapp.ListPullRequestFiles' pagination bound
	// (30 pages of 100). A listing at the cap may have more files GitHub never
	// returned, so the pull request diff cannot be certified complete.
	githubPRFileListCap = 3000

	// contentReadHeaderReserve is the room a contents-API file read keeps for its
	// header and its resume trailer before it spends the rest of the budget on
	// file bytes.
	contentReadHeaderReserve = 1024

	// minContentChunkBytes is the smallest slice of a file this tool emits. A
	// configured result bound that cannot fit it is reported instead of looping.
	minContentChunkBytes = 256
)

// commitSHARe pins head_sha to a commit id before it reaches a URL path or the
// review API. A ref name ("main") must never be accepted: the diff and the
// review are bound to one immutable commit, not to whatever a branch points at
// when the request lands.
var commitSHARe = regexp.MustCompile(`^[0-9a-f]{40}$`)

func validCommitSHA(sha string) bool {
	return commitSHARe.MatchString(sha)
}

// diffEvidenceKey names the run-scoped fact "github-pr-diff returned a non-empty
// diff for repo#number@sha". executeReviewSubmit requires it so a review verdict
// can only be posted for a pull request this run actually read.
//
// The reviewed object is the pull request (repo#number at a head SHA), not one
// commit's first-parent diff: a merge commit can have an empty first-parent diff
// while the pull request changes hundreds of files (#1022). The key carries the
// number so evidence read for PR #1 can never justify a verdict on PR #2.
func diffEvidenceKey(repo string, number int, sha string) string {
	return fmt.Sprintf("githubapp:prdiff:%s#%d@%s", strings.ToLower(repo), number, sha)
}

// diffFileEvidenceKey names the run-scoped fact "github-pr-diff rendered this
// changed file of repo#number@sha in full". A payload too large for one result is
// finished with the tool's path/files arguments, and executeReviewSubmit accepts
// the per-file union once every changed file has been read in full (#1006).
func diffFileEvidenceKey(repo string, number int, sha, filename string) string {
	return fmt.Sprintf("githubapp:prdiff-file:%s#%d@%s:%s", strings.ToLower(repo), number, sha, filename)
}

// reviewMarker renders the merge-guard marker comment: exactly two lines.
//
// It is deliberately not the review body. The gate
// (scripts/lib/review-marker.sh and the product copy in
// .github/workflows/merge-guard.yml) reads the Reviewed-SHA line, takes the
// Verdict line, and scans the *rest* of the body for a contradicting verdict --
// so repeating the summary here can only make a marker ambiguous, and it made
// every review appear twice in the conversation (the same body as a review and
// as a comment). The findings already sit in the review above, and the same
// summary is on the reviewed check run.
func reviewMarker(headSHA, verdict string) string {
	return fmt.Sprintf("Reviewed-SHA: %s\nVerdict: %s", headSHA, verdict)
}

// utf8BackoffEnd moves end back to the start of a UTF-8 sequence, so a byte-range
// read never ends inside a multibyte rune. It is display-only: the caller records
// the bytes actually returned as coverage, so backing off cannot manufacture
// coverage of bytes the reader never saw. start is never crossed; end at or past
// the last byte is already a valid boundary.
func utf8BackoffEnd(data []byte, start, end int) int {
	if end >= len(data) {
		return end
	}
	for end > start && !utf8.RuneStart(data[end]) {
		end--
	}
	return end
}

// truncateUTF8 cuts s to at most max bytes without splitting a UTF-8 sequence.
func truncateUTF8(s string, max int) string {
	if len(s) <= max {
		return s
	}
	for max > 0 && !utf8.RuneStart(s[max]) {
		max--
	}
	return s[:max]
}

// sourceSelection records how a review tool chose the source it acts through,
// so the tool response can name the App that served a diff. A source-triggered
// run is unambiguous; a manual/queue run has no provenance, which is the case
// this resolves (#1029).
type sourceSelection string

const (
	// sourceSelectionRunSubject: the dispatcher-persisted subject of a
	// source-triggered run named the source.
	sourceSelectionRunSubject sourceSelection = "run-subject"
	// sourceSelectionRunMetadata: the run's trigger metadata named the source
	// explicitly (metadata.sourceId), e.g. an operator-initiated queue run.
	sourceSelectionRunMetadata sourceSelection = "run-metadata"
	// sourceSelectionReviewTrigger: the run carried no provenance and the repo
	// is allowlisted by several sources, but exactly one of them carries a
	// pull_request trigger -- the App that reviews pull requests.
	sourceSelectionReviewTrigger sourceSelection = "review-trigger"
	// sourceSelectionAllowlist: the repo is allowlisted by exactly one source.
	sourceSelectionAllowlist sourceSelection = "allowlist"
)

// resolvedReviewSource is the source a review tool will act through, why it was
// chosen, and the App binding needed to mint a token.
type resolvedReviewSource struct {
	source    *Source
	app       *SourceApp
	selection sourceSelection
}

// attribution renders the resolved source for the tool response, so a manual
// run that carried no provenance can see which App served its diff.
func (r *resolvedReviewSource) attribution() string {
	if r == nil || r.source == nil {
		return ""
	}
	id := r.source.ID.String()
	if name := strings.TrimSpace(r.source.DisplayName); name != "" {
		return fmt.Sprintf("%s (%s), selected by %s", name, id, r.selection)
	}
	return fmt.Sprintf("%s, selected by %s", id, r.selection)
}

// fields adds the resolved source to a tool result's structured content. It is
// the machine-readable half of the "say which source served this" requirement.
func (r *resolvedReviewSource) fields(out map[string]any) map[string]any {
	if out == nil {
		out = map[string]any{}
	}
	if r == nil || r.source == nil {
		return out
	}
	out["sourceId"] = r.source.ID.String()
	out["sourceSelection"] = string(r.selection)
	if name := strings.TrimSpace(r.source.DisplayName); name != "" {
		out["sourceName"] = name
	}
	return out
}

// withResolvedSource attaches the resolved-source attribution to a tool result's
// structured content, so a manual run can see which App served its diff.
func withResolvedSource(result *mcp.ToolResult, resolved *resolvedReviewSource) *mcp.ToolResult {
	if result != nil {
		result.StructuredContent = resolved.fields(result.StructuredContent)
	}
	return result
}

// ReviewToolHandler executes the two agent review tools against a
// github_app source: it resolves (project, repo) to a source through the
// kb.sources repo allowlist, reads the App key from kb.source_apps, mints an
// installation token, and then runs the table-independent diff/submit logic.
//
// It implements mcp.GitHubAppToolHandler so the tools keep the same catalog
// names, AgentOnly property and TrustedInternal gate they had under
// domain/githubapp (#579).
type ReviewToolHandler struct {
	repo        *Repository
	key         []byte // raw AES-256 key bytes (LLM_ENCRYPTION_KEY)
	apiBaseURL  string
	minter      *githubapp.TokenMinter
	newClient   func(baseURL, token string) *githubapp.Client
	workItems   WorkItemStatusWriter
	links       IssuePRLinkReader
	reworker    WorkItemReworker
	reviewGates reviewGateRecorder
	agentRuns   reviewerRunReader
	factWriter  WorkItemFactWriter
	workRules   WorkRulePickupReader
	log         *slog.Logger
	// maxResultBytes is the agent executor's per-result model-context bound. A diff
	// bigger than this would reach the model cut while this run had already
	// recorded evidence for it, so the tool renders below the bound instead (#1006).
	maxResultBytes int
}

// reviewGateRecorder is the slice of the server-owned review aggregator the
// review tool drives: it records one reviewer's verdict and moves a head with no
// reviewable diff to its terminal state -- unapprovable, or approved when the
// head is an ancestry-only merge-back (#1910). It is an interface so a test can
// pin the verdict-to-marker mapping of every gate branch without a database
// (#1406).
type reviewGateRecorder interface {
	RecordVerdict(ctx context.Context, projectID uuid.UUID, subjectType, subjectRef, headSHA, reviewerAgentID, reviewerName, verdict, evidence string) (*ReviewGate, error)
	MarkUnapprovable(ctx context.Context, projectID uuid.UUID, subjectType, subjectRef, headSHA, reason string) (*ReviewGate, error)
	MarkAncestryOnly(ctx context.Context, projectID uuid.UUID, subjectType, subjectRef, headSHA string, evidence ReviewAncestryEvidence, reason string) (*ReviewGate, error)
}

// reviewerRunReader reads the run and agent that identify the reviewer behind a
// verdict. It is an interface for the same reason as reviewGateRecorder: the
// review tool's gate branches are exercised without a database (#1406).
type reviewerRunReader interface {
	FindRunByIDForProject(ctx context.Context, runID, projectID string) (*agents.AgentRun, error)
	FindByID(ctx context.Context, id string, projectID *string) (*agents.Agent, error)
}

// WorkItemStatusWriter finalizes the board lane a review run was dispatched for.
type WorkItemStatusWriter interface {
	UpdateWorkObjectStatus(ctx context.Context, projectID, canonicalID, status, reviewStatus string) (bool, error)
}

// WorkItemReworker transitions a linked issue to revision and enqueues its
// assigned coding agent with the review feedback.
type WorkItemReworker interface {
	RequestWorkItemChanges(ctx context.Context, projectID, canonicalID, author, text string) error
}

// WorkItemFactWriter stores a review verdict as a fact on the pull-request
// object. The write is head-bound: a verdict for a superseded head is refused
// rather than stamped onto the current one.
type WorkItemFactWriter interface {
	RecordReviewVerdictFact(ctx context.Context, projectID uuid.UUID, objType string, ref graph.ExternalRefIdentity, verdict, headSHA, summary string) (bool, error)
}

// WorkRulePickupReader answers whether a configured work rule already owns a
// (object type, status) pickup. It lets the review path stand down its direct
// rework dispatch when an agent's rule will consume the verdict fact instead.
type WorkRulePickupReader interface {
	HasWorkRulePickup(ctx context.Context, projectID, objectType, status string) (bool, error)
}

// IssuePRLinkReader reads the server-owned issue/PR link.
type IssuePRLinkReader interface {
	FindSourceIssuePRLink(ctx context.Context, projectID uuid.UUID, repo string, prNumber int) (*SourceIssuePRLink, error)
}

// SetWorkItemStatusWriter injects the graph work-object writer.
func (h *ReviewToolHandler) SetWorkItemStatusWriter(w WorkItemStatusWriter) { h.workItems = w }

// SetWorkItemFactWriter injects the graph writer that turns a verdict into a
// stored fact on the pull-request object.
func (h *ReviewToolHandler) SetWorkItemFactWriter(w WorkItemFactWriter) { h.factWriter = w }

// SetWorkRulePickupReader injects the work-rule lookup used to decide whether a
// configured rule already owns rework.
func (h *ReviewToolHandler) SetWorkRulePickupReader(r WorkRulePickupReader) { h.workRules = r }

// SetWorkItemReworker injects the coding rework dispatcher.
func (h *ReviewToolHandler) SetWorkItemReworker(r WorkItemReworker) { h.reworker = r }

// SetReviewGateService injects the server-owned review aggregator.
func (h *ReviewToolHandler) SetReviewGateService(g *ReviewGateService) {
	// Guard the typed-nil case: storing a nil *ReviewGateService in the
	// interface would make the handler's `!= nil` check true and every verdict
	// would route through a service that cannot record anything.
	if g == nil {
		h.reviewGates = nil
		return
	}
	h.reviewGates = g
}

// SetAgentRuns injects the run reader used to identify the reviewer agent. The
// same repository answers work-rule pickup questions, so the review path can
// recognise a configured fix rule on the pull-request object.
func (h *ReviewToolHandler) SetAgentRuns(r *agents.Repository) {
	if r == nil {
		h.agentRuns = nil
		h.workRules = nil
		return
	}
	h.agentRuns = r
	h.workRules = r
}

// NewReviewToolHandler builds the handler from the deployment config. The
// credential key is the same LLM_ENCRYPTION_KEY the source dispatcher uses to
// open kb.source_apps blobs, not the removed GITHUB_APP_ENCRYPTION_KEY.
func NewReviewToolHandler(repo *Repository, cfg *config.Config, log *slog.Logger) *ReviewToolHandler {
	keyHex, baseURL := "", ""
	maxResultBytes := 0
	if cfg != nil {
		keyHex = cfg.LLMProvider.EncryptionKey
		baseURL = cfg.GitHubSource.APIBaseURL
		maxResultBytes = agents.ToolResultMaxBytesFor(cfg.MCP, toolPRDiff)
	}
	key, err := hex.DecodeString(keyHex)
	if err != nil {
		if log != nil {
			log.Error("sources: invalid LLM_ENCRYPTION_KEY; review tool source app credentials are unreadable", "error", err)
		}
		key = nil
	}
	return &ReviewToolHandler{
		repo:       repo,
		links:      repo,
		key:        key,
		apiBaseURL: baseURL,
		minter:     githubapp.NewTokenMinter(baseURL, nil),
		newClient: func(baseURL, token string) *githubapp.Client {
			return githubapp.NewClient(baseURL, token, nil)
		},
		log:            log,
		maxResultBytes: maxResultBytes,
	}
}

// HandlesGitHubAppTool reports whether name belongs to this handler.
func (h *ReviewToolHandler) HandlesGitHubAppTool(name string) bool {
	return name == toolPRDiff || name == toolReviewSubmit
}

// MintSourceCredential mints a short-lived installation token for a verified
// source run. It is the runtime half of AgentCredentialRef: the trigger names
// the source and permissions, and this method resolves the App key, validates
// the repo allowlist and mints the scoped token. The token is returned to the
// caller and never persisted.
func (h *ReviewToolHandler) MintSourceCredential(ctx context.Context, projectID, sourceID, repo string, permissions map[string]string) (string, error) {
	projectUUID, err := uuid.Parse(strings.TrimSpace(projectID))
	if err != nil {
		return "", apperror.NewValidation("sources: credential: invalid project id")
	}
	sourceUUID, err := uuid.Parse(strings.TrimSpace(sourceID))
	if err != nil || sourceUUID == uuid.Nil {
		return "", apperror.NewValidation("sources: credential: invalid source id")
	}
	repo = strings.TrimSpace(repo)
	if repo == "" {
		return "", apperror.NewValidation("sources: credential: repo is required")
	}
	src, app, err := h.resolveRunSource(ctx, projectUUID, repo, sourceUUID.String())
	if err != nil {
		return "", err
	}
	installationID, err := strconv.ParseInt(*src.ExternalAccountID, 10, 64)
	if err != nil || installationID <= 0 {
		return "", fmt.Errorf("sources: github_app source %s has a non-numeric installation id", src.ID)
	}
	if len(h.key) == 0 {
		return "", ErrSourceEventNoCredentials
	}
	privateKey, err := OpenSourceBlob(h.key, app.PrivateKeyEncrypted)
	if err != nil {
		return "", ErrSourceEventNoCredentials
	}
	perms, err := normalizeCredentialPermissions(permissions)
	if err != nil {
		return "", err
	}
	return h.minter.MintInstallationToken(ctx, app.AppID, privateKey, installationID, []string{repo}, perms)
}

func normalizeCredentialPermissions(in map[string]string) (map[string]string, error) {
	allowed := map[string]struct{}{
		"contents": {}, "pull_requests": {}, "issues": {}, "checks": {},
	}
	out := make(map[string]string, len(in))
	for name, value := range in {
		if _, ok := allowed[name]; !ok {
			return nil, apperror.NewValidationf("sources: credential permission %q is not allowed", name)
		}
		switch value {
		case "read", "write":
		default:
			return nil, apperror.NewValidationf("sources: credential permission %q must be read or write", name)
		}
		out[name] = value
	}
	if len(out) == 0 {
		out["contents"] = "read"
	}
	return out, nil
}

// ExecuteGitHubAppTool resolves the repo's github_app source, mints a token
// scoped to that repo, and runs the review tool.
//
// The run's sourceId, when the agent executor injected it from TriggerMetadata,
// takes precedence and is validated against this project and repo. Without it,
// resolution falls back to the (project, repo) allowlist and fails closed on
// zero or multiple candidates instead of guessing (#579).
func (h *ReviewToolHandler) ExecuteGitHubAppTool(ctx context.Context, projectID, toolName string, args map[string]any) (*mcp.ToolResult, error) {
	if !h.HandlesGitHubAppTool(toolName) {
		return nil, apperror.NewValidationf("sources: unsupported review tool %q", toolName)
	}
	projectUUID, err := uuid.Parse(projectID)
	if err != nil {
		return nil, apperror.NewValidation("sources: review tool: invalid project id")
	}
	repo := stringArg(args, "repo")
	if repo == "" {
		return nil, apperror.NewValidation("sources: review tool: repo is required")
	}
	if err := validateReviewSubject(ctx, toolName, repo, args); err != nil {
		return nil, err
	}
	resolved, err := h.resolveSource(ctx, projectUUID, repo)
	if err != nil {
		return nil, err
	}
	src, app := resolved.source, resolved.app
	installationID, err := strconv.ParseInt(*src.ExternalAccountID, 10, 64)
	if err != nil || installationID <= 0 {
		return nil, fmt.Errorf("sources: github_app source %s has a non-numeric installation id %q; cannot mint a token",
			src.ID, *src.ExternalAccountID)
	}
	if len(h.key) == 0 {
		return nil, ErrSourceEventNoCredentials
	}
	privateKey, err := OpenSourceBlob(h.key, app.PrivateKeyEncrypted)
	if err != nil {
		return nil, ErrSourceEventNoCredentials
	}
	token, err := h.minter.MintInstallationToken(ctx, app.AppID, privateKey, installationID, []string{repo},
		map[string]string{
			"contents":      "read",
			"pull_requests": "write",
			"issues":        "write",
			"checks":        "write",
		})
	if err != nil {
		return nil, err
	}
	client := h.newClient(h.apiBaseURL, token)

	switch toolName {
	case toolPRDiff:
		return h.executePRDiff(ctx, client, projectID, repo, resolved, args)
	case toolReviewSubmit:
		return h.executeReviewSubmit(ctx, client, projectID, repo, resolved, args)
	default:
		return nil, apperror.NewValidationf("sources: unsupported review tool %q", toolName)
	}
}

// resolveSource maps a repo to its github_app source. The run's sourceId wins
// when the dispatch context carries one; only without it does the project repo
// allowlist act as the fallback.
//
// The sourceId path never falls back to another source: a run whose own source
// cannot serve its repo is a misconfiguration, and guessing could post a review
// through the wrong App. The fallback requires exactly one allowlist match,
// except that a repo allowlisted by several sources is narrowed to the single
// source with a pull_request trigger (see uniqueReviewOwner); zero or several
// such owners fail closed naming what was found.
func (h *ReviewToolHandler) resolveSource(ctx context.Context, projectID uuid.UUID, repo string) (*resolvedReviewSource, error) {
	// Prefer the dispatcher-persisted subject's source over the run metadata
	// sourceId, which is model-settable on spawned runs.
	if subject, ok := mcp.RunSubjectFromContext(ctx); ok && subject.SourceID != "" {
		src, app, err := h.resolveRunSource(ctx, projectID, repo, subject.SourceID)
		if err != nil {
			return nil, err
		}
		return &resolvedReviewSource{source: src, app: app, selection: sourceSelectionRunSubject}, nil
	}
	if sourceID := mcp.RunSourceIDFromContext(ctx); sourceID != "" {
		src, app, err := h.resolveRunSource(ctx, projectID, repo, sourceID)
		if err != nil {
			return nil, err
		}
		return &resolvedReviewSource{source: src, app: app, selection: sourceSelectionRunMetadata}, nil
	}
	candidates, err := h.repo.FindGitHubAppSourcesForRepo(ctx, projectID, repo)
	if err != nil {
		return nil, fmt.Errorf("sources: resolve github_app source for %s: %w", repo, err)
	}
	var chosen Source
	selection := sourceSelectionAllowlist
	switch len(candidates) {
	case 0:
		return nil, apperror.NewValidationf("sources: no github_app source allows repo %s in this project", repo)
	case 1:
		chosen = candidates[0]
	default:
		owner, reason, err := h.uniqueReviewOwner(ctx, projectID, repo, candidates)
		if err != nil {
			return nil, err
		}
		if owner == nil {
			return nil, apperror.NewValidationf("sources: repo %s is allowlisted by %d github_app sources in this project (%s); %s; refusing to guess (pass the run metadata sourceId to name the source a review should use)",
				repo, len(candidates), namedSourceCandidates(candidates), reason)
		}
		chosen, selection = *owner, sourceSelectionReviewTrigger
	}
	app, err := h.resolveSourceApp(ctx, &chosen)
	if err != nil {
		return nil, err
	}
	return &resolvedReviewSource{source: &chosen, app: app, selection: selection}, nil
}

// uniqueReviewOwner narrows an ambiguous allowlist match to the one source
// whose review tooling is enabled: it carries a pull_request trigger. That is
// the only server-side signal that says which App reviews pull requests, and a
// manual/queue run carries no source provenance of its own, so without this a
// project with both a "coding" and a "review" App on one repo could never run
// an operator-initiated review (#1029).
//
// The rule only breaks a tie. Zero owners (no source is review-enabled) or
// several owners still fail closed with a reason, because guessing could post a
// review through the wrong App. A nil owner with a nil error means "ambiguous".
func (h *ReviewToolHandler) uniqueReviewOwner(ctx context.Context, projectID uuid.UUID, repo string, candidates []Source) (*Source, string, error) {
	owners := make([]Source, 0, len(candidates))
	for _, candidate := range candidates {
		triggers, err := h.repo.ListSourceTriggers(ctx, projectID, candidate.ID)
		if err != nil {
			return nil, "", fmt.Errorf("sources: list triggers for github_app source %s: %w", sourceLabel(&candidate), err)
		}
		if triggersServePullRequests(triggers) {
			owners = append(owners, candidate)
		}
	}
	switch len(owners) {
	case 1:
		if h.log != nil {
			h.log.Info("sources: review tool resolved an ambiguous repo to its pull_request source",
				"repo", repo, "source", sourceLabel(&owners[0]))
		}
		return &owners[0], "", nil
	case 0:
		return nil, "none of them has a pull_request trigger", nil
	default:
		return nil, fmt.Sprintf("%d of them have a pull_request trigger (%s)", len(owners), namedSourceCandidates(owners)), nil
	}
}

// resolveRunSource loads the run's own source inside the project and validates
// that it can serve repo. Every mismatch fails closed naming the source and the
// reason; there is deliberately no fallback to the allowlist scan.
func (h *ReviewToolHandler) resolveRunSource(ctx context.Context, projectID uuid.UUID, repo, sourceID string) (*Source, *SourceApp, error) {
	id, err := uuid.Parse(sourceID)
	if err != nil {
		return nil, nil, fmt.Errorf("sources: run sourceId %q is not a valid source id", sourceID)
	}
	src, err := h.repo.GetByID(ctx, id, projectID)
	if err != nil {
		return nil, nil, fmt.Errorf("sources: run sourceId %s is not a source in this project: %w", id, err)
	}
	if src.Provider != ProviderTypeGitHubApp {
		return nil, nil, fmt.Errorf("sources: run sourceId %s is a %s source, not github_app", sourceLabel(src), src.Provider)
	}
	if src.Status == SourceStatusDisabled {
		return nil, nil, fmt.Errorf("sources: run sourceId %s is disabled", sourceLabel(src))
	}
	if !repoAllowed(src.Config, repo) {
		return nil, nil, fmt.Errorf("sources: run sourceId %s does not allow repo %s", sourceLabel(src), repo)
	}
	app, err := h.resolveSourceApp(ctx, src)
	if err != nil {
		return nil, nil, err
	}
	return src, app, nil
}

// resolveSourceApp validates the source's App/installation binding and loads
// the sealed key row. The cause is wrapped so the operator log keeps the DB
// error while the agent-facing text stays readable.
func (h *ReviewToolHandler) resolveSourceApp(ctx context.Context, src *Source) (*SourceApp, error) {
	if src.AppID == nil {
		return nil, fmt.Errorf("sources: github_app source %s has no app", sourceLabel(src))
	}
	if src.ExternalAccountID == nil || strings.TrimSpace(*src.ExternalAccountID) == "" {
		return nil, fmt.Errorf("sources: github_app source %s has no installation id", sourceLabel(src))
	}
	app, err := h.repo.FindSourceAppByID(ctx, *src.AppID)
	if err != nil {
		return nil, fmt.Errorf("sources: github_app source %s references an unreadable app: %w", sourceLabel(src), err)
	}
	return app, nil
}

// sourceLabel renders a source id with its display name for diagnostics.
func sourceLabel(src *Source) string {
	if name := strings.TrimSpace(src.DisplayName); name != "" {
		return fmt.Sprintf("%s (%s)", src.ID, name)
	}
	return src.ID.String()
}

// namedSourceCandidates renders the ambiguity error's source ids/names.
func namedSourceCandidates(candidates []Source) string {
	parts := make([]string, 0, len(candidates))
	for _, src := range candidates {
		if name := strings.TrimSpace(src.DisplayName); name != "" {
			parts = append(parts, fmt.Sprintf("%s (%s)", src.ID, name))
			continue
		}
		parts = append(parts, src.ID.String())
	}
	return strings.Join(parts, ", ")
}

func validateReviewSubject(ctx context.Context, toolName, repo string, args map[string]any) error {
	subject, ok := mcp.RunSubjectFromContext(ctx)
	if !ok {
		return nil
	}
	if !strings.EqualFold(repo, subject.Repo) {
		return apperror.NewValidationf("github app tool: repo %q does not match the triggering subject %q", repo, subject.Repo)
	}
	if head := stringArg(args, "head_sha"); head != "" && head != subject.HeadSHA {
		return apperror.NewValidationf("github app tool: head_sha %q does not match the triggering subject %q", head, subject.HeadSHA)
	}
	if number, ok := intArg(args, "number"); ok && number != subject.PRNumber {
		return apperror.NewValidationf("github app tool: PR number %d does not match the triggering subject #%d", number, subject.PRNumber)
	}
	return nil
}

// executePRDiff reads the diff of the reviewed object. A pull request number
// (from the call or the run's verified subject) selects the pull request diff,
// which is what evidence is keyed on; without one it serves the commit's
// first-parent diff for context only (#1022).
func (h *ReviewToolHandler) executePRDiff(ctx context.Context, client *githubapp.Client, projectID, repo string, resolved *resolvedReviewSource, args map[string]any) (*mcp.ToolResult, error) {
	headSHA := stringArg(args, "head_sha")
	if headSHA == "" {
		return nil, apperror.NewValidation("github app tool: head_sha is required")
	}
	if !validCommitSHA(headSHA) {
		return nil, apperror.NewValidationf("github app tool: head_sha %q is not a commit SHA (40 lowercase hex)", headSHA)
	}
	selection, err := diffSelection(args)
	if err != nil {
		return nil, err
	}
	contentRange, err := contentRangeArgs(args)
	if err != nil {
		return nil, err
	}
	if contentRange.set && selection == nil {
		return nil, apperror.NewValidation("github app tool: offset and limit read one file through the contents API and require path=<file> naming exactly one changed file")
	}
	// list_files is the reader's way out of a truncated payload: truncation
	// reaches the model only as text (the agent harness drops structuredContent),
	// so a cut read must be able to enumerate the changed files it never saw. A
	// listing is metadata, not content, so it is never evidence.
	listFiles := boolArg(args, "list_files")
	// An empty files list yields a nil selection (it selects nothing, meaning
	// "the whole diff"), but a caller that passed files: [] together with
	// list_files asked for two different things. Refuse the combination instead
	// of silently dropping one argument.
	if listFiles && (selection != nil || emptyFilesArg(args)) {
		return nil, apperror.NewValidation("github app tool: list_files cannot be combined with path or files; list the files first, then fetch one or more of them")
	}
	listOffset, _ := intArg(args, "list_offset")
	if listOffset != 0 && !listFiles {
		return nil, apperror.NewValidation("github app tool: list_offset requires list_files=true")
	}
	if listOffset < 0 {
		return nil, apperror.NewValidationf("github app tool: list_offset %d is negative", listOffset)
	}
	number, ok := intArg(args, "number")
	if !ok || number <= 0 {
		if subject, hasSubject := mcp.RunSubjectFromContext(ctx); hasSubject &&
			strings.EqualFold(subject.Repo, repo) && subject.HeadSHA == headSHA && subject.PRNumber > 0 {
			number, ok = subject.PRNumber, true
		}
	}
	if ok && number > 0 {
		return h.executePullRequestDiff(ctx, client, projectID, repo, resolved, number, headSHA, selection, listFiles, listOffset, contentRange)
	}
	if contentRange.set {
		return nil, apperror.NewValidation("github app tool: offset and limit read a pull request file through the contents API; pass the pull request number to use them")
	}
	return h.executeCommitDiff(ctx, client, repo, resolved, headSHA, selection, listFiles, listOffset)
}

// executePullRequestDiff reads GET /pulls/{number}/files, the diff of the
// reviewed object. A non-empty result is the evidence a verdict is allowed to
// name. An empty result is a genuinely unapprovable head: the tool returns a
// validation error (never an internal one) and moves the review gate to a
// terminal state instead of leaving it pending forever.
//
// The rendered result is bounded and truncation is machine-readable
// (truncated/truncatedFiles/complete). A truncated read records no whole-diff
// evidence, so it cannot authorize github-review-submit (#1006); the agent
// finishes a large change with the path/files selection, which records per-file
// evidence, and submit accepts the union once every changed file is read in full.
func (h *ReviewToolHandler) executePullRequestDiff(ctx context.Context, client *githubapp.Client, projectID, repo string, resolved *resolvedReviewSource, number int, headSHA string, selection map[string]struct{}, listFiles bool, listOffset int, contentRange contentRange) (*mcp.ToolResult, error) {
	state, err := client.GetPullRequest(ctx, repo, number)
	if err != nil {
		return nil, err
	}
	if state.HeadSHA != headSHA {
		return nil, apperror.NewValidationf("github app tool: PR %s#%d head is %s, not the requested %s; fetch the diff for the live head",
			repo, number, state.HeadSHA, headSHA)
	}
	files, err := client.ListPullRequestFiles(ctx, repo, number)
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		if reason, evidence, ok := h.ancestryOnlyMergeBack(ctx, client, repo, state, headSHA); ok {
			h.markHeadAncestryOnly(ctx, client, projectID, repo, number, headSHA, evidence, reason)
			text := fmt.Sprintf("pull request %s#%d at %s has no changed files: %s. There is nothing to review; the reviewed check has been published as approved for this head, so do not submit a verdict.", repo, number, headSHA, reason)
			if attribution := resolved.attribution(); attribution != "" {
				text += "\nsource: " + attribution
			}
			return &mcp.ToolResult{
				Content: []mcp.ContentBlock{{Type: "text", Text: text}},
				StructuredContent: resolved.fields(map[string]any{
					"repo": repo, "number": number, "headSha": headSHA,
					"changedFiles": 0, "ancestryOnly": true, "reviewed": ReviewGateAncestryOnly,
				}),
			}, nil
		}
		reason := fmt.Sprintf("pull request %s#%d has no changed files at head %s; there is nothing to review and no verdict can be recorded for this head",
			repo, number, headSHA)
		h.markHeadUnapprovable(ctx, client, projectID, repo, number, headSHA, reason)
		return nil, apperror.NewValidationf("github app tool: %s", reason)
	}
	if listFiles {
		if listOffset >= len(files) {
			return nil, apperror.NewValidationf("github app tool: list_offset %d is past the last of %d changed files", listOffset, len(files))
		}
		return h.fileListResult(headSHA, files, len(files) >= githubPRFileListCap, listOffset, resolved)
	}

	// A changed file whose patch GitHub withheld or that no selection can render
	// still exists at this head. When the caller selects it by path, read its body
	// from the contents API: that is the only read that can show a large added
	// file's content, and without it such a pull request could never be approved
	// (#1821). The contents read is deliberately per-file: a hidden fetch for
	// every withheld file in an unfiltered read would spend the payload on content
	// the caller did not ask for.
	if selection != nil {
		if blocked := withheldRemovingSelection(files, selection, h.diffTextBudget()); len(blocked) > 0 {
			return nil, apperror.NewValidationf("github app tool: %s removes lines but GitHub returned no patch this tool can render. The contents-API fallback reads only the reviewed head, which contains no trace of the removed lines, so no read here can certify the change; split the change so each patch is returned, then review the new head", summarizedNames(blocked))
		}
		fallback := contentFallbackFiles(files, selection, h.diffTextBudget())
		switch {
		case len(fallback) > 1 || (len(fallback) == 1 && len(selection) > 1):
			return nil, apperror.NewValidationf("github app tool: %s has no patch GitHub returns, so it is read through the contents API; read it on its own with github-pr-diff path=%q (add offset=<byte> to continue a file larger than the result budget), then read the other selected files separately", summarizedFiles(fallback), fallback[0].Filename)
		case len(fallback) == 1:
			return h.executeFileContentRead(ctx, client, repo, number, headSHA, fallback[0], contentRange, resolved)
		}
		if contentRange.set {
			return nil, apperror.NewValidationf("github app tool: offset and limit read a file through the contents API and apply only to a file GitHub returned no renderable patch for; %s can be read with path/files as usual", summarizedNames(selectionNames(files, selection)))
		}
	}

	title := strings.TrimSpace(state.Title)
	header := fmt.Sprintf("pull request %s#%d at %s", repo, number, headSHA)
	if title != "" {
		// The title is author-controlled and lands in model-visible text, so it is
		// neutralised like a filename and bounded so it cannot forge a marker line
		// or spend the diff budget (#1037 review).
		header += "\n" + truncateUTF8(sanitizeDiffPath(title), maxDiffTitleBytes)
	}
	if attribution := resolved.attribution(); attribution != "" {
		header += "\nsource: " + attribution
	}
	rendered, result, err := h.renderBounded(ctx, headSHA, header, files, selection, len(files) >= githubPRFileListCap, resolved)
	if err != nil {
		return nil, err
	}
	for _, filename := range rendered.completeFiles {
		mcp.MarkRunEvidence(ctx, diffFileEvidenceKey(repo, number, headSHA, filename))
	}
	// Record that this run saw the whole diff for this pull request. A truncated
	// or filtered read records per-file evidence at most, so submit can still be
	// reached once the run reads the remaining files, but never on a half-read
	// diff.
	if rendered.complete {
		mcp.MarkRunEvidence(ctx, diffEvidenceKey(repo, number, headSHA))
	}
	// renderBounded attached the source attribution and measured the result with
	// it, so nothing here may grow the payload past the executor's bound (#1124).
	return result, nil
}

// executeCommitDiff serves one commit's first-parent diff for context. It never
// records review evidence: the verified object is the pull request, and a merge
// commit's first-parent diff can be empty while the PR is large. An empty
// commit diff is a validation error, not a successful empty tool result.
func (h *ReviewToolHandler) executeCommitDiff(ctx context.Context, client *githubapp.Client, repo string, resolved *resolvedReviewSource, headSHA string, selection map[string]struct{}, listFiles bool, listOffset int) (*mcp.ToolResult, error) {
	diff, err := client.GetCommit(ctx, repo, headSHA)
	if err != nil {
		return nil, err
	}
	if len(diff.Files) == 0 {
		return nil, apperror.NewValidationf("github app tool: commit %s has an empty diff (its tree matches its first parent); pass the pull request number to read the reviewed pull request's diff",
			headSHA)
	}
	if listFiles {
		if listOffset >= len(diff.Files) {
			return nil, apperror.NewValidationf("github app tool: list_offset %d is past the last of %d changed files", listOffset, len(diff.Files))
		}
		return h.fileListResult(diff.SHA, diff.Files, len(diff.Files) >= githubCommitFileListCap, listOffset, resolved)
	}
	header := fmt.Sprintf("commit %s\n%s", diff.SHA, truncateUTF8(strings.TrimSpace(diff.Message), maxDiffMessageBytes))
	if attribution := resolved.attribution(); attribution != "" {
		header += "\nsource: " + attribution
	}
	_, result, err := h.renderBounded(ctx, diff.SHA, header, diff.Files, selection, len(diff.Files) >= githubCommitFileListCap, resolved)
	if err != nil {
		return nil, err
	}
	// renderBounded attached the source attribution and measured the result with
	// it, so nothing here may grow the payload past the executor's bound (#1124).
	return result, nil
}

// contentRange is the optional byte range of a file read through the repository
// contents API. It is only meaningful with a single path selection of a file
// whose diff patch GitHub withheld or that no selection can render.
type contentRange struct {
	offset int
	limit  int
	set    bool
}

// contentRangeArgs parses the optional offset/limit arguments. They read a byte
// range: a withheld file can be far larger than one tool result, and the reader
// continues it with the offset the previous read names.
func contentRangeArgs(args map[string]any) (contentRange, error) {
	offset, hasOffset := intArg(args, "offset")
	limit, hasLimit := intArg(args, "limit")
	if !hasOffset && !hasLimit {
		return contentRange{}, nil
	}
	if hasOffset && offset < 0 {
		return contentRange{}, apperror.NewValidationf("github app tool: offset %d is negative", offset)
	}
	if hasLimit && limit <= 0 {
		return contentRange{}, apperror.NewValidationf("github app tool: limit %d must be a positive byte count", limit)
	}
	return contentRange{offset: offset, limit: limit, set: true}, nil
}

// contentFallbackFiles reports the selected files that provably carry content
// yet have no patch this tool can render: GitHub withheld it (a diff over its
// patch-size limit) or the patch alone exceeds the whole-result budget. A
// removal has no body at the reviewed head and a content-free file has nothing
// to read, so neither is a contents-API read. A non-removal that deletes lines
// is excluded too: the contents API can only return the reviewed head, which
// contains no trace of the removed lines, so it must not certify such a file
// (see withheldRemovingContent).
func contentFallbackFiles(files []githubapp.CommitFile, selection map[string]struct{}, wholeBudget int) []githubapp.CommitFile {
	out := make([]githubapp.CommitFile, 0, len(selection))
	for _, file := range files {
		if _, ok := selection[file.Filename]; !ok {
			continue
		}
		if file.Status == "removed" || diffContentFree(file) || withheldRemovingContent(file, wholeBudget) {
			continue
		}
		if !patchWithheld(file) && diffPatchRenderable(file, wholeBudget) {
			continue
		}
		out = append(out, file)
	}
	return out
}

// withheldRemovingSelection names the selected files whose withheld or
// unrenderable patch also deletes lines. The contents API can only return the
// reviewed head, so no read here can show the removed lines; these files must be
// split so their patch is returned instead.
func withheldRemovingSelection(files []githubapp.CommitFile, selection map[string]struct{}, wholeBudget int) []string {
	names := make([]string, 0)
	for _, file := range files {
		if _, ok := selection[file.Filename]; !ok {
			continue
		}
		if withheldRemovingContent(file, wholeBudget) {
			names = append(names, file.Filename)
		}
	}
	return names
}

// selectionNames names the selected changed files in listing order, for a
// validation error.
func selectionNames(files []githubapp.CommitFile, selection map[string]struct{}) []string {
	names := make([]string, 0, len(selection))
	for _, file := range files {
		if _, ok := selection[file.Filename]; ok {
			names = append(names, file.Filename)
		}
	}
	return names
}

// executeFileContentRead renders one changed file's body through the repository
// contents API. GitHub omits the `patch` of a diff over its patch-size limit, and
// no selection can render a patch larger than the whole-result budget, so before
// this a large added file (a generated catalog snapshot, a long skill document)
// was unreadable and its pull request could never be approved (#1821).
//
// The body is rendered in byte ranges that fit the result budget. Each range is
// recorded as coverage for the file, and the per-file evidence key is marked only
// once the recorded ranges cover the whole body, so a partial read can never be
// certified as complete. A file larger than the read bound, or one whose bytes
// are not text, is refused: no read here can show it, so no verdict may name it.
func (h *ReviewToolHandler) executeFileContentRead(ctx context.Context, client *githubapp.Client, repo string, number int, headSHA string, file githubapp.CommitFile, rng contentRange, resolved *resolvedReviewSource) (*mcp.ToolResult, error) {
	name := sanitizeDiffPath(file.Filename)
	bodyKey := "githubapp:file-body:" + repo + "\x00" + headSHA + "\x00" + file.Filename
	data, cached := mcp.RunCachedFileBody(ctx, bodyKey)
	if !cached {
		content, err := client.GetFileContent(ctx, repo, file.Filename, headSHA)
		if err != nil {
			return nil, fmt.Errorf("github app tool: read %s at %s through the contents API: %w", name, headSHA, err)
		}
		if content == nil {
			return nil, apperror.NewValidationf("github app tool: the contents API returned nothing for %s at %s", name, headSHA)
		}
		if content.TooLarge {
			return nil, apperror.NewValidationf("github app tool: %s at %s is larger than this tool's file read bound, so no read here can return it and no verdict can be recorded from it; split the file or review a smaller change", name, headSHA)
		}
		data = content.Data
		if len(data) == 0 {
			return nil, apperror.NewValidationf("github app tool: %s at %s is empty at the reviewed head; there is no content to read", name, headSHA)
		}
		if !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
			return nil, apperror.NewValidationf("github app tool: GitHub withheld the patch for %s and its body is not text (binary content), so it cannot be read as a reviewable file here", name)
		}
		mcp.CacheRunFileBody(ctx, bodyKey, data)
	}
	size := len(data)
	start := rng.offset
	if start >= size {
		return nil, apperror.NewValidationf("github app tool: offset %d is at or past the end of %s (%d bytes)", start, name, size)
	}
	chunk := h.diffTextBudget() - contentReadHeaderReserve
	if chunk < minContentChunkBytes {
		chunk = minContentChunkBytes
	}
	if rng.set && rng.limit > 0 && rng.limit < chunk {
		chunk = rng.limit
	}
	textLimit := h.diffTextBudget()
	key := diffFileEvidenceKey(repo, number, headSHA, file.Filename)

	var result *mcp.ToolResult
	var end int
	for attempt := 0; attempt < 8; attempt++ {
		end = start + chunk
		if end > size {
			end = size
		}
		// Never emit a slice that ends inside a multibyte rune: this is display
		// only (coverage stays exact, and the next offset continues from the same
		// byte), but a stranded continuation byte renders as mojibake (#1891).
		end = utf8BackoffEnd(data, start, end)
		text := contentReadText(repo, number, headSHA, name, file, data, start, end, resolved)
		candidate := contentReadResult(headSHA, file.Filename, start, end, size, text, resolved)
		over := len(text) - textLimit
		if h.maxResultBytes > 0 {
			if raw, marshalErr := json.Marshal(candidate); marshalErr == nil && len(raw) > h.maxResultBytes {
				if shrink := len(raw) - h.maxResultBytes + maxResultEnvelopeBytes; shrink > over {
					over = shrink
				}
			}
		}
		if over <= 0 {
			result = candidate
			break
		}
		if chunk-over < minContentChunkBytes {
			break
		}
		chunk -= over + 64
	}
	if result == nil {
		return nil, apperror.NewValidationf("github app tool: the configured result bound cannot fit a readable slice of %s (%d bytes); raise the MCP tool result bound for %s", name, size, toolPRDiff)
	}

	mcp.MarkRunEvidenceRange(ctx, key, start, end)
	fileComplete := start == 0 && end == size
	if !fileComplete && mcp.RunHasEvidenceCoverage(ctx, key, size) {
		fileComplete = true
	}
	if fileComplete {
		mcp.MarkRunEvidence(ctx, key)
	}
	result.StructuredContent["fileComplete"] = fileComplete
	return result, nil
}

// contentReadText renders the model-visible text of one contents-API slice,
// including the offset that continues a file larger than the result budget.
func contentReadText(repo string, number int, headSHA, name string, file githubapp.CommitFile, data []byte, start, end int, resolved *resolvedReviewSource) string {
	var b strings.Builder
	fmt.Fprintf(&b, "pull request %s#%d at %s\nfile %s (%s, +%d/-%d): GitHub returned no patch for this file, so this is its body through the contents API\n", repo, number, headSHA, name, file.Status, file.Additions, file.Deletions)
	if start > 0 || end < len(data) {
		fmt.Fprintf(&b, "bytes [%d,%d) of %d\n", start, end, len(data))
	} else {
		fmt.Fprintf(&b, "the whole file (%d bytes)\n", len(data))
	}
	if attribution := resolved.attribution(); attribution != "" {
		fmt.Fprintf(&b, "source: %s\n", attribution)
	}
	b.WriteString("\n")
	b.Write(data[start:end])
	b.WriteString("\n")
	if end < len(data) {
		fmt.Fprintf(&b, "\n… read %d of %d bytes of %s. Call github-pr-diff again with path=%q and offset=%d to continue; the file counts as read only once every byte range has been returned.\n", end, len(data), name, name, end)
	}
	return b.String()
}

// contentReadResult builds the tool result for one contents-API slice. The
// structured flags describe this payload; fileComplete (set by the caller after
// the coverage union is checked) describes the file.
func contentReadResult(headSHA, filename string, start, end, size int, text string, resolved *resolvedReviewSource) *mcp.ToolResult {
	complete := start == 0 && end == size
	return withResolvedSource(&mcp.ToolResult{
		Content: []mcp.ContentBlock{{Type: "text", Text: text}},
		StructuredContent: map[string]any{
			"sha":         headSHA,
			"files":       1,
			"file":        filename,
			"contentRead": true,
			"partial":     true,
			"size":        size,
			"offset":      start,
			"end":         end,
			"complete":    complete,
			"truncated":   end < size,
		},
	}, resolved)
}

// fileListResult renders the changed paths of the reviewed object with no patch
// text. The agent harness hands the model only a tool result's text content
// (structuredContent is dropped), so a reviewer given a cut payload cannot learn
// from truncatedFiles which files it never saw. This is the in-band way out: list
// every changed path, then re-fetch the missing ones by name. A listing is
// metadata, so it records no evidence and cannot authorize a verdict.
//
// The listing is numbered and resumable with list_offset: GitHub caps a pull
// request at 3000 files and a deep path can be long, so a cut listing must not be
// a dead end -- the page ends with the offset that continues it. A page that
// cannot render even one entry is a validation error naming the configured
// bound, never a resume line naming the offset it started from (which would
// loop forever).
func (h *ReviewToolHandler) fileListResult(sha string, files []githubapp.CommitFile, listingCapped bool, offset int, resolved *resolvedReviewSource) (*mcp.ToolResult, error) {
	build := func(budget int) (*mcp.ToolResult, int) {
		var b strings.Builder
		fmt.Fprintf(&b, "changed files of %s (%d total", sha, len(files))
		if offset > 0 {
			fmt.Fprintf(&b, ", from #%d", offset+1)
		}
		b.WriteString(")\n")
		if attribution := resolved.attribution(); attribution != "" {
			fmt.Fprintf(&b, "source: %s\n", attribution)
		}
		last := offset
		exactPaths := make(map[string]string)
		for i := offset; i < len(files); i++ {
			name := sanitizeDiffPath(files[i].Filename)
			cut := len(name) > maxListedPathBytes
			if cut {
				// A path is PR-controlled and can be thousands of bytes. Mark the cut
				// so the reader never mistakes the text for a usable path argument,
				// and carry the exact name for MCP clients in structuredContent.
				name = truncateUTF8(name, maxListedPathBytes) + "…"
			}
			line := fmt.Sprintf("%d\t%s (%s, +%d/-%d)\n", i+1, name, files[i].Status, files[i].Additions, files[i].Deletions)
			// Keep room for the resume line: a page that fills the budget exactly
			// would otherwise cut the offset that continues it.
			if budget > 0 && b.Len()+len(line)+maxListResumeBytes > budget {
				break
			}
			b.WriteString(line)
			if cut && len(files[i].Filename) <= maxExactListedPathBytes {
				exactPaths[strconv.Itoa(i+1)] = files[i].Filename
			}
			last = i + 1
		}
		if listingCapped {
			fmt.Fprintf(&b, "… warning: the change lists %d changed files (GitHub's listing cap); files beyond it were not returned.\n", len(files))
		}
		if last < len(files) {
			fmt.Fprintf(&b, "… listing truncated at #%d of %d; call github-pr-diff again with list_offset=%d to continue\n", last, len(files), last)
		}
		// The paths live in the text only: a parallel structured copy would double
		// the payload for a field the reviewer model never sees (the harness
		// forwards text content only). The exception is a path too long for its
		// text line: its exact name has no other home, so it is carried here.
		structured := map[string]any{
			"sha":           sha,
			"files":         len(files),
			"listing":       true,
			"listingCapped": listingCapped,
			"offset":        offset,
			"lastOffset":    last,
		}
		if len(exactPaths) > 0 {
			structured["exactPaths"] = exactPaths
		}
		return withResolvedSource(&mcp.ToolResult{
			Content:           []mcp.ContentBlock{{Type: "text", Text: b.String()}},
			StructuredContent: structured,
		}, resolved), last
	}
	budget := h.diffTextBudget()
	if h.maxResultBytes > 0 {
		budget -= maxResultEnvelopeBytes
	}
	if budget < 1 {
		budget = 1
	}
	result, last := build(budget)
	if h.maxResultBytes <= 0 {
		return listingPage(result, last, offset, len(files), h.maxResultBytes)
	}
	// Measure the marshalled result, exactly as renderBounded does for a diff: a
	// listing is the one payload whose size is proportional to the number of
	// changed files, so trimming by an estimated envelope is not enough.
	for attempt := 0; attempt < 4; attempt++ {
		raw, err := json.Marshal(result)
		if err != nil || len(raw) <= h.maxResultBytes {
			break
		}
		budget -= len(raw) - h.maxResultBytes + 64
		if budget < 1 {
			budget = 1
		}
		result, last = build(budget)
	}
	return listingPage(result, last, offset, len(files), h.maxResultBytes)
}

// listingPage guards the two ways a listing page can fail to serve its reader:
// it can name the offset it started from (no progress, so a resume loops
// forever), or it can still exceed the executor's bound after the shrink loop
// ran out of attempts (header and resume line alone can be that large). Both are
// a configured bound this tool cannot work within, so they are reported as a
// validation error instead of a page the model cannot act on.
func listingPage(result *mcp.ToolResult, last, offset, total, maxResultBytes int) (*mcp.ToolResult, error) {
	if last == offset && offset < total {
		return nil, apperror.NewValidationf("github app tool: the configured MCP tool result bound (%d bytes) cannot fit one changed-file listing entry; raise the bound for %s or read the diff with path/files", maxResultBytes, toolPRDiff)
	}
	if maxResultBytes > 0 {
		raw, err := json.Marshal(result)
		if err == nil && len(raw) > maxResultBytes {
			return nil, apperror.NewValidationf("github app tool: the configured MCP tool result bound (%d bytes) cannot fit a changed-file listing page; raise the bound for %s or read the diff with path/files", maxResultBytes, toolPRDiff)
		}
	}
	return result, nil
}

// renderBounded renders files under this tool's caps and, when the executor's
// per-result bound is known, shrinks the text until the marshalled result fits
// it. The executor bounds a tool result before the model sees it, so a payload
// that passes this tool's caps but exceeds that bound would reach the model cut
// while this run had already recorded evidence for it -- the same
// truncated-verdict failure through a different cap (#1006). Re-rendering
// recomputes which files are complete, so evidence is only recorded for content
// the model received in full.
//
// The resolved-source attribution is attached here, before the result is
// marshalled for measurement, so the loop measures the payload that is actually
// returned. Adding the attribution after the measurement pushed a render that
// fit exactly up to the bound past it (#1124). The invariant follows: anything
// outside renderBounded must not grow the returned result. The in-band
// truncation trailer is added inside diffToolResult for the same reason: the loop
// measures it with the payload that carries it.
func (h *ReviewToolHandler) renderBounded(ctx context.Context, sha, header string, files []githubapp.CommitFile, selection map[string]struct{}, listingCapped bool, resolved *resolvedReviewSource) (*diffRender, *mcp.ToolResult, error) {
	// When the diff cap itself is the ceiling (no executor bound, or one wider
	// than maxDiffBytes), hold the trailer's bytes back from the diff text so
	// appending it cannot push the text past maxDiffBytes. A tighter configured
	// bound needs no reservation: the result is marshalled and shrunk with the
	// trailer already in it, so the loop measures the trailer exactly.
	wholeBudget := h.diffTextBudget()
	textBudget := wholeBudget
	if !h.hasTighterResultBound() {
		textBudget = wholeBudget - diffTruncationHintReserve
		if textBudget < 512 {
			textBudget = 512
		}
	}
	rendered, err := renderDiffFiles(sha, header, files, selection, textBudget, wholeBudget, listingCapped)
	if err != nil {
		return nil, nil, err
	}
	result := withResolvedSource(diffToolResult(sha, len(files), selection, rendered), resolved)
	if h.maxResultBytes <= 0 {
		return rendered, result, nil
	}
	for attempt := 0; attempt < 4; attempt++ {
		raw, marshalErr := json.Marshal(result)
		if marshalErr != nil || len(raw) <= h.maxResultBytes {
			break
		}
		textBudget -= len(raw) - h.maxResultBytes + maxResultEnvelopeBytes
		if textBudget < 512 {
			textBudget = 512
		}
		next, rerr := renderDiffFiles(sha, header, files, selection, textBudget, wholeBudget, listingCapped)
		if rerr != nil {
			break
		}
		rendered = next
		result = withResolvedSource(diffToolResult(sha, len(files), selection, next), resolved)
	}
	if raw, marshalErr := json.Marshal(result); marshalErr != nil || len(raw) > h.maxResultBytes {
		// The configured bound is too small to carry even the envelope. Never
		// claim a complete read (or record evidence) for a payload the model
		// cannot receive whole; the truncation flags stay honest instead.
		rendered.truncated = true
		rendered.complete = false
		rendered.truncatedFiles = append(rendered.truncatedFiles, rendered.completeFiles...)
		rendered.completeFiles = nil
		result = withResolvedSource(diffToolResult(sha, len(files), selection, rendered), resolved)
	}
	return rendered, result, nil
}

// hasTighterResultBound reports that the executor's per-result bound is below
// maxDiffBytes, so the marshalled result is measured against it and it, not the
// diff cap, is the ceiling. A bound at or above maxDiffBytes leaves the diff cap
// in charge.
func (h *ReviewToolHandler) hasTighterResultBound() bool {
	return h.maxResultBytes > 0 && h.maxResultBytes < maxDiffBytes
}

// diffTextBudget is the largest diff text this tool emits. It never exceeds
// maxDiffBytes and, when the executor's per-result bound is tighter, starts below
// it so the result envelope fits; renderBounded shrinks further and measures the
// marshalled result, since JSON escaping varies by content.
func (h *ReviewToolHandler) diffTextBudget() int {
	if h.hasTighterResultBound() {
		return h.maxResultBytes
	}
	return maxDiffBytes
}

// diffToolResult builds the agent-facing result from one render. truncatedFiles
// is always a slice so the schema type stays stable (an empty list, not null).
// A truncated render also carries the trailer in its text, because the agent
// harness forwards text content only: the structured truncation flags are a
// machine-readable convenience for MCP clients, not what the reviewer model sees.
func diffToolResult(sha string, fileCount int, selection map[string]struct{}, rendered *diffRender) *mcp.ToolResult {
	truncatedFiles := rendered.truncatedFiles
	if truncatedFiles == nil {
		truncatedFiles = []string{}
	}
	withheldFiles := rendered.withheldFiles
	if withheldFiles == nil {
		withheldFiles = []string{}
	}
	text := rendered.text
	if rendered.truncated {
		text += diffTruncationHint(rendered)
	}
	return &mcp.ToolResult{
		Content: []mcp.ContentBlock{{Type: "text", Text: text}},
		StructuredContent: map[string]any{
			"sha":            sha,
			"files":          fileCount,
			"rendered":       rendered.rendered,
			"complete":       rendered.complete,
			"truncated":      rendered.truncated,
			"truncatedFiles": truncatedFiles,
			"withheldFiles":  withheldFiles,
			"partial":        selection != nil,
		},
	}
}

// diffTruncationHint is the actionable trailer a cut payload carries in its
// text. It exists because the agent harness forwards a tool result's text
// content only (structuredContent is dropped), so `truncated` and
// `truncatedFiles` never reach the reviewer model: without this line a cut diff
// says only "diff truncated" and offers no way to find out what was left out
// (a live review failed exactly this way, looping on invented path arguments).
func diffTruncationHint(rendered *diffRender) string {
	var b strings.Builder
	b.WriteString("\n… the payload above is incomplete. ")
	names, shortened := hintFileNames(rendered.truncatedFiles)
	if names != "" {
		b.WriteString("Changed files not returned in full: ")
		b.WriteString(names)
		b.WriteString(". ")
	}
	b.WriteString("Call github-pr-diff with list_files=true to list every changed path, then re-fetch the missing ones with path=\"<file>\" or files=[...].")
	if shortened {
		// Echoing a cut path here would send the reader to an argument the tool
		// rejects; point at the listing, which marks a shortened entry and keeps
		// its exact name in structuredContent.exactPaths. Do not claim the text
		// above is exact: it is not, and a name can also contain control
		// characters that the listing sanitizes.
		b.WriteString(" A name above is shortened (…): the list_files listing marks shortened paths and carries each exact name in structuredContent.exactPaths.")
	}
	b.WriteString("\n")
	return b.String()
}

// hintFileNames bounds the names echoed into the truncation hint: a filename is
// PR-controlled, so a crafted one must not turn the hint into a payload of its
// own. shortened reports that a name was actually cut, so the caller only
// disclaims a displayed name when one really is shortened. Names merely omitted
// past the limit are counted in the text and do not set it.
func hintFileNames(names []string) (out string, shortened bool) {
	const (
		limit    = 8
		nameSize = 120
	)
	shown, more := names, 0
	if len(shown) > limit {
		shown, more = shown[:limit], len(shown)-limit
	}
	parts := make([]string, 0, len(shown))
	for _, name := range shown {
		clean := sanitizeDiffPath(name)
		if len(clean) > nameSize {
			shortened = true
			clean = truncateUTF8(clean, nameSize) + "…"
		}
		parts = append(parts, clean)
	}
	out = strings.Join(parts, ", ")
	if more > 0 {
		out += fmt.Sprintf(", … %d more", more)
	}
	return out, shortened
}

// diffSelection parses the optional path/files arguments. A selection makes the
// tool render only the named changed files, at the whole-result budget instead
// of the per-file one: that is how an agent reads past a truncation. Matching is
// exact (a leading ./ or / is ignored); a miss is a validation error naming the
// changed files rather than a silently empty diff.
func diffSelection(args map[string]any) (map[string]struct{}, error) {
	if args == nil {
		return nil, nil
	}
	selection := make(map[string]struct{})
	add := func(path string) {
		if path = normalizeDiffPath(path); path != "" {
			selection[path] = struct{}{}
		}
	}
	add(stringArg(args, "path"))
	switch files := args["files"].(type) {
	case nil:
	case []any:
		for _, value := range files {
			if path, ok := value.(string); ok {
				add(path)
			}
		}
	case []string:
		for _, path := range files {
			add(path)
		}
	default:
		return nil, apperror.NewValidation("github app tool: files must be an array of changed file paths")
	}
	if len(selection) == 0 {
		return nil, nil
	}
	return selection, nil
}

// emptyFilesArg reports that the caller passed the files argument but named no
// files in it. diffSelection treats that as "no selection", which would make
// list_files + files: [] silently lose the files argument; the caller must pick
// one mode.
func emptyFilesArg(args map[string]any) bool {
	switch files := args["files"].(type) {
	case []any:
		return len(files) == 0
	case []string:
		return len(files) == 0
	default:
		return false
	}
}

// normalizeDiffPath trims a path as GitHub reports it. Agents sometimes prefix a
// repository-relative path with ./ or /.
func normalizeDiffPath(path string) string {
	path = strings.TrimSpace(path)
	path = strings.TrimPrefix(path, "./")
	return strings.TrimPrefix(path, "/")
}

// sanitizeDiffPath neutralises control characters in a PR-controlled filename
// before it is interpolated into model-visible tool text, so a crafted filename
// cannot forge lines (for example a fake Reviewed-SHA marker) in the diff output.
// Structured content keeps the raw name; JSON escaping covers it there.
func sanitizeDiffPath(path string) string {
	return strings.Map(func(r rune) rune {
		if r == '\t' || r == '\n' || r == '\r' || r < 0x20 || r == 0x7f {
			return '?'
		}
		// Unicode line/paragraph separators and bidi/format controls are not
		// visible in a terminal but some renderers and tokenizers treat them as
		// line breaks or direction overrides, so a crafted name could still
		// reshape the model-visible text.
		switch r {
		case 0x200e, 0x200f, 0x2028, 0x2029:
			return '?'
		}
		if (r >= 0x202a && r <= 0x202e) || (r >= 0x2066 && r <= 0x2069) {
			return '?'
		}
		return r
	}, path)
}

// patchWithheld reports that GitHub returned no patch for a file whose content a
// reviewer cannot otherwise see. The API omits the patch for a binary file and
// for a diff over its patch-size limit. It also omits it for a pure path move or
// a mode-only change, which carry no line diff. A binary file reports
// additions/deletions of 0 (line counts are undefined for it), so those counts
// cannot separate it from a mode-only change; only a rename/copy with no changed
// lines is provably content-free. Everything else fails closed: a file whose
// bytes were never returned must never count as read (#1006).
func patchWithheld(file githubapp.CommitFile) bool {
	if file.Patch != "" {
		return false
	}
	switch file.Status {
	case "renamed", "copied":
		// A pure path move changed no content. A rename that also changed content
		// carries a patch, or at least a non-zero line count (a renamed binary that
		// also changed bytes reports 0/0 like a mode-only edit, so it is the one
		// residual ambiguity and is accepted only because nothing distinguishes it
		// from a content-free move in the API).
		return file.Additions != 0 || file.Deletions != 0
	default:
		return true
	}
}

// diffRender is the rendered, bounded form of one diff.
type diffRender struct {
	text string
	// rendered is the number of changed files whose header reached the payload.
	rendered int
	// truncated reports that the payload was cut (a patch or the whole result).
	truncated bool
	// truncatedFiles names every changed file whose returned content is
	// incomplete: cut mid-patch or not rendered at all. It never names a file
	// excluded by a path/files selection.
	truncatedFiles []string
	// withheldFiles names every changed file no re-read can produce: GitHub
	// withheld its patch (binary, mode-only, an empty file, or a diff over its
	// patch limit), or the patch alone exceeds the payload budget. It is reported
	// to the reader but never counted as read, and it does not block a verdict: a
	// single binary asset must not make every PR containing it unapprovable
	// (#1037 review).
	withheldFiles []string
	// completeFiles names the files whose full patch is in the payload.
	completeFiles []string
	// complete reports that this one call rendered every changed file in full,
	// which is the only thing that authorizes a verdict without per-file reads.
	complete bool
}

type diffSegment struct {
	filename string
	text     string
	complete bool
	// withheld reports that GitHub returned no patch for a file whose content the
	// reviewer cannot see (binary, a diff over the API's patch limit, or a
	// mode-only change). Re-reading the file cannot recover it, so it must never
	// count as read.
	withheld bool
}

// renderDiffFiles renders the changed files under the payload caps. textBudget
// is the hard ceiling on the returned text (already resolved against the
// executor's per-result bound). It is pure: the caller records evidence from
// completeFiles/complete, so a segment cut by the final size cap is never
// reported as fully read.
func renderDiffFiles(sha, header string, files []githubapp.CommitFile, selection map[string]struct{}, textBudget, wholeBudget int, fileListCapped bool) (*diffRender, error) {
	if selection != nil {
		present := make(map[string]struct{}, len(files))
		for _, file := range files {
			present[file.Filename] = struct{}{}
		}
		for path := range selection {
			if _, ok := present[path]; !ok {
				return nil, apperror.NewValidationf("github app tool: path %q is not among the changed files of %s (%s)", path, sha, summarizedFiles(files))
			}
		}
	}
	if textBudget < 1 {
		textBudget = 1
	}
	patchBudget := maxPatchBytes
	if selection != nil {
		// A file-filtered read spends the whole-result budget on the selected
		// files: the caller asked for them precisely because the unfiltered
		// payload was cut.
		patchBudget = textBudget
	}
	if patchBudget > textBudget {
		patchBudget = textBudget
	}
	prefix := header + "\n\n"
	if fileListCapped {
		// Put the warning at the top so the size cap cannot cut it.
		prefix += fmt.Sprintf("… warning: the change lists %d changed files (GitHub's listing cap); files beyond it were not returned.\n\n", len(files))
	}
	segments := make([]diffSegment, 0, len(files))
	total := len(prefix)
	for _, file := range files {
		if selection != nil {
			if _, ok := selection[file.Filename]; !ok {
				continue
			}
		}
		patch := file.Patch
		complete := true
		withheld := patchWithheld(file)
		unrenderable := !withheld && !diffPatchRenderable(file, wholeBudget)
		if withheld || unrenderable {
			// GitHub omits the patch for binary files, for diffs over its patch-size
			// limit, and for mode-only changes. A file that changed but whose content
			// was never returned cannot count as read (#1006). A patch no selection
			// can render (wholeBudget is the same measure the submit gate uses) is
			// equally unread, so both are reported as withheld content.
			complete = false
			withheld = true
		} else if len(patch) > patchBudget {
			patch = truncateUTF8(patch, patchBudget)
			complete = false
		}
		if withheld && file.Status == "removed" {
			// A deletion whose diff no read here can render contributes no body.
			// Its lines are the base revision, nothing is added, and emitting an
			// unrenderable patch would spend the budget every other file in the
			// change needs -- starving them into "truncated" and wedging the head
			// on files that are perfectly readable.
			patch = ""
		}
		name := sanitizeDiffPath(file.Filename)
		var b strings.Builder
		fmt.Fprintf(&b, "--- %s (%s, +%d/-%d)\n%s\n\n", name, file.Status, file.Additions, file.Deletions, patch)
		switch {
		case withheld && diffContentFree(file):
			fmt.Fprintf(&b, "… no diff body for %s: a mode-only edit, an empty file, or a binary GitHub cannot diff; there is no content to read\n\n", name)
		case withheld:
			// GitHub's patch limit, or a patch too large for this tool. For an
			// addition or a modification no read through this tool can show the
			// change, so name the remedy instead of inviting a loop. A deleted file
			// is different: the lines are the file at the base revision and nothing
			// was added, so it is reported as a gap rather than given a remedy a
			// removal cannot satisfy.
			if file.Status == "removed" {
				fmt.Fprintf(&b, "… patch unavailable for %s (%s, +%d/-%d): GitHub returned no patch for this deletion. The removed lines are the file at the base revision and no added content is hidden, so it is reported as a gap and does not refuse a verdict\n\n", name, file.Status, file.Additions, file.Deletions)
			} else if withheldRemovingContent(file, wholeBudget) {
				// The head body alone cannot show removed lines, so the contents
				// fallback must not be offered: it would certify a change nobody
				// saw. Name the only remedy that can return the patch.
				fmt.Fprintf(&b, "… patch unavailable for %s (%s, +%d/-%d): GitHub did not return a patch this tool can render and this file removes lines, so a contents-API read of the reviewed head cannot show them. Split the change so its patch is returned, then review the new head\n\n", name, file.Status, file.Additions, file.Deletions)
			} else {
				fmt.Fprintf(&b, "… patch unavailable for %s (%s, +%d/-%d): GitHub did not return a patch this tool can render. Call github-pr-diff with path=%q to read the whole file from the contents API (add offset=<byte> to continue a file larger than the result budget)\n\n", name, file.Status, file.Additions, file.Deletions, name)
			}
		case !complete && selection != nil:
			// Re-reading the same file cannot help: it alone exceeds the
			// payload budget, so say so instead of inviting a loop.
			fmt.Fprintf(&b, "… patch truncated for %s: this file alone exceeds the payload limit; treat the change as not fully reviewed\n\n", name)
		case !complete:
			fmt.Fprintf(&b, "… patch truncated for %s: re-fetch this file with github-pr-diff path=%q\n\n", name, name)
		}
		segments = append(segments, diffSegment{filename: file.Filename, text: b.String(), complete: complete, withheld: withheld})
		total += b.Len()
		if total >= textBudget {
			break
		}
	}

	var b strings.Builder
	b.WriteString(prefix)
	ends := make([]int, len(segments))
	for i, segment := range segments {
		b.WriteString(segment.text)
		ends[i] = b.Len()
	}
	text := b.String()
	kept := len(text)
	if kept > textBudget {
		trimmed := truncateUTF8(text, textBudget)
		text = trimmed + "\n… diff truncated\n"
		// The rune-boundary trim can drop a byte or two below textBudget; compare
		// segment ends against what was actually kept, not the nominal cap.
		kept = len(trimmed)
	}

	result := &diffRender{text: text, rendered: len(segments)}
	truncatedFiles := make([]string, 0)
	withheldFiles := make([]string, 0)
	rendered := make(map[string]struct{}, len(segments))
	for i, segment := range segments {
		rendered[segment.filename] = struct{}{}
		if segment.complete && ends[i] <= kept {
			result.completeFiles = append(result.completeFiles, segment.filename)
			continue
		}
		if segment.withheld {
			withheldFiles = append(withheldFiles, segment.filename)
			continue
		}
		result.truncated = true
		truncatedFiles = append(truncatedFiles, segment.filename)
	}
	for _, file := range files {
		if selection != nil {
			if _, ok := selection[file.Filename]; !ok {
				continue
			}
		}
		if _, ok := rendered[file.Filename]; !ok {
			// Cut by the whole-result budget before its header was written.
			result.truncated = true
			truncatedFiles = append(truncatedFiles, file.Filename)
		}
	}
	if fileListCapped {
		// The API listed at most this many files; anything beyond is invisible to
		// the tool, so no call can certify the diff complete.
		result.truncated = true
	}
	result.truncatedFiles = truncatedFiles
	result.withheldFiles = withheldFiles
	result.complete = selection == nil && !result.truncated && len(withheldFiles) == 0 && len(files) > 0
	return result, nil
}

// summarizedFiles renders changed file names for a validation error, bounded so
// a large change cannot turn the error into a payload of its own.
func summarizedFiles(files []githubapp.CommitFile) string {
	names := make([]string, 0, len(files))
	for _, file := range files {
		names = append(names, file.Filename)
	}
	return summarizedNames(names)
}

// summarizedNames renders up to 20 sanitized names, then a count of the rest.
// Names are PR-controlled, so they are neutralised before entering an error the
// model reads.
func summarizedNames(names []string) string {
	const limit = 20
	if len(names) == 0 {
		return "none"
	}
	render := func(in []string) string {
		out := make([]string, len(in))
		for i, name := range in {
			out[i] = sanitizeDiffPath(name)
		}
		return strings.Join(out, ", ")
	}
	if len(names) <= limit {
		return render(names)
	}
	return render(names[:limit]) + fmt.Sprintf(", … %d more", len(names)-limit)
}

// markHeadUnapprovable moves the head's review gate to a terminal state and
// publishes a failing reviewed check, so a head with no reviewable diff cannot
// hang the required check in_progress forever (#1022). The gate update is best
// effort because the tool still owes the caller its validation error; a failure
// here is logged (and retried by the next webhook replay, which republishes the
// terminal state).
func (h *ReviewToolHandler) markHeadUnapprovable(ctx context.Context, client *githubapp.Client, projectID, repo string, number int, headSHA, reason string) {
	if h.reviewGates != nil {
		projectUUID, err := uuid.Parse(projectID)
		if err != nil {
			if h.log != nil {
				h.log.Warn("sources: cannot mark review gate unapprovable: invalid project id", "project_id", projectID, "error", err)
			}
		} else {
			subjectRef := fmt.Sprintf("%s#%d", repo, number)
			_, gateErr := h.reviewGates.MarkUnapprovable(ctx, projectUUID, "GitHubPullRequest", subjectRef, headSHA, reason)
			switch {
			case gateErr == nil:
			case errors.Is(gateErr, ErrReviewGateNotFound):
				// Legacy review sources with no parent gate keep the old path.
			default:
				if h.log != nil {
					h.log.Error("sources: mark review gate unapprovable",
						"subject", subjectRef, "head_sha", headSHA, "error", gateErr)
				}
			}
		}
	}
	if client == nil {
		return
	}
	if err := client.CreateReviewedCheck(ctx, repo, headSHA, "failure", "reviewed: unapprovable", reason); err != nil && h.log != nil {
		h.log.Error("sources: publish unapprovable reviewed check", "repo", repo, "head_sha", headSHA, "error", err)
	}
}

// ancestryOnlyMergeBack reports whether a pull request with no changed files is
// an ancestry-only merge-back, and returns the reason to record if it is.
//
// The shape it requires is exactly the documented repair for a squashed
// promotion (#1475, #1910): the head is a two-parent merge whose first parent is
// the base branch tip, and whose tree is byte-identical to that base tip's tree.
// Such a head adds no content whatsoever -- merging it carries only the ancestry
// edge the squash dropped -- so approving it cannot authorize a change nobody
// read. Anything else (a different first parent, a different tree, a non-merge
// commit, or a missing base sha) fails closed to the existing unapprovable path.
func (h *ReviewToolHandler) ancestryOnlyMergeBack(ctx context.Context, client *githubapp.Client, repo string, state *githubapp.PullRequestState, headSHA string) (string, ReviewAncestryEvidence, bool) {
	if client == nil || state == nil {
		return "", ReviewAncestryEvidence{}, false
	}
	baseSHA := strings.TrimSpace(state.BaseSHA)
	if baseSHA == "" || headSHA == "" {
		return "", ReviewAncestryEvidence{}, false
	}
	head, err := client.GetCommitAncestry(ctx, repo, headSHA)
	if err != nil || head == nil {
		return "", ReviewAncestryEvidence{}, false
	}
	// A merge-back applies the upstream merge on top of the base, so the base
	// tip is the first parent. Any other shape is not the repair this approves.
	if len(head.Parents) != 2 || !strings.EqualFold(head.Parents[0], baseSHA) {
		return "", ReviewAncestryEvidence{}, false
	}
	base, err := client.GetCommitAncestry(ctx, repo, baseSHA)
	if err != nil || base == nil {
		return "", ReviewAncestryEvidence{}, false
	}
	if head.TreeSHA == "" || !strings.EqualFold(head.TreeSHA, base.TreeSHA) {
		return "", ReviewAncestryEvidence{}, false
	}
	return fmt.Sprintf("ancestry-only merge-back: head %s is a merge of base %s and %s, and its tree %s is byte-identical to the base tip's tree, so it adds only the ancestry edge and no content to review",
			headSHA, baseSHA, head.Parents[1], head.TreeSHA),
		ReviewAncestryEvidence{BaseSHA: base.SHA, HeadTreeSHA: head.TreeSHA}, true
}

// markHeadAncestryOnly records the ancestry-only approval on the head's gate and
// publishes the green reviewed check with the recorded reason. The gate update is
// best effort for the same reason as markHeadUnapprovable: the diff tool still
// owes the caller its result, and a later webhook replay republishes the state.
func (h *ReviewToolHandler) markHeadAncestryOnly(ctx context.Context, client *githubapp.Client, projectID, repo string, number int, headSHA string, evidence ReviewAncestryEvidence, reason string) {
	if h.reviewGates != nil {
		projectUUID, err := uuid.Parse(projectID)
		if err != nil {
			if h.log != nil {
				h.log.Warn("sources: cannot mark review gate ancestry-only: invalid project id", "project_id", projectID, "error", err)
			}
		} else {
			subjectRef := fmt.Sprintf("%s#%d", repo, number)
			_, gateErr := h.reviewGates.MarkAncestryOnly(ctx, projectUUID, "GitHubPullRequest", subjectRef, headSHA, evidence, reason)
			switch {
			case gateErr == nil:
			case errors.Is(gateErr, ErrReviewGateNotFound):
				// Legacy review sources with no parent gate keep the old path.
			default:
				if h.log != nil {
					h.log.Error("sources: mark review gate ancestry-only",
						"subject", subjectRef, "head_sha", headSHA, "error", gateErr)
				}
			}
		}
	}
	if client == nil {
		return
	}
	if err := client.CreateReviewedCheck(ctx, repo, headSHA, "success", "reviewed: approved", reason); err != nil && h.log != nil {
		h.log.Error("sources: publish ancestry-only reviewed check", "repo", repo, "head_sha", headSHA, "error", err)
	}
}

func (h *ReviewToolHandler) linkedIssue(ctx context.Context, projectID, repo string, number int) *SourceIssuePRLink {
	if h.links == nil || projectID == "" || repo == "" || number <= 0 {
		return nil
	}
	projectUUID, err := uuid.Parse(projectID)
	if err != nil {
		return nil
	}
	link, err := h.links.FindSourceIssuePRLink(ctx, projectUUID, repo, number)
	if err != nil {
		return nil
	}
	return link
}

// executeReviewSubmit enforces the live-head binding and the same-run evidence
// rule, then posts the review, the reviewed check and the merge-guard marker
// with byte-exact text.
func (h *ReviewToolHandler) executeReviewSubmit(ctx context.Context, client *githubapp.Client, projectID, repo string, resolved *resolvedReviewSource, args map[string]any) (*mcp.ToolResult, error) {
	number, ok := intArg(args, "number")
	if !ok || number <= 0 {
		return nil, apperror.NewValidation("github app tool: number is required")
	}
	headSHA := stringArg(args, "head_sha")
	verdict := strings.ToUpper(strings.TrimSpace(stringArg(args, "verdict")))
	summary := strings.TrimSpace(stringArg(args, "summary"))
	if headSHA == "" || summary == "" {
		return nil, apperror.NewValidation("github app tool: head_sha and summary are required")
	}
	if !validCommitSHA(headSHA) {
		return nil, apperror.NewValidationf("github app tool: head_sha %q is not a commit SHA (40 lowercase hex)", headSHA)
	}
	var event, conclusion, checkTitle string
	switch verdict {
	case "MERGE":
		event, conclusion, checkTitle = "APPROVE", "success", "reviewed: approved"
	case "CHANGES_REQUESTED":
		event, conclusion, checkTitle = "REQUEST_CHANGES", "failure", "reviewed: changes requested"
	default:
		return nil, apperror.NewValidation("github app tool: verdict must be MERGE or CHANGES_REQUESTED")
	}

	state, err := client.GetPullRequest(ctx, repo, number)
	if err != nil {
		return nil, err
	}
	if state.HeadSHA != headSHA {
		return nil, apperror.NewValidationf("github app tool: PR head is %s, not the reviewed %s; re-review the new head", state.HeadSHA, headSHA)
	}
	// Same-run binding: a MERGE verdict may only name a pull request head whose
	// non-empty diff this run read in full through github-pr-diff. A prompt
	// injection in PR text cannot make the agent approve a change it never
	// fetched. Evidence is keyed on (repo, number, head SHA) because the reviewed
	// object is the pull request, not one commit's first-parent diff (#1022).
	//
	// CHANGES_REQUESTED is deliberately exempt. Requiring full evidence for a
	// rejection turns a review into a permanent block: a diff containing a file
	// GitHub will not return (binary, over its patch limit) can never be read in
	// full, so the agent could neither approve nor reject, and the gate hung
	// in_progress exactly as #1022 did (#1037). A rejection cannot authorize
	// anything -- it moves the gate to its terminal changes_requested state --
	// so the fail-closed rule belongs on the approving verdict alone.
	if verdict == "MERGE" && !mcp.RunHasEvidence(ctx, diffEvidenceKey(repo, number, headSHA)) {
		gaps, readErr := h.requireCompleteDiffRead(ctx, client, projectID, repo, number, headSHA)
		if readErr != nil {
			return nil, readErr
		}
		summary = withDiffGaps(summary, gaps)
	}

	if err := client.CreateReview(ctx, repo, number, headSHA, event, summary); err != nil {
		return nil, err
	}
	reviewerID, reviewerName := h.reviewerIdentity(ctx, projectID)
	legacy := true
	var gate *ReviewGate
	if h.reviewGates != nil && reviewerID != "" {
		var gateErr error
		gate, gateErr = h.reviewGates.RecordVerdict(ctx, uuid.MustParse(projectID), "GitHubPullRequest", fmt.Sprintf("%s#%d", repo, number), headSHA, reviewerID, reviewerName, verdict, summary)
		switch {
		case gateErr == nil && gate != nil:
			legacy = false
			if err := h.publishReviewGate(ctx, client, repo, headSHA, gate, summary); err != nil {
				return nil, err
			}
			switch gate.Status {
			case ReviewGateApproved:
				if err := client.CreateIssueComment(ctx, repo, number, reviewMarker(headSHA, "MERGE")); err != nil {
					return nil, err
				}
			case ReviewGateChangesRequested:
				// A rejection blocks whether or not its marker lands, so a failed
				// comment must not fail the tool call: the review is already posted
				// and a retry would post a second one. Record it instead of
				// swallowing it silently.
				if err := client.CreateIssueComment(ctx, repo, number, reviewMarker(headSHA, "CHANGES_REQUESTED")); err != nil && h.log != nil {
					h.log.Warn("sources: review marker comment was not posted",
						"repo", repo, "number", number, "head", headSHA, "error", err)
				}
			}
		case errors.Is(gateErr, ErrReviewGateNotFound):
			// Legacy review sources with no parent gate keep the old single-lane path.
		case errors.Is(gateErr, ErrReviewerNotRequired) && gate != nil && len(gate.RequiredReviewers) == 0:
			// No reviewer agents configured for this subject; preserve the old path.
		default:
			// A gate that already holds a caller-visible validation refusal (for
			// example a terminal unapprovable head) is relayed as-is; only a
			// genuine server failure becomes an internal error.
			if _, ok := errors.AsType[*apperror.Error](gateErr); ok {
				return nil, gateErr
			}
			return nil, apperror.NewInternal("github app tool: the review gate could not record the verdict", gateErr)
		}
	}
	if legacy {
		if err := client.CreateReviewedCheck(ctx, repo, headSHA, conclusion, checkTitle, summary); err != nil {
			return nil, err
		}
		marker := reviewMarker(headSHA, verdict)
		if err := client.CreateIssueComment(ctx, repo, number, marker); err != nil {
			return nil, err
		}
	}
	// The verdict is a fact about the pull request, not only an event this tool
	// consumes: store it on the subject object, bound to the reviewed head. The
	// object's status becomes approved/changes_requested so a configured work
	// rule (a repair agent's pickup) can own the next step. The write is refused
	// for a superseded head, and a source re-sync of a new head clears it because
	// the ordinary subject upsert replaces the reviewed_* properties.
	factRecorded := false
	if h.factWriter != nil && resolved != nil && resolved.source != nil && resolved.source.ID != uuid.Nil {
		factVerdict := ""
		switch {
		case gate != nil && gate.Status == ReviewGateApproved:
			factVerdict = "MERGE"
		case gate != nil && gate.Status == ReviewGateChangesRequested:
			factVerdict = "CHANGES_REQUESTED"
		case legacy:
			factVerdict = verdict
		}
		if factVerdict != "" {
			ref := githubRef(resolved.source.ID, repo, number, "")
			recorded, factErr := h.factWriter.RecordReviewVerdictFact(graph.WithSourceActor(ctx, resolved.source.ID),
				uuid.MustParse(projectID), "GitHubPullRequest", ref, factVerdict, headSHA, summary)
			if factErr != nil && h.log != nil {
				h.log.Warn("sources: review verdict fact was not recorded",
					"repo", repo, "number", number, "head", headSHA, "error", factErr)
			}
			factRecorded = recorded
		}
	}
	// A board-dispatched review lane is finalized from the verdict; a direct
	// trigger run has no work object and stays unchanged.
	if canonicalID := mcp.WorkObjectIDFromContext(ctx); canonicalID != "" && h.workItems != nil {
		laneStatus := "done"
		if verdict == "CHANGES_REQUESTED" {
			laneStatus = "revision"
		}
		_, _ = h.workItems.UpdateWorkObjectStatus(auth.WithActor(ctx, graph.ActorSystem, nil), projectID, canonicalID, laneStatus, "review")
	}
	// A blocking verdict must have a consumer, whatever dispatched this run. When
	// a work rule already picks the pull-request object up in changes_requested,
	// that rule owns rework and the source must not enqueue a second, competing
	// run. Otherwise fall back to the automatic #1091 path: transition the linked
	// issue review→revision and enqueue its coding agent with the finding; that
	// run pushes to the existing PR branch and the new head is reviewed by a
	// fresh lane. A lookup failure counts as "no rule", so a transient read error
	// can only duplicate the automatic path, never strand the finding.
	if verdict == "CHANGES_REQUESTED" {
		ruleOwnsRework := false
		if factRecorded && h.workRules != nil {
			ruleOwnsRework = h.ruleOwnsChangesRequested(ctx, projectID)
		}
		if !ruleOwnsRework {
			if link := h.linkedIssue(ctx, projectID, repo, number); link != nil {
				issueCanonical := link.IssueCanonicalID.String()
				reworked := false
				if h.reworker != nil {
					reworked = h.reworker.RequestWorkItemChanges(ctx, projectID, issueCanonical, "review", summary) == nil
				}
				if !reworked && h.workItems != nil {
					_, _ = h.workItems.UpdateWorkObjectStatus(auth.WithActor(ctx, graph.ActorSystem, nil), projectID, issueCanonical, "revision", "review")
				}
			}
		}
	}
	return &mcp.ToolResult{
		Content: []mcp.ContentBlock{{Type: "text", Text: fmt.Sprintf("%s posted for %s#%d at %s", verdict, repo, number, headSHA)}},
		StructuredContent: resolved.fields(map[string]any{
			"repo":       repo,
			"number":     number,
			"headSha":    headSHA,
			"verdict":    verdict,
			"event":      event,
			"conclusion": conclusion,
		}),
	}, nil
}

// ruleOwnsChangesRequested reports whether a configured agent work rule picks
// up a GitHubPullRequest in changes_requested. It is deliberately fail-open
// toward the automatic rework path: a lookup error means "no rule", because a
// duplicate dispatch is recoverable while a dropped finding is not.
func (h *ReviewToolHandler) ruleOwnsChangesRequested(ctx context.Context, projectID string) bool {
	if h.workRules == nil {
		return false
	}
	owned, err := h.workRules.HasWorkRulePickup(ctx, projectID, "GitHubPullRequest", graph.ReviewVerdictChangesRequested)
	if err != nil {
		if h.log != nil {
			h.log.Warn("sources: could not read work-rule pickup for a blocking verdict; using the automatic rework path",
				"project_id", projectID, "error", err)
		}
		return false
	}
	return owned
}

// requireCompleteDiffRead is the finishing path for a diff too large for one
// result. It reads the pull request's changed-file list (the reviewed object),
// requires per-file evidence for every changed file whose content this API can
// produce, then marks the aggregate key so a later submit in the same run does
// not repeat the check.
//
// Content-free files -- a binary asset GitHub cannot diff, a mode-only edit, an
// empty file, a rename with no changed lines, and a removal whose diff no read
// can render -- are reported back as gaps and never count as read, but they do
// not refuse the verdict: one binary asset must not make every pull request that
// contains it unapprovable, which would be a release-blocking denial of service
// reachable by any contributor (#1037). A content-bearing file whose patch
// GitHub withheld or that no selection can render is different: when the change
// only adds lines, it is readable through the repository contents API, so it is a
// required read and refuses the verdict until the run has read it (#1821). A
// non-removal that also deletes lines is not certifiable that way -- the contents
// API returns the reviewed head, which contains no trace of the removed lines --
// so it stays refused until the patch is returned by splitting the change. The
// caller names every gap on the check and in the review. A genuinely empty pull
// request is still a terminal, unapprovable head: the gate is moved out of
// pending and the caller gets a validation error.
func (h *ReviewToolHandler) requireCompleteDiffRead(ctx context.Context, client *githubapp.Client, projectID, repo string, number int, headSHA string) ([]string, error) {
	files, err := client.ListPullRequestFiles(ctx, repo, number)
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		state, stateErr := client.GetPullRequest(ctx, repo, number)
		if stateErr == nil {
			if reason, evidence, ok := h.ancestryOnlyMergeBack(ctx, client, repo, state, headSHA); ok {
				h.markHeadAncestryOnly(ctx, client, projectID, repo, number, headSHA, evidence, reason)
				return nil, apperror.NewValidationf("github app tool: %s. There is nothing to review for this head; the reviewed check is approved, so do not submit a verdict", reason)
			}
		}
		reason := fmt.Sprintf("pull request %s#%d has no changed files at head %s; there is nothing to review and no verdict can be recorded for this head",
			repo, number, headSHA)
		h.markHeadUnapprovable(ctx, client, projectID, repo, number, headSHA, reason)
		return nil, apperror.NewValidationf("github app tool: %s", reason)
	}
	if len(files) >= githubPRFileListCap {
		return nil, apperror.NewValidationf("github app tool: pull request %s#%d lists %d changed files, GitHub's listing cap (pagination bound); files beyond it cannot be read, so the diff cannot be certified complete", repo, number, len(files))
	}
	budget := h.diffTextBudget()
	unread := make([]string, 0)
	gaps := make([]string, 0)
	blocked := make([]string, 0)
	for _, file := range files {
		removing := withheldRemovingContent(file, budget)
		// A removing file is checked before evidence: its head-only body can
		// never certify the removed lines, so even a stale whole-file mark must
		// not let it authorize a verdict.
		if !removing && mcp.RunHasEvidence(ctx, diffFileEvidenceKey(repo, number, headSHA, file.Filename)) {
			continue
		}
		switch {
		case removing:
			// Content exists and the change deletes lines, but GitHub withheld
			// the patch or it exceeds the result budget. The contents API reads
			// the reviewed head only, so it cannot show the removed lines; no
			// read here can certify the change. Fail closed with the one remedy
			// that works: split so the patch is returned.
			blocked = append(blocked, file.Filename)
		case diffContentFree(file):
			// Provably nothing to read: a mode-only edit, an empty file, or a
			// rename with no content. Reporting it as a gap is honest; blocking on
			// it would refuse every pull request carrying a chmod (#1037).
			gaps = append(gaps, file.Filename)
		case withheldRemoval(file, budget):
			// A file this change deletes whose diff no read through this tool can
			// render. The deleted lines are not lost -- they are the file at the pull
			// request's base revision -- and a removal adds no content to inspect, so
			// approving it is not "approving a source change nobody saw". Reporting it
			// as a gap names the file and its +0/-N instead. Without this case the
			// fail-closed branch below made every deletion above GitHub's patch cutoff
			// permanently unapprovable: a removal always reports deletions > 0, so it
			// can never satisfy diffContentFree, and no re-read can make the patch
			// appear (#1037 follow-up, product #1725).
			gaps = append(gaps, file.Filename)
		case patchWithheld(file) || !diffPatchRenderable(file, budget):
			// Content exists -- GitHub omitted the patch for a diff over its limit,
			// or the patch alone exceeds this tool's result budget -- so no patch
			// read here can show it. It is still readable: github-pr-diff
			// path=<file> falls back to the repository contents API (#1821), so
			// this is a required read, not a permanent block. Refusing the verdict
			// until the file is actually read keeps the fail-closed property: a
			// source change nobody saw is still never approved.
			unread = append(unread, file.Filename)
		default:
			unread = append(unread, file.Filename)
		}
	}
	if len(blocked) > 0 {
		return gaps, apperror.NewValidationf("github app tool: pull request %s#%d at head %s changes %s, whose patches GitHub does not return or that exceed this tool's result budget and which remove lines. A contents-API read returns the reviewed head, which contains no trace of the removed lines, so no read here can certify that content. Split the change so each patch is returned, then review the new head", repo, number, headSHA, summarizedNames(blocked))
	}
	if len(unread) > 0 {
		return gaps, apperror.NewValidationf("github app tool: this run did not fully read every changed file of %s#%d@%s: %s. Re-fetch each of those with github-pr-diff path=<file> (or files=[...]) and read every changed file before submitting; a file whose patch GitHub withheld is read through the contents API, in byte ranges when it is larger than the result budget", repo, number, headSHA, summarizedNames(unread))
	}
	if len(gaps) == 0 {
		// Only a diff with no reported gap is fully accounted for; keeping this
		// unmarked makes every later submit in the run re-check and re-name the
		// gap, so a second review body never silently drops it (#1041 review).
		mcp.MarkRunEvidence(ctx, diffEvidenceKey(repo, number, headSHA))
	}
	return gaps, nil
}

// diffContentFree reports whether a file GitHub returned without a patch
// provably carries no content to read: a mode-only edit, an empty file, or a
// rename/copy with no changed lines. The API cannot tell such a file from a
// binary that changed bytes, and blocking on the ambiguity would refuse every
// pull request carrying an image, a wasm fixture or a chmod -- including the
// release promotion -- so that shape is reported as a gap instead (#1037).
//
// A withheld patch with nonzero line counts is *not* content-free: real content
// exists and GitHub merely omitted it, so it stays fail-closed (#1041 review).
func diffContentFree(file githubapp.CommitFile) bool {
	return patchWithheld(file) && file.Additions == 0 && file.Deletions == 0
}

// withheldRemoval reports a file the change deletes whose diff no read through
// this tool can render: GitHub withheld the patch because the deletion exceeds
// its per-file patch limit, or the patch alone exceeds this tool's result
// budget. Unlike a withheld addition or modification, nothing here is
// unreadable in principle -- the deleted lines are the file at the pull
// request's base revision -- and a removal adds no content to review, so it is a
// reported gap rather than a hard block (#1037 follow-up).
func withheldRemoval(file githubapp.CommitFile, wholeBudget int) bool {
	return file.Status == "removed" && (patchWithheld(file) || !diffPatchRenderable(file, wholeBudget))
}

// withheldRemovingContent reports a file that is not a removal, whose patch
// GitHub withheld or whose patch no selection can render, and which deletes
// lines. The contents-API fallback reads only the reviewed head, and a head-only
// body contains no trace of lines the change removed: an authorization check
// deleted from an otherwise large modified file would be invisible. Such a file
// is therefore not certifiable by any read here and stays a required split, so
// the patch is returned (#1821 review).
func withheldRemovingContent(file githubapp.CommitFile, wholeBudget int) bool {
	if file.Status == "removed" || file.Deletions == 0 {
		return false
	}
	return patchWithheld(file) || !diffPatchRenderable(file, wholeBudget)
}

// diffHeaderReserve is the header this tool always renders before the first
// patch: the commit sha / pull request line, the bounded title or commit
// message, and the listing-cap warning. A single-file selection still pays it.
const diffHeaderReserve = 2048

// diffPatchRenderable reports whether any selection can render this patch. It
// uses the same whole-result budget in the diff tool and in the submit gate, so a
// file can never be "withheld" to one and "readable" to the other -- the loop
// that leaves a verdict refused with no re-read able to satisfy it (#1041
// review).
func diffPatchRenderable(file githubapp.CommitFile, wholeBudget int) bool {
	return len(file.Patch) <= wholeBudget-diffHeaderReserve
}

// withDiffGaps appends the files whose content GitHub did not return to the
// verdict text, so the approved check and the review body say what was not read
// instead of implying a complete review (#1037).
func withDiffGaps(summary string, gaps []string) string {
	if len(gaps) == 0 {
		return summary
	}
	return fmt.Sprintf("%s\n\nNot reviewable: %s (GitHub returned no diff text for these files -- a mode-only edit, an empty file, a binary it cannot diff, or a file this change deletes -- so no added lines were available to read)", summary, summarizedNames(gaps))
}

func (h *ReviewToolHandler) reviewerIdentity(ctx context.Context, projectID string) (string, string) {
	if h.agentRuns == nil {
		return "", ""
	}
	runID := provider.RunIDFromContext(ctx)
	if runID == "" {
		return "", ""
	}
	run, err := h.agentRuns.FindRunByIDForProject(ctx, runID, projectID)
	if err != nil || run == nil || run.AgentID == "" {
		return "", ""
	}
	name := ""
	if agent, aerr := h.agentRuns.FindByID(ctx, run.AgentID, &projectID); aerr == nil && agent != nil {
		name = agent.Name
	}
	return run.AgentID, name
}

func (h *ReviewToolHandler) publishReviewGate(ctx context.Context, client *githubapp.Client, repo, headSHA string, gate *ReviewGate, summary string) error {
	if gate == nil {
		return client.CreateCheck(ctx, repo, headSHA, "reviewed", "in_progress", "", "reviewed: pending", "Waiting for all required reviewers.")
	}
	switch gate.Status {
	case ReviewGateApproved:
		// minimumReviewers() caps the quorum at the configured reviewer count, so
		// an approved gate has every required reviewer's verdict; no separate
		// under-quorum check can fire here.
		return client.CreateReviewedCheck(ctx, repo, headSHA, "success", "reviewed: all reviewers approved", summary)
	case ReviewGateChangesRequested:
		return client.CreateReviewedCheck(ctx, repo, headSHA, "failure", "reviewed: changes requested", summary)
	case ReviewGateUnapprovable:
		return client.CreateReviewedCheck(ctx, repo, headSHA, "failure", "reviewed: unapprovable", reviewGateUnapprovableSummary(gate))
	case ReviewGateAncestryOnly:
		// The head adds no content (its tree is byte-identical to the base tip),
		// so the required check is green; the reason says why there is no review.
		return client.CreateReviewedCheck(ctx, repo, headSHA, "success", "reviewed: approved", reviewGateAncestryOnlySummary(gate))
	default:
		return client.CreateCheck(ctx, repo, headSHA, "reviewed", "in_progress", "", "reviewed: pending", reviewGatePendingSummary(gate))
	}
}

// reviewGatePendingSummary explains why the reviewed check is still pending. An
// under-configured gate names the missing independent reviewer instead of the
// generic wait text, so the operator can fix the agent configuration (#1005).
func reviewGatePendingSummary(gate *ReviewGate) string {
	if gate == nil {
		return "Waiting for all required reviewers."
	}
	required, minimum := len(gate.RequiredReviewers), gate.minimumReviewers()
	if required < minimum {
		return fmt.Sprintf("Waiting for %d independent reviewers: %d of %d configured.", minimum, required, minimum)
	}
	return "Waiting for all required reviewers."
}

// reviewGateUnapprovableSummary renders the terminal reason recorded on the
// gate so the failing reviewed check says why the head cannot be approved.
func reviewGateUnapprovableSummary(gate *ReviewGate) string {
	return reviewGateTerminalReason(gate)
}

// reviewGateAncestryOnlySummary renders why an ancestry-only merge-back is
// approved with nothing to review, so the green check records the reason.
func reviewGateAncestryOnlySummary(gate *ReviewGate) string {
	if gate != nil {
		if reason := strings.TrimSpace(gate.StatusReason); reason != "" {
			return reason
		}
	}
	return "Ancestry-only merge-back: the head adds no content to the base."
}

// reviewGateAncestryInvalidatedSummary renders why an ancestry-only approval no
// longer applies. It is the summary of the red check that replaces a stale
// green when the pull request base moved after the approval was verified.
func reviewGateAncestryInvalidatedSummary(gate *ReviewGate, currentBaseSHA string) string {
	if gate != nil && gate.AncestryBaseSHA != "" {
		current := currentBaseSHA
		if current == "" {
			current = "unknown"
		}
		return fmt.Sprintf("Ancestry-only approval is no longer valid: it was verified against base %s, but the pull request base is now %s. The head must be reviewed against the current base.", gate.AncestryBaseSHA, current)
	}
	if gate != nil && strings.HasPrefix(gate.StatusReason, reviewGateAncestryInvalidatedPrefix) {
		return gate.StatusReason
	}
	return "Ancestry-only approval is no longer valid for the current base; the head must be reviewed again."
}

// boolArg reads a boolean tool argument. Models sometimes send "true" as a
// string, so that shape is accepted too.
func boolArg(args map[string]any, key string) bool {
	switch v := args[key].(type) {
	case bool:
		return v
	case string:
		return strings.EqualFold(strings.TrimSpace(v), "true")
	default:
		return false
	}
}

func intArg(args map[string]any, key string) (int, bool) {
	switch v := args[key].(type) {
	case float64:
		return int(v), true
	case int:
		return v, true
	case int64:
		return int(v), true
	case json.Number:
		n, err := v.Int64()
		return int(n), err == nil
	case string:
		n, err := strconv.Atoi(v)
		return n, err == nil
	default:
		return 0, false
	}
}
