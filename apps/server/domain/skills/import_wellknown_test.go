package skills

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/internal/outbound"
)

// indexStub is a TLS origin that records every path it is asked for. A test that
// asserts a refusal cost no request, or that the legacy *.skills* path was never
// probed, reads paths.
type indexStub struct {
	server *httptest.Server
	mu     sync.Mutex
	paths  []string
	auth   []string
}

// newIndexStub starts a TLS origin on addr (empty means 127.0.0.1). The address
// is a parameter so a test can stand a second origin on another hostname and
// prove a refused hop sent nothing to it: an allowlist entry names a hostname,
// so two servers on one hostname would not distinguish the origins.
func newIndexStub(t *testing.T, addr string, handler http.HandlerFunc) *indexStub {
	t.Helper()
	if addr == "" {
		addr = "127.0.0.1:0"
	}
	l, err := net.Listen("tcp", addr)
	require.NoError(t, err)

	stub := &indexStub{}
	stub.server = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		stub.mu.Lock()
		stub.paths = append(stub.paths, r.URL.RequestURI())
		stub.auth = append(stub.auth, r.Header.Get("Authorization"))
		stub.mu.Unlock()
		handler(w, r)
	}))
	_ = stub.server.Listener.Close()
	stub.server.Listener = l
	stub.server.StartTLS()
	t.Cleanup(stub.server.Close)
	return stub
}

func (s *indexStub) seen() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.paths...)
}

func (s *indexStub) callCount() int { return len(s.seen()) }

func (s *indexStub) indexURL() string { return s.server.URL + wellKnownIndexPath }

// policyFor allows exactly this origin's hostname, which is the shape
// SKILL_IMPORT_ALLOWED_HOSTS produces.
func policyFor(t *testing.T, stub *indexStub) outbound.Policy {
	t.Helper()
	u, err := url.Parse(stub.server.URL)
	require.NoError(t, err)
	return outbound.Policy{AllowedHosts: []string{u.Hostname()}}
}

// resolverForIndex binds a resolver to a stub's TLS certificate through the
// index hop's transport seam. The shared guard still wraps the dialer and owns
// the redirect policy; SourceResolverConfig.HTTPClient (the GitHub hop) is
// deliberately left nil here.
func resolverForIndex(t *testing.T, stub *indexStub, policy outbound.Policy) *SourceResolver {
	t.Helper()
	tr, ok := stub.server.Client().Transport.(*http.Transport)
	require.True(t, ok, "httptest transport = %T, want *http.Transport", stub.server.Client().Transport)
	return NewSourceResolver(SourceResolverConfig{Policy: policy, IndexTransport: tr})
}

func digestOf(body string) string {
	sum := sha256.Sum256([]byte(body))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// indexJSON renders a 0.2.0 index from entries, with the real $schema.
func indexJSON(t *testing.T, entries ...map[string]any) string {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"$schema": wellKnownIndexSchema,
		"skills":  entries,
	})
	require.NoError(t, err)
	return string(body)
}

func entry(name, kind, url, digest string) map[string]any {
	return map[string]any{"name": name, "description": name + " skill", "type": kind, "url": url, "digest": digest}
}

// TestResolveWellKnown_SelectsTheNamedEntry is the core case: an index with two
// entries, and the source's fragment decides which one is returned, with that
// entry's advertised URL and digest.
func TestResolveWellKnown_SelectsTheNamedEntry(t *testing.T) {
	t.Parallel()

	pdfBody := "# pdf\n"
	body := indexJSON(t,
		entry("pdf", string(WellKnownSkillMD), "/artifacts/pdf/SKILL.md", digestOf(pdfBody)),
		entry("xlsx", string(WellKnownArchive), "/artifacts/xlsx.tar.gz", digestOf("xlsx-bytes")),
	)
	stub := newIndexStub(t, "", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, wellKnownIndexPath, r.URL.Path)
		assert.Equal(t, "application/json", r.Header.Get("Accept"))
		writeJSON(t, w, body)
	})
	resolver := resolverForIndex(t, stub, policyFor(t, stub))

	for _, tc := range []struct {
		id       string
		wantKind WellKnownArtifactKind
		wantPath string
		wantSum  string
	}{
		{"pdf", WellKnownSkillMD, "/artifacts/pdf/SKILL.md", digestOf(pdfBody)},
		{"xlsx", WellKnownArchive, "/artifacts/xlsx.tar.gz", digestOf("xlsx-bytes")},
	} {
		t.Run(tc.id, func(t *testing.T) {
			src, err := resolver.Parse(stub.indexURL() + "#" + tc.id)
			require.NoError(t, err)
			require.Equal(t, FormWellKnown, src.Form)

			artifact, err := resolver.ResolveWellKnown(context.Background(), src)
			require.NoError(t, err)

			assert.Equal(t, tc.id, artifact.Name)
			assert.Equal(t, tc.wantKind, artifact.Kind)
			assert.Equal(t, stub.server.URL+tc.wantPath, artifact.URL)
			assert.Equal(t, tc.wantSum, artifact.Digest)
			assert.Equal(t, tc.id+" skill", artifact.Description)
			assert.Equal(t, src, artifact.Source)
			assert.Equal(t, "well-known:"+src.IndexURL+"#"+tc.id, artifact.Source.Identity())
		})
	}

	assert.Equal(t, 2, stub.callCount(), "one index read per resolution, and nothing else")
	for _, auth := range stub.auth {
		assert.Empty(t, auth, "the index hop must never carry a credential")
	}
}

