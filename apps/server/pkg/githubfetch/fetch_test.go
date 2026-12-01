package githubfetch

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/pkg/apperror"
)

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

// testFetcher binds a fetcher to an httptest origin with the production
// redirect policy and caller-supplied limits.
func testFetcher(t *testing.T, baseURL string, client *http.Client, maxArchive, maxExtract int64, maxFiles int) *Fetcher {
	t.Helper()
	u, err := url.Parse(baseURL)
	require.NoError(t, err)
	return NewWith(Config{
		BaseURL:           baseURL,
		AllowedHost:       u.Host,
		Client:            client,
		MaxArchiveBytes:   maxArchive,
		MaxExtractedBytes: maxExtract,
		MaxFiles:          maxFiles,
	})
}

func requireAppError(t *testing.T, err error, status int) {
	t.Helper()
	require.Error(t, err)
	apErr, ok := errors.AsType[*apperror.Error](err)
	require.True(t, ok, "want *apperror.Error, got %T: %v", err, err)
	assert.Equal(t, status, apErr.HTTPStatus, "status = %d, want %d: %v", apErr.HTTPStatus, status, err)
}

// TestFetch_RefusesNonAllowlistedHostBeforeRequest proves the request-URL guard:
// once the production allowlist is installed, a fetcher whose origin is any
// other host refuses before the transport is touched.
func TestFetch_RefusesNonAllowlistedHostBeforeRequest(t *testing.T) {
	t.Parallel()

	var called atomic.Bool
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called.Store(true)
		t.Errorf("unexpected request to a non-allowlisted host: %s", r.URL)
	}))
	t.Cleanup(ts.Close)

	// The production allowlist is codeload.github.com; this origin is not on it.
	// The injected client is a real, working TLS client for ts, so the only
	// thing that can refuse the fetch is the host guard.
	f := NewWith(Config{
		BaseURL:     ts.URL,
		AllowedHost: codeloadHost,
		Client:      ts.Client(),
	})
	_, _, err := f.Fetch(context.Background(), "org", "repo", "HEAD", "", "")
	requireAppError(t, err, http.StatusBadGateway)
	assert.False(t, called.Load(), "no HTTP request may be made to a non-allowlisted host")
}

// TestFetch_TLSServerThroughInjectedClient proves the injected-client seam: an
// httptest TLS origin is fetched through the server's own client without
// weakening the redirect rule or the timeout.
func TestFetch_TLSServerThroughInjectedClient(t *testing.T) {
	t.Parallel()

	archive := buildTarGz(t, []tarEntry{{name: "repo-HEAD/packs/pack.yaml", body: "name: x\n"}})
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/gzip")
		_, _ = w.Write(archive)
	}))
	t.Cleanup(ts.Close)

	f := testFetcher(t, ts.URL, ts.Client(), 1<<20, 1<<20, 100)
	root, cleanup, err := f.Fetch(context.Background(), "org", "repo", "HEAD", "", "")
	require.NoError(t, err)
	t.Cleanup(cleanup)
	_, err = os.Stat(filepath.Join(root, "packs", "pack.yaml"))
	require.NoError(t, err)
}

func TestFetch_RejectsRedirectToNonAllowlistedHost(t *testing.T) {
	t.Parallel()

	evil := servingTarball(t, buildTarGz(t, []tarEntry{{name: "repo-HEAD/packs/p.yaml", body: "name: x\n"}}))
	allowed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, evil.URL+"/org/repo/tar.gz/HEAD", http.StatusFound)
	}))
	t.Cleanup(allowed.Close)

	// The redirect off the allowlisted origin is refused (here by the https rule
	// first, on the plain-http test servers; TestClient_RedirectPolicy covers
	// the host branch directly).
	f := testFetcher(t, allowed.URL, nil, 1<<20, 1<<20, 100)
	_, _, err := f.Fetch(context.Background(), "org", "repo", "HEAD", "", "")
	requireAppError(t, err, http.StatusBadGateway)
}

