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
// These tests pin every boosted mutation family that answered a bare 303: the
// skill, platform-email and blueprint-migration forms #1577 fixed, the agent
// settings, MCP, agent-work, token and backup forms #1582 fixed (#1581), and
// the Agent defaults form, which is 7.5's migration remedy and was not part of
// that sweep.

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

// Every agent settings subpage save rides applyAgentSettingsSection, and the
// sandbox form is on the same boosted surface: both used to answer a bare 303.
func TestUIAgentSettingsAndSandboxBoostedPostRedirectsViaHXRedirect(t *testing.T) {
	f := &fakeMemory{
		defs:   map[string]*AgentDefinition{"a1": {ID: "a1", Name: "diane"}},
		agents: []AgentDefinitionSummary{{ID: "a1", Name: "diane"}},
	}
	s := &Server{cfg: Config{DefaultAgent: "memory"}, memory: f}
	e := echo.New()
	e.POST("/agents/:id/settings/general", s.uiAgentUpdateGeneral)
	e.POST("/agents/:id/settings/model", s.uiAgentUpdateModel)
	e.POST("/agents/:id/settings/work", s.uiAgentUpdateWork)
	e.POST("/agents/:id/sandbox/update", s.uiAgentSandboxUpdate)

	workForm := "workStatus.ready=todo&workStatus.inProgress=doing&workStatus.review=review" +
		"&workStatus.revision=revision&workStatus.blocked=blocked&workStatus.done=done" +
		"&workRequiresReview=false&failureLimit=5&revisionLimit=7&maxAttempts=4" +
		"&initialIntervalMs=1500&backoffCoefficient=2.5&maxIntervalMs=60000" +
		"&workRequireArtifacts=false&requiredDeliverableType=&triggerStatus=todo"

	cases := []struct {
		name   string
		target string
		form   string
		want   string
	}{
		{name: "general", target: "/agents/a1/settings/general", form: "name=diane&systemPrompt=be+terse", want: "/agents/a1/settings?updated=1"},
		{name: "model", target: "/agents/a1/settings/model", form: "modelName=gpt-4o", want: "/agents/a1/settings/model?updated=1"},
		{name: "work", target: "/agents/a1/settings/work", form: workForm, want: "/agents/a1/settings/work?updated=1"},
		{name: "sandbox", target: "/agents/a1/sandbox/update", form: "enabled=on&provider=gvisor&baseImage=memory-workspace%3Alatest", want: "/agents/a1/sandbox?updated=1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertBoostedRedirect(t, htmxPost(e, tc.target, tc.form), tc.want)
		})
	}
}

// The MCP endpoint's create/revoke/key-revoke forms live inside the boosted
// main; key create and rotate render the one-time reveal inline (no redirect).
func TestUIAgentMCPMutationsBoostedPostRedirectsViaHXRedirect(t *testing.T) {
	f := agentMCPFixture()
	s := &Server{cfg: Config{DefaultAgent: "memory"}, memory: f}
	e := agentMCPTestServer(s)

	cases := []struct {
		name   string
		target string
		want   string
	}{
		{name: "endpoint create", target: "/agents/a1/mcp-endpoint", want: "/agents/a1/settings/mcp?mcpCreated=1#mcp"},
		{name: "key revoke", target: "/agents/a1/mcp-endpoint/keys/k1/revoke", want: "/agents/a1/settings/mcp?keyRevoked=1#mcp"},
		{name: "endpoint revoke", target: "/agents/a1/mcp-endpoint/revoke", want: "/agents/a1/settings/mcp?mcpRevoked=1#mcp"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertBoostedRedirect(t, htmxPost(e, tc.target, ""), tc.want)
		})
	}
}

