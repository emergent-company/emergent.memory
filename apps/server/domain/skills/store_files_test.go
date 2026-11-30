package skills

import (
	"context"
	"log/slog"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func mkFile(path string, content string, mode int) SkillFile {
	return SkillFile{Path: path, Content: []byte(content), Mode: mode}
}

// createBundleSkill creates a project-scoped skill and returns it with its repo.
func createBundleSkill(t *testing.T, opts ...RepositoryOption) (*Repository, *Skill) {
	t.Helper()
	db := connectTestDB(t)
	repo := NewRepository(db, slog.Default(), opts...)
	_, pid := seedProject(t, db)
	s := testSkill("bundle-"+uuid.NewString(), &pid)
	require.NoError(t, repo.Create(context.Background(), s))
	return repo, s
}

func filePaths(files []SkillFileMeta) []string {
	out := make([]string, len(files))
	for i, f := range files {
		out[i] = f.Path
	}
	return out
}

func TestRepository_ReplaceFiles_RoundTrip(t *testing.T) {
	repo, s := createBundleSkill(t)
	ctx := context.Background()

	want := []SkillFile{
		mkFile("scripts/run.sh", "#!/bin/sh\necho hi\n", FileModeExec),
		mkFile("references/api.md", "# API\n", FileModeData),
	}
	hash, err := repo.ReplaceFiles(ctx, s.ID, want)
	require.NoError(t, err)
	require.NotEmpty(t, hash)

	files, err := repo.ListFiles(ctx, s.ID)
	require.NoError(t, err)
	assert.Equal(t, []string{"references/api.md", "scripts/run.sh"}, filePaths(files), "sorted by path")
	assert.Equal(t, FileModeExec, files[1].Mode)
	assert.Equal(t, len(want[1].Content), files[0].Size)
	assert.Equal(t, FileSHA256(want[1].Content), files[0].SHA256)

	got, err := repo.GetFile(ctx, s.ID, "scripts/run.sh")
	require.NoError(t, err)
	assert.Equal(t, string(want[0].Content), string(got.Content))
	assert.Equal(t, FileModeExec, got.Mode)

	withContent, err := repo.ListFilesWithContent(ctx, s.ID)
	require.NoError(t, err)
	require.Len(t, withContent, 2)

	// The hash is recorded on the skill row.
	refreshed, err := repo.FindByID(ctx, s.ID)
	require.NoError(t, err)
	require.NotNil(t, refreshed.Metadata)
	assert.Equal(t, hash, refreshed.Metadata.FilesHash)
}

func TestRepository_ReplaceFiles_RemovesAbsentFiles(t *testing.T) {
	repo, s := createBundleSkill(t)
	ctx := context.Background()

	_, err := repo.ReplaceFiles(ctx, s.ID, []SkillFile{
		mkFile("a.sh", "a", FileModeExec),
		mkFile("b.sh", "b", FileModeExec),
	})
	require.NoError(t, err)

	_, err = repo.ReplaceFiles(ctx, s.ID, []SkillFile{
		mkFile("b.sh", "b", FileModeExec),
		mkFile("c.sh", "c", FileModeExec),
	})
	require.NoError(t, err)

	files, err := repo.ListFiles(ctx, s.ID)
	require.NoError(t, err)
	assert.Equal(t, []string{"b.sh", "c.sh"}, filePaths(files))
}

func TestRepository_ReplaceFiles_EmptyClearsBundle(t *testing.T) {
	repo, s := createBundleSkill(t)
	ctx := context.Background()

	_, err := repo.ReplaceFiles(ctx, s.ID, []SkillFile{mkFile("a.sh", "a", FileModeExec)})
	require.NoError(t, err)
	_, err = repo.ReplaceFiles(ctx, s.ID, nil)
	require.NoError(t, err)

	files, err := repo.ListFiles(ctx, s.ID)
	require.NoError(t, err)
	assert.Empty(t, files)
}

func TestRepository_ReplaceFiles_Idempotent(t *testing.T) {
	repo, s := createBundleSkill(t)
	ctx := context.Background()
	bundle := []SkillFile{
		mkFile("a.md", "a", FileModeData),
		mkFile("b.md", "b", FileModeData),
	}

	first, err := repo.ReplaceFiles(ctx, s.ID, bundle)
	require.NoError(t, err)
	second, err := repo.ReplaceFiles(ctx, s.ID, bundle)
	require.NoError(t, err)

	assert.Equal(t, first, second)
	files, err := repo.ListFiles(ctx, s.ID)
	require.NoError(t, err)
	assert.Len(t, files, 2)
}

func TestRepository_Update_KeepsFiles(t *testing.T) {
	repo, s := createBundleSkill(t)
	ctx := context.Background()

	_, err := repo.ReplaceFiles(ctx, s.ID, []SkillFile{mkFile("keep.md", "k", FileModeData)})
	require.NoError(t, err)

	newContent := "new body"
	_, err = repo.Update(ctx, s.ID, &UpdateSkillDTO{Content: &newContent})
	require.NoError(t, err)

	files, err := repo.ListFiles(ctx, s.ID)
	require.NoError(t, err)
	assert.Equal(t, []string{"keep.md"}, filePaths(files))
}

func TestRepository_Delete_CascadesFiles(t *testing.T) {
	repo, s := createBundleSkill(t)
	ctx := context.Background()

	_, err := repo.ReplaceFiles(ctx, s.ID, []SkillFile{mkFile("a.md", "a", FileModeData)})
	require.NoError(t, err)
	require.NoError(t, repo.Delete(ctx, s.ID))

	files, err := repo.ListFiles(ctx, s.ID)
	require.NoError(t, err)
	assert.Empty(t, files)
}

func TestRepository_GetFile_Errors(t *testing.T) {
	repo, s := createBundleSkill(t)
	ctx := context.Background()

	_, err := repo.GetFile(ctx, s.ID, "missing.md")
	require.Error(t, err)

	requireValidationErr(t, func() error {
		_, err := repo.GetFile(ctx, s.ID, "../etc/passwd")
		return err
	}())
}

func TestRepository_ReplaceFiles_UnknownSkill(t *testing.T) {
	repo, _ := createBundleSkill(t)
	_, err := repo.ReplaceFiles(context.Background(), uuid.New(), []SkillFile{mkFile("a", "a", FileModeData)})
	require.Error(t, err)
}

func TestRepository_ReplaceFiles_EnforcesCaps(t *testing.T) {
	repo, s := createBundleSkill(t, WithMaxBundleFiles(1))
	ctx := context.Background()

	_, err := repo.ReplaceFiles(ctx, s.ID, []SkillFile{
		mkFile("a.md", "a", FileModeData),
		mkFile("b.md", "b", FileModeData),
	})
	requireValidationErr(t, err)

	// Nothing was stored: the cap is applied before the transaction.
	files, listErr := repo.ListFiles(ctx, s.ID)
	require.NoError(t, listErr)
	assert.Empty(t, files)
}
