// Package skillbundle is the single implementation of the agentskills.io skill
// bundle rules: SKILL.md frontmatter, contained relative file paths, the two
// stored file modes, the per-file / per-bundle / file-count caps, and the
// directory walk that applies them.
//
// It is a separate Go module for one reason: two modules need the same rules and
// neither may import the other. The server
// (github.com/emergent-company/emergent.memory) enforces them at ingestion and
// wraps a failure as an apperror validation error in domain/skills; the CLI
// (…/apps/cli) runs them locally for `memory skills validate` and
// `memory skills import`, where it cannot import domain/skills — that package
// pulls the whole server module and its graph. The CLI's go.mod replaces
// …/pkg/sdk the same way. A second copy of these rules in the CLI is the failure
// mode this package exists to prevent.
//
// The package deliberately depends on nothing but the standard library and
// yaml.v3, and returns plain errors: mapping them onto a transport's error type
// is the consumer's job.
package skillbundle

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
)

// SkillDirFile is the file every skill directory must contain. Its content is
// the skill body (kb.skills.content), never a bundle file.
const SkillDirFile = "SKILL.md"

// agentskillsNamePattern is the agentskills.io name rule: lowercase
// alphanumeric segments joined by single hyphens. The store's broader
// NamePattern also admits dots, for learned "{agentSlug}." skills; a skill
// imported from a directory must be installable by a conformant client, so the
// directory rule is the strict one.
const agentskillsNamePattern = `^[a-z0-9]+(-[a-z0-9]+)*$`

var strictNameRegex = regexp.MustCompile(agentskillsNamePattern)

// Bundle caps. A skill bundle is a SKILL.md body plus small supporting files
// (scripts, references, assets); these bounds keep one import from exhausting a
// workspace or a database backup, and are configurable per server.
//
// The defaults are deployment policy: an operator may tighten or loosen them.
// The ceilings are what the storage and the parser can represent at all — the
// per-file ceiling is the kb.skill_files CHECK, and the bundle bounds keep a
// single import from reading an unbounded stream into memory. A configured cap
// is clamped to its ceiling rather than accepted and then failing at the
// database, and the directory walker enforces the ceilings while the repository
// enforces the policy, so one policy value cannot be silently unusable on one
// of the two write paths.
const (
	DefaultMaxBundleBytes = 5 << 20 // 5 MiB total across a bundle
	DefaultMaxBundleFiles = 200     // files per bundle
	DefaultMaxFileBytes   = 1 << 20 // 1 MiB per file

	MaxFileBytesCeiling   = 16 << 20 // 16 MiB per file; matches kb.skill_files_size_check
	MaxBundleBytesCeiling = 64 << 20 // 64 MiB total; bounds one directory read
	MaxBundleFilesCeiling = 1000     // files per bundle; bounds one directory walk

	// MaxDescriptionLength is the agentskills.io description limit.
	MaxDescriptionLength = 1024
	// MaxNameLength is the agentskills.io name limit.
	MaxNameLength = 64

	// MaxFilePathLen is the byte bound on one whole relative path, and
	// MaxPathSegmentLen the byte bound on one of its segments.
	MaxFilePathLen    = 1024
	MaxPathSegmentLen = 255
)

// Bundle file modes. Ingestion normalises every source mode to one of these two
// values: setuid/setgid, a sticky bit and a group-writable executable have no
// meaning inside a sandbox.
const (
	FileModeData = 0o644 // 420
	FileModeExec = 0o755 // 493
)

