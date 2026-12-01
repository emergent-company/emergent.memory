package blueprints

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/labstack/echo/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/internal/testdb"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
	"github.com/emergent-company/emergent.memory/pkg/auth"
	"github.com/emergent-company/emergent.memory/pkg/githubfetch"
	"github.com/google/uuid"
)

// ──────────────────────────────────────────────
// URL guard
// ──────────────────────────────────────────────

func TestParseGitHubURL_Guard(t *testing.T) {
	t.Parallel()

	valid := []struct {
		name  string
		in    string
		refOv string
		org   string
		repo  string
		ref   string
	}{
		{"bare", "https://github.com/org/repo", "", "org", "repo", "HEAD"},
		{"git suffix", "https://github.com/org/repo.git", "", "org", "repo", "HEAD"},
		{"fragment ref", "https://github.com/org/repo#v1.2.3", "", "org", "repo", "v1.2.3"},
		{"tree ref", "https://github.com/org/repo/tree/main", "", "org", "repo", "main"},
		{"tree nested ref", "https://github.com/org/repo/tree/feature/x", "", "org", "repo", "feature/x"},
		{"explicit override wins", "https://github.com/org/repo#dev", "v9", "org", "repo", "v9"},
		{"trailing slash", "https://github.com/org/repo/", "", "org", "repo", "HEAD"},
	}
	for _, tc := range valid {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			org, repo, ref, err := parseGitHubURL(tc.in, tc.refOv)
			require.NoError(t, err)
			assert.Equal(t, tc.org, org)
			assert.Equal(t, tc.repo, repo)
			assert.Equal(t, tc.ref, ref)
		})
	}

	invalid := []struct {
		name string
		in   string
	}{
		{"http scheme", "http://github.com/org/repo"},
		{"git scheme", "git://github.com/org/repo"},
		{"non-github host", "https://gitlab.com/org/repo"},
		{"lookalike host", "https://github.com.evil.com/org/repo"},
		{"ip literal", "https://127.0.0.1/org/repo"},
		{"ip literal v6", "https://[::1]/org/repo"},
		{"localhost", "https://localhost/org/repo"},
		{"port", "https://github.com:8443/org/repo"},
		{"credentials", "https://user:pass@github.com/org/repo"},
		{"no repo", "https://github.com/org"},
		{"no path", "https://github.com"},
		{"unexpected path", "https://github.com/org/repo/issues/1"},
		{"empty", ""},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, _, _, err := parseGitHubURL(tc.in, "")
			require.Error(t, err)
			apErr, ok := errors.AsType[*apperror.Error](err)
			require.True(t, ok, "want *apperror.Error, got %T", err)
			assert.Equal(t, http.StatusBadRequest, apErr.HTTPStatus)
		})
	}
}

// ──────────────────────────────────────────────
// Fetch guard: redirects, size cap, unsafe archives
// ──────────────────────────────────────────────

type tarEntry struct {
	name string
	body string
	typ  byte
	link string
}

func buildTarGz(t *testing.T, entries []tarEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		typ := e.typ
		if typ == 0 {
			typ = tar.TypeReg
		}
		hdr := &tar.Header{Name: e.name, Mode: 0o644, Typeflag: typ, Linkname: e.link}
		if typ == tar.TypeReg || typ == tar.TypeRegA {
			hdr.Size = int64(len(e.body))
		}
		require.NoError(t, tw.WriteHeader(hdr))
		if typ == tar.TypeReg || typ == tar.TypeRegA {
			_, err := tw.Write([]byte(e.body))
			require.NoError(t, err)
		}
	}
	require.NoError(t, tw.Close())
	require.NoError(t, gz.Close())
	return buf.Bytes()
}

func servingTarball(t *testing.T, body []byte) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/gzip")
		_, _ = w.Write(body)
	}))
	t.Cleanup(ts.Close)
	return ts
}

// testGitHubFetcher binds a fetcher to an httptest origin with the production
// redirect policy and the production limits. The cap-boundary tests live in
// pkg/githubfetch; the DB tests here only need a working fetch.
func testGitHubFetcher(t *testing.T, baseURL string, _, _ int64, _ int) *githubfetch.Fetcher {
	t.Helper()
	u, err := url.Parse(baseURL)
	require.NoError(t, err)
	return githubfetch.NewWith(githubfetch.Config{BaseURL: baseURL, AllowedHost: u.Host})
}

