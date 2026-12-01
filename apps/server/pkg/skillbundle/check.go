package skillbundle

import (
	"fmt"
	"io/fs"
	"path"
	"sort"
	"strings"
)

// Severity is how a CheckDir issue affects an import.
type Severity string

const (
	// SeverityError rejects the import: the store would refuse the bundle, or
	// the server would refuse the create that follows it.
	SeverityError Severity = "error"
	// SeverityWarning is a fidelity loss the import survives (an empty directory
	// has no stored representation).
	SeverityWarning Severity = "warning"
	// SeverityInfo is a fact about how a file will be stored, not a problem.
	SeverityInfo Severity = "info"
)

// Issue is one finding about a skill directory.
type Issue struct {
	// Path is the entry the finding is about, relative to the skill directory.
	// It is "SKILL.md" for a frontmatter problem and "" for the directory itself.
	Path     string
	Severity Severity
	Message  string
}

// String renders the issue as one diagnostic line.
func (i Issue) String() string {
	switch {
	case i.Path == "":
		return fmt.Sprintf("%s: %s", i.Severity, i.Message)
	default:
		return fmt.Sprintf("%s: %s: %s", i.Severity, i.Path, i.Message)
	}
}

// CheckDir applies the bundle rules to a directory and reports every problem it
// finds, instead of stopping at the first one the way WalkDir does. It is what
// `memory skills validate` runs, and it contacts nothing: the same rules the
// server enforces at ingestion, decided from the files on disk.
//
// The traversal here is local to this function; every rule it applies —
// frontmatter parsing and validation, the name/directory rule, path containment,
// mode normalisation and the caps — is the one WalkDir applies, from this
// package. That is the point: there is no second copy of the rules to drift.
//
// The caps checked here are the DEFAULT deployment caps, not the storage
// ceilings, because this runs where the server's configuration is unknown: a
// file over 1 MiB, a bundle over 5 MiB or a 201st file is reported as an error
// even though a server configured with raised caps would accept it. A server
// configured lower rejects at ingestion, which the message names.
func CheckDir(fsys fs.FS, dir string) []Issue {
	base := path.Base(dir)
	if base == "." || base == "/" || base == "" {
		return []Issue{{Severity: SeverityError, Message: "skill directory is required"}}
	}

	var issues []Issue
	add := func(rel string, sev Severity, format string, args ...any) {
		issues = append(issues, Issue{Path: rel, Severity: sev, Message: fmt.Sprintf(format, args...)})
	}

	data, err := fs.ReadFile(fsys, path.Join(dir, SkillDirFile))
	switch {
	case err != nil:
		add(SkillDirFile, SeverityError, "missing %s: the skill body and its frontmatter live here", SkillDirFile)
	default:
		bundle, parseErr := ParseSkillMarkdown(data)
		if parseErr != nil {
			// Name the directory as well as the value, like WalkDir does: a
			// frontmatter error is otherwise indistinguishable between two
			// skills checked in one run.
			add(SkillDirFile, SeverityError, "invalid skill %q: %v", base, parseErr)
		} else {
			if bundle.Frontmatter.Name != base {
				add(SkillDirFile, SeverityError,
					"frontmatter name %q does not match the directory name %q", bundle.Frontmatter.Name, base)
			}
			if strings.TrimSpace(bundle.Body) == "" {
				add(SkillDirFile, SeverityError, "no body after the frontmatter; the skills API rejects empty content")
			}
		}
	}

	allDirs := make(map[string]struct{})
	dirsWithFiles := make(map[string]struct{})
	fileCount := 0
	totalBytes := int64(0)
	overBundleCap := false

	walkErr := fs.WalkDir(fsys, dir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			add("", SeverityError, "%v", walkErr)
			return nil
		}
		rel, relErr := relPathWithin(dir, p)
		if relErr != nil {
			add("", SeverityError, "%v", relErr)
			return nil
		}
		if rel == "" {
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 {
			add(rel, SeverityError, "symbolic links are not stored; copy the target into the bundle")
			return nil
		}
		if d.IsDir() {
			allDirs[rel] = struct{}{}
			return nil
		}
		if !d.Type().IsRegular() {
			add(rel, SeverityError, "not a regular file; only regular files are stored")
			return nil
		}
		if rel == SkillDirFile {
			return nil
		}
		if err := ValidateFilePath(rel); err != nil {
			add(rel, SeverityError, "%v", err)
			return nil
		}
		info, infoErr := d.Info()
		if infoErr != nil {
			add(rel, SeverityError, "cannot stat: %v", infoErr)
			return nil
		}
		fileCount++
		totalBytes += info.Size()
		if info.Size() > DefaultMaxFileBytes {
			add(rel, SeverityError, "file is %d bytes; the default per-file limit is %d", info.Size(), DefaultMaxFileBytes)
		}
		if !overBundleCap && totalBytes > DefaultMaxBundleBytes {
			add(rel, SeverityError, "bundle exceeds the default %d-byte limit at this file", DefaultMaxBundleBytes)
			overBundleCap = true
		}
		for anc := path.Dir(rel); anc != "." && anc != "/"; anc = path.Dir(anc) {
			dirsWithFiles[anc] = struct{}{}
		}
		if NormalizeFileMode(info.Mode()) == FileModeExec {
			add(rel, SeverityInfo, "executable: stored with mode 0755")
		}
		return nil
	})
	if walkErr != nil {
		add("", SeverityError, "%v", walkErr)
	}
	if fileCount > DefaultMaxBundleFiles {
		add("", SeverityError, "bundle has %d files; the default limit is %d", fileCount, DefaultMaxBundleFiles)
	}
	for d := range allDirs {
		if _, ok := dirsWithFiles[d]; !ok {
			add(d, SeverityWarning, "empty directory is not stored; an export cannot reproduce it")
		}
	}

	sortIssues(issues)
	return issues
}

// HasErrors reports whether any issue would reject an import.
func HasErrors(issues []Issue) bool {
	for _, i := range issues {
		if i.Severity == SeverityError {
			return true
		}
	}
	return false
}

func sortIssues(issues []Issue) {
	rank := map[Severity]int{SeverityError: 0, SeverityWarning: 1, SeverityInfo: 2}
	sort.SliceStable(issues, func(i, j int) bool {
		if rank[issues[i].Severity] != rank[issues[j].Severity] {
			return rank[issues[i].Severity] < rank[issues[j].Severity]
		}
		if issues[i].Path != issues[j].Path {
			return issues[i].Path < issues[j].Path
		}
		return issues[i].Message < issues[j].Message
	})
}
