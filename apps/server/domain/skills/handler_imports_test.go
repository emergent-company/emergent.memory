package skills

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	"github.com/emergent-company/emergent.memory/domain/superadmin"
	"github.com/emergent-company/emergent.memory/internal/outbound"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
	"github.com/emergent-company/emergent.memory/pkg/auth"
	"github.com/emergent-company/emergent.memory/pkg/githubfetch"
)

// The import endpoint is judged here rather than against a real origin: a
// standing test that fetches from GitHub is a test that fails when GitHub is
// slow, and the rules under test are our own. Three stand-ins cover the hops:
//
//   - apiStub (plain HTTP) is the GitHub REST origin. The resolver's HTTPClient
//     seam points at it, so a caller's source string still cannot choose the
//     origin.
//   - tarballStub (TLS) is codeload. The real githubfetch.Fetcher downloads it,
//     extracts it and enforces the production rules, so the plan's sizes and
//     modes are read from bytes that went through the same code path an install
//     uses — not from a hand-built struct.
//   - indexStub (TLS) is an operator-allowlisted host, serving an archive or a
//     discovery index plus the artifact it advertises. It records credentials so
//     a test can prove no token travels there.
//
// Everything that writes is real: the handler, the repository and the database.

// importTarEntry is one file in the fixture tarball.
type importTarEntry struct {
	body string
	mode int64
}

// importSkillMD is a valid agentskills.io SKILL.md for name.
func importSkillMD(name, license string) string {
	licenseLine := ""
	if license != "" {
		licenseLine = "license: " + license + "\n"
	}
	return "---\nname: " + name + "\ndescription: the " + name + " skill\n" + licenseLine + "---\n\n# " + name + "\n\nbody of " + name + "\n"
}

// importTarGz builds a gzipped tarball with one codeload-style wrapper
// directory, which is the shape a real repository archive has and the reason
// the extractor unwraps exactly one top-level directory.
func importTarGz(t *testing.T, entries map[string]importTarEntry) []byte {
	t.Helper()
	return importTarGzUnder(t, "skills-"+testCommit[:7]+"/", entries)
}

// importFlatTarGz is the same fixture without the wrapper directory, so the
// archive's extraction root is the skill directory itself — the transport-named
// shape a hand-built (or well-known) archive can have.
func importFlatTarGz(t *testing.T, entries map[string]importTarEntry) []byte {
	t.Helper()
	return importTarGzUnder(t, "", entries)
}

func importTarGzUnder(t *testing.T, prefix string, entries map[string]importTarEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)

	paths := make([]string, 0, len(entries))
	for p := range entries {
		paths = append(paths, p)
	}
	sort.Strings(paths)

	for _, p := range paths {
		entry := entries[p]
		body := []byte(entry.body)
		require.NoError(t, tw.WriteHeader(&tar.Header{
			Name:     prefix + p,
			Mode:     entry.mode,
			Size:     int64(len(body)),
			Typeflag: tar.TypeReg,
		}))
		_, err := tw.Write(body)
		require.NoError(t, err)
	}
	require.NoError(t, tw.Close())
	require.NoError(t, gz.Close())
	return buf.Bytes()
}

// importTreeJSON renders the GitHub tree listing for the same file set. Only
// blobs matter to candidate expansion; the sizes are what the extraction caps
// are predicted from.
func importTreeJSON(t *testing.T, entries map[string]importTarEntry) string {
	t.Helper()
	type treeEntry struct {
		Path string `json:"path"`
		Type string `json:"type"`
		SHA  string `json:"sha"`
		Size int64  `json:"size"`
	}
	tree := make([]treeEntry, 0, len(entries)+1)
	for p, e := range entries {
		tree = append(tree, treeEntry{Path: p, Type: "blob", SHA: "sha-" + p, Size: int64(len(e.body))})
	}
	sort.Slice(tree, func(i, j int) bool { return tree[i].Path < tree[j].Path })
	body, err := json.Marshal(map[string]any{"truncated": false, "tree": tree})
	require.NoError(t, err)
	return string(body)
}

// tarballStub is a TLS codeload stand-in serving one archive and recording every
// request's Authorization header.
type tarballStub struct {
	server *httptest.Server
	mu     sync.Mutex
	auth   []string
	paths  []string
}

func newTarballStub(t *testing.T, archive []byte) *tarballStub {
	t.Helper()
	stub := &tarballStub{}
	stub.server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		stub.mu.Lock()
		stub.auth = append(stub.auth, r.Header.Get("Authorization"))
		stub.paths = append(stub.paths, r.URL.Path)
		stub.mu.Unlock()
		w.Header().Set("Content-Type", "application/gzip")
		_, _ = w.Write(archive)
	}))
	t.Cleanup(stub.server.Close)
	return stub
}

func (s *tarballStub) recordedAuth() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.auth...)
}

func (s *tarballStub) transport(t *testing.T) *http.Transport {
	t.Helper()
	tr, ok := s.server.Client().Transport.(*http.Transport)
	require.True(t, ok, "httptest transport = %T, want *http.Transport", s.server.Client().Transport)
	return tr
}

// refuseGitHubFetcher fails the test if the endpoint dials the GitHub hop. An
// archive or well-known source must not reach it.
type refuseGitHubFetcher struct{ t *testing.T }

func (f refuseGitHubFetcher) Fetch(context.Context, string, string, string, string, string) (string, func(), error) {
	f.t.Helper()
	f.t.Fatalf("the GitHub tarball hop was dialled for a source that must not use it")
	return "", func() {}, nil
}

// refuseArchiveFetcher is refuseGitHubFetcher's mirror for a GitHub source.
type refuseArchiveFetcher struct{ t *testing.T }

func (f refuseArchiveFetcher) Fetch(context.Context, string) (string, func(), error) {
	f.t.Helper()
	f.t.Fatalf("the generic archive hop was dialled for a source that must not use it")
	return "", func() {}, nil
}

// transportOf returns the httptest client's base transport, which is the one
// seam the shared outbound guard wraps in a test (it trusts the stub's TLS
// certificate and cannot widen the address or redirect rule).
func (s *indexStub) transport(t *testing.T) *http.Transport {
	t.Helper()
	tr, ok := s.server.Client().Transport.(*http.Transport)
	require.True(t, ok, "httptest transport = %T, want *http.Transport", s.server.Client().Transport)
	return tr
}

// seenAuth returns the Authorization header of every recorded request.
func (s *indexStub) seenAuth() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.auth...)
}

// importHarness is one import endpoint over a fresh database.
type importHarness struct {
	handler   *Handler
	db        bun.IDB
	orgID     string
	projectID string
	support   *ImportSupport
}

