package skills_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/emergent-company/emergent.memory/apps/server/pkg/sdk"
	sdkerrors "github.com/emergent-company/emergent.memory/apps/server/pkg/sdk/errors"
	"github.com/emergent-company/emergent.memory/apps/server/pkg/sdk/skills"
	"github.com/emergent-company/emergent.memory/apps/server/pkg/sdk/testutil"
)

// Fixtures shared by the import tests. The commit is a full lowercase SHA, the
// ids are UUIDs, and the token is a GitHub credential that must reach the body
// and nowhere else.
const (
	importCommit  = "3f2b1c9e7a4d5b6c8e0f1a2b3c4d5e6f7a8b9c0d"
	importSkillID = "8a1f0c2e-4b3d-4e5f-9a6b-7c8d9e0f1a2b"
	importDocxID  = "1c2d3e4f-5a6b-4c7d-8e9f-0a1b2c3d4e5f"
	importOrgID   = "b2c3d4e5-f6a7-4b8c-9d0e-1f2a3b4c5d6e"
	importToken   = "ghp_importTokenValue123"
)

// importPlanJSON is the wire body a plan answers with, written as literal JSON
// on purpose: a body marshalled from this package's own types would let a wrong
// JSON tag pass its own round trip.
func importPlanJSON() string {
	return fmt.Sprintf(`{
  "plan": true,
  "source": {
    "kind": "github",
    "identity": "github:anthropics/skills:skills/pdf",
    "commit": %[1]q,
    "url": "https://github.com/anthropics/skills/tree/%[1]s/skills/pdf"
  },
  "commit": %[1]q,
  "scope": {"kind": "org", "id": %[2]q, "derived": true},
  "candidates": [
    {
      "path": "skills/pdf",
      "name": "pdf",
      "description": "Fill in and read PDF forms",
      "license": "MIT",
      "files": [
        {"path": "references/api.md", "size": 2048, "mode": 420},
        {"path": "scripts/fill.sh", "size": 128, "mode": 493}
      ],
      "file_count": 2,
      "total_bytes": 2176,
      "has_executable": true,
      "conflict": false,
      "action": "unchanged",
      "warnings": ["this bundle contains an executable file (mode 0755); its scripts run only in a sandbox"]
    }
  ],
  "warnings": ["this bundle contains an executable file (mode 0755); its scripts run only in a sandbox"]
}`, importCommit, importOrgID)
}

// importInstallJSON is the wire body a confirm answers with. The first entry is
// an unchanged re-install (created false), the second a real create.
func importInstallJSON() string {
	return fmt.Sprintf(`{
  "installed": [
    {"id": %[2]q, "name": "pdf", "path": "skills/pdf", "created": false},
    {"id": %[3]q, "name": "docx", "path": "skills/docx", "created": true}
  ],
  "scope": {"kind": "org", "id": %[4]q},
  "source": {
    "kind": "github",
    "identity": "github:anthropics/skills",
    "commit": %[1]q,
    "url": "https://github.com/anthropics/skills/tree/%[1]s"
  },
  "commit": %[1]q
}`, importCommit, importSkillID, importDocxID, importOrgID)
}

// writeBody answers with a raw JSON body, so a test pins the server's wire shape
// rather than this package's struct tags.
func writeBody(t *testing.T, w http.ResponseWriter, status int, body string) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if _, err := w.Write([]byte(body)); err != nil {
		t.Fatalf("write body: %v", err)
	}
}

// readBodyKeys decodes the request body into its raw keys, so a test can assert
// which keys were sent and which were not.
func readBodyKeys(t *testing.T, r *http.Request) map[string]json.RawMessage {
	t.Helper()
	var body map[string]json.RawMessage
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		t.Fatalf("decode request body: %v", err)
	}
	return body
}

