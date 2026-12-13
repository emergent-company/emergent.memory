package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/labstack/echo/v4"
)

// --- helpers shared by the web-auth tests ---

// testSessionClaims returns valid session claims (future expiry).
func testSessionClaims() sessionClaims {
	return sessionClaims{
		AccessToken:     "at-session",
		RefreshToken:    "rt-session",
		ActiveProjectID: "proj-sess",
		OrgID:           "org-sess",
		ExpiresAt:       time.Now().Add(time.Hour).Unix(),
	}
}

// addSessionCookie signs claims into the memory_session cookie on a request.
func addSessionCookie(t *testing.T, req *http.Request, secret string, claims sessionClaims) {
	t.Helper()
	val, err := issueSession(secret, claims, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: val, Path: "/"})
}

// findCookie returns a Set-Cookie from the recorder by name, or nil.
func findCookie(rec *httptest.ResponseRecorder, name string) *http.Cookie {
	for _, ck := range rec.Result().Cookies() {
		if ck.Name == name {
			return ck
		}
	}
	return nil
}

// cookieHeader builds the "Cookie: name=value" request header value.
func cookieHeader(name, value string) string { return name + "=" + value }

// sessionServer mirrors main.go's session-mode wiring: the authDispatch
// middleware, public auth routes, a small /api group, and a UI route.
func sessionServer(s *Server) *echo.Echo {
	e := echo.New()
	e.Use(s.authDispatch)
	e.GET("/auth/login", s.authLogin)
	e.GET("/auth/start", s.authStart)
	e.GET("/auth/add", s.authAdd)
	e.GET("/auth/callback", s.authCallback)
	e.POST("/auth/logout", s.authLogout)
	e.POST("/auth/switch", s.authSwitch)
	api := e.Group("/api")
	api.GET("/health", s.health)
	api.GET("/agents", s.listAgents)
	api.GET("/orgs", s.listOrgs)
	api.POST("/orgs", s.createOrg)
	api.GET("/projects", s.listProjects)
	api.POST("/projects", s.createProject)
	api.POST("/projects/:id/activate", s.activateProject)
	api.GET("/members", s.listMembers)
	api.DELETE("/members/:userId", s.removeMember)
	api.GET("/invites", s.listInvites)
	api.POST("/invites", s.createInvite)
	api.GET("/invites/pending", s.listPendingInvites)
	api.POST("/invites/accept", s.acceptInvite)
	api.POST("/invites/:id/decline", s.declineInvite)
	api.DELETE("/invites/:id", s.cancelInvite)
	api.GET("/users/search", s.searchUsers)
	api.GET("/user/profile", s.getProfile)
	api.PUT("/user/profile", s.updateProfile)
	e.GET("/", func(c echo.Context) error { return c.Redirect(http.StatusFound, "/agents") })
	e.GET("/agents", s.uiAgents)
	return e
}

func sessionCfg() Config {
	return Config{AuthMode: "session", SessionSecret: "test-secret"}
}

// TestSetSessionCookieMaxAgeDecoupled verifies the session cookie's browser
// lifetime no longer tracks the short-lived access token. With SessionMaxAge
// set, the cookie outlives the access token (so the refresh token survives and
// silently renews it); without it, it falls back to the access-token lifetime.
func TestSetSessionCookieMaxAgeDecoupled(t *testing.T) {
	claims := testSessionClaims() // ExpiresAt = now + 1h

	t.Run("configured max age", func(t *testing.T) {
		s := &Server{cfg: Config{AuthMode: "session", SessionSecret: "test-secret", SessionMaxAge: 30 * 24 * time.Hour}}
		e := echo.New()
		rec := httptest.NewRecorder()
		s.setSessionCookie(e.NewContext(httptest.NewRequest(http.MethodGet, "/", nil), rec), claims)

		ck := findCookie(rec, sessionCookieName)
		if ck == nil {
			t.Fatal("session cookie not set")
		}
		if ck.MaxAge != int((30 * 24 * time.Hour).Seconds()) {
			t.Errorf("MaxAge = %d, want 30 days (%d)", ck.MaxAge, int((30 * 24 * time.Hour).Seconds()))
		}
	})

	t.Run("zero max age falls back to access-token lifetime", func(t *testing.T) {
		s := &Server{cfg: Config{AuthMode: "session", SessionSecret: "test-secret"}}
		e := echo.New()
		rec := httptest.NewRecorder()
		s.setSessionCookie(e.NewContext(httptest.NewRequest(http.MethodGet, "/", nil), rec), claims)

		ck := findCookie(rec, sessionCookieName)
		if ck == nil {
			t.Fatal("session cookie not set")
		}
		if ck.MaxAge <= 0 || ck.MaxAge > int(time.Hour.Seconds()) {
			t.Errorf("MaxAge = %d, want within (0, 3600] (access-token lifetime)", ck.MaxAge)
		}
	})
}

