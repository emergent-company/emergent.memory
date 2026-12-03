package skills

import (
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"path"
	"sync"

	"github.com/labstack/echo/v5"

	"github.com/emergent-company/emergent.memory/apps/server/pkg/skillbundle/catalog"
	"github.com/emergent-company/emergent.memory/pkg/agentskills"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
)

// agentSkillsIndex is the generated discovery index. It is written by
// cmd/gen-agent-skills-index from the built-in skill catalog. The skill bodies
// are not committed here: they are served from that same embedded catalog
// (skillbundle/catalog.Builtin), so a large SKILL.md is committed once and the
// index is the only artifact a reviewer has to read (product #1821).
//
//go:embed agent_skills/index.json
var agentSkillsIndex embed.FS

// discoveryPaths are the public routes the discovery index advertises. They are
// registered without authentication: the skills client fetches them before a
// user signs in, and they expose only content that already ships in the CLI.
const (
	agentSkillsIndexPath   = "/.well-known/agent-skills/index.json"
	agentSkillsArtifactDir = "/.well-known/agent-skills"
)

// discoveryCatalog is the parsed discovery snapshot, ready to serve. The
// artifact bytes are held by index URL, so a request can only read the exact
// files the published index names.
type discoveryCatalog struct {
	indexJSON []byte
	skills    map[string]agentskills.Entry
	artifacts map[string][]byte
}

var (
	discoveryOnce sync.Once
	discoveryData discoveryCatalog
	discoveryErr  error
)

// loadDiscovery parses the embedded snapshot exactly once. A malformed build
// artifact is cached and returned on every call, so a broken generator output
// fails the endpoint loudly instead of serving a partial catalog.
func loadDiscovery() (discoveryCatalog, error) {
	discoveryOnce.Do(func() {
		discoveryData, discoveryErr = parseDiscovery(agentSkillsIndex, catalog.Builtin())
	})
	return discoveryData, discoveryErr
}

func parseDiscovery(indexFS, catalogFS fs.FS) (discoveryCatalog, error) {
	indexJSON, err := fs.ReadFile(indexFS, "agent_skills/index.json")
	if err != nil {
		return discoveryCatalog{}, fmt.Errorf("reading embedded agent-skills index: %w", err)
	}
	var index agentskills.Index
	if err := json.Unmarshal(indexJSON, &index); err != nil {
		return discoveryCatalog{}, fmt.Errorf("parsing embedded agent-skills index: %w", err)
	}
	if index.Schema != agentskills.DiscoverySchemaURL {
		return discoveryCatalog{}, fmt.Errorf("embedded agent-skills index has schema %q, want %q", index.Schema, agentskills.DiscoverySchemaURL)
	}

	// The artifacts are the catalog's own bytes: building the same snapshot the
	// generator built is what makes the served SKILL.md match the digest the
	// committed index names.
	snapshot, err := agentskills.Build(catalogFS, ".")
	if err != nil {
		return discoveryCatalog{}, fmt.Errorf("building the built-in skill catalog: %w", err)
	}

	served := discoveryCatalog{
		indexJSON: indexJSON,
		skills:    make(map[string]agentskills.Entry, len(index.Skills)),
		artifacts: make(map[string][]byte, len(index.Skills)),
	}
	for _, entry := range index.Skills {
		data, ok := snapshot.Files[entry.URL]
		if !ok {
			return discoveryCatalog{}, fmt.Errorf("the built-in catalog has no artifact %q for skill %q", entry.URL, entry.Name)
		}
		if got := agentskills.Digest(data); got != entry.Digest {
			return discoveryCatalog{}, fmt.Errorf("artifact for skill %q has digest %s, want %s", entry.Name, got, entry.Digest)
		}
		served.skills[entry.Name] = entry
		served.artifacts[entry.URL] = data
	}
	return served, nil
}

// AgentSkillsIndex handles GET /.well-known/agent-skills/index.json.
// @Summary      Agent-skills discovery index
// @Description  Version 0.2.0 discovery index for the built-in Memory skills, consumed by `npx skills add <host>`. Public: the skills client reads it before authentication.
// @Tags         skills
// @Produce      json
// @Success      200 {object} agentskills.Index
// @Failure      500 {object} apperror.Error
// @Router       /.well-known/agent-skills/index.json [get]
func (h *Handler) AgentSkillsIndex(c *echo.Context) error {
	disc, err := loadDiscovery()
	if err != nil {
		return apperror.NewInternal("agent-skills discovery index is unavailable", err)
	}
	return c.Blob(http.StatusOK, "application/json; charset=utf-8", disc.indexJSON)
}

// AgentSkillsArtifact handles GET /.well-known/agent-skills/:name/:file, the
// artifact URL each index entry names.
// @Summary      Agent-skills artifact
// @Description  Serves one built-in skill artifact named by the discovery index: SKILL.md for a skill-md entry, or the skill's tar.gz for an archive entry. Public, like the index.
// @Tags         skills
// @Produce      plain
// @Param        name path string true "Skill name from the discovery index"
// @Param        file path string true "Artifact file name from the discovery index entry URL"
// @Success      200 {file} file
// @Failure      404 {object} apperror.Error
// @Failure      500 {object} apperror.Error
// @Router       /.well-known/agent-skills/{name}/{file} [get]
func (h *Handler) AgentSkillsArtifact(c *echo.Context) error {
	name := c.Param("name")
	file := c.Param("file")

	disc, err := loadDiscovery()
	if err != nil {
		return apperror.NewInternal("agent-skills discovery index is unavailable", err)
	}

	entry, ok := disc.skills[name]
	if !ok || path.Base(entry.URL) != file {
		return apperror.NewNotFound("agent skill artifact", name+"/"+file)
	}
	data, ok := disc.artifacts[entry.URL]
	if !ok {
		return apperror.NewNotFound("agent skill artifact", name+"/"+file)
	}

	contentType := "application/gzip"
	if entry.Type == agentskills.ArtifactTypeSkillMD {
		contentType = "text/markdown; charset=utf-8"
	}
	return c.Blob(http.StatusOK, contentType, data)
}
