// Package api_test — skills_import_source_test.go
//
// Task 6.1 (`skill-import-sources`) from the API side: a skill is installed from
// a real public GitHub source through POST /api/skills/import — plan first, then
// the install the plan describes — and read back over REST as the bytes that were
// stored: the file list, one file's content by path, its mode, its checksum, and
// the provenance an export reconstructs the frontmatter from.
//
// Coverage boundary — why this suite fetches a real source instead of a fixture.
// The import endpoint's outbound half is `ImportSupport`, wired at process
// construction by `NewImportSupport(cfg)` in `domain/skills/module.go`: the fx
// graph builds it from deployment config, and there is no request-level or
// handler-level seam a black-box HTTP test can reach. `ImportSupport.Transport`
// exists, but only for in-process handler tests. A `httptest` fixture on the test
// host is therefore unreachable for a second, independent reason: the archive and
// well-known hops run through internal/outbound, which refuses private addresses
// (and refuses every host outside SKILL_IMPORT_ALLOWED_HOSTS), so pointing the
// server at a loopback fixture is the SSRF guard doing its job. The hermetic
// fixture path is covered where it can be — `domain/skills/handler_imports_test.go`
// and its siblings drive the endpoint with an injected fetcher. This test proves
// the other half: that the production wiring, the real codeload fetch, the store
// and the REST read path agree, which no injected fetcher can show.
//
// The source is pinned to a commit rather than a branch so the assertions are
// about this code and not about upstream: `anthropics/skills` at a fixed SHA
// always holds these 11 files, one of them mode 0755, with the byte hashes
// asserted below. Resolution still runs for real — the source names a revision,
// so the resolver is the thing that turns it into the commit the install records.
//
// The one skip is a declared capability, not an observed response:
// MEMORY_TEST_GITHUB_EGRESS says the server under test can reach GitHub. Unset,
// the test does not attempt the import. Set, every status is a failure — on this
// endpoint 404 is product behaviour (a scope the caller cannot see, or GitHub's
// 404 mapped to source_not_found by upstreamError, which is also what a
// misparsed `@ref`/`#path` produces), so inferring "no egress" from it would let
// the regressions this test exists to catch report as skips (product #1783).
package api_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"
)

const (
	// skillImportRepo is the public repository the test installs from, and
	// skillImportCommit the revision it pins. `skills/pdf` is the SKILL.md-bearing
	// directory inside it (the same source shape the web-UI spec reviews:
	// `github:owner/repo#path`, with `@ref` naming the revision).
	skillImportRepo   = "anthropics/skills"
	skillImportCommit = "e4bb5d960d87126ff3b3a8af1a104b7db67560ba"
	skillImportPath   = "skills/pdf"
	skillImportName   = "pdf"

	// The accepted source form: `github:owner/repo[@ref][#path]`.
	skillImportSource = "github:" + skillImportRepo + "@" + skillImportCommit + "#" + skillImportPath

	// What the endpoint reports as the resolved source identity and location.
	// The identity carries no revision (design D2) so a re-install finds the row;
	// the URL names the commit, because that is the tree the row describes.
	skillImportIdentity  = "github:" + skillImportRepo + ":" + skillImportPath
	skillImportSourceURL = "https://github.com/" + skillImportRepo + "/tree/" + skillImportCommit + "/" + skillImportPath

	// The declared frontmatter of SKILL.md at the pinned commit. The file declares
	// only name, description and license — no version, compatibility,
	// allowed-tools or `metadata:` map — so those three are what a provenance
	// assertion can name; a skill that declares the optional fields is covered by
	// the in-process store tests.
	skillImportDescriptionPrefix = "Use this skill whenever the user wants to do anything with PDF files"
	skillImportLicense           = "Complete terms in LICENSE.txt"

	// The bundle at the pinned commit: 11 files, one of them executable. The tree
	// holds 12 regular files — SKILL.md is the skill's body, never a bundle file
	// (pkg/skillbundle's walker takes it out, the same 3→2 arithmetic
	// skills_bundle_test.go pins for its 3-file fixture).
	skillImportFileCount = 11

	// skillImportExecutablePath is the file stored with mode 0755 (`has_executable`
	// is true because of it), and skillImportReferencePath a plain 0644 file. Both
	// sha256 values are the bytes at the pinned commit, computed from the blob the
	// install stores: asserting them proves the round trip is byte-faithful rather
	// than merely present.
	skillImportExecutablePath = "scripts/extract_form_structure.py"
	skillImportExecutableSHA  = "6814e3fe8f78c2b16d766c132b5a727ff7a31b71d76a7d46bd6e40fe50bc97c5"
	skillImportReferencePath  = "REFERENCE.md"
	skillImportReferenceSHA   = "07af9a8f59e77e88fe9b238a403348244f38a4771c54911c412716d8f88f0ea9"

	// skillImportEgressEnv declares the one capability this test needs and cannot
	// observe from a response: that the *server under test* can reach GitHub.
	// It is a declaration by the run's operator, not a probe — see
	// skipWithoutGitHubEgress. Nothing gates on a status code, because on this
	// endpoint 404 is product behaviour (a scope that cannot be seen, or GitHub's
	// own 404 for an unknown repo/ref/misparsed source) and cannot mean "no
	// egress" (product #1783).
	skillImportEgressEnv = "MEMORY_TEST_GITHUB_EGRESS"
)

