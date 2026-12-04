package cmd

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/emergent-company/emergent.memory/apps/cli/internal/client"
	"github.com/emergent-company/emergent.memory/apps/cli/internal/config"
	sdkskills "github.com/emergent-company/emergent.memory/apps/server/pkg/sdk/skills"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ---------------------------------------------------------------------------
// A skills API mock with the one endpoint these tests are about: POST
// /api/skills/import, scripted to behave like the real handler where the CLI
// depends on it (the commit round trip, select, the derived scope). It also
// serves the handful of routes a local import uses, so the discriminator test
// can prove a local path never reaches the import endpoint.
// ---------------------------------------------------------------------------

const (
	// sourceCommitA is the commit the first plan resolves to.
	sourceCommitA = "1111111111111111111111111111111111111111"
	// sourceCommitB is what the ref moves to between a plan and its confirm.
	sourceCommitB = "2222222222222222222222222222222222222222"
	// testProjectID is the project the CLI is contexted to.
	testProjectID = "p-1"
	// testDerivedOrgID is the organisation that project belongs to.
	testDerivedOrgID = "org-9"
)

// apiError is a refusal the mock answers with, in the app's error shape.
type apiError struct {
	status  int
	code    string
	message string
}

// sourceImportServer serves the skills REST surface the import command uses.
type sourceImportServer struct {
	mu sync.Mutex

	// bodies records every import request body, in order: the plan, then the
	// confirm, then (for a moved ref) the re-plan.
	bodies []sdkskills.ImportSkillRequest

	// currentCommit is what the source resolves to now. A confirm that names a
	// different commit is refused 409, exactly as the endpoint does.
	currentCommit string
	// movedTo, when set, is applied before the first confirm is served: it is
	// the ref moving between the plan and the confirm.
	movedTo string
	// movedCandidates, when set with movedTo, is what the source offers once the
	// ref has moved — the shape of a tree that moved and now conflicts.
	movedCandidates []sdkskills.ImportCandidatePlan

	// planErr/confirmErr, when set, answer that request with a refusal.
	planErr    *apiError
	confirmErr *apiError

	candidates   []sdkskills.ImportCandidatePlan
	planCalls    int
	confirmCalls int

	// install is the body a confirm answers with, when a test wants to script it.
	install sdkskills.ImportInstallResponse

	// Local-import surface.
	creates   []sdkskills.CreateSkillRequest
	filesPuts int
}

func newSourceImportServer(t *testing.T, commit string, candidates ...sdkskills.ImportCandidatePlan) (*httptest.Server, *sourceImportServer) {
	t.Helper()
	s := &sourceImportServer{currentCommit: commit, candidates: candidates}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/skills", s.handleSkills)
	mux.HandleFunc("/api/skills/import", s.handleImport)
	mux.HandleFunc("/api/skills/", s.handleSkillItem)
	mux.HandleFunc("/api/projects", s.handleProjects)
	mux.HandleFunc("/api/projects/", s.handleProjectItem)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, s
}

// handleProjects serves the project list the CLI reads to resolve a project
// name, and the organisation derivation's project read.
func (s *sourceImportServer) handleProjects(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, []map[string]any{
		{"id": testProjectID, "name": testProjectID, "orgId": testDerivedOrgID},
	})
}

// handleProjectItem serves GET /api/projects/{id} (the organisation derivation)
// and the project-scoped skill routes a local import uses.
func (s *sourceImportServer) handleProjectItem(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/projects/")
	id, tail, _ := strings.Cut(rest, "/")
	switch {
	case tail == "" && r.Method == http.MethodGet:
		writeJSON(w, http.StatusOK, map[string]any{"id": id, "name": "proj", "orgId": testDerivedOrgID})
	case tail == "skills" && r.Method == http.MethodGet:
		writeJSON(w, http.StatusOK, sdkskills.ListSkillsResponse{})
	case tail == "skills" && r.Method == http.MethodPost:
		var req sdkskills.CreateSkillRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		s.mu.Lock()
		s.creates = append(s.creates, req)
		s.mu.Unlock()
		writeJSON(w, http.StatusCreated, &sdkskills.Skill{ID: "skill-local", Name: req.Name, Description: req.Description, Content: req.Content, Metadata: req.Metadata})
	default:
		writeAPIError(w, apiError{http.StatusNotFound, "not_found", "not found"})
	}
}

func (s *sourceImportServer) handleSkills(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, sdkskills.ListSkillsResponse{})
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// handleSkillItem accepts a bundle upload: PUT /api/skills/{id}/files.
func (s *sourceImportServer) handleSkillItem(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/skills/")
	id, tail, _ := strings.Cut(rest, "/")
	if r.Method == http.MethodPut && tail == "files" {
		s.mu.Lock()
		s.filesPuts++
		s.mu.Unlock()
		writeJSON(w, http.StatusOK, &sdkskills.Skill{ID: id})
		return
	}
	writeAPIError(w, apiError{http.StatusNotFound, "not_found", "not found"})
}