// TestClient_RedirectPolicy exercises the redirect allowlist directly: every
// hop must be https AND on the exact allowlisted codeload host.
func TestClient_RedirectPolicy(t *testing.T) {
	t.Parallel()

	f := New()

	mkReq := func(raw string) *http.Request {
		return httptest.NewRequest(http.MethodGet, raw, nil)
	}

	cases := []struct {
		name    string
		rawURL  string
		via     int
		wantErr bool
	}{
		{"same https codeload host allowed", "https://" + codeloadHost + "/org/repo/tar.gz/HEAD", 1, false},
		{"different host refused", "https://evil.example.com/org/repo/tar.gz/HEAD", 1, true},
		{"same host over http refused", "http://" + codeloadHost + "/org/repo/tar.gz/HEAD", 1, true},
		{"too many redirects refused", "https://" + codeloadHost + "/org/repo/tar.gz/HEAD", 10, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			via := make([]*http.Request, tc.via)
			err := f.client.CheckRedirect(mkReq(tc.rawURL), via)
			if tc.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

// TestExtractArchiveEnforcesEntryAndByteLimits exercises the extraction caps
// directly, at limits the production defaults are far above.
func TestExtractArchiveEnforcesEntryAndByteLimits(t *testing.T) {
	t.Parallel()

	data := buildTarGz(t, []tarEntry{
		{name: "a", body: "aaa"},
		{name: "b", body: "bbb"},
	})
	if err := extractArchiveSafe(bytes.NewReader(data), t.TempDir(), 1, 1<<20); err == nil {
		t.Fatalf("expected entry-count limit to refuse the archive")
	}
	if err := extractArchiveSafe(bytes.NewReader(data), t.TempDir(), 10, 4); err == nil {
		t.Fatalf("expected byte limit to refuse the archive")
	}
}

func TestFetch_SizeCapExceeded(t *testing.T) {
	t.Parallel()

	ts := servingTarball(t, bytes.Repeat([]byte("x"), 4096))
	f := testFetcher(t, ts.URL, nil, 512, 1<<20, 100)
	_, _, err := f.Fetch(context.Background(), "org", "repo", "HEAD", "", "")
	requireAppError(t, err, http.StatusRequestEntityTooLarge)
}

// TestFetch_FileCountCap verifies the extracted-entry-count cap (20000 in
// production) is enforced at the boundary: exactly maxFiles regular files are
// extracted, maxFiles+1 is rejected as too large (413).
func TestFetch_FileCountCap(t *testing.T) {
	t.Parallel()

	archive := buildTarGz(t, []tarEntry{
		{name: "repo-HEAD/packs/pack.yaml", body: "name: cap\nversion: 1.0.0\nobjectTypes:\n  - name: Thing\n"},
		{name: "repo-HEAD/a.txt", body: "a"},
		{name: "repo-HEAD/b.txt", body: "b"},
	})

	t.Run("at cap accepted", func(t *testing.T) {
		t.Parallel()
		ts := servingTarball(t, archive)
		f := testFetcher(t, ts.URL, nil, 1<<20, 1<<20, 3)
		root, cleanup, err := f.Fetch(context.Background(), "org", "repo", "HEAD", "", "")
		require.NoError(t, err)
		t.Cleanup(cleanup)
		require.NotEmpty(t, root)
	})

	t.Run("over cap rejected", func(t *testing.T) {
		t.Parallel()
		ts := servingTarball(t, archive)
		f := testFetcher(t, ts.URL, nil, 1<<20, 1<<20, 2)
		_, _, err := f.Fetch(context.Background(), "org", "repo", "HEAD", "", "")
		requireAppError(t, err, http.StatusRequestEntityTooLarge)
	})
}

// TestFetch_ExtractedBytesCap verifies the total extracted-bytes cap (200 MiB
// in production) is enforced at the boundary: exactly maxExtractBytes of regular
// file content is extracted, one byte more is rejected as too large (413).
func TestFetch_ExtractedBytesCap(t *testing.T) {
	t.Parallel()

	// Two 4-byte files = 8 extracted content bytes; directory headers carry no
	// content and must not count toward the byte cap.
	archive := buildTarGz(t, []tarEntry{
		{name: "repo-HEAD/", typ: tar.TypeDir},
		{name: "repo-HEAD/a.txt", body: "aaaa"},
		{name: "repo-HEAD/b.txt", body: "bbbb"},
	})

	t.Run("at cap accepted", func(t *testing.T) {
		t.Parallel()
		ts := servingTarball(t, archive)
		f := testFetcher(t, ts.URL, nil, 1<<20, 8, 100)
		root, cleanup, err := f.Fetch(context.Background(), "org", "repo", "HEAD", "", "")
		require.NoError(t, err)
		t.Cleanup(cleanup)
		require.NotEmpty(t, root)
	})

	t.Run("over cap rejected", func(t *testing.T) {
		t.Parallel()
		ts := servingTarball(t, archive)
		f := testFetcher(t, ts.URL, nil, 1<<20, 7, 100)
		_, _, err := f.Fetch(context.Background(), "org", "repo", "HEAD", "", "")
		requireAppError(t, err, http.StatusRequestEntityTooLarge)
	})
}

func TestFetch_RejectsUnsafeArchiveEntries(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		entry tarEntry
	}{
		{"path traversal", tarEntry{name: "../evil.txt", body: "pwned"}},
		{"nested traversal", tarEntry{name: "repo-HEAD/../../evil.txt", body: "pwned"}},
		{"absolute path", tarEntry{name: "/tmp/evil.txt", body: "pwned"}},
		{"escaping symlink", tarEntry{name: "repo-HEAD/link", typ: tar.TypeSymlink, link: "/etc/passwd"}},
		{"escaping hardlink", tarEntry{name: "repo-HEAD/link", typ: tar.TypeLink, link: "../../etc/passwd"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ts := servingTarball(t, buildTarGz(t, []tarEntry{tc.entry}))
			f := testFetcher(t, ts.URL, nil, 1<<20, 1<<20, 100)
			_, _, err := f.Fetch(context.Background(), "org", "repo", "HEAD", "", "")
			requireAppError(t, err, http.StatusBadRequest)
		})
	}
}

func TestFetch_HappyPath(t *testing.T) {
	t.Parallel()

	archive := buildTarGz(t, []tarEntry{
		{name: "repo-HEAD/", typ: tar.TypeDir},
		{name: "repo-HEAD/packs/pack.yaml", body: "name: imported-pack\nversion: 1.2.3\ndescription: Imported\nauthor: tester\nobjectTypes:\n  - name: Thing\n    label: Thing\n"},
	})
	ts := servingTarball(t, archive)
	f := testFetcher(t, ts.URL, nil, 1<<20, 1<<20, 100)

	root, cleanup, err := f.Fetch(context.Background(), "org", "repo", "HEAD", "", "")
	require.NoError(t, err)
	t.Cleanup(cleanup)

	got, err := os.ReadFile(filepath.Join(root, "packs", "pack.yaml"))
	require.NoError(t, err)
	assert.Contains(t, string(got), "name: imported-pack")
}

// TestFetch_TokenSentNeverLeaked verifies the token is sent as an outbound
// Authorization header but never appears in a fetch error.
func TestFetch_TokenSentNeverLeaked(t *testing.T) {
	t.Parallel()

	const token = "ghp_SUPER_SECRET_TOKEN"
	var gotAuth string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(ts.Close)

	f := testFetcher(t, ts.URL, nil, 1<<20, 1<<20, 100)
	_, _, err := f.Fetch(context.Background(), "org", "repo", "HEAD", token, "")
	requireAppError(t, err, http.StatusBadGateway)
	assert.Equal(t, "token "+token, gotAuth, "token must be sent as an Authorization header")
	assert.NotContains(t, err.Error(), token, "token must never appear in an error")
}

// TestFetch_RefusesTarTypeCollision classifies a malformed tarball as the
// caller's error: a tar whose entry collides with an earlier entry of another
// type is a 400, not the 500 a failed syscall would raise. Duplicate same-type
// names are not exercised here because they are allowed (last extraction wins).
//
// The codeload path had no status for this shape before the guard — the failed
// MkdirAll/OpenFile surfaced as an internal error — so this pins the
// classification the zip path already answers (#1734).
func TestFetch_RefusesTarTypeCollision(t *testing.T) {
	t.Parallel()

	cases := map[string][]tarEntry{
		"file then directory":    {{name: "bundle/d", body: "x"}, {name: "bundle/d/", typ: tar.TypeDir}},
		"directory then file":    {{name: "bundle/d/", typ: tar.TypeDir}, {name: "bundle/d", body: "x"}},
		"file then child":        {{name: "bundle/d", body: "x"}, {name: "bundle/d/child.txt", body: "y"}},
		"file then nested child": {{name: "bundle/d", body: "x"}, {name: "bundle/d/a/child.txt", body: "y"}},
	}
	for name, entries := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ts := servingTarball(t, buildTarGz(t, entries))
			f := testFetcher(t, ts.URL, nil, 1<<20, 1<<20, 100)
			_, cleanup, err := f.Fetch(context.Background(), "org", "repo", "HEAD", "", "")
			t.Cleanup(cleanup)
			requireAppError(t, err, http.StatusBadRequest)
		})
	}
}

