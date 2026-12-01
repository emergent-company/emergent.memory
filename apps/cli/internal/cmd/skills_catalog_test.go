package cmd

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/apps/server/pkg/skillbundle"
	"github.com/emergent-company/emergent.memory/apps/server/pkg/skillbundle/catalog"
)

// resetCatalogFlags restores the package-level output flags the catalog
// commands read, so one test cannot leak JSON mode into the next.
func resetCatalogFlags(t *testing.T) {
	t.Helper()
	oldJSON, oldOutput, oldSource := skillJSONFlag, output, skillCatalogSourceFlag
	t.Cleanup(func() {
		skillJSONFlag, output, skillCatalogSourceFlag = oldJSON, oldOutput, oldSource
	})
	skillJSONFlag, output, skillCatalogSourceFlag = false, "", ""
}

func TestCatalogListShowsBothSources(t *testing.T) {
	resetCatalogFlags(t)
	cmd := &cobra.Command{}
	var buf bytes.Buffer
	cmd.SetOut(&buf)

	require.NoError(t, runSkillCatalogList(cmd, nil))
	out := buf.String()
	assert.Contains(t, out, "memory-query")
	assert.Contains(t, out, "brainstorming")
	assert.Contains(t, out, "builtin")
	assert.Contains(t, out, "curated")
	assert.Contains(t, out, "install <name>")
}

func TestCatalogListFiltersSourceAndQuery(t *testing.T) {
	resetCatalogFlags(t)
	cmd := &cobra.Command{}
	var buf bytes.Buffer
	cmd.SetOut(&buf)

	skillCatalogSourceFlag = catalog.SourceCurated
	require.NoError(t, runSkillCatalogList(cmd, []string{"debug"}))
	out := buf.String()
	assert.Contains(t, out, "systematic-debugging")
	assert.NotContains(t, out, "memory-query", "a curated filter must not list a built-in skill")
}

func TestCatalogListJSONOmitsSnapshots(t *testing.T) {
	resetCatalogFlags(t)
	skillJSONFlag = true
	cmd := &cobra.Command{}
	var buf bytes.Buffer
	cmd.SetOut(&buf)

	require.NoError(t, runSkillCatalogList(cmd, nil))
	var views []catalogView
	require.NoError(t, json.Unmarshal(buf.Bytes(), &views))
	require.NotEmpty(t, views)
	for _, v := range views {
		assert.NotEmpty(t, v.Name)
		assert.NotEmpty(t, v.Source)
	}
	assert.False(t, strings.Contains(buf.String(), "skill_md"), "the listing must not carry every skill body")
}

func TestCatalogListRejectsUnknownSource(t *testing.T) {
	resetCatalogFlags(t)
	skillCatalogSourceFlag = "third-party"
	err := runSkillCatalogList(&cobra.Command{}, nil)
	assert.ErrorContains(t, err, "unknown source")
}

func TestCatalogShowUnknownName(t *testing.T) {
	resetCatalogFlags(t)
	err := runSkillCatalogShow(&cobra.Command{}, []string{"not-a-skill"})
	assert.ErrorContains(t, err, "not in the catalog")
}

func TestCatalogShowTextAndJSON(t *testing.T) {
	resetCatalogFlags(t)
	cmd := &cobra.Command{}
	var buf bytes.Buffer
	cmd.SetOut(&buf)

	require.NoError(t, runSkillCatalogShow(cmd, []string{"memory-query"}))
	assert.Contains(t, buf.String(), "Name:        memory-query")
	assert.Contains(t, buf.String(), "Install with: memory skills catalog install memory-query")

	resetCatalogFlags(t)
	skillJSONFlag = true
	var jsonBuf bytes.Buffer
	cmd.SetOut(&jsonBuf)
	require.NoError(t, runSkillCatalogShow(cmd, []string{"brainstorming"}))
	var entry catalog.Entry
	require.NoError(t, json.Unmarshal(jsonBuf.Bytes(), &entry))
	assert.Equal(t, "brainstorming", entry.Name)
	assert.Equal(t, catalog.SourceCurated, entry.Source)
	assert.NotEmpty(t, entry.SkillMD)
	assert.Equal(t, entry.Digest, catalog.ComputeDigest(entry.SkillMD, entry.Files))
}

// TestCatalogFoundSkillRoundTripsSnapshot is the install invariant: the
// materialized entry must bundle back to exactly the snapshot the catalog
// validated, so install is the normal import path and not a lossy copy.
func TestCatalogFoundSkillRoundTripsSnapshot(t *testing.T) {
	for _, name := range []string{"memory-query", "brainstorming", "writing-skills"} {
		t.Run(name, func(t *testing.T) {
			entry, ok, err := catalog.Get(name)
			require.NoError(t, err)
			require.True(t, ok)

			skill, cleanup, err := catalogFoundSkill(entry)
			require.NoError(t, err)
			defer cleanup()

			body, files, warnings, err := skillBundleFor(skill)
			require.NoError(t, err)
			assert.Empty(t, warnings)

			parsed, err := skillbundle.ParseSkillMarkdown([]byte(entry.SkillMD))
			require.NoError(t, err)
			assert.Equal(t, parsed.Body, body)

			require.Len(t, files, len(entry.Files))
			for i, f := range entry.Files {
				assert.Equal(t, f.Path, files[i].Path)
				assert.Equal(t, f.Content, string(files[i].Content))
				assert.Equal(t, f.Mode, files[i].Mode)
			}
		})
	}
}
