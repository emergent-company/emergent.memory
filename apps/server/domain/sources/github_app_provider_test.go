package sources

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
)

func TestGitHubAppProviderCatalogAndValidation(t *testing.T) {
	p := newGitHubAppProvider()
	cat := p.Catalog()
	if cat.Type != ProviderTypeGitHubApp || cat.SourceType != SourceTypeApp || !cat.Available {
		t.Fatalf("catalog = %#v", cat)
	}
	if err := p.ValidateConfig(map[string]any{
		"app_id":          "11111111-1111-1111-1111-111111111111",
		"installation_id": "42",
		"repos":           []any{"owner/repo"},
	}); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}
	for name, cfg := range map[string]map[string]any{
		"no app":         {"installation_id": "42", "repos": []any{"owner/repo"}},
		"bad app":        {"app_id": "nope", "installation_id": "42", "repos": []any{"owner/repo"}},
		"no install":     {"app_id": "11111111-1111-1111-1111-111111111111", "repos": []any{"owner/repo"}},
		"no repos":       {"app_id": "11111111-1111-1111-1111-111111111111", "installation_id": "42"},
		"bad repo shape": {"app_id": "11111111-1111-1111-1111-111111111111", "installation_id": "42", "repos": []any{"not-a-repo"}},
	} {
		if err := p.ValidateConfig(cfg); err == nil {
			t.Errorf("%s: expected validation error", name)
		}
	}

	conn, err := p.NewConnector(context.Background(), nil, ConnectorDeps{})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	if _, err := conn.Enumerate(context.Background(), nil); err == nil {
		t.Fatal("a trigger-only source must refuse sync")
	}
	if err := conn.TestConnection(context.Background(), nil); err == nil {
		t.Fatal("a trigger-only source must not report a healthy connection: its credentials are verified per delivery")
	}
}

// TestNormalizeInstallationID covers the shape a browser form actually posts:
// GitHub's install redirect and JSON.stringify hand back a JSON number, which
// encoding/json decodes to float64. Stored verbatim, fmt.Sprint would write
// "1.2345678e+07" and the dispatcher's strconv.FormatInt comparison would never
// match, so the source would silently never dispatch.
func TestNormalizeInstallationID(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   any
		want string
	}{
		{"string", "12345678", "12345678"},
		{"padded string", " 12345678 ", "12345678"},
		{"json float64", float64(12345678), "12345678"},
		{"json number", json.Number("12345678"), "12345678"},
		{"int", 12345678, "12345678"},
		{"int64", int64(12345678), "12345678"},
	} {
		got, err := normalizeInstallationID(tc.in)
		if err != nil {
			t.Errorf("%s: unexpected error: %v", tc.name, err)
			continue
		}
		if got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}

	for _, tc := range []struct {
		name string
		in   any
	}{
		{"missing", nil},
		{"empty", ""},
		{"nil string", "<nil>"},
		{"fractional", 1234.5},
		{"negative", -1},
		{"non-numeric", "install-42"},
		{"object", map[string]any{}},
	} {
		if got, err := normalizeInstallationID(tc.in); err == nil {
			t.Errorf("%s: expected an error, got %q", tc.name, got)
		}
	}

	// A JSON number survives NormalizeConfig and then ValidateConfig, and the
	// stored config carries digits rather than scientific notation.
	cfg := map[string]any{
		"app_id":          "11111111-1111-1111-1111-111111111111",
		"installation_id": float64(12345678),
		"repos":           []any{"owner/repo"},
	}
	p := newGitHubAppProvider()
	normalizer, ok := p.(ConfigNormalizer)
	if !ok {
		t.Fatal("github_app provider must normalize its config")
	}
	normalizer.NormalizeConfig(cfg)
	if got, _ := cfg["installation_id"].(string); got != "12345678" {
		t.Fatalf("normalized installation_id = %#v, want 12345678", cfg["installation_id"])
	}
	if err := p.ValidateConfig(cfg); err != nil {
		t.Fatalf("normalized config rejected: %v", err)
	}
}