// TestResolveWellKnown_RelativeURLResolvesAgainstTheIndexHost pins the reference
// implementation's "/artifact" shape: a relative location stays on the index
// host, which is why it needs no host of its own to be acceptable.
func TestResolveWellKnown_RelativeURLResolvesAgainstTheIndexHost(t *testing.T) {
	t.Parallel()

	stub := newIndexStub(t, "", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(t, w, indexJSON(t,
			entry("pdf", string(WellKnownSkillMD), "/artifact", digestOf("x"))))
	})
	resolver := resolverForIndex(t, stub, policyFor(t, stub))
	src, err := resolver.Parse(stub.indexURL() + "#pdf")
	require.NoError(t, err)

	artifact, err := resolver.ResolveWellKnown(context.Background(), src)
	require.NoError(t, err)
	assert.Equal(t, stub.server.URL+"/artifact", artifact.URL)
}

// TestResolveWellKnown_RelativeURLResolvesAgainstTheIndexDirectory pins the exact
// shape our own publisher emits (agent-skills index PR #1695): an entry url with
// no leading slash, served next to the index under /.well-known/agent-skills/.
// Resolution is base-*directory* relative, so "memory-agents/SKILL.md" means
// /.well-known/agent-skills/memory-agents/SKILL.md.
//
// This is a separate case from the "/artifact" one on purpose: that spelling
// starts at the host root, so it also passes if the implementation is changed to
// resolve against the host root (a path.Join bug), which would silently serve
// the wrong path for every index we publish. Mutating resolveIndexEntryURL to
// resolve against the host root makes this test fail and leaves the other green.
func TestResolveWellKnown_RelativeURLResolvesAgainstTheIndexDirectory(t *testing.T) {
	t.Parallel()

	stub := newIndexStub(t, "", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(t, w, indexJSON(t,
			entry("memory-agents", string(WellKnownSkillMD), "memory-agents/SKILL.md", digestOf("x"))))
	})
	resolver := resolverForIndex(t, stub, policyFor(t, stub))
	src, err := resolver.Parse(stub.indexURL() + "#memory-agents")
	require.NoError(t, err)

	artifact, err := resolver.ResolveWellKnown(context.Background(), src)
	require.NoError(t, err)
	assert.Equal(t,
		stub.server.URL+"/.well-known/agent-skills/memory-agents/SKILL.md",
		artifact.URL,
		"a bare relative url resolves against the index's own directory, not the host root")
}

// TestResolveWellKnown_OneBadEntryDoesNotKillTheIndex pins the partial-index
// rule: an index with one unusable entry stays usable for the rest, and asking
// for the bad entry answers its own defect (422) rather than a 404 that claims
// the id was never listed.
func TestResolveWellKnown_OneBadEntryDoesNotKillTheIndex(t *testing.T) {
	t.Parallel()

	goodBody := "# pdf\n"
	body := indexJSON(t,
		entry("pdf", string(WellKnownSkillMD), "/artifacts/pdf/SKILL.md", digestOf(goodBody)),
		entry("typo", string(WellKnownSkillMD), "/artifacts/typo/SKILL.md", "sha256:NOT-A-DIGEST"),
		entry("future", "future-kind", "/artifacts/future/SKILL.md", digestOf("future")),
	)
	stub := newIndexStub(t, "", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(t, w, body)
	})
	resolver := resolverForIndex(t, stub, policyFor(t, stub))

	t.Run("the good entry still installs", func(t *testing.T) {
		src, err := resolver.Parse(stub.indexURL() + "#pdf")
		require.NoError(t, err)

		artifact, err := resolver.ResolveWellKnown(context.Background(), src)
		require.NoError(t, err, "one unusable entry must not make the whole index unreadable")
		assert.Equal(t, "pdf", artifact.Name)
		assert.Equal(t, stub.server.URL+"/artifacts/pdf/SKILL.md", artifact.URL)
	})

	t.Run("the bad entry names its own defect", func(t *testing.T) {
		src, err := resolver.Parse(stub.indexURL() + "#typo")
		require.NoError(t, err)

		_, err = resolver.ResolveWellKnown(context.Background(), src)
		appErr := requireAppError(t, err, http.StatusUnprocessableEntity)
		assert.Equal(t, CodeSourceEntryInvalid, appErr.Code)
		assert.Contains(t, appErr.Message, `"typo"`, "the refusal must name the id the caller asked for")
		assert.Contains(t, appErr.Message, "malformed digest", "the refusal must name the entry's defect")
	})

	t.Run("an unknown type names both accepted values", func(t *testing.T) {
		src, err := resolver.Parse(stub.indexURL() + "#future")
		require.NoError(t, err)

		_, err = resolver.ResolveWellKnown(context.Background(), src)
		appErr := requireAppError(t, err, http.StatusUnprocessableEntity)
		assert.Equal(t, CodeSourceEntryInvalid, appErr.Code)
		assert.Contains(t, appErr.Message, `"future"`)
		assert.Contains(t, appErr.Message, string(WellKnownSkillMD))
		assert.Contains(t, appErr.Message, string(WellKnownArchive))
	})

	t.Run("an unknown id is still a 404 that counts the skipped entries", func(t *testing.T) {
		src, err := resolver.Parse(stub.indexURL() + "#docx")
		require.NoError(t, err)

		_, err = resolver.ResolveWellKnown(context.Background(), src)
		appErr := requireAppError(t, err, http.StatusNotFound)
		assert.Contains(t, appErr.Message, "pdf", "the ids it can serve are named")
		assert.NotContains(t, appErr.Message, "typo", "an unusable entry is not advertised as selectable")
		assert.Contains(t, appErr.Message, "2 entries were skipped as unreadable")
	})
}

