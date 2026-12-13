package skills

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/internal/config"
)

// These are the pure decisions the import endpoint makes before it touches the
// store: how a candidate's file set becomes its plan entry, how a select list
// narrows the set, and how a body-supplied scope id is classified. The handler
// tests exercise the whole endpoint against a database and stub origins; these
// pin the rules one at a time.

func importTestBundle(name string, files ...SkillFile) *Bundle {
	return &Bundle{
		Frontmatter: BundleFrontmatter{
			Name:        name,
			Description: "description of " + name,
			License:     "MIT",
		},
		Body:  "# " + name + "\n\nbody\n",
		Files: files,
	}
}

// TestNewImportCandidate_DisclosesExecutableFiles: a bundle holding one
// executable file is flagged, warns that its scripts run only in a sandbox, and
// keeps the mode the store will persist.
func TestNewImportCandidate_DisclosesExecutableFiles(t *testing.T) {
	t.Parallel()

	cand := newImportCandidate("pdf", importTestBundle("pdf",
		mkFile("scripts/run.sh", "#!/bin/sh\n", FileModeExec),
		mkFile("references/api.md", "# API\n", FileModeData),
	), nil)

	assert.Equal(t, "pdf", cand.name)
	assert.Equal(t, "MIT", cand.license)
	assert.True(t, cand.hasExecutable)
	assert.Equal(t, []string{importSandboxWarning}, cand.warnings)
	require.Len(t, cand.files, 2)
	assert.Equal(t, FileModeExec, cand.files[0].Mode)
	assert.Equal(t, []byte("#!/bin/sh\n"), cand.files[0].Content)
}

// TestNewImportCandidate_NoExecutableNoSandboxWarning: a data-only bundle is not
// flagged, so the warning means what it says.
func TestNewImportCandidate_NoExecutableNoSandboxWarning(t *testing.T) {
	t.Parallel()

	cand := newImportCandidate("pdf", importTestBundle("pdf",
		mkFile("references/api.md", "# API\n", FileModeData),
	), nil)

	assert.False(t, cand.hasExecutable)
	assert.NotContains(t, cand.warnings, importSandboxWarning)
}

// TestNewImportCandidate_UnknownLicenseWarns: a candidate whose frontmatter
// names no license carries the unknown-license warning (the tree declares none,
// which the endpoint cannot fix by guessing).
func TestNewImportCandidate_UnknownLicenseWarns(t *testing.T) {
	t.Parallel()

	b := importTestBundle("pdf")
	b.Frontmatter.License = ""
	cand := newImportCandidate("pdf", b, nil)

	assert.Empty(t, cand.license)
	assert.Contains(t, cand.warnings, importLicenseUnknownWarning)
}

// TestNewImportCandidate_NilFilesBecomesEmptyBundle: a nil bundle file set is a
// described-but-empty bundle, not "no bundle described", so the install clears
// rather than leaves whatever was there.
func TestNewImportCandidate_NilFilesBecomesEmptyBundle(t *testing.T) {
	t.Parallel()

	cand := newImportCandidate("", importTestBundle("pdf"), nil)
	require.NotNil(t, cand.files)
	assert.Empty(t, cand.files)
}

func importCandidates(names ...string) []importCandidate {
	out := make([]importCandidate, 0, len(names))
	for _, name := range names {
		out = append(out, importCandidate{path: "skills/" + name, name: name})
	}
	return out
}

// TestSelectImportCandidates_AbsentMeansAll: no select list installs every
// candidate.
func TestSelectImportCandidates_AbsentMeansAll(t *testing.T) {
	t.Parallel()

	candidates := importCandidates("pdf", "xlsx")
	got, err := selectImportCandidates(candidates, nil)
	require.NoError(t, err)
	assert.Len(t, got, 2)
}

// TestSelectImportCandidates_MatchesNameOrPath: an entry matches either the
// candidate's name or its plan path.
func TestSelectImportCandidates_MatchesNameOrPath(t *testing.T) {
	t.Parallel()

	candidates := importCandidates("pdf", "xlsx")

	byName, err := selectImportCandidates(candidates, []string{"xlsx"})
	require.NoError(t, err)
	require.Len(t, byName, 1)
	assert.Equal(t, "xlsx", byName[0].name)

	byPath, err := selectImportCandidates(candidates, []string{"skills/pdf"})
	require.NoError(t, err)
	require.Len(t, byPath, 1)
	assert.Equal(t, "pdf", byPath[0].name)
}

