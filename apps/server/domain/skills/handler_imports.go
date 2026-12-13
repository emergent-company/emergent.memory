package skills

// POST /api/skills/import: one endpoint that plans an install from a source and,
// only when the request asks to confirm, performs it.
//
// The scope travels in the request body rather than the URL, so the same
// authorization the mirrored skill routes apply has to be re-applied in the
// handler — and it is applied before anything is fetched, so a caller who may
// not install into the scope it named spends no request and writes nothing
// (task 3.4).
//
// Plan and confirm share one "prepare" step: resolve the source and materialise
// the bytes the install would store. That is why a plan's file list, sizes,
// modes, totals and executable flag are the truth about the install rather than
// a prediction of it: they are read from the same extracted tree the install
// stores, so the plan cannot promise a file the install does not write. It also
// makes ResolvedSource.Warnings — of which today's only entry is
// InstallCapsCaveat, "the compressed archive size is not known until the install
// downloads it" — unnecessary here, because this endpoint has already downloaded
// it; that constant is kept for the callers that still resolve without fetching.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v5"

	"github.com/emergent-company/emergent.memory/internal/config"
	"github.com/emergent-company/emergent.memory/internal/outbound"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
	"github.com/emergent-company/emergent.memory/pkg/auth"
	"github.com/emergent-company/emergent.memory/pkg/githubfetch"
)

// The import endpoint's two fetch hops and its artifact hop are interfaces so a
// handler test can drive them without a network. Production wires the shared
// pkg/githubfetch implementations in NewImportSupport.
type (
	// GitHubRepoFetcher downloads and extracts one repository subtree at a
	// resolved commit. The token is a GitHub credential and reaches this hop and
	// no other.
	GitHubRepoFetcher interface {
		Fetch(ctx context.Context, org, repo, ref, token, repoPath string) (string, func(), error)
	}
	// ArchiveSourceFetcher downloads and extracts one caller- or index-supplied
	// archive URL. It takes no token at all: an archive host is never a GitHub
	// host, so a caller's credential has no way to reach it.
	ArchiveSourceFetcher interface {
		Fetch(ctx context.Context, rawURL string) (string, func(), error)
	}
)

// ImportSupport is the outbound half of the import endpoint: the source parser
// and resolver, the two fetch hops, and the policy the well-known artifact hop
// is fetched under. A nil *ImportSupport (a process that built the handler
// without it, e.g. a test of another route) makes the endpoint answer 503
// rather than panic.
type ImportSupport struct {
	Resolver *SourceResolver
	GitHub   GitHubRepoFetcher
	Archive  ArchiveSourceFetcher
	// Policy is SKILL_IMPORT_ALLOWED_HOSTS as the shared outbound guard reads
	// it. It gates the index hop inside the resolver and the raw-file artifact
	// hop here.
	Policy outbound.Policy
	// Transport is the base transport the shared guard wraps for the raw-file
	// artifact hop. Production leaves it nil (the shared default transport); a
	// test supplies one that trusts an httptest TLS certificate. It cannot widen
	// the address or redirect rule.
	Transport *http.Transport
	// Budget overrides the whole-request bound for the prepare-and-install work.
	// Zero means importRequestBudget, which is D4's 90 s. It exists so a test can
	// prove that a source slower than the budget is refused instead of waiting
	// the real 90 s.
	Budget time.Duration
}

// ImportBudget is the whole-request bound this process installs under.
func (s *ImportSupport) ImportBudget() time.Duration {
	if s.Budget > 0 {
		return s.Budget
	}
	return importRequestBudget
}

// NewImportSupport builds the production support from the deployment config.
func NewImportSupport(cfg *config.Config) *ImportSupport {
	policy := outbound.Policy{}
	apiBaseURL := ""
	codeloadBaseURL := ""
	if cfg != nil {
		policy = cfg.Skills.ImportPolicy()
		apiBaseURL = cfg.GitHubSource.APIBaseURL
		codeloadBaseURL = cfg.GitHubSource.CodeloadBaseURL
	}
	return &ImportSupport{
		Resolver: NewSourceResolver(SourceResolverConfig{APIBaseURL: apiBaseURL, Policy: policy}),
		GitHub:   githubRepoFetcher(codeloadBaseURL),
		Archive:  githubfetch.NewArchiveFetcher(githubfetch.ArchiveConfig{Policy: policy}),
		Policy:   policy,
	}
}

// githubRepoFetcher binds the tarball hop to the deployment's codeload origin
// (GITHUB_CODELOAD_BASE_URL). An empty setting is the production fetcher, so
// nothing changes for a deployment that does not set it.
//
// A set origin also supplies the redirect allowlist: AllowedHost is the base
// URL's own host, derived here from the same string, so one setting cannot move
// the download to a new host while the redirect rule still names
// codeload.github.com (which would refuse the fetch) or name a different host
// than the download (which would widen the rule). A base URL without a parsable
// host leaves AllowedHost empty, which githubfetch reads as codeload.github.com:
// the fetch then fails closed rather than dialling the malformed origin.
func githubRepoFetcher(codeloadBaseURL string) *githubfetch.Fetcher {
	base := strings.TrimRight(strings.TrimSpace(codeloadBaseURL), "/")
	if base == "" {
		return githubfetch.New()
	}
	allowedHost := ""
	if u, err := url.Parse(base); err == nil {
		allowedHost = u.Host
	}
	return githubfetch.NewWith(githubfetch.Config{BaseURL: base, AllowedHost: allowedHost})
}

// configureImports wires the import endpoint's outbound dependencies. It is a
// constructor-time wire rather than a NewHandler parameter so the many existing
// NewHandler(repo, log, superadmin) call sites keep working unchanged. It is not
// named SetImportSupport because ImportSupport lives in this package: there is no
// cross-domain edge to break, while the lint ratchet's setter counter exists for
// the DI setters that do break one.
func (h *Handler) configureImports(s *ImportSupport) { h.imports = s }

// importArtifactTimeout bounds the raw-file well-known hop. It is the same bound
// the archive fetcher uses for the whole transfer.
const importArtifactTimeout = 60 * time.Second

// importRequestBudget is D4's server-side bound for one import request: the whole
// prepare-and-install — ref resolution, the tarball fetch, the artifact hops and
// the store writes — has to finish inside it. It is strictly greater than the
// 60 s single-transfer bound, so one hop can still answer inside the request
// rather than being killed by the request it belongs to.
const importRequestBudget = 90 * time.Second

// importBudget is the whole-request bound this handler installs under.
func (h *Handler) importBudget() time.Duration { return h.imports.ImportBudget() }

// importBudgetError classifies an error raised after the request's budget ran
// out. A deadline is not the caller's request being wrong — the source was too
// slow — so it must not surface as the 400 a validation failure becomes; it is
// the same `502 source_upstream_error` every other upstream failure is, and the
// message names the budget so an operator can tell a slow source from a refused
// one. The context is consulted as well as the error because some hops lose the
// chain when they wrap a transport failure.
func (h *Handler) importBudgetError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if !errors.Is(err, context.DeadlineExceeded) && !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return err
	}
	budget := h.importBudget()
	return &apperror.Error{
		HTTPStatus: http.StatusBadGateway,
		Code:       CodeSourceUpstream,
		Message: fmt.Sprintf(
			"the source did not answer within this server's %vs import budget (whole request), so the install was abandoned; retry when the source is responsive",
			budget.Seconds()),
		Internal: err,
	}
}

// The two plan warnings the endpoint adds itself. Bundle-walk warnings (an empty
// directory that is not stored) come from the shared walker.
const (
	importSandboxWarning = "this bundle contains an executable file (mode 0755); " +
		"its scripts run only in a sandbox"
	importLicenseUnknownWarning = "the license is unknown: the skill tree declares no license"
)

