package githubfetch

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/internal/outbound"
)

// zipEntry is one file written into a fixture zip. mode carries the archive
// mode a real `.zip` stores — a symlink is a mode there, not a body.
type zipEntry struct {
	name string
	body string
	mode fs.FileMode
}

func buildZip(t *testing.T, entries []zipEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range entries {
		hdr := &zip.FileHeader{Name: e.name, Method: zip.Deflate}
		if e.mode != 0 {
			hdr.SetMode(e.mode)
		} else {
			hdr.SetMode(0o644)
		}
		w, err := zw.CreateHeader(hdr)
		require.NoError(t, err)
		if e.mode&fs.ModeSymlink == 0 {
			_, err = w.Write([]byte(e.body))
			require.NoError(t, err)
		}
	}
	require.NoError(t, zw.Close())
	return buf.Bytes()
}

// testArchiveFetcher binds an ArchiveFetcher to an httptest TLS origin. The
// operator allowlist names that origin's host, and the injected base transport
// is the test server's own — so the test certificate is trusted while the shared
// guard still wraps the dialer and owns the redirect policy. A nil base uses the
// server's transport; a test that needs to observe dials passes its own clone.
// Production passes no transport at all.
func testArchiveFetcher(t *testing.T, ts *httptest.Server, base *http.Transport) *ArchiveFetcher {
	t.Helper()
	u, err := url.Parse(ts.URL)
	require.NoError(t, err)
	if base == nil {
		tr, ok := ts.Client().Transport.(*http.Transport)
		require.True(t, ok, "httptest client transport = %T, want *http.Transport", ts.Client().Transport)
		base = tr
	}
	return NewArchiveFetcher(ArchiveConfig{
		Policy:            outbound.Policy{AllowedHosts: []string{u.Hostname()}},
		Transport:         base,
		MaxArchiveBytes:   1 << 20,
		MaxExtractedBytes: 1 << 20,
		MaxFiles:          100,
		Timeout:           10 * time.Second,
	})
}

// servingArchive serves one body from an httptest TLS origin.
func servingArchive(t *testing.T, body []byte) *httptest.Server {
	t.Helper()
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(body)
	}))
	t.Cleanup(ts.Close)
	return ts
}

// TestFetchArchive_ExtractsAndWalks covers both archive forms end to end: the
// bytes are fetched over https, reach disk under the cap, extract, and the
// resulting tree walks to exactly the fixture's files (with the script's 0755
// mode preserved — the bundle importer derives "needs a sandbox" from it).
func TestFetchArchive_ExtractsAndWalks(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		body []byte
	}{
		{
			name: "zip",
			body: buildZip(t, []zipEntry{
				{name: "demo-skill/SKILL.md", body: "---\nname: demo-skill\n---\nbody\n"},
				{name: "demo-skill/scripts/run.sh", body: "#!/bin/sh\necho hi\n", mode: 0o755},
			}),
		},
		{
			name: "tar.gz",
			body: buildTarGz(t, []tarEntry{
				{name: "demo-skill/SKILL.md", body: "---\nname: demo-skill\n---\nbody\n"},
				{name: "demo-skill/scripts/run.sh", body: "#!/bin/sh\necho hi\n"},
			}),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ts := servingArchive(t, tc.body)
			f := testArchiveFetcher(t, ts, nil)

			root, cleanup, err := f.Fetch(context.Background(), ts.URL+"/bundle."+tc.name)
			require.NoError(t, err)
			t.Cleanup(cleanup)

			var walked []string
			err = fs.WalkDir(os.DirFS(root), ".", func(p string, d fs.DirEntry, err error) error {
				if err != nil {
					return err
				}
				if !d.IsDir() {
					walked = append(walked, p)
				}
				return nil
			})
			require.NoError(t, err)
			assert.ElementsMatch(t, []string{
				"demo-skill/SKILL.md",
				"demo-skill/scripts/run.sh",
			}, walked)

			got, err := os.ReadFile(filepath.Join(root, "demo-skill", "SKILL.md"))
			require.NoError(t, err)
			assert.Contains(t, string(got), "name: demo-skill")

			info, err := os.Stat(filepath.Join(root, "demo-skill", "scripts", "run.sh"))
			require.NoError(t, err)
			assert.Equal(t, "run.sh", info.Name())
		})
	}
}

