package skills

import (
	"io/fs"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestValidateFilePath(t *testing.T) {
	valid := []string{
		"scripts/run.sh",
		"references/api.md",
		"assets/templates/report.html",
		"a",
		"a/b/c/d.txt",
		"scripts/my..name.sh",
	}
	for _, p := range valid {
		assert.NoError(t, ValidateFilePath(p), "path %q should be valid", p)
	}

	invalid := []string{
		"",
		"/etc/passwd",
		"../outside.txt",
		"scripts/../../x",
		"scripts/../x",
		"./x",
		"scripts/./x",
		"scripts//x",
		"scripts\\run.sh",
		".git/config",
		"scripts/.git/hooks/pre-commit",
		"a/./b",
		"x\x00y",
		"x\ty",
		strings.Repeat("a", maxPathSegmentLen+1) + "/b",
		strings.Repeat("a/", maxFilePathLen/2) + "b",
	}
	for _, p := range invalid {
		requireValidationErr(t, ValidateFilePath(p))
	}
}

func TestValidateFileMode(t *testing.T) {
	assert.NoError(t, ValidateFileMode(FileModeData))
	assert.NoError(t, ValidateFileMode(FileModeExec))
	requireValidationErr(t, ValidateFileMode(0o600))
	requireValidationErr(t, ValidateFileMode(0o777))
	requireValidationErr(t, ValidateFileMode(0o4755))
}

func TestNormalizeFileMode(t *testing.T) {
	cases := map[fs.FileMode]int{
		0o644:                  FileModeData,
		0o600:                  FileModeData,
		0o664:                  FileModeData,
		0o755:                  FileModeExec,
		0o700:                  FileModeExec,
		0o777:                  FileModeExec,
		0o755 | fs.ModeDir:     FileModeExec,
		0o644 | fs.ModeSymlink: FileModeData,
	}
	for in, want := range cases {
		assert.Equal(t, want, NormalizeFileMode(in), "mode %o", in)
	}
}

func TestValidateBundleFiles(t *testing.T) {
	ok := []SkillFile{
		{Path: "scripts/run.sh", Content: []byte("x"), Mode: FileModeExec},
		{Path: "references/api.md", Content: []byte("y"), Mode: FileModeData},
	}
	assert.NoError(t, ValidateBundleFiles(ok, 0, 0, 0))

	t.Run("rejects a traversal path", func(t *testing.T) {
		requireValidationErr(t, ValidateBundleFiles([]SkillFile{
			{Path: "../x", Content: []byte("x"), Mode: FileModeData},
		}, 0, 0, 0))
	})

	t.Run("rejects a duplicate path", func(t *testing.T) {
		requireValidationErr(t, ValidateBundleFiles([]SkillFile{
			{Path: "a.md", Content: []byte("x"), Mode: FileModeData},
			{Path: "a.md", Content: []byte("y"), Mode: FileModeData},
		}, 0, 0, 0))
	})

	t.Run("rejects the skill body as a file", func(t *testing.T) {
		requireValidationErr(t, ValidateBundleFiles([]SkillFile{
			{Path: "SKILL.md", Content: []byte("x"), Mode: FileModeData},
		}, 0, 0, 0))
	})

	t.Run("rejects an un-normalised mode", func(t *testing.T) {
		requireValidationErr(t, ValidateBundleFiles([]SkillFile{
			{Path: "a.sh", Content: []byte("x"), Mode: 0o777},
		}, 0, 0, 0))
	})

	t.Run("rejects a file over the per-file cap", func(t *testing.T) {
		err := ValidateBundleFiles([]SkillFile{
			{Path: "big.bin", Content: make([]byte, DefaultMaxFileBytes+1), Mode: FileModeData},
		}, 0, 0, 0)
		requireValidationErr(t, err)
		assert.Contains(t, err.Error(), "per-file limit")
	})

	t.Run("rejects a bundle over the total cap", func(t *testing.T) {
		err := ValidateBundleFiles([]SkillFile{
			{Path: "a.bin", Content: make([]byte, 600<<10), Mode: FileModeData},
			{Path: "b.bin", Content: make([]byte, 600<<10), Mode: FileModeData},
		}, 0, 1<<20, 0)
		requireValidationErr(t, err)
		assert.Contains(t, err.Error(), "1048576-byte limit")
	})

	t.Run("honours a custom per-file cap", func(t *testing.T) {
		// The scenario the delta spec names: a server capped at 512 KiB rejects
		// a 700 KiB file that the default 1 MiB cap would admit.
		err := ValidateBundleFiles([]SkillFile{
			{Path: "mid.bin", Content: make([]byte, 700<<10), Mode: FileModeData},
		}, 512<<10, 0, 0)
		requireValidationErr(t, err)
		assert.Contains(t, err.Error(), "per-file limit is 524288")
	})

	t.Run("honours a custom count cap", func(t *testing.T) {
		err := ValidateBundleFiles([]SkillFile{
			{Path: "a", Content: make([]byte, 2), Mode: FileModeData},
			{Path: "b", Content: make([]byte, 2), Mode: FileModeData},
		}, 0, 0, 1)
		requireValidationErr(t, err)
		assert.Contains(t, err.Error(), "the limit is 1")
	})

	t.Run("empty bundle accepted", func(t *testing.T) {
		assert.NoError(t, ValidateBundleFiles(nil, 0, 0, 0))
	})
}

func TestValidateDescription(t *testing.T) {
	assert.NoError(t, ValidateDescription("ok"))
	assert.NoError(t, ValidateDescription(strings.Repeat("é", MaxDescriptionLength)), "limit is characters, not bytes")
	requireValidationErr(t, ValidateDescription(""))
	requireValidationErr(t, ValidateDescription("   "))
	requireValidationErr(t, ValidateDescription(strings.Repeat("x", MaxDescriptionLength+1)))
}