// --- requireSession ---

func TestRequireSessionRedirectsWhenUnauthenticated(t *testing.T) {
	s := &Server{cfg: sessionCfg(), memory: &fakeMemory{}}
	e := echo.New()
	e.GET("/protected", func(c echo.Context) error { return c.String(http.StatusOK, "ok") }, s.requireSession)

	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/protected", nil))
	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d, want 302", rec.Code)
	}
	if loc := rec.Header().Get("Location"); loc != "/auth/login" {
		t.Errorf("Location = %q, want /auth/login", loc)
	}
}

func TestRequireSessionServesAndAttachesContext(t *testing.T) {
	s := &Server{cfg: sessionCfg(), memory: &fakeMemory{}}
	e := echo.New()
	e.GET("/protected", func(c echo.Context) error {
		sc, ok := sessionContextFrom(c.Request().Context())
		if !ok {
			return c.String(http.StatusInternalServerError, "no session context")
		}
		return c.JSON(http.StatusOK, map[string]string{"token": sc.Token, "project": sc.ProjectID, "org": sc.OrgID})
	}, s.requireSession)

	req := httptest.NewRequest(http.MethodGet, "/protected", nil)
	addSessionCookie(t, req, "test-secret", testSessionClaims())
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	var got map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got["token"] != "at-session" || got["project"] != "proj-sess" || got["org"] != "org-sess" {
		t.Errorf("session context = %+v", got)
	}
}

func TestRequireSessionTamperedCookieRedirects(t *testing.T) {
	s := &Server{cfg: sessionCfg(), memory: &fakeMemory{}}
	e := echo.New()
	e.GET("/protected", func(c echo.Context) error { return c.String(http.StatusOK, "ok") }, s.requireSession)

	// Flip a byte in the signature segment: valid b64 shape, wrong signature.
	val, err := issueSession("test-secret", testSessionClaims(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	tampered := mutateB64(val, 1)
	req := httptest.NewRequest(http.MethodGet, "/protected", nil)
	req.Header.Set("Cookie", cookieHeader(sessionCookieName, tampered))
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d, want 302", rec.Code)
	}
	if ck := findCookie(rec, sessionCookieName); ck == nil || ck.MaxAge >= 0 {
		t.Errorf("tampered session cookie should be cleared, got %+v", ck)
	}
}

// --- authLogin (sign-in entry point) ---

// TestAuthLoginRedirectsStraightToOIDC asserts /auth/login no longer renders an
// interstitial in session mode: it 302s into the OIDC redirect, carrying a
// post-login return path when one was supplied, and dropping one that is not a
// local path.
func TestAuthLoginRedirectsStraightToOIDC(t *testing.T) {
	cases := []struct{ name, target, want string }{
		{"no return path", "/auth/login", "/auth/start"},
		{"local return path forwarded", "/auth/login?return_to=%2Fagents", "/auth/start?return_to=%2Fagents"},
		{"absolute return path dropped", "/auth/login?return_to=https%3A%2F%2Fevil.example", "/auth/start"},
		{"auth route return path dropped", "/auth/login?return_to=%2Fauth%2Flogout", "/auth/start"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := &Server{cfg: sessionCfg(), memory: &fakeMemory{}}
			e := echo.New()
			e.GET("/auth/login", s.authLogin)

			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.target, nil))

			if rec.Code != http.StatusFound {
				t.Fatalf("status = %d, want 302", rec.Code)
			}
			if loc := rec.Header().Get("Location"); loc != tc.want {
				t.Errorf("Location = %q, want %q", loc, tc.want)
			}
		})
	}
}

