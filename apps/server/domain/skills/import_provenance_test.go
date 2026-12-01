package skills

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"sync/atomic"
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

// importSkillMDBody is a SKILL.md whose body the test chooses, so a source can
// move its content without moving its frontmatter.
func importSkillMDBody(name, body string) string {
	return "---\nname: " + name + "\ndescription: the " + name + " skill\nlicense: MIT\n---\n\n" + body
}

// TestImport_SkillMDOnlyBodyChangeReplaces covers the shape files_hash cannot
// see: a skill that is only a SKILL.md digests to the empty-set hash on every
// install, so an anchor on that digest alone would freeze it forever. It must be
// install-once-unchanged, then update on a body change, and the recorded commit
// must move with the content.
func TestImport_SkillMDOnlyBodyChangeReplaces(t *testing.T) {
	older := "3333333333333333333333333333333333333333"
	newer := "4444444444444444444444444444444444444444"
	v1 := importSkillMDBody("pdf", "# pdf v1\n")
	v2 := importSkillMDBody("pdf", "# pdf v2\n")

	f := newImportHarness(t)
	f.useGitHubAt(t, older, map[string]importTarEntry{
		"pdf/SKILL.md": {body: v1, mode: 0o644},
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

	emptySetHash := BundleHash([]SkillFile{})
	before := f.skillRow(t, first.ID)
	assert.Equal(t, emptySetHash, before.Metadata.FilesHash,
		"a SKILL.md-only bundle has no files to hash, which is why the digest cannot be the anchor")

	// The same body again changes nothing at all.
	again := install()
	assert.False(t, again.Created)
	unchanged := f.skillRow(t, first.ID)
	assert.Equal(t, before.UpdatedAt, unchanged.UpdatedAt, "an identical body writes nothing")

	// Upstream moves the body: same file set, different content.
	f.useGitHubAt(t, newer, map[string]importTarEntry{
		"pdf/SKILL.md": {body: v2, mode: 0o644},
	})
	edited := install()
	assert.False(t, edited.Created, "the row is replaced, not created")
	assert.Equal(t, first.ID, edited.ID)

	after := f.skillRow(t, first.ID)
	assert.Equal(t, emptySetHash, after.Metadata.FilesHash, "the file digest still cannot tell the versions apart")
	assert.Equal(t, newer, after.Metadata.OriginCommit, "the recorded revision moves with the content")
	assert.Equal(t, "https://github.com/acme/skills/tree/"+newer, after.Metadata.SourceURL)

	parsed, err := ParseSkillMarkdown([]byte(v2))
	require.NoError(t, err)
	assert.Equal(t, parsed.Body, after.Content, "the body moved to the new version")
	assert.NotEqual(t, before.Metadata.ContentHash, after.Metadata.ContentHash)
	assert.Equal(t, 1, countRows(t, f.db, `SELECT count(*) FROM kb.skills WHERE org_id = ?`, f.orgID))
}

// TestImport_BodyOnlyEditReplacesTheRow is the case that silently no-ops when
// the anchor is files_hash alone: a source with files whose SKILL.md body changed
// while every sibling file stayed byte-identical.
func TestImport_BodyOnlyEditReplacesTheRow(t *testing.T) {
	older := "5555555555555555555555555555555555555555"
	newer := "6666666666666666666666666666666666666666"
	v1 := importSkillMDBody("pdf", "# pdf v1\n")
	v2 := importSkillMDBody("pdf", "# pdf v2\n")

	f := newImportHarness(t)
	f.useGitHubAt(t, older, map[string]importTarEntry{
		"pdf/SKILL.md":          {body: v1, mode: 0o644},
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
	require.True(t, first.Created)
	before := f.skillRow(t, first.ID)

	f.useGitHubAt(t, newer, map[string]importTarEntry{
		"pdf/SKILL.md":          {body: v2, mode: 0o644},
		"pdf/references/api.md": {body: "# API\n", mode: 0o644},
	})
	second := install()
	assert.False(t, second.Created)
	assert.Equal(t, first.ID, second.ID)

	after := f.skillRow(t, first.ID)
	assert.Equal(t, before.Metadata.FilesHash, after.Metadata.FilesHash,
		"every sibling file is identical, so only the content digest can see this edit")
	assert.NotEqual(t, before.Metadata.ContentHash, after.Metadata.ContentHash)

	parsed, err := ParseSkillMarkdown([]byte(v2))
	require.NoError(t, err)
	assert.Equal(t, parsed.Body, after.Content)
	assert.Equal(t, newer, after.Metadata.OriginCommit, "a body-only edit must not keep the old revision")
}

// TestImport_PlanReportsTheAction: the plan says what a confirm will do — create,
// replace or unchanged — from the same decision the confirm acts on.
func TestImport_PlanReportsTheAction(t *testing.T) {
	older := "7777777777777777777777777777777777777777"
	newer := "8888888888888888888888888888888888888888"

	f := newImportHarness(t)
	f.useGitHubAt(t, older, map[string]importTarEntry{
		"pdf/SKILL.md":          {body: importSkillMDBody("pdf", "# pdf v1\n"), mode: 0o644},
		"pdf/references/api.md": {body: "# API\n", mode: 0o644},
		"xlsx/SKILL.md":         {body: importSkillMD("xlsx", "MIT"), mode: 0o644},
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

	plan := func() map[string]ImportCandidatePlan {
		t.Helper()
		rec, err := f.post(t, &auth.AuthUser{ID: member}, ImportSkillRequest{
			Source:  "github:acme/skills@v1",
			Scope:   "org",
			ScopeID: f.orgID,
		})
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, rec.Code)
		out := map[string]ImportCandidatePlan{}
		for _, cand := range decodeResponse[ImportPlanResponse](t, rec).Candidates {
			out[cand.Name] = cand
		}
		return out
	}

	installed := plan()
	require.Contains(t, installed, "pdf")
	assert.Equal(t, ImportActionUnchanged, installed["pdf"].Action, "the installed candidate is a no-op to confirm again")
	assert.False(t, installed["pdf"].Conflict)
	assert.Equal(t, ImportActionCreate, installed["xlsx"].Action, "a candidate this scope does not hold is a create")
	assert.False(t, installed["xlsx"].Conflict)

	// Upstream moves the body: the plan must now say the confirm would replace.
	f.useGitHubAt(t, newer, map[string]importTarEntry{
		"pdf/SKILL.md":          {body: importSkillMDBody("pdf", "# pdf v2\n"), mode: 0o644},
		"pdf/references/api.md": {body: "# API\n", mode: 0o644},
	})
	moved := plan()
	assert.Equal(t, ImportActionReplace, moved["pdf"].Action, "a moved body is a replace")
	assert.False(t, moved["pdf"].Conflict, "a moved body is still this source, so it is not a name conflict")
	assert.NotContains(t, moved, "xlsx", "the replaced tree no longer carries it")
}

// TestImport_PlanConflictUsesTheEffectiveName: the plan resolves select and name
// the way the confirm does, so a rename onto a taken name is a reported conflict
// rather than a plan that then refuses to install.
func TestImport_PlanConflictUsesTheEffectiveName(t *testing.T) {
	f := newImportHarness(t)
	f.useGitHub(t, planAndConfirmSource())
	member := seedOrgMember(t, f.db, f.orgID)

	taken := testSkill("xlsx", nil)
	taken.OrgID = &f.orgID
	require.NoError(t, f.handler.repo.Create(context.Background(), taken))

	plan := func(name string) ImportPlanResponse {
		t.Helper()
		rec, err := f.post(t, &auth.AuthUser{ID: member}, ImportSkillRequest{
			Source:  "github:acme/skills@v1",
			Scope:   "org",
			ScopeID: f.orgID,
			Select:  []string{"pdf"},
			Name:    name,
		})
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, rec.Code)
		return decodeResponse[ImportPlanResponse](t, rec)
	}

	renamed := plan("xlsx")
	require.Len(t, renamed.Candidates, 1, "select narrows the plan to the install it would perform")
	assert.Equal(t, "xlsx", renamed.Candidates[0].Name)
	assert.Equal(t, "pdf", renamed.Candidates[0].Path)
	assert.True(t, renamed.Candidates[0].Conflict, "the effective name is taken, so the plan says so")

	rec, err := f.post(t, &auth.AuthUser{ID: member}, ImportSkillRequest{
		Source:  "github:acme/skills@v1",
		Scope:   "org",
		ScopeID: f.orgID,
		Select:  []string{"pdf"},
		Name:    "xlsx",
		Confirm: true,
	})
	requireImportStatus(t, err, http.StatusConflict)
	_ = rec
	assert.Equal(t, 1, countRows(t, f.db, `SELECT count(*) FROM kb.skills WHERE org_id = ?`, f.orgID))

	free := plan("pdf-renamed")
	require.Len(t, free.Candidates, 1)
	assert.False(t, free.Candidates[0].Conflict)
}

// mutableWellKnown wires a well-known index whose advertised raw SKILL.md the test
// swaps between requests. The entry id stays fixed, so the skill's origin_id does
// too: what changes is the source's name, body or frontmatter — exactly the
// upstream edits these tests are about.
func mutableWellKnown(t *testing.T, f *importHarness, entryID, first string) (*atomic.Value, string) {
	t.Helper()
	var body atomic.Value
	body.Store(first)
	advertised := "/artifacts/" + entryID + "/SKILL.md"
	stub := newIndexStub(t, "", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == wellKnownIndexPath {
			writeJSON(t, w, indexJSON(t,
				entry(entryID, string(WellKnownSkillMD), advertised, digestOf(body.Load().(string))),
			))
			return
		}
		_, _ = w.Write([]byte(body.Load().(string)))
	})
	f.useWellKnown(t, stub)
	return &body, stub.indexURL() + "#" + entryID
}

// importSkillMDNamed keeps the description, the license and the body fixed and
// varies only the frontmatter name, so a rename test can prove the name alone is
// what moved: every other field the anchor reads is byte-identical, and the
// content digest is unchanged.
func importSkillMDNamed(name string) string {
	return "---\nname: " + name + "\ndescription: a portable skill\nlicense: MIT\n---\n\n# portable\n\nbody of the portable skill\n"
}

// TestImport_UpstreamRenameReplacesTheRow: the origin_id is the identity and the
// name is a value the source owns. A rename therefore moves the row that already
// holds the origin — in one transaction — instead of leaving the old name behind
// and inserting a second row carrying the same origin_id. Everything but the name
// is held constant, so this test isolates the name term of the anchor: if the
// predicate stopped comparing names it would report unchanged here and fail.
func TestImport_UpstreamRenameReplacesTheRow(t *testing.T) {
	f := newImportHarness(t)
	body, source := mutableWellKnown(t, f, "pdf", importSkillMDNamed("pdf"))
	member := seedOrgMember(t, f.db, f.orgID)

	confirm := func() ImportInstallResponse {
		t.Helper()
		rec, err := f.post(t, &auth.AuthUser{ID: member}, ImportSkillRequest{
			Source: source, Scope: "org", ScopeID: f.orgID, Confirm: true,
		})
		require.NoError(t, err)
		require.Equal(t, http.StatusCreated, rec.Code)
		out := decodeResponse[ImportInstallResponse](t, rec)
		require.Len(t, out.Installed, 1)
		return out
	}

	first := confirm().Installed[0]
	require.True(t, first.Created)
	require.Equal(t, "pdf", first.Name)
	before := f.skillRow(t, first.ID)

	// Upstream renames the skill. The entry — and so the origin — is unchanged,
	// and so is everything the anchor compares except the name.
	body.Store(importSkillMDNamed("pdf-lib"))

	planRec, err := f.post(t, &auth.AuthUser{ID: member}, ImportSkillRequest{
		Source: source, Scope: "org", ScopeID: f.orgID,
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, planRec.Code)
	planned := decodeResponse[ImportPlanResponse](t, planRec)
	require.Len(t, planned.Candidates, 1)
	assert.Equal(t, "pdf-lib", planned.Candidates[0].Name)
	assert.Equal(t, ImportActionReplace, planned.Candidates[0].Action, "a rename is a replace, not a no-op")
	assert.False(t, planned.Candidates[0].Conflict, "the origin holds the row, so no name collision")

	second := confirm().Installed[0]
	assert.False(t, second.Created)
	assert.Equal(t, first.ID, second.ID, "the rename moved the existing row")
	assert.Equal(t, "pdf-lib", second.Name)

	after := f.skillRow(t, first.ID)
	assert.Equal(t, "pdf-lib", after.Name, "the row follows the source")
	assert.Equal(t, before.Metadata.ContentHash, after.Metadata.ContentHash,
		"only the name moved, which is why the name has to be part of the anchor")
	assert.Equal(t, before.Description, after.Description)
	assert.NotEqual(t, before.UpdatedAt, after.UpdatedAt)
	assert.Equal(t, 1, countRows(t, f.db, `SELECT count(*) FROM kb.skills WHERE org_id = ?`, f.orgID),
		"no second row carries the same origin")
}

// TestImport_RenameOntoTakenNameConflicts: a rename may not take a name another
// row holds. The refusal is a 409 naming both rows, and it writes nothing.
func TestImport_RenameOntoTakenNameConflicts(t *testing.T) {
	f := newImportHarness(t)
	body, source := mutableWellKnown(t, f, "pdf", importSkillMD("pdf", "MIT"))
	member := seedOrgMember(t, f.db, f.orgID)

	rec, err := f.post(t, &auth.AuthUser{ID: member}, ImportSkillRequest{
		Source: source, Scope: "org", ScopeID: f.orgID, Confirm: true,
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, rec.Code)
	first := decodeResponse[ImportInstallResponse](t, rec).Installed[0]

	taken := testSkill("xlsx", nil)
	taken.OrgID = &f.orgID
	require.NoError(t, f.handler.repo.Create(context.Background(), taken))

	// Upstream renames its skill onto the name another row already holds.
	body.Store(importSkillMD("xlsx", "MIT"))

	_, err = f.post(t, &auth.AuthUser{ID: member}, ImportSkillRequest{
		Source: source, Scope: "org", ScopeID: f.orgID, Confirm: true,
	})
	requireImportStatus(t, err, http.StatusConflict)
	assert.Contains(t, err.Error(), `"xlsx"`, "the refusal names the name that is taken")
	assert.Contains(t, err.Error(), first.ID, "and the row the source would have renamed")
	assert.Contains(t, err.Error(), taken.ID.String(), "and the row standing in its way")

	row := f.skillRow(t, first.ID)
	assert.Equal(t, "pdf", row.Name, "nothing was renamed")
	assert.Equal(t, "xlsx", f.skillRow(t, taken.ID.String()).Name, "the other row is untouched")
	assert.Equal(t, 2, countRows(t, f.db, `SELECT count(*) FROM kb.skills WHERE org_id = ?`, f.orgID))
}

// TestImport_DuplicateOriginIsRefused: after this change the lookup cannot create
// two rows for one origin, so finding two means something wrote outside the path.
// The import refuses to guess which one it owns rather than updating one at random.
func TestImport_DuplicateOriginIsRefused(t *testing.T) {
	commit := "9999999999999999999999999999999999999999"
	f := newImportHarness(t)
	f.useGitHubAt(t, commit, map[string]importTarEntry{
		"pdf/SKILL.md": {body: importSkillMD("pdf", "MIT"), mode: 0o644},
	})
	member := seedOrgMember(t, f.db, f.orgID)

	rec, err := f.post(t, &auth.AuthUser{ID: member}, ImportSkillRequest{
		Source: "github:acme/skills@v1", Scope: "org", ScopeID: f.orgID, Confirm: true,
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, rec.Code)
	installed := decodeResponse[ImportInstallResponse](t, rec).Installed[0]
	row := f.skillRow(t, installed.ID)

	dup := testSkill("pdf-copy", nil)
	dup.OrgID = &f.orgID
	dup.Metadata = &SkillMetadata{Source: SourceGitHub, OriginID: row.Metadata.OriginID}
	require.NoError(t, f.handler.repo.Create(context.Background(), dup))

	_, err = f.post(t, &auth.AuthUser{ID: member}, ImportSkillRequest{
		Source: "github:acme/skills@v1", Scope: "org", ScopeID: f.orgID, Confirm: true,
	})
	requireImportStatus(t, err, http.StatusConflict)
	assert.Contains(t, err.Error(), installed.ID, "the refusal names both rows")
	assert.Contains(t, err.Error(), dup.ID.String())
}

// importSkillMDFrontmatter is a SKILL.md that declares the two optional
// agentskills.io fields an import has to carry into the row.
func importSkillMDFrontmatter(name, license, compatibility, allowedTools string) string {
	out := "---\nname: " + name + "\ndescription: the " + name + " skill\n"
	if license != "" {
		out += "license: " + license + "\n"
	}
	if compatibility != "" {
		out += "compatibility: " + compatibility + "\n"
	}
	if allowedTools != "" {
		out += "allowed-tools: " + allowedTools + "\n"
	}
	return out + "---\n\n# " + name + "\n\nbody of " + name + "\n"
}

// TestImport_FrontmatterValuesAreStoredAndAnchored: compatibility and allowed_tools
// are written to the row (an export reconstructs frontmatter from it), and they are
// part of the unchanged predicate — otherwise an upstream allowed-tools correction
// would silently report "already installed".
func TestImport_FrontmatterValuesAreStoredAndAnchored(t *testing.T) {
	commit := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	f := newImportHarness(t)
	tree := func(body string) map[string]importTarEntry {
		return map[string]importTarEntry{"pdf/SKILL.md": {body: body, mode: 0o644}}
	}
	f.useGitHubAt(t, commit, tree(importSkillMDFrontmatter("pdf", "MIT", "requires python 3.11", "Read Bash(git:*)")))
	member := seedOrgMember(t, f.db, f.orgID)

	confirm := func() ImportInstalledSkill {
		t.Helper()
		rec, err := f.post(t, &auth.AuthUser{ID: member}, ImportSkillRequest{
			Source: "github:acme/skills@v1", Scope: "org", ScopeID: f.orgID, Confirm: true,
		})
		require.NoError(t, err)
		require.Equal(t, http.StatusCreated, rec.Code)
		out := decodeResponse[ImportInstallResponse](t, rec)
		require.Len(t, out.Installed, 1)
		return out.Installed[0]
	}

	first := confirm()
	require.True(t, first.Created)
	stored := f.skillRow(t, first.ID)
	assert.Equal(t, "requires python 3.11", stored.Metadata.Compatibility)
	assert.Equal(t, []string{"Read", "Bash(git:*)"}, stored.Metadata.AllowedTools)

	// The identical source is still a no-op: nothing above is spuriously unequal
	// (a nil slice and an empty one compare equal here, which is the point).
	again := confirm()
	assert.False(t, again.Created)
	assert.Equal(t, stored.UpdatedAt, f.skillRow(t, first.ID).UpdatedAt)

	// An upstream allowed-tools correction is a replace, not "already installed".
	f.useGitHubAt(t, commit, tree(importSkillMDFrontmatter("pdf", "MIT", "requires python 3.11", "Read")))
	edited := confirm()
	assert.False(t, edited.Created)
	afterTools := f.skillRow(t, first.ID)
	assert.Equal(t, []string{"Read"}, afterTools.Metadata.AllowedTools)
	assert.NotEqual(t, stored.UpdatedAt, afterTools.UpdatedAt)

	// A license correction alone moves neither digest, and is still a replace.
	f.useGitHubAt(t, commit, tree(importSkillMDFrontmatter("pdf", "Apache-2.0", "requires python 3.11", "Read")))
	rellicensed := confirm()
	assert.False(t, rellicensed.Created)
	afterLicense := f.skillRow(t, first.ID)
	assert.Equal(t, "Apache-2.0", afterLicense.Metadata.License)
	assert.Equal(t, afterTools.Metadata.ContentHash, afterLicense.Metadata.ContentHash,
		"the body did not move, which is why the frontmatter has to be compared as values")
}

// importSkillMDWithMetadata is a SKILL.md declaring the agentskills.io opaque
// `metadata:` extension map: a string, a number and a nested map, so the test
// proves the whole value is carried rather than one scalar.
func importSkillMDWithMetadata(name, author string) string {
	return "---\nname: " + name + "\ndescription: the " + name + " skill\n" +
		"metadata:\n  author: " + author + "\n  revision: 3\n  owner:\n    team: docs\n" +
		"---\n\n# " + name + "\n\nbody of " + name + "\n"
}

// TestImport_FrontmatterMetadataIsStoredAndAnchored: the `metadata:` extension
// map is opaque third-party content, and the row is what an export reconstructs
// the frontmatter from, so an import that parses it must write it. It is part of
// the unchanged anchor too: an edit to one of its keys is a replace, while a
// re-install of the same map — read from YAML on one side and from jsonb on the
// other — writes nothing.
func TestImport_FrontmatterMetadataIsStoredAndAnchored(t *testing.T) {
	const commit = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
	f := newImportHarness(t)
	tree := func(body string) map[string]importTarEntry {
		return map[string]importTarEntry{"pdf/SKILL.md": {body: body, mode: 0o644}}
	}
	f.useGitHubAt(t, commit, tree(importSkillMDWithMetadata("pdf", "acme")))
	member := seedOrgMember(t, f.db, f.orgID)

	confirm := func() ImportInstalledSkill {
		t.Helper()
		rec, err := f.post(t, &auth.AuthUser{ID: member}, ImportSkillRequest{
			Source: "github:acme/skills@v1", Scope: "org", ScopeID: f.orgID, Confirm: true,
		})
		require.NoError(t, err)
		require.Equal(t, http.StatusCreated, rec.Code)
		out := decodeResponse[ImportInstallResponse](t, rec)
		require.Len(t, out.Installed, 1)
		return out.Installed[0]
	}

	first := confirm()
	require.True(t, first.Created)
	stored := f.skillRow(t, first.ID)
	assert.Equal(t, map[string]any{
		"author":   "acme",
		"revision": float64(3),
		"owner":    map[string]any{"team": "docs"},
	}, stored.Metadata.FrontmatterMetadata)

	// The YAML-side int and the jsonb-side float64 are the same value: an
	// identical re-install must not look like an edit.
	again := confirm()
	assert.False(t, again.Created)
	assert.Equal(t, stored.UpdatedAt, f.skillRow(t, first.ID).UpdatedAt)

	f.useGitHubAt(t, commit, tree(importSkillMDWithMetadata("pdf", "someone-else")))
	edited := confirm()
	assert.False(t, edited.Created)
	after := f.skillRow(t, first.ID)
	assert.Equal(t, "someone-else", after.Metadata.FrontmatterMetadata["author"])
	assert.Equal(t, float64(3), after.Metadata.FrontmatterMetadata["revision"])
	assert.NotEqual(t, stored.UpdatedAt, after.UpdatedAt)
}

// TestImport_UnchangedReportsTheStoredCommit: the ref is resolved before the anchor
// is compared, so a moved tag can resolve to a different commit with identical
// content. The answer then describes what the row already holds — commit, source
// commit and the browsable URL, which embeds the commit — not a write that did not
// happen.
func TestImport_UnchangedReportsTheStoredCommit(t *testing.T) {
	const (
		installedAt = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		resolvedTo  = "cccccccccccccccccccccccccccccccccccccccc"
	)
	entries := map[string]importTarEntry{
		"pdf/SKILL.md": {body: importSkillMD("pdf", "MIT"), mode: 0o644},
	}

	f := newImportHarness(t)
	f.useGitHubAt(t, installedAt, entries)
	member := seedOrgMember(t, f.db, f.orgID)

	confirm := func() ImportInstallResponse {
		t.Helper()
		rec, err := f.post(t, &auth.AuthUser{ID: member}, ImportSkillRequest{
			Source: "github:acme/skills@v1", Scope: "org", ScopeID: f.orgID, Confirm: true,
		})
		require.NoError(t, err)
		require.Equal(t, http.StatusCreated, rec.Code)
		return decodeResponse[ImportInstallResponse](t, rec)
	}

	first := confirm()
	require.Equal(t, installedAt, first.Commit)
	before := f.skillRow(t, first.Installed[0].ID)

	// The tag moved onto a commit with byte-identical content.
	f.useGitHubAt(t, resolvedTo, entries)
	second := confirm()

	require.Len(t, second.Installed, 1)
	assert.False(t, second.Installed[0].Created, "the content is unchanged, so nothing was written")
	assert.Equal(t, installedAt, second.Commit, "the answer names the revision the row records")
	assert.Equal(t, installedAt, second.Source.Commit)
	assert.Equal(t, "https://github.com/acme/skills/tree/"+installedAt, second.Source.URL,
		"the URL embeds the stored commit, not the resolved one")

	after := f.skillRow(t, first.Installed[0].ID)
	assert.Equal(t, installedAt, after.Metadata.OriginCommit)
	assert.Equal(t, before.UpdatedAt, after.UpdatedAt)
}

// multiSkillArchive is an archive holding two skill directories: the shape the
// archive form has to refuse, because both candidates would record the source's
// one identity (archive:<url>) and the second request could never find a single
// row for it.
func multiSkillArchive(t *testing.T) []byte {
	t.Helper()
	return importTarGz(t, map[string]importTarEntry{
		"pdf/SKILL.md":  {body: importSkillMD("pdf", "MIT"), mode: 0o644},
		"xlsx/SKILL.md": {body: importSkillMD("xlsx", "MIT"), mode: 0o644},
	})
}

// TestImport_ArchiveWithTwoSkillsIsRefused: the archive form installs one skill
// per archive, so a tree holding several is refused before anything is written —
// as a plan, as a confirm, and even when select narrows to one skill (the tree is
// the problem, not the selection).
func TestImport_ArchiveWithTwoSkillsIsRefused(t *testing.T) {
	archive := multiSkillArchive(t)
	stub := newIndexStub(t, "", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(archive)
	})
	f := newImportHarness(t)
	f.useArchive(t, stub)
	member := seedOrgMember(t, f.db, f.orgID)
	source := stub.server.URL + "/artifacts/two.tar.gz"

	requests := []struct {
		name string
		req  ImportSkillRequest
	}{
		{"plan", ImportSkillRequest{Source: source, Scope: "org", ScopeID: f.orgID}},
		{"confirm", ImportSkillRequest{Source: source, Scope: "org", ScopeID: f.orgID, Confirm: true}},
		{"confirm one selected", ImportSkillRequest{
			Source: source, Scope: "org", ScopeID: f.orgID, Confirm: true, Select: []string{"pdf"},
		}},
		{"plan one selected", ImportSkillRequest{
			Source: source, Scope: "org", ScopeID: f.orgID, Select: []string{"pdf"},
		}},
	}
	for _, tc := range requests {
		rec, err := f.post(t, &auth.AuthUser{ID: member}, tc.req)
		_ = rec

		var appErr *apperror.Error
		require.ErrorAs(t, err, &appErr, tc.name)
		assert.Equal(t, http.StatusUnprocessableEntity, appErr.HTTPStatus, tc.name)
		assert.Equal(t, CodeSourceInvalidTree, appErr.Code, tc.name)
		assert.Contains(t, appErr.Message, "pdf", tc.name)
		assert.Contains(t, appErr.Message, "xlsx", tc.name)
		assert.Contains(t, appErr.Message, "one skill per archive", tc.name)
		assert.Contains(t, appErr.Message, "repository source", tc.name,
			"the refusal says which form installs several")
		assert.Zero(t, countRows(t, f.db, `SELECT count(*) FROM kb.skills WHERE org_id = ?`, f.orgID),
			"a multi-skill archive writes no row (%s)", tc.name)
	}
}

// TestImport_WellKnownArchiveWithTwoSkillsIsRefused: a well-known entry whose
// advertised archive holds two skills is the same refusal, because the archive is
// the artifact and the entry names one skill.
func TestImport_WellKnownArchiveWithTwoSkillsIsRefused(t *testing.T) {
	archive := multiSkillArchive(t)
	stub := newIndexStub(t, "", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == wellKnownIndexPath {
			writeJSON(t, w, indexJSON(t,
				entry("pdf", string(WellKnownArchive), "/artifacts/pdf.tar.gz", digestOf(string(archive))),
			))
			return
		}
		_, _ = w.Write(archive)
	})
	f := newImportHarness(t)
	f.useWellKnown(t, stub)
	member := seedOrgMember(t, f.db, f.orgID)

	_, err := f.post(t, &auth.AuthUser{ID: member}, ImportSkillRequest{
		Source:  stub.indexURL() + "#pdf",
		Scope:   "org",
		ScopeID: f.orgID,
		Confirm: true,
	})

	var appErr *apperror.Error
	require.ErrorAs(t, err, &appErr)
	assert.Equal(t, http.StatusUnprocessableEntity, appErr.HTTPStatus)
	assert.Equal(t, CodeSourceInvalidTree, appErr.Code)
	assert.Contains(t, appErr.Message, "one skill per archive")
	assert.Zero(t, countRows(t, f.db, `SELECT count(*) FROM kb.skills WHERE org_id = ?`, f.orgID))
}

// TestImport_OneSkillArchiveInstallsAndIsUnchanged: the one-skill archive the form
// is for still installs, and re-installing it is still a no-op — the refusal above
// is about the tree, not about archives.
func TestImport_OneSkillArchiveInstallsAndIsUnchanged(t *testing.T) {
	archive := importTarGz(t, map[string]importTarEntry{
		"pdf/SKILL.md":          {body: importSkillMD("pdf", "MIT"), mode: 0o644},
		"pdf/references/api.md": {body: "# API\n", mode: 0o644},
	})
	stub := newIndexStub(t, "", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(archive)
	})
	f := newImportHarness(t)
	f.useArchive(t, stub)
	member := seedOrgMember(t, f.db, f.orgID)

	confirm := func() ImportInstallResponse {
		t.Helper()
		rec, err := f.post(t, &auth.AuthUser{ID: member}, ImportSkillRequest{
			Source:  stub.server.URL + "/artifacts/pdf.tar.gz",
			Scope:   "org",
			ScopeID: f.orgID,
			Confirm: true,
		})
		require.NoError(t, err)
		require.Equal(t, http.StatusCreated, rec.Code)
		return decodeResponse[ImportInstallResponse](t, rec)
	}

	first := confirm()
	require.Len(t, first.Installed, 1)
	require.True(t, first.Installed[0].Created)
	before := f.skillRow(t, first.Installed[0].ID)
	require.Equal(t, SourceArchive, before.Metadata.Source)

	second := confirm()
	require.Len(t, second.Installed, 1)
	assert.False(t, second.Installed[0].Created, "the same archive is a no-op")
	assert.Equal(t, before.UpdatedAt, f.skillRow(t, first.Installed[0].ID).UpdatedAt)
	assert.Equal(t, 1, countRows(t, f.db, `SELECT count(*) FROM kb.skills WHERE org_id = ?`, f.orgID))
}

// importSkillMDFields is a SKILL.md whose frontmatter fields the test chooses over
// a fixed body, so a test can move exactly one value and leave the content digest
// untouched.
func importSkillMDFields(name, description, license, version, compatibility string) string {
	out := "---\nname: " + name + "\ndescription: " + description + "\n"
	if license != "" {
		out += "license: " + license + "\n"
	}
	if version != "" {
		out += "version: " + version + "\n"
	}
	if compatibility != "" {
		out += "compatibility: " + compatibility + "\n"
	}
	return out + "---\n\n# pdf\n\nbody of pdf\n"
}

// installThenChange installs one GitHub skill, points the same commit at a second
// body and installs again, returning the stored row either side of the second
// install. It is the shape every "one field moved" test below needs.
func installThenChange(t *testing.T, first, second string) (before, after *Skill, replaced ImportInstalledSkill) {
	t.Helper()
	const commit = "dddddddddddddddddddddddddddddddddddddddd"
	f := newImportHarness(t)
	tree := func(body string) map[string]importTarEntry {
		return map[string]importTarEntry{"pdf/SKILL.md": {body: body, mode: 0o644}}
	}
	f.useGitHubAt(t, commit, tree(first))
	member := seedOrgMember(t, f.db, f.orgID)

	confirm := func() ImportInstalledSkill {
		t.Helper()
		rec, err := f.post(t, &auth.AuthUser{ID: member}, ImportSkillRequest{
			Source: "github:acme/skills@v1", Scope: "org", ScopeID: f.orgID, Confirm: true,
		})
		require.NoError(t, err)
		require.Equal(t, http.StatusCreated, rec.Code)
		out := decodeResponse[ImportInstallResponse](t, rec)
		require.Len(t, out.Installed, 1)
		return out.Installed[0]
	}

	installed := confirm()
	require.True(t, installed.Created)
	before = f.skillRow(t, installed.ID)

	f.useGitHubAt(t, commit, tree(second))
	replaced = confirm()
	return before, f.skillRow(t, installed.ID), replaced
}

// TestImport_DescriptionOnlyEditReplaces pins the description term of the anchor.
func TestImport_DescriptionOnlyEditReplaces(t *testing.T) {
	before, after, replaced := installThenChange(t,
		importSkillMDFields("pdf", "the pdf skill", "MIT", "", ""),
		importSkillMDFields("pdf", "the better pdf skill", "MIT", "", ""))

	assert.False(t, replaced.Created)
	assert.Equal(t, "the pdf skill", before.Description)
	assert.Equal(t, "the better pdf skill", after.Description)
	assert.Equal(t, before.Metadata.ContentHash, after.Metadata.ContentHash,
		"the body did not move, which is why the description has to be compared")
	assert.NotEqual(t, before.UpdatedAt, after.UpdatedAt)
}

// TestImport_VersionOnlyEditReplaces pins the version term of the anchor.
func TestImport_VersionOnlyEditReplaces(t *testing.T) {
	before, after, replaced := installThenChange(t,
		importSkillMDFields("pdf", "the pdf skill", "MIT", "1.0.0", ""),
		importSkillMDFields("pdf", "the pdf skill", "MIT", "1.1.0", ""))

	assert.False(t, replaced.Created)
	assert.Equal(t, "1.0.0", before.Metadata.Version)
	assert.Equal(t, "1.1.0", after.Metadata.Version)
	assert.Equal(t, before.Metadata.ContentHash, after.Metadata.ContentHash)
	assert.NotEqual(t, before.UpdatedAt, after.UpdatedAt)
}

// TestImport_CompatibilityOnlyEditReplaces pins the compatibility term.
func TestImport_CompatibilityOnlyEditReplaces(t *testing.T) {
	before, after, replaced := installThenChange(t,
		importSkillMDFields("pdf", "the pdf skill", "MIT", "", "requires python 3.11"),
		importSkillMDFields("pdf", "the pdf skill", "MIT", "", "requires python 3.12"))

	assert.False(t, replaced.Created)
	assert.Equal(t, "requires python 3.11", before.Metadata.Compatibility)
	assert.Equal(t, "requires python 3.12", after.Metadata.Compatibility)
	assert.Equal(t, before.Metadata.ContentHash, after.Metadata.ContentHash)
	assert.NotEqual(t, before.UpdatedAt, after.UpdatedAt)
}