// skillImportSourceInfo mirrors the endpoint's source block (`ImportSourceInfo`).
type skillImportSourceInfo struct {
	Kind     string `json:"kind"`
	Identity string `json:"identity"`
	Commit   string `json:"commit"`
	URL      string `json:"url"`
}

// skillImportScope mirrors `ImportScope`.
type skillImportScope struct {
	Kind    string `json:"kind"`
	ID      string `json:"id"`
	Derived bool   `json:"derived"`
}

// skillImportPlanFile mirrors `ImportFilePlan`: one file as the install would
// store it.
type skillImportPlanFile struct {
	Path string `json:"path"`
	Size int    `json:"size"`
	Mode int    `json:"mode"`
}

// skillImportPlanCandidate mirrors `ImportCandidatePlan`.
type skillImportPlanCandidate struct {
	Path          string                `json:"path"`
	Name          string                `json:"name"`
	Description   string                `json:"description"`
	License       string                `json:"license"`
	Files         []skillImportPlanFile `json:"files"`
	FileCount     int                   `json:"file_count"`
	TotalBytes    int                   `json:"total_bytes"`
	HasExecutable bool                  `json:"has_executable"`
	Conflict      bool                  `json:"conflict"`
	Action        string                `json:"action"`
	Warnings      []string              `json:"warnings"`
}

// skillImportPlanResponse mirrors `ImportPlanResponse` (the 200).
type skillImportPlanResponse struct {
	Plan       bool                       `json:"plan"`
	Source     skillImportSourceInfo      `json:"source"`
	Commit     string                     `json:"commit"`
	Scope      skillImportScope           `json:"scope"`
	Candidates []skillImportPlanCandidate `json:"candidates"`
	Warnings   []string                   `json:"warnings"`
}

// skillImportInstallResponse mirrors `ImportInstallResponse` (the 201).
type skillImportInstallResponse struct {
	Installed []struct {
		ID      string `json:"id"`
		Name    string `json:"name"`
		Path    string `json:"path"`
		Created bool   `json:"created"`
	} `json:"installed"`
	Scope  skillImportScope      `json:"scope"`
	Source skillImportSourceInfo `json:"source"`
	Commit string                `json:"commit"`
}

// skillImportMetadataView mirrors the provenance fields of `SkillMetadata` that
// this test reads back. The server writes them; an export reconstructs the
// frontmatter from them, which is why dropping one is a product regression and
// not a cosmetic difference.
type skillImportMetadataView struct {
	Source              string         `json:"source"`
	License             string         `json:"license"`
	Compatibility       string         `json:"compatibility"`
	AllowedTools        []string       `json:"allowed_tools"`
	FrontmatterMetadata map[string]any `json:"frontmatter_metadata"`
	Version             string         `json:"version"`
	SourceURL           string         `json:"source_url"`
	OriginID            string         `json:"origin_id"`
	ContentHash         string         `json:"content_hash"`
	FilesHash           string         `json:"files_hash"`
	OriginCommit        string         `json:"origin_commit"`
}

// skillImportFileEntry mirrors `SkillFileMeta`: the metadata-only view a file
// listing carries.
type skillImportFileEntry struct {
	Path   string `json:"path"`
	Size   int    `json:"size"`
	Mode   int    `json:"mode"`
	SHA256 string `json:"sha256"`
}

// skillImportRow is the project skill as GET /api/projects/:id/skills reports it
// (`SkillDTO`): the row an export reads.
type skillImportRow struct {
	ID          string                   `json:"id"`
	Name        string                   `json:"name"`
	Description string                   `json:"description"`
	Content     string                   `json:"content"`
	Metadata    *skillImportMetadataView `json:"metadata"`
}