// ImportSkillRequest is the body of POST /api/skills/import.
//
// Token is optional and is only ever used as an outbound Authorization header on
// the GitHub hops; it is never persisted, logged, or echoed in a response.
type ImportSkillRequest struct {
	// Source is one of the four accepted source forms (github:owner/repo[@ref][#path],
	// a github.com tree URL, an https archive URL on an allowed host, or a
	// well-known discovery index URL with the entry id in the fragment).
	Source string `json:"source"`
	// Scope is "project", "org" or "global". Empty derives the organisation of
	// the caller's resolved project.
	Scope string `json:"scope"`
	// ScopeID is the project or organisation id, and is required when Scope is
	// "project" or "org". It is ignored for a derived or global scope.
	ScopeID string `json:"scope_id"`
	// Confirm installs; without it the endpoint only plans.
	Confirm bool `json:"confirm"`
	// Select narrows the install to the named candidate names or paths. Absent
	// means every candidate.
	Select []string `json:"select"`
	// Name renames the skill, and is only legal when exactly one candidate is
	// selected.
	Name string `json:"name"`
	// Commit is the commit the caller's plan reported. When it is present a
	// confirm whose source no longer resolves to it is refused with 409 before
	// anything is written.
	Commit string `json:"commit"`
	// Token is a GitHub credential. See the type comment.
	Token string `json:"token"`
}

// ImportScope names the tier an install targets. Derived is true when the body
// named no scope and the organisation was taken from the caller's project.
type ImportScope struct {
	Kind    string `json:"kind"`
	ID      string `json:"id,omitempty"`
	Derived bool   `json:"derived,omitempty"`
}

// ImportSourceInfo names what was resolved, without any revision detail beyond
// the commit. Identity is Source.Identity(): stable across revisions.
type ImportSourceInfo struct {
	Kind     string `json:"kind"`
	Identity string `json:"identity"`
	Commit   string `json:"commit,omitempty"`
	URL      string `json:"url,omitempty"`
}

// ImportFilePlan is one file as the install would store it.
type ImportFilePlan struct {
	Path string `json:"path"`
	Size int    `json:"size"`
	Mode int    `json:"mode"`
}

// ImportCandidatePlan is one skill a plan offers.
//
// A plan is a claim about the source, not a promise about the write: when any
// candidate conflicts, the confirm refuses the whole request before writing
// anything, so every candidate's Action in that response is counterfactual. Render
// Conflict first.
type ImportCandidatePlan struct {
	Path          string           `json:"path"`
	Name          string           `json:"name"`
	Description   string           `json:"description"`
	License       string           `json:"license"`
	Files         []ImportFilePlan `json:"files"`
	FileCount     int              `json:"file_count"`
	TotalBytes    int              `json:"total_bytes"`
	HasExecutable bool             `json:"has_executable"`
	// Conflict is true when a confirm would refuse this candidate: the name is
	// held by a skill that is not this source. The confirm is all-or-nothing, so
	// one conflicted candidate refuses the request and every Action in the same
	// response is then counterfactual.
	Conflict bool `json:"conflict"`
	// Action is the action the confirm would take for this candidate if the plan
	// is applied: ImportActionCreate for a new row, ImportActionReplace when the
	// scope already holds this origin at different content (or under another name),
	// ImportActionUnchanged when it holds this exact skill so the install writes
	// nothing. It comes from the same decision the confirm acts on, but it is
	// per-candidate: a Conflict on any candidate means no candidate is written.
	Action   string   `json:"action"`
	Warnings []string `json:"warnings"`
}

// ImportPlanResponse is the 200 a plan answers with. Plan is always true, so a
// client can tell the two response bodies apart without inspecting the status.
type ImportPlanResponse struct {
	Plan       bool                  `json:"plan"`
	Source     ImportSourceInfo      `json:"source"`
	Commit     string                `json:"commit,omitempty"`
	Scope      ImportScope           `json:"scope"`
	Candidates []ImportCandidatePlan `json:"candidates"`
	Warnings   []string              `json:"warnings"`
}

// ImportInstalledSkill is one skill a confirm created.
type ImportInstalledSkill struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Path    string `json:"path"`
	Created bool   `json:"created"`
}

// ImportInstallResponse is the 201 a confirm answers with.
type ImportInstallResponse struct {
	Installed []ImportInstalledSkill `json:"installed"`
	Scope     ImportScope            `json:"scope"`
	Source    ImportSourceInfo       `json:"source"`
	Commit    string                 `json:"commit,omitempty"`
}

// ImportSkill handles POST /api/skills/import.
// @Summary      Plan or confirm a skill import from a source
// @Description  Resolves a GitHub, archive or well-known source; returns a plan (200) and writes nothing, or installs the selected candidates (201) when confirm is set. Authorization for the body-supplied scope is applied before any fetch. A plan candidate's action is per-candidate (create | replace | unchanged) and assumes the plan is applied: if any candidate reports a conflict the confirm refuses the whole request with 409 and writes nothing, so no action in that response happens.
// @Tags         skills
// @Accept       json
// @Produce      json
// @Param        body body ImportSkillRequest true "Source, scope and install options"
// @Success      200 {object} ImportPlanResponse
// @Success      201 {object} ImportInstallResponse
// @Failure      400 {object} apperror.Error
// @Failure      401 {object} apperror.Error
// @Failure      403 {object} apperror.Error
// @Failure      404 {object} apperror.Error
// @Failure      409 {object} apperror.Error
// @Failure      413 {object} apperror.Error
// @Failure      422 {object} apperror.Error
// @Failure      502 {object} apperror.Error
// @Router       /api/skills/import [post]
// @Security     bearerAuth
func (h *Handler) ImportSkill(c *echo.Context) error {
	if h.imports == nil || h.imports.Resolver == nil {
		return apperror.NewServiceUnavailable("skill import is not configured in this process", nil)
	}

	var req ImportSkillRequest
	if err := c.Bind(&req); err != nil {
		return apperror.NewBadRequest("invalid request body")
	}
	ctx := c.Request().Context()

	// Scope and authorization come first: no request is made for a caller who
	// may not install into the scope it named, and a refusal writes nothing.
	scope, err := h.resolveImportScope(c, req)
	if err != nil {
		return err
	}

	// D4's budget bounds the whole prepare-and-install. The scope check above is
	// outside it on purpose: a caller who may not write spends no budget, and an
	// authorization refusal must never be reported as a slow source.
	ctx, cancel := context.WithTimeout(ctx, h.imports.ImportBudget())
	defer cancel()

	// Prepare resolves the source and materialises the files the install would
	// store, for both plan and confirm.
	prepared, err := h.prepareImport(ctx, req.Source, req.Token)
	if err != nil {
		return h.importBudgetError(ctx, err)
	}

	// A tree that resolves two directories to one skill name is refused before
	// either is offered or written: the second candidate would 409 after the
	// first was installed, and a plan would list two rows of the same name.
	if err := rejectDuplicateCandidateNames(prepared.candidates); err != nil {
		return err
	}

	// A plan whose ref moved is refused before anything is written. A source
	// with no commit identity (an archive, a well-known entry) cannot have
	// moved, so a commit sent with one is a caller error rather than a conflict.
	if req.Commit != "" {
		if prepared.commit == "" {
			return apperror.NewBadRequest(fmt.Sprintf(
				"%s has no commit identity, so commit cannot be asserted; re-plan and drop commit",
				prepared.src.Describe()))
		}
		if req.Commit != prepared.commit {
			return apperror.NewConflict(fmt.Sprintf(
				"the source moved: confirm names commit %q but %s resolves to %q; re-plan and confirm the new commit",
				req.Commit, prepared.src.Describe(), prepared.commit))
		}
	}

	existing, err := h.skillsInScope(ctx, scope)
	if err != nil {
		return h.importBudgetError(ctx, err)
	}

	// The candidate set the caller asked for: select narrows it and name renames
	// the one candidate it may apply to. Plan and confirm resolve the request the
	// same way, so a plan describes exactly the install a confirm performs — with
	// the same 400 for a name that cannot apply, and the same effective names for
	// the conflict lookup below. A plan that resolved the request differently
	// would report `conflict: false` for a request the confirm then refuses.
	selected, err := resolveImportSelection(prepared.candidates, req.Select, req.Name)
	if err != nil {
		return err
	}

	if !req.Confirm {
		plan, err := h.importPlanResponse(scope, prepared, selected, existing)
		if err != nil {
			return h.importBudgetError(ctx, err)
		}
		return c.JSON(http.StatusOK, plan)
	}

	// Every selected candidate is validated and every one of them decided before
	// the first write: a bad third bundle, or a name this scope holds from
	// another source, must not leave the first two installed.
	decisions := make([]importDecision, 0, len(selected))
	for _, cand := range selected {
		if err := h.validateImportCandidate(cand); err != nil {
			return err
		}
	}
	for _, cand := range selected {
		decision, err := decideImport(existing, cand, prepared.identityFor(cand))
		if err != nil {
			return h.importBudgetError(ctx, err)
		}
		if decision.conflict != nil {
			return decision.conflict
		}
		decisions = append(decisions, decision)
	}

	installed := make([]ImportInstalledSkill, 0, len(decisions))
	for _, decision := range decisions {
		var (
			skill *Skill
			err   error
		)
		switch decision.action {
		case ImportActionUnchanged:
			// Same identity, same skill: the row already holds this, so nothing is
			// written and the existing row is reported instead.
			skill = decision.row
		case ImportActionReplace:
			skill, err = h.replaceImportCandidate(ctx, decision.row, prepared, decision.cand)
		default:
			skill, err = h.installImportCandidate(ctx, scope, prepared, decision.cand)
		}
		if err != nil {
			return h.importBudgetError(ctx, err)
		}
		installed = append(installed, ImportInstalledSkill{
			ID:      skill.ID.String(),
			Name:    skill.Name,
			Path:    decision.cand.path,
			Created: decision.action == ImportActionCreate,
		})
	}

	commit := responseCommit(prepared, decisions)
	return c.JSON(http.StatusCreated, ImportInstallResponse{
		Installed: installed,
		Scope:     scope,
		Source:    prepared.sourceInfoAt(commit),
		Commit:    commit,
	})
}

