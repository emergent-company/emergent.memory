package skillbundle

import (
	"fmt"
	"io/fs"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func validSkillMD(name string) string {
	return "---\nname: " + name + "\ndescription: does a thing\n---\n# " + name + "\n\nBody.\n"
}

func TestWalkDir_Valid(t *testing.T) {
	fsys := fstest.MapFS{
		"pdf-processing/SKILL.md":                {Data: []byte(validSkillMD("pdf-processing"))},
		"pdf-processing/scripts/run.sh":          {Data: []byte("#!/bin/sh\n"), Mode: 0o755},
		"pdf-processing/references/api.md":       {Data: []byte("# API\n"), Mode: 0o644},
		"pdf-processing/assets/templates/r.html": {Data: []byte("<p></p>"), Mode: 0o600},
	}

	bundle, warnings, err := WalkDir(fsys, "pdf-processing")
	require.NoError(t, err)
	assert.Empty(t, warnings)
	assert.Equal(t, "pdf-processing", bundle.Name())
	assert.Contains(t, bundle.Body, "Body.")
	require.Len(t, bundle.Files, 3)

	byPath := map[string]File{}
	for _, f := range bundle.Files {
		byPath[f.Path] = f
	}
	assert.Equal(t, FileModeExec, byPath["scripts/run.sh"].Mode)
	assert.Equal(t, FileModeData, byPath["references/api.md"].Mode)
	assert.Equal(t, FileModeData, byPath["assets/templates/r.html"].Mode, "0600 normalises to 0644")
	assert.Equal(t, FileSHA256(byPath["references/api.md"].Content), byPath["references/api.md"].SHA256)
	_, ok := byPath[SkillDirFile]
	assert.False(t, ok, "the body is not a bundle file")
}

func TestWalkDir_RejectsNameDirectoryMismatch(t *testing.T) {
	fsys := fstest.MapFS{
		"other/SKILL.md": {Data: []byte(validSkillMD("pdf-processing"))},
	}
	_, _, err := WalkDir(fsys, "other")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "does not match directory")
	assert.Contains(t, err.Error(), "pdf-processing")
}

func TestWalkDir_RequiresSkillMD(t *testing.T) {
	fsys := fstest.MapFS{"pdf-processing/readme.md": {Data: []byte("x")}}
	_, _, err := WalkDir(fsys, "pdf-processing")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "has no SKILL.md")
}

func TestWalkDir_RejectsSymlink(t *testing.T) {
	fsys := fstest.MapFS{
		"pdf-processing/SKILL.md":       {Data: []byte(validSkillMD("pdf-processing"))},
		"pdf-processing/scripts/run.sh": {Data: []byte("#!/bin/sh\n"), Mode: fs.ModeSymlink | 0o777},
	}
	_, _, err := WalkDir(fsys, "pdf-processing")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "symbolic link")
}

func TestWalkDir_RejectsNonRegularEntry(t *testing.T) {
	fsys := fstest.MapFS{
		"pdf-processing/SKILL.md": {Data: []byte(validSkillMD("pdf-processing"))},
		"pdf-processing/pipe":     {Data: []byte("x"), Mode: fs.ModeNamedPipe | 0o644},
	}
	_, _, err := WalkDir(fsys, "pdf-processing")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not a regular file")
}

func TestWalkDir_AcceptsAllowedToolsBothForms(t *testing.T) {
	stringForm := "---\nname: pdf-processing\ndescription: d\nallowed-tools: Bash(git:*) Bash(jq:*) Read\n---\nbody\n"
	bundle, _, err := WalkDir(fstest.MapFS{"pdf-processing/SKILL.md": {Data: []byte(stringForm)}}, "pdf-processing")
	require.NoError(t, err)
	assert.Equal(t, StringList{"Bash(git:*)", "Bash(jq:*)", "Read"}, bundle.Frontmatter.AllowedTools)

	seqForm := "---\nname: pdf-processing\ndescription: d\nallowed-tools:\n  - Read\n  - Write\n---\nbody\n"
	bundle, _, err = WalkDir(fstest.MapFS{"pdf-processing/SKILL.md": {Data: []byte(seqForm)}}, "pdf-processing")
	require.NoError(t, err)
	assert.Equal(t, StringList{"Read", "Write"}, bundle.Frontmatter.AllowedTools)
}