// TestResolveWellKnown_NoUsableEntryIsUpstream proves the boundary of the skip
// rule: when every entry is unusable there is nothing to select, so the index
// itself is the failure — a 502, naming the entries and their defects — while an
// index that merely lists nothing keeps its 404.
func TestResolveWellKnown_NoUsableEntryIsUpstream(t *testing.T) {
	t.Parallel()

	stub := newIndexStub(t, "", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(t, w, indexJSON(t,
			entry("pdf", string(WellKnownSkillMD), "/a", "sha256:ABC"),
			entry("xlsx", "future-kind", "/b", digestOf("b"))))
	})
	resolver := resolverForIndex(t, stub, policyFor(t, stub))
	src, err := resolver.Parse(stub.indexURL() + "#pdf")
	require.NoError(t, err)

	_, err = resolver.ResolveWellKnown(context.Background(), src)
	appErr := requireAppError(t, err, http.StatusBadGateway)
	assert.Equal(t, CodeSourceUpstream, appErr.Code)
	assert.Contains(t, appErr.Message, "none of them is a 0.2.0 entry")
	assert.Contains(t, appErr.Message, "malformed digest")
	assert.Contains(t, appErr.Message, `has type "future-kind"`)
}

// TestResolveWellKnown_UnknownIDNamesTheIndexIDs proves a missing id is a 404
// that names what the index does carry, and that a large index does not turn the
// message into the index.
func TestResolveWellKnown_UnknownIDNamesTheIndexIDs(t *testing.T) {
	t.Parallel()

	t.Run("two entries", func(t *testing.T) {
		t.Parallel()
		stub := newIndexStub(t, "", func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(t, w, indexJSON(t,
				entry("pdf", string(WellKnownSkillMD), "/a", digestOf("a")),
				entry("xlsx", string(WellKnownArchive), "/b", digestOf("b"))))
		})
		resolver := resolverForIndex(t, stub, policyFor(t, stub))
		src, err := resolver.Parse(stub.indexURL() + "#docx")
		require.NoError(t, err)

		_, err = resolver.ResolveWellKnown(context.Background(), src)
		appErr := requireAppError(t, err, http.StatusNotFound)
		assert.Equal(t, CodeSourceNotFound, appErr.Code)
		assert.Contains(t, appErr.Message, `no entry "docx"`)
		assert.Contains(t, appErr.Message, "pdf")
		assert.Contains(t, appErr.Message, "xlsx")
	})

	t.Run("many entries are truncated", func(t *testing.T) {
		t.Parallel()
		entries := make([]map[string]any, 0, 25)
		for i := 0; i < 25; i++ {
			name := fmt.Sprintf("s%02d", i)
			entries = append(entries, entry(name, string(WellKnownSkillMD), "/a", digestOf(name)))
		}
		stub := newIndexStub(t, "", func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(t, w, indexJSON(t, entries...))
		})
		resolver := resolverForIndex(t, stub, policyFor(t, stub))
		src, err := resolver.Parse(stub.indexURL() + "#missing")
		require.NoError(t, err)

		_, err = resolver.ResolveWellKnown(context.Background(), src)
		appErr := requireAppError(t, err, http.StatusNotFound)
		assert.Contains(t, appErr.Message, "and 5 more (25 in total)")
		assert.Contains(t, appErr.Message, "s00")
		assert.NotContains(t, appErr.Message, "s20", "only the first 20 ids are named")
	})

	t.Run("empty index", func(t *testing.T) {
		t.Parallel()
		stub := newIndexStub(t, "", func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(t, w, `{"skills":[]}`)
		})
		resolver := resolverForIndex(t, stub, policyFor(t, stub))
		src, err := resolver.Parse(stub.indexURL() + "#pdf")
		require.NoError(t, err)

		_, err = resolver.ResolveWellKnown(context.Background(), src)
		appErr := requireAppError(t, err, http.StatusNotFound)
		assert.Contains(t, appErr.Message, "it lists no entries")
	})
}