func newImportHarness(t *testing.T) *importHarness {
	t.Helper()
	db := connectTestDB(t)
	repo := NewRepository(db, slog.Default())
	// The superadmin repository is wired so a global-scope test exercises the
	// real grant table rather than "module absent ⇒ denied".
	h := NewHandler(repo, slog.Default(), superadmin.NewRepository(db))
	orgID, projectID := seedProject(t, db)
	return &importHarness{handler: h, db: db, orgID: orgID, projectID: projectID}
}

// useGitHub wires the real resolver at an API stub and the real fetcher at a
// tarball stub, so plan and confirm read the bytes an install would store.
func (f *importHarness) useGitHub(t *testing.T, entries map[string]importTarEntry) (*apiStub, *tarballStub) {
	t.Helper()

	tree := importTreeJSON(t, entries)
	api := newAPIStub(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/acme/skills/commits/v1":
			_, _ = w.Write([]byte(testCommit + "\n"))
		case "/repos/acme/skills/git/trees/" + testCommit:
			writeJSON(t, w, tree)
		default:
			t.Errorf("unexpected GitHub API request %s", r.URL.RequestURI())
			http.NotFound(w, r)
		}
	})

	tarball := newTarballStub(t, importTarGz(t, entries))
	u, err := url.Parse(tarball.server.URL)
	require.NoError(t, err)

	policy := outbound.Policy{}
	f.support = &ImportSupport{
		Resolver: NewSourceResolver(SourceResolverConfig{
			APIBaseURL: api.server.URL,
			Policy:     policy,
			HTTPClient: api.server.Client(),
		}),
		GitHub: githubfetch.NewWith(githubfetch.Config{
			BaseURL:     tarball.server.URL,
			AllowedHost: u.Host,
			Client:      tarball.server.Client(),
		}),
		Archive: refuseArchiveFetcher{t: t},
		Policy:  policy,
	}
	f.handler.configureImports(f.support)
	return api, tarball
}

// useGitHubAPI wires only the resolver, for the cases that must fail during
// resolution: both fetch hops fail the test if they are dialled, because a
// source that cannot be resolved must never be downloaded.
func (f *importHarness) useGitHubAPI(t *testing.T, api *apiStub) {
	t.Helper()
	f.support = &ImportSupport{
		Resolver: resolverFor(api, outbound.Policy{}),
		GitHub:   refuseGitHubFetcher{t: t},
		Archive:  refuseArchiveFetcher{t: t},
	}
	f.handler.configureImports(f.support)
}

// useArchive wires the real archive fetcher at an allowlisted TLS origin.
func (f *importHarness) useArchive(t *testing.T, stub *indexStub) {
	t.Helper()
	policy := policyFor(t, stub)
	tr := stub.transport(t)
	f.support = &ImportSupport{
		Resolver:  NewSourceResolver(SourceResolverConfig{Policy: policy, IndexTransport: tr}),
		GitHub:    refuseGitHubFetcher{t: t},
		Archive:   githubfetch.NewArchiveFetcher(githubfetch.ArchiveConfig{Policy: policy, Transport: tr}),
		Policy:    policy,
		Transport: tr,
	}
	f.handler.configureImports(f.support)
}

// useWellKnown wires the real resolver and artifact hop at an allowlisted TLS
// index origin.
func (f *importHarness) useWellKnown(t *testing.T, stub *indexStub) {
	t.Helper()
	policy := policyFor(t, stub)
	tr := stub.transport(t)
	f.support = &ImportSupport{
		Resolver:  NewSourceResolver(SourceResolverConfig{Policy: policy, IndexTransport: tr}),
		GitHub:    refuseGitHubFetcher{t: t},
		Archive:   githubfetch.NewArchiveFetcher(githubfetch.ArchiveConfig{Policy: policy, Transport: tr}),
		Policy:    policy,
		Transport: tr,
	}
	f.handler.configureImports(f.support)
}

// post and return the recorder. The echo context and the request context both
// carry the user, because the handler reads the project id from the echo context
// and the membership helpers read the user from the request context.
func (f *importHarness) post(t *testing.T, user *auth.AuthUser, req ImportSkillRequest) (*httptest.ResponseRecorder, error) {
	t.Helper()
	body, err := json.Marshal(req)
	require.NoError(t, err)
	c, rec := newEchoCtx(t, http.MethodPost, "/api/skills/import", body, user)
	if user != nil {
		withRequestUser(c, user)
	}
	return rec, f.handler.ImportSkill(c)
}

// requireImportStatus asserts the error's status and returns it. It accepts both
// error shapes the endpoint can return: the plain *apperror.Error and the
// *apperror.StructuredHTTPError the extracted token-scope helper returns.
func requireImportStatus(t *testing.T, err error, want int) {
	t.Helper()
	require.Error(t, err)
	switch e := err.(type) {
	case *apperror.Error:
		assert.Equal(t, want, e.HTTPStatus, "unexpected status for %v", err)
	case *apperror.StructuredHTTPError:
		assert.Equal(t, want, e.HTTPStatus, "unexpected status for %v", err)
	default:
		t.Fatalf("error %T is not an apperror: %v", err, err)
	}
}

// countRows runs one scalar count.
func countRows(t *testing.T, db bun.IDB, query string, args ...any) int {
	t.Helper()
	var n int
	require.NoError(t, db.NewRaw(query, args...).Scan(context.Background(), &n))
	return n
}

// planAndConfirmSource is the standard two-skill repository fixture: one skill
// with an executable script and one data-only skill.
func planAndConfirmSource() map[string]importTarEntry {
	return map[string]importTarEntry{
		"pdf/SKILL.md":            {body: importSkillMD("pdf", "MIT"), mode: 0o644},
		"pdf/references/api.md":   {body: "# API\n", mode: 0o644},
		"pdf/scripts/run.sh":      {body: "#!/bin/sh\necho pdf\n", mode: 0o755},
		"xlsx/SKILL.md":           {body: importSkillMD("xlsx", "MIT"), mode: 0o644},
		"xlsx/references/spec.md": {body: "# spec\n", mode: 0o644},
	}
}

