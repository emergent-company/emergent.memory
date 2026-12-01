package skills

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/internal/outbound"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
	"github.com/emergent-company/emergent.memory/pkg/auth"
	"github.com/emergent-company/emergent.memory/pkg/githubfetch"
)

// These tests are about what an applied import records (task 3.5) and what a
// second, third and conflicting install does to the row (task 3.6). They assert
// against the persisted row rather than the response, because the provenance is
// a store-level fact: the endpoint's 201 says which id it wrote, and the row is
// what a later re-install reads to decide whether anything changed.

// importSkillMDVersioned is importSkillMD plus the optional legacy version
// field, which an install records at metadata.version.
func importSkillMDVersioned(name, license, version string) string {
	return "---\nname: " + name + "\ndescription: the " + name + " skill\n" +
		"license: " + license + "\nversion: " + version + "\n---\n\n# " + name + "\n\nbody of " + name + "\n"
}

// useGitHubAt wires the real GitHub hops at one commit and one file set, so a
// test can move the source between installs the way a real repository moves.
// useGitHub is the fixed-commit shorthand most tests use.
func (f *importHarness) useGitHubAt(t *testing.T, commit string, entries map[string]importTarEntry) {
	t.Helper()

	tree := importTreeJSON(t, entries)
	api := newAPIStub(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/acme/skills/commits/v1":
			_, _ = w.Write([]byte(commit + "\n"))
		case "/repos/acme/skills/git/trees/" + commit:
			writeJSON(t, w, tree)
		default:
			t.Errorf("unexpected GitHub API request %s", r.URL.RequestURI())
			http.NotFound(w, r)
		}
	})

	tarball := newTarballStub(t, importTarGzUnder(t, "skills-"+commit[:7]+"/", entries))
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
}

// skillRow reads the stored row an install reported, which is where provenance
// actually lives.
func (f *importHarness) skillRow(t *testing.T, id string) *Skill {
	t.Helper()
	skillID, err := uuid.Parse(id)
	require.NoError(t, err)
	row, err := f.handler.repo.FindByID(context.Background(), skillID)
	require.NoError(t, err)
	return row
}

// storedFiles reads a skill's whole bundle, content included, so the stored
// files_hash can be recomputed independently of the store.
func (f *importHarness) storedFiles(t *testing.T, id string) []SkillFile {
	t.Helper()
	skillID, err := uuid.Parse(id)
	require.NoError(t, err)
	files, err := f.handler.repo.ListFilesWithContent(context.Background(), skillID)
	require.NoError(t, err)
	return files
}

// TestImport_RecordsGitHubProvenance asserts every provenance field and both
// server-computed hashes for a scripted GitHub bundle.
func TestImport_RecordsGitHubProvenance(t *testing.T) {
	skillMD := importSkillMDVersioned("pdf", "MIT", "1.4.0")
	f := newImportHarness(t)
	f.useGitHubAt(t, testCommit, map[string]importTarEntry{
		"pdf/SKILL.md":          {body: skillMD, mode: 0o644},
		"pdf/references/api.md": {body: "# API\n", mode: 0o644},
		"pdf/scripts/run.sh":    {body: "#!/bin/sh\necho pdf\n", mode: 0o755},
	})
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
	// The plan-level source identity names the repository the caller gave; the
	// row's origin_id names the skill inside it.
	assert.Equal(t, "github:acme/skills", out.Source.Identity)

	row := f.skillRow(t, out.Installed[0].ID)
	require.NotNil(t, row.Metadata)
	meta := row.Metadata

	// D2: identity carries no revision, the revision is its own field.
	assert.Equal(t, "github", meta.Source)
	assert.Equal(t, "github:acme/skills:pdf", meta.OriginID)
	assert.Equal(t, testCommit, meta.OriginCommit)
	assert.Equal(t, "https://github.com/acme/skills/tree/"+testCommit, meta.SourceURL)
	assert.Equal(t, "MIT", meta.License)
	assert.Equal(t, "1.4.0", meta.Version)

	// Both hashes are computed by the store from what it wrote, not taken from
	// the request, so they can be recomputed from the stored row.
	parsed, err := ParseSkillMarkdown([]byte(skillMD))
	require.NoError(t, err)
	assert.Equal(t, parsed.Body, row.Content)
	assert.Equal(t, computeContentHash(row.Content), meta.ContentHash)

	files := f.storedFiles(t, out.Installed[0].ID)
	require.Len(t, files, 2)
	assert.NotEmpty(t, meta.FilesHash)
	assert.Equal(t, BundleHash(files), meta.FilesHash)
}

