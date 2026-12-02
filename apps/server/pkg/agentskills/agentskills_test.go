package agentskills

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func skillMarkdown(name, description string) string {
	return "---\nname: " + name + "\ndescription: " + description + "\n---\n\n# " + name + "\n"
}

func TestBuildSkillMDEntry(t *testing.T) {
	body := skillMarkdown("alpha", "Alpha skill.")
	fsys := fstest.MapFS{
		"skills/alpha/SKILL.md": &fstest.MapFile{Data: []byte(body)},
	}

	snapshot, err := Build(fsys, "skills")
	require.NoError(t, err)
	require.Len(t, snapshot.Index.Skills, 1)

	assert.Equal(t, DiscoverySchemaURL, snapshot.Index.Schema)
	entry := snapshot.Index.Skills[0]
	assert.Equal(t, "alpha", entry.Name)
	assert.Equal(t, ArtifactTypeSkillMD, entry.Type)
	assert.Equal(t, "Alpha skill.", entry.Description)
	assert.Equal(t, "alpha/SKILL.md", entry.URL)
	assert.Equal(t, Digest([]byte(body)), entry.Digest)
	assert.Equal(t, []byte(body), snapshot.Files["alpha/SKILL.md"])

	// The index itself is part of the artifact set and names the entry.
	indexJSON := snapshot.Files[IndexFile]
	require.NotEmpty(t, indexJSON)
	var index Index
	require.NoError(t, json.Unmarshal(indexJSON, &index))
	require.Len(t, index.Skills, 1)
	assert.Equal(t, entry, index.Skills[0])
}

func TestBuildArchiveEntry(t *testing.T) {
	body := skillMarkdown("alpha", "Alpha skill.")
	fsys := fstest.MapFS{
		"skills/alpha/SKILL.md":       &fstest.MapFile{Data: []byte(body)},
		"skills/alpha/reference.md":   &fstest.MapFile{Data: []byte("reference\n")},
		"skills/alpha/scripts/run.sh": &fstest.MapFile{Data: []byte("#!/bin/sh\necho hi\n"), Mode: 0o755},
	}

	first, err := Build(fsys, "skills")
	require.NoError(t, err)
	require.Len(t, first.Index.Skills, 1)
	entry := first.Index.Skills[0]
	assert.Equal(t, ArtifactTypeArchive, entry.Type)
	assert.Equal(t, "alpha.tar.gz", entry.URL)

	archiveBytes := first.Files["alpha.tar.gz"]
	require.NotEmpty(t, archiveBytes)
	assert.Equal(t, Digest(archiveBytes), entry.Digest)

	// A second build of the same input must produce byte-identical output,
	// otherwise the digest would change on every generation.
	second, err := Build(fsys, "skills")
	require.NoError(t, err)
	assert.Equal(t, archiveBytes, second.Files["alpha.tar.gz"])

	got := readArchive(t, archiveBytes)
	assert.Equal(t, body, string(got["SKILL.md"]))
	assert.Equal(t, "reference\n", string(got["reference.md"]))
	assert.Equal(t, "#!/bin/sh\necho hi\n", string(got["scripts/run.sh"]))
}

func readArchive(t *testing.T, data []byte) map[string][]byte {
	t.Helper()
	gz, err := gzip.NewReader(bytes.NewReader(data))
	require.NoError(t, err)
	defer gz.Close()
	tr := tar.NewReader(gz)
	files := make(map[string][]byte)
	for {
		header, err := tr.Next()
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		content, err := io.ReadAll(tr)
		require.NoError(t, err)
		files[header.Name] = content
	}
	return files
}

func TestBuildRejectsBrokenCatalog(t *testing.T) {
	t.Run("directory name must match frontmatter", func(t *testing.T) {
		fsys := fstest.MapFS{
			"skills/alpha/SKILL.md": &fstest.MapFile{Data: []byte(skillMarkdown("beta", "Beta skill."))},
		}
		_, err := Build(fsys, "skills")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "does not match directory")
	})

	t.Run("a stray file is not a skill", func(t *testing.T) {
		fsys := fstest.MapFS{
			"skills/README.md": &fstest.MapFile{Data: []byte("not a skill")},
		}
		_, err := Build(fsys, "skills")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "only skill directories")
	})

	t.Run("missing catalog", func(t *testing.T) {
		_, err := Build(fstest.MapFS{}, "skills")
		require.Error(t, err)
	})
}

func TestBuildMarketplace(t *testing.T) {
	index := Index{
		Schema: DiscoverySchemaURL,
		Skills: []Entry{{Name: "alpha"}, {Name: "beta"}},
	}
	data, err := BuildMarketplace(index, "catalog/builtin", "Emergent Company", "https://example.com")
	require.NoError(t, err)

	var marketplace Marketplace
	require.NoError(t, json.Unmarshal(data, &marketplace))
	require.Len(t, marketplace.Plugins, 1)
	assert.Equal(t, "memory", marketplace.Plugins[0].Name)
	assert.Equal(t, "./", marketplace.Plugins[0].Source)
	assert.Equal(t, []string{
		"./catalog/builtin/alpha",
		"./catalog/builtin/beta",
	}, marketplace.Plugins[0].Skills)
}

func TestVerify(t *testing.T) {
	snapshot := &Snapshot{Files: map[string][]byte{
		IndexFile:        []byte("{}\n"),
		"alpha/SKILL.md": []byte("alpha\n"),
	}}

	t.Run("matching tree", func(t *testing.T) {
		fsys := fstest.MapFS{
			"out/index.json":     &fstest.MapFile{Data: []byte("{}\n")},
			"out/alpha/SKILL.md": &fstest.MapFile{Data: []byte("alpha\n")},
		}
		require.NoError(t, Verify(snapshot, fsys, "out"))
	})

	t.Run("stale, missing and unexpected files", func(t *testing.T) {
		fsys := fstest.MapFS{
			"out/index.json":    &fstest.MapFile{Data: []byte("stale\n")},
			"out/extra/note.md": &fstest.MapFile{Data: []byte("extra\n")},
		}
		err := Verify(snapshot, fsys, "out")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "out of date index.json")
		assert.Contains(t, err.Error(), "missing alpha/SKILL.md")
		assert.Contains(t, err.Error(), "unexpected extra/note.md")
	})
}

func TestVerifyIndex(t *testing.T) {
	catalog := fstest.MapFS{
		"alpha/SKILL.md": &fstest.MapFile{Data: []byte(skillMarkdown("alpha", "Alpha skill."))},
	}
	snapshot, err := Build(catalog, ".")
	require.NoError(t, err)
	index := snapshot.Files[IndexFile]

	ok := fstest.MapFS{"out/" + IndexFile: &fstest.MapFile{Data: index}}
	require.NoError(t, VerifyIndex(snapshot, ok, "out"))

	// A committed skill body is not what this snapshot ships any more: only the
	// index is on disk, so a leftover copy is a stale artifact.
	withCopy := fstest.MapFS{
		"out/" + IndexFile:   &fstest.MapFile{Data: index},
		"out/alpha/SKILL.md": &fstest.MapFile{Data: []byte("x")},
	}
	err = VerifyIndex(snapshot, withCopy, "out")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unexpected alpha/SKILL.md")

	stale := fstest.MapFS{"out/" + IndexFile: &fstest.MapFile{Data: []byte("{}")}}
	err = VerifyIndex(snapshot, stale, "out")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "out of date "+IndexFile)

	missing := fstest.MapFS{}
	err = VerifyIndex(snapshot, missing, "out")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "missing "+IndexFile)
}