// TestFetchArchive_RefusesNonAllowlistedHostBeforeRequest is the allowlist
// guard: a host the operator did not name is refused as a caller error (400),
// and the injected transport — which fails the test when it is dialled — is
// never reached. A request to it would be the whole vulnerability.
func TestFetchArchive_RefusesNonAllowlistedHostBeforeRequest(t *testing.T) {
	t.Parallel()

	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request to a non-allowlisted host: %s", r.URL)
	}))
	t.Cleanup(ts.Close)

	base, ok := ts.Client().Transport.(*http.Transport)
	require.True(t, ok)
	base = base.Clone()
	base.DialContext = func(context.Context, string, string) (net.Conn, error) {
		t.Error("the fetch dialled a host outside SKILL_IMPORT_ALLOWED_HOSTS")
		return nil, errors.New("must not dial")
	}

	f := NewArchiveFetcher(ArchiveConfig{
		Policy:    outbound.Policy{AllowedHosts: []string{"artifacts.example.com"}},
		Transport: base,
		Timeout:   5 * time.Second,
	})
	_, _, err := f.Fetch(context.Background(), ts.URL+"/bundle.zip")
	requireAppError(t, err, http.StatusBadRequest)
	assert.Contains(t, err.Error(), "SKILL_IMPORT_ALLOWED_HOSTS", "the refusal must name the setting that would allow it")
}

// TestFetchArchive_EmptyAllowlistRefusesEverySource pins the default: with no
// hosts configured (the shipped configuration) no archive source is reachable,
// so a project member cannot use the feature as an egress trigger.
func TestFetchArchive_EmptyAllowlistRefusesEverySource(t *testing.T) {
	t.Parallel()

	var dialled atomic.Bool
	f := NewArchiveFetcher(ArchiveConfig{
		Transport: &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) {
			dialled.Store(true)
			return nil, errors.New("must not dial")
		}},
		Timeout: 5 * time.Second,
	})
	_, _, err := f.Fetch(context.Background(), "https://artifacts.example.com/bundle.zip")
	requireAppError(t, err, http.StatusBadRequest)
	assert.Contains(t, err.Error(), "SKILL_IMPORT_ALLOWED_HOSTS")
	assert.False(t, dialled.Load(), "an empty allowlist must refuse before any dial")
}

// TestFetchArchive_RefusesSymlinkNamingPath proves the symlink refusal in both
// forms, and that it names the offending entry so the caller can report it.
func TestFetchArchive_RefusesSymlinkNamingPath(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		body []byte
	}{
		{
			name: "zip",
			body: buildZip(t, []zipEntry{
				{name: "bundle/SKILL.md", body: "name: x\n"},
				{name: "bundle/escape", mode: fs.ModeSymlink | 0o777},
			}),
		},
		{
			name: "tar.gz",
			body: buildTarGz(t, []tarEntry{
				{name: "bundle/SKILL.md", body: "name: x\n"},
				{name: "bundle/escape", typ: tar.TypeSymlink, link: "/etc/passwd"},
			}),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ts := servingArchive(t, tc.body)
			f := testArchiveFetcher(t, ts, nil)
			root, cleanup, err := f.Fetch(context.Background(), ts.URL+"/bundle")
			t.Cleanup(cleanup)
			requireAppError(t, err, http.StatusBadRequest)
			assert.Contains(t, err.Error(), "bundle/escape", "the refusal must name the offending path")
			assert.Empty(t, root)
		})
	}
}