func (s *sourceImportServer) handleImport(w http.ResponseWriter, r *http.Request) {
	var req sdkskills.ImportSkillRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}

	s.mu.Lock()
	s.bodies = append(s.bodies, req)

	if !req.Confirm {
		s.planCalls++
		if s.planErr != nil {
			err := *s.planErr
			s.mu.Unlock()
			writeAPIError(w, err)
			return
		}
		cands, err := planCandidates(s.candidates, req.Select, req.Name)
		scope := importScopeOf(req)
		commit := s.currentCommit
		s.mu.Unlock()
		if err != nil {
			writeAPIError(w, apiError{http.StatusBadRequest, "validation_error", err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, sdkskills.ImportPlanResponse{
			Plan:       true,
			Source:     sdkskills.ImportSourceInfo{Kind: "github", Identity: req.Source, Commit: commit},
			Commit:     commit,
			Scope:      scope,
			Candidates: cands,
		})
		return
	}

	// A confirm. The ref may have moved since the plan, which is the race the
	// plan's commit round trip exists to catch.
	if s.movedTo != "" {
		s.currentCommit = s.movedTo
		s.movedTo = ""
		if s.movedCandidates != nil {
			s.candidates = s.movedCandidates
		}
	}
	s.confirmCalls++
	if s.confirmErr != nil {
		err := *s.confirmErr
		s.mu.Unlock()
		writeAPIError(w, err)
		return
	}
	if req.Commit != "" && req.Commit != s.currentCommit {
		current := s.currentCommit
		s.mu.Unlock()
		writeAPIError(w, apiError{http.StatusConflict, "conflict", fmt.Sprintf(
			"the source moved: confirm names commit %q but github:acme/skills resolves to %q; re-plan and confirm the new commit",
			req.Commit, current)})
		return
	}
	install := s.install
	if len(install.Installed) == 0 {
		for _, cand := range planCandidatesOrAll(s.candidates, req.Select) {
			install.Installed = append(install.Installed, sdkskills.ImportInstalledSkill{
				ID: "skill-" + cand.Name, Name: cand.Name, Path: cand.Path, Created: cand.Action == sdkskills.ImportActionCreate,
			})
		}
	}
	install.Commit = s.currentCommit
	install.Scope = importScopeOf(req)
	install.Source = sdkskills.ImportSourceInfo{Kind: "github", Identity: req.Source, Commit: s.currentCommit}
	s.mu.Unlock()
	writeJSON(w, http.StatusCreated, install)
}

// importScopeOf is the server's scope resolution for this mock: a named scope is
// echoed, an omitted one is derived from the caller's project.
func importScopeOf(req sdkskills.ImportSkillRequest) sdkskills.ImportScope {
	switch req.Scope {
	case "project":
		return sdkskills.ImportScope{Kind: "project", ID: req.ScopeID}
	case "org":
		return sdkskills.ImportScope{Kind: "org", ID: req.ScopeID}
	case "global":
		return sdkskills.ImportScope{Kind: "global"}
	default:
		return sdkskills.ImportScope{Kind: "org", ID: testDerivedOrgID, Derived: true}
	}
}

// planCandidates narrows the offered candidates the way the endpoint's
// resolveImportSelection does: select matches a name or a path, and name applies
// only to a single candidate.
func planCandidates(cands []sdkskills.ImportCandidatePlan, selected []string, name string) ([]sdkskills.ImportCandidatePlan, error) {
	out := planCandidatesOrAll(cands, selected)
	for _, want := range selected {
		matched := false
		for _, cand := range cands {
			if cand.Name == want || (cand.Path != "" && cand.Path == want) {
				matched = true
				break
			}
		}
		if !matched {
			keys := make([]string, 0, len(cands))
			for _, c := range cands {
				keys = append(keys, c.Name)
			}
			return nil, fmt.Errorf("select entry %q names no candidate; candidates are: %s", want, strings.Join(keys, ", "))
		}
	}
	if name != "" {
		if len(out) != 1 {
			return nil, fmt.Errorf("name can only be given when exactly one candidate is selected; select one skill or drop name")
		}
		out[0].Name = name
	}
	return out, nil
}

func planCandidatesOrAll(cands []sdkskills.ImportCandidatePlan, selected []string) []sdkskills.ImportCandidatePlan {
	if len(selected) == 0 {
		return cands
	}
	out := make([]sdkskills.ImportCandidatePlan, 0, len(selected))
	for _, want := range selected {
		for _, cand := range cands {
			if cand.Name == want || (cand.Path != "" && cand.Path == want) {
				out = append(out, cand)
			}
		}
	}
	return out
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func writeAPIError(w http.ResponseWriter, e apiError) {
	writeJSON(w, e.status, map[string]any{"error": map[string]any{"code": e.code, "message": e.message}})
}

// ---------------------------------------------------------------------------
// Fixtures and flag plumbing
// ---------------------------------------------------------------------------

// sourcePlanPDF is a one-candidate plan with an executable file, a license and a
// mode to render.
func sourcePlanPDF(action string) sdkskills.ImportCandidatePlan {
	return sdkskills.ImportCandidatePlan{
		Path:        "skills/pdf",
		Name:        "pdf",
		Description: "Extract text from PDFs",
		License:     "MIT",
		Files: []sdkskills.ImportFilePlan{
			{Path: "SKILL.md", Size: 512, Mode: 0o644},
			{Path: "scripts/extract.sh", Size: 118, Mode: 0o755},
		},
		FileCount:     2,
		TotalBytes:    630,
		HasExecutable: true,
		Action:        action,
	}
}

// sourcePlanMulti is a three-skill repository, the shape --select exists for.
func sourcePlanMulti() []sdkskills.ImportCandidatePlan {
	return []sdkskills.ImportCandidatePlan{
		{Path: "skills/pdf", Name: "pdf", Description: "PDF", License: "MIT", Action: sdkskills.ImportActionCreate, FileCount: 1, Files: []sdkskills.ImportFilePlan{{Path: "SKILL.md", Size: 10, Mode: 0o644}}},
		{Path: "skills/docx", Name: "docx", Description: "DOCX", License: "MIT", Action: sdkskills.ImportActionCreate, FileCount: 1, Files: []sdkskills.ImportFilePlan{{Path: "SKILL.md", Size: 10, Mode: 0o644}}},
		{Path: "skills/xlsx", Name: "xlsx", Description: "XLSX", License: "MIT", Action: sdkskills.ImportActionCreate, FileCount: 1, Files: []sdkskills.ImportFilePlan{{Path: "SKILL.md", Size: 10, Mode: 0o644}}},
	}
}

// newSourceImportClient builds a CLI client the way getClient does — through
// client.New, with a config — because the scope resolution reads the client's
// project context (and, for a project token, whether it has one).
func newSourceImportClient(t *testing.T, serverURL string, projectID, projectToken string) *client.Client {
	t.Helper()
	cfg := &config.Config{ServerURL: serverURL, APIKey: "test-key", ProjectID: projectID, ProjectToken: projectToken}
	if projectToken != "" {
		cfg.APIKey = ""
	}
	c, err := client.New(cfg)
	require.NoError(t, err)
	return c
}

// resetSourceImportFlags zeroes the import flag values for one test and restores
// them afterwards. They are package-level vars bound to the command's flags, so
// a leaked --yes or --org would change the next test's meaning.
func resetSourceImportFlags(t *testing.T) {
	t.Helper()
	saved := []any{
		skillImportSelectFlag, skillImportRefFlag, skillImportTokenFlag, skillImportNameFlag,
		skillImportYesFlag, skillImportDryRunFlag, skillImportAllFlag,
		skillOrgFlag, skillProjectFlag, skillGlobalFlag,
		skillJSONFlag, output,
	}
	skillImportSelectFlag, skillImportRefFlag, skillImportTokenFlag, skillImportNameFlag = "", "", "", ""
	skillImportYesFlag, skillImportDryRunFlag, skillImportAllFlag = false, false, false
	skillOrgFlag, skillProjectFlag, skillGlobalFlag = "", "", false
	skillJSONFlag, output = false, ""
	t.Cleanup(func() {
		skillImportSelectFlag = saved[0].(string)
		skillImportRefFlag = saved[1].(string)
		skillImportTokenFlag = saved[2].(string)
		skillImportNameFlag = saved[3].(string)
		skillImportYesFlag = saved[4].(bool)
		skillImportDryRunFlag = saved[5].(bool)
		skillImportAllFlag = saved[6].(bool)
		skillOrgFlag = saved[7].(string)
		skillProjectFlag = saved[8].(string)
		skillGlobalFlag = saved[9].(bool)
		skillJSONFlag = saved[10].(bool)
		output = saved[11].(string)
	})
}

// runImportSkillSource drives importSkillSource and returns stdout, stderr and
// the error (which callers assert on, because a refusal is the expected outcome
// in half of these cases).
func runImportSkillSource(t *testing.T, c *client.Client, projectID, source string) (string, string, error) {
	t.Helper()
	var out, errOut bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.SetIn(strings.NewReader(""))
	err := importSkillSource(cmd, c, projectID, source)
	return out.String(), errOut.String(), err
}

// ---------------------------------------------------------------------------
// Form detection, --ref folding and --select parsing
// ---------------------------------------------------------------------------

func TestIsSkillSource(t *testing.T) {
	tests := []struct {
		arg  string
		want bool
	}{
		{"github:anthropics/skills@v1.2.0#skills/pdf", true},
		{"GITHUB:anthropics/skills", true},
		{"https://github.com/anthropics/skills/tree/main/skills/pdf", true},
		{"https://skills.example.com/pdf.tar.gz", true},
		{"https://skills.example.com/.well-known/agent-skills/index.json#pdf", true},
		{"./skills/pdf", false},
		{"skills/pdf", false},
		{"SKILL.md", false},
		{"/tmp/does-not-exist", false},
		{"ftp://example.com/x.zip", true}, // a scheme: the server owns the refusal
	}
	for _, tc := range tests {
		assert.Equal(t, tc.want, isSkillSource(tc.arg), "isSkillSource(%q)", tc.arg)
	}
}

func TestSkillSourceIsGitHub(t *testing.T) {
	assert.True(t, skillSourceIsGitHub("github:acme/skills#skills/pdf"))
	assert.True(t, skillSourceIsGitHub("https://github.com/acme/skills/tree/main/skills/pdf"))
	assert.False(t, skillSourceIsGitHub("https://skills.example.com/pdf.tar.gz"))
	assert.False(t, skillSourceIsGitHub("https://skills.example.com/.well-known/agent-skills/index.json#pdf"))
}

func TestApplySkillImportRef(t *testing.T) {
	got, err := applySkillImportRef("github:acme/skills#skills/pdf", "v1.2.0")
	require.NoError(t, err)
	assert.Equal(t, "github:acme/skills@v1.2.0#skills/pdf", got)

	got, err = applySkillImportRef("github:acme/skills", "main")
	require.NoError(t, err)
	assert.Equal(t, "github:acme/skills@main", got)

	// An already-named ref is a user error, not a silent override.
	_, err = applySkillImportRef("github:acme/skills@v1#p", "v2")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "@v1")

	// A tree URL carries its ref in its path.
	_, err = applySkillImportRef("https://github.com/acme/skills/tree/main/skills/pdf", "v2")
	require.Error(t, err)

	// A non-GitHub source has no ref to name.
	_, err = applySkillImportRef("https://skills.example.com/pdf.tar.gz", "v2")
	require.Error(t, err)

	got, err = applySkillImportRef("github:acme/skills", "")
	require.NoError(t, err)
	assert.Equal(t, "github:acme/skills", got)
}

func TestParseSkillImportSelect(t *testing.T) {
	got, err := parseSkillImportSelect(" pdf , skills/docx ,,")
	require.NoError(t, err)
	assert.Equal(t, []string{"pdf", "skills/docx"}, got)

	got, err = parseSkillImportSelect("")
	require.NoError(t, err)
	assert.Nil(t, got)

	_, err = parseSkillImportSelect(" , ")
	require.Error(t, err, "a --select that names nothing is not an empty selection")
}

// ---------------------------------------------------------------------------
// A source import: plan, then install, with the derived organisation named
// ---------------------------------------------------------------------------

func TestImportSkillSource_PlansThenInstallsIntoTheDerivedOrg(t *testing.T) {
	resetSourceImportFlags(t)
	skillImportYesFlag = true

	srv, s := newSourceImportServer(t, sourceCommitA, sourcePlanPDF(sdkskills.ImportActionCreate))
	c := newSourceImportClient(t, srv.URL, testProjectID, "")

	out, _, err := runImportSkillSource(t, c, testProjectID, "github:acme/skills#skills/pdf")
	require.NoError(t, err)

	// The plan names the organisation it installs into, and the project the
	// organisation was derived from — the destination is never implicit.
	assert.Contains(t, out, "Scope:      organisation org-9 (derived from project p-1)")
	assert.Contains(t, out, sourceCommitA, "the plan prints the full commit the confirm sends back")
	assert.Contains(t, out, "license: MIT")
	assert.Contains(t, out, "action:  create (installs a new skill)")
	assert.Contains(t, out, "0644", "files are listed with their modes")
	assert.Contains(t, out, "0755")
	assert.Contains(t, out, "scripts/extract.sh")
	assert.Contains(t, out, "its scripts run only in a sandbox", "the sandbox note is in the plan")
	assert.Contains(t, out, "Installed 1 skill(s) into organisation org-9 (derived from project p-1)")

	// Two requests: the plan, then the confirm, which carries the plan's commit
	// back so a moved ref is refused rather than installed.
	require.Len(t, s.bodies, 2)
	assert.Equal(t, "github:acme/skills#skills/pdf", s.bodies[0].Source)
	assert.Equal(t, "org", s.bodies[0].Scope)
	assert.Equal(t, testDerivedOrgID, s.bodies[0].ScopeID)
	assert.Empty(t, s.bodies[0].Commit)
	assert.Equal(t, sourceCommitA, s.bodies[1].Commit, "the confirm must round-trip the plan's commit")
	assert.Equal(t, 1, s.planCalls)
	assert.Equal(t, 1, s.confirmCalls)
}

func TestImportSkillSource_ExplicitScopeFlags(t *testing.T) {
	t.Run("org", func(t *testing.T) {
		resetSourceImportFlags(t)
		skillImportYesFlag = true
		skillOrgFlag = "org-explicit"

		srv, s := newSourceImportServer(t, sourceCommitA, sourcePlanPDF(sdkskills.ImportActionCreate))
		c := newSourceImportClient(t, srv.URL, "", "")

		out, _, err := runImportSkillSource(t, c, "", "github:acme/skills#skills/pdf")
		require.NoError(t, err)
		assert.Contains(t, out, "Scope:      organisation org-explicit")
		assert.Equal(t, "org", s.bodies[0].Scope)
		assert.Equal(t, "org-explicit", s.bodies[0].ScopeID)
	})

	t.Run("project", func(t *testing.T) {
		resetSourceImportFlags(t)
		skillImportYesFlag = true
		skillProjectFlag = testProjectID

		srv, s := newSourceImportServer(t, sourceCommitA, sourcePlanPDF(sdkskills.ImportActionCreate))
		c := newSourceImportClient(t, srv.URL, testProjectID, "")

		out, _, err := runImportSkillSource(t, c, testProjectID, "github:acme/skills#skills/pdf")
		require.NoError(t, err)
		assert.Contains(t, out, "Scope:      project p-1")
		assert.Equal(t, "project", s.bodies[0].Scope)
		assert.Equal(t, testProjectID, s.bodies[0].ScopeID)
	})

	t.Run("global", func(t *testing.T) {
		resetSourceImportFlags(t)
		skillImportYesFlag = true
		skillGlobalFlag = true

		srv, s := newSourceImportServer(t, sourceCommitA, sourcePlanPDF(sdkskills.ImportActionCreate))
		c := newSourceImportClient(t, srv.URL, "", "")

		out, _, err := runImportSkillSource(t, c, "", "github:acme/skills#skills/pdf")
		require.NoError(t, err)
		assert.Contains(t, out, "Scope:      global scope")
		assert.Equal(t, "global", s.bodies[0].Scope)
	})
}

// A project token cannot read the project it is bound to (no projects:read), so
// the request names no scope and the server derives the organisation, naming it
// in the response. The CLI prints the name the server resolved.
func TestImportSkillSource_ProjectTokenLetsTheServerDeriveTheOrg(t *testing.T) {
	resetSourceImportFlags(t)
	skillImportYesFlag = true

	srv, s := newSourceImportServer(t, sourceCommitA, sourcePlanPDF(sdkskills.ImportActionCreate))
	c := newSourceImportClient(t, srv.URL, testProjectID, "emt_project_token")

	out, _, err := runImportSkillSource(t, c, testProjectID, "github:acme/skills#skills/pdf")
	require.NoError(t, err)

	assert.Empty(t, s.bodies[0].Scope, "a project token's import names no scope")
	assert.Empty(t, s.bodies[0].ScopeID)
	assert.Contains(t, out, "Scope:      organisation org-9 (derived from project p-1)",
		"the organisation the server derived is named, not left implicit")
}

func TestImportSkillSource_NoScopeNoProjectIsRefused(t *testing.T) {
	resetSourceImportFlags(t)

	srv, s := newSourceImportServer(t, sourceCommitA, sourcePlanPDF(sdkskills.ImportActionCreate))
	c := newSourceImportClient(t, srv.URL, "", "")

	_, _, err := runImportSkillSource(t, c, "", "github:acme/skills#skills/pdf")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--org")
	assert.Empty(t, s.bodies)
}

func TestImportSkillSource_UnchangedSaysNothingToDo(t *testing.T) {
	resetSourceImportFlags(t)
	skillImportYesFlag = true

	srv, s := newSourceImportServer(t, sourceCommitA, sourcePlanPDF(sdkskills.ImportActionUnchanged))
	s.install = sdkskills.ImportInstallResponse{Installed: []sdkskills.ImportInstalledSkill{
		{ID: "skill-1", Name: "pdf", Path: "skills/pdf", Created: false},
	}}
	c := newSourceImportClient(t, srv.URL, testProjectID, "")

	out, _, err := runImportSkillSource(t, c, testProjectID, "github:acme/skills#skills/pdf")
	require.NoError(t, err)

	assert.Contains(t, out, "unchanged (nothing to do", "an unchanged candidate must not read as a create")
	assert.Contains(t, out, "already installed at this content — nothing written")
}

func TestImportSkillSource_DryRunWritesNothing(t *testing.T) {
	resetSourceImportFlags(t)
	skillImportDryRunFlag = true

	srv, s := newSourceImportServer(t, sourceCommitA, sourcePlanPDF(sdkskills.ImportActionCreate))
	c := newSourceImportClient(t, srv.URL, testProjectID, "")

	out, _, err := runImportSkillSource(t, c, testProjectID, "github:acme/skills#skills/pdf")
	require.NoError(t, err)

	assert.Contains(t, out, "Commit:", "the plan is still printed")
	assert.Contains(t, out, "Dry run: nothing installed.")
	require.Len(t, s.bodies, 1, "dry run sends the plan and nothing else")
	assert.Zero(t, s.confirmCalls, "dry run must never call the confirm")
}

func TestImportSkillSource_DryRunJSONIsThePlan(t *testing.T) {
	resetSourceImportFlags(t)
	skillImportDryRunFlag = true
	skillJSONFlag = true

	srv, s := newSourceImportServer(t, sourceCommitA, sourcePlanPDF(sdkskills.ImportActionCreate))
	c := newSourceImportClient(t, srv.URL, testProjectID, "")

	out, _, err := runImportSkillSource(t, c, testProjectID, "github:acme/skills#skills/pdf")
	require.NoError(t, err)

	var plan sdkskills.ImportPlanResponse
	require.NoError(t, json.Unmarshal([]byte(out), &plan), "a dry run with --json emits the plan, not prose: %s", out)
	assert.True(t, plan.Plan)
	assert.Equal(t, sourceCommitA, plan.Commit)
	require.Len(t, plan.Candidates, 1)
	assert.Zero(t, s.confirmCalls, "a JSON dry run writes nothing")
}

// A real import with --json is the install response and nothing else: the
// reviewer's reproduction decoded stdout with json.load and failed because the
// human plan was printed first. The whole stream is one document here, decoded
// the way a script decodes it.
func TestImportSkillSource_JSONInstallIsOneDocument(t *testing.T) {
	resetSourceImportFlags(t)
	skillImportYesFlag = true
	skillJSONFlag = true

	srv, s := newSourceImportServer(t, sourceCommitA, sourcePlanPDF(sdkskills.ImportActionCreate))
	c := newSourceImportClient(t, srv.URL, testProjectID, "")

	out, errOut, err := runImportSkillSource(t, c, testProjectID, "github:acme/skills#skills/pdf")
	require.NoError(t, err)

	var install sdkskills.ImportInstallResponse
	require.NoError(t, json.Unmarshal([]byte(out), &install),
		"a --json import must be exactly one decodable document, got: %q", out)
	assert.Equal(t, sourceCommitA, install.Commit)
	require.Len(t, install.Installed, 1)
	assert.Equal(t, "pdf", install.Installed[0].Name)

	// And the document is the whole of stdout: no plan, no install prose.
	assert.NotContains(t, out, "Scope:")
	assert.NotContains(t, out, "Candidates:")
	assert.NotContains(t, out, "Installed 1 skill(s)")
	assert.NotContains(t, out, "Dry run")
	assert.NotContains(t, errOut, "Scope:", "the plan is suppressed, not moved to stderr")
	assert.Equal(t, 1, s.confirmCalls)
}

// --json is a document mode, not a confirmation shortcut: without --yes the
// command still refuses off a terminal, and the refusal is a document a script
// decodes — an empty stdout is never what a --json caller has to interpret.
func TestImportSkillSource_JSONWithoutYesIsAConfirmationDocument(t *testing.T) {
	resetSourceImportFlags(t)
	skillJSONFlag = true
	t.Setenv("CI", "1")

	srv, s := newSourceImportServer(t, sourceCommitA, sourcePlanPDF(sdkskills.ImportActionCreate))
	c := newSourceImportClient(t, srv.URL, testProjectID, "")

	out, _, err := runImportSkillSource(t, c, testProjectID, "github:acme/skills#skills/pdf")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--yes")

	doc := decodeRefusalDocument(t, out)
	assert.Equal(t, refusalConfirmationRequired, doc.Code)
	assert.Contains(t, doc.Message, "--yes")
	assert.Contains(t, doc.Message, "--dry-run")
	assert.Zero(t, s.confirmCalls)
}

// A source that offers nothing to install is a decision, not a crash: the plan
// succeeds with zero candidates and the refusal is one document a script reads,
// distinct from a conflict or a failure.
func TestImportSkillSource_JSONEmptyPlanIsOneErrorDocument(t *testing.T) {
	resetSourceImportFlags(t)
	skillImportYesFlag = true
	skillJSONFlag = true

	srv, s := newSourceImportServer(t, sourceCommitA) // no candidates at all
	c := newSourceImportClient(t, srv.URL, testProjectID, "")

	out, _, err := runImportSkillSource(t, c, testProjectID, "github:acme/skills")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no candidates")

	doc := decodeRefusalDocument(t, out)
	assert.Equal(t, refusalSourceNoSkill, doc.Code)
	assert.Contains(t, doc.Message, "no candidates")
	assert.Zero(t, s.confirmCalls, "an empty plan must never reach the confirm")
}

// A conflicting plan is refused before the prompt, and --json says so as a
// document like every other decision after the plan.
func TestImportSkillSource_JSONConflictIsOneErrorDocument(t *testing.T) {
	resetSourceImportFlags(t)
	skillImportYesFlag = true
	skillJSONFlag = true

	cand := sourcePlanPDF(sdkskills.ImportActionCreate)
	cand.Conflict = true
	srv, s := newSourceImportServer(t, sourceCommitA, cand)
	c := newSourceImportClient(t, srv.URL, testProjectID, "")

	out, _, err := runImportSkillSource(t, c, testProjectID, "github:acme/skills#skills/pdf")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "all-or-nothing")

	doc := decodeRefusalDocument(t, out)
	assert.Equal(t, refusalConflict, doc.Code)
	assert.Contains(t, doc.Message, "all-or-nothing")
	assert.NotContains(t, out, "Scope:", "the plan prose must not be on the document stream")
	assert.Zero(t, s.confirmCalls)
}