func requireAppError(t *testing.T, err error, status int) {
	t.Helper()
	require.Error(t, err)
	apErr, ok := errors.AsType[*apperror.Error](err)
	require.True(t, ok, "want *apperror.Error, got %T: %v", err, err)
	assert.Equal(t, status, apErr.HTTPStatus, "status = %d, want %d: %v", apErr.HTTPStatus, status, err)
}

// ──────────────────────────────────────────────
// Manifest loading
// ──────────────────────────────────────────────

func TestLoadBlueprintDir_ManifestFileWins(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "packs"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "packs", "p.yaml"),
		[]byte("name: from-dir\nversion: 0.0.1\nobjectTypes:\n  - name: A\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "blueprint.yaml"),
		[]byte("name: from-file\nversion: 9.9.9\npacks:\n  - name: from-file\n    version: 9.9.9\n    objectTypes:\n      - name: A\n"), 0o644))

	desc, err := loadBlueprintDir(os.DirFS(dir), ".", "fallback")
	require.NoError(t, err)
	assert.Equal(t, "from-file", desc.Name)
	assert.Equal(t, "9.9.9", desc.Version)
}

func TestLoadBlueprintLayout_AllKinds(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	require.NoError(t, os.MkdirAll(filepath.Join(dir, "schemas"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "schemas", "crm.yaml"),
		[]byte("name: crm\nversion: 2.0.0\ndescription: CRM\nauthor: me\nobjectTypes:\n  - name: Contact\n    label: Contact\n"), 0o644))

	require.NoError(t, os.MkdirAll(filepath.Join(dir, "agents"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "agents", "helper.json"),
		[]byte(`{"name":"helper","description":"helps","systemPrompt":"hi"}`), 0o644))

	require.NoError(t, os.MkdirAll(filepath.Join(dir, "skills", "greeter"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "skills", "greeter", "SKILL.md"),
		[]byte("---\nname: greeter\ndescription: says hi\n---\n\nHello.\n"), 0o644))

	require.NoError(t, os.MkdirAll(filepath.Join(dir, "seed", "objects"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "seed", "objects", "Contact.jsonl"),
		[]byte(`{"type":"Contact","key":"ada","properties":{"name":"Ada"}}`+"\n"), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "seed", "relationships"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "seed", "relationships", "knows.jsonl"),
		[]byte(`{"type":"knows","srcKey":"ada","dstKey":"grace"}`+"\n"), 0o644))

	desc, err := loadBlueprintDir(os.DirFS(dir), ".", "fallback")
	require.NoError(t, err)
	assert.Equal(t, "crm", desc.Name)
	assert.Equal(t, "2.0.0", desc.Version)
	require.Len(t, desc.Packs, 1)
	require.Len(t, desc.Agents, 1)
	require.Len(t, desc.Skills, 1)
	require.NotNil(t, desc.Seed)
	assert.Len(t, desc.Seed.Objects, 1)
	assert.Len(t, desc.Seed.Relationships, 1)
}

func TestLoadBlueprintLayout_EmptyRejected(t *testing.T) {
	t.Parallel()
	desc, err := loadBlueprintDir(os.DirFS(t.TempDir()), ".", "fallback")
	require.Nil(t, desc)
	requireAppError(t, err, http.StatusBadRequest)
}

// ──────────────────────────────────────────────
// Service import (through the existing create/publish path)
// ──────────────────────────────────────────────

func TestService_ImportFromGitHub_CreatesPublishedBlueprint(t *testing.T) {
	db := connectTestDB(t)
	svc := newServiceFromBun(t, db)
	ctx := context.Background()

	archive := buildTarGz(t, []tarEntry{
		{name: "repo-HEAD/packs/pack.yaml", body: "name: " + uniqueName("imported") + "\nversion: 3.1.4\ndescription: Imported pack\nauthor: importer\nobjectTypes:\n  - name: Thing\n    label: Thing\n"},
	})
	ts := servingTarball(t, archive)
	svc.fetcher = testGitHubFetcher(t, ts.URL, 1<<20, 1<<20, 100)

	bp, err := svc.ImportFromGitHub(ctx, "", &ImportGitHubRequest{URL: "https://github.com/org/repo"})
	require.NoError(t, err)
	assert.NotEmpty(t, bp.ID)
	assert.Equal(t, StatusPublished, bp.Status)
	assert.Equal(t, "3.1.4", bp.Version)

	var m BlueprintManifest
	require.NoError(t, json.Unmarshal(bp.Manifest, &m))
	require.Len(t, m.Packs, 1)

	// The published row is readable through the normal service read path.
	got, err := svc.GetBlueprint(ctx, "", bp.ID)
	require.NoError(t, err)
	assert.Equal(t, bp.ID, got.ID)
}

