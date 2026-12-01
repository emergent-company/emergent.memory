package skills

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/internal/outbound"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
	"github.com/emergent-company/emergent.memory/pkg/githubfetch"
)

// allowArtifacts is the operator allowlist most tests use: one exact host and
// one wildcard, so both matching rules are exercised.
var allowArtifacts = outbound.Policy{AllowedHosts: []string{"artifacts.example.com", "*.cdn.example.com"}}

// apiCall is one request the stub saw. authPresent distinguishes "no header"
// from an empty header, which is the difference the anonymous-resolution rule is
// about.
type apiCall struct {
	method      string
	uri         string
	auth        string
	authPresent bool
}

// apiStub is a GitHub API stand-in that records every request. A test that
// asserts a refusal costs no request reads callCount; a test that asserts a hop
// carried or omitted a credential reads the recorded calls.
type apiStub struct {
	server *httptest.Server
	mu     sync.Mutex
	calls  []apiCall
}

func newAPIStub(t *testing.T, handler http.HandlerFunc) *apiStub {
	t.Helper()
	stub := &apiStub{}
	stub.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth, present := r.Header["Authorization"]
		value := ""
		if len(auth) > 0 {
			value = auth[0]
		}
		stub.mu.Lock()
		stub.calls = append(stub.calls, apiCall{
			method:      r.Method,
			uri:         r.URL.RequestURI(),
			auth:        value,
			authPresent: present,
		})
		stub.mu.Unlock()
		if handler != nil {
			handler(w, r)
		}
	}))
	t.Cleanup(stub.server.Close)
	return stub
}

func (s *apiStub) callCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.calls)
}

func (s *apiStub) recorded() []apiCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]apiCall, len(s.calls))
	copy(out, s.calls)
	return out
}

// resolverFor points a resolver at the stub: that is the only place the API
// origin comes from, so a caller string cannot redirect a request.
func resolverFor(stub *apiStub, policy outbound.Policy) *SourceResolver {
	return NewSourceResolver(SourceResolverConfig{
		APIBaseURL: stub.server.URL,
		Policy:     policy,
		HTTPClient: stub.server.Client(),
	})
}

const testCommit = "0123456789abcdef0123456789abcdef01234567"

// writeJSON answers with a JSON document.
func writeJSON(t *testing.T, w http.ResponseWriter, body string) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(body))
}

// requireAppError asserts err is an *apperror.Error with status and returns it.
func requireAppError(t *testing.T, err error, status int) *apperror.Error {
	t.Helper()
	require.Error(t, err)
	appErr, ok := errors.AsType[*apperror.Error](err)
	require.True(t, ok, "want *apperror.Error, got %T: %v", err, err)
	require.Equal(t, status, appErr.HTTPStatus, "unexpected status for %v", err)
	return appErr
}

