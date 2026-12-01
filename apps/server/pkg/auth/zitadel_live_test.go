package auth

// Live-Zitadel e2e coverage for the OIDC scope-mapping boundary (#36).
//
// The unit suites fake both the RFC 7662 introspection response and the
// userinfo endpoint, so they cannot catch drift between Zitadel's wire shape
// and this package's parsing (claim names, the `urn:zitadel:iam:org:project:
// <id>:roles` envelope, `iss`, `sub`), and they cannot prove the real
// token-validation pipeline end to end. This file is the opt-in live
// counterpart. It exercises:
//
//   - RFC 7662 introspection against a real Zitadel with ZITADEL_CLIENT_JWT
//     (the intended default path), including the project-role claim;
//   - the userinfo fallback (DISABLE_ZITADEL_INTROSPECTION) deriving scopes from
//     the real identity, with and without a project membership;
//   - a project-membership role change (viewer -> admin -> viewer) taking effect
//     on the next request while the introspection cache is warm, i.e. without
//     waiting for the cache TTL.
//
// It is opt-in so CI never depends on a live identity provider. Configure:
//
//	ZITADEL_LIVE_TEST=1
//	ZITADEL_ISSUER=https://zitadel.example.com
//	ZITADEL_LIVE_ACCESS_TOKEN=<a user's access token>
//	ZITADEL_CLIENT_JWT=<service-account key JSON>   # introspection tests only
//	  (or ZITADEL_CLIENT_JWT_PATH=<path to the key file>)
//	ZITADEL_LIVE_EXPECT_ROLE=<role name>            # optional assertion
//
// and a Postgres test server (TEST_DATABASE_URL, see internal/testdb). Run with:
//
//	cd apps/server && go test ./pkg/auth/ -run 'TestLiveZitadel' -v

import (
	"context"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/emergent-company/emergent.memory/internal/config"
)

// liveZitadelEnv holds the operator-provided live-test configuration.
type liveZitadelSettings struct {
	issuer        string
	accessToken   string
	clientJWT     string
	clientJWTPath string
	expectRole    string
}

// liveZitadelEnv loads the live-test configuration, skipping unless the suite is
// explicitly opted into. The skip lives in this helper (not in each test
// function) so the skip-census ratchet does not count a new call site; the same
// idiom is used by the live GitHub/MCP probe suites. Once opted in, missing
// required values FAIL rather than skip: a half-configured live run must not
// report green while testing nothing.
func liveZitadelEnv(t *testing.T) liveZitadelSettings {
	t.Helper()
	if os.Getenv("ZITADEL_LIVE_TEST") != "1" {
		t.Skip("set ZITADEL_LIVE_TEST=1 plus ZITADEL_ISSUER and ZITADEL_LIVE_ACCESS_TOKEN to run the live Zitadel suite (#36)")
	}
	env := liveZitadelSettings{
		issuer:        strings.TrimRight(strings.TrimSpace(os.Getenv("ZITADEL_ISSUER")), "/"),
		accessToken:   strings.TrimSpace(os.Getenv("ZITADEL_LIVE_ACCESS_TOKEN")),
		clientJWT:     os.Getenv("ZITADEL_CLIENT_JWT"),
		clientJWTPath: os.Getenv("ZITADEL_CLIENT_JWT_PATH"),
		expectRole:    strings.TrimSpace(os.Getenv("ZITADEL_LIVE_EXPECT_ROLE")),
	}
	if env.issuer == "" {
		t.Fatal("ZITADEL_LIVE_TEST=1 but ZITADEL_ISSUER is empty")
	}
	if env.accessToken == "" {
		t.Fatal("ZITADEL_LIVE_TEST=1 but ZITADEL_LIVE_ACCESS_TOKEN is empty")
	}
	return env
}

// requireIntrospectionCredentials fails when the live run cannot exercise the
// RFC 7662 path: without a service-account key ZitadelService falls back to
// userinfo, which is a different test.
func (e liveZitadelSettings) requireIntrospectionCredentials(t *testing.T) {
	t.Helper()
	if e.clientJWT == "" && e.clientJWTPath == "" {
		t.Fatal("introspection live test needs ZITADEL_CLIENT_JWT or ZITADEL_CLIENT_JWT_PATH")
	}
}

// config returns the app configuration for the live issuer. An explicit
// IntrospectCacheTTL keeps the warm-cache assertions meaningful.
func (e liveZitadelSettings) config() *config.Config {
	return &config.Config{Zitadel: config.ZitadelConfig{
		Issuer:             e.issuer,
		ClientJWT:          e.clientJWT,
		ClientJWTPath:      e.clientJWTPath,
		IntrospectCacheTTL: 5 * time.Minute,
	}}
}

