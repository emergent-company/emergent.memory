package catalog

import (
	"encoding/json"
	"os"
	"path"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBuiltinCatalogLoads(t *testing.T) {
	entries, err := List(SourceBuiltin)
	require.NoError(t, err)
	require.Len(t, entries, 11, "the built-in memory-* catalog ships 11 skills")

	seen := make(map[string]bool, len(entries))
	for _, e := range entries {
		assert.Equal(t, SourceBuiltin, e.Source)
		assert.NotEmpty(t, e.Name)
		assert.NotEmpty(t, e.Description, "%s has no description", e.Name)
		assert.NotEmpty(t, e.SkillMD, "%s has no SKILL.md", e.Name)
		assert.NotEmpty(t, e.Digest, "%s has no digest", e.Name)
		assert.Empty(t, e.Ref, "a built-in row has no upstream ref")
		assert.False(t, seen[e.Name], "duplicate built-in name %q", e.Name)
		seen[e.Name] = true
	}
	assert.True(t, seen["memory-query"], "memory-query must be in the built-in catalog")
}

func TestCuratedCatalogOrdersAndValidates(t *testing.T) {
	entries, err := List(SourceCurated)
	require.NoError(t, err)
	require.NotEmpty(t, entries)

	refs := readSourceRefs(t)
	require.Len(t, entries, len(refs), "catalog rows must match sources.txt exactly")
	for i, e := range entries {
		assert.Equal(t, SourceCurated, e.Source)
		assert.Equal(t, refs[i], e.Ref, "row %d must keep sources.txt order", i)
		assert.NotEmpty(t, e.License)
		assert.True(t, PermissiveLicenses[e.License], "%s licence %q is not permissive", e.Name, e.License)
		_, _, sha, _, err := ParseRef(e.Ref)
		require.NoError(t, err)
		assert.Len(t, sha, 40, "%s is not pinned to a commit", e.Name)
		assert.Equal(t, e.Digest, ComputeDigest(e.SkillMD, e.Files), "%s digest drifted from its snapshot", e.Name)
	}
}

// TestCuratedCatalogIsPinnedToSources is the drift check the refresh tool's PR
// review relies on: the committed snapshot and the reviewed source list must
// name the same skills, in the same order, pinned to the same commits.
func TestCuratedCatalogIsPinnedToSources(t *testing.T) {
	refs := readSourceRefs(t)
	entries, err := List(SourceCurated)
	require.NoError(t, err)
	require.Len(t, entries, len(refs))
	for i, ref := range refs {
		_, _, _, dir, err := ParseRef(ref)
		require.NoError(t, err)
		assert.Equal(t, ref, entries[i].Ref, "row %d must match sources.txt", i)
		assert.Equal(t, base(dir), entries[i].Name, "row %d name must match its source directory", i)
	}
}

func readSourceRefs(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile("curated/sources.txt")
	require.NoError(t, err)
	var refs []string
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		refs = append(refs, line)
	}
	return refs
}

func base(p string) string {
	if i := strings.LastIndex(p, "/"); i >= 0 {
		return p[i+1:]
	}
	return p
}

func TestSearchRanksNameBeforeDescription(t *testing.T) {
	entries, err := Search("memory", "")
	require.NoError(t, err)
	require.NotEmpty(t, entries)
	assert.True(t, strings.HasPrefix(entries[0].Name, "memory"), "a name match must rank first")

	byDescription, err := Search("knowledge graph", "")
	require.NoError(t, err)
	require.NotEmpty(t, byDescription)
}

func TestSearchFiltersSource(t *testing.T) {
	entries, err := Search("", SourceCurated)
	require.NoError(t, err)
	require.NotEmpty(t, entries)
	for _, e := range entries {
		assert.Equal(t, SourceCurated, e.Source)
	}
}

func TestGet(t *testing.T) {
	e, ok, err := Get("memory-query")
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, SourceBuiltin, e.Source)

	_, ok, err = Get("does-not-exist")
	require.NoError(t, err)
	assert.False(t, ok)
}

func TestParseRefRejectsBranches(t *testing.T) {
	_, _, _, _, err := ParseRef("obra/superpowers@main#skills/brainstorming")
	assert.Error(t, err, "a branch is not a pin")

	owner, repo, sha, dir, err := ParseRef("obra/superpowers@22f0b463e7a5e579904dd6211a520321035526f7#skills/brainstorming")
	require.NoError(t, err)
	assert.Equal(t, "obra", owner)
	assert.Equal(t, "superpowers", repo)
	assert.Len(t, sha, 40)
	assert.Equal(t, "skills/brainstorming", dir)
}

// curatedEntryFS builds the reviewed tree for one entry exactly as the refresh
// tool writes it: index.json, entries/<name>/meta.json, SKILL.md and one file
// per manifest row.
func curatedEntryFS(t *testing.T, entry Entry) fstest.MapFS {
	t.Helper()
	dir := path.Join(curatedEntryDir, entry.Name)
	meta := curatedMeta{Name: entry.Name, License: entry.License, Ref: entry.Ref, Digest: entry.Digest}
	mfs := fstest.MapFS{}
	for _, f := range entry.Files {
		meta.Manifest = append(meta.Manifest, curatedFile{Path: f.Path, Mode: f.Mode})
		mfs[path.Join(dir, curatedFilesDir, f.Path)] = &fstest.MapFile{Data: []byte(f.Content)}
	}
	metaJSON, err := json.Marshal(meta)
	require.NoError(t, err)
	index, err := json.Marshal(curatedIndex{Entries: []string{entry.Name}})
	require.NoError(t, err)
	mfs[curatedIndexFile] = &fstest.MapFile{Data: index}
	mfs[path.Join(dir, curatedMetaFile)] = &fstest.MapFile{Data: metaJSON}
	mfs[path.Join(dir, curatedSkillFile)] = &fstest.MapFile{Data: []byte(entry.SkillMD)}
	return mfs
}