// TestParseSource_Forms pins the grammar: the four source forms, the optional
// @ref and #path, and every refusal, each of which is the caller's own string.
func TestParseSource_Forms(t *testing.T) {
	t.Parallel()

	valid := []struct {
		name   string
		raw    string
		policy outbound.Policy
		want   Source
	}{
		{
			name: "shorthand root",
			raw:  "anthropics/skills",
			want: Source{Raw: "anthropics/skills", Form: FormGitHubShorthand, Owner: "anthropics", Repo: "skills"},
		},
		{
			name: "shorthand ref",
			raw:  "anthropics/skills@v1.2.0",
			want: Source{Raw: "anthropics/skills@v1.2.0", Form: FormGitHubShorthand, Owner: "anthropics", Repo: "skills", Ref: "v1.2.0"},
		},
		{
			name: "shorthand ref and path",
			raw:  "github:anthropics/skills@v1.2.0#skills/pdf",
			want: Source{Raw: "github:anthropics/skills@v1.2.0#skills/pdf", Form: FormGitHubShorthand,
				Owner: "anthropics", Repo: "skills", Ref: "v1.2.0", Path: "skills/pdf"},
		},
		{
			name: "shorthand path only",
			raw:  "anthropics/skills#skills/pdf",
			want: Source{Raw: "anthropics/skills#skills/pdf", Form: FormGitHubShorthand,
				Owner: "anthropics", Repo: "skills", Path: "skills/pdf"},
		},
		{
			name: "shorthand with a .git suffix",
			raw:  "acme/skills.git",
			want: Source{Raw: "acme/skills.git", Form: FormGitHubShorthand, Owner: "acme", Repo: "skills"},
		},
		{
			name: "shorthand with .git, ref and path",
			raw:  "acme/skills.git@v1.2.0#skills/pdf",
			want: Source{Raw: "acme/skills.git@v1.2.0#skills/pdf", Form: FormGitHubShorthand,
				Owner: "acme", Repo: "skills", Ref: "v1.2.0", Path: "skills/pdf"},
		},
		{
			name: "path containing a space",
			raw:  "acme/skills#skill dir",
			want: Source{Raw: "acme/skills#skill dir", Form: FormGitHubShorthand, Owner: "acme", Repo: "skills", Path: "skill dir"},
		},
		{
			name: "shorthand qualified ref",
			raw:  "acme/docs@refs/tags/v1.0.0#docs",
			want: Source{Raw: "acme/docs@refs/tags/v1.0.0#docs", Form: FormGitHubShorthand,
				Owner: "acme", Repo: "docs", Ref: "refs/tags/v1.0.0", Path: "docs"},
		},
		{
			name: "tree url root",
			raw:  "https://github.com/anthropics/skills",
			want: Source{Raw: "https://github.com/anthropics/skills", Form: FormGitHubTree, Owner: "anthropics", Repo: "skills"},
		},
		{
			name: "tree url with .git suffix",
			raw:  "https://github.com/anthropics/skills.git",
			want: Source{Raw: "https://github.com/anthropics/skills.git", Form: FormGitHubTree, Owner: "anthropics", Repo: "skills"},
		},
		{
			name: "tree url ref",
			raw:  "https://github.com/anthropics/skills/tree/v1.2.0",
			want: Source{Raw: "https://github.com/anthropics/skills/tree/v1.2.0", Form: FormGitHubTree,
				Owner: "anthropics", Repo: "skills", Ref: "v1.2.0"},
		},
		{
			name: "tree url ref and path",
			raw:  "https://github.com/anthropics/skills/tree/main/skills/pdf",
			want: Source{Raw: "https://github.com/anthropics/skills/tree/main/skills/pdf", Form: FormGitHubTree,
				Owner: "anthropics", Repo: "skills", Ref: "main", Path: "skills/pdf"},
		},
		{
			name:   "archive tar.gz",
			raw:    "https://artifacts.example.com/skills/pdf.tar.gz",
			policy: allowArtifacts,
			want: Source{Raw: "https://artifacts.example.com/skills/pdf.tar.gz", Form: FormArchiveURL,
				ArchiveURL: "https://artifacts.example.com/skills/pdf.tar.gz"},
		},
		{
			name:   "archive zip with query",
			raw:    "https://artifacts.example.com/pdf.zip?version=2",
			policy: allowArtifacts,
			want: Source{Raw: "https://artifacts.example.com/pdf.zip?version=2", Form: FormArchiveURL,
				ArchiveURL: "https://artifacts.example.com/pdf.zip?version=2"},
		},
		{
			name:   "archive on a wildcard-allowed host",
			raw:    "https://x.cdn.example.com/pdf.tgz",
			policy: allowArtifacts,
			want: Source{Raw: "https://x.cdn.example.com/pdf.tgz", Form: FormArchiveURL,
				ArchiveURL: "https://x.cdn.example.com/pdf.tgz"},
		},
		{
			name:   "well-known entry with id",
			raw:    "https://artifacts.example.com/.well-known/agent-skills/index.json#pdf",
			policy: allowArtifacts,
			want: Source{Raw: "https://artifacts.example.com/.well-known/agent-skills/index.json#pdf", Form: FormWellKnown,
				IndexURL: "https://artifacts.example.com/.well-known/agent-skills/index.json", IndexID: "pdf"},
		},
		{
			name:   "well-known index without an id",
			raw:    "https://artifacts.example.com/.well-known/agent-skills/index.json",
			policy: allowArtifacts,
			want: Source{Raw: "https://artifacts.example.com/.well-known/agent-skills/index.json", Form: FormWellKnown,
				IndexURL: "https://artifacts.example.com/.well-known/agent-skills/index.json"},
		},
	}
	for _, tc := range valid {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := ParseSource(tc.raw, tc.policy)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}

	refused := []struct {
		name          string
		raw           string
		policy        outbound.Policy
		wantNotSource bool
		wantMessage   string
	}{
		{name: "ftp scheme", raw: "ftp://example.com/x.zip", wantMessage: "only https"},
		{name: "http scheme", raw: "http://artifacts.example.com/x.zip", policy: allowArtifacts, wantMessage: "only https"},
		{name: "git scheme", raw: "git://github.com/acme/skills", wantMessage: "only https"},
		{name: "bare relative path", raw: "./skills/pdf", wantNotSource: true},
		{name: "trailing separator is a path", raw: "skills/pdf/", wantNotSource: true},
		{name: "single segment is a path", raw: "skills", wantNotSource: true},
		{name: "absolute path", raw: "/tmp/skills", wantNotSource: true},
		{name: "home path", raw: "~/skills", wantNotSource: true},
		{name: "empty", raw: "", wantNotSource: true},
		{name: "empty after the prefix", raw: "github:", wantMessage: "source is required"},
		{name: "non-allowlisted host", raw: "https://evil.example.com/x.zip", policy: allowArtifacts,
			wantMessage: "SKILL_IMPORT_ALLOWED_HOSTS"},
		{name: "empty allowlist", raw: "https://artifacts.example.com/x.zip",
			wantMessage: "SKILL_IMPORT_ALLOWED_HOSTS is empty"},
		{name: "well-known on a non-allowlisted host", raw: "https://evil.example.com/.well-known/agent-skills/index.json#pdf",
			policy: allowArtifacts, wantMessage: "SKILL_IMPORT_ALLOWED_HOSTS"},
		{name: "traversal path", raw: "acme/skills#../../etc", wantMessage: "escapes the repository root"},
		{name: "traversal inner segment", raw: "acme/skills#skills/../../etc", wantMessage: "escapes the repository root"},
		{name: "percent-encoded traversal in a tree url",
			raw:         "https://github.com/acme/skills/tree/main/%2e%2e/%2e%2e/etc",
			wantMessage: "escapes the repository root"},
		{name: "absolute path in a source", raw: "acme/skills#/etc/passwd", wantMessage: "must be relative"},
		{name: "doubled separator", raw: "acme/skills#skills//pdf", wantMessage: "empty segment"},
		{name: "url credentials", raw: "https://user:pass@artifacts.example.com/x.zip", policy: allowArtifacts,
			wantMessage: "credentials"},
		{name: "github url with a port", raw: "https://github.com:8443/acme/skills", wantMessage: "port"},
		{name: "lookalike github host", raw: "https://github.com.evil.com/acme/skills", policy: allowArtifacts,
			wantMessage: "SKILL_IMPORT_ALLOWED_HOSTS"},
		{name: "github url with an unexpected path", raw: "https://github.com/acme/skills/issues/1",
			wantMessage: "owner/repo or owner/repo/tree"},
		{name: "github url with a fragment", raw: "https://github.com/acme/skills#main",
			wantMessage: "must not carry a query or fragment"},
		{name: "archive with a fragment", raw: "https://artifacts.example.com/x.zip#frag", policy: allowArtifacts,
			wantMessage: "fragment"},
		{name: "not an archive", raw: "https://artifacts.example.com/download", policy: allowArtifacts,
			wantMessage: "zip or .tar.gz"},
		{name: "too many segments", raw: "acme/skills/extra", wantMessage: "not a recognised source"},
		{name: "malformed owner", raw: "acme!/skills", wantMessage: "malformed owner"},
		{name: "malformed ref", raw: "acme/skills@v1:2", wantMessage: "ref"},
		{name: "ref with an empty segment", raw: "acme/skills@a//b", wantMessage: "empty segment"},
		{name: "ref with a dot segment", raw: "acme/skills@a/./b", wantMessage: "beginning with a dot"},
		{name: "ref that is a dot", raw: "acme/skills@.", wantMessage: "beginning with a dot"},
		{name: "ref that is a dot dot", raw: "acme/skills@..", wantMessage: "invalid"},
		{name: "ref with a leading slash", raw: "acme/skills@/lead", wantMessage: "empty segment"},
		{name: "ref with a trailing slash", raw: "github:acme/skills@trail/", wantMessage: "empty segment"},
		{name: "ref with a space", raw: "acme/skills@a b", wantMessage: "invalid"},
		{name: "ref ending in a dot", raw: "acme/skills@v1.", wantMessage: "ending with a dot"},
		{name: "ref with a .lock segment", raw: "acme/skills@main.lock", wantMessage: ".lock"},
		{name: "ref longer than a path component", raw: "acme/skills@" + strings.Repeat("a", 300), wantMessage: "longer than"},
	}
	for _, tc := range refused {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := ParseSource(tc.raw, tc.policy)
			requireAppError(t, err, http.StatusBadRequest)
			assert.True(t, got.Form == "", "a refused source must not be returned: %+v", got)
			assert.Equal(t, tc.wantNotSource, errors.Is(err, ErrNotASource),
				"ErrNotASource must be set exactly for inputs that are not sources")
			if tc.wantMessage != "" {
				assert.Contains(t, err.Error(), tc.wantMessage)
			}
		})
	}
}