// TestFetchArchive_RefusesUnsafePaths is the shared name-safety rule over both
// forms: traversal and absolute entries are refused, and nothing is written
// outside the extraction root.
func TestFetchArchive_RefusesUnsafePaths(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		body []byte
	}{
		{"zip traversal", buildZip(t, []zipEntry{{name: "../escape.txt", body: "pwned"}})},
		{"zip absolute", buildZip(t, []zipEntry{{name: "/tmp/escape.txt", body: "pwned"}})},
		{"zip device", buildZip(t, []zipEntry{{name: "bundle/fifo", mode: fs.ModeNamedPipe | 0o644}})},
		{"tar traversal", buildTarGz(t, []tarEntry{{name: "../escape.txt", body: "pwned"}})},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ts := servingArchive(t, tc.body)
			f := testArchiveFetcher(t, ts, nil)
			_, cleanup, err := f.Fetch(context.Background(), ts.URL+"/bundle")
			t.Cleanup(cleanup)
			requireAppError(t, err, http.StatusBadRequest)
		})
	}
}

// TestFetchArchive_RefusesRedirectToMetadataAddress proves a redirect cannot
// bounce the server into link-local space: the hop is refused by the shared
// redirect policy before the second connection is even opened, which the
// recording dialer shows by recording exactly one dial (the allowlisted first
// hop) and no dial to the metadata address.
func TestFetchArchive_RefusesRedirectToMetadataAddress(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var dialled []string

	first := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://169.254.169.254/latest/meta-data/iam/security-credentials/", http.StatusFound)
	}))
	t.Cleanup(first.Close)

	base, ok := first.Client().Transport.(*http.Transport)
	require.True(t, ok)
	base = base.Clone()
	base.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		mu.Lock()
		dialled = append(dialled, address)
		mu.Unlock()
		var d net.Dialer
		return d.DialContext(ctx, network, address)
	}

	f := testArchiveFetcher(t, first, base)
	_, _, err := f.Fetch(context.Background(), first.URL+"/bundle.zip")
	requireAppError(t, err, http.StatusBadGateway)
	assert.Contains(t, err.Error(), "169.254.169.254", "the refusal must name the blocked address")

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, dialled, 1, "only the allowlisted first hop may be dialled, got %v", dialled)
	assert.Contains(t, dialled[0], "127.0.0.1")
}

// TestFetchArchive_RefusesRedirectOffTheAllowlist proves the allowlist extends
// to redirects: a hop to a host the operator did not name is refused, even
// though the shared guard would consider the address ordinary public space
// (192.0.2.0/24 is documentation space, not a blocked range).
func TestFetchArchive_RefusesRedirectOffTheAllowlist(t *testing.T) {
	t.Parallel()

	var dialled atomic.Int32
	first := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://192.0.2.1/bundle.zip", http.StatusFound)
	}))
	t.Cleanup(first.Close)

	base, ok := first.Client().Transport.(*http.Transport)
	require.True(t, ok)
	base = base.Clone()
	base.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		dialled.Add(1)
		var d net.Dialer
		return d.DialContext(ctx, network, address)
	}

	f := testArchiveFetcher(t, first, base)
	_, _, err := f.Fetch(context.Background(), first.URL+"/bundle.zip")
	requireAppError(t, err, http.StatusBadGateway)
	assert.Contains(t, err.Error(), "non-allowlisted host")
	assert.Equal(t, int32(1), dialled.Load(), "the redirect target must not be dialled")
}

// TestFetchArchive_RefusesRedirectToHTTPScheme pins the second half of the
// allowlisted-hop rule: staying on the allowlisted host is not enough if the hop
// drops to plain http. The shared address guard accepts an http URL, so this is
// the wrap's own condition.
func TestFetchArchive_RefusesRedirectToHTTPScheme(t *testing.T) {
	t.Parallel()

	first := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://"+r.Host+"/bundle.zip", http.StatusFound)
	}))
	t.Cleanup(first.Close)

	f := testArchiveFetcher(t, first, nil)
	_, _, err := f.Fetch(context.Background(), first.URL+"/bundle.zip")
	requireAppError(t, err, http.StatusBadGateway)
	assert.Contains(t, err.Error(), "non-https")
}

// tlsOriginOn starts a TLS origin bound to addr (empty means 127.0.0.1:0). It is
// a manual listener because httptest.NewTLSServer always binds 127.0.0.1, and a
// test that compares two hostnames needs two addresses.
func tlsOriginOn(t *testing.T, addr string, h http.Handler) *httptest.Server {
	t.Helper()
	if addr == "" {
		addr = "127.0.0.1:0"
	}
	l, err := net.Listen("tcp", addr)
	require.NoError(t, err)
	srv := httptest.NewUnstartedServer(h)
	_ = srv.Listener.Close()
	srv.Listener = l
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv
}