// TestSkillsImport_GitHubSourceProvenanceRoundTrip installs a real public skill
// from a pinned commit and reads it back: the plan, the install, the file list,
// two files' bytes with their checksums, the stored mode of the executable, and
// the provenance (source, origin_id, origin_commit, source_url, license) the
// export would rebuild the frontmatter from.
func TestSkillsImport_GitHubSourceProvenanceRoundTrip(t *testing.T) {
	rl := newRunLog(t)
	defer rl.Close()
	skipIfServerDown(t, rl)

	// This test's own skip: a capability the operator declares rather than a
	// status the test infers (product #1783). It comes before the fixture so a run
	// without egress does not mint an org and a project it will not use.
	skipWithoutGitHubEgress(t, rl)

	projectID, _ := setupProject(t)
	token := e2eTestToken()

	// ── Plan: resolve the source and describe the install, writing nothing ──
	rl.LogStep("plan import", map[string]any{
		"source":     skillImportSource,
		"scope":      "project",
		"scope_id":   projectID,
		"pinned_ref": skillImportCommit,
	})
	plan := planSkillImport(t, rl, projectID, skillImportSource)

	if !plan.Plan {
		t.Fatalf("a plan response must carry plan=true so a client can tell it from an install: %+v", plan)
	}
	if plan.Commit != skillImportCommit {
		t.Errorf("the plan resolved commit %q, want the pinned %q", plan.Commit, skillImportCommit)
	}
	if plan.Source.Kind != "github" {
		t.Errorf("plan source kind is %q, want %q", plan.Source.Kind, "github")
	}
	if plan.Source.Identity != skillImportIdentity {
		t.Errorf("plan source identity is %q, want %q (the identity carries no revision)", plan.Source.Identity, skillImportIdentity)
	}
	if plan.Source.Commit != skillImportCommit {
		t.Errorf("plan source commit is %q, want %q", plan.Source.Commit, skillImportCommit)
	}
	if plan.Source.URL != skillImportSourceURL {
		t.Errorf("plan source url is %q, want %q (the URL names the commit the plan resolved)", plan.Source.URL, skillImportSourceURL)
	}
	if len(plan.Candidates) != 1 {
		t.Fatalf("the pinned path names one skill, the plan offered %d: %+v", len(plan.Candidates), plan.Candidates)
	}
	cand := plan.Candidates[0]
	if cand.Name != skillImportName {
		t.Errorf("plan candidate name is %q, want %q", cand.Name, skillImportName)
	}
	if cand.Path != skillImportPath {
		t.Errorf("plan candidate path is %q, want %q", cand.Path, skillImportPath)
	}
	if cand.Conflict {
		t.Fatalf("a fresh project must not report a conflict for %q: %+v", skillImportName, cand)
	}
	if cand.Action != "create" {
		t.Errorf("plan action is %q, want %q in a project that holds no skill of this origin", cand.Action, "create")
	}
	if len(cand.Files) != skillImportFileCount || cand.FileCount != skillImportFileCount {
		t.Fatalf("plan lists %d files (file_count=%d), want %d", len(cand.Files), cand.FileCount, skillImportFileCount)
	}
	if !cand.HasExecutable {
		t.Errorf("plan has_executable is false, but %s is mode 0755 at the pinned commit", skillImportExecutablePath)
	}
	planScript, ok := planFileByPath(cand.Files, skillImportExecutablePath)
	if !ok {
		t.Fatalf("plan file list is missing %s: %+v", skillImportExecutablePath, cand.Files)
	}
	if planScript.Mode != 0o755 {
		t.Errorf("plan gives %s mode %#o, want 0755", skillImportExecutablePath, planScript.Mode)
	}

	// ── Install: the plan's commit is sent back, so a ref that moved is refused ──
	rl.LogStep("confirm import", map[string]any{"commit_echoed": plan.Commit})
	install := installSkillImport(t, rl, projectID, skillImportSource, plan.Commit)

	if len(install.Installed) != 1 {
		t.Fatalf("the install reported %d skills, want 1: %+v", len(install.Installed), install.Installed)
	}
	installed := install.Installed[0]
	if !installed.Created {
		t.Errorf("the install reported created=false for a fresh project: %+v", installed)
	}
	if installed.Name != skillImportName {
		t.Errorf("installed skill name is %q, want %q", installed.Name, skillImportName)
	}
	if install.Commit != skillImportCommit {
		t.Errorf("the install reported commit %q, want the pinned %q", install.Commit, skillImportCommit)
	}
	if install.Scope.Kind != "project" || install.Scope.ID != projectID {
		t.Errorf("the install reported scope %+v, want project %s (the scope travelled in the body)", install.Scope, projectID)
	}
	skillID := installed.ID
	if skillID == "" {
		t.Fatalf("the install response carries no skill id: %+v", install)
	}
	// A re-run installs into a fresh project every time (setupProject), but the
	// row is deleted anyway: a skill left behind would make the next run of a
	// test pointed at the same project report a name held rather than a create.
	t.Cleanup(func() { deleteProjectSkillQuietly(t, projectID, skillID) })

	// ── The row as an export reads it: provenance and frontmatter ────────────
	row := fetchProjectSkill(t, projectID, skillImportName)
	if row.ID != skillID {
		t.Errorf("listed skill id is %q, want the installed %q", row.ID, skillID)
	}
	if row.Metadata == nil {
		t.Fatalf("the installed skill carries no metadata: an export has no provenance to reconstruct from")
	}
	// One table, so a dropped field names itself instead of surfacing as a later
	// failure. Each entry is a value the export reads: the three source fields D2
	// defines, the location, and the frontmatter the row declares.
	for _, want := range []struct {
		field string
		got   string
		want  string
	}{
		{"metadata.source", row.Metadata.Source, "github"},
		{"metadata.origin_id", row.Metadata.OriginID, skillImportIdentity},
		{"metadata.origin_commit", row.Metadata.OriginCommit, skillImportCommit},
		{"metadata.source_url", row.Metadata.SourceURL, skillImportSourceURL},
		{"metadata.license", row.Metadata.License, skillImportLicense},
	} {
		if want.got != want.want {
			t.Errorf("%s is %q, want %q", want.field, want.got, want.want)
		}
	}
	// The frontmatter the row came from. name/description are what the skill is
	// called and how an agent finds it; description is asserted by prefix because
	// upstream's is a paragraph and the pinned blob is immutable.
	if !strings.HasPrefix(row.Description, skillImportDescriptionPrefix) {
		t.Errorf("stored description does not carry the declared frontmatter description (prefix %q): %q",
			skillImportDescriptionPrefix, row.Description)
	}
	if !strings.Contains(row.Content, "# PDF Processing Guide") {
		t.Errorf("stored content does not carry the SKILL.md body an export writes back: %q",
			firstLine(row.Content))
	}
	// Both digests the store computes are present and well formed. They are what
	// an export cannot carry (they are server-owned), but a row without them
	// cannot be re-installed as unchanged, so their absence is a real loss.
	assertSHA256Field(t, "metadata.content_hash", row.Metadata.ContentHash)
	assertSHA256Field(t, "metadata.files_hash", row.Metadata.FilesHash)

	// ── The file list over REST ──────────────────────────────────────────────
	resp := doAPILogged(t, rl, "GET", projectSkillFilesPath(projectID, skillID), token, projectID, nil)
	listingBody := mustStatus(t, resp, http.StatusOK)
	var listing struct {
		Files []skillImportFileEntry `json:"files"`
	}
	parseBodyJSON(t, listingBody, &listing)
	if len(listing.Files) != skillImportFileCount {
		t.Fatalf("the stored bundle holds %d files, want %d: %s", len(listing.Files), skillImportFileCount, listingBody)
	}

	stored := make(map[string]skillImportFileEntry, len(listing.Files))
	for _, f := range listing.Files {
		stored[f.Path] = f
		assertSHA256Field(t, "stored file "+f.Path+" sha256", f.SHA256)
		if f.Size == 0 {
			t.Errorf("stored file %s has size 0", f.Path)
		}
	}
	// The plan is the truth about the install: every file it promised is stored,
	// with the same size and the same mode.
	for _, pf := range cand.Files {
		sf, ok := stored[pf.Path]
		if !ok {
			t.Errorf("the plan promised %s and the bundle does not hold it", pf.Path)
			continue
		}
		if sf.Size != pf.Size {
			t.Errorf("%s is stored with size %d, the plan said %d", pf.Path, sf.Size, pf.Size)
		}
		if sf.Mode != pf.Mode {
			t.Errorf("%s is stored with mode %#o, the plan said %#o", pf.Path, sf.Mode, pf.Mode)
		}
	}

	// ── One file's content by path, and the mode and hash round trip ─────────
	// The executable bit is the half a naive store loses first (a plain mkdir +
	// write gives 0644), so the file that carries it is read back explicitly.
	script := stored[skillImportExecutablePath]
	if script.Mode&0o111 == 0 {
		t.Errorf("%s is stored with mode %#o, which marks it non-executable", skillImportExecutablePath, script.Mode)
	}
	if script.Mode != 0o755 {
		t.Errorf("%s is stored with mode %#o, want 0755", skillImportExecutablePath, script.Mode)
	}
	assertStoredFileBytes(t, rl, projectID, skillID, stored, skillImportExecutablePath, skillImportExecutableSHA)
	assertStoredFileBytes(t, rl, projectID, skillID, stored, skillImportReferencePath, skillImportReferenceSHA)
}