// A declined prompt is the one refusal a unit test cannot reach through the
// command, because the prompt path needs a terminal; it goes through the same
// renderer, so it is exercised here directly.
func TestJsonRefusal_CancelledIsOneDocument(t *testing.T) {
	refusal := &importRefusal{code: refusalCancelled, message: "install cancelled — nothing was written"}

	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&out)

	assert.Same(t, refusal, jsonRefusal(cmd, true, refusal), "the error is returned unchanged, so the exit status is unchanged")
	doc := decodeRefusalDocument(t, out.String())
	assert.Equal(t, refusalCancelled, doc.Code)
	assert.Contains(t, doc.Message, "nothing was written")

	// Without --json the refusal stays text-only: no document on stdout.
	out.Reset()
	assert.Same(t, refusal, jsonRefusal(cmd, false, refusal))
	assert.Empty(t, out.String())
}

// decodeRefusalDocument decodes stdout as the one {"error":{"code","message"}}
// document a --json refusal emits.
func decodeRefusalDocument(t *testing.T, out string) struct {
	Code    string `json:"code"`
	Message string `json:"message"`
} {
	t.Helper()
	var doc struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &doc),
		"a refusal with --json is one decodable document, got: %q", out)
	return doc.Error
}

// A typed refusal with --json is a document too, so a script that captures
// stdout can read the code instead of parsing stderr.
func TestImportSkillSource_JSONMovedRefIsOneErrorDocument(t *testing.T) {
	resetSourceImportFlags(t)
	skillImportYesFlag = true
	skillJSONFlag = true

	srv, s := newSourceImportServer(t, sourceCommitA, sourcePlanPDF(sdkskills.ImportActionCreate))
	s.movedTo = sourceCommitB
	c := newSourceImportClient(t, srv.URL, testProjectID, "")

	out, _, err := runImportSkillSource(t, c, testProjectID, "github:acme/skills#skills/pdf")
	require.Error(t, err)

	var doc struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &doc),
		"a typed refusal with --json is one document, got: %q", out)
	assert.Equal(t, "conflict", doc.Error.Code)
	assert.Contains(t, doc.Error.Message, sourceCommitA)
	assert.Contains(t, doc.Error.Message, sourceCommitB)
	assert.Contains(t, doc.Error.Message, "nothing was installed")
	assert.NotContains(t, out, "Scope:", "the plan prose must not be on the document stream")
	assert.Equal(t, 1, s.confirmCalls)
}