// TestSelectImportCandidates_UnknownEntryRefused: an entry naming no candidate
// is a 400, and the message lists what the plan offered so the caller can fix
// the request without re-planning.
func TestSelectImportCandidates_UnknownEntryRefused(t *testing.T) {
	t.Parallel()

	_, err := selectImportCandidates(importCandidates("pdf", "xlsx"), []string{"docx"})
	appErr := requireAppError(t, err, http.StatusBadRequest)
	assert.Contains(t, appErr.Message, "docx")
	assert.Contains(t, appErr.Message, "pdf")
	assert.Contains(t, appErr.Message, "xlsx")
}

// TestSelectImportCandidates_DuplicateEntriesSelectOnce: naming the same
// candidate twice installs it once.
func TestSelectImportCandidates_DuplicateEntriesSelectOnce(t *testing.T) {
	t.Parallel()

	got, err := selectImportCandidates(importCandidates("pdf", "xlsx"), []string{"pdf", "skills/pdf", "pdf"})
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, "pdf", got[0].name)
}

// TestImportRelPath: a candidate's plan path is expressed relative to the
// fetched root, and the root itself is "".
func TestImportRelPath(t *testing.T) {
	t.Parallel()

	assert.Equal(t, "skills/pdf", importRelPath("skills/pdf", ""))
	assert.Equal(t, "", importRelPath("skills/pdf", "skills/pdf"))
	assert.Equal(t, "pdf", importRelPath("skills/pdf", "skills"))
	assert.Equal(t, "deeper/pdf", importRelPath("skills/deeper/pdf", "skills"))
}

// TestImportScopeID: a missing or malformed identifier is classified before any
// lookup; a valid one is normalised so one scope has one identity.
func TestImportScopeID(t *testing.T) {
	t.Parallel()

	_, err := importScopeID("  ", "project")
	_ = requireAppError(t, err, http.StatusBadRequest)

	_, err = importScopeID("not-a-uuid", "project")
	_ = requireAppError(t, err, http.StatusNotFound)

	canonical := "3f2504e0-4f89-41d3-9a0c-0305e82c3301"
	got, err := importScopeID("{"+canonical+"}", "project")
	require.NoError(t, err)
	assert.Equal(t, canonical, got)
}

// TestGithubSourceURL: the plan's source url is the browsable location at the
// resolved commit, including the path when the source names one.
func TestGithubSourceURL(t *testing.T) {
	t.Parallel()

	src := Source{Form: FormGitHubShorthand, Owner: "acme", Repo: "skills", Path: "skills/pdf"}
	assert.Equal(t, "https://github.com/acme/skills/tree/"+testCommit+"/skills/pdf", githubSourceURL(src, testCommit))
	assert.Equal(t, "https://github.com/acme/skills", githubSourceURL(Source{Owner: "acme", Repo: "skills"}, ""))
}

// TestNewImportCandidate_CarriesFrontmatterMetadata: the opaque `metadata:`
// extension map the parser keeps has to reach the candidate, because the row is
// what an export reconstructs the frontmatter from.
func TestNewImportCandidate_CarriesFrontmatterMetadata(t *testing.T) {
	t.Parallel()

	b := importTestBundle("pdf")
	b.Frontmatter.Metadata = map[string]any{"author": "acme", "revision": 3}
	cand := newImportCandidate("pdf", b, nil)

	assert.Equal(t, map[string]any{"author": "acme", "revision": 3}, cand.frontmatterMetadata)
}

