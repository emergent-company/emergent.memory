package skills

import (
	"context"
	"fmt"
	"strings"

	"github.com/google/uuid"
)

// SkillsRootSuffix is the directory under $HOME where a run's skills are
// materialised. It is deliberately outside /workspace: that is the repository
// checkout, where a skill tree would show in git status, could be swept into a
// commit by workspace_git, and would collide with a repo that has its own
// skills/ directory.
const SkillsRootSuffix = "/.memory/skills"

// FallbackSkillsRoot is used when the workspace reports no $HOME (or a
// relative one). $HOME is the only root writable on every provider — the E2B
// provider runs as a non-root user — so this is a last resort, not a default.
const FallbackSkillsRoot = "/tmp/memory-skills"

// shellQuote wraps s in single quotes for a POSIX shell, escaping embedded
// single quotes. Skill names are validated (NamePattern), but a bundle path is
// attacker-influenced and the chmod batch interpolates it, so it is quoted
// rather than trusted.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// WorkspaceWriter is the narrow slice of a sandbox provider that skill
// materialisation needs. Declaring it here (and adapting sandbox.Provider to it
// in domain/agents) is what keeps domain/skills and domain/sandbox independent.
type WorkspaceWriter interface {
	// Exec runs a shell command inside the workspace, returning its stdout and
	// exit status. err is a transport failure; a non-zero exit is reported in
	// exitCode with a nil err.
	Exec(ctx context.Context, command string) (stdout string, exitCode int, err error)
	// WriteFile writes content to an absolute path inside the workspace,
	// creating parent directories.
	WriteFile(ctx context.Context, path string, content []byte) error
}

// BundleReader reads a skill's stored files with their bytes. *Repository
// implements it; a fake without it can still materialise nothing.
type BundleReader interface {
	ListFilesWithContent(ctx context.Context, skillID uuid.UUID) ([]SkillFile, error)
}

// SkillLayout records where a run's skills were materialised. It is the value
// the catalog and the skill tool read so both name the same directory the
// workspace actually holds; a nil layout means nothing was materialised and no
// entry may claim a path.
type SkillLayout struct {
	// Root is the directory holding one subdirectory per materialised skill,
	// e.g. $HOME/.memory/skills.
	Root string `json:"root"`
	// Skills are the materialised skills, in the order they were written.
	Skills []MaterializedSkill `json:"skills"`
}

// MaterializedSkill is one skill's materialised directory.
type MaterializedSkill struct {
	Name  string             `json:"name"`
	Path  string             `json:"path"` // absolute directory inside the workspace
	Files []MaterializedFile `json:"files"`
}

// MaterializedFile is one written file, described relative to its skill
// directory.
type MaterializedFile struct {
	Path string `json:"path"`
	Size int    `json:"size"`
	Mode int    `json:"mode"`
}

// PathFor returns the directory a skill was materialised at, or "" when this
// run did not materialise it.
func (l *SkillLayout) PathFor(name string) string {
	if l == nil {
		return ""
	}
	for _, s := range l.Skills {
		if s.Name == name {
			return s.Path
		}
	}
	return ""
}

// FilesFor returns the files materialised for a skill, or nil.
func (l *SkillLayout) FilesFor(name string) []MaterializedFile {
	if l == nil {
		return nil
	}
	for _, s := range l.Skills {
		if s.Name == name {
			return s.Files
		}
	}
	return nil
}

// FilePaths returns the relative paths materialised for a skill, in write
// order.
func (l *SkillLayout) FilePaths(name string) []string {
	files := l.FilesFor(name)
	if len(files) == 0 {
		return nil
	}
	out := make([]string, len(files))
	for i, f := range files {
		out[i] = f.Path
	}
	return out
}

// FileList renders a skill's materialised paths for a prompt or tool
// description, capped at max so a 200-file bundle cannot dominate the text.
// An empty string means the skill was not materialised in this run.
func (l *SkillLayout) FileList(name string, max int) string {
	paths := l.FilePaths(name)
	if len(paths) == 0 {
		return ""
	}
	if max > 0 && len(paths) > max {
		return strings.Join(paths[:max], ", ") + fmt.Sprintf(", … (%d more)", len(paths)-max)
	}
	return strings.Join(paths, ", ")
}