// TestGitHubAppPackProvenanceAndPresentation pins the metadata the Schema UI
// depends on: the pack names its provider as its source, the catalog exposes the
// pack identity, and every emitted type carries a presentation block from the
// supported icon catalog with an accent colour.
func TestGitHubAppPackProvenanceAndPresentation(t *testing.T) {
	p := newGitHubAppProvider()
	typed, ok := p.(TypedObjectProvider)
	if !ok {
		t.Fatal("github app provider does not declare object types")
	}
	pack := typed.ObjectTypes()
	if pack == nil {
		t.Fatal("github app provider declares no pack")
	}
	if pack.Name != "github-app-workflow" || pack.Version != "1.10.0" {
		t.Errorf("pack identity = %s@%s", pack.Name, pack.Version)
	}
	if pack.Source != "provider:github_app" {
		t.Errorf("pack source = %q, want provider:github_app", pack.Source)
	}
	cat := p.Catalog()
	if cat.SchemaPack != pack.Name || cat.SchemaPackVersion != pack.Version {
		t.Errorf("catalog pack = %s@%s, want %s@%s", cat.SchemaPack, cat.SchemaPackVersion, pack.Name, pack.Version)
	}
	for _, def := range pack.ObjectTypes {
		if def.UI == nil {
			t.Errorf("%s: no ui block", def.Name)
			continue
		}
		if icon, _ := def.UI["icon"].(string); icon == "" {
			t.Errorf("%s: no icon", def.Name)
		}
		if color, _ := def.UI["color"].(string); color == "" {
			t.Errorf("%s: no color", def.Name)
		}
	}
	// in_progress is not a work status for these types: a claim is an assertion,
	// never a status write, so the lane was only ever filled by a human drag that
	// the reaper undid 30 minutes later. Liveness is the live run, surfaced in
	// the UI as a spinner.
	for _, def := range pack.ObjectTypes {
		for _, status := range def.AllowedStatuses {
			if status == "in_progress" {
				t.Errorf("%s declares in_progress as a work status", def.Name)
			}
		}
	}
	// The issue type enters the board in the `backlog` lane and the pickup lane
	// is `ready`: ingest must not land an issue in the lane the agent's rule
	// triggers on, and the lane after backlog must be the one a human moves it
	// into. Ingest's gate is covered by the dispatcher tests.
	issue := issueTypeDef(pack)
	if issue == nil {
		t.Fatal("github_app pack declares no GitHubIssue type")
	}
	if issue.InitialStatus != GitHubIssueInitialStatus {
		t.Errorf("GitHubIssue initialStatus = %q, want %q", issue.InitialStatus, GitHubIssueInitialStatus)
	}
	if !slices.Contains(issue.AllowedStatuses, GitHubIssueInitialStatus) {
		t.Errorf("GitHubIssue allowedStatuses = %v, want %q declared", issue.AllowedStatuses, GitHubIssueInitialStatus)
	}
	if !slices.Contains(issue.AllowedStatuses, GitHubIssueReadyStatus) {
		t.Errorf("GitHubIssue allowedStatuses = %v, want the %q pickup lane declared", issue.AllowedStatuses, GitHubIssueReadyStatus)
	}
	// The index below is only safe once both lanes are known to be declared, and
	// the checks above are non-fatal: fail here rather than panic on a short list.
	if len(issue.AllowedStatuses) < 2 {
		t.Fatalf("GitHubIssue allowedStatuses = %v, want %q then %q declared",
			issue.AllowedStatuses, GitHubIssueInitialStatus, GitHubIssueReadyStatus)
	}
	if lane := issue.AllowedStatuses[1]; lane != GitHubIssueReadyStatus {
		t.Errorf("GitHubIssue lane after backlog = %q, want %q", lane, GitHubIssueReadyStatus)
	}
	// The review lane keeps entering in `ready`: a reviewer lane is minted by the
	// dispatcher for work that is already approved, not by a human board move.
	for _, def := range pack.ObjectTypes {
		if def.Name == "GitHubReviewLane" && def.InitialStatus != "ready" {
			t.Errorf("GitHubReviewLane initialStatus = %q, want ready", def.InitialStatus)
		}
	}
	// Both board types carry the person who opened the issue/pull request so the
	// board can show it and a rule can tell a bot-filed item from a human one.
	// The property must be declared for the object preview to label it and for
	// the provider pack to be the record of the type's shape.
	for _, typeName := range []string{"GitHubIssue", "GitHubReviewLane"} {
		def := objectTypeDef(pack, typeName)
		if def == nil {
			t.Fatalf("github_app pack declares no %s type", typeName)
		}
		for _, prop := range []string{"reporter", "reporter_type"} {
			decl, ok := def.Properties[prop].(map[string]any)
			if !ok {
				t.Errorf("%s does not declare %q", typeName, prop)
				continue
			}
			if typ, _ := decl["type"].(string); typ != "string" {
				t.Errorf("%s.%s type = %q, want string", typeName, prop, typ)
			}
		}
	}
}

// objectTypeDef returns the pack's declaration of typeName, or nil.
func objectTypeDef(pack *ObjectTypePack, typeName string) *ObjectTypeDefinition {
	if pack == nil {
		return nil
	}
	for i := range pack.ObjectTypes {
		if pack.ObjectTypes[i].Name == typeName {
			return &pack.ObjectTypes[i]
		}
	}
	return nil
}

// issueTypeDef returns the pack's GitHubIssue declaration, or nil.
func issueTypeDef(pack *ObjectTypePack) *ObjectTypeDefinition {
	if pack == nil {
		return nil
	}
	for i := range pack.ObjectTypes {
		if pack.ObjectTypes[i].Name == "GitHubIssue" {
			return &pack.ObjectTypes[i]
		}
	}
	return nil
}

func TestGitHubAppProviderNormalizeAssigneeLogin(t *testing.T) {
	p, ok := newGitHubAppProvider().(ConfigNormalizer)
	if !ok {
		t.Fatal("github_app provider must normalize config")
	}
	cfg := map[string]any{"assignee_login": nil}
	p.NormalizeConfig(cfg)
	if got := cfg["assignee_login"]; got != "" {
		t.Fatalf("nil assignee_login = %#v, want empty string", got)
	}
	cfg = map[string]any{"assignee_login": " mkucharz "}
	p.NormalizeConfig(cfg)
	if got := cfg["assignee_login"]; got != "mkucharz" {
		t.Fatalf("assignee_login = %#v, want mkucharz", got)
	}
}