// TestImport_ArchiveProvenanceHasNoCommit: an archive names no revision, so
// origin_commit is empty and source_url is the archive's own location.
func TestImport_ArchiveProvenanceHasNoCommit(t *testing.T) {
	archive := importTarGz(t, map[string]importTarEntry{
		"pdf/SKILL.md": {body: importSkillMD("pdf", "Apache-2.0"), mode: 0o644},
	})
	stub := newIndexStub(t, "", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/artifacts/pdf.tar.gz", r.URL.Path)
		_, _ = w.Write(archive)
	})

	f := newImportHarness(t)
	f.useArchive(t, stub)
	member := seedOrgMember(t, f.db, f.orgID)

	archiveURL := stub.server.URL + "/artifacts/pdf.tar.gz"
	rec, err := f.post(t, &auth.AuthUser{ID: member}, ImportSkillRequest{
		Source:  archiveURL,
		Scope:   "org",
		ScopeID: f.orgID,
		Confirm: true,
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, rec.Code)

	out := decodeResponse[ImportInstallResponse](t, rec)
	require.Len(t, out.Installed, 1)

	meta := f.skillRow(t, out.Installed[0].ID).Metadata
	require.NotNil(t, meta)
	assert.Equal(t, "archive", meta.Source)
	assert.Equal(t, "archive:"+archiveURL, meta.OriginID)
	assert.Empty(t, meta.OriginCommit)
	assert.Equal(t, archiveURL, meta.SourceURL)
	assert.Equal(t, "Apache-2.0", meta.License)
	assert.Empty(t, meta.Version)
	assert.NotEmpty(t, meta.FilesHash)
}

// TestImport_WellKnownRawFileProvenance: an entry advertising a raw SKILL.md has
// no repository and no commit, and source_url is the location the index
// advertised rather than the index itself.
func TestImport_WellKnownRawFileProvenance(t *testing.T) {
	body := importSkillMD("pdf", "MIT")
	advertised := "/artifacts/pdf/SKILL.md"
	stub := newIndexStub(t, "", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == wellKnownIndexPath {
			writeJSON(t, w, indexJSON(t,
				entry("pdf", string(WellKnownSkillMD), advertised, digestOf(body)),
			))
			return
		}
		assert.Equal(t, advertised, r.URL.Path)
		_, _ = w.Write([]byte(body))
	})

	f := newImportHarness(t)
	f.useWellKnown(t, stub)
	member := seedOrgMember(t, f.db, f.orgID)

	indexURL := stub.server.URL + wellKnownIndexPath
	rec, err := f.post(t, &auth.AuthUser{ID: member}, ImportSkillRequest{
		Source:  indexURL + "#pdf",
		Scope:   "org",
		ScopeID: f.orgID,
		Confirm: true,
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, rec.Code)

	out := decodeResponse[ImportInstallResponse](t, rec)
	require.Len(t, out.Installed, 1)

	meta := f.skillRow(t, out.Installed[0].ID).Metadata
	require.NotNil(t, meta)
	assert.Equal(t, "well-known", meta.Source)
	assert.Equal(t, "well-known:"+indexURL+"#pdf", meta.OriginID)
	assert.Empty(t, meta.OriginCommit)
	assert.Equal(t, stub.server.URL+advertised, meta.SourceURL)
	assert.Equal(t, "MIT", meta.License)
	// A raw SKILL.md is a one-file bundle: no sibling files, and the hash is the
	// hash of that empty file set rather than an absent one.
	assert.Equal(t, BundleHash([]SkillFile{}), meta.FilesHash)
}

// TestImport_ReinstallIsIdempotent: installing the same source twice leaves one
// row, an unchanged files_hash and a second response reporting created: false.
func TestImport_ReinstallIsIdempotent(t *testing.T) {
	f := newImportHarness(t)
	f.useGitHubAt(t, testCommit, map[string]importTarEntry{
		"pdf/SKILL.md":          {body: importSkillMD("pdf", "MIT"), mode: 0o644},
		"pdf/references/api.md": {body: "# API\n", mode: 0o644},
	})
	member := seedOrgMember(t, f.db, f.orgID)

	install := func() ImportInstalledSkill {
		t.Helper()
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
		return out.Installed[0]
	}

	first := install()
	assert.True(t, first.Created)
	before := f.skillRow(t, first.ID)

	second := install()
	assert.False(t, second.Created, "a retried install at the same content creates nothing")
	assert.Equal(t, first.ID, second.ID, "the second install names the same skill")

	after := f.skillRow(t, first.ID)
	assert.Equal(t, before.Metadata.FilesHash, after.Metadata.FilesHash, "identical content must not move the digest")
	assert.Equal(t, before.UpdatedAt, after.UpdatedAt, "an idempotent install writes nothing, not even updated_at")

	assert.Equal(t, 1, countRows(t, f.db, `SELECT count(*) FROM kb.skills WHERE org_id = ?`, f.orgID))
	// SKILL.md is the row's content, not a bundle file, so one sibling remains.
	assert.Equal(t, 1, countRows(t, f.db, `SELECT count(*) FROM kb.skill_files WHERE skill_id = ?`, first.ID))
}