// responseCommit is the revision a confirm's answer reports. It is the resolved
// commit whenever anything was written, because that is what was written. When the
// request wrote nothing, the rows already record the revision they were installed
// at, and reporting the newly resolved one would describe a write that did not
// happen — a tag moved onto a commit with identical content is the case that makes
// the difference visible. Two unchanged rows recording different revisions (possible
// for two candidates of one repository installed at different times) leave the
// resolved commit as the only value the answer can honestly carry, and a
// single-row no-op — the case that matters — reports its own.
func responseCommit(prepared *preparedImport, decisions []importDecision) string {
	if len(decisions) == 0 {
		return prepared.commit
	}
	stored := ""
	for _, decision := range decisions {
		if decision.action != ImportActionUnchanged || decision.row == nil || decision.row.Metadata == nil {
			return prepared.commit
		}
		if stored == "" {
			stored = decision.row.Metadata.OriginCommit
			continue
		}
		if stored != decision.row.Metadata.OriginCommit {
			return prepared.commit
		}
	}
	if stored == "" {
		return prepared.commit
	}
	return stored
}

// resolveImportScope resolves the body-supplied scope and authorizes the caller
// against it, mirroring the route the scope mirrors: project ⇒ project-token
// scope + membership, org ⇒ membership, global ⇒ superadmin_full. An unknown
// scope identifier is a 404, a refusal is a 403, and an unaccepted scope name or
// a missing one is a 400.
func (h *Handler) resolveImportScope(c *echo.Context, req ImportSkillRequest) (ImportScope, error) {
	ctx := c.Request().Context()
	switch strings.ToLower(strings.TrimSpace(req.Scope)) {
	case "":
		if auth.GetUser(c) == nil {
			return ImportScope{}, apperror.ErrUnauthorized
		}
		projectID, err := auth.GetProjectID(c)
		if err != nil {
			return ImportScope{}, apperror.NewBadRequest(
				"scope is required: name an org or project, or supply X-Project-ID so the organisation can be derived")
		}
		// GetProjectID prefers the API token's project, so a project-bound token
		// can only derive its own organisation.
		orgID, err := h.repo.GetOrgIDForProject(ctx, projectID)
		if err != nil {
			return ImportScope{}, err
		}
		if err := h.requireOrgMember(c, orgID); err != nil {
			return ImportScope{}, err
		}
		return ImportScope{Kind: "org", ID: orgID, Derived: true}, nil

	case "project":
		id, err := importScopeID(req.ScopeID, "project")
		if err != nil {
			return ImportScope{}, err
		}
		user, err := auth.RequireUser(ctx)
		if err != nil {
			return ImportScope{}, apperror.ErrUnauthorized
		}
		if err := auth.CheckProjectTokenScope(user, id); err != nil {
			return ImportScope{}, err
		}
		if _, err := h.requireProjectMember(c, id); err != nil {
			return ImportScope{}, err
		}
		return ImportScope{Kind: "project", ID: id}, nil

	case "org":
		id, err := importScopeID(req.ScopeID, "organization")
		if err != nil {
			return ImportScope{}, err
		}
		exists, err := h.repo.OrgExists(ctx, id)
		if err != nil {
			return ImportScope{}, err
		}
		if !exists {
			return ImportScope{}, apperror.NewNotFound("organization", id)
		}
		if err := h.requireOrgMember(c, id); err != nil {
			return ImportScope{}, err
		}
		return ImportScope{Kind: "org", ID: id}, nil

	case "global":
		if err := h.requireSuperadminFull(c); err != nil {
			return ImportScope{}, err
		}
		return ImportScope{Kind: "global"}, nil

	default:
		return ImportScope{}, apperror.NewBadRequest(fmt.Sprintf(
			"scope %q is not accepted; use \"project\", \"org\" or \"global\", or omit it to install into the caller's organisation",
			req.Scope))
	}
}

// importScopeID validates the identifier a project or organisation scope names.
// An identifier that is not a UUID cannot name an existing scope, so it is a 404
// like any other unknown id. A UUID is normalised, so the spelling a caller used
// cannot become a second identity for the same scope.
func importScopeID(raw, kind string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", apperror.NewBadRequest(kind + " scope requires scope_id")
	}
	id, err := uuid.Parse(raw)
	if err != nil {
		return "", apperror.NewNotFound(kind, raw)
	}
	return id.String(), nil
}

// preparedImport is one resolved source with its candidates' bytes already
// materialised.
type preparedImport struct {
	src        Source
	kind       string
	commit     string
	url        string
	candidates []importCandidate
}

// sourceInfo is the source block at the revision the import resolved: what a plan
// reports, and what an install reports when it wrote at that revision.
func (p *preparedImport) sourceInfo() ImportSourceInfo { return p.sourceInfoAt(p.commit) }

// sourceInfoAt is the same block at an explicit revision. A confirm that wrote
// nothing has to report the revision its rows already record, not the one the ref
// resolves to now, or the answer would describe a write that did not happen. The
// URL is rebuilt for that revision rather than reused: a GitHub source's URL
// embeds the commit, and a stored commit next to a resolved URL would send the
// reader to a tree the row does not describe.
func (p *preparedImport) sourceInfoAt(commit string) ImportSourceInfo {
	return ImportSourceInfo{Kind: p.kind, Identity: p.src.Identity(), Commit: commit, URL: p.urlAt(commit)}
}

// urlAt is the browsable location of the source at a revision. Only a GitHub
// source's URL carries the commit (/tree/<commit>/<path>); an archive or a
// well-known location is revision-free, so a stored and a resolved revision
// produce the same URL for them.
func (p *preparedImport) urlAt(commit string) string {
	if p.src.IsGitHub() {
		return githubSourceURL(p.src, commit)
	}
	return p.url
}

// identityFor is the stable identity one candidate records as
// `metadata.origin_id` (D2). It is the source's identity for an archive or a
// well-known entry, where the source *is* the skill, and for GitHub it is the
// identity of the candidate's own repository path: a source that names no path
// can yield several skills, and each is a different identity
// (`github:owner/repo:skills/pdf`), not one identity shared by all of them.
// Building it from a Source copy keeps the canonicalisation — lowercase
// owner/repo, case-preserving path, no revision — in one place.
func (p *preparedImport) identityFor(cand importCandidate) string {
	src := p.src
	if src.IsGitHub() {
		src.Path = cand.path
	}
	return src.Identity()
}