// TestParseSource_CanonicalIdentity pins the identity rule the stored
// provenance and the idempotency check will compare: GitHub's owner and
// repository names are case-insensitive, so every spelling of one repository
// names one source. A ref and a path are case-sensitive in git and keep their
// case — lowercasing either would name a different revision or directory.
func TestParseSource_CanonicalIdentity(t *testing.T) {
	t.Parallel()

	// D2: github:owner/repo:path, no revision. Two refs of the same subtree are
	// one identity — that is what lets 3.6 replace on a changed files_hash when a
	// version bumps — while the path stays case-sensitive.
	want := "github:acme/skills:Skills/PDF"
	spellings := []string{
		"github:Acme/Skills@v1.2.0#Skills/PDF",
		"ACME/skills@v1.2.0#Skills/PDF",
		"acme/SKILLS@v1.2.0#Skills/PDF",
		"acme/skills.git@v1.2.0#Skills/PDF",
		"https://github.com/Acme/Skills/tree/v1.2.0/Skills/PDF",
		"https://github.com/acme/skills.git/tree/v1.2.0/Skills/PDF",
	}
	for _, raw := range spellings {
		t.Run(raw, func(t *testing.T) {
			t.Parallel()
			src, err := ParseSource(raw, allowArtifacts)
			require.NoError(t, err)
			assert.Equal(t, "acme", src.Owner)
			assert.Equal(t, "skills", src.Repo)
			assert.Equal(t, "v1.2.0", src.Ref, "a ref is case-sensitive and must keep its case")
			assert.Equal(t, "Skills/PDF", src.Path, "a path is case-sensitive and must keep its case")
			assert.Equal(t, want, src.Identity())
			assert.Equal(t, raw, src.Raw, "the caller's spelling is kept for display")
		})
	}

	// The same subtree at a different ref, or with no ref at all, is the same
	// identity: a ref is a revision, not part of what the skill is.
	for _, raw := range []string{
		"acme/skills@v1.2.1#Skills/PDF",
		"acme/skills@main#Skills/PDF",
		"acme/skills#Skills/PDF",
		"github:ACME/Skills@refs/tags/v9#Skills/PDF",
	} {
		src, err := ParseSource(raw, allowArtifacts)
		require.NoError(t, err)
		assert.Equal(t, want, src.Identity(), "%s names the same subtree and must share its identity", raw)
	}

	// The repository root has no trailing colon: github:owner/repo.
	for _, raw := range []string{
		"acme/skills",
		"github:ACME/Skills.git@v1.2.0",
		"https://github.com/Acme/Skills/tree/main",
	} {
		src, err := ParseSource(raw, allowArtifacts)
		require.NoError(t, err)
		assert.Equal(t, "github:acme/skills", src.Identity(), "root spelling for %s", raw)
	}

	// A different path is a different skill, including one that differs only in
	// case: git paths are case-sensitive.
	for _, raw := range []string{
		"acme/skills@v1.2.0#Skills/pdf",
		"acme/skills@v1.2.0#Skills/PDF/extra",
	} {
		src, err := ParseSource(raw, allowArtifacts)
		require.NoError(t, err)
		assert.NotEqual(t, want, src.Identity(), "%s must not collapse onto %s", raw, want)
	}
}

// TestSource_IdentityNonGitHub pins the archive and well-known spellings: the
// parts of a URL that are case-insensitive are normalised for the identity, the
// default port is dropped, and the path keeps its case because a path is not
// case-insensitive. The query is neither reordered nor normalised.
func TestSource_IdentityNonGitHub(t *testing.T) {
	t.Parallel()

	const archive = "archive:https://artifacts.example.com/x.zip"
	for _, raw := range []string{
		"https://artifacts.example.com/x.zip",
		"https://ARTIFACTS.example.com/x.zip",
		"https://Artifacts.Example.COM:443/x.zip",
	} {
		src, err := ParseSource(raw, allowArtifacts)
		require.NoError(t, err)
		assert.Equal(t, archive, src.Identity(), "one archive, one identity for %s", raw)
	}

	// A path is case-sensitive, so the uppercase path is a different archive.
	upper, err := ParseSource("https://artifacts.example.com/A.zip", allowArtifacts)
	require.NoError(t, err)
	assert.NotEqual(t, archive, upper.Identity())

	// Query parameters keep their order: reordering them can change the response.
	first, err := ParseSource("https://artifacts.example.com/x.zip?a=1&b=2", allowArtifacts)
	require.NoError(t, err)
	second, err := ParseSource("https://artifacts.example.com/x.zip?b=2&a=1", allowArtifacts)
	require.NoError(t, err)
	assert.NotEqual(t, first.Identity(), second.Identity())

	// An unreserved percent-escape is the same byte: %7E and ~ are one archive.
	escaped, err := ParseSource("https://artifacts.example.com/x%7Ez.zip", allowArtifacts)
	require.NoError(t, err)
	plain, err := ParseSource("https://artifacts.example.com/x~z.zip", allowArtifacts)
	require.NoError(t, err)
	assert.Equal(t, plain.Identity(), escaped.Identity())
	assert.Equal(t, "archive:https://artifacts.example.com/x~z.zip", escaped.Identity())

	// A reserved escape is not the same byte: %2F is an encoded slash inside a
	// path segment, not a separator, so it must stay distinct.
	encodedSlash, err := ParseSource("https://artifacts.example.com/a%2Fb.zip", allowArtifacts)
	require.NoError(t, err)
	separate, err := ParseSource("https://artifacts.example.com/a/b.zip", allowArtifacts)
	require.NoError(t, err)
	assert.NotEqual(t, separate.Identity(), encodedSlash.Identity())
	assert.Contains(t, encodedSlash.Identity(), "%2F")

	// The well-known identity re-attaches the entry id, which is not part of the
	// stored index URL.
	const index = "well-known:https://artifacts.example.com/.well-known/agent-skills/index.json"
	entry, err := ParseSource("https://ARTIFACTS.example.com/.well-known/agent-skills/index.json#pdf", allowArtifacts)
	require.NoError(t, err)
	assert.Equal(t, index+"#pdf", entry.Identity())
	assert.Equal(t, "https://ARTIFACTS.example.com/.well-known/agent-skills/index.json", entry.IndexURL,
		"the stored index URL keeps the caller's spelling but carries no fragment")

	noID, err := ParseSource("https://artifacts.example.com/.well-known/agent-skills/index.json", allowArtifacts)
	require.NoError(t, err)
	assert.Equal(t, index, noID.Identity())
}

// TestParseSource_RefSegmentLimit pins that the byte limit is per ref
// component, not per ref: a slash-bearing branch may exceed 255 bytes in total
// as long as every component is inside the filesystem's name limit.
func TestParseSource_RefSegmentLimit(t *testing.T) {
	t.Parallel()

	multi := "acme/skills@" + strings.Repeat("a", 130) + "/" + strings.Repeat("b", 130)
	src, err := ParseSource(multi, allowArtifacts)
	require.NoError(t, err)
	assert.Len(t, src.Ref, 261, "a two-component ref may exceed 255 bytes in total")
	assert.Equal(t, "github:acme/skills", src.Identity(), "a ref is not part of the identity")
}