// Frontmatter is the subset of SKILL.md YAML frontmatter the walker reads and
// an importer carries. Unknown keys are ignored: the format is additive and a
// bundle must not fail because a newer field exists.
//
// Version is not part of the agentskills.io format; it is the legacy top-level
// field Memory skills use, preserved so a directory round-trips through an
// export without dropping it.
type Frontmatter struct {
	Name          string         `yaml:"name"                    json:"name"`
	Description   string         `yaml:"description"             json:"description"`
	License       string         `yaml:"license,omitempty"       json:"license,omitempty"`
	Compatibility string         `yaml:"compatibility,omitempty" json:"compatibility,omitempty"`
	AllowedTools  StringList     `yaml:"allowed-tools,omitempty" json:"allowed-tools,omitempty"`
	Version       string         `yaml:"version,omitempty"       json:"version,omitempty"`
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

// MarshalYAML emits the sequence form. It is lossless for a tool name that
// contains a space, which the space-separated string form cannot be; an importer
// accepts either, so an export writes the unambiguous one.
func (l StringList) MarshalYAML() (any, error) {
	if len(l) == 0 {
		return nil, nil
	}
	return []string(l), nil
}

// File is one bundle file: its path relative to the skill directory, its bytes
// and its stored mode (FileModeData or FileModeExec).
type File struct {
	Path    string
	Content []byte
	Mode    int
	SHA256  string
}

// Bundle is one parsed skill directory: its frontmatter, body and sibling
// files. SKILL.md itself is not in Files.
type Bundle struct {
	Frontmatter Frontmatter
	Body        string
	Files       []File
}

// Name returns the frontmatter name.
func (b *Bundle) Name() string { return b.Frontmatter.Name }

// ParseSkillMarkdown splits a SKILL.md file into frontmatter and body and
// validates the required agentskills.io fields.
func ParseSkillMarkdown(data []byte) (*Bundle, error) {
	const delim = "---"
	// Only the leading side is trimmed: a body's trailing whitespace is part of
	// the body, and an export that re-imports must not lose it.
	trimmed := strings.TrimLeft(strings.TrimPrefix(string(data), "\ufeff"), " \t\r\n")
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

	var fm Frontmatter
	if err := yaml.Unmarshal([]byte(front), &fm); err != nil {
		return nil, fmt.Errorf("invalid frontmatter: %w", err)
	}
	if err := ValidateFrontmatter(fm); err != nil {
		return nil, err
	}
	return &Bundle{Frontmatter: fm, Body: body}, nil
}

// ValidateFrontmatter enforces the agentskills.io required fields: a name
// matching the strict slug rule and a non-empty description of at most 1024
// characters. The returned errors carry the values so an importer can report
// which skill failed and why.
func ValidateFrontmatter(fm Frontmatter) error {
	if fm.Name == "" {
		return errors.New("skill frontmatter is missing name")
	}
	if len(fm.Name) > MaxNameLength {
		return fmt.Errorf("skill name %q is %d characters; the limit is %d",
			fm.Name, len(fm.Name), MaxNameLength)
	}
	if !strictNameRegex.MatchString(fm.Name) {
		return fmt.Errorf("skill name %q must be lowercase alphanumeric segments joined by single hyphens (e.g. pdf-processing)", fm.Name)
	}
	return ValidateDescription(fm.Description)
}

// ValidateDescription checks the agentskills.io description bound (1024
// characters) in addition to non-emptiness. Character count is measured in
// runes, which is what the format's 1024-character limit means.
func ValidateDescription(desc string) error {
	if strings.TrimSpace(desc) == "" {
		return errors.New("description is required")
	}
	if n := len([]rune(desc)); n > MaxDescriptionLength {
		return fmt.Errorf("description is %d characters; the limit is %d", n, MaxDescriptionLength)
	}
	return nil
}

// NormalizeFileMode maps a source file mode to the only two values the store
// represents: 0755 when any execute bit is set, 0644 otherwise. Ingestion
// normalises rather than rejects because a real tarball commonly carries 0600
// or 0664, and that bit has no meaning inside the sandbox.
func NormalizeFileMode(m fs.FileMode) int {
	if m&0o111 != 0 {
		return FileModeExec
	}
	return FileModeData
}

// ValidateFileMode rejects a mode that is not one of the two stored values.
// Callers normalise first; this guards the store against a direct write.
func ValidateFileMode(mode int) error {
	if mode != FileModeData && mode != FileModeExec {
		return errors.New("file mode must be 0644 (420) or 0755 (493)")
	}
	return nil
}

// ValidateFilePath checks that p is a contained relative POSIX path: no leading
// slash or backslash, no "." or ".." segment, no control character, no empty
// segment, no .git directory, and bounded segment and total length. It returns
// an error naming the offending path so an importer can report which file was
// rejected.
func ValidateFilePath(p string) error {
	if p == "" {
		return errors.New("file path is required")
	}
	if len(p) > MaxFilePathLen {
		return fmt.Errorf("file path %q exceeds %d bytes", p, MaxFilePathLen)
	}
	if strings.HasPrefix(p, "/") {
		return fmt.Errorf("file path %q must be relative", p)
	}
	if strings.ContainsRune(p, '\\') {
		return fmt.Errorf("file path %q must use forward slashes", p)
	}
	for _, r := range p {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("file path %q contains a control character", p)
		}
	}
	// modelref:allow — this splits a skill-relative file path into segments to
	// reject traversal; it is not a routed model name, so modelref.Parse does
	// not apply here.
	segments := strings.Split(p, "/")
	for _, seg := range segments {
		switch seg {
		case "":
			return fmt.Errorf("file path %q contains an empty segment", p)
		case ".":
			return fmt.Errorf("file path %q contains a . segment", p)
		case "..":
			return fmt.Errorf("file path %q escapes the skill directory", p)
		case ".git":
			return fmt.Errorf("file path %q is inside .git", p)
		}
		if len(seg) > MaxPathSegmentLen {
			return fmt.Errorf("file path %q has a segment longer than %d bytes", p, MaxPathSegmentLen)
		}
	}
	return nil
}