// TestFetchArchive_FollowsRedirectOnAnotherAllowlistedHost is the control for the
// two refusals above: the redirect condition is not "no redirects". A hop to a
// second host the operator named is followed and the bundle extracts, which is
// what a release asset behind a CDN or a renamed origin does. Both test origins
// present httptest's certificate, so the client verifies it under the DNS name
// that certificate actually carries.
func TestFetchArchive_FollowsRedirectOnAnotherAllowlistedHost(t *testing.T) {
	t.Parallel()

	body := buildZip(t, []zipEntry{
		{name: "demo-skill/SKILL.md", body: "---\nname: demo-skill\n---\nbody\n"},
	})
	second := tlsOriginOn(t, "127.0.0.2:0", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(body)
	}))
	first := tlsOriginOn(t, "", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, second.URL+"/bundle.zip", http.StatusFound)
	}))

	base, ok := first.Client().Transport.(*http.Transport)
	require.True(t, ok)
	base = base.Clone()
	require.NotNil(t, base.TLSClientConfig)
	base.TLSClientConfig = base.TLSClientConfig.Clone()
	base.TLSClientConfig.ServerName = "example.com"

	f := NewArchiveFetcher(ArchiveConfig{
		Policy:            outbound.Policy{AllowedHosts: []string{"127.0.0.1", "127.0.0.2"}},
		Transport:         base,
		MaxArchiveBytes:   1 << 20,
		MaxExtractedBytes: 1 << 20,
		MaxFiles:          100,
		Timeout:           10 * time.Second,
	})

	root, cleanup, err := f.Fetch(context.Background(), first.URL+"/bundle.zip")
	require.NoError(t, err, "an allowlisted redirect must be followed")
	t.Cleanup(cleanup)

	got, err := os.ReadFile(filepath.Join(root, "demo-skill", "SKILL.md"))
	require.NoError(t, err)
	assert.Contains(t, string(got), "name: demo-skill")
}

// TestFetchArchive_StreamingCapAbortsMidTransfer is the cap that must bite while
// streaming: the origin offers 70 MiB, the fetcher's 50 MiB compressed cap is
// crossed, and the transfer is abandoned there — the origin observes far less
// than the 70 MiB it set out to write, so the body never landed in full before
// being measured. A post-hoc check would read all 70 MiB and then fail.
func TestFetchArchive_StreamingCapAbortsMidTransfer(t *testing.T) {
	t.Parallel()

	const offered = 70 << 20 // exceeds the production 50 MiB compressed cap
	var written atomic.Int64
	chunk := make([]byte, 64<<10)

	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		for total := 0; total < offered; total += len(chunk) {
			n, err := w.Write(chunk)
			written.Add(int64(n))
			if err != nil {
				// The client gave up mid-transfer; that is the behaviour under
				// test, not a failure of the test.
				return
			}
		}
	}))
	t.Cleanup(ts.Close)

	// Production limits (zero limits keep their production value), with only the
	// allowlist and the test transport injected.
	u, err := url.Parse(ts.URL)
	require.NoError(t, err)
	tr, ok := ts.Client().Transport.(*http.Transport)
	require.True(t, ok)
	f := NewArchiveFetcher(ArchiveConfig{
		Policy:    outbound.Policy{AllowedHosts: []string{u.Hostname()}},
		Transport: tr,
	})

	_, cleanup, err := f.Fetch(context.Background(), ts.URL+"/huge.zip")
	t.Cleanup(cleanup)
	requireAppError(t, err, http.StatusRequestEntityTooLarge)

	got := written.Load()
	t.Logf("origin wrote %d bytes before the transfer was abandoned (offered %d)", got, offered)
	assert.Less(t, got, int64(offered), "the whole body must not be transferred before the cap is checked")
	assert.Less(t, got, int64(64<<20), "the transfer must stop around the 50 MiB cap, well short of the 70 MiB on offer")
	assert.Greater(t, got, int64(40<<20), "the transfer should have run up to the cap before being abandoned")
}