// TestAuthLoginManualRendersCard asserts the manual fallback still renders the
// standalone card, so a user whose automatic redirect keeps failing has a
// deliberate retry surface (/auth/login?manual=1, linked from the error page).
func TestAuthLoginManualRendersCard(t *testing.T) {
	s := &Server{cfg: sessionCfg(), memory: &fakeMemory{}}
	e := echo.New()
	e.GET("/auth/login", s.authLogin)

	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/auth/login?manual=1", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "Sign in to Memory") {
		t.Error("manual sign-in page did not render the sign-in card")
	}
	if !strings.Contains(body, `href="/auth/start"`) {
		t.Error("manual sign-in page lost its /auth/start action")
	}
}

// TestAuthLoginHTMXUsesRedirectHeader asserts an htmx request is not answered
// with a 302: /auth/login→/auth/start→IdP is cross-origin, so a followed
// redirect reaches htmx as a CORS/network error and its swap guard never runs.
// HX-Redirect (200) makes htmx do a full-page navigation instead, so an
// in-place request whose session expired still lands on the sign-in page.
func TestAuthLoginHTMXUsesRedirectHeader(t *testing.T) {
	s := &Server{cfg: sessionCfg(), memory: &fakeMemory{}}
	e := echo.New()
	e.GET("/auth/login", s.authLogin)

	req := httptest.NewRequest(http.MethodGet, "/auth/login?return_to=%2Fagents", nil)
	req.Header.Set("HX-Request", "true")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (HX-Redirect, not a 302)", rec.Code)
	}
	if loc := rec.Header().Get("Location"); loc != "" {
		t.Errorf("Location = %q, want empty for an htmx request", loc)
	}
	if got := rec.Header().Get("HX-Redirect"); got != "/auth/start?return_to=%2Fagents" {
		t.Errorf("HX-Redirect = %q, want /auth/start?return_to=%%2Fagents", got)
	}
}

// TestOIDCErrorPageOffersBothRetries asserts the failure page links to a direct
// retry (/auth/start) and the manual fallback (?manual=1), and that the message
// stays HTML-escaped.
func TestOIDCErrorPageOffersBothRetries(t *testing.T) {
	e := echo.New()
	rec := httptest.NewRecorder()
	c := e.NewContext(httptest.NewRequest(http.MethodGet, "/auth/callback", nil), rec)

	if err := oidcErrorPage(c, http.StatusBadRequest, `<script>"boom"</script>`); err != nil {
		t.Fatal(err)
	}
	body := rec.Body.String()
	for _, want := range []string{
		`href="/auth/start"`,
		`href="/auth/login?manual=1"`,
		"&lt;script&gt;",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("error page missing %q", want)
		}
	}
	if strings.Contains(body, "<script>") {
		t.Error("error page did not escape the message")
	}
}

// requireSession is a no-op outside session mode (dev UI stays open).
func TestRequireSessionDevModeOpen(t *testing.T) {
	for _, mode := range []string{"", "dev"} {
		s := &Server{cfg: Config{AuthMode: mode}, memory: &fakeMemory{}}
		e := echo.New()
		e.GET("/protected", func(c echo.Context) error { return c.String(http.StatusOK, "ok") }, s.requireSession)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/protected", nil))
		if rec.Code != http.StatusOK {
			t.Errorf("AuthMode %q: status = %d, want 200 (UI open)", mode, rec.Code)
		}
	}
}

// --- requireSessionOrKey ---

func TestRequireSessionOrKey401WithoutSessionOrKey(t *testing.T) {
	s := &Server{cfg: sessionCfg(), memory: &fakeMemory{}}
	e := echo.New()
	e.GET("/api/ping", func(c echo.Context) error { return c.String(http.StatusOK, "ok") }, s.requireSessionOrKey)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/ping", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `"error"`) {
		t.Errorf("body = %s, want JSON error", rec.Body.String())
	}
}

