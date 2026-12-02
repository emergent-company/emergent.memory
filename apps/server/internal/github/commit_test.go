package github

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// requireSHAAuth asserts the two headers this hop must carry: the sha media
// type (not the JSON one) and the token.
func requireSHAAuth(t *testing.T, r *http.Request) {
	t.Helper()
	if got := r.Header.Get("Accept"); got != acceptSHA {
		t.Errorf("Accept = %q, want %q", got, acceptSHA)
	}
	if got := r.Header.Get("Authorization"); got != "Bearer test-token" {
		t.Errorf("Authorization = %q, want Bearer test-token", got)
	}
	if got := r.Header.Get("X-GitHub-Api-Version"); got != apiVersion {
		t.Errorf("X-GitHub-Api-Version = %q, want %q", got, apiVersion)
	}
}

func TestResolveRef_Tag(t *testing.T) {
	const want = "0123456789abcdef0123456789abcdef01234567"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requireSHAAuth(t, r)
		if r.URL.Path != "/repos/acme/private-docs/commits/v1.2.3" {
			t.Errorf("path = %q, want /repos/acme/private-docs/commits/v1.2.3", r.URL.Path)
		}
		// The bare id, with the trailing newline a plain-text body may carry.
		_, _ = w.Write([]byte(want + "\n"))
	}))
	defer srv.Close()

	sha, err := newTestClient(t, srv.URL, Config{}).ResolveRef(context.Background(), "acme", "private-docs", "v1.2.3")
	if err != nil {
		t.Fatalf("ResolveRef() error = %v", err)
	}
	if sha != want {
		t.Fatalf("ResolveRef() = %q, want %q", sha, want)
	}
}

func TestResolveRef_BranchAndQualifiedRef(t *testing.T) {
	const want = "89abcdef0123456789abcdef0123456789abcdef"
	for _, tc := range []struct {
		name     string
		ref      string
		wantPath string
	}{
		{"branch", "feat/install-skill", "/repos/acme/private-docs/commits/feat/install-skill"},
		{"qualified tag", "refs/tags/v1.0.0", "/repos/acme/private-docs/commits/refs/tags/v1.0.0"},
		{"qualified branch", "refs/heads/release/1.x", "/repos/acme/private-docs/commits/refs/heads/release/1.x"},
		{"segment needing escape", "release/1.x", "/repos/acme/private-docs/commits/release/1.x"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requireSHAAuth(t, r)
				// r.URL.Path decodes %2F, so compare the escaped form: a slash
				// inside the ref must reach the server as a path separator.
				if got := r.URL.EscapedPath(); got != tc.wantPath {
					t.Errorf("escaped path = %q, want %q", got, tc.wantPath)
				}
				_, _ = w.Write([]byte(want))
			}))
			defer srv.Close()

			sha, err := newTestClient(t, srv.URL, Config{}).ResolveRef(context.Background(), "acme", "private-docs", tc.ref)
			if err != nil {
				t.Fatalf("ResolveRef(%q) error = %v", tc.ref, err)
			}
			if sha != want {
				t.Fatalf("ResolveRef(%q) = %q, want %q", tc.ref, sha, want)
			}
		})
	}
}

