package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// serverReleaseRefreshInterval bounds how stale the sidebar's release label can
// be. The probe runs off the request path, so a page render never waits on it;
// the interval only decides how quickly a rolling deploy's new server version
// replaces the one this process first saw.
const serverReleaseRefreshInterval = time.Minute

// maxServerHealthBody caps how much of the memory /api/health response the
// release probe reads. The response is small; the limit only prevents an
// unexpected body from being buffered without bound.
const maxServerHealthBody = 64 << 10

// releaseStamp is the release identity the sidebar footer shows: the platform
// release (taken from the memory server's /api/health) when it is known, and
// this image's baked build stamp as the fallback.
type releaseStamp struct {
	version string
	commit  string
}

// formatReleaseStamp renders "version (commit)", or just "version" when the
// source reported no commit. The memory server normalizes its un-injected
// "unknown" commit to an empty string, so a released build normally carries
// one; the gateway's own ldflag default is "unknown", which is still rendered
// for a local `go build` so the label stays informative.
func formatReleaseStamp(s releaseStamp) string {
	if s.commit == "" {
		return s.version
	}
	return s.version + " (" + s.commit + ")"
}

// versionTitle is the hover text for the sidebar's release label. When the
// platform probe succeeds the visible label names the release, so the tooltip
// keeps the web UI's own build discoverable as well — the two are expected to
// disagree after a version-only release, which is exactly when a triager needs
// to know which image served the page.
func versionTitle(current, own releaseStamp) string {
	if current == own {
		return "Build version " + formatReleaseStamp(own)
	}
	return "Platform release " + formatReleaseStamp(current) + "; web UI build " + formatReleaseStamp(own)
}

// releaseReporter keeps the platform release rendered in the sidebar in sync
// with the memory server. Reads are lock-free (atomic.Value) because they
// happen on the render path; refreshes are driven by run in the background.
//
// A failed probe keeps the last known stamp: a transient /api/health failure
// must not silently fall back to this image's baked version, which is the stale
// value an aliased version-only release ships (#1252).
type releaseReporter struct {
	stamp atomic.Value // releaseStamp

	// mu guards fetch and lastErr. refresh may be called from any goroutine;
	// run is the only driver in the gateway, but keeping the probe itself
	// serialized makes concurrent refreshes coalesce instead of racing.
	mu      sync.Mutex
	fetch   func(context.Context) (releaseStamp, error)
	lastErr string
}

// newReleaseReporter returns a reporter serving fallback until the first
// successful probe. A nil fetch leaves it at fallback forever, which is what
// unit-test servers (they never run main) want.
func newReleaseReporter(fallback releaseStamp, fetch func(context.Context) (releaseStamp, error)) *releaseReporter {
	r := &releaseReporter{fetch: fetch}
	r.stamp.Store(fallback)
	return r
}

// current returns the stamp to render.
func (r *releaseReporter) current() releaseStamp {
	return r.stamp.Load().(releaseStamp)
}

// useFetch installs the probe source. It is called once from main before the
// HTTP server accepts requests.
func (r *releaseReporter) useFetch(fetch func(context.Context) (releaseStamp, error)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.fetch = fetch
}

// refresh asks the configured source for the current release and stores it.
// Failures are logged once per distinct error and leave the previous stamp in
// place; an empty version is ignored for the same reason.
func (r *releaseReporter) refresh(ctx context.Context) {
	r.mu.Lock()
	fetch := r.fetch
	r.mu.Unlock()
	if fetch == nil {
		return
	}

	stamp, err := fetch(ctx)

	r.mu.Lock()
	defer r.mu.Unlock()
	if err != nil {
		if msg := err.Error(); msg != r.lastErr {
			log.Printf("release version: %v (keeping %s)", err, formatReleaseStamp(r.current()))
			r.lastErr = msg
		}
		return
	}
	r.lastErr = ""
	if stamp.version == "" {
		return
	}
	r.stamp.Store(stamp)
}

// run probes immediately and then on every interval until ctx ends. The first
// probe does not wait for the first tick, so a freshly started gateway corrects
// the label as soon as it can; every probe stays on this goroutine, off the
// request path.
func (r *releaseReporter) run(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = serverReleaseRefreshInterval
	}
	r.refresh(ctx)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			r.refresh(ctx)
		}
	}
}

// buildRelease is the process-wide reporter rendered by buildVersionLabel. It
// starts at this image's baked stamp; main installs the memory-server probe and
// starts run before serving.
var buildRelease = newReleaseReporter(releaseStamp{version: version, commit: commit}, nil)

// buildVersionLabel renders the release the sidebar footer shows. It reports
// the platform release the memory server is running when that is known, because
// that is what "what is running" means to a user; the web UI image may be an
// alias of the previous release even though the platform moved on (#1252).
func buildVersionLabel() string {
	return formatReleaseStamp(buildRelease.current())
}

// buildVersionTitle renders the sidebar label's hover text (see versionTitle).
func buildVersionTitle() string {
	return versionTitle(buildRelease.current(), releaseStamp{version: version, commit: commit})
}

// newServerReleaseFetcher returns a probe of the memory server's public
// /api/health, which carries the server's version and git commit. The endpoint
// is deliberately unauthenticated (Kubernetes/LB probes use it), so the gateway
// needs no credential to read the platform release.
func newServerReleaseFetcher(memoryURL string, client *http.Client) func(context.Context) (releaseStamp, error) {
	base := strings.TrimRight(strings.TrimSpace(memoryURL), "/")
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	return func(ctx context.Context) (releaseStamp, error) {
		if base == "" {
			return releaseStamp{}, errors.New("MEMORY_URL is empty")
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/health", nil)
		if err != nil {
			return releaseStamp{}, err
		}
		resp, err := client.Do(req)
		if err != nil {
			return releaseStamp{}, err
		}
		defer func() { _ = resp.Body.Close() }()
		// 503 still carries the build identity (the handler returns the same
		// body for a degraded or unhealthy service). A degraded server is
		// exactly when a correct release label matters for triage, so accept it.
		if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusServiceUnavailable {
			return releaseStamp{}, fmt.Errorf("memory /api/health: unexpected status %d", resp.StatusCode)
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, maxServerHealthBody))
		if err != nil {
			return releaseStamp{}, fmt.Errorf("memory /api/health: %w", err)
		}
		return parseServerRelease(body)
	}
}

// parseServerRelease reads the build identity out of a memory /api/health body.
// The server reports `version` + `git_commit`; the `commit` fallback also
// accepts the gateway's own health shape so a test double or a future proxy can
// stand in for the server.
func parseServerRelease(body []byte) (releaseStamp, error) {
	var health struct {
		Version   string `json:"version"`
		GitCommit string `json:"git_commit"`
		Commit    string `json:"commit"`
	}
	if err := json.Unmarshal(body, &health); err != nil {
		return releaseStamp{}, fmt.Errorf("memory /api/health: %w", err)
	}
	version := strings.TrimSpace(health.Version)
	if version == "" || version == "dev" || version == "unknown" {
		return releaseStamp{}, fmt.Errorf("memory /api/health: no release version (got %q)", version)
	}
	commit := strings.TrimSpace(health.GitCommit)
	if commit == "" {
		commit = strings.TrimSpace(health.Commit)
	}
	if commit == "unknown" {
		commit = ""
	}
	return releaseStamp{version: version, commit: commit}, nil
}
