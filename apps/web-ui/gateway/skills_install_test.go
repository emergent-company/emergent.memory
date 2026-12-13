package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/labstack/echo/v4"
)

// --- client: the import bound (design D4) ---

// TestSkillImportTimeoutHeadroom pins the two numbers design D4 is about.
//
// memory bounds one import request at 90 s (skills.importRequestBudget) while
// its own tarball hop keeps a 60 s ceiling; the gateway therefore needs a
// client strictly above 90 s, and the shared 60 s client is exactly the number
// that guarantees a slow-but-successful install shows up as a client-side
// failure. The server's constant lives in another repository, so nothing but
// this test compares them: 90 is written here as a literal, with the server
// constant named, because importing across the repository boundary is not
// possible.
func TestSkillImportTimeoutHeadroom(t *testing.T) {
	const serverImportRequestBudget = 90 * time.Second

	m := NewMemoryClient("http://memory.invalid", "proj-1")
	if m.http.Timeout != memoryRequestTimeout {
		t.Errorf("shared client timeout = %v, want %v", m.http.Timeout, memoryRequestTimeout)
	}
	if m.importHTTP == nil {
		t.Fatal("import client is nil: an import would use the shared client")
	}
	if m.importHTTP == m.http {
		t.Fatal("import client is the shared client: an import would expire at the fetch bound")
	}
	if m.importHTTP.Timeout != memoryImportRequestTimeout {
		t.Errorf("import client timeout = %v, want %v", m.importHTTP.Timeout, memoryImportRequestTimeout)
	}
	if memoryImportRequestTimeout <= serverImportRequestBudget {
		t.Errorf("memoryImportRequestTimeout = %v, want more than the server's %v request budget; equality leaves no headroom",
			memoryImportRequestTimeout, serverImportRequestBudget)
	}
	if memoryImportRequestTimeout != 120*time.Second {
		t.Errorf("memoryImportRequestTimeout = %v, want 120s (design D4)", memoryImportRequestTimeout)
	}
}

// TestSkillImportDoesNotUseSharedClient proves the behaviour behind the numbers
// above: a plan succeeds when the shared client cannot complete a request at
// all, which can only be true if the import path selected its own client.
func TestSkillImportDoesNotUseSharedClient(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"plan":true,"source":{"kind":"github","identity":"github:a/b"},"commit":"c0ffee","scope":{"kind":"org","id":"o1","derived":true},"candidates":[]}`)
	}))
	defer srv.Close()

	m := NewMemoryClient(srv.URL, "proj-1")
	m.http = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Error("the import called the shared client")
		return nil, io.EOF
	})}

	plan, err := m.PlanSkillImport(context.Background(), SkillImportRequest{Source: "github:a/b"})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	if calls != 1 {
		t.Fatalf("backend calls = %d, want 1", calls)
	}
	if plan.Commit != "c0ffee" {
		t.Errorf("commit = %q, want c0ffee", plan.Commit)
	}
}

// TestPlanSkillImportRequest is 5.1's plan half: the path, the method, and the
// body (confirm=false, the source, the token only when one is supplied).
func TestPlanSkillImportRequest(t *testing.T) {
	var gotPath, gotMethod string
	var gotBody SkillImportRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotMethod = r.URL.Path, r.Method
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"plan": true,
			"source": {"kind":"github","identity":"github:anthropics/skills:skills/pdf","commit":"abc123","url":"https://github.com/anthropics/skills/tree/abc123/skills/pdf"},
			"commit": "abc123",
			"scope": {"kind":"org","id":"org-1","derived":true},
			"candidates": [{
				"path":"skills/pdf","name":"pdf","description":"Work with PDFs","license":"MIT",
				"files":[{"path":"SKILL.md","size":1024,"mode":420},{"path":"scripts/run.sh","size":64,"mode":493}],
				"file_count":2,"total_bytes":1088,"has_executable":true,
				"conflict":false,"action":"create","warnings":["licence is unknown"]
			}],
			"warnings": ["2 skills matched the source"]
		}`)
	}))
	defer srv.Close()

	m := NewMemoryClient(srv.URL, "proj-1")
	plan, err := m.PlanSkillImport(context.Background(), SkillImportRequest{Source: "github:anthropics/skills#skills/pdf", Token: "ghp_x"})
	if err != nil {
		t.Fatal(err)
	}
	if gotPath != "/api/skills/import" || gotMethod != http.MethodPost {
		t.Errorf("%s %s, want POST /api/skills/import", gotMethod, gotPath)
	}
	if gotBody.Confirm {
		t.Error("plan sent confirm=true: a plan would write")
	}
	if gotBody.Source != "github:anthropics/skills#skills/pdf" {
		t.Errorf("source = %q", gotBody.Source)
	}
	if gotBody.Token != "ghp_x" {
		t.Errorf("token = %q, want it forwarded to memory", gotBody.Token)
	}
	if !plan.Plan || plan.Commit != "abc123" {
		t.Errorf("plan = %+v", plan)
	}
	if len(plan.Candidates) != 1 {
		t.Fatalf("candidates = %d, want 1", len(plan.Candidates))
	}
	cand := plan.Candidates[0]
	if cand.Action != skillImportActionCreate || !cand.HasExecutable || cand.FileCount != 2 {
		t.Errorf("candidate = %+v", cand)
	}
	if len(cand.Files) != 2 || cand.Files[1].Mode != 0o755 {
		t.Errorf("files = %+v", cand.Files)
	}
	if plan.Scope.Kind != "org" || !plan.Scope.Derived {
		t.Errorf("scope = %+v", plan.Scope)
	}
}

