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

	"github.com/emergent-company/emergent.memory/pkg/agentskills"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
)

// agentSkillsArtifacts is the generated discovery snapshot: index.json plus
// each skill's SKILL.md (or tar.gz) artifact. It is written by
// cmd/gen-agent-skills-index from apps/cli/internal/skillsfs/skills, so the
// served catalog is the same built-in catalog the CLI embeds.
//
//go:embed agent_skills
var agentSkillsArtifacts embed.FS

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
		discoveryData, discoveryErr = parseDiscovery(agentSkillsArtifacts)
	})
	return discoveryData, discoveryErr
}

func parseDiscovery(fsys fs.FS) (discoveryCatalog, error) {
	indexJSON, err := fs.ReadFile(fsys, "agent_skills/index.json")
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

	catalog := discoveryCatalog{
		indexJSON: indexJSON,
		skills:    make(map[string]agentskills.Entry, len(index.Skills)),
		artifacts: make(map[string][]byte, len(index.Skills)),
	}
	for _, entry := range index.Skills {
		data, err := fs.ReadFile(fsys, path.Join("agent_skills", entry.URL))
		if err != nil {
			return discoveryCatalog{}, fmt.Errorf("reading artifact for skill %q: %w", entry.Name, err)
		}
		if got := agentskills.Digest(data); got != entry.Digest {
			return discoveryCatalog{}, fmt.Errorf("artifact for skill %q has digest %s, want %s", entry.Name, got, entry.Digest)
		}
		catalog.skills[entry.Name] = entry
		catalog.artifacts[entry.URL] = data
	}
	return catalog, nil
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
	catalog, err := loadDiscovery()
	if err != nil {
		return apperror.NewInternal("agent-skills discovery index is unavailable", err)
	}
	return c.Blob(http.StatusOK, "application/json; charset=utf-8", catalog.indexJSON)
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

	catalog, err := loadDiscovery()
	if err != nil {
		return apperror.NewInternal("agent-skills discovery index is unavailable", err)
	}

	entry, ok := catalog.skills[name]
	if !ok || path.Base(entry.URL) != file {
		return apperror.NewNotFound("agent skill artifact", name+"/"+file)
	}
	data, ok := catalog.artifacts[entry.URL]
	if !ok {
		return apperror.NewNotFound("agent skill artifact", name+"/"+file)
	}

	contentType := "application/gzip"
	if entry.Type == agentskills.ArtifactTypeSkillMD {
		contentType = "text/markdown; charset=utf-8"
	}
	return c.Blob(http.StatusOK, contentType, data)
}