// metadataFor is the provenance an install records for one candidate: the source
// value D2 enumerates, the stable identity, the resolved revision, the browsable
// location, and the license, version, compatibility, allowed-tools and opaque
// `metadata:` extension map the tree itself declares. The declared values are
// written, not dropped: SkillMetadata carries them so an export can reconstruct
// the frontmatter the row came from, and a field the import does not write would
// make that reconstruction quietly lossy. A replacement starts from the row's
// existing metadata so operator-owned fields (pinned, locked, lifecycle_state)
// survive a re-install; a create starts empty. The extension map is the one
// exception to that inheritance: the tree is authoritative for it, so a map the
// new revision no longer declares is cleared rather than kept.
//
// content_hash and files_hash are deliberately not set here: both are
// server-owned, computed by the store from the content and the bundle it is
// writing, so a caller-supplied value would be discarded anyway.
func (p *preparedImport) metadataFor(cand importCandidate, previous *SkillMetadata) *SkillMetadata {
	meta := &SkillMetadata{}
	if previous != nil {
		*meta = *previous
	}
	meta.Source = p.kind
	meta.OriginID = p.identityFor(cand)
	meta.OriginCommit = p.commit
	meta.SourceURL = p.url
	meta.License = cand.license
	meta.Version = cand.version
	meta.Compatibility = cand.compatibility
	meta.AllowedTools = cand.allowedTools
	meta.FrontmatterMetadata = cand.frontmatterMetadata
	return meta
}

// importCandidate is one parsed skill the install could write.
type importCandidate struct {
	path        string
	name        string
	description string
	license     string
	// compatibility and allowedTools are the agentskills.io optional frontmatter
	// fields. They are carried because the row declares them (SkillMetadata) and
	// an export reconstructs frontmatter from the row: dropping them on the way in
	// would make that reconstruction lossy for exactly the fields the format added.
	compatibility string
	allowedTools  []string
	// frontmatterMetadata is the opaque agentskills.io `metadata:` extension map.
	// It is carried for the same reason as the scalar fields above: the row stores
	// it so an export can rebuild the frontmatter, and an import that parsed it
	// and then dropped it would make that reconstruction lossy.
	frontmatterMetadata map[string]any
	version             string
	body                string
	files               []SkillFile
	hasExecutable       bool
	warnings            []string
}

// prepareImport parses the source and materialises every candidate. The token is
// passed only to the GitHub preparation, which is the only hop that is a GitHub
// hop: prepareArchive and prepareWellKnown do not take one, so a credential
// supplied with an archive or well-known source has no path to it.
func (h *Handler) prepareImport(ctx context.Context, raw, token string) (*preparedImport, error) {
	src, err := h.imports.Resolver.Parse(raw)
	if err != nil {
		return nil, err
	}
	switch {
	case src.IsGitHub():
		return h.prepareGitHub(ctx, src, token)
	case src.Form == FormArchiveURL:
		return h.prepareArchive(ctx, src)
	case src.Form == FormWellKnown:
		return h.prepareWellKnown(ctx, src)
	}
	return nil, apperror.NewBadRequest("unsupported source")
}

// prepareGitHub resolves the source to a commit, fetches the requested subtree
// once, and materialises its candidates from that tree.
func (h *Handler) prepareGitHub(ctx context.Context, src Source, token string) (*preparedImport, error) {
	resolved, err := h.imports.Resolver.ResolveGitHub(ctx, src, token)
	if err != nil {
		return nil, err
	}
	// token is a GitHub credential. It is used for this codeload hop and the
	// resolution above only; it is never stored, logged or echoed, and
	// prepareArchive/prepareWellKnown cannot receive it.
	root, cleanup, err := h.imports.GitHub.Fetch(ctx, src.Owner, src.Repo, resolved.Commit, token, src.Path)
	if err != nil {
		return nil, err
	}
	defer cleanup()

	candidates := make([]importCandidate, 0, len(resolved.Candidates))
	for _, cand := range resolved.Candidates {
		rel := importRelPath(cand.Path, src.Path)
		var (
			bundle   *Bundle
			warnings []string
		)
		if rel == "" {
			// The fetched root is the skill directory itself. Its name is the
			// skill's unless the source named no path, in which case it is the
			// tarball's wrapper directory.
			bundle, warnings, err = walkFetchedSkillRoot(root, src.Path == "")
		} else {
			bundle, warnings, err = WalkSkillDir(os.DirFS(root), rel)
		}
		if err != nil {
			return nil, err
		}
		candidates = append(candidates, newImportCandidate(cand.Path, bundle, warnings))
	}

	return &preparedImport{
		src:        src,
		kind:       SourceGitHub,
		commit:     resolved.Commit,
		url:        githubSourceURL(src, resolved.Commit),
		candidates: candidates,
	}, nil
}

// prepareArchive fetches the archive and materialises its skill directories.
func (h *Handler) prepareArchive(ctx context.Context, src Source) (*preparedImport, error) {
	// No token: an archive host is not a GitHub host, so this hop carries no
	// credential at all.
	root, cleanup, err := h.imports.Archive.Fetch(ctx, src.ArchiveURL)
	if err != nil {
		return nil, err
	}
	defer cleanup()

	candidates, err := h.candidatesFromTree(root)
	if err != nil {
		return nil, err
	}
	return &preparedImport{
		src:        src,
		kind:       SourceArchive,
		url:        src.ArchiveURL,
		candidates: candidates,
	}, nil
}

// prepareWellKnown reads the index (through the resolver, which takes no token),
// then fetches the one artifact the selected entry advertises.
func (h *Handler) prepareWellKnown(ctx context.Context, src Source) (*preparedImport, error) {
	artifact, err := h.imports.Resolver.ResolveWellKnown(ctx, src)
	if err != nil {
		return nil, err
	}

	var candidates []importCandidate
	switch artifact.Kind {
	case WellKnownSkillMD:
		body, err := h.fetchWellKnownSkillMD(ctx, artifact)
		if err != nil {
			return nil, err
		}
		cand, err := newSingleFileCandidate(body)
		if err != nil {
			return nil, err
		}
		candidates = []importCandidate{cand}
	case WellKnownArchive:
		// No token: the artifact host is not a GitHub host. An archive is the
		// one well-known hop where the index makes an integrity claim about bytes
		// another host serves, so it is verified against the advertised digest
		// before a single entry is extracted.
		archivePath, cleanup, err := h.fetchWellKnownArchive(ctx, artifact)
		if err != nil {
			return nil, err
		}
		defer cleanup()
		candidates, err = h.extractWellKnownArchive(archivePath)
		if err != nil {
			return nil, err
		}
	default:
		return nil, apperror.NewValidationf("the index entry has unsupported type %q", artifact.Kind)
	}

	return &preparedImport{
		src:        src,
		kind:       SourceWellKnown,
		url:        artifact.URL,
		candidates: candidates,
	}, nil
}

// walkFetchedSkillRoot walks a fetched directory as a skill. transportNamed says
// the directory's own name was chosen by the transport (a tarball wrapper, or an
// extraction root), so its base name is not the skill name; in that case the
// directory is staged under the frontmatter name and the shared rules apply
// unchanged. Otherwise the base name is the skill name, and a mismatch is
// refused exactly as a local import refuses it.
func walkFetchedSkillRoot(root string, transportNamed bool) (*Bundle, []string, error) {
	if !transportNamed {
		return WalkSkillDir(os.DirFS(filepath.Dir(root)), filepath.Base(root))
	}

	data, err := os.ReadFile(filepath.Join(root, SkillDirFile))
	if err != nil {
		return nil, nil, validationError(fmt.Errorf("skill directory has no %s", SkillDirFile))
	}
	parsed, err := ParseSkillMarkdown(data)
	if err != nil {
		// The source resolved and answered; what it served is not an installable
		// skill document. That is a fact about the source's content, not about
		// the request, so it is the 422 the status table documents for invalid
		// frontmatter rather than a 400 about the caller's request.
		return nil, nil, invalidTree(fmt.Sprintf(
			"the SKILL.md at the root of this source cannot be imported: %v", err))
	}
	// The frontmatter name is third-party content and it becomes a path
	// component below, so it is validated here, before anything touches the
	// filesystem. Without this, a name like "../../../../var/tmp/x" would move
	// the fetched tree out of the staging directory and leave it there, because
	// only the walk that runs after the rename would notice. ParseSkillMarkdown
	// already applies the same rule transitively; the check is repeated because
	// the invariant has to be local to the code that relies on it, not inherited
	// from a parser that a future edit may loosen.
	if err := ValidateSkillName(parsed.Frontmatter.Name); err != nil {
		return nil, nil, invalidTree(fmt.Sprintf(
			"the SKILL.md at the root of this source declares name %q, which is not a usable skill directory name: %v",
			parsed.Frontmatter.Name, err))
	}

	staging, err := os.MkdirTemp("", "memory-skill-import-*")
	if err != nil {
		return nil, nil, apperror.NewInternal("failed to stage the skill directory", err)
	}
	defer func() { _ = os.RemoveAll(staging) }()
	staged := filepath.Join(staging, parsed.Frontmatter.Name)
	// Containment is a checked invariant, not an assumption: the staged
	// directory must be a direct child of staging, so a name that somehow
	// carries a separator or a ".." segment is refused before the rename rather
	// than moving the tree somewhere the import never meant to write.
	if filepath.Dir(staged) != staging || filepath.Base(staged) != parsed.Frontmatter.Name {
		return nil, nil, invalidTree(fmt.Sprintf(
			"the SKILL.md at the root of this source declares name %q, which does not name one directory inside the import",
			parsed.Frontmatter.Name))
	}
	if err := os.Rename(root, staged); err != nil {
		return nil, nil, apperror.NewInternal("failed to stage the skill directory", err)
	}
	return WalkSkillDir(os.DirFS(staging), parsed.Frontmatter.Name)
}