// TestInstallSkillSourceRoundTripsCommit is 5.1's install half and design D3's
// guarantee: the commit a plan reported goes back on the confirm, because
// dropping it silently turns "install what I reviewed" into "install whatever
// the ref points at now".
func TestInstallSkillSourceRoundTripsCommit(t *testing.T) {
	var gotBody SkillImportRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotBody)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"installed":[{"id":"s1","name":"pdf","path":"skills/pdf","created":true}],"scope":{"kind":"org","id":"org-1"},"source":{"kind":"github","identity":"github:a/b"},"commit":"abc123"}`)
	}))
	defer srv.Close()

	m := NewMemoryClient(srv.URL, "proj-1")
	res, err := m.InstallSkillSource(context.Background(), SkillImportRequest{
		Source: "github:a/b#skills/pdf",
		Commit: "abc123",
		Select: []string{"pdf"},
		Token:  "ghp_x",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !gotBody.Confirm {
		t.Error("install sent confirm=false: the confirm would be a plan")
	}
	if gotBody.Commit != "abc123" {
		t.Errorf("commit = %q, want the plan's commit forwarded", gotBody.Commit)
	}
	if len(gotBody.Select) != 1 || gotBody.Select[0] != "pdf" {
		t.Errorf("select = %v", gotBody.Select)
	}
	if len(res.Installed) != 1 || !res.Installed[0].Created {
		t.Errorf("installed = %+v", res.Installed)
	}
}

// TestComposeSkillImportSource pins the one thing the optional ref field does:
// it folds into the shorthand's @ref slot, and never rewrites a URL.
func TestComposeSkillImportSource(t *testing.T) {
	cases := []struct{ name, source, ref, want string }{
		{"shorthand", "github:anthropics/skills", "v1.2.0", "github:anthropics/skills@v1.2.0"},
		{"shorthand with path", "github:anthropics/skills#skills/pdf", "v1.2.0", "github:anthropics/skills@v1.2.0#skills/pdf"},
		{"unprefixed shorthand", "anthropics/skills", "main", "anthropics/skills@main"},
		{"source already names a ref", "github:anthropics/skills@v1.0.0", "v1.2.0", "github:anthropics/skills@v1.0.0"},
		{"bare GitHub URL takes the ref", "https://github.com/anthropics/skills", "v1.2.0", "https://github.com/anthropics/skills/tree/v1.2.0"},
		{"bare GitHub URL with a slash ref falls back to the shorthand", "https://github.com/anthropics/skills", "feature/v2", "github:anthropics/skills@feature/v2"},
		{"bare GitHub URL with a trailing slash", "https://github.com/anthropics/skills/", "v1.2.0", "https://github.com/anthropics/skills/tree/v1.2.0"},
		{"tree URL names its own ref", "https://github.com/a/b/tree/main/x", "v1.2.0", "https://github.com/a/b/tree/main/x"},
		{"archive URL is not rewritten", "https://example.com/skill.tar.gz", "v1.2.0", "https://example.com/skill.tar.gz"},
		{"no ref", "github:a/b", "", "github:a/b"},
		{"no source", "", "v1", ""},
		{"whitespace", "  github:a/b  ", "  v1  ", "github:a/b@v1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := composeSkillImportSource(tc.source, tc.ref); got != tc.want {
				t.Errorf("compose(%q, %q) = %q, want %q", tc.source, tc.ref, got, tc.want)
			}
		})
	}
}

// skillImportInputValue returns an input's rendered value attribute, found by
// element id. The id is unique in the forms under test, so the first match is
// the one the person sees.
func skillImportInputValue(t *testing.T, body, id string) (string, bool) {
	t.Helper()
	re := regexp.MustCompile(`id="` + regexp.QuoteMeta(id) + `"[^>]*\svalue="([^"]*)"`)
	m := re.FindStringSubmatch(body)
	if m == nil {
		return "", false
	}
	return m[1], true
}

// TestSkillImportRefIsClearedOnceFolded is #1784 item 1: a ref the plan folded
// into the source must not be re-rendered in the field, because the composed
// source now names it and composeSkillImportSource never lets the field
// override a source that already names a ref — the field's next edit would be
// silently ignored. A ref with no source to fold into is still kept, so an
// empty submit does not throw away what was typed.
func TestSkillImportRefIsClearedOnceFolded(t *testing.T) {
	cases := []struct {
		name, source, ref, wantSource, wantRef string
	}{
		{"bare GitHub URL folds the ref", "https://github.com/anthropics/skills", "v1.2.0",
			"https://github.com/anthropics/skills/tree/v1.2.0", ""},
		{"shorthand folds the ref", "github:anthropics/skills", "v1.2.0",
			"github:anthropics/skills@v1.2.0", ""},
		{"a source that names its own ref clears the ignored field", "https://github.com/a/b/tree/main/x", "v9",
			"https://github.com/a/b/tree/main/x", ""},
		{"no source to fold into keeps the ref", "", "v1", "", "v1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeMemory{}
			_, e := skillInstallServer(f)

			// No HX-Target: the whole page answers, which is the view that
			// re-renders the source form (and so the field people edit).
			rec := skillImportRequest(e, http.MethodPost, "/skills/install",
				"source="+url.QueryEscape(tc.source)+"&ref="+url.QueryEscape(tc.ref), nil)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, body %s", rec.Code, rec.Body.String())
			}
			body := rec.Body.String()
			if got, ok := skillImportInputValue(t, body, "skill-import-source"); !ok || got != tc.wantSource {
				t.Errorf("source field = %q (found %v), want %q", got, ok, tc.wantSource)
			}
			got, ok := skillImportInputValue(t, body, "skill-import-ref")
			if !ok {
				t.Fatal("the page does not render the ref field")
			}
			if got != tc.wantRef {
				t.Errorf("ref field = %q, want %q (a folded ref is in the source, and a field that no longer applies must not invite an edit)", got, tc.wantRef)
			}
		})
	}
}