// ---------------------------------------------------------------------------
// Confirmation and --yes
// ---------------------------------------------------------------------------

func TestImportSkillSource_RefusesWithoutYesOnANonTTY(t *testing.T) {
	resetSourceImportFlags(t)
	t.Setenv("CI", "1") // deterministic non-interactive, whatever the runner's stdin is

	srv, s := newSourceImportServer(t, sourceCommitA, sourcePlanPDF(sdkskills.ImportActionCreate))
	c := newSourceImportClient(t, srv.URL, testProjectID, "")

	out, _, err := runImportSkillSource(t, c, testProjectID, "github:acme/skills#skills/pdf")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--yes")
	assert.Contains(t, out, "Commit:", "the plan is printed before the refusal")
	assert.Zero(t, s.confirmCalls, "nothing may be written without --yes")

	var refusal *importRefusal
	require.ErrorAs(t, err, &refusal, "the refusal carries a code for the JSON renderer")
	assert.Equal(t, refusalConfirmationRequired, refusal.code)
}

func TestImportSkillSource_YesDoesNotPrompt(t *testing.T) {
	resetSourceImportFlags(t)
	skillImportYesFlag = true
	t.Setenv("CI", "1")

	srv, s := newSourceImportServer(t, sourceCommitA, sourcePlanPDF(sdkskills.ImportActionCreate))
	c := newSourceImportClient(t, srv.URL, testProjectID, "")

	out, _, err := runImportSkillSource(t, c, testProjectID, "github:acme/skills#skills/pdf")
	require.NoError(t, err)
	assert.NotContains(t, out, "[y/N]", "--yes must not ask")
	assert.Equal(t, 1, s.confirmCalls)
}