// TestResolveWellKnown_EntryOnAnotherHostIsRefused covers host class 3: the
// location is the index's choice, so an off-allowlist host is a 422 naming the
// host and nothing is fetched from it. The second origin is a counting server on
// its own hostname (an allowlist entry names a hostname, so two servers on
// 127.0.0.1 would not distinguish them).
func TestResolveWellKnown_EntryOnAnotherHostIsRefused(t *testing.T) {
	t.Parallel()

	other := newIndexStub(t, "127.0.0.2:0", func(w http.ResponseWriter, _ *http.Request) {
		t.Error("an entry on a host outside the allowlist must never be fetched")
		w.WriteHeader(http.StatusOK)
	})
	index := newIndexStub(t, "", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(t, w, indexJSON(t,
			entry("pdf", string(WellKnownArchive), other.server.URL+"/pdf.zip", digestOf("zip"))))
	})
	// The policy allows the index host only, so the entry's host is outside it.
	resolver := resolverForIndex(t, index, policyFor(t, index))
	src, err := resolver.Parse(index.indexURL() + "#pdf")
	require.NoError(t, err)

	_, err = resolver.ResolveWellKnown(context.Background(), src)
	appErr := requireAppError(t, err, http.StatusUnprocessableEntity)
	assert.Equal(t, CodeSourceHostNotAllowed, appErr.Code)
	assert.Contains(t, appErr.Message, "127.0.0.2", "the refusal must name the host")
	assert.Equal(t, 0, other.callCount(), "nothing may be fetched from a refused host")
	assert.Equal(t, 1, index.callCount(), "only the index read is allowed")
}

// TestResolveWellKnown_RedirectToMetadataIsRefused proves the guard owns the
// redirect, and that the GitHub hop's injected client cannot be used to bypass
// it: the permissive client is never dialled.
func TestResolveWellKnown_RedirectToMetadataIsRefused(t *testing.T) {
	t.Parallel()

	stub := newIndexStub(t, "", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://169.254.169.254/latest/meta-data/", http.StatusFound)
	})
	resolver := resolverForIndex(t, stub, policyFor(t, stub))
	src, err := resolver.Parse(stub.indexURL() + "#pdf")
	require.NoError(t, err)

	_, err = resolver.ResolveWellKnown(context.Background(), src)
	appErr := requireAppError(t, err, http.StatusBadGateway)
	assert.Equal(t, CodeSourceUpstream, appErr.Code)
	assert.Contains(t, appErr.Message, "169.254.169.254", "the refusal must name the refused address")
	assert.Equal(t, 1, stub.callCount(), "the redirect target is refused before its body is read")
}

// transportVerifyingAs is a clone of the stub's transport that verifies the
// certificate as "example.com" — the DNS name httptest's test certificate
// carries alongside 127.0.0.1. It trusts no additional authority and skips no
// verification: it is the same certificate, checked against a name it actually
// names, which is what lets a second origin on another loopback address present
// a distinct hostname to the allowlist check.
func transportVerifyingAs(t *testing.T, stub *indexStub) *http.Transport {
	t.Helper()
	tr, ok := stub.server.Client().Transport.(*http.Transport)
	require.True(t, ok, "httptest transport = %T, want *http.Transport", stub.server.Client().Transport)
	clone := tr.Clone()
	require.NotNil(t, clone.TLSClientConfig)
	clone.TLSClientConfig = clone.TLSClientConfig.Clone()
	clone.TLSClientConfig.ServerName = "example.com"
	return clone
}

// TestResolveWellKnown_RedirectToAnotherAllowlistedHostIsAllowed is the control
// for the two refusals below: the redirect wrap is not "no redirects". A hop to
// a host the operator did name is followed, and the entry it serves resolves —
// which is what a real index behind a CDN or a renamed origin does.
func TestResolveWellKnown_RedirectToAnotherAllowlistedHostIsAllowed(t *testing.T) {
	t.Parallel()

	body := indexJSON(t, entry("pdf", string(WellKnownSkillMD), "/artifacts/pdf/SKILL.md", digestOf("pdf")))
	second := newIndexStub(t, "127.0.0.2:0", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(t, w, body)
	})
	first := newIndexStub(t, "", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, second.indexURL(), http.StatusFound)
	})
	// Both hostnames are allowlisted, which is the only reason the hop is legal.
	policy := outbound.Policy{AllowedHosts: []string{"127.0.0.1", "127.0.0.2"}}
	resolver := NewSourceResolver(SourceResolverConfig{
		Policy:         policy,
		IndexTransport: transportVerifyingAs(t, first),
	})
	src, err := resolver.Parse(first.indexURL() + "#pdf")
	require.NoError(t, err)

	artifact, err := resolver.ResolveWellKnown(context.Background(), src)
	require.NoError(t, err)
	// The entry's relative url resolves against the index URL the caller named,
	// not against wherever a redirect landed: that is the source's own identity.
	assert.Equal(t, first.server.URL+"/artifacts/pdf/SKILL.md", artifact.URL)
	assert.Equal(t, 1, first.callCount())
	assert.Equal(t, 1, second.callCount(), "an allowlisted redirect must be followed")
}