// candidatesFromTree materialises the skill an extracted archive tree holds, and
// refuses a tree that holds more than one.
//
// The archive form is one skill per archive: design D2 fixes its identity as
// archive:<url> with no per-candidate component, and the source therefore has to
// resolve to one skill whose SKILL.md is at the archive's root (or in one skill
// directory the wrapper names). Installing several would write several rows that
// all claim that one origin_id, and the next request — a re-install, a plan, even
// one narrowed with select — would find two rows for the origin and refuse it for
// good. A repository source is the form that carries several skills, because each
// GitHub candidate has its own identity.
//
// The root is the one directory that is both a skill and the parent of other
// skills, so when it holds a SKILL.md the walk still descends into it: the root is
// enumerated like any other directory, with its candidate first (its path is "",
// which the plan renders as the archive root). Returning the root alone hid every
// nested skill from rejectMultiSkillTree — the archive installed one skill and
// dropped the rest without a word — so the tree's whole skill set is materialised
// before the rule sees it.
func (h *Handler) candidatesFromTree(root string) ([]importCandidate, error) {
	rootIsSkill := false
	if _, err := os.Stat(filepath.Join(root, SkillDirFile)); err == nil {
		rootIsSkill = true
	}

	var dirs []string
	var found []string
	walkErr := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			return nil
		}
		// Name the entries that are there for the refusal below.
		if p != root {
			found = append(found, filepath.ToSlash(mustRel(root, p)))
		}
		if p == root {
			// The root is materialised last and only when it is itself a skill:
			// its walk stages (renames) the directory, so every nested skill has to
			// be read first. The root is never skipped, because a nested skill
			// directory still has to be found when the root holds a SKILL.md.
			return nil
		}
		if _, statErr := os.Stat(filepath.Join(p, SkillDirFile)); statErr != nil {
			return nil
		}
		dirs = append(dirs, p)
		return filepath.SkipDir
	})
	if walkErr != nil {
		return nil, apperror.NewInternal("failed to read the archive", walkErr)
	}
	if len(dirs) == 0 && !rootIsSkill {
		sort.Strings(found)
		message := "no SKILL.md was found in the archive; an archive source must contain a skill directory with a SKILL.md"
		if len(found) > 0 {
			if len(found) > maxNamedPaths {
				found = found[:maxNamedPaths]
			}
			message += "; found: " + strings.Join(found, ", ")
		}
		return nil, &apperror.Error{HTTPStatus: http.StatusUnprocessableEntity, Code: CodeSourceNoSkill, Message: message}
	}

	candidates := make([]importCandidate, 0, len(dirs)+1)
	for _, dir := range dirs {
		rel := filepath.ToSlash(mustRel(root, dir))
		bundle, warnings, err := WalkSkillDir(os.DirFS(root), rel)
		if err != nil {
			return nil, err
		}
		candidates = append(candidates, newImportCandidate(rel, bundle, warnings))
	}
	if rootIsSkill {
		bundle, warnings, err := walkFetchedSkillRoot(root, true)
		if err != nil {
			return nil, err
		}
		// The root's path is "" — the plan renders it as the archive root.
		candidates = append([]importCandidate{newImportCandidate("", bundle, warnings)}, candidates...)
	}
	if err := rejectMultiSkillTree(candidates); err != nil {
		return nil, err
	}
	return candidates, nil
}

// rejectMultiSkillTree refuses an archive that resolves more than one skill. It
// runs where the candidates are materialised, which is the one place every archive
// form goes through — a bare archive URL and a well-known entry's advertised
// archive alike — so no caller can install a tree the rule forbids, and the refusal
// happens before anything is written.
func rejectMultiSkillTree(candidates []importCandidate) error {
	if len(candidates) < 2 {
		return nil
	}
	paths := make([]string, 0, len(candidates))
	for _, cand := range candidates {
		path := cand.path
		if path == "" {
			path = "(the archive root)"
		}
		paths = append(paths, path)
	}
	shown := paths
	if len(shown) > maxNamedPaths {
		shown = shown[:maxNamedPaths]
	}
	found := strings.Join(shown, ", ")
	if extra := len(paths) - len(shown); extra > 0 {
		found += fmt.Sprintf(" and %d more", extra)
	}
	return invalidTree(fmt.Sprintf(
		"the archive holds %d skills (%s); the archive form installs one skill per archive, whose SKILL.md is at its root — a repository source is the form that installs several",
		len(paths), found))
}

// fetchWellKnownSkillMD fetches one advertised SKILL.md and verifies the digest
// the index published.
func (h *Handler) fetchWellKnownSkillMD(ctx context.Context, artifact WellKnownArtifact) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, importArtifactTimeout)
	defer cancel()

	body, err := h.openWellKnownArtifact(ctx, artifact)
	if err != nil {
		return nil, err
	}
	defer func() { _ = body.Close() }()

	limit := int64(h.repo.MaxContentSize())
	data, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil {
		return nil, &apperror.Error{
			HTTPStatus: http.StatusBadGateway,
			Code:       CodeSourceUpstream,
			Message:    fmt.Sprintf("could not read the artifact at %s", artifact.URL),
			Internal:   err,
		}
	}
	if int64(len(data)) > limit {
		return nil, apperror.New(http.StatusRequestEntityTooLarge, githubfetch.CodeArchiveTooLarge, fmt.Sprintf(
			"the artifact at %s is larger than this server's %d-byte limit", artifact.URL, limit))
	}
	if err := VerifyArtifactDigest(artifact.Digest, bytes.NewReader(data)); err != nil {
		return nil, err
	}
	return data, nil
}

// fetchWellKnownArchive downloads one advertised archive and verifies it against
// the digest the index published, returning the path of the stored archive plus
// the cleanup that removes it. It streams the bytes to a temporary file while
// hashing them, so a 50 MiB archive is never buffered in memory, and nothing is
// extracted unless the digest matches — an archive is the one well-known hop
// where the index makes an integrity claim about bytes from another host.
func (h *Handler) fetchWellKnownArchive(ctx context.Context, artifact WellKnownArtifact) (string, func(), error) {
	noop := func() {}

	ctx, cancel := context.WithTimeout(ctx, importArtifactTimeout)
	defer cancel()

	// Refuse a malformed digest before paying for the download: the index, not
	// the caller, would be wrong, and there is nothing to verify against.
	advertised, err := advertisedDigestValue(artifact.Digest)
	if err != nil {
		return "", noop, err
	}

	body, err := h.openWellKnownArtifact(ctx, artifact)
	if err != nil {
		return "", noop, err
	}
	defer func() { _ = body.Close() }()

	// The cap is the shared archive one, enforced while streaming: the transfer
	// is abandoned the moment it crosses, rather than measured after the fact.
	limit := githubfetch.MaxArchiveBytes
	file, err := os.CreateTemp("", "memory-skill-import-artifact-*")
	if err != nil {
		return "", noop, apperror.NewInternal("failed to store the artifact", err)
	}
	path := file.Name()
	cleanup := func() { _ = os.Remove(path) }

	sum := sha256.New()
	written, copyErr := io.Copy(io.MultiWriter(file, sum), io.LimitReader(body, limit+1))
	closeErr := file.Close()
	if copyErr != nil {
		cleanup()
		return "", noop, &apperror.Error{
			HTTPStatus: http.StatusBadGateway,
			Code:       CodeSourceUpstream,
			Message:    fmt.Sprintf("could not read the artifact at %s", artifact.URL),
			Internal:   copyErr,
		}
	}
	if written > limit {
		cleanup()
		return "", noop, apperror.New(http.StatusRequestEntityTooLarge, githubfetch.CodeArchiveTooLarge, fmt.Sprintf(
			"the artifact at %s is larger than the %d-byte archive limit", artifact.URL, limit))
	}
	if closeErr != nil {
		cleanup()
		return "", noop, apperror.NewInternal("failed to store the artifact", closeErr)
	}
	if err := verifyDigestSum(advertised, sum.Sum(nil)); err != nil {
		cleanup()
		return "", noop, err
	}
	return path, cleanup, nil
}