// ---------------------------------------------------------------------------
// A conflict is refused before the confirm
// ---------------------------------------------------------------------------

func TestImportSkillSource_ConflictRefusesBeforeConfirm(t *testing.T) {
	resetSourceImportFlags(t)
	skillImportYesFlag = true

	cand := sourcePlanPDF(sdkskills.ImportActionCreate)
	cand.Conflict = true
	srv, s := newSourceImportServer(t, sourceCommitA, cand)
	c := newSourceImportClient(t, srv.URL, testProjectID, "")

	out, _, err := runImportSkillSource(t, c, testProjectID, "github:acme/skills#skills/pdf")
	require.Error(t, err)
	assert.Contains(t, out, "conflict:", "every conflict is in the plan")
	assert.Contains(t, err.Error(), "all-or-nothing")
	assert.Zero(t, s.confirmCalls)
}

// ---------------------------------------------------------------------------
// D3 — the plan's commit round-trips, so a moved ref is a 409 that names the
// new commit and installs nothing
// ---------------------------------------------------------------------------

func TestImportSkillSource_MovedRefRendersNewCommitAndDoesNotInstall(t *testing.T) {
	resetSourceImportFlags(t)
	skillImportYesFlag = true

	srv, s := newSourceImportServer(t, sourceCommitA, sourcePlanPDF(sdkskills.ImportActionCreate))
	s.movedTo = sourceCommitB // the ref moves between the plan and the confirm
	c := newSourceImportClient(t, srv.URL, testProjectID, "")

	out, _, err := runImportSkillSource(t, c, testProjectID, "github:acme/skills#skills/pdf")
	require.Error(t, err)
	assert.Contains(t, out, sourceCommitA, "the plan printed the commit it reviewed")
	assert.Contains(t, err.Error(), "conflict", "the machine code is visible")
	assert.Contains(t, err.Error(), sourceCommitB, "the refusal names the new commit")
	assert.Contains(t, err.Error(), "nothing was installed")

	// plan, confirm, re-plan: the re-plan must carry no commit, or the endpoint
	// would refuse it for the same reason.
	require.Len(t, s.bodies, 3)
	assert.Equal(t, sourceCommitA, s.bodies[1].Commit)
	assert.Empty(t, s.bodies[2].Commit, "the re-plan drops the stale commit")
	assert.Equal(t, 1, s.confirmCalls, "the CLI does not install the moved tree")
}