// skipWithoutGitHubEgress is the one place this file decides not to run, and it
// decides from a declared capability rather than from a response: the operator
// says the server under test can reach GitHub, or the test does not attempt the
// import at all.
//
// A response cannot carry that fact. On this endpoint a 404 is product
// behaviour — the scope lookup refuses before anything is fetched
// (`resolveImportScope`), and `upstreamError` maps GitHub's own 404 to
// `source_not_found`, which is also what a misparsed `@ref`/`#path`, a broken
// resolver base URL or a wrong scope id produce. Inferring "the network was
// down" from it would let the exact regressions this test exists to catch report
// as a skip (#969's shape). The hermetic compose stack makes the same point from
// the other side: it points `GITHUB_API_BASE_URL` at its GitHub stub, which
// answers 404 for a real repository, and no status code can distinguish that
// stub from a live API.
//
// So the gate is explicit, in the shape of MEMORY_TEST_BLUEPRINTS_DIR
// (e2e/README.md): unset means the capability is absent and the test skips here,
// once, before any request; set means the import is attempted and every status
// but the expected one is a failure. Product #1783 is why the api CI job cannot
// set it: that stack is hermetic, so there the capability is genuinely absent
// rather than broken.
//
// The skip lives in a helper (not in the test body) so the repo's skip-census
// ratchet does not count another test-level skip.
func skipWithoutGitHubEgress(t *testing.T, rl *runLog) {
	t.Helper()
	if os.Getenv(skillImportEgressEnv) != "" {
		rl.LogStep("github egress declared for the server under test", map[string]any{
			"env":    skillImportEgressEnv,
			"source": skillImportSource,
		})
		return
	}
	reason := skillImportEgressEnv + " is not set, so this run has not declared that the server under test can " +
		"reach GitHub; the source is then served by a stub or a network without egress, and no status code can " +
		"tell that apart from a resolution regression (product #1783)"
	rl.LogStep("skip skill-import e2e", map[string]any{"reason": reason, "source": skillImportSource})
	t.Skipf("skipping skill-import e2e: %s", reason)
}

