package skills

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/emergent-company/emergent.memory/pkg/apperror"
)

// SkillDirFile is the file every skill directory must contain. Its content is
// the skill body (kb.skills.content), never a bundle file.
const SkillDirFile = "SKILL.md"

// agentskillsNamePattern is the agentskills.io name rule: lowercase
// alphanumeric segments joined by single hyphens. It is deliberately stricter
// than NamePattern, which also admits dots for learned "{agentSlug}." skills —
// a skill imported from a directory must be installable by a conformant client.
const agentskillsNamePattern = `^[a-z0-9]+(-[a-z0-9]+)*$`

// BundleFrontmatter is the subset of SKILL.md YAML frontmatter the walker reads
// and the importer carries. Unknown keys are ignored: the format is additive and
// a bundle must not fail because a newer field exists.
type BundleFrontmatter struct {
	Name          string         `yaml:"name"                    json:"name"`
	Description   string         `yaml:"description"             json:"description"`
	License       string         `yaml:"license,omitempty"       json:"license,omitempty"`
	Compatibility string         `yaml:"compatibility,omitempty" json:"compatibility,omitempty"`
	AllowedTools  StringList     `yaml:"allowed-tools,omitempty" json:"allowed-tools,omitempty"`
	Metadata      map[string]any `yaml:"metadata,omitempty"      json:"metadata,omitempty"`
}

// StringList decodes a YAML value that may be either a sequence or the
// space-separated string form the agentskills.io format uses for
// `allowed-tools:` ("Bash(git:*) Bash(jq:*) Read"). Decoding a string into
// []string fails, which is how a conformant upstream skill was silently skipped.
type StringList []string

// UnmarshalYAML implements yaml.Unmarshaler for both forms.
func (l *StringList) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind == yaml.ScalarNode {
		*l = strings.Fields(value.Value)
		return nil
	}
	var out []string
	if err := value.Decode(&out); err != nil {
		return err
	}
	*l = out
	return nil
}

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
	const delim = "---"
	trimmed := strings.TrimSpace(string(data))
	if !strings.HasPrefix(trimmed, delim) {
		return nil, errors.New("missing YAML frontmatter")
	}
	rest := strings.TrimPrefix(trimmed, delim)
	rest = strings.TrimPrefix(strings.TrimPrefix(rest, "\r"), "\n")
	closeIdx := strings.Index(rest, "\n"+delim)
	if closeIdx < 0 {
		return nil, errors.New("unterminated YAML frontmatter")
	}
	front := rest[:closeIdx]
	body := strings.TrimPrefix(rest[closeIdx+1+len(delim):], "\r")
	body = strings.TrimPrefix(body, "\n")

	var fm BundleFrontmatter
	if err := yaml.Unmarshal([]byte(front), &fm); err != nil {
		return nil, fmt.Errorf("invalid frontmatter: %w", err)
	}
	if err := ValidateBundleFrontmatter(fm); err != nil {
		return nil, err
	}
	return &Bundle{Frontmatter: fm, Body: body}, nil
}

// ValidateBundleFrontmatter enforces the agentskills.io required fields: a name
// matching the strict slug rule (at most 64 characters) and a non-empty
// description of at most 1024 characters. The returned errors carry the values
// so an importer can report which skill failed and why.
func ValidateBundleFrontmatter(fm BundleFrontmatter) error {
	if fm.Name == "" {
		return apperror.NewValidationf("skill frontmatter is missing name")
	}
	if len(fm.Name) > maxNameLength {
		return apperror.NewValidationf(
			"skill name %q is %d characters; the limit is %d", fm.Name, len(fm.Name), maxNameLength)
	}
	if !nameRegex.MatchString(fm.Name) || !strictNameRegex.MatchString(fm.Name) {
		return apperror.NewValidationf(
			"skill name %q must be lowercase alphanumeric segments joined by single hyphens (e.g. pdf-processing)", fm.Name)
	}
	return ValidateDescription(fm.Description)
}

// strictNameRegex enforces the agentskills.io name rule (no dots, no doubled
// hyphens beyond what nameRegex already rejects).
var strictNameRegex = regexp.MustCompile(agentskillsNamePattern)