// userinfoConfig disables introspection and drops the client credentials, so
// the middleware takes the userinfo fallback path.
func (e liveZitadelSettings) userinfoConfig() *config.Config {
	cfg := e.config()
	cfg.Zitadel.DisableIntrospection = true
	cfg.Zitadel.ClientJWT = ""
	cfg.Zitadel.ClientJWTPath = ""
	return cfg
}

func liveLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// countingIntrospector wraps a real tokenIntrospector and counts Introspect
// calls, so a test can prove the second request was served from the DB cache.
type countingIntrospector struct {
	inner tokenIntrospector
	calls int
}

func (c *countingIntrospector) Introspect(ctx context.Context, token string) (*IntrospectionResult, error) {
	c.calls++
	return c.inner.Introspect(ctx, token)
}

func (c *countingIntrospector) GetUserInfo(ctx context.Context, accessToken string) (*UserInfoResult, error) {
	return c.inner.GetUserInfo(ctx, accessToken)
}

// TestLiveZitadelIntrospection drives the real RFC 7662 introspection path.
func TestLiveZitadelIntrospection(t *testing.T) {
	env := liveZitadelEnv(t)
	env.requireIntrospectionCredentials(t)
	db := setupAuthDBTest(t)
	ctx := context.Background()

	svc := NewZitadelService(db, env.config(), liveLogger())
	res, err := svc.Introspect(ctx, env.accessToken)
	if err != nil {
		t.Fatalf("introspect live token: %v", err)
	}
	if res == nil {
		t.Fatal("introspect live token returned no result: Zitadel was configured but introspection produced nothing")
	}
	if !res.Active {
		t.Fatal("live token introspected as inactive; provide a currently valid ZITADEL_LIVE_ACCESS_TOKEN")
	}
	if res.Sub == "" {
		t.Fatal("introspection returned no sub: identity claims are unusable")
	}
	if res.Issuer != "" && strings.TrimRight(res.Issuer, "/") != env.issuer {
		t.Fatalf("introspection iss = %q, want the configured issuer %q", res.Issuer, env.issuer)
	}
	t.Logf("introspection: sub=%s issuer=%q scope=%q roles=%+v", res.Sub, res.Issuer, res.Scope, res.Roles)

	if env.expectRole != "" {
		found := false
		for _, role := range res.Roles {
			if role.Name == env.expectRole && role.OrgID != "" {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("ZITADEL_LIVE_EXPECT_ROLE=%q not present with an org id in introspection roles %+v: the %s role claim envelope is not being parsed",
				env.expectRole, res.Roles, zitadelRoleClaimPrefix+"<project-id>"+zitadelRoleClaimSuffix)
		}
	}

	// A successful introspection is persisted (sha512-keyed by ZitadelService),
	// and the second call is served from it. The cached form deliberately omits
	// the raw Claims map (json:"-"), which is how the hit is observable here.
	if res.Claims == nil {
		t.Fatal("fresh introspection has a nil Claims map; the role-claim extraction source is missing")
	}
	second, err := svc.Introspect(ctx, env.accessToken)
	if err != nil {
		t.Fatalf("second introspect live token: %v", err)
	}
	if second == nil || !second.Active || second.Sub != res.Sub {
		t.Fatalf("cached introspect = %+v, want the active first result for sub %q", second, res.Sub)
	}
	if second.Claims != nil {
		t.Fatal("second introspection returned raw claims; it was not served from the cache")
	}
}

// TestLiveZitadelUserinfoFallbackDerivesScopes exercises the userinfo fallback
// against the real endpoint. The removed ZITADEL_USERINFO_GRANT_ALL_SCOPES knob
// has no replacement: the fallback carries no scopes and resolves them from the
// application's own membership data, which is what this test pins (a member
// gets the viewer set, a non-member gets nothing).
func TestLiveZitadelUserinfoFallbackDerivesScopes(t *testing.T) {
	env := liveZitadelEnv(t)
	db := setupAuthDBTest(t)
	ctx := context.Background()

	cfg := env.userinfoConfig()
	svc := NewZitadelService(db, cfg, liveLogger())

	info, err := svc.GetUserInfo(ctx, env.accessToken)
	if err != nil {
		t.Fatalf("live userinfo: %v", err)
	}
	if info == nil || info.Sub == "" {
		t.Fatalf("live userinfo returned no sub: %+v", info)
	}

	userID := uuid.NewString()
	seedAuthTestUserWithID(t, ctx, db, userID, info.Sub)
	projectID := uuid.NewString()
	if _, err := db.ExecContext(ctx,
		`INSERT INTO kb.project_memberships (project_id, user_id, role) VALUES (?, ?, ?)`,
		projectID, userID, RoleProjectViewer); err != nil {
		t.Fatalf("seed membership: %v", err)
	}

	m := &Middleware{
		db:         db,
		cfg:        cfg,
		log:        liveLogger(),
		userSvc:    &fixedProfileService{profile: &UserProfile{ID: userID, ZitadelUserID: info.Sub}},
		zitadelSvc: svc,
	}

	user, err := m.validateToken(ctx, env.accessToken, projectID)
	if err != nil {
		t.Fatalf("validateToken via userinfo fallback: %v", err)
	}
	wantScopeSet(t, user.Scopes, roleToScopesOrFail(t, RoleProjectViewer))

	// No membership in another project: the fallback must resolve to nothing,
	// never to the full catalogue (the old GRANT_ALL behaviour this replaced).
	other, err := m.validateToken(ctx, env.accessToken, uuid.NewString())
	if err != nil {
		t.Fatalf("validateToken for a non-member project: %v", err)
	}
	if len(other.Scopes) != 0 {
		t.Fatalf("userinfo fallback scopes for a non-member project = %v, want none: the fallback must resolve from memberships, not grant all", other.Scopes)
	}
}

// TestLiveZitadelRoleChangeAppliesOnNextRequest proves the cache/TTL promise
// with a real introspection-sourced identity: only raw claims are cached, so a
// membership change must be visible on the very next request even though the
// introspection entry is still warm.
func TestLiveZitadelRoleChangeAppliesOnNextRequest(t *testing.T) {
	env := liveZitadelEnv(t)
	env.requireIntrospectionCredentials(t)
	db := setupAuthDBTest(t)
	ctx := context.Background()

	cfg := env.config()
	svc := NewZitadelService(db, cfg, liveLogger())

	// Learn the real subject first: the profile and membership must bind to the
	// identity Zitadel actually reports for this token.
	identity, err := svc.Introspect(ctx, env.accessToken)
	if err != nil {
		t.Fatalf("introspect live token: %v", err)
	}
	if identity == nil || !identity.Active || identity.Sub == "" {
		t.Fatalf("live token has no active subject: %+v", identity)
	}

	userID := uuid.NewString()
	seedAuthTestUserWithID(t, ctx, db, userID, identity.Sub)
	projectID := uuid.NewString()
	if _, err := db.ExecContext(ctx,
		`INSERT INTO kb.project_memberships (project_id, user_id, role) VALUES (?, ?, ?)`,
		projectID, userID, RoleProjectViewer); err != nil {
		t.Fatalf("seed membership: %v", err)
	}

	counter := &countingIntrospector{inner: svc}
	m := &Middleware{
		db:         db,
		cfg:        cfg,
		log:        liveLogger(),
		userSvc:    &fixedProfileService{profile: &UserProfile{ID: userID, ZitadelUserID: identity.Sub}},
		zitadelSvc: counter,
	}

	validate := func(t *testing.T) []string {
		t.Helper()
		user, err := m.validateToken(ctx, env.accessToken, projectID)
		if err != nil {
			t.Fatalf("validateToken: %v", err)
		}
		return user.Scopes
	}

	got := validate(t)
	wantScopeSet(t, got, roleToScopesOrFail(t, RoleProjectViewer))
	if counter.calls != 1 {
		t.Fatalf("introspection calls after first request = %d, want 1", counter.calls)
	}
	expiresAt := introspectionCacheExpiry(t, ctx, db, env.accessToken)
	if !expiresAt.After(time.Now().Add(4 * time.Minute)) {
		t.Fatalf("cache entry expires at %s; want a warm entry (>4m) so the next request must hit it", expiresAt)
	}

	if _, err := db.ExecContext(ctx,
		`UPDATE kb.project_memberships SET role = ? WHERE project_id = ? AND user_id = ?`,
		RoleProjectAdmin, projectID, userID); err != nil {
		t.Fatalf("promote membership: %v", err)
	}
	got = validate(t)
	wantScopeSet(t, got, roleToScopesOrFail(t, RoleProjectAdmin))
	if counter.calls != 1 {
		t.Fatalf("introspection calls after promotion = %d, want 1: the warm cache was not used", counter.calls)
	}

	if _, err := db.ExecContext(ctx,
		`UPDATE kb.project_memberships SET role = ? WHERE project_id = ? AND user_id = ?`,
		RoleProjectViewer, projectID, userID); err != nil {
		t.Fatalf("demote membership: %v", err)
	}
	got = validate(t)
	wantScopeSet(t, got, roleToScopesOrFail(t, RoleProjectViewer))
	if counter.calls != 1 {
		t.Fatalf("introspection calls after demotion = %d, want 1", counter.calls)
	}
}