func sortedKeys(body map[string]json.RawMessage) []string {
	keys := make([]string, 0, len(body))
	for k := range body {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// TestPlanImport_SendsNoConfirmAndDecodesPlan pins the plan request on the wire:
// POST /api/skills/import, the caller's keys, no `confirm` key at all even when
// the caller set it, and the credential in the body — then decodes the realistic
// plan body, whose candidate is an unchanged re-install.
func TestPlanImport_SendsNoConfirmAndDecodesPlan(t *testing.T) {
	mock := testutil.NewMockServer(t)
	defer mock.Close()

	mock.On("POST", "/api/skills/import", func(w http.ResponseWriter, r *http.Request) {
		testutil.AssertMethod(t, r, http.MethodPost)
		if r.URL.Path != "/api/skills/import" {
			t.Errorf("path = %q, want /api/skills/import", r.URL.Path)
		}
		if ct := r.Header.Get("Content-Type"); ct != "application/json" {
			t.Errorf("Content-Type = %q, want application/json", ct)
		}
		// The token is a body field: it must never ride in the URL or a header.
		if r.URL.RawQuery != "" {
			t.Errorf("request carried a query string %q; the token travels in the body", r.URL.RawQuery)
		}
		for name, values := range r.Header {
			for _, v := range values {
				if strings.Contains(v, importToken) {
					t.Errorf("header %s carries the GitHub token", name)
				}
			}
		}

		body := readBodyKeys(t, r)
		wantKeys := []string{"commit", "scope", "scope_id", "select", "source", "token"}
		if got := sortedKeys(body); !slices.Equal(got, wantKeys) {
			t.Errorf("body keys = %v, want %v (confirm must be absent from a plan)", got, wantKeys)
		}
		if _, ok := body["confirm"]; ok {
			t.Errorf("plan request sent confirm; a plan must not carry write intent")
		}
		if got := string(body["source"]); got != `"github:anthropics/skills@v1.2.0#skills/pdf"` {
			t.Errorf("source = %s", got)
		}
		if got := string(body["scope"]); got != `"org"` {
			t.Errorf("scope = %s", got)
		}
		if got := string(body["scope_id"]); got != `"`+importOrgID+`"` {
			t.Errorf("scope_id = %s", got)
		}
		if got := string(body["select"]); got != `["pdf"]` {
			t.Errorf("select = %s, want [\"pdf\"]", got)
		}
		if got := string(body["commit"]); got != `"`+importCommit+`"` {
			t.Errorf("commit = %s", got)
		}
		if got := string(body["token"]); got != `"`+importToken+`"` {
			t.Errorf("token = %s", got)
		}

		writeBody(t, w, http.StatusOK, importPlanJSON())
	})

	// Confirm is deliberately set here: the guarantee the two entry points exist
	// for is that a caller cannot turn a plan into a write, so the plan's request
	// value says "confirm" and the wire still must not carry it.
	req := &skills.ImportSkillRequest{
		Source:  "github:anthropics/skills@v1.2.0#skills/pdf",
		Scope:   "org",
		ScopeID: importOrgID,
		Confirm: true,
		Select:  []string{"pdf"},
		Commit:  importCommit,
		Token:   importToken,
	}
	got, err := newSkillsClient(t, mock.URL).PlanImport(context.Background(), req)
	if err != nil {
		t.Fatalf("PlanImport() error = %v", err)
	}
	if !req.Confirm {
		t.Errorf("PlanImport mutated the caller's request (confirm = false)")
	}

	if !got.Plan {
		t.Errorf("plan = false, want true")
	}
	if got.Commit != importCommit {
		t.Errorf("commit = %q, want %q", got.Commit, importCommit)
	}
	if got.Source.Kind != skills.ImportSourceKindGitHub ||
		got.Source.Identity != "github:anthropics/skills:skills/pdf" {
		t.Errorf("source = %+v", got.Source)
	}
	if got.Source.URL != "https://github.com/anthropics/skills/tree/"+importCommit+"/skills/pdf" {
		t.Errorf("source url = %q", got.Source.URL)
	}
	if got.Scope.Kind != "org" || got.Scope.ID != importOrgID || !got.Scope.Derived {
		t.Errorf("scope = %+v, want org %s derived", got.Scope, importOrgID)
	}
	if len(got.Candidates) != 1 {
		t.Fatalf("candidates = %d, want 1", len(got.Candidates))
	}
	cand := got.Candidates[0]
	if cand.Name != "pdf" || cand.Path != "skills/pdf" || cand.License != "MIT" {
		t.Errorf("candidate = %+v", cand)
	}
	if cand.Action != skills.ImportActionUnchanged {
		t.Errorf("action = %q, want %q", cand.Action, skills.ImportActionUnchanged)
	}
	if cand.Conflict {
		t.Errorf("conflict = true, want false")
	}
	if !cand.HasExecutable {
		t.Errorf("has_executable = false, want true")
	}
	if cand.FileCount != 2 || cand.TotalBytes != 2176 {
		t.Errorf("file_count = %d, total_bytes = %d", cand.FileCount, cand.TotalBytes)
	}
	if len(cand.Files) != 2 {
		t.Fatalf("files = %d, want 2", len(cand.Files))
	}
	if cand.Files[0].Path != "references/api.md" || cand.Files[0].Size != 2048 || cand.Files[0].Mode != 420 {
		t.Errorf("files[0] = %+v", cand.Files[0])
	}
	if cand.Files[1].Path != "scripts/fill.sh" || cand.Files[1].Mode != 493 {
		t.Errorf("files[1] = %+v (mode 493 is 0755)", cand.Files[1])
	}
	if len(cand.Warnings) == 0 || !strings.Contains(cand.Warnings[0], "sandbox") {
		t.Errorf("warnings = %v, want the sandbox note", cand.Warnings)
	}
	if len(got.Warnings) == 0 {
		t.Errorf("plan warnings = none, want the candidate's warnings")
	}
}

// TestImportSource_SendsConfirmAndDecodesInstall pins the confirm request and
// decodes the install body, including the entry an idempotent re-install reports
// (created false) beside a real create.
func TestImportSource_SendsConfirmAndDecodesInstall(t *testing.T) {
	mock := testutil.NewMockServer(t)
	defer mock.Close()

	mock.On("POST", "/api/skills/import", func(w http.ResponseWriter, r *http.Request) {
		testutil.AssertMethod(t, r, http.MethodPost)
		if r.URL.Path != "/api/skills/import" {
			t.Errorf("path = %q, want /api/skills/import", r.URL.Path)
		}
		body := readBodyKeys(t, r)
		wantKeys := []string{"confirm", "scope", "source", "token"}
		if got := sortedKeys(body); !slices.Equal(got, wantKeys) {
			t.Errorf("body keys = %v, want %v", got, wantKeys)
		}
		if got := string(body["confirm"]); got != "true" {
			t.Errorf("confirm = %s, want true", got)
		}
		if got := string(body["source"]); got != `"github:anthropics/skills"` {
			t.Errorf("source = %s", got)
		}
		if got := string(body["scope"]); got != `"org"` {
			t.Errorf("scope = %s", got)
		}
		if got := string(body["token"]); got != `"`+importToken+`"` {
			t.Errorf("token = %s", got)
		}

		writeBody(t, w, http.StatusCreated, importInstallJSON())
	})

	req := &skills.ImportSkillRequest{
		Source: "github:anthropics/skills",
		Scope:  "org",
		Token:  importToken,
	}
	got, err := newSkillsClient(t, mock.URL).ImportSource(context.Background(), req)
	if err != nil {
		t.Fatalf("ImportSource() error = %v", err)
	}

	// The entry point owns the flag: it must not have mutated the caller's value.
	if req.Confirm {
		t.Errorf("ImportSource mutated the caller's request (confirm = true)")
	}

	if len(got.Installed) != 2 {
		t.Fatalf("installed = %d, want 2", len(got.Installed))
	}
	unchanged := got.Installed[0]
	if unchanged.ID != importSkillID || unchanged.Name != "pdf" || unchanged.Path != "skills/pdf" {
		t.Errorf("installed[0] = %+v", unchanged)
	}
	if unchanged.Created {
		t.Errorf("installed[0].created = true, want false for an unchanged re-install")
	}
	created := got.Installed[1]
	if created.ID != importDocxID || created.Name != "docx" || !created.Created {
		t.Errorf("installed[1] = %+v, want a create", created)
	}
	if got.Scope.Kind != "org" || got.Scope.ID != importOrgID || got.Scope.Derived {
		t.Errorf("scope = %+v", got.Scope)
	}
	if got.Source.Kind != skills.ImportSourceKindGitHub || got.Source.Identity != "github:anthropics/skills" {
		t.Errorf("source = %+v", got.Source)
	}
	if got.Commit != importCommit {
		t.Errorf("commit = %q, want %q", got.Commit, importCommit)
	}
}

// TestImportSource_ConflictCodeRoundTrips pins that a 409 keeps the API's machine
// code, so a caller can tell a name conflict from a moved ref, and that the
// credential never reaches the error text.
func TestImportSource_ConflictCodeRoundTrips(t *testing.T) {
	mock := testutil.NewMockServer(t)
	defer mock.Close()

	mock.OnJSON("POST", "/api/skills/import", http.StatusConflict, map[string]any{
		"error": map[string]any{
			"code":    "conflict",
			"message": `the skill name "pdf" is already used by a skill from another source; rename it with name, or drop it from select`,
		},
	})

	_, err := newSkillsClient(t, mock.URL).ImportSource(context.Background(), &skills.ImportSkillRequest{
		Source: "github:anthropics/skills#skills/pdf",
		Scope:  "org",
		Token:  importToken,
	})
	if err == nil {
		t.Fatal("ImportSource() error = nil, want the 409")
	}
	var apiErr *sdkerrors.Error
	if !errors.As(err, &apiErr) {
		t.Fatalf("error = %T %v, want *sdkerrors.Error", err, err)
	}
	if apiErr.StatusCode != http.StatusConflict {
		t.Errorf("status = %d, want 409", apiErr.StatusCode)
	}
	if apiErr.Code != "conflict" {
		t.Errorf("code = %q, want conflict", apiErr.Code)
	}
	if got := skills.ErrorCode(err); got != "conflict" {
		t.Errorf("skills.ErrorCode(err) = %q, want conflict", got)
	}
	if !strings.Contains(apiErr.Message, "another source") {
		t.Errorf("message = %q, want the server's explanation", apiErr.Message)
	}
	if strings.Contains(err.Error(), importToken) {
		t.Errorf("error text echoes the GitHub token: %v", err)
	}
}

// TestPlanImport_SourceInvalidTreeCodeRoundTrips pins the 422 source code a plan
// carries for a resolved tree that cannot be imported.
func TestPlanImport_SourceInvalidTreeCodeRoundTrips(t *testing.T) {
	mock := testutil.NewMockServer(t)
	defer mock.Close()

	mock.OnJSON("POST", "/api/skills/import", http.StatusUnprocessableEntity, map[string]any{
		"error": map[string]any{
			"code":    skills.CodeSourceInvalidTree,
			"message": "the SKILL.md at the root of this source cannot be imported: frontmatter has no name",
		},
	})

	_, err := newSkillsClient(t, mock.URL).PlanImport(context.Background(), &skills.ImportSkillRequest{
		Source: "github:anthropics/skills#skills/pdf",
		Scope:  "org",
	})
	if err == nil {
		t.Fatal("PlanImport() error = nil, want the 422")
	}
	var apiErr *sdkerrors.Error
	if !errors.As(err, &apiErr) {
		t.Fatalf("error = %T %v, want *sdkerrors.Error", err, err)
	}
	if apiErr.StatusCode != http.StatusUnprocessableEntity {
		t.Errorf("status = %d, want 422", apiErr.StatusCode)
	}
	if got := skills.ErrorCode(err); got != skills.CodeSourceInvalidTree {
		t.Errorf("skills.ErrorCode(err) = %q, want %q", got, skills.CodeSourceInvalidTree)
	}
	if got := skills.ErrorCode(errors.New("not an API error")); got != "" {
		t.Errorf("skills.ErrorCode(non-API error) = %q, want \"\"", got)
	}
}

// TestImport_UsesAnImportScopedClient pins D4's client rule: an import is sent
// through a client derived from the SDK client — same Transport, same
// CheckRedirect — with a bound above the server's 90 s budget. A caller's own
// 50 ms client timeout must neither abort the slow call nor drop the
// credential-safe redirect policy the SDK's default client installs.
func TestImport_UsesAnImportScopedClient(t *testing.T) {
	mock := testutil.NewMockServer(t)
	defer mock.Close()

	redirects := 0
	short := &http.Client{
		Timeout: 50 * time.Millisecond,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			redirects++
			return nil // follow, as the SDK's own policy does within a host
		},
	}

	mock.On("POST", "/api/skills/import", func(w http.ResponseWriter, r *http.Request) {
		// Slower than the caller's client timeout and instantly fatal under it.
		time.Sleep(200 * time.Millisecond)
		http.Redirect(w, r, mock.URL+"/api/skills/import-moved", http.StatusTemporaryRedirect)
	})
	// A 307 preserves the method and replays the body, so this is the same import
	// request arriving after a redirect the caller's CheckRedirect saw.
	mock.On("POST", "/api/skills/import-moved", func(w http.ResponseWriter, r *http.Request) {
		body := readBodyKeys(t, r)
		if _, ok := body["confirm"]; ok {
			t.Errorf("plan request sent confirm")
		}
		writeBody(t, w, http.StatusOK, importPlanJSON())
	})

	client, err := sdk.New(sdk.Config{
		ServerURL:  mock.URL,
		Auth:       sdk.AuthConfig{Mode: "apikey", APIKey: "test_key"},
		HTTPClient: short,
	})
	if err != nil {
		t.Fatalf("failed to create SDK client: %v", err)
	}

	got, err := client.Skills.PlanImport(context.Background(), &skills.ImportSkillRequest{
		Source: "github:anthropics/skills#skills/pdf",
		Scope:  "org",
	})
	if err != nil {
		t.Fatalf("PlanImport() error = %v; the import must outlive the caller's 50ms client timeout", err)
	}
	if !got.Plan || len(got.Candidates) != 1 {
		t.Fatalf("plan = %+v, want the decoded plan", got.Plan)
	}
	if redirects != 1 {
		t.Errorf("redirects seen by the caller's CheckRedirect = %d, want 1 (the derived client must keep it)", redirects)
	}
}

// TestImportSource_CommitOnACommitlessSource pins the other half of the commit
// contract: a confirm that carries a commit for a source with no commit identity
// is a 400 about the field, not the 409 a moved ref gives.
func TestImportSource_CommitOnACommitlessSource(t *testing.T) {
	mock := testutil.NewMockServer(t)
	defer mock.Close()

	mock.OnJSON("POST", "/api/skills/import", http.StatusBadRequest, map[string]any{
		"error": map[string]any{
			"code":    "bad_request",
			"message": `https archive "https://skills.example.com/pdf.tar.gz" has no commit identity, so commit cannot be asserted; re-plan and drop commit`,
		},
	})

	_, err := newSkillsClient(t, mock.URL).ImportSource(context.Background(), &skills.ImportSkillRequest{
		Source: "https://skills.example.com/pdf.tar.gz",
		Scope:  "org",
		Commit: importCommit,
	})
	if err == nil {
		t.Fatal("ImportSource() error = nil, want the 400")
	}
	var apiErr *sdkerrors.Error
	if !errors.As(err, &apiErr) {
		t.Fatalf("error = %T %v, want *sdkerrors.Error", err, err)
	}
	if apiErr.StatusCode != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", apiErr.StatusCode)
	}
	if got := skills.ErrorCode(err); got != "bad_request" {
		t.Errorf("skills.ErrorCode(err) = %q, want bad_request", got)
	}
	if !strings.Contains(apiErr.Message, "commit") {
		t.Errorf("message = %q, want it to name the commit field", apiErr.Message)
	}
}