// TestService_ImportFromGitHub_PersistsSourceProvenance verifies a GitHub import
// records its source provenance on the created blueprint: kind "github", the
// normalized https://github.com/<org>/<repo> URL (no ref, no .git), and the ref
// with the "HEAD" sentinel normalized to "" (repo default branch). It also
// asserts the canonical manifest checksum is non-empty.
func TestService_ImportFromGitHub_PersistsSourceProvenance(t *testing.T) {
	db := connectTestDB(t)
	svc := newServiceFromBun(t, db)
	ctx := context.Background()

	cases := []struct {
		name        string
		url         string
		refOverride string
		wantRef     string
	}{
		{"default HEAD normalizes to empty", "https://github.com/acme/widgets", "", ""},
		{"git suffix normalizes URL", "https://github.com/acme/widgets.git", "", ""},
		{"explicit ref override", "https://github.com/acme/widgets", "v1.2.3", "v1.2.3"},
		{"tree ref", "https://github.com/acme/widgets/tree/main", "", "main"},
		{"fragment ref", "https://github.com/acme/widgets#v2.0.0", "", "v2.0.0"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			archive := buildTarGz(t, []tarEntry{
				{name: "repo-HEAD/packs/pack.yaml", body: "name: " + uniqueName("prov") + "\nversion: 1.0.0\nobjectTypes:\n  - name: Thing\n"},
			})
			ts := servingTarball(t, archive)
			svc.fetcher = testGitHubFetcher(t, ts.URL, 1<<20, 1<<20, 100)

			bp, err := svc.ImportFromGitHub(ctx, "", &ImportGitHubRequest{URL: tc.url, Ref: tc.refOverride})
			require.NoError(t, err)

			assert.Equal(t, "github", bp.SourceKind)
			assert.Equal(t, "https://github.com/acme/widgets", bp.SourceURL)
			assert.Equal(t, tc.wantRef, bp.SourceRef)
			assert.NotEmpty(t, bp.Checksum, "imported blueprint must carry a canonical manifest checksum")

			// Provenance is persisted on the row, not just the returned struct.
			stored, err := svc.repo.GetByID(ctx, "", bp.ID)
			require.NoError(t, err)
			assert.Equal(t, "github", stored.SourceKind)
			assert.Equal(t, "https://github.com/acme/widgets", stored.SourceURL)
			assert.Equal(t, tc.wantRef, stored.SourceRef)
			assert.NotEmpty(t, stored.Checksum)
		})
	}
}

// TestService_ImportFromGitHub_ProjectScoped is the positive project-scope path
// (spec: "valid manifest creates a published blueprint in the caller's
// project"): a valid archive imported for a project produces a published
// blueprint owned by that project, visible to it and invisible to any other.
func TestService_ImportFromGitHub_ProjectScoped(t *testing.T) {
	db := connectTestDB(t)
	svc := newServiceFromBun(t, db)
	ctx := context.Background()

	proj := uuid.NewString()
	other := uuid.NewString()

	archive := buildTarGz(t, []tarEntry{
		{name: "repo-HEAD/packs/pack.yaml", body: "name: " + uniqueName("proj-import") + "\nversion: 2.0.0\ndescription: Project import\nauthor: importer\nobjectTypes:\n  - name: Thing\n    label: Thing\n"},
	})
	ts := servingTarball(t, archive)
	svc.fetcher = testGitHubFetcher(t, ts.URL, 1<<20, 1<<20, 100)

	bp, err := svc.ImportFromGitHub(ctx, proj, &ImportGitHubRequest{URL: "https://github.com/org/repo"})
	require.NoError(t, err)
	require.NotNil(t, bp.ProjectID, "import must be scoped to the caller's project")
	assert.Equal(t, proj, *bp.ProjectID)
	assert.Equal(t, "project", bp.Scope())
	assert.Equal(t, StatusPublished, bp.Status)

	// Visible to the owning project, invisible to any other.
	got, err := svc.GetBlueprint(ctx, proj, bp.ID)
	require.NoError(t, err)
	assert.Equal(t, bp.ID, got.ID)
	_, err = svc.GetBlueprint(ctx, other, bp.ID)
	assertAppErrorCode(t, err, apperror.ErrNotFound.Code)

	// The persisted row carries the project scope, not just the returned struct.
	stored, err := svc.repo.GetByID(ctx, proj, bp.ID)
	require.NoError(t, err)
	require.NotNil(t, stored.ProjectID, "persisted row must carry project_id")
	assert.Equal(t, proj, *stored.ProjectID)
	assert.Equal(t, StatusPublished, stored.Status)
}