func TestWalkDir_RejectsLongDescription(t *testing.T) {
	long := strings.Repeat("x", MaxDescriptionLength+1)
	md := "---\nname: pdf-processing\ndescription: " + long + "\n---\nbody\n"
	_, _, err := WalkDir(fstest.MapFS{"pdf-processing/SKILL.md": {Data: []byte(md)}}, "pdf-processing")
	require.Error(t, err)
	assert.Contains(t, err.Error(), fmt.Sprintf("the limit is %d", MaxDescriptionLength))
}

func TestWalkDir_RejectsEmptyBody(t *testing.T) {
	md := "---\nname: pdf-processing\ndescription: d\n---\n\n"
	_, _, err := WalkDir(fstest.MapFS{"pdf-processing/SKILL.md": {Data: []byte(md)}}, "pdf-processing")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no body")
}

func TestWalkDir_RejectsTooManyFiles(t *testing.T) {
	files := map[string]*fstest.MapFile{
		"pdf-processing/SKILL.md": {Data: []byte(validSkillMD("pdf-processing"))},
	}
	for i := 0; i <= MaxBundleFilesCeiling; i++ {
		files[fmt.Sprintf("pdf-processing/f%04d.txt", i)] = &fstest.MapFile{Data: []byte("x")}
	}
	_, _, err := WalkDir(fstest.MapFS(files), "pdf-processing")
	require.Error(t, err)
	assert.Contains(t, err.Error(), fmt.Sprintf("the limit is %d", MaxBundleFilesCeiling))
}

func TestWalkDir_RejectsOverCeilingFile(t *testing.T) {
	over := make([]byte, MaxFileBytesCeiling+1)
	fsys := fstest.MapFS{
		"pdf-processing/SKILL.md": {Data: []byte(validSkillMD("pdf-processing"))},
		"pdf-processing/huge.bin": {Data: over},
	}
	_, _, err := WalkDir(fsys, "pdf-processing")
	require.Error(t, err)
	assert.Contains(t, err.Error(), fmt.Sprintf("the per-file limit is %d", MaxFileBytesCeiling))
}

func TestWalkDir_WarnsOnEmptyDirectory(t *testing.T) {
	fsys := fstest.MapFS{
		"pdf-processing/SKILL.md": {Data: []byte(validSkillMD("pdf-processing"))},
		"pdf-processing/empty":    {Mode: fs.ModeDir | 0o755},
	}
	_, warnings, err := WalkDir(fsys, "pdf-processing")
	require.NoError(t, err)
	require.Len(t, warnings, 1)
	assert.Contains(t, warnings[0], "empty directory")
}

func TestValidateFilePath(t *testing.T) {
	for _, p := range []string{"scripts/run.sh", "references/api.md", "assets/templates/report.html", "a", "scripts/my..name.sh"} {
		assert.NoError(t, ValidateFilePath(p), "path %q should be valid", p)
	}
	invalid := []string{
		"", "/etc/passwd", "../outside.txt", "scripts/../../x", "./x", "scripts/./x",
		"scripts//x", `scripts\run.sh`, ".git/config", "scripts/.git/hooks/pre-commit",
		"x\x00y", "x\ty",
		strings.Repeat("a", MaxPathSegmentLen+1) + "/b",
		strings.Repeat("a/", MaxFilePathLen/2) + "b",
	}
	for _, p := range invalid {
		assert.Error(t, ValidateFilePath(p), "path %q should be rejected", p)
	}
}

func TestNormalizeFileMode(t *testing.T) {
	cases := map[fs.FileMode]int{
		0o644: FileModeData, 0o600: FileModeData, 0o664: FileModeData,
		0o755: FileModeExec, 0o777: FileModeExec, 0o700: FileModeExec,
	}
	for in, want := range cases {
		assert.Equal(t, want, NormalizeFileMode(in), "mode %o", in)
	}
}