// ValidateFiles applies the bundle rules to a complete file set: every path is
// contained, no path is the skill body, every mode is normalised, and the
// per-file, total-size and file-count caps hold. It is all-or-nothing — an
// importer must never store a partial bundle.
func ValidateFiles(files []File, maxFileBytes, maxBundleBytes, maxBundleFiles int) error {
	maxFileBytes = NormalizeMaxFileBytes(maxFileBytes)
	maxBundleBytes = NormalizeMaxBundleBytes(maxBundleBytes)
	maxBundleFiles = NormalizeMaxBundleFiles(maxBundleFiles)

	if len(files) > maxBundleFiles {
		return fmt.Errorf("skill bundle has %d files; the limit is %d", len(files), maxBundleFiles)
	}
	seen := make(map[string]struct{}, len(files))
	total := 0
	for _, f := range files {
		if err := ValidateFilePath(f.Path); err != nil {
			return err
		}
		if strings.EqualFold(f.Path, SkillDirFile) {
			return fmt.Errorf("file path %q is the skill body; store it as the skill content instead", f.Path)
		}
		if _, dup := seen[f.Path]; dup {
			return fmt.Errorf("duplicate file path %q", f.Path)
		}
		seen[f.Path] = struct{}{}
		if err := ValidateFileMode(f.Mode); err != nil {
			return err
		}
		size := len(f.Content)
		if size > maxFileBytes {
			return fmt.Errorf("file %q is %d bytes; the per-file limit is %d", f.Path, size, maxFileBytes)
		}
		total += size
		if total > maxBundleBytes {
			return fmt.Errorf("skill bundle exceeds the %d-byte limit", maxBundleBytes)
		}
	}
	return nil
}

// NormalizeMaxFileBytes returns max when positive and within the storage
// ceiling, the default when unset, and the ceiling when max is larger than the
// database can store.
func NormalizeMaxFileBytes(max int) int {
	if max <= 0 {
		return DefaultMaxFileBytes
	}
	if max > MaxFileBytesCeiling {
		return MaxFileBytesCeiling
	}
	return max
}

