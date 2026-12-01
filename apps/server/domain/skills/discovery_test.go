package skills

import (
	"encoding/json"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"testing"
	"testing/fstest"

	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/pkg/agentskills"
)

func embeddedIndex(t *testing.T) (agentskills.Index, []byte) {
	t.Helper()
	indexJSON, err := fs.ReadFile(agentSkillsArtifacts, "agent_skills/index.json")
	require.NoError(t, err)
	var index agentskills.Index
	require.NoError(t, json.Unmarshal(indexJSON, &index))
	return index, indexJSON
}

func TestEmbeddedDiscoveryIndexIsInstallable(t *testing.T) {
	index, _ := embeddedIndex(t)

	assert.Equal(t, agentskills.DiscoverySchemaURL, index.Schema)
	require.NotEmpty(t, index.Skills)

	var previous string
	for _, entry := range index.Skills {
		assert.NotEmpty(t, entry.Name)
		assert.NotEmpty(t, entry.Description)
		assert.Regexp(t, `^[a-z0-9]+(-[a-z0-9]+)*$`, entry.Name)
		assert.Greater(t, entry.Name, previous, "skills must be sorted by name without duplicates")
		previous = entry.Name

		switch entry.Type {
		case agentskills.ArtifactTypeSkillMD:
			assert.Equal(t, entry.Name+"/SKILL.md", entry.URL)
		case agentskills.ArtifactTypeArchive:
			assert.Equal(t, entry.Name+".tar.gz", entry.URL)
		default:
			t.Errorf("skill %q has unsupported artifact type %q", entry.Name, entry.Type)
		}

		data, err := fs.ReadFile(agentSkillsArtifacts, path.Join("agent_skills", entry.URL))
		require.NoError(t, err, "artifact %q must be embedded", entry.URL)
		assert.Equal(t, agentskills.Digest(data), entry.Digest)
	}
}

func TestAgentSkillsIndexHandler(t *testing.T) {
	_, indexJSON := embeddedIndex(t)
	h := NewHandler(nil, slog.Default(), nil)

	c, rec := discoveryContext(t, http.MethodGet, agentSkillsIndexPath)
	require.NoError(t, h.AgentSkillsIndex(c))

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "application/json; charset=utf-8", rec.Header().Get("Content-Type"))
	assert.Equal(t, indexJSON, rec.Body.Bytes())
}

func TestAgentSkillsArtifactHandler(t *testing.T) {
	index, _ := embeddedIndex(t)
	h := NewHandler(nil, slog.Default(), nil)

	var skillMDEntry agentskills.Entry
	for _, entry := range index.Skills {
		if entry.Type == agentskills.ArtifactTypeSkillMD {
			skillMDEntry = entry
			break
		}
	}
	require.NotEmpty(t, skillMDEntry.Name, "the catalog must contain a SKILL.md skill")

	want, err := fs.ReadFile(agentSkillsArtifacts, path.Join("agent_skills", skillMDEntry.URL))
	require.NoError(t, err)

	c, rec := discoveryContext(t, http.MethodGet,
		"/.well-known/agent-skills/"+skillMDEntry.Name+"/SKILL.md",
		"name", skillMDEntry.Name, "file", "SKILL.md")
	require.NoError(t, h.AgentSkillsArtifact(c))

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "text/markdown; charset=utf-8", rec.Header().Get("Content-Type"))
	assert.Equal(t, want, rec.Body.Bytes())
}

func TestAgentSkillsArtifactHandlerRejectsUnknownPaths(t *testing.T) {
	h := NewHandler(nil, slog.Default(), nil)

	for _, tc := range []struct {
		name  string
		skill string
		file  string
	}{
		{"unknown skill", "no-such-skill", "SKILL.md"},
		{"wrong artifact file", "memory-graph", "other.tar.gz"},
		{"path traversal", "..", "SKILL.md"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := discoveryContext(t, http.MethodGet, "/.well-known/agent-skills/x/y", "name", tc.skill, "file", tc.file)
			require.Error(t, h.AgentSkillsArtifact(c))
		})
	}
}

// TestAgentSkillsRoutesServePublicly registers the two discovery routes on one
// Echo instance. Echo rejects a static and a parameter route that conflict at
// the same depth, so this guards the public surface against a routing panic as
// well as checking the paths resolve end to end.
func TestAgentSkillsRoutesServePublicly(t *testing.T) {
	e := echo.New()
	h := NewHandler(nil, slog.Default(), nil)
	e.GET(agentSkillsIndexPath, h.AgentSkillsIndex)
	e.GET(agentSkillsArtifactDir+"/:name/:file", h.AgentSkillsArtifact)

	index, _ := embeddedIndex(t)
	require.NotEmpty(t, index.Skills)
	first := index.Skills[0]
	artifactURL := agentSkillsArtifactDir + "/" + first.Name + "/" + path.Base(first.URL)

	for _, target := range []string{agentSkillsIndexPath, artifactURL} {
		req := httptest.NewRequest(http.MethodGet, target, nil)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusOK, rec.Code, "GET %s", target)
		assert.NotEmpty(t, rec.Body.Bytes(), "GET %s", target)
	}
}