// TestParseSource_RefusesWithoutRequest proves the ordering the spec requires:
// a refused form, a local path, a non-allowlisted host and a traversal are all
// refused before a request, and an allowlisted archive cannot be resolved as a
// GitHub source (so a supplied token can never reach it).
func TestParseSource_RefusesWithoutRequest(t *testing.T) {
	t.Parallel()

	stub := newAPIStub(t, nil)
	resolver := resolverFor(stub, allowArtifacts)

	for _, raw := range []string{
		"ftp://example.com/x.zip",
		"./skills/pdf",
		"/tmp/skills",
		"https://evil.example.com/x.zip",
		"acme/skills#../../etc",
		"https://github.com/acme/skills/issues/1",
		"acme/skills@a//b",
		"acme/skills@a/./b",
		"acme/skills@.",
		"acme/skills@/lead",
		"acme/skills@trail/",
		"acme/skills@a b",
		"acme/skills@" + strings.Repeat("a", 300),
	} {
		t.Run(raw, func(t *testing.T) {
			_, err := resolver.Parse(raw)
			requireAppError(t, err, http.StatusBadRequest)
			assert.Equal(t, 0, stub.callCount(), "a refused source must not make a request")
		})
	}

	t.Run("allowlisted archive is not a GitHub source", func(t *testing.T) {
		src, err := resolver.Parse("https://artifacts.example.com/pdf.tar.gz")
		require.NoError(t, err)
		_, err = resolver.ResolveGitHub(context.Background(), src, "ghp_secret")
		requireAppError(t, err, http.StatusBadRequest)
		assert.Equal(t, 0, stub.callCount(), "a token must not travel to a generic host")
	})
}

// TestResolveGitHub_MultipleSkills proves a repository root yields one candidate
// per skill, sorted, with each candidate's own path.
func TestResolveGitHub_MultipleSkills(t *testing.T) {
	t.Parallel()

	const tree = `{"truncated":false,"tree":[
		{"path":"README.md","type":"blob","sha":"a","size":1},
		{"path":"skills/pdf/SKILL.md","type":"blob","sha":"b","size":1},
		{"path":"skills/pdf/references/REFERENCE.md","type":"blob","sha":"c","size":1},
		{"path":"skills/xlsx/SKILL.md","type":"blob","sha":"d","size":1},
		{"path":"docs/SKILL.md.bak","type":"blob","sha":"e","size":1},
		{"path":"skills","type":"tree","sha":"f"}
	]}`
	stub := newAPIStub(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/repos/acme/skills/commits/v1.2.0":
			_, _ = w.Write([]byte(testCommit + "\n"))
		case r.URL.Path == "/repos/acme/skills/git/trees/"+testCommit:
			assert.Equal(t, "1", r.URL.Query().Get("recursive"), "the walk must be recursive")
			writeJSON(t, w, tree)
		default:
			t.Errorf("unexpected request %s", r.URL.RequestURI())
		}
	})

	resolver := resolverFor(stub, allowArtifacts)
	src, err := resolver.Parse("github:acme/skills@v1.2.0")
	require.NoError(t, err)
	resolved, err := resolver.ResolveGitHub(context.Background(), src, "")
	require.NoError(t, err)

	assert.Equal(t, testCommit, resolved.Commit)
	assert.Equal(t, []SourceCandidate{
		{Path: "skills/pdf", Name: "pdf"},
		{Path: "skills/xlsx", Name: "xlsx"},
	}, resolved.Candidates)
	assert.Equal(t, 2, stub.callCount(), "one ref request and one tree request")
}

// TestResolveGitHub_RequestedRoot proves a named subtree narrows the candidates,
// and that a root which is itself a skill is exactly one candidate.
func TestResolveGitHub_RequestedRoot(t *testing.T) {
	t.Parallel()

	const repoTree = `{"truncated":false,"tree":[
		{"path":"README.md","type":"blob","sha":"a","size":1},
		{"path":"skills/pdf/SKILL.md","type":"blob","sha":"b","size":1},
		{"path":"skills/pdf/references/REFERENCE.md","type":"blob","sha":"c","size":1},
		{"path":"skills/xlsx/SKILL.md","type":"blob","sha":"d","size":1},
		{"path":"skills/nested/deep/SKILL.md","type":"blob","sha":"e","size":1}
	]}`
	const skillTree = `{"truncated":false,"tree":[
		{"path":"SKILL.md","type":"blob","sha":"a","size":1},
		{"path":"references/REFERENCE.md","type":"blob","sha":"b","size":1},
		{"path":"examples/SKILL.md","type":"blob","sha":"c","size":1}
	]}`
	stub := newAPIStub(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/repos/acme/skills/commits/main",
			r.URL.Path == "/repos/acme/solo/commits/main":
			_, _ = w.Write([]byte(testCommit))
		case r.URL.Path == "/repos/acme/skills/git/trees/"+testCommit:
			writeJSON(t, w, repoTree)
		case r.URL.Path == "/repos/acme/solo/git/trees/"+testCommit:
			writeJSON(t, w, skillTree)
		default:
			t.Errorf("unexpected request %s", r.URL.RequestURI())
		}
	})
	resolver := resolverFor(stub, allowArtifacts)

	cases := []struct {
		raw  string
		want []SourceCandidate
	}{
		{"acme/skills@main#skills", []SourceCandidate{
			{Path: "skills/nested/deep", Name: "deep"},
			{Path: "skills/pdf", Name: "pdf"},
			{Path: "skills/xlsx", Name: "xlsx"},
		}},
		{"acme/skills@main#skills/pdf", []SourceCandidate{{Path: "skills/pdf", Name: "pdf"}}},
		{"acme/solo@main", []SourceCandidate{{Path: "", Name: "solo"}}},
	}
	for _, tc := range cases {
		t.Run(tc.raw, func(t *testing.T) {
			src, err := resolver.Parse(tc.raw)
			require.NoError(t, err)
			resolved, err := resolver.ResolveGitHub(context.Background(), src, "")
			require.NoError(t, err)
			assert.Equal(t, tc.want, resolved.Candidates)
		})
	}
}

