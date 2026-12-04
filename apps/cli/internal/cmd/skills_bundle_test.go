package cmd

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/emergent-company/emergent.memory/apps/cli/internal/client"
	sdkskills "github.com/emergent-company/emergent.memory/apps/server/pkg/sdk/skills"
	"github.com/emergent-company/emergent.memory/apps/server/pkg/skillbundle"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ---------------------------------------------------------------------------
// Stateful skills API mock: creates, lists, replaces and serves bundle files,
// and computes files_hash the way the server does. It is what makes a round trip
// through the real CLI code paths meaningful: the second import is measured
// against the first, not against a hand-written expectation.
// ---------------------------------------------------------------------------

type bundleTestServer struct {
	mu     sync.Mutex
	skills []*sdkskills.Skill
	files  map[string]map[string][]byte
	modes  map[string]map[string]int
	// tamper serves different bytes for a path than the store records, the way
	// a truncated or corrupted transfer would; the listing still reports the
	// stored checksum.
	tamper map[string][]byte
}

func newBundleTestServer(t *testing.T) (*httptest.Server, *bundleTestServer) {
	t.Helper()
	s := &bundleTestServer{
		files:  map[string]map[string][]byte{},
		modes:  map[string]map[string]int{},
		tamper: map[string][]byte{},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/skills", s.handleSkills)
	mux.HandleFunc("/api/skills/", s.handleSkillItem)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, s
}

func (s *bundleTestServer) handleSkills(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		s.mu.Lock()
		skills := make([]*sdkskills.Skill, len(s.skills))
		copy(skills, s.skills)
		s.mu.Unlock()
		_ = json.NewEncoder(w).Encode(sdkskills.ListSkillsResponse{Skills: skills})
	case http.MethodPost:
		var req sdkskills.CreateSkillRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		s.mu.Lock()
		for _, existing := range s.skills {
			if existing.Name == req.Name {
				s.mu.Unlock()
				http.Error(w, `{"error":{"code":"duplicate_name"}}`, http.StatusConflict)
				return
			}
		}
		skill := &sdkskills.Skill{
			ID:          fmt.Sprintf("skill-%d", len(s.skills)+1),
			Name:        req.Name,
			Description: req.Description,
			Content:     req.Content,
			Metadata:    req.Metadata,
			CreatedAt:   time.Now(),
			UpdatedAt:   time.Now(),
		}
		// The create endpoint now carries an optional bundle: mirror the server
		// so an atomic import is exercised (and a second import sees the files
		// the first stored) rather than silently storing a body only.
		if len(req.Files) > 0 {
			contents := map[string][]byte{}
			modes := map[string]int{}
			var hashFiles []skillbundle.File
			for _, f := range req.Files {
				content, decErr := base64.StdEncoding.DecodeString(f.ContentBase64)
				if decErr != nil {
					s.mu.Unlock()
					http.Error(w, "bad base64", http.StatusBadRequest)
					return
				}
				mode := f.Mode
				if mode == 0 {
					mode = skillbundle.FileModeData
				}
				contents[f.Path] = content
				modes[f.Path] = mode
				hashFiles = append(hashFiles, skillbundle.File{Path: f.Path, Content: content, Mode: mode})
			}
			s.files[skill.ID] = contents
			s.modes[skill.ID] = modes
			if skill.Metadata == nil {
				skill.Metadata = map[string]any{}
			}
			skill.Metadata["files_hash"] = skillbundle.BundleHash(hashFiles)
		}
		s.skills = append(s.skills, skill)
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(skill)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *bundleTestServer) handleSkillItem(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/skills/")
	id, tail, _ := strings.Cut(rest, "/")

	s.mu.Lock()
	var skill *sdkskills.Skill
	for _, candidate := range s.skills {
		if candidate.ID == id {
			skill = candidate
			break
		}
	}
	s.mu.Unlock()
	if skill == nil {
		http.Error(w, `{"error":{"code":"not_found"}}`, http.StatusNotFound)
		return
	}

	switch {
	case tail == "" && r.Method == http.MethodDelete:
		s.mu.Lock()
		for i, candidate := range s.skills {
			if candidate.ID == id {
				s.skills = append(s.skills[:i], s.skills[i+1:]...)
				break
			}
		}
		delete(s.files, id)
		delete(s.modes, id)
		s.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	case tail == "files":
		s.handleFiles(w, r, skill)
	case strings.HasPrefix(tail, "files/"):
		s.handleFile(w, r, skill, strings.TrimPrefix(tail, "files/"))
	default:
		http.Error(w, "not found", http.StatusNotFound)
	}
}

func (s *bundleTestServer) handleFiles(w http.ResponseWriter, r *http.Request, skill *sdkskills.Skill) {
	switch r.Method {
	case http.MethodGet:
		s.mu.Lock()
		defer s.mu.Unlock()
		meta := make([]sdkskills.SkillFileMeta, 0, len(s.files[skill.ID]))
		for path, content := range s.files[skill.ID] {
			meta = append(meta, sdkskills.SkillFileMeta{
				Path:   path,
				Size:   len(content),
				Mode:   s.modes[skill.ID][path],
				SHA256: skillbundle.FileSHA256(content),
			})
		}
		sort.Slice(meta, func(i, j int) bool { return meta[i].Path < meta[j].Path })
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(sdkskills.ListSkillFilesResponse{Files: meta})
	case http.MethodPut:
		var req sdkskills.PutSkillFilesRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		contents := map[string][]byte{}
		modes := map[string]int{}
		var hashFiles []skillbundle.File
		for _, f := range req.Files {
			content, decErr := base64.StdEncoding.DecodeString(f.ContentBase64)
			if decErr != nil {
				http.Error(w, "bad base64", http.StatusBadRequest)
				return
			}
			mode := f.Mode
			if mode == 0 {
				mode = skillbundle.FileModeData
			}
			contents[f.Path] = content
			modes[f.Path] = mode
			hashFiles = append(hashFiles, skillbundle.File{Path: f.Path, Content: content, Mode: mode})
		}
		s.mu.Lock()
		s.files[skill.ID] = contents
		s.modes[skill.ID] = modes
		if skill.Metadata == nil {
			skill.Metadata = map[string]any{}
		}
		skill.Metadata["files_hash"] = skillbundle.BundleHash(hashFiles)
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(skill)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *bundleTestServer) handleFile(w http.ResponseWriter, r *http.Request, skill *sdkskills.Skill, path string) {
	s.mu.Lock()
	content, ok := s.files[skill.ID][path]
	if overridden, tampered := s.tamper[skill.ID+"/"+path]; tampered {
		content, ok = overridden, true
	}
	s.mu.Unlock()
	if !ok {
		http.Error(w, `{"error":{"code":"not_found"}}`, http.StatusNotFound)
		return
	}
	_, _ = w.Write(content)
}

func (s *bundleTestServer) byName(name string) *sdkskills.Skill {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, skill := range s.skills {
		if skill.Name == name {
			return skill
		}
	}
	return nil
}

func (s *bundleTestServer) filesHash(skillID string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, skill := range s.skills {
		if skill.ID == skillID {
			if v, ok := skill.Metadata["files_hash"].(string); ok {
				return v
			}
		}
	}
	return ""
}

// ---------------------------------------------------------------------------
// Fixtures
// ---------------------------------------------------------------------------

// writeSkillFixture writes a skill directory with the three shapes that matter:
// an executable script, a nested data file and an asset in a deeper directory.
func writeSkillFixture(t *testing.T, parent, name string) string {
	t.Helper()
	dir := filepath.Join(parent, name)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "scripts"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "references"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "assets", "templates"), 0o755))

	writeFixtureFile(t, filepath.Join(dir, "SKILL.md"), `---
name: `+name+`
description: Deploy checklist for production releases
license: Apache-2.0
compatibility: Requires bash
allowed-tools:
  - Read
  - Bash(git:*)
version: "2.1"
---
# Deploy checklist

1. Run tests.
2. Tag the release.
`, 0o644)
	writeFixtureFile(t, filepath.Join(dir, "scripts", "run.sh"), "#!/bin/sh\necho deploy\n", 0o755)
	writeFixtureFile(t, filepath.Join(dir, "references", "api.md"), "# API\n\nreference\n", 0o644)
	writeFixtureFile(t, filepath.Join(dir, "assets", "templates", "report.html"), "<p>report</p>", 0o600)
	return dir
}

func writeFixtureFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte(content), mode))
	require.NoError(t, os.Chmod(path, mode))
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return string(data)
}

// ---------------------------------------------------------------------------
// Round trip: import -> export -> delete -> re-import
// ---------------------------------------------------------------------------

func TestSkillBundle_RoundTripKeepsFilesModesAndHash(t *testing.T) {
	srv, store := newBundleTestServer(t)
	c := newImportTestClient(t, srv.URL)

	src := t.TempDir()
	writeSkillFixture(t, src, "deploy-checklist")

	found, err := discoverSkillsInDir(src)
	require.NoError(t, err)
	require.Len(t, found, 1)
	out, errOut := runImportFoundSkills(t, c, "", "", found)
	assert.Contains(t, out, "Imported 'deploy-checklist' (3 file(s))", "stderr: %s", errOut)

	imported := store.byName("deploy-checklist")
	require.NotNil(t, imported)
	firstHash := store.filesHash(imported.ID)
	require.NotEmpty(t, firstHash)
	assert.Equal(t, []string{"Read", "Bash(git:*)"}, metadataStringList(imported.Metadata, "allowed_tools"))
	assert.Equal(t, "Apache-2.0", imported.Metadata["license"])
	assert.Equal(t, "Requires bash", imported.Metadata["compatibility"])
	assert.Equal(t, "2.1", imported.Metadata["version"])

	// Export into a fresh parent and compare every byte and mode with the source.
	exportParent := t.TempDir()
	target, count, err := writeSkillDir(context.Background(), c, imported, exportParent, false)
	require.NoError(t, err)
	assert.Equal(t, 3, count)
	assert.Equal(t, filepath.Join(exportParent, "deploy-checklist"), target)

	assert.Equal(t, readFile(t, filepath.Join(src, "deploy-checklist", "references", "api.md")),
		readFile(t, filepath.Join(target, "references", "api.md")))
	assert.Equal(t, "#!/bin/sh\necho deploy\n", readFile(t, filepath.Join(target, "scripts", "run.sh")))
	assert.Equal(t, "<p>report</p>", readFile(t, filepath.Join(target, "assets", "templates", "report.html")))

	info, err := os.Stat(filepath.Join(target, "scripts", "run.sh"))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o755), info.Mode().Perm(), "the executable bit is the stored mode")
	info, err = os.Stat(filepath.Join(target, "references", "api.md"))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o644), info.Mode().Perm())

	// The reconstructed frontmatter carries the stored optional fields and the
	// body, and re-parses under the shared rules.
	md := readFile(t, filepath.Join(target, "SKILL.md"))
	assert.Contains(t, md, "allowed-tools:\n    - Read\n    - Bash(git:*)")
	assert.Contains(t, md, "compatibility: Requires bash")
	assert.Contains(t, md, "license: Apache-2.0")
	assert.Contains(t, md, "# Deploy checklist")
	parsed, err := skillbundle.ParseSkillMarkdown([]byte(md))
	require.NoError(t, err)
	assert.Equal(t, imported.Content, parsed.Body)

	// Delete the server-side skill and re-import the exported directory: the
	// bundle hash and the file set must come back identical.
	deleteSkill := func() {
		req, err := http.NewRequest(http.MethodDelete, srv.URL+"/api/skills/"+imported.ID, nil)
		require.NoError(t, err)
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		require.Equal(t, http.StatusNoContent, resp.StatusCode)
	}
	deleteSkill()

	refound, err := discoverSkillsInDir(exportParent)
	require.NoError(t, err)
	require.Len(t, refound, 1)
	out, errOut = runImportFoundSkills(t, c, "", "", refound)
	assert.Contains(t, out, "Imported 'deploy-checklist' (3 file(s))", "stderr: %s", errOut)

	reimported := store.byName("deploy-checklist")
	require.NotNil(t, reimported)
	assert.Equal(t, firstHash, store.filesHash(reimported.ID), "the round trip must yield the same files_hash")
	assert.Equal(t, imported.Content, reimported.Content, "the body survives the round trip")
	assert.Equal(t, imported.Metadata["allowed_tools"], reimported.Metadata["allowed_tools"])
}