// TestImport_PlanWritesNothing is the contract of a plan: it reports the install
// it would perform and creates no row.
func TestImport_PlanWritesNothing(t *testing.T) {
	f := newImportHarness(t)
	f.useGitHub(t, planAndConfirmSource())
	member := seedOrgMember(t, f.db, f.orgID)

	skillsBefore := countRows(t, f.db, `SELECT count(*) FROM kb.skills`)
	filesBefore := countRows(t, f.db, `SELECT count(*) FROM kb.skill_files`)

	rec, err := f.post(t, &auth.AuthUser{ID: member}, ImportSkillRequest{
		Source:  "github:acme/skills@v1",
		Scope:   "org",
		ScopeID: f.orgID,
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, rec.Code)

	plan := decodeResponse[ImportPlanResponse](t, rec)
	assert.True(t, plan.Plan)
	assert.Equal(t, "github", plan.Source.Kind)
	assert.Equal(t, testCommit, plan.Commit)
	assert.Equal(t, ImportScope{Kind: "org", ID: f.orgID}, plan.Scope)
	require.Len(t, plan.Candidates, 2)
	assert.Equal(t, "pdf", plan.Candidates[0].Name)
	assert.Equal(t, "pdf", plan.Candidates[0].Path)
	assert.Equal(t, "xlsx", plan.Candidates[1].Name)

	// A plan is not a prediction: the files, sizes and modes are the ones the
	// install would store, read from the extracted tree.
	pdf := plan.Candidates[0]
	require.Len(t, pdf.Files, 2)
	assert.Equal(t, "references/api.md", pdf.Files[0].Path)
	assert.Equal(t, len("# API\n"), pdf.Files[0].Size)
	assert.Equal(t, FileModeData, pdf.Files[0].Mode)
	assert.Equal(t, "scripts/run.sh", pdf.Files[1].Path)
	assert.Equal(t, FileModeExec, pdf.Files[1].Mode)
	assert.Equal(t, 2, pdf.FileCount)
	assert.Equal(t, len("# API\n")+len("#!/bin/sh\necho pdf\n"), pdf.TotalBytes)
	assert.True(t, pdf.HasExecutable)

	// The endpoint already downloaded the archive, so the "compressed size is
	// unknown" caveat of a resolve-only plan would be a lie here.
	assert.NotContains(t, plan.Warnings, InstallCapsCaveat)
	for _, cand := range plan.Candidates {
		assert.NotContains(t, cand.Warnings, InstallCapsCaveat)
	}

	assert.Equal(t, skillsBefore, countRows(t, f.db, `SELECT count(*) FROM kb.skills`), "a plan writes no skill")
	assert.Equal(t, filesBefore, countRows(t, f.db, `SELECT count(*) FROM kb.skill_files`), "a plan writes no file")
}

// TestImport_ConfirmInstallsBundle is the happy path: the 201 names what it
// created, and the stored rows are the same file set the plan listed.
func TestImport_ConfirmInstallsBundle(t *testing.T) {
	f := newImportHarness(t)
	f.useGitHub(t, planAndConfirmSource())
	member := seedOrgMember(t, f.db, f.orgID)

	rec, err := f.post(t, &auth.AuthUser{ID: member}, ImportSkillRequest{
		Source:  "github:acme/skills@v1",
		Scope:   "org",
		ScopeID: f.orgID,
		Select:  []string{"pdf"},
		Confirm: true,
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, rec.Code)

	out := decodeResponse[ImportInstallResponse](t, rec)
	require.Len(t, out.Installed, 1)
	installed := out.Installed[0]
	assert.Equal(t, "pdf", installed.Name)
	assert.Equal(t, "pdf", installed.Path)
	assert.True(t, installed.Created)
	assert.NotEmpty(t, installed.ID)
	assert.Equal(t, "org", out.Scope.Kind)
	assert.Equal(t, testCommit, out.Commit)

	skillID, err := uuid.Parse(installed.ID)
	require.NoError(t, err)
	files, err := f.handler.repo.ListFiles(context.Background(), skillID)
	require.NoError(t, err)
	require.Len(t, files, 2)
	assert.Equal(t, "references/api.md", files[0].Path)
	assert.Equal(t, "scripts/run.sh", files[1].Path)
	assert.Equal(t, FileModeExec, files[1].Mode)

	// Only the selected candidate was written.
	assert.Equal(t, 1, countRows(t, f.db, `SELECT count(*) FROM kb.skills WHERE org_id = ?`, f.orgID))
}

// TestImport_PlanReportsConflictAndConfirmRefuses: a name already in the target
// scope is a plan flag and a confirm refusal, so a caller can see the collision
// before asking to write.
func TestImport_PlanReportsConflictAndConfirmRefuses(t *testing.T) {
	f := newImportHarness(t)
	f.useGitHub(t, planAndConfirmSource())
	member := seedOrgMember(t, f.db, f.orgID)

	existing := testSkill("pdf", nil)
	existing.OrgID = &f.orgID
	require.NoError(t, f.handler.repo.Create(context.Background(), existing))

	rec, err := f.post(t, &auth.AuthUser{ID: member}, ImportSkillRequest{
		Source:  "github:acme/skills@v1",
		Scope:   "org",
		ScopeID: f.orgID,
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, rec.Code)
	plan := decodeResponse[ImportPlanResponse](t, rec)
	byName := map[string]ImportCandidatePlan{}
	for _, cand := range plan.Candidates {
		byName[cand.Name] = cand
	}
	assert.True(t, byName["pdf"].Conflict, "the existing skill must be reported as a conflict")
	assert.False(t, byName["xlsx"].Conflict)

	rec, err = f.post(t, &auth.AuthUser{ID: member}, ImportSkillRequest{
		Source:  "github:acme/skills@v1",
		Scope:   "org",
		ScopeID: f.orgID,
		Select:  []string{"pdf"},
		Confirm: true,
	})
	requireImportStatus(t, err, http.StatusConflict)
	assert.Equal(t, 1, countRows(t, f.db, `SELECT count(*) FROM kb.skills WHERE org_id = ?`, f.orgID))
}

// TestImport_ConfirmRefusesMovedCommit: a confirm that names the commit its plan
// reported must not install a different revision. Nothing is written.
func TestImport_ConfirmRefusesMovedCommit(t *testing.T) {
	f := newImportHarness(t)
	f.useGitHub(t, planAndConfirmSource())
	member := seedOrgMember(t, f.db, f.orgID)

	moved := strings.Repeat("f", 40)
	rec, err := f.post(t, &auth.AuthUser{ID: member}, ImportSkillRequest{
		Source:  "github:acme/skills@v1",
		Scope:   "org",
		ScopeID: f.orgID,
		Commit:  moved,
		Confirm: true,
	})
	requireImportStatus(t, err, http.StatusConflict)
	_ = rec
	assert.Equal(t, 0, countRows(t, f.db, `SELECT count(*) FROM kb.skills WHERE org_id = ?`, f.orgID))
}

// TestImport_AuthorizationTable walks the body-scope authorization matrix: every
// refusal is decided before anything is fetched and writes nothing.
func TestImport_AuthorizationTable(t *testing.T) {
	t.Run("non-member of the org scope is refused", func(t *testing.T) {
		f := newImportHarness(t)
		f.useGitHub(t, planAndConfirmSource())
		// A second org the caller does not belong to.
		orgB := uuid.NewString()
		_, execErr := f.db.ExecContext(context.Background(), `INSERT INTO kb.orgs (id, name) VALUES (?, ?)`, orgB, "org-b")
		require.NoError(t, execErr)
		outsider := seedOrgMember(t, f.db, f.orgID) // member of orgA only

		rec, err := f.post(t, &auth.AuthUser{ID: outsider}, ImportSkillRequest{
			Source: "github:acme/skills@v1", Scope: "org", ScopeID: orgB, Confirm: true,
		})
		requireImportStatus(t, err, http.StatusForbidden)
		_ = rec
		assert.Equal(t, 0, countRows(t, f.db, `SELECT count(*) FROM kb.skills WHERE org_id = ?`, orgB))
	})

	t.Run("non-member of the project scope is refused", func(t *testing.T) {
		f := newImportHarness(t)
		f.useGitHub(t, planAndConfirmSource())
		orgB := uuid.NewString()
		projectB := uuid.NewString()
		ctx := context.Background()
		_, err := f.db.ExecContext(ctx, `INSERT INTO kb.orgs (id, name) VALUES (?, ?)`, orgB, "org-b")
		require.NoError(t, err)
		_, err = f.db.ExecContext(ctx, `INSERT INTO kb.projects (id, organization_id, name) VALUES (?, ?, ?)`,
			projectB, orgB, "project-b")
		require.NoError(t, err)
		outsider := seedOrgMember(t, f.db, f.orgID)

		rec, err := f.post(t, &auth.AuthUser{ID: outsider}, ImportSkillRequest{
			Source: "github:acme/skills@v1", Scope: "project", ScopeID: projectB, Confirm: true,
		})
		requireImportStatus(t, err, http.StatusForbidden)
		_ = rec
		assert.Equal(t, 0, countRows(t, f.db, `SELECT count(*) FROM kb.skills WHERE project_id = ?`, projectB))
	})

	t.Run("project-bound token may not name another project", func(t *testing.T) {
		f := newImportHarness(t)
		f.useGitHub(t, planAndConfirmSource())
		member := seedOrgMember(t, f.db, f.orgID)
		// The token is bound to a project that is not the one the body names.
		tokenBound := uuid.NewString()

		rec, err := f.post(t, &auth.AuthUser{ID: member, APITokenID: "token-1", APITokenProjectID: tokenBound}, ImportSkillRequest{
			Source: "github:acme/skills@v1", Scope: "project", ScopeID: f.projectID, Confirm: true,
		})
		requireImportStatus(t, err, http.StatusForbidden)
		_ = rec
		assert.Equal(t, 0, countRows(t, f.db, `SELECT count(*) FROM kb.skills WHERE project_id = ?`, f.projectID))
	})

	t.Run("global scope needs superadmin_full", func(t *testing.T) {
		f := newImportHarness(t)
		f.useGitHub(t, planAndConfirmSource())
		member := seedOrgMember(t, f.db, f.orgID)
		// A readonly grant is enough to be a superadmin and not enough to be
		// the full role a global install requires.
		_, err := f.db.ExecContext(context.Background(),
			`INSERT INTO core.superadmins (user_id, role, granted_by) VALUES (?, 'superadmin_readonly', ?)`, member, member)
		require.NoError(t, err)

		rec, err := f.post(t, &auth.AuthUser{ID: member}, ImportSkillRequest{
			Source: "github:acme/skills@v1", Scope: "global", Confirm: true,
		})
		requireImportStatus(t, err, http.StatusForbidden)
		_ = rec
		assert.Equal(t, 0, countRows(t, f.db, `SELECT count(*) FROM kb.skills WHERE project_id IS NULL AND org_id IS NULL`))
	})

	t.Run("unknown project scope_id is not found", func(t *testing.T) {
		f := newImportHarness(t)
		f.useGitHub(t, planAndConfirmSource())
		member := seedOrgMember(t, f.db, f.orgID)

		rec, err := f.post(t, &auth.AuthUser{ID: member}, ImportSkillRequest{
			Source: "github:acme/skills@v1", Scope: "project", ScopeID: uuid.NewString(), Confirm: true,
		})
		requireImportStatus(t, err, http.StatusNotFound)
		_ = rec
	})

	t.Run("unknown org scope_id is not found", func(t *testing.T) {
		f := newImportHarness(t)
		f.useGitHub(t, planAndConfirmSource())
		member := seedOrgMember(t, f.db, f.orgID)

		rec, err := f.post(t, &auth.AuthUser{ID: member}, ImportSkillRequest{
			Source: "github:acme/skills@v1", Scope: "org", ScopeID: uuid.NewString(), Confirm: true,
		})
		requireImportStatus(t, err, http.StatusNotFound)
		_ = rec
	})

	t.Run("unknown scope name is a bad request", func(t *testing.T) {
		f := newImportHarness(t)
		f.useGitHub(t, planAndConfirmSource())
		member := seedOrgMember(t, f.db, f.orgID)

		rec, err := f.post(t, &auth.AuthUser{ID: member}, ImportSkillRequest{
			Source: "github:acme/skills@v1", Scope: "team", Confirm: true,
		})
		requireImportStatus(t, err, http.StatusBadRequest)
		_ = rec
	})

	t.Run("no user is unauthorized", func(t *testing.T) {
		f := newImportHarness(t)
		f.useGitHub(t, planAndConfirmSource())

		rec, err := f.post(t, nil, ImportSkillRequest{
			Source: "github:acme/skills@v1", Scope: "org", ScopeID: f.orgID, Confirm: true,
		})
		requireImportStatus(t, err, http.StatusUnauthorized)
		_ = rec
	})
}

// TestImport_ConfirmPerScope proves an allowed caller installs into each tier it
// may name: its project, its org, and — with the full grant — globally.
func TestImport_ConfirmPerScope(t *testing.T) {
	source := map[string]importTarEntry{
		"pdf/SKILL.md": {body: importSkillMD("pdf", "MIT"), mode: 0o644},
	}

	t.Run("project", func(t *testing.T) {
		f := newImportHarness(t)
		f.useGitHub(t, source)
		member := seedOrgMember(t, f.db, f.orgID)

		rec, err := f.post(t, &auth.AuthUser{ID: member}, ImportSkillRequest{
			Source: "github:acme/skills@v1", Scope: "project", ScopeID: f.projectID, Confirm: true,
		})
		require.NoError(t, err)
		require.Equal(t, http.StatusCreated, rec.Code)
		assert.Equal(t, 1, countRows(t, f.db, `SELECT count(*) FROM kb.skills WHERE project_id = ?`, f.projectID))
	})

	t.Run("org", func(t *testing.T) {
		f := newImportHarness(t)
		f.useGitHub(t, source)
		member := seedOrgMember(t, f.db, f.orgID)

		rec, err := f.post(t, &auth.AuthUser{ID: member}, ImportSkillRequest{
			Source: "github:acme/skills@v1", Scope: "org", ScopeID: f.orgID, Confirm: true,
		})
		require.NoError(t, err)
		require.Equal(t, http.StatusCreated, rec.Code)
		assert.Equal(t, 1, countRows(t, f.db, `SELECT count(*) FROM kb.skills WHERE org_id = ? AND project_id IS NULL`, f.orgID))
	})

	t.Run("global", func(t *testing.T) {
		f := newImportHarness(t)
		f.useGitHub(t, source)
		admin := uuid.NewString()
		seedSuperadminUser(t, f.db, admin, "superadmin_full")

		rec, err := f.post(t, &auth.AuthUser{ID: admin}, ImportSkillRequest{
			Source: "github:acme/skills@v1", Scope: "global", Confirm: true,
		})
		require.NoError(t, err)
		require.Equal(t, http.StatusCreated, rec.Code)
		assert.Equal(t, 1, countRows(t, f.db,
			`SELECT count(*) FROM kb.skills WHERE project_id IS NULL AND org_id IS NULL AND name = 'pdf'`))
	})
}

// TestImport_DerivedScope: an omitted scope installs into the organisation that
// owns the caller's project, and the response says the scope was derived rather
// than named.
func TestImport_DerivedScope(t *testing.T) {
	f := newImportHarness(t)
	f.useGitHub(t, map[string]importTarEntry{
		"pdf/SKILL.md": {body: importSkillMD("pdf", "MIT"), mode: 0o644},
	})
	member := seedOrgMember(t, f.db, f.orgID)

	rec, err := f.post(t, &auth.AuthUser{ID: member, ProjectID: f.projectID}, ImportSkillRequest{
		Source: "github:acme/skills@v1",
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, rec.Code)

	plan := decodeResponse[ImportPlanResponse](t, rec)
	assert.Equal(t, ImportScope{Kind: "org", ID: f.orgID, Derived: true}, plan.Scope)
}

// TestImport_EmptyAllowlistRefusesArchive: the deployment default allows no
// non-GitHub host, and the refusal happens before any request.
func TestImport_EmptyAllowlistRefusesArchive(t *testing.T) {
	f := newImportHarness(t)
	stub := newIndexStub(t, "", func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("no request may be made for a refused archive source, saw %s", r.URL.RequestURI())
	})
	f.useArchive(t, stub)
	member := seedOrgMember(t, f.db, f.orgID)

	// Production support with an empty allowlist, which is the default.
	f.handler.configureImports(NewImportSupport(nil))

	rec, err := f.post(t, &auth.AuthUser{ID: member}, ImportSkillRequest{
		Source: stub.server.URL + "/pdf.tar.gz", Scope: "org", ScopeID: f.orgID, Confirm: true,
	})
	requireImportStatus(t, err, http.StatusBadRequest)
	_ = rec
	assert.Zero(t, stub.callCount(), "a refused source must not be fetched")
}

// TestImport_ArchiveConfirmInstalls is the generic-archive form end to end: the
// allowlist admits the host, the real fetcher extracts it, and the install
// stores the bundle.
func TestImport_ArchiveConfirmInstalls(t *testing.T) {
	archive := importTarGz(t, map[string]importTarEntry{
		"pdf/SKILL.md":          {body: importSkillMD("pdf", "Apache-2.0"), mode: 0o644},
		"pdf/references/api.md": {body: "# API\n", mode: 0o644},
	})
	stub := newIndexStub(t, "", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/artifacts/pdf.tar.gz", r.URL.Path)
		assert.Empty(t, r.Header.Get("Authorization"), "an archive host must never see a credential")
		_, _ = w.Write(archive)
	})

	f := newImportHarness(t)
	f.useArchive(t, stub)
	member := seedOrgMember(t, f.db, f.orgID)

	rec, err := f.post(t, &auth.AuthUser{ID: member}, ImportSkillRequest{
		Source:  stub.server.URL + "/artifacts/pdf.tar.gz",
		Scope:   "org",
		ScopeID: f.orgID,
		Confirm: true,
		// A token with an archive source must not travel anywhere.
		Token: "ghs_must-not-travel",
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, rec.Code)

	out := decodeResponse[ImportInstallResponse](t, rec)
	require.Len(t, out.Installed, 1)
	assert.Equal(t, "pdf", out.Installed[0].Name)
	assert.NotContains(t, rec.Body.String(), "ghs_must-not-travel")
	assert.Equal(t, stub.server.URL+"/artifacts/pdf.tar.gz", out.Source.URL)

	skillID, err := uuid.Parse(out.Installed[0].ID)
	require.NoError(t, err)
	files, err := f.handler.repo.ListFiles(context.Background(), skillID)
	require.NoError(t, err)
	require.Len(t, files, 1)
	assert.Equal(t, "references/api.md", files[0].Path)
}

// TestImport_WellKnownSkillMD installs a one-file bundle from an allowlisted
// discovery index: the artifact is the skill body, so there are no sibling files.
func TestImport_WellKnownSkillMD(t *testing.T) {
	body := importSkillMD("pdf", "MIT")
	stub := newIndexStub(t, "", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == wellKnownIndexPath {
			writeJSON(t, w, indexJSON(t,
				entry("pdf", string(WellKnownSkillMD), "/artifacts/pdf/SKILL.md", digestOf(body)),
			))
			return
		}
		assert.Equal(t, "/artifacts/pdf/SKILL.md", r.URL.Path)
		assert.Empty(t, r.Header.Get("Authorization"), "an index artifact host must never see a credential")
		_, _ = w.Write([]byte(body))
	})

	f := newImportHarness(t)
	f.useWellKnown(t, stub)
	member := seedOrgMember(t, f.db, f.orgID)

	rec, err := f.post(t, &auth.AuthUser{ID: member}, ImportSkillRequest{
		Source:  stub.server.URL + wellKnownIndexPath + "#pdf",
		Scope:   "org",
		ScopeID: f.orgID,
		Confirm: true,
		Token:   "ghs_must-not-travel",
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, rec.Code)

	out := decodeResponse[ImportInstallResponse](t, rec)
	require.Len(t, out.Installed, 1)
	assert.Equal(t, "pdf", out.Installed[0].Name)
	assert.Equal(t, "well-known", out.Source.Kind)
	assert.Empty(t, out.Source.Commit)
	assert.NotContains(t, rec.Body.String(), "ghs_must-not-travel")
	for _, header := range stub.seenAuth() {
		assert.Empty(t, header, "no hop of a well-known source may carry a credential")
	}
	assert.Equal(t, []string{wellKnownIndexPath, "/artifacts/pdf/SKILL.md"}, stub.seen(),
		"the index is read once and the one advertised artifact is fetched once")
}

// TestImport_WellKnownArchive walks the other advertised shape: an index entry
// whose artifact is an archive, so the artifact hop and the skill-directory walk
// both run for a well-known source as they do for a bare archive URL.
func TestImport_WellKnownArchive(t *testing.T) {
	archive := importTarGz(t, map[string]importTarEntry{
		"pdf/SKILL.md":          {body: importSkillMD("pdf", "MIT"), mode: 0o644},
		"pdf/references/api.md": {body: "# API\n", mode: 0o644},
	})
	stub := newIndexStub(t, "", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == wellKnownIndexPath {
			writeJSON(t, w, indexJSON(t,
				entry("pdf", string(WellKnownArchive), "/artifacts/pdf.tar.gz", digestOf(string(archive))),
			))
			return
		}
		assert.Equal(t, "/artifacts/pdf.tar.gz", r.URL.Path)
		_, _ = w.Write(archive)
	})

	f := newImportHarness(t)
	f.useWellKnown(t, stub)
	member := seedOrgMember(t, f.db, f.orgID)

	rec, err := f.post(t, &auth.AuthUser{ID: member}, ImportSkillRequest{
		Source:  stub.server.URL + wellKnownIndexPath + "#pdf",
		Scope:   "org",
		ScopeID: f.orgID,
		Confirm: true,
		// A GitHub credential supplied by the caller has no hop of its own on a
		// well-known source: not the index, not the archive artifact.
		Token: "ghs_must-not-travel",
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, rec.Code)
	assert.NotContains(t, rec.Body.String(), "ghs_must-not-travel")
	for _, header := range stub.seenAuth() {
		assert.Empty(t, header, "no hop of a well-known source may carry a credential")
	}
	assert.Equal(t, []string{wellKnownIndexPath, "/artifacts/pdf.tar.gz"}, stub.seen(),
		"the index is read once and the one advertised archive is fetched once")

	out := decodeResponse[ImportInstallResponse](t, rec)
	require.Len(t, out.Installed, 1)
	assert.Equal(t, "pdf", out.Installed[0].Name)
	skillID, err := uuid.Parse(out.Installed[0].ID)
	require.NoError(t, err)
	files, err := f.handler.repo.ListFiles(context.Background(), skillID)
	require.NoError(t, err)
	require.Len(t, files, 1)
	assert.Equal(t, "references/api.md", files[0].Path)
}

// TestImport_WellKnownArchiveDigest: an index's digest is an integrity claim
// about bytes another host serves, and an archive is exactly that hop. A served
// archive that does not hash to the advertised digest is refused before
// anything is extracted, so a tampered or stale artifact cannot install.
func TestImport_WellKnownArchiveDigest(t *testing.T) {
	archive := importTarGz(t, map[string]importTarEntry{
		"pdf/SKILL.md":          {body: importSkillMD("pdf", "MIT"), mode: 0o644},
		"pdf/references/api.md": {body: "# API\n", mode: 0o644},
	})
	// A different archive, so the advertised digest is not the served bytes'.
	other := importTarGz(t, map[string]importTarEntry{
		"pdf/SKILL.md": {body: importSkillMD("pdf", "MIT"), mode: 0o644},
	})

	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)

	stub := newIndexStub(t, "", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == wellKnownIndexPath {
			writeJSON(t, w, indexJSON(t,
				entry("pdf", string(WellKnownArchive), "/artifacts/pdf.tar.gz", digestOf(string(other))),
			))
			return
		}
		assert.Equal(t, "/artifacts/pdf.tar.gz", r.URL.Path)
		assert.Empty(t, r.Header.Get("Authorization"), "the archive hop must never carry a credential")
		_, _ = w.Write(archive)
	})

	f := newImportHarness(t)
	f.useWellKnown(t, stub)
	member := seedOrgMember(t, f.db, f.orgID)

	_, err := f.post(t, &auth.AuthUser{ID: member}, ImportSkillRequest{
		Source:  stub.server.URL + wellKnownIndexPath + "#pdf",
		Scope:   "org",
		ScopeID: f.orgID,
		Confirm: true,
		Token:   "ghs_must-not-travel",
	})
	appErr := requireAppError(t, err, http.StatusUnprocessableEntity)
	assert.Equal(t, CodeSourceDigestMismatch, appErr.Code)
	assert.ErrorIs(t, err, ErrDigestMismatch)
	assert.Equal(t, []string{wellKnownIndexPath, "/artifacts/pdf.tar.gz"}, stub.seen(),
		"the artifact was downloaded so its digest could be checked, then refused")
	assert.Zero(t, countRows(t, f.db, `SELECT count(*) FROM kb.skills WHERE org_id = ?`, f.orgID),
		"a refused artifact writes nothing")
	assert.Empty(t, stagingLeftovers(t, tmp), "nothing was extracted and no temp file was left behind")
}

// TestImport_RefusesSkillNameThatEscapesStaging: the name in a fetched SKILL.md
// is third-party content and it is used as a path component when the source's
// root is transport-named. It must be validated before anything is moved.
func TestImport_RefusesSkillNameThatEscapesStaging(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)

	archive := importFlatTarGz(t, map[string]importTarEntry{
		"SKILL.md":    {body: "---\nname: ../escape\ndescription: an escaping skill\n---\n\n# escape\n", mode: 0o644},
		"payload.txt": {body: "attacker-controlled\n", mode: 0o644},
	})
	stub := newIndexStub(t, "", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(archive)
	})
	f := newImportHarness(t)
	f.useArchive(t, stub)
	member := seedOrgMember(t, f.db, f.orgID)

	_, err := f.post(t, &auth.AuthUser{ID: member}, ImportSkillRequest{
		Source: stub.server.URL + "/pdf.tar.gz", Scope: "org", ScopeID: f.orgID, Confirm: true,
	})
	appErr := requireAppError(t, err, http.StatusUnprocessableEntity)
	assert.Equal(t, CodeSourceInvalidTree, appErr.Code)
	assert.Contains(t, appErr.Message, "../escape")

	// The staging directory lives under TMPDIR, so ".." from it resolves to
	// TMPDIR itself and the tree would have landed in TMPDIR/escape.
	assertNothingAt(t, filepath.Join(tmp, "escape"))
	assertNothingAt(t, filepath.Join(tmp, "escape", "payload.txt"))
	assert.Empty(t, stagingLeftovers(t, tmp), "no staging directory survives the refusal")
	assert.Zero(t, countRows(t, f.db, `SELECT count(*) FROM kb.skills WHERE org_id = ?`, f.orgID))
}