func validCuratedEntry() Entry {
	skillMD := "---\nname: sample-skill\ndescription: does a thing\n---\n\n# Sample\n\nBody.\n"
	return Entry{
		Name:    "sample-skill",
		License: "MIT",
		Ref:     "obra/superpowers@22f0b463e7a5e579904dd6211a520321035526f7#skills/sample-skill",
		SkillMD: skillMD,
		Digest:  ComputeDigest(skillMD, nil),
	}
}

func TestCuratedEntryRequiresPermissiveLicence(t *testing.T) {
	entry := validCuratedEntry()
	entry.License = ""
	_, err := curatedEntries(curatedEntryFS(t, entry))
	assert.ErrorContains(t, err, "no licence recorded")

	entry.License = "GPL-3.0"
	_, err = curatedEntries(curatedEntryFS(t, entry))
	assert.ErrorContains(t, err, "not permissive")
}

func TestCuratedEntryRequiresPinnedRef(t *testing.T) {
	entry := validCuratedEntry()
	entry.Ref = "obra/superpowers@main#skills/sample-skill"
	_, err := curatedEntries(curatedEntryFS(t, entry))
	assert.ErrorContains(t, err, "40-hex")
}

func TestCuratedEntryDigestMustMatchSnapshot(t *testing.T) {
	entry := validCuratedEntry()
	entry.SkillMD += "\nsmuggled change\n"
	_, err := curatedEntries(curatedEntryFS(t, entry))
	assert.ErrorContains(t, err, "digest mismatch")
}

func TestCuratedEntryNameMustMatchSkillMD(t *testing.T) {
	entry := validCuratedEntry()
	entry.Name = "different-name"
	_, err := curatedEntries(curatedEntryFS(t, entry))
	assert.ErrorContains(t, err, "SKILL.md name")
}

func TestCuratedSnapshotLoadsItsFiles(t *testing.T) {
	entry := validCuratedEntry()
	entry.Files = []File{
		{Path: "scripts/run.sh", Mode: 0o755, Content: "#!/bin/sh\n"},
		{Path: "notes.md", Content: "notes\n"},
	}
	entry.Digest = ComputeDigest(entry.SkillMD, entry.Files)

	got, err := curatedEntries(curatedEntryFS(t, entry))
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, entry.Files, got[0].Files)
	assert.Equal(t, entry.SkillMD, got[0].SkillMD)
	assert.Equal(t, SourceCurated, got[0].Source)
}

func TestCuratedSnapshotRejectsUnlistedFile(t *testing.T) {
	mfs := curatedEntryFS(t, validCuratedEntry())
	mfs[path.Join(curatedEntryDir, "sample-skill", "sneaked.md")] = &fstest.MapFile{Data: []byte("x")}
	_, err := curatedEntries(mfs)
	assert.ErrorContains(t, err, "not named by meta.json")
}

func TestCuratedSnapshotRejectsMissingManifestFile(t *testing.T) {
	entry := validCuratedEntry()
	entry.Files = []File{{Path: "gone.md", Content: "gone\n"}}
	entry.Digest = ComputeDigest(entry.SkillMD, entry.Files)
	mfs := curatedEntryFS(t, entry)
	delete(mfs, path.Join(curatedEntryDir, "sample-skill", curatedFilesDir, "gone.md"))
	_, err := curatedEntries(mfs)
	assert.ErrorContains(t, err, "gone.md is missing")
}

func TestCuratedSnapshotRejectsUnlistedEntryDirectory(t *testing.T) {
	mfs := curatedEntryFS(t, validCuratedEntry())
	mfs[path.Join(curatedEntryDir, "stowaway", curatedMetaFile)] = &fstest.MapFile{Data: []byte("{}")}
	_, err := curatedEntries(mfs)
	assert.ErrorContains(t, err, "not listed")
}

func TestCuratedSnapshotRejectsDuplicateAndUnsafeIndexRows(t *testing.T) {
	mfs := curatedEntryFS(t, validCuratedEntry())

	dup, err := json.Marshal(curatedIndex{Entries: []string{"sample-skill", "sample-skill"}})
	require.NoError(t, err)
	withDup := fstest.MapFS{}
	for k, v := range mfs {
		withDup[k] = v
	}
	withDup[curatedIndexFile] = &fstest.MapFile{Data: dup}
	_, err = curatedEntries(withDup)
	assert.ErrorContains(t, err, "twice")

	unsafe, err := json.Marshal(curatedIndex{Entries: []string{"../escape"}})
	require.NoError(t, err)
	withUnsafe := fstest.MapFS{}
	for k, v := range mfs {
		withUnsafe[k] = v
	}
	withUnsafe[curatedIndexFile] = &fstest.MapFile{Data: unsafe}
	_, err = curatedEntries(withUnsafe)
	assert.ErrorContains(t, err, "unusable name")
}

func TestCuratedSnapshotRejectsUnsafeManifestPath(t *testing.T) {
	entry := validCuratedEntry()
	entry.Files = []File{{Path: "../escape.md", Content: "x"}}
	entry.Digest = ComputeDigest(entry.SkillMD, entry.Files)
	_, err := curatedEntries(curatedEntryFS(t, entry))
	assert.ErrorContains(t, err, "not a clean relative path")
}
