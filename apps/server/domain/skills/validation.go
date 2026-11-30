package skills

import (
	"io/fs"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/emergent-company/emergent.memory/pkg/apperror"
)

// nameRegex matches the NamePattern slug rule.
var nameRegex = regexp.MustCompile(NamePattern)

// DefaultMaxContentSize is the default maximum skill content size in bytes (1 MiB).
// Used when no explicit cap is configured.
const DefaultMaxContentSize = 1 << 20

// maxNameLength is the maximum allowed skill name length in characters.
const maxNameLength = 64

// normalizeMaxContentSize returns max when positive, falling back to DefaultMaxContentSize.
func normalizeMaxContentSize(max int) int {
	if max <= 0 {
		return DefaultMaxContentSize
	}
	return max
}

// ValidateSkillName checks that the name matches the slug pattern and length constraints.
func ValidateSkillName(name string) error {
	if name == "" {
		return apperror.ErrValidation.WithMessage("name is required")
	}
	if len(name) > maxNameLength {
		return apperror.ErrValidation.WithMessage("name must be 64 characters or fewer")
	}
	if !nameRegex.MatchString(name) {
		return apperror.ErrValidation.WithMessage("name must be a lowercase alphanumeric slug (e.g. my-skill)")
	}
	return nil
}

// ValidateContentSize rejects content larger than the configured maximum
// (default DefaultMaxContentSize when max <= 0).
func ValidateContentSize(content string, maxContentSize int) error {
	if len(content) > normalizeMaxContentSize(maxContentSize) {
		return apperror.ErrValidation.WithMessage("content exceeds the maximum allowed size")
	}
	return nil
}

// ValidateCreateSkill validates a skill create request (name pattern/length,
// non-empty description and content, content size cap).
func ValidateCreateSkill(dto CreateSkillDTO, maxContentSize int) error {
	if err := ValidateSkillName(dto.Name); err != nil {
		return err
	}
	if err := ValidateDescription(dto.Description); err != nil {
		return err
	}
	if dto.Content == "" {
		return apperror.ErrValidation.WithMessage("content is required")
	}
	return ValidateContentSize(dto.Content, maxContentSize)
}

// ValidateUpdateSkill validates a partial skill update request. Only the fields
// that are present (non-nil) are validated; the name cannot be changed via PATCH.
func ValidateUpdateSkill(dto UpdateSkillDTO, maxContentSize int) error {
	if dto.Description != nil {
		if err := ValidateDescription(*dto.Description); err != nil {
			return err
		}
	}
	if dto.Content != nil {
		if *dto.Content == "" {
			return apperror.ErrValidation.WithMessage("content is required")
		}
		if err := ValidateContentSize(*dto.Content, maxContentSize); err != nil {
			return err
		}
	}
	return nil
}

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

	MaxDescriptionLength = 1024 // agentskills.io description limit
	maxFilePathLen       = 1024 // bytes, whole relative path
	maxPathSegmentLen    = 255  // bytes, one path segment
)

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
		return apperror.NewValidationf("file mode must be 0644 (420) or 0755 (493)")
	}
	return nil
}

// ValidateFilePath checks that path is a contained relative POSIX path: no
// leading slash or backslash, no "." or ".." segment, no control character, no
// empty segment, no .git directory, and bounded segment and total length. It
// returns an error naming the offending path so an importer can report which
// file was rejected.
func ValidateFilePath(p string) error {
	if p == "" {
		return apperror.NewValidationf("file path is required")
	}
	if len(p) > maxFilePathLen {
		return apperror.NewValidationf("file path %q exceeds %d bytes", p, maxFilePathLen)
	}
	if strings.HasPrefix(p, "/") {
		return apperror.NewValidationf("file path %q must be relative", p)
	}
	if strings.ContainsRune(p, '\\') {
		return apperror.NewValidationf("file path %q must use forward slashes", p)
	}
	for _, r := range p {
		if r < 0x20 || r == 0x7f {
			return apperror.NewValidationf("file path %q contains a control character", p)
		}
	}
	// modelref:allow — this splits a skill-relative file path into segments to
	// reject traversal; it is not a routed model name, so modelref.Parse does
	// not apply here.
	segments := strings.Split(p, "/")
	for _, seg := range segments {
		switch seg {
		case "":
			return apperror.NewValidationf("file path %q contains an empty segment", p)
		case ".":
			return apperror.NewValidationf("file path %q contains a . segment", p)
		case "..":
			return apperror.NewValidationf("file path %q escapes the skill directory", p)
		case ".git":
			return apperror.NewValidationf("file path %q is inside .git", p)
		}
		if len(seg) > maxPathSegmentLen {
			return apperror.NewValidationf("file path %q has a segment longer than %d bytes", p, maxPathSegmentLen)
		}
	}
	return nil
}