// TestExtractArchiveSafe_AllowsDuplicateSameType pins the other half of the
// guard: a well-formed archive may name the same path twice at the same type,
// and the last extraction wins rather than being refused as a collision.
func TestExtractArchiveSafe_AllowsDuplicateSameType(t *testing.T) {
	t.Parallel()

	dest := t.TempDir()
	data := buildTarGz(t, []tarEntry{
		{name: "bundle/d/", typ: tar.TypeDir},
		{name: "bundle/d/f.txt", body: "first"},
		{name: "bundle/d/f.txt", body: "second"},
	})
	if err := extractArchiveSafe(bytes.NewReader(data), dest, 100, 1<<20); err != nil {
		t.Fatalf("same-type duplicate must not be a collision: %v", err)
	}
}

// TestFetch_SubtreeScopesSymlinkRefusal is the regression for #1752: a
// repository that contains a symlink anywhere cannot have any of its skills
// installed, because extraction refused every link in the whole tarball. Scoped
// to the candidate subtree, a link elsewhere is ignored; a link inside the
// subtree is still refused.
func TestFetch_SubtreeScopesSymlinkRefusal(t *testing.T) {
	t.Parallel()

	tree := func(linkName string) []tarEntry {
		return []tarEntry{
			{name: "repo-HEAD/", typ: tar.TypeDir},
			{name: "repo-HEAD/skills/demo/SKILL.md", body: "---\nname: demo\n---\nbody\n"},
			{name: "repo-HEAD/skills/demo/scripts/run.sh", body: "#!/bin/sh\necho hi\n"},
			{name: "repo-HEAD/README.md", body: "outside the subtree\n"},
			{name: "repo-HEAD/docs/latest", typ: tar.TypeSymlink, link: "../README.md"},
			{name: linkName, typ: tar.TypeSymlink, link: "../README.md"},
		}
	}

	t.Run("symlink outside the subtree does not block", func(t *testing.T) {
		t.Parallel()

		ts := servingTarball(t, buildTarGz(t, tree("repo-HEAD/unrelated-link")))
		f := testFetcher(t, ts.URL, nil, 1<<20, 1<<20, 100)

		root, cleanup, err := f.Fetch(context.Background(), "org", "repo", "HEAD", "", "skills/demo")
		require.NoError(t, err)
		t.Cleanup(cleanup)

		got, err := os.ReadFile(filepath.Join(root, "SKILL.md"))
		require.NoError(t, err)
		assert.Contains(t, string(got), "name: demo")
		_, err = os.Stat(filepath.Join(root, "scripts", "run.sh"))
		require.NoError(t, err)

		// Only the requested subtree was extracted: the repository file beside
		// it and the docs directory holding the link are not there.
		wrapper := filepath.Dir(filepath.Dir(root)) // root is wrapper/skills/demo
		_, err = os.Stat(filepath.Join(wrapper, "README.md"))
		assert.ErrorIs(t, err, os.ErrNotExist)
		_, err = os.Stat(filepath.Join(wrapper, "docs"))
		assert.ErrorIs(t, err, os.ErrNotExist)
	})

	t.Run("symlink inside the subtree is still refused", func(t *testing.T) {
		t.Parallel()

		ts := servingTarball(t, buildTarGz(t, tree("repo-HEAD/skills/demo/link")))
		f := testFetcher(t, ts.URL, nil, 1<<20, 1<<20, 100)

		_, _, err := f.Fetch(context.Background(), "org", "repo", "HEAD", "", "skills/demo")
		requireAppError(t, err, http.StatusBadRequest)
		assert.Contains(t, err.Error(), "skills/demo/link",
			"the refusal must name the link that is inside the requested subtree")
	})
}