// TestResolveGitHub_DefaultRef proves a source that names no ref resolves the
// default branch's head in one request: the commit list answers it, so a no-ref
// source costs exactly what a ref'd source costs (a resolution and a tree read),
// and the commit endpoint is never asked for HEAD.
func TestResolveGitHub_DefaultRef(t *testing.T) {
	t.Parallel()

	stub := newAPIStub(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/acme/skills/commits":
			assert.Equal(t, "1", r.URL.Query().Get("per_page"), "the default branch head is the first commit")
			writeJSON(t, w, `[{"sha":"`+testCommit+`"}]`)
		case "/repos/acme/skills/git/trees/" + testCommit:
			writeJSON(t, w, `{"truncated":false,"tree":[{"path":"SKILL.md","type":"blob","sha":"a","size":1}]}`)
		default:
			t.Errorf("unexpected request %s", r.URL.RequestURI())
		}
	})

	src, err := resolverFor(stub, allowArtifacts).Parse("acme/skills")
	require.NoError(t, err)
	resolved, err := resolverFor(stub, allowArtifacts).ResolveGitHub(context.Background(), src, "")
	require.NoError(t, err)

	assert.Equal(t, testCommit, resolved.Commit)
	assert.Equal(t, []SourceCandidate{{Path: "", Name: "skills"}}, resolved.Candidates)
	calls := stub.recorded()
	require.Len(t, calls, 2, "a no-ref source must cost a resolution and a tree read, not a metadata read")
	assert.Equal(t, "/repos/acme/skills/commits?per_page=1", calls[0].uri)
	assert.Equal(t, "/repos/acme/skills/git/trees/"+testCommit+"?recursive=1", calls[1].uri)
}

// TestResolveGitHub_CommitRefMakesNoRefRequest proves a 40-hex ref is canonicalised
// without spending a request, and that the tree is read at that commit.
func TestResolveGitHub_CommitRefMakesNoRefRequest(t *testing.T) {
	t.Parallel()

	stub := newAPIStub(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/acme/skills/git/trees/"+testCommit {
			t.Errorf("unexpected request %s (a commit ref must not be resolved)", r.URL.RequestURI())
		}
		writeJSON(t, w, `{"truncated":false,"tree":[{"path":"SKILL.md","type":"blob","sha":"a","size":1}]}`)
	})

	src, err := resolverFor(stub, allowArtifacts).Parse("acme/skills@" + "0123456789ABCDEF0123456789ABCDEF01234567")
	require.NoError(t, err)
	resolved, err := resolverFor(stub, allowArtifacts).ResolveGitHub(context.Background(), src, "")
	require.NoError(t, err)

	assert.Equal(t, testCommit, resolved.Commit, "the commit must be canonical lowercase")
	assert.Equal(t, 1, stub.callCount())
}

// TestResolveGitHub_Credentials pins the token rule at the resolver seam: no
// token means no Authorization header at all, and a token reaches the API hop.
func TestResolveGitHub_Credentials(t *testing.T) {
	t.Parallel()

	stub := newAPIStub(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/acme/skills/commits/main":
			_, _ = w.Write([]byte(testCommit))
		case "/repos/acme/skills/git/trees/" + testCommit:
			writeJSON(t, w, `{"truncated":false,"tree":[{"path":"SKILL.md","type":"blob","sha":"a","size":1}]}`)
		default:
			t.Errorf("unexpected request %s", r.URL.RequestURI())
		}
	})
	resolver := resolverFor(stub, allowArtifacts)

	for _, tc := range []struct {
		name       string
		token      string
		wantAuth   bool
		wantHeader string
	}{
		{name: "anonymous", token: "", wantAuth: false},
		{name: "token", token: "ghp_secret", wantAuth: true, wantHeader: "Bearer ghp_secret"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := stub.callCount()
			src, err := resolver.Parse("acme/skills@main")
			require.NoError(t, err)
			_, err = resolver.ResolveGitHub(context.Background(), src, tc.token)
			require.NoError(t, err)

			calls := stub.recorded()[before:]
			require.Len(t, calls, 2)
			for _, call := range calls {
				assert.Equal(t, tc.wantAuth, call.authPresent,
					"Authorization presence for %s", call.uri)
				if tc.wantAuth {
					assert.Equal(t, tc.wantHeader, call.auth)
				}
			}
		})
	}
}

// TestResolveGitHub_Errors pins the classification: an indistinguishable 404
// keeps its status and names the token, and any other upstream answer is a 502
// that names the status rather than blaming the caller's source.
func TestResolveGitHub_Errors(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name        string
		status      int
		body        string
		treeStatus  int // when non-zero, the ref resolution succeeds and the tree fails
		treeTrunc   bool
		wantStatus  int
		wantCode    string
		wantMessage string
	}{
		{
			name: "unknown ref or private repository", status: http.StatusNotFound,
			body: `{"message":"Not Found"}`, wantStatus: http.StatusNotFound,
			wantCode: CodeSourceNotFound, wantMessage: "token",
		},
		{
			name: "rate limit", status: http.StatusForbidden,
			body: `{"message":"API rate limit exceeded"}`, wantStatus: http.StatusBadGateway,
			wantCode: CodeSourceUpstream, wantMessage: "403",
		},
		{
			name: "too many requests", status: http.StatusTooManyRequests,
			body: `{"message":"slow down"}`, wantStatus: http.StatusBadGateway,
			wantCode: CodeSourceUpstream, wantMessage: "429",
		},
		{
			name: "upstream failure", status: http.StatusInternalServerError,
			body: `{"message":"boom"}`, wantStatus: http.StatusBadGateway,
			wantCode: CodeSourceUpstream, wantMessage: "500",
		},
		{
			name: "tree too large", status: 0, treeStatus: http.StatusOK, treeTrunc: true,
			wantStatus: http.StatusBadGateway, wantCode: CodeSourceUpstream, wantMessage: "too large",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stub := newAPIStub(t, func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/repos/acme/skills/commits/main" && tc.status != 0:
					w.WriteHeader(tc.status)
					_, _ = w.Write([]byte(tc.body))
				case r.URL.Path == "/repos/acme/skills/commits/main":
					_, _ = w.Write([]byte(testCommit))
				case r.URL.Path == "/repos/acme/skills/git/trees/"+testCommit:
					if tc.treeStatus != 0 {
						w.WriteHeader(tc.treeStatus)
					}
					writeJSON(t, w, `{"truncated":true,"tree":[]}`)
				default:
					t.Errorf("unexpected request %s", r.URL.RequestURI())
				}
			})
			resolver := resolverFor(stub, allowArtifacts)
			src, err := resolver.Parse("acme/skills@main")
			require.NoError(t, err)
			_, err = resolver.ResolveGitHub(context.Background(), src, "")
			appErr := requireAppError(t, err, tc.wantStatus)
			assert.Equal(t, tc.wantCode, appErr.Code)
			assert.Contains(t, appErr.Message, tc.wantMessage)
		})
	}
}

// TestResolveGitHub_TransportFailure proves a hop that never got an answer is a
// 502, not a bad source.
func TestResolveGitHub_TransportFailure(t *testing.T) {
	t.Parallel()

	dead := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	deadURL := dead.URL
	dead.Close()

	resolver := NewSourceResolver(SourceResolverConfig{APIBaseURL: deadURL, Policy: allowArtifacts})
	src, err := resolver.Parse("acme/skills@main")
	require.NoError(t, err)
	_, err = resolver.ResolveGitHub(context.Background(), src, "")
	appErr := requireAppError(t, err, http.StatusBadGateway)
	assert.Equal(t, CodeSourceUpstream, appErr.Code)
	assert.Contains(t, appErr.Message, "could not reach GitHub")
}

