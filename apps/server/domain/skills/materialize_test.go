package skills

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeWorkspace records the calls materialisation makes, in order, so a test can
// assert the delete-before-write order and the exact paths and modes. The $HOME
// probe is answered but not recorded: every other call is what the tests assert.
type fakeWorkspace struct {
	home string

	ops       []string
	failWrite string // a write whose path contains this substring fails
}

func (f *fakeWorkspace) Exec(_ context.Context, command string) (string, int, error) {
	if strings.Contains(command, `printf %s "$HOME"`) {
		return f.home, 0, nil
	}
	f.ops = append(f.ops, "exec "+command)
	return "", 0, nil
}

func (f *fakeWorkspace) WriteFile(_ context.Context, path string, _ []byte) error {
	f.ops = append(f.ops, "write "+path)
	if f.failWrite != "" && strings.Contains(path, f.failWrite) {
		return errors.New("write failed")
	}
	return nil
}

// fakeBundleReader serves stored files per skill ID.
type fakeBundleReader struct {
	files map[uuid.UUID][]SkillFile
}

func (r *fakeBundleReader) ListFilesWithContent(_ context.Context, id uuid.UUID) ([]SkillFile, error) {
	return r.files[id], nil
}

func bundleSkill(name string, files ...SkillFile) (*Skill, *fakeBundleReader) {
	sk := &Skill{ID: uuid.New(), Name: name}
	for i := range files {
		files[i].SkillID = sk.ID
	}
	return sk, &fakeBundleReader{files: map[uuid.UUID][]SkillFile{sk.ID: files}}
}

func TestMaterialize_WritesFilesInOrderWithModes(t *testing.T) {
	w := &fakeWorkspace{home: "/home/user"}

	alpha, alphaReader := bundleSkill("alpha",
		SkillFile{Path: "scripts/greet.sh", Content: []byte("#!/bin/sh\necho hi\n"), Mode: FileModeExec},
		SkillFile{Path: "references/note.md", Content: []byte("# Note\n"), Mode: FileModeData},
	)
	beta, betaReader := bundleSkill("beta",
		SkillFile{Path: "data.txt", Content: []byte("beta\n"), Mode: FileModeData},
	)

	layout, err := Materialize(context.Background(), w, multiReader{alphaReader, betaReader}, []*Skill{alpha, beta})
	require.NoError(t, err)
	require.NotNil(t, layout)

	assert.Equal(t, "/home/user/.memory/skills", layout.Root)
	require.Len(t, layout.Skills, 2)
	assert.Equal(t, "alpha", layout.Skills[0].Name)
	assert.Equal(t, "/home/user/.memory/skills/alpha", layout.Skills[0].Path)
	assert.Equal(t, []string{"scripts/greet.sh", "references/note.md"}, layout.FilePaths("alpha"))
	assert.Equal(t, FileModeExec, layout.FilesFor("alpha")[0].Mode)

	assert.Equal(t, []string{
		// The skill's own directory is cleared before anything is written.
		"exec rm -rf -- '/home/user/.memory/skills/alpha'",
		"write /home/user/.memory/skills/alpha/scripts/greet.sh",
		"write /home/user/.memory/skills/alpha/references/note.md",
		// One chmod for the executables, after the writes.
		"exec chmod 0755 -- '/home/user/.memory/skills/alpha/scripts/greet.sh'",
		// Clearing the second skill does not touch alpha's directory.
		"exec rm -rf -- '/home/user/.memory/skills/beta'",
		"write /home/user/.memory/skills/beta/data.txt",
	}, w.ops)

	// The containing directory is never cleared: only the per-skill paths are.
	for _, op := range w.ops {
		assert.NotContains(t, op, "rm -rf -- '/home/user/.memory/skills'",
			"a shared or borrowed workspace must keep skills another run materialised")
	}
}