// TestImport_NewerCommitReplacesBundle: the same identity at a newer commit
// whose tree omits a file replaces the bundle, so the omitted file is gone, the
// digest moves and origin_commit names the new revision.
func TestImport_NewerCommitReplacesBundle(t *testing.T) {
	older := "1111111111111111111111111111111111111111"
	newer := "2222222222222222222222222222222222222222"

	f := newImportHarness(t)
	f.useGitHubAt(t, older, map[string]importTarEntry{
		"pdf/SKILL.md":           {body: importSkillMD("pdf", "MIT"), mode: 0o644},
		"pdf/references/api.md":  {body: "# API\n", mode: 0o644},
		"pdf/scripts/legacy.sh":  {body: "#!/bin/sh\n", mode: 0o755},
		"pdf/references/spec.md": {body: "# spec\n", mode: 0o644},
	})
	member := seedOrgMember(t, f.db, f.orgID)

	install := func() ImportInstalledSkill {
		t.Helper()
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
		return out.Installed[0]
	}

	first := install()
	require.True(t, first.Created)
	before := f.skillRow(t, first.ID)
	assert.Equal(t, older, before.Metadata.OriginCommit)
	require.Len(t, f.storedFiles(t, first.ID), 3)

	// Upstream moves: same skill, same identity, one file dropped.
	f.useGitHubAt(t, newer, map[string]importTarEntry{
		"pdf/SKILL.md":          {body: importSkillMD("pdf", "MIT"), mode: 0o644},
		"pdf/references/api.md": {body: "# API v2\n", mode: 0o644},
	})
	second := install()
	assert.False(t, second.Created, "the row is replaced, not created")
	assert.Equal(t, first.ID, second.ID)

	after := f.skillRow(t, first.ID)
	assert.Equal(t, newer, after.Metadata.OriginCommit, "the revision moves with the bundle")
	assert.Equal(t, "https://github.com/acme/skills/tree/"+newer, after.Metadata.SourceURL)
	assert.NotEqual(t, before.Metadata.FilesHash, after.Metadata.FilesHash)

	paths := make([]string, 0, 2)
	for _, file := range f.storedFiles(t, first.ID) {
		paths = append(paths, file.Path)
	}
	// SKILL.md is the row's content, so the bundle is its siblings only.
	assert.Equal(t, []string{"references/api.md"}, paths,
		"a file the new tree omits is gone from the bundle")
	assert.Equal(t, 1, countRows(t, f.db, `SELECT count(*) FROM kb.skills WHERE org_id = ?`, f.orgID))
}

// TestImport_SameNameDifferentOriginStillConflicts: idempotency is keyed on the
// identity, so a row of the same name from another source is still a 409 and
// nothing is overwritten.
func TestImport_SameNameDifferentOriginStillConflicts(t *testing.T) {
	f := newImportHarness(t)
	f.useGitHubAt(t, testCommit, map[string]importTarEntry{
		"pdf/SKILL.md": {body: importSkillMD("pdf", "MIT"), mode: 0o644},
	})
	member := seedOrgMember(t, f.db, f.orgID)

	existing := testSkill("pdf", nil)
	existing.OrgID = &f.orgID
	existing.Metadata = &SkillMetadata{
		Source:   SourceGitHub,
		OriginID: "github:other/skills:pdf",
	}
	require.NoError(t, f.handler.repo.Create(context.Background(), existing))

	rec, err := f.post(t, &auth.AuthUser{ID: member}, ImportSkillRequest{
		Source:  "github:acme/skills@v1",
		Scope:   "org",
		ScopeID: f.orgID,
		Select:  []string{"pdf"},
		Confirm: true,
	})
	requireImportStatus(t, err, http.StatusConflict)
	_ = rec

	row, err := f.handler.repo.FindByID(context.Background(), existing.ID)
	require.NoError(t, err)
	assert.Equal(t, "github:other/skills:pdf", row.Metadata.OriginID, "the existing row must be untouched")
	assert.Equal(t, 1, countRows(t, f.db, `SELECT count(*) FROM kb.skills WHERE org_id = ?`, f.orgID))
}