// ---------------------------------------------------------------------------
// Export carries the stored `metadata:` extension map
// ---------------------------------------------------------------------------

// storedFrontmatterMetadata is a map as the API returns it: jsonb decoded by
// encoding/json, so a number is a float64 and a nested object is a
// map[string]any. It is what a source install stores under
// metadata.frontmatter_metadata (SkillMetadata) and what an export must write.
func storedFrontmatterMetadata() map[string]any {
	return map[string]any{
		"author":   "acme",
		"revision": float64(3),
		"owner":    map[string]any{"team": "docs", "topics": []any{"kb", "docs"}},
	}
}

func TestExportFrontmatterOf_CarriesFrontmatterMetadata(t *testing.T) {
	stored := storedFrontmatterMetadata()
	fm := exportFrontmatterOf(&sdkskills.Skill{
		Name:        "pdf",
		Description: "the pdf skill",
		Metadata:    map[string]any{"frontmatter_metadata": stored},
	})
	require.NotNil(t, fm.Metadata, "the map the import stored must be written back")
	assert.Equal(t, stored, fm.Metadata)

	// Render and re-parse the way an export and a later import do: the map must
	// come back identical in canonical JSON. YAML decodes revision into an int
	// where jsonb gave a float64, and those are the same JSON value.
	md, err := skillbundle.RenderSkillMarkdown(fm, "# pdf\n")
	require.NoError(t, err)
	assert.Contains(t, string(md), "metadata:")
	parsed, err := skillbundle.ParseSkillMarkdown(md)
	require.NoError(t, err)
	storedJSON, err := json.Marshal(stored)
	require.NoError(t, err)
	exportedJSON, err := json.Marshal(parsed.Frontmatter.Metadata)
	require.NoError(t, err)
	assert.JSONEq(t, string(storedJSON), string(exportedJSON))

	// An absent map is not rendered as an empty one: the anchor treats absent and
	// empty as the same skill, and an invented `metadata: {}` would be noise.
	for _, meta := range []map[string]any{nil, {}, {"license": "MIT"}} {
		fm := exportFrontmatterOf(&sdkskills.Skill{Name: "pdf", Description: "d", Metadata: meta})
		assert.Nil(t, fm.Metadata)
	}
}