// TestSkillImportTokenIsParkedOnlyOnASuccessfulPlan is #1784 item 2: the plan
// response is what parks the held-token cookie, so a refused plan must neither
// set one nor refresh an existing one's 15-minute TTL. Submitting a refused plan
// repeatedly would otherwise keep a credential alive past the point the user
// walked away.
func TestSkillImportTokenIsParkedOnlyOnASuccessfulPlan(t *testing.T) {
	const token = "ghp_park_me"

	t.Run("refused plan parks nothing", func(t *testing.T) {
		f := &fakeMemory{skillImportErr: &memoryHTTPError{Status: http.StatusUnprocessableEntity, Code: "source_not_found", Message: "backend prose"}}
		_, e := skillInstallServer(f)
		rec := skillImportRequest(e, http.MethodPost, "/skills/install",
			"source="+url.QueryEscape("github:a/b")+"&token="+token, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, body %s", rec.Code, rec.Body.String())
		}
		if ck := findCookie(rec, skillImportTokenCookieName); ck != nil {
			t.Errorf("a refused plan set the token cookie (MaxAge %d): a token nobody can use yet must not be parked", ck.MaxAge)
		}
	})

	t.Run("refused plan does not refresh a held token", func(t *testing.T) {
		f := &fakeMemory{}
		_, e := skillInstallServer(f)
		session := skillImportSessionCookie(t, "sub-a")

		planned := skillImportRequest(e, http.MethodPost, "/skills/install",
			"source="+url.QueryEscape("github:a/b")+"&token="+token,
			map[string]string{"Cookie": session})
		ck := findCookie(planned, skillImportTokenCookieName)
		if ck == nil {
			t.Fatal("a successful plan did not park the token")
		}
		held := cookieHeader(skillImportTokenCookieName, ck.Value)

		f.skillImportErr = &memoryHTTPError{Status: http.StatusUnprocessableEntity, Code: "source_not_found", Message: "backend prose"}
		refused := skillImportRequest(e, http.MethodPost, "/skills/install",
			"source="+url.QueryEscape("github:a/b")+"&token="+token,
			map[string]string{"Cookie": session + "; " + held})
		if rec := findCookie(refused, skillImportTokenCookieName); rec != nil {
			t.Error("a refused plan re-set the held token cookie, refreshing its TTL")
		}
	})

	t.Run("successful plan parks the token", func(t *testing.T) {
		f := &fakeMemory{}
		_, e := skillInstallServer(f)
		rec := skillImportRequest(e, http.MethodPost, "/skills/install",
			"source="+url.QueryEscape("github:a/b")+"&token="+token, nil)
		ck := findCookie(rec, skillImportTokenCookieName)
		if ck == nil {
			t.Fatal("a successful plan did not park the token: the confirm would have no credential")
		}
		if want := int(skillImportTokenTTL.Seconds()); ck.MaxAge != want {
			t.Errorf("token cookie MaxAge = %d, want %d", ck.MaxAge, want)
		}
	})
}

// TestSkillImportFormsDisableTheirSubmitButton is #1784 item 3: both requests
// disable their submit button for the duration, so a double-click cannot send a
// second plan (two fetches) or a second confirm. htmx v4 spells this
// hx-disable on the request's source element (the form), not the 3.x-era
// hx-disabled-elt.
func TestSkillImportFormsDisableTheirSubmitButton(t *testing.T) {
	const disable = `hx-disable="find button.skill-import-submit"`

	f := &fakeMemory{}
	_, e := skillInstallServer(f)

	page := skillImportRequest(e, http.MethodGet, "/skills/install", "", nil)
	if body := page.Body.String(); !strings.Contains(body, disable) {
		t.Errorf("the source form does not disable its submit button during a plan; body %s", body)
	}

	planned := skillImportRequest(e, http.MethodPost, "/skills/install",
		"source="+url.QueryEscape("github:a/b"),
		map[string]string{"HX-Request": "true", "HX-Target": "#" + skillImportReviewRegionID})
	body := planned.Body.String()
	if !strings.Contains(body, disable) {
		t.Errorf("the install form does not disable its submit button during a confirm; body %s", body)
	}
	if !strings.Contains(body, "skill-import-submit") {
		t.Error("the install button does not carry the class the form disables")
	}
}