// TestPlanImport_RejectsAnInstallBody pins the one confusion the two entry points
// cannot prevent on the wire: a 200 whose body is not a plan. Returning it as a
// plan would let a caller render an empty candidate list for a write.
func TestPlanImport_RejectsAnInstallBody(t *testing.T) {
	mock := testutil.NewMockServer(t)
	defer mock.Close()

	mock.On("POST", "/api/skills/import", func(w http.ResponseWriter, r *http.Request) {
		writeBody(t, w, http.StatusOK, importInstallJSON())
	})

	_, err := newSkillsClient(t, mock.URL).PlanImport(context.Background(), &skills.ImportSkillRequest{
		Source: "github:anthropics/skills",
	})
	if err == nil {
		t.Fatal("PlanImport() error = nil, want a refused non-plan body")
	}
	if !strings.Contains(err.Error(), "plan") {
		t.Errorf("error = %v, want it to name the missing plan body", err)
	}
}

// TestImportRequestValidation pins that an unusable request costs no round trip.
func TestImportRequestValidation(t *testing.T) {
	mock := testutil.NewMockServer(t)
	defer mock.Close()

	mock.On("POST", "/api/skills/import", func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("a request without a source reached the server")
	})

	client := newSkillsClient(t, mock.URL)
	if _, err := client.PlanImport(context.Background(), nil); err == nil {
		t.Error("PlanImport(nil) error = nil, want a refused request")
	}
	if _, err := client.ImportSource(context.Background(), &skills.ImportSkillRequest{Scope: "org"}); err == nil {
		t.Error("ImportSource() with no source error = nil, want a refused request")
	}
}