// ValidateBundleFiles applies the bundle rules to a complete file set: every
// path is contained, no path is the skill body, every mode is normalised, and
// the per-file, total-size and file-count caps hold. It is all-or-nothing — an
// importer must never store a partial bundle.
func ValidateBundleFiles(files []SkillFile, maxFileBytes, maxBundleBytes, maxBundleFiles int) error {
	maxFileBytes = normalizeMaxFileBytes(maxFileBytes)
	maxBundleBytes = normalizeMaxBundleBytes(maxBundleBytes)
	maxBundleFiles = normalizeMaxBundleFiles(maxBundleFiles)

	if len(files) > maxBundleFiles {
		return apperror.NewValidationf(
			"skill bundle has %d files; the limit is %d", len(files), maxBundleFiles)
	}
	seen := make(map[string]struct{}, len(files))
	total := 0
	for _, f := range files {
		if err := ValidateFilePath(f.Path); err != nil {
			return err
		}
		if strings.EqualFold(f.Path, "SKILL.md") {
			return apperror.NewValidationf(
				"file path %q is the skill body; store it as the skill content instead", f.Path)
		}
		if _, dup := seen[f.Path]; dup {
			return apperror.NewValidationf("duplicate file path %q", f.Path)
		}
		seen[f.Path] = struct{}{}
		if err := ValidateFileMode(f.Mode); err != nil {
			return err
		}
		size := len(f.Content)
		if size > maxFileBytes {
			return apperror.NewValidationf(
				"file %q is %d bytes; the per-file limit is %d", f.Path, size, maxFileBytes)
		}
		total += size
		if total > maxBundleBytes {
			return apperror.NewValidationf(
				"skill bundle exceeds the %d-byte limit", maxBundleBytes)
		}
	}
	return nil
}

// normalizeMaxFileBytes returns max when positive and within the storage
// ceiling, the default when unset, and the ceiling when max is larger than the
// database can store.
func normalizeMaxFileBytes(max int) int {
	if max <= 0 {
		return DefaultMaxFileBytes
	}
	if max > MaxFileBytesCeiling {
		return MaxFileBytesCeiling
	}
	return max
}

// normalizeMaxBundleBytes returns max when positive and within the parser
// ceiling, the default when unset.
func normalizeMaxBundleBytes(max int) int {
	if max <= 0 {
		return DefaultMaxBundleBytes
	}
	if max > MaxBundleBytesCeiling {
		return MaxBundleBytesCeiling
	}
	return max
}

// normalizeMaxBundleFiles returns max when positive and within the parser
// ceiling, the default when unset.
func normalizeMaxBundleFiles(max int) int {
	if max <= 0 {
		return DefaultMaxBundleFiles
	}
	if max > MaxBundleFilesCeiling {
		return MaxBundleFilesCeiling
	}
	return max
}

// ValidateDescription checks the agentskills.io description bound (1024
// characters) in addition to non-emptiness. Character count is measured in
// runes, which is what the format's 1024-character limit means.
func ValidateDescription(desc string) error {
	if strings.TrimSpace(desc) == "" {
		return apperror.NewValidationf("description is required")
	}
	if utf8.RuneCountInString(desc) > MaxDescriptionLength {
		return apperror.NewValidationf(
			"description is %d characters; the limit is %d", utf8.RuneCountInString(desc), MaxDescriptionLength)
	}
	return nil
}