func TestResolveRef_NotFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"No commit found for the ref nope"}`))
	}))
	defer srv.Close()

	_, err := newTestClient(t, srv.URL, Config{}).ResolveRef(context.Background(), "acme", "private-docs", "nope")
	httpErr, ok := errors.AsType[*HTTPError](err)
	if !ok {
		t.Fatalf("ResolveRef() error = %v, want *HTTPError", err)
	}
	if httpErr.StatusCode != http.StatusNotFound {
		t.Errorf("StatusCode = %d, want 404", httpErr.StatusCode)
	}
	if httpErr.Message != "No commit found for the ref nope" {
		t.Errorf("Message = %q, want GitHub's own text", httpErr.Message)
	}
}

// TestResolveRef_RateLimited pins the distinguishing contract: a rate limit
// arrives as an *HTTPError whose status separates it from an unknown ref, so a
// caller never has to read the message body.
func TestResolveRef_RateLimited(t *testing.T) {
	for _, status := range []int{http.StatusForbidden, http.StatusTooManyRequests} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("X-RateLimit-Remaining", "0")
				w.WriteHeader(status)
				_, _ = w.Write([]byte(`{"message":"API rate limit exceeded for 203.0.113.9"}`))
			}))
			defer srv.Close()

			_, err := newTestClient(t, srv.URL, Config{}).ResolveRef(context.Background(), "acme", "private-docs", "main")
			httpErr, ok := errors.AsType[*HTTPError](err)
			if !ok {
				t.Fatalf("ResolveRef() error = %v, want *HTTPError", err)
			}
			if httpErr.StatusCode != status {
				t.Errorf("StatusCode = %d, want %d", httpErr.StatusCode, status)
			}
			if !strings.Contains(httpErr.Message, "rate limit") {
				t.Errorf("Message = %q, want the rate-limit text", httpErr.Message)
			}
			if strings.Contains(err.Error(), "test-token") {
				t.Errorf("error %q leaks the token", err)
			}
		})
	}
}

// TestResolveRef_CommitIDMakesNoRequest pins the short-circuit: a commit id
// costs no request, and it comes back in canonical lowercase form — the same
// form validCanonicalSHA accepts from the API and a stored origin_commit holds —
// so an uppercase input cannot persist a non-canonical row or make two
// resolutions of one commit disagree.
func TestResolveRef_CommitIDMakesNoRequest(t *testing.T) {
	const sha = "a1b2c3d4a1b2c3d4a1b2c3d4a1b2c3d4a1b2c3d4"
	for _, tc := range []struct{ name, ref string }{
		{"lowercase", sha},
		{"uppercase", strings.ToUpper(sha)},
		{"mixed case", "A1b2C3d4A1b2C3d4A1b2C3d4A1b2C3d4A1b2C3d4"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				t.Errorf("ResolveRef(%q) reached %s; a commit id must resolve without a request", tc.ref, r.URL.Path)
			}))
			defer srv.Close()

			got, err := newTestClient(t, srv.URL, Config{}).ResolveRef(context.Background(), "acme", "private-docs", tc.ref)
			if err != nil {
				t.Fatalf("ResolveRef() error = %v", err)
			}
			if got != sha {
				t.Fatalf("ResolveRef(%q) = %q, want the canonical %q", tc.ref, got, sha)
			}
		})
	}
}

func TestResolveRef_RejectsInvalidInput(t *testing.T) {
	called := false
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true }))
	defer srv.Close()
	client := newTestClient(t, srv.URL, Config{})

	// A commit id short-circuits the request but never the argument checks: the
	// owner/repo rows below carry a valid 40-hex ref on purpose.
	const sha = "a1b2c3d4a1b2c3d4a1b2c3d4a1b2c3d4a1b2c3d4"
	for _, tc := range []struct {
		name        string
		owner, repo string
		ref         string
	}{
		{"empty owner", "", "private-docs", "main"},
		{"empty repo", "acme", "", "main"},
		{"owner traversal", "..", "private-docs", "main"},
		{"owner with a slash", "acme/other", "private-docs", "main"},
		{"repo with a slash", "acme", "owner/name", "main"},
		{"repo with a space", "acme", "private docs", "main"},
		{"empty ref", "acme", "private-docs", ""},
		{"blank ref", "acme", "private-docs", "   "},
		{"empty owner with a commit id", "", "private-docs", sha},
		{"owner traversal with a commit id", "..", "private-docs", sha},
		{"repo traversal with a commit id", "acme", "..", sha},
		{"ref traversal", "acme", "private-docs", "refs/../../heads/main"},
		{"ref segment is a dot", "acme", "private-docs", "refs/./main"},
		{"ref with a space", "acme", "private-docs", "my branch"},
		{"ref with a query", "acme", "private-docs", "main?x=1"},
		{"ref with a fragment", "acme", "private-docs", "main#x"},
		{"ref with a percent escape", "acme", "private-docs", "main%2Fx"},
		{"ref with a backslash", "acme", "private-docs", `main\x`},
		{"ref with a quote", "acme", "private-docs", `main"`},
		{"non-ASCII ref", "acme", "private-docs", "v1.0.0-ü"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := client.ResolveRef(context.Background(), tc.owner, tc.repo, tc.ref); err == nil {
				t.Errorf("ResolveRef(%q, %q, %q) = nil error, want a validation error", tc.owner, tc.repo, tc.ref)
			}
		})
	}
	if called {
		t.Error("ResolveRef() reached the API for an invalid argument")
	}
}