// TestWriteSkillDir_KeepsFrontmatterMetadata proves the whole export path, not
// just the mapping: a row installed from a source keeps its opaque `metadata:`
// map on the way back out to SKILL.md.
func TestWriteSkillDir_KeepsFrontmatterMetadata(t *testing.T) {
	srv, store := newBundleTestServer(t)
	c := newImportTestClient(t, srv.URL)

	// A row as a source install leaves it: the map under frontmatter_metadata,
	// beside the server-owned provenance an export must not write back.
	stored := storedFrontmatterMetadata()
	skill := &sdkskills.Skill{
		ID:          "skill-1",
		Name:        "pdf",
		Description: "the pdf skill",
		Content:     "# pdf\n\nbody\n",
		Metadata: map[string]any{
			"source":               "github",
			"origin_id":            "github:acme/skills#pdf",
			"origin_commit":        "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee",
			"content_hash":         "deadbeef",
			"frontmatter_metadata": stored,
		},
	}
	store.mu.Lock()
	store.skills = append(store.skills, skill)
	store.mu.Unlock()

	target, _, err := writeSkillDir(context.Background(), c, skill, t.TempDir(), false)
	require.NoError(t, err)

	md := readFile(t, filepath.Join(target, "SKILL.md"))
	assert.Contains(t, md, "metadata:", "the export dropped the map the import stored")
	assert.NotContains(t, md, "content_hash")
	assert.NotContains(t, md, "origin_id")

	parsed, err := skillbundle.ParseSkillMarkdown([]byte(md))
	require.NoError(t, err)
	assert.Equal(t, skill.Content, parsed.Body)

	// Re-importing the exported tree hands the anchor the parsed frontmatter as
	// the candidate (newImportCandidate) and the row's frontmatter_metadata as
	// the stored side; sameFrontmatterMetadata compares those through canonical
	// JSON. Equal JSON is therefore `unchanged`; a dropped or altered map is a
	// `replace`.
	storedJSON, err := json.Marshal(stored)
	require.NoError(t, err)
	candidateJSON, err := json.Marshal(parsed.Frontmatter.Metadata)
	require.NoError(t, err)
	assert.JSONEq(t, string(storedJSON), string(candidateJSON))
}

