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
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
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
}

// NewImportSupport builds the production support from the deployment config.
func NewImportSupport(cfg *config.Config) *ImportSupport {
	policy := outbound.Policy{}
	apiBaseURL := ""
	if cfg != nil {
		policy = cfg.Skills.ImportPolicy()
		apiBaseURL = cfg.GitHubSource.APIBaseURL
	}
	return &ImportSupport{
		Resolver: NewSourceResolver(SourceResolverConfig{APIBaseURL: apiBaseURL, Policy: policy}),
		GitHub:   githubfetch.New(),
		Archive:  githubfetch.NewArchiveFetcher(githubfetch.ArchiveConfig{Policy: policy}),
		Policy:   policy,
	}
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
type ImportCandidatePlan struct {
	Path          string           `json:"path"`
	Name          string           `json:"name"`
	Description   string           `json:"description"`
	License       string           `json:"license"`
	Files         []ImportFilePlan `json:"files"`
	FileCount     int              `json:"file_count"`
	TotalBytes    int              `json:"total_bytes"`
	HasExecutable bool             `json:"has_executable"`
	Conflict      bool             `json:"conflict"`
	Warnings      []string         `json:"warnings"`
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
// @Description  Resolves a GitHub, archive or well-known source; returns a plan (200) and writes nothing, or installs the selected candidates (201) when confirm is set. Authorization for the body-supplied scope is applied before any fetch.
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

	// Prepare resolves the source and materialises the files the install would
	// store, for both plan and confirm.
	prepared, err := h.prepareImport(ctx, req.Source, req.Token)
	if err != nil {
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

	existing, err := h.skillIDsByName(ctx, scope)
	if err != nil {
		return err
	}

	if !req.Confirm {
		return c.JSON(http.StatusOK, h.importPlanResponse(scope, prepared, existing))
	}

	selected, err := selectImportCandidates(prepared.candidates, req.Select)
	if err != nil {
		return err
	}
	if req.Name != "" {
		if len(selected) != 1 {
			return apperror.NewBadRequest(
				"name can only be given when exactly one candidate is selected; select one skill or drop name")
		}
		if err := ValidateSkillName(req.Name); err != nil {
			return err
		}
		selected[0].name = req.Name
	}

	// Validate every selected candidate, and check every target name, before the
	// first insert: a bad third bundle must not leave the first two installed.
	for _, cand := range selected {
		if err := h.validateImportCandidate(cand); err != nil {
			return err
		}
	}
	for _, cand := range selected {
		if id, ok := existing[cand.name]; ok {
			return importNameConflict(cand.name, id)
		}
	}

	installed := make([]ImportInstalledSkill, 0, len(selected))
	for _, cand := range selected {
		skill, err := h.installImportCandidate(ctx, scope, cand)
		if err != nil {
			return err
		}
		installed = append(installed, ImportInstalledSkill{
			ID:      skill.ID.String(),
			Name:    skill.Name,
			Path:    cand.path,
			Created: true,
		})
	}

	return c.JSON(http.StatusCreated, ImportInstallResponse{
		Installed: installed,
		Scope:     scope,
		Source:    prepared.sourceInfo(),
		Commit:    prepared.commit,
	})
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

func (p *preparedImport) sourceInfo() ImportSourceInfo {
	return ImportSourceInfo{Kind: p.kind, Identity: p.src.Identity(), Commit: p.commit, URL: p.url}
}

// importCandidate is one parsed skill the install could write.
type importCandidate struct {
	path          string
	name          string
	description   string
	license       string
	body          string
	files         []SkillFile
	hasExecutable bool
	warnings      []string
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
		kind:       "github",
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
		kind:       "archive",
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
		kind:       "well-known",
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

// candidatesFromTree materialises every outermost skill directory in an
// extracted archive tree. A directory that holds a SKILL.md is one skill and its
// subtree is that skill's bundle, so the walk does not descend into it.
func (h *Handler) candidatesFromTree(root string) ([]importCandidate, error) {
	if _, err := os.Stat(filepath.Join(root, SkillDirFile)); err == nil {
		bundle, warnings, err := walkFetchedSkillRoot(root, true)
		if err != nil {
			return nil, err
		}
		return []importCandidate{newImportCandidate("", bundle, warnings)}, nil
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
		if _, statErr := os.Stat(filepath.Join(p, SkillDirFile)); statErr != nil {
			return nil
		}
		dirs = append(dirs, p)
		return filepath.SkipDir
	})
	if walkErr != nil {
		return nil, apperror.NewInternal("failed to read the archive", walkErr)
	}
	if len(dirs) == 0 {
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

	candidates := make([]importCandidate, 0, len(dirs))
	for _, dir := range dirs {
		rel := ""
		if dir != root {
			rel = filepath.ToSlash(mustRel(root, dir))
		}
		bundle, warnings, err := WalkSkillDir(os.DirFS(root), rel)
		if err != nil {
			return nil, err
		}
		candidates = append(candidates, newImportCandidate(rel, bundle, warnings))
	}
	return candidates, nil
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
		path:        dir,
		name:        bundle.Frontmatter.Name,
		description: bundle.Frontmatter.Description,
		license:     bundle.Frontmatter.License,
		body:        bundle.Body,
		files:       files,
		warnings:    warnings,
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

// importPlanResponse builds the 200 body. A Conflict names an existing skill of
// the same name in the target scope; a plan never refuses because of it.
func (h *Handler) importPlanResponse(scope ImportScope, prepared *preparedImport, existing map[string]string) ImportPlanResponse {
	candidates := make([]ImportCandidatePlan, 0, len(prepared.candidates))
	var warnings []string
	for _, cand := range prepared.candidates {
		files := make([]ImportFilePlan, 0, len(cand.files))
		total := 0
		for _, f := range cand.files {
			size := len(f.Content)
			files = append(files, ImportFilePlan{Path: f.Path, Size: size, Mode: f.Mode})
			total += size
		}
		candidates = append(candidates, ImportCandidatePlan{
			Path:          cand.path,
			Name:          cand.name,
			Description:   cand.description,
			License:       cand.license,
			Files:         files,
			FileCount:     len(files),
			TotalBytes:    total,
			HasExecutable: cand.hasExecutable,
			Conflict:      existing[cand.name] != "",
			Warnings:      cand.warnings,
		})
		warnings = append(warnings, cand.warnings...)
	}
	return ImportPlanResponse{
		Plan:       true,
		Source:     prepared.sourceInfo(),
		Commit:     prepared.commit,
		Scope:      scope,
		Candidates: candidates,
		Warnings:   warnings,
	}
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

// installImportCandidate writes one skill and its whole bundle in one
// transaction. A nil files slice would mean "no bundle described"; a candidate
// always describes one, even when it is empty, so the stored bundle is
// authoritative.
func (h *Handler) installImportCandidate(ctx context.Context, scope ImportScope, cand importCandidate) (*Skill, error) {
	skill := &Skill{
		Name:        cand.name,
		Description: cand.description,
		Content:     cand.body,
	}
	switch scope.Kind {
	case "project":
		id := scope.ID
		skill.ProjectID = &id
	case "org":
		id := scope.ID
		skill.OrgID = &id
	}
	files := cand.files
	if files == nil {
		files = []SkillFile{}
	}
	if err := h.repo.CreateWithFiles(ctx, skill, files); err != nil {
		return nil, err
	}
	return skill, nil
}

// skillIDsByName maps every skill name in the target tier to its id, so a plan
// can name a conflict and a confirm can refuse it before the first insert.
func (h *Handler) skillIDsByName(ctx context.Context, scope ImportScope) (map[string]string, error) {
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
	out := make(map[string]string, len(list))
	for _, s := range list {
		out[s.Name] = s.ID.String()
	}
	return out, nil
}

// importNameConflict is the 409 for a skill the target scope already holds. The
// store answers the same 409 if a racing insert wins after this check; this one
// names the existing row so the caller can go to it.
func importNameConflict(name, existingID string) error {
	return apperror.NewConflict(fmt.Sprintf(
		"a skill named %q already exists in this scope (%s); choose another name or update that skill",
		name, existingID))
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