// TestRequireSessionOrKeyRejectsAPIKey guards the removal of the session-less
// X-API-Key path: a valid admin key can no longer reach /api/* without a
// session, and the 401 names the removal instead of proxying an empty bearer.
func TestRequireSessionOrKeyRejectsAPIKey(t *testing.T) {
	s := &Server{cfg: func() Config { c := sessionCfg(); c.ClientAPIKey = "admin-secret"; return c }(), memory: &fakeMemory{}}
	e := echo.New()
	e.GET("/api/ping", func(c echo.Context) error { return c.String(http.StatusOK, "ok") }, s.requireSessionOrKey)
	req := httptest.NewRequest(http.MethodGet, "/api/ping", nil)
	req.Header.Set("X-API-Key", "admin-secret")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401 (X-API-Key no longer accepted)", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "session_required") {
		t.Errorf("body = %s, want session_required reason", rec.Body.String())
	}
}

func TestRequireSessionOrKeyServesWithSession(t *testing.T) {
	s := &Server{cfg: sessionCfg(), memory: &fakeMemory{}}
	e := echo.New()
	e.GET("/api/ping", func(c echo.Context) error {
		sc, ok := sessionContextFrom(c.Request().Context())
		if !ok {
			return c.String(http.StatusInternalServerError, "no session context")
		}
		return c.JSON(http.StatusOK, map[string]string{"token": sc.Token})
	}, s.requireSessionOrKey)
	req := httptest.NewRequest(http.MethodGet, "/api/ping", nil)
	addSessionCookie(t, req, "test-secret", testSessionClaims())
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (valid session)", rec.Code)
	}
	var got map[string]string
	_ = json.Unmarshal(rec.Body.Bytes(), &got)
	if got["token"] != "at-session" {
		t.Errorf("token = %q, want at-session (session context attached)", got["token"])
	}
}

// TestRequireSessionOrKeyInvalidSessionNoKeyFallback guards that a tampered
// session is not rescued by a valid key now that the key path is removed.
func TestRequireSessionOrKeyInvalidSessionNoKeyFallback(t *testing.T) {
	s := &Server{cfg: func() Config { c := sessionCfg(); c.ClientAPIKey = "admin-secret"; return c }(), memory: &fakeMemory{}}
	e := echo.New()
	e.GET("/api/ping", func(c echo.Context) error { return c.String(http.StatusOK, "ok") }, s.requireSessionOrKey)
	// Tampered session + valid key → still rejected (key path removed).
	req := httptest.NewRequest(http.MethodGet, "/api/ping", nil)
	req.Header.Set("Cookie", cookieHeader(sessionCookieName, "tampered.value"))
	req.Header.Set("X-API-Key", "admin-secret")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401 (key fallback removed)", rec.Code)
	}
}