func TestWriteSkillDir_RefusesNonEmptyWithoutForce(t *testing.T) {
	srv, store := newBundleTestServer(t)
	c := newImportTestClient(t, srv.URL)

	src := t.TempDir()
	writeSkillFixture(t, src, "deploy-checklist")
	found, err := discoverSkillsInDir(src)
	require.NoError(t, err)
	_, errOut := runImportFoundSkills(t, c, "", "", found)
	require.Empty(t, errOut)

	skill := store.byName("deploy-checklist")
	parent := t.TempDir()
	_, _, err = writeSkillDir(context.Background(), c, skill, parent, false)
	require.NoError(t, err)

	_, _, err = writeSkillDir(context.Background(), c, skill, parent, false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "pass --force")
}

func TestWriteSkillDir_ForceIsAFullReplacement(t *testing.T) {
	srv, store := newBundleTestServer(t)
	c := newImportTestClient(t, srv.URL)

	src := t.TempDir()
	writeSkillFixture(t, src, "deploy-checklist")
	found, err := discoverSkillsInDir(src)
	require.NoError(t, err)
	runImportFoundSkills(t, c, "", "", found)

	skill := store.byName("deploy-checklist")
	parent := t.TempDir()
	target, _, err := writeSkillDir(context.Background(), c, skill, parent, false)
	require.NoError(t, err)

	// A stale file left in the target must not survive a forced export: the
	// export is the whole bundle, not a merge into the directory.
	stale := filepath.Join(target, "scripts", "old.sh")
	writeFixtureFile(t, stale, "stale", 0o644)

	_, _, err = writeSkillDir(context.Background(), c, skill, parent, true)
	require.NoError(t, err)
	_, statErr := os.Stat(stale)
	assert.True(t, os.IsNotExist(statErr), "a forced export must remove files the bundle no longer has")
}

func TestWriteSkillDir_ChecksumMismatchFails(t *testing.T) {
	srv, store := newBundleTestServer(t)
	c := newImportTestClient(t, srv.URL)

	src := t.TempDir()
	writeSkillFixture(t, src, "deploy-checklist")
	found, err := discoverSkillsInDir(src)
	require.NoError(t, err)
	runImportFoundSkills(t, c, "", "", found)

	skill := store.byName("deploy-checklist")
	// Corrupt the stored bytes behind the recorded sha256, the way a truncated
	// transfer would: the export must refuse rather than write other bytes.
	store.mu.Lock()
	store.tamper[skill.ID+"/references/api.md"] = []byte("# corrupted\n")
	store.mu.Unlock()

	_, _, err = writeSkillDir(context.Background(), c, skill, t.TempDir(), false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "does not match its recorded checksum")
}

// ---------------------------------------------------------------------------
// validate
// ---------------------------------------------------------------------------

