package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// TestParseServerRelease pins the build identity read out of the memory
// server's /api/health. The endpoint's `version` is the platform release and
// `git_commit` its short hash; a body without a real version must be rejected
// so the reporter keeps the last known good release instead of rendering "".
func TestParseServerRelease(t *testing.T) {
	cases := []struct {
		name    string
		body    string
		want    releaseStamp
		wantErr bool
	}{
		{
			name: "healthy release",
			body: `{"status":"healthy","version":"v0.105.1","git_commit":"5cb0eeb","checks":{}}`,
			want: releaseStamp{version: "v0.105.1", commit: "5cb0eeb"},
		},
		{
			name: "degraded service still reports its build",
			body: `{"status":"degraded","version":"v0.105.1","git_commit":"5cb0eeb"}`,
			want: releaseStamp{version: "v0.105.1", commit: "5cb0eeb"},
		},
		{
			name: "gateway-shaped commit field",
			body: `{"status":"ok","version":"v1.2.3","commit":"def5678"}`,
			want: releaseStamp{version: "v1.2.3", commit: "def5678"},
		},
		{
			name: "un-injected commit is omitted",
			body: `{"version":"v1.2.3","git_commit":"unknown"}`,
			want: releaseStamp{version: "v1.2.3"},
		},
		{
			name:    "missing version",
			body:    `{"status":"healthy","git_commit":"abc"}`,
			wantErr: true,
		},
		{
			name:    "dev build is not a release",
			body:    `{"version":"dev","git_commit":"abc"}`,
			wantErr: true,
		},
		{
			name:    "malformed body",
			body:    `{`,
			wantErr: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseServerRelease([]byte(tc.body))
			if tc.wantErr {
				if err == nil {
					t.Fatalf("parseServerRelease(%q) = %+v, want an error", tc.body, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseServerRelease(%q): %v", tc.body, err)
			}
			if got != tc.want {
				t.Fatalf("parseServerRelease(%q) = %+v, want %+v", tc.body, got, tc.want)
			}
		})
	}
}

// TestServerReleaseFetcher probes the server's public /api/health. A degraded
// server answers 503 with the same build identity, so that status must be
// accepted; every other status leaves the label untouched.
func TestServerReleaseFetcher(t *testing.T) {
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, `{"status":"unhealthy","version":"v0.105.1","git_commit":"5cb0eeb"}`)
	}))
	defer srv.Close()

	// Trailing slashes are tolerated: MEMORY_URL is an origin, but operators
	// often paste one with a slash.
	fetch := newServerReleaseFetcher(srv.URL+"/", srv.Client())
	got, err := fetch(context.Background())
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if gotPath != "/api/health" {
		t.Fatalf("probed %q, want /api/health", gotPath)
	}
	if want := (releaseStamp{version: "v0.105.1", commit: "5cb0eeb"}); got != want {
		t.Fatalf("fetch = %+v, want %+v", got, want)
	}
}

func TestServerReleaseFetcherRejectsUnexpectedStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "not found", http.StatusNotFound)
	}))
	defer srv.Close()

	if _, err := newServerReleaseFetcher(srv.URL, srv.Client())(context.Background()); err == nil {
		t.Fatal("a 404 from /api/health must not be read as a release")
	}
}

func TestServerReleaseFetcherRequiresMemoryURL(t *testing.T) {
	if _, err := newServerReleaseFetcher("   ", nil)(context.Background()); err == nil {
		t.Fatal("an empty MEMORY_URL must not produce a release")
	}
}

// TestReleaseReporterPrefersServerRelease proves the visible label switches
// from the baked build stamp to the platform release once the probe succeeds.
func TestReleaseReporterPrefersServerRelease(t *testing.T) {
	own := releaseStamp{version: "0.105.0", commit: "5cb0eeb"}
	server := releaseStamp{version: "v0.105.1", commit: "aaaaaaa"}
	r := newReleaseReporter(own, func(context.Context) (releaseStamp, error) { return server, nil })

	if got := formatReleaseStamp(r.current()); got != "0.105.0 (5cb0eeb)" {
		t.Fatalf("before the first probe label = %q, want the baked build stamp", got)
	}
	r.refresh(context.Background())
	if got := formatReleaseStamp(r.current()); got != "v0.105.1 (aaaaaaa)" {
		t.Fatalf("after the probe label = %q, want the server release", got)
	}
}