// openWellKnownArtifact performs the one allowlisted hop to the artifact an index
// advertised and returns its body. It is the single place that hop is built, so
// the SKILL.md and archive kinds cannot disagree about the guard. It never sets
// an Authorization header: this hop holds no credential, so a caller-supplied
// token has no path to an index host whatever the artifact's kind.
func (h *Handler) openWellKnownArtifact(ctx context.Context, artifact WellKnownArtifact) (io.ReadCloser, error) {
	if err := outbound.ValidateURL(ctx, artifact.URL, h.imports.Policy); err != nil {
		return nil, apperror.New(http.StatusBadGateway, CodeSourceUpstream, fmt.Sprintf(
			"the artifact at %s cannot be fetched: %v", artifact.URL, err))
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, artifact.URL, nil)
	if err != nil {
		return nil, apperror.New(http.StatusBadGateway, CodeSourceUpstream,
			fmt.Sprintf("the artifact at %s is not a valid request URL", artifact.URL))
	}
	// No Authorization header, ever: this method holds no credential to send.
	client := outbound.NewAllowlistedClient(artifact.URL, h.imports.Policy, h.imports.Transport, importArtifactTimeout)
	resp, err := client.Do(req)
	if err != nil {
		return nil, &apperror.Error{
			HTTPStatus: http.StatusBadGateway,
			Code:       CodeSourceUpstream,
			Message:    fmt.Sprintf("could not fetch the artifact at %s: %v", artifact.URL, outboundReason(err)),
			Internal:   err,
		}
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		_ = resp.Body.Close()
		return nil, apperror.New(http.StatusBadGateway, CodeSourceUpstream, fmt.Sprintf(
			"the artifact at %s answered %d", artifact.URL, resp.StatusCode))
	}
	return resp.Body, nil
}

// extractWellKnownArchive extracts an already-verified archive under a fresh
// directory and reads the skills it holds. The extraction directory matches the
// staging prefix so a leaked one is as visible as a leaked staging directory.
func (h *Handler) extractWellKnownArchive(archivePath string) ([]importCandidate, error) {
	dest, err := os.MkdirTemp("", "memory-skill-import-*")
	if err != nil {
		return nil, apperror.NewInternal("failed to stage the archive", err)
	}
	defer func() { _ = os.RemoveAll(dest) }()

	// ExtractArchiveFile dispatches on the file's content, so a .zip artifact
	// imports exactly as a .tar.gz one does; the caps are the production limits.
	if err := githubfetch.ExtractArchiveFile(archivePath, dest); err != nil {
		return nil, err
	}
	return h.candidatesFromTree(dest)
}

// newImportCandidate converts a parsed bundle into a plan candidate and adds the
// warnings the endpoint derives from its own file set.
func newImportCandidate(dir string, bundle *Bundle, warnings []string) importCandidate {
	files := bundle.Files
	if files == nil {
		files = []SkillFile{}
	}
	cand := importCandidate{
		path:                dir,
		name:                bundle.Frontmatter.Name,
		description:         bundle.Frontmatter.Description,
		license:             bundle.Frontmatter.License,
		compatibility:       bundle.Frontmatter.Compatibility,
		allowedTools:        []string(bundle.Frontmatter.AllowedTools),
		frontmatterMetadata: bundle.Frontmatter.Metadata,
		version:             bundle.Frontmatter.Version,
		body:                bundle.Body,
		files:               files,
		warnings:            warnings,
	}
	for _, f := range files {
		if f.Mode == FileModeExec {
			cand.hasExecutable = true
			cand.warnings = append(cand.warnings, importSandboxWarning)
			break
		}
	}
	if cand.license == "" {
		cand.warnings = append(cand.warnings, importLicenseUnknownWarning)
	}
	return cand
}

// newSingleFileCandidate parses a raw SKILL.md into a one-file bundle: the body
// is the skill content and there are no sibling files.
func newSingleFileCandidate(body []byte) (importCandidate, error) {
	parsed, err := ParseSkillMarkdown(body)
	if err != nil {
		return importCandidate{}, err
	}
	if strings.TrimSpace(parsed.Body) == "" {
		return importCandidate{}, validationError(errors.New("skill has no body after its frontmatter"))
	}
	return newImportCandidate("", &Bundle{
		Frontmatter: parsed.Frontmatter,
		Body:        parsed.Body,
		Files:       []SkillFile{},
	}, nil), nil
}

// importPlanResponse builds the 200 body. Each candidate carries the action a
// confirm would take and, separately, whether the name is held by a skill this
// request cannot touch — one from another source, or one with no identity at
// all. A row this source already owns is not a conflict: confirming it either
// changes nothing or replaces it. A plan never refuses a candidate; the one
// error it can return is a scope that records this origin twice, which no
// per-candidate answer can describe honestly.
func (h *Handler) importPlanResponse(scope ImportScope, prepared *preparedImport, candidates []importCandidate, existing *importScopeIndex) (ImportPlanResponse, error) {
	plans := make([]ImportCandidatePlan, 0, len(candidates))
	var warnings []string
	for _, cand := range candidates {
		files := make([]ImportFilePlan, 0, len(cand.files))
		total := 0
		for _, f := range cand.files {
			size := len(f.Content)
			files = append(files, ImportFilePlan{Path: f.Path, Size: size, Mode: f.Mode})
			total += size
		}
		decision, err := decideImport(existing, cand, prepared.identityFor(cand))
		if err != nil {
			return ImportPlanResponse{}, err
		}
		plans = append(plans, ImportCandidatePlan{
			Path:          cand.path,
			Name:          cand.name,
			Description:   cand.description,
			License:       cand.license,
			Files:         files,
			FileCount:     len(files),
			TotalBytes:    total,
			HasExecutable: cand.hasExecutable,
			Conflict:      decision.conflict != nil,
			Action:        decision.action,
			Warnings:      cand.warnings,
		})
		warnings = append(warnings, cand.warnings...)
	}
	return ImportPlanResponse{
		Plan:       true,
		Source:     prepared.sourceInfo(),
		Commit:     prepared.commit,
		Scope:      scope,
		Candidates: plans,
		Warnings:   warnings,
	}, nil
}

// sameOrigin reports whether an existing row is the same source skill as the one
// being planned: a row is the same origin when it carries the same non-empty
// origin_id. A row with no metadata, or with no origin_id (a hand-written or
// locally imported skill), is never the same origin — there is nothing to
// compare, and treating "both empty" as equal would let an import overwrite an
// unrelated skill.
func sameOrigin(existing *Skill, identity string) bool {
	if existing == nil || existing.Metadata == nil || identity == "" {
		return false
	}
	return existing.Metadata.OriginID == identity
}