// skillImportSessionCookie signs a session cookie value for the given subject,
// so the tests exercise the token binding against a real signed session.
func skillImportSessionCookie(t *testing.T, subject string) string {
	t.Helper()
	claims := testSessionClaims()
	claims.Sub = subject
	val, err := issueSession("test-secret", claims, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return cookieHeader(sessionCookieName, val)
}

// TestSkillImportRefOnGitHubURLRoundTrips pins the ref field on a bare GitHub
// URL: it reaches the plan (folded into /tree/<ref>), and the confirm sends
// exactly the string the plan used — so a moved ref is refused against the
// commit the plan resolved, not against a different source.
func TestSkillImportRefOnGitHubURLRoundTrips(t *testing.T) {
	f := &fakeMemory{}
	_, e := skillInstallServer(f)

	planRec := skillImportRequest(e, http.MethodPost, "/skills/install",
		"source="+url.QueryEscape("https://github.com/anthropics/skills")+"&ref=v1.2.0",
		map[string]string{"HX-Request": "true", "HX-Target": "#" + skillImportReviewRegionID})
	if planRec.Code != http.StatusOK {
		t.Fatalf("plan status = %d, body %s", planRec.Code, planRec.Body.String())
	}
	const want = "https://github.com/anthropics/skills/tree/v1.2.0"
	if got := f.skillImportPlans[0].Source; got != want {
		t.Fatalf("plan source = %q, want the ref folded into the URL %q", got, want)
	}
	if body := planRec.Body.String(); !strings.Contains(body, `name="source" value="`+want+`"`) {
		t.Errorf("the confirm does not carry the source the plan used; body %s", body)
	}

	confirmRec := skillImportRequest(e, http.MethodPost, "/skills/install/confirm",
		"source="+url.QueryEscape(want)+"&commit=abc123&select=pdf", nil)
	if confirmRec.Code != http.StatusSeeOther {
		t.Fatalf("confirm status = %d, body %s", confirmRec.Code, confirmRec.Body.String())
	}
	if got := f.skillImportInstalls[0].Source; got != want {
		t.Errorf("confirm source = %q, want the plan's %q", got, want)
	}
}

// --- handlers: the two-step flow ---

// defaultTestImportPlan is the canned plan the fake serves: one candidate with a
// licence, two files (one executable) and a resolved commit — the shape the
// review panel has to render.
func defaultTestImportPlan() *SkillImportPlan {
	return &SkillImportPlan{
		Plan:   true,
		Source: SkillImportSource{Kind: "github", Identity: "github:anthropics/skills:skills/pdf", Commit: "abc123", URL: "https://github.com/anthropics/skills/tree/abc123/skills/pdf"},
		Commit: "abc123",
		Scope:  SkillImportScope{Kind: "org", ID: "org-1", Derived: true},
		Candidates: []SkillImportCandidate{{
			Path:        "skills/pdf",
			Name:        "pdf",
			Description: "Work with PDFs",
			License:     "MIT",
			Files: []SkillImportFile{
				{Path: "SKILL.md", Size: 1024, Mode: 0o644},
				{Path: "scripts/run.sh", Size: 64, Mode: 0o755},
			},
			FileCount:     2,
			TotalBytes:    1088,
			HasExecutable: true,
			Action:        skillImportActionCreate,
		}},
	}
}

// skillInstallServer wires the three routes the flow uses against the fake.
func skillInstallServer(f *fakeMemory) (*Server, *echo.Echo) {
	s := &Server{cfg: Config{DefaultAgent: "memory", SessionSecret: "test-secret"}, memory: f}
	e := echo.New()
	e.GET("/skills", s.uiSkills)
	e.GET("/skills/install", s.uiInstallSkill)
	e.POST("/skills/install", s.uiPlanSkillImport)
	e.POST("/skills/install/confirm", s.uiInstallSkillConfirm)
	e.GET("/skills/:id", s.uiSkill)
	return s, e
}

// skillImportRequest issues the request an htmx form makes: a form POST with the
// region it targets in HX-Target. A nil hdr map means a plain (non-htmx) submit.
func skillImportRequest(e *echo.Echo, method, target, form string, hdr map[string]string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	var req *http.Request
	if form == "" {
		req = httptest.NewRequest(method, target, nil)
	} else {
		req = httptest.NewRequest(method, target, strings.NewReader(form))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	e.ServeHTTP(rec, req)
	return rec
}

// TestUIPlanSkillImportRendersReview is 5.2: the plan form's response is the
// review panel — commit, licence, the file table with sizes and modes, the
// sandbox note, the per-candidate action, and the install control.
func TestUIPlanSkillImportRendersReview(t *testing.T) {
	f := &fakeMemory{}
	_, e := skillInstallServer(f)

	rec := skillImportRequest(e, http.MethodPost, "/skills/install",
		"source="+url.QueryEscape("github:anthropics/skills#skills/pdf")+"&ref=v1.2.0",
		map[string]string{"HX-Request": "true", "HX-Target": "#" + skillImportReviewRegionID})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{
		`id="skill-import-review"`,
		"abc123",         // resolved commit
		"MIT",            // licence
		"SKILL.md",       // file table
		"scripts/run.sh", // file table
		"1.0 KiB",        // size formatting
		"0644",           // mode
		"0755",           // executable mode
		"create",         // per-candidate action
		"sandbox",        // sandbox note
		`action="/skills/install/confirm"`,
		`name="commit"`,
		"Install skill",
		"installs into this project&#39;s org", // derived scope, HTML-escaped
	} {
		if !strings.Contains(body, want) {
			t.Errorf("review panel missing %q", want)
		}
	}
	// The plan folds the ref into the source before memory sees it.
	if len(f.skillImportPlans) != 1 {
		t.Fatalf("plans = %d, want 1", len(f.skillImportPlans))
	}
	if got, want := f.skillImportPlans[0].Source, "github:anthropics/skills@v1.2.0#skills/pdf"; got != want {
		t.Errorf("planned source = %q, want %q", got, want)
	}
	if f.skillImportPlans[0].Token != "" {
		t.Errorf("plan carried a token it was not given: %q", f.skillImportPlans[0].Token)
	}
}

// TestUIPlanSkillImportWithoutHXTargetRendersPage asserts the same POST answers
// a whole page when it is not an htmx region request, so the form works with
// JavaScript off (ui-rule-htmx-fragment-scope).
func TestUIPlanSkillImportWithoutHXTargetRendersPage(t *testing.T) {
	f := &fakeMemory{}
	_, e := skillInstallServer(f)

	rec := skillImportRequest(e, http.MethodPost, "/skills/install", "source=github:a/b", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{"<!doctype html>", "Install skill", "Review install", `id="skill-import-review"`} {
		if !strings.Contains(body, want) {
			t.Errorf("full page missing %q", want)
		}
	}
}

// TestUIPlanSkillImportErrorIsActionable is the error half of 5.1/5.2: every
// source refusal renders as the one sentence that names the fix, in the review
// region, with no install control beside it.
func TestUIPlanSkillImportErrorIsActionable(t *testing.T) {
	cases := []struct {
		name   string
		code   string
		status int
		want   string
	}{
		{"host not allowed", "source_host_not_allowed", http.StatusUnprocessableEntity, "SKILL_IMPORT_ALLOWED_HOSTS"},
		{"invalid tree", "source_invalid_tree", http.StatusUnprocessableEntity, "SKILL.md"},
		{"no skill", "source_no_skill", http.StatusUnprocessableEntity, "no SKILL.md"},
		{"invalid form", "source_invalid", http.StatusBadRequest, "github:owner/repo"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeMemory{skillImportErr: &memoryHTTPError{Status: tc.status, Code: tc.code, Message: "backend prose"}}
			_, e := skillInstallServer(f)
			rec := skillImportRequest(e, http.MethodPost, "/skills/install", "source=github:a/b",
				map[string]string{"HX-Request": "true", "HX-Target": "#" + skillImportReviewRegionID})
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200 with the reason in the region", rec.Code)
			}
			body := rec.Body.String()
			if !strings.Contains(body, tc.want) {
				t.Errorf("refusal copy missing %q; body %s", tc.want, body)
			}
			if strings.Contains(body, "backend prose") {
				t.Error("refusal echoed the backend's prose instead of this surface's copy")
			}
			if strings.Contains(body, "/skills/install/confirm") {
				t.Error("a refused plan rendered the install control: a failed plan must not offer to write")
			}
		})
	}
}

// TestUIPlanSkillImportConflictWithholdsInstall: a plan carrying a conflict is
// refused as a whole, so the review must say so and must not render the install
// control (not a disabled one).
func TestUIPlanSkillImportConflictWithholdsInstall(t *testing.T) {
	plan := defaultTestImportPlan()
	plan.Candidates[0].Conflict = true
	plan.Candidates[0].Action = skillImportActionUnchanged
	f := &fakeMemory{skillImportPlan: plan}
	_, e := skillInstallServer(f)

	rec := skillImportRequest(e, http.MethodPost, "/skills/install", "source=github:a/b",
		map[string]string{"HX-Request": "true", "HX-Target": "#" + skillImportReviewRegionID})
	body := rec.Body.String()
	if !strings.Contains(body, "name conflict") {
		t.Error("review did not report the name conflict")
	}
	if !strings.Contains(body, "pdf") {
		t.Error("conflict notice did not name the conflicting candidate")
	}
	if strings.Contains(body, `action="/skills/install/confirm"`) {
		t.Error("conflicted plan rendered the install control: nothing can be installed while any candidate conflicts")
	}
}

// TestUIInstallSkillConfirmRoundTripsCommit is design D3 end to end through the
// handlers: the review form's hidden commit reaches memory, and a successful
// install redirects to the installed skill (PRG).
func TestUIInstallSkillConfirmRoundTripsCommit(t *testing.T) {
	f := &fakeMemory{}
	_, e := skillInstallServer(f)

	form := "source=" + url.QueryEscape("github:anthropics/skills#skills/pdf") +
		"&commit=abc123&select=pdf"
	rec := skillImportRequest(e, http.MethodPost, "/skills/install/confirm", form, nil)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("status = %d, want 303", rec.Code)
	}
	if got, want := rec.Header().Get(echo.HeaderLocation), "/skills/imported-skill-id?installed=1"; got != want {
		t.Errorf("location = %q, want %q", got, want)
	}
	if len(f.skillImportInstalls) != 1 {
		t.Fatalf("installs = %d, want 1", len(f.skillImportInstalls))
	}
	got := f.skillImportInstalls[0]
	if got.Commit != "abc123" {
		t.Errorf("confirm commit = %q, want the plan's commit", got.Commit)
	}
	if len(got.Select) != 1 || got.Select[0] != "pdf" {
		t.Errorf("confirm select = %v, want the reviewed candidate", got.Select)
	}
}