// TestResolveGitHub_PathRefusals pins the subtree rules: a path that is not in
// the tree is the caller's error, and a subtree that holds no SKILL.md names what
// it did find.
func TestResolveGitHub_PathRefusals(t *testing.T) {
	t.Parallel()

	const tree = `{"truncated":false,"tree":[
		{"path":"skills","type":"tree","mode":"040000","sha":"t1"},
		{"path":"skills/readme.md","type":"blob","sha":"a","size":1},
		{"path":"skills/sub","type":"tree","mode":"040000","sha":"t2"},
		{"path":"skills/sub/notes.md","type":"blob","sha":"b","size":1},
		{"path":"other/SKILL.md","type":"blob","sha":"c","size":1}
	]}`
	stub := newAPIStub(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/acme/skills/commits/main":
			_, _ = w.Write([]byte(testCommit))
		case "/repos/acme/skills/git/trees/" + testCommit:
			writeJSON(t, w, tree)
		default:
			t.Errorf("unexpected request %s", r.URL.RequestURI())
		}
	})
	resolver := resolverFor(stub, allowArtifacts)

	t.Run("path does not exist", func(t *testing.T) {
		src, err := resolver.Parse("acme/skills@main#nope/deeper")
		require.NoError(t, err)
		_, err = resolver.ResolveGitHub(context.Background(), src, "")
		appErr := requireAppError(t, err, http.StatusBadRequest)
		assert.Contains(t, appErr.Message, "does not exist")
	})

	t.Run("no SKILL.md under the root", func(t *testing.T) {
		src, err := resolver.Parse("acme/skills@main#skills")
		require.NoError(t, err)
		_, err = resolver.ResolveGitHub(context.Background(), src, "")
		appErr := requireAppError(t, err, http.StatusUnprocessableEntity)
		assert.Equal(t, CodeSourceNoSkill, appErr.Code)
		assert.Contains(t, appErr.Message, "readme.md")
		assert.Contains(t, appErr.Message, "sub/")
		paths, ok := appErr.Details["paths"].([]string)
		require.True(t, ok)
		assert.Equal(t, []string{"readme.md", "sub/"}, paths)
	})
}

// TestResolveGitHub_UninstallableTree pins the two entries that exist but cannot
// be imported: a requested path that is a git submodule (its content lives in
// another repository) and a SKILL.md that is a symbolic link (both extractors
// refuse non-regular entries). Each is a 422 naming the path, so a caller learns
// which path is the problem instead of being told it does not exist.
func TestResolveGitHub_UninstallableTree(t *testing.T) {
	t.Parallel()

	const tree = `{"truncated":false,"tree":[
		{"path":"vendor/lib","type":"commit","mode":"160000","sha":"sub"},
		{"path":"skills/pdf/SKILL.md","type":"blob","mode":"120000","sha":"link","size":20},
		{"path":"skills/xlsx/SKILL.md","type":"blob","mode":"100644","sha":"b","size":1},
		{"path":"skills/xlsx/references/link.md","type":"blob","mode":"120000","sha":"l","size":5}
	]}`
	stub := newAPIStub(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/acme/skills/commits/main":
			_, _ = w.Write([]byte(testCommit))
		case "/repos/acme/skills/git/trees/" + testCommit:
			writeJSON(t, w, tree)
		default:
			t.Errorf("unexpected request %s", r.URL.RequestURI())
		}
	})
	resolver := resolverFor(stub, allowArtifacts)

	t.Run("requested root is a submodule", func(t *testing.T) {
		src, err := resolver.Parse("acme/skills@main#vendor/lib")
		require.NoError(t, err)
		_, err = resolver.ResolveGitHub(context.Background(), src, "")
		appErr := requireAppError(t, err, http.StatusUnprocessableEntity)
		assert.Equal(t, CodeSourceInvalidTree, appErr.Code)
		assert.Contains(t, appErr.Message, "git submodule")
		assert.Contains(t, appErr.Message, "vendor/lib")
		assert.NotContains(t, appErr.Message, "does not exist")
	})

	t.Run("requested root is inside a submodule", func(t *testing.T) {
		src, err := resolver.Parse("acme/skills@main#vendor/lib/deeper")
		require.NoError(t, err)
		_, err = resolver.ResolveGitHub(context.Background(), src, "")
		appErr := requireAppError(t, err, http.StatusUnprocessableEntity)
		assert.Equal(t, CodeSourceInvalidTree, appErr.Code)
		assert.Contains(t, appErr.Message, "vendor/lib")
	})

	t.Run("symlinked SKILL.md", func(t *testing.T) {
		src, err := resolver.Parse("acme/skills@main#skills")
		require.NoError(t, err)
		_, err = resolver.ResolveGitHub(context.Background(), src, "")
		appErr := requireAppError(t, err, http.StatusUnprocessableEntity)
		assert.Equal(t, CodeSourceInvalidTree, appErr.Code)
		assert.Contains(t, appErr.Message, "skills/pdf/SKILL.md")
		assert.Contains(t, appErr.Message, "symbolic link")
	})

	t.Run("a symlink outside the requested root still blocks the import", func(t *testing.T) {
		// The 3.3 install downloads the whole-repository tarball, so a link the
		// candidate's files never reach is still refused by the extractor. The
		// plan reports that today rather than promising an install that fails.
		src, err := resolver.Parse("acme/skills@main#skills/xlsx")
		require.NoError(t, err)
		_, err = resolver.ResolveGitHub(context.Background(), src, "")
		appErr := requireAppError(t, err, http.StatusUnprocessableEntity)
		assert.Equal(t, CodeSourceInvalidTree, appErr.Code)
		assert.Contains(t, appErr.Message, "skills/pdf/SKILL.md")
		assert.Contains(t, appErr.Message, "whole-repository tarball")
	})
}

// TestResolveGitHub_RepoWideLinkRefusal pins why the link refusal cannot be
// scoped to a candidate's own SKILL.md: the 3.3 install fetches the
// whole-repository tarball and pkg/githubfetch refuses every link in it, so a
// root skill that ships a symlinked reference document is not installable today
// even though no SKILL.md is a link. A subtree-scoped extraction would lift
// this; until then the plan states today's truth.
func TestResolveGitHub_RepoWideLinkRefusal(t *testing.T) {
	t.Parallel()

	const tree = `{"truncated":false,"tree":[
		{"path":"SKILL.md","type":"blob","mode":"100644","sha":"r","size":1},
		{"path":"references/link.md","type":"blob","mode":"120000","sha":"l","size":5},
		{"path":"examples/SKILL.md","type":"blob","mode":"100644","sha":"e","size":5}
	]}`
	stub := newAPIStub(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/acme/skills/commits/main":
			_, _ = w.Write([]byte(testCommit))
		case "/repos/acme/skills/git/trees/" + testCommit:
			writeJSON(t, w, tree)
		default:
			t.Errorf("unexpected request %s", r.URL.RequestURI())
		}
	})
	resolver := resolverFor(stub, allowArtifacts)
	src, err := resolver.Parse("acme/skills@main")
	require.NoError(t, err)
	_, err = resolver.ResolveGitHub(context.Background(), src, "")
	appErr := requireAppError(t, err, http.StatusUnprocessableEntity)
	assert.Equal(t, CodeSourceInvalidTree, appErr.Code)
	assert.Contains(t, appErr.Message, "references/link.md")
	assert.Contains(t, appErr.Message, "symbolic link")
}