func TestMaterialize_BodyOnlySkillCreatesNoDirectory(t *testing.T) {
	full, fullReader := bundleSkill("alpha",
		SkillFile{Path: "a.txt", Content: []byte("a"), Mode: FileModeData},
	)
	empty, emptyReader := bundleSkill("empty")

	layout, err := Materialize(context.Background(), &fakeWorkspace{home: "/home/u"},
		multiReader{fullReader, emptyReader}, []*Skill{full, empty})
	require.NoError(t, err)
	require.NotNil(t, layout)
	require.Len(t, layout.Skills, 1)
	assert.Equal(t, "alpha", layout.Skills[0].Name)
	assert.Equal(t, "", layout.PathFor("empty"), "a skill with no files creates no directory")
}

func TestMaterialize_NothingSelected(t *testing.T) {
	layout, err := Materialize(context.Background(), &fakeWorkspace{home: "/home/u"},
		&fakeBundleReader{}, nil)
	require.NoError(t, err)
	assert.Nil(t, layout)
}

func TestMaterialize_FallsBackWhenHomeIsEmpty(t *testing.T) {
	sk, reader := bundleSkill("alpha", SkillFile{Path: "a.txt", Content: []byte("a"), Mode: FileModeData})

	layout, err := Materialize(context.Background(), &fakeWorkspace{home: ""}, reader, []*Skill{sk})
	require.NoError(t, err)
	require.NotNil(t, layout)
	assert.Equal(t, FallbackSkillsRoot, layout.Root)
	assert.Equal(t, FallbackSkillsRoot+"/alpha", layout.PathFor("alpha"))
}

func TestMaterialize_WriteFailureCleansUpAndReturnsNoLayout(t *testing.T) {
	w := &fakeWorkspace{home: "/home/u", failWrite: "references/broken.md"}
	sk, reader := bundleSkill("alpha",
		SkillFile{Path: "references/broken.md", Content: []byte("x"), Mode: FileModeData},
	)

	layout, err := Materialize(context.Background(), w, reader, []*Skill{sk})
	require.Error(t, err)
	assert.Nil(t, layout, "a failed run advertises no path at all")
	assert.Contains(t, err.Error(), "alpha")
	assert.Contains(t, err.Error(), "references/broken.md")

	// The half-written directory is removed rather than left advertised.
	assert.Equal(t, "exec rm -rf -- '/home/u/.memory/skills/alpha'", w.ops[len(w.ops)-1])
}

func TestMaterialize_RejectsEscapingPath(t *testing.T) {
	sk, reader := bundleSkill("alpha", SkillFile{Path: "../outside.txt", Content: []byte("x"), Mode: FileModeData})

	layout, err := Materialize(context.Background(), &fakeWorkspace{home: "/home/u"}, reader, []*Skill{sk})
	require.Error(t, err)
	assert.Nil(t, layout)
	assert.Contains(t, err.Error(), "../outside.txt")
}

func TestMaterialize_QuotesShellMetacharacters(t *testing.T) {
	sk, reader := bundleSkill("alpha",
		SkillFile{Path: "scripts/$(touch pwned).sh", Content: []byte("x"), Mode: FileModeExec},
	)
	w := &fakeWorkspace{home: "/home/u"}

	_, err := Materialize(context.Background(), w, reader, []*Skill{sk})
	require.NoError(t, err)

	var chmod string
	for _, op := range w.ops {
		if strings.HasPrefix(op, "exec chmod") {
			chmod = op
		}
	}
	require.NotEmpty(t, chmod)
	assert.Equal(t, "exec chmod 0755 -- '/home/u/.memory/skills/alpha/scripts/$(touch pwned).sh'", chmod,
		"a metacharacter path is single-quoted, so the shell cannot expand it")
}

// multiReader resolves a skill ID across several fake readers, so one
// Materialize call can serve a multi-skill run.
type multiReader []*fakeBundleReader

func (m multiReader) ListFilesWithContent(ctx context.Context, id uuid.UUID) ([]SkillFile, error) {
	for _, r := range m {
		if files, ok := r.files[id]; ok {
			return files, nil
		}
	}
	return nil, nil
}