// TestImport_RefusesUnusableSkillName: every name a slug cannot be is a 422 about
// the source's content, and none of them leaves a directory behind.
func TestImport_RefusesUnusableSkillName(t *testing.T) {
	for _, tc := range []struct{ label, name string }{
		{"a separator", "a/b"},
		{"an absolute path", "/tmp/evil"},
		{"the empty name", ""},
		{"a bare dot segment", ".."},
	} {
		t.Run(tc.label, func(t *testing.T) {
			tmp := t.TempDir()
			t.Setenv("TMPDIR", tmp)

			archive := importFlatTarGz(t, map[string]importTarEntry{
				"SKILL.md": {body: "---\nname: " + tc.name + "\ndescription: a skill\n---\n\n# body\n", mode: 0o644},
			})
			stub := newIndexStub(t, "", func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write(archive)
			})
			f := newImportHarness(t)
			f.useArchive(t, stub)
			member := seedOrgMember(t, f.db, f.orgID)

			_, err := f.post(t, &auth.AuthUser{ID: member}, ImportSkillRequest{
				Source: stub.server.URL + "/pdf.tar.gz", Scope: "org", ScopeID: f.orgID, Confirm: true,
			})
			appErr := requireAppError(t, err, http.StatusUnprocessableEntity)
			assert.Equal(t, CodeSourceInvalidTree, appErr.Code)

			assert.Nil(t, stagingLeftovers(t, tmp), "no staging directory survives the refusal")
			assert.Zero(t, countRows(t, f.db, `SELECT count(*) FROM kb.skills WHERE org_id = ?`, f.orgID))
		})
	}
}