// The legacy agent Work settings route (/agents/:id/work/settings) commits the
// same definition a subpage save does; a boosted post must not get a bare 303.
func TestUIAgentWorkSettingsBoostedPostRedirectsViaHXRedirect(t *testing.T) {
	f := &fakeMemory{
		defs:   map[string]*AgentDefinition{"a1": {ID: "a1", Name: "diane"}},
		agents: []AgentDefinitionSummary{{ID: "a1", Name: "diane"}},
	}
	s := &Server{cfg: Config{DefaultAgent: "memory"}, memory: f}
	e := echo.New()
	e.POST("/agents/:id/work/settings", s.uiAgentWorkUpdateSettings)

	form := "workStatus.ready=todo&workRequiresReview=false&failureLimit=5&revisionLimit=7"
	assertBoostedRedirect(t, htmxPost(e, "/agents/a1/work/settings", form), "/agents/a1/work/settings?updated=1")
}

// The token scope-save and revoke forms on /settings/tokens are inside the
// boosted main; create and regenerate render the plaintext reveal inline.
func TestUIAPITokenMutationsBoostedPostRedirectsViaHXRedirect(t *testing.T) {
	f := apiTokenStore()
	s := &Server{cfg: Config{}, memory: f}
	e := apiTokensTestServer(s)

	cases := []struct {
		name   string
		target string
		form   string
		want   string
	}{
		{name: "scopes", target: "/settings/tokens/t1/scopes", form: "scopes=graph%3Aread&scopes=documents%3Awrite", want: "/settings/tokens?updated=1"},
		{name: "revoke", target: "/settings/tokens/t1/revoke", want: "/settings/tokens?updated=1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertBoostedRedirect(t, htmxPost(e, tc.target, tc.form), tc.want)
		})
	}
}

// The backup create and delete forms are inside the boosted main.
func TestUIBackupMutationsBoostedPostRedirectsViaHXRedirect(t *testing.T) {
	f := &fakeMemory{project: backupProject()}
	_, e := newBackupsEcho(f)

	assertBoostedRedirect(t, htmxPost(e, "/backups", "retentionDays=14"), "/backups?created=1")
	assertBoostedRedirect(t, htmxPost(e, "/backups/b1/delete", ""), "/backups?deleted=1")
}

// The Agent defaults form (Work settings) is the remedy 7.5's notice names:
// saving it rewrites the stored object types. It sits inside the boosted main
// too, so its success path must answer HX-Redirect rather than a bare 303 — the
// #1572 shape. #1582 already fixed the five families its sweep issue named
// (applyAgentSettingsSection, MCP, agent work, tokens, backups); this form is
// uiWorkAgentDefaults' own success path, which that change did not touch.
func TestUIWorkAgentDefaultsBoostedPostRedirectsViaHXRedirect(t *testing.T) {
	f := &fakeMemory{
		defs:   map[string]*AgentDefinition{"a1": {ID: "a1", Name: "diane"}},
		agents: []AgentDefinitionSummary{{ID: "a1", Name: "diane"}},
	}
	s := &Server{cfg: Config{DefaultAgent: "memory"}, memory: f}
	e := echo.New()
	e.POST("/work/settings/agents/:id", s.uiWorkAgentDefaults)

	assertBoostedRedirect(t, htmxPost(e, "/work/settings/agents/a1", ""), "/work/settings?updated=1")
	if f.updatedAgent == nil {
		t.Fatal("the boosted save must still persist the definition")
	}

	// A plain (unboosted) POST keeps the PRG 303 + Location the browser follows.
	f.updatedAgent = nil
	plain := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/work/settings/agents/a1", nil)
	e.ServeHTTP(plain, req)
	if plain.Code != http.StatusSeeOther {
		t.Fatalf("plain post status = %d, want 303", plain.Code)
	}
	if got := plain.Header().Get(echo.HeaderLocation); got != "/work/settings?updated=1" {
		t.Fatalf("plain post Location = %q, want /work/settings?updated=1", got)
	}
	if f.updatedAgent == nil {
		t.Fatal("the plain save must still persist the definition")
	}
}