func TestService_ImportFromGitHub_InvalidURL(t *testing.T) {
	db := connectTestDB(t)
	svc := newServiceFromBun(t, db)

	_, err := svc.ImportFromGitHub(context.Background(), "", &ImportGitHubRequest{URL: "https://evil.example/org/repo"})
	requireAppError(t, err, http.StatusBadRequest)
}

// TestService_ImportFromGitHub_TokenNotPersisted verifies the private-repo
// token is used for the fetch but never lands in the stored blueprint.
func TestService_ImportFromGitHub_TokenNotPersisted(t *testing.T) {
	db := connectTestDB(t)
	svc := newServiceFromBun(t, db)
	ctx := context.Background()

	const token = "ghp_NEVER_STORE_ME"
	archive := buildTarGz(t, []tarEntry{
		{name: "repo-HEAD/packs/pack.yaml", body: "name: " + uniqueName("tok") + "\nversion: 1.0.0\nobjectTypes:\n  - name: Thing\n"},
	})
	ts := servingTarball(t, archive)
	svc.fetcher = testGitHubFetcher(t, ts.URL, 1<<20, 1<<20, 100)

	bp, err := svc.ImportFromGitHub(ctx, "", &ImportGitHubRequest{URL: "https://github.com/org/repo", Token: token})
	require.NoError(t, err)

	raw, err := json.Marshal(bp)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), token)

	stored, err := svc.repo.GetByID(ctx, "", bp.ID)
	require.NoError(t, err)
	assert.NotContains(t, string(stored.Manifest), token)
	assert.NotContains(t, stored.Description, token)
}

// TestService_ImportFromGitHub_ModelOverrides_ManifestNotRewritten verifies the
// import no longer rewrites the stored manifest: a global import (no project)
// with modelOverrides keeps the PRISTINE upstream manifest — the overrides are
// applied at apply time and persisted per-project, never baked into the row.
func TestService_ImportFromGitHub_ModelOverrides_ManifestNotRewritten(t *testing.T) {
	db := connectTestDB(t)
	svc := newServiceFromBun(t, db)
	ctx := context.Background()

	archive := buildTarGz(t, []tarEntry{
		{name: "repo-HEAD/agents/imp.yaml", body: "name: imp\ndescription: d\nmodel:\n  name: gemini-2.5-flash\n"},
		{name: "repo-HEAD/agents/other.yaml", body: "name: other\n"},
	})
	ts := servingTarball(t, archive)
	svc.fetcher = testGitHubFetcher(t, ts.URL, 1<<20, 1<<20, 100)

	bp, err := svc.ImportFromGitHub(ctx, "", &ImportGitHubRequest{
		URL:            "https://github.com/org/repo",
		ModelOverrides: map[string]string{"imp": "openai/gpt-4o"},
	})
	require.NoError(t, err)
	assert.Equal(t, StatusPublished, bp.Status)

	var m BlueprintManifest
	require.NoError(t, json.Unmarshal(bp.Manifest, &m))
	require.Len(t, m.Agents, 2)
	byName := map[string]AgentManifest{}
	for _, a := range m.Agents {
		byName[a.Name] = a
	}
	// The stored manifest is pristine: the override is NOT baked in at import.
	require.NotNil(t, byName["imp"].Model, "original agent keeps its model struct")
	assert.Equal(t, "gemini-2.5-flash", byName["imp"].Model.Name, "manifest must stay pristine")
	assert.Nil(t, byName["other"].Model, "non-matching agent must be untouched")
}