// TestUIInstallSkillConfirmIsABoostedRedirect: the confirm form is inside the
// boosted shell, so it must answer 200 + HX-Redirect, never a bare 303.
func TestUIInstallSkillConfirmIsABoostedRedirect(t *testing.T) {
	f := &fakeMemory{}
	_, e := skillInstallServer(f)

	rec := skillImportRequest(e, http.MethodPost, "/skills/install/confirm",
		"source=github:a/b&commit=abc123", map[string]string{"HX-Request": "true", "HX-Boosted": "true"})
	assertBoostedRedirect(t, rec, "/skills/imported-skill-id?installed=1")
}

// TestUIInstallSkillConfirmMovedRefRendersError is 5.1's 409 path: a moved ref
// is an actionable message on the install page, not a crashed handler and not a
// raw JSON body. It also proves the redirect carries no token.
func TestUIInstallSkillConfirmMovedRefRendersError(t *testing.T) {
	const moved = `the source moved: confirm names commit "abc123" but github:a/b resolves to "def456"; re-plan and confirm the new commit`
	f := &fakeMemory{skillImportInstall: &memoryHTTPError{Status: http.StatusConflict, Code: "conflict", Message: moved}}
	_, e := skillInstallServer(f)

	rec := skillImportRequest(e, http.MethodPost, "/skills/install/confirm",
		"source="+url.QueryEscape("github:a/b")+"&commit=abc123&select=pdf", nil)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("status = %d, want 303 back to the review", rec.Code)
	}
	loc := rec.Header().Get(echo.HeaderLocation)
	if !strings.Contains(loc, "def456") {
		t.Fatalf("redirect %q does not name the commit the ref moved to", loc)
	}
	if !strings.Contains(loc, "source=github%3Aa%2Fb") {
		t.Errorf("redirect %q does not carry the source back to the form", loc)
	}

	// Following the redirect renders the reason on the page, not a 500.
	f.skillImportInstall = nil
	getRec := skillImportRequest(e, http.MethodGet, loc, "", nil)
	if getRec.Code != http.StatusOK {
		t.Fatalf("install page after a refused confirm = %d, want 200", getRec.Code)
	}
	if body := getRec.Body.String(); !strings.Contains(body, "def456") {
		t.Errorf("install page did not render the refusal; body %s", body)
	}
}