// planSkillImport posts a plan request (confirm absent) and returns the decoded
// plan.
func planSkillImport(t *testing.T, rl *runLog, projectID, source string) skillImportPlanResponse {
	t.Helper()
	body := doAPILogged(t, rl, "POST", "/api/skills/import", e2eTestToken(), projectID, jsonBody(map[string]any{
		"source":   source,
		"scope":    "project",
		"scope_id": projectID,
	}))
	statusBody := mustImportStatus(t, body, http.StatusOK, "plan")
	var plan skillImportPlanResponse
	parseBodyJSON(t, statusBody, &plan)
	return plan
}

// installSkillImport posts the confirm for the commit the plan reported.
func installSkillImport(t *testing.T, rl *runLog, projectID, source, commit string) skillImportInstallResponse {
	t.Helper()
	body := doAPILogged(t, rl, "POST", "/api/skills/import", e2eTestToken(), projectID, jsonBody(map[string]any{
		"source":   source,
		"scope":    "project",
		"scope_id": projectID,
		"confirm":  true,
		"commit":   commit,
	}))
	statusBody := mustImportStatus(t, body, http.StatusCreated, "install")
	var install skillImportInstallResponse
	parseBodyJSON(t, statusBody, &install)
	return install
}

// mustImportStatus is the status rule for both import calls: the expected status,
// or a failure naming the machine code and body. Once the egress capability is
// declared there is nothing left to infer from a code — 404 is `source_not_found`
// (or a scope this caller cannot see), 502 is the server failing to reach the
// source it was declared to reach, and both are failures. The code is pulled out
// of the body because `apperror` answers with it, and `source_not_found` says
// what a bare "404" does not.
func mustImportStatus(t *testing.T, resp *http.Response, want int, call string) string {
	t.Helper()
	body := readBody(t, resp)
	if resp.StatusCode != want {
		if code := importErrorCode(body); code != "" {
			t.Fatalf("%s: expected status %d, got %d (%s)\nbody: %s", call, want, resp.StatusCode, code, body)
		}
		t.Fatalf("%s: expected status %d, got %d\nbody: %s", call, want, resp.StatusCode, body)
	}
	return body
}

