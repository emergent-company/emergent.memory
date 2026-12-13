package cmd

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/emergent-company/emergent.memory/apps/cli/internal/testutil"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Project token values are bearer-equivalent. #2032: `tokens list` fetched
// every project token by ID and printed the decrypted value. The listing must
// show the prefix only; revealing a value needs `tokens get <id>
// --show-secret`. The sentinels below are deliberately low-entropy and
// obviously fake; .gitleaks.toml scans this repo.
const (
	tokensTestProjectID = "33333333-3333-3333-3333-333333333333"
	tokensTestActiveID  = "11111111-1111-1111-1111-111111111111"
	tokensTestRevokedID = "22222222-2222-2222-2222-222222222222"

	tokensTestActivePrefix  = "emt_active-do-not-use"
	tokensTestRevokedPrefix = "emt_revoked-do-not-use"
	tokensTestFullSecret    = "emt_active-do-not-use-0123456789abcdef"
)

type tokensTestServer struct {
	getCalls atomic.Int32
}

// newTokensTestServer serves one active and one revoked project token, and a
// per-token GET that returns the full plaintext value. Listing must never reach
// the GET route.
func newTokensTestServer(t *testing.T) *tokensTestServer {
	t.Helper()

	ts := &tokensTestServer{}
	listToken := func(id, name, prefix string, revoked bool) map[string]any {
		return map[string]any{
			"id":          id,
			"name":        name,
			"tokenPrefix": prefix,
			"scopes":      []string{"graph:read"},
			"createdAt":   "2026-12-01T00:00:00Z",
			"isRevoked":   revoked,
		}
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/api/projects/"+tokensTestProjectID+"/tokens", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"tokens": []map[string]any{
				listToken(tokensTestActiveID, "active", tokensTestActivePrefix, false),
				listToken(tokensTestRevokedID, "revoked", tokensTestRevokedPrefix, true),
			},
			"total": 2,
		})
	})
	mux.HandleFunc("/api/projects/"+tokensTestProjectID+"/tokens/", func(w http.ResponseWriter, r *http.Request) {
		ts.getCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":          tokensTestActiveID,
			"name":        "active",
			"tokenPrefix": tokensTestActivePrefix,
			"token":       tokensTestFullSecret,
			"scopes":      []string{"graph:read"},
			"createdAt":   "2026-12-01T00:00:00Z",
			"isRevoked":   false,
		})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	t.Setenv("HOME", t.TempDir())
	t.Setenv("MEMORY_SERVER_URL", srv.URL)
	t.Setenv("MEMORY_PROJECT_TOKEN", "test-project-token-do-not-use-0000")
	t.Setenv("MEMORY_PROJECT_API_KEY", "")
	t.Setenv("MEMORY_ACCOUNT_API_KEY", "")
	t.Setenv("MEMORY_API_KEY", "")

	return ts
}

func captureTokensCmdOutput(t *testing.T, fn func() error) (string, error) {
	t.Helper()

	capture := testutil.CaptureOutput()
	err := fn()
	stdout, _, readErr := capture.Read()
	capture.Restore()
	require.NoError(t, readErr)
	return stdout, err
}

func restoreTokenListFlags(t *testing.T) {
	t.Helper()

	origProject, origLimit, origPage, origCompact := tokenProjectID, tokenListLimit, tokenListPage, compact
	origPrefix := tokenNamePrefix
	t.Cleanup(func() {
		tokenProjectID, tokenListLimit, tokenListPage, compact = origProject, origLimit, origPage, origCompact
		tokenNamePrefix = origPrefix
	})
}

// The old listing called APITokens.Get for every project token and printed the
// decrypted value on a `Token:` line (#2032).
func TestTokensListProjectPrintsPrefixOnly(t *testing.T) {
	ts := newTokensTestServer(t)
	restoreTokenListFlags(t)

	tokenProjectID = tokensTestProjectID
	tokenListLimit, tokenListPage = 0, 1
	tokenNamePrefix = ""

	cmd := &cobra.Command{Use: "list"}
	stdout, err := captureTokensCmdOutput(t, func() error { return runListTokens(cmd, nil) })
	require.NoError(t, err)

	// The prefix is enough to identify a token...
	assert.Contains(t, stdout, tokensTestActivePrefix)
	assert.Contains(t, stdout, tokensTestRevokedPrefix)
	// ...but no plaintext value is printed, and no per-token GET was made.
	assert.NotContains(t, stdout, tokensTestFullSecret)
	assert.NotContains(t, stdout, "Token:   ")
	assert.Zero(t, ts.getCalls.Load(), "listing must not fetch individual token values")

	// Revoked tokens are listed with a revocation marker; the list DTO carries
	// isRevoked, not revokedAt.
	assert.Contains(t, stdout, "Revoked: yes")

	// Compact output marks revoked tokens too.
	compact = true
	stdout, err = captureTokensCmdOutput(t, func() error { return runListTokens(cmd, nil) })
	require.NoError(t, err)
	assert.Contains(t, stdout, "revoked (revoked)")
	assert.NotContains(t, stdout, tokensTestFullSecret)
}

// `tokens get` no longer prints the value by default; --show-secret is the
// explicit opt-in.
func TestTokensGetHidesSecretUnlessShowSecret(t *testing.T) {
	newTokensTestServer(t)

	origProject, origShow := tokenProjectID, tokenGetShowSecret
	tokenProjectID = tokensTestProjectID
	t.Cleanup(func() {
		tokenProjectID, tokenGetShowSecret = origProject, origShow
	})

	cmd := &cobra.Command{Use: "get"}

	tokenGetShowSecret = false
	stdout, err := captureTokensCmdOutput(t, func() error {
		return runGetToken(cmd, []string{tokensTestActiveID})
	})
	require.NoError(t, err)
	assert.NotContains(t, stdout, tokensTestFullSecret, "the plaintext value must be hidden without --show-secret")
	assert.Contains(t, stdout, tokensTestActivePrefix)
	assert.Contains(t, stdout, "--show-secret", "the hidden output must say how to reveal it")

	tokenGetShowSecret = true
	stdout, err = captureTokensCmdOutput(t, func() error {
		return runGetToken(cmd, []string{tokensTestActiveID})
	})
	require.NoError(t, err)
	assert.Contains(t, stdout, tokensTestFullSecret, "--show-secret must print the value")
}

// Name resolution must treat isRevoked as revoked; revokedAt is absent from the
// list DTO, so the old check selected revoked tokens as if they were active.
func TestResolveTokenIDForProjectSkipsRevoked(t *testing.T) {
	newTokensTestServer(t)

	cmd := &cobra.Command{Use: "resolve"}
	c, err := getClient(cmd)
	require.NoError(t, err)

	_, err = resolveTokenIDForProject(context.Background(), c.SDK.APITokens, tokensTestProjectID, "revoked")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no active project token")

	id, err := resolveTokenIDForProject(context.Background(), c.SDK.APITokens, tokensTestProjectID, "active")
	require.NoError(t, err)
	assert.Equal(t, tokensTestActiveID, id)
}
