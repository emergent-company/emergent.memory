package skills

import (
	"bytes"
	"fmt"
	"io/fs"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const skillMD = `---
name: pdf-processing
description: Extract text and tables from PDF files.
license: MIT
metadata:
  author: example
---
# PDF Processing

Use scripts/extract.py, then read references/api.md.
`

// testFS builds a MapFS with SKILL.md at the root of "pdf-processing".
func testFS(extra map[string]*fstest.MapFile) fstest.MapFS {
	m := fstest.MapFS{
		"pdf-processing/SKILL.md": &fstest.MapFile{Data: []byte(skillMD), Mode: 0o644},
	}
	for k, v := range extra {
		m[k] = v
	}
	return m
}

func TestWalkSkillDir_Valid(t *testing.T) {
	fsys := testFS(map[string]*fstest.MapFile{
		"pdf-processing/scripts/extract.py":  {Data: []byte("#!/usr/bin/env python3\n"), Mode: 0o755},
		"pdf-processing/references/api.md":   {Data: []byte("# API\n"), Mode: 0o644},
		"pdf-processing/assets/nested/x.txt": {Data: []byte("x"), Mode: 0o600},
	})

	bundle, warnings, err := WalkSkillDir(fsys, "pdf-processing")
	require.NoError(t, err)
	assert.Empty(t, warnings)

	assert.Equal(t, "pdf-processing", bundle.Name())
	assert.Equal(t, "Extract text and tables from PDF files.", bundle.Frontmatter.Description)
	assert.Equal(t, "MIT", bundle.Frontmatter.License)
	assert.Equal(t, "example", bundle.Frontmatter.Metadata["author"])
	assert.Contains(t, bundle.Body, "# PDF Processing")
	assert.NotContains(t, bundle.Body, "description:", "frontmatter must not be part of the body")

	require.Len(t, bundle.Files, 3)
	// Files are sorted by path; SKILL.md is not among them.
	assert.Equal(t, "assets/nested/x.txt", bundle.Files[0].Path)
	assert.Equal(t, "references/api.md", bundle.Files[1].Path)
	assert.Equal(t, "scripts/extract.py", bundle.Files[2].Path)

	byPath := map[string]SkillFile{}
	for _, f := range bundle.Files {
		byPath[f.Path] = f
	}
	assert.Equal(t, FileModeExec, byPath["scripts/extract.py"].Mode)
	assert.Equal(t, FileModeData, byPath["references/api.md"].Mode)
	assert.Equal(t, FileModeData, byPath["assets/nested/x.txt"].Mode, "0600 normalises to 0644")
	assert.Equal(t, len(byPath["references/api.md"].Content), byPath["references/api.md"].Size)
	assert.Equal(t, FileSHA256(byPath["references/api.md"].Content), byPath["references/api.md"].SHA256)
}

func TestWalkSkillDir_RejectsNameDirectoryMismatch(t *testing.T) {
	fsys := fstest.MapFS{
		"other/SKILL.md": &fstest.MapFile{Data: []byte(`---
name: pdf-processing
description: A skill.
---
body
`)},
	}
	_, _, err := WalkSkillDir(fsys, "other")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "does not match directory")
}

func TestWalkSkillDir_RequiresSkillMD(t *testing.T) {
	fsys := fstest.MapFS{
		"pdf-processing/references/api.md": &fstest.MapFile{Data: []byte("x")},
	}
	_, _, err := WalkSkillDir(fsys, "pdf-processing")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "has no SKILL.md")
}

func TestWalkSkillDir_RejectsSymlink(t *testing.T) {
	fsys := testFS(map[string]*fstest.MapFile{
		"pdf-processing/scripts/link": {
			Mode: fs.ModeSymlink | 0o777,
			Data: []byte("/etc/passwd"),
		},
	})
	_, _, err := WalkSkillDir(fsys, "pdf-processing")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "symbolic link")
}

func TestWalkSkillDir_RejectsNonRegularEntry(t *testing.T) {
	fsys := testFS(map[string]*fstest.MapFile{
		"pdf-processing/scripts/fifo": {Mode: fs.ModeNamedPipe | 0o644},
	})
	_, _, err := WalkSkillDir(fsys, "pdf-processing")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not a regular file")
}

func TestWalkSkillDir_AcceptsAllowedToolsStringForm(t *testing.T) {
	fsys := fstest.MapFS{
		"pdf-processing/SKILL.md": &fstest.MapFile{Data: []byte(`---
name: pdf-processing
description: A skill.
allowed-tools: Bash(git:*) Bash(jq:*) Read
---
body
`)},
	}
	bundle, _, err := WalkSkillDir(fsys, "pdf-processing")
	require.NoError(t, err)
	assert.Equal(t, StringList{"Bash(git:*)", "Bash(jq:*)", "Read"}, bundle.Frontmatter.AllowedTools)
}