// TestService_ImportFromGitHub_ModelOverrides_PersistedProjectScoped verifies a
// project-scoped import with apply:false persists the requested overrides
// project-scoped (keyed by blueprint name) while leaving the stored manifest
// pristine.
func TestService_ImportFromGitHub_ModelOverrides_PersistedProjectScoped(t *testing.T) {
	db := connectTestDB(t)
	svc := newServiceFromBun(t, db)
	ctx := context.Background()
	_, proj := seedProject(t, db)

	name := uniqueName("imp")
	archive := buildTarGz(t, []tarEntry{
		{name: "repo-HEAD/agents/imp.yaml", body: "name: " + name + "\ndescription: d\nmodel:\n  name: gemini-2.5-flash\n"},
	})
	ts := servingTarball(t, archive)
	svc.fetcher = testGitHubFetcher(t, ts.URL, 1<<20, 1<<20, 100)

	bp, err := svc.ImportFromGitHub(ctx, proj, &ImportGitHubRequest{
		URL:            "https://github.com/org/repo",
		ModelOverrides: map[string]string{name: "openai/gpt-4o"},
	})
	require.NoError(t, err)

	// Stored manifest stays pristine.
	var m BlueprintManifest
	require.NoError(t, json.Unmarshal(bp.Manifest, &m))
	require.Len(t, m.Agents, 1)
	assert.Equal(t, "gemini-2.5-flash", m.Agents[0].Model.Name, "manifest must stay pristine")

	// Overrides are persisted project-scoped under the blueprint name.
	overrides, err := svc.GetModelOverrides(ctx, proj, bp.Name)
	require.NoError(t, err)
	assert.Equal(t, map[string]string{name: "openai/gpt-4o"}, overrides)
}

// TestService_ImportFromGitHub_AtomicRollback verifies that when Apply=true and
// apply fails, the just-published row is hard-deleted so a retry re-imports
// cleanly (no 409) instead of colliding on the (name, version).
func TestService_ImportFromGitHub_AtomicRollback(t *testing.T) {
	db := connectTestDB(t)
	svc := newApplyService(t, db)
	ctx := context.Background()
	_, proj := seedProject(t, db)

	// A bare model name fails validateManifest at apply time (the exact
	// web-UI import bug). No packs/skills/seed, so the retry's apply succeeds.
	archive := buildTarGz(t, []tarEntry{
		{name: "repo-HEAD/agents/imp.yaml", body: "name: imp\nmodel:\n  name: gemini-2.5-flash\n"},
	})
	ts := servingTarball(t, archive)
	svc.fetcher = testGitHubFetcher(t, ts.URL, 1<<20, 1<<20, 100)

	// First import+apply fails: the bare model is rejected.
	_, err := svc.ImportFromGitHub(ctx, proj, &ImportGitHubRequest{
		URL:   "https://github.com/org/repo",
		Apply: true,
	})
	require.Error(t, err)
	assertAppErrorCode(t, err, apperror.ErrBadRequest.Code)

	// The failed apply must have hard-deleted the row: no (name, version)
	// collision, no partial blueprint left behind.
	exists, err := svc.repo.ExistsByNameVersion(ctx, &proj, "imp", "1.0.0")
	require.NoError(t, err)
	assert.False(t, exists, "failed atomic import must not leave a published row")

	// Retry with the model mapped succeeds cleanly (no 409).
	bp, err := svc.ImportFromGitHub(ctx, proj, &ImportGitHubRequest{
		URL:            "https://github.com/org/repo",
		Apply:          true,
		ModelOverrides: map[string]string{"imp": "openai/gpt-4o"},
	})
	require.NoError(t, err)
	assert.Equal(t, StatusPublished, bp.Status)
}