// refreshProvider starts a fake ZITADEL (discovery + token endpoint) whose
// refresh-grant answer is written by answer, and returns the session config that
// points at it. The issuer is the unique httptest URL, so the discovery cache
// cannot leak between test cases.
func refreshProvider(t *testing.T, answer func(w http.ResponseWriter)) Config {
	t.Helper()
	var ts *httptest.Server
	ts = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"authorization_endpoint":%q,"token_endpoint":%q}`,
				ts.URL+"/authorize", ts.URL+"/token")
		case "/token":
			answer(w)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(ts.Close)
	return Config{
		AuthMode:        "session",
		SessionSecret:   "test-secret",
		ZitadelIssuer:   ts.URL,
		ZitadelClientID: "cid",
	}
}

// refusedProvider returns a session config whose issuer host refuses
// connections: the listener was closed before use, so discovery fails at the
// transport layer exactly as it does during an auth-provider outage.
func refusedProvider(t *testing.T) Config {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	dead := ts.URL
	ts.Close()
	return Config{
		AuthMode:        "session",
		SessionSecret:   "test-secret",
		ZitadelIssuer:   dead,
		ZitadelClientID: "cid",
	}
}

// expiredSessionRequest attaches an authentic session cookie whose access token
// has already expired and whose refresh token the provider will be asked to
// spend: the shape every requireSession/requireSessionOrKey refresh failure
// starts from.
func expiredSessionRequest(t *testing.T, req *http.Request, issuer string) {
	t.Helper()
	dead := testSessionClaims()
	dead.Issuer = issuer
	dead.ExpiresAt = time.Now().Add(-time.Hour).Unix()
	addSessionCookie(t, req, "test-secret", dead)
}

// sessionMiddlewareEcho wires both session middlewares on one server: /api/ping
// goes through requireSessionOrKey, /protected through requireSession.
func sessionMiddlewareEcho(s *Server) *echo.Echo {
	e := echo.New()
	e.GET("/api/ping", func(c echo.Context) error { return c.String(http.StatusOK, "ok") }, s.requireSessionOrKey)
	e.GET("/protected", func(c echo.Context) error { return c.String(http.StatusOK, "ok") }, s.requireSession)
	return e
}

// TestRequireSessionOrKeyClearsUnrecoverableSessionCookie covers #753: an
// authentic session cookie whose access token has expired and whose refresh
// token the provider refuses with invalid_grant is unrecoverable. requireSession
// already cleared such a cookie; requireSessionOrKey — the middleware in front
// of every /api route — used to fall through to the device-credential path and
// return its 401 with the dead cookie still set, so the browser re-presented it
// on every request and each one retried a refresh that can never succeed.
func TestRequireSessionOrKeyClearsUnrecoverableSessionCookie(t *testing.T) {
	cfg := refreshProvider(t, func(w http.ResponseWriter) {
		// The refresh token is spent/revoked: the grant is permanently invalid.
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":"invalid_grant"}`)
	})
	s := &Server{cfg: cfg, memory: &fakeMemory{}}
	e := sessionMiddlewareEcho(s)

	req := httptest.NewRequest(http.MethodGet, "/api/ping", nil)
	expiredSessionRequest(t, req, cfg.ZitadelIssuer)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401 (the session is unrecoverable)", rec.Code)
	}
	ck := findCookie(rec, sessionCookieName)
	if ck == nil {
		t.Fatal("a 401 for an unrecoverable session must carry a clearing Set-Cookie")
	}
	if ck.Value != "" || ck.MaxAge >= 0 {
		t.Errorf("session cookie was not cleared: value = %q, MaxAge = %d", ck.Value, ck.MaxAge)
	}

	// A request that never presented a session cookie has nothing to clear, so
	// the 401 must not invent a Set-Cookie for it.
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/ping", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status without a cookie = %d, want 401", rec.Code)
	}
	if ck := findCookie(rec, sessionCookieName); ck != nil {
		t.Errorf("a request with no session cookie must not emit a clearing Set-Cookie, got %+v", ck)
	}
}

// TestRequireSessionOrKeyClearsTamperedCookie pins the other permanent shape: a
// cookie whose signature no longer verifies can never be revived, so the /api
// 401 clears it (the UI middleware already did).
func TestRequireSessionOrKeyClearsTamperedCookie(t *testing.T) {
	s := &Server{cfg: sessionCfg(), memory: &fakeMemory{}}
	e := sessionMiddlewareEcho(s)

	req := httptest.NewRequest(http.MethodGet, "/api/ping", nil)
	req.Header.Set("Cookie", cookieHeader(sessionCookieName, "tampered.value"))
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rec.Code)
	}
	if ck := findCookie(rec, sessionCookieName); ck == nil || ck.Value != "" || ck.MaxAge >= 0 {
		t.Errorf("a tampered session cookie must be cleared, got %+v", ck)
	}
}