// TestResolveWellKnown_RedirectOffTheAllowlistIsRefused is the class-3 rule on
// the redirect: an allowlisted index may not bounce the importer to a public host
// the operator did not name. The address guard cannot catch this one — the target
// is ordinary public space — so it is the allowlist condition the shared
// allowlisted client adds that refuses it.
func TestResolveWellKnown_RedirectOffTheAllowlistIsRefused(t *testing.T) {
	t.Parallel()

	t.Run("public host is never dialled", func(t *testing.T) {
		t.Parallel()
		var mu sync.Mutex
		var dialled []string

		stub := newIndexStub(t, "", func(w http.ResponseWriter, r *http.Request) {
			// TEST-NET-3: public documentation space, so the shared address guard
			// permits it and only the allowlist can refuse the hop.
			http.Redirect(w, r, "https://203.0.113.9/skill.md", http.StatusFound)
		})
		tr, ok := stub.server.Client().Transport.(*http.Transport)
		require.True(t, ok, "httptest transport = %T, want *http.Transport", stub.server.Client().Transport)
		tr = tr.Clone()
		tr.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
			mu.Lock()
			dialled = append(dialled, address)
			mu.Unlock()
			var d net.Dialer
			return d.DialContext(ctx, network, address)
		}
		resolver := NewSourceResolver(SourceResolverConfig{
			Policy:         policyFor(t, stub),
			IndexTransport: tr,
		})
		src, err := resolver.Parse(stub.indexURL() + "#pdf")
		require.NoError(t, err)

		_, err = resolver.ResolveWellKnown(context.Background(), src)
		appErr := requireAppError(t, err, http.StatusBadGateway)
		assert.Equal(t, CodeSourceUpstream, appErr.Code)
		assert.Contains(t, appErr.Message, "non-allowlisted host")
		assert.Contains(t, appErr.Message, "203.0.113.9", "the refusal must name the host it refused")

		mu.Lock()
		defer mu.Unlock()
		require.Len(t, dialled, 1, "only the allowlisted first hop may be dialled, got %v", dialled)
		assert.Contains(t, dialled[0], "127.0.0.1")
	})

	t.Run("counting origin receives nothing", func(t *testing.T) {
		t.Parallel()
		// AllowPrivate relaxes the address guard for the loopback target, so the
		// allowlist is the *only* thing that can refuse this hop: a counting
		// origin on its own hostname is therefore the proof that it is the
		// allowlist doing the refusing, and that the origin was never fetched.
		other := newIndexStub(t, "127.0.0.2:0", func(w http.ResponseWriter, _ *http.Request) {
			t.Error("an index may not redirect the importer to a host outside the allowlist")
			w.WriteHeader(http.StatusOK)
		})
		index := newIndexStub(t, "", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, other.indexURL(), http.StatusFound)
		})
		resolver := NewSourceResolver(SourceResolverConfig{
			Policy: outbound.Policy{
				AllowedHosts: []string{"127.0.0.1"},
				AllowPrivate: true,
			},
			IndexTransport: transportVerifyingAs(t, index),
		})
		src, err := resolver.Parse(index.indexURL() + "#pdf")
		require.NoError(t, err)

		_, err = resolver.ResolveWellKnown(context.Background(), src)
		appErr := requireAppError(t, err, http.StatusBadGateway)
		assert.Contains(t, appErr.Message, "non-allowlisted host")
		assert.Contains(t, appErr.Message, "127.0.0.2")
		assert.Equal(t, 0, other.callCount(), "the non-allowlisted origin must receive no request")
		assert.Equal(t, 1, index.callCount())
	})
}

// TestResolveWellKnown_RedirectToHTTPSchemeIsRefused pins the other half of the
// class-2/class-3 parity: a hop that stays on the index host but drops to plain
// http is refused, even though the shared address guard accepts an http URL.
func TestResolveWellKnown_RedirectToHTTPSchemeIsRefused(t *testing.T) {
	t.Parallel()

	stub := newIndexStub(t, "", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://"+r.Host+wellKnownIndexPath, http.StatusFound)
	})
	resolver := resolverForIndex(t, stub, policyFor(t, stub))
	src, err := resolver.Parse(stub.indexURL() + "#pdf")
	require.NoError(t, err)

	_, err = resolver.ResolveWellKnown(context.Background(), src)
	appErr := requireAppError(t, err, http.StatusBadGateway)
	assert.Equal(t, CodeSourceUpstream, appErr.Code)
	assert.Contains(t, appErr.Message, "non-https")
	assert.Equal(t, 1, stub.callCount(), "the cleartext hop is refused before a second request")
}