// TestSkillImportTokenStaysOutOfPageAndURL is the token contract: a token typed
// into the plan form is carried to the confirm by a signed HttpOnly cookie, so
// it appears in no markup, in no redirect target, and is still forwarded to
// memory on the confirm.
func TestSkillImportTokenStaysOutOfPageAndURL(t *testing.T) {
	const token = "ghp_supersecret"
	f := &fakeMemory{}
	_, e := skillInstallServer(f)
	session := skillImportSessionCookie(t, "sub-a")

	// Plan with a token.
	planRec := skillImportRequest(e, http.MethodPost, "/skills/install",
		"source=github:a/b&token="+token,
		map[string]string{
			"Cookie":     session,
			"HX-Request": "true",
			"HX-Target":  "#" + skillImportReviewRegionID,
		})
	if planRec.Code != http.StatusOK {
		t.Fatalf("plan status = %d", planRec.Code)
	}
	if body := planRec.Body.String(); strings.Contains(body, token) {
		t.Error("the token was rendered into the review markup")
	}
	ck := findCookie(planRec, skillImportTokenCookieName)
	if ck == nil {
		t.Fatal("no token cookie: the confirm would have no token")
	}
	if !ck.HttpOnly {
		t.Error("token cookie is not HttpOnly")
	}
	if strings.Contains(ck.Value, token) {
		t.Error("token cookie value carries the token in plaintext")
	}
	if got := f.skillImportPlans[0].Token; got != token {
		t.Errorf("plan token = %q, want the token forwarded to memory", got)
	}

	// The review page must not echo it back either.
	pageRec := skillImportRequest(e, http.MethodGet, "/skills/install?source=github:a/b", "",
		map[string]string{"Cookie": session})
	if strings.Contains(pageRec.Body.String(), token) {
		t.Error("the install page echoed the held token")
	}

	// Confirm: the cookie carries it, and the redirect does not.
	confirmRec := skillImportRequest(e, http.MethodPost, "/skills/install/confirm",
		"source=github:a/b&commit=abc123&select=pdf",
		map[string]string{"Cookie": session + "; " + cookieHeader(skillImportTokenCookieName, ck.Value)})
	if confirmRec.Code != http.StatusSeeOther {
		t.Fatalf("confirm status = %d, body %s", confirmRec.Code, confirmRec.Body.String())
	}
	if loc := confirmRec.Header().Get(echo.HeaderLocation); strings.Contains(loc, token) {
		t.Errorf("redirect target carries the token: %q", loc)
	}
	if got := f.skillImportInstalls[0].Token; got != token {
		t.Errorf("confirm token = %q, want the held token forwarded", got)
	}
	if ck := findCookie(confirmRec, skillImportTokenCookieName); ck == nil || ck.MaxAge >= 0 {
		t.Error("a successful install did not clear the held token")
	}
}