// TestEscapeRefPath_ValidationIsTheGuard states the honest claim about
// escapeRefPath: every segment that passes validRepoSegment is left untouched by
// url.PathEscape, so validation — not escaping — is what refuses a dangerous
// ref, and this table would fail if the character rule were widened without
// revisiting the escape.
func TestEscapeRefPath_ValidationIsTheGuard(t *testing.T) {
	for _, ref := range []string{
		"main",
		"v1.0.0",
		"release/1.x",
		"refs/tags/v1.0.0",
		"refs/heads/feat/install_skill-2",
	} {
		got, err := escapeRefPath(ref)
		if err != nil {
			t.Fatalf("escapeRefPath(%q) error = %v", ref, err)
		}
		if got != ref {
			t.Errorf("escapeRefPath(%q) = %q, want it unchanged: validation admits no character that needs escaping", ref, got)
		}
		if strings.Contains(got, "%2F") {
			t.Errorf("escapeRefPath(%q) = %q, want a separator kept as a separator", ref, got)
		}
	}
	for _, ref := range []string{
		"main?x=1", "main#x", "main%2Fx", `main\x`, "", "/main", "main/", "refs/../main", "v1.0.0-ü",
	} {
		if got, err := escapeRefPath(ref); err == nil {
			t.Errorf("escapeRefPath(%q) = %q, nil error; want the character rule to refuse it", ref, got)
		}
	}
}

// TestResolveRef_RejectsMalformedBody keeps a negotiated-header miss or a proxy
// page from being stored as a commit id.
func TestResolveRef_RejectsMalformedBody(t *testing.T) {
	for _, tc := range []struct{ name, body string }{
		{"empty body", ""},
		{"not a sha", "not-a-sha"},
		{"39 hex characters", "0123456789abcdef0123456789abcdef0123456"},
		{"41 hex characters", "0123456789abcdef0123456789abcdef012345678"},
		{"uppercase hex", "0123456789ABCDEF0123456789ABCDEF01234567"},
		{"JSON document", `{"sha":"0123456789abcdef0123456789abcdef01234567"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			sha, err := newTestClient(t, srv.URL, Config{}).ResolveRef(context.Background(), "acme", "private-docs", "main")
			if err == nil {
				t.Fatalf("ResolveRef() = %q, nil error; want a malformed-body error", sha)
			}
			// A malformed body is an upstream failure, not an API status: it
			// must not arrive as *HTTPError, which the caller reads as a
			// repository or rate-limit answer.
			if _, ok := errors.AsType[*HTTPError](err); ok {
				t.Errorf("ResolveRef() error = %v, want a plain error, not an HTTP status", err)
			}
		})
	}
}

// TestResolveRef_OmitsAuthorizationWithoutToken documents the optional-token
// rule: an unauthenticated client must send no Authorization header at all
// rather than an empty credential.
func TestResolveRef_OmitsAuthorizationWithoutToken(t *testing.T) {
	const want = "0123456789abcdef0123456789abcdef01234567"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got, ok := r.Header["Authorization"]; ok {
			t.Errorf("Authorization = %q, want the header absent", got)
		}
		if got := r.Header.Get("Accept"); got != acceptSHA {
			t.Errorf("Accept = %q, want %q", got, acceptSHA)
		}
		_, _ = w.Write([]byte(want))
	}))
	defer srv.Close()

	client := &Client{baseURL: srv.URL, http: &http.Client{}, timeout: time.Second}
	sha, err := client.ResolveRef(context.Background(), "acme", "private-docs", "refs/tags/v1.0.0")
	if err != nil {
		t.Fatalf("ResolveRef() error = %v", err)
	}
	if sha != want {
		t.Fatalf("ResolveRef() = %q, want %q", sha, want)
	}
}

func TestResolveRef_BaseURLWithPathPrefix(t *testing.T) {
	const want = "0123456789abcdef0123456789abcdef01234567"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v3/repos/acme/private-docs/commits/main" {
			t.Errorf("path = %q, want the GitHub Enterprise prefix", r.URL.Path)
		}
		_, _ = w.Write([]byte(want))
	}))
	defer srv.Close()

	sha, err := newTestClient(t, srv.URL+"/api/v3", Config{}).ResolveRef(context.Background(), "acme", "private-docs", "main")
	if err != nil {
		t.Fatalf("ResolveRef() error = %v", err)
	}
	if sha != want {
		t.Fatalf("ResolveRef() = %q, want %q", sha, want)
	}
}