// TestTransientRefreshFailureKeepsSessionCookie is the other half of #753's
// review: a provider blip — a 5xx, a 4xx that is not a grant rejection, a refused
// connection — must NOT clear the cookie. Before the typed rejection, every
// ensureFreshSession error that was not http.ErrNoCookie cleared it, so an
// outage logged a healthy user out of every /api route.
func TestTransientRefreshFailureKeepsSessionCookie(t *testing.T) {
	cases := []struct {
		name string
		cfg  func(*testing.T) Config
	}{
		{"provider 5xx", func(t *testing.T) Config {
			return refreshProvider(t, func(w http.ResponseWriter) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadGateway)
				_, _ = io.WriteString(w, `{"error":"server_error"}`)
			})
		}},
		{"provider 429", func(t *testing.T) Config {
			return refreshProvider(t, func(w http.ResponseWriter) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, `{"error":"rate_limited"}`)
			})
		}},
		// A timeout shares this branch: httpClient.Do returns the error, not a
		// response, so no status or error code exists to classify.
		{"connection refused", refusedProvider},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := tc.cfg(t)
			s := &Server{cfg: cfg, memory: &fakeMemory{}}
			e := sessionMiddlewareEcho(s)

			// The /api route fails closed with the device-credential 401, but the
			// cookie survives for the next attempt.
			req := httptest.NewRequest(http.MethodGet, "/api/ping", nil)
			expiredSessionRequest(t, req, cfg.ZitadelIssuer)
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, req)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("/api status = %d, want 401", rec.Code)
			}
			if ck := findCookie(rec, sessionCookieName); ck != nil {
				t.Errorf("a transient refresh failure (%s) must not clear the session cookie, got %+v", tc.name, ck)
			}

			// The UI route redirects for this request, and must keep the cookie
			// so a later successful refresh restores the session.
			req = httptest.NewRequest(http.MethodGet, "/protected", nil)
			expiredSessionRequest(t, req, cfg.ZitadelIssuer)
			rec = httptest.NewRecorder()
			e.ServeHTTP(rec, req)
			if rec.Code != http.StatusFound {
				t.Fatalf("UI status = %d, want 302", rec.Code)
			}
			if ck := findCookie(rec, sessionCookieName); ck != nil {
				t.Errorf("a transient refresh failure (%s) must not clear the UI session cookie, got %+v", tc.name, ck)
			}
		})
	}
}

// TestTokenGrantRejectionClassification pins the boundary itself: only a 4xx
// carrying a permanent OAuth error code is a dead session. A 5xx is never one,
// even with a misleading body, and neither is a 4xx that means "try later".
func TestTokenGrantRejectionClassification(t *testing.T) {
	cases := []struct {
		name   string
		status int
		code   string
		dead   bool
	}{
		{"invalid_grant", 400, "invalid_grant", true},
		{"unauthorized_client", 401, "unauthorized_client", true},
		{"invalid_request", 400, "invalid_request", false},
		{"invalid_scope", 400, "invalid_scope", false},
		{"429 rate limited", 429, "", false},
		{"500 with a grant code", 500, "invalid_grant", false},
		{"503 provider outage", 503, "server_error", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rejected := &tokenGrantRejectedError{Status: tc.status, Code: tc.code}
			if got := rejected.dead(); got != tc.dead {
				t.Errorf("%d %q: dead() = %v, want %v", tc.status, tc.code, got, tc.dead)
			}
		})
	}
}

// In dev mode requireSessionOrKey behaves exactly like requireClientKey.
func TestRequireSessionOrKeyDevModeKeyGated(t *testing.T) {
	for _, mode := range []string{"", "dev"} {
		s := &Server{cfg: Config{AuthMode: mode, ClientAPIKey: "admin-secret"}, memory: &fakeMemory{}}
		e := echo.New()
		e.GET("/api/ping", func(c echo.Context) error { return c.String(http.StatusOK, "ok") }, s.requireSessionOrKey)

		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/ping", nil))
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("AuthMode %q no key: status = %d, want 401", mode, rec.Code)
		}

		req := httptest.NewRequest(http.MethodGet, "/api/ping", nil)
		req.Header.Set("X-API-Key", "admin-secret")
		rec = httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Errorf("AuthMode %q with key: status = %d, want 200", mode, rec.Code)
		}
	}
}

// --- authDispatch (session mode) ---