// TestReleaseReporterKeepsLastGoodRelease pins the failure mode this reporter
// exists for (#1252): a failed refresh must not revert the label to the stale
// baked stamp of an aliased image.
func TestReleaseReporterKeepsLastGoodRelease(t *testing.T) {
	server := releaseStamp{version: "v0.105.1", commit: "aaaaaaa"}
	calls := 0
	fetch := func(context.Context) (releaseStamp, error) {
		calls++
		if calls == 1 {
			return server, nil
		}
		return releaseStamp{}, errors.New("memory unreachable")
	}
	r := newReleaseReporter(releaseStamp{version: "0.105.0", commit: "5cb0eeb"}, fetch)

	r.refresh(context.Background())
	r.refresh(context.Background())
	r.refresh(context.Background())

	if calls != 3 {
		t.Fatalf("probe ran %d times, want 3", calls)
	}
	if got := r.current(); got != server {
		t.Fatalf("label after failed refreshes = %+v, want the last good server release", got)
	}
}

// TestReleaseReporterIgnoresEmptyVersion covers a source that succeeds but
// carries no version: rendering "" would be worse than a stale-but-real label.
func TestReleaseReporterIgnoresEmptyVersion(t *testing.T) {
	own := releaseStamp{version: "0.105.0", commit: "5cb0eeb"}
	r := newReleaseReporter(own, func(context.Context) (releaseStamp, error) {
		return releaseStamp{}, nil
	})
	r.refresh(context.Background())
	if got := r.current(); got != own {
		t.Fatalf("label = %+v, want the baked build stamp", got)
	}
}

// TestReleaseReporterRunProbesImmediatelyAndStops proves run fills the label
// without waiting for the ticker, and exits with its context.
func TestReleaseReporterRunProbesImmediatelyAndStops(t *testing.T) {
	server := releaseStamp{version: "v0.105.1", commit: "aaaaaaa"}
	probed := make(chan struct{}, 1)
	r := newReleaseReporter(releaseStamp{version: "0.105.0", commit: "5cb0eeb"},
		func(context.Context) (releaseStamp, error) {
			select {
			case probed <- struct{}{}:
			default:
			}
			return server, nil
		})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.run(ctx, time.Hour) // the ticker must not be what satisfies this test
	}()

	select {
	case <-probed:
	case <-time.After(5 * time.Second):
		t.Fatal("run did not probe immediately")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("run did not stop when its context ended")
	}
	if got := r.current(); got != server {
		t.Fatalf("label = %+v, want the server release", got)
	}
}

// TestVersionTitleKeepsTheWebUIBuildVisible pins the tooltip contract: the
// visible label names the platform release, and the image that served the page
// stays discoverable because the two legitimately differ after a version-only
// release.
func TestVersionTitleKeepsTheWebUIBuildVisible(t *testing.T) {
	own := releaseStamp{version: "0.105.0", commit: "5cb0eeb"}
	server := releaseStamp{version: "v0.105.1", commit: "aaaaaaa"}

	if got := versionTitle(own, own); got != "Build version 0.105.0 (5cb0eeb)" {
		t.Fatalf("fallback title = %q", got)
	}
	got := versionTitle(server, own)
	for _, want := range []string{"Platform release v0.105.1 (aaaaaaa)", "web UI build 0.105.0 (5cb0eeb)"} {
		if !strings.Contains(got, want) {
			t.Fatalf("title %q missing %q", got, want)
		}
	}
}

// TestFormatReleaseStamp pins the rendered shape, including the commit-less
// server response for a build without an injected hash.
func TestFormatReleaseStamp(t *testing.T) {
	cases := []struct {
		stamp releaseStamp
		want  string
	}{
		{releaseStamp{version: "v1.2.3", commit: "abc1234"}, "v1.2.3 (abc1234)"},
		{releaseStamp{version: "v1.2.3"}, "v1.2.3"},
		{releaseStamp{version: "dev", commit: "unknown"}, "dev (unknown)"},
	}
	for _, tc := range cases {
		if got := formatReleaseStamp(tc.stamp); got != tc.want {
			t.Fatalf("formatReleaseStamp(%+v) = %q, want %q", tc.stamp, got, tc.want)
		}
	}
}

// TestSidebarVersionFooterCarriesReleaseTitle proves the template wires the
// label's hover text to buildVersionTitle, not a hardcoded string: that is what
// keeps the web UI build discoverable next to the platform release.
func TestSidebarVersionFooterCarriesReleaseTitle(t *testing.T) {
	html := renderHTML(t, appSidebar(sidebarGroupsWithWarn("", false, sidebarWarns{}), nil, false))
	want := `title="` + buildVersionTitle() + `"`
	if !strings.Contains(html, want) {
		t.Fatalf("sidebar version footer missing %s", want)
	}
}