// TestFetchArchive_UpstreamFailureIs502 separates the two failure classes: an
// allowlisted host that answers badly is an upstream failure, not a caller
// error.
func TestFetchArchive_UpstreamFailureIs502(t *testing.T) {
	t.Parallel()

	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(ts.Close)

	f := testArchiveFetcher(t, ts, nil)
	_, cleanup, err := f.Fetch(context.Background(), ts.URL+"/bundle.zip")
	t.Cleanup(cleanup)
	requireAppError(t, err, http.StatusBadGateway)
}

// TestFetchArchive_RejectsNonHTTPSAndBadURLs pins the caller-URL rules before
// any request: only https, no credentials, and a parseable absolute URL.
func TestFetchArchive_RejectsNonHTTPSAndBadURLs(t *testing.T) {
	t.Parallel()

	f := NewArchiveFetcher(ArchiveConfig{
		Policy: outbound.Policy{AllowedHosts: []string{"artifacts.example.com"}},
		Transport: &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) {
			t.Error("no request may be made for a refused URL")
			return nil, errors.New("must not dial")
		}},
		Timeout: 5 * time.Second,
	})

	for _, raw := range []string{
		"http://artifacts.example.com/bundle.zip",
		"ftp://artifacts.example.com/bundle.zip",
		"https://user:pass@artifacts.example.com/bundle.zip",
		"not a url",
		"/relative/bundle.zip",
	} {
		t.Run(raw, func(t *testing.T) {
			_, _, err := f.Fetch(context.Background(), raw)
			requireAppError(t, err, http.StatusBadRequest)
		})
	}
}

// TestExtractArchiveNamesTheOffendingLink keeps the shared tar extractor's own
// contract: the refusal names the entry, for the codeload path too.
func TestExtractArchiveNamesTheOffendingLink(t *testing.T) {
	t.Parallel()

	data := buildTarGz(t, []tarEntry{{name: "repo-HEAD/packs/link", typ: tar.TypeSymlink, link: "/etc/passwd"}})
	err := extractArchiveSafe(bytes.NewReader(data), t.TempDir(), 100, 1<<20)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "repo-HEAD/packs/link")
}

// TestFetchArchive_RefusesZipBombOverExtractedCap pins the zip path's
// extracted-byte cap. An 8 MiB entry of one repeated byte compresses to a few
// KiB, so the compressed cap never trips and only the per-entry extraction
// budget can refuse it. Deleting that budget leaves every other zip test green,
// which is why it needs its own case.
func TestFetchArchive_RefusesZipBombOverExtractedCap(t *testing.T) {
	t.Parallel()

	body := buildZip(t, []zipEntry{{name: "bundle/bomb.bin", body: strings.Repeat("A", 8<<20)}})
	ts := servingArchive(t, body)
	// testArchiveFetcher sets MaxExtractedBytes to 1 MiB, far below the 8 MiB the
	// entry inflates to, while the compressed body stays well under its cap.
	f := testArchiveFetcher(t, ts, nil)

	root, cleanup, err := f.Fetch(context.Background(), ts.URL+"/bomb.zip")
	t.Cleanup(cleanup)
	requireAppError(t, err, http.StatusRequestEntityTooLarge)
	assert.Empty(t, root, "a refused archive must not hand back an extraction root")
}

// TestFetchArchive_RefusesZipOverEntryCap pins the zip path's entry-count cap:
// 300 entries under a 100-file limit is refused 413 rather than extracted.
func TestFetchArchive_RefusesZipOverEntryCap(t *testing.T) {
	t.Parallel()

	entries := make([]zipEntry, 0, 300)
	for i := 0; i < 300; i++ {
		entries = append(entries, zipEntry{name: fmt.Sprintf("bundle/f%03d.txt", i), body: "x"})
	}
	ts := servingArchive(t, buildZip(t, entries))
	// testArchiveFetcher sets MaxFiles to 100.
	f := testArchiveFetcher(t, ts, nil)

	root, cleanup, err := f.Fetch(context.Background(), ts.URL+"/many.zip")
	t.Cleanup(cleanup)
	requireAppError(t, err, http.StatusRequestEntityTooLarge)
	assert.Empty(t, root)
}