func TestDispatchSessionModeMatrix(t *testing.T) {
	s := &Server{cfg: sessionCfg(), memory: &fakeMemory{}}
	e := sessionServer(s)

	// Public: /api/health needs no auth.
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/health", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/api/health = %d, want 200 (public)", rec.Code)
	}

	// UI route without a session → 302 to login.
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/agents", nil))
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/auth/login" {
		t.Fatalf("/agents without session = %d (Location %q), want 302 /auth/login", rec.Code, rec.Header().Get("Location"))
	}

	// UI route with a session → 200.
	req := httptest.NewRequest(http.MethodGet, "/agents", nil)
	addSessionCookie(t, req, "test-secret", testSessionClaims())
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("/agents with session = %d, want 200", rec.Code)
	}

	// /api route without session or key → 401 JSON.
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/agents", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("/api/agents without auth = %d, want 401", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `"error"`) {
		t.Errorf("/api/agents body = %s", rec.Body.String())
	}

	// /api route with a valid X-API-Key but no session → 401 (key path removed).
	s2 := &Server{cfg: func() Config { c := sessionCfg(); c.ClientAPIKey = "admin-secret"; return c }(), memory: &fakeMemory{}}
	e2 := sessionServer(s2)
	req = httptest.NewRequest(http.MethodGet, "/api/agents", nil)
	req.Header.Set("X-API-Key", "admin-secret")
	rec = httptest.NewRecorder()
	e2.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("/api/agents with key = %d, want 401 (session-less key path removed)", rec.Code)
	}

	// /api route with a valid session → 200.
	req = httptest.NewRequest(http.MethodGet, "/api/agents", nil)
	addSessionCookie(t, req, "test-secret", testSessionClaims())
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("/api/agents with session = %d, want 200", rec.Code)
	}
}

// --- authDispatch (dev mode preserves today's behavior) ---

func TestDispatchDevModePreservesBehavior(t *testing.T) {
	// TOKEN_API_KEY configured: /api/* (except /api/setup) key-gated, UI open.
	s := &Server{cfg: Config{ClientAPIKey: "admin-secret"}, memory: &fakeMemory{}}
	e := sessionServer(s)

	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/agents", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("dev /api/agents no key = %d, want 401", rec.Code)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/agents", nil)
	req.Header.Set("X-API-Key", "admin-secret")
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("dev /api/agents with key = %d, want 200", rec.Code)
	}

	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/agents", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("dev /agents (no session) = %d, want 200 (UI open)", rec.Code)
	}

	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/health", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("dev /api/health no key = %d, want 401 (key-gated like today)", rec.Code)
	}
}

func TestDispatchDevModeOpenWhenNoKeyConfigured(t *testing.T) {
	s := &Server{cfg: Config{}, memory: &fakeMemory{}} // AuthMode "" == dev, no TOKEN_API_KEY
	e := sessionServer(s)

	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/agents", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/api/agents = %d, want 200 (open in dev without key)", rec.Code)
	}
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/agents", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/agents = %d, want 200", rec.Code)
	}
}

// --- logout ---

func TestAuthLogoutClearsSession(t *testing.T) {
	s := &Server{cfg: sessionCfg(), memory: &fakeMemory{}}
	e := sessionServer(s)

	req := httptest.NewRequest(http.MethodPost, "/auth/logout", nil)
	addSessionCookie(t, req, "test-secret", testSessionClaims())
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	if got, want := rec.Header().Get("Location"), "/auth/login?manual=1"; rec.Code != http.StatusFound || got != want {
		t.Fatalf("logout = %d (Location %q), want 302 %s (#2107: no bounce back into the IdP)", rec.Code, got, want)
	}
	if ck := findCookie(rec, sessionCookieName); ck == nil || ck.MaxAge >= 0 {
		t.Errorf("session cookie should be cleared on logout, got %+v", ck)
	}
	if ck := findCookie(rec, oauthStateCookieName); ck == nil || ck.MaxAge >= 0 {
		t.Errorf("oauth cookie should be cleared on logout, got %+v", ck)
	}
}