func TestResolveValidateDirs(t *testing.T) {
	parent := t.TempDir()
	writeSkillFixture(t, parent, "deploy-checklist")
	require.NoError(t, os.MkdirAll(filepath.Join(parent, "not-a-skill"), 0o755))

	dirs, err := resolveValidateDirs(parent)
	require.NoError(t, err)
	require.Len(t, dirs, 1)
	assert.Equal(t, filepath.Join(parent, "deploy-checklist"), dirs[0])

	// A skill directory is validated as itself, not expanded.
	dirs, err = resolveValidateDirs(dirs[0])
	require.NoError(t, err)
	assert.Equal(t, []string{filepath.Join(parent, "deploy-checklist")}, dirs)

	_, err = resolveValidateDirs(filepath.Join(parent, "missing"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "does not exist")

	// A trailing slash and a relative path resolve to the same skill name: the
	// walker must see "deploy-checklist", never "deploy-checklist/" or its own
	// child directory.
	fsys, name, err := skillDirFS(filepath.Join(parent, "deploy-checklist") + "/")
	require.NoError(t, err)
	assert.Equal(t, "deploy-checklist", name)
	_, statErr := fs.Stat(fsys, filepath.Join(name, "SKILL.md"))
	require.NoError(t, statErr)
}

func TestValidateFindings_NameMismatchAndBadPath(t *testing.T) {
	// Name mismatch: the frontmatter name and the directory name disagree. The
	// frontmatter name is valid on its own, so the mismatch is the only finding.
	mismatchParent := t.TempDir()
	mismatch := filepath.Join(mismatchParent, "other-name")
	writeStrategySkill(t, mismatch, "my-skill")
	issues := checkDir(t, mismatch)
	require.True(t, skillbundle.HasErrors(issues), "a name/directory mismatch is an error")
	joined := strings.Join(issueMessages(issues), "\n")
	assert.Contains(t, joined, "does not match the directory name")
	assert.Contains(t, joined, `"my-skill"`)
	assert.Contains(t, joined, `"other-name"`)

	// Bad path: a backslash is a legal filename on Linux and an illegal bundle
	// path, which is exactly the case a file-tree walk has to catch.
	badParent := t.TempDir()
	badPath := filepath.Join(badParent, "my-skill")
	writeStrategySkill(t, badPath, "my-skill")
	writeFixtureFile(t, filepath.Join(badPath, `scripts\run.sh`), "x", 0o644)
	issues = checkDir(t, badPath)
	require.True(t, skillbundle.HasErrors(issues))
	assert.Contains(t, strings.Join(issueMessages(issues), "\n"), "forward slashes")

	// Executable script and empty directory are reported as info and warning.
	cleanParent := t.TempDir()
	clean := filepath.Join(cleanParent, "my-skill")
	writeStrategySkill(t, clean, "my-skill")
	writeFixtureFile(t, filepath.Join(clean, "scripts", "run.sh"), "#!/bin/sh\n", 0o755)
	require.NoError(t, os.MkdirAll(filepath.Join(clean, "empty"), 0o755))
	issues = checkDir(t, clean)
	assert.False(t, skillbundle.HasErrors(issues))
	joined = strings.Join(issueMessages(issues), "\n")
	assert.Contains(t, joined, "0755")
	assert.Contains(t, joined, "empty directory")
}

// checkDir runs the walker the way `memory skills validate` does: rooted at the
// directory's parent, so the name == directory rule can see the real name.
func checkDir(t *testing.T, dir string) []skillbundle.Issue {
	t.Helper()
	return skillbundle.CheckDir(os.DirFS(filepath.Dir(dir)), filepath.Base(dir))
}

func issueMessages(issues []skillbundle.Issue) []string {
	out := make([]string, 0, len(issues))
	for _, i := range issues {
		out = append(out, i.Path+": "+i.Message)
	}
	return out
}

// writeStrategySkill writes a SKILL.md whose frontmatter name is frontmatterName
// into directory dir.
func writeStrategySkill(t *testing.T, dir, frontmatterName string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "scripts"), 0o755))
	writeFixtureFile(t, filepath.Join(dir, "SKILL.md"),
		"---\nname: "+frontmatterName+"\ndescription: d\n---\n# "+frontmatterName+"\n", 0o644)
}