// TestResolveGitHub_SubmoduleInCandidateSubtree pins the second half of the
// installability rule. pkg/githubfetch does not refuse a gitlink itself, but the
// repository tarball carries no submodule content, so a candidate whose subtree
// includes one would install silently incomplete. A gitlink outside every
// candidate is harmless and stays allowed.
func TestResolveGitHub_SubmoduleInCandidateSubtree(t *testing.T) {
	t.Parallel()

	resolverForTree := func(t *testing.T, tree string) *SourceResolver {
		t.Helper()
		stub := newAPIStub(t, func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/repos/acme/skills/commits/main":
				_, _ = w.Write([]byte(testCommit))
			case "/repos/acme/skills/git/trees/" + testCommit:
				writeJSON(t, w, tree)
			default:
				t.Errorf("unexpected request %s", r.URL.RequestURI())
			}
		})
		return resolverFor(stub, allowArtifacts)
	}

	t.Run("a gitlink inside a candidate refuses the plan", func(t *testing.T) {
		resolver := resolverForTree(t, `{"truncated":false,"tree":[
			{"path":"skills/xlsx/SKILL.md","type":"blob","mode":"100644","sha":"b","size":1},
			{"path":"skills/xlsx/vendor/lib","type":"commit","mode":"160000","sha":"sub"}
		]}`)
		src, err := resolver.Parse("acme/skills@main")
		require.NoError(t, err)
		_, err = resolver.ResolveGitHub(context.Background(), src, "")
		appErr := requireAppError(t, err, http.StatusUnprocessableEntity)
		assert.Equal(t, CodeSourceInvalidTree, appErr.Code)
		assert.Contains(t, appErr.Message, "skills/xlsx/vendor/lib")
		assert.Contains(t, appErr.Message, "git submodule")
		assert.Contains(t, appErr.Message, "incomplete")
	})

	t.Run("a root skill containing a gitlink refuses the plan", func(t *testing.T) {
		resolver := resolverForTree(t, `{"truncated":false,"tree":[
			{"path":"SKILL.md","type":"blob","mode":"100644","sha":"r","size":1},
			{"path":"vendor/lib","type":"commit","mode":"160000","sha":"sub"}
		]}`)
		src, err := resolver.Parse("acme/skills@main")
		require.NoError(t, err)
		_, err = resolver.ResolveGitHub(context.Background(), src, "")
		appErr := requireAppError(t, err, http.StatusUnprocessableEntity)
		assert.Equal(t, CodeSourceInvalidTree, appErr.Code)
		assert.Contains(t, appErr.Message, "vendor/lib")
	})

	t.Run("a gitlink outside every candidate is not in the way", func(t *testing.T) {
		resolver := resolverForTree(t, `{"truncated":false,"tree":[
			{"path":"skills/xlsx/SKILL.md","type":"blob","mode":"100644","sha":"b","size":1},
			{"path":"vendor/other","type":"commit","mode":"160000","sha":"sub"}
		]}`)
		src, err := resolver.Parse("acme/skills@main#skills")
		require.NoError(t, err)
		resolved, err := resolver.ResolveGitHub(context.Background(), src, "")
		require.NoError(t, err)
		assert.Equal(t, []SourceCandidate{{Path: "skills/xlsx", Name: "xlsx"}}, resolved.Candidates)
	})
}

// TestSource_HostClass pins the host-class table the policy relies on: only the
// GitHub forms are fetched from fixed hosts.
func TestSource_HostClass(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		raw  string
		want HostClass
	}{
		{"acme/skills", HostClassGitHub},
		{"https://github.com/acme/skills/tree/main/x", HostClassGitHub},
		{"https://artifacts.example.com/x.zip", HostClassOperatorAllowlist},
		{"https://artifacts.example.com/.well-known/agent-skills/index.json#pdf", HostClassOperatorAllowlist},
	} {
		src, err := ParseSource(tc.raw, allowArtifacts)
		require.NoError(t, err)
		assert.Equal(t, tc.want, src.HostClass(), "host class for %s", tc.raw)
	}
}

// TestResolveGitHub_TreeRequestIsAtTheCommit is a direct assertion that the tree
// walk uses the resolved commit and never the caller's ref: a ref that moves
// between resolution and the walk must not change what is enumerated.
func TestResolveGitHub_TreeRequestIsAtTheCommit(t *testing.T) {
	t.Parallel()

	stub := newAPIStub(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/acme/skills/commits/main":
			_, _ = w.Write([]byte(testCommit))
		case "/repos/acme/skills/git/trees/" + testCommit:
			writeJSON(t, w, `{"truncated":false,"tree":[{"path":"SKILL.md","type":"blob","sha":"a","size":1}]}`)
		default:
			t.Errorf("unexpected request %s", r.URL.RequestURI())
		}
	})
	resolver := resolverFor(stub, allowArtifacts)
	src, err := resolver.Parse("acme/skills@main")
	require.NoError(t, err)
	_, err = resolver.ResolveGitHub(context.Background(), src, "")
	require.NoError(t, err)

	calls := stub.recorded()
	require.Len(t, calls, 2)
	for _, call := range calls {
		assert.NotContains(t, call.uri, "/git/trees/main", "the walk must not use the ref")
	}
}

// TestParseSource_GitHubTreePathNeedsRef guards the ambiguity rule: a path after
// tree/ without a ref segment is not a source, rather than being guessed at. The
// refusal is the caller's 400 with the grammar in the message, not just any
// error.
func TestParseSource_GitHubTreePathNeedsRef(t *testing.T) {
	t.Parallel()

	_, err := ParseSource("https://github.com/acme/skills/tree", allowArtifacts)
	appErr := requireAppError(t, err, http.StatusBadRequest)
	assert.Equal(t, CodeSourceInvalid, appErr.Code)
	assert.Contains(t, appErr.Message, "owner/repo or owner/repo/tree")
}