// ---------------------------------------------------------------------------
// --select narrows a multi-candidate plan
// ---------------------------------------------------------------------------

func TestImportSkillSource_SelectNarrowsAMultiCandidatePlan(t *testing.T) {
	resetSourceImportFlags(t)
	skillImportYesFlag = true
	skillImportSelectFlag = "pdf"

	srv, s := newSourceImportServer(t, sourceCommitA, sourcePlanMulti()...)
	c := newSourceImportClient(t, srv.URL, testProjectID, "")

	out, _, err := runImportSkillSource(t, c, testProjectID, "github:acme/skills")
	require.NoError(t, err)

	assert.Contains(t, out, "Candidates: 1", "the plan reports only the selected candidate")
	assert.Contains(t, out, "pdf")
	assert.NotContains(t, out, "docx")
	assert.Equal(t, []string{"pdf"}, s.bodies[0].Select)

	// The confirm carries the same selection, so the install writes one row.
	assert.Equal(t, []string{"pdf"}, s.bodies[1].Select)
	assert.Contains(t, out, "Installed 1 skill(s)")
}

func TestImportSkillSource_SelectUnknownNameIsRefused(t *testing.T) {
	resetSourceImportFlags(t)
	skillImportYesFlag = true
	skillImportSelectFlag = "sql"

	srv, s := newSourceImportServer(t, sourceCommitA, sourcePlanMulti()...)
	c := newSourceImportClient(t, srv.URL, testProjectID, "")

	_, _, err := runImportSkillSource(t, c, testProjectID, "github:acme/skills")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no candidate")
	assert.Contains(t, err.Error(), "pdf, docx, xlsx", "the refusal names what the source offered")
	assert.Zero(t, s.confirmCalls)
}