// Materialize writes every file of each selected skill into the workspace at
// $HOME/.memory/skills/<skill-name>/, preserving the stored relative path and
// mode. It returns nil (and no error) when there is nothing to write: a skill
// with no files creates no directory.
//
// Each skill's own directory is deleted before it is rewritten, so a file
// dropped from a newer version of the bundle cannot survive. The containing
// directory is never cleared: a warm-pool, persistent or borrowed workspace may
// hold skills another run materialised, and those are not this run's to remove.
//
// Any error aborts the whole layout: the caller advertises no path and falls
// back to the store-backed read path rather than naming a directory that is
// missing or half-written.
func Materialize(ctx context.Context, w WorkspaceWriter, reader BundleReader, selected []*Skill) (*SkillLayout, error) {
	if w == nil || reader == nil || len(selected) == 0 {
		return nil, nil
	}

	root, err := resolveSkillsRoot(ctx, w)
	if err != nil {
		return nil, err
	}

	layout := &SkillLayout{Root: root}
	for _, s := range selected {
		if s == nil {
			continue
		}
		ms, err := materializeOne(ctx, w, reader, root, s)
		if err != nil {
			return nil, err
		}
		if ms != nil {
			layout.Skills = append(layout.Skills, *ms)
		}
	}
	if len(layout.Skills) == 0 {
		return nil, nil
	}
	return layout, nil
}

// resolveSkillsRoot asks the workspace for $HOME once per run. Resolution is one
// Exec per run, not per skill, because every provider pays a round trip for it.
func resolveSkillsRoot(ctx context.Context, w WorkspaceWriter) (string, error) {
	home, _, err := w.Exec(ctx, `printf %s "$HOME"`)
	if err != nil {
		return "", fmt.Errorf("skills: resolve $HOME: %w", err)
	}
	home = strings.TrimSpace(home)
	if !strings.HasPrefix(home, "/") {
		return FallbackSkillsRoot, nil
	}
	return home + SkillsRootSuffix, nil
}

// materializeOne writes one skill's files. It returns nil (no error) for a skill
// with no files.
func materializeOne(ctx context.Context, w WorkspaceWriter, reader BundleReader, root string, s *Skill) (*MaterializedSkill, error) {
	files, err := reader.ListFilesWithContent(ctx, s.ID)
	if err != nil {
		return nil, fmt.Errorf("skills: read bundle %q: %w", s.Name, err)
	}
	if len(files) == 0 {
		return nil, nil
	}

	dir := root + "/" + s.Name
	if err := removeDir(ctx, w, dir); err != nil {
		return nil, fmt.Errorf("skills: clear %q: %w", dir, err)
	}

	out := &MaterializedSkill{Name: s.Name, Path: dir, Files: make([]MaterializedFile, 0, len(files))}
	executables := make([]string, 0, len(files))
	for _, f := range files {
		// The store validates on write; validating again here keeps a bad row
		// (or a future ingestion path that skips the check) from reaching the
		// workspace filesystem.
		if err := ValidateFilePath(f.Path); err != nil {
			_, _, _ = w.Exec(ctx, "rm -rf -- "+shellQuote(dir))
			return nil, fmt.Errorf("skills: bundle %q: %w", s.Name, err)
		}
		full := dir + "/" + f.Path
		if err := w.WriteFile(ctx, full, f.Content); err != nil {
			// Do not leave a half-written skill advertised as present.
			_, _, _ = w.Exec(ctx, "rm -rf -- "+shellQuote(dir))
			return nil, fmt.Errorf("skills: write %q of %q: %w", f.Path, s.Name, err)
		}
		if f.Executable() {
			executables = append(executables, full)
		}
		out.Files = append(out.Files, MaterializedFile{Path: f.Path, Size: len(f.Content), Mode: f.Mode})
	}

	// One chmod for every executable in the skill, rather than one per file: the
	// provider file API cannot set a mode, and the batch is one round trip.
	if len(executables) > 0 {
		quoted := make([]string, len(executables))
		for i, p := range executables {
			quoted[i] = shellQuote(p)
		}
		if _, code, err := w.Exec(ctx, "chmod 0755 -- "+strings.Join(quoted, " ")); err != nil || code != 0 {
			_, _, _ = w.Exec(ctx, "rm -rf -- "+shellQuote(dir))
			if err != nil {
				return nil, fmt.Errorf("skills: chmod executables of %q: %w", s.Name, err)
			}
			return nil, fmt.Errorf("skills: chmod executables of %q: exit status %d", s.Name, code)
		}
	}

	return out, nil
}

// removeDir deletes one directory and everything under it.
func removeDir(ctx context.Context, w WorkspaceWriter, dir string) error {
	if _, code, err := w.Exec(ctx, "rm -rf -- "+shellQuote(dir)); err != nil {
		return err
	} else if code != 0 {
		return fmt.Errorf("rm -rf exited %d", code)
	}
	return nil
}