func TestValidateFiles_Caps(t *testing.T) {
	ok := []File{{Path: "a.txt", Content: []byte("x"), Mode: FileModeData}}
	assert.NoError(t, ValidateFiles(ok, 0, 0, 0))

	assert.Error(t, ValidateFiles([]File{{Path: "../x", Mode: FileModeData}}, 0, 0, 0))
	assert.Error(t, ValidateFiles([]File{{Path: "SKILL.md", Mode: FileModeData}}, 0, 0, 0), "the body is not a bundle file")
	assert.Error(t, ValidateFiles([]File{{Path: "a", Mode: 0o600}}, 0, 0, 0), "unnormalised mode")
	assert.Error(t, ValidateFiles([]File{
		{Path: "a", Content: make([]byte, 11), Mode: FileModeData},
	}, 10, 0, 0), "per-file cap")
	assert.Error(t, ValidateFiles([]File{
		{Path: "a", Content: make([]byte, 6), Mode: FileModeData},
		{Path: "b", Content: make([]byte, 6), Mode: FileModeData},
	}, 0, 10, 0), "bundle cap")
	assert.Error(t, ValidateFiles([]File{
		{Path: "a", Mode: FileModeData}, {Path: "b", Mode: FileModeData},
	}, 0, 0, 1), "file-count cap")
}

func TestBundleHash_OrderIndependent(t *testing.T) {
	base := []File{
		{Path: "a.sh", Content: []byte("a"), Mode: FileModeExec},
		{Path: "b.txt", Content: []byte("b"), Mode: FileModeData},
	}
	reordered := []File{base[1], base[0]}
	assert.Equal(t, BundleHash(base), BundleHash(reordered))
	assert.NotEqual(t, BundleHash(base), BundleHash([]File{base[0], {Path: "b.txt", Content: []byte("b"), Mode: FileModeExec}}))
	assert.Equal(t, BundleHash(nil), BundleHash([]File{}))
}

func TestParseSkillMarkdown_RejectsMissingFrontmatter(t *testing.T) {
	_, err := ParseSkillMarkdown([]byte("# no frontmatter\n"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "missing YAML frontmatter")
}

func TestRenderSkillMarkdown_RoundTripsBodyAndFields(t *testing.T) {
	fm := Frontmatter{
		Name:          "pdf-processing",
		Description:   "Does PDF things",
		License:       "Apache-2.0",
		Compatibility: "Requires python 3.11",
		AllowedTools:  StringList{"Bash(git:*)", "Bash(my tool:*)", "Read"},
		Version:       "2.0",
	}
	body := "# Body\n\nline one\n\tindented\n"

	out, err := RenderSkillMarkdown(fm, body)
	require.NoError(t, err)

	// allowed-tools is emitted as a sequence, which is lossless for an entry
	// containing a space; the space-separated string form is not.
	assert.Contains(t, string(out), "allowed-tools:\n    - Bash(git:*)")
	assert.NotContains(t, string(out), "allowed-tools: Bash")

	parsed, err := ParseSkillMarkdown(out)
	require.NoError(t, err)
	assert.Equal(t, body, parsed.Body)
	assert.Equal(t, fm, parsed.Frontmatter)
}

func TestRenderSkillMarkdown_PreservesLeadingNewlineInBody(t *testing.T) {
	fm := Frontmatter{Name: "x", Description: "d"}
	for _, body := range []string{"plain", "\nleading newline", "\ttab first"} {
		out, err := RenderSkillMarkdown(fm, body)
		require.NoError(t, err)
		parsed, err := ParseSkillMarkdown(out)
		require.NoError(t, err)
		assert.Equal(t, body, parsed.Body, "body %q", body)
	}
}

func TestRenderSkillMarkdown_OmitsEmptyOptionalFields(t *testing.T) {
	out, err := RenderSkillMarkdown(Frontmatter{Name: "x", Description: "d"}, "body")
	require.NoError(t, err)
	assert.NotContains(t, string(out), "license")
	assert.NotContains(t, string(out), "allowed-tools")
	assert.NotContains(t, string(out), "compatibility")
	assert.NotContains(t, string(out), "version")
}