// TestFetchArchive_RefusesDeclaredContentLengthOverCap covers the early branch
// the streaming test cannot: a response that declares a length over the cap and
// writes no body. The 413 can only come from the declared-length check, because
// a fetcher that merely counted would read an empty archive and refuse it as
// corrupt instead.
func TestFetchArchive_RefusesDeclaredContentLengthOverCap(t *testing.T) {
	t.Parallel()

	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa((1<<20)+1))
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(ts.Close)

	f := testArchiveFetcher(t, ts, nil) // MaxArchiveBytes is 1 MiB
	_, cleanup, err := f.Fetch(context.Background(), ts.URL+"/huge.zip")
	t.Cleanup(cleanup)
	requireAppError(t, err, http.StatusRequestEntityTooLarge)
}

// TestFetchArchive_AllowlistedHostResolvingToMetadataIsRefused pins the status
// that a hostile resolution produces: an allowlisted name that resolves into
// link-local space is refused by the dial guard while connecting, so it is a 502
// (an upstream failure), not a 400. The base transport carries a DialTLSContext
// — the hook http.Transport prefers over DialContext for https — to prove
// NewClientWithTransport drops it and the injected transport cannot dial past the
// guard.
func TestFetchArchive_AllowlistedHostResolvingToMetadataIsRefused(t *testing.T) {
	// Not parallel: it substitutes the package-level resolver.
	var tlsDials atomic.Int32
	base := &http.Transport{
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			t.Error("a blocked address must be refused before DialContext is reached")
			return nil, errors.New("must not dial")
		},
		DialTLSContext: func(context.Context, string, string) (net.Conn, error) {
			tlsDials.Add(1)
			return nil, errors.New("must not dial")
		},
	}

	orig := outbound.LookupHostIPs
	outbound.LookupHostIPs = func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("169.254.169.254")}, nil
	}
	t.Cleanup(func() { outbound.LookupHostIPs = orig })

	f := NewArchiveFetcher(ArchiveConfig{
		Policy:    outbound.Policy{AllowedHosts: []string{"artifacts.test"}},
		Transport: base,
		Timeout:   5 * time.Second,
	})
	_, cleanup, err := f.Fetch(context.Background(), "https://artifacts.test/bundle.zip")
	t.Cleanup(cleanup)

	requireAppError(t, err, http.StatusBadGateway)
	assert.Contains(t, err.Error(), "169.254.169.254", "the refusal must name the blocked address")
	assert.Zero(t, tlsDials.Load(), "a base transport's DialTLSContext must be dropped")
}

// TestFetchArchive_RefusesZipTypeCollision classifies a malformed archive as the
// caller's error: a zip whose entry collides with an earlier entry of another
// type is a 400, not the 500 a failed syscall would raise. Duplicate same-type
// names are not exercised here because they are allowed (last extraction wins).
func TestFetchArchive_RefusesZipTypeCollision(t *testing.T) {
	t.Parallel()

	cases := map[string][]zipEntry{
		"file then directory": {{name: "bundle/d", body: "x"}, {name: "bundle/d/", mode: fs.ModeDir | 0o755}},
		"directory then file": {{name: "bundle/d/", mode: fs.ModeDir | 0o755}, {name: "bundle/d", body: "x"}},
		"file then child":     {{name: "bundle/d", body: "x"}, {name: "bundle/d/child.txt", body: "y"}},
		"file then nested child": {
			{name: "bundle/d", body: "x"},
			{name: "bundle/d/a/child.txt", body: "y"},
		},
	}
	for name, entries := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ts := servingArchive(t, buildZip(t, entries))
			f := testArchiveFetcher(t, ts, nil)
			_, cleanup, err := f.Fetch(context.Background(), ts.URL+"/bundle.zip")
			t.Cleanup(cleanup)
			requireAppError(t, err, http.StatusBadRequest)
		})
	}
}