// TestResolveWellKnown_InjectedHTTPClientCannotBypassTheGuard pins the rule that
// SourceResolverConfig.HTTPClient is the GitHub API transport and is not used for
// the index hop: a permissive client injected there records no round trip.
func TestResolveWellKnown_InjectedHTTPClientCannotBypassTheGuard(t *testing.T) {
	t.Parallel()

	var permissiveCalls int
	var mu sync.Mutex
	permissive := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		mu.Lock()
		permissiveCalls++
		mu.Unlock()
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(indexJSON(t, entry("pdf", string(WellKnownSkillMD), "/a", digestOf("a"))))),
		}, nil
	})}

	stub := newIndexStub(t, "", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://169.254.169.254/", http.StatusFound)
	})
	tr, ok := stub.server.Client().Transport.(*http.Transport)
	require.True(t, ok)
	resolver := NewSourceResolver(SourceResolverConfig{
		Policy:         policyFor(t, stub),
		HTTPClient:     permissive,
		IndexTransport: tr,
	})
	src, err := resolver.Parse(stub.indexURL() + "#pdf")
	require.NoError(t, err)

	_, err = resolver.ResolveWellKnown(context.Background(), src)
	appErr := requireAppError(t, err, http.StatusBadGateway)
	assert.Contains(t, appErr.Message, "169.254.169.254")

	mu.Lock()
	defer mu.Unlock()
	assert.Zero(t, permissiveCalls, "the injected GitHub client must not be used for the index hop")
}

// TestResolveWellKnown_CallerErrorsCostNoRequest covers the two refusals that are
// the caller's own source string: a well-known source with no entry named, and an
// empty operator allowlist.
func TestResolveWellKnown_CallerErrorsCostNoRequest(t *testing.T) {
	t.Parallel()

	stub := newIndexStub(t, "", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(t, w, indexJSON(t, entry("pdf", string(WellKnownSkillMD), "/a", digestOf("a"))))
	})

	t.Run("no entry named", func(t *testing.T) {
		t.Parallel()
		resolver := resolverForIndex(t, stub, policyFor(t, stub))
		src, err := resolver.Parse(stub.indexURL())
		require.NoError(t, err)
		require.Empty(t, src.IndexID)

		_, err = resolver.ResolveWellKnown(context.Background(), src)
		appErr := requireAppError(t, err, http.StatusBadRequest)
		assert.Equal(t, CodeSourceInvalid, appErr.Code)
		assert.Contains(t, appErr.Message, "#pdf", "the message must show the accepted spelling")
		assert.Equal(t, 0, stub.callCount())
	})

	t.Run("empty allowlist", func(t *testing.T) {
		t.Parallel()
		// Parse refuses the form outright, which is the path a caller takes.
		resolver := resolverForIndex(t, stub, outbound.Policy{})
		_, err := resolver.Parse(stub.indexURL() + "#pdf")
		appErr := requireAppError(t, err, http.StatusBadRequest)
		assert.Contains(t, appErr.Message, "SKILL_IMPORT_ALLOWED_HOSTS")
		assert.Equal(t, 0, stub.callCount(), "a refused source must make no request")
	})

	t.Run("empty allowlist on a hand-built source", func(t *testing.T) {
		t.Parallel()
		resolver := resolverForIndex(t, stub, outbound.Policy{})
		_, err := resolver.ResolveWellKnown(context.Background(), Source{
			Form: FormWellKnown, IndexURL: stub.indexURL(), IndexID: "pdf",
		})
		appErr := requireAppError(t, err, http.StatusBadRequest)
		assert.Equal(t, CodeSourceInvalid, appErr.Code)
		assert.Equal(t, 0, stub.callCount())
	})

	t.Run("not a well-known source", func(t *testing.T) {
		t.Parallel()
		resolver := resolverForIndex(t, stub, policyFor(t, stub))
		_, err := resolver.ResolveWellKnown(context.Background(),
			Source{Form: FormArchiveURL, ArchiveURL: "https://artifacts.example.com/x.zip"})
		appErr := requireAppError(t, err, http.StatusBadRequest)
		assert.Contains(t, appErr.Message, "only a well-known source")
		assert.Equal(t, 0, stub.callCount())
	})

	t.Run("hand-built source naming a host outside the allowlist", func(t *testing.T) {
		t.Parallel()
		resolver := resolverForIndex(t, stub, policyFor(t, stub))
		_, err := resolver.ResolveWellKnown(context.Background(), Source{
			Form: FormWellKnown, IndexURL: "https://evil.example.com" + wellKnownIndexPath, IndexID: "pdf",
		})
		appErr := requireAppError(t, err, http.StatusBadRequest)
		assert.Contains(t, appErr.Message, "SKILL_IMPORT_ALLOWED_HOSTS")
		assert.Equal(t, 0, stub.callCount())
	})

	t.Run("hand-built source over http", func(t *testing.T) {
		t.Parallel()
		resolver := resolverForIndex(t, stub, policyFor(t, stub))
		_, err := resolver.ResolveWellKnown(context.Background(), Source{
			Form: FormWellKnown, IndexURL: strings.Replace(stub.indexURL(), "https://", "http://", 1), IndexID: "pdf",
		})
		appErr := requireAppError(t, err, http.StatusBadRequest)
		assert.Contains(t, appErr.Message, "must be https")
		assert.Equal(t, 0, stub.callCount())
	})
}