func TestImportSkillSource_NameIsSentOnlyWithOneCandidate(t *testing.T) {
	resetSourceImportFlags(t)
	skillImportYesFlag = true
	skillImportSelectFlag = "pdf"
	skillImportNameFlag = "pdf-extract"

	srv, s := newSourceImportServer(t, sourceCommitA, sourcePlanMulti()...)
	c := newSourceImportClient(t, srv.URL, testProjectID, "")

	out, _, err := runImportSkillSource(t, c, testProjectID, "github:acme/skills")
	require.NoError(t, err)
	assert.Contains(t, out, "pdf-extract")
	assert.Equal(t, "pdf-extract", s.bodies[0].Name)
}

// ---------------------------------------------------------------------------
// --token: a GitHub credential, refused elsewhere, never in any output
// ---------------------------------------------------------------------------

func TestImportSkillSource_TokenGoesToGitHubAndIsNeverPrinted(t *testing.T) {
	resetSourceImportFlags(t)
	skillImportYesFlag = true
	const secret = "ghp_SUPERSECRETTOKEN"
	skillImportTokenFlag = secret

	srv, s := newSourceImportServer(t, sourceCommitA, sourcePlanPDF(sdkskills.ImportActionCreate))
	c := newSourceImportClient(t, srv.URL, testProjectID, "")

	out, errOut, err := runImportSkillSource(t, c, testProjectID, "github:acme/private#skills/pdf")
	require.NoError(t, err)

	if strings.Contains(out+errOut, secret) {
		t.Fatalf("the token must appear in no output:\nstdout: %s\nstderr: %s", out, errOut)
	}
	require.Len(t, s.bodies, 2)
	assert.Equal(t, secret, s.bodies[0].Token, "the plan carries the token to the server's GitHub hop")
	assert.Equal(t, secret, s.bodies[1].Token)
}

func TestImportSkillSource_TokenRefusedForANonGitHubSource(t *testing.T) {
	resetSourceImportFlags(t)
	const secret = "ghp_SUPERSECRETTOKEN"
	skillImportTokenFlag = secret

	// A server that proves the refusal is local: no request may reach it.
	srv, s := newSourceImportServer(t, sourceCommitA, sourcePlanPDF(sdkskills.ImportActionCreate))
	c := newSourceImportClient(t, srv.URL, testProjectID, "")

	_, _, err := runImportSkillSource(t, c, testProjectID, "https://skills.example.com/pdf.tar.gz")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "GitHub credential")
	assert.NotContains(t, err.Error(), secret, "the refusal must not echo the credential")
	assert.Empty(t, s.bodies, "nothing is sent when the credential cannot be used")
}

// ---------------------------------------------------------------------------
// A refusal renders the machine code, so a script can branch on it
// ---------------------------------------------------------------------------

func TestImportSkillSource_RefusalCarriesTheCode(t *testing.T) {
	resetSourceImportFlags(t)
	skillImportYesFlag = true

	srv, s := newSourceImportServer(t, sourceCommitA)
	s.planErr = &apiError{http.StatusUnprocessableEntity, "source_host_not_allowed",
		`source host "skills.example.com" is not in SKILL_IMPORT_ALLOWED_HOSTS`}
	c := newSourceImportClient(t, srv.URL, testProjectID, "")

	_, _, err := runImportSkillSource(t, c, testProjectID, "https://skills.example.com/pdf.tar.gz")
	require.Error(t, err)
	assert.Equal(t, `source_host_not_allowed: source host "skills.example.com" is not in SKILL_IMPORT_ALLOWED_HOSTS`, err.Error())
}

// ---------------------------------------------------------------------------
// The positional discriminator: a local path keeps today's client-side import
// ---------------------------------------------------------------------------

