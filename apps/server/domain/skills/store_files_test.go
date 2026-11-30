package skills

import (
	"context"
	"log/slog"
	"strings"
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

// A nil file list means "the caller did not describe a bundle" and must leave
// the stored one alone; an empty list means "the source tree has no files" and
// must clear it. Only the second is destructive.
func TestRepository_UpdateWithFiles_NilLeavesBundleEmptyClears(t *testing.T) {
	repo, s := createBundleSkill(t)
	ctx := context.Background()

	_, err := repo.ReplaceFiles(ctx, s.ID, []SkillFile{mkFile("keep.md", "k", FileModeData)})
	require.NoError(t, err)

	body := "new body"
	_, err = repo.UpdateWithFiles(ctx, s.ID, &UpdateSkillDTO{Content: &body}, nil)
	require.NoError(t, err)
	files, err := repo.ListFiles(ctx, s.ID)
	require.NoError(t, err)
	assert.Equal(t, []string{"keep.md"}, filePaths(files), "nil must not delete the bundle")

	_, err = repo.UpdateWithFiles(ctx, s.ID, &UpdateSkillDTO{Content: &body}, []SkillFile{})
	require.NoError(t, err)
	files, err = repo.ListFiles(ctx, s.ID)
	require.NoError(t, err)
	assert.Empty(t, files, "an authoritative empty tree deletes the bundle")
}

// files_hash is computed by the server. A client metadata body must not be able
// to clear it (which would make the bundle look unhashed) or forge it.
func TestRepository_Update_PreservesFilesHash(t *testing.T) {
	repo, s := createBundleSkill(t)
	ctx := context.Background()

	hash, err := repo.ReplaceFiles(ctx, s.ID, []SkillFile{mkFile("a.md", "a", FileModeData)})
	require.NoError(t, err)

	body := "changed"
	_, err = repo.Update(ctx, s.ID, &UpdateSkillDTO{
		Content:  &body,
		Metadata: &SkillMetadata{FilesHash: "forged", Source: "cli"},
	})
	require.NoError(t, err)

	refreshed, err := repo.FindByID(ctx, s.ID)
	require.NoError(t, err)
	require.NotNil(t, refreshed.Metadata)
	assert.Equal(t, hash, refreshed.Metadata.FilesHash, "files_hash stays server-owned")
	assert.Equal(t, "cli", refreshed.Metadata.Source, "the rest of a metadata replacement still applies")
}

func TestRepository_WithMaxFileBytes(t *testing.T) {
	repo, s := createBundleSkill(t, WithMaxFileBytes(4))
	ctx := context.Background()

	require.Equal(t, 4, repo.MaxFileBytes())
	_, err := repo.ReplaceFiles(ctx, s.ID, []SkillFile{mkFile("big.bin", "12345", FileModeData)})
	requireValidationErr(t, err)

	_, err = repo.ReplaceFiles(ctx, s.ID, []SkillFile{mkFile("ok.bin", "1234", FileModeData)})
	require.NoError(t, err)
}

// A list handler reads every skill's metadata in one query, not one query per
// skill.
func TestRepository_FilesBySkillIDs(t *testing.T) {
	repo, s := createBundleSkill(t)
	ctx := context.Background()
	other := testSkill("bundle-"+uuid.NewString(), s.ProjectID)
	require.NoError(t, repo.Create(ctx, other))

	_, err := repo.ReplaceFiles(ctx, s.ID, []SkillFile{
		mkFile("a.md", "a", FileModeData),
		mkFile("b.md", "b", FileModeData),
	})
	require.NoError(t, err)

	byID, err := repo.FilesBySkillIDs(ctx, []uuid.UUID{s.ID, other.ID})
	require.NoError(t, err)
	require.Len(t, byID[s.ID], 2)
	assert.Empty(t, byID[other.ID], "a skill with no bundle has no entry")

	empty, err := repo.FilesBySkillIDs(ctx, nil)
	require.NoError(t, err)
	assert.Empty(t, empty)
}

// A raised per-file cap must actually work: the deployment cap is policy, and a
// file between the default 1 MiB and the configured cap used to reach the
// kb.skill_files size CHECK and come back as a database error.
func TestRepository_WithMaxFileBytes_AllowsARaisedCap(t *testing.T) {
	repo, s := createBundleSkill(t, WithMaxFileBytes(4<<20))
	ctx := context.Background()

	require.Equal(t, 4<<20, repo.MaxFileBytes())
	big := strings.Repeat("x", 2<<20)
	_, err := repo.ReplaceFiles(ctx, s.ID, []SkillFile{{Path: "big.bin", Content: []byte(big), Mode: FileModeData}})
	require.NoError(t, err)

	stored, err := repo.GetFile(ctx, s.ID, "big.bin")
	require.NoError(t, err)
	require.Len(t, stored.Content, 2<<20)
}

// A cap above the storage ceiling is clamped rather than accepted: the schema
// CHECK is the largest row the table can hold, so a config beyond it must fail
// as a validation error before the write, not as a constraint violation after.
func TestRepository_WithMaxFileBytes_ClampsToTheCeiling(t *testing.T) {
	repo, s := createBundleSkill(t, WithMaxFileBytes(64<<20))
	ctx := context.Background()

	require.Equal(t, MaxFileBytesCeiling, repo.MaxFileBytes())
	over := strings.Repeat("x", MaxFileBytesCeiling+1)
	_, err := repo.ReplaceFiles(ctx, s.ID, []SkillFile{{Path: "over.bin", Content: []byte(over), Mode: FileModeData}})
	requireValidationErr(t, err)
	assert.Contains(t, err.Error(), "per-file limit")
}

// files_hash is server-owned on create too: a caller cannot stamp a hash for a
// bundle that does not exist, which would make the skill look materialised.
func TestRepository_Create_DiscardsClientFilesHash(t *testing.T) {
	repo, _ := createBundleSkill(t)
	ctx := context.Background()

	sk := testSkill("forged-"+uuid.NewString(), nil)
	sk.Metadata = &SkillMetadata{FilesHash: "forged", Source: "cli"}
	require.NoError(t, repo.Create(ctx, sk))

	stored, err := repo.FindByID(ctx, sk.ID)
	require.NoError(t, err)
	require.NotNil(t, stored.Metadata)
	assert.Empty(t, stored.Metadata.FilesHash, "create cannot forge a bundle hash")
	assert.Equal(t, "cli", stored.Metadata.Source)

	// An update with no bundle and a forged hash leaves it empty as well.
	body := "body"
	_, err = repo.Update(ctx, sk.ID, &UpdateSkillDTO{Content: &body, Metadata: &SkillMetadata{FilesHash: "forged-again"}})
	require.NoError(t, err)
	stored, err = repo.FindByID(ctx, sk.ID)
	require.NoError(t, err)
	assert.Empty(t, stored.Metadata.FilesHash)
}
