package skills

import (
	"errors"
	"io/fs"

	"github.com/emergent-company/emergent.memory/apps/server/pkg/skillbundle"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
)

// The bundle rules — SKILL.md frontmatter, contained relative paths, the two
// stored modes, the caps and the directory walk — live in
// apps/server/pkg/skillbundle, a module the CLI also imports for
// `memory skills validate` and `memory skills import`. This file is the server's
// adaptation of them: it converts the shared File to the stored SkillFile row
// and classifies every rule failure as an apperror validation error, which is
// what the API returns for a rejected import. Do not add a rule here; a rule
// that is not in the shared package is a rule the CLI's local validation does
// not know about.

// SkillDirFile is the file every skill directory must contain. Its content is
// the skill body (kb.skills.content), never a bundle file.
const SkillDirFile = skillbundle.SkillDirFile

// BundleFrontmatter is the subset of SKILL.md YAML frontmatter the walker reads
// and the importer carries. Unknown keys are ignored: the format is additive and
// a bundle must not fail because a newer field exists.
type BundleFrontmatter = skillbundle.Frontmatter

// StringList decodes a YAML value that may be either a sequence or the
// space-separated string form the agentskills.io format uses for
// `allowed-tools:`.
type StringList = skillbundle.StringList

// Bundle is one parsed skill directory: its frontmatter, body and sibling
// files. SKILL.md itself is not in Files.
type Bundle struct {
	Frontmatter BundleFrontmatter
	Body        string
	Files       []SkillFile
}

// Name returns the frontmatter name.
func (b *Bundle) Name() string { return b.Frontmatter.Name }

// ParseSkillMarkdown splits a SKILL.md file into frontmatter and body and
// validates the required agentskills.io fields.
func ParseSkillMarkdown(data []byte) (*Bundle, error) {
	b, err := skillbundle.ParseSkillMarkdown(data)
	if err != nil {
		return nil, validationError(err)
	}
	return &Bundle{Frontmatter: b.Frontmatter, Body: b.Body}, nil
}

// ValidateBundleFrontmatter enforces the agentskills.io required fields.
func ValidateBundleFrontmatter(fm BundleFrontmatter) error {
	return validationError(skillbundle.ValidateFrontmatter(fm))
}

// WalkSkillDir parses a skill directory from fsys and returns its body and
// sibling files. dir is the directory itself (the skill name is its base name).
// Warnings name entries that were skipped for a reason that does not invalidate
// the skill; errors reject the whole import as a validation error.
func WalkSkillDir(fsys fs.FS, dir string) (*Bundle, []string, error) {
	b, warnings, err := skillbundle.WalkDir(fsys, dir)
	if err != nil {
		return nil, nil, validationError(err)
	}
	return &Bundle{
		Frontmatter: b.Frontmatter,
		Body:        b.Body,
		Files:       fromSharedFiles(b.Files),
	}, warnings, nil
}

// FileSHA256 returns the lowercase hex SHA-256 of content.
func FileSHA256(content []byte) string { return skillbundle.FileSHA256(content) }

// BundleHash returns a stable hash over a file set: sha256 of the sorted
// (path, mode, sha256) triples.
func BundleHash(files []SkillFile) string { return skillbundle.BundleHash(toSharedFiles(files)) }

// toSharedFiles narrows the stored rows to the rule engine's view: path, bytes
// and mode are all it decides on.
func toSharedFiles(files []SkillFile) []skillbundle.File {
	out := make([]skillbundle.File, 0, len(files))
	for _, f := range files {
		out = append(out, skillbundle.File{Path: f.Path, Content: f.Content, Mode: f.Mode, SHA256: f.SHA256})
	}
	return out
}

// fromSharedFiles widens the rule engine's files to the stored row shape.
func fromSharedFiles(files []skillbundle.File) []SkillFile {
	out := make([]SkillFile, 0, len(files))
	for _, f := range files {
		out = append(out, SkillFile{
			Path:    f.Path,
			Content: f.Content,
			Size:    len(f.Content),
			Mode:    f.Mode,
			SHA256:  f.SHA256,
		})
	}
	return out
}

// validationError classifies a bundle-rule failure as the validation error the
// API returns. The shared package returns plain errors because its other
// consumer is a CLI, which has no apperror; every rule it can fail on is a
// validation failure here.
func validationError(err error) error {
	if err == nil {
		return nil
	}
	if _, ok := errors.AsType[*apperror.Error](err); ok {
		return err
	}
	return apperror.NewValidationf("%v", err)
}