// TestService_ImportFromGitHub_AtomicRollback_PackBearing is the regression
// guard for the rollback FK defect. A manifest that materializes a schema pack
// (creating a kb.blueprint_pack_claims row) and THEN fails during agent
// materialization must still have its just-created blueprint row deleted, so a
// retry re-imports cleanly instead of colliding on (name, version) with a 409.
// kb.blueprint_pack_claims.blueprint_id is a non-cascading FK to
// kb.blueprints(id), so before the rollback cleared the claims the delete failed
// (and the error was swallowed), leaving the row behind.
func TestService_ImportFromGitHub_AtomicRollback_PackBearing(t *testing.T) {
	db := connectTestDB(t)
	svc, _, _ := newMigrationService(t, db)
	ctx := context.Background()
	_, proj := seedProject(t, db)

	packName := uniqueName("rollback-pack")
	packYAML := `name: ` + packName + `
version: 1.0.0
objectTypes:
  - name: Widget
    label: Widget
`
	// failureLimit is an int on agents.AgentWorkConfig; a string makes
	// applyWorkConfig fail AFTER applyPacks has created and claimed the pack.
	agentYAML := `name: rollback-agent
description: d
workConfig:
  failureLimit: not-a-number
`
	archive := buildTarGz(t, []tarEntry{
		{name: "repo-HEAD/packs/pack.yaml", body: packYAML},
		{name: "repo-HEAD/agents/agent.yaml", body: agentYAML},
	})
	ts := servingTarball(t, archive)
	svc.fetcher = testGitHubFetcher(t, ts.URL, 1<<20, 1<<20, 100)

	// Import+apply fails during agent materialization, after the pack claim.
	_, err := svc.ImportFromGitHub(ctx, proj, &ImportGitHubRequest{
		URL:   "https://github.com/org/repo",
		Apply: true,
	})
	require.Error(t, err)
	assertAppErrorCode(t, err, apperror.ErrBadRequest.Code)

	// The pack claim existed before the failure, so this asserts the rollback
	// cleared it before deleting the row: the row must be gone.
	exists, err := svc.repo.ExistsByNameVersion(ctx, &proj, packName, "1.0.0")
	require.NoError(t, err)
	assert.False(t, exists, "failed atomic import with a pack must not leave a published row")

	// Retry with the agent fixed succeeds cleanly (no 409).
	fixedAgent := `name: rollback-agent
description: d
`
	archive2 := buildTarGz(t, []tarEntry{
		{name: "repo-HEAD/packs/pack.yaml", body: packYAML},
		{name: "repo-HEAD/agents/agent.yaml", body: fixedAgent},
	})
	ts2 := servingTarball(t, archive2)
	svc.fetcher = testGitHubFetcher(t, ts2.URL, 1<<20, 1<<20, 100)

	bp, err := svc.ImportFromGitHub(ctx, proj, &ImportGitHubRequest{
		URL:   "https://github.com/org/repo",
		Apply: true,
	})
	require.NoError(t, err)
	assert.Equal(t, StatusPublished, bp.Status)
}

// service path performs the same fetch+parse (and model override) but creates no
// blueprint row.
func TestService_PreviewFromGitHub_CreatesNothing(t *testing.T) {
	db := connectTestDB(t)
	svc := newServiceFromBun(t, db)
	ctx := context.Background()

	archive := buildTarGz(t, []tarEntry{
		{name: "repo-HEAD/packs/pack.yaml", body: "name: preview-pack\nversion: 1.0.0\nobjectTypes:\n  - name: Thing\n"},
	})
	ts := servingTarball(t, archive)
	svc.fetcher = testGitHubFetcher(t, ts.URL, 1<<20, 1<<20, 100)

	preview, err := svc.PreviewFromGitHub(ctx, &ImportGitHubRequest{URL: "https://github.com/org/repo"})
	require.NoError(t, err)
	assert.Equal(t, "preview-pack", preview.Name)
	assert.Equal(t, "1.0.0", preview.Version)
	var m BlueprintManifest
	require.NoError(t, json.Unmarshal(preview.Manifest, &m))
	require.Len(t, m.Packs, 1)

	// Nothing created.
	list, err := svc.ListBlueprints(ctx, "", "")
	require.NoError(t, err)
	assert.Empty(t, list)
}

// TestService_PreviewFromGitHub_AppliesModelOverrides verifies the preview still
// applies modelOverrides in memory (create-nothing) so the caller sees the
// manifest AS IT WILL BE APPLIED.
func TestService_PreviewFromGitHub_AppliesModelOverrides(t *testing.T) {
	db := connectTestDB(t)
	svc := newServiceFromBun(t, db)
	ctx := context.Background()

	archive := buildTarGz(t, []tarEntry{
		{name: "repo-HEAD/agents/imp.yaml", body: "name: imp\ndescription: d\nmodel:\n  name: gemini-2.5-flash\n"},
	})
	ts := servingTarball(t, archive)
	svc.fetcher = testGitHubFetcher(t, ts.URL, 1<<20, 1<<20, 100)

	preview, err := svc.PreviewFromGitHub(ctx, &ImportGitHubRequest{
		URL:            "https://github.com/org/repo",
		ModelOverrides: map[string]string{"imp": "openai/gpt-4o"},
	})
	require.NoError(t, err)

	var m BlueprintManifest
	require.NoError(t, json.Unmarshal(preview.Manifest, &m))
	require.Len(t, m.Agents, 1)
	require.NotNil(t, m.Agents[0].Model)
	assert.Equal(t, "openai/gpt-4o", m.Agents[0].Model.Name, "preview must reflect the override")

	// Nothing created.
	list, err := svc.ListBlueprints(ctx, "", "")
	require.NoError(t, err)
	assert.Empty(t, list)
}

