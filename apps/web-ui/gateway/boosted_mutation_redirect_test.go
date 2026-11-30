package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/labstack/echo/v4"
)

// The app shell boosts every form inside <main> (ui.templ), so a mutation a
// boosted submit reaches must answer 200 + HX-Redirect, never a bare 303:
// htmx/fetch follows a 3xx transparently, discards its headers, and swaps the
// followed page's markup into #main-content — the sidebar stays, the URL never
// changes, and the target page renders nested inside the old shell (#1572).
// These tests pin the three surfaces that still answered with a bare 303.

// htmxPost issues the request the way a boosted form submit does.
func htmxPost(e *echo.Echo, target, form string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	var req *http.Request
	if form == "" {
		req = httptest.NewRequest(http.MethodPost, target, nil)
	} else {
		req = httptest.NewRequest(http.MethodPost, target, strings.NewReader(form))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	req.Header.Set("HX-Request", "true")
	req.Header.Set("HX-Boosted", "true")
	e.ServeHTTP(rec, req)
	return rec
}

// assertBoostedRedirect checks the htmx shape: 200 carrying HX-Redirect and no
// Location, so htmx performs a real navigation instead of a content swap.
func assertBoostedRedirect(t *testing.T, rec *httptest.ResponseRecorder, want string) {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 for a boosted form; body %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get(echo.HeaderLocation); got != "" {
		t.Fatalf("location = %q, want empty: a boosted form navigates via HX-Redirect, not Location", got)
	}
	if got := rec.Header().Get("HX-Redirect"); got != want {
		t.Fatalf("HX-Redirect = %q, want %q", got, want)
	}
}

// Every skill mutation form lives inside the boosted main and posts to a handler
// that used to answer a bare 303.
func TestUISkillMutationsBoostedPostRedirectsViaHXRedirect(t *testing.T) {
	f := &fakeMemory{skills: []Skill{{ID: "s1", Name: "meeting-notes", Content: "You summarize…"}}}
	s := &Server{cfg: Config{DefaultAgent: "memory"}, memory: f}
	e := echo.New()
	e.POST("/skills", s.uiCreateSkill)
	e.POST("/skills/:id/update", s.uiUpdateSkill)
	e.POST("/skills/:id/delete", s.uiDeleteSkill)
	e.POST("/skills/:id/restore", s.uiRestoreSkill)
	e.POST("/skills/proposals/:id/approve", s.uiApproveSkillCaptureProposal)
	e.POST("/skills/proposals/:id/reject", s.uiRejectSkillCaptureProposal)

	cases := []struct {
		name   string
		target string
		form   string
		want   string
	}{
		{
			name:   "create",
			target: "/skills",
			form:   url.Values{"name": {"triage-inbox"}, "description": {"Sorts"}, "content": {"You sort."}}.Encode(),
			want:   "/skills?created=1",
		},
		{name: "update", target: "/skills/s1/update", form: url.Values{"description": {"d"}, "content": {"c"}}.Encode(), want: "/skills/s1?updated=1"},
		{name: "delete", target: "/skills/s1/delete", want: "/skills?deleted=1"},
		{name: "restore", target: "/skills/s1/restore", form: "pin=1", want: "/skills/s1?restored=1"},
		{name: "approve", target: "/skills/proposals/p1/approve", want: "/skills?proposalApproved=1"},
		{name: "reject", target: "/skills/proposals/p1/reject", want: "/skills?proposalRejected=1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertBoostedRedirect(t, htmxPost(e, tc.target, tc.form), tc.want)
		})
	}
}

// superadminMemory grants the platform-email handlers the superadmin access they
// require; the shared fake reports a non-superadmin (404).
type superadminMemory struct{ *fakeMemory }

func (superadminMemory) GetSuperadminMe(context.Context) (*superadminMe, error) {
	return &superadminMe{IsSuperadmin: true, Role: "superadmin_full"}, nil
}

// Both forms on /settings/platform/email are inside the boosted main.
func TestUIPlatformEmailMutatingFormsBoostedPostRedirectsViaHXRedirect(t *testing.T) {
	f := superadminMemory{&fakeMemory{}}
	s := &Server{cfg: Config{}, memory: f}
	e := echo.New()
	e.POST("/settings/platform/email", s.uiPlatformEmailSettingsSave)
	e.POST("/settings/platform/email/test", s.uiPlatformEmailSettingsTest)

	cases := []struct {
		name   string
		target string
		form   string
		want   string
	}{
		{name: "save", target: "/settings/platform/email", form: "fromEmail=noreply%40example.com&smtpPort=587", want: "/settings/platform/email?updated=1"},
		{name: "test", target: "/settings/platform/email/test", form: "to=ops%40example.com", want: "/settings/platform/email?tested=1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertBoostedRedirect(t, htmxPost(e, tc.target, tc.form), tc.want)
		})
	}
}

// The migrate and rollback forms on /blueprints/migrations are inside the
// boosted main; execute and both validation/error paths ride HX-Redirect.
func TestUIMigrationMutatingFormsBoostedPostRedirectsViaHXRedirect(t *testing.T) {
	f := &fakeMemory{}
	s := &Server{cfg: Config{}, memory: f}
	e := echo.New()
	e.POST("/blueprints/migrate", s.uiMigrate)
	e.POST("/blueprints/migrate/rollback", s.uiRollbackMigration)

	execute := url.Values{}
	execute.Set("migrateMsg", "Migrated 0 objects (0 failed)")
	rollback := url.Values{}
	rollback.Set("migrateMsg", "Rolled back to v1: 0 objects restored")

	cases := []struct {
		name   string
		target string
		form   string
		want   string
	}{
		{
			name:   "execute",
			target: "/blueprints/migrate",
			form:   url.Values{"from": {"a"}, "to": {"b"}, "action": {"execute"}}.Encode(),
			want:   "/blueprints/migrations?" + execute.Encode(),
		},
		{
			name:   "missing schemas",
			target: "/blueprints/migrate",
			form:   url.Values{"action": {"execute"}}.Encode(),
			want:   "/blueprints/migrations?" + url.Values{"migrateErr": {"from and to schema ids are required"}}.Encode(),
		},
		{
			name:   "rollback",
			target: "/blueprints/migrate/rollback",
			form:   url.Values{"toVersion": {"v1"}}.Encode(),
			want:   "/blueprints/migrations?" + rollback.Encode(),
		},
		{
			name:   "rollback missing version",
			target: "/blueprints/migrate/rollback",
			want:   "/blueprints/migrations?" + url.Values{"migrateErr": {"to_version is required"}}.Encode(),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertBoostedRedirect(t, htmxPost(e, tc.target, tc.form), tc.want)
		})
	}
}