// TestResolveGitHub_EmptyRepository proves the empty-repository answer stays an
// upstream failure that names GitHub's status: the commit list replies 409, and
// reporting that as the caller's bad source would make a content problem look
// like a typo.
func TestResolveGitHub_EmptyRepository(t *testing.T) {
	t.Parallel()

	stub := newAPIStub(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/acme/skills/commits" {
			t.Errorf("unexpected request %s", r.URL.RequestURI())
		}
		w.WriteHeader(http.StatusConflict)
		writeJSON(t, w, `{"message":"Git Repository is empty."}`)
	})
	resolver := resolverFor(stub, allowArtifacts)
	src, err := resolver.Parse("acme/skills")
	require.NoError(t, err)
	_, err = resolver.ResolveGitHub(context.Background(), src, "")
	appErr := requireAppError(t, err, http.StatusBadGateway)
	assert.Equal(t, CodeSourceUpstream, appErr.Code)
	assert.Contains(t, appErr.Message, "409")
	assert.Equal(t, 1, stub.callCount(), "an empty repository must not be probed further")
}

// resolverWithCaps points a resolver at the stub and tightens the extraction caps
// the resolution predicts, so a small tree exercises the boundary a real
// 20000-entry / 200 MiB repository would.
func resolverWithCaps(stub *apiStub, maxFiles int, maxBytes int64) *SourceResolver {
	return NewSourceResolver(SourceResolverConfig{
		APIBaseURL:        stub.server.URL,
		Policy:            allowArtifacts,
		HTTPClient:        stub.server.Client(),
		MaxArchiveFiles:   maxFiles,
		MaxExtractedBytes: maxBytes,
	})
}

// treeStub answers the ref and tree hops for acme/skills@v1 with tree.
func treeStub(t *testing.T, tree string) *apiStub {
	t.Helper()
	return newAPIStub(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/acme/skills/commits/v1":
			_, _ = w.Write([]byte(testCommit))
		case "/repos/acme/skills/git/trees/" + testCommit:
			writeJSON(t, w, tree)
		default:
			t.Errorf("unexpected request %s", r.URL.RequestURI())
		}
	})
}

// TestResolveGitHub_PredictsEntryCap pins the first half of the plan-time
// prediction: a candidate whose subtree carries more entries than the extraction
// cap is refused when the source is resolved, with the same 413 archive_too_large
// the install would answer, naming the skill.
func TestResolveGitHub_PredictsEntryCap(t *testing.T) {
	t.Parallel()

	const tree = `{"truncated":false,"tree":[
		{"path":"skills/pdf/SKILL.md","type":"blob","sha":"a","size":1},
		{"path":"skills/pdf/references/one.md","type":"blob","sha":"b","size":1},
		{"path":"skills/pdf/references/two.md","type":"blob","sha":"c","size":1},
		{"path":"skills/pdf/examples/three.md","type":"blob","sha":"d","size":1}
	]}`
	stub := treeStub(t, tree)
	resolver := resolverWithCaps(stub, 3, 0)

	src, err := resolver.Parse("acme/skills@v1")
	require.NoError(t, err)
	_, err = resolver.ResolveGitHub(context.Background(), src, "")

	appErr := requireAppError(t, err, http.StatusRequestEntityTooLarge)
	assert.Equal(t, githubfetch.CodeArchiveTooLarge, appErr.Code)
	assert.Contains(t, appErr.Message, `"pdf"`, "the refusal names the skill that is too large")
	assert.Contains(t, appErr.Message, "4 entries")
	assert.Contains(t, appErr.Message, "3-entry extraction cap")
}

// TestResolveGitHub_PredictsExtractedByteCap pins the second half: a candidate
// whose blobs total more than the uncompressed-byte cap is refused at resolution
// with 413, not promised and then refused at confirm.
func TestResolveGitHub_PredictsExtractedByteCap(t *testing.T) {
	t.Parallel()

	const tree = `{"truncated":false,"tree":[
		{"path":"skills/pdf/SKILL.md","type":"blob","sha":"a","size":60},
		{"path":"skills/pdf/references/big.md","type":"blob","sha":"b","size":60}
	]}`
	stub := treeStub(t, tree)
	resolver := resolverWithCaps(stub, 0, 100)

	src, err := resolver.Parse("acme/skills@v1")
	require.NoError(t, err)
	_, err = resolver.ResolveGitHub(context.Background(), src, "")

	appErr := requireAppError(t, err, http.StatusRequestEntityTooLarge)
	assert.Equal(t, githubfetch.CodeArchiveTooLarge, appErr.Code)
	assert.Contains(t, appErr.Message, `"pdf"`)
	assert.Contains(t, appErr.Message, "120 bytes")
	assert.Contains(t, appErr.Message, "100-byte extraction cap")
}

// TestResolveGitHub_CapsAreScopedToTheCandidate proves the prediction follows the
// install: the fetch extracts only the requested subtree, so a large directory
// outside the candidate does not count against the skill's caps.
func TestResolveGitHub_CapsAreScopedToTheCandidate(t *testing.T) {
	t.Parallel()

	const tree = `{"truncated":false,"tree":[
		{"path":"skills/pdf/SKILL.md","type":"blob","sha":"a","size":1},
		{"path":"docs/one.md","type":"blob","sha":"b","size":1},
		{"path":"docs/two.md","type":"blob","sha":"c","size":1},
		{"path":"docs/three.md","type":"blob","sha":"d","size":1},
		{"path":"docs/four.md","type":"blob","sha":"e","size":1}
	]}`
	stub := treeStub(t, tree)
	resolver := resolverWithCaps(stub, 3, 0)

	src, err := resolver.Parse("acme/skills@v1#skills/pdf")
	require.NoError(t, err)
	resolved, err := resolver.ResolveGitHub(context.Background(), src, "")
	require.NoError(t, err, "the repository is over the cap but the installed subtree is not")
	require.Len(t, resolved.Candidates, 1)
	assert.Equal(t, "skills/pdf", resolved.Candidates[0].Path)
}

// TestResolveGitHub_CapBoundaryIsAccepted pins the comparison: a tree exactly at
// the caps is accepted (the fetch refuses only what exceeds them), and a resolved
// source carries the one caveat no plan can compute — the compressed size.
func TestResolveGitHub_CapBoundaryIsAccepted(t *testing.T) {
	t.Parallel()

	const tree = `{"truncated":false,"tree":[
		{"path":"skills/pdf/SKILL.md","type":"blob","sha":"a","size":40},
		{"path":"skills/pdf/references/a.md","type":"blob","sha":"b","size":30},
		{"path":"skills/pdf/references/b.md","type":"blob","sha":"c","size":30}
	]}`
	stub := treeStub(t, tree)
	resolver := resolverWithCaps(stub, 3, 100)

	src, err := resolver.Parse("acme/skills@v1")
	require.NoError(t, err)
	resolved, err := resolver.ResolveGitHub(context.Background(), src, "")
	require.NoError(t, err)
	require.Len(t, resolved.Candidates, 1)
	assert.Equal(t, "skills/pdf", resolved.Candidates[0].Path)
	require.Len(t, resolved.Warnings, 1)
	assert.Equal(t, InstallCapsCaveat, resolved.Warnings[0])
	assert.Contains(t, resolved.Warnings[0], "compressed archive size",
		"the caveat is the one cap a plan cannot predict")
}