func TestImportSkillArg_LocalDirectoryUploadsClientSide(t *testing.T) {
	resetSourceImportFlags(t)

	srv, s := newSourceImportServer(t, sourceCommitA)
	c := newSourceImportClient(t, srv.URL, testProjectID, "")

	dir := writeSkillFixture(t, t.TempDir(), "deploy-checklist")

	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	require.NoError(t, importSkillArg(cmd, c, testProjectID, "", dir))

	assert.Contains(t, out.String(), "Imported 'deploy-checklist' (3 file(s))")
	require.Len(t, s.creates, 1, "the local path creates the skill through the project-scoped route")
	assert.Equal(t, "deploy-checklist", s.creates[0].Name)
	require.Len(t, s.creates[0].Files, 3, "the bundle travels with the atomic create")
	assert.Zero(t, s.filesPuts, "the create carries the bundle; there is no second round trip")
	assert.Zero(t, s.planCalls+s.confirmCalls, "a local path must not reach the import endpoint")
}

func TestImportSkillArg_UnknownArgNamesBothForms(t *testing.T) {
	resetSourceImportFlags(t)

	srv, s := newSourceImportServer(t, sourceCommitA)
	c := newSourceImportClient(t, srv.URL, testProjectID, "")

	missing := filepath.Join(t.TempDir(), "no-such-skill")
	cmd := &cobra.Command{}
	err := importSkillArg(cmd, c, testProjectID, "", missing)
	require.Error(t, err)
	assert.Contains(t, err.Error(), missing)
	assert.Contains(t, err.Error(), "neither a local path")
	assert.Contains(t, err.Error(), "github:owner/repo[@ref][#path]")
	assert.Contains(t, err.Error(), "no such file or directory", "it says which interpretation failed")
	assert.Empty(t, s.bodies, "an unknown argument is never sent anywhere")
}

func TestImportSkillArg_LocalPathRefusesSourceOnlyFlags(t *testing.T) {
	resetSourceImportFlags(t)
	skillImportDryRunFlag = true

	srv, _ := newSourceImportServer(t, sourceCommitA)
	c := newSourceImportClient(t, srv.URL, testProjectID, "")

	dir := writeSkillFixture(t, t.TempDir(), "deploy-checklist")
	cmd := &cobra.Command{}
	err := importSkillArg(cmd, c, testProjectID, "", dir)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--dry-run")
}

// An argument can be both an existing path and a source spelling. os.Stat is the
// discriminator, so the path wins — and the ordering is the whole guarantee: with
// the checks the other way round both of these would take the plan/confirm branch
// and install a directory from the platform's own servers.
func TestImportSkillArg_ExistingPathWinsOverASourceSpelling(t *testing.T) {
	for _, tc := range []struct {
		name string
		// spelling is the argument as typed, relative to the working directory.
		spelling string
		// components are the path segments the spelling resolves to on disk.
		components []string
	}{
		{
			name:       "a shorthand",
			spelling:   "github:acme/skills",
			components: []string{"github:acme", "skills"},
		},
		{
			name:       "an https archive url",
			spelling:   "https://skills.example.com/pdf",
			components: []string{"https:", "skills.example.com", "pdf"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetSourceImportFlags(t)

			srv, s := newSourceImportServer(t, sourceCommitA)
			c := newSourceImportClient(t, srv.URL, testProjectID, "")

			root := t.TempDir()
			// The frontmatter name and the directory name must agree, exactly as
			// any local import requires, so the fixture is built under the name
			// the last path segment will have.
			leaf := tc.components[len(tc.components)-1]
			built := writeSkillFixture(t, root, leaf)
			dir := root
			for _, part := range tc.components {
				dir = filepath.Join(dir, part)
			}
			require.NoError(t, os.MkdirAll(filepath.Dir(dir), 0o755))
			require.NoError(t, os.Rename(built, dir))

			// The argument really is a source spelling, so only the stat can be
			// what keeps it local.
			require.True(t, isSkillSource(tc.spelling), "%q is a source form", tc.spelling)
			t.Chdir(root)

			var out bytes.Buffer
			cmd := &cobra.Command{}
			cmd.SetOut(&out)
			cmd.SetErr(&out)
			require.NoError(t, importSkillArg(cmd, c, testProjectID, "", tc.spelling))

			assert.Contains(t, out.String(), "Imported '"+leaf+"'")
			require.Len(t, s.creates, 1, "an existing path takes the client-side upload")
			require.Len(t, s.creates[0].Files, 3, "the bundle travels with the atomic create")
			assert.Zero(t, s.filesPuts, "the create carries the bundle; there is no second round trip")
			assert.Zero(t, s.planCalls+s.confirmCalls, "an existing path must never reach the import endpoint")
		})
	}
}

// A 409 on the confirm is a moved ref or a name conflict, and the re-plan's commit
// tells them apart: a conflict resolves the same commit, so the server's message
// (which names the row holding the name) is the one that reaches the user.
func TestImportSkillSource_ConfirmConflictIsReportedAsAConflictNotAMove(t *testing.T) {
	resetSourceImportFlags(t)
	skillImportYesFlag = true

	srv, s := newSourceImportServer(t, sourceCommitA, sourcePlanPDF(sdkskills.ImportActionCreate))
	s.confirmErr = &apiError{http.StatusConflict, "conflict",
		`a skill named "pdf" already exists in this scope`}
	c := newSourceImportClient(t, srv.URL, testProjectID, "")

	_, _, err := runImportSkillSource(t, c, testProjectID, "github:acme/skills#skills/pdf")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "conflict", "the machine code is visible")
	assert.Contains(t, err.Error(), `already exists`, "the server's message names the row")
	assert.NotContains(t, err.Error(), "the source moved", "an unmoved ref is not reported as a move")
	assert.NotContains(t, err.Error(), sourceCommitB)

	// plan, confirm, re-plan: the re-plan is how the CLI learns the ref did not
	// move, and nothing is installed.
	require.Len(t, s.bodies, 3)
	assert.Equal(t, 1, s.confirmCalls)
}