// TestSameFrontmatterMetadata pins the anchor's comparison. The candidate is
// decoded from YAML (int, nested map) while the row comes back from jsonb through
// encoding/json (float64), so an identical map must compare equal even though the
// Go values differ; an edit to any key must not.
func TestSameFrontmatterMetadata(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		stored    map[string]any
		candidate map[string]any
		want      bool
	}{
		{
			name:      "same value across YAML and jsonb types",
			stored:    map[string]any{"author": "acme", "revision": float64(3), "owner": map[string]any{"team": "docs"}},
			candidate: map[string]any{"author": "acme", "revision": 3, "owner": map[string]any{"team": "docs"}},
			want:      true,
		},
		{
			name:      "edited value",
			stored:    map[string]any{"author": "acme"},
			candidate: map[string]any{"author": "someone-else"},
			want:      false,
		},
		{
			name:      "key removed",
			stored:    map[string]any{"author": "acme", "revision": float64(3)},
			candidate: map[string]any{"author": "acme"},
			want:      false,
		},
		{
			name:      "both absent",
			stored:    nil,
			candidate: nil,
			want:      true,
		},
		{
			name:      "empty and absent are the same skill",
			stored:    nil,
			candidate: map[string]any{},
			want:      true,
		},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, sameFrontmatterMetadata(tc.stored, tc.candidate))
		})
	}
}

// TestNewImportSupport_EmptyAllowlistRefusesArchive: the production support built
// from a config with no SKILL_IMPORT_ALLOWED_HOSTS allows no non-GitHub host, so
// an archive source is refused 400 before any request.
func TestNewImportSupport_EmptyAllowlistRefusesArchive(t *testing.T) {
	t.Parallel()

	support := NewImportSupport(nil)
	require.NotNil(t, support)
	assert.Empty(t, support.Policy.AllowedHosts)

	_, err := support.Resolver.Parse("https://artifacts.example.com/pdf.tar.gz")
	appErr := requireAppError(t, err, http.StatusBadRequest)
	assert.Contains(t, appErr.Message, "SKILL_IMPORT_ALLOWED_HOSTS")
}

// TestNewImportSupport_HonoursConfiguredAllowlist: the allowlist and the GitHub
// API origin come from config and nowhere else.
func TestNewImportSupport_HonoursConfiguredAllowlist(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{}
	cfg.Skills.ImportAllowedHosts = []string{"artifacts.example.com", " "}
	support := NewImportSupport(cfg)
	require.NotNil(t, support.Resolver)
	assert.Equal(t, []string{"artifacts.example.com"}, support.Policy.AllowedHosts)
	assert.NotNil(t, support.GitHub)
	assert.NotNil(t, support.Archive)
}

// codeloadFixture is a one-file codeload tarball: the wrapper directory a real
// archive carries plus one file under it, enough to prove the fetch reached an
// origin and extracted what it served.
func codeloadFixture(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	body := "---\nname: hello\n---\n\n# hi\n"
	require.NoError(t, tw.WriteHeader(&tar.Header{
		Name: "skills-6d9f/skills/hello/SKILL.md", Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg,
	}))
	_, err := tw.Write([]byte(body))
	require.NoError(t, err)
	require.NoError(t, tw.Close())
	require.NoError(t, gz.Close())
	return buf.Bytes()
}

// TestNewImportSupport_HonoursConfiguredCodeloadOrigin proves the tarball hop
// follows GITHUB_CODELOAD_BASE_URL and that the redirect allowlist follows the
// same host: the fetch succeeds against an httptest origin, which the production
// allowlist would refuse before any request (TestFetch_RefusesNonAllowlistedHost
// in pkg/githubfetch pins that half). A setting that moved only the base URL
// would fail here, because the request URL's host would not be allowlisted.
func TestNewImportSupport_HonoursConfiguredCodeloadOrigin(t *testing.T) {
	t.Parallel()

	var requestedPath string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestedPath = r.URL.Path
		w.Header().Set("Content-Type", "application/gzip")
		_, _ = w.Write(codeloadFixture(t))
	}))
	t.Cleanup(ts.Close)

	cfg := &config.Config{}
	cfg.GitHubSource.CodeloadBaseURL = ts.URL
	support := NewImportSupport(cfg)

	const commit = "6d9f7c8a1b2c3d4e5f60718293a4b5c6d7e8f901"
	root, cleanup, err := support.GitHub.Fetch(context.Background(), "acme", "skills", commit, "", "skills/hello")
	require.NoError(t, err)
	t.Cleanup(cleanup)

	assert.Contains(t, requestedPath, "/acme/skills/tar.gz/"+commit,
		"the tarball must be requested from the configured codeload origin")
	assert.FileExists(t, filepath.Join(root, "SKILL.md"))
}