// TestValidateIssuesAreCounted pins the exit-status contract: errors fail the
// command, warnings alone do not.
func TestValidateIssuesAreCounted(t *testing.T) {
	errs, warnings := countValidateIssues([]validateIssue{
		{Severity: string(skillbundle.SeverityError)},
		{Severity: string(skillbundle.SeverityWarning)},
		{Severity: string(skillbundle.SeverityInfo)},
	})
	assert.Equal(t, 1, errs)
	assert.Equal(t, 1, warnings)
}

// ---------------------------------------------------------------------------
// Positional `memory skills import <path>`: a directory is the whole bundle,
// a file is body-only and says what it left behind.
// ---------------------------------------------------------------------------

// runImportSkillPath drives importSkillPath with the same non-interactive client
// importFoundSkills tests use, and returns stdout/stderr.
func runImportSkillPath(t *testing.T, c *client.Client, path string) (string, string) {
	t.Helper()
	var out, errOut bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	require.NoError(t, importSkillPath(cmd, c, "", "", path))
	return out.String(), errOut.String()
}

// A directory argument must take the whole-bundle path: the same walker
// `--from-dir` uses, so the three sibling files are stored.
func TestImportSkillPath_DirectoryStoresSiblingFiles(t *testing.T) {
	srv, store := newBundleTestServer(t)
	c := newImportTestClient(t, srv.URL)

	dir := writeSkillFixture(t, t.TempDir(), "deploy-checklist")
	out, errOut := runImportSkillPath(t, c, dir)

	assert.Contains(t, out, "Imported 'deploy-checklist' (3 file(s))", "stderr: %s", errOut)
	assert.Empty(t, errOut, "a whole-bundle import drops nothing, so it has nothing to warn about")

	imported := store.byName("deploy-checklist")
	require.NotNil(t, imported)
	store.mu.Lock()
	stored := store.files[imported.ID]
	store.mu.Unlock()
	require.Len(t, stored, 3)
	assert.Contains(t, stored, "scripts/run.sh")
	assert.Contains(t, stored, "references/api.md")
	assert.Contains(t, stored, "assets/templates/report.html")
}

// A file argument imports the body and names the siblings it did not read —
// once the command has the whole-bundle path, silence here would be the exact
// silent-loss failure mode the bundle support exists to remove.
func TestImportSkillPath_FileWarnsAboutUnimportedSiblings(t *testing.T) {
	srv, store := newBundleTestServer(t)
	c := newImportTestClient(t, srv.URL)

	dir := writeSkillFixture(t, t.TempDir(), "deploy-checklist")
	out, errOut := runImportSkillPath(t, c, filepath.Join(dir, "SKILL.md"))

	assert.Contains(t, out, "Skill imported!")
	assert.Contains(t, errOut, "has sibling entries that are NOT imported")
	assert.Contains(t, errOut, "scripts/")
	assert.Contains(t, errOut, "references/")
	assert.Contains(t, errOut, "assets/")
	assert.Contains(t, errOut, "memory skills import --from-dir "+dir,
		"the warning must name the command that imports the whole bundle")

	imported := store.byName("deploy-checklist")
	require.NotNil(t, imported)
	assert.Contains(t, imported.Content, "# Deploy checklist")
	store.mu.Lock()
	stored := store.files[imported.ID]
	store.mu.Unlock()
	assert.Empty(t, stored, "a single-file import stores the body only")
}

// A lone SKILL.md has no siblings to lose, so the warning would be noise.
func TestImportSkillPath_LoneFileDoesNotWarn(t *testing.T) {
	srv, _ := newBundleTestServer(t)
	c := newImportTestClient(t, srv.URL)

	dir := t.TempDir()
	writeFixtureFile(t, filepath.Join(dir, "SKILL.md"),
		"---\nname: lone-skill\ndescription: d\n---\n# lone\n", 0o644)

	out, errOut := runImportSkillPath(t, c, filepath.Join(dir, "SKILL.md"))
	assert.Contains(t, out, "Skill imported!")
	assert.Empty(t, errOut)
}
