package skillbundle

import (
	"io/fs"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// messages returns the rendered issue lines matching a severity, so a test can
// assert on what the CLI prints rather than on issue struct internals.
func messages(issues []Issue, sev Severity) []string {
	var out []string
	for _, i := range issues {
		if i.Severity == sev {
			out = append(out, i.Message)
		}
	}
	return out
}

func TestCheckDir_ValidBundleReportsOnlyTheExecutable(t *testing.T) {
	fsys := fstest.MapFS{
		"pdf-processing/SKILL.md":          {Data: []byte(validSkillMD("pdf-processing"))},
		"pdf-processing/scripts/run.sh":    {Data: []byte("#!/bin/sh\n"), Mode: 0o755},
		"pdf-processing/references/api.md": {Data: []byte("# API\n"), Mode: 0o644},
	}
	issues := CheckDir(fsys, "pdf-processing")
	require.False(t, HasErrors(issues), "a valid bundle has no errors: %v", issues)
	require.Len(t, issues, 1)
	assert.Equal(t, SeverityInfo, issues[0].Severity)
	assert.Equal(t, "scripts/run.sh", issues[0].Path)
	assert.Contains(t, issues[0].Message, "0755")
}

func TestCheckDir_NameMismatch(t *testing.T) {
	fsys := fstest.MapFS{
		"PDF-Processing/SKILL.md": {Data: []byte(validSkillMD("PDF Processing"))},
	}
	issues := CheckDir(fsys, "PDF-Processing")
	require.True(t, HasErrors(issues))
	all := strings.Join(messages(issues, SeverityError), "\n")
	assert.Contains(t, all, `invalid skill "PDF-Processing"`)
	assert.Contains(t, all, "PDF Processing")
}

func TestCheckDir_ConformantNameInWrongDirectory(t *testing.T) {
	fsys := fstest.MapFS{
		"other/SKILL.md": {Data: []byte(validSkillMD("pdf-processing"))},
	}
	issues := CheckDir(fsys, "other")
	require.True(t, HasErrors(issues))
	all := strings.Join(messages(issues, SeverityError), "\n")
	assert.Contains(t, all, "does not match the directory name")
	assert.Contains(t, all, `"pdf-processing"`)
	assert.Contains(t, all, `"other"`)
}

func TestCheckDir_BadPath(t *testing.T) {
	fsys := fstest.MapFS{
		"pdf-processing/SKILL.md":    {Data: []byte(validSkillMD("pdf-processing"))},
		"pdf-processing/.git/config": {Data: []byte("[core]\n")},
	}
	issues := CheckDir(fsys, "pdf-processing")
	require.True(t, HasErrors(issues))
	require.Len(t, messages(issues, SeverityError), 1)
	assert.Equal(t, ".git/config", issues[0].Path)
	assert.Contains(t, issues[0].Message, "inside .git")
}

func TestCheckDir_OverCapFile(t *testing.T) {
	fsys := fstest.MapFS{
		"pdf-processing/SKILL.md": {Data: []byte(validSkillMD("pdf-processing"))},
		"pdf-processing/huge.bin": {Data: make([]byte, DefaultMaxFileBytes+1)},
	}
	issues := CheckDir(fsys, "pdf-processing")
	require.True(t, HasErrors(issues))
	assert.Contains(t, strings.Join(messages(issues, SeverityError), "\n"), "default per-file limit")
}

func TestCheckDir_ReportsEveryProblemNotJustTheFirst(t *testing.T) {
	fsys := fstest.MapFS{
		"pdf-processing/SKILL.md": {Data: []byte("---\nname: other\ndescription: d\n---\nbody\n")},
		"pdf-processing/a/.git/x": {Data: []byte("x")},
		"pdf-processing/huge.bin": {Data: make([]byte, DefaultMaxFileBytes+1)},
		"pdf-processing/pipe":     {Data: []byte("x"), Mode: fs.ModeNamedPipe | 0o644},
	}
	issues := CheckDir(fsys, "pdf-processing")
	errs := messages(issues, SeverityError)
	all := strings.Join(errs, "\n")
	assert.Contains(t, all, "does not match the directory name")
	assert.Contains(t, all, "inside .git")
	assert.Contains(t, all, "default per-file limit")
	assert.Contains(t, all, "not a regular file")
	assert.GreaterOrEqual(t, len(errs), 4, "every error is reported, not only the first: %v", errs)
}

func TestCheckDir_MissingSkillMD(t *testing.T) {
	issues := CheckDir(fstest.MapFS{"pdf-processing/a.txt": {Data: []byte("x")}}, "pdf-processing")
	require.True(t, HasErrors(issues))
	assert.Contains(t, strings.Join(messages(issues, SeverityError), "\n"), "missing SKILL.md")
}

func TestCheckDir_EmptyDirectoryIsAWarning(t *testing.T) {
	fsys := fstest.MapFS{
		"pdf-processing/SKILL.md": {Data: []byte(validSkillMD("pdf-processing"))},
		"pdf-processing/empty":    {Mode: fs.ModeDir | 0o755},
	}
	issues := CheckDir(fsys, "pdf-processing")
	assert.False(t, HasErrors(issues))
	require.Len(t, messages(issues, SeverityWarning), 1)
	assert.Contains(t, issues[0].Message, "empty directory")
}