// TestSkillImportTokenIsBoundToAccount pins the subject half of the token
// binding: a cookie signed for one account is absent — and dropped — for
// another account or a session-less request, so a shared browser profile cannot
// turn user A's GitHub token into user B's install credential.
func TestSkillImportTokenIsBoundToAccount(t *testing.T) {
	const token = "ghp_account_a"
	f := &fakeMemory{}
	_, e := skillInstallServer(f)

	planRec := skillImportRequest(e, http.MethodPost, "/skills/install",
		"source=github:a/b&token="+token,
		map[string]string{"Cookie": skillImportSessionCookie(t, "sub-a")})
	ck := findCookie(planRec, skillImportTokenCookieName)
	if ck == nil {
		t.Fatal("no token cookie for the account that typed the token")
	}
	held := cookieHeader(skillImportTokenCookieName, ck.Value)

	// The install page for another account must not report a held token, and
	// must drop the cookie.
	pageRec := skillImportRequest(e, http.MethodGet, "/skills/install?source=github:a/b", "",
		map[string]string{"Cookie": skillImportSessionCookie(t, "sub-b") + "; " + held})
	if strings.Contains(pageRec.Body.String(), "A GitHub token from this review is held") {
		t.Error("another account's install page reported a held token")
	}
	if ck := findCookie(pageRec, skillImportTokenCookieName); ck == nil || ck.MaxAge >= 0 {
		t.Error("a token signed for another account was not dropped")
	}

	// The confirm for another account carries no token.
	confirmRec := skillImportRequest(e, http.MethodPost, "/skills/install/confirm",
		"source=github:a/b&commit=abc123&select=pdf",
		map[string]string{"Cookie": skillImportSessionCookie(t, "sub-b") + "; " + held})
	if confirmRec.Code != http.StatusSeeOther {
		t.Fatalf("confirm status = %d, body %s", confirmRec.Code, confirmRec.Body.String())
	}
	if got := f.skillImportInstalls[0].Token; got != "" {
		t.Errorf("another account's confirm carried %q, want no token", got)
	}

	// Neither can a session-less request, which has no subject to match.
	sessionless := skillImportRequest(e, http.MethodPost, "/skills/install/confirm",
		"source=github:a/b&commit=abc123&select=pdf",
		map[string]string{"Cookie": held})
	if sessionless.Code != http.StatusSeeOther {
		t.Fatalf("session-less confirm status = %d, body %s", sessionless.Code, sessionless.Body.String())
	}
	if got := f.skillImportInstalls[1].Token; got != "" {
		t.Errorf("session-less confirm carried %q, want no token", got)
	}
}

// TestSkillImportTokenInAPIKeyModeRoundTrips says the binding does not break a
// deployment with no signed-in user: a token parked by a request with no
// subject is read back by a request with no subject (the single-user API-key
// mode), while the other-account cases above are refused.
func TestSkillImportTokenInAPIKeyModeRoundTrips(t *testing.T) {
	const token = "ghp_api_key_mode"
	f := &fakeMemory{}
	_, e := skillInstallServer(f)

	planRec := skillImportRequest(e, http.MethodPost, "/skills/install",
		"source=github:a/b&token="+token, nil)
	ck := findCookie(planRec, skillImportTokenCookieName)
	if ck == nil {
		t.Fatal("no token cookie in API-key mode")
	}
	confirmRec := skillImportRequest(e, http.MethodPost, "/skills/install/confirm",
		"source=github:a/b&commit=abc123&select=pdf",
		map[string]string{"Cookie": cookieHeader(skillImportTokenCookieName, ck.Value)})
	if confirmRec.Code != http.StatusSeeOther {
		t.Fatalf("confirm status = %d, body %s", confirmRec.Code, confirmRec.Body.String())
	}
	if got := f.skillImportInstalls[0].Token; got != token {
		t.Errorf("API-key-mode confirm token = %q, want %q", got, token)
	}
}

// TestUIInstallSkillPageDeepLinkPrefills is 5.3's deep link: /skills/install
// ?source=… pre-fills the form.
func TestUIInstallSkillPageDeepLinkPrefills(t *testing.T) {
	f := &fakeMemory{}
	_, e := skillInstallServer(f)

	rec := skillImportRequest(e, http.MethodGet,
		"/skills/install?source="+url.QueryEscape("https://github.com/a/b/tree/main/x")+"&ref=main", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, `name="source"`) || !strings.Contains(body, "https://github.com/a/b/tree/main/x") {
		t.Error("deep link did not pre-fill the source")
	}
	if !strings.Contains(body, `id="skill-import-review"`) {
		t.Error("install page is missing the review region")
	}
	if strings.Contains(body, "/skills/install/confirm") {
		t.Error("the install page rendered an install control before any plan")
	}
}

// TestSkillsPageOffersInstallEntryPoint is 5.3's menu and empty state: both
// ways to add a skill are reachable from the list, including when it is empty.
func TestSkillsPageOffersInstallEntryPoint(t *testing.T) {
	empty := renderHTML(t, SkillsPage(nil, nil, nil, nil, newSkillProposalQuery("", ""), "", nil, "", nil, skillInsightsView{}))
	for _, want := range []string{
		`href="/skills/install"`,
		"Install from GitHub or URL",
		"New skill",
		"Add skill",
	} {
		if !strings.Contains(empty, want) {
			t.Errorf("empty skills page missing %q", want)
		}
	}
}