// importWouldWriteNothing is the one idempotency predicate: it reports whether
// applying cand to an existing row would write nothing at all. Both the plan's
// `unchanged` action and the confirm's skipped write come from it, so the two
// cannot disagree about what a re-install does.
//
// The anchor has to cover everything the install writes, and it cannot be a
// digest of one thing. `files_hash` is a digest over the bundle's *files*; the
// SKILL.md body is the row's content, not a bundle file (pkg/skillbundle
// deliberately excludes it), so a skill that is only a SKILL.md digests to the
// empty-set hash on every install and any body-only edit leaves files_hash
// untouched. Anchoring on files_hash alone therefore freezes every single-file
// skill after its first install and turns a body-only update into a 201 that
// records the new commit while keeping the old body — a provenance lie.
// ContentHash is the body's digest, already stored and already computed
// server-side by the store, so the second term is that — never a second hash
// invented here.
//
// The name is part of the anchor. With the row found by origin_id, a rename
// changes nothing else — same body, same files, same frontmatter — so an anchor
// over content alone would report `unchanged` and keep the old name, which is the
// opposite of what a maintainer's rename means.
//
// The frontmatter-derived values are in neither digest: an upstream license,
// description, version, compatibility, allowed-tools or `metadata:` extension map
// correction moves nothing in files_hash or content_hash, so they are compared as
// values, against exactly what the install would write. That is a comparison of
// stored state, not a third digest, and it keeps content_hash's meaning (the body)
// intact for every other reader.
func importWouldWriteNothing(existing *Skill, cand importCandidate, identity string) bool {
	if !sameOrigin(existing, identity) {
		return false
	}
	return existing.Name == cand.name &&
		existing.Metadata.FilesHash == BundleHash(importBundleFiles(cand)) &&
		existing.Metadata.ContentHash == computeContentHash(cand.body) &&
		existing.Description == cand.description &&
		existing.Metadata.License == cand.license &&
		existing.Metadata.Version == cand.version &&
		existing.Metadata.Compatibility == cand.compatibility &&
		slices.Equal(existing.Metadata.AllowedTools, cand.allowedTools) &&
		sameFrontmatterMetadata(existing.Metadata.FrontmatterMetadata, cand.frontmatterMetadata)
}

// sameFrontmatterMetadata reports whether the extension map an import would write
// is the one the row already holds. The two cannot be compared directly: the
// candidate comes from YAML, where a number is an int and a timestamp is a
// time.Time, while the row comes back from jsonb through encoding/json, where a
// number is a float64 and a timestamp is a string. Canonical JSON — the
// representation the column stores — puts both on one footing, so an identical map
// reads as no change instead of a replace on every re-install. An absent map and an
// empty one are the same skill as well: YAML decodes `metadata: {}` into an empty
// map while the column omits an empty one.
func sameFrontmatterMetadata(stored, candidate map[string]any) bool {
	if len(stored) == 0 || len(candidate) == 0 {
		return len(stored) == 0 && len(candidate) == 0
	}
	storedJSON, storedErr := json.Marshal(stored)
	candidateJSON, candidateErr := json.Marshal(candidate)
	return storedErr == nil && candidateErr == nil && bytes.Equal(storedJSON, candidateJSON)
}

// selectImportCandidates narrows the candidate set. An empty select means every
// candidate; an entry matches a candidate by name or by path, and an entry that
// matches none is a 400 naming the candidates the plan offered.
func selectImportCandidates(candidates []importCandidate, selected []string) ([]importCandidate, error) {
	if len(selected) == 0 {
		return candidates, nil
	}

	keys := make([]string, 0, len(candidates)*2)
	seenKeys := make(map[string]struct{}, len(candidates)*2)
	for _, cand := range candidates {
		for _, k := range []string{cand.name, cand.path} {
			if k == "" {
				continue
			}
			if _, ok := seenKeys[k]; ok {
				continue
			}
			seenKeys[k] = struct{}{}
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)

	chosen := make(map[int]struct{}, len(selected))
	out := make([]importCandidate, 0, len(selected))
	for _, want := range selected {
		matched := false
		for i, cand := range candidates {
			if cand.name != want && (cand.path == "" || cand.path != want) {
				continue
			}
			matched = true
			if _, dup := chosen[i]; dup {
				continue
			}
			chosen[i] = struct{}{}
			out = append(out, cand)
		}
		if !matched {
			return nil, apperror.NewBadRequest(fmt.Sprintf(
				"select entry %q names no candidate; candidates are: %s", want, strings.Join(keys, ", ")))
		}
	}
	return out, nil
}

// resolveImportSelection turns the request's candidate set into the one the plan
// reports and the confirm writes: select narrows it, and name renames the single
// candidate it may apply to. Both halves call this, so a plan cannot describe a
// request the confirm resolves differently — in particular the conflict lookup
// uses the effective (renamed) name, which is what the confirm's 409 checks.
func resolveImportSelection(candidates []importCandidate, selected []string, name string) ([]importCandidate, error) {
	out, err := selectImportCandidates(candidates, selected)
	if err != nil {
		return nil, err
	}
	if name == "" {
		return out, nil
	}
	if len(out) != 1 {
		return nil, apperror.NewBadRequest(
			"name can only be given when exactly one candidate is selected; select one skill or drop name")
	}
	if err := ValidateSkillName(name); err != nil {
		return nil, err
	}
	out[0].name = name
	return out, nil
}

// validateImportCandidate applies the create and bundle rules before any insert,
// so a bundle the store would refuse is refused before the first write.
func (h *Handler) validateImportCandidate(cand importCandidate) error {
	if err := ValidateCreateSkill(CreateSkillDTO{
		Name:        cand.name,
		Description: cand.description,
		Content:     cand.body,
	}, h.repo.MaxContentSize()); err != nil {
		return err
	}
	return ValidateBundleFiles(cand.files, h.repo.MaxFileBytes(), h.repo.MaxBundleBytes(), h.repo.MaxBundleFiles())
}

// The actions a confirm can take for one candidate. They are what the plan
// reports, so a review panel can say "new", "update" or "already installed"
// without inferring it from absent flags.
const (
	// ImportActionCreate installs a new row: the scope does not hold this skill.
	ImportActionCreate = "create"
	// ImportActionReplace updates the row this origin already owns, because the
	// content, the frontmatter-derived values or the name moved.
	ImportActionReplace = "replace"
	// ImportActionUnchanged writes nothing: the row already holds this exact
	// skill from this exact origin.
	ImportActionUnchanged = "unchanged"
)

// importDecision is what a confirm will do for one candidate, and it is decided
// for every selected candidate before the first write so a refusal cannot leave a
// half-applied request behind. The plan is built from the same function, so it
// cannot advertise an action the confirm does not take.
type importDecision struct {
	cand importCandidate
	// action is one of the ImportAction values: the write the confirm performs.
	action string
	// row is the existing row the action reads or writes — the row to replace, or
	// the row already holding an identical skill. nil only for a create.
	row *Skill
	// conflict is the refusal a confirm answers instead of writing: the name is
	// held by a skill that is not this origin. It is a value rather than an error
	// because a plan reports it per candidate instead of refusing the request.
	// action still says which write this candidate would have taken, but the confirm
	// is all-or-nothing: one conflict refuses the request, so no candidate's action
	// in that response happens.
	conflict error
}

// decideImport decides one candidate against what the target scope holds.
//
// The identity is the key and the content is the value (D2/D8), so the lookup is
// by origin_id and only falls back to name. That ordering is what makes an
// upstream rename an update instead of a second row: the row that carries this
// origin_id is this skill whatever it is currently called. A row with no
// origin_id — hand-written, legacy, or another source's — is only ever found by
// name, and a name it holds is the 409 it has always been.
//
// The returned error is not a per-candidate refusal; it means the scope itself
// cannot be read as an identity map (two rows claiming one origin), which no
// action can honestly describe.
func decideImport(index *importScopeIndex, cand importCandidate, identity string) (importDecision, error) {
	owned, err := index.rowFor(identity)
	if err != nil {
		return importDecision{}, err
	}
	// Another row holding the target name is what a rename and a fresh collision
	// have in common: the candidate cannot take it.
	held := index.byName[cand.name]

	if owned != nil {
		if held != nil && held.ID != owned.ID {
			return importDecision{
				cand:     cand,
				action:   ImportActionReplace,
				row:      owned,
				conflict: importRenameConflict(cand.name, owned.ID.String(), held.ID.String()),
			}, nil
		}
		action := ImportActionReplace
		if importWouldWriteNothing(owned, cand, identity) {
			action = ImportActionUnchanged
		}
		return importDecision{cand: cand, action: action, row: owned}, nil
	}

	if held != nil {
		return importDecision{
			cand:     cand,
			action:   ImportActionCreate,
			conflict: importNameConflict(cand.name, held.ID.String()),
		}, nil
	}
	return importDecision{cand: cand, action: ImportActionCreate}, nil
}

// importBundleFiles is a candidate's file set as the store expects it: a
// non-nil slice even when empty, because a candidate always describes a bundle
// and an empty one is authoritative (it means "this skill has no files").
func importBundleFiles(cand importCandidate) []SkillFile {
	if cand.files == nil {
		return []SkillFile{}
	}
	return cand.files
}

// installImportCandidate writes one new skill and its whole bundle in one
// transaction. A nil files slice would mean "no bundle described"; a candidate
// always describes one, even when it is empty, so the stored bundle is
// authoritative.
func (h *Handler) installImportCandidate(ctx context.Context, scope ImportScope, prepared *preparedImport, cand importCandidate) (*Skill, error) {
	skill := &Skill{
		Name:        cand.name,
		Description: cand.description,
		Content:     cand.body,
		Metadata:    prepared.metadataFor(cand, nil),
	}
	switch scope.Kind {
	case "project":
		id := scope.ID
		skill.ProjectID = &id
	case "org":
		id := scope.ID
		skill.OrgID = &id
	}
	if err := h.repo.CreateWithFiles(ctx, skill, importBundleFiles(cand)); err != nil {
		return nil, err
	}
	return skill, nil
}

// replaceImportCandidate moves an existing row and its whole bundle to new
// content in one transaction: name, description, body, provenance metadata and
// updated_at all travel with the file set, so a row can never advertise a
// description or a commit that belongs to a bundle it no longer holds. A file the
// new tree omits disappears, which is the whole point of a replace.
//
// The name is part of the replace because the origin_id is the identity and the
// name is a value the source owns: a source that renamed a skill must move the
// row it already installed, not leave a row under the old name and insert a
// second one carrying the same origin.
//
// The ordering inside the transaction is the row update first and the bundle
// second, and it is load-bearing: the bundle replacement is what writes
// metadata.files_hash, and the row update writes the metadata it was handed. Run
// the other way round, the row update would overwrite the fresh hash with the
// stale one it still carried, and the next install would think the content moved
// again. UpdateWithFiles and RenameWithFiles are the store methods with exactly
// this shape and ordering (UpdateWithFiles is shared with blueprint ingestion,
// which has the same replace semantics), so the import path reuses them instead of
// keeping a second copy of the transaction that could drift.
func (h *Handler) replaceImportCandidate(ctx context.Context, existing *Skill, prepared *preparedImport, cand importCandidate) (*Skill, error) {
	description := cand.description
	content := cand.body
	dto := &UpdateSkillDTO{
		Description: &description,
		Content:     &content,
		Metadata:    prepared.metadataFor(cand, existing.Metadata),
	}
	if cand.name != existing.Name {
		return h.repo.RenameWithFiles(ctx, existing.ID, cand.name, dto, importBundleFiles(cand))
	}
	return h.repo.UpdateWithFiles(ctx, existing.ID, dto, importBundleFiles(cand))
}

// importScopeIndex is what the target tier already holds, indexed the two ways an
// import has to ask. Names are unique per tier (the store enforces it through a
// partial index), so name is a plain map. An origin_id is unique by design rather
// than by constraint, which is why the second index keeps every row carrying one:
// a duplicate is a state the import must refuse rather than silently resolve.
type importScopeIndex struct {
	byName   map[string]*Skill
	byOrigin map[string][]*Skill
}

// rowFor returns the row this origin already owns in the scope, if any. More than
// one row carrying the identity is refused with a 409 naming both, rather than
// picking one: after this change the lookup makes that state unreachable, so
// finding it means something wrote outside this path and the import cannot know
// which row is the truth.
func (x *importScopeIndex) rowFor(identity string) (*Skill, error) {
	if identity == "" {
		return nil, nil
	}
	rows := x.byOrigin[identity]
	switch len(rows) {
	case 0:
		return nil, nil
	case 1:
		return rows[0], nil
	}
	ids := make([]string, 0, len(rows))
	names := make([]string, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, row.ID.String())
		names = append(names, fmt.Sprintf("%q", row.Name))
	}
	return nil, apperror.NewConflict(fmt.Sprintf(
		"origin %q is recorded by %d skills in this scope (%s, named %s); the import cannot tell which one to update, so it wrote nothing",
		identity, len(rows), strings.Join(ids, ", "), strings.Join(names, ", ")))
}

