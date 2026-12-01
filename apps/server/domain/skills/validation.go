package skills

import (
	"io/fs"
	"regexp"

	"github.com/emergent-company/emergent.memory/apps/server/pkg/skillbundle"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
)

// nameRegex matches the NamePattern slug rule.
var nameRegex = regexp.MustCompile(NamePattern)

// DefaultMaxContentSize is the default maximum skill content size in bytes (1 MiB).
// Used when no explicit cap is configured.
const DefaultMaxContentSize = 1 << 20

// maxNameLength is the maximum allowed skill name length in characters.
const maxNameLength = skillbundle.MaxNameLength

// Bundle caps and file modes come from the shared rule engine (see bundle.go);
// these aliases keep the domain's public names — and the server's configured
// caps, which clamp to the same ceilings — pointing at one set of values.
const (
	DefaultMaxBundleBytes = skillbundle.DefaultMaxBundleBytes
	DefaultMaxBundleFiles = skillbundle.DefaultMaxBundleFiles
	DefaultMaxFileBytes   = skillbundle.DefaultMaxFileBytes

	MaxFileBytesCeiling   = skillbundle.MaxFileBytesCeiling
	MaxBundleBytesCeiling = skillbundle.MaxBundleBytesCeiling
	MaxBundleFilesCeiling = skillbundle.MaxBundleFilesCeiling

	MaxDescriptionLength = skillbundle.MaxDescriptionLength

	// maxFilePathLen and maxPathSegmentLen are the shared path bounds; the
	// unexported aliases keep this package's tests reading the same values.
	maxFilePathLen    = skillbundle.MaxFilePathLen
	maxPathSegmentLen = skillbundle.MaxPathSegmentLen
)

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

// NormalizeFileMode maps a source file mode to the only two values the store
// represents: 0755 when any execute bit is set, 0644 otherwise.
func NormalizeFileMode(m fs.FileMode) int { return skillbundle.NormalizeFileMode(m) }

// ValidateFileMode rejects a mode that is not one of the two stored values.
func ValidateFileMode(mode int) error { return validationError(skillbundle.ValidateFileMode(mode)) }

// ValidateFilePath checks that p is a contained relative POSIX path.
func ValidateFilePath(p string) error { return validationError(skillbundle.ValidateFilePath(p)) }

// ValidateBundleFiles applies the bundle rules to a complete file set: every
// path is contained, no path is the skill body, every mode is normalised, and
// the per-file, total-size and file-count caps hold. It is all-or-nothing — an
// importer must never store a partial bundle.
func ValidateBundleFiles(files []SkillFile, maxFileBytes, maxBundleBytes, maxBundleFiles int) error {
	return validationError(skillbundle.ValidateFiles(toSharedFiles(files), maxFileBytes, maxBundleBytes, maxBundleFiles))
}

// NormalizeMaxFileBytes returns max when positive and within the storage
// ceiling, the default when unset, and the ceiling when max is larger than the
// database can store.
func normalizeMaxFileBytes(max int) int { return skillbundle.NormalizeMaxFileBytes(max) }

// normalizeMaxBundleBytes returns max when positive and within the parser
// ceiling, the default when unset.
func normalizeMaxBundleBytes(max int) int { return skillbundle.NormalizeMaxBundleBytes(max) }

// normalizeMaxBundleFiles returns max when positive and within the parser
// ceiling, the default when unset.
func normalizeMaxBundleFiles(max int) int { return skillbundle.NormalizeMaxBundleFiles(max) }

// ValidateDescription checks the agentskills.io description bound (1024
// characters) in addition to non-emptiness. Character count is measured in
// runes, which is what the format's 1024-character limit means.
func ValidateDescription(desc string) error {
	return validationError(skillbundle.ValidateDescription(desc))
}
