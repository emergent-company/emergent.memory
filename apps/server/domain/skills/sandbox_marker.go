package skills

import (
	"context"

	"github.com/google/uuid"
)

// SandboxUnavailableNote is the one sentence a skill's catalog entry — and the
// skill tool's result — carries when this run cannot run that skill's scripts.
// It is a single constant so the system instruction, the tool description and
// the tool result cannot say different things about the same skill.
const SandboxUnavailableNote = "Scripts are unavailable in this run: it has no workspace."

// fileModesExecutable reports whether any stored file is executable. The store
// constrains kb.skill_files.mode to 0644/0755, so the execute bit is the whole
// answer; an unreadable or empty set is not executable.
func fileModesExecutable(files []SkillFileMeta) bool {
	for _, f := range files {
		if f.Mode&0o111 != 0 {
			return true
		}
	}
	return false
}

// SkillsNeedingSandbox returns the names, among selected, whose stored bundle
// contains an executable file — the skills whose scripts cannot run in a run
// that has no workspace. It answers from ONE FilesBySkillIDs read for the whole
// run, so every caller that shares the result agrees about every skill.
//
// The answer is read from kb.skill_files.mode at read time, never from a
// stored flag (design D7): a skill imported before provenance existed carries
// no metadata and is still marked correctly, and the answer cannot go stale.
// A repo without the bundle capability, or a failed read, yields nil: nothing
// is marked, exactly as such a repo serves bodies today.
func SkillsNeedingSandbox(ctx context.Context, repo SkillRepo, selected []*Skill) map[string]bool {
	files, ok := repo.(skillFileRepo)
	if !ok || len(selected) == 0 {
		return nil
	}

	ids := make([]uuid.UUID, 0, len(selected))
	for _, s := range selected {
		if s != nil {
			ids = append(ids, s.ID)
		}
	}
	if len(ids) == 0 {
		return nil
	}

	byID, err := files.FilesBySkillIDs(ctx, ids)
	if err != nil {
		return nil
	}

	out := make(map[string]bool, len(selected))
	for _, s := range selected {
		if s != nil && fileModesExecutable(byID[s.ID]) {
			out[s.Name] = true
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
