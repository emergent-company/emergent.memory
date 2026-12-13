package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestInstallMemorySkills_Global_InstallsIntoHomeAgentsSkills verifies that
// `--global` installs into ~/.agents/skills when it already exists on disk.
// ~/.agents/skills is the canonical global store used by `npx skills add -g`
// and by OpenCode (issue #2112); before the fix it was missing from
// knownSkillDirs, so --global silently skipped it.
func TestInstallMemorySkills_Global_InstallsIntoHomeAgentsSkills(t *testing.T) {
	home := t.TempDir()
	agentsSkills := filepath.Join(home, ".agents", "skills")
	require.NoError(t, os.MkdirAll(agentsSkills, 0o755))

	// Keep HOME isolated: the install must not touch the real user's home.
	t.Setenv("HOME", home)

	targetDir := t.TempDir()
	out := runMemorySkillsCmd(t, targetDir, func() {
		installMemorySkillsGlobal = true
		installMemorySkillsForce = true
	})

	assert.Contains(t, out, agentsSkills, "output should name the ~/.agents/skills target")

	entries, err := os.ReadDir(agentsSkills)
	require.NoError(t, err)
	var installed []string
	for _, e := range entries {
		if e.IsDir() && strings.HasPrefix(e.Name(), "memory-") {
			installed = append(installed, e.Name())
		}
	}
	assert.NotEmpty(t, installed, "expected memory-* skills installed in ~/.agents/skills")
}

// TestInstallMemorySkills_Global_KeepsExistingDirsBehaviour verifies the
// pre-existing global targets still receive skills alongside the new
// ~/.agents/skills entry.
func TestInstallMemorySkills_Global_KeepsExistingDirsBehaviour(t *testing.T) {
	home := t.TempDir()
	agentsSkills := filepath.Join(home, ".agents", "skills")
	claudeSkills := filepath.Join(home, ".claude", "skills")
	require.NoError(t, os.MkdirAll(agentsSkills, 0o755))
	require.NoError(t, os.MkdirAll(claudeSkills, 0o755))

	t.Setenv("HOME", home)

	out := runMemorySkillsCmd(t, t.TempDir(), func() {
		installMemorySkillsGlobal = true
		installMemorySkillsForce = true
	})

	assert.Contains(t, out, agentsSkills)
	assert.Contains(t, out, claudeSkills)
	for _, dir := range []string{agentsSkills, claudeSkills} {
		entries, err := os.ReadDir(dir)
		require.NoError(t, err)
		assert.NotEmpty(t, entries, "expected skills installed in %s", dir)
	}
}

// TestInstallMemorySkills_Global_DoesNotCreateAbsentAgentsSkills verifies that
// --global keeps the "already exists on disk" rule: a missing ~/.agents/skills
// is not created, exactly like the other known global dirs.
func TestInstallMemorySkills_Global_DoesNotCreateAbsentAgentsSkills(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	runMemorySkillsCmd(t, t.TempDir(), func() {
		installMemorySkillsGlobal = true
	})

	_, err := os.Stat(filepath.Join(home, ".agents", "skills"))
	assert.True(t, os.IsNotExist(err), "~/.agents/skills must not be created when absent")
}
