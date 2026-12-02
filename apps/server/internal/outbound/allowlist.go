package outbound

import (
	"fmt"
	"net/http"
	"strings"
	"time"
)

// NewAllowlistedClient returns a guarded client for a hop whose destination must
// stay on the operator allowlist and on https — not merely out of blocked
// address space.
//
// It is NewClientWithTransport with exactly one further condition, applied to
// every redirect hop after the shared guard has accepted it: the hop's scheme
// must be https, and its host must match pol.AllowedHosts. Nothing is relaxed —
// the pre-flight ValidateURL check, the dial-time address guard and the 5-hop
// cap are the shared ones, and a redirect into a blocked range is still refused
// by the shared guard first, before this condition is reached.
//
// Why this is one helper rather than a few lines at each call site: three hops
// make this decision — the skill-import archive fetch, the well-known discovery
// index, and the artifact fetch that follows the index (tasks 3.3/3.5) — and
// every hand-written copy was free to drift. One did: the index hop accepted a
// redirect from an allowlisted index to any public host over plain http, while
// its allowlisted sibling refused it. A caller-facing allowlist is only a bound
// if it holds on the redirect too, so the check belongs to the shared guard that
// already owns the redirect rule, with one test suite behind it.
//
// timeout bounds the whole request through http.Client.Timeout; a zero value
// installs no client-level deadline (the caller's context still applies). base
// is the seam NewClientWithTransport documents — cloned, never used as-is, and
// unable to widen the guard.
func NewAllowlistedClient(rawURL string, pol Policy, base *http.Transport, timeout time.Duration) *http.Client {
	c := NewClientWithTransport(rawURL, pol, base)
	c.Timeout = timeout

	guard := c.CheckRedirect
	c.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		// The shared rule first: chain cap and the blocked-address check. Its
		// refusal names the address it refused, which is what a caller needs to
		// tell an SSRF attempt from an ordinary misconfiguration.
		if guard != nil {
			if err := guard(req, via); err != nil {
				return err
			}
		}
		if !strings.EqualFold(req.URL.Scheme, "https") {
			return fmt.Errorf("refusing redirect to non-https scheme %q", req.URL.Scheme)
		}
		// HostAllowed is the same matching Policy.AllowedHosts applies at the
		// dial guard and at the caller's pre-flight check: case-insensitive,
		// exact host or a "*." subdomain suffix.
		if !HostAllowed(req.URL.Hostname(), pol.AllowedHosts) {
			return fmt.Errorf("refusing redirect to non-allowlisted host %q", req.URL.Host)
		}
		return nil
	}
	return c
}