// TestResolveWellKnown_LegacyIndexIsRefused pins the one-request rule: the v0.1.0
// document names the 0.2.0 schema it wants and the legacy /.well-known/skills/
// path is never probed.
func TestResolveWellKnown_LegacyIndexIsRefused(t *testing.T) {
	t.Parallel()

	for name, body := range map[string]string{
		"legacy shape without $schema": `{"skills":[{"name":"pdf","description":"x","files":["SKILL.md"]}]}`,
		"legacy $schema":               `{"$schema":"https://schemas.agentskills.io/discovery/0.1.0/schema.json","skills":[]}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			stub := newIndexStub(t, "", func(w http.ResponseWriter, _ *http.Request) {
				writeJSON(t, w, body)
			})
			resolver := resolverForIndex(t, stub, policyFor(t, stub))
			src, err := resolver.Parse(stub.indexURL() + "#pdf")
			require.NoError(t, err)

			_, err = resolver.ResolveWellKnown(context.Background(), src)
			appErr := requireAppError(t, err, http.StatusBadGateway)
			assert.Equal(t, CodeSourceUpstream, appErr.Code)
			assert.Contains(t, appErr.Message, "0.1.0")
			assert.Contains(t, appErr.Message, "0.2.0")

			assert.Equal(t, []string{wellKnownIndexPath}, stub.seen(),
				"the legacy path must never be probed: one request, no fallback ladder")
		})
	}
}

// TestResolveWellKnown_MalformedUpstream proves every unreadable index is the
// upstream's failure (502), never the caller's bad source string.
func TestResolveWellKnown_MalformedUpstream(t *testing.T) {
	t.Parallel()

	valid := indexJSON(t, entry("pdf", string(WellKnownSkillMD), "/a", digestOf("a")))
	cases := map[string]struct {
		body string
		want string
	}{
		"not JSON":         {"<html>nope</html>", "not a JSON document"},
		"no skills key":    {`{"$schema":"` + wellKnownIndexSchema + `"}`, `no "skills" array`},
		"skills is null":   {`{"skills":null}`, `no "skills" array`},
		"bad digest":       {indexJSON(t, entry("pdf", string(WellKnownSkillMD), "/a", "sha256:ABC")), "malformed digest"},
		"uppercase digest": {indexJSON(t, entry("pdf", string(WellKnownSkillMD), "/a", strings.ToUpper(digestOf("a")))), "malformed digest"},
		"bad type":         {indexJSON(t, entry("pdf", "file", "/a", digestOf("a"))), `has type "file"`},
		"no type":          {indexJSON(t, map[string]any{"name": "pdf", "url": "/a", "digest": digestOf("a")}), "has no type"},
		"no name":          {indexJSON(t, map[string]any{"type": "skill-md", "url": "/a", "digest": digestOf("a")}), "has no name"},
		"no url":           {indexJSON(t, map[string]any{"name": "pdf", "type": "skill-md", "digest": digestOf("a")}), "has no url"},
		"http url":         {indexJSON(t, entry("pdf", string(WellKnownSkillMD), "http://artifacts.example.com/a", digestOf("a"))), "not an https URL"},
		"duplicate names": {indexJSON(t,
			entry("pdf", string(WellKnownSkillMD), "/a", digestOf("a")),
			entry("pdf", string(WellKnownArchive), "/b", digestOf("b"))), "more than once"},
		"unknown discovery version": {`{"$schema":"https://schemas.agentskills.io/discovery/0.3.0/schema.json","skills":[]}`,
			"advertises discovery version"},
		"valid control": {valid, ""},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			stub := newIndexStub(t, "", func(w http.ResponseWriter, _ *http.Request) {
				writeJSON(t, w, tc.body)
			})
			resolver := resolverForIndex(t, stub, policyFor(t, stub))
			src, err := resolver.Parse(stub.indexURL() + "#pdf")
			require.NoError(t, err)

			_, err = resolver.ResolveWellKnown(context.Background(), src)
			if tc.want == "" {
				require.NoError(t, err, "the control body must resolve")
				return
			}
			appErr := requireAppError(t, err, http.StatusBadGateway)
			assert.Equal(t, CodeSourceUpstream, appErr.Code)
			assert.Contains(t, appErr.Message, tc.want)
		})
	}
}

// TestResolveWellKnown_Non2xx pins the status in the message: an upstream that
// answers 503 is an upstream failure, and the caller can act on the number.
func TestResolveWellKnown_Non2xx(t *testing.T) {
	t.Parallel()

	stub := newIndexStub(t, "", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	resolver := resolverForIndex(t, stub, policyFor(t, stub))
	src, err := resolver.Parse(stub.indexURL() + "#pdf")
	require.NoError(t, err)

	_, err = resolver.ResolveWellKnown(context.Background(), src)
	appErr := requireAppError(t, err, http.StatusBadGateway)
	assert.Contains(t, appErr.Message, "503")
}

// TestResolveWellKnown_Caps pins both bounds: the body while streaming, and the
// number of entries parsed.
func TestResolveWellKnown_Caps(t *testing.T) {
	t.Parallel()

	t.Run("body over the cap", func(t *testing.T) {
		t.Parallel()
		stub := newIndexStub(t, "", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write(bytes.Repeat([]byte(" "), maxWellKnownIndexBytes+1))
		})
		resolver := resolverForIndex(t, stub, policyFor(t, stub))
		src, err := resolver.Parse(stub.indexURL() + "#pdf")
		require.NoError(t, err)

		_, err = resolver.ResolveWellKnown(context.Background(), src)
		appErr := requireAppError(t, err, http.StatusBadGateway)
		assert.Contains(t, appErr.Message, "larger than")
	})

	t.Run("declared length over the cap", func(t *testing.T) {
		t.Parallel()
		stub := newIndexStub(t, "", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", strconv.Itoa(maxWellKnownIndexBytes+1))
			w.WriteHeader(http.StatusOK)
		})
		resolver := resolverForIndex(t, stub, policyFor(t, stub))
		src, err := resolver.Parse(stub.indexURL() + "#pdf")
		require.NoError(t, err)

		_, err = resolver.ResolveWellKnown(context.Background(), src)
		appErr := requireAppError(t, err, http.StatusBadGateway)
		assert.Contains(t, appErr.Message, "declares")
	})

	t.Run("entry count over the cap", func(t *testing.T) {
		t.Parallel()
		entries := make([]map[string]any, 0, maxWellKnownEntries+1)
		for i := 0; i <= maxWellKnownEntries; i++ {
			name := fmt.Sprintf("s%04d", i)
			entries = append(entries, entry(name, string(WellKnownSkillMD), "/a", digestOf(name)))
		}
		stub := newIndexStub(t, "", func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(t, w, indexJSON(t, entries...))
		})
		resolver := resolverForIndex(t, stub, policyFor(t, stub))
		src, err := resolver.Parse(stub.indexURL() + "#pdf")
		require.NoError(t, err)

		_, err = resolver.ResolveWellKnown(context.Background(), src)
		appErr := requireAppError(t, err, http.StatusBadGateway)
		assert.Contains(t, appErr.Message, fmt.Sprintf("%d-entry limit", maxWellKnownEntries))
	})
}

// TestResolveWellKnown_Timeout pins the request timeout: a handler that never
// answers becomes a 502 rather than a hung import.
func TestResolveWellKnown_Timeout(t *testing.T) {
	t.Parallel()

	stub := newIndexStub(t, "", func(_ http.ResponseWriter, r *http.Request) {
		// The client's deadline cancels the request, which ends the handler, so
		// the fixture holds the connection open without holding the test run.
		<-r.Context().Done()
	})
	resolver := resolverForIndex(t, stub, policyFor(t, stub))
	src, err := resolver.Parse(stub.indexURL() + "#pdf")
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	_, err = resolver.ResolveWellKnown(ctx, src)
	appErr := requireAppError(t, err, http.StatusBadGateway)
	assert.Contains(t, appErr.Message, "could not read the discovery index")
}

// TestVerifyArtifactDigest pins the install-path verifier: a match passes, a
// mismatch is the typed 422, and the body is hashed in one pass without being
// buffered.
func TestVerifyArtifactDigest(t *testing.T) {
	t.Parallel()

	t.Run("match", func(t *testing.T) {
		t.Parallel()
		body := []byte("# pdf\n")
		require.NoError(t, VerifyArtifactDigest(digestOf(string(body)), bytes.NewReader(body)))
	})

	t.Run("mismatch", func(t *testing.T) {
		t.Parallel()
		err := VerifyArtifactDigest(digestOf("expected"), strings.NewReader("received"))
		appErr := requireAppError(t, err, http.StatusUnprocessableEntity)
		assert.Equal(t, CodeSourceDigestMismatch, appErr.Code)
		assert.True(t, errors.Is(err, ErrDigestMismatch), "the install path needs the sentinel")
	})

	t.Run("malformed digest", func(t *testing.T) {
		t.Parallel()
		err := VerifyArtifactDigest("sha256:nothex", strings.NewReader("x"))
		appErr := requireAppError(t, err, http.StatusBadGateway)
		assert.Equal(t, CodeSourceUpstream, appErr.Code)
	})

	t.Run("streams once without buffering", func(t *testing.T) {
		t.Parallel()
		body := bytes.Repeat([]byte("x"), 1<<20)
		r := &countingReader{body: body}
		require.NoError(t, VerifyArtifactDigest(digestOf(string(body)), r))
		assert.Equal(t, len(body), r.offset, "the whole body is read exactly once")
		assert.LessOrEqual(t, r.maxChunk, 32*1024, "a streaming hash must not ask for the whole body")
	})

	t.Run("read error", func(t *testing.T) {
		t.Parallel()
		err := VerifyArtifactDigest(digestOf("x"), errReader{})
		appErr := requireAppError(t, err, http.StatusBadGateway)
		assert.Equal(t, CodeSourceUpstream, appErr.Code)
	})
}

// countingReader serves its body and records the widest buffer it was asked for,
// which is what distinguishes a streaming hash from a bulk buffer.
type countingReader struct {
	body     []byte
	offset   int
	maxChunk int
}

func (r *countingReader) Read(p []byte) (int, error) {
	if len(p) > r.maxChunk {
		r.maxChunk = len(p)
	}
	if r.offset >= len(r.body) {
		return 0, io.EOF
	}
	n := copy(p, r.body[r.offset:])
	r.offset += n
	return n, nil
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("connection reset") }

// roundTripFunc adapts a function to http.RoundTripper.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