// TestImport_TransportNamedRootStillInstalls: the guard above must not break the
// two shapes whose fetched root is the skill directory itself — a repository
// root with no path, and an archive whose root is the skill — both of which are
// staged under the frontmatter name before the walk.
func TestImport_TransportNamedRootStillInstalls(t *testing.T) {
	entries := map[string]importTarEntry{
		"SKILL.md":      {body: importSkillMD("pdf", "MIT"), mode: 0o644},
		"references.md": {body: "# ref\n", mode: 0o644},
	}

	t.Run("a repository root with no path", func(t *testing.T) {
		f := newImportHarness(t)
		f.useGitHub(t, entries)
		member := seedOrgMember(t, f.db, f.orgID)

		rec, err := f.post(t, &auth.AuthUser{ID: member}, ImportSkillRequest{
			Source: "github:acme/skills@v1", Scope: "org", ScopeID: f.orgID, Confirm: true,
		})
		require.NoError(t, err)
		require.Equal(t, http.StatusCreated, rec.Code)

		out := decodeResponse[ImportInstallResponse](t, rec)
		require.Len(t, out.Installed, 1)
		assert.Equal(t, "pdf", out.Installed[0].Name)
		assert.Empty(t, out.Installed[0].Path, "the repository root is the skill")
		assertInstalledFiles(t, f, out.Installed[0].ID, []string{"references.md"})
	})

	t.Run("an archive whose root is the skill", func(t *testing.T) {
		archive := importFlatTarGz(t, entries)
		stub := newIndexStub(t, "", func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write(archive)
		})
		f := newImportHarness(t)
		f.useArchive(t, stub)
		member := seedOrgMember(t, f.db, f.orgID)

		rec, err := f.post(t, &auth.AuthUser{ID: member}, ImportSkillRequest{
			Source: stub.server.URL + "/pdf.tar.gz", Scope: "org", ScopeID: f.orgID, Confirm: true,
		})
		require.NoError(t, err)
		require.Equal(t, http.StatusCreated, rec.Code)

		out := decodeResponse[ImportInstallResponse](t, rec)
		require.Len(t, out.Installed, 1)
		assert.Equal(t, "pdf", out.Installed[0].Name)
		assertInstalledFiles(t, f, out.Installed[0].ID, []string{"references.md"})
	})
}