// TestFetch_SubtreeMissingIsCallerError pins the other half of the scope rule: a
// subtree with nothing extracted under it is the caller's error, not an empty
// install whose root does not exist.
func TestFetch_SubtreeMissingIsCallerError(t *testing.T) {
	t.Parallel()

	archive := buildTarGz(t, []tarEntry{
		{name: "repo-HEAD/skills/demo/SKILL.md", body: "---\nname: demo\n---\nbody\n"},
		{name: "repo-HEAD/docs/latest", typ: tar.TypeSymlink, link: "../README.md"},
	})
	ts := servingTarball(t, archive)
	f := testFetcher(t, ts.URL, nil, 1<<20, 1<<20, 100)

	_, _, err := f.Fetch(context.Background(), "org", "repo", "HEAD", "", "skills/absent")
	requireAppError(t, err, http.StatusBadRequest)
	assert.Contains(t, err.Error(), "skills/absent")
}

// TestFetch_RejectsInvalidSubtreePath refuses a path that is not a repository-
// relative subtree before any request is made: the prefix is resolved against
// the extraction root, so an absolute or traversing path must never reach the
// archive walker.
func TestFetch_RejectsInvalidSubtreePath(t *testing.T) {
	t.Parallel()

	var called atomic.Bool
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		called.Store(true)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(ts.Close)

	f := testFetcher(t, ts.URL, nil, 1<<20, 1<<20, 100)
	for _, prefix := range []string{"../etc", "/etc/passwd", "skills/../../etc"} {
		t.Run(prefix, func(t *testing.T) {
			_, _, err := f.Fetch(context.Background(), "org", "repo", "HEAD", "", prefix)
			requireAppError(t, err, http.StatusBadRequest)
		})
	}
	assert.False(t, called.Load(), "an invalid subtree must be refused before the archive is fetched")
}