func TestWalkSkillDir_AcceptsAllowedToolsSequence(t *testing.T) {
	fsys := fstest.MapFS{
		"pdf-processing/SKILL.md": &fstest.MapFile{Data: []byte(`---
name: pdf-processing
description: A skill.
allowed-tools:
  - Read
  - Write
---
body
`)},
	}
	bundle, _, err := WalkSkillDir(fsys, "pdf-processing")
	require.NoError(t, err)
	assert.Equal(t, StringList{"Read", "Write"}, bundle.Frontmatter.AllowedTools)
}

func TestWalkSkillDir_RejectsLongDescription(t *testing.T) {
	long := strings.Repeat("x", MaxDescriptionLength+1)
	fsys := fstest.MapFS{
		"pdf-processing/SKILL.md": &fstest.MapFile{Data: []byte("---\nname: pdf-processing\ndescription: " + long + "\n---\nbody\n")},
	}
	_, _, err := WalkSkillDir(fsys, "pdf-processing")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "the limit is 1024")
}

// The walker bounds the walk, not the deployment's policy: a bundle with more
// files than the default cap but fewer than the ceiling parses, and the
// repository rejects it on write against the configured cap.
func TestWalkSkillDir_RejectsTooManyFiles(t *testing.T) {
	extra := make(map[string]*fstest.MapFile, MaxBundleFilesCeiling+1)
	for i := 0; i <= MaxBundleFilesCeiling; i++ {
		extra[fmt.Sprintf("pdf-processing/references/f%04d.md", i)] = &fstest.MapFile{Data: []byte("x")}
	}
	fsys := testFS(extra)
	_, _, err := WalkSkillDir(fsys, "pdf-processing")
	require.Error(t, err)
	assert.Contains(t, err.Error(), fmt.Sprintf("the limit is %d", MaxBundleFilesCeiling))
}

// A single file larger than the default per-file cap but within the storage
// ceiling is a policy question, so the parser accepts it and the store decides.
func TestWalkSkillDir_PerFileCapIsPolicyNotFormat(t *testing.T) {
	big := bytes.Repeat([]byte("x"), DefaultMaxFileBytes+1)
	fsys := testFS(map[string]*fstest.MapFile{
		"pdf-processing/references/notes.md": {Data: big},
	})
	bundle, _, err := WalkSkillDir(fsys, "pdf-processing")
	require.NoError(t, err)
	require.Len(t, bundle.Files, 1)

	overCeiling := make([]byte, MaxFileBytesCeiling+1)
	fsys = testFS(map[string]*fstest.MapFile{
		"pdf-processing/references/notes.md": {Data: overCeiling},
	})
	_, _, err = WalkSkillDir(fsys, "pdf-processing")
	require.Error(t, err, "a file above the storage ceiling must not reach the database")
	assert.Contains(t, err.Error(), fmt.Sprintf("the per-file limit is %d", MaxFileBytesCeiling))
}

func TestWalkSkillDir_WarnsOnEmptyDirectory(t *testing.T) {
	fsys := testFS(map[string]*fstest.MapFile{
		"pdf-processing/assets": {Mode: fs.ModeDir | 0o755},
	})
	_, warnings, err := WalkSkillDir(fsys, "pdf-processing")
	require.NoError(t, err)
	require.Len(t, warnings, 1)
	assert.Contains(t, warnings[0], "empty directory")
}

func TestBundleHash_StableAndSensitive(t *testing.T) {
	base := []SkillFile{
		{Path: "b.sh", Content: []byte("b"), Mode: FileModeExec},
		{Path: "a.md", Content: []byte("a"), Mode: FileModeData},
	}
	reordered := []SkillFile{base[1], base[0]}
	assert.Equal(t, BundleHash(base), BundleHash(reordered), "hash must not depend on input order")

	changedContent := []SkillFile{
		{Path: "b.sh", Content: []byte("B"), Mode: FileModeExec},
		{Path: "a.md", Content: []byte("a"), Mode: FileModeData},
	}
	assert.NotEqual(t, BundleHash(base), BundleHash(changedContent))

	changedMode := []SkillFile{
		{Path: "b.sh", Content: []byte("b"), Mode: FileModeData},
		{Path: "a.md", Content: []byte("a"), Mode: FileModeData},
	}
	assert.NotEqual(t, BundleHash(base), BundleHash(changedMode))

	added := append(append([]SkillFile{}, base...), SkillFile{Path: "c", Content: []byte("c"), Mode: FileModeData})
	assert.NotEqual(t, BundleHash(base), BundleHash(added))

	assert.Equal(t, BundleHash(nil), BundleHash([]SkillFile{}), "empty bundle hashes consistently")
}