func TestParseDiscoveryValidatesArtifacts(t *testing.T) {
	skillMD := []byte("---\nname: alpha\ndescription: Alpha skill.\n---\n# alpha\n")
	archive := []byte("archive bytes")
	index := agentskills.Index{
		Schema: agentskills.DiscoverySchemaURL,
		Skills: []agentskills.Entry{
			{Name: "alpha", Type: agentskills.ArtifactTypeSkillMD, Description: "Alpha skill.", URL: "alpha/SKILL.md", Digest: agentskills.Digest(skillMD)},
			{Name: "beta", Type: agentskills.ArtifactTypeArchive, Description: "Beta skill.", URL: "beta.tar.gz", Digest: agentskills.Digest(archive)},
		},
	}
	indexJSON, err := json.Marshal(index)
	require.NoError(t, err)

	t.Run("valid snapshot", func(t *testing.T) {
		catalog, err := parseDiscovery(fstest.MapFS{
			"agent_skills/index.json":     &fstest.MapFile{Data: indexJSON},
			"agent_skills/alpha/SKILL.md": &fstest.MapFile{Data: skillMD},
			"agent_skills/beta.tar.gz":    &fstest.MapFile{Data: archive},
		})
		require.NoError(t, err)
		assert.Equal(t, skillMD, catalog.artifacts["alpha/SKILL.md"])
		assert.Equal(t, archive, catalog.artifacts["beta.tar.gz"])
	})

	t.Run("wrong schema", func(t *testing.T) {
		bad, err := json.Marshal(agentskills.Index{Schema: "https://example.com/other.json"})
		require.NoError(t, err)
		_, err = parseDiscovery(fstest.MapFS{"agent_skills/index.json": &fstest.MapFile{Data: bad}})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "schema")
	})

	t.Run("digest mismatch", func(t *testing.T) {
		bad, err := json.Marshal(agentskills.Index{
			Schema: agentskills.DiscoverySchemaURL,
			Skills: []agentskills.Entry{{Name: "alpha", Type: agentskills.ArtifactTypeSkillMD, URL: "alpha/SKILL.md", Digest: agentskills.Digest([]byte("something else"))}},
		})
		require.NoError(t, err)
		_, err = parseDiscovery(fstest.MapFS{
			"agent_skills/index.json":     &fstest.MapFile{Data: bad},
			"agent_skills/alpha/SKILL.md": &fstest.MapFile{Data: skillMD},
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "digest")
	})

	t.Run("missing artifact", func(t *testing.T) {
		bad, err := json.Marshal(agentskills.Index{
			Schema: agentskills.DiscoverySchemaURL,
			Skills: []agentskills.Entry{{Name: "alpha", Type: agentskills.ArtifactTypeSkillMD, URL: "alpha/SKILL.md", Digest: agentskills.Digest(skillMD)}},
		})
		require.NoError(t, err)
		_, err = parseDiscovery(fstest.MapFS{"agent_skills/index.json": &fstest.MapFile{Data: bad}})
		require.Error(t, err)
	})
}

// TestEmbeddedDiscoverySnapshotMatchesCatalog is the drift guard: the committed
// artifact directory and marketplace must be exactly what the generator builds
// from the built-in catalog. scripts/preflight/cli-skill-pin.sh runs the same
// check with the generator's -check flag.
func TestEmbeddedDiscoverySnapshotMatchesCatalog(t *testing.T) {
	root := repoRoot(t)
	const catalogDir = "apps/cli/internal/skillsfs/skills"

	snapshot, err := agentskills.Build(os.DirFS(root), catalogDir)
	require.NoError(t, err)

	embedded, err := fs.Sub(agentSkillsArtifacts, "agent_skills")
	require.NoError(t, err)
	require.NoError(t, agentskills.Verify(snapshot, embedded, "."))

	wantMarketplace, err := agentskills.BuildMarketplace(snapshot.Index, catalogDir,
		"Emergent Company", "https://github.com/emergent-company")
	require.NoError(t, err)
	gotMarketplace, err := os.ReadFile(filepath.Join(root, agentskills.MarketplaceFileName))
	require.NoError(t, err)
	assert.Equal(t, string(wantMarketplace), string(gotMarketplace))
}

// repoRoot locates the repository root from the test source path, falling back
// to walking up from the working directory. It fails rather than skips: a
// missing checkout is a broken test environment, not a reason to stop guarding
// the artifacts.
func repoRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if ok && filepath.IsAbs(file) {
		root := filepath.Clean(filepath.Join(filepath.Dir(file), "..", "..", "..", ".."))
		if _, err := os.Stat(filepath.Join(root, "go.work")); err == nil {
			return root
		}
	}
	dir, err := os.Getwd()
	require.NoError(t, err)
	for range 10 {
		if _, err := os.Stat(filepath.Join(dir, "go.work")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	t.Fatal("could not locate the repository root (go.work)")
	return ""
}

func discoveryContext(t *testing.T, method, target string, params ...string) (echo.Context, *httptest.ResponseRecorder) {
	t.Helper()
	e := echo.New()
	req := httptest.NewRequest(method, target, nil)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	if len(params) > 0 {
		names := make([]string, 0, len(params)/2)
		values := make([]string, 0, len(params)/2)
		for i := 0; i+1 < len(params); i += 2 {
			names = append(names, params[i])
			values = append(values, params[i+1])
		}
		c.SetParamNames(names...)
		c.SetParamValues(values...)
	}
	return c, rec
}