// ──────────────────────────────────────────────
// Handler authorization
// ──────────────────────────────────────────────

// TestHandler_ImportBlueprint_GlobalRequiresSuperadmin is the 403 case: a plain
// member with no project context importing to the global catalogue is denied
// before any network fetch happens.
func TestHandler_ImportBlueprint_GlobalRequiresSuperadmin(t *testing.T) {
	h, _ := newAuthzHandler(t)

	body, err := json.Marshal(ImportGitHubRequest{URL: "https://github.com/org/repo"})
	require.NoError(t, err)

	c, _ := newAuthzCtx(t, http.MethodPost, "/api/blueprints/import", body, &auth.AuthUser{ID: uuid.NewString()})
	assertForbidden(t, h.ImportBlueprint(c))
}

// TestHandler_ImportBlueprint_ProjectScoped is the positive project-scoping
// handler path (task 3.1): an authenticated caller with a project context
// imports a valid archive, receives 201, and the created blueprint is published
// and owned by the caller's project.
func TestHandler_ImportBlueprint_ProjectScoped(t *testing.T) {
	h, _ := newAuthzHandler(t)
	ctx := context.Background()
	proj := uuid.NewString()

	archive := buildTarGz(t, []tarEntry{
		{name: "repo-HEAD/packs/pack.yaml", body: "name: " + uniqueName("handler-proj-import") + "\nversion: 1.0.0\nobjectTypes:\n  - name: Thing\n"},
	})
	ts := servingTarball(t, archive)
	h.svc.fetcher = testGitHubFetcher(t, ts.URL, 1<<20, 1<<20, 100)

	body, err := json.Marshal(ImportGitHubRequest{URL: "https://github.com/org/repo"})
	require.NoError(t, err)

	c, rec := newAuthzCtx(t, http.MethodPost, "/api/blueprints/import", body,
		&auth.AuthUser{ID: uuid.NewString(), ProjectID: proj})
	require.NoError(t, h.ImportBlueprint(c))
	require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())

	var bp Blueprint
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &bp))
	require.NotNil(t, bp.ProjectID, "handler import must be scoped to the caller's project")
	assert.Equal(t, proj, *bp.ProjectID)
	assert.Equal(t, StatusPublished, bp.Status)

	stored, err := h.svc.repo.GetByID(ctx, proj, bp.ID)
	require.NoError(t, err)
	require.NotNil(t, stored.ProjectID)
	assert.Equal(t, proj, *stored.ProjectID)
}

// TestRoute_ImportBlueprint_Unauthenticated401 exercises the real route
// registration: a request with no credentials is rejected by RequireAuth.
func TestRoute_ImportBlueprint_Unauthenticated401(t *testing.T) {
	ctx := context.Background()
	tdb := testdb.SetupTestDBOrFail(t, ctx, "blueprints_import_auth")
	t.Cleanup(tdb.Close)

	log := testLogger()
	userSvc := auth.NewUserProfileService(tdb.DB, log)
	mw := auth.NewMiddleware(auth.MiddlewareParams{DB: tdb.DB, Cfg: tdb.Config, Log: log, UserSvc: userSvc})

	repo := NewRepository(tdb.DB, log)
	svc := NewService(ServiceParams{Repo: repo, Log: log})
	h := NewHandler(svc)

	e := echo.New()
	e.HTTPErrorHandler = apperror.HTTPErrorHandler(log)
	RegisterRoutes(e, h, mw)

	req := httptest.NewRequest(http.MethodPost, "/api/blueprints/import",
		strings.NewReader(`{"url":"https://github.com/org/repo"}`))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusUnauthorized, rec.Code, "body: %s", rec.Body.String())
}