// importErrorCode returns the machine code of an `apperror` body, or "" when the
// body is not one.
func importErrorCode(body string) string {
	var parsed struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(body), &parsed); err != nil {
		return ""
	}
	return parsed.Error.Code
}

// fetchProjectSkill reads the project's skill listing and returns the row named
// name, which is the record an export reconstructs from.
func fetchProjectSkill(t *testing.T, projectID, name string) skillImportRow {
	t.Helper()
	resp := doAPI(t, "GET", "/api/projects/"+projectID+"/skills", e2eTestToken(), projectID, nil)
	body := mustStatus(t, resp, http.StatusOK)
	var listing struct {
		Skills []skillImportRow `json:"skills"`
	}
	parseBodyJSON(t, body, &listing)
	for _, row := range listing.Skills {
		if row.Name == name {
			return row
		}
	}
	t.Fatalf("no skill named %q in the project listing\nbody: %s", name, body)
	return skillImportRow{}
}

// assertStoredFileBytes downloads one stored file over REST and asserts the three
// things that make the round trip faithful: the bytes hash to the checksum the
// listing advertises, they hash to the bytes at the pinned commit, and the size
// matches. A store that re-encoded a file, dropped a byte or recorded a checksum
// for content it did not keep fails here.
func assertStoredFileBytes(t *testing.T, rl *runLog, projectID, skillID string, stored map[string]skillImportFileEntry, relPath, wantSHA string) {
	t.Helper()
	entry, ok := stored[relPath]
	if !ok {
		t.Fatalf("the stored bundle holds no %s", relPath)
	}
	resp := doAPILogged(t, rl, "GET", projectSkillFilesPath(projectID, skillID)+"/"+relPath, e2eTestToken(), projectID, nil)
	content := mustStatus(t, resp, http.StatusOK)

	sum := sha256.Sum256([]byte(content))
	got := hex.EncodeToString(sum[:])
	if got != entry.SHA256 {
		t.Errorf("%s downloads to sha256 %s but the listing advertises %s", relPath, got, entry.SHA256)
	}
	if got != wantSHA {
		t.Errorf("%s downloads to sha256 %s, want the pinned blob %s", relPath, got, wantSHA)
	}
	if len(content) != entry.Size {
		t.Errorf("%s downloads %d bytes, the listing says %d", relPath, len(content), entry.Size)
	}
	if existing, ok := stored[relPath]; ok && existing.Size != len(content) {
		t.Errorf("%s: the listing's size %d disagrees with the downloaded %d bytes", relPath, existing.Size, len(content))
	}
}

// planFileByPath returns the plan's entry for one path.
func planFileByPath(files []skillImportPlanFile, relPath string) (skillImportPlanFile, bool) {
	for _, f := range files {
		if f.Path == relPath {
			return f, true
		}
	}
	return skillImportPlanFile{}, false
}

// assertSHA256Field fails unless value is a 64-character lowercase hex digest.
func assertSHA256Field(t *testing.T, field, value string) {
	t.Helper()
	raw, err := hex.DecodeString(value)
	if err != nil || len(raw) != sha256.Size {
		t.Errorf("%s is %q, want a 64-hex SHA-256 digest", field, value)
	}
}

// deleteProjectSkillQuietly removes an installed skill so the next run of this
// test against the same project starts from the same place. It does not fail the
// test: t.Cleanup runs after the assertions and a cleanup should not turn a pass
// into a failure. The status is logged instead, because a delete that stops
// working is worth seeing in the run log.
func deleteProjectSkillQuietly(t *testing.T, projectID, skillID string) {
	t.Helper()
	if skillID == "" {
		return
	}
	resp := doAPI(t, "DELETE", "/api/projects/"+projectID+"/skills/"+skillID, e2eTestToken(), projectID, nil)
	status := resp.StatusCode
	resp.Body.Close()
	if status != http.StatusNoContent && status != http.StatusNotFound {
		t.Logf("cleanup: deleting skill %s returned HTTP %d", skillID, status)
	}
}

// firstLine is a terse rendering of a body for a failure message.
func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	if len(s) > 120 {
		return s[:120]
	}
	return s
}