// TestImport_DuplicateCandidateNamesRefused: a tree that resolves two
// directories to one skill name is the tree's problem, so it is a 422 naming
// both paths, before a plan offers the pair or a confirm writes the first one.
func TestImport_DuplicateCandidateNamesRefused(t *testing.T) {
	tree := map[string]importTarEntry{
		"a/pdf/SKILL.md": {body: importSkillMD("pdf", "MIT"), mode: 0o644},
		"b/pdf/SKILL.md": {body: importSkillMD("pdf", "MIT"), mode: 0o644},
	}

	f := newImportHarness(t)
	f.useGitHubAt(t, testCommit, tree)
	member := seedOrgMember(t, f.db, f.orgID)

	for _, confirm := range []bool{false, true} {
		rec, err := f.post(t, &auth.AuthUser{ID: member}, ImportSkillRequest{
			Source:  "github:acme/skills@v1",
			Scope:   "org",
			ScopeID: f.orgID,
			Confirm: confirm,
		})
		_ = rec

		var appErr *apperror.Error
		require.ErrorAs(t, err, &appErr)
		assert.Equal(t, http.StatusUnprocessableEntity, appErr.HTTPStatus, "confirm=%v", confirm)
		assert.Equal(t, CodeSourceInvalidTree, appErr.Code)
		assert.Contains(t, appErr.Message, "a/pdf")
		assert.Contains(t, appErr.Message, "b/pdf")
		assert.Zero(t, countRows(t, f.db, `SELECT count(*) FROM kb.skills WHERE org_id = ?`, f.orgID),
			"a duplicate-named tree writes nothing (confirm=%v)", confirm)
	}
}

// TestImport_SlowSourceIsRefusedAtTheBudget: the whole request is bounded, and
// a source slower than the bound is a 502 naming the budget — never a 400. The
// budget is injected so this does not wait the real 90 s.
func TestImport_SlowSourceIsRefusedAtTheBudget(t *testing.T) {
	stub := newIndexStub(t, "", func(w http.ResponseWriter, r *http.Request) {
		// Bounded on purpose: httptest's Close waits for this handler, and the
		// point of the test is that the client gives up long before it returns.
		time.Sleep(400 * time.Millisecond)
		_, _ = w.Write([]byte("too late"))
	})

	f := newImportHarness(t)
	f.useArchive(t, stub)
	f.support.Budget = 40 * time.Millisecond
	member := seedOrgMember(t, f.db, f.orgID)

	start := time.Now()
	rec, err := f.post(t, &auth.AuthUser{ID: member}, ImportSkillRequest{
		Source:  stub.server.URL + "/artifacts/pdf.tar.gz",
		Scope:   "org",
		ScopeID: f.orgID,
		Confirm: true,
	})
	elapsed := time.Since(start)
	_ = rec

	var appErr *apperror.Error
	require.ErrorAs(t, err, &appErr)
	assert.Equal(t, http.StatusBadGateway, appErr.HTTPStatus, "a slow source is an upstream failure, never a 400")
	assert.Equal(t, CodeSourceUpstream, appErr.Code)
	assert.Contains(t, appErr.Message, "budget")
	assert.Less(t, elapsed, 5*time.Second, "the request is cut at the injected budget, not the real 90 s")
	assert.Zero(t, countRows(t, f.db, `SELECT count(*) FROM kb.skills WHERE org_id = ?`, f.orgID))
}

// TestImportBudgetError_ClassifiesOnlyADeadline pins the classifier the endpoint
// relies on, without a request or a database.
func TestImportBudgetError_ClassifiesOnlyADeadline(t *testing.T) {
	h := &Handler{imports: &ImportSupport{}}

	// A validation failure that has nothing to do with time passes through
	// unchanged: the budget must not relabel a caller's mistake.
	validation := apperror.NewValidation("the tree is not a skill")
	assert.Same(t, validation, h.importBudgetError(context.Background(), validation))

	wrapped := fmt.Errorf("fetch archive: %w", context.DeadlineExceeded)
	var appErr *apperror.Error
	require.ErrorAs(t, h.importBudgetError(context.Background(), wrapped), &appErr)
	assert.Equal(t, http.StatusBadGateway, appErr.HTTPStatus)
	assert.Equal(t, CodeSourceUpstream, appErr.Code)
	assert.Contains(t, appErr.Message, "90s", "the message names the budget it ran out of")

	// Some hops lose the chain when they wrap a transport failure, so an expired
	// context classifies on its own.
	expired, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	require.ErrorAs(t, h.importBudgetError(expired, apperror.NewValidation("chain lost")), &appErr)
	assert.Equal(t, http.StatusBadGateway, appErr.HTTPStatus)
	assert.Equal(t, CodeSourceUpstream, appErr.Code)
}