// TestSkillProvenanceRendersForInstalledSkill is 5.4: an installed skill's
// detail page states where it came from, the commit, the licence, and the
// sandbox requirement — and a hand-written skill renders no provenance block at
// all.
func TestSkillProvenanceRendersForInstalledSkill(t *testing.T) {
	installed := &Skill{
		ID: "s1", Name: "pdf", Description: "Work with PDFs", Scope: "org", Content: "body",
		Metadata: &SkillMetadata{
			Source:       "github",
			License:      "MIT",
			OriginID:     "github:anthropics/skills:skills/pdf",
			OriginCommit: "abc123",
			SourceURL:    "https://github.com/anthropics/skills/tree/abc123/skills/pdf",
		},
	}
	files := []SkillFileMeta{{Path: "scripts/run.sh", Size: 64, Mode: 0o755}}
	html := renderHTML(t, SkillDetailPage(installed, files, nil, nil, "", nil, skillInsightsView{}))
	for _, want := range []string{
		`data-testid="skill-provenance"`,
		"GitHub",
		"github:anthropics/skills:skills/pdf",
		"abc123",
		"MIT",
		"https://github.com/anthropics/skills/tree/abc123/skills/pdf",
		"1 executable file",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("installed skill detail missing %q", want)
		}
	}

	handwritten := &Skill{ID: "s2", Name: "meeting-notes", Description: "Notes", Scope: "project", Content: "body"}
	plain := renderHTML(t, SkillDetailPage(handwritten, nil, nil, nil, "", nil, skillInsightsView{}))
	if strings.Contains(plain, `data-testid="skill-provenance"`) {
		t.Error("hand-written skill rendered a provenance block")
	}
	if strings.Contains(plain, "Sandbox requirement") {
		t.Error("hand-written skill rendered the sandbox requirement")
	}
}

// TestSkillProvenanceWithoutCommit says an archive has no revision identity
// rather than rendering an empty commit cell.
func TestSkillProvenanceWithoutCommit(t *testing.T) {
	sk := &Skill{
		ID: "s1", Name: "pdf", Scope: "org",
		Metadata: &SkillMetadata{Source: "archive", OriginID: "archive:https://example.com/pdf.tar.gz"},
	}
	html := renderHTML(t, SkillDetailPage(sk, nil, nil, nil, "", nil, skillInsightsView{}))
	if !strings.Contains(html, "no commit") {
		t.Error("an archive's provenance did not explain the missing commit")
	}
	if !strings.Contains(html, "Archive") {
		t.Error("an archive's provenance did not name the source kind")
	}
}

// TestSkillProvenanceReadFailedSaysUnknown pins the third state of the sandbox
// line: when the file list could not be read, the page must not claim nothing
// runs code — that is a false assurance produced by the missing signal itself.
func TestSkillProvenanceReadFailedSaysUnknown(t *testing.T) {
	sk := &Skill{
		ID: "s1", Name: "pdf", Scope: "org",
		Metadata: &SkillMetadata{Source: "github", OriginID: "github:a/b", OriginCommit: "abc123"},
	}
	html := renderHTML(t, SkillDetailPage(sk, nil, errors.New("files unavailable"), nil, "", nil, skillInsightsView{}))
	for _, want := range []string{
		"Sandbox requirement",
		"could not be read",
		"unknown",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("failed file read missing %q", want)
		}
	}
	for _, unwanted := range []string{
		"nothing in this skill runs code",
		"No executable files",
	} {
		if strings.Contains(html, unwanted) {
			t.Errorf("failed file read claimed %q", unwanted)
		}
	}
}

// TestSkillInstalledFromSource pins the predicate the provenance block is gated
// on: an import always records an origin, a hand-written row records none.
func TestSkillInstalledFromSource(t *testing.T) {
	cases := []struct {
		name string
		sk   Skill
		want bool
	}{
		{"nil metadata", Skill{}, false},
		{"hand-written", Skill{Metadata: &SkillMetadata{License: "MIT"}}, false},
		{"origin commit", Skill{Metadata: &SkillMetadata{OriginCommit: "abc"}}, true},
		{"origin id", Skill{Metadata: &SkillMetadata{OriginID: "github:a/b"}}, true},
		{"source url", Skill{Metadata: &SkillMetadata{SourceURL: "https://x"}}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.sk.InstalledFromSource(); got != tc.want {
				t.Errorf("InstalledFromSource() = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestSkillImportOrderingSpellings pins the review's copy for the values a plan
// reports, because a wrong label is how a review lies about what it will do.
func TestSkillImportOrderingSpellings(t *testing.T) {
	plan := defaultTestImportPlan()
	if got, want := skillImportInstallLabel(plan), "Install skill"; got != want {
		t.Errorf("one-candidate label = %q, want %q", got, want)
	}
	plan.Candidates = append(plan.Candidates, SkillImportCandidate{Name: "second"})
	if got, want := skillImportInstallLabel(plan), "Install 2 skills"; got != want {
		t.Errorf("two-candidate label = %q, want %q", got, want)
	}
	if got, want := skillImportFileMode(0o755), "0755"; got != want {
		t.Errorf("mode = %q, want %q", got, want)
	}
	if got, want := skillImportCommitLabel(""), "None — this source form has no commit (an archive or a raw file)."; got != want {
		t.Errorf("empty commit = %q", got)
	}
	if got, want := skillImportSourceLabel("well-known"), "Well-known index"; got != want {
		t.Errorf("kind = %q, want %q", got, want)
	}
}