// NormalizeMaxBundleBytes returns max when positive and within the parser
// ceiling, the default when unset.
func NormalizeMaxBundleBytes(max int) int {
	if max <= 0 {
		return DefaultMaxBundleBytes
	}
	if max > MaxBundleBytesCeiling {
		return MaxBundleBytesCeiling
	}
	return max
}

// NormalizeMaxBundleFiles returns max when positive and within the parser
// ceiling, the default when unset.
func NormalizeMaxBundleFiles(max int) int {
	if max <= 0 {
		return DefaultMaxBundleFiles
	}
	if max > MaxBundleFilesCeiling {
		return MaxBundleFilesCeiling
	}
	return max
}

// WalkDir parses a skill directory from fsys and returns its body and sibling
// files. dir is the directory itself (the skill name is its base name).
//
// It requires SKILL.md, requires the frontmatter name to equal the directory's
// base name, rejects symbolic links and non-regular entries, normalises each
// file mode to 0644/0755, and applies the storage ceilings (not the deployment's
// configurable caps: the repository enforces those on every write, so tightening
// a cap still rejects the import there and loosening one is not blocked by a
// parser that cannot see the config). Warnings name entries that were skipped
// for a reason that does not invalidate the skill (currently only nested empty
// directories); errors reject the whole import.
func WalkDir(fsys fs.FS, dir string) (*Bundle, []string, error) {
	base := path.Base(dir)
	if base == "." || base == "/" || base == "" {
		return nil, nil, errors.New("skill directory is required")
	}

	data, err := fs.ReadFile(fsys, path.Join(dir, SkillDirFile))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil, fmt.Errorf("skill directory %q has no %s", base, SkillDirFile)
		}
		return nil, nil, fmt.Errorf("failed to read %s in %q", SkillDirFile, base)
	}
	bundle, err := ParseSkillMarkdown(data)
	if err != nil {
		return nil, nil, fmt.Errorf("invalid skill %q: %w", base, err)
	}
	if bundle.Frontmatter.Name != base {
		return nil, nil, fmt.Errorf("skill name %q does not match directory %q", bundle.Frontmatter.Name, base)
	}
	if strings.TrimSpace(bundle.Body) == "" {
		return nil, nil, fmt.Errorf("skill %q has no body after its frontmatter", base)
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
			return fmt.Errorf("skill %q: %q is a symbolic link", base, rel)
		}
		if d.IsDir() {
			allDirs[rel] = struct{}{}
			return nil
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("skill %q: %q is not a regular file", base, rel)
		}
		if rel == SkillDirFile {
			return nil // the body, stored as the skill content
		}
		info, infoErr := d.Info()
		if infoErr != nil {
			return fmt.Errorf("skill %q: cannot stat %q", base, rel)
		}
		content, readErr := fs.ReadFile(fsys, p)
		if readErr != nil {
			return fmt.Errorf("skill %q: cannot read %q", base, rel)
		}
		bundle.Files = append(bundle.Files, File{
			Path:    rel,
			Content: content,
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
	if err := ValidateFiles(bundle.Files, MaxFileBytesCeiling, MaxBundleBytesCeiling, MaxBundleFilesCeiling); err != nil {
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
		return "", fmt.Errorf("path %q escapes %q", p, root)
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
func BundleHash(files []File) string {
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

// RenderSkillMarkdown assembles a SKILL.md file from frontmatter and body. The
// body is written after a single separator newline, which ParseSkillMarkdown
// strips back off, so Parse(Render(fm, body)) returns body byte for byte — an
// export that goes through these two functions does not drift, including when
// the body's own last byte is a newline and when it is not.
func RenderSkillMarkdown(fm Frontmatter, body string) ([]byte, error) {
	front, err := yaml.Marshal(fm)
	if err != nil {
		return nil, fmt.Errorf("render frontmatter: %w", err)
	}
	var b strings.Builder
	b.WriteString("---\n")
	b.Write(front)
	b.WriteString("---\n")
	b.WriteString(body)
	return []byte(b.String()), nil
}