// WalkSkillDir parses a skill directory from fsys and returns its body and
// sibling files. dir is the directory itself (the skill name is its base name).
//
// It requires SKILL.md, requires the frontmatter name to equal the directory's
// base name, rejects symbolic links and non-regular entries, normalises each
// file mode to 0644/0755, and applies the storage ceilings (not the deployment's
// configurable caps: the repository enforces those on every write, so tightening
// a cap still rejects the import there and loosening one is not blocked by a
// parser that cannot see the config). Warnings name entries that were skipped
// for a reason that does not invalidate the skill (currently only nested empty
// directories); errors reject the whole import.
func WalkSkillDir(fsys fs.FS, dir string) (*Bundle, []string, error) {
	base := path.Base(dir)
	if base == "." || base == "/" || base == "" {
		return nil, nil, apperror.NewValidationf("skill directory is required")
	}

	data, err := fs.ReadFile(fsys, path.Join(dir, SkillDirFile))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil, apperror.NewValidationf(
				"skill directory %q has no %s", base, SkillDirFile)
		}
		return nil, nil, apperror.NewValidationf("failed to read %s in %q", SkillDirFile, base)
	}
	bundle, err := ParseSkillMarkdown(data)
	if err != nil {
		return nil, nil, apperror.NewValidationf("invalid skill %q: %v", base, err)
	}
	if bundle.Frontmatter.Name != base {
		return nil, nil, apperror.NewValidationf(
			"skill name %q does not match directory %q", bundle.Frontmatter.Name, base)
	}

	var warnings []string
	allDirs := make(map[string]struct{})
	dirsWithFiles := make(map[string]struct{})
	err = fs.WalkDir(fsys, dir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, relErr := relPathWithin(dir, p)
		if relErr != nil {
			return relErr
		}
		if rel == "" {
			return nil // the skill directory itself
		}
		if d.Type()&fs.ModeSymlink != 0 {
			return apperror.NewValidationf("skill %q: %q is a symbolic link", base, rel)
		}
		if d.IsDir() {
			allDirs[rel] = struct{}{}
			return nil
		}
		if !d.Type().IsRegular() {
			return apperror.NewValidationf("skill %q: %q is not a regular file", base, rel)
		}
		if rel == SkillDirFile {
			return nil // the body, stored as the skill content
		}
		info, infoErr := d.Info()
		if infoErr != nil {
			return apperror.NewValidationf("skill %q: cannot stat %q", base, rel)
		}
		content, readErr := fs.ReadFile(fsys, p)
		if readErr != nil {
			return apperror.NewValidationf("skill %q: cannot read %q", base, rel)
		}
		bundle.Files = append(bundle.Files, SkillFile{
			Path:    rel,
			Content: content,
			Size:    len(content),
			Mode:    NormalizeFileMode(info.Mode()),
			SHA256:  FileSHA256(content),
		})
		for anc := path.Dir(rel); anc != "." && anc != "/"; anc = path.Dir(anc) {
			dirsWithFiles[anc] = struct{}{}
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}

	// An empty directory has no representation in the store, so an export cannot
	// reproduce it. That is a fidelity loss the importer should see, not a
	// reason to reject a bundle.
	for d := range allDirs {
		if _, ok := dirsWithFiles[d]; !ok {
			warnings = append(warnings, fmt.Sprintf("skill %q: empty directory %q is not stored", base, d))
		}
	}
	sort.Strings(warnings)

	sort.Slice(bundle.Files, func(i, j int) bool { return bundle.Files[i].Path < bundle.Files[j].Path })
	if err := ValidateBundleFiles(bundle.Files, MaxFileBytesCeiling, MaxBundleBytesCeiling, MaxBundleFilesCeiling); err != nil {
		return nil, nil, err
	}
	return bundle, warnings, nil
}

// relPathWithin returns p relative to root as a forward-slash path, rejecting
// anything that escapes root.
func relPathWithin(root, p string) (string, error) {
	rel := strings.TrimPrefix(p, root)
	rel = strings.TrimPrefix(rel, "/")
	if rel == "" {
		return "", nil
	}
	if strings.HasPrefix(rel, "..") {
		return "", apperror.NewValidationf("path %q escapes %q", p, root)
	}
	return rel, nil
}

// FileSHA256 returns the lowercase hex SHA-256 of content.
func FileSHA256(content []byte) string {
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:])
}

// BundleHash returns a stable hash over a file set: sha256 of the sorted
// (path, mode, sha256) triples. It is the idempotency anchor for re-import — two
// identical bundles produce the same value, and a file added, removed or changed
// produces a different one.
func BundleHash(files []SkillFile) string {
	triples := make([]string, 0, len(files))
	for _, f := range files {
		sha := f.SHA256
		if sha == "" {
			sha = FileSHA256(f.Content)
		}
		triples = append(triples, f.Path+"\x00"+strconv.Itoa(f.Mode)+"\x00"+sha)
	}
	sort.Strings(triples)
	h := sha256.New()
	for _, t := range triples {
		h.Write([]byte(t))
		h.Write([]byte("\n"))
	}
	return hex.EncodeToString(h.Sum(nil))
}