// assertNothingAt fails when anything exists at path.
func assertNothingAt(t *testing.T, path string) {
	t.Helper()
	_, err := os.Stat(path)
	assert.True(t, errors.Is(err, fs.ErrNotExist), "%s must not exist (stat: %v)", path, err)
}

// stagingLeftovers lists the directories an import stages under dir, which is
// TMPDIR for the request.
func stagingLeftovers(t *testing.T, dir string) []string {
	t.Helper()
	left, err := filepath.Glob(filepath.Join(dir, "memory-skill-import-*"))
	require.NoError(t, err)
	return left
}

// assertInstalledFiles asserts the stored bundle's file set by name.
func assertInstalledFiles(t *testing.T, f *importHarness, id string, want []string) {
	t.Helper()
	skillID, err := uuid.Parse(id)
	require.NoError(t, err)
	files, err := f.handler.repo.ListFiles(context.Background(), skillID)
	require.NoError(t, err)
	got := make([]string, 0, len(files))
	for _, file := range files {
		got = append(got, file.Path)
	}
	assert.Equal(t, want, got)
}

// TestImport_TokenOnlyReachesGitHubHops: a caller's token is a GitHub credential
// and reaches the API and tarball hops only. It is never echoed and never
// stored.
func TestImport_TokenOnlyReachesGitHubHops(t *testing.T) {
	const token = "ghs_supersecret"
	f := newImportHarness(t)
	api, tarball := f.useGitHub(t, map[string]importTarEntry{
		"pdf/SKILL.md": {body: importSkillMD("pdf", "MIT"), mode: 0o644},
	})
	member := seedOrgMember(t, f.db, f.orgID)

	rec, err := f.post(t, &auth.AuthUser{ID: member}, ImportSkillRequest{
		Source:  "github:acme/skills@v1",
		Scope:   "org",
		ScopeID: f.orgID,
		Confirm: true,
		Token:   token,
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, rec.Code)

	// The API hop carried it as a bearer credential.
	calls := api.recorded()
	require.NotEmpty(t, calls)
	for _, call := range calls {
		assert.Equal(t, "Bearer "+token, call.auth, "GitHub API hop %s must carry the token", call.uri)
	}

	// The codeload hop carried it, and the tarball URL names owner/repo/ref
	// rather than anything the token could have redirected.
	require.Len(t, tarball.recordedAuth(), 1)
	assert.Equal(t, "token "+token, tarball.recordedAuth()[0])

	// Nothing echoed it, and no row holds it.
	assert.NotContains(t, rec.Body.String(), token)
	assert.Zero(t, countRows(t, f.db, `SELECT count(*) FROM kb.skills WHERE metadata::text LIKE ?`, "%"+token+"%"))
	assert.Zero(t, countRows(t, f.db, `SELECT count(*) FROM kb.skill_files WHERE content::text LIKE ?`, "%"+token+"%"))
}

// TestImport_UniqueViolationRaceAnswers409: the handler pre-checks the target
// name, but two racing confirms can both pass it. The store answers the loser
// with the same 409, so the endpoint never becomes a 500 under a race.
func TestImport_UniqueViolationRaceAnswers409(t *testing.T) {
	f := newImportHarness(t)
	ctx := context.Background()
	first := testSkill("pdf", nil)
	first.OrgID = &f.orgID
	require.NoError(t, f.handler.repo.Create(ctx, first))

	second := testSkill("pdf", nil)
	second.OrgID = &f.orgID
	err := f.handler.repo.CreateWithFiles(ctx, second, []SkillFile{})
	requireImportStatus(t, err, http.StatusConflict)
}

// TestImport_SelectAndNameValidation covers the body rules that do not need a
// database: an unknown select entry lists what was offered, and a name is only
// legal for one selected candidate.
func TestImport_SelectAndNameValidation(t *testing.T) {
	f := newImportHarness(t)
	f.useGitHub(t, planAndConfirmSource())
	member := seedOrgMember(t, f.db, f.orgID)
	user := &auth.AuthUser{ID: member}

	rec, err := f.post(t, user, ImportSkillRequest{
		Source: "github:acme/skills@v1", Scope: "org", ScopeID: f.orgID,
		Select: []string{"docx"}, Confirm: true,
	})
	requireImportStatus(t, err, http.StatusBadRequest)
	_ = rec

	rec, err = f.post(t, user, ImportSkillRequest{
		Source: "github:acme/skills@v1", Scope: "org", ScopeID: f.orgID,
		Name: "renamed", Confirm: true,
	})
	requireImportStatus(t, err, http.StatusBadRequest)
	_ = rec

	assert.Equal(t, 0, countRows(t, f.db, `SELECT count(*) FROM kb.skills WHERE org_id = ?`, f.orgID))
}

// TestImport_RenameSingleSelectedCandidate: name is legal for exactly one
// selected candidate, and it is the stored name.
func TestImport_RenameSingleSelectedCandidate(t *testing.T) {
	f := newImportHarness(t)
	f.useGitHub(t, planAndConfirmSource())
	member := seedOrgMember(t, f.db, f.orgID)

	rec, err := f.post(t, &auth.AuthUser{ID: member}, ImportSkillRequest{
		Source:  "github:acme/skills@v1",
		Scope:   "org",
		ScopeID: f.orgID,
		Select:  []string{"pdf"},
		Name:    "pdf-tools",
		Confirm: true,
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, rec.Code)

	out := decodeResponse[ImportInstallResponse](t, rec)
	require.Len(t, out.Installed, 1)
	assert.Equal(t, "pdf-tools", out.Installed[0].Name)
	assert.Equal(t, 1, countRows(t, f.db, `SELECT count(*) FROM kb.skills WHERE org_id = ? AND name = ?`, f.orgID, "pdf-tools"))
}

// TestImport_NoSupportAnswers503: a process that built the handler without the
// outbound half (a route test elsewhere) fails this endpoint closed rather than
// panicking.
func TestImport_NoSupportAnswers503(t *testing.T) {
	f := newImportHarness(t)
	member := seedOrgMember(t, f.db, f.orgID)

	rec, err := f.post(t, &auth.AuthUser{ID: member}, ImportSkillRequest{
		Source: "github:acme/skills@v1", Scope: "org", ScopeID: f.orgID,
	})
	requireImportStatus(t, err, http.StatusServiceUnavailable)
	_ = rec
}

// TestImport_StatusCodesFromTheSpec pins the remaining documented codes on the
// paths that produce them, so the status table in the spec is covered end to end
// rather than only in the resolver's own tests.
func TestImport_StatusCodesFromTheSpec(t *testing.T) {
	t.Run("an archive with no SKILL.md is 422", func(t *testing.T) {
		archive := importTarGz(t, map[string]importTarEntry{
			"docs/readme.md": {body: "# nothing here\n", mode: 0o644},
		})
		stub := newIndexStub(t, "", func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write(archive)
		})
		f := newImportHarness(t)
		f.useArchive(t, stub)
		member := seedOrgMember(t, f.db, f.orgID)

		_, err := f.post(t, &auth.AuthUser{ID: member}, ImportSkillRequest{
			Source: stub.server.URL + "/pdf.tar.gz", Scope: "org", ScopeID: f.orgID, Confirm: true,
		})
		appErr := requireAppError(t, err, http.StatusUnprocessableEntity)
		assert.Contains(t, appErr.Message, "SKILL.md")
		assert.Equal(t, 0, countRows(t, f.db, `SELECT count(*) FROM kb.skills WHERE org_id = ?`, f.orgID))
	})

	t.Run("an upstream failure is 502", func(t *testing.T) {
		api := newAPIStub(t, func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "boom", http.StatusInternalServerError)
		})
		f := newImportHarness(t)
		f.useGitHubAPI(t, api)
		member := seedOrgMember(t, f.db, f.orgID)

		_, err := f.post(t, &auth.AuthUser{ID: member}, ImportSkillRequest{
			Source: "github:acme/skills@v1", Scope: "org", ScopeID: f.orgID,
		})
		requireImportStatus(t, err, http.StatusBadGateway)
	})

	t.Run("an unknown repository is 404", func(t *testing.T) {
		api := newAPIStub(t, func(w http.ResponseWriter, r *http.Request) {
			http.NotFound(w, r)
		})
		f := newImportHarness(t)
		f.useGitHubAPI(t, api)
		member := seedOrgMember(t, f.db, f.orgID)

		_, err := f.post(t, &auth.AuthUser{ID: member}, ImportSkillRequest{
			Source: "github:acme/missing@v1", Scope: "org", ScopeID: f.orgID,
		})
		requireImportStatus(t, err, http.StatusNotFound)
	})
}