// skillsInScope reads every skill in the target tier into the two indexes an
// import consults, so a plan can name a conflict and a confirm can decide, per
// candidate, whether this scope already holds that origin, that name, or both.
func (h *Handler) skillsInScope(ctx context.Context, scope ImportScope) (*importScopeIndex, error) {
	var (
		list []*Skill
		err  error
	)
	switch scope.Kind {
	case "project":
		list, err = h.repo.FindAll(ctx, &scope.ID, nil)
	case "org":
		list, err = h.repo.FindAll(ctx, nil, &scope.ID)
	default:
		list, err = h.repo.FindAll(ctx, nil, nil)
	}
	if err != nil {
		return nil, err
	}
	index := &importScopeIndex{
		byName:   make(map[string]*Skill, len(list)),
		byOrigin: make(map[string][]*Skill, len(list)),
	}
	for _, s := range list {
		index.byName[s.Name] = s
		if s.Metadata != nil && s.Metadata.OriginID != "" {
			index.byOrigin[s.Metadata.OriginID] = append(index.byOrigin[s.Metadata.OriginID], s)
		}
	}
	return index, nil
}

// rejectDuplicateCandidateNames refuses a tree that resolves two directories to
// one skill name. Both candidates pass every earlier check — each bundle is valid
// on its own — but the second install would 409 after the first was written, and
// the plan would offer two rows of one name. The tree is the problem, so it is
// named as such and refused before either candidate is offered or stored.
func rejectDuplicateCandidateNames(candidates []importCandidate) error {
	pathsByName := make(map[string][]string, len(candidates))
	names := make([]string, 0, len(candidates))
	for _, cand := range candidates {
		if _, seen := pathsByName[cand.name]; !seen {
			names = append(names, cand.name)
		}
		path := cand.path
		if path == "" {
			path = "(the source root)"
		}
		pathsByName[cand.name] = append(pathsByName[cand.name], path)
	}
	sort.Strings(names)
	for _, name := range names {
		paths := pathsByName[name]
		if len(paths) < 2 {
			continue
		}
		return apperror.New(http.StatusUnprocessableEntity, CodeSourceInvalidTree, fmt.Sprintf(
			"the source resolves two directories to one skill name %q (%s); a tree that names one skill twice cannot be imported",
			name, strings.Join(paths, ", ")))
	}
	return nil
}

// importNameConflict is the 409 for a skill the target scope already holds. The
// store answers the same 409 if a racing insert wins after this check; this one
// names the existing row so the caller can go to it.
func importNameConflict(name, existingID string) error {
	return apperror.NewConflict(fmt.Sprintf(
		"a skill named %q already exists in this scope (%s); choose another name or update that skill",
		name, existingID))
}

// importRenameConflict is the same refusal where the source renamed a skill it
// already installed onto a name another row holds. Both ids are named because the
// caller has to choose: the row being renamed, and the row standing in its way.
func importRenameConflict(name, ownedID, heldID string) error {
	return apperror.NewConflict(fmt.Sprintf(
		"the source renamed its skill to %q, but this scope already holds that name on another skill (%s); the skill being updated is %s, so rename or remove the other one first",
		name, heldID, ownedID))
}

// importRelPath expresses a candidate path relative to the fetched root.
func importRelPath(candidatePath, rootPath string) string {
	if rootPath == "" {
		return candidatePath
	}
	if candidatePath == rootPath {
		return ""
	}
	return strings.TrimPrefix(candidatePath, rootPath+"/")
}

// githubSourceURL is the browsable location of the source at the commit, which
// is what provenance will store as source_url (task 3.5).
func githubSourceURL(src Source, commit string) string {
	base := "https://github.com/" + src.Owner + "/" + src.Repo
	if commit != "" {
		base += "/tree/" + commit
	}
	if src.Path != "" {
		base += "/" + src.Path
	}
	return base
}

// mustRel renders a path relative to root. Both arguments come from one
// filepath.WalkDir, so Rel cannot fail.
func mustRel(root, p string) string {
	rel, err := filepath.Rel(root, p)
	if err != nil {
		return p
	}
	return rel
}
